package metrics

import "github.com/prometheus/client_golang/prometheus"

// 战报回放的指标(docs/design/battle-report-replay.md §15)。label 只用封闭集合(丢弃原因 / 查询结局),
// battle_id / player_id 一律只进日志。
var (
	battleReportStoredTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Subsystem: subsystem, Name: "battle_report_stored_total",
		Help: "Battle report body rows written in the terminal outcome transaction (only battles whose replay passed the checks and was stored).",
	})
	battleReportDroppedTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: subsystem, Name: "battle_report_dropped_total",
		Help: "Terminal outcome requests whose replay was not stored, by reason (invalid_envelope|too_large|not_requested). The terminal outcome still commits.",
	}, []string{"reason"})
	battleReportEvictedTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Subsystem: subsystem, Name: "battle_report_evicted_total",
		Help: "Battle report list rows pushed out by newer battles after exceeding the per-player retention count.",
	})
	battleReportReplayMismatchTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Subsystem: subsystem, Name: "battle_report_replay_mismatch_total",
		Help: "Retried terminal outcome requests whose replay does not match the digest stored in the database. Should always be 0; alert when non-zero. The stored copy is kept and the receipt is returned as usual.",
	})
	battleReportGetTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: subsystem, Name: "battle_report_get_total",
		Help: "Client battle report queries by rpc (list|get) and result (ok|not_found|no_session|error).",
	}, []string{"rpc", "result"})
)

func battleReportCollectors() []prometheus.Collector {
	return []prometheus.Collector{battleReportStoredTotal, battleReportDroppedTotal, battleReportEvictedTotal, battleReportReplayMismatchTotal, battleReportGetTotal}
}

// ObserveBattleReportStored 记一行写入的战报正文。
func ObserveBattleReportStored() { battleReportStoredTotal.Inc() }

// ObserveBattleReportDropped 记一次被丢弃的回放(终局照常提交)。
func ObserveBattleReportDropped(reason string) {
	battleReportDroppedTotal.WithLabelValues(reason).Inc()
}

// ObserveBattleReportEvicted 记被挤出的列表行数。
func ObserveBattleReportEvicted(rows int) {
	if rows > 0 {
		battleReportEvictedTotal.Add(float64(rows))
	}
}

// ObserveBattleReportReplayMismatch 记一次终局重放时的回放摘要不一致。
func ObserveBattleReportReplayMismatch() { battleReportReplayMismatchTotal.Inc() }

// ObserveBattleReportGet 记一次客户端查询的结局。
func ObserveBattleReportGet(rpc, result string) {
	battleReportGetTotal.WithLabelValues(rpc, result).Inc()
}
