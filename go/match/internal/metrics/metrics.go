// Package metrics 暴露 match 服务的 Prometheus 指标:排队入口、matcher 凑单、
// gather 开局管线、挑战(切磋)链路与活动开局(MatchInternal)的低基数计数,节点发现缓存的规模,
// 以及同进程组队模块(team_* 前缀,docs/design/team-system.md §G.3)的计数。
// 端口约定见 CLAUDE.md §6:9101=login / 9150=scene_manager / 9160=db / 9170=match。
// 注意:player_id / battle_id / team_id 一律只进日志,不进指标 label(高基数会爆)。
package metrics

import (
	"net/http"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	dto "github.com/prometheus/client_model/go"
	"github.com/zeromicro/go-zero/core/logx"
)

const subsystem = "match"

// teamSubsystem 让组队指标名以 team_ 开头(team_rpc_total 等):team 是同进程里
// 协议独立的模块(独立 service / 节点类型),看板按 team_* 前缀聚合。
const teamSubsystem = "team"

var (
	globalFlowTotal = prometheus.NewCounterVec(prometheus.CounterOpts{Subsystem: subsystem, Name: "global_flow_total", Help: "Global transactional matchmaking events by fixed stage and outcome; no player or ticket labels."}, []string{"stage", "outcome"})
	probeRTT        = prometheus.NewHistogram(prometheus.HistogramOpts{Subsystem: subsystem, Name: "network_probe_rtt_milliseconds", Help: "RTT in milliseconds measured by verified server-signed region probe receipts.", Buckets: []float64{10, 25, 50, 80, 120, 180, 250, 500, 1000}})
	joinQueueTotal  = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: subsystem,
		Name:      "join_queue_total",
		Help:      "JoinQueue requests by mode and outcome (ok|in_battle|already_queued|mode_not_open|no_team_size|team_size_over_limit|not_in_scene|internal).",
	}, []string{"mode", "outcome"})

	// gatherZoneMix 回答"跨 zone 对局占比":组内成员 zone 去重数 ==1 记 single,
	// 否则 cross(设计决策 D8)。
	gatherZoneMix = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: subsystem,
		Name:      "gather_zone_mix_total",
		Help:      "Gather groups whose members all share one zone (single) vs span multiple zones (cross), by mode.",
	}, []string{"mode", "mix"})

	gatherTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: subsystem,
		Name:      "gather_total",
		Help:      "Gather pipeline runs by mode and outcome (success|no_battle_node|no_location|prepare_failed|fingerprint_mismatch|create_failed|create_failed_room_alive|not_allocatable|outcome_capability_missing|intent_failed|original_unterminable|index_failed|internal).",
	}, []string{"mode", "outcome"})

	// tableFingerprintMismatch 记录 gather 收齐快照后配表指纹不一致(含部分为空)
	// 的次数;label mode 是当时生效的 TableFingerprintMode(warn|enforce),off 不比对
	// 不计数。任何非零值都意味着有 scene 节点跑着不同版本的战斗表(设计决策 D14)。
	tableFingerprintMismatch = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: subsystem,
		Name:      "table_fingerprint_mismatch_total",
		Help:      "Gather groups whose scene-side battle table fingerprints disagree (or are partially missing), by TableFingerprintMode (warn|enforce).",
	}, []string{"mode"})

	gatherDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Subsystem: subsystem,
		Name:      "gather_duration_seconds",
		Help:      "End-to-end gather latency (battle_id mint -> CreateBattle ack).",
		Buckets:   []float64{0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10},
	}, []string{"mode"})

	challengeTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: subsystem,
		Name:      "challenge_total",
		Help:      "Challenge flow events by stage (invite|respond) and outcome.",
	}, []string{"stage", "outcome"})

	discoveredNodes = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Subsystem: subsystem,
		Name:      "discovered_nodes",
		Help:      "Nodes currently visible in the etcd watch cache, by kind (scene|battle).",
	}, []string{"kind"})

	kafkaPushTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: subsystem,
		Name:      "kafka_push_total",
		Help:      "Challenge S2C pushes via gate Kafka by outcome (ok|error).",
	}, []string{"outcome"})

	// watchBattleTotal WatchBattle 每个出口记一次。
	// full = 观众席位已满;closed = 重放已关闭且未记录原因的原请求;
	// pending = 原操作尚未拿到 battle 的终局证明,复用原 request_id 重试;internal 含参数错与服务端故障;
	// ok = L0 直连席准入;lobby = L1 / L2 准入(凭观战凭证经大厅连接收帧,battle-spectate-tiered-fanout.md §15.6)。
	// outcome 由意图上持久化的客户端 tip 推出,16018(成局已变 / 准入截止 / 私密局 / battle 的各类拒绝,含房间不存在)
	// 一律记 not_found;rejected 只留给意图上不认识的关闭原因。
	watchBattleTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: subsystem,
		Name:      "watch_battle_total",
		Help:      "WatchBattle requests by outcome (ok|lobby|queued|in_battle|already_watching|offline|no_battle|not_found|rejected|full|closed|pending|internal). Every 16018 close counts as not_found.",
	}, []string{"outcome"})

	// spectateTierTotal 观众按档位的准入次数:回答「观众都落在哪一档」,与 watch_battle_total 的 ok / lobby 同口径,
	// 只是把 lobby 再拆成 relay 与 broadcast。标签只有三个固定取值(SpectateTier*)。
	spectateTierTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: subsystem,
		Name:      "spectate_tier_total",
		Help:      "Spectator admissions by delivery tier (direct|relay|broadcast).",
	}, []string{"tier"})

	// spectatePromoteTotal 升 L2 全服广播的尝试结果:quota_full = 全服配额 B 已满,本场留在 L1(不是错误);
	// rpc_failed = 抢租约、抢配额的 Redis 调用或 battle 的 PromoteSpectateBroadcast 失败,配额已退还,本场留在原档;
	// throttled = 同一场的短租约还在,这名观众没有去抢配额、也没有调 battle,直接按当前档签票(不是错误)。
	spectatePromoteTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: subsystem,
		Name:      "spectate_promote_total",
		Help:      "Attempts to promote a battle to global spectate broadcast by result (ok|quota_full|rpc_failed|throttled).",
	}, []string{"result"})

	// spectatorUnprovenCloseTotal 全局观战原件在拿不到 battle 取消证明时被关闭的次数,reason 见 SpectatorUnprovenClose*。
	// 持续增长说明有 battle 实例崩溃或被替换;原件照常关闭,玩家不再卡在观战占用上。
	spectatorUnprovenCloseTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: subsystem,
		Name:      "spectator_unproven_close_total",
		Help:      "Global spectator originals closed without a battle cancel proof because the original instance is gone, by reason (formation_ended|instance_replaced).",
	}, []string{"reason"})

	// spectatorIntentPurgedTotal 保留期清理删除的 match_spectator_intent 行数。
	spectatorIntentPurgedTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Subsystem: subsystem,
		Name:      "spectator_intent_purged_total",
		Help:      "Closed non-head match_spectator_intent rows deleted by the retention purge.",
	})

	// requestBattleTicketTotal 丢票补签(MatchService.RequestBattleTicket)入口的结论:
	// rejected = 业务拒绝(成局不属于本人、已结束等),internal = 服务端故障,no_session = 缺玩家身份。
	requestBattleTicketTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: subsystem,
		Name:      "request_battle_ticket_total",
		Help:      "RequestBattleTicket requests by outcome (ok|no_session|rejected|internal).",
	}, []string{"outcome"})

	// ---- 评分匹配(设计文档 §11)----

	// ratingUpdateTotal 对局结果回流(Kafka match-results)的入账结果:
	// applied 已更新 / duplicate 重复投递 / ignored 不计分(PVE、未结束等)/
	// error SQL 事务失败,消息不提交、重投续做 / decode_error 反序列化失败。
	ratingUpdateTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: subsystem,
		Name:      "rating_update_total",
		Help:      "Battle result events consumed from Kafka by mode and outcome (applied|duplicate|ignored|error|decode_error).",
	}, []string{"mode", "outcome"})

	// ratingRoundCapDraw 计分局回合打满被改按平局结算的局数(只计真正入账的):C++ 引擎回合打满一律判 SIDE_B_WIN,
	// match 侧纠正(logic.ratedScoreA)。basis 是判定依据,封闭集合:survivors = 完整个人原件证明 0 队没全灭;
	// round_limit = 旧版结果没有个人原件,回合数达到模板回合上限(catalog.RoundLimit)。
	ratingRoundCapDraw = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: subsystem,
		Name:      "rating_round_cap_draw_total",
		Help:      "Rated battles whose side-B win was settled as a draw because the engine's round limit, not a wipe, decided it, by mode and basis (survivors|round_limit).",
	}, []string{"mode", "basis"})

	// ratingUnpublished 评分已入账、但本模式的投榜来源已停写(StopRankSource,封榜中)的局数:评分照记,这局不进榜。
	// 只在提交成功后计;平时恒为 0,有增量说明有人停了投榜来源、新代次还没开。
	ratingUnpublished = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: subsystem,
		Name:      "rating_unpublished_total",
		Help:      "Rated battles applied to ratings while the mode's rank source was stopped, so they were not published to the leaderboard, by mode.",
	}, []string{"mode"})

	// ---- 活动开局(帮会同道历练,docs/design/guild-phase2/06-activities.md §6.18.3)----

	// activityBattleTotal MatchInternal.StartActivityBattle 的同步出口,每个请求恰好记一个:
	// started / invalid / offline / in_battle / not_ready / internal。开局终态看 match_gather_total{mode="MATCH_MODE_PVE_TEAM"}。
	// kind = 活动类型短名(guild_trial / none / unknown),由调用方从枚举收敛,**不含** player_id / guild_id / battle_id。
	activityBattleTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: subsystem,
		Name:      "activity_battle_total",
		Help:      "MatchInternal.StartActivityBattle results by activity kind and result (started|invalid|offline|in_battle|not_ready|internal).",
	}, []string{"kind", "result"})

	// ---- 组队(team-system.md §G.3)----
	// label 只允许固定枚举:method = ClientPlayerTeam 的 RPC 名,outcome / op / kind =
	// 调用方代码里写死的短字符串。**禁止**传 player_id / team_id / 错误文本(高基数)。

	// teamRPCTotal ClientPlayerTeam 每个请求的终态。
	teamRPCTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: teamSubsystem,
		Name:      "rpc_total",
		Help:      "ClientPlayerTeam requests by method (fixed RPC name) and outcome (fixed enum set by the team module).",
	}, []string{"method", "outcome"})

	// teamCommitRetryTotal S_COMMIT 版本冲突后的重试次数(按操作);持续升高说明同队并发写多。
	teamCommitRetryTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: teamSubsystem,
		Name:      "commit_retry_total",
		Help:      "Team record commit retries after a version conflict, by op.",
	}, []string{"op"})

	// teamPushTotal 组队 S2C 推送结果(kind = snapshot|invite|event 之类的固定值)。
	teamPushTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: teamSubsystem,
		Name:      "push_total",
		Help:      "Team S2C pushes via gate Kafka by kind and outcome.",
	}, []string{"kind", "outcome"})

	// teamSceneRefreshTotal 发给 scene 的 PlayerTeamRefreshEvent 结果;包括因节点 uuid 为空
	// 而 fail-closed 不发的情况(§F.3)。
	teamSceneRefreshTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: teamSubsystem,
		Name:      "scene_refresh_total",
		Help:      "PlayerTeamRefreshEvent deliveries to scene nodes by outcome (including fail-closed skips).",
	}, []string{"outcome"})

	// teamMatchTotal 整队开战(StartTeamMatch)的终态。
	teamMatchTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: teamSubsystem,
		Name:      "match_total",
		Help:      "StartTeamMatch runs by outcome.",
	}, []string{"outcome"})

	// teamCrossZoneAllowed 本实例生效的 Team.AllowCrossZone(1=允许,0=禁止)。多实例取值
	// 不一致即开关切换的混跑窗口(J-13a)。
	teamCrossZoneAllowed = prometheus.NewGauge(prometheus.GaugeOpts{
		Subsystem: teamSubsystem,
		Name:      "cross_zone_allowed",
		Help:      "Effective Team.AllowCrossZone on this instance (1 allowed, 0 denied); instances disagreeing means a rolling switch is in progress.",
	})

	// teamFillQueueDisabled 本实例生效的 Team.FillQueueDisabled(1=队伍补位匹配已关,0=开放)。
	// 应急开关靠 yaml + 逐个重启生效,多实例取值不一致即切换中的混跑窗口。
	teamFillQueueDisabled = prometheus.NewGauge(prometheus.GaugeOpts{
		Subsystem: teamSubsystem,
		Name:      "fill_queue_disabled",
		Help:      "Effective Team.FillQueueDisabled on this instance (1 party backfill matching disabled, 0 enabled); instances disagreeing means a rolling switch is in progress.",
	})
)

// match_merged_zone_refresh_total{result} 的取值:定时经 data_service 重读合服映射的结局(placement.MergedZoneCache)。
const (
	MergedZoneRefreshOK    = "ok"
	MergedZoneRefreshError = "error"
)

// mergedZoneRefreshTotal:result="error" 持续上涨 = 这个副本在用旧映射。合服之后它会把两个区当成不同的区,
// 回一次可重试的拒绝;刷新恢复后自己回到正确。与 guild、trade、data_service 的 *_merged_zone_refresh_total 同一形状。
var mergedZoneRefreshTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Subsystem: subsystem,
	Name:      "merged_zone_refresh_total",
	Help:      "Periodic reads of the merged zone mapping from data_service by result (ok|error). On error the previous mapping stays in use.",
}, []string{"result"})

// adminUnapprovedCommandTotal:不带双人复核批准记录却被接受的滞留阵容 ABORT(docs/design/admin-identity-and-dual-control.md §5.7)。
// 只在 GlobalMatch.ManualResolutionAllowUnapproved 打开时增长,集群里应当恒为 0;告警 MatchAdminCommandUnapproved 数它。
var adminUnapprovedCommandTotal = prometheus.NewCounter(prometheus.CounterOpts{
	Subsystem: subsystem,
	Name:      "admin_unapproved_command_total",
	Help:      "MatchInternal.ResolveStrandedFormation ABORT calls accepted without a dual-control approval record (only while GlobalMatch.ManualResolutionAllowUnapproved is on).",
})

// ObserveAdminUnapprovedCommand 记一次不带批准记录却被接受的 ABORT。
func ObserveAdminUnapprovedCommand() { adminUnapprovedCommandTotal.Inc() }

// AdminUnapprovedCommandValue 读回不带批准记录被接受的 ABORT 计数(单测断言用)。
func AdminUnapprovedCommandValue() float64 {
	var m dto.Metric
	if err := adminUnapprovedCommandTotal.Write(&m); err != nil {
		return 0
	}
	return m.GetCounter().GetValue()
}

var registerOnce sync.Once

func register() {
	registerOnce.Do(func() {
		prometheus.MustRegister(
			globalFlowTotal, probeRTT,
			mergedZoneRefreshTotal,
			adminUnapprovedCommandTotal,
			joinQueueTotal,
			gatherTotal,
			gatherDuration,
			gatherZoneMix,
			tableFingerprintMismatch,
			challengeTotal,
			discoveredNodes,
			kafkaPushTotal,
			watchBattleTotal,
			spectateTierTotal,
			spectatePromoteTotal,
			spectatorUnprovenCloseTotal,
			spectatorIntentPurgedTotal,
			requestBattleTicketTotal,
			ratingUpdateTotal,
			ratingRoundCapDraw,
			ratingUnpublished,
			activityBattleTotal,
			teamRPCTotal,
			teamCommitRetryTotal,
			teamPushTotal,
			teamSceneRefreshTotal,
			teamMatchTotal,
			teamCrossZoneAllowed,
			teamFillQueueDisabled,
		)
		prometheus.MustRegister(poolCollectors()...)           // 按池撮合(pool.go)
		prometheus.MustRegister(outcomeCollectors()...)        // 全球终局恢复与终局发件箱(outcome.go)
		prometheus.MustRegister(resultConsumerCollectors()...) // 对局结果消费组积压(result_consumer.go)
		prometheus.MustRegister(battleReportCollectors()...)   // 战报回放(battle_report.go)
		prometheus.MustRegister(battleScriptCollectors()...)   // 战斗剧本(battle_script.go)
		prometheus.MustRegister(retentionCollectors()...)      // 保留期清理的失败与逾期(retention.go)
		prometheus.MustRegister(loopCollectors()...)           // 后台循环活性(loops.go)
		prometheus.MustRegister(rankedSeasonOverdue)           // 论剑排位换季逾期(ranked_season.go)
		prometheus.MustRegister(txRollbackCollector())         // 被死锁等冲突整笔回滚的事务(tx_rollback.go)
	})
}

func ObserveGlobalFlow(stage, outcome string) { globalFlowTotal.WithLabelValues(stage, outcome).Inc() }
func ObserveProbeRTT(ms uint32)               { probeRTT.Observe(float64(ms)) }

// GlobalFlowValue 读回某 (stage, outcome) 的全球流程计数(单测断言用)。
func GlobalFlowValue(stage, outcome string) float64 {
	return counterVecValue(globalFlowTotal, stage, outcome)
}

// PrimeMergedZoneRefresh 预置两条序列为 0:否则「从未出错」和「指标不存在」在告警规则里长得一样。
func PrimeMergedZoneRefresh() {
	mergedZoneRefreshTotal.WithLabelValues(MergedZoneRefreshOK).Add(0)
	mergedZoneRefreshTotal.WithLabelValues(MergedZoneRefreshError).Add(0)
}

// ObserveMergedZoneRefresh 记一次定时重读的结局。result 取 MergedZoneRefresh* 常量。
func ObserveMergedZoneRefresh(result string) {
	mergedZoneRefreshTotal.WithLabelValues(result).Inc()
}

// MergedZoneRefreshValue 读回某个结局的计数(单测断言用)。
func MergedZoneRefreshValue(result string) float64 {
	return counterVecValue(mergedZoneRefreshTotal, result)
}

// ObserveRatingRoundCapDraw 记录一局回合打满被改按平局结算;basis 取 survivors / round_limit。
func ObserveRatingRoundCapDraw(mode, basis string) {
	ratingRoundCapDraw.WithLabelValues(mode, basis).Inc()
}

// ObserveRatingUnpublished 记录一局评分已入账、因本模式投榜来源停写而没有进榜。
func ObserveRatingUnpublished(mode string) {
	ratingUnpublished.WithLabelValues(mode).Inc()
}

// RatingUnpublishedValue 读回某模式的停写未进榜计数(单测断言用)。
func RatingUnpublishedValue(mode string) float64 {
	var m dto.Metric
	if err := ratingUnpublished.WithLabelValues(mode).Write(&m); err != nil {
		return 0
	}
	return m.GetCounter().GetValue()
}

// RatingRoundCapDrawValue 读回某 (mode, basis) 的回合打满改平局计数(单测断言用)。
func RatingRoundCapDrawValue(mode, basis string) float64 {
	var m dto.Metric
	if err := ratingRoundCapDraw.WithLabelValues(mode, basis).Write(&m); err != nil {
		return 0
	}
	return m.GetCounter().GetValue()
}

// ObserveRatingUpdate 记录一条对局结果的入账结果(mode = MatchMode 名)。
func ObserveRatingUpdate(mode string, outcome string) {
	ratingUpdateTotal.WithLabelValues(mode, outcome).Inc()
}

// RatingUpdateValue 读回某 (mode, outcome) 的入账计数(单测断言用)。
func RatingUpdateValue(mode string, outcome string) float64 {
	var m dto.Metric
	if err := ratingUpdateTotal.WithLabelValues(mode, outcome).Write(&m); err != nil {
		return 0
	}
	return m.GetCounter().GetValue()
}

// ObserveJoinQueue 记录一次 JoinQueue 请求结果。
func ObserveJoinQueue(mode string, outcome string) {
	joinQueueTotal.WithLabelValues(mode, outcome).Inc()
}

// ObserveGather 记录一次 gather 管线的终态与耗时。
func ObserveGather(mode string, outcome string, elapsed time.Duration) {
	gatherTotal.WithLabelValues(mode, outcome).Inc()
	gatherDuration.WithLabelValues(mode).Observe(elapsed.Seconds())
}

// GatherValue 读回某 (mode, outcome) 的 gather 终态计数,只给单测断言用。
func GatherValue(mode string, outcome string) float64 {
	return counterVecValue(gatherTotal, mode, outcome)
}

// ObserveGatherZoneMix 记录一组成员的 zone 组成(mix = single|cross)。
func ObserveGatherZoneMix(mode string, mix string) {
	gatherZoneMix.WithLabelValues(mode, mix).Inc()
}

// ObserveTableFingerprintMismatch 记录一次配表指纹不一致(mode = warn|enforce)。
func ObserveTableFingerprintMismatch(mode string) {
	tableFingerprintMismatch.WithLabelValues(mode).Inc()
}

// TableFingerprintMismatchValue 读回某 mode 的不一致计数(单测断言用;计数器
// 本身不导出,避免业务代码绕过 Observe* 直接改指标)。
func TableFingerprintMismatchValue(mode string) float64 {
	var m dto.Metric
	if err := tableFingerprintMismatch.WithLabelValues(mode).Write(&m); err != nil {
		return 0
	}
	return m.GetCounter().GetValue()
}

// ObserveChallenge 记录挑战链路某一阶段的结果。
func ObserveChallenge(stage string, outcome string) {
	challengeTotal.WithLabelValues(stage, outcome).Inc()
}

// SetDiscoveredNodes 更新节点发现缓存规模。
func SetDiscoveredNodes(kind string, count int) {
	discoveredNodes.WithLabelValues(kind).Set(float64(count))
}

// ObserveKafkaPush 记录一次挑战链路(logic.pushToPlayer)的 gate Kafka 推送结果。
// 组队推送不走这里,记 team_push_total。
func ObserveKafkaPush(outcome string) {
	kafkaPushTotal.WithLabelValues(outcome).Inc()
}

// KafkaPushValue 读回 match_kafka_push_total 某个 outcome 的计数,只给单测断言用。
func KafkaPushValue(outcome string) float64 {
	return counterVecValue(kafkaPushTotal, outcome)
}

// ObserveWatchBattle 记录一次 WatchBattle 请求结果。
func ObserveWatchBattle(outcome string) {
	watchBattleTotal.WithLabelValues(outcome).Inc()
}

// WatchBattleValue 读回某 outcome 的 WatchBattle 计数,只给单测断言用。
func WatchBattleValue(outcome string) float64 {
	return counterVecValue(watchBattleTotal, outcome)
}

// match_spectate_tier_total 的 tier 标签(有限枚举)。
const (
	SpectateTierDirect    = "direct"
	SpectateTierRelay     = "relay"
	SpectateTierBroadcast = "broadcast"
)

// match_spectate_promote_total 的 result 标签(有限枚举)。
const (
	SpectatePromoteOK        = "ok"
	SpectatePromoteQuotaFull = "quota_full"
	SpectatePromoteRPCFailed = "rpc_failed"
	SpectatePromoteThrottled = "throttled"
)

// match_spectator_unproven_close_total 的 reason 标签(有限枚举)。
const (
	SpectatorUnprovenCloseFormationEnded   = "formation_ended"
	SpectatorUnprovenCloseInstanceReplaced = "instance_replaced"
)

// ObserveSpectateTier 记录一次观众准入落在哪一档(tier 取 SpectateTier* 之一)。
func ObserveSpectateTier(tier string) {
	spectateTierTotal.WithLabelValues(tier).Inc()
}

// SpectateTierValue 读回某档位的准入计数,只给单测断言用。
func SpectateTierValue(tier string) float64 {
	return counterVecValue(spectateTierTotal, tier)
}

// ObserveSpectatePromote 记录一次升 L2 尝试的结果(result 取 SpectatePromote* 之一)。
func ObserveSpectatePromote(result string) {
	spectatePromoteTotal.WithLabelValues(result).Inc()
}

// SpectatePromoteValue 读回某结果的升 L2 计数,只给单测断言用。
func SpectatePromoteValue(result string) float64 {
	return counterVecValue(spectatePromoteTotal, result)
}

// ObserveSpectatorUnprovenClose 记录一次不带取消证明的原件关闭(reason 取 SpectatorUnprovenClose* 之一)。
func ObserveSpectatorUnprovenClose(reason string) {
	spectatorUnprovenCloseTotal.WithLabelValues(reason).Inc()
}

// SpectatorUnprovenCloseValue 读回某原因的关闭计数,只给单测断言用。
func SpectatorUnprovenCloseValue(reason string) float64 {
	return counterVecValue(spectatorUnprovenCloseTotal, reason)
}

// ObserveSpectatorIntentPurged 记录一轮保留期清理删除的意图行数。
func ObserveSpectatorIntentPurged(rows int64) {
	if rows > 0 {
		spectatorIntentPurgedTotal.Add(float64(rows))
	}
}

// ObserveRequestBattleTicket 记录一次 RequestBattleTicket(丢票补签)请求结果。
func ObserveRequestBattleTicket(outcome string) {
	requestBattleTicketTotal.WithLabelValues(outcome).Inc()
}

// ---- 活动开局(guild-phase2 §6.18.3)----

// ObserveActivityBattle 记录一次活动开局的同步出口(label 取值见 activityBattleTotal)。
func ObserveActivityBattle(kind string, result string) {
	activityBattleTotal.WithLabelValues(kind, result).Inc()
}

// ActivityBattleValue 读回某 (kind, result) 的活动开局计数,只给单测断言用。
func ActivityBattleValue(kind string, result string) float64 {
	return counterVecValue(activityBattleTotal, kind, result)
}

// ---- 组队(team-system.md §G.3)----

// ObserveTeamRPC 记录一次 ClientPlayerTeam 请求的终态(method = RPC 名)。
func ObserveTeamRPC(method string, outcome string) {
	teamRPCTotal.WithLabelValues(method, outcome).Inc()
}

// ObserveTeamCommitRetry 记录一次提交冲突后的重试(op = 操作名)。
func ObserveTeamCommitRetry(op string) {
	teamCommitRetryTotal.WithLabelValues(op).Inc()
}

// ObserveTeamPush 记录一次组队 S2C 推送结果。
func ObserveTeamPush(kind string, outcome string) {
	teamPushTotal.WithLabelValues(kind, outcome).Inc()
}

// ObserveTeamSceneRefresh 记录一次 scene 刷新信号的结果(含 fail-closed 不发)。
func ObserveTeamSceneRefresh(outcome string) {
	teamSceneRefreshTotal.WithLabelValues(outcome).Inc()
}

// ObserveTeamMatch 记录一次整队开战的终态。
func ObserveTeamMatch(outcome string) {
	teamMatchTotal.WithLabelValues(outcome).Inc()
}

// SetTeamFillQueueDisabled 上报本实例生效的 Team.FillQueueDisabled(1 = 队伍补位匹配已关)。
func SetTeamFillQueueDisabled(disabled bool) {
	if disabled {
		teamFillQueueDisabled.Set(1)
		return
	}
	teamFillQueueDisabled.Set(0)
}

// SetTeamCrossZoneAllowed 上报本实例生效的 Team.AllowCrossZone。
func SetTeamCrossZoneAllowed(allowed bool) {
	if allowed {
		teamCrossZoneAllowed.Set(1)
		return
	}
	teamCrossZoneAllowed.Set(0)
}

// TeamRPCValue 等读回函数只给单测断言用;计数器本身不导出,业务代码只能走 Observe*。

func TeamRPCValue(method string, outcome string) float64 {
	return counterVecValue(teamRPCTotal, method, outcome)
}

func TeamCommitRetryValue(op string) float64 {
	return counterVecValue(teamCommitRetryTotal, op)
}

func TeamPushValue(kind string, outcome string) float64 {
	return counterVecValue(teamPushTotal, kind, outcome)
}

func TeamSceneRefreshValue(outcome string) float64 {
	return counterVecValue(teamSceneRefreshTotal, outcome)
}

func TeamMatchValue(outcome string) float64 {
	return counterVecValue(teamMatchTotal, outcome)
}

func TeamCrossZoneAllowedValue() float64 {
	var m dto.Metric
	if err := teamCrossZoneAllowed.Write(&m); err != nil {
		return 0
	}
	return m.GetGauge().GetValue()
}

// counterVecValue 读回某组 label 的计数;label 个数不对或读失败返回 0。
func counterVecValue(vec *prometheus.CounterVec, labels ...string) float64 {
	counter, err := vec.GetMetricWithLabelValues(labels...)
	if err != nil {
		return 0
	}
	var m dto.Metric
	if err := counter.Write(&m); err != nil {
		return 0
	}
	return m.GetCounter().GetValue()
}

// Start 启动 Prometheus /metrics 端点;addr 为空则关闭(与 scene_manager 同模式)。
func Start(addr string) {
	if addr == "" {
		logx.Info("[metrics] MetricsListenAddr empty; Prometheus /metrics endpoint disabled")
		return
	}
	register()
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.Handler())
	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		logx.Infof("[metrics] Prometheus /metrics listening on %s", addr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logx.Errorf("[metrics] HTTP server exited: %v", err)
		}
	}()
}
