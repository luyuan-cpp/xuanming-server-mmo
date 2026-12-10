package logic

// 拍品与盘口挂单走到 done 时，视图带上合同订单状态（docs/design/jubaozhai-rmb-consignment-plan.md §3.13）。
// 客户端靠它区分成交（SETTLED）与退回（CANCELLED），不能看最高出价人猜：
// 人工作废拍卖、交付失败整单退回之后，出价人还留在 workflow 里，拍品却已退回。

import (
	"testing"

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
