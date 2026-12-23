package commerce

// 卖家信用的真库用例,门控同 engine_tidb_test.go:COMMERCE_TEST_DSN + COMMERCE_REQUIRE_TIDB=1。

import (
	"context"
	"fmt"
	"sync"
	"testing"

	tradepb "proto/trade"

	"github.com/stretchr/testify/require"
)

func creditReview(orderID string, seller, buyer, now uint64) SellerReviewRequest {
	return SellerReviewRequest{Rating: SellerRatingPositive, Trade: CompletedTradeFact{
		OrderID: orderID, SellerPlayerID: seller, SellerAccount: fmt.Sprintf("account-%d", seller), SellerOwnerRevision: 1,
		BuyerPlayerID: buyer, BuyerAccount: fmt.Sprintf("account-%d", buyer), AmountMinor: 500, SettledAtMs: now,
	}}
}

// 同一个卖家同时来 8 条违约和 8 条评价,数目一个不少:每笔都先锁他的护栏行,再读档案、算、写整行。
// 不排队的话,后写的会拿着旧档案把先写的盖掉。
func TestTiDBSellerCreditConcurrentChangesAllCount(t *testing.T) {
	const each = 8
	e, directory := fenceEngine(t)
	directory.set(fenceOf(11, "account-11", 1, 0, 1))
	for n := uint64(0); n < each; n++ {
		directory.set(fenceOf(21+n, fmt.Sprintf("account-%d", 21+n), 1, 0, 1))
	}
	credits := &SellerCreditService{Store: &SQLSellerCreditStore{Engine: e}}
	ctx, now := context.Background(), e.now()

	errs := make([]error, 2*each)
	var wg sync.WaitGroup
	for n := uint64(0); n < each; n++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, errs[2*n] = credits.RecordViolation(ctx, 1+n, creditSeller(11), creditRuling("900", now), true)
		}()
		go func() {
			defer wg.Done()
			_, _, _, errs[2*n+1] = credits.SubmitReview(ctx, creditReview(fmt.Sprintf("order-%d", n), 11, 21+n, now), now)
		}()
	}
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}
	profile, err := credits.Store.Profile(ctx, 11)
	require.NoError(t, err)
	require.NotNil(t, profile)
	require.EqualValues(t, each, profile.ViolationCount)
	require.EqualValues(t, each, profile.PositiveReviews)

	// 同一张合同的违约、同一单评价重放:不重复扣,也不重复加。违约回的是当初登记的依据。
	replay, err := credits.RecordViolation(ctx, 1, creditSeller(11), creditRuling("900", now+1), true)
	require.NoError(t, err)
	recorded := creditRuling("900", now)
	require.Equal(t, &recorded, replay.Replayed)
	_, _, replayed, err := credits.SubmitReview(ctx, creditReview("order-0", 11, 21, now), now)
	require.NoError(t, err)
	require.True(t, replayed)
	again, err := credits.Store.Profile(ctx, 11)
	require.NoError(t, err)
	require.Equal(t, profile.ViolationCount, again.ViolationCount)
	require.Equal(t, profile.PositiveReviews, again.PositiveReviews)
}

// 合同结案的那笔事务同时给卖家加一笔成交,结案之后再推进不会重复加。
func TestTiDBSettledContractCountsForItsSeller(t *testing.T) {
	e := tiDBEngine(t)
	e.Credits = &SellerCreditService{Store: &SQLSellerCreditStore{Engine: e}}
	ctx := context.Background()
	offer, err := e.CreateConsignment(ctx, 11, &tradepb.CreateConsignmentRequest{ClientRequestId: "offer_0001", Assets: &tradepb.TradeAssetSelection{Items: map[uint32]uint32{10: 3}}, CurrencyType: 1, Price: 50, DurationMs: 60000})
	require.NoError(t, err)
	tick(t, e)
	settleLegs(t, e, 2)
	tick(t, e)
	_, err = e.Mutate(ctx, 21, offer.CommerceId, "buy", "buy-request-21")
	require.NoError(t, err)
	tick(t, e)
	for n := 0; n < 3; n++ { // 买家扣款、买家到账、卖家到账
		before, err := e.Credits.Store.Profile(ctx, 11)
		require.NoError(t, err)
		require.Nil(t, before, "没结案不算成交")
		settleLegs(t, e, 2)
		tick(t, e)
	}
	r, _ := state(t, e, offer.CommerceId)
	require.Equal(t, Settled, r.Status)
	tick(t, e)
	profile, err := e.Credits.Store.Profile(ctx, 11)
	require.NoError(t, err)
	require.NotNil(t, profile)
	require.EqualValues(t, 1, profile.CompletedOrders)
	require.Equal(t, "account-11", profile.OwnerAccount)
}

// 常用设备与常用网段存得进、读得回,顺序不变(最近用过的在最后);来源没变的登记不改档案。
func TestTiDBSellerEnvironmentRoundTrips(t *testing.T) {
	e, directory := fenceEngine(t)
	directory.set(fenceOf(11, "account-11", 1, 0, 1))
	credits := &SellerCreditService{Store: &SQLSellerCreditStore{Engine: e}}
	ctx := context.Background()
	record := func(ip, device string, at uint64) {
		t.Helper()
		_, cleared, err := credits.RecordSellerEnvironment(ctx, SellerEnvironmentEvent{SellerPlayerID: 11, OwnerAccount: "account-11", OwnerRevision: 1, IP: ip, DeviceID: device, ObservedAtMs: at})
		require.NoError(t, err)
		require.False(t, cleared)
	}
	record("203.0.113.10", "phone", 1)
	record("203.0.113.11", "laptop", 2)
	record("2408:8000:1:2::", "phone", 3)
	profile, err := credits.Store.Profile(ctx, 11)
	require.NoError(t, err)
	require.Equal(t, "2408:8000:1:2::", profile.LastIP)
	require.Equal(t, []string{"laptop", "phone"}, profile.KnownDevices)
	require.Equal(t, []string{"203.0.113.0/24", "2408:8000:1::/48"}, profile.KnownNetworks)

	record("2408:8000:1:2::", "phone", 4)
	again, err := credits.Store.Profile(ctx, 11)
	require.NoError(t, err)
	require.Equal(t, profile, again)
}

// 登记、撤销、补回都存得进、读得回:撤销只写撤销那几列,一张合同只撤销得了一次;补回之后换回旧设备不会再清一次。
func TestTiDBSellerCreditRulingsRoundTrip(t *testing.T) {
	e, directory := fenceEngine(t)
	directory.set(fenceOf(11, "account-11", 1, 0, 1))
	credits := &SellerCreditService{Store: &SQLSellerCreditStore{Engine: e}}
	ctx, seller := context.Background(), creditSeller(11)
	profile := func() SellerCreditProfile {
		t.Helper()
		p, err := credits.Store.Profile(ctx, 11)
		require.NoError(t, err)
		require.NotNil(t, p)
		return *p
	}

	_, err := credits.RecordViolation(ctx, 61, seller, creditRuling("900", 1_000), true)
	require.NoError(t, err)
	done, err := credits.RevokeViolation(ctx, 61, seller, creditRuling("901", 2_000), true)
	require.NoError(t, err)
	require.Zero(t, done.After.ViolationCount)
	require.Equal(t, done.After, profile())
	var stored *SellerViolationRecord
	require.NoError(t, credits.Store.Tx(ctx, []uint64{11}, func(credit SellerCreditTx) (err error) {
		stored, err = credit.ViolationByContract(ctx, 61)
		return err
	}))
	require.Equal(t, &SellerViolationRecord{ContractID: 61, Seller: seller, Ruling: creditRuling("900", 1_000), Revocation: creditRuling("901", 2_000)}, stored)
	for contract, why := range map[uint64]string{61: "已经撤销过", 62: "没登记过"} {
		require.Error(t, credits.Store.Tx(ctx, []uint64{11}, func(credit SellerCreditTx) error {
			return credit.SaveRevocation(ctx, contract, creditRuling("902", 3_000))
		}), why)
	}

	enter := func(ip, device string, at uint64) (cleared bool) {
		t.Helper()
		_, cleared, err := credits.RecordSellerEnvironment(ctx, SellerEnvironmentEvent{SellerPlayerID: 11, OwnerAccount: seller.Account, OwnerRevision: 1, IP: ip, DeviceID: device, ObservedAtMs: at})
		require.NoError(t, err)
		return cleared
	}
	require.False(t, enter("203.0.113.9", "old-phone", 4_000))
	earned := profile()
	earned.CompletedOrders, earned.PositiveReviews = 12, 9
	recomputeCreditMetrics(&earned)
	require.NoError(t, credits.Store.Tx(ctx, []uint64{11}, func(credit SellerCreditTx) error { return credit.SaveProfile(ctx, earned) }))
	require.True(t, enter("198.51.100.7", "new-phone", 5_000))
	require.Equal(t, ClearedSellerCredit{CompletedOrders: 12, PositiveReviews: 9, KnownDevices: []string{"old-phone"}, KnownNetworks: []string{"203.0.113.0/24"}}, profile().Cleared)
	done, err = credits.RestoreClearedCredit(ctx, seller, 1, creditRuling("903", 6_000), true)
	require.NoError(t, err)
	require.EqualValues(t, 12, done.After.CompletedOrders)
	require.Equal(t, creditRuling("903", 6_000), done.After.Cleared.LastRestore)
	require.Equal(t, done.After, profile())
	require.False(t, enter("203.0.113.9", "old-phone", 7_000))
}

// 角色删掉之后不再写进任何一行:档案里有他的账号、IP、设备,评价里有买家的账号,删角清理已经跑过,再写就又留下了。
func TestTiDBSellerCreditRejectsRemovedRoles(t *testing.T) {
	e, directory := fenceEngine(t)
	directory.set(fenceOf(11, "", 2, 0, 2)) // 墓碑
	directory.set(fenceOf(12, "account-12", 1, 0, 1))
	credits := &SellerCreditService{Store: &SQLSellerCreditStore{Engine: e}}
	ctx, now := context.Background(), e.now()

	_, err := credits.RecordViolation(ctx, 1, creditSeller(11), creditRuling("900", now), true)
	require.ErrorIs(t, err, ErrConflict)
	_, _, _, err = credits.SubmitReview(ctx, creditReview("seller-removed", 11, 12, now), now)
	require.ErrorIs(t, err, ErrConflict)
	_, _, _, err = credits.SubmitReview(ctx, creditReview("buyer-removed", 12, 11, now), now)
	require.ErrorIs(t, err, ErrConflict)
	for _, table := range []string{"trade_seller_credit", "trade_seller_review", "trade_seller_violation"} {
		var rows int
		require.NoError(t, e.Repo.DB.QueryRow("SELECT COUNT(*) FROM "+table).Scan(&rows))
		require.Zero(t, rows, table)
	}
}
