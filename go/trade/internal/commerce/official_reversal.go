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
// 腿名带修订号,所以同一个修订号至多一条腿,重放不会重复扣或重复发。

const (
	// stageOfficialDeliver 是官方合同还在收敛发放的阶段;stageOfficialReversed 是付款已撤销且买家不持有发放的终局。
	stageOfficialDeliver  = "official_deliver"
	stageOfficialReversed = "official_reversed"
	// stageOfficialRefund 是「这张订单不再发放,等商城把原款退回」的阶段(状态列记 RefundPending):买家没有持有任何发放,
	// 合同此后不加腿,只有付款修订能把它拉回收敛阶段(applyPaymentRevision)。进入它的三条路:首次发放被拒(planOfficial)、
	// 受理时买家角色已换主(Mall.acceptRevised)、人工判定不交付(planOfficialRefund)。
	// 因为零新增资产腿,它不算角色的挂起合同(rolePendingCommerce),引擎也不推进它(Engine.step)。
	stageOfficialRefund = "official_refund"
	// stageOfficialWrittenOff 是人工就地结案(close-as-is)得出的核销终局(状态列记 Cancelled):买家持有的发放与付款结论
	// 对不上,而交易已经无事可做 —— 付款被渠道撤销而发放已经用掉、扣不回,或买家角色已换主、已删,扣回与补发都会落到无关的人身上。
	// 交易对这张订单不再给结论,回给商城的一律是 MANUAL(officialDeliveryState / officialReversalState),差额由商城的扣回人工单定。
	// 它只是当前修订号下的结论:付款再被修订时和别的终局一样回到收敛阶段重新判(applyPaymentRevision)。
	stageOfficialWrittenOff = "official_written_off"

	officialCreditRole    = "official_credit"
	officialReversePrefix = "official_reverse_"
	officialRegrantPrefix = "official_regrant_"

	manualReasonPaymentReversal = "payment_reversal_failed" // 付款被渠道修订后,扣回或补发那条腿没有到账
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
	if role == officialCreditRole && w.PaymentRevision == 0 {
		// 付款没被修订过的首次发放被拒:回报商城转退款(原有行为)。
		w.Stage, r.Status = stageOfficialRefund, RefundPending
		return
	}
	// 修订过的付款不能再走退款(钱已被渠道退走,或订单状态已归扣回流程管):转人工。
	markManual(r, w, manualReasonPaymentReversal, fmt.Sprintf("腿 %s 没有到账,付款修订号 %d", role, w.PaymentRevision), now)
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

// parkOfficialRefund 把等退款的官方合同排到下次兜底复查,不推进(Engine.step 对 official_refund 只调它)。
//
// official_refund 是停靠态:零新增资产腿,只有付款修订能把它拉回收敛阶段,而 applyPaymentRevision 会重存这一行、立即到期,
// 所以引擎在这个阶段没有任何事要做。也不能交给 advance:advance 先按合同里的原归属身份核对买家,而这个阶段的买家角色
// 常常已经不归原主 —— 受理时就已换主(Mall.acceptRevised),或发放被拒之后原主把角色卖了、删了(退款合同不挡过户,
// rolePendingCommerce)。核对失败会把合同按 owner_changed 转人工;官方合同不能改绑(planRedirect),它从此停在人工,
// 回给商城的结论也从 REFUND_PENDING 变成 MANUAL,退款卡住(数据覆写审计 r2 第 5 轮)。
//
// 落空(版本已变)说明付款修订刚把它拉回收敛阶段,新状态立即到期,不需要推迟。
func (e *Engine) parkOfficialRefund(ctx context.Context, r *tradepb.TradeCommerceRecord, w *tradepb.TradeCommerceWorkflow) error {
	_, err := e.Repo.Defer(ctx, r.CommerceId, r.Version, nextDueMs(r, w, e.now()))
	return err
}

// planOfficialRefund 是人工对官方合同的 refund:判定这张订单不交付,合同进 official_refund,由商城把原款退回
// (商城在交付待办重新回执时收到 REFUND_PENDING 才建退款待办,jubaozhai-market.md §15.7.2)。
//
// 只改阶段,不加腿、不向任何角色发东西,所以买家角色已换主或已删也能做(planManualAction 对它不要求先改绑)。
// 放行的条件就是「买家确实没有持有这份发放,而且以后也不会持有」:
//   - 付款没被渠道修订过。修订过的付款不走退款:钱已被渠道退走,或订单已归扣回流程管(与 planOfficial 同一条界线);
//   - 没有部分到账的腿。官方发放包是按数量的物品或单条货币,正常不会部分到账;真出现了就是有东西已经交出,不能按没交付退;
//   - 每条腿都有结局,而且算下来买家不持有(officialHeld)。还在途的腿可能随后到账,那时再退款就是既退了款又到了货。
func planOfficialRefund(r *tradepb.TradeCommerceRecord, w *tradepb.TradeCommerceWorkflow) error {
	if w.PaymentRevision != 0 {
		return notAllowed("付款已被渠道修订(修订号 %d),不走退款:扣回或补发没到账用 reissue,其余在商城按扣回流程处置", w.PaymentRevision)
	}
	for _, l := range w.Legs {
		if l.Outcome == partialOutcome {
			return notAllowed("腿 %s 部分到账过,不能按没交付退款,只能取证后和商城订单一起处理", l.Role)
		}
	}
	held, settled := officialHeld(w)
	switch {
	case !settled:
		return notAllowed("还有腿没有结局,等它有结局再决定")
	case held:
		return notAllowed("发放已经到账,不能退款;用 resume 让合同按已交付结案")
	}
	w.Stage, r.Status = stageOfficialRefund, RefundPending
	return nil
}

// planOfficialCloseAsIs 是人工对官方合同的 close-as-is:不再发任何腿,按腿的结局就地结案(jubaozhai-market.md §15.7.2)。
//
// 用在引擎收敛不下去、别的动作也走不通的官方合同上:
//   - 买家角色已换主或已删。引擎每一步都先核对原归属身份,对不上就一条腿都不发,官方合同又不改绑,resume / reissue 都走不通;
//   - 付款被渠道撤销而发放已经用掉,扣回腿怎么补发都扣不到。
//
// 只改阶段,不加腿、不向任何角色发东西或扣东西,所以不要求先改绑(roleChangeBlocker)。
//
// 结案成哪个终局只看事实(买家是否持有发放、付款是否有效),不由操作人选:
//   - 对得上(持有且付款有效,或不持有且付款已撤销):按正常终局结案(done / official_reversed),商城自动拿到 DELIVERED / REVERSED;
//   - 对不上:按核销终局结案(official_written_off)。交易不再给结论,商城的扣回人工单由人按事实核销。
//
// 拒绝的都是「事实还没定」或「有更合适的路」:
//   - 还有腿在途:它可能随后到账(settleLegOutcomes 已拒绝,这里再核一次);
//   - 有部分到账的腿:交易下不了结论,只能取证后和商城订单一起处理(与 planOfficialRefund 同一条界线);
//   - 付款没被修订过、买家也不持有:用 refund,商城会自动退回原款。这种订单在商城没有扣回人工单,核销之后商城那边
//     没有动作能结单,所以核销终局只会出现在修订过的付款上。
//
// 加了却从没发出的腿(人工补发之后、引擎发出之前合同又转了人工)没有动过任何资产,以后也不发了,标成被本动作取代。
func planOfficialCloseAsIs(r *tradepb.TradeCommerceRecord, w *tradepb.TradeCommerceWorkflow, result *ManualResult) error {
	if r.Kind != 1 {
		return notAllowed("close-as-is 只用于官方订单(这是 kind=%d):别的合同有托管,就地结案会把托管的资产留在合同里", r.Kind)
	}
	var issued, unissued []*tradepb.TradeCommerceLeg
	for _, l := range w.Legs {
		switch {
		case l.Outcome == partialOutcome:
			return notAllowed("腿 %s 部分到账过,交易下不了结论,只能取证后和商城订单一起处理", l.Role)
		case l.OpId == 0 && l.SupersededBy == "":
			unissued = append(unissued, l)
		default:
			issued = append(issued, l)
		}
	}
	held, settled := officialHeldBy(issued)
	entitled := !w.PaymentRevoked
	stage, status := stageOfficialWrittenOff, Cancelled
	switch {
	case !settled:
		return notAllowed("还有腿没有结局,等它有结局再决定")
	case held && entitled:
		stage, status = "done", Settled
	case !held && !entitled:
		stage, status = stageOfficialReversed, Cancelled
	case !held && w.PaymentRevision == 0:
		return notAllowed("付款没被修订过、发放也没到账:用 refund,由商城退回原款")
	}
	for _, l := range unissued {
		l.SupersededBy = string(ManualCloseAsIs)
		result.SupersededLegs = append(result.SupersededLegs, l.Role)
	}
	w.Stage, r.Status = stage, status
	return nil
}

// officialDeliveryState 是回给商城交付待办的结论;空串表示还没有结论。
// 付款撤销后不持有发放的合同:发过又扣回的仍报 DELIVERED(确实交付过),从没发过的报 VOIDED。
// 核销终局不给结论,报 MANUAL(stageOfficialWrittenOff)。
func officialDeliveryState(r *tradepb.TradeCommerceRecord, w *tradepb.TradeCommerceWorkflow) string {
	if w.Stage == stageOfficialWrittenOff {
		return "MANUAL"
	}
	switch r.Status {
	case Settled:
		return "DELIVERED"
	case RefundPending:
		return "REFUND_PENDING"
	case Manual:
		return "MANUAL"
	case Cancelled:
		if applied(currentLeg(w, officialCreditRole)) {
			return "DELIVERED"
		}
		return "VOIDED"
	}
	return ""
}

// officialReversalState 是回给商城扣回待办的结论;空串表示合同还没收敛到这个修订号。
// 修订号一变合同就回到收敛阶段(applyPaymentRevision),所以这里看到的终局一定是按当前修订号得出的。
// 核销终局的状态列也是 Cancelled,但买家持有的发放与付款结论对不上,不能报 REVERSED:和人工中一样报 MANUAL。
func officialReversalState(r *tradepb.TradeCommerceRecord, w *tradepb.TradeCommerceWorkflow) string {
	switch {
	case r.Status == Manual, w.Stage == stageOfficialWrittenOff:
		return "MANUAL"
	case r.Status == Settled && !w.PaymentRevoked:
		return "DELIVERED"
	case r.Status == Cancelled && w.PaymentRevoked:
		return "REVERSED"
	}
	return ""
}
