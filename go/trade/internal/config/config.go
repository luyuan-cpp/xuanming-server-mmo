// Package config 是 trade 服务的配置结构与启动期校验。
//
// 键名与 etc/trade.yaml 逐字一致;tools/scripts/k8s_deploy.ps1 的 trade ConfigMap 里**写出来的键**也与这里逐字一致。
// 改名必须几处同改,否则 ConfigMap 里的值会被 go-zero 当未知键静默忽略。
//
// K8s 已镜像完整 AssetOp 恢复、唤醒与清理参数，以及 Commerce/Mall 参数。
// 生产渲染要求显式 TiDB 地址，并启用 global/TiDB/资产通道；本地 dev 可保留旧只读目录配置，
// 不能据此认定全球交易已经启用。新增配置仍须同步部署渲染，不能依赖未知键被静默忽略。
package config

import (
	"errors"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
	"time"

	"shared/clusterredis"
	"shared/playerredis"
	"trade/internal/data"

	tradepb "proto/trade"

	"shared/assetopwake"
	"shared/authoritysql"
	"shared/contentguard"
	"shared/currencytype"
	"shared/dbplacement"
	"shared/idsegment"
	"shared/redisauth"

	"github.com/zeromicro/go-zero/core/service"
	"github.com/zeromicro/go-zero/zrpc"
)

// MaxRpcTimeoutMs 是 zrpc 服务端整体超时的上限(毫秒)。
// 契约 §3:业务服务 Timeout ≤ 路由服 ForwardTimeoutMs(默认 5000)− 1000,
// trade 必须先于路由服超时把 in-band 结果回去,否则客户端看到的是信封级 kServiceUnavailable。
const MaxRpcTimeoutMs int64 = 4000

// InBandReplyReserve 是整请求业务预算相对 zrpc 服务端 Timeout 预留的余量。
//
// go-zero 的 UnaryTimeoutInterceptor 挂在本服务拦截器链外层,到 Timeout 就直接回 gRPC DeadlineExceeded,
// handler 之后产出的 in-band kServiceUnavailable 会被丢掉(违反 P1-9)。所以一次请求里的全部 I/O
// 共用一个更早的截止时间 = Timeout − 本余量:依赖变慢时 I/O 先因预算到期失败,handler 走故障分支
// in-band 返回,赶在拦截器之前。500ms 覆盖拦截器链开销、驱动响应取消、组包与日志。
const InBandReplyReserve = 500 * time.Millisecond

// MinRpcTimeoutMs 是 Timeout 的下限:扣掉 InBandReplyReserve 后至少还有 500ms 给 I/O。
const MinRpcTimeoutMs int64 = 1000

// Market.Scope 的两个合法取值。
const (
	ScopeZone   = "zone"
	ScopeGlobal = "global"
)

// AssetOpSecretEnvPrefix 是资产通道签名密钥环境变量的固定前缀(§4.32:
// `MMORPG_ASSET_OP_SECRET_<CALLER>`,每个调用方一把)。本包只认前缀与形状,
// 完整变量名(trade 那一把)是装配层的事实源 svc.AssetOpSecretEnv,由它断言两者一致。
const AssetOpSecretEnvPrefix = "MMORPG_ASSET_OP_SECRET_"

// assetOpSecretEnvPattern 约束 AssetOp.SecretEnv 只能是"一个环境变量名",
// 顺带挡住"把密钥值贴进 SecretEnv"这一类手滑:真密钥含小写 / 连字符,过不了这个形状。
var assetOpSecretEnvPattern = regexp.MustCompile(`^` + regexp.QuoteMeta(AssetOpSecretEnvPrefix) + `[A-Z0-9_]+$`)

// Config 是 trade 服务的全部配置。
//
// 不声明名为 Redis 的字段:嵌入的 zrpc.RpcServerConf 已带 `Redis`,同名会在加载期报
// "conflict key Redis"。trade P1 没有 Redis 数据(P1-10),yaml 不写 Redis 段。
type Config struct {
	zrpc.RpcServerConf

	// ZoneId:只影响 etcd 注册路径 <Prefix>/zone/<z>/...(合同推进按片分工的成员表读的也是这一段路径,
	// 见 svc.NewServiceContextWithAdmission)。必填且拒 0(契约 §2);
	// 刻意不给 default:漏配就在 Validate 里 fail-fast,而不是悄悄注册进 zone 1。
	// 业务代码禁止读它做分支(契约 §0),市场分区一律来自 data_service 的 home_zone。
	ZoneId uint32 `json:",optional"`

	// LeaseTTL:etcd 节点注册租约 TTL(秒),即崩溃场景的切换窗口。
	LeaseTTL int64 `json:",default=60"`

	// MetricsListenAddr:Prometheus /metrics 监听地址,留空关闭。trade 用 :9230。
	MetricsListenAddr string `json:",optional"`

	// KillSwitchPrefix:RPC 级热关停规则在 etcd 里的前缀,留空用 /mmorpg/killswitch/。
	KillSwitchPrefix string `json:",optional"`

	// MySQL:独占库 mmorpg_trade 的连接参数(D-14)。结构化字段而不是 DSN 串:
	// K8s 的用户名与密码分开注入,DSN 由 svc.BuildDSN 统一拼(带严格模式)。
	MySQL MySQLConf `json:"MySQL"`

	// Schema:建表策略,见 SchemaConf.AutoMigrate。整段可缺失。
	Schema SchemaConf `json:",optional"`

	// DataServiceRpc:查 home_zone、读合服映射与领号段的 data_service 客户端。不标 optional:
	// P1 的浏览 / 详情 / 收藏 / 种子都依赖它,缺这段就该在加载期失败。
	DataServiceRpc zrpc.RpcClientConf `json:"DataServiceRpc"`

	// IdSegment:listing_id 号段(biz_tag=trade_listing)。标 optional 只为让"整段没写"落到
	// Validate 给出可读的错误,而不是 go-zero 的缺键报错;Enabled 必须显式 true。
	IdSegment idsegment.Conf `json:"IdSegment,optional"`

	// Market:市场范围、分页与收藏上限。
	Market MarketConf `json:"Market"`

	// ControlRedis:控制集群(docs/design/redis-cluster-all-domains-20261110.md §4.8、§5.1;2026-11-12 取代 SharedRedis 段)。
	// 资产通道在这一实例上:订阅 scene 发布的落地唤醒分片频道 assetop:wake:{aw:N}(64 个),另写两类本服务自己的单键:唤醒的跨副本去重键
	// assetop:wake:trade:{player_id}(shared/assetopwake)与维护选主锁 trade:assetop:maintenance:leader(shared/leader)。
	// 没写 PlayerRedis.Addrs 时,玩家域的 player:{id}:location 也在这里(见下面的 PlayerRedis)。键守卫是 clusterredis.ControlClusterKeys。
	//
	// 段名不叫 Redis:嵌入的 zrpc.RpcServerConf 已经有一个 Redis 字段(go-zero 的 RedisKeyConf,给 Auth 用),
	// 同名会在 conf.MustLoad 阶段直接报 "conflict key Redis"。
	//
	// K8s 上唤醒频道必须与 C++ scene 发布的是同一份 Redis:指错 = 永远收不到唤醒,只剩原退避,且不报错。
	//
	// 只有 AssetOp.Enabled=true 时才会真的去拨它(装配层判);关着时这一段不被使用,但仍要求写明 Addrs:
	// 留着它才能一眼看出"打开开关要连哪份 Redis",也避免放松一条既有守卫(Validate)。
	ControlRedis clusterredis.Config `json:",optional"`

	// SharedRedisPasswordEnv 是 ControlRedis 口令所在的环境变量名(shared/redisauth)。K8s 上口令只在 Secret 里,
	// 经 secretKeyRef 注入;ConfigMap 里 ControlRedis.Password 写空串。不写 = 照用 Password 字面量(本机)。
	// 由 ResolveSharedRedisPassword 在常驻启动时填好,变量缺失或为空即拒启。ControlRedis.PasswordEnv 不用(变量缺失时静默落成空口令)。
	SharedRedisPasswordEnv string `json:",optional"`

	// PlayerRedis:玩家域 Redis(docs/design/redis-player-store-cluster.md §5.8):资产通道读 player:{id}:location。
	// ControlRedis 留给控制域(唤醒频道与去重键、选主锁)。读取走 EffectivePlayerRedis():没写 Addrs 时指向 ControlRedis 那一个实例,
	// 开发环境不用改。与 ControlRedis 一样,只有 AssetOp.Enabled=true 时才会真的去拨它。
	PlayerRedis playerredis.Config `json:",optional"`

	// AssetOp:通用资产通道的开关与密钥来源。**整段可缺失,缺失即关闭**(见 AssetOpConf)。
	AssetOp AssetOpConf `json:"AssetOp,optional"`
	// 服务端准入白名单，默认空；实例config只信scene扣出快照，不信玩家声明。
	Commerce CommerceConf `json:"Commerce,optional"`
	Mall     MallConf     `json:"Mall,optional"`
	Rmb      RmbConf      `json:",optional"`

	// ContentGuard 是内容安全服务(go/content_guard)的调用端:人民币寄售标题在落库前先送检。
	ContentGuard contentguard.Conf `json:"ContentGuard,optional"`

	// TableDir:导表产物目录。只有 Commerce.WantedSkillBook.Enabled=true 时才读(Skill / SkillScrollCraft,经 tablebundle
	// 两阶段加载,表包模式下跟随热更),关着时 trade 不碰任何配表。缺省值与 match / mail 相同。
	TableDir string `json:",default=../../generated/tables"`
}

type RmbConf struct {
	Enabled       bool     `json:",optional"`
	CurrencyTypes []uint32 `json:",optional"`
}
type MallConf struct {
	URL               string `json:",optional"`
	GatewaySecretEnv  string `json:",optional"`
	DeliverySecretEnv string `json:",optional"`
}

type CommerceConf struct {
	ItemConfigs    []uint32          `json:",optional"`
	ItemTitles     map[string]string `json:",optional"`
	PetConfigs     []uint32          `json:",optional"`
	CurrencyTypes  []uint32          `json:",optional"`
	AllowInstances bool              `json:",optional"`
	// PlayerTrade 控制游戏内当面交易防骗策略（docs/design/equipment-economy-charter.md §2.3）。
	// Mode 为空表示未启用额外收紧；"strict_consumables"(方案 A) 仅放开低价耗材与小额银两互助；
	// "acquaintance_locked"(方案 B) 强制熟人好友时长与近 7 日参考价偏离保护。
	PlayerTrade PlayerTradeConf `json:",optional"`
	// SellerCredit 控制卖家店铺信用评分的评价窗口、防刷分限额与异地换机清零冷静期。
	SellerCredit SellerCreditConf `json:",optional"`
	// ManualResolutionSecretEnv:人工处置入口(TradeAdmin.ListManualContracts / ResolveManualContract,运维工具 commercefix 调)
	// 的 serviceauth 密钥所在的环境变量名,调用方只有 ManualResolutionCaller,不与别的调用方共用。空 = 入口关闭,一律 PermissionDenied。
	// 只写变量名;密钥值由部署从 K8s Secret 注入,不进 yaml / ConfigMap(2026-11-11,jubaozhai-market.md §15.7.1)。
	ManualResolutionSecretEnv string `json:",optional"`
	// ManualResolutionEnvironment:本部署的环境名(例如 prod-global、staging-global),1~64 个 ASCII 字母、数字或 . _ -。
	// 工具的 -expect-target 要与它逐字相等,连错环境时服务端回 target_mismatch;开了入口却没写有效值时入口保持关闭。
	ManualResolutionEnvironment string `json:",optional"`
	// ManualResolutionAllowUnapproved:为 true 时接受不带双人复核批准记录的 EXECUTE(docs/design/admin-identity-and-dual-control.md §5.7)。
	// 只给本机开发与应急:缺省 false,EXECUTE 必须带后台签发的批准记录(发起人与批准人不同)。打开期间每一次不带记录的 EXECUTE
	// 都打 ERROR 并计入 trade_manual_resolution_unapproved_execute_total,告警 TradeManualResolutionUnapprovedExecute 据此触发。
	ManualResolutionAllowUnapproved bool `json:",optional"`
	// WantedSkillBook:悬赏求书求购单(kind 7,docs/design/skill-book-wanted-order-trade-escrow.md §3.9),缺省关闭。
	WantedSkillBook WantedSkillBookConf `json:",optional"`
}

// WantedSkillBookConf 是悬赏求书求购单的开关。打开它只放开 kind 7:求购单只收封卷道籍、只用流通银两,判据在
// commerce/wanted_skill_book.go,不走 ItemConfigs / CurrencyTypes / AllowInstances 的通用白名单,所以打开它不会放开别的合同种类,
// 也不需要把封卷道籍加进 ItemConfigs。前提:AssetOp.Enabled=true;trade 启动时按 TableDir 读 Skill 与 SkillScrollCraft
// 两张表校验可求的技能,读不到拒绝启动(fail-closed)。关掉之后新的发榜、揭榜回「功能未开放」,已有的求购单照常推进、照常可撤。
type WantedSkillBookConf struct {
	Enabled bool `json:",optional"`
}

// PlayerTradeConf 是游戏内当面交易防骗配置项。
type PlayerTradeConf struct {
	Mode                         string   `json:",optional"`
	ConsumableItems              []uint32 `json:",optional"`
	MaxDailyCurrencyAmount       uint64   `json:",optional"`
	MinFriendDurationMs          uint64   `json:",optional"`
	MaxReferenceDeviationPct     uint32   `json:",optional"`
	CoolingLockDurationMs        uint64   `json:",optional"`
	AllowAcquaintanceCoolingLock bool     `json:",optional"`
}

// SellerCreditConf 是卖家信用评分与防刷分策略配置项。
type SellerCreditConf struct {
	ReviewWindowMs                  uint64 `json:",optional"`
	PairScoreWindowMs               uint64 `json:",optional"`
	MaxScoredReviewsPerPairInWindow int    `json:",optional"`
	MinScoreAmountMinor             uint64 `json:",optional"`
	PostEnvChangeScoreCooldownMs    uint64 `json:",optional"`
}

// ManualResolutionCaller 是 TradeAdmin.ListManualContracts / ResolveManualContract 唯一接受的 serviceauth 调用方。
const ManualResolutionCaller = "ops-commerce"

// AssetOpConf 是通用资产通道(guild-phase2/04-asset-channel.md §S4)的开关与密钥来源。
//
// **默认关闭,而且"整段缺失 = 关闭"**:go-zero 不会下钻一个整段 optional 且未出现的嵌套结构,
// 所以没写 AssetOp 段时 Enabled 就是 false(这正是 SchemaConf.AutoMigrate 用 *bool 绕开的那个坑,
// 在这里反过来成了我们要的默认值)。这是**代码级的默认拒绝**:一份配置被抄到预发 / 生产环境时,
// 少抄或没抄这一段的结果是"通道关着",而不是"通道悄悄开着"。文档约定拦不住抄配置,这个默认值能。
//
// 本段**不含密钥值**:密钥只从 SecretEnv 指定的环境变量读(§4.32),由部署侧注入,
// 绝不写进 yaml / ConfigMap / 仓库。
//
// **Y-06 的 8 个重投循环字段仍未落。** 规格 90-consistency.md 的 Y-06 要求 AssetOpConf
// 另带 8 个重投循环字段(ReconcileIntervalMs 2000 / ReconcileBatch 100 / Workers 8 / LeaseMs 10000 /
// OpBudgetMs 2500 / MaxBackoffMs 60000 / PoisonDelayMs 3600000 / LedgerReadMinAttempts 3,
// Validate 与 NewLoop 同约束)。先加字段、等别人接线,会得到一份"改了没任何反应"的配置 ——
// 那比没有配置更危险:运维以为调小了 Workers,实际还是 8,且全程零报错。
// 接线时连同 assetop.DefaultLoopConfig() 一起落,并同步 etc/trade.yaml 与 k8s ConfigMap 三处。
// 在那之前,这些值由 internal/reconcile 的常量固定(规格 §4.37),与 scene 侧 1024 的 seq 窗口
// 是同一条正确性证明。
//
// **落地恢复的参数已落且已接线**(docs/design/landing-recovery-sync-digest.md §6.4,2026-10-15):
// 停放档 / 自动放弃 / 日对账 / 落地唤醒 / 终态行清理,键名与默认值与 guild 的 AssetOpConf 同名同值,
// 默认值的唯一事实源是 assetop.DefaultLoopConfig() 与 shared/assetopwake 的 Default*(config_test.go 守住相等)。
// 消费者:svc 的 recoveryFrom / wakeConfigFrom / cleanupConfFrom(换算成 reconcile.Recovery、assetopwake.Config、
// data.CleanupConf)。这些键**刻意不镜像**进 k8s_deploy.ps1 的 trade ConfigMap(理由与打开通道时要补的内容见包头注释)。
type AssetOpConf struct {
	// Enabled 打开资产通道:拨共享 Redis、建 scene 节点镜像、起 outbox 重投循环。
	//
	// false(默认)时装配层**根本不建**这些依赖 —— 不是"建好了但不用"。后者总会在某处漏判,
	// 而"没装配"这一种关法只有一个判点。此时浏览 / 详情 / 收藏照常,上架托管与交付一律以
	// 错误返回(reconcile.ErrSignerMissing),不会写进 outbox 之后永远投不出去。
	Enabled bool `json:",optional"`

	// SecretEnv 是签名密钥所在的**环境变量名**,不是密钥值。
	//
	// 写进配置只为让运维在 ConfigMap 上一眼看到该注入哪个变量;装配层会断言它等于代码里读的
	// svc.AssetOpSecretEnv,指到别处即拒启 —— 否则配置说一套、代码读一套,表现是"明明注入了
	// 密钥,scene 还是一律回 27008(AssetAuthFailed)"。Enabled=false 时不校验(整段可缺失)。
	SecretEnv string `json:",optional"`

	// Secret 是**保留键,永远必须留空**。
	//
	// 它存在的唯一目的:有人把密钥值贴进 yaml / ConfigMap 时**当场拒启**,而不是被 go-zero
	// 当未知键静默忽略 —— 静默忽略的代价是密钥从此留在仓库与 etcd 里,且没人知道它没生效。
	// 值不进日志、不进错误文本(AGENTS §11.3)。
	Secret string `json:",optional"`

	// ── 落地恢复(docs/design/landing-recovery-sync-digest.md §6;只在 Enabled 时校验,见 validateRecovery)──
	//
	// 段在、键缺时 go-zero 按下面的 default 回填;整段缺失时全是 0,而那时 Enabled 也是 false,没有消费者。

	// OfflineAfterAttempts 连续投递几次之后,"玩家确实没有位置"(位置键不存在)的行进入离线停放档(§6.1)。
	// 0 = 关闭停放档。默认 5:刚下线、正在过图的玩家几分钟内就回来,前几次仍按普通退避。
	OfflineAfterAttempts int `json:",default=5"`
	// OfflineBackoffMs 停放档的间隔中值(±20% 抖动)。停放档开启时必须不小于重投退避封顶 60000
	// (reconcile 的 loopMaxBackoff,否则"停放"比普通退避还勤),且不超过 24 小时(唤醒丢失时的最坏延迟)。
	OfflineBackoffMs int `json:",default=1800000"`
	// AbandonAfterDays 自动放弃的年龄门槛(§6.3):PENDING 且创建早于 now − 本值才是候选。0 = 关闭;非 0 时 ≥ 30。
	// **滚动升级**:新二进制全量上线之前必须写 0(混版窗口内旧实例的发送不推进 last_send_ms),全量之后再改回 180。
	// trade 的对侧账尚未实现(P3),放弃只终结并留痕,且只处理 TRADE_DEBIT 行(CREDIT 由存储层挡在候选之外),
	// 见 data.AssetOpRepo 的 abandonableStream 与 Abandon 的 TODO。
	AbandonAfterDays int `json:",default=180"`
	// AbandonSafetyGapMs 距该行最后一次**可能**的发送必须超过的安全间隔;自动放弃开启时 ≥ 600000(10 分钟,
	// 且远大于 trade 的租约 10s)。
	AbandonSafetyGapMs int `json:",default=3600000"`
	// AbandonBatch 一轮放弃最多处理多少行,[1, 1000]。
	AbandonBatch int `json:",default=200"`
	// AbandonIntervalMs 两轮放弃之间的间隔。
	AbandonIntervalMs int `json:",default=3600000"`
	// AuditIntervalMs 两轮日对账之间的间隔(§6.2,只读,出按类 gauge 与汇总日志)。0 = 不跑对账。
	AuditIntervalMs int `json:",default=86400000"`
	// Wake 落地唤醒订阅(shared/assetopwake,§5.3)的参数。整段可缺失,缺失或填 0 的项取 assetopwake 的默认值。
	Wake AssetOpWakeConf `json:"Wake,optional"`

	// ── 终态行清理(对齐 guild 的同名三键;data.AssetOpRepo.CleanupTerminalOps)──

	// CleanupEnabled 打开终态行清理(每个副本都跑,删除幂等,启动有随机初始延迟)。与 Enabled 独立(同 guild):
	// 通道关着时历史终态行照样要清。PENDING 与 APPLIED_PARTIAL 永不删。
	CleanupEnabled bool `json:",optional"`
	// CleanupIntervalMinutes 两轮清理的间隔。
	CleanupIntervalMinutes int `json:",default=10"`
	// TerminalRetentionDays 终态行(APPLIED / REJECTED / ABORTED / ABANDONED)保留天数。
	TerminalRetentionDays int `json:",default=30"`
}

// AssetOpWakeConf 是落地唤醒订阅的参数(shared/assetopwake.Config),与 guild 的同名结构同键同默认。
//
// 三个键都是 optional、默认值走方法(理由同 guild):整段可选的嵌套结构缺失时 go-zero 不下钻、不回填 default,
// 要做到"Wake 段没写 = 开、并发 4、超时 10s",默认值只能由读取方法给出;Enabled 用 *bool 区分"没写"(nil = 开)
// 与"显式写 false"(关)。默认值的唯一来源是 shared/assetopwake 的 DefaultConcurrency / DefaultWakeTimeout,
// 这里不另抄数字。跨副本去重窗口不开放配置(固定 assetopwake.DefaultDedupTTL,对齐 scene 侧 5 秒合并窗口,同 guild)。
// 订阅只在 AssetOp.Enabled 时装配(svc.newAssetChannel),订的是 ControlRedis 那一个实例(scene 发布在同一实例)。
type AssetOpWakeConf struct {
	// Enabled:nil(没写)或 true = 订阅;显式 false = 不订阅,PENDING 行只按原退避 / 停放档重投(只慢不错)。
	Enabled *bool `json:",optional"`
	// Concurrency 本副本同时在跑的唤醒数上限,满了直接丢(唤醒只是提示);0(没写)= assetopwake.DefaultConcurrency(4),
	// 否则 [1, 64]。
	Concurrency int `json:",optional"`
	// TimeoutMs 每次唤醒的独立超时;0(没写)= assetopwake.DefaultWakeTimeout(10s),否则 [5000, 60000]。
	// 下限必须大于单行预算 OpBudget(2500ms,reconcile 常量):剩余预算不够一整个 OpBudget 时唤醒不再开始新行,
	// 配得比它小则每次唤醒都回错误、静默退化成"从不唤醒";上限是关停时最坏要等的时长。
	TimeoutMs int `json:",optional"`
}

// On 报告是否订阅落地唤醒:没写 = 开。
func (w AssetOpWakeConf) On() bool {
	return w.Enabled == nil || *w.Enabled
}

// EffectiveConcurrency 是生效的并发上限;0(没写)取 assetopwake 的默认值。
func (w AssetOpWakeConf) EffectiveConcurrency() int {
	if w.Concurrency == 0 {
		return assetopwake.DefaultConcurrency
	}
	return w.Concurrency
}

// EffectiveTimeout 是生效的单次唤醒预算;0(没写)取 assetopwake 的默认值。
func (w AssetOpWakeConf) EffectiveTimeout() time.Duration {
	if w.TimeoutMs == 0 {
		return assetopwake.DefaultWakeTimeout
	}
	return time.Duration(w.TimeoutMs) * time.Millisecond
}

// 落地恢复与清理参数的合法区间。来历:
//   - 停放间隔下限 60000 = reconcile 的 loopMaxBackoff,上限 24h = assetop 的 maxOfflineBackoff;
//   - 放弃门槛下限 30 天、安全间隔下限 10 分钟、单轮上限 1000 与 assetop(abandon.go)同值 —— 这里先拦一道给出
//     指名的报错,assetop.NewLoop 在装配期兜底;上限只为挡住"毫秒 / 秒 / 天"配错量级;
//   - 清理的三项区间与 guild 的 validateCleanup 同值(保留期下限 7 天:太短会让运维追查拿不到近期记录)。
const (
	maxOfflineAfterAttempts   = 100
	minOfflineBackoffMs       = 60000
	maxOfflineBackoffMs       = 86400000
	minAbandonAfterDays       = 30
	maxAbandonAfterDays       = 3650
	minAbandonSafetyGapMs     = 600000
	maxAbandonSafetyGapMs     = 7 * 86400000
	maxAbandonBatch           = 1000
	minAbandonIntervalMs      = 60000
	maxAbandonIntervalMs      = 86400000
	minAuditIntervalMs        = 60000
	maxAuditIntervalMs        = 7 * 86400000
	maxWakeConcurrency        = 64
	minWakeTimeoutMs          = 5000
	maxWakeTimeoutMs          = 60000
	minCleanupIntervalMinutes = 1
	maxCleanupIntervalMinutes = 1440
	minRetentionDays          = 7
	maxRetentionDays          = 365
)

// validateRecovery 校验落地恢复参数;只在 Enabled 时调用(关着时整段可能缺失、全是 0,且没有消费者)。
// 各功能关着(OfflineAfterAttempts / AbandonAfterDays 为 0)时,它的从属参数不校验,与 assetop 的口径一致。
func (a AssetOpConf) validateRecovery() error {
	if a.OfflineAfterAttempts < 0 || a.OfflineAfterAttempts > maxOfflineAfterAttempts {
		return fmt.Errorf("AssetOp.OfflineAfterAttempts (%d) must be within [0, %d] (0 = offline parking tier disabled)",
			a.OfflineAfterAttempts, maxOfflineAfterAttempts)
	}
	if a.OfflineAfterAttempts > 0 && (a.OfflineBackoffMs < minOfflineBackoffMs || a.OfflineBackoffMs > maxOfflineBackoffMs) {
		return fmt.Errorf("AssetOp.OfflineBackoffMs (%d) must be within [%d, %d]: not below the resend backoff cap and not above 24 hours",
			a.OfflineBackoffMs, minOfflineBackoffMs, maxOfflineBackoffMs)
	}
	if a.AbandonAfterDays != 0 {
		if a.AbandonAfterDays < minAbandonAfterDays || a.AbandonAfterDays > maxAbandonAfterDays {
			return fmt.Errorf("AssetOp.AbandonAfterDays (%d) must be 0 (disabled) or within [%d, %d]: abandoning is irreversible",
				a.AbandonAfterDays, minAbandonAfterDays, maxAbandonAfterDays)
		}
		if a.AbandonSafetyGapMs < minAbandonSafetyGapMs || a.AbandonSafetyGapMs > maxAbandonSafetyGapMs {
			return fmt.Errorf("AssetOp.AbandonSafetyGapMs (%d) must be within [%d, %d]",
				a.AbandonSafetyGapMs, minAbandonSafetyGapMs, maxAbandonSafetyGapMs)
		}
		if a.AbandonBatch < 1 || a.AbandonBatch > maxAbandonBatch {
			return fmt.Errorf("AssetOp.AbandonBatch (%d) must be within [1, %d]", a.AbandonBatch, maxAbandonBatch)
		}
		if a.AbandonIntervalMs < minAbandonIntervalMs || a.AbandonIntervalMs > maxAbandonIntervalMs {
			return fmt.Errorf("AssetOp.AbandonIntervalMs (%d) must be within [%d, %d]",
				a.AbandonIntervalMs, minAbandonIntervalMs, maxAbandonIntervalMs)
		}
	}
	if a.AuditIntervalMs != 0 && (a.AuditIntervalMs < minAuditIntervalMs || a.AuditIntervalMs > maxAuditIntervalMs) {
		return fmt.Errorf("AssetOp.AuditIntervalMs (%d) must be 0 (audit disabled) or within [%d, %d]",
			a.AuditIntervalMs, minAuditIntervalMs, maxAuditIntervalMs)
	}
	w := a.Wake
	if !w.On() {
		return nil // 不订阅时其余两项没有消费者,不校验(同 guild)
	}
	if w.Concurrency < 0 || w.Concurrency > maxWakeConcurrency {
		return fmt.Errorf("AssetOp.Wake.Concurrency (%d) must be 0 (default %d) or within [1, %d]",
			w.Concurrency, assetopwake.DefaultConcurrency, maxWakeConcurrency)
	}
	if w.TimeoutMs != 0 && (w.TimeoutMs < minWakeTimeoutMs || w.TimeoutMs > maxWakeTimeoutMs) {
		return fmt.Errorf("AssetOp.Wake.TimeoutMs (%d) must be 0 (default) or within [%d, %d]: it must exceed the per-row budget OpBudget",
			w.TimeoutMs, minWakeTimeoutMs, maxWakeTimeoutMs)
	}
	return nil
}

// validateCleanup 校验终态行清理参数;只在 CleanupEnabled 时调用(与 guild 同口径)。
func (a AssetOpConf) validateCleanup() error {
	if a.CleanupIntervalMinutes < minCleanupIntervalMinutes || a.CleanupIntervalMinutes > maxCleanupIntervalMinutes {
		return fmt.Errorf("AssetOp.CleanupIntervalMinutes (%d) must be within [%d, %d]",
			a.CleanupIntervalMinutes, minCleanupIntervalMinutes, maxCleanupIntervalMinutes)
	}
	if a.TerminalRetentionDays < minRetentionDays || a.TerminalRetentionDays > maxRetentionDays {
		return fmt.Errorf("AssetOp.TerminalRetentionDays (%d) must be within [%d, %d]",
			a.TerminalRetentionDays, minRetentionDays, maxRetentionDays)
	}
	return nil
}

// RedisConf 是 go-redis 客户端的连接参数。
//
// redisFallbackPoolSize / IOTimeoutMs:ControlRedis、PlayerRedis 没写池与读写超时时的取值。与换句柄之前的 go-redis 缺省同量级
// (K8s 上 GOMAXPROCS 按 2 算),写成常量,不随 CPU limit 漂移。K8s 上 tools/scripts/k8s_deploy.ps1 从 etc/trade.yaml 镜像
// ControlRedis.PoolSizePerNode 并要求正整数,Redis 连接总账读同一个键。落地唤醒的 Pub/Sub 连接不占池名额。
const (
	redisFallbackPoolSize    = 20
	redisFallbackIOTimeoutMs = 3000
)

// EffectiveControlRedis 返回生效的控制集群配置:段里没写的池与读写超时取回落值。Validate 已要求写了 Addrs。
func (c *Config) EffectiveControlRedis() clusterredis.Config {
	control := c.ControlRedis
	if control.PoolSizePerNode == 0 {
		control.PoolSizePerNode = redisFallbackPoolSize
	}
	if control.ReadTimeoutMs == 0 {
		control.ReadTimeoutMs = redisFallbackIOTimeoutMs
	}
	if control.WriteTimeoutMs == 0 {
		control.WriteTimeoutMs = redisFallbackIOTimeoutMs
	}
	return control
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
		PoolSizePerNode: min(control.PoolSizePerNode, playerredis.MaxPoolSizePerNode),
		ReadTimeoutMs:   redisFallbackIOTimeoutMs,
		WriteTimeoutMs:  redisFallbackIOTimeoutMs,
	})
}

// ResolveSharedRedisPassword 按 SharedRedisPasswordEnv 填 ControlRedis.Password,规则见 redisauth.Apply。
// 玩家域没写 Addrs 时回落到 ControlRedis(EffectivePlayerRedis),填完之后用的也是这个口令。
// -migrate 不连 Redis,只在常驻启动时调用(trade.go)。
func (c *Config) ResolveSharedRedisPassword(lookup func(string) (string, bool)) error {
	return redisauth.Apply(c.SharedRedisPasswordEnv, lookup,
		redisauth.Target{Field: "ControlRedis.Password", Password: &c.ControlRedis.Password})
}

// MySQLConf 是 mmorpg_trade 的连接参数。
type MySQLConf struct {
	Host string `json:"Host"`
	User string `json:"User"`
	// Password 可以为空(本地免密账号);值只进 DSN,绝不打日志、不进横幅。
	Password    string `json:"Password,optional"`
	DBName      string `json:"DBName"`
	MaxOpenConn int    `json:"MaxOpenConn,default=20"`
	MaxIdleConn int    `json:"MaxIdleConn,default=5"`
	// Backend:tidb | mysql,不写就是 tidb(docs/design/player-data-tidb-scaling-plan.md §9);非法值拒启。
	Backend string `json:",default=tidb"`
	// DbPlacement:按映射拨号(docs/design/horizontal-scale-logical-db.md §8.1),没写就固定连 Host。
	DbPlacement dbplacement.Config `json:",optional"`
}

// SchemaConf 建表策略(D-14 第 4 条)。
type SchemaConf struct {
	// AutoMigrate 为 nil(没写)或 false 时常驻启动仅核对；显式迁移才跑 schemamigrate.Up;false:启动时只跑只读 Plan,
	// 发现待执行语句或需人工项即拒绝启动。
	//
	// 用 *bool 而不是 `bool json:",default=true"`:go-zero 不下钻一个整段 optional 且未出现的
	// 嵌套结构,default 标签不回填,裸 bool 会让"没写 Schema 段"变成 false(与 data_service 同一个坑)。
	// K8s 非 dev 档由 ConfigMap 显式写 false。
	AutoMigrate *bool `json:",optional"`
}

// MarketConf 是聚宝斋市场参数。
type MarketConf struct {
	// Scope ∈ {zone, global},见 ScopeZone / ScopeGlobal。不给 default:范围决定玩家能看到哪些
	// 商品,写错或漏写都必须在启动时暴露。
	Scope string `json:"Scope,optional"`
	// DefaultPageSize:请求 page_size=0 时的页长。
	DefaultPageSize uint32 `json:"DefaultPageSize,default=20"`
	// MaxPageSize:page_size 的上限,超出钳到它。
	MaxPageSize uint32 `json:"MaxPageSize,default=20"`
	// MaxPage:页码上限,防深分页扫表(OFFSET ≤ (MaxPage-1)×MaxPageSize)。
	MaxPage uint32 `json:"MaxPage,default=100"`
	// MaxFavoritesPerPlayer:每玩家收藏条数软上限。
	MaxFavoritesPerPlayer uint32 `json:"MaxFavoritesPerPlayer,default=100"`
}

// ScopeEnum 把配置里的范围字符串转成协议枚举。Validate 已保证只会是两个合法值之一。
func (m MarketConf) ScopeEnum() tradepb.MarketScope {
	switch m.Scope {
	case ScopeGlobal:
		return tradepb.MarketScope_MARKET_SCOPE_GLOBAL
	case ScopeZone:
		return tradepb.MarketScope_MARKET_SCOPE_ZONE
	default:
		return tradepb.MarketScope_MARKET_SCOPE_UNSPECIFIED
	}
}

// RequestBudget 返回一次请求内全部 I/O(home_zone 查询、MySQL、发号)共用的业务预算。
// 单次调用另有 HomeZoneLookupTimeout / StoreOpTimeout 上限,两者取先到者;串行多次调用的总和
// 由本预算封顶。Validate 保证 Timeout ≥ MinRpcTimeoutMs,结果恒为正。
func (c Config) RequestBudget() time.Duration {
	return time.Duration(c.Timeout)*time.Millisecond - InBandReplyReserve
}

// ShouldAutoMigrate 识别显式自动迁移请求；常驻入口会拒绝true，没写默认只读核对。
func (c Config) ShouldAutoMigrate() bool {
	return c.Schema.AutoMigrate != nil && *c.Schema.AutoMigrate
}

// IsRelaxedMode 报告 go-zero Mode 是否为 dev / test(与 go/login/internal/config/secrets.go 同一判据)。
// TradeAdmin.SeedListing 只在这两档可用(P1-5)。
func IsRelaxedMode(mode string) bool {
	return mode == service.DevMode || mode == service.TestMode
}

// ListenHostPort 把 ListenOn 拆成 host 与端口号。用 net.SplitHostPort 以正确处理 "[::]:50800"。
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

// Validate 做启动期整体校验(fail-fast)。conf.MustLoad / conf.Load 会自动调用它(go-zero v1.10.0)。
// 每一条拒绝的都是"进程能起来、但行为静默出错"的配置:
//   - ZoneId=0 / ListenOn 非法 / Timeout 越界 / Etcd.Hosts 为空 / Etcd.Key 非空:同 chat(契约 §2/§3、D-13);
//     Timeout 另有下限 MinRpcTimeoutMs,否则整请求预算(RequestBudget)为非正,所有 I/O 立即超时;
//   - MySQL 缺 Host/User/DBName,或 DBName 不是 mmorpg_trade:表会建进别的库(D-14 第 3 条的第一道防线);
//   - DataServiceRpc 没有目标:home_zone 查不到,浏览 / 详情 / 种子全部失败;
//   - IdSegment 未启用或开了 snowflake 回退:trade 没有 snowflake,listing_id 无号可发;
//   - Market.Scope 不在 {zone, global}:玩家可见范围不确定;
//   - 页长 / 页数 / 收藏上限 ≤ 0,或默认页长大于上限;
//   - AssetOp.Secret 非空:密钥写进了配置文件(泄漏),无论开关如何都拒;
//   - AssetOp.Enabled=true 但 SecretEnv 不是合法环境变量名:密钥来源说不清,scene 会一律回 27008。
//     "开着却签不出名"由装配层再拦一道(svc.NewServiceContext 读不到密钥即拒启);
//   - AssetOp.Enabled=true 时落地恢复参数越界(停放间隔、放弃门槛 / 安全间隔 / 批量 / 间隔、对账间隔、唤醒参数);
//   - AssetOp.CleanupEnabled=true 时清理间隔或保留期越界(与 Enabled 独立,同 guild)。
func (c *Config) Validate() error {
	if _, err := authoritysql.ParseBackend(c.MySQL.Backend); err != nil {
		return fmt.Errorf("MySQL.Backend: %w", err)
	}
	if c.ZoneId == 0 {
		return errors.New("ZoneId must be non-zero (global services on K8s use CurrentZoneId injected by the ConfigMap)")
	}
	if c.ListenOn == "" {
		return errors.New("ListenOn must not be empty")
	}
	if _, _, err := c.ListenHostPort(); err != nil {
		return err
	}
	if c.Timeout < MinRpcTimeoutMs || c.Timeout > MaxRpcTimeoutMs {
		return fmt.Errorf("Timeout (%d ms) must be within [%d, %d]: the upper bound is the router's ForwardTimeoutMs - 1000 (contract §3), "+
			"the lower bound keeps an I/O budget after reserving %v for the reply", c.Timeout, MinRpcTimeoutMs, MaxRpcTimeoutMs, InBandReplyReserve)
	}
	if len(c.Etcd.Hosts) == 0 {
		return errors.New("Etcd.Hosts must not be empty (node registration and the killswitch both depend on etcd)")
	}
	if c.Etcd.Key != "" {
		return fmt.Errorf("Etcd.Key must be empty (got %q): global services do not register a go-zero key, contract D-13", c.Etcd.Key)
	}
	if c.LeaseTTL <= 0 {
		return fmt.Errorf("LeaseTTL must be positive, got %d", c.LeaseTTL)
	}

	if c.MySQL.Host == "" || c.MySQL.User == "" || c.MySQL.DBName == "" {
		return errors.New("MySQL.Host / MySQL.User / MySQL.DBName must all be non-empty")
	}
	if c.MySQL.DBName != data.DatabaseName {
		return fmt.Errorf("MySQL.DBName must be %q (got %q): trade owns this database exclusively and its tables must not be created in another database (D-14)",
			data.DatabaseName, c.MySQL.DBName)
	}
	if c.MySQL.MaxOpenConn <= 0 || c.MySQL.MaxIdleConn <= 0 {
		return fmt.Errorf("MySQL.MaxOpenConn (%d) and MySQL.MaxIdleConn (%d) must be positive",
			c.MySQL.MaxOpenConn, c.MySQL.MaxIdleConn)
	}

	if !HasRpcTarget(c.DataServiceRpc) {
		return errors.New("DataServiceRpc must set one of Etcd.Key / Endpoints / Target: home_zone lookup and listing_id allocation both depend on data_service")
	}
	if !c.IdSegment.Enabled {
		return errors.New("IdSegment.Enabled must be true: listing_id is allocated only from ID segments (biz_tag=trade_listing), trade has no snowflake fallback")
	}

	if c.Market.Scope != ScopeZone && c.Market.Scope != ScopeGlobal {
		return fmt.Errorf("Market.Scope must be %q or %q, got %q", ScopeZone, ScopeGlobal, c.Market.Scope)
	}
	positives := []struct {
		name  string
		value uint32
	}{
		{"Market.DefaultPageSize", c.Market.DefaultPageSize},
		{"Market.MaxPageSize", c.Market.MaxPageSize},
		{"Market.MaxPage", c.Market.MaxPage},
		{"Market.MaxFavoritesPerPlayer", c.Market.MaxFavoritesPerPlayer},
	}
	for _, p := range positives {
		if p.value == 0 {
			return fmt.Errorf("%s must be positive", p.name)
		}
	}
	if c.Market.DefaultPageSize > c.Market.MaxPageSize {
		return fmt.Errorf("Market.DefaultPageSize (%d) must not exceed Market.MaxPageSize (%d)",
			c.Market.DefaultPageSize, c.Market.MaxPageSize)
	}

	// ControlRedis.Addrs 必填:缺它 = 资产通道收不到唤醒、没写 PlayerRedis 时也找不到玩家 = 托管 / 交付永远悬挂。
	// 玩家资产路径 fail-closed(AGENTS §11.3),宁可在启动期点名缺哪一段,也不要起一个"浏览能用、
	// 一上架就永远卡住"的 trade。
	if len(c.ControlRedis.Addrs) == 0 {
		return errors.New("ControlRedis.Addrs must not be empty: the asset channel subscribes to landing wakeups published by scene, " +
			"and without PlayerRedis.Addrs it also locates the player's scene by player:{id}:location")
	}
	if err := c.ControlRedis.ValidateSection(); err != nil {
		return fmt.Errorf("ControlRedis: %w", err)
	}
	if c.ControlRedis.PasswordEnv != "" {
		return errors.New("ControlRedis.PasswordEnv is not used: set the password variable name in SharedRedisPasswordEnv (startup is refused when the variable is missing)")
	}
	if err := c.PlayerRedis.ValidateSection(); err != nil {
		return fmt.Errorf("PlayerRedis: %w", err)
	}

	// 资产通道开关(§S4)。整段缺失 = 关闭,是刻意的默认拒绝,见 AssetOpConf。
	//
	// Secret 无论开关如何都必须为空:配置文件里的密钥是泄漏,不是配置。
	// 错误文本只说"必须留空",不回显任何片段。
	if c.AssetOp.Secret != "" {
		return fmt.Errorf("AssetOp.Secret must be empty: the signing secret is read only from the environment variable %s<CALLER> (§4.32), "+
			"never from yaml / ConfigMap / the repository. Delete this line and have the deployment inject that environment variable", AssetOpSecretEnvPrefix)
	}
	if c.AssetOp.Enabled && !assetOpSecretEnvPattern.MatchString(c.AssetOp.SecretEnv) {
		// **不回显这个值**。这条分支最常见的触发原因恰恰是"手滑把密钥值贴进了 SecretEnv",
		// 回显就等于把密钥抄进启动日志 —— 上面 Secret 那条特地不回显,这里回显就自相矛盾了
		// (AGENTS §11.3:真实密钥不得进日志 / 指标 / 错误响应)。只说长度与形状不符,
		// 足够定位手滑,又不泄漏内容。
		return fmt.Errorf("AssetOp.SecretEnv must be an environment variable name like %sTRADE when AssetOp.Enabled=true"+
			" (got a value of length %d with the wrong shape; its content is deliberately not echoed because it may be a secret pasted by mistake): "+
			"it declares where the secret comes from, it is not the secret value", AssetOpSecretEnvPrefix, len(c.AssetOp.SecretEnv))
	}
	// 落地恢复参数只在通道开着时有消费者(停放 / 放弃 / 对账 / 唤醒都挂在重投循环上),关着时一概不查。
	if c.AssetOp.Enabled {
		if c.Market.Scope != ScopeGlobal {
			return errors.New("the trade write path must use the global market, per-zone matching is forbidden")
		}
		for _, id := range c.Commerce.ItemConfigs {
			if id == 0 || strings.TrimSpace(c.Commerce.ItemTitles[strconv.FormatUint(uint64(id), 10)]) == "" {
				return errors.New("tradable items must have a server-side title and a valid config ID")
			}
		}
		for _, currency := range c.Commerce.CurrencyTypes {
			if !IsTradableCurrency(currency) {
				return errors.New("trade currencies allow only gold 0 and explicitly enabled diamond 1, bound currencies cannot be traded")
			}
		}
		if mode := c.Commerce.PlayerTrade.Mode; mode != "" {
			if mode != "strict_consumables" && mode != "acquaintance_locked" {
				return fmt.Errorf("Commerce.PlayerTrade.Mode (%q) must be empty, strict_consumables or acquaintance_locked", mode)
			}
			if c.Commerce.PlayerTrade.MaxReferenceDeviationPct >= 100 {
				return fmt.Errorf("Commerce.PlayerTrade.MaxReferenceDeviationPct (%d) must be less than 100", c.Commerce.PlayerTrade.MaxReferenceDeviationPct)
			}
		}
		if err := c.Commerce.SellerCredit.validate(); err != nil {
			return err
		}
		if err := c.AssetOp.validateRecovery(); err != nil {
			return err
		}
	}
	if c.Commerce.WantedSkillBook.Enabled {
		if !c.AssetOp.Enabled {
			return errors.New("Commerce.WantedSkillBook.Enabled=true requires AssetOp.Enabled=true: the reward gold and the skill book are both escrowed through the asset channel")
		}
		if strings.TrimSpace(c.TableDir) == "" {
			return errors.New("Commerce.WantedSkillBook.Enabled=true requires TableDir: posting an order validates the skill against the Skill and SkillScrollCraft tables")
		}
	}
	if c.Rmb.Enabled {
		if !c.AssetOp.Enabled || c.Mall.URL == "" {
			return errors.New("RMB consignment requires the mall and the SQL asset channel to be enabled")
		}
		for _, currency := range c.Rmb.CurrencyTypes {
			if !IsTradableCurrency(currency) {
				return errors.New("RMB consignment cannot trade bound currencies")
			}
		}
	}
	// 清理只依赖 MySQL,与通道开关独立(同 guild):关着通道时历史终态行照样要清。
	if c.AssetOp.CleanupEnabled {
		if err := c.AssetOp.validateCleanup(); err != nil {
			return err
		}
	}
	return nil
}

// HasRpcTarget 判断 zrpc 客户端配置是否指向了任何目标(etcd key / 直连端点 / target),
// 与 go/guild/internal/svc.hasRpcTarget 同一判据。
func HasRpcTarget(c zrpc.RpcClientConf) bool {
	return c.Etcd.Key != "" || len(c.Endpoints) > 0 || c.Target != ""
}

// IsTradableCurrency:交易与人民币寄售可用的币种,是取值表(shared/currencytype)的子集。只点名常量、
// 不写数字:扩白名单时不可能写出表外的值,否则 scene 会把它判成版本错位,截止为 0 的交付流将永久 RETRY。
// 绑定灵石禁售。白名单只在这里一份:配置校验与 svc 装配人民币寄售都调它。
func IsTradableCurrency(currency uint32) bool {
	return currency == currencytype.Gold || currency == currencytype.Diamond
}

func (sc SellerCreditConf) validate() error {
	const maxWindowMs uint64 = 90 * 24 * 3600 * 1000
	const maxCooldownMs uint64 = 30 * 24 * 3600 * 1000
	if sc.MaxScoredReviewsPerPairInWindow < 0 || sc.MaxScoredReviewsPerPairInWindow > 10 {
		return fmt.Errorf("Commerce.SellerCredit.MaxScoredReviewsPerPairInWindow (%d) must be within [0, 10]", sc.MaxScoredReviewsPerPairInWindow)
	}
	if sc.ReviewWindowMs > maxWindowMs {
		return fmt.Errorf("Commerce.SellerCredit.ReviewWindowMs (%d) must not exceed 90 days", sc.ReviewWindowMs)
	}
	if sc.PairScoreWindowMs > maxWindowMs {
		return fmt.Errorf("Commerce.SellerCredit.PairScoreWindowMs (%d) must not exceed 90 days", sc.PairScoreWindowMs)
	}
	if sc.PostEnvChangeScoreCooldownMs > maxCooldownMs {
		return fmt.Errorf("Commerce.SellerCredit.PostEnvChangeScoreCooldownMs (%d) must not exceed 30 days", sc.PostEnvChangeScoreCooldownMs)
	}
	return nil
}
