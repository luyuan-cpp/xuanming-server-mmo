package logic

import (
	"context"
	"errors"
	"testing"
	"time"

	base "proto/common/base"
	dspb "proto/data_service"
	tradepb "proto/trade"
	"shared/accountdirectory"
	"shared/currencytype"
	"shared/generated/pb/table"
	"shared/roleidentity"
	"trade/internal/commerce"
	"trade/internal/config"
	"trade/internal/constants"
	"trade/internal/session"

	"github.com/stretchr/testify/require"
)

type stubLogicOwnership struct {
	owners map[uint64]*dspb.AccountRoleOwnership
}

func (s stubLogicOwnership) Lookup(_ context.Context, playerID uint64) (*dspb.AccountRoleOwnership, error) {
	if owned, ok := s.owners[playerID]; ok {
		return owned, nil
	}
	return nil, accountdirectory.ErrMissing // 与真客户端(accountdirectory.TradeClient)查不到时一致
}

type stubLogicRefPrice struct {
	ref commerce.ReferencePrice
}

func (s stubLogicRefPrice) ReferencePrice(_ context.Context, _, _ uint32, _ uint64) (commerce.ReferencePrice, error) {
	return s.ref, nil
}

type stubLogicDailyOut struct {
	used uint64
}

func (s stubLogicDailyOut) DailyCurrencyOutflow(_ context.Context, _ uint64, _ uint32, _ uint64) (uint64, error) {
	return s.used, nil
}

func clientSessionCtx(playerID uint64) context.Context {
	return session.WithDetails(context.Background(), &base.SessionDetails{PlayerId: playerID})
}

func TestEconomyCreditLogicGetSellerCreditMarketP50AndQuota(t *testing.T) {
	fixedNow := time.UnixMilli(1_760_000_000_000)
	creditSvc := &commerce.SellerCreditService{
		Store: commerce.NewMemorySellerCreditStore(),
		Ownership: stubLogicOwnership{owners: map[uint64]*dspb.AccountRoleOwnership{
			7001: {Account: "acct-7001", OwnerRevision: 2},
		}},
	}
	// 先模拟异地陌生设备清 0 + 保留 1 次违约，确保对外视图准确脱敏且呈现高危态。
	_, _, err := creditSvc.RecordSellerEnvironment(context.Background(), commerce.SellerEnvironmentEvent{
		SellerPlayerID: 7001, OwnerAccount: "acct-7001", OwnerRevision: 2,
		IP: "203.0.113.1", DeviceID: "dev-home", ObservedAtMs: uint64(fixedNow.UnixMilli()) - 5000,
	})
	require.NoError(t, err)
	_, err = creditSvc.RecordViolation(context.Background(), 9001, commerce.ContractSeller{PlayerID: 7001, Account: "acct-7001", OwnerRevision: 2},
		commerce.SellerCreditRuling{AtMs: uint64(fixedNow.UnixMilli()) - 3000, Operator: "alice", Reason: "fraud"}, true)
	require.NoError(t, err)
	_, cleared, err := creditSvc.RecordSellerEnvironment(context.Background(), commerce.SellerEnvironmentEvent{
		SellerPlayerID: 7001, OwnerAccount: "acct-7001", OwnerRevision: 2,
		IP: "198.51.100.77", DeviceID: "dev-stranger", ObservedAtMs: uint64(fixedNow.UnixMilli()) - 1000,
	})
	require.NoError(t, err)
	require.True(t, cleared)

	deps := Deps{
		Config: config.Config{
			Timeout: 4000,
			Commerce: config.CommerceConf{
				PlayerTrade: config.PlayerTradeConf{
					Mode:                   commerce.PlayerTradeModeStrictConsumables,
					ConsumableItems:        []uint32{501, 502},
					MaxDailyCurrencyAmount: 10_000,
				},
			},
		},
		Now:     func() time.Time { return fixedNow },
		Credits: creditSvc,
		Commerce: &commerce.Engine{
			PlayerTradeGuard: &commerce.PlayerTradeGuard{
				DailyOut: stubLogicDailyOut{used: 2_500},
			},
		},
		ReferencePrices: stubLogicRefPrice{ref: commerce.ReferencePrice{
			ItemConfigID:       3403,
			CurrencyType:       currencytype.Gold,
			MedianUnitPrice:    24_800,
			SampleCount:        26,
			InsufficientSample: false,
		}},
	}

	logic := NewJubaozhaiLogic(clientSessionCtx(8001), deps)

	// 1) GetSellerCredit：命中异地换机清 0 且保留违约，返回受限档
	creditResp, err := logic.GetSellerCredit(&tradepb.GetSellerCreditRequest{SellerPlayerId: 7001})
	require.NoError(t, err)
	require.Nil(t, creditResp.ErrorMessage)
	require.NotNil(t, creditResp.Profile)
	require.True(t, creditResp.Profile.EnvCreditCleared)
	require.Zero(t, creditResp.Profile.CreditScore)
	require.EqualValues(t, 10, creditResp.Profile.StarRatingTenths)
	require.EqualValues(t, 1, creditResp.Profile.ViolationCount)
	require.Equal(t, string(commerce.SellerRiskTierRestricted), creditResp.Profile.RiskTier)
	require.Zero(t, creditResp.Profile.ListingLimit, "别人能挂几单不给看")
	unknown, err := logic.GetSellerCredit(&tradepb.GetSellerCreditRequest{SellerPlayerId: 7999})
	require.NoError(t, err)
	require.EqualValues(t, table.TradeError_kTradeCounterpartyUnknown, unknown.GetErrorMessage().GetId(), "查不存在的角色是给错了号,不是服务端故障")
	own, err := NewJubaozhaiLogic(clientSessionCtx(7001), deps).GetSellerCredit(&tradepb.GetSellerCreditRequest{})
	require.NoError(t, err)
	require.EqualValues(t, commerce.GuardedSellerListingLimit, own.Profile.ListingLimit, "自己看得到降到了几单")

	// 2) GetMarketReferencePrice：返回真实近 7 日 p50 与有效样本量
	p50Resp, err := logic.GetMarketReferencePrice(&tradepb.GetMarketReferencePriceRequest{
		ItemConfigId: 3403,
		CurrencyType: currencytype.Gold,
	})
	require.NoError(t, err)
	require.Nil(t, p50Resp.ErrorMessage)
	require.EqualValues(t, 24_800, p50Resp.MedianUnitPrice)
	require.EqualValues(t, 26, p50Resp.SampleCount)
	require.False(t, p50Resp.InsufficientSample)
	require.EqualValues(t, 7, p50Resp.WindowDays)

	// 3) GetPlayerTradeQuota：返回方案 A 与今日剩余额度 7,500 / 10,000
	quotaResp, err := logic.GetPlayerTradeQuota(&tradepb.GetPlayerTradeQuotaRequest{CurrencyType: currencytype.Gold})
	require.NoError(t, err)
	require.Nil(t, quotaResp.ErrorMessage)
	require.Equal(t, commerce.PlayerTradeModeStrictConsumables, quotaResp.Mode)
	require.EqualValues(t, 10_000, quotaResp.DailyCurrencyLimit)
	require.EqualValues(t, 2_500, quotaResp.DailyCurrencyUsed)
	require.EqualValues(t, 7_500, quotaResp.DailyCurrencyRemaining)
	require.Equal(t, []uint32{501, 502}, quotaResp.ConsumableItemIds)
}

// 进游戏时查自己的信用,顺带按会话登记来源(jubaozhai-market.md §15.13):从没卖过东西的不建行;在家开新电脑没事,
// 陌生设备出现在陌生网段就清 0。查别人的信用不登记。
func TestViewingOwnSellerCreditRecordsTheSessionOrigin(t *testing.T) {
	const seller = uint64(7020)
	owned := &dspb.AccountRoleOwnership{Account: "acct-7020", OwnerRevision: 1, Role: &base.AccountSimplePlayer{PlayerId: seller}}
	other := &dspb.AccountRoleOwnership{Account: "acct-7021", OwnerRevision: 1, Role: &base.AccountSimplePlayer{PlayerId: 7021}}
	store := commerce.NewMemorySellerCreditStore()
	credits := &commerce.SellerCreditService{Store: store, Ownership: stubLogicOwnership{owners: map[uint64]*dspb.AccountRoleOwnership{seller: owned}}}
	deps := Deps{Config: config.Config{Timeout: 4000}, Now: func() time.Time { return time.UnixMilli(1_760_000_000_000) }, Credits: credits}
	view := func(viewer *dspb.AccountRoleOwnership, ip, device string) *tradepb.SellerCreditView {
		t.Helper()
		ctx := session.WithDetails(context.Background(), &base.SessionDetails{PlayerId: viewer.Role.PlayerId, ClientIp: ip, ClientDeviceDigest: device})
		ctx, err := roleidentity.Capture(ctx, viewer)
		require.NoError(t, err)
		out, err := NewJubaozhaiLogic(ctx, deps).GetSellerCredit(&tradepb.GetSellerCreditRequest{SellerPlayerId: seller})
		require.NoError(t, err)
		require.Nil(t, out.ErrorMessage)
		return out.Profile
	}

	view(owned, "203.0.113.5", "phone")
	stored, err := store.Profile(context.Background(), seller)
	require.NoError(t, err)
	require.Nil(t, stored, "没有档案的人不留下地址和设备")

	_, _, err = credits.RecordSellerEnvironment(context.Background(), commerce.SellerEnvironmentEvent{ // 挂货时建的档案
		SellerPlayerID: seller, OwnerAccount: owned.Account, OwnerRevision: 1, IP: "203.0.113.5", DeviceID: "phone", ObservedAtMs: 1,
	})
	require.NoError(t, err)
	require.False(t, view(other, "192.0.2.9", "someone-else").EnvCreditCleared, "别人来看不算卖家的来源")
	require.False(t, view(owned, "203.0.113.6", "laptop").EnvCreditCleared)
	require.False(t, view(owned, "", "").EnvCreditCleared, "看不到来源的会话不登记")
	require.True(t, view(owned, "192.0.2.9", "stranger").EnvCreditCleared)
}

// brokenCreditStore 一读就失败,并数有没有人来登记。
type brokenCreditStore struct {
	commerce.SellerCreditStore
	reads *int
}

func (s brokenCreditStore) Profile(context.Context, uint64) (*commerce.SellerCreditProfile, error) {
	*s.reads++
	return nil, errors.New("credit store is down")
}

// 挂货前先登记来源,登记不上就不建单;当面交易、买单不算卖家挂货,不登记。
func TestSellingEntriesRecordTheSessionOriginFirst(t *testing.T) {
	buy, sell := tradepb.MarketOrderSide_MARKET_ORDER_SIDE_BUY, tradepb.MarketOrderSide_MARKET_ORDER_SIDE_SELL
	for name, c := range map[string]struct {
		call    func(l *JubaozhaiLogic) (*base.TipInfoMessage, error)
		records bool
	}{
		"寄售": {records: true, call: func(l *JubaozhaiLogic) (*base.TipInfoMessage, error) {
			out, err := l.CreateConsignment(&tradepb.CreateConsignmentRequest{})
			return out.GetErrorMessage(), err
		}},
		"拍卖": {records: true, call: func(l *JubaozhaiLogic) (*base.TipInfoMessage, error) {
			out, err := l.CreateAuctionLot(&tradepb.CreateAuctionLotRequest{})
			return out.GetErrorMessage(), err
		}},
		"集市卖单": {records: true, call: func(l *JubaozhaiLogic) (*base.TipInfoMessage, error) {
			out, err := l.PlaceMarketOrder(&tradepb.PlaceMarketOrderRequest{Side: sell})
			return out.GetErrorMessage(), err
		}},
		"人民币寄售": {records: true, call: func(l *JubaozhaiLogic) (*base.TipInfoMessage, error) {
			out, err := l.CreateRmbConsignment(&tradepb.CreateRmbConsignmentRequest{Title: "青锋剑"})
			return out.GetErrorMessage(), err
		}},
		"集市买单": {call: func(l *JubaozhaiLogic) (*base.TipInfoMessage, error) {
			out, err := l.PlaceMarketOrder(&tradepb.PlaceMarketOrderRequest{Side: buy})
			return out.GetErrorMessage(), err
		}},
		"当面交易": {call: func(l *JubaozhaiLogic) (*base.TipInfoMessage, error) {
			out, err := l.CreatePlayerTrade(&tradepb.CreatePlayerTradeRequest{})
			return out.GetErrorMessage(), err
		}},
	} {
		t.Run(name, func(t *testing.T) {
			reads := 0
			contracts := &missingContractStore{}
			l := newMissingContractLogic(t, contracts)
			l.deps.Credits = &commerce.SellerCreditService{Store: brokenCreditStore{reads: &reads}}
			l.ctx = session.WithDetails(context.Background(), &base.SessionDetails{PlayerId: playerA, ClientIp: "203.0.113.5", ClientDeviceDigest: "phone"})
			tip, err := c.call(l)
			require.NoError(t, err)
			require.NotNil(t, tip, "空请求一定被拒")
			if !c.records {
				require.Zero(t, reads)
				return
			}
			require.Equal(t, 1, reads)
			require.Equal(t, constants.ErrServiceUnavailable, tip.Id)
			require.Empty(t, contracts.recorded(), "登记不上就不碰合同")
		})
	}
}
