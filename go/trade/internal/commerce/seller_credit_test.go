package commerce

import (
	"context"
	"errors"
	"fmt"
	"testing"

	dspb "proto/data_service"
	tradepb "proto/trade"
	"shared/accountdirectory"
	"shared/rolefence"

	"github.com/stretchr/testify/require"
)

type stubOwnershipLookup struct {
	owners map[uint64]*dspb.AccountRoleOwnership
}

func (s stubOwnershipLookup) Lookup(_ context.Context, playerID uint64) (*dspb.AccountRoleOwnership, error) {
	owned, ok := s.owners[playerID]
	if !ok {
		return nil, accountdirectory.ErrMissing // 与真客户端(accountdirectory.TradeClient)查不到时一致
	}
	return owned, nil
}

func TestSellerCreditAccumulatesAndResetsCompletelyOnOwnerTransfer(t *testing.T) {
	ctx := context.Background()
	const baseNow uint64 = 1_760_000_000_000
	owners := stubOwnershipLookup{owners: map[uint64]*dspb.AccountRoleOwnership{
		1001: {Account: "old-owner-acct", OwnerRevision: 1},
	}}
	svc := &SellerCreditService{
		Store:     NewMemorySellerCreditStore(),
		Ownership: owners,
		Policy: SellerCreditPolicy{
			MinScoreAmountMinor: 100,
		},
	}

	// 1) 原号主通过 20 名不同买家的真实托管成交累积成为五星高信誉老店（Trusted）
	for i := 1; i <= 20; i++ {
		fact := CompletedTradeFact{
			OrderID:             fmt.Sprintf("order-old-%02d", i),
			SellerPlayerID:      1001,
			SellerAccount:       "old-owner-acct",
			SellerOwnerRevision: 1,
			BuyerPlayerID:       uint64(2000 + i),
			BuyerAccount:        fmt.Sprintf("buyer-acct-%02d", i),
			AmountMinor:         500,
			SettledAtMs:         baseNow + uint64(i)*1000,
		}
		require.NoError(t, svc.RecordCompletedTradeTx(ctx, nil, fact)) // 合同结案时在同一笔事务里记
		rec, _, replayed, err := svc.SubmitReview(ctx, SellerReviewRequest{Trade: fact, Rating: SellerRatingPositive}, fact.SettledAtMs+500)
		require.NoError(t, err)
		require.False(t, replayed)
		require.True(t, rec.CountedForScore)
	}
	oldProfile, err := svc.GetProfile(ctx, 1001)
	require.NoError(t, err)
	require.EqualValues(t, 20, oldProfile.CompletedOrders)
	require.EqualValues(t, 20, oldProfile.PositiveReviews)
	require.EqualValues(t, 100, oldProfile.CreditScore)
	require.EqualValues(t, 50, oldProfile.StarRatingTenths) // 5.0 星
	require.EqualValues(t, 10000, oldProfile.PositiveRateBps)
	require.Equal(t, SellerRiskTierTrusted, oldProfile.RiskTier)
	require.False(t, oldProfile.OwnershipChanged)

	// 2) 角色过户给新号主（owner_revision: 1 -> 2, account 变更）：
	// 必须强制清空全部历史评分、成交笔数与好评，并显式标出“持有者已变更、信用重算”，降回新店保护档！
	transferTime := baseNow + 100_000
	owners.owners[1001] = &dspb.AccountRoleOwnership{Account: "new-owner-acct", OwnerRevision: 2}
	require.NoError(t, svc.OnCharacterTransferredTx(ctx, nil, 1001, "new-owner-acct", 2, transferTime))

	newProfile, err := svc.GetProfile(ctx, 1001)
	require.NoError(t, err)
	require.Equal(t, "new-owner-acct", newProfile.OwnerAccount)
	require.EqualValues(t, 2, newProfile.OwnerRevision)
	require.True(t, newProfile.OwnershipChanged)
	require.EqualValues(t, transferTime, newProfile.OwnershipChangedAtMs)
	require.Zero(t, newProfile.CompletedOrders)
	require.Zero(t, newProfile.PositiveReviews)
	require.Zero(t, newProfile.PositiveRateBps)
	require.EqualValues(t, DefaultSellerInitialScore, newProfile.CreditScore)
	require.EqualValues(t, DefaultSellerInitialStarTenths, newProfile.StarRatingTenths)
	require.Equal(t, SellerRiskTierNewOrTransferred, newProfile.RiskTier)

	// 3) 过户前旧交易的迟到好评与迟到结案此时到达，评价只留痕、成交不记，绝不污染新号主（revision=2）的信用！
	lateOldOrder := CompletedTradeFact{
		OrderID:             "order-old-late-99",
		SellerPlayerID:      1001,
		SellerAccount:       "old-owner-acct",
		SellerOwnerRevision: 1,
		BuyerPlayerID:       2999,
		BuyerAccount:        "buyer-late-99",
		AmountMinor:         500,
		SettledAtMs:         transferTime - 1_000,
	}
	require.NoError(t, svc.RecordCompletedTradeTx(ctx, nil, lateOldOrder))
	lateReview, shown, _, err := svc.SubmitReview(ctx, SellerReviewRequest{Trade: lateOldOrder, Rating: SellerRatingPositive}, transferTime+2_000)
	require.NoError(t, err)
	require.False(t, lateReview.CountedForScore, "前任的迟到评价只留痕")
	require.EqualValues(t, 1, lateReview.SellerOwnerRevision, "归档在前任名下")
	require.EqualValues(t, 2, shown.OwnerRevision, "回给买家看的是现任的档案")
	stillClean, err := svc.GetProfile(ctx, 1001)
	require.NoError(t, err)
	require.Zero(t, stillClean.CompletedOrders)
	require.Zero(t, stillClean.PositiveReviews)
	require.EqualValues(t, DefaultSellerInitialScore, stillClean.CreditScore)
}

func TestSellerCreditPreventsSelfReviewWashBoostingAndPenalizesViolations(t *testing.T) {
	ctx := context.Background()
	const now uint64 = 1_760_000_000_000
	owners := stubOwnershipLookup{owners: map[uint64]*dspb.AccountRoleOwnership{
		3001: {Account: "seller-acct", OwnerRevision: 1},
	}}
	svc := &SellerCreditService{
		Store:     NewMemorySellerCreditStore(),
		Ownership: owners,
		Policy: SellerCreditPolicy{
			ReviewWindowMs:                  DefaultReviewWindowMs,
			PairScoreWindowMs:               DefaultPairScoreWindowMs,
			MaxScoredReviewsPerPairInWindow: 1,
			MinScoreAmountMinor:             100,
		},
	}

	// 1) 同账号自买自评直接拒绝
	_, _, _, err := svc.SubmitReview(ctx, SellerReviewRequest{
		Trade: CompletedTradeFact{
			OrderID: "self-order", SellerPlayerID: 3001, SellerAccount: "seller-acct", SellerOwnerRevision: 1,
			BuyerPlayerID: 3002, BuyerAccount: "seller-acct", AmountMinor: 1000, SettledAtMs: now,
		},
		Rating: SellerRatingPositive,
	}, now+100)
	require.ErrorIs(t, err, ErrSelf)

	// 2) 1 银两小额低于计分门槛（MinScoreAmountMinor=100）：留痕但不涨分
	recLow, profLow, _, err := svc.SubmitReview(ctx, SellerReviewRequest{
		Trade: CompletedTradeFact{
			OrderID: "tiny-order", SellerPlayerID: 3001, SellerAccount: "seller-acct", SellerOwnerRevision: 1,
			BuyerPlayerID: 4001, BuyerAccount: "buyer-a", AmountMinor: 1, SettledAtMs: now,
		},
		Rating: SellerRatingPositive,
	}, now+100)
	require.NoError(t, err)
	require.False(t, recLow.CountedForScore)
	require.Zero(t, profLow.PositiveReviews)
	require.EqualValues(t, DefaultSellerInitialScore, profLow.CreditScore)

	// 3) 同买家 7 天内连续两笔达标好评：第 1 笔计分，第 2 笔不计分（防刷五星），重放第 1 笔幂等，改评冲突拒回
	firstTrade := CompletedTradeFact{
		OrderID: "pair-order-1", SellerPlayerID: 3001, SellerAccount: "seller-acct", SellerOwnerRevision: 1,
		BuyerPlayerID: 4002, BuyerAccount: "buyer-b", AmountMinor: 500, SettledAtMs: now,
	}
	rec1, prof1, replayed, err := svc.SubmitReview(ctx, SellerReviewRequest{Trade: firstTrade, Rating: SellerRatingPositive}, now+200)
	require.NoError(t, err)
	require.False(t, replayed)
	require.True(t, rec1.CountedForScore)
	require.EqualValues(t, 62, prof1.CreditScore)

	// 同单幂等重放不加分；改评不同分数拒回 ErrReplay
	_, _, replayed2, err := svc.SubmitReview(ctx, SellerReviewRequest{Trade: firstTrade, Rating: SellerRatingPositive}, now+300)
	require.NoError(t, err)
	require.True(t, replayed2)
	_, _, _, err = svc.SubmitReview(ctx, SellerReviewRequest{Trade: firstTrade, Rating: SellerRatingNegative}, now+300)
	require.ErrorIs(t, err, ErrReplay)

	secondTradeSamePair := firstTrade
	secondTradeSamePair.OrderID = "pair-order-2"
	rec2, prof2, _, err := svc.SubmitReview(ctx, SellerReviewRequest{Trade: secondTradeSamePair, Rating: SellerRatingPositive}, now+400)
	require.NoError(t, err)
	require.False(t, rec2.CountedForScore, "同买家 7 天内超出上限不得重复刷分")
	require.EqualValues(t, 62, prof2.CreditScore)

	// 4) 核实违约/拒付扣重分并立降为 Restricted;同一张合同再登记一次被拒绝,不重复扣
	seller := ContractSeller{PlayerID: 3001, Account: "seller-acct", OwnerRevision: 1}
	violation, err := svc.RecordViolation(ctx, 8001, seller, SellerCreditRuling{AtMs: now + 500, Operator: "alice", Reason: "confirmed chargeback fraud"}, true)
	require.NoError(t, err)
	require.EqualValues(t, 62, violation.Before.CreditScore)
	require.EqualValues(t, 1, violation.After.ViolationCount)
	require.EqualValues(t, 37, violation.After.CreditScore)
	require.Equal(t, SellerRiskTierRestricted, violation.After.RiskTier)
	_, err = svc.RecordViolation(ctx, 8001, seller, SellerCreditRuling{AtMs: now + 600, Operator: "alice", Reason: "confirmed chargeback fraud"}, true)
	requireNotAllowed(t, err)
	afterRepeat, err := svc.GetProfile(ctx, 3001)
	require.NoError(t, err)
	require.EqualValues(t, 37, afterRepeat.CreditScore)

	// 5) 即使未经 OnCharacterTransferredTx 主动回调（例如 GM/外部直接过户导致 owner_revision 递增），
	// 下次 GetProfile 查权威归属时也必须自动清空前任的违约记录与评分，从初始重算！
	owners.owners[3001] = &dspb.AccountRoleOwnership{Account: "brand-new-owner", OwnerRevision: 2}
	lazyReset, err := svc.GetProfile(ctx, 3001)
	require.NoError(t, err)
	require.True(t, lazyReset.OwnershipChanged)
	require.Zero(t, lazyReset.ViolationCount)
	require.Zero(t, lazyReset.CompletedOrders)
	require.EqualValues(t, DefaultSellerInitialScore, lazyReset.CreditScore)
	require.Equal(t, SellerRiskTierNewOrTransferred, lazyReset.RiskTier)
}

func TestSellerCreditClearsToZeroOnRemoteNewDeviceAndBlocksSameEnvWashReviews(t *testing.T) {
	ctx := context.Background()
	const now uint64 = 1_760_000_000_000
	owners := stubOwnershipLookup{owners: map[uint64]*dspb.AccountRoleOwnership{
		5001: {Account: "seller-env", OwnerRevision: 1},
	}}
	svc := &SellerCreditService{
		Store:     NewMemorySellerCreditStore(),
		Ownership: owners,
		Policy: SellerCreditPolicy{
			ReviewWindowMs:                  DefaultReviewWindowMs,
			PairScoreWindowMs:               DefaultPairScoreWindowMs,
			MaxScoredReviewsPerPairInWindow: 1,
			MinScoreAmountMinor:             100,
			PostEnvChangeScoreCooldownMs:    5_000, // 异地换机清 0 后 5 秒内防突击刷好评
		},
	}

	// 1) 首次记录基线 IP + 设备，并攒 2 笔真实好评（60 -> 64 分）
	p0, cleared, err := svc.RecordSellerEnvironment(ctx, SellerEnvironmentEvent{
		SellerPlayerID: 5001, OwnerAccount: "seller-env", OwnerRevision: 1,
		IP: "203.0.113.10", DeviceID: "DEV-AAA", ObservedAtMs: now,
	})
	require.NoError(t, err)
	require.False(t, cleared)
	require.EqualValues(t, 60, p0.CreditScore)

	for i := 1; i <= 2; i++ {
		_, _, _, err = svc.SubmitReview(ctx, SellerReviewRequest{
			Trade: CompletedTradeFact{
				OrderID: fmt.Sprintf("init-good-%d", i), SellerPlayerID: 5001, SellerAccount: "seller-env", SellerOwnerRevision: 1,
				BuyerPlayerID: uint64(5900 + i), BuyerAccount: fmt.Sprintf("init-buyer-%d", i),
				BuyerIP: fmt.Sprintf("192.0.2.%d", i), BuyerDeviceID: fmt.Sprintf("init-dev-%d", i),
				AmountMinor: 500, SettledAtMs: now + 500,
			},
			Rating: SellerRatingPositive,
		}, now+1_000)
		require.NoError(t, err)
	}

	// 2) 坐高铁回家 / 切 5G：设备没变（仍是 dev-aaa），跨城换 IP -> 0 影响（保住 64 分）！
	pTrain, cleared, err := svc.RecordSellerEnvironment(ctx, SellerEnvironmentEvent{
		SellerPlayerID: 5001, OwnerAccount: "seller-env", OwnerRevision: 1,
		IP: "198.51.100.22", DeviceID: "dev-aaa", ObservedAtMs: now + 2_000,
	})
	require.NoError(t, err)
	require.False(t, cleared)
	require.EqualValues(t, 64, pTrain.CreditScore)
	require.EqualValues(t, 2, pTrain.PositiveReviews)

	// 3) 家里同一 Wi-Fi 下手机切电脑（IP 没变，新增常用设备 dev-home-pc）-> 0 影响并记入常用设备
	pHomePC, cleared, err := svc.RecordSellerEnvironment(ctx, SellerEnvironmentEvent{
		SellerPlayerID: 5001, OwnerAccount: "seller-env", OwnerRevision: 1,
		IP: "198.51.100.22", DeviceID: "dev-home-pc", ObservedAtMs: now + 3_000,
	})
	require.NoError(t, err)
	require.False(t, cleared)
	require.EqualValues(t, 64, pHomePC.CreditScore)

	// 4) 切回已登记的常用手机 dev-aaa 并切 5G 新 IP -> 已是常用设备，0 影响！
	pBackPhone, cleared, err := svc.RecordSellerEnvironment(ctx, SellerEnvironmentEvent{
		SellerPlayerID: 5001, OwnerAccount: "seller-env", OwnerRevision: 1,
		IP: "198.51.100.33", DeviceID: "dev-aaa", ObservedAtMs: now + 4_000,
	})
	require.NoError(t, err)
	require.False(t, cleared)
	require.EqualValues(t, 64, pBackPhone.CreditScore)

	// 5) 私下卖号 / 外地借号 / 盗号换机：从未见过的陌生新设备 dev-ccc + 没见过的网段 192.0.2.0/24 -> 直接清 0！
	pWiped, cleared, err := svc.RecordSellerEnvironment(ctx, SellerEnvironmentEvent{
		SellerPlayerID: 5001, OwnerAccount: "seller-env", OwnerRevision: 1,
		IP: "192.0.2.200", DeviceID: "dev-ccc", ObservedAtMs: now + 8_000,
	})
	require.NoError(t, err)
	require.True(t, cleared)
	require.True(t, pWiped.EnvCreditCleared)
	require.EqualValues(t, 1, pWiped.EnvResetCount)
	require.Zero(t, pWiped.CreditScore)
	require.EqualValues(t, 10, pWiped.StarRatingTenths) // 1.0★ 警示
	require.Zero(t, pWiped.CompletedOrders)
	require.Zero(t, pWiped.PositiveReviews)
	require.Equal(t, SellerRiskTierRestricted, pWiped.RiskTier)
	require.Equal(t, []string{"dev-ccc"}, pWiped.KnownDevices)
	require.Equal(t, []string{"192.0.2.0/24"}, pWiped.KnownNetworks)

	// 6) 刚异地换机清 0 后 2 秒内（< PostEnvChangeScoreCooldownMs 5s）突击刷好评：留痕但不涨分（仍为 0）
	recDuringCool, pCool, _, err := svc.SubmitReview(ctx, SellerReviewRequest{
		Trade: CompletedTradeFact{
			OrderID: "env-cool-order-1", SellerPlayerID: 5001, SellerAccount: "seller-env", SellerOwnerRevision: 1,
			BuyerPlayerID: 6001, BuyerAccount: "buyer-clean-1", BuyerIP: "192.0.2.10", BuyerDeviceID: "dev-buyer-1",
			AmountMinor: 500, SettledAtMs: now + 9_000,
		},
		Rating: SellerRatingPositive,
	}, now+10_000)
	require.NoError(t, err)
	require.False(t, recDuringCool.CountedForScore)
	require.Zero(t, pCool.CreditScore)

	// 7) 过冷静期后，买卖双方同 IP（192.0.2.200）或同设备（dev-ccc）互评：严格拦截不计分（仍为 0）！
	recSameIP, pSameIP, _, err := svc.SubmitReview(ctx, SellerReviewRequest{
		Trade: CompletedTradeFact{
			OrderID: "same-ip-order", SellerPlayerID: 5001, SellerAccount: "seller-env", SellerOwnerRevision: 1,
			BuyerPlayerID: 6002, BuyerAccount: "buyer-same-ip", BuyerIP: "192.0.2.200", BuyerDeviceID: "dev-buyer-2",
			AmountMinor: 500, SettledAtMs: now + 14_000,
		},
		Rating: SellerRatingPositive,
	}, now+15_000)
	require.NoError(t, err)
	require.False(t, recSameIP.CountedForScore)
	require.Zero(t, pSameIP.CreditScore)

	recSameDev, pSameDev, _, err := svc.SubmitReview(ctx, SellerReviewRequest{
		Trade: CompletedTradeFact{
			OrderID: "same-dev-order", SellerPlayerID: 5001, SellerAccount: "seller-env", SellerOwnerRevision: 1,
			BuyerPlayerID: 6003, BuyerAccount: "buyer-same-dev", BuyerIP: "192.0.2.30", BuyerDeviceID: "dev-ccc",
			AmountMinor: 500, SettledAtMs: now + 14_000,
		},
		Rating: SellerRatingPositive,
	}, now+15_000)
	require.NoError(t, err)
	require.False(t, recSameDev.CountedForScore)
	require.Zero(t, pSameDev.CreditScore)

	// 8) 真实独立买家第 1 次好评：从 0 分重新起步（0 -> 2 分，绝不回弹到 60 分）；
	// 换不同小号但共用同一买家设备或同一买家 IP 7 天内再评：一律拦截不计分！
	recFirstReal, pReal, _, err := svc.SubmitReview(ctx, SellerReviewRequest{
		Trade: CompletedTradeFact{
			OrderID: "real-buyer-1", SellerPlayerID: 5001, SellerAccount: "seller-env", SellerOwnerRevision: 1,
			BuyerPlayerID: 6010, BuyerAccount: "alt-acct-1", BuyerIP: "192.0.2.50", BuyerDeviceID: "emu-phone-1",
			AmountMinor: 500, SettledAtMs: now + 15_000,
		},
		Rating: SellerRatingPositive,
	}, now+16_000)
	require.NoError(t, err)
	require.True(t, recFirstReal.CountedForScore)
	require.EqualValues(t, 2, pReal.CreditScore)

	recAltSameDev, pAlt1, _, err := svc.SubmitReview(ctx, SellerReviewRequest{
		Trade: CompletedTradeFact{
			OrderID: "alt-same-dev", SellerPlayerID: 5001, SellerAccount: "seller-env", SellerOwnerRevision: 1,
			BuyerPlayerID: 6011, BuyerAccount: "alt-acct-2", BuyerIP: "192.0.2.51", BuyerDeviceID: "emu-phone-1",
			AmountMinor: 500, SettledAtMs: now + 15_000,
		},
		Rating: SellerRatingPositive,
	}, now+16_100)
	require.NoError(t, err)
	require.False(t, recAltSameDev.CountedForScore)
	require.EqualValues(t, 2, pAlt1.CreditScore)

	recAltSameIP, pAlt2, _, err := svc.SubmitReview(ctx, SellerReviewRequest{
		Trade: CompletedTradeFact{
			OrderID: "alt-same-ip", SellerPlayerID: 5001, SellerAccount: "seller-env", SellerOwnerRevision: 1,
			BuyerPlayerID: 6012, BuyerAccount: "alt-acct-3", BuyerIP: "192.0.2.50", BuyerDeviceID: "emu-phone-2",
			AmountMinor: 500, SettledAtMs: now + 15_000,
		},
		Rating: SellerRatingPositive,
	}, now+16_200)
	require.NoError(t, err)
	require.False(t, recAltSameIP.CountedForScore)
	require.EqualValues(t, 2, pAlt2.CreditScore)

	// 9) 防洗白验证：账号背上违约记录后，故意再异地换机也不得把 ViolationCount 洗白！
	_, err = svc.RecordViolation(ctx, 9001, ContractSeller{PlayerID: 5001, Account: "seller-env", OwnerRevision: 1},
		SellerCreditRuling{AtMs: now + 17_000, Operator: "alice", Reason: "fraud"}, true)
	require.NoError(t, err)
	pTryWash, cleared2, err := svc.RecordSellerEnvironment(ctx, SellerEnvironmentEvent{
		SellerPlayerID: 5001, OwnerAccount: "seller-env", OwnerRevision: 1,
		IP: "198.51.100.99", DeviceID: "dev-wash-attempt", ObservedAtMs: now + 18_000,
	})
	require.NoError(t, err)
	require.True(t, cleared2)
	require.EqualValues(t, 1, pTryWash.ViolationCount, "严禁借异地换机洗白已有违约黑历史")
	require.Zero(t, pTryWash.CreditScore)
	require.Equal(t, SellerRiskTierRestricted, pTryWash.RiskTier)

	// 10) 官方聚宝斋正规过户换新主人（owner_revision 1 -> 2）：新持有周期干净重置
	require.NoError(t, svc.OnCharacterTransferredTx(ctx, nil, 5001, "new-clean-owner", 2, now+25_000))
	owners.owners[5001] = &dspb.AccountRoleOwnership{Account: "new-clean-owner", OwnerRevision: 2}
	pTransferred, err := svc.GetProfile(ctx, 5001)
	require.NoError(t, err)
	require.False(t, pTransferred.EnvCreditCleared)
	require.Zero(t, pTransferred.EnvResetCount)
	require.Zero(t, pTransferred.ViolationCount)
	require.Empty(t, pTransferred.LastIP)
	require.Empty(t, pTransferred.KnownDevices)
	require.Empty(t, pTransferred.KnownNetworks)
	require.EqualValues(t, DefaultSellerInitialScore, pTransferred.CreditScore)
}

// 查看信用只读:没有档案的卖家按初始信用回,不给他建行;不知道当任从哪天开始,时刻是 0。
func TestSellerCreditViewingAProfileWritesNothing(t *testing.T) {
	store := NewMemorySellerCreditStore()
	svc := &SellerCreditService{Store: store, Ownership: stubOwnershipLookup{owners: map[uint64]*dspb.AccountRoleOwnership{
		7001: {Account: "acct-7001", OwnerRevision: 1},
	}}}
	view, err := svc.GetProfile(context.Background(), 7001)
	require.NoError(t, err)
	require.EqualValues(t, DefaultSellerInitialScore, view.CreditScore)
	require.False(t, view.OwnershipChanged)
	require.Zero(t, view.EpochStartedAtMs)
	require.Empty(t, store.profiles)
}

func TestSettledTradeFactExtractsOfficialEscrowAndIgnoresFaceToFaceOrSelf(t *testing.T) {
	const now uint64 = 1_760_000_000_000
	idSeller := &tradepb.TradeRoleIdentity{Account: "acct-seller", OwnerRevision: 2}
	idBuyer := &tradepb.TradeRoleIdentity{Account: "acct-buyer", OwnerRevision: 1}

	// 1) 游戏内当面交易（kind=2）绝不计入卖家店铺信用成交（防熟人免税互刷店分）
	_, ok := SettledTradeFact(
		&tradepb.TradeCommerceRecord{CommerceId: 11, Kind: 2, Status: Settled, SellerPlayerId: 101, BuyerPlayerId: 202},
		&tradepb.TradeCommerceWorkflow{SellerIdentity: idSeller, BuyerIdentity: idBuyer}, now)
	require.False(t, ok)

	// 2) 官方托管固定价寄售（kind=3）提取完整成交事实
	factConsign, ok := SettledTradeFact(
		&tradepb.TradeCommerceRecord{CommerceId: 12, Kind: 3, Status: Settled, SellerPlayerId: 101, BuyerPlayerId: 202, UnitPrice: 8800},
		&tradepb.TradeCommerceWorkflow{SellerIdentity: idSeller, BuyerIdentity: idBuyer}, now)
	require.True(t, ok)
	require.Equal(t, "commerce:12", factConsign.OrderID)
	require.EqualValues(t, 8800, factConsign.AmountMinor)
	require.EqualValues(t, 2, factConsign.SellerOwnerRevision)

	// 3) 市场撮合母单（kind=4, side!=0）不计，仅子单（side==0）计入
	_, ok = SettledTradeFact(
		&tradepb.TradeCommerceRecord{CommerceId: 13, Kind: 4, Side: 2, Status: Settled, SellerPlayerId: 101, BuyerPlayerId: 202, UnitPrice: 100, Quantity: 5},
		&tradepb.TradeCommerceWorkflow{SellerIdentity: idSeller, BuyerIdentity: idBuyer}, now)
	require.False(t, ok)

	factFill, ok := SettledTradeFact(
		&tradepb.TradeCommerceRecord{CommerceId: 14, Kind: 4, Side: 0, Status: Settled, SellerPlayerId: 101, BuyerPlayerId: 202, UnitPrice: 100, Quantity: 5},
		&tradepb.TradeCommerceWorkflow{SellerIdentity: idSeller, BuyerIdentity: idBuyer}, now)
	require.True(t, ok)
	require.EqualValues(t, 500, factFill.AmountMinor)

	// 4) 拍卖成交（kind=5）取最高出价者与成交价
	factLot, ok := SettledTradeFact(
		&tradepb.TradeCommerceRecord{CommerceId: 15, Kind: 5, Status: Settled, SellerPlayerId: 101},
		&tradepb.TradeCommerceWorkflow{SellerIdentity: idSeller, BuyerIdentity: idBuyer, HighestBidder: 303, HighestBid: 12000}, now)
	require.True(t, ok)
	require.EqualValues(t, 303, factLot.BuyerPlayerID)
	require.EqualValues(t, 12000, factLot.AmountMinor)

	// 5) 人民币非角色寄售（kind=6, CharacterPlayerId==0）计入且优先复用 MallOrderId；角色过户（CharacterPlayerId!=0）走清空链路不计入
	factRmbItem, ok := SettledTradeFact(
		&tradepb.TradeCommerceRecord{CommerceId: 16, Kind: 6, Status: Settled, SellerPlayerId: 101, BuyerPlayerId: 202},
		&tradepb.TradeCommerceWorkflow{Rmb: &tradepb.TradeRmbConsignmentWorkflow{
			SellerAccount: "acct-seller", SellerOwnerRevision: 2, BuyerAccount: "acct-buyer",
			PriceFen: 3500, MallOrderId: "00112233-4455-6677-8899-aabbccddeeff",
		}}, now)
	require.True(t, ok)
	require.Equal(t, "00112233-4455-6677-8899-aabbccddeeff", factRmbItem.OrderID)
	require.EqualValues(t, 3500, factRmbItem.AmountMinor)

	_, ok = SettledTradeFact(
		&tradepb.TradeCommerceRecord{CommerceId: 17, Kind: 6, Status: Settled, SellerPlayerId: 101, BuyerPlayerId: 202},
		&tradepb.TradeCommerceWorkflow{Rmb: &tradepb.TradeRmbConsignmentWorkflow{
			SellerAccount: "acct-seller", SellerOwnerRevision: 2, BuyerAccount: "acct-buyer",
			CharacterPlayerId: 101, PriceFen: 9900, MallOrderId: "00112233-4455-6677-8899-aabbccddee99",
		}}, now)
	require.False(t, ok)

	// 6) 同账号自成交被过滤
	_, ok = SettledTradeFact(
		&tradepb.TradeCommerceRecord{CommerceId: 18, Kind: 3, Status: Settled, SellerPlayerId: 101, BuyerPlayerId: 102, UnitPrice: 500},
		&tradepb.TradeCommerceWorkflow{SellerIdentity: idSeller, BuyerIdentity: &tradepb.TradeRoleIdentity{Account: "acct-seller", OwnerRevision: 1}}, now)
	require.False(t, ok)
}

// 一次来源怎么改档案(jubaozhai-market.md §15.13):陌生设备出现在陌生网段才清 0,其余只是记住。
func TestApplyEnvironmentClearsOnlyForAStrangeDeviceOnAStrangeNetwork(t *testing.T) {
	home, office, abroad := "203.0.113.0/24", "198.51.100.0/24", "192.0.2.0/24"
	for name, c := range map[string]struct {
		ip, device        string
		devices, networks []string
		updated, cleared  bool
	}{
		"来源没变":                 {ip: "203.0.113.10", device: "phone", devices: []string{"phone"}, networks: []string{home}},
		"同一网段换了地址(宽带重拨)":       {ip: "203.0.113.99", device: "phone", devices: []string{"phone"}, networks: []string{home}, updated: true},
		"常用设备到了新网段(出差、切 5G)":   {ip: "198.51.100.22", device: "phone", devices: []string{"phone"}, networks: []string{home, office}, updated: true},
		"在家换了新设备":              {ip: "203.0.113.99", device: "laptop", devices: []string{"phone", "laptop"}, networks: []string{home}, updated: true},
		"陌生设备出现在陌生网段(私下卖号)":    {ip: "192.0.2.77", device: "stranger", devices: []string{"stranger"}, networks: []string{abroad}, updated: true, cleared: true},
		"没报设备:不判,也不把网段记成常用":    {ip: "192.0.2.77", devices: []string{"phone"}, networks: []string{home}, updated: true},
		"看不到来源地址:只记设备(不算陌生网段)": {device: "laptop", devices: []string{"phone", "laptop"}, networks: []string{home}, updated: true},
	} {
		t.Run(name, func(t *testing.T) {
			profile := SellerCreditProfile{LastIP: "203.0.113.10", KnownDevices: []string{"phone"}, KnownNetworks: []string{home},
				CompletedOrders: 3, PositiveReviews: 2, NeutralReviews: 1, NegativeReviews: 1, ViolationCount: 1}
			updated, cleared := applyEnvironment(&profile, c.ip, c.device, 1_000)
			require.Equal(t, c.updated, updated)
			require.Equal(t, c.cleared, cleared)
			require.Equal(t, c.devices, profile.KnownDevices)
			require.Equal(t, c.networks, profile.KnownNetworks)
			require.Equal(t, c.cleared, profile.EnvCreditCleared)
			require.EqualValues(t, 1, profile.NegativeReviews, "差评不因换机洗掉")
			require.EqualValues(t, 1, profile.ViolationCount, "违约不因换机洗掉")
			if c.cleared {
				require.Zero(t, profile.CompletedOrders+profile.PositiveReviews+profile.NeutralReviews)
				require.Zero(t, profile.CreditScore)
				require.Equal(t, ClearedSellerCredit{CompletedOrders: 3, PositiveReviews: 2, NeutralReviews: 1,
					KnownDevices: []string{"phone"}, KnownNetworks: []string{home}}, profile.Cleared, "清掉的留底,误清时凭它补回")
			} else {
				require.EqualValues(t, 3, profile.CompletedOrders)
				require.Empty(t, profile.Cleared)
			}
		})
	}
}

// 网段只能由常用设备带进来:常用设备去过的地方,之后换新设备不清 0;陌生人先不报设备登一次,再正常登录照样清 0。
func TestOnlyAKnownDeviceMakesANetworkFamiliar(t *testing.T) {
	fresh := func() SellerCreditProfile {
		return SellerCreditProfile{KnownDevices: []string{"phone"}, KnownNetworks: []string{"203.0.113.0/24"}, CompletedOrders: 3}
	}
	traveled := fresh()
	applyEnvironment(&traveled, "198.51.100.22", "phone", 1)
	_, cleared := applyEnvironment(&traveled, "198.51.100.90", "new-phone", 2)
	require.False(t, cleared)

	probed := fresh()
	applyEnvironment(&probed, "192.0.2.77", "", 1)
	_, cleared = applyEnvironment(&probed, "192.0.2.77", "stranger", 2)
	require.True(t, cleared)
}

func TestNetworkOfGroupsAddressesByCarrierAllocation(t *testing.T) {
	require.Equal(t, "203.0.113.0/24", networkOf("203.0.113.10"))
	require.Equal(t, "2408:8000:1::/48", networkOf("2408:8000:1:2::"))
	require.Equal(t, networkOf("2408:8000:1:ffff::"), networkOf("2408:8000:1:2::"))
	require.Empty(t, networkOf(""))
	require.Empty(t, networkOf("not-an-address"))
}

func TestRememberRecentKeepsTheMostRecentlyUsed(t *testing.T) {
	known := []string{"a", "b"}
	require.Equal(t, []string{"b", "a"}, rememberRecent(known, "a", 2), "用过的挪到最后")
	require.Equal(t, []string{"b", "c"}, rememberRecent(known, "c", 2), "满了丢最久没用过的")
	require.Equal(t, []string{"a", "b"}, rememberRecent(known, "", 2))
	require.Equal(t, []string{"a", "b"}, known, "不改传进来的切片")
}

// noTxCreditStore 一开事务就报错,用来证明某条路径不写库。
type noTxCreditStore struct{ SellerCreditStore }

func (noTxCreditStore) Tx(context.Context, []uint64, func(SellerCreditTx) error) error {
	return errors.New("unexpected transaction")
}

// 进游戏时的登记:从没卖过东西的人不建行;有档案、来源没变的只读一次,不开事务。
func TestRecordSellerEnvironmentSkipsTheTransactionWhenNothingChanges(t *testing.T) {
	ctx := context.Background()
	store := NewMemorySellerCreditStore()
	event := SellerEnvironmentEvent{SellerPlayerID: 5101, OwnerAccount: "acct-5101", OwnerRevision: 1, IP: "203.0.113.10", DeviceID: "phone", ObservedAtMs: 1_000}
	entering := event
	entering.ExistingOnly = true
	readOnly := &SellerCreditService{Store: noTxCreditStore{store}}

	_, _, err := readOnly.RecordSellerEnvironment(ctx, entering)
	require.NoError(t, err)
	require.Empty(t, store.profiles)

	_, _, err = (&SellerCreditService{Store: store}).RecordSellerEnvironment(ctx, event) // 挂货时建档案
	require.NoError(t, err)
	profile, cleared, err := readOnly.RecordSellerEnvironment(ctx, entering)
	require.NoError(t, err)
	require.False(t, cleared)
	require.Equal(t, []string{"phone"}, profile.KnownDevices)

	entering.IP = "198.51.100.22"
	_, _, err = readOnly.RecordSellerEnvironment(ctx, entering)
	require.Error(t, err, "来源变了才开事务")
}

// creditSeller 是测试里的合同卖家:账号 account-<角色号>,归属修订 1。
func creditSeller(player uint64) ContractSeller {
	return ContractSeller{PlayerID: player, Account: fmt.Sprintf("account-%d", player), OwnerRevision: 1}
}

func creditRuling(approvalID string, atMs uint64) SellerCreditRuling {
	return SellerCreditRuling{AtMs: atMs, Operator: "alice", Reason: "ticket", Approver: "bob", ApprovalID: approvalID}
}

// 试算不写;一张合同最多一条,同一个批准号的重放回当初那一次;违约的是前任时只留凭证,不扣现任的分。
func TestRecordViolationIsOncePerContractAndFollowsTheSellingOwner(t *testing.T) {
	ctx := context.Background()
	store := NewMemorySellerCreditStore()
	svc := &SellerCreditService{Store: store}
	seller, first := creditSeller(5201), creditRuling("900", 1_000)

	planned, err := svc.RecordViolation(ctx, 61, seller, first, false)
	require.NoError(t, err)
	require.EqualValues(t, 1, planned.After.ViolationCount)
	require.Empty(t, store.profiles)
	require.Empty(t, store.violations)

	_, err = svc.RecordViolation(ctx, 61, seller, first, true)
	require.NoError(t, err)
	require.EqualValues(t, 1, store.profiles[5201].ViolationCount)

	replay, err := svc.RecordViolation(ctx, 61, seller, creditRuling("900", 2_000), true)
	require.NoError(t, err)
	require.Equal(t, &first, replay.Replayed)
	_, err = svc.RecordViolation(ctx, 61, seller, creditRuling("901", 2_000), true)
	requireNotAllowed(t, err)
	require.EqualValues(t, 1, store.profiles[5201].ViolationCount)

	require.NoError(t, svc.OnCharacterTransferredTx(ctx, nil, 5201, "acct-new", 2, 3_000))
	late, err := svc.RecordViolation(ctx, 62, seller, creditRuling("902", 4_000), true)
	require.NoError(t, err)
	require.Equal(t, late.Before, late.After)
	require.Contains(t, describeCreditChange(late.Before, late.After), "none")
	require.Contains(t, store.violations, uint64(62))
	require.Equal(t, "acct-new", store.profiles[5201].OwnerAccount)
	require.Zero(t, store.profiles[5201].ViolationCount, "前任的违约不算在现任头上")
}

// 撤销把分还给当初被扣的人,只还一次;凭证留着,同一张合同不能再登记。
func TestRevokeViolationGivesTheScoreBackOnce(t *testing.T) {
	ctx := context.Background()
	store := NewMemorySellerCreditStore()
	svc := &SellerCreditService{Store: store}
	seller := creditSeller(5301)
	_, err := svc.RevokeViolation(ctx, 61, seller, creditRuling("900", 1_000), true)
	requireNotAllowed(t, err) // 没登记过
	for _, contract := range []uint64{61, 62} {
		_, err = svc.RecordViolation(ctx, contract, seller, creditRuling("901", 2_000), true)
		require.NoError(t, err)
	}
	require.EqualValues(t, 10, store.profiles[5301].CreditScore)

	planned, err := svc.RevokeViolation(ctx, 61, seller, creditRuling("902", 3_000), false)
	require.NoError(t, err)
	require.EqualValues(t, 1, planned.After.ViolationCount)
	require.EqualValues(t, 2, store.profiles[5301].ViolationCount, "试算不写")

	done, err := svc.RevokeViolation(ctx, 61, seller, creditRuling("902", 3_000), true)
	require.NoError(t, err)
	require.EqualValues(t, 35, done.After.CreditScore)
	require.Equal(t, done.After, store.profiles[5301])
	require.Equal(t, SellerViolationRecord{ContractID: 61, Seller: seller, Ruling: creditRuling("901", 2_000), Revocation: creditRuling("902", 3_000)},
		store.violations[61], "登记时的依据还在")

	replay, err := svc.RevokeViolation(ctx, 61, seller, creditRuling("902", 4_000), true)
	require.NoError(t, err)
	require.EqualValues(t, 3_000, replay.Replayed.AtMs)
	_, err = svc.RevokeViolation(ctx, 61, seller, creditRuling("903", 4_000), true)
	requireNotAllowed(t, err)
	_, err = svc.RecordViolation(ctx, 61, seller, creditRuling("904", 4_000), true)
	requireNotAllowed(t, err)
	require.EqualValues(t, 1, store.profiles[5301].ViolationCount)
}

// 撤销只还给当初被扣的那一任:角色换了主人、合同改绑到了别的角色之后再撤销,都不能把别人名下的违约抹掉一次。
func TestRevokeViolationNeverTouchesSomeoneElsesViolations(t *testing.T) {
	ctx := context.Background()
	store := NewMemorySellerCreditStore()
	svc := &SellerCreditService{Store: store}
	former, rebound := creditSeller(5311), creditSeller(5312)
	for _, contract := range []uint64{71, 72} {
		_, err := svc.RecordViolation(ctx, contract, former, creditRuling("900", 1_000), true)
		require.NoError(t, err)
	}
	require.NoError(t, svc.OnCharacterTransferredTx(ctx, nil, 5311, "acct-new", 2, 2_000))
	current := ContractSeller{PlayerID: 5311, Account: "acct-new", OwnerRevision: 2}
	for contract, seller := range map[uint64]ContractSeller{73: current, 74: rebound} {
		_, err := svc.RecordViolation(ctx, contract, seller, creditRuling("901", 3_000), true)
		require.NoError(t, err)
	}

	_, err := svc.RevokeViolation(ctx, 71, former, creditRuling("902", 4_000), true)
	require.NoError(t, err)
	_, err = svc.RevokeViolation(ctx, 72, rebound, creditRuling("903", 4_000), true) // 合同改绑之后,合同上的卖家是 5312
	require.NoError(t, err)
	require.EqualValues(t, 1, store.profiles[5311].ViolationCount)
	require.EqualValues(t, 1, store.profiles[5312].ViolationCount)
	require.EqualValues(t, 4_000, store.violations[71].Revocation.AtMs)
	require.EqualValues(t, 4_000, store.violations[72].Revocation.AtMs)
}

// 误清的信用补回去:前后清过两次,攒下的都在,两处的设备与网段都还认得;差评不动;同一个批准号只补一次。
func TestRestoreClearedCreditGivesBackWhatEveryClearingTookAway(t *testing.T) {
	ctx := context.Background()
	store := NewMemorySellerCreditStore()
	svc := &SellerCreditService{Store: store}
	seller := creditSeller(5401)
	enter := func(ip, device string, atMs uint64) bool {
		t.Helper()
		_, cleared, err := svc.RecordSellerEnvironment(ctx, SellerEnvironmentEvent{SellerPlayerID: seller.PlayerID, OwnerAccount: seller.Account, OwnerRevision: 1, IP: ip, DeviceID: device, ObservedAtMs: atMs})
		require.NoError(t, err)
		return cleared
	}
	store.profiles[5401] = SellerCreditProfile{SellerPlayerID: 5401, OwnerAccount: seller.Account, OwnerRevision: 1,
		CompletedOrders: 48, PositiveReviews: 40, NeutralReviews: 1, NegativeReviews: 1}
	require.False(t, enter("203.0.113.9", "old-phone", 1_000))
	_, err := svc.RestoreClearedCredit(ctx, seller, 1, creditRuling("900", 1_500), true)
	requireNotAllowed(t, err) // 没清过

	require.True(t, enter("198.51.100.7", "new-phone", 2_000), "搬了家又换了手机")
	earned := store.profiles[5401]
	earned.CompletedOrders = 2
	store.profiles[5401] = earned
	require.True(t, enter("203.0.113.9", "old-phone", 3_000), "回老家翻出旧手机")
	resets, err := svc.EnvResetCount(ctx, 5401)
	require.NoError(t, err)
	require.EqualValues(t, 2, resets)

	_, err = svc.RestoreClearedCredit(ctx, seller, 1, creditRuling("901", 4_000), true)
	require.ErrorIs(t, err, ErrManualVersionChanged, "操作人看过之后又清过一次")
	planned, err := svc.RestoreClearedCredit(ctx, seller, 2, creditRuling("901", 4_000), false)
	require.NoError(t, err)
	require.EqualValues(t, 50, planned.After.CompletedOrders)
	require.True(t, store.profiles[5401].EnvCreditCleared, "试算不写")

	done, err := svc.RestoreClearedCredit(ctx, seller, 2, creditRuling("901", 4_000), true)
	require.NoError(t, err)
	restored := store.profiles[5401]
	require.Equal(t, done.After, restored)
	require.EqualValues(t, 50, restored.CompletedOrders)
	require.Equal(t, []uint64{40, 1, 1}, []uint64{restored.PositiveReviews, restored.NeutralReviews, restored.NegativeReviews})
	require.Equal(t, SellerRiskTierTrusted, restored.RiskTier)
	require.False(t, restored.EnvCreditCleared)
	require.Zero(t, restored.LastEnvChangedAtMs, "冷静期结束")
	require.EqualValues(t, 2, restored.EnvResetCount, "清过几次照实留着")
	require.Equal(t, ClearedSellerCredit{LastRestore: creditRuling("901", 4_000)}, restored.Cleared)
	require.False(t, enter("198.51.100.7", "new-phone", 5_000), "两处的设备与网段都认得,不会再清")

	replay, err := svc.RestoreClearedCredit(ctx, seller, 2, creditRuling("901", 6_000), true)
	require.NoError(t, err)
	require.EqualValues(t, 4_000, replay.Replayed.AtMs)
	_, err = svc.RestoreClearedCredit(ctx, seller, 2, creditRuling("902", 6_000), true)
	requireNotAllowed(t, err) // 已经补回
	require.EqualValues(t, 50, store.profiles[5401].CompletedOrders)

	require.NoError(t, svc.OnCharacterTransferredTx(ctx, nil, 5401, "acct-new", 2, 7_000))
	require.Empty(t, store.profiles[5401].Cleared, "留底不跟着角色过户")
	_, err = svc.RestoreClearedCredit(ctx, seller, 2, creditRuling("903", 8_000), true)
	requireNotAllowed(t, err)
}

// 改信用的动作只认得出卖家的合同。
func TestContractSellerNeedsAContractWithASeller(t *testing.T) {
	named := &tradepb.TradeCommerceWorkflow{SellerIdentity: &tradepb.TradeRoleIdentity{Account: "acct-1", OwnerRevision: 3}}
	buySide := uint32(tradepb.MarketOrderSide_MARKET_ORDER_SIDE_BUY)
	sellSide := uint32(tradepb.MarketOrderSide_MARKET_ORDER_SIDE_SELL)
	for name, c := range map[string]struct {
		record   *tradepb.TradeCommerceRecord
		workflow *tradepb.TradeCommerceWorkflow
		refused  bool
	}{
		"寄售":     {record: &tradepb.TradeCommerceRecord{Kind: 3, SellerPlayerId: 1}, workflow: named},
		"集市卖单":   {record: &tradepb.TradeCommerceRecord{Kind: 4, Side: sellSide, SellerPlayerId: 1}, workflow: named},
		"集市成交":   {record: &tradepb.TradeCommerceRecord{Kind: 4, SellerPlayerId: 1}, workflow: named},
		"拍卖":     {record: &tradepb.TradeCommerceRecord{Kind: 5, SellerPlayerId: 1}, workflow: named},
		"揭了榜的求购": {record: &tradepb.TradeCommerceRecord{Kind: KindWantedSkillBook, SellerPlayerId: 1}, workflow: named},
		"人民币寄售取条款里的卖家": {record: &tradepb.TradeCommerceRecord{Kind: 6, SellerPlayerId: 1},
			workflow: &tradepb.TradeCommerceWorkflow{Rmb: &tradepb.TradeRmbConsignmentWorkflow{SellerAccount: "acct-1", SellerOwnerRevision: 3}}},
		"官方订单":       {record: &tradepb.TradeCommerceRecord{Kind: 1, BuyerPlayerId: 2}, workflow: named, refused: true},
		"当面交易":       {record: &tradepb.TradeCommerceRecord{Kind: 2, SellerPlayerId: 1}, workflow: named, refused: true},
		"集市买单":       {record: &tradepb.TradeCommerceRecord{Kind: 4, Side: buySide, SellerPlayerId: 1}, workflow: named, refused: true},
		"出价":         {record: &tradepb.TradeCommerceRecord{Kind: BidKind, SellerPlayerId: 1}, workflow: named, refused: true},
		"没人揭榜的求购":    {record: &tradepb.TradeCommerceRecord{Kind: KindWantedSkillBook, BuyerPlayerId: 2}, workflow: named, refused: true},
		"没有卖家身份的坏合同": {record: &tradepb.TradeCommerceRecord{Kind: 3, SellerPlayerId: 1}, workflow: &tradepb.TradeCommerceWorkflow{}, refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := contractSellerOf(c.record, c.workflow)
			if c.refused {
				requireNotAllowed(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, ContractSeller{PlayerID: 1, Account: "acct-1", OwnerRevision: 3}, got)
		})
	}
}

// 角色换主之后,前任写过的评价只留订单号与评分;新主人写的、别人写的不动。一批抹不完接着抹。
func TestForgetFormerBuyerKeepsTheNewOwnersReviews(t *testing.T) {
	ctx := context.Background()
	store := NewMemorySellerCreditStore()
	svc := &SellerCreditService{Store: store}
	review := func(orderID string, buyer uint64, account string) {
		t.Helper()
		require.NoError(t, store.SaveReview(ctx, SellerReviewRecord{OrderID: orderID, SellerPlayerID: 1, BuyerPlayerID: buyer,
			BuyerAccount: account, BuyerIP: "192.0.2.1", BuyerDeviceID: "dev-1", Rating: SellerRatingPositive, Comment: "good"}))
	}
	const former = 2*rolefence.PurgeBatchRows + 1
	for n := range former {
		review(fmt.Sprintf("former-%d", n), 7, "acct-old")
	}
	review("new-owner", 7, "acct-new")
	review("someone-else", 8, "acct-old")

	require.NoError(t, svc.ForgetFormerBuyer(ctx, 7, "acct-new"))
	for n := range former {
		orderID := fmt.Sprintf("former-%d", n)
		require.Equal(t, SellerReviewRecord{OrderID: orderID, SellerPlayerID: 1, BuyerPlayerID: 7, Rating: SellerRatingPositive}, store.reviews[orderID])
	}
	require.Equal(t, "acct-new", store.reviews["new-owner"].BuyerAccount)
	require.Equal(t, "good", store.reviews["new-owner"].Comment)
	require.Equal(t, "acct-old", store.reviews["someone-else"].BuyerAccount)
}
