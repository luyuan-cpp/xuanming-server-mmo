package commerce

// player_reads_db_test.go —— 「读量要有上界」这一批改动的真库用例
// (2026-12-22,docs/design/horizontal-scale-logical-db.md §8.7):按玩家翻历史、当天流出额、盘口深度。
//
// 跑法同 tick_isolation_db_test.go 文件头(COMMERCE_TEST_DSN + COMMERCE_REQUIRE_TIDB=1);
// 没设时 Skip —— Skip 不代表通过,验收要在 -v 里看到 PASS。

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	tradepb "proto/trade"
	"shared/currencytype"
	"trade/internal/data"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// insertContract 按给定的列直接插一张合同;补齐用例不关心的必填列。
func insertContract(t *testing.T, e *Engine, r *tradepb.TradeCommerceRecord, w *tradepb.TradeCommerceWorkflow) *tradepb.TradeCommerceRecord {
	t.Helper()
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(w)
	require.NoError(t, err)
	r.RequestKey = fmt.Sprintf("player-reads-%d", r.CommerceId)
	r.RequestDigest, r.WorkflowProto, r.Version, r.UpdatedMs = []byte{1}, raw, 1, r.CreatedMs
	ctx := context.Background()
	require.NoError(t, e.Repo.Tx(ctx, func(tx *sql.Tx) error { return e.Repo.Insert(ctx, tx, r) }))
	return r
}

// 交易历史:买卖两侧各翻各的索引再归并,跨页不重不漏,按建单时刻排;官方商城单和别人的合同不在里面。
// 买家后来才出现的合同,落库之后进入他的历史,位置仍是建单时刻。
func TestRealDBPlayerHistoryPagesBothSidesInTimeOrder(t *testing.T) {
	e := realDBEngine(t)
	ctx := context.Background()
	const me, other = uint64(11), uint64(12)
	insert := func(id uint64, kind uint32, seller, buyer, createdMs uint64) *tradepb.TradeCommerceRecord {
		t.Helper()
		return insertContract(t, e, &tradepb.TradeCommerceRecord{CommerceId: id, Kind: kind, Status: Settled, SellerPlayerId: seller, BuyerPlayerId: buyer, CreatedMs: createdMs}, &tradepb.TradeCommerceWorkflow{})
	}
	history := func(player uint64) []uint64 {
		t.Helper()
		var ids []uint64
		cursor := data.CommerceCursor{}
		for {
			page, err := e.Repo.List(ctx, player, cursor, 2)
			require.NoError(t, err)
			require.LessOrEqual(t, len(page), 2)
			if len(page) == 0 {
				return ids
			}
			for _, r := range page {
				ids = append(ids, r.CommerceId)
			}
			cursor = data.CommerceCursorOf(page[len(page)-1])
		}
	}

	// 合同号故意和建单时刻不同序:commerce_id 是打散过的。
	offer := insert(905, 3, me, 0, 100) // 寄售,还没有买家
	insert(901, 2, other, me, 200)
	insert(904, 2, me, other, 300)
	insert(902, 4, other, me, 300) // 同一毫秒按合同号排
	insert(903, 1, 0, me, 400)     // 官方商城单另有列表
	insert(906, 3, other, 0, 150)  // 别人的寄售
	require.Equal(t, []uint64{905, 901, 902, 904}, history(me))
	require.Equal(t, []uint64{906, 901, 902, 904}, history(other))

	require.NoError(t, e.Repo.Tx(ctx, func(tx *sql.Tx) error {
		offer.BuyerPlayerId = other
		return e.Repo.Save(ctx, tx, offer, &tradepb.TradeCommerceWorkflow{}, 500)
	}))
	require.Equal(t, []uint64{905, 906, 901, 902, 904}, history(other), "买下之后进入买家的历史,按建单时刻排在最前")
	require.Equal(t, []uint64{905, 901, 902, 904}, history(me))
}

// 当天流出额只加当天建的当面交易,买卖两侧都算。
func TestRealDBDailyOutflowCountsOnlyTodaysTrades(t *testing.T) {
	e := realDBEngine(t)
	const me, dayStart = uint64(11), uint64(1_000_000)
	gold := func(amount uint64) *tradepb.TradeAssetSelection {
		return &tradepb.TradeAssetSelection{CurrencyType: currencytype.Gold, CurrencyAmount: amount}
	}
	trade := func(id uint64, kind, status uint32, seller, buyer, createdMs, sold, paid uint64) {
		t.Helper()
		insertContract(t, e, &tradepb.TradeCommerceRecord{CommerceId: id, Kind: kind, Status: status, SellerPlayerId: seller, BuyerPlayerId: buyer, CreatedMs: createdMs},
			&tradepb.TradeCommerceWorkflow{SellerAssets: gold(sold), BuyerAssets: gold(paid)})
	}
	trade(911, 2, Settled, me, 12, dayStart, 300, 9000)
	trade(912, 2, Escrowing, 12, me, dayStart+1, 9000, 50)
	trade(913, 2, Settled, me, 12, dayStart-1, 70000, 0)    // 昨天的
	trade(914, 2, Cancelled, me, 12, dayStart+2, 70000, 0)  // 撤掉的
	trade(915, 3, Settled, me, 12, dayStart+2, 70000, 0)    // 寄售不占当面交易的额度
	trade(916, 2, Settled, 13, 12, dayStart+2, 70000, 7000) // 别人的

	used, err := (&SQLDailyPlayerTradeTracker{DB: e.Repo.DB}).DailyCurrencyOutflow(context.Background(), me, currencytype.Gold, dayStart)
	require.NoError(t, err)
	require.EqualValues(t, 350, used)
}

// 盘口深度:按价位汇总剩余量,卖盘低价在前、买盘高价在前;托管中、满额、别的物品的单不算。
// 挂单多于上限时只读最优的那些,读到的价位照样准。
func TestRealDBMarketDepthSumsTheBestOrdersPerPrice(t *testing.T) {
	e := realDBEngine(t)
	const item, currency = uint32(10), uint32(1)
	nextID := uint64(920)
	order := func(side, itemID uint32, unitPrice uint64, quantity, filled uint32, stage string) {
		t.Helper()
		nextID++
		insertContract(t, e, &tradepb.TradeCommerceRecord{CommerceId: nextID, Kind: 4, Status: Escrowing, SellerPlayerId: nextID, MarketId: 1, ItemConfigId: itemID,
			Side: side, UnitPrice: unitPrice, Quantity: quantity, FilledQuantity: filled, CurrencyType: currency, CreatedMs: 100}, &tradepb.TradeCommerceWorkflow{Stage: stage})
	}
	const buy, sell = uint32(tradepb.MarketOrderSide_MARKET_ORDER_SIDE_BUY), uint32(tradepb.MarketOrderSide_MARKET_ORDER_SIDE_SELL)
	order(sell, item, 60, 5, 0, "market_open")
	order(sell, item, 50, 3, 0, "market_open")
	order(sell, item, 50, 4, 1, "market_open")
	order(sell, item, 40, 9, 0, "escrow")
	order(sell, item, 45, 2, 2, "market_open")
	order(sell, item+1, 41, 9, 0, "market_open")
	order(buy, item, 20, 7, 0, "market_open")
	order(buy, item, 30, 2, 0, "market_open")

	depth := func(maxOrders int) (asks, bids [][2]uint64) {
		t.Helper()
		reader := NewMarketDepthReader(e.Repo.DB)
		reader.maxOrders = maxOrders
		got, err := reader.Depth(context.Background(), 1, item, currency)
		require.NoError(t, err)
		for _, level := range got.Asks {
			asks = append(asks, [2]uint64{level.UnitPrice, level.Quantity})
		}
		for _, level := range got.Bids {
			bids = append(bids, [2]uint64{level.UnitPrice, level.Quantity})
		}
		return asks, bids
	}
	asks, bids := depth(marketDepthMaxOrders)
	require.Equal(t, [][2]uint64{{50, 6}, {60, 5}}, asks)
	require.Equal(t, [][2]uint64{{30, 2}, {20, 7}}, bids)
	asks, bids = depth(2)
	require.Equal(t, [][2]uint64{{50, 6}}, asks, "只读最优的两张")
	require.Equal(t, [][2]uint64{{30, 2}, {20, 7}}, bids)
}
