package logic

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/segmentio/kafka-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	gproto "google.golang.org/protobuf/proto"

	kafkacontracts "proto/contracts/kafka"
	dspb "proto/data_service"
	"proto/scene_manager"
	game "scene_manager/generated/pb/game"
	"scene_manager/internal/constants"
	"scene_manager/internal/svc"
	"shared/handofffence"
	"shared/ownerepoch"
	"shared/redisslot"
)

// ---------------------------------------------------------------------------
// owner_epoch 铸造 / handoff 换手门 / home_zone 查询(cross-zone-scene-travel.md
// CZ-3 / CZ-4 / CZ-5,scene-owner-reentry-barrier.md §3.3)
//
// 这些用例只走 EnterScene 这一个公开入口,断言的是 Redis 里两把键的终态与
// RoutePlayerEvent 里带出去的值 —— 那是 C++ 节点与 db 消费者真正依赖的契约。
// ---------------------------------------------------------------------------

// fakeHomeZoneClient 是 data_service GetPlayerHomeZone 的最小假实现。
type fakeHomeZoneClient struct {
	zone  uint32
	err   error
	calls int
	// onCall 非 nil 时在每次查询里先跑一遍。归属查询夹在「解析场景」与「预占人数」之间,
	// 用例借它在这个窗口里改 Redis(destroy-while-entering)。
	onCall func()
}

func (f *fakeHomeZoneClient) GetPlayerHomeZone(_ context.Context, _ *dspb.GetPlayerHomeZoneRequest, _ ...grpc.CallOption) (*dspb.GetPlayerHomeZoneResponse, error) {
	f.calls++
	if f.onCall != nil {
		f.onCall()
	}
	if f.err != nil {
		return nil, f.err
	}
	return &dspb.GetPlayerHomeZoneResponse{HomeZoneId: f.zone}, nil
}

// capturingKafkaWriter 把发出的消息原样留下,供解码 RoutePlayerEvent。
func capturingKafkaWriter(sc *svc.ServiceContext) *[]kafka.Message {
	captured := &[]kafka.Message{}
	sc.Kafka = &countingKafkaWriter{onWrite: func(msgs []kafka.Message) {
		*captured = append(*captured, msgs...)
	}}
	sc.Config.KafkaWriteTimeoutSeconds = 1
	return captured
}

func decodeRoutePlayerEvent(t *testing.T, msg kafka.Message) *kafkacontracts.RoutePlayerEvent {
	t.Helper()
	cmd := &kafkacontracts.GateCommand{}
	require.NoError(t, gproto.Unmarshal(msg.Value, cmd))
	require.Equal(t, uint32(game.ContractsKafkaRoutePlayerEventEventId), cmd.EventId)
	event := &kafkacontracts.RoutePlayerEvent{}
	require.NoError(t, gproto.Unmarshal(cmd.Payload, event))
	return event
}

func ownerEpochRaw(t *testing.T, sc *svc.ServiceContext, playerID uint64) string {
	t.Helper()
	raw, err := playerRedisGet(sc, ownerepoch.OwnerEpochKey(playerID))
	require.NoError(t, err)
	return raw
}

// seedSceneOnNode 摆一个已存在的场景实例:scene→node 映射、zone 映射、人数。
func seedSceneOnNode(mr *miniredis.Miniredis, zoneID uint32, sceneID uint64, nodeID string, playerCount string) {
	mr.ZAdd(nodeLoadKey(zoneID), 0, nodeID)
	mr.Set(sceneNodeKey(zoneID, sceneID), nodeID)
	seedSceneMembersInZone(mr, zoneID, sceneID, mustAtoi(playerCount))
}

// defaultWorldTestConf 是单测里顶替「World 表第一行」的默认大世界 conf。
const defaultWorldTestConf = uint64(3300)

// seedDefaultWorldChannel 让 zoneID 开着默认大世界:World 表覆盖成 {defaultWorldTestConf},并在该 zone 的
// 频道集合里登记一个频道。没指定地图(scene_conf_id = 0)的跨 zone 第一条腿会先只读预检这一点;
// 预检只看集合是否为空,所以不摆 scene→node 映射,也不会被预占人数。
func seedDefaultWorldChannel(t *testing.T, mr *miniredis.Miniredis, zoneID uint32) {
	t.Helper()
	t.Cleanup(SetWorldConfIdsForTest([]uint64{defaultWorldTestConf}))
	mr.SAdd(worldChannelsKey(zoneID, defaultWorldTestConf), "7300")
}

// writeHandoffMarker 模拟 C++ 源 scene 在 Redis 落地回调之后写出的交接标记。
func writeHandoffMarker(t *testing.T, sc *svc.ServiceContext, playerID uint64, epoch uint64) {
	t.Helper()
	marker := ownerepoch.Handoff{Epoch: epoch, SavedAtMs: 1757000000000}
	require.NoError(t, playerRedisSetex(sc, ownerepoch.HandoffKey(playerID), marker.String(), int(ownerepoch.HandoffTTL.Seconds())))
}

// --- 铸造 ------------------------------------------------------------------

func TestEnterScene_InitialDurableCommitFloorProducesActorEpochTwo(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	captured := capturingKafkaWriter(sc)
	const playerID, targetID = uint64(6199), uint64(7199)
	seedSceneOnNode(mr, testZoneId, targetID, "10", "0")
	// 这是已由 SQL 采纳建立的地板，不是测试或 Login 另行铸造 actor。
	require.NoError(t, mr.Set(ownerepoch.OwnerEpochKey(playerID), "1"))
	resp, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(&scene_manager.EnterSceneRequest{
		OwnerRevision: 1, PlayerId: playerID, SceneId: targetID, ZoneId: testZoneId,
		GateZoneId: testZoneId, GateId: "1", GateInstanceId: "gate-uuid-test",
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.Zero(t, resp.ErrorCode)
	require.Equal(t, "2", ownerEpochRaw(t, sc, playerID))
	location, err := GetPlayerLocation(context.Background(), sc, playerID)
	require.NoError(t, err)
	require.NotNil(t, location)
	require.EqualValues(t, 2, location.OwnerEpoch)
	require.Len(t, *captured, 1)
	require.EqualValues(t, 2, decodeRoutePlayerEvent(t, (*captured)[0]).OwnerEpoch)
}

func TestEnterScene_FirstLandingMintsEpochOneAndCarriesItInRouteEvent(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	captured := capturingKafkaWriter(sc)

	const (
		playerID = uint64(6101)
		targetID = uint64(7101)
	)
	seedSceneOnNode(mr, testZoneId, targetID, "10", "0")

	resp, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, SceneId: targetID, ZoneId: testZoneId,
		GateZoneId: testZoneId, GateId: "1", GateInstanceId: "gate-uuid-test",
	})
	require.NoError(t, err)
	assert.Equal(t, uint32(0), resp.ErrorCode)

	assert.Equal(t, "1", ownerEpochRaw(t, sc, playerID), "首次分配从 1 开始铸造")
	loc, locErr := GetPlayerLocation(context.Background(), sc, playerID)
	require.NoError(t, locErr)
	require.NotNil(t, loc)
	assert.Equal(t, uint64(1), loc.OwnerEpoch, "location 里必须带同一个 epoch")
	assert.Equal(t, targetID, loc.SceneId)

	require.Len(t, *captured, 1)
	event := decodeRoutePlayerEvent(t, (*captured)[0])
	assert.Equal(t, uint64(1), event.OwnerEpoch, "路由事件必须带本次铸造的 epoch")
	// 本进程没配 DataServiceRpc:归属按 gate zone 填,不能是 0。
	assert.Equal(t, testZoneId, event.HomeZoneId)
}

func TestEnterScene_SamePlacementReconnectDoesNotMintEpoch(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	captured := capturingKafkaWriter(sc)

	const (
		playerID = uint64(6102)
		sceneID  = uint64(7102)
	)
	seedSceneOnNode(mr, testZoneId, sceneID, "10", "1")
	_, err := placePlayerLocationCtx(context.Background(), sc, playerID, sceneID, "10", testZoneId, placementGuard{
		mint: true, identity: placementIdentity{gateInstanceID: "gate-uuid-test"},
	})
	require.NoError(t, err)
	adoptSceneMember(mr, sceneID, playerID)
	require.Equal(t, "1", ownerEpochRaw(t, sc, playerID))
	beforeRaw, _ := playerRedisGet(sc, getPlayerLocationKey(playerID))

	resp, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, SceneId: sceneID, ZoneId: testZoneId,
		GateZoneId: testZoneId, GateId: "1", GateInstanceId: "gate-uuid-test",
	})
	require.NoError(t, err)
	assert.Equal(t, uint32(0), resp.ErrorCode)

	assert.Equal(t, "1", ownerEpochRaw(t, sc, playerID), "同一落点重连不得推进 epoch:持有节点的缓存值必须仍然合法")
	afterRaw, _ := playerRedisGet(sc, getPlayerLocationKey(playerID))
	assert.Equal(t, beforeRaw, afterRaw, "重连不改写 location")
	require.Len(t, *captured, 1)
	event := decodeRoutePlayerEvent(t, (*captured)[0])
	assert.Equal(t, uint64(1), event.OwnerEpoch, "重连事件原样带当前 epoch")
	count := sceneCountText(sc, sceneID)
	assert.Equal(t, "1", count, "重连不重复计人数")
}

func TestMintEpochLuaRejectsStaleExpectedValueWithoutTouchingKeys(t *testing.T) {
	sc, _ := newTestSvcCtxWithWorldScenes(t)
	const playerID = uint64(6103)
	require.NoError(t, setPlayerKeyForTest(sc, ownerepoch.OwnerEpochKey(playerID), "3"))
	require.NoError(t, setPlayerKeyForTest(sc, getPlayerLocationKey(playerID), "old-location-bytes"))

	// 调用方读到的是 2(并发请求已经推到 3):CAS 必须落败且两把键一个字节不动。
	result, err := playerRedisEval(sc, luaMintEpochAndSetLocation,
		[]string{ownerepoch.OwnerEpochKey(playerID), getPlayerLocationKey(playerID), ownerepoch.HandoffKey(playerID)},
		mintLuaArgs("2", "new-location-bytes", "")...)
	require.NoError(t, err)
	assert.Equal(t, "0", fmt.Sprint(result))
	assert.Equal(t, "3", ownerEpochRaw(t, sc, playerID))
	locRaw, _ := playerRedisGet(sc, getPlayerLocationKey(playerID))
	assert.Equal(t, "old-location-bytes", locRaw)

	// 期望值对上:INCR 到 4 并写 location,一次原子完成。
	result, err = playerRedisEval(sc, luaMintEpochAndSetLocation,
		[]string{ownerepoch.OwnerEpochKey(playerID), getPlayerLocationKey(playerID), ownerepoch.HandoffKey(playerID)},
		mintLuaArgs("3", "new-location-bytes", "")...)
	require.NoError(t, err)
	assert.Equal(t, "4", fmt.Sprint(result))
	assert.Equal(t, "4", ownerEpochRaw(t, sc, playerID))
	locRaw, _ = playerRedisGet(sc, getPlayerLocationKey(playerID))
	assert.Equal(t, "new-location-bytes", locRaw)
}

func TestMintEpochLuaTreatsMissingKeyAsZero(t *testing.T) {
	sc, _ := newTestSvcCtxWithWorldScenes(t)
	const playerID = uint64(6104)

	result, err := playerRedisEval(sc, luaMintEpochAndSetLocation,
		[]string{ownerepoch.OwnerEpochKey(playerID), getPlayerLocationKey(playerID), ownerepoch.HandoffKey(playerID)},
		mintLuaArgs("0", "loc", "")...)
	require.NoError(t, err)
	assert.Equal(t, "1", fmt.Sprint(result), "键不存在与 \"0\" 同义:首次铸造得到 1")

	// 键值就是 "0"(旧版 / 外部写入)与键不存在同义,同样铸出 1。回滚只 INCR,不会把键退回 "0"。
	require.NoError(t, setPlayerKeyForTest(sc, ownerepoch.OwnerEpochKey(playerID), "0"))
	result, err = playerRedisEval(sc, luaMintEpochAndSetLocation,
		[]string{ownerepoch.OwnerEpochKey(playerID), getPlayerLocationKey(playerID), ownerepoch.HandoffKey(playerID)},
		mintLuaArgs("0", "loc", "")...)
	require.NoError(t, err)
	assert.Equal(t, "1", fmt.Sprint(result))
}

// planRouteRollback(GO-2 根治,取代旧的 rollbackEpochFor):keep / bump 的选择、恢复出的 location 内容、
// 转写标记的拼法,以及按构造不可达的输入一律报错(调用方记 plan_error、不回滚)。
func TestPlanRouteRollback(t *testing.T) {
	const marker = "1:1757000000000"
	minted := func(epoch uint64) placedLocation {
		return placedLocation{epoch: epoch, minted: true, raw: "placed-bytes"}
	}
	oldLoc := func() *scene_manager.PlayerLocation {
		return &scene_manager.PlayerLocation{
			SceneId: 7001, NodeId: "10", ZoneId: 3, OwnerEpoch: 1, UpdateTime: 1_757_000_000, PendingSceneConfId: 3300,
		}
	}
	marshal := func(t *testing.T, loc *scene_manager.PlayerLocation) string {
		t.Helper()
		raw, err := gproto.Marshal(loc)
		require.NoError(t, err)
		return string(raw)
	}
	decode := func(t *testing.T, raw string) *scene_manager.PlayerLocation {
		t.Helper()
		loc := &scene_manager.PlayerLocation{}
		require.NoError(t, gproto.Unmarshal([]byte(raw), loc))
		return loc
	}

	t.Run("not_minted_keeps_epoch_and_old_bytes", func(t *testing.T) {
		old := oldLoc()
		old.OwnerEpoch = 5
		oldRaw := marshal(t, old)
		plan, err := planRouteRollback(old, oldRaw, 3, placedLocation{epoch: 5, raw: "placed-bytes"}, "", false)
		require.NoError(t, err)
		assert.Equal(t, rollbackModeKeep, plan.mode)
		assert.Equal(t, oldRaw, plan.restoredRaw, "keep 按旧的原字节退回")
		assert.Equal(t, uint64(5), plan.epochAfter)
		assert.Empty(t, plan.requiredMarker)
		assert.Empty(t, plan.forwardMarker)
	})

	t.Run("same_node_zero_mint_keeps_minted_epoch", func(t *testing.T) {
		old := oldLoc()
		old.OwnerEpoch = 0
		oldRaw := marshal(t, old)
		plan, err := planRouteRollback(old, oldRaw, 3, minted(1), "", true)
		require.NoError(t, err)
		assert.Equal(t, rollbackModeKeep, plan.mode)
		assert.Equal(t, uint64(1), plan.epochAfter, "§12.6.9(c):保留铸出的 1,不再 INCR")
		assert.Equal(t, oldRaw, plan.restoredRaw)
		assert.Empty(t, plan.forwardMarker)
	})

	t.Run("first_landing_bumps_to_two_and_deletes_location", func(t *testing.T) {
		plan, err := planRouteRollback(nil, "", testZoneId, minted(1), "", false)
		require.NoError(t, err)
		assert.Equal(t, rollbackModeBump, plan.mode)
		assert.Equal(t, uint64(2), plan.epochAfter, "只进不退:1 → 2,不回到 0")
		assert.Empty(t, plan.restoredRaw, "本次之前没有 location:回滚 = DEL")
		assert.Empty(t, plan.requiredMarker)
		assert.Empty(t, plan.forwardMarker)
	})

	t.Run("marker_backed_mint_writes_receipt_and_forwards_marker", func(t *testing.T) {
		old := oldLoc()
		plan, err := planRouteRollback(old, marshal(t, old), 3, minted(2), marker, false)
		require.NoError(t, err)
		assert.Equal(t, rollbackModeBump, plan.mode)
		assert.Equal(t, uint64(3), plan.epochAfter)
		assert.Equal(t, marker, plan.requiredMarker)
		assert.Equal(t, "3:1757000000000", plan.forwardMarker)
		restored := decode(t, plan.restoredRaw)
		assert.Equal(t, uint64(3), restored.OwnerEpoch, "location 记新值:键被淘汰后按它补种,不能补回旧值")
		assert.Equal(t, marker, restored.RollbackReceipt)
		assert.Equal(t, old.SceneId, restored.SceneId)
		assert.Equal(t, old.NodeId, restored.NodeId)
		assert.Equal(t, old.ZoneId, restored.ZoneId)
		assert.Equal(t, old.UpdateTime, restored.UpdateTime)
		assert.Equal(t, old.PendingSceneConfId, restored.PendingSceneConfId)
		assert.Equal(t, uint64(1), old.OwnerEpoch, "克隆后再改,调用方手里的旧 location 不动")
	})

	t.Run("forward_marker_keeps_suffix_bytes_verbatim", func(t *testing.T) {
		old := oldLoc()
		plan, err := planRouteRollback(old, marshal(t, old), 3, minted(2), "1:0001757", false)
		require.NoError(t, err)
		assert.Equal(t, "3:0001757", plan.forwardMarker, "后缀按原文拼,不经解析再格式化:C++ 按后缀删本族标记")
	})

	t.Run("unbacked_mint_clears_stale_receipt", func(t *testing.T) {
		old := oldLoc()
		old.RollbackReceipt = "7:123"
		plan, err := planRouteRollback(old, marshal(t, old), 3, minted(2), "", false)
		require.NoError(t, err)
		assert.Equal(t, rollbackModeBump, plan.mode)
		assert.Empty(t, plan.forwardMarker)
		assert.Empty(t, decode(t, plan.restoredRaw).RollbackReceipt, "不凭标记:旧回执必须清掉")
	})

	t.Run("zero_zone_is_backfilled_from_resolved_zone", func(t *testing.T) {
		old := oldLoc()
		old.ZoneId = 0
		plan, err := planRouteRollback(old, marshal(t, old), 9, minted(2), marker, false)
		require.NoError(t, err)
		assert.Equal(t, uint32(9), decode(t, plan.restoredRaw).ZoneId)
	})

	t.Run("unreachable_inputs_are_errors", func(t *testing.T) {
		old := oldLoc()
		oldRaw := marshal(t, old)
		_, err := planRouteRollback(nil, oldRaw, 3, minted(2), "", false)
		assert.Error(t, err, "old 为 nil 而原文非空")
		_, err = planRouteRollback(old, "", 3, minted(2), "", false)
		assert.Error(t, err, "old 非 nil 而原文为空")
		_, err = planRouteRollback(nil, "", 3, minted(2), marker, false)
		assert.Error(t, err, "凭标记铸造却没有旧 location")
		_, err = planRouteRollback(old, oldRaw, 3, minted(2), "garbage", false)
		assert.Error(t, err, "标记写坏")
		_, err = planRouteRollback(old, oldRaw, 3, placedLocation{epoch: 1, raw: "placed-bytes"}, marker, false)
		assert.Error(t, err, "keep 不能凭标记")
		_, err = planRouteRollback(old, oldRaw, 3, minted(2), marker, true)
		assert.Error(t, err, "keepMintedEpoch 也不能凭标记")
		_, err = planRouteRollback(old, oldRaw, 3, minted(0), "", false)
		assert.Error(t, err, "铸造过的 epoch 不可能为 0")
	})
}

// classifyRollbackReply:回滚 Lua 返回值 → 结论。未知值不混进 superseded;bump 才回显 epoch。
func TestClassifyRollbackReply(t *testing.T) {
	bump := routeRollbackPlan{mode: rollbackModeBump, epochAfter: 3}
	bumpWithMarker := routeRollbackPlan{mode: rollbackModeBump, epochAfter: 3, requiredMarker: "2:1757000000000"}
	keep := routeRollbackPlan{mode: rollbackModeKeep, epochAfter: 1}
	voidBump := routeRollbackPlan{mode: rollbackModeBump, epochAfter: 3, voidUnapplied: true}
	voidBumpWithMarker := routeRollbackPlan{mode: rollbackModeBump, epochAfter: 3, requiredMarker: "2:1757000000000", voidUnapplied: true}
	cases := []struct {
		name   string
		signed int64
		plan   routeRollbackPlan
		want   rollbackVerdict
	}{
		{"bump_rolled_back", -3, bump, rollbackVerdict{outcome: rollbackOutcomeRolledBack, restored: true, echo: 3}},
		{"bump_incr_result_mismatch_is_drift", -4, bump, rollbackVerdict{outcome: rollbackOutcomeRolledBack, restored: true, drift: true}},
		{"bump_plan_got_keep_reply_is_drift", 1, bump, rollbackVerdict{outcome: rollbackOutcomeRolledBack, restored: true, drift: true}},
		{"bump_replay_recognised", 2, bump, rollbackVerdict{outcome: rollbackOutcomeAlreadyRolledBack, restored: true, echo: 3}},
		{"marker_gone", 3, bump, rollbackVerdict{outcome: rollbackOutcomeMarkerGone}},
		{"superseded", 0, bump, rollbackVerdict{outcome: rollbackOutcomeSuperseded}},
		{"minus_one_is_unknown", -1, bump, rollbackVerdict{outcome: rollbackOutcomeRedisError}},
		{"unmarked_bump_target_registered", 4, bump, rollbackVerdict{outcome: rollbackOutcomeTargetRegistered}},
		{"unmarked_bump_fence_not_proof", 5, bump, rollbackVerdict{outcome: rollbackOutcomeFenceNotProof}},
		// 4 / 5 只由不凭标记的 bump 分支返回;别的计划收到它们是约定漂移,按结果未知处理(会告警)。
		{"marked_bump_four_is_unknown", 4, bumpWithMarker, rollbackVerdict{outcome: rollbackOutcomeRedisError}},
		{"marked_bump_five_is_unknown", 5, bumpWithMarker, rollbackVerdict{outcome: rollbackOutcomeRedisError}},
		{"keep_four_is_unknown", 4, keep, rollbackVerdict{outcome: rollbackOutcomeRedisError}},
		{"six_is_unknown", 6, bump, rollbackVerdict{outcome: rollbackOutcomeRedisError}},
		// 6 / 7 只由作废分支返回,而且只在计划要求作废时才认(铸造结果未知的回滚):6 是不凭标记、状态已写成回滚之后的那一份;
		// 7 是凭标记、只删了标记,location 没动。计划没要求作废、或标记的有无对不上,都是约定漂移,按结果未知处理。
		{"void_unmarked_wrote_rolled_back_state", 6, voidBump, rollbackVerdict{outcome: rollbackOutcomeVoided, restored: true, echo: 3}},
		{"void_marked_removed_marker", 7, voidBumpWithMarker, rollbackVerdict{outcome: rollbackOutcomeMarkerVoided}},
		{"void_unmarked_seven_is_unknown", 7, voidBump, rollbackVerdict{outcome: rollbackOutcomeRedisError}},
		{"void_marked_six_is_unknown", 6, voidBumpWithMarker, rollbackVerdict{outcome: rollbackOutcomeRedisError}},
		{"seven_without_void_is_unknown", 7, bumpWithMarker, rollbackVerdict{outcome: rollbackOutcomeRedisError}},
		{"keep_rolled_back", 1, keep, rollbackVerdict{outcome: rollbackOutcomeRolledBack, restored: true}},
		{"keep_never_replays", 2, keep, rollbackVerdict{outcome: rollbackOutcomeRedisError}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, classifyRollbackReply(c.signed, c.plan))
		})
	}
}

// --- 换手门:标记 ------------------------------------------------------------

func TestEnterScene_CrossNodeWithStaleMarkerIsRejectedAsHandoffPending(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	captured := capturingKafkaWriter(sc)

	const (
		playerID = uint64(6105)
		oldScene = uint64(7105)
		targetID = uint64(7205)
	)
	seedSceneOnNode(mr, testZoneId, oldScene, "10", "3")
	seedSceneOnNode(mr, testZoneId, targetID, "20", "4")
	seedNodeMembers(mr, testZoneId, "20", 4)
	require.NoError(t, UpdatePlayerLocation(context.Background(), sc, playerID, oldScene, "10", testZoneId))
	adoptSceneMember(mr, oldScene, playerID)
	require.Equal(t, "1", ownerEpochRaw(t, sc, playerID))
	// 标记来自更早一代(epoch 0):不能证明当前持有者已落盘。
	writeHandoffMarker(t, sc, playerID, 0)

	resp, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, SceneId: targetID, ZoneId: testZoneId,
		GateZoneId: testZoneId, GateId: "1", GateInstanceId: "gate-uuid-test",
	})
	require.NoError(t, err)
	assert.Equal(t, constants.ErrHandoffPending, resp.ErrorCode)
	assert.Empty(t, *captured, "拒绝时不得发路由")
	assert.Equal(t, "1", ownerEpochRaw(t, sc, playerID), "拒绝时不得铸造 epoch")
	loc, _ := GetPlayerLocation(context.Background(), sc, playerID)
	require.NotNil(t, loc)
	assert.Equal(t, oldScene, loc.SceneId)
	targetCount := sceneCountText(sc, targetID)
	nodeCount := nodeCountText(sc, testZoneId, "20")
	oldCount := sceneCountText(sc, oldScene)
	assert.Equal(t, "4", targetCount)
	assert.Equal(t, "4", nodeCount)
	assert.Equal(t, "3", oldCount)
}

func TestEnterScene_CrossNodeWithCurrentMarkerIsAllowedAndMintsNextEpoch(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	captured := capturingKafkaWriter(sc)

	const (
		playerID = uint64(6106)
		oldScene = uint64(7106)
		targetID = uint64(7206)
	)
	seedSceneOnNode(mr, testZoneId, oldScene, "10", "3")
	seedSceneOnNode(mr, testZoneId, targetID, "20", "4")
	seedNodeMembers(mr, testZoneId, "20", 4)
	require.NoError(t, UpdatePlayerLocation(context.Background(), sc, playerID, oldScene, "10", testZoneId))
	adoptSceneMember(mr, oldScene, playerID)
	// 源 scene 已为当前 epoch(1)落盘并写标记。
	writeHandoffMarker(t, sc, playerID, 1)
	withReachableSceneNode(t, sc, "10", "20")

	resp, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, SceneId: targetID, ZoneId: testZoneId,
		GateZoneId: testZoneId, GateId: "1", GateInstanceId: "gate-uuid-test",
	})
	require.NoError(t, err)
	assert.Equal(t, uint32(0), resp.ErrorCode, "标记齐 → 放行")

	assert.Equal(t, "2", ownerEpochRaw(t, sc, playerID), "换手必须推进 epoch,旧节点的迟到写才会被拒")
	loc, _ := GetPlayerLocation(context.Background(), sc, playerID)
	require.NotNil(t, loc)
	assert.Equal(t, targetID, loc.SceneId)
	assert.Equal(t, "20", loc.NodeId)
	assert.Equal(t, uint64(2), loc.OwnerEpoch)
	require.Len(t, *captured, 1)
	assert.Equal(t, uint64(2), decodeRoutePlayerEvent(t, (*captured)[0]).OwnerEpoch)
	targetCount := sceneCountText(sc, targetID)
	oldCount := sceneCountText(sc, oldScene)
	assert.Equal(t, "5", targetCount)
	assert.Equal(t, "2", oldCount)
	// 标记由 scene_manager 只读不删,靠 TTL 过期。
	markerRaw, _ := playerRedisGet(sc, ownerepoch.HandoffKey(playerID))
	assert.NotEmpty(t, markerRaw)
}

func TestEnterScene_CrossZoneWithCurrentMarkerReleasesToAwaitingPlacement(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	captured := capturingKafkaWriter(sc)

	const (
		playerID = uint64(6107)
		oldScene = uint64(7107)
	)
	seedSceneOnNode(mr, 1, oldScene, "10", "3")
	require.NoError(t, UpdatePlayerLocation(context.Background(), sc, playerID, oldScene, "10", 1))
	adoptSceneMember(mr, oldScene, playerID)
	writeHandoffMarker(t, sc, playerID, 1)
	// 请求不指定地图(conf=0):第一条腿预检目标 zone 的默认大世界,这里让它开着。
	seedDefaultWorldChannel(t, mr, 2)

	logic := NewEnterSceneLogic(context.Background(), sc)
	logic.assignGateForZone = func(_ context.Context, _ *svc.ServiceContext, zone uint32, pid uint64) (*scene_manager.RedirectToGateInfo, error) {
		assert.Equal(t, uint32(2), zone)
		assert.Equal(t, playerID, pid)
		return &scene_manager.RedirectToGateInfo{TargetGateIp: "10.2.0.8", TargetGatePort: 7001}, nil
	}
	resp, err := logic.EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, SceneId: 0, SceneConfId: 0, ZoneId: 2,
		GateZoneId: 1, GateId: "1", GateInstanceId: "gate-uuid-test",
	})
	require.NoError(t, err)
	assert.Equal(t, uint32(0), resp.ErrorCode)
	require.NotNil(t, resp.Redirect)

	// 第一条腿:location 更新为等待落点(不是删除),epoch 推进,旧场景人数释放。
	assert.Equal(t, "2", ownerEpochRaw(t, sc, playerID))
	loc, _ := GetPlayerLocation(context.Background(), sc, playerID)
	require.NotNil(t, loc)
	assert.Equal(t, uint32(2), loc.ZoneId)
	assert.Equal(t, "", loc.NodeId)
	assert.Equal(t, uint64(0), loc.SceneId)
	assert.Equal(t, uint64(2), loc.OwnerEpoch)
	oldCount := sceneCountText(sc, oldScene)
	assert.Equal(t, "2", oldCount, "源 scene 收到应答后销毁实体,旧场景人数在放行时释放")
	require.Len(t, *captured, 1, "RedirectToGateEvent 推给当前 Gate")
}

// 跨 zone 第一条腿凭标记铸出 2 后推重定向失败(GO-2 根治):location 回到源节点,epoch 前进到 3 而不是退回 1,
// location 里带本次标记的回滚回执,标记转写成 "3:…"(后缀不变)。源 scene 凭回执采纳 3 后解冻;应答回显 3
// 只供日志。
func TestEnterScene_CrossZoneRedirectKafkaFailureBumpsEpochAndLeavesReceipt(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	sc.Kafka = &countingKafkaWriter{err: errors.New("broker unavailable")}
	sc.Config.KafkaWriteTimeoutSeconds = 1

	const (
		playerID = uint64(6108)
		oldScene = uint64(7108)
	)
	seedSceneOnNode(mr, 1, oldScene, "10", "3")
	require.NoError(t, UpdatePlayerLocation(context.Background(), sc, playerID, oldScene, "10", 1))
	adoptSceneMember(mr, oldScene, playerID)
	writeHandoffMarker(t, sc, playerID, 1)
	seedDefaultWorldChannel(t, mr, 2)
	marker, _ := playerRedisGet(sc, ownerepoch.HandoffKey(playerID))
	require.Equal(t, "1:1757000000000", marker)

	logic := NewEnterSceneLogic(context.Background(), sc)
	logic.assignGateForZone = func(context.Context, *svc.ServiceContext, uint32, uint64) (*scene_manager.RedirectToGateInfo, error) {
		return &scene_manager.RedirectToGateInfo{TargetGateIp: "10.2.0.8", TargetGatePort: 7001}, nil
	}
	resp, err := logic.EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, ZoneId: 2,
		GateZoneId: 1, GateId: "1", GateInstanceId: "gate-uuid-test",
	})
	require.NoError(t, err)
	assert.Equal(t, constants.ErrKafkaRoute, resp.ErrorCode)
	assert.Nil(t, resp.Redirect)
	assert.Equal(t, uint64(3), resp.OwnerEpochAfterRollback, "bump 回滚确认生效:回显回滚后的值(只供日志)")

	assert.Equal(t, "3", ownerEpochRaw(t, sc, playerID), "epoch 只进不退:铸出 2 → 回滚到 3")
	loc, locErr := GetPlayerLocation(context.Background(), sc, playerID)
	require.NoError(t, locErr)
	require.NotNil(t, loc)
	assert.Equal(t, uint32(1), loc.ZoneId, "location 回到源 zone")
	assert.Equal(t, "10", loc.NodeId)
	assert.Equal(t, oldScene, loc.SceneId)
	assert.Equal(t, uint64(3), loc.OwnerEpoch, "location 与键同为 3")
	assert.Equal(t, marker, loc.RollbackReceipt, "回执 = 本次所凭标记原文")
	forwarded, _ := playerRedisGet(sc, ownerepoch.HandoffKey(playerID))
	assert.Equal(t, "3:1757000000000", forwarded, "标记转写到新 epoch,saved_at_ms 后缀不变")
	oldCount := sceneCountText(sc, oldScene)
	assert.Equal(t, "3", oldCount, "旧场景人数退回")
}

// --- 换手门:等待落点 --------------------------------------------------------

func TestEnterScene_AwaitingPlacementSecondLegIsAllowedWithoutMarker(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	sc.Config.ZoneId = 2 // 第二条腿来自 zone 2 的 gate,只会到 zone 2 的 scene_manager(control-plane-zone-scoping §3.3)
	captured := capturingKafkaWriter(sc)

	const (
		playerID = uint64(6109)
		targetID = uint64(7109)
	)
	seedSceneOnNode(mr, 2, targetID, "10", "0")
	// 第一条腿留下的等待落点位置:zone 2、无节点、epoch 1。没有 handoff 标记。
	placed, err := placePlayerLocation(sc, playerID, 0, "", 2, placementGuard{observedEpoch: 0, mint: true})
	require.NoError(t, err)
	require.Equal(t, uint64(1), placed.epoch)

	resp, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, SceneId: targetID, ZoneId: 2,
		GateZoneId: 2, GateId: "1", GateInstanceId: "gate-uuid-test",
	})
	require.NoError(t, err)
	assert.Equal(t, uint32(0), resp.ErrorCode, "没有节点持有玩家,第二条腿不需要标记")

	assert.Equal(t, "2", ownerEpochRaw(t, sc, playerID), "落点照常铸造下一代")
	loc, _ := GetPlayerLocation(context.Background(), sc, playerID)
	require.NotNil(t, loc)
	assert.Equal(t, targetID, loc.SceneId)
	assert.Equal(t, "10", loc.NodeId)
	assert.Equal(t, uint32(2), loc.ZoneId)
	assert.Equal(t, uint64(2), loc.OwnerEpoch)
	require.Len(t, *captured, 1)
	event := decodeRoutePlayerEvent(t, (*captured)[0])
	assert.Equal(t, uint64(2), event.OwnerEpoch)
	count := sceneCountText(sc, targetID)
	assert.Equal(t, "1", count)
}

func TestEnterScene_AwaitingPlacementCrossZoneAgainIsAllowedWithoutMarker(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	capturingKafkaWriter(sc)

	const playerID = uint64(6110)
	// zone 2 有活节点:等待落点的位置不会被当成「已下线 zone 的陈旧位置」过滤掉,
	// 走的必须是 awaitingPlacement 放行,而不是陈旧位置放行。
	mr.ZAdd(nodeLoadKey(2), 0, "10")
	placed, err := placePlayerLocation(sc, playerID, 0, "", 2, placementGuard{observedEpoch: 0, mint: true})
	require.NoError(t, err)
	require.Equal(t, uint64(1), placed.epoch)
	// 再次重定向同样是「要离开 zone 2」:不指定地图时预检 zone 3 的默认大世界。
	seedDefaultWorldChannel(t, mr, 3)

	// 玩家没跟着票据去 zone 2,而是从 zone 1 的 Gate 再次登录并要去 zone 3。
	logic := NewEnterSceneLogic(context.Background(), sc)
	logic.assignGateForZone = func(_ context.Context, _ *svc.ServiceContext, zone uint32, _ uint64) (*scene_manager.RedirectToGateInfo, error) {
		assert.Equal(t, uint32(3), zone)
		return &scene_manager.RedirectToGateInfo{TargetGateIp: "10.3.0.8", TargetGatePort: 7001}, nil
	}
	resp, err := logic.EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, ZoneId: 3,
		GateZoneId: 1, GateId: "1", GateInstanceId: "gate-uuid-test",
	})
	require.NoError(t, err)
	assert.Equal(t, uint32(0), resp.ErrorCode)
	assert.Equal(t, "2", ownerEpochRaw(t, sc, playerID))
	loc, _ := GetPlayerLocation(context.Background(), sc, playerID)
	require.NotNil(t, loc)
	assert.Equal(t, uint32(3), loc.ZoneId)
	assert.Equal(t, "", loc.NodeId)
	assert.Equal(t, uint64(2), loc.OwnerEpoch)
}

// --- 路由失败回滚 -------------------------------------------------------------

// 同 zone 跨节点交接凭标记铸出 2 后推路由失败(GO-2 根治):epoch 前进到 3(既不是 1 也不是 2),location
// 回到源节点并带回执,标记转写成 "3:…" 且带 TTL;人数照旧全部退回。源 scene 凭回执采纳 3 才能继续存盘。
// 回执两段(zone-redis-regression-guard-20261022.md §4.3.4):回滚之后经铸造通道确认落盘才是正式回执,替身缺省确认;
// 确认不到时停在待确认形态,见 TestEnterScene_RouteFailureRollbackWithoutConfirmationLeavesPendingReceipt。
func TestEnterScene_RouteFailureAfterHandoffBumpsEpochAndLeavesReceipt(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	sc.Kafka = &countingKafkaWriter{err: errors.New("broker unavailable")}
	sc.Config.KafkaWriteTimeoutSeconds = 1

	const (
		playerID = uint64(6111)
		oldScene = uint64(7111)
		targetID = uint64(7211)
	)
	seedSceneOnNode(mr, testZoneId, oldScene, "10", "3")
	seedSceneOnNode(mr, testZoneId, targetID, "20", "4")
	seedNodeMembers(mr, testZoneId, "10", 3)
	seedNodeMembers(mr, testZoneId, "20", 4)
	require.NoError(t, UpdatePlayerLocation(context.Background(), sc, playerID, oldScene, "10", testZoneId))
	adoptSceneMember(mr, oldScene, playerID)
	adoptNodeMember(mr, testZoneId, "10", playerID)
	writeHandoffMarker(t, sc, playerID, 1)
	withReachableSceneNode(t, sc, "10", "20")

	resp, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, SceneId: targetID, ZoneId: testZoneId,
		GateZoneId: testZoneId, GateId: "1", GateInstanceId: "gate-uuid-test",
	})
	require.NoError(t, err)
	assert.Equal(t, constants.ErrKafkaRoute, resp.ErrorCode)
	assert.Equal(t, uint64(3), resp.OwnerEpochAfterRollback)

	assert.Equal(t, "3", ownerEpochRaw(t, sc, playerID), "epoch 只进不退:既不退回 1,也不停在 2")
	loc, locErr := GetPlayerLocation(context.Background(), sc, playerID)
	require.NoError(t, locErr)
	require.NotNil(t, loc)
	assert.Equal(t, oldScene, loc.SceneId)
	assert.Equal(t, "10", loc.NodeId)
	assert.Equal(t, testZoneId, loc.ZoneId)
	assert.Equal(t, uint64(3), loc.OwnerEpoch)
	assert.Equal(t, "1:1757000000000", loc.RollbackReceipt)
	forwarded, _ := playerRedisGet(sc, ownerepoch.HandoffKey(playerID))
	assert.Equal(t, "3:1757000000000", forwarded)
	assert.Greater(t, mr.TTL(ownerepoch.HandoffKey(playerID)), time.Duration(0), "转写标记必须带 TTL")
	targetCount := sceneCountText(sc, targetID)
	oldCount := sceneCountText(sc, oldScene)
	targetNode := nodeCountText(sc, testZoneId, "20")
	oldNode := nodeCountText(sc, testZoneId, "10")
	assert.Equal(t, "4", targetCount)
	assert.Equal(t, "3", oldCount)
	assert.Equal(t, "4", targetNode)
	assert.Equal(t, "3", oldNode)
}

func TestRollbackPlayerPlacementSkipsWhenEpochAdvancedConcurrently(t *testing.T) {
	sc, _ := newTestSvcCtxWithWorldScenes(t)
	const playerID = uint64(6112)
	placed, err := placePlayerLocation(sc, playerID, 7112, "10", testZoneId, placementGuard{observedEpoch: 0, mint: true})
	require.NoError(t, err)
	require.Equal(t, uint64(1), placed.epoch)
	// 并发请求已把归属推到 2(location 也换了)。
	later, err := placePlayerLocation(sc, playerID, 7212, "20", testZoneId, placementGuard{observedEpoch: 1, mint: true})
	require.NoError(t, err)
	require.Equal(t, uint64(2), later.epoch)

	plan, err := planRouteRollback(nil, "", testZoneId, placed, "", false)
	require.NoError(t, err)
	require.Equal(t, rollbackModeBump, plan.mode)
	// epoch 恰好是 placed+1,但 location 不是回滚后的状态(回滚后应当不存在,现在是后来者的落点):
	// 不能被重放识别误认成「已回滚」。
	restored, echo := rollbackPlayerPlacement(sc, NewEnterSceneLogic(context.Background(), sc).Logger, playerID, placed, plan)
	assert.False(t, restored, "本次写入已被覆盖,回滚必须跳过")
	assert.Zero(t, echo)
	assert.Equal(t, "2", ownerEpochRaw(t, sc, playerID))
	raw, _ := playerRedisGet(sc, getPlayerLocationKey(playerID))
	assert.Equal(t, later.raw, raw)
}

// 凭标记铸造后推路由失败,但回滚之前标记已被消费(模拟目标节点 B 的 A2′ 先执行:核对 epoch == 2、删掉 ≤ 2
// 的标记、建实体)。令牌互斥:回滚必须一个字节都不动(marker_gone),归属留在 B;人数也不回滚 —— 它们正对应
// 仍在 Redis 里的这次落点。应答不回显 epoch。
func TestEnterScene_RouteFailureKeepsPlacementWhenMarkerAlreadyConsumed(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	const (
		playerID = uint64(6230)
		oldScene = uint64(7230)
		targetID = uint64(7330)
	)
	sc.Kafka = &countingKafkaWriter{
		err:     errors.New("broker unavailable"),
		onWrite: func([]kafka.Message) { mr.Del(ownerepoch.HandoffKey(playerID)) },
	}
	sc.Config.KafkaWriteTimeoutSeconds = 1
	seedSceneOnNode(mr, testZoneId, oldScene, "10", "3")
	seedSceneOnNode(mr, testZoneId, targetID, "20", "4")
	require.NoError(t, UpdatePlayerLocation(context.Background(), sc, playerID, oldScene, "10", testZoneId))
	adoptSceneMember(mr, oldScene, playerID)
	writeHandoffMarker(t, sc, playerID, 1)
	withReachableSceneNode(t, sc, "10", "20")
	markerGoneBefore := enterSceneRollbackCount(t, rollbackOutcomeMarkerGone)

	resp, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, SceneId: targetID, ZoneId: testZoneId,
		GateZoneId: testZoneId, GateId: "1", GateInstanceId: "gate-uuid-test",
	})
	require.NoError(t, err)
	assert.Equal(t, constants.ErrKafkaRoute, resp.ErrorCode)
	assert.Zero(t, resp.OwnerEpochAfterRollback, "没回滚:应答不对 epoch 做断言")

	assert.Equal(t, "2", ownerEpochRaw(t, sc, playerID), "归属留在 B,epoch 不动")
	loc, locErr := GetPlayerLocation(context.Background(), sc, playerID)
	require.NoError(t, locErr)
	require.NotNil(t, loc)
	assert.Equal(t, targetID, loc.SceneId)
	assert.Equal(t, "20", loc.NodeId)
	assert.Equal(t, uint64(2), loc.OwnerEpoch)
	assert.Empty(t, loc.RollbackReceipt)
	assert.False(t, mr.Exists(ownerepoch.HandoffKey(playerID)), "回 3 时不得写出转写标记")
	assert.Equal(t, markerGoneBefore+1, enterSceneRollbackCount(t, rollbackOutcomeMarkerGone))
	targetCount := sceneCountText(sc, targetID)
	oldCount := sceneCountText(sc, oldScene)
	assert.Equal(t, "5", targetCount, "落点保留:目标场景的预占不退")
	assert.Equal(t, "2", oldCount, "落点保留:旧场景的扣减不还")
}

// 不凭标记的首次落点铸出 E 后推路由报错,但路由其实已投递,目标节点 B 抢在回滚之前跑完了入场登记(资格原件
// 属于 E,B 随后才认领存档)。回滚必须一个字节都不动(target_registered):epoch 留在 E、location 仍指向 B,
// 目标场景的预占不退 —— 它们正对应 B 手里的这名玩家。以前这里照样 INCR 并删 location,B 成了没有 location
// 的现任,下一次换图 / 重登按首次落点铸新代次,把 B 最后一次提交之后的进度围掉(数据一致性保障地图 §6.2 第 7 条)。
func TestEnterScene_FirstPlacementRouteFailureKeepsPlacementWhenTargetAlreadyRegistered(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	const (
		playerID = uint64(6236)
		targetID = uint64(7336)
	)
	seedSceneOnNode(mr, testZoneId, targetID, "10", "0")
	var routedEpoch uint64
	sc.Kafka = &countingKafkaWriter{
		err: errors.New("write timeout"),
		onWrite: func(msgs []kafka.Message) {
			// B 收到路由、跑完 kRegisterFenceLua:写出路由事件所带那一代的持有资格。
			require.NotEmpty(t, msgs)
			routedEpoch = decodeRoutePlayerEvent(t, msgs[0]).OwnerEpoch
			seedHandoffFenceForTest(t, mr, playerID, holderFenceForTest(routedEpoch, replacedNewInstance, handofffence.HandoffFenceHeld))
		},
	}
	sc.Config.KafkaWriteTimeoutSeconds = 1
	registeredBefore := enterSceneRollbackCount(t, rollbackOutcomeTargetRegistered)

	resp, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, SceneId: targetID, ZoneId: testZoneId,
		GateZoneId: testZoneId, GateId: "1", GateInstanceId: "gate-uuid-test",
	})
	require.NoError(t, err)
	assert.Equal(t, constants.ErrKafkaRoute, resp.ErrorCode)
	assert.Zero(t, resp.OwnerEpochAfterRollback, "没回滚:应答不对 epoch 做断言")
	require.NotZero(t, routedEpoch, "路由事件必须带铸出的代次")

	assert.Equal(t, fmt.Sprint(routedEpoch), ownerEpochRaw(t, sc, playerID), "epoch 留在 B 登记的那一代")
	loc, locErr := GetPlayerLocation(context.Background(), sc, playerID)
	require.NoError(t, locErr)
	require.NotNil(t, loc, "location 不删:B 是有 location 的现任")
	assert.Equal(t, targetID, loc.SceneId)
	assert.Equal(t, "10", loc.NodeId)
	assert.Equal(t, routedEpoch, loc.OwnerEpoch)
	assert.Equal(t, registeredBefore+1, enterSceneRollbackCount(t, rollbackOutcomeTargetRegistered))
	assert.Equal(t, "1", sceneCountText(sc, targetID), "落点保留:目标场景的预占不退")
}

// 不凭标记的回滚按交接资格原件判定能不能回滚:原件缺失或属于更早的代次 = 没有任何进程在铸出值下登记过,照常回滚;
// 属于铸出值(持有 / 登记已撤销都算)= 目标节点登记过,不回滚;比铸出值新或写坏了 = 协议写者写不出的形态,
// 不当证据,一个字节都不写(fence_not_proof),由告警转人工核对。
func TestRollbackPlayerPlacementJudgesUnmarkedMintByHandoffFence(t *testing.T) {
	log := NewEnterSceneLogic(context.Background(), &svc.ServiceContext{}).Logger
	cases := []struct {
		name         string
		fence        func(minted uint64) string // 返回 "" = 不写原件
		wantRestored bool
		wantOutcome  string
	}{
		{"no_fence_rolls_back", func(uint64) string { return "" }, true, rollbackOutcomeRolledBack},
		{"older_fence_rolls_back", func(minted uint64) string {
			return holderFenceForTest(minted-1, replacedOldInstance, handofffence.HandoffFenceFrozen)
		}, true, rollbackOutcomeRolledBack},
		{"held_at_minted_epoch_keeps_placement", func(minted uint64) string {
			return holderFenceForTest(minted, replacedNewInstance, handofffence.HandoffFenceHeld)
		}, false, rollbackOutcomeTargetRegistered},
		{"revoked_at_minted_epoch_keeps_placement", func(minted uint64) string {
			return holderFenceForTest(minted, replacedNewInstance, handofffence.HandoffFenceRevoked)
		}, false, rollbackOutcomeTargetRegistered},
		{"fence_ahead_is_not_proof", func(minted uint64) string {
			return holderFenceForTest(minted+5, replacedNewInstance, handofffence.HandoffFenceHeld)
		}, false, rollbackOutcomeFenceNotProof},
		{"malformed_fence_is_not_proof", func(uint64) string { return "not-a-fence" }, false, rollbackOutcomeFenceNotProof},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sc, mr := newTestSvcCtxWithWorldScenes(t)
			playerID := uint64(6240 + i)
			require.NoError(t, setPlayerKeyForTest(sc, ownerepoch.OwnerEpochKey(playerID), "4"))
			placed, err := placePlayerLocation(sc, playerID, 7340, "10", testZoneId, placementGuard{observedEpoch: 4, mint: true})
			require.NoError(t, err)
			require.Greater(t, placed.epoch, uint64(4))
			if raw := c.fence(placed.epoch); raw != "" {
				seedHandoffFenceForTest(t, mr, playerID, raw)
			}
			plan, err := planRouteRollback(nil, "", testZoneId, placed, "", false)
			require.NoError(t, err)
			require.Equal(t, rollbackModeBump, plan.mode)
			outcomeBefore := enterSceneRollbackCount(t, c.wantOutcome)

			restored, echo := rollbackPlayerPlacement(sc, log, playerID, placed, plan)
			assert.Equal(t, c.wantRestored, restored)
			assert.Equal(t, outcomeBefore+1, enterSceneRollbackCount(t, c.wantOutcome))
			raw, _ := playerRedisGet(sc, getPlayerLocationKey(playerID))
			if c.wantRestored {
				assert.Equal(t, placed.epoch+1, echo)
				assert.Equal(t, fmt.Sprint(placed.epoch+1), ownerEpochRaw(t, sc, playerID))
				assert.Empty(t, raw, "本次之前没有 location:回滚 = DEL")
			} else {
				assert.Zero(t, echo, "没回滚就不回显")
				assert.Equal(t, fmt.Sprint(placed.epoch), ownerEpochRaw(t, sc, playerID), "没回滚:epoch 不动")
				assert.Equal(t, placed.raw, raw, "没回滚:location 仍是本次落点")
			}
		})
	}
}

// 跨 zone 第一条腿凭标记铸出 2(等待落点)后推重定向失败,但回滚之前源 scene 已撤回标记(退出优先,或源端
// 取证先到)。回滚一个字节都不动:location 仍是 zone 2 的等待落点、epoch 2;旧场景人数不还;应答不回显。
func TestEnterScene_CrossZoneRedirectFailureAfterMarkerWithdrawnKeepsAwaitingPlacement(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	const (
		playerID = uint64(6231)
		oldScene = uint64(7231)
	)
	sc.Kafka = &countingKafkaWriter{
		err:     errors.New("broker unavailable"),
		onWrite: func([]kafka.Message) { mr.Del(ownerepoch.HandoffKey(playerID)) },
	}
	sc.Config.KafkaWriteTimeoutSeconds = 1
	seedSceneOnNode(mr, 1, oldScene, "10", "3")
	require.NoError(t, UpdatePlayerLocation(context.Background(), sc, playerID, oldScene, "10", 1))
	adoptSceneMember(mr, oldScene, playerID)
	writeHandoffMarker(t, sc, playerID, 1)
	seedDefaultWorldChannel(t, mr, 2)
	markerGoneBefore := enterSceneRollbackCount(t, rollbackOutcomeMarkerGone)

	logic := NewEnterSceneLogic(context.Background(), sc)
	logic.assignGateForZone = func(context.Context, *svc.ServiceContext, uint32, uint64) (*scene_manager.RedirectToGateInfo, error) {
		return &scene_manager.RedirectToGateInfo{TargetGateIp: "10.2.0.8", TargetGatePort: 7001}, nil
	}
	resp, err := logic.EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, ZoneId: 2,
		GateZoneId: 1, GateId: "1", GateInstanceId: "gate-uuid-test",
	})
	require.NoError(t, err)
	assert.Equal(t, constants.ErrKafkaRoute, resp.ErrorCode)
	assert.Nil(t, resp.Redirect)
	assert.Zero(t, resp.OwnerEpochAfterRollback)

	assert.Equal(t, "2", ownerEpochRaw(t, sc, playerID))
	loc, locErr := GetPlayerLocation(context.Background(), sc, playerID)
	require.NoError(t, locErr)
	require.NotNil(t, loc)
	assert.Equal(t, uint32(2), loc.ZoneId)
	assert.Equal(t, "", loc.NodeId, "仍是目标 zone 的等待落点")
	assert.Equal(t, uint64(2), loc.OwnerEpoch)
	assert.False(t, mr.Exists(ownerepoch.HandoffKey(playerID)))
	assert.Equal(t, markerGoneBefore+1, enterSceneRollbackCount(t, rollbackOutcomeMarkerGone))
	oldCount := sceneCountText(sc, oldScene)
	assert.Equal(t, "2", oldCount, "没回滚:旧场景人数不还")
}

// 第二条腿(消费等待落点,不凭标记)铸出 3 后推路由失败:epoch 前进到 4;恢复出的仍是等待落点(node 为空、
// 记新 epoch、没有回执),UpdateTime / PendingSceneConfId 原样保留,票据有效期的判断不变;不凭标记就不写标记。
func TestEnterScene_SecondLegRouteFailureBumpsEpochAndStaysAwaiting(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	sc.Config.ZoneId = 2 // 第二条腿来自 zone 2 的 gate,只会到 zone 2 的 scene_manager(control-plane-zone-scoping §3.3)
	sc.Kafka = &countingKafkaWriter{err: errors.New("broker unavailable")}
	sc.Config.KafkaWriteTimeoutSeconds = 1

	const (
		playerID = uint64(6232)
		targetID = uint64(7332)
	)
	// zone 2 有活节点:等待落点不会被当成「已下线 zone 的陈旧位置」过滤掉。
	seedSceneOnNode(mr, 2, targetID, "10", "0")
	awaiting := &scene_manager.PlayerLocation{
		ZoneId: 2, OwnerEpoch: 2, UpdateTime: uint64(time.Now().Add(-10 * time.Second).Unix()), PendingSceneConfId: 3302,
	}
	awaitingRaw, err := gproto.Marshal(awaiting)
	require.NoError(t, err)
	require.NoError(t, setPlayerKeyForTest(sc, getPlayerLocationKey(playerID), string(awaitingRaw)))
	require.NoError(t, setPlayerKeyForTest(sc, ownerepoch.OwnerEpochKey(playerID), "2"))

	resp, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, SceneId: targetID, ZoneId: 2,
		GateZoneId: 2, GateId: "1", GateInstanceId: "gate-uuid-test",
	})
	require.NoError(t, err)
	assert.Equal(t, constants.ErrKafkaRoute, resp.ErrorCode)
	assert.Equal(t, uint64(4), resp.OwnerEpochAfterRollback)

	assert.Equal(t, "4", ownerEpochRaw(t, sc, playerID), "铸出 3 → 回滚再进一格到 4")
	loc, locErr := GetPlayerLocation(context.Background(), sc, playerID)
	require.NoError(t, locErr)
	require.NotNil(t, loc)
	assert.Equal(t, "", loc.NodeId, "仍是等待落点")
	assert.Equal(t, uint64(0), loc.SceneId)
	assert.Equal(t, uint32(2), loc.ZoneId)
	assert.Equal(t, uint64(4), loc.OwnerEpoch)
	assert.Empty(t, loc.RollbackReceipt, "不凭标记的铸造没有回执")
	assert.Equal(t, awaiting.UpdateTime, loc.UpdateTime)
	assert.Equal(t, awaiting.PendingSceneConfId, loc.PendingSceneConfId)
	now := time.Now()
	assert.Equal(t, awaitingPlacementExpired(awaiting, now), awaitingPlacementExpired(loc, now), "票据有效期判断不受回滚影响")
	assert.False(t, mr.Exists(ownerepoch.HandoffKey(playerID)), "不凭标记:不写转写标记")
	count := sceneCountText(sc, targetID)
	assert.Equal(t, "0", count, "目标场景的预占退回")
}

// 伤害 2 回归:首次落点铸出 1 后路由失败,回滚把 epoch 推到 2(location 删除);换正常 writer 再进一次,铸出的
// 是 3,而不是把 1 再铸一次。owner_epoch 键先后取过的值(两次路由事件 + 回滚后的值)严格递增、没有重复。
func TestEnterScene_NoEpochValueMintedTwiceAcrossRollback(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	const (
		playerID = uint64(6233)
		targetID = uint64(7333)
	)
	seedSceneOnNode(mr, testZoneId, targetID, "10", "0")
	request := func() *scene_manager.EnterSceneRequest {
		return &scene_manager.EnterSceneRequest{OwnerRevision: 1,
			PlayerId: playerID, SceneId: targetID, ZoneId: testZoneId,
			GateZoneId: testZoneId, GateId: "1", GateInstanceId: "gate-uuid-test",
		}
	}
	var epochs []uint64
	sc.Kafka = &countingKafkaWriter{
		err: errors.New("broker unavailable"),
		onWrite: func(msgs []kafka.Message) {
			for _, msg := range msgs {
				epochs = append(epochs, decodeRoutePlayerEvent(t, msg).OwnerEpoch)
			}
		},
	}
	sc.Config.KafkaWriteTimeoutSeconds = 1

	failed, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(request())
	require.NoError(t, err)
	require.Equal(t, constants.ErrKafkaRoute, failed.ErrorCode)
	assert.Equal(t, "2", ownerEpochRaw(t, sc, playerID), "回滚再进一格,不回到 0")
	assert.False(t, mr.Exists(getPlayerLocationKey(playerID)), "本次之前没有 location:回滚 = DEL")
	assert.Equal(t, uint64(2), failed.OwnerEpochAfterRollback)
	epochs = append(epochs, failed.OwnerEpochAfterRollback)

	captured := capturingKafkaWriter(sc)
	ok, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(request())
	require.NoError(t, err)
	require.Equal(t, uint32(0), ok.ErrorCode)
	require.Len(t, *captured, 1)
	epochs = append(epochs, decodeRoutePlayerEvent(t, (*captured)[0]).OwnerEpoch)
	assert.Equal(t, "3", ownerEpochRaw(t, sc, playerID))
	loc, locErr := GetPlayerLocation(context.Background(), sc, playerID)
	require.NoError(t, locErr)
	require.NotNil(t, loc)
	assert.Equal(t, uint64(3), loc.OwnerEpoch)

	assert.Equal(t, []uint64{1, 2, 3}, epochs, "路由事件 1 → 回滚 2 → 路由事件 3:严格递增,1 没有被铸第二次")
}

// 凭标记的路由失败回滚之后(epoch 3、转写标记 "3:…" 仍在),源 scene 若落到销毁侧、玩家换节点重进:换手门
// 凭转写标记放行(不再卡 18),照常铸出 4,location 写成新落点,回执随整条重写而消失。
func TestEnterScene_ForwardedMarkerReopensHandoffGateAfterRollback(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	sc.Kafka = &countingKafkaWriter{err: errors.New("broker unavailable")}
	sc.Config.KafkaWriteTimeoutSeconds = 1

	const (
		playerID = uint64(6234)
		oldScene = uint64(7234)
		targetID = uint64(7334)
	)
	seedSceneOnNode(mr, testZoneId, oldScene, "10", "3")
	seedSceneOnNode(mr, testZoneId, targetID, "20", "4")
	require.NoError(t, UpdatePlayerLocation(context.Background(), sc, playerID, oldScene, "10", testZoneId))
	adoptSceneMember(mr, oldScene, playerID)
	writeHandoffMarker(t, sc, playerID, 1)
	withReachableSceneNode(t, sc, "10", "20")
	request := func() *scene_manager.EnterSceneRequest {
		return &scene_manager.EnterSceneRequest{OwnerRevision: 1,
			PlayerId: playerID, SceneId: targetID, ZoneId: testZoneId,
			GateZoneId: testZoneId, GateId: "1", GateInstanceId: "gate-uuid-test",
		}
	}

	failed, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(request())
	require.NoError(t, err)
	require.Equal(t, constants.ErrKafkaRoute, failed.ErrorCode)
	require.Equal(t, "3", ownerEpochRaw(t, sc, playerID))
	forwarded, _ := playerRedisGet(sc, ownerepoch.HandoffKey(playerID))
	require.Equal(t, "3:1757000000000", forwarded)

	captured := capturingKafkaWriter(sc)
	resp, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(request())
	require.NoError(t, err)
	assert.Equal(t, uint32(0), resp.ErrorCode, "转写标记的 epoch 等于观察值:换手门放行,而不是 ErrHandoffPending")
	assert.Equal(t, "4", ownerEpochRaw(t, sc, playerID))
	require.Len(t, *captured, 1)
	assert.Equal(t, uint64(4), decodeRoutePlayerEvent(t, (*captured)[0]).OwnerEpoch)
	loc, locErr := GetPlayerLocation(context.Background(), sc, playerID)
	require.NoError(t, locErr)
	require.NotNil(t, loc)
	assert.Equal(t, targetID, loc.SceneId)
	assert.Equal(t, "20", loc.NodeId)
	assert.Equal(t, uint64(4), loc.OwnerEpoch)
	assert.Empty(t, loc.RollbackReceipt, "新落点整条重写 location,回执随之消失")
}

// 凭标记铸造 1→2、回滚 bump 到 3 并转写标记之后,铸造 EVAL 的原样重发不得被认成「本请求已生效」:epoch 已是
// 观察值 +2,「恰好只前进一格」不成立,回 0,一个字节都不写。
func TestMintEpochLuaReplayAfterBumpedRollbackIsConflict(t *testing.T) {
	sc, _ := newTestSvcCtxWithWorldScenes(t)
	const playerID = uint64(6235)
	mintKeys := []string{ownerepoch.OwnerEpochKey(playerID), getPlayerLocationKey(playerID), ownerepoch.HandoffKey(playerID)}
	rollbackKeys := []string{getPlayerLocationKey(playerID), ownerepoch.OwnerEpochKey(playerID), ownerepoch.HandoffKey(playerID)}
	require.NoError(t, setPlayerKeyForTest(sc, ownerepoch.OwnerEpochKey(playerID), "1"))
	require.NoError(t, setPlayerKeyForTest(sc, getPlayerLocationKey(playerID), "old-bytes"))
	writeHandoffMarker(t, sc, playerID, 1)
	marker, _ := playerRedisGet(sc, ownerepoch.HandoffKey(playerID))

	result, err := playerRedisEval(sc, luaMintEpochAndSetLocation, mintKeys, mintLuaArgs("1", "placed-bytes", marker)...)
	require.NoError(t, err)
	require.Equal(t, "2", fmt.Sprint(result))
	result, err = playerRedisEval(sc, luaRollbackPlayerPlacement, rollbackKeys,
		"placed-bytes", "restored-bytes", "2", "bump", marker, "3:1757000000000", "300")
	require.NoError(t, err)
	require.Equal(t, "-3", fmt.Sprint(result))

	result, err = playerRedisEval(sc, luaMintEpochAndSetLocation, mintKeys, mintLuaArgs("1", "placed-bytes", marker)...)
	require.NoError(t, err)
	assert.Equal(t, "0", fmt.Sprint(result), "铸造重发晚于回滚:不是本请求已生效")
	assert.Equal(t, "3", ownerEpochRaw(t, sc, playerID))
	raw, _ := playerRedisGet(sc, getPlayerLocationKey(playerID))
	assert.Equal(t, "restored-bytes", raw)
	handoff, _ := playerRedisGet(sc, ownerepoch.HandoffKey(playerID))
	assert.Equal(t, "3:1757000000000", handoff)
}

// --- dev 旁路 -----------------------------------------------------------------

// dev 旁路下无标记的跨节点交接**不铸造**:旧节点 ReleasePlayer 的释放存盘必然晚于
// 这里的落点,铸了它就会被 C++ 的 CAS 拒掉(每次跨节点换图确定性回档)。
func TestEnterScene_DevBypassWithoutMarkerDoesNotMintEpoch(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	sc.Config.AllowUnsafeCrossNodeHandoff = true
	captured := capturingKafkaWriter(sc)

	const (
		playerID = uint64(6113)
		oldScene = uint64(7113)
		targetID = uint64(7213)
	)
	seedSceneOnNode(mr, testZoneId, oldScene, "10", "3")
	seedSceneOnNode(mr, testZoneId, targetID, "20", "4")
	require.NoError(t, UpdatePlayerLocation(context.Background(), sc, playerID, oldScene, "10", testZoneId))
	adoptSceneMember(mr, oldScene, playerID)
	// 没有任何 handoff 标记。
	withReachableSceneNode(t, sc, "10", "20")

	resp, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, SceneId: targetID, ZoneId: testZoneId,
		GateZoneId: testZoneId, GateId: "1", GateInstanceId: "gate-uuid-test",
	})
	require.NoError(t, err)
	assert.Equal(t, uint32(0), resp.ErrorCode, "旁路放宽标记要求")
	assert.Equal(t, "1", ownerEpochRaw(t, sc, playerID), "无标记的旁路放行不铸造,旧节点手里的 1 仍然合法")
	loc, _ := GetPlayerLocation(context.Background(), sc, playerID)
	require.NotNil(t, loc)
	assert.Equal(t, "20", loc.NodeId)
	assert.Equal(t, uint64(1), loc.OwnerEpoch)
	require.Len(t, *captured, 1)
	assert.Equal(t, uint64(1), decodeRoutePlayerEvent(t, (*captured)[0]).OwnerEpoch)
}

// 旁路开着、但源确实写了当前代际的标记:照样走安全路径(铸造)。
func TestEnterScene_DevBypassWithCurrentMarkerStillMints(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	sc.Config.AllowUnsafeCrossNodeHandoff = true
	captured := capturingKafkaWriter(sc)

	const (
		playerID = uint64(6114)
		oldScene = uint64(7114)
		targetID = uint64(7214)
	)
	seedSceneOnNode(mr, testZoneId, oldScene, "10", "3")
	seedSceneOnNode(mr, testZoneId, targetID, "20", "4")
	require.NoError(t, UpdatePlayerLocation(context.Background(), sc, playerID, oldScene, "10", testZoneId))
	adoptSceneMember(mr, oldScene, playerID)
	writeHandoffMarker(t, sc, playerID, 1)
	withReachableSceneNode(t, sc, "10", "20")

	resp, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, SceneId: targetID, ZoneId: testZoneId,
		GateZoneId: testZoneId, GateId: "1", GateInstanceId: "gate-uuid-test",
	})
	require.NoError(t, err)
	assert.Equal(t, uint32(0), resp.ErrorCode)
	assert.Equal(t, "2", ownerEpochRaw(t, sc, playerID))
	require.Len(t, *captured, 1)
	assert.Equal(t, uint64(2), decodeRoutePlayerEvent(t, (*captured)[0]).OwnerEpoch)
}

// --- 持有者没换就不铸造 ---------------------------------------------------------

// 同节点换图:持有者没换。铸了,持有节点要等 Kafka → gate → scene 才知道新值,窗口内
// 它的周期 / 退出存盘被 C++ CAS 拒掉,合法持有者被当成废黜销毁(踢人 + 回档)。
func TestEnterScene_SameNodeSceneSwitchDoesNotMintEpoch(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	captured := capturingKafkaWriter(sc)

	const (
		playerID = uint64(6115)
		oldScene = uint64(7115)
		targetID = uint64(7215)
	)
	seedSceneOnNode(mr, testZoneId, oldScene, "10", "3")
	seedSceneOnNode(mr, testZoneId, targetID, "10", "4")
	require.NoError(t, UpdatePlayerLocation(context.Background(), sc, playerID, oldScene, "10", testZoneId))
	adoptSceneMember(mr, oldScene, playerID)
	require.Equal(t, "1", ownerEpochRaw(t, sc, playerID))

	resp, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, SceneId: targetID, ZoneId: testZoneId,
		GateZoneId: testZoneId, GateId: "1", GateInstanceId: "gate-uuid-test",
	})
	require.NoError(t, err)
	assert.Equal(t, uint32(0), resp.ErrorCode, "同节点换图不需要标记")
	assert.Equal(t, "1", ownerEpochRaw(t, sc, playerID), "持有者没换:旧 epoch 的存盘必须继续合法")
	loc, _ := GetPlayerLocation(context.Background(), sc, playerID)
	require.NotNil(t, loc)
	assert.Equal(t, targetID, loc.SceneId)
	assert.Equal(t, uint64(1), loc.OwnerEpoch)
	require.Len(t, *captured, 1)
	assert.Equal(t, uint64(1), decodeRoutePlayerEvent(t, (*captured)[0]).OwnerEpoch)
}

// 同节点换图、但观察到的 epoch 为 0(存量玩家从未铸造过):照样铸造(§12.6.9)。持有节点缓存为 0
// 时存盘不带 guard,不会被新值拒;不铸的话这名玩家一直落回同节点就永远停在 0,帮会 B4c 的资产
// 操作会一直 RETRY。持有者没换:不发 ReleasePlayer,旧场景人数照常扣减。
func TestEnterScene_SameNodeSceneSwitchMintsWhenEpochIsZero(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	captured := capturingKafkaWriter(sc)

	const (
		playerID = uint64(6199)
		oldScene = uint64(7199)
		targetID = uint64(7299)
	)
	seedSceneOnNode(mr, testZoneId, oldScene, "10", "3")
	seedSceneOnNode(mr, testZoneId, targetID, "10", "4")
	// 存量 location:落在节点 10 上、epoch 0,owner_epoch 键从未写过。
	_, err := placePlayerLocation(sc, playerID, oldScene, "10", testZoneId, placementGuard{observedEpoch: 0, mint: false})
	require.NoError(t, err)
	adoptSceneMember(mr, oldScene, playerID)
	require.False(t, mr.Exists(ownerepoch.OwnerEpochKey(playerID)))
	fake := withReachableSceneNode(t, sc, "10")
	releasesBefore := fake.releaseCalls.Load()

	resp, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, SceneId: targetID, ZoneId: testZoneId,
		GateZoneId: testZoneId, GateId: "1", GateInstanceId: "gate-uuid-test",
	})
	require.NoError(t, err)
	assert.Equal(t, uint32(0), resp.ErrorCode, "同节点换图不需要标记")
	assert.Equal(t, "1", ownerEpochRaw(t, sc, playerID), "观察值为 0:同节点也铸造,0 → 1")
	loc, _ := GetPlayerLocation(context.Background(), sc, playerID)
	require.NotNil(t, loc)
	assert.Equal(t, targetID, loc.SceneId)
	assert.Equal(t, "10", loc.NodeId)
	assert.Equal(t, uint64(1), loc.OwnerEpoch, "location 里记铸出的值")
	require.Len(t, *captured, 1)
	assert.Equal(t, uint64(1), decodeRoutePlayerEvent(t, (*captured)[0]).OwnerEpoch, "路由事件带铸出的值,持有节点据此把缓存从 0 抬上来")
	assert.Equal(t, releasesBefore, fake.releaseCalls.Load(), "持有者没换:同节点不得调用 ReleasePlayer")
	oldCount := sceneCountText(sc, oldScene)
	targetCount := sceneCountText(sc, targetID)
	assert.Equal(t, "2", oldCount)
	assert.Equal(t, "5", targetCount)
}

// owner_epoch 键单独丢了(location 还记着 5):持有节点缓存的是 5,不是 0。这时铸出 1 会让它下一次
// 带 guard 的存盘被拒、被当废黜销毁。必须不铸造,并按 location 把键补种回 5;location 继续记 5
// (不能被不铸造的落点抹成 0,否则下一次同节点换图就会被当成存量玩家铸造)。
func TestEnterScene_SameNodeSceneSwitchReseedsLostEpochKeyInsteadOfMinting(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	captured := capturingKafkaWriter(sc)

	const (
		playerID = uint64(6211)
		oldScene = uint64(7611)
		targetID = uint64(7711)
	)
	seedSceneOnNode(mr, testZoneId, oldScene, "10", "3")
	seedSceneOnNode(mr, testZoneId, targetID, "10", "4")
	raw, err := gproto.Marshal(&scene_manager.PlayerLocation{
		SceneId: oldScene, NodeId: "10", ZoneId: testZoneId, OwnerEpoch: 5, UpdateTime: uint64(time.Now().Unix()),
	})
	require.NoError(t, err)
	require.NoError(t, setPlayerKeyForTest(sc, getPlayerLocationKey(playerID), string(raw)))
	require.False(t, mr.Exists(ownerepoch.OwnerEpochKey(playerID)))
	fake := withReachableSceneNode(t, sc, "10")
	releasesBefore := fake.releaseCalls.Load()

	resp, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, SceneId: targetID, ZoneId: testZoneId,
		GateZoneId: testZoneId, GateId: "1", GateInstanceId: "gate-uuid-test",
	})
	require.NoError(t, err)
	assert.Equal(t, uint32(0), resp.ErrorCode)
	assert.Equal(t, "5", ownerEpochRaw(t, sc, playerID), "键按 location 补种回 5,不得铸出 1")
	loc, _ := GetPlayerLocation(context.Background(), sc, playerID)
	require.NotNil(t, loc)
	assert.Equal(t, targetID, loc.SceneId)
	assert.Equal(t, uint64(5), loc.OwnerEpoch, "location 里的 5 不得被抹成 0")
	require.Len(t, *captured, 1)
	assert.Equal(t, uint64(5), decodeRoutePlayerEvent(t, (*captured)[0]).OwnerEpoch)
	assert.Equal(t, releasesBefore, fake.releaseCalls.Load(), "持有者没换:同节点不得调用 ReleasePlayer")
}

// 键存在且值为 "0" 而 location 记着 5:补种 SETNX 不会成功。旧写法会照常走不铸造的 CAS,"0" 比 "0"
// 通过,把 location 里的 5 抹成 0;现在必须回 19、一个字节都不改,并退回目标场景的人数。
func TestEnterScene_SameNodeReseedBlockedByZeroKeyRejectsWithoutErasingLocationEpoch(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	captured := capturingKafkaWriter(sc)

	const (
		playerID = uint64(6213)
		oldScene = uint64(7613)
		targetID = uint64(7713)
	)
	seedSceneOnNode(mr, testZoneId, oldScene, "10", "3")
	seedSceneOnNode(mr, testZoneId, targetID, "10", "4")
	raw, err := gproto.Marshal(&scene_manager.PlayerLocation{
		SceneId: oldScene, NodeId: "10", ZoneId: testZoneId, OwnerEpoch: 5, UpdateTime: uint64(time.Now().Unix()),
	})
	require.NoError(t, err)
	require.NoError(t, setPlayerKeyForTest(sc, getPlayerLocationKey(playerID), string(raw)))
	require.NoError(t, setPlayerKeyForTest(sc, ownerepoch.OwnerEpochKey(playerID), "0"))
	withReachableSceneNode(t, sc, "10")

	resp, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, SceneId: targetID, ZoneId: testZoneId,
		GateZoneId: testZoneId, GateId: "1", GateInstanceId: "gate-uuid-test",
	})
	require.NoError(t, err)
	assert.Equal(t, constants.ErrOwnerEpochConflict, resp.ErrorCode)
	assert.Equal(t, "0", ownerEpochRaw(t, sc, playerID), "不得铸造,也不得改写键")
	after, _ := playerRedisGet(sc, getPlayerLocationKey(playerID))
	assert.Equal(t, string(raw), after, "location 里的 5 不得被抹成 0")
	assert.Empty(t, *captured, "拒绝时不发路由")
	oldCount := sceneCountText(sc, oldScene)
	targetCount := sceneCountText(sc, targetID)
	assert.Equal(t, "3", oldCount)
	assert.Equal(t, "4", targetCount)
}

// 同节点 epoch 0 的铸造路由失败:走 keep,只退 location,epoch 既不退回 "0" 也不再 INCR(§12.6.9(c))。
// 持有者没换,epoch 本来就不需要动;退回 "0" 或再进一格,kafka-go 报错但 broker 其实已投递时,持有节点缓存
// 已是 1,之后带 guard 的存盘都会被拒。keep 不回显、不写标记。
func TestEnterScene_SameNodeZeroEpochMintRouteFailureKeepsMintedEpoch(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	sc.Kafka = &countingKafkaWriter{err: errors.New("broker unavailable")}
	sc.Config.KafkaWriteTimeoutSeconds = 1

	const (
		playerID = uint64(6212)
		oldScene = uint64(7612)
		targetID = uint64(7712)
	)
	seedSceneOnNode(mr, testZoneId, oldScene, "10", "3")
	seedSceneOnNode(mr, testZoneId, targetID, "10", "4")
	_, err := placePlayerLocation(sc, playerID, oldScene, "10", testZoneId, placementGuard{observedEpoch: 0, mint: false})
	require.NoError(t, err)
	adoptSceneMember(mr, oldScene, playerID)
	oldRaw, _ := playerRedisGet(sc, getPlayerLocationKey(playerID))
	withReachableSceneNode(t, sc, "10")

	resp, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, SceneId: targetID, ZoneId: testZoneId,
		GateZoneId: testZoneId, GateId: "1", GateInstanceId: "gate-uuid-test",
	})
	require.NoError(t, err)
	assert.Equal(t, constants.ErrKafkaRoute, resp.ErrorCode)
	assert.Zero(t, resp.OwnerEpochAfterRollback, "keep 回滚不回显")
	assert.Equal(t, "1", ownerEpochRaw(t, sc, playerID), "同节点 epoch 0 的铸造回滚不退 epoch,也不再 INCR")
	restoredRaw, _ := playerRedisGet(sc, getPlayerLocationKey(playerID))
	assert.Equal(t, oldRaw, restoredRaw, "location 照常退回")
	assert.False(t, mr.Exists(ownerepoch.HandoffKey(playerID)), "keep 不写转写标记")
	oldCount := sceneCountText(sc, oldScene)
	targetCount := sceneCountText(sc, targetID)
	assert.Equal(t, "3", oldCount)
	assert.Equal(t, "4", targetCount)
}

// 不铸造的落点同样受 CAS 约束:观察之后 epoch 被并发推进,location 一个字节都不改。
func TestSetLocationIfEpochRejectsStaleObservation(t *testing.T) {
	sc, _ := newTestSvcCtxWithWorldScenes(t)
	const playerID = uint64(6116)
	first, err := placePlayerLocation(sc, playerID, 7116, "10", testZoneId, placementGuard{observedEpoch: 0, mint: true})
	require.NoError(t, err)

	_, err = placePlayerLocation(sc, playerID, 7216, "10", testZoneId, placementGuard{observedEpoch: 0, mint: false})
	require.ErrorIs(t, err, errOwnerEpochConflict, "观察值 0 已过期(当前是 1)")
	raw, _ := playerRedisGet(sc, getPlayerLocationKey(playerID))
	assert.Equal(t, first.raw, raw)

	moved, err := placePlayerLocation(sc, playerID, 7216, "10", testZoneId, placementGuard{observedEpoch: 1, mint: false})
	require.NoError(t, err)
	assert.Equal(t, uint64(1), moved.epoch)
	assert.False(t, moved.minted)
	assert.Equal(t, "1", ownerEpochRaw(t, sc, playerID))
}

// 换手门的预检与落点 CAS 必须锚在同一次观察上:预检通过之后 epoch 被并发 EnterScene
// 推进,本次落点要被拒,而不是读到对方推进后的值再 CAS 成功(两个节点同时被派到)。
func TestPlacePlayerLocationIsAnchoredToObservedEpoch(t *testing.T) {
	sc, _ := newTestSvcCtxWithWorldScenes(t)
	const playerID = uint64(6117)
	_, err := placePlayerLocation(sc, playerID, 7117, "10", testZoneId, placementGuard{observedEpoch: 0, mint: true})
	require.NoError(t, err)

	// 请求 A、B 都在 epoch=1 时通过了预检;B 先落点。
	winner, err := placePlayerLocation(sc, playerID, 7217, "20", testZoneId, placementGuard{observedEpoch: 1, mint: true})
	require.NoError(t, err)
	require.Equal(t, uint64(2), winner.epoch)

	_, err = placePlayerLocation(sc, playerID, 7317, "30", testZoneId, placementGuard{observedEpoch: 1, mint: true})
	require.ErrorIs(t, err, errOwnerEpochConflict, "A 的观察值已过期,不得再铸造 3")
	assert.Equal(t, "2", ownerEpochRaw(t, sc, playerID))
	raw, _ := playerRedisGet(sc, getPlayerLocationKey(playerID))
	assert.Equal(t, winner.raw, raw)
}

// 凭标记放行的落点:标记必须在铸造的同一段 Lua 里原样还在。源 scene 超时后在一段原子脚本里先删掉本族
// 标记、再读 epoch / location 判断自己有没有被放行 —— 这个判断成立的前提就是删除之后不可能再有凭它的铸造。
// (本用例用 DEL 模拟源端删标记,效果相同。)
func TestMintIsRefusedOnceTheSourceWithdrewItsHandoffMarker(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	const playerID = uint64(6124)
	_, err := placePlayerLocation(sc, playerID, 7124, "10", testZoneId, placementGuard{mint: true})
	require.NoError(t, err)
	writeHandoffMarker(t, sc, playerID, 1)
	verdict, err := checkHandoffCommitted(sc, playerID, 1)
	require.NoError(t, err)
	require.True(t, verdict.committed)
	before, _ := playerRedisGet(sc, getPlayerLocationKey(playerID))

	// 预检之后、落点之前,源 scene 撤回了标记。
	mr.Del(ownerepoch.HandoffKey(playerID))
	_, err = placePlayerLocation(sc, playerID, 7224, "20", testZoneId,
		placementGuard{observedEpoch: 1, mint: true, requiredMarker: verdict.marker})
	require.ErrorIs(t, err, errHandoffWithdrawn)
	assert.Equal(t, "1", ownerEpochRaw(t, sc, playerID), "撤回之后不得再铸造")
	after, _ := playerRedisGet(sc, getPlayerLocationKey(playerID))
	assert.Equal(t, before, after)

	// 标记原样还在:正常铸造。
	writeHandoffMarker(t, sc, playerID, 1)
	placed, err := placePlayerLocation(sc, playerID, 7224, "20", testZoneId,
		placementGuard{observedEpoch: 1, mint: true, requiredMarker: verdict.marker})
	require.NoError(t, err)
	assert.Equal(t, uint64(2), placed.epoch)
}

// 跨 zone 传送指定的目标地图:第一条腿记进等待落点,第二条腿(请求不带地图)由 scene_manager 读出来用。
func TestEnterScene_TravelTargetMapIsCarriedByAwaitingPlacement(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	capturingKafkaWriter(sc)

	const (
		playerID = uint64(6126)
		oldScene = uint64(7126)
		confID   = uint64(3326)
	)
	seedSceneOnNode(mr, 1, oldScene, "10", "1")
	require.NoError(t, UpdatePlayerLocation(context.Background(), sc, playerID, oldScene, "10", 1))
	adoptSceneMember(mr, oldScene, playerID)
	writeHandoffMarker(t, sc, playerID, 1)
	// 这张图在目标 zone 开着(频道集合非空):第一条腿的只读地图预检只看这一点,不解析、不预占。
	mr.SAdd(worldChannelsKey(2, confID), "7226")

	logic := NewEnterSceneLogic(context.Background(), sc)
	logic.assignGateForZone = func(context.Context, *svc.ServiceContext, uint32, uint64) (*scene_manager.RedirectToGateInfo, error) {
		return &scene_manager.RedirectToGateInfo{TargetGateIp: "10.2.0.8", TargetGatePort: 7001}, nil
	}
	resp, err := logic.EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, ZoneId: 2, SceneConfId: confID,
		GateZoneId: 1, GateId: "1", GateInstanceId: "gate-uuid-test",
	})
	require.NoError(t, err)
	require.Equal(t, uint32(0), resp.ErrorCode)

	loc, _ := GetPlayerLocation(context.Background(), sc, playerID)
	require.NotNil(t, loc)
	assert.Equal(t, "", loc.NodeId)
	assert.Equal(t, confID, loc.PendingSceneConfId, "目标地图必须随等待落点一起记下")
	assert.Equal(t, "0", sceneCountText(sc, uint64(7226)), "第一条腿的地图预检是只读的,不得预占目标频道人数")

	// 常规落点不得带着 pending 地图(它只属于等待落点)。
	placed, err := placePlayerLocation(sc, playerID, 7226, "20", 2, placementGuard{observedEpoch: 2, mint: true})
	require.NoError(t, err)
	settled := &scene_manager.PlayerLocation{}
	require.NoError(t, gproto.Unmarshal([]byte(placed.raw), settled))
	assert.Equal(t, uint64(0), settled.PendingSceneConfId)
}

// 第一条腿:指定的目标地图在目标 zone 一个世界频道都没有(副本 / 镜像 conf、乱填的 id、只在别的
// zone 开的图)→ 必须在不可回头点之前拒绝,一个字节都不改。源 scene 据此解冻并回 tip(CZ-5)。
// 标记已就绪、gate 也签得出票据:能挡住这次放行的只有地图预检。
func TestEnterScene_TravelToUnopenedMapIsRejectedBeforeReleasingOwnership(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	captured := capturingKafkaWriter(sc)

	const (
		playerID = uint64(6128)
		oldScene = uint64(7128)
		confID   = uint64(9328)
	)
	seedSceneOnNode(mr, 1, oldScene, "10", "3")
	require.NoError(t, UpdatePlayerLocation(context.Background(), sc, playerID, oldScene, "10", 1))
	adoptSceneMember(mr, oldScene, playerID)
	writeHandoffMarker(t, sc, playerID, 1)
	oldRaw, _ := playerRedisGet(sc, getPlayerLocationKey(playerID))

	logic := NewEnterSceneLogic(context.Background(), sc)
	logic.assignGateForZone = func(context.Context, *svc.ServiceContext, uint32, uint64) (*scene_manager.RedirectToGateInfo, error) {
		t.Error("地图预检不过就不该去签目标 zone 的票据")
		return nil, errors.New("unexpected redirect")
	}
	resp, err := logic.EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, ZoneId: 2, SceneConfId: confID,
		GateZoneId: 1, GateId: "1", GateInstanceId: "gate-uuid-test",
	})
	require.NoError(t, err)
	assert.Equal(t, constants.ErrNoAvailableNode, resp.ErrorCode)
	assert.Nil(t, resp.Redirect)

	// 源 scene 仍持有玩家:它缓存的 epoch(1)、location、旧场景人数都必须原样。
	assert.Equal(t, "1", ownerEpochRaw(t, sc, playerID))
	raw, _ := playerRedisGet(sc, getPlayerLocationKey(playerID))
	assert.Equal(t, oldRaw, raw, "被拒的传送不得留下等待落点")
	oldCount := sceneCountText(sc, oldScene)
	assert.Equal(t, "3", oldCount)
	assert.Empty(t, *captured, "被拒的传送不得发出 RedirectToGateEvent")
}

// 第一条腿:请求没指定地图(scene_conf_id = 0 = 由目标 zone 挑默认大世界),而目标 zone 的默认大世界
// 一个频道都没有,或者根本没配默认大世界(World 表为空)→ 同样在不可回头点之前拒绝,一个字节都不改。
// 第二条腿对 conf=0 只找默认大世界、不回落,放行就是让源实体销毁后落不了地。
// 标记已就绪、gate 也签得出票据:能挡住这次放行的只有地图预检。
func TestEnterScene_TravelWithoutMapRejectedWhenTargetDefaultWorldUnavailable(t *testing.T) {
	cases := []struct {
		name     string
		worldIDs []uint64 // World 表覆盖值;空切片 = 没配默认大世界
		playerID uint64
		oldScene uint64
	}{
		// 默认大世界配了,但只在 zone 1 开着频道:按「目标 zone」查,不能被源 zone 的频道糊弄过去。
		{name: "default_world_has_no_channel_in_target_zone", worldIDs: []uint64{defaultWorldTestConf}, playerID: 6160, oldScene: 7160},
		{name: "default_world_unconfigured", worldIDs: []uint64{}, playerID: 6161, oldScene: 7161},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sc, mr := newTestSvcCtxWithWorldScenes(t)
			captured := capturingKafkaWriter(sc)
			t.Cleanup(SetWorldConfIdsForTest(tc.worldIDs))
			mr.SAdd(worldChannelsKey(1, defaultWorldTestConf), "7300")

			seedSceneOnNode(mr, 1, tc.oldScene, "10", "3")
			require.NoError(t, UpdatePlayerLocation(context.Background(), sc, tc.playerID, tc.oldScene, "10", 1))
			adoptSceneMember(mr, tc.oldScene, tc.playerID)
			writeHandoffMarker(t, sc, tc.playerID, 1)
			oldRaw, _ := playerRedisGet(sc, getPlayerLocationKey(tc.playerID))
			markerRaw, _ := playerRedisGet(sc, ownerepoch.HandoffKey(tc.playerID))
			before := enterSceneRejectedCount(t, 2, rejectReasonTravelMapUnavailable)

			logic := NewEnterSceneLogic(context.Background(), sc)
			logic.assignGateForZone = func(context.Context, *svc.ServiceContext, uint32, uint64) (*scene_manager.RedirectToGateInfo, error) {
				t.Error("地图预检不过就不该去签目标 zone 的票据")
				return nil, errors.New("unexpected redirect")
			}
			resp, err := logic.EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
				PlayerId: tc.playerID, ZoneId: 2, SceneConfId: 0,
				GateZoneId: 1, GateId: "1", GateInstanceId: "gate-uuid-test", RequestId: "travel-no-default-world",
			})
			require.NoError(t, err)
			assert.Equal(t, constants.ErrNoAvailableNode, resp.ErrorCode)
			assert.Nil(t, resp.Redirect)
			assert.Equal(t, before+1, enterSceneRejectedCount(t, 2, rejectReasonTravelMapUnavailable),
				"沿用 travel_map_unavailable,告警 SceneManagerZoneTravelMapUnavailable 才看得见")

			// 源 scene 仍持有玩家并将据此解冻:epoch(1)、location、标记、旧场景人数都必须原样。
			assert.Equal(t, "1", ownerEpochRaw(t, sc, tc.playerID), "被拒的传送不得铸造 epoch")
			raw, _ := playerRedisGet(sc, getPlayerLocationKey(tc.playerID))
			assert.Equal(t, oldRaw, raw, "被拒的传送不得留下等待落点")
			markerAfter, _ := playerRedisGet(sc, ownerepoch.HandoffKey(tc.playerID))
			assert.Equal(t, markerRaw, markerAfter)
			oldCount := sceneCountText(sc, tc.oldScene)
			assert.Equal(t, "3", oldCount)
			assert.Empty(t, *captured, "被拒的传送不得发出 RedirectToGateEvent")
			exists, existsErr := playerRedisExists(sc, redisslot.EnterSceneDedupKey(tc.playerID, "travel-no-default-world"))
			require.NoError(t, existsErr)
			assert.False(t, exists, "拒绝必须释放 request_id 占位")
		})
	}
}

// 第一条腿:请求没指定地图,目标 zone 的默认大世界开着 → 照常放行到等待落点。预检只读:不预占频道
// 人数,也不把解析出的默认 conf 写进等待落点(pending 仍为 0,第二条腿按同一口径自己解析)。
func TestEnterScene_TravelWithoutMapReleasesWhenTargetDefaultWorldIsOpen(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	captured := capturingKafkaWriter(sc)

	const (
		playerID = uint64(6162)
		oldScene = uint64(7162)
	)
	seedSceneOnNode(mr, 1, oldScene, "10", "3")
	require.NoError(t, UpdatePlayerLocation(context.Background(), sc, playerID, oldScene, "10", 1))
	adoptSceneMember(mr, oldScene, playerID)
	writeHandoffMarker(t, sc, playerID, 1)
	seedDefaultWorldChannel(t, mr, 2)
	before := enterSceneRejectedCount(t, 2, rejectReasonTravelMapUnavailable)

	logic := NewEnterSceneLogic(context.Background(), sc)
	logic.assignGateForZone = func(context.Context, *svc.ServiceContext, uint32, uint64) (*scene_manager.RedirectToGateInfo, error) {
		return &scene_manager.RedirectToGateInfo{TargetGateIp: "10.2.0.8", TargetGatePort: 7001}, nil
	}
	resp, err := logic.EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, ZoneId: 2, SceneConfId: 0,
		GateZoneId: 1, GateId: "1", GateInstanceId: "gate-uuid-test",
	})
	require.NoError(t, err)
	require.Equal(t, uint32(0), resp.ErrorCode)
	require.NotNil(t, resp.Redirect)
	assert.Equal(t, before, enterSceneRejectedCount(t, 2, rejectReasonTravelMapUnavailable))

	assert.Equal(t, "2", ownerEpochRaw(t, sc, playerID))
	loc, _ := GetPlayerLocation(context.Background(), sc, playerID)
	require.NotNil(t, loc)
	assert.Equal(t, uint32(2), loc.ZoneId)
	assert.Equal(t, "", loc.NodeId)
	assert.Equal(t, uint64(0), loc.PendingSceneConfId, "没指定地图:等待落点不记 pending,由第二条腿按默认大世界口径解析")
	reservedCount := sceneCountText(sc, uint64(7300))
	assert.Equal(t, "0", reservedCount, "地图预检是只读的,不得预占默认大世界频道人数")
	require.Len(t, *captured, 1, "RedirectToGateEvent 推给当前 Gate")
}

// 第二条腿:等待落点里记的目标地图在本 zone 解析不出来(两条腿之间频道被回收,或第一条腿的预检
// 因 Redis 抖动放过了)→ 回落默认大世界,人必须能落地。走到这一步的玩家已被源 scene 销毁,没有
// 「原地」可回;硬拒的话这条等待落点在票据有效期内会让他每一次登录都读到同一个 pending 值再失败一次。
func TestEnterScene_TravelSecondLegFallsBackToDefaultWorldWhenPendingMapIsUnavailable(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	sc.Config.ZoneId = 2 // 第二条腿来自 zone 2 的 gate,只会到 zone 2 的 scene_manager(control-plane-zone-scoping §3.3)
	captured := capturingKafkaWriter(sc)

	const (
		playerID    = uint64(6127)
		defaultConf = uint64(3327)
		missingConf = uint64(9327)
		defaultID   = uint64(7127)
	)
	// 默认大世界 = World 表第一行;单测里 World 表是空的,用覆盖值顶上。
	t.Cleanup(SetWorldConfIdsForTest([]uint64{defaultConf}))
	mr.SAdd(worldChannelsKey(2, defaultConf), fmt.Sprintf("%d", defaultID))
	seedSceneOnNode(mr, 2, defaultID, "10", "0")
	seedNodeMembers(mr, 2, "10", 0)
	// 第一条腿留下的等待落点:zone 2、无节点、epoch 1,目标地图 missingConf 在 zone 2 没有任何频道。
	placed, err := placePlayerLocation(sc, playerID, 0, "", 2,
		placementGuard{observedEpoch: 0, mint: true, pendingSceneConfID: missingConf})
	require.NoError(t, err)
	require.Equal(t, uint64(1), placed.epoch)

	// 目标 zone 的 login 发来的第二条腿:不带场景、不带地图。
	resp, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, ZoneId: 2,
		GateZoneId: 2, GateId: "1", GateInstanceId: "gate-uuid-test",
	})
	require.NoError(t, err)
	require.Equal(t, uint32(0), resp.ErrorCode, "pending 地图不可用不能把人挡在目标 zone 门外")

	loc, _ := GetPlayerLocation(context.Background(), sc, playerID)
	require.NotNil(t, loc)
	assert.Equal(t, defaultID, loc.SceneId, "回落到默认大世界的频道")
	assert.Equal(t, "10", loc.NodeId)
	assert.Equal(t, uint64(0), loc.PendingSceneConfId, "落点之后 pending 地图清零,不再牵引后续登录")
	assert.Equal(t, "2", ownerEpochRaw(t, sc, playerID), "落点照常铸造下一代")
	require.Len(t, *captured, 1)
	assert.Equal(t, uint64(2), decodeRoutePlayerEvent(t, (*captured)[0]).OwnerEpoch)
	count := sceneCountText(sc, defaultID)
	assert.Equal(t, "1", count)
}

// 请求自己指定的地图解析失败仍然硬拒:回落只属于「等待落点里记下的地图」。指定地图的请求,其发起方
// (源 scene / 客户端)还持有玩家、能把失败告诉他;悄悄把人送进另一张图才是错的。
func TestEnterScene_ExplicitMapIsNotSubjectToPendingMapFallback(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	sc.Config.ZoneId = 2 // 第二条腿来自 zone 2 的 gate,只会到 zone 2 的 scene_manager(control-plane-zone-scoping §3.3)
	capturingKafkaWriter(sc)

	const (
		playerID    = uint64(6129)
		defaultConf = uint64(3329)
		missingConf = uint64(9329)
		defaultID   = uint64(7129)
	)
	t.Cleanup(SetWorldConfIdsForTest([]uint64{defaultConf}))
	mr.SAdd(worldChannelsKey(2, defaultConf), fmt.Sprintf("%d", defaultID))
	seedSceneOnNode(mr, 2, defaultID, "10", "0")
	seedNodeMembers(mr, 2, "10", 0)
	_, err := placePlayerLocation(sc, playerID, 0, "", 2,
		placementGuard{observedEpoch: 0, mint: true, pendingSceneConfID: defaultConf})
	require.NoError(t, err)

	resp, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, ZoneId: 2, SceneConfId: missingConf,
		GateZoneId: 2, GateId: "1", GateInstanceId: "gate-uuid-test",
	})
	require.NoError(t, err)
	assert.Equal(t, constants.ErrNoAvailableNode, resp.ErrorCode)
	count := sceneCountText(sc, defaultID)
	assert.Equal(t, "0", count, "硬拒的请求不得占用默认大世界的人数")
	assert.Equal(t, "1", ownerEpochRaw(t, sc, playerID), "硬拒不改归属")
}

// EnterScene 的每一条返回路径都要回显 player_id(scene 节点的异步应答回调靠它对回玩家)。
func TestEnterScene_ResponseEchoesPlayerID(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	capturingKafkaWriter(sc)
	const (
		playerID = uint64(6125)
		targetID = uint64(7125)
	)
	seedSceneOnNode(mr, testZoneId, targetID, "10", "0")

	ok, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, SceneId: targetID, ZoneId: testZoneId,
		GateZoneId: testZoneId, GateId: "1", GateInstanceId: "gate-uuid-test",
	})
	require.NoError(t, err)
	require.Equal(t, uint32(0), ok.ErrorCode)
	assert.Equal(t, playerID, ok.PlayerId)

	rejected, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, SceneId: targetID, ZoneId: testZoneId,
		GateZoneId: testZoneId, GateId: "not-a-number", GateInstanceId: "gate-uuid-test",
	})
	require.NoError(t, err)
	require.NotEqual(t, uint32(0), rejected.ErrorCode)
	assert.Equal(t, playerID, rejected.PlayerId, "失败应答同样要能对回玩家")
}

// correlation_id 与 player_id 同在最外层 defer 回显,每条返回路径(含去重的提前返回与跨 zone
// 重定向)都要带回本次请求的号:scene 节点只凭它判断"这是不是我这一次发送的应答",
// 某条路径漏回显 = 那条路径的应答在新 scene 上退回按 player_id 对号(reply_uncorrelated 非 0)。
// 每条路径用不同的号,防止串用上一条的值也能蒙混过关。
func TestEnterScene_ResponseEchoesCorrelationID(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	capturingKafkaWriter(sc)
	ctx := context.Background()
	const (
		playerID       = uint64(6130)
		targetID       = uint64(7130)
		redirectPlayer = uint64(6131)
		remoteID       = uint64(7131)
		remoteConf     = uint64(3331)
	)
	seedSceneOnNode(mr, testZoneId, targetID, "10", "0")

	// 成功落点。
	ok, err := NewEnterSceneLogic(ctx, sc).EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, SceneId: targetID, ZoneId: testZoneId,
		GateZoneId: testZoneId, GateId: "1", GateInstanceId: "gate-uuid-test", CorrelationId: 7001,
	})
	require.NoError(t, err)
	require.Equal(t, uint32(0), ok.ErrorCode)
	assert.Equal(t, uint64(7001), ok.CorrelationId)
	assert.Equal(t, playerID, ok.PlayerId)

	// GateId 非法的提前拒绝。
	rejected, err := NewEnterSceneLogic(ctx, sc).EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, SceneId: targetID, ZoneId: testZoneId,
		GateZoneId: testZoneId, GateId: "not-a-number", GateInstanceId: "gate-uuid-test", CorrelationId: 7002,
	})
	require.NoError(t, err)
	require.NotEqual(t, uint32(0), rejected.ErrorCode)
	assert.Equal(t, uint64(7002), rejected.CorrelationId)
	assert.Equal(t, playerID, rejected.PlayerId)

	// 去重:同指纹 pending → 执行中。
	pendingReq := &scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, SceneId: targetID, ZoneId: testZoneId, RequestId: "corr-echo-pending",
	}
	fingerprint, err := enterSceneRequestFingerprint(pendingReq)
	require.NoError(t, err)
	pendingKey := redisslot.EnterSceneDedupKey(playerID, pendingReq.RequestId)
	mr.Set(pendingKey, "pending:"+fingerprint+":first-owner")
	mr.SetTTL(pendingKey, time.Minute)
	pendingReq.CorrelationId = 7003
	inProgress, err := NewEnterSceneLogic(ctx, sc).EnterScene(pendingReq)
	require.NoError(t, err)
	require.Equal(t, constants.ErrEnterSceneInProgress, inProgress.ErrorCode)
	assert.Equal(t, uint64(7003), inProgress.CorrelationId)
	assert.Equal(t, playerID, inProgress.PlayerId)

	// 去重:不同指纹 pending → 冲突。
	conflictReq := &scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, SceneId: targetID, ZoneId: testZoneId, RequestId: "corr-echo-conflict",
		CorrelationId: 7004,
	}
	conflictKey := redisslot.EnterSceneDedupKey(playerID, conflictReq.RequestId)
	mr.Set(conflictKey, "pending:some-other-fingerprint:other-owner")
	mr.SetTTL(conflictKey, time.Minute)
	conflict, err := NewEnterSceneLogic(ctx, sc).EnterScene(conflictReq)
	require.NoError(t, err)
	require.Equal(t, constants.ErrEnterSceneIdempotencyConflict, conflict.ErrorCode)
	assert.Equal(t, uint64(7004), conflict.CorrelationId)
	assert.Equal(t, playerID, conflict.PlayerId)

	// 跨 zone 重定向(另一名没有位置记录的玩家,只送连接)。
	mr.SAdd(worldChannelsKey(2, remoteConf), fmt.Sprintf("%d", remoteID))
	seedSceneOnNode(mr, 2, remoteID, "20", "2")
	seedNodeMembers(mr, 2, "20", 2)
	redirectLogic := NewEnterSceneLogic(ctx, sc)
	redirectLogic.assignGateForZone = func(context.Context, *svc.ServiceContext, uint32, uint64) (*scene_manager.RedirectToGateInfo, error) {
		return &scene_manager.RedirectToGateInfo{TargetGateIp: "10.2.0.8", TargetGatePort: 7001}, nil
	}
	redirected, err := redirectLogic.EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: redirectPlayer, SceneConfId: remoteConf, ZoneId: 2, GateZoneId: testZoneId,
		CorrelationId: 7005,
	})
	require.NoError(t, err)
	require.Equal(t, uint32(0), redirected.ErrorCode)
	require.NotNil(t, redirected.Redirect)
	assert.Equal(t, uint64(7005), redirected.CorrelationId)
	assert.Equal(t, redirectPlayer, redirected.PlayerId)
}

// 不铸造的落点回滚:只退 location,epoch 键不动(键不存在时也不能凭空写出 "0")。
func TestRollbackUnmintedPlacementLeavesEpochUntouched(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	const playerID = uint64(6118)
	log := NewEnterSceneLogic(context.Background(), sc).Logger

	placed, err := placePlayerLocation(sc, playerID, 7118, "10", testZoneId, placementGuard{observedEpoch: 0, mint: false})
	require.NoError(t, err)
	plan, err := planRouteRollback(nil, "", testZoneId, placed, "", false)
	require.NoError(t, err)
	require.Equal(t, rollbackModeKeep, plan.mode)
	restored, echo := rollbackPlayerPlacement(sc, log, playerID, placed, plan)
	require.True(t, restored)
	assert.Zero(t, echo, "keep 不回显")
	assert.False(t, mr.Exists(getPlayerLocationKey(playerID)))
	assert.False(t, mr.Exists(ownerepoch.OwnerEpochKey(playerID)), "从未铸造过的 epoch 键不能被回滚写出来")
	assert.False(t, mr.Exists(ownerepoch.HandoffKey(playerID)))
}

// --- 跨 zone 重定向:只送连接 vs 真正离开 ----------------------------------------

// 访客掉线后从别区 gate 登录:目标 zone 就是玩家所在 zone,重定向只送连接,归属不动、
// 不要求标记(持有节点没在交接,永远写不出标记)。
func TestEnterScene_CrossZoneRedirectIntoOwnZoneLeavesOwnershipUntouched(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	capturingKafkaWriter(sc)

	const (
		playerID = uint64(6119)
		sceneID  = uint64(7119)
	)
	seedSceneOnNode(mr, 2, sceneID, "10", "1")
	mr.ZAdd(nodeLoadKey(2), 0, "10")
	require.NoError(t, UpdatePlayerLocation(context.Background(), sc, playerID, sceneID, "10", 2))
	adoptSceneMember(mr, sceneID, playerID)
	before, _ := playerRedisGet(sc, getPlayerLocationKey(playerID))

	logic := NewEnterSceneLogic(context.Background(), sc)
	logic.assignGateForZone = func(_ context.Context, _ *svc.ServiceContext, zone uint32, _ uint64) (*scene_manager.RedirectToGateInfo, error) {
		assert.Equal(t, uint32(2), zone)
		return &scene_manager.RedirectToGateInfo{TargetGateIp: "10.2.0.8", TargetGatePort: 7001}, nil
	}
	resp, err := logic.EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, GateZoneId: 1, GateId: "1", GateInstanceId: "gate-uuid-test",
	})
	require.NoError(t, err)
	assert.Equal(t, uint32(0), resp.ErrorCode, "没有 handoff 标记也必须能被送回自己所在的 zone")
	require.NotNil(t, resp.Redirect)
	after, _ := playerRedisGet(sc, getPlayerLocationKey(playerID))
	assert.Equal(t, before, after, "只送连接:location 不动")
	assert.Equal(t, "1", ownerEpochRaw(t, sc, playerID), "只送连接:不铸造")
}

func TestAwaitingPlacementExpired(t *testing.T) {
	now := time.Unix(1_757_000_000, 0)
	at := func(ageSeconds int64) *scene_manager.PlayerLocation {
		return &scene_manager.PlayerLocation{ZoneId: 2, OwnerEpoch: 1, UpdateTime: uint64(now.Unix() - ageSeconds)}
	}
	assert.False(t, awaitingPlacementExpired(at(0), now))
	assert.False(t, awaitingPlacementExpired(at(redirectTokenTTLSeconds), now), "恰好到期的票据仍然有效")
	assert.True(t, awaitingPlacementExpired(at(redirectTokenTTLSeconds+1), now))
}

// seedAwaitingPlacement 直接摆一条「等待落点」位置(zone 2、无节点、epoch 1),
// UpdateTime 由调用方决定,用来区分票据有效期内 / 过期两种情形。
func seedAwaitingPlacement(t *testing.T, sc *svc.ServiceContext, mr *miniredis.Miniredis, playerID uint64, updatedAt time.Time) {
	t.Helper()
	// zone 2 有活节点:这条位置不会被当成「已下线 zone 的陈旧位置」过滤掉。
	mr.ZAdd(nodeLoadKey(2), 0, "10")
	raw, err := gproto.Marshal(&scene_manager.PlayerLocation{ZoneId: 2, OwnerEpoch: 1, UpdateTime: uint64(updatedAt.Unix())})
	require.NoError(t, err)
	require.NoError(t, setPlayerKeyForTest(sc, getPlayerLocationKey(playerID), string(raw)))
	require.NoError(t, setPlayerKeyForTest(sc, ownerepoch.OwnerEpochKey(playerID), "1"))
}

// GO-5(取代旧 R8「票据有效期内等待落点牵引去向」):没指定去向(ZoneId == 0)的登录遇到**未过期**的
// 等待落点,也不再被牵去目标 zone,而是按 gate zone 落点 —— 传送途中断线等于这次传送作废,回到
// 最后稳定位置;否则第二条腿持续失败时每次从 gate zone 登录都会被送去目标 zone 再失败一次。
// 等待落点没有持有者:不过换手门,照常铸造下一代;归属走真实查询分支(消费等待落点必须查归属)。
func TestEnterScene_FreshAwaitingPlacementWithoutZoneLandsInGateZone(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	captured := capturingKafkaWriter(sc)
	fake := &fakeHomeZoneClient{zone: testZoneId}
	sc.HomeZone = fake

	const (
		playerID    = uint64(6121)
		defaultConf = uint64(3321)
		defaultID   = uint64(7121)
	)
	seedAwaitingPlacement(t, sc, mr, playerID, time.Now())
	// gate zone 开着默认大世界:没指定地图的登录落在这里。
	t.Cleanup(SetWorldConfIdsForTest([]uint64{defaultConf}))
	mr.SAdd(worldChannelsKey(testZoneId, defaultConf), fmt.Sprintf("%d", defaultID))
	seedSceneOnNode(mr, testZoneId, defaultID, "10", "0")
	seedNodeMembers(mr, testZoneId, "10", 0)

	logic := NewEnterSceneLogic(context.Background(), sc)
	logic.assignGateForZone = func(context.Context, *svc.ServiceContext, uint32, uint64) (*scene_manager.RedirectToGateInfo, error) {
		t.Error("等待落点 + ZoneId == 0 不应再触发跨区重定向(R8 已被 GO-5 取代)")
		return nil, errors.New("unexpected redirect")
	}
	resp, err := logic.EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, GateZoneId: testZoneId, GateId: "1", GateInstanceId: "gate-uuid-test",
	})
	require.NoError(t, err)
	assert.Equal(t, uint32(0), resp.ErrorCode)
	assert.Nil(t, resp.Redirect, "按 gate zone 落点,不送去目标 zone")
	assert.Equal(t, 1, fake.calls, "消费等待落点必须真的查归属")
	assert.Equal(t, "2", ownerEpochRaw(t, sc, playerID), "等待落点没有持有者:落点照常铸造下一代")
	loc, _ := GetPlayerLocation(context.Background(), sc, playerID)
	require.NotNil(t, loc)
	assert.Equal(t, testZoneId, loc.ZoneId)
	assert.Equal(t, defaultID, loc.SceneId)
	assert.Equal(t, "10", loc.NodeId)
	assert.Equal(t, uint64(2), loc.OwnerEpoch)
	require.Len(t, *captured, 1)
	event := decodeRoutePlayerEvent(t, (*captured)[0])
	assert.Equal(t, uint64(2), event.OwnerEpoch)
	assert.Equal(t, testZoneId, event.HomeZoneId)
}

// GO-5 新开的「未过期等待落点 + ZoneId == 0 → 在 gate zone 落点」同样是在消费等待落点:未映射时 gate zone
// 证明不了归属,必须拒绝,状态原样(epoch / location / 人数都不动)。把 3b 的策略放宽成「回落 gate zone」
// 的话,这里会成功落点。
func TestEnterScene_FreshAwaitingPlacementWithoutZoneRejectsUnmappedHomeZone(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	captured := capturingKafkaWriter(sc)
	fake := &fakeHomeZoneClient{err: status.Error(codes.NotFound, "error_code=2: no home zone mapping for player 6213")}
	sc.HomeZone = fake

	const (
		playerID    = uint64(6213)
		defaultConf = uint64(3313)
		defaultID   = uint64(7613)
	)
	seedAwaitingPlacement(t, sc, mr, playerID, time.Now())
	awaitingRaw, _ := playerRedisGet(sc, getPlayerLocationKey(playerID))
	t.Cleanup(SetWorldConfIdsForTest([]uint64{defaultConf}))
	mr.SAdd(worldChannelsKey(testZoneId, defaultConf), fmt.Sprintf("%d", defaultID))
	seedSceneOnNode(mr, testZoneId, defaultID, "10", "0")
	seedNodeMembers(mr, testZoneId, "10", 0)

	logic := NewEnterSceneLogic(context.Background(), sc)
	logic.assignGateForZone = func(context.Context, *svc.ServiceContext, uint32, uint64) (*scene_manager.RedirectToGateInfo, error) {
		t.Error("等待落点 + ZoneId == 0 不应再触发跨区重定向(R8 已被 GO-5 取代)")
		return nil, errors.New("unexpected redirect")
	}
	resp, err := logic.EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, GateZoneId: testZoneId, GateId: "1", GateInstanceId: "gate-uuid-test",
	})
	require.NoError(t, err)
	assert.Equal(t, constants.ErrHomeZoneUnavailable, resp.ErrorCode, "消费等待落点时 gate zone 不得当归属")
	assert.Nil(t, resp.Redirect)
	assert.Equal(t, 1, fake.calls)
	assert.Empty(t, *captured)
	assert.Equal(t, "1", ownerEpochRaw(t, sc, playerID))
	raw, _ := playerRedisGet(sc, getPlayerLocationKey(playerID))
	assert.Equal(t, awaitingRaw, raw)
	count := sceneCountText(sc, defaultID)
	nodeCount := nodeCountText(sc, testZoneId, "10")
	assert.Equal(t, "0", count, "预占人数必须成对退回")
	assert.Equal(t, "0", nodeCount)
}

// GO-5 的常见路径不变:location 就落在 gate zone 的具体节点上时,ZoneId == 0(login 在断线租约内的
// ShortReconnect / ReplaceLogin)与 ZoneId == GateZoneId 的行为必须完全相同 —— 这里是同落点重连:
// 不铸造、不改 location、原样下发当前 epoch、人数不重复计。
// 注意:这条是回归护栏,不是 GO-5 的判别用例 —— 这种输入在 GO-5 之前同样跟随 location 的 zone,改动前后
// 都会通过。GO-5 新增的「跟随要求 node_id 非空」由 FreshAwaitingPlacementWithoutZone* 两条守住;
// 「location 在别 zone 的具体节点 + ZoneId == 0 → 只送连接」由 CrossZoneRedirectIntoOwnZoneLeavesOwnershipUntouched 守住。
func TestEnterScene_ZeroZoneOverLocationInGateZoneBehavesLikeExplicitGateZone(t *testing.T) {
	const (
		playerID    = uint64(6205)
		defaultConf = uint64(3306)
		defaultID   = uint64(7305)
	)
	type outcome struct {
		errorCode   uint32
		redirected  bool
		epochRaw    string
		locRaw      string
		routeScene  uint64
		routeNode   uint32
		routeEpoch  uint64
		routeHome   uint32
		sceneCount  string
		homeQueries int
	}
	run := func(t *testing.T, zoneID uint32) outcome {
		t.Helper()
		sc, mr := newTestSvcCtxWithWorldScenes(t)
		captured := capturingKafkaWriter(sc)
		fake := &fakeHomeZoneClient{zone: testZoneId}
		sc.HomeZone = fake
		t.Cleanup(SetWorldConfIdsForTest([]uint64{defaultConf}))
		mr.SAdd(worldChannelsKey(testZoneId, defaultConf), fmt.Sprintf("%d", defaultID))
		seedSceneOnNode(mr, testZoneId, defaultID, "10", "1")
		seedNodeMembers(mr, testZoneId, "10", 1)
		require.NoError(t, UpdatePlayerLocation(context.Background(), sc, playerID, defaultID, "10", testZoneId))
		adoptSceneMember(mr, defaultID, playerID)
		adoptNodeMember(mr, testZoneId, "10", playerID)

		logic := NewEnterSceneLogic(context.Background(), sc)
		logic.assignGateForZone = func(context.Context, *svc.ServiceContext, uint32, uint64) (*scene_manager.RedirectToGateInfo, error) {
			t.Error("location 就在 gate zone:不应触发跨区重定向")
			return nil, errors.New("unexpected redirect")
		}
		resp, err := logic.EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
			PlayerId: playerID, ZoneId: zoneID,
			GateZoneId: testZoneId, GateId: "1", GateInstanceId: "gate-uuid-test",
		})
		require.NoError(t, err)
		require.Len(t, *captured, 1)
		event := decodeRoutePlayerEvent(t, (*captured)[0])
		locRaw, _ := playerRedisGet(sc, getPlayerLocationKey(playerID))
		count := sceneCountText(sc, defaultID)
		return outcome{
			errorCode:   resp.ErrorCode,
			redirected:  resp.Redirect != nil,
			epochRaw:    ownerEpochRaw(t, sc, playerID),
			locRaw:      locRaw,
			routeScene:  event.SceneId,
			routeNode:   event.TargetNodeId,
			routeEpoch:  event.OwnerEpoch,
			routeHome:   event.HomeZoneId,
			sceneCount:  count,
			homeQueries: fake.calls,
		}
	}

	explicit := run(t, testZoneId)
	zero := run(t, 0)

	assert.Equal(t, uint32(0), explicit.errorCode)
	assert.False(t, explicit.redirected)
	assert.Equal(t, "1", explicit.epochRaw, "同落点重连不铸造")
	assert.Equal(t, defaultID, explicit.routeScene)
	assert.Equal(t, uint32(10), explicit.routeNode)
	assert.Equal(t, uint64(1), explicit.routeEpoch)
	assert.Equal(t, "1", explicit.sceneCount, "重连不重复计人数")
	// location 字节里带秒级 UpdateTime,两次各自由 UpdatePlayerLocation 写入,不逐字节比;
	// 各自「重连前后不变」由同落点分支保证,这里比对解码后的落点。
	decode := func(raw string) *scene_manager.PlayerLocation {
		loc := &scene_manager.PlayerLocation{}
		require.NoError(t, gproto.Unmarshal([]byte(raw), loc))
		loc.UpdateTime = 0
		return loc
	}
	assert.True(t, gproto.Equal(decode(explicit.locRaw), decode(zero.locRaw)), "两种请求留下的落点必须相同")
	explicit.locRaw, zero.locRaw = "", ""
	assert.Equal(t, explicit, zero, "ZoneId == 0 与 ZoneId == GateZoneId 的行为必须完全相同")
}

// 票据过期 = 传送失败:同样的登录不再被牵去目标 zone,按 gate zone 走常规落点(回家)。
// GO-5 之后未过期的等待落点同样不牵引(见上面的 FreshAwaitingPlacementWithoutZoneLandsInGateZone),
// 过期与否对去向已无区别;保留本用例守住「过期记录不牵引」这一半。
// 本用例不摆世界频道,所以常规落点以「无可用节点」收场 —— 要证明的只是它**没有**
// 再去签目标 zone 的票据。
func TestEnterScene_ExpiredAwaitingPlacementNoLongerRedirects(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	capturingKafkaWriter(sc)
	const playerID = uint64(6123)
	seedAwaitingPlacement(t, sc, mr, playerID, time.Now().Add(-(redirectTokenTTLSeconds+60)*time.Second))

	logic := NewEnterSceneLogic(context.Background(), sc)
	logic.assignGateForZone = func(context.Context, *svc.ServiceContext, uint32, uint64) (*scene_manager.RedirectToGateInfo, error) {
		t.Error("过期的等待落点不应再触发跨区重定向")
		return nil, errors.New("unexpected redirect")
	}
	resp, err := logic.EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, SceneConfId: 2001,
		GateZoneId: testZoneId, GateId: "1", GateInstanceId: "gate-uuid-test",
	})
	require.NoError(t, err)
	assert.Nil(t, resp.Redirect)
	assert.Equal(t, "1", ownerEpochRaw(t, sc, playerID))
}

// --- home_zone:未配置 ---------------------------------------------------------

// 没配 DataServiceRpc 且没声明单 zone:fail-closed。多 zone 下按 gate zone 当归属会让
// 访客的存盘落错库,而且除一条日志外零报错。
func TestEnterScene_HomeZoneUnconfiguredIsRejectedUnlessSingleZoneDeclared(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	captured := capturingKafkaWriter(sc)
	sc.Config.AllowGateZoneAsHomeZone = false

	const (
		playerID = uint64(6122)
		targetID = uint64(7122)
	)
	seedSceneOnNode(mr, testZoneId, targetID, "10", "0")
	req := &scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, SceneId: targetID, ZoneId: testZoneId,
		GateZoneId: testZoneId, GateId: "1", GateInstanceId: "gate-uuid-test",
	}
	resp, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(req)
	require.NoError(t, err)
	assert.Equal(t, constants.ErrHomeZoneUnavailable, resp.ErrorCode)
	assert.False(t, mr.Exists(getPlayerLocationKey(playerID)), "拒绝时不得留下任何状态")
	assert.Empty(t, *captured)

	sc.Config.AllowGateZoneAsHomeZone = true
	resp, err = NewEnterSceneLogic(context.Background(), sc).EnterScene(req)
	require.NoError(t, err)
	require.Equal(t, uint32(0), resp.ErrorCode)
	require.Len(t, *captured, 1)
	assert.Equal(t, testZoneId, decodeRoutePlayerEvent(t, (*captured)[0]).HomeZoneId)
}

// --- home_zone --------------------------------------------------------------

func TestEnterScene_HomeZoneMappedIsCarriedInRouteEvent(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	captured := capturingKafkaWriter(sc)
	fake := &fakeHomeZoneClient{zone: 7}
	sc.HomeZone = fake

	const (
		playerID = uint64(6114)
		targetID = uint64(7114)
	)
	seedSceneOnNode(mr, testZoneId, targetID, "10", "0")

	resp, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, SceneId: targetID, ZoneId: testZoneId,
		GateZoneId: testZoneId, GateId: "1", GateInstanceId: "gate-uuid-test",
	})
	require.NoError(t, err)
	assert.Equal(t, uint32(0), resp.ErrorCode)
	assert.Equal(t, 1, fake.calls)
	require.Len(t, *captured, 1)
	event := decodeRoutePlayerEvent(t, (*captured)[0])
	assert.Equal(t, uint32(7), event.HomeZoneId, "访客的存盘落库目的地由映射决定,不是进程 zone")
}

func TestEnterScene_HomeZoneUnmappedFallsBackToGateZone(t *testing.T) {
	// 新版 data_service 的契约:NotFound + 文案;老版是 Unknown + 文案,两种都要认。
	cases := []struct {
		name     string
		err      error
		playerID uint64
		targetID uint64
	}{
		{name: "not_found", err: status.Error(codes.NotFound, "error_code=2: no home zone mapping for player 6115"), playerID: 6115, targetID: 7115},
		{name: "legacy_unknown", err: status.Error(codes.Unknown, "no home zone mapping for player 6116"), playerID: 6116, targetID: 7116},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sc, mr := newTestSvcCtxWithWorldScenes(t)
			captured := capturingKafkaWriter(sc)
			sc.HomeZone = &fakeHomeZoneClient{err: tc.err}
			seedSceneOnNode(mr, testZoneId, tc.targetID, "10", "0")

			resp, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
				PlayerId: tc.playerID, SceneId: tc.targetID, ZoneId: testZoneId,
				GateZoneId: testZoneId, GateId: "1", GateInstanceId: "gate-uuid-test",
			})
			require.NoError(t, err)
			assert.Equal(t, uint32(0), resp.ErrorCode, "未映射 = 首登,不是故障")
			require.Len(t, *captured, 1)
			assert.Equal(t, testZoneId, decodeRoutePlayerEvent(t, (*captured)[0]).HomeZoneId)
		})
	}
}

// 「未映射 = 按 gate zone」对已有**同 zone** 位置记录的存量号同样保留:未回填的老玩家一直就是
// 这么存盘的,不能因为缺映射突然换不了图。只有跨 zone 传送的两条腿才拒(见下面两个用例)。
func TestEnterScene_HomeZoneUnmappedSameZoneSceneSwitchStillFallsBackToGateZone(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	captured := capturingKafkaWriter(sc)
	sc.HomeZone = &fakeHomeZoneClient{err: status.Error(codes.NotFound, "error_code=2: no home zone mapping for player 6140")}

	const (
		playerID = uint64(6140)
		oldScene = uint64(7140)
		targetID = uint64(7240)
	)
	seedSceneOnNode(mr, testZoneId, oldScene, "10", "3")
	seedSceneOnNode(mr, testZoneId, targetID, "10", "4")
	require.NoError(t, UpdatePlayerLocation(context.Background(), sc, playerID, oldScene, "10", testZoneId))
	adoptSceneMember(mr, oldScene, playerID)

	resp, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, SceneId: targetID, ZoneId: testZoneId,
		GateZoneId: testZoneId, GateId: "1", GateInstanceId: "gate-uuid-test",
	})
	require.NoError(t, err)
	assert.Equal(t, uint32(0), resp.ErrorCode, "同 zone 换图不是传送,未映射的存量号照常放行")
	loc, _ := GetPlayerLocation(context.Background(), sc, playerID)
	require.NotNil(t, loc)
	assert.Equal(t, targetID, loc.SceneId)
	require.Len(t, *captured, 1)
	assert.Equal(t, testZoneId, decodeRoutePlayerEvent(t, (*captured)[0]).HomeZoneId)
}

// 跨 zone 传送第一条腿(GO-1 主修复):玩家要离开现在所在的 zone,却没有 player_route 映射(或
// 映射为 0 / 查询失败)→ 在过换手门、铸 epoch、写等待落点之前拒绝,一个字节都不改。放行的话
// 第二条腿会按目标 zone 的 gate zone 当归属,访客存盘静默写进目标 zone 的库。
// 标记已就绪、gate 也签得出票据:能挡住这次放行的只有归属前置检查。
func TestEnterScene_TravelFirstLegRejectsUnmappedHomeZoneWithoutSideEffects(t *testing.T) {
	cases := []struct {
		name     string
		homeZone *fakeHomeZoneClient
		playerID uint64
		oldScene uint64
	}{
		{name: "not_found", homeZone: &fakeHomeZoneClient{err: status.Error(codes.NotFound, "error_code=2: no home zone mapping for player 6141")}, playerID: 6141, oldScene: 7141},
		{name: "legacy_unknown", homeZone: &fakeHomeZoneClient{err: status.Error(codes.Unknown, "no home zone mapping for player 6142")}, playerID: 6142, oldScene: 7142},
		{name: "mapped_to_zero", homeZone: &fakeHomeZoneClient{zone: 0}, playerID: 6143, oldScene: 7143},
		{name: "lookup_failed", homeZone: &fakeHomeZoneClient{err: status.Error(codes.Unavailable, "error_code=8: mapping redis down")}, playerID: 6144, oldScene: 7144},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sc, mr := newTestSvcCtxWithWorldScenes(t)
			captured := capturingKafkaWriter(sc)
			sc.HomeZone = tc.homeZone

			seedSceneOnNode(mr, 1, tc.oldScene, "10", "3")
			require.NoError(t, UpdatePlayerLocation(context.Background(), sc, tc.playerID, tc.oldScene, "10", 1))
			adoptSceneMember(mr, tc.oldScene, tc.playerID)
			writeHandoffMarker(t, sc, tc.playerID, 1)
			// 地图预检(先于归属检查)要过:目标 zone 开着默认大世界,能挡住这次放行的只剩归属。
			seedDefaultWorldChannel(t, mr, 2)
			oldRaw, _ := playerRedisGet(sc, getPlayerLocationKey(tc.playerID))
			markerRaw, _ := playerRedisGet(sc, ownerepoch.HandoffKey(tc.playerID))

			logic := NewEnterSceneLogic(context.Background(), sc)
			logic.assignGateForZone = func(context.Context, *svc.ServiceContext, uint32, uint64) (*scene_manager.RedirectToGateInfo, error) {
				t.Error("归属前置检查不过就不该去签目标 zone 的票据")
				return nil, errors.New("unexpected redirect")
			}
			resp, err := logic.EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
				PlayerId: tc.playerID, ZoneId: 2,
				GateZoneId: 1, GateId: "1", GateInstanceId: "gate-uuid-test", RequestId: "travel-unmapped",
			})
			require.NoError(t, err)
			assert.Equal(t, constants.ErrHomeZoneUnavailable, resp.ErrorCode)
			assert.Nil(t, resp.Redirect)
			assert.Equal(t, 1, tc.homeZone.calls)

			// 源 scene 仍持有玩家并将据此解冻:它缓存的 epoch(1)、location、标记、旧场景人数都必须原样。
			assert.Equal(t, "1", ownerEpochRaw(t, sc, tc.playerID), "被拒的传送不得铸造 epoch")
			raw, _ := playerRedisGet(sc, getPlayerLocationKey(tc.playerID))
			assert.Equal(t, oldRaw, raw, "被拒的传送不得留下等待落点")
			markerAfter, _ := playerRedisGet(sc, ownerepoch.HandoffKey(tc.playerID))
			assert.Equal(t, markerRaw, markerAfter)
			oldCount := sceneCountText(sc, tc.oldScene)
			assert.Equal(t, "3", oldCount)
			assert.Empty(t, *captured, "被拒的传送不得发出 RedirectToGateEvent")
			exists, existsErr := playerRedisExists(sc, redisslot.EnterSceneDedupKey(tc.playerID, "travel-unmapped"))
			require.NoError(t, existsErr)
			assert.False(t, exists, "拒绝必须释放 request_id 占位")
		})
	}
}

// 前置检查只要「有映射」,不挑映射值:有映射的玩家照常放行到等待落点。
func TestEnterScene_TravelFirstLegWithMappedHomeZoneStillReleases(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	captured := capturingKafkaWriter(sc)
	fake := &fakeHomeZoneClient{zone: 1}
	sc.HomeZone = fake

	const (
		playerID = uint64(6145)
		oldScene = uint64(7145)
	)
	seedSceneOnNode(mr, 1, oldScene, "10", "3")
	require.NoError(t, UpdatePlayerLocation(context.Background(), sc, playerID, oldScene, "10", 1))
	adoptSceneMember(mr, oldScene, playerID)
	writeHandoffMarker(t, sc, playerID, 1)
	seedDefaultWorldChannel(t, mr, 2)

	logic := NewEnterSceneLogic(context.Background(), sc)
	logic.assignGateForZone = func(context.Context, *svc.ServiceContext, uint32, uint64) (*scene_manager.RedirectToGateInfo, error) {
		return &scene_manager.RedirectToGateInfo{TargetGateIp: "10.2.0.8", TargetGatePort: 7001}, nil
	}
	resp, err := logic.EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, ZoneId: 2,
		GateZoneId: 1, GateId: "1", GateInstanceId: "gate-uuid-test",
	})
	require.NoError(t, err)
	assert.Equal(t, uint32(0), resp.ErrorCode)
	require.NotNil(t, resp.Redirect)
	assert.Equal(t, 1, fake.calls)
	assert.Equal(t, "2", ownerEpochRaw(t, sc, playerID))
	loc, _ := GetPlayerLocation(context.Background(), sc, playerID)
	require.NotNil(t, loc)
	assert.Equal(t, uint32(2), loc.ZoneId)
	assert.Equal(t, "", loc.NodeId)
	require.Len(t, *captured, 1)
}

// 只送连接的重定向(没有位置记录的首登,login 的 RedirectOnEnter)不动归属,不该被归属前置
// 检查误伤:未映射的新号照样拿到重定向,而且根本不查。
func TestEnterScene_RedirectOnlyFirstLandingDoesNotQueryHomeZone(t *testing.T) {
	sc, _ := newTestSvcCtxWithWorldScenes(t)
	captured := capturingKafkaWriter(sc)
	fake := &fakeHomeZoneClient{err: status.Error(codes.NotFound, "error_code=2: no home zone mapping for player 6146")}
	sc.HomeZone = fake

	const playerID = uint64(6146)
	logic := NewEnterSceneLogic(context.Background(), sc)
	logic.assignGateForZone = func(context.Context, *svc.ServiceContext, uint32, uint64) (*scene_manager.RedirectToGateInfo, error) {
		return &scene_manager.RedirectToGateInfo{TargetGateIp: "10.2.0.8", TargetGatePort: 7001}, nil
	}
	resp, err := logic.EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, ZoneId: 2,
		GateZoneId: 1, GateId: "1", GateInstanceId: "gate-uuid-test",
	})
	require.NoError(t, err)
	assert.Equal(t, uint32(0), resp.ErrorCode)
	require.NotNil(t, resp.Redirect)
	assert.Equal(t, 0, fake.calls)
	assert.Equal(t, "", ownerEpochRaw(t, sc, playerID), "只送连接:不铸造")
	require.Len(t, *captured, 1)
}

// 跨 zone 传送第二条腿(GO-1 纵深防御):正在消费「等待落点」的落点,gate zone 是目标 zone,
// 不能拿来当归属。未映射 → 拒绝,不回落;等待落点、epoch、目标场景人数原样,不发路由。
func TestEnterScene_TravelSecondLegRejectsUnmappedHomeZone(t *testing.T) {
	cases := []struct {
		name     string
		homeZone *fakeHomeZoneClient
		playerID uint64
		targetID uint64
	}{
		{name: "not_found", homeZone: &fakeHomeZoneClient{err: status.Error(codes.NotFound, "error_code=2: no home zone mapping for player 6147")}, playerID: 6147, targetID: 7147},
		{name: "mapped_to_zero", homeZone: &fakeHomeZoneClient{zone: 0}, playerID: 6148, targetID: 7148},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sc, mr := newTestSvcCtxWithWorldScenes(t)
			sc.Config.ZoneId = 2 // 第二条腿来自 zone 2 的 gate,只会到 zone 2 的 scene_manager(control-plane-zone-scoping §3.3)
			captured := capturingKafkaWriter(sc)
			sc.HomeZone = tc.homeZone

			seedSceneOnNode(mr, 2, tc.targetID, "10", "4")
			seedNodeMembers(mr, 2, "10", 4)
			// 第一条腿留下的等待落点:zone 2、无节点、epoch 1。
			placed, err := placePlayerLocation(sc, tc.playerID, 0, "", 2, placementGuard{observedEpoch: 0, mint: true})
			require.NoError(t, err)
			require.Equal(t, uint64(1), placed.epoch)
			awaitingRaw, _ := playerRedisGet(sc, getPlayerLocationKey(tc.playerID))

			resp, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
				PlayerId: tc.playerID, SceneId: tc.targetID, ZoneId: 2,
				GateZoneId: 2, GateId: "1", GateInstanceId: "gate-uuid-test",
			})
			require.NoError(t, err)
			assert.Equal(t, constants.ErrHomeZoneUnavailable, resp.ErrorCode, "第二条腿的 gate zone 是目标 zone,不得当归属")
			assert.Empty(t, *captured)
			assert.Equal(t, "1", ownerEpochRaw(t, sc, tc.playerID))
			raw, _ := playerRedisGet(sc, getPlayerLocationKey(tc.playerID))
			assert.Equal(t, awaitingRaw, raw, "等待落点原样留着,映射补上后重试即可落地")
			count := sceneCountText(sc, tc.targetID)
			nodeCount := nodeCountText(sc, 2, "10")
			assert.Equal(t, "4", count)
			assert.Equal(t, "4", nodeCount)
		})
	}
}

// 过期的等待落点 + 未映射:票据过期后玩家从自己原来的 gate zone 登录(CZ-9「回家」),不再被牵去
// 目标 zone,但这仍是在消费等待落点 —— gate zone 证明不了归属,同样拒绝,状态原样。
// 把 3b 的条件收窄成「未过期才拒」的话,这里会回落 gate zone 并成功落点。
func TestEnterScene_ExpiredAwaitingPlacementStillRejectsUnmappedHomeZone(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	captured := capturingKafkaWriter(sc)
	fake := &fakeHomeZoneClient{err: status.Error(codes.NotFound, "error_code=2: no home zone mapping for player 6149")}
	sc.HomeZone = fake

	const (
		playerID = uint64(6149)
		targetID = uint64(7149)
	)
	// 等待落点在 zone 2(有活节点,不会被当成陈旧位置过滤掉),已过票据有效期。
	seedAwaitingPlacement(t, sc, mr, playerID, time.Now().Add(-(redirectTokenTTLSeconds+60)*time.Second))
	awaitingRaw, _ := playerRedisGet(sc, getPlayerLocationKey(playerID))
	seedSceneOnNode(mr, testZoneId, targetID, "10", "4")
	seedNodeMembers(mr, testZoneId, "10", 4)

	resp, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, SceneId: targetID, ZoneId: testZoneId,
		GateZoneId: testZoneId, GateId: "1", GateInstanceId: "gate-uuid-test",
	})
	require.NoError(t, err)
	assert.Equal(t, constants.ErrHomeZoneUnavailable, resp.ErrorCode, "过期的等待落点仍是跨 zone 传送的残留,gate zone 不得当归属")
	assert.Nil(t, resp.Redirect)
	assert.Equal(t, 1, fake.calls)
	assert.Empty(t, *captured)
	assert.Equal(t, "1", ownerEpochRaw(t, sc, playerID))
	raw, _ := playerRedisGet(sc, getPlayerLocationKey(playerID))
	assert.Equal(t, awaitingRaw, raw)
	count := sceneCountText(sc, targetID)
	nodeCount := nodeCountText(sc, testZoneId, "10")
	assert.Equal(t, "4", count)
	assert.Equal(t, "4", nodeCount)
}

// enterSceneRejectedCount 从默认注册表读 scene_manager_enter_scene_rejected_total 的一个取值
// (metrics 包不导出计数器)。还没发射过的 label 组合读作 0;用例只比较前后差值。
func enterSceneRejectedCount(t *testing.T, zoneID uint32, reason string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	zone := fmt.Sprintf("%d", zoneID)
	for _, family := range families {
		if family.GetName() != "scene_manager_enter_scene_rejected_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			labels := map[string]string{}
			for _, pair := range metric.GetLabel() {
				labels[pair.GetName()] = pair.GetValue()
			}
			if labels["zone_id"] == zone && labels["reason"] == reason {
				return metric.GetCounter().GetValue()
			}
		}
	}
	return 0
}

// destroy-while-entering:请求指定的场景在解析之后、预占人数之前被回收 → ErrNoAvailableNode,
// 记 enter_scene_rejected_total{reason="scene_gone"}(告警 SceneManagerEnterSceneSceneGone 钉在
// 它上面;这个发射点丢过一次,告警恒空了几个月而零报错),不写位置、不铸 epoch、不重建人数键。
// 归属查询正好夹在两步之间,借假实现的 onCall 在那个窗口里删掉 scene→node 映射。
func TestEnterScene_SceneDestroyedWhileEnteringIsCountedAsSceneGone(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	captured := capturingKafkaWriter(sc)

	const (
		playerID = uint64(6150)
		targetID = uint64(7150)
	)
	seedSceneOnNode(mr, testZoneId, targetID, "10", "4")
	seedNodeMembers(mr, testZoneId, "10", 4)
	sc.HomeZone = &fakeHomeZoneClient{zone: testZoneId, onCall: func() {
		mr.Del(sceneNodeKey(testZoneId, targetID))
	}}
	before := enterSceneRejectedCount(t, testZoneId, "scene_gone")

	resp, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, SceneId: targetID, ZoneId: testZoneId,
		GateZoneId: testZoneId, GateId: "1", GateInstanceId: "gate-uuid-test",
	})
	require.NoError(t, err)
	assert.Equal(t, constants.ErrNoAvailableNode, resp.ErrorCode)
	assert.Equal(t, before+1, enterSceneRejectedCount(t, testZoneId, "scene_gone"))
	assert.Empty(t, *captured)
	loc, locErr := GetPlayerLocation(context.Background(), sc, playerID)
	require.NoError(t, locErr)
	assert.Nil(t, loc)
	assert.Equal(t, "", ownerEpochRaw(t, sc, playerID))
	count := sceneCountText(sc, targetID)
	nodeCount := nodeCountText(sc, testZoneId, "10")
	assert.Equal(t, "4", count, "场景已不存在:不得再 INCR 出人数")
	assert.Equal(t, "4", nodeCount)
}

func TestEnterScene_HomeZoneUnavailableIsRejectedWithoutSideEffects(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	captured := capturingKafkaWriter(sc)
	sc.HomeZone = &fakeHomeZoneClient{err: status.Error(codes.Unavailable, "error_code=8: mapping redis down")}

	const (
		playerID = uint64(6117)
		targetID = uint64(7117)
	)
	seedSceneOnNode(mr, testZoneId, targetID, "10", "4")
	seedNodeMembers(mr, testZoneId, "10", 4)

	resp, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, SceneId: targetID, ZoneId: testZoneId,
		GateZoneId: testZoneId, GateId: "1", GateInstanceId: "gate-uuid-test", RequestId: "home-zone-down",
	})
	require.NoError(t, err)
	assert.Equal(t, constants.ErrHomeZoneUnavailable, resp.ErrorCode, "归属未知不得静默落进程 zone 库")
	assert.Empty(t, *captured)
	loc, locErr := GetPlayerLocation(context.Background(), sc, playerID)
	require.NoError(t, locErr)
	assert.Nil(t, loc, "拒绝前不得写位置")
	assert.Equal(t, "", ownerEpochRaw(t, sc, playerID), "拒绝前不得铸造 epoch")
	count := sceneCountText(sc, targetID)
	nodeCount := nodeCountText(sc, testZoneId, "10")
	assert.Equal(t, "4", count)
	assert.Equal(t, "4", nodeCount)
	exists, existsErr := playerRedisExists(sc, redisslot.EnterSceneDedupKey(playerID, "home-zone-down"))
	require.NoError(t, existsErr)
	assert.False(t, exists, "可重试拒绝必须释放 request_id 占位")
}

func TestEnterScene_HomeZoneUnavailableReleasesAutoReservedChannel(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	capturingKafkaWriter(sc)
	sc.HomeZone = &fakeHomeZoneClient{err: status.Error(codes.DeadlineExceeded, "timeout")}

	const (
		playerID = uint64(6118)
		targetID = uint64(7118)
		confID   = uint64(8118)
	)
	// 自动选频道会在解析时预占人数,拒绝时必须成对释放。
	mr.SAdd(worldChannelsKey(testZoneId, confID), fmt.Sprintf("%d", targetID))
	seedSceneOnNode(mr, testZoneId, targetID, "10", "4")
	seedNodeMembers(mr, testZoneId, "10", 4)

	resp, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, SceneConfId: confID, ZoneId: testZoneId,
		GateZoneId: testZoneId, GateId: "1", GateInstanceId: "gate-uuid-test",
	})
	require.NoError(t, err)
	assert.Equal(t, constants.ErrHomeZoneUnavailable, resp.ErrorCode)
	count := sceneCountText(sc, targetID)
	nodeCount := nodeCountText(sc, testZoneId, "10")
	assert.Equal(t, "4", count, "拒绝后必须回滚频道预占")
	assert.Equal(t, "4", nodeCount, "拒绝后必须回滚节点预占")
}

func TestEnterScene_HomeZoneNotQueriedWithoutGateRoute(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	fake := &fakeHomeZoneClient{err: status.Error(codes.Unavailable, "down")}
	sc.HomeZone = fake

	const (
		playerID = uint64(6119)
		targetID = uint64(7119)
	)
	seedSceneOnNode(mr, testZoneId, targetID, "10", "0")

	// 没有 GateId 就不会发 RoutePlayerEvent,归属查询没有消费者,不该为它多一次 RPC。
	resp, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, SceneId: targetID, ZoneId: testZoneId,
	})
	require.NoError(t, err)
	assert.Equal(t, uint32(0), resp.ErrorCode)
	assert.Equal(t, 0, fake.calls)
}

// --- 标记解析边界 -----------------------------------------------------------

func TestCheckHandoffCommitted(t *testing.T) {
	sc, _ := newTestSvcCtxWithWorldScenes(t)
	const playerID = uint64(6120)

	verdict, err := checkHandoffCommitted(sc, playerID, 0)
	require.NoError(t, err)
	assert.False(t, verdict.committed, "既无 epoch 也无标记:不放行")

	verdict, err = checkHandoffCommitted(sc, playerID, 4)
	require.NoError(t, err)
	assert.False(t, verdict.committed, "无标记:不放行")
	assert.Equal(t, uint64(4), verdict.epoch, "比对用的是调用方观察到的 epoch,不重新读 Redis")

	writeHandoffMarker(t, sc, playerID, 3)
	verdict, err = checkHandoffCommitted(sc, playerID, 4)
	require.NoError(t, err)
	assert.False(t, verdict.committed, "旧一代的标记:不放行")

	writeHandoffMarker(t, sc, playerID, 4)
	verdict, err = checkHandoffCommitted(sc, playerID, 4)
	require.NoError(t, err)
	assert.True(t, verdict.committed, "当前代际的标记:放行")
	verdict, err = checkHandoffCommitted(sc, playerID, 5)
	require.NoError(t, err)
	assert.False(t, verdict.committed, "观察值已被推进到 5,4 的标记不再算数")

	require.NoError(t, setPlayerKeyForTest(sc, ownerepoch.HandoffKey(playerID), "garbage"))
	verdict, err = checkHandoffCommitted(sc, playerID, 4)
	require.NoError(t, err, "标记写坏不是 Redis 故障")
	assert.False(t, verdict.committed, "标记写坏:不放行")
}

// --- 单节点判死后的接管 ---------------------------------------------------------

// seedPlayerOnDeadNode 摆出「zone 还活着(node 20 在负载集里),但玩家位置记录指向的 node 10
// 已经不在负载集里」的局面,目标场景在活着的 node 20 上。生产配置(不开 dev 旁路),没有
// handoff 标记 —— 死掉的节点永远写不出来。
// markKnownNodesSyncedForTest 模拟「本进程已完成首次 etcd 全量同步」。单测不跑
// StartLoadReporter,不置这个标志的话 isNodeGoneFromRegistry 恒为 false。
func markKnownNodesSyncedForTest(t *testing.T) {
	t.Helper()
	prev := knownNodesSynced.Load()
	knownNodesSynced.Store(true)
	t.Cleanup(func() { knownNodesSynced.Store(prev) })
}

// registerKnownNodeForTest 往 etcd 注册表的内存镜像里放一个节点(= 它的租约还活着)。
func registerKnownNodeForTest(t *testing.T, key string, zoneID uint32, nodeID string) {
	t.Helper()
	entry := nodeEntry{nodeID: nodeID}
	entry.reg.ZoneId = zoneID
	knownNodesMu.Lock()
	knownNodes[key] = entry
	knownNodesMu.Unlock()
}

func seedPlayerOnDeadNode(t *testing.T, sc *svc.ServiceContext, mr *miniredis.Miniredis, playerID, oldScene, targetID uint64) {
	t.Helper()
	markKnownNodesSyncedForTest(t)
	seedSceneOnNode(mr, testZoneId, oldScene, "10", "3")
	seedSceneOnNode(mr, testZoneId, targetID, "20", "4")
	require.NoError(t, UpdatePlayerLocation(context.Background(), sc, playerID, oldScene, "10", testZoneId))
	adoptSceneMember(mr, oldScene, playerID)
	mr.ZRem(nodeLoadKey(testZoneId), "10")
	withReachableSceneNode(t, sc, "20")
}

// 节点已确认死亡、再入屏障已过:没有任何进程可能还在写这名玩家,无标记也必须放行,
// 否则一次单节点崩溃会把它名下的玩家永久挡在门外(只能等运维手工清 location)。
// 放行必须铸造新 epoch —— 那是对「其实没死的僵尸节点」的兜底。
func TestEnterScene_DeadOwnerAfterBarrierIsTakenOverWithoutMarker(t *testing.T) {
	clearKnownNodesForTest()
	t.Cleanup(clearKnownNodesForTest)
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	captured := capturingKafkaWriter(sc)
	const (
		playerID = uint64(6130)
		oldScene = uint64(7130)
		targetID = uint64(7230)
	)
	seedPlayerOnDeadNode(t, sc, mr, playerID, oldScene, targetID)
	require.False(t, sc.Config.AllowUnsafeCrossNodeHandoff, "本用例必须跑在生产口径下")

	resp, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, SceneId: targetID, ZoneId: testZoneId,
		GateZoneId: testZoneId, GateId: "1", GateInstanceId: "gate-uuid-test",
	})
	require.NoError(t, err)
	assert.Equal(t, uint32(0), resp.ErrorCode, "属主已死且屏障已过,不应再要求 handoff 标记")

	assert.Equal(t, "2", ownerEpochRaw(t, sc, playerID), "接管必须铸造新 epoch,僵尸节点手里的 1 从此作废")
	loc, _ := GetPlayerLocation(context.Background(), sc, playerID)
	require.NotNil(t, loc)
	assert.Equal(t, targetID, loc.SceneId)
	assert.Equal(t, "20", loc.NodeId)
	assert.Equal(t, uint64(2), loc.OwnerEpoch)
	require.Len(t, *captured, 1)
	assert.Equal(t, uint64(2), decodeRoutePlayerEvent(t, (*captured)[0]).OwnerEpoch)

	// 旧场景还在(大世界频道会沿用同一个 scene_id 迁到活节点,人数原值保留、没有任何重算路径):
	// 接管成功后必须把这名玩家占的那一个人数还回去,否则那个频道永久虚高。
	oldCount := sceneCountText(sc, oldScene)
	assert.Equal(t, "2", oldCount)
}

// 旧场景是已被 dead-node reconcile 销毁的副本实例(scene:{id}:node 与计数键都没了):
// 不得为了"还人数"把计数键重新建出来。
func TestEnterScene_DeadOwnerTakeoverDoesNotRecreateCountOfDestroyedScene(t *testing.T) {
	clearKnownNodesForTest()
	t.Cleanup(clearKnownNodesForTest)
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	capturingKafkaWriter(sc)
	const (
		playerID = uint64(6135)
		oldScene = uint64(7135)
		targetID = uint64(7235)
	)
	seedPlayerOnDeadNode(t, sc, mr, playerID, oldScene, targetID)
	mr.Del(sceneNodeKey(testZoneId, oldScene))
	mr.Del(instanceMembersKey(testZoneId, oldScene))

	resp, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, SceneId: targetID, ZoneId: testZoneId,
		GateZoneId: testZoneId, GateId: "1", GateInstanceId: "gate-uuid-test",
	})
	require.NoError(t, err)
	require.Equal(t, uint32(0), resp.ErrorCode)
	assert.False(t, mr.Exists(instanceMembersKey(testZoneId, oldScene)))
}

// leader 缺位时节点丢了租约:没有人写 Redis 的 death_at。本副本亲眼看到它从注册表消失,
// 屏障就从那一刻起算 —— 老进程 15s 的紧急疏散存盘还没跑完,不得接管。
func TestPlayerLocationOwnerDeadHonoursLocallyObservedDisappearance(t *testing.T) {
	clearKnownNodesForTest()
	t.Cleanup(clearKnownNodesForTest)
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	markKnownNodesSyncedForTest(t)
	mr.ZAdd(nodeLoadKey(testZoneId), 0, "20")
	loc := &scene_manager.PlayerLocation{SceneId: 7136, NodeId: "10", ZoneId: testZoneId, OwnerEpoch: 1}
	logic := NewEnterSceneLogic(context.Background(), sc)
	key := nodeGoneObservedKey(testZoneId, "10")
	t.Cleanup(func() {
		nodeGoneObservedMu.Lock()
		delete(nodeGoneObservedAt, key)
		nodeGoneObservedMu.Unlock()
	})

	noteNodeGoneFromRegistry(testZoneId, "10")
	assert.False(t, logic.playerLocationOwnerDead(loc, testZoneId), "刚看到它消失,Redis 里又没有 death_at:仍在屏障内")

	nodeGoneObservedMu.Lock()
	nodeGoneObservedAt[key] = time.Now().Add(-2 * sceneReentryBarrier(sc))
	nodeGoneObservedMu.Unlock()
	assert.True(t, logic.playerLocationOwnerDead(loc, testZoneId), "本地观察到的消失已过屏障")
}

// 刚判死:C++ 老进程还在 kDrainBudget 的紧急疏散里存盘。屏障没走完之前位置记录仍代表一个
// 可能在写的属主 —— 照旧以可重试的 18 暂拒,且不改任何状态。
func TestEnterScene_DeadOwnerWithinBarrierIsStillRejected(t *testing.T) {
	clearKnownNodesForTest()
	t.Cleanup(clearKnownNodesForTest)
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	captured := capturingKafkaWriter(sc)
	const (
		playerID = uint64(6131)
		oldScene = uint64(7131)
		targetID = uint64(7231)
	)
	seedPlayerOnDeadNode(t, sc, mr, playerID, oldScene, targetID)
	markNodeDeath(sc, testZoneId, "10")
	before, _ := playerRedisGet(sc, getPlayerLocationKey(playerID))

	req := &scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, SceneId: targetID, ZoneId: testZoneId,
		GateZoneId: testZoneId, GateId: "1", GateInstanceId: "gate-uuid-test",
	}
	resp, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(req)
	require.NoError(t, err)
	assert.Equal(t, constants.ErrHandoffPending, resp.ErrorCode)
	assert.Equal(t, "1", ownerEpochRaw(t, sc, playerID))
	after, _ := playerRedisGet(sc, getPlayerLocationKey(playerID))
	assert.Equal(t, before, after)
	assert.Empty(t, *captured)
	targetCount := sceneCountText(sc, targetID)
	assert.Equal(t, "4", targetCount, "拒绝时不得留下目标场景预占")

	// 屏障过后(死亡标记消失)同一请求放行。
	mr.Del(nodeDeathAtKey(testZoneId, "10"))
	resp, err = NewEnterSceneLogic(context.Background(), sc).EnterScene(req)
	require.NoError(t, err)
	assert.Equal(t, uint32(0), resp.ErrorCode)
	assert.Equal(t, "2", ownerEpochRaw(t, sc, playerID))
}

// 进程死了但 etcd 租约还没到期(或者节点其实活着、只是这一刻不在负载集里:leader 刷新间隔、
// leader 缺位等):注册表里还有它 = 没有死亡的正面证据,不得接管。
func TestEnterScene_OwnerMissingFromLoadSetButStillRegisteredIsNotTakenOver(t *testing.T) {
	clearKnownNodesForTest()
	t.Cleanup(clearKnownNodesForTest)
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	captured := capturingKafkaWriter(sc)
	const (
		playerID = uint64(6133)
		oldScene = uint64(7133)
		targetID = uint64(7233)
	)
	seedPlayerOnDeadNode(t, sc, mr, playerID, oldScene, targetID)
	registerKnownNodeForTest(t, "SceneNodeService.rpc/still-registered-10", testZoneId, "10")

	resp, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, SceneId: targetID, ZoneId: testZoneId,
		GateZoneId: testZoneId, GateId: "1", GateInstanceId: "gate-uuid-test",
	})
	require.NoError(t, err)
	assert.Equal(t, constants.ErrHandoffPending, resp.ErrorCode, "只是不在负载集不算死:照旧走安全交接")
	assert.Equal(t, "1", ownerEpochRaw(t, sc, playerID))
	assert.Empty(t, *captured)
}

// 本进程还没完成首次 etcd 全量同步:注册表是空的,「表里没有」不是证据。
func TestPlayerLocationOwnerDeadRequiresSyncedRegistry(t *testing.T) {
	clearKnownNodesForTest()
	t.Cleanup(clearKnownNodesForTest)
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	mr.ZAdd(nodeLoadKey(testZoneId), 0, "20")
	prev := knownNodesSynced.Load()
	knownNodesSynced.Store(false)
	t.Cleanup(func() { knownNodesSynced.Store(prev) })

	loc := &scene_manager.PlayerLocation{SceneId: 7134, NodeId: "10", ZoneId: testZoneId, OwnerEpoch: 1}
	logic := NewEnterSceneLogic(context.Background(), sc)
	assert.False(t, logic.playerLocationOwnerDead(loc, testZoneId))
	knownNodesSynced.Store(true)
	assert.True(t, logic.playerLocationOwnerDead(loc, testZoneId))
}

// (zone,node) 身份有歧义(node_id 被复用、两代进程并存)时 IsNodeAlive 返回 false,但那不是
// 「死了」的证据 —— 不能据此接管,必须 fail-closed 沿用换手门的拒绝。
func TestPlayerLocationOwnerDeadFailsClosedOnAmbiguousIdentity(t *testing.T) {
	// knownNodes 是包级全局表:别的用例留下的同号节点会让「前提:无歧义」不成立。
	clearKnownNodesForTest()
	t.Cleanup(clearKnownNodesForTest)
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	markKnownNodesSyncedForTest(t)
	mr.ZAdd(nodeLoadKey(testZoneId), 0, "20")
	loc := &scene_manager.PlayerLocation{SceneId: 7132, NodeId: "10", ZoneId: testZoneId, OwnerEpoch: 1}
	logic := NewEnterSceneLogic(context.Background(), sc)
	require.True(t, logic.playerLocationOwnerDead(loc, testZoneId), "前提:无歧义、不在负载集、无 death_at → 判死")

	first := nodeEntry{nodeID: "10"}
	first.reg.ZoneId = testZoneId
	first.reg.GrpcEndpoint.IP = "10.0.0.1"
	second := nodeEntry{nodeID: "10"}
	second.reg.ZoneId = testZoneId
	second.reg.GrpcEndpoint.IP = "10.0.0.2"
	knownNodesMu.Lock()
	knownNodes["SceneNodeService.rpc/owner-dead-a"] = first
	knownNodes["SceneNodeService.rpc/owner-dead-b"] = second
	knownNodesMu.Unlock()
	assert.False(t, logic.playerLocationOwnerDead(loc, testZoneId), "歧义身份不是死亡证据")
	clearKnownNodesForTest()

	// 其余 fail-closed 输入。
	assert.False(t, logic.playerLocationOwnerDead(nil, testZoneId))
	assert.False(t, logic.playerLocationOwnerDead(&scene_manager.PlayerLocation{NodeId: "30", OwnerEpoch: 1}, 0), "zone 无法确定")
	assert.False(t, logic.playerLocationOwnerDead(&scene_manager.PlayerLocation{ZoneId: testZoneId, OwnerEpoch: 1}, testZoneId), "等待落点另有规则")
	assert.False(t, logic.playerLocationOwnerDead(&scene_manager.PlayerLocation{NodeId: "20", ZoneId: testZoneId}, testZoneId), "节点还活着")
}

// --- go-redis 重放 EVAL / 回滚三态(S3L1-1 第二层出口) -----------------------------

// enterSceneRollbackCount 从默认注册表读 scene_manager_enter_scene_rollback_total 的一个取值,
// 写法同 enterSceneRejectedCount。还没发射过的 outcome 读作 0;用例只比较前后差值。
func enterSceneRollbackCount(t *testing.T, outcome string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, family := range families {
		if family.GetName() != "scene_manager_enter_scene_rollback_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, pair := range metric.GetLabel() {
				if pair.GetName() == "outcome" && pair.GetValue() == outcome {
					return metric.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}

// go-redis 会把同一条回滚 EVAL 原样重发:首发已经回滚、应答丢了时,重发必须认出「已回滚」并
// 返回 true(调用方据此照还人数),而不是被记成「并发推进」。只对 bump(铸造过的落点)成立。
// 凭标记时首发之后源端可能随即删掉转写标记:重发仍须回「已回滚」而不是 marker_gone,且不得把标记重新写活。
func TestRollbackPlayerPlacementReportsAlreadyRolledBackOnReExecution(t *testing.T) {
	log := NewEnterSceneLogic(context.Background(), &svc.ServiceContext{}).Logger

	// markerBacked 摆出「源节点 10 持有 epoch 1、已写标记 1:…,第一条腿凭它铸出 2(zone 2 等待落点)」,
	// 返回本次落点与回滚计划。
	markerBacked := func(t *testing.T, playerID uint64) (*svc.ServiceContext, *miniredis.Miniredis, placedLocation, routeRollbackPlan) {
		t.Helper()
		sc, mr := newTestSvcCtxWithWorldScenes(t)
		require.NoError(t, UpdatePlayerLocation(context.Background(), sc, playerID, 7236, "10", 1))
		oldRaw, _ := playerRedisGet(sc, getPlayerLocationKey(playerID))
		oldLoc, err := GetPlayerLocation(context.Background(), sc, playerID)
		require.NoError(t, err)
		writeHandoffMarker(t, sc, playerID, 1)
		marker, _ := playerRedisGet(sc, ownerepoch.HandoffKey(playerID))
		placed, err := placePlayerLocation(sc, playerID, 0, "", 2,
			placementGuard{observedEpoch: 1, mint: true, requiredMarker: marker})
		require.NoError(t, err)
		require.Equal(t, uint64(2), placed.epoch)
		plan, err := planRouteRollback(oldLoc, oldRaw, 1, placed, marker, false)
		require.NoError(t, err)
		require.Equal(t, "3:1757000000000", plan.forwardMarker)
		return sc, mr, placed, plan
	}

	t.Run("minted_over_existing_location", func(t *testing.T) {
		sc, _ := newTestSvcCtxWithWorldScenes(t)
		const playerID = uint64(6190)
		require.NoError(t, UpdatePlayerLocation(context.Background(), sc, playerID, 7190, "10", 1))
		oldRaw, _ := playerRedisGet(sc, getPlayerLocationKey(playerID))
		oldLoc, err := GetPlayerLocation(context.Background(), sc, playerID)
		require.NoError(t, err)
		require.NotNil(t, oldLoc)
		// 不凭标记的铸造:铸出 2,location 写成 zone 2 的等待落点。
		placed, err := placePlayerLocation(sc, playerID, 0, "", 2, placementGuard{observedEpoch: 1, mint: true})
		require.NoError(t, err)
		require.Equal(t, uint64(2), placed.epoch)
		plan, err := planRouteRollback(oldLoc, oldRaw, 1, placed, "", false)
		require.NoError(t, err)
		require.Equal(t, rollbackModeBump, plan.mode)

		rolledBefore := enterSceneRollbackCount(t, rollbackOutcomeRolledBack)
		alreadyBefore := enterSceneRollbackCount(t, rollbackOutcomeAlreadyRolledBack)
		restored, echo := rollbackPlayerPlacement(sc, log, playerID, placed, plan)
		assert.True(t, restored, "首发:本次回滚成功")
		assert.Equal(t, uint64(3), echo)
		assert.Equal(t, rolledBefore+1, enterSceneRollbackCount(t, rollbackOutcomeRolledBack))
		restored, echo = rollbackPlayerPlacement(sc, log, playerID, placed, plan)
		assert.True(t, restored, "重发:认出已回滚,照样返回 true")
		assert.Equal(t, uint64(3), echo)
		assert.Equal(t, alreadyBefore+1, enterSceneRollbackCount(t, rollbackOutcomeAlreadyRolledBack))

		assert.Equal(t, "3", ownerEpochRaw(t, sc, playerID), "只进一格:重发不再 INCR")
		raw, _ := playerRedisGet(sc, getPlayerLocationKey(playerID))
		assert.Equal(t, plan.restoredRaw, raw)
	})

	t.Run("marker_forwarded_then_source_judged", func(t *testing.T) {
		const playerID = uint64(6236)
		sc, mr, placed, plan := markerBacked(t, playerID)

		restored, echo := rollbackPlayerPlacement(sc, log, playerID, placed, plan)
		require.True(t, restored)
		assert.Equal(t, uint64(3), echo)
		forwarded, _ := playerRedisGet(sc, ownerepoch.HandoffKey(playerID))
		assert.Equal(t, plan.forwardMarker, forwarded, "原标记还在:转写到新 epoch,后缀不变")

		// 源 scene 取证:原子删掉本族标记(含转写出来的那份)。
		mr.Del(ownerepoch.HandoffKey(playerID))
		alreadyBefore := enterSceneRollbackCount(t, rollbackOutcomeAlreadyRolledBack)
		markerGoneBefore := enterSceneRollbackCount(t, rollbackOutcomeMarkerGone)
		restored, echo = rollbackPlayerPlacement(sc, log, playerID, placed, plan)
		assert.True(t, restored, "重发先比 location / epoch:识别为已回滚,而不是 marker_gone")
		assert.Equal(t, uint64(3), echo)
		assert.Equal(t, alreadyBefore+1, enterSceneRollbackCount(t, rollbackOutcomeAlreadyRolledBack))
		assert.Equal(t, markerGoneBefore, enterSceneRollbackCount(t, rollbackOutcomeMarkerGone))
		assert.False(t, mr.Exists(ownerepoch.HandoffKey(playerID)), "重放分支一个字节都不写:删掉的转写标记不能被重新写活")
		assert.Equal(t, "3", ownerEpochRaw(t, sc, playerID))
	})

	t.Run("first_landing_without_old_location", func(t *testing.T) {
		sc, mr := newTestSvcCtxWithWorldScenes(t)
		const playerID = uint64(6191)
		placed, err := placePlayerLocation(sc, playerID, 7191, "10", testZoneId, placementGuard{observedEpoch: 0, mint: true})
		require.NoError(t, err)
		require.Equal(t, uint64(1), placed.epoch)
		plan, err := planRouteRollback(nil, "", testZoneId, placed, "", false)
		require.NoError(t, err)

		alreadyBefore := enterSceneRollbackCount(t, rollbackOutcomeAlreadyRolledBack)
		restored, echo := rollbackPlayerPlacement(sc, log, playerID, placed, plan)
		assert.True(t, restored)
		assert.Equal(t, uint64(2), echo)
		assert.False(t, mr.Exists(getPlayerLocationKey(playerID)), "本次之前没有 location:回滚 = DEL")
		restored, echo = rollbackPlayerPlacement(sc, log, playerID, placed, plan)
		assert.True(t, restored, "键不存在 + epoch 恰为 placed+1 = 已回滚")
		assert.Equal(t, uint64(2), echo)
		assert.Equal(t, alreadyBefore+1, enterSceneRollbackCount(t, rollbackOutcomeAlreadyRolledBack))
		assert.Equal(t, "2", ownerEpochRaw(t, sc, playerID), "只进不退:1 → 2,不回到 0")
	})

	t.Run("non_minted_rollback_never_reports_already", func(t *testing.T) {
		sc, _ := newTestSvcCtxWithWorldScenes(t)
		const playerID = uint64(6192)
		require.NoError(t, UpdatePlayerLocation(context.Background(), sc, playerID, 7192, "10", testZoneId))
		oldRaw, _ := playerRedisGet(sc, getPlayerLocationKey(playerID))
		oldLoc, err := GetPlayerLocation(context.Background(), sc, playerID)
		require.NoError(t, err)
		// 同物理节点换图:不铸造,epoch 仍是 1。
		placed, err := placePlayerLocation(sc, playerID, 7292, "10", testZoneId, placementGuard{observedEpoch: 1, mint: false})
		require.NoError(t, err)
		require.False(t, placed.minted)
		plan, err := planRouteRollback(oldLoc, oldRaw, testZoneId, placed, "", false)
		require.NoError(t, err)
		require.Equal(t, rollbackModeKeep, plan.mode)
		require.Equal(t, uint64(1), plan.epochAfter)

		alreadyBefore := enterSceneRollbackCount(t, rollbackOutcomeAlreadyRolledBack)
		supersededBefore := enterSceneRollbackCount(t, rollbackOutcomeSuperseded)
		restored, _ := rollbackPlayerPlacement(sc, log, playerID, placed, plan)
		assert.True(t, restored)
		// 状态看起来「已回滚」,但非铸造回滚证明不了是本请求所为(同秒同值的别的落点也能写出
		// 一模一样的字节),不得返回 2、不得让调用方再还一次人数。
		restored, _ = rollbackPlayerPlacement(sc, log, playerID, placed, plan)
		assert.False(t, restored)
		assert.Equal(t, alreadyBefore, enterSceneRollbackCount(t, rollbackOutcomeAlreadyRolledBack))
		assert.Equal(t, supersededBefore+1, enterSceneRollbackCount(t, rollbackOutcomeSuperseded))
		assert.Equal(t, "1", ownerEpochRaw(t, sc, playerID))
		raw, _ := playerRedisGet(sc, getPlayerLocationKey(playerID))
		assert.Equal(t, oldRaw, raw)
	})

	t.Run("marker_gone", func(t *testing.T) {
		const playerID = uint64(6237)
		sc, mr, placed, plan := markerBacked(t, playerID)
		// 回滚首发之前标记已不在(目标节点 A2′ 已消费 / 源端已取证或撤回)。
		mr.Del(ownerepoch.HandoffKey(playerID))

		markerGoneBefore := enterSceneRollbackCount(t, rollbackOutcomeMarkerGone)
		restored, echo := rollbackPlayerPlacement(sc, log, playerID, placed, plan)
		assert.False(t, restored)
		assert.Zero(t, echo)
		assert.Equal(t, markerGoneBefore+1, enterSceneRollbackCount(t, rollbackOutcomeMarkerGone))
		assert.Equal(t, "2", ownerEpochRaw(t, sc, playerID), "一个字节都不动")
		raw, _ := playerRedisGet(sc, getPlayerLocationKey(playerID))
		assert.Equal(t, placed.raw, raw, "本次落点保留")
		assert.False(t, mr.Exists(ownerepoch.HandoffKey(playerID)), "不转写")
	})
}

// go-redis 会把同一条铸造 EVAL 原样重发:首发已生效时,凭标记放行的请求要被认成「已生效」并
// 返回同一个新 epoch(epoch 只前进一格);不带标记的铸造维持冲突(0)。直接对同一组
// KEYS / ARGV 连续 Eval 两次,就是 go-redis 重发的样子。
func TestMintEpochLuaRecognizesReplayOfItsOwnWrite(t *testing.T) {
	keys := func(playerID uint64) []string {
		return []string{ownerepoch.OwnerEpochKey(playerID), getPlayerLocationKey(playerID), ownerepoch.HandoffKey(playerID)}
	}

	t.Run("with_marker_replay_is_recognized", func(t *testing.T) {
		sc, _ := newTestSvcCtxWithWorldScenes(t)
		const playerID = uint64(6193)
		require.NoError(t, setPlayerKeyForTest(sc, ownerepoch.OwnerEpochKey(playerID), "1"))
		writeHandoffMarker(t, sc, playerID, 1)
		marker, _ := playerRedisGet(sc, ownerepoch.HandoffKey(playerID))

		result, err := playerRedisEval(sc, luaMintEpochAndSetLocation, keys(playerID), mintLuaArgs("1", "awaiting-bytes", marker)...)
		require.NoError(t, err)
		assert.Equal(t, "2", fmt.Sprint(result))
		result, err = playerRedisEval(sc, luaMintEpochAndSetLocation, keys(playerID), mintLuaArgs("1", "awaiting-bytes", marker)...)
		require.NoError(t, err)
		assert.Equal(t, "-2", fmt.Sprint(result), "重发:认出是本请求自己的写入,返回取负的同一个新 epoch")
		assert.Equal(t, "2", ownerEpochRaw(t, sc, playerID), "epoch 只前进一格")
		raw, _ := playerRedisGet(sc, getPlayerLocationKey(playerID))
		assert.Equal(t, "awaiting-bytes", raw)
	})

	t.Run("replay_after_marker_withdrawn_is_conflict", func(t *testing.T) {
		sc, mr := newTestSvcCtxWithWorldScenes(t)
		const playerID = uint64(6194)
		require.NoError(t, setPlayerKeyForTest(sc, ownerepoch.OwnerEpochKey(playerID), "1"))
		writeHandoffMarker(t, sc, playerID, 1)
		marker, _ := playerRedisGet(sc, ownerepoch.HandoffKey(playerID))

		result, err := playerRedisEval(sc, luaMintEpochAndSetLocation, keys(playerID), mintLuaArgs("1", "awaiting-bytes", marker)...)
		require.NoError(t, err)
		require.Equal(t, "2", fmt.Sprint(result))
		// 源 scene 的取证脚本已删掉本族标记(同一步里读 epoch / location 自行裁决),重发不再认。这里用 DEL 模拟。
		mr.Del(ownerepoch.HandoffKey(playerID))
		result, err = playerRedisEval(sc, luaMintEpochAndSetLocation, keys(playerID), mintLuaArgs("1", "awaiting-bytes", marker)...)
		require.NoError(t, err)
		assert.Equal(t, "0", fmt.Sprint(result))
		assert.Equal(t, "2", ownerEpochRaw(t, sc, playerID))
	})

	t.Run("replay_after_location_changed_is_conflict", func(t *testing.T) {
		sc, _ := newTestSvcCtxWithWorldScenes(t)
		const playerID = uint64(6195)
		require.NoError(t, setPlayerKeyForTest(sc, ownerepoch.OwnerEpochKey(playerID), "1"))
		writeHandoffMarker(t, sc, playerID, 1)
		marker, _ := playerRedisGet(sc, ownerepoch.HandoffKey(playerID))

		result, err := playerRedisEval(sc, luaMintEpochAndSetLocation, keys(playerID), mintLuaArgs("1", "awaiting-bytes", marker)...)
		require.NoError(t, err)
		require.Equal(t, "2", fmt.Sprint(result))
		require.NoError(t, setPlayerKeyForTest(sc, getPlayerLocationKey(playerID), "someone-else-bytes"))
		result, err = playerRedisEval(sc, luaMintEpochAndSetLocation, keys(playerID), mintLuaArgs("1", "awaiting-bytes", marker)...)
		require.NoError(t, err)
		assert.Equal(t, "0", fmt.Sprint(result), "location 不是本请求写的那份:不是本请求生效")
		raw, _ := playerRedisGet(sc, getPlayerLocationKey(playerID))
		assert.Equal(t, "someone-else-bytes", raw)
	})

	t.Run("without_marker_replay_stays_conflict", func(t *testing.T) {
		sc, _ := newTestSvcCtxWithWorldScenes(t)
		const playerID = uint64(6196)
		require.NoError(t, setPlayerKeyForTest(sc, ownerepoch.OwnerEpochKey(playerID), "1"))

		result, err := playerRedisEval(sc, luaMintEpochAndSetLocation, keys(playerID), mintLuaArgs("1", "loc-bytes", "")...)
		require.NoError(t, err)
		require.Equal(t, "2", fmt.Sprint(result))
		result, err = playerRedisEval(sc, luaMintEpochAndSetLocation, keys(playerID), mintLuaArgs("1", "loc-bytes", "")...)
		require.NoError(t, err)
		assert.Equal(t, "0", fmt.Sprint(result), "不凭标记的铸造区分不开「我已生效」与「别人写了同样的值」,维持冲突")
		assert.Equal(t, "2", ownerEpochRaw(t, sc, playerID))
	})
}

// decodeMintReply:只有 ≤ -2 是重放识别命中(还原成正的 epoch);-1(标记已撤回)、0(冲突)、
// 正常新 epoch 原样透传。placePlayerLocation 每次都重新取 UpdateTime,没法经它确定地复现重放,
// 所以脚本侧由上面的直接 Eval 用例覆盖,Go 侧的拆解在这里单测。
func TestDecodeMintReply(t *testing.T) {
	cases := []struct {
		in       int64
		epoch    int64
		replayed bool
	}{
		{in: -2, epoch: 2, replayed: true},
		{in: -17, epoch: 17, replayed: true},
		{in: -1, epoch: -1, replayed: false},
		{in: 0, epoch: 0, replayed: false},
		{in: 5, epoch: 5, replayed: false},
	}
	for _, c := range cases {
		epoch, replayed := decodeMintReply(c.in)
		assert.Equal(t, c.epoch, epoch, "in=%d", c.in)
		assert.Equal(t, c.replayed, replayed, "in=%d", c.in)
	}
}

// S3L1-1 的服务端半边:跨 zone 第一条腿推重定向失败,回滚时 Redis 也出错。回 7,不发重定向;
// location 停在等待落点、epoch 停在已铸出的值(由源 scene 读 epoch 裁决为「已被放行」并重置
// 客户端);redis_error 计一次;旧场景人数不还(回滚没确认生效)。
func TestEnterScene_CrossZoneRedirectKafkaAndRollbackFailureLeavesAwaitingPlacement(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	sc.Kafka = &countingKafkaWriter{
		err: errors.New("broker unavailable"),
		// 写 Kafka 的那一刻起 Redis 全挂:紧随其后的回滚 EVAL 拿到错误(ERR 前缀,go-redis 不重试)。
		onWrite: func([]kafka.Message) { mr.SetError("ERR injected") },
	}
	sc.Config.KafkaWriteTimeoutSeconds = 1

	const (
		playerID = uint64(6197)
		oldScene = uint64(7197)
	)
	seedSceneOnNode(mr, 1, oldScene, "10", "3")
	require.NoError(t, UpdatePlayerLocation(context.Background(), sc, playerID, oldScene, "10", 1))
	adoptSceneMember(mr, oldScene, playerID)
	writeHandoffMarker(t, sc, playerID, 1)
	seedDefaultWorldChannel(t, mr, 2)

	redisErrBefore := enterSceneRollbackCount(t, rollbackOutcomeRedisError)
	rolledBefore := enterSceneRollbackCount(t, rollbackOutcomeRolledBack)
	logic := NewEnterSceneLogic(context.Background(), sc)
	logic.assignGateForZone = func(context.Context, *svc.ServiceContext, uint32, uint64) (*scene_manager.RedirectToGateInfo, error) {
		return &scene_manager.RedirectToGateInfo{TargetGateIp: "10.2.0.8", TargetGatePort: 7001}, nil
	}
	resp, err := logic.EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, ZoneId: 2,
		GateZoneId: 1, GateId: "1", GateInstanceId: "gate-uuid-test",
	})
	mr.SetError("")
	require.NoError(t, err)
	assert.Equal(t, constants.ErrKafkaRoute, resp.ErrorCode)
	assert.Nil(t, resp.Redirect)
	assert.Zero(t, resp.OwnerEpochAfterRollback, "回滚没确认生效:应答不对 epoch 做断言")

	assert.Equal(t, "2", ownerEpochRaw(t, sc, playerID), "回滚没落地:epoch 停在第一条腿铸出的值")
	loc, _ := GetPlayerLocation(context.Background(), sc, playerID)
	require.NotNil(t, loc)
	assert.Equal(t, uint32(2), loc.ZoneId)
	assert.Equal(t, "", loc.NodeId, "location 停在目标 zone 的等待落点")
	assert.Equal(t, uint64(2), loc.OwnerEpoch)
	oldCount := sceneCountText(sc, oldScene)
	assert.Equal(t, "2", oldCount, "回滚没确认生效,旧场景人数不还")
	assert.Equal(t, redisErrBefore+1, enterSceneRollbackCount(t, rollbackOutcomeRedisError))
	assert.Equal(t, rolledBefore, enterSceneRollbackCount(t, rollbackOutcomeRolledBack))
}

// 上一条用例留下的终态上,玩家被源 scene 踢回选服后从源 zone 重登:等待落点没有持有者,不过
// 换手门、不需要标记,照常铸造下一代落地。归属走真实查询分支(注入 HomeZone,不走
// AllowGateZoneAsHomeZone 的 dev 回落),未映射时按传送残留拒绝且一个字节不改。
func TestEnterScene_LoginAtSourceZoneOverUnrolledAwaitingPlacement(t *testing.T) {
	const (
		playerID = uint64(6198)
		sceneID  = uint64(7198)
	)
	setup := func(t *testing.T, homeZone *fakeHomeZoneClient) (*svc.ServiceContext, *[]kafka.Message) {
		t.Helper()
		sc, mr := newTestSvcCtxWithWorldScenes(t)
		captured := capturingKafkaWriter(sc)
		sc.HomeZone = homeZone
		seedSceneOnNode(mr, 1, sceneID, "10", "0")
		// zone 2 有活节点:等待落点不会被当成「已下线 zone 的陈旧位置」过滤掉。
		mr.ZAdd(nodeLoadKey(2), 0, "20")
		mr.Set(ownerepoch.OwnerEpochKey(playerID), "1")
		// 第一条腿铸出 2、写下 zone 2 的等待落点,回滚没落地。标记已被源 scene DEL。
		placed, err := placePlayerLocation(sc, playerID, 0, "", 2, placementGuard{observedEpoch: 1, mint: true})
		require.NoError(t, err)
		require.Equal(t, uint64(2), placed.epoch)
		return sc, captured
	}
	request := func() *scene_manager.EnterSceneRequest {
		return &scene_manager.EnterSceneRequest{OwnerRevision: 1,
			PlayerId: playerID, SceneId: sceneID, ZoneId: 1,
			GateZoneId: 1, GateId: "1", GateInstanceId: "gate-uuid-test",
		}
	}

	t.Run("mapped_lands", func(t *testing.T) {
		fake := &fakeHomeZoneClient{zone: 1}
		sc, captured := setup(t, fake)

		resp, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(request())
		require.NoError(t, err)
		assert.Equal(t, uint32(0), resp.ErrorCode)
		assert.Equal(t, 1, fake.calls, "消费等待落点必须真的查归属")
		assert.Equal(t, "3", ownerEpochRaw(t, sc, playerID))
		loc, _ := GetPlayerLocation(context.Background(), sc, playerID)
		require.NotNil(t, loc)
		assert.Equal(t, uint32(1), loc.ZoneId)
		assert.Equal(t, sceneID, loc.SceneId)
		assert.Equal(t, "10", loc.NodeId)
		assert.Equal(t, uint64(3), loc.OwnerEpoch)
		require.Len(t, *captured, 1)
		event := decodeRoutePlayerEvent(t, (*captured)[0])
		assert.Equal(t, uint64(3), event.OwnerEpoch)
		assert.Equal(t, uint32(1), event.HomeZoneId)
	})

	t.Run("unmapped_rejected_without_side_effects", func(t *testing.T) {
		fake := &fakeHomeZoneClient{err: status.Error(codes.NotFound, "error_code=2: no home zone mapping for player 6198")}
		sc, captured := setup(t, fake)
		awaitingRaw, _ := playerRedisGet(sc, getPlayerLocationKey(playerID))

		resp, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(request())
		require.NoError(t, err)
		assert.Equal(t, constants.ErrHomeZoneUnavailable, resp.ErrorCode)
		assert.Equal(t, 1, fake.calls)
		assert.Empty(t, *captured)
		assert.Equal(t, "2", ownerEpochRaw(t, sc, playerID))
		raw, _ := playerRedisGet(sc, getPlayerLocationKey(playerID))
		assert.Equal(t, awaitingRaw, raw)
		count := sceneCountText(sc, sceneID)
		assert.Equal(t, "0", count)
	})
}
