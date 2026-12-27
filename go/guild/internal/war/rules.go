// Package war 收口「帮会全天帮战 V2」(docs/design/guild-play-v2.md)的纯规则、配置校验与确定性数值算法。
// 零数据库 / Redis / RPC 依赖，便于单测全覆盖并确保 Go 与 Java 双端规则逐项同源。
package war

import (
	"cmp"
	"errors"
	"fmt"
	"sort"

	battlepb "proto/battle"
	pb "proto/guild"
	tablepb "shared/generated/pb/table"
	"shared/generated/table"
)

const (
	RuleRowID uint32 = 1

	// WeeklySilverRuleRowID 是 BattleProgressionRule 里银两周额度那一行。
	WeeklySilverRuleRowID uint32 = 1

	// SafeZoneSceneConfigID 天墉城永久安全区（不可开野外直打、不可在此被追杀）。
	SafeZoneSceneConfigID uint32 = 1

	// MaxLeylinesPerGuild 每帮同时至多占领 1 座灵脉，防大帮垄断。
	MaxLeylinesPerGuild = 1

	// RivalryClashThreshold 同周两帮交手 >= 5 次自动结为宿敌，帮贡与战功 +20%。
	RivalryClashThreshold uint32 = 5

	// MaxBountyTrackSeconds / MaxGarrisonSlots 等默认值（当未传配表行时用于单测兜底）。
	DefaultMinLevel                uint32 = 15
	DefaultPeaceCooldownSec        uint32 = 60
	DefaultPostBattleProtectSec    uint32 = 10
	DefaultLeylineMaxBannerHP      uint32 = 1000
	DefaultLeylineCaptureInitHP    uint32 = 600
	DefaultLeylineShieldSec        uint32 = 900
	DefaultPvpWinBannerDamage      uint32 = 120
	DefaultPvpDefendBannerHeal     uint32 = 40
	DefaultSiegeWinBannerDamage    uint32 = 80
	DefaultGarrisonMaxSlots        uint32 = 5
	DefaultGarrisonRefreshCD       uint32 = 60
	DefaultBountyNormalSilver      uint64 = 5000
	DefaultBountyHeavySilver       uint64 = 15000
	DefaultBountyTaxBps            uint32 = 1000
	DefaultBountyPublicFunds       uint64 = 2000
	DefaultBountyPublicSilverPool  uint64 = 6000
	DefaultBountyPublicDailyLimit  uint32 = 2
	DefaultBountyTTLSec            uint32 = 86400
	DefaultBountyProtectSec        uint32 = 1800
	DefaultBountyCounterKillTear   uint32 = 2
	DefaultBountyDailyPayoutLimit  uint32 = 5
	DefaultTrackCooldownSec        uint32 = 15
	DefaultDiminishWindowSec       uint32 = 1800
	DefaultDividendIntervalSec     uint32 = 3600
	DefaultDividendGuildWeeklyCap  uint32 = 24
	DefaultDividendPlayerWeeklyCap uint32 = 12
	DefaultDividendMinMerit        uint64 = 15
	DefaultGoldLeylineBps          uint32 = 15000
	DefaultRivalryBonusBps         uint32 = 2000
	DefaultFeudBonusBps            uint32 = 2500 // 2 小时宿敌约战收益 +25%（替代宿敌 +20%，不叠加）
	DefaultFeudAcceptWindowSec     uint32 = 900  // 战书应战窗 15 分钟
	DefaultFeudDurationSec         uint32 = 7200 // 宿敌约战持续 2 小时
	DefaultFeudCooldownSec         uint32 = 86400
	// FeudSettleGraceSec 约战到点后的结算宽限(流处理的 allowed lateness):约战结束前打完、结果还在 Kafka 路上的对局,
	// 宽限内结算到照常计分;宽限过后才收官定胜负,更晚到的按非约战局结算。10 分钟盖住结果消费者对同一条结果的整条重试链
	// (失败退避 1 秒起翻倍、30 秒封顶,第 20 次失败约 4–7.5 分钟后转死信)再加一次重平衡(kafka-go 默认会话超时 30 秒)。
	// 收官晚几分钟只是战报晚到,漏计一局却可能翻转胜负。
	FeudSettleGraceSec             uint32 = 600
	FeudFreeDiminishFights         uint32 = 3 // 约战对手 30 分钟内前 3 场保持 100% 收益
	StreakBroadcastMin             uint32 = 5 // 达成 5/8 连胜或终结 >=5 连胜触发全帮/战区捷报
	DefaultDividendSilverPerShare  uint64 = 1500
	DefaultDividendContribPerShare uint64 = 40
	DefaultDividendFundsPerShare   uint64 = 600 // 每产出一份分红,占领帮的帮会资金同时加这么多
)

// guild_war_battle.bounty_outcome_tag:结算页横幅报哪一项额外奖励(0 无)。同局几项都有时后写的盖前面:破旗首功盖终结连胜,
// 追杀令去向(结算事务第 7 步写)盖前两项;横幅数额是胜方首人这一局全部额外奖励的合计。
const (
	BountyTagStreakEnded uint32 = 1 // 终结敌方连胜悬赏
	BountyTagHunted      uint32 = 2 // 追杀成功销单
	BountyTagCounterKill uint32 = 3 // 目标反杀一名追兵(未到撕单数)
	BountyTagTorn        uint32 = 4 // 目标反杀够数撕单
	BountyTagBannerBreak uint32 = 5 // 破旗首功
)

// ── 第 2 层每场奖励:数值以 docs/planning/guild-play-v2.md「第 2 层:每场即时战利品 + 连胜悬赏暴击」奖励表为准 ──────────
// (2026-12-07 代码按策划表对齐,取舍与理由见 docs/planning/guild-play-v2-implementation-plan.md「帮战奖励数值对齐策划表」)

// BonusReward 是一局里另发给某一个人的额外奖励:帮贡、银两、战功给本人,帮会资金给他这一局所在的帮(成局时冻结的帮会号)。
// 连胜终结悬赏、破旗首功、追杀成功、反杀追兵都用它,同一个人一局拿到几种就相加。额外奖励不吃同对手递减与金脉 / 宿敌倍率,
// 各自另有防刷规则:连胜须来自 >= 2 名不同对手、每帮限占 1 座灵脉、追杀 / 反杀银两每人每日限领 5 次。
type BonusReward struct {
	Contribution uint64
	Silver       uint64
	GuildFunds   uint64
	Merit        uint64
}

// Plus 逐项相加。
func (b BonusReward) Plus(o BonusReward) BonusReward {
	return BonusReward{
		Contribution: b.Contribution + o.Contribution,
		Silver:       b.Silver + o.Silver,
		GuildFunds:   b.GuildFunds + o.GuildFunds,
		Merit:        b.Merit + o.Merit,
	}
}

var (
	// BannerBreakBonus 破旗首功(最后一击把敌帮灵脉旗势打空):+120 帮贡 / +5,000 银两 / +800 帮会资金 / +50 战功。
	BannerBreakBonus = BonusReward{Contribution: 120, Silver: 5000, GuildFunds: 800, Merit: 50}
	// BountyHuntBonus 执行追杀成功:+100 帮贡 / +200 帮会资金 / +25 战功。银两是托管赏金(BountyResolution.RewardSilver),不在这里。
	BountyHuntBonus = BonusReward{Contribution: 100, GuildFunds: 200, Merit: 25}
	// BountyCounterKillBonus 反杀追兵(每一次计数的反杀,撕单的那一次也算):+80 帮贡 / +3,000 银两 / +150 帮会资金 / +20 战功。
	// 撕单另拿托管的一半(BountyResolution.RewardSilver)。
	BountyCounterKillBonus = BonusReward{Contribution: 80, Silver: 3000, GuildFunds: 150, Merit: 20}
)

// 防挂机门槛(与 scene 的 660 材料、PVP 战斗银两及论剑排位同源):真人帮战负 / 平须 >= 3 回合、本人或本人宝宝 >= 2 个手动回合、
// 整场有非零有效战斗贡献,才拿当局基础奖励。
const (
	MinRoundsForNonWinReward       uint32 = 3
	MinManualRoundsForNonWinReward uint32 = 2
)

// EarnsBaseReward 报告一名参战者能不能拿这一局的基础奖励(帮贡 / 银两 / 战功,以及他那一方的帮会资金):
// 中途逃跑的什么都不拿;赢的一方照拿;负 / 平要过防挂机门槛。s 是战斗服终局前冻结的本人结算原件,
// 没有原件(旧格式结果)时负 / 平一律不给 —— 判不了就不发,不能把挂机送分当成有效对抗。
func EarnsBaseReward(won, fled bool, s *battlepb.BattleSettlementData) bool {
	if fled {
		return false
	}
	if won {
		return true
	}
	return s != nil && s.GetTotalRounds() >= MinRoundsForNonWinReward &&
		s.GetManualActionRounds() >= MinManualRoundsForNonWinReward && s.GetEffectiveCombatContribution()
}

// SiegeFreeRepeats 30 分钟内打同一座守旗阵(同一帮的同一座灵脉;无主灵脉的守卫也算一座)前 6 场全额,
// 第 7 场起按同对手递减的同一档走:50% / 20% / 0%,鼓励换目标或找活人打。
const SiegeFreeRepeats uint32 = 6

// SiegeDiminishPercent 按 30 分钟内已经打过同一座守旗阵的场数给本局收益百分比。
func SiegeDiminishPercent(recentSieges uint32) uint32 {
	if recentSieges < SiegeFreeRepeats {
		return 100
	}
	return DiminishPercent(recentSieges - SiegeFreeRepeats + 1)
}

// LeylineInfo 灵脉静态元数据。灵脉名不在服务端:客户端按 ID 显示本地化名字(localization-ui-text-system.md §8)。
type LeylineInfo struct {
	ID            uint32
	SceneConfigID uint32
	// GuardianBattleConfigID 灵脉守卫副本模板(Dungeon 表)。没有守旗阵可打时(无主灵脉、敌帮没登记守旗阵)攻旗局用它开局,
	// 守方是模板怪物组里的镇守使:数值在 Monster 表,名字由客户端按怪物表号显示。ValidateTables 校验它存在且配了怪物组。
	GuardianBattleConfigID uint32
}

var AllLeylines = []LeylineInfo{
	{ID: 1, SceneConfigID: 9000, GuardianBattleConfigID: 401},
	{ID: 2, SceneConfigID: 34, GuardianBattleConfigID: 402},
	{ID: 3, SceneConfigID: 30, GuardianBattleConfigID: 403},
}

func LeylineByID(id uint32) (LeylineInfo, bool) {
	for _, l := range AllLeylines {
		if l.ID == id {
			return l, true
		}
	}
	return LeylineInfo{}, false
}

func LeylineByScene(sceneConfigID uint32) (LeylineInfo, bool) {
	for _, l := range AllLeylines {
		if l.SceneConfigID == sceneConfigID {
			return l, true
		}
	}
	return LeylineInfo{}, false
}

func IsSafeZoneScene(sceneConfigID uint32) bool {
	return sceneConfigID == SafeZoneSceneConfigID
}

// GoldLeylineForHour 每小时确定性轮换 1 座 1.5× 旺脉（金脉），全服玩家自然汇聚。
func GoldLeylineForHour(nowMs uint64) (leylineID uint32, endsAtMs uint64) {
	hour := nowMs / 3_600_000
	return uint32(hour%3) + 1, (hour + 1) * 3_600_000
}

// DividendRule 是灵脉分红的几个数:守满多久产出一份、一帮和一人每周的份数上限、领取要的本周个人战功。
type DividendRule struct {
	IntervalSec      uint32
	GuildWeeklyCap   uint32
	PlayerWeeklyCap  uint32
	MinPersonalMerit uint64
}

// DividendRuleOf 取配表里的分红数值,没填的用默认值(rule 为 nil 同样回默认值)。
func DividendRuleOf(rule *tablepb.GuildWarRuleTable) DividendRule {
	return DividendRule{
		IntervalSec:      cmp.Or(rule.GetDividendIntervalSec(), DefaultDividendIntervalSec),
		GuildWeeklyCap:   cmp.Or(rule.GetDividendGuildWeeklyCap(), DefaultDividendGuildWeeklyCap),
		PlayerWeeklyCap:  cmp.Or(rule.GetDividendPlayerWeeklyCap(), DefaultDividendPlayerWeeklyCap),
		MinPersonalMerit: cmp.Or(rule.GetDividendMinPersonalMerit(), DefaultDividendMinMerit),
	}
}

// IntervalMs 是守满一份分红要的毫秒数。
func (r DividendRule) IntervalMs() uint64 { return uint64(r.IntervalSec) * 1000 }

// FullIntervals 是从 lastDividendAtMs(上一份分红算到的时刻)到 nowMs 又守满了几个周期。
func (r DividendRule) FullIntervals(lastDividendAtMs, nowMs uint64) uint64 {
	if nowMs <= lastDividendAtMs {
		return 0
	}
	return (nowMs - lastDividendAtMs) / r.IntervalMs()
}

// Claimable 是某人此刻能领几份:本帮本周已产出的份数以个人上限封顶,减去他本周领过的;本周个人战功没到门槛为 0。
// 总览显示与领取事务共用。
func (r DividendRule) Claimable(producedThisWeek, claimedThisWeek uint32, weeklyMerit uint64) uint32 {
	limit := min(producedThisWeek, r.PlayerWeeklyCap)
	if weeklyMerit < r.MinPersonalMerit || limit <= claimedThisWeek {
		return 0
	}
	return limit - claimedThisWeek
}

// IsRivalryActive 两帮同周交战达 5 场或互发过追杀令即成宿敌。
func IsRivalryActive(clashCount uint32, bountyMarked bool) bool {
	return clashCount >= RivalryClashThreshold || bountyMarked
}

// DiminishPercent 同对手 30 分钟内收益递减：第 1 次 100%、第 2 次 50%、第 3 次 20%、第 4 次起 0%。
func DiminishPercent(recentCount uint32) uint32 {
	return DiminishPercentWithFeud(recentCount, false)
}

// DiminishPercentWithFeud 2 小时宿敌约战期间，对阵约战敌帮前 3 场保持 100%，第 4 场 20%，第 5 场起 0%（仍守防互刷底线）。
func DiminishPercentWithFeud(recentCount uint32, feudActive bool) uint32 {
	if feudActive {
		if recentCount < FeudFreeDiminishFights {
			return 100
		}
		if recentCount == FeudFreeDiminishFights {
			return 20
		}
		return 0
	}
	switch recentCount {
	case 0:
		return 100
	case 1:
		return 50
	case 2:
		return 20
	default:
		return 0
	}
}

// ResolveFeudWinner 约战收官胜负判定：先比胜场，同胜场比约战战功，仍平局返回 0。
func ResolveFeudWinner(issuerGuildID, targetGuildID uint64, issuerWins, targetWins uint32, issuerMerit, targetMerit uint64) uint64 {
	if issuerWins > targetWins {
		return issuerGuildID
	}
	if targetWins > issuerWins {
		return targetGuildID
	}
	if issuerMerit > targetMerit {
		return issuerGuildID
	}
	if targetMerit > issuerMerit {
		return targetGuildID
	}
	return 0
}

// FeudSettleAtMs 约战可以收官的时刻:到点(endsAtMs)后再等结算宽限 FeudSettleGraceSec。
func FeudSettleAtMs(endsAtMs uint64) uint64 {
	return endsAtMs + uint64(FeudSettleGraceSec)*1000
}

// StreakAlert 定这一局的连胜捷报报什么,count 为 0 = 不播。终结了对方挂着悬赏的 5 连胜以上,报被终结的场数和赏银;
// 否则胜者这一局刚涨到 5 或 8 连胜,报他的新场数、不带赏银。客户端按有没有赏银念「终结」还是「达成」,两种不能混着填。
// grownStreak 是胜者这一局涨到的场数,没涨(半小时内又赢同一个人、打守旗阵)为 0;bountySilver 是终结连胜的赏银,没人领得到为 0。
func StreakAlert(grownStreak, endedStreak uint32, bountySilver uint64) (count uint32, silver uint64) {
	switch {
	case endedStreak >= StreakBroadcastMin && bountySilver > 0:
		return endedStreak, bountySilver
	case grownStreak == 5 || grownStreak == 8:
		return grownStreak, 0
	}
	return 0, 0
}

// ScaleReward 确定性整数倍率计算（先递减，再乘金脉/宿敌加成）。
func ScaleReward(base uint64, diminishPct uint32, goldLeyline bool, goldBps uint32, rival bool, rivalBps uint32) uint64 {
	if base == 0 || diminishPct == 0 {
		return 0
	}
	v := (base * uint64(diminishPct)) / 100
	if v == 0 {
		return 0
	}
	if goldLeyline && goldBps > 10000 {
		v = (v * uint64(goldBps)) / 10000
	}
	if rival && rivalBps > 0 {
		v = (v * (10000 + uint64(rivalBps))) / 10000
	}
	return v
}

// StreakBountyJackpot 终结连胜悬赏:被终结者连胜 >= 3 且连胜期内击败过 >= 2 名不同对手才发。按被终结的连胜数分 3 / 5 / 8+ 三档:
// +100 / +200 / +350 帮贡、+3,000 / +6,000 / +10,000 银两;三档同为 +200 帮会资金、+20 战功。
func StreakBountyJackpot(endedStreak uint32, distinctOpponents uint32) BonusReward {
	if endedStreak < 3 || distinctOpponents < 2 {
		return BonusReward{}
	}
	bonus := BonusReward{GuildFunds: 200, Merit: 20}
	switch {
	case endedStreak >= 8:
		bonus.Contribution, bonus.Silver = 350, 10000
	case endedStreak >= 5:
		bonus.Contribution, bonus.Silver = 200, 6000
	default:
		bonus.Contribution, bonus.Silver = 100, 3000
	}
	return bonus
}

// BountyTierSpec 追杀令三档固定费用、10% 销毁税与入池赏金（严禁自由填金额）。
type BountyTierSpec struct {
	CostSilver      uint64
	CostGuildFunds  uint64
	TaxSilver       uint64
	PoolSilver      uint64
	RequiresOfficer bool
}

func ResolveBountyTier(rule *tablepb.GuildWarRuleTable, tier pb.GuildWarBountyTier) (BountyTierSpec, bool) {
	normalSilver := DefaultBountyNormalSilver
	heavySilver := DefaultBountyHeavySilver
	taxBps := DefaultBountyTaxBps
	pubFunds := DefaultBountyPublicFunds
	if rule != nil {
		if rule.GetBountyNormalSilver() > 0 {
			normalSilver = rule.GetBountyNormalSilver()
		}
		if rule.GetBountyHeavySilver() > 0 {
			heavySilver = rule.GetBountyHeavySilver()
		}
		if rule.GetBountyTaxBps() > 0 {
			taxBps = rule.GetBountyTaxBps()
		}
		if rule.GetBountyPublicFunds() > 0 {
			pubFunds = rule.GetBountyPublicFunds()
		}
	}
	switch tier {
	case pb.GuildWarBountyTier_GUILD_WAR_BOUNTY_TIER_NORMAL_SILVER:
		tax := (normalSilver * uint64(taxBps)) / 10000
		return BountyTierSpec{CostSilver: normalSilver, TaxSilver: tax, PoolSilver: normalSilver - tax}, true
	case pb.GuildWarBountyTier_GUILD_WAR_BOUNTY_TIER_HEAVY_SILVER:
		tax := (heavySilver * uint64(taxBps)) / 10000
		return BountyTierSpec{CostSilver: heavySilver, TaxSilver: tax, PoolSilver: heavySilver - tax}, true
	case pb.GuildWarBountyTier_GUILD_WAR_BOUNTY_TIER_GUILD_PUBLIC:
		return BountyTierSpec{CostGuildFunds: pubFunds, PoolSilver: DefaultBountyPublicSilverPool, RequiresOfficer: true}, true
	default:
		return BountyTierSpec{}, false
	}
}

// BountyHuntable 报告这张追杀令此刻能否由 hunterGuildID 的成员在 zoneID 接单结单(r2-gw#1):同区、ACTIVE 且未过期、
// 挂在全区江湖榜或就是本帮发的单。开战入口(追杀榜直打、直打活人自动挂钩)、追踪与结算第 7 步(行锁内)共用这一处判定。
func BountyHuntable(b *pb.GuildWarBountyRecord, zoneID uint32, hunterGuildID uint64, nowMs uint64) bool {
	return b != nil && b.GetZoneId() == zoneID &&
		b.GetStatus() == uint32(pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_ACTIVE) &&
		b.GetExpiresAtMs() > nowMs &&
		(b.GetPublicBoard() != 0 || b.GetIssuerGuildId() == hunterGuildID)
}

// BountyFacts 是结算第 7 步判定一张追杀令去向要用的本局事实。全部取自结算消息与开战时服务端冻结的上下文,
// 没有一项是客户端能改的值(r2-gw#1)。追杀局里目标是防守方首人(队友可以一起上),所以 TargetID 取防守方真人首人。
type BountyFacts struct {
	WarBattleKind   pb.GuildWarBattleKind
	ZoneID          uint32
	HunterGuildID   uint64 // 本局攻方帮(开战时冻结)
	HunterID        uint64 // 攻方真人首人
	TargetID        uint64 // 防守方真人首人
	HunterWon       bool
	TargetWon       bool
	CounterKillTear uint32
	NowMs           uint64 // 本局结束时刻:到期与否按它判
}

// BountyResolution 是一张追杀令在本局之后的去向。Touch=false 表示不动追杀令(本局其余结算照常)。
// 前五个状态字段是要写回 guild_war_bounty 的整行新值;其余是同一事务里要发生的转账。
type BountyResolution struct {
	Touch                 bool
	Status                uint32
	CounterKills          uint32
	LastCounterAttackerID uint64
	HunterPlayerID        uint64
	ResolvedAtMs          uint64
	OutcomeTag            uint32
	// RewardRecipientID 是这一局从追杀令拿奖励的人:追杀成功 = 猎手,反杀(含撕单那一次)= 目标。
	// RewardSilver 是他从托管里分到的银两(追杀成功 = 全部托管,撕单 = 一半,只反杀不撕单 = 0);
	// Bonus 是追杀成功 / 反杀追兵的额外奖励(BountyHuntBonus / BountyCounterKillBonus),帮会资金给他这一局所在的帮。
	// 托管份额与 Bonus.Silver 合成一条领赏指令(PayoutSilver),占一次当日领赏次数。
	RewardRecipientID uint64
	RewardSilver      uint64
	Bonus             BonusReward
	// 撕单时退给发布者的另一半:银两档退银两给发布者本人,公费档退帮会资金给发单帮(只会有一项非 0)。
	IssuerRefundSilver     uint64
	IssuerRefundGuildFunds uint64
}

// PayoutSilver 是这一局付给领赏人的全部银两:托管份额加反杀赏金。合成一条领赏指令,受每日领赏上限约束。
func (r BountyResolution) PayoutSilver() uint64 {
	return r.RewardSilver + r.Bonus.Silver
}

// MintedSilver 是 PayoutSilver 里系统新发的那部分,要占领赏人的周额度(WeeklySilverRule):反杀赏金,公费档再加托管份额
// (那笔赏金池是系统配给的)。银两档的托管是发布者自己掏的钱,只是转手,不占。tier 是这张追杀令的档位。
func (r BountyResolution) MintedSilver(tier uint32) uint64 {
	if tier == uint32(pb.GuildWarBountyTier_GUILD_WAR_BOUNTY_TIER_GUILD_PUBLIC) {
		return r.PayoutSilver()
	}
	return r.Bonus.Silver
}

// CounterKillTearOf 撕单所需的不同追兵反杀数:配表填了用配表,否则用默认值(rule 为 nil 同样回默认值)。
func CounterKillTearOf(rule *tablepb.GuildWarRuleTable) uint32 {
	if rule.GetBountyCounterKillTear() > 0 {
		return rule.GetBountyCounterKillTear()
	}
	return DefaultBountyCounterKillTear
}

// LeylineMaxBannerHPOf 是大旗的满旗势:配表填了用配表,否则用默认值。
func LeylineMaxBannerHPOf(rule *tablepb.GuildWarRuleTable) uint32 {
	if rule.GetLeylineMaxBannerHp() > 0 {
		return rule.GetLeylineMaxBannerHp()
	}
	return DefaultLeylineMaxBannerHP
}

// ResolveBounty 按追杀令行与本局事实给出去向(r2-gw#1 / r2-gw#2)。结算事务先按普通读调一次定计划、在锁序末尾锁住追杀令行
// 再调一次,两次结果不同就说明中间被别的结算或到期收尾改过,整笔重算。
//
// 只有「追杀局 + 同区 + 有接单资格 + ACTIVE 未过期 + 防守方首人就是目标」才动追杀令:
//   - 猎手胜:销单,托管全给猎手,另发追杀成功奖励(BountyHuntBonus);
//   - 目标胜且这名追兵与上一名反杀的不是同一人:反杀数 +1,目标拿反杀奖励(BountyCounterKillBonus);到撕单数则撕单 ——
//     托管的一半(向下取整)也给目标,其余退发布者:银两档退扣税后托管的另一半银两;公费档的赏金池是系统配给的、不是谁出的,
//     退的是发单帮实付资金的一半(按实付比例退,与销单时「资金换赏金」的比例一致,撕单不会让发单帮倒赚)。
//
// HunterWon / TargetWon 由调用方按「本方赢且本人没逃跑」给:追杀与反杀都得是本人打下来的。
func ResolveBounty(b *pb.GuildWarBountyRecord, f BountyFacts) BountyResolution {
	if f.WarBattleKind != pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_BOUNTY_HUNT || f.HunterID == 0 ||
		!BountyHuntable(b, f.ZoneID, f.HunterGuildID, f.NowMs) || b.GetTargetPlayerId() != f.TargetID {
		return BountyResolution{}
	}
	res := BountyResolution{
		Touch:                 true,
		Status:                b.GetStatus(),
		CounterKills:          b.GetCounterKills(),
		LastCounterAttackerID: b.GetLastCounterAttackerId(),
		HunterPlayerID:        b.GetHunterPlayerId(),
		ResolvedAtMs:          b.GetResolvedAtMs(),
	}
	switch {
	case f.HunterWon:
		res.Status = uint32(pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_COMPLETED)
		res.HunterPlayerID = f.HunterID
		res.ResolvedAtMs = f.NowMs
		res.OutcomeTag = BountyTagHunted
		res.RewardRecipientID = f.HunterID
		res.RewardSilver = b.GetEscrowSilver()
		res.Bonus = BountyHuntBonus
		return res
	case f.TargetWon && f.HunterID != b.GetLastCounterAttackerId():
		res.CounterKills++
		res.LastCounterAttackerID = f.HunterID
		res.RewardRecipientID = b.GetTargetPlayerId()
		res.Bonus = BountyCounterKillBonus
		if res.CounterKills < f.CounterKillTear {
			res.OutcomeTag = BountyTagCounterKill
			return res
		}
		res.Status = uint32(pb.GuildWarBountyStatus_GUILD_WAR_BOUNTY_STATUS_TORN_BY_TARGET)
		res.ResolvedAtMs = f.NowMs
		res.OutcomeTag = BountyTagTorn
		res.RewardSilver = b.GetEscrowSilver() / 2
		if b.GetTier() == uint32(pb.GuildWarBountyTier_GUILD_WAR_BOUNTY_TIER_GUILD_PUBLIC) {
			res.IssuerRefundGuildFunds = b.GetEscrowGuildFunds() - b.GetEscrowGuildFunds()/2
		} else {
			res.IssuerRefundSilver = b.GetEscrowSilver() - res.RewardSilver
		}
		return res
	}
	return BountyResolution{}
}

// BountyExpiryRefund 是一张 ACTIVE 追杀令到期时原路退回的本金(r2-gw#2):银两档退扣税后的托管银两给发布者本人
// (10% 税发单时已销毁,不退);公费档退发单时预扣的帮会资金给发单帮(系统配给的赏金池不是谁出的,不退)。
func BountyExpiryRefund(b *pb.GuildWarBountyRecord) (silver, guildFunds uint64) {
	if b.GetTier() == uint32(pb.GuildWarBountyTier_GUILD_WAR_BOUNTY_TIER_GUILD_PUBLIC) {
		return 0, b.GetEscrowGuildFunds()
	}
	return b.GetEscrowSilver(), 0
}

// WeeklySilverRule 是一个人每周从帮战拿系统新发银两的额度:SoftCap 以内全额,超出部分按 DiminishedPermyriad(万分比)折减,
// 到 HardCap 归零。数值与平时战斗的周额度取同一行配表(BattleProgressionRule 第 1 行),账各记各的:平时战斗记在场景服的玩家库,
// 帮战记在 guild_war_player_state.weekly_silver,结算不用跨服务。
//
// 为什么要有它:别的银两产出都有次数或周期封顶,帮战每场给 1,500–3,000 两、只靠同对手半小时递减,三座灵脉的守卫轮着打,
// 一个挂机脚本半小时就能刷出别人一整周的量。帮贡、战功、帮会资金不受它限制,一直打一直有。
type WeeklySilverRule struct {
	SoftCap             uint64
	DiminishedPermyriad uint64
	HardCap             uint64
}

// WeeklySilverRuleOf 把配表行换成额度。没有行就是 0 额度、一两不发;启动与热更校验保证行在(validateWarTables)。
func WeeklySilverRuleOf(row *tablepb.BattleProgressionRuleTable) WeeklySilverRule {
	return WeeklySilverRule{
		SoftCap:             row.GetWeeklySilverSoftCap(),
		DiminishedPermyriad: uint64(row.GetDiminishedRatePermyriad()),
		HardCap:             row.GetWeeklySilverHardCap(),
	}
}

// Credit 返回本周已入账 used 两时,再得 silver 两实际入账多少。
func (r WeeklySilverRule) Credit(used, silver uint64) uint64 {
	full := min(silver, r.SoftCap-min(r.SoftCap, used))
	return min(full+(silver-full)*r.DiminishedPermyriad/10000, r.HardCap-min(r.HardCap, used))
}

// BattleRewardInput 单局帮战结算输入（每方按胜负分别求单人基础奖励）。负与平同一档,所以不区分平局。
type BattleRewardInput struct {
	BattleKind      pb.GuildWarBattleKind
	Won             bool
	DiminishPercent uint32
	IsGoldLeyline   bool
	IsRivalGuild    bool
	IsFeudActive    bool
	GoldLeylineBps  uint32
	RivalryBonusBps uint32
	Rule            *tablepb.GuildWarRuleTable
}

type SideReward struct {
	Contribution uint64
	Silver       uint64
	GuildFunds   uint64
	Merit        uint64
}

// ComputeSideReward 计算进攻方或防守方单人基础帮战收益（不含连胜终结、破旗首功、追杀赏金）。基础档(帮贡 / 银两 / 帮会资金 / 战功):
//   - 真人帮战胜 80 / 3,000 / 400 / 30;真人帮战负或平 35 / 1,200 / 150 / 12(每人还要过防挂机门槛,见 EarnsBaseReward);
//   - 踢守旗阵 / 灵脉守卫胜 40 / 1,500 / 150 / 12;负全 0(打 AI 输了不给,免得挂机送分)。
//
// 帮贡、银两、战功是每人一份;帮会资金是这一方的帮这一局拿一份(调用方只在这一方有人拿到基础奖励时入账)。
func ComputeSideReward(in BattleRewardInput) SideReward {
	goldBps := in.GoldLeylineBps
	if goldBps == 0 {
		goldBps = DefaultGoldLeylineBps
	}
	rivalBps := in.RivalryBonusBps
	if rivalBps == 0 {
		rivalBps = DefaultRivalryBonusBps
	}
	hasRivalOrFeud := in.IsRivalGuild || in.IsFeudActive
	if in.IsFeudActive && DefaultFeudBonusBps > rivalBps {
		rivalBps = DefaultFeudBonusBps
	}
	isSiege := in.BattleKind == pb.GuildWarBattleKind_GUILD_WAR_BATTLE_KIND_GARRISON_SIEGE
	var baseContrib, baseSilver, baseFunds, baseMerit uint64
	switch {
	case isSiege && in.Won:
		baseContrib, baseSilver, baseFunds, baseMerit = 40, 1500, 150, 12
	case isSiege:
		return SideReward{}
	case in.Won:
		baseContrib, baseSilver, baseFunds, baseMerit = 80, 3000, 400, 30
	default:
		baseContrib, baseSilver, baseFunds, baseMerit = 35, 1200, 150, 12
	}
	return SideReward{
		Contribution: ScaleReward(baseContrib, in.DiminishPercent, in.IsGoldLeyline, goldBps, hasRivalOrFeud, rivalBps),
		Silver:       ScaleReward(baseSilver, in.DiminishPercent, in.IsGoldLeyline, goldBps, hasRivalOrFeud, rivalBps),
		GuildFunds:   ScaleReward(baseFunds, in.DiminishPercent, in.IsGoldLeyline, goldBps, hasRivalOrFeud, rivalBps),
		Merit:        ScaleReward(baseMerit, in.DiminishPercent, in.IsGoldLeyline, goldBps, hasRivalOrFeud, rivalBps),
	}
}

// BannerDelta 灵脉旗势变化与易主判定（每帮最多占领 1 座灵脉，已占 1 座破旗只发赏金不兼并）。
// …Before、AttackerOwnsOther 与 AttackerGuildGone 是算它时用的那份事务外快照,结算事务在行锁内逐项比对
// (前三项与 AttackerOwnsOther 在第 4 步 BasisHolds,r2-gw#3;AttackerGuildGone 在第 1 步锁攻方帮会行时)。
type BannerDelta struct {
	HPBefore          uint32
	OwnerBefore       uint64
	ShieldUntilBefore uint64
	AttackerOwnsOther bool
	// AttackerGuildGone:算它时攻方帮已解散(帮会行不在)。开战之后才解散的帮占不了灵脉,破旗与「已占别座」一样回归无主;
	// 否则解散事务释放完本帮灵脉之后,这一局又把灵脉判给一个不存在的帮,旗就永远插在一个查不到的帮会名下。
	AttackerGuildGone bool
	HPAfter           uint32
	OwnerAfter        uint64
	ShieldUntilAfter  uint64
	BrokeBanner       bool
	CapturedByWinner  bool
	// BreakBonus 破旗首功(BannerBreakBonus),给攻方首人与攻方帮;没破旗、或打空的是无主灵脉的守卫旗时为零值。
	// 攻方帮已解散时帮会资金那一项入不了账(帮会行不在)。
	BreakBonus BonusReward
}

// BasisHolds 报告结算事务里锁住的本区灵脉行是否仍是算出 d 的那份快照(r2-gw#3):目标灵脉的主人、旗势、护盾到期都没变,
// 攻方「是否已占着别的灵脉」也没变。不成立说明另一场结算抢先提交了,调用方回冲突、整笔重读重算。
func (d BannerDelta) BasisHolds(cur *pb.GuildWarLeylineRecord, attackerOwnsOther bool) bool {
	return cur != nil && cur.GetOwnerGuildId() == d.OwnerBefore && cur.GetBannerHp() == d.HPBefore &&
		cur.GetShieldUntilMs() == d.ShieldUntilBefore && attackerOwnsOther == d.AttackerOwnsOther
}

// FindLeylineBasis 从本区灵脉行里取出目标灵脉,并判攻方帮是否已占着别的灵脉。结算的事务外快照与事务内行锁共用这一处,
// 两边对「每帮限占 1 座」的判定因此同源。
func FindLeylineBasis(rows []*pb.GuildWarLeylineRecord, leylineID uint32, attackerGuildID uint64) (cur *pb.GuildWarLeylineRecord, attackerOwnsOther bool) {
	for _, lr := range rows {
		if lr.GetLeylineId() == leylineID {
			cur = lr
		} else if attackerGuildID != 0 && lr.GetOwnerGuildId() == attackerGuildID {
			attackerOwnsOther = true
		}
	}
	return cur, attackerOwnsOther
}

func ApplyBannerImpact(
	rule *tablepb.GuildWarRuleTable,
	nowMs uint64,
	currentOwner uint64,
	currentHP uint32,
	currentShieldUntil uint64,
	attackerGuildID uint64,
	attackerAlreadyOwnsOther bool,
	attackerGuildGone bool,
	attackerWon bool,
	isLivePvp bool,
	isGoldLeyline bool,
) BannerDelta {
	maxHP := LeylineMaxBannerHPOf(rule)
	initHP := DefaultLeylineCaptureInitHP
	shieldSec := DefaultLeylineShieldSec
	pvpDmg := DefaultPvpWinBannerDamage
	pvpHeal := DefaultPvpDefendBannerHeal
	siegeDmg := DefaultSiegeWinBannerDamage
	goldBps := DefaultGoldLeylineBps
	if rule != nil {
		if rule.GetLeylineCaptureInitHp() > 0 {
			initHP = rule.GetLeylineCaptureInitHp()
		}
		if rule.GetLeylineShieldSec() > 0 {
			shieldSec = rule.GetLeylineShieldSec()
		}
		if rule.GetPvpWinBannerDamage() > 0 {
			pvpDmg = rule.GetPvpWinBannerDamage()
		}
		if rule.GetPvpDefendBannerHeal() > 0 {
			pvpHeal = rule.GetPvpDefendBannerHeal()
		}
		if rule.GetSiegeWinBannerDamage() > 0 {
			siegeDmg = rule.GetSiegeWinBannerDamage()
		}
		if rule.GetGoldLeylineMultiplierBps() > 0 {
			goldBps = rule.GetGoldLeylineMultiplierBps()
		}
	}

	out := BannerDelta{
		HPBefore:          currentHP,
		OwnerBefore:       currentOwner,
		ShieldUntilBefore: currentShieldUntil,
		AttackerOwnsOther: attackerAlreadyOwnsOther,
		AttackerGuildGone: attackerGuildGone,
		HPAfter:           currentHP,
		OwnerAfter:        currentOwner,
		ShieldUntilAfter:  currentShieldUntil,
	}
	// 护盾期内旗势免疫扣减（仍可打架赚帮贡与连胜）。
	if nowMs < currentShieldUntil {
		return out
	}
	if !attackerWon {
		if isLivePvp && currentOwner != 0 {
			healed := currentHP + pvpHeal
			if healed > maxHP {
				healed = maxHP
			}
			out.HPAfter = healed
		}
		return out
	}

	dmg := siegeDmg
	if isLivePvp {
		dmg = pvpDmg
	}
	if isGoldLeyline && goldBps > 10000 {
		dmg = uint32((uint64(dmg) * uint64(goldBps)) / 10000)
	}
	if dmg >= currentHP {
		out.BrokeBanner = true
		if currentOwner != 0 {
			// 破旗首功只给打空敌帮战旗的一击。无主灵脉的守卫旗不算:未占领帮打空它拿到的是灵脉本身;已占别座的帮打空它,
			// 灵脉照旧无主、旗势重置 —— 若也发首功,就能对着同一座无主灵脉反复打空刷首功。
			out.BreakBonus = BannerBreakBonus
		}
		if attackerAlreadyOwnsOther || attackerGuildGone {
			// 已占 1 座：破旗只清敌旗并享破旗首功赏金，不兼并第 2 座。攻方帮已解散同样占不了，灵脉回归无主。
			out.OwnerAfter = 0
			out.HPAfter = initHP
			out.ShieldUntilAfter = 0
		} else {
			out.CapturedByWinner = true
			out.OwnerAfter = attackerGuildID
			out.HPAfter = initHP
			out.ShieldUntilAfter = nowMs + uint64(shieldSec)*1000
		}
	} else {
		out.HPAfter = currentHP - dmg
	}
	return out
}

// ValidateTables 校验 GuildWarRule、GuildWarMilestone 与银两周额度那一行配置（启动与热更共用）。
func ValidateTables() error {
	rule, _ := table.GuildWarRuleTableManagerInstance.FindById(RuleRowID)
	silverRule, _ := table.BattleProgressionRuleTableManagerInstance.FindById(WeeklySilverRuleRowID)
	return validateWarTables(
		rule,
		silverRule,
		table.GuildWarMilestoneTableManagerInstance.FindAll(),
		table.ItemTableManagerInstance.Exists,
		table.DungeonTableManagerInstance.FindById,
	)
}

func ValidateTablesIn(ts *table.TableSet) error {
	if ts == nil || ts.GuildWarRule == nil || ts.BattleProgressionRule == nil || ts.GuildWarMilestone == nil || ts.Item == nil || ts.Dungeon == nil {
		return errors.New("guild war tables: TableSet missing required managers")
	}
	rule, _ := ts.GuildWarRule.FindById(RuleRowID)
	silverRule, _ := ts.BattleProgressionRule.FindById(WeeklySilverRuleRowID)
	return validateWarTables(
		rule,
		silverRule,
		ts.GuildWarMilestone.FindAll(),
		ts.Item.Exists,
		ts.Dungeon.FindById,
	)
}

func validateWarTables(
	rule *tablepb.GuildWarRuleTable,
	silverRule *tablepb.BattleProgressionRuleTable,
	milestones []*tablepb.GuildWarMilestoneTable,
	itemExists func(uint32) bool,
	findDungeon func(uint32) (*tablepb.DungeonTable, bool),
) error {
	if rule == nil {
		return fmt.Errorf("GuildWarRule is missing the rule row id=%d", RuleRowID)
	}
	// 与场景服 ValidateWeeklySilverRule 同一口径:一份配表不会这边收下、那边拒绝。
	if silverRule == nil {
		return fmt.Errorf("BattleProgressionRule is missing the weekly silver row id=%d", WeeklySilverRuleRowID)
	}
	if silverRule.GetDiminishedRatePermyriad() > 10000 || silverRule.GetWeeklySilverHardCap() < silverRule.GetWeeklySilverSoftCap() {
		return fmt.Errorf("BattleProgressionRule id=%d has an invalid weekly silver allowance (soft=%d, permyriad=%d, hard=%d)", WeeklySilverRuleRowID,
			silverRule.GetWeeklySilverSoftCap(), silverRule.GetDiminishedRatePermyriad(), silverRule.GetWeeklySilverHardCap())
	}
	if rule.GetLeylineMaxBannerHp() == 0 || rule.GetLeylineCaptureInitHp() == 0 || rule.GetLeylineCaptureInitHp() > rule.GetLeylineMaxBannerHp() {
		return fmt.Errorf("GuildWarRule id=%d has an invalid leyline banner HP range (init=%d, max=%d)", RuleRowID, rule.GetLeylineCaptureInitHp(), rule.GetLeylineMaxBannerHp())
	}
	if rule.GetGarrisonMaxSlots() == 0 || rule.GetGarrisonMaxSlots() > 5 {
		return fmt.Errorf("GuildWarRule id=%d garrison_max_slots=%d is out of range (1..5)", RuleRowID, rule.GetGarrisonMaxSlots())
	}
	if rule.GetBountyTaxBps() >= 10000 {
		return fmt.Errorf("GuildWarRule id=%d bounty_tax_bps=%d must be less than 10000", RuleRowID, rule.GetBountyTaxBps())
	}
	if rule.GetBountyCounterKillTear() == 0 {
		return fmt.Errorf("GuildWarRule id=%d bounty_counter_kill_tear must be greater than 0", RuleRowID)
	}
	if _, ok := findDungeon(rule.GetBattleConfigId()); rule.GetBattleConfigId() == 0 || !ok {
		return fmt.Errorf("GuildWarRule id=%d battle_config_id=%d does not exist in the Dungeon table", RuleRowID, rule.GetBattleConfigId())
	}
	// 守卫模板缺怪物组时 battle 拒绝开局(不回落成通用野怪),无主灵脉就打不了,所以启动与热更时先拦住。
	for _, ley := range AllLeylines {
		if row, ok := findDungeon(ley.GuardianBattleConfigID); !ok || len(row.GetMonster()) == 0 {
			return fmt.Errorf("leyline id=%d guardian battle_config_id=%d must exist in the Dungeon table with a monster group", ley.ID, ley.GuardianBattleConfigID)
		}
	}
	if len(milestones) == 0 || len(milestones) > 8 {
		return fmt.Errorf("GuildWarMilestone row count=%d is out of range (1..8)", len(milestones))
	}
	ordered := append([]*tablepb.GuildWarMilestoneTable(nil), milestones...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].GetId() < ordered[j].GetId() })
	var prevMerit uint64
	for idx, row := range ordered {
		if row == nil || row.GetId() != uint32(idx+1) {
			return fmt.Errorf("GuildWarMilestone id must increase contiguously from 1")
		}
		if row.GetRequiredGuildMerit() <= prevMerit {
			return fmt.Errorf("GuildWarMilestone id=%d required_guild_merit=%d must be strictly increasing", row.GetId(), row.GetRequiredGuildMerit())
		}
		prevMerit = row.GetRequiredGuildMerit()
		if row.GetRewardItem1Id() != 0 && (!itemExists(row.GetRewardItem1Id()) || row.GetRewardItem1Count() == 0) {
			return fmt.Errorf("GuildWarMilestone id=%d reward_item1 is invalid", row.GetId())
		}
		if row.GetRewardItem2Id() != 0 && (!itemExists(row.GetRewardItem2Id()) || row.GetRewardItem2Count() == 0) {
			return fmt.Errorf("GuildWarMilestone id=%d reward_item2 is invalid", row.GetId())
		}
	}
	return nil
}
