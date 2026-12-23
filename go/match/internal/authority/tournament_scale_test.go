package authority

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"match/internal/metrics"
	"shared/rolefence/fencetest"
)

// 总览与积分榜的计数缓存:一秒内同一对象不回库;没见过的、过期的一次回库补齐;没有计数的按 0 记,同样缓存;种类不同是另一个对象。
func TestTournamentTallyCacheReadsEachSubjectOncePerSecond(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	stored := map[uint64]uint32{7: 3}
	var loads [][]uint64
	var whileLoading func()
	c := tournamentTallyCache{
		nowFn: func() time.Time { return now },
		loadFn: func(_ context.Context, _ queryer, _, _ uint32, ids []uint64) (map[uint64]uint32, error) {
			loads = append(loads, ids)
			if whileLoading != nil {
				whileLoading()
			}
			out := map[uint64]uint32{}
			for _, id := range ids {
				if n, ok := stored[id]; ok {
					out[id] = n
				}
			}
			return out, nil
		},
	}
	ctx := context.Background()
	got, err := c.sums(ctx, nil, 1, tournamentTallyCheer, []uint64{7, 8})
	require.NoError(t, err)
	require.Equal(t, map[uint64]uint32{7: 3, 8: 0}, got)

	stored[7], stored[8] = 4, 1
	now = now.Add(tournamentTallyCacheTTL - time.Millisecond)
	got, err = c.sums(ctx, nil, 1, tournamentTallyCheer, []uint64{7, 8, 9})
	require.NoError(t, err)
	require.Equal(t, map[uint64]uint32{7: 3, 8: 0, 9: 0}, got, "一秒内用缓存,只有没见过的 9 回库")

	now = now.Add(time.Millisecond)
	got, err = c.sums(ctx, nil, 1, tournamentTallyCheer, []uint64{7})
	require.NoError(t, err)
	require.Equal(t, map[uint64]uint32{7: 4}, got, "过期以后回库")
	got, err = c.sums(ctx, nil, 1, tournamentTallyPredictA, []uint64{7})
	require.NoError(t, err)
	require.Equal(t, map[uint64]uint32{7: 4}, got)
	require.Equal(t, [][]uint64{{7, 8}, {9}, {7}, {7}}, loads)

	// 过期那一刻同时来的请求只有头一个回库,其余先用旧值:热门队的助威数几千人在读,不能一起回库。
	stored[7], loads = 5, nil
	now = now.Add(tournamentTallyCacheTTL)
	whileLoading = func() {
		stale, err := c.sums(ctx, nil, 1, tournamentTallyCheer, []uint64{7})
		require.NoError(t, err)
		require.Equal(t, map[uint64]uint32{7: 4}, stale)
	}
	got, err = c.sums(ctx, nil, 1, tournamentTallyCheer, []uint64{7})
	require.NoError(t, err)
	require.Equal(t, map[uint64]uint32{7: 5}, got)
	require.Equal(t, [][]uint64{{7}}, loads)
}

// 一拍的时间预算:用完就停,留时间给同一拍里的开局与配对;但每种活至少做一批,积压再多也往前走。
func TestTournamentBatchesStopWhenTheBudgetIsSpent(t *testing.T) {
	spent, left := time.Now().Add(-time.Second), time.Now().Add(time.Minute)
	require.True(t, tournamentMayRunBatch(0, spent))
	require.False(t, tournamentMayRunBatch(1, spent))
	require.True(t, tournamentMayRunBatch(1, left))
	require.False(t, tournamentMayRunBatch(tournamentSweepBatchesPerCall, left))
}

// 闸要真能挡住人:有事务锁着一条时,锁全部的一方等它提交才过得去。闸行原来不落库,读已提交下行不存在就没锁住,谁也不等谁。
func TestTournamentTiDBGatesReallyExclude(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	for _, kind := range []uint32{tournamentGatePairing, tournamentGateSpectator} {
		one, err := s.DB.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer one.Rollback()
		require.NoError(t, lockTournamentGateTx(ctx, one, 1, kind, 9300))

		all := make(chan error, 1)
		go func() {
			tx, err := s.DB.BeginTx(ctx, nil)
			if err == nil {
				defer tx.Rollback()
				err = lockAllTournamentGatesTx(ctx, tx, 1, kind)
			}
			all <- err
		}()
		select {
		case err := <-all:
			t.Fatalf("那一条还锁着,锁全部的就过去了: %v", err)
		case <-time.After(500 * time.Millisecond):
		}
		require.NoError(t, one.Commit())
		require.NoError(t, <-all)
	}
}

// 同一人同时应两队的邀请:进一队,另一边回「已入队」。原来两边各持一队、再互等对方手里那张邀请,必有一边报死锁。
func TestTournamentTiDBAcceptingTwoInvitesAtOnceJoinsOneSquad(t *testing.T) {
	s := nativeRoleStore(t)
	ctx := context.Background()
	const invitee = uint64(9320)
	fencetest.Seed(t, ctx, s.DB, invitee, "invitee", 1)
	actor := nativeRoleActor(t, ctx, invitee, "invitee", 1)
	squads := []uint64{931, 932}
	for i, squadID := range squads {
		captain := uint64(9301 + i)
		account := fmt.Sprintf("captain-%d", captain)
		fencetest.Seed(t, ctx, s.DB, captain, account, 1)
		captainActor := nativeRoleActor(t, ctx, captain, account, 1)
		_, err := s.CreateTournamentSquad(captainActor, captain, "队长", 1, fmt.Sprintf("同应队%d", squadID), 1, squadID)
		require.NoError(t, err)
		_, err = s.InviteTournamentMember(captainActor, captain, invitee, "")
		require.NoError(t, err)
	}
	deadlocks := metrics.TxRollbackValue("1213")
	results := make(chan error, len(squads))
	for _, squadID := range squads {
		go func() {
			_, err := s.RespondTournamentInvite(actor, invitee, "受邀者", 1, squadID, true)
			results <- err
		}()
	}
	joined := 0
	for range squads {
		if err := <-results; err == nil {
			joined++
		} else {
			require.ErrorIs(t, err, ErrTournamentAlreadyInSquad)
		}
	}
	require.Equal(t, 1, joined)
	require.Equal(t, deadlocks, metrics.TxRollbackValue("1213"), "Fenced 会重做死锁的事务,返回值里看不到,要看计数")
}
