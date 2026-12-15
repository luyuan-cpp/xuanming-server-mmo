package svc

import (
	"context"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
	kafkago "github.com/segmentio/kafka-go"
	"github.com/zeromicro/go-zero/core/logx"
	"github.com/zeromicro/go-zero/zrpc"

	"player_locator/internal/config"
	smpb "proto/scene_manager"
	"shared/clusterredis"
	"shared/kafkacmd"
	"shared/playerredis"
)

// leaseCleanupWakeBuffer 是 LeaseCleanupWake 的容量:满了就丢,常规轮转兜底。一个 scene 进程没了之后,再入屏障(20s)里
// 认领到的清理都排在屏障结束那一刻重试,每秒认领一批(缺省 100 条)就是 2000 条同时叫醒,要装得下。
const leaseCleanupWakeBuffer = 4096

type ServiceContext struct {
	Config config.Config
	// RedisClient 是控制集群句柄(shared/clusterredis,ControlRedis 段,ControlClusterKeys 键策略;2026-11-12 起):
	// 选主锁、就绪标记、代次、审计时间、一遍的进度。字段名沿用,单测与调用方不用跟着改。
	RedisClient redis.UniversalClient
	// PlayerRedis 是玩家域:会话、断线租约、gate 索引、分片登记、AFK 通行、位置(只读)。
	PlayerRedis        redis.UniversalClient
	KafkaWriter        *kafkago.Writer
	SceneManagerClient smpb.SceneManagerClient
	// LeaseCleanupWake 叫醒本进程的 LeaseMonitor 立刻处理一个 slot(见 wakeLeaseMonitorAt)。nil = 不叫醒,只靠常规轮转。
	LeaseCleanupWake chan uint16
	// zoneSceneManagers 是别的 zone 的 scene_manager 客户端(托管归位用,zone_scene_manager.go)。nil = 只认本 zone。
	zoneSceneManagers *zoneSceneManagers
}

func NewServiceContext(c config.Config) *ServiceContext {
	if err := c.ControlRedis.ValidateSection(); err != nil {
		panic(fmt.Errorf("ControlRedis: %w", err))
	}
	if c.ControlRedis.PasswordEnv != "" {
		panic(fmt.Errorf("ControlRedis.PasswordEnv is not used: name the password variable in SharedRedisPasswordEnv"))
	}
	controlConf := c.EffectiveControlRedis()
	rdb, err := clusterredis.New(controlConf, clusterredis.ControlClusterKeys)
	if err != nil {
		panic(fmt.Errorf("failed to build control redis client: %w", err))
	}
	if err := rdb.Ping(context.Background()).Err(); err != nil {
		panic(fmt.Errorf("failed to connect control redis: %w", err))
	}
	// 生效的池上限:核对 ConfigMap 镜像的 PoolSizePerNode 是否真的被加载。
	logx.Infof("Control redis client %s", controlConf.Describe())

	playerConf, err := playerRedisConf(c, controlConf)
	if err != nil {
		panic(err)
	}
	playerRedis, err := playerredis.New(playerConf)
	if err != nil {
		panic(fmt.Errorf("failed to build player redis client: %w", err))
	}
	if err := playerRedis.Ping(context.Background()).Err(); err != nil {
		panic(fmt.Errorf("failed to connect player redis: %w", err))
	}
	logx.Infof("Player redis client %s", playerConf.Describe())

	w := &kafkago.Writer{
		Addr: kafkago.TCP(c.Kafka.Brokers...),
		// 控制面命令 topic(gate-cmd_gN)必须按 node_id % P 落到**指定分区**:
		// 消费端 assign 的就是那一个分区,落错分区 = 目标 gate 永远收不到,
		// 而 Kafka 一个错都不报(docs/design/control-plane-topic-partitioning-20260908.md)。
		// kafka-go 的 Writer 在写入路径上忽略 Message.Partition、只问 Balancer。
		//
		// 其它 topic 仍走 Hash 按 Key(player_id)选分区,保证同一玩家的事件有序
		// (项目不变量:kafka key = 业务实体 ID)。LeastBytes 忽略 Key。
		Balancer: &kafkacmd.CommandPartitionBalancer{Fallback: &kafkago.Hash{}},
		// 必须显式设置:kafka-go 直接构造 Writer 时 RequiredAcks 零值是
		// RequireNone(fire-and-forget,写进 socket 即返回 nil,broker 端
		// leader 切换/落盘前崩溃全都不可见)。而 LeaseMonitor 的受理协议
		// 恰恰以 WriteMessages 返回 nil 作为"gate 副作用已完成"的凭据去
		// ack claim —— 凭据必须经得起 leader 切换,所以要 acks=all(RequireAll):集群按副本 3、
		// min.insync.replicas 2 部署,RequireOne 时 broker 滚动重启切 leader 那一刻已 ACK 未复制的清理命令会被截掉,
		// claim 却已结清、不再重试。与 scene_manager 的路由命令同一口径。
		RequiredAcks: kafkago.RequireAll,
		// 同步写一条要等攒满一批或满 BatchTimeout 才发出,不写就是 kafka-go 的缺省 1 秒:每清理一名玩家都白等一秒,
		// 这一秒里他重登会被「清理中」挡住(docs/design/location-release-binding.md §19.9)。
		BatchTimeout: 10 * time.Millisecond,
	}

	// SceneManager zrpc client (via etcd discovery).
	var smClient smpb.SceneManagerClient
	var zoneManagers *zoneSceneManagers
	if len(c.SceneManagerRpc.Etcd.Hosts) > 0 {
		cli := zrpc.MustNewClient(c.SceneManagerRpc)
		smClient = smpb.NewSceneManagerClient(cli.Conn())
		zoneManagers = newZoneSceneManagers(c.SceneManagerRpc, c.Node.ZoneId)
	}

	return &ServiceContext{
		Config:             c,
		RedisClient:        rdb,
		PlayerRedis:        playerRedis,
		KafkaWriter:        w,
		SceneManagerClient: smClient,
		LeaseCleanupWake:   make(chan uint16, leaseCleanupWakeBuffer),
		zoneSceneManagers:  zoneManagers,
	}
}

// playerRedisConf 是玩家域客户端的配置:没写 PlayerRedis 段时指向 ControlRedis 那一个实例(control 是它的生效配置),
// 沿用它的连接池上限与超时,开发环境和还没渲染这一段的 ConfigMap 不用改就能跑。玩家域只用 DB 0,所以 ControlRedis.DB 不是 0
// 时不能这样缺省:会话会悄悄换一个 DB,读会话的别的服务看不到。
func playerRedisConf(c config.Config, control clusterredis.Config) (playerredis.Config, error) {
	if err := c.PlayerRedis.ValidateSection(); err != nil {
		return playerredis.Config{}, fmt.Errorf("PlayerRedis: %w", err)
	}
	if len(c.PlayerRedis.Addrs) == 0 && control.DB != 0 {
		return playerredis.Config{}, fmt.Errorf("PlayerRedis is not set and ControlRedis.DB=%d: the player domain only uses DB 0, set PlayerRedis.Addrs explicitly", control.DB)
	}
	return c.PlayerRedis.OrDefault(playerredis.Config{
		Addrs:           control.Addrs,
		Cluster:         control.Cluster,
		Username:        control.Username,
		Password:        control.Password,
		TLS:             control.TLS,
		PoolSizePerNode: min(control.PoolSizePerNode, playerredis.MaxPoolSizePerNode),
		DialTimeoutMs:   5000,
		ReadTimeoutMs:   3000,
		WriteTimeoutMs:  3000,
		PoolTimeoutMs:   4000,
	}), nil
}

func (s *ServiceContext) Stop() {
	if s.KafkaWriter != nil {
		if err := s.KafkaWriter.Close(); err != nil {
			logx.Errorf("Failed to close Kafka writer: %v", err)
		}
	}
	if s.RedisClient != nil {
		if err := s.RedisClient.Close(); err != nil {
			logx.Errorf("Failed to close Redis client: %v", err)
		}
	}
	if s.PlayerRedis != nil {
		if err := s.PlayerRedis.Close(); err != nil {
			logx.Errorf("Failed to close player redis client: %v", err)
		}
	}
}
