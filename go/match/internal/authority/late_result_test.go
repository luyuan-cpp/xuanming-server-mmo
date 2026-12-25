package authority

// 战果在参战者注销之后才入账(docs/design/account-deletion.md §6.2「迟到的战果」)。都带真库,要 MATCH_IT_TIDB,没设则跳过。

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	battlepb "proto/battle"
	kafkapb "proto/contracts/kafka"
	pb "proto/match"
	rankpb "proto/rank"
	rfpb "proto/role_fence"
	"shared/rolefence"
	"shared/rolefence/fencetest"
)

const lateStays, lateRemoved = uint64(9701), uint64(9702)

// lateResultStore 建好赛季和两个人的护栏副本,都还没注销。
func lateResultStore(t *testing.T) (context.Context, *Store) {
	t.Helper()
	s := testStore(t)
	ctx := context.Background()
	_, err := s.EnsureActiveSeason(ctx)
	require.NoError(t, err)
	for _, player := range []uint64{lateStays, lateRemoved} {
		fencetest.Seed(t, ctx, s.DB, player, "late", 1)
	}
	return ctx, s
}

func lateRankedEvent(battleID uint64) *kafkapb.BattleResultEvent {
	event := &kafkapb.BattleResultEvent{BattleId: battleID, MatchMode: uint32(pb.MatchMode_MATCH_MODE_PVP_TEAM), TotalRounds: 8,
		Outcome: battlepb.EBattleOutcome_BATTLE_OUTCOME_SIDE_A_WIN, RankedContext: &battlepb.RankedMatchContext{SeasonId: 1, TeamSize: 1}}
	for i, name := range []string{"在役名家", "注销角色"} {
		player := []uint64{lateStays, lateRemoved}[i]
		event.ParticipationFacts = append(event.ParticipationFacts, &battlepb.BattleParticipationFact{PlayerId: player, EnteredRoom: true, ManualActionAccepted: true})
		event.Settlements = append(event.Settlements, &battlepb.BattleSettlementData{BattleId: battleID, PlayerId: player, PlayerDisplayName: name, Participated: true, ManualActionRounds: 3,
			EffectiveCombatContribution: true, FinalSeasonSealId: 101, StarterPetTableId: 18, CoreSkillIds: []uint32{1001}})
	}
	return event
}

// requireOnlyStays:这几张表里注销的人一行都没有,对手各有一行。
func requireOnlyStays(t *testing.T, s *Store, tables ...string) {
	t.Helper()
	for _, table := range tables {
		require.Zero(t, countRows(t, s, "SELECT COUNT(*) FROM "+table+" WHERE player_id=?", lateRemoved), "不给注销的人建行: %s", table)
		require.Equal(t, 1, countRows(t, s, "SELECT COUNT(*) FROM "+table+" WHERE player_id=?", lateStays), "对手照常入账: %s", table)
	}
}

// requireOneRankEntry:待投榜的批次只有一个,里面只有对手一个人。
func requireOneRankEntry(t *testing.T, s *Store) {
	t.Helper()
	require.Equal(t, 1, countRows(t, s, "SELECT COUNT(*) FROM match_rank_outbox"))
	var raw []byte
	require.NoError(t, s.DB.QueryRowContext(context.Background(), "SELECT entries FROM match_rank_outbox").Scan(&raw))
	batch := &rankpb.SubmitRankScoresRequest{}
	require.NoError(t, proto.Unmarshal(raw, batch))
	require.Len(t, batch.Entries, 1)
	require.Equal(t, lateStays, batch.Entries[0].EntityId)
}

// 论剑:注销的人什么行都不写、不进榜;对手照常加分、记宿敌账和雪耻,只是哪里都不留他的名字。重放仍判重复。
// 两边都注销了的局不投空批次,待了结行照样销掉,不然换季永远等不到本季打完。
func TestLateRankedResultTiDBSkipsRemovedRole(t *testing.T) {
	ctx, s := lateResultStore(t)
	fencetest.Update(t, ctx, s.DB, lateRemoved, "", 2, 0)
	// 对手这一季输过他两局,他的名字在收尾时已经清掉。
	insertPendingFixture(t, s, "match_ranked_rivalry", &pb.MatchRankedRivalryRecord{SeasonId: 1, PlayerId: lateStays, OpponentId: lateRemoved, Losses: 2, LastOutcome: 2, DecidedBattles: 2})
	event := lateRankedEvent(9711)
	for _, first := range []bool{true, false} {
		applied, err := s.ApplyRankedRating(ctx, event, []uint64{lateStays}, []uint64{lateRemoved}, 1)
		require.NoError(t, err)
		require.Equal(t, first, applied)
	}
	requireOnlyStays(t, s, "match_rating", "match_ranked_player_season", "match_ranked_battle", "match_ranked_rivalry")
	requireOneRankEntry(t, s)
	require.Equal(t, 1, countRows(t, s, "SELECT wins FROM match_ranked_rivalry WHERE player_id=? AND opponent_name=''", lateStays))
	var raw []byte
	require.NoError(t, s.DB.QueryRowContext(ctx, "SELECT summary FROM match_ranked_battle WHERE player_id=?", lateStays).Scan(&raw))
	view := &pb.RankedBattleSettlementView{}
	require.NoError(t, proto.Unmarshal(raw, view))
	require.Equal(t, int64(151600), view.RatingAfterCenti, "注销的人按默认分算")
	require.True(t, view.RevengedRival)
	require.Empty(t, view.RevengedOpponentName)

	fencetest.Update(t, ctx, s.DB, lateStays, "", 2, 0)
	insertPendingFixture(t, s, "match_ranked_unsettled", &pb.MatchRankedUnsettledRecord{BattleId: 9712, SeasonId: 1})
	applied, err := s.ApplyRankedRating(ctx, lateRankedEvent(9712), []uint64{lateStays}, []uint64{lateRemoved}, 1)
	require.NoError(t, err)
	require.True(t, applied)
	require.Zero(t, unsettledRankedBattles(t, s, 9712))
	requireOneRankEntry(t, s)
}

// 普通计分(1V1、5V5 等):口径同论剑。
func TestLateRatingTiDBSkipsRemovedRole(t *testing.T) {
	ctx, s := lateResultStore(t)
	fencetest.Update(t, ctx, s.DB, lateRemoved, "", 2, 0)
	apply := func(battle uint64) bool {
		applied, err := s.ApplyRating(ctx, battle, &kafkapb.BattleResultEvent{BattleId: battle, MatchMode: mode1v1}, mode1v1, []uint64{lateStays}, []uint64{lateRemoved}, 1)
		require.NoError(t, err)
		return applied
	}
	require.True(t, apply(9721))
	require.False(t, apply(9721))
	requireOnlyStays(t, s, "match_rating")
	require.Equal(t, 151600, countRows(t, s, "SELECT rating_centi FROM match_rating WHERE player_id=?", lateStays))
	requireOneRankEntry(t, s)

	fencetest.Update(t, ctx, s.DB, lateStays, "", 2, 0)
	require.True(t, apply(9722), "两边都注销了也算入账")
	requireOneRankEntry(t, s)
}

// 生死状:不给注销的队长建恩怨行,对方那一行照记胜负、不写他的名字;摘要是空的,上层据此不播报。
func TestLateDuelResultTiDBSkipsRemovedCaptain(t *testing.T) {
	ctx, s := lateResultStore(t)
	fencetest.Update(t, ctx, s.DB, lateRemoved, "", 2, 0)
	event := grudgeDuelEvent(9731, 1_000)
	event.JianghuDuelContext.ChallengerCaptainId, event.JianghuDuelContext.TargetCaptainId = lateStays, lateRemoved
	for _, first := range []bool{true, false} {
		summary, applied, err := s.ApplyJianghuDuelBattleResult(ctx, event, map[uint64]uint64{lateStays: 1, lateRemoved: 1})
		require.NoError(t, err)
		require.Equal(t, first, applied)
		if first {
			require.Zero(t, summary)
		}
	}
	requireOnlyStays(t, s, "match_grudge_relation", "match_grudge_log")
	require.Equal(t, 1, countRows(t, s, "SELECT wins FROM match_grudge_relation WHERE player_id=? AND peer_name=''", lateStays))
}

// waitsForPurge 开一笔他的收尾,不提交时 run 必须等着,提交以后 run 才做完。
func waitsForPurge(t *testing.T, ctx context.Context, s *Store, run func() error) {
	t.Helper()
	purge, err := s.DB.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer purge.Rollback()
	_, err = rolefence.Apply(ctx, purge, &rfpb.RoleFenceState{PlayerId: lateRemoved, OwnerRevision: 2, Version: 2, HomeZone: 1})
	require.NoError(t, err)
	more, err := RoleFencePurge(ctx, purge, lateRemoved)
	require.NoError(t, err)
	require.False(t, more)
	done := make(chan error, 1)
	go func() { done <- run() }()
	select {
	case err := <-done:
		t.Fatalf("收尾还没提交,这边就做完了: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	require.NoError(t, purge.Commit())
	require.NoError(t, <-done)
}

// 战果入账要锁护栏行,不能只读一眼:收尾还没提交时读到的是「没注销」,接着就给他建出新行,再也没人清。
func TestLateResultTiDBWaitsForThePurge(t *testing.T) {
	ctx, s := lateResultStore(t)
	waitsForPurge(t, ctx, s, func() error {
		_, err := s.ApplyRankedRating(ctx, lateRankedEvent(9741), []uint64{lateStays}, []uint64{lateRemoved}, 1)
		return err
	})
	requireOnlyStays(t, s, "match_rating", "match_ranked_player_season", "match_ranked_battle", "match_ranked_rivalry")
}

// 入了账、还没并进问道名局汇总表,他就注销了:合并要等收尾提交,再并进去时不带他的名字;别人的照写。
func TestLateFeaturedMergeTiDBDropsRemovedName(t *testing.T) {
	ctx, s := lateResultStore(t)
	for i, player := range []uint64{lateStays, lateRemoved} {
		battleID := uint64(9751 + i)
		builds := map[string]*pb.MatchRankedFeaturedBuildRecord{}
		collectFeaturedBuild(builds, 152000, player, &battlepb.BattleSettlementData{PlayerDisplayName: "问道名家", FinalSeasonSealId: uint32(101 + i), CoreSkillIds: []uint32{1001}}, 160000, true)
		insertPendingFixture(t, s, "match_battle_report", &pb.MatchBattleReportRecord{BattleId: battleID, RefCount: 1})
		commitRanked(t, s, func(tx *sql.Tx) error {
			return settleRankedBattleTx(ctx, tx, battleID, 1, featuredBuildsOfBattle(builds, battleID, 1, 8, 1000))
		})
	}
	waitsForPurge(t, ctx, s, func() error { return s.mergeFeaturedBuilds(ctx) })
	for player, name := range map[uint64]string{lateStays: "问道名家", lateRemoved: ""} {
		require.Equal(t, 1, countRows(t, s, "SELECT COUNT(*) FROM match_ranked_featured_build WHERE featured_player_id=? AND featured_player_name=?", player, name), "玩家 %d", player)
	}
}
