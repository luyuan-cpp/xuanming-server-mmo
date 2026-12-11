package authority

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	pb "proto/match"
)

func nativeDirectGroup(t *testing.T, f *nativeSpectatorFixture) (*pb.MatchFormationRecord, []*pb.MatchAuthorityTicketRecord) {
	t.Helper()
	actor12, _, _ := nativeRoleJoin(t, f.store, f.actor, 12)
	ticket12, err := f.store.Ticket(actor12, 12)
	require.NoError(t, err)
	require.NoError(t, f.store.CancelIntent(actor12, 12, ticket12.Ticket, ticket12.RequestId))
	stamp, err := f.store.Now(f.actor)
	require.NoError(t, err)
	profile := &pb.MatchNetworkProfile{PlanId: "direct-observer-plan", SessionBinding: "original", Receipts: []*pb.NetworkProbeReceipt{{Grant: &pb.NetworkProbeGrant{PlayerId: 11, PhysicalRegion: 1, ExpiresAtMs: stamp + 120000}, RttMs: 20, SampleCount: 3, MeasuredAtMs: stamp, ExpiresAtMs: stamp + 120000}}}
	require.NoError(t, f.store.SavePlan(f.actor, 11, profile, stamp+120000))
	formation := &pb.MatchFormationRecord{BattleId: 701, OperationId: uuid.NewString(), PhysicalRegion: 1, TargetNodeId: 1, TargetInstanceId: uuid.NewString(), TargetEndpoint: "127.0.0.1:1", Mode: 5, ConfigId: 1}
	group := []*pb.MatchAuthorityTicketRecord{originalPlayer(f.actor, 11), originalPlayer(actor12, 12)}
	for _, ticket := range group {
		ticket.Ticket = uuid.NewString()
		ticket.RequestId = formation.OperationId
		ticket.Mode = formation.Mode
		ticket.ConfigId = 1
		ticket.TeamSize = 2
	}
	return formation, group
}
func TestDirectTiDBCapturesOriginalExitAndProfileThenRecoversWithoutTouchingNewWatch(t *testing.T) {
	f := nativeSpectator(t)
	watch := f.request()
	oldWatch := f.begin(t, watch)
	formation, group := nativeDirectGroup(t, f)
	key := &pb.MatchDirectIntentRecord{Kind: 2, OwnerId: 44, RequestLow: 101}
	body := []byte("original-guild-launch-and-roster")
	pending, err := f.store.PrepareDirectAdmission(f.actor, key, body, formation, group)
	require.NoError(t, err)
	require.Len(t, pending.SpectatorExits, 1)
	require.Equal(t, watch.RequestId, pending.SpectatorExits[0].OperationId)
	require.Zero(t, pending.BattleId)
	captured, err := DecodeDirectStart(pending)
	require.NoError(t, err)
	for _, ticket := range captured.Tickets {
		actor := f.actor
		if ticket.PlayerId == 12 {
			actor = nativeRoleActor(t, f.actor, 12, "original-12", 7)
		}
		actual, err := f.store.Ticket(actor, ticket.PlayerId)
		require.NoError(t, err)
		require.Equal(t, uint32(0), actual.State)
		require.True(t, TicketOccupied(actual))
	}
	_, err = f.store.CompletePreparedDirect(f.actor, pending)
	require.ErrorIs(t, err, ErrSpectatorBusy)
	replay, err := f.store.PrepareDirectAdmission(f.actor, key, body, nil, nil)
	require.NoError(t, err)
	require.Equal(t, pending.StartOriginal, replay.StartOriginal)
	// 独立探测刷新不改变原pending测量；完成仍只能使用首次原profile。
	actor12 := nativeRoleActor(t, f.actor, 12, "original-12", 7)
	stamp, err := f.store.Now(f.actor)
	require.NoError(t, err)
	replacement := &pb.MatchNetworkProfile{PlanId: "later-plan", SessionBinding: "later", Receipts: []*pb.NetworkProbeReceipt{{Grant: &pb.NetworkProbeGrant{PlayerId: 12, PhysicalRegion: 2, ExpiresAtMs: stamp + 120000}, RttMs: 10, SampleCount: 3, MeasuredAtMs: stamp, ExpiresAtMs: stamp + 120000}}}
	require.NoError(t, f.store.SavePlan(actor12, 12, replacement, stamp+120000))
	ok, err := f.store.AdvanceSpectator(context.Background(), oldWatch, 5)
	require.NoError(t, err)
	require.True(t, ok)
	later := f.request()
	_, err = f.store.SpectatorIntent(f.actor, 11, later)
	require.ErrorIs(t, err, ErrMatchEntryOccupied)
	_, err = f.store.BeginSpectator(f.actor, 11, later, f.formation, f.add)
	require.ErrorIs(t, err, ErrSpectatorBusy)
	result, err := f.store.CompletePreparedDirect(context.Background(), pending)
	require.NoError(t, err)
	require.Equal(t, formation.BattleId, result.BattleId)
	actual, err := f.store.Ticket(actor12, 12)
	require.NoError(t, err)
	require.Equal(t, captured.Tickets[1].NetworkProfile, actual.NetworkProfile)
	work, err := f.store.AcquireWork(f.actor, result.BattleId)
	require.NoError(t, err)
	require.NoError(t, f.store.Finish(f.actor, work, false))
	// pending期间的Intent已回滚；空闲后先沿正式入口建立later的head与原件。
	_, err = f.store.SpectatorIntent(f.actor, 11, later)
	require.NoError(t, err)
	current, err := f.store.BeginSpectator(f.actor, 11, later, f.formation, f.add)
	require.NoError(t, err)
	result, err = f.store.ReserveDirect(f.actor, key, body, nil, nil)
	require.NoError(t, err)
	require.Equal(t, uint32(5), result.State)
	actualWatch, err := f.store.SpectatorForActor(f.actor, 11, later.RequestId)
	require.NoError(t, err)
	require.True(t, proto.Equal(current, actualWatch))
}
func TestDirectTiDBPreparedOriginalRoleChangeRejectsBeforeFormation(t *testing.T) {
	f := nativeSpectator(t)
	formation, group := nativeDirectGroup(t, f)
	pending, err := f.store.PrepareDirectAdmission(f.actor, &pb.MatchDirectIntentRecord{Kind: 2, OwnerId: 44, RequestLow: 102}, []byte("original"), formation, group)
	require.NoError(t, err)
	_, err = f.store.DB.ExecContext(f.actor, "UPDATE role_fence SET owner_revision=8,version=version+1 WHERE player_id=12")
	require.NoError(t, err)
	_, err = f.store.CompletePreparedDirect(context.Background(), pending)
	require.ErrorIs(t, err, ErrOriginalPlayer)
	var count int
	require.NoError(t, f.store.DB.QueryRowContext(f.actor, "SELECT COUNT(*) FROM match_formation WHERE battle_id=701").Scan(&count))
	require.Zero(t, count)
}
func TestDirectTiDBFixedPendingHighWaterDoesNotIncludeLaterInputs(t *testing.T) {
	s := nativeRoleStore(t)
	var through DirectCursor
	for batch := uint64(1); batch <= 3; batch++ {
		actorA, a, _ := nativeRoleJoin(t, s, context.Background(), 30+batch*2)
		actorB, b, _ := nativeRoleJoin(t, s, context.Background(), 31+batch*2)
		require.NoError(t, s.CancelIntent(actorA, a.PlayerId, a.Ticket, a.RequestId))
		require.NoError(t, s.CancelIntent(actorB, b.PlayerId, b.Ticket, b.RequestId))
		formation := &pb.MatchFormationRecord{BattleId: 800 + batch, OperationId: uuid.NewString(), PhysicalRegion: 1, TargetNodeId: 1, TargetInstanceId: uuid.NewString(), TargetEndpoint: "127.0.0.1:1", Mode: 3, ConfigId: 1}
		_, err := s.PrepareDirectAdmission(context.Background(), &pb.MatchDirectIntentRecord{Kind: 2, OwnerId: 44, RequestLow: batch}, []byte("original"), formation, []*pb.MatchAuthorityTicketRecord{a, b})
		require.NoError(t, err)
		if batch == 2 {
			through, err = s.DirectAdmissionHighWater(context.Background())
			require.NoError(t, err)
		}
	}
	rows, err := s.DirectAdmissionsThrough(context.Background(), DirectCursor{}, through)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	require.Equal(t, uint64(1), rows[0].RequestLow)
	require.Equal(t, uint64(2), rows[1].RequestLow)
}

// 在用的每个类型号都被准入接受;只有玩家本人发起的三种要核调用者。加了类型号却没在 direct_admission.go 里登记,这里先红。
func TestDirectIntentKindsInUseAndWhoStartsThem(t *testing.T) {
	startedByPlayer := map[uint32]bool{DirectKindPlayerLaunch: true, DirectKindChallenge: true, DirectKindTacticalPuzzle: true}
	for kind := DirectKindPlayerLaunch; kind <= DirectKindTacticalPuzzle; kind++ {
		require.True(t, validDirectIntentKind(kind), "kind %d", kind)
		require.Equal(t, startedByPlayer[kind], directIntentOwnedBySession(kind), "kind %d", kind)
	}
	require.False(t, validDirectIntentKind(0))
	require.False(t, validDirectIntentKind(DirectKindTacticalPuzzle+1))
}

// 服务端代全员发起的意图(赛事、瑞兽迎春、帮战、生死状):调用里没有主人的会话,有的主人根本不是玩家。查原件与准入都不核调用者,
// 主人列留空;全员归属仍由票据上的原件锁真实护栏核对。2026-12-10 之前查原件只对帮会活动与帮战免核、准入只收到类型号 6,
// 赛事、瑞兽迎春、生死状、残局坊在真实护栏下开不了局,而原有用例都用放行替身,测不到。
func TestDirectTiDBServerStartedIntentsNeedNoCallerSession(t *testing.T) {
	s := nativeRoleStore(t)
	for index, kind := range []uint32{DirectKindTournament, DirectKindFestivalBeast, DirectKindGuildWar, DirectKindJianghuDuel} {
		offset := uint64(index)
		key := &pb.MatchDirectIntentRecord{Kind: kind, OwnerId: 9000 + offset, RequestHigh: 1, RequestLow: 1}
		found, payload, err := s.FindDirect(context.Background(), key)
		require.NoError(t, err, "kind %d", kind)
		require.Nil(t, found)
		require.Nil(t, payload)
		if kind == DirectKindFestivalBeast {
			// 瑞兽迎春的准入还要成局原件里的活动开放时间窗,这里只核查原件这一步。
			continue
		}
		actorA, a, _ := nativeRoleJoin(t, s, context.Background(), 60+offset*2)
		actorB, b, _ := nativeRoleJoin(t, s, context.Background(), 61+offset*2)
		require.NoError(t, s.CancelIntent(actorA, a.PlayerId, a.Ticket, a.RequestId))
		require.NoError(t, s.CancelIntent(actorB, b.PlayerId, b.Ticket, b.RequestId))
		formation := &pb.MatchFormationRecord{BattleId: 900 + offset, OperationId: uuid.NewString(), PhysicalRegion: 1, TargetNodeId: 1, TargetInstanceId: uuid.NewString(), TargetEndpoint: "127.0.0.1:1", Mode: 3, ConfigId: 1}
		prepared, err := s.PrepareDirectAdmission(context.Background(), key, []byte("original"), formation, []*pb.MatchAuthorityTicketRecord{a, b})
		require.NoError(t, err, "kind %d", kind)
		require.True(t, prepared.ExitPrepared)
		require.Empty(t, prepared.OwnerAccount)
		_, payload, err = s.FindDirect(context.Background(), key)
		require.NoError(t, err, "kind %d", kind)
		require.Equal(t, []byte("original"), payload)
	}
}

// 玩家本人发起的意图(这里用残局坊)照旧核调用者:别人的会话、没有会话都查不了原件也准入不了;本人会话准入后,原件记他的归属。
func TestDirectTiDBPlayerStartedIntentStillRequiresTheOwnerSession(t *testing.T) {
	s := nativeRoleStore(t)
	owner, ownerTicket, _ := nativeRoleJoin(t, s, context.Background(), 71)
	other, otherTicket, _ := nativeRoleJoin(t, s, context.Background(), 72)
	require.NoError(t, s.CancelIntent(owner, ownerTicket.PlayerId, ownerTicket.Ticket, ownerTicket.RequestId))
	require.NoError(t, s.CancelIntent(other, otherTicket.PlayerId, otherTicket.Ticket, otherTicket.RequestId))
	key := &pb.MatchDirectIntentRecord{Kind: DirectKindTacticalPuzzle, OwnerId: 71, RequestHigh: 1, RequestLow: 1}
	group := []*pb.MatchAuthorityTicketRecord{ownerTicket, otherTicket}
	formation := &pb.MatchFormationRecord{BattleId: 950, OperationId: uuid.NewString(), PhysicalRegion: 1, TargetNodeId: 1, TargetInstanceId: uuid.NewString(), TargetEndpoint: "127.0.0.1:1", Mode: 3, ConfigId: 1}
	for _, stranger := range []context.Context{context.Background(), other} {
		_, _, err := s.FindDirect(stranger, key)
		require.ErrorIs(t, err, ErrOriginalPlayer)
		_, err = s.PrepareDirectAdmission(stranger, key, []byte("original"), formation, group)
		require.ErrorIs(t, err, ErrOriginalPlayer)
	}
	prepared, err := s.PrepareDirectAdmission(owner, key, []byte("original"), formation, group)
	require.NoError(t, err)
	require.Equal(t, ownerTicket.OwnerAccount, prepared.OwnerAccount)
	require.Equal(t, ownerTicket.OwnerRevision, prepared.OwnerRevision)
	_, payload, err := s.FindDirect(owner, key)
	require.NoError(t, err)
	require.Equal(t, []byte("original"), payload)
}
