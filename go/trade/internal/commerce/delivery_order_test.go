package commerce

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	assetpb "proto/common/asset"
	rollbackpb "proto/common/rollback"
	tradepb "proto/trade"
	"trade/internal/data"
)

// 成交交付「先买家、后卖家」与买家那条被拒时整单退回(delivery_order.go,数据覆写审计 r2-trade#1)。纯函数用例,不读库。

func itemBundle(config uint32, count uint32) *assetpb.AssetBundle {
	return &assetpb.AssetBundle{Items: []*assetpb.ItemGrant{{ConfigId: config, Count: count}}}
}

// deliveringTrade 是一份刚进交付阶段的双方交易:两边都扣到了,两条交付腿都建好、还没发(建腿顺序与 plan 相同,卖家所得在前)。
func deliveringTrade() (*tradepb.TradeCommerceRecord, *tradepb.TradeCommerceWorkflow) {
	r := &tradepb.TradeCommerceRecord{CommerceId: 21, Kind: 2, Status: Delivering, SellerPlayerId: 1, BuyerPlayerId: 2, Version: 4}
	w := &tradepb.TradeCommerceWorkflow{Stage: "deliver", SellerIdentity: identity("a1", 1), BuyerIdentity: identity("a2", 1), Legs: []*tradepb.TradeCommerceLeg{
		manualLeg("seller_debit", 1, 3, 101, outcomeApplied, itemBundle(10, 3)),
		manualLeg("buyer_debit", 2, 3, 102, outcomeApplied, currencyBundle(30)),
		manualLeg("seller_receive", 1, 4, 0, 0, currencyBundle(30)),
		manualLeg("buyer_receive", 2, 4, 0, 0, itemBundle(10, 3)),
	}}
	// 两条交付腿付出的是对方托管的资产,与 plan 用 transferLeg 建腿时一样:货出自卖家(1),钱出自买家(2)。
	leg(w, "seller_receive").EscrowOwnerId = 2
	leg(w, "buyer_receive").EscrowOwnerId = 1
	return r, w
}

// 卖家所得压到买家那条到账之后才发;买家那条照常先发。两条都到账后按成交结案。
func TestBuyerFirstHoldsSellerProceedsUntilBuyerApplied(t *testing.T) {
	r, w := deliveringTrade()
	require.True(t, legReadyToSend(w, leg(w, "buyer_receive")), "买家所得先发")
	require.False(t, legReadyToSend(w, leg(w, "seller_receive")), "买家那条还没到账,卖家所得压着")

	buyer := leg(w, "buyer_receive")
	buyer.OpId = 104
	require.False(t, legReadyToSend(w, leg(w, "seller_receive")), "买家那条在途,仍压着")
	require.NoError(t, (&Engine{}).plan(r, w, 1000))
	require.Equal(t, "deliver", w.Stage, "买家那条在途,合同等着")

	buyer.Outcome = outcomeApplied
	require.True(t, legReadyToSend(w, leg(w, "seller_receive")), "买家那条到账,放行卖家所得")
	require.NoError(t, (&Engine{}).plan(r, w, 2000))
	require.Equal(t, "deliver", w.Stage, "卖家所得还没发,不能结案")
	require.Equal(t, Delivering, r.Status)

	seller := leg(w, "seller_receive")
	seller.OpId, seller.Outcome = 105, outcomeApplied
	require.NoError(t, (&Engine{}).plan(r, w, 3000))
	require.Equal(t, "done", w.Stage)
	require.Equal(t, Settled, r.Status)
}

// 买家那条被拒(例如被 GM 封禁获取这件物品):卖家所得还没发,整单退回,货回卖家、钱回买家,两条都是退回腿;
// 被取代的交付腿不再发出;两条退回到账后按撤单结案,不转人工。
func TestBuyerRejectedUnwindsTheWholeDeal(t *testing.T) {
	r, w := deliveringTrade()
	buyer := leg(w, "buyer_receive")
	buyer.OpId, buyer.Outcome = 104, outcomeRejected
	require.NoError(t, (&Engine{}).plan(r, w, 1000))

	require.Equal(t, "return", w.Stage)
	require.Equal(t, CancelPending, r.Status)
	require.Equal(t, unwoundBy, leg(w, "buyer_receive").SupersededBy)
	require.Equal(t, unwoundBy, leg(w, "seller_receive").SupersededBy)
	require.False(t, legReadyToSend(w, leg(w, "seller_receive")), "被取代的卖家所得永远不发")

	goodsBack := leg(w, "seller_return")
	require.NotNil(t, goodsBack)
	require.Equal(t, uint64(1), goodsBack.PlayerId)
	require.Equal(t, uint32(4), goodsBack.Stream)
	require.True(t, proto.Equal(itemBundle(10, 3), goodsBack.Bundle), "货原样退给卖家")
	moneyBack := leg(w, "buyer_return")
	require.NotNil(t, moneyBack)
	require.Equal(t, uint64(2), moneyBack.PlayerId)
	require.True(t, proto.Equal(currencyBundle(30), moneyBack.Bundle), "钱原样退给买家")
	for _, l := range []*tradepb.TradeCommerceLeg{goodsBack, moneyBack} {
		require.True(t, legReadyToSend(w, l))
		require.Equal(t, uint32(rollbackpb.TransactionType_TX_AUCTION_RETURN), legTxType(l), "退回不受获取封禁约束")
	}

	goodsBack.OpId, goodsBack.Outcome = 106, outcomeApplied
	moneyBack.OpId, moneyBack.Outcome = 107, outcomeApplied
	require.NoError(t, (&Engine{}).plan(r, w, 2000))
	require.Equal(t, "done", w.Stage)
	require.Equal(t, Cancelled, r.Status)
}

// 买家那条部分到账:一部分货已经交出,不能整单退回,转人工;卖家所得继续压着。
// 人工补齐买家那份(补发腿)到账之后,闸沿补发找到最新一条,放行卖家所得。
func TestBuyerPartialGoesManualAndKeepsSellerHeld(t *testing.T) {
	r, w := deliveringTrade()
	buyer := leg(w, "buyer_receive")
	buyer.OpId, buyer.Outcome = 104, partialOutcome
	require.NoError(t, (&Engine{}).plan(r, w, 1000))

	require.Equal(t, Manual, r.Status)
	require.Equal(t, "deliver", w.Quarantine.GetStage())
	require.Equal(t, manualReasonFinalCredit, w.Quarantine.GetReason())
	require.Empty(t, leg(w, "seller_receive").SupersededBy)
	require.Zero(t, leg(w, "seller_receive").OpId)
	require.False(t, legReadyToSend(w, leg(w, "seller_receive")))
	require.Nil(t, leg(w, "seller_return"), "部分到账不整单退回")

	buyer.SupersededBy = "buyer_receive#2"
	w.Legs = append(w.Legs, manualLeg("buyer_receive#2", 2, 4, 108, outcomeApplied, itemBundle(10, 1)))
	require.True(t, legReadyToSend(w, leg(w, "seller_receive")), "补齐之后放行卖家所得")
}

// 撮合子单的差价腿是退给买家自己的钱:不压,照常发;买家那条被拒时它也不被取代,买家照样拿回。
func TestBuyerSurplusIsNeverHeldAndSurvivesTheUnwind(t *testing.T) {
	r := &tradepb.TradeCommerceRecord{CommerceId: 31, Kind: 4, Status: Delivering, Version: 1}
	w := &tradepb.TradeCommerceWorkflow{Stage: "deliver", Legs: []*tradepb.TradeCommerceLeg{
		manualLeg("buyer_receive", 2, 4, 0, 0, itemBundle(10, 5)),
		manualLeg("seller_receive", 1, 4, 0, 0, currencyBundle(50)),
		manualLeg("buyer_surplus", 2, 4, 0, 0, currencyBundle(5)),
	}}
	require.True(t, legReadyToSend(w, leg(w, "buyer_surplus")))
	require.False(t, legReadyToSend(w, leg(w, "seller_receive")))

	leg(w, "buyer_receive").OpId, leg(w, "buyer_receive").Outcome = 201, outcomeRejected
	leg(w, "buyer_surplus").OpId, leg(w, "buyer_surplus").Outcome = 202, outcomeApplied
	require.NoError(t, (&Engine{}).plan(r, w, 1000))
	require.Equal(t, "return", w.Stage)
	require.Empty(t, leg(w, "buyer_surplus").SupersededBy, "差价腿已经退回,不动")
	require.True(t, proto.Equal(itemBundle(10, 5), leg(w, "seller_return").Bundle))
	require.Equal(t, uint64(1), leg(w, "seller_return").PlayerId)
	require.True(t, proto.Equal(currencyBundle(50), leg(w, "buyer_return").Bundle))
	require.Equal(t, uint64(2), leg(w, "buyer_return").PlayerId)
}

// 撮合成交子单的托管者按两张母单各自的扣出腿记:卖单改绑过时下单人已是新角色(11),扣出腿上才是当初托管的那个(1)。
// 买家那条被拒整单退回时,货退给卖单现在的下单人,但不是他托管的,按成交所得判、照常过获取封禁;钱退回买家本人(2026-11-20 独立评审)。
func TestFillLegsRecordTheEscrowOwnerFromTheParentDebits(t *testing.T) {
	buy := &tradepb.TradeCommerceRecord{CommerceId: 51, Kind: 4, Side: 1, SellerPlayerId: 2, UnitPrice: 12, CurrencyType: 1, ItemConfigId: 10}
	sell := &tradepb.TradeCommerceRecord{CommerceId: 52, Kind: 4, Side: 2, SellerPlayerId: 11}
	buyW := &tradepb.TradeCommerceWorkflow{Legs: []*tradepb.TradeCommerceLeg{manualLeg("seller_debit", 2, 3, 501, outcomeApplied, currencyBundle(60))}}
	sellW := &tradepb.TradeCommerceWorkflow{Legs: []*tradepb.TradeCommerceLeg{manualLeg("seller_debit", 1, 3, 502, outcomeApplied, itemBundle(10, 5))}}
	mw := &tradepb.TradeCommerceWorkflow{Stage: "deliver"}
	require.NoError(t, addFillLegs(mw, buy, sell, buyW, sellW, 5, 10))
	require.Equal(t, uint64(1), leg(mw, "buyer_receive").EscrowOwnerId, "货是卖单当初托管的那个角色的")
	require.Equal(t, uint64(2), leg(mw, "seller_receive").EscrowOwnerId)
	require.Equal(t, uint64(2), leg(mw, "buyer_surplus").EscrowOwnerId)
	require.True(t, proto.Equal(currencyBundle(10), leg(mw, "buyer_surplus").Bundle), "差价 5 × (12 - 10)")

	r := &tradepb.TradeCommerceRecord{CommerceId: 53, Kind: 4, Status: Delivering, SellerPlayerId: 11, BuyerPlayerId: 2}
	leg(mw, "buyer_receive").OpId, leg(mw, "buyer_receive").Outcome = 601, outcomeRejected
	require.NoError(t, (&Engine{}).plan(r, mw, 1000))
	require.Equal(t, "return", mw.Stage)
	require.Equal(t, uint64(11), leg(mw, "seller_return").PlayerId)
	require.Equal(t, uint32(rollbackpb.TransactionType_TX_AUCTION_BUY), legTxType(leg(mw, "seller_return")), "改绑后的角色拿到的不是自己托管的货")
	require.Equal(t, uint32(rollbackpb.TransactionType_TX_AUCTION_RETURN), legTxType(leg(mw, "buyer_return")), "钱退回买家本人")

	require.Error(t, addFillLegs(&tradepb.TradeCommerceWorkflow{}, buy, sell, &tradepb.TradeCommerceWorkflow{}, sellW, 5, 10), "母单缺扣出腿是坏数据")
}

// 拍卖:钱在赢家的出价合同里,拍品只退货、不建 buyer_return;退货到账后拍品按撤单结案,出价看到拍品撤了自己退款(settleHeldBid)。
func TestAuctionUnwindReturnsOnlyTheGoods(t *testing.T) {
	r := &tradepb.TradeCommerceRecord{CommerceId: 41, Kind: 5, Status: Delivering, SellerPlayerId: 1, BuyerPlayerId: 2, Version: 6}
	w := &tradepb.TradeCommerceWorkflow{Stage: "deliver", HighestBidder: 2, WinningBidId: 42, Legs: []*tradepb.TradeCommerceLeg{
		manualLeg("seller_debit", 1, 3, 101, outcomeApplied, itemBundle(10, 1)),
		manualLeg("buyer_receive", 2, 4, 104, outcomeRejected, itemBundle(10, 1)),
		manualLeg("seller_receive", 1, 4, 0, 0, currencyBundle(80)),
	}}
	before := proto.Clone(r).(*tradepb.TradeCommerceRecord)
	require.NoError(t, (&Engine{}).plan(r, w, 1000))
	require.Equal(t, "return", w.Stage)
	require.Equal(t, CancelPending, r.Status)
	require.Nil(t, leg(w, "buyer_return"), "拍品不退钱")
	require.True(t, proto.Equal(itemBundle(10, 1), leg(w, "seller_return").Bundle))
	require.Equal(t, uint64(1), leg(w, "seller_return").PlayerId)
	require.True(t, heldBidKeepsFunds(w, 42), "卖家所得没发,冻结款还在出价里")
	require.Zero(t, finishedLotBid(before, r, w), "还在退货,拍品没结案")

	leg(w, "seller_return").OpId, leg(w, "seller_return").Outcome = 105, outcomeApplied
	inReturn := proto.Clone(r).(*tradepb.TradeCommerceRecord)
	require.NoError(t, (&Engine{}).plan(r, w, 2000))
	require.Equal(t, "done", w.Stage)
	require.Equal(t, Cancelled, r.Status)
	require.Equal(t, uint64(42), finishedLotBid(inReturn, r, w), "拍品结案这一步唤醒出价")
}

// 出价的冻结款还在不在出价里,看拍品的卖家所得腿有没有发出过。
func TestHeldBidKeepsFundsUnlessTheLotSentTheProceeds(t *testing.T) {
	lot := &tradepb.TradeCommerceWorkflow{WinningBidId: 42, Legs: []*tradepb.TradeCommerceLeg{
		manualLeg("seller_receive", 1, 4, 0, 0, currencyBundle(80)),
	}}
	require.True(t, heldBidKeepsFunds(lot, 42), "卖家所得没发")
	require.True(t, heldBidKeepsFunds(lot, 43), "拍品不引用的出价,冻结款只属于出价人")
	require.True(t, heldBidKeepsFunds(&tradepb.TradeCommerceWorkflow{WinningBidId: 42}, 42), "拍品没走到交付")
	lot.Legs[0].OpId = 105
	require.False(t, heldBidKeepsFunds(lot, 42), "卖家所得发出过,不能自动退款")
	lot.Legs[0].SupersededBy = "seller_receive#2"
	lot.Legs = append(lot.Legs, manualLeg("seller_receive#2", 1, 4, 0, 0, currencyBundle(80)))
	require.False(t, heldBidKeepsFunds(lot, 42), "原腿发出过,补发还没发也不自动退款")
}

// 赢家那份货到过(在途、到账、部分到账,含补发腿)时,拍品按撤单结案是自相矛盾:冻结款再退给赢家就是货款两得,不自动退款。
// 买家那条终局没到账(被拒)、卖家所得没发,才是整单退回的正常形状(2026-11-20 独立评审补的防御)。
func TestHeldBidKeepsFundsOnlyWhenTheWinnerGotNothing(t *testing.T) {
	lotWithBuyerLeg := func(buyer *tradepb.TradeCommerceLeg) *tradepb.TradeCommerceWorkflow {
		return &tradepb.TradeCommerceWorkflow{WinningBidId: 42, Legs: []*tradepb.TradeCommerceLeg{
			buyer,
			manualLeg("seller_receive", 1, 4, 0, 0, currencyBundle(80)),
		}}
	}
	require.True(t, heldBidKeepsFunds(lotWithBuyerLeg(manualLeg("buyer_receive", 2, 4, 104, outcomeRejected, itemBundle(10, 1))), 42), "被拒、卖家所得没发:正常的整单退回")
	require.True(t, heldBidKeepsFunds(lotWithBuyerLeg(manualLeg("buyer_receive", 2, 4, 0, 0, itemBundle(10, 1))), 42), "货没发出")
	require.False(t, heldBidKeepsFunds(lotWithBuyerLeg(manualLeg("buyer_receive", 2, 4, 104, outcomeApplied, itemBundle(10, 1))), 42), "货已到账")
	require.False(t, heldBidKeepsFunds(lotWithBuyerLeg(manualLeg("buyer_receive", 2, 4, 104, partialOutcome, itemBundle(10, 1))), 42), "货部分到账")
	require.False(t, heldBidKeepsFunds(lotWithBuyerLeg(manualLeg("buyer_receive", 2, 4, 104, 0, itemBundle(10, 1))), 42), "货还在途,可能已到")

	reissued := lotWithBuyerLeg(manualLeg("buyer_receive", 2, 4, 104, outcomeRejected, itemBundle(10, 1)))
	reissued.Legs[0].SupersededBy = "buyer_receive#2"
	reissued.Legs = append(reissued.Legs, manualLeg("buyer_receive#2", 2, 4, 106, outcomeApplied, itemBundle(10, 1)))
	require.False(t, heldBidKeepsFunds(reissued, 42), "补发腿到过账也算货已交出")
	require.True(t, heldBidKeepsFunds(reissued, 43), "拍品不引用的出价,冻结款只属于出价人")
}

// 买家那份补发过(部分到账后补的缺口)、补发腿又被拒:原样退回会把已经交出的那部分再退一遍,所以不整单退回,
// 转人工;卖家所得继续压着,合同不会停在交付阶段空转。
func TestReissuedBuyerLegFailingGoesManualInsteadOfUnwinding(t *testing.T) {
	r, w := deliveringTrade()
	buyer := leg(w, "buyer_receive")
	buyer.OpId, buyer.Outcome, buyer.SupersededBy = 104, partialOutcome, "buyer_receive#2"
	w.Legs = append(w.Legs, manualLeg("buyer_receive#2", 2, 4, 108, outcomeRejected, itemBundle(10, 1)))
	require.False(t, unwindable(w))
	require.NoError(t, (&Engine{}).plan(r, w, 1000))

	require.Equal(t, Manual, r.Status)
	require.Equal(t, manualReasonFinalCredit, w.Quarantine.GetReason())
	require.Equal(t, "deliver", w.Quarantine.GetStage())
	require.Nil(t, leg(w, "seller_return"))
	require.Nil(t, leg(w, "buyer_return"))
	require.False(t, legReadyToSend(w, leg(w, "seller_receive")), "卖家所得继续压着")
}

// 改绑把还没发出的卖家所得原地改给新角色(不算补发):买家那条被拒时照常整单退回,货退给改绑后的角色。
// 那名角色拿到的不是自己托管的货,按成交所得判、照常过获取封禁;钱付回买家本人,仍是退回(2026-11-20 独立评审)。
func TestRetargetedSellerProceedsStillUnwind(t *testing.T) {
	r, w := deliveringTrade()
	leg(w, "seller_receive").PlayerId = 11
	r.SellerPlayerId = 11
	buyer := leg(w, "buyer_receive")
	buyer.OpId, buyer.Outcome = 104, outcomeRejected
	require.True(t, unwindable(w))
	require.NoError(t, (&Engine{}).plan(r, w, 1000))
	require.Equal(t, "return", w.Stage)
	goodsBack := leg(w, "seller_return")
	require.Equal(t, uint64(11), goodsBack.PlayerId)
	require.Equal(t, uint64(1), goodsBack.EscrowOwnerId, "托管者仍是原卖家")
	require.Equal(t, uint32(rollbackpb.TransactionType_TX_AUCTION_BUY), legTxType(goodsBack), "改绑后的角色拿到的不是自己托管的货")
	require.Equal(t, uint32(rollbackpb.TransactionType_TX_AUCTION_RETURN), legTxType(leg(w, "buyer_return")), "钱付回买家本人")
}

// 闸上线之前两条已经一起发出的存量合同:买家那条被拒、卖家那条已到账,不能退回,照旧转人工(与 TestPlanFinalCreditFailureRecordsQuarantine 同口径)。
func TestLegacyContractWithBothLegsSentStillGoesManual(t *testing.T) {
	r, w := deliveredTrade()
	require.NoError(t, (&Engine{}).plan(r, w, 1000))
	require.Equal(t, Manual, r.Status)
	require.Nil(t, leg(w, "seller_return"))
	require.Nil(t, leg(w, "buyer_return"))
}

// ── 闸压着卖家所得时的人工处置(2026-11-20 独立评审修正)─────────────────

// 交付阶段转人工时卖家所得还压着、没发出:人工补记结局放过它,别的腿照常补记。寄售、拍品的 buyer_receive 排在它前面,
// 刚在同一个循环里补记成到账也一样放过。原先它被当成「还没发出」拒绝,这种合同一个人工动作都做不了。
func TestManualSettlingPassesOverHeldSellerProceeds(t *testing.T) {
	readApplied := func(context.Context, *tradepb.TradeCommerceLeg) (data.LegOutcome, error) {
		return data.LegOutcome{Status: tradepb.TradeAssetOpStatus_TRADE_ASSET_OP_STATUS_APPLIED}, nil
	}
	w := &tradepb.TradeCommerceWorkflow{Stage: "manual", Legs: []*tradepb.TradeCommerceLeg{
		manualLeg("seller_debit", 1, 3, 101, outcomeApplied, itemBundle(10, 1)),
		manualLeg("buyer_receive", 2, 4, 104, 0, itemBundle(10, 1)),
		manualLeg("seller_receive", 1, 4, 0, 0, currencyBundle(30)),
	}}
	require.NoError(t, settleLegOutcomes(context.Background(), w, readApplied, legSettling{}))
	require.Equal(t, outcomeApplied, leg(w, "buyer_receive").Outcome, "买家那条照常补记")
	require.Zero(t, leg(w, "seller_receive").OpId)
	require.Zero(t, leg(w, "seller_receive").Outcome, "卖家所得没发出,没有结局可记")
}

// 卖家所得压着时整单退回:它和没到账的买家那条一起标被退回取代、永远不发,两条退回到账后按撤单结案。
// 原先它没被标,finalCredits 一直等它,合同停在 return 每轮空转。
func TestManualRefundSupersedesHeldSellerProceeds(t *testing.T) {
	r, w := deliveringTrade()
	buyer := leg(w, "buyer_receive")
	buyer.OpId, buyer.Outcome = 104, outcomeRejected
	markManual(r, w, manualReasonCorrupt, "坏数据", 1)

	result, err := planAction(r, w, ManualRefund)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"buyer_receive", "seller_receive"}, result.SupersededLegs)
	require.ElementsMatch(t, []string{"seller_debit/refund", "buyer_debit/refund"}, result.NewLegs)
	require.Equal(t, string(ManualRefund), leg(w, "seller_receive").SupersededBy)
	require.False(t, legReadyToSend(w, leg(w, "seller_receive")), "钱退回买家,卖家所得永远不发")

	for i, role := range []string{"seller_debit/refund", "buyer_debit/refund"} {
		l := leg(w, role)
		l.OpId, l.Outcome = uint64(300+i), outcomeApplied
	}
	require.NoError(t, (&Engine{}).plan(r, w, 2000))
	require.Equal(t, "done", w.Stage)
	require.Equal(t, Cancelled, r.Status)
}

// 买家那份部分到账、缺口补发又被拒(卖家所得还压着、没到账):整单退回会把已经交出的那部分再退一遍,拒绝且不改合同;
// 缺口用 reissue 再补,补发到账之后闸放行卖家所得。
func TestManualRefundRefusedAfterPartialDelivery(t *testing.T) {
	r, w := deliveringTrade()
	buyer := leg(w, "buyer_receive")
	buyer.OpId, buyer.Outcome, buyer.SupersededBy = 104, partialOutcome, "buyer_receive#2"
	w.Legs = append(w.Legs, manualLeg("buyer_receive#2", 2, 4, 108, outcomeRejected, itemBundle(10, 1)))
	require.NoError(t, (&Engine{}).plan(r, w, 1000))
	require.Equal(t, Manual, r.Status)

	before := proto.Clone(w)
	_, err := planAction(r, w, ManualRefund)
	requireNotAllowed(t, err)
	require.True(t, proto.Equal(before, w), "拒绝时不改合同")

	result, err := planAction(r, w, ManualReissue)
	require.NoError(t, err)
	require.Equal(t, []string{"buyer_receive#3"}, result.NewLegs)
	require.Equal(t, "deliver", w.Stage)
	require.False(t, legReadyToSend(w, leg(w, "seller_receive")), "补发还没到账,卖家所得仍压着")
	third := leg(w, "buyer_receive#3")
	third.OpId, third.Outcome = 109, outcomeApplied
	require.True(t, legReadyToSend(w, leg(w, "seller_receive")), "缺口补齐,放行卖家所得")
}

// 求购单(kind 7)发榜人那条收书腿被拒(发榜人被封禁获取封卷道籍):整单退回。书原样回揭榜人;退给发榜人的是
// 托管原件即全额悬赏,不是 seller_receive 里的税后 95%,否则发榜人白丢 5%(skill-book-wanted-order-trade-escrow.md §3.6)。
func TestWantedBuyerRejectedRefundsTheFullReward(t *testing.T) {
	book := &assetpb.AssetBundle{ItemInstances: []*assetpb.AssetItemInstance{{ItemUuid: 9001, ConfigId: SealedSkillBookConfigID, StackSize: 1}}}
	reward := &assetpb.AssetBundle{Currencies: []*assetpb.CurrencyAmount{{CurrencyType: 0, Amount: 1000}}}
	net := &assetpb.AssetBundle{Currencies: []*assetpb.CurrencyAmount{{CurrencyType: 0, Amount: 950}}}
	r := &tradepb.TradeCommerceRecord{CommerceId: 51, Kind: KindWantedSkillBook, Status: Delivering, SellerPlayerId: 1, BuyerPlayerId: 2, Version: 6}
	w := &tradepb.TradeCommerceWorkflow{Stage: "deliver", SellerIdentity: identity("a1", 1), BuyerIdentity: identity("a2", 1),
		WantedSkillBook:  &tradepb.TradeWantedSkillBookTerms{SkillTableId: 501, RewardGold: 1000, SellerNetGold: 950},
		QuantityReserved: 1,
		Legs: []*tradepb.TradeCommerceLeg{
			manualLeg("buyer_debit", 2, 3, 101, outcomeApplied, reward),
			manualLeg("seller_debit_1_k", 1, 3, 102, outcomeApplied, &assetpb.AssetBundle{ItemUuids: []uint64{9001}}),
			manualLeg("buyer_receive", 2, 4, 103, outcomeRejected, book),
			manualLeg("seller_receive", 1, 4, 0, 0, net),
		}}
	leg(w, "buyer_receive").EscrowOwnerId = 1
	leg(w, "seller_receive").EscrowOwnerId = 2
	require.NoError(t, (&Engine{}).plan(r, w, 1000))

	require.Equal(t, "return", w.Stage)
	require.Equal(t, CancelPending, r.Status)
	bookBack := leg(w, "seller_return")
	require.NotNil(t, bookBack)
	require.Equal(t, uint64(1), bookBack.PlayerId)
	require.True(t, proto.Equal(book, bookBack.Bundle), "书原样回揭榜人")
	rewardBack := leg(w, "buyer_return")
	require.NotNil(t, rewardBack)
	require.Equal(t, uint64(2), rewardBack.PlayerId)
	require.True(t, proto.Equal(reward, rewardBack.Bundle), "退回的是全额悬赏,不是税后所得")
	for _, l := range []*tradepb.TradeCommerceLeg{bookBack, rewardBack} {
		require.Equal(t, uint32(rollbackpb.TransactionType_TX_AUCTION_RETURN), legTxType(l))
	}
	require.Equal(t, unwoundBy, leg(w, "seller_receive").SupersededBy, "税后所得永远不发")
}
