package logic

import (
	"context"
	"testing"
	"time"

	"match/internal/constants"
	"match/internal/svc"
	"match/internal/tournament"

	matchpb "proto/match"

	"shared/clusterredis"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"
)

func tournamentCheerTestHub(t *testing.T) (*miniredis.Miniredis, *tournament.SpectateCheerHub) {
	t.Helper()
	mr := miniredis.RunT(t)
	client, err := clusterredis.New(clusterredis.Config{Addrs: []string{mr.Addr()}, PoolSizePerNode: 2}, clusterredis.MatchPrivateKeys)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	return mr, tournament.NewSpectateCheerHub(client, func(context.Context, []uint64) map[uint64]string { return nil })
}

// 只有锦标赛对局能喝彩,本局参战者不能给这场喝彩;观众照常能发。房间事实经本副本的短缓存读,同一场几次发言只回源一次。
func TestTournamentSpectateCheerRejectsParticipants(t *testing.T) {
	orig := loadSpectateChatRoomFn
	defer func() { loadSpectateChatRoomFn = orig }()
	fetches := map[uint64]int{}
	loadSpectateChatRoomFn = func(_ context.Context, _ *svc.ServiceContext, battleID uint64, _ uint64) (*spectateChatRoomInfo, error) {
		fetches[battleID]++
		if battleID == 9103 {
			return nil, nil
		}
		return &spectateChatRoomInfo{
			battleID:     battleID,
			tournament:   battleID == 9101,
			visibility:   visPublic,
			deadlineMs:   nowMs() + 600_000,
			participants: map[uint64]struct{}{1001: {}, 1002: {}},
		}, nil
	}

	_, hub := tournamentCheerTestHub(t)
	sc := &svc.ServiceContext{SpectateCheers: hub, SpectateRooms: svc.NewSpectateRoomCache(time.Now, svc.SpectateRoomCacheTTL)}

	send := func(battleID, playerID uint64) *matchpb.SendTournamentSpectateCheerResponse {
		resp, err := NewTournamentLogic(spectateChatCtx(playerID), sc).SendTournamentSpectateCheer(&matchpb.SendTournamentSpectateCheerRequest{
			BattleId: battleID, PhraseId: 1, Side: 0,
		})
		require.NoError(t, err)
		return resp
	}

	participant := send(9101, 1001)
	require.Equal(t, constants.ErrTournamentSpectateCheerInvalid, participant.GetErrorMessage().GetId())
	require.Zero(t, participant.GetCountA(), "a rejected cheer must not reach the popularity counters")

	spectator := send(9101, 2001)
	require.Zero(t, spectator.GetErrorMessage().GetId())
	require.Equal(t, uint64(1), spectator.GetCountA())
	require.Equal(t, 1, fetches[9101], "both sends within the cache TTL share one formation read")

	again := send(9101, 2001)
	require.Equal(t, constants.ErrTournamentSpectateCheerCooldown, again.GetErrorMessage().GetId())
	require.Equal(t, uint64(1), again.GetCountA(), "a cheer refused by the cooldown still answers with the current counters")
	require.Equal(t, spectator.GetCooldownUntilMs(), again.GetCooldownUntilMs())

	require.Equal(t, constants.ErrTournamentSpectateCheerInvalid, send(9102, 2001).GetErrorMessage().GetId(), "not a tournament battle")
	require.Equal(t, constants.ErrTournamentSpectateCheerInvalid, send(9103, 2001).GetErrorMessage().GetId(), "no such battle")
}

// 观众轮询只读本副本的 1 秒缓存:多少人看同一场都是一次 Redis 读,过期后再读一次。本人的冷却只在刚进场(after_seq=0)时读。
func TestTournamentSpectateCheerPollsShareOneRedisRead(t *testing.T) {
	mr, hub := tournamentCheerTestHub(t)
	now := time.Unix(1_800_000_000, 0)
	sc := &svc.ServiceContext{SpectateCheers: hub, SpectateCheerFeeds: svc.NewSpectateRoomCache(func() time.Time { return now }, svc.SpectateFeedCacheTTL)}
	const battleID uint64 = 9201
	sentAt := nowMs()
	_, until, err := hub.Send(context.Background(), battleID, 2001, 1, 1, sentAt)
	require.NoError(t, err)

	poll := func(playerID, afterSeq uint64) *matchpb.GetTournamentSpectateCheerResponse {
		resp, err := NewTournamentLogic(spectateChatCtx(playerID), sc).GetTournamentSpectateCheer(&matchpb.GetTournamentSpectateCheerRequest{
			BattleId: battleID, AfterSeq: afterSeq,
		})
		require.NoError(t, err)
		require.Zero(t, resp.GetErrorMessage().GetId())
		require.Equal(t, uint64(1), resp.GetCountB())
		return resp
	}
	before := mr.CommandCount()
	for viewer := uint64(1); viewer <= 50; viewer++ {
		require.Empty(t, poll(viewer, 1).GetRecentCheers())
	}
	oneRead := mr.CommandCount() - before
	require.LessOrEqual(t, oneRead, 2, "50 viewers polling the same battle must cost one pipelined read")

	entering := poll(2001, 0)
	require.Len(t, entering.GetRecentCheers(), 1)
	require.Equal(t, until, entering.GetCooldownUntilMs(), "a viewer entering the battle learns their own cooldown")

	before = mr.CommandCount()
	now = now.Add(svc.SpectateFeedCacheTTL)
	poll(1, 1)
	require.Equal(t, oneRead, mr.CommandCount()-before, "an expired feed is read once more")
}
