package logic

// 租约到期清理第一次等持有者释放时把重试提前(hastenFirstHolderReleaseRetry,docs/design/location-release-binding.md §19.8)。
// gate 进程崩溃的场景靠它把「清理中」压进 login 的等待窗口;故障演练见 tools/scripts/fault_drill_gate_orphan_lease.ps1。
// 夹具复用 leasemonitor_scan_test.go(scanTest 前缀)与 leave_release_pending_test.go(leaveRelease 前缀)。

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"shared/redisslot"
)

// 第一次:claim 的截止从 claim 超时提前到 holderReleaseFirstRetryDelay,并到点叫醒本进程。
// 重试时仍在等的:不再提前,保持 claim 超时(持有节点卡住时不能变成每 2 秒一轮)。
func TestLeaseExpiry_FirstHolderReleasePendingBringsRetryForward(t *testing.T) {
	const playerID = uint64(17105)
	sc, _, fake := scanTestSetup(t)
	sc.LeaseCleanupWake = make(chan uint16, 1)
	ctx := context.Background()
	scanTestDisconnect(t, sc, playerID) // 断线中的会话,1 秒后到期
	fake.setLeaveErr(leaveReleasePendingStatus())
	member := strconv.FormatUint(playerID, 10)
	slot := redisslot.PlayerSlot(playerID)
	processingKey := leaseKeysForPlayer(playerID).processing

	before := time.Now()
	claims, err := claimExpiredLeases(ctx, sc, slot, before.Add(2*time.Second), 10, leaseClaimTTL)
	require.NoError(t, err)
	require.Len(t, claims, 1)
	handleLeaseExpiry(ctx, sc, claims[0])
	after := time.Now()
	require.Len(t, fake.leaveCalls(), 1)

	score, err := sc.PlayerRedis.ZScore(ctx, processingKey, member).Result()
	require.NoError(t, err, "claim 必须保留在 processing")
	assert.GreaterOrEqual(t, int64(score), before.Add(holderReleaseFirstRetryDelay).Unix(), "不早于首拍延后")
	assert.LessOrEqual(t, int64(score), after.Add(holderReleaseFirstRetryDelay).Unix(),
		"第一次重试提前到 holderReleaseFirstRetryDelay 之后,不等 claim 超时")
	select {
	case woken := <-sc.LeaseCleanupWake:
		assert.Equal(t, slot, woken, "到点叫醒的是这名玩家的 slot")
	case <-time.After(holderReleaseFirstRetryDelay + 3*time.Second):
		t.Fatal("到点没有叫醒 LeaseMonitor")
	}

	// 重试:会话键已被上一轮 commit 删掉,scene_manager 仍回「等持有者释放」。
	retryAt := time.Now().Add(time.Minute)
	claims, err = claimExpiredLeases(ctx, sc, slot, retryAt, 10, leaseClaimTTL)
	require.NoError(t, err)
	require.Len(t, claims, 1, "截止已过的 claim 回到 ready 后被重新领走")
	handleLeaseExpiry(ctx, sc, claims[0])
	require.Len(t, fake.leaveCalls(), 2)
	score, err = sc.PlayerRedis.ZScore(ctx, processingKey, member).Result()
	require.NoError(t, err)
	assert.Equal(t, retryAt.Add(leaseClaimTTL).Unix(), int64(score), "重试时仍在等的不再提前")
}
