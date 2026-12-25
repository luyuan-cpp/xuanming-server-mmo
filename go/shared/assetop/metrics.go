package assetop

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	assetpb "proto/common/asset"
	"shared/gaugefresh"
	"shared/looplive"
)

// 指标(规格 §4.19 metrics.go、§4.41 的追加项)。
//
// 铁律:label 全部低基数。**player_id / op_id / seq 一律不进 label**(AGENTS §11.3),
// 它们只进日志。要按玩家查一笔操作,走日志里的 op_id 或 scene 流水的 correlation_id。
//
// service 做成 ConstLabels:一个进程里只有一个 assetop 使用者,省得每个调用点都传一次
// 却又可能传错。

// Metrics 是本包全部指标的持有者。
//
// 允许为 nil:所有方法都做了 nil 判断,这样「不接指标」的调用方(单测、工具)
// 不必造一个假的注册表。
type Metrics struct {
	rpcTotal            *prometheus.CounterVec
	rpcSeconds          *prometheus.HistogramVec
	requeryTotal        *prometheus.CounterVec
	finalizeTotal       *prometheus.CounterVec
	rescheduleTotal     *prometheus.CounterVec
	rescheduleLostTotal *prometheus.CounterVec
	unknownTotal        *prometheus.CounterVec
	outcomeFlipTotal    *prometheus.CounterVec
	partialTotal        *prometheus.CounterVec
	claimTotal          *prometheus.CounterVec
	ledgerReadTotal     *prometheus.CounterVec
	manualResolveTotal  *prometheus.CounterVec
	storeErrorsTotal    *prometheus.CounterVec
	pendingOldestAge    *prometheus.GaugeVec

	// 以下为落地恢复追加(docs/design/landing-recovery-sync-digest.md §5.3、§6.2、§6.3)。
	wakeTotal             *prometheus.CounterVec
	pendingRows           *prometheus.GaugeVec
	pendingClassOldestAge *prometheus.GaugeVec
	abandonedTotal        *prometheus.CounterVec
	abandonSkippedTotal   *prometheus.CounterVec

	// ownedShards 是缺口清单第 25 条追加(docs/design/assetop-redelivery-sharding-20261110.md):本副本此刻负责的
	// 到期扫描片数。用不带可变 label 的 GaugeVec 而不是 Gauge:Gauge 一注册就报 0,没绑分工的循环(单测、离线工具)
	// 会显得「一片都不负责」,实际它们扫的是全部行;GaugeVec 在第一次 Set 之前没有序列。
	// 告警(deploy/k8s/asset-channel-alerts.yaml 的 asset-channel.work-shards 组)按 sum by (namespace, service) 判它是否为 64。
	ownedShards *prometheus.GaugeVec

	// wakeSubscribedShards 是全部 Redis 上 Cluster 第 3 批追加(docs/design/redis-cluster-all-domains-20261110.md §4.6):本副本此刻
	// 已确认订上的落地唤醒片数(shared/assetopwake 只订本副本负责的片)。形状与 ownedShards 相同;各 stable 副本加起来应为 64,
	// 少于 64 = 有片的唤醒没人收(退回原退避)。告警在 asset-channel-alerts.yaml。
	wakeSubscribedShards *prometheus.GaugeVec

	// loopLive 是缺口清单第 25 条第四批追加(设计 §14.3):重投循环(Loop.Run)的活性,指标 assetop_loop_last_run_unixtime。
	// 写入与删除的口径在 shared/looplive 的包注释,所有按片分工的循环共用一份。告警 AssetOpRedeliveryLoopStalled
	// (asset-channel-alerts.yaml 的 asset-channel.loop-liveness 组)按副本逐条判它停住多久:分片之后停住的副本名下的片没人扫,
	// 而 assetop_owned_shards 之和仍是 64。
	loopLive *looplive.Gauge

	// auditReading 是日对账写的两组按类 gauge(pendingRows、pendingClassOldestAge)的新鲜度(2026-12-25):缺省一天才算一次,
	// 而且只有当选的副本在算。没人当选、或每次都数不出来时它们没有序列或停在旧值上,读它们的告警(AssetOpOnlineRetryStuck、
	// AssetOpAlertClassRows)从此不响,由 GaugeReadingStale 报(docs/design/alert-reading-freshness.md)。
	auditReading gaugefresh.Reading
}

// NewMetrics 在 reg 上注册本包的全部指标。
// reg 为 nil 时只构造不注册(promauto 的既定行为),单测可以放心用。
func NewMetrics(reg prometheus.Registerer, service string) *Metrics {
	m := newMetrics(reg, service)
	m.primeAbandonSkipped()
	return m
}

// primeAbandonSkipped 把放弃跳过计数的每个原因(集合封闭,abandonSkipNames)在起服时置 0:
// 序列不先存在时,按 increase() 看不出第一次跳过。
func (m *Metrics) primeAbandonSkipped() {
	for r := abandonSkipLocated; r < abandonSkipCount; r++ {
		m.abandonSkippedTotal.WithLabelValues(r.String()).Add(0)
	}
}

func newMetrics(reg prometheus.Registerer, service string) *Metrics {
	f := promauto.With(reg)
	labels := prometheus.Labels{"service": service}
	return &Metrics{
		rpcTotal: f.NewCounterVec(prometheus.CounterOpts{
			Name:        "assetop_rpc_total",
			Help:        "Asset RPCs by outcome. error means a transport failure; no_location means the RPC was never sent.",
			ConstLabels: labels,
		}, []string{"stream", "rpc", "outcome"}),
		rpcSeconds: f.NewHistogramVec(prometheus.HistogramOpts{
			Name:        "assetop_rpc_seconds",
			Help:        "Duration of a single asset RPC (including queueing on the scene loop thread).",
			Buckets:     []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5},
			ConstLabels: labels,
		}, []string{"rpc"}),
		requeryTotal: f.NewCounterVec(prometheus.CounterOpts{
			Name:        "assetop_requery_total",
			Help:        "Durability requeries by result (durable|timeout|error). durable means the requery saw it persisted; timeout means it was still not persisted when the budget ran out; error means the requery failed.",
			ConstLabels: labels,
		}, []string{"rpc", "result"}),
		finalizeTotal: f.NewCounterVec(prometheus.CounterOpts{
			Name:        "assetop_finalize_total",
			Help:        "Outbox rows finalized, by final status.",
			ConstLabels: labels,
		}, []string{"stream", "status"}),
		rescheduleTotal: f.NewCounterVec(prometheus.CounterOpts{
			Name:        "assetop_reschedule_total",
			Help:        "Reschedules by reason (await_durable|retry|offline|alert). offline means the row was moved to the offline parking tier.",
			ConstLabels: labels,
		}, []string{"stream", "reason"}),
		// 与 reschedule_total 分开而不是给它加一个 reason:那边数的是「排好了下一次」,
		// 这边数的是「这次白跑了」,混在一起会让积压排查把两件事当成同一件。
		rescheduleLostTotal: f.NewCounterVec(prometheus.CounterOpts{
			Name:        "assetop_reschedule_lost_total",
			Help:        "Reschedules that did not land: the lease had been taken over by another replica, so the result computed by this delivery was discarded.",
			ConstLabels: labels,
		}, []string{"stream"}),
		unknownTotal: f.NewCounterVec(prometheus.CounterOpts{
			Name:        "assetop_unknown_total",
			Help:        "Times scene answered UNKNOWN (config mismatch / stale epoch / sequence gap / signature verification failure); must alert.",
			ConstLabels: labels,
		}, []string{"stream"}),
		outcomeFlipTotal: f.NewCounterVec(prometheus.CounterOpts{
			Name:        "assetop_outcome_flip_total",
			Help:        "Times two queries of the same seq returned different final outcomes; this violates invariant I2 and must alert.",
			ConstLabels: labels,
		}, []string{"stream"}),
		partialTotal: f.NewCounterVec(prometheus.CounterOpts{
			Name:        "assetop_partial_total",
			Help:        "Partial grants; the counterpart ledger is not updated, so manual compensation is required.",
			ConstLabels: labels,
		}, []string{"stream"}),
		claimTotal: f.NewCounterVec(prometheus.CounterOpts{
			Name:        "assetop_claim_total",
			Help:        "Single-row claims by result (claimed|lost|poison). lost means another replica claimed the row or it was already finalized; poison means its payload cannot be decoded.",
			ConstLabels: labels,
		}, []string{"result"}),
		ledgerReadTotal: f.NewCounterVec(prometheus.CounterOpts{
			Name: "assetop_ledger_read_total",
			Help: "Reads of the persisted ledger by result (finalized|unseen|absent|error|unwired)." +
				" unwired means no ledger reader is attached, which CheckWiring should have refused at startup.",
			ConstLabels: labels,
		}, []string{"result"}),
		manualResolveTotal: f.NewCounterVec(prometheus.CounterOpts{
			Name:        "assetop_manual_resolve_total",
			Help:        "Manual finalizations, by final status.",
			ConstLabels: labels,
		}, []string{"status"}),
		storeErrorsTotal: f.NewCounterVec(prometheus.CounterOpts{
			Name: "assetop_store_errors_total",
			Help: "Business store errors by op (list|claim|decode|finalize|reschedule|ledger_read|pending_age|manual_resolve" +
				"|wake_list|audit|abandon_list|abandon|abandon_release).",
			ConstLabels: labels,
		}, []string{"op"}),
		pendingOldestAge: f.NewGaugeVec(prometheus.GaugeOpts{
			Name:        "assetop_pending_oldest_age_seconds",
			Help:        "Age of the oldest pending row among the 10000 most overdue for redelivery (exact below 10000 pending rows, a lower bound above); long past the business deadline means the row is stuck.",
			ConstLabels: labels,
		}, []string{"stream"}),
		wakeTotal: f.NewCounterVec(prometheus.CounterOpts{
			Name:        "assetop_wake_total",
			Help:        "Landing wakeups by result (received|deduped|dropped|woke|none|error). A wakeup is only a hint; a lost one falls back to the normal backoff.",
			ConstLabels: labels,
		}, []string{"result"}),
		// 下面两个按类拆分的 gauge 刻意**不**与 assetop_pending_oldest_age_seconds 同名:同一注册表里
		// 同名指标必须同一组 label,给它加 class 会改掉原序列,原有按 stream 的告警与看板跟着失效。
		// 由日对账(AuditOnce)刷新,只有执行对账的那个副本报这组值。
		pendingRows: f.NewGaugeVec(prometheus.GaugeOpts{
			Name:        "assetop_pending_rows",
			Help:        "Pending rows at the daily audit by class (online_retry|offline|alert|abandon_candidate).",
			ConstLabels: labels,
		}, []string{"stream", "class"}),
		pendingClassOldestAge: f.NewGaugeVec(prometheus.GaugeOpts{
			Name:        "assetop_pending_class_oldest_age_seconds",
			Help:        "Age of the oldest pending row per class at the daily audit; the stuck-row alert only looks at class=online_retry.",
			ConstLabels: labels,
		}, []string{"stream", "class"}),
		abandonedTotal: f.NewCounterVec(prometheus.CounterOpts{
			Name:        "assetop_abandoned_total",
			Help:        "Rows abandoned automatically (ABANDONED). Every such row is the basis for manual compensation; any increase should be audited.",
			ConstLabels: labels,
		}, []string{"stream"}),
		abandonSkippedTotal: f.NewCounterVec(prometheus.CounterOpts{
			Name: "assetop_abandon_skipped_total",
			Help: "Abandon candidates skipped by reason (located|recent|ledger_seen|ledger_error|ledger_unknown|lease_lost|store_error|not_candidate)." +
				" located means the owner row has not been released (the player still has a holder).",
			ConstLabels: labels,
		}, []string{"reason"}),
		ownedShards: f.NewGaugeVec(prometheus.GaugeOpts{
			Name: "assetop_owned_shards",
			Help: "Due-scan shards this replica currently owns (0..64, sharded by player_id); the stable replicas should add up to 64, " +
				"give or take a few shards for a few seconds while the membership table changes. Reported only by a redelivery loop bound to shard assignment.",
			ConstLabels: labels,
		}, nil),
		wakeSubscribedShards: f.NewGaugeVec(prometheus.GaugeOpts{
			Name: "assetop_wake_subscribed_shards",
			Help: "Landing wakeup shards this replica has confirmed subscriptions to (0..64, sharded by player_id); the stable replicas should add up to 64, " +
				"give or take a few shards for a few seconds while the membership table changes or subscriptions are renewed. Reported only by replicas running the landing wakeup subscription.",
			ConstLabels: labels,
		}, nil),
		loopLive: looplive.NewRegistered(reg, prometheus.GaugeOpts{
			Name: "assetop_loop_last_run_unixtime",
			Help: "Unix time at which the redelivery loop last finished a pass (success or failure both count, a pass that panicked does not; also written once when the loop starts). " +
				"The series exists only while the loop runs; a value that stops advancing means the loop is stuck.",
			ConstLabels: labels,
		}),
		auditReading: gaugefresh.Reading(service + ".asset_op_audit"),
	}
}

// streamLabels 是流号到 label 的平铺表,下标即枚举值。
var streamLabels = [...]string{
	"unspecified",
	"guild_debit",
	"guild_credit",
	"trade_debit",
	"trade_credit",
	"system_credit",
	"gm_recall",
}

// 编译期断言:表长必须正好覆盖到最后一个流。新增流忘了加 label 时这行报错,
// 而不是等到线上看见一堆 "other"。
var _ = [1]struct{}{}[len(streamLabels)-1-int(assetpb.AssetOpStream_ASSET_OP_STREAM_GM_RECALL)]

// StreamLabel 把流号转成低基数 label;越界值统一归到 "other",绝不把原始数值放进 label。
func StreamLabel(s assetpb.AssetOpStream) string {
	if s < 0 || int(s) >= len(streamLabels) {
		return "other"
	}
	return streamLabels[s]
}

// outcomeLabels 下标即 AssetOpOutcome 的枚举值。
var outcomeLabels = [...]string{"unknown", "applied", "rejected", "retry", "not_here"}

var _ = [1]struct{}{}[len(outcomeLabels)-1-int(assetpb.AssetOpOutcome_ASSET_OP_OUTCOME_NOT_HERE)]

// 两个不来自 scene 的结局 label:传输层失败,以及压根没发出去。
const (
	outcomeLabelError      = "error"
	outcomeLabelNoLocation = "no_location"
)

func outcomeLabel(o assetpb.AssetOpOutcome) string {
	if o < 0 || int(o) >= len(outcomeLabels) {
		return "other"
	}
	return outcomeLabels[o]
}

func (m *Metrics) observeRPC(stream assetpb.AssetOpStream, rpc RPC, outcome string, seconds float64) {
	if m == nil {
		return
	}
	m.rpcTotal.WithLabelValues(StreamLabel(stream), rpc.String(), outcome).Inc()
	m.rpcSeconds.WithLabelValues(rpc.String()).Observe(seconds)
}

// incRPCNoLocation 记一次「没发出去」。它不进耗时直方图:没有网络往返可言。
func (m *Metrics) incRPCNoLocation(stream assetpb.AssetOpStream, rpc RPC) {
	if m == nil {
		return
	}
	m.rpcTotal.WithLabelValues(StreamLabel(stream), rpc.String(), outcomeLabelNoLocation).Inc()
}

func (m *Metrics) incRequery(rpc RPC, result string) {
	if m == nil {
		return
	}
	m.requeryTotal.WithLabelValues(rpc.String(), result).Inc()
}

func (m *Metrics) incFinalize(stream assetpb.AssetOpStream, status Status) {
	if m == nil {
		return
	}
	m.finalizeTotal.WithLabelValues(StreamLabel(stream), status.String()).Inc()
}

func (m *Metrics) incReschedule(stream assetpb.AssetOpStream, reason string) {
	if m == nil {
		return
	}
	m.rescheduleTotal.WithLabelValues(StreamLabel(stream), reason).Inc()
}

func (m *Metrics) incRescheduleLost(stream assetpb.AssetOpStream) {
	if m == nil {
		return
	}
	m.rescheduleLostTotal.WithLabelValues(StreamLabel(stream)).Inc()
}

func (m *Metrics) incUnknown(stream assetpb.AssetOpStream) {
	if m == nil {
		return
	}
	m.unknownTotal.WithLabelValues(StreamLabel(stream)).Inc()
}

func (m *Metrics) incOutcomeFlip(stream assetpb.AssetOpStream) {
	if m == nil {
		return
	}
	m.outcomeFlipTotal.WithLabelValues(StreamLabel(stream)).Inc()
}

func (m *Metrics) incPartial(stream assetpb.AssetOpStream) {
	if m == nil {
		return
	}
	m.partialTotal.WithLabelValues(StreamLabel(stream)).Inc()
}

func (m *Metrics) incClaim(result string) {
	if m == nil {
		return
	}
	m.claimTotal.WithLabelValues(result).Inc()
}

func (m *Metrics) incLedgerRead(result string) {
	if m == nil {
		return
	}
	m.ledgerReadTotal.WithLabelValues(result).Inc()
}

func (m *Metrics) incManualResolve(status Status) {
	if m == nil {
		return
	}
	m.manualResolveTotal.WithLabelValues(status.String()).Inc()
}

func (m *Metrics) incStoreError(op string) {
	if m == nil {
		return
	}
	m.storeErrorsTotal.WithLabelValues(op).Inc()
}

func (m *Metrics) setPendingOldestAge(stream assetpb.AssetOpStream, seconds float64) {
	if m == nil {
		return
	}
	m.pendingOldestAge.WithLabelValues(StreamLabel(stream)).Set(seconds)
}

// setOwnedShards 记本副本本轮负责的到期扫描片数(Loop.listDue,只在绑了分工时调)。
func (m *Metrics) setOwnedShards(n int) {
	if m == nil {
		return
	}
	m.ownedShards.WithLabelValues().Set(float64(n))
}

// SetWakeSubscribedShards 记本副本此刻已确认订上的落地唤醒片数(shared/assetopwake 在每次订上与断开时调)。
func (m *Metrics) SetWakeSubscribedShards(n int) {
	if m == nil {
		return
	}
	m.wakeSubscribedShards.WithLabelValues().Set(float64(n))
}

// loopLiveness 返回重投循环的活性 gauge。不接指标(m 为 nil)时回 nil:looplive.Gauge 的 nil 接收者照常跑每一轮,只是不写时刻。
func (m *Metrics) loopLiveness() *looplive.Gauge {
	if m == nil {
		return nil
	}
	return m.loopLive
}

// WakeResult 是 assetop_wake_total 的 result label(docs/design/landing-recovery-sync-digest.md §5.3)。
//
// 两处计数,各管一段,不重复:
//   - shared/assetopwake(订阅端)计 received / deduped / dropped,以及消息本身非法、去重键写失败的 error;
//   - Loop.WakePlayer 计 woke(至少处理了一行)/ none(该玩家没有可领的行,或 Store 不支持按玩家列出)
//     / error(列出失败,或唤醒总预算不足一个 OpBudget —— 超时配错)。
type WakeResult uint8

const (
	// WakeReceived 收到一条唤醒消息(在任何判断之前计)。
	WakeReceived WakeResult = iota + 1
	// WakeDeduped 别的副本已经领走这次唤醒(去重键已存在)。
	WakeDeduped
	// WakeDropped 本副本的唤醒并发已满,直接丢弃(唤醒只是提示)。
	WakeDropped
	// WakeWoke 至少一行走完了 Claim + ProcessOne。
	WakeWoke
	// WakeNone 没有可处理的行。
	WakeNone
	// WakeError 消息非法、去重键写失败、列出失败,或唤醒总预算不足一个 OpBudget。
	WakeError

	wakeResultCount
)

var wakeResultNames = [...]string{"invalid", "received", "deduped", "dropped", "woke", "none", "error"}

var _ = [1]struct{}{}[len(wakeResultNames)-int(wakeResultCount)]

// String 返回 label 值;越界回 "invalid"。
func (r WakeResult) String() string {
	if r >= wakeResultCount {
		return wakeResultNames[0]
	}
	return wakeResultNames[r]
}

// IncWake 记一次唤醒结果。导出是给 shared/assetopwake 用的:同一个指标只能注册一次,
// 订阅端与 Loop 共用这一份(nil 接收者安全)。
func (m *Metrics) IncWake(r WakeResult) {
	if m == nil {
		return
	}
	m.wakeTotal.WithLabelValues(r.String()).Inc()
}

func (m *Metrics) setPendingClass(stream assetpb.AssetOpStream, class PendingClass, rows uint64, oldestAgeSeconds float64) {
	if m == nil {
		return
	}
	m.pendingRows.WithLabelValues(StreamLabel(stream), class.String()).Set(float64(rows))
	m.pendingClassOldestAge.WithLabelValues(StreamLabel(stream), class.String()).Set(oldestAgeSeconds)
}

// resetPendingClass 清掉按类的两组 gauge。只在对账执行者卸任(RunMaintenance 退出)时调:
// 卸任副本的旧值若一直挂在 /metrics 上,会和新执行者的值一起被 max() 取到。
func (m *Metrics) resetPendingClass() {
	if m == nil {
		return
	}
	m.pendingRows.Reset()
	m.pendingClassOldestAge.Reset()
}

// expectAudit 登记日对账最迟多久算出来一次,会跑日对账的每个副本都登记(没当选的也登记)。
func (m *Metrics) expectAudit(maxAge time.Duration) {
	if m == nil {
		return
	}
	m.auditReading.Expect(maxAge)
}

// auditRefreshed 记下日对账刚算成功了一轮。
func (m *Metrics) auditRefreshed() {
	if m == nil {
		return
	}
	m.auditReading.Refreshed()
}

func (m *Metrics) incAbandoned(stream assetpb.AssetOpStream) {
	if m == nil {
		return
	}
	m.abandonedTotal.WithLabelValues(StreamLabel(stream)).Inc()
}

func (m *Metrics) incAbandonSkipped(reason abandonSkip) {
	if m == nil {
		return
	}
	m.abandonSkippedTotal.WithLabelValues(reason.String()).Inc()
}
