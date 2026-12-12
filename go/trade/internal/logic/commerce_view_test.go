package logic

// 拍品与盘口挂单走到 done 时，视图带上合同订单状态（docs/design/jubaozhai-rmb-consignment-plan.md §3.13）。
// 客户端靠它区分成交（SETTLED）与退回（CANCELLED），不能看最高出价人猜：
// 人工作废拍卖、交付失败整单退回之后，出价人还留在 workflow 里，拍品却已退回。

import (
	"testing"

	assetpb "proto/common/asset"
	componentpb "proto/common/component"
	tradepb "proto/trade"
	"trade/internal/commerce"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestLotAndMarketViewsCarryOrderStateSoDoneShowsItsOutcome(t *testing.T) {
	blob, err := proto.Marshal(&tradepb.TradeCommerceWorkflow{Stage: "done", HighestBidder: 9, HighestBid: 500})
	require.NoError(t, err)
	for status, want := range map[uint32]tradepb.CommerceOrderState{
		commerce.Settled:   tradepb.CommerceOrderState_COMMERCE_ORDER_STATE_SETTLED,
		commerce.Cancelled: tradepb.CommerceOrderState_COMMERCE_ORDER_STATE_CANCELLED,
	} {
		lot := lotView(&tradepb.TradeCommerceRecord{CommerceId: 7, Kind: 5, Status: status, WorkflowProto: blob})
		require.Equal(t, "done", lot.State)
		require.Equal(t, want, lot.OrderState)

		market := marketView(&tradepb.TradeCommerceRecord{CommerceId: 8, Kind: 4, Status: status, Quantity: 10, FilledQuantity: 3, WorkflowProto: blob})
		require.Equal(t, "done", market.State)
		require.Equal(t, want, market.OrderState)
	}
}

// 双方确认前要看得见对方装备强化到几级。等级只在托管的实例数据里；实例解不开时按没强化显示，不影响其余内容。
func TestOrderViewShowsEnhanceLevelOfEscrowedEquipment(t *testing.T) {
	sword, err := proto.Marshal(&componentpb.ItemComp{ItemId: 77, ConfigId: 3111, Size: 1, Equip: &componentpb.EquipInstanceData{EnhanceLevel: 10}})
	require.NoError(t, err)
	blob, err := proto.Marshal(&tradepb.TradeCommerceWorkflow{Stage: "confirm", Legs: []*tradepb.TradeCommerceLeg{{
		Role: "seller_debit", Outcome: 2, Snapshot: &assetpb.AssetSnapshot{Items: []*assetpb.AssetItemInstance{
			{ItemUuid: 77, ConfigId: 3111, StackSize: 1, InstanceProto: sword},
			{ItemUuid: 78, ConfigId: 3111, StackSize: 1, InstanceProto: []byte{0xff}},
		}},
	}}})
	require.NoError(t, err)

	out := orderAnswer(&tradepb.TradeCommerceRecord{CommerceId: 7, Kind: 2, Status: commerce.Waiting, WorkflowProto: blob}, nil)
	require.Len(t, out.SellerItemInstances, 2)
	require.Equal(t, uint32(10), out.SellerItemInstances[0].Level)
	require.Equal(t, uint32(0), out.SellerItemInstances[1].Level)
	require.Equal(t, uint64(78), out.SellerItemInstances[1].InstanceId)
}
