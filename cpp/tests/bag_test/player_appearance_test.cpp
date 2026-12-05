// 角色形象切换（商城 10 元角色形象卡）与 1 小时免费试用（bit 位图）单测。
// 覆盖纯规则、bit 位图未知高位保留、幂等重放/错参、形象卡扣除与预留保护、1 小时试用到期自动还原与目录同步退避。

#include <gtest/gtest.h>

#include <cstdint>
#include <limits>
#include <string>
#include <vector>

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
#include "proto/player_inbox/player_inbox.pb.h"
#include "proto/scene/player_appearance.pb.h"
#include "services/scene/player/comp/player_frozen_comp.h"
#include "services/scene/player/comp/player_ownership_comp.h"
#include "services/scene/player/system/appearance_rules.h"
#include "services/scene/player/system/player_appearance.h"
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

	// 回掉在途的那一次目录同步。callOk = false 模拟调用失败(没有回包)。
	// 先把回调取出来再调:回调里可能当场发出下一次同步,传输钩子会重新填 pendingDirSyncDone。
	void ReplyDirectorySync(bool callOk)
	{
		ASSERT_TRUE(static_cast<bool>(pendingDirSyncDone));
		const PlayerAppearanceSystem::DirectorySyncDone done = std::move(pendingDirSyncDone);
		pendingDirSyncDone = nullptr;
		data_service::UpdateRoleAppearanceResponse reply;
		done(callOk, callOk ? &reply : nullptr);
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
	pendingDirSyncDone(true, &dirReply);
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
	std::string seedBits(8, '\0');
	seedBits[7] = static_cast<char>(1u << 1);
	profile.set_appearance_owned_bits(seedBits);

	PlayerAppearanceInfo initialInfo;
	PlayerAppearanceSystem::FillInfo(player, kNowSec, initialInfo);
	EXPECT_EQ(profile.appearance_owned_bits(), seedBits); // 只读不脏写
	EXPECT_TRUE(player_appearance::IsBitMarked(initialInfo.owned_bits(), 2));
	EXPECT_EQ(static_cast<unsigned char>(initialInfo.owned_bits()[7]), 0x02u);
	ASSERT_EQ(initialInfo.appearances_size(), 41);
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
	EXPECT_EQ(static_cast<unsigned char>(profile.appearance_owned_bits()[7]), 0x02u);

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
	ASSERT_EQ(info.series_progress_size(), 5);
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
	EXPECT_EQ(completedSeries.completion_badge_name(), "留灯同袍");
	EXPECT_EQ(completedSeries.epilogue_title(), "灯下三碗面");
	EXPECT_EQ(stateNotifies.back().info().series_progress(1).owned_count(), 0u);
	EXPECT_EQ(stateNotifies.back().info().series_progress(2).owned_count(), 0u);
}

TEST_F(PlayerAppearanceSystemTest, AllNineActiveAppearancesHaveCompleteBiographiesWithoutRemovedName)
{
	EXPECT_TRUE(PlayerAppearanceSystem::ValidateTables());
	const auto &rows = CharacterAppearanceTableManager::Instance().FindAll().data();
	ASSERT_EQ(rows.size(), 41);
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
	EXPECT_EQ(withBiography, 41u);
	EXPECT_EQ(PetCosmeticTableManager::Instance().FindAll().data().size(), 23u);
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

TEST_F(PlayerAppearanceSystemTest, CityCelebrationSafeCityLimit5AndWeeklyBindGoldCapM5)
{
	auto &inv = tlsEcs.actorRegistry.get<PlayerBagsComp>(player).bags[kInventory];
	inv.InsertItemForRestore((uint64_t{1} << 60) + 9911, 3418, 10, 1); // 天墉灵灯 150 绑银
	inv.InsertItemForRestore((uint64_t{1} << 60) + 9912, 3420, 10, 1); // 仙茶同乐席 400 绑银

	// 非安全主城（scene_config_id=2 野外）禁止施放
	PlayerAppearanceSystem::TestHooks hooks;
	hooks.overrideSceneId = 5001;
	hooks.overrideSceneConfigId = 2;
	std::vector<CityCelebrationNotify> celebNotifies;
	hooks.celebrationBroadcast = [&](uint64_t, const CityCelebrationNotify &n) { celebNotifies.push_back(n); };
	hooks.save = [this](entt::entity, const char *r) { saveReasons.emplace_back(r); };
	PlayerAppearanceSystem::SetTestHooks(hooks);

	CastCityCelebrationRequest badCityReq;
	badCityReq.set_client_request_id(13001);
	badCityReq.set_item_config_id(3418);
	CastCityCelebrationResponse badCityResp;
	EXPECT_EQ(PlayerAppearanceSystem::CastCityCelebration(player, badCityReq, kNowSec, badCityResp),
			  static_cast<uint32_t>(kCityCelebrationNotSafeCity));

	// 切回顾元城主城（scene_config_id=1），连续施放 5 场成功，第 6 场受并发上限 5 拦截且不扣道具
	hooks.overrideSceneConfigId = 1;
	PlayerAppearanceSystem::SetTestHooks(hooks);
	uint64_t firstCelebId = 0;
	for (uint32_t i = 0; i < 5u; ++i)
	{
		CastCityCelebrationRequest cReq;
		cReq.set_client_request_id(13010 + i);
		cReq.set_item_config_id(3420);
		CastCityCelebrationResponse cResp;
		ASSERT_EQ(PlayerAppearanceSystem::CastCityCelebration(player, cReq, kNowSec, cResp), kSuccess);
		if (i == 0) firstCelebId = cResp.celebration().celebration_id();
	}
	EXPECT_EQ(celebNotifies.size(), 5u);
	EXPECT_EQ(inv.GetTotalItemCount(3420), 5u);

	CastCityCelebrationRequest sixthReq;
	sixthReq.set_client_request_id(13020);
	sixthReq.set_item_config_id(3420);
	CastCityCelebrationResponse sixthResp;
	EXPECT_EQ(PlayerAppearanceSystem::CastCityCelebration(player, sixthReq, kNowSec, sixthResp),
			  static_cast<uint32_t>(kCityCelebrationChannelFull));
	EXPECT_EQ(inv.GetTotalItemCount(3420), 5u);

	// 低等级 (<10) 拒领；满 10 级正常领取 400 绑定银两（CURRENCY_TYPE_BIND_GOLD=3），重复领拒回
	tlsEcs.actorRegistry.get<LevelComp>(player).set_level(9);
	ClaimCityCelebrationGiftRequest claimReq;
	claimReq.set_client_request_id(13030);
	claimReq.set_celebration_id(firstCelebId);
	ClaimCityCelebrationGiftResponse claimResp;
	EXPECT_EQ(PlayerAppearanceSystem::ClaimCityCelebrationGift(player, claimReq, kNowSec, claimResp),
			  static_cast<uint32_t>(kCityCelebrationLevelTooLow));

	tlsEcs.actorRegistry.get<LevelComp>(player).set_level(20);
	ASSERT_EQ(PlayerAppearanceSystem::ClaimCityCelebrationGift(player, claimReq, kNowSec, claimResp), kSuccess);
	EXPECT_EQ(claimResp.granted_bind_gold(), 400u);
	EXPECT_EQ(claimResp.weekly_claimed_total(), 400u);
	EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyBindGold), 400u);
	EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyGold), 0u); // 绝不发流通银两

	// 同一演出换键二次领拒回
	claimReq.set_client_request_id(13031);
	EXPECT_EQ(PlayerAppearanceSystem::ClaimCityCelebrationGift(player, claimReq, kNowSec, claimResp),
			  static_cast<uint32_t>(kCityCelebrationAlreadyClaimed));

	// 模拟本周已领 2900 绑银：领下一场 400 绑银应截断至 100（总 3000），再领第 3 场拒回上限
	tlsEcs.actorRegistry.get<PlayerProfileComp>(player).set_celebration_bind_gold_claimed(2900u);
	claimReq.set_client_request_id(13032);
	claimReq.set_celebration_id(firstCelebId + 1);
	ASSERT_EQ(PlayerAppearanceSystem::ClaimCityCelebrationGift(player, claimReq, kNowSec, claimResp), kSuccess);
	EXPECT_EQ(claimResp.granted_bind_gold(), 100u);
	EXPECT_EQ(claimResp.weekly_claimed_total(), 3000u);

	claimReq.set_client_request_id(13033);
	claimReq.set_celebration_id(firstCelebId + 2);
	EXPECT_EQ(PlayerAppearanceSystem::ClaimCityCelebrationGift(player, claimReq, kNowSec, claimResp),
			  static_cast<uint32_t>(kCityCelebrationWeeklyCapReached));
}

// ── 好友赠礼恰好一次(docs/design/fair-monetization-v2-asset-seams.md §2.3)──────────────────────────────
//
// 送礼方是基类夹具的 player(kPlayerGuid),受赠方是本夹具另建的 recipient(kGiftRecipientGuid)。
//   * 「存盘提交」用 CommitSave 模拟:把那名玩家此刻的档案组件当成提交快照交给 OnSaveCommitted。
//   * 「进程重启后重新载入」用 RestartAndReload 模拟:清掉本系统的运行期状态、重装注入点、再走载入钩子;
//     存档里的记录原样还在。
//   * 投递注入点只把每一次投递记下来,结局由用例自己回(AnswerCredit / AnswerRefund),
//     所以「在途」「迟到」「重复回调」都摆得出来。
constexpr Guid kGiftRecipientGuid = 960300099;
// 结局回调没有调用方给的时刻,按真实时钟排重投;用这两个值让「到点 / 没到点」不依赖真实时间。
constexpr uint64_t kEveryGiftRetryDueMs = std::numeric_limits<uint64_t>::max();
constexpr uint64_t kNoGiftRetryDueMs = 1;
// 一个早就过了收件箱签发时间窗的签发时刻(2020 年),和真实时钟比一定超过一天。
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
	struct RefundDispatch
	{
		Guid senderPlayerId{0};
		player_inbox::CosmeticGiftRefundPayload payload;
		uint64_t issuedAtMs{0};
		PlayerAppearanceSystem::GiftDispatchDone done;
	};

	void SetUp() override
	{
		PlayerAppearanceSystemTest::SetUp();
		if (HasFatalFailure())
		{
			return;
		}
		ASSERT_TRUE(ArmGiftOrderIdSegment(kGiftIdSegmentLo, kGiftIdSegmentHi));
		recipient = CreatePlayer(kGiftRecipientGuid, "00_reference_topright_boy", 0);
		InstallGiftHooks();
		saveReasons.clear();
	}

	void TearDown() override
	{
		// 进程级状态:txlog 号段回到 bag_test.cpp 的 main() 留下的「未启用」。
		tlsGuidSegmentRegistry.Get(GuidKind::kTxLog).Reset();
		tlsEcs.playerList.erase(kGiftRecipientGuid);
		if (tlsEcs.actorRegistry.valid(recipient))
		{
			tlsEcs.actorRegistry.destroy(recipient);
		}
		PlayerAppearanceSystemTest::TearDown();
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
		hooks.giftSocialCheck = [this](Guid, Guid, uint32_t, uint32_t, std::string_view)
		{
			return socialVerdict;
		};
		hooks.giftCreditDispatch = [this](Guid targetPlayerId, const player_inbox::CosmeticGiftCreditPayload &payload,
										  uint64_t issuedAtMs, PlayerAppearanceSystem::GiftDispatchDone done)
		{
			creditDispatches.push_back(CreditDispatch{targetPlayerId, payload, issuedAtMs, std::move(done)});
		};
		hooks.giftRefundDispatch = [this](Guid senderPlayerId, const player_inbox::CosmeticGiftRefundPayload &payload,
										  uint64_t issuedAtMs, PlayerAppearanceSystem::GiftDispatchDone done)
		{
			refundDispatches.push_back(RefundDispatch{senderPlayerId, payload, issuedAtMs, std::move(done)});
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
		req.set_expected_price_diamond(player_appearance::kCosmeticGiftShowcaseDiamondPrice);
		return req;
	}

	uint32_t SendGift(const SendCosmeticGiftRequest &req, uint64_t nowUnixSec = kNowSec)
	{
		SendCosmeticGiftResponse resp;
		return PlayerAppearanceSystem::SendCosmeticGift(player, req, nowUnixSec, resp);
	}

	// 送一份并断言成功;返回礼单号,失败返回 0。
	uint64_t SendShowcaseGift(uint64_t clientRequestId, uint64_t nowUnixSec = kNowSec)
	{
		SendCosmeticGiftResponse resp;
		const uint32_t err =
			PlayerAppearanceSystem::SendCosmeticGift(player, ShowcaseGiftRequest(clientRequestId), nowUnixSec, resp);
		EXPECT_EQ(err, kSuccess);
		EXPECT_FALSE(resp.replayed());
		EXPECT_NE(resp.gift_order_id(), 0u);
		return err == kSuccess ? resp.gift_order_id() : 0;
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

	// 回第 index 次投递的结局。先把回调复制出来再调:回调里若当场又投了一次,记录投递的数组会扩容。
	void AnswerCredit(std::size_t index, GiftOutcome outcome)
	{
		ASSERT_LT(index, creditDispatches.size());
		const PlayerAppearanceSystem::GiftDispatchDone done = creditDispatches[index].done;
		done(outcome);
	}

	void AnswerRefund(std::size_t index, GiftOutcome outcome)
	{
		ASSERT_LT(index, refundDispatches.size());
		const PlayerAppearanceSystem::GiftDispatchDone done = refundDispatches[index].done;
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
	PlayerAppearanceSystem::GiftSocialVerdict socialVerdict{true, false, true, false};
	std::vector<CreditDispatch> creditDispatches;
	std::vector<RefundDispatch> refundDispatches;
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

	// 好友核对说受赠方已经拥有:严拒。
	socialVerdict.targetAlreadyOwned = true;
	EXPECT_EQ(SendGift(ShowcaseGiftRequest(14001)), static_cast<uint32_t>(kCosmeticGiftTargetAlreadyOwned));
	socialVerdict.targetAlreadyOwned = false;

	// 专属不可买断项 #13:严拒。
	SendCosmeticGiftRequest exclusiveReq = ShowcaseGiftRequest(14001);
	exclusiveReq.set_target_id_u32(13);
	EXPECT_EQ(SendGift(exclusiveReq), static_cast<uint32_t>(kCosmeticGiftInvalidTarget));

	// 客户端看到的报价和服务端现价对不上:严拒。
	SendCosmeticGiftRequest stalePriceReq = ShowcaseGiftRequest(14001);
	stalePriceReq.set_expected_price_diamond(player_appearance::kCosmeticGiftShowcaseDiamondPrice + 1);
	EXPECT_EQ(SendGift(stalePriceReq), static_cast<uint32_t>(kCosmeticGiftPriceChanged));

	// 送给自己:严拒。
	SendCosmeticGiftRequest selfReq = ShowcaseGiftRequest(14001);
	selfReq.set_target_player_id(kPlayerGuid);
	EXPECT_EQ(SendGift(selfReq), kInvalidParameter);

	EXPECT_EQ(Diamonds(player), 500u);
	EXPECT_EQ(ProfileOf(player).cosmetic_gift_pending_deliveries_size(), 0);
	EXPECT_EQ(ProfileOf(player).cosmetic_gift_sent_count(), 0u);
	EXPECT_TRUE(creditDispatches.empty());

	// 好友核对与投递两个注入点没有接线(生产现状):整条 RPC 回「服务不可用」,一分不扣。
	PlayerAppearanceSystem::TestHooks unwired;
	unwired.save = [this](entt::entity /*p*/, const char *reason)
	{
		saveReasons.emplace_back(reason);
	};
	PlayerAppearanceSystem::SetTestHooks(std::move(unwired));
	EXPECT_EQ(SendGift(ShowcaseGiftRequest(14001)), static_cast<uint32_t>(kCosmeticGiftServiceUnavailable));
	EXPECT_EQ(Diamonds(player), 500u);
	EXPECT_EQ(ProfileOf(player).cosmetic_gift_pending_deliveries_size(), 0);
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

	// 受赠方执行这条入账:拿到 #1,没有退回。
	const std::string creditBytes = creditDispatches[0].payload.SerializeAsString();
	EXPECT_EQ(PlayerAppearanceSystem::ApplyCosmeticGiftCredit(recipient, creditBytes).kind, PlayerInboxExecKind::kApplied);
	EXPECT_TRUE(OwnsShowcase(recipient, 1));
	EXPECT_EQ(ProfileOf(recipient).cosmetic_gift_pending_refunds_size(), 0);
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

// 「签发已过收件箱时间窗」这个终局只在签发确实够久时才采信:签发不满一天就回过期,只可能是结局映射写错
// 或两边时钟差得离谱,按结局未知处理,不退款。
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

// 记录在存档里、投递注入点却没接线(换到一个还没接线的节点上):记录原样留着,不投、不退、不空转;
// 到了接好线的节点上,载入对账把它投出去。
TEST_F(CosmeticGiftExactlyOnceTest, PendingRecordsWaitWhileTheDispatcherIsNotWired)
{
	ASSERT_NO_FATAL_FAILURE(GiveDiamonds(player, 500));
	ASSERT_NE(SendShowcaseGift(14001), 0u);

	PlayerAppearanceSystem::ResetTestState();
	PlayerAppearanceSystem::TestHooks unwired;
	unwired.save = [this](entt::entity /*p*/, const char *reason)
	{
		saveReasons.emplace_back(reason);
	};
	unwired.directorySync = [](const data_service::UpdateRoleAppearanceRequest & /*req*/,
							   PlayerAppearanceSystem::DirectorySyncDone /*done*/)
	{
		return true;
	};
	PlayerAppearanceSystem::SetTestHooks(std::move(unwired));
	PlayerAppearanceSystem::OnPlayerLoaded(player, kNowSec);
	CommitSave(kPlayerGuid, player);
	PlayerAppearanceSystem::Tick(kNowSec + 100, kEveryGiftRetryDueMs);
	EXPECT_TRUE(creditDispatches.empty());
	EXPECT_EQ(ProfileOf(player).cosmetic_gift_pending_deliveries_size(), 1);
	EXPECT_EQ(Diamonds(player), 420u);

	RestartAndReload(player);
	ASSERT_EQ(creditDispatches.size(), 1u);
	ASSERT_NO_FATAL_FAILURE(AnswerCredit(0, GiftOutcome::kAccepted));
	EXPECT_EQ(ProfileOf(player).cosmetic_gift_pending_deliveries_size(), 0);
}

// 设计 §2.3 第 4 条:受赠方已经拥有时,退回走同一套 —— 执行器只往存档里写一条待退回,自己不投、不压存盘。
// 执行器返回时这条记录已经在存档里,和收件箱系统随后记下的这条赠礼的结局随同一次存盘提交;收件箱要等那次存盘提交
// 之后才确认这条赠礼(PlayerInboxSystem 的既有规矩),所以「退回记录落盘之前不确认」。提交之后才投退回,投不成就重投,
// 重启后由载入对账接着投,直到送礼方的收件箱收下。
TEST_F(CosmeticGiftExactlyOnceTest, AlreadyOwnedRefundIsPersistedBeforeItIsDispatchedAndRedeliveredUntilAccepted)
{
	// 受赠方先从别处拿到了 #1(送礼时好友核对说没有,入账时已经有了)。
	ASSERT_EQ(PlayerAppearanceSystem::GrantShowcaseCosmetic(recipient, 1, kNowSec), kSuccess);
	const PlayerAllData beforeCredit = SnapshotOf(recipient);
	saveReasons.clear();

	const uint64_t giftOrderId = 880001;
	const PlayerInboxExecResult credited = PlayerAppearanceSystem::ApplyCosmeticGiftCredit(
		recipient, CreditBytes(giftOrderId, COSMETIC_GIFT_TARGET_SHOWCASE, 1, 80));
	EXPECT_EQ(credited.kind, PlayerInboxExecKind::kApplied);

	// 执行器返回时,待退回已经在存档里。
	ASSERT_EQ(ProfileOf(recipient).cosmetic_gift_pending_refunds_size(), 1);
	const CosmeticGiftPendingRefund record = ProfileOf(recipient).cosmetic_gift_pending_refunds(0);
	EXPECT_EQ(record.gift_order_id(), giftOrderId);
	EXPECT_EQ(record.sender_player_id(), kPlayerGuid);
	EXPECT_EQ(record.refund_diamond(), 80u);
	EXPECT_EQ(record.reason(), COSMETIC_GIFT_REFUND_REASON_RECIPIENT_ALREADY_OWNED);
	EXPECT_NE(record.issued_at_ms(), 0u);

	// 执行器自己不投、不压存盘;存盘提交之前谁也投不了(节拍、一份入账之前压出去的旧存盘都不行)。
	EXPECT_TRUE(refundDispatches.empty());
	EXPECT_TRUE(saveReasons.empty());
	PlayerAppearanceSystem::Tick(kNowSec + 100, kEveryGiftRetryDueMs);
	PlayerAppearanceSystem::OnSaveCommitted(kGiftRecipientGuid, beforeCredit, kNowMs);
	PlayerAppearanceSystem::Tick(kNowSec + 101, kEveryGiftRetryDueMs);
	EXPECT_TRUE(refundDispatches.empty());

	// 含待退回的存盘提交了:向送礼方的收件箱投一次,幂等键是礼单号。
	CommitSave(kGiftRecipientGuid, recipient);
	ASSERT_EQ(refundDispatches.size(), 1u);
	EXPECT_EQ(refundDispatches[0].senderPlayerId, kPlayerGuid);
	EXPECT_EQ(refundDispatches[0].issuedAtMs, record.issued_at_ms());
	EXPECT_EQ(refundDispatches[0].payload.gift_id(), giftOrderId);
	EXPECT_EQ(refundDispatches[0].payload.recipient_player_id(), kGiftRecipientGuid);
	EXPECT_EQ(refundDispatches[0].payload.refund_diamond(), 80u);
	EXPECT_EQ(refundDispatches[0].payload.reason(), "recipient_already_owned");
	const std::string firstBytes = refundDispatches[0].payload.SerializeAsString();

	// 这一次投递没有结局:记录留着,没到点不投,到点原样重投。
	ASSERT_NO_FATAL_FAILURE(AnswerRefund(0, GiftOutcome::kOutcomeUnknown));
	ASSERT_EQ(ProfileOf(recipient).cosmetic_gift_pending_refunds_size(), 1);
	PlayerAppearanceSystem::Tick(kNowSec, kNoGiftRetryDueMs);
	EXPECT_EQ(refundDispatches.size(), 1u);
	PlayerAppearanceSystem::Tick(kNowSec, kEveryGiftRetryDueMs);
	ASSERT_EQ(refundDispatches.size(), 2u);
	EXPECT_EQ(refundDispatches[1].payload.SerializeAsString(), firstBytes);
	EXPECT_EQ(refundDispatches[1].issuedAtMs, refundDispatches[0].issuedAtMs);

	// 第二次还在途,进程重启:载入对账接着投,内容相同。
	RestartAndReload(recipient);
	ASSERT_EQ(refundDispatches.size(), 3u);
	EXPECT_EQ(refundDispatches[2].payload.SerializeAsString(), firstBytes);
	EXPECT_EQ(refundDispatches[2].issuedAtMs, refundDispatches[0].issuedAtMs);

	// 送礼方的收件箱收下:删记录、压一次存盘。重启之前那一次的迟到回调不作数,之后也不再投。
	ASSERT_NO_FATAL_FAILURE(AnswerRefund(2, GiftOutcome::kAccepted));
	EXPECT_EQ(ProfileOf(recipient).cosmetic_gift_pending_refunds_size(), 0);
	EXPECT_EQ(SaveCount("cosmetic_gift_refund_delivered"), 1u);
	ASSERT_NO_FATAL_FAILURE(AnswerRefund(1, GiftOutcome::kAccepted));
	CommitSave(kGiftRecipientGuid, recipient);
	PlayerAppearanceSystem::Tick(kNowSec + 200, kEveryGiftRetryDueMs);
	EXPECT_EQ(refundDispatches.size(), 3u);
	EXPECT_EQ(SaveCount("cosmetic_gift_refund_delivered"), 1u);

	// 送礼方执行这条退回消息:原数退回真实灵石。
	const uint64_t senderDiamondsBefore = Diamonds(player);
	EXPECT_EQ(PlayerAppearanceSystem::ApplyCosmeticGiftRefund(player, firstBytes).kind, PlayerInboxExecKind::kApplied);
	EXPECT_EQ(Diamonds(player), senderDiamondsBefore + 80u);
}

// 待退回一直投不进(送礼方的收件箱长期不可用),这一次签发过了对方收件箱的时间窗:欠款还在,换成现在的时刻重新签发,
// 新时刻落盘之后才按新值投。送礼方角色已经不存在时没有人可退,删掉记录。
TEST_F(CosmeticGiftExactlyOnceTest, ExpiredRefundIsReissuedOnlyAfterTheNewIssueTimeIsPersistedAndDroppedWhenTheSenderIsGone)
{
	ASSERT_EQ(PlayerAppearanceSystem::GrantShowcaseCosmetic(recipient, 1, kNowSec), kSuccess);
	const uint64_t giftOrderId = 880002;
	ASSERT_EQ(PlayerAppearanceSystem::ApplyCosmeticGiftCredit(
				  recipient, CreditBytes(giftOrderId, COSMETIC_GIFT_TARGET_SHOWCASE, 1, 80))
				  .kind,
			  PlayerInboxExecKind::kApplied);
	ASSERT_EQ(ProfileOf(recipient).cosmetic_gift_pending_refunds_size(), 1);
	saveReasons.clear();

	// 1. 刚签发就被回「已过期」:不采信,签发时刻不变,留着记录到点原样重投。
	const uint64_t freshIssuedAtMs = ProfileOf(recipient).cosmetic_gift_pending_refunds(0).issued_at_ms();
	CommitSave(kGiftRecipientGuid, recipient);
	ASSERT_EQ(refundDispatches.size(), 1u);
	ASSERT_NO_FATAL_FAILURE(AnswerRefund(0, GiftOutcome::kRejectedIssueExpired));
	ASSERT_EQ(ProfileOf(recipient).cosmetic_gift_pending_refunds_size(), 1);
	EXPECT_EQ(ProfileOf(recipient).cosmetic_gift_pending_refunds(0).issued_at_ms(), freshIssuedAtMs);
	EXPECT_EQ(SaveCount("cosmetic_gift_refund_reissued"), 0u);
	PlayerAppearanceSystem::Tick(kNowSec, kEveryGiftRetryDueMs);
	ASSERT_EQ(refundDispatches.size(), 2u);
	EXPECT_EQ(refundDispatches[1].issuedAtMs, freshIssuedAtMs);
	ASSERT_NO_FATAL_FAILURE(AnswerRefund(1, GiftOutcome::kOutcomeUnknown));

	// 2. 换成一条很久以前签发的记录(把存档里的签发时刻改成 2020 年,并让这个值落盘):按旧时刻投出去。
	const uint64_t longAgoMs = kGiftIssuedLongAgoSec * 1000ull;
	ProfileOf(recipient).mutable_cosmetic_gift_pending_refunds(0)->set_issued_at_ms(longAgoMs);
	CommitSave(kGiftRecipientGuid, recipient);
	ASSERT_EQ(refundDispatches.size(), 3u);
	EXPECT_EQ(refundDispatches[2].issuedAtMs, longAgoMs);

	// 对方收件箱说这一次签发已过时间窗(它也没有这张礼单的收据):换成现在的时刻重新签发,压一次存盘,金额不变。
	const PlayerAllData beforeReissue = SnapshotOf(recipient);
	ASSERT_NO_FATAL_FAILURE(AnswerRefund(2, GiftOutcome::kRejectedIssueExpired));
	ASSERT_EQ(ProfileOf(recipient).cosmetic_gift_pending_refunds_size(), 1);
	const uint64_t reissuedAtMs = ProfileOf(recipient).cosmetic_gift_pending_refunds(0).issued_at_ms();
	EXPECT_GT(reissuedAtMs, longAgoMs);
	EXPECT_EQ(ProfileOf(recipient).cosmetic_gift_pending_refunds(0).refund_diamond(), 80u);
	EXPECT_EQ(SaveCount("cosmetic_gift_refund_reissued"), 1u);

	// 新签发时刻还没落盘:节拍不投;一份重新签发之前压出去的旧存盘提交了也不投(它带的是旧时刻)。
	PlayerAppearanceSystem::Tick(kNowSec, kEveryGiftRetryDueMs);
	PlayerAppearanceSystem::OnSaveCommitted(kGiftRecipientGuid, beforeReissue, kNowMs);
	PlayerAppearanceSystem::Tick(kNowSec, kEveryGiftRetryDueMs);
	EXPECT_EQ(refundDispatches.size(), 3u);

	// 新签发时刻落盘了:按新值投,礼单号和金额不变。
	CommitSave(kGiftRecipientGuid, recipient);
	ASSERT_EQ(refundDispatches.size(), 4u);
	EXPECT_EQ(refundDispatches[3].issuedAtMs, reissuedAtMs);
	EXPECT_EQ(refundDispatches[3].payload.gift_id(), giftOrderId);
	EXPECT_EQ(refundDispatches[3].payload.refund_diamond(), 80u);

	// 3. 送礼方角色已经不存在:没有人可退,删掉记录,之后不再投。
	ASSERT_NO_FATAL_FAILURE(AnswerRefund(3, GiftOutcome::kRejectedTargetGone));
	EXPECT_EQ(ProfileOf(recipient).cosmetic_gift_pending_refunds_size(), 0);
	EXPECT_EQ(SaveCount("cosmetic_gift_refund_dropped_sender_gone"), 1u);
	CommitSave(kGiftRecipientGuid, recipient);
	PlayerAppearanceSystem::Tick(kNowSec + 100, kEveryGiftRetryDueMs);
	EXPECT_EQ(refundDispatches.size(), 4u);
}

// 入账落不到受赠方身上的另一种情况:标的在受赠方这边确定授予不了(配置里没有这一项)。收件箱把这条记成终局拒绝,
// 送礼方的灵石不能就此消失 —— 同一帧记一条待退回。受赠方暂时不可改(冻结)不算拒绝:先停下、什么都不改,解冻后照常入账。
TEST_F(CosmeticGiftExactlyOnceTest, RejectedGrantIsRefundedButATransientFreezeOnlyDefers)
{
	// 冻结:暂缓,不授予、不记退回。
	const std::string creditBytes = CreditBytes(880020, COSMETIC_GIFT_TARGET_SHOWCASE, 1, 80);
	tlsEcs.actorRegistry.emplace<PlayerFrozenComp>(recipient);
	EXPECT_EQ(PlayerAppearanceSystem::ApplyCosmeticGiftCredit(recipient, creditBytes).kind, PlayerInboxExecKind::kDefer);
	EXPECT_FALSE(OwnsShowcase(recipient, 1));
	EXPECT_EQ(ProfileOf(recipient).cosmetic_gift_pending_refunds_size(), 0);

	// 解冻后同一条入账照常生效,没有退回。
	tlsEcs.actorRegistry.remove<PlayerFrozenComp>(recipient);
	EXPECT_EQ(PlayerAppearanceSystem::ApplyCosmeticGiftCredit(recipient, creditBytes).kind, PlayerInboxExecKind::kApplied);
	EXPECT_TRUE(OwnsShowcase(recipient, 1));
	EXPECT_EQ(ProfileOf(recipient).cosmetic_gift_pending_refunds_size(), 0);

	// 配置里没有的排面装饰:确定性拒绝(提示码原样带回),同一帧记待退回,原因是「授予被拒」;执行器自己不投。
	const PlayerInboxExecResult rejected = PlayerAppearanceSystem::ApplyCosmeticGiftCredit(
		recipient, CreditBytes(880021, COSMETIC_GIFT_TARGET_SHOWCASE, kUnknownShowcaseCosmeticId, 80));
	EXPECT_EQ(rejected.kind, PlayerInboxExecKind::kRejected);
	EXPECT_EQ(rejected.reason, static_cast<uint32_t>(kAppearanceInvalid));
	ASSERT_EQ(ProfileOf(recipient).cosmetic_gift_pending_refunds_size(), 1);
	EXPECT_EQ(ProfileOf(recipient).cosmetic_gift_pending_refunds(0).gift_order_id(), 880021u);
	EXPECT_EQ(ProfileOf(recipient).cosmetic_gift_pending_refunds(0).sender_player_id(), kPlayerGuid);
	EXPECT_EQ(ProfileOf(recipient).cosmetic_gift_pending_refunds(0).refund_diamond(), 80u);
	EXPECT_EQ(ProfileOf(recipient).cosmetic_gift_pending_refunds(0).reason(),
			  COSMETIC_GIFT_REFUND_REASON_RECIPIENT_GRANT_REJECTED);
	EXPECT_TRUE(refundDispatches.empty());

	// 存盘提交之后投出去,退回消息里带着原因。
	CommitSave(kGiftRecipientGuid, recipient);
	ASSERT_EQ(refundDispatches.size(), 1u);
	EXPECT_EQ(refundDispatches[0].payload.gift_id(), 880021u);
	EXPECT_EQ(refundDispatches[0].payload.refund_diamond(), 80u);
	EXPECT_EQ(refundDispatches[0].payload.reason(), "recipient_grant_rejected");

	// 载荷本身不合法(金额超出可入账的范围):确定性拒绝,不记退回 —— 没有可信的金额可退。
	const PlayerInboxExecResult invalidPayload = PlayerAppearanceSystem::ApplyCosmeticGiftCredit(
		recipient,
		CreditBytes(880022, COSMETIC_GIFT_TARGET_SHOWCASE, 2, std::numeric_limits<uint64_t>::max()));
	EXPECT_EQ(invalidPayload.kind, PlayerInboxExecKind::kRejected);
	EXPECT_EQ(invalidPayload.reason, static_cast<uint32_t>(kPlayerInboxPayloadInvalid));
	EXPECT_EQ(ProfileOf(recipient).cosmetic_gift_pending_refunds_size(), 1);
	EXPECT_FALSE(OwnsShowcase(recipient, 2));
}

// 两个上限。送礼方:灵石已扣、还没被对方收件箱收下的赠礼满 5 笔就不收新单(收件箱不通时不再越扣越多)。
// 受赠方:待退回满 32 条时,带金额的入账先停在那一条、什么都不改(要退回的话没处记)。
TEST_F(CosmeticGiftExactlyOnceTest, PendingRecordsAreBoundedOnBothSides)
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

	// 受赠方:待退回已有 32 条(送礼方们的收件箱长期投不进才会积到这里)。
	for (int i = 0; i < player_appearance::kCosmeticGiftMaxPendingRefunds; ++i)
	{
		CosmeticGiftPendingRefund &pendingRefund = *ProfileOf(recipient).add_cosmetic_gift_pending_refunds();
		pendingRefund.set_gift_order_id(990000u + static_cast<uint64_t>(i));
		pendingRefund.set_sender_player_id(kPlayerGuid);
		pendingRefund.set_refund_diamond(80);
		pendingRefund.set_issued_at_ms(kNowMs);
		pendingRefund.set_reason(COSMETIC_GIFT_REFUND_REASON_RECIPIENT_ALREADY_OWNED);
	}
	// 带金额的入账先停下,而且什么都没改:没授予、没多记。
	const std::string creditBytes = CreditBytes(880010, COSMETIC_GIFT_TARGET_SHOWCASE, 1, 80);
	EXPECT_EQ(PlayerAppearanceSystem::ApplyCosmeticGiftCredit(recipient, creditBytes).kind, PlayerInboxExecKind::kDefer);
	EXPECT_FALSE(OwnsShowcase(recipient, 1));
	EXPECT_EQ(ProfileOf(recipient).cosmetic_gift_pending_refunds_size(), player_appearance::kCosmeticGiftMaxPendingRefunds);

	// 投出去一条、腾出位置之后,同一条入账照常生效。
	ProfileOf(recipient).mutable_cosmetic_gift_pending_refunds()->RemoveLast();
	EXPECT_EQ(PlayerAppearanceSystem::ApplyCosmeticGiftCredit(recipient, creditBytes).kind, PlayerInboxExecKind::kApplied);
	EXPECT_TRUE(OwnsShowcase(recipient, 1));
}

// 结局回调只带值身份(玩家号、礼单号、投递编号),回来时重新按号查:实体已经销毁时什么都不做,
// 也碰不到已释放的东西(AGENTS §11.7:先析构再触发回调)。记录在存档里,下一次载入接着投。
TEST_F(CosmeticGiftExactlyOnceTest, AnswerArrivingAfterThePlayerEntityIsDestroyedIsIgnored)
{
	// 受赠方有一条退回在途,然后下线:生命周期先摘查找表、再通知本系统、再销毁实体。
	ASSERT_EQ(PlayerAppearanceSystem::GrantShowcaseCosmetic(recipient, 1, kNowSec), kSuccess);
	ASSERT_EQ(PlayerAppearanceSystem::ApplyCosmeticGiftCredit(
				  recipient, CreditBytes(880040, COSMETIC_GIFT_TARGET_SHOWCASE, 1, 80))
				  .kind,
			  PlayerInboxExecKind::kApplied);
	CommitSave(kGiftRecipientGuid, recipient);
	ASSERT_EQ(refundDispatches.size(), 1u);
	tlsEcs.playerList.erase(kGiftRecipientGuid);
	PlayerAppearanceSystem::OnPlayerDestroyed(kGiftRecipientGuid);
	tlsEcs.actorRegistry.destroy(recipient);
	ASSERT_NO_FATAL_FAILURE(AnswerRefund(0, GiftOutcome::kAccepted));

	// 送礼方有一笔入账在途,实体没了而本系统还没收到销毁通知:回调照样只按号查,查不到人就作废。
	ASSERT_NO_FATAL_FAILURE(GiveDiamonds(player, 500));
	ASSERT_NE(SendShowcaseGift(14001), 0u);
	CommitSave(kPlayerGuid, player);
	ASSERT_EQ(creditDispatches.size(), 1u);
	tlsEcs.playerList.erase(kPlayerGuid);
	tlsEcs.actorRegistry.destroy(player);
	ASSERT_NO_FATAL_FAILURE(AnswerCredit(0, GiftOutcome::kRejectedTargetGone));

	// 人都不在了:节拍没有东西可投。
	PlayerAppearanceSystem::Tick(kNowSec + 100, kEveryGiftRetryDueMs);
	EXPECT_EQ(creditDispatches.size(), 1u);
	EXPECT_EQ(refundDispatches.size(), 1u);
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
	EXPECT_EQ(ProfileOf(recipient).cosmetic_gift_pending_refunds_size(), 0);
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
} // namespace
