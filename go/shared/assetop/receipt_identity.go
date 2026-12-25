package assetop

import (
	"bytes"
	"crypto/sha256"

	assetpb "proto/common/asset"
	componentpb "proto/common/component"
)

// ReceiptDigest 与场景端的稳定业务身份信封一致。固定 debit 并清掉时间/签名，
// 使 credit、重查和超时 abort 始终核对同一原请求；caller 仍按流的唯一号源绑定。
func ReceiptDigest(op Op) ([sha256.Size]byte, bool) {
	var caller string
	switch op.Stream {
	case assetpb.AssetOpStream_ASSET_OP_STREAM_GUILD_DEBIT, assetpb.AssetOpStream_ASSET_OP_STREAM_GUILD_CREDIT:
		caller = "guild"
	case assetpb.AssetOpStream_ASSET_OP_STREAM_TRADE_DEBIT, assetpb.AssetOpStream_ASSET_OP_STREAM_TRADE_CREDIT:
		caller = "trade"
	case assetpb.AssetOpStream_ASSET_OP_STREAM_SYSTEM_CREDIT:
		caller = "mail"
	case assetpb.AssetOpStream_ASSET_OP_STREAM_GM_RECALL:
		caller = "data_service"
	default:
		return [sha256.Size]byte{}, false
	}
	if op.PlayerID == 0 || op.StreamEpoch == 0 || op.Seq == 0 || op.CorrelationID == 0 {
		return [sha256.Size]byte{}, false
	}
	req := op.Request()
	req.Auth = &assetpb.AssetOpAuth{Caller: caller}
	return sha256.Sum256(Canonical(RPCDebit, req, 0)), true
}

// matchingReceipt 只给出唯一且与原请求逐字节身份相同的收据。旧账本缺摘要、
// 重复流/收据和同 seq 改载荷都不能靠位图冒充本业务的 SQL 提交证明。
func matchingReceipt(ledger *componentpb.PlayerAssetOpLedgerComp, op Op) *componentpb.AssetOpReceipt {
	digest, ok := ReceiptDigest(op)
	if !ok {
		return nil
	}
	var selected *componentpb.AssetOpStreamLedger
	for _, stream := range ledger.GetStreams() {
		if stream.GetStream() != op.Stream {
			continue
		}
		if selected != nil || stream.GetStreamEpoch() != op.StreamEpoch {
			return nil
		}
		selected = stream
	}
	var found *componentpb.AssetOpReceipt
	for _, receipt := range selected.GetReceipts() {
		if receipt.GetSeq() != op.Seq {
			continue
		}
		if found != nil || receipt.GetCorrelationId() != op.CorrelationID ||
			len(receipt.GetRequestDigest()) != sha256.Size || !bytes.Equal(receipt.GetRequestDigest(), digest[:]) {
			return nil
		}
		found = receipt
	}
	return found
}

func snapshotHasInstances(snapshot *assetpb.AssetSnapshot) bool {
	return len(snapshot.GetItems()) != 0 || snapshot.GetPet() != nil
}

func requestOp(req *assetpb.AssetOpRequest) Op {
	return Op{PlayerID: req.GetPlayerId(), Stream: req.GetStream(), StreamEpoch: req.GetStreamEpoch(),
		Seq: req.GetSeq(), CorrelationID: req.GetCorrelationId(), TxType: req.GetTxType(), Bundle: req.GetBundle()}
}

// CommittedOutcomeOf 从玩家已提交的账本取 op 这一条请求的结局,口径与重投循环读已提交账本终结时完全相同
// (ClassifyPersisted + resultWithReceipt):位图只说明这个 seq 有过结局,收据唯一、correlation 与请求摘要逐字节一致,
// 才能把结局算到这一行头上;回收还要有明细,托管扣出还要有可用原件。
//
// 只有已应用 / 已拒绝且收据对得上时 ok=true;partial 是账本里的部分发放标记(行上粘性的 last_reason 由调用方另看)。
// 给人工终结工具用:人工判 applied / aborted 的证据只能是它,不能是 scene 流水(没流水证明不了没应用,理由见 manual_evidence.go)。
func CommittedOutcomeOf(ledger *componentpb.PlayerAssetOpLedgerComp, op Op) (assetpb.AssetOpOutcome, bool, bool) {
	res := committedResultOf(ledger, op)
	return res.Outcome, res.Partial, res.Outcome != assetpb.AssetOpOutcome_ASSET_OP_OUTCOME_UNKNOWN
}

// CommittedEscrowOf 取 op 这一条实例扣出的托管原件(装备、宝宝的整份数据),来自同一份已提交收据。不是实例扣出,
// 或 CommittedOutcomeOf 判不出「已应用」时回 nil。人工判 applied 要把它和终局一起写进业务库(ManualResolution.Snapshot)。
func CommittedEscrowOf(ledger *componentpb.PlayerAssetOpLedgerComp, op Op) *assetpb.AssetSnapshot {
	if !escrowsInstances(op) {
		return nil
	}
	return committedResultOf(ledger, op).Snapshot
}

// committedResultOf 判不出结局时回 UNKNOWN 的零值结果。
func committedResultOf(ledger *componentpb.PlayerAssetOpLedgerComp, op Op) Result {
	outcome, partial, reason := ClassifyPersisted(ledger, op.Stream, op.StreamEpoch, op.Seq)
	if outcome != assetpb.AssetOpOutcome_ASSET_OP_OUTCOME_APPLIED && outcome != assetpb.AssetOpOutcome_ASSET_OP_OUTCOME_REJECTED {
		return Result{Outcome: assetpb.AssetOpOutcome_ASSET_OP_OUTCOME_UNKNOWN}
	}
	return resultWithReceipt(ledger, op, Result{Outcome: outcome, Reason: reason, Durable: true, SQLCommitted: true, Partial: partial})
}
