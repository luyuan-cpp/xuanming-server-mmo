package commerce

// reference_price_test.go —— 参考价的读(SQLReferencePriceReader)与它依赖的 fill_settled_ms 列(2026-12-21)。
//
// 真库用例的跑法同 tick_isolation_db_test.go 文件头(COMMERCE_TEST_DSN + COMMERCE_REQUIRE_TIDB=1);
// 没设时 Skip —— Skip 不代表通过,验收要在 -v 里看到 PASS。

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	tradepb "proto/trade"
	"trade/internal/data"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// data.FillSettledMs 里写死的结案状态必须就是 Settled(data 包不能 import commerce,数值在那边另写了一份):
// 对不上的话结案的成交不进参考价的索引,参考价永远「样本不足」。其余状态一律不算。
func TestFillSettledMsFollowsTheSettledStatus(t *testing.T) {
	fill := &tradepb.TradeCommerceRecord{Kind: 4}
	if got := data.FillSettledMs(fill, Settled, 7); got != 7 {
		t.Fatalf("结案的撮合子单应记下结案时刻,得到 %d", got)
	}
	for _, status := range []uint32{Waiting, Escrowing, Delivering, Delivered, CancelPending, Cancelled, RefundPending, Manual} {
		if got := data.FillSettledMs(fill, status, 7); got != 0 {
			t.Fatalf("状态 %d 不是结案,得到 %d", status, got)
		}
	}
}

// 参考价只读这个物品、这个币种、窗口内结案的撮合成交。走的是 fill_settled_ms 这一列,它由 Insert / Save / SaveStatus
// 跟着 status 写:结案时进来,离开结案状态时退出去。
func TestRealDBReferencePriceReadsSettledFillsOfTheItem(t *testing.T) {
	e := realDBEngine(t)
	ctx := context.Background()
	now := e.now()
	const (
		item, otherItem         = uint32(10), uint32(11)
		currency, otherCurrency = uint32(1), uint32(2)
		hourMs                  = uint64(3_600_000)
	)
	workflow := &tradepb.TradeCommerceWorkflow{Stage: "deliver",
		SellerIdentity: &tradepb.TradeRoleIdentity{Account: "ref-seller", OwnerRevision: 1},
		BuyerIdentity:  &tradepb.TradeRoleIdentity{Account: "ref-buyer", OwnerRevision: 1}}
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(workflow)
	require.NoError(t, err)
	nextID := uint64(910000)
	insert := func(kind, side, status, itemID, currencyType uint32, unitPrice, atMs uint64) *tradepb.TradeCommerceRecord {
		t.Helper()
		nextID++
		r := &tradepb.TradeCommerceRecord{CommerceId: nextID, RequestKey: fmt.Sprintf("reference-price-%d", nextID), RequestDigest: []byte{1},
			Kind: kind, Side: side, Status: status, SellerPlayerId: 41, BuyerPlayerId: 42, ItemConfigId: itemID, CurrencyType: currencyType,
			UnitPrice: unitPrice, Quantity: 1, CreatedMs: atMs, UpdatedMs: atMs, Version: 1, WorkflowProto: raw}
		require.NoError(t, e.Repo.Tx(ctx, func(tx *sql.Tx) error { return e.Repo.Insert(ctx, tx, r) }))
		return r
	}
	reference := func() ReferencePrice {
		t.Helper()
		got, err := (&SQLReferencePriceReader{DB: e.Repo.DB, MinSamples: 1}).ReferencePrice(ctx, item, currency, now)
		require.NoError(t, err)
		return got
	}

	cheapest := insert(4, 0, Settled, item, currency, 100, now-hourMs)
	insert(4, 0, Settled, item, currency, 200, now-hourMs)
	insert(4, 0, Settled, item, currency, 300, now-hourMs)
	// 下面这些都不算数:别的物品、别的币种、还没结案、不是撮合子单(挂单本身)、窗口之外。
	insert(4, 0, Settled, otherItem, currency, 5000, now-hourMs)
	insert(4, 0, Settled, item, otherCurrency, 5000, now-hourMs)
	delivering := insert(4, 0, Delivering, item, currency, 5000, now-hourMs)
	insert(4, 1, Settled, item, currency, 5000, now-hourMs)
	insert(4, 0, Settled, item, currency, 5000, now-DefaultReferenceWindowMs-hourMs)

	got := reference()
	require.Equal(t, 3, got.SampleCount)
	require.Equal(t, uint64(200), got.MedianUnitPrice)

	// 交付中的成交这时结案:Save 写下结案时刻,它进入参考价。
	require.NoError(t, e.Repo.Tx(ctx, func(tx *sql.Tx) error {
		delivering.Status = Settled
		return e.Repo.Save(ctx, tx, delivering, workflow, now)
	}))
	got = reference()
	require.Equal(t, 4, got.SampleCount)
	require.Equal(t, uint64(250), got.MedianUnitPrice, "100、200、300、5000 的中位数")

	// 结案的成交被转人工:SaveStatus 把结案时刻清回 0,它退出参考价。
	require.NoError(t, e.Repo.Tx(ctx, func(tx *sql.Tx) error { return e.Repo.SaveStatus(ctx, tx, cheapest, Manual, now) }))
	got = reference()
	require.Equal(t, 3, got.SampleCount)
	require.Equal(t, uint64(300), got.MedianUnitPrice, "200、300、5000 的中位数")
}
