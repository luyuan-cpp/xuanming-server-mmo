package logic

// 回归(2026-12-05,第二轮审计第 5 轮 partition-core 的后续):世界频道死节点改派之前向 etcd 复核老属主
// (world_channel_owner_gone.go,docs/design/cross-zone-scene-travel.md §11.7)。
//
// 场景:节点失租,领导者把它摘出负载集;它几秒内按原 node_id 重新注册,但领导者的镜像停住了(够不着 etcd,
// 选主锁在 Redis 上、它照样是领导者),负载集里一直没有它。再入屏障一过,修复前四条改派路径都只凭「不在负载集」
// 把它名下的频道在别的节点上再建一份并改走归属,而它活着、频道上有玩家:同一个频道裂成两份。
// 修复后搬之前按 etcd 现读再判一次:在册或读不到都不搬(一个字节不改、不发 CreateScene),确实不在册才搬。
//
// 公共替身(installTestZoneFakes)给出的 etcd 注册表就是本进程镜像。属主不在镜像里的既有用例行为不变;
// 属主为了 Agones 的 Pod 映射被留在镜像里的用例,用 etcdWithoutNodeForTest 摆出「etcd 里已经没有它」。
//
// 修复前红的取法用变异,不回退文件,每次只做一处:
//   - 变异 A:lazyReassignStaleWorldChannel 去掉 ownerGone.confirmed 那一段。LazyReassign_OwnerRegistered… 红;
//   - 变异 B:reassignSceneOffDeadNode 去掉那一段。ResolveScene_DeadOwnerRegistered… 红;
//   - 变异 C:RebalanceWorldChannelsForZone 的 run 里去掉 nodeGoneMoveConfirmed。Rebalance_NodeGoneOwnerRegistered… 红;
//   - 变异 D:moveWorldChannelOffDeadNode 去掉 ownerGone.confirmed。InitWorldScenes_NodeGoneFromMirrorButRegistered… 红;
//   - 变异 E:channelOwnerGoneRound.confirmed 不记 withheld。ChannelOwnerGoneRound_… 与两处「一轮只问一次」红;
//   - 变异 F:nodeGoneConfirmedByEtcd 读注册表出错时返回 true。各用例「读不到 etcd」那一步红;
//   - 变异 G:nodeGoneMoveConfirmed 对还在负载集里的老节点也去问 etcd。Rebalance_ChannelOnLiveNonWorldNode… 红;
//   - 变异 H:drainOrDestroyChannel 的死属主分支去掉 ownerGone.confirmed。DrainDeadOwner_RegisteredInEtcd… 红;
//   - 变异 I:lazyReassignStaleWorldChannel 不用传入的 ownerGone、改回直接调 worldChannelOwnerGoneConfirmedByEtcd。
//     LazyReassign_OneRequestAsksEtcdOncePerOwner 红(2026-12-07 补);
//   - 变异 J:rebalance 被复核挡下的迁移改回记 failed。Rebalance_NodeGoneOwnerRegistered… 红(2026-12-07 补)。
//
// 缩容排空的死属主收尾是同一个缺口的第五处(不搬、直接拆):领导者把一个在册的活节点当成死的,就会不发
// DestroyScene、不等人走光,把还在排空的频道的 Redis 状态删光。
//
// 本文件未运行(AGENTS §10.1),待 Gemini 执行。

import (
	"context"
	"errors"
	"strconv"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"scene_manager/internal/constants"
	"scene_manager/internal/metrics"
	"scene_manager/internal/svc"
)

// ownerGoneConfID 是用例里那张大世界地图。
const ownerGoneConfID uint64 = 4793

// 节点号不与别的用例重名,理由同 reassign_cas_test.go 的 casNode* 常量。
const (
	ownerGoneNodeOwner = "8951" // 频道的属主:不在负载集、没有 death_at(再入屏障放行)
	ownerGoneNodeLive  = "8952" // 唯一活着的世界节点,改派的落点
)

// ownerGonePlayer 是预占用例里的玩家。
const ownerGonePlayer uint64 = 6951

// etcdWithoutNodeForTest 摆出「etcd 里 (zoneID, nodeID) 已经注销、本副本的镜像还留着它」:fetchZoneRegistry 回镜像里
// 各 zone 的条目,只去掉这一个节点。别的节点照常在册。用例结束恢复成公共替身。
func etcdWithoutNodeForTest(t *testing.T, zoneID uint32, nodeID string) {
	t.Helper()
	overrideZoneRegistryForTest(t, func(_ context.Context, zone uint32) ([]nodeEntry, error) {
		knownNodesMu.RLock()
		defer knownNodesMu.RUnlock()
		var entries []nodeEntry
		for _, entry := range knownNodes {
			if entry.reg.ZoneId != zone || (zone == zoneID && entry.nodeID == nodeID) {
				continue
			}
			entries = append(entries, entry)
		}
		return entries, nil
	})
}

// countingEtcdForTest 是数得出读次数的「etcd 此刻的注册表」:ownerGoneNodeLive 恒在册,owner 在册与否由 ownerRegistered 定。
type countingEtcdForTest struct {
	owner           string
	live            string
	ownerRegistered bool
	reads           int
}

func (e *countingEtcdForTest) install(t *testing.T) {
	t.Helper()
	overrideZoneRegistryForTest(t, func(_ context.Context, zoneID uint32) ([]nodeEntry, error) {
		assert.Equal(t, testZoneId, zoneID, "复核只读本 zone 的注册表")
		e.reads++
		entries := []nodeEntry{registeredNodeForTest(e.live, "inst-"+e.live)}
		if e.ownerRegistered {
			entries = append(entries, registeredNodeForTest(e.owner, "inst-"+e.owner))
		}
		return entries, nil
	})
}

// seedChannelsOnUnlistedOwnerForTest 摆出现场:sceneIDs 都是 ownerGoneConfID 在 testZoneId 的在役频道,归
// ownerGoneNodeOwner(属主映射、反向索引、scene_count 齐全,频道里没人);它不在负载集、没有 death_at;
// ownerGoneNodeLive 是唯一活着的世界节点。镜像是空的,没开 Agones,CreateScene 落到 TestMain 的共享桩上。
func seedChannelsOnUnlistedOwnerForTest(t *testing.T, sceneIDs ...uint64) (*svc.ServiceContext, *miniredis.Miniredis) {
	t.Helper()
	clearKnownNodesForTest()
	t.Cleanup(clearKnownNodesForTest)
	resetNodeDeathQueuesForTest(t)
	resetOwnZoneRecheckNoticesForTest(t)
	drainLoadReporterResyncForTest(t)

	sc, mr := newTestSvcCtxWithWorldScenes(t)
	sc.Config.MaxRebalanceMigrationsPerTick = 10
	registerTypedNode(mr, testZoneId, ownerGoneNodeLive, constants.SceneNodeTypeMainWorld, 0)
	for _, sceneID := range sceneIDs {
		seedWorldChannel(sc, testZoneId, ownerGoneConfID, sceneID, ownerGoneNodeOwner)
		seedSceneOwnedBy(t, mr, testZoneId, sceneID, ownerGoneNodeOwner)
	}

	require.False(t, IsNodeAlive(sc, testZoneId, ownerGoneNodeOwner), "前提:属主不在负载集")
	allowed, _ := CanReclaimDeadNode(sc, testZoneId, ownerGoneNodeOwner)
	require.True(t, allowed, "前提:再入屏障放行")
	return sc, mr
}

// 逐个结果钉住复核本身:在册不放行并请重同步(限频)、读不到不放行、确实不在册才放行;指标记在 channel_owner 上。
func TestWorldChannelOwnerGone_VerdictsFollowEtcd(t *testing.T) {
	sc, _ := newTestSvcCtxWithWorldScenes(t)
	resetOwnZoneRecheckNoticesForTest(t)
	drainLoadReporterResyncForTest(t)
	registry := &etcdRegistryForTest{}
	registry.install(t)
	confirmed := func() bool {
		return worldChannelOwnerGoneConfirmedByEtcd(context.Background(), sc, testZoneId, ownerGoneNodeOwner)
	}
	count := func(result string) float64 {
		return ownZoneGoneRecheckCountForTest(t, metrics.OwnZoneGoneRecheckScopeChannelOwner, result)
	}
	live := registeredNodeForTest(ownerGoneNodeLive, "inst-live")

	// etcd 里它在册(失租后按原号重新注册,负载集没跟上):不放行,并请 load reporter 重同步。
	registry.entries = []nodeEntry{registeredNodeForTest(ownerGoneNodeOwner, "inst-owner"), live}
	presentBefore := count(metrics.OwnZoneGoneRecheckPresent)
	assert.False(t, confirmed(), "etcd 里它在册:负载集滞后,不是死亡证据")
	assert.Equal(t, presentBefore+1, count(metrics.OwnZoneGoneRecheckPresent))
	assert.True(t, takeLoadReporterResyncForTest(), "存活视图被证实滞后:必须请 load reporter 重跑 fullSync")
	assert.False(t, confirmed())
	assert.False(t, takeLoadReporterResyncForTest(), "同一个节点间隔内只请一次重同步")

	// 读不到 etcd:拿不到证据,不放行,也不请重同步(重同步同样读不到)。
	registry.entries, registry.err = nil, errors.New("etcd unreachable")
	errorBefore := count(metrics.OwnZoneGoneRecheckError)
	assert.False(t, confirmed(), "读不到 etcd 时不得凭负载集搬频道")
	assert.Equal(t, errorBefore+1, count(metrics.OwnZoneGoneRecheckError))
	assert.False(t, takeLoadReporterResyncForTest())

	// etcd 里只剩别的节点:它确实不在册,放行(真死的节点名下的频道不能被永久留在原地)。
	registry.entries, registry.err = []nodeEntry{live}, nil
	absentBefore := count(metrics.OwnZoneGoneRecheckAbsent)
	assert.True(t, confirmed())
	assert.Equal(t, absentBefore+1, count(metrics.OwnZoneGoneRecheckAbsent))
}

// 别的 zone 的节点不由本进程作证:不放行,也不去读 etcd(读到的只会是本 zone 的注册表)。
func TestWorldChannelOwnerGone_RefusesAnotherZoneWithoutReadingEtcd(t *testing.T) {
	sc, _ := newTestSvcCtxWithWorldScenes(t)
	reads := 0
	overrideZoneRegistryForTest(t, func(context.Context, uint32) ([]nodeEntry, error) {
		reads++
		return nil, nil
	})

	assert.False(t, worldChannelOwnerGoneConfirmedByEtcd(context.Background(), sc, testZoneId+1, ownerGoneNodeOwner))
	assert.Zero(t, reads)
}

// 一轮编排里「不放行」的结论记住(一个节点一轮最多白等一次 etcd),「不在册」不记(每次搬迁各读各的)。
func TestChannelOwnerGoneRound_RemembersRefusalsNotConfirmations(t *testing.T) {
	sc, _ := newTestSvcCtxWithWorldScenes(t)
	resetOwnZoneRecheckNoticesForTest(t)
	drainLoadReporterResyncForTest(t)
	ctx := context.Background()
	etcd := &countingEtcdForTest{owner: ownerGoneNodeOwner, live: ownerGoneNodeLive, ownerRegistered: true}
	etcd.install(t)

	round := newChannelOwnerGoneRound(sc, testZoneId)
	assert.False(t, round.confirmed(ctx, ownerGoneNodeOwner), "etcd 里它在册")
	etcd.ownerRegistered = false
	assert.False(t, round.confirmed(ctx, ownerGoneNodeOwner), "本轮已经没放行的节点不再问,下一轮再说")
	assert.Equal(t, 1, etcd.reads, "没放行的节点一轮只读一次 etcd")

	next := newChannelOwnerGoneRound(sc, testZoneId)
	assert.True(t, next.confirmed(ctx, ownerGoneNodeOwner), "下一轮重新问")
	assert.True(t, next.confirmed(ctx, ownerGoneNodeOwner))
	assert.Equal(t, 3, etcd.reads, "「不在册」不记:每次搬迁之前各读一次")
}

// 进场时的懒改派(两个入口):属主不在负载集、屏障已过,但 etcd 里它在册或读不到 → 不搬;确实不在册 → 照常搬。
func TestLazyReassign_OwnerRegisteredInEtcdKeepsTheChannel(t *testing.T) {
	const sceneID uint64 = 89501
	sc, _ := seedChannelsOnUnlistedOwnerForTest(t, sceneID)
	ctx := context.Background()
	registry := &etcdRegistryForTest{}
	registry.install(t)
	live := registeredNodeForTest(ownerGoneNodeLive, "inst-live")
	createsBefore := sharedFakeSceneNode.createCalls.Load()
	requireNotMoved := func(t *testing.T, why string) {
		t.Helper()
		sid, nid, err := SelectOrRecoverWorldChannel(ctx, sc, ownerGoneConfID, testZoneId)
		require.NoError(t, err)
		assert.Zero(t, sid, why)
		assert.Empty(t, nid, why)
		sid, _, _ = ReserveBestWorldChannelForEnter(ctx, sc, ownerGoneConfID, testZoneId, ownerGonePlayer)
		assert.Zero(t, sid, why)
		requireSceneOwner(t, sc, sceneID, ownerGoneNodeOwner, why)
		assert.Equal(t, createsBefore, sharedFakeSceneNode.createCalls.Load(), "不搬就不建实体")
	}

	registry.entries = []nodeEntry{registeredNodeForTest(ownerGoneNodeOwner, "inst-owner"), live}
	requireNotMoved(t, "etcd 里属主在册:频道留在原地,不在别的节点上再建一份")

	registry.entries, registry.err = nil, errors.New("etcd unreachable")
	requireNotMoved(t, "读不到 etcd:不得凭负载集搬频道")

	registry.entries, registry.err = []nodeEntry{live}, nil
	sid, nid, err := SelectOrRecoverWorldChannel(ctx, sc, ownerGoneConfID, testZoneId)
	require.NoError(t, err)
	assert.Equal(t, sceneID, sid, "属主确实不在册:照常懒改派")
	assert.Equal(t, ownerGoneNodeLive, nid)
	requireSceneOwner(t, sc, sceneID, ownerGoneNodeLive)
	assert.Equal(t, createsBefore+1, sharedFakeSceneNode.createCalls.Load())
}

// 复核排在再入屏障之后:属主刚判死的那几十秒里,每个进场请求都被屏障挡下,不给 etcd 加读。
func TestLazyReassign_OwnerWithinBarrierDoesNotReadEtcd(t *testing.T) {
	const sceneID uint64 = 89502
	sc, _ := seedChannelsOnUnlistedOwnerForTest(t, sceneID)
	require.NoError(t, markNodeDeath(sc, testZoneId, ownerGoneNodeOwner))
	etcd := &countingEtcdForTest{owner: ownerGoneNodeOwner, live: ownerGoneNodeLive}
	etcd.install(t)

	sid, _, err := SelectOrRecoverWorldChannel(context.Background(), sc, ownerGoneConfID, testZoneId)
	require.NoError(t, err)
	assert.Zero(t, sid, "屏障内不搬")
	assert.Zero(t, etcd.reads, "屏障没过的请求不得读 etcd")
	requireSceneOwner(t, sc, sceneID, ownerGoneNodeOwner)
}

// 一次进场请求里,同一个属主名下的几个陈旧频道只复核一次:etcd 慢或读不到时,请求等的是一次复核,
// 不是「陈旧频道数 × 500ms」(2026-12-07,独立复核 review-own-zone 建议 1)。
func TestLazyReassign_OneRequestAsksEtcdOncePerOwner(t *testing.T) {
	const firstScene, secondScene uint64 = 89541, 89542
	sc, _ := seedChannelsOnUnlistedOwnerForTest(t, firstScene, secondScene)
	etcd := &countingEtcdForTest{owner: ownerGoneNodeOwner, live: ownerGoneNodeLive, ownerRegistered: true}
	etcd.install(t)
	ctx := context.Background()

	sid, _, err := SelectOrRecoverWorldChannel(ctx, sc, ownerGoneConfID, testZoneId)
	require.NoError(t, err)
	assert.Zero(t, sid, "etcd 里属主在册:两个频道都不搬")
	assert.Equal(t, 1, etcd.reads, "同一个请求里同一个属主只复核一次")

	sid, _, _ = ReserveBestWorldChannelForEnter(ctx, sc, ownerGoneConfID, testZoneId, ownerGonePlayer)
	assert.Zero(t, sid)
	assert.Equal(t, 2, etcd.reads, "预占入口同样一个请求只复核一次;下一个请求重新问")
	requireSceneOwner(t, sc, firstScene, ownerGoneNodeOwner)
	requireSceneOwner(t, sc, secondScene, ownerGoneNodeOwner)
}

// EnterScene 指定场景时的死节点自愈:etcd 里属主在册或读不到 → 回普通错误(不是屏障未到),一个字节不改、不建实体;
// 确实不在册 → 照常搬到挑中的节点。
func TestResolveScene_DeadOwnerRegisteredInEtcdKeepsTheChannel(t *testing.T) {
	c := newResolveDeadOwnerCase(t, 89511)
	resetOwnZoneRecheckNoticesForTest(t)
	drainLoadReporterResyncForTest(t)
	registry := &etcdRegistryForTest{}
	registry.install(t)
	live := []nodeEntry{registeredNodeForTest(resolveNodeFirst, "inst-first"), registeredNodeForTest(resolveNodeLate, "inst-late")}
	requireNotMoved := func(t *testing.T, why string) {
		t.Helper()
		_, _, err := c.logic.resolveScene(c.sceneID, resolveCASConfID, resolveCASZone)
		require.Error(t, err, why)
		require.False(t, errors.Is(err, ErrReentryBarrierPending), "这不是等一个屏障就会过去的拒绝")
		c.requireStillOnDeadNode(t)
		require.EqualValues(t, 0, c.late.fake.createCalls.Load(), "不搬就不建实体")
		require.EqualValues(t, 0, c.first.fake.createCalls.Load())
	}

	registry.entries = append([]nodeEntry{registeredNodeForTest(resolveNodeDead, "inst-dead")}, live...)
	requireNotMoved(t, "etcd 里属主在册:不得把它的频道搬走")

	registry.entries, registry.err = nil, errors.New("etcd unreachable")
	requireNotMoved(t, "读不到 etcd:不得凭负载集搬频道")

	registry.entries, registry.err = live, nil
	sid, nid, err := c.logic.resolveScene(c.sceneID, resolveCASConfID, resolveCASZone)
	require.NoError(t, err)
	require.Equal(t, c.sceneID, sid)
	require.Equal(t, resolveNodeLate, nid, "属主确实不在册:照常自愈")
	c.requireOwnedOnlyBy(t, resolveNodeLate, resolveNodeFirst)
}

// 自愈同样先过屏障再读 etcd。
func TestResolveScene_DeadOwnerWithinBarrierDoesNotReadEtcd(t *testing.T) {
	c := newResolveDeadOwnerCase(t, 89512)
	require.NoError(t, markNodeDeath(c.sc, resolveCASZone, resolveNodeDead))
	reads := 0
	overrideZoneRegistryForTest(t, func(context.Context, uint32) ([]nodeEntry, error) {
		reads++
		return nil, nil
	})

	_, _, err := c.logic.resolveScene(c.sceneID, resolveCASConfID, resolveCASZone)
	require.ErrorIs(t, err, ErrReentryBarrierPending)
	require.Zero(t, reads, "屏障没过的请求不得读 etcd")
	c.requireStillOnDeadNode(t)
}

// rebalance 的 node_gone 迁移:老节点不在负载集、屏障已过、规划器已把它名下两个频道排进计划,但 etcd 里它在册
// → 一个都不搬,同一个节点一轮只问一次 etcd;确实不在册 → 两个都搬。
func TestRebalance_NodeGoneOwnerRegisteredInEtcdKeepsItsChannels(t *testing.T) {
	sceneIDs := []uint64{89521, 89522}
	sc, _ := seedChannelsOnUnlistedOwnerForTest(t, sceneIDs...)
	ctx := context.Background()
	confIDs := []uint64{ownerGoneConfID}
	urgent, _, _ := PlanWorldChannelRebalance(sc, testZoneId, confIDs)
	require.Len(t, urgent, len(sceneIDs), "前提:两个频道都按 node_gone 排进了计划")
	for _, move := range urgent {
		require.Equal(t, reasonNodeGone, move.Reason)
	}
	etcd := &countingEtcdForTest{owner: ownerGoneNodeOwner, live: ownerGoneNodeLive, ownerRegistered: true}
	etcd.install(t)
	createsBefore := sharedFakeSceneNode.createCalls.Load()
	migrationCount := func(outcome string) float64 {
		return counterValueForTest(t, "scene_manager_rebalance_migrations_total", map[string]string{
			"zone_id": strconv.FormatUint(uint64(testZoneId), 10), "reason": string(reasonNodeGone), "outcome": outcome,
		})
	}
	withheldBefore := migrationCount(metrics.RebalanceMigrationWithheld)
	failedBefore := migrationCount(metrics.RebalanceMigrationFailed)

	RebalanceWorldChannelsForZone(ctx, sc, testZoneId, confIDs)
	for _, sceneID := range sceneIDs {
		requireSceneOwner(t, sc, sceneID, ownerGoneNodeOwner, "etcd 里老节点在册:它的频道不搬")
	}
	assert.Equal(t, createsBefore, sharedFakeSceneNode.createCalls.Load(), "不搬就不建实体")
	assert.Equal(t, 1, etcd.reads, "同一个节点一轮只问一次 etcd")
	// 复核挡下是有意不动,记 withheld;记成 failed 会让失败率告警把人引去查目标节点(2026-12-07,复核建议 2)。
	assert.Equal(t, withheldBefore+float64(len(sceneIDs)), migrationCount(metrics.RebalanceMigrationWithheld))
	assert.Equal(t, failedBefore, migrationCount(metrics.RebalanceMigrationFailed), "被复核挡下不是迁移失败")

	etcd.ownerRegistered = false
	RebalanceWorldChannelsForZone(ctx, sc, testZoneId, confIDs)
	for _, sceneID := range sceneIDs {
		requireSceneOwner(t, sc, sceneID, ownerGoneNodeLive, "老节点确实不在册:照常迁走")
	}
	assert.Equal(t, createsBefore+int64(len(sceneIDs)), sharedFakeSceneNode.createCalls.Load())
}

// node_gone 也覆盖「还在负载集里、只是不再托主世界」的活节点(角色改了,规划器只排没人的频道):那是从活节点上的
// 普通迁出,不涉及判死,不读 etcd —— 它在 etcd 里当然在册,去问只会把这类迁移全部挡死。
func TestRebalance_ChannelOnLiveNonWorldNodeMovesWithoutEtcdRead(t *testing.T) {
	const sceneID uint64 = 89531
	sc, mr := seedChannelsOnUnlistedOwnerForTest(t, sceneID)
	sc.Config.StrictNodeTypeSeparation = true
	registerTypedNode(mr, testZoneId, ownerGoneNodeOwner, constants.SceneNodeTypeInstance, 0)
	etcd := &countingEtcdForTest{owner: ownerGoneNodeOwner, live: ownerGoneNodeLive, ownerRegistered: true}
	etcd.install(t)
	confIDs := []uint64{ownerGoneConfID}
	urgent, _, _ := PlanWorldChannelRebalance(sc, testZoneId, confIDs)
	require.Len(t, urgent, 1, "前提:活着但不再托主世界的节点上的空频道按 node_gone 排进计划")

	RebalanceWorldChannelsForZone(context.Background(), sc, testZoneId, confIDs)

	requireSceneOwner(t, sc, sceneID, ownerGoneNodeLive, "从活节点上迁出照常进行")
	assert.Zero(t, etcd.reads, "老节点还在负载集里:不是判死,不读 etcd")
}

// init 的死节点改派:本副本的镜像与负载集都已把节点摘掉(看到了它的 DELETE)、它也不可达、屏障已过,
// 但 etcd 里它已经按原号重新注册(本副本没看到那次 PUT)→ 它名下的频道一个都不改派,zone 锁内一轮只问一次 etcd;
// 确实不在册 → 照常改派到活节点。
func TestInitWorldScenes_NodeGoneFromMirrorButRegisteredInEtcdKeepsOwnership(t *testing.T) {
	clearKnownNodesForTest()
	t.Cleanup(clearKnownNodesForTest)
	resetNodeDeathQueuesForTest(t)
	resetOwnZoneRecheckNoticesForTest(t)
	drainLoadReporterResyncForTest(t)
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	ctx := context.Background()
	before := seedWorldOnTwoRegisteredNodes(t, ctx, sc, mr)
	channelsOnDownNode := 0
	for _, node := range before {
		if node == worldInitDownNode {
			channelsOnDownNode++
		}
	}
	require.GreaterOrEqual(t, channelsOnDownNode, 2, "前提:死节点名下不止一个频道,才看得出一轮只问一次")

	knownNodesMu.Lock()
	delete(knownNodes, "world-init-test/"+worldInitDownNode)
	knownNodesMu.Unlock()
	mr.ZRem(nodeLoadKey(testZoneId), worldInitDownNode)
	require.True(t, isNodeGoneFromRegistry(testZoneId, worldInitDownNode))
	sceneNodeDownForTest(t, testZoneId, worldInitDownNode)
	etcd := &countingEtcdForTest{owner: worldInitDownNode, live: worldInitLiveNode, ownerRegistered: true}
	etcd.install(t)

	initWorldScenesForZone(ctx, sc, testZoneId, worldInitTestConfIDs, true)
	assert.Equal(t, before, worldSceneOwnersForTest(t, ctx, sc, mr),
		"etcd 里它在册:镜像与负载集滞后,不得改派它名下的任何频道")
	assert.Equal(t, 1, etcd.reads, "zone 锁内同一个节点一轮只问一次 etcd")

	etcd.ownerRegistered = false
	initWorldScenesForZone(ctx, sc, testZoneId, worldInitTestConfIDs, true)
	after := worldSceneOwnersForTest(t, ctx, sc, mr)
	require.Len(t, after, len(before))
	for sceneID, oldNode := range before {
		assert.Equal(t, worldInitLiveNode, after[sceneID],
			"scene %d 原属主 %s:确实不在册之后,死节点的频道照常改派到活节点", sceneID, oldNode)
	}
}

// 缩容排空的死属主收尾:排空中的两个频道归同一个属主,它不在负载集、屏障已过。etcd 里它在册 → 一个都不收尾
// (映射原样、留在排空集合),一拍只问一次 etcd;确实不在册 → 照常收尾。
// 修复前:只凭「不在负载集」就删映射与成员集合,不发 DestroyScene、不等人走光;属主其实活着时,还没搬走的玩家
// 被留在一个没有任何 Redis 状态的实体里。
func TestDrainDeadOwner_RegisteredInEtcdKeepsTheDrainingChannels(t *testing.T) {
	sc, _ := seedDrainingChannelOwnedByDeadNode(t) // 频道 102
	const secondChannel uint64 = 103
	require.NoError(t, sc.Redis.Set(sceneNodeKey(testZoneId, secondChannel), drainOrderDeadOwner))
	require.NoError(t, sc.Redis.Setex(sceneDrainingKey(testZoneId, secondChannel), "1", 300))
	_, err := sc.Redis.Sadd(worldDrainingSetKey(testZoneId, autoscaleTestConfID), "103")
	require.NoError(t, err)
	_, err = sc.Redis.Sadd(nodeScenesKey(testZoneId, drainOrderDeadOwner), "103")
	require.NoError(t, err)
	drainingChannels := []uint64{102, secondChannel}

	resetOwnZoneRecheckNoticesForTest(t)
	drainLoadReporterResyncForTest(t)
	etcd := &countingEtcdForTest{owner: drainOrderDeadOwner, live: ownerGoneNodeLive, ownerRegistered: true}
	etcd.install(t)
	ctx := context.Background()

	sweepDrainingWorldChannels(ctx, sc, testZoneId)
	for _, sceneID := range drainingChannels {
		requireSceneOwner(t, sc, sceneID, drainOrderDeadOwner, "etcd 里属主在册:不得按死属主收尾排空中的频道")
		requireDrainingMember(t, sc, sceneID, true)
	}
	assert.Equal(t, 1, etcd.reads, "同一个节点一拍只问一次 etcd")

	etcd.ownerRegistered = false
	sweepDrainingWorldChannels(ctx, sc, testZoneId)
	for _, sceneID := range drainingChannels {
		requireSceneOwner(t, sc, sceneID, "", "属主确实不在册:照常收尾")
		requireDrainingMember(t, sc, sceneID, false)
	}
}
