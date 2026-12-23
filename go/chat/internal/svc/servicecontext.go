// Package svc装配同域SQL、etcd、世界频道推送和低基数指标。chat 不连 Redis。
package svc

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"os"
	"shared/authoritysql"
	"shared/contentguard"
	"shared/drainproof"
	"shared/etcdwatch"
	"sync"
	"time"

	"chat/internal/authority"
	"chat/internal/config"

	chatpb "proto/chat"
	cgpb "proto/content_guard"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	dto "github.com/prometheus/client_model/go"
	kafkago "github.com/segmentio/kafka-go"
	"github.com/zeromicro/go-zero/core/logx"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
)

type ServiceContext struct {
	Config       config.Config
	Authority    authority.Service
	AuthorityDB  *sql.DB
	ContentGuard *contentguard.Client
	// PlatformCheck 供单测替换异步平台补审;未设置时使用 ContentGuard.CheckPlatform。
	PlatformCheck func(context.Context, cgpb.TextScene, uint64, string) contentguard.Result
	// directoryConn 是读角色权威状态的 data_service 连接,聊天不写资产,校验走 RPC。
	directoryConn *grpc.ClientConn

	// Etcd 供 shared/noderegistry 注册与 shared/killswitch 监听共用 —— 连的是同一个集群,不开第二条连接。
	//
	// 注意它与 go-zero 自己的 etcd 注册无关:zrpc.RpcServerConf.HasEtcd() 的判定是
	// `len(Etcd.Hosts) > 0 && len(Etcd.Key) > 0`(go-zero v1.10.0 zrpc/config.go),
	// chat.yaml 按契约 D-13 显式写 Key: ""(不能整行省略,见 config.Validate 注释),所以 zrpc.NewServer 走 internal.NewRpcServer 而不是
	// NewRpcPubServer —— go-zero 不会往 etcd 写 chat.rpc 这类 key,etcd 里只有
	// noderegistry 按 C++ NodeInfo 约定写的 ChatNodeService.rpc/... 两把 key。
	Etcd *clientv3.Client

	WriterConfig  authoritysql.WriterConfig
	RootAdmission *drainproof.Session
	DrainRuntime  *drainproof.Runtime
	stopErr       error
	stopOnce      sync.Once

	// AdminToken 是运维口令(logic.ResolveAdminToken 在启动时读入);空 = 运维面停用,RetractWorldChat 一律拒绝。
	AdminToken string

	// WorldPush 是世界频道推送(world_push.go);Kafka.Brokers 为空时为 nil,不推。kafkaWriter 是它要在停机时关闭的连接。
	WorldPush   WorldPusher
	kafkaWriter *kafkago.Writer
}

func NewServiceContext(c config.Config) *ServiceContext {
	writer, err := authoritysql.LoadWriterConfig(os.Getenv)
	if err != nil {
		panic(err)
	}
	return NewServiceContextWithAdmission(c, writer, drainproof.New())
}

func NewServiceContextWithAdmission(c config.Config, writer authoritysql.WriterConfig, root *drainproof.Session) *ServiceContext {
	if root == nil {
		panic("chat root admission gate not wired")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	directoryConn, states, profiles, err := openDirectory(c)
	if err != nil {
		panic(err)
	}
	db, store, guard, err := openAuthorityWithGuard(ctx, c, false, authoritysql.Writer(writer), states, authority.WithProfileReader(profiles))
	if err != nil {
		directoryConn.Close()
		panic("chat authority SQL initialization failed: " + err.Error())
	}
	etcdCli, err := clientv3.New(etcdwatch.WithFailover(clientv3.Config{
		Endpoints:   c.Etcd.Hosts,
		DialTimeout: 5 * time.Second,
	}))
	if err != nil {
		directoryConn.Close()
		db.Close()
		panic("failed to create etcd client: " + err.Error())
	}

	worldPush, kafkaWriter := newWorldPublisher(c)
	var pusher WorldPusher
	if worldPush != nil {
		// 不把 nil 的 *worldPublisher 装进接口:那样 WorldPush != nil,PublishWorld 会去调一个空实现。
		pusher = worldPush
	}
	return &ServiceContext{
		Authority: store, AuthorityDB: db, ContentGuard: guard, directoryConn: directoryConn,
		WriterConfig: writer, RootAdmission: root,
		Config:      c,
		Etcd:        etcdCli,
		WorldPush:   pusher,
		kafkaWriter: kafkaWriter,
	}
}

// Stop关闭本服务拥有的SQL/etcd客户端。幂等，必须先排空RPC。
// 调用方须保证 noderegistry.Close() 与 killswitch 的 ctx 取消都**先于**它 ——
// 二者都在用这条连接,先关连接会让注销 Txn 失败、watch 撞上已关闭的 client。
func (sc *ServiceContext) BindDrainRuntime(runtime *drainproof.Runtime) error {
	if runtime == nil || sc.DrainRuntime != nil || runtime.Seed("SOURCE") == nil || runtime.Seed("RELAY") != nil {
		return drainproof.ErrHold
	}
	if err := runtime.BindBoot(sc.WriterConfig.InstanceID(), sc.WriterConfig.WriterKey()); err != nil {
		return err
	}
	sc.DrainRuntime = runtime
	return nil
}

// 聊天写 SQL 的只有两处:同步 RPC,以及世界频道平台补审的后台循环(platform_recheck.go)。后者每一次写之前同样进 RootAdmission,
// 关门之后不再开始新的写;没有 Kafka/Redis 发布 worker。世界频道推送在同一次同步 RPC 里、提交之后写 Kafka(world_push.go),
// 同样计在 RootAdmission 里。P1 等待该集合后即可封同一 SQL boot。
func (sc *ServiceContext) CloseSource(ctx context.Context) error {
	sc.RootAdmission.CloseAdmission()
	if err := sc.RootAdmission.Wait(ctx); err != nil {
		return err
	}
	sc.WriterConfig.Seal()
	return nil
}

func (sc *ServiceContext) PreparedFrontier(ctx context.Context) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if sc.Authority == nil || sc.AuthorityDB == nil || sc.RootAdmission == nil || sc.RootAdmission.Pending() != 0 {
		return nil, drainproof.ErrHold
	}
	return sc.RootAdmission.SnapshotDigest(), nil
}

func (sc *ServiceContext) StopAndReport(ctx context.Context) error {
	if err := sc.CloseSource(ctx); err != nil {
		return err
	}
	sc.stopOnce.Do(func() {
		if sc.directoryConn != nil {
			sc.stopErr = errors.Join(sc.stopErr, sc.directoryConn.Close())
		}
		if sc.AuthorityDB != nil {
			sc.stopErr = errors.Join(sc.stopErr, sc.AuthorityDB.Close())
		}
		if sc.Etcd != nil {
			sc.stopErr = errors.Join(sc.stopErr, sc.Etcd.Close())
		}
		if sc.kafkaWriter != nil {
			sc.stopErr = errors.Join(sc.stopErr, sc.kafkaWriter.Close())
		}
	})
	return sc.stopErr
}

func (sc *ServiceContext) Stop() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := sc.StopAndReport(ctx); err != nil {
		logx.Errorf("chat shutdown HOLD: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Prometheus 指标
// ---------------------------------------------------------------------------
//
// 放在 svc 而不是 main:logic 要记 outcome,而 logic 不能 import main。
// label 只有 channel / outcome 两个有限枚举;player_id 一律只进日志(AGENTS.md §9)。

// outcome label 取值(低基数,全集就是下面这些)。
const (
	OutcomeOK                 = "ok"                   // 写入成功 / 拉取成功
	OutcomeDuplicate          = "duplicate"            // 同 request_id 重发且首发已写入,按成功回但不重复写
	OutcomeInFlight           = "in_flight"            // 保留历史指标值；SQL实现不再产生Redis pending分支
	OutcomeNoSession          = "no_session"           // 缺会话或会话 player_id=0
	OutcomeBadRequest         = "bad_request"          // 缺 message / 对端非法 / 频道枚举未知 / request_id 超长
	OutcomeChannelUnavailable = "channel_unavailable"  // TEAM / SYSTEM / UNSPECIFIED
	OutcomeTooLong            = "too_long"             // 内容超 MaxContentBytes 或 trim 后为空
	OutcomeRateLimited        = "rate_limited"         // 超每秒条数
	OutcomeWorldCooldown      = "world_cooldown"       // 世界频道发言间隔未到(回给客户端的仍是限流码)
	OutcomeStorageError       = "storage_error"        // SQL依赖故障或提交未知
	OutcomeContentRejected    = "content_rejected"     // 正文命中屏蔽词,被拒(打码后照发的记 ok)
	OutcomeContentUnavailable = "content_unavailable"  // 内容安全服务不可达,没检过的正文不发
	OutcomeLevelTooLow        = "level_too_low"        // 世界频道角色等级未达门槛
	OutcomeDuplicateSpam      = "duplicate_spam"       // 跨副本重复刷屏拒绝
	OutcomePrivateTargetLimit = "private_target_limit" // 新账号每日私聊人数达上限
	OutcomeContactRejected    = "contact_rejected"     // 正文命中外部联系方式推广
)

var (
	sendTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: "chat",
		Name:      "send_total",
		Help:      "SendChat requests by channel (world|private|team|system|unspecified|unknown) and outcome (ok|duplicate|in_flight|no_session|bad_request|channel_unavailable|too_long|rate_limited|world_cooldown|storage_error|content_rejected|content_unavailable).",
	}, []string{"channel", "outcome"})

	pullTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: "chat",
		Name:      "pull_total",
		Help:      "PullChatHistory requests by channel (world|private|team|system|unspecified|unknown) and outcome (ok|no_session|bad_request|channel_unavailable|storage_error).",
	}, []string{"channel", "outcome"})

	registerMetricsOnce sync.Once
)

// ChannelLabel 把频道枚举压成 label。未知数值统一记 unknown:
// 枚举值来自客户端请求体,直接拿数字当 label 等于让客户端决定指标基数。
func ChannelLabel(channel chatpb.ChatChannelType) string {
	switch channel {
	case chatpb.ChatChannelType_CHAT_CHANNEL_TYPE_WORLD:
		return "world"
	case chatpb.ChatChannelType_CHAT_CHANNEL_TYPE_PRIVATE:
		return "private"
	case chatpb.ChatChannelType_CHAT_CHANNEL_TYPE_TEAM:
		return "team"
	case chatpb.ChatChannelType_CHAT_CHANNEL_TYPE_SYSTEM:
		return "system"
	case chatpb.ChatChannelType_CHAT_CHANNEL_TYPE_UNSPECIFIED:
		return "unspecified"
	default:
		return "unknown"
	}
}

// ObserveSend 记录一次 SendChat 的终态。
func ObserveSend(channel string, outcome string) {
	sendTotal.WithLabelValues(channel, outcome).Inc()
}

// SendTotalValue 读回某 (channel, outcome) 的计数,给单测断言用;计数器本身不导出,业务代码只能经 ObserveSend 改它。
func SendTotalValue(channel string, outcome string) float64 {
	var metric dto.Metric
	if err := sendTotal.WithLabelValues(channel, outcome).Write(&metric); err != nil {
		return 0
	}
	return metric.GetCounter().GetValue()
}

// ObservePull 记录一次 PullChatHistory 的终态。
func ObservePull(channel string, outcome string) {
	pullTotal.WithLabelValues(channel, outcome).Inc()
}

// StartMetrics 启动 Prometheus /metrics 端点;addr 为空则关闭(与 match metrics.Start 同模式)。
// 计数器只在这里注册进默认 registry:单测里没调 StartMetrics 也能正常 Inc,不会重复注册 panic。
// 默认 registry 里同时还有 shared/killswitch、shared/serverbase、shared/safego 自己注册的指标,
// 同一个 /metrics 一并暴露。返回幂等关闭函数,由chat在RPC排空后关闭指标端口。
func StartMetrics(addr string) func() {
	if addr == "" {
		logx.Info("[chat] MetricsListenAddr empty; Prometheus /metrics endpoint disabled")
		return func() {}
	}
	registerMetricsOnce.Do(func() {
		prometheus.MustRegister(sendTotal, pullTotal, worldPushTotal, platformRecheckTotal)
		prometheus.MustRegister(authority.MetricCollectors()...)
	})
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.Handler())
	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		logx.Infof("[chat] Prometheus /metrics listening on %s", addr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logx.Errorf("[chat] metrics HTTP server exited: %v", err)
		}
	}()
	var stopOnce sync.Once
	return func() {
		stopOnce.Do(func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if err := srv.Shutdown(ctx); err != nil {
				logx.Errorf("[chat] Metrics drain timed out; closing connection: %v", err)
				_ = srv.Close()
			}
		})
	}
}
