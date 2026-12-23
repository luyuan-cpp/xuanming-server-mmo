package svc

import (
	"strconv"
	"sync"
	"time"

	"github.com/zeromicro/go-zero/core/syncx"
)

const (
	// SpectateRoomCacheTTL 是观战房间事实的缓存时长,也是它最多旧多久:对局结束后这么久之内,观战交流还可能放行一两句。
	SpectateRoomCacheTTL = 2 * time.Second
	// SpectateFeedCacheTTL 是一场的近期喝彩与近期交流的缓存时长,也是观众看到别人的话最多再晚多久。
	SpectateFeedCacheTTL = time.Second
)

// spectateRoomCacheSweepAt:条目数到这个数时,写入前顺手清掉过期的,本副本缓存的场次不会只增不减。
const spectateRoomCacheSweepAt = 4096

// SpectateRoomCache 是观战按场读数据的进程内短缓存(docs/design/localization-ui-text-system.md §8.6)。
// 每个观众每两秒左右轮询一次,逐次回源的话热门场次的读量跟着观众数涨。这里按场缓存 ttl;过期后同一场同一时刻只有一个请求回源
// (singleflight),其余等它的结果,所以每个副本每场每 ttl 最多回源一次,与观众数无关。回源失败不缓存。
// 三份实例:房间事实(参战名单、交流开关、可见性、截止时刻,开局后不变,回源 TiDB)、近期喝彩、近期交流(回源 match 私有 Redis)。
// 值的类型由调用方定,拿到的人共用同一份、只读。nil 缓存 = 不缓存(手工构造的单测 ServiceContext)。
type SpectateRoomCache struct {
	now    func() time.Time
	ttl    time.Duration
	flight syncx.SingleFlight

	mu      sync.Mutex
	entries map[uint64]spectateRoomEntry
}

type spectateRoomEntry struct {
	value     any
	fetchedAt time.Time
}

// NewSpectateRoomCache 建一份缓存。now 是时钟,单测注入假时钟。
func NewSpectateRoomCache(now func() time.Time, ttl time.Duration) *SpectateRoomCache {
	return &SpectateRoomCache{now: now, ttl: ttl, flight: syncx.NewSingleFlight(), entries: make(map[uint64]spectateRoomEntry)}
}

// Load 返回不超过 ttl 的结果,过期时用 fetch 回源。同一场的并发调用共用同一次回源。
// 回源 panic 时,等待者拿到的值是 nil 接口(调用方按「没取到」处理,不当成「没有这场」)。
func (c *SpectateRoomCache) Load(battleID uint64, fetch func() (any, error)) (any, error) {
	if c == nil {
		return fetch()
	}
	if value, ok := c.fresh(battleID); ok {
		return value, nil
	}
	return c.flight.Do(strconv.FormatUint(battleID, 10), func() (any, error) {
		// 上一次回源可能刚好在本请求查完缓存之后写好:再查一次,一个周期只回源一次。
		if value, ok := c.fresh(battleID); ok {
			return value, nil
		}
		// 时刻取在回源之前:按读开始的时刻算新旧,结果不会比 TTL 更旧。
		started := c.now()
		value, err := fetch()
		if err != nil {
			return nil, err
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if len(c.entries) >= spectateRoomCacheSweepAt {
			for id, entry := range c.entries {
				if started.Sub(entry.fetchedAt) >= c.ttl {
					delete(c.entries, id)
				}
			}
		}
		c.entries[battleID] = spectateRoomEntry{value: value, fetchedAt: started}
		return value, nil
	})
}

func (c *SpectateRoomCache) fresh(battleID uint64) (any, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[battleID]
	return entry.value, ok && c.now().Sub(entry.fetchedAt) < c.ttl
}
