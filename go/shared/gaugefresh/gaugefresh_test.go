package gaugefresh

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// exported 从默认注册表里读一个指标在某个读数上的值(规则看到的就是这个);没有这条序列回 false。
func exported(t *testing.T, metric string, reading Reading) (float64, bool) {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	for _, family := range families {
		if family.GetName() != metric {
			continue
		}
		for _, series := range family.GetMetric() {
			if label := series.GetLabel(); len(label) == 1 && label[0].GetName() == "reading" && label[0].GetValue() == string(reading) {
				return series.GetGauge().GetValue(), true
			}
		}
	}
	return 0, false
}

// 登记之后、第一次算成功之前:期限在,时刻是 0 而且有序列 —— 从没成功过的读数要让规则看得见。
// 算成功才写时刻;再登记一次(同一进程里再起一次循环)只改期限,不把已有的时刻清掉。
func TestExpectExportsZeroUntilRefreshed(t *testing.T) {
	const reading Reading = "gaugefresh_test.backlog_rows"
	if _, ok := exported(t, "gauge_refresh_last_success_unixtime", reading); ok {
		t.Fatal("没登记的读数不该有序列,否则功能关着的进程会被判成停更")
	}

	reading.Expect(10 * time.Minute)
	if got, ok := exported(t, "gauge_refresh_last_success_unixtime", reading); !ok || got != 0 {
		t.Fatalf("登记之后应报 0,实际 %v(有序列=%t)", got, ok)
	}
	if got, _ := exported(t, "gauge_refresh_max_age_seconds", reading); got != 600 {
		t.Fatalf("期限应是 600 秒,实际 %v", got)
	}

	before := float64(time.Now().Unix())
	reading.Refreshed()
	refreshed, _ := exported(t, "gauge_refresh_last_success_unixtime", reading)
	if refreshed < before || refreshed != reading.LastSuccessUnix() {
		t.Fatalf("刷新之后应报刚才那一刻(不早于 %v),实际 %v,读回 %v", before, refreshed, reading.LastSuccessUnix())
	}

	reading.Expect(20 * time.Minute)
	if got, _ := exported(t, "gauge_refresh_last_success_unixtime", reading); got != refreshed {
		t.Fatalf("重复登记不该动已有的时刻:之前 %v,之后 %v", refreshed, got)
	}
	if got, _ := exported(t, "gauge_refresh_max_age_seconds", reading); got != 1200 {
		t.Fatalf("重复登记应改期限为 1200 秒,实际 %v", got)
	}
}
