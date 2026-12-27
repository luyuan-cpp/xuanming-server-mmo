package war

import (
	"testing"

	"github.com/stretchr/testify/require"
	battlepb "proto/battle"
	pb "proto/guild"
	tablepb "shared/generated/pb/table"
)

func TestGoldLeylineDeterministicHourlyRotation(t *testing.T) {
	id0, end0 := GoldLeylineForHour(0)
	require.Equal(t, uint32(1), id0)
	require.Equal(t, uint64(3_600_000), end0)

	id1, end1 := GoldLeylineForHour(3_600_000)
	require.Equal(t, uint32(2), id1)
	require.Equal(t, uint64(7_200_000), end1)

	id2, _ := GoldLeylineForHour(7_200_000)
	require.Equal(t, uint32(3), id2)

	id3, _ := GoldLeylineForHour(10_800_000)
	require.Equal(t, uint32(1), id3)
}

func TestDiminishAndStreakJackpotAndRivalry(t *testing.T) {
	require.Equal(t, uint32(100), DiminishPercent(0))
	require.Equal(t, uint32(50), DiminishPercent(1))
	require.Equal(t, uint32(20), DiminishPercent(2))
	require.Equal(t, uint32(0), DiminishPercent(3))

	// 终结连胜悬赏按策划表三档(3 / 5 / 8+);同对手刷连胜(distinctOpponents < 2)或连胜不到 3 不发。
	require.Equal(t, BonusReward{}, StreakBountyJackpot(5, 1))
	require.Equal(t, BonusReward{}, StreakBountyJackpot(2, 2))
	require.Equal(t, BonusReward{Contribution: 100, Silver: 3000, GuildFunds: 200, Merit: 20}, StreakBountyJackpot(3, 2))
	require.Equal(t, BonusReward{Contribution: 100, Silver: 3000, GuildFunds: 200, Merit: 20}, StreakBountyJackpot(4, 2))
	require.Equal(t, BonusReward{Contribution: 200, Silver: 6000, GuildFunds: 200, Merit: 20}, StreakBountyJackpot(5, 2))
	require.Equal(t, BonusReward{Contribution: 350, Silver: 10000, GuildFunds: 200, Merit: 20}, StreakBountyJackpot(8, 3))
	require.Equal(t, BonusReward{Contribution: 350, Silver: 10000, GuildFunds: 200, Merit: 20}, StreakBountyJackpot(20, 3))

	require.False(t, IsRivalryActive(4, false))
	require.True(t, IsRivalryActive(5, false))
	require.True(t, IsRivalryActive(1, true))

	// 金脉 1.5x + 宿敌 +20%：80 -> 120 -> 144。
	r := ComputeSideReward(BattleRewardInput{
		BattleKind:      pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_LEYLINE_PVP,
		Won:             true,
		DiminishPercent: 100,
		IsGoldLeyline:   true,
		IsRivalGuild:    true,
	})
	require.Equal(t, uint64(144), r.Contribution)
	require.Equal(t, uint64(54), r.Merit)
}

func TestBountyTiersAndBannerMaxOneLeyline(t *testing.T) {
	spec1, ok := ResolveBountyTier(nil, pb.GuildWarBountyTier_GUILD_WAR_BOUNTY_TIER_NORMAL_SILVER)
	require.True(t, ok)
	require.Equal(t, uint64(5000), spec1.CostSilver)
	require.Equal(t, uint64(500), spec1.TaxSilver)
	require.Equal(t, uint64(4500), spec1.PoolSilver)

	spec3, ok := ResolveBountyTier(nil, pb.GuildWarBountyTier_GUILD_WAR_BOUNTY_TIER_GUILD_PUBLIC)
	require.True(t, ok)
	require.True(t, spec3.RequiresOfficer)
	require.Equal(t, uint64(2000), spec3.CostGuildFunds)

	// 护盾期内不扣血。
	dShield := ApplyBannerImpact(nil, 1000, 200, 600, 5000, 100, false, false, true, true, false)
	require.Equal(t, uint32(600), dShield.HPAfter)
	require.False(t, dShield.BrokeBanner)

	// 未占领任何灵脉时破旗 -> 易主并给 15 分钟护盾。
	dCap := ApplyBannerImpact(nil, 10000, 200, 100, 0, 100, false, false, true, true, false)
	require.True(t, dCap.BrokeBanner)
	require.True(t, dCap.CapturedByWinner)
	require.Equal(t, uint64(100), dCap.OwnerAfter)
	require.Equal(t, uint32(600), dCap.HPAfter)
	require.Equal(t, uint64(10000+900_000), dCap.ShieldUntilAfter)

	// 已占领 1 座灵脉时破旗 -> 只清敌旗领赏金，不兼并第 2 座。
	dNoMonopoly := ApplyBannerImpact(nil, 10000, 200, 100, 0, 100, true, false, true, true, false)
	require.True(t, dNoMonopoly.BrokeBanner)
	require.False(t, dNoMonopoly.CapturedByWinner)
	require.Equal(t, uint64(0), dNoMonopoly.OwnerAfter)
	require.Equal(t, BannerBreakBonus, dNoMonopoly.BreakBonus, "打空敌帮战旗照样拿破旗首功")
	require.Equal(t, BannerBreakBonus, dCap.BreakBonus)

	// 打空无主灵脉的守卫旗不算破旗首功:未占领帮拿到的是灵脉本身;已占别座的帮打空后灵脉仍无主、旗势重置,发首功就能反复刷。
	dGuardCap := ApplyBannerImpact(nil, 10000, 0, 50, 0, 100, false, false, true, false, false) // 守旗阵胜扣 80 旗势,打空
	require.True(t, dGuardCap.BrokeBanner)
	require.True(t, dGuardCap.CapturedByWinner)
	require.Equal(t, BonusReward{}, dGuardCap.BreakBonus)
	dGuardFarm := ApplyBannerImpact(nil, 10000, 0, 50, 0, 100, true, false, true, false, false)
	require.True(t, dGuardFarm.BrokeBanner)
	require.False(t, dGuardFarm.CapturedByWinner)
	require.Equal(t, uint64(0), dGuardFarm.OwnerAfter)
	require.Equal(t, BonusReward{}, dGuardFarm.BreakBonus)

	// 攻方帮开战之后已解散 -> 与已占别座一样只清敌旗领赏金，灵脉回归无主，不判给不存在的帮。
	dGone := ApplyBannerImpact(nil, 10000, 200, 100, 0, 100, false, true, true, true, false)
	require.True(t, dGone.BrokeBanner)
	require.False(t, dGone.CapturedByWinner)
	require.Equal(t, uint64(0), dGone.OwnerAfter)
	require.Equal(t, uint64(0), dGone.ShieldUntilAfter)
	require.True(t, dGone.AttackerGuildGone, "快照随结果带回,结算事务第 1 步据此复核")
}

// ── r2-gw#1 / #2 / #3:追杀令去向、到期退款与灵脉快照复核 ────────────────────

const (
	testZone        uint32 = 7
	testIssuerGuild uint64 = 100
	testHunterGuild uint64 = 200
	testTargetGuild uint64 = 300
	testIssuer      uint64 = 1001
	testHunter      uint64 = 2001
	testHunter2     uint64 = 2002
	testTarget      uint64 = 3001
	testNow         uint64 = 1_700_000_000_000
)

func activeSilverBounty() *pb.GuildWarBountyRecord {
	return &pb.GuildWarBountyRecord{
		BountyId: 9, ZoneId: testZone, IssuerPlayerId: testIssuer, IssuerGuildId: testIssuerGuild,
		TargetPlayerId: testTarget, TargetGuildId: testTargetGuild,
		Tier:         uint32(pb.GuildWarBountyTier_GUILD_WAR_BOUNTY_TIER_NORMAL_SILVER),
		EscrowSilver: 4501, // 奇数:撕单两半的取整去向要钉住
		PublicBoard:  1,
		Status:       uint32(pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_ACTIVE),
		ExpiresAtMs:  testNow + 1000,
	}
}

func huntFacts(hunter uint64, hunterWon bool) BountyFacts {
	return BountyFacts{
		WarBattleKind: pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_BOUNTY_HUNT,
		ZoneID:        testZone, HunterGuildID: testHunterGuild, HunterID: hunter, TargetID: testTarget,
		HunterWon: hunterWon, TargetWon: !hunterWon, CounterKillTear: 2, NowMs: testNow,
	}
}

func TestBountyHuntableNeedsSameZoneActiveUnexpiredAndEligibleGuild(t *testing.T) {
	b := activeSilverBounty()
	require.True(t, BountyHuntable(b, testZone, testHunterGuild, testNow))
	require.False(t, BountyHuntable(nil, testZone, testHunterGuild, testNow))
	require.False(t, BountyHuntable(b, testZone+1, testHunterGuild, testNow), "别的区的追杀令不能接")
	require.False(t, BountyHuntable(b, testZone, testHunterGuild, b.GetExpiresAtMs()), "到期那一刻起不能再接")

	private := activeSilverBounty()
	private.PublicBoard = 0
	require.False(t, BountyHuntable(private, testZone, testHunterGuild, testNow), "仅本帮可见的单,别帮不能接")
	require.True(t, BountyHuntable(private, testZone, testIssuerGuild, testNow), "发单帮自己可以接")

	for _, st := range []pb.GuildWarBountyStatus{
		pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_ESCROW_PENDING,
		pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_COMPLETED,
		pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_TORN_BY_TARGET,
		pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_EXPIRED,
		pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_ESCROW_FAILED,
	} {
		other := activeSilverBounty()
		other.Status = uint32(st)
		require.False(t, BountyHuntable(other, testZone, testHunterGuild, testNow), st.String())
	}
}

// 结算第 7 步:目标不符、战斗种类不符、区服不符、接单资格不符都不动追杀令(r2-gw#1 的攻击面)。
func TestResolveBountyLeavesBountyUntouchedWhenFactsDoNotMatch(t *testing.T) {
	b := activeSilverBounty()
	cases := map[string]func(*BountyFacts){
		"防守方不是目标(带别人的追杀令号打任意一局)": func(f *BountyFacts) { f.TargetID = testTarget + 1 },
		"不是追杀局": func(f *BountyFacts) { f.WarBattleKind = pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_FIELD_ROAD },
		"守旗阵(没有真人守方)": func(f *BountyFacts) {
			f.WarBattleKind = pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_GARRISON_SIEGE
			f.TargetID = 0
		},
		"别的区":      func(f *BountyFacts) { f.ZoneID = testZone + 1 },
		"对局结束时已过期": func(f *BountyFacts) { f.NowMs = b.GetExpiresAtMs() },
		"没有攻方真人":   func(f *BountyFacts) { f.HunterID = 0 },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			f := huntFacts(testHunter, true)
			mutate(&f)
			require.Equal(t, BountyResolution{}, ResolveBounty(b, f))
		})
	}
	private := activeSilverBounty()
	private.PublicBoard = 0
	require.Equal(t, BountyResolution{}, ResolveBounty(private, huntFacts(testHunter, true)), "猎手帮没有接单资格")

	draw := huntFacts(testHunter, true)
	draw.HunterWon, draw.TargetWon = false, false
	require.Equal(t, BountyResolution{}, ResolveBounty(b, draw), "平局不动追杀令")
}

func TestResolveBountyHunterWinPaysFullEscrowToHunter(t *testing.T) {
	res := ResolveBounty(activeSilverBounty(), huntFacts(testHunter, true))
	require.True(t, res.Touch)
	require.Equal(t, uint32(pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_COMPLETED), res.Status)
	require.Equal(t, testHunter, res.HunterPlayerID)
	require.Equal(t, testNow, res.ResolvedAtMs)
	require.Equal(t, BountyTagHunted, res.OutcomeTag)
	require.Equal(t, testHunter, res.RewardRecipientID)
	require.Equal(t, uint64(4501), res.RewardSilver)
	require.Equal(t, BountyHuntBonus, res.Bonus, "追杀成功另拿 +100 帮贡 / +200 帮会资金 / +25 战功")
	require.Equal(t, uint64(4501), res.PayoutSilver(), "追杀成功的额外奖励不含银两,领赏银两就是全部托管")
	require.Zero(t, res.MintedSilver(activeSilverBounty().GetTier()), "赏金是发布者自己掏的钱,不占领赏人的周额度")
	require.Zero(t, res.IssuerRefundSilver)
	require.Zero(t, res.IssuerRefundGuildFunds)
}

// 撕单两半去向:一半(向下取整)给目标,其余退发布者;银两档退银两,公费档按发单帮实付资金退一半(r2-gw#2)。
func TestResolveBountyTearSplitsEscrowBetweenTargetAndIssuer(t *testing.T) {
	b := activeSilverBounty()
	first := ResolveBounty(b, huntFacts(testHunter, false))
	require.True(t, first.Touch)
	require.Equal(t, uint32(pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_ACTIVE), first.Status)
	require.Equal(t, uint32(1), first.CounterKills)
	require.Equal(t, testHunter, first.LastCounterAttackerID)
	require.Equal(t, BountyTagCounterKill, first.OutcomeTag)
	require.Zero(t, first.RewardSilver, "未到撕单数不动托管")
	require.Equal(t, testTarget, first.RewardRecipientID, "每一次计数的反杀都给目标发反杀赏金")
	require.Equal(t, BountyCounterKillBonus, first.Bonus)
	require.Equal(t, uint64(3000), first.PayoutSilver())

	b.CounterKills, b.LastCounterAttackerId = first.CounterKills, first.LastCounterAttackerID
	require.Equal(t, BountyResolution{}, ResolveBounty(b, huntFacts(testHunter, false)), "同一名追兵连输不叠反杀数")

	torn := ResolveBounty(b, huntFacts(testHunter2, false))
	require.Equal(t, uint32(pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_TORN_BY_TARGET), torn.Status)
	require.Equal(t, BountyTagTorn, torn.OutcomeTag)
	require.Equal(t, testTarget, torn.RewardRecipientID)
	require.Equal(t, uint64(2250), torn.RewardSilver)
	require.Equal(t, uint64(2251), torn.IssuerRefundSilver)
	require.Equal(t, b.GetEscrowSilver(), torn.RewardSilver+torn.IssuerRefundSilver, "两半合计等于托管,一两不丢不多")
	require.Zero(t, torn.IssuerRefundGuildFunds)
	require.Equal(t, BountyCounterKillBonus, torn.Bonus, "撕单那一次也是一次反杀")
	require.Equal(t, uint64(2250+3000), torn.PayoutSilver(), "托管一半与反杀赏金合成一条领赏")
	require.Equal(t, uint64(3000), torn.MintedSilver(b.GetTier()), "只有反杀赏金是系统新发的")

	pub := activeSilverBounty()
	pub.Tier = uint32(pb.GuildWarBountyTier_GUILD_WAR_BOUNTY_TIER_GUILD_PUBLIC)
	pub.EscrowSilver, pub.EscrowGuildFunds = 6000, 2001
	pub.CounterKills, pub.LastCounterAttackerId = 1, testHunter
	pubTorn := ResolveBounty(pub, huntFacts(testHunter2, false))
	require.Equal(t, uint64(3000), pubTorn.RewardSilver, "目标拿系统赏金池的一半")
	require.Zero(t, pubTorn.IssuerRefundSilver, "公费档的赏金池是系统配给的,不退银两")
	require.Equal(t, uint64(1001), pubTorn.IssuerRefundGuildFunds, "按实付资金退一半(其余一半)")
	require.Equal(t, uint64(3000+3000), pubTorn.PayoutSilver())
	require.Equal(t, pubTorn.PayoutSilver(), pubTorn.MintedSilver(pub.GetTier()), "公费档的赏金池也是系统新发的,整笔占周额度")
}

// 算法与场景服平时战斗的周额度(battle_progression_rules.h EvaluateWeeklySilverCap)一致:先切开全额与超出两段,超出的折减,再压到硬上限。
func TestWeeklySilverRuleCredit(t *testing.T) {
	rule := WeeklySilverRuleOf(&tablepb.BattleProgressionRuleTable{Id: 1, WeeklySilverSoftCap: 30000, DiminishedRatePermyriad: 2000, WeeklySilverHardCap: 45000})
	cases := []struct {
		name                     string
		used, silver, wantCredit uint64
	}{
		{"没用过:全额", 0, 3000, 3000},
		{"正好用完全额档", 27000, 3000, 3000},
		{"跨过软上限:前 1,000 全额,后 2,000 按 20%", 29000, 3000, 1400},
		{"软上限之后按 20%", 30000, 3000, 600},
		{"一笔就从 0 打到硬上限", 0, 1_000_000, 45000},
		{"只剩 50 两到硬上限", 44950, 3000, 50},
		{"到了硬上限:0", 45000, 3000, 0},
		{"硬上限调低之后已超出:0", 60000, 3000, 0},
		{"没有银两的一局", 10000, 0, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.wantCredit, rule.Credit(tc.used, tc.silver))
		})
	}
	require.Zero(t, WeeklySilverRuleOf(nil).Credit(0, 3000), "没有配表行就一两不发,不是不设上限")
}

// ── 第 2 层每场奖励按策划表对齐(docs/planning/guild-play-v2-implementation-plan.md「帮战奖励数值对齐策划表」) ──

func TestComputeSideRewardFollowsThePlanningTable(t *testing.T) {
	pvp := pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_PANEL_PVP
	siege := pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_GARRISON_SIEGE
	cases := []struct {
		name string
		in   BattleRewardInput
		want SideReward
	}{
		{"真人帮战胜", BattleRewardInput{BattleKind: pvp, Won: true, DiminishPercent: 100}, SideReward{80, 3000, 400, 30}},
		{"真人帮战负或平", BattleRewardInput{BattleKind: pvp, DiminishPercent: 100}, SideReward{35, 1200, 150, 12}},
		{"踢守旗阵胜", BattleRewardInput{BattleKind: siege, Won: true, DiminishPercent: 100}, SideReward{40, 1500, 150, 12}},
		{"踢守旗阵负不给", BattleRewardInput{BattleKind: siege, DiminishPercent: 100}, SideReward{}},
		{"同对手第 2 场 50%", BattleRewardInput{BattleKind: pvp, Won: true, DiminishPercent: 50}, SideReward{40, 1500, 200, 15}},
		{"递减到 0", BattleRewardInput{BattleKind: pvp, Won: true}, SideReward{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, ComputeSideReward(tc.in))
		})
	}
}

func TestEarnsBaseRewardAntiAfkGate(t *testing.T) {
	active := &battlepb.BattleSettlementData{TotalRounds: 3, ManualActionRounds: 2, EffectiveCombatContribution: true}
	require.True(t, EarnsBaseReward(true, false, nil), "赢的一方照拿,不看结算原件")
	require.False(t, EarnsBaseReward(true, true, active), "逃跑的什么都不拿,哪怕本方赢了")
	require.False(t, EarnsBaseReward(false, true, active))
	require.True(t, EarnsBaseReward(false, false, active), "负 / 平过了防挂机门槛照拿")
	require.False(t, EarnsBaseReward(false, false, nil), "没有本人结算原件判不了,负 / 平不发")

	short := &battlepb.BattleSettlementData{TotalRounds: 2, ManualActionRounds: 2, EffectiveCombatContribution: true}
	afk := &battlepb.BattleSettlementData{TotalRounds: 9, ManualActionRounds: 1, EffectiveCombatContribution: true}
	idle := &battlepb.BattleSettlementData{TotalRounds: 9, ManualActionRounds: 9}
	for name, s := range map[string]*battlepb.BattleSettlementData{"不足 3 回合": short, "手动不足 2 回合": afk, "零有效贡献": idle} {
		require.False(t, EarnsBaseReward(false, false, s), name)
	}
}

func TestSiegeDiminishKeepsTheFirstSixSiegesWhole(t *testing.T) {
	for recent := uint32(0); recent < SiegeFreeRepeats; recent++ {
		require.Equal(t, uint32(100), SiegeDiminishPercent(recent), "30 分钟内第 %d 场", recent+1)
	}
	require.Equal(t, uint32(50), SiegeDiminishPercent(6), "第 7 场")
	require.Equal(t, uint32(20), SiegeDiminishPercent(7), "第 8 场")
	require.Equal(t, uint32(0), SiegeDiminishPercent(8), "第 9 场起")
	require.Equal(t, uint32(0), SiegeDiminishPercent(100))
}

func TestBonusRewardPlusAddsEveryItem(t *testing.T) {
	sum := StreakBountyJackpot(8, 3).Plus(BannerBreakBonus)
	require.Equal(t, BonusReward{Contribution: 470, Silver: 15000, GuildFunds: 1000, Merit: 70}, sum)
	require.Equal(t, BannerBreakBonus, BonusReward{}.Plus(BannerBreakBonus))
}

func TestBountyExpiryRefundReturnsWhatTheIssuerPaid(t *testing.T) {
	silver, funds := BountyExpiryRefund(activeSilverBounty())
	require.Equal(t, uint64(4501), silver, "银两档退扣税后的托管")
	require.Zero(t, funds)

	pub := activeSilverBounty()
	pub.Tier = uint32(pb.GuildWarBountyTier_GUILD_WAR_BOUNTY_TIER_GUILD_PUBLIC)
	pub.EscrowSilver, pub.EscrowGuildFunds = 6000, 2000
	silver, funds = BountyExpiryRefund(pub)
	require.Zero(t, silver, "系统赏金池不退")
	require.Equal(t, uint64(2000), funds, "公费档退实扣的帮会资金")
}

// 灵脉快照复核(r2-gw#3):主人、旗势、护盾、攻方是否已占他脉任一项变了都判过时。
func TestBannerDeltaBasisHoldsOnlyForTheSnapshotItWasComputedFrom(t *testing.T) {
	rows := []*pb.GuildWarLeylineRecord{
		{LeylineId: 1, OwnerGuildId: 300, BannerHp: 200, ShieldUntilMs: 0},
		{LeylineId: 2, OwnerGuildId: 0, BannerHp: 600},
		{LeylineId: 3, OwnerGuildId: 400, BannerHp: 900},
	}
	cur, ownsOther := FindLeylineBasis(rows, 1, 100)
	require.Same(t, rows[0], cur)
	require.False(t, ownsOther)
	d := ApplyBannerImpact(nil, testNow, cur.GetOwnerGuildId(), cur.GetBannerHp(), cur.GetShieldUntilMs(), 100, ownsOther, false, true, true, false)
	require.Equal(t, uint64(300), d.OwnerBefore)
	require.True(t, d.BasisHolds(cur, ownsOther))

	_, ownsOther400 := FindLeylineBasis(rows, 1, 400)
	require.True(t, ownsOther400, "攻方帮占着 3 号灵脉")

	stale := []func(*pb.GuildWarLeylineRecord) bool{
		func(r *pb.GuildWarLeylineRecord) bool { r.BannerHp -= 120; return false },         // 另一场先扣了旗势
		func(r *pb.GuildWarLeylineRecord) bool { r.OwnerGuildId = 500; return false },      // 已易主
		func(r *pb.GuildWarLeylineRecord) bool { r.ShieldUntilMs = testNow; return false }, // 护盾变了
		func(*pb.GuildWarLeylineRecord) bool { return true },                               // 攻方同时拿下了别的灵脉
	}
	for i, mutate := range stale {
		row := &pb.GuildWarLeylineRecord{LeylineId: 1, OwnerGuildId: 300, BannerHp: 200}
		other := mutate(row)
		require.False(t, d.BasisHolds(row, other), "case %d", i)
	}
	require.False(t, d.BasisHolds(nil, false), "锁内读不到目标灵脉行")
}

func TestValidateWarTables(t *testing.T) {
	rule := &tablepb.GuildWarRuleTable{
		Id:                    1,
		LeylineMaxBannerHp:    1000,
		LeylineCaptureInitHp:  600,
		GarrisonMaxSlots:      5,
		BountyTaxBps:          1000,
		BountyCounterKillTear: 2,
		BattleConfigId:        1,
	}
	silverRule := &tablepb.BattleProgressionRuleTable{Id: 1, WeeklySilverSoftCap: 30000, DiminishedRatePermyriad: 2000, WeeklySilverHardCap: 45000}
	milestones := []*tablepb.GuildWarMilestoneTable{
		{Id: 1, RequiredGuildMerit: 300, RewardItem1Id: 3403, RewardItem1Count: 2},
		{Id: 2, RequiredGuildMerit: 1200, RewardItem1Id: 3406, RewardItem1Count: 3},
	}
	dungeonWithMonsters := func(id uint32) (*tablepb.DungeonTable, bool) {
		return &tablepb.DungeonTable{Id: id, Monster: []uint32{id}}, true
	}
	require.NoError(t, validateWarTables(rule, silverRule, milestones, func(uint32) bool { return true }, dungeonWithMonsters))
	require.Error(t, validateWarTables(rule, silverRule, milestones, func(uint32) bool { return false }, dungeonWithMonsters))

	// 银两周额度:缺行时每场都发 0,硬上限小于软上限、折减超过 100% 都是配错,启动与热更都要拦住。
	for name, bad := range map[string]*tablepb.BattleProgressionRuleTable{
		"缺行":       nil,
		"硬上限小于软上限": {Id: 1, WeeklySilverSoftCap: 30000, DiminishedRatePermyriad: 2000, WeeklySilverHardCap: 29999},
		"折减超过全额":   {Id: 1, WeeklySilverSoftCap: 30000, DiminishedRatePermyriad: 10001, WeeklySilverHardCap: 45000},
	} {
		require.Error(t, validateWarTables(rule, bad, milestones, func(uint32) bool { return true }, dungeonWithMonsters), name)
	}

	// 灵脉守卫模板缺行或没配怪物组:无主灵脉打不了,校验必须拦住。
	guardianIDs := map[uint32]bool{}
	for _, ley := range AllLeylines {
		guardianIDs[ley.GuardianBattleConfigID] = true
	}
	guardianWithoutMonsters := func(id uint32) (*tablepb.DungeonTable, bool) {
		if guardianIDs[id] {
			return &tablepb.DungeonTable{Id: id}, true
		}
		return dungeonWithMonsters(id)
	}
	require.Error(t, validateWarTables(rule, silverRule, milestones, func(uint32) bool { return true }, guardianWithoutMonsters))
	guardianMissing := func(id uint32) (*tablepb.DungeonTable, bool) {
		if guardianIDs[id] {
			return nil, false
		}
		return dungeonWithMonsters(id)
	}
	require.Error(t, validateWarTables(rule, silverRule, milestones, func(uint32) bool { return true }, guardianMissing))
}

func TestFeudRulesDiminishBonusWinnerSummaryAndStreakAlerts(t *testing.T) {
	// 2 小时宿敌约战期间前 3 场 100%，第 4 场 20%，第 5 场起 0%
	require.Equal(t, uint32(100), DiminishPercentWithFeud(0, true))
	require.Equal(t, uint32(100), DiminishPercentWithFeud(2, true))
	require.Equal(t, uint32(20), DiminishPercentWithFeud(3, true))
	require.Equal(t, uint32(0), DiminishPercentWithFeud(4, true))

	// +25% 约战收益替代 +20% 宿敌加成（不叠加）
	feudWin := ComputeSideReward(BattleRewardInput{
		BattleKind:      pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_PANEL_PVP,
		Won:             true,
		DiminishPercent: 100,
		IsRivalGuild:    true,
		IsFeudActive:    true,
	})
	require.Equal(t, uint64(100), feudWin.Contribution) // 80 * 1.25 = 100
	require.Equal(t, uint64(3750), feudWin.Silver)      // 3000 * 1.25 = 3750

	// 约战胜负先比胜场、再比战功、仍同为 0
	require.Equal(t, uint64(10), ResolveFeudWinner(10, 20, 6, 4, 100, 999))
	require.Equal(t, uint64(20), ResolveFeudWinner(10, 20, 5, 5, 200, 350))
	require.Equal(t, uint64(0), ResolveFeudWinner(10, 20, 5, 5, 200, 200))

	// 连胜捷报:报哪个数、带不带赏银。客户端按有没有赏银念「终结」还是「达成」。
	for _, tc := range []struct {
		name          string
		grown, ended  uint32
		bounty        uint64
		streak        uint32
		silverInAlert uint64
	}{
		{"刚涨到 5", 5, 0, 0, 5, 0},
		{"刚涨到 8", 8, 0, 0, 8, 0},
		{"没到档", 6, 4, 3000, 0, 0},
		{"终结 6 连胜", 1, 6, 6000, 6, 6000},
		{"重复打同一个人没涨连胜,照样算终结", 0, 6, 6000, 6, 6000},
		{"终结的那段没有悬赏(只赢过一个人)", 1, 6, 0, 0, 0},
		{"涨到 5 的同时终结 3 连胜:报自己的 5,不带那笔赏银", 5, 3, 3000, 5, 0},
	} {
		streak, silver := StreakAlert(tc.grown, tc.ended, tc.bounty)
		require.Equal(t, tc.streak, streak, tc.name)
		require.Equal(t, tc.silverInAlert, silver, tc.name)
	}
}

func TestDividendRule(t *testing.T) {
	r := DividendRuleOf(nil)
	require.Equal(t, DividendRule{IntervalSec: 3600, GuildWeeklyCap: 24, PlayerWeeklyCap: 12, MinPersonalMerit: 15}, r)
	configured := DividendRuleOf(&tablepb.GuildWarRuleTable{DividendIntervalSec: 1800, DividendPlayerWeeklyCap: 6})
	require.Equal(t, DividendRule{IntervalSec: 1800, GuildWeeklyCap: 24, PlayerWeeklyCap: 6, MinPersonalMerit: 15}, configured, "填了的用配表,没填的用默认")

	const hour = uint64(3_600_000)
	require.Zero(t, r.FullIntervals(5*hour, 5*hour+hour-1), "差一毫秒不算一份")
	require.Equal(t, uint64(1), r.FullIntervals(5*hour, 6*hour))
	require.Equal(t, uint64(3), r.FullIntervals(5*hour, 8*hour+hour/2))
	require.Zero(t, r.FullIntervals(6*hour, 5*hour), "时钟比现在还新(结算晚到)")

	for _, tc := range []struct {
		name              string
		produced, claimed uint32
		merit             uint64
		want              uint32
	}{
		{"有几份领几份", 5, 2, 15, 3},
		{"个人战功没到门槛", 5, 0, 14, 0},
		{"都领过了", 5, 5, 15, 0},
		{"个人上限封顶", 20, 4, 15, 8},
		{"换了帮,新帮产出比他领过的还少", 2, 6, 15, 0},
	} {
		require.Equal(t, tc.want, r.Claimable(tc.produced, tc.claimed, tc.merit), tc.name)
	}
}
