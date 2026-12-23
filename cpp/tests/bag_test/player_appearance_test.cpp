// 角色形象切换（商城 10 元角色形象卡）与 1 小时免费试用（bit 位图）单测。
// 覆盖纯规则、bit 位图未知高位保留、幂等重放/错参、形象卡扣除与预留保护、1 小时试用到期自动还原与目录同步退避。

#include <google/protobuf/util/message_differencer.h>
#include <gtest/gtest.h>

#include <cstdint>
#include <limits>
#include <string>
#include <vector>

#include "engine/core/network/grpc_client_call.h" // 目录同步回调带 gRPC 状态码
#include "core/security/service_call_auth.h" // 赠礼入账回执的签名
#include "engine/core/time/system/time.h" // 赠礼结局回调按真实时钟判签发是否过期
#include "engine/core/type_define/player_guid_comp.h"
#include "engine/core/type_define/type_define.h"
#include "modules/bag/comp/player_bags_comp.h"
#include "modules/currency/comp/player_currency_comp.h"
#include "modules/currency/constants/currency.h"
#include "modules/currency/system/currency_system.h"
#include "modules/gain_block/gain_block_service.h" // 赠礼退回不算新增获得(CountsAsGain)
#include "modules/id_segment/guid_segment_registry.h" // 礼单号取自发号器的 txlog 号段
#include "proto/battle/battle_data.pb.h"
#include "proto/common/component/actor_comp.pb.h"
#include "proto/common/component/client_request_ledger_comp.pb.h"
#include "proto/common/component/currency_comp.pb.h"
#include "proto/common/component/player_comp.pb.h"
#include "proto/common/component/player_item_hold_comp.pb.h"
#include "proto/common/component/player_pet_comp.pb.h"
#include "proto/common/component/player_skill_comp.pb.h"
#include "proto/common/component/player_travel_pass_comp.pb.h"
#include "proto/common/database/player_cache.pb.h"
#include "proto/data_service/data_service.pb.h"
#include "proto/friend/friend.pb.h"
#include "proto/player_inbox/player_inbox.pb.h"
#include "proto/scene/player_activity.pb.h"
#include "proto/scene/player_appearance.pb.h"
#include "services/scene/player/comp/player_frozen_comp.h"
#include "services/scene/player/comp/player_ownership_comp.h"
#include "services/scene/player/system/appearance_rules.h"
#include "services/scene/player/system/cosmetic_gift_remote.h"
#include "services/scene/player/system/player_appearance.h"
#include "services/scene/player/system/player_mail_outbox.h"
#include "services/scene/player/system/player_travel_pass.h"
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
#include "table/code/travelpasstier_table.h"
#include "table/proto/tip/appearance_error_tip.pb.h"
#include "table/proto/tip/asset_error_tip.pb.h"
#include "table/proto/tip/common_error_tip.pb.h"
#include "table/proto/tip/pet_error_tip.pb.h"
#include "table/proto/tip/player_inbox_error_tip.pb.h"
#include "thread_context/ecs_context.h"
#include <node_config_manager.h> // 赠礼的区服发行开关

namespace
{
constexpr Guid kPlayerGuid = 960300001;
constexpr uint64_t kNowSec = 1'800'000'000ull;
constexpr uint64_t kNowMs = kNowSec * 1000ull;

TEST(PlayerAppearanceRulesTest, RuleBoundsBitStorageAndUnknownHighBitPreservation)
{
	player_appearance::Rule good{3402, 1, 3600, 3402, 1000};
	EXPECT_EQ(player_appearance::RuleProblem(good), nullptr);

	auto bad = good;
	bad.cardItemId = 0;
	EXPECT_NE(player_appearance::RuleProblem(bad), nullptr);
	bad = good;
	bad.trialDurationSeconds = 59;
	EXPECT_NE(player_appearance::RuleProblem(bad), nullptr);
	bad = good;
	bad.cardItemCount = 0;
	EXPECT_NE(player_appearance::RuleProblem(bad), nullptr);

	// 未知高位 bit(例如第 17 位 = byte 2 bit 1)在置位已知低位 bit 后必须原样保留。
	std::string bits(3, '\0');
	bits[2] = static_cast<char>(1u << 1);
	EXPECT_FALSE(player_appearance::IsTrialUsed(bits, 1));
	EXPECT_TRUE(player_appearance::MarkTrialUsed(bits, 1));
	EXPECT_TRUE(player_appearance::MarkTrialUsed(bits, 11));
	EXPECT_TRUE(player_appearance::IsTrialUsed(bits, 1));
	EXPECT_TRUE(player_appearance::IsTrialUsed(bits, 11));
	EXPECT_FALSE(player_appearance::IsTrialUsed(bits, 2));
	EXPECT_EQ(static_cast<unsigned char>(bits[0]), 0x01u); // id=1 -> bit 0
	EXPECT_EQ(static_cast<unsigned char>(bits[1]), 0x04u); // id=11 -> bit 10 (byte 1 bit 2)
	EXPECT_EQ(static_cast<unsigned char>(bits[2]), 0x02u); // 未知高位保留不变

	EXPECT_EQ(player_appearance::EffectiveAppearance("00_reference_topright_boy", "01_ice_sword_girl", kNowSec + 10, kNowSec),
			  "01_ice_sword_girl");
	EXPECT_EQ(player_appearance::EffectiveAppearance("00_reference_topright_boy", "01_ice_sword_girl", kNowSec, kNowSec),
			  "00_reference_topright_boy");

	// 永久拥有位图与切换计划四分支判定(含 card_unlockable=0 玩法专属开关)。
	std::string ownedBits(3, '\0');
	ownedBits[2] = static_cast<char>(1u << 3);
	EXPECT_TRUE(player_appearance::IsOwned(ownedBits, 2, "00_reference_topright_boy", "00_reference_topright_boy"));
	EXPECT_FALSE(player_appearance::IsOwned(ownedBits, 3, "00_reference_topright_boy", "01_ice_sword_girl"));
	EXPECT_TRUE(player_appearance::MarkOwned(ownedBits, 3));
	EXPECT_TRUE(player_appearance::IsOwned(ownedBits, 3, "00_reference_topright_boy", "01_ice_sword_girl"));
	EXPECT_EQ(static_cast<unsigned char>(ownedBits[2]), 0x08u);

	EXPECT_EQ(player_appearance::PlanSwitch(/*alreadyOwned=*/true, /*expectFreeSwitch=*/true, /*cardUnlockable=*/false),
			  player_appearance::SwitchPlan::kFreeSwitch);
	EXPECT_EQ(player_appearance::PlanSwitch(/*alreadyOwned=*/true, /*expectFreeSwitch=*/false, /*cardUnlockable=*/false),
			  player_appearance::SwitchPlan::kFreeSwitch);
	EXPECT_EQ(player_appearance::PlanSwitch(/*alreadyOwned=*/false, /*expectFreeSwitch=*/true, /*cardUnlockable=*/true),
			  player_appearance::SwitchPlan::kRefuseNotOwned);
	EXPECT_EQ(player_appearance::PlanSwitch(/*alreadyOwned=*/false, /*expectFreeSwitch=*/false, /*cardUnlockable=*/false),
			  player_appearance::SwitchPlan::kRefuseNotCardUnlockable);
	EXPECT_EQ(player_appearance::PlanSwitch(/*alreadyOwned=*/false, /*expectFreeSwitch=*/false, /*cardUnlockable=*/true),
			  player_appearance::SwitchPlan::kCardUnlock);
	EXPECT_FALSE(player_appearance::IsSeriesCompleted(0, 0));
	EXPECT_FALSE(player_appearance::IsSeriesCompleted(2, 3));
	EXPECT_TRUE(player_appearance::IsSeriesCompleted(3, 3));

	// 人物志字段合法性: 全空放行, 四项核心字段齐全(无论有无小名)放行, 半残行或仅填空白一律拒绝。
	EXPECT_TRUE(player_appearance::BiographyFieldsValid("", "", "", "", ""));
	EXPECT_TRUE(player_appearance::BiographyFieldsValid("   ", "\t", "", "\n", ""));
	EXPECT_TRUE(player_appearance::BiographyFieldsValid("陆照禾", "阿禾", "小传", "第四只碗", "正文"));
	EXPECT_TRUE(player_appearance::BiographyFieldsValid("霜见雪", "", "小传", "霜阶扫雪", "正文"));
	EXPECT_FALSE(player_appearance::BiographyFieldsValid("霜见雪", "", "", "霜阶扫雪", "正文"));
	EXPECT_FALSE(player_appearance::BiographyFieldsValid("", "小名", "", "", ""));
	EXPECT_FALSE(player_appearance::BiographyFieldsValid("星璇", "", "小传", "十八星印", "   "));
}

class PlayerAppearanceSystemTest : public testing::Test
{
protected:
	void SetUp() override
	{
		ItemTableManager::Instance().Load();
		PetTableManager::Instance().Load();
		SkillTableManager::Instance().Load();
		AppearanceSeriesTableManager::Instance().Load();
		CharacterAppearanceTableManager::Instance().Load();
		AppearanceRuleTableManager::Instance().Load();
		PetCosmeticTableManager::Instance().Load();
		SkillVfxCosmeticTableManager::Instance().Load();
		CosmeticShowcaseTableManager::Instance().Load();
		SpiritShopGoodsTableManager::Instance().Load();
		TravelPassSeasonTableManager::Instance().Load();
		TravelPassTierTableManager::Instance().Load();
		ASSERT_TRUE(PlayerAppearanceSystem::ValidateTables());

		const auto &ruleRow = *AppearanceRuleTableManager::Instance().FindAll().data().begin();
		cardItemId = ruleRow.card_item_id();
		cardCount = ruleRow.card_item_count();
		trialDurationSec = ruleRow.trial_duration_seconds();

		PlayerAppearanceSystem::ResetTestState();
		PlayerAppearanceSystem::TestHooks hooks;
		hooks.directorySync = [this](const data_service::UpdateRoleAppearanceRequest &req,
									 PlayerAppearanceSystem::DirectorySyncDone done)
		{
			if (!acceptDirectorySend)
			{
				return false;
			}
			dirSyncRequests.push_back(req);
			pendingDirSyncDone = std::move(done);
			return true;
		};
		hooks.broadcast = [this](entt::entity /*p*/, const ActorAppearanceChangedS2C &msg)
		{
			broadcasts.push_back(msg);
		};
		hooks.notify = [this](entt::entity /*p*/, const AppearanceStateNotify &n)
		{
			stateNotifies.push_back(n);
		};
		hooks.save = [this](entt::entity /*p*/, const char *reason)
		{
			saveReasons.emplace_back(reason);
		};
		PlayerAppearanceSystem::SetTestHooks(std::move(hooks));

		player = CreatePlayer(kPlayerGuid, "00_reference_topright_boy", 2);
		PlayerAppearanceSystem::OnPlayerLoaded(player, kNowSec);
		// 载入对账的那一次目录同步在夹具里直接确认掉,各用例从「目录已对齐、没有待同步条目」起步。
		ASSERT_EQ(dirSyncRequests.size(), 1u);
		EXPECT_EQ(dirSyncRequests[0].player_id(), kPlayerGuid);
		EXPECT_EQ(dirSyncRequests[0].appearance_id(), "00_reference_topright_boy");
		ReplyDirectorySync(/*callOk=*/true);
		dirSyncRequests.clear();
	}

	void TearDown() override
	{
		PlayerAppearanceSystem::ResetTestState();
		tlsEcs.playerList.erase(kPlayerGuid);
		if (tlsEcs.actorRegistry.valid(player))
		{
			tlsEcs.actorRegistry.destroy(player);
		}
	}

	entt::entity CreatePlayer(Guid guid, const std::string &appearanceId, uint32_t cards)
	{
		const auto entity = tlsEcs.actorRegistry.create();
		tlsEcs.actorRegistry.emplace<PlayerGuidComp>(entity, guid);
		auto &epoch = tlsEcs.actorRegistry.emplace<PlayerOwnerEpochComp>(entity);
		epoch.epoch = 1;
		auto &profile = tlsEcs.actorRegistry.emplace<PlayerProfileComp>(entity);
		profile.set_appearance_id(appearanceId);
		auto &bags = tlsEcs.actorRegistry.emplace<PlayerBagsComp>(entity);
		bags.bags[kInventory].SetCapacityForRestore(40);
		if (cards > 0)
		{
			bags.bags[kInventory].InsertItemForRestore((uint64_t{1} << 60) + 8801, cardItemId, cards, 0);
		}
		tlsEcs.actorRegistry.emplace<PlayerItemHoldComp>(entity);
		tlsEcs.actorRegistry.emplace<PlayerUint64Comp>(entity);
		auto &currency = tlsEcs.actorRegistry.emplace<CurrencyComp>(entity);
		while (currency.values_size() < static_cast<int>(kCurrencyMax))
		{
			currency.add_values(0);
		}
		tlsEcs.actorRegistry.emplace<PlayerCurrencyComp>(entity);
		tlsEcs.actorRegistry.emplace<ClientRequestLedgerComp>(entity);
		auto &lvl = tlsEcs.actorRegistry.emplace<LevelComp>(entity);
		lvl.set_level(20);
		tlsEcs.actorRegistry.emplace<PlayerTravelPassComp>(entity);
		tlsEcs.playerList.emplace(guid, entity);
		return entity;
	}

	PlayerAllData SnapshotCurrent() const
	{
		PlayerAllData all;
		*all.mutable_player_database_data()->mutable_profile_component() = tlsEcs.actorRegistry.get<PlayerProfileComp>(player);
		return all;
	}

	uint64_t CardCountInBag() const
	{
		return tlsEcs.actorRegistry.get<PlayerBagsComp>(player).bags[kInventory].GetTotalItemCount(cardItemId);
	}

	// 回掉在途的那一次目录同步。callOk = false 模拟瞬时失败(data_service 不可达,没有回包)。
	void ReplyDirectorySync(bool callOk)
	{
		CompleteDirectorySync(callOk ? kGrpcStatusOk : kGrpcStatusUnavailable);
	}

	// 按给定的 gRPC 状态码回掉在途的那一次目录同步;非 OK 时没有回包。
	// 先把回调取出来再调:回调里可能当场发出下一次同步,传输钩子会重新填 pendingDirSyncDone。
	void CompleteDirectorySync(uint32_t grpcStatusCode)
	{
		ASSERT_TRUE(static_cast<bool>(pendingDirSyncDone));
		const PlayerAppearanceSystem::DirectorySyncDone done = std::move(pendingDirSyncDone);
		pendingDirSyncDone = nullptr;
		GrpcCallOutcome outcome;
		outcome.code = grpcStatusCode;
		data_service::UpdateRoleAppearanceResponse reply;
		done(outcome, outcome.ok() ? &reply : nullptr);
	}

	uint32_t cardItemId{0};
	uint32_t cardCount{0};
	uint32_t trialDurationSec{0};
	entt::entity player{entt::null};
	bool acceptDirectorySend{true};
	std::vector<data_service::UpdateRoleAppearanceRequest> dirSyncRequests;
	PlayerAppearanceSystem::DirectorySyncDone pendingDirSyncDone;
	std::vector<ActorAppearanceChangedS2C> broadcasts;
	std::vector<AppearanceStateNotify> stateNotifies;
	std::vector<std::string> saveReasons;
};

TEST_F(PlayerAppearanceSystemTest, SwitchConsumesCardIsIdempotentAndSyncsDirectoryOnSaveCommit)
{
	SwitchAppearanceRequest req;
	req.set_client_request_id(1001);
	req.set_appearance_id("01_ice_sword_girl");
	SwitchAppearanceResponse resp;
	ASSERT_EQ(PlayerAppearanceSystem::SwitchAppearance(player, req, kNowSec, resp), kSuccess);
	EXPECT_FALSE(resp.replayed());
	EXPECT_EQ(resp.info().permanent_appearance_id(), "01_ice_sword_girl");
	EXPECT_EQ(resp.info().active_appearance_id(), "01_ice_sword_girl");
	EXPECT_EQ(resp.info().owned_card_count(), 1u);
	EXPECT_EQ(CardCountInBag(), 1u);
	ASSERT_EQ(broadcasts.size(), 1u);
	EXPECT_EQ(broadcasts[0].appearance_id(), "01_ice_sword_girl");
	EXPECT_FALSE(broadcasts[0].is_trial());

	// 同键同参重放:不再扣卡,直接回 replayed = true。
	SwitchAppearanceResponse replayResp;
	ASSERT_EQ(PlayerAppearanceSystem::SwitchAppearance(player, req, kNowSec + 1, replayResp), kSuccess);
	EXPECT_TRUE(replayResp.replayed());
	EXPECT_EQ(CardCountInBag(), 1u);

	// 同键换参:拒绝并零副作用。
	SwitchAppearanceRequest mismatchReq;
	mismatchReq.set_client_request_id(1001);
	mismatchReq.set_appearance_id("02_fire_talisman_boy");
	SwitchAppearanceResponse mismatchResp;
	EXPECT_EQ(PlayerAppearanceSystem::SwitchAppearance(player, mismatchReq, kNowSec + 2, mismatchResp), kInvalidParameter);
	EXPECT_EQ(CardCountInBag(), 1u);

	// 切回已是当前永久形象被拒;无效形象被拒。
	SwitchAppearanceRequest sameReq;
	sameReq.set_client_request_id(1002);
	sameReq.set_appearance_id("01_ice_sword_girl");
	EXPECT_EQ(PlayerAppearanceSystem::SwitchAppearance(player, sameReq, kNowSec + 3, resp),
			  static_cast<uint32_t>(kAppearanceAlreadyCurrent));
	for (const char *removedId : {"30_han_xiangzi", "08_alchemy_prodigy_boy", "04_mountain_guardian_boy", "17_ghost_script_calligrapher_boy"})
	{
		SwitchAppearanceRequest invalidReq;
		invalidReq.set_client_request_id(1003);
		invalidReq.set_appearance_id(removedId);
		EXPECT_EQ(PlayerAppearanceSystem::SwitchAppearance(player, invalidReq, kNowSec + 3, resp),
				  static_cast<uint32_t>(kAppearanceInvalid));
	}

	// 存盘提交后触发选角目录外观同步;瞬时失败由 Tick 退避重试。
	acceptDirectorySend = false;
	PlayerAppearanceSystem::OnSaveCommitted(kPlayerGuid, SnapshotCurrent(), kNowMs + 50);
	EXPECT_TRUE(dirSyncRequests.empty());
	acceptDirectorySend = true;
	PlayerAppearanceSystem::Tick(kNowSec + 3, kNowMs + 5'000);
	ASSERT_EQ(dirSyncRequests.size(), 1u);
	EXPECT_EQ(dirSyncRequests[0].player_id(), kPlayerGuid);
	EXPECT_EQ(dirSyncRequests[0].appearance_id(), "01_ice_sword_girl");
	data_service::UpdateRoleAppearanceResponse dirReply;
	dirReply.set_updated(true);
	pendingDirSyncDone(GrpcCallOutcome{}, &dirReply);
}

// 载入对账:每次载入拿已提交外观请目录对一次;只发一次,发不出去、调用失败都不重试(下次载入再对)。
TEST_F(PlayerAppearanceSystemTest, LoadReconcilesDirectoryOnceWithoutRetry)
{
	// 发不出去(没有就绪的 data_service):条目当场结清,之后的节拍不补发。
	acceptDirectorySend = false;
	PlayerAppearanceSystem::OnPlayerLoaded(player, kNowSec);
	acceptDirectorySend = true;
	PlayerAppearanceSystem::Tick(kNowSec + 60, std::numeric_limits<uint64_t>::max());
	EXPECT_TRUE(dirSyncRequests.empty());

	// 发出去了但调用失败:同样不重试。
	PlayerAppearanceSystem::OnPlayerLoaded(player, kNowSec);
	ASSERT_EQ(dirSyncRequests.size(), 1u);
	EXPECT_EQ(dirSyncRequests[0].player_id(), kPlayerGuid);
	EXPECT_EQ(dirSyncRequests[0].appearance_id(), "00_reference_topright_boy");
	ReplyDirectorySync(/*callOk=*/false);
	PlayerAppearanceSystem::Tick(kNowSec + 60, std::numeric_limits<uint64_t>::max());
	EXPECT_EQ(dirSyncRequests.size(), 1u);
}

// 改了永久外观、目录同步还没被确认玩家就下线(实体销毁):条目留着,重试到 data_service 确认为止。
// 以前实体一销毁条目就删,目录副本从此停在旧外观上,没有任何路径再补。
TEST_F(PlayerAppearanceSystemTest, CommittedSwitchKeepsSyncingDirectoryAfterPlayerDestroyed)
{
	SwitchAppearanceRequest req;
	req.set_client_request_id(1101);
	req.set_appearance_id("01_ice_sword_girl");
	SwitchAppearanceResponse resp;
	ASSERT_EQ(PlayerAppearanceSystem::SwitchAppearance(player, req, kNowSec, resp), kSuccess);

	acceptDirectorySend = false;
	PlayerAppearanceSystem::OnSaveCommitted(kPlayerGuid, SnapshotCurrent(), kNowMs);
	EXPECT_TRUE(dirSyncRequests.empty());

	PlayerAppearanceSystem::OnPlayerDestroyed(kPlayerGuid);

	acceptDirectorySend = true;
	PlayerAppearanceSystem::Tick(kNowSec + 3, kNowMs + 5'000);
	ASSERT_EQ(dirSyncRequests.size(), 1u);
	EXPECT_EQ(dirSyncRequests[0].appearance_id(), "01_ice_sword_girl");

	// 调用失败:继续退避重试。回调按真实时钟排下一次,这里用最大时刻让它到期。
	ReplyDirectorySync(/*callOk=*/false);
	PlayerAppearanceSystem::Tick(kNowSec + 10, std::numeric_limits<uint64_t>::max());
	ASSERT_EQ(dirSyncRequests.size(), 2u);
	EXPECT_EQ(dirSyncRequests[1].appearance_id(), "01_ice_sword_girl");

	// 确认之后条目结清,不再发。
	ReplyDirectorySync(/*callOk=*/true);
	PlayerAppearanceSystem::Tick(kNowSec + 100, std::numeric_limits<uint64_t>::max());
	EXPECT_EQ(dirSyncRequests.size(), 2u);
}

// 载入对账的那一次还在途时提交了新外观:条目升级为「重试到确认」,对账那一次失败之后照样退避重试新目标。
TEST_F(PlayerAppearanceSystemTest, SwitchCommittedDuringLoadReconcileIsRetriedUntilAcked)
{
	PlayerAppearanceSystem::OnPlayerLoaded(player, kNowSec);
	ASSERT_EQ(dirSyncRequests.size(), 1u);

	SwitchAppearanceRequest req;
	req.set_client_request_id(1201);
	req.set_appearance_id("01_ice_sword_girl");
	SwitchAppearanceResponse resp;
	ASSERT_EQ(PlayerAppearanceSystem::SwitchAppearance(player, req, kNowSec, resp), kSuccess);
	PlayerAppearanceSystem::OnSaveCommitted(kPlayerGuid, SnapshotCurrent(), kNowMs);
	EXPECT_EQ(dirSyncRequests.size(), 1u) << "一名玩家同一时刻只有一次在途同步";

	// 对账那一次失败了:条目已带着变更提交的目标,不能按「只发一次」结清,要退避重试。
	ReplyDirectorySync(/*callOk=*/false);
	PlayerAppearanceSystem::Tick(kNowSec + 10, std::numeric_limits<uint64_t>::max());
	ASSERT_EQ(dirSyncRequests.size(), 2u);
	EXPECT_EQ(dirSyncRequests[1].appearance_id(), "01_ice_sword_girl");
	ReplyDirectorySync(/*callOk=*/true);
}

// data_service 确定性地拒了同步(参数非法、调用证明不符):重试不会变好,条目结清,之后的节拍不再发。
// 以前对任何失败都退避重试,密钥配错时条目到进程重启都不结清,每条每 30 秒一次 RPC 加一行日志。
TEST_F(PlayerAppearanceSystemTest, DirectorySyncRejectedByDataServiceIsAbandoned)
{
	for (const uint32_t rejectedCode : {kGrpcStatusInvalidArgument, kGrpcStatusPermissionDenied})
	{
		PlayerAllData committed = SnapshotCurrent();
		const std::string appearanceId = "committed_" + std::to_string(rejectedCode);
		committed.mutable_player_database_data()->mutable_profile_component()->set_appearance_id(appearanceId);
		PlayerAppearanceSystem::OnSaveCommitted(kPlayerGuid, committed, kNowMs);
		ASSERT_EQ(dirSyncRequests.size(), 1u) << "grpc_status=" << rejectedCode;
		EXPECT_EQ(dirSyncRequests[0].appearance_id(), appearanceId);

		CompleteDirectorySync(rejectedCode);
		PlayerAppearanceSystem::Tick(kNowSec + 100, std::numeric_limits<uint64_t>::max());
		EXPECT_EQ(dirSyncRequests.size(), 1u) << "abandoned, not retried: grpc_status=" << rejectedCode;
		dirSyncRequests.clear();
	}
}

// data_service 回 Aborted:它可能已把目录写成一个没复核上的值,要求重放。载入对账的条目也升级为重试到确认 ——
// 存档新值那一次提交的触发可能早已被确认,没人会再来改。
TEST_F(PlayerAppearanceSystemTest, LoadReconcileAbortedByDataServiceIsRetriedUntilAcked)
{
	PlayerAppearanceSystem::OnPlayerLoaded(player, kNowSec);
	ASSERT_EQ(dirSyncRequests.size(), 1u);

	CompleteDirectorySync(kGrpcStatusAborted);
	PlayerAppearanceSystem::Tick(kNowSec + 10, std::numeric_limits<uint64_t>::max());
	ASSERT_EQ(dirSyncRequests.size(), 2u) << "an aborted reconcile is replayed";
	EXPECT_EQ(dirSyncRequests[1].appearance_id(), "00_reference_topright_boy");

	ReplyDirectorySync(/*callOk=*/true);
	PlayerAppearanceSystem::Tick(kNowSec + 100, std::numeric_limits<uint64_t>::max());
	EXPECT_EQ(dirSyncRequests.size(), 2u);
}

// 在途那一次被确定性拒绝时,期间又提交了新外观:被拒的是旧目标,新目标立即改发,确认后结清。
TEST_F(PlayerAppearanceSystemTest, RejectedInFlightSyncStillSendsTheNewerTarget)
{
	PlayerAppearanceSystem::OnPlayerLoaded(player, kNowSec);
	ASSERT_EQ(dirSyncRequests.size(), 1u);

	PlayerAllData committed = SnapshotCurrent();
	committed.mutable_player_database_data()->mutable_profile_component()->set_appearance_id("01_ice_sword_girl");
	PlayerAppearanceSystem::OnSaveCommitted(kPlayerGuid, committed, kNowMs);
	EXPECT_EQ(dirSyncRequests.size(), 1u) << "一名玩家同一时刻只有一次在途同步";

	CompleteDirectorySync(kGrpcStatusInvalidArgument);
	ASSERT_EQ(dirSyncRequests.size(), 2u);
	EXPECT_EQ(dirSyncRequests[1].appearance_id(), "01_ice_sword_girl");
	ReplyDirectorySync(/*callOk=*/true);
	PlayerAppearanceSystem::Tick(kNowSec + 100, std::numeric_limits<uint64_t>::max());
	EXPECT_EQ(dirSyncRequests.size(), 2u);
}

TEST_F(PlayerAppearanceSystemTest, TrialBitStorageOverwriteExpiryAndCancel)
{
	StartAppearanceTrialRequest req;
	req.set_client_request_id(2001);
	req.set_appearance_id("02_fire_talisman_boy");
	StartAppearanceTrialResponse resp;
	ASSERT_EQ(PlayerAppearanceSystem::StartTrial(player, req, kNowSec, resp), kSuccess);
	EXPECT_FALSE(resp.replayed());
	EXPECT_EQ(resp.info().permanent_appearance_id(), "00_reference_topright_boy");
	EXPECT_EQ(resp.info().active_appearance_id(), "02_fire_talisman_boy");
	EXPECT_EQ(resp.info().trial_appearance_id(), "02_fire_talisman_boy");
	EXPECT_EQ(resp.info().trial_expires_at(), kNowSec + trialDurationSec);
	EXPECT_EQ(PlayerAppearanceSystem::EffectiveAppearanceId(player, kNowSec + 10), "02_fire_talisman_boy");
	EXPECT_EQ(CardCountInBag(), 2u); // 免费试用不扣卡

	// 同一形象不可二次试用(新请求键)。
	StartAppearanceTrialRequest secondReq;
	secondReq.set_client_request_id(2002);
	secondReq.set_appearance_id("02_fire_talisman_boy");
	EXPECT_EQ(PlayerAppearanceSystem::StartTrial(player, secondReq, kNowSec + 20, resp),
			  static_cast<uint32_t>(kAppearanceTrialAlreadyUsed));

	// 1 小时到期后 Tick 自动还原永久形象并推 AppearanceStateNotify(trial_expired=true)。
	PlayerAppearanceSystem::Tick(kNowSec + trialDurationSec, (kNowSec + trialDurationSec) * 1000ull);
	EXPECT_EQ(PlayerAppearanceSystem::EffectiveAppearanceId(player, kNowSec + trialDurationSec),
			  "00_reference_topright_boy");
	ASSERT_EQ(stateNotifies.size(), 1u);
	EXPECT_TRUE(stateNotifies[0].trial_expired());
	EXPECT_TRUE(stateNotifies[0].info().trial_appearance_id().empty());

	// 试用另一个未试用形象后可手动提前取消。
	StartAppearanceTrialRequest anotherReq;
	anotherReq.set_client_request_id(2003);
	anotherReq.set_appearance_id("09_bamboo_archer_girl");
	ASSERT_EQ(PlayerAppearanceSystem::StartTrial(player, anotherReq, kNowSec + trialDurationSec + 5, resp), kSuccess);
	PlayerAppearanceInfo cancelInfo;
	ASSERT_EQ(PlayerAppearanceSystem::CancelTrial(player, kNowSec + trialDurationSec + 10, cancelInfo), kSuccess);
	EXPECT_TRUE(cancelInfo.trial_appearance_id().empty());
	EXPECT_EQ(cancelInfo.active_appearance_id(), "00_reference_topright_boy");
	// 再次取消应报无生效试用。
	EXPECT_EQ(PlayerAppearanceSystem::CancelTrial(player, kNowSec + trialDurationSec + 11, cancelInfo),
			  static_cast<uint32_t>(kAppearanceNoActiveTrial));
}

TEST_F(PlayerAppearanceSystemTest, RejectsWhenNoCardOrFrozen)
{
	// 扣光形象卡后再切换报 kAppearanceNoCard。
	auto &bags = tlsEcs.actorRegistry.get<PlayerBagsComp>(player);
	bags.bags[kInventory].RemoveItems({{cardItemId, 2}});
	SwitchAppearanceRequest req;
	req.set_client_request_id(3001);
	req.set_appearance_id("05_celestial_musician_girl");
	SwitchAppearanceResponse resp;
	EXPECT_EQ(PlayerAppearanceSystem::SwitchAppearance(player, req, kNowSec, resp),
			  static_cast<uint32_t>(kAppearanceNoCard));

	// 冻结时试用也拒绝。
	tlsEcs.actorRegistry.emplace<PlayerFrozenComp>(player);
	StartAppearanceTrialRequest trialReq;
	trialReq.set_client_request_id(3002);
	trialReq.set_appearance_id("05_celestial_musician_girl");
	StartAppearanceTrialResponse trialResp;
	EXPECT_EQ(PlayerAppearanceSystem::StartTrial(player, trialReq, kNowSec, trialResp),
			  static_cast<uint32_t>(kAppearanceFrozen));
}

TEST_F(PlayerAppearanceSystemTest, PermanentWardrobeFreeSwitchFailClosedAndUnknownHighBits)
{
	// 预置未知高位 bit,确认只读 FillInfo 隐式把当前永久形象并入响应但不回写持久化字段。
	auto &profile = tlsEcs.actorRegistry.get<PlayerProfileComp>(player);
	std::string seedBits(32, '\0');
	seedBits[31] = static_cast<char>(1u << 1);
	profile.set_appearance_owned_bits(seedBits);

	PlayerAppearanceInfo initialInfo;
	PlayerAppearanceSystem::FillInfo(player, kNowSec, initialInfo);
	EXPECT_EQ(profile.appearance_owned_bits(), seedBits); // 只读不脏写
	EXPECT_TRUE(player_appearance::IsBitMarked(initialInfo.owned_bits(), 2));
	EXPECT_EQ(static_cast<unsigned char>(initialInfo.owned_bits()[31]), 0x02u);
	ASSERT_EQ(initialInfo.appearances_size(), 241);
	for (const auto &entry : initialInfo.appearances())
	{
		// 20_star_formation_master_girl(id=11) 为五行试炼志 M901 专属形象(card_unlockable=0)，其余 40 项支持形象卡解锁。
		EXPECT_EQ(entry.card_unlockable(), entry.appearance_id() != "20_star_formation_master_girl");
		EXPECT_EQ(entry.owned(), entry.appearance_id() == "00_reference_topright_boy");
	}

	// expect_free_switch=true 指向未拥有形象:fail-closed 拒绝,0 扣卡。
	SwitchAppearanceRequest failClosedReq;
	failClosedReq.set_client_request_id(4001);
	failClosedReq.set_appearance_id("02_fire_talisman_boy");
	failClosedReq.set_expect_free_switch(true);
	SwitchAppearanceResponse resp;
	EXPECT_EQ(PlayerAppearanceSystem::SwitchAppearance(player, failClosedReq, kNowSec, resp),
			  static_cast<uint32_t>(kAppearanceNotOwned));
	EXPECT_EQ(CardCountInBag(), 2u);

	// 扣 1 张卡买断解锁 02_fire_talisman_boy:旧永久 00 与新 02 同时入衣柜,且未知高位保留。
	SwitchAppearanceRequest unlockReq;
	unlockReq.set_client_request_id(4002);
	unlockReq.set_appearance_id("02_fire_talisman_boy");
	unlockReq.set_expect_free_switch(false);
	ASSERT_EQ(PlayerAppearanceSystem::SwitchAppearance(player, unlockReq, kNowSec + 1, resp), kSuccess);
	EXPECT_EQ(CardCountInBag(), 1u);
	EXPECT_TRUE(player_appearance::IsBitMarked(profile.appearance_owned_bits(), 2));
	EXPECT_TRUE(player_appearance::IsBitMarked(profile.appearance_owned_bits(), 4));
	EXPECT_EQ(static_cast<unsigned char>(profile.appearance_owned_bits()[31]), 0x02u);

	// 同键改 expect_free_switch 必须判定参数不匹配。
	SwitchAppearanceRequest flippedReq = unlockReq;
	flippedReq.set_expect_free_switch(true);
	EXPECT_EQ(PlayerAppearanceSystem::SwitchAppearance(player, flippedReq, kNowSec + 2, resp), kInvalidParameter);

	// 扣光背包剩余形象卡,验证已拥有形象双向免费切换(expect_free_switch=true/false 均 0 扣卡)。
	auto &bags = tlsEcs.actorRegistry.get<PlayerBagsComp>(player);
	bags.bags[kInventory].RemoveItems({{cardItemId, 1}});
	ASSERT_EQ(CardCountInBag(), 0u);

	// 对已拥有的非当前形象发起试用应拒并返回 kAppearanceAlreadyOwned,不污染试用位图。
	StartAppearanceTrialRequest ownedTrialReq;
	ownedTrialReq.set_client_request_id(4003);
	ownedTrialReq.set_appearance_id("00_reference_topright_boy");
	StartAppearanceTrialResponse ownedTrialResp;
	EXPECT_EQ(PlayerAppearanceSystem::StartTrial(player, ownedTrialReq, kNowSec + 3, ownedTrialResp),
			  static_cast<uint32_t>(kAppearanceAlreadyOwned));
	EXPECT_TRUE(profile.appearance_trial_used_bits().empty());

	// 0 卡免费切回 00_reference_topright_boy。
	SwitchAppearanceRequest freeBackReq;
	freeBackReq.set_client_request_id(4004);
	freeBackReq.set_appearance_id("00_reference_topright_boy");
	freeBackReq.set_expect_free_switch(true);
	ASSERT_EQ(PlayerAppearanceSystem::SwitchAppearance(player, freeBackReq, kNowSec + 4, resp), kSuccess);
	EXPECT_EQ(resp.info().permanent_appearance_id(), "00_reference_topright_boy");
	EXPECT_EQ(CardCountInBag(), 0u);

	// 0 卡且 expect_free_switch=false 再次切到已拥有的 02_fire_talisman_boy,同样走免费分支。
	SwitchAppearanceRequest freeForwardReq;
	freeForwardReq.set_client_request_id(4005);
	freeForwardReq.set_appearance_id("02_fire_talisman_boy");
	freeForwardReq.set_expect_free_switch(false);
	ASSERT_EQ(PlayerAppearanceSystem::SwitchAppearance(player, freeForwardReq, kNowSec + 5, resp), kSuccess);
	EXPECT_EQ(resp.info().permanent_appearance_id(), "02_fire_talisman_boy");
	EXPECT_EQ(CardCountInBag(), 0u);
}

TEST_F(PlayerAppearanceSystemTest, GrantAppearanceIsIdempotentAndPreservesActiveAndTrial)
{
	// 正在试用 03_lotus_healer_girl 时,内部授形 05_celestial_musician_girl 不中断试用也不改变当前永久形象。
	StartAppearanceTrialRequest trialReq;
	trialReq.set_client_request_id(5001);
	trialReq.set_appearance_id("03_lotus_healer_girl");
	StartAppearanceTrialResponse trialResp;
	ASSERT_EQ(PlayerAppearanceSystem::StartTrial(player, trialReq, kNowSec, trialResp), kSuccess);
	const size_t savesBefore = saveReasons.size();
	const size_t notifiesBefore = stateNotifies.size();

	bool alreadyOwned = true;
	ASSERT_EQ(PlayerAppearanceSystem::GrantAppearance(player, "05_celestial_musician_girl", kNowSec + 1, &alreadyOwned),
			  kSuccess);
	EXPECT_FALSE(alreadyOwned);
	EXPECT_EQ(saveReasons.size(), savesBefore + 1);
	EXPECT_EQ(stateNotifies.size(), notifiesBefore + 1);
	EXPECT_FALSE(stateNotifies.back().trial_expired());
	EXPECT_EQ(stateNotifies.back().info().permanent_appearance_id(), "00_reference_topright_boy");
	EXPECT_EQ(stateNotifies.back().info().active_appearance_id(), "03_lotus_healer_girl");

	// 重复授形幂等无副作用。
	ASSERT_EQ(PlayerAppearanceSystem::GrantAppearance(player, "05_celestial_musician_girl", kNowSec + 2, &alreadyOwned),
			  kSuccess);
	EXPECT_TRUE(alreadyOwned);
	EXPECT_EQ(saveReasons.size(), savesBefore + 1);
	EXPECT_EQ(stateNotifies.size(), notifiesBefore + 1);

	// 扣光卡后可凭授形结果免费切到 05_celestial_musician_girl。
	auto &bags = tlsEcs.actorRegistry.get<PlayerBagsComp>(player);
	bags.bags[kInventory].RemoveItems({{cardItemId, 2}});
	SwitchAppearanceRequest freeSwitchReq;
	freeSwitchReq.set_client_request_id(5002);
	freeSwitchReq.set_appearance_id("05_celestial_musician_girl");
	freeSwitchReq.set_expect_free_switch(true);
	SwitchAppearanceResponse switchResp;
	ASSERT_EQ(PlayerAppearanceSystem::SwitchAppearance(player, freeSwitchReq, kNowSec + 3, switchResp), kSuccess);
	EXPECT_EQ(switchResp.info().permanent_appearance_id(), "05_celestial_musician_girl");
	EXPECT_TRUE(switchResp.info().trial_appearance_id().empty());
}

TEST_F(PlayerAppearanceSystemTest, SeriesProgressTracksOwnershipIgnoresTrialsAndCompletesSeries)
{
	// 初始仅拥有 00_reference_topright_boy(留灯院旧友 1/3), 其余四册 0/3、0/2、名著纯 Q 集 0/16、名著新春招财集 0/16。
	PlayerAppearanceInfo info;
	PlayerAppearanceSystem::FillInfo(player, kNowSec, info);
	ASSERT_EQ(info.series_progress_size(), 9);
	EXPECT_EQ(info.series_progress(0).series_id(), 1u);
	EXPECT_EQ(info.series_progress(0).series_key(), "lantern_courtyard");
	EXPECT_EQ(info.series_progress(0).owned_count(), 1u);
	EXPECT_EQ(info.series_progress(0).total_count(), 3u);
	EXPECT_FALSE(info.series_progress(0).completed());
	EXPECT_EQ(info.series_progress(0).member_appearance_ids_size(), 3);
	EXPECT_EQ(info.series_progress(1).series_id(), 2u);
	EXPECT_EQ(info.series_progress(1).owned_count(), 0u);
	EXPECT_EQ(info.series_progress(1).total_count(), 3u);
	EXPECT_EQ(info.series_progress(2).series_id(), 3u);
	EXPECT_EQ(info.series_progress(2).owned_count(), 0u);
	EXPECT_EQ(info.series_progress(2).total_count(), 2u);
	EXPECT_EQ(info.series_progress(3).series_id(), 4u);
	EXPECT_EQ(info.series_progress(3).series_key(), "classics_pure_q_heroes");
	EXPECT_EQ(info.series_progress(3).owned_count(), 0u);
	EXPECT_EQ(info.series_progress(3).total_count(), 16u);
	EXPECT_EQ(info.series_progress(4).series_id(), 5u);
	EXPECT_EQ(info.series_progress(4).series_key(), "classics_pure_q_spring_fortune");
	EXPECT_EQ(info.series_progress(4).owned_count(), 0u);
	EXPECT_EQ(info.series_progress(4).total_count(), 16u);
	for (int sIdx = 5; sIdx <= 8; ++sIdx)
	{
		EXPECT_EQ(info.series_progress(sIdx).owned_count(), 0u);
		EXPECT_EQ(info.series_progress(sIdx).total_count(), 50u);
	}

	// 试用同系列成员 09_bamboo_archer_girl 绝不计入系列拥有进度。
	StartAppearanceTrialRequest trialReq;
	trialReq.set_client_request_id(6001);
	trialReq.set_appearance_id("09_bamboo_archer_girl");
	StartAppearanceTrialResponse trialResp;
	ASSERT_EQ(PlayerAppearanceSystem::StartTrial(player, trialReq, kNowSec + 1, trialResp), kSuccess);
	EXPECT_EQ(trialResp.info().series_progress(0).owned_count(), 1u);
	EXPECT_FALSE(trialResp.info().series_progress(0).completed());

	// 消耗形象卡解锁 09_bamboo_archer_girl -> 2/3, 仍未集齐。
	SwitchAppearanceRequest unlockReq;
	unlockReq.set_client_request_id(6002);
	unlockReq.set_appearance_id("09_bamboo_archer_girl");
	SwitchAppearanceResponse switchResp;
	ASSERT_EQ(PlayerAppearanceSystem::SwitchAppearance(player, unlockReq, kNowSec + 2, switchResp), kSuccess);
	EXPECT_EQ(switchResp.info().series_progress(0).owned_count(), 2u);
	EXPECT_FALSE(switchResp.info().series_progress(0).completed());

	// 内部授形 10_crimson_spear_girl -> 留灯院旧友 3/3 集齐点亮印章与合篇。
	ASSERT_EQ(PlayerAppearanceSystem::GrantAppearance(player, "10_crimson_spear_girl", kNowSec + 3), kSuccess);
	ASSERT_FALSE(stateNotifies.empty());
	const auto &completedSeries = stateNotifies.back().info().series_progress(0);
	EXPECT_EQ(completedSeries.owned_count(), 3u);
	EXPECT_EQ(completedSeries.total_count(), 3u);
	EXPECT_TRUE(completedSeries.completed());
	// 印章名与合篇篇名由客户端按 series_id 查 AppearanceSeries 表（行 1 = 留灯院旧友）。
	EXPECT_EQ(completedSeries.series_id(), 1u);
	EXPECT_EQ(completedSeries.series_key(), "lantern_courtyard");
	EXPECT_EQ(stateNotifies.back().info().series_progress(1).owned_count(), 0u);
	EXPECT_EQ(stateNotifies.back().info().series_progress(2).owned_count(), 0u);
}

TEST_F(PlayerAppearanceSystemTest, AllNineActiveAppearancesHaveCompleteBiographiesWithoutRemovedName)
{
	EXPECT_TRUE(PlayerAppearanceSystem::ValidateTables());
	const auto &rows = CharacterAppearanceTableManager::Instance().FindAll().data();
	ASSERT_EQ(rows.size(), 241);
	uint32_t withBiography = 0;
	for (const auto &row : rows)
	{
		if (row.enabled() == 0)
		{
			continue;
		}
		EXPECT_TRUE(player_appearance::BiographyFieldsValid(
			row.archive_name(),
			row.nickname(),
			row.biography_summary(),
			row.story_title(),
			row.story_body()))
			<< "id=" << row.id();
		EXPECT_FALSE(row.archive_name().empty()) << "id=" << row.id();
		EXPECT_FALSE(row.biography_summary().empty()) << "id=" << row.id();
		EXPECT_FALSE(row.story_title().empty()) << "id=" << row.id();
		EXPECT_FALSE(row.story_body().empty()) << "id=" << row.id();
		EXPECT_EQ(row.biography_summary().find("闻砚生"), std::string::npos) << "id=" << row.id();
		EXPECT_EQ(row.story_body().find("闻砚生"), std::string::npos) << "id=" << row.id();
		++withBiography;
	}
	EXPECT_EQ(withBiography, 241u);
	EXPECT_EQ(PetCosmeticTableManager::Instance().FindAll().data().size(), 47u);
}

TEST(PlayerAppearanceRulesTest, PetAndSkillCosmeticBitmapsTintAndSpeciesRules)
{
	std::string petBits(8, '\0');
	petBits[7] = static_cast<char>(1u << 4); // 未知高位保留
	EXPECT_FALSE(player_appearance::IsPetCosmeticOwned(petBits, 1));
	EXPECT_TRUE(player_appearance::MarkPetCosmeticOwned(petBits, 1));
	EXPECT_TRUE(player_appearance::IsPetCosmeticOwned(petBits, 1));
	EXPECT_EQ(static_cast<unsigned char>(petBits[7]), 0x10u);

	std::string vfxBits(2, '\0');
	vfxBits[1] = static_cast<char>(1u << 2);
	EXPECT_FALSE(player_appearance::IsSkillVfxOwned(vfxBits, 2));
	EXPECT_TRUE(player_appearance::MarkSkillVfxOwned(vfxBits, 2));
	EXPECT_TRUE(player_appearance::IsSkillVfxOwned(vfxBits, 2));
	EXPECT_EQ(static_cast<unsigned char>(vfxBits[1]), 0x04u);

	EXPECT_TRUE(player_appearance::IsPetSpeciesCompatible(0, 6));
	EXPECT_TRUE(player_appearance::IsPetSpeciesCompatible(6, 6));
	EXPECT_FALSE(player_appearance::IsPetSpeciesCompatible(6, 8));

	EXPECT_TRUE(player_appearance::IsValidTintHex(""));
	EXPECT_TRUE(player_appearance::IsValidTintHex("#FFE28A"));
	EXPECT_TRUE(player_appearance::IsValidTintHex("#00ffaa"));
	EXPECT_FALSE(player_appearance::IsValidTintHex("FFE28A"));
	EXPECT_FALSE(player_appearance::IsValidTintHex("#FFF"));
	EXPECT_FALSE(player_appearance::IsValidTintHex("#GGGGGG"));
}

TEST_F(PlayerAppearanceSystemTest, PetCosmeticGrantEquipClearAndPerInstanceIsolation)
{
	auto &petComp = tlsEcs.actorRegistry.emplace<PlayerPetComp>(player);
	auto *pet1 = petComp.add_pets();
	pet1->set_pet_id(70001);
	pet1->set_pet_table_id(6); // 绛铃
	auto *pet2 = petComp.add_pets();
	pet2->set_pet_id(70002);
	pet2->set_pet_table_id(8); // 桂灯童

	// 未拥有且 expect_free_equip=true 时拒绝穿戴，不改灵宠实例；expect_free_equip=false 但无幻化符时返 kAppearanceNoCard。
	EquipPetCosmeticRequest req;
	req.set_client_request_id(8001);
	req.set_pet_id(70001);
	req.set_cosmetic_id(1);
	req.set_expect_free_equip(true);
	EquipPetCosmeticResponse resp;
	EXPECT_EQ(PlayerAppearanceSystem::EquipPetCosmetic(player, req, kNowSec + 1, resp),
			  static_cast<uint32_t>(kAppearanceNotOwned));
	req.set_expect_free_equip(false);
	EXPECT_EQ(PlayerAppearanceSystem::EquipPetCosmetic(player, req, kNowSec + 1, resp),
			  static_cast<uint32_t>(kAppearanceNoCard));

	// 不存在的灵宠实例拒绝。
	req.set_pet_id(99999);
	EXPECT_EQ(PlayerAppearanceSystem::EquipPetCosmetic(player, req, kNowSec + 2, resp),
			  static_cast<uint32_t>(kPetNotFound));

	// 内部授权授予灵宠幻化 id=1(苍嶂麟)：不自动穿戴，且重复授予幂等。
	bool alreadyOwned = true;
	ASSERT_EQ(PlayerAppearanceSystem::GrantPetCosmetic(player, 1, kNowSec + 3, &alreadyOwned), kSuccess);
	EXPECT_FALSE(alreadyOwned);
	ASSERT_EQ(PlayerAppearanceSystem::GrantPetCosmetic(player, 1, kNowSec + 4, &alreadyOwned), kSuccess);
	EXPECT_TRUE(alreadyOwned);
	EXPECT_EQ(petComp.pets(0).cosmetic_id(), 0u);

	// 仅对灵宠 70001 穿戴幻化 id=1，灵宠 70002 仍为原形。
	req.set_client_request_id(8002);
	req.set_pet_id(70001);
	req.set_cosmetic_id(1);
	ASSERT_EQ(PlayerAppearanceSystem::EquipPetCosmetic(player, req, kNowSec + 5, resp), kSuccess);
	EXPECT_FALSE(resp.replayed());
	EXPECT_EQ(resp.pet_id(), 70001u);
	EXPECT_EQ(resp.equipped_cosmetic_id(), 1u);
	EXPECT_EQ(petComp.pets(0).cosmetic_id(), 1u);
	EXPECT_EQ(petComp.pets(1).cosmetic_id(), 0u);

	uint32_t resolvedId = 0;
	std::string resolvedArt;
	PlayerAppearanceSystem::ResolvePetCosmeticVisual(player, petComp.pets(0), resolvedId, resolvedArt);
	EXPECT_EQ(resolvedId, 1u);
	EXPECT_EQ(resolvedArt, "07-cangzhanglin");

	// 重复穿戴同一幻化幂等收敛。
	req.set_client_request_id(8003);
	ASSERT_EQ(PlayerAppearanceSystem::EquipPetCosmetic(player, req, kNowSec + 6, resp), kSuccess);
	EXPECT_TRUE(resp.replayed());
	EXPECT_EQ(resp.equipped_cosmetic_id(), 1u);

	// 清除幻化(cosmetic_id=0)恢复原形，重复清除幂等收敛。
	req.set_client_request_id(8004);
	req.set_cosmetic_id(0);
	ASSERT_EQ(PlayerAppearanceSystem::EquipPetCosmetic(player, req, kNowSec + 7, resp), kSuccess);
	EXPECT_FALSE(resp.replayed());
	EXPECT_EQ(resp.equipped_cosmetic_id(), 0u);
	EXPECT_EQ(petComp.pets(0).cosmetic_id(), 0u);

	req.set_client_request_id(8005);
	ASSERT_EQ(PlayerAppearanceSystem::EquipPetCosmetic(player, req, kNowSec + 8, resp), kSuccess);
	EXPECT_TRUE(resp.replayed());

	// 角色冻结期间拒绝修改。
	tlsEcs.actorRegistry.emplace<PlayerFrozenComp>(player);
	req.set_client_request_id(8006);
	req.set_cosmetic_id(1);
	EXPECT_EQ(PlayerAppearanceSystem::EquipPetCosmetic(player, req, kNowSec + 9, resp),
			  static_cast<uint32_t>(kAppearanceFrozen));
	tlsEcs.actorRegistry.remove<PlayerFrozenComp>(player);
}

TEST_F(PlayerAppearanceSystemTest, SkillVfxGrantEquipClearAndBattleSnapshotPropagation)
{
	auto &cls = tlsEcs.actorRegistry.emplace<PlayerUint32Comp>(player);
	cls.set_class_(2); // 玄霄
	auto &skills = tlsEcs.actorRegistry.emplace<PlayerSkillListComp>(player);

	// 未拥有且 expect_free_equip=true 时拒绝启用；未习得技能前优先拒回 kAppearanceInvalid，避免误扣券。
	EquipSkillVfxRequest req;
	req.set_client_request_id(9001);
	req.set_skill_table_id(1201);
	req.set_cosmetic_id(1);
	req.set_expect_free_equip(true);
	EquipSkillVfxResponse resp;
	EXPECT_EQ(PlayerAppearanceSystem::EquipSkillVfx(player, req, kNowSec + 1, resp),
			  static_cast<uint32_t>(kAppearanceInvalid));

	// 习得 1201 一重后，未拥有且 expect_free_equip=true 拒回 kAppearanceNotOwned，expect_free_equip=false 无券拒回 kAppearanceNoCard。
	auto *learned = skills.add_skill_list();
	learned->set_skill_table_id(1201);
	learned->set_rank(1);
	EXPECT_EQ(PlayerAppearanceSystem::EquipSkillVfx(player, req, kNowSec + 1, resp),
			  static_cast<uint32_t>(kAppearanceNotOwned));
	req.set_expect_free_equip(false);
	EXPECT_EQ(PlayerAppearanceSystem::EquipSkillVfx(player, req, kNowSec + 1, resp),
			  static_cast<uint32_t>(kAppearanceNoCard));

	// 授予技能特效 id=1(适用于 1201 玄符落曜)，错配技能号 1202 仍拒绝；正确技能号 1201 成功启用并透传战斗快照。
	bool alreadyOwned = true;
	ASSERT_EQ(PlayerAppearanceSystem::GrantSkillVfx(player, 1, kNowSec + 2, &alreadyOwned), kSuccess);
	EXPECT_FALSE(alreadyOwned);

	req.set_client_request_id(9002);
	req.set_skill_table_id(1202);
	req.set_cosmetic_id(1);
	EXPECT_EQ(PlayerAppearanceSystem::EquipSkillVfx(player, req, kNowSec + 4, resp),
			  static_cast<uint32_t>(kAppearanceInvalid));

	req.set_client_request_id(9003);
	req.set_skill_table_id(1201);
	req.set_cosmetic_id(1);
	ASSERT_EQ(PlayerAppearanceSystem::EquipSkillVfx(player, req, kNowSec + 5, resp), kSuccess);
	EXPECT_FALSE(resp.replayed());
	EXPECT_EQ(resp.skill_table_id(), 1201u);
	EXPECT_EQ(resp.equipped_cosmetic_id(), 1u);
	ASSERT_EQ(resp.info().equipped_skill_vfx().count(1201u), 1u);
	EXPECT_EQ(resp.info().equipped_skill_vfx().at(1201u), 1u);

	BattlePlayerSnapshot battleSnap;
	PlayerAppearanceSystem::FillBattleSkillVfx(player, battleSnap);
	ASSERT_EQ(battleSnap.equipped_skill_vfx().count(1201u), 1u);
	EXPECT_EQ(battleSnap.equipped_skill_vfx().at(1201u), 1u);

	// 重复启用幂等收敛。
	req.set_client_request_id(9004);
	ASSERT_EQ(PlayerAppearanceSystem::EquipSkillVfx(player, req, kNowSec + 6, resp), kSuccess);
	EXPECT_TRUE(resp.replayed());

	// 恢复默认(cosmetic_id=0)清除映射并使战斗快照为空。
	req.set_client_request_id(9005);
	req.set_cosmetic_id(0);
	ASSERT_EQ(PlayerAppearanceSystem::EquipSkillVfx(player, req, kNowSec + 7, resp), kSuccess);
	EXPECT_FALSE(resp.replayed());
	EXPECT_EQ(resp.equipped_cosmetic_id(), 0u);
	EXPECT_EQ(resp.info().equipped_skill_vfx().count(1201u), 0u);

	PlayerAppearanceSystem::FillBattleSkillVfx(player, battleSnap);
	EXPECT_TRUE(battleSnap.equipped_skill_vfx().empty());
}

TEST_F(PlayerAppearanceSystemTest, PetAndSkillCosmeticVoucherUnlockIdempotencyAndExclusiveGuard)
{
	auto &petComp = tlsEcs.actorRegistry.emplace<PlayerPetComp>(player);
	auto *pet1 = petComp.add_pets();
	pet1->set_pet_id(71001);
	pet1->set_pet_table_id(6);
	auto &cls = tlsEcs.actorRegistry.emplace<PlayerUint32Comp>(player);
	cls.set_class_(2);
	auto &skills = tlsEcs.actorRegistry.emplace<PlayerSkillListComp>(player);
	auto *learned = skills.add_skill_list();
	learned->set_skill_table_id(1201);
	learned->set_rank(1);

	auto &bags = tlsEcs.actorRegistry.get<PlayerBagsComp>(player);
	bags.bags[kInventory].InsertItemForRestore((uint64_t{1} << 60) + 9101, 3411, 2, 0);
	bags.bags[kInventory].InsertItemForRestore((uint64_t{1} << 60) + 9102, 3412, 2, 0);

	PlayerAppearanceInfo info;
	PlayerAppearanceSystem::FillInfo(player, kNowSec, info);
	ASSERT_GE(info.pet_cosmetics_size(), 3);
	EXPECT_EQ(info.pet_cosmetics(0).card_item_id(), 3411u);
	EXPECT_EQ(info.pet_cosmetics(0).card_item_count(), 1u);
	EXPECT_EQ(info.pet_cosmetics(0).owned_card_count(), 2u);
	EXPECT_EQ(info.pet_cosmetics(0).spirit_shop_goods_id(), 303u);
	EXPECT_EQ(info.pet_cosmetics(2).card_item_id(), 0u);
	ASSERT_GE(info.skill_vfx_cosmetics_size(), 3);
	EXPECT_EQ(info.skill_vfx_cosmetics(0).card_item_id(), 3412u);
	EXPECT_EQ(info.skill_vfx_cosmetics(0).owned_card_count(), 2u);
	EXPECT_EQ(info.skill_vfx_cosmetics(0).spirit_shop_goods_id(), 304u);
	EXPECT_EQ(info.skill_vfx_cosmetics(2).card_item_id(), 0u);

	// 专属灵宠幻化(id=3 card_item_id=0)不允许耗券解锁，绝不扣券。
	EquipPetCosmeticRequest petReq;
	petReq.set_client_request_id(9501);
	petReq.set_pet_id(71001);
	petReq.set_cosmetic_id(3);
	petReq.set_expect_free_equip(false);
	EquipPetCosmeticResponse petResp;
	EXPECT_EQ(PlayerAppearanceSystem::EquipPetCosmetic(player, petReq, kNowSec + 1, petResp),
			  static_cast<uint32_t>(kAppearanceNotCardUnlockable));
	EXPECT_EQ(bags.bags[kInventory].GetTotalItemCount(3411), 2u);

	// 耗 1 张 3411 解锁并穿戴灵宠幻化 id=1，同键重放不二次扣券，换参拒回 kInvalidParameter。
	petReq.set_client_request_id(9502);
	petReq.set_cosmetic_id(1);
	ASSERT_EQ(PlayerAppearanceSystem::EquipPetCosmetic(player, petReq, kNowSec + 2, petResp), kSuccess);
	EXPECT_FALSE(petResp.replayed());
	EXPECT_EQ(petResp.equipped_cosmetic_id(), 1u);
	EXPECT_EQ(bags.bags[kInventory].GetTotalItemCount(3411), 1u);
	EXPECT_EQ(petResp.info().pet_cosmetics(0).owned_card_count(), 1u);
	EXPECT_TRUE(petResp.info().pet_cosmetics(0).owned());

	ASSERT_EQ(PlayerAppearanceSystem::EquipPetCosmetic(player, petReq, kNowSec + 3, petResp), kSuccess);
	EXPECT_TRUE(petResp.replayed());
	EXPECT_EQ(bags.bags[kInventory].GetTotalItemCount(3411), 1u);

	EquipPetCosmeticRequest badPetReq = petReq;
	badPetReq.set_cosmetic_id(2);
	EXPECT_EQ(PlayerAppearanceSystem::EquipPetCosmetic(player, badPetReq, kNowSec + 4, petResp), kInvalidParameter);

	// 专属技能特效(id=3 对应 1203)及耗券解锁技能特效 id=1(3412) + 幂等重放。
	auto *learned3 = skills.add_skill_list();
	learned3->set_skill_table_id(1203);
	learned3->set_rank(1);
	EquipSkillVfxRequest vfxReq;
	vfxReq.set_client_request_id(9601);
	vfxReq.set_skill_table_id(1203);
	vfxReq.set_cosmetic_id(3);
	vfxReq.set_expect_free_equip(false);
	EquipSkillVfxResponse vfxResp;
	EXPECT_EQ(PlayerAppearanceSystem::EquipSkillVfx(player, vfxReq, kNowSec + 5, vfxResp),
			  static_cast<uint32_t>(kAppearanceNotCardUnlockable));
	EXPECT_EQ(bags.bags[kInventory].GetTotalItemCount(3412), 2u);

	vfxReq.set_client_request_id(9602);
	vfxReq.set_skill_table_id(1201);
	vfxReq.set_cosmetic_id(1);
	ASSERT_EQ(PlayerAppearanceSystem::EquipSkillVfx(player, vfxReq, kNowSec + 6, vfxResp), kSuccess);
	EXPECT_FALSE(vfxResp.replayed());
	EXPECT_EQ(vfxResp.equipped_cosmetic_id(), 1u);
	EXPECT_EQ(bags.bags[kInventory].GetTotalItemCount(3412), 1u);
	EXPECT_TRUE(vfxResp.info().skill_vfx_cosmetics(0).owned());

	ASSERT_EQ(PlayerAppearanceSystem::EquipSkillVfx(player, vfxReq, kNowSec + 7, vfxResp), kSuccess);
	EXPECT_TRUE(vfxResp.replayed());
	EXPECT_EQ(bags.bags[kInventory].GetTotalItemCount(3412), 1u);

	EquipSkillVfxRequest badVfxReq = vfxReq;
	badVfxReq.set_cosmetic_id(0);
	EXPECT_EQ(PlayerAppearanceSystem::EquipSkillVfx(player, badVfxReq, kNowSec + 8, vfxResp), kInvalidParameter);
}

TEST_F(PlayerAppearanceSystemTest, SteamSeriesBundleQuotesEnforcesRealDiamondAndGuardsConcurrentChange)
{
	// 初始拥有 00_reference_topright_boy（系列 1 留灯院旧友 3 人中已拥 1 人，缺 2 人：09_bamboo_archer_girl, 10_crimson_spear_girl）。
	PlayerAppearanceInfo info;
	PlayerAppearanceSystem::FillInfo(player, kNowSec, info);
	ASSERT_GE(info.series_progress_size(), 1);
	const auto &s1 = info.series_progress(0);
	EXPECT_EQ(s1.series_id(), 1u);
	EXPECT_EQ(s1.missing_unlockable_count(), 2u);
	EXPECT_EQ(s1.bundle_discount_bps(), 8500u);
	EXPECT_EQ(s1.bundle_original_diamond(), 200u);
	EXPECT_EQ(s1.bundle_discount_diamond(), 170u);
	ASSERT_EQ(s1.missing_appearance_ids_size(), 2);

	// 1. 绑定灵石不可抵扣系列补齐包。
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyBindDiamond, 500, TX_GM_GRANT, 1));
	BuyAppearanceSeriesBundleRequest buyReq;
	buyReq.set_client_request_id(9701);
	buyReq.set_series_id(1);
	buyReq.add_expected_missing_appearance_ids("09_bamboo_archer_girl");
	buyReq.add_expected_missing_appearance_ids("10_crimson_spear_girl");
	buyReq.set_expected_price_diamond(170);
	BuyAppearanceSeriesBundleResponse buyResp;
	EXPECT_EQ(PlayerAppearanceSystem::BuySeriesBundle(player, buyReq, kNowSec, buyResp),
			  static_cast<uint32_t>(kAppearanceSeriesBundleCurrencyNotEnough));

	// 2. 充真实灵石后，若并发已获其中 1 人，旧缺失清单报价被 M-3 防线拒绝（绝不多扣钱）。
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyDiamond, 300, TX_GM_GRANT, 2));
	ASSERT_EQ(kSuccess, PlayerAppearanceSystem::GrantAppearance(player, "09_bamboo_archer_girl", kNowSec));
	EXPECT_EQ(PlayerAppearanceSystem::BuySeriesBundle(player, buyReq, kNowSec, buyResp),
			  static_cast<uint32_t>(kAppearanceSeriesBundlePriceChanged));
	EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyDiamond), 300u);

	// 3. 仅差最后 1 人时同样享受 8.5 折 = 85 灵石，且保留未知高位 bit + 幂等重放不双扣。
	auto &profile = tlsEcs.actorRegistry.get<PlayerProfileComp>(player);
	std::string ownedWithHighBit = profile.appearance_owned_bits();
	if (ownedWithHighBit.size() < 4)
	{
		ownedWithHighBit.resize(4, '\0');
	}
	ownedWithHighBit[3] = static_cast<char>(0x40u);
	profile.set_appearance_owned_bits(ownedWithHighBit);

	BuyAppearanceSeriesBundleRequest buyLast;
	buyLast.set_client_request_id(9702);
	buyLast.set_series_id(1);
	buyLast.add_expected_missing_appearance_ids("10_crimson_spear_girl");
	buyLast.set_expected_price_diamond(85);
	ASSERT_EQ(PlayerAppearanceSystem::BuySeriesBundle(player, buyLast, kNowSec, buyResp), kSuccess);
	EXPECT_FALSE(buyResp.replayed());
	EXPECT_EQ(buyResp.unlocked_count(), 1u);
	EXPECT_EQ(buyResp.spent_diamond(), 85u);
	EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyDiamond), 215u);
	EXPECT_TRUE(buyResp.info().series_progress(0).completed());
	EXPECT_EQ(static_cast<unsigned char>(profile.appearance_owned_bits()[3]), 0x40u);

	BuyAppearanceSeriesBundleResponse replayResp;
	ASSERT_EQ(PlayerAppearanceSystem::BuySeriesBundle(player, buyLast, kNowSec + 1, replayResp), kSuccess);
	EXPECT_TRUE(replayResp.replayed());
	EXPECT_EQ(replayResp.unlocked_count(), 1u);
	EXPECT_EQ(replayResp.spent_diamond(), 85u);
	EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyDiamond), 215u);

	BuyAppearanceSeriesBundleRequest alreadyDone = buyLast;
	alreadyDone.set_client_request_id(9703);
	EXPECT_EQ(PlayerAppearanceSystem::BuySeriesBundle(player, alreadyDone, kNowSec + 2, replayResp),
			  static_cast<uint32_t>(kAppearanceSeriesAlreadyCompleted));
}

TEST_F(PlayerAppearanceSystemTest, LightCardGrantsWeeklyExtraWardrobeTrialsWithoutGrantingOwnership)
{
	// 1. 首次免费试穿 01_ice_sword_girl 消耗终身免费位。
	StartAppearanceTrialRequest req;
	req.set_client_request_id(9801);
	req.set_appearance_id("01_ice_sword_girl");
	StartAppearanceTrialResponse resp;
	ASSERT_EQ(PlayerAppearanceSystem::StartTrial(player, req, kNowSec, resp), kSuccess);

	// 无轻享卡时再次试穿同一形象被拒。
	req.set_client_request_id(9802);
	EXPECT_EQ(PlayerAppearanceSystem::StartTrial(player, req, kNowSec + 10, resp),
			  static_cast<uint32_t>(kAppearanceTrialAlreadyUsed));

	// 2. 激活仙途轻享卡后，每周享有 3 次随心试穿，绝不授予永久权，第 4 次被拒。
	tlsEcs.actorRegistry.get<PlayerUint64Comp>(player).set_afk_pass_expires_at(kNowSec + 30 * 86400ull);
	for (uint32_t i = 1; i <= 3; ++i)
	{
		req.set_client_request_id(9810 + i);
		ASSERT_EQ(PlayerAppearanceSystem::StartTrial(player, req, kNowSec + 100 + i, resp), kSuccess);
		EXPECT_EQ(resp.info().light_card_trial_quota(), 3u);
		EXPECT_EQ(resp.info().light_card_trial_used(), i);
		EXPECT_FALSE(player_appearance::IsOwned(
			tlsEcs.actorRegistry.get<PlayerProfileComp>(player).appearance_owned_bits(), 3,
			"00_reference_topright_boy", "01_ice_sword_girl"));
	}
	req.set_client_request_id(9814);
	EXPECT_EQ(PlayerAppearanceSystem::StartTrial(player, req, kNowSec + 200, resp),
			  static_cast<uint32_t>(kAppearanceTrialAlreadyUsed));

	// 3. 跨周（+7 天）重置，且时钟回拨不重置。
	const uint64_t nextWeekSec = kNowSec + 7 * 86400ull;
	req.set_client_request_id(9815);
	ASSERT_EQ(PlayerAppearanceSystem::StartTrial(player, req, nextWeekSec, resp), kSuccess);
	EXPECT_EQ(resp.info().light_card_trial_used(), 1u);
}

TEST_F(PlayerAppearanceSystemTest, ShowcaseCosmeticsVoucherUnlockBattleSnapshotAndM6AuthoritativeFilter)
{
	// 1. 发放 2 张 3417 排面装饰券
	auto &inv = tlsEcs.actorRegistry.get<PlayerBagsComp>(player).bags[kInventory];
	inv.InsertItemForRestore((uint64_t{1} << 60) + 9901, 3417, 2, 1);

	// 专属限定 #13（支持者包）不可用 3417 解锁
	EquipShowcaseCosmeticRequest exclReq;
	exclReq.set_client_request_id(12001);
	exclReq.set_slot_kind(player_appearance::kShowcaseSlotFormation);
	exclReq.set_cosmetic_id(13);
	EquipShowcaseCosmeticResponse exclResp;
	EXPECT_EQ(PlayerAppearanceSystem::EquipShowcaseCosmetic(player, exclReq, kNowSec, exclResp),
			  static_cast<uint32_t>(kAppearanceNotCardUnlockable));

	// 耗 1 张 3417 解锁并装备 #1 金芒八卦阵纹，耗 1 张解锁 #6 青锋破阵旗
	EquipShowcaseCosmeticRequest formReq;
	formReq.set_client_request_id(12002);
	formReq.set_slot_kind(player_appearance::kShowcaseSlotFormation);
	formReq.set_cosmetic_id(1);
	EquipShowcaseCosmeticResponse formResp;
	ASSERT_EQ(PlayerAppearanceSystem::EquipShowcaseCosmetic(player, formReq, kNowSec, formResp), kSuccess);
	EXPECT_FALSE(formResp.replayed());
	EXPECT_EQ(formResp.equipped_cosmetic_id(), 1u);
	EXPECT_EQ(inv.GetTotalItemCount(3417), 1u);

	// 同键幂等重放不二次扣券
	EquipShowcaseCosmeticResponse formReplay;
	ASSERT_EQ(PlayerAppearanceSystem::EquipShowcaseCosmetic(player, formReq, kNowSec, formReplay), kSuccess);
	EXPECT_TRUE(formReplay.replayed());
	EXPECT_EQ(inv.GetTotalItemCount(3417), 1u);

	EquipShowcaseCosmeticRequest bannerReq;
	bannerReq.set_client_request_id(12003);
	bannerReq.set_slot_kind(player_appearance::kShowcaseSlotEntranceVictory);
	bannerReq.set_cosmetic_id(6);
	EquipShowcaseCosmeticResponse bannerResp;
	ASSERT_EQ(PlayerAppearanceSystem::EquipShowcaseCosmetic(player, bannerReq, kNowSec, bannerResp), kSuccess);
	EXPECT_EQ(inv.GetTotalItemCount(3417), 0u);

	// 2. 战斗快照权威透传 formation_skin_id=1, entrance_victory_skin_id=6
	BattlePlayerSnapshot snap;
	PlayerAppearanceSystem::FillBattleSkillVfx(player, snap);
	EXPECT_EQ(snap.formation_skin_id(), 1u);
	EXPECT_EQ(snap.entrance_victory_skin_id(), 6u);

	// 3. M-6 防伪造：若存档被篡改写入未拥有的 #2 阵纹，快照必须静默回落 0
	auto &profile = tlsEcs.actorRegistry.get<PlayerProfileComp>(player);
	(*profile.mutable_equipped_showcase_cosmetics())[player_appearance::kShowcaseSlotFormation] = 2u;
	BattlePlayerSnapshot forgedSnap;
	PlayerAppearanceSystem::FillBattleSkillVfx(player, forgedSnap);
	EXPECT_EQ(forgedSnap.formation_skin_id(), 0u);
	EXPECT_EQ(forgedSnap.entrance_victory_skin_id(), 6u);
}

TEST_F(PlayerAppearanceSystemTest, CityCelebrationSafeCityZeroEconomicDropFortuneMilestonesAndLionDance)
{
	auto &inv = tlsEcs.actorRegistry.get<PlayerBagsComp>(player).bags[kInventory];
	inv.InsertItemForRestore((uint64_t{1} << 60) + 9911, 3422, 10, 1); // 迎春小爆竹 10 灵石 (+10 永久福气)
	inv.InsertItemForRestore((uint64_t{1} << 60) + 9912, 3423, 10, 1); // 祥狮献瑞 60 灵石 (+60 永久福气)
	inv.InsertItemForRestore((uint64_t{1} << 60) + 9913, 3424, 2, 1);  // 满城烟火 300 灵石 (+300 永久福气)

	// 非安全主城（scene_config_id=2 野外）禁止施放
	PlayerAppearanceSystem::TestHooks hooks;
	hooks.overrideSceneId = 5001;
	hooks.overrideSceneConfigId = 2;
	std::vector<CityCelebrationNotify> celebNotifies;
	hooks.celebrationBroadcast = [&](uint64_t, const CityCelebrationNotify &n) { celebNotifies.push_back(n); };
	hooks.notify = [this](entt::entity /*p*/, const AppearanceStateNotify &n) { stateNotifies.push_back(n); };
	hooks.save = [this](entt::entity, const char *r) { saveReasons.emplace_back(r); };
	PlayerAppearanceSystem::SetTestHooks(hooks);

	CastCityCelebrationRequest badCityReq;
	badCityReq.set_client_request_id(13001);
	badCityReq.set_item_config_id(3422);
	CastCityCelebrationResponse badCityResp;
	EXPECT_EQ(PlayerAppearanceSystem::CastCityCelebration(player, badCityReq, kNowSec, badCityResp),
			  static_cast<uint32_t>(kCityCelebrationNotSafeCity));

	// 非法吉利话模板 ID（>8）必须 fail-closed 拦截且不扣道具
	hooks.overrideSceneConfigId = 1;
	PlayerAppearanceSystem::SetTestHooks(hooks);
	CastCityCelebrationRequest badTplReq;
	badTplReq.set_client_request_id(13002);
	badTplReq.set_item_config_id(3422);
	badTplReq.set_blessing_template_id(9);
	CastCityCelebrationResponse badTplResp;
	EXPECT_EQ(PlayerAppearanceSystem::CastCityCelebration(player, badTplReq, kNowSec, badTplResp),
			  static_cast<uint32_t>(kInvalidParameter));
	EXPECT_EQ(inv.GetTotalItemCount(3422), 10u);

	// 1) ¥1 迎春小爆竹：45s、+10 永久福气自动解锁 CosmeticShowcase #14 迎春福气气泡、0 绑银
	CastCityCelebrationRequest firecrackerReq;
	firecrackerReq.set_client_request_id(13010);
	firecrackerReq.set_item_config_id(3422);
	firecrackerReq.set_blessing_template_id(1);
	CastCityCelebrationResponse firecrackerResp;
	ASSERT_EQ(PlayerAppearanceSystem::CastCityCelebration(player, firecrackerReq, kNowSec, firecrackerResp), kSuccess);
	EXPECT_EQ(firecrackerResp.celebration().bind_gold_reward(), 0u);
	EXPECT_EQ(firecrackerResp.celebration().celebration_kind(), player_appearance::kCelebrationKindFirework);
	EXPECT_EQ(firecrackerResp.celebration().expires_at_sec(), kNowSec + 45ULL);
	EXPECT_EQ(firecrackerResp.celebration().blessing_template_id(), 1u);
	EXPECT_EQ(firecrackerResp.celebration().fortune_points_awarded(), 10u);
	EXPECT_EQ(firecrackerResp.total_fortune_points(), 10u);
	ASSERT_EQ(firecrackerResp.newly_unlocked_showcase_ids_size(), 1);
	EXPECT_EQ(firecrackerResp.newly_unlocked_showcase_ids(0), 14u);

	// 幂等重放不重复扣道具也不重复加福气
	CastCityCelebrationResponse firecrackerReplay;
	ASSERT_EQ(PlayerAppearanceSystem::CastCityCelebration(player, firecrackerReq, kNowSec, firecrackerReplay), kSuccess);
	EXPECT_TRUE(firecrackerReplay.replayed());
	EXPECT_EQ(inv.GetTotalItemCount(3422), 9u);
	EXPECT_EQ(firecrackerReplay.total_fortune_points(), 10u);

	// 2) 放 3 场祥狮献瑞（+180 福气，总 190 → 解锁 #15）+ 1 场满城烟火（+300 福气，总 490 → 解锁 #16），合计 5 场触顶
	uint64_t lionCelebrationId = 0;
	for (uint32_t i = 0; i < 3u; ++i)
	{
		CastCityCelebrationRequest lionReq;
		lionReq.set_client_request_id(13011 + i);
		lionReq.set_item_config_id(3423);
		CastCityCelebrationResponse lionResp;
		ASSERT_EQ(PlayerAppearanceSystem::CastCityCelebration(player, lionReq, kNowSec, lionResp), kSuccess);
		if (i == 0)
		{
			lionCelebrationId = lionResp.celebration().celebration_id();
			EXPECT_EQ(lionResp.celebration().celebration_kind(), player_appearance::kCelebrationKindLionDance);
			EXPECT_EQ(lionResp.celebration().expires_at_sec(), kNowSec + 150ULL);
			EXPECT_EQ(lionResp.celebration().blessing_template_id(), 2u);
		}
		if (i == 1)
		{
			ASSERT_EQ(lionResp.newly_unlocked_showcase_ids_size(), 1);
			EXPECT_EQ(lionResp.newly_unlocked_showcase_ids(0), 15u);
		}
	}
	CastCityCelebrationRequest grandReq;
	grandReq.set_client_request_id(13015);
	grandReq.set_item_config_id(3424);
	grandReq.set_blessing_template_id(7);
	CastCityCelebrationResponse grandResp;
	ASSERT_EQ(PlayerAppearanceSystem::CastCityCelebration(player, grandReq, kNowSec, grandResp), kSuccess);
	EXPECT_EQ(grandResp.celebration().celebration_kind(), player_appearance::kCelebrationKindGrandFireworks);
	EXPECT_EQ(grandResp.celebration().expires_at_sec(), kNowSec + 240ULL);
	EXPECT_EQ(grandResp.celebration().blessing_template_id(), 7u);
	EXPECT_EQ(grandResp.total_fortune_points(), 490u);
	ASSERT_EQ(grandResp.newly_unlocked_showcase_ids_size(), 1);
	EXPECT_EQ(grandResp.newly_unlocked_showcase_ids(0), 16u);
	EXPECT_EQ(celebNotifies.size(), 5u);

	// 第 6 场受并发上限 5 拦截且不扣道具、不加福气
	CastCityCelebrationRequest sixthReq;
	sixthReq.set_client_request_id(13020);
	sixthReq.set_item_config_id(3424);
	CastCityCelebrationResponse sixthResp;
	EXPECT_EQ(PlayerAppearanceSystem::CastCityCelebration(player, sixthReq, kNowSec, sixthResp),
			  static_cast<uint32_t>(kCityCelebrationChannelFull));
	EXPECT_EQ(inv.GetTotalItemCount(3424), 1u);

	// 3) 1 级新手亦可直接「摸狮头/抱拳贺岁」，0 绑银、0 流通银两，返回小醒狮头饰纯视觉状态并累赞
	tlsEcs.actorRegistry.get<LevelComp>(player).set_level(1);
	ClaimCityCelebrationGiftRequest claimReq;
	claimReq.set_client_request_id(13030);
	claimReq.set_celebration_id(lionCelebrationId);
	ClaimCityCelebrationGiftResponse claimResp;
	ASSERT_EQ(PlayerAppearanceSystem::ClaimCityCelebrationGift(player, claimReq, kNowSec, claimResp), kSuccess);
	EXPECT_EQ(claimResp.granted_bind_gold(), 0u);
	EXPECT_EQ(claimResp.weekly_claimed_total(), 0u);
	EXPECT_EQ(claimResp.weekly_cap(), 0u);
	EXPECT_EQ(claimResp.visual_buff_id(), player_appearance::kCelebrationVisualBuffLionHeadgear);
	EXPECT_EQ(claimResp.visual_buff_expires_at_sec(), kNowSec + 900ULL);
	EXPECT_EQ(claimResp.cheer_count(), 1u);
	EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyBindGold), 0u);
	EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyGold), 0u);
	EXPECT_EQ(tlsEcs.actorRegistry.get<PlayerProfileComp>(player).celebration_cheer_received(), 1u);

	// 同一演出换键二次贺岁拒回
	claimReq.set_client_request_id(13031);
	EXPECT_EQ(PlayerAppearanceSystem::ClaimCityCelebrationGift(player, claimReq, kNowSec, claimResp),
			  static_cast<uint32_t>(kCityCelebrationAlreadyClaimed));

	// 4) 快照同步校验：晚进城玩家拉取 PlayerAppearanceInfo 可看到活跃庆典、永久福气值与获赞数
	PlayerAppearanceInfo info;
	PlayerAppearanceSystem::FillInfo(player, kNowSec, info);
	EXPECT_EQ(info.celebration_bind_gold_claimed(), 0u);
	EXPECT_EQ(info.celebration_bind_gold_weekly_cap(), 0u);
	EXPECT_EQ(info.celebration_fortune_points(), 490u);
	EXPECT_EQ(info.celebration_cheer_received(), 1u);
	EXPECT_EQ(info.active_city_celebrations_size(), 5);
}

// 福气达标送的排面装饰只能靠玩得到:没有解锁卡、百宝阁不卖,所以也送不了。一旦能买能送,撤回一份赠礼就会收走玩家自己挣来的
// 那一件(fair-monetization-v2-asset-seams.md §7.13)。历练手记的专属外观由 player_trial_journal.cpp 的 IsValidExclusive* 守同一条。
TEST_F(PlayerAppearanceSystemTest, FortuneMilestoneShowcasesAreNeitherSoldNorGiftable)
{
	for (const auto &milestone : player_appearance::kCelebrationFortuneMilestones)
	{
		const auto *row = CosmeticShowcaseTableManager::Instance().FindByIdSilent(milestone.showcaseCosmeticId).first;
		ASSERT_NE(row, nullptr) << milestone.showcaseCosmeticId;
		EXPECT_EQ(0u, row->card_item_id()) << milestone.showcaseCosmeticId;
		EXPECT_EQ(0u, row->spirit_shop_goods_id()) << milestone.showcaseCosmeticId;
	}
}

// ── 好友赠礼恰好一次(docs/design/fair-monetization-v2-asset-seams.md §2.3)──────────────────────────────
//
// 送礼方是基类夹具的 player(kPlayerGuid),受赠方是本夹具另建的 recipient(kGiftRecipientGuid)。
//   * 「存盘提交」用 CommitSave 模拟:把那名玩家此刻的档案组件当成提交快照交给 OnSaveCommitted。
//   * 「进程重启后重新载入」用 RestartAndReload 模拟:清掉本系统的运行期状态、重装注入点、再走载入钩子;
//     存档里的记录原样还在。
//   * 投递注入点只把每一次投递记下来,结局由用例自己回(AnswerCredit),所以「在途」「迟到」「重复回调」都摆得出来。
//   * 受赠方入账做不成时的退款不在 scene:执行器只回 kRejected,退款由收件箱的退款发件表承担(Go 侧 gift_refund*_test.go)。
constexpr Guid kGiftRecipientGuid = 960300099;
// 结局回调没有调用方给的时刻,按真实时钟排重投;用这两个值让「到点 / 没到点」不依赖真实时间。
constexpr uint64_t kEveryGiftRetryDueMs = std::numeric_limits<uint64_t>::max();
constexpr uint64_t kNoGiftRetryDueMs = 1;
// 一个早就过了收件箱签发时间窗的签发时刻(2020 年),和真实时钟比一定超过 7 天加一小时余量。
constexpr uint64_t kGiftIssuedLongAgoSec = 1'600'000'000ull;
// 礼单号的号源:发号器 txlog 号段。三段互不相交,用来区分「重启之前 / 之后」领到的号。
constexpr uint64_t kGiftIdSegmentLo = 8'300'000;
constexpr uint64_t kGiftIdSegmentHi = 8'400'000;
constexpr uint64_t kGiftIdSegmentAfterRestartLo = 8'500'000;
constexpr uint64_t kGiftIdSegmentAfterRestartHi = 8'600'000;
constexpr uint64_t kGiftIdSegmentAfterOutageLo = 8'700'000;
constexpr uint64_t kGiftIdSegmentAfterOutageHi = 8'800'000;
// 配置表里没有的排面装饰主键。
constexpr uint32_t kUnknownShowcaseCosmeticId = 4'000'000'000u;
// 百宝阁单卖排面装饰券的那一行。赠礼价取它的现价(设计 §6.12),夹具把它钉成 80:用例里的灵石数都按 80 算,策划以后改价不影响这里。
constexpr uint32_t kShowcaseVoucherGoodsId = 307;
constexpr uint64_t kShowcaseGiftPrice = 80;

class CosmeticGiftExactlyOnceTest : public PlayerAppearanceSystemTest
{
protected:
	using GiftOutcome = PlayerAppearanceSystem::GiftDispatchOutcome;

	struct CreditDispatch
	{
		Guid targetPlayerId{0};
		player_inbox::CosmeticGiftCreditPayload payload;
		uint64_t issuedAtMs{0};
		PlayerAppearanceSystem::GiftDispatchDone done;
	};

	struct SocialCheck
	{
		Guid senderId{0};
		Guid targetId{0};
		PlayerAppearanceSystem::GiftSocialCheckDone done;
	};

	void SetUp() override
	{
		PlayerAppearanceSystemTest::SetUp();
		if (HasFatalFailure())
		{
			return;
		}
		SetZoneGiftSendEnabled(true);
		ASSERT_NE(SpiritShopGoodsTableManager::Instance().FindByIdSilent(kShowcaseVoucherGoodsId).first, nullptr);
		originalShowcaseVoucherGoods = ShowcaseVoucherGoods();
		ShowcaseVoucherGoods().set_price(kShowcaseGiftPrice);
		ASSERT_TRUE(ArmGiftOrderIdSegment(kGiftIdSegmentLo, kGiftIdSegmentHi));
		recipient = CreatePlayer(kGiftRecipientGuid, "00_reference_topright_boy", 0);
		InstallGiftHooks();
		saveReasons.clear();
	}

	void TearDown() override
	{
		// 进程级状态:区服开关回到 bag_test.cpp 的 main() 从 bin/etc 读入的「开」,txlog 号段回到 main() 留下的「未启用」。
		SetZoneGiftSendEnabled(true);
		PlayerMailOutboxSystem::SetDependenciesForTest({});
		if (originalShowcaseVoucherGoods.id() != 0)
		{
			ShowcaseVoucherGoods() = originalShowcaseVoucherGoods;
		}
		tlsGuidSegmentRegistry.Get(GuidKind::kTxLog).Reset();
		tlsEcs.playerList.erase(kGiftRecipientGuid);
		if (tlsEcs.actorRegistry.valid(recipient))
		{
			tlsEcs.actorRegistry.destroy(recipient);
		}
		PlayerAppearanceSystemTest::TearDown();
	}

	// 百宝阁那一行装饰券的可改引用(SetUp 已确认它在)。改过的由 TearDown 还原。
	static SpiritShopGoodsTable &ShowcaseVoucherGoods()
	{
		return *const_cast<SpiritShopGoodsTable *>(
			SpiritShopGoodsTableManager::Instance().FindByIdSilent(kShowcaseVoucherGoodsId).first);
	}

	// 本区的赠礼发行开关(game_config.yaml 的 cosmetic_gift.send_enabled)。
	static void SetZoneGiftSendEnabled(bool enabled)
	{
		tlsNodeConfigManager.GetGameConfig().mutable_cosmetic_gift()->set_send_enabled(enabled);
	}

	// 无 I/O 的假传输 + 直接投一段号(与 bag_remove_exact_test.cpp 的 ArmTxLogSegment 同一个做法)。
	static bool ArmGiftOrderIdSegment(uint64_t lo, uint64_t hi)
	{
		auto &client = tlsGuidSegmentRegistry.Get(GuidKind::kTxLog);
		client.Reset();
		GuidSegmentClient::Options options;
		options.mixIds = false;
		options.kindName = "txlog";
		options.initialStep = 100000;
		if (!client.Enable(options, [](const std::string &, uint32_t) { return true; },
						   [](GuidSegmentClient::TimerKind, double, std::function<void()>) {},
						   [] { return 0.0; }))
		{
			return false;
		}
		client.Warm();
		client.OnResponse(0, lo, hi);
		return client.IsReady();
	}

	// SetTestHooks 是整组替换:基类夹具装的四个注入点(目录同步、广播、状态通知、存盘)照原样重装,再加赠礼的三个。
	// 社交校验注入点照生产契约只记下回调、不当场回(由 AnswerSocialCheck 回);结果推送记进 sendResults。
	void InstallGiftHooks()
	{
		PlayerAppearanceSystem::TestHooks hooks;
		hooks.directorySync = [this](const data_service::UpdateRoleAppearanceRequest &req,
									 PlayerAppearanceSystem::DirectorySyncDone done)
		{
			dirSyncRequests.push_back(req);
			pendingDirSyncDone = std::move(done);
			return true;
		};
		hooks.broadcast = [this](entt::entity /*p*/, const ActorAppearanceChangedS2C &msg)
		{
			broadcasts.push_back(msg);
		};
		hooks.notify = [this](entt::entity /*p*/, const AppearanceStateNotify &n)
		{
			stateNotifies.push_back(n);
		};
		hooks.save = [this](entt::entity /*p*/, const char *reason)
		{
			saveReasons.emplace_back(reason);
		};
		hooks.giftSocialCheck = [this](Guid senderId, Guid targetId, PlayerAppearanceSystem::GiftSocialCheckDone done)
		{
			if (!socialCheckSendable)
			{
				return false;
			}
			socialChecks.push_back(SocialCheck{senderId, targetId, std::move(done)});
			return true;
		};
		hooks.giftSendResult = [this](entt::entity /*p*/, const CosmeticGiftSendResultNotify &notify)
		{
			sendResults.push_back(notify);
		};
		hooks.giftCreditDispatch = [this](Guid targetPlayerId, const player_inbox::CosmeticGiftCreditPayload &payload,
										  uint64_t issuedAtMs, PlayerAppearanceSystem::GiftDispatchDone done)
		{
			creditDispatches.push_back(CreditDispatch{targetPlayerId, payload, issuedAtMs, std::move(done)});
		};
		PlayerAppearanceSystem::SetTestHooks(std::move(hooks));
	}

	static PlayerProfileComp &ProfileOf(entt::entity entity)
	{
		return tlsEcs.actorRegistry.get<PlayerProfileComp>(entity);
	}

	static PlayerAllData SnapshotOf(entt::entity entity)
	{
		PlayerAllData all;
		*all.mutable_player_database_data()->mutable_profile_component() = ProfileOf(entity);
		return all;
	}

	// 这名玩家此刻的存档提交了。
	static void CommitSave(Guid playerId, entt::entity entity, uint64_t nowMs = kNowMs)
	{
		PlayerAppearanceSystem::OnSaveCommitted(playerId, SnapshotOf(entity), nowMs);
	}

	// 进程重启后这名玩家重新载入:运行期状态全没了,存档里的记录还在。
	void RestartAndReload(entt::entity entity)
	{
		PlayerAppearanceSystem::ResetTestState();
		InstallGiftHooks();
		PlayerAppearanceSystem::OnPlayerLoaded(entity, kNowSec);
	}

	static void GiveDiamonds(entt::entity entity, int64_t amount)
	{
		ASSERT_EQ(CurrencySystem::AddCurrency(entity, kCurrencyDiamond, amount, TX_GM_GRANT, 1), kSuccess);
	}

	static uint64_t Diamonds(entt::entity entity)
	{
		return CurrencySystem::GetBalance(entity, kCurrencyDiamond);
	}

	static bool OwnsShowcase(entt::entity entity, uint32_t cosmeticId)
	{
		return player_appearance::IsShowcaseCosmeticOwned(ProfileOf(entity).showcase_cosmetic_owned_bits(), cosmeticId);
	}

	// 送给受赠方一份 #1 排面阵纹(80 真实灵石)的请求。
	static SendCosmeticGiftRequest ShowcaseGiftRequest(uint64_t clientRequestId)
	{
		SendCosmeticGiftRequest req;
		req.set_client_request_id(clientRequestId);
		req.set_target_player_id(kGiftRecipientGuid);
		req.set_target_kind(COSMETIC_GIFT_TARGET_SHOWCASE);
		req.set_target_id_u32(1);
		req.set_expected_price_diamond(kShowcaseGiftPrice);
		req.set_client_channel(COSMETIC_GIFT_CLIENT_CHANNEL_STEAM_PC);
		return req;
	}

	// 回第 index 次社交校验。先把回调复制出来再调:回调里落账时可能又触发别的注入点。
	void AnswerSocialCheck(std::size_t index, PlayerAppearanceSystem::GiftSocialVerdict verdict)
	{
		ASSERT_LT(index, socialChecks.size());
		const PlayerAppearanceSystem::GiftSocialCheckDone done = socialChecks[index].done;
		done(verdict);
	}

	// 走完一次送礼的两段:请求;回 pending 就用 socialVerdict 回答这一次的社交校验,读推送回来的最终结果。
	// 返回最终结果码(推送里没有错误码即 kSuccess);outResult 非空时拷出推送(同步就有结论时不动它)。
	uint32_t SendAndSettle(entt::entity sender, const SendCosmeticGiftRequest &req, uint64_t nowUnixSec = kNowSec,
						   CosmeticGiftSendResultNotify *outResult = nullptr)
	{
		SendCosmeticGiftResponse resp;
		const std::size_t checksBefore = socialChecks.size();
		const uint32_t err = PlayerAppearanceSystem::SendCosmeticGift(sender, req, nowUnixSec, resp);
		if (err != kSuccess || !resp.pending())
		{
			EXPECT_EQ(socialChecks.size(), checksBefore) << "a synchronous answer must not send a social check";
			return err;
		}
		EXPECT_EQ(resp.gift_order_id(), 0u) << "nothing is committed before the social check answers";
		if (socialChecks.size() != checksBefore + 1)
		{
			ADD_FAILURE() << "a pending answer must send exactly one social check";
			return kServiceUnavailable;
		}
		const std::size_t resultsBefore = sendResults.size();
		AnswerSocialCheck(checksBefore, socialVerdict);
		if (sendResults.size() != resultsBefore + 1)
		{
			ADD_FAILURE() << "the social check answer must push exactly one send result";
			return kServiceUnavailable;
		}
		const CosmeticGiftSendResultNotify &result = sendResults.back();
		EXPECT_EQ(result.client_request_id(), req.client_request_id());
		if (outResult != nullptr)
		{
			*outResult = result;
		}
		return result.error_message().id() == 0 ? static_cast<uint32_t>(kSuccess) : result.error_message().id();
	}

	uint32_t SendGift(const SendCosmeticGiftRequest &req, uint64_t nowUnixSec = kNowSec)
	{
		return SendAndSettle(player, req, nowUnixSec);
	}

	// 送一份并断言成功;返回礼单号,失败返回 0。
	uint64_t SendShowcaseGift(uint64_t clientRequestId, uint64_t nowUnixSec = kNowSec)
	{
		CosmeticGiftSendResultNotify result;
		const uint32_t err = SendAndSettle(player, ShowcaseGiftRequest(clientRequestId), nowUnixSec, &result);
		EXPECT_EQ(err, kSuccess);
		EXPECT_NE(result.gift_order_id(), 0u);
		return err == kSuccess ? result.gift_order_id() : 0;
	}

	// 入账消息的字节(送礼方固定是 kPlayerGuid)。
	static std::string CreditBytes(uint64_t giftOrderId, uint32_t targetKind, uint32_t targetIdU32, uint64_t paidDiamond)
	{
		player_inbox::CosmeticGiftCreditPayload payload;
		payload.set_gift_id(giftOrderId);
		payload.set_sender_player_id(kPlayerGuid);
		payload.set_target_kind(targetKind);
		payload.set_target_id_u32(targetIdU32);
		payload.set_paid_diamond(paidDiamond);
		return payload.SerializeAsString();
	}

	// 让这名玩家寄得出通知信:发件密钥算配了,身上有待寄队列(生产由加载创建)。没调过它的用例里通知信一律跳过。
	static const PlayerMailOutboxComp &ArmMailOutbox(entt::entity entity)
	{
		PlayerMailOutboxSystem::Dependencies dependencies;
		dependencies.senderConfigured = [] { return true; };
		PlayerMailOutboxSystem::SetDependenciesForTest(std::move(dependencies));
		return tlsEcs.actorRegistry.emplace_or_replace<PlayerMailOutboxComp>(entity);
	}

	static void ExpectGiftNotice(const MailOutboxEntry &entry, mail_outbox_rules::MailOutboxSource source,
								 uint64_t giftOrderId, uint32_t titleTextId, const std::string &body)
	{
		EXPECT_EQ(static_cast<uint32_t>(source), entry.source());
		EXPECT_EQ(giftOrderId, entry.source_id());
		EXPECT_EQ(localization::Encode(titleTextId), entry.title());
		EXPECT_EQ(body, entry.body());
		EXPECT_TRUE(mail_outbox_rules::ValidateEntry(entry).empty()) << mail_outbox_rules::ValidateEntry(entry);
	}

	// 回第 index 次投递的结局。先把回调复制出来再调:回调里若当场又投了一次,记录投递的数组会扩容。
	void AnswerCredit(std::size_t index, GiftOutcome outcome)
	{
		ASSERT_LT(index, creditDispatches.size());
		const PlayerAppearanceSystem::GiftDispatchDone done = creditDispatches[index].done;
		done(outcome);
	}

	std::size_t SaveCount(const std::string &reason) const
	{
		std::size_t count = 0;
		for (const std::string &recorded : saveReasons)
		{
			if (recorded == reason)
			{
				++count;
			}
		}
		return count;
	}

	entt::entity recipient{entt::null};
	SpiritShopGoodsTable originalShowcaseVoucherGoods;
	PlayerAppearanceSystem::GiftSocialVerdict socialVerdict{true, false, true};
	bool socialCheckSendable{true};
	std::vector<SocialCheck> socialChecks;
	std::vector<CosmeticGiftSendResultNotify> sendResults;
	std::vector<CreditDispatch> creditDispatches;
};

// 送礼入口的几种拒绝都发生在扣灵石之前:一分不扣、不留待投递、不占周次数。
TEST_F(CosmeticGiftExactlyOnceTest, RefusedSendsDeductNothingAndLeaveNoPendingDelivery)
{
	// 只有绑定灵石:严拒,绝不混扣绑定灵石。
	ASSERT_EQ(CurrencySystem::AddCurrency(player, kCurrencyBindDiamond, 500, TX_GM_GRANT, 1), kSuccess);
	EXPECT_EQ(SendGift(ShowcaseGiftRequest(14001)), static_cast<uint32_t>(kCosmeticGiftCurrencyNotEnough));
	EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyBindDiamond), 500u);

	// 补上真实灵石,但不是 7 天好友:严拒。
	ASSERT_NO_FATAL_FAILURE(GiveDiamonds(player, 500));
	socialVerdict.friendsFor7Days = false;
	EXPECT_EQ(SendGift(ShowcaseGiftRequest(14001)), static_cast<uint32_t>(kCosmeticGiftNotFriend7Days));
	socialVerdict.friendsFor7Days = true;

	// 有一方拉黑了另一方:严拒。
	socialVerdict.hasBlock = true;
	EXPECT_EQ(SendGift(ShowcaseGiftRequest(14001)), static_cast<uint32_t>(kCosmeticGiftNotFriend7Days));
	socialVerdict.hasBlock = false;

	// friend 服务答不上来(调用失败、回了错误码):回服务不可用。
	socialVerdict.available = false;
	EXPECT_EQ(SendGift(ShowcaseGiftRequest(14001)), static_cast<uint32_t>(kCosmeticGiftServiceUnavailable));
	socialVerdict.available = true;

	// 校验根本发不出去(没有能发的 friend 节点):当场回服务不可用。
	socialCheckSendable = false;
	EXPECT_EQ(SendGift(ShowcaseGiftRequest(14001)), static_cast<uint32_t>(kCosmeticGiftServiceUnavailable));
	socialCheckSendable = true;

	// 专属不可买断项 #13:严拒。
	SendCosmeticGiftRequest exclusiveReq = ShowcaseGiftRequest(14001);
	exclusiveReq.set_target_id_u32(13);
	EXPECT_EQ(SendGift(exclusiveReq), static_cast<uint32_t>(kCosmeticGiftInvalidTarget));

	// 客户端看到的报价和服务端现价对不上:严拒。
	SendCosmeticGiftRequest stalePriceReq = ShowcaseGiftRequest(14001);
	stalePriceReq.set_expected_price_diamond(kShowcaseGiftPrice + 1);
	EXPECT_EQ(SendGift(stalePriceReq), static_cast<uint32_t>(kCosmeticGiftPriceChanged));

	// 送给自己:严拒。
	SendCosmeticGiftRequest selfReq = ShowcaseGiftRequest(14001);
	selfReq.set_target_player_id(kPlayerGuid);
	EXPECT_EQ(SendGift(selfReq), kInvalidParameter);

	EXPECT_EQ(Diamonds(player), 500u);
	EXPECT_EQ(ProfileOf(player).cosmetic_gift_pending_deliveries_size(), 0);
	EXPECT_EQ(ProfileOf(player).cosmetic_gift_sent_count(), 0u);
	EXPECT_TRUE(creditDispatches.empty());
	// 受赠方已经拥有不在送礼这一侧判(送礼方看不到对方的衣柜):由受赠方的执行器拒收、收件箱退款,
	// 见 AlreadyOwnedCreditIsRejectedWithTheOwnedReasonAndLeavesTheRecipientUntouched。

	// 拒绝都没有占用请求号:同一个请求号条件满足之后照常送成。
	EXPECT_NE(SendShowcaseGift(14001), 0u);
	EXPECT_EQ(Diamonds(player), 420u);
}

// 赠礼的价和能不能送,与「自己买」看同一份百宝阁配置(设计 §6.12)。快照下发的价就是下单要回传的价;
// 策划改价、下架、改成限购、过了售卖期,快照和下单两边同时变。
TEST_F(CosmeticGiftExactlyOnceTest, GiftPriceAndAvailabilityFollowTheShop)
{
	const auto snapshot = [this]
	{
		PlayerAppearanceInfo info;
		PlayerAppearanceSystem::FillInfo(player, kNowSec, info);
		return info;
	};
	// 目录里某一行的赠礼价;没有这一行回一个不可能的价,免得「找不到」被当成「不能送」。
	const auto priceOf = [](const auto &rows, uint32_t configId) -> uint64_t
	{
		for (const auto &row : rows)
		{
			if (row.config_id() == configId)
			{
				return row.gift_price_diamond();
			}
		}
		return std::numeric_limits<uint64_t>::max();
	};
	const auto shopPrice = [](uint32_t goodsId) -> uint64_t
	{
		const auto *goods = SpiritShopGoodsTableManager::Instance().FindByIdSilent(goodsId).first;
		return goods != nullptr ? goods->price() : 0;
	};

	// 四类外观都按各自解锁卡在百宝阁的现价(301 形象卡、303 幻化符、304 特效卷、307 装饰券);专属获取的没有解锁券,送不了。
	ASSERT_GT(shopPrice(301), 0u);
	ASSERT_GT(shopPrice(303), 0u);
	ASSERT_GT(shopPrice(304), 0u);
	const PlayerAppearanceInfo initial = snapshot();
	EXPECT_EQ(initial.character_gift_price_diamond(), shopPrice(301));
	EXPECT_EQ(priceOf(initial.pet_cosmetics(), 1), shopPrice(303));
	EXPECT_EQ(priceOf(initial.pet_cosmetics(), 3), 0u);
	EXPECT_EQ(priceOf(initial.skill_vfx_cosmetics(), 1), shopPrice(304));
	EXPECT_EQ(priceOf(initial.skill_vfx_cosmetics(), 3), 0u);
	EXPECT_EQ(priceOf(initial.showcase_cosmetics(), 1), kShowcaseGiftPrice);
	EXPECT_EQ(priceOf(initial.showcase_cosmetics(), 13), 0u);

	// 改价:快照跟着变;还拿旧价来的回「报价已变」,一分不扣;照新价送成,扣的、记进礼单的都是新价。
	constexpr uint64_t kNewPrice = kShowcaseGiftPrice + 10;
	ASSERT_NO_FATAL_FAILURE(GiveDiamonds(player, 500));
	ShowcaseVoucherGoods().set_price(kNewPrice);
	EXPECT_EQ(priceOf(snapshot().showcase_cosmetics(), 1), kNewPrice);
	EXPECT_EQ(SendGift(ShowcaseGiftRequest(14001)), static_cast<uint32_t>(kCosmeticGiftPriceChanged));
	EXPECT_EQ(Diamonds(player), 500u);
	SendCosmeticGiftRequest atNewPrice = ShowcaseGiftRequest(14001);
	atNewPrice.set_expected_price_diamond(kNewPrice);
	EXPECT_EQ(SendGift(atNewPrice), kSuccess);
	EXPECT_EQ(Diamonds(player), 500u - kNewPrice);
	ASSERT_EQ(ProfileOf(player).cosmetic_gift_pending_deliveries_size(), 1);
	EXPECT_EQ(ProfileOf(player).cosmetic_gift_pending_deliveries(0).paid_diamond(), kNewPrice);

	// 自己现在买不到、或只能限量买的,都不能送:快照回 0,硬发回「不支持赠礼」,一分不扣。
	const SpiritShopGoodsTable onSale = ShowcaseVoucherGoods();
	atNewPrice.set_client_request_id(14002);
	const auto expectNotGiftable = [&](const char *why, const auto &change)
	{
		SCOPED_TRACE(why);
		ShowcaseVoucherGoods() = onSale;
		change(ShowcaseVoucherGoods());
		EXPECT_EQ(priceOf(snapshot().showcase_cosmetics(), 1), 0u);
		EXPECT_EQ(SendGift(atNewPrice), static_cast<uint32_t>(kCosmeticGiftInvalidTarget));
	};
	expectNotGiftable("off the shelf", [](SpiritShopGoodsTable &goods) { goods.set_enabled(0); });
	expectNotGiftable("limited per player", [](SpiritShopGoodsTable &goods) { goods.set_limit_count(1); });
	expectNotGiftable("only for low levels", [](SpiritShopGoodsTable &goods) { goods.set_max_level(30); });
	expectNotGiftable("sale ended", [](SpiritShopGoodsTable &goods) { goods.set_end_time_ms(kNowMs); });
	expectNotGiftable("not sold for real diamonds",
					  [](SpiritShopGoodsTable &goods) { goods.set_currency_type(kCurrencyBindDiamond); });
	EXPECT_EQ(Diamonds(player), 500u - kNewPrice);
}

// 游历手记典藏能不能送、多少钱,和自己解锁(PlayerTravelPassSystem::UnlockPremium)看同一份配置;快照里的赠礼价与送礼判定出自同一个函数。
// 送礼人自己先解锁这一期:这时 open_for_unlock 恒为 false,客户端只能靠赠礼价知道还能不能送。
// 期内送出、过期之后才到账的照样授予:灵石是在售卖期内付的,受赠方那一侧只看这一期还启不启用。
TEST_F(CosmeticGiftExactlyOnceTest, TravelPassIsGiftableOnlyForRealDiamondsInsideItsSaleWindow)
{
	constexpr uint32_t kPassId = 2;
	auto *season = const_cast<TravelPassSeasonTable *>(TravelPassSeasonTableManager::Instance().FindByIdSilent(kPassId).first);
	ASSERT_NE(season, nullptr);
	const TravelPassSeasonTable original = *season;
	const uint64_t price = original.premium_price();
	ASSERT_NO_FATAL_FAILURE(GiveDiamonds(player, static_cast<int64_t>(price) * 2));
	SendCosmeticGiftRequest req = ShowcaseGiftRequest(14001);
	req.set_target_kind(COSMETIC_GIFT_TARGET_TRAVEL_PASS);
	req.set_target_id_u32(kPassId);
	req.set_expected_price_diamond(price);
	ASSERT_EQ(PlayerTravelPassSystem::GrantPremiumFromGift(player, kPassId, kNowMs), kSuccess);

	const auto giftPriceInSnapshot = [&]
	{
		TravelPassSnapshot snapshot;
		EXPECT_EQ(PlayerTravelPassSystem::GetState(player, kNowMs, kPassId, snapshot), kSuccess);
		EXPECT_EQ(snapshot.pass_id(), kPassId);
		return snapshot.premium_gift_price_diamond();
	};
	const auto expectNotGiftable = [&](const char *why)
	{
		EXPECT_EQ(giftPriceInSnapshot(), 0u) << why;
		EXPECT_EQ(SendGift(req), static_cast<uint32_t>(kCosmeticGiftInvalidTarget)) << why;
	};
	season->set_starts_at_ms(kNowMs + 1);
	season->set_ends_at_ms(0);
	expectNotGiftable("还没开售");
	season->set_starts_at_ms(0);
	season->set_ends_at_ms(kNowMs);
	expectNotGiftable("已经过期");
	season->set_ends_at_ms(kNowMs + 1);
	season->set_premium_currency_type(kCurrencyBindDiamond);
	expectNotGiftable("这一期收绑定灵石,赠礼只收真实灵石");
	season->set_premium_currency_type(kCurrencyDiamond);
	season->set_enabled(0);
	expectNotGiftable("这一期停用了");
	season->set_enabled(1);
	EXPECT_EQ(Diamonds(player), price * 2);

	EXPECT_EQ(giftPriceInSnapshot(), price);
	EXPECT_EQ(SendGift(req), kSuccess);
	EXPECT_EQ(Diamonds(player), price);
	season->set_ends_at_ms(kNowMs);
	EXPECT_EQ(PlayerAppearanceSystem::ApplyCosmeticGiftCredit(
				  recipient, CreditBytes(880040, COSMETIC_GIFT_TARGET_TRAVEL_PASS, kPassId, price))
				  .kind,
			  PlayerInboxExecKind::kApplied);
	EXPECT_TRUE(PlayerTravelPassSystem::HasPremiumUnlocked(recipient, kPassId));
	*season = original;
}

// 设计 §2.3 第 2 条:先落盘,后投递。送礼那一帧只改本地、不往外发;存盘提交之后才投,对方收下之后删记录。
TEST_F(CosmeticGiftExactlyOnceTest, GiftIsDispatchedOnlyAfterTheSaveCommitsAndIsDeletedOnceAccepted)
{
	ASSERT_NO_FATAL_FAILURE(GiveDiamonds(player, 500));
	const PlayerAllData beforeSend = SnapshotOf(player);

	const uint64_t giftOrderId = SendShowcaseGift(14001);
	ASSERT_NE(giftOrderId, 0u);
	EXPECT_EQ(Diamonds(player), 420u);

	// 扣灵石的同一帧里,存档多了一条待投递记录:礼单号、受赠方、标的、金额、签发时刻都按这一刻定死。
	ASSERT_EQ(ProfileOf(player).cosmetic_gift_pending_deliveries_size(), 1);
	const CosmeticGiftPendingDelivery record = ProfileOf(player).cosmetic_gift_pending_deliveries(0);
	EXPECT_EQ(record.gift_order_id(), giftOrderId);
	EXPECT_EQ(record.target_player_id(), kGiftRecipientGuid);
	EXPECT_EQ(record.target_kind(), static_cast<uint32_t>(COSMETIC_GIFT_TARGET_SHOWCASE));
	EXPECT_EQ(record.target_id_u32(), 1u);
	EXPECT_EQ(record.paid_diamond(), 80u);
	EXPECT_EQ(record.issued_at_ms(), kNowMs);
	EXPECT_EQ(ProfileOf(player).cosmetic_gift_sent_count(), 1u);
	EXPECT_EQ(SaveCount("cosmetic_gift_sent"), 1u);

	// 存盘还没提交:什么都没投。节拍怎么走、一份送礼之前压出去的旧存盘提交了,都不投。
	EXPECT_TRUE(creditDispatches.empty());
	PlayerAppearanceSystem::Tick(kNowSec + 100, kEveryGiftRetryDueMs);
	PlayerAppearanceSystem::OnSaveCommitted(kPlayerGuid, beforeSend, kNowMs);
	PlayerAppearanceSystem::Tick(kNowSec + 101, kEveryGiftRetryDueMs);
	EXPECT_TRUE(creditDispatches.empty());

	// 含这条记录的存盘提交了:投一次,内容逐字段来自记录。
	CommitSave(kPlayerGuid, player);
	ASSERT_EQ(creditDispatches.size(), 1u);
	EXPECT_EQ(creditDispatches[0].targetPlayerId, kGiftRecipientGuid);
	EXPECT_EQ(creditDispatches[0].issuedAtMs, kNowMs);
	EXPECT_EQ(creditDispatches[0].payload.gift_id(), giftOrderId);
	EXPECT_EQ(creditDispatches[0].payload.sender_player_id(), kPlayerGuid);
	EXPECT_EQ(creditDispatches[0].payload.target_kind(), static_cast<uint32_t>(COSMETIC_GIFT_TARGET_SHOWCASE));
	EXPECT_EQ(creditDispatches[0].payload.target_id_u32(), 1u);
	EXPECT_EQ(creditDispatches[0].payload.paid_diamond(), 80u);

	// 在途期间又有存盘提交(还是这条记录):不重复投。
	CommitSave(kPlayerGuid, player);
	EXPECT_EQ(creditDispatches.size(), 1u);

	// 受赠方的收件箱收下:删记录、压一次存盘,灵石不动。
	ASSERT_NO_FATAL_FAILURE(AnswerCredit(0, GiftOutcome::kAccepted));
	EXPECT_EQ(ProfileOf(player).cosmetic_gift_pending_deliveries_size(), 0);
	EXPECT_EQ(SaveCount("cosmetic_gift_delivered"), 1u);
	EXPECT_EQ(Diamonds(player), 420u);

	// 同一个回调又来一次(而且改口说对方不存在)、之后的存盘提交与节拍:都不再有任何动作,更不会退款。
	ASSERT_NO_FATAL_FAILURE(AnswerCredit(0, GiftOutcome::kRejectedTargetGone));
	CommitSave(kPlayerGuid, player);
	PlayerAppearanceSystem::Tick(kNowSec + 200, kEveryGiftRetryDueMs);
	EXPECT_EQ(creditDispatches.size(), 1u);
	EXPECT_EQ(Diamonds(player), 420u);
	EXPECT_EQ(SaveCount("cosmetic_gift_delivered"), 1u);
	EXPECT_EQ(SaveCount("cosmetic_gift_undeliverable_refunded"), 0u);

	// 受赠方执行这条入账:拿到 #1,报 APPLIED(收件箱只在 REJECTED / VOIDED 时给送礼方记退款)。
	const std::string creditBytes = creditDispatches[0].payload.SerializeAsString();
	EXPECT_EQ(PlayerAppearanceSystem::ApplyCosmeticGiftCredit(recipient, creditBytes).kind, PlayerInboxExecKind::kApplied);
	EXPECT_TRUE(OwnsShowcase(recipient, 1));
}

// 设计 §2.3 第 3 条:结局未知不退款。超时、失败只保留记录重投;进程重启后由载入对账接着投,内容一个字节都不变。
TEST_F(CosmeticGiftExactlyOnceTest, UnknownOutcomeNeverRefundsAndTheGiftIsRedeliveredAfterReload)
{
	ASSERT_NO_FATAL_FAILURE(GiveDiamonds(player, 500));
	ASSERT_NE(SendShowcaseGift(14001), 0u);
	CommitSave(kPlayerGuid, player);
	ASSERT_EQ(creditDispatches.size(), 1u);
	const std::string firstBytes = creditDispatches[0].payload.SerializeAsString();

	// 结局未知(超时、发不出去、对方收件箱满……):灵石不退,记录还在,没有任何退款存盘。
	ASSERT_NO_FATAL_FAILURE(AnswerCredit(0, GiftOutcome::kOutcomeUnknown));
	EXPECT_EQ(Diamonds(player), 420u);
	ASSERT_EQ(ProfileOf(player).cosmetic_gift_pending_deliveries_size(), 1);
	EXPECT_EQ(SaveCount("cosmetic_gift_undeliverable_refunded"), 0u);

	// 退避没到点不重投;到点重投,礼单号、签发时刻、载荷字节与第一次完全相同(对方收件箱据此判重)。
	PlayerAppearanceSystem::Tick(kNowSec, kNoGiftRetryDueMs);
	EXPECT_EQ(creditDispatches.size(), 1u);
	PlayerAppearanceSystem::Tick(kNowSec, kEveryGiftRetryDueMs);
	ASSERT_EQ(creditDispatches.size(), 2u);
	EXPECT_EQ(creditDispatches[1].payload.SerializeAsString(), firstBytes);
	EXPECT_EQ(creditDispatches[1].issuedAtMs, creditDispatches[0].issuedAtMs);
	EXPECT_EQ(creditDispatches[1].targetPlayerId, kGiftRecipientGuid);

	// 第二次投递还在途,进程重启:运行期状态全没了,存档里的记录还在。载入对账接着投第三次,内容仍然相同。
	RestartAndReload(player);
	ASSERT_EQ(creditDispatches.size(), 3u);
	EXPECT_EQ(creditDispatches[2].payload.SerializeAsString(), firstBytes);
	EXPECT_EQ(creditDispatches[2].issuedAtMs, creditDispatches[0].issuedAtMs);
	EXPECT_EQ(Diamonds(player), 420u);

	// 重启之前那两次投递的回调这时才回来,还说「对方不存在」:都对不上现在在途的这一次,不作数,不能据此退款。
	ASSERT_NO_FATAL_FAILURE(AnswerCredit(0, GiftOutcome::kRejectedTargetGone));
	ASSERT_NO_FATAL_FAILURE(AnswerCredit(1, GiftOutcome::kRejectedTargetGone));
	EXPECT_EQ(Diamonds(player), 420u);
	ASSERT_EQ(ProfileOf(player).cosmetic_gift_pending_deliveries_size(), 1);

	// 第三次被收下:删记录。全程一分没退。
	ASSERT_NO_FATAL_FAILURE(AnswerCredit(2, GiftOutcome::kAccepted));
	EXPECT_EQ(ProfileOf(player).cosmetic_gift_pending_deliveries_size(), 0);
	EXPECT_EQ(Diamonds(player), 420u);
	EXPECT_EQ(SaveCount("cosmetic_gift_undeliverable_refunded"), 0u);
}

// 设计 §2.3 第 3 条:只有对方收件箱明确的终局拒绝才退灵石,退灵石与删记录同一帧,而且只退一次。
TEST_F(CosmeticGiftExactlyOnceTest, TerminalRejectionRefundsExactlyOnce)
{
	ASSERT_NO_FATAL_FAILURE(GiveDiamonds(player, 500));
	const uint64_t giftOrderId = SendShowcaseGift(14001);
	ASSERT_NE(giftOrderId, 0u);
	CommitSave(kPlayerGuid, player);
	ASSERT_EQ(creditDispatches.size(), 1u);

	// 受赠方角色已经不存在:原数退回,记录同一帧删掉,压一次存盘。
	ASSERT_NO_FATAL_FAILURE(AnswerCredit(0, GiftOutcome::kRejectedTargetGone));
	EXPECT_EQ(Diamonds(player), 500u);
	EXPECT_EQ(ProfileOf(player).cosmetic_gift_pending_deliveries_size(), 0);
	EXPECT_EQ(SaveCount("cosmetic_gift_undeliverable_refunded"), 1u);
	// 周次数记的是「送出过几次」,退款不把它减回去。
	EXPECT_EQ(ProfileOf(player).cosmetic_gift_sent_count(), 1u);

	// 同一个终局再回多少次、之后的存盘提交、节拍、重启载入:都不会退第二次,也不会再投。
	ASSERT_NO_FATAL_FAILURE(AnswerCredit(0, GiftOutcome::kRejectedTargetGone));
	CommitSave(kPlayerGuid, player);
	PlayerAppearanceSystem::Tick(kNowSec + 100, kEveryGiftRetryDueMs);
	RestartAndReload(player);
	ASSERT_NO_FATAL_FAILURE(AnswerCredit(0, GiftOutcome::kRejectedTargetGone));
	EXPECT_EQ(Diamonds(player), 500u);
	EXPECT_EQ(creditDispatches.size(), 1u);
	EXPECT_EQ(SaveCount("cosmetic_gift_undeliverable_refunded"), 1u);

	// 退款之后同一个请求号重放:回原来的礼单号,不再扣,也不再生成待投递。
	SendCosmeticGiftResponse replayResp;
	ASSERT_EQ(PlayerAppearanceSystem::SendCosmeticGift(player, ShowcaseGiftRequest(14001), kNowSec, replayResp), kSuccess);
	EXPECT_TRUE(replayResp.replayed());
	EXPECT_EQ(replayResp.gift_order_id(), giftOrderId);
	EXPECT_EQ(Diamonds(player), 500u);
	EXPECT_EQ(ProfileOf(player).cosmetic_gift_pending_deliveries_size(), 0);
}

// 终局答复回来时送礼方正冻结(归属交接在途):落结局是存档改动,此刻一个字都不动;解冻后重投,对方回同一个终局,这时才退。
TEST_F(CosmeticGiftExactlyOnceTest, TerminalRejectionWhileTheSenderIsFrozenIsRefundedOnceAfterTheFreezeEnds)
{
	ASSERT_NO_FATAL_FAILURE(GiveDiamonds(player, 500));
	ASSERT_NE(SendShowcaseGift(14001), 0u);
	CommitSave(kPlayerGuid, player);
	ASSERT_EQ(creditDispatches.size(), 1u);

	tlsEcs.actorRegistry.emplace<PlayerFrozenComp>(player);
	ASSERT_NO_FATAL_FAILURE(AnswerCredit(0, GiftOutcome::kRejectedTargetGone));
	EXPECT_EQ(Diamonds(player), 420u);
	ASSERT_EQ(ProfileOf(player).cosmetic_gift_pending_deliveries_size(), 1);

	// 冻结期间到点也不发:发了,结局回来还是落不了。
	PlayerAppearanceSystem::Tick(kNowSec, kEveryGiftRetryDueMs);
	EXPECT_EQ(creditDispatches.size(), 1u);

	tlsEcs.actorRegistry.remove<PlayerFrozenComp>(player);
	PlayerAppearanceSystem::Tick(kNowSec, kEveryGiftRetryDueMs);
	ASSERT_EQ(creditDispatches.size(), 2u);
	ASSERT_NO_FATAL_FAILURE(AnswerCredit(1, GiftOutcome::kRejectedTargetGone));
	EXPECT_EQ(Diamonds(player), 500u);
	EXPECT_EQ(ProfileOf(player).cosmetic_gift_pending_deliveries_size(), 0);
	EXPECT_EQ(SaveCount("cosmetic_gift_undeliverable_refunded"), 1u);
}

// 「签发已过收件箱时间窗」这个终局只在本节点的钟也认为过了签发窗加余量(7 天 + 1 小时)时才采信:没到就回过期,
// 是窗口边界上的副本钟差、结局映射写错或两边时钟差得离谱,按结局未知处理,不退款。
TEST_F(CosmeticGiftExactlyOnceTest, IssueExpiredRefundsOnlyWhenTheGiftWasIssuedLongAgo)
{
	ASSERT_NO_FATAL_FAILURE(GiveDiamonds(player, 500));

	// 1. 刚签发的礼单被回「已过期」:不采信 —— 不退款,留着记录,到点重投,之后被收下。
	ASSERT_NE(SendShowcaseGift(14001, TimeSystem::NowSecondsUTC()), 0u);
	CommitSave(kPlayerGuid, player);
	ASSERT_EQ(creditDispatches.size(), 1u);
	ASSERT_NO_FATAL_FAILURE(AnswerCredit(0, GiftOutcome::kRejectedIssueExpired));
	EXPECT_EQ(Diamonds(player), 420u);
	ASSERT_EQ(ProfileOf(player).cosmetic_gift_pending_deliveries_size(), 1);
	PlayerAppearanceSystem::Tick(kNowSec, kEveryGiftRetryDueMs);
	ASSERT_EQ(creditDispatches.size(), 2u);
	ASSERT_NO_FATAL_FAILURE(AnswerCredit(1, GiftOutcome::kAccepted));
	EXPECT_EQ(ProfileOf(player).cosmetic_gift_pending_deliveries_size(), 0);
	EXPECT_EQ(Diamonds(player), 420u);

	// 2. 很久以前签发、一直没投进去的礼单被回「已过期」:对方收件箱证明它没收过、也不会再收,原数退回一次。
	ASSERT_NE(SendShowcaseGift(14002, kGiftIssuedLongAgoSec), 0u);
	EXPECT_EQ(Diamonds(player), 340u);
	CommitSave(kPlayerGuid, player);
	ASSERT_EQ(creditDispatches.size(), 3u);
	EXPECT_EQ(creditDispatches[2].issuedAtMs, kGiftIssuedLongAgoSec * 1000ull);
	ASSERT_NO_FATAL_FAILURE(AnswerCredit(2, GiftOutcome::kRejectedIssueExpired));
	EXPECT_EQ(Diamonds(player), 420u);
	EXPECT_EQ(ProfileOf(player).cosmetic_gift_pending_deliveries_size(), 0);
	EXPECT_EQ(SaveCount("cosmetic_gift_undeliverable_refunded"), 1u);

	// 3. 六天前签发(按本节点的钟还在 7 天签发窗里)却被回「已过期」:窗口边界上收件箱副本的钟差就能造成,
	//    同一张礼单另一次在途的投递还可能被钟慢的副本收下,所以不采信、不退款,留着记录重投。
	ASSERT_NE(SendShowcaseGift(14003, TimeSystem::NowSecondsUTC() - 6ull * 86'400ull), 0u);
	EXPECT_EQ(Diamonds(player), 340u);
	CommitSave(kPlayerGuid, player);
	ASSERT_EQ(creditDispatches.size(), 4u);
	ASSERT_NO_FATAL_FAILURE(AnswerCredit(3, GiftOutcome::kRejectedIssueExpired));
	EXPECT_EQ(Diamonds(player), 340u);
	EXPECT_EQ(ProfileOf(player).cosmetic_gift_pending_deliveries_size(), 1);
	EXPECT_EQ(SaveCount("cosmetic_gift_undeliverable_refunded"), 1u);
}

// 设计 §2.3 第 1 条:礼单号是发号器永久 ID。本系统的运行期状态重置(进程重启)之后不会从头再数;
// 同一个 client_request_id 的重放从请求账本读回同一个礼单号;号源没号时在任何改动之前拒绝。
TEST_F(CosmeticGiftExactlyOnceTest, GiftOrderIdsComeFromTheIdIssuerAndNeverRepeatAcrossRestart)
{
	ASSERT_NO_FATAL_FAILURE(GiveDiamonds(player, 500));
	const uint64_t firstGiftId = SendShowcaseGift(14001);
	ASSERT_NE(firstGiftId, 0u);
	EXPECT_GE(firstGiftId, kGiftIdSegmentLo);
	EXPECT_LT(firstGiftId, kGiftIdSegmentHi);

	// 同键同参重放:回同一个礼单号,不再扣,不多记一条待投递。
	SendCosmeticGiftResponse replayResp;
	ASSERT_EQ(PlayerAppearanceSystem::SendCosmeticGift(player, ShowcaseGiftRequest(14001), kNowSec, replayResp), kSuccess);
	EXPECT_TRUE(replayResp.replayed());
	EXPECT_EQ(replayResp.gift_order_id(), firstGiftId);
	EXPECT_EQ(replayResp.spent_diamond(), 80u);
	EXPECT_EQ(Diamonds(player), 420u);
	EXPECT_EQ(ProfileOf(player).cosmetic_gift_pending_deliveries_size(), 1);

	// 进程重启:本系统的运行期状态清空,新进程从发号器领到的是另一段号。
	PlayerAppearanceSystem::ResetTestState();
	InstallGiftHooks();
	ASSERT_TRUE(ArmGiftOrderIdSegment(kGiftIdSegmentAfterRestartLo, kGiftIdSegmentAfterRestartHi));

	const uint64_t secondGiftId = SendShowcaseGift(14002);
	ASSERT_NE(secondGiftId, 0u);
	EXPECT_NE(secondGiftId, firstGiftId);
	EXPECT_GE(secondGiftId, kGiftIdSegmentAfterRestartLo);
	EXPECT_LT(secondGiftId, kGiftIdSegmentAfterRestartHi);
	EXPECT_EQ(Diamonds(player), 340u);

	// 重启之后重放第一笔的请求号:请求账本在存档里,回的还是第一笔的礼单号,不再扣。
	SendCosmeticGiftResponse replayAfterRestart;
	ASSERT_EQ(PlayerAppearanceSystem::SendCosmeticGift(player, ShowcaseGiftRequest(14001), kNowSec, replayAfterRestart),
			  kSuccess);
	EXPECT_TRUE(replayAfterRestart.replayed());
	EXPECT_EQ(replayAfterRestart.gift_order_id(), firstGiftId);
	EXPECT_EQ(Diamonds(player), 340u);

	// 两条待投递记录各带各的礼单号。
	ASSERT_EQ(ProfileOf(player).cosmetic_gift_pending_deliveries_size(), 2);
	EXPECT_EQ(ProfileOf(player).cosmetic_gift_pending_deliveries(0).gift_order_id(), firstGiftId);
	EXPECT_EQ(ProfileOf(player).cosmetic_gift_pending_deliveries(1).gift_order_id(), secondGiftId);

	// 号源没号(发号器不通):在任何改动之前拒绝 —— 不扣灵石、不记记录、不占周次数、不占请求号。
	tlsGuidSegmentRegistry.Get(GuidKind::kTxLog).Reset();
	EXPECT_EQ(SendGift(ShowcaseGiftRequest(14003)), static_cast<uint32_t>(kCosmeticGiftServiceUnavailable));
	EXPECT_EQ(Diamonds(player), 340u);
	EXPECT_EQ(ProfileOf(player).cosmetic_gift_pending_deliveries_size(), 2);
	EXPECT_EQ(ProfileOf(player).cosmetic_gift_sent_count(), 2u);

	// 号源恢复后同一个请求号再来:上一次没有留下账本记录,当成一笔新请求照常成功,礼单号又是新的。
	ASSERT_TRUE(ArmGiftOrderIdSegment(kGiftIdSegmentAfterOutageLo, kGiftIdSegmentAfterOutageHi));
	const uint64_t thirdGiftId = SendShowcaseGift(14003);
	ASSERT_NE(thirdGiftId, 0u);
	EXPECT_NE(thirdGiftId, firstGiftId);
	EXPECT_NE(thirdGiftId, secondGiftId);
	EXPECT_EQ(Diamonds(player), 260u);
}

// 投递注入点一直不回调:满 30 秒按结局未知处理(不退款),退避后重投;此后迟到的那一次回调不作数。
TEST_F(CosmeticGiftExactlyOnceTest, DispatchWithoutAnAnswerTimesOutAsUnknownAndTheLateAnswerIsIgnored)
{
	ASSERT_NO_FATAL_FAILURE(GiveDiamonds(player, 500));
	ASSERT_NE(SendShowcaseGift(14001), 0u);
	CommitSave(kPlayerGuid, player, kNowMs);
	ASSERT_EQ(creditDispatches.size(), 1u);

	// 在途不满 30 秒:不动。
	const uint64_t timedOutAtMs = kNowMs + player_appearance::kCosmeticGiftDispatchTimeoutMs;
	PlayerAppearanceSystem::Tick(kNowSec + 29, timedOutAtMs - 1);
	EXPECT_EQ(creditDispatches.size(), 1u);
	// 满 30 秒的这一拍只记超时、排重投(第一次退避 2 秒),不当场重投。
	const uint64_t firstRetryDelayMs = player_appearance::CosmeticGiftDispatchRetryDelayMs(1);
	PlayerAppearanceSystem::Tick(kNowSec + 30, timedOutAtMs);
	PlayerAppearanceSystem::Tick(kNowSec + 31, timedOutAtMs + firstRetryDelayMs - 1);
	EXPECT_EQ(creditDispatches.size(), 1u);
	PlayerAppearanceSystem::Tick(kNowSec + 32, timedOutAtMs + firstRetryDelayMs);
	ASSERT_EQ(creditDispatches.size(), 2u);
	EXPECT_EQ(Diamonds(player), 420u);

	// 第一次投递的回调这时才回来说「对方不存在」:第二次已经在途,它不作数 —— 不退款,记录还在。
	ASSERT_NO_FATAL_FAILURE(AnswerCredit(0, GiftOutcome::kRejectedTargetGone));
	EXPECT_EQ(Diamonds(player), 420u);
	ASSERT_EQ(ProfileOf(player).cosmetic_gift_pending_deliveries_size(), 1);

	// 第二次的回调才算数。
	ASSERT_NO_FATAL_FAILURE(AnswerCredit(1, GiftOutcome::kAccepted));
	EXPECT_EQ(ProfileOf(player).cosmetic_gift_pending_deliveries_size(), 0);
	EXPECT_EQ(Diamonds(player), 420u);
}

// 没装测试投递注入点时走生产投递(cosmetic_gift_remote::DispatchCredit)。单测进程里没有场景密钥、也没有能发的收件箱节点,
// 生产投递当场回结局未知:记录原样留着,不退、不删,按退避重投;到了能投的地方,载入对账把它投出去。
TEST_F(CosmeticGiftExactlyOnceTest, ProductionDispatcherThatCannotSendKeepsTheGiftPending)
{
	ASSERT_NO_FATAL_FAILURE(GiveDiamonds(player, 500));
	ASSERT_NE(SendShowcaseGift(14001), 0u);

	PlayerAppearanceSystem::ResetTestState();
	PlayerAppearanceSystem::TestHooks production;
	production.save = [this](entt::entity /*p*/, const char *reason)
	{
		saveReasons.emplace_back(reason);
	};
	production.directorySync = [](const data_service::UpdateRoleAppearanceRequest & /*req*/,
								  PlayerAppearanceSystem::DirectorySyncDone /*done*/)
	{
		return true;
	};
	PlayerAppearanceSystem::SetTestHooks(std::move(production));
	PlayerAppearanceSystem::OnPlayerLoaded(player, kNowSec);
	CommitSave(kPlayerGuid, player);
	PlayerAppearanceSystem::Tick(kNowSec + 100, kEveryGiftRetryDueMs);
	PlayerAppearanceSystem::Tick(kNowSec + 200, kEveryGiftRetryDueMs);
	EXPECT_TRUE(creditDispatches.empty());
	EXPECT_EQ(ProfileOf(player).cosmetic_gift_pending_deliveries_size(), 1);
	EXPECT_EQ(Diamonds(player), 420u);
	EXPECT_EQ(SaveCount("cosmetic_gift_undeliverable_refunded"), 0u);

	RestartAndReload(player);
	ASSERT_EQ(creditDispatches.size(), 1u);
	ASSERT_NO_FATAL_FAILURE(AnswerCredit(0, GiftOutcome::kAccepted));
	EXPECT_EQ(ProfileOf(player).cosmetic_gift_pending_deliveries_size(), 0);
}

// 设计 §2.3 第 4 条:入账落不到受赠方身上时,执行器只回 kRejected 和原因码,受赠方存档一个字节都不动 —— 不记待退回、
// 不压存盘、不往外投。欠送礼方的退款由收件箱在确认这条为 REJECTED 的同一个事务里记进退款发件表,再由它的退款循环
// 投回送礼方(player_inbox gift_refund.go,Go 单测与集成测试覆盖)。已经拥有时原因码是 kCosmeticGiftTargetAlreadyOwned,
// 收件箱据此把退款原因记成 recipient_already_owned;没付灵石的赠礼同样回拒绝,收件箱见金额为 0 不记退款。
TEST_F(CosmeticGiftExactlyOnceTest, AlreadyOwnedCreditIsRejectedWithTheOwnedReasonAndLeavesTheRecipientUntouched)
{
	// 受赠方先从别处拿到了 #1(送礼时好友核对说没有,入账时已经有了)。
	ASSERT_EQ(PlayerAppearanceSystem::GrantShowcaseCosmetic(recipient, 1, kNowSec), kSuccess);
	const PlayerProfileComp before = ProfileOf(recipient);
	saveReasons.clear();

	for (const uint64_t paidDiamond : {uint64_t{80}, uint64_t{0}})
	{
		const PlayerInboxExecResult credited = PlayerAppearanceSystem::ApplyCosmeticGiftCredit(
			recipient, CreditBytes(880001u + paidDiamond, COSMETIC_GIFT_TARGET_SHOWCASE, 1, paidDiamond));
		EXPECT_EQ(credited.kind, PlayerInboxExecKind::kRejected) << "paid_diamond=" << paidDiamond;
		EXPECT_EQ(credited.reason, static_cast<uint32_t>(kCosmeticGiftTargetAlreadyOwned)) << "paid_diamond=" << paidDiamond;
	}

	// 受赠方存档原样、没压存盘;存盘提交和节拍之后也没有向任何人投递。
	EXPECT_TRUE(google::protobuf::util::MessageDifferencer::Equals(ProfileOf(recipient), before));
	EXPECT_TRUE(saveReasons.empty());
	CommitSave(kGiftRecipientGuid, recipient);
	PlayerAppearanceSystem::Tick(kNowSec + 100, kEveryGiftRetryDueMs);
	EXPECT_TRUE(creditDispatches.empty());
}

// 入账落不到受赠方身上的另一种情况:标的在受赠方这边确定授予不了(配置里没有这一项),提示码原样带回给收件箱,
// 收件箱据此记退款(原因 recipient_grant_rejected)。受赠方暂时不可改(冻结)不算拒绝:先停下、什么都不改,解冻后照常入账。
TEST_F(CosmeticGiftExactlyOnceTest, RejectedGrantReportsItsTipButATransientFreezeOnlyDefers)
{
	// 冻结:暂缓,不授予、什么都不改。
	const std::string creditBytes = CreditBytes(880020, COSMETIC_GIFT_TARGET_SHOWCASE, 1, 80);
	const PlayerProfileComp beforeFreeze = ProfileOf(recipient);
	tlsEcs.actorRegistry.emplace<PlayerFrozenComp>(recipient);
	EXPECT_EQ(PlayerAppearanceSystem::ApplyCosmeticGiftCredit(recipient, creditBytes).kind, PlayerInboxExecKind::kDefer);
	EXPECT_TRUE(google::protobuf::util::MessageDifferencer::Equals(ProfileOf(recipient), beforeFreeze));

	// 解冻后同一条入账照常生效。
	tlsEcs.actorRegistry.remove<PlayerFrozenComp>(recipient);
	EXPECT_EQ(PlayerAppearanceSystem::ApplyCosmeticGiftCredit(recipient, creditBytes).kind, PlayerInboxExecKind::kApplied);
	EXPECT_TRUE(OwnsShowcase(recipient, 1));

	// 配置里没有的排面装饰:确定性拒绝,提示码原样带回。
	const PlayerProfileComp beforeRejects = ProfileOf(recipient);
	saveReasons.clear();
	const PlayerInboxExecResult rejected = PlayerAppearanceSystem::ApplyCosmeticGiftCredit(
		recipient, CreditBytes(880021, COSMETIC_GIFT_TARGET_SHOWCASE, kUnknownShowcaseCosmeticId, 80));
	EXPECT_EQ(rejected.kind, PlayerInboxExecKind::kRejected);
	EXPECT_EQ(rejected.reason, static_cast<uint32_t>(kAppearanceInvalid));

	// 送出之后才停用的排面装饰:同样确定性拒绝(收件箱给送礼方退款),与形象、灵宠幻化、技能特效的授予一致。
	auto *disabledRow = const_cast<CosmeticShowcaseTable *>(CosmeticShowcaseTableManager::Instance().FindByIdSilent(2).first);
	ASSERT_NE(disabledRow, nullptr);
	disabledRow->set_enabled(0);
	const PlayerInboxExecResult disabledTarget = PlayerAppearanceSystem::ApplyCosmeticGiftCredit(
		recipient, CreditBytes(880023, COSMETIC_GIFT_TARGET_SHOWCASE, 2, 80));
	disabledRow->set_enabled(1);
	EXPECT_EQ(disabledTarget.kind, PlayerInboxExecKind::kRejected);
	EXPECT_EQ(disabledTarget.reason, static_cast<uint32_t>(kAppearanceInvalid));

	// 载荷本身不合法(金额超出可入账的范围):确定性拒绝,原因码是载荷不合法(收件箱入箱时按同一条规则拦下,正常走不到这里)。
	const PlayerInboxExecResult invalidPayload = PlayerAppearanceSystem::ApplyCosmeticGiftCredit(
		recipient,
		CreditBytes(880022, COSMETIC_GIFT_TARGET_SHOWCASE, 2, std::numeric_limits<uint64_t>::max()));
	EXPECT_EQ(invalidPayload.kind, PlayerInboxExecKind::kRejected);
	EXPECT_EQ(invalidPayload.reason, static_cast<uint32_t>(kPlayerInboxPayloadInvalid));
	EXPECT_FALSE(OwnsShowcase(recipient, 2));

	// 几次拒绝都没动受赠方存档、没压存盘。
	EXPECT_TRUE(google::protobuf::util::MessageDifferencer::Equals(ProfileOf(recipient), beforeRejects));
	EXPECT_TRUE(saveReasons.empty());
}

// 送礼方的上限:灵石已扣、还没被对方收件箱收下的赠礼满 5 笔就不收新单(收件箱不通时不再越扣越多)。
// 受赠方没有上限要守:入账做不成只回拒绝,退款义务记在收件箱的退款发件表里,不占受赠方存档。
TEST_F(CosmeticGiftExactlyOnceTest, PendingDeliveriesAreBounded)
{
	ASSERT_NO_FATAL_FAILURE(GiveDiamonds(player, 500));
	for (int i = 0; i < player_appearance::kCosmeticGiftMaxPendingDeliveries; ++i)
	{
		ASSERT_NE(SendShowcaseGift(14001u + static_cast<uint64_t>(i)), 0u);
	}
	ASSERT_EQ(ProfileOf(player).cosmetic_gift_pending_deliveries_size(),
			  player_appearance::kCosmeticGiftMaxPendingDeliveries);
	EXPECT_EQ(Diamonds(player), 100u);

	// 新的一周(周次数清零),但上一周的 5 笔都还没投进去:不收新单,一分不扣。
	ProfileOf(player).set_cosmetic_gift_sent_count(0);
	EXPECT_EQ(SendGift(ShowcaseGiftRequest(14100)), static_cast<uint32_t>(kCosmeticGiftServiceUnavailable));
	EXPECT_EQ(Diamonds(player), 100u);
	EXPECT_EQ(ProfileOf(player).cosmetic_gift_pending_deliveries_size(),
			  player_appearance::kCosmeticGiftMaxPendingDeliveries);

	// 投进去一笔、腾出位置之后,同一个请求号再来就成功。
	CommitSave(kPlayerGuid, player);
	ASSERT_EQ(creditDispatches.size(), static_cast<std::size_t>(player_appearance::kCosmeticGiftMaxPendingDeliveries));
	ASSERT_NO_FATAL_FAILURE(AnswerCredit(0, GiftOutcome::kAccepted));
	EXPECT_NE(SendShowcaseGift(14100), 0u);
	EXPECT_EQ(Diamonds(player), 20u);
}

// 设计 §2.5 第 1 条:送礼分两段。请求只做本地预检并发社交校验,回 pending,此刻一分不扣;校验回来复核通过才落账,
// 最终结果经推送回给送礼方。校验期间同一请求重发回 pending、不再多发一次校验;别的请求先不收;落账之后重发按账本重放。
TEST_F(CosmeticGiftExactlyOnceTest, SocialCheckRunsBeforeAnyDeductionAndTheResultIsPushed)
{
	ASSERT_NO_FATAL_FAILURE(GiveDiamonds(player, 500));
	SendCosmeticGiftResponse pending;
	ASSERT_EQ(PlayerAppearanceSystem::SendCosmeticGift(player, ShowcaseGiftRequest(14001), kNowSec, pending), kSuccess);
	EXPECT_TRUE(pending.pending());
	EXPECT_EQ(pending.gift_order_id(), 0u);
	ASSERT_EQ(socialChecks.size(), 1u);
	EXPECT_EQ(socialChecks[0].senderId, kPlayerGuid);
	EXPECT_EQ(socialChecks[0].targetId, kGiftRecipientGuid);
	EXPECT_EQ(Diamonds(player), 500u);
	EXPECT_EQ(ProfileOf(player).cosmetic_gift_pending_deliveries_size(), 0);
	EXPECT_EQ(ProfileOf(player).cosmetic_gift_sent_count(), 0u);

	// 校验在途:同一请求重发再回 pending,不多发校验;同一请求号换了内容按参数错拒;别的请求号先不收。
	SendCosmeticGiftResponse resent;
	ASSERT_EQ(PlayerAppearanceSystem::SendCosmeticGift(player, ShowcaseGiftRequest(14001), kNowSec, resent), kSuccess);
	EXPECT_TRUE(resent.pending());
	SendCosmeticGiftRequest changed = ShowcaseGiftRequest(14001);
	changed.set_target_id_u32(2);
	SendCosmeticGiftResponse ignored;
	EXPECT_EQ(PlayerAppearanceSystem::SendCosmeticGift(player, changed, kNowSec, ignored), kInvalidParameter);
	EXPECT_EQ(PlayerAppearanceSystem::SendCosmeticGift(player, ShowcaseGiftRequest(14002), kNowSec, ignored),
			  static_cast<uint32_t>(kRateLimitExceeded));
	EXPECT_EQ(socialChecks.size(), 1u);
	EXPECT_TRUE(sendResults.empty());

	// 校验通过:落账并推最终结果。
	ASSERT_NO_FATAL_FAILURE(AnswerSocialCheck(0, socialVerdict));
	ASSERT_EQ(sendResults.size(), 1u);
	const CosmeticGiftSendResultNotify &result = sendResults[0];
	EXPECT_EQ(result.error_message().id(), 0u);
	EXPECT_EQ(result.client_request_id(), 14001u);
	EXPECT_NE(result.gift_order_id(), 0u);
	EXPECT_EQ(result.spent_diamond(), 80u);
	EXPECT_EQ(result.diamond_balance(), 420u);
	EXPECT_EQ(result.sent_this_week(), 1u);
	EXPECT_EQ(result.weekly_limit(), player_appearance::kCosmeticGiftWeeklyLimit);
	ASSERT_EQ(ProfileOf(player).cosmetic_gift_pending_deliveries_size(), 1);
	EXPECT_EQ(ProfileOf(player).cosmetic_gift_pending_deliveries(0).gift_order_id(), result.gift_order_id());
	EXPECT_EQ(ProfileOf(player).cosmetic_gift_pending_deliveries(0).issued_at_ms(), kNowMs);
	EXPECT_EQ(SaveCount("cosmetic_gift_sent"), 1u);

	// 同一个回调再来一次(重复回调)不作数:不再落账、不再推送。
	ASSERT_NO_FATAL_FAILURE(AnswerSocialCheck(0, socialVerdict));
	EXPECT_EQ(sendResults.size(), 1u);
	EXPECT_EQ(Diamonds(player), 420u);

	// 推送丢了,客户端拿同一个请求号重发:按账本同步重放,不再校验、不再扣。
	SendCosmeticGiftResponse replay;
	ASSERT_EQ(PlayerAppearanceSystem::SendCosmeticGift(player, ShowcaseGiftRequest(14001), kNowSec, replay), kSuccess);
	EXPECT_FALSE(replay.pending());
	EXPECT_TRUE(replay.replayed());
	EXPECT_EQ(replay.gift_order_id(), result.gift_order_id());
	EXPECT_EQ(socialChecks.size(), 1u);
	EXPECT_EQ(Diamonds(player), 420u);
}

// 校验期间状态变了(灵石花掉了):回来之后的复核在任何改动之前拒绝,推失败结果,一分不扣。
TEST_F(CosmeticGiftExactlyOnceTest, StateChangedDuringTheSocialCheckIsRecheckedBeforeDeducting)
{
	ASSERT_NO_FATAL_FAILURE(GiveDiamonds(player, 100));
	SendCosmeticGiftResponse pending;
	ASSERT_EQ(PlayerAppearanceSystem::SendCosmeticGift(player, ShowcaseGiftRequest(14001), kNowSec, pending), kSuccess);
	ASSERT_TRUE(pending.pending());
	ASSERT_EQ(CurrencySystem::DeductCurrency(player, kCurrencyDiamond, 50, TX_GM_DEDUCT, 2), kSuccess);

	ASSERT_NO_FATAL_FAILURE(AnswerSocialCheck(0, socialVerdict));
	ASSERT_EQ(sendResults.size(), 1u);
	EXPECT_EQ(sendResults[0].error_message().id(), static_cast<uint32_t>(kCosmeticGiftCurrencyNotEnough));
	EXPECT_EQ(sendResults[0].gift_order_id(), 0u);
	EXPECT_EQ(Diamonds(player), 50u);
	EXPECT_EQ(ProfileOf(player).cosmetic_gift_pending_deliveries_size(), 0);
	EXPECT_EQ(ProfileOf(player).cosmetic_gift_sent_count(), 0u);
	EXPECT_EQ(SaveCount("cosmetic_gift_sent"), 0u);
}

// 校验在途时人走了(下线、换节点):在途条目随实体一起丢,迟到的回调什么都不做;客户端重发同一个请求号重新校验。
TEST_F(CosmeticGiftExactlyOnceTest, SocialCheckAnswerAfterThePlayerLeftIsIgnored)
{
	ASSERT_NO_FATAL_FAILURE(GiveDiamonds(player, 500));
	SendCosmeticGiftResponse pending;
	ASSERT_EQ(PlayerAppearanceSystem::SendCosmeticGift(player, ShowcaseGiftRequest(14001), kNowSec, pending), kSuccess);
	ASSERT_TRUE(pending.pending());
	PlayerAppearanceSystem::OnPlayerDestroyed(kPlayerGuid);

	ASSERT_NO_FATAL_FAILURE(AnswerSocialCheck(0, socialVerdict));
	EXPECT_TRUE(sendResults.empty());
	EXPECT_EQ(Diamonds(player), 500u);
	EXPECT_EQ(ProfileOf(player).cosmetic_gift_pending_deliveries_size(), 0);

	// 重进之后同一个请求号:没有在途条目,重新校验,通过后照常落账。
	EXPECT_NE(SendShowcaseGift(14001), 0u);
	EXPECT_EQ(socialChecks.size(), 2u);
	EXPECT_EQ(Diamonds(player), 420u);
}

// 在途的校验一直没有回调(正常 6.5 秒内必回,这里模拟回调丢了):过了 kCosmeticGiftSocialCheckStaleSec,下一次送礼不再被它挡住;
// 丢了的那个回调迟到时按令牌对不上丢弃,不会替新请求落账,也不会推结果。
TEST_F(CosmeticGiftExactlyOnceTest, LostSocialCheckAnswerStopsBlockingAfterTheStaleLimit)
{
	ASSERT_NO_FATAL_FAILURE(GiveDiamonds(player, 500));
	SendCosmeticGiftResponse pending;
	ASSERT_EQ(PlayerAppearanceSystem::SendCosmeticGift(player, ShowcaseGiftRequest(14001), kNowSec, pending), kSuccess);
	ASSERT_TRUE(pending.pending());

	// 期限之内:别的请求号照旧不收。
	const uint64_t staleAt = kNowSec + player_appearance::kCosmeticGiftSocialCheckStaleSec;
	SendCosmeticGiftResponse busy;
	EXPECT_EQ(PlayerAppearanceSystem::SendCosmeticGift(player, ShowcaseGiftRequest(14002), staleAt - 1, busy),
			  static_cast<uint32_t>(kRateLimitExceeded));
	EXPECT_EQ(socialChecks.size(), 1u);

	// 到了期限:旧的在途条目作废,新请求重新校验。
	SendCosmeticGiftResponse fresh;
	ASSERT_EQ(PlayerAppearanceSystem::SendCosmeticGift(player, ShowcaseGiftRequest(14002), staleAt, fresh), kSuccess);
	EXPECT_TRUE(fresh.pending());
	ASSERT_EQ(socialChecks.size(), 2u);

	// 丢了的回调迟到:什么都不做。
	ASSERT_NO_FATAL_FAILURE(AnswerSocialCheck(0, socialVerdict));
	EXPECT_TRUE(sendResults.empty());
	EXPECT_EQ(Diamonds(player), 500u);

	// 新请求的回调照常落账,推的是新请求号的结果。
	ASSERT_NO_FATAL_FAILURE(AnswerSocialCheck(1, socialVerdict));
	ASSERT_EQ(sendResults.size(), 1u);
	EXPECT_EQ(sendResults[0].error_message().id(), 0u);
	EXPECT_EQ(sendResults[0].client_request_id(), 14002u);
	EXPECT_EQ(Diamonds(player), 420u);
	EXPECT_EQ(ProfileOf(player).cosmetic_gift_pending_deliveries_size(), 1);
}

// 设计 §2.5 第 4 条:无版号的国内小游戏(微信、抖音)与没声明渠道的客户端一律不能送礼,与客户端 ClientDistributionPolicy
// 的 GiftingEnabled 同一张表。拒绝排在好友校验与扣款之前:不发社交校验、一分不扣。
TEST_F(CosmeticGiftExactlyOnceTest, UnlicensedOrUndeclaredClientChannelsCannotGift)
{
	ASSERT_NO_FATAL_FAILURE(GiveDiamonds(player, 500));
	for (const CosmeticGiftClientChannel closed :
		 {COSMETIC_GIFT_CLIENT_CHANNEL_UNSPECIFIED, COSMETIC_GIFT_CLIENT_CHANNEL_WECHAT_MINIGAME_UNLICENSED,
		  COSMETIC_GIFT_CLIENT_CHANNEL_DOUYIN_MINIGAME_UNLICENSED})
	{
		SendCosmeticGiftRequest req = ShowcaseGiftRequest(14001);
		req.set_client_channel(closed);
		EXPECT_EQ(SendGift(req), kFeatureUnavailable) << "channel=" << static_cast<int>(closed);
	}
	EXPECT_TRUE(socialChecks.empty());
	EXPECT_EQ(Diamonds(player), 500u);

	uint64_t clientRequestId = 14001;
	for (const CosmeticGiftClientChannel open :
		 {COSMETIC_GIFT_CLIENT_CHANNEL_STEAM_PC, COSMETIC_GIFT_CLIENT_CHANNEL_GLOBAL_IOS,
		  COSMETIC_GIFT_CLIENT_CHANNEL_GLOBAL_ANDROID})
	{
		SendCosmeticGiftRequest req = ShowcaseGiftRequest(clientRequestId++);
		req.set_client_channel(open);
		EXPECT_EQ(SendGift(req), kSuccess) << "channel=" << static_cast<int>(open);
	}
	EXPECT_EQ(Diamonds(player), 260u);
}

// 设计 §6.11(策划 M-8):区服发行开关关着,开放的渠道也送不了,快照告诉客户端别显示入口。
// 关开关只挡新的送礼:关之前已经扣了灵石的那一单,重发照账本回成交,存盘提交之后照样投递,拒收照样退款,钱不会卡住。
TEST_F(CosmeticGiftExactlyOnceTest, ClosedZoneRefusesNewGiftsButStillSettlesPaidOnes)
{
	ASSERT_NO_FATAL_FAILURE(GiveDiamonds(player, 500));
	PlayerAppearanceInfo info;
	PlayerAppearanceSystem::FillInfo(player, kNowSec, info);
	EXPECT_TRUE(info.cosmetic_gift_send_enabled());
	const uint64_t giftOrderId = SendShowcaseGift(14001);
	ASSERT_NE(giftOrderId, 0u);
	ASSERT_EQ(Diamonds(player), 420u);

	SetZoneGiftSendEnabled(false);
	info.Clear();
	PlayerAppearanceSystem::FillInfo(player, kNowSec, info);
	EXPECT_FALSE(info.cosmetic_gift_send_enabled());
	const std::size_t checksBefore = socialChecks.size();
	EXPECT_EQ(SendGift(ShowcaseGiftRequest(14002)), kFeatureUnavailable);
	EXPECT_EQ(socialChecks.size(), checksBefore) << "a closed zone must not even ask the friend service";
	EXPECT_EQ(Diamonds(player), 420u);

	// 结果推送丢了、客户端用原请求号重发,这时本区刚关:照账本回成交,不能说成没开放,也不再扣一次。
	SendCosmeticGiftResponse replay;
	EXPECT_EQ(PlayerAppearanceSystem::SendCosmeticGift(player, ShowcaseGiftRequest(14001), kNowSec, replay), kSuccess);
	EXPECT_TRUE(replay.replayed());
	EXPECT_EQ(replay.gift_order_id(), giftOrderId);
	EXPECT_EQ(Diamonds(player), 420u);

	CommitSave(kPlayerGuid, player);
	ASSERT_EQ(creditDispatches.size(), 1u) << "a paid gift is still delivered after the zone closes gifting";
	EXPECT_EQ(creditDispatches[0].payload.gift_id(), giftOrderId);
	ASSERT_NO_FATAL_FAILURE(AnswerCredit(0, GiftOutcome::kRejectedTargetGone));
	EXPECT_EQ(Diamonds(player), 500u) << "a rejected paid gift is still refunded";
}

// 结局回调只带值身份(玩家号、礼单号、投递编号),回来时重新按号查:实体已经销毁时什么都不做,
// 也碰不到已释放的东西(AGENTS §11.7:先析构再触发回调)。记录在存档里,下一次载入接着投。
TEST_F(CosmeticGiftExactlyOnceTest, AnswerArrivingAfterThePlayerEntityIsDestroyedIsIgnored)
{
	// 受赠方这名玩家也送出一份(送给 kPlayerGuid),入账在途,然后下线:生命周期先摘查找表、再通知本系统、再销毁实体。
	ASSERT_NO_FATAL_FAILURE(GiveDiamonds(recipient, 500));
	SendCosmeticGiftRequest toPlayer = ShowcaseGiftRequest(15001);
	toPlayer.set_target_player_id(kPlayerGuid);
	ASSERT_EQ(SendAndSettle(recipient, toPlayer), kSuccess);
	CommitSave(kGiftRecipientGuid, recipient);
	ASSERT_EQ(creditDispatches.size(), 1u);
	tlsEcs.playerList.erase(kGiftRecipientGuid);
	PlayerAppearanceSystem::OnPlayerDestroyed(kGiftRecipientGuid);
	tlsEcs.actorRegistry.destroy(recipient);
	ASSERT_NO_FATAL_FAILURE(AnswerCredit(0, GiftOutcome::kAccepted));

	// 送礼方有一笔入账在途,实体没了而本系统还没收到销毁通知:回调照样只按号查,查不到人就作废。
	ASSERT_NO_FATAL_FAILURE(GiveDiamonds(player, 500));
	ASSERT_NE(SendShowcaseGift(14001), 0u);
	CommitSave(kPlayerGuid, player);
	ASSERT_EQ(creditDispatches.size(), 2u);
	tlsEcs.playerList.erase(kPlayerGuid);
	tlsEcs.actorRegistry.destroy(player);
	ASSERT_NO_FATAL_FAILURE(AnswerCredit(1, GiftOutcome::kRejectedTargetGone));

	// 人都不在了:节拍没有东西可投。
	PlayerAppearanceSystem::Tick(kNowSec + 100, kEveryGiftRetryDueMs);
	EXPECT_EQ(creditDispatches.size(), 2u);
}

// 设计 §2.3 第 5 条:返回值都判。退回入账遇到冻结先停下(不记成终局),获取封禁不挡(退的是自己付出去的钱);
// 撤回找不到标的的拥有位时如实回拒绝,不谎报「已应用」。
TEST_F(CosmeticGiftExactlyOnceTest, RefundAndRevokeExecutorsReportWhatActuallyHappened)
{
	player_inbox::CosmeticGiftRefundPayload refund;
	refund.set_gift_id(880030);
	refund.set_recipient_player_id(kGiftRecipientGuid);
	refund.set_refund_diamond(80);
	refund.set_reason("recipient_already_owned");
	const std::string refundBytes = refund.SerializeAsString();

	// 冻结(归属交接在途)会自己消失:先停下,灵石不动。记成终局拒绝的话这笔灵石就再也回不来了。
	tlsEcs.actorRegistry.emplace<PlayerFrozenComp>(player);
	const PlayerInboxExecResult whileFrozen = PlayerAppearanceSystem::ApplyCosmeticGiftRefund(player, refundBytes);
	tlsEcs.actorRegistry.remove<PlayerFrozenComp>(player);
	EXPECT_EQ(whileFrozen.kind, PlayerInboxExecKind::kDefer);
	EXPECT_EQ(whileFrozen.reason, static_cast<uint32_t>(kAssetFrozen));
	EXPECT_EQ(Diamonds(player), 0u);

	// 真实灵石被全服封禁获取:退回的是这名玩家自己付出去的钱,不算新增获得,照常入账。
	EXPECT_FALSE(GainBlockService::CountsAsGain(TX_COSMETIC_GIFT_REFUND));
	GainBlockService::BlockGlobal(GainBlockService::GainType::kCurrency, static_cast<uint32_t>(kCurrencyDiamond));
	const PlayerInboxExecResult whileBlocked = PlayerAppearanceSystem::ApplyCosmeticGiftRefund(player, refundBytes);
	GainBlockService::UnblockGlobal(GainBlockService::GainType::kCurrency, static_cast<uint32_t>(kCurrencyDiamond));
	EXPECT_EQ(whileBlocked.kind, PlayerInboxExecKind::kApplied);
	EXPECT_EQ(Diamonds(player), 80u);

	// 撤回:穿戴着的 #1 被收回 —— 拥有位清掉、自动卸下;再撤一次是幂等的空操作,照常算已应用。
	ASSERT_EQ(PlayerAppearanceSystem::GrantShowcaseCosmetic(recipient, 1, kNowSec), kSuccess);
	(*ProfileOf(recipient).mutable_equipped_showcase_cosmetics())[1] = 1u;
	player_inbox::CosmeticGiftRevokePayload revoke;
	revoke.set_gift_id(880031);
	revoke.set_sender_player_id(kPlayerGuid);
	revoke.set_target_kind(COSMETIC_GIFT_TARGET_SHOWCASE);
	revoke.set_target_id_u32(1);
	revoke.set_reason("chargeback");
	EXPECT_EQ(PlayerAppearanceSystem::ApplyCosmeticGiftRevoke(recipient, revoke.SerializeAsString()).kind,
			  PlayerInboxExecKind::kApplied);
	EXPECT_FALSE(OwnsShowcase(recipient, 1));
	EXPECT_TRUE(ProfileOf(recipient).equipped_showcase_cosmetics().empty());
	EXPECT_EQ(PlayerAppearanceSystem::ApplyCosmeticGiftRevoke(recipient, revoke.SerializeAsString()).kind,
			  PlayerInboxExecKind::kApplied);

	// 配置里没有的标的:找不到拥有位,什么都没撤,如实回拒绝。
	revoke.set_target_id_u32(kUnknownShowcaseCosmeticId);
	const PlayerInboxExecResult unknownTarget =
		PlayerAppearanceSystem::ApplyCosmeticGiftRevoke(recipient, revoke.SerializeAsString());
	EXPECT_EQ(unknownTarget.kind, PlayerInboxExecKind::kRejected);
	EXPECT_EQ(unknownTarget.reason, static_cast<uint32_t>(kCosmeticGiftInvalidTarget));

	// 手记典藏:入账解锁,撤回收回;期次号为 0 的撤回如实回拒绝。
	EXPECT_EQ(PlayerAppearanceSystem::ApplyCosmeticGiftCredit(
				  recipient, CreditBytes(880032, COSMETIC_GIFT_TARGET_TRAVEL_PASS, 2, 180))
				  .kind,
			  PlayerInboxExecKind::kApplied);
	EXPECT_TRUE(PlayerTravelPassSystem::HasPremiumUnlocked(recipient, 2));
	player_inbox::CosmeticGiftRevokePayload passRevoke;
	passRevoke.set_gift_id(880032);
	passRevoke.set_sender_player_id(kPlayerGuid);
	passRevoke.set_target_kind(COSMETIC_GIFT_TARGET_TRAVEL_PASS);
	passRevoke.set_target_id_u32(2);
	EXPECT_EQ(PlayerAppearanceSystem::ApplyCosmeticGiftRevoke(recipient, passRevoke.SerializeAsString()).kind,
			  PlayerInboxExecKind::kApplied);
	EXPECT_FALSE(PlayerTravelPassSystem::HasPremiumUnlocked(recipient, 2));
	passRevoke.set_target_id_u32(0);
	EXPECT_EQ(PlayerAppearanceSystem::ApplyCosmeticGiftRevoke(recipient, passRevoke.SerializeAsString()).kind,
			  PlayerInboxExecKind::kRejected);
}

// 渠道拒付撤回(设计 §7.5):正穿着被收回的形象时换掉(一件都不剩就回落到开局形象),切换序号加 1,不在试用中就广播;
// 收回通知随撤回写进受赠方的待寄队列(设计 §7.13)。号段暂缺时整条暂缓,什么都不改。
TEST_F(CosmeticGiftExactlyOnceTest, RevokingTheWornAppearanceFallsBackBroadcastsAndMailsANotice)
{
	const std::string gifted = "05_celestial_musician_girl";
	uint32_t giftedConfigId = 0;
	std::string expectedFallback;
	for (const auto &row : CharacterAppearanceTableManager::Instance().FindAll().data())
	{
		if (row.appearance_id() == gifted)
		{
			giftedConfigId = row.id();
		}
		if (expectedFallback.empty() && row.enabled() != 0 && row.starter_creatable() != 0 && row.appearance_id() != gifted)
		{
			expectedFallback = row.appearance_id();
		}
	}
	ASSERT_NE(0u, giftedConfigId);
	ASSERT_FALSE(expectedFallback.empty());

	const PlayerMailOutboxComp &outbox = ArmMailOutbox(recipient);

	player_inbox::CosmeticGiftRevokePayload revoke;
	revoke.set_gift_id(880041);
	revoke.set_sender_player_id(kPlayerGuid);
	revoke.set_target_kind(COSMETIC_GIFT_TARGET_CHARACTER);
	revoke.set_target_id_u32(giftedConfigId);
	revoke.set_target_id_str(gifted);
	revoke.set_reason("payment_reversed");
	auto &profile = ProfileOf(recipient);

	// 受赠方只拥有这一件、正穿着:回落到开局形象并广播。
	profile.clear_appearance_owned_bits();
	ASSERT_EQ(PlayerAppearanceSystem::GrantAppearance(recipient, gifted, kNowSec), kSuccess);
	profile.set_appearance_id(gifted);
	const uint64_t seqBefore = profile.appearance_switch_seq();
	broadcasts.clear();
	ASSERT_EQ(PlayerAppearanceSystem::ApplyCosmeticGiftRevoke(recipient, revoke.SerializeAsString()).kind,
			  PlayerInboxExecKind::kApplied);
	EXPECT_FALSE(player_appearance::IsBitMarked(profile.appearance_owned_bits(), giftedConfigId));
	EXPECT_EQ(expectedFallback, profile.appearance_id()) << "穿着即视为拥有:不换掉就等于没收回";
	EXPECT_EQ(seqBefore + 1, profile.appearance_switch_seq()) << "永久形象变了,账号角色目录要跟着同步";
	ASSERT_EQ(1u, broadcasts.size());
	EXPECT_EQ(expectedFallback, broadcasts[0].appearance_id());
	EXPECT_FALSE(broadcasts[0].is_trial());
	ASSERT_EQ(1, outbox.entries_size());
	ExpectGiftNotice(outbox.entries(0), mail_outbox_rules::MailOutboxSource::kCosmeticGiftRevoked, 880041,
					 localization::kServerMailCosmeticGiftRevokedTitle,
					 localization::Encode(localization::kServerMailCosmeticGiftRevokedBodyFmt,
										  {localization::EncodeTable("CharacterAppearance", giftedConfigId, "name"), "880041"}));

	// 试用中:周围的人看到的是试用形象,永久形象照换、不广播(试用到期还原时再广播)。
	ASSERT_EQ(PlayerAppearanceSystem::GrantAppearance(recipient, gifted, kNowSec), kSuccess);
	profile.set_appearance_id(gifted);
	profile.set_trial_appearance_id(expectedFallback);
	profile.set_trial_expires_at(TimeSystem::NowSecondsUTC() + 3600);
	broadcasts.clear();
	ASSERT_EQ(PlayerAppearanceSystem::ApplyCosmeticGiftRevoke(recipient, revoke.SerializeAsString()).kind,
			  PlayerInboxExecKind::kApplied);
	EXPECT_EQ(expectedFallback, profile.appearance_id());
	EXPECT_TRUE(broadcasts.empty());
	EXPECT_EQ(2, outbox.entries_size());
	profile.clear_trial_appearance_id();
	profile.set_trial_expires_at(0);

	// 号段暂缺:整条暂缓,拥有位、穿戴与待寄队列都不动。
	ASSERT_EQ(PlayerAppearanceSystem::GrantAppearance(recipient, gifted, kNowSec), kSuccess);
	profile.set_appearance_id(gifted);
	tlsGuidSegmentRegistry.Get(GuidKind::kTxLog).Reset();
	EXPECT_EQ(PlayerAppearanceSystem::ApplyCosmeticGiftRevoke(recipient, revoke.SerializeAsString()).kind,
			  PlayerInboxExecKind::kDefer);
	EXPECT_TRUE(player_appearance::IsBitMarked(profile.appearance_owned_bits(), giftedConfigId));
	EXPECT_EQ(gifted, profile.appearance_id());
	EXPECT_EQ(2, outbox.entries_size());
}

// 受赠方收到礼物有一封信(设计 §7.13):谁送的、送的什么(引用各自配置表里的名字)、礼单号。号段暂缺时整条暂缓、什么都不改;
// 没送成(已经拥有)不寄;待寄太多时礼物照收,只是不寄,给带物品的信留位置。
TEST_F(CosmeticGiftExactlyOnceTest, ReceivedGiftMailsWhoSentWhat)
{
	const PlayerMailOutboxComp &outbox = ArmMailOutbox(recipient);
	const std::string giftedAppearance = "05_celestial_musician_girl";
	uint32_t giftedAppearanceConfigId = 0;
	for (const auto &row : CharacterAppearanceTableManager::Instance().FindAll().data())
	{
		if (row.appearance_id() == giftedAppearance)
		{
			giftedAppearanceConfigId = row.id();
		}
	}
	ASSERT_NE(0u, giftedAppearanceConfigId);
	ProfileOf(recipient).clear_appearance_owned_bits();

	struct Gift
	{
		uint32_t targetKind;
		uint32_t targetIdU32;
		std::string targetIdStr;
		std::string nameTable;
	};
	const std::vector<Gift> gifts = {
		{COSMETIC_GIFT_TARGET_CHARACTER, giftedAppearanceConfigId, giftedAppearance, "CharacterAppearance"},
		{COSMETIC_GIFT_TARGET_PET_COSMETIC, 1, "", "PetCosmetic"},
		{COSMETIC_GIFT_TARGET_SKILL_VFX, 1, "", "SkillVfxCosmetic"},
		{COSMETIC_GIFT_TARGET_TRAVEL_PASS, 2, "", "TravelPassSeason"},
		{COSMETIC_GIFT_TARGET_SHOWCASE, 1, "", "CosmeticShowcase"}};
	player_inbox::CosmeticGiftCreditPayload credit;
	credit.set_sender_player_id(kPlayerGuid);
	credit.set_sender_name("云中君");
	credit.set_paid_diamond(80);
	auto apply = [&](uint64_t giftOrderId, const Gift &gift)
	{
		credit.set_gift_id(giftOrderId);
		credit.set_target_kind(gift.targetKind);
		credit.set_target_id_u32(gift.targetIdU32);
		credit.set_target_id_str(gift.targetIdStr);
		return PlayerAppearanceSystem::ApplyCosmeticGiftCredit(recipient, credit.SerializeAsString()).kind;
	};
	auto expectReceivedNotice = [&](int index, uint64_t giftOrderId, const Gift &gift, const std::string &senderName)
	{
		ExpectGiftNotice(outbox.entries(index), mail_outbox_rules::MailOutboxSource::kCosmeticGiftReceived, giftOrderId,
						 localization::kServerMailCosmeticGiftReceivedTitle,
						 localization::Encode(localization::kServerMailCosmeticGiftReceivedBodyFmt,
											  {senderName, localization::EncodeTable(gift.nameTable, gift.targetIdU32, "name"),
											   std::to_string(giftOrderId)}));
	};

	// 号段暂缺:整条暂缓,没授予、没进队列。
	tlsGuidSegmentRegistry.Get(GuidKind::kTxLog).Reset();
	const PlayerProfileComp beforeShortage = ProfileOf(recipient);
	EXPECT_EQ(apply(880051, gifts[0]), PlayerInboxExecKind::kDefer);
	EXPECT_TRUE(google::protobuf::util::MessageDifferencer::Equals(ProfileOf(recipient), beforeShortage));
	EXPECT_EQ(0, outbox.entries_size());
	ASSERT_TRUE(ArmGiftOrderIdSegment(kGiftIdSegmentAfterOutageLo, kGiftIdSegmentAfterOutageHi));

	// 五种礼物各寄一封。
	for (const Gift &gift : gifts)
	{
		const int index = outbox.entries_size();
		const uint64_t giftOrderId = 880051u + static_cast<uint64_t>(index);
		ASSERT_EQ(apply(giftOrderId, gift), PlayerInboxExecKind::kApplied) << gift.nameTable;
		ASSERT_EQ(index + 1, outbox.entries_size()) << gift.nameTable;
		expectReceivedNotice(index, giftOrderId, gift, "云中君");
	}

	// 已经拥有:回拒绝,不寄。
	EXPECT_EQ(apply(880061, gifts.back()), PlayerInboxExecKind::kRejected);
	ASSERT_EQ(5, outbox.entries_size());

	// 送礼方没有名字时写他的玩家号。
	const Gift secondShowcase{COSMETIC_GIFT_TARGET_SHOWCASE, 2, "", "CosmeticShowcase"};
	credit.clear_sender_name();
	ASSERT_EQ(apply(880062, secondShowcase), PlayerInboxExecKind::kApplied);
	ASSERT_EQ(6, outbox.entries_size());
	expectReceivedNotice(5, 880062, secondShowcase, std::to_string(kPlayerGuid));

	// 待寄太多:礼物照收,这一封不寄。
	auto &fullOutbox = tlsEcs.actorRegistry.get<PlayerMailOutboxComp>(recipient);
	while (static_cast<std::size_t>(fullOutbox.entries_size()) < mail_outbox_rules::kMaxEntriesForNotice)
	{
		mail_outbox_rules::Append(fullOutbox, 990000u + static_cast<uint64_t>(fullOutbox.entries_size()),
								  mail_outbox_rules::MailOutboxSource::kBattleOverflow, 1, "t", "b", {{10u, 1u}}, 1);
	}
	EXPECT_EQ(apply(880063, Gift{COSMETIC_GIFT_TARGET_SHOWCASE, 3, "", "CosmeticShowcase"}), PlayerInboxExecKind::kApplied);
	EXPECT_TRUE(OwnsShowcase(recipient, 3));
	EXPECT_EQ(mail_outbox_rules::kMaxEntriesForNotice, static_cast<std::size_t>(outbox.entries_size()));
}

// 礼物没送成、灵石退回来时送礼方有一封信(设计 §7.13):对方已经拥有就写明白,其余只说没能送达。退款有两个来路 ——
// 收件箱投回来的退款条目,和投递被终局拒绝时的本地退款 —— 都寄。号段暂缺时先不退、记录留着,补上之后退一次、寄一封。
TEST_F(CosmeticGiftExactlyOnceTest, RefundMailsTheSenderWhy)
{
	const PlayerMailOutboxComp &outbox = ArmMailOutbox(player);
	auto expectRefundNotice = [&](int index, uint64_t giftOrderId, uint32_t bodyTextId)
	{
		ExpectGiftNotice(outbox.entries(index), mail_outbox_rules::MailOutboxSource::kCosmeticGiftRefunded, giftOrderId,
						 localization::kServerMailCosmeticGiftRefundedTitle,
						 localization::Encode(bodyTextId, {"80", std::to_string(giftOrderId)}));
	};

	player_inbox::CosmeticGiftRefundPayload refund;
	refund.set_recipient_player_id(kGiftRecipientGuid);
	refund.set_refund_diamond(80);
	refund.set_gift_id(880071);
	refund.set_reason("recipient_already_owned");
	ASSERT_EQ(PlayerAppearanceSystem::ApplyCosmeticGiftRefund(player, refund.SerializeAsString()).kind,
			  PlayerInboxExecKind::kApplied);
	ASSERT_EQ(1, outbox.entries_size());
	expectRefundNotice(0, 880071, localization::kServerMailCosmeticGiftRefundedOwnedBodyFmt);
	refund.set_gift_id(880072);
	refund.set_reason("recipient_grant_rejected");
	ASSERT_EQ(PlayerAppearanceSystem::ApplyCosmeticGiftRefund(player, refund.SerializeAsString()).kind,
			  PlayerInboxExecKind::kApplied);
	ASSERT_EQ(2, outbox.entries_size());
	expectRefundNotice(1, 880072, localization::kServerMailCosmeticGiftRefundedUndeliveredBodyFmt);

	// 号段暂缺时收件箱退款整条暂缓,灵石不动。
	const uint64_t beforeShortage = Diamonds(player);
	tlsGuidSegmentRegistry.Get(GuidKind::kTxLog).Reset();
	refund.set_gift_id(880073);
	EXPECT_EQ(PlayerAppearanceSystem::ApplyCosmeticGiftRefund(player, refund.SerializeAsString()).kind,
			  PlayerInboxExecKind::kDefer);
	EXPECT_EQ(Diamonds(player), beforeShortage);
	ASSERT_TRUE(ArmGiftOrderIdSegment(kGiftIdSegmentAfterRestartLo, kGiftIdSegmentAfterRestartHi));

	// 投递被终局拒绝:本地退款同样先备信。
	const uint64_t giftOrderId = SendShowcaseGift(14001);
	ASSERT_NE(giftOrderId, 0u);
	CommitSave(kPlayerGuid, player);
	ASSERT_EQ(creditDispatches.size(), 1u);
	const uint64_t afterSend = Diamonds(player);
	tlsGuidSegmentRegistry.Get(GuidKind::kTxLog).Reset();
	ASSERT_NO_FATAL_FAILURE(AnswerCredit(0, GiftOutcome::kRejectedTargetGone));
	EXPECT_EQ(Diamonds(player), afterSend);
	EXPECT_EQ(ProfileOf(player).cosmetic_gift_pending_deliveries_size(), 1);
	EXPECT_EQ(2, outbox.entries_size());

	ASSERT_TRUE(ArmGiftOrderIdSegment(kGiftIdSegmentAfterOutageLo, kGiftIdSegmentAfterOutageHi));
	PlayerAppearanceSystem::Tick(kNowSec, kEveryGiftRetryDueMs);
	ASSERT_EQ(creditDispatches.size(), 2u);
	ASSERT_NO_FATAL_FAILURE(AnswerCredit(1, GiftOutcome::kRejectedTargetGone));
	EXPECT_EQ(Diamonds(player), afterSend + 80u);
	EXPECT_EQ(ProfileOf(player).cosmetic_gift_pending_deliveries_size(), 0);
	ASSERT_EQ(3, outbox.entries_size());
	expectRefundNotice(2, giftOrderId, localization::kServerMailCosmeticGiftRefundedUndeliveredBodyFmt);
}

// ── 生产注入点的判定规则(cosmetic_gift_remote.h;设计 §2.3「结局映射」、§2.5 第 1 条)──
// 线上契约:与 Go 侧 inboxpb.PlayerInbox_EnqueueCosmeticGiftCredit_FullMethodName 一致,写死在这里钉住两边。
constexpr char kGiftCreditMethod[] = "/player_inbox.PlayerInbox/EnqueueCosmeticGiftCredit";
constexpr char kGiftReceiptSecret[] = "fixture-only-scene-inbox-signing-secret-000000";

player_inbox::CosmeticGiftCreditInboxRequest GiftCreditRequestFixture()
{
	player_inbox::CosmeticGiftCreditPayload payload;
	payload.set_gift_id(31);
	payload.set_sender_player_id(kPlayerGuid);
	payload.set_target_kind(COSMETIC_GIFT_TARGET_SHOWCASE);
	payload.set_target_id_u32(1);
	payload.set_paid_diamond(80);
	player_inbox::CosmeticGiftCreditInboxRequest request;
	request.set_recipient_player_id(kGiftRecipientGuid);
	request.set_issued_at_ms(kNowMs);
	request.set_credit_payload(payload.SerializeAsString());
	return request;
}

// 收件箱回执:绑定 request 的摘要,由 signer 按 method + "/reply" 签(收件箱的做法是 "inbox" + 本方法)。
player_inbox::CosmeticGiftCreditInboxResponse SignedGiftCreditReceipt(const player_inbox::CosmeticGiftCreditInboxRequest &request,
																	  uint32_t tip,
																	  bool created,
																	  const char *signer = "inbox",
																	  const char *method = kGiftCreditMethod)
{
	player_inbox::CosmeticGiftCreditInboxResponse reply;
	reply.set_recipient_player_id(request.recipient_player_id());
	reply.set_gift_id(31);
	reply.set_created(created);
	if (tip != 0)
	{
		reply.mutable_error_message()->set_id(tip);
	}
	reply.set_request_digest(service_call_auth::Digest(request));
	EXPECT_TRUE(service_call_auth::Sign(std::string(method) + "/reply", reply, *reply.mutable_auth(), signer,
										kGiftReceiptSecret, kNowMs));
	return reply;
}

// 回执核不过(没回执、摘要对不上、不是收件箱签的、签的是别的方法、签完被改过、本端没密钥)一律结局未知:
// 伪造的「角色已删除」「签发过期」会让送礼方白拿一次退款。除了调用本身失败,其余都告警。
TEST(CosmeticGiftRemoteTest, CreditReceiptsAreTrustedOnlyWhenSignedByTheInboxForThisRequest)
{
	using Outcome = PlayerAppearanceSystem::GiftDispatchOutcome;
	const auto request = GiftCreditRequestFixture();
	const std::string digest = service_call_auth::Digest(request);
	ASSERT_FALSE(digest.empty());

	const auto created = SignedGiftCreditReceipt(request, 0, true);
	auto verdict = cosmetic_gift_remote::ClassifyCreditReply(true, &created, digest, kGiftReceiptSecret, kNowMs);
	EXPECT_EQ(verdict.outcome, Outcome::kAccepted);
	EXPECT_FALSE(verdict.alarm);

	verdict = cosmetic_gift_remote::ClassifyCreditReply(false, nullptr, digest, kGiftReceiptSecret, kNowMs);
	EXPECT_EQ(verdict.outcome, Outcome::kOutcomeUnknown);
	EXPECT_FALSE(verdict.alarm);

	auto otherRequest = request;
	otherRequest.set_issued_at_ms(kNowMs + 1);
	const auto forOtherRequest = SignedGiftCreditReceipt(otherRequest, kPlayerInboxRoleRemoved, false);
	verdict = cosmetic_gift_remote::ClassifyCreditReply(true, &forOtherRequest, digest, kGiftReceiptSecret, kNowMs);
	EXPECT_EQ(verdict.outcome, Outcome::kOutcomeUnknown);
	EXPECT_TRUE(verdict.alarm);

	const auto signedByScene = SignedGiftCreditReceipt(request, kPlayerInboxRoleRemoved, false, "scene");
	verdict = cosmetic_gift_remote::ClassifyCreditReply(true, &signedByScene, digest, kGiftReceiptSecret, kNowMs);
	EXPECT_EQ(verdict.outcome, Outcome::kOutcomeUnknown);
	EXPECT_TRUE(verdict.alarm);

	const auto signedForFetch =
		SignedGiftCreditReceipt(request, kPlayerInboxRoleRemoved, false, "inbox", "/player_inbox.PlayerInbox/FetchItems");
	verdict = cosmetic_gift_remote::ClassifyCreditReply(true, &signedForFetch, digest, kGiftReceiptSecret, kNowMs);
	EXPECT_EQ(verdict.outcome, Outcome::kOutcomeUnknown);
	EXPECT_TRUE(verdict.alarm);

	auto tampered = created;
	tampered.mutable_error_message()->set_id(kPlayerInboxRoleRemoved);
	verdict = cosmetic_gift_remote::ClassifyCreditReply(true, &tampered, digest, kGiftReceiptSecret, kNowMs);
	EXPECT_EQ(verdict.outcome, Outcome::kOutcomeUnknown);
	EXPECT_TRUE(verdict.alarm);

	verdict = cosmetic_gift_remote::ClassifyCreditReply(true, &created, digest, "", kNowMs);
	EXPECT_EQ(verdict.outcome, Outcome::kOutcomeUnknown);
	EXPECT_TRUE(verdict.alarm);
}

// 核过的回执按带内提示码归成四种结局。重复(created = false)同样是收下:同一礼单号重投,或受赠方换主之前已收下的那张
// (赠礼域的收据不随换主失效)。找不到角色不等于角色已删除,按结局未知告警。
TEST(CosmeticGiftRemoteTest, CreditReceiptTipsMapToTheDesignOutcomes)
{
	using Outcome = PlayerAppearanceSystem::GiftDispatchOutcome;
	struct Row
	{
		uint32_t tip;
		bool created;
		Outcome outcome;
		bool alarm;
	};
	const Row rows[] = {
		{0u, true, Outcome::kAccepted, false},
		{0u, false, Outcome::kAccepted, false},
		{static_cast<uint32_t>(kPlayerInboxRoleRemoved), false, Outcome::kRejectedTargetGone, false},
		{static_cast<uint32_t>(kPlayerInboxIssuedOutOfWindow), false, Outcome::kRejectedIssueExpired, false},
		{static_cast<uint32_t>(kPlayerInboxFull), false, Outcome::kOutcomeUnknown, false},
		{static_cast<uint32_t>(kPlayerInboxPlayerNotFound), false, Outcome::kOutcomeUnknown, true},
		{static_cast<uint32_t>(kPlayerInboxIdempotencyConflict), false, Outcome::kOutcomeUnknown, true},
		{static_cast<uint32_t>(kPlayerInboxDisabled), false, Outcome::kOutcomeUnknown, true},
		{static_cast<uint32_t>(kPlayerInboxPayloadInvalid), false, Outcome::kOutcomeUnknown, true},
	};
	const auto request = GiftCreditRequestFixture();
	const std::string digest = service_call_auth::Digest(request);
	for (const Row &row : rows)
	{
		const auto reply = SignedGiftCreditReceipt(request, row.tip, row.created);
		const auto verdict = cosmetic_gift_remote::ClassifyCreditReply(true, &reply, digest, kGiftReceiptSecret, kNowMs);
		EXPECT_EQ(verdict.outcome, row.outcome) << "tip=" << row.tip << " created=" << row.created;
		EXPECT_EQ(verdict.alarm, row.alarm) << "tip=" << row.tip << " created=" << row.created;
	}
}

// 社交校验:调用失败、friend 回了错误码都是「校验没做成」;做成时如实带回拉黑与 7 天好友两个结论。
TEST(CosmeticGiftRemoteTest, SocialRepliesAreUsableOnlyWithoutAnError)
{
	EXPECT_FALSE(cosmetic_gift_remote::ClassifySocialReply(false, nullptr).available);

	friendpb::BatchCheckSocialRelationsResponse failed;
	failed.mutable_error_message()->set_id(kInvalidParameter);
	failed.set_all_are_friends(true);
	EXPECT_FALSE(cosmetic_gift_remote::ClassifySocialReply(true, &failed).available);

	friendpb::BatchCheckSocialRelationsResponse blocked;
	blocked.set_has_any_block(true);
	auto verdict = cosmetic_gift_remote::ClassifySocialReply(true, &blocked);
	EXPECT_TRUE(verdict.available);
	EXPECT_TRUE(verdict.hasBlock);
	EXPECT_FALSE(verdict.friendsFor7Days);

	friendpb::BatchCheckSocialRelationsResponse friends;
	friends.set_all_are_friends(true);
	verdict = cosmetic_gift_remote::ClassifySocialReply(true, &friends);
	EXPECT_TRUE(verdict.available);
	EXPECT_FALSE(verdict.hasBlock);
	EXPECT_TRUE(verdict.friendsFor7Days);
}
} // namespace
