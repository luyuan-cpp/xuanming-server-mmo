// Package gaugefresh 让「后台循环定期算出来的 gauge」停更时有人知道。
//
// # 为什么需要它
//
// 有些告警直接读一个 gauge:待办积压了多少行、最老一笔等了多久。这个数由后台循环每隔一阵查一次库写出来,常常只有当选的
// 那个副本在写。循环停了、没有副本当选、或每次查库都失败时,gauge 停在旧值上(进程刚起来时是 0),读它的告警从此不响,
// 看上去一切正常。
//
// 本包给每个这样的读数记两个数:最近一次刷新成功的时刻、多久没刷新就算读不到。一条通用规则 GaugeReadingStale
// (deploy/k8s/go-background-alerts.yaml)拿两者比,接进来的读数都由它看着,不用各写一条。
//
// # 用法
//
//	const owedRowsReading gaugefresh.Reading = "guild.trial_owed_rows"
//
//	owedRowsReading.Expect(10 * time.Minute) // 起循环时:每个可能写它的副本都登记,没当选的也登记
//	owedRowsReading.Refreshed()              // 每次算成功、gauge 写好之后;算失败、没当选的那一轮不调用
//
// 功能关着、不会起这个循环的进程不要登记,否则告警一直响。
//
// # 口径
//
//   - 进程起来时报 0,不报当前时刻:报当前时刻的话,每次发版、重启都把计时清零,一天才算一次的读数永远报不出来。
//     起来之后第一次算出来之前的那段时间,由规则的 for(15 分钟)盖住:隔得更久才算一次的循环,起来时要先算一次
//     (资产日对账就是这样),或者限制间隔的上限,否则每次发版都误报。
//   - 规则取同一命名空间里各副本的最大值:有一个副本算得出来就是新鲜的,没当选的副本一直报 0 不影响。
//     所以它看不出是哪个副本的循环停了,那是 shared/looplive 的事。
//   - 卸任、停机都不清零:换主那一会儿按上一任最后一次刷新算,没人接手它自己会变老。
//
// 两种 gauge 用不着它:值本身就是时刻的(「现存最老一行的时刻」),规则用 time() 去减,停更之后它自己变老;
// 抓取时现算的(连接数、队列长度),进程在它就是新的。
//
// 设计:docs/design/alert-reading-freshness.md。
package gaugefresh

import (
	"errors"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/zeromicro/go-zero/core/logx"
)

var (
	lastSuccessUnixtime = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "gauge_refresh_last_success_unixtime",
		Help: "Unix time at which this replica last recomputed the named reading successfully, 0 if it has not done so since it started " +
			"(a replica that is not the leader stays at 0; aggregate with max).",
	}, []string{"reading"})
	maxAgeSeconds = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "gauge_refresh_max_age_seconds",
		Help: "How long the named reading may go without a successful recomputation on any replica before the alerts reading it are considered blind.",
	}, []string{"reading"})

	registerOnce sync.Once
)

// register 在第一次用到时才注册(理由同 shared/safego):本包被多个服务引用,包初始化时注册撞了名会让进程起不来。
func register() {
	registerOnce.Do(func() {
		for _, c := range []prometheus.Collector{lastSuccessUnixtime, maxAgeSeconds} {
			if err := prometheus.Register(c); err != nil {
				var already prometheus.AlreadyRegisteredError
				if !errors.As(err, &already) {
					logx.Errorf("[gaugefresh] Failed to register metrics: %v", err)
				}
			}
		}
	})
}

// Reading 是一个读数的名字,写成「服务名.读数名」。它会变成 Prometheus label,只取代码里写死的常量。
type Reading string

// Expect 登记这个读数最多允许多久不刷新。已经刷新过的时刻不动,重复登记只改期限。
func (r Reading) Expect(maxAge time.Duration) {
	register()
	maxAgeSeconds.WithLabelValues(string(r)).Set(maxAge.Seconds())
	lastSuccessUnixtime.WithLabelValues(string(r)) // 序列先建出来:没有序列的话,从没刷新成功过的读数规则看不见
}

// Refreshed 记下「刚刚算成功了一次」。
func (r Reading) Refreshed() {
	register()
	lastSuccessUnixtime.WithLabelValues(string(r)).Set(float64(time.Now().Unix()))
}

// LastSuccessUnix 读回本进程记的时刻,没成功过是 0。给调用方的单测核接线用。
func (r Reading) LastSuccessUnix() float64 {
	var out dto.Metric
	if err := lastSuccessUnixtime.WithLabelValues(string(r)).Write(&out); err != nil {
		return 0
	}
	return out.GetGauge().GetValue()
}
