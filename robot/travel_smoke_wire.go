package main

// travel-smoke 的「线上符号」隔离层:本文件是 robot 生产代码里**唯一**引用 TravelToZone 生成物的地方
// (单测 sync_smoke_scenario_test.go 构造回包体时直接用 scene.TravelToZoneResponse;那时 regen 早已落地)。
//
// 为什么单独一个文件:下面三个符号要等阶段 2 的 proto regen 才存在 ——
//
//	game.SceneSceneClientPlayerTravelToZoneMessageId   robot/generated/pb/game/message_id.go(proto-gen 从 proto/message_id.txt 整文件生成)
//	scene.TravelToZoneRequest / scene.TravelToZoneResponse   go/proto/scene/player_scene.pb.go
//
// 而且 robot 走 vendor 编译:regen 只更新 go/proto,还要把 go/proto/scene/player_scene.pb.go 逐字节同步到
// robot/vendor/proto/scene/(本机跑不了 `go mod vendor`,见 commit 0a25c828e 的说明)。
// 在那之前**只有本文件**编译不过,属预期;travel_smoke_scenario.go 只经由下面几个小函数碰这三个符号,
// 所以 proto 改名(服务名 / 字段名)时也只需要改这里。
//
// 服务名为什么是 SceneSceneClientPlayer 而不是设计文档 CZ-7 字面写的 ScenePlayer:后者是 gate→scene 的内部服务,
// 没有 OptionIsClientProtocolService,客户端包会在 gate 被当成非法包(见 proto/scene/player_scene.proto 的注释)。

import (
	"google.golang.org/protobuf/proto"

	"proto/common/base"
	"proto/scene"
	"robot/generated/pb/game"
)

// travelToZoneMessageId 是 TravelToZone 的消息号。号由 proto-gen 发(按号升序填 message_id.txt 的空洞,
// 无洞才取最大值 +1;墓碑号永不复用),所以只按常量名引用,任何地方都不许写死数字。
const travelToZoneMessageId uint32 = game.SceneSceneClientPlayerTravelToZoneMessageId

// newTravelToZoneRequest 构造传送请求。sceneConfigId=0 = 由目标 zone 的 scene_manager 挑默认大世界。
func newTravelToZoneRequest(targetZoneId, sceneConfigId uint32) proto.Message {
	return &scene.TravelToZoneRequest{TargetZoneId: targetZoneId, SceneConfigId: sceneConfigId}
}

// newTravelToZoneResponse 给只断言同步拒绝码的调用方一个空回包(team-smoke 的 S5b:在队伍里点传送被拒)。
func newTravelToZoneResponse() *scene.TravelToZoneResponse {
	return &scene.TravelToZoneResponse{}
}

// travelToZoneRejectTip 解 TravelToZone 回包体,返回同步拒绝码(0 = 已受理)。
//
// 契约只保证 id 非零即拒绝；C++ 成功时不创建 error_message，
// 但不要依赖字段是否存在。
// "已受理"只代表 scene 已冻结玩家并开始存盘,不代表已到达:到达 = 之后收到 msg 124;
// 受理后失败 = 之后收到 SendTipToClient(scene 已解冻,玩家留在原地)。
func travelToZoneRejectTip(body []byte) (uint32, error) {
	var resp scene.TravelToZoneResponse
	if err := proto.Unmarshal(body, &resp); err != nil {
		return 0, err
	}
	return resp.GetErrorMessage().GetId(), nil
}

// travelSmokeTicketBinding 取重定向票据里 CZ-8 的两个绑定字段:持票者 player_id 与 target_zone_id。
// 调用方拿去断言「票据是本人的、指向的正是本跳目标 zone」。
//
// 字段 5(player_id)/ 6(target_zone_id)是阶段 1 加进 GateTokenPayload 的,getter 随 2026-09-18
// 那轮 regen 落进 go/proto/common/base/message.pb.go 并已逐字节同步到 robot/vendor/proto/common/base/,
// 所以这里直接取真值 —— 在那之前这个函数返回 (0, 0, false),CZ-8 的两条断言被整体跳过。
//
// 不做「取到的值是不是 0」的判断:proto3 的标量字段没有存在性,0 和没填长得一样。真正的判据在
// verifyArrival —— 期望值是非 0 的 player_id 与目标 zone,服务端没填时断言自然会报出来,
// 而不是在这里被悄悄咽掉。
// 放在本文件而不是场景文件里,是为了让"依赖 regen 的符号"始终只有这一处。
func travelSmokeTicketBinding(payload *base.GateTokenPayload) (playerId uint64, targetZoneId uint32) {
	return payload.GetPlayerId(), payload.GetTargetZoneId()
}
