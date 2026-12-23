package logic

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"match/internal/authority"
	"match/internal/constants"
	matchpb "proto/match"
	"shared/generated/pb/table"
)

// 开局前阵容里有人不能开战,回组队的「有队员暂时无法开战」,机器人与客户端据此等一等再按;还有对局在打时切阶段回「对局未就绪」。
func TestTournamentErrorTipForLaunchConditions(t *testing.T) {
	require.Equal(t, uint32(table.TeamError_kTeamMemberNotReady), tournamentErrorTip(fmt.Errorf("prepare: %w", authority.ErrTournamentFighterNotReady)))
	require.Equal(t, constants.ErrTournamentMatchNotReady, tournamentErrorTip(fmt.Errorf("advance: %w", authority.ErrTournamentGamesInFlight)))
}

// 当场配对只给海选、热身的等待单配;淘汰赛与已就绪、在打的对局不碰权威层(这里没有库,碰了就崩)。
func TestPairTournamentEntryNowOnlyForWaitingEntries(t *testing.T) {
	for _, view := range []*matchpb.TournamentMatchView{
		{Phase: matchpb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_KNOCKOUT, State: matchpb.TournamentMatchState_TOURNAMENT_MATCH_STATE_WAITING_OPPONENT},
		{Phase: matchpb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_QUALIFIER, State: matchpb.TournamentMatchState_TOURNAMENT_MATCH_STATE_READY},
		{Phase: matchpb.TournamentMatchPhase_TOURNAMENT_MATCH_PHASE_WARMUP, State: matchpb.TournamentMatchState_TOURNAMENT_MATCH_STATE_IN_BATTLE},
	} {
		require.Nil(t, pairTournamentEntryNow(context.Background(), nil, view), "%s %s", view.GetPhase(), view.GetState())
	}
}

// 开局成功回给队长的视图:就绪那一刻的视图补上 battle_id、转在打,不改权威层给的原视图。
func TestLaunchedTournamentViewCopiesTheReadyView(t *testing.T) {
	ready := &matchpb.TournamentMatchView{MatchId: 5, State: matchpb.TournamentMatchState_TOURNAMENT_MATCH_STATE_READY, IntermissionDeadlineMs: 9}
	view := launchedTournamentView(&authority.TournamentLaunchSpec{View: ready}, 77)
	require.Equal(t, uint64(77), view.GetBattleId())
	require.Equal(t, matchpb.TournamentMatchState_TOURNAMENT_MATCH_STATE_IN_BATTLE, view.GetState())
	require.Zero(t, view.GetIntermissionDeadlineMs())
	require.Equal(t, uint64(5), view.GetMatchId())
	require.Equal(t, matchpb.TournamentMatchState_TOURNAMENT_MATCH_STATE_READY, ready.GetState())
}
