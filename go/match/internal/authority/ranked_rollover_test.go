package authority

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	battlepb "proto/battle"
	base "proto/common/base"
	kafkapb "proto/contracts/kafka"
	pb "proto/match"
	rankpb "proto/rank"
	"shared/generated/pb/table"
)

const rankedTestRankSecret = "fixture-only-rank-producer-key-0000"

// commitRanked 开一个事务跑 run 并提交;出错就回滚,错误交给 require。
func commitRanked(t *testing.T, s *Store, run func(tx *sql.Tx) error) {
	t.Helper()
	tx, err := s.DB.BeginTx(context.Background(), nil)
	require.NoError(t, err)
	defer tx.Rollback()
	require.NoError(t, run(tx))
	require.NoError(t, tx.Commit())
}

// claimRankedBattle 走真实的成局提交,成一局 1V1 排位。ratings 是两边票上的评分快照,不给就是 1500。
func claimRankedBattle(t *testing.T, s *Store, battleID uint64, ratings ...int64) error {
	t.Helper()
	ctx := context.Background()
	mode, configID := uint32(pb.MatchMode_MATCH_MODE_PVP_TEAM), s.RankedCatalog().BattleConfigId()
	rankedContext, err := proto.Marshal(&battlepb.RankedMatchContext{RuleVersion: s.RankedCatalog().RuleVersion()})
	require.NoError(t, err)
	f := &pb.MatchFormationRecord{BattleId: battleID, OperationId: uuid.NewString(), PhysicalRegion: 1, TargetNodeId: 3, TargetInstanceId: "original-instance",
		TargetEndpoint: "127.0.0.1:1", Mode: mode, ConfigId: configID, RequeueOnFailure: true}
	var group []*pb.MatchAuthorityTicketRecord
	for side := uint32(0); side < 2; side++ {
		ticket := testJoin(t, s, battleID*10+uint64(side))
		ticket.Mode, ticket.ConfigId, ticket.TeamSize, ticket.RankedContext = mode, configID, 1, rankedContext
		if len(ratings) > 0 {
			ticket.RatingCenti = ratings[side]
		}
		_, err = s.DB.ExecContext(ctx, "UPDATE match_authority_ticket SET mode=?,config_id=?,team_size=1,rating_centi=?,ranked_context=? WHERE player_id=?", mode, configID, ticket.RatingCenti, rankedContext, ticket.PlayerId)
		require.NoError(t, err)
		group = append(group, ticket)
		f.Members = append(f.Members, &pb.MatchFormationMember{PlayerId: ticket.PlayerId, Ticket: ticket.Ticket, TeamIndex: side})
	}
	return s.Claim(ctx, f, group)
}

func unsettledRankedBattles(t *testing.T, s *Store, battleID uint64) int {
	t.Helper()
	return countRows(t, s, "SELECT COUNT(*) FROM match_ranked_unsettled WHERE battle_id=?", battleID)
}

// expireRankedSeason 让赛季在一秒前到期。
func expireRankedSeason(t *testing.T, s *Store, seasonID uint32) {
	t.Helper()
	stamp, err := s.Now(context.Background())
	require.NoError(t, err)
	_, err = s.DB.ExecContext(context.Background(), "UPDATE match_ranked_season SET end_ms=? WHERE season_id=?", stamp-1000, seasonID)
	require.NoError(t, err)
}

func readRankedSeason(t *testing.T, s *Store, seasonID uint32) *pb.MatchRankedSeasonRecord {
	t.Helper()
	season, err := scanSeason(s.DB.QueryRowContext(context.Background(), "SELECT "+seasonColumns+" FROM match_ranked_season WHERE season_id=?", seasonID))
	require.NoError(t, err)
	return season
}

// sealingRank 在投榜替身上补封榜:头一次封好,之后同真的 rank 一样回「这一代已经关了」。
type sealingRank struct {
	rankReceiver
	sealed []*rankpb.FreezeRankGenerationRequest
}

func (r *sealingRank) FreezeRankGeneration(_ context.Context, in *rankpb.FreezeRankGenerationRequest, _ ...grpc.CallOption) (*rankpb.FreezeRankGenerationResponse, error) {
	r.sealed = append(r.sealed, in)
	if len(r.sealed) > 1 {
		return &rankpb.FreezeRankGenerationResponse{ErrorMessage: &base.TipInfoMessage{Id: uint32(table.RankError_kRankGenerationClosed)}}, nil
	}
	return &rankpb.FreezeRankGenerationResponse{}, nil
}

// 名次排序键:分高在前,同分先达到在前,越小越前;恒大于 0(0 留给没亮过段的)。
func TestRankedStandingKeyOrdersByScoreThenTime(t *testing.T) {
	type standing struct {
		rating   int64
		achieved uint64
	}
	want := []standing{{rankedStandingRatingMax + 5, 1}, {186000, 900}, {170000, 800}, {170000, 801}, {150000, 1}, {0, 1}, {0, rankedStandingTimeMax}}
	got := append([]standing(nil), want...)
	sort.SliceStable(got, func(i, j int) bool { // 倒着放再排,证明顺序来自键而不是原来的位置
		return rankedStandingKey(got[i].rating, got[i].achieved) > rankedStandingKey(got[j].rating, got[j].achieved)
	})
	sort.SliceStable(got, func(i, j int) bool {
		return rankedStandingKey(got[i].rating, got[i].achieved) < rankedStandingKey(got[j].rating, got[j].achieved)
	})
	require.Equal(t, want, got)
	require.NotZero(t, rankedStandingKey(rankedStandingRatingMax, 0), "满分、没有达成时刻也不能是 0")
	require.Equal(t, rankedStandingKey(0, 7), rankedStandingKey(-5, 7), "负分按 0 分")
}

// 这一轮的时间用完就停,不碰数据库也不回错误:回错误会让进程一直排空不了(HoldRelay)。
func TestRankedSeasonMaintenanceStopsQuietlyWhenTimeIsUp(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), rankedSeasonBatchReserve/2)
	defer cancel()
	s := &Store{} // 没有库:多走一步就会空指针
	require.NoError(t, s.mergeFeaturedBuilds(ctx))
	require.NoError(t, s.rollCurrentSeasonOver(ctx, nil, ""))
	require.NoError(t, s.finishPreviousSeasons(ctx))
}

// 一局排位从成局到落定:成局登记一行待了结,发房前失败、作废、评分入账三条出口各自销账。漏掉一条,换季就永远等不到本季打完。
func TestRankedTiDBEveryExitSettlesItsBattle(t *testing.T) {
	ctx := context.Background()
	t.Run("发房前失败", func(t *testing.T) {
		s := testStore(t)
		require.NoError(t, claimRankedBattle(t, s, 9101))
		require.Equal(t, 1, unsettledRankedBattles(t, s, 9101))
		work, err := s.AcquireWork(ctx, 9101)
		require.NoError(t, err)
		require.Equal(t, uint32(1), work.RankedSeasonId)
		require.NoError(t, s.FinishFailed(ctx, work, nil))
		require.Zero(t, unsettledRankedBattles(t, s, 9101))
	})
	t.Run("作废", func(t *testing.T) {
		s := testStore(t)
		require.NoError(t, claimRankedBattle(t, s, 9102))
		f, err := s.Formation(ctx, 9102)
		require.NoError(t, err)
		commitRanked(t, s, func(tx *sql.Tx) error {
			stamp, err := now(ctx, tx)
			if err != nil {
				return err
			}
			return s.commitAbortTx(ctx, tx, f, stamp, pb.MatchBattleCompletionSourceKind_MATCH_BATTLE_COMPLETION_SOURCE_MATCH_DEADLINE_ABORT)
		})
		require.Zero(t, unsettledRankedBattles(t, s, 9102))
	})
	t.Run("评分入账", func(t *testing.T) {
		s := testStore(t)
		require.NoError(t, claimRankedBattle(t, s, 9103))
		event := &kafkapb.BattleResultEvent{BattleId: 9103, MatchMode: uint32(pb.MatchMode_MATCH_MODE_PVP_TEAM), TotalRounds: 8,
			Outcome: battlepb.EBattleOutcome_BATTLE_OUTCOME_SIDE_A_WIN, RankedContext: &battlepb.RankedMatchContext{SeasonId: 1, TeamSize: 1}}
		for _, player := range []uint64{91030, 91031} {
			event.ParticipationFacts = append(event.ParticipationFacts, &battlepb.BattleParticipationFact{PlayerId: player, EnteredRoom: true, ManualActionAccepted: true})
			event.Settlements = append(event.Settlements, &battlepb.BattleSettlementData{BattleId: 9103, PlayerId: player, Participated: true, ManualActionRounds: 3,
				EffectiveCombatContribution: true, FinalSeasonSealId: 101, StarterPetTableId: 18, CoreSkillIds: []uint32{1001}})
		}
		stamp, err := s.Now(ctx)
		require.NoError(t, err)
		const day = uint64(24 * time.Hour / time.Millisecond)
		for _, row := range []*pb.MatchRankedBattleRecord{
			{BattleId: 8001, PlayerId: 91030, SettledAtMs: stamp - 31*day},
			{BattleId: 8002, PlayerId: 91030, SettledAtMs: stamp - 29*day},
			{BattleId: 8003, PlayerId: 91099, SettledAtMs: stamp - 31*day},
		} {
			insertPendingFixture(t, s, "match_ranked_battle", row)
		}
		applied, err := s.ApplyRankedRating(ctx, event, []uint64{91030}, []uint64{91031}, 1)
		require.NoError(t, err)
		require.True(t, applied)
		for battle, want := range map[uint64]int{8001: 0, 8002: 1, 8003: 1, 9103: 2} { // 只删本人过期的;8003 那名玩家没打这一局
			require.Equal(t, want, countRows(t, s, "SELECT COUNT(*) FROM match_ranked_battle WHERE battle_id=?", battle), "对局 %d", battle)
		}
		require.Equal(t, 1, unsettledRankedBattles(t, s, 9103), "流派增量还没并进汇总,这一局不算了结")
		require.NoError(t, s.mergeFeaturedBuilds(ctx))
		require.Zero(t, unsettledRankedBattles(t, s, 9103))
		require.Equal(t, 2, countRows(t, s, "SELECT appearances FROM match_ranked_featured_build WHERE season_id=1 AND build_key='101:18:1001'"))
	})
}

// 评分跨季沿用,本季还没打过的人没有赛季行:禁招与公开观摩的门槛照他真实的分算,不能当成 1500。
func TestRankedTiDBGatesUseTheRatingCarriedIntoTheSeason(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	for i, c := range []struct {
		ratings        []int64
		banSlots       uint32
		publicSpectate bool
	}{
		{[]int64{165000, 160000}, 3, true},
		{[]int64{165000, 159999}, 0, true}, // 全员过线才有禁招
		{[]int64{151999, 151000}, 0, false},
	} {
		battleID := uint64(9110 + i)
		require.NoError(t, claimRankedBattle(t, s, battleID, c.ratings...))
		f, err := s.Formation(ctx, battleID)
		require.NoError(t, err)
		frozen := &battlepb.RankedMatchContext{}
		require.NoError(t, proto.Unmarshal(f.RankedContext, frozen))
		require.Equal(t, c.banSlots, frozen.SkillBanSlotsPerTeam, "评分 %v", c.ratings)
		require.Equal(t, c.publicSpectate, frozen.AllowPublicSpectate, "评分 %v", c.ratings)
		require.Equal(t, c.ratings[0], frozen.PeakRatingCenti, "评分 %v", c.ratings)
	}
}

// 停招要等还没提交的成局:它提交以后那一局一定看得见;停招以后旧季再也成不了局。
func TestRankedTiDBStopAdmissionWaitsForBattlesBeingFormed(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	_, err := s.EnsureActiveSeason(ctx)
	require.NoError(t, err)
	expireRankedSeason(t, s, 1)
	forming, err := s.DB.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer forming.Rollback()
	require.NoError(t, trackRankedFormationTx(ctx, forming, 9201, 1))

	stopped := make(chan error, 1)
	go func() {
		_, err := s.rolloverStopAdmission(ctx, 1)
		stopped <- err
	}()
	select {
	case err := <-stopped:
		t.Fatalf("成局还没提交,停招就过去了: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
	require.NoError(t, forming.Commit())
	require.NoError(t, <-stopped)
	require.Equal(t, RolloverStageAdmissionStopped, readRankedSeason(t, s, 1).RolloverStage)

	advanced, err := s.rolloverSettleBattles(ctx, readRankedSeason(t, s, 1))
	require.NoError(t, err)
	require.False(t, advanced, "9201 还没了结")
	late, err := s.DB.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer late.Rollback()
	require.ErrorIs(t, trackRankedFormationTx(ctx, late, 9202, 1), ErrRankedSeasonSettling)
	require.NoError(t, trackRankedFormationTx(ctx, late, 9203, 2), "闸只挡已经停招的赛季")
}

// 换季走完一整遍,每批只碰两行,让每一步都跨批:没了结的局、别的副本还没关的旧季票都挡住封榜;新赛季先开,旧季的名次与荣誉随后在后台发;
// 同分先达到的名次靠前,没亮过段的不排名次;发完放掉名局占着的战报正文,关季。
func TestRankedTiDBSeasonRollover(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	defer func(n int) { rankedRolloverBatchSize = n }(rankedRolloverBatchSize)
	rankedRolloverBatchSize = 2
	s.rankedNameLookup = func(_ context.Context, player uint64) string { return fmt.Sprintf("玩家%d", player) }
	rank := &sealingRank{}
	pvpTeam := uint32(pb.MatchMode_MATCH_MODE_PVP_TEAM)

	_, err := s.EnsureActiveSeason(ctx)
	require.NoError(t, err)
	require.NoError(t, s.rollCurrentSeasonOver(ctx, rank, rankedTestRankSecret))
	require.Equal(t, RolloverStageNone, readRankedSeason(t, s, 1).RolloverStage, "没到期不动")

	yunzhang, wushuang := uint32(pb.RankedTier_RANKED_TIER_YUNZHANG), uint32(pb.RankedTier_RANKED_TIER_WUSHUANG)
	for _, player := range []*pb.MatchRankedPlayerSeasonRecord{
		{PlayerId: 11, Qualified: true, RatingCenti: 186000, RankAchievedMs: 500, PeakTier: wushuang},
		{PlayerId: 12, Qualified: true, RatingCenti: 170000, RankAchievedMs: 900, PeakTier: yunzhang},
		{PlayerId: 13, Qualified: true, RatingCenti: 170000, RankAchievedMs: 800, PeakTier: yunzhang},
		{PlayerId: 14, Qualified: true, RatingCenti: 150000, RankAchievedMs: 700},
		{PlayerId: 15, RatingCenti: 190000, RankAchievedMs: 100},
	} {
		player.SeasonId = 1
		insertPendingFixture(t, s, "match_ranked_player_season", player)
	}
	for build := uint64(1); build <= 3; build++ {
		insertPendingFixture(t, s, "match_ranked_featured_build", &pb.MatchRankedFeaturedBuildRecord{SeasonId: 1, BuildKeyHigh: build, BuildKeyLow: build, BuildKey: fmt.Sprint(build), FeaturedBattleId: 900 + build})
		insertPendingFixture(t, s, "match_battle_report", &pb.MatchBattleReportRecord{BattleId: 900 + build, RefCount: uint32(build)}) // 901 只有名局在引用
	}
	for _, battle := range []struct {
		season, refs uint32
		id           uint64
	}{{1, 1, 904}, {1, 3, 905}, {2, 1, 906}} { // 以弱胜强神局:904 只有榜在引用,905 还有别人引用,906 是新赛季的
		insertPendingFixture(t, s, "match_ranked_underdog_battle", &pb.MatchRankedUnderdogBattleRecord{SeasonId: battle.season, BattleId: battle.id})
		insertPendingFixture(t, s, "match_battle_report", &pb.MatchBattleReportRecord{BattleId: battle.id, RefCount: battle.refs})
	}
	for _, player := range []uint64{21, 23, 24, 26} { // 21 号那一片归别的副本,自己这边比一批多一张
		insertPendingFixture(t, s, "match_authority_ticket", &pb.MatchAuthorityTicketRecord{PlayerId: player, Ticket: "ranked", Mode: pvpTeam, State: 1})
	}
	insertPendingFixture(t, s, "match_authority_ticket", &pb.MatchAuthorityTicketRecord{PlayerId: 22, Ticket: "other", Mode: mode1v1, State: 1})
	commitRanked(t, s, func(tx *sql.Tx) error { return trackRankedFormationTx(ctx, tx, 9301, 1) })
	expireRankedSeason(t, s, 1)
	insertPendingFixture(t, s, "match_authority_ticket", &pb.MatchAuthorityTicketRecord{PlayerId: 25, Ticket: "next", Mode: pvpTeam, State: 1, EnqueuedMs: readRankedSeason(t, s, 1).EndMs})
	onOther := func(key string) bool { return key == workShardKey(workRankedTicketClose, 21) } // 只分到这一片、不负责赛季的另一个副本
	s.BindWorkOwner(func(key string) bool { return !onOther(key) })
	closed := func() int {
		return countRows(t, s, "SELECT COUNT(*) FROM match_authority_ticket WHERE mode=? AND state=4", pvpTeam)
	}

	require.NoError(t, s.rollCurrentSeasonOver(ctx, rank, rankedTestRankSecret))
	require.Equal(t, RolloverStageAdmissionStopped, readRankedSeason(t, s, 1).RolloverStage, "9301 还没了结,停在这一步")
	require.Equal(t, 3, closed(), "自己那几片的旧季票全部关掉")
	commitRanked(t, s, func(tx *sql.Tx) error { return settleRankedBattleTx(ctx, tx, 9301, 1, nil) })
	require.NoError(t, s.rollCurrentSeasonOver(ctx, rank, rankedTestRankSecret))
	require.Equal(t, RolloverStageAdmissionStopped, readRankedSeason(t, s, 1).RolloverStage, "局都了结了,21 号那张还没关,照样等")
	require.Empty(t, rank.sealed)
	s.BindWorkOwner(onOther)
	require.NoError(t, s.MaintainRankedSeasons(ctx, rank, rankedTestRankSecret))
	require.Equal(t, 4, closed())
	require.Equal(t, RolloverStageAdmissionStopped, readRankedSeason(t, s, 1).RolloverStage, "不负责赛季的副本只关票,不推进换季")
	s.BindWorkOwner(nil)

	require.NoError(t, s.rollCurrentSeasonOver(ctx, rank, rankedTestRankSecret))
	require.Equal(t, 1, countRows(t, s, "SELECT state FROM match_authority_ticket WHERE player_id=22"), "别的模式不动")
	require.Equal(t, 1, countRows(t, s, "SELECT state FROM match_authority_ticket WHERE player_id=25"), "新赛季的票不动")
	old, next := readRankedSeason(t, s, 1), readRankedSeason(t, s, 2)
	require.Equal(t, RolloverStageNextSeasonOpened, old.RolloverStage)
	require.Equal(t, uint32(pb.RankedSeasonState_RANKED_SEASON_STATE_SETTLING), old.State)
	require.Equal(t, uint32(pb.RankedSeasonState_RANKED_SEASON_STATE_ACTIVE), next.State)
	require.Equal(t, old.EndMs, next.StartMs, "新旧赛季首尾相接")
	require.Len(t, rank.sealed, 1)
	require.Equal(t, 5, countRows(t, s, "SELECT COUNT(*) FROM match_ranked_player_season WHERE season_id=1 AND final_rank=0"), "开新季时名次还没发")
	require.NoError(t, claimRankedBattle(t, s, 9302), "旧季还在收尾,新季照常成局")

	require.NoError(t, s.finishPreviousSeasons(ctx))
	old = readRankedSeason(t, s, 1)
	require.Equal(t, RolloverStageDone, old.RolloverStage)
	require.Equal(t, uint32(pb.RankedSeasonState_RANKED_SEASON_STATE_CLOSED), old.State)
	require.Equal(t, uint64(11), old.ChampionPlayerId)
	require.Equal(t, "玩家11", old.ChampionName)
	require.Equal(t, int64(186000), old.ChampionRatingCenti)
	require.Equal(t, 4, countRows(t, s, "SELECT ranked_player_count FROM match_ranked_season WHERE season_id=1"))
	for player, want := range map[uint64]struct{ rank, rewards int }{11: {1, 3}, 13: {2, 2}, 12: {3, 2}, 14: {4, 0}, 15: {0, 0}} {
		require.Equal(t, want.rank, countRows(t, s, "SELECT final_rank FROM match_ranked_player_season WHERE season_id=1 AND player_id=?", player), "player=%d", player)
		require.Equal(t, want.rewards, countRows(t, s, "SELECT COUNT(*) FROM match_ranked_reward WHERE season_id=1 AND player_id=?", player), "player=%d", player)
	}
	require.Zero(t, countRows(t, s, "SELECT COUNT(*) FROM match_ranked_featured_build WHERE season_id=1 AND featured_battle_id<>0"))
	require.Zero(t, countRows(t, s, "SELECT COUNT(*) FROM match_battle_report WHERE battle_id=901"), "只有名局引用的正文随引用归零删掉")
	require.Equal(t, 1, countRows(t, s, "SELECT ref_count FROM match_battle_report WHERE battle_id=902"))
	require.Equal(t, 2, countRows(t, s, "SELECT ref_count FROM match_battle_report WHERE battle_id=903"))
	require.Zero(t, countRows(t, s, "SELECT COUNT(*) FROM match_ranked_underdog_battle WHERE season_id=1"))
	require.Zero(t, countRows(t, s, "SELECT COUNT(*) FROM match_battle_report WHERE battle_id=904"), "只有神局榜引用的正文随引用归零删掉")
	require.Equal(t, 2, countRows(t, s, "SELECT ref_count FROM match_battle_report WHERE battle_id=905"))
	require.Equal(t, 1, countRows(t, s, "SELECT COUNT(*) FROM match_ranked_underdog_battle WHERE season_id=2"), "新赛季的榜不动")
	require.Equal(t, 1, countRows(t, s, "SELECT ref_count FROM match_battle_report WHERE battle_id=906"))
}

// 第一名的分没到无双才题名,榜首空缺;换到一半换副本重做同一步,不改结果也不报错。
func TestRankedTiDBChampionStaysVacantBelowTheTopTier(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	insertPendingFixture(t, s, "match_ranked_season", &pb.MatchRankedSeasonRecord{SeasonId: 1, SeasonKey: "s1", State: uint32(pb.RankedSeasonState_RANKED_SEASON_STATE_SETTLING), RolloverStage: RolloverStageNextSeasonOpened})
	insertPendingFixture(t, s, "match_ranked_season", &pb.MatchRankedSeasonRecord{SeasonId: 2, SeasonKey: "s2", State: uint32(pb.RankedSeasonState_RANKED_SEASON_STATE_ACTIVE)})
	insertPendingFixture(t, s, "match_ranked_player_season", &pb.MatchRankedPlayerSeasonRecord{SeasonId: 1, PlayerId: 11, Qualified: true, RatingCenti: 184999, QualifiedAtMs: 5})
	stale := readRankedSeason(t, s, 1)
	require.NoError(t, s.finishPreviousSeasons(ctx))
	closed := readRankedSeason(t, s, 1)
	require.Equal(t, RolloverStageDone, closed.RolloverStage)
	require.Zero(t, closed.ChampionPlayerId)
	require.Empty(t, closed.ChampionName)
	require.Equal(t, 1, countRows(t, s, "SELECT final_rank FROM match_ranked_player_season WHERE season_id=1 AND player_id=11"))

	advanced, err := s.rolloverKeyStandings(ctx, stale)
	require.NoError(t, err)
	require.True(t, advanced, "别的副本已经走到后面:回去重读赛季行,什么都不改")
	require.Equal(t, RolloverStageDone, readRankedSeason(t, s, 1).RolloverStage)
}
