package tournament

import (
	"sort"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	battlepb "proto/battle"
	matchpb "proto/match"
	tablepb "shared/generated/pb/table"
)

func TestNormalizeSquadName(t *testing.T) {
	display, norm, ok := NormalizeSquadName("  青云 剑派  ")
	require.True(t, ok)
	require.Equal(t, "青云 剑派", display)
	require.Equal(t, "青云剑派", norm)

	_, normA, okA := NormalizeSquadName("TeamOne")
	_, normB, okB := NormalizeSquadName("team one")
	require.True(t, okA && okB)
	require.Equal(t, normA, normB, "同季大小写与空格差异须归一化为同一唯一键")

	_, _, badShort := NormalizeSquadName("A")
	require.False(t, badShort)
	_, _, badLong := NormalizeSquadName("一二三四五六七八九十甲乙丙")
	require.False(t, badLong)
	_, _, badCtrl := NormalizeSquadName("青云\n派")
	require.False(t, badCtrl)
	_, _, badSpaces := NormalizeSquadName("  a  ")
	require.False(t, badSpaces)
}

func TestKnockoutBracketSizeAndSeeding(t *testing.T) {
	require.Equal(t, 0, KnockoutBracketSize(0, 16))
	require.Equal(t, 0, KnockoutBracketSize(1, 16))
	require.Equal(t, 2, KnockoutBracketSize(2, 16))
	require.Equal(t, 4, KnockoutBracketSize(3, 16))
	require.Equal(t, 4, KnockoutBracketSize(4, 16))
	require.Equal(t, 8, KnockoutBracketSize(5, 16))
	require.Equal(t, 8, KnockoutBracketSize(8, 16))
	require.Equal(t, 16, KnockoutBracketSize(9, 16))
	require.Equal(t, 16, KnockoutBracketSize(32, 16))
	require.Equal(t, 8, KnockoutBracketSize(16, 8))

	pairs8 := SeedPairs(8)
	require.Equal(t, [][2]int{{1, 8}, {4, 5}, {2, 7}, {3, 6}}, pairs8)
	require.Equal(t, 3, TotalKnockoutRounds(8))
	require.Equal(t, 4, TotalKnockoutRounds(16))

	require.Equal(t, uint32(9), RankForEliminatedRound(16, 1))
	require.Equal(t, uint32(5), RankForEliminatedRound(16, 2))
	require.Equal(t, uint32(3), RankForEliminatedRound(16, 3))
	require.Equal(t, uint32(2), RankForEliminatedRound(16, 4))
	require.Equal(t, uint32(2), RankForEliminatedRound(2, 1))
}

// standingsCase 是一支队的海选战绩,standingsOrder 用。
type standingsCase struct {
	squadID             uint64
	points, wins, draws uint32
	registeredMs        uint64
}

// standingsOrder 按 StandingsKey 升序、同键按战队 ID 升序排(积分榜翻页、排对阵树、定名次顺着索引读的就是这个顺序),回战队 ID。
func standingsOrder(registrationStartMs uint64, squads ...standingsCase) []uint64 {
	sort.Slice(squads, func(i, j int) bool {
		ki := StandingsKey(squads[i].points, squads[i].wins, squads[i].draws, squads[i].registeredMs, registrationStartMs)
		kj := StandingsKey(squads[j].points, squads[j].wins, squads[j].draws, squads[j].registeredMs, registrationStartMs)
		if ki != kj {
			return ki < kj
		}
		return squads[i].squadID < squads[j].squadID
	})
	ids := make([]uint64, len(squads))
	for i, sq := range squads {
		ids[i] = sq.squadID
	}
	return ids
}

func TestStandingsOrderAndDrawTieBreaker(t *testing.T) {
	require.Equal(t, []uint64{20, 10, 30, 40}, standingsOrder(0,
		standingsCase{squadID: 30, points: 9, wins: 3, draws: 0, registeredMs: 200},
		standingsCase{squadID: 10, points: 9, wins: 3, draws: 0, registeredMs: 100},
		standingsCase{squadID: 20, points: 10, wins: 3, draws: 1, registeredMs: 300},
		standingsCase{squadID: 40, points: 9, wins: 2, draws: 3, registeredMs: 50},
	))

	// 存活人数多胜
	require.Equal(t, 1, ResolveKnockoutDrawWinner(
		KnockoutTieMetrics{SquadID: 1, SeedRank: 1, SurvivingUnits: 2, RemainingHpBpsSum: 15000},
		KnockoutTieMetrics{SquadID: 2, SeedRank: 8, SurvivingUnits: 3, RemainingHpBpsSum: 12000},
	))
	// 存活相同比残血比例和
	require.Equal(t, 0, ResolveKnockoutDrawWinner(
		KnockoutTieMetrics{SquadID: 1, SeedRank: 8, SurvivingUnits: 2, RemainingHpBpsSum: 15000},
		KnockoutTieMetrics{SquadID: 2, SeedRank: 1, SurvivingUnits: 2, RemainingHpBpsSum: 14999},
	))
	// 均相同取种子高者
	require.Equal(t, 1, ResolveKnockoutDrawWinner(
		KnockoutTieMetrics{SquadID: 1, SeedRank: 4, SurvivingUnits: 2, RemainingHpBpsSum: 10000},
		KnockoutTieMetrics{SquadID: 2, SeedRank: 2, SurvivingUnits: 2, RemainingHpBpsSum: 10000},
	))
}

func TestCatalogRewardsAndLineupCodec(t *testing.T) {
	cat := DefaultFallback()
	require.True(t, cat.Rule().GetEnabled())
	require.Equal(t, uint32(3), cat.Rule().GetBattleTeamSize())
	require.Equal(t, uint32(4), cat.Rule().GetRosterMaxSize())

	champ := cat.RewardForPlacement(1, 6)
	require.NotNil(t, champ)
	require.Equal(t, uint32(matchpb.TournamentRewardTierKind_TOURNAMENT_REWARD_TIER_CHAMPION), champ.GetTierKind())
	att, raw, err := BuildMailAttachments(champ)
	require.NoError(t, err)
	require.NotEmpty(t, raw)
	require.Len(t, att.Currencies, 1)
	require.Equal(t, uint64(120000), att.Currencies[0].Amount)
	require.Len(t, att.Items, 4)
	require.Equal(t, uint32(3407), att.Items[3].ConfigId)
	require.Equal(t, uint32(3), att.Items[3].Count)

	part := cat.RewardForPlacement(25, 2)
	require.NotNil(t, part)
	require.Equal(t, uint32(matchpb.TournamentRewardTierKind_TOURNAMENT_REWARD_TIER_PARTICIPANT), part.GetTierKind())
	require.Nil(t, cat.RewardForPlacement(25, 1), "完赛不足2场不发参与保底")

	cheer := cat.CheerReward()
	require.NotNil(t, cheer)
	require.Equal(t, uint32(matchpb.TournamentRewardTierKind_TOURNAMENT_REWARD_TIER_CHEER), cheer.GetTierKind())

	encoded := EncodeLineup([]uint64{101, 202, 303})
	require.Equal(t, []uint64{101, 202, 303}, DecodeLineup(encoded))
	require.Nil(t, DecodeLineup([]byte{1, 2, 3}))
}

func TestV2Bo3LeylineDrawAndBoundGoldCurrency(t *testing.T) {
	// 16 强: R1(16队)/R2(8队) 为 BO1; R3(半决赛4队)/R4(决赛2队) 为 BO3
	require.Equal(t, uint32(1), BestOfForKnockout(16, 1, true))
	require.Equal(t, uint32(1), BestOfForKnockout(16, 2, true))
	require.Equal(t, uint32(3), BestOfForKnockout(16, 3, true))
	require.Equal(t, uint32(3), BestOfForKnockout(16, 4, true))
	require.Equal(t, uint32(1), BestOfForKnockout(16, 4, false))
	require.Equal(t, uint32(3), BestOfForKnockout(2, 1, true))

	// 五行灵脉抽签确定性且 3 局互不重复
	seq1 := DrawLeylines(1, 900001, 3)
	seq2 := DrawLeylines(1, 900001, 3)
	require.Len(t, seq1, 3)
	require.Equal(t, seq1, seq2)
	seen := map[int]bool{}
	for _, el := range seq1 {
		require.GreaterOrEqual(t, int(el), 1)
		require.LessOrEqual(t, int(el), 5)
		require.False(t, seen[int(el)], "BO3 三局灵脉不得重复")
		seen[int(el)] = true
	}
	encoded := EncodeLeylineSequence(seq1)
	require.Equal(t, seq1, DecodeLeylineSequence(encoded))
	require.Equal(t, seq1[0], LeylineForGame(seq1, 1))
	require.Equal(t, seq1[2], LeylineForGame(seq1, 3))

	// 锦标赛银两邮件附件必须使用不可交易绑定银两(CURRENCY_TYPE_BIND_GOLD=3), 严禁误发灵石(1)
	cat := DefaultFallback()
	att, _, err := BuildMailAttachments(cat.RewardForPlacement(1, 6))
	require.NoError(t, err)
	require.NotEmpty(t, att.Currencies)
	for _, c := range att.Currencies {
		require.Equal(t, uint32(3), c.CurrencyType)
	}
}

func TestV3EmblemsPredictionWeightsMvpAndThirdPlaceRewards(t *testing.T) {
	// 1. 队徽白名单与建队默认归一化
	norm0, ok0 := NormalizeEmblemID(0)
	require.True(t, ok0)
	require.Equal(t, uint32(1), norm0)
	norm8, ok8 := NormalizeEmblemID(8)
	require.True(t, ok8)
	require.Equal(t, uint32(8), norm8)
	_, bad9 := NormalizeEmblemID(9)
	require.False(t, bad9)
	require.False(t, IsValidEmblemID(0))
	require.True(t, IsValidEmblemID(5))

	// 2. 神机竞猜轮次权重: 16强=1, 8强=2, 半决赛=3, 季军战=3, 总决赛=5
	require.Equal(t, uint32(1), PredictionWeightForRound(16, 1, false))
	require.Equal(t, uint32(2), PredictionWeightForRound(16, 2, false))
	require.Equal(t, uint32(3), PredictionWeightForRound(16, 3, false))
	require.Equal(t, uint32(5), PredictionWeightForRound(16, 4, false))
	require.Equal(t, uint32(3), PredictionWeightForRound(16, 4, true))

	// 3. MVP 评定公式与确定性平局决胜
	mvp, ok := ComputeMatchMvp([]*battlepb.BattleSettlementData{
		{PlayerId: 2001, PlayerTeamIndex: 0, TotalDamageDealt: 10000, TotalHealingDone: 0, TotalControlsLanded: 1, IsDead: false},   // 100 + 0 + 60 + 120 + 180 = 460
		{PlayerId: 2002, PlayerTeamIndex: 0, TotalDamageDealt: 4000, TotalHealingDone: 8000, TotalControlsLanded: 2, IsDead: false}, // 40 + 100 + 120 + 120 + 180 = 560
		{PlayerId: 2003, PlayerTeamIndex: 1, TotalDamageDealt: 20000, TotalHealingDone: 0, TotalControlsLanded: 0, IsDead: true},    // 200 + 0 + 0 + 0 + 0 = 200
	}, 0)
	require.True(t, ok)
	require.Equal(t, uint64(2002), mvp.PlayerID)
	require.Equal(t, uint32(560), mvp.Score)

	// 4. 季军独立奖(Tier 8)与第4名四强奖(Tier 3)及神机竞猜奖(Tier 9)
	cat := DefaultFallback()
	third := cat.RewardForPlacement(3, 6)
	require.NotNil(t, third)
	require.Equal(t, uint32(matchpb.TournamentRewardTierKind_TOURNAMENT_REWARD_TIER_THIRD_PLACE), third.GetTierKind())
	fourth := cat.RewardForPlacement(4, 6)
	require.NotNil(t, fourth)
	require.Equal(t, uint32(matchpb.TournamentRewardTierKind_TOURNAMENT_REWARD_TIER_TOP4), fourth.GetTierKind())
	pred := cat.PredictionReward()
	require.NotNil(t, pred)
	require.Equal(t, uint32(matchpb.TournamentRewardTierKind_TOURNAMENT_REWARD_TIER_PREDICTION), pred.GetTierKind())
}

func TestV4LeylineBansHonorBitsAndHighlightClassification(t *testing.T) {
	// 1. 模块 H：禁选后抽取 3 条不重复灵脉且绝不含任何被禁灵脉；无禁时与 DrawLeylines 逐位一致
	require.Equal(t, DrawLeylines(1, 9001, 3), DrawLeylinesWithBans(1, 9001, 3, 0, 0))
	bannedSeq := DrawLeylinesWithBans(1, 9001, 3,
		battlepb.TournamentLeylineElement_TOURNAMENT_LEYLINE_METAL,
		battlepb.TournamentLeylineElement_TOURNAMENT_LEYLINE_FIRE)
	require.Len(t, bannedSeq, 3)
	seen := map[battlepb.TournamentLeylineElement]bool{}
	for _, e := range bannedSeq {
		require.NotEqual(t, battlepb.TournamentLeylineElement_TOURNAMENT_LEYLINE_METAL, e)
		require.NotEqual(t, battlepb.TournamentLeylineElement_TOURNAMENT_LEYLINE_FIRE, e)
		require.False(t, seen[e], "leyline must be distinct")
		seen[e] = true
	}
	// 双方同禁同一条灵脉时同样产出 3 条不重复剩余灵脉
	sameBanSeq := DrawLeylinesWithBans(1, 9001, 3,
		battlepb.TournamentLeylineElement_TOURNAMENT_LEYLINE_WATER,
		battlepb.TournamentLeylineElement_TOURNAMENT_LEYLINE_WATER)
	require.Len(t, sameBanSeq, 3)
	for _, e := range sameBanSeq {
		require.NotEqual(t, battlepb.TournamentLeylineElement_TOURNAMENT_LEYLINE_WATER, e)
	}

	// 2. 模块 J：海选与淘汰赛荣耀铭牌位图单调累加
	bits := ComputeQualifierHonorBits(0, 3, 3, 0, 2)
	require.Equal(t, HonorBitDebut|HonorBitStreak|HonorBitUnbeaten, bits)
	// 后续输球不撤销已点亮的不败金身（单调递增）
	bits = ComputeQualifierHonorBits(bits, 4, 3, 1, 2)
	require.NotZero(t, bits&HonorBitUnbeaten)
	bits = ComputeKnockoutSeriesHonorBits(bits, 3, 2, 1, false)
	require.NotZero(t, bits&HonorBitComeback)
	require.Zero(t, bits&HonorBitSweep)
	bits = ComputeKnockoutSeriesHonorBits(bits, 3, 2, 0, true)
	require.NotZero(t, bits&HonorBitSweep)
	require.NotZero(t, bits&HonorBitChampion)

	// 3. 模块 I：名局录标签与优先级
	tagF, prioF := ClassifyHighlightTag(false, 2, 2, 3, 2, 0)
	require.Equal(t, uint32(1), tagF)
	require.Equal(t, 0, prioF)
	tagBo3, prioBo3 := ClassifyHighlightTag(false, 1, 2, 3, 2, 1)
	require.Equal(t, uint32(2), tagBo3)
	require.Equal(t, 1, prioBo3)
	tag3rd, prio3rd := ClassifyHighlightTag(true, 2, 2, 3, 2, 0)
	require.Equal(t, uint32(3), tag3rd)
	require.Equal(t, 2, prio3rd)
	tagMvp, prioMvp := ClassifyHighlightTag(false, 1, 2, 1, 1, 0)
	require.Equal(t, uint32(4), tagMvp)
	require.Equal(t, 3, prioMvp)
}

// 领奖邮件在结算时冻结进奖励行的是指向配表单元格的令牌,不是文字(群仙问道赛设计 V1 第七节)。
// 令牌指向的两格缺一格,玩家就收到一封没字的信,所以 Build 拒绝。
func TestRewardMailTextIsTableTokenAndBuildRejectsEmptyText(t *testing.T) {
	title, body := RewardMailText(DefaultFallback().RewardForPlacement(1, 6))
	require.Equal(t, "@@i18n:tbl:TournamentReward:1:mail_title", title)
	require.Equal(t, "@@i18n:tbl:TournamentReward:1:mail_body", body)

	rule := DefaultFallback().Rule()
	_, err := Build(rule, []*tablepb.TournamentRewardTable{{Id: 1, MailTitle: "标题", MailBody: "正文"}})
	require.NoError(t, err)
	_, err = Build(rule, []*tablepb.TournamentRewardTable{{Id: 1, MailBody: "正文"}})
	require.ErrorContains(t, err, "must not be empty")
	_, err = Build(rule, []*tablepb.TournamentRewardTable{{Id: 1, MailTitle: "标题"}})
	require.ErrorContains(t, err, "must not be empty")
}

// 奖励档位视图只下发档位 ID、码和数值,档位说明由客户端按 tier_id 查 TournamentReward 表(本地化设计第八节)。
// 兜底目录的表行带着中文,视图里出现一个汉字,就是又有人把表里的文字抄进了应答。
func TestRewardTierViewsCarryNoDisplayText(t *testing.T) {
	views := DefaultFallback().RewardTierViews()
	require.NotEmpty(t, views)
	for _, view := range views {
		raw, err := protojson.Marshal(view)
		require.NoError(t, err)
		require.NotRegexp(t, `\p{Han}`, string(raw), "tier %d", view.GetTierId())
	}
}

// 不足 2 队不办淘汰赛:孤队没有名次,只按完赛场次拿参与保底,不能拿冠军档(策划 V1 2.2「M < 2」)。
func TestFinalRankWithoutKnockout(t *testing.T) {
	require.Equal(t, uint32(0), FinalRankWithoutKnockout(0, 1), "全季只有 1 支队:不排名次")
	require.Equal(t, uint32(17), FinalRankWithoutKnockout(16, 17), "16 强之外按种子顺位定档")
	require.Equal(t, uint32(0), FinalRankWithoutKnockout(16, 0), "种子非法不定档")

	cat := DefaultFallback()
	require.Nil(t, cat.RewardForPlacement(FinalRankWithoutKnockout(0, 1), 0), "孤队一场没打:什么都不发")
	floor := cat.RewardForPlacement(FinalRankWithoutKnockout(0, 1), cat.Rule().GetParticipationMinMatches())
	require.NotNil(t, floor)
	require.Equal(t, uint32(matchpb.TournamentRewardTierKind_TOURNAMENT_REWARD_TIER_PARTICIPANT), floor.GetTierKind(),
		"孤队完赛达标:只拿参与保底")
}

// 名次序键的每一级:积分 → 胜场 → 平局 → 报名早晚 → 战队 ID。积分超过 255 按 255 算(配置加载已挡住),报名时刻早于报名开始按 0 算。
func TestStandingsKeyOrder(t *testing.T) {
	const regStart = uint64(1_800_000_000_000)
	require.Equal(t, []uint64{8, 1, 6, 3, 9, 4, 7, 2, 5}, standingsOrder(regStart,
		standingsCase{squadID: 9, points: 9, wins: 3, draws: 0, registeredMs: regStart + 5_000},
		standingsCase{squadID: 3, points: 9, wins: 3, draws: 0, registeredMs: regStart + 5_000},
		standingsCase{squadID: 7, points: 9, wins: 2, draws: 3, registeredMs: regStart + 1},
		standingsCase{squadID: 1, points: 10, wins: 3, draws: 1, registeredMs: regStart + 900_000},
		standingsCase{squadID: 4, points: 9, wins: 2, draws: 3, registeredMs: regStart},
		standingsCase{squadID: 5, points: 0, wins: 0, draws: 0, registeredMs: regStart + 42*86_400_000},
		standingsCase{squadID: 2, points: 0, wins: 0, draws: 0, registeredMs: regStart - 1},
		standingsCase{squadID: 8, points: 300, wins: 0, draws: 0, registeredMs: regStart + 2},
		standingsCase{squadID: 6, points: 9, wins: 3, draws: 0, registeredMs: regStart + 4_999},
	))
}

// 竞猜榜键升序(同键按玩家 ID)必须等于:积分降序 → 命中场次降序 → 最后一次命中早的在前 → 玩家 ID 升序。
func TestPredictionBoardKeyOrdersTheBoard(t *testing.T) {
	const regStart = uint64(1_800_000_000_000)
	type predictor struct {
		playerID     uint64
		points, hits uint32
		lastHitMs    uint64
	}
	list := []predictor{
		{playerID: 5, points: 6, hits: 2, lastHitMs: regStart + 9_000},
		{playerID: 2, points: 6, hits: 2, lastHitMs: regStart + 9_000},
		{playerID: 9, points: 6, hits: 3, lastHitMs: regStart + 20_000},
		{playerID: 1, points: 0, hits: 0},
		{playerID: 7, points: 7, hits: 1, lastHitMs: regStart + 50_000},
		{playerID: 3, points: 6, hits: 2, lastHitMs: regStart + 8_000},
		{playerID: 4, points: 0, hits: 0},
	}
	want := append([]predictor(nil), list...)
	sort.Slice(want, func(i, j int) bool {
		a, b := want[i], want[j]
		if a.points != b.points {
			return a.points > b.points
		}
		if a.hits != b.hits {
			return a.hits > b.hits
		}
		if a.lastHitMs != b.lastHitMs {
			return a.lastHitMs < b.lastHitMs
		}
		return a.playerID < b.playerID
	})
	got := append([]predictor(nil), list...)
	sort.Slice(got, func(i, j int) bool {
		ki := PredictionBoardKey(got[i].points, got[i].hits, got[i].lastHitMs, regStart)
		kj := PredictionBoardKey(got[j].points, got[j].hits, got[j].lastHitMs, regStart)
		if ki != kj {
			return ki < kj
		}
		return got[i].playerID < got[j].playerID
	})
	for i := range want {
		require.Equal(t, want[i].playerID, got[i].playerID, "第 %d 名", i+1)
	}
}

// 海选打满场次的最高积分超过 255 时拒绝加载:名次序键里积分只占 8 位,超了会把不同战绩编成同一个键。
func TestBuildRejectsQualifierPointsThatOverflowTheStandingsKey(t *testing.T) {
	base := DefaultFallback()
	rewards := make([]*tablepb.TournamentRewardTable, 0, len(base.rewardsByID))
	for _, r := range base.rewardsByID {
		rewards = append(rewards, r)
	}
	rule := proto.Clone(base.Rule()).(*tablepb.TournamentRuleTable)
	rule.QualifierMaxMatches, rule.QualifierWinPoints = 85, 3
	_, err := Build(rule, rewards)
	require.NoError(t, err, "85 场 × 3 分 = 255 正好放得下")
	rule.QualifierMaxMatches = 86
	_, err = Build(rule, rewards)
	require.Error(t, err, "86 场 × 3 分 = 258 放不下")
}
