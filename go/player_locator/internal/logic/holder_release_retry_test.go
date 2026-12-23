package logic

// 「等持有者释放」的清理重试按 scene_manager 随错误给的提示排(google.rpc.RetryInfo,docs/design/location-release-binding.md §19.8):
// 提示的读取与信任边界上的钳制、租约到期清理与登出入队怎么用它、处理完的 claim 从心跳交还之后截止不再被续回认领超时。
// gate 进程崩溃的场景靠它把「清理中」压进 login 的等待窗口;故障演练见 tools/scripts/fault_drill_gate_orphan_lease.ps1。
// 夹具复用 leasemonitor_scan_test.go(scanTest 前缀)与 leave_release_pending_test.go(leaveRelease 前缀)。

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"

	pb "proto/player_locator"
	"shared/redisslot"
)

// holderReleasePendingStatusWithRetry 是 scene_manager 带重试提示的「等持有者释放」。
func holderReleasePendingStatusWithRetry(t *testing.T, delay time.Duration) error {
	t.Helper()
	st, err := status.New(codes.FailedPrecondition, "holder_release_pending: player=1 scene=50 node=10 owner_epoch=3 verdict=pending waited=0s").
		WithDetails(&errdetails.RetryInfo{RetryDelay: durationpb.New(delay)})
	require.NoError(t, err)
	return st.Err()
}

// processingDeadline 读这名玩家清理 claim 的截止(unix 秒);不在 processing 时为 -1。不调 require,可以在别的 goroutine 里调。
func processingDeadline(ctx context.Context, rdb redis.UniversalClient, playerID uint64) int64 {
	score, err := rdb.ZScore(ctx, leaseKeysForPlayer(playerID).processing, strconv.FormatUint(playerID, 10)).Result()
	if err != nil {
		return -1
	}
	return int64(score)
}

// 提示来自另一个服务:没有、不大于 0 都按没给(0),超过认领超时按认领超时;别的详情不当提示。
func TestHolderReleaseRetryHint_ClampsTheHintAtTheTrustBoundary(t *testing.T) {
	assert.Equal(t, 5*time.Second, holderReleaseRetryHint(holderReleasePendingStatusWithRetry(t, 5*time.Second)))
	assert.Equal(t, time.Duration(0), holderReleaseRetryHint(leaveReleasePendingStatus()), "没有提示")
	assert.Equal(t, time.Duration(0), holderReleaseRetryHint(holderReleasePendingStatusWithRetry(t, 0)))
	assert.Equal(t, time.Duration(0), holderReleaseRetryHint(holderReleasePendingStatusWithRetry(t, -time.Second)))
	assert.Equal(t, leaseClaimTTL, holderReleaseRetryHint(holderReleasePendingStatusWithRetry(t, time.Hour)), "封顶认领超时")
	assert.Equal(t, time.Duration(0), holderReleaseRetryHint(errors.New("not a status")))
	other, err := status.New(codes.FailedPrecondition, "holder_release_pending").WithDetails(&errdetails.ErrorInfo{Reason: "OTHER"})
	require.NoError(t, err)
	assert.Equal(t, time.Duration(0), holderReleaseRetryHint(other.Err()), "别的详情不当提示")
}

// 提示经 notifySceneManagerLeave 带出来,与别的清理错误 errors.Join 之后照样取得到;仍识别为等持有者释放。
func TestNotifySceneManagerLeave_CarriesTheRetryHint(t *testing.T) {
	const playerID = uint64(17121)
	sc, fake, session := leaveReleaseSetup(t, playerID)
	fake.setLeaveErr(holderReleasePendingStatusWithRetry(t, 4*time.Second))
	err := notifySceneManagerLeave(context.Background(), sc, session)
	require.Error(t, err)
	assert.True(t, errors.Is(err, errHolderReleasePending))
	joined := errors.Join(nil, err)
	assert.True(t, isOnlyHolderReleasePending(joined))
	assert.Equal(t, 4*time.Second, holderReleaseRetryAfter(joined))
	assert.Equal(t, time.Duration(0), holderReleaseRetryAfter(errors.New("scene manager down")))
}

// 租约到期清理:有提示按提示;没有提示时第一次处理(会话键还在)按 holderReleaseFirstRetryDelay,重试时按认领超时(返回 0)。
// handleLeaseExpiry 只报间隔、不动截止:截止由 processSlots 交还心跳之后排(scheduleCleanupRetry)。
func TestLeaseExpiry_HolderReleasePendingReportsTheRetryDelay(t *testing.T) {
	const playerID = uint64(17105)
	sc, _, fake := scanTestSetup(t)
	ctx := context.Background()
	scanTestDisconnect(t, sc, playerID) // 断线中的会话,1 秒后到期
	slot := redisslot.PlayerSlot(playerID)
	deadline := func() int64 { return processingDeadline(ctx, sc.PlayerRedis, playerID) }

	fake.setLeaveErr(leaveReleasePendingStatus())
	claimAt := time.Now().Add(2 * time.Second)
	claims, err := claimExpiredLeases(ctx, sc, slot, claimAt, 10, leaseClaimTTL)
	require.NoError(t, err)
	require.Len(t, claims, 1)
	assert.Equal(t, holderReleaseFirstRetryDelay, handleLeaseExpiry(ctx, sc, claims[0]), "第一次处理、没有提示")
	assert.Equal(t, claimAt.Add(leaseClaimTTL).Unix(), deadline(), "claim 保留在 processing,handleLeaseExpiry 不动截止")

	// 重试:会话键已被上一轮 commit 删掉,scene_manager 仍回「等持有者释放」、没有提示。
	retryAt := time.Now().Add(time.Minute)
	claims, err = claimExpiredLeases(ctx, sc, slot, retryAt, 10, leaseClaimTTL)
	require.NoError(t, err)
	require.Len(t, claims, 1, "截止已过的 claim 回到 ready 后被重新领走")
	assert.Equal(t, time.Duration(0), handleLeaseExpiry(ctx, sc, claims[0]), "重试、没有提示:按认领超时")

	fake.setLeaveErr(holderReleasePendingStatusWithRetry(t, 8*time.Second))
	retryAt = retryAt.Add(time.Minute)
	claims, err = claimExpiredLeases(ctx, sc, slot, retryAt, 10, leaseClaimTTL)
	require.NoError(t, err)
	require.Len(t, claims, 1)
	assert.Equal(t, 8*time.Second, handleLeaseExpiry(ctx, sc, claims[0]), "有提示按提示")
	require.Len(t, fake.leaveCalls(), 3)
}

// scene_manager 不可用(例如与场景服一起重启)时不等认领超时才重试:login 至多替重登的玩家等 25 秒,清理赶不上就会推进场失败。
// 第一次处理与重试(会话键已被上一轮删掉)同一个间隔。
func TestLeaseExpiry_FailedNotificationIsRetriedWithinTheLoginWait(t *testing.T) {
	const playerID = uint64(17108)
	sc, _, fake := scanTestSetup(t)
	ctx := context.Background()
	scanTestDisconnect(t, sc, playerID)
	fake.setLeaveErr(status.Error(codes.Unavailable, "scene_manager is restarting"))
	for attempt := 1; attempt <= 2; attempt++ {
		claimAt := time.Now().Add(time.Duration(attempt) * time.Minute)
		claims, err := claimExpiredLeases(ctx, sc, redisslot.PlayerSlot(playerID), claimAt, 10, leaseClaimTTL)
		require.NoError(t, err)
		require.Len(t, claims, 1, "attempt %d", attempt)
		assert.Equal(t, cleanupFailureRetryDelay, handleLeaseExpiry(ctx, sc, claims[0]), "attempt %d", attempt)
	}
}

// processSlots 端到端:等持有者释放时把截止排到提示之后,并到点叫醒本进程处理这名玩家的 slot。
func TestProcessSlots_SchedulesTheHolderReleaseRetryFromTheHint(t *testing.T) {
	const playerID = uint64(17106)
	sc, _, fake := scanTestSetup(t)
	sc.LeaseCleanupWake = make(chan uint16, 1)
	ctx := context.Background()
	scanTestDisconnect(t, sc, playerID)
	fake.setLeaveErr(holderReleasePendingStatusWithRetry(t, 3*time.Second))
	slot := redisslot.PlayerSlot(playerID)
	monitor := newLeaseMonitor(sc, fixedSlots(nil), LeaseMonitorParams{})
	monitor.now = func() time.Time { return time.Now().Add(2 * time.Second) } // 租约 1 秒后到期

	before := time.Now()
	monitor.processSlots(ctx, []uint16{slot})
	after := time.Now()
	require.Len(t, fake.leaveCalls(), 1)
	got := processingDeadline(ctx, sc.PlayerRedis, playerID)
	assert.GreaterOrEqual(t, got, before.Add(3*time.Second).Unix(), "不早于提示")
	assert.LessOrEqual(t, got, after.Add(3*time.Second).Unix(), "按提示排,不等认领超时")
	select {
	case woken := <-sc.LeaseCleanupWake:
		assert.Equal(t, slot, woken, "到点叫醒的是这名玩家的 slot")
		assert.False(t, time.Now().Before(before.Add(3*time.Second)), "不早于提示叫醒")
	case <-time.After(3*time.Second + 3*time.Second):
		t.Fatal("到点没有叫醒 LeaseMonitor")
	}
}

// 登出入队的首拍同样按提示排:提示 7 秒,5 秒时还领不到,9 秒时领得到。
func TestMarkOffline_HolderReleasePendingEnqueuesOnTheHint(t *testing.T) {
	const playerID = uint64(17107)
	sc, fake, session := leaveReleaseSetup(t, playerID)
	ctx := context.Background()
	fake.setLeaveErr(holderReleasePendingStatusWithRetry(t, 7*time.Second))

	start := time.Now()
	_, err := NewMarkOfflineLogic(ctx, sc).MarkOffline(&pb.MarkOfflineRequest{
		PlayerId: playerID, ExpectedSessionId: session.SessionId, ExpectedSessionVersion: session.SessionVersion,
	})
	require.NoError(t, err)
	slot := redisslot.PlayerSlot(playerID)
	early, err := claimExpiredLeases(ctx, sc, slot, start.Add(5*time.Second), 10, 5*time.Second)
	require.NoError(t, err)
	assert.Empty(t, early)
	claims, err := claimExpiredLeases(ctx, sc, slot, start.Add(9*time.Second), 10, 5*time.Second)
	require.NoError(t, err)
	require.Len(t, claims, 1)
}

// 交还的 claim 心跳不再续:排定的截止留着;没交还的照常续。release 等在途的那一轮做完才返回,之后的各轮都不碰它。
// 以前心跳给整批 claim 一直续到这一批处理完,批处理超过一个心跳间隔时,先处理完的那条被续回认领超时,提前的重试就没了。
func TestLeaseClaimHeartbeat_ReleasedClaimKeepsItsScheduledDeadline(t *testing.T) {
	sc, _, _ := scanTestSetup(t)
	ctx := context.Background()
	const released, kept = uint64(17111), uint64(17112)
	var claims []leaseClaim
	for _, playerID := range []uint64{released, kept} {
		scanTestDisconnect(t, sc, playerID)
		got, err := claimExpiredLeases(ctx, sc, redisslot.PlayerSlot(playerID), time.Now().Add(2*time.Second), 10, leaseClaimTTL)
		require.NoError(t, err)
		require.Len(t, got, 1)
		claims = append(claims, got[0])
	}
	deadline := func(playerID uint64) int64 { return processingDeadline(ctx, sc.PlayerRedis, playerID) }

	heartbeat := startLeaseClaimHeartbeat(ctx, sc, claims, 20*time.Millisecond, time.Hour)
	defer heartbeat.stop()
	heartbeat.release(claims[0])
	scheduled := time.Now().Add(5 * time.Second)
	_, err := renewLeaseClaims(ctx, sc, claims[:1], scheduled)
	require.NoError(t, err)

	keptBefore := deadline(kept)
	require.Positive(t, keptBefore)
	// 没交还的那条在交还之后又被续了一次(截止按秒记,隔过一秒才看得出变化):这一轮开始于交还之后。
	require.Eventually(t, func() bool { return deadline(kept) > keptBefore }, 5*time.Second, 20*time.Millisecond, "没交还的照常续")
	assert.Equal(t, scheduled.Unix(), deadline(released), "交还之后心跳不再续它")

	none := startLeaseClaimHeartbeat(ctx, sc, nil, time.Second, time.Minute)
	assert.Nil(t, none, "没有 claim 时不起心跳")
	none.release(claims[0])
	none.stop()
}
