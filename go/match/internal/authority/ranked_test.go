package authority

import (
	"context"
	"database/sql"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"match/internal/ranked"
	battlepb "proto/battle"
	kafkapb "proto/contracts/kafka"
	pb "proto/match"

	"github.com/stretchr/testify/require"
)

func TestEvaluateRankedParticipation(t *testing.T) {
	t.Run("zero rounds never participates", func(t *testing.T) {
		fact := &battlepb.BattleParticipationFact{PlayerId: 1, EnteredRoom: true, ManualActionAccepted: true}
		require.False(t, evaluateRankedParticipation(fact, nil, 0, true))
	})

	t.Run("fled never participates even with manual action", func(t *testing.T) {
		fact := &battlepb.BattleParticipationFact{PlayerId: 1, EnteredRoom: true, ManualActionAccepted: true}
		st := &battlepb.BattleSettlementData{PlayerId: 1, Fled: true, Participated: true, ManualActionRounds: 3, EffectiveCombatContribution: true}
		require.False(t, evaluateRankedParticipation(fact, st, 3, true))
	})

	t.Run("fast win with manual action or explicit auto qualifies", func(t *testing.T) {
		fact := &battlepb.BattleParticipationFact{PlayerId: 1, EnteredRoom: true, ManualActionAccepted: true}
		require.True(t, evaluateRankedParticipation(fact, &battlepb.BattleSettlementData{PlayerId: 1}, 1, true))
		autoFact := &battlepb.BattleParticipationFact{PlayerId: 1, EnteredRoom: true, ExplicitAutoEnabled: true}
		require.True(t, evaluateRankedParticipation(autoFact, &battlepb.BattleSettlementData{PlayerId: 1}, 2, true))
	})

	t.Run("loss or draw blocks auto feeding and short afk games", func(t *testing.T) {
		autoFact := &battlepb.BattleParticipationFact{PlayerId: 1, EnteredRoom: true, ExplicitAutoEnabled: true}
		require.False(t, evaluateRankedParticipation(autoFact, &battlepb.BattleSettlementData{
			PlayerId: 1, ManualActionRounds: 0, EffectiveCombatContribution: true,
		}, 4, false))

		shortManual := &battlepb.BattleParticipationFact{PlayerId: 1, EnteredRoom: true, ManualActionAccepted: true}
		require.False(t, evaluateRankedParticipation(shortManual, &battlepb.BattleSettlementData{
			PlayerId: 1, ManualActionRounds: 2, EffectiveCombatContribution: true,
		}, 2, false))
		require.False(t, evaluateRankedParticipation(shortManual, &battlepb.BattleSettlementData{
			PlayerId: 1, ManualActionRounds: 2, EffectiveCombatContribution: false,
		}, 3, false))

		// 打满 3 回合、2 回合手动且有有效贡献的负/平局正常计入赛季场次
		require.True(t, evaluateRankedParticipation(shortManual, &battlepb.BattleSettlementData{
			PlayerId: 1, ManualActionRounds: 2, EffectiveCombatContribution: true,
		}, 3, false))
	})

	t.Run("entered room plus no action opportunity still qualifies on loss", func(t *testing.T) {
		fact := &battlepb.BattleParticipationFact{PlayerId: 1, EnteredRoom: true, NoActionOpportunity: true}
		require.True(t, evaluateRankedParticipation(fact, &battlepb.BattleSettlementData{PlayerId: 1}, 1, false))
	})

	t.Run("afk without entering room or action does not qualify", func(t *testing.T) {
		fact := &battlepb.BattleParticipationFact{PlayerId: 1, EnteredRoom: false, ExplicitAutoEnabled: true}
		require.False(t, evaluateRankedParticipation(fact, &battlepb.BattleSettlementData{PlayerId: 1, ManualActionRounds: 3, EffectiveCombatContribution: true}, 5, true))
		fact2 := &battlepb.BattleParticipationFact{PlayerId: 1, EnteredRoom: true}
		require.False(t, evaluateRankedParticipation(fact2, &battlepb.BattleSettlementData{PlayerId: 1, ManualActionRounds: 3, EffectiveCombatContribution: true}, 5, false))
	})

	t.Run("falls back to settlement participated flag when fact absent", func(t *testing.T) {
		require.True(t, evaluateRankedParticipation(nil, &battlepb.BattleSettlementData{PlayerId: 1, Participated: true}, 2, true))
		require.True(t, evaluateRankedParticipation(nil, &battlepb.BattleSettlementData{
			PlayerId: 1, Participated: true, ManualActionRounds: 2, EffectiveCombatContribution: true,
		}, 3, false))
		require.False(t, evaluateRankedParticipation(nil, &battlepb.BattleSettlementData{PlayerId: 1, Participated: true}, 2, false))
		require.False(t, evaluateRankedParticipation(nil, &battlepb.BattleSettlementData{PlayerId: 1, Participated: false}, 3, true))
	})
}

func TestRankedTierCrossingAndEffectiveDefaultTalisman(t *testing.T) {
	cat := ranked.DefaultFallback()
	require.Equal(t, pb.RankedTier_RANKED_TIER_UNSPECIFIED, cat.TierFor(160000, false))
	require.Equal(t, pb.RankedTier_RANKED_TIER_CHUSHI, cat.TierFor(150000, true))
	require.Equal(t, pb.RankedTier_RANKED_TIER_CHUSHI, cat.TierFor(151999, true))
	require.Equal(t, pb.RankedTier_RANKED_TIER_QINGFENG, cat.TierFor(152000, true))
	require.Equal(t, pb.RankedTier_RANKED_TIER_QINGFENG, cat.TierFor(159999, true))
	require.Equal(t, pb.RankedTier_RANKED_TIER_YUNZHANG, cat.TierFor(160000, true))
	require.Equal(t, pb.RankedTier_RANKED_TIER_TIANSHU, cat.TierFor(172000, true))
	require.Equal(t, pb.RankedTier_RANKED_TIER_WUSHUANG, cat.TierFor(185000, true))

	prefs := &pb.MatchRankedPlayerPrefsRecord{PlayerId: 1}
	rewards := []*pb.MatchRankedRewardRecord{
		{PlayerId: 1, SeasonId: 1, RewardKind: uint32(pb.RankedRewardKind_RANKED_REWARD_TALISMAN), ItemCode: "s1_qingyun_talisman"},
		{PlayerId: 1, SeasonId: 2, RewardKind: uint32(pb.RankedRewardKind_RANKED_REWARD_TALISMAN), ItemCode: "s2_qingyun_talisman"},
		{PlayerId: 1, SeasonId: 2, RewardKind: uint32(pb.RankedRewardKind_RANKED_REWARD_WIN_MILESTONE), ItemCode: "s2_win_milestone_6"},
	}
	eff := effectiveCosmeticLoadout(prefs, rewards)
	require.Equal(t, "s2_qingyun_talisman", eff.GetEquippedTalismanCode(), "未显式隐藏且未手选时默认挂最新青云玉符")
	require.True(t, ownsTitleRewardCode(rewards, "s2_win_milestone_6"), "6 胜锋芒称号必须可作为称号栏装备")
	require.False(t, ownsTitleRewardCode(rewards, "s2_unknown_title"))

	rawHidden, err := proto.Marshal(&pb.RankedCosmeticLoadout{HideTalisman: true})
	require.NoError(t, err)
	prefs.CosmeticLoadout = rawHidden
	effHidden := effectiveCosmeticLoadout(prefs, rewards)
	require.Empty(t, effHidden.GetEquippedTalismanCode(), "显式隐藏玉符后必须保持空串")

	// V2 封榜段位徽章与称号起发线：云章起发
	_, okChushi := rankedHonorTierCode(pb.RankedTier_RANKED_TIER_CHUSHI)
	_, okQingfeng := rankedHonorTierCode(pb.RankedTier_RANKED_TIER_QINGFENG)
	codeYunzhang, okYunzhang := rankedHonorTierCode(pb.RankedTier_RANKED_TIER_YUNZHANG)
	codeTianshu, okTianshu := rankedHonorTierCode(pb.RankedTier_RANKED_TIER_TIANSHU)
	codeWushuang, okWushuang := rankedHonorTierCode(pb.RankedTier_RANKED_TIER_WUSHUANG)
	require.False(t, okChushi)
	require.False(t, okQingfeng)
	require.True(t, okYunzhang)
	require.Equal(t, "yunzhang", codeYunzhang)
	require.True(t, okTianshu)
	require.Equal(t, "tianshu", codeTianshu)
	require.True(t, okWushuang)
	require.Equal(t, "wushuang", codeWushuang)

	var nilStore *Store
	info := nilStore.toSeasonInfo(&pb.MatchRankedSeasonRecord{SeasonId: 1, SeasonKey: "s1", RuleVersion: 2})
	require.Equal(t, uint32(152000), info.GetTierQingfengCenti())
	require.Equal(t, uint32(160000), info.GetTierYunzhangCenti())
	require.Equal(t, uint32(172000), info.GetTierTianshuCenti())
	require.Equal(t, uint32(185000), info.GetTierWushuangCenti())
	require.Equal(t, uint32(6), info.GetMilestoneWinMatches())

	summary := nilStore.toPlayerSeasonSummary(&pb.MatchRankedPlayerSeasonRecord{
		SeasonId:         1,
		Qualified:        true,
		RatingCenti:      162000,
		CurrentWinStreak: 4,
		BestWinStreak:    6,
	}, "s1")
	require.Equal(t, uint32(4), summary.GetCurrentWinStreak())
	require.Equal(t, uint32(6), summary.GetBestWinStreak())
}

func TestRankedV6RivalryAndFeaturedBuildHelpers(t *testing.T) {
	// 宿敌复仇判定：无历史交手不触发；上次告负或净负触发；连胜压制不触发。
	require.False(t, isRivalryRevengeTarget(nil))
	require.False(t, isRivalryRevengeTarget(&pb.MatchRankedRivalryRecord{Wins: 0, Losses: 0}))
	require.True(t, isRivalryRevengeTarget(&pb.MatchRankedRivalryRecord{Wins: 2, Losses: 1, LastOutcome: 2}))
	require.True(t, isRivalryRevengeTarget(&pb.MatchRankedRivalryRecord{Wins: 1, Losses: 2, LastOutcome: 1}))
	require.False(t, isRivalryRevengeTarget(&pb.MatchRankedRivalryRecord{Wins: 2, Losses: 1, LastOutcome: 1}))

	// 宿敌战绩递增与对手名保留
	r1 := nextRivalryRecord(1, 101, 201, "玄烈", nil, false, false, 8801, 1000)
	require.Equal(t, uint32(0), r1.Wins)
	require.Equal(t, uint32(1), r1.Losses)
	require.Equal(t, uint32(2), r1.LastOutcome)
	require.Equal(t, uint32(1), r1.DecidedBattles)
	require.True(t, isRivalryRevengeTarget(r1))

	r2 := nextRivalryRecord(1, 101, 201, "", r1, false, true, 8802, 2000)
	require.Equal(t, "玄烈", r2.OpponentName)
	require.Equal(t, uint32(1), r2.Wins)
	require.Equal(t, uint32(1), r2.Losses)
	require.Equal(t, uint32(1), r2.LastOutcome)
	require.Equal(t, uint32(2), r2.DecidedBattles)
	require.False(t, isRivalryRevengeTarget(r2))
	r3 := nextRivalryRecord(1, 101, 201, "", r2, true, false, 8803, 3000)
	require.Equal(t, uint32(1), r3.Draws)
	require.Equal(t, uint32(2), r3.DecidedBattles, "平局不算分出胜负")

	// 流派归一键规范化：乱序、重复、超 4 招与零值归一化，保证同套配招聚合到同一行。
	keyA, csvA, normA := canonicalBuildKey(101, 3, []uint32{10018, 10002, 10018, 0, 10041, 10021, 10055})
	keyB, csvB, normB := canonicalBuildKey(101, 3, []uint32{10002, 10041, 10021, 10018})
	require.Equal(t, "101:3:10002,10018,10021,10041", keyA)
	require.Equal(t, keyA, keyB)
	require.Equal(t, "10002,10018,10021,10041", csvA)
	require.Equal(t, csvA, csvB)
	require.Equal(t, []uint32{10002, 10018, 10021, 10041}, normA)
	require.Equal(t, normA, normB)
	require.Equal(t, normA, parseCoreSkillIDs(csvA))

	emptyKey, _, _ := canonicalBuildKey(0, 0, nil)
	require.Empty(t, emptyKey)
}

func TestRankedFeaturedCacheSingleFlightAndSeasonInvalidation(t *testing.T) {
	nowTime := time.Unix(1_700_000_000, 0)
	cache := rankedFeaturedCache{nowFn: func() time.Time { return nowTime }}

	var fetches atomic.Int32
	gate := make(chan struct{})
	fetch := func(season uint32) ([]*pb.RankedFeaturedBuildView, error) {
		fetches.Add(1)
		<-gate
		return []*pb.RankedFeaturedBuildView{
			{BuildKey: "101:3:1001", SeasonSealId: 101, FeaturedBattleId: uint64(season) * 100, Wins: 5},
		}, nil
	}

	// 8 个并发请求落在同一缓存失效窗口时由 SingleFlight 合并为 1 次回源。
	var wg sync.WaitGroup
	results := make([][]*pb.RankedFeaturedBuildView, 8)
	for i := range results {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			got, err := cache.Load(1, 5, func() ([]*pb.RankedFeaturedBuildView, error) { return fetch(1) })
			require.NoError(t, err)
			results[idx] = got
		}(i)
	}
	close(gate)
	wg.Wait()
	require.Equal(t, int32(1), fetches.Load(), "并发请求必须由 SingleFlight 合并为 1 次回源")
	require.Len(t, results[0], 1)
	// 调用方修改返回切片元素不得污染缓存副本。
	results[0][0].Wins = 999
	cached, err := cache.Load(1, 5, func() ([]*pb.RankedFeaturedBuildView, error) {
		fetches.Add(1)
		return nil, nil
	})
	require.NoError(t, err)
	require.Equal(t, int32(1), fetches.Load(), "TTL 内命中缓存不回源")
	require.Equal(t, uint32(5), cached[0].Wins, "缓存深拷贝必须隔离调用方篡改")

	// 切换赛季立即失效重查，不跨季复用旧数据。
	s2, err := cache.Load(2, 5, func() ([]*pb.RankedFeaturedBuildView, error) {
		fetches.Add(1)
		return []*pb.RankedFeaturedBuildView{{BuildKey: "201:4:2002", FeaturedBattleId: 200}}, nil
	})
	require.NoError(t, err)
	require.Equal(t, int32(2), fetches.Load())
	require.Equal(t, uint64(200), s2[0].FeaturedBattleId)

	// 超过 5 秒 TTL 自动过期刷新；显式 Invalidate 也立即失效。
	nowTime = nowTime.Add(featuredBuildsCacheTTL)
	_, err = cache.Load(2, 5, func() ([]*pb.RankedFeaturedBuildView, error) {
		fetches.Add(1)
		return []*pb.RankedFeaturedBuildView{{BuildKey: "201:4:2002", FeaturedBattleId: 201}}, nil
	})
	require.NoError(t, err)
	require.Equal(t, int32(3), fetches.Load())

	cache.Invalidate()
	_, err = cache.Load(2, 5, func() ([]*pb.RankedFeaturedBuildView, error) {
		fetches.Add(1)
		return []*pb.RankedFeaturedBuildView{{BuildKey: "201:4:2002", FeaturedBattleId: 202}}, nil
	})
	require.NoError(t, err)
	require.Equal(t, int32(4), fetches.Load())
}

func TestCollectFeaturedBuildAggregatesOneBattle(t *testing.T) {
	builds := make(map[string]*pb.MatchRankedFeaturedBuildRecord)
	stWinnerHigh := &battlepb.BattleSettlementData{
		PlayerDisplayName: "高段甲",
		FinalSeasonSealId: 101,
		StarterPetTableId: 18,
		CoreSkillIds:      []uint32{1002, 1001},
	}
	stWinnerTieLowerID := &battlepb.BattleSettlementData{
		PlayerDisplayName: "同分乙",
		FinalSeasonSealId: 101,
		StarterPetTableId: 18,
		CoreSkillIds:      []uint32{1001, 1002},
	}
	stLoser := &battlepb.BattleSettlementData{
		PlayerDisplayName: "败者丙",
		FinalSeasonSealId: 101,
		StarterPetTableId: 18,
		CoreSkillIds:      []uint32{1001, 1002},
	}
	collectFeaturedBuild(builds, 152000, 200, stWinnerHigh, 175000, true)
	collectFeaturedBuild(builds, 152000, 100, stWinnerTieLowerID, 175000, true)
	collectFeaturedBuild(builds, 152000, 300, stLoser, 180000, false)

	list := featuredBuildsOfBattle(builds, 9001, 3, 12, 5000)
	require.Len(t, list, 1, "同局乱序同套配招必须合并成一个流派")
	b := list[0]
	require.Equal(t, "101:18:1001,1002", b.BuildKey)
	require.Equal(t, uint32(3), b.Appearances)
	require.Equal(t, uint32(2), b.Wins)
	require.Equal(t, uint32(2), b.HighTierWins)
	require.Equal(t, uint64(100), b.FeaturedPlayerId, "同分胜者按较小 player_id 确定性决胜;败者分再高也不当代表")
	require.Equal(t, "同分乙", b.FeaturedPlayerName)
	require.Equal(t, uint64(9001), b.FeaturedBattleId)
}

// 一批合并几局同一个新流派:计数一局不漏;代表战报取分数最高、确有正文的那一局,正文引用数跟着换。
func TestFoldFeaturedBuildsCountsEveryBattleAndPinsTheBestReport(t *testing.T) {
	delta := func(battleID uint64, rating int64) *pb.MatchRankedFeaturedBuildRecord {
		return &pb.MatchRankedFeaturedBuildRecord{SeasonId: 7, BuildKeyHigh: 1, BuildKeyLow: 2, BuildKey: "101:18:1001", Appearances: 2, Wins: 1,
			FeaturedBattleId: battleID, FeaturedPlayerId: battleID + 1, FeaturedRatingCenti: rating}
	}
	totals := map[featuredBuildID]*pb.MatchRankedFeaturedBuildRecord{}
	refs := foldFeaturedBuilds(totals, []*pb.MatchRankedFeaturedBuildRecord{delta(10, 160000), delta(20, 170000), delta(30, 190000), delta(40, 165000)},
		map[uint64]bool{10: true, 20: true, 40: true}) // 30 没有战报正文
	total := totals[featuredBuildID{seasonID: 7, keyHigh: 1, keyLow: 2}]
	require.Equal(t, uint32(8), total.Appearances)
	require.Equal(t, uint32(4), total.Wins)
	require.Equal(t, uint64(20), total.FeaturedBattleId)
	require.Equal(t, uint64(21), total.FeaturedPlayerId)
	require.Equal(t, map[uint64]int64{10: 0, 20: 1}, refs)
}

func TestIsEligibleRankedRematchFormation(t *testing.T) {
	valid := &pb.MatchFormationRecord{
		BattleId:       9001,
		Mode:           uint32(pb.MatchMode_MATCH_MODE_PVP_TEAM),
		RankedSeasonId: 1,
		State:          4,
		Members: []*pb.MatchFormationMember{
			{PlayerId: 101, TeamIndex: 0},
			{PlayerId: 202, TeamIndex: 1},
		},
	}
	require.True(t, isEligibleRankedRematchFormation(valid, 101, 202))
	require.True(t, isEligibleRankedRematchFormation(valid, 202, 101))
	require.False(t, isEligibleRankedRematchFormation(valid, 101, 303), "陌生人不得伪造再战")
	require.False(t, isEligibleRankedRematchFormation(nil, 101, 202))

	aborted := proto.Clone(valid).(*pb.MatchFormationRecord)
	aborted.State = 5
	require.False(t, isEligibleRankedRematchFormation(aborted, 101, 202), "作废局不得发起不服再战")

	unranked := proto.Clone(valid).(*pb.MatchFormationRecord)
	unranked.RankedSeasonId = 0
	require.False(t, isEligibleRankedRematchFormation(unranked, 101, 202), "非正式排位不得发起不服再战")

	sameTeam := proto.Clone(valid).(*pb.MatchFormationRecord)
	sameTeam.Members[1].TeamIndex = 0
	require.False(t, isEligibleRankedRematchFormation(sameTeam, 101, 202), "同队成员不得发起不服再战")

	team2v2 := proto.Clone(valid).(*pb.MatchFormationRecord)
	team2v2.Members = append(team2v2.Members, &pb.MatchFormationMember{PlayerId: 303, TeamIndex: 0}, &pb.MatchFormationMember{PlayerId: 404, TeamIndex: 1})
	require.False(t, isEligibleRankedRematchFormation(team2v2, 101, 202), "非 1V1 不得发起 1V1 不服再战")
}

// 三局同一个全新流派,一批只并两局:同一批里首次出现的两局、隔一批的第三局都要计上;并完的局销掉待了结行,再并一遍什么都不变。
func TestRankedTiDBFeaturedBuildsMergeAcrossBatches(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	defer func(n int) { featuredBuildMergeBattles = n }(featuredBuildMergeBattles)
	featuredBuildMergeBattles = 2
	_, err := s.EnsureActiveSeason(ctx)
	require.NoError(t, err)
	for i, rating := range []int64{160000, 170000, 165000} {
		battleID := uint64(9001 + i)
		builds := make(map[string]*pb.MatchRankedFeaturedBuildRecord)
		collectFeaturedBuild(builds, 152000, 101, &battlepb.BattleSettlementData{
			PlayerDisplayName: "问道甲",
			FinalSeasonSealId: 101,
			StarterPetTableId: 18,
			CoreSkillIds:      []uint32{1002, 1001},
		}, rating, true)
		insertPendingFixture(t, s, "match_battle_report", &pb.MatchBattleReportRecord{BattleId: battleID, RefCount: 1})
		commitRanked(t, s, func(tx *sql.Tx) error {
			return settleRankedBattleTx(ctx, tx, battleID, 1, featuredBuildsOfBattle(builds, battleID, 1, 8, uint64(1000+i)))
		})
	}

	for round := 0; round < 2; round++ {
		require.NoError(t, s.mergeFeaturedBuilds(ctx))
		require.Zero(t, countRows(t, s, "SELECT COUNT(*) FROM match_ranked_unsettled"))
		got, err := loadTopFeaturedBuildsQuery(ctx, s.DB, 1, 5)
		require.NoError(t, err)
		require.Len(t, got, 1)
		require.Equal(t, "101:18:1001,1002", got[0].BuildKey)
		require.Equal(t, uint32(3), got[0].Appearances)
		require.Equal(t, uint32(3), got[0].Wins)
		require.Equal(t, uint32(3), got[0].HighTierWins)
		require.Equal(t, []uint32{1001, 1002}, got[0].CoreSkillIds)
		require.Equal(t, uint64(9002), got[0].FeaturedBattleId, "代表战报取分数最高的一局")
		for battleID, refs := range map[uint64]int{9001: 1, 9002: 2, 9003: 1} {
			require.Equal(t, refs, countRows(t, s, "SELECT ref_count FROM match_battle_report WHERE battle_id=?", battleID), "battle=%d", battleID)
		}
	}
}

// 论剑大厅的读在带写者围栏的池上走一遍:不带往季历史、带往季历史各一次。
//
// 来由是 2026-12-10 事故 B3:LoadRankedProfile 原先开只读事务,围栏在事务里占写者槽位,库拒绝(MySQL 1792),打开论剑面板就报错。
// 这个函数当时没有任何测试,只有起服点到面板才看得到。testStore 给的 s.DB 与线上是同一种池:谁再给这条读套上只读事务,
// 围栏驱动在开事务时回 ErrReadOnlyTxOnWriterPool,这里就红。第一次调用时赛季表是空的,顺带走到惰性建 S1 的那笔写事务。
func TestRankedTiDBLoadProfileOnFencedWriterPool(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	for _, includeHistory := range []bool{false, true} {
		resp, err := s.LoadRankedProfile(ctx, 9120001, includeHistory)
		require.NoError(t, err, "includeHistory=%v", includeHistory)
		require.Equal(t, "s1", resp.GetCurrentSeason().GetSeasonKey(), "includeHistory=%v", includeHistory)
		require.Equal(t, uint32(1), resp.GetCurrentProgress().GetSeasonId(), "includeHistory=%v", includeHistory)
		require.NotNil(t, resp.GetSelectedPresets(), "includeHistory=%v", includeHistory)
	}
}

// 大厅宿敌榜:先看分出胜负的场数,再看最近交手;别的赛季、别人的账不算。
func TestRankedTiDBTopRivalsByDecidedBattles(t *testing.T) {
	s := testStore(t)
	for _, rec := range []*pb.MatchRankedRivalryRecord{
		{SeasonId: 1, PlayerId: 11, OpponentId: 21, Wins: 1, Losses: 1, DecidedBattles: 2, UpdatedMs: 30},
		{SeasonId: 1, PlayerId: 11, OpponentId: 22, Wins: 3, Losses: 1, DecidedBattles: 4, UpdatedMs: 10},
		{SeasonId: 1, PlayerId: 11, OpponentId: 23, Losses: 2, DecidedBattles: 2, UpdatedMs: 40},
		{SeasonId: 1, PlayerId: 11, OpponentId: 24, Draws: 9, UpdatedMs: 50},
		{SeasonId: 2, PlayerId: 11, OpponentId: 25, Wins: 9, DecidedBattles: 9, UpdatedMs: 60},
		{SeasonId: 1, PlayerId: 12, OpponentId: 26, Wins: 9, DecidedBattles: 9, UpdatedMs: 60},
	} {
		insertPendingFixture(t, s, "match_ranked_rivalry", rec)
	}
	rivals, err := loadTopRivals(t.Context(), s.DB, 1, 11, 3)
	require.NoError(t, err)
	var opponents []uint64
	for _, rival := range rivals {
		opponents = append(opponents, rival.OpponentId)
	}
	require.Equal(t, []uint64{22, 23, 21}, opponents)
}

// 宿敌账一条语句读、一条语句写。3 对 3 每对对手两边各一行:头一局插进去,第二局在原来的数上加;成局时读出来的就是这些行。
// 零回合的局没有宿敌要读、要写,照样入得了账。
func TestRankedTiDBTeamBattleKeepsEveryRivalry(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	_, err := s.EnsureActiveSeason(ctx)
	require.NoError(t, err)
	teamA, teamB := []uint64{9801, 9802, 9803}, []uint64{9811, 9812, 9813}
	play := func(battleID uint64, rounds uint32, scoreA float64) {
		applied, err := s.ApplyRankedRating(ctx, &kafkapb.BattleResultEvent{BattleId: battleID, MatchMode: uint32(pb.MatchMode_MATCH_MODE_PVP_TEAM), TotalRounds: rounds,
			RankedContext: &battlepb.RankedMatchContext{SeasonId: 1, TeamSize: 3}}, teamA, teamB, scoreA)
		require.NoError(t, err)
		require.True(t, applied)
	}
	play(9821, 8, 1)
	play(9822, 8, 0)
	play(9823, 0, 0.5)
	require.Equal(t, 18, countRows(t, s, "SELECT COUNT(*) FROM match_ranked_rivalry WHERE season_id=1 AND wins=1 AND losses=1 AND draws=0 AND decided_battles=2 AND last_battle_id=9822"))

	var members []*pb.MatchFormationMember
	for side, team := range [][]uint64{teamA, teamB} {
		for _, player := range team {
			members = append(members, &pb.MatchFormationMember{PlayerId: player, TeamIndex: uint32(side)})
		}
	}
	commitRanked(t, s, func(tx *sql.Tx) error {
		encounters, err := loadRivalryEncountersForFormationTx(ctx, tx, 1, members)
		require.Len(t, encounters, 18)
		for _, e := range encounters {
			require.Equal(t, e.PlayerId <= 9803, e.RevengeTarget, "上一局输的那一队才有雪耻目标: %d 对 %d", e.PlayerId, e.OpponentId)
		}
		return err
	})
}
