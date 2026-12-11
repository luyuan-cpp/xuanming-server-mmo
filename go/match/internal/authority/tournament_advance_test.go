package authority

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	pb "proto/match"
)

// 赛季推进的真库用例(要 MATCH_IT_TIDB,没设则跳过,见 store_test.go testStore)。
// 用 GM 的做法推:每步把时钟拨到当前阶段的结束时刻(logic/tournament_gm_logic.go),
// 锁的是 2026-12-11 改正的三处:到期裁决按最新行、孤队不拿冠军档、海选没打满参与保底场次的队不进淘汰赛。

// tournamentTestIDs 是事务外预分配的永久 ID 替身:从 base 起递增。
func tournamentTestIDs(base uint64) func(count int) ([]uint64, error) {
	next := base
	return func(count int) ([]uint64, error) {
		ids := make([]uint64, 0, count)
		for i := 0; i < count; i++ {
			next++
			ids = append(ids, next)
		}
		return ids, nil
	}
}

// registerTournamentTestSquad 建一支 3 人战队并锁定报名;队员 ID 为 captainID+1、captainID+2。
func registerTournamentTestSquad(t *testing.T, s *Store, squadID, captainID uint64) {
	t.Helper()
	ctx := context.Background()
	_, err := s.CreateTournamentSquad(ctx, captainID, fmt.Sprintf("队长%d", captainID), 1, fmt.Sprintf("测试队%d", squadID), 1, squadID)
	require.NoError(t, err)
	for member := captainID + 1; member <= captainID+2; member++ {
		_, err = s.InviteTournamentMember(ctx, captainID, member, "")
		require.NoError(t, err)
		_, err = s.RespondTournamentInvite(ctx, member, fmt.Sprintf("队员%d", member), 1, squadID, true)
		require.NoError(t, err)
	}
	view, err := s.RegisterTournamentSquad(ctx, captainID)
	require.NoError(t, err)
	require.Equal(t, pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_REGISTERED, view.GetState())
}

// setTournamentTestQualifierRecord 直接写海选战绩(真库夹具,省掉开打海选战斗):已打 played 场、得 points 分、胜 wins 场。
func setTournamentTestQualifierRecord(t *testing.T, s *Store, squadID uint64, played, points, wins uint32) {
	t.Helper()
	_, err := s.DB.ExecContext(context.Background(),
		"UPDATE match_tournament_squad SET qualifier_played=?,qualifier_points=?,qualifier_wins=? WHERE squad_id=?", played, points, wins, squadID)
	require.NoError(t, err)
}

func tournamentTestSeason(t *testing.T, s *Store, playerID uint64) *pb.TournamentSeasonView {
	t.Helper()
	overview, err := s.LoadTournamentOverview(context.Background(), playerID, false)
	require.NoError(t, err)
	return overview.GetCurrentSeason()
}

func tournamentTestFinalRank(t *testing.T, s *Store, squadID uint64) uint32 {
	t.Helper()
	var rank uint32
	require.NoError(t, s.DB.QueryRowContext(context.Background(), "SELECT final_rank FROM match_tournament_squad WHERE squad_id=?", squadID).Scan(&rank))
	return rank
}

func tournamentTestRewardTiers(t *testing.T, s *Store, seasonID uint32, squadID uint64) []uint32 {
	t.Helper()
	rows, err := s.DB.QueryContext(context.Background(),
		"SELECT DISTINCT tier_kind FROM match_tournament_reward WHERE season_id=? AND squad_id=? ORDER BY tier_kind", seasonID, squadID)
	require.NoError(t, err)
	defer rows.Close()
	var tiers []uint32
	for rows.Next() {
		var tier uint32
		require.NoError(t, rows.Scan(&tier))
		tiers = append(tiers, tier)
	}
	require.NoError(t, rows.Err())
	return tiers
}

// 3 支队:4 强对阵树,1 号种子首轮轮空。时钟一次拨到结算时刻,半决赛、决赛、季军战在同一批到期:
// 必须按半决赛之后的最新行裁决决赛,亚军拿到第 2 名;按快照裁决时决赛的 B 槽还是空的,1 号种子不战而胜、亚军没有名次。
func TestTournamentAdvanceSettlesWholeBracketWhenRoundsExpireTogether(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	squads := []uint64{101, 102, 103}
	for index, squadID := range squads {
		registerTournamentTestSquad(t, s, squadID, uint64(1000+index*10))
	}
	season := tournamentTestSeason(t, s, 1000)
	ids := tournamentTestIDs(500_000)

	require.NoError(t, s.AdvanceTournamentSeason(ctx, season.GetQualifierStartMs(), ids))
	require.Equal(t, pb.TournamentStage_TOURNAMENT_STAGE_QUALIFIER, tournamentTestSeason(t, s, 1000).GetStage())
	// 三队都打满参与保底的 2 场、同分:种子按报名先后。
	for _, squadID := range squads {
		setTournamentTestQualifierRecord(t, s, squadID, 2, 0, 0)
	}
	require.NoError(t, s.AdvanceTournamentSeason(ctx, season.GetKnockoutStartMs(), ids))
	knockout := tournamentTestSeason(t, s, 1000)
	require.Equal(t, pb.TournamentStage_TOURNAMENT_STAGE_KNOCKOUT, knockout.GetStage())
	require.Equal(t, uint32(4), knockout.GetKnockoutTeamCount())

	require.NoError(t, s.AdvanceTournamentSeason(ctx, season.GetSettleStartMs(), ids))
	settled := tournamentTestSeason(t, s, 1000)
	require.Equal(t, pb.TournamentStage_TOURNAMENT_STAGE_SETTLED, settled.GetStage())
	require.Equal(t, squads[0], settled.GetChampionSquadId(), "双方都没就绪:种子高者晋级,1 号种子夺冠")
	require.Equal(t, squads[2], settled.GetThirdPlaceSquadId(), "另一场半决赛是轮空:半决赛败者不战而得季军")
	require.Equal(t, uint32(1), tournamentTestFinalRank(t, s, squads[0]))
	require.Equal(t, uint32(2), tournamentTestFinalRank(t, s, squads[1]), "决赛按最新行裁决:2 号种子进了决赛、输了是亚军")
	require.Equal(t, uint32(3), tournamentTestFinalRank(t, s, squads[2]))

	require.Equal(t, []uint32{uint32(pb.TournamentRewardTierKind_TOURNAMENT_REWARD_TIER_CHAMPION)},
		tournamentTestRewardTiers(t, s, season.GetSeasonId(), squads[0]))
	require.Equal(t, []uint32{uint32(pb.TournamentRewardTierKind_TOURNAMENT_REWARD_TIER_RUNNER_UP)},
		tournamentTestRewardTiers(t, s, season.GetSeasonId(), squads[1]))
	require.Equal(t, []uint32{uint32(pb.TournamentRewardTierKind_TOURNAMENT_REWARD_TIER_THIRD_PLACE)},
		tournamentTestRewardTiers(t, s, season.GetSeasonId(), squads[2]))

	// 展示期满开下一赛季:报名期,时间从上一季的结束时刻起算。
	require.NoError(t, s.AdvanceTournamentSeason(ctx, season.GetEndMs(), ids))
	next := tournamentTestSeason(t, s, 1000)
	require.Equal(t, season.GetSeasonId()+1, next.GetSeasonId())
	require.Equal(t, pb.TournamentStage_TOURNAMENT_STAGE_REGISTRATION, next.GetStage())
	require.Equal(t, season.GetEndMs(), next.GetRegistrationStartMs())
}

// 全季只有 1 支达标队:不办淘汰赛,没有名次,只按打满的场次发参与保底(策划 V1 2.2「M < 2」)。
// 2026-12-11 之前这支队按种子定为第 1 名,拿冠军档和冠军称号。
func TestTournamentAdvanceLoneSquadGetsNoPlacement(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	registerTournamentTestSquad(t, s, 201, 2000)
	season := tournamentTestSeason(t, s, 2000)
	ids := tournamentTestIDs(600_000)

	require.NoError(t, s.AdvanceTournamentSeason(ctx, season.GetQualifierStartMs(), ids))
	setTournamentTestQualifierRecord(t, s, 201, 2, 3, 1)
	require.NoError(t, s.AdvanceTournamentSeason(ctx, season.GetKnockoutStartMs(), ids))
	knockout := tournamentTestSeason(t, s, 2000)
	require.Equal(t, pb.TournamentStage_TOURNAMENT_STAGE_KNOCKOUT, knockout.GetStage())
	require.Equal(t, uint32(0), knockout.GetKnockoutTeamCount())
	require.Equal(t, uint32(0), tournamentTestFinalRank(t, s, 201))

	require.NoError(t, s.AdvanceTournamentSeason(ctx, season.GetSettleStartMs(), ids))
	settled := tournamentTestSeason(t, s, 2000)
	require.Equal(t, pb.TournamentStage_TOURNAMENT_STAGE_SETTLED, settled.GetStage())
	require.Zero(t, settled.GetChampionSquadId())
	require.Equal(t, []uint32{uint32(pb.TournamentRewardTierKind_TOURNAMENT_REWARD_TIER_PARTICIPANT)},
		tournamentTestRewardTiers(t, s, season.GetSeasonId(), 201))
}

// 海选没打满参与保底场次的队不进淘汰赛、不定名次、不发奖,哪怕积分比达标队高(策划 V1 2.2 第 3 点按「海选有效战队数 M」定规模;
// project-vision 红线 2)。2026-12-11 之前所有已报名的队都排种子,两支一场不打的队也能靠判负分走冠亚军。
// 积分榜上还在对阵树里的队排在最前,没进的队排在后面,客户端的晋级线才画得对。
func TestTournamentAdvanceSeedsOnlySquadsThatPlayedTheMinimum(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	qualified := []uint64{301, 302}
	const shortOfGames, idle = uint64(303), uint64(304)
	for index, squadID := range []uint64{301, 302, shortOfGames, idle} {
		registerTournamentTestSquad(t, s, squadID, uint64(3000+index*10))
	}
	season := tournamentTestSeason(t, s, 3000)
	ids := tournamentTestIDs(700_000)

	require.NoError(t, s.AdvanceTournamentSeason(ctx, season.GetQualifierStartMs(), ids))
	setTournamentTestQualifierRecord(t, s, qualified[0], 2, 3, 1)
	setTournamentTestQualifierRecord(t, s, qualified[1], 2, 0, 0)
	setTournamentTestQualifierRecord(t, s, shortOfGames, 1, 3, 1)
	require.NoError(t, s.AdvanceTournamentSeason(ctx, season.GetKnockoutStartMs(), ids))

	knockout := tournamentTestSeason(t, s, 3000)
	require.Equal(t, pb.TournamentStage_TOURNAMENT_STAGE_KNOCKOUT, knockout.GetStage())
	require.Equal(t, uint32(2), knockout.GetKnockoutTeamCount(), "只有 2 支达标队:直接决赛")
	standings, err := s.ListTournamentStandings(ctx, season.GetSeasonId(), 3000, 1, 20)
	require.NoError(t, err)
	var order []uint64
	for _, squad := range standings.GetStandings() {
		order = append(order, squad.GetSquadId())
		switch squad.GetSquadId() {
		case shortOfGames, idle:
			require.Equal(t, pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_ELIMINATED, squad.GetState())
			require.Zero(t, squad.GetSeedRank())
			require.Zero(t, squad.GetFinalRank())
		}
	}
	require.Equal(t, []uint64{qualified[0], qualified[1], shortOfGames, idle}, order,
		"对阵树里的队按种子在前;没进的队按海选积分在后,3 分的队也排在 0 分的达标队之后")

	require.NoError(t, s.AdvanceTournamentSeason(ctx, season.GetSettleStartMs(), ids))
	settled := tournamentTestSeason(t, s, 3000)
	require.Equal(t, pb.TournamentStage_TOURNAMENT_STAGE_SETTLED, settled.GetStage())
	require.Equal(t, qualified[0], settled.GetChampionSquadId(), "决赛双方都没就绪:种子高者晋级")
	require.Equal(t, uint32(2), tournamentTestFinalRank(t, s, qualified[1]))
	require.Empty(t, tournamentTestRewardTiers(t, s, season.GetSeasonId(), shortOfGames))
	require.Empty(t, tournamentTestRewardTiers(t, s, season.GetSeasonId(), idle))
}
