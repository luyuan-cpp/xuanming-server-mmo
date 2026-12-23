package commerce

// market_quotes.go —— 玩家看的行情读:材料盘口深度,以及它和参考价共用的进程内短缓存
// (2026-12-22,docs/design/horizontal-scale-logical-db.md §8.7「读量要有上界」)。
//
// 行情有三个特点:同一个物品所有玩家读到的都一样;热门物品的读全落在索引的同一段,也就是同一个 Region 上;
// 旧一两秒不影响任何裁决 —— 撮合只认 SQL 事务里的盘口(market.go)。所以一次读的行数封顶,结果再由每个副本各自留一小会儿:
// 库上的读量只看「副本数 × 正在被看的物品数」,和看的人数、盘口有多深都无关。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	tradepb "proto/trade"

	"github.com/zeromicro/go-zero/core/collection"
)

const (
	// marketDepthMaxOrders 是深度每一侧最多读的挂单数,从最优价起顺着盘口索引取。盘口更深时,最后读到的那一档只算到读到的为止,
	// 比它更优的各档都是准的。
	marketDepthMaxOrders = 2000
	// MarketDepthMaxLevels 是深度每一侧最多给出的价位数。
	MarketDepthMaxLevels = 50

	// 两份行情最多旧多久。
	marketDepthTTL    = 2 * time.Second
	referencePriceTTL = 10 * time.Second

	// quoteCacheMaxKeys 是一份缓存最多留多少个物品,超出淘汰最久没用的。物品号来自客户端请求,不封顶会被刷爆内存。
	quoteCacheMaxKeys = 1024
	// quoteFetchTimeout 是一次回源的期限。
	quoteFetchTimeout = 3 * time.Second
)

// quoteCache 是行情读的进程内短缓存:一个键在 ttl 之内只回源一次,同时到的请求共用同一次回源;回源失败不缓存。
// 只给「所有玩家读到的都一样、旧 ttl 不影响正确性」的读用。
type quoteCache[V any] struct{ entries *collection.Cache }

func newQuoteCache[V any](name string, ttl time.Duration) *quoteCache[V] {
	entries, err := collection.NewCache(ttl, collection.WithName(name), collection.WithLimit(quoteCacheMaxKeys))
	if err != nil { // 只有常量写错才会失败
		panic(fmt.Errorf("trade: create quote cache %s: %w", name, err))
	}
	return &quoteCache[V]{entries: entries}
}

func (c *quoteCache[V]) load(ctx context.Context, key string, fetch func(context.Context) (V, error)) (V, error) {
	value, err := c.entries.Take(key, func() (any, error) {
		// 结果要给所有等着的请求用,不跟着发起回源的那个请求一起取消;期限单独给。
		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), quoteFetchTimeout)
		defer cancel()
		return fetch(fetchCtx)
	})
	var none V
	if err != nil {
		return none, err
	}
	result, ok := value.(V)
	if !ok {
		// 回源 panic 时,等着的请求拿到的是空值,不能当成「没有行情」返回。
		return none, errors.New("market quote fetch returned no result")
	}
	return result, nil
}

// MarketDepth 是一个物品盘口两侧的价位:卖盘便宜的在前,买盘出价高的在前。多个请求共用同一份,只读。
type MarketDepth struct {
	Asks []*tradepb.MarketDepthLevel
	Bids []*tradepb.MarketDepthLevel
}

// MarketDepthReader 读材料盘口深度。
type MarketDepthReader struct {
	db        *sql.DB
	maxOrders int
	cache     *quoteCache[MarketDepth]
}

func NewMarketDepthReader(db *sql.DB) *MarketDepthReader {
	return &MarketDepthReader{db: db, maxOrders: marketDepthMaxOrders, cache: newQuoteCache[MarketDepth]("trade_market_depth", marketDepthTTL)}
}

// Depth 返回两侧最优的价位,每侧至多 MarketDepthMaxLevels 个,最多旧 marketDepthTTL。
func (r *MarketDepthReader) Depth(ctx context.Context, marketID, itemConfigID, currencyType uint32) (MarketDepth, error) {
	key := fmt.Sprintf("%d:%d:%d", marketID, itemConfigID, currencyType)
	return r.cache.load(ctx, key, func(ctx context.Context) (MarketDepth, error) {
		bids, err := r.bestLevels(ctx, tradepb.MarketOrderSide_MARKET_ORDER_SIDE_BUY, "DESC", marketID, itemConfigID, currencyType)
		if err != nil {
			return MarketDepth{}, err
		}
		asks, err := r.bestLevels(ctx, tradepb.MarketOrderSide_MARKET_ORDER_SIDE_SELL, "ASC", marketID, itemConfigID, currencyType)
		if err != nil {
			return MarketDepth{}, err
		}
		return MarketDepth{Asks: asks, Bids: bids}, nil
	})
}

// bestLevels 从最优价起读一侧至多 maxOrders 张挂单,按价位汇总剩余量。里层的条件与顺序正好落在
// (kind,market_id,item_config_id,side,status,on_book,unit_price,commerce_id) 索引上,取满就停。
// 与撮合选单是同一本盘口(on_book=1):托管还没完成的订单撮合不到,不能显示成可成交的挂单量。
func (r *MarketDepthReader) bestLevels(ctx context.Context, side tradepb.MarketOrderSide, bestFirst string, marketID, itemConfigID, currencyType uint32) ([]*tradepb.MarketDepthLevel, error) {
	rows, err := r.db.QueryContext(ctx,
		"SELECT unit_price,SUM(remaining) FROM (SELECT unit_price,quantity-filled_quantity AS remaining FROM trade_commerce "+
			"WHERE kind=4 AND side=? AND market_id=? AND item_config_id=? AND currency_type=? AND status=3 AND on_book=1 AND filled_quantity<quantity "+
			"ORDER BY unit_price "+bestFirst+" LIMIT ?) AS best GROUP BY unit_price ORDER BY unit_price "+bestFirst+" LIMIT ?",
		uint32(side), marketID, itemConfigID, currencyType, r.maxOrders, MarketDepthMaxLevels)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var levels []*tradepb.MarketDepthLevel
	for rows.Next() {
		level := &tradepb.MarketDepthLevel{}
		if err := rows.Scan(&level.UnitPrice, &level.Quantity); err != nil {
			return nil, err
		}
		levels = append(levels, level)
	}
	return levels, rows.Err()
}
