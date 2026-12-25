package logic

// 帮会活动的指标(docs/design/guild-phase2/06-activities.md §6.15;同道历练的结算与后台见 §6.35)。
//
// label 纪律(AGENTS.md §9):取值全部是本文件写死的有限集合,**不放** player_id / guild_id,也不放 activity_id ——
// activity_id 虽是配表 id,但策划每届节庆都会加新行,放进 label 等于让时间序列随档期无限增长。
// 需要按活动区分时看 type(三种玩法),按届区分看日志。
//
// 用 go-zero core/metric 而不是 06 正文写的 promauto:guild 的配置内嵌 zrpc.RpcServerConf、etc/guild.yaml 配了
// Prometheus.Host,go-zero 的指标开关是打开的(92-handoff §8.2);同一服务里两套注册方式并存,排障时会漏看一半。
// 与 economy_logic.go 的 guild_economy_requests_total 同一写法。

import (
	"time"

	"github.com/zeromicro/go-zero/core/metric"

	"shared/gaugefresh"
)

// type label。all 只给读 RPC 用:GetGuildActivities 一次返回全部类型,拆不到某一种玩法上。
const (
	activityTypeLantern = "lantern"
	activityTypeReunion = "reunion"
	activityTypeTrial   = "trial"
	activityTypeAll     = "all"
)

// action label。invite = 建邀请房间(StartGuildTrial);respond = 同意 / 拒绝 / 取消(RespondGuildTrialInvite);
// launch = 全员同意后的确认开战(发生在凑齐最后一票的那次 respond 里,单独再计一次:
// "开战成功率"要与"点同意的次数"分开看)。结算不走这条指标,见下面的 guild_trial_result_total。
const (
	activityActionView    = "view"
	activityActionLight   = "light"
	activityActionClaim   = "claim"
	activityActionInvite  = "invite"
	activityActionRespond = "respond"
	activityActionLaunch  = "launch"
)

// result label。每个响应都经 activityResultOf 从"tip id / gRPC 错误码"推出,不在各分支手写字符串:
// 手写迟早有一支漏计或写错,而 tip → label 的映射只有一处就不会。
const (
	activityResultOK            = "ok"
	activityResultNotOpen       = "not_open"
	activityResultLevelLow      = "level_low"
	activityResultJoinRecent    = "join_recent"
	activityResultClaimed       = "claimed"
	activityResultThreshold     = "threshold"
	activityResultAssetPending  = "asset_pending"
	activityResultNotInGuild    = "not_in_guild"
	activityResultHomeZone      = "home_zone"
	activityResultBusyRetry     = "busy_retry"
	activityResultIDUnavailable = "id_unavailable"
	activityResultOtherReject   = "other_reject"
	activityResultDenied        = "denied"
	activityResultUnavailable   = "unavailable"
	activityResultError         = "error"

	// 同道历练(B6b)。前四个由 activityResultOf 从 tip 推出;declined 没有对应的 tip(拒绝 / 取消是一次成功的响应),
	// 由 RespondGuildTrialInvite 在那一支显式给出。
	activityResultTeamInvalid   = "team_invalid"
	activityResultCooldown      = "cooldown"
	activityResultInviteExpired = "invite_expired"
	activityResultServiceBusy   = "service_busy"
	activityResultDeclined      = "declined"
)

// reward result label:enqueued = 本次插了一行物品指令;no_items = 本活动没有物品奖励;
// owed = 历练结算时该玩家未决指令已满,物品转存待入队表(之后由待入队循环转成指令,绝不跳过)。
// 灯会 / 团圆按"次"计(一次参与一个 label);历练结算按"人"计(一局里每位得奖者一个 label)。
const (
	activityRewardEnqueued = "enqueued"
	activityRewardNoItems  = "no_items"
	activityRewardOwed     = "owed"
)

// online lookup path label:view 失败只降级展示(进度显示 0),claim 失败整次领奖回故障 ——
// 两者的影响不同,分开计才看得出"界面数字不对"与"领不了奖"各是多少。
const (
	activityOnlinePathView  = "view"
	activityOnlinePathClaim = "claim"
)

// assetKindActivity 是 guild_asset_sync_skipped_total 的 kind 取值(复用 B5 的指标,06 §6.15 末行)。
const assetKindActivity = "activity"

var (
	guildActivityActionTotal = metric.NewCounterVec(&metric.CounterVecOpts{
		Namespace: "guild",
		Subsystem: "activity",
		Name:      "action_total",
		Help:      "Guild activity RPC results by type (lantern|reunion|trial|all), action (view|light|claim|invite|respond|launch) and result (a fixed set, see activity_metrics.go).",
		Labels:    []string{"type", "action", "result"},
	})

	guildActivityRewardTotal = metric.NewCounterVec(&metric.CounterVecOpts{
		Namespace: "guild",
		Subsystem: "activity",
		Name:      "reward_total",
		Help:      "Where item rewards go after a successful participation, by type and result (enqueued = an asset op was inserted, no_items = the activity has no items, owed = pending ops were full at trial settlement, so the items were parked in the owed table).",
		Labels:    []string{"type", "result"},
	})

	guildActivityFundsGrantedTotal = metric.NewCounterVec(&metric.CounterVecOpts{
		Namespace: "guild",
		Subsystem: "activity",
		Name:      "funds_granted_total",
		Help:      "Times an activity granted funds to a guild, by type. Lantern and reunion grant at most once per guild per schedule window (a second grant to the same guild in the same window is a bug); trial grants once per funded win, up to the table cap per guild per game day.",
		Labels:    []string{"type"},
	})

	guildActivityOnlineLookupFailedTotal = metric.NewCounterVec(&metric.CounterVecOpts{
		Namespace: "guild",
		Subsystem: "activity",
		Name:      "online_lookup_failed_total",
		Help:      "Times reunion could not read the session Redis while counting online members (timeout, error or an undecodable session value), by path (view = degrades to showing 0, claim = the whole claim returns a fault).",
		Labels:    []string{"path"},
	})
)

// ── 同道历练的结算与后台(06 §6.35)────────────────────────────

// guild_trial_result_total 的 result 取值。前七个由 SettleTrialResult 计(每局每次处理计一次);
// sweeper_* 由巡检器计;decode_error / handler_retry 由结果消费者经 CountTrialResultDecodeError /
// CountTrialResultHandlerRetry 计 —— 指标只在本包注册一次,消费者不许另建同名指标(重复注册会 panic)。
const (
	trialResultSettledWin      = "settled_win"
	trialResultSettledLoss     = "settled_loss"
	trialResultConfigMissing   = "config_missing"
	trialResultDuplicate       = "duplicate"
	trialResultGuildGone       = "guild_gone"
	trialResultBadContext      = "bad_context"
	trialResultContextMismatch = "context_mismatch"
	trialResultPoison          = "poison"
	trialResultDecodeError     = "decode_error"
	trialResultHandlerRetry    = "handler_retry"
	trialResultSweeperRecover  = "sweeper_recovered"
	trialResultSweeperExpired  = "sweeper_expired"
)

// guild_trial_owed_total 的 result 取值。skipped = 资产通道关闭或发号器不可用,本轮不转换(行原样留着)。
const (
	trialOwedConverted = "converted"
	trialOwedStillFull = "still_full"
	trialOwedGone      = "gone"
	trialOwedError     = "error"
	trialOwedSkipped   = "skipped"
)

// trialOwedRowsGaugeCap:待入队积压 gauge 的计数上限(06 §6.32:超过只报上限,不为一个指标做全表扫描)。
const trialOwedRowsGaugeCap = 10000

// 告警直接读的四个积压 gauge 的新鲜度(docs/design/alert-reading-freshness.md)。都由后台循环查库算出来:读库失败时 gauge 停在旧值上,
// 读它的告警不会响,由 GaugeReadingStale 报。StartTrialBackground 登记,算成功、gauge 写好之后记时刻。
const (
	trialOwedRowsReading        gaugefresh.Reading = "guild.trial_owed_rows"
	trialResultOverdueReading   gaugefresh.Reading = "guild.trial_result_overdue"
	warCreditOwedRowsReading    gaugefresh.Reading = "guild.war_credit_owed_rows"
	emblemRefundOwedRowsReading gaugefresh.Reading = "guild.asset_emblem_refund_owed_rows"

	// owedRowsMaxAge:三个积压行数跟着待入队循环走,间隔最长一分钟、一轮各步有自己的预算,十分钟里总该算成过一次。
	owedRowsMaxAge = 10 * time.Minute
)

// guild_trial_launch_recovery_total 的 result 取值:launch 恢复器每认领一条原件、查一次的去向(2026-11-05 修复,r2-guild#1 评审)。
const (
	trialLaunchReleased    = "released"    // 拿到权威终态回执,同事务释放了 launch、参与者与大厅占位
	trialLaunchWaiting     = "waiting"     // 还没有终态(成局中、开局成功截止前、帮会已解散等结果),按退避等下一次检查
	trialLaunchFailed      = "error"       // 取消 RPC 失败、回执矛盾或写库失败,按退避重试
	trialLaunchUndecodable = "undecodable" // 原件行解不开,跳过、留给人工;持续增长要告警
	// trialLaunchClaimFailed 不是逐条原件的去向:一次到期扫描或认领 CAS 失败(TiDB 故障),本副本没向 match 发出任何取消,本轮结束。
	trialLaunchClaimFailed = "claim_error"
)

var (
	guildTrialResultTotal = metric.NewCounterVec(&metric.CounterVecOpts{
		Namespace: "guild",
		Subsystem: "trial",
		Name:      "result_total",
		Help: "Guild trial battle result handling by result: settled_win|settled_loss|config_missing (settled); duplicate (repeated event); " +
			"guild_gone (guild disbanded); bad_context (incomplete context); context_mismatch (the registered row belongs to another guild); poison (deterministic failure, needs a manual grant); " +
			"decode_error|handler_retry (consumer); sweeper_recovered|sweeper_expired (sweeper).",
		Labels: []string{"result"},
	})

	guildTrialResultLagSeconds = metric.NewHistogramVec(&metric.HistogramVecOpts{
		Namespace: "guild",
		Subsystem: "trial",
		Name:      "result_lag_seconds",
		Help:      "Seconds from battle end (finished_at_ms of the result event) to the completion of trial settlement. Observed only when this call actually settles.",
		Buckets:   []float64{0.1, 0.5, 1, 5, 30, 120, 600},
	})

	guildTrialResultOverdue = metric.NewGaugeVec(&metric.GaugeVecOpts{
		Namespace: "guild",
		Subsystem: "trial",
		Name:      "result_overdue",
		Help: "In-flight battles the sweeper saw this round whose result is overdue and that have no result record yet. Only the replica holding the sweep lease reports the real value; the others report 0, " +
			"and alerts take the max across replicas: staying above 0 means some battle has neither a result event nor an SQL terminal outcome.",
	})

	guildTrialOwedTotal = metric.NewCounterVec(&metric.CounterVecOpts{
		Namespace: "guild",
		Subsystem: "trial",
		Name:      "owed_total",
		Help:      "Per-row results of the owed item enqueue loop by result: converted, still_full (pending ops still full), gone (another replica already converted it), error, skipped (asset channel closed or allocator unavailable).",
		Labels:    []string{"result"},
	})

	guildTrialOwedRows = metric.NewGaugeVec(&metric.GaugeVecOpts{
		Namespace: "guild",
		Subsystem: "trial",
		Name:      "owed_rows",
		Help:      "Backlog rows in the owed item table (counted up to 10000). Not going down for a long time means some player's bag stays full, or the asset channel is closed.",
	})

	// 帮战待入账积压(r2-gw#5 / #6)与历练待入队同一写法,跟着同一个循环刷新;告警 GuildWarCreditOwedBacklog。
	guildWarCreditOwedRows = metric.NewGaugeVec(&metric.GaugeVecOpts{
		Namespace: "guild",
		Subsystem: "war",
		Name:      "credit_owed_rows",
		Help:      "Backlog rows in the guild war owed credit table (counted up to 10000). Not going down for a long time means some reward claimant's pending ops stay full, or the role stays frozen for a long time (consignment).",
	})

	guildTrialRegisterFailTotal = metric.NewCounterVec(&metric.CounterVecOpts{
		Namespace: "guild",
		Subsystem: "trial",
		Name:      "register_fail_total",
		Help:      "Times registering the battle row failed after the battle started. Rewards are not affected (settlement registers it later), but the sweeper cannot see this battle until its result arrives.",
	})

	guildTrialLaunchRecoveryTotal = metric.NewCounterVec(&metric.CounterVecOpts{
		Namespace: "guild",
		Subsystem: "trial",
		Name:      "launch_recovery_total",
		Help: "Results of each original check by the trial launch recoverer: released (authoritative terminal outcome, occupancy released), waiting (no terminal outcome yet, checked again with backoff), " +
			"error (RPC or database write failed, retried with backoff), undecodable (the original row cannot be decoded, skipped, needs manual handling); " +
			"plus claim_error: a due scan or claim failed, no cancel was sent, and the round ended.",
		Labels: []string{"result"},
	})
)

// CountTrialResultDecodeError 给结果消费者用:一条消息反序列化失败(已提交 offset、不再处理)。
func CountTrialResultDecodeError() { guildTrialResultTotal.Inc(trialResultDecodeError) }

// CountTrialResultHandlerRetry 给结果消费者用:SettleTrialResult 回了暂时性错误,消费者将退避后重调。
func CountTrialResultHandlerRetry() { guildTrialResultTotal.Inc(trialResultHandlerRetry) }
