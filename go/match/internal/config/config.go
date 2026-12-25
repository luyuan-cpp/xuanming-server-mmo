package config

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"shared/authoritysql"
	"shared/clusterredis"
	"shared/contentguard"
	"shared/dbplacement"
	"shared/idsegment"
	"shared/playerredis"
	"shared/redisauth"
	"shared/secretenv"

	matchpb "proto/match"

	"github.com/zeromicro/go-zero/core/service"
	"github.com/zeromicro/go-zero/zrpc"
)

type Config struct {
	zrpc.RpcServerConf
	// 排队、占用、成局、评分与组队的权威都在同一个 SQL 事务域,开发环境与生产走同一条路径(玩家数据方案 §5.4)。
	// 不标 optional:整段缺席或缺 Host / User / 两个跨域 schema 时加载期就失败,缺配置不能起服。
	GlobalMatch GlobalMatchConf
	Kafka       struct {
		Brokers []string
	}

	// MatchRedis:match 私有集群,只放观战协调 key(spectate:* 观战索引、档位与配额;设计文档 cross-zone-matchmaking.md D2 双存储)。
	// 与 PlayerRedis 同一种配置段(shared/clusterredis):句柄带键守卫,结果未知的命令不由客户端重发
	// (docs/design/redis-cluster-all-domains-20261110.md §4.9)。
	// 读取走 EffectiveMatchRedis():没写 Addrs 时指向 Redis 段那一个实例(本地单库形态)。
	MatchRedis clusterredis.Config `json:",optional"`

	// PlayerRedis:玩家域 Redis(docs/design/redis-player-store-cluster.md §5.7、§5.8):契约 key(player:{id}:location /
	// player:session:{id} / battle:lock:{id})与 player:{id}:sync_digest。
	// 读取走 EffectivePlayerRedis():没写 Addrs 时指向 Redis 段那一个实例,开发环境不用改。
	PlayerRedis playerredis.Config `json:",optional"`

	// SharedRedisPasswordEnv 是 Redis 段(控制域共享单库)的口令所在的环境变量名(shared/redisauth)。K8s 上口令只在
	// Secret redis-auth 里,经 secretKeyRef 注入;ConfigMap 里 Redis.Pass 写空串。不写 = 照用 Pass 字面量(本机)。
	// MatchRedis 是 match 独占集群,不归它管。由 ResolveSharedRedisPassword 在常驻启动时填好,变量缺失或为空即拒启。
	SharedRedisPasswordEnv string `json:",optional"`

	// ZoneId:C++ 约定 etcd 注册路径用的 zone id。MatchNodeService 不是
	// zone-scoped 节点类型,gate 连的是全 zone 的 match 实例;zone 只影响
	// etcd 注册路径,不影响匹配池(匹配池全局、不分 zone,设计决策 D1)。
	ZoneId uint32 `json:",default=1"`

	// LeaseTTL:etcd 节点注册 keepalive 的租约 TTL(秒)。
	LeaseTTL int64 `json:",default=60"`

	// IdSegment:battle_id / challenge_id / team_id 的号段配置(biz_tag = battle,字段语义见 shared/idsegment.Conf)。
	// 必须显式写 Enabled: true,没写起服即拒绝:发不出 id 的 match 什么都做不了。
	IdSegment idsegment.Conf `json:"IdSegment,optional"`

	// KafkaWriteTimeoutSeconds:挑战 S2C 推送经 gate-{id} topic 的一次
	// 同步 produce 的 writer 侧超时(秒)。与 scene_manager 同口径:
	// 不用 caller context 取消,避免 WriteMessages 返回后批次仍在投递。
	KafkaWriteTimeoutSeconds int64 `json:",default=5"`

	// MatcherIntervalMs:按池撮合循环的间隔(毫秒)。
	MatcherIntervalMs int64 `json:",default=500"`

	// ChallengeTTLSeconds:切磋挑战记录的 TTL(秒),超时未应答自动作废。
	ChallengeTTLSeconds int64 `json:",default=60"`

	// MatchedTicketTTLSeconds:一局备战预算的下限(秒)。实际预算取 max(该值, 按组大小算的 gather 最坏链路),
	// 见 logic/queue.go matchedTicketTTLFor;它决定 scene 侧 PREPARING 的作废期限与组队开战锁时长。
	// 缺省 30s 已低于公式最小值 42s(1 人组),所以按缺省配置不起作用,
	// 只有往上调(超过对应组大小的公式值)时才生效;上调还会拉长组队开战锁与 battle 补发窗口的要求。
	MatchedTicketTTLSeconds int64 `json:",default=30"`

	// TableFingerprintMode:战斗配表指纹比对策略(设计决策 D14)。scene 在
	// PrepareBattleResponse.table_fingerprint 回报本节点六张战斗表的内容指纹,
	// gather 收齐全员后比对:
	//   off     —— 不比对、不透传(CreateBattleRequest.table_fingerprint 留空);
	//   warn    —— 不一致 / 部分为空只记 Error 日志 + 指标,照常开局(默认);
	//   enforce —— 不一致视为 prepare 失败:与多数派不一致者出局删票,
	//              幸存者回队首,已冻结者逐个解冻(与 prepare_failed 同补偿路径)。
	// 全员非空且两两一致才把该值透传给 battle(battle 再与自身指纹核对)。
	TableFingerprintMode string `json:",default=warn,options=off|warn|enforce"`

	// TableDir:导表产物目录。match 只从中读 PlayMode(匹配入口白名单与人数上限)、Dungeon(怪物战斗模板)、
	// ZoneGroup(大区)三张表,编译成模板目录(internal/catalog;docs/design/global-match-hierarchical-pools.md §7)。
	// 读表或校验失败拒绝启动。开新本、调人数只改表,不改本配置,也不需要停全部副本。
	TableDir string `json:",default=../../generated/tables"`

	// MetricsListenAddr:Prometheus /metrics 监听地址,留空关闭。
	// 端口分工:9101=login / 9150=scene_manager / 9160=db / 9170=match。
	MetricsListenAddr string `json:",optional"`

	// ---- 评分匹配(设计文档 cross-zone-matchmaking.md §11)----

	// RatingEnabled:消费 Kafka 对局结果(ResultTopic)时是否更新 Elo 评分。
	// 关闭后评分停留在默认 1500,评分匹配退化为纯等待序;结果来源归档不受它影响,照常消费。
	// Kafka 地址复用 Kafka.Brokers。
	RatingEnabled bool `json:",default=true"`

	// ResultTopic:对局结果(contracts.kafka.BattleResultEvent)的 topic,全局无 zone 段,key=battle_id。
	// 唯一的生产者是 match 自己的终局发件箱(svc 的 outcome outbox),只发 COMPLETE 的局;battle 节点不再直接发它。
	// guild 的 TrialResult.Topic 必须与之一致。
	ResultTopic string `json:",default=match-results"`

	// ResultTopicPartitions:ResultTopic 的分区数。启动时用 kafkautil.EnsureTopics
	// 确保 topic 存在;分区数是不可变契约(EnsureTopics 会拒绝与 broker 不一致的值)。
	ResultTopicPartitions int32 `json:",default=3"`

	// ResultConsumerGroup:消费组名。多个 match 实例同组分摊分区,每条结果只被
	// 一个实例消费;入账幂等由全球权威库的 match_rating_applied 兜底。
	ResultConsumerGroup string `json:",default=match-rating"`

	// RatingTolerance*:评分容差曲线 tol = min(Max, Base + floor(wait/StepSeconds) × StepDelta)。
	// 默认 100 起、每 5s 放宽 100、上限 1000:两个新号(都 1500)第一轮就互配,
	// 分差 300 的两人等 10s、分差 900 等 40s。0 / 漏配按默认值。
	RatingToleranceBase        int64 `json:",default=100"`
	RatingToleranceStepSeconds int64 `json:",default=5"`
	RatingToleranceStepDelta   int64 `json:",default=100"`
	RatingToleranceMax         int64 `json:",default=1000"`

	// RatingToleranceMaxWaitSeconds:容差曲线的终态兜底 —— 锚点已等 ≥ 该秒数时
	// 容差 = ∞,退化为纯等待序(与 PVE_TEAM 同分支),保证"最长等待 N 秒必配"
	// (只要队列里有足够人数);分差超过 RatingToleranceMax 的两人不再永久饥饿。
	// 默认 90(曲线 45s 饱和后再等 45s);0 / 漏配按默认,不支持关闭。
	RatingToleranceMaxWaitSeconds int64 `json:",default=90"`

	// 计分局「回合打满按平局」不再有配置项(原 RatingDrawRoundCap / RatingDrawRoundCapByConfigId,2026-11-05 删除):
	// 先看结果的个人原件里 0 队有没有全灭,旧版结果才看模板时限换算的回合上限(catalog.RoundLimit,与引擎同一换算),
	// 见 logic.ratedScoreA 与 docs/design/global-match-hierarchical-pools.md §8。

	// ---- 组队(docs/design/team-system.md §D.1)----

	// Team:组队模块配置。不标 optional:整段缺席时 go-zero 按空块递归填各字段的
	// default(字段全带 default,不会报"未设置");标了 optional 反而不会填 default。
	Team TeamConf

	// DataServiceRpc:data_service 的 gRPC 客户端(etcd 发现,Key=dataservice.rpc),
	// 用来领号段、查玩家昵称与展示资料。结构照 guild config。
	// **必须 NonBlock**:客户端在 svc.NewServiceContext 里构造,早于节点注册与 s.Start();
	// 阻塞建连会让"data_service 没起 / etcd 里没有 dataservice.rpc"拖垮排队 / 切磋 / 观战。
	// svc.NewDataServiceClient 对 NonBlock=false 记错误日志并强制改为 true。
	// optional:没配任何目标时不建客户端,号段装配(svc.NewBattleIDSegment)随之拒绝启动。
	DataServiceRpc zrpc.RpcClientConf `json:",optional"`
	// FriendRpc / ChatRpc / GuildRpc 用于江湖恩怨与天墉生死状一期跨服务只读校验、系统播报、帮派归属查询（可选 NonBlock）。
	// MailRpc / MailSecretEnv 只用于群仙问道赛领奖邮件(sender_kind 6;生死状退费 2026-11-26 起只由 scene 退,不再发信);
	// 非 dev / test 档开着锦标赛却没配这两项,svc 启动即拒。
	FriendRpc     zrpc.RpcClientConf `json:",optional"`
	ChatRpc       zrpc.RpcClientConf `json:",optional"`
	GuildRpc      zrpc.RpcClientConf `json:",optional"`
	MailRpc       zrpc.RpcClientConf `json:",optional"`
	MailSecretEnv string             `json:",optional"`
	// ContentGuard:赛事战队名送检用的内容安全服务客户端(docs/design/rename-and-content-safety.md §6.6)。
	// 缺省严格:没配目标拒启、不可达时建队被拒(回可重试的提示);只有本机 yaml 写 Optional: true 才放宽。
	ContentGuard contentguard.Conf `json:"ContentGuard,optional"`

	// ---- 观战分级(docs/design/battle-spectate-tiered-fanout.md §15.6)----

	// Spectate:观战 L1 中继、L2 全服广播与观战凭证。与 Team 一样不标 optional:整段缺席时 go-zero 按空块
	// 递归填各字段的 default(开关关闭,其余取默认值),标了 optional 反而不会填 default。
	Spectate SpectateConf

	// SpectateChat:局外人观战交流模式配置（docs/planning/battle-spectate-chat-v1.md）。
	// 零值与缺省一致（Disabled=false 默认开放，首审或应急可一键置 true 关闭自由文本，不影响正常观战）。
	SpectateChat SpectateChatConf

	// ---- 战报回放(docs/design/battle-report-replay.md)----

	// BattleReport:战报回放开关。与 Team 一样不标 optional,整段缺席时按 default 打开。
	BattleReport BattleReportConf

	// ---- 战斗剧本(docs/design/battle-script.md)----

	// BattleScript:战斗剧本配置。与 Team 一样不标 optional,整段缺席时按 default 填。
	BattleScript BattleScriptConf
}

// 审核流水保留期(天)的缺省与上下限(battle-script.md §6.4)。缺省与 data_service transaction_log 的审计保留同值;
// 下限 30 天:短于它,玩家申诉、事后追责就查不到审了哪一版;上限 365 天:玩家写的正文不变成近乎永久保留,
// 与 trade / guild 保留期配置的上限同值。
const (
	DefaultBattleScriptReviewRetentionDays = 180
	MinBattleScriptReviewRetentionDays     = 30
	MaxBattleScriptReviewRetentionDays     = 365
)

// BattleScriptConf 战斗剧本配置(battle-script.md §6)。
type BattleScriptConf struct {
	// ReviewRetentionDays:审核流水 match_battle_script_review 的保留天数,按审核时刻 reviewed_ms(match 库时间)算,
	// 到期由后台循环分批删除。缺省 180;0 = 缺省;其余越出 [30, 365] 拒启。不是提交点规则,不进策略指纹:
	// 滚动改配置时各副本短暂不同,只是按较短的那份先删。
	ReviewRetentionDays uint32 `json:",default=180"`
}

// ReviewRetention 返回审核流水的保留期;0 / 漏配(直接构造 Config 的单测)按缺省 180 天。
func (c BattleScriptConf) ReviewRetention() time.Duration {
	days := c.ReviewRetentionDays
	if days == 0 {
		days = DefaultBattleScriptReviewRetentionDays
	}
	return time.Duration(days) * 24 * time.Hour
}

// BattleReportConf 战报回放配置(battle-report-replay.md §7.1)。
type BattleReportConf struct {
	// Enabled:全局开关。关掉后新成局一律不录(建房原件 record_replay 为 false),已存的战报照常能列、能看。
	// 只在 gather 建房时读一次并随原件冻结,已建房的局不受开关变化影响;各副本可以不同,不进策略指纹。
	Enabled bool `json:",default=true"`
}

type GlobalMatchConf struct {
	Backend     string `json:",default=tidb"` // tidb | mysql,不写就是 tidb
	Host        string
	User        string
	PasswordEnv string `json:",default=MATCH_MYSQL_PASSWORD"`
	Database    string `json:",default=mmorpg_match"`
	// DbPlacement:按映射拨号(docs/design/horizontal-scale-logical-db.md §8.1),没写就固定连 Host。
	DbPlacement            dbplacement.Config `json:",optional"`
	ProbeSecretEnv         string             `json:",default=MATCH_PROBE_SECRET"`
	CrossRegionWaitSeconds uint32             `json:",default=30"`
	HardLatencyMs          uint32             `json:",default=180"`
	ProbeTTLSeconds        uint32             `json:",default=120"`
	// 匹配范围树逐级放宽(docs/design/global-match-hierarchical-pools.md §3.2):入队后先只和同 zone 的人凑,
	// 等满 ScopeGroupAfterSeconds 可到同大区,等满 ScopeGlobalAfterSeconds 可到全服;从原始入队时刻起算。
	// 两者都是提交点规则,进全局策略指纹,各副本必须一致。初值待按真实等待分布定标(D-16)。
	ScopeGroupAfterSeconds  uint32 `json:",default=10"`
	ScopeGlobalAfterSeconds uint32 `json:",default=20"`
	// 人数档真人 PVP 计分组排(docs/design/global-match-hierarchical-pools.md 开头「计分组排」):
	// PartyRatingBonusPerMember:整队的队伍分 = 成员平均分 + 每多一人加这么多分(评分点),只用于凑人、分边和
	// 提交点的组内极差复核。是提交点规则,进全局策略指纹。缺省 25(5 人队 +100),待按车队胜率定标。
	PartyRatingBonusPerMember uint32 `json:",default=25"`
	// PremadeGapStepSeconds:两侧最大车队人数之差(车队差)的放宽步长。车队差不超过 1 立即可成;更大的差要
	// 吃亏一侧每个单位都等够(能接受的差 = 1 + 等待 / 步长)。0 = 不限车队差。质量规则,提交点不复核,不进指纹。
	PremadeGapStepSeconds uint32 `json:",default=10"`
	// PartyRatingGapMax:计分模式整队开战时,队员在本模式的评分最高与最低之差的上限(评分点),超过就拒绝开战
	// (TeamRatingGapTooLarge)。0 = 不限。开战提交事务里判,是提交点规则,进全局策略指纹。缺省 500,待定标。
	PartyRatingGapMax uint32 `json:",default=500"`
	// GatherSlots:每个副本同时进行的成局备战(PrepareBattle + CreateBattle)上限。池写者先占槽再提交成局,
	// 占不到槽本轮就不再提交,票留在队列里。不是提交点规则,不进策略指纹。
	GatherSlots int `json:",default=256"`
	// PoolPageSize:池写者每轮每个撮合段读的单排票页大小;队首一整页都凑不出组时下一轮翻到下一页。
	PoolPageSize int `json:",default=512"`
	// 热池拆分(docs/design/global-match-hierarchical-pools.md §5.2.1):SubPools 按模板列出要在每个机房里再按玩家拆成几个子池
	// (子池号 = 单排 player_id / 整队发起者 actor_id 对 Count 取模),缺省为空 = 全部不拆。子池段只撮合入队不满
	// SubPoolMergeSeconds 的单位,之后回到机房段统一撮合;合并时长只在配了 Count > 1 时生效,须小于 CrossRegionWaitSeconds。
	// 两项只决定谁读哪一段票,不是提交点规则,不进策略指纹;滚动改配置时各副本短暂不同,只会让一部分新票晚几秒才被撮合。
	SubPools            []SubPoolConf `json:",optional"`
	SubPoolMergeSeconds uint32        `json:",default=5"`
	// RankEndpoint / RankSecretEnv:评分榜投递的 rank 服务地址、生产者密钥所在的环境变量名。
	RankEndpoint  string `json:",default=127.0.0.1:51100"`
	RankSecretEnv string `json:",default=RANK_PRODUCER_SECRET_MATCH"`
	// OutcomeOutbox:终局发件箱(整局结果发 Kafka、个人结算入 Inbox)的投递节拍、每轮批量与并发(2026-10-30,评审 B-6)。
	// 不是提交点规则,不进策略指纹,各副本可以不同;越界在装配时拒启(authority.OutcomeOutboxOptions.Normalized)。
	OutcomeOutbox OutcomeOutboxConf `json:",optional"`
	// ManualResolutionSecretEnv:人工处置工具 formationfix 调 MatchInternal.ListStrandedFormations / ResolveStrandedFormation 的
	// serviceauth 密钥所在的环境变量名(调用方 ManualResolutionCaller,不与观战运营的 ops 共用)。空 = 入口关闭,一律 PermissionDenied;
	// 指名的变量缺失或去空白后不足 32 字节同样关闭并打 ERROR,不拒启。只在处置事故时开启(docs/ops/match-formation-manual-abort-runbook.md)。
	// 不是提交点规则,不进策略指纹。
	ManualResolutionSecretEnv string `json:",optional"`
	// ManualResolutionEnvironment:本部署的环境名(例如 prod-global、staging-global),1~64 个 ASCII 字母、数字或 . _ -(2026-11-05)。
	// formationfix 的 list / show 回它作 target,abort 的 -expect-target 必须与它逐字相等。上一项非空(入口开启)时必填,缺了或不合规
	// 同样关闭入口并打 ERROR,不拒启。不用库地址作 target:库名固定 mmorpg_match,各环境的 Host 常是同一个 Service DNS,拦不住连错环境。
	// 不是提交点规则,不进策略指纹。
	ManualResolutionEnvironment string `json:",optional"`
	// ManualResolutionAllowUnapproved:为 true 时接受不带双人复核批准记录的 ABORT(docs/design/admin-identity-and-dual-control.md §5.7)。
	// 只给本机开发:缺省 false,ABORT 必须带后台(java/gm_admin)签发的批准记录(两人不同、发起人就是 operator_name);SHOW / DRY_RUN 不要求。
	// 打开时启动打一行 ERROR,之后每一次不带记录的 ABORT 都打 ERROR 并计入 match_admin_unapproved_command_total
	// (告警 MatchAdminCommandUnapproved)。不是提交点规则,不进策略指纹。
	ManualResolutionAllowUnapproved bool `json:",optional"`
	// BattlePodNamespace:battle Pod 所在的 K8s 命名空间(2026-11-11,docs/design/battle-instance-loss-early-abort.md §4.2 E3)。
	// 非空时,判「原执行进程已不在」多一种证据:这个命名空间里已没有任何 Pod 持有原执行实例的 IP。ServiceAccount 要有该命名空间的
	// pods list 权限(deploy/k8s/manifests/go-svc/match-battle-pod-reader-rbac.yaml,部署脚本在 battle 跑在 K8s 上时渲染)。
	// 空 = 不查 Pod(本机开发、非 K8s 部署),只认另两种证据。不是提交点规则,不进策略指纹。
	BattlePodNamespace string `json:",optional"`
}

// ManualResolutionCaller 是 MatchInternal.ListStrandedFormations / ResolveStrandedFormation 唯一接受的 serviceauth 调用方(2026-11-05)。
const ManualResolutionCaller = "ops-formation"

// OutcomeOutboxConf 是终局发件箱的投递参数。默认值与 2026-10-30 之前写死的行为一致;0 / 漏配按默认。
type OutcomeOutboxConf struct {
	IntervalMs   int `json:",default=2000"` // 投递循环节拍
	ResultBatch  int `json:",default=8"`    // 每轮最多读出的结果行
	FirstBatch   int `json:",default=4"`    // 每轮最多读出的个人首投行(inbox_seq=0)
	WaitingBatch int `json:",default=4"`    // 每轮最多读出的个人等待 APPLIED 行(inbox_seq>0)
	Concurrency  int `json:",default=1"`    // 已认领行的并发投递上限;1 = 逐行串行
}

// OutcomeOutboxInterval 返回终局发件箱的投递节拍;0 / 负数 / 漏配(直接构造 Config 的单测)按默认 2 秒。
func (g GlobalMatchConf) OutcomeOutboxInterval() time.Duration {
	if g.OutcomeOutbox.IntervalMs <= 0 {
		return 2 * time.Second
	}
	return time.Duration(g.OutcomeOutbox.IntervalMs) * time.Millisecond
}

// GatherSlotCount 返回成局备战并发上限;0 / 漏配(直接构造 Config 的单测)按默认 256。
func (g GlobalMatchConf) GatherSlotCount() int {
	if g.GatherSlots <= 0 {
		return 256
	}
	return g.GatherSlots
}

// PoolPage 返回按池读单排票的页大小;0 / 漏配按默认 512。
func (g GlobalMatchConf) PoolPage() int {
	if g.PoolPageSize <= 0 {
		return 512
	}
	return g.PoolPageSize
}

// SubPoolConf 是一个模板的子池数(热池拆分,§5.2.1 第 5 条)。Mode 是 MatchMode 的数值,与 PlayMode 表的 match_mode 同口径;
// Count 1..MaxSubPools,1 = 不拆。
type SubPoolConf struct {
	Mode     uint32
	ConfigId uint32
	Count    uint32
}

// MaxSubPools 是一个模板最多拆成的子池数。子池段在索引项上按 id 取模过滤,每轮最多扫「页大小 × 子池数」个索引项
// (§5.2.1 第 6 条),上限把这份放大封住。TiDB 上子池数取 2 的幂时,每个子池段只读自己的分区,没有这份放大。
const MaxSubPools = 64

// SubPoolCount 返回 (模式, 模板) 的子池数;没配、配了 1 或 0 都是 1(不拆)。
func (g GlobalMatchConf) SubPoolCount(mode, configId uint32) uint32 {
	for _, entry := range g.SubPools {
		if entry.Mode == mode && entry.ConfigId == configId {
			return max(entry.Count, 1)
		}
	}
	return 1
}

// SubPoolMergeMs 返回子池合并时长(毫秒):入队满这么久的单位离开子池段,回到机房段。
func (g GlobalMatchConf) SubPoolMergeMs() uint64 {
	return uint64(g.SubPoolMergeSeconds) * 1000
}

// validateSubPools 在加载配置时核子池配置,越界拒启、不悄悄夹紧。只有有多人池的模式能拆:PVE_SOLO 只有每组 1 人的池,
// 本来就不拆;切磋没有池;3V3 未开放。模板是否在 PlayMode 目录里由撮合循环启动时核(不在只打 ERROR,它不起作用)。
func (g GlobalMatchConf) validateSubPools() error {
	seen := map[[2]uint32]bool{}
	split := false
	for _, entry := range g.SubPools {
		switch matchpb.MatchMode(entry.Mode) {
		case matchpb.MatchMode_MATCH_MODE_PVE_TEAM, matchpb.MatchMode_MATCH_MODE_1V1, matchpb.MatchMode_MATCH_MODE_5V5, matchpb.MatchMode_MATCH_MODE_PVP_TEAM, matchpb.MatchMode_MATCH_MODE_POLARITY_5V5, matchpb.MatchMode_MATCH_MODE_SKILL_CLONE:
		default:
			return fmt.Errorf("GlobalMatch.SubPools: mode %d has no multi-player pools to split (allowed: PVE_TEAM, 1V1, 5V5, PVP_TEAM, POLARITY_5V5)", entry.Mode)
		}
		if entry.Count < 1 || entry.Count > MaxSubPools {
			return fmt.Errorf("GlobalMatch.SubPools: mode %d config %d Count must be in 1..%d, got %d", entry.Mode, entry.ConfigId, MaxSubPools, entry.Count)
		}
		key := [2]uint32{entry.Mode, entry.ConfigId}
		if seen[key] {
			return fmt.Errorf("GlobalMatch.SubPools: mode %d config %d is listed twice", entry.Mode, entry.ConfigId)
		}
		seen[key] = true
		split = split || entry.Count > 1
	}
	// 子池阶段必须在跨机房阶段之前结束:跨机房段只读等满 CrossRegionWaitSeconds 的票,它们都得已经回到机房段(§5.2.1 第 3 条)。
	if split && (g.SubPoolMergeSeconds < 1 || g.SubPoolMergeSeconds >= g.CrossRegionWaitSeconds) {
		return fmt.Errorf("GlobalMatch.SubPoolMergeSeconds must be at least 1 and less than CrossRegionWaitSeconds(%d), got %d", g.CrossRegionWaitSeconds, g.SubPoolMergeSeconds)
	}
	return nil
}

// PartyBonusCenti 返回组队加成(×100),撮合算队伍分与提交点复核共用。直接构造 Config 的单测里是 0。
func (g GlobalMatchConf) PartyBonusCenti() int64 {
	return int64(g.PartyRatingBonusPerMember) * 100
}

// PremadeGapStepMs 返回车队差放宽步长(毫秒);0 = 不限车队差。
func (g GlobalMatchConf) PremadeGapStepMs() uint64 {
	return uint64(g.PremadeGapStepSeconds) * 1000
}

// PartyRatingGapCenti 返回组队成员评分差上限(×100);0 = 不限。直接构造 Config 的单测里是 0。
func (g GlobalMatchConf) PartyRatingGapCenti() int64 {
	return int64(g.PartyRatingGapMax) * 100
}

// 没写 PlayerRedis / MatchRedis 的 Addrs 时连接的口径:go-zero 对 Redis 段的缺省值(池 10 × GOMAXPROCS,K8s 上 GOMAXPROCS 按 2 算,
// 读写 3s,取连接 4s,拨号 5s)。这里写成常量,不随 CPU limit 漂移。
const (
	redisSectionFallbackPoolSize      = 20
	redisSectionFallbackIOTimeoutMs   = 3000
	redisSectionFallbackPoolTimeoutMs = 4000
	redisSectionFallbackDialTimeoutMs = 5000
)

// redisSectionInstance 是 PlayerRedis / MatchRedis 没写 Addrs 时的落点:Redis 段那一个实例(本地单库形态)。
func (c *Config) redisSectionInstance() clusterredis.Config {
	return clusterredis.Config{
		Addrs:           []string{c.Redis.Host},
		Username:        c.Redis.User,
		Password:        c.Redis.Pass,
		TLS:             c.Redis.Tls,
		PoolSizePerNode: redisSectionFallbackPoolSize,
		DialTimeoutMs:   redisSectionFallbackDialTimeoutMs,
		ReadTimeoutMs:   redisSectionFallbackIOTimeoutMs,
		WriteTimeoutMs:  redisSectionFallbackIOTimeoutMs,
		PoolTimeoutMs:   redisSectionFallbackPoolTimeoutMs,
	}
}

// EffectivePlayerRedis 返回生效的玩家域配置:写了 PlayerRedis.Addrs 就用它,否则指向 Redis 段那一个实例。
func (c *Config) EffectivePlayerRedis() playerredis.Config {
	return c.PlayerRedis.OrDefault(c.redisSectionInstance())
}

// EffectiveMatchRedis 返回生效的 match 私有集群配置:写了 MatchRedis.Addrs 就用它,否则指向 Redis 段那一个实例。
func (c *Config) EffectiveMatchRedis() clusterredis.Config {
	return c.MatchRedis.OrDefault(c.redisSectionInstance())
}

// ResolveSharedRedisPassword 按 SharedRedisPasswordEnv 填 Redis.Pass,规则见 redisauth.Apply。
// PlayerRedis、MatchRedis 没写 Addrs 时都落到 Redis 段那一个实例(EffectivePlayerRedis / EffectiveMatchRedis),
// 填完之后它们用的都是这个口令。-migrate 不连 Redis,只在常驻启动时调用(match_service.go)。
func (c *Config) ResolveSharedRedisPassword(lookup func(string) (string, bool)) error {
	return redisauth.Apply(c.SharedRedisPasswordEnv, lookup,
		redisauth.Target{Field: "Redis.Pass", Password: &c.Redis.Pass})
}

// TeamConf 组队配置(team-system.md §D.1 / §D.3)。
type TeamConf struct {
	// AllowCrossZone:是否允许不同 home zone 的玩家同队。默认 false:申请、审批(同意)、
	// 邀请、接受邀请四个入口比对对方 home zone 与队伍 zone,不一致回 kTeamCrossZoneDenied;
	// 审批 / 接受时用申请 / 邀请记录里存的 zone 再核一次,所以中途改成 false 也能拦住。
	// 全球模式也约束补位后最终完整队伍，单排/整队unit都在SQL LIMIT前过滤home，提交重核原件与已锁route。
	// 已有跨home名册保留，但false下不得新开跨home对局；全球副本必须同SQL策略指纹，切换须停全部副本受控调整。
	// 直接构造 Config 的测试取零值 false,与缺省一致。
	AllowCrossZone bool `json:",default=false"`

	// FillQueueDisabled:关闭队伍补位匹配(team-backfill-matching.md §4.6)。默认 false = 开放:
	// StartTeamMatch 带大于当前人数的 target_team_size 时整队进人数档队列等补位。
	// 置 true 后这类请求回 kTeamDungeonNotOpen;已经在队列里的补位单不受影响(照常可取消、可成组),
	// 直接开战(不带目标人数或等于当前人数)也不受影响。用「Disabled」而不是「Enabled」是为了让
	// 直接构造 Config 的测试取到的零值与缺省一致。
	FillQueueDisabled bool `json:",default=false"`

	// OfflineHostedPvp:挂机月卡离线托管的队员能否跟队进 PVP(docs/design/afk-offline-hosted-battle.md §4)。
	// 默认 false:离线托管只放行 PVE 组队非首领;后期人少时置 true,开之前先评估排位积分公平。开战预检与成局备战都按它判。
	OfflineHostedPvp bool `json:",default=false"`

	// Voice:组队实时语音多端签发与撤权配置(docs/design/team-voice-channel.md)。
	// 首审默认 Enabled=false(fail-closed,TeamView.voice_supported=false),开启后按端分流签发。
	Voice TeamVoiceConf
}

const (
	defaultTeamVoiceTokenTTLSeconds int64 = 600
	minTeamVoiceTokenTTLSeconds     int64 = 60
	maxTeamVoiceTokenTTLSeconds     int64 = 3600
	defaultTeamVoiceRoomPrefix            = "tv"
	teamVoiceSaltMinBytes                 = 16
	volcRtcAppIDLength                    = 24
)

// TeamVoiceConf 组队实时语音配置(零值安全,默认关闭)。
type TeamVoiceConf struct {
	Enabled         bool                 `json:",default=false"`
	TokenTTLSeconds int64                `json:",default=600"`
	RoomPrefix      string               `json:",default=tv"`
	RoomSalt        string               `json:",optional"`
	RoomSaltEnv     string               `json:",optional"`
	LiveKit         TeamVoiceLiveKitConf `json:",optional"`
	Wechat          TeamVoiceWechatConf  `json:",optional"`
	Douyin          TeamVoiceDouyinConf  `json:",optional"`
}

// TeamVoiceLiveKitConf PC / iOS / Android / 标准 WebGL 互通语音(LiveKit SFU)。
type TeamVoiceLiveKitConf struct {
	ServerURL    string `json:",optional"` // wss://... (dev/test 允许 ws://...)
	HttpURL      string `json:",optional"` // 可选 Twirp 管理地址;空则由 ServerURL 派生 https/http
	ApiKey       string `json:",optional"`
	ApiSecret    string `json:",optional"`
	ApiSecretEnv string `json:",optional"`
}

// TeamVoiceWechatConf 微信小游戏 wx.joinVoIPChat 语音签名配置。
type TeamVoiceWechatConf struct {
	AppID        string `json:",optional"`
	AppSecret    string `json:",optional"`
	AppSecretEnv string `json:",optional"`
	APIBase      string `json:",optional"` // 默认 https://api.weixin.qq.com
}

// TeamVoiceDouyinConf 抖音小游戏 tt.getRtcEngine()（火山引擎 RTC）语音令牌配置。
type TeamVoiceDouyinConf struct {
	AppID     string `json:",optional"` // 火山 RTC AppID(固定 24 字符)
	AppKey    string `json:",optional"`
	AppKeyEnv string `json:",optional"`
}

func (c TeamVoiceConf) TokenTTL() time.Duration {
	ttl := c.TokenTTLSeconds
	if ttl <= 0 {
		ttl = defaultTeamVoiceTokenTTLSeconds
	}
	return time.Duration(ttl) * time.Second
}

func (c TeamVoiceConf) EffectiveRoomPrefix() string {
	p := strings.TrimSpace(c.RoomPrefix)
	if p == "" {
		return defaultTeamVoiceRoomPrefix
	}
	return p
}

func (c TeamVoiceLiveKitConf) Configured() bool {
	return strings.TrimSpace(c.ServerURL) != "" || strings.TrimSpace(c.ApiKey) != "" ||
		strings.TrimSpace(c.ApiSecret) != "" || strings.TrimSpace(c.ApiSecretEnv) != ""
}

func (c TeamVoiceLiveKitConf) Usable() bool {
	return strings.TrimSpace(c.ServerURL) != "" && strings.TrimSpace(c.ApiKey) != "" && strings.TrimSpace(c.ApiSecret) != ""
}

func (c TeamVoiceWechatConf) Configured() bool {
	return strings.TrimSpace(c.AppID) != "" || strings.TrimSpace(c.AppSecret) != "" || strings.TrimSpace(c.AppSecretEnv) != ""
}

func (c TeamVoiceWechatConf) Usable() bool {
	return strings.TrimSpace(c.AppID) != "" && strings.TrimSpace(c.AppSecret) != ""
}

func (c TeamVoiceDouyinConf) Configured() bool {
	return strings.TrimSpace(c.AppID) != "" || strings.TrimSpace(c.AppKey) != "" || strings.TrimSpace(c.AppKeyEnv) != ""
}

func (c TeamVoiceDouyinConf) Usable() bool {
	return len(strings.TrimSpace(c.AppID)) == volcRtcAppIDLength && strings.TrimSpace(c.AppKey) != ""
}

func (c TeamVoiceConf) AnyProviderUsable() bool {
	return c.Enabled && (c.LiveKit.Usable() || c.Wechat.Usable() || c.Douyin.Usable())
}

// spectateSecretMinBytes 观战凭证与运营入口密钥去除首尾空白后的最小长度,口径同 battle 令牌(§15.7)。
const spectateSecretMinBytes = 32

// defaultSpectateTicketTTL 观战凭证的缺省有效期,与 TicketTTLSeconds 的 default 同值。
const defaultSpectateTicketTTL = 60 * time.Second

// SpectateOpsCaller 是 MatchInternal.SetSpectateFeatured 唯一接受的 serviceauth 调用方。
const SpectateOpsCaller = "ops"

// SpectateConf 观战分级配置(battle-spectate-tiered-fanout.md §15.1、§15.6)。每一档都能单独关掉:
// RelayEnabled=false 时观众只走 L0,直连席满了回 16021;BroadcastMaxConcurrent=0 时不再升 L2,只用 L1。
type SpectateConf struct {
	// RelayEnabled:是否开启 L1 / L2(Q6)。两档都依赖「battle 能经 Kafka 到达观众所在 gate」,所以只在全部 battle
	// 与 gate 共用一个 Kafka 集群时打开。这是部署级开关:靠运行期探测猜集群边界不可靠。
	RelayEnabled bool `json:",default=false"`

	// BroadcastMaxConcurrent:全服同时处于 L2 的场次上限 B。0 = 不开 L2。
	BroadcastMaxConcurrent int `json:",default=4"`

	// BroadcastAutoGateThreshold:本场有观众的 gate 数达到该值时自动尝试升 L2(G_min)。0 = 只认运营标记。
	BroadcastAutoGateThreshold int `json:",default=32"`

	// TicketTTLSeconds:观战凭证有效期(秒)。凭证只决定「能不能订阅」,过期后客户端用原 request_id 重放拿新凭证。
	TicketTTLSeconds int64 `json:",default=60"`

	// TicketSecret:观战凭证的 HMAC 密钥,与 gate 的 BaseDeployConfig.spectate_token_secret 同值
	// (部署注入 MMORPG_SPECTATE_TOKEN_SECRET),与 gate / battle 令牌密钥分域。签名用原值,不去空白:gate 也用原值验签。
	TicketSecret string `json:",optional"`

	// OpsCallerSecret:运营工具调用 MatchInternal.SetSpectateFeatured 的 serviceauth 密钥。空 = 运营入口关闭,一律 PermissionDenied。
	OpsCallerSecret string `json:",optional"`

	// TicketSecretEnv / OpsCallerSecretEnv 是上面两把密钥所在的环境变量名(K8s 上分别经 Secret spectate-token、match-ops-caller 注入,
	// docs/design/workload-secrets-via-k8s-secret.md);ConfigMap 里对应字段写空串。不写 = 照用字面量(本机)。
	// 由 Config.ResolveSpectateSecrets 在加载配置后填好,变量缺失或为空即拒启;加载期的 Validate 对「指名了变量、还没填」的密钥先不判长度。
	TicketSecretEnv    string `json:",optional"`
	OpsCallerSecretEnv string `json:",optional"`
}

// RelayUsable 判定本实例能否把观众放进 L1 / L2:开关打开且有凭证密钥。dev / test 允许开关开着而密钥为空
// (启动时告警),此时按关闭处理、满员回 16021,不去升档再签 gate 必然拒绝的凭证。
func (c SpectateConf) RelayUsable() bool {
	return c.RelayEnabled && strings.TrimSpace(c.TicketSecret) != ""
}

// OpsEntryEnabled 判定运营入口是否开启。纯空白的密钥等同没配。
func (c SpectateConf) OpsEntryEnabled() bool {
	return strings.TrimSpace(c.OpsCallerSecret) != ""
}

// TicketTTL 返回观战凭证有效期;0 / 负数 / 漏配(直接构造 Config 的单测)按默认 60 秒。
func (c SpectateConf) TicketTTL() time.Duration {
	if c.TicketTTLSeconds <= 0 {
		return defaultSpectateTicketTTL
	}
	return time.Duration(c.TicketTTLSeconds) * time.Second
}

const (
	defaultSpectateChatMaxContentBytes     = 180
	defaultSpectateChatParticipantCooldown = 2000
	defaultSpectateChatSpectatorCooldown   = 4000
	defaultSpectateChatRoomRateLimitPerSec = 8
)

// SpectateChatConf 控制「局外人观战交流模式」的全局策略与限流（docs/planning/battle-spectate-chat-v1.md §3.3）。
// 布尔项均采用「零值 = 默认策略」命名，确保直接构造 Config{} 的单测与生产默认一致。
type SpectateChatConf struct {
	// Disabled=true 时全局关闭自由文本观战交流（首审/紧急止血），绝不影响正常观战可见性。
	Disabled bool `json:",default=false"`
	// DefaultForbidWhenUnset=true 时，从未手动修改过设置的玩家（UNSPECIFIED）按禁止交流处理；false=默认允许。
	DefaultForbidWhenUnset bool `json:",default=false"`
	// TeamPvpCaptainOnly=true 时，多人团队 PVP 仅按双方队长偏好裁决；false=全部真人参战者均允许（一票否决）。
	TeamPvpCaptainOnly bool `json:",default=false"`
	// TournamentDisabled=true 时，锦标赛不开放自由文本观战交流（仅保留既有 6 条预设喝彩）。
	TournamentDisabled bool `json:",default=false"`
	// 自由文本最大字节数（默认 180 字节 ≈ 60 个汉字）。
	MaxContentBytes int `json:",default=180"`
	// 单人发言冷却毫秒（默认参战者 2000ms、观战者 4000ms）。
	ParticipantCooldownMs uint64 `json:",default=2000"`
	SpectatorCooldownMs   uint64 `json:",default=4000"`
	// 单场战斗每秒总发言条数上限（默认 8 条/秒，防 L2 热门局刷屏）。
	RoomRateLimitPerSec int `json:",default=8"`
}

func (c SpectateChatConf) IsEnabled() bool              { return !c.Disabled }
func (c SpectateChatConf) DefaultAllowsWhenUnset() bool { return !c.DefaultForbidWhenUnset }
func (c SpectateChatConf) IsTournamentEnabled() bool    { return !c.TournamentDisabled }

func (c SpectateChatConf) EffectiveMaxContentBytes() int {
	if c.MaxContentBytes <= 0 {
		return defaultSpectateChatMaxContentBytes
	}
	return c.MaxContentBytes
}

func (c SpectateChatConf) EffectiveParticipantCooldownMs() uint64 {
	if c.ParticipantCooldownMs == 0 {
		return defaultSpectateChatParticipantCooldown
	}
	return c.ParticipantCooldownMs
}

func (c SpectateChatConf) EffectiveSpectatorCooldownMs() uint64 {
	if c.SpectatorCooldownMs == 0 {
		return defaultSpectateChatSpectatorCooldown
	}
	return c.SpectatorCooldownMs
}

func (c SpectateChatConf) EffectiveRoomRateLimitPerSec() int {
	if c.RoomRateLimitPerSec <= 0 {
		return defaultSpectateChatRoomRateLimitPerSec
	}
	return c.RoomRateLimitPerSec
}

// validateSpectate 校验观战配置:prod(非 dev / test)打开中继时
// 凭证密钥必须够长,否则拒启;运营密钥一旦配了就必须够长(serviceauth 的硬要求,提前到加载期报)。
func (c *Config) validateSpectate() error {
	spectate := c.Spectate
	if spectate.BroadcastMaxConcurrent < 0 {
		return fmt.Errorf("Spectate.BroadcastMaxConcurrent must not be negative, got %d (0 = L2 disabled)", spectate.BroadcastMaxConcurrent)
	}
	if spectate.BroadcastAutoGateThreshold < 0 {
		return fmt.Errorf("Spectate.BroadcastAutoGateThreshold must not be negative, got %d (0 = ops-featured battles only)", spectate.BroadcastAutoGateThreshold)
	}
	// 指名了环境变量而还没填的密钥(conf.MustLoad 调 Validate 时),长度留到 ResolveSpectateSecrets 填完再判。
	ticketPending := spectate.TicketSecretEnv != "" && spectate.TicketSecret == ""
	opsPending := spectate.OpsCallerSecretEnv != "" && spectate.OpsCallerSecret == ""
	if !ticketPending && spectate.RelayEnabled && c.Mode != "dev" && c.Mode != "test" &&
		len(strings.TrimSpace(spectate.TicketSecret)) < spectateSecretMinBytes {
		return fmt.Errorf("Spectate.TicketSecret must be at least %d bytes after trimming surrounding whitespace when Spectate.RelayEnabled=true", spectateSecretMinBytes)
	}
	if !opsPending && spectate.OpsEntryEnabled() && len(strings.TrimSpace(spectate.OpsCallerSecret)) < spectateSecretMinBytes {
		return fmt.Errorf("Spectate.OpsCallerSecret must be at least %d bytes after trimming surrounding whitespace (empty = ops entry disabled)", spectateSecretMinBytes)
	}
	return nil
}

// ResolveSpectateSecrets 按 Spectate.TicketSecretEnv / OpsCallerSecretEnv 填两把观战密钥(规则见 secretenv.Fill),填完按 validateSpectate
// 再判一次长度。迁移入口不签凭证,只在常驻启动时调用(match_service.go);迁移 Job 不注入这两个变量。
func (c *Config) ResolveSpectateSecrets(lookup func(string) (string, bool)) error {
	if err := secretenv.Fill("Spectate.TicketSecretEnv", c.Spectate.TicketSecretEnv, lookup,
		secretenv.Target{Field: "Spectate.TicketSecret", Value: &c.Spectate.TicketSecret}); err != nil {
		return err
	}
	if err := secretenv.Fill("Spectate.OpsCallerSecretEnv", c.Spectate.OpsCallerSecretEnv, lookup,
		secretenv.Target{Field: "Spectate.OpsCallerSecret", Value: &c.Spectate.OpsCallerSecret}); err != nil {
		return err
	}
	return c.validateSpectate()
}

// ResultTopicRequiresDurability 报告结果 topic 是否要核验 RF3 严格策略:只有 dev / test 档放行(本地 Kafka 通常单 broker),
// 其余档一律严格。结算要不要耐久和 SQL 用哪一档无关,所以这里不看 Backend。
func (c *Config) ResultTopicRequiresDurability() bool {
	return c.Mode != service.DevMode && c.Mode != service.TestMode
}

// Validate 由 conf.MustLoad 自动调用(go-zero v1.10.0)。SQL 权威是唯一路径,它的必需配置在这里挡住,缺配置不能起服;
// 其余字段沿用各自的"0 / 漏配按默认"约定。
// 先调内嵌 RpcServerConf 的 Validate:本方法会遮蔽那个被提升的方法,不显式调用的话加载期就少了它那项校验
// (Auth=true 时要求 Redis),失败时间点会推迟到 zrpc.NewServer、而那时 matcher 与消费者都已经起来了。
func (c *Config) Validate() error {
	if err := c.RpcServerConf.Validate(); err != nil {
		return err
	}
	if _, err := authoritysql.ParseBackend(c.GlobalMatch.Backend); err != nil {
		return fmt.Errorf("GlobalMatch.Backend: %w", err)
	}
	if strings.TrimSpace(c.GlobalMatch.Host) == "" || strings.TrimSpace(c.GlobalMatch.User) == "" {
		return errors.New("GlobalMatch.Host and GlobalMatch.User must be configured explicitly: matching only has the SQL authority path")
	}
	if err := c.PlayerRedis.ValidateSection(); err != nil {
		return fmt.Errorf("PlayerRedis: %w", err)
	}
	if err := c.MatchRedis.ValidateSection(); err != nil {
		return fmt.Errorf("MatchRedis: %w", err)
	}
	if c.GlobalMatch.ScopeGroupAfterSeconds > c.GlobalMatch.ScopeGlobalAfterSeconds {
		return fmt.Errorf("GlobalMatch.ScopeGroupAfterSeconds(%d) must not exceed ScopeGlobalAfterSeconds(%d): widen to the zone group first, then to all servers",
			c.GlobalMatch.ScopeGroupAfterSeconds, c.GlobalMatch.ScopeGlobalAfterSeconds)
	}
	if err := c.GlobalMatch.validateSubPools(); err != nil {
		return err
	}
	if days := c.BattleScript.ReviewRetentionDays; days != 0 && (days < MinBattleScriptReviewRetentionDays || days > MaxBattleScriptReviewRetentionDays) {
		return fmt.Errorf("BattleScript.ReviewRetentionDays must be in [%d, %d] (0 = default %d), got %d",
			MinBattleScriptReviewRetentionDays, MaxBattleScriptReviewRetentionDays, DefaultBattleScriptReviewRetentionDays, days)
	}
	if err := c.validateSpectate(); err != nil {
		return err
	}
	return c.validateTeamVoice()
}

// validateTeamVoice 校验组队语音配置:关闭时放行;开启时逐个核对已配置渠道与 TTL 边界,杜绝半套凭证带病起服。
func (c *Config) validateTeamVoice() error {
	v := c.Team.Voice
	if !v.Enabled {
		return nil
	}
	if v.TokenTTLSeconds != 0 && (v.TokenTTLSeconds < minTeamVoiceTokenTTLSeconds || v.TokenTTLSeconds > maxTeamVoiceTokenTTLSeconds) {
		return fmt.Errorf("Team.Voice.TokenTTLSeconds must be in [%d, %d] (0 = default %d), got %d",
			minTeamVoiceTokenTTLSeconds, maxTeamVoiceTokenTTLSeconds, defaultTeamVoiceTokenTTLSeconds, v.TokenTTLSeconds)
	}
	nonDev := c.Mode != service.DevMode && c.Mode != service.TestMode
	saltPending := strings.TrimSpace(v.RoomSaltEnv) != "" && strings.TrimSpace(v.RoomSalt) == ""
	if nonDev && !saltPending && len(strings.TrimSpace(v.RoomSalt)) < teamVoiceSaltMinBytes {
		return fmt.Errorf("Team.Voice.RoomSalt must be at least %d bytes when Team.Voice.Enabled=true in non-dev mode", teamVoiceSaltMinBytes)
	}
	if v.LiveKit.Configured() {
		serverURL := strings.TrimSpace(v.LiveKit.ServerURL)
		if serverURL == "" {
			return errors.New("Team.Voice.LiveKit.ServerURL is required when LiveKit is configured")
		}
		if nonDev && !strings.HasPrefix(serverURL, "wss://") {
			return errors.New("Team.Voice.LiveKit.ServerURL must use wss:// in non-dev mode")
		}
		if !nonDev && !strings.HasPrefix(serverURL, "wss://") && !strings.HasPrefix(serverURL, "ws://") {
			return errors.New("Team.Voice.LiveKit.ServerURL must start with ws:// or wss://")
		}
		if strings.TrimSpace(v.LiveKit.ApiKey) == "" {
			return errors.New("Team.Voice.LiveKit.ApiKey is required when LiveKit is configured")
		}
		lkPending := strings.TrimSpace(v.LiveKit.ApiSecretEnv) != "" && strings.TrimSpace(v.LiveKit.ApiSecret) == ""
		if !lkPending && strings.TrimSpace(v.LiveKit.ApiSecret) == "" {
			return errors.New("Team.Voice.LiveKit.ApiSecret is required when LiveKit is configured")
		}
	}
	if v.Wechat.Configured() {
		if strings.TrimSpace(v.Wechat.AppID) == "" {
			return errors.New("Team.Voice.Wechat.AppID is required when Wechat voice is configured")
		}
		wxPending := strings.TrimSpace(v.Wechat.AppSecretEnv) != "" && strings.TrimSpace(v.Wechat.AppSecret) == ""
		if !wxPending && strings.TrimSpace(v.Wechat.AppSecret) == "" {
			return errors.New("Team.Voice.Wechat.AppSecret is required when Wechat voice is configured")
		}
	}
	if v.Douyin.Configured() {
		if len(strings.TrimSpace(v.Douyin.AppID)) != volcRtcAppIDLength {
			return fmt.Errorf("Team.Voice.Douyin.AppID must be %d characters (Volcengine RTC AppID)", volcRtcAppIDLength)
		}
		dyPending := strings.TrimSpace(v.Douyin.AppKeyEnv) != "" && strings.TrimSpace(v.Douyin.AppKey) == ""
		if !dyPending && strings.TrimSpace(v.Douyin.AppKey) == "" {
			return errors.New("Team.Voice.Douyin.AppKey is required when Douyin voice is configured")
		}
	}
	if nonDev && !v.LiveKit.Configured() && !v.Wechat.Configured() && !v.Douyin.Configured() {
		return errors.New("Team.Voice.Enabled=true requires at least one configured voice provider in non-dev mode")
	}
	return nil
}

// ResolveTeamVoiceSecrets 从环境变量填充组队语音各渠道密钥(K8s Secret 注入),填完复核校验。
// 本地 dev/test 模式下，当 YAML 保持默认关闭（Enabled: false）时，允许通过 TEAM_VOICE_ENABLED=true 及配套 TEAM_VOICE_* 环境变量
// 临时拉起本机联调（与 Java/Python 同口径），不改动 match_service.yaml 也不影响生产/K8s fail-closed 契约。
func (c *Config) ResolveTeamVoiceSecrets(lookup func(string) (string, bool)) error {
	if lookup != nil && (c.Mode == service.DevMode || c.Mode == service.TestMode) && !c.Team.Voice.Enabled {
		if raw, ok := lookup("TEAM_VOICE_ENABLED"); ok {
			v := strings.ToLower(strings.TrimSpace(raw))
			if v == "true" || v == "1" {
				c.Team.Voice.Enabled = true
				fillDevVoiceEnv := func(envName string, dst *string) {
					if strings.TrimSpace(*dst) != "" {
						return
					}
					if val, exists := lookup(envName); exists && strings.TrimSpace(val) != "" {
						*dst = strings.TrimSpace(val)
					}
				}
				fillDevVoiceEnv("TEAM_VOICE_ROOM_PREFIX", &c.Team.Voice.RoomPrefix)
				fillDevVoiceEnv("TEAM_VOICE_ROOM_SALT", &c.Team.Voice.RoomSalt)
				fillDevVoiceEnv("TEAM_VOICE_LIVEKIT_SERVER_URL", &c.Team.Voice.LiveKit.ServerURL)
				fillDevVoiceEnv("TEAM_VOICE_LIVEKIT_HTTP_URL", &c.Team.Voice.LiveKit.HttpURL)
				fillDevVoiceEnv("TEAM_VOICE_LIVEKIT_API_KEY", &c.Team.Voice.LiveKit.ApiKey)
				fillDevVoiceEnv("TEAM_VOICE_LIVEKIT_API_SECRET", &c.Team.Voice.LiveKit.ApiSecret)
				fillDevVoiceEnv("TEAM_VOICE_WECHAT_APP_ID", &c.Team.Voice.Wechat.AppID)
				fillDevVoiceEnv("TEAM_VOICE_WECHAT_APP_SECRET", &c.Team.Voice.Wechat.AppSecret)
				fillDevVoiceEnv("TEAM_VOICE_DOUYIN_RTC_APP_ID", &c.Team.Voice.Douyin.AppID)
				fillDevVoiceEnv("TEAM_VOICE_DOUYIN_RTC_APP_KEY", &c.Team.Voice.Douyin.AppKey)
			}
		}
	}
	if err := secretenv.Fill("Team.Voice.RoomSaltEnv", c.Team.Voice.RoomSaltEnv, lookup,
		secretenv.Target{Field: "Team.Voice.RoomSalt", Value: &c.Team.Voice.RoomSalt}); err != nil {
		return err
	}
	if err := secretenv.Fill("Team.Voice.LiveKit.ApiSecretEnv", c.Team.Voice.LiveKit.ApiSecretEnv, lookup,
		secretenv.Target{Field: "Team.Voice.LiveKit.ApiSecret", Value: &c.Team.Voice.LiveKit.ApiSecret}); err != nil {
		return err
	}
	if err := secretenv.Fill("Team.Voice.Wechat.AppSecretEnv", c.Team.Voice.Wechat.AppSecretEnv, lookup,
		secretenv.Target{Field: "Team.Voice.Wechat.AppSecret", Value: &c.Team.Voice.Wechat.AppSecret}); err != nil {
		return err
	}
	if err := secretenv.Fill("Team.Voice.Douyin.AppKeyEnv", c.Team.Voice.Douyin.AppKeyEnv, lookup,
		secretenv.Target{Field: "Team.Voice.Douyin.AppKey", Value: &c.Team.Voice.Douyin.AppKey}); err != nil {
		return err
	}
	return c.validateTeamVoice()
}
