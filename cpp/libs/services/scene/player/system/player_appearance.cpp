#include "player_appearance.h"

#include <algorithm>
#include <cstdlib>
#include <limits>
#include <unordered_map>
#include <unordered_set>
#include <utility>
#include <vector>

#include "muduo/base/Logging.h"

#include "actor/actor_net_id.h"
#include "core/network/grpc_client_call.h"
#include "core/security/service_call_auth.h"
#include "engine/core/time/system/time.h"
#include "engine/core/type_define/player_guid_comp.h"
#include "grpc_client/data_service/data_service_grpc_client.h"
#include "localization/server_text_ids.h"
#include "modules/bag/bag_service.h"
#include "modules/bag/comp/player_bags_comp.h"
#include "modules/currency/constants/currency.h"
#include "modules/currency/system/currency_system.h"
#include "modules/id_segment/guid_segment_registry.h"
#include "modules/scene/comp/scene_comp.h"
#include "network/client_message_sender.h"
#include "network/node_utils.h"
#include "player/system/afk_pass.h"
#include "player/system/afk_pass_rules.h"
#include "player/system/appearance_rules.h"
#include "player/system/client_request_ledger.h"
#include "player/system/cosmetic_gift_remote.h"
#include "player/system/player_equipment_material_reward.h"
#include "player/system/player_level_rules.h"
#include "player/system/player_lifecycle.h"
#include "player/system/player_mail_outbox.h"
#include "player/system/player_mutability.h"
#include "player/system/player_travel_pass.h"
#include "player/system/spirit_shop_rules.h"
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
#include "table/proto/tip/appearance_error_tip.pb.h"
#include "table/proto/tip/asset_error_tip.pb.h"
#include "table/proto/tip/common_error_tip.pb.h"
#include "table/proto/tip/pet_error_tip.pb.h"
#include "table/proto/tip/player_inbox_error_tip.pb.h"
#include "thread_context/ecs_context.h"
#include "thread_context/node_context_manager.h"
#include <node_config_manager.h>

namespace
{
	constexpr const char *kSecretEnv = "MMORPG_ACCOUNT_DIRECTORY_SECRET_SCENE";

	// 本区开不开放好友赠礼(game_config.yaml 的 cosmetic_gift.send_enabled,K8s 按区渲染,缺省关)。
	bool IsCosmeticGiftSendEnabledInZone()
	{
		return tlsNodeConfigManager.GetGameConfig().cosmetic_gift().send_enabled();
	}

	// 一名玩家待做的目录外观同步。同步是幂等的投影刷新(data_service 只写权威已提交值,见 RequestDirectorySync),
	// 所以只记最新的一个目标,旧目标没有补发的意义。
	struct DirectorySyncState
	{
		std::string targetAppearanceId;
		bool rpcInFlight{false};
		// 为真:目标来自一次永久外观变更的提交,或 data_service 回了 Aborted(它可能已写下一个没复核上的值,要求重放);
		// 瞬时失败退避重试到 data_service 确认为止,实体销毁也不丢。
		// 为假:载入时的对账,只发一次,不成就结清(下次载入再对)。一旦为真就保持到条目结清。
		// 确定性失败(OnDirectorySyncRejected)两种都不重试。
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
		uint32_t blessingTemplateId{1};
		uint32_t celebrationKind{1};
		uint32_t fortunePoints{0};
		uint32_t visualBuffId{1};
		uint64_t visualBuffDurationSec{900ULL};
		uint64_t startedAtSec{0};
		uint64_t expiresAtSec{0};
		uint32_t sceneConfigId{0};
		std::unordered_set<Guid> claimedPlayerIds;
	};

	// 送礼方发件箱里一条待投递记录的运行期投递状态。记录本身在存档里,见下文「好友赠礼发件箱」一段。
	struct GiftDispatchState
	{
		// 登记时已经落盘的签发时刻。存档现值与它不同 = 现值还没落盘:不投,等提交回调重新登记。
		uint64_t committedIssuedAtMs{0};
		bool inFlight{false};
		// 在途那一次投递的编号。结局回调带着它回来,对不上(超时之后已经重投过)就不作数。
		uint64_t inFlightToken{0};
		uint64_t inFlightSinceMs{0};
		uint32_t retryAttempts{0};
		uint64_t nextRetryAtMs{0}; // 0 = 没有排重投
	};

	using GiftDispatchStates = std::unordered_map<uint64_t, GiftDispatchState>; // 礼单号 -> 投递状态

	// 运行期在途试用表(playerId -> trialExpiresAtSec):表空时 Tick O(1) 返回。
	thread_local std::unordered_map<Guid, uint64_t> tlsActiveTrials;
	// 运行期目录永久外观同步表:只有待发 / 在途的同步才有条目,data_service 确认、确定性拒绝(或载入对账的那一次发完)就删。
	// 条目不随玩家实体销毁而删(OnPlayerDestroyed):下线、换节点之后照样重试到确认。按玩家去重,条目数上限是进程生命周期内
	// 「在本节点改过永久外观、而 data_service 还没确认」的不同玩家数;改外观是低频操作,平时接近 0。data_service 长时间不通时
	// 它随这段时间里改过外观的人数线性上涨,每条每 30 秒(退避封顶)一次 RPC,重试日志按条目节流(ShouldLogDirectorySyncRetry)。
	thread_local std::unordered_map<Guid, DirectorySyncState> tlsDirectorySyncs;
	// 运行期主城全城同乐演出表(sceneId -> 活跃演出列表，每分线硬上限 5 场，纯内存不落库)。
	thread_local std::unordered_map<uint64_t, std::vector<ActiveCityCelebration>> tlsSceneCelebrations;
	thread_local uint64_t tlsNextCelebrationId = 1ULL;
	// 运行期好友赠礼发件箱表(送礼方 playerId -> 他已落盘、还没有结局的待投递记录的投递状态)。只有实体在本节点的玩家才有条目,
	// 实体销毁即删(OnPlayerDestroyed):落结局要改存档,人不在本节点就落不了;记录在存档里,下次载入重新登记、重投。
	// 表空时 Tick O(1) 返回。
	thread_local std::unordered_map<Guid, GiftDispatchStates> tlsGiftOutboxes;
	// 在途投递的编号,只用来把结局回调和它那一次投递对上;进程内唯一即可,不落盘、不出进程(礼单号另由发号器发)。
	thread_local uint64_t tlsNextGiftDispatchToken = 1ULL;
	// 送礼方一次在途的赠礼社交校验(SendCosmeticGift 第 1 段发出、OnGiftSocialCheckDone 收回)。此时什么都没扣。
	struct GiftSocialCheckState
	{
		uint64_t token{0}; // 校验回调带着它回来,对不上(实体销毁之后重进、已被取代)就不作数
		SendCosmeticGiftRequest request;
		std::string fingerprint;
		// 请求到达的时刻。落账(签发时刻、周窗口)按它算:校验在途最多一个 friend 调用期限,差这几秒对签发窗与周窗口都无害。
		uint64_t requestedAtSec{0};
	};
	// 运行期在途社交校验表(送礼方 playerId -> 那一次校验)。一名玩家同时最多一次;实体销毁即删(OnPlayerDestroyed),
	// 迟到的回调查不到条目自动作废,客户端拿同一个请求号重发再校验一次。不落盘:还没扣任何东西。
	thread_local std::unordered_map<Guid, GiftSocialCheckState> tlsGiftSocialChecks;
	thread_local uint64_t tlsNextGiftSocialCheckToken = 1ULL;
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
		out.set_bind_gold_reward(0u);
		out.set_started_at_sec(c.startedAtSec);
		out.set_expires_at_sec(c.expiresAtSec);
		out.set_scene_config_id(c.sceneConfigId);
		out.set_claimed_by_me(c.claimedPlayerIds.find(viewerId) != c.claimedPlayerIds.end());
		out.set_blessing_template_id(c.blessingTemplateId);
		out.set_celebration_kind(c.celebrationKind);
		out.set_cheer_count(static_cast<uint32_t>(c.claimedPlayerIds.size()));
		out.set_fortune_points_awarded(c.fortunePoints);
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

	// 能发的 data_service 节点里取第一个(SendableGrpcNodes:有 READY 只挑 READY,没有再挑 IDLE / CONNECTING)。
	// 不只认 READY:data_service 换连接(MaxConnectionAge 约 15 分钟)后通道回 IDLE,只认 READY 会让那一刻的同步白白没发、
	// 多等一轮退避;IDLE / CONNECTING 上的调用排在通道上连上即发。
	entt::entity PickDataServiceNode()
	{
		const auto sendable = SendableGrpcNodes(tlsNodeContextManager.GetRegistry(common::base::DataServiceNodeService));
		return sendable.empty() ? entt::null : sendable.front();
	}

	// 一次目录同步的发送结果。kSent 之后 done 在 scene loop 线程恰好调用一次(不在本次调用栈内);其余没发出去,done 不会被调用。
	enum class DirectorySyncSend : uint8_t
	{
		kSent,
		kNoSendableNode, // 没有能发的 data_service(注册表里没有,或通道全在 TRANSIENT_FAILURE):多是短暂不可达,按瞬时失败处理
		kCannotSign,     // 签不了名(没配或配错 MMORPG_ACCOUNT_DIRECTORY_SECRET_SCENE):不重启不会变好,按确定性失败处理
	};

	DirectorySyncSend SendUpdateRoleAppearanceRpc(data_service::UpdateRoleAppearanceRequest &request,
												  uint64_t nowMs,
												  PlayerAppearanceSystem::DirectorySyncDone done)
	{
		if (tlsTestHooks.directorySync)
		{
			return tlsTestHooks.directorySync(request, std::move(done)) ? DirectorySyncSend::kSent : DirectorySyncSend::kNoSendableNode;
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
			return DirectorySyncSend::kCannotSign;
		}
		const entt::entity node = PickDataServiceNode();
		if (node == entt::null)
		{
			return DirectorySyncSend::kNoSendableNode;
		}
		// DirectorySyncDone 与生成客户端的 GrpcDone<UpdateRoleAppearanceResponse> 同型,直接交出去。
		data_service::SendDataServiceUpdateRoleAppearance(
			tlsNodeContextManager.GetRegistry(common::base::DataServiceNodeService), node, request, std::move(done));
		return DirectorySyncSend::kSent;
	}

	// data_service 确定性地拒了这次同步,重试同一个请求不会变好:
	//   InvalidArgument:请求不合法(player_id 为 0、外观 id 为空或超长);
	//   PermissionDenied:调用证明验不过 —— scene 与 data_service 的 MMORPG_ACCOUNT_DIRECTORY_SECRET_SCENE 不一致。
	// 其余失败按瞬时处理:不可达、超时、Unavailable(依赖故障)、Aborted(要求重放)、Unimplemented(滚动升级时对端还是旧版)。
	// 角色不在目录里(已删除、已清除)data_service 回成功(没写),不是失败。
	constexpr bool IsDirectorySyncRejected(uint32_t grpcStatusCode)
	{
		return grpcStatusCode == kGrpcStatusInvalidArgument || grpcStatusCode == kGrpcStatusPermissionDenied;
	}

	// 退避重试的日志节流:每个条目第 1 次与此后每 20 次打一行(退避封顶 30 秒时约 10 分钟一行)。
	// data_service 长时间不通时,不节流的话日志量随待同步人数线性上涨。
	constexpr uint32_t kDirectorySyncRetryLogEvery = 20;
	constexpr bool ShouldLogDirectorySyncRetry(uint32_t attempt)
	{
		return attempt == 1 || attempt % kDirectorySyncRetryLogEvery == 0;
	}

	void DispatchDirectorySync(Guid playerId, uint64_t nowMs);

	// 一次同步瞬时失败(没发出去 / 调用失败)。按 id 重新查表:调用方手里的迭代器可能已被同步回调(单测的传输钩子)改过。
	// replayRequested:data_service 回了 Aborted —— 它可能已经把目录写成一个没复核上的值,要求重放。存档新值那一次提交的触发
	// 可能早已被确认,没人会再来改,所以载入对账的条目也升级为重试到确认。
	// 变更提交的同步(以及升级过的条目)退避重试;载入对账只发这一次,条目就此结清。reason 只进日志(英文)。
	void OnDirectorySyncAttemptFailed(Guid playerId, const std::string &sentAppearance, std::string_view reason,
									  bool replayRequested, uint64_t nowMs)
	{
		auto it = tlsDirectorySyncs.find(playerId);
		if (it == tlsDirectorySyncs.end())
		{
			return;
		}
		auto &sync = it->second;
		sync.rpcInFlight = false;
		sync.retryUntilAcked = sync.retryUntilAcked || replayRequested;
		if (!sync.retryUntilAcked)
		{
			tlsDirectorySyncs.erase(it);
			LOG_INFO << "[PlayerAppearance] metric=directory_appearance_reconcile_unconfirmed player_id=" << playerId
					 << " appearance_id=" << sentAppearance << " reason=" << std::string(reason)
					 << " (not retried; the next load reconciles again)";
			return;
		}
		++sync.retryAttempts;
		sync.nextRetryAtMs = nowMs + player_appearance::DirectorySyncRetryDelayMs(sync.retryAttempts);
		if (ShouldLogDirectorySyncRetry(sync.retryAttempts))
		{
			LOG_WARN << "[PlayerAppearance] metric=directory_appearance_sync_retry player_id=" << playerId
					 << " appearance_id=" << sentAppearance << " attempts=" << sync.retryAttempts << " reason=" << std::string(reason);
		}
	}

	// 一次同步确定性失败(IsDirectorySyncRejected,或 scene 签不了名):重试同一个目标不会变好,打 ERROR。
	// 在途期间目标已经换了(又提交了一次永久外观)就改发新目标,否则条目结清。目录副本由这名玩家下一次载入的对账、
	// login 的对账改正;密钥或数据不一致要人处理。按 id 重新查表,理由同上。
	void OnDirectorySyncRejected(Guid playerId, const std::string &sentAppearance, std::string_view reason, uint64_t nowMs)
	{
		auto it = tlsDirectorySyncs.find(playerId);
		if (it == tlsDirectorySyncs.end())
		{
			return;
		}
		it->second.rpcInFlight = false;
		LOG_ERROR << "[PlayerAppearance] metric=directory_appearance_sync_abandoned player_id=" << playerId
				  << " appearance_id=" << sentAppearance << " reason=" << std::string(reason)
				  << " (not retried; the next load reconciles the directory)";
		if (it->second.targetAppearanceId != sentAppearance)
		{
			it->second.retryAttempts = 0;
			it->second.nextRetryAtMs = 0;
			DispatchDirectorySync(playerId, nowMs);
			return;
		}
		tlsDirectorySyncs.erase(it);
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
		const DirectorySyncSend sent = SendUpdateRoleAppearanceRpc(
			req,
			nowMs,
			[playerId, sentAppearance](const GrpcCallOutcome &outcome, const data_service::UpdateRoleAppearanceResponse *reply)
			{
				const uint64_t callbackNowMs = TimeSystem::NowMillisecondsUTC();
				if (!outcome.ok() || reply == nullptr)
				{
					const std::string reason = "grpc_status=" + std::to_string(outcome.code);
					if (IsDirectorySyncRejected(outcome.code))
					{
						OnDirectorySyncRejected(playerId, sentAppearance, reason, callbackNowMs);
					}
					else
					{
						OnDirectorySyncAttemptFailed(playerId, sentAppearance, reason,
													 /*replayRequested=*/outcome.code == kGrpcStatusAborted, callbackNowMs);
					}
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
		// 下面两个函数按 id 重新查表,可能当场改发或结清条目,之后不再用 it。
		if (sent == DirectorySyncSend::kNoSendableNode)
		{
			OnDirectorySyncAttemptFailed(playerId, sentAppearance, "no_sendable_data_service_node", /*replayRequested=*/false, nowMs);
		}
		else if (sent == DirectorySyncSend::kCannotSign)
		{
			OnDirectorySyncRejected(playerId, sentAppearance,
									"cannot_sign_request (missing or invalid " + std::string(kSecretEnv) + ")", nowMs);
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
	// 记录在送礼方的存档里(PlayerProfileComp.cosmetic_gift_pending_deliveries),tlsGiftOutboxes 只有运行期的投递状态。
	// 受赠方那一侧没有发件箱:入账做不成时执行器只回 kRejected,欠送礼方的退款由收件箱在确认这条到账的同一个事务里记下、
	// 由它的退款循环投回送礼方的收件箱(player_inbox gift_refund.go;删角收尾同理)。四条规矩:
	//   1. 一条记录落盘之后才登记进运行期表(AdoptCommittedGiftRecords:载入时刚读出的存档,或存盘提交回调带回的快照)。
	//      没登记的记录谁也投不了,「存盘提交之前不投」不靠调用方自觉。
	//   2. 投出去的内容每次都从存档里的记录逐字段重建,并且只在存档现值的签发时刻等于登记时已落盘的签发时刻时才投:
	//      同一个礼单号、同一个签发时刻,每次重投的字节相同,对方收件箱按礼单号判重。
	//   3. 落结局(删记录、退灵石)是存档改动,只在玩家可改时做;做不了就留着记录退避重投,对方收件箱会回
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

	// ── 赠礼的三封通知信(设计 §7.13)── 都在信里说的那笔改动之前备好(只取请求号、核余量),改动生效的同一帧写进待寄队列,
	// 随同一次存档提交,寄送与重寄归待寄邮件管。回 kDefer(请求号暂取不到)时调用方整笔暂缓,什么都不改。

	// 礼物的名字:引用配置表那一行,由客户端按自己的语种显示。种类由调用方校验过。
	std::string GiftTargetNameToken(uint32_t targetKind, uint32_t targetIdU32)
	{
		switch (targetKind)
		{
		case COSMETIC_GIFT_TARGET_CHARACTER:
			return localization::EncodeTable("CharacterAppearance", targetIdU32, "name");
		case COSMETIC_GIFT_TARGET_PET_COSMETIC:
			return localization::EncodeTable("PetCosmetic", targetIdU32, "name");
		case COSMETIC_GIFT_TARGET_SKILL_VFX:
			return localization::EncodeTable("SkillVfxCosmetic", targetIdU32, "name");
		case COSMETIC_GIFT_TARGET_TRAVEL_PASS:
			return localization::EncodeTable("TravelPassSeason", targetIdU32, "name");
		case COSMETIC_GIFT_TARGET_SHOWCASE:
			return localization::EncodeTable("CosmeticShowcase", targetIdU32, "name");
		default:
			return {};
		}
	}

	// 给受赠方:谁送了什么。
	PlayerMailOutboxSystem::NoticePrepare PrepareGiftReceivedNotice(entt::entity recipient,
																	const player_inbox::CosmeticGiftCreditPayload &credit,
																	PlayerMailOutboxSystem::PreparedNotice &out)
	{
		const std::string senderName =
			credit.sender_name().empty() ? std::to_string(credit.sender_player_id()) : credit.sender_name();
		return PlayerMailOutboxSystem::PrepareNotice(
			recipient, mail_outbox_rules::MailOutboxSource::kCosmeticGiftReceived, credit.gift_id(),
			localization::Encode(localization::kServerMailCosmeticGiftReceivedTitle),
			localization::Encode(localization::kServerMailCosmeticGiftReceivedBodyFmt,
								 {senderName, GiftTargetNameToken(credit.target_kind(), credit.target_id_u32()),
								  std::to_string(credit.gift_id())}),
			out);
	}

	// 给受赠方:礼物因送礼方付款被渠道撤销而收回。
	PlayerMailOutboxSystem::NoticePrepare PrepareGiftRevokedNotice(entt::entity recipient,
																   const player_inbox::CosmeticGiftRevokePayload &revoke,
																   PlayerMailOutboxSystem::PreparedNotice &out)
	{
		return PlayerMailOutboxSystem::PrepareNotice(
			recipient, mail_outbox_rules::MailOutboxSource::kCosmeticGiftRevoked, revoke.gift_id(),
			localization::Encode(localization::kServerMailCosmeticGiftRevokedTitle),
			localization::Encode(localization::kServerMailCosmeticGiftRevokedBodyFmt,
								 {GiftTargetNameToken(revoke.target_kind(), revoke.target_id_u32()),
								  std::to_string(revoke.gift_id())}),
			out);
	}

	// 给送礼方:礼物没送成,灵石退回来了。对方已经拥有时说明白,其余(角色已删、标的下架、投递过期)只说没能送达。
	PlayerMailOutboxSystem::NoticePrepare PrepareGiftRefundedNotice(entt::entity sender,
																	uint64_t giftOrderId,
																	uint64_t refundDiamond,
																	bool recipientAlreadyOwned,
																	PlayerMailOutboxSystem::PreparedNotice &out)
	{
		const uint32_t bodyTextId = recipientAlreadyOwned
										? localization::kServerMailCosmeticGiftRefundedOwnedBodyFmt
										: localization::kServerMailCosmeticGiftRefundedUndeliveredBodyFmt;
		return PlayerMailOutboxSystem::PrepareNotice(
			sender, mail_outbox_rules::MailOutboxSource::kCosmeticGiftRefunded, giftOrderId,
			localization::Encode(localization::kServerMailCosmeticGiftRefundedTitle),
			localization::Encode(bodyTextId, {std::to_string(refundDiamond), std::to_string(giftOrderId)}), out);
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

	// 删掉一条记录的运行期状态;这名玩家再没有别的条目时连玩家那一格一起删,保持「表空 = 没有事做」。
	void EraseGiftDispatchState(Guid playerId, uint64_t giftOrderId)
	{
		const auto outboxIt = tlsGiftOutboxes.find(playerId);
		if (outboxIt == tlsGiftOutboxes.end())
		{
			return;
		}
		outboxIt->second.erase(giftOrderId);
		if (outboxIt->second.empty())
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
	void RetryGiftDispatchLater(Guid playerId, uint64_t giftOrderId, uint64_t nowMs)
	{
		const auto outboxIt = tlsGiftOutboxes.find(playerId);
		if (outboxIt == tlsGiftOutboxes.end())
		{
			return;
		}
		const auto stateIt = outboxIt->second.find(giftOrderId);
		if (stateIt == outboxIt->second.end())
		{
			return;
		}
		ScheduleGiftDispatchRetry(stateIt->second, nowMs);
	}

	// 结局回调对账:这次回调对应的是不是还在途的那一次投递。是就清掉在途标记并返回 true;
	// 实体已销毁、记录已有结局、超时之后已经重投过(编号对不上)都返回 false,这次回调不作数。
	bool SettleInFlightGiftDispatch(Guid playerId, uint64_t giftOrderId, uint64_t token)
	{
		const auto outboxIt = tlsGiftOutboxes.find(playerId);
		if (outboxIt == tlsGiftOutboxes.end())
		{
			return false;
		}
		const auto stateIt = outboxIt->second.find(giftOrderId);
		if (stateIt == outboxIt->second.end() || !stateIt->second.inFlight || stateIt->second.inFlightToken != token)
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
		if (!SettleInFlightGiftDispatch(playerId, giftOrderId, token))
		{
			return;
		}
		const entt::entity player = tlsEcs.GetPlayer(playerId);
		auto *profile = tlsEcs.actorRegistry.valid(player) ? tlsEcs.actorRegistry.try_get<PlayerProfileComp>(player) : nullptr;
		const int index = profile != nullptr ? FindPendingGiftDeliveryIndex(*profile, giftOrderId) : -1;
		if (index < 0)
		{
			// 记录已经不在(结局早落过了):运行态一起清掉。
			EraseGiftDispatchState(playerId, giftOrderId);
			return;
		}
		const Guid targetPlayerId = profile->cosmetic_gift_pending_deliveries(index).target_player_id();
		const uint64_t paidDiamond = profile->cosmetic_gift_pending_deliveries(index).paid_diamond();
		const uint64_t issuedAtMs = profile->cosmetic_gift_pending_deliveries(index).issued_at_ms();

		if (outcome != Outcome::kAccepted && outcome != Outcome::kRejectedTargetGone &&
			outcome != Outcome::kRejectedIssueExpired)
		{
			// 结局未知:对方可能已经收下。不退款、不删记录,退避后原样重投。
			RetryGiftDispatchLater(playerId, giftOrderId, nowMs);
			LOG_WARN << "[PlayerAppearance] metric=cosmetic_gift_delivery_retry sender_id=" << playerId
					 << " target_id=" << targetPlayerId << " gift_id=" << giftOrderId
					 << " (outcome unknown; the gift stays pending and nothing is refunded)";
			return;
		}
		if (outcome == Outcome::kRejectedIssueExpired &&
			!player_appearance::IsCosmeticGiftIssueExpiryPlausible(issuedAtMs, nowMs))
		{
			// 本节点的钟还没过签发窗加余量就说过期:不采信(窗口边界上副本钟差、结局映射写错,或两边时钟差得离谱),不据此退款。
			RetryGiftDispatchLater(playerId, giftOrderId, nowMs);
			LOG_ERROR << "[PlayerAppearance] metric=cosmetic_gift_expiry_not_plausible kind=delivery sender_id=" << playerId
					  << " target_id=" << targetPlayerId << " gift_id=" << giftOrderId << " issued_at_ms=" << issuedAtMs
					  << " now_ms=" << nowMs << " (treated as outcome unknown; nothing is refunded)";
			return;
		}
		// 落结局是存档改动:此刻不可改(冻结、交接、退出中、没有归属围栏)就一个字都不动,记录留着,退避后重投,
		// 对方收件箱按礼单号回同一个结局。交接走了的由下一个持有者载入时接着投。
		if (!player_mutability::IsPlayerMutable(player))
		{
			RetryGiftDispatchLater(playerId, giftOrderId, nowMs);
			LOG_INFO << "[PlayerAppearance] gift delivery answered while the sender is not mutable, outcome kept for a later retry:"
					 << " sender_id=" << playerId << " gift_id=" << giftOrderId
					 << " outcome=" << GiftDispatchOutcomeName(outcome);
			return;
		}

		const bool terminallyRejected = outcome != Outcome::kAccepted;
		if (terminallyRejected && paidDiamond > 0)
		{
			PlayerMailOutboxSystem::PreparedNotice refundNotice;
			if (PrepareGiftRefundedNotice(player, giftOrderId, paidDiamond, /*recipientAlreadyOwned=*/false, refundNotice) ==
				PlayerMailOutboxSystem::NoticePrepare::kDefer)
			{
				RetryGiftDispatchLater(playerId, giftOrderId, nowMs);
				return;
			}
			// 对方收件箱证明这张礼单它没收过、也不会再收:原数退回真实灵石,和删记录同一帧、随同一次存盘提交。
			// 退不进去(资产冻结、余额溢出)就不删记录:退避后重投,对方回同一个终局,再退。
			const uint32_t refundErr = CurrencySystem::AddCurrency(
				player, kCurrencyDiamond, static_cast<int64_t>(paidDiamond), TX_COSMETIC_GIFT_REFUND, giftOrderId);
			if (refundErr != kSuccess)
			{
				RetryGiftDispatchLater(playerId, giftOrderId, nowMs);
				LOG_ERROR << "[PlayerAppearance] metric=cosmetic_gift_refund_not_credited sender_id=" << playerId
						  << " gift_id=" << giftOrderId << " refund_diamond=" << paidDiamond << " err=" << refundErr
						  << " outcome=" << GiftDispatchOutcomeName(outcome)
						  << " (the pending record is kept and the refund is retried)";
				return;
			}
			PlayerMailOutboxSystem::CommitPreparedNotice(player, refundNotice, nowMs);
		}
		profile->mutable_cosmetic_gift_pending_deliveries()->DeleteSubrange(index, 1);
		EraseGiftDispatchState(playerId, giftOrderId);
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

	// 送礼方:把一条已落盘的待投递记录投给受赠方的收件箱。没登记、在途、记录已不在时什么都不发。
	void DispatchGiftDelivery(Guid playerId, uint64_t giftOrderId, uint64_t nowMs)
	{
		const auto outboxIt = tlsGiftOutboxes.find(playerId);
		if (outboxIt == tlsGiftOutboxes.end())
		{
			return;
		}
		const auto stateIt = outboxIt->second.find(giftOrderId);
		if (stateIt == outboxIt->second.end() || stateIt->second.inFlight)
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
			EraseGiftDispatchState(playerId, giftOrderId);
			return;
		}
		const CosmeticGiftPendingDelivery &record = profile->cosmetic_gift_pending_deliveries(index);
		if (record.issued_at_ms() != stateIt->second.committedIssuedAtMs)
		{
			return; // 存档现值还没落盘(GiftDispatchState::committedIssuedAtMs),等提交回调重新登记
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
		// 生产实现发 PlayerInbox.EnqueueCosmeticGiftCredit,发不出去时当场回调结局未知(cosmetic_gift_remote.h)。
		const PlayerAppearanceSystem::GiftCreditDispatcher dispatch =
			tlsTestHooks.giftCreditDispatch ? tlsTestHooks.giftCreditDispatch
											: PlayerAppearanceSystem::GiftCreditDispatcher(&cosmetic_gift_remote::DispatchCredit);
		dispatch(targetPlayerId, payload, issuedAtMs,
				 [playerId, giftOrderId, token](PlayerAppearanceSystem::GiftDispatchOutcome outcome)
				 {
					 OnGiftDeliveryDispatchDone(playerId, giftOrderId, token, outcome, TimeSystem::NowMillisecondsUTC());
				 });
	}

	// 登记一条已落盘的记录。返回 true = 现在该投一次:新登记的、已落盘的签发时刻和登记时不同的,或登记着却闲着的
	// (上一次没投出去也没排重投)。在途的、已经排了重投的按原来的节奏走。
	bool AdoptCommittedGiftRecord(GiftDispatchStates &states, uint64_t giftOrderId, uint64_t committedIssuedAtMs)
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
		if (committedProfile.cosmetic_gift_pending_deliveries().empty())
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
		{
			GiftDispatchStates &states = tlsGiftOutboxes[playerId];
			for (const auto &record : committedProfile.cosmetic_gift_pending_deliveries())
			{
				if (AdoptCommittedGiftRecord(states, record.gift_order_id(), record.issued_at_ms()))
				{
					deliveriesToDispatch.push_back(record.gift_order_id());
				}
			}
			if (states.empty())
			{
				tlsGiftOutboxes.erase(playerId);
				return;
			}
		}
		for (const uint64_t giftOrderId : deliveriesToDispatch)
		{
			DispatchGiftDelivery(playerId, giftOrderId, nowMs);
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
			uint64_t giftOrderId{0};
		};
		// 先收集再投:投递会改表(当场回调时还会删条目),不能边遍历边改。在途超时只改条目自己的字段,可以原地做。
		std::vector<DueGiftDispatch> dueDispatches;
		for (auto &[playerId, states] : tlsGiftOutboxes)
		{
			for (auto &[giftOrderId, state] : states)
			{
				if (state.inFlight)
				{
					if (nowMs >= state.inFlightSinceMs &&
						nowMs - state.inFlightSinceMs >= player_appearance::kCosmeticGiftDispatchTimeoutMs)
					{
						// 注入点一直没有回调:按结局未知处理(不退款),退避后重投;迟到的回调凭投递编号作废。
						LOG_WARN << "[PlayerAppearance] metric=cosmetic_gift_dispatch_timeout kind=delivery"
								 << " player_id=" << playerId << " gift_id=" << giftOrderId
								 << " in_flight_ms=" << (nowMs - state.inFlightSinceMs);
						ScheduleGiftDispatchRetry(state, nowMs);
					}
					continue;
				}
				if (state.nextRetryAtMs != 0 && state.nextRetryAtMs <= nowMs)
				{
					dueDispatches.push_back(DueGiftDispatch{playerId, giftOrderId});
				}
			}
		}
		for (const DueGiftDispatch &due : dueDispatches)
		{
			DispatchGiftDelivery(due.playerId, due.giftOrderId, nowMs);
		}
	}

	// 一件外观送给好友的价:它的解锁卡在百宝阁单卖的现价 × 解锁要的张数。0 = 现在不能送。
	// 价只记在 SpiritShopGoods 一处,策划改价、下架随配置热更同时作用到「自己买」和「送人」(设计 §6.12)。
	// 只认人人随时买得到的那一行:收真实灵石、只卖这一张卡、不限购、不限等级、在售卖期内(几行都符合取最低)。
	// 限购、限等级的特价不算数,否则一张限购的特价卡会变成人人每周都能照这个价送。
	uint64_t CosmeticGiftPriceDiamond(uint32_t cardItemId, uint32_t cardItemCount, uint64_t nowMs)
	{
		uint64_t unitPrice = 0;
		for (const auto &goods : SpiritShopGoodsTableManager::Instance().FindAll().data())
		{
			const bool sellsOnlyThisCard =
				goods.item_id_1() == cardItemId && goods.item_count_1() == 1 && goods.item_id_2() == 0;
			const bool openToEveryone = goods.limit_count() == 0 && goods.limit_group_id() == 0 &&
										goods.min_level() == 0 && goods.max_level() == 0;
			if (goods.enabled() != 0 && goods.currency_type() == kCurrencyDiamond && sellsOnlyThisCard && openToEveryone &&
				spirit_shop_rules::IsInSaleWindow(goods.start_time_ms(), goods.end_time_ms(), nowMs) &&
				(unitPrice == 0 || goods.price() < unitPrice))
			{
				unitPrice = goods.price();
			}
		}
		return unitPrice * cardItemCount;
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
	const uint64_t nowMs = nowUnixSec * 1000ULL;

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
		info.set_character_gift_price_diamond(CosmeticGiftPriceDiamond(rule.cardItemId, rule.cardItemCount, nowMs));
	}

	struct EntryRow
	{
		uint32_t configId;
		std::string appearanceId;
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
		uint32_t sortOrder{0};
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
			s.sort_order(),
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
		out->set_sort_order(s.sortOrder);
		out->set_owned_count(s.ownedCount);
		out->set_total_count(s.totalCount);
		out->set_completed(player_appearance::IsSeriesCompleted(s.ownedCount, s.totalCount));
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
		uint32_t targetPetTableId;
		uint32_t visualPetTableId;
		std::string visualArtKey;
		uint32_t sortOrder;
		bool owned;
		uint64_t mallSkuId;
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
			row.target_pet_table_id(),
			row.visual_pet_table_id(),
			row.visual_art_key(),
			row.sort_order(),
			player_appearance::IsPetCosmeticOwned(petOwnedBits, row.id()),
			row.mall_sku_id(),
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
		out->set_target_pet_table_id(item.targetPetTableId);
		out->set_visual_pet_table_id(item.visualPetTableId);
		out->set_visual_art_key(item.visualArtKey);
		out->set_sort_order(item.sortOrder);
		out->set_owned(item.owned);
		out->set_mall_sku_id(item.mallSkuId);
		out->set_card_item_id(item.cardItemId);
		out->set_card_item_count(item.cardItemCount);
		out->set_owned_card_count(item.ownedCardCount);
		out->set_spirit_shop_goods_id(item.spiritShopGoodsId);
		out->set_gift_price_diamond(CosmeticGiftPriceDiamond(item.cardItemId, item.cardItemCount, nowMs));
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
		uint32_t skillTableId;
		std::string fxId;
		std::string projectileFxId;
		std::string telegraphFxId;
		std::string tintHex;
		uint32_t sortOrder;
		bool owned;
		uint64_t mallSkuId;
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
			row.skill_table_id(),
			row.fx_id(),
			row.projectile_fx_id(),
			row.telegraph_fx_id(),
			row.tint_hex(),
			row.sort_order(),
			player_appearance::IsSkillVfxOwned(vfxOwnedBits, row.id()),
			row.mall_sku_id(),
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
		out->set_skill_table_id(item.skillTableId);
		out->set_fx_id(item.fxId);
		out->set_projectile_fx_id(item.projectileFxId);
		out->set_telegraph_fx_id(item.telegraphFxId);
		out->set_tint_hex(item.tintHex);
		out->set_sort_order(item.sortOrder);
		out->set_owned(item.owned);
		out->set_mall_sku_id(item.mallSkuId);
		out->set_card_item_id(item.cardItemId);
		out->set_card_item_count(item.cardItemCount);
		out->set_owned_card_count(item.ownedCardCount);
		out->set_spirit_shop_goods_id(item.spiritShopGoodsId);
		out->set_gift_price_diamond(CosmeticGiftPriceDiamond(item.cardItemId, item.cardItemCount, nowMs));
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
		std::string assetKey;
		std::string secondaryAssetKey;
		uint32_t sortOrder;
		bool owned;
		uint32_t cardItemId;
		uint32_t cardItemCount;
		uint32_t ownedCardCount;
		uint32_t spiritShopGoodsId;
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
			row.id(), row.cosmetic_key(), row.slot_kind(),
			row.asset_key(), row.secondary_asset_key(), row.sort_order(),
			player_appearance::IsShowcaseCosmeticOwned(showcaseOwnedBits, row.id()),
			row.card_item_id(), row.card_item_count(), OwnedCardCount(player, row.card_item_id()),
			row.spirit_shop_goods_id(),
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
		out->set_asset_key(item.assetKey);
		out->set_secondary_asset_key(item.secondaryAssetKey);
		out->set_sort_order(item.sortOrder);
		out->set_owned(item.owned);
		out->set_card_item_id(item.cardItemId);
		out->set_card_item_count(item.cardItemCount);
		out->set_owned_card_count(item.ownedCardCount);
		out->set_spirit_shop_goods_id(item.spiritShopGoodsId);
		out->set_gift_price_diamond(CosmeticGiftPriceDiamond(item.cardItemId, item.cardItemCount, nowMs));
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
		const bool hasWeek = PlayerEquipmentMaterialRewardSystem::ResolveWeek(nowMs, weekStartMs, nextWeekMs);
		// 主城庆典已收口为双零红线（0 概率、0 经济蹭包），历史绑银字段恒填 0。
		info.set_celebration_bind_gold_claimed(0u);
		info.set_celebration_fortune_points(profile->celebration_fortune_points());
		info.set_celebration_cheer_received(profile->celebration_cheer_received());
		uint32_t giftSent = profile->cosmetic_gift_sent_count();
		if (hasWeek && weekStartMs > profile->cosmetic_gift_week_start_ms())
		{
			giftSent = 0u;
		}
		info.set_cosmetic_gift_sent_this_week(giftSent);
	}
	info.set_celebration_bind_gold_weekly_cap(0u);
	info.set_cosmetic_gift_weekly_limit(player_appearance::kCosmeticGiftWeeklyLimit);
	info.set_cosmetic_gift_send_enabled(IsCosmeticGiftSendEnabledInZone());

	// 安全主城内随快照回传当前分线活跃庆典，确保晚进城的玩家也能看到天上烟花与巡游醒狮。
	uint64_t activeSceneId = 0;
	uint32_t activeSceneCfg = 0;
	ResolvePlayerScene(player, activeSceneId, activeSceneCfg);
	if (activeSceneId != 0 && player_appearance::IsSafeCitySceneConfig(activeSceneCfg))
	{
		if (const auto celIt = tlsSceneCelebrations.find(activeSceneId); celIt != tlsSceneCelebrations.end())
		{
			PruneExpiredCelebrations(celIt->second, nowUnixSec);
			const auto *guidComp = registry.try_get<PlayerGuidComp>(player);
			const Guid viewerId = guidComp != nullptr ? guidComp->value : kInvalidGuid;
			for (const auto &cel : celIt->second)
			{
				FillCelebrationView(cel, viewerId, *info.add_active_city_celebrations());
			}
		}
	}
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
	if (!player_appearance::MarkOwned(ownedBits, target.configId))
	{
		return static_cast<uint32_t>(kAppearanceUnavailable);
	}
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

	// 好友赠礼发件箱载入对账:存档里还在的待投递记录都已随上一次存盘提交,登记成可投并当场重投。
	// 进程在「存盘提交」与「对方收件箱确认」之间退出、玩家下线、换节点,都靠这里接着投;对方收件箱按礼单号幂等。
	// 放在本函数最后:投递注入点可以当场回调,回调里会改 profile 里的待投递列表。
	AdoptCommittedGiftRecords(guid->value, *profile, nowUnixSec * 1000ULL);
}

void PlayerAppearanceSystem::OnSaveCommitted(Guid playerId, const PlayerAllData &committed, uint64_t nowMs)
{
	// 好友赠礼发件箱:这份快照里的待投递记录此刻已经落盘,登记成可投并投出去(设计 §2.3 第 2 条)。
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
	// 登录侧拿这份副本展示选角列表,还拿它判断角色外观是否在删除名单里(在名单里的不列出、不许进)。

	// 好友赠礼发件箱的运行期状态在这里清,和上面相反:落结局(删记录、退灵石)要改存档,人不在本节点就落不了,
	// 留着条目只会空投。记录本身在存档里,下一次载入(可能在别的节点)按存档重新登记、重投;在途那一次的回调回来时
	// 查不到条目,自动作废。
	tlsGiftOutboxes.erase(playerId);
	// 在途的赠礼社交校验一起丢:还没扣任何东西,迟到的回调查不到条目自动作废;客户端收不到结果会拿同一个请求号重发。
	tlsGiftSocialChecks.erase(playerId);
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
	tlsGiftSocialChecks.clear();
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
	if (row == nullptr || row->enabled() == 0 || !player_appearance::ShowcaseCosmeticBitIndex(cosmeticId).has_value())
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
	if (!player_appearance::MarkShowcaseCosmeticOwned(*profile->mutable_showcase_cosmetic_owned_bits(), cosmeticId))
	{
		return static_cast<uint32_t>(kAppearanceUnavailable);
	}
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
	const auto spec = player_appearance::FindCityCelebrationSpec(itemId);
	if (clientRequestId == 0 || !spec.has_value() ||
		!player_appearance::IsValidCelebrationBlessingTemplate(request.blessing_template_id()))
	{
		return kInvalidParameter;
	}
	const uint32_t blessingTemplateId =
		player_appearance::ResolveCelebrationBlessingTemplate(request.blessing_template_id(), *spec);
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
		const auto *replayProfile = registry.try_get<PlayerProfileComp>(player);
		if (replayProfile != nullptr)
		{
			response.set_total_fortune_points(replayProfile->celebration_fortune_points());
		}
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
			auto *cel = response.mutable_celebration();
			cel->set_celebration_id(first.cityCelebrationId);
			cel->set_item_config_id(itemId);
			cel->set_bind_gold_reward(0u);
			cel->set_blessing_template_id(blessingTemplateId);
			cel->set_celebration_kind(spec->celebrationKind);
			cel->set_fortune_points_awarded(spec->fortunePoints);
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
	auto *profile = registry.try_get<PlayerProfileComp>(player);
	if (profile == nullptr)
	{
		return static_cast<uint32_t>(kAppearanceUnavailable);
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

	// 100% 确定性永久福气值累加与纯外观里程碑自动解锁（0 概率、永不清零）。
	const uint64_t nextFortune = profile->celebration_fortune_points() + spec->fortunePoints;
	profile->set_celebration_fortune_points(nextFortune);
	for (const auto &milestone : player_appearance::kCelebrationFortuneMilestones)
	{
		if (nextFortune < milestone.requiredPoints)
		{
			continue;
		}
		if (player_appearance::IsShowcaseCosmeticOwned(profile->showcase_cosmetic_owned_bits(), milestone.showcaseCosmeticId))
		{
			continue;
		}
		const auto *row = CosmeticShowcaseTableManager::Instance().FindByIdSilent(milestone.showcaseCosmeticId).first;
		if (row == nullptr || row->enabled() == 0)
		{
			continue;
		}
		if (player_appearance::MarkShowcaseCosmeticOwned(
				*profile->mutable_showcase_cosmetic_owned_bits(), milestone.showcaseCosmeticId))
		{
			response.add_newly_unlocked_showcase_ids(milestone.showcaseCosmeticId);
		}
	}

	ActiveCityCelebration created;
	created.celebrationId = tlsNextCelebrationId++;
	created.casterPlayerId = playerId;
	created.casterName = profile->name();
	created.itemConfigId = itemId;
	created.blessingTemplateId = blessingTemplateId;
	created.celebrationKind = spec->celebrationKind;
	created.fortunePoints = spec->fortunePoints;
	created.visualBuffId = spec->visualBuffId;
	created.visualBuffDurationSec = spec->visualBuffDurationSec;
	created.startedAtSec = nowUnixSec;
	created.expiresAtSec = nowUnixSec + spec->durationSec;
	created.sceneConfigId = sceneConfigId;
	activeList.push_back(created);

	ClientRequestResult recorded;
	recorded.cityCelebrationId = created.celebrationId;
	client_request_dedup::Remember(player, clientRequestId, ClientRequestKind::kCastCityCelebration,
								   std::move(fingerprint), recorded);
	RequestSave(player, "city_celebration_cast");

	LOG_INFO << "[PlayerAppearance] metric=city_celebration_cast player_id=" << playerId
			 << " scene_id=" << sceneId << " scene_cfg=" << sceneConfigId
			 << " item_id=" << itemId << " celebration_id=" << created.celebrationId
			 << " blessing_tpl=" << blessingTemplateId << " fortune_total=" << nextFortune;

	response.set_total_fortune_points(nextFortune);
	FillCelebrationView(created, playerId, *response.mutable_celebration());
	CityCelebrationNotify notify;
	FillCelebrationView(created, 0u, *notify.mutable_celebration());
	notify.set_active_count_in_scene(static_cast<uint32_t>(activeList.size()));
	BroadcastCityCelebration(player, sceneId, notify);

	if (response.newly_unlocked_showcase_ids_size() > 0)
	{
		AppearanceStateNotify stateNotify;
		FillInfo(player, nowUnixSec, *stateNotify.mutable_info());
		PushStateNotify(player, stateNotify);
	}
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

	uint64_t sceneId = 0;
	uint32_t sceneCfg = 0;
	ResolvePlayerScene(player, sceneId, sceneCfg);

	std::string fingerprint = ClientRequestFingerprint(request);
	ClientRequestResult first;
	switch (client_request_dedup::Check(
		player, clientRequestId, ClientRequestKind::kClaimCityCelebrationGift, fingerprint, first))
	{
	case ClientRequestVerdict::kReplay:
	{
		response.set_celebration_id(targetCelebrationId);
		response.set_granted_bind_gold(0u);
		response.set_weekly_claimed_total(0u);
		response.set_weekly_cap(0u);
		response.set_replayed(true);
		uint32_t visualBuffId = player_appearance::kCelebrationVisualBuffFortuneGlyph;
		uint64_t visualDurationSec = 900ULL;
		uint32_t cheerCount = 1u;
		if (const auto sceneIt = tlsSceneCelebrations.find(sceneId); sceneIt != tlsSceneCelebrations.end())
		{
			for (const auto &c : sceneIt->second)
			{
				if (c.celebrationId == targetCelebrationId)
				{
					visualBuffId = c.visualBuffId;
					visualDurationSec = c.visualBuffDurationSec;
					cheerCount = static_cast<uint32_t>(c.claimedPlayerIds.size());
					break;
				}
			}
		}
		response.set_visual_buff_id(visualBuffId);
		response.set_visual_buff_expires_at_sec(nowUnixSec + visualDurationSec);
		response.set_cheer_count(cheerCount);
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
	const auto *profile = registry.try_get<PlayerProfileComp>(player);
	if (profile == nullptr)
	{
		return static_cast<uint32_t>(kAppearanceUnavailable);
	}
	if (sceneId == 0 || !player_appearance::IsSafeCitySceneConfig(sceneCfg))
	{
		return static_cast<uint32_t>(kCityCelebrationNotSafeCity);
	}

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

	// 双零红线：零经济/绑银产出、零随机概率，仅登记本场贺岁并返回纯视觉趣味装扮。
	found->claimedPlayerIds.insert(playerId);
	const uint32_t cheerCount = static_cast<uint32_t>(found->claimedPlayerIds.size());

	// 若施放者仍在当前节点在线，顺手累计其纯荣誉获赞数（不跨节点阻塞、不发资产）。
	if (const auto casterIt = tlsEcs.playerList.find(found->casterPlayerId); casterIt != tlsEcs.playerList.end())
	{
		const entt::entity casterEntity = casterIt->second;
		if (registry.valid(casterEntity) && CheckMutabilityTip(casterEntity) == kSuccess)
		{
			if (auto *casterProfile = registry.try_get<PlayerProfileComp>(casterEntity); casterProfile != nullptr)
			{
				casterProfile->set_celebration_cheer_received(casterProfile->celebration_cheer_received() + 1u);
				RequestSave(casterEntity, "city_celebration_cheer");
			}
		}
	}

	ClientRequestResult recorded;
	recorded.cityCelebrationBindGold = 0u;
	client_request_dedup::Remember(player, clientRequestId, ClientRequestKind::kClaimCityCelebrationGift,
								   std::move(fingerprint), recorded);
	RequestSave(player, "city_celebration_cheered");

	LOG_INFO << "[PlayerAppearance] metric=city_celebration_cheered player_id=" << playerId
			 << " celebration_id=" << targetCelebrationId << " visual_buff_id=" << found->visualBuffId
			 << " cheer_count=" << cheerCount;

	if (player_appearance::ShouldBroadcastCelebrationCheer(cheerCount))
	{
		CityCelebrationNotify cheerNotify;
		FillCelebrationView(*found, 0u, *cheerNotify.mutable_celebration());
		cheerNotify.set_active_count_in_scene(static_cast<uint32_t>(sceneIt->second.size()));
		cheerNotify.set_latest_cheerer_name(profile->name());
		BroadcastCityCelebration(player, sceneId, cheerNotify);
	}

	response.set_celebration_id(targetCelebrationId);
	response.set_granted_bind_gold(0u);
	response.set_weekly_claimed_total(0u);
	response.set_weekly_cap(0u);
	response.set_visual_buff_id(found->visualBuffId);
	response.set_visual_buff_expires_at_sec(nowUnixSec + found->visualBuffDurationSec);
	response.set_cheer_count(cheerCount);
	return kSuccess;
}

namespace
{
	// 一次赠礼本地预检的结论:规范化后的标的、权威标价与本周已送笔数(跨周已归零)。
	struct GiftSendPlan
	{
		uint32_t targetIdU32{0};
		std::string targetIdStr;
		uint64_t priceDiamond{0};
		uint32_t sentThisWeek{0};
	};

	// 赠礼的渠道合规闸(docs/design/fair-monetization-v2-asset-seams.md §2.5 第 4 条):只有海外 iOS、海外 Android、Steam PC
	// 客户端能送礼。无版号的国内小游戏(微信、抖音)一律不开;没声明渠道的(旧客户端、改包)按不开处理。
	// 与客户端 ClientDistributionPolicy.Resolve、go/payment/internal/channel/steam_dlc.go 的 ResolveDistributionPolicy
	// 是同一张表(GiftingEnabled 一列),三处一起改。
	bool IsCosmeticGiftClientChannelOpen(CosmeticGiftClientChannel channel)
	{
		switch (channel)
		{
		case COSMETIC_GIFT_CLIENT_CHANNEL_GLOBAL_IOS:
		case COSMETIC_GIFT_CLIENT_CHANNEL_GLOBAL_ANDROID:
		case COSMETIC_GIFT_CLIENT_CHANNEL_STEAM_PC:
			return true;
		default:
			return false;
		}
	}

	// 同步回包(SendCosmeticGiftResponse)与结果推送(CosmeticGiftSendResultNotify)的结果字段同名同义。
	template <typename ResultMessage>
	void FillGiftSendResult(entt::entity player, uint64_t giftOrderId, uint64_t spentDiamond, uint32_t sentThisWeek,
							ResultMessage &out)
	{
		out.set_gift_order_id(giftOrderId);
		out.set_spent_diamond(spentDiamond);
		out.set_diamond_balance(CurrencySystem::GetBalance(player, kCurrencyDiamond));
		out.set_sent_this_week(sentThisWeek);
		out.set_weekly_limit(player_appearance::kCosmeticGiftWeeklyLimit);
	}

	void PushGiftSendResult(entt::entity player, const CosmeticGiftSendResultNotify &notify)
	{
		if (tlsTestHooks.giftSendResult)
		{
			tlsTestHooks.giftSendResult(player, notify);
			return;
		}
		SendToPlayerClient(SceneAppearanceClientPlayerNotifyCosmeticGiftSendResultMessageId, notify, player);
	}

	// 赠礼的本地预检:可改、标的白名单与权威标价、报价防呆、每周限额、发件箱余量、余额。请求时做一遍,社交校验回来、
	// 落账之前再做一遍(校验期间可能花掉了灵石、跨了周、进了交易冻结、改了表)。唯一的写是跨周时把周计数归零,
	// 与这一笔送不送得成无关。
	uint32_t PrecheckCosmeticGift(entt::entity player,
								  PlayerProfileComp &profile,
								  const SendCosmeticGiftRequest &request,
								  uint64_t nowUnixSec,
								  GiftSendPlan &plan)
	{
		if (const uint32_t mutTip = CheckMutabilityTip(player); mutTip != kSuccess)
		{
			return mutTip;
		}

		// 1. 白名单目标校验与权威实时灵石标价计算（绝不允许材料/银两/月卡/专属不可买断项）。
		// 能不能送、多少钱,和「自己买」看同一份配置:外观看百宝阁单卖解锁卡的现价,典藏看这一期的售卖期与售价。自己现在买不到的,也不能送。
		const uint64_t nowMs = nowUnixSec * 1000ULL;
		plan.targetIdU32 = request.target_id_u32();
		plan.targetIdStr = request.target_id_str();
		switch (request.target_kind())
		{
		case COSMETIC_GIFT_TARGET_CHARACTER:
		{
			const CharacterAppearanceTable *found = nullptr;
			for (const auto &row : CharacterAppearanceTableManager::Instance().FindAll().data())
			{
				if (row.enabled() != 0 && row.appearance_id() == plan.targetIdStr)
				{
					found = &row;
					break;
				}
			}
			player_appearance::Rule rule;
			const char *problem = nullptr;
			if (found == nullptr || found->card_unlockable() == 0 || !player_appearance::AppearanceBitIndex(found->id()).has_value() ||
				!LoadCurrentRule(rule, problem))
			{
				return static_cast<uint32_t>(kCosmeticGiftInvalidTarget);
			}
			plan.targetIdU32 = found->id();
			plan.priceDiamond = CosmeticGiftPriceDiamond(rule.cardItemId, rule.cardItemCount, nowMs);
			break;
		}
		case COSMETIC_GIFT_TARGET_PET_COSMETIC:
		{
			const auto *row = PetCosmeticTableManager::Instance().FindByIdSilent(plan.targetIdU32).first;
			if (row == nullptr || row->enabled() == 0 || row->card_item_id() == 0 || !player_appearance::PetCosmeticBitIndex(row->id()).has_value())
			{
				return static_cast<uint32_t>(kCosmeticGiftInvalidTarget);
			}
			plan.targetIdStr = row->cosmetic_key();
			plan.priceDiamond = CosmeticGiftPriceDiamond(row->card_item_id(), row->card_item_count(), nowMs);
			break;
		}
		case COSMETIC_GIFT_TARGET_SKILL_VFX:
		{
			const auto *row = SkillVfxCosmeticTableManager::Instance().FindByIdSilent(plan.targetIdU32).first;
			if (row == nullptr || row->enabled() == 0 || row->card_item_id() == 0 || !player_appearance::SkillVfxBitIndex(row->id()).has_value())
			{
				return static_cast<uint32_t>(kCosmeticGiftInvalidTarget);
			}
			plan.targetIdStr = row->vfx_key();
			plan.priceDiamond = CosmeticGiftPriceDiamond(row->card_item_id(), row->card_item_count(), nowMs);
			break;
		}
		case COSMETIC_GIFT_TARGET_TRAVEL_PASS:
			plan.targetIdStr.clear();  // 通行证只按 target_id_u32 认,没有稳定字符串键;不拿展示名当标识
			plan.priceDiamond = PlayerTravelPassSystem::PremiumGiftPriceDiamond(plan.targetIdU32, nowMs);
			break;
		case COSMETIC_GIFT_TARGET_SHOWCASE:
		{
			const auto *row = CosmeticShowcaseTableManager::Instance().FindByIdSilent(plan.targetIdU32).first;
			if (row == nullptr || row->enabled() == 0 || row->card_item_id() == 0 || !player_appearance::ShowcaseCosmeticBitIndex(row->id()).has_value())
			{
				return static_cast<uint32_t>(kCosmeticGiftInvalidTarget);
			}
			plan.targetIdStr = row->cosmetic_key();
			plan.priceDiamond = CosmeticGiftPriceDiamond(row->card_item_id(), row->card_item_count(), nowMs);
			break;
		}
		default:
			return static_cast<uint32_t>(kCosmeticGiftInvalidTarget);
		}

		if (plan.priceDiamond == 0)
		{
			return static_cast<uint32_t>(kCosmeticGiftInvalidTarget); // 自己现在也买不到
		}
		if (request.expected_price_diamond() != plan.priceDiamond)
		{
			return static_cast<uint32_t>(kCosmeticGiftPriceChanged);
		}

		// 2. 每周赠礼频控（UTC+8 周一 05:00 重置，抗时钟回拨，上限 5 笔）。
		uint64_t weekStartMs = 0u;
		uint64_t nextWeekMs = 0u;
		plan.sentThisWeek = profile.cosmetic_gift_sent_count();
		if (PlayerEquipmentMaterialRewardSystem::ResolveWeek(nowMs, weekStartMs, nextWeekMs) &&
			weekStartMs > profile.cosmetic_gift_week_start_ms())
		{
			profile.set_cosmetic_gift_week_start_ms(weekStartMs);
			profile.set_cosmetic_gift_sent_count(0u);
			plan.sentThisWeek = 0u;
		}
		if (plan.sentThisWeek >= player_appearance::kCosmeticGiftWeeklyLimit)
		{
			return static_cast<uint32_t>(kCosmeticGiftWeeklyLimitReached);
		}

		// 3. 灵石已扣、还没被受赠方收件箱收下的赠礼太多：先不收新单，等在途的投出去（收件箱不通时不再越扣越多）。
		if (profile.cosmetic_gift_pending_deliveries_size() >= player_appearance::kCosmeticGiftMaxPendingDeliveries)
		{
			LOG_WARN << "[PlayerAppearance] metric=cosmetic_gift_outbox_full sender_id=" << tlsEcs.GetPlayerId(player)
					 << " pending=" << profile.cosmetic_gift_pending_deliveries_size()
					 << " limit=" << player_appearance::kCosmeticGiftMaxPendingDeliveries;
			return static_cast<uint32_t>(kCosmeticGiftServiceUnavailable);
		}

		// 4. 仅扣真实充值灵石（严禁使用绑定灵石）。
		if (!CurrencySystem::CanAfford(player, kCurrencyDiamond, static_cast<int64_t>(plan.priceDiamond)))
		{
			return static_cast<uint32_t>(kCosmeticGiftCurrencyNotEnough);
		}
		return kSuccess;
	}

	// 落账:取礼单号、扣灵石、写待投递记录、周计数加一、记请求账本,同一帧改完,随同一次存盘提交。这里不往外发任何东西 ——
	// 存盘提交之后 OnSaveCommitted 才向受赠方的收件箱投入账消息（设计 §2.3 第 2 条）。先投后落盘的话，进程在两者之间退出，
	// 受赠方到账而送礼方的灵石回到扣之前，等于白送。调用前必须刚做完 PrecheckCosmeticGift。
	uint32_t CommitCosmeticGift(entt::entity player,
								PlayerProfileComp &profile,
								Guid playerId,
								const SendCosmeticGiftRequest &request,
								const GiftSendPlan &plan,
								std::string fingerprint,
								uint64_t nowUnixSec,
								uint64_t &outGiftOrderId)
	{
		// 礼单号：发号器永久 ID，重启、换节点都不重复。取不到就在任何改动之前拒绝，没有回退号源。
		uint64_t giftOrderId = 0;
		if (!AllocateGiftOrderId(giftOrderId))
		{
			LOG_WARN << "[PlayerAppearance] metric=cosmetic_gift_order_id_shortage sender_id=" << playerId
					 << " (no txlog id available for the gift order; nothing was deducted)";
			return static_cast<uint32_t>(kCosmeticGiftServiceUnavailable);
		}

		const uint64_t clientRequestId = request.client_request_id();
		// 流水的关联号用礼单号：退款（TX_COSMETIC_GIFT_REFUND）与撤回的流水也用它，受赠方收件箱的请求号也是它。
		// 渠道撤销付款之后按送礼方查他付过哪些礼单，靠的就是这一列（设计 §2.5 第 3 条）。
		const uint32_t deductErr = CurrencySystem::DeductCurrency(
			player, kCurrencyDiamond, static_cast<int64_t>(plan.priceDiamond), TX_COSMETIC_GIFT_SEND, giftOrderId);
		if (deductErr != kSuccess)
		{
			return deductErr == kAssetCurrencyInsufficient
					   ? static_cast<uint32_t>(kCosmeticGiftCurrencyNotEnough)
					   : static_cast<uint32_t>(kCosmeticGiftServiceUnavailable);
		}
		// 入账消息每次重投都由这条记录逐字段重建：标的、金额、送礼方名字、签发时刻都按这一刻定死。
		CosmeticGiftPendingDelivery &pendingDelivery = *profile.add_cosmetic_gift_pending_deliveries();
		pendingDelivery.set_gift_order_id(giftOrderId);
		pendingDelivery.set_target_player_id(request.target_player_id());
		pendingDelivery.set_target_kind(static_cast<uint32_t>(request.target_kind()));
		pendingDelivery.set_target_id_u32(plan.targetIdU32);
		pendingDelivery.set_target_id_str(plan.targetIdStr);
		pendingDelivery.set_paid_diamond(plan.priceDiamond);
		pendingDelivery.set_sender_name(profile.name());
		pendingDelivery.set_issued_at_ms(nowUnixSec * 1000ULL);

		profile.set_cosmetic_gift_sent_count(plan.sentThisWeek + 1u);
		ClientRequestResult recorded;
		recorded.cosmeticGiftOrderId = giftOrderId;
		recorded.cosmeticGiftSpentDiamond = plan.priceDiamond;
		client_request_dedup::Remember(player, clientRequestId, ClientRequestKind::kSendCosmeticGift,
									   std::move(fingerprint), recorded);
		RequestSave(player, "cosmetic_gift_sent");

		LOG_INFO << "[PlayerAppearance] metric=cosmetic_gift_sent sender_id=" << playerId
				 << " target_id=" << request.target_player_id()
				 << " gift_id=" << giftOrderId << " target_kind=" << static_cast<uint32_t>(request.target_kind())
				 << " spent_diamond=" << plan.priceDiamond << " (pending delivery; dispatched after the save commits)";
		outGiftOrderId = giftOrderId;
		return kSuccess;
	}

	// 社交校验回来之后的处置:不通过就拒;通过就把请求账本与本地预检全部重做一遍,再落账。kSuccess 时 notify 的结果字段已填好。
	uint32_t FinishCosmeticGift(entt::entity player,
								Guid playerId,
								GiftSocialCheckState &check,
								const PlayerAppearanceSystem::GiftSocialVerdict &verdict,
								uint64_t nowUnixSec,
								CosmeticGiftSendResultNotify &notify)
	{
		if (!verdict.available)
		{
			return static_cast<uint32_t>(kCosmeticGiftServiceUnavailable);
		}
		if (verdict.hasBlock || !verdict.friendsFor7Days)
		{
			return static_cast<uint32_t>(kCosmeticGiftNotFriend7Days);
		}
		const SendCosmeticGiftRequest &request = check.request;
		auto *profile = tlsEcs.actorRegistry.try_get<PlayerProfileComp>(player);
		if (profile == nullptr)
		{
			return static_cast<uint32_t>(kAppearanceUnavailable);
		}
		ClientRequestResult first;
		switch (client_request_dedup::Check(
			player, request.client_request_id(), ClientRequestKind::kSendCosmeticGift, check.fingerprint, first))
		{
		case ClientRequestVerdict::kReplay:
			FillGiftSendResult(player, first.cosmeticGiftOrderId, first.cosmeticGiftSpentDiamond,
							   profile->cosmetic_gift_sent_count(), notify);
			return kSuccess;
		case ClientRequestVerdict::kMismatch:
			return kInvalidParameter;
		case ClientRequestVerdict::kUnavailable:
			return kServiceUnavailable;
		default:
			break;
		}
		GiftSendPlan plan;
		if (const uint32_t err = PrecheckCosmeticGift(player, *profile, request, nowUnixSec, plan); err != kSuccess)
		{
			return err;
		}
		uint64_t giftOrderId = 0;
		if (const uint32_t err = CommitCosmeticGift(player, *profile, playerId, request, plan, std::move(check.fingerprint),
													nowUnixSec, giftOrderId);
			err != kSuccess)
		{
			return err;
		}
		FillGiftSendResult(player, giftOrderId, plan.priceDiamond, plan.sentThisWeek + 1u, notify);
		return kSuccess;
	}

	// 送礼方:一次赠礼社交校验回来了(scene loop 线程)。只带值身份,回来时重新按号查表、查实体。
	void OnGiftSocialCheckDone(Guid playerId, uint64_t token, const PlayerAppearanceSystem::GiftSocialVerdict &verdict)
	{
		const auto it = tlsGiftSocialChecks.find(playerId);
		if (it == tlsGiftSocialChecks.end() || it->second.token != token)
		{
			return; // 实体销毁过(条目已删),或这一次已被取代:作废
		}
		GiftSocialCheckState check = std::move(it->second);
		tlsGiftSocialChecks.erase(it);
		const entt::entity player = tlsEcs.GetPlayer(playerId);
		if (!tlsEcs.actorRegistry.valid(player))
		{
			return;
		}
		CosmeticGiftSendResultNotify notify;
		notify.set_client_request_id(check.request.client_request_id());
		notify.set_weekly_limit(player_appearance::kCosmeticGiftWeeklyLimit);
		const uint32_t result = FinishCosmeticGift(player, playerId, check, verdict, check.requestedAtSec, notify);
		if (result != kSuccess)
		{
			notify.mutable_error_message()->set_id(result);
		}
		PushGiftSendResult(player, notify);
	}
} // namespace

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
		FillGiftSendResult(player, first.cosmeticGiftOrderId, first.cosmeticGiftSpentDiamond,
						   profile != nullptr ? profile->cosmetic_gift_sent_count() : 0u, response);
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

	// 合规闸(设计 §6.5、§6.11):本区的发行开关没开,或客户端所在的发行渠道不开放,新的送礼一律不收,不问好友、不扣灵石。
	// 合规客户端在这两种情形下根本不显示送礼入口,走到这里的是旧包或改包。
	// 排在查账之后:已经成交的那一单重发(结果推送丢了,期间本区关了赠礼)要照账本回成交,不能说成没开放。
	// 发件箱、入账、退款、撤回也都不看这个开关,已经扣了灵石的单照常走完。
	const bool zoneSendEnabled = IsCosmeticGiftSendEnabledInZone();
	if (!zoneSendEnabled || !IsCosmeticGiftClientChannelOpen(request.client_channel()))
	{
		LOG_WARN << "[PlayerAppearance] metric=cosmetic_gift_channel_refused sender_id=" << playerId
				 << " client_channel=" << static_cast<int>(request.client_channel())
				 << " zone_send_enabled=" << (zoneSendEnabled ? 1 : 0);
		return kFeatureUnavailable;
	}

	// 在途的校验过了期限还没回调,当它丢了,这一次照常往下走(kCosmeticGiftSocialCheckStaleSec)。
	if (const auto staleIt = tlsGiftSocialChecks.find(playerId);
		staleIt != tlsGiftSocialChecks.end() &&
		nowUnixSec >= staleIt->second.requestedAtSec + player_appearance::kCosmeticGiftSocialCheckStaleSec)
	{
		LOG_WARN << "[PlayerAppearance] metric=cosmetic_gift_social_check_stale sender_id=" << playerId
				 << " client_request_id=" << staleIt->second.request.client_request_id()
				 << " (no answer from the friend service; the late answer will be ignored)";
		tlsGiftSocialChecks.erase(staleIt);
	}
	// 同一名玩家同时只有一次社交校验在途:同一请求重发(客户端等结果等久了)再回 pending,别的请求先不收。
	if (const auto checkIt = tlsGiftSocialChecks.find(playerId); checkIt != tlsGiftSocialChecks.end())
	{
		if (checkIt->second.request.client_request_id() != clientRequestId)
		{
			return kRateLimitExceeded;
		}
		if (checkIt->second.fingerprint != fingerprint)
		{
			return kInvalidParameter; // 同一请求号换了内容,与账本的 kMismatch 同口径
		}
		response.set_pending(true);
		return kSuccess;
	}

	auto *profile = registry.try_get<PlayerProfileComp>(player);
	if (profile == nullptr)
	{
		return static_cast<uint32_t>(kAppearanceUnavailable);
	}
	GiftSendPlan plan;
	if (const uint32_t err = PrecheckCosmeticGift(player, *profile, request, nowUnixSec, plan); err != kSuccess)
	{
		return err;
	}

	// 7 天互为好友 + 双方无拉黑:问 friend 服务(异步)。先登记在途、再发。结果回来之前什么都不扣,回调里复核之后才落账。
	const uint64_t token = tlsNextGiftSocialCheckToken++;
	tlsGiftSocialChecks[playerId] = GiftSocialCheckState{token, request, std::move(fingerprint), nowUnixSec};
	const GiftSocialChecker check =
		tlsTestHooks.giftSocialCheck ? tlsTestHooks.giftSocialCheck : GiftSocialChecker(&cosmetic_gift_remote::CheckSocial);
	const bool sent = check(playerId, request.target_player_id(),
							[playerId, token](GiftSocialVerdict verdict)
							{
								OnGiftSocialCheckDone(playerId, token, verdict);
							});
	if (!sent)
	{
		tlsGiftSocialChecks.erase(playerId);
		return static_cast<uint32_t>(kCosmeticGiftServiceUnavailable);
	}
	response.set_pending(true);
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
	// 下面两道闸都排在任何改动之前(执行器契约:回 kDefer 时不能留下半截改动)。两种状态都会自己消失:
	// 各授予函数遇到它们会回提示码,不先拦下就会被当成「授予被拒」记成终局、收件箱据此给送礼方退款,
	// 而这名玩家组件补齐 / 解冻之后本来收得下这份礼。调用方已过可改闸,这里再判一次,让这条结论不依赖调用方。
	auto &registry = tlsEcs.actorRegistry;
	if (!registry.valid(player) || !registry.all_of<PlayerProfileComp>(player))
	{
		return PlayerInboxExecResult{PlayerInboxExecKind::kDefer, 0u};
	}
	if (CheckMutabilityTip(player) != kSuccess)
	{
		return PlayerInboxExecResult{PlayerInboxExecKind::kDefer, 0u};
	}
	PlayerMailOutboxSystem::PreparedNotice notice;
	if (PrepareGiftReceivedNotice(player, decoded, notice) == PlayerMailOutboxSystem::NoticePrepare::kDefer)
	{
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
		// 上面的取值范围校验已经拦住;将来加了新标的种类却漏了这里时,按授予被拒回 kRejected(收件箱据此退款),不让这份礼凭空消失。
		err = static_cast<uint32_t>(kCosmeticGiftInvalidTarget);
		break;
	}

	// 这份礼落不到受赠方身上(确定授予不了,或已经拥有):回 kRejected,这里不记账、不退款。
	// 收件箱确认这条为 REJECTED 的同一个事务里记下欠送礼方的退款,再由它的退款循环投回送礼方的收件箱
	// (fair-monetization-v2-asset-seams.md §2.3 第 4 条);拒收原因是「已拥有」时退款原因单列(recipient_already_owned)。
	// 授予函数的失败分支都排在各自的改动之前,已拥有时什么都不改,走到这里没有半截授予。
	if (err == kSuccess && alreadyOwned)
	{
		err = static_cast<uint32_t>(kCosmeticGiftTargetAlreadyOwned);
	}
	if (err != kSuccess)
	{
		LOG_INFO << "[PlayerAppearance] metric=cosmetic_gift_credit_rejected recipient_id=" << tlsEcs.GetPlayerId(player)
				 << " sender_id=" << decoded.sender_player_id() << " gift_id=" << decoded.gift_id()
				 << " paid_diamond=" << decoded.paid_diamond() << " reason_tip=" << err
				 << " (the inbox records the refund owed to the sender when it finalizes this item)";
		return PlayerInboxExecResult{PlayerInboxExecKind::kRejected, err};
	}
	PlayerMailOutboxSystem::CommitPreparedNotice(player, notice, nowSec * 1000ULL);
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
	PlayerMailOutboxSystem::PreparedNotice notice;
	if (PrepareGiftRefundedNotice(player, decoded.gift_id(), decoded.refund_diamond(),
								  decoded.reason() == player_appearance::kCosmeticGiftRefundReasonAlreadyOwned, notice) ==
		PlayerMailOutboxSystem::NoticePrepare::kDefer)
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
		// 冻结(归属交接在途)会自己消失:记成终局拒绝的话,收件箱那一行退款发件记录在投进来时已经删掉,这笔灵石就再也回不来了。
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
	PlayerMailOutboxSystem::CommitPreparedNotice(player, notice, TimeSystem::NowMillisecondsUTC());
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
	// 号段暂缺时整条暂缓:策划要求收回必须通知到人。寄不了(没配发件密钥、待寄太多)时撤回照做、这一封不寄,已打日志:
	// 不能因为通知寄不出去就把收回卡住。
	PlayerMailOutboxSystem::PreparedNotice notice;
	if (PrepareGiftRevokedNotice(player, decoded, notice) == PlayerMailOutboxSystem::NoticePrepare::kDefer)
	{
		return PlayerInboxExecResult{PlayerInboxExecKind::kDefer, 0u};
	}
	// 永久形象被换掉时要广播给周围的人(试用中除外:他们看到的是试用形象,到期还原时再广播)。
	bool permanentAppearanceChanged = false;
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
			// 正穿着被收回的形象:当前永久形象一律视为已拥有(player_appearance::IsOwned),不换掉就等于没收回。
			// 先换成首个仍拥有的已启用形象;一件都没有就换成首个已启用的开局形象(开局形象不进拥有位、穿着即拥有,
			// 与新建角色同口径;导表校验保证至少有一个)。
			const auto &rows = CharacterAppearanceTableManager::Instance().FindAll().data();
			std::string fallbackAppearanceId;
			for (const auto &row : rows)
			{
				if (row.enabled() != 0 && row.appearance_id() != decoded.target_id_str() &&
					player_appearance::IsBitMarked(profile->appearance_owned_bits(), row.id()))
				{
					fallbackAppearanceId = row.appearance_id();
					break;
				}
			}
			for (const auto &row : rows)
			{
				if (fallbackAppearanceId.empty() && row.enabled() != 0 && row.starter_creatable() != 0 &&
					row.appearance_id() != decoded.target_id_str())
				{
					fallbackAppearanceId = row.appearance_id();
					break;
				}
			}
			if (fallbackAppearanceId.empty())
			{
				// 只在配置里一个可用的开局形象都没有时走到(导表校验本该拦住):人还穿着它,这次撤回实际上没有收回。
				LOG_ERROR << "[PlayerAppearance] metric=cosmetic_gift_revoke_no_fallback_appearance player_id=" << playerId
						  << " gift_id=" << decoded.gift_id() << " appearance_id=" << decoded.target_id_str()
						  << " (owned bit cleared, but the player still wears it: no owned or starter appearance to fall back to)";
			}
			else
			{
				// 与 SwitchAppearance 同口径:永久形象每变一次切换序号加 1(账号角色目录据此同步,存盘提交后由 OnSaveCommitted 发起)。
				profile->set_appearance_id(fallbackAppearanceId);
				profile->set_appearance_switch_seq(profile->appearance_switch_seq() + 1);
				permanentAppearanceChanged = true;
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
		if (!PlayerTravelPassSystem::RevokePremiumFromChargeback(player, decoded.target_id_u32()))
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
	PlayerMailOutboxSystem::CommitPreparedNotice(player, notice, nowSec * 1000ULL);
	LOG_WARN << "[PlayerAppearance] metric=cosmetic_gift_revoked player_id=" << playerId
			 << " gift_id=" << decoded.gift_id() << " target_kind=" << decoded.target_kind()
			 << " target_id_u32=" << decoded.target_id_u32() << " permanent_appearance=" << profile->appearance_id()
			 << " notice_request_id=" << notice.requestId;
	if (permanentAppearanceChanged &&
		!player_appearance::IsTrialActive(profile->trial_appearance_id(), profile->trial_expires_at(), nowSec))
	{
		BroadcastAppearanceChanged(player, playerId, profile->appearance_id(), /*isTrial=*/false, /*trialExpiresAt=*/0);
	}
	AppearanceStateNotify notify;
	FillInfo(player, nowSec, *notify.mutable_info());
	PushStateNotify(player, notify);
	return PlayerInboxExecResult{PlayerInboxExecKind::kApplied, 0u};
}
