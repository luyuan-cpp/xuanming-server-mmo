package assetop

import (
	"testing"

	assetpb "proto/common/asset"
	componentpb "proto/common/component"

	"google.golang.org/protobuf/proto"
)

// 人工终结的证据只能是已提交账本里「这一条请求」的结局:位图说这个 seq 有过结局还不够,收据要是这一条请求。
func TestCommittedOutcomeOf_NeedsTheRequestsOwnReceipt(t *testing.T) {
	op := testOp(1)
	ledgerWith := func(applied, partial bool, edit func(*componentpb.AssetOpReceipt)) *componentpb.PlayerAssetOpLedgerComp {
		stream := newStreamLedger(op.Stream, op.StreamEpoch, 0, 0)
		markSeen(stream, op.Seq, applied)
		if partial {
			stream.PartialSeqs = []uint64{op.Seq}
		}
		receipt := identityReceiptFixture(op)
		if edit != nil {
			edit(receipt)
		}
		stream.Receipts = []*componentpb.AssetOpReceipt{receipt}
		return &componentpb.PlayerAssetOpLedgerComp{Streams: []*componentpb.AssetOpStreamLedger{stream}}
	}
	const (
		applied  = assetpb.AssetOpOutcome_ASSET_OP_OUTCOME_APPLIED
		rejected = assetpb.AssetOpOutcome_ASSET_OP_OUTCOME_REJECTED
		unknown  = assetpb.AssetOpOutcome_ASSET_OP_OUTCOME_UNKNOWN
	)
	cases := []struct {
		name    string
		ledger  *componentpb.PlayerAssetOpLedgerComp
		outcome assetpb.AssetOpOutcome
		partial bool
		ok      bool
	}{
		{"已应用,收据是这一条请求", ledgerWith(true, false, nil), applied, false, true},
		{"部分应用", ledgerWith(true, true, nil), applied, true, true},
		{"已拒绝", ledgerWith(false, false, nil), rejected, false, true},
		{"同一个 seq 上是别的请求", ledgerWith(true, false, func(r *componentpb.AssetOpReceipt) { r.RequestDigest[0] ^= 1 }), unknown, false, false},
		{"收据的指令号不对", ledgerWith(true, false, func(r *componentpb.AssetOpReceipt) { r.CorrelationId++ }), unknown, false, false},
		{"收据缺请求摘要", ledgerWith(true, false, func(r *componentpb.AssetOpReceipt) { r.RequestDigest = nil }), unknown, false, false},
		{"账本没见过这个 seq", &componentpb.PlayerAssetOpLedgerComp{}, unknown, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			outcome, partial, ok := CommittedOutcomeOf(tc.ledger, op)
			if outcome != tc.outcome || partial != tc.partial || ok != tc.ok {
				t.Fatalf("CommittedOutcomeOf = (%v, %v, %v), want (%v, %v, %v)", outcome, partial, ok, tc.outcome, tc.partial, tc.ok)
			}
			if got := CommittedEscrowOf(tc.ledger, op); got != nil {
				t.Fatalf("扣的是货币,没有托管原件,实际 %v", got)
			}
		})
	}
}

// 扣走装备时,人工终结要把已提交收据里的原件一起写进业务库;收据里没有可用原件就连「已应用」都判不出来。
func TestCommittedEscrowOf_ReturnsTheOriginalOfAnInstanceDebit(t *testing.T) {
	op := testOp(1)
	op.Stream = assetpb.AssetOpStream_ASSET_OP_STREAM_TRADE_DEBIT
	op.Bundle = &assetpb.AssetBundle{ItemUuids: []uint64{77}}
	original := &assetpb.AssetSnapshot{Items: []*assetpb.AssetItemInstance{{ItemUuid: 77, ConfigId: 10, StackSize: 1, InstanceProto: []byte{1, 2}}}}
	ledgerWith := func(applied bool, snapshot *assetpb.AssetSnapshot) *componentpb.PlayerAssetOpLedgerComp {
		stream := newStreamLedger(op.Stream, op.StreamEpoch, 0, 0)
		markSeen(stream, op.Seq, applied)
		receipt := identityReceiptFixture(op)
		receipt.Snapshot = snapshot
		stream.Receipts = []*componentpb.AssetOpReceipt{receipt}
		return &componentpb.PlayerAssetOpLedgerComp{Streams: []*componentpb.AssetOpStreamLedger{stream}}
	}
	if got := CommittedEscrowOf(ledgerWith(true, original), op); !proto.Equal(got, original) {
		t.Fatalf("原件 = %v, want %v", got, original)
	}
	other := proto.Clone(original).(*assetpb.AssetSnapshot)
	other.Items[0].ItemUuid = 78
	for name, ledger := range map[string]*componentpb.PlayerAssetOpLedgerComp{
		"收据没带原件":   ledgerWith(true, nil),
		"原件是另一件装备": ledgerWith(true, other),
		"没扣走":      ledgerWith(false, nil),
		"账本没见过":    {},
	} {
		if got := CommittedEscrowOf(ledger, op); got != nil {
			t.Errorf("%s: 不该有原件,实际 %v", name, got)
		}
	}
}
