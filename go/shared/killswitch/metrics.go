package killswitch

import (
	"errors"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/zeromicro/go-zero/core/logx"

	"shared/grpcstats"
)

var (
	// blockedTotal 统计被关停短路掉的请求数。method 用短名,低基数。
	blockedTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: "killswitch",
		Name:      "blocked_total",
		Help:      "RPCs short-circuited by a hot killswitch rule.",
	}, []string{"method"})

	// ruleCount 是当前生效的规则条数。
	// 正常应恒 0;非 0 说明有止血阀开着,别忘了关。
	ruleCount = prometheus.NewGauge(prometheus.GaugeOpts{
		Subsystem: "killswitch",
		Name:      "rules",
		Help:      "Hot killswitch rules currently in effect (should normally be 0).",
	})

	// etcdSyncFailTotal 统计与 etcd 的同步失败次数。
	// 它只是可观测信号,不影响放行判定 —— fail-open。
	etcdSyncFailTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Subsystem: "killswitch",
		Name:      "etcd_sync_fail_total",
		Help:      "Failed full syncs or watches between killswitch and etcd (requests are still let through).",
	})

	registerOnce sync.Once
)

// register 惰性注册,理由同 serverbase/metrics.go。
func register() {
	registerOnce.Do(func() {
		collectors := []prometheus.Collector{blockedTotal, ruleCount, etcdSyncFailTotal}
		for _, c := range collectors {
			if err := prometheus.Register(c); err != nil {
				var already prometheus.AlreadyRegisteredError
				if !errors.As(err, &already) {
					logx.Errorf("[killswitch] Failed to register metrics: %v", err)
				}
			}
		}
	})
}

func incBlocked(fullMethod string) {
	register()
	blockedTotal.WithLabelValues(grpcstats.ShortMethod(fullMethod)).Inc()
}

func setRuleCount(n int) {
	register()
	ruleCount.Set(float64(n))
}

func incSyncFail() {
	register()
	etcdSyncFailTotal.Inc()
}
