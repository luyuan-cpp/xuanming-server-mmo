package commerce

// manual_plan.go —— 人工处置的判定:纯函数,只看锁内读到的合同、腿的结局、两方归属与关联合同,不读库。
// 入口、锁与写见 manual.go;每类情形的处置与理由见 docs/design/jubaozhai-market.md §15.7、§15.7.1。
//
// 所有判定先把拒绝条件查完再改 r、w(拒绝时合同原样不动);改的只有合同行上的字段与还没发出的新腿。

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"google.golang.org/protobuf/proto"

	assetpb "proto/common/asset"
	dspb "proto/data_service"
	tradepb "proto/trade"
)

// partialOutcome 是 APPLIED_PARTIAL 记进腿上的结局值。只有 partial 动作会把它记进 workflow,而且同一步就处理掉
// (发放腿被缺口补发腿取代,扣款腿随整单退回结案),所以引擎的 finalCredits 不会看到没处理的部分发放腿。
const partialOutcome = uint32(tradepb.TradeAssetOpStatus_TRADE_ASSET_OP_STATUS_APPLIED_PARTIAL)

// manualContext 是 planManualAction 除合同本身之外要看的锁内事实。
type manualContext struct {
	req ManualRequest
	// changes:合同两方里已不可逆地不归原身份的(换主、删角)。
	changes []partyRoleChange
	// target:redirect 的目标角色,已核过没删、没被冻结、不在投票中。
	target *dspb.AccountRoleOwnership
	// lot、lotW:出价所属的拍品。拍品不存在时两个都是 nil;拍品的 workflow 解不开时 lot 不为 nil 而 lotW 为 nil。
	lot  *tradepb.TradeCommerceRecord
	lotW *tradepb.TradeCommerceWorkflow
	// bid、bidW、bidChanges:void-auction 联动的出价(腿的结局已补记)与它那一方的归属。
	bid        *tradepb.TradeCommerceRecord
	bidW       *tradepb.TradeCommerceWorkflow
	bidChanges []partyRoleChange
}

// planManualAction 按动作改合同(r、w 原地改),回结果。调用前腿的结局都已补记(settleLegOutcomes)。
func planManualAction(r *tradepb.TradeCommerceRecord, w *tradepb.TradeCommerceWorkflow, c manualContext) (ManualResult, error) {
	if r.Status != Manual || w.Stage != "manual" {
		return ManualResult{}, notAllowed("contract is not in manual state (status=%d stage=%q)", r.Status, w.Stage)
	}
	q := w.GetQuarantine()
	if q == nil || q.Stage == "" {
		return ManualResult{}, notAllowed("contract has no quarantine record; collect evidence and handle it by hand")
	}
	if err := roleChangeBlocker(r, c); err != nil {
		return ManualResult{}, err
	}
	result := ManualResult{Quarantine: proto.Clone(q).(*tradepb.TradeCommerceQuarantine)}
	var err error
	switch c.req.Action {
	case ManualResume:
		err = planResume(r, w, q)
	case ManualReissue:
		err = planReissue(r, w, q, &result)
	case ManualRefund:
		if r.Kind == 1 {
			// 官方合同没有托管可退:它的 refund 是判定不交付,由商城退回原款(official_reversal.go)。
			err = planOfficialRefund(r, w)
		} else {
			err = planRefund(r, w, c, nil, &result)
		}
	case ManualPartial:
		err = planPartial(r, w, q, c, &result)
	case ManualRedirect:
		err = planRedirect(r, w, q, c, &result)
	case ManualVoidAuction:
		err = planVoidAuction(r, w, c, &result)
	case ManualCloseAsIs:
		err = planOfficialCloseAsIs(r, w, &result)
	default:
		err = notAllowed("unknown action %q", c.req.Action)
	}
	if err != nil {
		return ManualResult{}, err
	}
	if len(result.NewLegs) > maxNewLegsPerStep {
		return ManualResult{}, notAllowed("plan would create %d legs, exceeding the engine per-step limit %d", len(result.NewLegs), maxNewLegsPerStep)
	}
	result.Stage, result.Status = w.Stage, r.Status
	return result, nil
}

// roleChangeBlocker 是「合同有一方已不可逆地不归原身份(换主、删角)」时对动作的限制;没有这样的一方时回 nil。
//
// 引擎的每一步推进都先按合同里的原归属身份核对两方(checkContractIdentities),对不上就一条腿都不发,所以回到原阶段、
// 加腿的处置都要先把这一方改绑(redirect)。官方合同是例外:它不改绑(planRedirect),而它有两个不加腿、不向任何角色
// 发东西或扣东西的动作,不受换主限制 —— refund 只把合同改到 official_refund,钱由商城退回下单的账号(planOfficialRefund);
// close-as-is 按腿的结局就地结案(planOfficialCloseAsIs)。
func roleChangeBlocker(r *tradepb.TradeCommerceRecord, c manualContext) error {
	switch {
	case len(c.changes) == 0, c.req.Action == ManualRedirect:
		return nil
	case r.Kind == 1 && (c.req.Action == ManualRefund || c.req.Action == ManualCloseAsIs):
		return nil
	case r.Kind == 1:
		return notAllowed("buyer role no longer belongs to the original identity (%s) and official contracts are not redirected: use refund when the payment is valid and the credit never arrived, otherwise close it in place with close-as-is", describeRoleChanges(c.changes))
	}
	return notAllowed("participant no longer belongs to the original identity (%s), redirect it first", describeRoleChanges(c.changes))
}

// planResume 回到转人工之前的阶段,由引擎重新判定。
func planResume(r *tradepb.TradeCommerceRecord, w *tradepb.TradeCommerceWorkflow, q *tradepb.TradeCommerceQuarantine) error {
	if reissuable(q) {
		return notAllowed("credit never arrived and re-evaluation would quarantine it again, use reissue or refund")
	}
	w.Stage, r.Status = q.Stage, q.Status
	return nil
}

// planReissue 给没到账的最终发放腿(以及官方订单付款修订后没到账的扣回/补发腿)各重发一条:原样的资产、原样的收件人,
// 原腿标被它取代;回到原阶段,原阶段的判定(finalCredits / officialHeld)只看没被取代的腿。
func planReissue(r *tradepb.TradeCommerceRecord, w *tradepb.TradeCommerceWorkflow, q *tradepb.TradeCommerceQuarantine, result *ManualResult) error {
	if !reissuable(q) {
		return notAllowed("reissue only handles contracts whose credit or payment-revision reversal never arrived (reason %s, original stage %s)", q.Reason, q.Stage)
	}
	var failed []*tradepb.TradeCommerceLeg
	if q.GetReason() == manualReasonPaymentReversal {
		failed = failedOfficialReversalLegs(w)
	} else {
		failed = failedCredits(w)
	}
	if len(failed) == 0 {
		return notAllowed("no credit or reversal leg failed to arrive")
	}
	for _, l := range failed {
		role := reissueRole(w, l.Role)
		l.SupersededBy = role
		if q.GetReason() == manualReasonPaymentReversal {
			addLeg(w, role, l.PlayerId, l.Stream, proto.Clone(l.Bundle).(*assetpb.AssetBundle))
		} else {
			addEscrowLeg(w, role, l.PlayerId, l.EscrowOwnerId, proto.Clone(l.Bundle).(*assetpb.AssetBundle))
		}
		result.NewLegs = append(result.NewLegs, role)
		result.SupersededLegs = append(result.SupersededLegs, l.Role)
	}
	w.Stage, r.Status = q.Stage, q.Status
	return nil
}

// reissuable 报告转人工的原因是不是「可重发腿」:最终发放腿(deliver / return 阶段)、求购单没退到账的书(wanted_fill)、
// 人民币寄售退回腿,或官方订单付款修订扣回/补发腿。
// 补发之后回到原阶段,原阶段的判定沿 currentLeg / officialHeld 找到新腿。
func reissuable(q *tradepb.TradeCommerceQuarantine) bool {
	switch q.GetReason() {
	case manualReasonFinalCredit:
		switch q.GetStage() {
		case "deliver", "return", "rmb_delivery", stageWantedFill:
			return true
		}
		return false
	case manualReasonRmbReturn:
		return true
	case manualReasonPaymentReversal:
		return q.GetStage() == stageOfficialDeliver
	}
	return false
}

// failedOfficialReversalLegs 是官方合同上没到账、也没被取代的扣回腿(Stream=3)或补发腿(Stream=4)。
func failedOfficialReversalLegs(w *tradepb.TradeCommerceWorkflow) []*tradepb.TradeCommerceLeg {
	var out []*tradepb.TradeCommerceLeg
	for _, l := range w.Legs {
		if l.SupersededBy != "" || !done(l) || applied(l) || l.Outcome == partialOutcome {
			continue
		}
		if l.Stream == 4 || (l.Stream == 3 && isOfficialReverseLeg(l.Role)) {
			out = append(out, l)
		}
	}
	return out
}

// failedCredits 是没到账、也没被取代的发放腿。部分发放的腿不在其中:它有一部分已到账,只能按缺口补(partial)。
func failedCredits(w *tradepb.TradeCommerceWorkflow) []*tradepb.TradeCommerceLeg {
	var out []*tradepb.TradeCommerceLeg
	for _, l := range w.Legs {
		if l.Stream == 4 && l.SupersededBy == "" && done(l) && !applied(l) && l.Outcome != partialOutcome {
			out = append(out, l)
		}
	}
	return out
}

// reissueRole 是补发腿的名字:原名加 "#2",已经是补发腿的序号加一,跳过已有的名字。
// 名字在合同里唯一,addLeg 按名字只建一次;退回腿补发之后仍按退回记(leg_tx_type.go 按 "#" 之前的部分认)。
func reissueRole(w *tradepb.TradeCommerceWorkflow, role string) string {
	base, n := role, 1
	if i := strings.LastIndex(role, "#"); i >= 0 {
		if k, err := strconv.Atoi(role[i+1:]); err == nil && k >= 2 {
			base, n = role[:i], k
		}
	}
	for k := n + 1; ; k++ {
		candidate := base + "#" + strconv.Itoa(k)
		if leg(w, candidate) == nil {
			return candidate
		}
	}
}

// ── refund ──────────────────────────────────────────────────────

// refundLegRole 是整单退回给一条扣出腿加的退回腿的名字。leg_tx_type.go 的 isReturnLeg 按 "/refund" 后缀认退回腿。
func refundLegRole(debitRole string) string { return debitRole + "/refund" }

// isRefundLeg 报告一条腿是不是整单退回加的(或它的补发)。
func isRefundLeg(role string) bool {
	base, _, _ := strings.Cut(role, "#")
	return strings.HasSuffix(base, "/refund")
}

// plannedLeg 是一条要新建的退回腿:发给 player,付出的是 owner 托管的资产(escrow_owner_id)。
type plannedLeg struct {
	role   string
	player uint64
	owner  uint64
	bundle *assetpb.AssetBundle
}

// refundRecipient 是整单退回时一条扣出腿的退款收件人:合同上这一方现在的角色。人工改绑之后它是目标角色
// (改绑等于这一方整体换成目标角色,此后该收的发给它,§15.7.1 第 1 类),不是扣出时那个已经换主或删掉的角色:
// 发给后者,资产就落到别的账号手里,而 advance 只核当前两方的归属,拦不住(2026-11-20 独立评审)。
// 托管者仍记扣出时的角色,所以改绑之后的这笔退款按成交所得判、照常过获取封禁(legTxType)。
func refundRecipient(r *tradepb.TradeCommerceRecord, debit *tradepb.TradeCommerceLeg) uint64 {
	party := r.GetSellerPlayerId() // seller_debit、bid_debit(出价合同的出价人记在 SellerPlayerId)
	if strings.HasPrefix(debit.GetRole(), "buyer_debit") {
		party = r.GetBuyerPlayerId() // buyer_debit、寄售的 buyer_debit_<数量>_<请求>
	}
	if party == 0 {
		return debit.GetPlayerId()
	}
	return party
}

// planRefund 整单退回:每条已扣进托管的腿各退一条给扣出它的人,没到账的发放腿标被退回取代,stage 改 return,按取消结案。
// taken 是 partial 认定的部分扣出腿实际扣到的部分;整单退回本身传 nil。
func planRefund(r *tradepb.TradeCommerceRecord, w *tradepb.TradeCommerceWorkflow, c manualContext, taken map[string]*assetpb.AssetBundle, result *ManualResult) error {
	if err := refundBlockers(r, w, c); err != nil {
		return err
	}
	returns, err := refundReturns(r, w, taken)
	if err != nil {
		return err
	}
	applyRefund(r, w, returns, result)
	return nil
}

// refundBlockers 是整单退回的前置条件。不满足时说明退回会和别处的资产记账冲突,要换动作或人工判定。
func refundBlockers(r *tradepb.TradeCommerceRecord, w *tradepb.TradeCommerceWorkflow, c manualContext) error {
	switch r.Kind {
	case 1:
		// 官方合同的 refund 不走托管退回(planManualAction 分给 planOfficialRefund);别的路径走到这里一律拒绝。
		return notAllowed("official contracts have no escrow to return; the RMB payment is refunded through the mall order")
	case 6:
		return notAllowed("RMB consignment has its own return flow")
	case BidKind:
		// 被拍品引用的出价,冻结款归拍品结算(结拍时铸给卖家的货款就是它);没被引用的只属于出价人自己。
		// 转人工的出价不会再被拍品接受(acceptBid 只接 bid_ready),所以「不引用」确认之后不会再变。
		switch {
		case c.lot == nil:
		case c.lotW == nil:
			return notAllowed("workflow of auction lot %d cannot be decoded, so it is unknown whether the lot references this bid", c.lot.CommerceId)
		case c.lotW.WinningBidId == r.CommerceId:
			return notAllowed("auction lot %d references this bid and its frozen funds settle with the lot: use resume if the lot is closed, void-auction if the lot is in manual", c.lot.CommerceId)
		}
	case 4:
		switch {
		case r.Side == 0:
			return notAllowed("a matched child contract takes its assets from two parent orders and cannot be returned on its own; use reissue or partial for what never arrived")
		case r.FilledQuantity > r.Quantity:
			return notAllowed("market order filled quantity %d exceeds total quantity %d, the data contradicts itself; collect evidence and handle it by hand", r.FilledQuantity, r.Quantity)
		case r.FilledQuantity > 0 && r.FilledQuantity == r.Quantity:
			return notAllowed("market order is fully filled and the escrow has nothing left to return; use resume and let the matched child contracts finish")
		}
	case 5:
		if w.HighestBidder != 0 {
			return notAllowed("auction lot already has a bid and the escrow and bid contracts reference each other, use void-auction")
		}
	}
	return refundCommon(w)
}

// refundCommon 是整单退回与作废拍卖共用的前置:没有发放到账、没有部分到账过、没有整单退回过。
// 已经整单退回过的合同再退一次,旧写法会把没到账的退回腿标「被退回取代」,再按同名加退回腿时因名字已存在什么也没加上,
// 合同按「没有发放腿」直接结案,托管再也不退(2026-11-11 修)。退回没到账用 reissue。
// 部分到账过的发放腿(已被缺口补发取代)说明有一部分已经交出,整单退回会按托管原样把它再退一遍;缺口没到账用 reissue。
// 先买家、后卖家之后「买家那份部分到账、补发又被拒」时卖家所得还压着、没到账,不拦这一条就能整单退回(数据覆写审计 r2-trade#1 评审)。
func refundCommon(w *tradepb.TradeCommerceWorkflow) error {
	for _, l := range w.Legs {
		if l.Stream == 4 && l.Outcome == partialOutcome {
			return notAllowed("credit leg %s was partially credited, the order cannot be returned in full; use reissue if the shortfall never arrived", l.Role)
		}
		if l.Stream != 4 || l.SupersededBy != "" {
			continue
		}
		if applied(l) {
			return notAllowed("credit leg %s already arrived, the order cannot be returned in full; use reissue for what never arrived", l.Role)
		}
		if isRefundLeg(l.Role) {
			return notAllowed("contract was already returned in full (leg %s); use reissue if the return never arrived", l.Role)
		}
	}
	return nil
}

// refundReturns 算整单退回要加的腿:每条已扣出的托管各退一条给扣出它的人。市场单只退剩余部分(marketRemainder,
// 已成交的部分归成交子单);部分扣出的腿退 taken 里给的实际扣到的部分。先全部算完再改合同,有一条转不动就一条都不加。
func refundReturns(r *tradepb.TradeCommerceRecord, w *tradepb.TradeCommerceWorkflow, taken map[string]*assetpb.AssetBundle) ([]plannedLeg, error) {
	var out []plannedLeg
	for _, l := range w.Legs {
		if l.Stream != 3 || l.SupersededBy != "" {
			continue
		}
		var b *assetpb.AssetBundle
		switch {
		case applied(l):
			var err error
			if b, err = Transfer(l.Bundle, l.Snapshot); err != nil {
				return nil, notAllowed("leg %s was debited but its escrowed original cannot be transferred, reissue it by hand from player_snapshot: %v", l.Role, err)
			}
			if r.Kind == 4 && r.Side != 0 && l.Role == "seller_debit" {
				if b, err = marketRemainder(r); err != nil {
					return nil, notAllowed("%v", err)
				}
			}
		case l.Outcome == partialOutcome:
			if b = taken[l.Role]; b == nil {
				return nil, notAllowed("leg %s was partially debited, give its shortfall with partial", l.Role)
			}
		default:
			continue // 没扣到,资产还在玩家身上
		}
		if emptyBundle(b) {
			continue
		}
		out = append(out, plannedLeg{role: refundLegRole(l.Role), player: refundRecipient(r, l), owner: l.PlayerId, bundle: b})
	}
	return out, nil
}

// applyRefund 把算好的退回加进合同。没到账的发放腿,和先买家、后卖家压着、从没发出的卖家所得,都标被退回取代:
// 卖家所得的钱随整单退回还给买家,它不能再发;不标的话 finalCredits 一直等它,合同停在 return 每轮空转(delivery_order.go)。
func applyRefund(r *tradepb.TradeCommerceRecord, w *tradepb.TradeCommerceWorkflow, returns []plannedLeg, result *ManualResult) {
	for _, l := range failedCredits(w) {
		l.SupersededBy = string(ManualRefund)
		result.SupersededLegs = append(result.SupersededLegs, l.Role)
	}
	for _, l := range w.Legs {
		if l.Stream == 4 && l.SupersededBy == "" && l.OpId == 0 && isSellerProceeds(l) {
			l.SupersededBy = string(ManualRefund)
			result.SupersededLegs = append(result.SupersededLegs, l.Role)
		}
	}
	for _, p := range returns {
		addEscrowLeg(w, p.role, p.player, p.owner, p.bundle)
		result.NewLegs = append(result.NewLegs, p.role)
	}
	w.Stage, r.Status = "return", CancelPending
}

// ── partial ─────────────────────────────────────────────────────

// planPartial 按人认定的缺口处理部分发放 / 部分扣出的腿(§15.7.1 第 2 类)。一次要给出这张合同全部部分发放的腿:
// 漏掉的那条会被引擎当成没到账,再按全量补发就会把已到账的部分发两遍。
//   - 发放腿:补发一条只含缺口的新腿给原收件人,原腿记部分发放并标被它取代,回到转人工之前的阶段;
//   - 托管扣款腿:交易没有托管齐,按整单退回结案,这条腿只退实际扣到的部分。
func planPartial(r *tradepb.TradeCommerceRecord, w *tradepb.TradeCommerceWorkflow, q *tradepb.TradeCommerceQuarantine, c manualContext, result *ManualResult) error {
	if r.Kind == 1 {
		return notAllowed("partial credit of an official mall order must be handled together with the mall order, not here")
	}
	type shortfall struct {
		leg     *tradepb.TradeCommerceLeg
		missing *assetpb.AssetBundle
	}
	var credits []shortfall
	taken := map[string]*assetpb.AssetBundle{}
	named := make(map[string]bool, len(c.req.Parts))
	var parts []*tradepb.TradeCommercePartialPart
	for _, part := range c.req.Parts {
		l := leg(w, part.Leg)
		switch {
		case l == nil:
			return notAllowed("contract has no leg %s", part.Leg)
		case l.SupersededBy != "":
			return notAllowed("leg %s is superseded by %s", l.Role, l.SupersededBy)
		case l.Outcome != partialOutcome:
			return notAllowed("leg %s is not partially applied (outcome %d)", l.Role, l.Outcome)
		}
		named[l.Role] = true
		if l.Stream == 4 {
			missing, err := creditShortfall(l.Bundle, part.Missing)
			if err != nil {
				return notAllowed("leg %s: %v", l.Role, err)
			}
			credits = append(credits, shortfall{leg: l, missing: missing})
			parts = append(parts, &tradepb.TradeCommercePartialPart{Leg: l.Role, Missing: missing})
			continue
		}
		got, missing, err := debitTaken(l.Bundle, part.Missing)
		if err != nil {
			return notAllowed("leg %s: %v", l.Role, err)
		}
		taken[l.Role] = got
		parts = append(parts, &tradepb.TradeCommercePartialPart{Leg: l.Role, Missing: missing})
	}
	for _, l := range w.Legs {
		if l.SupersededBy == "" && l.Outcome == partialOutcome && !named[l.Role] {
			return notAllowed("leg %s is also partially applied, give its shortfall in the same partial", l.Role)
		}
	}
	if len(credits) > 0 && len(taken) > 0 {
		return notAllowed("credit legs and escrow debit legs cannot be mixed in one partial")
	}
	if r.Kind == 6 && len(taken) > 0 {
		// 人民币寄售只放开交付腿的缺口补发(jubaozhai-market.md §16.1):托管没扣齐要退,钱在商城,得和商城订单一起处理。
		return notAllowed("partial escrow debit of an RMB consignment must be handled together with the mall order, not here")
	}
	if len(taken) > 0 {
		if err := planRefund(r, w, c, taken, result); err != nil {
			return err
		}
		result.PartialParts = parts
		return nil
	}
	for _, s := range credits {
		role := reissueRole(w, s.leg.Role)
		s.leg.SupersededBy = role
		addEscrowLeg(w, role, s.leg.PlayerId, s.leg.EscrowOwnerId, s.missing)
		result.NewLegs = append(result.NewLegs, role)
		result.SupersededLegs = append(result.SupersededLegs, s.leg.Role)
	}
	result.PartialParts = parts
	w.Stage, r.Status = q.Stage, q.Status
	return nil
}

// assetUnit 是缺口校验里的一件资产:实例(按 guid)、宝宝、一条货币(按类型)。
type assetUnit struct {
	kind string // "instance" / "pet" / "currency"
	id   uint64
}

func (u assetUnit) String() string {
	if u.kind == "pet" {
		return "pet"
	}
	return u.kind + ":" + strconv.FormatUint(u.id, 10)
}

func missingUnits(m PartialMissing) map[assetUnit]bool {
	units := make(map[assetUnit]bool, len(m.Instances)+len(m.Currencies)+1)
	for _, id := range m.Instances {
		units[assetUnit{"instance", id}] = true
	}
	if m.Pet {
		units[assetUnit{"pet", 0}] = true
	}
	for _, t := range m.Currencies {
		units[assetUnit{"currency", uint64(t)}] = true
	}
	return units
}

// creditShortfall 校验发放腿的缺口,回缺口那部分资产(原样的实例原件、整条货币)。
//
// scene 的发放顺序固定(资产通道 §4.33,asset_op_system.cpp 的 Credit 应用):按数量的物品整批(失败就零改动)→
// 实例逐件 → 宝宝 → 货币逐条,有改动之后再失败才记部分发放,失败之后的都不做。所以缺口只能是
// 「实例(按包内顺序)、宝宝、货币(按包内顺序)」上的一个后缀,按数量的物品不会缺。不符合这个形状的缺口一律拒绝:
// 那说明证据读错了,照它补就会把已到账的再发一遍。
func creditShortfall(b *assetpb.AssetBundle, m PartialMissing) (*assetpb.AssetBundle, error) {
	if m.empty() {
		return nil, errors.New("shortfall is empty")
	}
	if len(b.GetItemUuids()) > 0 || b.GetPetId() != 0 {
		return nil, errors.New("credit leg carries debit-only selection fields, the data is wrong; collect evidence and fix it by hand")
	}
	var order []assetUnit
	for _, it := range b.GetItemInstances() {
		order = append(order, assetUnit{"instance", it.GetItemUuid()})
	}
	if b.GetPetInstance() != nil {
		order = append(order, assetUnit{"pet", 0})
	}
	for _, cur := range b.GetCurrencies() {
		order = append(order, assetUnit{"currency", uint64(cur.GetCurrencyType())})
	}
	positions := make(map[assetUnit]int, len(order))
	for i, u := range order {
		if _, dup := positions[u]; dup {
			return nil, fmt.Errorf("bundle has more than one %s, the shortfall is ambiguous; collect evidence and fix it by hand", u)
		}
		positions[u] = i
	}
	missing := missingUnits(m)
	first := len(order)
	for u := range missing {
		i, ok := positions[u]
		if !ok {
			return nil, fmt.Errorf("bundle has no %s", u)
		}
		first = min(first, i)
	}
	for i := first; i < len(order); i++ {
		if !missing[order[i]] {
			return nil, fmt.Errorf("shortfall does not follow the scene credit order: %s was not credited but %s after it counts as credited (asset channel §4.33)", order[first], order[i])
		}
	}
	if first == 0 && len(b.GetItems()) == 0 {
		return nil, errors.New("shortfall covers the whole leg: nothing was credited, so this is not a partial credit; use reissue")
	}
	out := &assetpb.AssetBundle{}
	for _, it := range b.GetItemInstances() {
		if missing[assetUnit{"instance", it.GetItemUuid()}] {
			out.ItemInstances = append(out.ItemInstances, proto.Clone(it).(*assetpb.AssetItemInstance))
		}
	}
	if missing[assetUnit{"pet", 0}] {
		out.PetInstance = proto.Clone(b.GetPetInstance()).(*assetpb.AssetPetInstance)
	}
	for _, cur := range b.GetCurrencies() {
		if missing[assetUnit{"currency", uint64(cur.GetCurrencyType())}] {
			out.Currencies = append(out.Currencies, proto.Clone(cur).(*assetpb.CurrencyAmount))
		}
	}
	return out, nil
}

// debitTaken 校验托管扣款腿的缺口(没扣到的部分),回实际扣到的部分(给退回用)和缺口(给留痕)。
//
// scene 的扣款顺序(asset_op_system.cpp 的 ApplyDebit):按数量的物品(整批,失败就零改动)→ 按 guid 的实例 → 宝宝 →
// 货币逐条,前一步失败后面都不做;可预知的失败都在扣之前复核,只有提交阶段内部不变量损坏才会部分扣出。所以:
//   - 有实例没扣到时,宝宝和全部货币也都没扣到;宝宝没扣到时,全部货币也没扣到;货币缺的是后缀;按数量的物品不会缺;
//   - 部分扣出的托管原件不进 escrow_snapshot(只有 APPLIED 才写),扣到的部分里有实例或宝宝就退不了,回错误,
//     要按 player_snapshot 人工补发。
func debitTaken(b *assetpb.AssetBundle, m PartialMissing) (taken, missing *assetpb.AssetBundle, err error) {
	if m.empty() {
		return nil, nil, errors.New("shortfall is empty")
	}
	selected := make(map[uint64]bool, len(b.GetItemUuids()))
	for _, id := range b.GetItemUuids() {
		selected[id] = true
	}
	for _, id := range m.Instances {
		if !selected[id] {
			return nil, nil, fmt.Errorf("bundle has no instance %d", id)
		}
	}
	if m.Pet && b.GetPetId() == 0 {
		return nil, nil, errors.New("bundle has no pet")
	}
	positions := make(map[uint32]int, len(b.GetCurrencies()))
	for i, cur := range b.GetCurrencies() {
		if _, dup := positions[cur.GetCurrencyType()]; dup {
			return nil, nil, fmt.Errorf("bundle has more than one entry for currency %d, the shortfall is ambiguous; collect evidence and fix it by hand", cur.GetCurrencyType())
		}
		positions[cur.GetCurrencyType()] = i
	}
	missingCurrency := make(map[uint32]bool, len(m.Currencies))
	firstCurrency := len(b.GetCurrencies())
	for _, t := range m.Currencies {
		i, ok := positions[t]
		if !ok {
			return nil, nil, fmt.Errorf("bundle has no currency %d", t)
		}
		missingCurrency[t] = true
		firstCurrency = min(firstCurrency, i)
	}
	allCurrencyMissing := len(m.Currencies) == len(b.GetCurrencies())
	switch {
	case len(m.Currencies) > 0 && len(m.Currencies) != len(b.GetCurrencies())-firstCurrency:
		return nil, nil, errors.New("shortfall does not follow the scene debit order: missing currencies must be the last entries of the bundle")
	case len(m.Instances) > 0 && (b.GetPetId() != 0 && !m.Pet || !allCurrencyMissing):
		return nil, nil, errors.New("shortfall does not follow the scene debit order: when an instance was not debited, the pet and all currencies are not debited either")
	case m.Pet && !allCurrencyMissing:
		return nil, nil, errors.New("shortfall does not follow the scene debit order: when the pet was not debited, no currency is debited either")
	case len(m.Instances) < len(b.GetItemUuids()) || b.GetPetId() != 0 && !m.Pet:
		return nil, nil, errors.New("the debited part includes an instance or a pet: a partial debit keeps no escrowed original and cannot be returned; reissue it by hand from player_snapshot")
	}
	taken = &assetpb.AssetBundle{}
	for _, item := range b.GetItems() {
		taken.Items = append(taken.Items, proto.Clone(item).(*assetpb.ItemGrant))
	}
	missing = &assetpb.AssetBundle{ItemUuids: append([]uint64(nil), m.Instances...)}
	if m.Pet {
		missing.PetId = b.GetPetId()
	}
	for _, cur := range b.GetCurrencies() {
		if missingCurrency[cur.GetCurrencyType()] {
			missing.Currencies = append(missing.Currencies, proto.Clone(cur).(*assetpb.CurrencyAmount))
		} else {
			taken.Currencies = append(taken.Currencies, proto.Clone(cur).(*assetpb.CurrencyAmount))
		}
	}
	if emptyBundle(taken) {
		return nil, nil, errors.New("shortfall covers the whole leg: nothing was debited, so this is not a partial debit")
	}
	return taken, missing, nil
}

// ── redirect ────────────────────────────────────────────────────

// planRedirect 把已换主或已删的一方改绑到原账号名下的另一名角色(也可以是被原账号买回的同一名角色,§15.7.1 第 1 类)。
// 改绑等于「合同上这一方整体换成目标角色」:此后该付的从它扣,该收的发给它;已经发生的不动。
//   - 合同上这一方的 player_id 换成目标角色,原身份换成「原账号 + 目标角色现在的修订号」;拍品的买方同时改最高出价人;
//   - 这一方还没发出的腿原地改投(没有资产动过);发往原角色、没到账的发放腿由发往目标角色的补发腿取代;
//   - 已到账的发放腿、已扣出的托管不动,以后的退回、交付按合同上的新一方发;
//   - 回到转人工之前的阶段;另一方也已不归原身份时保持人工,等它也改绑。
func planRedirect(r *tradepb.TradeCommerceRecord, w *tradepb.TradeCommerceWorkflow, q *tradepb.TradeCommerceQuarantine, c manualContext, result *ManualResult) error {
	if r.Kind == 1 || r.Kind == 6 {
		return notAllowed("official mall and RMB consignment contracts are not redirected: their ownership checks live in the mall order and role transfer flows")
	}
	var p *contractParty
	parties := contractParties(r, w)
	for i := range parties {
		if parties[i].name == c.req.Party {
			p = &parties[i]
		}
	}
	switch {
	case p == nil:
		return notAllowed("contract has no %s party", c.req.Party)
	case p.identity == nil:
		return notAllowed("contract is missing the original ownership identity of %s; collect evidence and fix the data by hand", p.name)
	}
	var change *partyRoleChange
	for i := range c.changes {
		if c.changes[i].party == p.name {
			change = &c.changes[i]
		}
	}
	switch {
	case change == nil:
		return notAllowed("%s role %d still belongs to the original identity (or the replica cannot tell), it cannot be redirected", p.name, p.player)
	case c.target == nil:
		return notAllowed("cannot read the ownership of target role %d", c.req.To)
	case c.target.GetAccount() != p.identity.GetAccount():
		return notAllowed("target role %d does not belong to this party's original account", c.req.To)
	}
	for _, other := range parties {
		if other.name != p.name && other.player == c.req.To {
			return notAllowed("target role %d is the other party of the contract", c.req.To)
		}
	}
	after := &tradepb.TradeRoleIdentity{Account: p.identity.GetAccount(), OwnerRevision: c.target.GetOwnerRevision()}
	result.Party, result.FromPlayer, result.ToPlayer = p.name, p.player, c.req.To
	result.IdentityBefore = proto.Clone(p.identity).(*tradepb.TradeRoleIdentity)
	result.IdentityAfter = after
	switch p.name {
	case partySeller:
		r.SellerPlayerId, w.SellerIdentity = c.req.To, after
	case partyBuyer:
		r.BuyerPlayerId, w.BuyerIdentity = c.req.To, after
		if r.Kind == 5 && w.HighestBidder == p.player {
			w.HighestBidder = c.req.To // 拍品的买方就是最高出价人:结拍时拍品发给它
		}
	}
	if c.req.To != p.player {
		for _, l := range append([]*tradepb.TradeCommerceLeg(nil), w.Legs...) {
			if l.SupersededBy != "" || l.PlayerId != p.player {
				continue
			}
			switch {
			case l.OpId == 0:
				l.PlayerId = c.req.To // 只换收件人,escrow_owner_id 不变
				result.RetargetedLegs = append(result.RetargetedLegs, l.Role)
			case l.Stream == 4 && done(l) && !applied(l) && l.Outcome != partialOutcome:
				// 托管者照抄:收件人换成目标角色,付出的仍是原来那个角色托管的资产,退回腿因此按成交所得判(legTxType)。
				role := reissueRole(w, l.Role)
				l.SupersededBy = role
				addEscrowLeg(w, role, c.req.To, l.EscrowOwnerId, proto.Clone(l.Bundle).(*assetpb.AssetBundle))
				result.NewLegs = append(result.NewLegs, role)
				result.SupersededLegs = append(result.SupersededLegs, l.Role)
			}
		}
	}
	if len(c.changes) > 1 {
		return nil // 另一方也已不归原身份:合同保持人工,等它也改绑之后再回到原阶段
	}
	w.Stage, r.Status = q.Stage, q.Status
	return nil
}

// ── void-auction ────────────────────────────────────────────────

// planVoidAuction 作废有出价、成交不了的拍卖(§15.7.1 第 3 类):拍品的托管退回卖家、按取消结案;它引用的出价改成
// bid_refund(与被超价同一条路),由引擎退回冻结款。两张合同是一笔交易的两半,要么一起成交、要么一起退回。
func planVoidAuction(r *tradepb.TradeCommerceRecord, w *tradepb.TradeCommerceWorkflow, c manualContext, result *ManualResult) error {
	if r.Kind != 5 {
		return notAllowed("void-auction only applies to auction lots (this is kind=%d)", r.Kind)
	}
	if w.HighestBidder == 0 || w.WinningBidId == 0 {
		return notAllowed("auction lot has no bid, use refund")
	}
	bid, bw := c.bid, c.bidW
	switch {
	case bid == nil || bw == nil:
		return notAllowed("cannot read bid %d referenced by the auction lot", w.WinningBidId)
	case w.WinningBidId != bid.CommerceId:
		return notAllowed("auction lot references bid %d, not %d", w.WinningBidId, bid.CommerceId)
	case bid.Kind != BidKind || bid.ParentId != r.CommerceId:
		return notAllowed("contract %d is not a bid on this auction lot", bid.CommerceId)
	case len(c.bidChanges) > 0:
		return notAllowed("bidder no longer belongs to the original identity (%s), redirect the bid first", describeRoleChanges(c.bidChanges))
	}
	held := bw.Stage == "bid_held" || bid.Status == Manual && bw.Stage == "manual" && bw.GetQuarantine().GetStage() == "bid_held"
	if !held {
		return notAllowed("bid %d is not in bid_held (stage=%q), the auction lot and its reference disagree; collect evidence and handle it by hand", bid.CommerceId, bw.Stage)
	}
	if !applied(leg(bw, "bid_debit")) {
		return notAllowed("frozen funds of bid %d were not debited", bid.CommerceId)
	}
	for _, l := range bw.Legs {
		if l.Stream == 4 && l.SupersededBy == "" && done(l) {
			return notAllowed("bid %d already has credit leg %s, which contradicts bid_held", bid.CommerceId, l.Role)
		}
	}
	if err := refundCommon(w); err != nil {
		return err
	}
	debit := leg(w, "seller_debit")
	if !applied(debit) {
		return notAllowed("auction lot escrow was not debited, which contradicts the existing bid")
	}
	back, err := Transfer(debit.Bundle, debit.Snapshot)
	if err != nil {
		return notAllowed("escrowed original of the auction lot cannot be transferred, reissue it by hand from player_snapshot: %v", err)
	}
	applyRefund(r, w, []plannedLeg{{role: refundLegRole(debit.Role), player: refundRecipient(r, debit), owner: debit.PlayerId, bundle: back}}, result)
	var bidQuarantine *tradepb.TradeCommerceQuarantine
	if q := bw.GetQuarantine(); q != nil && bid.Status == Manual {
		bidQuarantine = proto.Clone(q).(*tradepb.TradeCommerceQuarantine)
	}
	bw.Stage, bid.Status = "bid_refund", CancelPending
	result.LinkedID = bid.CommerceId
	result.Linked = &ManualResult{Quarantine: bidQuarantine, Stage: bw.Stage, Status: bid.Status}
	return nil
}
