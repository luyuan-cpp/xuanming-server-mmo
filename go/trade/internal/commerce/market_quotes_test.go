package commerce

// market_quotes_test.go —— 行情读的进程内短缓存,不连库。盘口深度的语句见 player_reads_db_test.go(真库)。

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// 同一个键同时来的请求只回源一次;发起回源的那个请求中途断开,不连累等着的请求。
func TestQuoteCacheSharesOneFetchAndOutlivesItsLeader(t *testing.T) {
	cache := newQuoteCache[int]("test_shared", time.Minute)
	var fetches atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	fetch := func(ctx context.Context) (int, error) {
		if fetches.Add(1) == 1 {
			close(started)
		}
		<-release
		return 42, ctx.Err()
	}
	type result struct {
		value int
		err   error
	}
	results := make(chan result, 2)
	request := func(ctx context.Context) {
		value, err := cache.load(ctx, "item", fetch)
		results <- result{value, err}
	}

	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	go request(leaderCtx)
	<-started
	cancelLeader()
	go request(context.Background())
	close(release)
	for range 2 {
		require.Equal(t, result{value: 42}, <-results)
	}
	require.EqualValues(t, 1, fetches.Load())
}

// 回源失败不缓存:下一个请求接着重试,不会把一次故障留成一段时间的「没有行情」。
func TestQuoteCacheDoesNotKeepFailures(t *testing.T) {
	cache := newQuoteCache[int]("test_failure", time.Minute)
	storeDown := errors.New("store is down")
	_, err := cache.load(context.Background(), "item", func(context.Context) (int, error) { return 0, storeDown })
	require.ErrorIs(t, err, storeDown)
	value, err := cache.load(context.Background(), "item", func(context.Context) (int, error) { return 7, nil })
	require.NoError(t, err)
	require.Equal(t, 7, value)
}

type countingReferencePrices struct{ reads int }

func (r *countingReferencePrices) ReferencePrice(_ context.Context, itemConfigID, currencyType uint32, _ uint64) (ReferencePrice, error) {
	r.reads++
	return ReferencePrice{ItemConfigID: itemConfigID, CurrencyType: currencyType, MedianUnitPrice: uint64(itemConfigID)}, nil
}

// 参考价按「物品 + 币种」缓存:同一个物品只读一次库,别的物品、别的币种各读各的。
func TestCachedReferencePricesReadEachItemOnce(t *testing.T) {
	source := &countingReferencePrices{}
	prices := NewCachedReferencePrices(source)
	read := func(item, currency uint32) ReferencePrice {
		t.Helper()
		got, err := prices.ReferencePrice(context.Background(), item, currency, 1)
		require.NoError(t, err)
		return got
	}
	require.EqualValues(t, 10, read(10, 1).MedianUnitPrice)
	require.EqualValues(t, 10, read(10, 1).MedianUnitPrice)
	require.Equal(t, 1, source.reads)
	require.EqualValues(t, 11, read(11, 1).MedianUnitPrice)
	require.EqualValues(t, 2, read(10, 2).CurrencyType)
	require.Equal(t, 3, source.reads)
}
