#include "player_appearance.h"

#include <algorithm>
#include <cstdlib>
#include <limits>
#include <unordered_map>
#include <unordered_set>
#include <utility>
#include <vector>

#include "muduo/base/Logging.h"
#include "muduo_grpc/channel.h"

#include "actor/actor_net_id.h"
#include "core/security/service_call_auth.h"
#include "engine/core/time/system/time.h"
#include "engine/core/type_define/player_guid_comp.h"
#include "grpc_client/data_service/data_service_grpc_client.h"
#include "modules/bag/bag_service.h"
#include "modules/bag/comp/player_bags_comp.h"
#include "modules/currency/constants/currency.h"
#include "modules/currency/system/currency_system.h"
#include "modules/id_segment/guid_segment_registry.h"
#include "modules/scene/comp/scene_comp.h"
#include "network/client_message_sender.h"
#include "node/system/node/muduo_grpc_channel_slot.h"
#include "player/system/afk_pass.h"
#include "player/system/afk_pass_rules.h"
#include "player/system/appearance_rules.h"
#include "player/system/client_request_ledger.h"
#include "player/system/player_equipment_material_reward.h"
#include "player/system/player_level_rules.h"
#include "player/system/player_lifecycle.h"
#include "player/system/player_mutability.h"
#include "player/system/player_travel_pass.h"
#include "proto/battle/battle_data.pb.h"
#include "proto/common/base/node.pb.h"
#include "proto/common/component/actor_comp.pb.h"
#include "proto/common/component/player_comp.pb.h"
#include "proto/common/component/player_pet_comp.pb.h"
#include "proto/common/component/player_skill_comp.pb.h"
#include "proto/common/database/player_cache.pb.h"
#include "proto/common/rollback/transaction_log.pb.h"
#include "proto/data_service/data_service.pb.h"
#include "proto/player_inbox/player_inbox.pb.h"
#include "proto/scene/player_appearance.pb.h"
#include "proto/scene/scene_info.pb.h"
#include "rpc/service_metadata/player_appearance_service_metadata.h"
#include "spatial/system/view.h"
#include "table/code/appearancerule_table.h"
#include "table/code/appearanceseries_table.h"
#include "table/code/characterappearance_table.h"
#include "table/code/cosmeticshowcase_table.h"
#include "table/code/item_table.h"
#include "table/code/pet_table.h"
#include "table/code/petcosmetic_table.h"
#include "table/code/skill_table.h"
#include "table/code/skillvfxcosmetic_table.h"
#include "table/code/spiritshopgoods_table.h"
#include "table/code/travelpassseason_table.h"
#include "table/proto/tip/appearance_error_tip.pb.h"
#include "table/proto/tip/asset_error_tip.pb.h"
#include "table/proto/tip/common_error_tip.pb.h"
#include "table/proto/tip/pet_error_tip.pb.h"
#include "table/proto/tip/player_inbox_error_tip.pb.h"
#include "thread_context/ecs_context.h"
#include "thread_context/node_context_manager.h"

namespace
{
	constexpr const char *kSecretEnv = "MMORPG_ACCOUNT_DIRECTORY_SECRET_SCENE";

	// 一名玩家待做的目录外观同步。同步是幂等的投影刷新(data_service 只写权威已提交值,见 RequestDirectorySync),
	// 所以只记最新的一个目标,旧目标没有补发的意义。
	struct DirectorySyncState
	{
		std::string targetAppearanceId;
		bool rpcInFlight{false};
		// 为真:目标来自一次永久外观变更的提交,发不成就退避重试到 data_service 确认为止,实体销毁也不丢。
		// 为假:载入时的对账,只发一次,不成就结清(下次载入再对)。一旦为真就保持到条目结清。
		bool retryUntilAcked{false};
		uint32_t retryAttempts{0};
		uint64_t nextRetryAtMs{0};
	};

	struct ActiveCityCelebration
	{
		uint64_t celebrationId{0};
		Guid casterPlayerId{0};
		std::string casterName;
		uint32_t itemConfigId{0};
		uint32_t bindGoldReward{0};
		uint64_t startedAtSec{0};
		uint64_t expiresAtSec{0};
		uint32_t sceneConfigId{0};
		std::unordered_set<Guid> claimedPlayerIds;
	};

	// 好友赠礼发件箱里一条记录的运行期投递状态。记录本身在存档里,见下文「好友赠礼发件箱」一段。
	struct GiftDispatchState
	{
		// 登记时已经落盘的签发时刻。存档现值与它不同 = 这条记录刚重新签发、新值还没落盘:不投,等提交回调重新登记。
		uint64_t committedIssuedAtMs{0};
		bool inFlight{false};
		// 在途那一次投递的编号。结局回调带着它回来,对不上(超时之后已经重投过)就不作数。
		uint64_t inFlightToken{0};
		uint64_t inFlightSinceMs{0};
		uint32_t retryAttempts{0};
		uint64_t nextRetryAtMs{0}; // 0 = 没有排重投
	};

	enum class GiftOutboxKind : uint8_t
	{
		kDelivery, // 送礼方的待投递:向受赠方收件箱投入账消息
		kRefund,   // 受赠方的待退回:向送礼方收件箱投退回消息
	};

	struct PlayerGiftOutboxState
	{
		std::unordered_map<uint64_t, GiftDispatchState> deliveries; // 礼单号 -> 投递状态
		std::unordered_map<uint64_t, GiftDispatchState> refunds;    // 礼单号 -> 投递状态
	};

	// 运行期在途试用表(playerId -> trialExpiresAtSec):表空时 Tick O(1) 返回。
	thread_local std::unordered_map<Guid, uint64_t> tlsActiveTrials;
	// 运行期目录永久外观同步表:只有待发 / 在途的同步才有条目,data_service 确认(或载入对账的那一次发完)就删。
	// 条目不随玩家实体销毁而删(OnPlayerDestroyed):下线、换节点之后照样重试到确认。条目数上限是「在本节点改过永久外观、
	// 而 data_service 还没确认」的玩家数,改外观本身是低频操作。
	thread_local std::unordered_map<Guid, DirectorySyncState> tlsDirectorySyncs;
	// 运行期主城全城同乐演出表(sceneId -> 活跃演出列表，每分线硬上限 5 场，纯内存不落库)。
	thread_local std::unordered_map<uint64_t, std::vector<ActiveCityCelebration>> tlsSceneCelebrations;
	thread_local uint64_t tlsNextCelebrationId = 1ULL;
	// 运行期好友赠礼发件箱表(playerId -> 这名玩家已落盘、还没有结局的赠礼记录的投递状态)。只有实体在本节点的玩家才有条目,
	// 实体销毁即删(OnPlayerDestroyed):落结局要改存档,人不在本节点就落不了;记录在存档里,下次载入重新登记、重投。
	// 表空时 Tick O(1) 返回。
	thread_local std::unordered_map<Guid, PlayerGiftOutboxState> tlsGiftOutboxes;
	// 在途投递的编号,只用来把结局回调和它那一次投递对上;进程内唯一即可,不落盘、不出进程(礼单号另由发号器发)。
	thread_local uint64_t tlsNextGiftDispatchToken = 1ULL;
	thread_local PlayerAppearanceSystem::TestHooks tlsTestHooks;

	void ResolvePlayerScene(entt::entity player, uint64_t &outSceneId, uint32_t &outSceneConfigId)
	{
		outSceneId = 0;
		outSceneConfigId = 0;
		if (tlsTestHooks.overrideSceneConfigId != 0 || tlsTestHooks.overrideSceneId != 0)
		{
			outSceneId = tlsTestHooks.overrideSceneId != 0 ? tlsTestHooks.overrideSceneId : 1ULL;
			outSceneConfigId = tlsTestHooks.overrideSceneConfigId;
			return;
		}
		if (const auto *sceneEntity = tlsEcs.actorRegistry.try_get<SceneEntityComp>(player);
			sceneEntity != nullptr && sceneEntity->sceneEntity != entt::null)
		{
			if (const auto *sceneInfo = tlsEcs.sceneRegistry.try_get<SceneInfoComp>(sceneEntity->sceneEntity))
			{
				outSceneId = sceneInfo->scene_id();
				outSceneConfigId = sceneInfo->scene_config_id();
			}
		}
	}

	void PruneExpiredCelebrations(std::vector<ActiveCityCelebration> &list, uint64_t nowUnixSec)
	{
		list.erase(std::remove_if(list.begin(), list.end(),
								  [nowUnixSec](const ActiveCityCelebration &c)
								  { return c.expiresAtSec <= nowUnixSec; }),
				   list.end());
	}

	void FillCelebrationView(const ActiveCityCelebration &c, Guid viewerId, CityCelebrationView &out)
	{
		out.set_celebration_id(c.celebrationId);
		out.set_caster_player_id(c.casterPlayerId);
		out.set_caster_name(c.casterName);
		out.set_item_config_id(c.itemConfigId);
		out.set_bind_gold_reward(c.bindGoldReward);
		out.set_started_at_sec(c.startedAtSec);
		out.set_expires_at_sec(c.expiresAtSec);
		out.set_scene_config_id(c.sceneConfigId);
		out.set_claimed_by_me(c.claimedPlayerIds.find(viewerId) != c.claimedPlayerIds.end());
	}

	void BroadcastCityCelebration(entt::entity caster, uint64_t sceneId, const CityCelebrationNotify &notify)
	{
		if (tlsTestHooks.celebrationBroadcast)
		{
			tlsTestHooks.celebrationBroadcast(sceneId, notify);
			return;
		}
		// 广播给同一场景分线内全部在线玩家（不跨分线，不影响战斗结算）。
		for (auto entity : tlsEcs.actorRegistry.view<PlayerGuidComp, SceneEntityComp>())
		{
			uint64_t targetSceneId = 0;
			uint32_t targetSceneCfg = 0;
			ResolvePlayerScene(entity, targetSceneId, targetSceneCfg);
			if (targetSceneId == sceneId)
			{
				SendToPlayerClient(SceneAppearanceClientPlayerNotifyCityCelebrationMessageId, notify, entity);
			}
		}
		(void)caster;
	}

	bool LoadCurrentRule(player_appearance::Rule &rule, const char *&problem)
	{
		const auto &rows = AppearanceRuleTableManager::Instance().FindAll().data();
		if (rows.empty())
		{
			problem = "AppearanceRule table is empty";
			return false;
		}
		const auto &row = *rows.begin();
		rule = player_appearance::Rule{
			row.card_item_id(),
			row.card_item_count(),
			row.trial_duration_seconds(),
			row.mall_sku_id(),
			row.mall_price_fen(),
		};
		problem = player_appearance::RuleProblem(rule);
		if (problem != nullptr)
		{
			return false;
		}
		if (!ItemTableManager::Instance().Exists(rule.cardItemId))
		{
			problem = "card_item_id does not exist in Item table";
			return false;
		}
		return true;
	}

	struct EnabledAppearanceMeta
	{
		uint32_t configId{0};
		bool cardUnlockable{false};
	};

	// 按 appearance_id 查找已启用的配置行,返回其永久主键与是否允许形象卡兑换(找不到或未启用 configId=0)。
	// 不返回行指针,遵循热更快照边界约定。
	EnabledAppearanceMeta FindEnabledAppearance(std::string_view appearanceId)
	{
		if (appearanceId.empty())
		{
			return {};
		}
		const auto &rows = CharacterAppearanceTableManager::Instance().FindAll().data();
		for (const auto &row : rows)
		{
			if (row.enabled() != 0 && row.appearance_id() == appearanceId)
			{
				return EnabledAppearanceMeta{row.id(), row.card_unlockable() != 0};
			}
		}
		return {};
	}

	// 按 appearance_id 查找任意配置行(含 enabled=0),用于首次切换/读面板时保留旧永久外观的拥有位。
	uint32_t FindAppearanceConfigIdAny(std::string_view appearanceId)
	{
		if (appearanceId.empty())
		{
			return 0;
		}
		const auto &rows = CharacterAppearanceTableManager::Instance().FindAll().data();
		for (const auto &row : rows)
		{
			if (row.appearance_id() == appearanceId)
			{
				return row.id();
			}
		}
		return 0;
	}

	uint32_t CheckMutabilityTip(entt::entity player)
	{
		switch (player_mutability::ClassifyPlayerMutability(player))
		{
		case player_mutability::PlayerMutability::kMutable:
			return kSuccess;
		case player_mutability::PlayerMutability::kFrozen:
		case player_mutability::PlayerMutability::kTravelHandoff:
		case player_mutability::PlayerMutability::kExiting:
			return static_cast<uint32_t>(kAppearanceFrozen);
		case player_mutability::PlayerMutability::kOwnerEpochUnknown:
		default:
			return static_cast<uint32_t>(kServiceUnavailable);
		}
	}

	void RequestSave(entt::entity player, const char *reason)
	{
		if (tlsTestHooks.save)
		{
			tlsTestHooks.save(player, reason);
			return;
		}
		PlayerLifecycleSystem::RequestKeyProgressSave(player, reason);
	}

	void BroadcastAppearanceChanged(entt::entity player,
									Guid playerId,
									const std::string &effectiveAppearanceId,
									bool isTrial,
									uint64_t trialExpiresAt)
	{
		ActorAppearanceChangedS2C msg;
		msg.set_entity(actor_net_id::Of(tlsEcs.actorRegistry, player));
		msg.set_player_id(playerId);
		msg.set_appearance_id(effectiveAppearanceId);
		msg.set_is_trial(isTrial);
		msg.set_trial_expires_at(isTrial ? trialExpiresAt : 0);

		if (tlsTestHooks.broadcast)
		{
			tlsTestHooks.broadcast(player, msg);
			return;
		}
		SendToPlayerClient(SceneAppearanceClientPlayerNotifyActorAppearanceChangedMessageId, msg, player);
		ViewSystem::BroadcastMessageToVisiblePlayers(
			player, SceneAppearanceClientPlayerNotifyActorAppearanceChangedMessageId, msg);
	}

	void PushStateNotify(entt::entity player, const AppearanceStateNotify &notify)
	{
		if (tlsTestHooks.notify)
		{
			tlsTestHooks.notify(player, notify);
			return;
		}
		SendToPlayerClient(SceneAppearanceClientPlayerNotifyAppearanceStateMessageId, notify, player);
	}

	entt::entity PickReadyDataServiceNode()
	{
		auto &registry = tlsNodeContextManager.GetRegistry(common::base::DataServiceNodeService);
		for (auto entity : registry.view<NodeInfo, MuduoGrpcChannelPtr>())
		{
			const auto &channel = registry.get<MuduoGrpcChannelPtr>(entity);
			if (channel && channel->GetState(/*tryToConnect=*/true) == muduo_grpc::ConnectivityState::kReady)
			{
				return entity;
			}
		}
		return entt::null;
	}

	bool SendUpdateRoleAppearanceRpc(data_service::UpdateRoleAppearanceRequest &request,
									 uint64_t nowMs,
									 PlayerAppearanceSystem::DirectorySyncDone done)
	{
		if (tlsTestHooks.directorySync)
		{
			return tlsTestHooks.directorySync(request, std::move(done));
		}
		const char *secret = std::getenv(kSecretEnv);
		if (secret == nullptr || !service_call_auth::Sign(
									 data_service::kDataServiceUpdateRoleAppearanceGrpcPath,
									 request,
									 *request.mutable_auth(),
									 "scene",
									 secret,
									 nowMs))
		{
			LOG_ERROR << "[PlayerAppearance] failed to sign UpdateRoleAppearance: missing or invalid " << kSecretEnv;
			return false;
		}
		const entt::entity node = PickReadyDataServiceNode();
		if (node == entt::null)
		{
			LOG_WARN << "[PlayerAppearance] no ready data_service node for UpdateRoleAppearance: player_id="
					 << request.player_id();
			return false;
		}
		data_service::SendDataServiceUpdateRoleAppearance(
			tlsNodeContextManager.GetRegistry(common::base::DataServiceNodeService),
			node,
			request,
			[done = std::move(done)](const GrpcCallOutcome &outcome,
									 const data_service::UpdateRoleAppearanceResponse *reply)
			{
				done(outcome.ok(), reply);
			});
		return true;
	}

	// 一次同步没成(发不出去 / 调用失败)。变更提交的同步退避重试;载入对账只发这一次,条目就此结清。
	// 按 id 重新查表:调用方手里的迭代器可能已被同步回调(单测的传输钩子)改过。
	void OnDirectorySyncAttemptFailed(Guid playerId, const std::string &sentAppearance, uint64_t nowMs)
	{
		auto it = tlsDirectorySyncs.find(playerId);
		if (it == tlsDirectorySyncs.end())
		{
			return;
		}
		it->second.rpcInFlight = false;
		if (!it->second.retryUntilAcked)
		{
			tlsDirectorySyncs.erase(it);
			LOG_INFO << "[PlayerAppearance] metric=directory_appearance_reconcile_unconfirmed player_id=" << playerId
					 << " appearance_id=" << sentAppearance << " (not retried; the next load reconciles again)";
			return;
		}
		++it->second.retryAttempts;
		it->second.nextRetryAtMs = nowMs + player_appearance::DirectorySyncRetryDelayMs(it->second.retryAttempts);
		LOG_WARN << "[PlayerAppearance] metric=directory_appearance_sync_retry player_id=" << playerId
				 << " appearance_id=" << sentAppearance << " attempts=" << it->second.retryAttempts;
	}

	void DispatchDirectorySync(Guid playerId, uint64_t nowMs)
	{
		auto it = tlsDirectorySyncs.find(playerId);
		if (it == tlsDirectorySyncs.end() || it->second.rpcInFlight || it->second.targetAppearanceId.empty())
		{
			return;
		}
		const std::string sentAppearance = it->second.targetAppearanceId;
		data_service::UpdateRoleAppearanceRequest req;
		req.set_player_id(playerId);
		req.set_appearance_id(sentAppearance);

		it->second.rpcInFlight = true;
		const bool sent = SendUpdateRoleAppearanceRpc(
			req,
			nowMs,
			[playerId, sentAppearance](bool callOk, const data_service::UpdateRoleAppearanceResponse *reply)
			{
				const uint64_t callbackNowMs = TimeSystem::NowMillisecondsUTC();
				if (!callOk || reply == nullptr)
				{
					OnDirectorySyncAttemptFailed(playerId, sentAppearance, callbackNowMs);
					return;
				}
				auto syncIt = tlsDirectorySyncs.find(playerId);
				if (syncIt == tlsDirectorySyncs.end())
				{
					return;
				}
				syncIt->second.rpcInFlight = false;
				// 如果在途期间又切了一次永久外观,立即补发最新目标;否则同步完成。
				if (syncIt->second.targetAppearanceId == sentAppearance)
				{
					tlsDirectorySyncs.erase(syncIt);
					LOG_INFO << "[PlayerAppearance] metric=directory_appearance_synced player_id=" << playerId
							 << " appearance_id=" << sentAppearance << " updated=" << reply->updated();
				}
				else
				{
					syncIt->second.retryAttempts = 0;
					syncIt->second.nextRetryAtMs = 0;
					DispatchDirectorySync(playerId, callbackNowMs);
				}
			});
		if (!sent)
		{
			OnDirectorySyncAttemptFailed(playerId, sentAppearance, nowMs);
		}
	}

	// 登记一次目录外观同步,没有在途请求就立即发出。
	//
	// data_service 写进目录的是它自己从存档读到的已提交外观,不是这里带过去的值(go/data_service 的
	// UpdateRoleAppearance):请求只是「请对一下」的触发。所以重发、迟到、从上一个持有节点发来的旧请求,
	// 都只会把目录刷成最新的已提交值,不会盖回旧值 —— 条目才敢在实体销毁之后继续重试。
	void RequestDirectorySync(Guid playerId, const std::string &committedAppearanceId, bool retryUntilAcked, uint64_t nowMs)
	{
		auto &sync = tlsDirectorySyncs[playerId];
		sync.targetAppearanceId = committedAppearanceId;
		sync.retryUntilAcked = sync.retryUntilAcked || retryUntilAcked;
		sync.retryAttempts = 0;
		sync.nextRetryAtMs = 0;
		if (!sync.rpcInFlight)
		{
			// 之后不再用 sync:载入对账发不出去时条目当场结清。
			DispatchDirectorySync(playerId, nowMs);
		}
	}

	// ── 好友赠礼发件箱(docs/design/fair-monetization-v2-asset-seams.md §2.3)──────────────────────────────
	//
	// 记录在存档里:送礼方的待投递(PlayerProfileComp.cosmetic_gift_pending_deliveries)与受赠方的待退回
	// (cosmetic_gift_pending_refunds)。tlsGiftOutboxes 只有运行期的投递状态。四条规矩:
	//   1. 一条记录落盘之后才登记进运行期表(AdoptCommittedGiftRecords:载入时刚读出的存档,或存盘提交回调带回的快照)。
	//      没登记的记录谁也投不了,「存盘提交之前不投」不靠调用方自觉。
	//   2. 投出去的内容每次都从存档里的记录逐字段重建,并且只在存档现值的签发时刻等于登记时已落盘的签发时刻时才投:
	//      同一个礼单号、同一个签发时刻,每次重投的字节相同,对方收件箱按礼单号判重。
	//   3. 落结局(删记录、退灵石、重新签发)是存档改动,只在玩家可改时做;做不了就留着记录退避重投,对方收件箱会回
	//      同一个结局。结局未知永远不退款。
	//   4. 结局回调只带值身份(玩家号、礼单号、投递编号),回来时重新按号查表、查存档;实体已销毁、记录已不在、
	//      编号对不上(超时之后重投过)都作废。

	const char *GiftDispatchOutcomeName(PlayerAppearanceSystem::GiftDispatchOutcome outcome)
	{
		switch (outcome)
		{
		case PlayerAppearanceSystem::GiftDispatchOutcome::kAccepted:
			return "accepted";
		case PlayerAppearanceSystem::GiftDispatchOutcome::kRejectedTargetGone:
			return "rejected_target_gone";
		case PlayerAppearanceSystem::GiftDispatchOutcome::kRejectedIssueExpired:
			return "rejected_issue_expired";
		case PlayerAppearanceSystem::GiftDispatchOutcome::kOutcomeUnknown:
		default:
			return "unknown";
		}
	}

	// 退回消息里的 reason 文本,由存档里的枚举确定性映射,重投时载荷字节不变。
	// 这些字符串进了对方收件箱的内容摘要:已经用过的取值不要改,新原因只追加。
	const char *GiftRefundReasonText(CosmeticGiftRefundReason reason)
	{
		switch (reason)
		{
		case COSMETIC_GIFT_REFUND_REASON_RECIPIENT_ALREADY_OWNED:
			return "recipient_already_owned";
		case COSMETIC_GIFT_REFUND_REASON_RECIPIENT_GRANT_REJECTED:
			return "recipient_grant_rejected";
		default:
			return "unspecified";
		}
	}

	// 取一个礼单号:发号器永久 ID(docs/rules/invariants.md §1),txlog 种类 —— 礼单号就是这笔赠礼的流水号,
	// 邮件发件箱的请求号也取自这个号源(player_mail_outbox.cpp)。没有回退号源:取不到返回 false,调用方在任何改动之前拒绝。
	bool AllocateGiftOrderId(uint64_t &outGiftOrderId)
	{
		Guid giftOrderId = kInvalidGuid;
		if (!tlsGuidSegmentRegistry.Get(GuidKind::kTxLog).TryNext(giftOrderId) || giftOrderId == kInvalidGuid ||
			giftOrderId == 0)
		{
			return false;
		}
		outGiftOrderId = giftOrderId;
		return true;
	}

	// 存档里这张礼单的待投递记录的下标;没有返回 -1。
	int FindPendingGiftDeliveryIndex(const PlayerProfileComp &profile, uint64_t giftOrderId)
	{
		for (int i = 0; i < profile.cosmetic_gift_pending_deliveries_size(); ++i)
		{
			if (profile.cosmetic_gift_pending_deliveries(i).gift_order_id() == giftOrderId)
			{
				return i;
			}
		}
		return -1;
	}

	// 存档里这张礼单的待退回记录的下标;没有返回 -1。
	int FindPendingGiftRefundIndex(const PlayerProfileComp &profile, uint64_t giftOrderId)
	{
		for (int i = 0; i < profile.cosmetic_gift_pending_refunds_size(); ++i)
		{
			if (profile.cosmetic_gift_pending_refunds(i).gift_order_id() == giftOrderId)
			{
				return i;
			}
		}
		return -1;
	}

	std::unordered_map<uint64_t, GiftDispatchState> &GiftDispatchStatesOf(PlayerGiftOutboxState &outbox, GiftOutboxKind kind)
	{
		return kind == GiftOutboxKind::kDelivery ? outbox.deliveries : outbox.refunds;
	}

	// 删掉一条记录的运行期状态;这名玩家再没有别的条目时连玩家那一格一起删,保持「表空 = 没有事做」。
	void EraseGiftDispatchState(Guid playerId, GiftOutboxKind kind, uint64_t giftOrderId)
	{
		const auto outboxIt = tlsGiftOutboxes.find(playerId);
		if (outboxIt == tlsGiftOutboxes.end())
		{
			return;
		}
		GiftDispatchStatesOf(outboxIt->second, kind).erase(giftOrderId);
		if (outboxIt->second.deliveries.empty() && outboxIt->second.refunds.empty())
		{
			tlsGiftOutboxes.erase(outboxIt);
		}
	}

	// 这一次没有结局:清在途标记,按退避排下一次重投。
	void ScheduleGiftDispatchRetry(GiftDispatchState &state, uint64_t nowMs)
	{
		state.inFlight = false;
		state.inFlightToken = 0;
		state.inFlightSinceMs = 0;
		if (state.retryAttempts < std::numeric_limits<uint32_t>::max())
		{
			++state.retryAttempts;
		}
		state.nextRetryAtMs = player_appearance::SaturatingAddMs(
			nowMs, player_appearance::CosmeticGiftDispatchRetryDelayMs(state.retryAttempts));
	}

	// 给还登记着的那条记录排一次重投;运行期状态已经不在时什么都不做。
	void RetryGiftDispatchLater(Guid playerId, GiftOutboxKind kind, uint64_t giftOrderId, uint64_t nowMs)
	{
		const auto outboxIt = tlsGiftOutboxes.find(playerId);
		if (outboxIt == tlsGiftOutboxes.end())
		{
			return;
		}
		auto &states = GiftDispatchStatesOf(outboxIt->second, kind);
		const auto stateIt = states.find(giftOrderId);
		if (stateIt == states.end())
		{
			return;
		}
		ScheduleGiftDispatchRetry(stateIt->second, nowMs);
	}

	// 结局回调对账:这次回调对应的是不是还在途的那一次投递。是就清掉在途标记并返回 true;
	// 实体已销毁、记录已有结局、超时之后已经重投过(编号对不上)都返回 false,这次回调不作数。
	bool SettleInFlightGiftDispatch(Guid playerId, GiftOutboxKind kind, uint64_t giftOrderId, uint64_t token)
	{
		const auto outboxIt = tlsGiftOutboxes.find(playerId);
		if (outboxIt == tlsGiftOutboxes.end())
		{
			return false;
		}
		auto &states = GiftDispatchStatesOf(outboxIt->second, kind);
		const auto stateIt = states.find(giftOrderId);
		if (stateIt == states.end() || !stateIt->second.inFlight || stateIt->second.inFlightToken != token)
		{
			return false;
		}
		stateIt->second.inFlight = false;
		stateIt->second.inFlightToken = 0;
		stateIt->second.inFlightSinceMs = 0;
		return true;
	}

	// 送礼方:一次入账投递有了结局。
	void OnGiftDeliveryDispatchDone(Guid playerId,
									uint64_t giftOrderId,
									uint64_t token,
									PlayerAppearanceSystem::GiftDispatchOutcome outcome,
									uint64_t nowMs)
	{
		using Outcome = PlayerAppearanceSystem::GiftDispatchOutcome;
		if (!SettleInFlightGiftDispatch(playerId, GiftOutboxKind::kDelivery, giftOrderId, token))
		{
			return;
		}
		const entt::entity player = tlsEcs.GetPlayer(playerId);
		auto *profile = tlsEcs.actorRegistry.valid(player) ? tlsEcs.actorRegistry.try_get<PlayerProfileComp>(player) : nullptr;
		const int index = profile != nullptr ? FindPendingGiftDeliveryIndex(*profile, giftOrderId) : -1;
		if (index < 0)
		{
			// 记录已经不在(结局早落过了):运行态一起清掉。
			EraseGiftDispatchState(playerId, GiftOutboxKind::kDelivery, giftOrderId);
			return;
		}
		const Guid targetPlayerId = profile->cosmetic_gift_pending_deliveries(index).target_player_id();
		const uint64_t paidDiamond = profile->cosmetic_gift_pending_deliveries(index).paid_diamond();
		const uint64_t issuedAtMs = profile->cosmetic_gift_pending_deliveries(index).issued_at_ms();

		if (outcome != Outcome::kAccepted && outcome != Outcome::kRejectedTargetGone &&
			outcome != Outcome::kRejectedIssueExpired)
		{
			// 结局未知:对方可能已经收下。不退款、不删记录,退避后原样重投。
			RetryGiftDispatchLater(playerId, GiftOutboxKind::kDelivery, giftOrderId, nowMs);
			LOG_WARN << "[PlayerAppearance] metric=cosmetic_gift_delivery_retry sender_id=" << playerId
					 << " target_id=" << targetPlayerId << " gift_id=" << giftOrderId
					 << " (outcome unknown; the gift stays pending and nothing is refunded)";
			return;
		}
		if (outcome == Outcome::kRejectedIssueExpired &&
			!player_appearance::IsCosmeticGiftIssueExpiryPlausible(issuedAtMs, nowMs))
		{
			// 签发还不满一天就说过期:不采信(结局映射写错,或两边时钟差得离谱),不据此退款。
			RetryGiftDispatchLater(playerId, GiftOutboxKind::kDelivery, giftOrderId, nowMs);
			LOG_ERROR << "[PlayerAppearance] metric=cosmetic_gift_expiry_not_plausible kind=delivery sender_id=" << playerId
					  << " target_id=" << targetPlayerId << " gift_id=" << giftOrderId << " issued_at_ms=" << issuedAtMs
					  << " now_ms=" << nowMs << " (treated as outcome unknown; nothing is refunded)";
			return;
		}
		// 落结局是存档改动:此刻不可改(冻结、交接、退出中、没有归属围栏)就一个字都不动,记录留着,退避后重投,
		// 对方收件箱按礼单号回同一个结局。交接走了的由下一个持有者载入时接着投。
		if (!player_mutability::IsPlayerMutable(player))
		{
			RetryGiftDispatchLater(playerId, GiftOutboxKind::kDelivery, giftOrderId, nowMs);
			LOG_INFO << "[PlayerAppearance] gift delivery answered while the sender is not mutable, outcome kept for a later retry:"
					 << " sender_id=" << playerId << " gift_id=" << giftOrderId
					 << " outcome=" << GiftDispatchOutcomeName(outcome);
			return;
		}

		const bool terminallyRejected = outcome != Outcome::kAccepted;
		if (terminallyRejected && paidDiamond > 0)
		{
			// 对方收件箱证明这张礼单它没收过、也不会再收:原数退回真实灵石,和删记录同一帧、随同一次存盘提交。
			// 退不进去(资产冻结、余额溢出)就不删记录:退避后重投,对方回同一个终局,再退。
			const uint32_t refundErr = CurrencySystem::AddCurrency(
				player, kCurrencyDiamond, static_cast<int64_t>(paidDiamond), TX_COSMETIC_GIFT_REFUND, giftOrderId);
			if (refundErr != kSuccess)
			{
				RetryGiftDispatchLater(playerId, GiftOutboxKind::kDelivery, giftOrderId, nowMs);
				LOG_ERROR << "[PlayerAppearance] metric=cosmetic_gift_refund_not_credited sender_id=" << playerId
						  << " gift_id=" << giftOrderId << " refund_diamond=" << paidDiamond << " err=" << refundErr
						  << " outcome=" << GiftDispatchOutcomeName(outcome)
						  << " (the pending record is kept and the refund is retried)";
				return;
			}
		}
		profile->mutable_cosmetic_gift_pending_deliveries()->DeleteSubrange(index, 1);
		EraseGiftDispatchState(playerId, GiftOutboxKind::kDelivery, giftOrderId);
		if (terminallyRejected)
		{
			RequestSave(player, "cosmetic_gift_undeliverable_refunded");
			LOG_WARN << "[PlayerAppearance] metric=cosmetic_gift_undeliverable_refunded sender_id=" << playerId
					 << " target_id=" << targetPlayerId << " gift_id=" << giftOrderId << " refund_diamond=" << paidDiamond
					 << " outcome=" << GiftDispatchOutcomeName(outcome);
			return;
		}
		RequestSave(player, "cosmetic_gift_delivered");
		LOG_INFO << "[PlayerAppearance] metric=cosmetic_gift_delivered sender_id=" << playerId
				 << " target_id=" << targetPlayerId << " gift_id=" << giftOrderId;
	}

	// 受赠方:一次退回投递有了结局。
	void OnGiftRefundDispatchDone(Guid playerId,
								  uint64_t giftOrderId,
								  uint64_t token,
								  PlayerAppearanceSystem::GiftDispatchOutcome outcome,
								  uint64_t nowMs)
	{
		using Outcome = PlayerAppearanceSystem::GiftDispatchOutcome;
		if (!SettleInFlightGiftDispatch(playerId, GiftOutboxKind::kRefund, giftOrderId, token))
		{
			return;
		}
		const entt::entity player = tlsEcs.GetPlayer(playerId);
		auto *profile = tlsEcs.actorRegistry.valid(player) ? tlsEcs.actorRegistry.try_get<PlayerProfileComp>(player) : nullptr;
		const int index = profile != nullptr ? FindPendingGiftRefundIndex(*profile, giftOrderId) : -1;
		if (index < 0)
		{
			EraseGiftDispatchState(playerId, GiftOutboxKind::kRefund, giftOrderId);
			return;
		}
		const Guid senderPlayerId = profile->cosmetic_gift_pending_refunds(index).sender_player_id();
		const uint64_t refundDiamond = profile->cosmetic_gift_pending_refunds(index).refund_diamond();
		const uint64_t issuedAtMs = profile->cosmetic_gift_pending_refunds(index).issued_at_ms();

		if (outcome != Outcome::kAccepted && outcome != Outcome::kRejectedTargetGone &&
			outcome != Outcome::kRejectedIssueExpired)
		{
			// 结局未知:留着记录,退避后原样重投,直到送礼方的收件箱收下。
			RetryGiftDispatchLater(playerId, GiftOutboxKind::kRefund, giftOrderId, nowMs);
			LOG_WARN << "[PlayerAppearance] metric=cosmetic_gift_refund_retry recipient_id=" << playerId
					 << " sender_id=" << senderPlayerId << " gift_id=" << giftOrderId
					 << " (outcome unknown; the refund stays pending)";
			return;
		}
		if (outcome == Outcome::kRejectedIssueExpired &&
			!player_appearance::IsCosmeticGiftIssueExpiryPlausible(issuedAtMs, nowMs))
		{
			RetryGiftDispatchLater(playerId, GiftOutboxKind::kRefund, giftOrderId, nowMs);
			LOG_ERROR << "[PlayerAppearance] metric=cosmetic_gift_expiry_not_plausible kind=refund recipient_id=" << playerId
					  << " sender_id=" << senderPlayerId << " gift_id=" << giftOrderId << " issued_at_ms=" << issuedAtMs
					  << " now_ms=" << nowMs << " (treated as outcome unknown; the refund is not reissued)";
			return;
		}
		if (!player_mutability::IsPlayerMutable(player))
		{
			RetryGiftDispatchLater(playerId, GiftOutboxKind::kRefund, giftOrderId, nowMs);
			LOG_INFO << "[PlayerAppearance] gift refund answered while the recipient is not mutable, outcome kept for a later retry:"
					 << " recipient_id=" << playerId << " gift_id=" << giftOrderId
					 << " outcome=" << GiftDispatchOutcomeName(outcome);
			return;
		}

		if (outcome == Outcome::kRejectedIssueExpired)
		{
			// 欠款还在,只是这一次签发过了对方收件箱的时间窗、而它证明自己从没收过:换成现在的时刻重新签发。
			// 新签发时刻落盘之后才按新值投(运行期状态先删掉,提交回调重新登记)。先投后落盘的话,进程在两者之间退出,
			// 存档里还是旧时刻,对方却可能已经按新时刻收下,此后按旧时刻重投会被对方判成内容冲突,永远没有结局。
			profile->mutable_cosmetic_gift_pending_refunds(index)->set_issued_at_ms(nowMs);
			EraseGiftDispatchState(playerId, GiftOutboxKind::kRefund, giftOrderId);
			RequestSave(player, "cosmetic_gift_refund_reissued");
			LOG_WARN << "[PlayerAppearance] metric=cosmetic_gift_refund_reissued recipient_id=" << playerId
					 << " sender_id=" << senderPlayerId << " gift_id=" << giftOrderId << " refund_diamond=" << refundDiamond
					 << " expired_issued_at_ms=" << issuedAtMs << " reissued_at_ms=" << nowMs;
			return;
		}

		profile->mutable_cosmetic_gift_pending_refunds()->DeleteSubrange(index, 1);
		EraseGiftDispatchState(playerId, GiftOutboxKind::kRefund, giftOrderId);
		if (outcome == Outcome::kRejectedTargetGone)
		{
			// 送礼方角色已经不存在:没有人可退。删掉记录,留一行日志备查。
			RequestSave(player, "cosmetic_gift_refund_dropped_sender_gone");
			LOG_WARN << "[PlayerAppearance] metric=cosmetic_gift_refund_dropped_sender_gone recipient_id=" << playerId
					 << " sender_id=" << senderPlayerId << " gift_id=" << giftOrderId << " refund_diamond=" << refundDiamond;
			return;
		}
		RequestSave(player, "cosmetic_gift_refund_delivered");
		LOG_INFO << "[PlayerAppearance] metric=cosmetic_gift_refund_delivered recipient_id=" << playerId
				 << " sender_id=" << senderPlayerId << " gift_id=" << giftOrderId << " refund_diamond=" << refundDiamond;
	}

	// 送礼方:把一条已落盘的待投递记录投给受赠方的收件箱。没登记、在途、记录已不在、还没接线时什么都不发。
	void DispatchGiftDelivery(Guid playerId, uint64_t giftOrderId, uint64_t nowMs)
	{
		const auto outboxIt = tlsGiftOutboxes.find(playerId);
		if (outboxIt == tlsGiftOutboxes.end())
		{
			return;
		}
		const auto stateIt = outboxIt->second.deliveries.find(giftOrderId);
		if (stateIt == outboxIt->second.deliveries.end() || stateIt->second.inFlight)
		{
			return;
		}
		const entt::entity player = tlsEcs.GetPlayer(playerId);
		const auto *profile =
			tlsEcs.actorRegistry.valid(player) ? tlsEcs.actorRegistry.try_get<PlayerProfileComp>(player) : nullptr;
		const int index = profile != nullptr ? FindPendingGiftDeliveryIndex(*profile, giftOrderId) : -1;
		if (index < 0)
		{
			// 记录已经不在(结局落过了):运行态一起清掉,否则 Tick 每一拍都会再来问一次。
			EraseGiftDispatchState(playerId, GiftOutboxKind::kDelivery, giftOrderId);
			return;
		}
		const CosmeticGiftPendingDelivery &record = profile->cosmetic_gift_pending_deliveries(index);
		if (record.issued_at_ms() != stateIt->second.committedIssuedAtMs)
		{
			return; // 存档现值还没落盘(GiftDispatchState::committedIssuedAtMs),等提交回调重新登记
		}
		if (!tlsTestHooks.giftCreditDispatch)
		{
			// 投递还没有接线(生产现状):记录留在存档里,不排重投;接线之后由载入对账投出去。
			stateIt->second.nextRetryAtMs = 0;
			return;
		}
		// 结局回来要改存档,此刻不可改就先不发(发了也落不了),退避后再看。
		if (!player_mutability::IsPlayerMutable(player))
		{
			ScheduleGiftDispatchRetry(stateIt->second, nowMs);
			return;
		}

		player_inbox::CosmeticGiftCreditPayload payload;
		payload.set_gift_id(record.gift_order_id());
		payload.set_sender_player_id(playerId);
		payload.set_sender_name(record.sender_name());
		payload.set_target_kind(record.target_kind());
		payload.set_target_id_u32(record.target_id_u32());
		payload.set_target_id_str(record.target_id_str());
		payload.set_paid_diamond(record.paid_diamond());
		const Guid targetPlayerId = record.target_player_id();
		const uint64_t issuedAtMs = record.issued_at_ms();

		const uint64_t token = tlsNextGiftDispatchToken++;
		stateIt->second.inFlight = true;
		stateIt->second.inFlightToken = token;
		stateIt->second.inFlightSinceMs = nowMs;
		stateIt->second.nextRetryAtMs = 0;

		// 之后不再用 stateIt / record / profile:注入点可以当场回调,回调里会改表、改存档。
		// 注入点复制一份再调:回调里(单测)可能重装钩子,正在执行的 std::function 不能被自己换掉。
		const PlayerAppearanceSystem::GiftCreditDispatcher dispatch = tlsTestHooks.giftCreditDispatch;
		dispatch(targetPlayerId, payload, issuedAtMs,
				 [playerId, giftOrderId, token](PlayerAppearanceSystem::GiftDispatchOutcome outcome)
				 {
					 OnGiftDeliveryDispatchDone(playerId, giftOrderId, token, outcome, TimeSystem::NowMillisecondsUTC());
				 });
	}

	// 受赠方:把一条已落盘的待退回记录投给送礼方的收件箱。没登记、在途、记录已不在、还没接线时什么都不发。
	void DispatchGiftRefund(Guid playerId, uint64_t giftOrderId, uint64_t nowMs)
	{
		const auto outboxIt = tlsGiftOutboxes.find(playerId);
		if (outboxIt == tlsGiftOutboxes.end())
		{
			return;
		}
		const auto stateIt = outboxIt->second.refunds.find(giftOrderId);
		if (stateIt == outboxIt->second.refunds.end() || stateIt->second.inFlight)
		{
			return;
		}
		const entt::entity player = tlsEcs.GetPlayer(playerId);
		const auto *profile =
			tlsEcs.actorRegistry.valid(player) ? tlsEcs.actorRegistry.try_get<PlayerProfileComp>(player) : nullptr;
		const int index = profile != nullptr ? FindPendingGiftRefundIndex(*profile, giftOrderId) : -1;
		if (index < 0)
		{
			EraseGiftDispatchState(playerId, GiftOutboxKind::kRefund, giftOrderId);
			return;
		}
		const CosmeticGiftPendingRefund &record = profile->cosmetic_gift_pending_refunds(index);
		if (record.issued_at_ms() != stateIt->second.committedIssuedAtMs)
		{
			return; // 刚重新签发、新签发时刻还没落盘:等提交回调重新登记
		}
		if (!tlsTestHooks.giftRefundDispatch)
		{
			// 投递还没有接线(生产现状):记录留在存档里,不排重投;接线之后由载入对账投出去。
			stateIt->second.nextRetryAtMs = 0;
			return;
		}
		if (!player_mutability::IsPlayerMutable(player))
		{
			ScheduleGiftDispatchRetry(stateIt->second, nowMs);
			return;
		}

		player_inbox::CosmeticGiftRefundPayload payload;
		payload.set_gift_id(record.gift_order_id());
		payload.set_recipient_player_id(playerId);
		payload.set_refund_diamond(record.refund_diamond());
		payload.set_reason(GiftRefundReasonText(record.reason()));
		const Guid senderPlayerId = record.sender_player_id();
		const uint64_t issuedAtMs = record.issued_at_ms();

		const uint64_t token = tlsNextGiftDispatchToken++;
		stateIt->second.inFlight = true;
		stateIt->second.inFlightToken = token;
		stateIt->second.inFlightSinceMs = nowMs;
		stateIt->second.nextRetryAtMs = 0;

		// 之后不再用 stateIt / record / profile(理由同 DispatchGiftDelivery)。
		const PlayerAppearanceSystem::GiftRefundDispatcher dispatch = tlsTestHooks.giftRefundDispatch;
		dispatch(senderPlayerId, payload, issuedAtMs,
				 [playerId, giftOrderId, token](PlayerAppearanceSystem::GiftDispatchOutcome outcome)
				 {
					 OnGiftRefundDispatchDone(playerId, giftOrderId, token, outcome, TimeSystem::NowMillisecondsUTC());
				 });
	}

	// 登记一条已落盘的记录。返回 true = 现在该投一次:新登记的、重新签发后新签发时刻刚落盘的,或登记着却闲着的
	// (上一次没投出去也没排重投)。在途的、已经排了重投的按原来的节奏走。
	bool AdoptCommittedGiftRecord(std::unordered_map<uint64_t, GiftDispatchState> &states,
								  uint64_t giftOrderId,
								  uint64_t committedIssuedAtMs)
	{
		if (giftOrderId == 0)
		{
			return false;
		}
		const auto [stateIt, inserted] = states.try_emplace(giftOrderId);
		GiftDispatchState &state = stateIt->second;
		if (inserted || state.committedIssuedAtMs != committedIssuedAtMs)
		{
			state = GiftDispatchState{};
			state.committedIssuedAtMs = committedIssuedAtMs;
			return true;
		}
		return !state.inFlight && state.nextRetryAtMs == 0;
	}

	// 把一份**已提交**的存档里还在的赠礼记录登记成可投,该投的当场投出去。
	// committedProfile 必须是已经落盘的内容:载入时刚从存档读出的组件,或存盘提交回调带回的快照。
	// 绝不能传一份还没提交的现值 —— 那等于在扣款 / 收件箱游标落盘之前就往外投。
	void AdoptCommittedGiftRecords(Guid playerId, const PlayerProfileComp &committedProfile, uint64_t nowMs)
	{
		if (committedProfile.cosmetic_gift_pending_deliveries().empty() &&
			committedProfile.cosmetic_gift_pending_refunds().empty())
		{
			return;
		}
		// 人不在本节点(提交回调晚于实体销毁):不登记。落结局要改存档,等下次载入再投。
		if (!tlsEcs.actorRegistry.valid(tlsEcs.GetPlayer(playerId)))
		{
			return;
		}
		// 先登记完再投:投递注入点可以当场回调,回调里会改这张表、改存档里的列表。
		std::vector<uint64_t> deliveriesToDispatch;
		std::vector<uint64_t> refundsToDispatch;
		{
			PlayerGiftOutboxState &outbox = tlsGiftOutboxes[playerId];
			for (const auto &record : committedProfile.cosmetic_gift_pending_deliveries())
			{
				if (AdoptCommittedGiftRecord(outbox.deliveries, record.gift_order_id(), record.issued_at_ms()))
				{
					deliveriesToDispatch.push_back(record.gift_order_id());
				}
			}
			for (const auto &record : committedProfile.cosmetic_gift_pending_refunds())
			{
				if (AdoptCommittedGiftRecord(outbox.refunds, record.gift_order_id(), record.issued_at_ms()))
				{
					refundsToDispatch.push_back(record.gift_order_id());
				}
			}
			if (outbox.deliveries.empty() && outbox.refunds.empty())
			{
				tlsGiftOutboxes.erase(playerId);
				return;
			}
		}
		for (const uint64_t giftOrderId : deliveriesToDispatch)
		{
			DispatchGiftDelivery(playerId, giftOrderId, nowMs);
		}
		for (const uint64_t giftOrderId : refundsToDispatch)
		{
			DispatchGiftRefund(playerId, giftOrderId, nowMs);
		}
	}

	// Tick 第 3 段:在途太久没有回调的按结局未知处理,到点的退避重投。
	void TickGiftOutboxes(uint64_t nowMs)
	{
		if (tlsGiftOutboxes.empty())
		{
			return;
		}
		struct DueGiftDispatch
		{
			Guid playerId{0};
			GiftOutboxKind kind{GiftOutboxKind::kDelivery};
			uint64_t giftOrderId{0};
		};
		// 先收集再投:投递会改表(当场回调时还会删条目),不能边遍历边改。在途超时只改条目自己的字段,可以原地做。
		std::vector<DueGiftDispatch> dueDispatches;
		for (auto &[playerId, outbox] : tlsGiftOutboxes)
		{
			for (const GiftOutboxKind kind : {GiftOutboxKind::kDelivery, GiftOutboxKind::kRefund})
			{
				for (auto &[giftOrderId, state] : GiftDispatchStatesOf(outbox, kind))
				{
					if (state.inFlight)
					{
						if (nowMs >= state.inFlightSinceMs &&
							nowMs - state.inFlightSinceMs >= player_appearance::kCosmeticGiftDispatchTimeoutMs)
						{
							// 注入点一直没有回调:按结局未知处理(不退款),退避后重投;迟到的回调凭投递编号作废。
							LOG_WARN << "[PlayerAppearance] metric=cosmetic_gift_dispatch_timeout kind="
									 << (kind == GiftOutboxKind::kDelivery ? "delivery" : "refund")
									 << " player_id=" << playerId << " gift_id=" << giftOrderId
									 << " in_flight_ms=" << (nowMs - state.inFlightSinceMs);
							ScheduleGiftDispatchRetry(state, nowMs);
						}
						continue;
					}
					if (state.nextRetryAtMs != 0 && state.nextRetryAtMs <= nowMs)
					{
						dueDispatches.push_back(DueGiftDispatch{playerId, kind, giftOrderId});
					}
				}
			}
		}
		for (const DueGiftDispatch &due : dueDispatches)
		{
			if (due.kind == GiftOutboxKind::kDelivery)
			{
				DispatchGiftDelivery(due.playerId, due.giftOrderId, nowMs);
			}
			else
			{
				DispatchGiftRefund(due.playerId, due.giftOrderId, nowMs);
			}
		}
	}

	uint32_t OwnedCardCount(entt::entity player, uint32_t cardItemId)
	{
		if (cardItemId == 0)
		{
			return 0;
		}
		auto &registry = tlsEcs.actorRegistry;
		if (!registry.valid(player))
		{
			return 0;
		}
		const auto *bags = registry.try_get<PlayerBagsComp>(player);
		if (bags == nullptr)
		{
			return 0;
		}
		const uint64_t count = BagService::RemovableCount(player, bags->bags[kInventory], cardItemId);
		return count > std::numeric_limits<uint32_t>::max()
				   ? std::numeric_limits<uint32_t>::max()
				   : static_cast<uint32_t>(count);
	}

	// 检查目标技能是否对当前玩家可用(需存在于 Skill 表、职业匹配且已习得或为赛季免学技能)。
	bool PlayerHasUsableSkill(entt::entity player, uint32_t skillTableId)
	{
		if (skillTableId == 0)
		{
			return false;
		}
		const auto *skillRow = SkillTableManager::Instance().FindByIdSilent(skillTableId).first;
		if (skillRow == nullptr)
		{
			return false;
		}
		const auto &registry = tlsEcs.actorRegistry;
		if (!registry.valid(player))
		{
			return false;
		}
		const uint32_t skillClassId = skillRow->class_id();
		if (skillClassId != 0)
		{
			if (const auto *cls = registry.try_get<PlayerUint32Comp>(player); cls != nullptr && cls->class_() != 0 && cls->class_() != skillClassId)
			{
				return false;
			}
		}
		if (skillRow->season_id() != 0)
		{
			return true;
		}
		const auto *skills = registry.try_get<PlayerSkillListComp>(player);
		if (skills == nullptr)
		{
			return false;
		}
		for (const auto &entry : skills->skill_list())
		{
			if (entry.skill_table_id() != skillTableId)
			{
				continue;
			}
			if (skillClassId == 0 || entry.rank() > 0)
			{
				return true;
			}
		}
		return false;
	}
} // namespace

bool PlayerAppearanceSystem::ValidateTables()
{
	player_appearance::Rule rule;
	const char *problem = nullptr;
	if (!LoadCurrentRule(rule, problem))
	{
		LOG_ERROR << "[PlayerAppearance] table validation failed: " << problem;
		return false;
	}
	std::unordered_set<uint32_t> enabledSeriesIds;
	std::unordered_set<std::string> enabledSeriesKeys;
	for (const auto &series : AppearanceSeriesTableManager::Instance().FindAll().data())
	{
		if (series.id() == 0 || series.series_key().empty() || series.name().empty())
		{
			LOG_ERROR << "[PlayerAppearance] table validation failed: invalid AppearanceSeries row id=" << series.id();
			return false;
		}
		if (!player_appearance::BundlePricingValid(series.bundle_discount_bps(), series.unit_price_diamond()))
		{
			LOG_ERROR << "[PlayerAppearance] table validation failed: invalid AppearanceSeries bundle pricing id="
					  << series.id() << " discount_bps=" << series.bundle_discount_bps()
					  << " unit_price=" << series.unit_price_diamond();
			return false;
		}
		if (series.enabled() != 0)
		{
			if (!enabledSeriesKeys.insert(series.series_key()).second)
			{
				LOG_ERROR << "[PlayerAppearance] table validation failed: duplicate enabled series_key="
						  << series.series_key();
				return false;
			}
			enabledSeriesIds.insert(series.id());
		}
	}

	const auto &rows = CharacterAppearanceTableManager::Instance().FindAll().data();
	if (rows.empty())
	{
		LOG_ERROR << "[PlayerAppearance] table validation failed: CharacterAppearance table is empty";
		return false;
	}
	uint32_t enabledCount = 0;
	uint32_t starterCount = 0;
	for (const auto &row : rows)
	{
		if (row.appearance_id().empty())
		{
			LOG_ERROR << "[PlayerAppearance] table validation failed: empty appearance_id for id=" << row.id();
			return false;
		}
		if (!player_appearance::AppearanceBitIndex(row.id()).has_value())
		{
			LOG_ERROR << "[PlayerAppearance] table validation failed: missing bit_index mapping for id=" << row.id();
			return false;
		}
		if (!player_appearance::BiographyFieldsValid(
				row.archive_name(),
				row.nickname(),
				row.biography_summary(),
				row.story_title(),
				row.story_body()))
		{
			LOG_ERROR << "[PlayerAppearance] table validation failed: incomplete biography fields for id=" << row.id();
			return false;
		}
		if (row.enabled() != 0)
		{
			if (row.series_id() != 0 && enabledSeriesIds.find(row.series_id()) == enabledSeriesIds.end())
			{
				LOG_ERROR << "[PlayerAppearance] table validation failed: enabled appearance id=" << row.id()
						  << " references missing or disabled series_id=" << row.series_id();
				return false;
			}
			++enabledCount;
			if (row.starter_creatable() != 0)
			{
				++starterCount;
			}
		}
	}
	if (enabledCount == 0 || starterCount == 0)
	{
		LOG_ERROR << "[PlayerAppearance] table validation failed: enabled=" << enabledCount
				  << " starter_creatable=" << starterCount;
		return false;
	}

	// 校验灵宠幻化目录表(空表允许存在;有行时所有字段、外键与 bit_index 必须合法)。
	std::unordered_set<std::string> enabledPetKeys;
	for (const auto &row : PetCosmeticTableManager::Instance().FindAll().data())
	{
		if (row.id() == 0 || player_appearance::IsBlankText(row.cosmetic_key()) || player_appearance::IsBlankText(row.name()))
		{
			LOG_ERROR << "[PlayerAppearance] table validation failed: invalid PetCosmetic row id=" << row.id();
			return false;
		}
		if (!player_appearance::PetCosmeticBitIndex(row.id()).has_value())
		{
			LOG_ERROR << "[PlayerAppearance] table validation failed: missing PetCosmetic bit_index id=" << row.id();
			return false;
		}
		if (row.target_pet_table_id() != 0 && !PetTableManager::Instance().Exists(row.target_pet_table_id()))
		{
			LOG_ERROR << "[PlayerAppearance] table validation failed: PetCosmetic id=" << row.id()
					  << " references unknown target_pet_table_id=" << row.target_pet_table_id();
			return false;
		}
		if (row.visual_pet_table_id() == 0 && player_appearance::IsBlankText(row.visual_art_key()))
		{
			LOG_ERROR << "[PlayerAppearance] table validation failed: PetCosmetic id=" << row.id()
					  << " missing both visual_pet_table_id and visual_art_key";
			return false;
		}
		if (row.visual_pet_table_id() != 0 && !PetTableManager::Instance().Exists(row.visual_pet_table_id()))
		{
			LOG_ERROR << "[PlayerAppearance] table validation failed: PetCosmetic id=" << row.id()
					  << " references unknown visual_pet_table_id=" << row.visual_pet_table_id();
			return false;
		}
		if (row.enabled() != 0 && !enabledPetKeys.insert(row.cosmetic_key()).second)
		{
			LOG_ERROR << "[PlayerAppearance] table validation failed: duplicate enabled PetCosmetic key="
					  << row.cosmetic_key();
			return false;
		}
		if (row.card_item_id() != 0)
		{
			if (!ItemTableManager::Instance().Exists(row.card_item_id()) ||
				row.card_item_count() == 0 || row.card_item_count() > player_appearance::kMaxCardItemCount)
			{
				LOG_ERROR << "[PlayerAppearance] table validation failed: invalid PetCosmetic voucher config id="
						  << row.id() << " card_item_id=" << row.card_item_id()
						  << " card_item_count=" << row.card_item_count();
				return false;
			}
		}
		else if (row.card_item_count() != 0)
		{
			LOG_ERROR << "[PlayerAppearance] table validation failed: PetCosmetic id=" << row.id()
					  << " has card_item_count without card_item_id";
			return false;
		}
		if (row.spirit_shop_goods_id() != 0)
		{
			const auto *goodsRow = SpiritShopGoodsTableManager::Instance().FindByIdSilent(row.spirit_shop_goods_id()).first;
			if (goodsRow == nullptr ||
				(row.card_item_id() != 0 && goodsRow->item_id_1() != row.card_item_id()))
			{
				LOG_ERROR << "[PlayerAppearance] table validation failed: PetCosmetic id=" << row.id()
						  << " references invalid spirit_shop_goods_id=" << row.spirit_shop_goods_id();
				return false;
			}
		}
	}

	// 校验技能特效目录表(空表允许存在;有行时技能外键、帧条键、色调与 bit_index 必须合法)。
	std::unordered_set<std::string> enabledVfxKeys;
	for (const auto &row : SkillVfxCosmeticTableManager::Instance().FindAll().data())
	{
		if (row.id() == 0 || player_appearance::IsBlankText(row.vfx_key()) ||
			player_appearance::IsBlankText(row.name()) || player_appearance::IsBlankText(row.fx_id()))
		{
			LOG_ERROR << "[PlayerAppearance] table validation failed: invalid SkillVfxCosmetic row id=" << row.id();
			return false;
		}
		if (!player_appearance::SkillVfxBitIndex(row.id()).has_value())
		{
			LOG_ERROR << "[PlayerAppearance] table validation failed: missing SkillVfxCosmetic bit_index id=" << row.id();
			return false;
		}
		if (!SkillTableManager::Instance().Exists(row.skill_table_id()))
		{
			LOG_ERROR << "[PlayerAppearance] table validation failed: SkillVfxCosmetic id=" << row.id()
					  << " references unknown skill_table_id=" << row.skill_table_id();
			return false;
		}
		if (!player_appearance::IsValidTintHex(row.tint_hex()))
		{
			LOG_ERROR << "[PlayerAppearance] table validation failed: SkillVfxCosmetic id=" << row.id()
					  << " invalid tint_hex=" << row.tint_hex();
			return false;
		}
		if (row.enabled() != 0 && !enabledVfxKeys.insert(row.vfx_key()).second)
		{
			LOG_ERROR << "[PlayerAppearance] table validation failed: duplicate enabled SkillVfxCosmetic key="
					  << row.vfx_key();
			return false;
		}
		if (row.card_item_id() != 0)
		{
			if (!ItemTableManager::Instance().Exists(row.card_item_id()) ||
				row.card_item_count() == 0 || row.card_item_count() > player_appearance::kMaxCardItemCount)
			{
				LOG_ERROR << "[PlayerAppearance] table validation failed: invalid SkillVfxCosmetic voucher config id="
						  << row.id() << " card_item_id=" << row.card_item_id()
						  << " card_item_count=" << row.card_item_count();
				return false;
			}
		}
		else if (row.card_item_count() != 0)
		{
			LOG_ERROR << "[PlayerAppearance] table validation failed: SkillVfxCosmetic id=" << row.id()
					  << " has card_item_count without card_item_id";
			return false;
		}
		if (row.spirit_shop_goods_id() != 0)
		{
			const auto *goodsRow = SpiritShopGoodsTableManager::Instance().FindByIdSilent(row.spirit_shop_goods_id()).first;
			if (goodsRow == nullptr ||
				(row.card_item_id() != 0 && goodsRow->item_id_1() != row.card_item_id()))
			{
				LOG_ERROR << "[PlayerAppearance] table validation failed: SkillVfxCosmetic id=" << row.id()
						  << " references invalid spirit_shop_goods_id=" << row.spirit_shop_goods_id();
				return false;
			}
		}
	}

	// 校验排面装饰统一目录表（阵纹/入场横幅/聊天气泡/分享卡底纹，零数值）。
	std::unordered_set<std::string> enabledShowcaseKeys;
	for (const auto &row : CosmeticShowcaseTableManager::Instance().FindAll().data())
	{
		if (row.id() == 0 || !player_appearance::IsValidShowcaseSlot(row.slot_kind()) ||
			player_appearance::IsBlankText(row.cosmetic_key()) ||
			player_appearance::IsBlankText(row.name()) ||
			player_appearance::IsBlankText(row.asset_key()))
		{
			LOG_ERROR << "[PlayerAppearance] table validation failed: invalid CosmeticShowcase row id=" << row.id();
			return false;
		}
		if (!player_appearance::ShowcaseCosmeticBitIndex(row.id()).has_value())
		{
			LOG_ERROR << "[PlayerAppearance] table validation failed: missing CosmeticShowcase bit_index id=" << row.id();
			return false;
		}
		if (row.enabled() != 0 && !enabledShowcaseKeys.insert(row.cosmetic_key()).second)
		{
			LOG_ERROR << "[PlayerAppearance] table validation failed: duplicate enabled CosmeticShowcase key="
					  << row.cosmetic_key();
			return false;
		}
		if (row.card_item_id() != 0)
		{
			if (!ItemTableManager::Instance().Exists(row.card_item_id()) ||
				row.card_item_count() == 0 || row.card_item_count() > player_appearance::kMaxCardItemCount)
			{
				LOG_ERROR << "[PlayerAppearance] table validation failed: invalid CosmeticShowcase voucher id="
						  << row.id() << " card_item_id=" << row.card_item_id();
				return false;
			}
		}
		else if (row.card_item_count() != 0)
		{
			LOG_ERROR << "[PlayerAppearance] table validation failed: CosmeticShowcase id=" << row.id()
					  << " has card_item_count without card_item_id";
			return false;
		}
		if (row.spirit_shop_goods_id() != 0)
		{
			const auto *goodsRow = SpiritShopGoodsTableManager::Instance().FindByIdSilent(row.spirit_shop_goods_id()).first;
			if (goodsRow == nullptr ||
				(row.card_item_id() != 0 && goodsRow->item_id_1() != row.card_item_id()))
			{
				LOG_ERROR << "[PlayerAppearance] table validation failed: CosmeticShowcase id=" << row.id()
						  << " references invalid spirit_shop_goods_id=" << row.spirit_shop_goods_id();
				return false;
			}
		}
	}
	return true;
}

std::string PlayerAppearanceSystem::EffectiveAppearanceId(entt::entity player, uint64_t nowUnixSec)
{
	const auto &registry = tlsEcs.actorRegistry;
	if (!registry.valid(player))
	{
		return {};
	}
	const auto *profile = registry.try_get<PlayerProfileComp>(player);
	if (profile == nullptr)
	{
		return {};
	}
	return std::string(player_appearance::EffectiveAppearance(
		profile->appearance_id(), profile->trial_appearance_id(), profile->trial_expires_at(), nowUnixSec));
}

void PlayerAppearanceSystem::FillInfo(entt::entity player, uint64_t nowUnixSec, PlayerAppearanceInfo &info)
{
	info.Clear();
	info.set_server_now(nowUnixSec);

	const auto &registry = tlsEcs.actorRegistry;
	const PlayerProfileComp *profile = registry.valid(player) ? registry.try_get<PlayerProfileComp>(player) : nullptr;
	std::string_view trialBits;
	std::string_view permanentView;
	std::string effectiveOwnedBits;
	if (profile != nullptr)
	{
		const std::string &permanent = profile->appearance_id();
		permanentView = permanent;
		const bool trialActive =
			player_appearance::IsTrialActive(profile->trial_appearance_id(), profile->trial_expires_at(), nowUnixSec);
		info.set_permanent_appearance_id(permanent);
		info.set_active_appearance_id(trialActive ? profile->trial_appearance_id() : permanent);
		if (trialActive)
		{
			info.set_trial_appearance_id(profile->trial_appearance_id());
			info.set_trial_expires_at(profile->trial_expires_at());
		}
		trialBits = profile->appearance_trial_used_bits();
		info.set_trial_used_bits(profile->appearance_trial_used_bits());

		// 对外位图把当前永久形象隐式并入副本(不改写持久化组件,避免只读拉取触发脏存盘),同时保留所有未知高位。
		effectiveOwnedBits = profile->appearance_owned_bits();
		if (const uint32_t permanentCfgId = FindAppearanceConfigIdAny(permanent); permanentCfgId != 0)
		{
			player_appearance::MarkOwned(effectiveOwnedBits, permanentCfgId);
		}
		info.set_owned_bits(effectiveOwnedBits);
	}

	player_appearance::Rule rule;
	const char *problem = nullptr;
	if (LoadCurrentRule(rule, problem))
	{
		info.set_card_item_id(rule.cardItemId);
		info.set_card_item_count(rule.cardItemCount);
		info.set_owned_card_count(OwnedCardCount(player, rule.cardItemId));
		info.set_trial_duration_seconds(rule.trialDurationSeconds);
		info.set_mall_sku_id(rule.mallSkuId);
		info.set_mall_price_fen(rule.mallPriceFen);
	}

	struct EntryRow
	{
		uint32_t configId;
		std::string appearanceId;
		std::string name;
		uint32_t sortOrder;
		bool trialUsed;
		bool owned;
		bool cardUnlockable;
		uint32_t seriesId;
	};
	std::vector<EntryRow> entries;
	const auto &rows = CharacterAppearanceTableManager::Instance().FindAll().data();
	entries.reserve(static_cast<std::size_t>(rows.size()));
	for (const auto &row : rows)
	{
		if (row.enabled() == 0)
		{
			continue;
		}
		entries.push_back(EntryRow{
			row.id(),
			row.appearance_id(),
			row.name(),
			row.sort_order(),
			player_appearance::IsTrialUsed(trialBits, row.id()),
			player_appearance::IsOwned(effectiveOwnedBits, row.id(), permanentView, row.appearance_id()),
			row.card_unlockable() != 0,
			row.series_id(),
		});
	}
	std::sort(entries.begin(), entries.end(), [](const EntryRow &a, const EntryRow &b)
			  {
				  if (a.sortOrder != b.sortOrder)
				  {
					  return a.sortOrder < b.sortOrder;
				  }
				  return a.configId < b.configId;
			  });
	for (const auto &e : entries)
	{
		auto *out = info.add_appearances();
		out->set_config_id(e.configId);
		out->set_appearance_id(e.appearanceId);
		out->set_name(e.name);
		out->set_sort_order(e.sortOrder);
		out->set_trial_used(e.trialUsed);
		out->set_owned(e.owned);
		out->set_card_unlockable(e.cardUnlockable);
		out->set_series_id(e.seriesId);
	}

	// 实时派生各收藏系列图鉴进度(零新存档字段、试用不计入拥有、空系列不输出、纯外观零属性)。
	struct SeriesAggregate
	{
		uint32_t seriesId{0};
		std::string seriesKey;
		std::string name;
		uint32_t sortOrder{0};
		std::string completionBadgeName;
		std::string epilogueTitle;
		uint32_t bundleDiscountBps{0};
		uint32_t unitPriceDiamond{0};
		uint32_t ownedCount{0};
		uint32_t totalCount{0};
		std::vector<std::string> memberAppearanceIds;
		std::vector<std::string> missingUnlockableIds;
	};
	std::unordered_map<uint32_t, std::size_t> seriesIndexById;
	std::vector<SeriesAggregate> seriesList;
	const auto &seriesRows = AppearanceSeriesTableManager::Instance().FindAll().data();
	seriesList.reserve(static_cast<std::size_t>(seriesRows.size()));
	for (const auto &s : seriesRows)
	{
		if (s.enabled() == 0)
		{
			continue;
		}
		seriesIndexById.emplace(s.id(), seriesList.size());
		seriesList.push_back(SeriesAggregate{
			s.id(),
			s.series_key(),
			s.name(),
			s.sort_order(),
			s.completion_badge_name(),
			s.epilogue_title(),
			s.bundle_discount_bps(),
			s.unit_price_diamond(),
			0,
			0,
			{},
			{},
		});
	}
	for (const auto &e : entries)
	{
		if (e.seriesId == 0)
		{
			continue;
		}
		const auto it = seriesIndexById.find(e.seriesId);
		if (it == seriesIndexById.end())
		{
			continue;
		}
		auto &agg = seriesList[it->second];
		++agg.totalCount;
		if (e.owned)
		{
			++agg.ownedCount;
		}
		else if (e.cardUnlockable)
		{
			agg.missingUnlockableIds.push_back(e.appearanceId);
		}
		agg.memberAppearanceIds.push_back(e.appearanceId);
	}
	std::sort(seriesList.begin(), seriesList.end(), [](const SeriesAggregate &a, const SeriesAggregate &b)
			  {
				  if (a.sortOrder != b.sortOrder)
				  {
					  return a.sortOrder < b.sortOrder;
				  }
				  return a.seriesId < b.seriesId;
			  });
	for (auto &s : seriesList)
	{
		if (s.totalCount == 0)
		{
			continue;
		}
		std::sort(s.missingUnlockableIds.begin(), s.missingUnlockableIds.end());
		const uint32_t missingCount = static_cast<uint32_t>(s.missingUnlockableIds.size());
		const bool bundleEligible = player_appearance::IsSeriesBundleEligible(
			s.bundleDiscountBps, s.unitPriceDiamond, s.totalCount, s.ownedCount, missingCount);
		auto *out = info.add_series_progress();
		out->set_series_id(s.seriesId);
		out->set_series_key(s.seriesKey);
		out->set_name(s.name);
		out->set_sort_order(s.sortOrder);
		out->set_owned_count(s.ownedCount);
		out->set_total_count(s.totalCount);
		out->set_completed(player_appearance::IsSeriesCompleted(s.ownedCount, s.totalCount));
		out->set_completion_badge_name(s.completionBadgeName);
		out->set_epilogue_title(s.epilogueTitle);
		for (const auto &memberId : s.memberAppearanceIds)
		{
			out->add_member_appearance_ids(memberId);
		}
		out->set_missing_unlockable_count(missingCount);
		if (bundleEligible)
		{
			out->set_bundle_discount_bps(s.bundleDiscountBps);
			out->set_bundle_original_diamond(static_cast<uint64_t>(missingCount) * s.unitPriceDiamond);
			out->set_bundle_discount_diamond(player_appearance::ComputeSeriesBundleDiscountPrice(
				missingCount, s.unitPriceDiamond, s.bundleDiscountBps));
			for (const auto &missingId : s.missingUnlockableIds)
			{
				out->add_missing_appearance_ids(missingId);
			}
		}
	}

	// ── 灵宠幻化目录与当前实例穿戴快照（纯外观零数值） ──
	const std::string_view petOwnedBits =
		profile != nullptr ? std::string_view(profile->pet_cosmetic_owned_bits()) : std::string_view();
	if (profile != nullptr)
	{
		info.set_pet_cosmetic_owned_bits(profile->pet_cosmetic_owned_bits());
	}
	struct PetCosmeticRow
	{
		uint32_t configId;
		std::string cosmeticKey;
		std::string name;
		uint32_t targetPetTableId;
		uint32_t visualPetTableId;
		std::string visualArtKey;
		uint32_t sortOrder;
		bool owned;
		uint64_t mallSkuId;
		std::string acquireHint;
		std::string desc;
		uint32_t cardItemId;
		uint32_t cardItemCount;
		uint32_t ownedCardCount;
		uint32_t spiritShopGoodsId;
	};
	std::vector<PetCosmeticRow> petCosmetics;
	const auto &petCosmeticRows = PetCosmeticTableManager::Instance().FindAll().data();
	petCosmetics.reserve(static_cast<std::size_t>(petCosmeticRows.size()));
	for (const auto &row : petCosmeticRows)
	{
		if (row.enabled() == 0)
		{
			continue;
		}
		petCosmetics.push_back(PetCosmeticRow{
			row.id(),
			row.cosmetic_key(),
			row.name(),
			row.target_pet_table_id(),
			row.visual_pet_table_id(),
			row.visual_art_key(),
			row.sort_order(),
			player_appearance::IsPetCosmeticOwned(petOwnedBits, row.id()),
			row.mall_sku_id(),
			row.acquire_hint(),
			row.desc(),
			row.card_item_id(),
			row.card_item_count(),
			OwnedCardCount(player, row.card_item_id()),
			row.spirit_shop_goods_id(),
		});
	}
	std::sort(petCosmetics.begin(), petCosmetics.end(), [](const PetCosmeticRow &a, const PetCosmeticRow &b)
			  {
				  if (a.sortOrder != b.sortOrder)
				  {
					  return a.sortOrder < b.sortOrder;
				  }
				  return a.configId < b.configId;
			  });
	for (const auto &item : petCosmetics)
	{
		auto *out = info.add_pet_cosmetics();
		out->set_config_id(item.configId);
		out->set_cosmetic_key(item.cosmeticKey);
		out->set_name(item.name);
		out->set_target_pet_table_id(item.targetPetTableId);
		out->set_visual_pet_table_id(item.visualPetTableId);
		out->set_visual_art_key(item.visualArtKey);
		out->set_sort_order(item.sortOrder);
		out->set_owned(item.owned);
		out->set_mall_sku_id(item.mallSkuId);
		out->set_acquire_hint(item.acquireHint);
		out->set_desc(item.desc);
		out->set_card_item_id(item.cardItemId);
		out->set_card_item_count(item.cardItemCount);
		out->set_owned_card_count(item.ownedCardCount);
		out->set_spirit_shop_goods_id(item.spiritShopGoodsId);
	}
	if (const auto *pets = registry.valid(player) ? registry.try_get<PlayerPetComp>(player) : nullptr; pets != nullptr)
	{
		for (const auto &pet : pets->pets())
		{
			uint32_t resolvedCosmeticId = 0;
			std::string resolvedArtKey;
			ResolvePetCosmeticVisual(player, pet, resolvedCosmeticId, resolvedArtKey);
			auto *equipped = info.add_equipped_pet_cosmetics();
			equipped->set_pet_id(pet.pet_id());
			equipped->set_cosmetic_id(resolvedCosmeticId);
		}
	}

	// ── 技能特效目录与当前启用映射（纯战斗画面零数值） ──
	const std::string_view vfxOwnedBits =
		profile != nullptr ? std::string_view(profile->skill_vfx_owned_bits()) : std::string_view();
	if (profile != nullptr)
	{
		info.set_skill_vfx_owned_bits(profile->skill_vfx_owned_bits());
	}
	struct SkillVfxRow
	{
		uint32_t configId;
		std::string vfxKey;
		std::string name;
		uint32_t skillTableId;
		std::string fxId;
		std::string projectileFxId;
		std::string telegraphFxId;
		std::string tintHex;
		uint32_t sortOrder;
		bool owned;
		uint64_t mallSkuId;
		std::string acquireHint;
		std::string desc;
		uint32_t cardItemId;
		uint32_t cardItemCount;
		uint32_t ownedCardCount;
		uint32_t spiritShopGoodsId;
	};
	std::vector<SkillVfxRow> vfxList;
	const auto &vfxRows = SkillVfxCosmeticTableManager::Instance().FindAll().data();
	vfxList.reserve(static_cast<std::size_t>(vfxRows.size()));
	for (const auto &row : vfxRows)
	{
		if (row.enabled() == 0)
		{
			continue;
		}
		vfxList.push_back(SkillVfxRow{
			row.id(),
			row.vfx_key(),
			row.name(),
			row.skill_table_id(),
			row.fx_id(),
			row.projectile_fx_id(),
			row.telegraph_fx_id(),
			row.tint_hex(),
			row.sort_order(),
			player_appearance::IsSkillVfxOwned(vfxOwnedBits, row.id()),
			row.mall_sku_id(),
			row.acquire_hint(),
			row.desc(),
			row.card_item_id(),
			row.card_item_count(),
			OwnedCardCount(player, row.card_item_id()),
			row.spirit_shop_goods_id(),
		});
	}
	std::sort(vfxList.begin(), vfxList.end(), [](const SkillVfxRow &a, const SkillVfxRow &b)
			  {
				  if (a.sortOrder != b.sortOrder)
				  {
					  return a.sortOrder < b.sortOrder;
				  }
				  return a.configId < b.configId;
			  });
	for (const auto &item : vfxList)
	{
		auto *out = info.add_skill_vfx_cosmetics();
		out->set_config_id(item.configId);
		out->set_vfx_key(item.vfxKey);
		out->set_name(item.name);
		out->set_skill_table_id(item.skillTableId);
		out->set_fx_id(item.fxId);
		out->set_projectile_fx_id(item.projectileFxId);
		out->set_telegraph_fx_id(item.telegraphFxId);
		out->set_tint_hex(item.tintHex);
		out->set_sort_order(item.sortOrder);
		out->set_owned(item.owned);
		out->set_mall_sku_id(item.mallSkuId);
		out->set_acquire_hint(item.acquireHint);
		out->set_desc(item.desc);
		out->set_card_item_id(item.cardItemId);
		out->set_card_item_count(item.cardItemCount);
		out->set_owned_card_count(item.ownedCardCount);
		out->set_spirit_shop_goods_id(item.spiritShopGoodsId);
	}
	if (profile != nullptr)
	{
		for (const auto &[skillId, cosmeticId] : profile->equipped_skill_vfx())
		{
			if (skillId == 0 || cosmeticId == 0)
			{
				continue;
			}
			const auto *row = SkillVfxCosmeticTableManager::Instance().FindByIdSilent(cosmeticId).first;
			if (row == nullptr || row->enabled() == 0 || row->skill_table_id() != skillId)
			{
				continue;
			}
			if (!player_appearance::IsSkillVfxOwned(vfxOwnedBits, cosmeticId))
			{
				continue;
			}
			(*info.mutable_equipped_skill_vfx())[skillId] = cosmeticId;
		}
	}

	// 仙途轻享卡「衣柜随心试穿」周额度（UTC+8 周一 05:00 重置，抗时钟回拨）与真实/绑定灵石余额。
	const bool lightCardActive = AfkPassSystem::IsActive(player, nowUnixSec);
	info.set_light_card_trial_quota(afk_pass::WeeklyFreeTrialQuota(lightCardActive));
	if (profile != nullptr)
	{
		uint64_t weekStartMs = 0u;
		uint64_t nextWeekMs = 0u;
		uint32_t usedThisWeek = profile->light_card_trial_used();
		if (PlayerEquipmentMaterialRewardSystem::ResolveWeek(nowUnixSec * 1000ULL, weekStartMs, nextWeekMs) &&
			weekStartMs > profile->light_card_trial_week_start_ms())
		{
			usedThisWeek = 0u;
		}
		info.set_light_card_trial_used(usedThisWeek);
	}
	info.set_diamond_balance(CurrencySystem::GetBalance(player, kCurrencyDiamond));
	info.set_bind_diamond_balance(CurrencySystem::GetBalance(player, kCurrencyBindDiamond));

	// 批次 B2：排面装饰目录、权威穿戴映射、全城同乐周绑银与好友赠礼周次数。
	const std::string_view showcaseOwnedBits =
		profile != nullptr ? std::string_view(profile->showcase_cosmetic_owned_bits()) : std::string_view{};
	if (profile != nullptr && !profile->showcase_cosmetic_owned_bits().empty())
	{
		info.set_showcase_cosmetic_owned_bits(profile->showcase_cosmetic_owned_bits());
	}
	struct ShowcaseRowView
	{
		uint32_t configId;
		std::string cosmeticKey;
		uint32_t slotKind;
		std::string name;
		std::string assetKey;
		std::string secondaryAssetKey;
		uint32_t sortOrder;
		bool owned;
		uint32_t cardItemId;
		uint32_t cardItemCount;
		uint32_t ownedCardCount;
		uint32_t spiritShopGoodsId;
		std::string acquireHint;
		std::string desc;
	};
	std::vector<ShowcaseRowView> showcaseList;
	const auto &showcaseRows = CosmeticShowcaseTableManager::Instance().FindAll().data();
	showcaseList.reserve(static_cast<std::size_t>(showcaseRows.size()));
	for (const auto &row : showcaseRows)
	{
		if (row.enabled() == 0)
		{
			continue;
		}
		showcaseList.push_back(ShowcaseRowView{
			row.id(), row.cosmetic_key(), row.slot_kind(), row.name(),
			row.asset_key(), row.secondary_asset_key(), row.sort_order(),
			player_appearance::IsShowcaseCosmeticOwned(showcaseOwnedBits, row.id()),
			row.card_item_id(), row.card_item_count(), OwnedCardCount(player, row.card_item_id()),
			row.spirit_shop_goods_id(), row.acquire_hint(), row.desc(),
		});
	}
	std::sort(showcaseList.begin(), showcaseList.end(), [](const ShowcaseRowView &a, const ShowcaseRowView &b)
			  { return a.sortOrder != b.sortOrder ? a.sortOrder < b.sortOrder : a.configId < b.configId; });
	for (const auto &item : showcaseList)
	{
		auto *out = info.add_showcase_cosmetics();
		out->set_config_id(item.configId);
		out->set_cosmetic_key(item.cosmeticKey);
		out->set_slot_kind(item.slotKind);
		out->set_name(item.name);
		out->set_asset_key(item.assetKey);
		out->set_secondary_asset_key(item.secondaryAssetKey);
		out->set_sort_order(item.sortOrder);
		out->set_owned(item.owned);
		out->set_card_item_id(item.cardItemId);
		out->set_card_item_count(item.cardItemCount);
		out->set_owned_card_count(item.ownedCardCount);
		out->set_spirit_shop_goods_id(item.spiritShopGoodsId);
		out->set_acquire_hint(item.acquireHint);
		out->set_desc(item.desc);
	}
	if (profile != nullptr)
	{
		for (const auto &[slotKind, cosmeticId] : profile->equipped_showcase_cosmetics())
		{
			if (!player_appearance::IsValidShowcaseSlot(slotKind) || cosmeticId == 0)
			{
				continue;
			}
			const auto *row = CosmeticShowcaseTableManager::Instance().FindByIdSilent(cosmeticId).first;
			if (row == nullptr || row->enabled() == 0 || row->slot_kind() != slotKind)
			{
				continue;
			}
			if (!player_appearance::IsShowcaseCosmeticOwned(showcaseOwnedBits, cosmeticId))
			{
				continue;
			}
			(*info.mutable_equipped_showcase_cosmetics())[slotKind] = cosmeticId;
		}
		uint64_t weekStartMs = 0u;
		uint64_t nextWeekMs = 0u;
		const bool hasWeek = PlayerEquipmentMaterialRewardSystem::ResolveWeek(nowUnixSec * 1000ULL, weekStartMs, nextWeekMs);
		uint32_t celebrationClaimed = profile->celebration_bind_gold_claimed();
		if (hasWeek && weekStartMs > profile->celebration_week_start_ms())
		{
			celebrationClaimed = 0u;
		}
		info.set_celebration_bind_gold_claimed(celebrationClaimed);
		uint32_t giftSent = profile->cosmetic_gift_sent_count();
		if (hasWeek && weekStartMs > profile->cosmetic_gift_week_start_ms())
		{
			giftSent = 0u;
		}
		info.set_cosmetic_gift_sent_this_week(giftSent);
	}
	info.set_celebration_bind_gold_weekly_cap(player_appearance::kCelebrationWeeklyBindGoldCap);
	info.set_cosmetic_gift_weekly_limit(player_appearance::kCosmeticGiftWeeklyLimit);
}

uint32_t PlayerAppearanceSystem::SwitchAppearance(entt::entity player,
												  const SwitchAppearanceRequest &request,
												  uint64_t nowUnixSec,
												  SwitchAppearanceResponse &response)
{
	response.clear_info();
	response.clear_replayed();

	auto &registry = tlsEcs.actorRegistry;
	if (!registry.valid(player))
	{
		return kEntityIsNull;
	}
	const auto *guid = registry.try_get<PlayerGuidComp>(player);
	const Guid playerId = guid != nullptr ? guid->value : kInvalidGuid;

	// 1. 幂等查账排在一切依赖状态的预检之前(与 AfkPassSystem::Buy 同契约)。
	const uint64_t clientRequestId = request.client_request_id();
	if (clientRequestId == 0)
	{
		return kInvalidParameter;
	}
	std::string fingerprint = ClientRequestFingerprint(request);
	ClientRequestResult first;
	switch (client_request_dedup::Check(player, clientRequestId, ClientRequestKind::kSwitchAppearance, fingerprint, first))
	{
	case ClientRequestVerdict::kReplay:
		response.set_replayed(true);
		FillInfo(player, nowUnixSec, *response.mutable_info());
		return kSuccess;
	case ClientRequestVerdict::kMismatch:
		return kInvalidParameter;
	case ClientRequestVerdict::kUnavailable:
		return kServiceUnavailable;
	default:
		break;
	}

	// 2. 规则表与可写闸。
	player_appearance::Rule rule;
	const char *problem = nullptr;
	if (!LoadCurrentRule(rule, problem))
	{
		LOG_ERROR << "[PlayerAppearance] switch refused: AppearanceRule unavailable (" << problem
				  << ") player_id=" << playerId;
		return static_cast<uint32_t>(kAppearanceUnavailable);
	}
	if (const uint32_t mutTip = CheckMutabilityTip(player); mutTip != kSuccess)
	{
		return mutTip;
	}

	// 3. 目标形象存在、启用且存在稳定位索引(在扣卡前验证,保证扣卡后绝不因位映射缺失失败)。
	const EnabledAppearanceMeta target = FindEnabledAppearance(request.appearance_id());
	if (target.configId == 0)
	{
		return static_cast<uint32_t>(kAppearanceInvalid);
	}
	if (!player_appearance::AppearanceBitIndex(target.configId).has_value())
	{
		LOG_ERROR << "[PlayerAppearance] switch refused: missing bit_index for config_id=" << target.configId
				  << " player_id=" << playerId;
		return static_cast<uint32_t>(kAppearanceUnavailable);
	}

	// 4. 事实源持久组件。
	auto *profile = registry.try_get<PlayerProfileComp>(player);
	if (profile == nullptr)
	{
		LOG_ERROR << "[PlayerAppearance] switch refused: missing PlayerProfileComp player_id=" << playerId;
		return static_cast<uint32_t>(kAppearanceUnavailable);
	}
	if (profile->appearance_id() == request.appearance_id())
	{
		return static_cast<uint32_t>(kAppearanceAlreadyCurrent);
	}

	// 5. 判定免费切换 vs 扣形象卡买断解锁(fail-closed)。
	const bool alreadyOwned = player_appearance::IsOwned(
		profile->appearance_owned_bits(), target.configId, profile->appearance_id(), request.appearance_id());
	const player_appearance::SwitchPlan plan =
		player_appearance::PlanSwitch(alreadyOwned, request.expect_free_switch(), target.cardUnlockable);
	if (plan == player_appearance::SwitchPlan::kRefuseNotOwned)
	{
		return static_cast<uint32_t>(kAppearanceNotOwned);
	}
	if (plan == player_appearance::SwitchPlan::kRefuseNotCardUnlockable)
	{
		return static_cast<uint32_t>(kAppearanceNotCardUnlockable);
	}

	const bool consumeCard = (plan == player_appearance::SwitchPlan::kCardUnlock);
	if (consumeCard)
	{
		auto *bags = registry.try_get<PlayerBagsComp>(player);
		if (bags == nullptr)
		{
			LOG_ERROR << "[PlayerAppearance] switch refused: missing PlayerBagsComp player_id=" << playerId;
			return static_cast<uint32_t>(kAppearanceUnavailable);
		}
		const ItemCountMap consumed{{rule.cardItemId, rule.cardItemCount}};
		if (BagService::CheckRemovable(player, bags->bags[kInventory], consumed) != BagService::RemovalVerdict::kEnough)
		{
			return static_cast<uint32_t>(kAppearanceNoCard);
		}
		if (const uint32_t removeErr = BagService::RemoveItemsExact(
				player, bags->bags[kInventory], consumed, TX_APPEARANCE_SWITCH, clientRequestId, request.appearance_id());
			removeErr != kSuccess)
		{
			LOG_ERROR << "[PlayerAppearance] switch refused: RemoveItemsExact failed after precheck player_id="
					  << playerId << " item_id=" << rule.cardItemId << " err=" << removeErr;
			return static_cast<uint32_t>(kAppearanceUnavailable);
		}
	}

	// 6. 原子修改:保留原永久形象与新形象的拥有位 -> 更新永久形象并结束试用 -> 记幂等键 -> 请求关键进度存盘 -> 广播。
	const std::string beforePermanent = profile->appearance_id();
	std::string ownedBits = profile->appearance_owned_bits();
	if (const uint32_t beforeConfigId = FindAppearanceConfigIdAny(beforePermanent); beforeConfigId != 0)
	{
		player_appearance::MarkOwned(ownedBits, beforeConfigId);
	}
	player_appearance::MarkOwned(ownedBits, target.configId);
	profile->set_appearance_owned_bits(std::move(ownedBits));

	profile->set_appearance_id(request.appearance_id());
	profile->clear_trial_appearance_id();
	profile->set_trial_expires_at(0);
	profile->set_appearance_switch_seq(profile->appearance_switch_seq() + 1);
	if (playerId != kInvalidGuid)
	{
		tlsActiveTrials.erase(playerId);
	}

	client_request_dedup::Remember(player, clientRequestId, ClientRequestKind::kSwitchAppearance,
								   std::move(fingerprint), ClientRequestResult{});
	RequestSave(player, consumeCard ? "appearance_switch" : "appearance_free_switch");

	LOG_INFO << "[PlayerAppearance] metric=appearance_switched player_id=" << playerId
			 << " before=" << beforePermanent << " after=" << request.appearance_id()
			 << " config_id=" << target.configId << " free_switch=" << (!consumeCard ? 1 : 0)
			 << " card_item_id=" << (consumeCard ? rule.cardItemId : 0u)
			 << " card_count=" << (consumeCard ? rule.cardItemCount : 0u)
			 << " client_request_id=" << clientRequestId;

	BroadcastAppearanceChanged(player, playerId, request.appearance_id(), /*isTrial=*/false, /*trialExpiresAt=*/0);
	FillInfo(player, nowUnixSec, *response.mutable_info());
	return kSuccess;
}

uint32_t PlayerAppearanceSystem::GrantAppearance(entt::entity player,
												 std::string_view appearanceId,
												 uint64_t nowUnixSec,
												 bool *alreadyOwned)
{
	if (alreadyOwned != nullptr)
	{
		*alreadyOwned = false;
	}
	auto &registry = tlsEcs.actorRegistry;
	if (!registry.valid(player))
	{
		return kEntityIsNull;
	}
	const auto *guid = registry.try_get<PlayerGuidComp>(player);
	const Guid playerId = guid != nullptr ? guid->value : kInvalidGuid;

	if (const uint32_t mutTip = CheckMutabilityTip(player); mutTip != kSuccess)
	{
		return mutTip;
	}
	const EnabledAppearanceMeta target = FindEnabledAppearance(appearanceId);
	if (target.configId == 0)
	{
		return static_cast<uint32_t>(kAppearanceInvalid);
	}
	if (!player_appearance::AppearanceBitIndex(target.configId).has_value())
	{
		LOG_ERROR << "[PlayerAppearance] grant refused: missing bit_index for config_id=" << target.configId
				  << " player_id=" << playerId;
		return static_cast<uint32_t>(kAppearanceUnavailable);
	}
	auto *profile = registry.try_get<PlayerProfileComp>(player);
	if (profile == nullptr)
	{
		LOG_ERROR << "[PlayerAppearance] grant refused: missing PlayerProfileComp player_id=" << playerId;
		return static_cast<uint32_t>(kAppearanceUnavailable);
	}
	if (player_appearance::IsOwned(
			profile->appearance_owned_bits(), target.configId, profile->appearance_id(), appearanceId))
	{
		if (alreadyOwned != nullptr)
		{
			*alreadyOwned = true;
		}
		return kSuccess;
	}

	std::string ownedBits = profile->appearance_owned_bits();
	player_appearance::MarkOwned(ownedBits, target.configId);
	profile->set_appearance_owned_bits(std::move(ownedBits));
	RequestSave(player, "appearance_grant");

	LOG_INFO << "[PlayerAppearance] metric=appearance_granted player_id=" << playerId
			 << " appearance_id=" << std::string(appearanceId) << " config_id=" << target.configId;

	AppearanceStateNotify notify;
	notify.set_trial_expired(false);
	FillInfo(player, nowUnixSec, *notify.mutable_info());
	PushStateNotify(player, notify);
	return kSuccess;
}

uint32_t PlayerAppearanceSystem::StartTrial(entt::entity player,
											const StartAppearanceTrialRequest &request,
											uint64_t nowUnixSec,
											StartAppearanceTrialResponse &response)
{
	response.clear_info();
	response.clear_replayed();

	auto &registry = tlsEcs.actorRegistry;
	if (!registry.valid(player))
	{
		return kEntityIsNull;
	}
	const auto *guid = registry.try_get<PlayerGuidComp>(player);
	const Guid playerId = guid != nullptr ? guid->value : kInvalidGuid;

	// 1. 幂等查账排在一切状态预检之前:首次成功后该形象的试用 bit 已置 1,重发若不先查账会被误拒。
	const uint64_t clientRequestId = request.client_request_id();
	if (clientRequestId == 0)
	{
		return kInvalidParameter;
	}
	std::string fingerprint = ClientRequestFingerprint(request);
	ClientRequestResult first;
	switch (client_request_dedup::Check(player, clientRequestId, ClientRequestKind::kStartAppearanceTrial, fingerprint, first))
	{
	case ClientRequestVerdict::kReplay:
		response.set_replayed(true);
		FillInfo(player, nowUnixSec, *response.mutable_info());
		return kSuccess;
	case ClientRequestVerdict::kMismatch:
		return kInvalidParameter;
	case ClientRequestVerdict::kUnavailable:
		return kServiceUnavailable;
	default:
		break;
	}

	// 2. 规则表与可写闸。
	player_appearance::Rule rule;
	const char *problem = nullptr;
	if (!LoadCurrentRule(rule, problem))
	{
		LOG_ERROR << "[PlayerAppearance] start trial refused: AppearanceRule unavailable (" << problem
				  << ") player_id=" << playerId;
		return static_cast<uint32_t>(kAppearanceUnavailable);
	}
	if (const uint32_t mutTip = CheckMutabilityTip(player); mutTip != kSuccess)
	{
		return mutTip;
	}

	// 3. 目标形象存在且启用,且存在稳定位索引。
	const EnabledAppearanceMeta target = FindEnabledAppearance(request.appearance_id());
	const uint32_t targetConfigId = target.configId;
	if (targetConfigId == 0)
	{
		return static_cast<uint32_t>(kAppearanceInvalid);
	}
	if (!player_appearance::AppearanceBitIndex(targetConfigId).has_value())
	{
		LOG_ERROR << "[PlayerAppearance] start trial refused: missing bit_index for config_id=" << targetConfigId
				  << " player_id=" << playerId;
		return static_cast<uint32_t>(kAppearanceUnavailable);
	}

	// 4. 事实源组件检查。
	auto *profile = registry.try_get<PlayerProfileComp>(player);
	if (profile == nullptr)
	{
		LOG_ERROR << "[PlayerAppearance] start trial refused: missing PlayerProfileComp player_id=" << playerId;
		return static_cast<uint32_t>(kAppearanceUnavailable);
	}
	if (profile->appearance_id() == request.appearance_id())
	{
		return static_cast<uint32_t>(kAppearanceAlreadyCurrent);
	}
	if (player_appearance::IsOwned(
			profile->appearance_owned_bits(), targetConfigId, profile->appearance_id(), request.appearance_id()))
	{
		return static_cast<uint32_t>(kAppearanceAlreadyOwned);
	}
	const bool baseTrialUsed = player_appearance::IsTrialUsed(profile->appearance_trial_used_bits(), targetConfigId);
	bool consumeLightCardWeeklyQuota = false;
	uint64_t lightCardWeekStartMs = profile->light_card_trial_week_start_ms();
	uint32_t nextLightCardTrialUsed = profile->light_card_trial_used();
	if (baseTrialUsed)
	{
		if (!AfkPassSystem::IsActive(player, nowUnixSec))
		{
			return static_cast<uint32_t>(kAppearanceTrialAlreadyUsed);
		}
		uint64_t resolvedWeekStartMs = 0u;
		uint64_t resolvedNextWeekMs = 0u;
		if (!PlayerEquipmentMaterialRewardSystem::ResolveWeek(nowUnixSec * 1000ULL, resolvedWeekStartMs, resolvedNextWeekMs))
		{
			return static_cast<uint32_t>(kAppearanceUnavailable);
		}
		// 抗时钟回拨：仅当新周起点严格大于已存起点时滚周清零。
		if (resolvedWeekStartMs > lightCardWeekStartMs)
		{
			lightCardWeekStartMs = resolvedWeekStartMs;
			nextLightCardTrialUsed = 0u;
		}
		if (nextLightCardTrialUsed >= afk_pass::kLightCardWeeklyFreeTrialQuota)
		{
			return static_cast<uint32_t>(kAppearanceTrialAlreadyUsed);
		}
		++nextLightCardTrialUsed;
		consumeLightCardWeeklyQuota = true;
	}

	// 5. 写入 bit 位图(保留未知高位)或扣减轻享卡本周随心试穿次数 + 覆盖当前试用形象与到期时刻 + 记幂等键 + 存盘 + 广播。
	if (!consumeLightCardWeeklyQuota)
	{
		std::string bits = profile->appearance_trial_used_bits();
		if (!player_appearance::MarkTrialUsed(bits, targetConfigId))
		{
			return static_cast<uint32_t>(kAppearanceUnavailable);
		}
		profile->set_appearance_trial_used_bits(std::move(bits));
	}
	else
	{
		profile->set_light_card_trial_week_start_ms(lightCardWeekStartMs);
		profile->set_light_card_trial_used(nextLightCardTrialUsed);
	}
	const uint64_t expiresAt = nowUnixSec + rule.trialDurationSeconds;
	profile->set_trial_appearance_id(request.appearance_id());
	profile->set_trial_expires_at(expiresAt);
	if (playerId != kInvalidGuid)
	{
		tlsActiveTrials[playerId] = expiresAt;
	}

	client_request_dedup::Remember(player, clientRequestId, ClientRequestKind::kStartAppearanceTrial,
								   std::move(fingerprint), ClientRequestResult{});
	RequestSave(player, consumeLightCardWeeklyQuota ? "appearance_light_card_trial" : "appearance_trial_start");

	LOG_INFO << "[PlayerAppearance] metric=appearance_trial_started player_id=" << playerId
			 << " appearance_id=" << request.appearance_id() << " config_id=" << targetConfigId
			 << " light_card_perk=" << (consumeLightCardWeeklyQuota ? 1 : 0)
			 << " expires_at=" << expiresAt << " client_request_id=" << clientRequestId;

	BroadcastAppearanceChanged(player, playerId, request.appearance_id(), /*isTrial=*/true, expiresAt);
	FillInfo(player, nowUnixSec, *response.mutable_info());
	return kSuccess;
}

uint32_t PlayerAppearanceSystem::GrantAdTrial(entt::entity player,
											  std::string_view appearanceId,
											  uint64_t nowUnixSec,
											  bool dryRun)
{
	auto &registry = tlsEcs.actorRegistry;
	if (!registry.valid(player))
	{
		return kEntityIsNull;
	}
	if (appearanceId.empty())
	{
		return kInvalidParameter;
	}
	player_appearance::Rule rule;
	const char *problem = nullptr;
	if (!LoadCurrentRule(rule, problem))
	{
		return static_cast<uint32_t>(kAppearanceUnavailable);
	}
	const EnabledAppearanceMeta target = FindEnabledAppearance(appearanceId);
	const uint32_t targetConfigId = target.configId;
	if (targetConfigId == 0u || !player_appearance::AppearanceBitIndex(targetConfigId).has_value())
	{
		return static_cast<uint32_t>(kAppearanceInvalid);
	}
	auto *profile = registry.try_get<PlayerProfileComp>(player);
	if (profile == nullptr)
	{
		return static_cast<uint32_t>(kAppearanceUnavailable);
	}
	if (profile->appearance_id() == appearanceId ||
		player_appearance::IsOwned(profile->appearance_owned_bits(), targetConfigId, profile->appearance_id(), appearanceId))
	{
		return static_cast<uint32_t>(kAppearanceAlreadyOwned);
	}
	if (dryRun)
	{
		return kSuccess;
	}
	const uint64_t durationSec = rule.trialDurationSeconds > 0u ? rule.trialDurationSeconds : 3600ULL;
	const uint64_t expiresAt = nowUnixSec + durationSec;
	profile->set_trial_appearance_id(std::string(appearanceId));
	profile->set_trial_expires_at(expiresAt);
	const auto *guid = registry.try_get<PlayerGuidComp>(player);
	const Guid playerId = guid != nullptr ? guid->value : kInvalidGuid;
	if (playerId != kInvalidGuid)
	{
		tlsActiveTrials[playerId] = expiresAt;
	}
	RequestSave(player, "rewarded_ad_wardrobe_trial");
	BroadcastAppearanceChanged(player, playerId, std::string(appearanceId), /*isTrial=*/true, expiresAt);
	LOG_INFO << "[PlayerAppearance] metric=rewarded_ad_trial_granted player_id=" << playerId
			 << " appearance_id=" << std::string(appearanceId) << " expires_at=" << expiresAt;
	return kSuccess;
}

uint32_t PlayerAppearanceSystem::CancelTrial(entt::entity player, uint64_t nowUnixSec, PlayerAppearanceInfo &info)
{
	info.Clear();
	auto &registry = tlsEcs.actorRegistry;
	if (!registry.valid(player))
	{
		return kEntityIsNull;
	}
	const auto *guid = registry.try_get<PlayerGuidComp>(player);
	const Guid playerId = guid != nullptr ? guid->value : kInvalidGuid;

	if (const uint32_t mutTip = CheckMutabilityTip(player); mutTip != kSuccess)
	{
		return mutTip;
	}
	auto *profile = registry.try_get<PlayerProfileComp>(player);
	if (profile == nullptr)
	{
		LOG_ERROR << "[PlayerAppearance] cancel trial refused: missing PlayerProfileComp player_id=" << playerId;
		return static_cast<uint32_t>(kAppearanceUnavailable);
	}
	if (!player_appearance::IsTrialActive(profile->trial_appearance_id(), profile->trial_expires_at(), nowUnixSec))
	{
		return static_cast<uint32_t>(kAppearanceNoActiveTrial);
	}

	const std::string cancelledTrial = profile->trial_appearance_id();
	profile->clear_trial_appearance_id();
	profile->set_trial_expires_at(0);
	if (playerId != kInvalidGuid)
	{
		tlsActiveTrials.erase(playerId);
	}
	RequestSave(player, "appearance_trial_cancel");

	LOG_INFO << "[PlayerAppearance] metric=appearance_trial_cancelled player_id=" << playerId
			 << " trial_appearance_id=" << cancelledTrial << " reverted_to=" << profile->appearance_id();

	BroadcastAppearanceChanged(player, playerId, profile->appearance_id(), /*isTrial=*/false, /*trialExpiresAt=*/0);
	FillInfo(player, nowUnixSec, info);
	return kSuccess;
}

void PlayerAppearanceSystem::ResolvePetCosmeticVisual(entt::entity player,
													  const PetInstance &pet,
													  uint32_t &outCosmeticId,
													  std::string &outArtKey)
{
	outCosmeticId = 0;
	outArtKey.clear();
	if (pet.cosmetic_id() == 0)
	{
		return;
	}
	const auto &registry = tlsEcs.actorRegistry;
	if (!registry.valid(player))
	{
		return;
	}
	const auto *profile = registry.try_get<PlayerProfileComp>(player);
	if (profile == nullptr)
	{
		return;
	}
	const auto *row = PetCosmeticTableManager::Instance().FindByIdSilent(pet.cosmetic_id()).first;
	if (row == nullptr || row->enabled() == 0)
	{
		return;
	}
	if (!player_appearance::IsPetSpeciesCompatible(row->target_pet_table_id(), pet.pet_table_id()))
	{
		return;
	}
	if (!player_appearance::IsPetCosmeticOwned(profile->pet_cosmetic_owned_bits(), row->id()))
	{
		return;
	}
	outCosmeticId = row->id();
	outArtKey = row->visual_art_key();
}

void PlayerAppearanceSystem::FillBattleSkillVfx(entt::entity player, BattlePlayerSnapshot &snapshot)
{
	snapshot.clear_equipped_skill_vfx();
	snapshot.set_formation_skin_id(0u);
	snapshot.set_entrance_victory_skin_id(0u);
	const auto &registry = tlsEcs.actorRegistry;
	if (!registry.valid(player))
	{
		return;
	}
	const auto *profile = registry.try_get<PlayerProfileComp>(player);
	if (profile == nullptr)
	{
		return;
	}
	if (!profile->equipped_skill_vfx().empty())
	{
		const std::string_view ownedBits = profile->skill_vfx_owned_bits();
		for (const auto &[skillId, cosmeticId] : profile->equipped_skill_vfx())
		{
			if (skillId == 0 || cosmeticId == 0)
			{
				continue;
			}
			const auto *row = SkillVfxCosmeticTableManager::Instance().FindByIdSilent(cosmeticId).first;
			if (row == nullptr || row->enabled() == 0 || row->skill_table_id() != skillId)
			{
				continue;
			}
			if (!player_appearance::IsSkillVfxOwned(ownedBits, cosmeticId))
			{
				continue;
			}
			(*snapshot.mutable_equipped_skill_vfx())[skillId] = cosmeticId;
		}
	}
	// M-6 权威校验：仅透传已永久拥有且未下架的脚底阵纹(slot=1)与入场/胜利横幅(slot=2)，未拥有静默回落 0。
	const std::string_view showcaseOwnedBits = profile->showcase_cosmetic_owned_bits();
	auto resolveSlot = [&](uint32_t slotKind) -> uint32_t
	{
		const auto it = profile->equipped_showcase_cosmetics().find(slotKind);
		if (it == profile->equipped_showcase_cosmetics().end() || it->second == 0)
		{
			return 0u;
		}
		const auto *row = CosmeticShowcaseTableManager::Instance().FindByIdSilent(it->second).first;
		if (row == nullptr || row->enabled() == 0 || row->slot_kind() != slotKind)
		{
			return 0u;
		}
		return player_appearance::IsShowcaseCosmeticOwned(showcaseOwnedBits, it->second) ? it->second : 0u;
	};
	snapshot.set_formation_skin_id(resolveSlot(player_appearance::kShowcaseSlotFormation));
	snapshot.set_entrance_victory_skin_id(resolveSlot(player_appearance::kShowcaseSlotEntranceVictory));
}

uint32_t PlayerAppearanceSystem::EquipPetCosmetic(entt::entity player,
												  const EquipPetCosmeticRequest &request,
												  uint64_t nowUnixSec,
												  EquipPetCosmeticResponse &response)
{
	response.Clear();
	auto &registry = tlsEcs.actorRegistry;
	if (!registry.valid(player))
	{
		return kEntityIsNull;
	}
	const uint64_t clientRequestId = request.client_request_id();
	if (clientRequestId == 0 || request.pet_id() == 0)
	{
		return kInvalidParameter;
	}
	std::string fingerprint = ClientRequestFingerprint(request);
	ClientRequestResult first;
	switch (client_request_dedup::Check(player, clientRequestId, ClientRequestKind::kEquipPetCosmetic, fingerprint, first))
	{
	case ClientRequestVerdict::kReplay:
		response.set_pet_id(request.pet_id());
		response.set_equipped_cosmetic_id(request.cosmetic_id());
		response.set_replayed(true);
		FillInfo(player, nowUnixSec, *response.mutable_info());
		return kSuccess;
	case ClientRequestVerdict::kMismatch:
		return kInvalidParameter;
	case ClientRequestVerdict::kUnavailable:
		return kServiceUnavailable;
	default:
		break;
	}

	if (const uint32_t mutTip = CheckMutabilityTip(player); mutTip != kSuccess)
	{
		return mutTip;
	}
	const auto *guid = registry.try_get<PlayerGuidComp>(player);
	const Guid playerId = guid != nullptr ? guid->value : kInvalidGuid;
	auto *profile = registry.try_get<PlayerProfileComp>(player);
	auto *petComp = registry.try_get<PlayerPetComp>(player);
	if (profile == nullptr || petComp == nullptr)
	{
		LOG_ERROR << "[PlayerAppearance] equip pet cosmetic refused: missing profile or pet comp player_id=" << playerId;
		return static_cast<uint32_t>(kAppearanceUnavailable);
	}

	int petIndex = -1;
	for (int i = 0; i < petComp->pets_size(); ++i)
	{
		if (petComp->pets(i).pet_id() == request.pet_id())
		{
			petIndex = i;
			break;
		}
	}
	if (petIndex < 0)
	{
		return static_cast<uint32_t>(kPetNotFound);
	}
	auto *pet = petComp->mutable_pets(petIndex);

	const uint32_t targetCosmeticId = request.cosmetic_id();
	bool consumeVoucher = false;
	uint32_t voucherItemId = 0;
	uint32_t voucherItemCount = 0;
	std::string cosmeticKey;
	if (targetCosmeticId != 0)
	{
		const auto *row = PetCosmeticTableManager::Instance().FindByIdSilent(targetCosmeticId).first;
		if (row == nullptr || row->enabled() == 0)
		{
			return static_cast<uint32_t>(kAppearanceInvalid);
		}
		if (!player_appearance::PetCosmeticBitIndex(row->id()).has_value())
		{
			LOG_ERROR << "[PlayerAppearance] equip pet cosmetic refused: missing bit_index id=" << row->id()
					  << " player_id=" << playerId;
			return static_cast<uint32_t>(kAppearanceUnavailable);
		}
		if (!player_appearance::IsPetSpeciesCompatible(row->target_pet_table_id(), pet->pet_table_id()))
		{
			return static_cast<uint32_t>(kAppearanceInvalid);
		}
		const bool alreadyOwned = player_appearance::IsPetCosmeticOwned(profile->pet_cosmetic_owned_bits(), row->id());
		const bool cardUnlockable = row->card_item_id() != 0 && row->card_item_count() > 0;
		const player_appearance::SwitchPlan plan =
			player_appearance::PlanSwitch(alreadyOwned, request.expect_free_equip(), cardUnlockable);
		if (plan == player_appearance::SwitchPlan::kRefuseNotOwned)
		{
			return static_cast<uint32_t>(kAppearanceNotOwned);
		}
		if (plan == player_appearance::SwitchPlan::kRefuseNotCardUnlockable)
		{
			return static_cast<uint32_t>(kAppearanceNotCardUnlockable);
		}
		consumeVoucher = (plan == player_appearance::SwitchPlan::kCardUnlock);
		voucherItemId = row->card_item_id();
		voucherItemCount = row->card_item_count();
		cosmeticKey = row->cosmetic_key();
	}

	if (consumeVoucher)
	{
		auto *bags = registry.try_get<PlayerBagsComp>(player);
		if (bags == nullptr)
		{
			LOG_ERROR << "[PlayerAppearance] equip pet cosmetic refused: missing PlayerBagsComp player_id=" << playerId;
			return static_cast<uint32_t>(kAppearanceUnavailable);
		}
		const ItemCountMap consumed{{voucherItemId, voucherItemCount}};
		if (BagService::CheckRemovable(player, bags->bags[kInventory], consumed) != BagService::RemovalVerdict::kEnough)
		{
			return static_cast<uint32_t>(kAppearanceNoCard);
		}
		if (const uint32_t removeErr = BagService::RemoveItemsExact(
				player, bags->bags[kInventory], consumed, TX_APPEARANCE_SWITCH, clientRequestId, cosmeticKey);
			removeErr != kSuccess)
		{
			LOG_ERROR << "[PlayerAppearance] equip pet cosmetic refused: RemoveItemsExact failed player_id="
					  << playerId << " item_id=" << voucherItemId << " err=" << removeErr;
			return static_cast<uint32_t>(kAppearanceUnavailable);
		}
		if (!player_appearance::MarkPetCosmeticOwned(*profile->mutable_pet_cosmetic_owned_bits(), targetCosmeticId))
		{
			return static_cast<uint32_t>(kAppearanceUnavailable);
		}
		pet->set_cosmetic_id(targetCosmeticId);
		client_request_dedup::Remember(player, clientRequestId, ClientRequestKind::kEquipPetCosmetic,
									   std::move(fingerprint), ClientRequestResult{});
		RequestSave(player, "pet_cosmetic_unlocked_and_equipped");
		LOG_INFO << "[PlayerAppearance] metric=pet_cosmetic_unlocked player_id=" << playerId
				 << " pet_id=" << pet->pet_id() << " cosmetic_id=" << targetCosmeticId
				 << " card_item_id=" << voucherItemId << " card_count=" << voucherItemCount
				 << " client_request_id=" << clientRequestId;
		response.set_pet_id(pet->pet_id());
		response.set_equipped_cosmetic_id(targetCosmeticId);
		FillInfo(player, nowUnixSec, *response.mutable_info());
		AppearanceStateNotify notify;
		*notify.mutable_info() = response.info();
		PushStateNotify(player, notify);
		return kSuccess;
	}

	response.set_pet_id(pet->pet_id());
	if (pet->cosmetic_id() == targetCosmeticId)
	{
		response.set_equipped_cosmetic_id(targetCosmeticId);
		response.set_replayed(true);
		FillInfo(player, nowUnixSec, *response.mutable_info());
		return kSuccess;
	}

	pet->set_cosmetic_id(targetCosmeticId);
	RequestSave(player, targetCosmeticId == 0 ? "pet_cosmetic_cleared" : "pet_cosmetic_equipped");
	LOG_INFO << "[PlayerAppearance] metric=pet_cosmetic_updated player_id=" << playerId
			 << " pet_id=" << pet->pet_id() << " cosmetic_id=" << targetCosmeticId;

	response.set_equipped_cosmetic_id(targetCosmeticId);
	FillInfo(player, nowUnixSec, *response.mutable_info());
	AppearanceStateNotify notify;
	*notify.mutable_info() = response.info();
	PushStateNotify(player, notify);
	return kSuccess;
}

uint32_t PlayerAppearanceSystem::EquipSkillVfx(entt::entity player,
											   const EquipSkillVfxRequest &request,
											   uint64_t nowUnixSec,
											   EquipSkillVfxResponse &response)
{
	response.Clear();
	auto &registry = tlsEcs.actorRegistry;
	if (!registry.valid(player))
	{
		return kEntityIsNull;
	}
	const uint64_t clientRequestId = request.client_request_id();
	if (clientRequestId == 0 || request.skill_table_id() == 0)
	{
		return kInvalidParameter;
	}
	std::string fingerprint = ClientRequestFingerprint(request);
	ClientRequestResult first;
	switch (client_request_dedup::Check(player, clientRequestId, ClientRequestKind::kEquipSkillVfx, fingerprint, first))
	{
	case ClientRequestVerdict::kReplay:
		response.set_skill_table_id(request.skill_table_id());
		response.set_equipped_cosmetic_id(request.cosmetic_id());
		response.set_replayed(true);
		FillInfo(player, nowUnixSec, *response.mutable_info());
		return kSuccess;
	case ClientRequestVerdict::kMismatch:
		return kInvalidParameter;
	case ClientRequestVerdict::kUnavailable:
		return kServiceUnavailable;
	default:
		break;
	}

	if (const uint32_t mutTip = CheckMutabilityTip(player); mutTip != kSuccess)
	{
		return mutTip;
	}
	const auto *guid = registry.try_get<PlayerGuidComp>(player);
	const Guid playerId = guid != nullptr ? guid->value : kInvalidGuid;
	auto *profile = registry.try_get<PlayerProfileComp>(player);
	if (profile == nullptr)
	{
		LOG_ERROR << "[PlayerAppearance] equip skill vfx refused: missing PlayerProfileComp player_id=" << playerId;
		return static_cast<uint32_t>(kAppearanceUnavailable);
	}

	const uint32_t skillTableId = request.skill_table_id();
	const uint32_t targetCosmeticId = request.cosmetic_id();
	bool consumeVoucher = false;
	uint32_t voucherItemId = 0;
	uint32_t voucherItemCount = 0;
	std::string vfxKey;
	if (targetCosmeticId != 0)
	{
		const auto *row = SkillVfxCosmeticTableManager::Instance().FindByIdSilent(targetCosmeticId).first;
		if (row == nullptr || row->enabled() == 0 || row->skill_table_id() != skillTableId)
		{
			return static_cast<uint32_t>(kAppearanceInvalid);
		}
		if (!player_appearance::SkillVfxBitIndex(row->id()).has_value())
		{
			LOG_ERROR << "[PlayerAppearance] equip skill vfx refused: missing bit_index id=" << row->id()
					  << " player_id=" << playerId;
			return static_cast<uint32_t>(kAppearanceUnavailable);
		}
		if (!PlayerHasUsableSkill(player, skillTableId))
		{
			return static_cast<uint32_t>(kAppearanceInvalid);
		}
		const bool alreadyOwned = player_appearance::IsSkillVfxOwned(profile->skill_vfx_owned_bits(), row->id());
		const bool cardUnlockable = row->card_item_id() != 0 && row->card_item_count() > 0;
		const player_appearance::SwitchPlan plan =
			player_appearance::PlanSwitch(alreadyOwned, request.expect_free_equip(), cardUnlockable);
		if (plan == player_appearance::SwitchPlan::kRefuseNotOwned)
		{
			return static_cast<uint32_t>(kAppearanceNotOwned);
		}
		if (plan == player_appearance::SwitchPlan::kRefuseNotCardUnlockable)
		{
			return static_cast<uint32_t>(kAppearanceNotCardUnlockable);
		}
		consumeVoucher = (plan == player_appearance::SwitchPlan::kCardUnlock);
		voucherItemId = row->card_item_id();
		voucherItemCount = row->card_item_count();
		vfxKey = row->vfx_key();
	}

	if (consumeVoucher)
	{
		auto *bags = registry.try_get<PlayerBagsComp>(player);
		if (bags == nullptr)
		{
			LOG_ERROR << "[PlayerAppearance] equip skill vfx refused: missing PlayerBagsComp player_id=" << playerId;
			return static_cast<uint32_t>(kAppearanceUnavailable);
		}
		const ItemCountMap consumed{{voucherItemId, voucherItemCount}};
		if (BagService::CheckRemovable(player, bags->bags[kInventory], consumed) != BagService::RemovalVerdict::kEnough)
		{
			return static_cast<uint32_t>(kAppearanceNoCard);
		}
		if (const uint32_t removeErr = BagService::RemoveItemsExact(
				player, bags->bags[kInventory], consumed, TX_APPEARANCE_SWITCH, clientRequestId, vfxKey);
			removeErr != kSuccess)
		{
			LOG_ERROR << "[PlayerAppearance] equip skill vfx refused: RemoveItemsExact failed player_id="
					  << playerId << " item_id=" << voucherItemId << " err=" << removeErr;
			return static_cast<uint32_t>(kAppearanceUnavailable);
		}
		if (!player_appearance::MarkSkillVfxOwned(*profile->mutable_skill_vfx_owned_bits(), targetCosmeticId))
		{
			return static_cast<uint32_t>(kAppearanceUnavailable);
		}
		(*profile->mutable_equipped_skill_vfx())[skillTableId] = targetCosmeticId;
		client_request_dedup::Remember(player, clientRequestId, ClientRequestKind::kEquipSkillVfx,
									   std::move(fingerprint), ClientRequestResult{});
		RequestSave(player, "skill_vfx_unlocked_and_equipped");
		LOG_INFO << "[PlayerAppearance] metric=skill_vfx_unlocked player_id=" << playerId
				 << " skill_table_id=" << skillTableId << " cosmetic_id=" << targetCosmeticId
				 << " card_item_id=" << voucherItemId << " card_count=" << voucherItemCount
				 << " client_request_id=" << clientRequestId;
		response.set_skill_table_id(skillTableId);
		response.set_equipped_cosmetic_id(targetCosmeticId);
		FillInfo(player, nowUnixSec, *response.mutable_info());
		AppearanceStateNotify notify;
		*notify.mutable_info() = response.info();
		PushStateNotify(player, notify);
		return kSuccess;
	}

	const auto it = profile->equipped_skill_vfx().find(skillTableId);
	const uint32_t currentId = it != profile->equipped_skill_vfx().end() ? it->second : 0;
	response.set_skill_table_id(skillTableId);
	if (currentId == targetCosmeticId)
	{
		response.set_equipped_cosmetic_id(targetCosmeticId);
		response.set_replayed(true);
		FillInfo(player, nowUnixSec, *response.mutable_info());
		return kSuccess;
	}

	if (targetCosmeticId == 0)
	{
		profile->mutable_equipped_skill_vfx()->erase(skillTableId);
	}
	else
	{
		(*profile->mutable_equipped_skill_vfx())[skillTableId] = targetCosmeticId;
	}
	RequestSave(player, targetCosmeticId == 0 ? "skill_vfx_cleared" : "skill_vfx_equipped");
	LOG_INFO << "[PlayerAppearance] metric=skill_vfx_updated player_id=" << playerId
			 << " skill_table_id=" << skillTableId << " cosmetic_id=" << targetCosmeticId;

	response.set_equipped_cosmetic_id(targetCosmeticId);
	FillInfo(player, nowUnixSec, *response.mutable_info());
	AppearanceStateNotify notify;
	*notify.mutable_info() = response.info();
	PushStateNotify(player, notify);
	return kSuccess;
}

uint32_t PlayerAppearanceSystem::GrantPetCosmetic(entt::entity player,
												  uint32_t cosmeticId,
												  uint64_t nowUnixSec,
												  bool *alreadyOwned)
{
	if (alreadyOwned != nullptr)
	{
		*alreadyOwned = false;
	}
	auto &registry = tlsEcs.actorRegistry;
	if (!registry.valid(player))
	{
		return kEntityIsNull;
	}
	if (const uint32_t mutTip = CheckMutabilityTip(player); mutTip != kSuccess)
	{
		return mutTip;
	}
	const auto *row = PetCosmeticTableManager::Instance().FindByIdSilent(cosmeticId).first;
	if (row == nullptr || row->enabled() == 0)
	{
		return static_cast<uint32_t>(kAppearanceInvalid);
	}
	if (!player_appearance::PetCosmeticBitIndex(row->id()).has_value())
	{
		return static_cast<uint32_t>(kAppearanceUnavailable);
	}
	auto *profile = registry.try_get<PlayerProfileComp>(player);
	if (profile == nullptr)
	{
		return static_cast<uint32_t>(kAppearanceUnavailable);
	}
	if (player_appearance::IsPetCosmeticOwned(profile->pet_cosmetic_owned_bits(), row->id()))
	{
		if (alreadyOwned != nullptr)
		{
			*alreadyOwned = true;
		}
		return kSuccess;
	}
	if (!player_appearance::MarkPetCosmeticOwned(*profile->mutable_pet_cosmetic_owned_bits(), row->id()))
	{
		return static_cast<uint32_t>(kAppearanceUnavailable);
	}
	RequestSave(player, "pet_cosmetic_granted");
	AppearanceStateNotify notify;
	FillInfo(player, nowUnixSec, *notify.mutable_info());
	PushStateNotify(player, notify);
	return kSuccess;
}

uint32_t PlayerAppearanceSystem::GrantSkillVfx(entt::entity player,
											   uint32_t cosmeticId,
											   uint64_t nowUnixSec,
											   bool *alreadyOwned)
{
	if (alreadyOwned != nullptr)
	{
		*alreadyOwned = false;
	}
	auto &registry = tlsEcs.actorRegistry;
	if (!registry.valid(player))
	{
		return kEntityIsNull;
	}
	if (const uint32_t mutTip = CheckMutabilityTip(player); mutTip != kSuccess)
	{
		return mutTip;
	}
	const auto *row = SkillVfxCosmeticTableManager::Instance().FindByIdSilent(cosmeticId).first;
	if (row == nullptr || row->enabled() == 0)
	{
		return static_cast<uint32_t>(kAppearanceInvalid);
	}
	if (!player_appearance::SkillVfxBitIndex(row->id()).has_value())
	{
		return static_cast<uint32_t>(kAppearanceUnavailable);
	}
	auto *profile = registry.try_get<PlayerProfileComp>(player);
	if (profile == nullptr)
	{
		return static_cast<uint32_t>(kAppearanceUnavailable);
	}
	if (player_appearance::IsSkillVfxOwned(profile->skill_vfx_owned_bits(), row->id()))
	{
		if (alreadyOwned != nullptr)
		{
			*alreadyOwned = true;
		}
		return kSuccess;
	}
	if (!player_appearance::MarkSkillVfxOwned(*profile->mutable_skill_vfx_owned_bits(), row->id()))
	{
		return static_cast<uint32_t>(kAppearanceUnavailable);
	}
	RequestSave(player, "skill_vfx_granted");
	AppearanceStateNotify notify;
	FillInfo(player, nowUnixSec, *notify.mutable_info());
	PushStateNotify(player, notify);
	return kSuccess;
}

void PlayerAppearanceSystem::OnPlayerLoaded(entt::entity player, uint64_t nowUnixSec)
{
	auto &registry = tlsEcs.actorRegistry;
	if (!registry.valid(player))
	{
		return;
	}
	const auto *guid = registry.try_get<PlayerGuidComp>(player);
	auto *profile = registry.try_get<PlayerProfileComp>(player);
	if (guid == nullptr || profile == nullptr)
	{
		return;
	}
	registry.emplace_or_replace<PlayerAppearanceCommittedComp>(
		player, PlayerAppearanceCommittedComp{profile->appearance_id()});

	// 载入对账:目录里的外观副本只靠提交之后的那一次同步维护,而待同步条目只在内存里 —— 进程在提交与 data_service 确认
	// 之间退出(崩溃、停机时 data_service 不通),这一次同步就丢了,此后没有任何路径会再发,副本停在旧外观上。
	// 每次载入拿刚读出的已提交外观请 data_service 对一次:目录已是它就什么都不写。只发一次、不重试,不成等下次载入。
	if (!profile->appearance_id().empty())
	{
		RequestDirectorySync(guid->value, profile->appearance_id(), /*retryUntilAcked=*/false, nowUnixSec * 1000ULL);
	}

	if (!profile->trial_appearance_id().empty())
	{
		if (profile->trial_expires_at() <= nowUnixSec)
		{
			// 离线期间试用已到期:入场即清理并触发一次存盘,不发过时试用状态给场景。
			LOG_INFO << "[PlayerAppearance] metric=appearance_trial_expired_on_load player_id=" << guid->value
					 << " trial_appearance_id=" << profile->trial_appearance_id()
					 << " expired_at=" << profile->trial_expires_at();
			profile->clear_trial_appearance_id();
			profile->set_trial_expires_at(0);
			tlsActiveTrials.erase(guid->value);
			RequestSave(player, "appearance_trial_expired_on_load");
		}
		else
		{
			tlsActiveTrials[guid->value] = profile->trial_expires_at();
		}
	}
	else
	{
		tlsActiveTrials.erase(guid->value);
	}

	// 好友赠礼发件箱载入对账:存档里还在的待投递 / 待退回记录都已随上一次存盘提交,登记成可投并当场重投。
	// 进程在「存盘提交」与「对方收件箱确认」之间退出、玩家下线、换节点,都靠这里接着投;对方收件箱按礼单号幂等。
	// 放在本函数最后:投递注入点可以当场回调,回调里会改 profile 里的这两份列表。
	AdoptCommittedGiftRecords(guid->value, *profile, nowUnixSec * 1000ULL);
}

void PlayerAppearanceSystem::OnSaveCommitted(Guid playerId, const PlayerAllData &committed, uint64_t nowMs)
{
	// 好友赠礼发件箱:这份快照里的待投递 / 待退回记录此刻已经落盘,登记成可投并投出去(设计 §2.3 第 2、4 条)。
	// 排在外观判变之前:那一段在永久外观没变时提前返回。
	AdoptCommittedGiftRecords(playerId, committed.player_database_data().profile_component(), nowMs);

	const entt::entity player = tlsEcs.GetPlayer(playerId);
	auto &registry = tlsEcs.actorRegistry;
	auto *committedComp = registry.valid(player) ? registry.try_get<PlayerAppearanceCommittedComp>(player) : nullptr;
	if (committedComp == nullptr)
	{
		return;
	}
	const std::string &committedAppearance = committed.player_database_data().profile_component().appearance_id();
	if (committedAppearance.empty() || committedAppearance == committedComp->permanentAppearanceId)
	{
		return;
	}
	committedComp->permanentAppearanceId = committedAppearance;

	RequestDirectorySync(playerId, committedAppearance, /*retryUntilAcked=*/true, nowMs);
}

void PlayerAppearanceSystem::OnPlayerDestroyed(Guid playerId)
{
	tlsActiveTrials.erase(playerId);
	// 目录外观同步表不在这里清。条目只带玩家 id 与目标值,发送与重试都不碰实体;在这里一起丢掉的话,
	// 「改完外观、同步还没被 data_service 确认就下线 / 换节点」的玩家,目录副本就停在旧外观上 ——
	// 登录侧拿这份副本展示选角列表,还拿它判断角色形象是否已下架(下架的角色不列出、不许进)。

	// 好友赠礼发件箱的运行期状态在这里清,和上面相反:落结局(删记录、退灵石)要改存档,人不在本节点就落不了,
	// 留着条目只会空投。记录本身在存档里,下一次载入(可能在别的节点)按存档重新登记、重投;在途那一次的回调回来时
	// 查不到条目,自动作废。
	tlsGiftOutboxes.erase(playerId);
}

void PlayerAppearanceSystem::Tick(uint64_t nowUnixSec, uint64_t nowMs)
{
	// 1. 试用到期扫描(表空 O(1) 返回)。
	if (!tlsActiveTrials.empty())
	{
		std::vector<Guid> expiredPlayers;
		for (const auto &[playerId, expiresAt] : tlsActiveTrials)
		{
			if (expiresAt <= nowUnixSec)
			{
				expiredPlayers.push_back(playerId);
			}
		}
		for (Guid playerId : expiredPlayers)
		{
			tlsActiveTrials.erase(playerId);
			const entt::entity player = tlsEcs.GetPlayer(playerId);
			auto &registry = tlsEcs.actorRegistry;
			if (!registry.valid(player))
			{
				continue;
			}
			auto *profile = registry.try_get<PlayerProfileComp>(player);
			if (profile == nullptr || profile->trial_appearance_id().empty() || profile->trial_expires_at() > nowUnixSec)
			{
				continue;
			}
			// 冻结/交接期间不改持久组件,重新挂回待下一秒(或目标节点加载时清理)。
			if (!player_mutability::IsPlayerMutable(player))
			{
				tlsActiveTrials[playerId] = profile->trial_expires_at();
				continue;
			}

			const std::string expiredTrial = profile->trial_appearance_id();
			profile->clear_trial_appearance_id();
			profile->set_trial_expires_at(0);
			RequestSave(player, "appearance_trial_expired");

			LOG_INFO << "[PlayerAppearance] metric=appearance_trial_expired player_id=" << playerId
					 << " trial_appearance_id=" << expiredTrial << " reverted_to=" << profile->appearance_id();

			BroadcastAppearanceChanged(
				player, playerId, profile->appearance_id(), /*isTrial=*/false, /*trialExpiresAt=*/0);
			AppearanceStateNotify notify;
			notify.set_trial_expired(true);
			FillInfo(player, nowUnixSec, *notify.mutable_info());
			PushStateNotify(player, notify);
		}
	}

	// 2. 目录永久外观同步退避重试(表空 O(1) 返回)。
	if (!tlsDirectorySyncs.empty())
	{
		std::vector<Guid> dueSyncs;
		for (const auto &[playerId, state] : tlsDirectorySyncs)
		{
			if (!state.rpcInFlight && state.nextRetryAtMs != 0 && state.nextRetryAtMs <= nowMs)
			{
				dueSyncs.push_back(playerId);
			}
		}
		for (Guid playerId : dueSyncs)
		{
			DispatchDirectorySync(playerId, nowMs);
		}
	}

	// 3. 好友赠礼发件箱:在途超时按结局未知处理,到点的退避重投(表空 O(1) 返回)。
	TickGiftOutboxes(nowMs);
}

void PlayerAppearanceSystem::SetTestHooks(TestHooks hooks)
{
	tlsTestHooks = std::move(hooks);
}

void PlayerAppearanceSystem::ResetTestState()
{
	tlsActiveTrials.clear();
	tlsDirectorySyncs.clear();
	tlsSceneCelebrations.clear();
	tlsNextCelebrationId = 1ULL;
	// 礼单号不在这里:它由发号器发,不随本系统的运行期状态重置。投递编号也不归 1:重置之前发出去、之后才回来的
	// 回调(单测里模拟「重启前的那一次投递」)不能和重置之后的新投递对上号。
	tlsGiftOutboxes.clear();
	tlsTestHooks = TestHooks{};
}

uint32_t PlayerAppearanceSystem::BuySeriesBundle(entt::entity player,
												 const BuyAppearanceSeriesBundleRequest &request,
												 uint64_t nowUnixSec,
												 BuyAppearanceSeriesBundleResponse &response)
{
	response.Clear();
	auto &registry = tlsEcs.actorRegistry;
	if (!registry.valid(player))
	{
		return kEntityIsNull;
	}
	const uint64_t clientRequestId = request.client_request_id();
	if (clientRequestId == 0 || request.series_id() == 0)
	{
		return kInvalidParameter;
	}
	const auto *guid = registry.try_get<PlayerGuidComp>(player);
	const Guid playerId = guid != nullptr ? guid->value : kInvalidGuid;

	// 1. 幂等查重排在一切状态预检之前。
	std::string fingerprint = ClientRequestFingerprint(request);
	ClientRequestResult first;
	switch (client_request_dedup::Check(
		player, clientRequestId, ClientRequestKind::kBuyAppearanceSeriesBundle, fingerprint, first))
	{
	case ClientRequestVerdict::kReplay:
		response.set_replayed(true);
		response.set_unlocked_count(first.appearanceBundleUnlockedCount);
		response.set_spent_diamond(first.appearanceBundleSpentDiamond);
		FillInfo(player, nowUnixSec, *response.mutable_info());
		return kSuccess;
	case ClientRequestVerdict::kMismatch:
		return kInvalidParameter;
	case ClientRequestVerdict::kUnavailable:
		return kServiceUnavailable;
	default:
		break;
	}

	// 2. 可写闸与持久组件检查。
	if (const uint32_t mutTip = CheckMutabilityTip(player); mutTip != kSuccess)
	{
		return mutTip;
	}
	auto *profile = registry.try_get<PlayerProfileComp>(player);
	if (profile == nullptr)
	{
		LOG_ERROR << "[PlayerAppearance] series bundle refused: missing PlayerProfileComp player_id=" << playerId;
		return static_cast<uint32_t>(kAppearanceUnavailable);
	}

	// 3. 查找启用系列与补齐包折扣配置。
	uint32_t discountBps = 0u;
	uint32_t unitPriceDiamond = 0u;
	bool seriesFound = false;
	for (const auto &s : AppearanceSeriesTableManager::Instance().FindAll().data())
	{
		if (s.id() == request.series_id() && s.enabled() != 0)
		{
			seriesFound = true;
			discountBps = s.bundle_discount_bps();
			unitPriceDiamond = s.unit_price_diamond();
			break;
		}
	}
	if (!seriesFound || !player_appearance::BundlePricingValid(discountBps, unitPriceDiamond) ||
		discountBps == 0 || unitPriceDiamond == 0)
	{
		return static_cast<uint32_t>(kAppearanceSeriesBundleUnavailable);
	}

	// 4. 实时枚举系列成员与当前缺失的可卡换角色（确保每位都有稳定 bit_index）。
	struct MissingTarget
	{
		uint32_t configId{0};
		std::string appearanceId;
	};
	uint32_t totalCount = 0u;
	uint32_t ownedCount = 0u;
	std::vector<MissingTarget> missing;
	const std::string_view ownedBits = profile->appearance_owned_bits();
	const std::string_view permanentView = profile->appearance_id();
	for (const auto &row : CharacterAppearanceTableManager::Instance().FindAll().data())
	{
		if (row.enabled() == 0 || row.series_id() != request.series_id())
		{
			continue;
		}
		++totalCount;
		if (player_appearance::IsOwned(ownedBits, row.id(), permanentView, row.appearance_id()))
		{
			++ownedCount;
		}
		else if (row.card_unlockable() != 0)
		{
			if (!player_appearance::AppearanceBitIndex(row.id()).has_value())
			{
				LOG_ERROR << "[PlayerAppearance] series bundle refused: missing bit_index config_id=" << row.id()
						  << " player_id=" << playerId;
				return static_cast<uint32_t>(kAppearanceUnavailable);
			}
			missing.push_back(MissingTarget{row.id(), row.appearance_id()});
		}
	}
	if (missing.empty())
	{
		return static_cast<uint32_t>(kAppearanceSeriesAlreadyCompleted);
	}
	const uint32_t missingCount = static_cast<uint32_t>(missing.size());
	if (!player_appearance::IsSeriesBundleEligible(discountBps, unitPriceDiamond, totalCount, ownedCount, missingCount))
	{
		return static_cast<uint32_t>(kAppearanceSeriesBundleUnavailable);
	}

	// 5. 报价与缺失清单强校验（M-3 防线：防并发刚获其中 1 人后多扣冤枉钱）。
	std::sort(missing.begin(), missing.end(),
			  [](const MissingTarget &a, const MissingTarget &b) { return a.appearanceId < b.appearanceId; });
	std::vector<std::string> actualIds;
	actualIds.reserve(missing.size());
	for (const auto &m : missing)
	{
		actualIds.push_back(m.appearanceId);
	}
	std::vector<std::string> expectedIds(request.expected_missing_appearance_ids().begin(),
										 request.expected_missing_appearance_ids().end());
	std::sort(expectedIds.begin(), expectedIds.end());
	const uint64_t expectedPrice =
		player_appearance::ComputeSeriesBundleDiscountPrice(missingCount, unitPriceDiamond, discountBps);
	if (expectedIds != actualIds || request.expected_price_diamond() != expectedPrice || expectedPrice == 0)
	{
		return static_cast<uint32_t>(kAppearanceSeriesBundlePriceChanged);
	}

	// 6. 仅扣真实充值灵石（严禁混扣绑定灵石）。
	if (expectedPrice > static_cast<uint64_t>(std::numeric_limits<int64_t>::max()) ||
		!CurrencySystem::CanAfford(player, kCurrencyDiamond, static_cast<int64_t>(expectedPrice)))
	{
		return static_cast<uint32_t>(kAppearanceSeriesBundleCurrencyNotEnough);
	}

	const uint32_t deductErr = CurrencySystem::DeductCurrency(
		player, kCurrencyDiamond, static_cast<int64_t>(expectedPrice), TX_APPEARANCE_SERIES_BUNDLE, clientRequestId);
	if (deductErr != kSuccess)
	{
		LOG_ERROR << "[PlayerAppearance] series bundle currency deduct failed player_id=" << playerId
				  << " series_id=" << request.series_id() << " price=" << expectedPrice << " err=" << deductErr;
		return deductErr == kAssetCurrencyInsufficient
				   ? static_cast<uint32_t>(kAppearanceSeriesBundleCurrencyNotEnough)
				   : static_cast<uint32_t>(kAppearanceUnavailable);
	}

	// 7. 批量置位永久拥有位图（保留未知高位） + 记幂等结果 + 存盘 + 通知。
	std::string nextOwnedBits = profile->appearance_owned_bits();
	for (const auto &m : missing)
	{
		player_appearance::MarkOwned(nextOwnedBits, m.configId);
	}
	profile->set_appearance_owned_bits(std::move(nextOwnedBits));

	ClientRequestResult recorded;
	recorded.appearanceBundleUnlockedCount = missingCount;
	recorded.appearanceBundleSpentDiamond = expectedPrice;
	client_request_dedup::Remember(player, clientRequestId, ClientRequestKind::kBuyAppearanceSeriesBundle,
								   std::move(fingerprint), recorded);
	RequestSave(player, "appearance_series_bundle");

	LOG_INFO << "[PlayerAppearance] metric=appearance_series_bundle_bought player_id=" << playerId
			 << " series_id=" << request.series_id() << " unlocked_count=" << missingCount
			 << " spent_diamond=" << expectedPrice << " client_request_id=" << clientRequestId;

	response.set_unlocked_count(missingCount);
	response.set_spent_diamond(expectedPrice);
	FillInfo(player, nowUnixSec, *response.mutable_info());

	AppearanceStateNotify notify;
	notify.set_trial_expired(false);
	*notify.mutable_info() = response.info();
	PushStateNotify(player, notify);
	return kSuccess;
}

uint32_t PlayerAppearanceSystem::EquipShowcaseCosmetic(entt::entity player,
													   const EquipShowcaseCosmeticRequest &request,
													   uint64_t nowUnixSec,
													   EquipShowcaseCosmeticResponse &response)
{
	response.Clear();
	auto &registry = tlsEcs.actorRegistry;
	if (!registry.valid(player))
	{
		return kEntityIsNull;
	}
	const uint64_t clientRequestId = request.client_request_id();
	const uint32_t slotKind = request.slot_kind();
	if (clientRequestId == 0 || !player_appearance::IsValidShowcaseSlot(slotKind))
	{
		return kInvalidParameter;
	}
	std::string fingerprint = ClientRequestFingerprint(request);
	ClientRequestResult first;
	switch (client_request_dedup::Check(
		player, clientRequestId, ClientRequestKind::kEquipShowcaseCosmetic, fingerprint, first))
	{
	case ClientRequestVerdict::kReplay:
		response.set_slot_kind(slotKind);
		response.set_equipped_cosmetic_id(request.cosmetic_id());
		response.set_replayed(true);
		FillInfo(player, nowUnixSec, *response.mutable_info());
		return kSuccess;
	case ClientRequestVerdict::kMismatch:
		return kInvalidParameter;
	case ClientRequestVerdict::kUnavailable:
		return kServiceUnavailable;
	default:
		break;
	}

	if (const uint32_t mutTip = CheckMutabilityTip(player); mutTip != kSuccess)
	{
		return mutTip;
	}
	const auto *guid = registry.try_get<PlayerGuidComp>(player);
	const Guid playerId = guid != nullptr ? guid->value : kInvalidGuid;
	auto *profile = registry.try_get<PlayerProfileComp>(player);
	if (profile == nullptr)
	{
		LOG_ERROR << "[PlayerAppearance] equip showcase refused: missing PlayerProfileComp player_id=" << playerId;
		return static_cast<uint32_t>(kAppearanceUnavailable);
	}

	const uint32_t targetId = request.cosmetic_id();
	bool consumeVoucher = false;
	uint32_t voucherItemId = 0;
	uint32_t voucherItemCount = 0;
	std::string cosmeticKey;
	if (targetId != 0)
	{
		const auto *row = CosmeticShowcaseTableManager::Instance().FindByIdSilent(targetId).first;
		if (row == nullptr || row->enabled() == 0 || row->slot_kind() != slotKind)
		{
			return static_cast<uint32_t>(kAppearanceInvalid);
		}
		if (!player_appearance::ShowcaseCosmeticBitIndex(row->id()).has_value())
		{
			LOG_ERROR << "[PlayerAppearance] equip showcase refused: missing bit_index id=" << row->id()
					  << " player_id=" << playerId;
			return static_cast<uint32_t>(kAppearanceUnavailable);
		}
		const bool alreadyOwned = player_appearance::IsShowcaseCosmeticOwned(profile->showcase_cosmetic_owned_bits(), row->id());
		const bool cardUnlockable = row->card_item_id() != 0 && row->card_item_count() > 0;
		const auto plan = player_appearance::PlanSwitch(alreadyOwned, request.expect_free_equip(), cardUnlockable);
		if (plan == player_appearance::SwitchPlan::kRefuseNotOwned)
		{
			return static_cast<uint32_t>(kAppearanceNotOwned);
		}
		if (plan == player_appearance::SwitchPlan::kRefuseNotCardUnlockable)
		{
			return static_cast<uint32_t>(kAppearanceNotCardUnlockable);
		}
		consumeVoucher = (plan == player_appearance::SwitchPlan::kCardUnlock);
		voucherItemId = row->card_item_id();
		voucherItemCount = row->card_item_count();
		cosmeticKey = row->cosmetic_key();
	}

	if (consumeVoucher)
	{
		auto *bags = registry.try_get<PlayerBagsComp>(player);
		if (bags == nullptr)
		{
			LOG_ERROR << "[PlayerAppearance] equip showcase refused: missing PlayerBagsComp player_id=" << playerId;
			return static_cast<uint32_t>(kAppearanceUnavailable);
		}
		const ItemCountMap consumed{{voucherItemId, voucherItemCount}};
		if (BagService::CheckRemovable(player, bags->bags[kInventory], consumed) != BagService::RemovalVerdict::kEnough)
		{
			return static_cast<uint32_t>(kAppearanceNoCard);
		}
		if (const uint32_t removeErr = BagService::RemoveItemsExact(
				player, bags->bags[kInventory], consumed, TX_APPEARANCE_SWITCH, clientRequestId, cosmeticKey);
			removeErr != kSuccess)
		{
			LOG_ERROR << "[PlayerAppearance] equip showcase refused: RemoveItemsExact failed player_id="
					  << playerId << " item_id=" << voucherItemId << " err=" << removeErr;
			return static_cast<uint32_t>(kAppearanceUnavailable);
		}
		if (!player_appearance::MarkShowcaseCosmeticOwned(*profile->mutable_showcase_cosmetic_owned_bits(), targetId))
		{
			return static_cast<uint32_t>(kAppearanceUnavailable);
		}
		(*profile->mutable_equipped_showcase_cosmetics())[slotKind] = targetId;
		client_request_dedup::Remember(player, clientRequestId, ClientRequestKind::kEquipShowcaseCosmetic,
									   std::move(fingerprint), ClientRequestResult{});
		RequestSave(player, "showcase_cosmetic_unlocked_and_equipped");
		LOG_INFO << "[PlayerAppearance] metric=showcase_cosmetic_unlocked player_id=" << playerId
				 << " slot_kind=" << slotKind << " cosmetic_id=" << targetId
				 << " card_item_id=" << voucherItemId << " client_request_id=" << clientRequestId;
		response.set_slot_kind(slotKind);
		response.set_equipped_cosmetic_id(targetId);
		FillInfo(player, nowUnixSec, *response.mutable_info());
		AppearanceStateNotify notify;
		*notify.mutable_info() = response.info();
		PushStateNotify(player, notify);
		return kSuccess;
	}

	const auto it = profile->equipped_showcase_cosmetics().find(slotKind);
	const uint32_t currentId = it != profile->equipped_showcase_cosmetics().end() ? it->second : 0u;
	response.set_slot_kind(slotKind);
	if (currentId == targetId)
	{
		response.set_equipped_cosmetic_id(targetId);
		response.set_replayed(true);
		FillInfo(player, nowUnixSec, *response.mutable_info());
		return kSuccess;
	}
	if (targetId == 0)
	{
		profile->mutable_equipped_showcase_cosmetics()->erase(slotKind);
	}
	else
	{
		(*profile->mutable_equipped_showcase_cosmetics())[slotKind] = targetId;
	}
	RequestSave(player, targetId == 0 ? "showcase_cosmetic_cleared" : "showcase_cosmetic_equipped");
	LOG_INFO << "[PlayerAppearance] metric=showcase_cosmetic_updated player_id=" << playerId
			 << " slot_kind=" << slotKind << " cosmetic_id=" << targetId;
	response.set_equipped_cosmetic_id(targetId);
	FillInfo(player, nowUnixSec, *response.mutable_info());
	AppearanceStateNotify notify;
	*notify.mutable_info() = response.info();
	PushStateNotify(player, notify);
	return kSuccess;
}

uint32_t PlayerAppearanceSystem::GrantShowcaseCosmetic(entt::entity player,
													   uint32_t cosmeticId,
													   uint64_t nowUnixSec,
													   bool *alreadyOwned)
{
	if (alreadyOwned != nullptr)
	{
		*alreadyOwned = false;
	}
	auto &registry = tlsEcs.actorRegistry;
	if (!registry.valid(player) || cosmeticId == 0)
	{
		return kInvalidParameter;
	}
	auto *profile = registry.try_get<PlayerProfileComp>(player);
	if (profile == nullptr)
	{
		return static_cast<uint32_t>(kAppearanceUnavailable);
	}
	const auto *row = CosmeticShowcaseTableManager::Instance().FindByIdSilent(cosmeticId).first;
	if (row == nullptr || !player_appearance::ShowcaseCosmeticBitIndex(cosmeticId).has_value())
	{
		return static_cast<uint32_t>(kAppearanceInvalid);
	}
	if (player_appearance::IsShowcaseCosmeticOwned(profile->showcase_cosmetic_owned_bits(), cosmeticId))
	{
		if (alreadyOwned != nullptr)
		{
			*alreadyOwned = true;
		}
		return kSuccess;
	}
	player_appearance::MarkShowcaseCosmeticOwned(*profile->mutable_showcase_cosmetic_owned_bits(), cosmeticId);
	RequestSave(player, "showcase_cosmetic_granted");
	AppearanceStateNotify notify;
	FillInfo(player, nowUnixSec, *notify.mutable_info());
	PushStateNotify(player, notify);
	return kSuccess;
}

uint32_t PlayerAppearanceSystem::CastCityCelebration(entt::entity player,
													 const CastCityCelebrationRequest &request,
													 uint64_t nowUnixSec,
													 CastCityCelebrationResponse &response)
{
	response.Clear();
	auto &registry = tlsEcs.actorRegistry;
	if (!registry.valid(player))
	{
		return kEntityIsNull;
	}
	const uint64_t clientRequestId = request.client_request_id();
	const uint32_t itemId = request.item_config_id();
	const uint32_t bindGoldReward = player_appearance::CelebrationBindGoldReward(itemId);
	if (clientRequestId == 0 || bindGoldReward == 0)
	{
		return kInvalidParameter;
	}
	const auto *guid = registry.try_get<PlayerGuidComp>(player);
	const Guid playerId = guid != nullptr ? guid->value : kInvalidGuid;

	std::string fingerprint = ClientRequestFingerprint(request);
	ClientRequestResult first;
	switch (client_request_dedup::Check(
		player, clientRequestId, ClientRequestKind::kCastCityCelebration, fingerprint, first))
	{
	case ClientRequestVerdict::kReplay:
	{
		response.set_replayed(true);
		uint64_t sceneId = 0;
		uint32_t sceneCfg = 0;
		ResolvePlayerScene(player, sceneId, sceneCfg);
		if (const auto it = tlsSceneCelebrations.find(sceneId); it != tlsSceneCelebrations.end())
		{
			for (const auto &c : it->second)
			{
				if (c.celebrationId == first.cityCelebrationId)
				{
					FillCelebrationView(c, playerId, *response.mutable_celebration());
					break;
				}
			}
		}
		if (response.celebration().celebration_id() == 0)
		{
			response.mutable_celebration()->set_celebration_id(first.cityCelebrationId);
			response.mutable_celebration()->set_item_config_id(itemId);
			response.mutable_celebration()->set_bind_gold_reward(bindGoldReward);
		}
		return kSuccess;
	}
	case ClientRequestVerdict::kMismatch:
		return kInvalidParameter;
	case ClientRequestVerdict::kUnavailable:
		return kServiceUnavailable;
	default:
		break;
	}

	if (const uint32_t mutTip = CheckMutabilityTip(player); mutTip != kSuccess)
	{
		return mutTip;
	}
	uint64_t sceneId = 0;
	uint32_t sceneConfigId = 0;
	ResolvePlayerScene(player, sceneId, sceneConfigId);
	if (sceneId == 0 || !player_appearance::IsSafeCitySceneConfig(sceneConfigId))
	{
		return static_cast<uint32_t>(kCityCelebrationNotSafeCity);
	}

	auto &activeList = tlsSceneCelebrations[sceneId];
	PruneExpiredCelebrations(activeList, nowUnixSec);
	if (activeList.size() >= player_appearance::kCelebrationMaxActivePerScene)
	{
		return static_cast<uint32_t>(kCityCelebrationChannelFull);
	}

	auto *bags = registry.try_get<PlayerBagsComp>(player);
	if (bags == nullptr)
	{
		return static_cast<uint32_t>(kAppearanceUnavailable);
	}
	const ItemCountMap consumed{{itemId, 1u}};
	if (BagService::CheckRemovable(player, bags->bags[kInventory], consumed) != BagService::RemovalVerdict::kEnough)
	{
		return static_cast<uint32_t>(kCityCelebrationNoItem);
	}
	if (const uint32_t removeErr = BagService::RemoveItemsExact(
			player, bags->bags[kInventory], consumed, TX_SOCIAL_CELEBRATION_CAST, clientRequestId, "city_celebration");
		removeErr != kSuccess)
	{
		LOG_ERROR << "[PlayerAppearance] cast city celebration remove failed player_id=" << playerId
				  << " item_id=" << itemId << " err=" << removeErr;
		return static_cast<uint32_t>(kAppearanceUnavailable);
	}

	const auto *profile = registry.try_get<PlayerProfileComp>(player);
	ActiveCityCelebration created;
	created.celebrationId = tlsNextCelebrationId++;
	created.casterPlayerId = playerId;
	created.casterName = profile != nullptr ? profile->name() : "";
	created.itemConfigId = itemId;
	created.bindGoldReward = bindGoldReward;
	created.startedAtSec = nowUnixSec;
	created.expiresAtSec = nowUnixSec + player_appearance::kCelebrationDurationSec;
	created.sceneConfigId = sceneConfigId;
	activeList.push_back(created);

	ClientRequestResult recorded;
	recorded.cityCelebrationId = created.celebrationId;
	client_request_dedup::Remember(player, clientRequestId, ClientRequestKind::kCastCityCelebration,
								   std::move(fingerprint), recorded);
	RequestSave(player, "city_celebration_cast");

	LOG_INFO << "[PlayerAppearance] metric=city_celebration_cast player_id=" << playerId
			 << " scene_id=" << sceneId << " scene_cfg=" << sceneConfigId
			 << " item_id=" << itemId << " celebration_id=" << created.celebrationId;

	FillCelebrationView(created, playerId, *response.mutable_celebration());
	CityCelebrationNotify notify;
	FillCelebrationView(created, 0u, *notify.mutable_celebration());
	notify.set_active_count_in_scene(static_cast<uint32_t>(activeList.size()));
	BroadcastCityCelebration(player, sceneId, notify);
	return kSuccess;
}

uint32_t PlayerAppearanceSystem::ClaimCityCelebrationGift(entt::entity player,
														  const ClaimCityCelebrationGiftRequest &request,
														  uint64_t nowUnixSec,
														  ClaimCityCelebrationGiftResponse &response)
{
	response.Clear();
	auto &registry = tlsEcs.actorRegistry;
	if (!registry.valid(player))
	{
		return kEntityIsNull;
	}
	const uint64_t clientRequestId = request.client_request_id();
	const uint64_t targetCelebrationId = request.celebration_id();
	if (clientRequestId == 0 || targetCelebrationId == 0)
	{
		return kInvalidParameter;
	}
	const auto *guid = registry.try_get<PlayerGuidComp>(player);
	const Guid playerId = guid != nullptr ? guid->value : kInvalidGuid;

	std::string fingerprint = ClientRequestFingerprint(request);
	ClientRequestResult first;
	switch (client_request_dedup::Check(
		player, clientRequestId, ClientRequestKind::kClaimCityCelebrationGift, fingerprint, first))
	{
	case ClientRequestVerdict::kReplay:
	{
		const auto *profile = registry.try_get<PlayerProfileComp>(player);
		response.set_celebration_id(targetCelebrationId);
		response.set_granted_bind_gold(first.cityCelebrationBindGold);
		response.set_weekly_claimed_total(profile != nullptr ? profile->celebration_bind_gold_claimed() : first.cityCelebrationBindGold);
		response.set_weekly_cap(player_appearance::kCelebrationWeeklyBindGoldCap);
		response.set_replayed(true);
		return kSuccess;
	}
	case ClientRequestVerdict::kMismatch:
		return kInvalidParameter;
	case ClientRequestVerdict::kUnavailable:
		return kServiceUnavailable;
	default:
		break;
	}

	if (const uint32_t mutTip = CheckMutabilityTip(player); mutTip != kSuccess)
	{
		return mutTip;
	}
	auto *profile = registry.try_get<PlayerProfileComp>(player);
	if (profile == nullptr)
	{
		return static_cast<uint32_t>(kAppearanceUnavailable);
	}
	uint32_t level = 1u;
	if (const auto *levelComp = registry.try_get<LevelComp>(player); levelComp != nullptr)
	{
		level = playerlevel::CappedLevel(levelComp->level());
	}
	if (level < player_appearance::kCelebrationMinLevel)
	{
		return static_cast<uint32_t>(kCityCelebrationLevelTooLow);
	}

	uint64_t sceneId = 0;
	uint32_t sceneCfg = 0;
	ResolvePlayerScene(player, sceneId, sceneCfg);
	auto sceneIt = tlsSceneCelebrations.find(sceneId);
	if (sceneIt == tlsSceneCelebrations.end())
	{
		return static_cast<uint32_t>(kCityCelebrationNotFound);
	}
	PruneExpiredCelebrations(sceneIt->second, nowUnixSec);
	ActiveCityCelebration *found = nullptr;
	for (auto &c : sceneIt->second)
	{
		if (c.celebrationId == targetCelebrationId)
		{
			found = &c;
			break;
		}
	}
	if (found == nullptr)
	{
		return static_cast<uint32_t>(kCityCelebrationNotFound);
	}
	if (found->claimedPlayerIds.find(playerId) != found->claimedPlayerIds.end())
	{
		return static_cast<uint32_t>(kCityCelebrationAlreadyClaimed);
	}

	uint64_t weekStartMs = 0u;
	uint64_t nextWeekMs = 0u;
	uint32_t claimedThisWeek = profile->celebration_bind_gold_claimed();
	if (PlayerEquipmentMaterialRewardSystem::ResolveWeek(nowUnixSec * 1000ULL, weekStartMs, nextWeekMs) &&
		weekStartMs > profile->celebration_week_start_ms())
	{
		profile->set_celebration_week_start_ms(weekStartMs);
		profile->set_celebration_bind_gold_claimed(0u);
		claimedThisWeek = 0u;
	}
	if (claimedThisWeek >= player_appearance::kCelebrationWeeklyBindGoldCap)
	{
		return static_cast<uint32_t>(kCityCelebrationWeeklyCapReached);
	}
	const uint32_t remaining = player_appearance::kCelebrationWeeklyBindGoldCap - claimedThisWeek;
	const uint32_t grant = std::min(found->bindGoldReward, remaining);
	if (grant == 0)
	{
		return static_cast<uint32_t>(kCityCelebrationWeeklyCapReached);
	}

	const uint32_t addErr = CurrencySystem::AddCurrency(
		player, kCurrencyBindGold, static_cast<int64_t>(grant), TX_SOCIAL_CELEBRATION_CLAIM, clientRequestId);
	if (addErr != kSuccess)
	{
		LOG_ERROR << "[PlayerAppearance] claim city celebration bind_gold add failed player_id=" << playerId
				  << " celebration_id=" << targetCelebrationId << " err=" << addErr;
		return static_cast<uint32_t>(kAppearanceUnavailable);
	}
	found->claimedPlayerIds.insert(playerId);
	const uint32_t nextWeeklyTotal = claimedThisWeek + grant;
	profile->set_celebration_bind_gold_claimed(nextWeeklyTotal);

	ClientRequestResult recorded;
	recorded.cityCelebrationBindGold = grant;
	client_request_dedup::Remember(player, clientRequestId, ClientRequestKind::kClaimCityCelebrationGift,
								   std::move(fingerprint), recorded);
	RequestSave(player, "city_celebration_claimed");

	LOG_INFO << "[PlayerAppearance] metric=city_celebration_claimed player_id=" << playerId
			 << " celebration_id=" << targetCelebrationId << " granted_bind_gold=" << grant
			 << " weekly_total=" << nextWeeklyTotal;

	response.set_celebration_id(targetCelebrationId);
	response.set_granted_bind_gold(grant);
	response.set_weekly_claimed_total(nextWeeklyTotal);
	response.set_weekly_cap(player_appearance::kCelebrationWeeklyBindGoldCap);
	return kSuccess;
}

uint32_t PlayerAppearanceSystem::SendCosmeticGift(entt::entity player,
												  const SendCosmeticGiftRequest &request,
												  uint64_t nowUnixSec,
												  SendCosmeticGiftResponse &response)
{
	response.Clear();
	auto &registry = tlsEcs.actorRegistry;
	if (!registry.valid(player))
	{
		return kEntityIsNull;
	}
	const uint64_t clientRequestId = request.client_request_id();
	const auto *guid = registry.try_get<PlayerGuidComp>(player);
	const Guid playerId = guid != nullptr ? guid->value : kInvalidGuid;
	if (clientRequestId == 0 || request.target_player_id() == 0 || request.target_player_id() == playerId)
	{
		return kInvalidParameter;
	}

	std::string fingerprint = ClientRequestFingerprint(request);
	ClientRequestResult first;
	switch (client_request_dedup::Check(
		player, clientRequestId, ClientRequestKind::kSendCosmeticGift, fingerprint, first))
	{
	case ClientRequestVerdict::kReplay:
	{
		const auto *profile = registry.try_get<PlayerProfileComp>(player);
		response.set_gift_order_id(first.cosmeticGiftOrderId);
		response.set_spent_diamond(first.cosmeticGiftSpentDiamond);
		response.set_diamond_balance(CurrencySystem::GetBalance(player, kCurrencyDiamond));
		response.set_sent_this_week(profile != nullptr ? profile->cosmetic_gift_sent_count() : 0u);
		response.set_weekly_limit(player_appearance::kCosmeticGiftWeeklyLimit);
		response.set_replayed(true);
		return kSuccess;
	}
	case ClientRequestVerdict::kMismatch:
		return kInvalidParameter;
	case ClientRequestVerdict::kUnavailable:
		return kServiceUnavailable;
	default:
		break;
	}

	if (const uint32_t mutTip = CheckMutabilityTip(player); mutTip != kSuccess)
	{
		return mutTip;
	}
	auto *profile = registry.try_get<PlayerProfileComp>(player);
	if (profile == nullptr)
	{
		return static_cast<uint32_t>(kAppearanceUnavailable);
	}

	// 1. 白名单目标校验与权威实时灵石标价计算（绝不允许材料/银两/月卡/专属不可买断项）。
	uint64_t priceDiamond = 0ULL;
	uint32_t normalizedU32 = request.target_id_u32();
	std::string normalizedStr = request.target_id_str();
	switch (request.target_kind())
	{
	case COSMETIC_GIFT_TARGET_CHARACTER:
	{
		const CharacterAppearanceTable *found = nullptr;
		for (const auto &row : CharacterAppearanceTableManager::Instance().FindAll().data())
		{
			if (row.enabled() != 0 && row.appearance_id() == normalizedStr)
			{
				found = &row;
				break;
			}
		}
		if (found == nullptr || found->card_unlockable() == 0 || !player_appearance::AppearanceBitIndex(found->id()).has_value())
		{
			return static_cast<uint32_t>(kCosmeticGiftInvalidTarget);
		}
		normalizedU32 = found->id();
		priceDiamond = player_appearance::kCosmeticGiftCharacterDiamondPrice;
		break;
	}
	case COSMETIC_GIFT_TARGET_PET_COSMETIC:
	{
		const auto *row = PetCosmeticTableManager::Instance().FindByIdSilent(normalizedU32).first;
		if (row == nullptr || row->enabled() == 0 || row->card_item_id() == 0 || !player_appearance::PetCosmeticBitIndex(row->id()).has_value())
		{
			return static_cast<uint32_t>(kCosmeticGiftInvalidTarget);
		}
		normalizedStr = row->cosmetic_key();
		priceDiamond = player_appearance::kCosmeticGiftPetDiamondPrice;
		break;
	}
	case COSMETIC_GIFT_TARGET_SKILL_VFX:
	{
		const auto *row = SkillVfxCosmeticTableManager::Instance().FindByIdSilent(normalizedU32).first;
		if (row == nullptr || row->enabled() == 0 || row->card_item_id() == 0 || !player_appearance::SkillVfxBitIndex(row->id()).has_value())
		{
			return static_cast<uint32_t>(kCosmeticGiftInvalidTarget);
		}
		normalizedStr = row->vfx_key();
		priceDiamond = player_appearance::kCosmeticGiftSkillVfxDiamondPrice;
		break;
	}
	case COSMETIC_GIFT_TARGET_TRAVEL_PASS:
	{
		const auto *row = TravelPassSeasonTableManager::Instance().FindByIdSilent(normalizedU32).first;
		if (row == nullptr || row->enabled() == 0 || row->premium_currency_type() != kCurrencyDiamond || row->premium_price() == 0)
		{
			return static_cast<uint32_t>(kCosmeticGiftInvalidTarget);
		}
		normalizedStr = row->name();
		priceDiamond = row->premium_price();
		break;
	}
	case COSMETIC_GIFT_TARGET_SHOWCASE:
	{
		const auto *row = CosmeticShowcaseTableManager::Instance().FindByIdSilent(normalizedU32).first;
		if (row == nullptr || row->enabled() == 0 || row->card_item_id() == 0 || !player_appearance::ShowcaseCosmeticBitIndex(row->id()).has_value())
		{
			return static_cast<uint32_t>(kCosmeticGiftInvalidTarget);
		}
		normalizedStr = row->cosmetic_key();
		priceDiamond = player_appearance::kCosmeticGiftShowcaseDiamondPrice;
		break;
	}
	default:
		return static_cast<uint32_t>(kCosmeticGiftInvalidTarget);
	}

	if (request.expected_price_diamond() != priceDiamond)
	{
		return static_cast<uint32_t>(kCosmeticGiftPriceChanged);
	}

	// 2. 每周赠礼频控（UTC+8 周一 05:00 重置，抗时钟回拨，上限 5 笔）。
	uint64_t weekStartMs = 0u;
	uint64_t nextWeekMs = 0u;
	uint32_t sentThisWeek = profile->cosmetic_gift_sent_count();
	if (PlayerEquipmentMaterialRewardSystem::ResolveWeek(nowUnixSec * 1000ULL, weekStartMs, nextWeekMs) &&
		weekStartMs > profile->cosmetic_gift_week_start_ms())
	{
		profile->set_cosmetic_gift_week_start_ms(weekStartMs);
		profile->set_cosmetic_gift_sent_count(0u);
		sentThisWeek = 0u;
	}
	if (sentThisWeek >= player_appearance::kCosmeticGiftWeeklyLimit)
	{
		return static_cast<uint32_t>(kCosmeticGiftWeeklyLimitReached);
	}

	// 3. 7 天双向好友 + 无拉黑 + 受赠方未拥有校验（未配置依赖时 fail-closed 拒回，绝不盲扣）。
	if (!tlsTestHooks.giftSocialCheck || !tlsTestHooks.giftCreditDispatch)
	{
		return static_cast<uint32_t>(kCosmeticGiftServiceUnavailable);
	}
	// 灵石已扣、还没被受赠方收件箱收下的赠礼太多：先不收新单，等在途的投出去（收件箱不通时不再越扣越多）。
	if (profile->cosmetic_gift_pending_deliveries_size() >= player_appearance::kCosmeticGiftMaxPendingDeliveries)
	{
		LOG_WARN << "[PlayerAppearance] metric=cosmetic_gift_outbox_full sender_id=" << playerId
				 << " pending=" << profile->cosmetic_gift_pending_deliveries_size()
				 << " limit=" << player_appearance::kCosmeticGiftMaxPendingDeliveries;
		return static_cast<uint32_t>(kCosmeticGiftServiceUnavailable);
	}
	const auto verdict = tlsTestHooks.giftSocialCheck(
		playerId, request.target_player_id(), static_cast<uint32_t>(request.target_kind()), normalizedU32, normalizedStr);
	if (!verdict.available)
	{
		return static_cast<uint32_t>(kCosmeticGiftServiceUnavailable);
	}
	if (verdict.hasBlock || !verdict.friendsFor7Days)
	{
		return static_cast<uint32_t>(kCosmeticGiftNotFriend7Days);
	}
	if (verdict.targetAlreadyOwned)
	{
		return static_cast<uint32_t>(kCosmeticGiftTargetAlreadyOwned);
	}

	// 4. 仅扣真实充值灵石（严禁使用绑定灵石）。
	if (!CurrencySystem::CanAfford(player, kCurrencyDiamond, static_cast<int64_t>(priceDiamond)))
	{
		return static_cast<uint32_t>(kCosmeticGiftCurrencyNotEnough);
	}

	// 5. 礼单号：发号器永久 ID，重启、换节点都不重复。取不到就在任何改动之前拒绝，没有回退号源。
	uint64_t giftOrderId = 0;
	if (!AllocateGiftOrderId(giftOrderId))
	{
		LOG_WARN << "[PlayerAppearance] metric=cosmetic_gift_order_id_shortage sender_id=" << playerId
				 << " (no txlog id available for the gift order; nothing was deducted)";
		return static_cast<uint32_t>(kCosmeticGiftServiceUnavailable);
	}

	// 6. 扣灵石、写待投递记录、周计数加一、记请求账本：同一帧改完，随同一次存盘提交。这里不往外发任何东西 ——
	//    存盘提交之后 OnSaveCommitted 才向受赠方的收件箱投入账消息（设计 §2.3 第 2 条）。先投后落盘的话，
	//    进程在两者之间退出，受赠方到账而送礼方的灵石回到扣之前，等于白送。
	const uint32_t deductErr = CurrencySystem::DeductCurrency(
		player, kCurrencyDiamond, static_cast<int64_t>(priceDiamond), TX_COSMETIC_GIFT_SEND, clientRequestId);
	if (deductErr != kSuccess)
	{
		return deductErr == kAssetCurrencyInsufficient
				   ? static_cast<uint32_t>(kCosmeticGiftCurrencyNotEnough)
				   : static_cast<uint32_t>(kCosmeticGiftServiceUnavailable);
	}
	// 入账消息每次重投都由这条记录逐字段重建：标的、金额、送礼方名字、签发时刻都按这一刻定死。
	CosmeticGiftPendingDelivery &pendingDelivery = *profile->add_cosmetic_gift_pending_deliveries();
	pendingDelivery.set_gift_order_id(giftOrderId);
	pendingDelivery.set_target_player_id(request.target_player_id());
	pendingDelivery.set_target_kind(static_cast<uint32_t>(request.target_kind()));
	pendingDelivery.set_target_id_u32(normalizedU32);
	pendingDelivery.set_target_id_str(normalizedStr);
	pendingDelivery.set_paid_diamond(priceDiamond);
	pendingDelivery.set_sender_name(profile->name());
	pendingDelivery.set_issued_at_ms(nowUnixSec * 1000ULL);

	const uint32_t nextSent = sentThisWeek + 1u;
	profile->set_cosmetic_gift_sent_count(nextSent);
	ClientRequestResult recorded;
	recorded.cosmeticGiftOrderId = giftOrderId;
	recorded.cosmeticGiftSpentDiamond = priceDiamond;
	client_request_dedup::Remember(player, clientRequestId, ClientRequestKind::kSendCosmeticGift,
								   std::move(fingerprint), recorded);
	RequestSave(player, "cosmetic_gift_sent");

	LOG_INFO << "[PlayerAppearance] metric=cosmetic_gift_sent sender_id=" << playerId
			 << " target_id=" << request.target_player_id()
			 << " gift_id=" << giftOrderId << " target_kind=" << static_cast<uint32_t>(request.target_kind())
			 << " spent_diamond=" << priceDiamond << " (pending delivery; dispatched after the save commits)";

	response.set_gift_order_id(giftOrderId);
	response.set_spent_diamond(priceDiamond);
	response.set_diamond_balance(CurrencySystem::GetBalance(player, kCurrencyDiamond));
	response.set_sent_this_week(nextSent);
	response.set_weekly_limit(player_appearance::kCosmeticGiftWeeklyLimit);
	return kSuccess;
}

PlayerInboxExecResult PlayerAppearanceSystem::ApplyCosmeticGiftCredit(entt::entity player, const std::string &payload)
{
	player_inbox::CosmeticGiftCreditPayload decoded;
	if (!decoded.ParseFromString(payload) || decoded.gift_id() == 0 || decoded.sender_player_id() == 0 ||
		decoded.target_kind() < 1u || decoded.target_kind() > 5u ||
		decoded.paid_diamond() > static_cast<uint64_t>(std::numeric_limits<int64_t>::max()))
	{
		return PlayerInboxExecResult{PlayerInboxExecKind::kRejected, static_cast<uint32_t>(kPlayerInboxPayloadInvalid)};
	}
	auto &registry = tlsEcs.actorRegistry;
	auto *profile = registry.valid(player) ? registry.try_get<PlayerProfileComp>(player) : nullptr;
	if (profile == nullptr)
	{
		return PlayerInboxExecResult{PlayerInboxExecKind::kDefer, 0u};
	}
	const Guid recipientPlayerId = tlsEcs.GetPlayerId(player);

	// 下面两道闸都排在任何改动之前(执行器契约:回 kDefer 时不能留下半截改动)。
	// 1. 不可改是会自己消失的状态。各授予函数遇到它会回提示码,不先拦下就会被当成「授予被拒」记成终局、还给送礼方退回,
	//    而这名玩家解冻之后本来收得下这份礼。调用方已过可改闸,这里再判一次,让这条结论不依赖调用方。
	if (CheckMutabilityTip(player) != kSuccess)
	{
		return PlayerInboxExecResult{PlayerInboxExecKind::kDefer, 0u};
	}
	// 2. 这一条如果落不到受赠方身上(已拥有、授予被拒)就要记一条待退回;待退回已满就没处记,先停在这一条。
	//    满只可能是送礼方们的收件箱长时间投不进,待退回一条条投出去之后自然腾出位置。
	const bool carriesPayment = decoded.paid_diamond() > 0;
	if (carriesPayment && FindPendingGiftRefundIndex(*profile, decoded.gift_id()) < 0 &&
		profile->cosmetic_gift_pending_refunds_size() >= player_appearance::kCosmeticGiftMaxPendingRefunds)
	{
		LOG_WARN << "[PlayerAppearance] metric=cosmetic_gift_refund_outbox_full recipient_id=" << recipientPlayerId
				 << " gift_id=" << decoded.gift_id()
				 << " pending_refunds=" << profile->cosmetic_gift_pending_refunds_size()
				 << " (gift credit deferred until a pending refund is delivered)";
		return PlayerInboxExecResult{PlayerInboxExecKind::kDefer, 0u};
	}

	const uint64_t nowSec = TimeSystem::NowSecondsUTC();
	bool alreadyOwned = false;
	uint32_t err = kSuccess;
	switch (decoded.target_kind())
	{
	case COSMETIC_GIFT_TARGET_CHARACTER:
		err = GrantAppearance(player, decoded.target_id_str(), nowSec, &alreadyOwned);
		break;
	case COSMETIC_GIFT_TARGET_PET_COSMETIC:
		err = GrantPetCosmetic(player, decoded.target_id_u32(), nowSec, &alreadyOwned);
		break;
	case COSMETIC_GIFT_TARGET_SKILL_VFX:
		err = GrantSkillVfx(player, decoded.target_id_u32(), nowSec, &alreadyOwned);
		break;
	case COSMETIC_GIFT_TARGET_TRAVEL_PASS:
		err = PlayerTravelPassSystem::GrantPremiumFromGift(player, decoded.target_id_u32(), nowSec * 1000ULL, &alreadyOwned);
		break;
	case COSMETIC_GIFT_TARGET_SHOWCASE:
		err = GrantShowcaseCosmetic(player, decoded.target_id_u32(), nowSec, &alreadyOwned);
		break;
	default:
		// 上面的取值范围校验已经拦住;将来加了新标的种类却漏了这里时,按授予被拒退回,不让这份礼凭空消失。
		err = static_cast<uint32_t>(kCosmeticGiftInvalidTarget);
		break;
	}

	// 这份礼落不到受赠方身上(已经拥有,或确定授予不了):把送礼方付出的灵石记成一条待退回。
	// 记录和调用方记的收件箱结局在同一帧里,随同一次存盘提交;提交之后才向送礼方投退回(AdoptCommittedGiftRecords),
	// 收件箱也是那之后才确认这条赠礼,所以「退回记录落盘之前不确认」不靠这里自觉。这里不投、不压存盘(执行器契约)。
	// 授予函数的失败分支都排在各自的改动之前,走到这里没有半截授予。
	const bool grantRejected = err != kSuccess;
	if ((alreadyOwned || grantRejected) && carriesPayment &&
		FindPendingGiftRefundIndex(*profile, decoded.gift_id()) < 0)
	{
		CosmeticGiftPendingRefund &pendingRefund = *profile->add_cosmetic_gift_pending_refunds();
		pendingRefund.set_gift_order_id(decoded.gift_id());
		pendingRefund.set_sender_player_id(decoded.sender_player_id());
		pendingRefund.set_refund_diamond(decoded.paid_diamond());
		pendingRefund.set_issued_at_ms(TimeSystem::NowMillisecondsUTC());
		pendingRefund.set_reason(grantRejected ? COSMETIC_GIFT_REFUND_REASON_RECIPIENT_GRANT_REJECTED
											   : COSMETIC_GIFT_REFUND_REASON_RECIPIENT_ALREADY_OWNED);
		LOG_INFO << "[PlayerAppearance] metric=cosmetic_gift_refund_recorded recipient_id=" << recipientPlayerId
				 << " sender_id=" << decoded.sender_player_id() << " gift_id=" << decoded.gift_id()
				 << " refund_diamond=" << decoded.paid_diamond()
				 << " reason=" << GiftRefundReasonText(pendingRefund.reason()) << " grant_err=" << err
				 << " (pending refund; dispatched after the save commits)";
	}
	if (grantRejected)
	{
		return PlayerInboxExecResult{PlayerInboxExecKind::kRejected, err};
	}
	return PlayerInboxExecResult{PlayerInboxExecKind::kApplied, 0u};
}

PlayerInboxExecResult PlayerAppearanceSystem::ApplyCosmeticGiftRefund(entt::entity player, const std::string &payload)
{
	player_inbox::CosmeticGiftRefundPayload decoded;
	if (!decoded.ParseFromString(payload) || decoded.gift_id() == 0 || decoded.refund_diamond() == 0 ||
		decoded.refund_diamond() > static_cast<uint64_t>(std::numeric_limits<int64_t>::max()))
	{
		return PlayerInboxExecResult{PlayerInboxExecKind::kRejected, static_cast<uint32_t>(kPlayerInboxPayloadInvalid)};
	}
	if (!tlsEcs.actorRegistry.valid(player))
	{
		return PlayerInboxExecResult{PlayerInboxExecKind::kDefer, 0u};
	}
	// 退回的是这名玩家自己付出去的灵石,不算新增获得,获取封禁不挡(GainBlockService::CountsAsGain)。
	// AddCurrency 的失败分支都在动账之前,回 kDefer 时没有半截改动。
	const uint32_t addErr = CurrencySystem::AddCurrency(
		player, kCurrencyDiamond, static_cast<int64_t>(decoded.refund_diamond()),
		TX_COSMETIC_GIFT_REFUND, decoded.gift_id());
	if (addErr == static_cast<uint32_t>(kAssetFrozen))
	{
		// 冻结(归属交接在途)会自己消失:记成终局拒绝的话,对方的待退回已经删掉,这笔灵石就再也回不来了。
		return PlayerInboxExecResult{PlayerInboxExecKind::kDefer, addErr};
	}
	if (addErr != kSuccess)
	{
		// 剩下的只有坏数据(货币组件缺失、余额溢出):确定性拒绝,留一行 ERROR 给人工核对这张礼单。
		LOG_ERROR << "[PlayerAppearance] metric=cosmetic_gift_refund_rejected player_id=" << tlsEcs.GetPlayerId(player)
				  << " gift_id=" << decoded.gift_id() << " refund_diamond=" << decoded.refund_diamond()
				  << " err=" << addErr;
		return PlayerInboxExecResult{PlayerInboxExecKind::kRejected, addErr};
	}
	LOG_INFO << "[PlayerAppearance] metric=cosmetic_gift_refund_applied player_id=" << tlsEcs.GetPlayerId(player)
			 << " gift_id=" << decoded.gift_id() << " refund_diamond=" << decoded.refund_diamond();
	return PlayerInboxExecResult{PlayerInboxExecKind::kApplied, 0u};
}

PlayerInboxExecResult PlayerAppearanceSystem::ApplyCosmeticGiftRevoke(entt::entity player, const std::string &payload)
{
	player_inbox::CosmeticGiftRevokePayload decoded;
	if (!decoded.ParseFromString(payload) || decoded.gift_id() == 0 ||
		decoded.target_kind() < 1u || decoded.target_kind() > 5u)
	{
		return PlayerInboxExecResult{PlayerInboxExecKind::kRejected, static_cast<uint32_t>(kPlayerInboxPayloadInvalid)};
	}
	if (!tlsEcs.actorRegistry.valid(player))
	{
		return PlayerInboxExecResult{PlayerInboxExecKind::kDefer, 0u};
	}
	auto *profile = tlsEcs.actorRegistry.try_get<PlayerProfileComp>(player);
	if (profile == nullptr)
	{
		return PlayerInboxExecResult{PlayerInboxExecKind::kDefer, 0u};
	}
	const Guid playerId = tlsEcs.GetPlayerId(player);
	const uint64_t nowSec = TimeSystem::NowSecondsUTC();
	// 标的在本版本配置里找不到拥有位(主键不认识、没有位图下标)时什么都清不了。这种情况按确定性拒绝记账并报 ERROR,
	// 不能记成「已应用」:那等于告诉撤回方东西已经收回。各 Clear*Owned 找不到位时不改任何东西,拒绝时没有半截改动。
	// 位认识而本来就没置上(重复撤回、从没到账)是幂等的空操作,照常算已应用。
	bool targetResolved = true;
	switch (decoded.target_kind())
	{
	case COSMETIC_GIFT_TARGET_CHARACTER:
	{
		uint32_t cfgId = decoded.target_id_u32();
		if (cfgId == 0 && !decoded.target_id_str().empty())
		{
			for (const auto &row : CharacterAppearanceTableManager::Instance().FindAll().data())
			{
				if (row.appearance_id() == decoded.target_id_str())
				{
					cfgId = row.id();
					break;
				}
			}
		}
		if (cfgId == 0 || !player_appearance::ClearOwned(*profile->mutable_appearance_owned_bits(), cfgId))
		{
			targetResolved = false;
			break;
		}
		if (!decoded.target_id_str().empty() && profile->appearance_id() == decoded.target_id_str())
		{
			// 若当前正穿戴被撤单回收的形象，回落至首个仍拥有的角色形象。
			bool fellBackToOwnedAppearance = false;
			for (const auto &row : CharacterAppearanceTableManager::Instance().FindAll().data())
			{
				if (row.enabled() != 0 && row.appearance_id() != decoded.target_id_str() &&
					player_appearance::IsBitMarked(profile->appearance_owned_bits(), row.id()))
				{
					profile->set_appearance_id(row.appearance_id());
					fellBackToOwnedAppearance = true;
					break;
				}
			}
			if (!fellBackToOwnedAppearance)
			{
				// 拥有位已清,但没有别的已拥有形象可换:人还穿着它,而当前永久形象一律视为已拥有
				// (player_appearance::IsOwned 的旧角色兼容),这次撤回实际上没有收回。留 ERROR 给人工处理。
				LOG_ERROR << "[PlayerAppearance] metric=cosmetic_gift_revoke_no_fallback_appearance player_id=" << playerId
						  << " gift_id=" << decoded.gift_id() << " appearance_id=" << decoded.target_id_str()
						  << " (owned bit cleared, but the player still wears it: no other owned appearance to fall back to)";
			}
		}
		break;
	}
	case COSMETIC_GIFT_TARGET_PET_COSMETIC:
		// 宠物身上记着的幻化编号不用清:读的时候按拥有位判,没有拥有位就按原形显示(ResolvePetCosmeticVisual)。
		targetResolved =
			player_appearance::ClearPetCosmeticOwned(*profile->mutable_pet_cosmetic_owned_bits(), decoded.target_id_u32());
		break;
	case COSMETIC_GIFT_TARGET_SKILL_VFX:
		if (!player_appearance::ClearSkillVfxOwned(*profile->mutable_skill_vfx_owned_bits(), decoded.target_id_u32()))
		{
			targetResolved = false;
			break;
		}
		for (auto it = profile->mutable_equipped_skill_vfx()->begin(); it != profile->mutable_equipped_skill_vfx()->end();)
		{
			if (it->second == decoded.target_id_u32())
			{
				it = profile->mutable_equipped_skill_vfx()->erase(it);
			}
			else
			{
				++it;
			}
		}
		break;
	case COSMETIC_GIFT_TARGET_TRAVEL_PASS:
		if (decoded.target_id_u32() == 0)
		{
			targetResolved = false;
			break;
		}
		// 期次号非 0、实体有效时,它只在缺手记持久组件时回 false,而且那时什么都没改:按执行器契约暂缓,不记账。
		// 期次没有进度、或典藏本来就没解锁,它回 true(幂等的空操作)。
		if (!PlayerTravelPassSystem::RevokePremiumFromChargeback(player, decoded.target_id_u32(), nowSec * 1000ULL))
		{
			LOG_ERROR << "[PlayerAppearance] metric=cosmetic_gift_revoke_deferred player_id=" << playerId
					  << " gift_id=" << decoded.gift_id() << " pass_id=" << decoded.target_id_u32()
					  << " (travel pass component missing; nothing was changed)";
			return PlayerInboxExecResult{PlayerInboxExecKind::kDefer, 0u};
		}
		break;
	case COSMETIC_GIFT_TARGET_SHOWCASE:
		if (!player_appearance::ClearShowcaseCosmeticOwned(*profile->mutable_showcase_cosmetic_owned_bits(),
														   decoded.target_id_u32()))
		{
			targetResolved = false;
			break;
		}
		for (auto it = profile->mutable_equipped_showcase_cosmetics()->begin();
			 it != profile->mutable_equipped_showcase_cosmetics()->end();)
		{
			if (it->second == decoded.target_id_u32())
			{
				it = profile->mutable_equipped_showcase_cosmetics()->erase(it);
			}
			else
			{
				++it;
			}
		}
		break;
	default:
		// 上面的取值范围校验已经拦住;将来加了新标的种类却漏了这里时,按找不到标的拒绝,不谎报已应用。
		targetResolved = false;
		break;
	}
	if (!targetResolved)
	{
		LOG_ERROR << "[PlayerAppearance] metric=cosmetic_gift_revoke_target_unknown player_id=" << playerId
				  << " gift_id=" << decoded.gift_id() << " target_kind=" << decoded.target_kind()
				  << " target_id_u32=" << decoded.target_id_u32() << " target_id_str=" << decoded.target_id_str()
				  << " (no owned bit for this target in the current config; nothing was revoked)";
		return PlayerInboxExecResult{PlayerInboxExecKind::kRejected, static_cast<uint32_t>(kCosmeticGiftInvalidTarget)};
	}
	LOG_WARN << "[PlayerAppearance] metric=cosmetic_gift_revoked player_id=" << playerId
			 << " gift_id=" << decoded.gift_id() << " target_kind=" << decoded.target_kind()
			 << " target_id_u32=" << decoded.target_id_u32();
	AppearanceStateNotify notify;
	FillInfo(player, nowSec, *notify.mutable_info());
	PushStateNotify(player, notify);
	return PlayerInboxExecResult{PlayerInboxExecKind::kApplied, 0u};
}
