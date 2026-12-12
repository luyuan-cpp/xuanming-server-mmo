package logic

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"

	"proto/scene_manager"
	"scene_manager/internal/constants"
	"scene_manager/internal/svc"
	"shared/handofffence"
)

// GO-3(cross-zone-scene-travel.md §13.10):scene 进程崩溃后,重启的新进程拿回原来的 node_id。location 指向的
// (zone,node) 仍在册,但持有这名玩家的是旧进程实例 —— 它在交接资格里盖过自己的实例号。新进程按原 epoch 登记
// 必被拒(同 E 不同实例),落点又是同物理节点、不铸新 epoch,玩家被永久挡在门外。

const (
	replacedOldInstance = "11111111-1111-4111-8111-111111111111"
	replacedNewInstance = "22222222-2222-4222-8222-222222222222"
	replacedNodeKey     = "SceneNodeService.rpc/replaced-10"
)

// registerKnownInstanceForTest 往注册镜像里放一条带实例号的注册。
func registerKnownInstanceForTest(t *testing.T, key string, zoneID uint32, nodeID, instance string) {
	t.Helper()
	entry := nodeEntry{nodeID: nodeID}
	entry.reg.ZoneId = zoneID
	entry.reg.NodeUuid = instance
	knownNodesMu.Lock()
	knownNodes[key] = entry
	knownNodesMu.Unlock()
}

// holderFenceForTest 构造一份 C++ 会写出的交接资格原文 "E|S|N|A|K|T"。
func holderFenceForTest(epoch uint64, instance string, state handofffence.HandoffFenceState) string {
	return fmt.Sprintf("%d|%s|3|%s|%c|%s", epoch, instance, strings.Repeat("a", 32), state, strings.Repeat("b", 32))
}

func seedHandoffFenceForTest(t *testing.T, mr *miniredis.Miniredis, playerID uint64, raw string) {
	t.Helper()
	mr.HSet(handofffence.Key(playerID), handofffence.HandoffFenceField, raw)
}

// forgetInstanceGoneObservationForTest 开始与结束各删一次本副本对该实例的消失记录。
func forgetInstanceGoneObservationForTest(t *testing.T, instance string) {
	t.Helper()
	forgetInstanceGoneObservation(instance)
	t.Cleanup(func() { forgetInstanceGoneObservation(instance) })
}

// observeInstanceGoneAtForTest 把本副本对该实例的消失记录摆到 ago 之前。
func observeInstanceGoneAtForTest(instance string, ago time.Duration) {
	instanceGoneObservedMu.Lock()
	instanceGoneObservedAt[instance] = time.Now().Add(-ago)
	instanceGoneObservedMu.Unlock()
}

// setKnownRegistrationSinceForTest 把镜像里一条注册的在册起点(证据 b)摆到 since。键必须已在镜像里。
func setKnownRegistrationSinceForTest(t *testing.T, key string, since time.Time) {
	t.Helper()
	knownNodesMu.Lock()
	defer knownNodesMu.Unlock()
	entry, ok := knownNodes[key]
	require.True(t, ok, "镜像里没有 %s", key)
	entry.registeredSince = since
	knownNodes[key] = entry
}

// setKnownCreateRevisionForTest 给镜像里一条注册补上 etcd 修订号(夹具登记的条目没有)。凭证据 b 放行之前要拿它向 etcd 核对
// 这条注册没换过;单测里 etcd 的本 zone 注册表默认就是镜像本身(installTestZoneFakes),补上修订号就等于「etcd 证实」。
func setKnownCreateRevisionForTest(t *testing.T, key string, createRevision int64) {
	t.Helper()
	knownNodesMu.Lock()
	defer knownNodesMu.Unlock()
	entry, ok := knownNodes[key]
	require.True(t, ok, "镜像里没有 %s", key)
	entry.createRevision = createRevision
	knownNodes[key] = entry
}

// resetReplacedLogLimiterForTest 清空 [OwnerReplaced] 日志的限频表(包级全局,30 秒一条):重同步请求跟着日志一起限频,
// 要断言它发没发,得先让这一条日志放得出去。
func resetReplacedLogLimiterForTest() {
	replacedLogLimiter.mu.Lock()
	defer replacedLogLimiter.mu.Unlock()
	replacedLogLimiter.last = make(map[string]time.Time)
	replacedLogLimiter.held = make(map[string]int)
}

// stubFreshRegistryForTest 替换 etcd 复核:holderPresent 为真时在册集合里有旧实例,否则只有新实例。返回调用计数。
func stubFreshRegistryForTest(t *testing.T, holderPresent bool, err error) *atomic.Int32 {
	t.Helper()
	calls := &atomic.Int32{}
	prev := freshRegistryInstancesOverride
	freshRegistryInstancesOverride = func(context.Context) (map[string]string, error) {
		calls.Add(1)
		if err != nil {
			return nil, err
		}
		// GO-3 只看在不在册、不看节点号,两个实例都记在夹具的 node 10 上。
		instances := map[string]string{replacedNewInstance: "10"}
		if holderPresent {
			instances[replacedOldInstance] = "10"
		}
		return instances, nil
	}
	t.Cleanup(func() { freshRegistryInstancesOverride = prev })
	return calls
}

// seedReplacedHolder 摆出:玩家在 zone 1 的 node 10 / oldScene、owner_epoch = 1,交接资格由旧实例盖章;
// node 10 现在由新实例注册,旧实例不在册。目标场景 targetID 也在 node 10 上(同物理节点:原来卡死的形态)。
func seedReplacedHolder(t *testing.T, sc *svc.ServiceContext, mr *miniredis.Miniredis, playerID, oldScene, targetID uint64) string {
	t.Helper()
	clearKnownNodesForTest()
	t.Cleanup(clearKnownNodesForTest)
	markKnownNodesSyncedForTest(t)
	forgetInstanceGoneObservationForTest(t, replacedOldInstance)
	registerKnownInstanceForTest(t, replacedNodeKey, testZoneId, "10", replacedNewInstance)
	seedSceneOnNode(mr, testZoneId, oldScene, "10", "3")
	seedSceneOnNode(mr, testZoneId, targetID, "10", "4")
	withReachableSceneNode(t, sc, "10")
	raw := identSeedLocation(t, sc, playerID, &scene_manager.PlayerLocation{
		SceneId: oldScene, NodeId: "10", ZoneId: testZoneId, OwnerEpoch: 1, UpdateTime: 100,
	})
	adoptSceneMember(mr, oldScene, playerID)
	seedHandoffFenceForTest(t, mr, playerID, holderFenceForTest(1, replacedOldInstance, handofffence.HandoffFenceHeld))
	return raw
}

func enterReplacedForTest(t *testing.T, sc *svc.ServiceContext, playerID, sceneID uint64) *scene_manager.EnterSceneResponse {
	t.Helper()
	resp, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, SceneId: sceneID, ZoneId: testZoneId,
		GateZoneId: testZoneId, GateId: "1", GateInstanceId: "gate-uuid-test",
	})
	require.NoError(t, err)
	return resp
}

// 屏障已过、etcd 复核确认旧实例不在册:按无持有者落点,一定铸新 epoch。新进程拿 2 登记资格,
// 旧实例手里的 1 之后每一次存盘都被 owner CAS 拒绝。
func TestEnterScene_ReplacedOwnerAfterBarrierIsTakenOver(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	captured := capturingKafkaWriter(sc)
	const (
		playerID = uint64(6301)
		oldScene = uint64(7301)
		targetID = uint64(7302)
	)
	seedReplacedHolder(t, sc, mr, playerID, oldScene, targetID)
	observeInstanceGoneAtForTest(replacedOldInstance, 2*sceneReentryBarrier(sc))
	calls := stubFreshRegistryForTest(t, false, nil)

	resp := enterReplacedForTest(t, sc, playerID, targetID)
	require.Equal(t, uint32(0), resp.ErrorCode, "持有进程已被顶替且屏障已过,应按无持有者落点")
	assert.Equal(t, int32(1), calls.Load(), "放行前必须向 etcd 复核一次")
	assert.Equal(t, "2", ownerEpochRaw(t, sc, playerID), "接管必须铸新 epoch")
	loc := identLocation(t, sc, playerID)
	require.NotNil(t, loc)
	assert.Equal(t, targetID, loc.SceneId)
	assert.Equal(t, "10", loc.NodeId)
	assert.Equal(t, uint64(2), loc.OwnerEpoch)
	require.Len(t, *captured, 1)
	assert.Equal(t, uint64(2), decodeRoutePlayerEvent(t, (*captured)[0]).OwnerEpoch)
	assert.Equal(t, "2", sceneCountText(sc, oldScene), "旧场景占的人数要还回去")
}

// 本副本第一次确认旧实例不在册(没有它的消失记录,镜像里也没有现任实例的在册起点):屏障从此刻起算,
// 一个字节都不改地回 17;屏障内重试不再打 etcd。
func TestEnterScene_ReplacedOwnerFirstObservationStartsBarrier(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	captured := capturingKafkaWriter(sc)
	const (
		playerID = uint64(6311)
		oldScene = uint64(7311)
		targetID = uint64(7312)
	)
	locRaw := seedReplacedHolder(t, sc, mr, playerID, oldScene, targetID)
	calls := stubFreshRegistryForTest(t, false, nil)

	for attempt := 1; attempt <= 2; attempt++ {
		resp := enterReplacedForTest(t, sc, playerID, targetID)
		assert.Equal(t, constants.ErrSceneReentryBarrier, resp.ErrorCode, "第 %d 次:屏障未过只能可重试地拒绝", attempt)
		assert.Equal(t, locRaw, identLocationRaw(t, sc, playerID), "location 一个字节都不改")
		assert.Equal(t, "1", ownerEpochRaw(t, sc, playerID), "不得铸造")
		assert.Empty(t, *captured, "不得发路由:同号新进程按原 epoch 登记必被拒")
		assert.Equal(t, "4", sceneCountText(sc, targetID), "不得预占目标场景人数")
	}
	_, observed := instanceGoneObservedSince(replacedOldInstance)
	assert.True(t, observed, "首次复核要登记观察时刻")
	assert.Equal(t, int32(1), calls.Load(), "屏障内的重试不再复核 etcd")
}

// etcd 复核没做成:镜像已表明持有实例不是现任,照旧路由注定被拒,所以同样一个字节不改地回 17。
func TestEnterScene_ReplacedOwnerUnverifiedRejectsRetryably(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	captured := capturingKafkaWriter(sc)
	const (
		playerID = uint64(6316)
		oldScene = uint64(7316)
		targetID = uint64(7317)
	)
	locRaw := seedReplacedHolder(t, sc, mr, playerID, oldScene, targetID)
	observeInstanceGoneAtForTest(replacedOldInstance, 2*sceneReentryBarrier(sc))
	stubFreshRegistryForTest(t, false, errors.New("etcd unavailable"))

	resp := enterReplacedForTest(t, sc, playerID, targetID)
	assert.Equal(t, constants.ErrSceneReentryBarrier, resp.ErrorCode)
	assert.Equal(t, locRaw, identLocationRaw(t, sc, playerID))
	assert.Equal(t, "1", ownerEpochRaw(t, sc, playerID))
	assert.Empty(t, *captured)
}

// 2026-12-09 本地日志的形态(§13.11):scene_manager 与 scene 一起重启,本副本从没见过旧实例在册,没有它的消失记录;
// 但 node 10 的现任实例在本副本镜像里已连续在册满一个屏障 —— 旧实例的占位键在那之前就没了。etcd 证实镜像里这条注册
// 没换过,第一次进场景就接管。
func TestEnterScene_ReplacedOwnerBarrierCountsFromSuccessorRegistration(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	captured := capturingKafkaWriter(sc)
	const (
		playerID = uint64(6341)
		oldScene = uint64(7341)
		targetID = uint64(7342)
	)
	seedReplacedHolder(t, sc, mr, playerID, oldScene, targetID)
	setKnownRegistrationSinceForTest(t, replacedNodeKey, time.Now().Add(-2*sceneReentryBarrier(sc)))
	setKnownCreateRevisionForTest(t, replacedNodeKey, 7)
	calls := stubFreshRegistryForTest(t, false, nil)

	resp := enterReplacedForTest(t, sc, playerID, targetID)
	require.Equal(t, uint32(0), resp.ErrorCode, "现任实例在册已满一个屏障,旧实例只会更早消失")
	assert.Equal(t, int32(1), calls.Load(), "放行前照样向 etcd 复核一次")
	assert.Equal(t, "2", ownerEpochRaw(t, sc, playerID), "接管必须铸新 epoch")
	require.Len(t, *captured, 1)
	assert.Equal(t, uint64(2), decodeRoutePlayerEvent(t, (*captured)[0]).OwnerEpoch)
}

// 现任实例在册还不满一个屏障、也没有消失记录:屏障从它的在册起点算,一个字节不改地回 17,屏障内不打 etcd。
func TestEnterScene_ReplacedOwnerRecentSuccessorRegistrationHoldsBarrier(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	captured := capturingKafkaWriter(sc)
	const (
		playerID = uint64(6346)
		oldScene = uint64(7346)
		targetID = uint64(7347)
	)
	locRaw := seedReplacedHolder(t, sc, mr, playerID, oldScene, targetID)
	setKnownRegistrationSinceForTest(t, replacedNodeKey, time.Now().Add(-time.Second))
	calls := stubFreshRegistryForTest(t, false, nil)

	resp := enterReplacedForTest(t, sc, playerID, targetID)
	assert.Equal(t, constants.ErrSceneReentryBarrier, resp.ErrorCode)
	assert.Equal(t, locRaw, identLocationRaw(t, sc, playerID), "location 一个字节都不改")
	assert.Equal(t, "1", ownerEpochRaw(t, sc, playerID), "不得铸造")
	assert.Empty(t, *captured, "不得发路由")
	assert.Zero(t, calls.Load(), "已有起点、屏障未过:不打 etcd")
}

// 缺任何一条证据都沿用原判定(fail-closed)。每个子用例都把消失观察摆到屏障之前,只变一条前提。
func TestPlayerLocationOwnerReplacedRequiresEveryPieceOfEvidence(t *testing.T) {
	const playerID = uint64(6321)
	loc := &scene_manager.PlayerLocation{SceneId: 7321, NodeId: "10", ZoneId: testZoneId, OwnerEpoch: 1}
	held := func(t *testing.T, mr *miniredis.Miniredis) {
		seedHandoffFenceForTest(t, mr, playerID, holderFenceForTest(1, replacedOldInstance, handofffence.HandoffFenceHeld))
	}
	cases := []struct {
		name    string
		arrange func(t *testing.T, mr *miniredis.Miniredis)
		fresh   func(t *testing.T)
		epoch   uint64
		want    ownerReplacedVerdict
	}{
		{name: "资格章就是在册实例(新进程已真的持有)", arrange: func(t *testing.T, mr *miniredis.Miniredis) {
			seedHandoffFenceForTest(t, mr, playerID, holderFenceForTest(1, replacedNewInstance, handofffence.HandoffFenceHeld))
		}},
		{name: "资格 epoch 不是当前代(铸造后新持有者还没登记)", arrange: held, epoch: 2},
		{name: "恢复墓碑不点名任何实例", arrange: func(t *testing.T, mr *miniredis.Miniredis) {
			seedHandoffFenceForTest(t, mr, playerID, "1||0|"+strings.Repeat("0", 32)+"|R|"+strings.Repeat("b", 32))
		}},
		{name: "没有资格字段", arrange: func(t *testing.T, mr *miniredis.Miniredis) {}},
		{name: "资格原文不规范", arrange: func(t *testing.T, mr *miniredis.Miniredis) {
			seedHandoffFenceForTest(t, mr, playerID, "1|"+replacedOldInstance+"|3|bad|H|bad")
		}},
		{name: "旧实例仍挂在别的键下(镜像里任何键登记着它都算在册)", arrange: func(t *testing.T, mr *miniredis.Miniredis) {
			held(t, mr)
			registerKnownInstanceForTest(t, "SceneNodeService.rpc/replaced-11", testZoneId, "11", replacedOldInstance)
		}},
		{name: "在册注册不带实例号(旧版本)", arrange: func(t *testing.T, mr *miniredis.Miniredis) {
			held(t, mr)
			registerKnownInstanceForTest(t, replacedNodeKey, testZoneId, "10", "")
		}},
		{name: "节点号身份歧义", arrange: func(t *testing.T, mr *miniredis.Miniredis) {
			held(t, mr)
			registerKnownInstanceForTest(t, "SceneNodeService.rpc/replaced-10-dup", testZoneId, "10", "33333333-3333-4333-8333-333333333333")
		}},
		{name: "etcd 复核发现旧实例其实在册(镜像滞后)", arrange: held, fresh: func(t *testing.T) { stubFreshRegistryForTest(t, true, nil) }},
		{name: "etcd 复核失败", arrange: held, want: ownerReplacedUnverified, fresh: func(t *testing.T) {
			stubFreshRegistryForTest(t, false, errors.New("etcd unavailable"))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sc, mr := newTestSvcCtxWithWorldScenes(t)
			clearKnownNodesForTest()
			t.Cleanup(clearKnownNodesForTest)
			markKnownNodesSyncedForTest(t)
			forgetInstanceGoneObservationForTest(t, replacedOldInstance)
			registerKnownInstanceForTest(t, replacedNodeKey, testZoneId, "10", replacedNewInstance)
			observeInstanceGoneAtForTest(replacedOldInstance, 2*sceneReentryBarrier(sc))
			if tc.fresh != nil {
				tc.fresh(t)
			} else {
				stubFreshRegistryForTest(t, false, nil)
			}
			tc.arrange(t, mr)
			epoch := tc.epoch
			if epoch == 0 {
				epoch = 1
			}
			verdict, left := NewEnterSceneLogic(context.Background(), sc).playerLocationOwnerReplaced(playerID, loc, testZoneId, epoch,
				barrierSiteReplacedOwnerTakeover)
			assert.Equal(t, tc.want, verdict)
			assert.Zero(t, left, "不是在等屏障")
		})
	}

	// 冻结(F)与撤销(R)同样点名了旧实例:kRegisterFenceLua 对同 E 不同实例一律拒,屏障过后同样接管。
	for _, state := range []handofffence.HandoffFenceState{handofffence.HandoffFenceFrozen, handofffence.HandoffFenceRevoked} {
		t.Run("资格状态 "+string(rune(state))+" 屏障过后同样接管", func(t *testing.T) {
			sc, mr := newTestSvcCtxWithWorldScenes(t)
			clearKnownNodesForTest()
			t.Cleanup(clearKnownNodesForTest)
			markKnownNodesSyncedForTest(t)
			forgetInstanceGoneObservationForTest(t, replacedOldInstance)
			registerKnownInstanceForTest(t, replacedNodeKey, testZoneId, "10", replacedNewInstance)
			observeInstanceGoneAtForTest(replacedOldInstance, 2*sceneReentryBarrier(sc))
			stubFreshRegistryForTest(t, false, nil)
			seedHandoffFenceForTest(t, mr, playerID, holderFenceForTest(1, replacedOldInstance, state))
			verdict, _ := NewEnterSceneLogic(context.Background(), sc).playerLocationOwnerReplaced(playerID, loc, testZoneId, 1,
				barrierSiteReplacedOwnerTakeover)
			assert.Equal(t, ownerReplacedTakeover, verdict)
		})
	}

	// 屏障内资格已是 F:持有者已在同一段 Lua 里原子写出标记,不再写这一代 —— 不拦,交给换手门凭标记判断,
	// 否则失租进程的疏散改派会在屏障内全部被 17 挡住。H 照样拦。
	t.Run("屏障内资格是 F 时交给换手门", func(t *testing.T) {
		sc, mr := newTestSvcCtxWithWorldScenes(t)
		clearKnownNodesForTest()
		t.Cleanup(clearKnownNodesForTest)
		markKnownNodesSyncedForTest(t)
		forgetInstanceGoneObservationForTest(t, replacedOldInstance)
		registerKnownInstanceForTest(t, replacedNodeKey, testZoneId, "10", replacedNewInstance)
		observeInstanceGoneAtForTest(replacedOldInstance, 0)
		stubFreshRegistryForTest(t, false, nil)
		logic := NewEnterSceneLogic(context.Background(), sc)

		seedHandoffFenceForTest(t, mr, playerID, holderFenceForTest(1, replacedOldInstance, handofffence.HandoffFenceFrozen))
		verdict, left := logic.playerLocationOwnerReplaced(playerID, loc, testZoneId, 1, barrierSiteReplacedOwnerTakeover)
		assert.Equal(t, ownerNotReplaced, verdict)
		assert.Zero(t, left, "不拦就不是在等屏障")
		seedHandoffFenceForTest(t, mr, playerID, holderFenceForTest(1, replacedOldInstance, handofffence.HandoffFenceHeld))
		verdict, left = logic.playerLocationOwnerReplaced(playerID, loc, testZoneId, 1, barrierSiteReplacedOwnerTakeover)
		assert.Equal(t, ownerReplacedBarrierPending, verdict)
		assert.Positive(t, left)
	})

	t.Run("注册表尚未完成首次同步", func(t *testing.T) {
		sc, mr := newTestSvcCtxWithWorldScenes(t)
		clearKnownNodesForTest()
		t.Cleanup(clearKnownNodesForTest)
		prev := knownNodesSynced.Load()
		knownNodesSynced.Store(false)
		t.Cleanup(func() { knownNodesSynced.Store(prev) })
		forgetInstanceGoneObservationForTest(t, replacedOldInstance)
		registerKnownInstanceForTest(t, replacedNodeKey, testZoneId, "10", replacedNewInstance)
		observeInstanceGoneAtForTest(replacedOldInstance, 2*sceneReentryBarrier(sc))
		stubFreshRegistryForTest(t, false, nil)
		held(t, mr)
		verdict, _ := NewEnterSceneLogic(context.Background(), sc).playerLocationOwnerReplaced(playerID, loc, testZoneId, 1,
			barrierSiteReplacedOwnerTakeover)
		assert.Equal(t, ownerNotReplaced, verdict)
	})
}

// 屏障起点取两种证据里早的:重同步把消失记录保守地后推到此刻(reconcileInstanceGoneObservationsAfterResync)时,
// 已连续在册多时的现任实例不该再压一个屏障;消失记录更早时照它放行。两种都在屏障内才 pending,且不打 etcd。
func TestPlayerLocationOwnerReplacedBarrierStartsAtTheEarlierEvidence(t *testing.T) {
	const playerID = uint64(6351)
	loc := &scene_manager.PlayerLocation{SceneId: 7351, NodeId: "10", ZoneId: testZoneId, OwnerEpoch: 1}
	cases := []struct {
		name                              string
		goneBarriersAgo, sinceBarriersAgo time.Duration // 以屏障时长为单位
		want                              ownerReplacedVerdict
		wantRechecks                      int32
	}{
		{name: "消失记录被重同步后推到此刻、在册起点早于一个屏障", goneBarriersAgo: 0, sinceBarriersAgo: 2, want: ownerReplacedTakeover, wantRechecks: 1},
		{name: "消失记录早于一个屏障、在册起点刚开始", goneBarriersAgo: 2, sinceBarriersAgo: 0, want: ownerReplacedTakeover, wantRechecks: 1},
		{name: "两种证据都在屏障内", goneBarriersAgo: 0, sinceBarriersAgo: 0, want: ownerReplacedBarrierPending},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sc, mr := newTestSvcCtxWithWorldScenes(t)
			clearKnownNodesForTest()
			t.Cleanup(clearKnownNodesForTest)
			markKnownNodesSyncedForTest(t)
			forgetInstanceGoneObservationForTest(t, replacedOldInstance)
			registerKnownInstanceForTest(t, replacedNodeKey, testZoneId, "10", replacedNewInstance)
			barrier := sceneReentryBarrier(sc)
			observeInstanceGoneAtForTest(replacedOldInstance, tc.goneBarriersAgo*barrier)
			setKnownRegistrationSinceForTest(t, replacedNodeKey, time.Now().Add(-tc.sinceBarriersAgo*barrier))
			setKnownCreateRevisionForTest(t, replacedNodeKey, 7)
			calls := stubFreshRegistryForTest(t, false, nil)
			seedHandoffFenceForTest(t, mr, playerID, holderFenceForTest(1, replacedOldInstance, handofffence.HandoffFenceHeld))

			verdict, left := NewEnterSceneLogic(context.Background(), sc).playerLocationOwnerReplaced(playerID, loc, testZoneId, 1,
				barrierSiteReplacedOwnerTakeover)
			assert.Equal(t, tc.want, verdict)
			assert.Equal(t, tc.want == ownerReplacedBarrierPending, left > 0, "只在等屏障时给剩余时长")
			assert.Equal(t, tc.wantRechecks, calls.Load())
		})
	}
}

// 证据 b 出自镜像,而镜像会停住:停住期间这个号可以已经换过一轮,镜像里的「现任」其实是持有实例的前任。凭 b 放行之前
// 必须由 etcd 证实镜像里那一条注册仍在册、还是同一次存在;证实不了(对不上、读不到)就当没有 b,只按证据 a 判。
// 每个子用例的镜像都说「node 10 的现任实例已连续在册三个屏障」,只变 etcd 给出的注册表与证据 a。
func TestPlayerLocationOwnerReplacedRegistrationEvidenceNeedsEtcdConfirmation(t *testing.T) {
	const (
		playerID       = uint64(6361)
		createRevision = int64(7)
		thirdInstance  = "33333333-3333-4333-8333-333333333333"
	)
	loc := &scene_manager.PlayerLocation{SceneId: 7361, NodeId: "10", ZoneId: testZoneId, OwnerEpoch: 1}
	registration := func(nodeID, instance string, createRevision int64) nodeEntry {
		entry := nodeEntry{nodeID: nodeID, createRevision: createRevision}
		entry.reg.ZoneId = testZoneId
		entry.reg.NodeUuid = instance
		return entry
	}
	same := registration("10", replacedNewInstance, createRevision)
	cases := []struct {
		name            string
		etcd            []nodeEntry   // etcd 此刻给出的本 zone 注册表
		etcdErr         error         // 读不到
		goneBarriersAgo time.Duration // 证据 a 距今几个屏障;负数 = 没有消失记录
		want            ownerReplacedVerdict
		wantResync      bool // 读到了、对不上 = 镜像滞后,请 load reporter 重同步
	}{
		{name: "etcd 里还是同一条", etcd: []nodeEntry{same}, goneBarriersAgo: -1, want: ownerReplacedTakeover},
		{name: "键删了又建", etcd: []nodeEntry{registration("10", replacedNewInstance, createRevision+1)}, goneBarriersAgo: -1,
			want: ownerReplacedBarrierPending, wantResync: true},
		{name: "这个号换了实例", etcd: []nodeEntry{registration("10", thirdInstance, createRevision)}, goneBarriersAgo: -1,
			want: ownerReplacedBarrierPending, wantResync: true},
		{name: "这个号已不在册", etcd: []nodeEntry{registration("11", replacedNewInstance, createRevision)}, goneBarriersAgo: -1,
			want: ownerReplacedBarrierPending, wantResync: true},
		{name: "这个号有两条注册", etcd: []nodeEntry{same, same}, goneBarriersAgo: -1,
			want: ownerReplacedBarrierPending, wantResync: true},
		{name: "读不到 etcd", etcdErr: errors.New("etcd unavailable"), goneBarriersAgo: -1, want: ownerReplacedBarrierPending},
		{name: "对不上、消失记录还在屏障内", goneBarriersAgo: 0, want: ownerReplacedBarrierPending, wantResync: true},
		{name: "对不上、消失记录已满一个屏障", goneBarriersAgo: 2, want: ownerReplacedTakeover, wantResync: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sc, mr := newTestSvcCtxWithWorldScenes(t)
			clearKnownNodesForTest()
			t.Cleanup(clearKnownNodesForTest)
			markKnownNodesSyncedForTest(t)
			forgetInstanceGoneObservationForTest(t, replacedOldInstance)
			barrier := sceneReentryBarrier(sc)
			mirror := same
			mirror.registeredSince = time.Now().Add(-3 * barrier)
			knownNodesMu.Lock()
			knownNodes[replacedNodeKey] = mirror
			knownNodesMu.Unlock()
			if tc.goneBarriersAgo >= 0 {
				observeInstanceGoneAtForTest(replacedOldInstance, tc.goneBarriersAgo*barrier)
			}
			stubFreshRegistryForTest(t, false, nil)
			confirms := &atomic.Int32{}
			overrideZoneRegistryForTest(t, func(context.Context, uint32) ([]nodeEntry, error) {
				confirms.Add(1)
				return tc.etcd, tc.etcdErr
			})
			seedHandoffFenceForTest(t, mr, playerID, holderFenceForTest(1, replacedOldInstance, handofffence.HandoffFenceHeld))
			resetReplacedLogLimiterForTest()
			takeLoadReporterResyncForTest()
			t.Cleanup(func() { takeLoadReporterResyncForTest() })

			verdict, left := NewEnterSceneLogic(context.Background(), sc).playerLocationOwnerReplaced(playerID, loc, testZoneId, 1,
				barrierSiteReplacedOwnerTakeover)
			assert.Equal(t, tc.want, verdict)
			assert.Equal(t, tc.want == ownerReplacedBarrierPending, left > 0, "只在等屏障时给剩余时长")
			assert.Equal(t, int32(1), confirms.Load(), "凭证据 b 放行之前向 etcd 证实一次")
			assert.Equal(t, tc.wantResync, takeLoadReporterResyncForTest())
			if tc.goneBarriersAgo < 0 && tc.want == ownerReplacedBarrierPending {
				at, observed := instanceGoneObservedSince(replacedOldInstance)
				require.True(t, observed, "没有证据 a 又证实不了 b:以这次复核为首次观察")
				assert.Less(t, time.Since(at), time.Minute, "屏障从此刻起算,不从镜像里的在册起点算")
			}
		})
	}
}

// 复核只读占位键:值是 UUID 原文(不是 JSON),空值不算任何进程;节点号取键名最后一段。
func TestAllocationInstancesReadsRawUUIDs(t *testing.T) {
	prefix := sceneNodeAllocationPrefix + "node_type/1/node_id/"
	instances := allocationInstances([]*mvccpb.KeyValue{
		{Key: []byte(prefix + "10"), Value: []byte(replacedNewInstance)},
		{Key: []byte(prefix + "11"), Value: nil},
		{Key: []byte(prefix + "12"), Value: []byte("")},
		{Key: []byte(prefix + "13"), Value: []byte(replacedOldInstance)},
	})
	assert.Equal(t, map[string]string{replacedNewInstance: "10", replacedOldInstance: "13"}, instances)
	assert.Empty(t, allocationInstances(nil))
}

// 节点号认不出记成 "",判死释放按「可能就在判死节点上」不释放(dead_holder_release.go):键名不是 .../node_id/<十进制>,
// 或同一个实例占着两个不同的号(按协议不会出现)。同一个号重复出现不算歧义。
func TestAllocationInstancesUnknownNodeIsEmpty(t *testing.T) {
	prefix := sceneNodeAllocationPrefix + "node_type/1/node_id/"
	const (
		twoNodes   = "66666666-6666-4666-8666-666666666666"
		sameTwice  = "77777777-7777-4777-8777-777777777777"
		badSuffix  = "88888888-8888-4888-8888-888888888888"
		noNodePart = "99999999-9999-4999-8999-999999999999"
	)
	instances := allocationInstances([]*mvccpb.KeyValue{
		{Key: []byte(prefix + "20"), Value: []byte(twoNodes)},
		{Key: []byte(prefix + "21"), Value: []byte(twoNodes)},
		{Key: []byte(prefix + "20"), Value: []byte(twoNodes)},
		{Key: []byte(prefix + "22"), Value: []byte(sameTwice)},
		{Key: []byte(prefix + "22"), Value: []byte(sameTwice)},
		{Key: []byte(prefix + "23/extra"), Value: []byte(badSuffix)},
		{Key: []byte(sceneNodeAllocationPrefix + "node_type/1/23"), Value: []byte(noNodePart)},
	})
	assert.Equal(t, map[string]string{twoNodes: "", sameTwice: "22", badSuffix: "", noNodePart: ""}, instances)
	assert.Equal(t, "", allocationNodeID(prefix))
	assert.Equal(t, "", allocationNodeID(prefix+"-1"))
	assert.Equal(t, "7", allocationNodeID(prefix+"7"))
}

// 合并读只复用在调用者到达之后才发出的那一轮:读进行中到达的调用者必须等下一轮,不能拿走正在进行的结果。
func TestRegistryRecheckOnlyReusesRoundsIssuedAfterJoin(t *testing.T) {
	var recheck registryRecheck[map[string]struct{}]
	release := make(chan struct{})
	started := make(chan int, 4)
	var reads atomic.Int32
	read := func(context.Context) (map[string]struct{}, error) {
		n := int(reads.Add(1))
		started <- n
		if n == 1 {
			<-release
		}
		return map[string]struct{}{fmt.Sprintf("round-%d", n): {}}, nil
	}

	first := recheck.join(read)
	require.Equal(t, 1, <-started, "第一轮读应立即发出")
	// 第一轮正在读:之后到达的两个调用者加入第二轮,共享一次读。
	second := recheck.join(read)
	third := recheck.join(read)
	assert.Same(t, second, third, "第一轮进行中到达的调用者合并进同一个下一轮")
	assert.NotSame(t, first, second, "不能复用到达之前就已发出的那一轮")
	close(release)

	<-first.done
	<-second.done
	assert.Contains(t, first.value, "round-1")
	assert.Contains(t, second.value, "round-2", "第二轮的读在两个调用者到达之后才发出")
	assert.Equal(t, int32(2), reads.Load())
}

// watch 上同一个键换了实例(重启后的新进程覆盖旧注册)、DELETE 都要记下旧实例消失的时刻;实例还挂在别的键下时不记;
// 实例重新在册时作废旧记录;重同步后仍不在册的记录改记为此刻。
func TestRegistryMirrorTracksInstanceObservations(t *testing.T) {
	t.Cleanup(SetWorldConfIdsForTest([]uint64{}))
	putFor := func(sc *svc.ServiceContext, key, value string) {
		handleWatchEvent(context.Background(), sc, &clientv3.Event{Type: clientv3.EventTypePut,
			Kv: &mvccpb.KeyValue{Key: []byte(key), Value: []byte(value)}})
	}
	oldJSON := `{"nodeId":10,"zoneId":1,"sceneNodeType":1,"nodeUuid":"` + replacedOldInstance + `"}`
	newJSON := `{"nodeId":10,"zoneId":1,"sceneNodeType":1,"nodeUuid":"` + replacedNewInstance + `"}`
	setup := func(t *testing.T) *svc.ServiceContext {
		t.Helper()
		sc, _, _ := newNodeDetachTestCtx(t)
		markKnownNodesSyncedForTest(t)
		forgetLocalGoneObservationForTest(t, testZoneId, "10")
		forgetInstanceGoneObservationForTest(t, replacedOldInstance)
		forgetInstanceGoneObservationForTest(t, replacedNewInstance)
		return sc
	}

	t.Run("同键换实例", func(t *testing.T) {
		sc := setup(t)
		putFor(sc, replacedNodeKey, oldJSON)
		_, observed := instanceGoneObservedSince(replacedOldInstance)
		require.False(t, observed, "前提:旧实例在册时没有消失记录")
		putFor(sc, replacedNodeKey, newJSON)
		_, observed = instanceGoneObservedSince(replacedOldInstance)
		assert.True(t, observed)
		instance, _, ok := knownNodeRegisteredInstance(testZoneId, "10")
		assert.True(t, ok)
		assert.Equal(t, replacedNewInstance, instance)
	})

	t.Run("DELETE", func(t *testing.T) {
		sc := setup(t)
		putFor(sc, replacedNodeKey, oldJSON)
		handleWatchEvent(context.Background(), sc, &clientv3.Event{Type: clientv3.EventTypeDelete,
			Kv: &mvccpb.KeyValue{Key: []byte(replacedNodeKey)}})
		_, observed := instanceGoneObservedSince(replacedOldInstance)
		assert.True(t, observed)
	})

	t.Run("实例还挂在别的键下", func(t *testing.T) {
		sc := setup(t)
		putFor(sc, replacedNodeKey, oldJSON)
		registerKnownInstanceForTest(t, "SceneNodeService.rpc/replaced-11", testZoneId, "11", replacedOldInstance)
		putFor(sc, replacedNodeKey, newJSON)
		_, observed := instanceGoneObservedSince(replacedOldInstance)
		assert.False(t, observed, "实例仍在册,不是消失")
	})

	t.Run("重新在册作废旧记录", func(t *testing.T) {
		sc := setup(t)
		observeInstanceGoneAtForTest(replacedOldInstance, time.Hour/2)
		putFor(sc, replacedNodeKey, oldJSON) // 失租后以同一 UUID 重注册
		_, observed := instanceGoneObservedSince(replacedOldInstance)
		assert.False(t, observed, "陈旧的消失时刻不能留到下一次消失,否则屏障会被提前击穿")
	})

	t.Run("重同步后仍不在册的记录改记为此刻", func(t *testing.T) {
		setup(t)
		observeInstanceGoneAtForTest(replacedOldInstance, time.Hour/2)
		observeInstanceGoneAtForTest(replacedNewInstance, time.Hour/2)
		reconcileInstanceGoneObservationsAfterResync(map[string]struct{}{replacedNewInstance: {}})
		at, observed := instanceGoneObservedSince(replacedOldInstance)
		require.True(t, observed)
		assert.Less(t, time.Since(at), time.Minute, "断档期间可能回来又消失:保守地从此刻重新起算")
		_, observed = instanceGoneObservedSince(replacedNewInstance)
		assert.False(t, observed, "在册的实例作废记录")
	})
}

// 证据 b 的在册起点只认同一段连续在册:同一个键、同一个 createRevision、同一个实例才沿用旧起点(值更新、watch 断档后的重同步);
// 键删了再建(换修订号)、换了实例、认不出修订号,一律从此刻重新起算。watch PUT 与 fullSync 两条写镜像的路径同一口径。
func TestRegistryMirrorRegisteredSinceOnlySurvivesTheSameKeyIncarnation(t *testing.T) {
	t.Cleanup(SetWorldConfIdsForTest([]uint64{}))
	oldJSON := `{"nodeId":10,"zoneId":1,"sceneNodeType":1,"nodeUuid":"` + replacedOldInstance + `"}`
	newJSON := `{"nodeId":10,"zoneId":1,"sceneNodeType":1,"nodeUuid":"` + replacedNewInstance + `"}`
	kv := func(value string, createRevision int64) *mvccpb.KeyValue {
		return &mvccpb.KeyValue{Key: []byte(replacedNodeKey), Value: []byte(value), CreateRevision: createRevision}
	}
	earlier := time.Now().Add(-time.Hour)
	since := func(t *testing.T) time.Time {
		t.Helper()
		_, at, ok := knownNodeRegisteredInstance(testZoneId, "10")
		require.True(t, ok)
		return at
	}

	t.Run("watch PUT", func(t *testing.T) {
		sc, _, _ := newNodeDetachTestCtx(t)
		markKnownNodesSyncedForTest(t)
		forgetInstanceGoneObservationForTest(t, replacedOldInstance)
		forgetInstanceGoneObservationForTest(t, replacedNewInstance)
		put := func(value string, createRevision int64) {
			handleWatchEvent(context.Background(), sc, &clientv3.Event{Type: clientv3.EventTypePut, Kv: kv(value, createRevision)})
		}

		put(oldJSON, 5)
		require.False(t, since(t).IsZero(), "第一次看到就记起点")
		setKnownRegistrationSinceForTest(t, replacedNodeKey, earlier)
		put(oldJSON, 5) // 同一段在册里的值更新
		assert.True(t, since(t).Equal(earlier), "同键同修订号同实例:沿用旧起点")
		put(oldJSON, 9) // 漏掉了 DELETE:键删了再建
		assert.True(t, since(t).After(earlier), "换修订号:从此刻重新起算")
		setKnownRegistrationSinceForTest(t, replacedNodeKey, earlier)
		put(newJSON, 9)
		assert.True(t, since(t).After(earlier), "换实例:从此刻重新起算")
		put(newJSON, 0)
		setKnownRegistrationSinceForTest(t, replacedNodeKey, earlier)
		put(newJSON, 0)
		assert.True(t, since(t).After(earlier), "认不出修订号:从此刻重新起算")
	})

	t.Run("fullSync", func(t *testing.T) {
		sc, _ := newLoadRefreshScopeCtx(t)
		t.Cleanup(SetLeaderCheckForTest(func() bool { return false })) // 跟随者:只换镜像,不做领导者动作
		useNodeViewGateForTest(t)
		forgetInstanceGoneObservationForTest(t, replacedOldInstance)
		forgetInstanceGoneObservationForTest(t, replacedNewInstance)
		resync := func(value string, createRevision int64) {
			t.Helper()
			_, err := applyNodeSnapshot(context.Background(), sc, []*mvccpb.KeyValue{kv(value, createRevision)}, 100)
			require.NoError(t, err)
		}

		resync(oldJSON, 5)
		require.False(t, since(t).IsZero(), "第一次看到就记起点")
		setKnownRegistrationSinceForTest(t, replacedNodeKey, earlier)
		resync(oldJSON, 5) // watch 断档后的重同步:这个键没断过
		assert.True(t, since(t).Equal(earlier), "同键同修订号同实例:沿用旧起点")
		resync(newJSON, 9) // 断档期间旧进程没了、新进程拿到同号
		assert.True(t, since(t).After(earlier), "换修订号、换实例:从此刻重新起算")
	})
}
