package svc

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// 同一场在 TTL 内只回源一次;过期后再回源;回源失败不缓存;不同场互不影响。
func TestSpectateRoomCacheFetchesOncePerTTLAndDoesNotCacheErrors(t *testing.T) {
	now := time.Unix(1_000, 0)
	cache := NewSpectateRoomCache(func() time.Time { return now }, SpectateRoomCacheTTL)
	fetches := map[uint64]int{}
	load := func(battleID uint64, fail bool) (any, error) {
		return cache.Load(battleID, func() (any, error) {
			fetches[battleID]++
			if fail {
				return nil, errors.New("tidb unavailable")
			}
			return battleID * 10, nil
		})
	}

	value, err := load(7, false)
	require.NoError(t, err)
	require.Equal(t, uint64(70), value)
	now = now.Add(SpectateRoomCacheTTL - time.Millisecond)
	_, _ = load(7, false)
	require.Equal(t, 1, fetches[7], "inside the TTL the second read must come from the cache")

	now = now.Add(time.Millisecond)
	_, _ = load(7, false)
	require.Equal(t, 2, fetches[7], "an expired entry is fetched again")

	_, err = load(8, true)
	require.Error(t, err)
	_, err = load(8, false)
	require.NoError(t, err)
	require.Equal(t, 2, fetches[8], "a failed fetch is not cached")

	var nilCache *SpectateRoomCache
	value, err = nilCache.Load(9, func() (any, error) { return "direct", nil })
	require.NoError(t, err)
	require.Equal(t, "direct", value)
}

// 条目多到清扫线时,写入前清掉过期的,不会只增不减。
func TestSpectateRoomCacheSweepsExpiredEntries(t *testing.T) {
	now := time.Unix(2_000, 0)
	cache := NewSpectateRoomCache(func() time.Time { return now }, SpectateRoomCacheTTL)
	for id := uint64(1); id <= spectateRoomCacheSweepAt; id++ {
		_, err := cache.Load(id, func() (any, error) { return id, nil })
		require.NoError(t, err)
	}
	now = now.Add(SpectateRoomCacheTTL)
	_, err := cache.Load(spectateRoomCacheSweepAt+1, func() (any, error) { return "new", nil })
	require.NoError(t, err)
	require.Len(t, cache.entries, 1)
}
