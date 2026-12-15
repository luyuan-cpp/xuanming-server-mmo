#include <gtest/gtest.h>

#include <algorithm>
#include <filesystem>
#include <fstream>
#include <string>
#include <system_error>
#include <vector>
#ifdef _WIN32
#include <process.h>
#else
#include <unistd.h>
#endif

#include "../test_config_helper.h"
#include "constants/turn_battle_constants.h"
#include "data/table_battle_data_provider.h"
#include "system/class_skill_rules.h"
#include "table/code/buff_table.h"
#include "table/code/class_table.h"
#include "table/code/skill_table.h"
#include "table/code/dungeon_table.h"
#include "table/code/monster_table.h"
#include "table/code/item_table.h"

// TableBattleDataProvider 对「真实导出表」(generated/tables/*.pb)的契约测试,
// 设计文档 §15(PVE 数据化)。2026-09-02「开局秒杀」事故的根因就是 Monster 表只有 id 列、
// Class 表没有 init_* 列 —— 引擎侧回退常量把空表掩盖过去了,只有对真表断言才拦得住。
// 覆盖:副本怪物组 → 怪物属性/奖励齐备 → 组内引用完整性 → 职业初始属性 → 各职业初值一致。
//
// 需要能定位 bin/etc 配置(TableDataDirectory 相对 bin 解析)。从仓库根目录、bin 目录
// 或 build/cpp/tests 下运行都能找到:逐级往上找含 bin/etc/base_deploy_config.yaml 的目录。
// **找不到就判红,不跳过** —— 这组用例的全部价值就是「真的读了真表」,
// 静默 SKIP 会让空表事故照样放行,而退出码仍是 0(仓库其余 6 个测试工程同样是找不到配置即失败)。

namespace {

// 逐级上溯定位运行时目录并 chdir 进去;成功后 cwd 下有 etc/base_deploy_config.yaml。
bool ChdirToRuntimeDir() {
    namespace fs = std::filesystem;
    std::error_code ec;
    auto dir = fs::current_path(ec);
    if (ec) {
        return false;
    }
    for (int depth = 0; depth < 8; ++depth) {
        if (fs::exists(dir / "etc" / "base_deploy_config.yaml")) {
            fs::current_path(dir, ec);
            return !ec;
        }
        if (fs::exists(dir / "bin" / "etc" / "base_deploy_config.yaml")) {
            fs::current_path(dir / "bin", ec);
            return !ec;
        }
        if (!dir.has_parent_path() || dir.parent_path() == dir) {
            break;
        }
        dir = dir.parent_path();
    }
    return false;
}

class TableBattleDataProviderTest : public ::testing::Test {
protected:
    static void SetUpTestSuite() {
        std::error_code ec;
        originalDir = std::filesystem::current_path(ec);
        if (!ChdirToRuntimeDir()) {
            return;
        }
        // 配置定位复用各测试工程共用的 helper(cwd 已是运行时目录,不需要 argv)
        tablesLoaded = test_config::FindAndLoadTestConfig(0, nullptr);
        if (!tablesLoaded) {
            return;
        }
        ClassTableManager::Instance().Load();
        DungeonTableManager::Instance().Load();
        MonsterTableManager::Instance().Load();
        SkillTableManager::Instance().Load();
        BuffTableManager::Instance().Load();
        ItemTableManager::Instance().Load();
    }

    static void TearDownTestSuite() {
        // cwd 是进程级状态,别把后续测试带跑偏
        std::error_code ec;
        std::filesystem::current_path(originalDir, ec);
    }

    void SetUp() override {
        // 不用 GTEST_SKIP:跳过 = 绿色但没跑,正是这组用例要防的事故形态。
        // 注意断言放在 SetUp 而非 SetUpTestSuite:同一 exe 里另外几十个用例不依赖配表,
        // 在 main() 里硬失败会误杀它们,fixture 内失败只影响这三条。
        ASSERT_TRUE(tablesLoaded)
            << "未能定位运行时目录(需要 etc/base_deploy_config.yaml 与 etc/game_config.yaml 同时存在)。"
               "真实配表契约测试必须真跑 —— 静默跳过会让 Monster 表退回只有 id 列、"
               "Class 表缺 init_* 列这类事故(2026-09-02 开局秒杀)照样放行。";
    }

    static std::filesystem::path originalDir;
    static bool tablesLoaded;
};

std::filesystem::path TableBattleDataProviderTest::originalDir;
bool TableBattleDataProviderTest::tablesLoaded = false;

class RewardConfigFile {
public:
    explicit RewardConfigFile(const std::string& json)
        : path(std::filesystem::path(::testing::TempDir()) /
               ("mmorpg-battle-reward-config-test-" + std::to_string(
#ifdef _WIN32
                   _getpid()
#else
                   getpid()
#endif
               ) + ".json")) {
        std::ofstream out(path, std::ios::binary | std::ios::trunc);
        out << json;
    }
    ~RewardConfigFile() { std::error_code ec; std::filesystem::remove(path, ec); }
    std::filesystem::path path;
};

}  // namespace

TEST_F(TableBattleDataProviderTest, BattleRewardsDefaultGivesAllCurrenciesAndRandomItems) {
    turnbattle::TableBattleDataProvider provider;
    ASSERT_TRUE(provider.LoadBattleRewards("etc/battle_rewards.json"));
    const auto* reward = provider.FindBattleReward(1, "");
    ASSERT_NE(reward, nullptr);
    ASSERT_EQ(reward->currencies_size(), 3);
    for (int i = 0; i < 3; ++i) {
        EXPECT_EQ(reward->currencies(i).currency_type(), static_cast<uint32_t>(i));
        EXPECT_GT(reward->currencies(i).amount(), 0u);
    }
    EXPECT_EQ(reward->item_draws(), 2u);
    EXPECT_EQ(reward->random_items_size(), 2);
}

TEST_F(TableBattleDataProviderTest, BattleRewardsSelectDungeonAndStrategyWithExplicitFallback) {
    RewardConfigFile file(R"({"profiles":[
        {"exp_gain":"10"},
        {"battle_config_id":7,"exp_gain":"20"},
        {"battle_config_id":7,"strategy_key":"control","exp_gain":"30"}
    ]})");
    turnbattle::TableBattleDataProvider provider;
    ASSERT_TRUE(provider.LoadBattleRewards(file.path.string()));
    EXPECT_EQ(provider.FindBattleReward(8, "")->exp_gain(), 10u);
    EXPECT_EQ(provider.FindBattleReward(7, "")->exp_gain(), 20u);
    EXPECT_EQ(provider.FindBattleReward(7, "control")->exp_gain(), 30u);
    EXPECT_EQ(provider.FindBattleReward(7, "unknown")->exp_gain(), 20u);
}

TEST_F(TableBattleDataProviderTest, BattleRewardsRejectInvalidConfigWithoutReplacingLoadedRewards) {
    turnbattle::TableBattleDataProvider provider;
    ASSERT_TRUE(provider.LoadBattleRewards("etc/battle_rewards.json"));
    const auto before = provider.FindBattleReward(0, "")->SerializeAsString();
    const std::vector<std::string> invalid = {
        R"({"profiles":[]})",
        R"({"profiles":[{"battle_config_id":7}]})",
        R"({"profiles":[{},{}]})",
        R"({"profiles":[{"currencies":[{"currency_type":99,"amount":"1"}]}]})",
        R"({"profiles":[{"currencies":[{"amount":"1"},{"amount":"2"}]}]})",
        R"({"profiles":[{"currencies":[{"amount":"9223372036854775808"}]}]})",
        R"({"profiles":[{"item_draws":101}]})",
        R"({"profiles":[{"item_draws":1}]})",
        R"({"profiles":[{"random_items":[{"item_table_id":10,"count":1,"weight":0}]}]})",
        R"({"profiles":[{"random_items":[{"item_table_id":999999,"count":1,"weight":1}]}]})",
        R"({"profiles":[{"item_draws":2,"random_items":[{"item_table_id":10,"count":4294967295,"weight":1}]}]})",
        R"({"profiles":[{"unknown_key":1}]})",
        "invalid json"
    };
    for (const auto& json : invalid) {
        RewardConfigFile file(json);
        EXPECT_FALSE(provider.LoadBattleRewards(file.path.string())) << json;
        EXPECT_EQ(provider.FindBattleReward(0, "")->SerializeAsString(), before);
    }
    EXPECT_FALSE(provider.LoadBattleRewards("missing-battle-reward-config-test.json"));
}

// 副本怪物组与 data/Dungeon.xlsx 的 monster 列一致(0 值补位不能进组);未配置副本返回空
TEST_F(TableBattleDataProviderTest, DungeonMonsterGroupsMatchExportedTable) {
    turnbattle::TableBattleDataProvider provider;
    EXPECT_EQ(provider.GetDungeonMonsterIds(1), (std::vector<uint32_t>{1, 2}));
    EXPECT_EQ(provider.GetDungeonMonsterIds(2), (std::vector<uint32_t>{6, 7}));
    EXPECT_EQ(provider.GetDungeonMonsterIds(3), (std::vector<uint32_t>{11, 12, 16}));
    EXPECT_TRUE(provider.GetDungeonMonsterIds(999).empty());
}

// 每个配置怪物都要有能打的属性与奖励;副本引用的怪物必须存在
TEST_F(TableBattleDataProviderTest, EveryConfiguredMonsterHasCombatStatsAndRewards) {
    turnbattle::TableBattleDataProvider provider;
    const auto& monsters = MonsterTableManager::Instance().FindAll().data();
    ASSERT_GT(monsters.size(), 0) << "Monster 表为空 = PVE 全靠引擎回退常量";
    std::vector<uint32_t> festivalBeastMonsters;
    std::vector<uint32_t> npcIsolatedMonsters;
    for (const auto& dungeon : DungeonTableManager::Instance().FindAll().data()) {
        if (dungeon.boss_trial_kind() == turnbattle::kBossTrialKindFestivalBeast) {
            for (const uint32_t id : provider.GetDungeonMonsterIds(dungeon.id())) {
                festivalBeastMonsters.push_back(id);
            }
        } else if (turnbattle::IsNpcIsolatedEncounterKind(dungeon.boss_trial_kind())) {
            for (const uint32_t id : provider.GetDungeonMonsterIds(dungeon.id())) {
                npcIsolatedMonsters.push_back(id);
            }
        }
    }
    for (const auto& row : monsters) {
        const auto* found = provider.FindMonster(row.id());
        ASSERT_NE(found, nullptr) << "monster id=" << row.id();
        EXPECT_GT(found->health(), 0u) << "0 血怪物开局即死(秒杀事故) id=" << row.id();
        EXPECT_GT(found->speed(), 0u) << "0 速度怪物破坏出手序 id=" << row.id();
        const bool isFestivalBeast =
            std::find(festivalBeastMonsters.begin(), festivalBeastMonsters.end(), row.id()) !=
            festivalBeastMonsters.end();
        if (isFestivalBeast) {
            // 瑞兽迎春首领按档位覆盖物理攻击并关闭普通经验/银两/暴击/捕捉。
            EXPECT_EQ(found->exp_reward(), 0u) << "瑞兽迎春首领不应配置普通经验 id=" << row.id();
            EXPECT_EQ(found->gold_reward(), 0u) << "瑞兽迎春首领不应配置普通银两 id=" << row.id();
            EXPECT_EQ(found->critchance(), 0u) << "瑞兽迎春首领首发暴击应为 0 id=" << row.id();
            EXPECT_EQ(found->capture_pet_table_id(), 0u) << "瑞兽迎春首领不应可捕捉 id=" << row.id();
            continue;
        }
        const bool isNpcIsolated =
            std::find(npcIsolatedMonsters.begin(), npcIsolatedMonsters.end(), row.id()) !=
            npcIsolatedMonsters.end();
        if (isNpcIsolated) {
            // 归元城原创 NPC 演武木桩 / 残局 / 奇谈怪物必须零普通经验、零银两、不可捕捉，防零成本刷取。
            EXPECT_GT(found->strength(), 0u) << "0 力量怪物打不出伤害 id=" << row.id();
            EXPECT_EQ(found->exp_reward(), 0u) << "归元城NPC隔离玩法怪不应配置普通经验 id=" << row.id();
            EXPECT_EQ(found->gold_reward(), 0u) << "归元城NPC隔离玩法怪不应配置普通银两 id=" << row.id();
            EXPECT_EQ(found->capture_pet_table_id(), 0u) << "归元城NPC隔离玩法怪不应可捕捉 id=" << row.id();
            continue;
        }
        const bool isGuildWarGuardian = row.id() >= 401u && row.id() <= 403u;
        if (isGuildWarGuardian) {
            // 帮战灵脉镇守使（Monster/Dungeon 401..403）：奖励由 guild 帮战结算发放，必须零普通经验、零银两、不可捕捉。
            EXPECT_GT(found->strength(), 0u) << "0 力量怪物打不出伤害 id=" << row.id();
            EXPECT_EQ(found->exp_reward(), 0u) << "帮战灵脉镇守使不应配置普通经验 id=" << row.id();
            EXPECT_EQ(found->gold_reward(), 0u) << "帮战灵脉镇守使不应配置普通银两 id=" << row.id();
            EXPECT_EQ(found->capture_pet_table_id(), 0u) << "帮战灵脉镇守使不应可捕捉 id=" << row.id();
            continue;
        }
        EXPECT_GT(found->strength(), 0u) << "0 力量怪物打不出伤害 id=" << row.id();
        EXPECT_GT(found->exp_reward(), 0u) << "无经验奖励 id=" << row.id();
        EXPECT_GT(found->gold_reward(), 0u) << "无金币奖励 id=" << row.id();
    }

    ASSERT_GT(DungeonTableManager::Instance().FindAll().data().size(), 0) << "Dungeon 表为空 = 没有可打的副本";
    for (const auto& dungeon : DungeonTableManager::Instance().FindAll().data()) {
        const auto group = provider.GetDungeonMonsterIds(dungeon.id());
        if (dungeon.boss_trial_kind() == turnbattle::kBossTrialKindPolarity5v5) {
            EXPECT_TRUE(group.empty()) << "纯 PVP 物法易势模板不应配怪物组 dungeon " << dungeon.id();
            EXPECT_EQ(dungeon.round_limit(), turnbattle::kPolarityDefaultMaxRounds);
            continue;
        }
        if (turnbattle::IsSkillCloneBossTrialKind(dungeon.boss_trial_kind())) {
            EXPECT_TRUE(group.empty()) << "纯 PVP 技能克隆模板不应配怪物组 dungeon " << dungeon.id();
            const uint32_t expectedRounds =
                dungeon.boss_trial_kind() == turnbattle::kBossTrialKindSkillCloneSingle
                    ? turnbattle::kSkillCloneSingleDefaultMaxRounds
                    : turnbattle::kSkillCloneDefaultMaxRounds;
            EXPECT_EQ(dungeon.round_limit(), expectedRounds) << "dungeon " << dungeon.id();
            continue;
        }
        if (dungeon.id() == 5u) {
            EXPECT_TRUE(group.empty()) << "纯 PVP 正式会武模板不应配怪物组 dungeon " << dungeon.id();
            EXPECT_EQ(dungeon.round_limit(), 20u);
            continue;
        }
        EXPECT_FALSE(group.empty()) << "dungeon " << dungeon.id() << " 没配怪物组";
        for (const uint32_t monsterId : group) {
            EXPECT_NE(provider.FindMonster(monsterId), nullptr)
                << "dungeon " << dungeon.id() << " 引用了不存在的怪物 " << monsterId;
        }
    }

    EXPECT_EQ(provider.FindMonster(0), nullptr);
    EXPECT_EQ(provider.FindMonster(999999), nullptr);
}

// 生产口径:每名玩家对应一整组怪(pve-team-size-matching.md §2)—— 每人只数 = 该副本怪物组的只数。
// 这样单人打到的与表里的怪物组完全一致(组里每一只都遇得到,任务目标与独有掉落不丢),多一个人多一组。
// 引擎单测用的 MemoryBattleDataProvider 缺省是 0(怪物组原样生成),测不到生产取值;
// 这里对生产实现断言,免得哪天有人把它改成更小的数而引擎用例照样全绿。
TEST_F(TableBattleDataProviderTest, EveryPlayerFacesOneWholeMonsterGroup) {
    turnbattle::TableBattleDataProvider provider;
    for (const auto& dungeon : DungeonTableManager::Instance().FindAll().data()) {
        if (dungeon.boss_trial_kind() == turnbattle::kBossTrialKindPolarity5v5 ||
            turnbattle::IsSkillCloneBossTrialKind(dungeon.boss_trial_kind()) ||
            dungeon.id() == 5u) {
            continue;
        }
        const auto group = provider.GetDungeonMonsterIds(dungeon.id());
        ASSERT_FALSE(group.empty()) << "dungeon " << dungeon.id() << " 没配怪物组";
        EXPECT_EQ(provider.GetDungeonMonstersPerPlayer(dungeon.id()), static_cast<uint32_t>(group.size()))
            << "dungeon " << dungeon.id();
    }
    EXPECT_EQ(provider.GetDungeonMonstersPerPlayer(999), 0u) << "未配置的副本:空组,引擎走兜底怪";
}

// 职业表首行有正的初始属性(登录初始化 / 阵亡复活 / 二级属性重算都读它)
TEST_F(TableBattleDataProviderTest, ClassTableProvidesPositiveInitialAttributes) {
    const auto& rows = ClassTableManager::Instance().FindAll().data();
    ASSERT_GT(rows.size(), 0) << "Class 表为空 = 新号属性全 0";
    const auto& cls = rows.Get(0);
    EXPECT_GT(cls.init_health(), 0u);
    EXPECT_GT(cls.init_mana(), 0u);
    EXPECT_GT(cls.init_strength(), 0u);
    EXPECT_GT(cls.init_speed(), 0u);
}

// 生产代码(player_database_loader.cpp 与 player_attribute.cpp 的 ResolveClassRow)
// 在 class_id 打通前一律取首行,前提是「各职业初值相同」。
// 一旦策划给某个职业配了不同初值,这个前提就悄悄破了:玩家看到的初始属性与自己的职业无关。
// 这条断言把前提钉死 —— 要么保持一致,要么先把 class_id 打通再改表。
TEST_F(TableBattleDataProviderTest, AllClassRowsShareSameInitialAttributes) {
    const auto& rows = ClassTableManager::Instance().FindAll().data();
    ASSERT_GT(rows.size(), 0);
    const auto& first = rows.Get(0);
    for (const auto& row : rows) {
        EXPECT_EQ(row.init_health(), first.init_health()) << "class id=" << row.id();
        EXPECT_EQ(row.init_mana(), first.init_mana()) << "class id=" << row.id();
        EXPECT_EQ(row.init_strength(), first.init_strength()) << "class id=" << row.id();
        EXPECT_EQ(row.init_armor(), first.init_armor()) << "class id=" << row.id();
        EXPECT_EQ(row.init_resistance(), first.init_resistance()) << "class id=" << row.id();
        EXPECT_EQ(row.init_critchance(), first.init_critchance()) << "class id=" << row.id();
        EXPECT_EQ(row.init_speed(), first.init_speed()) << "class id=" << row.id();
    }
}

// 四职业 32 个技能(docs/design/class-skills.md §2,内容基线 catalog.json)导进真表之后的形状:
// 每职业 8 个、ID 1x01..1x08、前 5 个主动后 3 个被动、最高 10 重、图标键 UI/Skills/<id>、
// 目标阵营与被动属性都是引擎认得的值、附带的增减益行存在且方向与幅度符号一致,
// 职业 1~4 的初始技能是本职业首个主动 + 首个被动(都 1 级可学)。
TEST_F(TableBattleDataProviderTest, ClassSkillCatalogMatchesContentBaseline) {
    uint32_t classSkillCount = 0;
    for (const auto& row : SkillTableManager::Instance().FindAll().data()) {
        if (row.class_id() == 0) {
            continue;
        }
        ++classSkillCount;
        const uint32_t classId = row.class_id();
        const uint32_t index = row.id() - (1000 + classId * 100);  // 1..8
        ASSERT_GE(classId, 1u) << "skill " << row.id();
        ASSERT_LE(classId, 4u) << "skill " << row.id();
        ASSERT_GE(index, 1u) << "skill " << row.id();
        ASSERT_LE(index, 8u) << "skill " << row.id();
        const bool passive = index >= 6;
        EXPECT_EQ(!row.passive_stat().empty(), passive) << "skill " << row.id();
        EXPECT_EQ(row.max_rank(), 10u) << "skill " << row.id();
        EXPECT_FALSE(row.name().empty()) << "skill " << row.id();
        EXPECT_FALSE(row.description().empty()) << "skill " << row.id();
        EXPECT_EQ(row.icon_key(), "UI/Skills/" + std::to_string(row.id())) << "skill " << row.id();
        EXPECT_GE(row.target_team(), 1u) << "skill " << row.id();
        EXPECT_LE(row.target_team(), 3u) << "skill " << row.id();
        EXPECT_GE(row.max_targets(), 1u) << "skill " << row.id();
        EXPECT_GE(row.unlock_level(), 1u) << "skill " << row.id();
        EXPECT_GE(row.mana_percent(), 0.0) << "skill " << row.id();
        if (passive) {
            EXPECT_NE(classskill::ParsePassiveStat(row.passive_stat()), classskill::PassiveStat::kNone)
                << "skill " << row.id() << " passive_stat=" << row.passive_stat();
            EXPECT_GT(row.passive_percent(), 0.0) << "skill " << row.id();
        } else {
            bool general = false;
            for (const auto bit : row.skill_type()) {
                general |= bit == turnbattle::kSkillTypeBitGeneral;
            }
            EXPECT_TRUE(general) << "主动技能要带普通施放位 skill " << row.id();
        }
        for (const auto buffId : row.effect()) {
            const auto* buff = BuffTableManager::Instance().FindByIdSilent(buffId).first;
            ASSERT_NE(buff, nullptr) << "skill " << row.id() << " 引用了不存在的 buff " << buffId;
            EXPECT_NE(turnbattle::ClassSkillStatOfBuffType(buff->buff_type()), turnbattle::ClassBuffStat::kNone)
                << "buff " << buffId;
            EXPECT_EQ(turnbattle::RoundsFromSeconds(buff->duration()), 2u) << "buff " << buffId;
            EXPECT_NE(row.buff_percent(), 0.0) << "skill " << row.id();
            EXPECT_EQ(buff->tag().contains("Debuff"), row.buff_percent() < 0.0) << "buff " << buffId;
        }
    }
    EXPECT_EQ(classSkillCount, 32u);

    for (uint32_t classId = 1; classId <= 4; ++classId) {
        const auto* cls = ClassTableManager::Instance().FindByIdSilent(classId).first;
        ASSERT_NE(cls, nullptr) << "class " << classId;
        std::vector<uint32_t> seeds;
        for (const auto skillId : cls->skill()) {
            if (skillId != 0) {
                seeds.push_back(skillId);
            }
        }
        EXPECT_EQ(seeds, (std::vector<uint32_t>{1000 + classId * 100 + 1, 1000 + classId * 100 + 6}))
            << "class " << classId;
        for (const auto skillId : seeds) {
            const auto* skill = SkillTableManager::Instance().FindByIdSilent(skillId).first;
            ASSERT_NE(skill, nullptr) << "seed " << skillId;
            EXPECT_EQ(skill->unlock_level(), 1u) << "初始技能必须 1 级可学 seed " << skillId;
        }
    }
}

TEST_F(TableBattleDataProviderTest, SkillClonePoolsLoadGeneralAndSingleSkillCandidatesFromSkillTable) {
    turnbattle::TableBattleDataProvider provider;
    const auto generalPool = provider.GetCloneEligibleSkillIds(0u, turnbattle::kClonePoolMaskGeneral);
    const auto singlePool = provider.GetCloneEligibleSkillIds(0u, turnbattle::kClonePoolMaskSingle);

    EXPECT_GE(generalPool.size(), 50u);
    EXPECT_GE(singlePool.size(), 20u);
    EXPECT_EQ(std::count(generalPool.begin(), generalPool.end(), turnbattle::kSkillCloneBaseManaRestoreSkillId), 0);
    EXPECT_EQ(std::count(generalPool.begin(), generalPool.end(), 10041u), 0);
    EXPECT_EQ(std::count(singlePool.begin(), singlePool.end(), turnbattle::kSkillCloneBaseManaRestoreSkillId), 0);
    EXPECT_EQ(std::count(singlePool.begin(), singlePool.end(), 10041u), 0);
    for (const uint32_t skillId : singlePool) {
        EXPECT_NE(std::find(generalPool.begin(), generalPool.end(), skillId), generalPool.end())
            << "single-skill pool entry must also be in general clone pool: " << skillId;
    }
}
