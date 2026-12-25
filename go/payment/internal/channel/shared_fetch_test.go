package channel

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// 换令牌很慢时,每个请求只等到自己的期限;那一次换新不跟着发起者取消,换到的令牌后面的请求直接用。
func TestAccessTokenCacheWaitersKeepTheirOwnDeadline(t *testing.T) {
	var calls atomic.Int32
	release := make(chan struct{})
	tokens := accessTokenCache{now: func() time.Time { return testNow }, source: func(ctx context.Context) (string, time.Time, error) {
		calls.Add(1)
		select {
		case <-release:
			return "tok-1", testNow.Add(time.Hour), nil
		case <-ctx.Done():
			return "", time.Time{}, ctx.Err()
		}
	}}
	for _, who := range []string{"发起者", "跟着等的人"} {
		short, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		started := time.Now()
		_, err := tokens.get(short)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("%s: err = %v,应按自己的期限放弃", who, err)
		}
		if waited := time.Since(started); waited > sharedFetchTimeout/2 {
			t.Fatalf("%s等了 %v:被抓取的时限拖住了", who, waited)
		}
	}
	close(release)
	for range 2 {
		if token, err := tokens.get(context.Background()); err != nil || token != "tok-1" {
			t.Fatalf("get = %q, %v", token, err)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("换了 %d 次令牌,应合并成 1 次", got)
	}
	// 渠道不认的是别的令牌时缓存不动;不认的就是它才换新
	tokens.invalidate("tok-0")
	if _, err := tokens.get(context.Background()); err != nil || calls.Load() != 1 {
		t.Fatalf("作废别的令牌不该换新: calls = %d, err = %v", calls.Load(), err)
	}
	tokens.invalidate("tok-1")
	if _, err := tokens.get(context.Background()); err != nil || calls.Load() != 2 {
		t.Fatalf("作废当前令牌之后应换新: calls = %d, err = %v", calls.Load(), err)
	}
}

// 抓取失败或 panic:等的人拿到错误,位置让出来,下一次重新抓。
func TestSharedFetchGivesWayAfterFailureAndPanic(t *testing.T) {
	var fetches sharedFetch[int]
	broken := errors.New("connection refused")
	miss := func() (int, bool) { return 0, false }
	for _, step := range []struct {
		fetch func(context.Context) (int, error)
		value int
		err   error
	}{
		{func(context.Context) (int, error) { return 0, broken }, 0, broken},
		{func(context.Context) (int, error) { panic("boom") }, 0, errSharedFetchAborted},
		{func(context.Context) (int, error) { return 7, nil }, 7, nil},
	} {
		if value, err := fetches.get(context.Background(), miss, step.fetch); value != step.value || !errors.Is(err, step.err) {
			t.Fatalf("get = %d, %v; want %d, %v", value, err, step.value, step.err)
		}
	}
}
