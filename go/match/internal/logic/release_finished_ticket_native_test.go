package logic

import (
	"context"
	"errors"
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
// 结算没执行就还占着;收件箱答不上来时放票做不成,入口照旧按占用回答,不变成错误。走真实 TiDB,环境要求与本包的全局观战夹具相同。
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

	settled, inboxDown := false, false
	f.svcCtx.RefreshBattleSettlement = func(ctx context.Context, ticket *pb.MatchAuthorityTicketRecord) error {
		if inboxDown {
			return errors.New("fixture inbox unavailable")
		}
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
		// 没带会话代次,放票之后停在探测检查:三段都是同一个带内结论。放票做不成不再把 gRPC 错误回给客户端。
		{"入队", func(t *testing.T, player uint64, _ bool) {
			reply, err := globalJoin(NewJoinQueueLogic(f.actor(t, player), f.svcCtx), &pb.JoinQueueRequest{RequestId: uuid.NewString()}, 2)
			require.NoError(t, err)
			require.Equal(t, constants.ErrProbeRequired, reply.GetErrorCode())
		}},
		{"查排队状态", func(t *testing.T, player uint64, free bool) {
			reply, err := NewGetQueueStatusLogic(f.actor(t, player), f.svcCtx).GetQueueStatus(&pb.GetQueueStatusRequest{})
			require.NoError(t, err)
			want := pb.QueueState_QUEUE_STATE_READY
			if free {
				want = pb.QueueState_QUEUE_STATE_NOT_QUEUED
			}
			require.Equal(t, want, reply.GetState())
		}},
		{"活动开局预检", func(t *testing.T, player uint64, free bool) {
			setPlayerLocation(t, f.mr, player, 1)
			want := pb.ActivityBattleReject_ACTIVITY_BATTLE_REJECT_MEMBER_NOT_READY
			if free {
				want = pb.ActivityBattleReject_ACTIVITY_BATTLE_REJECT_NONE
			}
			require.Equal(t, want, NewStartActivityBattleLogic(ctx, f.svcCtx).precheckMember(player, false))
		}},
		{"帮战开局预检", func(t *testing.T, player uint64, free bool) {
			setPlayerLocation(t, f.mr, player, 1)
			want := pb.ActivityBattleReject_ACTIVITY_BATTLE_REJECT_MEMBER_IN_BATTLE
			if free {
				want = pb.ActivityBattleReject_ACTIVITY_BATTLE_REJECT_NONE
			}
			reject, _ := NewStartGuildWarBattleLogic(ctx, f.svcCtx).precheckGuildWarMember(player)
			require.Equal(t, want, reject)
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
			settled, inboxDown = false, false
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
			inboxDown = true
			entry.enter(t, player, false)
			requireTicketState(3)
			inboxDown, settled = false, true
			entry.enter(t, player, true)
			requireTicketState(4)
		})
	}
}

// 过户被在途的个人结算挡住(ABORT 的作废结算:票已经放回,只剩发件行在路上):冻结当场确认一次再判,不等发件箱的等待页。
// 按玩家向收件箱确认本身在 authority 包覆盖(TestPendingTiDBTransferConfirmsAppliedSettlementsOnDemand),这里换成桩。
func TestRoleFreezeTiDBConfirmsInFlightSettlementOnDemand(t *testing.T) {
	f := newGlobalLobbyFixture(t)
	ctx := context.Background()
	const coordinatorSecret = "fixture-only-coordinator-secret-0000"
	const player = uint64(401)
	f.addViewer(t, player)
	participant, err := rolefence.NewParticipantServer(f.db, authority.RoleFencePending, authority.RoleFencePurge, coordinatorSecret)
	require.NoError(t, err)
	_, err = f.db.ExecContext(ctx, "INSERT INTO match_battle_settlement_source(battle_id,player_id,settlement_proto,payload_digest,archived_ms,owner_account,owner_revision,issued_at_ms,inbox_seq,inbox_state,dispatch_state,next_retry_ms) VALUES(940001,?,?,?,1,?,7,1,1,1,1,0)", player, []byte{1}, make([]byte, 32), lobbyFixtureAccount(player))
	require.NoError(t, err)
	applied := false
	f.svcCtx.RefreshPlayerSettlements = func(ctx context.Context, who uint64) (int, error) {
		if !applied {
			return 0, nil
		}
		result, err := f.db.ExecContext(ctx, "UPDATE match_battle_settlement_source SET dispatch_state=2,inbox_state=2 WHERE player_id=? AND dispatch_state=1", who)
		if err != nil {
			return 0, err
		}
		confirmed, err := result.RowsAffected()
		return int(confirmed), err
	}
	freeze := func() *rfpb.PrepareRoleFreezeResponse {
		request := &rfpb.PrepareRoleFreezeRequest{DryRun: true, State: &rfpb.RoleFenceState{PlayerId: player, Account: lobbyFixtureAccount(player), OwnerRevision: 7, FreezeToken: 88, Version: 2, HomeZone: 1}}
		require.NoError(t, serviceauth.Sign(rfpb.RoleFenceParticipant_PrepareRoleFreeze_FullMethodName, request, rolefence.CoordinatorCaller, coordinatorSecret, uint64(time.Now().UnixMilli())))
		reply, err := RoleFreezeParticipant{ParticipantServer: participant, SvcCtx: f.svcCtx}.PrepareRoleFreeze(ctx, request)
		require.NoError(t, err)
		return reply
	}
	require.Equal(t, authority.SettlementBlocker, freeze().GetBlocker(), "结算还没执行,照旧挡")
	applied = true
	require.True(t, freeze().GetClean(), "已执行的当场确认,过户放行")
}
