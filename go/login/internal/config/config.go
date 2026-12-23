package config

import (
	"fmt"
	"strings"
	"time"

	"github.com/zeromicro/go-zero/zrpc"

	"shared/accountdirectory"
	"shared/cellroute"
	"shared/clusterredis"
	"shared/contentguard"
	"shared/idsegment"
	"shared/placement"
	"shared/playerredis"
	"shared/redisauth"
	"shared/serviceauth"
)

// Config is the top-level configuration.
type Config struct {
	zrpc.RpcServerConf            // Embedded go-zero RPC config (ListenOn, Etcd, etc.)
	Node               NodeConfig `json:"Node"`
	// SharedRedisPasswordEnv 是 Node.RedisClient 与 ControlRedis 的口令所在的环境变量名(shared/redisauth)。
	// K8s 上口令只在 Secret 里,经 secretKeyRef 注入;ConfigMap 里各段的 Password 写空串。不写 = 照用 Password 字面量(本机)。
	// 由 ResolveSharedRedisPassword 在任何外部连接之前填好,变量缺失或为空即拒启。
	SharedRedisPasswordEnv string `json:",optional"`
	// ControlRedis 是控制集群(docs/design/redis-cluster-all-domains-20261110.md §4.3、§4.4、§5.1;2026-11-12 起):
	// gate 排空 / 已排空 / 停写标记(gm 族),以及排队、准入与放行锁(q 族)。
	// 键守卫是 clusterredis.ControlClusterKeys:多键命令的键必须是同一个登记过的族 tag;结果未知的命令不由客户端重发。
	// 没写 Addrs 时指向 Node.RedisClient 那一个实例(EffectiveControlRedis),开发环境与还没渲染这一段的 ConfigMap 不用改;
	// 上控制集群时写 Addrs(集群种子)+ Cluster: true。ControlRedis.PasswordEnv 不用:它在变量缺失时静默落成空口令,
	// 做不到拒启,口令变量名写在 SharedRedisPasswordEnv。
	ControlRedis clusterredis.Config `json:"ControlRedis,optional"`
	// PlayerRedis 是玩家域(player_locker、login_idempotent、login_generation),LoginRedis 是登录域(连接栅栏、登录态、设备集、
	// 账号索引、令牌、令牌家族、口令配额;docs/design/redis-player-store-cluster.md §10.2)。结构相同,部署上可以共用一个 Redis Cluster。
	// 没写 Addrs 时都指向 Node.RedisClient 那一个实例,开发环境不用改(EffectivePlayerRedis / EffectiveLoginRedis)。
	PlayerRedis      playerredis.Config `json:"PlayerRedis,optional"`
	LoginRedis       playerredis.Config `json:"LoginRedis,optional"`
	Locker           LockerConf         `json:"Locker"`
	Account          AccountConf        `json:"Account"`
	Registry         RegistryConf       `json:"Registry"`
	Timeouts         TimeoutConf        `json:"Timeouts"`
	Kafka            KafkaConfig        `json:"Kafka"`
	PlayerLocatorRpc zrpc.RpcClientConf `json:"PlayerLocatorRpc"` // player_locator gRPC client
	SceneManagerRpc  zrpc.RpcClientConf `json:"SceneManagerRpc"`  // scene_manager gRPC client
	// DataServiceRpc 是 data_service 的 gRPC 客户端(etcd 发现,Key=dataservice.rpc)。
	// 全局账号目录、PlayerId号段、home_zone与名字登记共用。保留 optional 便于旧配置
	// 报明确的域不可用；未配置时账号目录 fail-closed，不使用 Redis 权威替身。
	DataServiceRpc zrpc.RpcClientConf `json:"DataServiceRpc,optional"`
	// IdSegment 控制 PlayerId 的号段发号(docs/design/node-id-overhaul-plan-20260908.md §6)。
	// 字段语义见 shared/idsegment.Conf。**没写这块 = 号段关闭 = 发不出 PlayerId,建角一律失败**:
	// 没有回退号源(AGENTS §7 第 1 条),启动时只打一条 ERROR(svc/player_id_minter.go)。
	IdSegment idsegment.Conf `json:"IdSegment,optional"`
	// ContentGuard 是内容安全服务(go/content_guard)的调用端:建角时玩家自己起的名字先送检
	// (docs/design/rename-and-content-safety.md §6.6)。没配目标时跳过送检,只剩 playername 的内置词,仅供本机开发;
	// 缺省严格:没配目标拒启、不可达不放行;只有本机 yaml 写 Optional: true 才放宽。
	ContentGuard contentguard.Conf `json:"ContentGuard,optional"`
	// GateTokenSecret 已废弃:单个 string 无法不停服轮换,而且 gate token 与
	// 排队 token 共用同一把密钥,信任域没拆。保留字段只为让 deploy/*.yaml 与
	// tools/scripts/k8s_deploy.ps1 这些**仓外**部署产物在过渡期仍能起服
	// (ResolveSecrets 会按兼容路径读它并打 WARN)。新配置请写 Secrets 块。
	GateTokenSecret string `json:"GateTokenSecret,optional"`
	// Secrets 是按用途隔离的 HMAC 密钥集合,支持三段式不停服轮换。
	// 详见 secrets.go 的包注释。
	Secrets SecretsConf `json:"Secrets,optional"`
	// InternalAuth 是内部调用方身份声明(x-session-detail-bin)的验签策略。
	InternalAuth InternalAuthConf `json:"InternalAuth,optional"`
	// AdminAllowUnapproved:为 true 时 LoginAdmin 接受不带双人复核批准记录的写命令(docs/design/admin-identity-and-dual-control.md §5.7)。
	// 与运维口令 MMORPG_LOGIN_ADMIN_TOKEN(x-admin-token,login.go 读)同属 LoginAdmin 的准入,两道都在 handler 之前。
	// 只给本机开发:缺省 false,注销、摘孤儿角色(dry_run 除外)、重置实名都必须带后台签发的批准记录(两人不同、发起人就是 operator)。
	// 打开时启动打一行 ERROR,之后每一条不带记录的命令都打 ERROR 并计入 login_admin_unapproved_command_total(告警 LoginAdminCommandUnapproved)。
	AdminAllowUnapproved bool `json:",optional"`
	// KillSwitch 是 RPC 级热关停闸门(shared/killswitch)的配置。
	KillSwitch    KillSwitchConf `json:"KillSwitch,optional"`
	TableDir      string         `json:",default=../../generated/tables"`
	AuthProviders AuthConfig     `json:"AuthProviders,optional"` // Third-party auth provider config
	// AntiAddiction 是实名与未成年人防沉迷(anti_addiction.go)。整块缺省 = 关闭。
	AntiAddiction AntiAddictionConf `json:"AntiAddiction,optional"`
	// DevSkipAuth 是已废弃的不安全开关。保留字段只为让旧配置在启动时
	// 明确失败,不能因为结构体删字段而静默忽略、让开发者误以为仍生效。
	DevSkipAuth     bool                `json:"DevSkipAuth,optional"`
	PasswordAuth    PasswordAuthConf    `json:"PasswordAuth,optional"`
	DevPasswordAuth DevPasswordAuthConf `json:"DevPasswordAuth,optional"`
	TokenConfig     TokenConf           `json:"TokenConfig"`             // Access/refresh token settings; see TokenConf (whole block may be omitted)
	EnterChainPool  EnterChainPoolConf  `json:"EnterChainPool,optional"` // EnterGame 异步入场链的 goroutine 池,见 EnterChainPoolConf

	// LegacyGateLoginEnabled controls whether the deprecated path
	// "Client → cpp gate (TCP) → ClientPlayerLogin.Login with password /
	// third-party credentials" is still served.
	//
	// Background: ARCH §12 T+2 step. The new path (Java Gateway POST
	// /api/login → gRPC login) has been the recommended route since
	// 2026-05; the legacy path is kept as backwards compatibility with
	// throttled deprecation telemetry (legacy_login_count counter).
	// Once that counter trends below the agreed threshold per T+1 exit
	// criteria, ops flips this flag to false and the legacy branch
	// returns kLoginLegacyGateLoginDisabled, forcing the few remaining old
	// clients to fall through to /api/login (or their own retry path,
	// which typically re-resolves via /api/assign-gate).
	//
	// 判定与弃用遥测同源(clientplayerlogin.classifyLoginPath):会话头带非零 SessionId
	// = 经 cpp gate HandleGrpcNodeMessage 转发。其中 auth_type="access_token" 是新流程
	// (/api/login → assign-gate → gate 上 Login{access_token})绑定会话的必经一步,
	// 是 login_session 与设备集的唯一写入点,**不受本开关管**——拦了它,CreatePlayer /
	// EnterGame 全部回 kLoginSessionNotFound,所有客户端都进不了游戏。只有在 gate 上用
	// 口令 / 第三方凭据首认证(含空 auth_type)才是被关掉的旧路径。
	//
	// 置 false 后旧路径在认证之前拒绝(2026-10-18 起;此前在认证与账号锁之后):不调用认证器
	// (第三方 code 不被消费)、不抢账号锁、不建账号目录、不写 login_session / 设备集,
	// 翻回 true 只是改配置,无需清理。凭据真假都回 kLoginLegacyGateLoginDisabled(不标 fault;2026-12-18 前是
	// fault=1 的 kLoginUnknownError),不再先回 kLoginAccountNotFound。
	//
	// Default true preserves current behavior. Operators flip via
	// login.yaml; no restart-blocking dependency on other services.
	LegacyGateLoginEnabled bool `json:"LegacyGateLoginEnabled,default=true"`

	// Queue holds configuration for the AssignGate login queue. Disabled by
	// default so existing deployments keep the legacy "always assign" behavior;
	// flip Enabled=true once the queue path has been validated end-to-end. See
	// docs/design/login-queue-2026-05.md (added with this feature).
	Queue QueueConf `json:"Queue,optional"`

	// HomeZone 控制「按 data_service 的 player_route 映射修正 zone」的两条链
	// (internal/logic/pkg/homezone 包注释)。整块可缺省,缺省 = 角色列表刷新开、
	// 进游戏重定向关(见 HomeZoneConf 各字段)。
	HomeZone HomeZoneConf `json:"HomeZone,optional"`

	// Placement 决定新角色的存档落点:本地域的 StorageShards 个存档库里按 player_id 取模选一个
	// (docs/design/player-data-tidb-scaling-plan.md §7.2)。必填:没配 StorageShards 拒绝启动(PlacementConf.Validate);
	// 标成 optional 只是让缺席时报出点名的错误,而不是 go-zero 的通用缺键错误。
	Placement PlacementConf `json:"Placement,optional"`

	// CellRoute configures optional 4096-slot deterministic Region->Cell compute/ingress routing
	// (docs/design/region-cell-routing-alignment.md). Empty Mode disables it.
	CellRoute cellroute.Conf `json:"CellRoute,optional"`

	// RequireClientEndpoint 控制下发 gate 地址时是否**必须**用 gate 自报的客户端可达地址
	// (NodeInfo.client_endpoint,集群外入口 D78/D79,规则见 shared/clientendpoint.Select)。
	//
	//   - false(默认,podip 模式与滚动过渡期):gate 没自报就回落 endpoint(PodIP),与改动前一致;
	//   - true(external 模式):没自报客户端地址的 gate 直接跳过,不再把集群外连不上的 PodIP 发给玩家。
	//
	// 这是消费方的纵深防御,不是主闸:生产方(gate 进程)在 external 模式下缺地址会直接起不来。
	// 打开顺序:确认 etcd 里本 zone 所有 gate 都带 clientEndpoint 之后再置 true;回退时先把它置回 false。
	// 置 true 而 gate 全都缺地址 = 本 zone 无 gate 可分,登录整体失败(mmorpg_client_endpoint_select_total
	// {result="rejected"} 会持续增长)。K8s 下由 k8s_deploy.ps1 按 -ClientEntryMode 写进 ConfigMap。
	RequireClientEndpoint bool `json:"RequireClientEndpoint,default=false"`

	// GateDrain 是 gate 排空判定循环(loginqueue.StartGateDrainMonitor)的参数:已标
	// 标了排空(gate:{gm:<zone>}:<id>:draining)的 gate 在线掉到阈值或等到期限后,由它写上 drained 标记(…:drained),
	// k8s_gate_drain.ps1 看到标记才删 Pod(集群外入口 D87)。
	//
	// **刻意不标 optional**:go-zero 对整块缺失的 optional 结构体不填内层 default(见 KillSwitchConf),
	// 而 K8s 的 login ConfigMap 由 k8s_deploy.ps1 另写模板、不含这一块。标了 optional,集群上就会拿到
	// 零值 Interval = 监控关闭,drained 永远等不到。不标 optional 且内层字段全带 default 时,go-zero
	// 判定该结构体「非必填」,整块缺失 = 全部取默认值(gate_drain_conf_test.go 钉住这一点)。
	GateDrain GateDrainConf `json:"GateDrain"`
}

// GateDrainConf 是 gate 排空判定的参数,判定逻辑与标记语义见 loginqueue/gatedrain_monitor.go。
//
// **每个字段都必须带 default**:任一字段变成必填,整块缺失的旧配置(包括 K8s ConfigMap)会起服失败;
// 变成 optional 不带 default,缺失时拿零值。两种都会让 Config.GateDrain 的「缺省即默认值」失效。
type GateDrainConf struct {
	// Interval 是判定周期。<=0 关闭监控(启动时打 ERROR):drained 永远不出现,排空脚本只能等到超时。
	// 每轮一次 etcd 前缀读 + 每台 gate 一次 Redis GET,5s 对 etcd / Redis 都可忽略。
	Interval time.Duration `json:"Interval,default=5s"`
	// DrainedBelowPlayers:在线数 <= 它即判定排空。默认 0 = 必须一个人都不剩。
	DrainedBelowPlayers uint32 `json:"DrainedBelowPlayers,default=0"`
	// Deadline:从标 draining 起等这么久,无论还剩多少人都判定可缩容(理由记 deadline,打 ERROR);
	// 0 = 永不因超时放行,只认人走干净。判定只产出信号,删不删 Pod 仍由运维带不带 -DeletePod 决定。
	//
	// 默认 25m 必须**小于** draining 标记的 TTL(k8s_gate_drain.ps1 -DrainTtlSeconds,默认 1800s)
	// 与脚本的等待上限(-WaitTimeoutSeconds,默认 1800s):期限不早于 TTL 时 draining 先过期,
	// 这台 gate 重新接客,drained 永远等不到。调小脚本的 TTL 时同步调小这里。
	Deadline time.Duration `json:"Deadline,default=25m"`
	// Migrate 是排空时把在线连接主动迁到同 zone 其他 gate 的参数(docs/design/gate-drain-session-migration.md)。
	// 同样不标 optional、每个字段都带 default:整块缺失时取默认值,即迁移开启、每台每秒 20 人。
	Migrate GateDrainMigrateConf `json:"Migrate"`
}

// GateDrainMigrateConf 是排空迁移的参数。只配在 login 这一处:gate 从 login 每拍下发的 GateDrainMigrationEvent 里拿速率与租期,
// 不另配(设计文档 §4.6)。
type GateDrainMigrateConf struct {
	// Enabled:排空判定是否给排空中的 gate 发迁移许可,以及 RequestGateMigration 是否签票。
	// 默认开(设计文档 §12 第 1 条,负责人 2026-11-12 定「不等以后」):客户端与 robot 都已在成功进场后把跳数清零,
	// 逐台换 gate 时同一个玩家被迁多次不会撞上 3 跳熔断。不开的话 gate 重启只能等玩家自己下线,到期断开。
	// 置 false 是应急开关:最多一个许可租期(3 × Interval)所有 gate 停止迁移;之后到达的签票请求回 DISABLED。
	Enabled bool `json:"Enabled,default=true"`
	// RatePerSecond:每台排空中的 gate 每秒最多发起的迁移数。每迁一个人的负载等于一次普通短重连
	// (Login + EnterGame + scene 换会话入场)。定为 20(设计文档 §12 第 2 条):按容量模型一台 gate 约 4500 人、约 4 分钟迁完,
	// 远小于 25 分钟的排空期限;一台 gate 人数超过 20 × 期限的一半(约 1.5 万)时再调大。
	// 0 等同关闭(gate 收到 rate=0 立即停)。
	RatePerSecond uint32 `json:"RatePerSecond,default=20"`
	// StartAfter:标记 draining 之后等多久才开始迁移,留给玩家自然下线。0 = 立即开始。
	StartAfter time.Duration `json:"StartAfter,default=0s"`
}

// PlacementConf 决定新角色的存档落点(docs/design/player-data-tidb-scaling-plan.md §7.2)。
// 建角恒在同一次 RegisterPlayerZone 里写落点:go/db 对没有落点的角色一律拒绝认领。落点写进目录之后只认目录,
// 这里的配置只影响以后新建的号。
//
// 存档库和区脱钩:区(home_zone)是玩法分组、会别名合服;存档库是物理落点、会整库搬集群,两者不再互相推导。
// 每个地域固定 StorageShards 个存档库 player_store_{1000000 + Region×1000 + 片号}_db,新号按 player_id 取模选库
// (placement.RegionStorageIDForPlayer),和 login 所在的区(Node.ZoneId)无关。zone_{n}_db 不再放新号。
type PlacementConf struct {
	// Region 是本地域存档库的地域编号(k8s_deploy.ps1 的 -Region),上线后不能改;0 只给 dev、test。缺省与 data_service
	// 发号器的地域码(Issuer.Region)相同,发号器换码之后两者不同:换码只换发号码,存档库编号不变(docs/ops/id-issuer-runbook.md §4.5)。
	Region uint32 `json:"Region,optional"`
	// StorageShards 是本地域的存档库数 K(1..1000),必填。上线后不能改:K 一变小,落在后面那些库里的老号就不在
	// go/db、data_service 的库名清单里了。K8s 由 k8s_deploy.ps1 的 -Region / -PlayerStoreShards 渲染。
	StorageShards uint32 `json:"StorageShards,optional"`
}

// Validate 在启动时核对地域码与存档库数;不合法就拒绝启动,不建出落到错误库的角色。
func (c PlacementConf) Validate() error {
	if c.StorageShards == 0 {
		return fmt.Errorf("Placement.StorageShards is required: the number of player store databases of region %d (1..%d)",
			c.Region, placement.RegionStorageStride)
	}
	return placement.ValidateRegionStorage(c.Region, c.StorageShards)
}

// StorageIDForNewPlayer 返回建角时要传给 RegisterPlayerZone 的 storage_id:本地域的 K 个存档库里按 player_id 取模。
// 发号打散之后 player_id 均匀,取模就是均匀分布;落点写进目录之后只认目录,不再按这条公式算。
func (c PlacementConf) StorageIDForNewPlayer(playerID uint64) (uint32, error) {
	return placement.RegionStorageIDForPlayer(c.Region, c.StorageShards, playerID)
}

// 没写 Addrs、Node.RedisClient 也没写对应项时,玩家域与登录域连接的口径:go-redis 对单实例的缺省值
// (读写 3s、取连接 4s、拨号 5s),池按 K8s 上 GOMAXPROCS = 2 算。写成常量,不随 CPU limit 漂移。
const (
	redisDomainFallbackPoolSize      = 20
	redisDomainFallbackIOTimeoutMs   = 3000
	redisDomainFallbackPoolTimeoutMs = 4000
	redisDomainFallbackDialTimeoutMs = 5000
)

// EffectivePlayerRedis 返回生效的玩家域配置:写了 PlayerRedis.Addrs 就用它,否则指向 Node.RedisClient 那一个实例。
func (c *Config) EffectivePlayerRedis() playerredis.Config {
	return c.PlayerRedis.OrDefault(c.redisDomainFallback())
}

// EffectiveLoginRedis 返回生效的登录域配置:写了 LoginRedis.Addrs 就用它,否则指向 Node.RedisClient 那一个实例。
func (c *Config) EffectiveLoginRedis() playerredis.Config {
	return c.LoginRedis.OrDefault(c.redisDomainFallback())
}

// EffectiveControlRedis 返回生效的控制集群配置:写了 ControlRedis.Addrs 就用它,否则指向 Node.RedisClient 那一个实例
// (地址、口令、库号、超时与连接池跟着它;段里单独写的池与超时优先,见 clusterredis.Config.OrDefault)。
func (c *Config) EffectiveControlRedis() clusterredis.Config {
	return c.ControlRedis.OrDefault(c.redisDomainFallback())
}

// ResolveSharedRedisPassword 按 SharedRedisPasswordEnv 填 Node.RedisClient 与 ControlRedis 的口令,
// 规则见 redisauth.Apply。玩家域、登录域与控制集群没写 Addrs 时回落到 Node.RedisClient(redisDomainFallback),填完之后它们用的
// 也是这个口令。
func (c *Config) ResolveSharedRedisPassword(lookup func(string) (string, bool)) error {
	return redisauth.Apply(c.SharedRedisPasswordEnv, lookup,
		redisauth.Target{Field: "Node.RedisClient.Password", Password: &c.Node.RedisClient.Password},
		redisauth.Target{Field: "ControlRedis.Password", Password: &c.ControlRedis.Password},
	)
}

func (c *Config) redisDomainFallback() playerredis.Config {
	return redisConfAsDomain(c.Node.RedisClient)
}

// redisConfAsDomain 把 Node 段的一个 RedisConf(单实例)换成域客户端的配置;没写的池与超时取 redisDomainFallback* 常量。
// 负的 PoolSize 原样带过去,由 clusterredis.Config.Validate 在建客户端时拒绝。
func redisConfAsDomain(r RedisConf) clusterredis.Config {
	poolSize := r.PoolSize
	if poolSize == 0 {
		poolSize = redisDomainFallbackPoolSize
	}
	return clusterredis.Config{
		Addrs:           []string{r.Host},
		Password:        r.Password,
		DB:              int(r.DB),
		PoolSizePerNode: poolSize,
		DialTimeoutMs:   durationMsOr(r.DialTimeout, redisDomainFallbackDialTimeoutMs),
		ReadTimeoutMs:   durationMsOr(r.ReadTimeout, redisDomainFallbackIOTimeoutMs),
		WriteTimeoutMs:  durationMsOr(r.WriteTimeout, redisDomainFallbackIOTimeoutMs),
		PoolTimeoutMs:   redisDomainFallbackPoolTimeoutMs,
	}
}

func durationMsOr(d time.Duration, fallbackMs int) int {
	if d <= 0 {
		return fallbackMs
	}
	return int(d.Milliseconds())
}

// ValidateRedisDomains 校验配置文件里写出来的 PlayerRedis / LoginRedis / ControlRedis 三段,在任何外部连接之前调用。
func (c *Config) ValidateRedisDomains() error {
	if err := c.PlayerRedis.ValidateSection(); err != nil {
		return fmt.Errorf("PlayerRedis: %w", err)
	}
	if err := c.LoginRedis.ValidateSection(); err != nil {
		return fmt.Errorf("LoginRedis: %w", err)
	}
	if err := c.ControlRedis.ValidateSection(); err != nil {
		return fmt.Errorf("ControlRedis: %w", err)
	}
	if c.ControlRedis.PasswordEnv != "" {
		return fmt.Errorf("ControlRedis.PasswordEnv is not used: name the variable in SharedRedisPasswordEnv (a missing variable then refuses to start)")
	}
	return nil
}

// ValidateGlobalAuthority在任何外部连接之前校验全球建角与SQL目录调用前提。
// Login不另造TiDB开关：真实强SQL/已核ready由DS正式门禁负责，Login必须指向该DS而不能静默降级。
func (c *Config) ValidateGlobalAuthority(getenv func(string) string) error {
	if c.Node.ZoneId == 0 {
		return fmt.Errorf("global login needs a non-zero Node.ZoneId: it is the home zone written for new players")
	}
	rpc := c.DataServiceRpc
	target := strings.TrimSpace(rpc.Target) != ""
	for _, endpoint := range rpc.Endpoints {
		target = target || strings.TrimSpace(endpoint) != ""
	}
	if strings.TrimSpace(rpc.Etcd.Key) != "" {
		for _, host := range rpc.Etcd.Hosts {
			target = target || strings.TrimSpace(host) != ""
		}
	}
	if !target {
		return fmt.Errorf("global login must configure an explicit DataServiceRpc target and must not fall back to the legacy Redis account store or home directory")
	}
	if getenv == nil {
		return fmt.Errorf("global login is missing the environment reader for the account directory secret")
	}
	if _, err := serviceauth.New(map[string]string{"login": getenv(accountdirectory.SecretEnv)}); err != nil {
		return fmt.Errorf("global login has an invalid %s: %w", accountdirectory.SecretEnv, err)
	}
	return nil
}

// HomeZoneConf 是合服后 zone 归属修正的开关。
//
// 两个开关的默认方向**刻意不同**:
//
//   - 角色列表刷新(RefreshRoleListDisabled)沿用 KillSwitchConf 的纪律:go-zero 对整块
//     缺失的 optional 结构体**不会**递归填内层 default,所以反向命名,零值 = 开着。
//     它是合服后的**主修正机制**:客户端按刷新后的 zone_id 选区,直接连到归属 zone 的
//     gate,根本不需要重定向。
//   - 进游戏重定向(RedirectOnEnterEnabled)正向命名,零值 = 关。它依赖客户端实现
//     SceneClientPlayerCommonRedirectToGate(msg 124:断开当前 gate、连 target_ip:port、
//     首包 ClientTokenVerifyRequest、再走 Login + EnterGame)。EnterGame RPC 在触发重定向
//     时已经回了成功并清掉登录会话,客户端若只是把 124 打个日志(Unity 端目前就是这样),
//     玩家就卡在源 zone 的 gate 上既进不了场景也无法重试。**必须等客户端实现了 124 才能
//     置 true**;参考实现见 robot/pkg/redirect.go(FollowRedirect)与
//     robot/logic/handler/scene_client_player_common_redirect_to_gate.go。
//
// 关掉角色列表刷新只在 homezone 自身出问题需要止血时用;关掉后 login 退回修复前行为
// (角色列表报建角 zone),不会拒绝任何请求。
type HomeZoneConf struct {
	// RefreshRoleListDisabled=true:Login 返回的角色列表不再用映射覆盖 zone_id。
	RefreshRoleListDisabled bool `json:"RefreshRoleListDisabled,default=false"`
	// RedirectOnEnterEnabled=true:EnterGame 按归属 zone 触发 scene_manager 的跨区重定向。
	// 默认 false —— 客户端实现 msg 124 之前不许打开(见类型注释)。即使打开,也只对
	// 「首次登录且 player_locator 里没有在场 scene」的请求生效:重连 / 顶号必须回到
	// 原来的 scene,不能被归属 zone 覆盖(entergamelogic.go homeZoneOverrideAllowed)。
	RedirectOnEnterEnabled bool `json:"RedirectOnEnterEnabled,default=false"`
	// RoleListLookupTimeout 是 Login 角色列表那一次 BatchGetPlayerHomeZone 的预算;
	// 0 = homezone.DefaultRoleListLookupTimeout(500ms)。登录链路上串行的一跳,
	// 超时按失败处理(保留建角 zone),宁可偶尔给旧 zone 也不拖慢所有登录。
	// 同一个值也用于角色列表缺名回源 BatchGetPlayerName(loginlogic.go fillMissingRoleNames):
	// 两次查询串行、各自计时(不是共享一份预算)。全部有名的账号仍只有一跳;
	// 缺名账号(B3a 之前建的老角色)最坏 2×该值,调大时按双倍估算登录延迟。
	RoleListLookupTimeout time.Duration `json:"RoleListLookupTimeout,optional"`
	// EnterLookupTimeout 是 EnterGame 那一次 GetPlayerHomeZone 的预算;
	// 0 = homezone.DefaultEnterLookupTimeout(1.5s)。EnterGame 链路本身是异步的
	// (5 分钟预算),可以比角色列表宽松。
	EnterLookupTimeout time.Duration `json:"EnterLookupTimeout,optional"`
	// RegisterTimeout 是 CreatePlayer 写 player_route 映射(RegisterPlayerZone)的预算;
	// 0 = homezone.DefaultRegisterTimeout(800ms)。这条写失败建角**整体失败**(createplayerlogic.go)。
	// 它是建角截止分摊里这一跳的上限与下限(login/internal/logic/pkg/createbudget):拿不满它就不发;
	// 启动时核对「本地余量 + 各跳上限 + 跳间间隙 ≤ Timeout」,调大到放不下就拒绝启动(login.go)。
	RegisterTimeout time.Duration `json:"RegisterTimeout,optional"`
}

// QueueConf controls the login queue (Redis ZSET-backed) that throttles
// AssignGate when a zone's gates are at capacity.
//
// Knobs are deliberately conservative:
//   - DispatchInterval too low burns Redis QPS for no benefit (gate
//     PlayerCount only refreshes every 10s via etcd anyway).
//   - AdmitTTL 是放行槽等客户端来取的时限,也是没人来取时在途占位的寿命(默认 60s)。
//     取走之后、以及快速通道当场交票之后,占位只再留 20s:那是代码常量
//     loginqueue.defaultHandoffGrace,不是配置,依据见该常量的注释(G4b-G)。
//     占位键的整键 TTL 只增不减(剩余不足本副本的 max(AdmitTTL, 20s) + 1min 才续),排队开着时
//     也可以滚动调整它;调小之后,已续上的较大整键 TTL 要自然走完才收敛(见 loginqueue.admittedKeyTTL)。
//   - 区容量不在这里配(2026-11-10 起):只有区服目录 zone_config.capacity 一个来源,经 etcd 发布给本区 login
//     (loginqueue/capacity.go、zonepolicy 包)。此前这里的 ZoneCapacityOverride 与网关的区服目录各写一份,已删。
//   - SoftCapMultiplier (e.g. 1.5) is the headroom factor applied to the
//     largest observed PlayerCount while the zone policy cannot be read,
//     so freshly-deployed zones aren't capped at "current load".
//   - DispatcherLockKey 是出队 leader 锁键的**前缀**,实际锁键是
//     <DispatcherLockKey>:{q:<Node.ZoneId>}(loginqueue.ZoneDispatcherLockKey,与本 zone 的排队键同槽),
//     每个 zone 一个 leader。dispatcher 只看得见本 zone 的 gate,锁的范围必须与之相同。
//     2026-10-12 以前它就是锁键本身、全服一把,多 zone 共用 Redis 时只有 leader 所在
//     zone 出队(G1b)。默认值没变,旧配置无需改动;Queue.Enabled=true 时它不能为空、
//     Node.ZoneId 不能为 0,否则起服失败。同一 zone 的所有 login 副本必须配同一个值,
//     配得不一样就是两把互不相干的锁,该 zone 长期双 leader。
//   - Queue.Enabled=true 时 DispatchInterval、DispatcherLockTTL 必须为正(loginqueue.NewDispatcher
//     校验),否则起服失败。default=1s / 30s 只在键缺省时生效,显式写 0s 不会回落到默认值。
//     (2026-10-15 补注)QueueEntryTTL 同样必须为正,AdmitTTL 不小于 1ms(放行脚本的 SET PX 取整到毫秒;
//     loginqueue.ValidateTTLs,initLoginQueue 校验),否则起服失败;default=60s / 1h 同样只在键缺省时生效。
//   - (2026-10-18 补注)QueueEntryTTL 改为空闲 TTL:meta、token 索引与队列键自最后一次成功的排队中查询(或入队)
//     起算,至少保留 QueueEntryTTL、至多 1.25 倍,持续轮询的人不会因为等满 1h 被弹回队尾。排队令牌改为固定 24h
//     签名过期(loginqueue.queueTokenMaxAge),不再等于 QueueEntryTTL。QueueEntryTTL 取值须在 [1s, 24h],否则起服
//     失败。本版本以及从它回滚,都必须在 Enabled=false 下滚完:排队开着混跑时,旧版 leader 弹出、尚未写完的条目会被
//     新版判为 queue_gone、打回队尾。
//   - MaxAdmitPerTick(2026-11-20)是 dispatcher 一拍(DispatchInterval)最多放行多少人。空位一下子腾出来时
//     (调大区容量、一台 gate 掉线)不设上限会在一拍里把空位放满,几万人同时去连 gate、进场景。缺省 2000,
//     与网关前置限流开服档的区桶同值(每秒 2000,快速通道那一侧由它限速);它不是实测的进场吞吐,压测出基线后调。
//   - MaxQueueLength(2026-11-20)是一个 zone 的队列最多排多少人,到了上限的新请求回「稍后再试」、不入队。
//     缺省 1000000,取自单 zone 排队容量分析的上界(redis-cluster-all-domains-20261110.md §6.2):一个 zone 的排队键
//     都在同一个 Redis 主节点上,超过分析过的规模就拒绝,不让一个 zone 把这个主节点写满、连累同节点的其它 zone。
//     这两项显式写 0 表示不设上限(default 只在键缺省时生效),生产不要这样写。
type QueueConf struct {
	Enabled             bool          `json:"Enabled,default=false"`
	DispatchInterval    time.Duration `json:"DispatchInterval,default=1s"`
	AdmitTTL            time.Duration `json:"AdmitTTL,default=60s"`
	QueueEntryTTL       time.Duration `json:"QueueEntryTTL,default=1h"`
	SoftCapMultiplier   float64       `json:"SoftCapMultiplier,default=1.5"`
	DefaultRetryAfterMs uint32        `json:"DefaultRetryAfterMs,default=2000"`
	DispatcherLockTTL   time.Duration `json:"DispatcherLockTTL,default=30s"`
	DispatcherLockKey   string        `json:"DispatcherLockKey,default=dispatcher:lock:login_queue"`
	MaxAdmitPerTick     uint32        `json:"MaxAdmitPerTick,default=2000"`
	MaxQueueLength      uint32        `json:"MaxQueueLength,default=1000000"`
}

// InternalAuthConf 控制内部调用方身份声明的验签闸门(见
// internal/logic/pkg/callerauth)。
//
// **任何运行模式都强制验签,这里没有开关能关掉它**:gate 已对全部会话身份签名,
// dev/test 与生产走同一条路径,签名格式或密钥不一致在本机就会暴露,不会拖到上线。
type InternalAuthConf struct {

	// MaxClockSkew 是允许的时间戳偏移窗口(双向)。签名里带毫秒时间戳,
	// 超出这个窗口一律拒绝 —— 这是防重放的第一道闸,nonce 是第二道。
	//
	// 30s 的取法:内网 NTP 偏差通常在毫秒级,30s 已经给足容错;
	// 再放大只会线性放大重放窗口和 nonce 表的内存占用。
	MaxClockSkew time.Duration `json:"MaxClockSkew,default=30s"`

	// MaxNonceEntries 是 nonce 表的硬上限。超出后强制翻代(丢掉最旧的一代),
	// 重放窗口会临时缩短但**绝不会**放行验签失败的请求。
	// 默认 500000 ≈ 4000 QPS × 2×MaxClockSkew 的用量。
	MaxNonceEntries int `json:"MaxNonceEntries,default=500000"`

	// AllowedCallers 是调用方标识白名单(如 ["gate","gateway"])。
	// 留空表示不限制调用方名字,但签名仍然必须验过。
	AllowedCallers []string `json:"AllowedCallers,optional"`
}

// KillSwitchConf 配置 RPC 级热关停闸门(见 shared/killswitch 包注释)。
//
// **整块字段的零值就是期望行为**,这不是偷懒而是刻意的:go-zero 的
// conf.MustLoad 走的是 mapping.UnmarshalJsonMap(没开 WithDefault),
// 一个标了 optional 的结构体字段整块缺失时**不会**递归填内层 default
// (见 core/mapping/unmarshaler.go:processNamedFieldWithoutValue)。
// 于是任何一份没写 KillSwitch 块的 yaml —— 包括仓外的 deploy/*.yaml ——
// 都会拿到零值。所以这里绝不能用 `Enabled bool default=true`:那种写法
// 会让老配置静默地把止血阀关掉,而且要等到线上出事才发现。
//
// 零值 = 开着 watch + 库默认前缀/时限。这不会拒绝任何请求:killswitch
// 铁律 fail-open,etcd 连不上、前缀下没 key、值写坏了一律放行,只有运维
// 显式往 etcd 写 deny 才会关停。反过来默认不开才是危险的 —— 真出事时
// 没有止血阀可用。
type KillSwitchConf struct {
	// Disabled 完全不起 etcd watch,也不把拦截器挂进链(全部放行)。
	// 刻意用反向命名,理由见上:缺配置必须等于"开着"。
	// 只有在热关停机制自身出问题时才需要打开这个逃生阀。
	Disabled bool `json:"Disabled,default=false"`

	// Prefix 是规则在 etcd 里的前缀,留空用 killswitch.DefaultPrefix
	// ("/mmorpg/killswitch/")。改它等于换一套规则命名空间,必须与运维
	// 下发规则的路径一致,否则规则永远命不中(而且是静默命不中)。
	Prefix string `json:"Prefix,optional"`

	// StaleAfter 与 etcd 失联多久后主动作废本地规则快照、退回全放行。
	// 0 = 用库默认(1 分钟);负数 = 永不作废。
	StaleAfter time.Duration `json:"StaleAfter,optional"`

	// ResyncBackoff 全量同步失败后的重试间隔,<=0 用库默认(3s)。
	ResyncBackoff time.Duration `json:"ResyncBackoff,optional"`
}

// EnterChainPoolConf 配 EnterGame 异步入场链的并发准入:一个 goroutine 池,每条在跑的入场链占一个 worker。
// 池是并发准入上限,不是队列:Submit 非阻塞,池满时链不启动,EnterGame 回 kLoginEnterGameBusy。
// 中途停下来等待的链不占名额(svc.PauseEnterChain),它们另有上限。
// Size 缺省 512 按 Little 定律定(2026-12-07):开新区时单个 login 峰值 2,500 个新号/s × 整段 apply 100 ms
// = 250 条链同时在跑,留一倍余量吸收 apply 的长尾(docs/design/capacity-model-hok-scale.md §4.4)。
// 整块不配时 go-zero 不填内层缺省,Size 为 0,由 svc.NewServiceContext 退回同一个 512。
type EnterChainPoolConf struct {
	Size          int           `json:"Size,default=512"`          // 同时在跑的入场链上限
	StatsInterval time.Duration `json:"StatsInterval,default=30s"` // Periodic snapshot log interval (0 = disabled)
}

// AuthConfig holds third-party auth provider settings.
type AuthConfig struct {
	SaToken *SaTokenAuthConf `json:"SaToken,optional"`
	WeChat  *WeChatAuthConf  `json:"WeChat,optional"`
	QQ      *QQAuthConf      `json:"QQ,optional"`
	NetEase *NeteaseAuthConf `json:"NetEase,optional"`
	// 小游戏形态(微信 wx.login、抖音 tt.login),auth_type 是 wechat_minigame / douyin_minigame。
	// 小游戏与上面 App 形态的 WeChat 是两个应用,各配各的 AppId 与密钥。
	WeChatMiniGame *MiniGameAuthConf `json:"WeChatMiniGame,optional"`
	DouyinMiniGame *MiniGameAuthConf `json:"DouyinMiniGame,optional"`
	// 海外渠道:Sign in with Apple、Google 登录,auth_type 是 apple / google。客户端送渠道签发的身份令牌(OIDC ID token),
	// 服务端用渠道公布的公钥验签,不需要应用密钥(pkg/auth/idtoken.go)。
	Apple  *IdTokenAuthConf `json:"Apple,optional"`
	Google *IdTokenAuthConf `json:"Google,optional"`
	// 官方通行证(独立部署的 Casdoor OIDC,auth_type="passport",见 docs/design/official-passport-registration.md)。
	Passport *PassportAuthConf `json:"Passport,optional"`
}

// PasswordAuthConf 配置生产口令认证。DSN 含凭证，只允许通过命名的
// 环境变量注入，不能把 DSN/密码直接写进 YAML；运行时账号只需
// 口令凭据表 user_accounts 的 SELECT 权限。口令哈希由离线工具 password_admin 写成 Argon2id
// PHC 字符串；空值和不合规的哈希都会 fail-closed。
type PasswordAuthConf struct {
	Enabled bool   `json:"Enabled,default=false"`
	DSNEnv  string `json:"DSNEnv,optional"`
	// Backend 是口令凭据库的部署档位(tidb | mysql,见 shared/authoritysql 的 ParseBackend);没写按 tidb。
	// 读库走权威 SQL 连接:tidb 档只读 leader、不读陈旧快照,mysql 档只连可写主库。
	Backend string `json:"Backend,default=tidb"`
	// Database 是口令凭据表所在的逻辑库,DSN 里的库名必须与它一致。生产(非 dev / test)只接受 mmorpg:
	// 凭据全服一份,放在 login 登记写者资格的那个库,不在存档库里(svc.passwordAuthorityFromConfig 核对)。
	// dev / test 可以指到夹具库。
	Database     string `json:"Database,default=mmorpg"`
	MaxOpenConns int    `json:"MaxOpenConns,default=20"`
	// MaxIdleConns 在 (0, MaxOpenConns) 内才生效,其余取 MaxOpenConns:每条新建连接都要重新固定会话,不宜不留空闲连接。
	MaxIdleConns int `json:"MaxIdleConns,default=10"`
	// 单次 Argon2id 默认使用 64 MiB；并发 2 约占 128 MiB。代码硬上限为 8。
	KDFConcurrency int `json:"KDFConcurrency,default=2"`
	// 只约束等待 semaphore 的时间；调用方 context 更早取消时立即失败。
	KDFWaitTimeout time.Duration `json:"KDFWaitTimeout,default=500ms"`
	FailureLimit   int           `json:"FailureLimit,default=5"`
	FailureWindow  time.Duration `json:"FailureWindow,default=15m"`
	FailureLock    time.Duration `json:"FailureLock,default=5m"`
}

// ValidateFailureQuota 禁止关闭或截断配额参数；副本间参数由 Redis 指纹复核。
func (c PasswordAuthConf) ValidateFailureQuota() error {
	if c.FailureLimit < 1 || c.FailureLimit > 100 || c.FailureWindow < time.Second || c.FailureWindow > time.Hour || c.FailureLock < time.Second || c.FailureLock > time.Hour || c.FailureWindow%time.Millisecond != 0 || c.FailureLock%time.Millisecond != 0 {
		return fmt.Errorf("PasswordAuth requires FailureLimit 1..100 and whole-millisecond FailureWindow/FailureLock within 1s..1h")
	}
	return nil
}

// DevPasswordAuthConf 是唯一允许“不接账号库口令体系”的开发登录路径。
// 默认关闭；只有 go-zero Mode=dev/test 才允许开启，并同时要求共享密钥
// 和账号前缀白名单，避免重新引入
// “报上任意 account 即登录”的生产漏洞。共享密钥必须从环境变量注入，
// 不得写入受管配置文件。
type DevPasswordAuthConf struct {
	Enabled bool `json:"Enabled,default=false"`
	// SharedSecretEnv 只能填写环境变量名；共享密钥本身不得进入受管配置。
	SharedSecretEnv        string   `json:"SharedSecretEnv,optional"`
	AllowedAccountPrefixes []string `json:"AllowedAccountPrefixes,optional"`
}

// SaTokenAuthConf holds SA-Token Redis lookup settings.
type SaTokenAuthConf struct {
	Redis     RedisConf `json:"Redis"`
	TokenName string    `json:"TokenName,default=satoken"`
	LoginType string    `json:"LoginType,default=login"`
}

// WeChatAuthConf holds WeChat OAuth settings.
//
// AppSecret 是调用微信开放平台的真实凭据，与 PasswordAuth.DSNEnv、DevPasswordAuth.SharedSecretEnv
// 同一套纪律：生产只写 AppSecretEnv（环境变量名），密钥本身由 K8s Secret 注入。go-zero 的
// conf.MustLoad 不展开 ${VAR}，所以旧写法 `AppSecret: "${WECHAT_APP_SECRET}"` 会把字面量
// 当成密钥 —— 任何字段里出现未展开的 ${...} 都由 ResolveSecrets 在启动期拒绝（auth_providers.go）。
type WeChatAuthConf struct {
	AppId string `json:"AppId"`
	// AppSecretEnv 是环境变量名（不是密钥本身）。非空时优先于 AppSecret。
	AppSecretEnv string `json:"AppSecretEnv,optional"`
	// AppSecret 是内联明文，只允许 Mode=dev/test（本地沙箱）；其余模式拒绝启动。
	AppSecret string `json:"AppSecret,optional"`
	// RequireUnionId 缺省 true：微信没返回 unionid（应用未绑定开放平台主体）时拒绝登录并回故障码，
	// 不回落 openid。openid 按应用区分，回落后同一玩家在第二个应用里会变成另一个账号，且无法事后合并。
	// 只有确认永远只有一个应用、永不接开放平台时才显式写 false。
	RequireUnionId bool `json:"RequireUnionId,default=true"`
	// Endpoint optionally overrides the api.weixin.qq.com base URL.
	// Set to a local sandbox mock (e.g. http://127.0.0.1:18090) when
	// real Open Platform credentials / network egress aren't available.
	// Production leaves this empty so the provider hits the real host.
	// 生产模式只接受 https://；http:// 只在 Mode=dev/test 下放行。
	Endpoint string `json:"Endpoint,optional"`
}

// QQAuthConf holds QQ OAuth settings.
//
// QQ 走客户端 SDK 拿到的 access_token，服务端只调 /oauth2.0/me 并校验 client_id == AppId，
// 不需要 AppKey；AppKeyEnv / AppKey 保留给将来服务端 code 换 token 的流程，写了就按与
// WeChatAuthConf.AppSecret 相同的规则解析。
type QQAuthConf struct {
	AppId     string `json:"AppId"`
	AppKeyEnv string `json:"AppKeyEnv,optional"`
	AppKey    string `json:"AppKey,optional"`
	// RequestUnionId 缺省 true：请求 /oauth2.0/me 时带 unionid=1（应用须已申请 unionid 权限）。
	RequestUnionId bool `json:"RequestUnionId,default=true"`
	// RequireUnionId 缺省 true，语义同 WeChatAuthConf.RequireUnionId。RequestUnionId=false 时
	// 永远拿不到 unionid，必须同时显式写 false，否则启动期拒绝。
	RequireUnionId bool `json:"RequireUnionId,default=true"`
	// Endpoint optionally overrides the graph.qq.com base URL.
	// Same semantics as WeChatAuthConf.Endpoint.
	Endpoint string `json:"Endpoint,optional"`
}

// NeteaseAuthConf holds NetEase auth settings.
type NeteaseAuthConf struct {
	AppKey    string `json:"AppKey"`
	AppSecret string `json:"AppSecret"`
}

// MiniGameAuthConf 是小游戏渠道(微信小游戏、抖音小游戏)的登录配置。两个渠道都是「客户端拿一次性 code,
// 服务端用本应用的 AppId / AppSecret 调 code2Session」,形状相同,共用这一个类型。
// 密钥纪律与 WeChatAuthConf 相同:生产只写 AppSecretEnv,门禁在 auth_providers.go。
type MiniGameAuthConf struct {
	// AppId 是小游戏自己的应用号,不是 App / 网站应用的。
	AppId string `json:"AppId"`
	// AppSecretEnv 是环境变量名(不是密钥本身)。非空时优先于 AppSecret。
	AppSecretEnv string `json:"AppSecretEnv,optional"`
	// AppSecret 是内联明文,只允许 Mode=dev/test(本地沙箱);其余模式拒绝启动。
	AppSecret string `json:"AppSecret,optional"`
	// RequireUnionId 缺省 true:渠道没返回 unionid 时拒绝登录并回故障码,不回落 openid(理由同 WeChatAuthConf)。
	// 微信小游戏要先绑定到微信开放平台账号才会下发 unionid。
	RequireUnionId bool `json:"RequireUnionId,default=true"`
	// Endpoint 覆盖渠道 code2Session 的域名,指向本地沙箱 mock;生产留空。
	// 生产模式只接受 https://,http:// 只在 Mode=dev/test 下放行。
	Endpoint string `json:"Endpoint,optional"`
}

// IdTokenAuthConf 是用身份令牌登录的渠道(Sign in with Apple、Google 登录)的配置。
// 令牌由渠道用自己的私钥签名,服务端只需要渠道公布的公钥,所以这里没有密钥字段,也没有 RequireUnionId:
// 令牌的 sub 本身就是跨应用稳定的标识(Apple 对同一开发者团队稳定,Google 全局唯一)。
type IdTokenAuthConf struct {
	// ClientId 是令牌 aud 必须包含的值:Apple 填 iOS App 的 Bundle ID(网页 / 安卓登录用 Services ID);
	// Google 填客户端请求 ID token 时用的服务端 OAuth 客户端 ID(以 .apps.googleusercontent.com 结尾)。
	// 填错的后果是所有令牌都按 aud 不符拒绝,不会放进别家应用的令牌。
	ClientId string `json:"ClientId"`
	// Endpoint 覆盖取公钥(JWKS)的域名,指向本地沙箱 mock;生产留空。签发方(iss)不随它变。
	// 生产模式只接受 https://,http:// 只在 Mode=dev/test 下放行。Apple 的换票与撤销接口(/auth/token、/auth/revoke)也走这个域名。
	Endpoint string `json:"Endpoint,optional"`
	// 以下三项只有 Apple 段用:注销账号时撤销 Sign in with Apple 令牌(docs/design/account-deletion.md §8),要么都写、要么都不写。
	// 都不写时 Apple 登录照常,注销的 Apple 账号只提示玩家到 Apple 设置里手动撤销。
	TeamId string `json:"TeamId,optional"` // 开发者账号的 Team ID,10 位
	KeyId  string `json:"KeyId,optional"`  // Sign in with Apple 私钥(.p8)的 Key ID,10 位
	// PrivateKeyEnv 是 .p8 私钥 PEM 原文所在的环境变量名(K8s 上来自 Secret login-apple-signin);没有内联写法。
	PrivateKeyEnv string `json:"PrivateKeyEnv,optional"`
}

// TokenConf holds access/refresh token settings.
//
// **每个字段都必须带 default,整块也不标 optional**:go-zero 对 optional 的结构体整块缺失时不填内层 default,
// 得到全零配置;而 k8s 生成的 login ConfigMap 不写 TokenConfig 块,全零的 TTL 会让启动校验拒绝启动,
// 全零的 RefreshReuseRevoke 会让重用检测静默退成只观测。不标 optional 时整块缺失按 default 填值。
type TokenConf struct {
	AccessTokenTTL  time.Duration `json:"AccessTokenTTL,default=2h"`    // Access token lifetime (default 2 hours)
	RefreshTokenTTL time.Duration `json:"RefreshTokenTTL,default=720h"` // Refresh token lifetime (default 30 days)
	// RefreshReuseGrace:旧 refresh token 被轮换后仍可重放的宽限窗口。窗口内同一旧 token 再来,
	// 返回同一对新令牌(回包丢失后的重试不再被打成重新登录);0 = 严格一次性;上限 60s、整毫秒,越界拒绝启动。
	// 写成带单位的字符串(30s):漏写单位的数字会被解析成纳秒,同样被拒绝启动。
	// 取舍见 docs/design/dual-token-authentication.md「轮换重试的宽限窗口」。
	RefreshReuseGrace time.Duration `json:"RefreshReuseGrace,default=30s"`
	// RefreshReuseRevoke:已轮换的旧 refresh token 再次出现(窗口外,或窗口内而它的后继已被轮换走)时吊销它所在的家族
	// (那次登录的整条令牌线,含其 access)。false = 只观测:照常检测、记指标与日志,不吊销。
	// 窗口为 0 时同一请求并发两次也会触发吊销。见 docs/design/dual-token-authentication.md「令牌家族、重用检测与家族吊销」。
	RefreshReuseRevoke bool `json:"RefreshReuseRevoke,default=true"`
}

// NodeConfig holds node-level settings including login duration limits.
type NodeConfig struct {
	ZoneId           uint32        `json:"ZoneId"`
	SessionExpireMin uint32        `json:"SessionExpireMin"` // Session idle timeout in minutes
	MaxLoginDevices  uint32        `json:"MaxLoginDevices"`
	RedisClient      RedisConf     `json:"RedisClient"`
	LeaseTTL         int64         `json:"LeaseTTL"`         // Lease TTL in seconds
	MaxLoginDuration time.Duration `json:"MaxLoginDuration"` // Max online duration per login (e.g. 24h, force logout on expiry)
	LogoutGraceTime  time.Duration `json:"LogoutGraceTime"`  // Grace period before forced logout (e.g. 5m, for player warning)
}

// RedisConf holds Redis client settings.
type RedisConf struct {
	Host         string        `json:"Host"`
	Password     string        `json:"Password"`
	DB           uint32        `json:"DB"`
	DefaultTTL   time.Duration `json:"DefaultTTL"`
	DialTimeout  time.Duration `json:"DialTimeout"`
	ReadTimeout  time.Duration `json:"ReadTimeout"`
	WriteTimeout time.Duration `json:"WriteTimeout"`
	// PoolSize 是这个 go-redis 客户端的连接池上限(共享 Redis 连接总账,P0-E 第 3 批)。
	// 0 / 不写 = go-redis 缺省 10 × GOMAXPROCS,随 CPU limit 漂移;负数起服即失败(ValidatePoolSize)。
	// K8s 上 tools/scripts/k8s_deploy.ps1 从 etc/login.yaml 镜像 Node.RedisClient.PoolSize 并要求正整数,
	// Redis 连接总账读同一个键。没写 ControlRedis.Addrs 时控制集群句柄回落到 Node.RedisClient,池上限也取它;
	// PasswordAuth 的失败配额池固定 4 条,不读本字段。
	PoolSize int `json:"PoolSize,optional"`
}

// ValidatePoolSize 拒绝负的 PoolSize:负数没有合法含义,go-redis 只把 0 当缺省
// (v9.16.0 建池时 make(chan) 遇到负容量直接 panic)。
func (c RedisConf) ValidatePoolSize() error {
	if c.PoolSize < 0 {
		return fmt.Errorf("PoolSize=%d must be >= 0 (0 = go-redis default 10 x GOMAXPROCS)", c.PoolSize)
	}
	return nil
}

// KafkaConfig holds the command producer settings. login 只生产控制面命令,不消费。
type KafkaConfig struct {
	Brokers      []string      `json:"Brokers"`
	DialTimeout  time.Duration `json:"DialTimeout"`
	ReadTimeout  time.Duration `json:"ReadTimeout"`
	WriteTimeout time.Duration `json:"WriteTimeout"`
}

// LockerConf holds distributed lock settings.
type LockerConf struct {
	AccountLockTTL uint32 `json:"AccountLockTTL"` // Account lock TTL in seconds
	PlayerLockTTL  uint32 `json:"PlayerLockTTL"`  // Player lock TTL in seconds
}

// AccountConf holds account-related settings.
type AccountConf struct {
	MaxDevicesPerAccount int64         `json:"MaxDevicesPerAccount"`
	MaxPlayersPerAccount int           `json:"MaxPlayersPerAccount,default=5"` // 已弃用的zone副本；真正上限由data_service.AccountDirectory决定。
	CacheExpire          time.Duration `json:"CacheExpire,optional"`           // 已弃用，仅兼容旧配置；账号目录不设 TTL。
}

// RegistryConf holds service registry/discovery settings.
type RegistryConf struct {
	Etcd EtcdRegistryConf `json:"Etcd"`
}

// EtcdRegistryConf holds etcd registry settings.
type EtcdRegistryConf struct {
	Hosts       []string      `json:"Hosts"`
	Key         string        `json:"Key"`
	DialTimeout time.Duration `json:"DialTimeout"`
}

// TimeoutConf holds various timeout settings.
type TimeoutConf struct {
	EtcdDialTimeout         time.Duration `json:"EtcdDialTimeout"`
	ServiceDiscoveryTimeout time.Duration `json:"ServiceDiscoveryTimeout"`
	RoleCacheExpire         time.Duration `json:"RoleCacheExpire"`
}

var AppConfig Config
