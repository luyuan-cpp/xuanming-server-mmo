package logic

// 回归(2026-12-05,第二轮审计第 5 轮 partition-core 的后续):读不到本 zone 注册表的副本不当领导者
// (leader_candidacy.go,docs/design/cross-zone-scene-travel.md §11.8)。
//
// 场景:选主锁在 Redis 上,领导者的输入来自 etcd。够不着 etcd、够得着 Redis 的副本照样续得上锁,它的镜像与负载集
// 停在失联那一刻,读得到 etcd 的副本当不上领导者。修复后每个可参选的副本周期性探测 etcd:连续读不到超过上限就
// 让位并停止竞选,读到了再参选。
//
// 修复前红的取法用变异,不回退文件,每次只做一处:
//   - 变异 A:round 里去掉对 unreachableLimit 的判断(读到过一次就一直算读得到)。WithdrawsOnlyAfter… 与
//     UnreadableRegistryReleasesTheLeaderLock 红;
//   - 变异 B:round 里去掉 everReachable(没读到过也参选)。DoesNotCampaignUntil… 红;
//   - 变异 C:withdraw 不等参选返回(去掉 <-c.campaignEnded)。WithdrawsOnlyAfter… 的「round 返回时参选已经结束」
//     与 UnreadableRegistryReleasesTheLeaderLock 的「锁已放」红(后者偶发,前者必现);
//   - 变异 D:探测成功时不更新 lastReachableAt。ASuccessfulProbeRestartsTheClock 红;
//   - 变异 E:run 里去掉 `case <-c.campaignEnded`。RunStopsWhenTheCampaignEndsByItself 超时;
//   - 变异 F:run 去掉 defer c.withdraw()。RunWithdrawsOnShutdown 的「run 返回之前参选已经结束」红。
//
// scene_manager_service.go 的接线(go logic.RunLeaderCandidacy 包住 elector.Run)本文件盯不到:把它改回
// `go elector.Run(ctx, nil)` 本文件仍然全绿。接线由文本契约测试
// tools/scripts/tests/scene_manager_leader_candidacy_alerts_contract.tests.ps1 钉住,行为靠冒烟
// (断开领导者到 etcd 的网络,看它让位、别的副本接任)。
//
// 本文件未运行(AGENTS §10.1),待 Gemini 执行。

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"scene_manager/internal/constants"
	"shared/leader"
)

// candidacyHarness 是一套可以逐轮推进的参选:探测结果与时钟由用例摆,campaign 是记下起停的替身
// (阻塞到 ctx 结束,与 leader.Elector.Run 的约定相同)。
type candidacyHarness struct {
	candidacy *leaderCandidacy
	// clock 与 probeErr 由推进参选的那个 goroutine 读;直接调 round 的用例可以随时改,起 run 的用例在起之前摆好。
	clock    time.Time
	probeErr error

	// started 收每一次参选拿到的 ctx;ended 是已经返回的参选次数。
	started chan context.Context
	ended   atomic.Int32

	// events 是按顺序收到的通报;lastSuspendErr 是最近一次暂停通报带的探测错误。
	events         []string
	lastSuspendErr error
}

func newCandidacyHarness(t *testing.T) *candidacyHarness {
	t.Helper()
	h := &candidacyHarness{
		clock:   time.Unix(1_800_000_000, 0),
		started: make(chan context.Context, 8),
	}
	h.candidacy = &leaderCandidacy{
		probe: func(context.Context) error { return h.probeErr },
		campaign: func(ctx context.Context) {
			h.started <- ctx
			<-ctx.Done()
			h.ended.Add(1)
		},
		unreachableLimit: leaderRegistryUnreachableLimit,
		probeTimeout:     leaderRegistryProbeTimeout,
		now:              func() time.Time { return h.clock },
		onCampaigning:    func() { h.events = append(h.events, "campaigning") },
		onSuspended: func(steppedDown bool, unreachableFor time.Duration, lastErr error) {
			h.events = append(h.events, fmt.Sprintf("suspended stepped_down=%v unreachable_for=%s", steppedDown, unreachableFor))
			h.lastSuspendErr = lastErr
		},
	}
	// 用例结束时收回参选,不留 goroutine。起 run 的用例自己等 run 返回,这里就是空操作。
	t.Cleanup(h.candidacy.withdraw)
	return h
}

// campaigning 报告此刻是不是在参选。只在推进参选的 goroutine 上,或 run 已经返回之后调用。
func (h *candidacyHarness) campaigning() bool {
	return h.candidacy.campaignEnded != nil
}

// requireCampaignStarted 等到一次参选真的被调起,返回它拿到的 ctx。
func (h *candidacyHarness) requireCampaignStarted(t *testing.T) context.Context {
	t.Helper()
	select {
	case campaignCtx := <-h.started:
		return campaignCtx
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for a campaign to start")
		return nil
	}
}

func requireClosedSoon(t *testing.T, done <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out: %s", what)
	}
}

// 进程启动后还没读到过注册表:不参选,只通报一次;读到了才参选。
func TestLeaderCandidacy_DoesNotCampaignUntilTheRegistryIsReadable(t *testing.T) {
	h := newCandidacyHarness(t)
	h.probeErr = errors.New("etcd unreachable")
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		h.candidacy.round(ctx)
		require.False(t, h.campaigning(), "没读到过注册表之前不得参选")
		h.clock = h.clock.Add(leaderRegistryProbeInterval)
	}
	assert.Equal(t, []string{"suspended stepped_down=false unreachable_for=0s"}, h.events, "启动后读不到只通报一次")
	assert.EqualError(t, h.lastSuspendErr, "etcd unreachable")

	h.probeErr = nil
	h.candidacy.round(ctx)
	require.True(t, h.campaigning())
	h.requireCampaignStarted(t)
	assert.Equal(t, "campaigning", h.events[len(h.events)-1])
}

// 参选之后短暂读不到(不超过上限)不让位;超过上限才收回,而且 round 返回时参选已经结束(选主器已经放完锁)。
// 之后一直读不到:不再参选,也不重复通报。读到了:重新参选,拿到的是一条新的 ctx。
func TestLeaderCandidacy_WithdrawsOnlyAfterTheRegistryStaysUnreadableBeyondTheLimit(t *testing.T) {
	h := newCandidacyHarness(t)
	ctx := context.Background()
	h.candidacy.round(ctx)
	first := h.requireCampaignStarted(t)

	h.probeErr = errors.New("etcd unreachable")
	h.clock = h.clock.Add(leaderRegistryUnreachableLimit) // 恰好到上限:还算读得到
	h.candidacy.round(ctx)
	require.True(t, h.campaigning(), "没超过上限不让位:etcd 自己换主的几秒抖动不该换掉领导者")
	require.NoError(t, first.Err())

	h.clock = h.clock.Add(time.Nanosecond)
	h.candidacy.round(ctx)
	require.False(t, h.campaigning(), "超过上限必须收回参选")
	require.Error(t, first.Err(), "收回就是取消参选的 ctx,选主器据此放锁")
	require.EqualValues(t, 1, h.ended.Load(), "round 返回时参选已经结束:等选主器放完锁才算让位")
	unreachableFor := leaderRegistryUnreachableLimit + time.Nanosecond
	assert.Equal(t, []string{"campaigning", "suspended stepped_down=true unreachable_for=" + unreachableFor.String()}, h.events)
	assert.EqualError(t, h.lastSuspendErr, "etcd unreachable")

	h.clock = h.clock.Add(time.Minute)
	h.candidacy.round(ctx)
	require.False(t, h.campaigning(), "读不到期间不参选")
	assert.Len(t, h.events, 2, "同一段暂停只通报一次")

	h.probeErr = nil
	h.candidacy.round(ctx)
	second := h.requireCampaignStarted(t)
	require.NoError(t, second.Err(), "重新参选拿到的是新的 ctx")
	assert.Equal(t, "campaigning", h.events[len(h.events)-1])
}

// 上限从最后一次读到算起,不是从第一次失败算起:中间读到一次,计时重新开始。
func TestLeaderCandidacy_ASuccessfulProbeRestartsTheClock(t *testing.T) {
	h := newCandidacyHarness(t)
	ctx := context.Background()
	h.candidacy.round(ctx)
	h.requireCampaignStarted(t)

	h.probeErr = errors.New("etcd unreachable")
	h.clock = h.clock.Add(leaderRegistryUnreachableLimit - time.Second)
	h.candidacy.round(ctx)

	h.probeErr = nil
	h.clock = h.clock.Add(time.Second)
	h.candidacy.round(ctx)

	h.probeErr = errors.New("etcd unreachable")
	h.clock = h.clock.Add(leaderRegistryUnreachableLimit)
	h.candidacy.round(ctx)

	require.True(t, h.campaigning(), "距最后一次读到恰好一个上限:不让位")
	assert.Equal(t, []string{"campaigning"}, h.events)
}

// 进程退出(服务 ctx 结束):run 收回参选之后才返回。
func TestLeaderCandidacy_RunWithdrawsOnShutdown(t *testing.T) {
	h := newCandidacyHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.candidacy.run(ctx, make(chan time.Time))
	}()
	campaignCtx := h.requireCampaignStarted(t)

	cancel()
	requireClosedSoon(t, done, "run must return after the service context ends")

	require.Error(t, campaignCtx.Err())
	require.EqualValues(t, 1, h.ended.Load(), "run 返回之前参选已经结束")
	require.False(t, h.campaigning())
}

// 选主器自己停了(Elector.Stop:参选在它的 ctx 结束之前返回):run 随之返回,不反复起参选。
func TestLeaderCandidacy_RunStopsWhenTheCampaignEndsByItself(t *testing.T) {
	h := newCandidacyHarness(t)
	var starts atomic.Int32
	h.candidacy.campaign = func(context.Context) { starts.Add(1) }
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.candidacy.run(context.Background(), make(chan time.Time))
	}()

	requireClosedSoon(t, done, "run must return once the elector has stopped on its own")
	require.EqualValues(t, 1, starts.Load(), "选主器停了之后不得再起参选")
}

// 接上真的选主器(shared/leader,锁在 miniredis 上):读不到注册表超过上限时锁被主动放掉,不是等它过期
// (miniredis 的时钟不会自己前进),接任者不用等一个锁 TTL;读到之后重新参选并当选。
func TestLeaderCandidacy_UnreadableRegistryReleasesTheLeaderLock(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	lockKey := LeaderLockKey(testZoneId)
	elector := leader.New(leader.NewUniversalStore(sc.Redis.UniversalClient()), lockKey, leader.Options{ID: "replica-a"})
	h := newCandidacyHarness(t)
	h.candidacy.campaign = func(campaignCtx context.Context) { elector.Run(campaignCtx, nil) }
	ctx := context.Background()

	h.candidacy.round(ctx)
	require.Eventually(t, elector.IsLeader, 3*time.Second, 10*time.Millisecond, "读得到注册表:参选并当选")
	require.True(t, mr.Exists(lockKey), "前提:选主锁在 Redis 里")

	h.probeErr = errors.New("etcd unreachable")
	h.clock = h.clock.Add(leaderRegistryUnreachableLimit + time.Nanosecond)
	h.candidacy.round(ctx)
	require.False(t, elector.IsLeader(), "读不到注册表超过上限:让位")
	require.False(t, mr.Exists(lockKey), "让位是主动放锁,读得到 etcd 的副本下一次竞选就能接任")

	h.probeErr = nil
	h.candidacy.round(ctx)
	require.Eventually(t, elector.IsLeader, 3*time.Second, 10*time.Millisecond, "读到了:重新参选")
	require.True(t, mr.Exists(lockKey))
}

// 取值之间的关系(leader_candidacy.go 常量注释里的两句话):单次探测不超过一个探测间隔;从最后一次读到到让位的
// 最坏时长(上限 + 一个间隔 + 一次超时)小于再入屏障的下限,视图对的副本才赶得上在屏障到期之前接任。
func TestLeaderCandidacy_LimitsFitInsideTheReentryBarrier(t *testing.T) {
	assert.LessOrEqual(t, leaderRegistryProbeTimeout.Milliseconds(), leaderRegistryProbeInterval.Milliseconds())
	worstCaseWithdrawal := leaderRegistryUnreachableLimit + leaderRegistryProbeInterval + leaderRegistryProbeTimeout
	assert.Less(t, worstCaseWithdrawal.Milliseconds(), constants.SceneReentryBarrier.Milliseconds())
}
