package logic

// LeaveScene 判死释放(dead_holder_release.go):读写权行 → etcd 线性一致读复核持有实例与它占的节点号 → 按读到的那一份比较并写。
// 持有实例在别的节点上仍在册(交接源)时,等这份 location 的等待走过宽限,再同一刻读到 location 没变、比它旧的交接标记已经没了
// 才释放(location-release-binding.md §18)。
// 夹具沿用 leave_release_test.go(leaveReleaseSeed / fakePlayerStoreHolders)与 unqualified_holder_revoke_test.go
// (unqualifiedRevokeGrace / unqualifiedRevokeStartTimer);本文件的辅助标识符统一加 deadHolder 前缀。
// 时钟:等待计时只读 Redis 的 TIME,用例用 mr.SetTime 钉死 miniredis 的服务端时钟。

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	gproto "google.golang.org/protobuf/proto"

	dspb "proto/data_service"
	"scene_manager/internal/config"
	"scene_manager/internal/metrics"
	"scene_manager/internal/svc"
	"shared/ownerepoch"
)

const (
	// deadHolderNode 是判死的节点号:seedDeadHolderLeave 摆的 location 在它上面。
	deadHolderNode = "10"
	// deadHolderInstance 是判死节点上那个进程的启动 UUID(写权行 holder_instance 里记的就是它)。
	deadHolderInstance = "33333333-3333-4333-8333-333333333333"
	// deadHolderSourceInstance 是交接源进程的启动 UUID,deadHolderSourceNode 是它占的节点号:判死节点在认领之前就死了,
	// 写权行停在交接源上一代的认领上。
	deadHolderSourceInstance = "55555555-5555-4555-8555-555555555555"
	deadHolderSourceNode     = "12"
)

// stubDeadHolderRegistryForTest 替换 etcd 复核:registered 是在册实例 → 它占的节点号;err 非 nil 时复核失败。返回调用计数。
func stubDeadHolderRegistryForTest(t *testing.T, err error, registered map[string]string) *atomic.Int32 {
	t.Helper()
	calls := &atomic.Int32{}
	prev := freshRegistryInstancesOverride
	freshRegistryInstancesOverride = func(context.Context) (map[string]string, error) {
		calls.Add(1)
		if err != nil {
			return nil, err
		}
		instances := make(map[string]string, len(registered))
		for instance, node := range registered {
			instances[instance] = node
		}
		return instances, nil
	}
	t.Cleanup(func() { freshRegistryInstancesOverride = prev })
	return calls
}

// seedDeadHolderLeave 摆出 LeaveScene 判 owner_dead 的现场:location 在节点 "10"、owner_epoch 3;本副本镜像已同步、
// 节点 "10" 不在册,负载集里也没有它(与 TestLeaveScene_OwnerDeadReleasesPlayerStoreBeforeDeleting 同一摆法)。
// 写权行由 holders 回答。返回 location 原文。
func seedDeadHolderLeave(t *testing.T, playerID, sceneID uint64, holders *fakePlayerStoreHolders) (*svc.ServiceContext, *miniredis.Miniredis, string) {
	t.Helper()
	clearKnownNodesForTest()
	t.Cleanup(clearKnownNodesForTest)
	sc, mr := newTestSvcCtx(t, "")
	installLeaveReleaseRecorder(t)
	if holders != nil {
		installFakePlayerStoreHolders(sc, holders)
	}
	raw := leaveReleaseSeed(t, mr, playerID, sceneID, deadHolderNode, 3)
	markKnownNodesSyncedForTest(t)
	mr.Del(nodeLoadKey(testZoneId))
	return sc, mr, raw
}

// deadHolderRow 是判死节点上那个进程在 location 这一代认领下的写权行。
func deadHolderRow() *dspb.PlayerStoreHolder {
	return &dspb.PlayerStoreHolder{OwnerEpoch: 3, HolderInstance: []byte(deadHolderInstance), ClaimSeq: 4}
}

// deadHolderSourceRow 是交接源在上一代的认领:判死节点(交接目标)还没认领就死了,写权行停在这里,released=0。
func deadHolderSourceRow() *dspb.PlayerStoreHolder {
	return &dspb.PlayerStoreHolder{OwnerEpoch: 2, HolderInstance: []byte(deadHolderSourceInstance), ClaimSeq: 7}
}

// deadHolderJudged 是直接调 releaseDeadPlayerStoreHolderOnce 时的判死 location:代次 3、节点 "10"、原文 raw,
// 等待时长固定为 waited;calls 非 nil 时记下读等待计时的次数。
func deadHolderJudged(raw string, waited time.Duration, calls *int) judgedDeadLocation {
	return judgedDeadLocation{epoch: 3, nodeID: deadHolderNode, raw: raw, waited: func() time.Duration {
		if calls != nil {
			*calls++
		}
		return waited
	}}
}

// handover-single-writer-v#1 的新路径:判死看的是本副本镜像(可能滞后),判死之后持有进程又可能以同一 UUID、同一节点号失租重注册、
// 玩家同节点重连复用实体。etcd 线性一致读看到它在判死的节点号上在册就不释放,location 一个字节不动,回 FailedPrecondition 让清理重试。
// 旧实现只比代次,照样释放并删 location,在线玩家被踢。这条路径不碰等待计时。
func TestLeaveScene_OwnerDeadHolderBackInEtcdKeepsLocation(t *testing.T) {
	const (
		playerID = uint64(8341)
		sceneID  = uint64(9441)
	)
	holders := &fakePlayerStoreHolders{holder: deadHolderRow()}
	sc, mr, raw := seedDeadHolderLeave(t, playerID, sceneID, holders)
	calls := stubDeadHolderRegistryForTest(t, nil, map[string]string{deadHolderInstance: deadHolderNode})
	forgetInstanceGoneObservationForTest(t, deadHolderInstance)
	noteInstanceGoneFromRegistry(deadHolderInstance)

	_, err := NewLeaveSceneLogic(context.Background(), sc).LeaveScene(leaveReleaseRequest(playerID, sceneID))
	requireHolderReleasePending(t, err)
	assert.Equal(t, raw, leaveCasValue(t, mr, getPlayerLocationKey(playerID)), "持有进程回来了:location 不许删")
	assert.Equal(t, "2", sceneMemberCount(mr, sceneID))
	assert.Empty(t, holders.players, "不许释放:那会踢掉同节点重连的在线玩家")
	assert.Equal(t, 1, holders.reads)
	assert.EqualValues(t, 1, calls.Load(), "释放前必须向 etcd 复核一次")
	_, observed := instanceGoneObservedSince(deadHolderInstance)
	assert.False(t, observed, "复核看到它在册,旧的消失记录作废")
	assert.False(t, mr.Exists(leaveReleaseWaitKey(playerID)), "持有实例在判死节点上:不登记等待计时")
}

// 规格 §9 第 8 条第六款(2026-12-07 修):判死节点还没认领就死了,写权行停在仍然活着、在别的节点上在册的交接源上。
// 宽限从这份 location 第一次等待起算(Redis TIME):宽限内保留 location、不释放;差 1 毫秒也不释放;走完之后按读到的那一份
// 比较并写(代次用 location 这一代,data_service 抬到 + 1),再删 location。
func TestLeaveScene_OwnerDeadHandoverSourceReleasedOnlyAfterGrace(t *testing.T) {
	const (
		playerID = uint64(8346)
		sceneID  = uint64(9446)
	)
	holders := &fakePlayerStoreHolders{holder: deadHolderSourceRow()}
	sc, mr, raw := seedDeadHolderLeave(t, playerID, sceneID, holders)
	stubDeadHolderRegistryForTest(t, nil, map[string]string{deadHolderSourceInstance: deadHolderSourceNode})
	t0 := leaveReleaseRedisNow

	mr.SetTime(t0)
	_, err := NewLeaveSceneLogic(context.Background(), sc).LeaveScene(leaveReleaseRequest(playerID, sceneID))
	requireHolderReleasePending(t, err)
	assert.Equal(t, raw, leaveCasValue(t, mr, getPlayerLocationKey(playerID)))
	assert.Empty(t, holders.players, "宽限刚开始:不释放")
	assert.True(t, mr.Exists(leaveReleaseWaitKey(playerID)), "第一次没能释放就登记等待计时")

	mr.SetTime(t0.Add(unqualifiedRevokeGrace - time.Millisecond))
	_, err = NewLeaveSceneLogic(context.Background(), sc).LeaveScene(leaveReleaseRequest(playerID, sceneID))
	requireHolderReleasePending(t, err)
	assert.Equal(t, raw, leaveCasValue(t, mr, getPlayerLocationKey(playerID)))
	assert.Empty(t, holders.players, "差 1 毫秒没走完宽限:不释放")

	mr.SetTime(t0.Add(unqualifiedRevokeGrace))
	_, err = NewLeaveSceneLogic(context.Background(), sc).LeaveScene(leaveReleaseRequest(playerID, sceneID))
	require.NoError(t, err)
	assert.Equal(t, []uint64{playerID}, holders.players)
	assert.Equal(t, []uint64{3}, holders.epochs, "代次用 location 这一代,data_service 围到 + 1")
	require.Len(t, holders.seen, 1)
	assert.True(t, gproto.Equal(deadHolderSourceRow(), holders.seen[0]), "比较并写拿的是复核之前读到的那一份")
	assert.False(t, mr.Exists(getPlayerLocationKey(playerID)), "释放之后照常删 location")
}

// 宽限走完之后 location 必须**再读一次**,而且要在读等待计时之后读:交接回滚若恰好在 LeaveScene 读 location 之后、读计时之前
// 把 location 改回了交接源,判死时读到的那一份已经过时,这时围住交接源会踢掉采纳了回滚的现任。用例让读计时的那一刻改写 location,
// 断言不释放、回 location_changed;不改写时照常释放。
func TestReleaseDeadPlayerStoreHolder_HandoverSourceRereadsLocationAfterTheGrace(t *testing.T) {
	t.Run("读计时之时 location 被回滚改写", func(t *testing.T) {
		const playerID = uint64(8360)
		holders := &fakePlayerStoreHolders{holder: deadHolderSourceRow()}
		sc, mr, raw := seedDeadHolderLeave(t, playerID, 9460, holders)
		stubDeadHolderRegistryForTest(t, nil, map[string]string{deadHolderSourceInstance: deadHolderSourceNode})
		judged := deadHolderJudged(raw, unqualifiedRevokeGrace, nil)
		judged.waited = func() time.Duration {
			require.NoError(t, mr.Set(getPlayerLocationKey(playerID), raw+"rolled-back"))
			return unqualifiedRevokeGrace
		}

		result, err := releaseDeadPlayerStoreHolderOnce(context.Background(), sc, playerID, judged)
		assert.Equal(t, metrics.DeadHolderReleaseLocationChanged, result)
		assert.Equal(t, codes.FailedPrecondition, status.Code(err))
		assert.True(t, deadHolderReleaseKeepsLocation(err))
		assert.Empty(t, holders.players, "location 已变:不围交接源")
	})
	t.Run("location 没变", func(t *testing.T) {
		const playerID = uint64(8361)
		holders := &fakePlayerStoreHolders{holder: deadHolderSourceRow()}
		sc, _, raw := seedDeadHolderLeave(t, playerID, 9461, holders)
		stubDeadHolderRegistryForTest(t, nil, map[string]string{deadHolderSourceInstance: deadHolderSourceNode})

		result, err := releaseDeadPlayerStoreHolderOnce(context.Background(), sc, playerID, deadHolderJudged(raw, unqualifiedRevokeGrace, nil))
		require.NoError(t, err)
		assert.Equal(t, metrics.DeadHolderReleaseReleasedHolderElsewhere, result)
		assert.Equal(t, []uint64{3}, holders.epochs)
	})
}

// 宽限走完、location 也没变,但比 location 这一代旧的交接标记(铸出这一代时所凭的那份)还在:那次交接还可能回滚、被交接源采纳,
// 这时围住交接源会踢掉采纳了回滚的现任,所以不释放(handoff_marker_present);写坏的标记按还在算。标记没了(过期,或被交接源取证
// 删掉;这里直接删)之后照常释放。location 这一代或更新一代的标记不是那份所凭标记,回滚凭不了它,不挡释放。
func TestReleaseDeadPlayerStoreHolder_HandoverSourceWaitsForOlderHandoffMarker(t *testing.T) {
	cases := []struct {
		name     string
		marker   string
		released bool
	}{
		{name: "比 location 旧一代的标记还在", marker: "2:1700000000000", released: false},
		{name: "标记写坏", marker: "not-a-marker", released: false},
		{name: "location 这一代的标记", marker: "3:1700000000000", released: true},
		{name: "更新一代的标记", marker: "4:1700000000000", released: true},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			playerID := uint64(8390 + i)
			holders := &fakePlayerStoreHolders{holder: deadHolderSourceRow()}
			sc, mr, raw := seedDeadHolderLeave(t, playerID, uint64(9490+i), holders)
			stubDeadHolderRegistryForTest(t, nil, map[string]string{deadHolderSourceInstance: deadHolderSourceNode})
			require.NoError(t, mr.Set(ownerepoch.HandoffKey(playerID), tc.marker))

			result, err := releaseDeadPlayerStoreHolderOnce(context.Background(), sc, playerID, deadHolderJudged(raw, unqualifiedRevokeGrace, nil))
			if tc.released {
				require.NoError(t, err)
				assert.Equal(t, metrics.DeadHolderReleaseReleasedHolderElsewhere, result)
				assert.Equal(t, []uint64{3}, holders.epochs)
				return
			}
			assert.Equal(t, metrics.DeadHolderReleaseHandoffMarkerPresent, result)
			assert.Equal(t, codes.FailedPrecondition, status.Code(err))
			assert.True(t, deadHolderReleaseKeepsLocation(err))
			assert.Empty(t, holders.players, "那次交接还可能回滚:不围交接源")

			mr.Del(ownerepoch.HandoffKey(playerID))
			result, err = releaseDeadPlayerStoreHolderOnce(context.Background(), sc, playerID, deadHolderJudged(raw, unqualifiedRevokeGrace, nil))
			require.NoError(t, err)
			assert.Equal(t, metrics.DeadHolderReleaseReleasedHolderElsewhere, result)
			assert.Equal(t, []uint64{playerID}, holders.players)
		})
	}
}

// 宽限取 UnqualifiedHolderRevokeGraceSeconds 的生效值,不是写死的 120 秒:配成上界 600 秒时,等了 120 秒照样不释放。
func TestReleaseDeadPlayerStoreHolder_HandoverSourceGraceFollowsConfig(t *testing.T) {
	const playerID = uint64(8362)
	holders := &fakePlayerStoreHolders{holder: deadHolderSourceRow()}
	sc, _, raw := seedDeadHolderLeave(t, playerID, 9462, holders)
	stubDeadHolderRegistryForTest(t, nil, map[string]string{deadHolderSourceInstance: deadHolderSourceNode})
	sc.Config.UnqualifiedHolderRevokeGraceSeconds = config.MaxUnqualifiedHolderRevokeGraceSeconds

	result, err := releaseDeadPlayerStoreHolderOnce(context.Background(), sc, playerID,
		deadHolderJudged(raw, time.Duration(config.DefaultUnqualifiedHolderRevokeGraceSeconds)*time.Second, nil))
	assert.Equal(t, metrics.DeadHolderReleaseHolderElsewhereWaiting, result)
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.Empty(t, holders.players)

	result, err = releaseDeadPlayerStoreHolderOnce(context.Background(), sc, playerID,
		deadHolderJudged(raw, time.Duration(config.MaxUnqualifiedHolderRevokeGraceSeconds)*time.Second, nil))
	require.NoError(t, err)
	assert.Equal(t, metrics.DeadHolderReleaseReleasedHolderElsewhere, result)
}

// 复核确认持有进程仍不在册:按读到的那一份(E, H, claim_seq)比较并写,代次用 location 这一代,然后删 location。不登记等待计时。
func TestLeaveScene_OwnerDeadHolderGoneReleasesTheRowItRead(t *testing.T) {
	const (
		playerID = uint64(8342)
		sceneID  = uint64(9442)
	)
	holders := &fakePlayerStoreHolders{holder: deadHolderRow()}
	sc, mr, _ := seedDeadHolderLeave(t, playerID, sceneID, holders)
	calls := stubDeadHolderRegistryForTest(t, nil, map[string]string{"44444444-4444-4444-8444-444444444444": "11"})

	_, err := NewLeaveSceneLogic(context.Background(), sc).LeaveScene(leaveReleaseRequest(playerID, sceneID))
	require.NoError(t, err)
	assert.False(t, mr.Exists(getPlayerLocationKey(playerID)))
	assert.EqualValues(t, 1, calls.Load())
	assert.Equal(t, []uint64{playerID}, holders.players)
	assert.Equal(t, []uint64{3}, holders.epochs)
	require.Len(t, holders.seen, 1)
	assert.True(t, gproto.Equal(deadHolderRow(), holders.seen[0]), "比较并写拿的是复核之前读到的那一份")
	assert.False(t, mr.Exists(leaveReleaseWaitKey(playerID)))
}

// 复核做不成(etcd 超时 / 不可达)一律不释放:location 不动,回 Unavailable,下一次重试再复核。
func TestLeaveScene_OwnerDeadRegistryRecheckFailureKeepsLocation(t *testing.T) {
	const (
		playerID = uint64(8343)
		sceneID  = uint64(9443)
	)
	holders := &fakePlayerStoreHolders{holder: deadHolderRow()}
	sc, mr, raw := seedDeadHolderLeave(t, playerID, sceneID, holders)
	stubDeadHolderRegistryForTest(t, errors.New("etcd unreachable"), nil)

	_, err := NewLeaveSceneLogic(context.Background(), sc).LeaveScene(leaveReleaseRequest(playerID, sceneID))
	require.Error(t, err)
	assert.Equal(t, codes.Unavailable, status.Code(err))
	assert.Equal(t, raw, leaveCasValue(t, mr, getPlayerLocationKey(playerID)))
	assert.Empty(t, holders.players)
}

// 读之后、提交之前写权行变了(同实例同代次重登只有 claim_seq 变):data_service 回 FailedPrecondition,location 不动。
func TestLeaveScene_OwnerDeadHolderRowChangedKeepsLocation(t *testing.T) {
	const (
		playerID = uint64(8344)
		sceneID  = uint64(9444)
	)
	holders := &fakePlayerStoreHolders{holder: deadHolderRow(),
		err: status.Error(codes.FailedPrecondition, "player store holder row changed since it was read")}
	sc, mr, raw := seedDeadHolderLeave(t, playerID, sceneID, holders)
	stubDeadHolderRegistryForTest(t, nil, nil)

	_, err := NewLeaveSceneLogic(context.Background(), sc).LeaveScene(leaveReleaseRequest(playerID, sceneID))
	requireHolderReleasePending(t, err)
	assert.Equal(t, raw, leaveCasValue(t, mr, getPlayerLocationKey(playerID)))
	assert.Len(t, holders.players, 1, "比较并写发了,只是没写成")
}

// 没有东西要释放的几种读法:没有写权行、代次已比 location 新(新的持有者认领过了)→ 不释放也不复核,照常删 location;
// 写权行没有持有者(建角初行、已被判死释放过)→ 没有要复核的进程,直接比较并写(挡住可能在途的认领);读失败 → 保留 location。
func TestLeaveScene_OwnerDeadReleaseFollowsTheRowItRead(t *testing.T) {
	cases := []struct {
		name         string
		holders      *fakePlayerStoreHolders
		wantDeleted  bool
		wantReleases int
	}{
		{name: "没有写权行", holders: &fakePlayerStoreHolders{missing: true}, wantDeleted: true},
		{name: "新的持有者已在更新的代次认领", holders: &fakePlayerStoreHolders{
			holder: &dspb.PlayerStoreHolder{OwnerEpoch: 4, HolderInstance: []byte(deadHolderInstance), ClaimSeq: 5}}, wantDeleted: true},
		{name: "没有持有者", holders: &fakePlayerStoreHolders{holder: &dspb.PlayerStoreHolder{OwnerEpoch: 1}},
			wantDeleted: true, wantReleases: 1},
		{name: "读写权行失败", holders: &fakePlayerStoreHolders{readErr: status.Error(codes.Unavailable, "data_service down")}},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			playerID, sceneID := uint64(8350+i), uint64(9450+i)
			sc, mr, raw := seedDeadHolderLeave(t, playerID, sceneID, tc.holders)
			calls := stubDeadHolderRegistryForTest(t, errors.New("复核不该发生"), nil)

			_, err := NewLeaveSceneLogic(context.Background(), sc).LeaveScene(leaveReleaseRequest(playerID, sceneID))
			assert.Zero(t, calls.Load(), "没有要复核的持有进程")
			assert.Len(t, tc.holders.players, tc.wantReleases)
			if tc.wantDeleted {
				require.NoError(t, err)
				assert.False(t, mr.Exists(getPlayerLocationKey(playerID)))
				return
			}
			require.Error(t, err)
			assert.Equal(t, raw, leaveCasValue(t, mr, getPlayerLocationKey(playerID)))
		})
	}
}

// 只按代次的释放器装了、判死释放的两步没装(装配错):fail-closed,保留 location,不退回只比代次的旧释放。
func TestLeaveScene_OwnerDeadWithoutDeadHolderFenceKeepsLocation(t *testing.T) {
	const (
		playerID = uint64(8345)
		sceneID  = uint64(9445)
	)
	sc, mr, raw := seedDeadHolderLeave(t, playerID, sceneID, nil)
	legacy := &fakePlayerStoreHolders{}
	sc.PlayerStoreHolders = legacy

	_, err := NewLeaveSceneLogic(context.Background(), sc).LeaveScene(leaveReleaseRequest(playerID, sceneID))
	require.Error(t, err)
	assert.Equal(t, codes.Unavailable, status.Code(err))
	assert.Equal(t, raw, leaveCasValue(t, mr, getPlayerLocationKey(playerID)))
	assert.Empty(t, legacy.players)
}

// 每条路径的结果标签(dead_holder_release_total{result})与错误:「还不能释放」的几种(在判死节点上在册 / 在别的节点上而宽限没走完 /
// 宽限走完后 location 已变 / 行已变)是 FailedPrecondition,调用方按 Info 记;其余错误才是故障。标签是封闭集合,取值以
// metrics.DeadHolderRelease* 为准。等待计时只在持有实例在别的节点上在册时才读。
func TestReleaseDeadPlayerStoreHolder_ResultLabelPerPath(t *testing.T) {
	rowChanged := status.Error(codes.FailedPrecondition, "player store holder row changed since it was read")
	onJudgedNode := map[string]string{deadHolderInstance: deadHolderNode}
	source := map[string]string{deadHolderSourceInstance: deadHolderSourceNode}
	cases := []struct {
		name            string
		holders         *fakePlayerStoreHolders
		registry        error
		registered      map[string]string
		waited          time.Duration
		staleRaw        bool
		wantResult      string
		wantCode        codes.Code
		wantKeepsOK     bool
		wantWaitedReads int
	}{
		{name: "没有写权行", holders: &fakePlayerStoreHolders{missing: true}, wantResult: metrics.DeadHolderReleaseNoRow, wantCode: codes.OK},
		{name: "新持有者已认领", holders: &fakePlayerStoreHolders{
			holder: &dspb.PlayerStoreHolder{OwnerEpoch: 4, HolderInstance: []byte(deadHolderInstance), ClaimSeq: 5}},
			wantResult: metrics.DeadHolderReleaseNewerOwner, wantCode: codes.OK},
		{name: "持有实例在判死节点上在册", holders: &fakePlayerStoreHolders{holder: deadHolderRow()}, registered: onJudgedNode,
			waited: time.Hour, wantResult: metrics.DeadHolderReleaseHolderOnJudgedNode, wantCode: codes.FailedPrecondition, wantKeepsOK: true},
		{name: "持有实例在册而认不出节点号", holders: &fakePlayerStoreHolders{holder: deadHolderSourceRow()},
			registered: map[string]string{deadHolderSourceInstance: ""}, waited: time.Hour,
			wantResult: metrics.DeadHolderReleaseHolderOnJudgedNode, wantCode: codes.FailedPrecondition, wantKeepsOK: true},
		{name: "交接源在册而宽限没走完", holders: &fakePlayerStoreHolders{holder: deadHolderSourceRow()}, registered: source,
			waited: unqualifiedRevokeGrace - time.Millisecond, wantResult: metrics.DeadHolderReleaseHolderElsewhereWaiting,
			wantCode: codes.FailedPrecondition, wantKeepsOK: true, wantWaitedReads: 1},
		{name: "交接源在册、宽限走完后 location 已变", holders: &fakePlayerStoreHolders{holder: deadHolderSourceRow()}, registered: source,
			waited: unqualifiedRevokeGrace, staleRaw: true, wantResult: metrics.DeadHolderReleaseLocationChanged,
			wantCode: codes.FailedPrecondition, wantKeepsOK: true, wantWaitedReads: 1},
		{name: "交接源在册、宽限走完", holders: &fakePlayerStoreHolders{holder: deadHolderSourceRow()}, registered: source,
			waited: unqualifiedRevokeGrace, wantResult: metrics.DeadHolderReleaseReleasedHolderElsewhere, wantCode: codes.OK,
			wantWaitedReads: 1},
		{name: "etcd 复核失败", holders: &fakePlayerStoreHolders{holder: deadHolderRow()}, registry: errors.New("etcd unreachable"),
			wantResult: metrics.DeadHolderReleaseRegistryUnavailable, wantCode: codes.Unavailable},
		{name: "写权行已变", holders: &fakePlayerStoreHolders{holder: deadHolderRow(), err: rowChanged},
			wantResult: metrics.DeadHolderReleaseRowChanged, wantCode: codes.FailedPrecondition, wantKeepsOK: true},
		{name: "读写权行失败", holders: &fakePlayerStoreHolders{readErr: status.Error(codes.Unavailable, "data_service down")},
			wantResult: metrics.DeadHolderReleaseError, wantCode: codes.Unavailable},
		{name: "已释放", holders: &fakePlayerStoreHolders{holder: deadHolderRow()},
			wantResult: metrics.DeadHolderReleaseReleased, wantCode: codes.OK},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sc, _, raw := seedDeadHolderLeave(t, uint64(8370+i), uint64(9470+i), tc.holders)
			stubDeadHolderRegistryForTest(t, tc.registry, tc.registered)
			if tc.staleRaw {
				raw += "stale"
			}
			waitedReads := 0

			result, err := releaseDeadPlayerStoreHolderOnce(context.Background(), sc, uint64(8370+i), deadHolderJudged(raw, tc.waited, &waitedReads))
			assert.Equal(t, tc.wantResult, result)
			assert.Equal(t, tc.wantCode, status.Code(err))
			assert.Equal(t, tc.wantKeepsOK, err != nil && deadHolderReleaseKeepsLocation(err))
			assert.Equal(t, tc.wantWaitedReads, waitedReads)
		})
	}
}
