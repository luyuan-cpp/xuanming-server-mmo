package logic

import (
	"context"
	"errors"
	"testing"
	"time"

	"match/internal/authority"
	"match/internal/metrics"

	"github.com/stretchr/testify/require"
)

// fakeCompletionPayloadPurger 记下每一页收到的保留期与翻页位置;page 给出这一页的结论。
type fakeCompletionPayloadPurger struct {
	retentions []time.Duration
	afters     []authority.CompletionPayloadCursor
	page       func(after authority.CompletionPayloadCursor) (authority.CompletionPayloadCursor, error)
	oldestMs   uint64
}

func (f *fakeCompletionPayloadPurger) ClearPublishedCompletionPayloads(_ context.Context, retention time.Duration, after authority.CompletionPayloadCursor, _ int) (authority.CompletionPayloadCursor, int64, error) {
	f.retentions = append(f.retentions, retention)
	f.afters = append(f.afters, after)
	next, err := f.page(after)
	return next, 0, err
}

func (f *fakeCompletionPayloadPurger) OldestUnclearedCompletionMs(context.Context) (uint64, error) {
	return f.oldestMs, nil
}

// 终局原件清空一轮连续清页:满页接着清,扫到末尾这一轮结束;失败的那一页不动游标、记一次失败;每页都按 30 天保留期清;
// 每轮报还没清空的最老一行。
func TestCompletionPayloadPurgeDrainsPagesAndKeepsCursorOnFailure(t *testing.T) {
	first := authority.CompletionPayloadCursor{NextRetryMs: 5, BattleID: 7}
	failing := false
	purger := &fakeCompletionPayloadPurger{oldestMs: 1_700_000_000_000, page: func(after authority.CompletionPayloadCursor) (authority.CompletionPayloadCursor, error) {
		switch {
		case after == (authority.CompletionPayloadCursor{}):
			return first, nil // 满页
		case failing:
			return after, errors.New("TiDB unavailable")
		default:
			return authority.CompletionPayloadCursor{}, nil // 不满一页:扫到末尾
		}
	}}
	p := &completionPayloadPurge{}
	p.round(context.Background(), purger)
	require.Equal(t, []authority.CompletionPayloadCursor{{}, first}, purger.afters)
	require.Equal(t, authority.CompletionPayloadCursor{}, p.after, "扫到末尾,下一轮从头")
	require.Equal(t, []time.Duration{completionPayloadRetention, completionPayloadRetention}, purger.retentions)
	require.Equal(t, float64(1_700_000_000), metrics.RetentionOldestValue(metrics.RetentionPurgeCompletionPayload))

	failures := metrics.RetentionPurgeFailureValue(metrics.RetentionPurgeCompletionPayload)
	failing = true
	p.after = first
	p.round(context.Background(), purger)
	require.Equal(t, first, p.after, "失败的那一页不动游标")
	require.Equal(t, failures+1, metrics.RetentionPurgeFailureValue(metrics.RetentionPurgeCompletionPayload))
}
