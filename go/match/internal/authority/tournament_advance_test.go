package authority

import (
	"context"
	"fmt"
	"math"
	"testing"
	"time"

	"match/internal/tournament"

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

// setTournamentTestBatches 把每批行数调小,覆盖跨批接续;一拍的时间预算放宽到一分钟,用例只认批数,不看库快不快。
func setTournamentTestBatches(t *testing.T, size int) {
	oldSize, oldBudget := tournamentSweepBatchSize, tournamentAdvanceBudget
	tournamentSweepBatchSize, tournamentAdvanceBudget = size, time.Minute
	t.Cleanup(func() { tournamentSweepBatchSize, tournamentAdvanceBudget = oldSize, oldBudget })
}

// joinTournamentTestSquad 让 members 依次应邀进草稿队。邀请行直接写库:发邀要核对方的护栏副本,testStore 没接护栏;
// 发邀本身的用例在 tournament_fence_test.go。
func joinTournamentTestSquad(t *testing.T, s *Store, squadID, captainID uint64, members ...uint64) {
	t.Helper()
	ctx := context.Background()
	var seasonID uint32
	require.NoError(t, s.DB.QueryRowContext(ctx, "SELECT season_id FROM match_tournament_squad WHERE squad_id=?", squadID).Scan(&seasonID))
	for _, member := range members {
		insertPendingFixture(t, s, "match_tournament_invite", &pb.MatchTournamentInviteRecord{
			SquadId: squadID, InviteePlayerId: member, SeasonId: seasonID, InviterPlayerId: captainID, State: 1, ExpiresMs: math.MaxInt64})
		_, err := s.RespondTournamentInvite(ctx, member, fmt.Sprintf("队员%d", member), 1, squadID, true)
		require.NoError(t, err)
	}
}

// registerTournamentTestSquad 建一支 3 人战队并锁定报名;队员 ID 为 captainID+1、captainID+2。
func registerTournamentTestSquad(t *testing.T, s *Store, squadID, captainID uint64) {
	t.Helper()
	ctx := context.Background()
	_, err := s.CreateTournamentSquad(ctx, captainID, fmt.Sprintf("队长%d", captainID), 1, fmt.Sprintf("测试队%d", squadID), 1, squadID)
	require.NoError(t, err)
	joinTournamentTestSquad(t, s, squadID, captainID, captainID+1, captainID+2)
	view, err := s.RegisterTournamentSquad(ctx, captainID)
	require.NoError(t, err)
	require.Equal(t, pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_REGISTERED, view.GetState())
}

// setTournamentTestQualifierRecord 直接写海选战绩(真库夹具,省掉开打海选战斗):已打 played 场、得 points 分、胜 wins 场。
// 名次序键与战绩同改,和海选战果的写法一致。
func setTournamentTestQualifierRecord(t *testing.T, s *Store, squadID uint64, played, points, wins uint32) {
	t.Helper()
	ctx := context.Background()
	var registeredMs, registrationStartMs, draws uint64
	require.NoError(t, s.DB.QueryRowContext(ctx,
		"SELECT q.registered_ms,q.qualifier_draws,s.registration_start_ms FROM match_tournament_squad q JOIN match_tournament_season s ON s.season_id=q.season_id WHERE q.squad_id=?",
		squadID).Scan(&registeredMs, &draws, &registrationStartMs))
	_, err := s.DB.ExecContext(ctx,
		"UPDATE match_tournament_squad SET qualifier_played=?,qualifier_points=?,qualifier_wins=?,standings_key=? WHERE squad_id=?",
		played, points, wins, tournament.StandingsKey(points, wins, uint32(draws), registeredMs, registrationStartMs), squadID)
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
	require.False(t, knockout.GetCheerWindowOpen(), "没有四强可猜:不收助威")
	_, err := s.CheerTournamentSquad(ctx, 2999, 201)
	require.ErrorIs(t, err, ErrTournamentStageClosed)

	require.NoError(t, s.AdvanceTournamentSeason(ctx, season.GetSettleStartMs(), ids))
	settled := tournamentTestSeason(t, s, 2000)
	require.Equal(t, pb.TournamentStage_TOURNAMENT_STAGE_SETTLED, settled.GetStage())
	require.Zero(t, settled.GetChampionSquadId())
	require.Equal(t, []uint32{uint32(pb.TournamentRewardTierKind_TOURNAMENT_REWARD_TIER_PARTICIPANT)},
		tournamentTestRewardTiers(t, s, season.GetSeasonId(), 201))
}

// 海选没打满参与保底场次的队不进淘汰赛、不定名次、不发奖,哪怕积分比达标队高(策划 V1 2.2 第 3 点按「海选有效战队数 M」定规模;
// project-vision 红线 2)。2026-12-11 之前所有已报名的队都排种子,两支一场不打的队也能靠判负分走冠亚军。
// 积分榜上还在对阵树里的队排在最前,客户端的晋级线才画得对;没打满的队不定名次,淘汰赛期以后不上榜(2026-12-21 起,
// 整季可能上百万支队,榜单只按名次连号翻页),它们的状态在战队行上核对。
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
	}
	require.Equal(t, []uint64{qualified[0], qualified[1]}, order, "对阵树里的队按种子上榜;没打满的队不定名次、不上榜,3 分的队也不例外")
	require.Equal(t, uint32(2), standings.GetTotalSquads())
	for _, squadID := range []uint64{shortOfGames, idle} {
		var state, seed, rank uint32
		require.NoError(t, s.DB.QueryRowContext(ctx, "SELECT state,seed_rank,final_rank FROM match_tournament_squad WHERE squad_id=?", squadID).Scan(&state, &seed, &rank))
		require.Equal(t, uint32(pb.TournamentSquadState_TOURNAMENT_SQUAD_STATE_ELIMINATED), state)
		require.Zero(t, seed)
		require.Zero(t, rank)
	}

	require.NoError(t, s.AdvanceTournamentSeason(ctx, season.GetSettleStartMs(), ids))
	settled := tournamentTestSeason(t, s, 3000)
	require.Equal(t, pb.TournamentStage_TOURNAMENT_STAGE_SETTLED, settled.GetStage())
	require.Equal(t, qualified[0], settled.GetChampionSquadId(), "决赛双方都没就绪:种子高者晋级")
	require.Equal(t, uint32(2), tournamentTestFinalRank(t, s, qualified[1]))
	require.Empty(t, tournamentTestRewardTiers(t, s, season.GetSeasonId(), shortOfGames))
	require.Empty(t, tournamentTestRewardTiers(t, s, season.GetSeasonId(), idle))
}

// 切淘汰赛的扫尾与结算分批做(整季可能上百万支队,一个事务改不完):批量调到 2,18 支队的名次要扫好几批、结算要跨两拍,
// 名次仍按海选名次序连号,奖励一人一份;没打满保底场次的队积分再高也不定名次。
func TestTournamentSweepsRanksAndSettlesAcrossBatches(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	setTournamentTestBatches(t, 2)
	const squadCount = 18
	for i := uint64(0); i < squadCount; i++ {
		registerTournamentTestSquad(t, s, 401+i, 4000+i*10)
	}
	season := tournamentTestSeason(t, s, 4000)
	ids := tournamentTestIDs(800_000)
	require.NoError(t, s.AdvanceTournamentSeason(ctx, season.GetQualifierStartMs(), ids))
	// 401..417 打满 2 场、积分依次递减;418 只打 1 场、积分最高,在名次序索引里排最前。
	for i := uint64(0); i < squadCount-1; i++ {
		setTournamentTestQualifierRecord(t, s, 401+i, 2, uint32(40-i), 1)
	}
	const unqualified = uint64(418)
	setTournamentTestQualifierRecord(t, s, unqualified, 1, 99, 1)
	require.NoError(t, s.AdvanceTournamentSeason(ctx, season.GetKnockoutStartMs(), ids))

	require.Equal(t, uint32(16), tournamentTestSeason(t, s, 4000).GetKnockoutTeamCount())
	for i := uint64(0); i < squadCount-1; i++ {
		var seed uint32
		require.NoError(t, s.DB.QueryRowContext(ctx, "SELECT seed_rank FROM match_tournament_squad WHERE squad_id=?", 401+i).Scan(&seed))
		require.Equal(t, uint32(i+1), seed, "squad %d", 401+i)
	}
	require.Equal(t, uint32(17), tournamentTestFinalRank(t, s, 417), "对阵树以外的达标队接着 16 往下排")
	require.Zero(t, tournamentTestFinalRank(t, s, unqualified))
	standings, err := s.ListTournamentStandings(ctx, season.GetSeasonId(), 4000, 1, 20)
	require.NoError(t, err)
	require.Equal(t, uint32(17), standings.GetTotalSquads())
	require.Len(t, standings.GetStandings(), 17)
	require.Equal(t, uint64(401), standings.GetStandings()[0].GetSquadId())
	require.Equal(t, uint64(417), standings.GetStandings()[16].GetSquadId())

	// 18 队 54 人、一批 2 人:成员名次奖一拍(至多 20 批)发不完,第二拍接着发完才翻 SETTLED。
	require.NoError(t, s.AdvanceTournamentSeason(ctx, season.GetSettleStartMs(), ids))
	require.Equal(t, pb.TournamentStage_TOURNAMENT_STAGE_KNOCKOUT, tournamentTestSeason(t, s, 4000).GetStage())
	require.NoError(t, s.AdvanceTournamentSeason(ctx, season.GetSettleStartMs(), ids))
	settled := tournamentTestSeason(t, s, 4000)
	require.Equal(t, pb.TournamentStage_TOURNAMENT_STAGE_SETTLED, settled.GetStage())
	require.Equal(t, uint64(401), settled.GetChampionSquadId(), "全部到期:种子高者晋级")
	var rewards, players int
	require.NoError(t, s.DB.QueryRowContext(ctx, "SELECT COUNT(*),COUNT(DISTINCT player_id) FROM match_tournament_reward WHERE season_id=? AND squad_id BETWEEN 401 AND 417",
		season.GetSeasonId()).Scan(&rewards, &players))
	require.Equal(t, 17*3, rewards, "17 支达标队每人一份")
	require.Equal(t, rewards, players)
	require.Empty(t, tournamentTestRewardTiers(t, s, season.GetSeasonId(), unqualified))
}
