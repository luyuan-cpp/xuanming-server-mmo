package logic

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	cgpb "proto/content_guard"
	dspb "proto/data_service"
	tradepb "proto/trade"
	"shared/contentguard"
	"shared/roleidentity"
	"trade/internal/commerce"
	"trade/internal/constants"
	"trade/internal/data"
	"trade/internal/session"

	"github.com/zeromicro/go-zero/core/logx"
)

// RmbIdentityResolver 用 ctx 里 gate 签名的验签原件核角色目录;第二个参数是要核的目标角色(0 = 本角色)。
type RmbIdentityResolver interface {
	Resolve(context.Context, uint64) (*dspb.AccountRoleOwnership, error)
}

func (l *JubaozhaiLogic) actorIdentity() (*dspb.AccountRoleOwnership, error) {
	if l.deps.RmbIdentity == nil {
		return nil, errors.New("original login session account authority is not wired")
	}
	return l.deps.RmbIdentity.Resolve(l.ctx, 0)
}

func (l *JubaozhaiLogic) rmbIdentity(target uint64) (*dspb.AccountRoleOwnership, error) {
	if l.deps.Rmb == nil || l.deps.Mall == nil || l.deps.RmbIdentity == nil {
		return nil, errors.New("RMB consignment dependencies are not enabled")
	}
	if _, ok := session.ClientPlayerID(l.ctx); !ok {
		return nil, commerce.ErrInvalid
	}
	actor, err := l.deps.RmbIdentity.Resolve(l.ctx, 0)
	if err != nil {
		return nil, err
	}
	l.ctx, err = roleidentity.Capture(l.ctx, actor)
	if err != nil {
		return nil, err
	}
	if target == 0 || target == actor.Role.PlayerId {
		return actor, nil
	}
	return l.deps.RmbIdentity.Resolve(l.ctx, target)
}
func (l *JubaozhaiLogic) CreateRmbConsignment(in *tradepb.CreateRmbConsignmentRequest) (*tradepb.RmbConsignmentResponse, error) {
	l, cancel := l.withRequestBudget()
	defer cancel()
	out := &tradepb.RmbConsignmentResponse{ServerNowMs: nowMillis(l.deps.Now)}
	owned, err := l.rmbIdentity(in.GetCharacterPlayerId())
	if err != nil {
		out.ErrorMessage = tipOf(commerceCode(err))
		return out, nil
	}
	if in == nil || !utf8.ValidString(in.GetTitle()) || strings.TrimSpace(in.GetTitle()) == "" {
		out.ErrorMessage = tipOf(constants.ErrInvalidParameter)
		return out, nil
	}
	if rejectTip := l.checkTradeTitle(owned.Role.PlayerId, in.GetTitle()); rejectTip != 0 {
		out.ErrorMessage = tipOf(rejectTip)
		return out, nil
	}
	zone, err := l.deps.HomeZones.HomeZone(l.ctx, owned.Role.PlayerId)
	if err != nil || zone == 0 {
		out.ErrorMessage = tipOf(constants.ErrServiceUnavailable)
		return out, nil
	}
	if err := l.recordSellerEnvironment(l.ctx, owned, false); err != nil {
		out.ErrorMessage = tipOf(commerceCode(err)) // 登记不上就不建单,同 sellerCall
		return out, nil
	}
	r, err := l.deps.Rmb.Create(l.ctx, owned.Account, owned.Role.PlayerId, owned.OwnerRevision, zone, in)
	out.ErrorMessage = tipOf(commerceCode(err))
	if err != nil {
		return out, nil
	}
	w, err := data.Workflow(r)
	if err != nil || w.Rmb == nil {
		out.ErrorMessage = tipOf(constants.ErrServiceUnavailable)
		return out, nil
	}
	if w.Rmb.RegisteredListing != nil {
		out.Listing = w.Rmb.RegisteredListing
	} else {
		out.Listing = localRmbView(r, w)
	}
	return out, nil
}
func (l *JubaozhaiLogic) GetRmbConsignment(in *tradepb.GetRmbConsignmentRequest) (*tradepb.RmbConsignmentResponse, error) {
	l, cancel := l.withRequestBudget()
	defer cancel()
	out := &tradepb.RmbConsignmentResponse{ServerNowMs: nowMillis(l.deps.Now)}
	owned, err := l.rmbIdentity(0)
	if err != nil {
		out.ErrorMessage = tipOf(commerceCode(err))
		return out, nil
	}
	view, err := l.deps.Mall.RmbGet(l.ctx, in.GetListingId())
	if errors.Is(err, commerce.ErrMissing) {
		r, readErr := l.deps.Commerce.Repo.Get(l.ctx, in.GetListingId())
		if readErr == nil && r.Kind == 6 {
			w, decodeErr := data.Workflow(r)
			if decodeErr == nil && w.Rmb != nil && w.Rmb.SellerAccount == owned.Account {
				view = localRmbView(r, w)
				err = nil
			}
		}
	}
	out.Listing = view
	out.ErrorMessage = tipOf(commerceCode(err))
	return out, nil
}
func localRmbView(r *tradepb.TradeCommerceRecord, w *tradepb.TradeCommerceWorkflow) *tradepb.RmbConsignmentView {
	state := "ESCROWING"
	switch r.Status {
	case commerce.CancelPending:
		state = "CANCEL_PENDING"
	case commerce.Cancelled:
		state = "RETURNED"
	case commerce.Settled:
		state = "SOLD"
	case commerce.Manual:
		state = "MANUAL"
	}
	return &tradepb.RmbConsignmentView{ListingId: r.CommerceId, SellerPlayerId: r.SellerPlayerId, MarketZone: w.Rmb.MarketZone, AssetKind: w.Rmb.AssetKind, Title: w.Rmb.Title, PriceFen: w.Rmb.PriceFen, State: state, Phase: w.Stage}
}
func (l *JubaozhaiLogic) ListRmbConsignments(in *tradepb.ListRmbConsignmentsRequest) (*tradepb.ListRmbConsignmentsResponse, error) {
	l, cancel := l.withRequestBudget()
	defer cancel()
	if _, err := l.rmbIdentity(0); err != nil {
		return &tradepb.ListRmbConsignmentsResponse{ErrorMessage: tipOf(commerceCode(err))}, nil
	}
	out, err := l.deps.Mall.RmbList(l.ctx, in.GetCursor(), in.GetLimit())
	if err != nil {
		return &tradepb.ListRmbConsignmentsResponse{ErrorMessage: tipOf(commerceCode(err))}, nil
	}
	out.ServerNowMs = nowMillis(l.deps.Now)
	return out, nil
}
func (l *JubaozhaiLogic) BuyRmbConsignment(in *tradepb.BuyRmbConsignmentRequest) (*tradepb.CommerceOrderResponse, error) {
	l, cancel := l.withRequestBudget()
	defer cancel()
	owned, err := l.rmbIdentity(0)
	if err != nil {
		return orderAnswer(nil, err), nil
	}
	// 买的是角色而账号已满:不让付款。不算数,付款之后满了由交付走退款(规格 §5.4)。
	if err = l.deps.Rmb.CheckBuyerSlot(l.ctx, owned.Account, in.GetListingId()); err != nil {
		return orderAnswer(nil, err), nil
	}
	out, err := l.deps.Mall.RmbBuy(l.ctx, owned.Account, owned.Role.PlayerId, owned.OwnerRevision, in)
	if err != nil {
		return orderAnswer(nil, err), nil
	}
	return out, nil
}
func (l *JubaozhaiLogic) CancelRmbConsignment(in *tradepb.CancelRmbConsignmentRequest) (*tradepb.RmbConsignmentResponse, error) {
	l, cancel := l.withRequestBudget()
	defer cancel()
	out := &tradepb.RmbConsignmentResponse{ServerNowMs: nowMillis(l.deps.Now)}
	owned, err := l.rmbIdentity(0)
	if err != nil {
		out.ErrorMessage = tipOf(commerceCode(err))
		return out, nil
	}
	err = l.deps.Rmb.Cancel(l.ctx, owned.Account, in.GetListingId())
	out.ErrorMessage = tipOf(commerceCode(err))
	if err == nil {
		out.Listing = &tradepb.RmbConsignmentView{ListingId: in.GetListingId(), State: "CANCEL_PENDING", Phase: "CANCEL_PENDING"}
	}
	return out, nil
}
func (l *JubaozhaiLogic) GetRmbOrder(in *tradepb.GetCommerceOrderRequest) (*tradepb.CommerceOrderResponse, error) {
	return l.rmbOrder(in.GetOrderId(), false)
}
func (l *JubaozhaiLogic) CancelRmbOrder(in *tradepb.CancelCommerceOrderRequest) (*tradepb.CommerceOrderResponse, error) {
	return l.rmbOrder(in.GetOrderId(), true)
}
func (l *JubaozhaiLogic) rmbOrder(id string, cancelOrder bool) (*tradepb.CommerceOrderResponse, error) {
	l, cancel := l.withRequestBudget()
	defer cancel()
	owned, err := l.rmbIdentity(0)
	if err != nil {
		return orderAnswer(nil, err), nil
	}
	out, err := l.deps.Mall.RmbOrder(l.ctx, owned.Account, id, cancelOrder)
	if err != nil {
		return orderAnswer(nil, err), nil
	}
	return out, nil
}
func (l *JubaozhaiLogic) ListRmbOrders(in *tradepb.ListCommerceOrdersRequest) (*tradepb.ListCommerceOrdersResponse, error) {
	l, cancel := l.withRequestBudget()
	defer cancel()
	owned, err := l.rmbIdentity(0)
	if err != nil {
		return &tradepb.ListCommerceOrdersResponse{ErrorMessage: tipOf(commerceCode(err))}, nil
	}
	out, err := l.deps.Mall.RmbOrders(l.ctx, owned.Account, in.GetCursor(), in.GetLimit())
	if err != nil {
		return &tradepb.ListCommerceOrdersResponse{ErrorMessage: tipOf(commerceCode(err))}, nil
	}
	out.ServerNowMs = nowMillis(l.deps.Now)
	return out, nil
}
func (l *JubaozhaiLogic) ListSellerIncomes(in *tradepb.ListSellerIncomesRequest) (*tradepb.ListSellerIncomesResponse, error) {
	l, cancel := l.withRequestBudget()
	defer cancel()
	owned, err := l.rmbIdentity(0)
	if err != nil {
		return &tradepb.ListSellerIncomesResponse{ErrorMessage: tipOf(commerceCode(err))}, nil
	}
	out, err := l.deps.Mall.RmbIncomes(l.ctx, owned.Account, in.GetCursor(), in.GetLimit())
	if err != nil {
		return &tradepb.ListSellerIncomesResponse{ErrorMessage: tipOf(commerceCode(err))}, nil
	}
	out.ServerNowMs = nowMillis(l.deps.Now)
	return out, nil
}
func (l *JubaozhaiLogic) CreateWithdrawal(in *tradepb.CreateWithdrawalRequest) (*tradepb.WithdrawalResponse, error) {
	l, cancel := l.withRequestBudget()
	defer cancel()
	owned, err := l.rmbIdentity(0)
	if err != nil {
		return &tradepb.WithdrawalResponse{ErrorMessage: tipOf(commerceCode(err))}, nil
	}
	out, err := l.deps.Mall.RmbWithdrawal(l.ctx, owned.Account, in.GetClientRequestId(), "", in.GetAmountFen())
	if err != nil {
		return &tradepb.WithdrawalResponse{ErrorMessage: tipOf(commerceCode(err))}, nil
	}
	return out, nil
}
func (l *JubaozhaiLogic) GetWithdrawal(in *tradepb.GetWithdrawalRequest) (*tradepb.WithdrawalResponse, error) {
	l, cancel := l.withRequestBudget()
	defer cancel()
	owned, err := l.rmbIdentity(0)
	if err != nil {
		return &tradepb.WithdrawalResponse{ErrorMessage: tipOf(commerceCode(err))}, nil
	}
	out, err := l.deps.Mall.RmbWithdrawal(l.ctx, owned.Account, "", in.GetWithdrawalId(), 0)
	if err != nil {
		return &tradepb.WithdrawalResponse{ErrorMessage: tipOf(commerceCode(err))}, nil
	}
	return out, nil
}

// checkTradeTitle 把全服可见的人民币寄售标题送内容安全判定;未配置 checker(单元测试)或空串交由后续参数校验挡。
// 日志只记场景与类别,不打印被检标题原文。
func (l *JubaozhaiLogic) checkTradeTitle(playerID uint64, title string) uint32 {
	if l.deps.ContentGuard == nil || title == "" {
		return 0
	}
	res := l.deps.ContentGuard.Check(l.ctx, cgpb.TextScene_TEXT_SCENE_TRADE_TITLE, playerID, title)
	switch res.Verdict {
	case contentguard.Pass:
		return 0
	case contentguard.Unavailable:
		logx.Errorf("[trade] content guard unavailable, rmb consignment title refused (player=%d)", playerID)
		return constants.ErrTextCheckUnavailable
	default:
		logx.Infof("[trade] rmb consignment title refused by content guard (category=%s player=%d)", res.Category, playerID)
		return constants.ErrTitleSensitive
	}
}
