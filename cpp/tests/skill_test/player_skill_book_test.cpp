#include "gtest/gtest.h"

#include <cstdint>
#include <vector>

#include <google/protobuf/unknown_field_set.h>

#include "engine/core/time/system/time.h"
#include "modules/currency/comp/player_currency_comp.h"
#include "modules/currency/constants/currency.h"
#include "modules/currency/system/currency_system.h"
#include "player/comp/player_frozen_comp.h"
#include "player/comp/player_ownership_comp.h"
#include "player/system/player_attribute.h"
#include "player/system/player_craft.h"
#include "player/system/player_level_rules.h"
#include "player/system/player_skill.h"
#include "player/system/player_support_effects.h"
#include "player/system/scheme_name_rules.h"
#include "player/system/skill_loadout_rules.h"
#include "modules/bag/comp/player_bags_comp.h"
#include "proto/common/component/actor_attribute_state_comp.pb.h"
#include "proto/common/component/client_request_ledger_comp.pb.h"
#include "proto/common/component/player_attribute_comp.pb.h"
#include "player/system/player_pet.h"
#include "player/system/attribute_allocation_rules.h"
#include "proto/common/component/player_pet_comp.pb.h"
#include "proto/scene/player_pet.pb.h"
#include "table/code/pet_table.h"
#include "table/code/petrule_table.h"
#include "table/code/attributeallocratio_table.h"
#include "table/code/attributepool_table.h"
#include "table/code/attributedimension_table.h"
#include "table/code/attributerule_table.h"
#include "table/proto/tip/attribute_error_tip.pb.h"
#include "table/proto/tip/pet_error_tip.pb.h"
#include "proto/battle/battle_data.pb.h"
#include "proto/common/component/actor_comp.pb.h"
#include "proto/common/component/battle_comp.pb.h"
#include "proto/common/component/currency_comp.pb.h"
#include "proto/common/component/player_comp.pb.h"
#include "proto/common/component/player_craft_comp.pb.h"
#include "proto/common/component/player_skill_comp.pb.h"
#include "proto/scene/player_skill.pb.h"
#include "services/battle/system/class_skill_rules.h"
#include "table/code/skill_table.h"
#include "table/code/buff_table.h"
#include "table/proto/tip/common_error_tip.pb.h"
#include "table/proto/tip/skill_error_tip.pb.h"
#include "../utility_expand_sample_table.h"
#include <thread_context/ecs_context.h>

// PlayerSkillSystem 的技能书 / 修习 / 加载整理 / 战斗快照 / 被动加成(docs/design/class-skills.md §3~§7)。
// 读真表(generated/tables:Skill / Class / Buff 由 skill_test.cpp 的 main 加载),技能 id 跟着 data/Skill.xlsx 走。
// 只挂技能书需要的组件:属性重算缺输入时会记 ERROR 并跳过,不影响这里断言的技能与货币状态。

namespace {

constexpr uint32_t kPoZhenJingFeng = 1101;   // 破军 主动 解锁 1(初始)
constexpr uint32_t kHengGeLieYue = 1102;     // 破军 主动 解锁 10
constexpr uint32_t kTieGuZhuHun = 1106;      // 破军 被动 防御 8%,解锁 1(初始)
constexpr uint32_t kXuanFuLuoYao = 1201;     // 玄霄 主动 解锁 1(初始)
constexpr uint32_t kLingTaiNingYuan = 1206;  // 玄霄 被动 解锁 1(初始)
constexpr uint32_t kTingFengShiXi = 1406;    // 逐风 被动 暴击 5 个百分点,解锁 1
constexpr uint32_t kLegacySkill = 1;         // 旧通用占位技能

class PlayerSkillBookTest : public ::testing::Test {
protected:
    void SetUp() override {
        schemename::SetNameFilter([](std::string_view name) {
            return name.find("官方") == std::string_view::npos;
        });
        utility_expand_samples::InstallPrices();
    }

    void TearDown() override {
        schemename::SetNameFilter({});
        for (const auto player : players) {
            if (tlsEcs.actorRegistry.valid(player)) {
                tlsEcs.actorRegistry.destroy(player);
            }
        }
    }

    entt::entity NewPlayer(uint32_t classId, uint32_t level, uint64_t gold) {
        const auto player = tlsEcs.actorRegistry.create();
        players.push_back(player);
        tlsEcs.actorRegistry.emplace<PlayerOwnerEpochComp>(player).epoch = 1;
        tlsEcs.actorRegistry.emplace<PlayerSkillListComp>(player);
        tlsEcs.actorRegistry.emplace<PlayerUint32Comp>(player).set_class_(classId);
        tlsEcs.actorRegistry.emplace<LevelComp>(player).set_level(level);
        tlsEcs.actorRegistry.emplace<CurrencyComp>(player);
        tlsEcs.actorRegistry.emplace<PlayerCurrencyComp>(player);
        if (gold > 0) {
            EXPECT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, static_cast<int64_t>(gold)));
        }
        return player;
    }

    // 返回刚加的条目,给要在条目上挂未知字段 / 内部 id 的用例用;列表被整体替换(SanitizeSkillList 剔除了条目)后失效
    static PlayerSkillComp* Own(entt::entity player, uint32_t skillTableId, uint32_t rank) {
        auto* entry = tlsEcs.actorRegistry.get<PlayerSkillListComp>(player).add_skill_list();
        entry->set_skill_table_id(skillTableId);
        entry->set_rank(rank);
        return entry;
    }

    static const SkillTable* Row(uint32_t skillTableId) {
        return SkillTableManager::Instance().FindByIdSilent(skillTableId).first;
    }

    static std::vector<uint32_t> OwnedIds(entt::entity player) {
        std::vector<uint32_t> ids;
        for (const auto& skill : tlsEcs.actorRegistry.get<PlayerSkillListComp>(player).skill_list()) {
            ids.push_back(skill.skill_table_id());
        }
        return ids;
    }

    static uint32_t StoredRank(entt::entity player, uint32_t skillTableId) {
        for (const auto& skill : tlsEcs.actorRegistry.get<PlayerSkillListComp>(player).skill_list()) {
            if (skill.skill_table_id() == skillTableId) {
                return skill.rank();
            }
        }
        return 0;
    }

    static UpgradeSkillResponse Upgrade(entt::entity player, uint32_t skillTableId, uint32_t expectedRank,
                                        uint32_t count) {
        UpgradeSkillRequest request;
        request.set_skill_table_id(skillTableId);
        request.set_expected_rank(expectedRank);
        request.set_count(count);
        UpgradeSkillResponse response;
        PlayerSkillSystem::UpgradeSkill(player, request, response);
        return response;
    }

    static const SkillCatalogEntry* FindEntry(const ListSkillsResponse& book, uint32_t skillTableId) {
        for (const auto& entry : book.catalog()) {
            if (entry.skill_table_id() == skillTableId) {
                return &entry;
            }
        }
        return nullptr;
    }

    std::vector<entt::entity> players;
};

}  // namespace

TEST_F(PlayerSkillBookTest, FreeCatalogIsSharedAcrossClassesAndLearningUsesTheServerRank)
{
    const auto player = NewPlayer(1, 30, 100000);
    const auto otherClass = NewPlayer(2, 30, 100000);
    ListSkillsResponse first, second;
    ASSERT_EQ(PlayerSkillSystem::BuildSkillBook(player, first), kSuccess);
    ASSERT_EQ(PlayerSkillSystem::BuildSkillBook(otherClass, second), kSuccess);
    ASSERT_EQ(first.catalog_size(), 81); // 41 首发人物自由技 + 3 成长被动 + 14 兵谋定向 + 8 奇策构筑 + 5 叠势成长被动 + 10 合纵卷/绝学。
    ASSERT_EQ(second.catalog_size(), first.catalog_size());
    EXPECT_NE(FindEntry(first, 10041), nullptr); // A41 玄镜映法：人物专属主动。
    EXPECT_EQ(FindEntry(first, 10018), nullptr); // A18 仅限宝宝学习。
    EXPECT_EQ(FindEntry(first, 13001), nullptr); // T01 仅限宝宝学习。
    for (int i = 0; i < first.catalog_size(); ++i) {
        EXPECT_EQ(first.catalog(i).skill_table_id(), second.catalog(i).skill_table_id());
        EXPECT_EQ(first.catalog(i).class_id(), 0u);
        EXPECT_EQ(first.catalog(i).rank(), 0u);
    }
    constexpr uint32_t sharedAttack = 10002; // A02，人物和宝宝均可学习。
    const auto* lockedView = FindEntry(first, sharedAttack);
    ASSERT_NE(lockedView, nullptr);
    EXPECT_TRUE(lockedView->craft_unlock_required());
    EXPECT_FALSE(lockedView->unlocked_by_book());
    EXPECT_EQ(lockedView->upgrade_block_tip_id(), static_cast<uint32_t>(kSkillCraftBookRequired));
    const auto blocked = Upgrade(otherClass, sharedAttack, 0, 1);
    EXPECT_EQ(blocked.error_message().id(), static_cast<uint32_t>(kSkillCraftBookRequired));
    EXPECT_EQ(CurrencySystem::GetBalance(otherClass, kCurrencyGold), 100000u);

    tlsEcs.actorRegistry.emplace_or_replace<PlayerCraftComp>(otherClass).add_book_unlocked_skill_ids(sharedAttack);
    const auto learned = Upgrade(otherClass, sharedAttack, 0, 1);
    ASSERT_FALSE(learned.has_error_message());
    const auto* view = FindEntry(learned.state(), sharedAttack);
    ASSERT_NE(view, nullptr);
    EXPECT_EQ(view->rank(), 1u);
    EXPECT_EQ(view->ability_kind(), 1u);
    EXPECT_EQ(view->caster_mask(), 3u);
    EXPECT_EQ(view->next_rank_cost(), classskill::UpgradeCost(2, 1));
    const auto balance = CurrencySystem::GetBalance(otherClass, kCurrencyGold);
    EXPECT_EQ(Upgrade(otherClass, sharedAttack, 0, 1).error_message().id(), kSkillRankChanged);
    EXPECT_EQ(CurrencySystem::GetBalance(otherClass, kCurrencyGold), balance);
    EXPECT_TRUE(PlayerSkillSystem::HasSkill(otherClass, sharedAttack));
}

TEST_F(PlayerSkillBookTest, FreeStaticAndAutomaticSkillsReachSnapshotWithoutBecomingManualActions)
{
    const auto player = NewPlayer(4, 30, 0);
    constexpr uint32_t hpPassive = 12004; // P04 的属性仅在 scene 计入。
    Own(player, 10002, 2);
    Own(player, hpPassive, 2);
    BattlePlayerSnapshot snapshot;
    PlayerSkillSystem::FillBattleSnapshot(player, snapshot);
    ASSERT_EQ(snapshot.skill_table_ids_size(), 1);
    EXPECT_EQ(snapshot.skill_table_ids(0), 10002u);
    EXPECT_EQ(snapshot.skill_ranks().at(hpPassive), 2u);
    ASSERT_NE(Row(hpPassive), nullptr);
    EXPECT_DOUBLE_EQ(PlayerSkillSystem::CollectPassiveBonus(player).maxHealth,
        Row(hpPassive)->passive_percent() * classskill::PassiveRankFactor(2));
}

TEST_F(PlayerSkillBookTest, PetSkillBookEnforcesOwnershipRankAndKeepsHealthRatio)
{
    PetTableManager::Instance().Load();
    PetRuleTableManager::Instance().Load();
    AttributePoolTableManager::Instance().Load();
    AttributeDimensionTableManager::Instance().Load();
    ASSERT_GT(PetTableManager::Instance().FindAll().data_size(), 0);
    const auto player = NewPlayer(1, 30, 100000);
    const auto stranger = NewPlayer(1, 30, 100000);
    tlsEcs.actorRegistry.emplace<PlayerPetComp>(stranger);
    auto& pets = tlsEcs.actorRegistry.emplace<PlayerPetComp>(player);
    pets.set_active_pet_id(88);
    auto* pet = pets.add_pets();
    pet->set_pet_id(88);
    pet->set_pet_table_id(PetSystem::kStarterPetTableId);
    pet->set_level(30);
    pet->set_health(1);
    pet->set_mana(1);
    (*pet->mutable_skill_ranks())[999999] = 11; // 未知键仍是存档资产。
    ListSkillsResponse book;
    ASSERT_EQ(PetSystem::BuildSkillBook(player, 88, book), kSuccess);
    EXPECT_EQ(book.pet_id(), 88u);
    EXPECT_EQ(book.catalog_size(), 42); // 原 34 宝宝技 + SP01/SP02 宝宝定向 2 招 + E05/E06 通用追击 2 招 + G09 宝宝叠势成长被动 1 招 + 合纵卷 3 招。
    EXPECT_EQ(FindEntry(book, 10003), nullptr); // A03 只可由人物学习。
    EXPECT_NE(FindEntry(book, 10018), nullptr); // A18 转为宝宝专属敌2主动。
    EXPECT_NE(FindEntry(book, 13001), nullptr); // T01 转为宝宝专属追击。
    EXPECT_EQ(PetSystem::BuildSkillBook(stranger, 88, book), kPetNotFound);

    UpgradeSkillRequest request;
    request.set_pet_id(88);
    request.set_skill_table_id(12004);
    request.set_count(1);
    UpgradeSkillResponse response;
    PetSystem::UpgradeSkill(stranger, request, response);
    EXPECT_EQ(response.error_message().id(), kPetNotFound);
    EXPECT_EQ(CurrencySystem::GetBalance(stranger, kCurrencyGold), 100000u);

    BattlePetSnapshot before;
    ASSERT_TRUE(PetSystem::BuildBattleSnapshot(player, before));
    pet->set_health(before.max_health() / 2);
    pet->set_mana(before.max_mana() / 2);
    const auto oldHealth = pet->health(), oldMana = pet->mana();
    PetSystem::UpgradeSkill(player, request, response);
    EXPECT_EQ(response.error_message().id(), static_cast<uint32_t>(kSkillCraftBookRequired));
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyGold), 100000u);

    tlsEcs.actorRegistry.emplace_or_replace<PlayerCraftComp>(player).add_book_unlocked_skill_ids(12004);
    PetSystem::UpgradeSkill(player, request, response);
    ASSERT_FALSE(response.has_error_message());
    EXPECT_EQ(pet->skill_ranks().at(12004), 1u);
    EXPECT_EQ(pet->skill_ranks().at(999999), 11u);
    BattlePetSnapshot after;
    ASSERT_TRUE(PetSystem::BuildBattleSnapshot(player, after));
    EXPECT_GT(after.max_health(), before.max_health());
    EXPECT_EQ(pet->health(), attributerules::RescaleCurrent(oldHealth, before.max_health(), after.max_health()));
    EXPECT_EQ(pet->mana(), attributerules::RescaleCurrent(oldMana, before.max_mana(), after.max_mana()));
    EXPECT_EQ(after.skill_ranks().at(12004), 1u);
    for (const auto id : after.skill_table_ids()) EXPECT_NE(id, 12004u);
    const auto balance = CurrencySystem::GetBalance(player, kCurrencyGold);
    PetSystem::UpgradeSkill(player, request, response);
    EXPECT_EQ(response.error_message().id(), kSkillRankChanged);
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyGold), balance);
    const auto petBeforeRejection = pet->SerializeAsString();
    request.set_skill_table_id(10003);
    PetSystem::UpgradeSkill(player, request, response);
    EXPECT_EQ(response.error_message().id(), kSkillNotInClass);
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyGold), balance);
    EXPECT_EQ(pet->SerializeAsString(), petBeforeRejection);
    request.set_skill_table_id(987654);
    PetSystem::UpgradeSkill(player, request, response);
    EXPECT_EQ(response.error_message().id(), kInvalidTableId);
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyGold), balance);
    EXPECT_EQ(pet->SerializeAsString(), petBeforeRejection);
}

// 旧实现遍历所有职业的种子,每个号都拿到 1 / 2 / 13;现在只按本职业 Class.skill 发首个主动 + 首个被动(1 重)
TEST_F(PlayerSkillBookTest, RegisterPlayerSeedsOnlyCurrentClassInitialSkills) {
    const auto player = NewPlayer(2, 1, 0);
    PlayerSkillSystem::EnsureInitialSkills(player);
    EXPECT_EQ(OwnedIds(player), (std::vector<uint32_t>{kXuanFuLuoYao, kLingTaiNingYuan}));
    EXPECT_EQ(StoredRank(player, kXuanFuLuoYao), 1u);
    EXPECT_EQ(StoredRank(player, kLingTaiNingYuan), 1u);

    PlayerSkillSystem::EnsureInitialSkills(player);  // 幂等
    EXPECT_EQ(OwnedIds(player).size(), 2u);
}

// 加载整理只剔除与版本无关的坏记录(ID 0、重复 ID 保留首条),其余原样携带(混版本设计 §12.1 D5 / D6):
// 旧占位技能写着的 rank、超过本版本最高重的重数、别的职业技能、查不到表的技能都不改写,生效与否 / 生效几重
// 由读路径按本版本的表判定;rank 0 的本职业初始种子即"未学",原地补回 1 重、位置不变
TEST_F(PlayerSkillBookTest, InitializeOnLoadDropsOnlyZeroAndDuplicateIdsAndCarriesTheRest) {
    const auto* hengGe = Row(kHengGeLieYue);
    ASSERT_NE(hengGe, nullptr);
    ASSERT_EQ(classskill::RankLimit(30, hengGe->unlock_level(), hengGe->max_rank()), hengGe->max_rank())
        << "夹具前提:30 级已能修满 1102";
    const uint32_t aboveMax = hengGe->max_rank() + 5;

    const auto player = NewPlayer(1, 30, 0);
    Own(player, kLegacySkill, 5);          // 旧占位技能:不生效,rank 原样携带
    Own(player, kXuanFuLuoYao, 3);         // 别的职业
    Own(player, kPoZhenJingFeng, 0);       // rank 0 的本职业初始种子:未学,原地补 1 重
    Own(player, kHengGeLieYue, aboveMax);  // 超过本版本最高重:不压回,按上限生效
    Own(player, kHengGeLieYue, 2);         // 重复:剔除,保留首条
    Own(player, 999999, 1);                // 表里没有
    Own(player, 0, 4);                     // ID 0:剔除

    PlayerSkillSystem::InitializeOnLoad(player);

    EXPECT_EQ(OwnedIds(player),
              (std::vector<uint32_t>{kLegacySkill, kXuanFuLuoYao, kPoZhenJingFeng, kHengGeLieYue, 999999, kTieGuZhuHun}));
    EXPECT_EQ(StoredRank(player, kLegacySkill), 5u);         // 不归零
    EXPECT_EQ(StoredRank(player, kXuanFuLuoYao), 3u);        // 保留,不生效
    EXPECT_EQ(StoredRank(player, kPoZhenJingFeng), 1u);      // 原地补 1 重,位置不变
    EXPECT_EQ(StoredRank(player, kHengGeLieYue), aboveMax);  // 首条的存储重数原样保留
    EXPECT_EQ(StoredRank(player, 999999), 1u);               // 未知技能及等级保留但不生效
    EXPECT_EQ(StoredRank(player, kTieGuZhuHun), 1u);         // 缺的初始被动照常补在末尾
    EXPECT_FALSE(PlayerSkillSystem::HasSkill(player, 999999));
    EXPECT_FALSE(PlayerSkillSystem::HasSkill(player, kLegacySkill));
    EXPECT_FALSE(PlayerSkillSystem::HasSkill(player, kXuanFuLuoYao));
    EXPECT_TRUE(PlayerSkillSystem::HasSkill(player, kHengGeLieYue));
    EXPECT_TRUE(PlayerSkillSystem::HasSkill(player, kPoZhenJingFeng));
    EXPECT_EQ(PlayerSkillSystem::EffectiveRank(player, kHengGeLieYue), hengGe->max_rank());
    EXPECT_EQ(PlayerSkillSystem::EffectiveRank(player, kXuanFuLuoYao), 0u);
    EXPECT_EQ(PlayerSkillSystem::EffectiveRank(player, kLegacySkill), 0u);

    ListSkillsResponse book;
    ASSERT_EQ(PlayerSkillSystem::BuildSkillBook(player, book), kSuccess);
    ASSERT_TRUE(book.has_skill_list());
    std::vector<uint32_t> usable;
    for (const auto& skill : book.skill_list().skill_list()) {
        usable.push_back(skill.skill_table_id());
    }
    EXPECT_EQ(usable, (std::vector<uint32_t>{kPoZhenJingFeng, kHengGeLieYue, kTieGuZhuHun}));
    ASSERT_GT(book.catalog_size(), 0);
    for (const auto& entry : book.catalog()) {
        ASSERT_NE(Row(entry.skill_table_id()), nullptr);
        EXPECT_TRUE(PlayerSkillSystem::IsFreeSkillFor(*Row(entry.skill_table_id()), 1));
    }
    // 旧已学技能仍可用、保留存储重数；新学习目录只展示自由技能。
    EXPECT_EQ(FindEntry(book, kHengGeLieYue), nullptr);
    EXPECT_EQ(book.class_id(), 1u);
    EXPECT_EQ(book.player_level(), 30u);

    // 再加载一次什么都不变(同一实例前后比较)
    const auto settled = tlsEcs.actorRegistry.get<PlayerSkillListComp>(player).SerializeAsString();
    PlayerSkillSystem::InitializeOnLoad(player);
    EXPECT_EQ(settled, tlsEcs.actorRegistry.get<PlayerSkillListComp>(player).SerializeAsString());
}

// 旧占位技能是调试数值(固定伤害 100 × 等级),对任何职业都不生效:有职业技能的 1 号、表里没有的 5 号、0 号都一样。
// 以前没有职业技能的职业会启用它们:改过的客户端建一个没开放的职业,就能拿 1 号技能打人(2026-12-24 修)。
// 存档里已有的条目连同 rank 原样携带
TEST_F(PlayerSkillBookTest, LegacySkillsAreInactiveForEveryClass) {
    for (const uint32_t classId : {0u, 1u, 5u}) {
        SCOPED_TRACE("class_id=" + std::to_string(classId));
        const auto player = NewPlayer(classId, 30, 0);
        Own(player, kLegacySkill, 7);
        PlayerSkillSystem::InitializeOnLoad(player);

        EXPECT_EQ(StoredRank(player, kLegacySkill), 7u);
        EXPECT_EQ(OwnedIds(player).size(), classId == 1 ? 3u : 1u) << "只有 1 号职业补得到两个初始技能";
        EXPECT_EQ(PlayerSkillSystem::CheckSkillUsable(player, kLegacySkill), static_cast<uint32_t>(kInvalidTableId));
        EXPECT_EQ(PlayerSkillSystem::EffectiveRank(player, kLegacySkill), 0u);
        EXPECT_FALSE(PlayerSkillSystem::IsSkillEquipped(player, kLegacySkill));

        ListSkillsResponse book;
        ASSERT_EQ(PlayerSkillSystem::BuildSkillBook(player, book), kSuccess);
        EXPECT_GT(book.catalog_size(), 0);
        for (const auto& skill : book.skill_list().skill_list()) {
            EXPECT_NE(skill.skill_table_id(), kLegacySkill);
        }
        BattlePlayerSnapshot snapshot;
        PlayerSkillSystem::FillBattleSnapshot(player, snapshot);
        EXPECT_FALSE(snapshot.skill_ranks().contains(kLegacySkill));
        for (const auto castable : snapshot.skill_table_ids()) {
            EXPECT_NE(castable, kLegacySkill);
        }
    }

    const auto unopenedClass = NewPlayer(5, 1, 0);
    PlayerSkillSystem::EnsureInitialSkills(unopenedClass);
    EXPECT_TRUE(OwnedIds(unopenedClass).empty()) << "没开放的职业一个技能也不发";
}

TEST_F(PlayerSkillBookTest, UpgradeLearnsSkillAndChargesExactCost) {
    const auto player = NewPlayer(1, 30, 100000);
    const auto response = Upgrade(player, kHengGeLieYue, 0, 1);
    EXPECT_FALSE(response.has_error_message());
    EXPECT_EQ(response.upgraded_count(), 1u);
    EXPECT_EQ(response.stop_tip_id(), 0u);
    EXPECT_EQ(StoredRank(player, kHengGeLieYue), 1u);
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyGold), 100000u - classskill::UpgradeCost(1, 10));

    ASSERT_TRUE(response.has_state());
    EXPECT_EQ(response.state().currency_balance(), CurrencySystem::GetBalance(player, kCurrencyGold));
    EXPECT_EQ(FindEntry(response.state(), kHengGeLieYue), nullptr);
    EXPECT_TRUE(PlayerSkillSystem::HasSkill(player, kHengGeLieYue));
}

// 被动修习后立刻重算属性(本夹具不挂属性组件,重算记 ERROR 跳过),等级照常落下
TEST_F(PlayerSkillBookTest, UpgradingPassiveRaisesRank) {
    const auto player = NewPlayer(1, 30, 100000);
    Own(player, kTieGuZhuHun, 1);
    const auto response = Upgrade(player, kTieGuZhuHun, 1, 1);
    EXPECT_FALSE(response.has_error_message());
    EXPECT_EQ(StoredRank(player, kTieGuZhuHun), 2u);
    EXPECT_EQ(FindEntry(response.state(), kTieGuZhuHun), nullptr);
    EXPECT_GT(PlayerSkillSystem::CollectPassiveBonus(player).defense, 0.0);
}

TEST_F(PlayerSkillBookTest, TenUpgradesStopAtLevelLimitAndReportWhy) {
    const auto player = NewPlayer(1, 13, 100000);  // 1102 解锁 10:13 级上限 = 1 + 3 / 2 = 2
    const auto response = Upgrade(player, kHengGeLieYue, 0, 10);
    EXPECT_FALSE(response.has_error_message());
    EXPECT_EQ(response.upgraded_count(), 2u);
    EXPECT_EQ(response.stop_tip_id(), static_cast<uint32_t>(kSkillLevelNotEnough));
    EXPECT_EQ(StoredRank(player, kHengGeLieYue), 2u);
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyGold),
              100000u - classskill::UpgradeCost(1, 10) - classskill::UpgradeCost(2, 10));
    EXPECT_EQ(FindEntry(response.state(), kHengGeLieYue), nullptr);
}

TEST_F(PlayerSkillBookTest, TenUpgradesStopWhenGoldRunsOut) {
    const uint64_t gold = classskill::UpgradeCost(1, 10) + classskill::UpgradeCost(2, 10) + 50;
    const auto player = NewPlayer(1, 30, gold);
    const auto response = Upgrade(player, kHengGeLieYue, 0, 10);
    EXPECT_FALSE(response.has_error_message());
    EXPECT_EQ(response.upgraded_count(), 2u);
    EXPECT_EQ(response.stop_tip_id(), static_cast<uint32_t>(kSkillGoldNotEnough));
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyGold), 50u);
}

// 整笔拒绝:一分钱不扣、等级不动,回包仍带完整技能书
TEST_F(PlayerSkillBookTest, RejectedRequestsNeverChargeOrChangeRank) {
    const auto player = NewPlayer(1, 30, 100000);
    const struct {
        uint32_t skill;
        uint32_t expected;
        uint32_t count;
        uint32_t tip;
    } cases[] = {
        {kHengGeLieYue, 0, 2, kSkillUpgradeCountInvalid},
        {kHengGeLieYue, 0, 0, kSkillUpgradeCountInvalid},
        {kXuanFuLuoYao, 0, 1, kSkillNotInClass},
        {kLegacySkill, 0, 1, kSkillNotInClass},
        {999999, 0, 1, kInvalidTableId},
        {kHengGeLieYue, 3, 1, kSkillRankChanged},
    };
    for (const auto& item : cases) {
        const auto response = Upgrade(player, item.skill, item.expected, item.count);
        ASSERT_TRUE(response.has_error_message()) << "skill " << item.skill;
        EXPECT_EQ(response.error_message().id(), item.tip) << "skill " << item.skill;
        EXPECT_EQ(response.upgraded_count(), 0u);
        EXPECT_TRUE(response.has_state());
    }
    EXPECT_EQ(StoredRank(player, kHengGeLieYue), 0u);
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyGold), 100000u);
}

// 同一个旧请求重放:第二次 expected_rank 已经对不上,不会再扣一次
TEST_F(PlayerSkillBookTest, ReplayedRequestIsChargedOnlyOnce) {
    const auto player = NewPlayer(1, 30, 100000);
    ASSERT_EQ(Upgrade(player, kHengGeLieYue, 0, 1).upgraded_count(), 1u);
    const auto replay = Upgrade(player, kHengGeLieYue, 0, 1);
    ASSERT_TRUE(replay.has_error_message());
    EXPECT_EQ(replay.error_message().id(), static_cast<uint32_t>(kSkillRankChanged));
    EXPECT_EQ(StoredRank(player, kHengGeLieYue), 1u);
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyGold), 100000u - classskill::UpgradeCost(1, 10));
}

TEST_F(PlayerSkillBookTest, NoGoldOrMaxRankRejectsWithReason) {
    const auto broke = NewPlayer(1, 30, 0);
    auto response = Upgrade(broke, kHengGeLieYue, 0, 1);
    ASSERT_TRUE(response.has_error_message());
    EXPECT_EQ(response.error_message().id(), static_cast<uint32_t>(kSkillGoldNotEnough));

    const auto maxed = NewPlayer(1, 30, 100000);
    Own(maxed, kHengGeLieYue, 10);
    response = Upgrade(maxed, kHengGeLieYue, 10, 1);
    ASSERT_TRUE(response.has_error_message());
    EXPECT_EQ(response.error_message().id(), static_cast<uint32_t>(kSkillMaxRankReached));
    EXPECT_EQ(CurrencySystem::GetBalance(maxed, kCurrencyGold), 100000u);

    const auto young = NewPlayer(1, 9, 100000);  // 1102 要 10 级
    response = Upgrade(young, kHengGeLieYue, 0, 1);
    ASSERT_TRUE(response.has_error_message());
    EXPECT_EQ(response.error_message().id(), static_cast<uint32_t>(kSkillLevelNotEnough));
}

// 战斗在途 / 跨 zone 冻结:持久化数据不写,技能书标出原因
TEST_F(PlayerSkillBookTest, BattleOrFreezeWindowRejectsWithoutCharging) {
    const auto player = NewPlayer(1, 30, 100000);
    tlsEcs.actorRegistry.emplace<InBattleComp>(player);
    auto response = Upgrade(player, kHengGeLieYue, 0, 1);
    ASSERT_TRUE(response.has_error_message());
    EXPECT_EQ(response.error_message().id(), static_cast<uint32_t>(kSkillUpgradeBusy));
    ASSERT_GT(response.state().catalog_size(), 0);
    EXPECT_EQ(response.state().catalog(0).upgrade_block_tip_id(), static_cast<uint32_t>(kSkillUpgradeBusy));
    tlsEcs.actorRegistry.remove<InBattleComp>(player);

    tlsEcs.actorRegistry.emplace<PlayerFrozenComp>(player);
    response = Upgrade(player, kHengGeLieYue, 0, 1);
    ASSERT_TRUE(response.has_error_message());
    EXPECT_EQ(response.error_message().id(), static_cast<uint32_t>(kSkillUpgradeBusy));
    tlsEcs.actorRegistry.remove<PlayerFrozenComp>(player);

    tlsEcs.actorRegistry.emplace<PlayerTravelHandoffComp>(player);
    response = Upgrade(player, kHengGeLieYue, 0, 1);
    ASSERT_TRUE(response.has_error_message());
    EXPECT_EQ(response.error_message().id(), static_cast<uint32_t>(kSkillUpgradeBusy));
    tlsEcs.actorRegistry.remove<PlayerTravelHandoffComp>(player);

    tlsEcs.actorRegistry.emplace<UnregisterPlayer>(player);
    response = Upgrade(player, kHengGeLieYue, 0, 1);
    ASSERT_TRUE(response.has_error_message());
    EXPECT_EQ(response.error_message().id(), static_cast<uint32_t>(kSkillUpgradeBusy));
    tlsEcs.actorRegistry.remove<UnregisterPlayer>(player);

    EXPECT_EQ(StoredRank(player, kHengGeLieYue), 0u);
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyGold), 100000u);
    EXPECT_EQ(Upgrade(player, kHengGeLieYue, 0, 1).upgraded_count(), 1u);  // 窗口过去就能修
}

// 战斗快照:可施放列表只有生效的主动技能,等级表含被动;不生效的条目一律不带
TEST_F(PlayerSkillBookTest, BattleSnapshotCarriesRanksAndCastableIdsOnly) {
    const auto player = NewPlayer(1, 30, 0);
    Own(player, kPoZhenJingFeng, 3);
    Own(player, kTieGuZhuHun, 2);
    Own(player, kLegacySkill, 0);       // 已退役
    Own(player, kXuanFuLuoYao, 1);      // 别的职业
    BattlePlayerSnapshot snapshot;
    PlayerSkillSystem::FillBattleSnapshot(player, snapshot);
    ASSERT_EQ(snapshot.skill_table_ids_size(), 1);
    EXPECT_EQ(snapshot.skill_table_ids(0), kPoZhenJingFeng);
    ASSERT_EQ(snapshot.skill_ranks().size(), 2u);
    EXPECT_EQ(snapshot.skill_ranks().at(kPoZhenJingFeng), 3u);
    EXPECT_EQ(snapshot.skill_ranks().at(kTieGuZhuHun), 2u);
}

// 被动加成按生效等级算:存档 10 重但角色 1 级时只按 1 重给
TEST_F(PlayerSkillBookTest, PassiveBonusUsesEffectiveRank) {
    const auto veteran = NewPlayer(1, 30, 0);
    Own(veteran, kTieGuZhuHun, 10);
    EXPECT_DOUBLE_EQ(PlayerSkillSystem::CollectPassiveBonus(veteran).defense,
                     0.08 * classskill::PassiveRankFactor(10));

    const auto rookie = NewPlayer(1, 1, 0);
    Own(rookie, kTieGuZhuHun, 10);
    EXPECT_DOUBLE_EQ(PlayerSkillSystem::CollectPassiveBonus(rookie).defense, 0.08);

    const auto scout = NewPlayer(4, 1, 0);
    Own(scout, kTingFengShiXi, 1);
    EXPECT_DOUBLE_EQ(PlayerSkillSystem::CollectPassiveBonus(scout).critPercentPoints, 5.0);
    EXPECT_DOUBLE_EQ(PlayerSkillSystem::CollectPassiveBonus(scout).defense, 0.0);
}

// ---------------------------------------------------------------------------
// 混版本:加载与重算不改写持久值(docs/design/mixed-version-persist-field-protection.md §12.1 D5 / D6)
// ---------------------------------------------------------------------------

// 新版本调大 max_rank、玩家修到更高重后回滚 scene:本版本加载不压回存储重数,读路径一律按本版本上限生效。
// 升回新版本后玩家修过的重数还在
TEST_F(PlayerSkillBookTest, RollbackRankAboveTableMaxIsStoredButEffectiveAtMax) {
    const auto* active = Row(kPoZhenJingFeng);
    const auto* passive = Row(kTieGuZhuHun);
    ASSERT_NE(active, nullptr);
    ASSERT_NE(passive, nullptr);
    ASSERT_EQ(classskill::RankLimit(30, active->unlock_level(), active->max_rank()), active->max_rank());
    ASSERT_EQ(classskill::RankLimit(30, passive->unlock_level(), passive->max_rank()), passive->max_rank());
    const uint32_t activeStored = active->max_rank() + 3;
    const uint32_t passiveStored = passive->max_rank() + 7;

    const auto player = NewPlayer(1, 30, 0);
    Own(player, kPoZhenJingFeng, activeStored);
    Own(player, kTieGuZhuHun, passiveStored);

    PlayerSkillSystem::InitializeOnLoad(player);

    EXPECT_EQ(OwnedIds(player), (std::vector<uint32_t>{kPoZhenJingFeng, kTieGuZhuHun}));  // 种子都已学,不补
    EXPECT_EQ(StoredRank(player, kPoZhenJingFeng), activeStored);
    EXPECT_EQ(StoredRank(player, kTieGuZhuHun), passiveStored);
    EXPECT_EQ(PlayerSkillSystem::EffectiveRank(player, kPoZhenJingFeng), active->max_rank());
    EXPECT_EQ(PlayerSkillSystem::EffectiveRank(player, kTieGuZhuHun), passive->max_rank());

    BattlePlayerSnapshot snapshot;
    PlayerSkillSystem::FillBattleSnapshot(player, snapshot);
    ASSERT_EQ(snapshot.skill_ranks().size(), 2u);
    EXPECT_EQ(snapshot.skill_ranks().at(kPoZhenJingFeng), active->max_rank());
    EXPECT_EQ(snapshot.skill_ranks().at(kTieGuZhuHun), passive->max_rank());
    EXPECT_DOUBLE_EQ(PlayerSkillSystem::CollectPassiveBonus(player).defense,
                     passive->passive_percent() * classskill::PassiveRankFactor(passive->max_rank()));
}

// 存储重数高于本版本上限时修习一步不走:回满重、一分钱不扣、存储重数不动(不压回,也不会算 rank + 1 回绕)
TEST_F(PlayerSkillBookTest, UpgradeRefusesRankAboveTableMaxWithoutCharging) {
    const auto* row = Row(kHengGeLieYue);
    ASSERT_NE(row, nullptr);
    const uint32_t aboveMax = row->max_rank() + 5;
    const auto player = NewPlayer(1, 30, 100000);
    Own(player, kHengGeLieYue, aboveMax);

    for (const uint32_t count : {1u, 10u}) {
        const auto response = Upgrade(player, kHengGeLieYue, aboveMax, count);
        ASSERT_TRUE(response.has_error_message()) << "count " << count;
        EXPECT_EQ(response.error_message().id(), static_cast<uint32_t>(kSkillMaxRankReached)) << "count " << count;
        EXPECT_EQ(response.upgraded_count(), 0u);
        ASSERT_TRUE(response.has_state());
        EXPECT_EQ(FindEntry(response.state(), kHengGeLieYue), nullptr);
    }
    EXPECT_EQ(StoredRank(player, kHengGeLieYue), aboveMax);
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyGold), 100000u);
}

// rank 0 的职业技能条目与未学同义(例如新版本把通用技能改成职业技能,条目带着 rank 0 回来):
// 加载不删,读路径都当没学;之后修习原地复用这一条,不会出现两条同 id
TEST_F(PlayerSkillBookTest, RankZeroClassSkillIsUnlearnedButCarried) {
    const auto* row = Row(kHengGeLieYue);
    ASSERT_NE(row, nullptr);
    const auto player = NewPlayer(1, 30, 100000);
    Own(player, kHengGeLieYue, 0)->mutable_unknown_fields()->AddVarint(412346, 9);  // 1102 不是初始种子

    PlayerSkillSystem::InitializeOnLoad(player);

    ASSERT_EQ(OwnedIds(player), (std::vector<uint32_t>{kHengGeLieYue, kPoZhenJingFeng, kTieGuZhuHun}));
    EXPECT_EQ(StoredRank(player, kHengGeLieYue), 0u);
    EXPECT_FALSE(PlayerSkillSystem::HasSkill(player, kHengGeLieYue));
    EXPECT_EQ(PlayerSkillSystem::EffectiveRank(player, kHengGeLieYue), 0u);
    BattlePlayerSnapshot snapshot;
    PlayerSkillSystem::FillBattleSnapshot(player, snapshot);
    EXPECT_EQ(snapshot.skill_ranks().count(kHengGeLieYue), 0u);
    for (const auto castable : snapshot.skill_table_ids()) {
        EXPECT_NE(castable, kHengGeLieYue);
    }

    ListSkillsResponse book;
    ASSERT_EQ(PlayerSkillSystem::BuildSkillBook(player, book), kSuccess);
    for (const auto& skill : book.skill_list().skill_list()) {
        EXPECT_NE(skill.skill_table_id(), kHengGeLieYue) << "未学的条目不进已拥有列表";
    }
    EXPECT_EQ(FindEntry(book, kHengGeLieYue), nullptr);

    const auto response = Upgrade(player, kHengGeLieYue, 0, 1);
    EXPECT_FALSE(response.has_error_message());
    EXPECT_EQ(response.upgraded_count(), 1u);
    EXPECT_EQ(OwnedIds(player), (std::vector<uint32_t>{kHengGeLieYue, kPoZhenJingFeng, kTieGuZhuHun}))
        << "复用 rank 0 的条目,不另加一条";
    EXPECT_EQ(StoredRank(player, kHengGeLieYue), 1u);
    EXPECT_EQ(tlsEcs.actorRegistry.get<PlayerSkillListComp>(player).skill_list(0).unknown_fields().field_count(), 1)
        << "原地改等级,条目上的未知字段还在";
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyGold),
              100000u - classskill::UpgradeCost(1, row->unlock_level()));
}

// rank 0 的本职业初始种子是"未学":加载时原地补 1 重(复用条目,位置与条目上的未知字段不动);再跑一遍不变
TEST_F(PlayerSkillBookTest, RankZeroClassSeedIsRegrantedInPlace) {
    const auto player = NewPlayer(1, 1, 0);
    Own(player, kTieGuZhuHun, 0)->mutable_unknown_fields()->AddVarint(412346, 9);

    PlayerSkillSystem::InitializeOnLoad(player);

    EXPECT_EQ(OwnedIds(player), (std::vector<uint32_t>{kTieGuZhuHun, kPoZhenJingFeng}));
    EXPECT_EQ(StoredRank(player, kTieGuZhuHun), 1u);
    EXPECT_EQ(StoredRank(player, kPoZhenJingFeng), 1u);
    EXPECT_TRUE(PlayerSkillSystem::HasSkill(player, kTieGuZhuHun));
    {
        const auto& list = tlsEcs.actorRegistry.get<PlayerSkillListComp>(player);
        ASSERT_EQ(list.skill_list(0).unknown_fields().field_count(), 1);
        EXPECT_EQ(list.skill_list(0).unknown_fields().field(0).number(), 412346);
    }

    const auto settled = tlsEcs.actorRegistry.get<PlayerSkillListComp>(player).SerializeAsString();
    PlayerSkillSystem::InitializeOnLoad(player);
    PlayerSkillSystem::EnsureInitialSkills(player);
    EXPECT_EQ(settled, tlsEcs.actorRegistry.get<PlayerSkillListComp>(player).SerializeAsString()) << "幂等";
}

// 已拥有列表是显式投影:存档条目上的内部 id 与新版本加的未知字段都不下发,存档条目本身不动
TEST_F(PlayerSkillBookTest, OwnedListIsAnExplicitProjection) {
    constexpr uint64_t kStoredEntryId = (uint64_t{1} << 60) + 851;
    const auto player = NewPlayer(1, 30, 0);
    auto* stored = Own(player, kHengGeLieYue, 3);
    stored->set_id(kStoredEntryId);
    stored->mutable_unknown_fields()->AddVarint(412346, 9);

    ListSkillsResponse book;
    ASSERT_EQ(PlayerSkillSystem::BuildSkillBook(player, book), kSuccess);
    ASSERT_EQ(book.skill_list().skill_list_size(), 1);
    const auto& owned = book.skill_list().skill_list(0);
    EXPECT_EQ(owned.skill_table_id(), kHengGeLieYue);
    EXPECT_EQ(owned.rank(), 3u);
    EXPECT_EQ(owned.id(), 0u);
    EXPECT_EQ(owned.unknown_fields().field_count(), 0);

    const auto& list = tlsEcs.actorRegistry.get<PlayerSkillListComp>(player);
    ASSERT_EQ(list.skill_list_size(), 1);
    EXPECT_EQ(list.skill_list(0).id(), kStoredEntryId);
    EXPECT_EQ(list.skill_list(0).unknown_fields().field_count(), 1);
}

// 存储等级高于本版本 kMaxLevel(新版本调高上限后回滚):技能书按 CappedLevel 报等级、算每重上限,
// LevelComp 的存储值不改写;存储等级 0(新号加载时)按 1 级算
TEST_F(PlayerSkillBookTest, StoredLevelAboveCapReportsCappedPlayerLevel) {
    const uint32_t storedLevel = playerlevel::kMaxLevel + 15;
    const auto veteran = NewPlayer(1, storedLevel, 0);
    ListSkillsResponse book;
    ASSERT_EQ(PlayerSkillSystem::BuildSkillBook(veteran, book), kSuccess);
    EXPECT_EQ(book.player_level(), playerlevel::kMaxLevel);
    ASSERT_GT(book.catalog_size(), 0);
    for (const auto& view : book.catalog()) {
        EXPECT_EQ(view.rank_limit(),
                  classskill::RankLimit(playerlevel::kMaxLevel, view.unlock_level(), view.max_rank()))
            << "skill " << view.skill_table_id();
    }
    EXPECT_EQ(tlsEcs.actorRegistry.get<LevelComp>(veteran).level(), storedLevel);

    const auto fresh = NewPlayer(1, 0, 0);
    ASSERT_EQ(PlayerSkillSystem::BuildSkillBook(fresh, book), kSuccess);
    EXPECT_EQ(book.player_level(), 1u);
    EXPECT_EQ(tlsEcs.actorRegistry.get<LevelComp>(fresh).level(), 0u);
}

// ---------------------------------------------------------------------------
// 缺职业 / 等级组件时 fail-closed(2026-11-05;组件访问规则,player_level_rules.h 文件头)
// 两者都是加载时挂上的持久数据,缺任一项是加载不变量被破坏:读接口按"没有技能 / 没有被动"作答,初始技能不补发,
// 组件也不补建。以前缺等级按 1 级、缺职业按 0 号职业继续算。
// ---------------------------------------------------------------------------

// 缺等级:1 级解锁的本职业技能与被动不再按 1 级生效,新号也不按 1 级补初始技能
TEST_F(PlayerSkillBookTest, MissingLevelComponentLeavesNoUsableSkillsAndGrantsNothing) {
    const auto player = NewPlayer(1, 30, 0);
    Own(player, kPoZhenJingFeng, 3);  // 本职业主动,1 级解锁
    Own(player, kTieGuZhuHun, 2);     // 本职业被动,1 级解锁
    ASSERT_TRUE(PlayerSkillSystem::HasSkill(player, kPoZhenJingFeng)) << "夹具前提:组件齐全时能用";
    ASSERT_GT(PlayerSkillSystem::CollectPassiveBonus(player).defense, 0.0);
    EXPECT_EQ(PlayerSkillSystem::CheckSkillUsable(player, kPoZhenJingFeng), static_cast<uint32_t>(kSuccess));
    EXPECT_EQ(PlayerSkillSystem::CheckSkillUsable(player, kHengGeLieYue), static_cast<uint32_t>(kInvalidTableId))
        << "没学的技能是业务拒绝";
    tlsEcs.actorRegistry.remove<LevelComp>(player);
    const auto listBefore = tlsEcs.actorRegistry.get<PlayerSkillListComp>(player).SerializeAsString();

    EXPECT_EQ(PlayerSkillSystem::CheckSkillUsable(player, kPoZhenJingFeng), static_cast<uint32_t>(kServiceUnavailable))
        << "缺等级是服务端故障,不能答成没有这个技能";
    EXPECT_FALSE(PlayerSkillSystem::HasSkill(player, kPoZhenJingFeng));
    EXPECT_EQ(PlayerSkillSystem::EffectiveRank(player, kPoZhenJingFeng), 0u);
    EXPECT_EQ(PlayerSkillSystem::EffectiveRank(player, kTieGuZhuHun), 0u);
    BattlePlayerSnapshot snapshot;
    PlayerSkillSystem::FillBattleSnapshot(player, snapshot);
    EXPECT_EQ(snapshot.skill_table_ids_size(), 0);
    EXPECT_TRUE(snapshot.skill_ranks().empty());
    EXPECT_DOUBLE_EQ(PlayerSkillSystem::CollectPassiveBonus(player).defense, 0.0);
    ListSkillsResponse book;
    EXPECT_EQ(PlayerSkillSystem::BuildSkillBook(player, book), kServiceUnavailable);
    EXPECT_EQ(listBefore, tlsEcs.actorRegistry.get<PlayerSkillListComp>(player).SerializeAsString());
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<LevelComp>(player)) << "读路径不补建持久组件";

    const auto control = NewPlayer(1, 1, 0);
    PlayerSkillSystem::EnsureInitialSkills(control);
    ASSERT_FALSE(OwnedIds(control).empty()) << "夹具前提:组件齐全时 1 级新号补得到初始技能";
    const auto fresh = NewPlayer(1, 1, 0);
    tlsEcs.actorRegistry.remove<LevelComp>(fresh);
    PlayerSkillSystem::EnsureInitialSkills(fresh);
    PlayerSkillSystem::InitializeOnLoad(fresh);
    EXPECT_TRUE(OwnedIds(fresh).empty()) << "缺等级时一条初始技能也不补";
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<LevelComp>(fresh));
}

// 缺职业:不按 0 号职业继续算 —— 那样本职业技能悄悄失效,回的是"没有这个技能",看不出是加载出了错
TEST_F(PlayerSkillBookTest, MissingClassComponentLeavesNoUsableSkills) {
    const auto player = NewPlayer(1, 10, 0);
    Own(player, kPoZhenJingFeng, 1);
    ASSERT_TRUE(PlayerSkillSystem::HasSkill(player, kPoZhenJingFeng)) << "夹具前提:组件齐全时能用";
    BattlePlayerSnapshot withClass;
    PlayerSkillSystem::FillBattleSnapshot(player, withClass);
    ASSERT_GT(withClass.skill_table_ids_size(), 0) << "夹具前提:能进战斗快照";
    tlsEcs.actorRegistry.remove<PlayerUint32Comp>(player);
    const auto listBefore = tlsEcs.actorRegistry.get<PlayerSkillListComp>(player).SerializeAsString();

    EXPECT_EQ(PlayerSkillSystem::CheckSkillUsable(player, kPoZhenJingFeng), static_cast<uint32_t>(kServiceUnavailable));
    EXPECT_FALSE(PlayerSkillSystem::HasSkill(player, kPoZhenJingFeng));
    BattlePlayerSnapshot snapshot;
    PlayerSkillSystem::FillBattleSnapshot(player, snapshot);
    EXPECT_EQ(snapshot.skill_table_ids_size(), 0);
    EXPECT_TRUE(snapshot.skill_ranks().empty());
    EXPECT_EQ(listBefore, tlsEcs.actorRegistry.get<PlayerSkillListComp>(player).SerializeAsString());
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerUint32Comp>(player)) << "读路径不补建持久组件";
}

// 使用当前正式61项目录运行本组；旧职业目录回归使用它自己的隔离表。
TEST_F(PlayerSkillBookTest, SupportPreviewUsesAuthoritativeLevelCurvePassiveAndModernDuration) {
    const auto* healing = Row(10010); const auto* shield = Row(10040);
    ASSERT_NE(nullptr, healing); ASSERT_NE(nullptr, shield);
    SkillCatalogEntry view; PlayerSkillSystem::FillCatalogEntry(*shield, 1, 60, 10000, 0, false, view);
    EXPECT_EQ(2, view.duration_rounds());
    const auto player = NewPlayer(1, 60, 10000);
    tlsEcs.actorRegistry.emplace<PlayerBagsComp>(player);
    tlsEcs.actorRegistry.emplace<DerivedAttributesComp>(player).set_max_mana(2000);
    Own(player, 10010, 1); Own(player, 12005, 10);
    SupportEffectSummary summary; PlayerSupportEffectSystem::Build(player, summary);
    ASSERT_TRUE(summary.healing().complete()); ASSERT_TRUE(summary.shield().complete());
    EXPECT_DOUBLE_EQ(4000, summary.healing().total_bonus_bps()); // P05 悬壶济世 Buff 120050 ratio 0.4
    EXPECT_DOUBLE_EQ(0, summary.shield().total_bonus_bps());
    int healed = 0, shielded = 0;
    for (const auto& preview : summary.previews()) {
        if (preview.skill_table_id() == 10010) {
            ++healed; EXPECT_TRUE(preview.learned()); EXPECT_DOUBLE_EQ(1200, preview.base_value());
            EXPECT_EQ(1680, preview.reference_value()); EXPECT_EQ(120, preview.mana_cost());
        } else if (preview.skill_table_id() == 10040) {
            ++shielded; EXPECT_FALSE(preview.learned()); EXPECT_EQ(1, preview.reference_rank());
            EXPECT_DOUBLE_EQ(960, preview.base_value()); EXPECT_EQ(960, preview.reference_value());
        }
    }
    EXPECT_EQ(1, healed); EXPECT_EQ(1, shielded);
    ListSkillsResponse book; ASSERT_EQ(kSuccess, PlayerSkillSystem::BuildSkillBook(player, book));
    for (const auto& row : book.catalog()) if (row.skill_table_id() == 10010) {
        ASSERT_TRUE(row.has_support_preview()); EXPECT_EQ(1680, row.support_preview().reference_value());
    }
    Own(player, 10007, 3);
    PlayerSupportEffectSystem::Build(player, summary);
    EXPECT_TRUE(summary.healing().complete()); EXPECT_TRUE(summary.shield().complete());
    EXPECT_DOUBLE_EQ(4000, summary.healing().total_bonus_bps());
    EXPECT_EQ(3u, StoredRank(player, 10007));
    Own(player, 999999999, 1);
    PlayerSupportEffectSystem::Build(player, summary);
    EXPECT_FALSE(summary.healing().complete()) << "未知已学技能不可冒充完整零贡献";
    EXPECT_FALSE(summary.shield().complete());
    tlsEcs.actorRegistry.remove<PlayerBagsComp>(player);
    PlayerSupportEffectSystem::Build(player, summary);
    EXPECT_FALSE(summary.healing().complete());
}

TEST_F(PlayerSkillBookTest, SkillLoadoutEnforcesSlotLimitsExclusiveGroupAndSyncsSnapshot) {
    const auto player = NewPlayer(1, 60, 100000);
    Own(player, 10002, 1); // 主动技
    Own(player, 12001, 1); // P01 +12% 物攻
    Own(player, 12002, 1); // P02 +12% 法攻
    Own(player, 12003, 1); // P03 +12% 防御
    Own(player, 12004, 1); // P04 +15% 气血
    Own(player, 12101, 1); // E03 灵法专修 (exclusive_group=1)
    Own(player, 12102, 1); // E04 兵锋专修 (exclusive_group=1)
    Own(player, 13101, 1); // E05 截灵追击
    Own(player, 14101, 1); // E07 连击破绽

    ListSkillsResponse initialBook;
    ASSERT_EQ(kSuccess, PlayerSkillSystem::BuildSkillBook(player, initialBook));
    ASSERT_TRUE(initialBook.has_loadout());
    EXPECT_FALSE(initialBook.loadout().custom_enabled());
    EXPECT_EQ(initialBook.loadout().schemes_size(), 2);
    EXPECT_EQ(initialBook.loadout().free_schemes(), 2u);
    EXPECT_EQ(initialBook.loadout().unlocked_schemes(), 2u);
    EXPECT_EQ(initialBook.loadout().max_schemes(), 7u);

    // 1. 超过 3 个被动槽位被拒绝。
    SaveSkillLoadoutRequest tooMany;
    tooMany.set_scheme_id(1);
    tooMany.set_role_tag(1);
    tooMany.add_passive_skill_ids(12001);
    tooMany.add_passive_skill_ids(12002);
    tooMany.add_passive_skill_ids(12003);
    tooMany.add_passive_skill_ids(12004);
    tooMany.set_state_version(initialBook.loadout().state_version());
    tooMany.set_request_id("loadout-too-many-0001");
    SaveSkillLoadoutResponse resp;
    PlayerSkillSystem::SaveLoadout(player, tooMany, resp);
    EXPECT_EQ(resp.error_message().id(), kSkillLoadoutSlotLimitReached);

    // 2. E03 + E04 互斥组冲突被拒绝。
    SaveSkillLoadoutRequest conflict;
    conflict.set_scheme_id(1);
    conflict.set_role_tag(1);
    conflict.add_passive_skill_ids(12101);
    conflict.add_passive_skill_ids(12102);
    conflict.set_state_version(initialBook.loadout().state_version());
    conflict.set_request_id("loadout-conflict-0001");
    PlayerSkillSystem::SaveLoadout(player, conflict, resp);
    EXPECT_EQ(resp.error_message().id(), kSkillLoadoutConflict);

    // 3. 保存合法方案 1（P01 + P03 + E03 / E05 / E07），仅已装配被动进入属性与战斗快照。
    SaveSkillLoadoutRequest valid;
    valid.set_scheme_id(1);
    valid.set_role_tag(1);
    valid.add_passive_skill_ids(12001);
    valid.add_passive_skill_ids(12003);
    valid.add_passive_skill_ids(12101);
    valid.add_pursuit_skill_ids(13101);
    valid.add_opening_skill_ids(14101);
    valid.set_state_version(initialBook.loadout().state_version());
    valid.set_request_id("loadout-valid-scheme1-0001");
    PlayerSkillSystem::SaveLoadout(player, valid, resp);
    ASSERT_FALSE(resp.has_error_message());
    EXPECT_TRUE(resp.state().loadout().custom_enabled());
    EXPECT_EQ(resp.state().loadout().active_scheme_id(), 1u);

    const auto passive = PlayerSkillSystem::CollectPassiveBonus(player);
    EXPECT_GT(passive.physicalAttack, 0.0);
    EXPECT_DOUBLE_EQ(passive.magicAttack, 0.0); // P02 未装配，不生效
    EXPECT_GT(passive.defense, 0.0);

    BattlePlayerSnapshot snap;
    PlayerSkillSystem::FillBattleSnapshot(player, snap);
    EXPECT_TRUE(snap.skill_ranks().contains(10002));  // 主动技全量保留
    EXPECT_TRUE(snap.skill_ranks().contains(12001));  // 已装配被动
    EXPECT_FALSE(snap.skill_ranks().contains(12002)); // 未装配被动不入战
    EXPECT_TRUE(snap.skill_ranks().contains(13101));  // 已装配追击
    EXPECT_TRUE(snap.skill_ranks().contains(14101));  // 已装配开场

    // 4. 切换至空白方案 2 后被动加成归零，且同 request_id 重放幂等。
    SwitchSkillLoadoutRequest sw;
    sw.set_scheme_id(2);
    sw.set_state_version(resp.state().loadout().state_version());
    sw.set_request_id("loadout-switch-scheme2-0001");
    SwitchSkillLoadoutResponse swResp;
    PlayerSkillSystem::SwitchLoadout(player, sw, swResp);
    ASSERT_FALSE(swResp.has_error_message());
    EXPECT_EQ(swResp.state().loadout().active_scheme_id(), 2u);
    EXPECT_DOUBLE_EQ(PlayerSkillSystem::CollectPassiveBonus(player).physicalAttack, 0.0);

    SwitchSkillLoadoutResponse swReplay;
    PlayerSkillSystem::SwitchLoadout(player, sw, swReplay);
    ASSERT_FALSE(swReplay.has_error_message());
    EXPECT_TRUE(swReplay.replayed());
}

TEST_F(PlayerSkillBookTest, LightCardExpandsLoadoutSchemesFromTwoToFourAndPreservesSavedSchemesOnExpiry)
{
    const auto player = NewPlayer(1, 80, 100000);
    Own(player, 12001, 1);
    Own(player, 12003, 1);
    auto& u64 = tlsEcs.actorRegistry.emplace_or_replace<PlayerUint64Comp>(player);
    u64.set_afk_pass_expires_at(0);

    // 1. 未开通轻享卡且未租用：仅解锁 2 套永久免费，保存方案 3/4 被拒绝。
    ListSkillsResponse book;
    ASSERT_EQ(kSuccess, PlayerSkillSystem::BuildSkillBook(player, book));
    EXPECT_EQ(book.loadout().free_schemes(), 2u);
    EXPECT_EQ(book.loadout().light_card_bonus_schemes(), 0u);
    EXPECT_EQ(book.loadout().unlocked_schemes(), 2u);
    EXPECT_EQ(book.loadout().max_schemes(), 7u);
    EXPECT_EQ(book.loadout().schemes_size(), 2);

    SaveSkillLoadoutRequest save4;
    save4.set_scheme_id(4);
    save4.set_role_tag(1);
    save4.add_passive_skill_ids(12001);
    save4.set_state_version(book.loadout().state_version());
    save4.set_request_id("loadout-lightcard-save4-0001");
    SaveSkillLoadoutResponse saveResp;
    PlayerSkillSystem::SaveLoadout(player, save4, saveResp);
    EXPECT_EQ(saveResp.error_message().id(), kSkillLoadoutSchemeInvalid);

    // 2. 开通轻享卡：额外 +2 套解锁至 4 套，可保存并激活方案 4。
    u64.set_afk_pass_expires_at(TimeSystem::NowSecondsUTC() + 3600);
    ASSERT_EQ(kSuccess, PlayerSkillSystem::BuildSkillBook(player, book));
    EXPECT_EQ(book.loadout().light_card_bonus_schemes(), 2u);
    EXPECT_EQ(book.loadout().unlocked_schemes(), 4u);
    EXPECT_EQ(book.loadout().schemes_size(), 4);

    save4.set_state_version(book.loadout().state_version());
    save4.set_request_id("loadout-lightcard-save4-0002");
    PlayerSkillSystem::SaveLoadout(player, save4, saveResp);
    ASSERT_FALSE(saveResp.has_error_message());
    EXPECT_EQ(saveResp.state().loadout().active_scheme_id(), 4u);
    EXPECT_GT(PlayerSkillSystem::CollectPassiveBonus(player).physicalAttack, 0.0);

    // 3. 轻享卡到期：回退为 2 套解锁，但已存方案 4 完整保留不丢失；可切回 1..2，切回 4 需续卡或租用。
    u64.set_afk_pass_expires_at(1);
    ASSERT_EQ(kSuccess, PlayerSkillSystem::BuildSkillBook(player, book));
    EXPECT_EQ(book.loadout().unlocked_schemes(), 2u);
    EXPECT_EQ(book.loadout().schemes_size(), 3); // 1,2 + 保留的已存方案 4

    SwitchSkillLoadoutRequest sw1;
    sw1.set_scheme_id(1);
    sw1.set_state_version(book.loadout().state_version());
    sw1.set_request_id("loadout-lightcard-sw1-0001");
    SwitchSkillLoadoutResponse swResp;
    PlayerSkillSystem::SwitchLoadout(player, sw1, swResp);
    ASSERT_FALSE(swResp.has_error_message());
    EXPECT_EQ(swResp.state().loadout().active_scheme_id(), 1u);

    SwitchSkillLoadoutRequest sw4;
    sw4.set_scheme_id(4);
    sw4.set_state_version(swResp.state().loadout().state_version());
    sw4.set_request_id("loadout-lightcard-sw4-0001");
    PlayerSkillSystem::SwitchLoadout(player, sw4, swResp);
    EXPECT_EQ(swResp.error_message().id(), kSkillLoadoutSchemeInvalid);
}

TEST_F(PlayerSkillBookTest, RentLoadoutSlotsCoversNewRentProrateExpandRenewCapAntiOverbuyAndIdempotency)
{
    const auto player = NewPlayer(1, 80, 100000);
    tlsEcs.actorRegistry.emplace<ClientRequestLedgerComp>(player);
    auto& u64 = tlsEcs.actorRegistry.emplace_or_replace<PlayerUint64Comp>(player);
    u64.set_afk_pass_expires_at(0);
    // 充 5000 绑定灵石与 100 真实灵石：验证严格禁止混扣绑定灵石。
    ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyBindDiamond, 5000));
    ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyDiamond, 100));

    constexpr uint64_t kNow = 1'800'000'000ULL;
    constexpr uint64_t kTenYearsSec = 10ULL * 365ULL * 86400ULL;

    // 1. 仅真实灵石可支付：永久买断 5 套需 300 灵石，虽有 5000 绑灵仍被拒。
    RentSkillLoadoutSlotsRequest req;
    req.set_client_request_id(90001);
    req.set_target_rented_slots(5);
    req.set_add_periods(0);
    req.set_expected_cost_diamond(300);
    RentSkillLoadoutSlotsResponse resp;
    PlayerSkillSystem::RentLoadoutSlotsAt(player, req, kNow, resp);
    EXPECT_EQ(resp.error_message().id(), kSkillLoadoutRentDiamondNotEnough);
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyDiamond), 100u);
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyBindDiamond), 5000u);

    // 2. 错误报价拦截（kSkillLoadoutRentPriceChanged）。
    req.set_client_request_id(90002);
    req.set_target_rented_slots(1);
    req.set_add_periods(0);
    req.set_expected_cost_diamond(59);
    PlayerSkillSystem::RentLoadoutSlotsAt(player, req, kNow, resp);
    EXPECT_EQ(resp.error_message().id(), kSkillLoadoutRentPriceChanged);

    // 3. 永久买断第 1 套额外席位 = 60 真实灵石（expires=0 永不过期）；同键重放幂等不二扣，同键换参拒绝。
    req.set_client_request_id(90003);
    req.set_target_rented_slots(1);
    req.set_add_periods(0);
    req.set_expected_cost_diamond(60);
    PlayerSkillSystem::RentLoadoutSlotsAt(player, req, kNow, resp);
    ASSERT_FALSE(resp.has_error_message());
    EXPECT_FALSE(resp.replayed());
    EXPECT_EQ(resp.rented_extra_slots(), 1u);
    EXPECT_EQ(resp.rent_expires_at_sec(), 0u);
    EXPECT_EQ(resp.spent_diamond(), 60u);
    EXPECT_EQ(resp.state().loadout().unlocked_schemes(), 3u);
    EXPECT_EQ(resp.state().loadout().rent_unit_price_diamond(), 60u);
    EXPECT_EQ(resp.state().loadout().rent_period_days(), 0u);
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyDiamond), 40u);

    RentSkillLoadoutSlotsResponse replay;
    PlayerSkillSystem::RentLoadoutSlotsAt(player, req, kNow + 10, replay);
    ASSERT_FALSE(replay.has_error_message());
    EXPECT_TRUE(replay.replayed());
    EXPECT_EQ(replay.spent_diamond(), 60u);
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyDiamond), 40u);

    req.set_target_rented_slots(2);
    req.set_expected_cost_diamond(120);
    PlayerSkillSystem::RentLoadoutSlotsAt(player, req, kNow + 10, replay);
    EXPECT_EQ(replay.error_message().id(), kInvalidParameter);

    // 4. 补差永久扩容 1 → 3 套：仅收新增 2 套差额 2×60 = 120 灵石，且十年后仍永久有效不锁槽。
    ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyDiamond, 1000));
    req.set_client_request_id(90004);
    req.set_target_rented_slots(3);
    req.set_add_periods(0);
    req.set_expected_cost_diamond(120);
    PlayerSkillSystem::RentLoadoutSlotsAt(player, req, kNow + 100, resp);
    ASSERT_FALSE(resp.has_error_message());
    EXPECT_EQ(resp.rented_extra_slots(), 3u);
    EXPECT_EQ(resp.rent_expires_at_sec(), 0u);
    EXPECT_EQ(resp.spent_diamond(), 120u);
    EXPECT_EQ(resp.state().loadout().unlocked_schemes(), 5u);
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyDiamond), 920u);

    ListSkillsResponse decadeLater;
    ASSERT_EQ(kSuccess, PlayerSkillSystem::BuildSkillBookAt(player, kNow + kTenYearsSec, decadeLater));
    EXPECT_EQ(decadeLater.loadout().rented_extra_slots(), 3u);
    EXPECT_EQ(decadeLater.loadout().unlocked_schemes(), 5u);

    // 5. 禁止缩减或重复购买相同套数（3 → 2 拒回 SlotsInvalid）。
    req.set_client_request_id(90005);
    req.set_target_rented_slots(2);
    req.set_add_periods(0);
    req.set_expected_cost_diamond(60);
    PlayerSkillSystem::RentLoadoutSlotsAt(player, req, kNow + 200, resp);
    EXPECT_EQ(resp.error_message().id(), kSkillLoadoutRentSlotsInvalid);

    // 6. 永久买断拒绝 add_periods > 1（StackLimit）。
    req.set_client_request_id(90006);
    req.set_target_rented_slots(4);
    req.set_add_periods(2);
    req.set_expected_cost_diamond(60);
    PlayerSkillSystem::RentLoadoutSlotsAt(player, req, kNow + 200, resp);
    EXPECT_EQ(resp.error_message().id(), kSkillLoadoutRentStackLimit);

    // 7. 轻享卡生效期防溢买拦截：2免费 + 2轻享卡 + 3永久 = 7 套封顶，再买第 4 套被拒。
    u64.set_afk_pass_expires_at(kNow + 30ULL * 86400ULL);
    req.set_client_request_id(90008);
    req.set_target_rented_slots(4);
    req.set_add_periods(0);
    req.set_expected_cost_diamond(60);
    PlayerSkillSystem::RentLoadoutSlotsAt(player, req, kNow + 200, resp);
    EXPECT_EQ(resp.error_message().id(), kSkillLoadoutRentSlotsInvalid);

    ListSkillsResponse bookAtCap;
    ASSERT_EQ(kSuccess, PlayerSkillSystem::BuildSkillBookAt(player, kNow + 200, bookAtCap));
    EXPECT_EQ(bookAtCap.loadout().unlocked_schemes(), 7u);
    EXPECT_EQ(bookAtCap.loadout().rented_extra_slots(), 3u);
    EXPECT_EQ(bookAtCap.loadout().light_card_bonus_schemes(), 2u);

    // 8. 价目缺行 = 席位当前不卖:报价发 0,客户端跟着报 0 也不能白送。
    u64.set_afk_pass_expires_at(0);
    utility_expand_samples::InstallNothingForSale();
    req.set_client_request_id(90009);
    req.set_expected_cost_diamond(0);
    PlayerSkillSystem::RentLoadoutSlotsAt(player, req, kNow + 200, resp);
    EXPECT_EQ(resp.error_message().id(), kInvalidParameter);
    EXPECT_EQ(resp.state().loadout().rent_unit_price_diamond(), 0u);
    EXPECT_EQ(resp.state().loadout().rented_extra_slots(), 3u);
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyDiamond), 920u);
}

TEST_F(PlayerSkillBookTest, UnifiedLoadoutSaveAndSwitchBindsAttributesNameValidationAndResetConfirmation)
{
    AttributePoolTableManager::Instance().Load();
    AttributeDimensionTableManager::Instance().Load();
    AttributeRuleTableManager::Instance().Load();
    AttributeAllocRatioTableManager::Instance().Load();

    const auto player = NewPlayer(1, 60, 100000);
    tlsEcs.actorRegistry.emplace<PlayerBagsComp>(player);
    tlsEcs.actorRegistry.emplace<BaseAttributesComp>(player);
    tlsEcs.actorRegistry.emplace<PlayerAttributeComp>(player);
    PlayerAttributeSystem::InitializeOnLoad(player);
    Own(player, 12001, 1);
    Own(player, 12003, 1);

    ListSkillsResponse initial;
    ASSERT_EQ(kSuccess, PlayerSkillSystem::BuildSkillBook(player, initial));
    ASSERT_GE(initial.loadout().schemes_size(), 2);
    const uint32_t totalPts = initial.loadout().schemes(0).attribute_total_points();
    ASSERT_GT(totalPts, 40u);

    // 1. 敏感词与尖括号方案名拒绝（kSkillLoadoutNameInvalid），不改状态。
    SaveSkillLoadoutRequest badName;
    badName.set_scheme_id(1);
    badName.set_name("官方测试");
    badName.set_role_tag(1);
    badName.set_state_version(initial.loadout().state_version());
    badName.set_request_id("loadout-badname-00001");
    SaveSkillLoadoutResponse resp;
    PlayerSkillSystem::SaveLoadout(player, badName, resp);
    EXPECT_EQ(resp.error_message().id(), kSkillLoadoutNameInvalid);

    badName.set_name("<color=red>A</color>");
    badName.set_request_id("loadout-badname-00002");
    PlayerSkillSystem::SaveLoadout(player, badName, resp);
    EXPECT_EQ(resp.error_message().id(), kSkillLoadoutNameInvalid);

    badName.set_name("@@i18n:202001");
    badName.set_request_id("loadout-badname-00003");
    PlayerSkillSystem::SaveLoadout(player, badName, resp);
    EXPECT_EQ(resp.error_message().id(), kSkillLoadoutNameInvalid);

    // 未注入内容安全过滤器时 fail-closed 拒绝并返回 kServiceUnavailable。
    schemename::SetNameFilter({});
    badName.set_name("合法方案名");
    badName.set_request_id("loadout-nofilter-0001");
    PlayerSkillSystem::SaveLoadout(player, badName, resp);
    EXPECT_EQ(resp.error_message().id(), kServiceUnavailable);
    schemename::SetNameFilter([](std::string_view name) {
        return name.find("官方") == std::string_view::npos;
    });

    // 2. 合法一体化保存方案 1（含自定义名、生存 tag=4、被动 12001 与 4力1体 四维加点）。
    SaveSkillLoadoutRequest save1;
    save1.set_scheme_id(1);
    save1.set_name("日常速刷");
    save1.set_role_tag(4);
    save1.add_passive_skill_ids(12001);
    save1.set_state_version(initial.loadout().state_version());
    save1.set_request_id("loadout-unified-s1-0001");
    save1.set_update_attribute_allocation(true);
    (*save1.mutable_attribute_allocated())[101] = 10;
    (*save1.mutable_attribute_allocated())[103] = 30;
    PlayerSkillSystem::SaveLoadout(player, save1, resp);
    ASSERT_FALSE(resp.has_error_message());
    EXPECT_EQ(resp.state().loadout().schemes(0).name(), "日常速刷");
    EXPECT_EQ(resp.state().loadout().schemes(0).role_tag(), 4u);
    EXPECT_EQ(resp.state().loadout().schemes(0).attribute_allocated().at(101), 10u);
    EXPECT_EQ(resp.state().loadout().schemes(0).attribute_allocated().at(103), 30u);
    EXPECT_EQ(resp.state().loadout().schemes(0).attribute_remaining(), totalPts - 40u);
    EXPECT_EQ(resp.state().loadout().active_attribute_scheme_id(), 1u);

    // 3. 降低已存属性点但不确认洗点 → 拒回 kSkillLoadoutAttributeResetRequired，余额与加点不变。
    const uint64_t goldBefore = CurrencySystem::GetBalance(player, kCurrencyGold);
    SaveSkillLoadoutRequest lowerNoReset;
    lowerNoReset.set_scheme_id(1);
    lowerNoReset.set_role_tag(1);
    lowerNoReset.add_passive_skill_ids(12001);
    lowerNoReset.set_state_version(resp.state().loadout().state_version());
    lowerNoReset.set_request_id("loadout-lower-noreset-01");
    lowerNoReset.set_update_attribute_allocation(true);
    (*lowerNoReset.mutable_attribute_allocated())[101] = 20;
    (*lowerNoReset.mutable_attribute_allocated())[103] = 20; // 从 30 降至 20
    lowerNoReset.set_reset_attribute_if_needed(false);
    PlayerSkillSystem::SaveLoadout(player, lowerNoReset, resp);
    EXPECT_EQ(resp.error_message().id(), kSkillLoadoutAttributeResetRequired);
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyGold), goldBefore);

    // 4. 确认洗点后保存成功并按表扣洗点银两。
    lowerNoReset.set_request_id("loadout-lower-confirm-01");
    lowerNoReset.set_reset_attribute_if_needed(true);
    PlayerSkillSystem::SaveLoadout(player, lowerNoReset, resp);
    ASSERT_FALSE(resp.has_error_message());
    EXPECT_EQ(resp.state().loadout().schemes(0).attribute_allocated().at(101), 20u);
    EXPECT_EQ(resp.state().loadout().schemes(0).attribute_allocated().at(103), 20u);
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyGold),
              goldBefore - resp.state().loadout().attribute_reset_cost_gold());

    // 5. 一体化保存方案 2（免费自动补建第 2 套属性方案 + 联动切换），并验证方案 1 与方案 2 加点独立隔离。
    SaveSkillLoadoutRequest save2;
    save2.set_scheme_id(2);
    save2.set_name("全敏先手");
    save2.set_role_tag(2);
    save2.add_passive_skill_ids(12003);
    save2.set_state_version(resp.state().loadout().state_version());
    save2.set_request_id("loadout-unified-s2-0001");
    save2.set_update_attribute_allocation(true);
    (*save2.mutable_attribute_allocated())[104] = 40;
    PlayerSkillSystem::SaveLoadout(player, save2, resp);
    ASSERT_FALSE(resp.has_error_message());
    EXPECT_EQ(resp.state().loadout().active_scheme_id(), 2u);
    EXPECT_EQ(resp.state().loadout().active_attribute_scheme_id(), 2u);
    EXPECT_EQ(resp.state().loadout().schemes(1).name(), "全敏先手");
    EXPECT_EQ(resp.state().loadout().schemes(1).attribute_allocated().at(104), 40u);
    EXPECT_EQ(resp.state().loadout().schemes(0).attribute_allocated().at(101), 20u);

    // 6. 刚切换完属性方案立即切回方案 1：战法切换成功，属性处于 60 秒冷却返回明确提示（不报错）。
    SwitchSkillLoadoutRequest sw1;
    sw1.set_scheme_id(1);
    sw1.set_state_version(resp.state().loadout().state_version());
    sw1.set_request_id("loadout-switch-cd-0001");
    SwitchSkillLoadoutResponse swResp;
    PlayerSkillSystem::SwitchLoadout(player, sw1, swResp);
    ASSERT_FALSE(swResp.has_error_message());
    EXPECT_EQ(swResp.state().loadout().active_scheme_id(), 1u);
    EXPECT_FALSE(swResp.attribute_sync_notice().empty());
    EXPECT_EQ(swResp.state().loadout().active_attribute_scheme_id(), 2u);
}

TEST_F(PlayerSkillBookTest, MaxLevel85AutomaticallyGrantsThirdFreeSchemeAndTightensRentAntiOverbuyCap)
{
    const auto player = NewPlayer(1, 84, 100000);
    tlsEcs.actorRegistry.emplace<ClientRequestLedgerComp>(player);
    auto& u64 = tlsEcs.actorRegistry.emplace_or_replace<PlayerUint64Comp>(player);
    u64.set_afk_pass_expires_at(0);
    Own(player, 12001, 1);
    ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyDiamond, 500));

    constexpr uint64_t kNow = 1'800'000'000ULL;
    constexpr uint64_t kMonthSec = 30ULL * 86400ULL;

    // 1. 84 级零氪：免费 2 套，保存第 3 套被拒。
    ListSkillsResponse book;
    ASSERT_EQ(kSuccess, PlayerSkillSystem::BuildSkillBookAt(player, kNow, book));
    EXPECT_EQ(book.loadout().free_schemes(), 2u);
    EXPECT_EQ(book.loadout().unlocked_schemes(), 2u);

    SaveSkillLoadoutRequest save3;
    save3.set_scheme_id(3);
    save3.set_name("零氪三号");
    save3.set_role_tag(2);
    save3.add_passive_skill_ids(12001);
    save3.set_state_version(book.loadout().state_version());
    save3.set_request_id("loadout-lv84-save3-0001");
    SaveSkillLoadoutResponse saveResp;
    PlayerSkillSystem::SaveLoadout(player, save3, saveResp);
    EXPECT_EQ(saveResp.error_message().id(), kSkillLoadoutSchemeInvalid);

    // 2. 升至 85 级满级：0 氪自动永久解锁第 3 套免费槽（免费 3 套），保存方案 3 成功。
    tlsEcs.actorRegistry.get<LevelComp>(player).set_level(85);
    ASSERT_EQ(kSuccess, PlayerSkillSystem::BuildSkillBookAt(player, kNow, book));
    EXPECT_EQ(book.loadout().free_schemes(), 3u);
    EXPECT_EQ(book.loadout().unlocked_schemes(), 3u);
    EXPECT_EQ(book.loadout().schemes_size(), 3);

    save3.set_state_version(book.loadout().state_version());
    save3.set_request_id("loadout-lv85-save3-0002");
    PlayerSkillSystem::SaveLoadout(player, save3, saveResp);
    ASSERT_FALSE(saveResp.has_error_message());
    EXPECT_EQ(saveResp.state().loadout().active_scheme_id(), 3u);

    // 3. 85 级无轻享卡防溢买：最多买断 4 套（3+4=7），买断 5 套被拒。
    RentSkillLoadoutSlotsRequest rentReq;
    rentReq.set_client_request_id(91001);
    rentReq.set_target_rented_slots(5);
    rentReq.set_add_periods(0);
    rentReq.set_expected_cost_diamond(300);
    RentSkillLoadoutSlotsResponse rentResp;
    PlayerSkillSystem::RentLoadoutSlotsAt(player, rentReq, kNow, rentResp);
    EXPECT_EQ(rentResp.error_message().id(), kSkillLoadoutRentSlotsInvalid);

    // 4. 84 级轻享卡期间永久买断 3 套（2+2+3=7，180 灵石）；升至 85 级后仍永久保留 3 套（总 7 封顶）且防重复超买。
    tlsEcs.actorRegistry.get<LevelComp>(player).set_level(84);
    u64.set_afk_pass_expires_at(kNow + kMonthSec * 10);
    rentReq.set_client_request_id(91002);
    rentReq.set_target_rented_slots(3);
    rentReq.set_add_periods(0);
    rentReq.set_expected_cost_diamond(180);
    PlayerSkillSystem::RentLoadoutSlotsAt(player, rentReq, kNow, rentResp);
    ASSERT_FALSE(rentResp.has_error_message());
    EXPECT_EQ(rentResp.state().loadout().unlocked_schemes(), 7u);

    tlsEcs.actorRegistry.get<LevelComp>(player).set_level(85);
    rentReq.set_client_request_id(91003);
    rentReq.set_target_rented_slots(3);
    rentReq.set_add_periods(0);
    rentReq.set_expected_cost_diamond(180);
    PlayerSkillSystem::RentLoadoutSlotsAt(player, rentReq, kNow + 100, rentResp);
    EXPECT_EQ(rentResp.error_message().id(), kSkillLoadoutRentSlotsInvalid);

    // 轻享卡到期后：3 免费 + 3 永久 = 6 套永不锁槽，仅可再买断第 4 套（差额 60 灵石）补齐 7 套！
    u64.set_afk_pass_expires_at(0);
    rentReq.set_client_request_id(91004);
    rentReq.set_target_rented_slots(4);
    rentReq.set_add_periods(0);
    rentReq.set_expected_cost_diamond(60);
    PlayerSkillSystem::RentLoadoutSlotsAt(player, rentReq, kNow + 100, rentResp);
    ASSERT_FALSE(rentResp.has_error_message());
    EXPECT_EQ(rentResp.rented_extra_slots(), 4u);
    EXPECT_EQ(rentResp.rent_expires_at_sec(), 0u);
    EXPECT_EQ(rentResp.spent_diamond(), 60u);
    EXPECT_EQ(rentResp.state().loadout().free_schemes(), 3u);
    EXPECT_EQ(rentResp.state().loadout().unlocked_schemes(), 7u);
}
