// 赛季技能与单槽赛季印（方案 A）单测（docs/design/season-skills-and-seal-design.md）。
// 覆盖：纯规则、表校验、GetState、战外免费切印、小额灵石追赶（精确/一键补满/幂等重放/报价防呆/封顶）、
// 正规 PVE/PVP 战斗结算加分、轻属性仅加成气血/防御不碰速度与暴击、以及赛季技能免费生效与换季退场。

#include <gtest/gtest.h>

#include <algorithm>
#include <cstdint>
#include <functional>
#include <limits>
#include <memory>
#include <set>
#include <string>
#include <utility>
#include <vector>

#include "engine/core/time/system/time.h"
#include "engine/core/type_define/player_guid_comp.h"
#include "engine/infra/storage/redis_cluster/redis_slot.h"
#include "modules/bag/comp/player_bags_comp.h"
#include "modules/currency/comp/player_currency_comp.h"
#include "modules/currency/constants/currency.h"
#include "modules/currency/system/currency_system.h"
#include "proto/battle/battle_data.pb.h"
#include "proto/common/component/actor_attribute_state_comp.pb.h"
#include "proto/common/component/actor_comp.pb.h"
#include "proto/common/component/battle_comp.pb.h"
#include "proto/common/component/client_request_ledger_comp.pb.h"
#include "proto/common/component/currency_comp.pb.h"
#include "proto/common/component/equipment_effects.pb.h"
#include "proto/common/component/player_attribute_comp.pb.h"
#include "proto/common/component/player_comp.pb.h"
#include "proto/common/component/player_pet_comp.pb.h"
#include "proto/common/component/player_season_comp.pb.h"
#include "proto/common/component/player_skill_comp.pb.h"
#include "proto/match/match_service.pb.h"
#include "proto/scene/player_bag.pb.h"
#include "proto/scene/player_pet.pb.h"
#include "proto/scene/player_season.pb.h"
#include "proto/scene/player_skill.pb.h"
#include "services/battle/constants/wuxing_expansion_rules.h"
#include "services/battle/system/season_rules.h"
#include "services/scene/player/comp/player_frozen_comp.h"
#include "services/scene/player/comp/player_ownership_comp.h"
#include "localization/server_text_ids.h"
#include "services/scene/player/system/player_attribute.h"
#include "services/scene/player/system/scheme_name_rules.h"
#include "services/scene/player/system/player_equipment_v1.h"
#include "services/scene/player/system/player_feature_snapshot.h"
#include "services/scene/player/system/player_pet.h"
#include "services/scene/player/system/player_season.h"
#include "services/scene/player/system/player_skill.h"
#include "table/proto/tip/bag_error_tip.pb.h"
#include "table/proto/tip/attribute_error_tip.pb.h"
#include "table/proto/tip/pet_error_tip.pb.h"
#include "table/code/attributeallocratio_table.h"
#include "table/code/attributedimension_table.h"
#include "table/code/attributepool_table.h"
#include "table/code/attributerule_table.h"
#include "table/code/buff_table.h"
#include "table/code/class_table.h"
#include "table/code/seasonrule_table.h"
#include "table/code/seasonseal_table.h"
#include "table/code/skill_table.h"
#include "table/proto/tip/common_error_tip.pb.h"
#include "table/proto/tip/rewarded_ad_error_tip.pb.h"
#include "table/proto/tip/season_error_tip.pb.h"
#include "../utility_expand_sample_table.h"
#include "thread_context/ecs_context.h"

namespace {

seasonrules::RuleParams GoodRuleParams() {
    seasonrules::RuleParams p;
    p.seasonId = 1;
    p.startsAtMs = 1000;
    p.endsAtMs = 5000;
    p.enabled = true;
    p.sealMaxPoints = 12;
    p.pveWinPoints = 1;
    p.pvpWinPoints = 2;
    p.pvpOtherPoints = 1;
    p.maxHealthBpsCap = 300;
    p.defenseBpsCap = 300;
    p.catchupCurrencyType = static_cast<uint32_t>(kCurrencyDiamond);
    p.catchupPricePerPoint = 10;
    p.defaultSealId = 101;
    return p;
}

std::shared_ptr<SeasonRuleTableSnapshot> MakeRuleSnapshot(const std::vector<SeasonRuleTable>& rows) {
    auto snap = std::make_shared<SeasonRuleTableSnapshot>();
    for (const auto& row : rows) {
        *snap->data.add_data() = row;
    }
    for (int i = 0; i < snap->data.data_size(); ++i) {
        const auto& r = snap->data.data(i);
        snap->idMap[r.id()] = &r;
    }
    return snap;
}

std::shared_ptr<SeasonSealTableSnapshot> MakeSealSnapshot(const std::vector<SeasonSealTable>& rows) {
    auto snap = std::make_shared<SeasonSealTableSnapshot>();
    for (const auto& row : rows) {
        *snap->data.add_data() = row;
    }
    for (int i = 0; i < snap->data.data_size(); ++i) {
        const auto& r = snap->data.data(i);
        snap->idMap[r.id()] = &r;
        snap->seasonIdIndex[r.season_id()].push_back(&r);
    }
    return snap;
}

} // namespace

// ── 纯规则测试 ──────────────────────────────────────────────────────────────

TEST(SeasonRulesTest, WindowAndOverlapAndValidationBounds) {
    EXPECT_TRUE(seasonrules::IsWindowActive(1000, 5000, true, 1000));
    EXPECT_TRUE(seasonrules::IsWindowActive(1000, 5000, true, 4999));
    EXPECT_FALSE(seasonrules::IsWindowActive(1000, 5000, true, 5000)) << "左闭右开";
    EXPECT_FALSE(seasonrules::IsWindowActive(1000, 5000, false, 2000));
    EXPECT_TRUE(seasonrules::IsWindowActive(0, 0, true, 999999));

    EXPECT_TRUE(seasonrules::WindowsOverlap(100, 500, 499, 900));
    EXPECT_FALSE(seasonrules::WindowsOverlap(100, 500, 500, 900));
    EXPECT_TRUE(seasonrules::WindowsOverlap(100, 0, 9999, 0));

    EXPECT_EQ(seasonrules::ValidateRule(GoodRuleParams()), nullptr);
    auto bad = GoodRuleParams();
    bad.maxHealthBpsCap = seasonrules::kHardStatCapBps + 1;
    EXPECT_NE(seasonrules::ValidateRule(bad), nullptr) << "禁止突破 5% 轻属性硬上限";
    bad = GoodRuleParams();
    bad.defenseBpsCap = seasonrules::kHardStatCapBps + 1;
    EXPECT_NE(seasonrules::ValidateRule(bad), nullptr);
    bad = GoodRuleParams();
    bad.sealMaxPoints = 0;
    EXPECT_NE(seasonrules::ValidateRule(bad), nullptr);
    bad = GoodRuleParams();
    bad.endsAtMs = bad.startsAtMs;
    EXPECT_NE(seasonrules::ValidateRule(bad), nullptr);
}

TEST(SeasonRulesTest, ScaledBonusAndCatchupPlanAndSeasonalSkill) {
    EXPECT_EQ(seasonrules::ScaledBonusBps(0, 12, 300), 0u);
    EXPECT_EQ(seasonrules::ScaledBonusBps(6, 12, 300), 150u);
    EXPECT_EQ(seasonrules::ScaledBonusBps(12, 12, 300), 300u);
    EXPECT_EQ(seasonrules::ScaledBonusBps(99, 12, 300), 300u) << "超额点数按满级封顶";

    seasonrules::CatchupPlan plan;
    ASSERT_TRUE(seasonrules::ComputeCatchupPlan(4, 12, 0, 10, plan));
    EXPECT_EQ(plan.pointsToBuy, 8u);
    EXPECT_EQ(plan.totalPrice, 80u);

    ASSERT_TRUE(seasonrules::ComputeCatchupPlan(4, 12, 3, 10, plan));
    EXPECT_EQ(plan.pointsToBuy, 3u);
    EXPECT_EQ(plan.totalPrice, 30u);

    EXPECT_FALSE(seasonrules::ComputeCatchupPlan(4, 12, 9, 10, plan)) << "不可超过剩余上限";
    EXPECT_FALSE(seasonrules::ComputeCatchupPlan(12, 12, 0, 10, plan)) << "满级拒绝追赶";
    EXPECT_FALSE(seasonrules::ComputeCatchupPlan(0, 12, 0, 0, plan)) << "单价 0 表示关闭追赶";

    EXPECT_TRUE(seasonrules::IsSkillActiveInSeason(0, 0));
    EXPECT_TRUE(seasonrules::IsSkillActiveInSeason(0, 1));
    EXPECT_TRUE(seasonrules::IsSkillActiveInSeason(1, 1));
    EXPECT_FALSE(seasonrules::IsSkillActiveInSeason(1, 0));
    EXPECT_FALSE(seasonrules::IsSkillActiveInSeason(1, 2));
}

// 周次每周一 05:00（UTC+8）换。C++、Java、Go 各写了一份算法，三处钉同一组时刻。
TEST(SeasonRulesTest, WeekIndexTurnsOverAtMondayFiveUtc8) {
    EXPECT_EQ(seasonrules::WeekIndexAt(1795381199000ULL), 2969u); // 2026-11-22T20:59:59Z
    EXPECT_EQ(seasonrules::WeekIndexAt(1795381200000ULL), 2970u); // 2026-11-22T21:00:00Z
    EXPECT_EQ(seasonrules::WeekIndexAt(1797800399000ULL), 2973u); // 2026-12-20T20:59:59Z
    EXPECT_EQ(seasonrules::WeekIndexAt(1797800400000ULL), 2974u); // 2026-12-20T21:00:00Z
    EXPECT_EQ(seasonrules::WeekIndexAt(1798156800000ULL), 2974u); // 2026-12-25T00:00:00Z
    EXPECT_EQ(seasonrules::SecondsIntoWeek(1797800399000ULL), 604799u);
    EXPECT_EQ(seasonrules::SecondsIntoWeek(1797800400000ULL), 0u);
}

// 抽三选一：三枚互不相同、不出已排除的；首关普通战不出仙品；精英战必出灵/仙品；同一组入参永远同一结果。
TEST(WuxingRealmRulesTest, OffersAreDistinctRepeatableAndHonorNodeGuarantees) {
    using namespace turnbattle::wuxing;
    const std::vector<uint32_t> excluded{kBoonMetalCritSplash, kBoonFireRoundEndBurn};
    const auto rarityOf = [](uint32_t boonId) { return FindRealmBoon(boonId).rarity; };
    for (uint64_t seed = 0; seed < 200; ++seed) {
        SCOPED_TRACE(seed);
        const auto first = RollRealmBoonOffer(seed, 1u, kRealmNodeNormal, 0u, excluded);
        const auto elite = RollRealmBoonOffer(seed, 5u, kRealmNodeElite, 0u, excluded);
        for (const auto& offers : {first, elite}) {
            EXPECT_EQ(std::set<uint32_t>(offers.begin(), offers.end()).size(), 3u);
            for (const uint32_t boonId : offers) {
                EXPECT_TRUE(IsValidRealmBoonId(boonId));
                EXPECT_EQ(std::count(excluded.begin(), excluded.end(), boonId), 0);
            }
        }
        EXPECT_TRUE(std::all_of(first.begin(), first.end(), [&](uint32_t id) { return rarityOf(id) <= 2u; }));
        EXPECT_TRUE(std::any_of(elite.begin(), elite.end(), [&](uint32_t id) { return rarityOf(id) >= 2u; }));
        EXPECT_EQ(RollRealmBoonOffer(seed, 5u, kRealmNodeElite, 0u, excluded), elite);
    }
}

// 抽策与赠策的固定答案，由独立的 Python 重写算出。Java 版 WuxingRealmRulesTest 钉同一组：两版服务端对同一局必须抽出同样的候选。
TEST(WuxingRealmRulesTest, RollsMatchThePinnedAnswersSharedWithTheJavaServer) {
    using namespace turnbattle::wuxing;
    using Ids = std::vector<uint32_t>;
    const Ids all{601u, 602u, 603u, 611u, 612u, 613u, 621u, 622u, 623u, 631u, 632u, 633u, 641u, 642u, 643u};
    struct Offer {
        uint64_t runSeed;
        uint32_t node;
        uint32_t kind;
        uint32_t reroll;
        Ids excluded;
        uint32_t preferred;
        Ids expected;
    };
    const Offer offers[] = {
        {1u, 1u, kRealmNodeNormal, 0u, {}, 0u, {612u, 611u, 601u}},
        {2u, 2u, kRealmNodeElite, 0u, {601u}, 0u, {603u, 623u, 632u}},
        {7u, 3u, kRealmNodeNormal, 0u, {601u, 612u}, 0u, {623u, 621u, 622u}},
        {std::numeric_limits<uint64_t>::max(), 4u, kRealmNodeElite, 1u, {601u, 602u, 611u}, 1u, {603u, 623u, 633u}},
        {uint64_t{1} << 63, 4u, kRealmNodeElite, 3u, {621u, 622u, 641u}, 3u, {623u, 603u, 613u}},
        {123456789012345u, 5u, kRealmNodeElite, 0u, {602u, 612u, 622u, 632u, 642u}, 0u, {613u, 633u, 641u}},
        {42u, 5u, kRealmNodeElite, 0u, Ids(all.begin(), all.begin() + 13), 0u, {642u, 643u}},
        {42u, 1u, kRealmNodeNormal, 0u, {601u, 602u, 611u, 612u, 621u, 622u, 631u, 632u, 641u}, 0u, {642u, 643u, 623u}},
        {42u, 4u, kRealmNodeElite, 1u, all, 5u, {}},
        {0u, 2u, kRealmNodeNormal, 0u, {}, 0u, {612u, 611u, 642u}},
    };
    for (const Offer& offer : offers) {
        SCOPED_TRACE(::testing::Message() << "seed " << offer.runSeed << " node " << offer.node);
        EXPECT_EQ(RollRealmBoonOffer(offer.runSeed, offer.node, offer.kind, offer.reroll, offer.excluded, offer.preferred),
                  offer.expected);
    }
    EXPECT_EQ(RollRealmEncounterBoon(1u, {}), 632u);
    EXPECT_EQ(RollRealmEncounterBoon(std::numeric_limits<uint64_t>::max(), {602u, 612u}), 622u);
    EXPECT_EQ(RollRealmEncounterBoon(5u, {602u, 612u, 622u, 632u, 642u}), 603u) << "灵品都有了，在其余没持有的里给";
    EXPECT_EQ(RollRealmEncounterBoon(5u, all), 0u);
}

// 周榜名次：关数高的在前；都全通时总回合少的在前；一样好时先达成的在前。
TEST(WuxingRealmRulesTest, LeaderboardScoreOrdersFloorThenRoundsThenEarliest) {
    constexpr uint64_t kWeekStartMs = 1797800400000ULL;
    constexpr uint64_t kWeekLastMs = kWeekStartMs + seasonrules::kMsPerWeek - 1000ULL;
    const auto score = [](uint32_t floor, uint32_t rounds, uint64_t achievedMs) {
        WuxingTowerLeaderboardEntry entry;
        entry.set_best_floor(floor);
        entry.set_best_rounds(rounds);
        entry.set_achieved_ms(achievedMs);
        return PlayerSeasonSystem::RealmLeaderboardScore(entry);
    };
    EXPECT_GT(score(2u, 0u, kWeekLastMs), score(1u, 0u, kWeekStartMs));
    EXPECT_GT(score(6u, 999u, kWeekLastMs), score(5u, 0u, kWeekStartMs));
    EXPECT_GT(score(6u, 12u, kWeekLastMs), score(6u, 13u, kWeekStartMs));
    EXPECT_GT(score(6u, 12u, kWeekStartMs), score(6u, 12u, kWeekStartMs + 1000ULL));
    EXPECT_LT(score(6u, 1u, kWeekStartMs), int64_t{1} << 53) << "ZSET 的分数是 double，要能精确表示";
}

// 一张榜的两把键要在同一条脚本里改：共用控制集群登记过的族 tag，否则命令发不出去。
TEST(WuxingRealmRulesTest, LeaderboardKeysShareOneRegisteredControlTag) {
    EXPECT_EQ(PlayerSeasonSystem::RealmLeaderboardZsetKey(2974u, false), "wuxing:realm:lb:{wr:2974}:self");
    EXPECT_EQ(PlayerSeasonSystem::RealmLeaderboardMetaKey(2974u, false), "wuxing:realm:lb_meta:{wr:2974}:self");
    EXPECT_EQ(PlayerSeasonSystem::RealmLeaderboardZsetKey(2974u, true), "wuxing:realm:lb:{wr:2974}:preset");
    EXPECT_EQ(PlayerSeasonSystem::RealmLeaderboardMetaKey(2974u, true), "wuxing:realm:lb_meta:{wr:2974}:preset");
    for (const bool useFreePreset : {false, true}) {
        const std::string zsetKey = PlayerSeasonSystem::RealmLeaderboardZsetKey(2974u, useFreePreset);
        const std::string metaKey = PlayerSeasonSystem::RealmLeaderboardMetaKey(2974u, useFreePreset);
        EXPECT_TRUE(redis_slot::IsControlTag(redis_slot::HashTagContent(zsetKey)));
        EXPECT_EQ(redis_slot::HashTagContent(zsetKey), redis_slot::HashTagContent(metaKey));
    }
}

// ── Scene 集成测试 ──────────────────────────────────────────────────────────

namespace {

class PlayerSeasonSystemTest : public ::testing::Test {
protected:
    void SetUp() override {
        prevRuleSnap = SeasonRuleTableManager::Instance().CurrentSnapshot();
        prevSealSnap = SeasonSealTableManager::Instance().CurrentSnapshot();
        SeasonRuleTableManager::Instance().Load();
        SeasonSealTableManager::Instance().Load();
        utility_expand_samples::InstallPrices();
        SkillTableManager::Instance().Load();
        BuffTableManager::Instance().Load();
        ClassTableManager::Instance().Load();
        AttributePoolTableManager::Instance().Load();
        AttributeDimensionTableManager::Instance().Load();
        AttributeAllocRatioTableManager::Instance().Load();
        AttributeRuleTableManager::Instance().Load();

        persistCalls = 0;
        PlayerSeasonSystem::SetPersistForTest(&CountPersist);
        PlayerSeasonSystem::ResetTowerLeaderboardForTest();
        schemename::SetNameFilter([](std::string_view) { return true; });

        player = tlsEcs.actorRegistry.create();
        tlsEcs.actorRegistry.emplace<PlayerGuidComp>(player).value = 99001;
        tlsEcs.actorRegistry.emplace<PlayerOwnerEpochComp>(player).epoch = 1;
        tlsEcs.actorRegistry.emplace<PlayerUint32Comp>(player).set_class_(1);
        tlsEcs.actorRegistry.emplace<LevelComp>(player).set_level(20);
        auto& base = tlsEcs.actorRegistry.emplace<BaseAttributesComp>(player);
        base.set_health(1000);
        base.set_mana(500);
        tlsEcs.actorRegistry.emplace<PlayerAttributeComp>(player);
        tlsEcs.actorRegistry.emplace<PlayerSkillListComp>(player);
        tlsEcs.actorRegistry.emplace<PlayerBagsComp>(player);
        tlsEcs.actorRegistry.emplace<ClientRequestLedgerComp>(player);
        tlsEcs.actorRegistry.emplace<PlayerSeasonComp>(player);
        tlsEcs.actorRegistry.emplace<CurrencyComp>(player);
        tlsEcs.actorRegistry.emplace<PlayerCurrencyComp>(player);
        tlsEcs.playerList[99001] = player;
        ASSERT_EQ(CurrencySystem::AddCurrency(player, kCurrencyGold, 100000), kSuccess);
        ASSERT_EQ(CurrencySystem::AddCurrency(player, kCurrencyDiamond, 500), kSuccess);

        PlayerSkillSystem::InitializeOnLoad(player);
        PlayerAttributeSystem::InitializeOnLoad(player);
    }

    void TearDown() override {
        schemename::SetNameFilter({});
        PlayerSeasonSystem::SetPersistForTest(nullptr);
        PlayerSeasonSystem::ResetTowerLeaderboardForTest();
        tlsEcs.playerList.erase(99001);
        if (tlsEcs.actorRegistry.valid(player)) {
            tlsEcs.actorRegistry.destroy(player);
        }
        SeasonRuleTableManager::Instance().InstallSnapshot(prevRuleSnap);
        SeasonSealTableManager::Instance().InstallSnapshot(prevSealSnap);
    }

    static bool CountPersist(entt::entity) {
        ++persistCalls;
        return true;
    }

    static inline uint32_t persistCalls{0};
    entt::entity player{entt::null};
    std::shared_ptr<const SeasonRuleTableSnapshot> prevRuleSnap;
    std::shared_ptr<const SeasonSealTableSnapshot> prevSealSnap;
};

} // namespace

TEST_F(PlayerSeasonSystemTest, RealExportedTablesValidateAndPopulateState) {
    ASSERT_TRUE(PlayerSeasonSystem::ValidateTables());
    const uint64_t nowMs = TimeSystem::NowMillisecondsUTC();
    EXPECT_EQ(PlayerSeasonSystem::ActiveSeasonId(nowMs), 1u);

    GetSeasonStateResponse resp;
    ASSERT_EQ(PlayerSeasonSystem::GetState(player, nowMs, resp), kSuccess);
    const auto& s = resp.state();
    EXPECT_TRUE(s.available());
    EXPECT_EQ(s.season_id(), 1u);
    EXPECT_EQ(s.equipped_seal_id(), 101u);
    EXPECT_EQ(s.progress_points(), 0u);
    EXPECT_EQ(s.max_points(), 12u);
    EXPECT_EQ(s.current_max_health_bps(), 0u);
    EXPECT_EQ(s.cap_max_health_bps(), 300u);
    EXPECT_EQ(s.current_defense_bps(), 0u);
    EXPECT_EQ(s.cap_defense_bps(), 300u);
    EXPECT_EQ(s.catchup_price_per_point(), 10u);
    EXPECT_EQ(s.catchup_remaining_total_price(), 120u);
    EXPECT_EQ(s.seals_size(), 4);
    EXPECT_EQ(s.season_skills_size(), 4);
    EXPECT_TRUE(s.can_switch_seal());
    EXPECT_TRUE(s.can_catchup());
}

TEST_F(PlayerSeasonSystemTest, EquipSealSwitchesFreeOutsideBattleAndRejectsInBattle) {
    const uint64_t nowMs = TimeSystem::NowMillisecondsUTC();
    EquipSeasonSealRequest req;
    req.set_season_id(1);
    req.set_seal_id(103);
    EquipSeasonSealResponse resp;
    PlayerSeasonSystem::EquipSeal(player, nowMs, req, resp);
    ASSERT_EQ(resp.error_message().id(), 0u);
    EXPECT_EQ(resp.state().equipped_seal_id(), 103u);

    // 重复切同一枚印拒绝
    EquipSeasonSealResponse dup;
    PlayerSeasonSystem::EquipSeal(player, nowMs, req, dup);
    EXPECT_EQ(dup.error_message().id(), static_cast<uint32_t>(kSeasonSealAlreadyEquipped));

    // 战斗中禁止切换
    auto& battle = tlsEcs.actorRegistry.emplace<InBattleComp>(player);
    battle.set_battle_id(8801);
    battle.set_state(IN_BATTLE_STATE_FIGHTING);
    req.set_seal_id(104);
    EquipSeasonSealResponse inBattleResp;
    PlayerSeasonSystem::EquipSeal(player, nowMs, req, inBattleResp);
    EXPECT_EQ(inBattleResp.error_message().id(), static_cast<uint32_t>(kSeasonInBattle));
    EXPECT_FALSE(inBattleResp.state().can_switch_seal());
    EXPECT_FALSE(inBattleResp.state().can_catchup());
    tlsEcs.actorRegistry.remove<InBattleComp>(player);
}

TEST_F(PlayerSeasonSystemTest, CatchupIdempotentQuoteGuardedAndCappedAtMax) {
    const uint64_t nowMs = TimeSystem::NowMillisecondsUTC();

    // 1. 报价不符拒绝且不扣灵石
    CatchupSeasonSealRequest badQuote;
    badQuote.set_client_request_id(1001);
    badQuote.set_season_id(1);
    badQuote.set_points_to_buy(2);
    badQuote.set_expected_currency_type(static_cast<uint32_t>(kCurrencyDiamond));
    badQuote.set_expected_total_price(15); // 实际应为 20
    CatchupSeasonSealResponse badResp;
    PlayerSeasonSystem::Catchup(player, nowMs, badQuote, badResp);
    EXPECT_EQ(badResp.error_message().id(), static_cast<uint32_t>(kSeasonCatchupPriceChanged));
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyDiamond), 500u);

    // 2. 精确补 2 点成功（扣 20 灵石）
    CatchupSeasonSealRequest req1;
    req1.set_client_request_id(1002);
    req1.set_season_id(1);
    req1.set_points_to_buy(2);
    req1.set_expected_currency_type(static_cast<uint32_t>(kCurrencyDiamond));
    req1.set_expected_total_price(20);
    CatchupSeasonSealResponse resp1;
    PlayerSeasonSystem::Catchup(player, nowMs, req1, resp1);
    ASSERT_EQ(resp1.error_message().id(), 0u);
    EXPECT_FALSE(resp1.replayed());
    EXPECT_EQ(resp1.added_points(), 2u);
    EXPECT_EQ(resp1.spent_currency(), 20u);
    EXPECT_EQ(resp1.state().progress_points(), 2u);
    EXPECT_EQ(resp1.state().catchup_points(), 2u);
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyDiamond), 480u);
    EXPECT_EQ(persistCalls, 1u);

    // 3. 同幂等键重放不双扣
    CatchupSeasonSealResponse replay1;
    PlayerSeasonSystem::Catchup(player, nowMs, req1, replay1);
    ASSERT_EQ(replay1.error_message().id(), 0u);
    EXPECT_TRUE(replay1.replayed());
    EXPECT_EQ(replay1.added_points(), 2u);
    EXPECT_EQ(replay1.spent_currency(), 20u);
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyDiamond), 480u);

    // 4. 一键补满剩余 10 点（扣 100 灵石）
    CatchupSeasonSealRequest reqFill;
    reqFill.set_client_request_id(1003);
    reqFill.set_season_id(1);
    reqFill.set_points_to_buy(0);
    reqFill.set_expected_currency_type(static_cast<uint32_t>(kCurrencyDiamond));
    reqFill.set_expected_total_price(100);
    CatchupSeasonSealResponse respFill;
    PlayerSeasonSystem::Catchup(player, nowMs, reqFill, respFill);
    ASSERT_EQ(respFill.error_message().id(), 0u);
    EXPECT_EQ(respFill.added_points(), 10u);
    EXPECT_EQ(respFill.spent_currency(), 100u);
    EXPECT_EQ(respFill.state().progress_points(), 12u);
    EXPECT_EQ(respFill.state().current_max_health_bps(), 300u);
    EXPECT_EQ(respFill.state().current_defense_bps(), 300u);
    EXPECT_FALSE(respFill.state().can_catchup());
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyDiamond), 380u);

    // 5. 满级后再追赶拒绝（与免费严格同上限）
    CatchupSeasonSealRequest reqOver;
    reqOver.set_client_request_id(1004);
    reqOver.set_season_id(1);
    reqOver.set_points_to_buy(1);
    reqOver.set_expected_currency_type(static_cast<uint32_t>(kCurrencyDiamond));
    reqOver.set_expected_total_price(10);
    CatchupSeasonSealResponse respOver;
    PlayerSeasonSystem::Catchup(player, nowMs, reqOver, respOver);
    EXPECT_EQ(respOver.error_message().id(), static_cast<uint32_t>(kSeasonSealAlreadyMax));
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyDiamond), 380u);
}

TEST_F(PlayerSeasonSystemTest, BattleCreditHonorsModeEligibilityAndCap) {
    const uint64_t nowMs = TimeSystem::NowMillisecondsUTC();
    PlayerSeasonComp current;
    PlayerSeasonComp next;
    bool increased = false;

    auto makeSettlement = [](uint32_t mode, eBattleOutcome outcome, bool fled = false, uint32_t rounds = 3) {
        BattleSettlementData s;
        s.set_battle_id(5001);
        s.set_player_id(99001);
        s.set_player_team_index(0);
        s.set_match_mode(mode);
        s.set_outcome(outcome);
        s.set_fled(fled);
        s.set_total_rounds(rounds);
        return s;
    };

    // 切磋 / 逃跑 / PVE 败局 / 0 回合均不给点
    ASSERT_EQ(PlayerSeasonSystem::PrepareBattleCredit(
        current, makeSettlement(match::MATCH_MODE_PVP_CHALLENGE, BATTLE_OUTCOME_SIDE_A_WIN), nowMs, next, increased), kSuccess);
    EXPECT_FALSE(increased);
    ASSERT_EQ(PlayerSeasonSystem::PrepareBattleCredit(
        current, makeSettlement(match::MATCH_MODE_PVE_SOLO, BATTLE_OUTCOME_SIDE_B_WIN), nowMs, next, increased), kSuccess);
    EXPECT_FALSE(increased);
    ASSERT_EQ(PlayerSeasonSystem::PrepareBattleCredit(
        current, makeSettlement(match::MATCH_MODE_PVP_TEAM, BATTLE_OUTCOME_SIDE_A_WIN, true), nowMs, next, increased), kSuccess);
    EXPECT_FALSE(increased);

    // PVE 胜 +1
    ASSERT_EQ(PlayerSeasonSystem::PrepareBattleCredit(
        current, makeSettlement(match::MATCH_MODE_PVE_SOLO, BATTLE_OUTCOME_SIDE_A_WIN), nowMs, next, increased), kSuccess);
    ASSERT_TRUE(increased);
    EXPECT_EQ(next.records(0).progress_points(), 1u);
    current = next;

    // 正规排位胜 +2
    ASSERT_EQ(PlayerSeasonSystem::PrepareBattleCredit(
        current, makeSettlement(match::MATCH_MODE_PVP_TEAM, BATTLE_OUTCOME_SIDE_A_WIN), nowMs, next, increased), kSuccess);
    ASSERT_TRUE(increased);
    EXPECT_EQ(next.records(0).progress_points(), 3u);
    current = next;

    // 正规排位负 +1
    ASSERT_EQ(PlayerSeasonSystem::PrepareBattleCredit(
        current, makeSettlement(match::MATCH_MODE_1V1, BATTLE_OUTCOME_SIDE_B_WIN), nowMs, next, increased), kSuccess);
    ASSERT_TRUE(increased);
    EXPECT_EQ(next.records(0).progress_points(), 4u);
    EXPECT_EQ(next.records(0).battle_points(), 4u);
    current = next;

    // 正式排位败局防挂机：回合不足 / 手动回合不足 / 无有效贡献均不给点；达标败局 +1，1 回合速胜 +2
    auto makeRanked = [&](eBattleOutcome outcome, uint32_t rounds, uint32_t manualRounds, bool contributed) {
        auto s = makeSettlement(match::MATCH_MODE_PVP_TEAM, outcome, false, rounds);
        s.set_competitive_ranked(true);
        s.set_participated(true);
        s.set_manual_action_rounds(manualRounds);
        s.set_effective_combat_contribution(contributed);
        return s;
    };
    ASSERT_EQ(PlayerSeasonSystem::PrepareBattleCredit(
        current, makeRanked(BATTLE_OUTCOME_SIDE_B_WIN, 2, 2, true), nowMs, next, increased), kSuccess);
    EXPECT_FALSE(increased);
    ASSERT_EQ(PlayerSeasonSystem::PrepareBattleCredit(
        current, makeRanked(BATTLE_OUTCOME_SIDE_B_WIN, 3, 1, true), nowMs, next, increased), kSuccess);
    EXPECT_FALSE(increased);
    ASSERT_EQ(PlayerSeasonSystem::PrepareBattleCredit(
        current, makeRanked(BATTLE_OUTCOME_SIDE_B_WIN, 3, 2, false), nowMs, next, increased), kSuccess);
    EXPECT_FALSE(increased);

    ASSERT_EQ(PlayerSeasonSystem::PrepareBattleCredit(
        current, makeRanked(BATTLE_OUTCOME_SIDE_B_WIN, 3, 2, true), nowMs, next, increased), kSuccess);
    ASSERT_TRUE(increased);
    EXPECT_EQ(next.records(0).progress_points(), 5u);
    current = next;

    ASSERT_EQ(PlayerSeasonSystem::PrepareBattleCredit(
        current, makeRanked(BATTLE_OUTCOME_SIDE_A_WIN, 1, 1, true), nowMs, next, increased), kSuccess);
    ASSERT_TRUE(increased);
    EXPECT_EQ(next.records(0).progress_points(), 7u);
}

TEST_F(PlayerSeasonSystemTest, LightStatsAffectHealthAndDefenseOnlyNeverSpeedOrCrit) {
    const auto& derivedBefore = tlsEcs.actorRegistry.get<DerivedAttributesComp>(player);
    const uint64_t hpBefore = derivedBefore.max_health();
    const uint64_t defBefore = derivedBefore.defense();
    const uint64_t spdBefore = derivedBefore.speed();
    const uint64_t patkBefore = derivedBefore.physical_attack();
    const uint64_t matkBefore = derivedBefore.magic_attack();

    // 补满 12 点 -> +3% 气血、+3% 防御
    CatchupSeasonSealRequest req;
    req.set_client_request_id(2001);
    req.set_season_id(1);
    req.set_points_to_buy(0);
    req.set_expected_currency_type(static_cast<uint32_t>(kCurrencyDiamond));
    req.set_expected_total_price(120);
    CatchupSeasonSealResponse resp;
    PlayerSeasonSystem::Catchup(player, TimeSystem::NowMillisecondsUTC(), req, resp);
    ASSERT_EQ(resp.error_message().id(), 0u);

    const auto& derivedAfter = tlsEcs.actorRegistry.get<DerivedAttributesComp>(player);
    EXPECT_GT(derivedAfter.max_health(), hpBefore);
    EXPECT_GT(derivedAfter.defense(), defBefore);
    EXPECT_EQ(derivedAfter.speed(), spdBefore) << "赛季印严禁加速度";
    EXPECT_EQ(derivedAfter.physical_attack(), patkBefore);
    EXPECT_EQ(derivedAfter.magic_attack(), matkBefore);

    EquipmentEffects effects;
    PlayerEquipmentV1System::CollectEffects(player, effects);
    EXPECT_EQ(effects.season_max_health_bps(), 300u);
    EXPECT_EQ(effects.season_defense_bps(), 300u);
    ASSERT_TRUE(effects.has_season_seal());
    EXPECT_EQ(effects.season_seal().season_id(), 1u);
    EXPECT_EQ(effects.season_seal().seal_id(), 101u);
}

TEST_F(PlayerSeasonSystemTest, SeasonalSkillsFreeInBookAndSnapshotAndVanishWhenSeasonSwitches) {
    // 1. 当季技能书包含 15001..15004，自动生效且不扣银两修习
    ListSkillsResponse book;
    ASSERT_EQ(PlayerSkillSystem::BuildSkillBook(player, book), kSuccess);
    int seasonalCount = 0;
    for (const auto& entry : book.catalog()) {
        if (entry.season_id() == 1) {
            ++seasonalCount;
            EXPECT_GT(entry.rank(), 0u);
            EXPECT_EQ(entry.next_rank_cost(), 0u);
            EXPECT_EQ(entry.upgrade_block_tip_id(), static_cast<uint32_t>(kSeasonSkillNoUpgrade));
        }
    }
    EXPECT_EQ(seasonalCount, 4);
    EXPECT_TRUE(PlayerSkillSystem::HasSkill(player, 15001));

    // 修习赛季技能被拒绝且银两不变
    const uint64_t goldBefore = CurrencySystem::GetBalance(player, kCurrencyGold);
    UpgradeSkillRequest upReq;
    upReq.set_skill_table_id(15001);
    upReq.set_expected_rank(0);
    upReq.set_count(1);
    UpgradeSkillResponse upResp;
    PlayerSkillSystem::UpgradeSkill(player, upReq, upResp);
    EXPECT_EQ(upResp.error_message().id(), static_cast<uint32_t>(kSeasonSkillNoUpgrade));
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyGold), goldBefore);

    // 战斗快照带入 active_season_id = 1 与 15001
    BattlePlayerSnapshot snap;
    PlayerSkillSystem::FillBattleSnapshot(player, snap);
    EXPECT_EQ(snap.active_season_id(), 1u);
    EXPECT_TRUE(snap.skill_ranks().contains(15001));

    // 2. 切到赛季 2（或关闭赛季 1）：赛季 1 技能与赛季 1 印自动退场
    SeasonRuleTable s2;
    s2.set_id(2);
    s2.set_name("第二季");
    s2.set_enabled(true);
    s2.set_seal_max_points(12);
    s2.set_default_seal_id(201);
    SeasonSealTable seal2;
    seal2.set_id(201);
    seal2.set_season_id(2);
    seal2.set_name("二季印");
    seal2.set_effect_id(1);
    seal2.set_bonus_bps(1000);
    seal2.set_per_round_limit(1);
    SeasonRuleTableManager::Instance().InstallSnapshot(MakeRuleSnapshot({s2}));
    SeasonSealTableManager::Instance().InstallSnapshot(MakeSealSnapshot({seal2}));

    EXPECT_FALSE(PlayerSkillSystem::HasSkill(player, 15001)) << "换季后旧赛季技能自动退场";
    BattlePlayerSnapshot snapS2;
    PlayerSkillSystem::FillBattleSnapshot(player, snapS2);
    EXPECT_EQ(snapS2.active_season_id(), 2u);
    EXPECT_FALSE(snapS2.skill_ranks().contains(15001));

    EquipmentEffects effectsS2;
    PlayerEquipmentV1System::CollectEffects(player, effectsS2);
    EXPECT_EQ(effectsS2.season_max_health_bps(), 0u) << "新赛季旧进度归零不残留";
    EXPECT_EQ(effectsS2.season_seal().seal_id(), 201u);
}

TEST_F(PlayerSeasonSystemTest, WuxingFormationSwitchAndBuildBookmarkCapacity) {
    const uint64_t nowMs = TimeSystem::NowMillisecondsUTC();

    // 1. 免费切换 5 套五行阵法，越界 6 被拒绝
    EquipWuxingFormationRequest badForm;
    badForm.set_formation_id(6);
    EquipWuxingFormationResponse badFormResp;
    PlayerSeasonSystem::EquipFormation(player, nowMs, badForm, badFormResp);
    EXPECT_NE(badFormResp.error_message().id(), 0u);

    EquipWuxingFormationRequest okForm;
    okForm.set_formation_id(3); // 风扬阵
    EquipWuxingFormationResponse okFormResp;
    PlayerSeasonSystem::EquipFormation(player, nowMs, okForm, okFormResp);
    ASSERT_EQ(okFormResp.error_message().id(), 0u);
    EXPECT_EQ(okFormResp.equipped_formation_id(), 3u);
    EXPECT_EQ(PlayerSeasonSystem::EquippedFormationId(player), 3u);

    // 2. 配装收藏夹 CRUD + 12 条上限约束
    for (int i = 1; i <= 12; ++i) {
        SaveBattleBuildBookmarkRequest bmReq;
        bmReq.mutable_bookmark()->set_title("配装" + std::to_string(i));
        bmReq.mutable_bookmark()->set_formation_id(static_cast<uint32_t>((i % 5) + 1));
        bmReq.mutable_bookmark()->set_season_seal_id(101);
        SaveBattleBuildBookmarkResponse bmResp;
        PlayerSeasonSystem::SaveBattleBuildBookmark(player, nowMs + static_cast<uint64_t>(i), bmReq, bmResp);
        ASSERT_EQ(bmResp.error_message().id(), 0u);
        EXPECT_EQ(bmResp.all_bookmarks_size(), i);
    }
    // 第 13 条必须拒绝
    SaveBattleBuildBookmarkRequest overReq;
    overReq.mutable_bookmark()->set_title("溢出");
    SaveBattleBuildBookmarkResponse overResp;
    PlayerSeasonSystem::SaveBattleBuildBookmark(player, nowMs + 99, overReq, overResp);
    EXPECT_NE(overResp.error_message().id(), 0u);

    // 删除第 1 条后剩余 11 条
    DeleteBattleBuildBookmarkRequest delReq;
    delReq.set_bookmark_id(1);
    DeleteBattleBuildBookmarkResponse delResp;
    PlayerSeasonSystem::DeleteBattleBuildBookmark(player, nowMs + 100, delReq, delResp);
    ASSERT_EQ(delResp.error_message().id(), 0u);
    EXPECT_EQ(delResp.all_bookmarks_size(), 11);
}

TEST_F(PlayerSeasonSystemTest, WeeklyAffixSettlementDeltaS2TemplateAndPermanentZeroStatHonor) {
    const uint64_t nowMs = TimeSystem::NowMillisecondsUTC();
    // 1. 导出表已含 S1(启用) + S2 玄脉之季(预埋待启) 且通过启动验表
    ASSERT_TRUE(PlayerSeasonSystem::ValidateTables());
    EXPECT_EQ(PlayerSeasonSystem::ActiveSeasonId(nowMs), 1u);
    const uint32_t activeAffix = PlayerSeasonSystem::ActiveWeeklyAffixId(nowMs);
    EXPECT_TRUE(seasonrules::IsValidWeeklyAffixId(activeAffix));

    GetSeasonStateResponse initResp;
    ASSERT_EQ(PlayerSeasonSystem::GetState(player, nowMs, initResp), kSuccess);
    EXPECT_EQ(initResp.state().weekly_affix().affix_id(), activeAffix);
    EXPECT_GT(initResp.state().weekly_affix().recommended_seal_ids_size(), 0);
    ASSERT_EQ(initResp.state().honors_size(), 10);
    EXPECT_EQ(initResp.state().honors(0).season_id(), 1u);
    EXPECT_FALSE(initResp.state().honors(0).unlocked());
    EXPECT_EQ(initResp.state().retro_honor_target_season_id(), 2u);
    EXPECT_FALSE(initResp.state().retro_honor_target_explicit());

    // 2. 战斗结算增量精确回显 + 跨越 11->12 仅首次触发 honorNewlyUnlocked
    auto& comp = tlsEcs.actorRegistry.get<PlayerSeasonComp>(player);
    auto* rec = comp.add_records();
    rec->set_season_id(1);
    rec->set_progress_points(11);
    rec->set_battle_points(11);

    BattleSettlementData pveWin;
    pveWin.set_battle_id(70001);
    pveWin.set_player_id(10001);
    pveWin.set_player_team_index(0);
    pveWin.set_outcome(BATTLE_OUTCOME_SIDE_A_WIN);
    pveWin.set_match_mode(match::MATCH_MODE_PVE_SOLO);
    pveWin.set_total_rounds(3);

    PlayerSeasonComp cand1;
    bool inc1 = false;
    seasonrules::BattleCreditDelta delta1;
    ASSERT_EQ(PlayerSeasonSystem::PrepareBattleCredit(comp, pveWin, nowMs, cand1, inc1, nullptr, &delta1), kSuccess);
    EXPECT_TRUE(inc1);
    EXPECT_EQ(delta1.seasonId, 1u);
    EXPECT_EQ(delta1.pointsAdded, 1u);
    EXPECT_EQ(delta1.progressAfter, 12u);
    EXPECT_EQ(delta1.maxPoints, 12u);
    EXPECT_TRUE(delta1.honorNewlyUnlocked);
    EXPECT_EQ(delta1.retroHonorSeasonId, 0u);
    comp.Swap(&cand1);

    // 满级后继续打合格局：当季 pointsAdded == 0，溢出 +1 自动流向首个未解锁往季(S2)追忆
    PlayerSeasonComp cand2;
    bool inc2 = false;
    seasonrules::BattleCreditDelta delta2;
    ASSERT_EQ(PlayerSeasonSystem::PrepareBattleCredit(comp, pveWin, nowMs, cand2, inc2, nullptr, &delta2), kSuccess);
    EXPECT_TRUE(inc2);
    EXPECT_EQ(delta2.pointsAdded, 0u);
    EXPECT_EQ(delta2.progressAfter, 12u);
    EXPECT_EQ(delta2.maxPoints, 12u);
    EXPECT_FALSE(delta2.honorNewlyUnlocked);
    EXPECT_EQ(delta2.retroHonorSeasonId, 2u);
    EXPECT_EQ(delta2.retroHonorPointsAdded, 1u);
    EXPECT_EQ(delta2.retroHonorProgressAfter, 1u);
    EXPECT_EQ(delta2.retroHonorMaxPoints, 12u);
    EXPECT_FALSE(delta2.retroHonorNewlyUnlocked);

    // 3. 切到预埋的 S2「玄脉之季」：S2 技能 15101..15104 与印 201..204 自动生效，轻属性归 0，S1 纪念荣誉永久留存
    std::vector<SeasonRuleTable> switchedRules;
    for (auto row : SeasonRuleTableManager::Instance().FindAll().data()) {
        row.set_enabled(row.id() == 2u);
        switchedRules.push_back(std::move(row));
    }
    SeasonRuleTableManager::Instance().InstallSnapshot(MakeRuleSnapshot(switchedRules));
    ASSERT_TRUE(PlayerSeasonSystem::ValidateTables());
    EXPECT_EQ(PlayerSeasonSystem::ActiveSeasonId(nowMs), 2u);
    EXPECT_TRUE(PlayerSkillSystem::HasSkill(player, 15101));
    EXPECT_FALSE(PlayerSkillSystem::HasSkill(player, 15001));

    GetSeasonStateResponse s2Resp;
    ASSERT_EQ(PlayerSeasonSystem::GetState(player, nowMs, s2Resp), kSuccess);
    EXPECT_TRUE(s2Resp.state().available());
    EXPECT_EQ(s2Resp.state().season_id(), 2u);
    EXPECT_EQ(s2Resp.state().equipped_seal_id(), 201u);
    EXPECT_EQ(s2Resp.state().progress_points(), 0u);
    EXPECT_EQ(s2Resp.state().current_max_health_bps(), 0u);
    EXPECT_EQ(s2Resp.state().seals_size(), 4);
    EXPECT_EQ(s2Resp.state().season_skills_size(), 4);
    ASSERT_EQ(s2Resp.state().honors_size(), 10);
    EXPECT_EQ(s2Resp.state().honors(0).season_id(), 1u);
    EXPECT_TRUE(s2Resp.state().honors(0).unlocked()) << "S1 满级零数值纪念荣誉跨季永久留存";
    EXPECT_FALSE(s2Resp.state().honors(0).is_current_season());
    EXPECT_EQ(s2Resp.state().honors(1).season_id(), 2u);
    EXPECT_FALSE(s2Resp.state().honors(1).unlocked());
    EXPECT_TRUE(s2Resp.state().honors(1).is_current_season());

    // 4. 休赛期（全部关闭）仍展示全部十季荣誉墙与已解锁历史永久纪念荣誉
    for (auto& row : switchedRules) {
        row.set_enabled(false);
    }
    SeasonRuleTableManager::Instance().InstallSnapshot(MakeRuleSnapshot(switchedRules));
    GetSeasonStateResponse offResp;
    ASSERT_EQ(PlayerSeasonSystem::GetState(player, nowMs, offResp), kSuccess);
    EXPECT_FALSE(offResp.state().available());
    ASSERT_EQ(offResp.state().honors_size(), 10);
    EXPECT_EQ(offResp.state().honors(0).season_id(), 1u);
    EXPECT_TRUE(offResp.state().honors(0).unlocked());
}

TEST(SeasonRulesTest, InfiniteCycleResolutionBitmapAndResonanceBounds) {
    constexpr uint64_t kAnchorMs = 1800000000000ULL;
    constexpr uint64_t kPeriodMs = 28ULL * seasonrules::kMsPerDay;
    std::vector<seasonrules::RuleParams> pool;
    for (uint32_t s = 1; s <= 10; ++s) {
        auto r = GoodRuleParams();
        r.seasonId = s;
        r.startsAtMs = (s == 1u) ? kAnchorMs : 0u;
        r.endsAtMs = 0u;
        r.enabled = true;
        r.defaultSealId = s * 100u + 1u;
        r.cycleOrder = s;
        r.cycleDurationDays = 28u;
        pool.push_back(r);
    }
    EXPECT_EQ(seasonrules::ValidateSchedule(pool), nullptr);

    // 未到锚点不开启
    const auto before = seasonrules::ResolveActiveSeason(pool, kAnchorMs - 1u);
    EXPECT_FALSE(before.active);
    EXPECT_FALSE(before.invalidConfig);

    // 跨 22 届（超过 2 轮 10 季）精确轮换
    for (uint32_t term = 1; term <= 22; ++term) {
        const uint64_t t = kAnchorMs + static_cast<uint64_t>(term - 1u) * kPeriodMs + 1000ULL;
        const auto res = seasonrules::ResolveActiveSeason(pool, t);
        ASSERT_TRUE(res.active);
        EXPECT_FALSE(res.invalidConfig);
        EXPECT_EQ(res.seasonTerm, term);
        EXPECT_EQ(res.seasonId, ((term - 1u) % 10u) + 1u);
        EXPECT_EQ(res.cycleIndex, ((term - 1u) / 10u) + 1u);
        EXPECT_EQ(res.cyclePoolSize, 10u);
        EXPECT_EQ(res.termStartMs, kAnchorMs + static_cast<uint64_t>(term - 1u) * kPeriodMs);
        EXPECT_EQ(res.termEndMs, res.termStartMs + kPeriodMs);
    }

    // fail-closed：缺号 / 天数不一致 / 锚点为 0 均拒载
    auto gapPool = pool;
    gapPool[9].cycleOrder = 11;
    EXPECT_NE(seasonrules::ValidateSchedule(gapPool), nullptr);
    EXPECT_TRUE(seasonrules::ResolveActiveSeason(gapPool, kAnchorMs).invalidConfig);

    auto mismatchDays = pool;
    mismatchDays[3].cycleDurationDays = 14;
    EXPECT_NE(seasonrules::ValidateSchedule(mismatchDays), nullptr);

    auto zeroAnchor = pool;
    zeroAnchor[0].startsAtMs = 0;
    EXPECT_NE(seasonrules::ValidateSchedule(zeroAnchor), nullptr);

    // 动态位图支持 65+ 季扩容
    std::vector<uint64_t> words;
    EXPECT_TRUE(seasonrules::SetHonorBitVec(words, 1));
    EXPECT_FALSE(seasonrules::SetHonorBitVec(words, 1));
    EXPECT_TRUE(seasonrules::SetHonorBitVec(words, 64));
    EXPECT_TRUE(seasonrules::SetHonorBitVec(words, 65));
    EXPECT_TRUE(seasonrules::SetHonorBitVec(words, 130));
    EXPECT_EQ(words.size(), 3u);
    EXPECT_TRUE(seasonrules::IsHonorBitSet(words, 1));
    EXPECT_TRUE(seasonrules::IsHonorBitSet(words, 64));
    EXPECT_TRUE(seasonrules::IsHonorBitSet(words, 65));
    EXPECT_TRUE(seasonrules::IsHonorBitSet(words, 130));
    EXPECT_FALSE(seasonrules::IsHonorBitSet(words, 2));

    // 赛季印禁控命(3)/控抗(8) 与共鸣硬上限
    EXPECT_FALSE(seasonrules::ValidSealEffect(1, 101, 3, 500, 0, 1, 1, 0, 0));
    EXPECT_FALSE(seasonrules::ValidSealEffect(1, 101, 8, 500, 0, 1, 1, 0, 0));
    EXPECT_TRUE(seasonrules::ValidSealResonance(1, 15001, 1, 40));
    EXPECT_FALSE(seasonrules::ValidSealResonance(1, 15001, 1, 41));
    EXPECT_TRUE(seasonrules::ValidSealResonance(4, 15104, 5, 35));
    EXPECT_FALSE(seasonrules::ValidSealResonance(4, 15104, 5, 36));
    EXPECT_TRUE(seasonrules::ValidSealResonance(5, 15103, 6, 300));
    EXPECT_FALSE(seasonrules::ValidSealResonance(5, 15103, 6, 301));
    EXPECT_TRUE(seasonrules::ValidSealResonance(1, 15001, 0, 999)) << "resonance_kind=0 emergency disable";
}

TEST_F(PlayerSeasonSystemTest, InfiniteCycleTermResetRetroHonorCatchupAndRpc) {
    constexpr uint64_t kAnchorMs = 1800000000000ULL;
    constexpr uint64_t kPeriodMs = 28ULL * seasonrules::kMsPerDay;
    std::vector<SeasonRuleTable> cycleRules;
    for (auto row : SeasonRuleTableManager::Instance().FindAll().data()) {
        row.set_enabled(true);
        row.set_starts_at_ms(row.id() == 1u ? kAnchorMs : 0u);
        row.set_ends_at_ms(0u);
        row.set_cycle_order(row.id());
        row.set_cycle_duration_days(28u);
        cycleRules.push_back(std::move(row));
    }
    ASSERT_EQ(cycleRules.size(), 10u);
    SeasonRuleTableManager::Instance().InstallSnapshot(MakeRuleSnapshot(cycleRules));
    ASSERT_TRUE(PlayerSeasonSystem::ValidateTables());

    // Term 1 (S1): 玩家满 12/12 解锁 S1 永久徽章
    const uint64_t term1Now = kAnchorMs + 3600000ULL;
    auto& comp = tlsEcs.actorRegistry.get<PlayerSeasonComp>(player);
    BattleSettlementData pvpWin;
    pvpWin.set_battle_id(91001);
    pvpWin.set_player_id(10001);
    pvpWin.set_player_team_index(0);
    pvpWin.set_outcome(BATTLE_OUTCOME_SIDE_A_WIN);
    pvpWin.set_match_mode(match::MATCH_MODE_1V1);
    pvpWin.set_competitive_ranked(true);
    pvpWin.set_participated(true);
    pvpWin.set_total_rounds(4);

    for (int i = 0; i < 6; ++i) {
        PlayerSeasonComp cand;
        bool inc = false;
        seasonrules::BattleCreditDelta delta;
        ASSERT_EQ(PlayerSeasonSystem::PrepareBattleCredit(comp, pvpWin, term1Now, cand, inc, nullptr, &delta), kSuccess);
        ASSERT_TRUE(inc);
        EXPECT_EQ(delta.pointsAdded, 2u);
        EXPECT_EQ(delta.honorNewlyUnlocked, i == 5);
        comp.Swap(&cand);
    }
    EXPECT_TRUE(seasonrules::IsHonorBitSet(comp.unlocked_honor_words(), 1u));

    // SetRetroHonorTarget RPC(569): 拒绝已解锁(S1)、拒绝当前活跃季，成功切到 S7(庚金之季)
    {
        SetRetroHonorTargetRequest badReq;
        badReq.set_season_id(1u);
        SetRetroHonorTargetResponse badResp;
        PlayerSeasonSystem::SetRetroHonorTarget(player, term1Now, badReq, badResp);
        EXPECT_EQ(badResp.error_message().id(), static_cast<uint32_t>(kSeasonHonorTargetInvalid));

        SetRetroHonorTargetRequest s7Req;
        s7Req.set_season_id(7u);
        SetRetroHonorTargetResponse s7Resp;
        PlayerSeasonSystem::SetRetroHonorTarget(player, term1Now, s7Req, s7Resp);
        ASSERT_EQ(s7Resp.error_message().id(), 0u);
        EXPECT_EQ(s7Resp.state().retro_honor_target_season_id(), 7u);
        EXPECT_TRUE(s7Resp.state().retro_honor_target_explicit());
        EXPECT_TRUE(s7Resp.state().honors(6).is_retro_target());
    }

    // 在满级状态下再打 6 场排位胜(+2*6=12) -> 溢出全部流向 S7，第 6 场永久解锁 S7 徽章并自动顺延回 S2
    for (int i = 0; i < 6; ++i) {
        PlayerSeasonComp cand;
        bool inc = false;
        seasonrules::BattleCreditDelta delta;
        ASSERT_EQ(PlayerSeasonSystem::PrepareBattleCredit(comp, pvpWin, term1Now, cand, inc, nullptr, &delta), kSuccess);
        ASSERT_TRUE(inc);
        EXPECT_EQ(delta.pointsAdded, 0u);
        EXPECT_EQ(delta.retroHonorSeasonId, 7u);
        EXPECT_EQ(delta.retroHonorPointsAdded, 2u);
        EXPECT_EQ(delta.retroHonorProgressAfter, static_cast<uint32_t>((i + 1) * 2));
        EXPECT_EQ(delta.retroHonorNewlyUnlocked, i == 5);
        comp.Swap(&cand);
    }
    EXPECT_TRUE(seasonrules::IsHonorBitSet(comp.unlocked_honor_words(), 7u));
    EXPECT_EQ(comp.retro_honor_progress().count(7u), 0u);
    EXPECT_EQ(comp.retro_honor_target_season_id(), 0u);

    // 尝试再将已解锁的 S7 设为追忆目标 -> 返回 kSeasonHonorAlreadyUnlocked
    {
        SetRetroHonorTargetRequest dupReq;
        dupReq.set_season_id(7u);
        SetRetroHonorTargetResponse dupResp;
        PlayerSeasonSystem::SetRetroHonorTarget(player, term1Now, dupReq, dupResp);
        EXPECT_EQ(dupResp.error_message().id(), static_cast<uint32_t>(kSeasonHonorAlreadyUnlocked));
    }

    // 跳转到第 11 届（第 2 轮 S1）：轻进度重置为 0/12，S1 与 S7 永久徽章永不收回
    const uint64_t term11Now = kAnchorMs + 10ULL * kPeriodMs + 3600000ULL;
    GetSeasonStateResponse t11Resp;
    ASSERT_EQ(PlayerSeasonSystem::GetState(player, term11Now, t11Resp), kSuccess);
    EXPECT_EQ(t11Resp.state().season_id(), 1u);
    EXPECT_EQ(t11Resp.state().season_term(), 11u);
    EXPECT_EQ(t11Resp.state().cycle_index(), 2u);
    EXPECT_EQ(t11Resp.state().cycle_pool_size(), 10u);
    EXPECT_EQ(t11Resp.state().progress_points(), 0u);
    EXPECT_EQ(t11Resp.state().current_max_health_bps(), 0u);
    EXPECT_TRUE(t11Resp.state().honors(0).unlocked()) << "S1 永久徽章跨轮不收回";
    EXPECT_TRUE(t11Resp.state().honors(6).unlocked()) << "S7 追忆徽章跨轮不收回";
    EXPECT_EQ(t11Resp.state().retro_honor_target_season_id(), 2u) << "自动顺延首个未解锁往季 S2";

    // 第 11 届灵石追赶补满当届 12 点：绝不溢出至往季追忆
    ASSERT_EQ(CurrencySystem::AddCurrency(player, kCurrencyDiamond, 500), kSuccess);
    CatchupSeasonSealRequest catchReq;
    catchReq.set_client_request_id(880011);
    catchReq.set_season_id(1u);
    catchReq.set_points_to_buy(0u);
    catchReq.set_expected_currency_type(1u);
    catchReq.set_expected_total_price(120u);
    CatchupSeasonSealResponse catchResp;
    PlayerSeasonSystem::Catchup(player, term11Now, catchReq, catchResp);
    ASSERT_EQ(catchResp.error_message().id(), 0u);
    EXPECT_EQ(catchResp.added_points(), 12u);
    EXPECT_EQ(catchResp.state().progress_points(), 12u);
    EXPECT_EQ(comp.retro_honor_progress().size(), 0u) << "灵石追赶绝不允许给往季追忆加点";
}

TEST_F(PlayerSeasonSystemTest, WuxingRealmV2SixNodeBranchingEventsFairPresetAndCrossWeek) {
    const uint64_t nowMs = TimeSystem::NowMillisecondsUTC();
    constexpr uint64_t kOneWeekMs = 7ULL * 24ULL * 3600ULL * 1000ULL;

    // 1. 公平试炼模式非法预设必须拒收
    {
        StartWuxingTowerRunRequest badReq;
        badReq.set_use_free_preset(true);
        badReq.set_character_preset_id(999u);
        StartWuxingTowerRunResponse badResp;
        PlayerSeasonSystem::StartWuxingTowerRun(player, nowMs, badReq, badResp);
        EXPECT_NE(badResp.error_message().id(), 0u);
    }

    // 2. 开启公平 3x3 试炼 6 关 V2 轮次（人物 102 + 灵宠 202）
    StartWuxingTowerRunRequest startReq;
    startReq.set_use_free_preset(true);
    startReq.set_character_preset_id(102u);
    startReq.set_pet_preset_id(202u);
    StartWuxingTowerRunResponse startResp;
    PlayerSeasonSystem::StartWuxingTowerRun(player, nowMs, startReq, startResp);
    ASSERT_EQ(startResp.error_message().id(), 0u);
    ASSERT_TRUE(startResp.state().run_active());
    EXPECT_EQ(startResp.state().realm_version(), 2u);
    EXPECT_EQ(startResp.state().max_floors(), 6u);
    EXPECT_TRUE(startResp.state().use_free_preset());
    EXPECT_EQ(startResp.state().character_preset_id(), 102u);
    EXPECT_EQ(startResp.state().pet_preset_id(), 202u);
    EXPECT_EQ(startResp.state().current_node_kind(), turnbattle::wuxing::kRealmNodeNormal);

    auto& seasonComp = tlsEcs.actorRegistry.get<PlayerSeasonComp>(player);
    auto winNode = [&](uint32_t expectedFloor, uint32_t expectedDungeon, uint64_t stampMs, uint32_t rounds) {
        WuxingTowerBattleContext ctx;
        uint32_t charId = 0u, petId = 0u;
        ASSERT_EQ(PlayerSeasonSystem::PrepareWuxingTowerContext(player, stampMs, expectedDungeon, ctx, &charId, &petId), kSuccess);
        EXPECT_EQ(ctx.floor(), expectedFloor);
        EXPECT_EQ(ctx.realm_version(), 2u);
        EXPECT_TRUE(ctx.use_free_preset());
        EXPECT_EQ(charId, 102u);
        EXPECT_EQ(petId, 202u);

        BattleSettlementData settle;
        settle.set_battle_id(92000u + expectedFloor);
        settle.set_player_id(99001u);
        settle.set_player_team_index(0u);
        settle.set_match_mode(match::MATCH_MODE_PVE_SOLO);
        settle.set_outcome(BATTLE_OUTCOME_SIDE_A_WIN);
        settle.set_total_rounds(rounds);
        auto* ts = settle.mutable_tower_settlement();
        ts->set_week_key(ctx.week_key());
        ts->set_run_id(ctx.run_id());
        ts->set_floor(expectedFloor);
        ts->set_total_rounds(rounds);
        ts->set_realm_version(2u);
        ts->set_node_kind(ctx.node_kind());
        ts->set_use_free_preset(true);

        PlayerSeasonComp candidate;
        bool pts = false;
        bool towerChanged = false;
        ASSERT_EQ(PlayerSeasonSystem::PrepareBattleCredit(seasonComp, settle, stampMs, candidate, pts, &towerChanged), kSuccess);
        ASSERT_TRUE(towerChanged);
        seasonComp.Swap(&candidate);
        PlayerSeasonSystem::OnTowerSettlementApplied(player, seasonComp, stampMs);
    };

    // 第 1 关普通战胜利 -> 三选一奇策 -> 推进至第 2 关（待选分岔）
    winNode(1u, 101u, nowMs, 3u);
    GetWuxingTowerStateResponse st1;
    ASSERT_EQ(PlayerSeasonSystem::GetWuxingTowerState(player, nowMs, st1), kSuccess);
    ASSERT_EQ(st1.state().pending_offer_sigil_ids_size(), 3);
    EXPECT_TRUE(turnbattle::wuxing::IsValidRealmBoonId(st1.state().pending_offer_sigil_ids(0)));
    EXPECT_EQ(st1.state().weekly_leaderboard_size(), 0) << "公平模式严禁污染本人流派周榜";
    EXPECT_EQ(st1.state().weekly_leaderboard_preset_size(), 1) << "公平模式写入独立公平周榜";

    PickWuxingTowerSigilRequest pick1;
    pick1.set_expected_run_id(st1.state().run_id());
    pick1.set_sigil_id(st1.state().pending_offer_sigil_ids(0));
    PickWuxingTowerSigilResponse pick1Resp;
    PlayerSeasonSystem::PickWuxingTowerSigil(player, nowMs, pick1, pick1Resp);
    ASSERT_EQ(pick1Resp.error_message().id(), 0u);
    EXPECT_EQ(pick1Resp.state().current_floor(), 2u);
    EXPECT_EQ(pick1Resp.state().current_node_kind(), turnbattle::wuxing::kRealmNodeNeedBranch);

    // 未选分岔前禁止直接开战
    WuxingTowerBattleContext blockedCtx;
    EXPECT_NE(PlayerSeasonSystem::PrepareWuxingTowerContext(player, nowMs, 103u, blockedCtx), kSuccess);

    // 第 2 关选右路「奇遇事件」-> 道缘寻策直接获 1 枚灵品奇策并推进至第 3 关
    ChooseWuxingRealmBranchRequest br2;
    br2.set_expected_run_id(st1.state().run_id());
    br2.set_branch(turnbattle::wuxing::kRealmBranchSpecial);
    ChooseWuxingRealmBranchResponse br2Resp;
    PlayerSeasonSystem::ChooseWuxingRealmBranch(player, nowMs, br2, br2Resp);
    ASSERT_EQ(br2Resp.error_message().id(), 0u);
    EXPECT_EQ(br2Resp.state().current_node_kind(), turnbattle::wuxing::kRealmNodeEvent);
    EXPECT_EQ(br2Resp.state().pending_event_kind(), turnbattle::wuxing::kRealmEventEncounter);
    EXPECT_EQ(br2Resp.state().route_choice_mask(), 1u);

    ResolveWuxingRealmEventRequest ev2;
    ev2.set_expected_run_id(st1.state().run_id());
    ev2.set_option_index(1u);
    ResolveWuxingRealmEventResponse ev2Resp;
    PlayerSeasonSystem::ResolveWuxingRealmEvent(player, nowMs, ev2, ev2Resp);
    ASSERT_EQ(ev2Resp.error_message().id(), 0u);
    EXPECT_TRUE(turnbattle::wuxing::IsValidRealmBoonId(ev2Resp.granted_boon_id()));
    EXPECT_EQ(ev2Resp.state().current_floor(), 3u);
    EXPECT_EQ(ev2Resp.state().current_node_kind(), turnbattle::wuxing::kRealmNodeNormal);
    EXPECT_EQ(ev2Resp.state().active_sigil_ids_size(), 2);

    // 第 3 关跨越周一 05:00 进入下一周：在途进度必须完整保留，不得清空！
    const uint64_t nextWeekMs = nowMs + kOneWeekMs;
    GetWuxingTowerStateResponse stNextWeek;
    ASSERT_EQ(PlayerSeasonSystem::GetWuxingTowerState(player, nextWeekMs, stNextWeek), kSuccess);
    ASSERT_TRUE(stNextWeek.state().run_active()) << "跨周不得清空尚未打完的在途局";
    EXPECT_EQ(stNextWeek.state().current_floor(), 3u);
    EXPECT_EQ(stNextWeek.state().active_sigil_ids_size(), 2);
    EXPECT_EQ(stNextWeek.state().weekly_cleared_mask(), 0u) << "新周首通位图归零";

    // 跨周继续打通第 3 关 -> 选第 3 枚奇策 -> 第 4 关右路休整「奇策淬炼升品」-> 第 5 关精英 -> 第 6 关首领通关
    winNode(3u, 105u, nextWeekMs, 2u);
    GetWuxingTowerStateResponse st3;
    ASSERT_EQ(PlayerSeasonSystem::GetWuxingTowerState(player, nextWeekMs, st3), kSuccess);
    ASSERT_EQ(st3.state().pending_offer_sigil_ids_size(), 3);
    PickWuxingTowerSigilRequest pick3;
    pick3.set_expected_run_id(st3.state().run_id());
    pick3.set_sigil_id(st3.state().pending_offer_sigil_ids(0));
    PickWuxingTowerSigilResponse pick3Resp;
    PlayerSeasonSystem::PickWuxingTowerSigil(player, nextWeekMs, pick3, pick3Resp);
    ASSERT_EQ(pick3Resp.error_message().id(), 0u);
    EXPECT_EQ(pick3Resp.state().current_floor(), 4u);
    EXPECT_EQ(pick3Resp.state().current_node_kind(), turnbattle::wuxing::kRealmNodeNeedBranch);

    ChooseWuxingRealmBranchRequest br4;
    br4.set_expected_run_id(st3.state().run_id());
    br4.set_branch(turnbattle::wuxing::kRealmBranchSpecial);
    ChooseWuxingRealmBranchResponse br4Resp;
    PlayerSeasonSystem::ChooseWuxingRealmBranch(player, nextWeekMs, br4, br4Resp);
    ASSERT_EQ(br4Resp.error_message().id(), 0u);
    EXPECT_EQ(br4Resp.state().pending_event_kind(), turnbattle::wuxing::kRealmEventRest);

    ResolveWuxingRealmEventRequest ev4;
    ev4.set_expected_run_id(st3.state().run_id());
    ev4.set_option_index(1u); // 淬炼升品
    ResolveWuxingRealmEventResponse ev4Resp;
    PlayerSeasonSystem::ResolveWuxingRealmEvent(player, nextWeekMs, ev4, ev4Resp);
    ASSERT_EQ(ev4Resp.error_message().id(), 0u);
    EXPECT_TRUE(turnbattle::wuxing::IsValidRealmBoonId(ev4Resp.granted_boon_id()));
    EXPECT_EQ(ev4Resp.state().current_floor(), 5u);
    EXPECT_EQ(ev4Resp.state().current_node_kind(), turnbattle::wuxing::kRealmNodeElite);

    winNode(5u, 105u, nextWeekMs, 3u);
    GetWuxingTowerStateResponse st5;
    ASSERT_EQ(PlayerSeasonSystem::GetWuxingTowerState(player, nextWeekMs, st5), kSuccess);
    ASSERT_EQ(st5.state().pending_offer_sigil_ids_size(), 3);
    PickWuxingTowerSigilRequest pick5;
    pick5.set_expected_run_id(st5.state().run_id());
    pick5.set_sigil_id(st5.state().pending_offer_sigil_ids(0));
    PickWuxingTowerSigilResponse pick5Resp;
    PlayerSeasonSystem::PickWuxingTowerSigil(player, nextWeekMs, pick5, pick5Resp);
    ASSERT_EQ(pick5Resp.error_message().id(), 0u);
    EXPECT_EQ(pick5Resp.state().current_floor(), 6u);
    EXPECT_EQ(pick5Resp.state().current_node_kind(), turnbattle::wuxing::kRealmNodeBoss);

    winNode(6u, 107u, nextWeekMs, 4u);
    GetWuxingTowerStateResponse stDone;
    ASSERT_EQ(PlayerSeasonSystem::GetWuxingTowerState(player, nextWeekMs, stDone), kSuccess);
    EXPECT_FALSE(stDone.state().run_active());
    EXPECT_EQ(stDone.state().best_rounds_preset(), 12u) << "3+2+3+4 = 12 回合写入个人永久公平最速";
    EXPECT_EQ(stDone.state().weekly_leaderboard_preset_size(), 0) << "上周旧局跨周完结绝不污染新周榜";

    // 新周开一轮打到第 3 关拿到 2 枚奇策写榜，再放弃重开打第 1 关（0 奇策）：单调防倒退守卫绝不覆盖旧的高分与奇策构筑
    StartWuxingTowerRunResponse newWeekRun;
    PlayerSeasonSystem::StartWuxingTowerRun(player, nextWeekMs, startReq, newWeekRun);
    ASSERT_EQ(newWeekRun.error_message().id(), 0u);
    winNode(1u, 101u, nextWeekMs, 2u);
    GetWuxingTowerStateResponse stNw1;
    ASSERT_EQ(PlayerSeasonSystem::GetWuxingTowerState(player, nextWeekMs, stNw1), kSuccess);
    ASSERT_EQ(stNw1.state().weekly_leaderboard_preset_size(), 1);
    PickWuxingTowerSigilRequest nwPick1;
    nwPick1.set_expected_run_id(stNw1.state().run_id());
    nwPick1.set_sigil_id(stNw1.state().pending_offer_sigil_ids(0));
    PickWuxingTowerSigilResponse nwPick1Resp;
    PlayerSeasonSystem::PickWuxingTowerSigil(player, nextWeekMs, nwPick1, nwPick1Resp);
    ASSERT_EQ(nwPick1Resp.error_message().id(), 0u);
    ChooseWuxingRealmBranchRequest nwBr2;
    nwBr2.set_expected_run_id(stNw1.state().run_id());
    nwBr2.set_branch(turnbattle::wuxing::kRealmBranchElite);
    ChooseWuxingRealmBranchResponse nwBr2Resp;
    PlayerSeasonSystem::ChooseWuxingRealmBranch(player, nextWeekMs, nwBr2, nwBr2Resp);
    ASSERT_EQ(nwBr2Resp.error_message().id(), 0u);
    winNode(2u, 103u, nextWeekMs, 2u);
    GetWuxingTowerStateResponse stNw2;
    ASSERT_EQ(PlayerSeasonSystem::GetWuxingTowerState(player, nextWeekMs, stNw2), kSuccess);
    ASSERT_EQ(stNw2.state().weekly_leaderboard_preset_size(), 1);
    EXPECT_EQ(stNw2.state().weekly_leaderboard_preset(0).best_floor(), 2u);
    ASSERT_EQ(stNw2.state().weekly_leaderboard_preset(0).sigil_ids_size(), 1);
    const uint32_t savedBestBoon = stNw2.state().weekly_leaderboard_preset(0).sigil_ids(0);

    // 同一周放弃后再开新轮仅打通第 1 关（此时无奇策），榜单必须保留第 2 关成绩与已选奇策
    AbandonWuxingTowerRunRequest abandonReq;
    abandonReq.set_expected_run_id(stNw2.state().run_id());
    AbandonWuxingTowerRunResponse abandonResp;
    PlayerSeasonSystem::AbandonWuxingTowerRun(player, nextWeekMs, abandonReq, abandonResp);
    ASSERT_EQ(abandonResp.error_message().id(), 0u);
    StartWuxingTowerRunResponse rerunResp;
    PlayerSeasonSystem::StartWuxingTowerRun(player, nextWeekMs, startReq, rerunResp);
    ASSERT_EQ(rerunResp.error_message().id(), 0u);
    winNode(1u, 101u, nextWeekMs, 1u);
    GetWuxingTowerStateResponse stRerun;
    ASSERT_EQ(PlayerSeasonSystem::GetWuxingTowerState(player, nextWeekMs, stRerun), kSuccess);
    ASSERT_EQ(stRerun.state().weekly_leaderboard_preset_size(), 1);
    EXPECT_EQ(stRerun.state().weekly_leaderboard_preset(0).best_floor(), 2u);
    ASSERT_EQ(stRerun.state().weekly_leaderboard_preset(0).sigil_ids_size(), 1);
    EXPECT_EQ(stRerun.state().weekly_leaderboard_preset(0).sigil_ids(0), savedBestBoon)
        << "低层重开局绝不允许覆盖本周最高层数的上榜奇策构筑";
}

// ── 五行幻境：一局的推进、抽策、周榜与存档 ──────────────────────────────────

namespace {

constexpr uint64_t kRealmNowMs = 1798027200000ULL; // 2026-12-23T12:00:00Z，这一周的第三天

class WuxingRealmTest : public PlayerSeasonSystemTest {
protected:
    void SetUp() override {
        PlayerSeasonSystemTest::SetUp();
        published.clear();
        PlayerSeasonSystem::SetRealmLeaderboardPublishForTest(
            [](uint32_t, const WuxingTowerLeaderboardEntry& entry) { published.push_back(entry); });
    }

    void TearDown() override {
        PlayerSeasonSystem::SetRealmLeaderboardPublishForTest(nullptr);
        PlayerSeasonSystemTest::TearDown();
    }

    WuxingTowerCompState& Tower() const {
        return *tlsEcs.actorRegistry.get<PlayerSeasonComp>(player).mutable_wuxing_tower();
    }

    WuxingTowerStateSnapshot State(uint64_t nowMs = kRealmNowMs) const {
        GetWuxingTowerStateResponse response;
        EXPECT_EQ(PlayerSeasonSystem::GetWuxingTowerState(player, nowMs, response), kSuccess);
        return response.state();
    }

    // 本人流派周榜从第 1 名往下的名字。
    std::vector<std::string> BoardNames(uint64_t nowMs = kRealmNowMs) const {
        std::vector<std::string> names;
        const auto state = State(nowMs);
        for (const auto& entry : state.weekly_leaderboard()) {
            names.push_back(entry.player_name());
        }
        return names;
    }

    uint32_t Start(uint64_t nowMs = kRealmNowMs, bool useFreePreset = false) const {
        StartWuxingTowerRunRequest request;
        request.set_use_free_preset(useFreePreset);
        StartWuxingTowerRunResponse response;
        PlayerSeasonSystem::StartWuxingTowerRun(player, nowMs, request, response);
        return response.has_error_message() ? response.error_message().id() : static_cast<uint32_t>(kSuccess);
    }

    uint32_t Abandon(uint64_t nowMs = kRealmNowMs) const {
        AbandonWuxingTowerRunRequest request;
        request.set_expected_run_id(Tower().run_id());
        AbandonWuxingTowerRunResponse response;
        PlayerSeasonSystem::AbandonWuxingTowerRun(player, nowMs, request, response);
        return response.has_error_message() ? response.error_message().id() : static_cast<uint32_t>(kSuccess);
    }

    uint32_t Pick(uint32_t boonId) const {
        PickWuxingTowerSigilRequest request;
        request.set_expected_run_id(Tower().run_id());
        request.set_sigil_id(boonId);
        PickWuxingTowerSigilResponse response;
        PlayerSeasonSystem::PickWuxingTowerSigil(player, kRealmNowMs, request, response);
        return response.has_error_message() ? response.error_message().id() : static_cast<uint32_t>(kSuccess);
    }

    uint32_t PickFirst() const {
        const auto& offers = Tower().pending_offer_sigil_ids();
        return Pick(offers.empty() ? 0u : offers.Get(0));
    }

    uint32_t Branch(uint32_t branch) const {
        ChooseWuxingRealmBranchRequest request;
        request.set_expected_run_id(Tower().run_id());
        request.set_branch(branch);
        ChooseWuxingRealmBranchResponse response;
        PlayerSeasonSystem::ChooseWuxingRealmBranch(player, kRealmNowMs, request, response);
        return response.has_error_message() ? response.error_message().id() : static_cast<uint32_t>(kSuccess);
    }

    uint32_t Resolve(uint32_t optionIndex) const {
        ResolveWuxingRealmEventRequest request;
        request.set_expected_run_id(Tower().run_id());
        request.set_option_index(optionIndex);
        ResolveWuxingRealmEventResponse response;
        PlayerSeasonSystem::ResolveWuxingRealmEvent(player, kRealmNowMs, request, response);
        return response.has_error_message() ? response.error_message().id() : static_cast<uint32_t>(kSuccess);
    }

    uint32_t Reroll(uint32_t runId, std::vector<uint32_t>& offers, bool dryRun = false) const {
        return PlayerSeasonSystem::RerollWuxingTowerOffersByAd(player, runId, offers, dryRun);
    }

    // 按开战上下文拼一份「打赢当前这一关」的结算。
    BattleSettlementData WonSettlement(uint32_t rounds = 3u) const {
        WuxingTowerBattleContext context;
        const uint32_t dungeonId =
            turnbattle::wuxing::RealmNodeDungeonId(Tower().current_floor(), Tower().current_node_kind());
        EXPECT_EQ(PlayerSeasonSystem::PrepareWuxingTowerContext(player, kRealmNowMs, dungeonId, context), kSuccess);
        BattleSettlementData settlement;
        settlement.set_battle_id(93000u + context.floor());
        settlement.set_player_id(99001u);
        settlement.set_match_mode(match::MATCH_MODE_PVE_SOLO);
        settlement.set_outcome(BATTLE_OUTCOME_SIDE_A_WIN);
        settlement.set_total_rounds(rounds);
        auto* echo = settlement.mutable_tower_settlement();
        echo->set_week_key(context.week_key());
        echo->set_run_id(context.run_id());
        echo->set_floor(context.floor());
        echo->set_total_rounds(rounds);
        return settlement;
    }

    // 落一份结算，回「它有没有推进这一局」。
    bool Settle(const BattleSettlementData& settlement) const {
        auto& comp = tlsEcs.actorRegistry.get<PlayerSeasonComp>(player);
        PlayerSeasonComp candidate;
        bool pointsIncreased = false;
        bool towerChanged = false;
        EXPECT_EQ(PlayerSeasonSystem::PrepareBattleCredit(comp, settlement, kRealmNowMs, candidate, pointsIncreased,
                                                          &towerChanged),
                  kSuccess);
        comp.Swap(&candidate);
        if (towerChanged) {
            PlayerSeasonSystem::OnTowerSettlementApplied(player, comp, kRealmNowMs);
        }
        return towerChanged;
    }

    // 另一名玩家的本周成绩上榜（本人流派）。
    static void PublishRival(uint64_t playerId, uint32_t floor, uint64_t achievedMs) {
        const auto rival = tlsEcs.actorRegistry.create();
        tlsEcs.actorRegistry.emplace<PlayerGuidComp>(rival).value = playerId;
        auto& tower = *tlsEcs.actorRegistry.emplace<PlayerSeasonComp>(rival).mutable_wuxing_tower();
        tower.set_week_key(seasonrules::WeekIndexAt(kRealmNowMs));
        tower.mutable_weekly_best_self()->set_floor(floor);
        tower.mutable_weekly_best_self()->set_achieved_ms(achievedMs);
        PlayerSeasonSystem::RepublishRealmLeaderboards(rival, kRealmNowMs);
        tlsEcs.actorRegistry.destroy(rival);
    }

    static inline std::vector<WuxingTowerLeaderboardEntry> published;
};

} // namespace

// 有一局没打完时不许直接再开：面板还没拿到最新状态就点了开局，打到一半的局不能被冲掉。要重开先放弃。
TEST_F(WuxingRealmTest, StartIsRefusedWhileARunIsInProgress) {
    const uint64_t nextWeekMs = kRealmNowMs + seasonrules::kMsPerWeek;
    ASSERT_EQ(Start(), kSuccess);
    ASSERT_TRUE(Settle(WonSettlement()));
    const std::string before = Tower().SerializeAsString();
    EXPECT_EQ(Start(), kInvalidParameter);
    EXPECT_EQ(Start(nextWeekMs, /*useFreePreset=*/true), kInvalidParameter) << "换了周、换了模式也一样";
    EXPECT_EQ(Tower().SerializeAsString(), before);

    // 放弃只清这一局，本周的首通与最好成绩留着；换了周才归零。
    ASSERT_EQ(Abandon(), kSuccess);
    EXPECT_FALSE(State().run_active());
    EXPECT_EQ(State().weekly_cleared_mask(), 1u);
    EXPECT_EQ(State().weekly_best_floor(), 1u);
    EXPECT_EQ(State(nextWeekMs).weekly_cleared_mask(), 0u);
    EXPECT_EQ(State(nextWeekMs).weekly_best_floor(), 0u);

    // 规则改版后，旧版本的在途局作废：看不到、打不了，直接开新的。
    ASSERT_EQ(Start(), kSuccess);
    const uint64_t runId = Tower().run_id();
    Tower().set_realm_version(turnbattle::wuxing::kRealmV2Version - 1u);
    EXPECT_FALSE(State().run_active());
    WuxingTowerBattleContext context;
    EXPECT_NE(PlayerSeasonSystem::PrepareWuxingTowerContext(player, kRealmNowMs, 101u, context), kSuccess);
    EXPECT_EQ(Start(), kSuccess);
    EXPECT_EQ(Tower().run_id(), runId + 1u);
}

// 结算对不上眼前这一局这一关的一律不认：输了、逃了、别的局、别的关、重复投递。
TEST_F(WuxingRealmTest, SettlementThatDoesNotMatchTheCurrentNodeIsIgnored) {
    ASSERT_EQ(Start(), kSuccess);
    WuxingTowerBattleContext context;
    EXPECT_EQ(PlayerSeasonSystem::PrepareWuxingTowerContext(player, kRealmNowMs, 999u, context), kInvalidParameter);
    const auto won = WonSettlement();
    const std::string before = Tower().SerializeAsString();
    const auto ignored = [&](const std::function<void(BattleSettlementData&)>& change) {
        auto settlement = won;
        change(settlement);
        return !Settle(settlement) && Tower().SerializeAsString() == before;
    };
    EXPECT_TRUE(ignored([](auto& s) { s.set_outcome(BATTLE_OUTCOME_SIDE_B_WIN); }));
    EXPECT_TRUE(ignored([](auto& s) { s.set_fled(true); }));
    EXPECT_TRUE(ignored([](auto& s) { s.mutable_tower_settlement()->set_run_id(s.tower_settlement().run_id() + 1u); }));
    EXPECT_TRUE(ignored([](auto& s) { s.mutable_tower_settlement()->set_floor(2u); }));
    EXPECT_TRUE(ignored([](auto& s) { s.mutable_tower_settlement()->set_week_key(1u); }));
    EXPECT_TRUE(published.empty());

    ASSERT_TRUE(Settle(won));
    EXPECT_FALSE(Settle(won)) << "同一份结算再来一次";
    EXPECT_EQ(Tower().run_total_rounds(), 3u);
    EXPECT_EQ(published.size(), 1u);
    EXPECT_NE(PlayerSeasonSystem::PrepareWuxingTowerContext(player, kRealmNowMs, 101u, context), kSuccess)
        << "三选一没选完不能开下一关";
}

// 第 2 关奇遇「五行悟道」给三选一，选完才去下一关；第 4 关休整「同源寻策」偏向持有最多的五行。
TEST_F(WuxingRealmTest, EnlightenmentAndSameElementSearchOfferNewBoons) {
    using namespace turnbattle::wuxing;
    ASSERT_EQ(Start(), kSuccess);
    ASSERT_TRUE(Settle(WonSettlement()));
    EXPECT_NE(Pick(999u), kSuccess) << "不在三枚候选里";
    ASSERT_EQ(PickFirst(), kSuccess);
    const uint32_t owned = Tower().active_sigil_ids(0);
    EXPECT_NE(Resolve(1u), kSuccess) << "还没选分岔，没有事件可抉择";
    EXPECT_NE(Branch(3u), kSuccess);
    ASSERT_EQ(Branch(kRealmBranchSpecial), kSuccess);
    EXPECT_NE(Branch(kRealmBranchElite), kSuccess) << "选过的分岔不能改";
    EXPECT_NE(Resolve(3u), kSuccess);

    ASSERT_EQ(Resolve(2u), kSuccess);
    EXPECT_EQ(Tower().current_floor(), 2u);
    const auto enlightened = State().pending_offer_sigil_ids();
    EXPECT_EQ(enlightened.size(), 3);
    EXPECT_EQ(std::count(enlightened.begin(), enlightened.end(), owned), 0);
    EXPECT_NE(Resolve(2u), kSuccess) << "同一个事件不能抉择两次";
    ASSERT_EQ(PickFirst(), kSuccess);
    ASSERT_EQ(Tower().current_floor(), 3u);

    ASSERT_TRUE(Settle(WonSettlement()));
    ASSERT_EQ(PickFirst(), kSuccess);
    ASSERT_EQ(Branch(kRealmBranchSpecial), kSuccess);
    // 手上两金一木：金系只剩 603 没拿，寻策必出它，拿到就凑齐三金共鸣。
    Tower().clear_active_sigil_ids();
    for (const uint32_t boonId : {kBoonMetalBreakRefund, kBoonMetalCritSplash, kBoonWoodDotSpread}) {
        Tower().add_active_sigil_ids(boonId);
    }
    ASSERT_EQ(Resolve(2u), kSuccess);
    ASSERT_EQ(Pick(kBoonMetalFirstPierce), kSuccess);
    EXPECT_EQ(State().active_resonance_element(), kElementMetal);
    EXPECT_EQ(State().current_floor(), 5u);
}

// 看广告换一批：三枚全换新、抽法与这一关本来的一致、每局一次；预检不动存档。
TEST_F(WuxingRealmTest, AdRerollSwapsAllThreeOncePerRun) {
    std::vector<uint32_t> rerolled;
    EXPECT_NE(Reroll(0u, rerolled), kSuccess) << "没有在途局";
    for (int run = 0; run < 40; ++run) {
        SCOPED_TRACE(run);
        ASSERT_EQ(Start(), kSuccess);
        const auto runId = static_cast<uint32_t>(Tower().run_id());
        EXPECT_NE(Reroll(runId, rerolled), kSuccess) << "没有待选的奇策";
        ASSERT_TRUE(Settle(WonSettlement()));
        const auto original = Tower().pending_offer_sigil_ids();
        const std::string saved = Tower().SerializeAsString();
        ASSERT_EQ(Reroll(0u, rerolled, /*dryRun=*/true), kSuccess);
        EXPECT_NE(Reroll(runId + 1u, rerolled), kSuccess) << "别的局";
        EXPECT_EQ(Tower().SerializeAsString(), saved);
        EXPECT_FALSE(State().ad_reroll_used());

        ASSERT_EQ(Reroll(runId, rerolled), kSuccess);
        EXPECT_TRUE(State().ad_reroll_used());
        EXPECT_EQ(rerolled.size(), 3u);
        for (const uint32_t boonId : rerolled) {
            EXPECT_EQ(std::count(original.begin(), original.end(), boonId), 0);
            EXPECT_LE(turnbattle::wuxing::FindRealmBoon(boonId).rarity, 2u) << "第 1 关普通战不出仙品，换一批也一样";
        }
        EXPECT_EQ(Reroll(runId, rerolled), kRewardedAdDailyLimitReached);
        ASSERT_EQ(Abandon(), kSuccess);
    }
}

// 抽策跟着开局时随机生成、只留在存档里的种子走：同一份存档怎么重放都一样，换一局就换一个种子。
TEST_F(WuxingRealmTest, OffersFollowTheSavedRunSeed) {
    ASSERT_EQ(Start(), kSuccess);
    const uint64_t firstSeed = Tower().run_seed();
    const auto settlement = WonSettlement();
    const auto& comp = tlsEcs.actorRegistry.get<PlayerSeasonComp>(player);
    PlayerSeasonComp restored;
    ASSERT_TRUE(restored.ParseFromString(comp.SerializeAsString()));
    ASSERT_TRUE(Settle(settlement));

    PlayerSeasonComp replayed;
    bool pointsIncreased = false;
    ASSERT_EQ(PlayerSeasonSystem::PrepareBattleCredit(restored, settlement, kRealmNowMs, replayed, pointsIncreased),
              kSuccess);
    EXPECT_EQ(replayed.SerializeAsString(), comp.SerializeAsString());

    ASSERT_EQ(Abandon(), kSuccess);
    ASSERT_EQ(Start(), kSuccess);
    EXPECT_NE(Tower().run_seed(), firstSeed);
}

// 周榜的条目只由存档生成：进程重启、Redis 丢了数据、改了名字之后，打开面板就补回去；没变就不重复发。
TEST_F(WuxingRealmTest, LeaderboardEntryIsRebuiltFromTheSave) {
    using Names = std::vector<std::string>;
    auto& profile = tlsEcs.actorRegistry.emplace<PlayerProfileComp>(player);
    profile.set_name("青岚");
    ASSERT_EQ(Start(), kSuccess);
    EXPECT_EQ(BoardNames(), Names{});
    ASSERT_TRUE(Settle(WonSettlement()));
    ASSERT_EQ(published.size(), 1u);
    EXPECT_EQ(published.back().achieved_ms(), kRealmNowMs);

    PlayerSeasonSystem::ResetTowerLeaderboardForTest();
    EXPECT_EQ(BoardNames(), Names{"青岚"});
    EXPECT_EQ(published.size(), 2u);
    EXPECT_EQ(BoardNames(), Names{"青岚"});
    EXPECT_EQ(published.size(), 2u);

    profile.set_name("云栖");
    PlayerSeasonSystem::RepublishRealmLeaderboards(player, kRealmNowMs); // 改名成功时调
    ASSERT_EQ(published.size(), 3u);
    EXPECT_EQ(published.back().player_name(), "云栖");
    profile.set_name("听泉");
    EXPECT_EQ(BoardNames(), Names{"听泉"}) << "改名那一下没发出去，开面板照样补上";
    EXPECT_EQ(published.size(), 4u);

    // 换了周，上周的成绩不再上榜。
    const uint64_t nextWeekMs = kRealmNowMs + seasonrules::kMsPerWeek;
    EXPECT_EQ(BoardNames(nextWeekMs), Names{});
    PlayerSeasonSystem::RepublishRealmLeaderboards(player, nextWeekMs);
    EXPECT_EQ(published.size(), 4u);
}

// 每张榜只留前 20 名，一样好的先达成的在前；够不着前 20 的人打开面板不会反复补发。
TEST_F(WuxingRealmTest, LeaderboardKeepsTopTwentyEarliestFirst) {
    ASSERT_EQ(Start(), kSuccess);
    ASSERT_TRUE(Settle(WonSettlement()));
    for (uint64_t i = 0; i < 20; ++i) {
        PublishRival(/*playerId=*/900u - i, /*floor=*/2u, kRealmNowMs + i * 1000u);
    }
    published.clear();
    const auto state = State();
    ASSERT_EQ(state.weekly_leaderboard_size(), 20);
    for (int i = 0; i < 20; ++i) {
        EXPECT_EQ(state.weekly_leaderboard(i).player_id(), 900u - static_cast<uint64_t>(i));
        EXPECT_EQ(state.weekly_leaderboard(i).rank(), static_cast<uint32_t>(i) + 1u);
    }
    EXPECT_TRUE(published.empty());
}

TEST_F(PlayerSeasonSystemTest, BatchB3_WarehousePetSquadAndBookmarkExpansions) {
    constexpr uint64_t kNowMs = 1800000100000ULL;
    auto& petComp = tlsEcs.actorRegistry.emplace<PlayerPetComp>(player);
    auto* p1 = petComp.add_pets();
    p1->set_pet_id(9001u);
    p1->set_pet_table_id(6u);
    p1->set_level(10u);
    auto* p2 = petComp.add_pets();
    p2->set_pet_id(9002u);
    p2->set_pet_table_id(6u);
    p2->set_level(10u);

    ASSERT_EQ(CurrencySystem::AddCurrency(player, kCurrencyBindDiamond, 999u, TX_GM_GRANT), kSuccess);
    ASSERT_EQ(CurrencySystem::AddCurrency(player, kCurrencyDiamond, 100u, TX_GM_GRANT), kSuccess); // 500 + 100 = 600

    // 1. 仓库扩容（格数与价格读 UtilityExpandRule，绝不扣绑石，同键幂等，最多到 300 格）
    const auto warehouseOffer = [this] {
        BagInfo info;
        EXPECT_EQ(PlayerBagSystem::BuildSnapshot(player, kWarehouse, info), kSuccess);
        return std::pair{info.next_expand_slots(), info.next_expand_price_diamond()};
    };
    EXPECT_EQ(warehouseOffer(), std::pair(utility_expand_samples::kWarehouseSlots, utility_expand_samples::kWarehousePrice));
    ExpandBagCapacityRequest bagReq;
    bagReq.set_client_request_id(83001u);
    bagReq.set_bag_type(kWarehouse);
    bagReq.set_expected_capacity(200u);
    bagReq.set_expected_price_diamond(utility_expand_samples::kWarehousePrice);
    ExpandBagCapacityResponse bagResp;
    PlayerBagSystem::ExpandCapacity(player, bagReq, bagResp);
    ASSERT_EQ(bagResp.error_message().id(), 0u);
    EXPECT_FALSE(bagResp.replayed());
    EXPECT_EQ(bagResp.new_capacity(), 230u);
    EXPECT_EQ(bagResp.spent_diamond(), utility_expand_samples::kWarehousePrice);
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyDiamond), 530u);
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyBindDiamond), 999u);

    // 同键重放幂等不双扣
    ExpandBagCapacityResponse bagReplay;
    PlayerBagSystem::ExpandCapacity(player, bagReq, bagReplay);
    ASSERT_EQ(bagReplay.error_message().id(), 0u);
    EXPECT_TRUE(bagReplay.replayed());
    EXPECT_EQ(bagReplay.new_capacity(), 230u);
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyDiamond), 530u);

    // 最后一次只补到 300 格；到顶后两项报价都是 0。
    auto& warehouseBag = tlsEcs.actorRegistry.get<PlayerBagsComp>(player).bags[kWarehouse];
    warehouseBag.ExpandCapacity(60u);
    EXPECT_EQ(warehouseOffer(), std::pair(10u, utility_expand_samples::kWarehousePrice));
    warehouseBag.ExpandCapacity(10u);
    EXPECT_EQ(warehouseOffer(), std::pair(0u, uint64_t{0}));

    // 2. 灵宠编队快捷预设：默认 2 套免费，第 3 套未解锁拒，解锁后保存并测试放生/交易自动过滤死引用
    SavePetSquadPresetRequest saveLocked;
    saveLocked.set_slot_id(3u);
    saveLocked.set_tag(2u);
    saveLocked.add_pet_ids(9001u);
    SavePetSquadPresetResponse saveLockedResp;
    PetSystem::SaveSquadPreset(player, saveLocked, saveLockedResp);
    EXPECT_EQ(saveLockedResp.error_message().id(), kPetSquadSlotLocked);

    PetListInfo petOffer;
    ASSERT_EQ(PetSystem::BuildList(player, petOffer), kSuccess);
    const uint64_t petSlotPrice = petOffer.next_squad_slot_price_diamond();
    EXPECT_EQ(petSlotPrice, utility_expand_samples::kPetSquadSlotPrice);
    UnlockPetSquadPresetSlotRequest unlockPet;
    unlockPet.set_client_request_id(83002u);
    unlockPet.set_expected_unlocked_slots(2u);
    unlockPet.set_expected_price_diamond(petSlotPrice);
    UnlockPetSquadPresetSlotResponse unlockPetResp;
    PetSystem::UnlockSquadPresetSlot(player, unlockPet, unlockPetResp);
    ASSERT_EQ(unlockPetResp.error_message().id(), 0u);
    EXPECT_EQ(unlockPetResp.unlocked_slots(), 3u);
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyDiamond), 450u);

    SavePetSquadPresetRequest saveOk;
    saveOk.set_slot_id(3u);
    saveOk.set_tag(2u);
    saveOk.add_pet_ids(9001u);
    saveOk.add_pet_ids(9002u);
    SavePetSquadPresetResponse saveOkResp;
    PetSystem::SaveSquadPreset(player, saveOk, saveOkResp);
    ASSERT_EQ(saveOkResp.error_message().id(), 0u);
    ASSERT_EQ(saveOkResp.pets().squad_presets_size(), 1);
    EXPECT_EQ(saveOkResp.pets().squad_presets(0).pet_ids_size(), 2);

    // 模拟宠物 9002 被移出后，BuildList 自动过滤失效引用
    petComp.mutable_pets()->DeleteSubrange(1, 1);
    PetListInfo listAfter;
    ASSERT_EQ(PetSystem::BuildList(player, listAfter), kSuccess);
    ASSERT_EQ(listAfter.squad_presets_size(), 1);
    ASSERT_EQ(listAfter.squad_presets(0).pet_ids_size(), 1);
    EXPECT_EQ(listAfter.squad_presets(0).pet_ids(0), 9001u);

    // 3. 战报配装收藏夹扩容（12 -> 24，支持 pin_replay 与第 13 条收藏）
    GetSeasonStateResponse seasonOffer;
    ASSERT_EQ(PlayerSeasonSystem::GetState(player, kNowMs, seasonOffer), kSuccess);
    EXPECT_EQ(seasonOffer.state().next_saved_build_expand_price_diamond(), utility_expand_samples::kSavedBuildPrice);
    ExpandSavedBuildSlotsRequest bmExpand;
    bmExpand.set_client_request_id(83003u);
    bmExpand.set_expected_capacity(12u);
    bmExpand.set_expected_price_diamond(utility_expand_samples::kSavedBuildPrice);
    ExpandSavedBuildSlotsResponse bmExpandResp;
    PlayerSeasonSystem::ExpandSavedBuildSlots(player, kNowMs, bmExpand, bmExpandResp);
    ASSERT_EQ(bmExpandResp.error_message().id(), 0u);
    EXPECT_EQ(bmExpandResp.new_capacity(), 24u);
    EXPECT_EQ(bmExpandResp.state().saved_build_capacity(), 24u);
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyDiamond), 360u);

    for (int i = 0; i < 13; ++i) {
        SaveBattleBuildBookmarkRequest bmReq;
        bmReq.mutable_bookmark()->set_title("配装" + std::to_string(i + 1));
        bmReq.mutable_bookmark()->set_source_battle_id(70001u + static_cast<uint64_t>(i));
        bmReq.mutable_bookmark()->set_formation_id(1u);
        bmReq.mutable_bookmark()->set_pin_replay(true);
        SaveBattleBuildBookmarkResponse bmResp;
        PlayerSeasonSystem::SaveBattleBuildBookmark(player, kNowMs, bmReq, bmResp);
        ASSERT_EQ(bmResp.error_message().id(), 0u) << "第 " << (i + 1) << " 条应成功写入扩容后的 24 格收藏夹";
        EXPECT_TRUE(bmResp.saved().pin_replay());
    }
}

// 价目缺行(或价格填 0)= 不卖:报价发 0,而且客户端跟着报 0 也不能白送。
TEST_F(PlayerSeasonSystemTest, BatchB3_ExpansionsWithoutPriceAreRefusedNotFree) {
    constexpr uint64_t kNowMs = 1800000100000ULL;
    utility_expand_samples::InstallNothingForSale();
    tlsEcs.actorRegistry.emplace<PlayerPetComp>(player);

    BagInfo warehouse;
    ASSERT_EQ(PlayerBagSystem::BuildSnapshot(player, kWarehouse, warehouse), kSuccess);
    EXPECT_EQ(warehouse.next_expand_slots(), 0u);
    EXPECT_EQ(warehouse.next_expand_price_diamond(), 0u);
    ExpandBagCapacityRequest bagReq;
    bagReq.set_client_request_id(83011u);
    bagReq.set_bag_type(kWarehouse);
    bagReq.set_expected_capacity(200u);
    ExpandBagCapacityResponse bagResp;
    PlayerBagSystem::ExpandCapacity(player, bagReq, bagResp);
    EXPECT_EQ(bagResp.error_message().id(), kBagExpandPriceChanged);
    EXPECT_EQ(bagResp.new_capacity(), 200u);

    UnlockPetSquadPresetSlotRequest petReq;
    petReq.set_client_request_id(83012u);
    petReq.set_expected_unlocked_slots(2u);
    UnlockPetSquadPresetSlotResponse petResp;
    PetSystem::UnlockSquadPresetSlot(player, petReq, petResp);
    EXPECT_EQ(petResp.error_message().id(), kPetSquadPriceChanged);
    EXPECT_EQ(petResp.unlocked_slots(), 2u);

    ExpandSavedBuildSlotsRequest buildReq;
    buildReq.set_client_request_id(83013u);
    buildReq.set_expected_capacity(12u);
    ExpandSavedBuildSlotsResponse buildResp;
    PlayerSeasonSystem::ExpandSavedBuildSlots(player, kNowMs, buildReq, buildResp);
    EXPECT_EQ(buildResp.error_message().id(), kSeasonBuildBookmarkPriceChanged);
    EXPECT_EQ(buildResp.new_capacity(), 12u);

    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyDiamond), 500u);
}

TEST_F(PlayerSeasonSystemTest, BookmarkTitleRejectsUninjectedFilterAndReservedTokenPrefix) {
    constexpr uint64_t kNowMs = 1760000000000ULL;

    // 1. 空标题自动回退为服务端默认令牌，不走玩家自定义名过滤。
    {
        schemename::SetNameFilter({});
        SaveBattleBuildBookmarkRequest req;
        req.mutable_bookmark()->set_formation_id(1u);
        SaveBattleBuildBookmarkResponse resp;
        PlayerSeasonSystem::SaveBattleBuildBookmark(player, kNowMs, req, resp);
        ASSERT_EQ(resp.error_message().id(), 0u);
        EXPECT_EQ(resp.saved().title(), localization::Encode(localization::kServerBookmarkDefaultTitle));
    }

    // 2. 非空自定义标题在未注入内容安全过滤器时 fail-closed 返回 kServiceUnavailable。
    {
        schemename::SetNameFilter({});
        SaveBattleBuildBookmarkRequest req;
        req.mutable_bookmark()->set_title("高伤速攻");
        req.mutable_bookmark()->set_formation_id(1u);
        SaveBattleBuildBookmarkResponse resp;
        PlayerSeasonSystem::SaveBattleBuildBookmark(player, kNowMs + 1, req, resp);
        EXPECT_EQ(resp.error_message().id(), static_cast<uint32_t>(kServiceUnavailable));
    }

    // 3. 即使已注入过滤器，也禁止以 "@@i18n:" 开头防伪造令牌。
    {
        schemename::SetNameFilter([](std::string_view) { return true; });
        SaveBattleBuildBookmarkRequest req;
        req.mutable_bookmark()->set_title("@@i18n:202001");
        req.mutable_bookmark()->set_formation_id(1u);
        SaveBattleBuildBookmarkResponse resp;
        PlayerSeasonSystem::SaveBattleBuildBookmark(player, kNowMs + 2, req, resp);
        EXPECT_EQ(resp.error_message().id(), static_cast<uint32_t>(kInvalidParameter));
    }
}

TEST_F(PlayerSeasonSystemTest, WuxingAffinityNewbieFreeSwitchSilverUnlockAndLoadoutSync) {
    namespace wuxing = turnbattle::wuxing;
    constexpr uint64_t kNowMs = 1760000000000ULL;

    // 1. 创角门派 1（破军）默认本命五行为 5=土、1=阳势；20 级新手期返回 0x1F 全部免费可切
    GetSeasonStateResponse initState;
    ASSERT_EQ(PlayerSeasonSystem::GetState(player, kNowMs, initState), kSuccess);
    EXPECT_EQ(initState.state().wuxing_element(), wuxing::kElementEarth);
    EXPECT_EQ(initState.state().yinyang_stance(), wuxing::kStanceYang);
    EXPECT_EQ(initState.state().unlocked_wuxing_mask(), wuxing::kAllWuxingElementsMask);
    EXPECT_EQ(initState.state().wuxing_unlock_cost_gold(), 0ULL);

    // 2. <30 级期间改选本命五行为 3=水、2=阴势：0 银两消耗，且升至 35 级后仅保留最后选定的 3=水 1 位，防 29 级点亮全 5 位套利
    const uint64_t goldBeforeNewbie = CurrencySystem::GetBalance(player, kCurrencyGold);
    {
        ConfigureWuxingAffinityRequest req;
        req.set_wuxing_element(wuxing::kElementWater);
        req.set_yinyang_stance(wuxing::kStanceYin);
        ConfigureWuxingAffinityResponse resp;
        PlayerSeasonSystem::ConfigureWuxingAffinity(player, kNowMs, req, resp);
        ASSERT_EQ(resp.error_message().id(), 0u);
        EXPECT_EQ(resp.gold_spent(), 0ULL);
        EXPECT_EQ(resp.wuxing_element(), wuxing::kElementWater);
        EXPECT_EQ(resp.yinyang_stance(), wuxing::kStanceYin);
    }
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyGold), goldBeforeNewbie);

    // 3. 升至 35 级：仅 3=水 已参悟；首次参悟 1=金 优先扣绑定银两（1200 绑银 + 800 流通银两 = 2000 银两）
    tlsEcs.actorRegistry.get<LevelComp>(player).set_level(35);
    ASSERT_EQ(CurrencySystem::DeductCurrency(player, kCurrencyGold, static_cast<int64_t>(goldBeforeNewbie - 1000)), kSuccess);
    ASSERT_EQ(CurrencySystem::AddCurrency(player, kCurrencyBindGold, 1200), kSuccess);
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyBindGold), 1200u);
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyGold), 1000u);

    {
        ConfigureWuxingAffinityRequest req;
        req.set_wuxing_element(wuxing::kElementMetal);
        req.set_yinyang_stance(wuxing::kStanceYang);
        ConfigureWuxingAffinityResponse resp;
        PlayerSeasonSystem::ConfigureWuxingAffinity(player, kNowMs, req, resp);
        ASSERT_EQ(resp.error_message().id(), 0u);
        EXPECT_EQ(resp.gold_spent(), wuxing::kWuxingUnlockCostGold);
        EXPECT_EQ(resp.wuxing_element(), wuxing::kElementMetal);
        EXPECT_EQ(resp.yinyang_stance(), wuxing::kStanceYang);
        EXPECT_EQ(resp.unlocked_wuxing_mask(),
                  wuxing::WuxingElementBit(wuxing::kElementWater) | wuxing::WuxingElementBit(wuxing::kElementMetal));
    }
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyBindGold), 0u);
    EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyGold), 200u);

    // 4. 余额仅剩 200 银两时参悟未解锁的 4=火 拒回 kAttributeGoldNotEnough；同五行拨阴阳与切回已参悟 3=水 均 0 银两
    {
        ConfigureWuxingAffinityRequest failReq;
        failReq.set_wuxing_element(wuxing::kElementFire);
        ConfigureWuxingAffinityResponse failResp;
        PlayerSeasonSystem::ConfigureWuxingAffinity(player, kNowMs, failReq, failResp);
        EXPECT_EQ(failResp.error_message().id(), static_cast<uint32_t>(kAttributeGoldNotEnough));
        EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyGold), 200u);

        ConfigureWuxingAffinityRequest dialReq;
        dialReq.set_yinyang_stance(wuxing::kStanceYin);
        ConfigureWuxingAffinityResponse dialResp;
        PlayerSeasonSystem::ConfigureWuxingAffinity(player, kNowMs, dialReq, dialResp);
        ASSERT_EQ(dialResp.error_message().id(), 0u);
        EXPECT_EQ(dialResp.gold_spent(), 0ULL);
        EXPECT_EQ(dialResp.yinyang_stance(), wuxing::kStanceYin);

        ConfigureWuxingAffinityRequest backReq;
        backReq.set_wuxing_element(wuxing::kElementWater);
        ConfigureWuxingAffinityResponse backResp;
        PlayerSeasonSystem::ConfigureWuxingAffinity(player, kNowMs, backReq, backResp);
        ASSERT_EQ(backResp.error_message().id(), 0u);
        EXPECT_EQ(backResp.gold_spent(), 0ULL);
        EXPECT_EQ(backResp.wuxing_element(), wuxing::kElementWater);
    }

    // 5. 战斗中禁止切换（kSeasonInBattle）
    tlsEcs.actorRegistry.emplace<InBattleComp>(player).set_battle_id(777);
    {
        ConfigureWuxingAffinityRequest req;
        req.set_yinyang_stance(wuxing::kStanceYang);
        ConfigureWuxingAffinityResponse resp;
        PlayerSeasonSystem::ConfigureWuxingAffinity(player, kNowMs, req, resp);
        EXPECT_EQ(resp.error_message().id(), static_cast<uint32_t>(kSeasonInBattle));
    }
    tlsEcs.actorRegistry.remove<InBattleComp>(player);

    // 6. 绑入 7 套战法流派方案：方案 1 绑 1=阳金，方案 2 绑 3=阴水，切换方案 0 银两一键联动；绑定未参悟的 4=火 拒回
    ListSkillsResponse book;
    ASSERT_EQ(PlayerSkillSystem::BuildSkillBook(player, book), kSuccess);
    uint64_t ver = book.loadout().state_version();
    {
        SaveSkillLoadoutRequest badSave;
        badSave.set_scheme_id(1u);
        badSave.set_state_version(ver);
        badSave.set_request_id("req-wuxing-locked-fire-0001");
        badSave.set_wuxing_element(wuxing::kElementFire);
        SaveSkillLoadoutResponse badResp;
        PlayerSkillSystem::SaveLoadout(player, badSave, badResp);
        EXPECT_EQ(badResp.error_message().id(), static_cast<uint32_t>(kInvalidParameter));

        SaveSkillLoadoutRequest s1;
        s1.set_scheme_id(1u);
        s1.set_state_version(ver);
        s1.set_request_id("req-wuxing-scheme1-metal-01");
        s1.set_wuxing_element(wuxing::kElementMetal);
        s1.set_yinyang_stance(wuxing::kStanceYang);
        SaveSkillLoadoutResponse r1;
        PlayerSkillSystem::SaveLoadout(player, s1, r1);
        ASSERT_EQ(r1.error_message().id(), 0u);
        ver = r1.state().loadout().state_version();
        EXPECT_EQ(PlayerSeasonSystem::EffectiveWuxingElement(player), wuxing::kElementMetal);
        EXPECT_EQ(PlayerSeasonSystem::EffectiveYinYangStance(player), wuxing::kStanceYang);

        SaveSkillLoadoutRequest s2;
        s2.set_scheme_id(2u);
        s2.set_state_version(ver);
        s2.set_request_id("req-wuxing-scheme2-water-02");
        s2.set_wuxing_element(wuxing::kElementWater);
        s2.set_yinyang_stance(wuxing::kStanceYin);
        SaveSkillLoadoutResponse r2;
        PlayerSkillSystem::SaveLoadout(player, s2, r2);
        ASSERT_EQ(r2.error_message().id(), 0u);
        ver = r2.state().loadout().state_version();
        EXPECT_EQ(PlayerSeasonSystem::EffectiveWuxingElement(player), wuxing::kElementWater);
        EXPECT_EQ(PlayerSeasonSystem::EffectiveYinYangStance(player), wuxing::kStanceYin);

        SwitchSkillLoadoutRequest sw1;
        sw1.set_scheme_id(1u);
        sw1.set_state_version(ver);
        sw1.set_request_id("req-wuxing-switch-back-s1-03");
        SwitchSkillLoadoutResponse swResp;
        PlayerSkillSystem::SwitchLoadout(player, sw1, swResp);
        ASSERT_EQ(swResp.error_message().id(), 0u);
        EXPECT_EQ(PlayerSeasonSystem::EffectiveWuxingElement(player), wuxing::kElementMetal);
        EXPECT_EQ(PlayerSeasonSystem::EffectiveYinYangStance(player), wuxing::kStanceYang);
        EXPECT_EQ(CurrencySystem::GetBalance(player, kCurrencyGold), 200u);
    }
}
