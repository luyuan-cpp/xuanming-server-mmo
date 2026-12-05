package logic

// 回归(第二轮审计第 5 轮 partition-core#1,2026-12-04):本 zone 判死接管 / 判整区下线放行前向 etcd 复核。
//
// 场景:节点 10 失租,本副本的 watch 把它摘出镜像;它几秒内按原 node_id 重新注册,但本副本的镜像停住了
// (够不着 etcd,或 fullSync 被存活集闸门压住),那次 PUT 没看到。屏障一过,修复前的判定只看镜像,把这个在册、
// 正在服务玩家的节点判死:铸新代次、把玩家派到别的节点,节点 10 上次提交之后的进度被写权行拒掉。
// 修复后放行前按 etcd 现读再判一次(own_zone_gone_recheck.go),在册或读不到都不接管。
//
// 公共替身(installTestZoneFakes)给出的 etcd 注册表就是本进程镜像,两者一致时本文件之外的用例行为不变;
// 这里用 overrideZoneRegistryForTest 摆出「镜像里没有、etcd 里有」。
//
// 修复前红的取法用变异,不回退文件,每次只做一处:
//   - 变异 P:playerLocationOwnerDead 末尾改回 `return true`。RechecksEtcdBeforeTakeover、
//     DeadOwnerNotTakenOverWhileEtcdShowsItRegistered、OwnerRegisteredInEtcdIsNotOwnerDead 红;
//   - 变异 Q:ownZoneNodeGoneConfirmedByEtcd 读注册表出错时改成返回 true。RechecksEtcdBeforeTakeover 红在
//     「读不到 etcd」那一步;
//   - 变异 R:playerLocationOwnerGone 末尾改回 `return true`。RechecksEtcdBeforeTreatingZoneAsGone 红。
//
// 本文件未运行(AGENTS §10.1),待 Gemini 执行。

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"proto/scene_manager"
	"scene_manager/internal/constants"
	"scene_manager/internal/metrics"
)

// resetOwnZoneRecheckNoticesForTest 清空复核日志 / 重同步请求的限频表(包级全局),用例前后各清一次。
func resetOwnZoneRecheckNoticesForTest(t *testing.T) {
	t.Helper()
	reset := func() {
		ownZoneRecheckNotices.mu.Lock()
		ownZoneRecheckNotices.last = make(map[string]time.Time)
		ownZoneRecheckNotices.mu.Unlock()
	}
	reset()
	t.Cleanup(reset)
}

// drainLoadReporterResyncForTest 取走挂着的重同步信号(包级全局、容量 1),用例前后各取一次,免得互相污染。
func drainLoadReporterResyncForTest(t *testing.T) {
	t.Helper()
	takeLoadReporterResyncForTest()
	t.Cleanup(func() { takeLoadReporterResyncForTest() })
}

// ownZoneGoneRecheckCountForTest 读 scene_manager_own_zone_gone_recheck_total 在 testZoneId 下的一个取值。
func ownZoneGoneRecheckCountForTest(t *testing.T, scope, result string) float64 {
	t.Helper()
	return counterValueForTest(t, "scene_manager_own_zone_gone_recheck_total", map[string]string{
		"zone_id": strconv.FormatUint(uint64(testZoneId), 10), "scope": scope, "result": result,
	})
}

// etcdRegistryForTest 是用例里「etcd 此刻的注册表」,可以中途改;install 之后 fetchZoneRegistry 按它回答。
type etcdRegistryForTest struct {
	entries []nodeEntry
	err     error
}

func (r *etcdRegistryForTest) install(t *testing.T) {
	t.Helper()
	overrideZoneRegistryForTest(t, func(_ context.Context, zoneID uint32) ([]nodeEntry, error) {
		assert.Equal(t, testZoneId, zoneID, "复核只读本 zone 的注册表")
		return r.entries, r.err
	})
}

// registeredNodeForTest 是 etcd 里 testZoneId 下一条在册的场景节点注册。
func registeredNodeForTest(nodeID, instance string) nodeEntry {
	entry := nodeEntry{nodeID: nodeID}
	entry.reg.ZoneId = testZoneId
	entry.reg.NodeUuid = instance
	return entry
}

// 逐个结果钉住单节点判死的复核:在册不接管并请重同步(限频)、读不到不接管、确实不在册才放行。
func TestPlayerLocationOwnerDead_RechecksEtcdBeforeTakeover(t *testing.T) {
	clearKnownNodesForTest()
	t.Cleanup(clearKnownNodesForTest)
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	markKnownNodesSyncedForTest(t)
	forgetNodeGoneObservationForTest(t, testZoneId, "10")
	resetOwnZoneRecheckNoticesForTest(t)
	drainLoadReporterResyncForTest(t)
	mr.ZAdd(nodeLoadKey(testZoneId), 0, "20")
	loc := &scene_manager.PlayerLocation{SceneId: 7940, NodeId: "10", ZoneId: testZoneId, OwnerEpoch: 1}
	logic := NewEnterSceneLogic(context.Background(), sc)
	require.True(t, logic.playerLocationOwnerDead(loc, testZoneId),
		"前提:镜像里没有节点 10、屏障已过、不在负载集,etcd(公共替身 = 镜像)里也没有它")

	registry := &etcdRegistryForTest{}
	registry.install(t)

	// etcd 里它在册(失租后按原号重新注册,本副本没看到那次 PUT):不接管,并请 load reporter 重同步。
	registry.entries = []nodeEntry{registeredNodeForTest("10", "inst-10"), registeredNodeForTest("20", "inst-20")}
	presentBefore := ownZoneGoneRecheckCountForTest(t, metrics.OwnZoneGoneRecheckScopeNode, metrics.OwnZoneGoneRecheckPresent)
	assert.False(t, logic.playerLocationOwnerDead(loc, testZoneId), "etcd 里它在册:镜像滞后,不是死亡证据")
	assert.Equal(t, presentBefore+1,
		ownZoneGoneRecheckCountForTest(t, metrics.OwnZoneGoneRecheckScopeNode, metrics.OwnZoneGoneRecheckPresent))
	assert.True(t, takeLoadReporterResyncForTest(), "镜像被证实滞后:必须请 load reporter 重跑 fullSync")
	// 同一个节点在限频间隔内再被复核:照样不接管,但不再重复请重同步。
	assert.False(t, logic.playerLocationOwnerDead(loc, testZoneId))
	assert.False(t, takeLoadReporterResyncForTest(), "同一个节点间隔内只请一次重同步")

	// 读不到 etcd:拿不到证据,不接管,也不请重同步(重同步同样读不到)。
	registry.entries, registry.err = nil, errors.New("etcd unreachable")
	errorBefore := ownZoneGoneRecheckCountForTest(t, metrics.OwnZoneGoneRecheckScopeNode, metrics.OwnZoneGoneRecheckError)
	assert.False(t, logic.playerLocationOwnerDead(loc, testZoneId), "读不到 etcd 时不得凭镜像接管")
	assert.Equal(t, errorBefore+1,
		ownZoneGoneRecheckCountForTest(t, metrics.OwnZoneGoneRecheckScopeNode, metrics.OwnZoneGoneRecheckError))
	assert.False(t, takeLoadReporterResyncForTest())

	// etcd 里只剩别的节点:它确实不在册,放行(真死的节点不能被永久挡住)。
	registry.entries, registry.err = []nodeEntry{registeredNodeForTest("20", "inst-20")}, nil
	absentBefore := ownZoneGoneRecheckCountForTest(t, metrics.OwnZoneGoneRecheckScopeNode, metrics.OwnZoneGoneRecheckAbsent)
	assert.True(t, logic.playerLocationOwnerDead(loc, testZoneId))
	assert.Equal(t, absentBefore+1,
		ownZoneGoneRecheckCountForTest(t, metrics.OwnZoneGoneRecheckScopeNode, metrics.OwnZoneGoneRecheckAbsent))
}

// 屏障内的请求不读 etcd:复核排在镜像、屏障、负载集之后,节点刚消失的那几十秒里不给 etcd 加读。
func TestPlayerLocationOwnerDead_DoesNotReadEtcdWhileBarrierHolds(t *testing.T) {
	clearKnownNodesForTest()
	t.Cleanup(clearKnownNodesForTest)
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	markKnownNodesSyncedForTest(t)
	forgetNodeGoneObservationForTest(t, testZoneId, "10")
	mr.ZAdd(nodeLoadKey(testZoneId), 0, "20")
	reads := 0
	overrideZoneRegistryForTest(t, func(context.Context, uint32) ([]nodeEntry, error) {
		reads++
		return nil, nil
	})
	loc := &scene_manager.PlayerLocation{SceneId: 7943, NodeId: "10", ZoneId: testZoneId, OwnerEpoch: 1}
	logic := NewEnterSceneLogic(context.Background(), sc)

	noteNodeGoneFromRegistry(testZoneId, "10")
	assert.False(t, logic.playerLocationOwnerDead(loc, testZoneId), "本副本刚看到它消失:屏障内")
	assert.Zero(t, reads, "屏障没过的判定不得读 etcd")
}

// 端到端:节点 10 被摘出镜像、屏障已过,但 etcd 里它已经重新注册。修复前 EnterScene 按判死接管:铸出 epoch 2、
// 发路由把玩家派到节点 20。修复后照旧走换手门(18),一个字节都不改;它真的注销之后同一请求照常接管。
func TestEnterScene_DeadOwnerNotTakenOverWhileEtcdShowsItRegistered(t *testing.T) {
	clearKnownNodesForTest()
	t.Cleanup(clearKnownNodesForTest)
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	captured := capturingKafkaWriter(sc)
	resetOwnZoneRecheckNoticesForTest(t)
	drainLoadReporterResyncForTest(t)
	const (
		playerID = uint64(6941)
		oldScene = uint64(7941)
		targetID = uint64(7942)
	)
	forgetNodeGoneObservationForTest(t, testZoneId, "10")
	seedPlayerOnDeadNode(t, sc, mr, playerID, oldScene, targetID)
	registry := &etcdRegistryForTest{
		entries: []nodeEntry{registeredNodeForTest("10", "inst-10"), registeredNodeForTest("20", "inst-20")},
	}
	registry.install(t)
	before := identLocationRaw(t, sc, playerID)

	req := &scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, SceneId: targetID, ZoneId: testZoneId,
		GateZoneId: testZoneId, GateId: "1", GateInstanceId: "gate-uuid-test",
	}
	resp, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(req)
	require.NoError(t, err)
	assert.Equal(t, constants.ErrHandoffPending, resp.ErrorCode, "etcd 里持有节点在册:不是死亡证据,照旧走安全交接")
	assert.Equal(t, "1", ownerEpochRaw(t, sc, playerID), "不得铸造新 epoch")
	assert.Equal(t, before, identLocationRaw(t, sc, playerID), "location 一个字节都不改")
	assert.Empty(t, *captured, "不得发路由")
	assert.Equal(t, "4", sceneCountText(sc, targetID), "拒绝时不得留下目标场景预占")

	// 节点 10 真的从 etcd 注销之后,同一请求照常接管并铸造新 epoch。
	registry.entries = []nodeEntry{registeredNodeForTest("20", "inst-20")}
	resp, err = NewEnterSceneLogic(context.Background(), sc).EnterScene(req)
	require.NoError(t, err)
	assert.Equal(t, uint32(0), resp.ErrorCode, "确实不在册、屏障已过:照常接管")
	assert.Equal(t, "2", ownerEpochRaw(t, sc, playerID))
}

// LeaveScene 的释放判定复用 playerLocationOwnerDead:镜像里没有、etcd 里在册的持有节点不按 owner_dead 删 location。
// 修复前这里立刻删,下一次进场按首次落点铸新 epoch,持有节点上未提交的进度丢失。
func TestLeaveScene_OwnerRegisteredInEtcdIsNotOwnerDead(t *testing.T) {
	clearKnownNodesForTest()
	t.Cleanup(clearKnownNodesForTest)
	sc, mr := newTestSvcCtx(t, "")
	installLeaveReleaseRecorder(t)
	resetOwnZoneRecheckNoticesForTest(t)
	drainLoadReporterResyncForTest(t)
	const (
		playerID = uint64(8341)
		sceneID  = uint64(9441)
	)
	forgetNodeGoneObservationForTest(t, testZoneId, "10")
	raw := leaveReleaseSeed(t, mr, playerID, sceneID, "10", 3)
	markKnownNodesSyncedForTest(t)
	mr.Del(nodeLoadKey(testZoneId))
	registry := &etcdRegistryForTest{entries: []nodeEntry{registeredNodeForTest("10", "inst-10")}}
	registry.install(t)
	ownerDeadBefore := leaveReleaseCount(t, "owner_dead")

	_, err := NewLeaveSceneLogic(context.Background(), sc).LeaveScene(leaveReleaseRequest(playerID, sceneID))
	requireHolderReleasePending(t, err)
	assert.Equal(t, raw, leaveCasValue(t, mr, getPlayerLocationKey(playerID)), "etcd 里持有节点在册:不得按已死删除")
	assert.Equal(t, ownerDeadBefore, leaveReleaseCount(t, "owner_dead"))
}

// 整区下线的判定同理:镜像里本 zone 一个节点都没有,etcd 里却还有 → 不当作陈旧位置;读不到 → 不放行;确实为空才放行。
func TestPlayerLocationOwnerGone_RechecksEtcdBeforeTreatingZoneAsGone(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	resetRegistryMirrorForTest(t)
	forgetNodeGoneObservationForTest(t, testZoneId, "10")
	resetOwnZoneRecheckNoticesForTest(t)
	drainLoadReporterResyncForTest(t)
	require.False(t, mr.Exists(nodeLoadKey(testZoneId)), "前提:本 zone 的负载集整键不存在")
	logic := NewEnterSceneLogic(context.Background(), sc)
	holder := &scene_manager.PlayerLocation{SceneId: 7951, NodeId: "10", ZoneId: testZoneId, OwnerEpoch: 1}
	awaiting := &scene_manager.PlayerLocation{ZoneId: testZoneId, OwnerEpoch: 1}
	require.True(t, logic.playerLocationOwnerGone(holder, testZoneId), "前提:镜像与 etcd(公共替身 = 镜像)里本 zone 都没有节点")

	registry := &etcdRegistryForTest{}
	registry.install(t)

	registry.entries = []nodeEntry{registeredNodeForTest("11", "inst-11")}
	presentBefore := ownZoneGoneRecheckCountForTest(t, metrics.OwnZoneGoneRecheckScopeZone, metrics.OwnZoneGoneRecheckPresent)
	assert.False(t, logic.playerLocationOwnerGone(holder, testZoneId), "etcd 里本 zone 还有节点在册:不是整区下线")
	assert.False(t, logic.playerLocationOwnerGone(awaiting, testZoneId), "等待落点所在 zone 在 etcd 里还有节点")
	assert.Equal(t, presentBefore+2,
		ownZoneGoneRecheckCountForTest(t, metrics.OwnZoneGoneRecheckScopeZone, metrics.OwnZoneGoneRecheckPresent))
	assert.True(t, takeLoadReporterResyncForTest(), "镜像被证实滞后:必须请 load reporter 重跑 fullSync")

	registry.entries, registry.err = nil, errors.New("etcd unreachable")
	assert.False(t, logic.playerLocationOwnerGone(holder, testZoneId), "读不到 etcd 时不得凭镜像放行陈旧位置")

	registry.entries, registry.err = nil, nil
	assert.True(t, logic.playerLocationOwnerGone(holder, testZoneId), "etcd 里本 zone 确实没有节点:照常放行(合服后源区)")
	assert.True(t, logic.playerLocationOwnerGone(awaiting, testZoneId))
}

// 限频按对象分开计:同一个对象间隔内只放行一次,过了间隔再放行。
func TestOwnZoneRecheckNoticeIsThrottledPerObject(t *testing.T) {
	resetOwnZoneRecheckNoticesForTest(t)
	assert.True(t, allowOwnZoneRecheckNotice("stale/1/10"))
	assert.False(t, allowOwnZoneRecheckNotice("stale/1/10"), "同一个对象间隔内只放行一次")
	assert.True(t, allowOwnZoneRecheckNotice("stale/1/11"), "别的对象不受影响")

	ownZoneRecheckNotices.mu.Lock()
	ownZoneRecheckNotices.last["stale/1/10"] = time.Now().Add(-2 * ownZoneRecheckNoticeInterval)
	ownZoneRecheckNotices.mu.Unlock()
	assert.True(t, allowOwnZoneRecheckNotice("stale/1/10"), "过了间隔再放行")
}
