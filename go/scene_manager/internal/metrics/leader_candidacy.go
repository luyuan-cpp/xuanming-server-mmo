package metrics

import "github.com/prometheus/client_golang/prometheus"

// 「读不到本 zone 注册表的副本不当领导者」的指标(internal/logic/leader_candidacy.go,
// docs/design/cross-zone-scene-travel.md §11.8)。注册在 metrics.go 的 register() 里。
// 告警见 deploy/k8s/scene-manager-alerts.yaml SceneManagerLeaderCandidacySuspended / SceneManagerLeaderCandidacyWithdrawn。
// 不带 label:每个副本一份,哪个 zone 看同一时刻的日志 "[LeaderCandidacy] ..."。不带 label 也让两条序列在注册时就以 0 出现,
// increase() 抓得到第一次让位。
var (
	// leaderCandidacySuspended:1 = 本副本读不到 etcd 里本 zone 的注册表,因此不参选(在任时已经让位);
	// 0 = 在参选(是不是领导者看 is_leader),或者 LeaderEligible=false 本来就不参选。
	// 全体副本都是 1 时本 zone 没有领导者,变更类后台动作全部暂停。
	leaderCandidacySuspended = prometheus.NewGauge(prometheus.GaugeOpts{
		Subsystem: subsystem,
		Name:      "leader_candidacy_suspended",
		Help:      "1 while this replica stays out of the leader election because it cannot read its zone's scene-node registry from etcd (it steps down first if it was the leader), 0 while it campaigns or is not leader-eligible.",
	})

	// leaderCandidacyWithdrawalsTotal:本副本因为连续读不到注册表而收回参选的次数(在任时即一次让位)。
	// 进程启动后还没读到过的那一段不计:那时它没参过选。
	leaderCandidacyWithdrawalsTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Subsystem: subsystem,
		Name:      "leader_candidacy_withdrawals_total",
		Help:      "Times this replica withdrew from the leader election (releasing leadership if it held it) because its zone's scene-node registry stayed unreadable from etcd beyond the limit.",
	})
)

// SetLeaderCandidacySuspended 记本副本此刻是不是因为读不到注册表而不参选。
func SetLeaderCandidacySuspended(suspended bool) {
	register()
	if suspended {
		leaderCandidacySuspended.Set(1)
		return
	}
	leaderCandidacySuspended.Set(0)
}

// ObserveLeaderCandidacyWithdrawal 记一次收回参选。
func ObserveLeaderCandidacyWithdrawal() {
	register()
	leaderCandidacyWithdrawalsTotal.Inc()
}
