// Package config 是 player_inbox 服务的配置结构与启动期校验(docs/design/player-inbox-service.md §1.4、§3.3、§10)。
//
// 键名与 etc/player_inbox.yaml 逐字一致;第 4 批的 k8s_deploy.ps1 ConfigMap 渲染也必须逐字一致,
// 否则 ConfigMap 里的值会被 go-zero 当未知键静默忽略。
package config

import (
	"errors"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
	"time"

	"player_inbox/internal/data"

	inboxpb "proto/player_inbox"
	"shared/authoritysql"
	"shared/clusterredis"
	"shared/dbplacement"
	"shared/playerredis"
	"shared/redisauth"

	"github.com/zeromicro/go-zero/core/service"
	"github.com/zeromicro/go-zero/zrpc"
)

// MaxRpcTimeoutMs / MinRpcTimeoutMs 是 zrpc 服务端整体超时的区间(毫秒)。
//
// 调用方是 C++ scene 与运维工具,不经路由服。scene 侧的 GrpcClient.CallDeadlineMs.PlayerInboxNodeService
// 必须 ≥ Timeout + 2000(部署门禁,第 4 批 Assert-GrpcClientDeadlineBudget 核对),所以上限给 5000;
// 下限保证扣掉 InBandReplyReserve 后仍有 500ms I/O 预算。
const (
	MaxRpcTimeoutMs int64 = 5000
	MinRpcTimeoutMs int64 = 1000
)

// InBandReplyReserve 是整请求业务预算相对 zrpc 服务端 Timeout 预留的余量(同 trade P1-9):
// go-zero 的超时拦截器到点直接回 DeadlineExceeded,handler 之后产出的 in-band kPlayerInboxStoreUnavailable
// 会被丢掉,所以一次请求里的全部 I/O 共用 Timeout − 本余量 的截止时间。
const InBandReplyReserve = 500 * time.Millisecond

// MinAdminTokenBytes 是 AdminToken 非空时的最短字节数。GM 处置是常态业务、口令常驻(设计 §1.6),
// 太短的口令等于没有;空串仍表示「运维面停用」。
const MinAdminTokenBytes = 16

// adminTokenEnvPattern 约束 AdminTokenEnv 只能是「一个环境变量名」,顺带挡住「把口令值贴进 AdminTokenEnv」的手滑
// (真口令一般含小写或连字符,过不了这个形状)。同 go/trade 的 AssetOp.SecretEnv 判据。
var adminTokenEnvPattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)

// 后台循环参数的合法区间。
const (
	minGaugeIntervalSeconds  = 5
	maxGaugeIntervalSeconds  = 3600
	minNotifyResendSeconds   = 5
	maxNotifyResendSeconds   = 600
	minReconcileIntervalMins = 5
	maxReconcileIntervalMins = 7 * 24 * 60
	minReconcileWindowHours  = 1
	maxReconcileWindowHours  = 7 * 24
	// 终态载荷保留天数的合法区间(0 = 不置空,单独判)。
	minTerminalPayloadRetentionDays = 1
	maxTerminalPayloadRetentionDays = 3650
)

// Config 是 player_inbox 服务的全部配置。
//
// 不声明名为 Redis 的字段:嵌入的 zrpc.RpcServerConf 已带 `Redis`,同名会在加载期报 "conflict key Redis"。
// 控制集群因此叫 ControlRedis(2026-11-12 取代 CoreRedis 段,docs/design/redis-cluster-all-domains-20261110.md §4.8、§5.1)。
type Config struct {
	zrpc.RpcServerConf

	// ZoneId:只影响 etcd 注册路径 <Prefix>/zone/<z>/...。必填且拒 0;业务代码禁止读它做分支
	// (收件箱按全局唯一的 player_id 存,与 zone 无关)。
	ZoneId uint32 `json:",optional"`

	// LeaseTTL:etcd 节点注册租约 TTL(秒),即崩溃场景的切换窗口。
	LeaseTTL int64 `json:",default=60"`

	// MetricsListenAddr:Prometheus /metrics 监听地址,留空关闭。player_inbox 用 :9270(D14)。
	MetricsListenAddr string `json:",optional"`

	// KillSwitchPrefix:RPC 级热关停规则在 etcd 里的前缀,留空用 /mmorpg/killswitch/。
	KillSwitchPrefix string `json:",optional"`

	// MySQL:独占库 mmorpg_player_inbox(D-14)。连接池即设计 §10 的「独立连接池」:
	// 审计与入箱同库同事务；逐物理连接由shared/authoritysql按 MySQL.Backend 档位固定当前读。
	MySQL MySQLConf `json:"MySQL"`

	// Schema:建表策略,见 SchemaConf.AutoMigrate。整段可缺失。
	Schema SchemaConf `json:",optional"`

	// ControlRedis:控制集群(shared/clusterredis),只放维护选主锁 player_inbox:maintenance:leader(补发提醒 / gauge / 对账只在领导者上跑)。
	// 单键、不带 tag。没写 PlayerRedis.Addrs 时玩家键也在这一实例上,所以 Validate 拒绝空 Addrs。
	ControlRedis clusterredis.Config `json:",optional"`

	// SharedRedisPasswordEnv 是 ControlRedis 的口令所在的环境变量名(shared/redisauth)。K8s 上口令只在 Secret redis-auth 里,
	// 经 secretKeyRef 注入;ConfigMap 里 ControlRedis.Password 写空串。不写 = 照用 Password 字面量(本机)。
	// 由 ResolveSharedRedisPassword 在常驻启动时填好,变量缺失或为空即拒启。ControlRedis.PasswordEnv 不用(变量缺失时静默落成空口令)。
	SharedRedisPasswordEnv string `json:",optional"`

	// PlayerRedis:玩家域 Redis(docs/design/redis-player-store-cluster.md §5.7、§5.8),只读两类东西:
	//   - player:{id}:owner_epoch:仅STALE分类诊断，不是消费授权上界；
	//   - player:{id}:location:在线提醒定位玩家所在 scene 节点。
	// 指错实例的表现是 R 永远是 0(所有 Fetch 判 EPOCH_AHEAD)、提醒永远发不出。
	// 读取走 EffectivePlayerRedis():没写 Addrs 时指向 ControlRedis 那一个实例,开发环境不用改。
	PlayerRedis playerredis.Config `json:",optional"`

	// Kafka:在线提醒写 scene-cmd_g<N>(kafkacmd 寻址)。只是提醒,丢了由落地拉取与在线兜底补上。
	Kafka KafkaConf `json:"Kafka"`

	// DataServiceRpc:玩家存在校验(GetPlayerHomeZone)、对账读已落盘账本(GetPlayerInboxLedger)、
	// 运维 GetItemGainBlocks 读已落盘物品获取封禁表(GetPlayerItemGainBlock)。
	// 写 Key: dataservice.rpc 不违反 D-13(data_service 按 zone 部署,先例 go/trade/etc/trade.yaml)。
	DataServiceRpc zrpc.RpcClientConf `json:"DataServiceRpc"`

	// PlayerInbox:收件箱业务参数(D14)。
	PlayerInbox PlayerInboxConf `json:"PlayerInbox"`
}

// PlayerInboxConf 是收件箱业务参数。
type PlayerInboxConf struct {
	// AdminToken:运维接口 PlayerInboxAdmin 的共享口令(字面值),调用方放在 gRPC metadata `x-admin-token` 里。
	// **口令解析后为空 = 运维面整体停用**(fail-closed,设计 §1.6)。与 data_service 守回档 RPC 的 AdminToken 不是同一把:
	// GM 处置是常态业务,口令常驻。与 AdminTokenEnv 二选一;仓库里的 yaml 永远不写它(config_test 钉住)。
	AdminToken string `json:",optional"`

	// AdminTokenEnv:运维口令所在的**环境变量名**(不是口令值),非空时从该变量取口令(见 ResolveAdminToken)。
	// K8s 由 Secret player-inbox-admin-token 注入容器变量 PLAYER_INBOX_ADMIN_TOKEN,ConfigMap 只写这个变量名
	// (docs/ops/player-inbox-runbook.md §1;tools/scripts/k8s_deploy.ps1 在要注入口令时核对服务 yaml 声明了本键)。
	// 变量未设置或为空 = 运维面停用。与字面 AdminToken 二者都非空时拒启:两个来源说不清以哪个为准。
	AdminTokenEnv string `json:",optional"`

	// AdminAllowUnapproved:为 true 时 GmSanctionPlayer、VoidItem 接受不带双人复核批准记录的请求,只给本机开发
	// (docs/design/admin-identity-and-dual-control.md §5.5、§5.7)。缺省 false。打开时启动打一行 ERROR,每一次不带记录的受理
	// 都打 ERROR 并计入 player_inbox_admin_unapproved_command_total;带了记录就必须合格,开关开着也一样。
	AdminAllowUnapproved bool `json:",optional"`

	// EnqueueTypes:允许入箱的消息类型白名单,写 PlayerInboxMessageType 的枚举名
	// (如 PLAYER_INBOX_MSG_GM_BLOCK_CURRENCY_GAIN)。**默认空 = 全部停用**,是入箱开关的唯一来源(设计 §3.3);
	// 不在白名单里的类型回 kPlayerInboxDisabled。上线顺序见设计 §11.7:scene 全部打开消费之后才填它。
	// GM 域只放封锁 / 解封:货币两种(GM_BLOCK/UNBLOCK_CURRENCY_GAIN)与物品两种(GM_BLOCK/UNBLOCK_ITEM_GAIN);
	// v1DisabledEnqueueTypes 里的类型(挂欠款)列进来即拒启。
	EnqueueTypes []string `json:",optional"`

	// 原来的 TerminalRetentionDays、SweepIntervalSeconds 两项已删除(2026-11-12,数据覆写审计 r2-doc#2):终态行是永久收据,
	// 不删(设计 §9.1)。旧配置里还写着这两个键也能启动,go-zero 把它们当未知键忽略。
	// NotifyResendIntervalSeconds:提醒补发循环的间隔(设计 §6.3:30 秒一轮)。
	NotifyResendIntervalSeconds int `json:",default=30"`
	// GaugeIntervalSeconds:扫描型 gauge 的刷新间隔(设计 §9.4,只由领导者产出)。
	GaugeIntervalSeconds int `json:",default=60"`
	// ReconcileIntervalMinutes:对账作业间隔(设计 §9.3:每小时一轮)。0 = 不跑。
	// 当选领导者后第一轮只等 1–5 分钟(随机),之后按本间隔跑。
	ReconcileIntervalMinutes int `json:",default=60"`
	// ReconcileWindowHours:对账只看最近这么多小时内由消费方终结的行(设计 §9.3:24 小时)。
	// 必须覆盖至少两轮间隔(ReconcileWindowHours×60 ≥ 2×ReconcileIntervalMinutes),见 Validate。
	// 轮次持续被截断时,每片至多隔 16 轮才读完一次(inbox.reconcileFullCycleRounds,评审 R1):窗口不足 16 个间隔时
	// 有的分片可能整个窗口都轮不到(此时每轮截断都打 ERROR)。默认 24 小时 / 60 分钟 = 24 轮。
	ReconcileWindowHours int `json:",default=24"`
	// TerminalPayloadRetentionDays:终态条目(APPLIED / REJECTED / VOIDED)终结满这么多天后把载荷置空,0 = 不置空
	// (2026-12-09,docs/design/player-data-capacity-and-slimming-audit.md「收件箱终态载荷」)。行、唯一收据、content_sha256、原归属永久保留(设计 §9.1,IB-2 / IB-9),
	// 重投与 Battle 收据查询只核内容摘要。14 天盖住客服受理窗口,更早的掉落明细查 transaction_log。
	// 按分片分给每个副本跑(与对账同一份归属),每 10 分钟一轮。
	TerminalPayloadRetentionDays int `json:",default=14"`
}

// redisIOTimeoutMs:ControlRedis 没写读写超时、玩家域回落时的取值,与换句柄之前显式写的 1s 同口径(评审 L7)。
// 加上 clusterredis 缺省开启的 ctx 截止约束(DisableContextTimeout=false),500ms 的 owner_epoch 预算、整请求预算都管得住 socket 读。
// 选主心跳(shared/leader)的单次续期最坏耗时因此仍是续期 ctx 本身的 2s,FenceAfter 门槛 20s、降级最晚 22s 完成(TTL 30s)。
const redisIOTimeoutMs = 1000

// EffectiveControlRedis 返回生效的控制集群配置:段里没写的读写超时取 redisIOTimeoutMs。
// 连接池上限不给回落值:Validate 要求显式写正整数(评审 L7),总账才对得上。
func (c *Config) EffectiveControlRedis() clusterredis.Config {
	control := c.ControlRedis
	if control.ReadTimeoutMs == 0 {
		control.ReadTimeoutMs = redisIOTimeoutMs
	}
	if control.WriteTimeoutMs == 0 {
		control.WriteTimeoutMs = redisIOTimeoutMs
	}
	return control
}

// EffectivePlayerRedis 返回生效的玩家域配置:写了 PlayerRedis.Addrs 就用它,否则指向 ControlRedis 那一个实例,连接池同 ControlRedis.PoolSizePerNode。
func (c *Config) EffectivePlayerRedis() playerredis.Config {
	control := c.EffectiveControlRedis()
	return c.PlayerRedis.OrDefault(playerredis.Config{
		Addrs:           control.Addrs,
		Cluster:         control.Cluster,
		Username:        control.Username,
		Password:        control.Password,
		DB:              control.DB,
		TLS:             control.TLS,
		PoolSizePerNode: min(control.PoolSizePerNode, playerredis.MaxPoolSizePerNode),
		ReadTimeoutMs:   redisIOTimeoutMs,
		WriteTimeoutMs:  redisIOTimeoutMs,
	})
}

// ResolveSharedRedisPassword 按 SharedRedisPasswordEnv 填 ControlRedis.Password,规则见 redisauth.Apply。
// 玩家域没写 Addrs 时回落到 ControlRedis(EffectivePlayerRedis),填完之后用的也是这个口令。
// -migrate 不连 Redis,只在常驻启动时调用(player_inbox.go)。
func (c *Config) ResolveSharedRedisPassword(lookup func(string) (string, bool)) error {
	return redisauth.Apply(c.SharedRedisPasswordEnv, lookup,
		redisauth.Target{Field: "ControlRedis.Password", Password: &c.ControlRedis.Password})
}

// KafkaConf 是在线提醒用的 Kafka 生产者参数。
type KafkaConf struct {
	Brokers []string `json:"Brokers"`
	// WriteTimeoutMs:writer 侧单次 produce 的超时(毫秒)。提醒只是提示,超时就留给补发循环。
	WriteTimeoutMs int `json:"WriteTimeoutMs,default=2000"`
}

// MySQLConf 是 mmorpg_player_inbox 的连接参数(形状与 go/trade 相同)。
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

// SchemaConf 建表策略(D-14 第 4 条)。AutoMigrate 不写(nil)或 false:常驻启动只跑只读 Plan,有待执行语句或需人工项即拒绝启动;
// true:常驻启动直接拒启。建表只走 `player_inbox -f <yaml> -migrate`(schemamigrate.Up)。仍用 *bool 的缘由同 go/trade。
type SchemaConf struct {
	AutoMigrate *bool `json:",optional"`
}

// RequestBudget 返回一次请求内全部 I/O 共用的业务预算。Validate 保证结果恒为正。
func (c Config) RequestBudget() time.Duration {
	return time.Duration(c.Timeout)*time.Millisecond - InBandReplyReserve
}

// AutoMigrateRequested 识别显式自动迁移请求；常驻入口会拒绝true，没写默认只读核对。
func (c Config) AutoMigrateRequested() bool {
	return c.Schema.AutoMigrate != nil && *c.Schema.AutoMigrate
}

// ResolveAdminToken 解析生效的运维口令:字面 AdminToken 优先(Validate 已保证与 AdminTokenEnv 不同时出现);
// 否则从 AdminTokenEnv 指定的环境变量读(去首尾空白:Secret 文件常带结尾换行,带着它比对只会一律拒绝)。
// 返回空串 = 运维面停用。环境变量里的口令不足 MinAdminTokenBytes 字节返回错误(调用方拒启),错误文本不回显口令。
// getenv 显式注入(生产为 os.Getenv),单测不碰真实环境变量。
func (p PlayerInboxConf) ResolveAdminToken(getenv func(string) string) (string, error) {
	if p.AdminToken != "" {
		return p.AdminToken, nil
	}
	if p.AdminTokenEnv == "" || getenv == nil {
		return "", nil
	}
	token := strings.TrimSpace(getenv(p.AdminTokenEnv))
	if token == "" {
		return "", nil
	}
	if len(token) < MinAdminTokenBytes {
		return "", fmt.Errorf("the admin token in environment variable %s must be at least %d bytes (got length %d; its content is deliberately not echoed); leave the variable unset if the admin surface is not wanted",
			p.AdminTokenEnv, MinAdminTokenBytes, len(token))
	}
	return token, nil
}

// IsRelaxedMode 报告 go-zero Mode 是否为 dev / test(只用于决定是否注册 gRPC reflection)。
func IsRelaxedMode(mode string) bool {
	return mode == service.DevMode || mode == service.TestMode
}

// ListenHostPort 把 ListenOn 拆成 host 与端口号。用 net.SplitHostPort 以正确处理 "[::]:50950"。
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

// v1DisabledEnqueueTypes 是 v1 不许进白名单的类型及原因(用户拍板 2026-10-16,交接 §6 M2 / M3)。
//
// GM_ATTACH_CURRENCY_DEBT:scene 侧挂欠款会把同币种的新单合并进旧欠款,并用后来那单覆盖到期时间 / 原因 / 操作人
// (一张小单就能让大额欠款提前失效,过期欠款的剩余部分也会被复活);挂错之后也没有任何撤销类型。合并语义、
// 撤销类型(按金额减少)与单笔上限一起做完之前,白名单里出现它就拒启。GmSanctionPlayer 对它照常回
// kPlayerInboxDisabled(不在白名单里);类型注册与 scene 执行器不动,解禁时删掉这一项即可。
var v1DisabledEnqueueTypes = map[inboxpb.PlayerInboxMessageType]string{
	inboxpb.PlayerInboxMessageType_PLAYER_INBOX_MSG_GM_ATTACH_CURRENCY_DEBT: "debt merge semantics and the revocation path are not ready (handoff §6 M2 / M3)",
}

// ParseEnqueueTypes 把白名单里的枚举名解析成类型集合。未知名、UNSPECIFIED、重复、v1 未开放的类型都报错:
// 写错的名字若被静默忽略,运维会以为打开了某个类型,实际一直回 Disabled。Validate 与装配层(svc)都经它解析,
// 所以任何一条启动路径都拒绝 v1 未开放的类型。好友赠礼的到账开了、退款没开也报错(见函数末尾)。
func ParseEnqueueTypes(names []string) (map[inboxpb.PlayerInboxMessageType]struct{}, error) {
	out := make(map[inboxpb.PlayerInboxMessageType]struct{}, len(names))
	for _, name := range names {
		v, ok := inboxpb.PlayerInboxMessageType_value[name]
		if !ok {
			return nil, fmt.Errorf("PlayerInbox.EnqueueTypes contains unknown type name %q (must be a PlayerInboxMessageType enum name)", name)
		}
		t := inboxpb.PlayerInboxMessageType(v)
		if t == inboxpb.PlayerInboxMessageType_PLAYER_INBOX_MSG_UNSPECIFIED {
			return nil, errors.New("PlayerInbox.EnqueueTypes must not contain PLAYER_INBOX_MSG_UNSPECIFIED")
		}
		if why, disabled := v1DisabledEnqueueTypes[t]; disabled {
			return nil, fmt.Errorf("PlayerInbox.EnqueueTypes must not contain %s: not open in v1, %s; the GM domain only allows blocking / unblocking currency and item gains", name, why)
		}
		if _, dup := out[t]; dup {
			return nil, fmt.Errorf("PlayerInbox.EnqueueTypes lists %q more than once", name)
		}
		out[t] = struct{}{}
	}
	// 到账被拒收时,欠送礼方的灵石只能经 COSMETIC_GIFT_REFUND 投回去(docs/design/fair-monetization-v2-asset-seams.md §6.2):
	// 只开到账,退款循环会一直被送礼方的收件箱回 Disabled,灵石卡在退款表里。
	_, credit := out[inboxpb.PlayerInboxMessageType_PLAYER_INBOX_MSG_COSMETIC_GIFT_CREDIT]
	_, refund := out[inboxpb.PlayerInboxMessageType_PLAYER_INBOX_MSG_COSMETIC_GIFT_REFUND]
	if credit && !refund {
		return nil, errors.New("PlayerInbox.EnqueueTypes lists PLAYER_INBOX_MSG_COSMETIC_GIFT_CREDIT without PLAYER_INBOX_MSG_COSMETIC_GIFT_REFUND:" +
			" a rejected gift credit could never be refunded to the sender")
	}
	// 送礼方的付款被渠道撤销之后,已收下的赠礼只能经 COSMETIC_GIFT_REVOKE 收回(同一文档 §7):只开到账,运维发起撤回会被拒。
	if _, revoke := out[inboxpb.PlayerInboxMessageType_PLAYER_INBOX_MSG_COSMETIC_GIFT_REVOKE]; credit && !revoke {
		return nil, errors.New("PlayerInbox.EnqueueTypes lists PLAYER_INBOX_MSG_COSMETIC_GIFT_CREDIT without PLAYER_INBOX_MSG_COSMETIC_GIFT_REVOKE:" +
			" a gift paid with a reversed payment could never be revoked")
	}
	return out, nil
}

// Validate 做启动期整体校验(fail-fast)。conf.MustLoad / conf.Load 会自动调用它(go-zero v1.10.0)。
// 每一条拒绝的都是"进程能起来、但行为静默出错"的配置。
func (c *Config) Validate() error {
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
		return fmt.Errorf("Timeout (%d ms) must be within [%d, %d]: scene checks its CallDeadlineMs against Timeout+2000, "+
			"the lower bound keeps an I/O budget after reserving %v for the reply", c.Timeout, MinRpcTimeoutMs, MaxRpcTimeoutMs, InBandReplyReserve)
	}
	if len(c.Etcd.Hosts) == 0 {
		return errors.New("Etcd.Hosts must not be empty (node registration, the scene node mirror and the killswitch all depend on etcd)")
	}
	if c.Etcd.Key != "" {
		return fmt.Errorf("Etcd.Key must be empty (got %q): global services do not register a go-zero key, contract D-13", c.Etcd.Key)
	}
	if c.LeaseTTL <= 0 {
		return fmt.Errorf("LeaseTTL must be positive, got %d", c.LeaseTTL)
	}
	if err := c.validateStatContentSuppressed(); err != nil {
		return err
	}

	if c.MySQL.Host == "" || c.MySQL.User == "" || c.MySQL.DBName == "" {
		return errors.New("MySQL.Host / MySQL.User / MySQL.DBName must all be non-empty")
	}
	if _, err := authoritysql.ParseBackend(c.MySQL.Backend); err != nil {
		return fmt.Errorf("MySQL.Backend: %w", err)
	}
	if c.MySQL.DBName != data.DatabaseName {
		return fmt.Errorf("MySQL.DBName must be %q (got %q): the inbox owns this database exclusively and its tables must not be created in another database (D-14)",
			data.DatabaseName, c.MySQL.DBName)
	}
	if c.MySQL.MaxOpenConn <= 0 || c.MySQL.MaxIdleConn <= 0 {
		return fmt.Errorf("MySQL.MaxOpenConn (%d) and MySQL.MaxIdleConn (%d) must be positive",
			c.MySQL.MaxOpenConn, c.MySQL.MaxIdleConn)
	}

	if len(c.ControlRedis.Addrs) == 0 {
		return errors.New("ControlRedis.Addrs must not be empty: the leader lock lives there, and without PlayerRedis.Addrs the fence upper bound read of player:{id}:owner_epoch " +
			"and the online notification read of player:{id}:location go there too (the same instance as C++ scene)")
	}
	if err := c.ControlRedis.ValidateSection(); err != nil {
		return fmt.Errorf("ControlRedis: %w", err)
	}
	if c.ControlRedis.PasswordEnv != "" {
		return errors.New("ControlRedis.PasswordEnv is not used: set the password variable name in SharedRedisPasswordEnv (startup is refused when the variable is missing)")
	}
	if c.ControlRedis.PoolSizePerNode <= 0 {
		return fmt.Errorf("ControlRedis.PoolSizePerNode (%d) must be set explicitly to a positive integer: 0 = the client default, "+
			"which drifts across versions, and the Redis connection ledger (k8s_deploy.ps1 mirrors the same key) would no longer add up", c.ControlRedis.PoolSizePerNode)
	}
	if err := c.PlayerRedis.ValidateSection(); err != nil {
		return fmt.Errorf("PlayerRedis: %w", err)
	}
	if len(c.Kafka.Brokers) == 0 {
		return errors.New("Kafka.Brokers must not be empty: online notifications are written to Kafka through scene-cmd")
	}
	if c.Kafka.WriteTimeoutMs <= 0 {
		return fmt.Errorf("Kafka.WriteTimeoutMs must be positive, got %d", c.Kafka.WriteTimeoutMs)
	}
	if !HasRpcTarget(c.DataServiceRpc) {
		return errors.New("DataServiceRpc must set one of Etcd.Key / Endpoints / Target: player existence checks and reconciliation both depend on data_service")
	}

	p := c.PlayerInbox
	if p.AdminToken != "" && p.AdminTokenEnv != "" {
		return errors.New("PlayerInbox.AdminToken and PlayerInbox.AdminTokenEnv are mutually exclusive: with two token sources it is unclear which one wins" +
			" (K8s uses only AdminTokenEnv; the literal AdminToken is only for temporary environments not deployed by the scripts)")
	}
	if p.AdminTokenEnv != "" && !adminTokenEnvPattern.MatchString(p.AdminTokenEnv) {
		// 不回显:这条分支最常见的成因是把口令本身贴进了 AdminTokenEnv(AGENTS §11.3)。
		return fmt.Errorf("PlayerInbox.AdminTokenEnv must be an environment variable name like PLAYER_INBOX_ADMIN_TOKEN"+
			" (got a value of length %d with the wrong shape; its content is deliberately not echoed)", len(p.AdminTokenEnv))
	}
	if p.AdminToken != "" && len(p.AdminToken) < MinAdminTokenBytes {
		// 不回显口令内容(AGENTS §11.3)。
		return fmt.Errorf("PlayerInbox.AdminToken must be at least %d bytes when set (got length %d; its content is deliberately not echoed); "+
			"leave it empty if the admin surface is not wanted", MinAdminTokenBytes, len(p.AdminToken))
	}
	if _, err := ParseEnqueueTypes(p.EnqueueTypes); err != nil {
		return err
	}
	if p.NotifyResendIntervalSeconds < minNotifyResendSeconds || p.NotifyResendIntervalSeconds > maxNotifyResendSeconds {
		return fmt.Errorf("PlayerInbox.NotifyResendIntervalSeconds (%d) must be within [%d, %d]",
			p.NotifyResendIntervalSeconds, minNotifyResendSeconds, maxNotifyResendSeconds)
	}
	if p.GaugeIntervalSeconds < minGaugeIntervalSeconds || p.GaugeIntervalSeconds > maxGaugeIntervalSeconds {
		return fmt.Errorf("PlayerInbox.GaugeIntervalSeconds (%d) must be within [%d, %d]",
			p.GaugeIntervalSeconds, minGaugeIntervalSeconds, maxGaugeIntervalSeconds)
	}
	if p.ReconcileIntervalMinutes != 0 {
		if p.ReconcileIntervalMinutes < minReconcileIntervalMins || p.ReconcileIntervalMinutes > maxReconcileIntervalMins {
			return fmt.Errorf("PlayerInbox.ReconcileIntervalMinutes (%d) must be 0 (disabled) or within [%d, %d]",
				p.ReconcileIntervalMinutes, minReconcileIntervalMins, maxReconcileIntervalMins)
		}
		if p.ReconcileWindowHours < minReconcileWindowHours || p.ReconcileWindowHours > maxReconcileWindowHours {
			return fmt.Errorf("PlayerInbox.ReconcileWindowHours (%d) must be within [%d, %d]",
				p.ReconcileWindowHours, minReconcileWindowHours, maxReconcileWindowHours)
		}
		if p.ReconcileWindowHours*60 < 2*p.ReconcileIntervalMinutes {
			// 窗口短于一个间隔时,两轮之间终结的行可能一轮都没被核对就滑出窗口;要求两倍,
			// 是给一轮失败 / 超时 / 易主留余量 —— 每一行至少有两次被核对的机会(评审 L4)。
			return fmt.Errorf("PlayerInbox.ReconcileWindowHours (%d hours) must cover at least two reconcile intervals"+
				" (%d×60 ≥ 2×%d minutes): otherwise one failed round or a leader change lets terminal rows slide out of the window without ever being checked",
				p.ReconcileWindowHours, p.ReconcileWindowHours, p.ReconcileIntervalMinutes)
		}
	}
	if d := p.TerminalPayloadRetentionDays; d != 0 && (d < minTerminalPayloadRetentionDays || d > maxTerminalPayloadRetentionDays) {
		return fmt.Errorf("PlayerInbox.TerminalPayloadRetentionDays (%d) must be 0 (disabled) or within [%d, %d]",
			d, minTerminalPayloadRetentionDays, maxTerminalPayloadRetentionDays)
	}
	return nil
}

// statContentSuppressedMethods 是必须列进 Middlewares.StatConf.IgnoreContentMethods 的方法(评审 L12)。
//
// go-zero 的 Stat 拦截器(Middlewares.Stat 缺省 true)对每个非慢调用把请求体整包 JSON 按 INFO 打日志。
// FetchItems / AckItems 每次落地、每次确认各一条,量随在线人数线性涨,请求体对排障没有增量(异常结局另有带
// player_id 的 ERROR 日志),所以只屏蔽它们的**内容**:方法名、对端、耗时照常记,慢调用照样打 slowcall。
// PlayerInboxAdmin(GM 处置、作废等)**不**在这里:它们的请求体是审计线索。
var statContentSuppressedMethods = []string{
	inboxpb.PlayerInbox_FetchItems_FullMethodName,
	inboxpb.PlayerInbox_AckItems_FullMethodName,
}

// validateStatContentSuppressed 确认 Fetch / Ack 的请求内容不会被 Stat 拦截器打进日志:要么整体关掉 Stat,
// 要么把它们全部列进 IgnoreContentMethods(照 go/client_rpc_router)。K8s ConfigMap 漏了这一段时拒启,
// 而不是安静地把每次落地的请求体灌进 Loki。
func (c *Config) validateStatContentSuppressed() error {
	if !c.Middlewares.Stat {
		return nil
	}
	listed := make(map[string]bool, len(c.Middlewares.StatConf.IgnoreContentMethods))
	for _, m := range c.Middlewares.StatConf.IgnoreContentMethods {
		listed[m] = true
	}
	for _, m := range statContentSuppressedMethods {
		if !listed[m] {
			return fmt.Errorf("Middlewares.StatConf.IgnoreContentMethods must contain %q (all of these must be listed: %v): otherwise the go-zero Stat interceptor"+
				" logs the whole request body of every fetch / ack at INFO; or set Middlewares.Stat=false explicitly", m, statContentSuppressedMethods)
		}
	}
	return nil
}

// HasRpcTarget 判断 zrpc 客户端配置是否指向了任何目标(etcd key / 直连端点 / target),与 go/trade 同一判据。
func HasRpcTarget(c zrpc.RpcClientConf) bool {
	return c.Etcd.Key != "" || len(c.Endpoints) > 0 || c.Target != ""
}
