// Package config 是 chat 服务的配置结构与启动期校验(契约 zone_contract_v1 §3/§4/§7/§9)。
package config

import (
	"errors"
	"fmt"
	"net"
	"regexp"
	"strconv"

	"chat/internal/constants"
	"shared/authoritysql"
	"shared/contentguard"
	"shared/dbplacement"

	"github.com/zeromicro/go-zero/zrpc"
)

// MaxRpcTimeoutMs 是 zrpc 服务端整体超时的上限(毫秒)。
//
// 契约 §3 超时预算:业务服务 Timeout ≤ 路由服 ForwardTimeoutMs(默认 5000)− 1000。
// 为什么要留 1000ms:chat 必须先于路由服超时,把 in-band 结果回给路由服;反过来
// 路由服先超时会把"chat 的正常慢响应"判成 kServiceUnavailable,而 chat 那边的
// 副作用(消息已写入)仍然生效；客户端保留原request_id可从永久SQL收据恢复同一决定。
const MaxRpcTimeoutMs int64 = 4000

// Config 是 chat 服务的全部配置。
//
// chat 不连 Redis:发送决定、限速与历史都在 SQL 原件库。嵌入的 zrpc.RpcServerConf 自带的 `Redis` 段是 optional,
// go-zero 只在 Auth=true 时用它(chat 不开 Auth),所以 yaml 与 K8s ConfigMap 都不写这一段;
// 以前的 ChatRedis 段与两个从不发命令的缓存句柄已于 2026-11-11 删除。
type Config struct {
	zrpc.RpcServerConf

	// 聊天原件库的连接；环境变量名不含凭据值。
	DSNEnv string `json:",optional"`
	// Backend:tidb | mysql,不写就是 tidb(docs/design/player-data-tidb-scaling-plan.md §9);非法值拒启。
	Backend      string `json:",default=tidb"`
	MaxOpenConns int    `json:",default=16"`
	// DbPlacement:按映射拨号(docs/design/horizontal-scale-logical-db.md §8.1),没写就固定连 DSN 的地址。
	DbPlacement dbplacement.Config `json:",optional"`
	// DataServiceRpc:读角色权威状态(GetRoleFenceState)。聊天不跨库读目录。
	DataServiceRpc zrpc.RpcClientConf `json:",optional"`
	// ActorVerifyTTLSeconds:身份校验结果的进程内缓存秒数,0 = 每次都校验。
	// 代价:角色被挂牌或过户之后,旧会话最多还能发这么久的聊天(authority/actor_verify.go)。
	ActorVerifyTTLSeconds int `json:",default=30"`
	// WorldHistoryCacheMs:世界频道近窗快照的最长使用时长(毫秒),0 = 每次拉取都直读 SQL。
	// 世界频道全服一条流,直读时读量随在线人数增长;开着时每个副本每这么久至多读一次库。
	// 代价:别的副本上刚发的消息最多晚这么久才出现在本副本的历史里(authority/world_window.go)。
	WorldHistoryCacheMs int `json:",default=500"`
	// Kafka:世界频道推送(svc/world_push.go)写 chat-world-bcast_g<N> 用的 broker 地址。Brokers 为空是合法配置:
	// 不推,客户端只能靠拉历史看到新消息(本机不起 Kafka 时)。topic 代号读环境变量 KAFKA_COMMAND_TOPIC_GENERATION
	// (与命令 topic 同源,shared/kafkacmd),由 start_game.ps1、docker 调试 compose 与 k8s_deploy.ps1 注入。
	Kafka KafkaConf `json:",optional"`

	// ZoneId:只影响 etcd 注册路径 <Prefix>/zone/<z>/...(路由服按 NodeInfo 发现本服务)。
	// 必填且拒 0(契约 §2):chat 是全局服务,业务代码**禁止**读它做分支(契约 §0)。
	// 刻意不给 default:漏配就在 Validate 里 fail-fast,而不是悄悄注册进 zone 1。
	ZoneId uint32 `json:",optional"`

	// LeaseTTL:etcd 节点注册租约 TTL(秒)。它就是崩溃场景的切换窗口 ——
	// 路由服 PickRandom 不看连接状态,进程崩掉后最多这么久还会被选中(契约 §2)。
	LeaseTTL int64 `json:",default=60"`

	// MaxContentBytes:单条内容的最大**字节**数(不是字符数:512 字节 ≈ 170 个汉字)。
	MaxContentBytes int `json:",default=512"`

	// ContentGuard:正文送检用的内容安全服务客户端(docs/design/rename-and-content-safety.md §6.6)。
	// 屏蔽词不再配在本服务里(以前的 SensitiveWords 已删):词库在内容安全服务,可以热更新。
	// 缺省严格:没配目标拒启,不可达时发言被拒(回可重试的提示),不放过没检过的正文;只有本机 yaml 写 Optional: true 才放宽。
	ContentGuard contentguard.Conf `json:"ContentGuard,optional"`

	// RateLimitPerSecond:每玩家每秒最多接受几条；按SQL时间固定秒窗口计数,并发在途时可能略超。
	RateLimitPerSecond int `json:",default=5"`

	// WorldChannelCooldownMs:同一名玩家相邻两条世界频道消息的最短间隔(毫秒),0 = 不限。只管世界频道,私聊只受 RateLimitPerSecond 约束。
	// 世界频道一条消息要推给全服在线玩家,这个间隔把全服世界消息量压在「在线人数 ÷ 间隔」之内
	// (docs/design/chat-world-channel-fanout.md §5)。被间隔挡下的请求回 kRateLimitExceeded,不落库、不占 request_id。
	WorldChannelCooldownMs int `json:",default=5000"`

	// WorldMinLevel:世界频道发言的最低角色等级,0 = 不限制等级(测试默认 0,prod/staging/chat.yaml 显式配置)。
	WorldMinLevel int `json:",default=0"`
	// DuplicateSpamWindowMs:跨副本重复内容防刷屏时间窗(毫秒),0 = 关闭。
	DuplicateSpamWindowMs int `json:",default=0"`
	// DuplicateSpamMaxSenders:同一时间窗内允许发送同一归一化文本的不同发送者上限,超出拒绝。
	DuplicateSpamMaxSenders int `json:",default=0"`
	// DuplicateSpamMaxPerSender:同一时间窗内同一发送者重复发送同一归一化文本的次数上限,超出拒绝。
	DuplicateSpamMaxPerSender int `json:",default=0"`
	// NewAccountAgeHours:新账号私聊限制的账号年龄阈值(小时),0 = 关闭新账号私聊人数限制。
	NewAccountAgeHours int `json:",default=0"`
	// NewAccountDailyPrivateLimit:新账号每日可发起私聊的不同目标玩家人数上限,0 = 不限。
	NewAccountDailyPrivateLimit int `json:",default=0"`

	// HistoryMaxEntries:每个SQL频道窗口最多可见的最近条数。
	HistoryMaxEntries int `json:",default=200"`

	// HistoryTTLSeconds:频道窗口闲置TTL；保持旧LIST续期/过期间隔的可见历史语义。
	// 显示过期不删除发送原件,旧 UUID 不能重新进入;原件本身保留 constants.OriginalRetentionDays 天后由库删除,
	// 所以本值不得超过 constants.MaxHistoryTTLSeconds(保留期减一天)。
	HistoryTTLSeconds int `json:",default=604800"`

	// HistoryDefaultLimit:PullChatHistory.limit=0 时取多少条。
	HistoryDefaultLimit int `json:",default=20"`

	// HistoryMaxLimit:PullChatHistory.limit 的配置上限，不得超过MaxHistoryPullLimit。
	HistoryMaxLimit int `json:",default=50"`

	// RequestIdTTLSeconds只保留旧配置兼容；SQL成功收据随原件保留 constants.OriginalRetentionDays 天,不按此值删除。
	RequestIdTTLSeconds int `json:",default=60"`

	// MetricsListenAddr:Prometheus /metrics 监听地址,留空关闭。
	// 端口分工(契约 §7):9101 login / 9150 scene_manager / 9160 db / 9170 match /
	// 9180 friend / 9190 player_locator / 9200 路由服 / 9210 chat。
	MetricsListenAddr string `json:",optional"`

	// KillSwitchPrefix:RPC 级热关停规则在 etcd 里的前缀,留空用 /mmorpg/killswitch/。
	KillSwitchPrefix string `json:",optional"`
}

// KafkaConf 只有 broker 列表,形状与 friend / guild 的 Kafka 段相同。
type KafkaConf struct {
	Brokers []string `json:",optional"`
}

// ListenHostPort 把 ListenOn 拆成 host 与端口号。用 net.SplitHostPort 以正确处理 "[::]:50700"。
func (c *Config) ListenHostPort() (string, uint32, error) {
	host, portStr, err := net.SplitHostPort(c.ListenOn)
	if err != nil {
		return "", 0, fmt.Errorf("ListenOn must be host:port, got %q: %w", c.ListenOn, err)
	}
	port, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil || port == 0 {
		return "", 0, fmt.Errorf("ListenOn port is invalid: %q", c.ListenOn)
	}
	return host, uint32(port), nil
}

// Validate 做启动期整体校验(fail-fast)。每一条拒绝的都是"进程能起来、但行为静默出错"的配置:
//   - ZoneId=0:注册路径变成 zone/0,路由服按 zone 过滤/排障时看不见本节点;
//   - Timeout 为 0 或 >4000:违反超时预算(见 MaxRpcTimeoutMs),0 = 无上限同样违反;
//   - ListenOn 为空 / 非 host:port:注册进 etcd 的端点无法拨通;
//   - Etcd.Hosts 为空:注册与 killswitch 都没有 etcd 可用;
//   - Etcd.Key 非空:go-zero 会额外把本服务注册成 chat.rpc key,且被 go_services.ps1 -Zone
//     按 .z<N> 切分 —— 契约 D-13 规定全局服务 yaml 的 Etcd.Key 显式留空(不能整行省略:go-zero 的
//     EtcdConf.Key 不是 optional,Etcd 段存在而缺 Key 会在 conf 加载期报错),直到首个 Go 调用方出现;
//   - 各上限 ≤0:例如 RateLimitPerSecond=0 会拒绝全部发言、HistoryMaxEntries=0 会让
//     SQL窗口失去必要上限。
func (c *Config) Validate() error {
	if _, err := authoritysql.ParseBackend(c.Backend); err != nil {
		return err
	}
	if !regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`).MatchString(c.DSNEnv) || c.MaxOpenConns < 2 || c.MaxOpenConns > 128 {
		return errors.New("chat must explicitly configure its SQL original store: DSNEnv must be an environment variable name and MaxOpenConns must be within [2, 128]")
	}
	if c.DataServiceRpc.Etcd.Key == "" && len(c.DataServiceRpc.Endpoints) == 0 && c.DataServiceRpc.Target == "" {
		return errors.New("DataServiceRpc must set one of Etcd.Key / Endpoints / Target: chat identity checks go through the directory RPC")
	}
	if c.ActorVerifyTTLSeconds < 0 || c.ActorVerifyTTLSeconds > constants.MaxActorVerifyTTLSeconds {
		return fmt.Errorf("ActorVerifyTTLSeconds (%d) must be within [0, %d]", c.ActorVerifyTTLSeconds, constants.MaxActorVerifyTTLSeconds)
	}
	if c.WorldHistoryCacheMs < 0 || c.WorldHistoryCacheMs > constants.MaxWorldHistoryCacheMs {
		return fmt.Errorf("WorldHistoryCacheMs (%d) must be within [0, %d]", c.WorldHistoryCacheMs, constants.MaxWorldHistoryCacheMs)
	}
	if c.WorldChannelCooldownMs < 0 || c.WorldChannelCooldownMs > constants.MaxWorldChannelCooldownMs {
		return fmt.Errorf("WorldChannelCooldownMs (%d) must be within [0, %d]", c.WorldChannelCooldownMs, constants.MaxWorldChannelCooldownMs)
	}
	if c.WorldMinLevel < 0 || c.WorldMinLevel > 1000 {
		return fmt.Errorf("WorldMinLevel (%d) must be within [0, 1000]", c.WorldMinLevel)
	}
	if c.DuplicateSpamWindowMs < 0 || c.DuplicateSpamWindowMs > 600000 {
		return fmt.Errorf("DuplicateSpamWindowMs (%d) must be within [0, 600000]", c.DuplicateSpamWindowMs)
	}
	if c.DuplicateSpamMaxSenders < 0 || c.DuplicateSpamMaxSenders > 100 || c.DuplicateSpamMaxPerSender < 0 || c.DuplicateSpamMaxPerSender > 100 {
		return errors.New("DuplicateSpamMaxSenders and DuplicateSpamMaxPerSender must be within [0, 100]")
	}
	if c.NewAccountAgeHours < 0 || c.NewAccountAgeHours > 720 || c.NewAccountDailyPrivateLimit < 0 || c.NewAccountDailyPrivateLimit > 1000 {
		return errors.New("NewAccountAgeHours must be in [0, 720] and NewAccountDailyPrivateLimit in [0, 1000]")
	}
	if c.HistoryTTLSeconds > constants.MaxHistoryTTLSeconds {
		return fmt.Errorf("HistoryTTLSeconds (%d) must not exceed %d: chat originals are deleted by the database after %d days, and messages still inside the visible window must not be deleted",
			c.HistoryTTLSeconds, constants.MaxHistoryTTLSeconds, constants.OriginalRetentionDays)
	}
	if c.ZoneId == 0 {
		return errors.New("ZoneId must be non-zero (global services on K8s use CurrentZoneId injected by the command line / ConfigMap)")
	}
	if c.ListenOn == "" {
		return errors.New("ListenOn must not be empty")
	}
	if _, _, err := c.ListenHostPort(); err != nil {
		return err
	}
	if c.Timeout <= 0 || c.Timeout > MaxRpcTimeoutMs {
		return fmt.Errorf("Timeout (%d ms) must be within (0, %d]: a business service timeout must be <= the router's ForwardTimeoutMs - 1000 (contract §3)",
			c.Timeout, MaxRpcTimeoutMs)
	}
	if len(c.Etcd.Hosts) == 0 {
		return errors.New("Etcd.Hosts must not be empty (node registration and the killswitch both depend on etcd)")
	}
	if c.Etcd.Key != "" {
		return fmt.Errorf("Etcd.Key must be empty (got %q): global services do not register a go-zero key, contract D-13", c.Etcd.Key)
	}

	positives := []struct {
		name  string
		value int64
	}{
		{"LeaseTTL", c.LeaseTTL},
		{"MaxContentBytes", int64(c.MaxContentBytes)},
		{"RateLimitPerSecond", int64(c.RateLimitPerSecond)},
		{"HistoryMaxEntries", int64(c.HistoryMaxEntries)},
		{"HistoryTTLSeconds", int64(c.HistoryTTLSeconds)},
		{"HistoryDefaultLimit", int64(c.HistoryDefaultLimit)},
		{"HistoryMaxLimit", int64(c.HistoryMaxLimit)},
		{"RequestIdTTLSeconds", int64(c.RequestIdTTLSeconds)},
	}
	for _, p := range positives {
		if p.value <= 0 {
			return fmt.Errorf("%s must be positive, got %d", p.name, p.value)
		}
	}
	if c.HistoryDefaultLimit > c.HistoryMaxLimit {
		return fmt.Errorf("HistoryDefaultLimit (%d) must not exceed HistoryMaxLimit (%d)",
			c.HistoryDefaultLimit, c.HistoryMaxLimit)
	}
	if c.HistoryMaxLimit > constants.MaxHistoryPullLimit {
		return fmt.Errorf("HistoryMaxLimit must not exceed the authority read budget of %d entries", constants.MaxHistoryPullLimit)
	}
	return c.ContentGuard.Validate()
}
