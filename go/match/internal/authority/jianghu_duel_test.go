package authority

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	pb "proto/match"
)

func jianghuTestInvite(id, challenger, target uint64, state pb.JianghuDuelInviteState) *pb.MatchJianghuDuelInvitationRecord {
	return &pb.MatchJianghuDuelInvitationRecord{
		DuelInviteId: id, WritTier: 1, TeamSize: 1, State: uint32(state),
		ChallengerCaptainId: challenger, TargetCaptainId: target, CreatedMs: 1_000, ExpiresMs: 61_000,
	}
}

// 同一个人同时只挂一张战书:别的事务正锁着他的计数行时,下战书、把等队员确认的战书转给他都得等。
// 原来靠「查不到就 FOR UPDATE」,一张都没有时谁也没锁住,两张能同时挂上。每日次数同理,第一次的两张只记一次。
func TestJianghuTiDBTargetCaptainHoldsOnePendingInvite(t *testing.T) {
	s := testStore(t)
	s.DB.SetMaxOpenConns(2) // 占锁的一条、被测的事务一条:事务里再向连接池要一条,就等到超时
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	const now, cooldownMs, target = uint64(1_000), uint64(300_000), uint64(4001)
	pending := pb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_PENDING_TARGET
	awaitingTeam := pb.JianghuDuelInviteState_JIANGHU_DUEL_INVITE_STATE_AWAITING_CHALLENGER_TEAM
	waitsForTarget := func(action func() error) error {
		t.Helper()
		hold, err := s.DB.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer hold.Rollback()
		_, _, err = lockJianghuCaptainTx(ctx, hold, target)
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

	_, err := s.CreateJianghuDuelInvite(ctx, jianghuTestInvite(9401, 3001, target, awaitingTeam), cooldownMs, 2, now)
	require.NoError(t, err, "还在等发起方队员确认,不占对方的名额")
	require.NoError(t, waitsForTarget(func() error {
		_, err := s.CreateJianghuDuelInvite(ctx, jianghuTestInvite(9402, 3002, target, pending), cooldownMs, 2, now)
		return err
	}))
	_, err = s.CreateJianghuDuelInvite(ctx, jianghuTestInvite(9403, 3003, target, pending), cooldownMs, 2, now)
	require.ErrorIs(t, err, ErrJianghuInvitePending)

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

	_, err = s.CreateJianghuDuelInvite(ctx, jianghuTestInvite(9404, 3001, target, pending), cooldownMs, 2, now)
	require.ErrorIs(t, err, ErrJianghuSameTargetCooldown)
	_, err = s.CreateJianghuDuelInvite(ctx, jianghuTestInvite(9405, 3001, 4002, pending), cooldownMs, 2, now)
	require.NoError(t, err)
	_, err = s.CreateJianghuDuelInvite(ctx, jianghuTestInvite(9406, 3001, 4003, pending), cooldownMs, 2, now)
	require.ErrorIs(t, err, ErrJianghuDailyInviteLimitReached, "当天已下两张")
	_, err = s.CreateJianghuDuelInvite(ctx, jianghuTestInvite(9407, 3001, 4003, pending), cooldownMs, 2, now+24*60*60*1000)
	require.NoError(t, err, "次日重新计数")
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
