package metrics

import "github.com/prometheus/client_golang/prometheus"

// txRolledBackTotal 数 authority.Store.Fenced 里被整笔回滚、可以重做的事务。重做会把冲突盖住,玩家和返回值都看不出来,所以按原因计数。
// cause 是库报的错误号;连接在提交前断开时是 aborted。死锁(1213)正常是 0,出现就说明有两处加锁顺序相反,
// 告警 MatchTransactionDeadlock(deploy/k8s/match-alerts.yaml)数它。
var txRolledBackTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Subsystem: subsystem, Name: "tx_rolled_back_total",
	Help: "Match transactions rolled back by a conflict and safe to rerun, by cause (1213 deadlock, 1205 lock wait timeout, 9007 write conflict, " +
		"aborted: connection lost before commit).",
}, []string{"cause"})

// txRollbackCollector 先把各条序列置成 0:序列第一次出现就是 1 的话,告警里的 increase() 看不到这一次。
func txRollbackCollector() prometheus.Collector {
	for _, cause := range []string{"1213", "1205", "9007", "aborted"} {
		txRolledBackTotal.WithLabelValues(cause)
	}
	return txRolledBackTotal
}

// ObserveTxRollback 记一笔被整笔回滚的事务。
func ObserveTxRollback(cause string) { txRolledBackTotal.WithLabelValues(cause).Inc() }

// TxRollbackValue 读回某个原因的计数(单测断言用)。
func TxRollbackValue(cause string) float64 { return counterVecValue(txRolledBackTotal, cause) }
