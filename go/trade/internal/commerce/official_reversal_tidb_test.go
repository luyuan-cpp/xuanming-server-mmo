package commerce

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	rollbackpb "proto/common/rollback"
	tradepb "proto/trade"
)

// reversalReceipt 是假商城收到的一张扣回回执。
type reversalReceipt struct {
	Revision uint32 `json:"revision"`
	State    string `json:"state"`
}

// reversalMallFixture 是只认一张官方订单(买家角色 22)的假商城加一台真库引擎:交付待办在收到回执后消失;
// 扣回待办给出当前修订号,这个修订号收到回执后消失。
// 夹具同 TestTiDBMallBridgeWaitsForCommittedLegAndRecoversLostReceipt:资产终局由 settleLegs 直接写,不冒充 scene 的端到端。
type reversalMallFixture struct {
	e  *Engine
	m  *Mall
	in mallIntent

	mu                  sync.Mutex
	delivered           bool
	revision, receipted uint32
	receipts            []reversalReceipt
}

func newReversalMallFixture(t *testing.T) *reversalMallFixture {
	t.Helper()
	f := &reversalMallFixture{e: tiDBEngine(t),
		in: mallIntent{OrderID: "00112233-4455-6677-8899-aabbccddeeff", BuyerID: "22", BuyerAccount: "account-22", BuyerOwnerRevision: "1", SKU: 1, Quantity: 1, Config: 10, Count: 2, Title: "玄铁"}}
	server := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(server.Close)
	m, err := NewMall(server.URL, "gateway-only-test-secret-00000000001", "delivery-only-test-secret-0000000002", f.e)
	require.NoError(t, err)
	f.m = m
	return f
}

func (f *reversalMallFixture) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	last := ""
	switch r.URL.Path {
	case "/internal/deliveries/poll":
		page := mallPollPage{Entries: []mallPollEntry{}}
		if !f.delivered {
			page.Entries = append(page.Entries, mallPollEntry{Intent: &f.in, Cursor: &last, PaymentRevision: f.revision})
		}
		_ = json.NewEncoder(w).Encode(page)
	case "/internal/deliveries/receipt":
		f.delivered = true
	case "/internal/reversals/poll":
		entries := []mallReversalEntry{}
		if f.revision > f.receipted {
			entries = append(entries, mallReversalEntry{Intent: &f.in, Revision: f.revision, Entitled: f.revision%2 == 0, Cursor: &last})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"entries": entries})
	case "/internal/reversals/receipt":
		var receipt reversalReceipt
		if err := json.NewDecoder(r.Body).Decode(&receipt); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.receipts = append(f.receipts, receipt)
		f.receipted = receipt.Revision
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *reversalMallFixture) setRevision(v uint32) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.revision = v
}

func (f *reversalMallFixture) receiptsSoFar() []reversalReceipt {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]reversalReceipt(nil), f.receipts...)
}

func (f *reversalMallFixture) countOps(t *testing.T, where string) int {
	t.Helper()
	var n int
	require.NoError(t, f.e.Repo.DB.QueryRow("SELECT COUNT(*) FROM trade_asset_op WHERE "+where).Scan(&n))
	return n
}

// step 是商城一轮(建合同 / 记修订号 / 回执)之后合同推进一轮(出腿 / 收结局)。
func (f *reversalMallFixture) step(t *testing.T) {
	t.Helper()
	require.NoError(t, f.m.Tick(context.Background()))
	tick(t, f.e)
}

var reversalOps = fmt.Sprintf("stream=3 AND tx_type=%d", uint32(rollbackpb.TransactionType_TX_PAYMENT_REVERSAL))

// deliverThenClawBack 走完正常交付与修订号 1 的扣回,停在扣回回执 REVERSED 之后。
func (f *reversalMallFixture) deliverThenClawBack(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	// 1. 正常交付。
	f.step(t)
	settleLegs(t, f.e, 2)
	f.step(t)
	require.NoError(t, f.m.Tick(ctx))
	require.Equal(t, 1, f.countOps(t, "stream=4"), "交付只发一条发放腿")
	require.Empty(t, f.receiptsSoFar(), "没有修订就没有扣回回执")

	// 2. 渠道撤销:扣回。
	f.setRevision(1)
	f.step(t)
	require.Equal(t, 1, f.countOps(t, reversalOps), "撤销生成一条扣回腿,带付款撤销的流水类型")
	require.NoError(t, f.m.Tick(ctx))
	require.Empty(t, f.receiptsSoFar(), "扣回腿在途时不回执")
	settleLegs(t, f.e, 2)
	f.step(t)
	require.NoError(t, f.m.Tick(ctx))
	require.Equal(t, []reversalReceipt{{Revision: 1, State: "REVERSED"}}, f.receiptsSoFar())
	f.step(t)
	require.Equal(t, 1, f.countOps(t, reversalOps), "同一个修订号重放不再出腿")
}

// 付款被渠道撤销又撤回(docs/design/payment-recharge.md §22.6),商城 ↔ trade 的整条协议在真库上走一遍:
// 已交付的订单收到修订号 1 → 一条扣回腿(交易扣出流,TX_PAYMENT_REVERSAL)→ 扣到后回执 REVERSED;
// 修订号 2 → 一条补发腿 → 到账后回执 DELIVERED。腿没有结局之前不回执。
func TestTiDBMallReversalClawsBackThenRegrants(t *testing.T) {
	f := newReversalMallFixture(t)
	f.deliverThenClawBack(t)

	// 3. 撤销被撤回:补发。
	f.setRevision(2)
	f.step(t)
	require.Equal(t, 2, f.countOps(t, "stream=4"), "撤回生成一条补发腿")
	require.Len(t, f.receiptsSoFar(), 1, "补发腿在途时不回执")
	settleLegs(t, f.e, 2)
	f.step(t)
	require.NoError(t, f.m.Tick(context.Background()))
	require.Equal(t, []reversalReceipt{{Revision: 1, State: "REVERSED"}, {Revision: 2, State: "DELIVERED"}}, f.receiptsSoFar())
	require.Equal(t, 1, f.countOps(t, "stream=3"), "全程只扣回一次")
}

// 撤销被撤回而补发被拒:付款又有效,发放却到不了位,这一单不交付 —— 合同进 official_refund 终局,扣回回执报 REFUND_PENDING,
// 由商城按订单绑定的付款建退款待办(jubaozhai-market.md §15.7.4)。以前这里转人工,而商城侧没有退款出口,钱和货都悬着。
// 终局之后合同不在到期集合里,不再出腿、不再回执;名下的指令行在进终局那一次标成业务已消费。
func TestTiDBMallReversalRefundsWhenTheRegrantIsRejected(t *testing.T) {
	f := newReversalMallFixture(t)
	f.deliverThenClawBack(t)

	f.setRevision(2)
	f.step(t)
	require.Equal(t, 2, f.countOps(t, "stream=4"), "撤回生成一条补发腿")
	settleLegs(t, f.e, uint32(tradepb.TradeAssetOpStatus_TRADE_ASSET_OP_STATUS_REJECTED))
	f.step(t)
	require.NoError(t, f.m.Tick(context.Background()))
	require.Equal(t, []reversalReceipt{{Revision: 1, State: "REVERSED"}, {Revision: 2, State: "REFUND_PENDING"}}, f.receiptsSoFar())

	contract, err := f.e.Repo.ByRequest(context.Background(), RequestKey("official", 22, f.in.OrderID))
	require.NoError(t, err)
	r, w := state(t, f.e, contract.CommerceId)
	require.Equal(t, stageOfficialRefund, w.Stage)
	require.Equal(t, Cancelled, r.Status, "等商城退款是终局,不是推进中的状态")
	require.Nil(t, w.Quarantine, "不转人工")
	require.False(t, dueIDs(t, f.e)[contract.CommerceId], "终局不在到期集合里:引擎不再推进、也不定时复查")
	consumed, total := commerceOpsConsumed(t, f.e, contract.CommerceId)
	require.Equal(t, 3, total)
	require.Equal(t, 3, consumed, "进终局那一次把名下的指令行标成业务已消费")

	f.step(t)
	after, _ := state(t, f.e, contract.CommerceId)
	require.Equal(t, r.Version, after.Version, "终局之后引擎不碰它")
	require.Len(t, f.receiptsSoFar(), 2, "这个修订号已回执,不再重复")
	require.Equal(t, 2, f.countOps(t, "stream=4"), "不再补发")
	require.Equal(t, 1, f.countOps(t, "stream=3"), "全程只扣回一次")
}
