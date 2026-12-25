package authority

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	pb "proto/match"
	"shared/rolefence"
	"shared/rolefence/fencetest"
)

func jianghuTestInvite(id, challenger, target uint64, state pb.JianghuDuelInviteState) *pb.MatchJianghuDuelInvitationRecord {
	return &pb.MatchJianghuDuelInvitationRecord{
		DuelInviteId: id, WritTier: 1, TeamSize: 1, State: uint32(state),
		ChallengerCaptainId: challenger, TargetCaptainId: target, CreatedMs: 1_000, ExpiresMs: 61_000,
	}
}

// 同一个人同时只挂一张战书:别的事务正锁着他的护栏行时,下战书、把等队员确认的战书转给他都得等。
// 原来靠「查不到就 FOR UPDATE」,一张都没有时谁也没锁住,两张能同时挂上。每日次数同理,第一次的两张只记一次。
func TestJianghuTiDBTargetCaptainHoldsOnePendingInvite(t *testing.T) {
	s := nativeRoleStore(t)
	s.DB.SetMaxOpenConns(2) // 占锁的一条、被测的事务一条:事务里再向连接池要一条,就等到超时
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	const now, cooldownMs, target = uint64(1_000), uint64(300_000), uint64(4001)
	pending := pb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_PENDING_TARGET
	awaitingTeam := pb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_AWAITING_CHALLENGER_TEAM
	as := map[uint64]context.Context{} // 每名队长自己的会话
	for _, captain := range []uint64{3001, 3002, 3003, target, 4002, 4003} {
		fencetest.Seed(t, ctx, s.DB, captain, "captain", 1)
		as[captain] = nativeRoleActor(t, ctx, captain, "captain", 1)
	}
	waitsForTarget := func(action func() error) error {
		t.Helper()
		hold, err := s.DB.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer hold.Rollback()
		_, err = rolefence.Lock(ctx, hold, target)
		require.NoError(t, err)
		done := make(chan error, 1)
		go func() { done <- action() }()
		select {
		case err = <-done:
			t.Fatalf("没等对方队长的锁就过去了: %v", err)
		case <-time.After(300 * time.Millisecond):
		}
		require.NoError(t, hold.Commit())
		return <-done
	}

	_, err := s.CreateJianghuDuelInvite(as[3001], jianghuTestInvite(9401, 3001, target, awaitingTeam), cooldownMs, 2, now)
	require.NoError(t, err, "还在等发起方队员确认,不占对方的名额")
	require.NoError(t, waitsForTarget(func() error {
		_, err := s.CreateJianghuDuelInvite(as[3002], jianghuTestInvite(9402, 3002, target, pending), cooldownMs, 2, now)
		return err
	}))
	// 他手上已经挂着一张:再约他的人当场被拒,不去等他的护栏行
	hold, err := s.DB.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer hold.Rollback()
	_, err = rolefence.Lock(ctx, hold, target)
	require.NoError(t, err)
	_, err = s.CreateJianghuDuelInvite(as[3003], jianghuTestInvite(9403, 3003, target, pending), cooldownMs, 2, now)
	require.ErrorIs(t, err, ErrJianghuInvitePending)
	require.NoError(t, hold.Rollback())

	var busy bool
	var roster []uint64
	require.NoError(t, waitsForTarget(func() error {
		_, err := s.MutateJianghuDuelInvite(ctx, 9401, func(rec *pb.MatchJianghuDuelInvitationRecord, tx JianghuInviteTx) (bool, error) {
			var err error
			if _, _, roster, err = tx.TeamMembers(rec.ChallengerCaptainId); err != nil {
				return false, err
			}
			busy, err = tx.TargetBusy(rec.TargetCaptainId, now)
			return false, err
		})
		return err
	}))
	require.True(t, busy, "9402 已经挂上,9401 不能再转给他")
	require.Equal(t, []uint64{3001}, roster, "没有队伍的人只有他自己")

	_, err = s.CreateJianghuDuelInvite(as[3001], jianghuTestInvite(9404, 3001, target, pending), cooldownMs, 2, now)
	require.ErrorIs(t, err, ErrJianghuSameTargetCooldown)
	_, err = s.CreateJianghuDuelInvite(as[3001], jianghuTestInvite(9405, 3001, 4002, pending), cooldownMs, 2, now)
	require.NoError(t, err)
	_, err = s.CreateJianghuDuelInvite(as[3001], jianghuTestInvite(9406, 3001, 4003, pending), cooldownMs, 2, now)
	require.ErrorIs(t, err, ErrJianghuDailyInviteLimitReached, "当天已下两张")
	_, err = s.CreateJianghuDuelInvite(as[3001], jianghuTestInvite(9407, 3001, 4003, pending), cooldownMs, 2, now+24*60*60*1000)
	require.NoError(t, err, "次日重新计数")
}

// 两个人同时约同一个人:锁之前都看到他手上是空的,锁住以后再查一次,只成一张。
func TestJianghuTiDBTwoChallengersAtOnceLeaveOneInvite(t *testing.T) {
	s := nativeRoleStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	const target = uint64(4011)
	for _, captain := range []uint64{3011, 3012, target} {
		fencetest.Seed(t, ctx, s.DB, captain, "captain", 1)
	}
	hold, err := s.DB.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer hold.Rollback()
	_, err = rolefence.Lock(ctx, hold, target)
	require.NoError(t, err)
	results := make(chan error, 2)
	for i, challenger := range []uint64{3011, 3012} {
		actor := nativeRoleActor(t, ctx, challenger, "captain", 1)
		invite := jianghuTestInvite(uint64(9411+i), challenger, target, pb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_PENDING_TARGET)
		go func() {
			_, err := s.CreateJianghuDuelInvite(actor, invite, 300_000, 20, 1_000)
			results <- err
		}()
	}
	time.Sleep(300 * time.Millisecond) // 两笔都等在他的护栏行上
	require.Empty(t, results)
	require.NoError(t, hold.Commit())
	refused := 0
	for range 2 {
		if err := <-results; err != nil {
			require.ErrorIs(t, err, ErrJianghuInvitePending)
			refused++
		}
	}
	require.Equal(t, 1, refused)
	require.Equal(t, 1, countRows(t, s, "SELECT COUNT(*) FROM match_jianghu_duel_invitation WHERE target_captain_id=?", target))
}

// 有一方队长已经注销:下战书、应答都拒绝,什么行都不写。收尾删完了还没提交,应答要等它,不能只读一眼;
// 从没在本库锁过副本的人先从目录补上再锁,不能因为没有这一行就当成没注销。
func TestJianghuTiDBRemovedCaptainWritesNothing(t *testing.T) {
	s, directory := healStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	const now, cooldownMs, lateUnseen = uint64(1_000), uint64(300_000), uint64(9703)
	pending := pb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_PENDING_TARGET
	as := map[uint64]context.Context{}
	for _, captain := range []uint64{lateStays, lateRemoved} {
		directory.Set(captain, "captain", 1, 0)
		as[captain] = nativeRoleActor(t, ctx, captain, "captain", 1)
	}
	countersOf := func(captain uint64) int {
		return countRows(t, s, "SELECT COUNT(*) FROM match_jianghu_duel_cooldown WHERE challenger_player_id=?", captain)
	}

	_, err := s.CreateJianghuDuelInvite(as[lateStays], jianghuTestInvite(9761, lateStays, lateRemoved, pending), cooldownMs, 20, now)
	require.NoError(t, err)
	_, err = rolefence.Read(ctx, s.DB, lateRemoved)
	require.NoError(t, err, "两人都没排过队,副本行是这次从目录补上的")
	require.Equal(t, 2, countersOf(lateStays), "同目标冷却一行、每日次数一行")
	require.Zero(t, countersOf(lateRemoved), "他没下过战书,不给他建行")

	var answered error
	waitsForPurge(t, ctx, s, func() error {
		_, answered = s.MutateJianghuDuelInvite(ctx, 9761, func(*pb.MatchJianghuDuelInvitationRecord, JianghuInviteTx) (bool, error) {
			t.Error("有一方已注销,不该走到改战书这一步")
			return false, nil
		})
		return nil
	})
	require.ErrorIs(t, answered, ErrOriginalPlayer)

	directory.Set(lateUnseen, "", 2, 0) // 目录里已注销,本库没有他的副本行
	for _, invite := range [][2]uint64{{lateStays, lateRemoved}, {lateRemoved, lateStays}, {lateStays, lateUnseen}} {
		// 冷却已过、对方手上没有挂着的战书:拦下它的只能是注销
		_, err = s.CreateJianghuDuelInvite(as[invite[0]], jianghuTestInvite(9762, invite[0], invite[1], pending), cooldownMs, 20, now+cooldownMs)
		require.ErrorIs(t, err, ErrOriginalPlayer, "%d 约 %d", invite[0], invite[1])
	}
	require.Zero(t, countersOf(lateRemoved))
	require.Equal(t, 2, countersOf(lateStays))
	require.Zero(t, countRows(t, s, "SELECT COUNT(*) FROM match_jianghu_duel_invitation"), "他注销之前那一张随收尾删掉,之后一张都没写进来")
}

// 发起人下新战书时顺手删自己的旧行:过期满保留期的战书、早就过了的同目标冷却。保留期内的、还在冷却的、每日计数和别人的都不动。
func TestJianghuTiDBNewInviteTrimsHisOldRows(t *testing.T) {
	s := nativeRoleStore(t)
	ctx := context.Background()
	const captain, target, other, cutoff = uint64(3021), uint64(4021), uint64(3022), uint64(100_000)
	now := cutoff + uint64(inviteRetention.Milliseconds())
	for _, player := range []uint64{captain, target} {
		fencetest.Seed(t, ctx, s.DB, player, "captain", 1)
	}
	for _, old := range []struct{ id, from, expires uint64 }{{9421, captain, cutoff - 1}, {9422, captain, cutoff}, {9423, other, cutoff - 1}} {
		rec := jianghuTestInvite(old.id, old.from, 4022, pb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_MATCHED)
		rec.ExpiresMs = old.expires
		insertPendingFixture(t, s, "match_jianghu_duel_invitation", rec)
	}
	for _, cooldown := range []*pb.MatchJianghuDuelCooldownRecord{
		{ChallengerPlayerId: captain, TargetPlayerId: 4022, CooldownUntilMs: now - 1},
		{ChallengerPlayerId: captain, TargetPlayerId: 4023, CooldownUntilMs: now},
		{ChallengerPlayerId: other, TargetPlayerId: 4022, CooldownUntilMs: 1},
	} {
		insertPendingFixture(t, s, "match_jianghu_duel_cooldown", cooldown)
	}
	invite := jianghuTestInvite(9424, captain, target, pb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_PENDING_TARGET)
	invite.CreatedMs, invite.ExpiresMs = now, now+60_000
	_, err := s.CreateJianghuDuelInvite(nativeRoleActor(t, ctx, captain, "captain", 1), invite, 300_000, 20, now)
	require.NoError(t, err)
	require.Zero(t, countRows(t, s, "SELECT COUNT(*) FROM match_jianghu_duel_invitation WHERE duel_invite_id=9421"))
	require.Equal(t, 3, countRows(t, s, "SELECT COUNT(*) FROM match_jianghu_duel_invitation WHERE duel_invite_id IN (9422,9423,9424)"))
	require.Zero(t, countRows(t, s, "SELECT COUNT(*) FROM match_jianghu_duel_cooldown WHERE challenger_player_id=? AND target_player_id=4022", captain))
	require.Equal(t, 3, countRows(t, s, "SELECT COUNT(*) FROM match_jianghu_duel_cooldown WHERE challenger_player_id=?", captain), "还在冷却的、这次的、每日计数各一行")
	require.Equal(t, 1, countRows(t, s, "SELECT COUNT(*) FROM match_jianghu_duel_cooldown WHERE challenger_player_id=?", other))
}

// 发出的、收到的都列,新的在前;过期的、已经了结的不列。
func TestJianghuTiDBListsActiveInvitesFromBothSides(t *testing.T) {
	s := testStore(t)
	const now, player, other = uint64(2_000), uint64(5001), uint64(5002)
	for _, invite := range []struct {
		id, challenger, target, created, expires uint64
		state                                    pb.JianghuDuelInviteState
	}{
		{9501, player, other, 1_000, 61_000, pb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_AWAITING_CHALLENGER_TEAM},
		{9502, other, player, 1_500, 61_000, pb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_PENDING_TARGET},
		{9503, player, other, 1_200, 61_000, pb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_AWAITING_TARGET_TEAM},
		{9504, other, player, 1_900, now, pb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_PENDING_TARGET},
		{9505, player, other, 1_900, 61_000, pb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_DECLINED},
		{9506, other, 5003, 1_900, 61_000, pb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_PENDING_TARGET},
	} {
		rec := jianghuTestInvite(invite.id, invite.challenger, invite.target, invite.state)
		rec.CreatedMs, rec.ExpiresMs = invite.created, invite.expires
		insertPendingFixture(t, s, "match_jianghu_duel_invitation", rec)
	}
	invites, err := s.ListActiveJianghuDuelInvitesForPlayer(t.Context(), player, now)
	require.NoError(t, err)
	var ids []uint64
	for _, invite := range invites {
		ids = append(ids, invite.DuelInviteId)
	}
	require.Equal(t, []uint64{9502, 9503, 9501}, ids)
}
