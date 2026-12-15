package logic

import (
	"context"
	"testing"
	"time"

	"match/internal/authority"
	"match/internal/constants"

	pb "proto/match"
	rfpb "proto/role_fence"
	"shared/rolefence"
	"shared/serviceauth"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// 上一局的结算已经执行、票还没被后台巡检放掉:每个只认空票的入口都当场放票,不让玩家等巡检
// (docs/design/cross-zone-matchmaking.md「2026-12-13：建房成功就关整队单，上一局的票当场释放」)。
// 结算没执行就还占着。走真实 TiDB,环境要求与本包的全局观战夹具相同。
func TestFinishedTicketTiDBIsReleasedAtEveryEntry(t *testing.T) {
	f := newGlobalLobbyFixture(t)
	ctx := context.Background()
	const guildSecret, coordinatorSecret = "fixture-only-guild-occupancy-signature-0000000000", "fixture-only-coordinator-secret-0000"
	verifier, err := serviceauth.New(map[string]string{"guild": guildSecret})
	require.NoError(t, err)
	f.svcCtx.GuildCallAuth = verifier
	participant, err := rolefence.NewParticipantServer(f.db, authority.RoleFencePending, authority.RoleFencePurge, coordinatorSecret)
	require.NoError(t, err)
	const watchable = uint64(930000)
	f.addFormation(t, watchable)

	settled := false
	f.svcCtx.RefreshBattleSettlement = func(ctx context.Context, ticket *pb.MatchAuthorityTicketRecord) error {
		if !settled {
			return nil
		}
		_, err := f.db.ExecContext(ctx, "UPDATE match_battle_settlement_source SET inbox_seq=1,inbox_state=2,dispatch_state=2 WHERE battle_id=? AND player_id=?", ticket.FormationId, ticket.PlayerId)
		return err
	}

	for index, entry := range []struct {
		name  string
		enter func(t *testing.T, player uint64, free bool)
	}{
		{"整队开战预检", func(t *testing.T, player uint64, free bool) {
			blocked, err := NewTeamBattleStarter(f.svcCtx).TicketBlocked(ctx, player)
			require.NoError(t, err)
			require.Equal(t, !free, blocked)
		}},
		// 切磋应战、生死状、残局、锦标赛、爬塔、活动、帮战与整队直接开战都走这里。夹具没有测速档案,放票之后停在档案检查。
		{"点名成局", func(t *testing.T, player uint64, _ bool) {
			_, _, err := buildGlobalDirect(ctx, f.svcCtx, pb.MatchMode_MATCH_MODE_PVE_SOLO, 1, []uint64{player}, nil, directOptions{})
			require.ErrorContains(t, err, "region probe expired")
		}},
		{"帮会历练占用", func(t *testing.T, player uint64, free bool) {
			request := &pb.AcquireTrialOccupancyRequest{OwnerId: 51, TtlMs: 1000, Roster: []*pb.TrialOccupancyRole{{PlayerId: player, Account: lobbyFixtureAccount(player), OwnerRevision: 7}}}
			require.NoError(t, serviceauth.Sign(pb.MatchInternal_AcquireTrialOccupancy_FullMethodName, request, "guild", guildSecret, uint64(time.Now().UnixMilli())))
			reply, err := AcquireTrialOccupancy(ctx, f.svcCtx, request)
			require.NoError(t, err)
			want := pb.TrialOccupancyReject_TRIAL_OCCUPANCY_REJECT_OCCUPIED
			if free {
				want = 0
			}
			require.Equal(t, want, reply.GetReject())
		}},
		{"观战", func(t *testing.T, player uint64, free bool) {
			want := constants.ErrSpectateWhileInBattle
			if free {
				want = 0
			}
			require.Equal(t, want, f.watch(t, player, &pb.WatchBattleRequest{RequestId: uuid.NewString(), BattleId: watchable}).GetErrorMessage().GetId())
		}},
		{"过户冻结", func(t *testing.T, player uint64, free bool) {
			request := &rfpb.PrepareRoleFreezeRequest{DryRun: true, State: &rfpb.RoleFenceState{PlayerId: player, Account: lobbyFixtureAccount(player), OwnerRevision: 7, FreezeToken: 88, Version: 2, HomeZone: 1}}
			require.NoError(t, serviceauth.Sign(rfpb.RoleFenceParticipant_PrepareRoleFreeze_FullMethodName, request, rolefence.CoordinatorCaller, coordinatorSecret, uint64(time.Now().UnixMilli())))
			reply, err := RoleFreezeParticipant{ParticipantServer: participant, SvcCtx: f.svcCtx}.PrepareRoleFreeze(ctx, request)
			require.NoError(t, err)
			require.Equal(t, free, reply.GetClean(), "blocker=%s", reply.GetBlocker())
		}},
	} {
		t.Run(entry.name, func(t *testing.T) {
			settled = false
			battle, player, opponent := uint64(930001+index), uint64(300+2*index), uint64(301+2*index)
			f.addViewer(t, player)
			f.addViewer(t, opponent)
			decision, err := f.svcCtx.Authority.CommitBattleOutcome(ctx, f.addCompletableFormation(t, battle, player, opponent, "fixture-only-battle-terminal-signature-000000000"))
			require.NoError(t, err)
			require.Equal(t, pb.BattleOutcomeDecision_BATTLE_OUTCOME_DECISION_COMPLETE, decision)
			requireTicketState := func(want uint32) {
				t.Helper()
				ticket, err := f.svcCtx.Authority.ObservedTicket(ctx, player)
				require.NoError(t, err)
				require.Equal(t, want, ticket.GetState())
			}

			entry.enter(t, player, false)
			requireTicketState(3)
			settled = true
			entry.enter(t, player, true)
			requireTicketState(4)
		})
	}
}
