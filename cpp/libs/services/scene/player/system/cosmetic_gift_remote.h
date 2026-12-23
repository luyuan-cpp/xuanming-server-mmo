#pragma once

// 好友外观赠礼的两次远程调用(docs/design/fair-monetization-v2-asset-seams.md §2.5 第 1 条):
//   1. 扣款之前的社交校验:friend 服务 ClientPlayerFriend.BatchCheckSocialRelations(7 天互为好友、双方无拉黑);
//   2. 存盘提交之后的入账投递:player_inbox 服务 PlayerInbox.EnqueueCosmeticGiftCredit(生产方 SCENE、请求号 = 礼单号)。
// PlayerAppearanceSystem 没装测试注入点时调这里。把一次调用的结果归成结论的是纯函数,单测直接测。
//
// 入账投递的鉴权与回执沿用 scene → match 那一套(battle_terminal_query.h):
//   - 请求由 "scene" 用场景密钥(MMORPG_ACCOUNT_DIRECTORY_SECRET_SCENE,与 FetchItems / AckItems 同一把)按方法名签,
//     签名不能拿去重放别的方法;
//   - 回执必须由 "inbox" 用同一把密钥按「方法名 + /reply」签,request_digest 等于本次请求清空 auth 之后的摘要。
//     伪造的「角色已删除」「签发过期」会让送礼方拿回灵石,所以核不过的回执一律按结局未知处理,不退款。
//
// 线程模型:只在 scene loop 线程调用;完成回调也在 loop 线程,只捕获值,不持有实体或组件。

#include <cstdint>
#include <string_view>

#include "player/system/player_appearance.h"

namespace friendpb
{
	class BatchCheckSocialRelationsResponse;
}

namespace player_inbox
{
	class CosmeticGiftCreditInboxResponse;
}

namespace cosmetic_gift_remote
{
	inline constexpr std::string_view kSceneCaller = "scene";
	inline constexpr std::string_view kInboxCaller = "inbox";
	// 与 go/shared/accountdirectory.SceneSecretEnv 同一个环境变量。
	inline constexpr char kSceneSecretEnv[] = "MMORPG_ACCOUNT_DIRECTORY_SECRET_SCENE";

	// 一次入账投递的结论。alarm = 这个答复不该出现(配置错、版本错位、回执伪造或收件箱自相矛盾),调用方打 ERROR。
	struct CreditReplyVerdict
	{
		PlayerAppearanceSystem::GiftDispatchOutcome outcome{PlayerAppearanceSystem::GiftDispatchOutcome::kOutcomeUnknown};
		bool alarm{false};
		std::string_view reason; // 只进日志(英文),指向静态字面量
	};

	// 把一次入账调用的结果归成结论(设计 §2.3「结局映射」)。
	//   callOk:gRPC 状态是否 OK;reply:只在 callOk 时可能非空;expectedDigest:本次请求清空 auth 之后的摘要;
	//   secret:场景密钥;nowMs:核签名时间窗用的当前时刻(Unix 毫秒)。只读参数,不碰任何状态。
	// 回执核不过(缺、摘要不符、验签不过)一律结局未知;核过之后按带内提示码:
	//   0(新建或同一礼单号的重复,含受赠方换主之前已收下的那张)→ 已收下;角色已删除 → 终局拒绝(对方不在);
	//   签发时刻出窗 → 终局拒绝(签发过期,另由调用方按本地时钟复核);收件箱满 → 结局未知;
	//   找不到角色、幂等冲突、类型未开放与其余一切 → 结局未知并告警。
	CreditReplyVerdict ClassifyCreditReply(bool callOk,
										   const player_inbox::CosmeticGiftCreditInboxResponse *reply,
										   std::string_view expectedDigest,
										   std::string_view secret,
										   uint64_t nowMs);

	// 把一次社交校验调用的结果归成判定:调用失败、缺回包、带内错误码都是 available = false(调用方回服务不可用)。
	PlayerAppearanceSystem::GiftSocialVerdict ClassifySocialReply(bool callOk,
																	const friendpb::BatchCheckSocialRelationsResponse *reply);

	// 生产投递注入点,契约同 PlayerAppearanceSystem::GiftCreditDispatcher:done 恰好调用一次。
	// 没发出去(没有场景密钥、签不了名、没有能发的收件箱节点)时在本次调用栈内当场回调结局未知,由调用方退避重投。
	void DispatchCredit(Guid targetPlayerId,
						const player_inbox::CosmeticGiftCreditPayload &payload,
						uint64_t issuedAtMs,
						PlayerAppearanceSystem::GiftDispatchDone done);

	// 生产社交校验注入点,契约同 PlayerAppearanceSystem::GiftSocialChecker:
	// 返回 true = 已发出,done 之后在 loop 线程恰好调用一次,从不在本次调用栈内调用(生成客户端的 GrpcDone 契约);
	// 返回 false = 没发出去(没有能发的 friend 节点),done 不会被调用。
	bool CheckSocial(Guid senderId, Guid targetId, PlayerAppearanceSystem::GiftSocialCheckDone done);
} // namespace cosmetic_gift_remote
