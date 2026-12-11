package kafkautil

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	kafkago "github.com/segmentio/kafka-go"
	"github.com/zeromicro/go-zero/core/logx/logtest"
)

// 入组连续失败的日志分级（docs/design/kafka-bound-consumer-group.md §16.8）：连续前 boundJoinFailuresLoggedAsInfo 次记 info，
// 之后每次记 error 并写明还没入组；入组成功一次就从头数。退避照旧每次都有，不随日志级别变。
// 文案整句钉住：冒烟门禁的 go-kafka-group-not-joined 按 error 档那句判红（tools/scripts/lib/smoke_gate.ps1），改文案要两边一起改。
func TestBoundConsumerGroupJoinFailureLogsErrorOnlyWhenItPersists(t *testing.T) {
	logs := logtest.NewCollector(t)
	h := newBoundHarness(t, func(context.Context, kafkago.Message) error { return nil })
	reader := h.addReader()
	h.start()
	for range boundJoinFailuresLoggedAsInfo + 1 {
		h.deliverErr(errors.New("EOF"))
	}
	h.deliver(1, kafkago.FirstOffset)
	reader.push(0, "a")
	waitUntil(t, "入组后提交到 offset 1", func() bool { return h.committedNext(1) == 1 })
	h.deliverErr(errors.New("[27] Rebalance In Progress"))
	waitUntil(t, "入组成功之后的那次失败也退避了", func() bool { return len(h.recordedSleeps()) == boundJoinFailuresLoggedAsInfo+2 })
	if _, err := h.stop(); err != nil {
		t.Fatalf("入组失败之后排空收据不成立: %v", err)
	}

	// owner 已退出：这时读日志缓冲不再和它的 goroutine 并发。
	var got []string
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		var entry struct {
			Content string `json:"content"`
			Level   string `json:"level"`
		}
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("日志行不是 JSON: %q: %v", line, err)
		}
		if strings.Contains(entry.Content, "waiting for the next generation failed") {
			got = append(got, entry.Level+" "+entry.Content)
		}
	}
	var want []string
	var delay time.Duration
	for failure := 1; failure <= boundJoinFailuresLoggedAsInfo+1; failure++ {
		delay = nextBoundRetryDelay(delay)
		if failure <= boundJoinFailuresLoggedAsInfo {
			want = append(want, fmt.Sprintf("info [kafka-bound] group=results-group: waiting for the next generation failed (%d in a row); consumer keeps running, retry in about %v: EOF", failure, delay))
			continue
		}
		want = append(want, fmt.Sprintf("error [kafka-bound] group=results-group: waiting for the next generation failed (%d in a row); STILL NOT IN THE GROUP, nothing is consumed until it joins; retry in about %v: EOF", failure, delay))
	}
	want = append(want, "info [kafka-bound] group=results-group: waiting for the next generation failed (1 in a row); consumer keeps running, retry in about 1s: [27] Rebalance In Progress")
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("入组失败的日志不对\n got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
