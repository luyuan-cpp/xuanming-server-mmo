#include "player/system/cosmetic_gift_remote.h"

#include <cstddef>
#include <cstdlib>
#include <string>
#include <utility>

#include "muduo/base/Logging.h"

#include "core/network/grpc_client_call.h"
#include "core/security/service_call_auth.h"
#include "engine/core/time/system/time.h"
#include "grpc_client/friend/friend_grpc_client.h"
#include "grpc_client/player_inbox/player_inbox_grpc_client.h"
#include "network/node_utils.h" // SendableGrpcNodes
#include "player/system/appearance_rules.h"
#include "proto/common/base/node.pb.h"
#include "proto/friend/friend.pb.h"
#include "proto/player_inbox/player_inbox.pb.h"
#include "table/proto/tip/player_inbox_error_tip.pb.h"
#include "thread_context/node_context_manager.h"
#include "utils/random/random.h"

namespace cosmetic_gift_remote
{
	using Outcome = PlayerAppearanceSystem::GiftDispatchOutcome;

	namespace
	{
		// 密钥每次现读:轮换之后以当前值为准(与 battle_terminal_query 同口径)。
		std::string SceneSecret()
		{
			const char *secret = std::getenv(kSceneSecretEnv);
			return secret != nullptr ? std::string(secret) : std::string();
		}

		// 能发的节点里随机挑一个(SendableGrpcNodes:有 READY 只挑 READY,没有再挑 IDLE / CONNECTING)。
		// 收件箱与好友服务都是全服一份、多副本,读写同一份 SQL,任一副本都行,不比对 zone;随机让卡住的副本只拖住一部分调用。
		entt::entity PickSendableNode(entt::registry &registry)
		{
			const auto sendable = SendableGrpcNodes(registry);
			if (sendable.empty())
			{
				return entt::null;
			}
			return sendable[tlsRandom.Rand<std::size_t>(0, sendable.size() - 1)];
		}

		std::string CreditReplyMethod()
		{
			return std::string(player_inbox::kPlayerInboxEnqueueCosmeticGiftCreditGrpcPath) + "/reply";
		}
	} // namespace

	CreditReplyVerdict ClassifyCreditReply(const bool callOk,
										   const player_inbox::CosmeticGiftCreditInboxResponse *reply,
										   const std::string_view expectedDigest,
										   const std::string_view secret,
										   const uint64_t nowMs)
	{
		if (!callOk || reply == nullptr)
		{
			// 超时、断线、收件箱回 gRPC 错误(角色这一次核不过回 Aborted,库故障回 Unavailable):没有回执,不是结论。
			return CreditReplyVerdict{Outcome::kOutcomeUnknown, false, "call_failed"};
		}
		if (secret.empty() || expectedDigest.empty() || reply->request_digest() != expectedDigest)
		{
			return CreditReplyVerdict{Outcome::kOutcomeUnknown, true, "receipt_digest_mismatch"};
		}
		if (!service_call_auth::Verify(CreditReplyMethod(), *reply, reply->auth(), kInboxCaller, secret, nowMs))
		{
			return CreditReplyVerdict{Outcome::kOutcomeUnknown, true, "receipt_not_verified"};
		}
		switch (reply->error_message().id())
		{
		case 0:
			// 新建,或同一礼单号的重复投递(含受赠方换主之前已收下的那张:赠礼域的收据不随换主失效)。
			return CreditReplyVerdict{Outcome::kAccepted, false, reply->created() ? "created" : "duplicate"};
		case kPlayerInboxRoleRemoved:
			// 收件箱只在没有这张礼单的收据时这样答(有收据按收据答)。
			return CreditReplyVerdict{Outcome::kRejectedTargetGone, false, "role_removed"};
		case kPlayerInboxIssuedOutOfWindow:
			// 同上,只在没有收据时这样答;调用方另按本地时钟复核签发时刻确实老过窗口加余量才采信。
			return CreditReplyVerdict{Outcome::kRejectedIssueExpired, false, "issued_out_of_window"};
		case kPlayerInboxFull:
			return CreditReplyVerdict{Outcome::kOutcomeUnknown, false, "inbox_full"};
		case kPlayerInboxPlayerNotFound:
			// 找不到角色不等于角色已删除(删除有专门的提示码):说不清,不退款,要人看。
			return CreditReplyVerdict{Outcome::kOutcomeUnknown, true, "player_not_found"};
		case kPlayerInboxIdempotencyConflict:
			// 同一礼单号、内容不同:本端重建的载荷变了,或礼单号被别处复用。
			return CreditReplyVerdict{Outcome::kOutcomeUnknown, true, "idempotency_conflict"};
		case kPlayerInboxDisabled:
			// 收件箱的 EnqueueTypes 没开赠礼到账:部署配置错。
			return CreditReplyVerdict{Outcome::kOutcomeUnknown, true, "credit_type_disabled"};
		default:
			return CreditReplyVerdict{Outcome::kOutcomeUnknown, true, "unexpected_tip"};
		}
	}

	PlayerAppearanceSystem::GiftSocialVerdict ClassifySocialReply(const bool callOk,
																	const friendpb::BatchCheckSocialRelationsResponse *reply)
	{
		PlayerAppearanceSystem::GiftSocialVerdict verdict;
		if (!callOk || reply == nullptr || reply->error_message().id() != 0)
		{
			return verdict;
		}
		verdict.available = true;
		verdict.hasBlock = reply->has_any_block();
		verdict.friendsFor7Days = reply->all_are_friends();
		return verdict;
	}

	void DispatchCredit(const Guid targetPlayerId,
						const player_inbox::CosmeticGiftCreditPayload &payload,
						const uint64_t issuedAtMs,
						PlayerAppearanceSystem::GiftDispatchDone done)
	{
		const uint64_t giftId = payload.gift_id();
		const std::string secret = SceneSecret();
		player_inbox::CosmeticGiftCreditInboxRequest request;
		request.set_recipient_player_id(targetPlayerId);
		request.set_issued_at_ms(issuedAtMs);
		if (!payload.SerializeToString(request.mutable_credit_payload()) || secret.empty() ||
			!service_call_auth::Sign(player_inbox::kPlayerInboxEnqueueCosmeticGiftCreditGrpcPath, request,
									 *request.mutable_auth(), kSceneCaller, secret, TimeSystem::NowMillisecondsUTC()))
		{
			LOG_ERROR << "[PlayerAppearance] metric=cosmetic_gift_credit_not_sent reason=cannot_sign gift_id=" << giftId
					  << " (" << kSceneSecretEnv << " is missing or shorter than 32 bytes; the gift stays pending)";
			done(Outcome::kOutcomeUnknown);
			return;
		}
		std::string digest = service_call_auth::Digest(request);
		auto &registry = tlsNodeContextManager.GetRegistry(common::base::PlayerInboxNodeService);
		const entt::entity node = PickSendableNode(registry);
		if (digest.empty() || node == entt::null)
		{
			LOG_WARN << "[PlayerAppearance] metric=cosmetic_gift_credit_not_sent reason=no_sendable_inbox_node gift_id=" << giftId
					 << " (the gift stays pending and is retried)";
			done(Outcome::kOutcomeUnknown);
			return;
		}
		// 回调只捕获值(礼单号、摘要、done),不捕获实体或组件;deadline 用收件箱的进程级默认(base_deploy_config 的 GrpcClient 块),
		// 它短于发件箱的在途超时 kCosmeticGiftDispatchTimeoutMs,回调总在超时判定之前回来。
		player_inbox::SendPlayerInboxEnqueueCosmeticGiftCredit(
			registry, node, request,
			[targetPlayerId, giftId, digest = std::move(digest), done = std::move(done)](
				const GrpcCallOutcome &outcome, const player_inbox::CosmeticGiftCreditInboxResponse *reply)
			{
				const CreditReplyVerdict verdict =
					ClassifyCreditReply(outcome.ok(), reply, digest, SceneSecret(), TimeSystem::NowMillisecondsUTC());
				const uint32_t tip = reply != nullptr ? reply->error_message().id() : 0u;
				if (verdict.alarm)
				{
					LOG_ERROR << "[PlayerAppearance] metric=cosmetic_gift_credit_reply_alarm reason=" << std::string(verdict.reason)
							  << " target_id=" << targetPlayerId << " gift_id=" << giftId << " tip=" << tip
							  << " (treated as outcome unknown; nothing is refunded)";
				}
				else if (verdict.outcome == Outcome::kOutcomeUnknown)
				{
					LOG_INFO << "[PlayerAppearance] gift credit outcome unknown: reason=" << std::string(verdict.reason)
							 << " target_id=" << targetPlayerId << " gift_id=" << giftId << " grpc_code=" << outcome.code
							 << " tip=" << tip << " message=" << outcome.message;
				}
				done(verdict.outcome);
			});
	}

	bool CheckSocial(const Guid senderId, const Guid targetId, PlayerAppearanceSystem::GiftSocialCheckDone done)
	{
		auto &registry = tlsNodeContextManager.GetRegistry(common::base::FriendNodeService);
		const entt::entity node = PickSendableNode(registry);
		if (node == entt::null)
		{
			LOG_WARN << "[PlayerAppearance] metric=cosmetic_gift_social_check_not_sent reason=no_sendable_friend_node"
					 << " sender_id=" << senderId;
			return false;
		}
		friendpb::BatchCheckSocialRelationsRequest request;
		request.add_side_a_player_ids(senderId);
		request.add_side_b_player_ids(targetId);
		request.set_min_friend_duration_ms(static_cast<int64_t>(player_appearance::kCosmeticGiftMinFriendDurationMs));
		friendpb::SendClientPlayerFriendBatchCheckSocialRelations(
			registry, node, request,
			[senderId, done = std::move(done)](const GrpcCallOutcome &outcome,
											   const friendpb::BatchCheckSocialRelationsResponse *reply)
			{
				const PlayerAppearanceSystem::GiftSocialVerdict verdict = ClassifySocialReply(outcome.ok(), reply);
				if (!verdict.available)
				{
					LOG_WARN << "[PlayerAppearance] metric=cosmetic_gift_social_check_unavailable sender_id=" << senderId
							 << " grpc_code=" << outcome.code
							 << " tip=" << (reply != nullptr ? reply->error_message().id() : 0u)
							 << " message=" << outcome.message;
				}
				done(verdict);
			});
		return true;
	}
} // namespace cosmetic_gift_remote
