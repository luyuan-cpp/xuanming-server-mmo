package logic

// 「等持有者释放」的重试提示(leave_release.go 的 holderReleaseRetryMin / withRetryDelay;docs/design/location-release-binding.md
// §19.8,等再入屏障的见 §19.9):随 FailedPrecondition 以 google.rpc.RetryInfo 带回,player_locator 按它排下一次清理重试。
// 夹具沿用 dead_holder_release_test.go(deadHolder 前缀)、leave_release_test.go(leaveRelease 前缀)与 owner_replaced_test.go(replaced 前缀)。

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"scene_manager/internal/metrics"
	"scene_manager/internal/svc"
	"shared/handofffence"
)

// retryDelayOf 取错误里的 RetryInfo;没有时用例失败。
func retryDelayOf(t *testing.T, err error) time.Duration {
	t.Helper()
	st, ok := status.FromError(err)
	require.True(t, ok, "必须是 gRPC 状态错误: %v", err)
	for _, detail := range st.Details() {
		if info, ok := detail.(*errdetails.RetryInfo); ok {
			return info.GetRetryDelay().AsDuration()
		}
	}
	require.FailNow(t, "错误里没有 RetryInfo", "%v", err)
	return 0
}

// 刚开始等 2 秒后再来;已等 t 再等 t(以第一次为起点的指数退避);封顶 30 秒。在等再入屏障的看屏障还剩多久,不看已等多久。
// 码与消息前缀不变:player_locator 按码识别,日志按前缀检索。
func TestHolderReleasePendingError_CarriesRetryDelayFromTheWait(t *testing.T) {
	for _, tc := range []struct {
		waited, barrierLeft, want time.Duration
	}{
		{0, 0, holderReleaseRetryMin},
		{1500 * time.Millisecond, 0, holderReleaseRetryMin},
		{5 * time.Second, 0, 5 * time.Second},
		{16 * time.Second, 0, 16 * time.Second},
		{time.Hour, 0, holderReleaseRetryMax},
		{0, 15 * time.Second, 15 * time.Second},
		{16 * time.Second, 4 * time.Second, 4 * time.Second},
		{16 * time.Second, 100 * time.Millisecond, holderReleaseRetryMin},
		{0, time.Hour, holderReleaseRetryMax},
	} {
		err := newHolderReleasePendingError(1, 50, "10", 3, leaveReleasePending, tc.waited, tc.barrierLeft)
		assert.Equal(t, codes.FailedPrecondition, status.Code(err))
		assert.True(t, strings.HasPrefix(status.Convert(err).Message(), holderReleasePendingMessage+": "), status.Convert(err).Message())
		assert.Equal(t, tc.want, retryDelayOf(t, err), "waited=%s barrierLeft=%s", tc.waited, tc.barrierLeft)
	}
}

// 从 since 起屏障还剩多久;不大于 0 = 已过;墙钟回拨按刚开始算。
func TestBarrierLeftSince(t *testing.T) {
	sc, _ := newTestSvcCtx(t, "")
	barrier, now := sceneReentryBarrier(sc), time.Now()
	assert.Equal(t, barrier-5*time.Second, barrierLeftSince(sc, now.Add(-5*time.Second), now))
	assert.Equal(t, time.Duration(0), barrierLeftSince(sc, now.Add(-barrier), now))
	assert.Negative(t, barrierLeftSince(sc, now.Add(-2*barrier), now))
	assert.Equal(t, barrier, barrierLeftSince(sc, now.Add(time.Minute), now))
}

// 场景服被强杀之后的清理:持有进程已经不在册、只差再入屏障没走完,屏障还剩多久就多久之后再来,屏障一过清理就能做完。
// 「不在册」的四种证据各一例,都摆在 5 秒之前。location 一律原样保留:提示只管多久之后再来,不参与放行。
func TestLeaveScene_RetryDelayIsTheRestOfTheReentryBarrier(t *testing.T) {
	const (
		sceneID = uint64(9470)
		goneAgo = 5 * time.Second
	)
	for i, tc := range []struct {
		name    string
		arrange func(t *testing.T, sc *svc.ServiceContext, mr *miniredis.Miniredis, playerID uint64)
	}{
		{name: "节点号已由同号新进程注册", arrange: func(t *testing.T, _ *svc.ServiceContext, mr *miniredis.Miniredis, playerID uint64) {
			registerKnownInstanceForTest(t, replacedNodeKey, testZoneId, "10", replacedNewInstance)
			forgetInstanceGoneObservationForTest(t, replacedOldInstance)
			observeInstanceGoneAtForTest(replacedOldInstance, goneAgo)
			seedHandoffFenceForTest(t, mr, playerID, holderFenceForTest(3, replacedOldInstance, handofffence.HandoffFenceHeld))
		}},
		{name: "本副本看到节点从注册表消失", arrange: func(_ *testing.T, _ *svc.ServiceContext, _ *miniredis.Miniredis, _ uint64) {
			nodeGoneObservedMu.Lock()
			nodeGoneObservedAt[nodeGoneObservedKey(testZoneId, "10")] = time.Now().Add(-goneAgo)
			nodeGoneObservedMu.Unlock()
		}},
		{name: "领导者写了 death_at", arrange: func(t *testing.T, _ *svc.ServiceContext, mr *miniredis.Miniredis, _ uint64) {
			mr.Del(nodeLoadKey(testZoneId)) // 先写 death_at 再摘负载集
			require.NoError(t, mr.Set(nodeDeathAtKey(testZoneId, "10"), strconv.FormatInt(time.Now().Add(-goneAgo).UnixMilli(), 10)))
		}},
		{name: "别的 zone 的节点", arrange: func(_ *testing.T, sc *svc.ServiceContext, _ *miniredis.Miniredis, _ uint64) {
			sc.Config.ZoneId = testZoneId + 1
			backdateForeignAbsenceForTest(foreignNodeAbsence, nodeGoneObservedKey(testZoneId, "10"), goneAgo)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sc, mr := newTestSvcCtx(t, "")
			installLeaveReleaseRecorder(t)
			clearKnownNodesForTest()
			t.Cleanup(clearKnownNodesForTest)
			markKnownNodesSyncedForTest(t)
			forgetNodeGoneObservationForTest(t, testZoneId, "10")
			playerID := uint64(8370) + uint64(i)
			raw := leaveReleaseSeed(t, mr, playerID, sceneID, "10", 3)
			tc.arrange(t, sc, mr, playerID)

			_, err := NewLeaveSceneLogic(context.Background(), sc).LeaveScene(leaveReleaseRequest(playerID, sceneID))
			requireHolderReleasePending(t, err)
			assert.InDelta(t, (sceneReentryBarrier(sc) - goneAgo).Seconds(), retryDelayOf(t, err).Seconds(), 3)
			assert.Equal(t, raw, leaveCasValue(t, mr, getPlayerLocationKey(playerID)), "屏障没过,location 必须原样保留")
		})
	}
}

// 交接源宽限没走完:宽限还剩多久就多久之后再来,钳在上下限之间。
func TestHolderElsewhereWaiting_RetryDelayIsTheRestOfTheGrace(t *testing.T) {
	const playerID = uint64(8363)
	holders := &fakePlayerStoreHolders{holder: deadHolderSourceRow()}
	sc, _, raw := seedDeadHolderLeave(t, playerID, 9463, holders)
	stubDeadHolderRegistryForTest(t, nil, map[string]string{deadHolderSourceInstance: deadHolderSourceNode})
	grace := sc.Config.EffectiveUnqualifiedHolderRevokeGrace()
	require.Greater(t, grace, holderReleaseRetryMax, "夹具前提:默认宽限比提示上限长")

	for _, tc := range []struct {
		waited, want time.Duration
	}{
		{grace - 5*time.Second, 5 * time.Second},
		{grace - 500*time.Millisecond, holderReleaseRetryMin},
		{0, holderReleaseRetryMax},
	} {
		result, err := releaseDeadPlayerStoreHolderOnce(context.Background(), sc, playerID, deadHolderJudged(raw, tc.waited, nil))
		assert.Equal(t, metrics.DeadHolderReleaseHolderElsewhereWaiting, result)
		assert.Equal(t, codes.FailedPrecondition, status.Code(err))
		assert.Equal(t, tc.want, retryDelayOf(t, err), "waited=%s", tc.waited)
	}
	assert.Empty(t, holders.players, "宽限没走完一律不释放")
}
