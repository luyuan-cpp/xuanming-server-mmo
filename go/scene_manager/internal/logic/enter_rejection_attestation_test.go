package logic

// EnterSceneResponse.rejected_before_placement_or_route(docs/design/scene-enter-chain-residuals.md §15):拒绝应答上
// "本次执行没写过落点、没推过路由 / 重定向"的事实声明,按执行路径置位,不按 error_code 推断。scene 只有它为 true、
// 且拒绝码在核过出处的白名单里,才在读不到 Redis 时盲踢、才重发托管改派。
// 变异:defer 恒填 true → RouteFailureAfterPlacement、SamePlacementRouteOnlyFailure 红;成功应答也填 → SuccessNeverClaims 红;
// routePlayerToGate 不置位 → SamePlacementRouteOnlyFailure 红;placeLocation 不恢复 / 一律清零 → PlaceLocation… 红;
// revokeUnqualifiedHolderOnLogin 不置位 → unqualified_holder_revoke_test.go 的 LoginRevokesUnqualifiedHolderAfterGrace 红。

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"proto/scene_manager"
	"scene_manager/internal/constants"
	"shared/ownerepoch"
)

func TestEnterSceneAttestation_RejectionBeforeAnyWriteSaysSo(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	writer := &countingKafkaWriter{}
	sc.Kafka = writer
	const targetID = uint64(2238)
	mr.Set(sceneNodeKey(testZoneId, targetID), "10")
	seedSceneMembers(mr, targetID, 4)
	seedNodeMembers(mr, testZoneId, "10", 4)
	mr.ZAdd(nodeLoadKey(testZoneId), 0, "10")

	resp, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: 5138, SceneId: targetID, ZoneId: testZoneId,
		GateZoneId: testZoneId, GateId: "not-a-number",
	})
	require.NoError(t, err)
	assert.Equal(t, constants.ErrInvalidGateID, resp.ErrorCode)
	assert.True(t, resp.RejectedBeforePlacementOrRoute, "网关号非法在任何预占与写之前就拒")
	assert.Equal(t, 0, writer.count())
}

// 换手门不认这份标记(18 的第一个出处):只读,拒在任何落点写之前。
func TestEnterSceneAttestation_HandoffGateRejectionSaysSo(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	captured := capturingKafkaWriter(sc)
	const (
		playerID = uint64(6138)
		oldScene = uint64(7138)
		targetID = uint64(7238)
	)
	seedSceneOnNode(mr, testZoneId, oldScene, "10", "3")
	seedSceneOnNode(mr, testZoneId, targetID, "20", "4")
	seedNodeMembers(mr, testZoneId, "20", 4)
	require.NoError(t, UpdatePlayerLocation(context.Background(), sc, playerID, oldScene, "10", testZoneId))
	adoptSceneMember(mr, oldScene, playerID)
	writeHandoffMarker(t, sc, playerID, 0) // 更早一代的标记,证明不了当前持有者已落盘

	resp, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, SceneId: targetID, ZoneId: testZoneId,
		GateZoneId: testZoneId, GateId: "1", GateInstanceId: "gate-uuid-test",
	})
	require.NoError(t, err)
	assert.Equal(t, constants.ErrHandoffPending, resp.ErrorCode)
	assert.True(t, resp.RejectedBeforePlacementOrRoute)
	assert.Empty(t, *captured)
}

// 落点已写、推路由失败:回滚了也不算"没写过"(回滚没成时等于已放行到别处)。
func TestEnterSceneAttestation_RouteFailureAfterPlacementDoesNotClaim(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	sc.Kafka = &countingKafkaWriter{err: errors.New("broker unavailable")}
	sc.Config.KafkaWriteTimeoutSeconds = 1
	const targetID = uint64(2239)
	mr.ZAdd(nodeLoadKey(testZoneId), 0, "10")
	mr.Set(sceneNodeKey(testZoneId, targetID), "10")
	seedSceneMembers(mr, targetID, 0)
	seedNodeMembers(mr, testZoneId, "10", 0)

	resp, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: 5139, SceneId: targetID, ZoneId: testZoneId,
		GateZoneId: testZoneId, GateId: "1", GateInstanceId: "gate-uuid-test", RequestId: "attestation-route-failure",
	})
	require.NoError(t, err)
	assert.Equal(t, constants.ErrKafkaRoute, resp.ErrorCode)
	assert.False(t, resp.RejectedBeforePlacementOrRoute)
}

// 同一落点重连、身份没变:不写任何东西,只推路由;推送报错时 broker 也可能已投递,同样不算"没推过"。
func TestEnterSceneAttestation_SamePlacementRouteOnlyFailureDoesNotClaim(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	writer := &countingKafkaWriter{err: errors.New("broker unavailable")}
	sc.Kafka = writer
	sc.Config.KafkaWriteTimeoutSeconds = 1
	const (
		playerID = uint64(6639)
		s1       = uint64(7739)
	)
	seedSceneOnNode(mr, testZoneId, s1, "10", "1")
	seedNodeMembers(mr, testZoneId, "10", 1)
	before := identSeedLocation(t, sc, playerID, &scene_manager.PlayerLocation{
		SceneId: s1, NodeId: "10", ZoneId: testZoneId, OwnerEpoch: 1, UpdateTime: 100,
		SessionId: 22, LoginGeneration: identGenB, GateInstanceId: "gate-b-uuid",
	})
	adoptSceneMember(mr, s1, playerID)
	adoptNodeMember(mr, testZoneId, "10", playerID)

	resp, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: playerID, SceneId: s1, ZoneId: testZoneId, SessionId: 22, LoginGeneration: identGenB,
		GateZoneId: testZoneId, GateId: "2", GateInstanceId: "gate-b-uuid",
	})
	require.NoError(t, err)
	assert.Equal(t, constants.ErrKafkaRoute, resp.ErrorCode)
	assert.Equal(t, before, identLocationRaw(t, sc, playerID), "身份没变:一个字节都不写")
	assert.Equal(t, 1, writer.count(), "推过一次")
	assert.False(t, resp.RejectedBeforePlacementOrRoute)
}

func TestEnterSceneAttestation_SuccessNeverClaims(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	sc.Kafka = &countingKafkaWriter{}
	const targetID = uint64(2240)
	mr.ZAdd(nodeLoadKey(testZoneId), 0, "10")
	mr.Set(sceneNodeKey(testZoneId, targetID), "10")
	seedSceneMembers(mr, targetID, 0)
	seedNodeMembers(mr, testZoneId, "10", 0)

	resp, err := NewEnterSceneLogic(context.Background(), sc).EnterScene(&scene_manager.EnterSceneRequest{OwnerRevision: 1,
		PlayerId: 5140, SceneId: targetID, ZoneId: testZoneId,
		GateZoneId: testZoneId, GateId: "1", GateInstanceId: "gate-uuid-test", RequestId: "attestation-success",
	})
	require.NoError(t, err)
	require.Equal(t, uint32(0), resp.ErrorCode)
	assert.False(t, resp.RejectedBeforePlacementOrRoute)
}

// placeLocation:落点 Lua 自己回「什么都没改」(-1 撤回 / 0 冲突)时恢复成写之前的值;写成了就置位。
func TestEnterSceneAttestation_PlaceLocationCountsOnlyWritesThatMayHaveApplied(t *testing.T) {
	sc, mr := newTestSvcCtxWithWorldScenes(t)
	const playerID = uint64(6140)
	_, err := placePlayerLocation(sc, playerID, 7140, "10", testZoneId, placementGuard{mint: true})
	require.NoError(t, err)
	writeHandoffMarker(t, sc, playerID, 1)
	verdict, err := checkHandoffCommitted(sc, playerID, 1)
	require.NoError(t, err)
	require.True(t, verdict.committed)

	mr.Del(ownerepoch.HandoffKey(playerID)) // 预检之后、落点之前,源端撤回了标记
	withdrawn := NewEnterSceneLogic(context.Background(), sc)
	_, err = withdrawn.placeLocation(playerID, 7240, "20", testZoneId,
		placementGuard{observedEpoch: 1, mint: true, requiredMarker: verdict.marker})
	require.ErrorIs(t, err, errHandoffWithdrawn)
	assert.False(t, withdrawn.placementOrRouteAttempted)
	assert.Equal(t, "1", ownerEpochRaw(t, sc, playerID))

	conflict := NewEnterSceneLogic(context.Background(), sc)
	conflict.placementOrRouteAttempted = true // 本次执行之前已经写过别的
	_, err = conflict.placeLocation(playerID, 7240, "20", testZoneId, placementGuard{observedEpoch: 0, mint: true})
	require.ErrorIs(t, err, errOwnerEpochConflict)
	assert.True(t, conflict.placementOrRouteAttempted, "恢复的是写之前的值,不是一律清零")

	placed := NewEnterSceneLogic(context.Background(), sc)
	_, err = placed.placeLocation(playerID, 7240, "20", testZoneId, placementGuard{observedEpoch: 1, mint: true})
	require.NoError(t, err)
	assert.True(t, placed.placementOrRouteAttempted)
}
