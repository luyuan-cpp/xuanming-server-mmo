#pragma once

// 「哪些客户端消息号是 GM 指令」的唯一清单(P0-a)。
//
// 为什么与 gate_security.h 分开两个头:
//   gate_security.h 刻意**不依赖 muduo / protobuf / 引擎**,好让
//   cpp/nodes/gate/tests/gate_security_test.cpp 能在没有整套 C++ 引擎的机器上
//   直接 g++ 编出来(那份测试的文件头写了编译命令)。而消息号常量住在生成的
//   service_metadata 头里,它们 `#include` 对应的 `.pb.h` —— 一旦把这些包含拉进
//   gate_security.h,那份独立单测就再也编不动了。所以策略(看运行模式给结论)
//   留在 gate_security.h,清单(看 message_id)放这里。
//
// 为什么用生成常量而不是字面量 37/49/94/95/175/187:
//   message_id 由生成器发号。RpcChannel 批 7 起活号不再变、删掉的方法转为
//   `N=reserved:` 墓碑(docs/design/muduo-rpc-channel.md §20),但停服重新发号
//   (client-access-band-routing.md D52)仍会整体改号。写字面量的清单会在那次 regen
//   之后静默指向别的 RPC —— 那时闸门要么拦错人,要么把 GM 指令重新放出去,而且没有
//   任何编译错误;生成常量则跟着号一起变,删掉的方法直接编译失败。
//
// 维护规矩:**新加任何 Gm* / Debug* / Test* 客户端 RPC,必须同时加进本表**。
// 更好的做法是根本不要把它们标 `OptionIsClientProtocolService`(参照
// proto/trade/trade_admin.proto:14 与 go/guild/internal/session/session.go 的
// ClientMethods 白名单),本表只是给"已经放出去的那几条"兜底。
//
// 登记进本表 = 这条 RPC 在非 dev/test 环境被**整条关掉**,不是给它加了鉴权:dev/test 下任何
// 过了会话校验的客户端都能调。

#include "rpc/service_metadata/match_service_service_metadata.h"
#include "rpc/service_metadata/player_afk_pass_service_metadata.h"
#include "rpc/service_metadata/player_attribute_service_metadata.h"
#include "rpc/service_metadata/player_bag_service_metadata.h"
#include "rpc/service_metadata/player_currency_service_metadata.h"
#include "rpc/service_metadata/player_pet_service_metadata.h"

namespace gate_gm_client_messages
{

// 今天经 gate 对客户端可达的全部 GM 指令。
// 口径 = proto 里 `rpc Gm*` 且所属 service 标了 `OptionIsClientProtocolService`。
//
// 不在本表里的 GM RPC,是因为它们本来就到不了客户端,别往里加:
//   * Gate/Scene.GmGracefulShutdown(125/126)、TradeAdmin.SeedListing(199)、
//     LoginAdmin.*(111)、dbTest(3)、SceneSceneTest(18):同上,且前两条另有
//     HMAC 签名鉴权(gate_security.h VerifyGmRequestFromEnv)。
inline constexpr uint32_t kGmClientMessageIds[] = {
	SceneCurrencyClientPlayerGmAddCurrencyMessageId,
	SceneCurrencyClientPlayerGmDeductCurrencyMessageId,
	SceneCurrencyClientPlayerGmBlockCurrencyMessageId,
	SceneCurrencyClientPlayerGmUnblockCurrencyMessageId,
	SceneAttributeClientPlayerGmSetPlayerLevelMessageId,
	ScenePetClientPlayerGmGrantPetMessageId,
	// 发任意物品 / 装备(docs/design/equipment-attributes.md §4.6)。常量由 proto-gen 按
	// proto/scene/player_bag.proto 的 `rpc GmGrantItem` 生成进 player_bag_service_metadata.h。
	SceneBagClientPlayerGmGrantItemMessageId,
	// 设定挂机月卡剩余时长(docs/design/afk-monthly-card.md §4.3),联调与 robot 用。常量由 proto-gen 按
	// proto/scene/player_afk_pass.proto 的 `rpc GmSetAfkPass` 生成进 player_afk_pass_service_metadata.h。
	SceneAfkPassClientPlayerGmSetAfkPassMessageId,
	// 把《群仙问道赛》当前赛季推进到下一阶段(docs/design/smoke-only-defect-gates.md 第 7 节 B 第 5 条),冒烟与联调用。
	// 常量由 proto-gen 按 proto/match/match_service.proto 的 `rpc GmAdvanceTournamentStage` 生成进
	// match_service_service_metadata.h;match 侧第二道锁读 MATCH_RUN_MODE(go/match/internal/svc/run_mode.go)。
	MatchServiceGmAdvanceTournamentStageMessageId,
};

// 线性扫 9 个 uint32 —— 在每条客户端包的热路径上,但这比任何哈希表都快,
// 而且没有静态初始化顺序问题。加到几十条再考虑换 switch。
inline bool IsGmClientMessage(uint32_t messageId)
{
	for (const uint32_t gmId : kGmClientMessageIds)
	{
		if (gmId == messageId)
		{
			return true;
		}
	}
	return false;
}

} // namespace gate_gm_client_messages
