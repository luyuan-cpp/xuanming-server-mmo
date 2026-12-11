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

// fakeRequestReceiptPurger 记下每一页清的是哪一类、从哪翻起;page 给出这一页的结论。
type fakeRequestReceiptPurger struct {
	t      *testing.T
	kinds  []authority.RequestReceiptKind
	afters []authority.RequestReceiptCursor
	page   func(kind authority.RequestReceiptKind, after authority.RequestReceiptCursor) (authority.RequestReceiptCursor, int64, error)
}

func (f *fakeRequestReceiptPurger) PurgeExpiredRequestReceipts(_ context.Context, kind authority.RequestReceiptKind, retention time.Duration, after authority.RequestReceiptCursor, limit int) (authority.RequestReceiptCursor, int64, error) {
	require.Equal(f.t, requestReceiptRetention, retention)
	require.Equal(f.t, requestReceiptPurgeBatch, limit)
	f.kinds = append(f.kinds, kind)
	f.afters = append(f.afters, after)
	return f.page(kind, after)
}

// 一轮里逐类清:满页接着清同一类,一类扫到末尾换下一类,各类都扫过一遍这一轮结束、下一轮从第一类的开头再扫;删掉的行数按类计。
func TestRequestReceiptPurgeWalksEveryKindThenEndsTheRound(t *testing.T) {
	first := authority.RequestReceiptCursor{CreatedMs: 5, Owner: 7, High: 1, Low: 2}
	purger := &fakeRequestReceiptPurger{t: t, page: func(kind authority.RequestReceiptKind, after authority.RequestReceiptCursor) (authority.RequestReceiptCursor, int64, error) {
		if kind == authority.ReceiptTeamAction && after == (authority.RequestReceiptCursor{}) {
			return first, 3, nil // 满页
		}
		return authority.RequestReceiptCursor{}, 0, nil // 不满一页:这一类扫到末尾
	}}
	purged := metrics.RequestReceiptsPurgedValue(authority.ReceiptTeamAction.String())
	p := &requestReceiptPurge{}
	p.round(context.Background(), purger)
	require.Equal(t, append([]authority.RequestReceiptKind{authority.ReceiptTeamAction}, authority.RequestReceiptKinds...), purger.kinds)
	require.Equal(t, first, purger.afters[1], "同一类的下一页从上一页的末尾翻起")
	require.Equal(t, authority.RequestReceiptCursor{}, purger.afters[2], "换类从头翻")
	require.Equal(t, requestReceiptPurge{}, *p, "各类都扫完,下一轮从第一类的开头再扫")
	require.Equal(t, purged+3, metrics.RequestReceiptsPurgedValue(authority.ReceiptTeamAction.String()))
}

// 失败的那一页不动游标也不换类、记一次失败;下一轮从同一类同一页重试,前面清过的类不重扫。
func TestRequestReceiptPurgeRetriesTheFailedPageNextRound(t *testing.T) {
	failing := true
	purger := &fakeRequestReceiptPurger{t: t, page: func(kind authority.RequestReceiptKind, after authority.RequestReceiptCursor) (authority.RequestReceiptCursor, int64, error) {
		if failing && kind == authority.ReceiptJoinIntent {
			return after, 0, errors.New("TiDB unavailable")
		}
		return authority.RequestReceiptCursor{}, 0, nil
	}}
	failures := metrics.RetentionPurgeFailureValue(metrics.RetentionPurgeRequestReceipt)
	p := &requestReceiptPurge{}
	p.round(context.Background(), purger)
	require.Equal(t, []authority.RequestReceiptKind{authority.ReceiptTeamAction, authority.ReceiptJoinIntent}, purger.kinds)
	require.Equal(t, requestReceiptPurge{kind: 1}, *p, "停在失败的那一类")
	require.Equal(t, failures+1, metrics.RetentionPurgeFailureValue(metrics.RetentionPurgeRequestReceipt))

	failing = false
	purger.kinds = nil
	p.round(context.Background(), purger)
	require.Equal(t, authority.RequestReceiptKinds[1:], purger.kinds)
	require.Equal(t, requestReceiptPurge{}, *p)
	require.Equal(t, failures+1, metrics.RetentionPurgeFailureValue(metrics.RetentionPurgeRequestReceipt), "成功的一轮不计失败")
}
