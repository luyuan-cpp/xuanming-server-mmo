package metrics

import "github.com/prometheus/client_golang/prometheus"

// 战斗剧本的指标(docs/design/battle-script.md §9)。label 只用封闭集合,script_id / player_id 一律只进日志。
var (
	battleScriptResolveTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: subsystem, Name: "battle_script_resolve_total",
		Help: "Battle script resolution for each side when creating a battle room, by side (player|monster) and outcome (chosen_official|chosen_player|bound|none|fell_back). fell_back means the selected script could not be used (database read failed, script invalidated or tables changed) and the side fell back to the official binding or to no script.",
	}, []string{"side", "outcome"})
	battleScriptRequestTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: subsystem, Name: "battle_script_request_total",
		Help: "Battle script RPC results by rpc (list|submit|delete|loadout|review_list|review) and result (ok|rejected|denied|error).",
	}, []string{"rpc", "result"})
	// battleScriptReviewPurgedTotal 保留期清理删除的审核流水行数(battle-script.md §6.4)。
	battleScriptReviewPurgedTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Subsystem: subsystem, Name: "battle_script_review_purged_total",
		Help: "match_battle_script_review rows past BattleScript.ReviewRetentionDays deleted by the retention purge.",
	})
)

func battleScriptCollectors() []prometheus.Collector {
	return []prometheus.Collector{battleScriptResolveTotal, battleScriptRequestTotal, battleScriptReviewPurgedTotal}
}

// ObserveBattleScriptReviewPurged 记一轮保留期清理删除的审核流水行数。
func ObserveBattleScriptReviewPurged(rows int64) {
	if rows > 0 {
		battleScriptReviewPurgedTotal.Add(float64(rows))
	}
}

// ObserveBattleScriptResolve 记建房时一方的剧本解析结局。
func ObserveBattleScriptResolve(side, outcome string) {
	battleScriptResolveTotal.WithLabelValues(side, outcome).Inc()
}

// ObserveBattleScriptRequest 记一次剧本接口调用的结局。
func ObserveBattleScriptRequest(rpc, result string) {
	battleScriptRequestTotal.WithLabelValues(rpc, result).Inc()
}
