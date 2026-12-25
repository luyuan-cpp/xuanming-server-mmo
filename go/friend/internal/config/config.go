// Package config 是 friend 服务的配置结构与启动期校验。
//
// 键名与 etc/friend.yaml、tools/scripts/k8s_deploy.ps1 的 friend ConfigMap 三处逐字一致;
// 改名必须三处同改,否则 ConfigMap 里的值会被 go-zero 当未知键静默忽略 —— 这类事故没有任何
// 报错,只会表现为"线上跑的还是默认值"。
//
// friend 是全局服务(全服一份、多副本、进程无状态,契约 §2):ZoneId 只影响 etcd 注册路径,
// 业务代码禁止读它做分支。
package config

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"time"

	"friend/internal/data"
	"shared/authoritysql"
	"shared/clusterredis"
	"shared/dbplacement"
	"shared/playerredis"
	"shared/redisauth"

	"github.com/zeromicro/go-zero/core/service"
	"github.com/zeromicro/go-zero/zrpc"
)

// MaxRpcTimeoutMs 是 zrpc 服务端整体超时的上限(毫秒)。
//
// 契约 §3 超时预算:业务服务 Timeout ≤ 路由服 ForwardTimeoutMs(默认 5000)− 1000。
// 为什么必须留这 1000ms:friend 要先于路由服超时把 in-band 结果回给路由服。反过来路由服先超时,
// 会把"friend 的正常慢响应"判成信封级 kServiceUnavailable,而 friend 这边的副作用(好友边已落库、
// 申请已写入)仍然生效 —— 客户端看到失败再点一次,就是重复申请 / 重复关系。
const MaxRpcTimeoutMs int64 = 4000

// MinRpcTimeoutMs 是 Timeout 的下限(毫秒):扣掉 InBandReplyReserve 后至少还要剩 500ms 给 I/O。
// 没有下限时 Timeout=100 这种配置能加载成功,但 RequestBudget 直接为负,所有 MySQL / Redis 调用
// 在进 handler 的第一行就已经过期,整个服务"能起来、全部请求失败"。
const MinRpcTimeoutMs int64 = 1000

// InBandReplyReserve 是整请求业务预算相对 zrpc 服务端 Timeout 预留的余量。
//
// go-zero 的 UnaryTimeoutInterceptor 挂在本服务拦截器链**外层**,到 Timeout 就直接回 gRPC
// DeadlineExceeded,handler 之后产出的 in-band kServiceUnavailable 会被丢掉。所以一次请求里的
// 全部 I/O 共用一个更早的截止时间 = Timeout − 本余量:依赖变慢时 I/O 先因预算到期失败,handler
// 走故障分支 in-band 返回,赶在拦截器之前。500ms 覆盖拦截器链开销、驱动响应取消、组包与日志。
const InBandReplyReserve = 500 * time.Millisecond

// Sweep.Mode 的两个合法取值,见 SweepConf.Mode。
const (
	// SweepModeReportOnly:只统计待清理行数(指标 friend_sweep_pending_rows),不删数据。
	SweepModeReportOnly = "report_only"
	// SweepModeDelete:真删过期的 rejected / accepted 申请行。
	SweepModeDelete = "delete"
)

// Config 是 friend 服务的全部配置。
//
// Redis 句柄只有两个:控制集群 ControlRedis(friend 私有 key)与玩家域 PlayerRedis。嵌入的 zrpc.RpcServerConf
// 自带的 `Redis`(go-zero RedisKeyConf,只在 Auth=true 时用)friend 不用,yaml 里不写
// (docs/design/redis-cluster-all-domains-20261110.md §5.1:段名不叫 Redis,避开这个同名字段)。
type Config struct {
	zrpc.RpcServerConf

	// ZoneId:只影响 etcd 注册路径 <Prefix>/zone/<z>/...(路由服按 NodeInfo 发现本服务)。
	// 必填且拒 0(契约 §2)。刻意不给 default:漏配就在 Validate 里 fail-fast,而不是悄悄注册进
	// zone 1 —— 那会让 zone 2 的玩家请求被路由到 zone 1 的注册项上,排障时看不出任何异常。
	// friend 是全局服务,业务代码**禁止**读它做分支(契约 §0)。
	ZoneId uint32 `json:",optional"`

	// LeaseTTL:etcd 节点注册租约 TTL(秒)。它就是崩溃场景的切换窗口 —— 路由服 PickRandom
	// 不看连接状态,进程崩掉后最多这么久还会被选中(契约 §2)。
	LeaseTTL int64 `json:",default=60"`

	// MetricsListenAddr:Prometheus /metrics 监听地址,留空关闭。friend 用 :9180(契约 §7)。
	// 必须是 yaml 顶层单行:go_services.ps1 -Zone 的端口位移正则只认这个形状。
	MetricsListenAddr string `json:",optional"`

	// KillSwitchPrefix:RPC 级热关停规则(shared/killswitch)在 etcd 里的前缀,
	// 留空用默认前缀 /mmorpg/killswitch/,且前缀下没有 key 时全部放行(fail-open)。
	KillSwitchPrefix string `json:",optional"`

	// MySQL:独占库 mmorpg_friend 的连接参数(D-14)。用结构化字段而不是一整串 DSN:
	// K8s 的用户名与密码分开注入,DSN 由 svc.BuildDSN 统一拼(带严格模式,见那边注释)。
	MySQL MySQLConf `json:"MySQL"`
	// Backend:tidb | mysql,不写就是 tidb(docs/design/player-data-tidb-scaling-plan.md §9);非法值拒启。
	// 不管哪一档,全部副本都必须连同一个事务域(同一 TiDB 集群或同一 MySQL 主库)。
	Backend string `json:",default=tidb"`

	// Schema:建表策略,见 SchemaConf.AutoMigrate。整段可缺失。
	Schema SchemaConf `json:",optional"`

	// ControlRedis:控制集群(docs/design/redis-cluster-all-domains-20261110.md §4.8、§5.1),2026-11-12 取代 go-zero 的
	// FriendRedis 与 Redis 两段。放 friend 私有 key(好友列表缓存 {f:<p>}、申请配额 {rq:<p>}、目录配额 {directory:<p>}),
	// 两段缓存 Lua 都是同 tag 两键,键守卫是 clusterredis.ControlClusterKeys。读取走 EffectiveControlRedis():
	// 没写 Addrs 时指向本机 127.0.0.1:6379 单实例。
	// ⚠ 实例必须 maxmemory-policy=noeviction:好友列表缓存被淘汰只是多打一次 MySQL,但配额 / 限流 key 被淘汰等于限流静默失效。
	ControlRedis clusterredis.Config `json:",optional"`

	// PlayerRedis:玩家域 Redis(docs/design/redis-player-store-cluster.md §5.7、§5.8):player:session:{id}(判在线、推送路由、
	// 在线目录)与 player:{id}:sync_digest。读取走 EffectivePlayerRedis():没写 Addrs 时指向 ControlRedis 那一个实例,开发环境不用改。
	PlayerRedis playerredis.Config `json:",optional"`

	// SharedRedisPasswordEnv 是 ControlRedis 口令所在的环境变量名(shared/redisauth)。K8s 上口令只在 Secret 里,
	// 经 secretKeyRef 注入;ConfigMap 里 ControlRedis.Password 写空串。不写 = 照用 Password 字面量(本机)。
	// 由 ResolveSharedRedisPassword 在常驻启动时填好,变量缺失或为空即拒启。ControlRedis.PasswordEnv 不用(变量缺失时静默落成空口令)。
	SharedRedisPasswordEnv string `json:",optional"`

	// Kafka:S2C 推送(kafkautil.PushToPlayer → gate-cmd_g<N>)的 broker 地址。
	//
	// ⚠ 本字段不在 F1 规格 §3.1 的结构清单里,但 §3.6 要求 svc 继续按现有写法建
	// kafkago.Writer(`kafkago.TCP(c.Kafka.Brokers...)`),没有它装配不出来。保留现有段名与形状,
	// 与 guild 的 KafkaConf 逐字一致。
	// Brokers 为空是合法配置:svc 会让 KafkaWriter 保持 nil,推送路径降级为"不推"
	// (推送本身是 at-most-once,契约 §5),所以 Validate 不拒绝空 Brokers。
	Kafka KafkaConf `json:"Kafka"`

	// Friend:好友业务的各项阈值与 sweep 参数。刻意不标 optional。
	//
	// go-zero 对"非 optional 但整段缺失"的嵌套结构的处理是:内层字段全都带 default / optional 时
	// 按空 map 下钻并回填 default(v1.10.0 mapping/unmarshaler.go processNamedFieldWithoutValue)。
	// 所以漏写整个 Friend 段**不会**报错、也不会全变 0,而是悄悄套用一整套默认阈值 ——
	// 唯一露出来的破口是内层 Sweep(它标了 optional,不被下钻,Mode 留空串),再由 Validate 拒掉。
	// 结论:etc/friend.yaml 与 ConfigMap 必须写全本段,别指望 go-zero 报缺段。
	Friend FriendConf `json:"Friend"`
}

// 没写 ControlRedis.Addrs / PlayerRedis.Addrs 时的连接口径:换句柄之前 go-zero 对 Redis 段的缺省值(池 10 × GOMAXPROCS,
// K8s 上 GOMAXPROCS 按 2 算,读写 3s,取连接 4s,拨号 5s)。这里写成常量,不随 CPU limit 漂移。
const (
	controlRedisFallbackAddr   = "127.0.0.1:6379"
	redisFallbackPoolSize      = 20
	redisFallbackIOTimeoutMs   = 3000
	redisFallbackPoolTimeoutMs = 4000
	redisFallbackDialTimeoutMs = 5000
)

// EffectiveControlRedis 返回生效的控制集群配置:写了 ControlRedis.Addrs 就用它,否则指向本机单实例。
// 段里单独写的池与超时优先于回落值(clusterredis.Config.OrDefault)。
func (c *Config) EffectiveControlRedis() clusterredis.Config {
	return c.ControlRedis.OrDefault(clusterredis.Config{
		Addrs:           []string{controlRedisFallbackAddr},
		Username:        c.ControlRedis.Username,
		Password:        c.ControlRedis.Password,
		TLS:             c.ControlRedis.TLS,
		PoolSizePerNode: redisFallbackPoolSize,
		DialTimeoutMs:   redisFallbackDialTimeoutMs,
		ReadTimeoutMs:   redisFallbackIOTimeoutMs,
		WriteTimeoutMs:  redisFallbackIOTimeoutMs,
		PoolTimeoutMs:   redisFallbackPoolTimeoutMs,
	})
}

// EffectivePlayerRedis 返回生效的玩家域配置:写了 PlayerRedis.Addrs 就用它,否则指向 ControlRedis 那一个实例。
func (c *Config) EffectivePlayerRedis() playerredis.Config {
	control := c.EffectiveControlRedis()
	return c.PlayerRedis.OrDefault(playerredis.Config{
		Addrs:           control.Addrs,
		Cluster:         control.Cluster,
		Username:        control.Username,
		Password:        control.Password,
		TLS:             control.TLS,
		DB:              control.DB,
		PoolSizePerNode: redisFallbackPoolSize,
		DialTimeoutMs:   redisFallbackDialTimeoutMs,
		ReadTimeoutMs:   redisFallbackIOTimeoutMs,
		WriteTimeoutMs:  redisFallbackIOTimeoutMs,
		PoolTimeoutMs:   redisFallbackPoolTimeoutMs,
	})
}

// ResolveSharedRedisPassword 按 SharedRedisPasswordEnv 填 ControlRedis.Password,规则见 redisauth.Apply。
// 玩家域没写 Addrs 时回落到 ControlRedis(EffectivePlayerRedis),填完之后用的也是这个口令。
// -migrate 不连 Redis,只在常驻启动时调用(friend.go)。
func (c *Config) ResolveSharedRedisPassword(lookup func(string) (string, bool)) error {
	return redisauth.Apply(c.SharedRedisPasswordEnv, lookup,
		redisauth.Target{Field: "ControlRedis.Password", Password: &c.ControlRedis.Password})
}

// MySQLConf 是 mmorpg_friend 的连接参数。
type MySQLConf struct {
	Host string `json:"Host"`
	User string `json:"User"`
	// Password 可以为空(本地免密账号);值只进 DSN,绝不打日志、不进启动横幅。
	Password    string `json:"Password,optional"`
	DBName      string `json:"DBName"`
	MaxOpenConn int    `json:"MaxOpenConn,default=20"`
	MaxIdleConn int    `json:"MaxIdleConn,default=5"`
	// DbPlacement:按映射拨号(docs/design/horizontal-scale-logical-db.md §8.1),没写就固定连 Host。
	DbPlacement dbplacement.Config `json:",optional"`
}

// KafkaConf 是控制面 / 推送 topic 的 broker 地址。形状与 go/guild/internal/config 的同名结构一致。
type KafkaConf struct {
	Brokers []string `json:"Brokers,optional"`
}

// SchemaConf 建表策略(D-14 第 4 条)。
type SchemaConf struct {
	// AutoMigrate 不写(nil)或 false:常驻启动只跑只读 Plan,发现待执行语句或需人工项即拒绝启动并打印补救命令;
	// true:常驻启动直接拒启(常驻进程不发 DDL)。建表只走 `friend -f <yaml> -migrate`(schemamigrate.Up)。
	//
	// 仍是 *bool,缘由同 go/trade/internal/config.SchemaConf:当初没写 = 启动期建表,要与显式 false 区分;
	// 现在两者同为只读核对,指针只用来认出显式 true。K8s ConfigMap:dev 档镜像本服务 yaml(false),其余档固定 false。
	AutoMigrate *bool `json:",optional"`
}

// FriendConf 是好友业务的阈值。
//
// 这些数字全是**硬上限与限流**,不是调优旋钮:写大了会让单个玩家的好友列表 / 拉黑表无界增长
// (一次 GetFriendList 要回几万行),写小了玩家加不上好友。改动必须同步 k8s ConfigMap。
type FriendConf struct {
	// MaxFriends:单玩家好友数硬上限(friend_capacity.friend_count 的封顶值)。
	// Validate 另有硬天花板 maxFriendsCeiling:好友推荐的二度关系查询开销按它的平方增长,见那个常量。
	MaxFriends uint32 `json:",default=200"`

	// MaxPendingRequests:单玩家**出站**(自己发出、对方未处理)的 pending 申请上限。
	// 它挡的是"一个人给全服发好友申请"。
	MaxPendingRequests uint32 `json:",default=50"`

	// MaxIncomingRequests:单玩家**入站**(别人发给自己、自己未处理)的 pending 申请上限。
	// 与出站分开两个值:入站量不由本人控制,共用一个上限会让被骚扰者先被自己的收件箱打满,
	// 反而挡住正常好友的申请。
	MaxIncomingRequests uint32 `json:",default=200"`

	// MaxBlocks:单玩家黑名单条数上限。拉黑表进 ListBlocks 的全量返回,必须有封顶。
	MaxBlocks uint32 `json:",default=200"`

	// RecommendDefaultLimit:RecommendFriends 请求 limit=0 时返回多少个候选。
	RecommendDefaultLimit uint32 `json:",default=10"`

	// RecommendMaxLimit:RecommendFriends 的 limit 上限,超出钳到它。
	// 它只线性影响单请求的返回条数、random 兜底要凑的人数(连同给这些人各数一次共同好友的读数,
	// 每人 2×好友数+1 次,见 data.recommendAnchor)与在线状态查询的 key 数;推荐里最贵的
	// 二度关系(mutual)查询开销由 MaxFriends² 决定,不由它决定(见 maxFriendsCeiling)。
	RecommendMaxLimit uint32 `json:",default=20"`

	// RecommendMaxExclude:RecommendFriends 请求里 exclude_player_ids 的条数上限。
	// 客户端可控的数组必须封顶,否则一次请求能塞十万个 id 让服务端做十万次集合运算。
	RecommendMaxExclude uint32 `json:",default=64"`

	// RequestQuotaPerMinute:单玩家每分钟最多发起几次好友申请(滑窗配额)。
	// 与 MaxPendingRequests 互补:后者限"同时挂着多少",前者限"多快发"——
	// 只有后者时,刷子可以用"发一条、立刻撤一条"绕过去。
	RequestQuotaPerMinute uint32 `json:",default=10"`

	// ListReadHardLimit:列表类读(好友列表 / 申请列表 / 黑名单)SQL 上的 LIMIT 硬上限。
	// 即使容量表被写坏、真实行数超过上限,单次读也不会拖垮 MySQL 与网关包体。
	ListReadHardLimit uint32 `json:",default=1000"`

	// CacheTTL:friend 私有 Redis 缓存(好友列表等)的过期时间。
	// 必须为正:go-redis / go-zero 的 Setex 语义下 TTL≤0 等于"永不过期",缓存一旦与 MySQL
	// 不一致就再也不会自愈(玩家删了好友仍在列表里,只能靠重启 Redis 修)。
	CacheTTL time.Duration `json:",default=30m"`

	// Sweep:过期申请行的后台清理参数,见 SweepConf。
	Sweep SweepConf `json:",optional"`
}

// SweepConf 是 friend_request 表过期行的后台清理参数(F2 批实现循环,F1 只定契约)。
//
// ⚠ 整段标 optional 只为让"没写 Sweep 段"落到 Validate 给出可读错误。go-zero 不下钻一个
// 整段 optional 且未出现的嵌套结构,default 标签**不会**回填(同 SchemaConf.AutoMigrate 的坑),
// 所以 etc/friend.yaml 与 K8s ConfigMap 都必须显式写全这四个键。
//
// **同一份参数也用于 friend_capacity 零好友行的回收**(为什么要回收见 logic/sweep.go 文件头):
// Mode 决定那一段删不删,RetentionDays 是容量行建出后至少保留多久,BatchLimit 是单轮回收行数上限。
// 刻意不为它新增配置键(KISS):两段是同一个后台任务、同一个"先观察再真删"的开关,分成两套键
// 只会出现"一段 delete、一段忘了改"的半开状态;而且 K8s ConfigMap 的 22 个契约值也不用跟着改。
type SweepConf struct {
	// Mode:report_only 只出指标不删数据;delete 真删。代码默认 report_only,只在段里漏写 Mode 时兜底(删的是权威数据,
	// 漏配宁可不删);出厂配置 etc/friend.yaml 是 delete(2026-12-09,report_only 下表只增不减)。
	// 对 friend_capacity 零好友行的回收同样生效(指标 friend_sweep_idle_capacity_rows)。
	Mode string `json:",default=report_only,options=report_only|delete"`

	// Interval:两轮 sweep 之间的间隔。
	Interval time.Duration `json:",default=5m"`

	// RetentionDays:已处理(rejected / accepted)的申请行保留天数。
	// 保留期存在的意义是让玩家还能看到"最近谁拒了我";删太早等于这段历史凭空消失。
	// 同一个值也是 friend_capacity 零好友行的保留天数(按 created_ms 算):留够这么久再回收,
	// 是为了不去删一条刚建出来、正要被写事务拿去当守卫的行。
	RetentionDays int `json:",default=7"`

	// BatchLimit:单轮 sweep 一次 DELETE 的行数上限。分批是为了不让一条长事务
	// 长时间持锁 friend_request(它同时在好友申请写路径上)。
	// 同一个值也是单轮回收 friend_capacity 零好友行的行数上限(那一段是逐行按主键删,
	// 不是一条批量 DELETE,理由见 data/sweep_repo.go)。
	BatchLimit int `json:",default=1000"`
}

// RequestBudget 返回一次请求内全部 I/O(MySQL、Redis、Kafka 投递)共用的业务预算。
// 单次调用另有各自的上限,两者取先到者;串行多次调用的总和由本预算封顶。
// Validate 保证 Timeout ≥ MinRpcTimeoutMs,所以结果恒为正。
func (c Config) RequestBudget() time.Duration {
	return time.Duration(c.Timeout)*time.Millisecond - InBandReplyReserve
}

// AutoMigrateRequested 识别显式自动迁移请求；常驻入口会拒绝true，没写默认只读核对。
func (c Config) AutoMigrateRequested() bool {
	return c.Schema.AutoMigrate != nil && *c.Schema.AutoMigrate
}

// ListenHostPort 把 ListenOn 拆成 host 与端口号。用 net.SplitHostPort 以正确处理 "[::]:50400"。
// noderegistry 通告 IP 时要拿这里的 host 判断是不是 0.0.0.0 / ::(见 shared/noderegistry 的 AdvertisedHost)。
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

// IsRelaxedMode 报告 go-zero Mode 是否为 dev / test(与 go/login/internal/config/secrets.go、
// go/trade/internal/config 同一判据)。go-zero 的 Mode 默认是 pro,只在这两档放开的调试入口
// (GM / 冒烟用的构造数据接口)必须用它判,不能各自比较字符串。
func IsRelaxedMode(mode string) bool {
	return mode == service.DevMode || mode == service.TestMode
}

// Validate 做启动期整体校验(fail-fast)。conf.MustLoad / conf.Load 会自动调用它(go-zero v1.10.0
// core/conf/config.go 里的 validate(v))。
//
// 每一条拒绝的都是"进程能起来、但行为静默出错"的配置 —— 逐条理由写在各分支旁边。
func (c *Config) Validate() error {
	if _, err := authoritysql.ParseBackend(c.Backend); err != nil {
		return err
	}
	// ZoneId=0:注册路径变成 <Prefix>/zone/0/...,路由服按 zone 过滤时看不见本节点,
	// 表现为"服务起来了、客户端却说好友功能不可用",日志里一个错都没有。
	if c.ZoneId == 0 {
		return errors.New("ZoneId must be non-zero (global services on K8s use CurrentZoneId injected by the ConfigMap)")
	}
	// ListenOn 为空 / 非 host:port:注册进 etcd 的 Endpoint 拨不通,路由服每次转发都失败。
	if c.ListenOn == "" {
		return errors.New("ListenOn must not be empty")
	}
	if _, _, err := c.ListenHostPort(); err != nil {
		return err
	}
	// Timeout 越界:上限见 MaxRpcTimeoutMs(路由服先超时 = 副作用生效但客户端看到失败);
	// 下限见 MinRpcTimeoutMs(RequestBudget 非正 = 所有 I/O 一进 handler 就过期)。
	// 注意 go-zero 里 Timeout=0 表示"不限时",在这里同样是错的,所以用 < 下限一并拒掉。
	if c.Timeout < MinRpcTimeoutMs || c.Timeout > MaxRpcTimeoutMs {
		return fmt.Errorf("Timeout (%d ms) must be within [%d, %d]: the upper bound is the router's ForwardTimeoutMs - 1000 (contract §3), "+
			"the lower bound keeps an I/O budget after reserving %v for the reply", c.Timeout, MinRpcTimeoutMs, MaxRpcTimeoutMs, InBandReplyReserve)
	}
	// Etcd.Hosts 为空:节点注册与 killswitch 都没有 etcd 可用。killswitch 是 fail-open 的,
	// 所以这种情况下"热关停开关全部失效"也不会报错。
	if len(c.Etcd.Hosts) == 0 {
		return errors.New("Etcd.Hosts must not be empty (node registration and the killswitch both depend on etcd)")
	}
	// Etcd.Key 非空:go-zero 会**额外**把本服务注册成 friend.rpc 这个 key,并被
	// go_services.ps1 -Zone 按 .z<N> 切分 —— 全局服务被切成每 zone 一套负载均衡集,
	// 与 noderegistry 的全服一份语义直接冲突(契约 D-13)。
	// ⚠ yaml 里必须显式写 `Key: ""` 而不是整行省略:go-zero 的 discov.EtcdConf.Key 不是
	// optional,Etcd 段存在而缺 Key 会在 conf 加载期直接 Fatal、K8s Pod CrashLoop。
	if c.Etcd.Key != "" {
		return fmt.Errorf("Etcd.Key must be empty (got %q): global services do not register a go-zero key, contract D-13", c.Etcd.Key)
	}
	// LeaseTTL ≤ 0:租约建不出来(etcd 拒绝非正 TTL),注册直接失败;友好地在加载期报出来。
	if c.LeaseTTL <= 0 {
		return fmt.Errorf("LeaseTTL must be positive, got %d", c.LeaseTTL)
	}

	// MySQL 缺 Host/User/DBName:sql.Open 不做连接,错误要到第一次 Ping / 查询才出现。
	if c.MySQL.Host == "" || c.MySQL.User == "" || c.MySQL.DBName == "" {
		return errors.New("MySQL.Host / MySQL.User / MySQL.DBName must all be non-empty")
	}
	// DBName 不是 mmorpg_friend:schemamigrate 会把 friend 的四张表建进别的服务的库,
	// 而建表本身会成功 —— 这是"每服务一库"(D-14 第 3 条)的第一道防线。
	// 常量取自 internal/data,单向依赖:data 包**不能**反向 import config,否则循环依赖。
	if c.MySQL.DBName != data.DatabaseName {
		return fmt.Errorf("MySQL.DBName must be %q (got %q): friend owns this database exclusively and its tables must not be created in another database (D-14)",
			data.DatabaseName, c.MySQL.DBName)
	}
	// 连接池上限 ≤ 0:database/sql 里 MaxOpenConn=0 是"不限连接数",高并发下能把 MySQL
	// 的 max_connections 打满,把同一实例上其它服务一起拖死;MaxIdleConn=0 则每次查询都新建连接。
	if c.MySQL.MaxOpenConn <= 0 || c.MySQL.MaxIdleConn <= 0 {
		return fmt.Errorf("MySQL.MaxOpenConn (%d) and MySQL.MaxIdleConn (%d) must be positive",
			c.MySQL.MaxOpenConn, c.MySQL.MaxIdleConn)
	}

	// ControlRedis 没写 Addrs 是合法的(指向本机单实例);写了就按 clusterredis 的规则校验,Cluster 没写种子拒启。
	if err := c.ControlRedis.ValidateSection(); err != nil {
		return fmt.Errorf("ControlRedis: %w", err)
	}
	if c.ControlRedis.PasswordEnv != "" {
		return errors.New("ControlRedis.PasswordEnv is not used: set the password variable name in SharedRedisPasswordEnv (startup is refused when the variable is missing)")
	}
	if err := c.PlayerRedis.ValidateSection(); err != nil {
		return fmt.Errorf("PlayerRedis: %w", err)
	}

	// Friend 各阈值为 0 都是"功能静默变形"而不是报错:MaxFriends=0 让谁都加不上好友;
	// RequestQuotaPerMinute=0 让所有申请被限流挡掉;ListReadHardLimit=0 让列表读恒返回空;
	// RecommendMaxExclude=0 让客户端传任何 exclude 都被拒。
	positives := []struct {
		name  string
		value uint32
	}{
		{"Friend.MaxFriends", c.Friend.MaxFriends},
		{"Friend.MaxPendingRequests", c.Friend.MaxPendingRequests},
		{"Friend.MaxIncomingRequests", c.Friend.MaxIncomingRequests},
		{"Friend.MaxBlocks", c.Friend.MaxBlocks},
		{"Friend.RecommendDefaultLimit", c.Friend.RecommendDefaultLimit},
		{"Friend.RecommendMaxLimit", c.Friend.RecommendMaxLimit},
		{"Friend.RecommendMaxExclude", c.Friend.RecommendMaxExclude},
		{"Friend.RequestQuotaPerMinute", c.Friend.RequestQuotaPerMinute},
		{"Friend.ListReadHardLimit", c.Friend.ListReadHardLimit},
	}
	for _, p := range positives {
		if p.value == 0 {
			return fmt.Errorf("%s must be positive", p.name)
		}
	}
	// 默认值大于上限:limit=0 的请求会拿到一个超过上限的页长,钳制逻辑形同虚设。
	if c.Friend.RecommendDefaultLimit > c.Friend.RecommendMaxLimit {
		return fmt.Errorf("Friend.RecommendDefaultLimit (%d) must not exceed Friend.RecommendMaxLimit (%d)",
			c.Friend.RecommendDefaultLimit, c.Friend.RecommendMaxLimit)
	}
	// 推荐上限本身还有一层硬天花板(契约 F1 §3.1),理由见 recommendMaxLimitCeiling。
	// 它封的是返回条数;二度关系的开销由下一条 MaxFriends 的天花板封。
	if c.Friend.RecommendMaxLimit > recommendMaxLimitCeiling {
		return fmt.Errorf("Friend.RecommendMaxLimit (%d) must not exceed %d: the hard ceiling on rows returned by one recommendation (contract F1 §3.1)",
			c.Friend.RecommendMaxLimit, recommendMaxLimitCeiling)
	}
	// 好友数上限的硬天花板:RecommendFriends 每次都先跑 mutual(好友的好友)召回,它的内层约读 3×MaxFriends² 行、
	// 分组数也按平方增长。配大了不会报错,只会让好友满员的玩家每次推荐都付一次平方级的聚合(分组多到装不进内存
	// 临时表时还要落盘),所以在这里封死;依据与实测见 maxFriendsCeiling。
	if c.Friend.MaxFriends > maxFriendsCeiling {
		return fmt.Errorf("Friend.MaxFriends (%d) must not exceed %d: the friend-of-friend query in recommendations reads about 3×MaxFriends² rows and its group count grows quadratically, "+
			"and the in-memory temp table headroom and cold cache cost above it have not been re-verified (to raise it, re-measure as the maxFriendsCeiling comment describes)", c.Friend.MaxFriends, maxFriendsCeiling)
	}
	// CacheTTL ≤ 0 在 Redis 的 setex 语义下等于"永不过期":缓存与 MySQL 一旦不一致
	// 就再也不会自愈(删了的好友一直留在列表里),只能靠清 Redis 修。
	if c.Friend.CacheTTL <= 0 {
		return fmt.Errorf("Friend.CacheTTL must be positive, got %v: a TTL ≤ 0 means the cache never expires, so an inconsistency can never heal",
			c.Friend.CacheTTL)
	}

	// Sweep.Mode 不在枚举里:最危险的是空串 —— 那说明整个 Sweep 段没写、default 没回填
	// (见 SweepConf 的包内说明),此时 Interval / RetentionDays / BatchLimit 也全是 0。
	// 把它当配置错误拒掉,比让 sweep 循环按 0 参数跑(每 0 秒删 0 行)安全得多。
	if c.Friend.Sweep.Mode != SweepModeReportOnly && c.Friend.Sweep.Mode != SweepModeDelete {
		return fmt.Errorf("Friend.Sweep.Mode must be %q or %q, got %q (go-zero does not fill in defaults when the whole Sweep section is missing)",
			SweepModeReportOnly, SweepModeDelete, c.Friend.Sweep.Mode)
	}
	// Interval ≤ 0:time.NewTicker 会 panic;就算改成 select 轮询也变成忙循环烧 CPU。
	if c.Friend.Sweep.Interval <= 0 {
		return fmt.Errorf("Friend.Sweep.Interval must be positive, got %v", c.Friend.Sweep.Interval)
	}
	// RetentionDays ≤ 0:delete 模式下会把**刚刚**被拒 / 被接受的申请立刻删掉,
	// 玩家再也看不到"谁拒了我",且可能与正在进行的接受流程竞争同一行。
	if c.Friend.Sweep.RetentionDays <= 0 {
		return fmt.Errorf("Friend.Sweep.RetentionDays must be positive, got %d", c.Friend.Sweep.RetentionDays)
	}
	// BatchLimit ≤ 0:DELETE 不带 LIMIT,一条长事务锁住整张 friend_request,
	// 把好友申请写路径一起卡住。
	if c.Friend.Sweep.BatchLimit <= 0 {
		return fmt.Errorf("Friend.Sweep.BatchLimit must be positive, got %d", c.Friend.Sweep.BatchLimit)
	}
	return nil
}

// recommendMaxLimitCeiling 是 Friend.RecommendMaxLimit 的硬天花板(契约 F1 §3.1)。
// 不做成配置项:它封的是单请求的返回条数,连带 random 兜底要凑的人数与在线状态查询的 key 数(都随它线性增长),
// 它还进 data.RecommendAnchorWindow 的窗口预算。它**不**决定推荐的最坏开销:mutual 召回内层的 FOF 行数由
// MaxFriends² 决定,外层的排除点查由窗口封顶,limit 不进读数上界,见 maxFriendsCeiling。
// 2026-10-09 起 random 兜底给每个返回的候选数一次共同好友,读数是 limit ×(2×好友数+1):这是 limit 唯一进读数
// **上界**的地方(排除点查在上界里按整个窗口 5W 计,与 limit 无关),本值与 maxFriendsCeiling 都取满时
// 20 × 601 = 12,020 次,比 mutual 的约 27 万次小一个数量级,上面那句话不变。
const recommendMaxLimitCeiling uint32 = 20

// maxFriendsCeiling 是 Friend.MaxFriends 的硬天花板。不做成配置项:它不是运维旋钮,而是"单次推荐的最坏开销
// 有实测依据、且能装进 RequestBudget"的结论。
//
// 推导:RecommendFriends 每次都先跑 data.RecommendByMutual(好友的好友)。它的内层(连接 + 分组)约读 3R 行,
// FOF 行数 R ≤ MaxFriends²;外层的排除点查由排名窗口 W 封顶,与 MaxFriends 无关。单次 Handler 读 ≤ 3R + 6W + 3
// (推导见该方法注释;GROUP BY 临时表留在内存时成立)。2026-10-08 在最坏形状(每个好友的好友互不相同,R = F²)上
// 实测,热缓存,limit = 20(读数是确定的;耗时随同机负载浮动,另一轮实测 300 是 0.10–0.11 s、400 是 0.17–0.21 s):
//
//	MaxFriends 200: 121,127 次读,0.09–0.12 s      300:   271,127 次,0.15–0.21 s
//	           400: 481,127 次,0.46–0.56 s        470:   860,390 次,0.67–0.77 s(GROUP BY 临时表已转存磁盘)
//	           600: 1,277,690 次,1.05–1.18 s(临时表在磁盘上)
//
// 取 300 的三条依据:
//   - 候选分组 ≤ 9 万个,离 MySQL 默认 tmp_table_size(16 MiB)下实测仍装得进内存临时表的约 16 万个还有近一倍余量,
//     上面那条读数上界成立;470 起临时表落盘,开销不再有这条式子兜底。
//   - random 兜底的窗口生产最坏约 W × MaxFriends 次索引读(见 data.RecommendAnchorWindow 的"代价"),300 时约 31 万次;
//     与 mutual 的 27 万次合计不到 60 万次读,给冷缓存(排除表大于 buffer pool 时 mutual 最坏约 1 s,见
//     data.RecommendByMutual 的实测表)与在线状态查询留足余量。2026-10-09 起兜底还给返回的候选各数一次共同好友,
//     300 时至多再加 12,020 次(见 recommendMaxLimitCeiling)。把兜底的物化表扫描与排除点查(W+1 + 5W = 6,145)也算上,
//     两条查询的读数上界合计 307,200 + 6,145 + 12,020 + 276,147 = 601,512 —— 约 60 万,量级没有变。
//   - MaxFriends 也在 data.RecommendAnchorWindow 的窗口预算里:300 时预算是 854,仍在 1024 之内。
//
// 沿革:2026-09-29 定这个值时 mutual 还是"每个 FOF 行五次点查"(≤ 8R + 2F + 2 + limit;300 时 718,502 次读、
// 0.81–1.05 s,600 时 4.3–7.5 s、越过预算)。2026-10-08 改成排名窗口后同样的 MaxFriends 便宜了很多,天花板没有跟着
// 放宽 —— 放宽它要在目标库上重测上表并确认分组仍在内存,而目前没有这个需求。
// 调大它之前:在目标库上按 data.RecommendByMutual 注释的最坏形状重测上表;两笔账(本值与窗口预算,
// TestRecommendAnchorWindowCoversExclusionBudget)一起复核。
const maxFriendsCeiling uint32 = 300
