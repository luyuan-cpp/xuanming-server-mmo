package metrics

import "github.com/prometheus/client_golang/prometheus"

// rankedSeasonOverdue 是论剑排位赛季到期多久了还没办完,由负责的副本每轮报一次(authority.MaintainRankedSeasons),别的副本报 0。
// part 只有两个取值:open_next_season 当前赛季到期、新赛季还没开,这段时间排位关着;finish_old_season 新赛季已开、旧季的名次与荣誉还没发完。
// 换季卡在哪一步都会停在这两个数上,告警在 deploy/k8s/match-alerts.yaml 的 match.ranked-season 组。
var rankedSeasonOverdue = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Subsystem: subsystem, Name: "ranked_season_overdue_seconds",
	Help: "Seconds since an unfinished ranked season passed its end, by part (open_next_season: ranked play stays closed until the next season opens; " +
		"finish_old_season: standings and honors of the previous season are still being settled). 0 when nothing is overdue or another replica owns the work.",
}, []string{"part"})

// SetRankedSeasonOverdue 报两段各逾期多少毫秒,没逾期报 0。
func SetRankedSeasonOverdue(openNextMs, finishOldMs uint64) {
	rankedSeasonOverdue.WithLabelValues("open_next_season").Set(float64(openNextMs) / 1000)
	rankedSeasonOverdue.WithLabelValues("finish_old_season").Set(float64(finishOldMs) / 1000)
}
