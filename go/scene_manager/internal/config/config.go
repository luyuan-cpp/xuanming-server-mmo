package config

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"

	"shared/authoritysql"
	"shared/clusterredis"
	"shared/playerredis"
	"shared/redisauth"
	"shared/secretenv"

	"github.com/zeromicro/go-zero/zrpc"
)

// ResolveSharedRedisPassword 按 SharedRedisPasswordEnv 填 ControlRedis.Password,规则见 redisauth.Apply。
// 玩家域没写 Addrs 时回落到控制集群那一个实例(EffectivePlayerRedis),填完之后用的也是这个口令。
func (c *Config) ResolveSharedRedisPassword(lookup func(string) (string, bool)) error {
	return redisauth.Apply(c.SharedRedisPasswordEnv, lookup,
		redisauth.Target{Field: "ControlRedis.Password", Password: &c.ControlRedis.Password})
}

// ValidateRedisSections 在建任何 Redis 客户端之前校验三段 Redis 配置,任何一条不满足即拒启(fail-closed)。
//
//   - 退役段:2026-11-12 第 2b 批起控制域与 gate 标记只走 ControlRedis(docs/design/redis-cluster-all-domains-20261110.md §5.1)。
//     嵌入的 zrpc Redis 段写了 Host,说明配置还是旧形状(K8s 上是第 6 批之前渲染的 ConfigMap):照旧形状起服,控制域会落到
//     ControlRedis 的回落地址 127.0.0.1:6379 上,所以拒启,不静默。旧的 CoreRedis 段已从 Config 删掉;旧渲染总是同时写
//     Redis.Host,这一条一并拦住。
//   - ControlRedis.PasswordEnv 不用:变量缺失时它静默落成空口令,做不到拒启。口令变量名写在 SharedRedisPasswordEnv。
//   - 控制集群是 Redis Cluster 时,玩家域必须显式写地址:玩家域是另一个集群(redis-player),回落到控制集群会让 location、
//     owner_epoch 与别的服务、C++ scene 读写的那一份分家,跨服务的 CAS 全部失效。
func (c *Config) ValidateRedisSections() error {
	if c.Redis.Host != "" {
		return errors.New("the Redis section (go-zero) is retired: control keys and gate marks live in ControlRedis " +
			"(docs/design/redis-cluster-all-domains-20261110.md §5.1); remove Redis.Host and render ControlRedis")
	}
	if err := c.ControlRedis.ValidateSection(); err != nil {
		return fmt.Errorf("ControlRedis: %w", err)
	}
	if c.ControlRedis.PasswordEnv != "" {
		return errors.New("ControlRedis.PasswordEnv is not supported: name the password variable in SharedRedisPasswordEnv " +
			"(a missing variable must refuse to start, not fall back to an empty password)")
	}
	if err := c.PlayerRedis.ValidateSection(); err != nil {
		return fmt.Errorf("PlayerRedis: %w", err)
	}
	if c.EffectiveControlRedis().Cluster && len(c.PlayerRedis.Addrs) == 0 {
		return errors.New("PlayerRedis.Addrs is required when ControlRedis is a Redis Cluster: the player domain lives on its own cluster")
	}
	return nil
}

// ResolveGateTokenSecret 按 GateTokenSecretEnv 填 GateTokenSecret(跨 zone 重定向签发 gate 令牌用),规则见 secretenv.Fill。
// 在 conf.MustLoad 之后、建依赖之前调用(scene_manager_service.go)。
func (c *Config) ResolveGateTokenSecret(lookup func(string) (string, bool)) error {
	return secretenv.Fill("GateTokenSecretEnv", c.GateTokenSecretEnv, lookup,
		secretenv.Target{Field: "GateTokenSecret", Value: &c.GateTokenSecret})
}

// OwnerAuthorityConfig configures the optional SQL owner authority store.
type OwnerAuthorityConfig struct {
	// Mode selects runtime integration: ""/"shadow" (dual-write + divergence check, non-blocking)
	// or "enforce" (fail-closed linearizable SQL gate before Kafka route commit).
	// enforce 在准入屏障做实之前启动即拒(ResolveDSN;docs/design/linearizable-owner-authority.md §7)。
	Mode         string `json:",optional"`
	DSN          string `json:",optional"`
	DSNEnv       string `json:",optional"`
	Database     string `json:",optional"`
	Backend      string `json:",optional"` // ""/"tidb" or "mysql"
	MaxOpenConns int    `json:",optional"`
	SkewMarginMs int64  `json:",optional"`
}

// Enabled reports whether SQL owner authority is configured.
func (c OwnerAuthorityConfig) Enabled() bool {
	return c.DSN != "" || c.DSNEnv != ""
}

// EffectiveMode returns "" when disabled, "enforce" when configured to enforce, or "shadow".
func (c OwnerAuthorityConfig) EffectiveMode() string {
	if !c.Enabled() {
		return ""
	}
	if c.Mode == "enforce" {
		return "enforce"
	}
	return "shadow"
}

// ResolveDSN validates OwnerAuthorityConfig and resolves its DSN via single-source env semantics.
func (c OwnerAuthorityConfig) ResolveDSN(lookup func(string) (string, bool)) (string, error) {
	if !c.Enabled() {
		return "", nil
	}
	if c.Mode != "" && c.Mode != "shadow" && c.Mode != "enforce" {
		return "", fmt.Errorf("OwnerAuthority.Mode must be empty, shadow, or enforce, got %q", c.Mode)
	}
	// enforce 的价值是 BeginTransition 设下的准入屏障(旧节点最晚可玩 < 新节点最早准入)。眼下没有任何进程续
	// owner_instance_lease,目标身份又是会被复用的 node_id 加恒为 1 的纪元,屏障恒等于当前时刻:开着它只多一个 SQL 依赖与否决点,
	// 给不出它承诺的时间保护,还容易让人据此下线 Redis 围栏。所以屏障做实之前拒启(数据覆写审计 r2 第 4 轮 r2-oa#1)。
	if c.Mode == "enforce" {
		return "", errors.New("OwnerAuthority.Mode=enforce is refused until the admit barrier is implemented: no process renews owner_instance_lease " +
			"and the scene target identity is a reusable node id with a constant instance epoch, so admit_not_before is always now " +
			"(docs/design/linearizable-owner-authority.md section 7); use shadow")
	}
	if _, err := authoritysql.ParseBackend(c.Backend); err != nil {
		return "", fmt.Errorf("OwnerAuthority.Backend: %w", err)
	}
	if c.SkewMarginMs < 0 {
		return "", fmt.Errorf("OwnerAuthority.SkewMarginMs must be >= 0, got %d", c.SkewMarginMs)
	}
	dsn := c.DSN
	if err := secretenv.Fill("OwnerAuthority.DSNEnv", c.DSNEnv, lookup,
		secretenv.Target{Field: "OwnerAuthority.DSN", Value: &dsn}); err != nil {
		return "", err
	}
	return dsn, nil
}

type Config struct {
	zrpc.RpcServerConf
	NodeID string `json:",optional"` // deprecated: kept for backward compat
	Kafka  struct {
		Brokers []string
	}

	// AllowUnsafeCrossNodeHandoff 是**开发旁路**:true 时跨节点切场景 / 已有位置的
	// 跨区重定向不再要求源 scene 先写出「已落盘」标记(player:<id>:handoff),
	// 让本地联调在 C++ 侧标记链路(收到 18 → 冻结 → 存盘 → 写标记 → 重发,已落码、
	// 尚未编译验证,cross-zone-scene-travel.md §11.2)验证通过之前也能切场景。
	// 旁路放行(无标记)时**不铸造**新 owner_epoch,只做「epoch 没被并发推进才写 location」
	// 的 CAS(同文档 §10.2 R6,理由见 logic/enterscenelogic.go requireHandoffCommitted);
	// 先看标记、后看旁路:源确实写了标记时照样走安全路径并铸造。
	// 默认 false:生产依赖标记 + epoch 两道门(cross-zone-scene-travel.md CZ-4),
	// 打开等于允许新节点读到源节点尚未落盘的状态(回档)。
	AllowUnsafeCrossNodeHandoff bool `json:",default=false"`

	// LeaveSceneHolderReleaseWaitSeconds保留等待诊断预算(秒)，不是授权释放的截止时间。
	// (docs/design/location-release-binding.md §3.2 / §3.6)。拿不到证据(当前代 handoff 标记 / 持有节点已死 /
	// 没有持有者)时保留location、回可重试错误并请持有节点释放；预算到点仍UNKNOWN继续保留。
	// 非正值(含旧负数配置)取默认600s；不得以关闭A1′或预算耗尽替代释放证明。
	// 负数/旧开发旁路配置仍可解析，但不得降低本删除入口的释放证明门槛。
	// EnterScene登录撞上未释放持有者时仍沿同一协议请求原持有者释放。
	LeaveSceneHolderReleaseWaitSeconds int64 `json:",default=600"`

	// UnqualifiedHolderRevokeGraceSeconds 是无资格持有者撤销的宽限(秒,docs/design/location-release-binding.md §17.4 第 4 条):
	// 请过持有节点释放之后,从这份 location 的等待计时起点(Redis TIME)算起过了这么久,且资格原件证明没有任何进程在当前代登记过,
	// scene_manager 才推进 owner_epoch 并删 location(logic/unqualified_holder_revoke.go)。宽限只让在途的入场登记(15s 截止)
	// 与交接冻结(70s 硬上限)先走完,正确性不依赖它。0 / 不写 = 120;写了必须在 (85, 600] 内,否则拒启
	// (ValidateUnqualifiedHolderRevokeGrace)。没有关闭开关:关掉等于让 no_qualification 的玩家永久进不了场。
	UnqualifiedHolderRevokeGraceSeconds int64 `json:",optional"`

	// DataServiceRpc 是 data_service 的 gRPC 客户端(etcd 发现,Key=dataservice.rpc)。
	// 同一个客户端查home zone与只读LookupAccountRole；后者必须携独立scene_manager密钥。
	// 配置缺失启动拒绝；AllowGateZoneAsHomeZone只保留已明确未映射的单区测试语义，不能绕角色修订核验。
	DataServiceRpc zrpc.RpcClientConf `json:",optional"`

	// AllowGateZoneAsHomeZone:没配 DataServiceRpc 时,是否把 gate zone 当玩家归属 zone。
	// 只有单 zone 部署才成立(gate zone 恒等于 home zone)。默认 false;多 zone 部署
	// 打开它 = 访客数据写进目标 zone 的库:跨 zone 传送第二条腿的 gate zone 是目标 zone,
	// 旁路会把访客记成目标 zone 归属,「未映射的传送一律拒绝」那道检查也被它整个绕过
	// (logic/home_zone.go)。**只许单 zone 本地联调用**。配了 DataServiceRpc 时本开关不起作用。
	AllowGateZoneAsHomeZone bool `json:",default=false"`

	// HomeZoneLookupTimeoutMs 是 EnterScene 里那一次 GetPlayerHomeZone 的预算(毫秒)。
	// 它串在每一次进场景上,超时按「归属未知」拒绝并让上游重试(不会退回进程 zone),
	// 所以不能给太长;默认 1500ms 与 login 的 EnterLookupTimeout 对齐。<=0 用默认值。
	HomeZoneLookupTimeoutMs int64 `json:",default=1500"`

	// ZoneId: 本进程服务、编排的 zone(docs/design/control-plane-zone-scoping-20261105.md §3.3)。
	//   - 按 C++ 约定注册进 etcd 的 SceneManagerNodeService.rpc/zone/<ZoneId>/,本 zone 的 scene / gate 只连这里的实例;
	//   - 选主锁是 scene_manager:leader:lock:{ctl:<ZoneId>},领导者的全部循环只处理这个 zone;
	//   - 只 watch SceneNodeService.rpc/zone/<ZoneId>/,内存镜像只有本 zone 的场景节点;
	//   - 只读写本 zone 的控制域键(键带 {ctl:<ZoneId>},在 ControlRedis 控制集群上)。
	// 每个有 scene / gate 节点的 zone 都必须部署至少一个 ZoneId 等于它的 scene_manager。
	ZoneId uint32 `json:",default=1"`

	// LeaseTTL: etcd lease TTL in seconds for node registration keepalive.
	LeaseTTL int64 `json:",default=60"`

	// ClusterId:部署级集群号,snowflake 17 位 worker 段的 [cluster5] 部分
	// (docs/design/node-id-overhaul-plan-20260908.md §5)。**运维按集群一次性设定,
	// 策划不碰**;默认 0 = 单集群 / 存量 id 布局。etcd 槽位前缀带 c<cluster>,两个集群
	// 共用一个 etcd 也不会撞号。必须 < 32。与 ZoneId 无关:zone 是集群内的部署单元。
	ClusterId uint32 `json:",default=0"`

	// SnowflakeCacheDir:snowflake 槽位的本地缓存目录(shared/snowflakealloc,设计稿 §3.5)。
	// 启动时 etcd 不可达、且缓存里的上次水位确认在 F(2h)内,就用缓存的槽起服并后台重试
	// 注册。留空关闭。默认相对服务工作目录(go/scene_manager/)指向仓库 run/(已 gitignore)。
	SnowflakeCacheDir string `json:",default=../../run/snowflake"`

	// LeaderLockTTLSeconds:多副本选主锁的 TTL(秒)。变更类后台循环
	// (补频道 / rebalance / 孤儿与空闲副本清理 / 自动扩缩容 / Agones 对账)
	// 只在领导者上执行;领导者失联后,其余副本最迟 ~TTL 内接管。
	// 心跳续期间隔 = TTL/3。见 internal/logic/leader_gate.go。
	// 时间约束:锁存储是 ControlRedis 控制集群句柄(shared/leader.NewUniversalStore),它按 ctx 截止时间约束 socket 读写
	// (clusterredis 缺省开 ContextTimeoutEnabled),单次续期最坏 maxCall = 续期 ctx 超时 min(2s, TTL/8)
	// (shared/leader 的 CallBudget)。自我降级要赶在锁过期之前,须 maxCall < TTL/3 且 2·TTL/3 + maxCall < TTL,
	// 对任何 TTL 都成立。默认 30s 得到 20s 降级门槛,降级最晚 22s 完成、早于 30s 过期。
	// (2026-11-12 以前锁存储是 go-zero 句柄,socket 读写不认 ctx 截止时间,maxCall = 8s,TTL 要 > 24s。)
	// 读取走 EffectiveLeaderLockTTLSeconds():分线目录的 TTL 也按它算竞选间隔(shared/leader.CampaignInterval:缺省 2s,不超过 TTL/3)。
	LeaderLockTTLSeconds int64 `json:",default=30"`

	// LeaderEligible:本副本是否参与选主。金丝雀副本必须设 false ——
	// 金丝雀靠 etcd 发现天然按实例比例分到 RPC 数据面流量,这正是想灰度的
	// 部分;但每个 zone 的领导者只有一个,金丝雀一旦当选,新版本的**编排**逻辑
	// (补频道 / rebalance / 伸缩 / 清理)会作用于整个 zone。
	// 注意:同一 zone 的副本都设 false 会导致这个 zone 无人编排(该 zone 的
	// scene_manager_is_leader 之和为 0,超过锁 TTL 应告警)。默认 true。
	LeaderEligible bool `json:",default=true"`

	// TableDir: directory containing exported table data files (JSON or binary pb).
	// Default assumes the service runs from go/scene_manager/ with repo root two levels up.
	TableDir string `json:",default=../../generated/tables"`

	// UseBinary: if true, load .pb (proto binary) table files; otherwise load .json.
	UseBinary bool `json:",default=false"`

	// WorldChannelCount: default number of channels per world scene.
	// Each channel is a separate ECS scene entity sharing the same config_id.
	// Players are assigned to the least-loaded channel. Default 1 (no split).
	WorldChannelCount int `json:",default=1"`

	// WorldChannelCountByConfId: per-confId override of WorldChannelCount.
	// Use for hot main cities / starter zones that need more copies than the
	// default, or niche maps that only need one. A value of 0 falls back to
	// WorldChannelCount. Example in yaml:
	//   WorldChannelCountByConfId:
	//     1001: 4      # big city — 4 channels
	//     1010: 1      # tutorial — 1 channel
	WorldChannelCountByConfId map[string]int `json:",optional"`

	// StrictNodeTypeSeparation: when true, main-world creation is only routed
	// to nodes whose scene_node_type is kMainSceneNode/kMainSceneCrossNode,
	// and instance creation is only routed to kSceneNode/kSceneSceneCrossNode.
	// Default true — production deployments should dedicate nodes by role.
	// Set false for dev / single-node deployments where one process hosts
	// both kinds (the filter falls back to the full zone pool).
	// Mirror co-location bypasses this filter regardless of the flag: the
	// gain from reusing the source scene's resident map/AI data beats type
	// purity, and operators opt in via source_scene_id explicitly.
	StrictNodeTypeSeparation bool `json:",default=true"`

	// NodeLoadWeightSceneCount / NodeLoadWeightPlayerCount: weights combined
	// into the per-node load score stored in scene_nodes:{ctl:<zone>}:load.
	// score = α·scene_count + β·player_count. Defaults α=1.0, β=0.01 — one
	// scene entity costs the same as ~100 players, reflecting the fact that
	// an empty scene still burns CPU on ticks/AOI scaffolding.
	// Tune β higher if your scenes are cheap and players are expensive
	// (e.g. heavy physics or per-player AI).
	NodeLoadWeightSceneCount  float64 `json:",default=1.0"`
	NodeLoadWeightPlayerCount float64 `json:",default=0.01"`

	// InstanceIdleTimeoutSeconds: seconds an empty instance is kept alive
	// before being auto-destroyed. 0 = never auto-destroy (default).
	InstanceIdleTimeoutSeconds int64 `json:",default=300"`

	// MirrorIdleTimeoutSeconds: seconds an empty *mirror* instance is kept
	// alive before auto-destroy. Mirrors are ephemeral copies of a world
	// scene — NPCs/state are re-initialized on every re-entry — so keeping
	// them around empty is pure waste. 0 = fall back to
	// InstanceIdleTimeoutSeconds (treat mirrors like normal instances).
	// Default 30s: absorbs brief disconnects / loading screens, but doesn't
	// linger. Set to a small positive number to opt into aggressive cleanup.
	MirrorIdleTimeoutSeconds int64 `json:",default=30"`

	// InstanceCheckIntervalSeconds: how often the lifecycle manager scans
	// for idle instances. Default 30s.
	InstanceCheckIntervalSeconds int64 `json:",default=30"`

	// KafkaWriteTimeoutSeconds: writer-side timeout for the single synchronous
	// Gate command produce attempt. EnterScene only commits success after
	// RequireOne broker ACK; the caller context does not cancel an already
	// queued kafka-go batch because that can return before delivery actually ends.
	// Default 5 seconds.
	// 读取走 EffectiveKafkaWriteTimeout():writer 的构造(svc)与铸造的时间预算(logic owner_epoch.go)要按同一个值算。
	KafkaWriteTimeoutSeconds int64 `json:",default=5"`

	// OwnerEpochMint: 铸造 owner_epoch 之后的落盘确认(WAITAOF,docs/design/zone-redis-regression-guard-20261022.md §4.3.2 G3b)。
	// 整块可缺省,缺省即「本地 AOF 落盘 1 份、不等副本、最多等 1500ms」。
	OwnerEpochMint OwnerEpochMintConfig `json:",optional"`

	// OwnerAuthority configures optional linearizable SQL player ownership authority
	// (docs/design/linearizable-owner-authority.md). Empty DSN/DSNEnv keeps it disabled.
	OwnerAuthority OwnerAuthorityConfig `json:",optional"`

	// PlayerRedis: 玩家域 Redis(docs/design/redis-player-store-cluster.md §5.7、§5.10):location、位置修订、离场等待、
	// 切线冷却、进场去重、owner_epoch、handoff、handoff_fence。控制域在下面的 ControlRedis,一段脚本不能跨这两个域。
	// 读取走 EffectivePlayerRedis():没写 Addrs 时指向 ControlRedis 那一个实例,只适合开发环境的单实例;控制集群是 Redis Cluster 时
	// 必须写 Addrs(ValidateRedisSections)。
	PlayerRedis playerredis.Config `json:",optional"`

	// ControlRedis: 控制集群(docs/design/redis-cluster-all-domains-20261110.md §4.1、§4.4、§5.1;2026-11-12 第 2b 批取代嵌入的 go-zero
	// Redis 段与 CoreRedis 段)。放本 zone 的全部控制域键(scene:{ctl:<z>}:*、node:{ctl:<z>}:*、世界频道、Agones 名额、选主锁……),
	// 以及跨 zone 重定向时读的目标 zone 的 gate 排空 / 停写标记 gate:{gm:<z>}:*(login 与排空脚本写在同一个集群)。
	// 句柄是 controlredis.Client(键策略 clusterredis.ControlClusterKeys,不自动重发结果未知的命令)。
	// 读取走 EffectiveControlRedis():没写 Addrs 时指向本机 127.0.0.1:6379 单实例;K8s 上由 tools/scripts/k8s_deploy.ps1 渲染集群种子。
	ControlRedis clusterredis.Config `json:",optional"`

	// SharedRedisPasswordEnv 是 ControlRedis 口令所在的环境变量名(shared/redisauth)。K8s 上口令只在 Secret 里,经 secretKeyRef 注入,
	// ConfigMap 里 ControlRedis.Password 写空串。不写 = 照用 Password 字面量(本机)。
	// 由 ResolveSharedRedisPassword 在建任何 Redis 客户端之前填好,变量缺失或为空即拒启。
	SharedRedisPasswordEnv string `json:",optional"`

	// SceneMemberReconcile: 成员集合对账的节奏与预算(logic/scene_member_reconcile.go)。整块可缺省。
	SceneMemberReconcile SceneMemberReconcileConfig `json:",optional"`

	// MirrorSourceNodeLoadCap: soft cap on the source node's scene_count
	// above which mirror requests fall back to GetBestNode instead of
	// co-locating with the source scene. 0 disables the cap (always
	// co-locate). Default 0 = no cap; operators raise it when one world
	// tends to spawn many mirrors.
	MirrorSourceNodeLoadCap int64 `json:",default=0"`

	// MirrorDedupBySource: when true, CreateScene with source_scene_id > 0
	// returns an EXISTING mirror of that source instead of allocating a new
	// one (if any). Off by default because the typical mirror use case is
	// per-player phasing where independent copies are intentional. Turn it
	// on for "shared instance" semantics (e.g. raid lockouts, world bosses
	// where the whole zone shares one mirror copy). Selection is arbitrary
	// when multiple mirrors exist; do not enable this if your gameplay
	// requires deterministic mirror identity per request.
	MirrorDedupBySource bool `json:",default=false"`

	// GateTokenSecret: HMAC-SHA256 secret shared with Gate nodes for signing
	// connection tokens during cross-zone redirect.
	GateTokenSecret string `json:",optional"`
	// GateTokenSecretEnv 是 GateTokenSecret 所在的环境变量名(K8s 上经 Secret gate-token 注入,docs/design/workload-secrets-via-k8s-secret.md);
	// ConfigMap 里 GateTokenSecret 写空串。不写 = 照用字面量(本机)。由 ResolveGateTokenSecret 在加载配置后填好,变量缺失或为空即拒启。
	GateTokenSecretEnv string `json:",optional"`

	// RequireClientEndpoint:跨 zone 重定向(RedirectToGate)下发 gate 地址时,是否要求 gate 自报了
	// 客户端可达地址 NodeInfo.client_endpoint(k8s-client-entry D78/D79,与 login 同名开关同口径)。
	//   - false(默认,podip 模式):client_endpoint 可用就下发它,否则回落集群内 endpoint(PodIP);
	//   - true(external 模式):没有可用 client_endpoint 的 gate 一律跳过,绝不把客户端连不上的
	//     PodIP 发下去;全 zone 都没有时重定向失败(ErrNoAvailableNode),不改任何状态。
	// 这只是消费方的纵深防御,生产方 gate 在 CLIENT_ENDPOINT_SOURCE=static 下缺地址会先 fail-closed 退出。
	// 上线顺序:确认所有 gate 都带 client_endpoint 之后才能翻 true;回退时先翻回 false。
	// K8s 上由 tools/scripts/k8s_deploy.ps1 按 -ClientEntryMode 写进 ConfigMap。
	RequireClientEndpoint bool `json:",default=false"`

	// MetricsListenAddr: host:port to serve Prometheus /metrics. Empty
	// disables the scrape endpoint (default). Typical prod value is
	// ":9150" — keep it off the gRPC port and scrape it via ServiceMonitor.
	MetricsListenAddr string `json:",optional"`

	// MaxRebalanceMigrationsPerTick bounds the number of world-channel
	// migrations executed per world-node-set change event. Rebalancing
	// moves empty channels (no members) toward a more uniform hash
	// distribution; large values can thrash the cluster on scale events,
	// small values slow convergence. Default 10 balances responsiveness
	// with safety. Set to 0 to disable proactive rebalancing (channels on
	// dead nodes are still re-homed by SelectOrRecoverWorldChannel on demand).
	MaxRebalanceMigrationsPerTick int `json:",default=10"`

	// RebalanceCheckIntervalSeconds: how often the LoadReporter runs a
	// periodic rebalance pass in addition to event-triggered passes.
	// Event-driven rebalance catches join/leave of world-hosting nodes,
	// but a channel can become opportunistic-migratable after its players
	// drain with no corresponding etcd event. The ticker closes that gap.
	// Default 300s (5 min). Set to 0 to disable — event-driven only.
	RebalanceCheckIntervalSeconds int64 `json:",default=300"`

	// Agones: 高密度 GameServer 容量预占。默认整体关闭 —— 不配就是接入
	// Agones 之前的行为(按 Redis 负载分数挑节点)。
	// 设计文档:docs/design/agones-scene-node-high-density.md。
	Agones AgonesConfig `json:",optional"`

	// WorldAutoscale: 大世界频道按人数自动扩缩容。默认关闭。
	// 设计文档:docs/design/world-channel-autoscale.md。
	WorldAutoscale WorldAutoscaleConfig `json:",optional"`

	// ChannelSwitch: 玩家主动切线(分线目录发布 + EnterScene 选线预检)。整块可缺省。
	// 设计文档:docs/design/world-channel-switch.md §4.5。
	ChannelSwitch ChannelSwitchConfig `json:",optional"`

	// MysteryMerchant: 神秘商人的调度(每轮挑线、掷货架,写 Redis 读模型)。整块可缺省,缺省即启用。
	// 设计文档:docs/design/mystery-merchant.md §4.4。
	MysteryMerchant MysteryMerchantConfig `json:",optional"`

	// WorldChannelRouting: 大世界自动选线策略(默认 Fill-First 软上限聚人,可切 least_loaded)。整块可缺省。
	// 设计文档:docs/design/world-map-play-v2.md §2.2。
	WorldChannelRouting WorldChannelRoutingConfig `json:",optional"`

	// WorldMapPlay: 世界地图总览读模型与双层潮汐(开服控图 / 灵潮轮转 / 今日旺地 / 神秘商人倾向)。整块可缺省。
	// 设计文档:docs/design/world-map-play-v2.md §2.3–§2.5。
	WorldMapPlay WorldMapPlayConfig `json:",optional"`

	// SceneReentryBarrierSeconds: 节点判死之后,SceneManager 允许把它名下的
	// 场景改派/销毁/清理之前必须等待的秒数。0(默认)= 用
	// constants.SceneReentryBarrier(= C++ drain 预算 + 时钟余量)。
	//
	// 这个值**只能调高不能调低**:它对应的是 C++ 老节点丢租约后仍在
	// SavePlayer 的那段 drain,调低等于把双写窗口重新打开。低于安全
	// 下限的配置会在启动时被钳回下限并打一条 Error 日志。
	// 只有在 C++ 侧真的把 kDrainBudget 调大之后,才需要在这里跟着调。
	// 调到 21 秒以上时,login 入场链的等待预算(enter_scene_retry.go 的 enterGameWaitBudget,25 秒,其中 4 秒留给屏障到点之后的
	// 清理与下一次重试)盖不满这道屏障,等不到的玩家照旧收 3023、退回选角;两边要一起调,且 login 的预算受客户端等进场通知的
	// 60 秒约束。
	SceneReentryBarrierSeconds int64 `json:",optional"`

	// KillSwitchPrefix: RPC 级热关停规则在 etcd 里的前缀(shared/killswitch)。
	// 留空即用 killswitch.DefaultPrefix(/mmorpg/killswitch/)—— 这是安全默认值:
	// 前缀下没有任何 key 就是全部放行。只有多套环境共用一个 etcd 集群、需要各自
	// 独立的止血阀时才需要改它。
	KillSwitchPrefix string `json:",optional"`

	// CleanupOrphanChannelsOnStartup: when true (default), SceneManager
	// scans Redis on fullSync for world_channels:* sets whose confId is
	// not in World.json and deletes them.
	// (2026-10-16 起不再 SCAN;2026-11-05 起只查本进程的 ZoneId,同组别的 zone 由它自己的领导者清,
	// 候选 (zone, confId) 取 world_channels:desired:{ctl:<z>} 的字段,全部是点查;覆盖范围见
	// internal/logic/orphan_cleanup.go 文件头。) This removes drift left by
	// designers dropping a map from the table without a clean tear-down.
	// Set to false in environments where you migrate maps manually or
	// share a Redis cluster across incompatible World.json versions.
	// NB: cleanup is refused when worldConfIds() returns empty (a
	// defensive check against a table-load failure nuking prod data).
	CleanupOrphanChannelsOnStartup bool `json:",default=true"`
}

// AgonesConfig 控制 SceneManager 是否通过 Agones GameServerAllocation
// 预占房间容量。
//
// 两个开关是分开的,不要合并:
//   - Enabled=false        完全不碰 Agones,选节点走原来的 Redis 负载分数。
//   - Enabled=true 且 HighDensityEnabled=false
//     走 GSA 选 GameServer,但不使用 Counters and Lists —— 一个进程一次
//     只接一个房间。可用于在 beta 能力打开之前先验证分配链路。
//   - Enabled=true 且 HighDensityEnabled=true
//     完整高密度:rooms List 参与筛选,GSA 在同一步加这次占用的条目
//     (docs/design/agones-scene-node-high-density.md §13)。
//
// Counters and Lists 在 Agones 里是 **beta** 能力,需要集群侧显式打开
// FeatureGate。所以 HighDensityEnabled 默认 false,由运维在确认 Agones
// 版本与 FeatureGate 之后再开。
//
// RevokeGoneGameServerRegistrations 与上面两个开关无关,见字段注释。
type AgonesConfig struct {
	Enabled            bool `json:",default=false"`
	HighDensityEnabled bool `json:",default=false"`

	// Namespace 是 Fleet 所在命名空间。留空则用 POD_NAMESPACE 环境变量,
	// 再不行就用 "default"。
	Namespace string `json:",optional"`

	// RoomCapacity 只用于**生成部署模板时**的参考值,SceneManager 运行时
	// 不依赖它(容量是 GameServer 对象上的 status.lists.rooms.capacity)。
	// 这里保留一个字段是为了让配置与压测结论有个落点。
	//
	// 注意:不要硬编码"一个 Scene Node 能承载多少房间"。C++ Scene Node 是
	// 单 EventLoop,实际容量必须按帧耗时、AOI、玩家数和内存压测确定
	// (压测口径见 CLAUDE.md §6)。
	RoomCapacity int64 `json:",default=0"`

	// BuildLabel 为空表示分配时不按 mmorpg.io/build 过滤。
	// 滚动升级期间通常留空,否则新旧版本会互相看不见。
	BuildLabel string `json:",optional"`

	// CounterRollbackRetries / CounterRollbackBackoffMs 控制按条目增删 rooms 列表时的乐观并发重试
	// (409 冲突是正常现象)。键名沿用 rooms 还是 Counter 时的叫法,语义见 agones.K8sAllocatorOptions。
	CounterRollbackRetries   int   `json:",default=5"`
	CounterRollbackBackoffMs int64 `json:",default=100"`

	// RequestTimeoutMs 单次 K8s API 调用超时。
	RequestTimeoutMs int64 `json:",default=5000"`

	// ReconcileIntervalSeconds: 领导者按条目对账 Agones rooms 列表与 Redis 名额记录的周期
	// (docs/design/agones-scene-node-high-density.md §13.5)。对账会删孤儿条目、补缺失条目、把改派时
	// 没转过来的名额转过来;崩溃留下的名额靠它收回,高密度模式下不要关。0 = 关闭。
	ReconcileIntervalSeconds int64 `json:",default=60"`

	// RevokeGoneGameServerRegistrations: 本 zone 的领导者拿 GameServer 列表作证据,提前撤销已经不存在的 GameServer 上的
	// 场景节点在 etcd 的登记(internal/logic/agones_gone_registration.go,docs/design/cross-zone-scene-travel.md §11.10)。
	// 与 Enabled 无关:只开 agones 编排、不接管容量时 scene 进程同样是 GameServer,崩溃后同样换新 Pod、新 IP。
	// 要 in-cluster 身份与本命名空间 gameservers 的 list 权限:k8s_deploy.ps1 在 -SceneOrchestrator agones 时写 true 并挂权限;
	// Deployment 部署与本机开发不开(那里靠 C++ 侧同机撤销,§11.9)。
	RevokeGoneGameServerRegistrations bool `json:",default=false"`
}

// WorldAutoscaleConfig 控制大世界频道按人数自动扩缩容。
//
// 口径全部**按频道**算(`instance:{sceneId}:members` 的 SCARD),不是按进程。
// 进程数量由 Agones FleetAutoscaler 管,两件事分开。
type WorldAutoscaleConfig struct {
	Enabled bool `json:",default=false"`

	// CheckIntervalSeconds: 多久跑一轮扩缩容决策。
	CheckIntervalSeconds int64 `json:",default=30"`

	// ScaleOutPlayerThreshold: 该地图**所有**频道人数都 >= 这个值才扩容。
	//
	// 要求"所有"而不是"任一":负载不均时(刚扩出来的新频道是空的、老频道
	// 还满着),按"任一"会连续触发扩容,扩出一堆空频道。
	ScaleOutPlayerThreshold int64 `json:",default=2000"`

	// ScaleInPlayerThreshold: 某频道人数 < 这个值就把它排空并销毁,
	// 玩家被强制改派到同图其它频道。
	//
	// 与扩容线之间必须留足够宽的带(默认 100 vs 2000),否则缩容把人并过去
	// 立刻触发扩容,扩容又让某个频道掉到线下 —— 自激振荡,玩家被反复改派。
	ScaleInPlayerThreshold int64 `json:",default=100"`

	// MinChannelsPerMap: 每个大世界地图保留的最小频道数。
	// **硬下限是 1**,配成 0 也会被钳回 1:缩到 0 会让该地图无法进入。
	MinChannelsPerMap int `json:",default=1"`

	// MaxChannelsPerMap: 每个大世界地图的频道数上限,防止异常流量把频道
	// 扩到失控。0 = 不限(不推荐)。到顶时只记 ERROR + 指标,不再扩。
	MaxChannelsPerMap int `json:",default=16"`

	// CooldownSeconds: 一次伸缩之后该 (zone, map) 的静默期。
	// 伸缩的效果(玩家重新分布)需要时间体现,不等就会连续误判。
	CooldownSeconds int64 `json:",default=120"`

	// DrainTimeoutSeconds: 排空标记的 TTL。进程在排空中途挂掉时标记会过期,
	// 下一轮 sweep 重新接手,不会留下永久"半死"频道。
	DrainTimeoutSeconds int64 `json:",default=300"`
}

// ChannelSwitchConfig 控制玩家主动切线(docs/design/world-channel-switch.md §4.5)。
//
// **读取一律走下面的取值方法,不要直接读字段。** 字段全部是 optional、零值即「用默认」:
// 这个块挂在 Config 上是 `json:",optional"`,yaml 整块不写时(K8s ConfigMap 由 k8s_deploy.ps1
// 生成,只镜像它认识的标量)嵌套字段的 `default=` 标签是否生效没有保证,所以默认值写在方法里,
// 不写在标签里。
type ChannelSwitchConfig struct {
	// Disabled: true = 关闭玩家主动切线。目录照常发布(switch_enabled=false,客户端整面板置灰),
	// EnterScene 对带 client_channel_pick 的分线请求回 ErrChannelUnavailable。
	// 只拦「玩家点线路面板」这一个入口,自动选线、队伍跟随、按 id 进副本都不受影响。
	Disabled bool `json:",optional"`

	// CooldownSeconds: 两次主动切线的最小间隔(秒)。0 = 取默认 10;负数 = 不设冷却。
	CooldownSeconds int64 `json:",optional"`

	// MaxPlayersPerChannel: 玩家主动选线时的每线人数上限(软上限,只拦主动选线)。
	// 0(或负数)= 跟随 WorldAutoscale.ScaleOutPlayerThreshold;两者都没配时取 2000。
	MaxPlayersPerChannel int64 `json:",optional"`

	// BusyPercent: 人数达到上限的这个百分比时目录里显示「繁忙」。0 = 取默认 60;钳到 [1,100]。
	BusyPercent int64 `json:",optional"`

	// DirectoryRefreshSeconds: 分线目录的发布周期(秒)。0 = 取默认 2;负数 = 不发布目录
	// (客户端拿不到线路列表,等于关掉列线;EnterScene 的选线预检不受它影响)。
	DirectoryRefreshSeconds int64 `json:",optional"`
}

const (
	defaultChannelSwitchCooldownSeconds   int64 = 10
	defaultChannelBusyPercent             int64 = 60
	defaultChannelDirectoryRefreshSeconds int64 = 2
	defaultChannelMaxPlayers              int64 = 2000

	// channelSwitchMaxSeconds 是冷却 / 发布周期两个秒数的上限(一天)。再长就不是「冷却」「刷新周期」
	// 而是配置笔误;钳住之后它们换算成 Redis EX(int)、目录 TTL(3 倍周期 + 一个选主竞选间隔,
	// 后者在 logic/world_channel_directory.go 另有上限)、目录里的 uint32 都不会溢出。
	channelSwitchMaxSeconds int64 = 24 * 60 * 60
)

// EffectiveCooldownSeconds 返回生效的切线冷却秒数。**返回 0 = 不设冷却**(既不查也不写冷却键);
// 配置 0 取默认 10,负数关闭,正数钳到一天。
func (c ChannelSwitchConfig) EffectiveCooldownSeconds() int64 {
	switch {
	case c.CooldownSeconds < 0:
		return 0
	case c.CooldownSeconds == 0:
		return defaultChannelSwitchCooldownSeconds
	case c.CooldownSeconds > channelSwitchMaxSeconds:
		return channelSwitchMaxSeconds
	}
	return c.CooldownSeconds
}

// EffectiveBusyPercent 返回「繁忙」线(占每线上限的百分比),恒在 [1,100]。配置 0 取默认 60。
// 下限 1:配成 0 以下若照用,空线也会显示繁忙;上限 100:再高就永远到不了,等于没有「繁忙」。
func (c ChannelSwitchConfig) EffectiveBusyPercent() int64 {
	switch {
	case c.BusyPercent == 0:
		return defaultChannelBusyPercent
	case c.BusyPercent < 1:
		return 1
	case c.BusyPercent > 100:
		return 100
	}
	return c.BusyPercent
}

// EffectiveDirectoryRefreshSeconds 返回分线目录的发布周期(秒)。**返回 0 = 不发布**;
// 配置 0 取默认 2,负数关闭,正数钳到一天。
func (c ChannelSwitchConfig) EffectiveDirectoryRefreshSeconds() int64 {
	switch {
	case c.DirectoryRefreshSeconds < 0:
		return 0
	case c.DirectoryRefreshSeconds == 0:
		return defaultChannelDirectoryRefreshSeconds
	case c.DirectoryRefreshSeconds > channelSwitchMaxSeconds:
		return channelSwitchMaxSeconds
	}
	return c.DirectoryRefreshSeconds
}

// MysteryMerchantConfig 控制神秘商人的调度(docs/design/mystery-merchant.md §4.1)。
//
// 玩法数值(间隔、停留、货架件数、折扣权重)在 MysteryMerchantRule 配置表里,不在这里:
// 这个块只放「要不要调度」「多久看一眼」这类部署侧的开关,以及仅供联调用的时间覆盖。
// 字段全部 optional、零值即「用默认」,理由同 ChannelSwitchConfig:K8s ConfigMap 只镜像它认识的标量,
// 整块缺省时嵌套字段的 `default=` 标签是否生效没有保证,所以默认值写在取值方法里。
type MysteryMerchantConfig struct {
	// Disabled: true = 不调度神秘商人。已经写下的那一轮到点自然结束,之后不再出现。
	Disabled bool `json:",optional"`

	// TickSeconds: 调度循环多久跑一拍(秒)。0 = 取默认 5;钳到 [1, 60]。
	// 它决定「整点之后最晚几秒商人出现」和「线被回收后最晚几秒换线」,与出现间隔无关。
	TickSeconds int64 `json:",optional"`

	// IntervalSecondsOverride / StaySecondsOverride: 覆盖规则表的出现间隔 / 停留时长(秒)。0 = 以表为准。
	// **只用于联调与冒烟**(例如都配 120 = 每两分钟换一轮且一直在场);生产不要配,数值以表为准。
	// 覆盖后的值照样要过规则校验(间隔 60..86400,停留 30..间隔),不过则不调度。
	IntervalSecondsOverride int64 `json:",optional"`
	StaySecondsOverride     int64 `json:",optional"`

	// SpotIdOverride: 把商人钉在 MysteryMerchantSpot 表里的这一个站位上(每轮只换线,不换位置)。0 = 不钉,照常随机。
	// **只用于联调与冒烟**:冒烟机器人只会走直线,钉在出生点旁的那个站位(id 1)它才走得到。
	// 表里没有这个 id 时不调度(记 invalid_table)。
	SpotIdOverride uint32 `json:",optional"`
}

const (
	defaultMysteryMerchantTickSeconds int64 = 5
	maxMysteryMerchantTickSeconds     int64 = 60
)

// EffectiveTickSeconds 返回调度循环的周期(秒),恒在 [1, 60]。配置 0 取默认 5。
func (c MysteryMerchantConfig) EffectiveTickSeconds() int64 {
	switch {
	case c.TickSeconds == 0:
		return defaultMysteryMerchantTickSeconds
	case c.TickSeconds < 1:
		return 1
	case c.TickSeconds > maxMysteryMerchantTickSeconds:
		return maxMysteryMerchantTickSeconds
	}
	return c.TickSeconds
}

// WorldChannelRoutingConfig 控制大世界频道的默认选线策略(docs/design/world-map-play-v2.md §2.2)。
// 零值即默认 Fill-First(优先填满最小线号至 SoftFillThreshold,全部达到后退回 least_loaded)。
type WorldChannelRoutingConfig struct {
	// PickPolicy: "" / "fill_first" = 软上限聚人; "least_loaded" = 纯最少人均衡(压测可用)。
	PickPolicy string `json:",optional"`

	// SoftFillThreshold: Fill-First 模式下单线软上限人数。0 = 取默认 200; 负数拒启。
	SoftFillThreshold int64 `json:",optional"`
}

const (
	WorldChannelPickPolicyFillFirst   = "fill_first"
	WorldChannelPickPolicyLeastLoaded = "least_loaded"

	defaultWorldChannelSoftFillThreshold int64 = 200
)

// EffectiveChannelPickPolicy 返回生效的选线策略("fill_first" 或 "least_loaded")。
func (c *Config) EffectiveChannelPickPolicy() string {
	if c.WorldChannelRouting.PickPolicy == WorldChannelPickPolicyLeastLoaded {
		return WorldChannelPickPolicyLeastLoaded
	}
	return WorldChannelPickPolicyFillFirst
}

// EffectiveChannelSoftFillThreshold 返回 Fill-First 软上限; 0 表示退化为纯 least_loaded。
func (c *Config) EffectiveChannelSoftFillThreshold() int64 {
	if c.EffectiveChannelPickPolicy() == WorldChannelPickPolicyLeastLoaded {
		return 0
	}
	if c.WorldChannelRouting.SoftFillThreshold <= 0 {
		return defaultWorldChannelSoftFillThreshold
	}
	return c.WorldChannelRouting.SoftFillThreshold
}

// ValidateWorldChannelRouting 校验选线策略与自动缩容迟滞带(防止 Fill-First 与缩容来回振荡)。
func (c *Config) ValidateWorldChannelRouting() error {
	policy := c.WorldChannelRouting.PickPolicy
	if policy != "" && policy != WorldChannelPickPolicyFillFirst && policy != WorldChannelPickPolicyLeastLoaded {
		return fmt.Errorf("WorldChannelRouting.PickPolicy must be %q or %q, got %q",
			WorldChannelPickPolicyFillFirst, WorldChannelPickPolicyLeastLoaded, policy)
	}
	if c.WorldChannelRouting.SoftFillThreshold < 0 {
		return fmt.Errorf("WorldChannelRouting.SoftFillThreshold must be >= 0, got %d",
			c.WorldChannelRouting.SoftFillThreshold)
	}
	if c.EffectiveChannelPickPolicy() == WorldChannelPickPolicyFillFirst && c.WorldAutoscale.Enabled {
		soft := c.EffectiveChannelSoftFillThreshold()
		scaleIn := c.WorldAutoscale.ScaleInPlayerThreshold
		scaleOut := c.WorldAutoscale.ScaleOutPlayerThreshold
		if scaleIn > 0 && soft < scaleIn*2 {
			return fmt.Errorf("WorldChannelRouting.SoftFillThreshold (%d) must be >= 2 * WorldAutoscale.ScaleInPlayerThreshold (%d)",
				soft, scaleIn)
		}
		if scaleOut > 0 && soft >= scaleOut {
			return fmt.Errorf("WorldChannelRouting.SoftFillThreshold (%d) must be < WorldAutoscale.ScaleOutPlayerThreshold (%d)",
				soft, scaleOut)
		}
	}
	return nil
}

// WorldMapPlayConfig 控制世界地图总览读模型与双层潮汐(docs/planning/world-map-play-v2.md §2.3–§2.5)。
// 字段全部 optional,零值即默认开服控图 [1, 34, 9000, 23007] 与野外潮汐池 [9000, 23007, 34]。
type WorldMapPlayConfig struct {
	// OpenWorldMapIds: 进总览的开放大世界地图名单,不决定先后(下发按地图 ID 升序)。空 = 默认 [1, 34, 9000, 23007]。
	OpenWorldMapIds []uint32 `json:",optional"`

	// TideCandidateMapIds: 灵潮与今日旺地轮转的野外地图池。空 = 默认 [9000, 23007, 34]。
	TideCandidateMapIds []uint32 `json:",optional"`

	// TideIntervalSeconds: 灵潮轮转周期(秒)。0 = 默认 3600; 钳到 [60, 86400]。
	TideIntervalSeconds int64 `json:",optional"`

	// TideDurationSeconds: 单轮灵潮持续时长(秒)。0 = 默认 2400; 钳到 [30, TideIntervalSeconds]。
	TideDurationSeconds int64 `json:",optional"`

	// CrowdedPlayerThreshold: 地图总人数 >= 该值判定为「热闹」。0 = 默认 8。
	CrowdedPlayerThreshold uint32 `json:",optional"`

	// MerchantTideBiasPercent: 灵潮开启时神秘商人优先落入灵潮图的概率 [0, 100]。0 = 默认 80; 负数 = 0(关闭倾向)。
	MerchantTideBiasPercent int `json:",optional"`
}

const (
	defaultWorldMapTideIntervalSeconds int64  = 3600
	minWorldMapTideIntervalSeconds     int64  = 60
	maxWorldMapTideIntervalSeconds     int64  = 24 * 60 * 60
	defaultWorldMapTideDurationSeconds int64  = 2400
	minWorldMapTideDurationSeconds     int64  = 30
	defaultWorldMapCrowdedThreshold    uint32 = 8
	defaultMerchantTideBiasPercent     int    = 80
)

var (
	defaultOpenWorldMapIds     = []uint32{1, 34, 9000, 23007}
	defaultTideCandidateMapIds = []uint32{9000, 23007, 34}
)

// EffectiveOpenWorldMapIds 返回开放大世界地图列表(去重、过滤 0)。
func (c WorldMapPlayConfig) EffectiveOpenWorldMapIds() []uint32 {
	return normalizeWorldMapIds(c.OpenWorldMapIds, defaultOpenWorldMapIds)
}

// EffectiveTideCandidateMapIds 返回灵潮与今日旺地轮转池(去重、过滤 0)。
func (c WorldMapPlayConfig) EffectiveTideCandidateMapIds() []uint32 {
	return normalizeWorldMapIds(c.TideCandidateMapIds, defaultTideCandidateMapIds)
}

func normalizeWorldMapIds(raw, fallback []uint32) []uint32 {
	src := raw
	if len(src) == 0 {
		src = fallback
	}
	seen := make(map[uint32]struct{}, len(src))
	out := make([]uint32, 0, len(src))
	for _, id := range src {
		if id == 0 {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	if len(out) == 0 {
		out = append(out, fallback...)
	}
	return out
}

// EffectiveTideIntervalSeconds 返回灵潮周期(秒),恒在 [60, 86400]。
func (c WorldMapPlayConfig) EffectiveTideIntervalSeconds() int64 {
	v := c.TideIntervalSeconds
	switch {
	case v == 0:
		return defaultWorldMapTideIntervalSeconds
	case v < minWorldMapTideIntervalSeconds:
		return minWorldMapTideIntervalSeconds
	case v > maxWorldMapTideIntervalSeconds:
		return maxWorldMapTideIntervalSeconds
	}
	return v
}

// EffectiveTideDurationSeconds 返回单轮灵潮持续时长(秒),恒在 [30, EffectiveTideIntervalSeconds]。
func (c WorldMapPlayConfig) EffectiveTideDurationSeconds() int64 {
	interval := c.EffectiveTideIntervalSeconds()
	v := c.TideDurationSeconds
	if v == 0 {
		v = defaultWorldMapTideDurationSeconds
	}
	if v < minWorldMapTideDurationSeconds {
		v = minWorldMapTideDurationSeconds
	}
	if v > interval {
		v = interval
	}
	return v
}

// EffectiveCrowdedPlayerThreshold 返回「热闹」热度档的人数阈值(恒 >= 1)。
func (c WorldMapPlayConfig) EffectiveCrowdedPlayerThreshold() uint32 {
	if c.CrowdedPlayerThreshold == 0 {
		return defaultWorldMapCrowdedThreshold
	}
	return c.CrowdedPlayerThreshold
}

// EffectiveMerchantTideBiasPercent 返回神秘商人落入当前灵潮图的概率 [0, 100]。
func (c WorldMapPlayConfig) EffectiveMerchantTideBiasPercent() int {
	switch {
	case c.MerchantTideBiasPercent < 0:
		return 0
	case c.MerchantTideBiasPercent == 0:
		return defaultMerchantTideBiasPercent
	case c.MerchantTideBiasPercent > 100:
		return 100
	}
	return c.MerchantTideBiasPercent
}

// ChannelMaxPlayers 返回玩家主动选线时的每线人数上限,恒为正。
//
// 取值顺序:ChannelSwitch.MaxPlayersPerChannel → WorldAutoscale.ScaleOutPlayerThreshold → 2000。
// 跟随扩容线的含义:自动伸缩认为「这条线该扩了」的人数,就是手动选线不再放人的人数。
// 要同时看两个配置块,所以挂在 Config 上而不是 ChannelSwitchConfig 上。
// 钳到 uint32 上限:它要原样进目录的 max_players_per_channel(uint32),也让「人数 × 100」
// 的繁忙线比较不会溢出 int64。
func (c *Config) ChannelMaxPlayers() int64 {
	limit := c.ChannelSwitch.MaxPlayersPerChannel
	if limit <= 0 {
		limit = c.WorldAutoscale.ScaleOutPlayerThreshold
	}
	if limit <= 0 {
		limit = defaultChannelMaxPlayers
	}
	if limit > math.MaxUint32 {
		limit = math.MaxUint32
	}
	return limit
}

// defaultLeaderLockTTLSeconds 是 LeaderLockTTLSeconds 配成 ≤ 0 时的取值,与该字段的 default= 标签一致。
const defaultLeaderLockTTLSeconds int64 = 30

// EffectiveLeaderLockTTLSeconds 返回生效的选主锁 TTL(秒),恒为正:配置 ≤ 0 时取默认 30。
//
// 选主接线(scene_manager_service.go)与分线目录的 TTL(logic/world_channel_directory.go
// worldChannelDirectoryTTLSeconds:要盖住一个竞选间隔,由 shared/leader.CampaignInterval 按锁 TTL 算)都从这里取。两处各自兜底的话,
// 只改其中一处,目录 TTL 就悄悄盖不住领导者让位了。
func (c *Config) EffectiveLeaderLockTTLSeconds() int64 {
	if c.LeaderLockTTLSeconds <= 0 {
		return defaultLeaderLockTTLSeconds
	}
	return c.LeaderLockTTLSeconds
}

// defaultLeaveSceneHolderReleaseWaitSeconds 是 LeaveSceneHolderReleaseWaitSeconds 为 0 时的取值,与该字段的 default= 标签一致。
const defaultLeaveSceneHolderReleaseWaitSeconds int64 = 600

// EffectiveLeaveSceneHolderReleaseWait 返回 LeaveScene 等「持有者已释放」证据的上限(docs/design/location-release-binding.md §3.6)。
// enabled恒true：配置只能调诊断预算，不能关闭防回档证明门。非正值沿默认600s兼容。
func (c *Config) EffectiveLeaveSceneHolderReleaseWait() (wait time.Duration, enabled bool) {
	seconds := c.LeaveSceneHolderReleaseWaitSeconds
	if seconds <= 0 {
		seconds = defaultLeaveSceneHolderReleaseWaitSeconds
	}
	return time.Duration(seconds) * time.Second, true
}

// UnqualifiedHolderRevokeGraceSeconds 的缺省值与取值范围(docs/design/location-release-binding.md §17.4)。
const (
	DefaultUnqualifiedHolderRevokeGraceSeconds int64 = 120
	// MinUnqualifiedHolderRevokeGraceSeconds 是下界(不含):C++ 入场登记截止 15s(role_admission_system.cpp registerDeadline)
	// + 交接冻结硬上限 70s(travel_freeze_cap.h kFreezeCap)。logic 包的跨语言用例钉住这两个 C++ 常量。
	MinUnqualifiedHolderRevokeGraceSeconds int64 = 85
	// MaxUnqualifiedHolderRevokeGraceSeconds 是上界(含),只防配错:宽限越长,卡住的玩家进不了场越久。等待计时键的 TTL
	// 按 max(诊断预算, 宽限) + 600s 余量设(logic noteLeaveReleaseWait),不靠这个上界保证宽限走完之前键还在。
	MaxUnqualifiedHolderRevokeGraceSeconds int64 = 600
)

// ValidateUnqualifiedHolderRevokeGrace 只拒绝写出来的非法值(没写 = 缺省,合法),错误文本英文并点名键。
func (c *Config) ValidateUnqualifiedHolderRevokeGrace() error {
	seconds := c.UnqualifiedHolderRevokeGraceSeconds
	if seconds != 0 && (seconds <= MinUnqualifiedHolderRevokeGraceSeconds || seconds > MaxUnqualifiedHolderRevokeGraceSeconds) {
		return fmt.Errorf("UnqualifiedHolderRevokeGraceSeconds must be in (%d, %d] (0 or unset = %d), got %d",
			MinUnqualifiedHolderRevokeGraceSeconds, MaxUnqualifiedHolderRevokeGraceSeconds, DefaultUnqualifiedHolderRevokeGraceSeconds, seconds)
	}
	return nil
}

// EffectiveUnqualifiedHolderRevokeGrace 返回生效的宽限。启动时已过 ValidateUnqualifiedHolderRevokeGrace;没经过校验的值
// (单测直接构造 Config)越界时同样取缺省值,不会比下界更短。
func (c *Config) EffectiveUnqualifiedHolderRevokeGrace() time.Duration {
	seconds := c.UnqualifiedHolderRevokeGraceSeconds
	if seconds <= MinUnqualifiedHolderRevokeGraceSeconds || seconds > MaxUnqualifiedHolderRevokeGraceSeconds {
		seconds = DefaultUnqualifiedHolderRevokeGraceSeconds
	}
	return time.Duration(seconds) * time.Second
}

// defaultKafkaWriteTimeoutSeconds 是 KafkaWriteTimeoutSeconds 配成 ≤ 0 时的取值,与该字段的 default= 标签一致。
const defaultKafkaWriteTimeoutSeconds int64 = 5

// EffectiveKafkaWriteTimeout 返回 Gate 命令同步 produce 的 writer 超时,恒为正:配置 ≤ 0 时取默认 5s。
//
// 两处要按同一个值算,所以只在这里兜底:svc 构造 kafka.Writer 的 WriteTimeout;logic 给铸造留时间预算时,
// 要把铸造之后的这一次同步写整段留出来(owner_epoch.go ownerEpochMintContext)。
func (c *Config) EffectiveKafkaWriteTimeout() time.Duration {
	seconds := c.KafkaWriteTimeoutSeconds
	if seconds <= 0 {
		seconds = defaultKafkaWriteTimeoutSeconds
	}
	return time.Duration(seconds) * time.Second
}

// 没写 Addrs 时两个域的连接口径:沿用换句柄之前 go-zero 句柄的缺省值(池 10 × GOMAXPROCS,K8s 上 GOMAXPROCS 按 2 算是 20;
// 读写 3s,取连接 4s,拨号 5s),写成常量,不随 CPU limit 漂移。段里单独写的池与超时优先(clusterredis.Config.OrDefault)。
const (
	redisFallbackAddr          = "127.0.0.1:6379"
	redisFallbackPoolSize      = 20
	redisFallbackIOTimeoutMs   = 3000
	redisFallbackPoolTimeoutMs = 4000
	redisFallbackDialTimeoutMs = 5000
)

// EffectiveControlRedis 返回生效的控制集群配置:写了 ControlRedis.Addrs 就用它,否则指向本机 127.0.0.1:6379 单实例(开发环境)。
func (c *Config) EffectiveControlRedis() clusterredis.Config {
	return c.ControlRedis.OrDefault(clusterredis.Config{
		Addrs:           []string{redisFallbackAddr},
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

// EffectivePlayerRedis 返回生效的玩家域配置:写了 PlayerRedis.Addrs 就用它,否则指向控制集群那一个实例(EffectiveControlRedis 的地址
// 与连接身份,开发环境两个域是同一个单实例)。PlayerRedis 段里单独写的池与超时在两种情况下都生效。
//
// 回落只给开发环境:K8s 上玩家域是单独的集群(redis-player),login、player_locator、data_service、C++ scene 都连它,
// 渲染必须写 Addrs。控制集群是 Redis Cluster 时不写 Addrs 由 ValidateRedisSections 拒启:回落过去 location、owner_epoch、handoff
// 就与别的服务读写的那一份分家,跨服务的 CAS 全部失效。
func (c *Config) EffectivePlayerRedis() playerredis.Config {
	control := c.EffectiveControlRedis()
	return c.PlayerRedis.OrDefault(playerredis.Config{
		Addrs:           control.Addrs,
		Cluster:         control.Cluster,
		Username:        control.Username,
		Password:        control.Password,
		DB:              control.DB,
		TLS:             control.TLS,
		PoolSizePerNode: redisFallbackPoolSize,
		DialTimeoutMs:   redisFallbackDialTimeoutMs,
		ReadTimeoutMs:   redisFallbackIOTimeoutMs,
		WriteTimeoutMs:  redisFallbackIOTimeoutMs,
		PoolTimeoutMs:   redisFallbackPoolTimeoutMs,
	})
}

// SceneMemberReconcileConfig 控制成员集合对账:只有领导者跑,每轮最多读 MembersPerRound 个成员的 location、
// 最多发 ScansPerRound 条 SSCAN,下一轮接着上一轮的位置走。详见 logic/scene_member_reconcile.go。
type SceneMemberReconcileConfig struct {
	// Disabled: true = 不对账。残留的成员没有路径会摘,实例不销毁、选线躲着它。
	Disabled bool `json:",optional"`
	// IntervalSeconds: 两轮的间隔。0 = 10,否则钳到 [1, 3600]。
	IntervalSeconds int64 `json:",optional"`
	// MembersPerRound: 每轮读 location 的成员数上限。0 = 2000,否则钳到 [1, 100000]。
	MembersPerRound int `json:",optional"`
	// ScansPerRound: 每轮 SSCAN 的条数上限(空集合也占一条)。0 = 512,否则钳到 [1, 100000]。
	ScansPerRound int `json:",optional"`
}

// 成员集合对账的缺省值与上下界。
const (
	defaultSceneMemberReconcileIntervalSeconds int64 = 10
	maxSceneMemberReconcileIntervalSeconds     int64 = 3600
	defaultSceneMemberReconcileMembersPerRound       = 2000
	defaultSceneMemberReconcileScansPerRound         = 512
	maxSceneMemberReconcilePerRound                  = 100000
)

// EffectiveInterval 返回两轮的间隔。
func (c SceneMemberReconcileConfig) EffectiveInterval() time.Duration {
	seconds := c.IntervalSeconds
	switch {
	case seconds <= 0:
		seconds = defaultSceneMemberReconcileIntervalSeconds
	case seconds > maxSceneMemberReconcileIntervalSeconds:
		seconds = maxSceneMemberReconcileIntervalSeconds
	}
	return time.Duration(seconds) * time.Second
}

// EffectiveMembersPerRound 返回每轮读 location 的成员数上限。
func (c SceneMemberReconcileConfig) EffectiveMembersPerRound() int {
	return clampSceneMemberBudget(c.MembersPerRound, defaultSceneMemberReconcileMembersPerRound)
}

// EffectiveScansPerRound 返回每轮 SSCAN 的条数上限。
func (c SceneMemberReconcileConfig) EffectiveScansPerRound() int {
	return clampSceneMemberBudget(c.ScansPerRound, defaultSceneMemberReconcileScansPerRound)
}

func clampSceneMemberBudget(value, def int) int {
	switch {
	case value <= 0:
		return def
	case value > maxSceneMemberReconcilePerRound:
		return maxSceneMemberReconcilePerRound
	default:
		return value
	}
}

// OwnerEpochMintConfig 是铸造 owner_epoch 之后的落盘确认(WAITAOF)参数
// (docs/design/zone-redis-regression-guard-20261022.md §4.3.2 G3b)。
//
// 为什么要等落盘:铸造写进 zone Redis 内存之后,EnterScene 才把新 epoch 随路由 / 重定向交给目标节点缓存。
// everysec 下 Redis 崩溃或切主会丢最近约 1 秒的写;丢的若是这次铸造,目标节点缓存着一个 Redis 里已经不存在的值:
// 它的交接标记写不出来(C++ 要求 owner_epoch 等于缓存值),从 Redis 推进的下一次铸造又会造出另一个持有者,它在新持有者
// 认领之后的第一笔存盘被写权行拒掉、丢上次存盘以来的进度。所以铸造之后先等 WAITAOF 确认,再推路由;推不出去或没确认
// 而回滚时,回滚写下的值也要确认落盘才许源端采纳(两段回执,docs/design/zone-redis-regression-guard-20261022.md §4.3.4)。
//
// 全仓只剩这一处用 WAITAOF(go/db、data_service 的存档与路由发布已随玩家数据迁 TiDB 删掉),口径就在这里:
//   - 两个份数用 *int:默认值 1 不是零值,而「显式写 0」又有合法语义 —— 两项都写 0 = 不发 WAITAOF(启动打一行 ERROR),
//     只给确实没开 AOF 的环境用。nil(没写)取默认;访问一律经 NumLocal / NumReplicas;
//   - WaitAOFTimeoutMs 0 / 不写 = 1500;实际等待取 min(本值, 请求剩余预算 − 余量),见 logic/owner_epoch.go;
//   - 取值越界由 Validate 拒绝,svc.NewServiceContext 据此拒启;开启时启动先探一次(每个主节点先写探针键再 WAITAOF),
//     失败同样拒启。
//
// K8s 上 WaitAOFNumReplicas 由 tools/scripts/k8s_deploy.ps1 按玩家域所在的 Redis 渲染:建了玩家域集群取 1(铸造的键在集群上,
// 每主至少 1 副本),落在核心单实例(只有 dev)取 0;本地 yaml 那一项保持 0 给 compose 单实例用。
type OwnerEpochMintConfig struct {
	WaitAOFNumLocal    *int `json:",optional"` // 0 | 1;nil = 1
	WaitAOFNumReplicas *int `json:",optional"` // [0, 16];nil = 0
	WaitAOFTimeoutMs   int  `json:",optional"` // [1, 2000];0 / 不写 = 1500,负数拒启
}

// OwnerEpochMint 的默认值与上界。
// 超时上界 2000:everysec 下本地确认最长约 1s,高可用下等副本刷盘与上报最坏近 2s。专用客户端读超时 = max(本值, 启动探针的等待 5s) + 1s
// (svc/owner_epoch_mint.go ownerEpochMintClientConfig)。铸造通道的池按这个上界定(svc/owner_epoch_mint.go ownerEpochMintPoolSize,
// Little 定律);yaml 里实际写的 WaitAOFTimeoutMs 算进 scene_manager_service.yaml 文件头的 Timeout 不等式(契约测试守),调大要同步 Timeout。
const (
	DefaultOwnerEpochMintWaitAOFNumLocal    = 1
	DefaultOwnerEpochMintWaitAOFNumReplicas = 0
	DefaultOwnerEpochMintWaitAOFTimeoutMs   = 1500
	MaxOwnerEpochMintWaitAOFNumReplicas     = 16
	MaxOwnerEpochMintWaitAOFTimeoutMs       = 2000
)

// NumLocal 是 WAITAOF 的 numlocal;没写(nil)= 默认 1。
func (c OwnerEpochMintConfig) NumLocal() int {
	if c.WaitAOFNumLocal == nil {
		return DefaultOwnerEpochMintWaitAOFNumLocal
	}
	return *c.WaitAOFNumLocal
}

// NumReplicas 是 WAITAOF 的 numreplicas;没写(nil)= 默认 0。
func (c OwnerEpochMintConfig) NumReplicas() int {
	if c.WaitAOFNumReplicas == nil {
		return DefaultOwnerEpochMintWaitAOFNumReplicas
	}
	return *c.WaitAOFNumReplicas
}

// WaitsForAOF 报告铸造之后要不要发 WAITAOF:两项都是 0(显式写的)才不发。
func (c OwnerEpochMintConfig) WaitsForAOF() bool {
	return c.NumLocal() > 0 || c.NumReplicas() > 0
}

// EffectiveWaitAOFTimeout 返回单次 WAITAOF 的等待上限:0 取默认 1500ms。必须先过 Validate(负数在那里拒绝)。
func (c OwnerEpochMintConfig) EffectiveWaitAOFTimeout() time.Duration {
	ms := c.WaitAOFTimeoutMs
	if ms == 0 {
		ms = DefaultOwnerEpochMintWaitAOFTimeoutMs
	}
	return time.Duration(ms) * time.Millisecond
}

// Validate 只拒绝写出来的非法值(没写 = 默认,合法),错误文本英文并点名键。
// WAITAOF 的 timeout 0 在 Redis 里是无限阻塞,所以 0 只能表示「没写」、由 EffectiveWaitAOFTimeout 换成默认值。
func (c OwnerEpochMintConfig) Validate() error {
	if local := c.NumLocal(); local != 0 && local != 1 {
		return fmt.Errorf("OwnerEpochMint.WaitAOFNumLocal must be 0 or 1, got %d", local)
	}
	if replicas := c.NumReplicas(); replicas < 0 || replicas > MaxOwnerEpochMintWaitAOFNumReplicas {
		return fmt.Errorf("OwnerEpochMint.WaitAOFNumReplicas must be in [0, %d], got %d",
			MaxOwnerEpochMintWaitAOFNumReplicas, replicas)
	}
	if t := c.WaitAOFTimeoutMs; t != 0 && (t < 1 || t > MaxOwnerEpochMintWaitAOFTimeoutMs) {
		return fmt.Errorf("OwnerEpochMint.WaitAOFTimeoutMs must be in [1, %d] (0 or unset = %d), got %d",
			MaxOwnerEpochMintWaitAOFTimeoutMs, DefaultOwnerEpochMintWaitAOFTimeoutMs, t)
	}
	return nil
}

// ChannelCountFor returns the effective world-channel count for a confId,
// honoring per-confId overrides, clamped to at least 1.
func (c *Config) ChannelCountFor(confId uint64) int {
	if c.WorldChannelCountByConfId != nil {
		for key, value := range c.WorldChannelCountByConfId {
			if value <= 0 {
				continue
			}
			parsed, err := strconv.ParseUint(key, 10, 64)
			if err == nil && parsed == confId {
				return value
			}
		}
	}
	if c.WorldChannelCount < 1 {
		return 1
	}
	return c.WorldChannelCount
}
