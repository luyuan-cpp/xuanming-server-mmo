#include <gtest/gtest.h>
#include "engine/core/type_define/player_guid_comp.h"

#include <limits>
#include <set>
#include <string>
#include <utility>
#include "modules/bag/bag_service.h"
#include "modules/bag/comp/player_bags_comp.h"
#include "modules/condition/condition_type.h"
#include "modules/gain_block/gain_block_service.h"
#include "modules/id_segment/guid_segment_registry.h"
#include "modules/mission/comp/mission_comp.h"
#include "modules/mission/system/mission.h"
#include "proto/common/component/actor_comp.pb.h"
#include "proto/common/component/player_comp.pb.h"
#include "proto/common/database/bag_quest_mail_data.pb.h"
#include "modules/mission/mission_events.h"
#include "services/scene/player/comp/player_frozen_comp.h"
#include "services/scene/player/comp/player_ownership_comp.h"
#include "services/scene/player/system/bag_marshal.h"
#include "services/scene/player/system/mission_marshal.h"
#include "services/scene/player/system/player_level_rules.h"
#include "services/scene/player/system/player_mission.h"
#include "table/code/activityschedule_table.h"
#include "table/code/condition_table.h"
#include "table/code/dungeon_table.h"
#include "table/code/monster_table.h"
#include "table/code/item_table.h"
#include "table/code/mission_table.h"
#include "table/code/reward_table.h"
#include "table/proto/tip/common_error_tip.pb.h"
#include "table/proto/tip/mission_error_tip.pb.h"
#include "table/proto/tip/reward_error_tip.pb.h"
#include "thread_context/ecs_context.h"
#include "../mission_sample_tables.h"

namespace {
class ScopedGlobalItemBlock {
public:
    explicit ScopedGlobalItemBlock(uint32_t configId)
        : configId(configId), wasBlocked(GainBlockService::IsGloballyBlocked(GainBlockService::GainType::kItem, configId)) {
        GainBlockService::BlockGlobal(GainBlockService::GainType::kItem, this->configId);
    }
    ~ScopedGlobalItemBlock() {
        if (wasBlocked) GainBlockService::BlockGlobal(GainBlockService::GainType::kItem, configId);
        else GainBlockService::UnblockGlobal(GainBlockService::GainType::kItem, configId);
    }
    ScopedGlobalItemBlock(const ScopedGlobalItemBlock&) = delete;
    ScopedGlobalItemBlock& operator=(const ScopedGlobalItemBlock&) = delete;
private:
    uint32_t configId;
    bool wasBlocked;
};

// Tests temporarily alter already-owned snapshot rows/maps only; no table files are written.
// Restore on every exit (including fatal assertions), before any later test sees the snapshot.
template<class T>
struct ScopedTestRestore {
    T& value;
    T saved;
    explicit ScopedTestRestore(T& target) : value(target), saved(target) {}
    ~ScopedTestRestore() { value = std::move(saved); }
};
bool ArmMissionTestItemSegment(uint64_t lo = 100000, uint64_t hi = 200000) {
    auto& client = tlsGuidSegmentRegistry.Get(GuidKind::kItem);
    client.Reset();
    GuidSegmentClient::Options options;
    options.mixIds = false;
    options.kindName = "item";
    options.initialStep = 100000;
    if (!client.Enable(options, [](const std::string&, uint32_t) { return true; },
        [](GuidSegmentClient::TimerKind, double, std::function<void()>) {}, [] { return 0.0; })) return false;
    client.Warm();
    client.OnResponse(0, lo, hi);
    return client.IsReady();
}

class PlayerMissionSystemTest : public testing::Test {
protected:
    void SetUp() override {
        mission_samples::Install();
        ItemTableManager::Instance().Load();
        DungeonTableManager::Instance().Load();
        MonsterTableManager::Instance().Load();
        ASSERT_TRUE(ArmMissionTestItemSegment());
        player = tlsEcs.actorRegistry.create();
        tlsEcs.actorRegistry.emplace<PlayerGuidComp>(player, Guid{424242});
        tlsEcs.actorRegistry.emplace<PlayerOwnerEpochComp>(player).epoch = 1;
        auto& bags = tlsEcs.actorRegistry.emplace<PlayerBagsComp>(player);
        for (auto& bag : bags.bags) bag.SetPlayerGuid(Guid{424242});
        ASSERT_EQ(kSuccess, PlayerMissionSystem::Initialize(player));
    }
    void TearDown() override {
        if (tlsEcs.actorRegistry.valid(player)) tlsEcs.actorRegistry.destroy(player);
        // 恢复其它背包测试使用的无 I/O 号段基线。
        EXPECT_TRUE(ArmMissionTestItemSegment(1, uint64_t{1} << 54));
    }
    MissionsComp& Missions() { return tlsEcs.actorRegistry.get<MissionsContainerComp>(player).map.at(0); }
    Bag& Inventory() { return tlsEcs.actorRegistry.get<PlayerBagsComp>(player).bags[kInventory]; }
    void ReadyReward(uint32_t id = 12) { Missions().RestoreCompleted(id); Missions().RestoreClaimable(id); }
    // Rules coverage intentionally bypasses content reachability: sample missions 1/2 reference
    // monsters 3/4 with no dungeon spawn, but still exercise ordered and damaged progress handling.
    uint32_t AcceptForRuleTest(uint32_t id) {
        AcceptMissionEvent event;
        event.player = player;
        event.missionId = id;
        return MissionSystem::AcceptMission(event, Missions(), MissionConfig::GetSingleton());
    }
    ConditionEvent Kill(uint32_t monster, uint32_t count = 1) {
        ConditionEvent event;
        event.player = player;
        event.conditionType = static_cast<uint32_t>(eConditionType::kConditionKillMonster);
        event.conditionIds.push_back(monster);
        event.amount = count;
        return event;
    }
    void Progress(uint32_t monster, uint32_t count = 1) {
        PlayerMissionSystem::OnCondition(player, Kill(monster, count));
    }
    uint32_t ItemCount() {
        uint32_t count = 0;
        Inventory().ForEachItem([&count](Guid, const ItemComp& item) {
            EXPECT_TRUE(item.bound()) << "任务奖励只供自用";
            count += item.size();
        });
        return count;
    }
    // 销毁后立刻重建:entt 复用刚释放的槽位并把 version 加一,得到一个高 32 位非 0 的句柄。
    void RecreatePlayerOnRecycledSlot() {
        tlsEcs.actorRegistry.destroy(player);
        player = tlsEcs.actorRegistry.create();
        tlsEcs.actorRegistry.emplace<PlayerGuidComp>(player, Guid{424242});
        tlsEcs.actorRegistry.emplace<PlayerOwnerEpochComp>(player).epoch = 1;
        auto& bags = tlsEcs.actorRegistry.emplace<PlayerBagsComp>(player);
        for (auto& bag : bags.bags) bag.SetPlayerGuid(Guid{424242});
        ASSERT_EQ(kSuccess, PlayerMissionSystem::Initialize(player));
    }
    entt::entity player{entt::null};
};

TEST_F(PlayerMissionSystemTest, ReadCheckDoesNotCreateStateAndRejectsArbitraryScope) {
    const auto other = tlsEcs.actorRegistry.create();
    tlsEcs.actorRegistry.emplace<PlayerGuidComp>(other, Guid{123});
    EXPECT_EQ(kServiceUnavailable, PlayerMissionSystem::CheckAccept(other, 0, 4, 1000));
    EXPECT_EQ(nullptr, tlsEcs.actorRegistry.try_get<MissionsContainerComp>(other));
    EXPECT_EQ(kInvalidParameter, PlayerMissionSystem::Accept(player, 1, 4, 1000));
    EXPECT_EQ(0u, Missions().MissionSize());
    tlsEcs.actorRegistry.destroy(other);
}

TEST_F(PlayerMissionSystemTest, AcceptRejectsUnknownEmptyAndUnsupportedContentWithoutSideEffects) {
    EXPECT_EQ(kInvalidTableId, PlayerMissionSystem::Accept(player, 0, 999999, 1000));
    EXPECT_EQ(kInvalidTableData, PlayerMissionSystem::Accept(player, 0, 3, 1000));
    EXPECT_EQ(kServiceUnavailable, PlayerMissionSystem::Accept(player, 0, 6, 1000));
    EXPECT_EQ(0u, Missions().MissionSize());
    EXPECT_EQ(0u, Missions().TypeSetSize());
    EXPECT_EQ(0u, ItemCount());
}

TEST_F(PlayerMissionSystemTest, AcceptRejectsDuplicateTypeAndCompletedMission) {
    ASSERT_EQ(kSuccess, PlayerMissionSystem::Accept(player, 0, 4, 123456789));
    EXPECT_EQ(kMissionIdRepeated, PlayerMissionSystem::Accept(player, 0, 4, 123456790));
    EXPECT_EQ(kMissionTypeAlreadyExists, PlayerMissionSystem::Accept(player, 0, 7, 123456790));
    Progress(1);
    ASSERT_TRUE(Missions().IsComplete(4));
    EXPECT_EQ(kMissionAlreadyCompleted, PlayerMissionSystem::Accept(player, 0, 4, 123456791));
}

TEST_F(PlayerMissionSystemTest, SuccessfulClaimGrantsWholeRewardOnceAndConsumesClaimableOnlyAfterGrant) {
    ReadyReward();
    ASSERT_EQ(kSuccess, PlayerMissionSystem::ClaimReward(player, 0, 12));
    EXPECT_EQ(4u, ItemCount());
    EXPECT_FALSE(Missions().IsClaimable(12));
    EXPECT_TRUE(Missions().IsComplete(12));
    EXPECT_EQ(kRewardAlreadyClaimed, PlayerMissionSystem::ClaimReward(player, 0, 12));
    EXPECT_EQ(4u, ItemCount());
    EXPECT_EQ(kInvalidParameter, PlayerMissionSystem::ClaimReward(player, 1, 12));
}

TEST_F(PlayerMissionSystemTest, PrematureAndCorruptClaimDoesNotGrant) {
    EXPECT_EQ(kMissionIdNotInRewardList, PlayerMissionSystem::ClaimReward(player, 0, 12));
    Missions().RestoreClaimable(12);
    EXPECT_EQ(kInvalidTableData, PlayerMissionSystem::ClaimReward(player, 0, 12));
    EXPECT_TRUE(Missions().IsClaimable(12));
    EXPECT_EQ(0u, ItemCount());
}

TEST_F(PlayerMissionSystemTest, FullBagRetainsEntireRewardAndRetrySucceeds) {
    ReadyReward();
    Inventory().SetCapacityForRestore(3);
    EXPECT_NE(kSuccess, PlayerMissionSystem::ClaimReward(player, 0, 12));
    EXPECT_EQ(0u, ItemCount());
    EXPECT_TRUE(Missions().IsClaimable(12));
    Inventory().SetCapacityForRestore(4);
    EXPECT_EQ(kSuccess, PlayerMissionSystem::ClaimReward(player, 0, 12));
    EXPECT_EQ(4u, ItemCount());
}

TEST_F(PlayerMissionSystemTest, BlockedRewardAndFrozenPlayerPreserveClaimAndBag) {
    ReadyReward();
    {
        const ScopedGlobalItemBlock blocked(1);
        EXPECT_NE(kSuccess, PlayerMissionSystem::ClaimReward(player, 0, 12));
        EXPECT_TRUE(Missions().IsClaimable(12));
        EXPECT_EQ(0u, ItemCount());
    }
    tlsEcs.actorRegistry.emplace<PlayerFrozenComp>(player);
    EXPECT_NE(kSuccess, PlayerMissionSystem::ClaimReward(player, 0, 12));
    EXPECT_NE(kSuccess, PlayerMissionSystem::Accept(player, 0, 4, 1000));
    EXPECT_TRUE(Missions().IsClaimable(12));
    EXPECT_EQ(0u, ItemCount());
    tlsEcs.actorRegistry.remove<PlayerFrozenComp>(player);
    tlsEcs.actorRegistry.emplace<PlayerTravelHandoffComp>(player);
    EXPECT_NE(kSuccess, PlayerMissionSystem::ClaimReward(player, 0, 12));
    EXPECT_NE(kSuccess, PlayerMissionSystem::Accept(player, 0, 4, 1000));
    tlsEcs.actorRegistry.remove<PlayerTravelHandoffComp>(player);
    tlsEcs.actorRegistry.emplace<UnregisterPlayer>(player);
    EXPECT_NE(kSuccess, PlayerMissionSystem::ClaimReward(player, 0, 12));
    EXPECT_NE(kSuccess, PlayerMissionSystem::Accept(player, 0, 4, 1000));
    tlsEcs.actorRegistry.remove<UnregisterPlayer>(player);
    EXPECT_EQ(kSuccess, PlayerMissionSystem::ClaimReward(player, 0, 12));
    EXPECT_EQ(4u, ItemCount());
    EXPECT_FALSE(Missions().IsClaimable(12));
}

TEST_F(PlayerMissionSystemTest, SegmentTailCannotPartiallyGrantReward) {
    ReadyReward();
    BagAllData before;
    bag_marshal::Marshal(player, before);
    ASSERT_TRUE(ArmMissionTestItemSegment(500000, 500002));
    EXPECT_NE(kSuccess, PlayerMissionSystem::ClaimReward(player, 0, 12));
    EXPECT_EQ(0u, ItemCount());
    // 候选事务失败允许已签发号作废，不能部分改玩家资产或消费领取资格。
    EXPECT_EQ(0u, tlsGuidSegmentRegistry.Get(GuidKind::kItem).Available());
    EXPECT_EQ(2u, tlsGuidSegmentRegistry.Get(GuidKind::kItem).GetStats().issued);
    BagAllData unchanged;
    bag_marshal::Marshal(player, unchanged);
    EXPECT_EQ(before.SerializeAsString(), unchanged.SerializeAsString());
    EXPECT_TRUE(Missions().IsClaimable(12));
    ASSERT_TRUE(ArmMissionTestItemSegment(500002, 500006));
    ASSERT_EQ(kSuccess, PlayerMissionSystem::ClaimReward(player, 0, 12));
    EXPECT_EQ(4u, ItemCount());
    EXPECT_FALSE(Missions().IsClaimable(12));
    Inventory().ForEachItem([](Guid guid, const ItemComp&) { EXPECT_GE(guid, 500002u); });
}

TEST_F(PlayerMissionSystemTest, MissingRewardConfigurationDoesNotConsumeClaim) {
    Missions().RestoreCompleted(999999);
    Missions().RestoreClaimable(999999);
    EXPECT_EQ(kInvalidTableData, PlayerMissionSystem::ClaimReward(player, 0, 999999));
    EXPECT_TRUE(Missions().IsClaimable(999999));
    EXPECT_EQ(0u, ItemCount());
}

TEST_F(PlayerMissionSystemTest, AutoRewardFailureRemainsClaimableAndDoesNotRepeatAfterManualRetry) {
    Inventory().SetCapacityForRestore(3);
    ASSERT_EQ(kSuccess, PlayerMissionSystem::Accept(player, 0, 4, 1000));
    Progress(1);
    ASSERT_TRUE(Missions().IsComplete(4));
    ASSERT_TRUE(Missions().IsClaimable(4));
    EXPECT_EQ(0u, ItemCount());
    Inventory().SetCapacityForRestore(4);
    ASSERT_EQ(kSuccess, PlayerMissionSystem::ClaimReward(player, 0, 4));
    EXPECT_EQ(kRewardAlreadyClaimed, PlayerMissionSystem::ClaimReward(player, 0, 4));
    EXPECT_EQ(4u, ItemCount());
}

// 生产代码里没有任何地方调用 dispatcher.update():任务完成的副作用必须在完成的那一次
// 调用里落地。以前三类事件全部 enqueue,线上永远不派发,自动发奖与任务链全部失效。
TEST_F(PlayerMissionSystemTest, AutoRewardIsGrantedWithoutDispatcherUpdate) {
    Inventory().SetCapacityForRestore(4);
    ASSERT_EQ(kSuccess, PlayerMissionSystem::Accept(player, 0, 4, 1000));
    Progress(1);
    ASSERT_TRUE(Missions().IsComplete(4));
    EXPECT_FALSE(Missions().IsClaimable(4));
    EXPECT_EQ(4u, ItemCount());
}

// 任务事件里的实体整数曾被截成 uint32,丢掉 version:槽位复用过的玩家在 handler 里
// valid() 判否,自动发奖被静默丢弃。
TEST_F(PlayerMissionSystemTest, AutoRewardReachesPlayerOnRecycledEntitySlot) {
    RecreatePlayerOnRecycledSlot();
    ASSERT_NE(0u, entt::to_version(player));
    Inventory().SetCapacityForRestore(4);
    ASSERT_EQ(kSuccess, PlayerMissionSystem::Accept(player, 0, 4, 1000));
    Progress(1);
    ASSERT_TRUE(Missions().IsComplete(4));
    EXPECT_FALSE(Missions().IsClaimable(4));
    EXPECT_EQ(4u, ItemCount());
}

TEST_F(PlayerMissionSystemTest, OrderedDuplicateTargetsRequireSeparateFacts) {
    ASSERT_EQ(kSuccess, AcceptForRuleTest(2));
    Progress(2, 2); // 第二目标不能抢跑。
    EXPECT_EQ(0u, Missions().GetMissionList().missions().at(2).progress(1));
    Progress(1);
    Progress(2, 2);
    Progress(3);
    Progress(4, 2);
    ASSERT_TRUE(Missions().IsAccepted(2));
    EXPECT_EQ(0u, Missions().GetMissionList().missions().at(2).progress(4));
    Progress(4, 2);
    EXPECT_TRUE(Missions().IsAccepted(2));
    Progress(4, 2);
    EXPECT_TRUE(Missions().IsComplete(2));
    EXPECT_TRUE(Missions().IsClaimable(2));
}

TEST_F(PlayerMissionSystemTest, HugeProgressSaturatesAndStartsNextMissionSynchronously) {
    ASSERT_EQ(kSuccess, PlayerMissionSystem::Accept(player, 0, 7, 1000));
    Progress(1, std::numeric_limits<uint32_t>::max());
    EXPECT_TRUE(Missions().IsComplete(7));
    EXPECT_TRUE(Missions().IsAccepted(8));
}

TEST_F(PlayerMissionSystemTest, TruncatedProgressCannotComplete) {
    // 独立玩家夹具避免上一条完成后的同步任务链占用相同任务类型。
    ASSERT_EQ(kSuccess, AcceptForRuleTest(1));
    auto& active = (*Missions().GetMutableMissionList().mutable_missions())[1];
    active.mutable_progress()->RemoveLast();
    Progress(1, std::numeric_limits<uint32_t>::max());
    EXPECT_TRUE(Missions().IsAccepted(1));
    EXPECT_FALSE(Missions().IsComplete(1));
}

TEST_F(PlayerMissionSystemTest, FrozenConditionDoesNotAdvanceMission) {
    ASSERT_EQ(kSuccess, PlayerMissionSystem::Accept(player, 0, 4, 1000));
    tlsEcs.actorRegistry.emplace<PlayerFrozenComp>(player);
    Progress(1);
    EXPECT_TRUE(Missions().IsAccepted(4));
    EXPECT_EQ(0u, Missions().GetMissionList().missions().at(4).progress(0));
}

TEST_F(PlayerMissionSystemTest, MissionAndRewardSurviveRoundTripWithoutAwardOrAcceptSideEffects) {
    ASSERT_EQ(kSuccess, PlayerMissionSystem::Accept(player, 0, 7, 1234));
    Progress(1, 3);
    ReadyReward();
    QuestAllData saved;
    mission_marshal::Marshal(player, saved);
    mission_marshal::Unmarshal(player, saved);
    EXPECT_EQ(3u, Missions().GetMissionList().missions().at(7).progress(0));
    EXPECT_TRUE(Missions().GetTypeFilter().contains({1, 1}));
    EXPECT_TRUE(Missions().IsClaimable(12));
    EXPECT_EQ(0u, ItemCount());
    Progress(1, 5);
    EXPECT_TRUE(Missions().IsComplete(7));
}

TEST_F(PlayerMissionSystemTest, ClaimedRewardAndStableItemIdsSurviveReloadWithoutDuplicateGrant) {
    ReadyReward();
    ASSERT_EQ(kSuccess, PlayerMissionSystem::ClaimReward(player, 0, 12));
    QuestAllData quest;
    BagAllData bag;
    mission_marshal::Marshal(player, quest);
    bag_marshal::Marshal(player, bag);
    std::set<uint64_t> before;
    for (const auto& item : bag.items()) before.insert(item.instance().item_id());
    bag_marshal::Unmarshal(player, bag);
    mission_marshal::Unmarshal(player, quest);
    EXPECT_EQ(kRewardAlreadyClaimed, PlayerMissionSystem::ClaimReward(player, 0, 12));
    EXPECT_EQ(4u, ItemCount());
    BagAllData after;
    bag_marshal::Marshal(player, after);
    std::set<uint64_t> afterIds;
    for (const auto& item : after.items()) afterIds.insert(item.instance().item_id());
    EXPECT_EQ(before, afterIds);
}

TEST_F(PlayerMissionSystemTest, UnknownConfigurationAndOtherScopesArePreservedWithoutOpeningClaim) {
    auto& container = tlsEcs.actorRegistry.get<MissionsContainerComp>(player);
    // 本二进制不认识的已完成任务以位图里超出容量的位出现,见 CompletedBitsBeyondThisBuildSurviveLoadAndSave。
    auto& oldScope = container.GetOrCreate(9);
    oldScope.RestoreClaimable(999999);
    auto& active = (*oldScope.GetMutableMissionList().mutable_missions())[999998];
    active.set_id(999998);
    active.add_progress(123);
    QuestAllData saved;
    mission_marshal::Marshal(player, saved);
    mission_marshal::Unmarshal(player, saved);
    const auto* restored = container.Get(9);
    ASSERT_NE(nullptr, restored);
    EXPECT_TRUE(restored->IsClaimable(999999));
    EXPECT_EQ(123u, restored->GetMissionList().missions().at(999998).progress(0));
    QuestAllData again;
    mission_marshal::Marshal(player, again);
    EXPECT_EQ(saved.SerializeAsString(), again.SerializeAsString());
    EXPECT_EQ(kInvalidParameter, PlayerMissionSystem::ClaimReward(player, 9, 999999));
}

TEST_F(PlayerMissionSystemTest, CompletedMissionsAreSavedAsBitIndexBitmap) {
    // 位序是导表器发的,只增不改:任务 1 是第 0 位,任务 11 是第 10 位,任务 15 是第 14 位。
    ASSERT_EQ(0u, MissionBitMap.at(1)); ASSERT_EQ(10u, MissionBitMap.at(11)); ASSERT_EQ(14u, MissionBitMap.at(15));
    for (const uint32_t id : {1u, 11u, 15u}) Missions().RestoreCompleted(id);
    QuestAllData saved;
    mission_marshal::Marshal(player, saved);
    ASSERT_EQ(1, saved.scopes_size());
    // 每字节低位在前:第 0 位是首字节的 0x01;第 10、14 位是第二个字节的 0x04 | 0x40。
    EXPECT_EQ(std::string("\x01\x44", 2), saved.scopes(0).mission_list().complete_missions());

    // 读回来再存,逐字节不变;运行时的任务列表里不留位图字段。
    mission_marshal::Unmarshal(player, saved);
    EXPECT_TRUE(Missions().IsComplete(1)); EXPECT_TRUE(Missions().IsComplete(11)); EXPECT_TRUE(Missions().IsComplete(15));
    EXPECT_FALSE(Missions().IsComplete(12));
    EXPECT_TRUE(Missions().GetMissionList().complete_missions().empty());
    QuestAllData again;
    mission_marshal::Marshal(player, again);
    EXPECT_EQ(saved.SerializeAsString(), again.SerializeAsString());
}

TEST_F(PlayerMissionSystemTest, CompletedBitsBeyondThisBuildSurviveLoadAndSave) {
    // 更新版本的表多出来的任务:位序超出本二进制的位图容量,不认识也要原样存回去。
    const std::size_t unknownBit = kMissionBitmapCapacity + 5;
    std::string bits(unknownBit / 8 + 1, '\0');
    bits[0] = 0x01;
    bits[unknownBit / 8] = static_cast<char>(bits[unknownBit / 8] | (1 << (unknownBit % 8)));
    QuestAllData newer;
    newer.add_scopes()->mutable_mission_list()->set_complete_missions(bits);
    mission_marshal::Unmarshal(player, newer);
    EXPECT_TRUE(Missions().IsComplete(1));
    Missions().RestoreCompleted(11);
    QuestAllData saved;
    mission_marshal::Marshal(player, saved);
    bits[1] = static_cast<char>(bits[1] | 0x04);
    EXPECT_EQ(bits, saved.scopes(0).mission_list().complete_missions());
}

TEST_F(PlayerMissionSystemTest, OrderedMissionRoundTripRebuildsTheCurrentObjective) {
    ASSERT_EQ(kSuccess, AcceptForRuleTest(2));
    Progress(1);
    Progress(2, 1);
    QuestAllData saved;
    mission_marshal::Marshal(player, saved);
    mission_marshal::Unmarshal(player, saved);
    Progress(3); // 第二目标仍未完成，不能跳到第三目标。
    const auto& progress = Missions().GetMissionList().missions().at(2);
    EXPECT_EQ(1u, progress.progress(0));
    EXPECT_EQ(1u, progress.progress(1));
    EXPECT_EQ(0u, progress.progress(2));
    Progress(2, 1);
    Progress(3);
    EXPECT_EQ(1u, Missions().GetMissionList().missions().at(2).progress(2));
}

TEST_F(PlayerMissionSystemTest, EmptySnapshotLoadsNoMissions) {
    QuestAllData saved;
    mission_marshal::Unmarshal(player, saved);
    EXPECT_FALSE(Missions().IsComplete(12));
    EXPECT_FALSE(Missions().IsClaimable(12));
    EXPECT_EQ(0u, Missions().MissionSize());
}

TEST_F(PlayerMissionSystemTest, InvalidEntityAndMissingBagDoNotConsumeReward) {
    EXPECT_EQ(kThisEntityIsInvalid, PlayerMissionSystem::Initialize(entt::null));
    EXPECT_EQ(kThisEntityIsInvalid, PlayerMissionSystem::ClaimReward(entt::null, 0, 12));
    ReadyReward();
    tlsEcs.actorRegistry.remove<PlayerBagsComp>(player);
    EXPECT_EQ(kServiceUnavailable, PlayerMissionSystem::ClaimReward(player, 0, 12));
    EXPECT_TRUE(Missions().IsClaimable(12));
}
TEST_F(PlayerMissionSystemTest, ActivityAcceptUsesCappedLevelWithoutChangingStoredLevel) {
    const auto* mission = MissionTableManager::Instance().FindByIdSilent(15).first;
    const auto* schedule = ActivityScheduleTableManager::Instance().FindByIdSilent(15).first;
    const auto* condition = ConditionTableManager::Instance().FindByIdSilent(24).first;
    ASSERT_NE(nullptr, mission);
    ASSERT_NE(nullptr, schedule);
    ASSERT_NE(nullptr, condition);
    auto& missionRow = *const_cast<MissionTable*>(mission);
    auto& scheduleRow = *const_cast<ActivityScheduleTable*>(schedule);
    auto& conditionRow = *const_cast<ConditionTable*>(condition);
    ScopedTestRestore restoreMission(missionRow);
    ScopedTestRestore restoreSchedule(scheduleRow);
    ScopedTestRestore restoreCondition(conditionRow);
    missionRow.clear_condition_id();
    missionRow.add_condition_id(24);
    missionRow.clear_target_count();
    missionRow.add_target_count(1);
    missionRow.set_auto_reward(0);
    conditionRow.set_condition_category(static_cast<uint32_t>(eConditionType::kConditionLevelUp));
    conditionRow.clear_condition1();
    conditionRow.set_quantity_type(1);
    conditionRow.set_comparison_op(0);
    scheduleRow.set_baseline_start_at_ms(1000);
    scheduleRow.set_baseline_end_at_ms(2000);
    auto& level = tlsEcs.actorRegistry.emplace<LevelComp>(player);
    for (const uint32_t storedLevel : {0u, playerlevel::kMaxLevel + 1}) {
        // 仅重建本例的任务夹具，正式配表与存储等级均不被接取路径修改。
        tlsEcs.actorRegistry.remove<MissionsContainerComp>(player);
        ASSERT_EQ(kSuccess, PlayerMissionSystem::Initialize(player));
        level.set_level(storedLevel);
        const uint32_t effectiveLevel = storedLevel == 0 ? 1 : playerlevel::kMaxLevel;
        missionRow.set_target_count(0, effectiveLevel + 1);
        scheduleRow.set_enabled(false);
        EXPECT_EQ(kFeatureUnavailable, PlayerMissionSystem::Accept(player, 0, 15, 1500));
        EXPECT_FALSE(Missions().IsAccepted(15));
        scheduleRow.set_enabled(true);
        ASSERT_EQ(kSuccess, PlayerMissionSystem::Accept(player, 0, 15, 1500));
        ASSERT_TRUE(Missions().IsAccepted(15));
        ASSERT_EQ(1, Missions().GetMissionList().missions().at(15).progress_size());
        EXPECT_EQ(effectiveLevel, Missions().GetMissionList().missions().at(15).progress(0));
        EXPECT_FALSE(Missions().IsComplete(15));
        EXPECT_EQ(storedLevel, level.level());
    }
}

// 带等级条件的任务接取时要按当前生效等级补一次进度。缺 LevelComp(加载不变量被破坏)时在写任务之前拒绝,
// 不接下之后再静默跳过、留下一条缺了当前等级进度的任务;组件也不补建(组件访问规则「校验前置」,2026-11-05)。
TEST_F(PlayerMissionSystemTest, LevelConditionAcceptIsRefusedBeforeAnyWriteWhenLevelComponentIsMissing) {
    const auto* mission = MissionTableManager::Instance().FindByIdSilent(15).first;
    const auto* schedule = ActivityScheduleTableManager::Instance().FindByIdSilent(15).first;
    const auto* condition = ConditionTableManager::Instance().FindByIdSilent(24).first;
    ASSERT_NE(nullptr, mission);
    ASSERT_NE(nullptr, schedule);
    ASSERT_NE(nullptr, condition);
    auto& missionRow = *const_cast<MissionTable*>(mission);
    auto& scheduleRow = *const_cast<ActivityScheduleTable*>(schedule);
    auto& conditionRow = *const_cast<ConditionTable*>(condition);
    ScopedTestRestore restoreMission(missionRow);
    ScopedTestRestore restoreSchedule(scheduleRow);
    ScopedTestRestore restoreCondition(conditionRow);
    missionRow.clear_condition_id();
    missionRow.add_condition_id(24);
    missionRow.clear_target_count();
    missionRow.add_target_count(5);
    missionRow.set_auto_reward(0);
    conditionRow.set_condition_category(static_cast<uint32_t>(eConditionType::kConditionLevelUp));
    conditionRow.clear_condition1();
    conditionRow.set_quantity_type(1);
    conditionRow.set_comparison_op(0);
    scheduleRow.set_baseline_start_at_ms(1000);
    scheduleRow.set_baseline_end_at_ms(2000);
    scheduleRow.set_enabled(true);
    ASSERT_FALSE(tlsEcs.actorRegistry.any_of<LevelComp>(player)) << "夹具默认不挂等级组件";

    EXPECT_EQ(kServiceUnavailable, PlayerMissionSystem::CheckAccept(player, 0, 15, 1500));
    EXPECT_EQ(kServiceUnavailable, PlayerMissionSystem::Accept(player, 0, 15, 1500));
    EXPECT_FALSE(Missions().IsAccepted(15));
    EXPECT_EQ(0u, Missions().MissionSize());
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<LevelComp>(player)) << "读路径不补建持久组件";

    tlsEcs.actorRegistry.emplace<LevelComp>(player).set_level(3);
    ASSERT_EQ(kSuccess, PlayerMissionSystem::Accept(player, 0, 15, 1500)) << "组件齐全时照常接取";
    ASSERT_EQ(1, Missions().GetMissionList().missions().at(15).progress_size());
    EXPECT_EQ(3u, Missions().GetMissionList().missions().at(15).progress(0)) << "按当前生效等级补进度";
    EXPECT_FALSE(Missions().IsComplete(15));
}

TEST_F(PlayerMissionSystemTest, OwnedLevelFactsReplaceProgressInsteadOfAccumulating) {
    struct LevelConfig : MissionConfig {
        google::protobuf::RepeatedField<uint32_t> conditions;
        google::protobuf::RepeatedField<uint32_t> targets;
        LevelConfig() { conditions.Add(24); targets.Add(40); }
        const google::protobuf::RepeatedField<uint32_t>& GetConditionIds(uint32_t) const override { return conditions; }
        const google::protobuf::RepeatedField<uint32_t>& GetTargetCounts(uint32_t) const override { return targets; }
        uint32_t GetRewardId(uint32_t) const override { return 0; }
    } config;
    AcceptMissionEvent accept;
    accept.player = player;
    accept.missionId = 4;
    ASSERT_EQ(kSuccess, MissionSystem::AcceptMission(accept, Missions(), config));
    ConditionEvent level;
    level.player = player;
    level.conditionType = static_cast<uint32_t>(eConditionType::kConditionLevelUp);
    level.conditionIds.push_back(20);
    level.amount = 20;
    MissionFollowUps followUps;
    MissionSystem::HandleConditionEvent(level, Missions(), config, followUps);
    MissionSystem::HandleConditionEvent(level, Missions(), config, followUps);
    ASSERT_TRUE(Missions().IsAccepted(4));
    EXPECT_EQ(20u, Missions().GetMissionList().missions().at(4).progress(0));
    level.amount = 40;
    level.conditionIds[0] = 40;
    MissionSystem::HandleConditionEvent(level, Missions(), config, followUps);
    EXPECT_TRUE(Missions().IsComplete(4));
}
TEST_F(PlayerMissionSystemTest, CheckClaimMatchesEligibilityWithoutReservingItemsOrIds) {
    EXPECT_EQ(kMissionIdNotInRewardList, PlayerMissionSystem::CheckClaim(player, 0, 12));
    ReadyReward();
    Inventory().SetCapacityForRestore(0);
    const auto remaining = tlsGuidSegmentRegistry.Get(GuidKind::kItem).Available();
    QuestAllData before;
    mission_marshal::Marshal(player, before);
    EXPECT_EQ(kSuccess, PlayerMissionSystem::CheckClaim(player, 0, 12));
    EXPECT_EQ(kSuccess, PlayerMissionSystem::CheckClaim(player, 0, 12));
    EXPECT_EQ(remaining, tlsGuidSegmentRegistry.Get(GuidKind::kItem).Available());
    EXPECT_EQ(0u, ItemCount());
    QuestAllData after;
    mission_marshal::Marshal(player, after);
    EXPECT_EQ(before.SerializeAsString(), after.SerializeAsString());
    tlsEcs.actorRegistry.emplace<PlayerFrozenComp>(player);
    EXPECT_EQ(kInvalidParameter, PlayerMissionSystem::CheckClaim(player, 0, 12));
    EXPECT_EQ(kInvalidParameter, PlayerMissionSystem::ClaimReward(player, 0, 12));
}
// 高等级角色晚接等级任务链:够得着的几环接连完成、各自待领,停在还没到的那一环并显示当前等级。
TEST_F(PlayerMissionSystemTest, LateLevelChainCatchesUpToTheCurrentLevel) {
    auto& levelCondition = *const_cast<ConditionTable*>(ConditionTableManager::Instance().FindByIdSilent(24).first);
    levelCondition.clear_condition1();
    levelCondition.set_quantity_type(1);
    for (const uint32_t id : {7u, 8u, 9u}) { // 目标等级依次为 8、9、10
        auto& row = *const_cast<MissionTable*>(MissionTableManager::Instance().FindByIdSilent(id).first);
        row.set_condition_id(0, 24);
        row.set_auto_reward(0);
    }
    tlsEcs.actorRegistry.emplace<LevelComp>(player).set_level(9);
    ASSERT_EQ(kSuccess, PlayerMissionSystem::Accept(player, 0, 7, 1000));
    for (const uint32_t id : {7u, 8u}) {
        EXPECT_TRUE(Missions().IsComplete(id)) << id;
        EXPECT_TRUE(Missions().IsClaimable(id)) << id;
    }
    ASSERT_TRUE(Missions().IsAccepted(9));
    EXPECT_EQ(9u, Missions().GetMissionList().missions().at(9).progress(0));
}

TEST_F(PlayerMissionSystemTest, ChainDoesNotReopenANextMissionThatIsAlreadyDone) {
    Missions().RestoreCompleted(8);
    ASSERT_EQ(kSuccess, PlayerMissionSystem::Accept(player, 0, 7, 1000));
    Progress(1, 8);
    EXPECT_TRUE(Missions().IsComplete(7));
    EXPECT_FALSE(Missions().IsAccepted(8));
    EXPECT_EQ(kSuccess, PlayerMissionSystem::CheckAccept(player, 0, 9, 1000)) << "后面的环仍可手动接";
}

// 正式表:每个非活动任务,新角色都要接得了。活动任务另有排期门禁。
TEST_F(PlayerMissionSystemTest, EveryShippedMissionCanBeAcceptedByANewPlayer) {
    MissionTableManager::Instance().Load();
    ConditionTableManager::Instance().Load();
    RewardTableManager::Instance().Load();
    tlsEcs.actorRegistry.emplace<LevelComp>(player).set_level(1);
    ASSERT_GT(MissionTableManager::Instance().Count(), 0u);
    for (const auto& mission : MissionTableManager::Instance().FindAll().data()) {
        if (mission.mission_type() == 2) continue;
        EXPECT_EQ(kSuccess, PlayerMissionSystem::CheckAccept(player, 0, mission.id(), 1000)) << mission.id();
    }
}

TEST_F(PlayerMissionSystemTest, ReachableDungeonMonstersGateMissionCatalogWithoutMutation) {
    for (const uint32_t id : {1u, 2u, 10u, 11u})
        EXPECT_EQ(kServiceUnavailable, PlayerMissionSystem::Accept(player, 0, id, 1000)) << id;
    for (const uint32_t id : {4u, 7u, 8u, 9u, 12u, 13u})
        EXPECT_EQ(kSuccess, PlayerMissionSystem::CheckAccept(player, 0, id, 1000)) << id;
    EXPECT_EQ(0u, Missions().MissionSize());
    EXPECT_EQ(0u, Missions().TypeSetSize());
    EXPECT_EQ(0u, ItemCount());
}

TEST_F(PlayerMissionSystemTest, KillAnyAndGenericFiltersRequireAtLeastOneActuallyReachableMonster) {
    const auto [condition, error] = ConditionTableManager::Instance().FindByIdSilent(1);
    ASSERT_NE(nullptr, condition);
    auto& mutableCondition = *const_cast<ConditionTable*>(condition);
    ScopedTestRestore restore(mutableCondition);
    mutableCondition.clear_condition1();
    mutableCondition.add_condition1(3); // exists in Monster, no Dungeon references it
    mutableCondition.add_condition1(1);
    EXPECT_EQ(kSuccess, PlayerMissionSystem::CheckAccept(player, 0, 4, 1000));
    mutableCondition.set_condition1(1, 4);
    EXPECT_EQ(kServiceUnavailable, PlayerMissionSystem::CheckAccept(player, 0, 4, 1000));
    mutableCondition.clear_condition1();
    EXPECT_EQ(kSuccess, PlayerMissionSystem::CheckAccept(player, 0, 4, 1000));
    mutableCondition.add_condition2(1);
    EXPECT_EQ(kServiceUnavailable, PlayerMissionSystem::CheckAccept(player, 0, 4, 1000));
}

TEST_F(PlayerMissionSystemTest, MissingDungeonOrMonsterConfigurationFailsClosed) {
    {
        auto& ids = const_cast<DungeonTableManager::IdMapType&>(DungeonTableManager::Instance().GetIdMap());
        ScopedTestRestore restore(ids);
        ids.clear();
        EXPECT_EQ(kServiceUnavailable, PlayerMissionSystem::Accept(player, 0, 4, 1000));
    }
    {
        auto& ids = const_cast<MonsterTableManager::IdMapType&>(MonsterTableManager::Instance().GetIdMap());
        ScopedTestRestore restore(ids);
        ids.erase(1); // a Dungeon reference cannot substitute for an absent monster config
        EXPECT_EQ(kServiceUnavailable, PlayerMissionSystem::CheckAccept(player, 0, 4, 1000));
        EXPECT_EQ(kSuccess, PlayerMissionSystem::CheckAccept(player, 0, 9, 1000));
        ids.clear();
        EXPECT_EQ(kServiceUnavailable, PlayerMissionSystem::Accept(player, 0, 9, 1000));
    }
    EXPECT_EQ(kSuccess, PlayerMissionSystem::CheckAccept(player, 0, 4, 1000));
    EXPECT_EQ(0u, Missions().MissionSize());
}

TEST_F(PlayerMissionSystemTest, AcceptBackfillsSavedPrerequisitesOnceWithoutReplayingOtherMissions) {
    // Give a second real mission row the same completion dependency with a target of two.
    // This represents an already-active consumer that must not receive another mission's backfill.
    const auto [row, error] = MissionTableManager::Instance().FindByIdSilent(13);
    ASSERT_NE(nullptr, row);
    auto& mutableRow = *const_cast<MissionTable*>(row);
    ScopedTestRestore restore(mutableRow);
    mutableRow.clear_condition_id();
    mutableRow.add_condition_id(27); // completed mission 15
    mutableRow.clear_target_count();
    mutableRow.add_target_count(2);
    Missions().RestoreCompleted(15);
    ASSERT_EQ(kSuccess, PlayerMissionSystem::Accept(player, 0, 13, 1000));
    ASSERT_EQ(1u, Missions().GetMissionList().missions().at(13).progress(0));
    ASSERT_EQ(kSuccess, PlayerMissionSystem::Accept(player, 0, 14, 2000));
    EXPECT_EQ(1u, Missions().GetMissionList().missions().at(13).progress(0));
    const auto& dependency = Missions().GetMissionList().missions().at(14);
    EXPECT_EQ(1u, dependency.progress(0));
    EXPECT_EQ(0u, dependency.progress(1));
    EXPECT_EQ(kMissionIdRepeated, PlayerMissionSystem::Accept(player, 0, 14, 3000));
    EXPECT_EQ(1u, Missions().GetMissionList().missions().at(13).progress(0));
    EXPECT_EQ(0u, ItemCount());
}

TEST_F(PlayerMissionSystemTest, CompletedPrerequisitesSurviveReloadAndFinishLateAcceptedMission) {
    const auto* row = MissionTableManager::Instance().FindByIdSilent(14).first;
    ASSERT_NE(nullptr, row);
    auto& mutableRow = *const_cast<MissionTable*>(row);
    ScopedTestRestore restore(mutableRow);
    // 此例验证重载与待领事实；显式使用手动领取，避免同步自动发奖消费待领位。
    mutableRow.set_auto_reward(0);
    Missions().RestoreCompleted(15);
    Missions().RestoreCompleted(16);
    QuestAllData saved;
    mission_marshal::Marshal(player, saved);
    mission_marshal::Unmarshal(player, saved);
    ASSERT_EQ(kSuccess, PlayerMissionSystem::Accept(player, 0, 14, 1000));
    EXPECT_TRUE(Missions().IsComplete(14));
    EXPECT_TRUE(Missions().IsClaimable(14));
    EXPECT_FALSE(Missions().IsAccepted(14));
    EXPECT_EQ(kMissionAlreadyCompleted, PlayerMissionSystem::Accept(player, 0, 14, 2000));
    EXPECT_EQ(0u, ItemCount());
}

TEST_F(PlayerMissionSystemTest, TargetedConditionRefreshDoesNotReplaceLiveEventFanout) {
    Missions().SetMissionTypeNotRepeated(false);
    ASSERT_EQ(kSuccess, AcceptForRuleTest(7));
    ASSERT_EQ(kSuccess, AcceptForRuleTest(8));
    MissionFollowUps followUps;
    MissionSystem::HandleConditionEvent(Kill(1), Missions(), MissionConfig::GetSingleton(), followUps, 7);
    EXPECT_EQ(1u, Missions().GetMissionList().missions().at(7).progress(0));
    EXPECT_EQ(0u, Missions().GetMissionList().missions().at(8).progress(0));
    MissionSystem::HandleConditionEvent(Kill(1), Missions(), MissionConfig::GetSingleton(), followUps);
    EXPECT_EQ(2u, Missions().GetMissionList().missions().at(7).progress(0));
    EXPECT_EQ(1u, Missions().GetMissionList().missions().at(8).progress(0));
}
TEST_F(PlayerMissionSystemTest, PartiallyFilledStacksUseExactBatchGuidBudgetWithoutPartialReward) {
    const auto [reward, error] = RewardTableManager::Instance().FindByIdSilent(1);
    ASSERT_NE(nullptr, reward);
    auto& mutableReward = *const_cast<RewardTable*>(reward);
    ScopedTestRestore restore(mutableReward);
    mutableReward.clear_reward();
    for (const uint32_t configId : {10u, 11u}) {
        const auto [item, itemError] = ItemTableManager::Instance().FindByIdSilent(configId);
        ASSERT_NE(nullptr, item);
        ASSERT_EQ(999u, item->max_stack_size());
        auto* entry = mutableReward.add_reward();
        entry->set_reward_item(configId);
        entry->set_reward_count(1998);
    }
    // Two partial stacks for each config offer 1996 free units. Each 1998-item reward
    // needs exactly one new instance, even though its no-merge upper bound is two.
    // 奖励绑定入包，只并进同样绑定的旧堆。
    const auto boundStack = [](Guid guid, uint32_t configId) {
        ItemComp item;
        item.set_item_id(guid);
        item.set_config_id(configId);
        item.set_size(1);
        item.set_bound(true);
        return item;
    };
    Inventory().RestoreItems({{boundStack(900001, 10), 0}, {boundStack(900002, 10), 1},
                              {boundStack(900003, 11), 2}, {boundStack(900004, 11), 3}});
    ASSERT_EQ(4u, ItemCount());
    ReadyReward();
    BagAllData before;
    bag_marshal::Marshal(player, before);
    ASSERT_TRUE(ArmMissionTestItemSegment(500000, 500001));
    EXPECT_NE(kSuccess, PlayerMissionSystem::ClaimReward(player, 0, 12));
    EXPECT_TRUE(Missions().IsClaimable(12));
    EXPECT_EQ(0u, tlsGuidSegmentRegistry.Get(GuidKind::kItem).Available());
    EXPECT_EQ(1u, tlsGuidSegmentRegistry.Get(GuidKind::kItem).GetStats().issued);
    BagAllData unchanged;
    bag_marshal::Marshal(player, unchanged);
    EXPECT_EQ(before.SerializeAsString(), unchanged.SerializeAsString());
    // 失败中已取出的号作废，补段不能复用它。
    ASSERT_TRUE(ArmMissionTestItemSegment(500001, 500003));
    ASSERT_EQ(kSuccess, PlayerMissionSystem::ClaimReward(player, 0, 12));
    EXPECT_EQ(4000u, ItemCount());
    EXPECT_EQ(0u, tlsGuidSegmentRegistry.Get(GuidKind::kItem).Available());
    EXPECT_FALSE(Missions().IsClaimable(12));
    EXPECT_EQ(kRewardAlreadyClaimed, PlayerMissionSystem::ClaimReward(player, 0, 12));
    EXPECT_EQ(4000u, ItemCount());
}
} // namespace
