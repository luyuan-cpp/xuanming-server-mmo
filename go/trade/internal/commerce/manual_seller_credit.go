package commerce

// manual_seller_credit.go —— 人工处置里改合同卖家店铺信用的三个动作:登记违约 seller-violation、撤销违约 seller-violation-revoke、
// 补回误清的信用 seller-credit-restore(设计 docs/design/jubaozhai-market.md §15.13、§15.14)。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	tradepb "proto/trade"
	"trade/internal/data"
)

// resolveSellerCredit 执行上面三个动作里的一个。别的动作只收转了人工的合同、改合同行,它们两样都不是:
//   - 任何阶段的合同都收,只要它有卖家:这类事多半在结案之后才核实出来;
//   - 合同行一个字段都不改。结案合同的 updated_ms 就是成交时刻,7 天评价窗口从它起算,存一次就把窗口重新打开了。
//     操作人、批准人、批准号写在被改的那一行上(违约的登记与撤销在 trade_seller_violation,补回在信用档案),它就是这次处置的留痕。
//
// 合同是不加锁读的:改的是操作人看过的那一版(ExpectVersion)上的卖家,版本对不上就不改。信用在锁住卖家角色护栏行的
// 同一笔事务里改(SellerCreditService),试算走同一笔事务,只是不写。
func resolveSellerCredit(ctx context.Context, deps ManualDeps, req ManualRequest, nowMs uint64, execute bool) (ManualResult, error) {
	r, err := deps.Repo.Get(ctx, req.CommerceID)
	if errors.Is(err, sql.ErrNoRows) {
		return ManualResult{}, ErrManualNotFound
	}
	if err != nil {
		return ManualResult{}, err
	}
	w, err := data.Workflow(r)
	if err != nil {
		return ManualResult{}, notAllowed("workflow cannot be decoded, so the seller is unknown: %v", err)
	}
	seller, err := contractSellerOf(r, w)
	if err != nil {
		return ManualResult{}, err
	}
	// 版本变了照样先问一遍:同一个批准号的重放要认得出是自己做的,不能只回「版本已变」(与 manualLockSet 同一个理由)。
	current := r.Version == req.ExpectVersion
	ruling := SellerCreditRuling{AtMs: nowMs, Operator: req.Operator, Reason: req.Reason, Approver: req.Approver, ApprovalID: req.ApprovalID}
	var outcome SellerCreditOutcome
	switch req.Action {
	case ManualSellerViolation:
		outcome, err = deps.Credits.RecordViolation(ctx, r.CommerceId, seller, ruling, execute && current)
	case ManualSellerViolationRevoke:
		outcome, err = deps.Credits.RevokeViolation(ctx, r.CommerceId, seller, ruling, execute && current)
	case ManualSellerCreditRestore:
		outcome, err = deps.Credits.RestoreClearedCredit(ctx, seller, req.LinkedVersion, ruling, execute && current)
	default:
		return ManualResult{}, fmt.Errorf("action %q does not change seller credit", req.Action)
	}
	if errors.Is(err, ErrConflict) {
		return ManualResult{}, notAllowed("seller role %d is deleted or its ownership cannot be determined: %v", seller.PlayerID, err)
	}
	if err != nil {
		return ManualResult{}, manualError(err)
	}

	result := ManualResult{VersionBefore: r.Version, Stage: w.Stage, Status: r.Status, Party: partySeller, FromPlayer: seller.PlayerID}
	if outcome.Replayed != nil {
		result.AlreadyExecuted, result.Audit = true, sellerCreditAudit(req.Action, seller, *outcome.Replayed)
		return result, nil
	}
	if !current {
		return ManualResult{}, versionChanged(r.CommerceId, r.Version, req.ExpectVersion)
	}
	result.Audit = sellerCreditAudit(req.Action, seller, ruling)
	result.Audit.VersionBefore = r.Version
	result.Audit.CreditChange = describeCreditChange(outcome.Before, outcome.After)
	return result, nil
}

// contractSellerOf 取合同的卖家。只收认得出卖家的合同:官方订单没有卖家;当面交易的发起人不一定是有责的那一方;
// 出价合同与集市买单的 seller 列放的是出价人和下单人;求书单还没人揭榜时没有卖家。
func contractSellerOf(r *tradepb.TradeCommerceRecord, w *tradepb.TradeCommerceWorkflow) (ContractSeller, error) {
	hasSeller := false
	switch r.Kind {
	case 3, 5, 6, KindWantedSkillBook:
		hasSeller = r.SellerPlayerId != 0
	case 4:
		hasSeller = r.SellerPlayerId != 0 && !isMarketBuyOrder(r)
	}
	account, revision := sellerIdentityOf(r, w)
	if !hasSeller || account == "" || revision == 0 {
		return ContractSeller{}, notAllowed("this contract has no seller whose credit can be changed (kind=%d side=%d)", r.Kind, r.Side)
	}
	return ContractSeller{PlayerID: r.SellerPlayerId, Account: account, OwnerRevision: revision}, nil
}

// sellerCreditAudit 把依据写成回包与审计行用的那一条。不带账号。
func sellerCreditAudit(action ManualAction, seller ContractSeller, ruling SellerCreditRuling) *tradepb.TradeCommerceManualAction {
	return &tradepb.TradeCommerceManualAction{
		Action: string(action), Operator: ruling.Operator, Reason: ruling.Reason, AtMs: ruling.AtMs,
		Party: partySeller, FromPlayerId: seller.PlayerID, ApprovalId: ruling.ApprovalID, Approver: ruling.Approver,
	}
}

// describeCreditChange 是店铺信用改之前与改之后的一行,给发起人与批准人核对。什么都没变只有一种情况:违约不在现任头上
// (角色换过主人,或者登记之后合同改绑过)。
func describeCreditChange(before, after SellerCreditProfile) string {
	if before.ViolationCount == after.ViolationCount && before.EnvCreditCleared == after.EnvCreditCleared {
		return "none, this violation does not count against the current owner of the role"
	}
	return fmt.Sprintf("score=%d->%d tier=%s->%s violations=%d->%d completed=%d->%d positive=%d->%d neutral=%d->%d negative=%d env_reset_count=%d",
		before.CreditScore, after.CreditScore, before.RiskTier, after.RiskTier, before.ViolationCount, after.ViolationCount,
		before.CompletedOrders, after.CompletedOrders, before.PositiveReviews, after.PositiveReviews,
		before.NeutralReviews, after.NeutralReviews, after.NegativeReviews, after.EnvResetCount)
}
