package commerce

// manual_db_test.go —— 人工处置(manual.go、manual_plan.go)的真库回归:锁序、版本条件、留痕,以及引擎接手发号。
// 门控同 tick_isolation_db_test.go(COMMERCE_TEST_MYSQL_DSN + COMMERCE_REQUIRE_MYSQL=1,或 TiDB 那一组);
// 都没设时 Skip,Skip 不代表通过。四类残余(jubaozhai-market.md §15.7.1)每类都有正常路径、重跑落空、
// 与引擎或另一个操作人并发三种情形。资产终局由夹具直接落在 outbox 上,验证的是交易 SQL 状态机,不冒充 scene 端到端。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	assetpb "proto/common/asset"
	base "proto/common/base"
	dspb "proto/data_service"
	tradepb "proto/trade"
	"shared/assetop"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func manualDeps(e *Engine) ManualDeps {
	return ManualDeps{Repo: e.Repo, Roles: e.Roles, Credits: e.Credits}
}

// setOpStatus 把一条在途的资产指令直接落成终局(夹具,同 settleLegs 的口径),并唤醒它所属的合同。
func setOpStatus(t *testing.T, e *Engine, opID uint64, status tradepb.TradeAssetOpStatus) {
	t.Helper()
	ctx := context.Background()
	result, err := e.Repo.DB.ExecContext(ctx, "UPDATE trade_asset_op SET status=?,durable=1 WHERE op_id=? AND status=1", int32(status), opID)
	require.NoError(t, err)
	n, err := result.RowsAffected()
	require.NoError(t, err)
	require.EqualValues(t, 1, n, "op_id=%d 应当还在途", opID)
	var ref uint64
	require.NoError(t, e.Repo.DB.QueryRowContext(ctx, "SELECT ref_id FROM trade_asset_op WHERE op_id=?", opID).Scan(&ref))
	require.NoError(t, e.Repo.Wake(ctx, ref, e.now()))
}

// opPayload 读一条资产指令的载荷(要发 / 要扣的资产)。
func opPayload(t *testing.T, e *Engine, opID uint64) *assetpb.AssetBundle {
	t.Helper()
	var raw []byte
	require.NoError(t, e.Repo.DB.QueryRow("SELECT payload FROM trade_asset_op WHERE op_id=?", opID).Scan(&raw))
	b := &assetpb.AssetBundle{}
	require.NoError(t, proto.Unmarshal(raw, b))
	return b
}

func injectCorrupt(t *testing.T, e *Engine, id uint64) {
	t.Helper()
	r, _ := state(t, e, id)
	_, quarantined, err := e.quarantine(context.Background(), r, errors.New("回归用例注入的坏数据"))
	require.NoError(t, err)
	require.True(t, quarantined)
}

// 上架后被隔离的寄售整单退回:计划不写库;执行后版本加一、留痕、新腿不带 op_id;同一条命令重跑不再生效;
// 引擎下一轮给退回腿发号写 outbox,到账后合同按取消结案,只退一次。
func TestRealDBManualRefundOfQuarantinedConsignment(t *testing.T) {
	e := realDBEngine(t)
	ctx := context.Background()
	resolve := func(opID uint64) {
		t.Helper()
		ok, err := assetop.ResolveManually(ctx, e.Repo.Ops, assetop.ManualResolution{
			OpID: opID, Final: assetop.StatusApplied, Operator: "ops-regression", Reason: "按 scene 流水 correlation_id 判定",
		}, nil, time.Now)
		require.NoError(t, err)
		require.True(t, ok)
	}

	offer := consignment(t, e, 61, "manual-refund-01")
	tick(t, e)
	_, w := state(t, e, offer.CommerceId)
	resolve(leg(w, "seller_debit").OpId)
	tick(t, e)
	r, w := state(t, e, offer.CommerceId)
	require.Equal(t, "open", w.Stage)

	stage, quarantined, err := e.quarantine(ctx, r, errors.New("回归用例注入的坏数据"))
	require.NoError(t, err)
	require.True(t, quarantined)
	require.Equal(t, "open", stage)
	r, w = state(t, e, offer.CommerceId)
	require.Equal(t, Manual, r.Status)
	require.Equal(t, "open", w.Quarantine.GetStage())
	require.Equal(t, manualReasonCorrupt, w.Quarantine.GetReason())

	req := ManualRequest{CommerceID: offer.CommerceId, ExpectVersion: r.Version, Action: ManualRefund, Operator: "ops", Reason: "ticket-1"}
	plan, err := ResolveManual(ctx, manualDeps(e), req, e.now(), false)
	require.NoError(t, err)
	require.Equal(t, []string{"seller_debit/refund"}, plan.NewLegs)
	unchanged, _ := state(t, e, offer.CommerceId)
	require.Equal(t, r.Version, unchanged.Version, "只算计划不写库")

	result, err := ResolveManual(ctx, manualDeps(e), req, e.now(), true)
	require.NoError(t, err)
	require.Equal(t, r.Version, result.VersionBefore)
	r2, w2 := state(t, e, offer.CommerceId)
	require.Equal(t, r.Version+1, r2.Version)
	require.Equal(t, CancelPending, r2.Status)
	require.Equal(t, "return", w2.Stage)
	refund := leg(w2, "seller_debit/refund")
	require.NotNil(t, refund)
	require.Zero(t, refund.OpId, "人工处置不发号,由引擎发")
	require.Len(t, w2.ManualActions, 1)
	require.Equal(t, "ops", w2.ManualActions[0].Operator)
	require.Equal(t, r.Version, w2.ManualActions[0].VersionBefore)

	_, err = ResolveManual(ctx, manualDeps(e), req, e.now(), true)
	require.ErrorIs(t, err, ErrManualVersionChanged, "同一条命令重跑不能再加一次腿")

	tick(t, e)
	_, w3 := state(t, e, offer.CommerceId)
	refund = leg(w3, "seller_debit/refund")
	require.NotZero(t, refund.OpId)
	require.Equal(t, 1, opCount(t, e, 61, 4), "只退一次")

	resolve(refund.OpId)
	tick(t, e)
	r4, w4 := state(t, e, offer.CommerceId)
	require.Equal(t, Cancelled, r4.Status)
	require.Equal(t, "done", w4.Stage)
	require.Equal(t, 1, opCount(t, e, 61, 4))
}

// 没转人工的合同不能处理;不存在的合同回 ErrManualNotFound。
func TestRealDBManualRefusesLiveAndMissingContracts(t *testing.T) {
	e := realDBEngine(t)
	ctx := context.Background()
	offer := consignment(t, e, 62, "manual-live-01")
	tick(t, e)
	r, _ := state(t, e, offer.CommerceId)

	_, err := ResolveManual(ctx, manualDeps(e), ManualRequest{CommerceID: offer.CommerceId, ExpectVersion: r.Version, Action: ManualResume, Operator: "ops", Reason: "t"}, e.now(), true)
	require.ErrorIs(t, err, ErrManualNotAllowed)
	after, _ := state(t, e, offer.CommerceId)
	require.Equal(t, r.Version, after.Version)

	_, err = ResolveManual(ctx, manualDeps(e), ManualRequest{CommerceID: 987654321, ExpectVersion: 1, Action: ManualResume, Operator: "ops", Reason: "t"}, e.now(), true)
	require.ErrorIs(t, err, ErrManualNotFound)
}

// ── 第 1 类:原主已换 ────────────────────────────────────────────

// 卖家角色在架期间过户:引擎当场转人工(owner_changed),不再按角色冲突每 5 分钟空转;别的动作拒绝,先改绑。
// 改绑到原账号名下的另一名角色:计划不写库、目标被冻结时拒绝(与目录并发)、执行留痕、重跑落空;
// 之后引擎按新的一方推进,撤单时托管退给目标角色,不退给已过户的原角色。
func TestRealDBOwnerChangeQuarantinesAndRedirectRebinds(t *testing.T) {
	e := realDBEngine(t)
	ctx := context.Background()
	roles := fixtureRoles{Values: map[uint64]*dspb.AccountRoleOwnership{}}
	e.Roles = roles
	offer := consignment(t, e, 131, "owner-change-01")
	tick(t, e)
	settleLegs(t, e, 2)
	tick(t, e)
	_, w := state(t, e, offer.CommerceId)
	require.Equal(t, "open", w.Stage)

	// 卖家角色过户:合同里存的原归属身份(account-131, 修订 1)永远对不上了;原账号名下另有角色 132。
	roles.Values[131] = &dspb.AccountRoleOwnership{Account: "account-new-owner", OwnerRevision: 2, Role: &base.AccountSimplePlayer{PlayerId: 131}}
	roles.Values[132] = &dspb.AccountRoleOwnership{Account: "account-131", OwnerRevision: 4, Role: &base.AccountSimplePlayer{PlayerId: 132}}
	require.NoError(t, e.Repo.Wake(ctx, offer.CommerceId, e.now()))
	tick(t, e)
	r, w := state(t, e, offer.CommerceId)
	require.Equal(t, Manual, r.Status, "换主不可逆:当场转人工")
	require.Equal(t, manualReasonOwnerChanged, w.Quarantine.GetReason())
	require.Equal(t, "open", w.Quarantine.GetStage())
	require.Contains(t, w.Quarantine.GetDetail(), "seller player=131")
	require.NotContains(t, w.Quarantine.GetDetail(), "account-new-owner", "转人工记录不写账号原文")

	deps := manualDeps(e)
	_, err := ResolveManual(ctx, deps, ManualRequest{CommerceID: offer.CommerceId, ExpectVersion: r.Version, Action: ManualRefund, Operator: "ops", Reason: "t"}, e.now(), true)
	require.ErrorIs(t, err, ErrManualNotAllowed, "一方已不归原身份时退回发不出去,先改绑")

	req := ManualRequest{CommerceID: offer.CommerceId, ExpectVersion: r.Version, Action: ManualRedirect, Party: partySeller, To: 132,
		Operator: "ops", Reason: "ticket-2: account-131 asks to move the listing to role 132"}
	plan, err := ResolveManual(ctx, deps, req, e.now(), false)
	require.NoError(t, err)
	require.Equal(t, uint64(132), plan.ToPlayer)
	unchanged, _ := state(t, e, offer.CommerceId)
	require.Equal(t, r.Version, unchanged.Version, "只算计划不写库")

	// 目标角色正被另一条挂单冻结:拒绝,不改合同。
	roles.Values[132] = &dspb.AccountRoleOwnership{Account: "account-131", OwnerRevision: 4, TradeListingId: 99, Role: &base.AccountSimplePlayer{PlayerId: 132}}
	_, err = ResolveManual(ctx, deps, req, e.now(), true)
	require.ErrorIs(t, err, ErrManualNotAllowed)
	unchanged, _ = state(t, e, offer.CommerceId)
	require.Equal(t, r.Version, unchanged.Version)
	roles.Values[132] = &dspb.AccountRoleOwnership{Account: "account-131", OwnerRevision: 4, Role: &base.AccountSimplePlayer{PlayerId: 132}}

	_, err = ResolveManual(ctx, deps, req, e.now(), true)
	require.NoError(t, err)
	r2, w2 := state(t, e, offer.CommerceId)
	require.Equal(t, uint64(132), r2.SellerPlayerId, "seller_player_id 随 Save 落库")
	require.True(t, proto.Equal(&tradepb.TradeRoleIdentity{Account: "account-131", OwnerRevision: 4}, w2.SellerIdentity))
	require.Equal(t, "open", w2.Stage)
	require.Len(t, w2.ManualActions, 1)
	audit := w2.ManualActions[0]
	require.Equal(t, partySeller, audit.Party)
	require.Equal(t, uint64(131), audit.FromPlayerId)
	require.Equal(t, uint64(132), audit.ToPlayerId)
	require.True(t, proto.Equal(&tradepb.TradeRoleIdentity{Account: "account-131", OwnerRevision: 1}, audit.IdentityBefore), "改前的原身份只在留痕里")

	_, err = ResolveManual(ctx, deps, req, e.now(), true)
	require.ErrorIs(t, err, ErrManualVersionChanged, "同一条命令重跑只生效一次")

	// 引擎接手:原归属身份核对按新的一方通过;卖家(现在是 132)撤单,托管退回 132。
	tick(t, e)
	_, err = e.Mutate(ctx, 132, offer.CommerceId, "cancel")
	require.NoError(t, err)
	tick(t, e)
	require.Equal(t, 1, opCount(t, e, 132, 4))
	require.Zero(t, opCount(t, e, 131, 4), "资产不发给角色的新主")
}

// 两个操作人拿同一个版本同时改绑:只有一个生效,另一个回版本已变,不会加两遍腿。
func TestRealDBConcurrentRedirectsApplyOnce(t *testing.T) {
	e := realDBEngine(t)
	ctx := context.Background()
	roles := fixtureRoles{Values: map[uint64]*dspb.AccountRoleOwnership{}}
	e.Roles = roles
	offer := consignment(t, e, 133, "owner-change-02")
	tick(t, e)
	settleLegs(t, e, 2)
	tick(t, e)
	roles.Values[133] = &dspb.AccountRoleOwnership{Account: "account-new-owner", OwnerRevision: 2}
	roles.Values[134] = &dspb.AccountRoleOwnership{Account: "account-133", OwnerRevision: 3}
	require.NoError(t, e.Repo.Wake(ctx, offer.CommerceId, e.now()))
	tick(t, e)
	r, _ := state(t, e, offer.CommerceId)
	require.Equal(t, Manual, r.Status)

	req := ManualRequest{CommerceID: offer.CommerceId, ExpectVersion: r.Version, Action: ManualRedirect, Party: partySeller, To: 134, Operator: "ops", Reason: "ticket-3"}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = ResolveManual(ctx, manualDeps(e), req, e.now(), true)
		}(i)
	}
	wg.Wait()
	succeeded := 0
	for _, err := range errs {
		if err == nil {
			succeeded++
			continue
		}
		require.ErrorIs(t, err, ErrManualVersionChanged)
	}
	require.Equal(t, 1, succeeded)
	after, w := state(t, e, offer.CommerceId)
	require.Equal(t, r.Version+1, after.Version)
	require.Len(t, w.ManualActions, 1)
}

// ── 第 2 类:部分发放 ────────────────────────────────────────────

// 双方交易交付时买家收货腿部分到账(物品到了、货币那条失败):按缺口补发,只补货币;重跑落空;
// 两个操作人并发只生效一次;卖家所得一直压到买家那份补齐(先买家、后卖家,delivery_order.go);
// 补发到账后才发卖家所得,它到账后合同结案,原腿与补发腿各一条。
func TestRealDBPartialCreditReissuesTheShortfall(t *testing.T) {
	e := realDBEngine(t)
	ctx := context.Background()
	offer, err := e.CreatePlayerTrade(ctx, 141, &tradepb.CreatePlayerTradeRequest{ClientRequestId: "partial-trade-01", BuyerPlayerId: 142,
		SellerAssets: &tradepb.TradeAssetSelection{Items: map[uint32]uint32{10: 2}, CurrencyType: 1, CurrencyAmount: 30},
		BuyerAssets:  &tradepb.TradeAssetSelection{CurrencyType: 1, CurrencyAmount: 70}})
	require.NoError(t, err)
	tick(t, e)
	settleLegs(t, e, 2)
	tick(t, e)
	_, err = e.Mutate(ctx, 142, offer.CommerceId, "confirm")
	require.NoError(t, err)
	tick(t, e)
	settleLegs(t, e, 2)
	tick(t, e)
	_, err = e.Mutate(ctx, 141, offer.CommerceId, "confirm")
	require.NoError(t, err)
	tick(t, e)
	_, w := state(t, e, offer.CommerceId)
	require.Equal(t, "deliver", w.Stage)
	receive := leg(w, "buyer_receive")
	require.Zero(t, leg(w, "seller_receive").OpId, "卖家所得等买家那条到账才发")
	setOpStatus(t, e, receive.OpId, tradepb.TradeAssetOpStatus_TRADE_ASSET_OP_STATUS_APPLIED_PARTIAL)
	tick(t, e)
	r, w := state(t, e, offer.CommerceId)
	require.Equal(t, Manual, r.Status)
	require.Equal(t, manualReasonAppliedPartial, w.Quarantine.GetReason())

	part, err := ParsePartialPart("buyer_receive=currency:1")
	require.NoError(t, err)
	req := ManualRequest{CommerceID: offer.CommerceId, ExpectVersion: r.Version, Action: ManualPartial, Parts: []PartialPart{part},
		Operator: "ops", Reason: "ticket-4: [AssetOp] partial failed=currency_type=1"}
	_, err = ResolveManual(ctx, manualDeps(e), ManualRequest{CommerceID: offer.CommerceId, ExpectVersion: r.Version, Action: ManualReissue, Operator: "ops", Reason: "t"}, e.now(), true)
	require.ErrorIs(t, err, ErrManualNotAllowed, "部分发放不能按全量补发")

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = ResolveManual(ctx, manualDeps(e), req, e.now(), true)
		}(i)
	}
	wg.Wait()
	succeeded := 0
	for _, err := range errs {
		if err == nil {
			succeeded++
			continue
		}
		require.ErrorIs(t, err, ErrManualVersionChanged)
	}
	require.Equal(t, 1, succeeded, "两个操作人并发只生效一次")
	_, err = ResolveManual(ctx, manualDeps(e), req, e.now(), true)
	require.ErrorIs(t, err, ErrManualVersionChanged, "重跑落空")

	_, w = state(t, e, offer.CommerceId)
	require.Equal(t, "buyer_receive#2", leg(w, "buyer_receive").SupersededBy)
	require.Len(t, w.ManualActions, 1)
	require.Len(t, w.ManualActions[0].PartialParts, 1)
	tick(t, e)
	_, w = state(t, e, offer.CommerceId)
	shortfall := leg(w, "buyer_receive#2")
	require.NotZero(t, shortfall.OpId, "引擎给缺口补发腿发号")
	sent := opPayload(t, e, shortfall.OpId)
	require.Empty(t, sent.Items, "已到账的物品不再发")
	require.True(t, proto.Equal(&assetpb.CurrencyAmount{CurrencyType: 1, Amount: 30}, sent.Currencies[0]))
	require.Zero(t, leg(w, "seller_receive").OpId, "买家那份还没补齐,卖家所得仍压着")
	setOpStatus(t, e, shortfall.OpId, tradepb.TradeAssetOpStatus_TRADE_ASSET_OP_STATUS_APPLIED)
	tick(t, e)
	r, w = state(t, e, offer.CommerceId)
	require.Equal(t, Delivering, r.Status)
	proceeds := leg(w, "seller_receive")
	require.NotZero(t, proceeds.OpId, "买家那份补齐,放行卖家所得")
	setOpStatus(t, e, proceeds.OpId, tradepb.TradeAssetOpStatus_TRADE_ASSET_OP_STATUS_APPLIED)
	tick(t, e)
	r, _ = state(t, e, offer.CommerceId)
	require.Equal(t, Settled, r.Status)
	require.Equal(t, 2, opCount(t, e, 142, 4), "原腿与缺口补发各一条")
	require.Equal(t, 1, opCount(t, e, 141, 4), "卖家所得只发一次")
}

// ── 第 3 类:竞价与拍品互相引用 ─────────────────────────────────

// openLotWithBid 建一件拍品、出一次价,推进到出价被接受(bid_held、拍品引用它)。
func openLotWithBid(t *testing.T, e *Engine, seller, bidder uint64, tag string) (uint64, uint64) {
	t.Helper()
	ctx := context.Background()
	lot, err := e.CreateLot(ctx, seller, &tradepb.CreateAuctionLotRequest{ClientRequestId: "lot-" + tag, Assets: &tradepb.TradeAssetSelection{Items: map[uint32]uint32{10: 1}},
		CurrencyType: 1, OpeningPrice: 50, MinimumIncrement: 5, DurationMs: 3_600_000})
	require.NoError(t, err)
	tick(t, e)
	settleLegs(t, e, 2)
	tick(t, e)
	bid, err := e.PlaceBid(ctx, bidder, lot.CommerceId, &tradepb.PlaceAuctionBidRequest{LotId: fmt.Sprint(lot.CommerceId), ClientRequestId: "bid-" + tag, Amount: 80})
	require.NoError(t, err)
	tick(t, e)
	settleLegs(t, e, 2)
	tick(t, e)
	tick(t, e)
	_, bw := state(t, e, bid.CommerceId)
	require.Equal(t, "bid_held", bw.Stage)
	_, lw := state(t, e, lot.CommerceId)
	require.Equal(t, bid.CommerceId, lw.WinningBidId)
	return lot.CommerceId, bid.CommerceId
}

// 拍品转人工、它引用的出价还在 bid_held:作废拍卖在同一事务里改两张合同。中间引擎推迟持有出价(Defer 不改版本)
// 不影响操作人看过的版本;重跑落空;之后引擎把拍品托管退回卖家、把冻结款退回出价人,两张合同都按取消结案。
func TestRealDBVoidAuctionRefundsLotAndBidTogether(t *testing.T) {
	e := realDBEngine(t)
	ctx := context.Background()
	lotID, bidID := openLotWithBid(t, e, 151, 152, "void-01")
	injectCorrupt(t, e, lotID)
	lr, _ := state(t, e, lotID)
	br, _ := state(t, e, bidID)

	// 与引擎并发:持有出价等拍品结算时只推迟、不改版本,操作人看过的出价版本仍然有效。
	require.NoError(t, e.settleHeldBid(ctx, br))
	after, _ := state(t, e, bidID)
	require.Equal(t, br.Version, after.Version)

	req := ManualRequest{CommerceID: lotID, ExpectVersion: lr.Version, Action: ManualVoidAuction, LinkedID: bidID, LinkedVersion: br.Version,
		Operator: "ops", Reason: "ticket-5: lot escrow unusable, refund both sides"}
	stale := req
	stale.LinkedVersion = br.Version + 1
	_, err := ResolveManual(ctx, manualDeps(e), stale, e.now(), true)
	require.ErrorIs(t, err, ErrManualVersionChanged, "出价版本对不上不改任何一张")

	result, err := ResolveManual(ctx, manualDeps(e), req, e.now(), true)
	require.NoError(t, err)
	require.Equal(t, bidID, result.LinkedID)
	lr2, lw2 := state(t, e, lotID)
	br2, bw2 := state(t, e, bidID)
	require.Equal(t, CancelPending, lr2.Status)
	require.Equal(t, "return", lw2.Stage)
	require.Equal(t, CancelPending, br2.Status)
	require.Equal(t, "bid_refund", bw2.Stage)
	require.Equal(t, bidID, lw2.ManualActions[0].LinkedCommerceId)
	require.Equal(t, lotID, bw2.ManualActions[0].LinkedCommerceId, "两张合同的留痕互相指向")

	_, err = ResolveManual(ctx, manualDeps(e), req, e.now(), true)
	require.ErrorIs(t, err, ErrManualVersionChanged)

	tick(t, e)
	settleLegs(t, e, 2)
	tick(t, e)
	tick(t, e)
	lr3, _ := state(t, e, lotID)
	br3, _ := state(t, e, bidID)
	require.Equal(t, Cancelled, lr3.Status)
	require.Equal(t, Cancelled, br3.Status)
	require.Equal(t, 1, opCount(t, e, 151, 4), "拍品托管退回卖家一次")
	require.Equal(t, 1, opCount(t, e, 152, 4), "冻结款退回出价人一次")
}

// 出价能不能单独退回只看拍品是否引用它:被引用的拒绝(冻结款归拍品结算);接受之前转人工的可以退,只退一次。
func TestRealDBBidRefundOnlyWhenTheLotDoesNotReferenceIt(t *testing.T) {
	e := realDBEngine(t)
	ctx := context.Background()
	_, heldID := openLotWithBid(t, e, 153, 154, "void-02")
	injectCorrupt(t, e, heldID)
	held, _ := state(t, e, heldID)
	_, err := ResolveManual(ctx, manualDeps(e), ManualRequest{CommerceID: heldID, ExpectVersion: held.Version, Action: ManualRefund, Operator: "ops", Reason: "t"}, e.now(), true)
	require.ErrorIs(t, err, ErrManualNotAllowed, "拍品引用这条出价")

	lot, err := e.CreateLot(ctx, 155, &tradepb.CreateAuctionLotRequest{ClientRequestId: "lot-void-03", Assets: &tradepb.TradeAssetSelection{Items: map[uint32]uint32{10: 1}},
		CurrencyType: 1, OpeningPrice: 50, MinimumIncrement: 5, DurationMs: 3_600_000})
	require.NoError(t, err)
	tick(t, e)
	settleLegs(t, e, 2)
	tick(t, e)
	bid, err := e.PlaceBid(ctx, 156, lot.CommerceId, &tradepb.PlaceAuctionBidRequest{LotId: fmt.Sprint(lot.CommerceId), ClientRequestId: "bid-void-03", Amount: 60})
	require.NoError(t, err)
	tick(t, e)
	settleLegs(t, e, 2)
	tick(t, e)
	_, bw := state(t, e, bid.CommerceId)
	require.Equal(t, "bid_ready", bw.Stage, "冻结完成、还没被拍品接受")
	injectCorrupt(t, e, bid.CommerceId)
	br, _ := state(t, e, bid.CommerceId)

	result, err := ResolveManual(ctx, manualDeps(e), ManualRequest{CommerceID: bid.CommerceId, ExpectVersion: br.Version, Action: ManualRefund, Operator: "ops", Reason: "ticket-6"}, e.now(), true)
	require.NoError(t, err)
	require.Equal(t, []string{"bid_debit/refund"}, result.NewLegs)
	tick(t, e)
	_, lw := state(t, e, lot.CommerceId)
	require.Zero(t, lw.WinningBidId, "转人工的出价不会再被拍品接受")
	settleLegs(t, e, 2)
	tick(t, e)
	br, _ = state(t, e, bid.CommerceId)
	require.Equal(t, Cancelled, br.Status)
	require.Equal(t, 1, opCount(t, e, 156, 4), "只退一次")
}

// ── 第 4 类:已部分成交的市场单 ──────────────────────────────────

// openMarketOrder 下一张材料订单并推进到托管完成、进盘口。
func openMarketOrder(t *testing.T, e *Engine, player uint64, side tradepb.MarketOrderSide, price uint64, qty uint32) uint64 {
	t.Helper()
	ctx := context.Background()
	r, err := e.PlaceMarket(ctx, player, &tradepb.PlaceMarketOrderRequest{ClientRequestId: fmt.Sprintf("manual-market-%d", player), MarketId: 1, ItemConfigId: 10, Side: side, UnitPrice: price, Quantity: qty, CurrencyType: 1})
	require.NoError(t, err)
	require.NoError(t, e.advance(ctx, r))
	settleLegs(t, e, 2)
	r, _ = state(t, e, r.CommerceId)
	require.NoError(t, e.advance(ctx, r))
	return r.CommerceId
}

func fillOf(t *testing.T, e *Engine, buy uint64) uint64 {
	t.Helper()
	var id uint64
	require.NoError(t, e.Repo.DB.QueryRow("SELECT commerce_id FROM trade_commerce WHERE parent_id=? AND kind=4 AND side=0", buy).Scan(&id))
	return id
}

// 已部分成交的卖单转人工:整单退回只退剩余 3 件,成交的 2 件归成交子单照常交付;子单推进不碰母单行,
// 操作人看过的版本仍然有效;重跑落空;子单结案时唤醒两张母单(卖单是 counterparty),卖单随之按取消结案。
func TestRealDBPartiallyFilledMarketOrderRefundsOnlyTheRemainder(t *testing.T) {
	e := realDBEngine(t)
	ctx := context.Background()
	sell := openMarketOrder(t, e, 161, 2, 10, 5)
	buy := openMarketOrder(t, e, 162, 1, 10, 2)
	require.NoError(t, e.matchMarket(ctx, buy))
	sr, _ := state(t, e, sell)
	require.EqualValues(t, 2, sr.FilledQuantity)
	child := fillOf(t, e, buy)
	injectCorrupt(t, e, sell)
	sr, _ = state(t, e, sell)

	// 与引擎并发:子单推进不碰母单行(唤醒也只动推进中的行),转人工的母单版本不变。
	cr, _ := state(t, e, child)
	require.NoError(t, e.advance(ctx, cr))
	after, _ := state(t, e, sell)
	require.Equal(t, sr.Version, after.Version)

	req := ManualRequest{CommerceID: sell, ExpectVersion: sr.Version, Action: ManualRefund, Operator: "ops", Reason: "ticket-7"}
	result, err := ResolveManual(ctx, manualDeps(e), req, e.now(), true)
	require.NoError(t, err)
	require.Equal(t, []string{"seller_debit/refund"}, result.NewLegs)
	_, sw := state(t, e, sell)
	require.True(t, proto.Equal(&assetpb.AssetBundle{Items: []*assetpb.ItemGrant{{ConfigId: 10, Count: 3}}}, leg(sw, "seller_debit/refund").Bundle), "只退剩余 3 件")
	_, err = ResolveManual(ctx, manualDeps(e), req, e.now(), true)
	require.ErrorIs(t, err, ErrManualVersionChanged)

	tick(t, e)
	settleLegs(t, e, 2)
	tick(t, e)
	// 先买家、后卖家(delivery_order.go):子单的买家那条到账之后才发卖家货款,再落一轮终局。
	settleLegs(t, e, 2)
	for i := 0; i < 3; i++ {
		tick(t, e)
	}
	cr, _ = state(t, e, child)
	require.Equal(t, Settled, cr.Status, "成交子单照常交付")
	sr, _ = state(t, e, sell)
	require.Equal(t, Cancelled, sr.Status)
	require.Equal(t, 2, opCount(t, e, 161, 4), "卖家:成交货款一条 + 剩余退回一条")
	require.Equal(t, 1, opCount(t, e, 162, 4), "买家:成交物品一条")
}

// 成交子单转人工不再连带母单(2026-11-11):母单剩余挂单量照常可撤,撤单之后停在 market_wait 等子单;
// 子单人工恢复、引擎把它推进到结案的那一步唤醒母单,母单随之按取消结案。
func TestRealDBManualFillDoesNotQuarantineTheParent(t *testing.T) {
	e := realDBEngine(t)
	ctx := context.Background()
	sell := openMarketOrder(t, e, 171, 2, 10, 5)
	buy := openMarketOrder(t, e, 172, 1, 10, 2)
	require.NoError(t, e.matchMarket(ctx, buy))
	child := fillOf(t, e, buy)
	cr, _ := state(t, e, child)
	require.NoError(t, e.advance(ctx, cr))
	injectCorrupt(t, e, child)

	sr, _ := state(t, e, sell)
	require.NoError(t, e.advance(ctx, sr))
	sr, sw := state(t, e, sell)
	require.NotEqual(t, Manual, sr.Status, "子单转人工不连带母单")
	require.Equal(t, "market_open", sw.Stage)

	_, err := e.Mutate(ctx, 171, sell, "cancel")
	require.NoError(t, err, "剩余挂单量照常可撤")
	sr, _ = state(t, e, sell)
	require.NoError(t, e.advance(ctx, sr))
	settleLegs(t, e, 2)
	sr, _ = state(t, e, sell)
	require.NoError(t, e.advance(ctx, sr))
	sr, sw = state(t, e, sell)
	require.Equal(t, "market_wait", sw.Stage, "母单自己的托管已退完,等转人工的子单")
	require.Equal(t, CancelPending, sr.Status)

	cr, _ = state(t, e, child)
	_, err = ResolveManual(ctx, manualDeps(e), ManualRequest{CommerceID: child, ExpectVersion: cr.Version, Action: ManualResume, Operator: "ops", Reason: "ticket-8"}, e.now(), true)
	require.NoError(t, err)
	tick(t, e)
	// 先买家、后卖家(delivery_order.go):买家那条在上面已落终局,恢复后这一步才发卖家货款,再落一轮终局子单才结案。
	settleLegs(t, e, 2)
	tick(t, e)
	tick(t, e)
	cr, _ = state(t, e, child)
	require.Equal(t, Settled, cr.Status)
	sr, _ = state(t, e, sell)
	require.Equal(t, Cancelled, sr.Status, "子单结案唤醒母单")
}

// 双人复核的批准号就是幂等键:同一个批准号重放回原结果、不再加腿,换一个批准号照旧按版本拒绝
// (docs/design/admin-identity-and-dual-control.md §5.6)。
func TestRealDBManualReplayOfTheSameApprovalReturnsTheRecordedResult(t *testing.T) {
	e := realDBEngine(t)
	ctx := context.Background()
	offer := consignment(t, e, 171, "manual-approval-replay-01")
	tick(t, e)
	_, w := state(t, e, offer.CommerceId)
	ok, err := assetop.ResolveManually(ctx, e.Repo.Ops, assetop.ManualResolution{
		OpID: leg(w, "seller_debit").OpId, Final: assetop.StatusApplied, Operator: "ops-regression", Reason: "按 scene 流水判定",
	}, nil, time.Now)
	require.NoError(t, err)
	require.True(t, ok)
	tick(t, e)
	r, _ := state(t, e, offer.CommerceId)
	_, quarantined, err := e.quarantine(ctx, r, errors.New("回归用例注入的坏数据"))
	require.NoError(t, err)
	require.True(t, quarantined)
	r, _ = state(t, e, offer.CommerceId)

	req := ManualRequest{CommerceID: offer.CommerceId, ExpectVersion: r.Version, Action: ManualRefund, Operator: "alice", Reason: "ticket-7",
		ApprovalID: "9007199254740993", Approver: "bob"}
	first, err := ResolveManual(ctx, manualDeps(e), req, e.now(), true)
	require.NoError(t, err)
	require.False(t, first.AlreadyExecuted)
	r2, w2 := state(t, e, offer.CommerceId)
	require.Equal(t, r.Version+1, r2.Version)
	require.Len(t, w2.ManualActions, 1)
	require.Equal(t, "alice", w2.ManualActions[0].Operator)
	require.Equal(t, "9007199254740993", w2.ManualActions[0].ApprovalId)
	require.Equal(t, "bob", w2.ManualActions[0].Approver)

	// 结果未知后的重放:同一个批准号、同一个(已过时的)版本,回当时那一条留痕,合同不动。
	again, err := ResolveManual(ctx, manualDeps(e), req, e.now(), true)
	require.NoError(t, err)
	require.True(t, again.AlreadyExecuted)
	require.True(t, proto.Equal(w2.ManualActions[0], again.Audit))
	r3, w3 := state(t, e, offer.CommerceId)
	require.Equal(t, r2.Version, r3.Version)
	require.Len(t, w3.ManualActions, 1)
	require.Len(t, w3.Legs, len(w2.Legs), "重放不能再加一次腿")

	// 只算计划也认得出:带同一个批准号的 DRY_RUN 直接报已执行。
	dry, err := ResolveManual(ctx, manualDeps(e), req, e.now(), false)
	require.NoError(t, err)
	require.True(t, dry.AlreadyExecuted)

	// 另一条后台命令(另一个批准号)拿着旧版本来,照旧按版本拒绝。
	other := req
	other.ApprovalID = "9007199254740995"
	_, err = ResolveManual(ctx, manualDeps(e), other, e.now(), true)
	require.ErrorIs(t, err, ErrManualVersionChanged)

	// 批准号与批准人只给一个是用法错误。
	half := req
	half.Approver = ""
	_, err = ResolveManual(ctx, manualDeps(e), half, e.now(), false)
	require.ErrorIs(t, err, ErrManualNotAllowed)
}

// settledConsignment 把一笔寄售从挂单走到成交结案。
func settledConsignment(t *testing.T, e *Engine, seller, buyer uint64, requestID string) *tradepb.TradeCommerceRecord {
	t.Helper()
	offer := consignment(t, e, seller, requestID)
	tick(t, e)
	settleLegs(t, e, 2)
	tick(t, e)
	_, err := e.Mutate(context.Background(), buyer, offer.CommerceId, "buy", requestID+"-buy")
	require.NoError(t, err)
	tick(t, e)
	for range 3 { // 买家扣款、买家到账、卖家到账
		settleLegs(t, e, 2)
		tick(t, e)
	}
	r, _ := state(t, e, offer.CommerceId)
	require.Equal(t, Settled, r.Status)
	return r
}

// seller-violation 不要求合同转了人工:给已结案的寄售登记违约,扣卖家的分、凭证留底,合同行一个字段都不动
// (updated_ms 是成交时刻,7 天评价窗口从它起算)。一张合同最多一条,同一个批准号重放回当初那一条。
func TestRealDBSellerViolationIsRecordedOnceAndLeavesTheContractAlone(t *testing.T) {
	e := realDBEngine(t)
	e.Credits = &SellerCreditService{Store: &SQLSellerCreditStore{Engine: e}}
	ctx := context.Background()
	r := settledConsignment(t, e, 181, 182, "seller-violation-01")
	profile := func() *SellerCreditProfile {
		t.Helper()
		p, err := e.Credits.Store.Profile(ctx, 181)
		require.NoError(t, err)
		require.NotNil(t, p)
		return p
	}
	before := profile()

	req := ManualRequest{CommerceID: r.CommerceId, ExpectVersion: r.Version, Action: ManualSellerViolation, Operator: "alice",
		Reason: "ticket-9: chargeback confirmed", ApprovalID: "9007199254740993", Approver: "bob"}
	plan, err := ResolveManual(ctx, manualDeps(e), req, e.now(), false)
	require.NoError(t, err)
	require.EqualValues(t, 181, plan.FromPlayer)
	require.Equal(t, before, profile(), "试算不扣分")

	first, err := ResolveManual(ctx, manualDeps(e), req, e.now(), true)
	require.NoError(t, err)
	require.False(t, first.AlreadyExecuted)
	require.Equal(t, before.ViolationCount+1, profile().ViolationCount)
	require.Equal(t, SellerRiskTierRestricted, profile().RiskTier)
	after, _ := state(t, e, r.CommerceId)
	require.True(t, proto.Equal(r, after), "合同行不动")

	again, err := ResolveManual(ctx, manualDeps(e), req, e.now()+1_000, true)
	require.NoError(t, err)
	require.True(t, again.AlreadyExecuted)
	require.Equal(t, first.Audit.AtMs, again.Audit.AtMs)
	require.Equal(t, "bob", again.Audit.Approver)

	other := req
	other.ApprovalID = "9007199254740995"
	_, err = ResolveManual(ctx, manualDeps(e), other, e.now(), true)
	require.ErrorIs(t, err, ErrManualNotAllowed)
	require.Equal(t, before.ViolationCount+1, profile().ViolationCount)
}

// 登记错了能撤销,误清了能补回:都从这名卖家的一张合同发起,合同行照样不动。补回要带操作人看过的清 0 次数。
func TestRealDBSellerCreditMistakesCanBeCorrected(t *testing.T) {
	e := realDBEngine(t)
	e.Credits = &SellerCreditService{Store: &SQLSellerCreditStore{Engine: e}}
	ctx := context.Background()
	r := settledConsignment(t, e, 184, 185, "seller-credit-fix-01")
	profile := func() *SellerCreditProfile {
		t.Helper()
		p, err := e.Credits.Store.Profile(ctx, 184)
		require.NoError(t, err)
		require.NotNil(t, p)
		return p
	}
	resolve := func(action ManualAction, approvalID string, linkedVersion uint64) (ManualResult, error) {
		return ResolveManual(ctx, manualDeps(e), ManualRequest{CommerceID: r.CommerceId, ExpectVersion: r.Version, Action: action, LinkedVersion: linkedVersion,
			Operator: "alice", Reason: "ticket-11", ApprovalID: approvalID, Approver: "bob"}, e.now(), true)
	}
	verdict := func(action ManualAction) ManualVerdict {
		t.Helper()
		report, err := ShowManual(ctx, manualDeps(e), r.CommerceId, e.now())
		require.NoError(t, err)
		for _, v := range report.Verdicts {
			if v.Action == action {
				return v
			}
		}
		t.Fatalf("show 没有列出 %s", action)
		return ManualVerdict{}
	}
	before := profile()

	_, err := resolve(ManualSellerViolationRevoke, "9007199254740993", 0)
	require.ErrorIs(t, err, ErrManualNotAllowed, "没登记过")
	_, err = resolve(ManualSellerViolation, "9007199254740995", 0)
	require.NoError(t, err)
	revoked, err := resolve(ManualSellerViolationRevoke, "9007199254740997", 0)
	require.NoError(t, err)
	require.Contains(t, revoked.Audit.CreditChange, "violations=1->0")
	require.Equal(t, before, profile())

	require.False(t, verdict(ManualSellerCreditRestore).Allowed, "没清过")
	for _, from := range [][2]string{{"203.0.113.9", "old-phone"}, {"198.51.100.7", "new-phone"}} {
		_, _, err = e.Credits.RecordSellerEnvironment(ctx, SellerEnvironmentEvent{SellerPlayerID: 184, OwnerAccount: "account-184", OwnerRevision: 1, IP: from[0], DeviceID: from[1], ObservedAtMs: e.now()})
		require.NoError(t, err)
	}
	require.Zero(t, profile().CompletedOrders)
	shown := verdict(ManualSellerCreditRestore)
	require.True(t, shown.Allowed)
	require.Contains(t, shown.Detail, "env_reset_count=1", "发起人照着它填清 0 次数")
	require.Zero(t, profile().CompletedOrders, "show 只试算")
	_, err = resolve(ManualSellerCreditRestore, "9007199254740999", 2)
	require.ErrorIs(t, err, ErrManualVersionChanged)
	restored, err := resolve(ManualSellerCreditRestore, "9007199254740999", 1)
	require.NoError(t, err)
	require.Contains(t, restored.Audit.CreditChange, "completed=0->1")
	require.EqualValues(t, 1, profile().CompletedOrders)
	again, err := resolve(ManualSellerCreditRestore, "9007199254740999", 1)
	require.NoError(t, err)
	require.True(t, again.AlreadyExecuted)
	require.EqualValues(t, 1, profile().CompletedOrders)

	after, _ := state(t, e, r.CommerceId)
	require.True(t, proto.Equal(r, after), "合同行不动")
}

// removedRole 把 player 当成已删的角色(副本里账号已清空)。
type removedRole struct {
	fixtureRoles
	player uint64
}

func (r removedRole) Ownership(ctx context.Context, tx *sql.Tx, player uint64) (*dspb.AccountRoleOwnership, error) {
	if player == r.player {
		return nil, roleConflict()
	}
	return r.fixtureRoles.Ownership(ctx, tx, player)
}

// 合同在操作人看过之后又变了、卖家的角色已删:不登记,也不留凭证。
func TestRealDBSellerViolationRefusals(t *testing.T) {
	e := realDBEngine(t)
	e.Credits = &SellerCreditService{Store: &SQLSellerCreditStore{Engine: e}}
	ctx := context.Background()
	r := consignment(t, e, 183, "seller-violation-02")
	req := ManualRequest{CommerceID: r.CommerceId, ExpectVersion: r.Version, Action: ManualSellerViolation, Operator: "alice", Reason: "ticket-10"}

	stale := req
	stale.ExpectVersion++
	_, err := ResolveManual(ctx, manualDeps(e), stale, e.now(), true)
	require.ErrorIs(t, err, ErrManualVersionChanged)

	e.Roles = removedRole{player: 183}
	_, err = ResolveManual(ctx, manualDeps(e), req, e.now(), true)
	require.ErrorIs(t, err, ErrManualNotAllowed)

	for _, table := range []string{"trade_seller_credit", "trade_seller_violation"} {
		var rows int
		require.NoError(t, e.Repo.DB.QueryRow("SELECT COUNT(*) FROM "+table).Scan(&rows))
		require.Zero(t, rows, table)
	}
}

// ── 官方订单:交付结局只由合同定(jubaozhai-market.md §15.7.2) ─────────────

// officialIntent 是角色 player 的一张已付款官方订单的交付意图:下单时的归属身份是 (account-<player>, 修订 1)。
func officialIntent(player uint64, orderID string) mallIntent {
	return mallIntent{OrderID: orderID, BuyerID: fmt.Sprint(player), BuyerAccount: fmt.Sprintf("account-%d", player), BuyerOwnerRevision: "1",
		SKU: 1, Quantity: 1, Config: 10, Count: 1, Amount: 101, Currency: "CNY"}
}

// 受理时买家角色已换主的官方订单当场记成 official_refund 终局(状态 Cancelled):不进到期集合、引擎不碰它、不转人工,
// 回给商城的结论是 REFUND_PENDING,现主人的角色也不被它挡住(不算挂起合同)。
// 更早以前这一行照常进 advance,原归属身份核对失败后按 owner_changed 转人工;官方合同不能改绑,它从此出不了人工,
// 商城拿到的结论变成 MANUAL、退款卡住,现主人的角色也被这张合同挡住(数据覆写审计 r2 第 5 轮)。之后一版改成状态 8 的
// 「停靠」,引擎每小时复查一次、永不结束,复查写放大随这类合同累积(jubaozhai-market.md §15.7.4)。
func TestRealDBOfficialRefundOfFormerOwnerIsTerminalAtAcceptance(t *testing.T) {
	e := realDBEngine(t)
	clock := newTestClock()
	e.Now = clock.Now
	e.Roles = fixtureRoles{Values: map[uint64]*dspb.AccountRoleOwnership{
		141: {Account: "account-new-owner", OwnerRevision: 2, Role: &base.AccountSimplePlayer{PlayerId: 141}},
	}}
	created, err := (&Mall{Engine: e}).accept(context.Background(), officialIntent(141, "00112233-4455-6677-8899-aabbccdd0141"))
	require.NoError(t, err)
	r, w := state(t, e, created.CommerceId)
	require.Equal(t, Cancelled, r.Status, "受理时就是终局")
	require.Equal(t, stageOfficialRefund, w.Stage)
	require.Nil(t, w.Quarantine, "不转人工")
	require.Equal(t, "REFUND_PENDING", officialDeliveryState(r, w))
	require.False(t, dueIDs(t, e)[created.CommerceId], "终局不在到期集合里:不推进、也不定时复查")

	tick(t, e)
	after, _ := state(t, e, created.CommerceId)
	require.Equal(t, r.Version, after.Version, "引擎不碰它")
	require.Equal(t, r.UpdatedMs, after.UpdatedMs, "也不排复查")
	require.Zero(t, opCount(t, e, 141, 4), "不向现主人发任何东西")
}

// 发放被拒的官方订单进 official_refund 终局之后,付款修订仍能把它拉回收敛阶段:修订重存这一行、立即到期。
func TestRealDBPaymentRevisionReopensOfficialRefund(t *testing.T) {
	e := realDBEngine(t)
	clock := newTestClock()
	e.Now = clock.Now
	ctx := context.Background()
	created, err := (&Mall{Engine: e}).accept(ctx, officialIntent(142, "00112233-4455-6677-8899-aabbccdd0142"))
	require.NoError(t, err)
	tick(t, e)
	_, w := state(t, e, created.CommerceId)
	credit := leg(w, officialCreditRole)
	require.NotNil(t, credit)
	setOpStatus(t, e, credit.OpId, tradepb.TradeAssetOpStatus_TRADE_ASSET_OP_STATUS_REJECTED)
	tick(t, e)
	r, w := state(t, e, created.CommerceId)
	require.Equal(t, stageOfficialRefund, w.Stage, "首次发放被拒:转退款")
	require.Equal(t, Cancelled, r.Status)
	require.False(t, dueIDs(t, e)[created.CommerceId], "终局不在到期集合里")
	consumed, total := commerceOpsConsumed(t, e, created.CommerceId)
	require.Equal(t, 1, total)
	require.Equal(t, 1, consumed, "进终局那一次把被拒的发放指令行标成业务已消费")

	tick(t, e)
	after, _ := state(t, e, created.CommerceId)
	require.Equal(t, r.Version, after.Version, "终局之后引擎不碰它")

	// 渠道撤销了这笔付款:合同回到收敛阶段。没到账过、也不该持有,直接按撤销结案,不再加腿。
	_, err = e.applyPaymentRevision(ctx, created.CommerceId, 1)
	require.NoError(t, err)
	require.True(t, dueIDs(t, e)[created.CommerceId], "付款修订让终局的合同立即到期")
	tick(t, e)
	r, w = state(t, e, created.CommerceId)
	require.Equal(t, Cancelled, r.Status)
	require.Equal(t, stageOfficialReversed, w.Stage)
	require.Equal(t, 1, opCount(t, e, 142, 4), "只有最初那条被拒的发放")
	require.Zero(t, opCount(t, e, 142, 3), "没到账过就没有可扣回的")
}

// 转人工的官方订单(买家角色已换主)由 trade 判定不交付:refund 把合同改到 official_refund 终局,不加腿、不发资产;
// 回原阶段、补发都被拒(官方合同不改绑,引擎的原归属身份核对过不去)。之后引擎不再碰它,
// 商城把交付待办交还 trade 重新回执(RETRY_DELIVERY)时拿到 REFUND_PENDING,这时才建退款待办。
func TestRealDBOfficialManualRefundForChangedBuyer(t *testing.T) {
	e := realDBEngine(t)
	ctx := context.Background()
	roles := fixtureRoles{Values: map[uint64]*dspb.AccountRoleOwnership{}}
	e.Roles = roles
	created, err := (&Mall{Engine: e}).accept(ctx, officialIntent(143, "00112233-4455-6677-8899-aabbccdd0143"))
	require.NoError(t, err)
	tick(t, e)
	_, w := state(t, e, created.CommerceId)
	credit := leg(w, officialCreditRole)
	require.NotNil(t, credit)

	// 夹具直接改归属,只为造出一张转人工的官方合同:生产上在途的发放腿会挡住过户(RolePending)。
	roles.Values[143] = &dspb.AccountRoleOwnership{Account: "account-new-owner", OwnerRevision: 2, Role: &base.AccountSimplePlayer{PlayerId: 143}}
	setOpStatus(t, e, credit.OpId, tradepb.TradeAssetOpStatus_TRADE_ASSET_OP_STATUS_REJECTED)
	tick(t, e)
	r, w := state(t, e, created.CommerceId)
	require.Equal(t, Manual, r.Status)
	require.Equal(t, manualReasonOwnerChanged, w.Quarantine.GetReason())
	require.Equal(t, "MANUAL", officialDeliveryState(r, w))

	deps := manualDeps(e)
	for _, action := range []ManualAction{ManualResume, ManualReissue} {
		_, err := ResolveManual(ctx, deps, ManualRequest{CommerceID: created.CommerceId, ExpectVersion: r.Version, Action: action, Operator: "ops", Reason: "t"}, e.now(), true)
		require.ErrorIs(t, err, ErrManualNotAllowed, "%s: 买家换主后官方合同只能 refund", action)
	}
	result, err := ResolveManual(ctx, deps, ManualRequest{CommerceID: created.CommerceId, ExpectVersion: r.Version, Action: ManualRefund,
		Operator: "ops", Reason: "ticket-3: buyer role changed owner before delivery"}, e.now(), true)
	require.NoError(t, err)
	require.Empty(t, result.NewLegs)
	r2, w2 := state(t, e, created.CommerceId)
	require.Equal(t, Cancelled, r2.Status)
	require.Equal(t, stageOfficialRefund, w2.Stage)
	require.Equal(t, outcomeRejected, leg(w2, officialCreditRole).Outcome, "腿的结局在人工处置时补记")
	require.Len(t, w2.ManualActions, 1)
	require.Equal(t, "REFUND_PENDING", officialDeliveryState(r2, w2))
	require.False(t, dueIDs(t, e)[created.CommerceId], "终局不在到期集合里")

	tick(t, e)
	r3, w3 := state(t, e, created.CommerceId)
	require.Equal(t, Cancelled, r3.Status, "引擎不再碰它,也不按换主转人工")
	require.Equal(t, stageOfficialRefund, w3.Stage)
	require.Equal(t, r2.Version, r3.Version)
	require.Equal(t, 1, opCount(t, e, 143, 4), "没有补发,也没有发给现主人")
	consumed, total := commerceOpsConsumed(t, e, created.CommerceId)
	require.Equal(t, 1, total)
	require.Equal(t, 1, consumed, "人工 refund 把合同带进终局:此后没有 advance 替它标,被拒的发放指令行要在这一次标成业务已消费")
}

// commerceOpsConsumed 数合同名下已标业务消费的资产指令行与全部行。
func commerceOpsConsumed(t *testing.T, e *Engine, commerceID uint64) (consumed, total int) {
	t.Helper()
	db := e.Repo.DB
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM trade_asset_op WHERE ref_kind=2 AND ref_id=?", commerceID).Scan(&total))
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM trade_asset_op WHERE ref_kind=2 AND ref_id=? AND business_consumed=1", commerceID).Scan(&consumed))
	return consumed, total
}

// deliveredOfficialOrder 建一张已交付结案的官方订单合同(发放腿到账),回合同号。
func deliveredOfficialOrder(t *testing.T, e *Engine, player uint64, orderID string) uint64 {
	t.Helper()
	created, err := (&Mall{Engine: e}).accept(context.Background(), officialIntent(player, orderID))
	require.NoError(t, err)
	tick(t, e)
	_, w := state(t, e, created.CommerceId)
	credit := leg(w, officialCreditRole)
	require.NotNil(t, credit)
	setOpStatus(t, e, credit.OpId, tradepb.TradeAssetOpStatus_TRADE_ASSET_OP_STATUS_APPLIED)
	tick(t, e)
	r, w := state(t, e, created.CommerceId)
	require.Equal(t, Settled, r.Status)
	require.Equal(t, "done", w.Stage)
	return created.CommerceId
}

// 付款被渠道撤销、发放已经用掉扣不回的官方订单:合同转人工之后用 close-as-is 就地结案。发放还在、付款已撤销,对不上,
// 结成核销终局 —— 不再发腿、退出人工队列与到期扫描、对商城只回 MANUAL、名下的指令行标成业务已消费。
// 核销只是这个修订号下的结论:渠道之后撤回了撤销,合同照常回到收敛阶段,发放在、付款有效,自己收敛成已交付。
func TestRealDBOfficialCloseAsIsWritesOffAReversalThatCannotBeTakenBack(t *testing.T) {
	e := realDBEngine(t)
	ctx := context.Background()
	id := deliveredOfficialOrder(t, e, 144, "00112233-4455-6677-8899-aabbccdd0144")

	_, err := e.applyPaymentRevision(ctx, id, 1)
	require.NoError(t, err)
	tick(t, e)
	_, w := state(t, e, id)
	reverse := leg(w, officialReversePrefix+"1")
	require.NotNil(t, reverse, "付款被撤销:发扣回腿")
	setOpStatus(t, e, reverse.OpId, tradepb.TradeAssetOpStatus_TRADE_ASSET_OP_STATUS_REJECTED)
	tick(t, e)
	r, w := state(t, e, id)
	require.Equal(t, Manual, r.Status, "扣不到:转人工,不透支")
	require.Equal(t, manualReasonPaymentReversal, w.Quarantine.GetReason())
	consumed, total := commerceOpsConsumed(t, e, id)
	require.Equal(t, 2, total)
	require.Equal(t, 1, consumed, "人工中的合同留着扣回指令行当证据")

	deps := manualDeps(e)
	req := ManualRequest{CommerceID: id, ExpectVersion: r.Version, Action: ManualCloseAsIs, Operator: "ops", Reason: "ticket-4: granted currency already spent"}
	plan, err := ResolveManual(ctx, deps, req, e.now(), false)
	require.NoError(t, err)
	require.Equal(t, stageOfficialWrittenOff, plan.Stage)
	unchanged, _ := state(t, e, id)
	require.Equal(t, r.Version, unchanged.Version, "只算计划不写库")

	result, err := ResolveManual(ctx, deps, req, e.now(), true)
	require.NoError(t, err)
	require.Empty(t, result.NewLegs)
	r2, w2 := state(t, e, id)
	require.Equal(t, Cancelled, r2.Status)
	require.Equal(t, stageOfficialWrittenOff, w2.Stage)
	require.Len(t, w2.ManualActions, 1)
	require.Equal(t, string(ManualCloseAsIs), w2.ManualActions[0].Action)
	require.Equal(t, "MANUAL", officialDeliveryState(r2, w2), "核销终局不给结论")
	require.Equal(t, "MANUAL", officialReversalState(r2, w2), "发放还在,不能报 REVERSED")
	consumed, total = commerceOpsConsumed(t, e, id)
	require.Equal(t, 2, total, "就地结案不发新腿")
	require.Equal(t, 2, consumed, "结案之后指令行可以进清理")
	require.False(t, dueIDs(t, e)[id], "核销之后引擎不再推进它")

	_, err = ResolveManual(ctx, deps, req, e.now(), true)
	require.ErrorIs(t, err, ErrManualVersionChanged, "同一条命令重跑不再生效")

	_, err = e.applyPaymentRevision(ctx, id, 2)
	require.NoError(t, err)
	require.True(t, dueIDs(t, e)[id], "付款再被修订:核销的合同和别的终局一样回到收敛阶段")
	tick(t, e)
	r3, w3 := state(t, e, id)
	require.Equal(t, Settled, r3.Status, "发放在、付款又有效:按已交付结案")
	require.Equal(t, "done", w3.Stage)
	require.Equal(t, "DELIVERED", officialReversalState(r3, w3))
	require.Equal(t, 1, opCount(t, e, 144, 4), "没有重复发放")
	require.Equal(t, 1, opCount(t, e, 144, 3), "没有再扣回")
}

// 已交付之后买家角色换了主,渠道才撤销付款:引擎按原归属身份核对不过转人工,不向现主人扣回。官方合同不改绑,
// 回原阶段、补发、退款都走不通,只有 close-as-is 能收口,结成核销终局。之后渠道撤回撤销,合同被重新打开、再次按换主转人工,
// 这一次发放在、付款有效,close-as-is 把它结成已交付,商城在扣回人工单上做 RETRY_REVERSAL 时拿到 DELIVERED。
func TestRealDBOfficialCloseAsIsAfterBuyerChangedOwner(t *testing.T) {
	e := realDBEngine(t)
	ctx := context.Background()
	roles := fixtureRoles{Values: map[uint64]*dspb.AccountRoleOwnership{}}
	e.Roles = roles
	id := deliveredOfficialOrder(t, e, 145, "00112233-4455-6677-8899-aabbccdd0145")

	roles.Values[145] = &dspb.AccountRoleOwnership{Account: "account-new-owner", OwnerRevision: 2, Role: &base.AccountSimplePlayer{PlayerId: 145}}
	_, err := e.applyPaymentRevision(ctx, id, 1)
	require.NoError(t, err)
	tick(t, e)
	r, w := state(t, e, id)
	require.Equal(t, Manual, r.Status)
	require.Equal(t, manualReasonOwnerChanged, w.Quarantine.GetReason())
	require.Zero(t, opCount(t, e, 145, 3), "不向现主人扣回")

	deps := manualDeps(e)
	for _, action := range []ManualAction{ManualResume, ManualReissue, ManualRefund} {
		_, err := ResolveManual(ctx, deps, ManualRequest{CommerceID: id, ExpectVersion: r.Version, Action: action, Operator: "ops", Reason: "t"}, e.now(), true)
		require.ErrorIs(t, err, ErrManualNotAllowed, "%s: 已交付、付款被修订、买家已换主的官方合同只能就地结案", action)
	}
	_, err = ResolveManual(ctx, deps, ManualRequest{CommerceID: id, ExpectVersion: r.Version, Action: ManualCloseAsIs,
		Operator: "ops", Reason: "ticket-5: chargeback after the role was sold"}, e.now(), true)
	require.NoError(t, err)
	r2, w2 := state(t, e, id)
	require.Equal(t, Cancelled, r2.Status)
	require.Equal(t, stageOfficialWrittenOff, w2.Stage)
	require.Equal(t, "MANUAL", officialReversalState(r2, w2))
	require.Zero(t, opCount(t, e, 145, 3), "就地结案不向任何角色扣东西")
	require.False(t, dueIDs(t, e)[id])

	_, err = e.applyPaymentRevision(ctx, id, 2)
	require.NoError(t, err)
	tick(t, e)
	r3, w3 := state(t, e, id)
	require.Equal(t, Manual, r3.Status, "重新打开之后引擎仍按换主转人工")
	require.Equal(t, manualReasonOwnerChanged, w3.Quarantine.GetReason())
	require.Equal(t, stageOfficialDeliver, w3.Quarantine.GetStage())

	_, err = ResolveManual(ctx, deps, ManualRequest{CommerceID: id, ExpectVersion: r3.Version, Action: ManualCloseAsIs,
		Operator: "ops", Reason: "ticket-6: chargeback reversed, grant still held"}, e.now(), true)
	require.NoError(t, err)
	r4, w4 := state(t, e, id)
	require.Equal(t, Settled, r4.Status, "发放在、付款有效:按正常终局结案")
	require.Equal(t, "done", w4.Stage)
	require.Equal(t, "DELIVERED", officialReversalState(r4, w4))
	require.Len(t, w4.ManualActions, 2)
	require.Equal(t, 1, opCount(t, e, 145, 4), "没有重复发放,也没有发给现主人")
	require.Zero(t, opCount(t, e, 145, 3))
}
