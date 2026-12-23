package commerce

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	tradepb "proto/trade"
)

// 信用档怎么定同时在售的上限(jubaozhai-market.md §15.14):头一次开店的不算要保守的卖家;换过主人、被清过 0 的要重新攒够成交;
// 受限的一直保守;高信誉老店多 5 个栏位。
func TestListingLimitFollowsTheCreditTier(t *testing.T) {
	plain := &Engine{}
	withCard := &Engine{AfkPassActive: func(context.Context, uint64) bool { return true }}
	for name, c := range map[string]struct {
		seller          SellerCreditProfile
		plain, withCard int
	}{
		"没有信用档案":       {plain: 10, withCard: 20},
		"头一次开店":        {seller: SellerCreditProfile{RiskTier: SellerRiskTierNewOrTransferred}, plain: 10, withCard: 20},
		"换了主人还没攒够成交":   {seller: SellerCreditProfile{RiskTier: SellerRiskTierNewOrTransferred, OwnershipChanged: true}, plain: 5, withCard: 5},
		"被清过 0 还没攒够成交": {seller: SellerCreditProfile{RiskTier: SellerRiskTierNewOrTransferred, EnvCreditCleared: true}, plain: 5, withCard: 5},
		"换了主人已经攒够成交":   {seller: SellerCreditProfile{RiskTier: SellerRiskTierStandard, OwnershipChanged: true}, plain: 10, withCard: 20},
		"正常卖家":         {seller: SellerCreditProfile{RiskTier: SellerRiskTierStandard}, plain: 10, withCard: 20},
		"高信誉老店":        {seller: SellerCreditProfile{RiskTier: SellerRiskTierTrusted}, plain: 15, withCard: 25},
		"受限":           {seller: SellerCreditProfile{RiskTier: SellerRiskTierRestricted}, plain: 5, withCard: 5},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, c.plain, plain.ListingLimit(context.Background(), c.seller))
			require.Equal(t, c.withCard, withCard.ListingLimit(context.Background(), c.seller))
		})
	}
}

// saleEntries 是卖家 11 的四个卖货入口,每次调用各建一单。
func saleEntries(ctx context.Context, s *RmbConsignments) map[string]func() error {
	var serial atomic.Uint64
	requestID := func() string { return fmt.Sprintf("listing-limit-%03d", serial.Add(1)) }
	assets := func() *tradepb.TradeAssetSelection {
		return &tradepb.TradeAssetSelection{Items: map[uint32]uint32{10: 1}}
	}
	return map[string]func() error{
		"寄售": func() error {
			_, err := s.Engine.CreateConsignment(ctx, 11, &tradepb.CreateConsignmentRequest{ClientRequestId: requestID(), Assets: assets(), CurrencyType: 1, Price: 50, DurationMs: 3_600_000})
			return err
		},
		"集市卖单": func() error {
			_, err := s.Engine.PlaceMarket(ctx, 11, &tradepb.PlaceMarketOrderRequest{ClientRequestId: requestID(), MarketId: 1, ItemConfigId: 10,
				Side: tradepb.MarketOrderSide_MARKET_ORDER_SIDE_SELL, UnitPrice: 10, Quantity: 1, CurrencyType: 1})
			return err
		},
		"拍卖": func() error {
			_, err := s.Engine.CreateLot(ctx, 11, &tradepb.CreateAuctionLotRequest{ClientRequestId: requestID(), Assets: assets(), CurrencyType: 1, OpeningPrice: 50, MinimumIncrement: 5, DurationMs: 3_600_000})
			return err
		},
		"人民币寄售": func() error {
			_, err := s.Create(ctx, "account-11", 11, 1, 1, &tradepb.CreateRmbConsignmentRequest{ClientRequestId: requestID(), Assets: assets(), PriceFen: 101, Title: "原托管"})
			return err
		},
	}
}

// withSellerCredit 给引擎接上信用,并把卖家 11 的档案写成 p(信用分与档位按数目重算)。
func withSellerCredit(t *testing.T, e *Engine, p SellerCreditProfile) {
	t.Helper()
	e.Credits = &SellerCreditService{Store: &SQLSellerCreditStore{Engine: e}}
	p.SellerPlayerID, p.OwnerAccount, p.OwnerRevision = 11, "account-11", 1
	recomputeCreditMetrics(&p)
	ctx := context.Background()
	require.NoError(t, e.Credits.Store.Tx(ctx, []uint64{11}, func(credit SellerCreditTx) error { return credit.SaveProfile(ctx, p) }))
}

// 要保守的卖家四种卖货合起来只能挂 5 单,换哪个入口都一样,轻享卡也不加;集市买单不占这 5 单。
// 有一单结了案就能再挂一单;信用恢复之后照常挂。
func TestTiDBGuardedSellerSharesFiveSalesAcrossAllEntries(t *testing.T) {
	s, _, _ := rmbRuntime(t)
	e, ctx := s.Engine, context.Background()
	e.AfkPassActive = func(context.Context, uint64) bool { return true }
	withSellerCredit(t, e, SellerCreditProfile{ViolationCount: 1})
	entries := saleEntries(ctx, s)

	for name, sell := range entries {
		require.NoError(t, sell(), name)
	}
	require.NoError(t, entries["寄售"]())
	for name, sell := range entries {
		require.ErrorIs(t, sell(), ErrOrderLimit, name)
	}
	_, err := e.PlaceMarket(ctx, 11, &tradepb.PlaceMarketOrderRequest{ClientRequestId: "listing-limit-buy", MarketId: 1, ItemConfigId: 10,
		Side: tradepb.MarketOrderSide_MARKET_ORDER_SIDE_BUY, UnitPrice: 10, Quantity: 1, CurrencyType: 1})
	require.NoError(t, err, "买单不算卖货")

	_, err = e.Repo.DB.Exec("UPDATE trade_commerce SET status=? WHERE seller_player_id=11 AND kind=5", Settled)
	require.NoError(t, err)
	require.NoError(t, entries["人民币寄售"](), "结了一单就空出一单")
	require.ErrorIs(t, entries["集市卖单"](), ErrOrderLimit)

	withSellerCredit(t, e, SellerCreditProfile{CompletedOrders: 5})
	for name, sell := range entries {
		require.NoError(t, sell(), name)
	}
}

// 新卖家(没有信用档案)10 个集市栏位;拍卖不占栏位;成了高信誉老店多 5 个。
func TestTiDBTrustedSellerGetsMoreMarketSlots(t *testing.T) {
	e, ctx := tiDBEngine(t), context.Background()
	e.Credits = &SellerCreditService{Store: &SQLSellerCreditStore{Engine: e}}
	entries := saleEntries(ctx, &RmbConsignments{Engine: e})
	for range BaseMarketListingLimit {
		require.NoError(t, entries["寄售"]())
	}
	require.ErrorIs(t, entries["寄售"](), ErrOrderLimit)
	require.ErrorIs(t, entries["集市卖单"](), ErrOrderLimit)
	require.NoError(t, entries["拍卖"](), "拍卖不占集市栏位")

	withSellerCredit(t, e, SellerCreditProfile{CompletedOrders: 20, PositiveReviews: 20})
	for range TrustedSellerExtraListings {
		require.NoError(t, entries["集市卖单"]())
	}
	require.ErrorIs(t, entries["寄售"](), ErrOrderLimit)
}

// 同时来 8 单也只建得成 5 单:数在售与插入都在卖家的角色锁下,后来的数得到先提交的。
func TestTiDBConcurrentListingsStopAtTheLimit(t *testing.T) {
	e, directory := fenceEngine(t)
	directory.set(fenceOf(11, "account-11", 1, 0, 1))
	withSellerCredit(t, e, SellerCreditProfile{ViolationCount: 1})
	entries := saleEntries(fenceActor(t, 11, "account-11", 1), &RmbConsignments{Engine: e})

	errs := make([]error, 8)
	var wg sync.WaitGroup
	for n := range errs {
		sell := entries["寄售"]
		if n%2 == 1 {
			sell = entries["拍卖"]
		}
		wg.Go(func() { errs[n] = sell() })
	}
	wg.Wait()
	created := 0
	for _, err := range errs {
		if err == nil {
			created++
			continue
		}
		require.True(t, errors.Is(err, ErrOrderLimit), "%v", err)
	}
	require.Equal(t, GuardedSellerListingLimit, created)
	require.Equal(t, GuardedSellerListingLimit, contractCount(t, e))
}
