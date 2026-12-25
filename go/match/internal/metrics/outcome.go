package metrics

import (
	"shared/gaugefresh"
	"shared/looplive"

	"github.com/prometheus/client_golang/prometheus"
)

// 全球终局恢复与终局发件箱的指标(2026-10-30,评审 B-4 / B-6)。label 只用 kind(result / first / waiting)与
// 投递结局的封闭集合(取值见 authority 包 OutboxKind* / OutboxPublished 等),battle_id / player_id 一律只进日志。
// 存量与积压 gauge 由每个副本每分钟的巡检各写一份(读的是同一个全局 TiDB),看板与告警按 max() 聚合;
// 投递计数每个副本各报一份,按 sum() 聚合。
var (
	globalExpiredStranded = prometheus.NewGauge(prometheus.GaugeOpts{
		Subsystem: subsystem, Name: "global_expired_stranded_formations",
		Help: "Global formations past the authoritative deadline whose candidate shape keeps them out of expired terminal outcome recovery (audited every minute; tickets stay in state 2/3; handle per cross-zone-matchmaking.md 13.3).",
	})
	outcomeOutboxBacklogRows = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Subsystem: subsystem, Name: "outcome_outbox_backlog_rows",
		Help: "Pending terminal outcome outbox rows by kind (every minute, counted up to 10000 per kind): result = COMPLETE but not yet published to Kafka; first = personal settlement not yet in the inbox; waiting = in the inbox and waiting for APPLIED (offline players stay here for a long time).",
	}, []string{"kind"})
	outcomeOutboxOldestAge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Subsystem: subsystem, Name: "outcome_outbox_oldest_pending_age_seconds",
		Help: "Seconds since archiving of the oldest terminal outcome outbox row of each kind, among the 10000 due first (every minute; 0 when there is no backlog).",
	}, []string{"kind"})
	outcomeOutboxDeliveryTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: subsystem, Name: "outcome_outbox_delivery_total",
		Help: "Terminal outcome outbox row handling by kind and outcome (published|pending|applied|role_removed|failed|corrupt|claim_lost|deferred|store_error); role_removed means the role was deleted and its personal settlement was voided with it.",
	}, []string{"kind", "outcome"})
	globalDeadlineAbortOverdue = prometheus.NewGauge(prometheus.GaugeOpts{
		Subsystem: subsystem, Name: "global_deadline_abort_overdue_formations",
		Help: "In-flight adjudicable global formations that still have no terminal outcome past the latest settle time after their deadline (about 16 minutes), audited every minute (2026-11-11). Above 0 means expiry recovery cannot keep up with the backlog or match / its database has been unavailable for a long time, and scene may already have released the freeze at its freeze hold cap; handle per cross-zone-matchmaking.md 13.3 (add replicas or check the database).",
	})
	globalDeadlineAbortOverdueOldest = prometheus.NewGauge(prometheus.GaugeOpts{
		Subsystem: subsystem, Name: "global_deadline_abort_overdue_oldest_seconds",
		Help: "Seconds the oldest formation counted in match_global_deadline_abort_overdue_formations is overdue (audited every minute; 0 when none is overdue).",
	})
	// OutcomeOutboxLive 是终局发件箱投递循环的活性,指标 match_outcome_outbox_last_run_unixtime(缺口清单第 25 条第五批,
	// docs/design/assetop-redelivery-sharding-20261110.md §14.8;口径在 shared/looplive 的包注释)。发件箱按片分给各 stable 副本之后,
	// 一个副本的循环停住,它名下的片就没人投,别的副本照常推进;告警 MatchOutcomeOutboxLoopStalled 按副本判。
	// canary(不跑发件箱)与已经有意停掉循环的副本没有序列。只由 svc 的 runOutcomeOutbox 写。
	OutcomeOutboxLive = looplive.New(prometheus.GaugeOpts{
		Subsystem: subsystem, Name: "outcome_outbox_last_run_unixtime",
		Help: "Unix time at which the terminal outcome outbox delivery loop last finished a pass (success or failure both count, a pass that panicked does not; also written once when the loop starts). The series exists only while the loop runs; a value that stops advancing means the loop is stuck.",
	})
)

// 三组巡检读数的新鲜度(docs/design/alert-reading-freshness.md):查库失败时 gauge 停在旧值上,读它的告警不会响,由 GaugeReadingStale 报。
// 起巡检循环时登记(logic/matcher.go);巡检只在读成功之后才调下面的 Set*,记时刻就跟着它们走。
const (
	StrandedFormationsReading   gaugefresh.Reading = "match.global_expired_stranded_formations"
	DeadlineAbortOverdueReading gaugefresh.Reading = "match.global_deadline_abort_overdue"
	OutcomeOutboxBacklogReading gaugefresh.Reading = "match.outcome_outbox_backlog"
)

func outcomeCollectors() []prometheus.Collector {
	return []prometheus.Collector{globalExpiredStranded, outcomeOutboxBacklogRows, outcomeOutboxOldestAge, outcomeOutboxDeliveryTotal,
		globalDeadlineAbortOverdue, globalDeadlineAbortOverdueOldest, OutcomeOutboxLive.Collector()}
}

// SetGlobalDeadlineAbortOverdue 写「超期未作废」的存量与最早一局超期的秒数(0 也写:恢复跟上之后读数要能回落)。
func SetGlobalDeadlineAbortOverdue(count uint64, oldestOverdueSeconds float64) {
	globalDeadlineAbortOverdue.Set(float64(count))
	globalDeadlineAbortOverdueOldest.Set(oldestOverdueSeconds)
	DeadlineAbortOverdueReading.Refreshed()
}

// SetGlobalExpiredStranded 写到期滞留成局的存量(0 也写:处置之后读数要能回落)。
func SetGlobalExpiredStranded(count uint64) {
	globalExpiredStranded.Set(float64(count))
	StrandedFormationsReading.Refreshed()
}

// SetOutcomeOutboxBacklog 写终局发件箱一类的积压条数与最老待投年龄。
func SetOutcomeOutboxBacklog(kind string, rows uint64, oldestAgeSeconds float64) {
	outcomeOutboxBacklogRows.WithLabelValues(kind).Set(float64(rows))
	outcomeOutboxOldestAge.WithLabelValues(kind).Set(oldestAgeSeconds)
	OutcomeOutboxBacklogReading.Refreshed()
}

// ObserveOutcomeOutboxDelivery 记终局发件箱一行的处理结局;并发投递时会被多个 goroutine 同时调用(计数器并发安全)。
func ObserveOutcomeOutboxDelivery(kind, outcome string) {
	outcomeOutboxDeliveryTotal.WithLabelValues(kind, outcome).Inc()
}
