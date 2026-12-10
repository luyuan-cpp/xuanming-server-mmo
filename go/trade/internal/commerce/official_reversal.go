package commerce

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"

	tradepb "proto/trade"
	"trade/internal/data"
)

// 官方订单的发放跟着付款的最新结论走(docs/design/payment-recharge.md §22.6)。
//
// 商城给每张官方订单绑定付款的渠道翻转编一个只增的修订号:0 是原始付款,奇数 = 已被渠道撤销(用户在渠道侧退款、作废),
// 大于 0 的偶数 = 撤销又被撤回。修订号记在合同上(workflow.payment_revision / payment_revoked),planOfficial 按腿的结局
// 算出买家现在是否持有这份发放,与该不该持有对不上就补一条腿:
//   - 持有却已撤销:扣回腿 official_reverse_<修订号>(交易扣出流,TX_PAYMENT_REVERSAL)。扣不到(已经用掉)转人工,不透支;
//   - 未持有却该持有:从没发过走原发放腿 official_credit,发过又扣回的走补发腿 official_regrant_<修订号>。
//     发放或补发被拒:这张订单不交付,进 official_refund,由商城退回仍然有效的原款。
// 腿名带修订号,所以同一个修订号至多一条腿,重放不会重复扣或重复发。

const (
	// stageOfficialDeliver 是官方合同还在收敛发放的阶段;stageOfficialReversed 是付款已撤销且买家不持有发放的终局。
	stageOfficialDeliver  = "official_deliver"
	stageOfficialReversed = "official_reversed"
	// stageOfficialRefund 是「这张订单不交付,由商城退回仍然有效的原款」的终局(状态列记 Cancelled):买家没有持有任何发放,
	// 合同此后不加腿。进入它的四条路:发放或补发被拒(planOfficial)、受理时买家角色已换主(Mall.acceptRevised)、
	// 人工判定不交付(planOfficialRefund)、人工就地结案时买家不持有而付款有效(planOfficialCloseAsIs)。
	// 商城从交付回执(修订号 0)或扣回回执(偶数修订号)拿到 REFUND_PENDING 才建退款待办(officialDeliveryState / officialReversalState)。
	// 它和 done / official_reversed 一样是终局:不在到期集合里、不算角色的挂起合同,只有付款修订能把它拉回收敛阶段
	// (applyPaymentRevision)。2026-12-07 以前记状态 8、靠引擎每小时复查「停靠」,见 jubaozhai-market.md §15.7.4。
	stageOfficialRefund = "official_refund"
	// stageOfficialWrittenOff 是人工就地结案(close-as-is)得出的核销终局(状态列记 Cancelled):买家持有的发放与付款结论
	// 对不上,而交易已经无事可做 —— 付款被渠道撤销而发放已经用掉、扣不回,或买家角色已换主、已删,扣回与补发都会落到无关的人身上。
	// 交易对这张订单不再给结论,回给商城的一律是 MANUAL(officialDeliveryState / officialReversalState),差额由商城的扣回人工单定。
	// 它只是当前修订号下的结论:付款再被修订时和别的终局一样回到收敛阶段重新判(applyPaymentRevision)。
	stageOfficialWrittenOff = "official_written_off"

	officialCreditRole    = "official_credit"
	officialReversePrefix = "official_reverse_"
	officialRegrantPrefix = "official_regrant_"

	manualReasonPaymentReversal = "payment_reversal_failed" // 付款被渠道撤销后,扣回那条腿没有到账(多半已经用掉)
)

// isOfficialReverseLeg 判一条腿是不是付款撤销后的扣回腿(含人工补发的 "#k" 后缀)。
func isOfficialReverseLeg(role string) bool {
	return strings.HasPrefix(role, officialReversePrefix)
}

// officialHeld 按腿的结局算买家现在是否持有这份发放:到账的发放腿之后持有,到账的扣回腿之后不持有。
// 被人工补发取代的腿不算(由取代它的腿负责)。settled 为假表示还有腿没有结局,这一步不能下结论。
func officialHeld(w *tradepb.TradeCommerceWorkflow) (held, settled bool) {
	return officialHeldBy(w.Legs)
}

// officialHeldBy 是 officialHeld 对给定的一组腿的算法。就地结案只看发出过的腿(planOfficialCloseAsIs),其余都传全部的腿。
func officialHeldBy(legs []*tradepb.TradeCommerceLeg) (held, settled bool) {
	for _, l := range legs {
		if l.SupersededBy != "" {
			continue
		}
		if !done(l) {
			return false, false
		}
		if applied(l) {
			held = l.Stream == 4
		}
	}
	return held, true
}

// planOfficial 把官方合同的发放收敛到付款的最新结论,只在 official_deliver 阶段调用。
func planOfficial(r *tradepb.TradeCommerceRecord, w *tradepb.TradeCommerceWorkflow, now uint64) {
	held, settled := officialHeld(w)
	if !settled {
		return
	}
	entitled := !w.PaymentRevoked
	if held == entitled {
		if entitled {
			w.Stage, r.Status = "done", Settled
		} else {
			w.Stage, r.Status = stageOfficialReversed, Cancelled
		}
		return
	}
	revision := strconv.FormatUint(uint64(w.PaymentRevision), 10)
	role, stream := officialCreditRole, uint32(4)
	switch {
	case !entitled:
		role, stream = officialReversePrefix+revision, 3
	case leg(w, officialCreditRole) != nil && w.PaymentRevision > 0:
		role = officialRegrantPrefix + revision
	}
	if leg(w, role) == nil {
		addLeg(w, role, r.BuyerPlayerId, stream, w.OfficialBundle)
		return
	}
	// 这个修订号的腿已有结局(在途的上面已返回)却没让发放到位:没到账。
	if entitled {
		// 发放或补发被拒:这张订单不交付,商城退回仍然有效的原款(修订号 0 由交付回执、偶数由扣回回执带回 REFUND_PENDING)。
		w.Stage, r.Status = stageOfficialRefund, Cancelled
		return
	}
	// 扣回被拒(已经用掉):不透支,转人工,由人决定再扣一次(reissue)还是就地结案(close-as-is)。
	markManual(r, w, manualReasonPaymentReversal, fmt.Sprintf("leg %s did not arrive, payment revision %d", role, w.PaymentRevision), now)
}

// applyPaymentRevision 把商城报来的修订号记到官方合同上(只增不减),并让合同回到收敛阶段、立即到期。
// 已转人工的合同只记修订号,不自动重开:它在等人处理。返回锁内读到(或刚存下)的合同。
//
// 只改合同自己的行,不动资产、不读角色归属,所以只锁合同行;之后的推进(advance)照常先拿角色锁再复核。
func (e *Engine) applyPaymentRevision(ctx context.Context, id uint64, revision uint32) (*tradepb.TradeCommerceRecord, error) {
	var out *tradepb.TradeCommerceRecord
	err := e.Repo.Tx(ctx, func(tx *sql.Tx) error {
		r, err := e.Repo.Lock(ctx, tx, id)
		if err != nil {
			return err
		}
		w, err := data.Workflow(r)
		if err != nil {
			return corrupt(err)
		}
		out = r
		if r.Kind != 1 || w.PaymentRevision >= revision {
			return nil
		}
		w.PaymentRevision, w.PaymentRevoked = revision, revision%2 == 1
		if r.Status != Manual {
			w.Stage, r.Status = stageOfficialDeliver, Delivering
		}
		return e.Repo.Save(ctx, tx, r, w, e.now())
	})
	return out, err
}

// planOfficialRefund 是人工对官方合同的 refund:判定这张订单不交付,合同进 official_refund,由商城把原款退回
// (商城在待办重新回执时收到 REFUND_PENDING 才建退款待办:修订号 0 是交付待办,偶数修订号是扣回待办,jubaozhai-market.md §15.7.4)。
//
// 只改阶段,不加腿、不向任何角色发东西,所以买家角色已换主或已删也能做(planManualAction 对它不要求先改绑)。
// 放行的条件就是「付款仍然有效,而买家确实没有持有这份发放,以后也不会持有」:
//   - 付款没被渠道撤销(修订号为偶数,含 0)。撤销了的付款钱已被渠道退回买家,没有可退的款;
//   - 没有部分到账的腿。官方发放包是按数量的物品或单条货币,正常不会部分到账;真出现了就是有东西已经交出,不能按没交付退;
//   - 每条腿都有结局,而且算下来买家不持有(officialHeld)。还在途的腿可能随后到账,那时再退款就是既退了款又到了货。
func planOfficialRefund(r *tradepb.TradeCommerceRecord, w *tradepb.TradeCommerceWorkflow) error {
	if w.PaymentRevoked {
		return notAllowed("payment was revoked by the channel (revision %d) and the money is back with the buyer, so there is nothing to refund: use reissue or close-as-is if the reversal never arrived", w.PaymentRevision)
	}
	for _, l := range w.Legs {
		if l.Outcome == partialOutcome {
			return notAllowed("leg %s was partially applied, so it cannot be refunded as undelivered; collect evidence and handle it together with the mall order", l.Role)
		}
	}
	held, settled := officialHeld(w)
	switch {
	case !settled:
		return notAllowed("some legs have no outcome yet, decide after they do")
	case held:
		return notAllowed("credit already arrived and cannot be refunded; use resume to close the contract as delivered")
	}
	w.Stage, r.Status = stageOfficialRefund, Cancelled
	return nil
}

// planOfficialCloseAsIs 是人工对官方合同的 close-as-is:不再发任何腿,按腿的结局就地结案(jubaozhai-market.md §15.7.3、§15.7.4)。
//
// 用在引擎收敛不下去、别的动作也走不通的官方合同上:
//   - 买家角色已换主或已删。引擎每一步都先核对原归属身份,对不上就一条腿都不发,官方合同又不改绑,resume / reissue 都走不通;
//   - 付款被渠道撤销而发放已经用掉,扣回腿怎么补发都扣不到。
//
// 只改阶段,不加腿、不向任何角色发东西或扣东西,所以不要求先改绑(roleChangeBlocker)。
//
// 结案成哪个终局只看事实(买家是否持有发放、付款是否有效),不由操作人选,四格都有终局:
//   - 持有且付款有效:done,问到时回 DELIVERED;
//   - 不持有且付款已撤销:official_reversed,回 REVERSED;
//   - 不持有而付款有效:official_refund,回 REFUND_PENDING,由商城退回原款(与 planOfficialRefund 同一个终局);
//   - 持有而付款已撤销(撤销了却扣不回):核销终局 official_written_off,回 MANUAL,商城在扣回人工单上 MARK_REVERSED 结单。
//
// 合同转人工期间商城已经拿到过 MANUAL,那张待办随之挂起、不再轮询:结案之后要运维在商城做一次收敛
// (有扣回待办 RETRY_REVERSAL,没有 RETRY_DELIVERY),商城才来取结论,不会自动送达(隔离手册 §4.2)。
//
// 拒绝的都是「事实还没定」:
//   - 还有腿在途:它可能随后到账(settleLegOutcomes 已拒绝,这里再核一次);
//   - 有部分到账的腿:交易下不了结论,只能取证后和商城订单一起处理(与 planOfficialRefund 同一条界线)。
//
// 加了却从没发出的腿(人工补发之后、引擎发出之前合同又转了人工)没有动过任何资产,以后也不发了,标成被本动作取代。
func planOfficialCloseAsIs(r *tradepb.TradeCommerceRecord, w *tradepb.TradeCommerceWorkflow, result *ManualResult) error {
	if r.Kind != 1 {
		return notAllowed("close-as-is only applies to official orders (this is kind=%d): other contracts hold escrow, and closing them in place would leave the escrowed assets in the contract", r.Kind)
	}
	var issued, unissued []*tradepb.TradeCommerceLeg
	for _, l := range w.Legs {
		switch {
		case l.Outcome == partialOutcome:
			return notAllowed("leg %s was partially applied and the trade cannot be concluded; collect evidence and handle it together with the mall order", l.Role)
		case l.OpId == 0 && l.SupersededBy == "":
			unissued = append(unissued, l)
		default:
			issued = append(issued, l)
		}
	}
	held, settled := officialHeldBy(issued)
	entitled := !w.PaymentRevoked
	stage, status := stageOfficialWrittenOff, Cancelled // 持有而付款已撤销
	switch {
	case !settled:
		return notAllowed("some legs have no outcome yet, decide after they do")
	case held && entitled:
		stage, status = "done", Settled
	case !held && !entitled:
		stage = stageOfficialReversed
	case !held:
		stage = stageOfficialRefund
	}
	for _, l := range unissued {
		l.SupersededBy = string(ManualCloseAsIs)
		result.SupersededLegs = append(result.SupersededLegs, l.Role)
	}
	w.Stage, r.Status = stage, status
	return nil
}

// officialDeliveryState 是回给商城交付待办的结论;空串表示还没有结论。
// 交付待办只问「原发放到没到」:发过的一律报 DELIVERED(确实交付过,之后的撤销、补发、退款归扣回待办的回执),
// 从没发到的按终局报 REFUND_PENDING(official_refund,由商城退回原款)或 VOIDED(付款在交付之前已被撤销)。
// 核销终局不给结论,报 MANUAL(stageOfficialWrittenOff)。
func officialDeliveryState(r *tradepb.TradeCommerceRecord, w *tradepb.TradeCommerceWorkflow) string {
	switch {
	case w.Stage == stageOfficialWrittenOff, r.Status == Manual:
		return "MANUAL"
	case r.Status == Settled:
		return "DELIVERED"
	case r.Status != Cancelled:
		return ""
	case applied(currentLeg(w, officialCreditRole)):
		return "DELIVERED"
	case w.Stage == stageOfficialRefund:
		return "REFUND_PENDING"
	}
	return "VOIDED"
}

// officialReversalState 是回给商城扣回待办的结论;空串表示合同还没收敛到这个修订号。
// 修订号一变合同就回到收敛阶段(applyPaymentRevision),所以这里看到的终局一定是按当前修订号得出的。
// 核销终局的状态列也是 Cancelled,但买家持有的发放与付款结论对不上,不能报 REVERSED:和人工中一样报 MANUAL。
// official_refund 只会出现在付款有效(偶数修订号)时:补发被拒或买家已换主,发放到不了位,商城把原款退回。
func officialReversalState(r *tradepb.TradeCommerceRecord, w *tradepb.TradeCommerceWorkflow) string {
	switch {
	case r.Status == Manual, w.Stage == stageOfficialWrittenOff:
		return "MANUAL"
	case w.Stage == stageOfficialRefund && !w.PaymentRevoked:
		return "REFUND_PENDING"
	case r.Status == Settled && !w.PaymentRevoked:
		return "DELIVERED"
	case r.Status == Cancelled && w.PaymentRevoked:
		return "REVERSED"
	}
	return ""
}
