// Package metrics 只观测现役 SQL 排行榜和持久奖励工作器；不恢复已删除的 Redis 消费者指标。
package metrics

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"
)

const subsystem = "rank"

const (
	OperationOpen   = "open"
	OperationSubmit = "submit"
	OperationFreeze = "freeze"
	OperationRemove = "remove"
	OperationDelete = "delete"
	WriteOK         = "ok"
	WriteReplay     = "replay"
	WriteRejected   = "rejected"
	WriteError      = "error"
	RewardDelivered = "delivered"
	RewardUnknown   = "unknown"
	RewardRejected  = "rejected"
	RewardInvalid   = "invalid"
	RewardBusy      = "busy"
	RewardError     = "error"
	// RewardAbandoned 本次明确拒收后奖励转放弃终态(已过期或尝试次数到顶),工作器不再投,需要人工核对重投。
	RewardAbandoned = "abandoned"
	// 要双人复核批准记录的两个管理方法(调用方 admin),admin_unapproved_command_total 的 method 取值。
	AdminMethodRemoveEntry      = "RemoveRankEntry"
	AdminMethodDeleteGeneration = "DeleteRankGeneration"
)

type collectors struct {
	write    *prometheus.CounterVec
	dispatch *prometheus.CounterVec
	scan     *prometheus.CounterVec
	dueDelay *prometheus.GaugeVec
	// unapproved 计调用方 admin 不带双人复核批准记录却被接受的删除;只在 AdminAllowUnapproved 打开时增长,集群里应当恒为 0。
	unapproved *prometheus.CounterVec
}

func newCollectors() *collectors {
	return &collectors{
		write: prometheus.NewCounterVec(prometheus.CounterOpts{
			Subsystem: subsystem,
			Name:      "write_total",
			Help:      "Final results of the SQL domain write APIs by operation (open|submit|freeze|remove|delete) and outcome (ok|replay|rejected|error). ok means the commit was confirmed; replaying the original receipt counts as replay; an unknown commit outcome counts only as error.",
		}, []string{"operation", "outcome"}),
		dispatch: prometheus.NewCounterVec(prometheus.CounterOpts{
			Subsystem: subsystem,
			Name:      "reward_dispatch_total",
			Help:      "Final results of the durable reward worker by outcome (delivered|unknown|rejected|invalid|busy|error|abandoned). delivered requires both a received mail ID and a confirmed commit of the terminal reward state in SQL; abandoned means an explicit rejection after the reward expired or reached its attempt cap, which moves it to the abandoned terminal state.",
		}, []string{"outcome"}),
		scan: prometheus.NewCounterVec(prometheus.CounterOpts{
			Subsystem: subsystem,
			Name:      "reward_scan_total",
			Help:      "Scans for due rewards through the existing (status, next_attempt_ms) index by outcome (ok|error). An error does not clear the last rank_reward_due_delay_seconds value.",
		}, []string{"outcome"}),
		// 无标签 GaugeVec 在首次真实成功扫描前没有样本，不能把尚未查询伪装成空队列。
		dueDelay: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Subsystem: subsystem,
			Name:      "reward_due_delay_seconds",
			Help:      "Delay of the oldest due reward past its next_attempt_ms in the last successful SQL scan. A truly empty result sets 0; a failed scan keeps the old value.",
		}, nil),
		unapproved: prometheus.NewCounterVec(prometheus.CounterOpts{
			Subsystem: subsystem,
			Name:      "admin_unapproved_command_total",
			Help:      "RankAdmin removals by caller admin accepted without a dual-control approval record (only while AdminAllowUnapproved is on).",
		}, []string{"method"}),
	}
}

var current = newCollectors()
var registerOnce sync.Once

// Register 由本进程入口显式调用；promhttp 沿既有 domainhost 暴露默认 registry。
func Register() {
	registerOnce.Do(func() { current.register(prometheus.DefaultRegisterer) })
}

func (c *collectors) register(reg prometheus.Registerer) {
	reg.MustRegister(c.write, c.dispatch, c.scan, c.dueDelay, c.unapproved)
	// 先建出两条序列(值 0):计数第一次出现就是 1 时,告警的 increase 看不到这一次。
	for _, method := range []string{AdminMethodRemoveEntry, AdminMethodDeleteGeneration} {
		c.unapproved.WithLabelValues(method)
	}
	for _, op := range []string{OperationOpen, OperationSubmit, OperationFreeze, OperationRemove, OperationDelete} {
		for _, outcome := range []string{WriteOK, WriteReplay, WriteRejected, WriteError} {
			c.write.WithLabelValues(op, outcome)
		}
	}
	for _, outcome := range []string{RewardDelivered, RewardUnknown, RewardRejected, RewardInvalid, RewardBusy, RewardError, RewardAbandoned} {
		c.dispatch.WithLabelValues(outcome)
	}
	c.scan.WithLabelValues("ok")
	c.scan.WithLabelValues("error")
}

func (c *collectors) observeWrite(operation, outcome string) bool {
	switch operation {
	case OperationOpen, OperationSubmit, OperationFreeze, OperationRemove, OperationDelete:
	default:
		return false
	}
	switch outcome {
	case WriteOK, WriteReplay, WriteRejected, WriteError:
	default:
		return false
	}
	c.write.WithLabelValues(operation, outcome).Inc()
	return true
}

func ObserveWrite(operation, outcome string) bool { return current.observeWrite(operation, outcome) }

func (c *collectors) observeAdminUnapproved(method string) bool {
	switch method {
	case AdminMethodRemoveEntry, AdminMethodDeleteGeneration:
		c.unapproved.WithLabelValues(method).Inc()
		return true
	default:
		return false
	}
}

// ObserveAdminUnapproved 记一次调用方 admin 不带批准记录却被接受的删除;method 只认两个管理方法名。
func ObserveAdminUnapproved(method string) bool { return current.observeAdminUnapproved(method) }

func (c *collectors) observeDispatch(outcome string) bool {
	switch outcome {
	case RewardDelivered, RewardUnknown, RewardRejected, RewardInvalid, RewardBusy, RewardError, RewardAbandoned:
		c.dispatch.WithLabelValues(outcome).Inc()
		return true
	default:
		return false
	}
}

func ObserveDispatch(outcome string) bool { return current.observeDispatch(outcome) }

func (c *collectors) observeScan(now, oldest uint64, hasDue bool, err error) {
	if err != nil || (hasDue && oldest > now) {
		c.scan.WithLabelValues("error").Inc()
		return
	}
	c.scan.WithLabelValues("ok").Inc()
	if !hasDue {
		c.dueDelay.WithLabelValues().Set(0)
		return
	}
	// oldest 来自同一 SQL 查询且 WHERE next_attempt_ms<=now，避免无符号减法下溢。
	c.dueDelay.WithLabelValues().Set(float64(now-oldest) / 1000)
}

func ObserveScan(now, oldest uint64, hasDue bool, err error) {
	current.observeScan(now, oldest, hasDue, err)
}
