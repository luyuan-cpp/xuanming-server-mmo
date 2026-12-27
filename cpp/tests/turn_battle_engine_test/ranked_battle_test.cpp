// 论剑首发 V1 回合引擎回归测试：临时竞技宠、同速 SplitMix64 确定性决胜、回合上限平局与有效参与事实。

#include <gtest/gtest.h>

#include <cstdint>
#include <initializer_list>
#include <map>
#include <memory>
#include <utility>

#include "memory_battle_data_provider.h"
#include "system/turn_battle_engine.h"
#include "table/proto/tip/common_error_tip.pb.h"
#include "table/proto/tip/match_error_tip.pb.h"
#include "table/proto/tip/skill_error_tip.pb.h"

namespace {

using turnbattle::TurnBattleEngine;

BattleAction Attack(uint64_t targetId) {
    BattleAction action;
    action.set_action_type(BATTLE_ACTION_ATTACK);
    action.set_target_id(targetId);
    return action;
}

BattleAction Defend() {
    BattleAction action;
    action.set_action_type(BATTLE_ACTION_DEFEND);
    return action;
}

BattleAction Flee() {
    BattleAction action;
    action.set_action_type(BATTLE_ACTION_FLEE);
    return action;
}

CreateBattleRequest MakeRanked1v1Request(uint64_t seed, uint32_t battleConfigId = 5) {
    CreateBattleRequest req;
    req.set_battle_id(77001);
    req.set_battle_config_id(battleConfigId);
    req.set_match_mode(6);  // MATCH_MODE_PVP_TEAM
    req.set_seed(seed);
    auto* rctx = req.mutable_ranked_context();
    rctx->set_season_id(1);
    rctx->set_season_key("s1");
    rctx->set_rank_generation(1);
    rctx->set_rule_version(1);
    rctx->set_team_size(1);
    rctx->set_use_free_preset(true);

    for (const uint64_t pid : {uint64_t{101}, uint64_t{201}}) {
        auto* p = req.add_players();
        p->set_player_id(pid);
        p->set_team_index(pid == 101 ? 0 : 1);
        p->set_player_name(pid == 101 ? "Alpha" : "Beta");
        p->set_level(30);
        p->set_max_health(5000);
        p->set_max_mana(1000);
        p->mutable_base_attributes()->set_health(5000);
        p->mutable_base_attributes()->set_mana(1000);
        p->mutable_base_attributes()->set_speed(200);
        p->set_physical_attack(300);
        p->set_magic_attack(300);
        p->set_defense(100);

        auto* pet = p->add_pets();
        pet->set_pet_id(0);
        pet->set_competitive_temporary(true);
        pet->set_owner_player_id(pid);
        pet->set_pet_table_id(12);
        pet->set_combat_pet_table_id(12);
        pet->set_pet_name("DefaultPet");
        pet->set_level(30);
        pet->set_max_health(2000);
        pet->set_max_mana(600);
        pet->mutable_base_attributes()->set_health(2000);
        pet->mutable_base_attributes()->set_mana(600);
        pet->mutable_base_attributes()->set_speed(180);
        pet->set_physical_attack(200);
        pet->set_magic_attack(200);
        pet->set_defense(80);
    }
    return req;
}

TEST(RankedBattleTest, TemporaryCompetitivePetAllowedInRankedAndOmittedFromSettlement) {
    auto data = std::make_shared<MemoryBattleDataProvider>();
    auto req = MakeRanked1v1Request(42);
    TurnBattleEngine engine(data);
    ASSERT_TRUE(engine.Initialize(req));

    const auto state = engine.BuildStateSnapshot();
    int tempPets = 0;
    for (const auto& actor : state.actors()) {
        if (actor.actor_type() == BATTLE_ACTOR_TYPE_PET) {
            EXPECT_EQ(actor.pet_id(), 0u);
            EXPECT_TRUE(actor.competitive_temporary());
            EXPECT_NE(actor.actor_id() & turnbattle::kEngineLocalActorIdFlag, 0u);
            ++tempPets;
        }
    }
    EXPECT_EQ(tempPets, 2);

    engine.MarkPlayerEntered(101);
    engine.MarkPlayerEntered(201);
    engine.SubmitAction(101, Defend());
    engine.SubmitAction(201, Defend());
    engine.ResolveCurrentRound();

    const auto settlement = engine.BuildSettlement(101);
    EXPECT_TRUE(settlement.competitive_ranked());
    EXPECT_EQ(settlement.season_id(), 1u);
    EXPECT_EQ(settlement.ranked_rule_version(), 1u);
    EXPECT_TRUE(settlement.participated());
    EXPECT_EQ(settlement.pets_size(), 0);
}

TEST(RankedBattleTest, TemporaryCompetitivePetRejectedInNonRankedBattle) {
    auto data = std::make_shared<MemoryBattleDataProvider>();
    auto req = MakeRanked1v1Request(42);
    req.clear_ranked_context();
    TurnBattleEngine engine(data);
    EXPECT_FALSE(engine.Initialize(req));
}

TEST(RankedBattleTest, MirrorSpeedTieBreakFairAcrossSeedsAndDeterministicReplay) {
    auto data = std::make_shared<MemoryBattleDataProvider>();
    int first101 = 0;
    int first201 = 0;
    for (uint64_t seed = 1; seed <= 64; ++seed) {
        auto req = MakeRanked1v1Request(seed);
        req.mutable_players(0)->clear_pets();
        req.mutable_players(1)->clear_pets();
        TurnBattleEngine engine(data);
        ASSERT_TRUE(engine.Initialize(req));
        engine.SubmitAction(101, Defend());
        engine.SubmitAction(201, Defend());
        engine.ResolveCurrentRound();
        ASSERT_EQ(engine.LastActionOrder().size(), 2u);
        if (engine.LastActionOrder()[0] == 101) {
            ++first101;
        } else if (engine.LastActionOrder()[0] == 201) {
            ++first201;
        }
    }
    EXPECT_GT(first101, 0);
    EXPECT_GT(first201, 0);

    // 同种子同指令逐回合完全一致（确定性回放）
    auto req = MakeRanked1v1Request(987654321ULL);
    TurnBattleEngine a(data);
    TurnBattleEngine b(data);
    ASSERT_TRUE(a.Initialize(req));
    ASSERT_TRUE(b.Initialize(req));
    for (int r = 0; r < 3; ++r) {
        a.SubmitAction(101, Attack(201));
        a.SubmitAction(201, Attack(101));
        b.SubmitAction(101, Attack(201));
        b.SubmitAction(201, Attack(101));
        const auto ra = a.ResolveCurrentRound();
        const auto rb = b.ResolveCurrentRound();
        EXPECT_EQ(ra.SerializeAsString(), rb.SerializeAsString());
        EXPECT_EQ(a.LastActionOrder(), b.LastActionOrder());
    }
}

TEST(RankedBattleTest, RankedMaxRoundsEndsInDraw) {
    auto data = std::make_shared<MemoryBattleDataProvider>();
    auto& dungeon = data->AddDungeon(5);
    dungeon.set_id(5);
    dungeon.set_time_limit(18);  // 18s -> 3 logical rounds
    dungeon.set_max_team_size(5);

    auto req = MakeRanked1v1Request(17, 5);
    req.mutable_players(0)->clear_pets();
    req.mutable_players(1)->clear_pets();
    TurnBattleEngine engine(data);
    ASSERT_TRUE(engine.Initialize(req));
    for (int r = 0; r < 3; ++r) {
        engine.SubmitAction(101, Defend());
        engine.SubmitAction(201, Defend());
        engine.ResolveCurrentRound();
    }
    EXPECT_EQ(engine.Outcome(), BATTLE_OUTCOME_DRAW);
}

TEST(RankedBattleTest, RankedDefaultRoundCapOverridesTimeLimitFallbackAndAllowsExplicitOverride) {
    // 1. Dungeon 5 未填 round_limit 且 time_limit=720（换算 120 回合）时，正式排位默认收敛到 20 回合判平
    {
        auto data = std::make_shared<MemoryBattleDataProvider>();
        auto& dungeon = data->AddDungeon(5);
        dungeon.set_id(5);
        dungeon.set_time_limit(720);
        dungeon.set_max_team_size(5);

        auto req = MakeRanked1v1Request(21, 5);
        req.mutable_players(0)->clear_pets();
        req.mutable_players(1)->clear_pets();
        TurnBattleEngine engine(data);
        ASSERT_TRUE(engine.Initialize(req));
        for (int r = 0; r < 19; ++r) {
            engine.SubmitAction(101, Defend());
            engine.SubmitAction(201, Defend());
            engine.ResolveCurrentRound();
            EXPECT_EQ(engine.Outcome(), BATTLE_OUTCOME_ONGOING);
        }
        engine.SubmitAction(101, Defend());
        engine.SubmitAction(201, Defend());
        engine.ResolveCurrentRound();
        EXPECT_EQ(engine.Outcome(), BATTLE_OUTCOME_DRAW);
    }

    // 2. 显式配置 Dungeon.round_limit=25 时尊重表值，不强行压回 20 回合
    {
        auto data = std::make_shared<MemoryBattleDataProvider>();
        auto& dungeon = data->AddDungeon(5);
        dungeon.set_id(5);
        dungeon.set_round_limit(25);
        dungeon.set_time_limit(720);
        dungeon.set_max_team_size(5);

        auto req = MakeRanked1v1Request(22, 5);
        req.mutable_players(0)->clear_pets();
        req.mutable_players(1)->clear_pets();
        TurnBattleEngine engine(data);
        ASSERT_TRUE(engine.Initialize(req));
        for (int r = 0; r < 24; ++r) {
            engine.SubmitAction(101, Defend());
            engine.SubmitAction(201, Defend());
            engine.ResolveCurrentRound();
            EXPECT_EQ(engine.Outcome(), BATTLE_OUTCOME_ONGOING);
        }
        engine.SubmitAction(101, Defend());
        engine.SubmitAction(201, Defend());
        engine.ResolveCurrentRound();
        EXPECT_EQ(engine.Outcome(), BATTLE_OUTCOME_DRAW);
    }
}

TEST(RankedBattleTest, ParticipationFactsCoverManualAutoNoOpportunityFledAndAfk) {
    auto data = std::make_shared<MemoryBattleDataProvider>();

    // 1. 显式自动 vs AFK
    {
        auto req = MakeRanked1v1Request(11);
        req.mutable_players(0)->clear_pets();
        req.mutable_players(1)->clear_pets();
        TurnBattleEngine engine(data);
        ASSERT_TRUE(engine.Initialize(req));
        engine.MarkPlayerEntered(101);
        engine.MarkPlayerEntered(201);
        ASSERT_EQ(engine.SetActorAuto(101, true), kSuccess);
        // 201 既不提交也不开自动 -> AFK
        engine.ResolveCurrentRound();

        const auto f101 = engine.BuildParticipationFact(101);
        EXPECT_TRUE(f101.entered_room());
        EXPECT_TRUE(f101.explicit_auto_enabled());
        EXPECT_TRUE(engine.DidPlayerParticipate(101));

        const auto f201 = engine.BuildParticipationFact(201);
        EXPECT_TRUE(f201.entered_room());
        EXPECT_FALSE(f201.manual_action_accepted());
        EXPECT_FALSE(f201.explicit_auto_enabled());
        EXPECT_FALSE(f201.no_action_opportunity());
        EXPECT_FALSE(engine.DidPlayerParticipate(201));
    }

    // 2. 进房后首次可操作前即阵亡 -> no_action_opportunity=true, participated=true
    {
        auto req = MakeRanked1v1Request(12);
        req.mutable_players(0)->clear_pets();
        req.mutable_players(1)->clear_pets();
        req.mutable_players(0)->mutable_base_attributes()->set_speed(500);
        req.mutable_players(0)->set_physical_attack(50000);
        req.mutable_players(1)->mutable_base_attributes()->set_health(10);
        req.mutable_players(1)->set_max_health(10);
        req.mutable_players(1)->mutable_base_attributes()->set_speed(100);

        TurnBattleEngine engine(data);
        ASSERT_TRUE(engine.Initialize(req));
        engine.MarkPlayerEntered(101);
        engine.MarkPlayerEntered(201);
        engine.SubmitAction(101, Attack(201));
        engine.ResolveCurrentRound();
        EXPECT_EQ(engine.Outcome(), BATTLE_OUTCOME_SIDE_A_WIN);

        const auto f201 = engine.BuildParticipationFact(201);
        EXPECT_TRUE(f201.entered_room());
        EXPECT_TRUE(f201.no_action_opportunity());
        EXPECT_TRUE(engine.DidPlayerParticipate(201));
        EXPECT_TRUE(engine.BuildSettlement(201).participated());
    }

    // 3. 未进房直接阵亡 -> participated=false
    {
        auto req = MakeRanked1v1Request(13);
        req.mutable_players(0)->clear_pets();
        req.mutable_players(1)->clear_pets();
        req.mutable_players(0)->mutable_base_attributes()->set_speed(500);
        req.mutable_players(0)->set_physical_attack(50000);
        req.mutable_players(1)->mutable_base_attributes()->set_health(10);
        req.mutable_players(1)->set_max_health(10);
        req.mutable_players(1)->mutable_base_attributes()->set_speed(100);

        TurnBattleEngine engine(data);
        ASSERT_TRUE(engine.Initialize(req));
        engine.MarkPlayerEntered(101);
        engine.SubmitAction(101, Attack(201));
        engine.ResolveCurrentRound();
        EXPECT_FALSE(engine.DidPlayerParticipate(201));
    }

    // 4. PVP 禁止逃跑（拒绝 FLEE 指令）且未提交任何有效行动/未开自动 -> participated=false
    {
        auto req = MakeRanked1v1Request(14);
        req.mutable_players(0)->clear_pets();
        req.mutable_players(1)->clear_pets();
        TurnBattleEngine engine(data);
        ASSERT_TRUE(engine.Initialize(req));
        engine.MarkPlayerEntered(101);
        engine.MarkPlayerEntered(201);
        EXPECT_EQ(engine.ValidateAction(101, Defend()), kSuccess);
        engine.SubmitAction(101, Defend());
        EXPECT_NE(engine.ValidateAction(201, Flee()), kSuccess);
        EXPECT_FALSE(engine.SubmitAction(201, Flee()));
        engine.ResolveCurrentRound();
        EXPECT_TRUE(engine.DidPlayerParticipate(101));
        EXPECT_FALSE(engine.DidPlayerParticipate(201));
        EXPECT_FALSE(engine.BuildSettlement(201).participated());
    }
}

TEST(RankedBattleTest, SelfGrownRankedUsesPermanentPetAndRejectsTemporaryPet) {
    auto data = std::make_shared<MemoryBattleDataProvider>();
    // 正式自养会武（season_id=1, use_free_preset=false）拒绝免费临时宠
    auto badReq = MakeRanked1v1Request(51);
    badReq.mutable_ranked_context()->set_use_free_preset(false);
    TurnBattleEngine badEngine(data);
    EXPECT_FALSE(badEngine.Initialize(badReq));

    // 携带真实永久宠（pet_id != 0, competitive_temporary=false）正常开局并产出正式排位结算
    auto req = MakeRanked1v1Request(52);
    req.mutable_ranked_context()->set_use_free_preset(false);
    req.mutable_players(0)->mutable_pets(0)->set_pet_id(9001);
    req.mutable_players(0)->mutable_pets(0)->set_competitive_temporary(false);
    req.mutable_players(1)->mutable_pets(0)->set_pet_id(9002);
    req.mutable_players(1)->mutable_pets(0)->set_competitive_temporary(false);
    TurnBattleEngine engine(data);
    ASSERT_TRUE(engine.Initialize(req));
    EXPECT_TRUE(engine.IsRankedBattle());
    EXPECT_FALSE(engine.UsesFreePreset());

    engine.MarkPlayerEntered(101);
    engine.MarkPlayerEntered(201);
    engine.SubmitAction(101, Defend());
    engine.SubmitAction(201, Defend());
    engine.ResolveCurrentRound();

    const auto s = engine.BuildSettlement(101);
    EXPECT_TRUE(s.competitive_ranked());
    EXPECT_FALSE(s.use_free_preset());
    EXPECT_EQ(s.season_id(), 1u);
    EXPECT_EQ(s.pets_size(), 1);
    EXPECT_EQ(s.pets(0).pet_id(), 9001u);
}

TEST(RankedBattleTest, EntertainmentFreePresetAllowsTemporaryPetWithoutRankedSeason) {
    auto data = std::make_shared<MemoryBattleDataProvider>();
    // 免费预设娱乐场（如物法易势 5V5 / 护卫救援）：season_id=0, use_free_preset=true
    auto req = MakeRanked1v1Request(53);
    req.set_match_mode(8);  // MATCH_MODE_POLARITY_5V5
    req.mutable_ranked_context()->set_season_id(0);
    req.mutable_ranked_context()->set_use_free_preset(true);

    TurnBattleEngine engine(data);
    ASSERT_TRUE(engine.Initialize(req));
    EXPECT_FALSE(engine.IsRankedBattle());
    EXPECT_TRUE(engine.UsesFreePreset());

    engine.MarkPlayerEntered(101);
    engine.MarkPlayerEntered(201);
    engine.SubmitAction(101, Defend());
    engine.SubmitAction(201, Defend());
    engine.ResolveCurrentRound();

    const auto s = engine.BuildSettlement(101);
    EXPECT_FALSE(s.competitive_ranked());
    EXPECT_TRUE(s.use_free_preset());
    EXPECT_EQ(s.season_id(), 0u);
    EXPECT_EQ(s.pets_size(), 0);
}

TEST(RankedBattleTest, PrimaryTargetFocusBonusAppliesIn1v1CompetitivePvpAndMarksEvent) {
    auto data = std::make_shared<MemoryBattleDataProvider>();
    auto& dungeon = data->AddDungeon(5);
    dungeon.set_id(5);
    dungeon.set_round_limit(20);
    dungeon.set_time_limit(720);
    dungeon.set_max_team_size(5);

    auto& sk = data->AddSkill(10002);
    sk.set_id(10002);
    sk.set_battle_model(1);
    sk.set_ability_kind(1);
    sk.set_caster_mask(3);
    sk.set_unlock_level(1);
    sk.set_max_rank(10);
    sk.set_max_targets(5);
    sk.set_pet_max_targets(2);
    sk.set_damage_type(1);  // physical
    sk.set_attack_multiplier(1.0);
    sk.set_target_team(1);  // enemy
    sk.add_skill_type(turnbattle::kSkillTypeBitGeneral);
    sk.add_effect(100020);
    data->SetSkillDamage(10002, 200.0);
    auto& bf = data->AddBuff(100020);
    bf.set_id(100020);
    bf.set_battle_op(1);   // Damage
    bf.set_value_basis(1); // PhysicalAttack
    bf.set_ratio(1.0);

    auto req = MakeRanked1v1Request(77, 5);
    req.set_match_mode(7);  // MATCH_MODE_PVP_TEAM
    req.mutable_players(0)->add_skill_table_ids(10002);
    (*req.mutable_players(0)->mutable_skill_ranks())[10002] = 1;
    // 让对手人物与对手宝宝拥有相同防御，便于精确比对显式主目标 +20% 凝锋伤害。
    req.mutable_players(1)->set_defense(100);
    req.mutable_players(1)->mutable_pets(0)->set_defense(100);

    TurnBattleEngine focusEngine(data);
    ASSERT_TRUE(focusEngine.Initialize(req));
    uint64_t enemyPetActorId = 0;
    for (const auto snapshot = focusEngine.BuildStateSnapshot(); const auto& actor : snapshot.actors()) {
        if (actor.actor_type() == BATTLE_ACTOR_TYPE_PET && actor.team_index() == 1) {
            enemyPetActorId = actor.actor_id();
        }
    }
    ASSERT_NE(enemyPetActorId, 0u);

    BattleAction cast;
    cast.set_action_type(BATTLE_ACTION_SKILL);
    cast.set_skill_table_id(10002);
    cast.set_target_id(201);  // 显式点选敌方人物为主目标
    focusEngine.SubmitAction(101, cast);
    focusEngine.SubmitAction(201, Attack(101));
    for (const auto snapshot = focusEngine.BuildStateSnapshot(); const auto& actor : snapshot.actors()) {
        if (actor.actor_type() == BATTLE_ACTOR_TYPE_PET) {
            focusEngine.SubmitActorAction(actor.owner_player_id(), actor.actor_id(), Attack(actor.team_index() == 0 ? 201 : 101));
        }
    }
    const auto res = focusEngine.ResolveCurrentRound();
    uint64_t primaryDmg = 0;
    uint64_t secondaryDmg = 0;
    bool primaryMarked = false;
    bool secondaryMarked = false;
    for (const auto& ev : res.events()) {
        if (ev.event_type() == BATTLE_EVENT_DAMAGE && ev.source_id() == 101 && ev.skill_table_id() == 10002) {
            if (ev.target_id() == 201) {
                primaryDmg = ev.value();
                primaryMarked = ev.is_primary_focus();
            } else if (ev.target_id() == enemyPetActorId) {
                secondaryDmg = ev.value();
                secondaryMarked = ev.is_primary_focus();
            }
        }
    }
    EXPECT_GT(primaryDmg, 0u);
    EXPECT_GT(secondaryDmg, 0u);
    EXPECT_TRUE(primaryMarked);
    EXPECT_FALSE(secondaryMarked);
    EXPECT_GT(primaryDmg, secondaryDmg);
    EXPECT_NEAR(static_cast<double>(primaryDmg), static_cast<double>(secondaryDmg) * 1.20, 2.0);
}

TEST(RankedBattleTest, SuddenDeathEscalationBoostsDamageAndReducesHealAndShieldFromRound13) {
    auto data = std::make_shared<MemoryBattleDataProvider>();
    auto& dungeon = data->AddDungeon(5);
    dungeon.set_id(5);
    dungeon.set_round_limit(20);
    dungeon.set_time_limit(720);
    dungeon.set_max_team_size(5);

    auto& healSk = data->AddSkill(10010);
    healSk.set_id(10010);
    healSk.set_battle_model(1);
    healSk.set_ability_kind(1);
    healSk.set_caster_mask(3);
    healSk.set_unlock_level(1);
    healSk.set_max_rank(10);
    healSk.set_max_targets(7);
    healSk.set_target_team(2);  // ally
    healSk.add_skill_type(turnbattle::kSkillTypeBitGeneral);
    healSk.add_effect(100100);
    auto& healBf = data->AddBuff(100100);
    healBf.set_id(100100);
    healBf.set_battle_op(2);  // Heal
    healBf.set_per_level(20);

    auto& shieldSk = data->AddSkill(10040);
    shieldSk.set_id(10040);
    shieldSk.set_battle_model(1);
    shieldSk.set_ability_kind(1);
    shieldSk.set_caster_mask(1);
    shieldSk.set_unlock_level(1);
    shieldSk.set_max_rank(10);
    shieldSk.set_max_targets(7);
    shieldSk.set_target_team(2);  // ally
    shieldSk.add_skill_type(turnbattle::kSkillTypeBitGeneral);
    shieldSk.add_effect(100400);
    auto& shieldBf = data->AddBuff(100400);
    shieldBf.set_id(100400);
    shieldBf.set_battle_op(7);  // Shield
    shieldBf.set_per_level(20);
    shieldBf.set_duration_rounds(2);
    shieldBf.set_tick_on_apply(1);

    auto req = MakeRanked1v1Request(88, 5);
    req.set_match_mode(7);
    req.mutable_players(0)->clear_pets();
    req.mutable_players(1)->clear_pets();
    req.mutable_players(0)->set_max_health(20000);
    req.mutable_players(0)->mutable_base_attributes()->set_health(10000);
    req.mutable_players(1)->set_max_health(20000);
    req.mutable_players(1)->mutable_base_attributes()->set_health(20000);
    req.mutable_players(0)->add_skill_table_ids(10010);
    req.mutable_players(0)->add_skill_table_ids(10040);
    (*req.mutable_players(0)->mutable_skill_ranks())[10010] = 1;
    (*req.mutable_players(0)->mutable_skill_ranks())[10040] = 1;

    TurnBattleEngine engine(data);
    ASSERT_TRUE(engine.Initialize(req));
    const auto s1 = engine.BuildStateSnapshot();
    EXPECT_EQ(s1.round_limit(), 20u);
    EXPECT_EQ(s1.escalation_start_round(), 13u);
    EXPECT_EQ(s1.escalation_stacks(), 0u);
    EXPECT_EQ(s1.surrender_unlock_round(), 5u);

    // R1 基线普攻伤害与治疗量
    BattleAction healAct;
    healAct.set_action_type(BATTLE_ACTION_SKILL);
    healAct.set_skill_table_id(10010);
    healAct.set_target_id(101);
    engine.SubmitAction(101, healAct);
    engine.SubmitAction(201, Attack(101));
    const auto r1 = engine.ResolveCurrentRound();
    uint64_t r1Heal = 0;
    uint64_t r1AtkDmg = 0;
    for (const auto& ev : r1.events()) {
        if (ev.event_type() == BATTLE_EVENT_HEAL && ev.source_id() == 101) r1Heal = ev.value();
        if (ev.event_type() == BATTLE_EVENT_DAMAGE && ev.source_id() == 201) r1AtkDmg = ev.value();
    }
    ASSERT_GT(r1Heal, 0u);
    ASSERT_GT(r1AtkDmg, 0u);

    // 推进到 R13（第 1 层战意渐盛：伤 +10%、疗盾 -10%）
    for (int r = 2; r <= 12; ++r) {
        engine.SubmitAction(101, Defend());
        engine.SubmitAction(201, Defend());
        engine.ResolveCurrentRound();
    }
    const auto s13 = engine.BuildStateSnapshot();
    EXPECT_EQ(s13.round_index(), 13u);
    EXPECT_EQ(s13.escalation_stacks(), 1u);
    EXPECT_EQ(s13.escalation_step_pct(), 10u);

    engine.SubmitAction(101, healAct);
    engine.SubmitAction(201, Attack(101));
    const auto r13 = engine.ResolveCurrentRound();
    uint64_t r13Heal = 0;
    uint64_t r13AtkDmg = 0;
    for (const auto& ev : r13.events()) {
        if (ev.event_type() == BATTLE_EVENT_HEAL && ev.source_id() == 101) r13Heal = ev.value();
        if (ev.event_type() == BATTLE_EVENT_DAMAGE && ev.source_id() == 201) r13AtkDmg = ev.value();
    }
    EXPECT_LT(r13Heal, r1Heal);
    EXPECT_GT(r13AtkDmg, r1AtkDmg);
}

TEST(RankedBattleTest, PvpSurrenderUnlockVoteCooldownIdleExclusionAndPrivacy) {
    auto data = std::make_shared<MemoryBattleDataProvider>();
    auto& dungeon = data->AddDungeon(5);
    dungeon.set_id(5);
    dungeon.set_round_limit(20);
    dungeon.set_time_limit(720);
    dungeon.set_max_team_size(5);

    // 1. PVE 禁止投降
    {
        CreateBattleRequest pve;
        pve.set_battle_id(99001);
        pve.set_battle_config_id(1);
        pve.set_match_mode(4);  // PVE_SOLO
        pve.set_seed(1);
        auto* p = pve.add_players();
        p->set_player_id(101);
        p->set_team_index(0);
        p->set_level(30);
        p->set_max_health(5000);
        p->mutable_base_attributes()->set_health(5000);
        p->mutable_base_attributes()->set_speed(200);
        auto& m1 = data->AddMonster(1);
        m1.set_id(1);
        m1.set_health(500);
        m1.set_strength(50);
        m1.set_armor(20);
        m1.set_speed(100);
        auto& d1 = data->AddDungeon(1);
        d1.set_id(1);
        d1.set_max_team_size(5);
        d1.set_time_limit(600);
        d1.add_monster(1);
        data->SetDungeonMonsters(1, {1});
        auto& reward1 = data->AddBattleReward(1);
        reward1.set_exp_gain(10);
        TurnBattleEngine engine(data);
        ASSERT_TRUE(engine.Initialize(pve));
        EXPECT_EQ(engine.SurrenderUnlockRound(), 0u);
        EXPECT_EQ(engine.SubmitSurrenderVote(101, true), kMatchBattleSurrenderNotAllowed);
    }

    // 2. 1V1 前 4 回合拒绝，第 5 回合秒投且 surrendered=true, fled=false, total_rounds=4
    {
        auto req = MakeRanked1v1Request(91, 5);
        req.set_match_mode(7);
        req.mutable_players(0)->clear_pets();
        req.mutable_players(1)->clear_pets();
        TurnBattleEngine engine(data);
        ASSERT_TRUE(engine.Initialize(req));
        engine.MarkPlayerEntered(101);
        engine.MarkPlayerEntered(201);
        EXPECT_EQ(engine.SubmitSurrenderVote(101, true), kMatchBattleSurrenderTooEarly);
        for (int r = 1; r <= 4; ++r) {
            engine.SubmitAction(101, Attack(201));
            engine.SubmitAction(201, Defend());
            engine.ResolveCurrentRound();
        }
        BattleSurrenderVoteState vote;
        ASSERT_EQ(engine.SubmitSurrenderVote(101, true, &vote), kSuccess);
        EXPECT_TRUE(vote.passed());
        EXPECT_FALSE(vote.active());
        EXPECT_EQ(engine.Outcome(), BATTLE_OUTCOME_SIDE_B_WIN);

        const auto s101 = engine.BuildSettlement(101);
        const auto s201 = engine.BuildSettlement(201);
        EXPECT_TRUE(s101.surrendered());
        EXPECT_FALSE(s101.fled());
        EXPECT_EQ(s101.total_rounds(), 4u);
        EXPECT_GE(s101.manual_action_rounds(), 4u);
        EXPECT_TRUE(s101.effective_combat_contribution());
        EXPECT_FALSE(s201.surrendered());
    }

    // 3. 3V3 投票、否决 3 回合冷却、连续 2 回合未手动挂机队友不阻挡、敌方与观众视角隐藏投票
    {
        CreateBattleRequest req;
        req.set_battle_id(99002);
        req.set_battle_config_id(5);
        req.set_match_mode(7);
        req.set_seed(92);
        auto* rctx = req.mutable_ranked_context();
        rctx->set_season_id(1);
        rctx->set_season_key("s1");
        rctx->set_rank_generation(1);
        rctx->set_rule_version(2);
        rctx->set_team_size(3);
        rctx->set_use_free_preset(false);
        for (uint64_t pid : {uint64_t{101}, uint64_t{102}, uint64_t{103}, uint64_t{201}, uint64_t{202}, uint64_t{203}}) {
            auto* p = req.add_players();
            p->set_player_id(pid);
            p->set_team_index(pid < 200 ? 0 : 1);
            p->set_level(30);
            p->set_max_health(50000);
            p->mutable_base_attributes()->set_health(50000);
            p->mutable_base_attributes()->set_speed(200);
            p->set_physical_attack(100);
            p->set_defense(100);
        }
        TurnBattleEngine engine(data);
        ASSERT_TRUE(engine.Initialize(req));
        // R1..R4：101/102/103 全手动防御进入 R5
        for (int r = 1; r <= 4; ++r) {
            for (uint64_t pid : {uint64_t{101}, uint64_t{102}, uint64_t{103}, uint64_t{201}, uint64_t{202}, uint64_t{203}}) {
                engine.SubmitAction(pid, Defend());
            }
            engine.ResolveCurrentRound();
        }
        // R5：101 发起投降（需要 3 票），查重与视图隔离
        BattleSurrenderVoteState vote;
        ASSERT_EQ(engine.SubmitSurrenderVote(101, true, &vote), kSuccess);
        EXPECT_TRUE(vote.active());
        EXPECT_EQ(vote.required_agrees(), 3u);
        EXPECT_EQ(engine.SubmitSurrenderVote(101, true), kMatchBattleSurrenderAlreadyVoted);

        auto teammateState = engine.BuildStateSnapshot();
        engine.FillSurrenderVoteForViewer(teammateState, 102);
        EXPECT_TRUE(teammateState.has_surrender_vote());
        EXPECT_TRUE(teammateState.surrender_vote().active());

        auto enemyState = engine.BuildStateSnapshot();
        engine.FillSurrenderVoteForViewer(enemyState, 201);
        EXPECT_FALSE(enemyState.has_surrender_vote());

        auto observerState = engine.BuildStateSnapshot();
        engine.FillSurrenderVoteForViewer(observerState, 0);
        EXPECT_FALSE(observerState.has_surrender_vote());

        // 102 投反对 -> 投票关闭、冷却至 R8（5+3）
        ASSERT_EQ(engine.SubmitSurrenderVote(102, false, &vote), kSuccess);
        EXPECT_FALSE(vote.active());
        EXPECT_TRUE(vote.rejected());
        EXPECT_EQ(vote.next_allowed_round(), 8u);
        EXPECT_EQ(engine.SubmitSurrenderVote(101, true), kMatchBattleSurrenderCooldown);

        // R5..R7：103 连续挂机不提交手动指令（R5/R6/R7 均未手操 -> idle >= 2），101/102 正常手操
        for (int r = 5; r <= 7; ++r) {
            engine.SubmitAction(101, Defend());
            engine.SubmitAction(102, Defend());
            engine.SubmitAction(201, Defend());
            engine.SubmitAction(202, Defend());
            engine.SubmitAction(203, Defend());
            engine.ResolveCurrentRound();
        }
        // R8 冷却解除，103 因连续挂机 >=2 回合被自动移出必要表决池 -> 仅需 2 票（101 + 102）即可通过！
        ASSERT_EQ(engine.SubmitSurrenderVote(101, true, &vote), kSuccess);
        EXPECT_TRUE(vote.active());
        EXPECT_EQ(vote.required_agrees(), 2u);
        ASSERT_EQ(engine.SubmitSurrenderVote(102, true, &vote), kSuccess);
        EXPECT_TRUE(vote.passed());
        EXPECT_EQ(engine.Outcome(), BATTLE_OUTCOME_SIDE_B_WIN);
    }
}

TEST(RankedBattleTest, TacticalPrepFormalRankedSwapSealAndPetPrivacyAndLockIn) {
    auto data = std::make_shared<MemoryBattleDataProvider>();
    auto& dungeon = data->AddDungeon(5);
    dungeon.set_id(5);
    dungeon.set_round_limit(20);
    dungeon.set_time_limit(720);
    dungeon.set_max_team_size(5);

    auto makeSeal = [](uint32_t id, uint32_t effectId, uint32_t activeRounds, uint32_t battleLimit) {
        SeasonSealEffect s;
        s.set_season_id(1);
        s.set_seal_id(id);
        s.set_effect_id(effectId);
        s.set_bonus_bps(1000);
        s.set_cap_bps(activeRounds > 0 ? 300 : 0);
        s.set_per_round_limit(activeRounds == 0 ? 1 : 0);
        s.set_battle_limit(battleLimit);
        s.set_active_rounds(activeRounds);
        return s;
    };
    const auto seal101 = makeSeal(101, 1, 0, 0);
    const auto seal103 = makeSeal(103, 6, 2, 1);

    auto makePet = [](uint64_t petId, uint64_t ownerId, uint32_t tableId, const char* name, uint64_t hp, uint64_t spd) {
        BattlePetSnapshot p;
        p.set_pet_id(petId);
        p.set_owner_player_id(ownerId);
        p.set_pet_table_id(tableId);
        p.set_pet_name(name);
        p.set_level(30);
        p.set_max_health(hp);
        p.set_max_mana(1000);
        p.set_physical_attack(200);
        p.set_magic_attack(100);
        p.set_defense(120);
        p.mutable_base_attributes()->set_health(hp);
        p.mutable_base_attributes()->set_mana(1000);
        p.mutable_base_attributes()->set_speed(spd);
        return p;
    };

    CreateBattleRequest req;
    req.set_battle_id(99301);
    req.set_battle_config_id(5);
    req.set_match_mode(7);
    req.set_seed(301);
    auto* rctx = req.mutable_ranked_context();
    rctx->set_season_id(1);
    rctx->set_season_key("s1");
    rctx->set_rank_generation(1);
    rctx->set_rule_version(2);
    rctx->set_team_size(1);
    rctx->set_use_free_preset(false);

    auto* p1 = req.add_players();
    p1->set_player_id(101);
    p1->set_team_index(0);
    p1->set_level(30);
    p1->set_active_season_id(1);
    p1->set_max_health(10000);
    p1->mutable_base_attributes()->set_health(10000);
    p1->mutable_base_attributes()->set_speed(200);
    p1->set_physical_attack(300);
    p1->set_defense(100);
    *p1->mutable_equipment_effects()->mutable_season_seal() = seal101;
    *p1->add_available_season_seals() = seal101;
    *p1->add_available_season_seals() = seal103;
    *p1->add_pets() = makePet(5001, 101, 6, "绛铃", 3000, 260);
    *p1->add_standby_pets() = makePet(5002, 101, 12, "苍嶂麟", 5500, 140);

    auto* p2 = req.add_players();
    p2->set_player_id(201);
    p2->set_team_index(1);
    p2->set_level(30);
    p2->set_active_season_id(1);
    p2->set_max_health(10000);
    p2->mutable_base_attributes()->set_health(10000);
    p2->mutable_base_attributes()->set_speed(190);
    p2->set_physical_attack(300);
    p2->set_defense(100);
    *p2->mutable_equipment_effects()->mutable_season_seal() = seal101;
    *p2->add_available_season_seals() = seal101;
    *p2->add_available_season_seals() = seal103;
    *p2->add_pets() = makePet(6001, 201, 18, "", 3200, 280);

    TurnBattleEngine engine(data);
    ASSERT_TRUE(engine.Initialize(req));
    ASSERT_TRUE(engine.IsInPrepPhase());
    EXPECT_FALSE(engine.AllPrepPlayersReady());

    // 变阵期严禁提交行动、切自动或投降；pending_actor_ids 为空。
    EXPECT_EQ(engine.ValidateAction(101, Attack(201)), kFeatureUnavailable);
    EXPECT_FALSE(engine.SubmitAction(101, Attack(201)));
    EXPECT_EQ(engine.SetActorAuto(101, true), kFeatureUnavailable);
    EXPECT_EQ(engine.SubmitSurrenderVote(101, true), kFeatureUnavailable);

    auto snap = engine.BuildStateSnapshot();
    EXPECT_TRUE(snap.pending_actor_ids().empty());
    uint64_t initialPetActorId = 0;
    uint32_t initialPetSlot = 0;
    for (const auto& a : snap.actors()) {
        if (a.actor_type() == BATTLE_ACTOR_TYPE_PET && a.owner_player_id() == 101) {
            initialPetActorId = a.actor_id();
            initialPetSlot = a.formation_slot();
        }
    }
    ASSERT_NE(initialPetActorId, 0u);

    // 视角脱敏：101 只能看到自己的选项与同队状态，看不到 201；观众仅看倒计时。
    engine.FillPrepStateForViewer(snap, 101, 123456);
    ASSERT_TRUE(snap.has_prep_state());
    EXPECT_TRUE(snap.prep_state().active());
    EXPECT_EQ(snap.prep_state().deadline_ms(), 123456u);
    EXPECT_EQ(snap.prep_state().self_available_seals_size(), 2);
    EXPECT_EQ(snap.prep_state().self_available_pets_size(), 2);
    ASSERT_EQ(snap.prep_state().team_states_size(), 1);
    EXPECT_EQ(snap.prep_state().team_states(0).player_id(), 101u);

    BattleStateS2C obsSnap;
    engine.FillPrepStateForViewer(obsSnap, 0, 123456);
    EXPECT_TRUE(obsSnap.prep_state().active());
    EXPECT_EQ(obsSnap.prep_state().deadline_ms(), 123456u);
    EXPECT_EQ(obsSnap.prep_state().self_available_seals_size(), 0);
    EXPECT_EQ(obsSnap.prep_state().self_available_pets_size(), 0);
    EXPECT_EQ(obsSnap.prep_state().team_states_size(), 0);

    // 越权选择对手灵宠或非法赛季印一律拒绝。
    EXPECT_EQ(engine.UpdateBattlePrep(101, 999, 0, false), kInvalidParameter);
    EXPECT_EQ(engine.UpdateBattlePrep(101, 0, 6001, false), kInvalidParameter);

    // 101 临场切换固阵守印 + 苍嶂麟并锁定；锁定后禁止再改，重复锁定幂等。
    BattlePrepState prepOut;
    ASSERT_EQ(engine.UpdateBattlePrep(101, 103, 5002, true, &prepOut), kSuccess);
    ASSERT_EQ(prepOut.team_states_size(), 1);
    EXPECT_EQ(prepOut.team_states(0).selected_seal_id(), 103u);
    EXPECT_EQ(prepOut.team_states(0).selected_pet_id(), 5002u);
    EXPECT_TRUE(prepOut.team_states(0).ready());
    EXPECT_EQ(engine.UpdateBattlePrep(101, 101, 0, true), kFeatureUnavailable);
    EXPECT_EQ(engine.UpdateBattlePrep(101, 103, 5002, true), kSuccess);
    EXPECT_FALSE(engine.AllPrepPlayersReady());

    // 201 保持原配锁定 -> 全员就绪。
    ASSERT_EQ(engine.UpdateBattlePrep(201, 0, 0, true), kSuccess);
    EXPECT_TRUE(engine.AllPrepPlayersReady());
    ASSERT_TRUE(engine.FinalizePrepPhase());
    EXPECT_FALSE(engine.IsInPrepPhase());

    // 验证亮牌后的最终阵容：101 赛季印为 103，宝宝原地换为苍嶂麟(5002)并保留原局内号与阵位。
    const auto postSnap = engine.BuildStateSnapshot();
    EXPECT_FALSE(postSnap.has_prep_state());
    EXPECT_FALSE(postSnap.pending_actor_ids().empty());
    bool found101 = false;
    bool foundSwappedPet = false;
    for (const auto& a : postSnap.actors()) {
        if (a.actor_id() == 101) {
            found101 = true;
            EXPECT_EQ(a.equipment_effects().season_seal().seal_id(), 103u);
        }
        if (a.actor_type() == BATTLE_ACTOR_TYPE_PET && a.owner_player_id() == 101) {
            foundSwappedPet = true;
            EXPECT_EQ(a.actor_id(), initialPetActorId);
            EXPECT_EQ(a.formation_slot(), initialPetSlot);
            EXPECT_EQ(a.pet_id(), 5002u);
            EXPECT_EQ(a.pet_table_id(), 12u);
            EXPECT_EQ(a.max_health(), 5500u);
        }
    }
    EXPECT_TRUE(found101);
    EXPECT_TRUE(foundSwappedPet);

    // 战报「看配装」跟着亮牌后的阵容走。修复前它停在入场快照:换上的印和灵宠与回放第一帧对不上。
    std::vector<BattleActorBuildSummary> builds(2);
    builds[0].set_player_id(101);
    builds[1].set_player_id(201);
    engine.RefreshReplayActorBuilds(builds);
    EXPECT_EQ(builds[0].season_seal_id(), 103u);
    EXPECT_EQ(builds[0].active_pet_table_id(), 12u);
    EXPECT_EQ(builds[0].active_pet_name(), "苍嶂麟");
    EXPECT_EQ(builds[0].active_pet_element(), turnbattle::wuxing::ElementOfPet(12));
    EXPECT_EQ(builds[1].season_seal_id(), 101u);
    EXPECT_EQ(builds[1].active_pet_table_id(), 18u);
    EXPECT_TRUE(builds[1].active_pet_name().empty()) << "没起名的灵宠留空,客户端按种类显示";

    // 亮牌后第 1 回合正常接收指令并结算。
    EXPECT_EQ(engine.ValidateAction(101, Attack(201)), kSuccess);
    engine.SubmitAction(101, Attack(201));
    engine.SubmitAction(201, Defend());
    const auto turn1 = engine.ResolveCurrentRound();
    EXPECT_EQ(turn1.round_index(), 1u);
}

TEST(RankedBattleTest, TacticalPrepSkippedForFreePresetAndZeroOptionMatches) {
    auto data = std::make_shared<MemoryBattleDataProvider>();
    auto& dungeon = data->AddDungeon(5);
    dungeon.set_id(5);
    dungeon.set_round_limit(20);
    dungeon.set_time_limit(720);
    dungeon.set_max_team_size(5);

    auto req = MakeRanked1v1Request(302, 5);
    req.set_match_mode(7);
    req.mutable_ranked_context()->set_use_free_preset(true);
    TurnBattleEngine freePresetEngine(data);
    ASSERT_TRUE(freePresetEngine.Initialize(req));
    EXPECT_FALSE(freePresetEngine.IsInPrepPhase());

    req.mutable_ranked_context()->set_use_free_preset(false);
    req.mutable_players(0)->clear_pets();
    req.mutable_players(1)->clear_pets();
    TurnBattleEngine noOptionEngine(data);
    ASSERT_TRUE(noOptionEngine.Initialize(req));
    EXPECT_FALSE(noOptionEngine.IsInPrepPhase());
}

TEST(RankedBattleTest, TacticalPingsMultiPlayerIsolationRateLimitAndRoundClear) {
    auto data = std::make_shared<MemoryBattleDataProvider>();
    auto& dungeon = data->AddDungeon(5);
    dungeon.set_id(5);
    dungeon.set_round_limit(20);
    dungeon.set_time_limit(720);
    dungeon.set_max_team_size(5);

    // 1V1 不开放队内标点。
    auto soloReq = MakeRanked1v1Request(401, 5);
    TurnBattleEngine soloEngine(data);
    ASSERT_TRUE(soloEngine.Initialize(soloReq));
    EXPECT_EQ(soloEngine.SubmitBattlePing(101, 201, BATTLE_PING_FOCUS), kFeatureUnavailable);

    // 2V2 校验阵营约束、单回合 2 次上限、同玩家覆写、队内脱敏隔离与回合推进清空。
    CreateBattleRequest req;
    req.set_battle_id(402);
    req.set_battle_config_id(5);
    req.set_match_mode(7);
    req.set_seed(402);
    req.mutable_ranked_context()->set_season_id(1);
    req.mutable_ranked_context()->set_rule_version(2);
    req.mutable_ranked_context()->set_team_size(2);
    auto addP = [&](uint64_t id, uint32_t team) {
        auto* p = req.add_players();
        p->set_player_id(id);
        p->set_team_index(team);
        p->set_player_name("P" + std::to_string(id));
        p->set_level(30);
        p->set_max_health(4000);
        p->set_max_mana(1000);
        p->mutable_base_attributes()->set_health(4000);
        p->mutable_base_attributes()->set_mana(1000);
        p->set_physical_attack(300);
        p->mutable_base_attributes()->set_speed(100);
    };
    addP(101, 0);
    addP(102, 0);
    addP(201, 1);
    addP(202, 1);

    TurnBattleEngine engine(data);
    ASSERT_TRUE(engine.Initialize(req));

    // 阵营非法拒绝
    EXPECT_EQ(engine.SubmitBattlePing(101, 102, BATTLE_PING_FOCUS), kInvalidParameter);
    EXPECT_EQ(engine.SubmitBattlePing(101, 201, BATTLE_PING_PROTECT), kInvalidParameter);
    EXPECT_EQ(engine.SubmitBattlePing(101, 999, BATTLE_PING_DISPEL), kInvalidParameter);

    // 第 1、2 次合法，最新覆盖前一条，第 3 次触发限频
    BattleTacticalPing out;
    ASSERT_EQ(engine.SubmitBattlePing(101, 201, BATTLE_PING_FOCUS, &out), kSuccess);
    EXPECT_EQ(out.sender_player_id(), 101u);
    EXPECT_EQ(out.target_actor_id(), 201u);
    EXPECT_EQ(out.kind(), BATTLE_PING_FOCUS);
    EXPECT_EQ(out.round_index(), 1u);

    ASSERT_EQ(engine.SubmitBattlePing(101, 102, BATTLE_PING_PROTECT, &out), kSuccess);
    EXPECT_EQ(out.kind(), BATTLE_PING_PROTECT);
    EXPECT_EQ(engine.SubmitBattlePing(101, 202, BATTLE_PING_DISPEL), kRateLimitExceeded);

    // 队友 102 也可标敌方驱散；对手 201 标己方保核
    ASSERT_EQ(engine.SubmitBattlePing(102, 202, BATTLE_PING_DISPEL), kSuccess);
    ASSERT_EQ(engine.SubmitBattlePing(201, 202, BATTLE_PING_PROTECT), kSuccess);

    // 视角隔离：A 队看 A 队 2 条（101 仅保留最新 1 条），B 队只看 B 队 1 条，观众为空
    BattleStateS2C snapA;
    engine.FillTeamPingsForViewer(snapA, 102);
    ASSERT_EQ(snapA.team_pings_size(), 2);
    EXPECT_EQ(snapA.team_pings(0).sender_player_id(), 101u);
    EXPECT_EQ(snapA.team_pings(0).kind(), BATTLE_PING_PROTECT);
    EXPECT_EQ(snapA.team_pings(1).sender_player_id(), 102u);
    EXPECT_EQ(snapA.team_pings(1).kind(), BATTLE_PING_DISPEL);

    BattleStateS2C snapB;
    engine.FillTeamPingsForViewer(snapB, 202);
    ASSERT_EQ(snapB.team_pings_size(), 1);
    EXPECT_EQ(snapB.team_pings(0).sender_player_id(), 201u);

    BattleStateS2C snapObs;
    engine.FillTeamPingsForViewer(snapObs, 0);
    EXPECT_EQ(snapObs.team_pings_size(), 0);

    // 回合推进自动清空标点并重置限频配额
    engine.SubmitAction(101, Defend());
    engine.SubmitAction(102, Defend());
    engine.SubmitAction(201, Defend());
    engine.SubmitAction(202, Defend());
    engine.ResolveCurrentRound();

    engine.FillTeamPingsForViewer(snapA, 101);
    EXPECT_EQ(snapA.team_pings_size(), 0);
    ASSERT_EQ(engine.SubmitBattlePing(101, 201, BATTLE_PING_CONTROL, &out), kSuccess);
    EXPECT_EQ(out.round_index(), 2u);
}

TEST(RankedBattleTest, CombatHighlightsAndStreakBreakerSettlement) {
    auto data = std::make_shared<MemoryBattleDataProvider>();
    auto& dungeon = data->AddDungeon(5);
    dungeon.set_id(5);
    dungeon.set_round_limit(20);
    dungeon.set_time_limit(720);
    dungeon.set_max_team_size(5);

    auto req = MakeRanked1v1Request(403, 5);
    req.set_match_mode(7);
    (*req.mutable_ranked_context()->mutable_member_win_streaks())[101] = 2; // <3 不展示
    (*req.mutable_ranked_context()->mutable_member_win_streaks())[201] = 5; // >=3 展示连胜势并触发破势终结
    // 让 101 在 1 回合内压低血(<25%)后反杀 201（PVP 系数 0.25：B 3400 攻打 ~853 留 ~147/1000，A 2400 攻打 ~603 击杀 500 血 B）
    req.mutable_players(0)->clear_pets();
    req.mutable_players(0)->set_defense(0);
    req.mutable_players(0)->set_max_health(1000);
    req.mutable_players(0)->mutable_base_attributes()->set_health(1000);
    req.mutable_players(0)->set_physical_attack(2400);
    req.mutable_players(0)->mutable_base_attributes()->set_speed(50);
    req.mutable_players(1)->clear_pets();
    req.mutable_players(1)->set_defense(0);
    req.mutable_players(1)->set_max_health(500);
    req.mutable_players(1)->mutable_base_attributes()->set_health(500);
    req.mutable_players(1)->set_physical_attack(3400);
    req.mutable_players(1)->mutable_base_attributes()->set_speed(150);

    TurnBattleEngine engine(data);
    ASSERT_TRUE(engine.Initialize(req));

    const auto startSnap = engine.BuildStateSnapshot();
    uint32_t streak101 = 99;
    uint32_t streak201 = 99;
    for (const auto& a : startSnap.actors()) {
        if (a.actor_id() == 101) streak101 = a.win_streak();
        if (a.actor_id() == 201) streak201 = a.win_streak();
    }
    EXPECT_EQ(streak101, 0u);
    EXPECT_EQ(streak201, 5u);

    engine.SubmitAction(101, Attack(201));
    engine.SubmitAction(201, Attack(101));
    const auto r1 = engine.ResolveCurrentRound();
    ASSERT_EQ(r1.state().outcome(), BATTLE_OUTCOME_SIDE_A_WIN);

    const auto settleA = engine.BuildSettlement(101);
    const auto settleB = engine.BuildSettlement(201);
    EXPECT_GT(settleA.damage_taken(), 0u);
    EXPECT_GT(settleA.total_damage_dealt(), 0u);
    EXPECT_EQ(settleA.highlight_kind(), BATTLE_HIGHLIGHT_CLUTCH_COMEBACK);
    EXPECT_EQ(settleA.ended_opponent_streak(), 5u);
    EXPECT_EQ(settleB.ended_opponent_streak(), 0u);
}

TEST(RankedBattleTest, MidBattleSummonPetPrepSwapRound2UnlockOnceAndPrivacy) {
    auto data = std::make_shared<MemoryBattleDataProvider>();
    auto& dungeon = data->AddDungeon(5);
    dungeon.set_id(5);
    dungeon.set_round_limit(20);
    dungeon.set_time_limit(720);
    dungeon.set_max_team_size(5);

    auto makePet = [](uint64_t petId, uint64_t ownerId, uint32_t tableId, const char* name,
                      uint64_t hp, uint64_t spd) {
        BattlePetSnapshot p;
        p.set_pet_id(petId);
        p.set_owner_player_id(ownerId);
        p.set_pet_table_id(tableId);
        p.set_pet_name(name);
        p.set_level(30);
        p.set_max_health(hp);
        p.set_max_mana(1000);
        p.set_physical_attack(200);
        p.set_magic_attack(100);
        p.set_defense(120);
        p.mutable_base_attributes()->set_health(hp);
        p.mutable_base_attributes()->set_mana(1000);
        p.mutable_base_attributes()->set_speed(spd);
        return p;
    };
    auto summonAction = [](uint64_t petId) {
        BattleAction a;
        a.set_action_type(BATTLE_ACTION_SUMMON_PET);
        a.set_summon_pet_id(petId);
        return a;
    };

    CreateBattleRequest req;
    req.set_battle_id(99501);
    req.set_battle_config_id(5);
    req.set_match_mode(7);
    req.set_seed(501);
    auto* rctx = req.mutable_ranked_context();
    rctx->set_season_id(1);
    rctx->set_season_key("s1");
    rctx->set_rank_generation(1);
    rctx->set_rule_version(2);
    rctx->set_team_size(1);
    rctx->set_use_free_preset(false);

    auto* p1 = req.add_players();
    p1->set_player_id(101);
    p1->set_team_index(0);
    p1->set_level(30);
    p1->set_max_health(12000);
    p1->mutable_base_attributes()->set_health(12000);
    p1->mutable_base_attributes()->set_speed(220);
    p1->set_physical_attack(300);
    p1->set_defense(120);
    *p1->add_pets() = makePet(5001, 101, 6, "绛铃", 3000, 150);
    *p1->add_standby_pets() = makePet(5002, 101, 12, "苍嶂麟", 5500, 140);
    *p1->add_standby_pets() = makePet(5003, 101, 8, "桂灯童", 6200, 110);

    auto* p2 = req.add_players();
    p2->set_player_id(201);
    p2->set_team_index(1);
    p2->set_level(30);
    p2->set_max_health(12000);
    p2->mutable_base_attributes()->set_health(12000);
    p2->mutable_base_attributes()->set_speed(190);
    p2->set_physical_attack(300);
    p2->set_defense(120);
    *p2->add_pets() = makePet(6001, 201, 18, "绯耳灵", 3200, 160);

    TurnBattleEngine engine(data);
    ASSERT_TRUE(engine.Initialize(req));
    ASSERT_TRUE(engine.IsInPrepPhase());

    // 变阵期隐藏中盘唤灵池；玩家 101 将首发从 5001 换成 5002 并锁定。
    BattleStateS2C duringPrep;
    engine.FillSummonStateForViewer(duringPrep, 101);
    EXPECT_EQ(duringPrep.self_summon_pet_remaining(), 0u);
    EXPECT_EQ(duringPrep.self_standby_pets_size(), 0);
    ASSERT_EQ(engine.UpdateBattlePrep(101, 0, 5002, true), kSuccess);
    ASSERT_EQ(engine.UpdateBattlePrep(201, 0, 0, true), kSuccess);
    ASSERT_TRUE(engine.FinalizePrepPhase());

    const auto r1Snap = engine.BuildStateSnapshot();
    EXPECT_EQ(r1Snap.summon_pet_unlock_round(), 2u);
    uint64_t activePetActorId = 0;
    uint32_t activePetSlot = 0;
    for (const auto& a : r1Snap.actors()) {
        if (a.actor_type() == BATTLE_ACTOR_TYPE_PET && a.owner_player_id() == 101) {
            activePetActorId = a.actor_id();
            activePetSlot = a.formation_slot();
            EXPECT_EQ(a.pet_id(), 5002u);
        }
    }
    ASSERT_NE(activePetActorId, 0u);

    // 亮牌后 101 看到原首发 5001 与 5003 进入中盘备选池；对手 201 与观众严格不可见。
    BattleStateS2C view101 = r1Snap;
    engine.FillSummonStateForViewer(view101, 101);
    EXPECT_EQ(view101.self_summon_pet_remaining(), 1u);
    ASSERT_EQ(view101.self_standby_pets_size(), 2);
    EXPECT_EQ(view101.self_standby_pets(0).pet_id(), 5001u);
    EXPECT_EQ(view101.self_standby_pets(1).pet_id(), 5003u);

    BattleStateS2C view201 = r1Snap;
    engine.FillSummonStateForViewer(view201, 201);
    EXPECT_EQ(view201.self_summon_pet_remaining(), 0u);
    EXPECT_EQ(view201.self_standby_pets_size(), 0);

    BattleStateS2C viewObs = r1Snap;
    engine.FillSummonStateForViewer(viewObs, 0);
    EXPECT_EQ(viewObs.self_summon_pet_remaining(), 0u);
    EXPECT_EQ(viewObs.self_standby_pets_size(), 0);

    // 第 1 回合禁止唤灵；宝宝自身严禁唤灵。
    EXPECT_EQ(engine.ValidateAction(101, summonAction(5001)), kFeatureUnavailable);
    EXPECT_EQ(engine.ValidateActorAction(101, activePetActorId, summonAction(5001)), kInvalidParameter);

    // 推进至第 2 回合。
    engine.SubmitAction(101, Defend());
    engine.SubmitActorAction(101, activePetActorId, Defend());
    engine.SubmitAction(201, Defend());
    engine.ResolveCurrentRound();
    ASSERT_EQ(engine.BuildStateSnapshot().round_index(), 2u);

    // 伪造他人宠物或当前在场宠被拒绝。
    EXPECT_EQ(engine.ValidateAction(101, summonAction(6001)), kInvalidParameter);
    EXPECT_EQ(engine.ValidateAction(101, summonAction(5002)), kInvalidParameter);
    EXPECT_EQ(engine.ValidateAction(101, summonAction(0)), kInvalidParameter);

    // 第 2 回合主角先手唤出 5001（绛铃），旧宠 5002 虽已排单普攻也不得在被替下后执行，新宠本轮不抢跑。
    ASSERT_EQ(engine.ValidateAction(101, summonAction(5001)), kSuccess);
    engine.SubmitAction(101, summonAction(5001));
    engine.SubmitActorAction(101, activePetActorId, Attack(201));
    engine.SubmitAction(201, Defend());
    const auto r2 = engine.ResolveCurrentRound();

    bool sawSummonEvent = false;
    uint64_t newPetActorId = 0;
    for (const auto& ev : r2.events()) {
        if (ev.event_type() == BATTLE_EVENT_SUMMON_PET) {
            sawSummonEvent = true;
            EXPECT_EQ(ev.source_id(), 101u);
            EXPECT_NE(ev.target_id(), activePetActorId);
            EXPECT_EQ(ev.skill_table_id(), 6u);
            EXPECT_TRUE(ev.success());
            newPetActorId = ev.target_id();
        }
        // 旧宠被先手替下后不得出手，新宠本轮亦不得出手。
        if (ev.event_type() == BATTLE_EVENT_ATTACK) {
            EXPECT_NE(ev.source_id(), activePetActorId);
            EXPECT_NE(ev.source_id(), newPetActorId);
        }
    }
    ASSERT_TRUE(sawSummonEvent);
    ASSERT_NE(newPetActorId, 0u);

    // 原阵位保留、全新 actor_id、满血满蓝、余次归零且第 3 回合严禁二次唤灵。
    bool foundNewPet = false;
    for (const auto& a : r2.state().actors()) {
        if (a.actor_type() == BATTLE_ACTOR_TYPE_PET && a.owner_player_id() == 101) {
            foundNewPet = true;
            EXPECT_EQ(a.actor_id(), newPetActorId);
            EXPECT_EQ(a.pet_id(), 5001u);
            EXPECT_EQ(a.formation_slot(), activePetSlot);
            EXPECT_EQ(a.attributes().health(), 3000u);
        }
    }
    EXPECT_TRUE(foundNewPet);

    BattleStateS2C afterSummon;
    engine.FillSummonStateForViewer(afterSummon, 101);
    EXPECT_EQ(afterSummon.self_summon_pet_remaining(), 0u);
    EXPECT_EQ(afterSummon.self_standby_pets_size(), 0);
    EXPECT_EQ(engine.ValidateAction(101, summonAction(5003)), kFeatureUnavailable);

    // 第 3 回合新宠正常进入可操作列表并可提交指令。
    EXPECT_EQ(engine.ValidateActorAction(101, newPetActorId, Attack(201)), kSuccess);
}

TEST(RankedBattleTest, MidBattleSummonPetDisabledInFreePresetAndPreservedWhenStunned) {
    auto data = std::make_shared<MemoryBattleDataProvider>();
    auto& dungeon = data->AddDungeon(5);
    dungeon.set_id(5);
    dungeon.set_round_limit(20);
    dungeon.set_time_limit(720);
    dungeon.set_max_team_size(5);

    auto& stunBuff = data->AddBuff(9501);
    stunBuff.set_id(9501);
    stunBuff.set_buff_type(turnbattle::kBuffTypeStun);
    stunBuff.set_duration(6000);
    stunBuff.set_max_layer(1);

    auto& stunSkill = data->AddSkill(9501);
    stunSkill.set_id(9501);
    stunSkill.add_skill_type(1);
    stunSkill.add_targeting_mode(1);
    stunSkill.set_range(100);
    stunSkill.set_damage("10");
    stunSkill.add_effect(9501);

    auto summonAction = [](uint64_t petId) {
        BattleAction a;
        a.set_action_type(BATTLE_ACTION_SUMMON_PET);
        a.set_summon_pet_id(petId);
        return a;
    };

    // 1. 免费预设娱乐场关闭中盘唤灵。
    auto freeReq = MakeRanked1v1Request(99502, 5);
    freeReq.set_match_mode(7);
    freeReq.mutable_ranked_context()->set_use_free_preset(true);
    TurnBattleEngine freeEngine(data);
    ASSERT_TRUE(freeEngine.Initialize(freeReq));
    EXPECT_EQ(freeEngine.BuildStateSnapshot().summon_pet_unlock_round(), 0u);
    EXPECT_EQ(freeEngine.ValidateAction(101, summonAction(5001)), kFeatureUnavailable);

    // 2. 正式论剑第 2 回合主角提交唤灵，但出手前被高速对手眩晕打断 -> 不扣唯一一次唤灵额度。
    auto req = MakeRanked1v1Request(99503, 5);
    req.set_match_mode(7);
    req.mutable_ranked_context()->set_use_free_preset(false);
    req.mutable_players(0)->set_max_health(10000);
    req.mutable_players(0)->mutable_base_attributes()->set_health(10000);
    req.mutable_players(0)->mutable_base_attributes()->set_speed(80);
    req.mutable_players(0)->clear_pets();
    {
        auto* p = req.mutable_players(0)->add_pets();
        p->set_pet_id(7001);
        p->set_owner_player_id(101);
        p->set_pet_table_id(6);
        p->set_pet_name("绛铃");
        p->set_level(30);
        p->set_max_health(3000);
        p->mutable_base_attributes()->set_health(3000);
        p->mutable_base_attributes()->set_speed(70);
        auto* sb = req.mutable_players(0)->add_standby_pets();
        sb->set_pet_id(7002);
        sb->set_owner_player_id(101);
        sb->set_pet_table_id(12);
        sb->set_pet_name("苍嶂麟");
        sb->set_level(30);
        sb->set_max_health(4000);
        sb->mutable_base_attributes()->set_health(4000);
        sb->mutable_base_attributes()->set_speed(60);
    }
    req.mutable_players(1)->set_max_health(10000);
    req.mutable_players(1)->mutable_base_attributes()->set_health(10000);
    req.mutable_players(1)->mutable_base_attributes()->set_speed(260);
    req.mutable_players(1)->add_skill_table_ids(9501);
    req.mutable_players(1)->clear_pets();

    TurnBattleEngine engine(data);
    ASSERT_TRUE(engine.Initialize(req));
    ASSERT_TRUE(engine.FinalizePrepPhase());

    engine.SubmitAction(101, Defend());
    engine.SubmitAction(201, Defend());
    engine.ResolveCurrentRound();
    ASSERT_EQ(engine.BuildStateSnapshot().round_index(), 2u);

    BattleAction castStun;
    castStun.set_action_type(BATTLE_ACTION_SKILL);
    castStun.set_skill_table_id(9501);
    castStun.set_target_id(101);
    ASSERT_EQ(engine.ValidateAction(101, summonAction(7002)), kSuccess);
    ASSERT_EQ(engine.ValidateAction(201, castStun), kSuccess);
    engine.SubmitAction(101, summonAction(7002));
    engine.SubmitAction(201, castStun);
    const auto r2 = engine.ResolveCurrentRound();
    for (const auto& ev : r2.events()) {
        EXPECT_NE(ev.event_type(), BATTLE_EVENT_SUMMON_PET);
    }
    EXPECT_EQ(engine.SummonPetRemaining(101), 1u);
}

// 开场护盾等锁阵后再给:变阵换上的灵宠按自己的气血上限算,没带首发宠、变阵时才补上的灵宠也有。
TEST(RankedBattleTest, OpeningShieldGoesToFinalLineupAfterPrep) {
    auto data = std::make_shared<MemoryBattleDataProvider>();
    auto req = MakeRanked1v1Request(99505, 5);
    req.set_match_mode(7);
    req.mutable_ranked_context()->set_use_free_preset(false);
    for (auto& player : *req.mutable_players()) {
        player.clear_pets();
        player.set_formation_id(2);  // 地载阵:开局 4% 最大气血护盾
    }
    const auto fillPet = [](BattlePetSnapshot& pet, uint64_t petId, uint64_t ownerId, uint64_t maxHealth) {
        pet.set_pet_id(petId);
        pet.set_owner_player_id(ownerId);
        pet.set_pet_table_id(12);
        pet.set_level(30);
        pet.set_max_health(maxHealth);
        pet.mutable_base_attributes()->set_health(maxHealth);
        pet.mutable_base_attributes()->set_speed(60);
    };
    fillPet(*req.mutable_players(0)->add_pets(), 7001, 101, 3000);
    fillPet(*req.mutable_players(0)->add_standby_pets(), 7002, 101, 4000);
    fillPet(*req.mutable_players(1)->add_standby_pets(), 8001, 201, 5000);

    TurnBattleEngine engine(data);
    ASSERT_TRUE(engine.Initialize(req));
    ASSERT_TRUE(engine.IsInPrepPhase());
    EXPECT_EQ(engine.TournamentEarthShieldOf(101), 0u);
    ASSERT_EQ(engine.UpdateBattlePrep(101, 0, 7002, true), kSuccess);
    ASSERT_EQ(engine.UpdateBattlePrep(201, 0, 8001, true), kSuccess);
    ASSERT_TRUE(engine.FinalizePrepPhase());

    std::map<uint64_t, uint64_t> shieldByPetId;
    for (const auto snapshot = engine.BuildStateSnapshot(); const auto& actor : snapshot.actors()) {
        if (actor.actor_type() == BATTLE_ACTOR_TYPE_PET) {
            shieldByPetId[actor.pet_id()] = engine.TournamentEarthShieldOf(actor.actor_id());
        }
    }
    EXPECT_EQ(engine.TournamentEarthShieldOf(101), 200u);  // 5000 × 4%
    EXPECT_EQ(shieldByPetId, (std::map<uint64_t, uint64_t>{{7002u, 160u}, {8001u, 200u}}));
}

// 带技能的新宠跟主人此刻的自动状态走。修复前只看开局快照:提交唤灵之后又开了自动,新宠停在等主人下令,
// 之后每回合都要等到超时;离线托管的主人回来接手后唤出的新宠仍是自动,指挥不了。
TEST(RankedBattleTest, MidBattleSummonedPetFollowsOwnerAutoSwitch) {
    constexpr uint32_t kPetSkill = 9301;
    for (const auto& [offlineHosted, ownerIsAuto] :
         {std::pair{false, true}, std::pair{false, false}, std::pair{true, true}, std::pair{true, false}}) {
        SCOPED_TRACE(::testing::Message() << "offlineHosted=" << offlineHosted << " ownerIsAuto=" << ownerIsAuto);
        auto data = std::make_shared<MemoryBattleDataProvider>();
        auto& dungeon = data->AddDungeon(5);
        dungeon.set_id(5);
        dungeon.set_round_limit(20);
        dungeon.set_time_limit(720);
        dungeon.set_max_team_size(5);
        data->AddPet(12);
        auto& skill = data->AddSkill(kPetSkill);
        skill.set_battle_model(1);
        skill.set_caster_mask(2);
        skill.set_unlock_level(1);
        skill.set_max_rank(10);

        auto req = MakeRanked1v1Request(99504, 5);
        req.set_match_mode(7);
        req.mutable_ranked_context()->set_use_free_preset(false);
        for (auto& player : *req.mutable_players()) player.clear_pets();
        req.mutable_players(0)->set_offline_hosted(offlineHosted);
        const auto fillPet = [](BattlePetSnapshot& pet, uint64_t petId) {
            pet.set_pet_id(petId);
            pet.set_owner_player_id(101);
            pet.set_pet_table_id(12);
            pet.set_level(30);
            pet.set_max_health(4000);
            pet.mutable_base_attributes()->set_health(4000);
            pet.mutable_base_attributes()->set_speed(60);
        };
        fillPet(*req.mutable_players(0)->add_pets(), 7001);
        auto& standby = *req.mutable_players(0)->add_standby_pets();
        fillPet(standby, 7002);
        (*standby.mutable_skill_ranks())[kPetSkill] = 1;

        TurnBattleEngine engine(data);
        ASSERT_TRUE(engine.Initialize(req));
        ASSERT_TRUE(engine.FinalizePrepPhase());
        engine.SubmitAction(101, Defend());
        engine.SubmitAction(201, Defend());
        engine.ResolveCurrentRound();

        BattleAction summon;
        summon.set_action_type(BATTLE_ACTION_SUMMON_PET);
        summon.set_summon_pet_id(7002);
        ASSERT_EQ(engine.ValidateAction(101, summon), kSuccess);
        engine.SubmitAction(101, summon);
        ASSERT_EQ(engine.SetActorAuto(101, ownerIsAuto), kSuccess);
        engine.SubmitAction(201, Defend());
        const auto round2 = engine.ResolveCurrentRound();

        uint32_t summonedPets = 0;
        for (const auto& actor : round2.state().actors()) {
            if (actor.actor_type() != BATTLE_ACTOR_TYPE_PET || actor.pet_id() != 7002u) continue;
            ++summonedPets;
            EXPECT_EQ(ownerIsAuto, actor.is_auto());
        }
        EXPECT_EQ(1u, summonedPets);
        EXPECT_EQ(ownerIsAuto, engine.SubmitAction(201, Defend())) << "主人自动时只等对手;手动时还要等主人和新宠";
    }
}

TEST(GuildWarBattleTest, AiDefenderAutoActsAndRound12EscalationDrawsAtMaxRounds) {
    auto data = std::make_shared<MemoryBattleDataProvider>();
    auto& dungeon = data->AddDungeon(1);
    dungeon.set_id(1);
    dungeon.set_round_limit(14);
    dungeon.set_time_limit(600);
    dungeon.set_max_team_size(5);

    CreateBattleRequest req;
    req.set_battle_id(99001);
    req.set_battle_config_id(1);
    req.set_match_mode(turnbattle::kMatchModeGuildWarSiege);
    req.set_seed(778899);
    auto* actx = req.mutable_activity_context();
    actx->set_kind(BATTLE_ACTIVITY_KIND_GUILD_WAR);
    auto* gw = actx->mutable_guild_war();
    gw->set_war_battle_kind(2);
    gw->set_leyline_id(2);
    gw->set_attacker_guild_id(100);
    gw->set_defender_guild_id(200);
    gw->set_frenzy_start_round(12);

    auto* p1 = req.add_players();
    p1->set_player_id(1001);
    p1->set_team_index(0);
    p1->set_player_name("Attacker");
    p1->set_class_id(1);
    p1->set_level(50);
    p1->set_max_health(900000);
    p1->set_max_mana(2000);
    p1->mutable_base_attributes()->set_health(900000);
    p1->mutable_base_attributes()->set_mana(2000);
    p1->mutable_base_attributes()->set_speed(100);
    p1->set_defense(500);
    auto* item = p1->add_items();
    item->set_item_table_id(1);
    item->set_count(5);

    auto* aiDef = req.add_players();
    aiDef->set_player_id(2001);
    aiDef->set_team_index(1);
    aiDef->set_player_name("GarrisonAI");
    aiDef->set_class_id(2);
    aiDef->set_level(50);
    aiDef->set_ai_controlled(true);
    aiDef->set_max_health(900000);
    aiDef->set_max_mana(2000);
    aiDef->mutable_base_attributes()->set_health(900000);
    aiDef->mutable_base_attributes()->set_mana(2000);
    aiDef->mutable_base_attributes()->set_speed(90);
    aiDef->set_defense(500);

    TurnBattleEngine engine(data);
    ASSERT_TRUE(engine.Initialize(req));
    EXPECT_TRUE(engine.IsGuildWarBattle());
    EXPECT_TRUE(engine.IsAiControlledPlayer(2001));
    EXPECT_FALSE(engine.IsAiControlledPlayer(1001));
    EXPECT_TRUE(engine.SelfItems(1001).empty());
    EXPECT_EQ(engine.EscalationStartRound(), 12u);
    EXPECT_NE(engine.ValidateAction(2001, Defend()), kSuccess);
    EXPECT_NE(engine.SetActorAuto(2001, false), kSuccess);

    // 仅提交进攻方手动指令即可全员就绪（AI 守擂方不阻塞回合），第 12 回合起进入决胜煞气，打满 14 回合判平。
    for (uint32_t round = 1; round <= 14; ++round) {
        if (round == 11) {
            EXPECT_EQ(engine.EscalationStacks(), 0u);
            EXPECT_EQ(engine.EscalationDamagePct(), 100u);
        } else if (round == 12) {
            EXPECT_EQ(engine.EscalationStacks(), 1u);
            EXPECT_EQ(engine.EscalationDamagePct(), 115u);
            EXPECT_EQ(engine.EscalationSupportPct(), 85u);
        } else if (round == 14) {
            EXPECT_EQ(engine.EscalationStacks(), 3u);
            EXPECT_EQ(engine.EscalationDamagePct(), 145u);
            EXPECT_EQ(engine.EscalationSupportPct(), 55u);
            EXPECT_EQ(engine.BuildStateSnapshot().escalation_step_pct(), 15u);
        }
        EXPECT_TRUE(engine.SubmitAction(1001, Defend()));
        engine.ResolveCurrentRound();
    }
    EXPECT_EQ(engine.Outcome(), BATTLE_OUTCOME_DRAW);

    // 起算回合只认开战时冻结的配表值，0 = 本局不启用。
    gw->clear_frenzy_start_round();
    TurnBattleEngine withoutFrenzy(data);
    ASSERT_TRUE(withoutFrenzy.Initialize(req));
    EXPECT_EQ(withoutFrenzy.EscalationStartRound(), 0u);
}

TEST(GuildWarBattleTest, RejectsMissingGuildWarActivityContext) {
    auto data = std::make_shared<MemoryBattleDataProvider>();
    auto& dungeon = data->AddDungeon(1);
    dungeon.set_id(1);
    dungeon.set_round_limit(20);
    dungeon.set_max_team_size(5);

    CreateBattleRequest req;
    req.set_battle_id(99002);
    req.set_battle_config_id(1);
    req.set_match_mode(turnbattle::kMatchModeGuildWarPvp);
    req.set_seed(112233);
    auto* p1 = req.add_players();
    p1->set_player_id(101);
    p1->set_team_index(0);
    p1->set_max_health(1000);
    p1->mutable_base_attributes()->set_health(1000);
    auto* p2 = req.add_players();
    p2->set_player_id(201);
    p2->set_team_index(1);
    p2->set_max_health(1000);
    p2->mutable_base_attributes()->set_health(1000);

    TurnBattleEngine engine(data);
    EXPECT_FALSE(engine.Initialize(req));
}

// 攻旗局没带守旗快照(无主灵脉、敌帮没登记守旗阵):守方是灵脉守卫副本模板里的镇守使怪物,
// 不再由 guild 伪造玩家快照;模板没配怪物组时拒绝开局,不回落成通用野怪。
TEST(GuildWarBattleTest, GuardianSiegeSpawnsTemplateMonsterWhenNoDefenderSnapshot) {
    constexpr uint32_t kGuardianDungeonId = 401;
    constexpr uint32_t kGuardianMonsterId = 401;
    auto data = std::make_shared<MemoryBattleDataProvider>();
    auto& dungeon = data->AddDungeon(kGuardianDungeonId);
    dungeon.set_round_limit(14);
    dungeon.set_time_limit(600);
    dungeon.set_max_team_size(5);
    auto& monster = data->AddMonster(kGuardianMonsterId);
    monster.set_health(7875);
    monster.set_strength(1525);
    monster.set_armor(980);
    monster.set_resistance(60);
    monster.set_speed(195);

    CreateBattleRequest req;
    req.set_battle_id(99003);
    req.set_battle_config_id(kGuardianDungeonId);
    req.set_match_mode(turnbattle::kMatchModeGuildWarSiege);
    req.set_seed(445566);
    auto* actx = req.mutable_activity_context();
    actx->set_kind(BATTLE_ACTIVITY_KIND_GUILD_WAR);
    auto* gw = actx->mutable_guild_war();
    gw->set_war_battle_kind(2);
    gw->set_leyline_id(1);
    gw->set_attacker_guild_id(100);
    auto* p1 = req.add_players();
    p1->set_player_id(1001);
    p1->set_team_index(0);
    p1->set_player_name("Attacker");
    p1->set_class_id(1);
    p1->set_level(50);
    p1->set_max_health(9000);
    p1->mutable_base_attributes()->set_health(9000);
    p1->mutable_base_attributes()->set_speed(100);

    data->SetDungeonMonsters(kGuardianDungeonId, {});
    TurnBattleEngine noMonsterGroup(data);
    EXPECT_FALSE(noMonsterGroup.Initialize(req));

    data->SetDungeonMonsters(kGuardianDungeonId, {kGuardianMonsterId});
    TurnBattleEngine engine(data);
    ASSERT_TRUE(engine.Initialize(req));
    uint32_t guardians = 0;
    for (const auto snapshot = engine.BuildStateSnapshot(); const auto& actor : snapshot.actors()) {
        if (actor.team_index() != 1) {
            continue;
        }
        ++guardians;
        EXPECT_EQ(actor.actor_type(), BATTLE_ACTOR_TYPE_MONSTER);
        EXPECT_EQ(actor.monster_table_id(), kGuardianMonsterId);
        EXPECT_EQ(actor.max_health(), 7875u);
        EXPECT_EQ(actor.capture_pet_table_id(), 0u);
    }
    EXPECT_EQ(guardians, 1u);
}

TEST(RankedBattleTest, PrepThreeSkillBanFullFlowCopyBlockAutoFallbackAndTeamAggregation) {
    auto data = std::make_shared<MemoryBattleDataProvider>();
    auto& dungeon = data->AddDungeon(5);
    dungeon.set_id(5);
    dungeon.set_round_limit(20);
    dungeon.set_max_team_size(5);

    auto addConfiguredActive = [&](uint32_t id, uint32_t banCat, uint32_t actionTags, uint32_t seasonId = 0) {
        auto& s = data->AddSkill(id);
        s.add_skill_type(1);  // General active
        s.set_max_rank(5);
        s.set_battle_model(1);
        s.set_ability_kind(1);
        s.set_caster_mask(1);
        s.set_target_team(1);
        s.set_max_targets(5);
        s.set_action_tags(actionTags);
        s.set_attack_multiplier(1.0);
        s.set_ban_pool_category(banCat);
        s.set_season_id(seasonId);
        auto& b = data->AddBuff(id * 10);
        b.set_battle_op(1);  // DirectDamage
        s.add_effect(id * 10);
    };
    // 豁免基础技能 + 5 个可禁技能 + 1 个 A41 玄镜映法 + 1 个过期赛季技
    addConfiguredActive(10002, 0, 1);     // 豁免
    addConfiguredActive(10020, 1, 16);    // 控场
    addConfiguredActive(10023, 1, 16);    // 控场
    addConfiguredActive(10038, 1, 16);    // 控场
    addConfiguredActive(10040, 3, 8);     // 护盾
    addConfiguredActive(10035, 3, 16);    // 断脉
    addConfiguredActive(15101, 2, 2, 2);  // S2 赛季技（S1 不可入池）

    auto& copySkill = data->AddSkill(10041);
    copySkill.add_skill_type(1);
    copySkill.set_max_rank(5);
    copySkill.set_battle_model(1);
    copySkill.set_ability_kind(1);
    copySkill.set_caster_mask(1);
    copySkill.set_target_team(1);
    copySkill.set_max_targets(1);
    copySkill.set_action_tags(8);
    copySkill.set_forbid_copy(1);
    copySkill.set_ban_pool_category(3);
    auto& copyBuff = data->AddBuff(100410);
    copyBuff.set_battle_op(19);  // CopyTargetSkill
    copySkill.add_effect(100410);

    // 1. 3V3 锦标赛：检验 25 秒窗、对手/观众脱敏、共识/顺位/队长决胜聚合、双边撞车去重与全链路拦截。
    CreateBattleRequest req;
    req.set_battle_id(99801);
    req.set_battle_config_id(5);
    req.set_match_mode(turnbattle::kMatchModeSeasonTournament);
    req.set_seed(8888);
    auto* tctx = req.mutable_tournament_context();
    tctx->set_season_id(1);
    tctx->set_match_id(10);
    tctx->set_best_of(3);
    tctx->set_game_index(1);
    tctx->set_skill_ban_slots_per_team(3);

    auto addPlayer = [&](uint64_t pid, uint32_t team, bool captain) {
        auto* p = req.add_players();
        p->set_player_id(pid);
        p->set_team_index(team);
        p->set_is_team_captain(captain);
        p->set_active_season_id(1);
        p->set_level(30);
        p->set_max_health(8000);
        p->set_max_mana(1000);
        p->mutable_base_attributes()->set_health(8000);
        p->mutable_base_attributes()->set_mana(1000);
        p->mutable_base_attributes()->set_speed(200);
        p->set_physical_attack(300);
        p->set_magic_attack(300);
        p->set_defense(100);
        for (uint32_t sid : {10002u, 10020u, 10023u, 10038u, 10040u, 10035u, 10041u}) {
            p->add_skill_table_ids(sid);
            (*p->mutable_skill_ranks())[sid] = 1;
        }
    };
    addPlayer(101, 0, true);
    addPlayer(102, 0, false);
    addPlayer(103, 0, false);
    addPlayer(201, 1, true);
    addPlayer(202, 1, false);
    addPlayer(203, 1, false);

    TurnBattleEngine engine(data);
    ASSERT_TRUE(engine.Initialize(req));
    ASSERT_TRUE(engine.IsInPrepPhase());
    EXPECT_EQ(engine.PrepDurationSeconds(), turnbattle::kTacticalPrepWithBanDurationSeconds);
    EXPECT_EQ(engine.PrepTimeoutMs(), turnbattle::kTacticalPrepWithBanTimeoutMs);

    // 校验非法提名被拒：豁免基础技 10002、过期赛季技 15101、重复 ID、超 3 个。
    EXPECT_EQ(engine.UpdateBattlePrep(101, 0, 0, false, nullptr, true, {10002}), kInvalidParameter);
    EXPECT_EQ(engine.UpdateBattlePrep(101, 0, 0, false, nullptr, true, {15101}), kInvalidParameter);
    EXPECT_EQ(engine.UpdateBattlePrep(101, 0, 0, false, nullptr, true, {10020, 10020}), kInvalidParameter);
    EXPECT_EQ(engine.UpdateBattlePrep(101, 0, 0, false, nullptr, true, {10020, 10023, 10038, 10040}),
              kInvalidParameter);

    // A 队：101(队长) 提 [10038, 10040, 10035]，102 提 [10020, 10040]，103 挂机不提。
    // 聚合预期：10040(2 票共识第一) -> 10038(1 票, rank0, 队长) -> 10020(1 票, rank0, 非队长)。
    BattlePrepState prep101;
    ASSERT_EQ(engine.UpdateBattlePrep(101, 0, 0, false, &prep101, true, {10038, 10040, 10035}), kSuccess);
    ASSERT_EQ(engine.UpdateBattlePrep(102, 0, 0, false, &prep101, true, {10020, 10040}), kSuccess);
    ASSERT_EQ(prep101.team_effective_ban_skill_ids_size(), 3);
    EXPECT_EQ(prep101.team_effective_ban_skill_ids(0), 10040u);
    EXPECT_EQ(prep101.team_effective_ban_skill_ids(1), 10038u);
    EXPECT_EQ(prep101.team_effective_ban_skill_ids(2), 10020u);

    // 只点锁定（updateBannedSkills=false）绝不清空既有禁招；锁定后再改禁招被拒。
    ASSERT_EQ(engine.UpdateBattlePrep(101, 0, 0, true, nullptr, false, {}), kSuccess);
    EXPECT_EQ(engine.UpdateBattlePrep(101, 0, 0, true, nullptr, true, {10023}), kFeatureUnavailable);

    // 敌方 201 与观众 0 视角严密脱敏：看不到 A 队提名或聚合结果。
    BattleStateS2C enemyView;
    engine.FillPrepStateForViewer(enemyView, 201, 99999);
    EXPECT_EQ(enemyView.prep_state().team_effective_ban_skill_ids_size(), 0);
    for (const auto& ps : enemyView.prep_state().team_states()) {
        EXPECT_EQ(ps.team_index(), 1u);
    }
    BattleStateS2C obsView;
    engine.FillPrepStateForViewer(obsView, 0, 99999);
    EXPECT_TRUE(obsView.prep_state().active());
    EXPECT_EQ(obsView.prep_state().duration_seconds(), 25u);
    EXPECT_EQ(obsView.prep_state().team_states_size(), 0);
    EXPECT_EQ(obsView.prep_state().ban_candidate_skill_ids_size(), 0);
    EXPECT_EQ(obsView.prep_state().team_effective_ban_skill_ids_size(), 0);

    // B 队：201 提 [10038, 10023]（与 A 队 10038 撞车，未填满 3 槽也不随机代填）。
    ASSERT_EQ(engine.UpdateBattlePrep(201, 0, 0, true, nullptr, true, {10038, 10023}), kSuccess);
    ASSERT_TRUE(engine.FinalizePrepPhase());

    const auto startSnap = engine.BuildStateSnapshot();
    ASSERT_EQ(startSnap.team_a_banned_skill_ids_size(), 3);
    ASSERT_EQ(startSnap.team_b_banned_skill_ids_size(), 2);
    // 去重合并后 4 招：10020, 10023, 10038, 10040
    ASSERT_EQ(startSnap.banned_skill_ids_size(), 4);
    EXPECT_EQ(startSnap.banned_skill_ids(0), 10020u);
    EXPECT_EQ(startSnap.banned_skill_ids(1), 10023u);
    EXPECT_EQ(startSnap.banned_skill_ids(2), 10038u);
    EXPECT_EQ(startSnap.banned_skill_ids(3), 10040u);

    // 双方均不可手动施放被禁技能（回 kSkillBannedInBattle），未禁技能与基础豁免技正常放行。
    BattleAction castBanned;
    castBanned.set_action_type(BATTLE_ACTION_SKILL);
    castBanned.set_skill_table_id(10038);
    castBanned.set_target_id(201);
    EXPECT_EQ(engine.ValidateAction(101, castBanned), kSkillBannedInBattle);
    castBanned.set_target_id(101);
    EXPECT_EQ(engine.ValidateAction(201, castBanned), kSkillBannedInBattle);

    BattleAction castAllowed;
    castAllowed.set_action_type(BATTLE_ACTION_SKILL);
    castAllowed.set_skill_table_id(10002);
    castAllowed.set_target_id(201);
    EXPECT_EQ(engine.ValidateAction(101, castAllowed), kSuccess);

    // 自动战斗不得放出任何被禁技能；且 A41 玄镜映法不得复制被禁技能。
    ASSERT_EQ(engine.SetActorAuto(101, true), kSuccess);
    BattleAction castCopy;
    castCopy.set_action_type(BATTLE_ACTION_SKILL);
    castCopy.set_skill_table_id(10041);
    castCopy.set_target_id(201);
    ASSERT_EQ(engine.ValidateAction(102, castCopy), kSuccess);
    engine.SubmitAction(102, castCopy);
    for (uint64_t pid : {103u, 201u, 202u, 203u}) {
        engine.SubmitAction(pid, Defend());
    }
    const auto r1 = engine.ResolveCurrentRound();
    for (const auto& ev : r1.events()) {
        if (ev.event_type() == BATTLE_EVENT_SKILL) {
            EXPECT_FALSE(engine.IsSkillBanned(ev.skill_table_id()));
        }
    }

    // 2. 切磋坊 1V1：免费预设与 3 Ban 互斥拒开；自养切磋开 3 Ban 进入 25 秒纯禁招。
    CreateBattleRequest badDuel = req;
    badDuel.clear_tournament_context();
    badDuel.set_match_mode(3);
    badDuel.mutable_custom_duel_rules()->set_use_free_preset(true);
    badDuel.mutable_custom_duel_rules()->set_skill_ban_slots_per_team(3);
    TurnBattleEngine badDuelEngine(data);
    EXPECT_FALSE(badDuelEngine.Initialize(badDuel));

    CreateBattleRequest goodDuel = req;
    goodDuel.clear_tournament_context();
    goodDuel.clear_players();
    goodDuel.set_match_mode(3);
    goodDuel.mutable_custom_duel_rules()->set_use_free_preset(false);
    goodDuel.mutable_custom_duel_rules()->set_skill_ban_slots_per_team(3);
    *goodDuel.add_players() = req.players(0);
    *goodDuel.add_players() = req.players(3);
    TurnBattleEngine duelEngine(data);
    ASSERT_TRUE(duelEngine.Initialize(goodDuel));
    EXPECT_TRUE(duelEngine.IsInPrepPhase());
    EXPECT_EQ(duelEngine.PrepDurationSeconds(), 25u);
}

TEST(RankedBattleTest, RivalryPrepRedactionRevengeAndFeaturedBuildSnapshot) {
    auto data = std::make_shared<MemoryBattleDataProvider>();
    auto& dungeon = data->AddDungeon(5);
    dungeon.set_id(5);
    dungeon.set_round_limit(20);
    dungeon.set_max_team_size(5);
    for (uint32_t sid : {10002u, 10018u}) {
        auto& s = data->AddSkill(sid);
        s.add_skill_type(1);
        s.set_max_rank(5);
        s.set_battle_model(1);
        s.set_ability_kind(1);
        s.set_caster_mask(1);
        s.set_target_team(1);
        s.set_max_targets(1);
        s.set_attack_multiplier(1.0);
        auto& b = data->AddBuff(sid * 10);
        b.set_battle_op(1);
        s.add_effect(sid * 10);
    }

    auto makeSeal = [](uint32_t id, uint32_t effectId) {
        SeasonSealEffect s;
        s.set_season_id(1);
        s.set_seal_id(id);
        s.set_effect_id(effectId);
        s.set_bonus_bps(1000);
        s.set_per_round_limit(1);
        s.set_battle_limit(effectId == 7 ? 2 : 1);
        return s;
    };
    const auto seal101 = makeSeal(101, 7);
    const auto seal103 = makeSeal(103, 1);

    auto makePet = [](uint64_t petId, uint64_t ownerId, uint32_t tableId, const char* name) {
        BattlePetSnapshot p;
        p.set_pet_id(petId);
        p.set_owner_player_id(ownerId);
        p.set_pet_table_id(tableId);
        p.set_pet_name(name);
        p.set_level(30);
        p.set_max_health(2000);
        p.set_max_mana(500);
        p.set_physical_attack(100);
        p.set_defense(50);
        p.mutable_base_attributes()->set_health(2000);
        p.mutable_base_attributes()->set_mana(500);
        p.mutable_base_attributes()->set_speed(150);
        return p;
    };

    CreateBattleRequest req;
    req.set_battle_id(99601);
    req.set_battle_config_id(5);
    req.set_match_mode(6);  // MATCH_MODE_PVP_TEAM
    req.set_seed(601);
    auto* rctx = req.mutable_ranked_context();
    rctx->set_season_id(1);
    rctx->set_season_key("s1");
    rctx->set_rank_generation(1);
    rctx->set_rule_version(2);
    rctx->set_team_size(1);
    rctx->set_use_free_preset(false);

    auto* r1 = rctx->add_rivalry_encounters();
    r1->set_player_id(101);
    r1->set_opponent_id(201);
    r1->set_wins(1);
    r1->set_losses(2);
    r1->set_revenge_target(true);

    auto* r2 = rctx->add_rivalry_encounters();
    r2->set_player_id(201);
    r2->set_opponent_id(101);
    r2->set_opponent_name("青云");
    r2->set_wins(2);
    r2->set_losses(1);
    r2->set_revenge_target(false);

    auto* p1 = req.add_players();
    p1->set_player_id(101);
    p1->set_team_index(0);
    p1->set_player_name("青云");
    p1->set_level(30);
    p1->set_active_season_id(1);
    p1->set_max_health(10000);
    p1->mutable_base_attributes()->set_health(10000);
    p1->mutable_base_attributes()->set_mana(2000);
    p1->mutable_base_attributes()->set_speed(300);
    p1->set_physical_attack(6000);
    p1->set_defense(100);
    p1->add_skill_table_ids(10002);
    p1->add_skill_table_ids(10018);
    (*p1->mutable_skill_ranks())[10002] = 1;
    (*p1->mutable_skill_ranks())[10018] = 1;
    *p1->mutable_equipment_effects()->mutable_season_seal() = seal101;
    *p1->add_available_season_seals() = seal101;
    *p1->add_available_season_seals() = seal103;
    *p1->add_pets() = makePet(5001, 101, 6, "绛铃");
    *p1->add_standby_pets() = makePet(5002, 101, 12, "苍嶂麟");

    auto* p2 = req.add_players();
    p2->set_player_id(201);
    p2->set_team_index(1);
    p2->set_player_name("玄烈");
    p2->set_level(30);
    p2->set_active_season_id(1);
    p2->set_max_health(500);
    p2->mutable_base_attributes()->set_health(500);
    p2->mutable_base_attributes()->set_mana(500);
    p2->mutable_base_attributes()->set_speed(100);
    p2->set_physical_attack(100);
    p2->set_defense(0);
    p2->add_skill_table_ids(10002);
    *p2->mutable_equipment_effects()->mutable_season_seal() = seal101;
    *p2->add_available_season_seals() = seal101;

    TurnBattleEngine engine(data);
    ASSERT_TRUE(engine.Initialize(req));
    ASSERT_TRUE(engine.IsInPrepPhase());

    // 视角脱敏：101 看到自己的宿敌（并自动补全对手名“玄烈”），201 看到自己的视角，观众 0 必须清空。
    BattleStateS2C s101;
    engine.FillPrepStateForViewer(s101, 101, 999);
    ASSERT_EQ(s101.prep_state().self_rivalries_size(), 1);
    EXPECT_EQ(s101.prep_state().self_rivalries(0).opponent_id(), 201u);
    EXPECT_EQ(s101.prep_state().self_rivalries(0).opponent_name(), "玄烈");
    EXPECT_TRUE(s101.prep_state().self_rivalries(0).revenge_target());

    BattleStateS2C s201;
    engine.FillPrepStateForViewer(s201, 201, 999);
    ASSERT_EQ(s201.prep_state().self_rivalries_size(), 1);
    EXPECT_FALSE(s201.prep_state().self_rivalries(0).revenge_target());

    BattleStateS2C obs;
    engine.FillPrepStateForViewer(obs, 0, 999);
    EXPECT_EQ(obs.prep_state().self_rivalries_size(), 0);

    // 101 变阵换 103 赛季印 + 5002 苍嶂麟(tableId=12)并锁定，首回合击杀 201 完成雪耻复仇。
    ASSERT_EQ(engine.UpdateBattlePrep(101, 103, 5002, true), kSuccess);
    ASSERT_EQ(engine.UpdateBattlePrep(201, 0, 0, true), kSuccess);
    ASSERT_TRUE(engine.FinalizePrepPhase());

    EXPECT_EQ(engine.ValidateAction(101, Attack(201)), kSuccess);
    engine.SubmitAction(101, Attack(201));
    engine.SubmitAction(201, Defend());
    engine.ResolveCurrentRound();
    ASSERT_EQ(engine.Outcome(), BATTLE_OUTCOME_SIDE_A_WIN);

    const auto settleA = engine.BuildSettlement(101);
    EXPECT_TRUE(settleA.revenged_rival());
    EXPECT_EQ(settleA.revenged_opponent_name(), "玄烈");
    EXPECT_EQ(settleA.revenged_wins_after(), 2u);
    EXPECT_EQ(settleA.revenged_losses_after(), 2u);
    EXPECT_EQ(settleA.final_season_seal_id(), 103u);
    EXPECT_EQ(settleA.starter_pet_table_id(), 12u);
    EXPECT_EQ(settleA.player_display_name(), "青云");
    ASSERT_GE(settleA.core_skill_ids_size(), 2);
    EXPECT_EQ(settleA.core_skill_ids(0), 10002u);
    EXPECT_EQ(settleA.rematch_opponent_id(), 201u);
    EXPECT_EQ(settleA.rematch_opponent_name(), "玄烈");

    const auto settleB = engine.BuildSettlement(201);
    EXPECT_FALSE(settleB.revenged_rival());
    EXPECT_EQ(settleB.rematch_opponent_id(), 101u);
    EXPECT_EQ(settleB.rematch_opponent_name(), "青云");
}

TEST(RankedBattleTest, PrepSkillBanV2ProtectCounterAndTeammateEquippedSkills) {
    auto data = std::make_shared<MemoryBattleDataProvider>();
    auto& dungeon = data->AddDungeon(5);
    dungeon.set_id(5);
    dungeon.set_round_limit(20);
    dungeon.set_max_team_size(5);

    auto addConfiguredActive = [&](uint32_t id, uint32_t banCat, uint32_t actionTags) {
        auto& s = data->AddSkill(id);
        s.add_skill_type(1);
        s.set_max_rank(5);
        s.set_battle_model(1);
        s.set_ability_kind(1);
        s.set_caster_mask(3);  // 人宠共用方便测灵宠技能提示
        s.set_target_team(1);
        s.set_max_targets(5);
        s.set_action_tags(actionTags);
        s.set_attack_multiplier(1.0);
        s.set_ban_pool_category(banCat);
        auto& b = data->AddBuff(id * 10);
        b.set_battle_op(1);
        s.add_effect(id * 10);
    };
    addConfiguredActive(10002, 0, 1);   // 豁免
    addConfiguredActive(10020, 1, 16);  // S1
    addConfiguredActive(10023, 1, 16);  // S2
    addConfiguredActive(10038, 1, 16);  // S3
    addConfiguredActive(10040, 3, 8);   // S4
    addConfiguredActive(10035, 3, 16);  // S5
    addConfiguredActive(11006, 4, 8);   // Pet skill A
    addConfiguredActive(11007, 4, 8);   // Pet skill B

    auto makePet = [](uint64_t petId, uint64_t ownerId, uint32_t skillId) {
        BattlePetSnapshot p;
        p.set_pet_id(petId);
        p.set_pet_table_id(6);
        p.set_owner_player_id(ownerId);
        p.set_pet_name("灵宠");
        p.set_level(30);
        p.set_max_health(2000);
        p.set_max_mana(500);
        p.set_physical_attack(100);
        p.set_defense(50);
        p.mutable_base_attributes()->set_health(2000);
        p.mutable_base_attributes()->set_mana(500);
        p.mutable_base_attributes()->set_speed(150);
        p.add_skill_table_ids(skillId);
        (*p.mutable_skill_ranks())[skillId] = 1;
        return p;
    };

    auto makePlayer = [&](CreateBattleRequest& req, uint64_t pid, uint32_t team, bool captain,
                          std::initializer_list<uint32_t> skills) {
        auto* p = req.add_players();
        p->set_player_id(pid);
        p->set_team_index(team);
        p->set_is_team_captain(captain);
        p->set_player_name("道友");
        p->set_level(30);
        p->set_active_season_id(1);
        p->set_max_health(5000);
        p->mutable_base_attributes()->set_health(5000);
        p->mutable_base_attributes()->set_mana(2000);
        p->mutable_base_attributes()->set_speed(200);
        p->set_physical_attack(500);
        p->set_defense(100);
        for (uint32_t sid : skills) {
            p->add_skill_table_ids(sid);
            (*p->mutable_skill_ranks())[sid] = 1;
        }
        return p;
    };

    // 场景 1：3V3 队友已带动态刷新 + 护招投票（队长决胜 / 多数胜出）+ 破禁化解恢复可用
    CreateBattleRequest req;
    req.set_battle_id(99701);
    req.set_battle_config_id(5);
    req.set_match_mode(6);  // MATCH_MODE_PVP_TEAM
    req.set_seed(701);
    auto* rctx = req.mutable_ranked_context();
    rctx->set_season_id(1);
    rctx->set_season_key("s1");
    rctx->set_rank_generation(1);
    rctx->set_rule_version(2);
    rctx->set_team_size(3);
    rctx->set_skill_ban_slots_per_team(3);

    makePlayer(req, 101, 0, true, {10002, 10020, 10040});
    auto* p102 = makePlayer(req, 102, 0, false, {10002, 10023});
    *p102->add_pets() = makePet(6001, 102, 11006);
    *p102->add_standby_pets() = makePet(6002, 102, 11007);
    makePlayer(req, 103, 0, false, {10002, 10035});
    makePlayer(req, 201, 1, true, {10002, 10020, 10038, 10040});

    TurnBattleEngine engine(data);
    ASSERT_TRUE(engine.Initialize(req));
    ASSERT_TRUE(engine.IsInPrepPhase());

    // 1. 视角脱敏与「队友已带」：101 看到 102(10023 + 首发宠11006) 与 103(10035)，绝不含自己独有的 10020/10040 或敌方 10038
    BattleStateS2C s101;
    engine.FillPrepStateForViewer(s101, 101, 999);
    EXPECT_EQ(s101.prep_state().skill_protect_slots_per_team(), 1u);
    std::vector<uint32_t> equipped101(s101.prep_state().teammate_equipped_skill_ids().begin(),
                                      s101.prep_state().teammate_equipped_skill_ids().end());
    EXPECT_EQ(equipped101, (std::vector<uint32_t>{10023u, 10035u, 11006u}));

    // 观众视角：可见槽数，清空护招与队友技能
    BattleStateS2C obs;
    engine.FillPrepStateForViewer(obs, 0, 999);
    EXPECT_EQ(obs.prep_state().skill_protect_slots_per_team(), 1u);
    EXPECT_EQ(obs.prep_state().team_effective_protected_skill_id(), 0u);
    EXPECT_EQ(obs.prep_state().teammate_equipped_skill_ids_size(), 0);

    // 102 临场把首发宠换成 6002（携带 11007），101 视角立刻刷新为 11007
    ASSERT_EQ(engine.UpdateBattlePrep(102, 0, 6002, false), kSuccess);
    engine.FillPrepStateForViewer(s101, 101, 999);
    equipped101.assign(s101.prep_state().teammate_equipped_skill_ids().begin(),
                       s101.prep_state().teammate_equipped_skill_ids().end());
    EXPECT_EQ(equipped101, (std::vector<uint32_t>{10023u, 10035u, 11007u}));

    // 2. 合法性校验：非白名单护招拒、与本人禁招同招拒、单次请求原子转移禁→保放行
    EXPECT_EQ(engine.UpdateBattlePrep(101, 0, 0, false, nullptr, false, {}, true, 10002), kInvalidParameter);
    ASSERT_EQ(engine.UpdateBattlePrep(101, 0, 0, false, nullptr, true, {10020, 10023, 10038}), kSuccess);
    EXPECT_EQ(engine.UpdateBattlePrep(101, 0, 0, false, nullptr, false, {}, true, 10020), kInvalidParameter);
    // 单次原子操作把 10040 设为护招、保留 [10020,10023,10038] 为禁招
    BattlePrepState out101;
    ASSERT_EQ(engine.UpdateBattlePrep(101, 0, 0, false, &out101, false, {}, true, 10040), kSuccess);
    EXPECT_EQ(out101.team_effective_protected_skill_id(), 10040u);

    // 102 投护招 10035（与队长 101 平票 1:1 -> 队长 10040 胜出）
    BattlePrepState out102;
    ASSERT_EQ(engine.UpdateBattlePrep(102, 0, 0, false, &out102, false, {}, true, 10035), kSuccess);
    EXPECT_EQ(out102.team_effective_protected_skill_id(), 10040u);

    // 103 也投护招 10035（2:1 共识胜出 -> 切为 10035）；随后 103 改投 10040 锁定
    BattlePrepState out103;
    ASSERT_EQ(engine.UpdateBattlePrep(103, 0, 0, false, &out103, false, {}, true, 10035), kSuccess);
    EXPECT_EQ(out103.team_effective_protected_skill_id(), 10035u);
    ASSERT_EQ(engine.UpdateBattlePrep(103, 0, 0, true, &out103, false, {}, true, 10040), kSuccess);
    EXPECT_EQ(out103.team_effective_protected_skill_id(), 10040u);
    // 锁定后不可改护招
    EXPECT_EQ(engine.UpdateBattlePrep(103, 0, 0, true, nullptr, false, {}, true, 10035), kFeatureUnavailable);

    // 敌方 201 禁 [10038, 10040, 10035]（与 A 队撞车 10038，并禁了 A 队护招 10040）、护招 10020（反制 A 队禁招 10020）
    ASSERT_EQ(engine.UpdateBattlePrep(101, 0, 0, true), kSuccess);
    ASSERT_EQ(engine.UpdateBattlePrep(102, 0, 0, true), kSuccess);
    ASSERT_EQ(engine.UpdateBattlePrep(201, 0, 0, true, nullptr, true, {10038, 10040, 10035}, true, 10020), kSuccess);
    ASSERT_TRUE(engine.FinalizePrepPhase());

    const auto state = engine.BuildStateSnapshot();
    EXPECT_EQ(state.team_a_protected_skill_id(), 10040u);
    EXPECT_EQ(state.team_b_protected_skill_id(), 10020u);
    std::vector<uint32_t> countered(state.countered_ban_skill_ids().begin(), state.countered_ban_skill_ids().end());
    std::vector<uint32_t> banned(state.banned_skill_ids().begin(), state.banned_skill_ids().end());
    EXPECT_EQ(countered, (std::vector<uint32_t>{10020u, 10040u}));
    EXPECT_EQ(banned, (std::vector<uint32_t>{10023u, 10035u, 10038u}));

    // 破禁化解的 10020 / 10040 恢复可用；未化解的 10038 仍被禁（kSkillBannedInBattle）
    BattleAction cast10020;
    cast10020.set_action_type(BATTLE_ACTION_SKILL);
    cast10020.set_skill_table_id(10020);
    cast10020.set_target_id(201);
    EXPECT_EQ(engine.ValidateAction(101, cast10020), kSuccess);

    BattleAction cast10040;
    cast10040.set_action_type(BATTLE_ACTION_SKILL);
    cast10040.set_skill_table_id(10040);
    cast10040.set_target_id(201);
    EXPECT_EQ(engine.ValidateAction(101, cast10040), kSuccess);

    BattleAction cast10038;
    cast10038.set_action_type(BATTLE_ACTION_SKILL);
    cast10038.set_skill_table_id(10038);
    cast10038.set_target_id(101);
    EXPECT_EQ(engine.ValidateAction(201, cast10038), kSkillBannedInBattle);

    // 场景 2：双边同禁 10038 + 仅单边护招 10038（不可化解自己同队禁招，确保 countered 与 banned 严格互斥）
    CreateBattleRequest req2;
    req2.set_battle_id(99702);
    req2.set_battle_config_id(5);
    req2.set_match_mode(6);
    req2.set_seed(702);
    *req2.mutable_ranked_context() = *rctx;
    makePlayer(req2, 101, 0, true, {10002, 10038});
    makePlayer(req2, 201, 1, true, {10002, 10038});
    makePlayer(req2, 202, 1, false, {10002, 10038});

    TurnBattleEngine engine2(data);
    ASSERT_TRUE(engine2.Initialize(req2));
    ASSERT_EQ(engine2.UpdateBattlePrep(101, 0, 0, true, nullptr, true, {10038}), kSuccess);
    ASSERT_EQ(engine2.UpdateBattlePrep(201, 0, 0, true, nullptr, true, {10038}), kSuccess);
    ASSERT_EQ(engine2.UpdateBattlePrep(202, 0, 0, true, nullptr, false, {}, true, 10038), kSuccess);
    ASSERT_TRUE(engine2.FinalizePrepPhase());

    const auto state2 = engine2.BuildStateSnapshot();
    EXPECT_TRUE(engine2.IsSkillBanned(10038));
    EXPECT_EQ(state2.countered_ban_skill_ids_size(), 0);
}


// 守旗阵托管快照是成员登记时抓拍的,开打时配表与灵宠归属都可能已经变了(docs/planning/guild-play-v2-implementation-plan.md
// 「守旗阵按成员真实养成登记」):装备效果对不上就不带装备上阵;灵宠已在真人快照里(交易给了进攻方)或已被排在前面的
// 守方带上,就不上场;带技能的守方灵宠一直托管,全员就绪不等它。真人快照对不上照旧拒绝开局。
TEST(GuildWarBattleTest, StaleGarrisonSnapshotFightsWithoutWhatNoLongerFits) {
    constexpr uint64_t kAttacker = 1001;
    constexpr uint64_t kStaleGuard = 2001;    // 装备效果已对不上、灵宠已交易给进攻方
    constexpr uint64_t kSkilledGuard = 2002;  // 灵宠带技能等级
    constexpr uint64_t kLateGuard = 2003;     // 与上一名守方登记了同一只灵宠
    constexpr uint64_t kTradedPet = 7001;
    constexpr uint64_t kSkilledPet = 7002;
    constexpr uint32_t kPetSkill = 9301;
    auto data = std::make_shared<MemoryBattleDataProvider>();
    auto& dungeon = data->AddDungeon(1);
    dungeon.set_id(1);
    dungeon.set_round_limit(14);
    dungeon.set_time_limit(600);
    dungeon.set_max_team_size(5);
    data->AddPet(12);
    auto& skill = data->AddSkill(kPetSkill);
    skill.set_battle_model(1);
    skill.set_caster_mask(2);
    skill.set_unlock_level(1);
    skill.set_max_rank(10);

    const auto makeRequest = [&]() {
        CreateBattleRequest req;
        req.set_battle_id(99004);
        req.set_battle_config_id(1);
        req.set_match_mode(turnbattle::kMatchModeGuildWarSiege);
        req.set_seed(990044);
        auto* actx = req.mutable_activity_context();
        actx->set_kind(BATTLE_ACTIVITY_KIND_GUILD_WAR);
        auto* gw = actx->mutable_guild_war();
        gw->set_war_battle_kind(2);
        gw->set_leyline_id(2);
        gw->set_attacker_guild_id(100);
        gw->set_defender_guild_id(200);
        const auto addPlayer = [&req](uint64_t playerId, uint32_t team, bool ai) {
            auto* p = req.add_players();
            p->set_player_id(playerId);
            p->set_team_index(team);
            p->set_ai_controlled(ai);
            p->set_class_id(1);
            p->set_level(50);
            p->set_max_health(900000);
            p->set_max_mana(2000);
            p->mutable_base_attributes()->set_health(900000);
            p->mutable_base_attributes()->set_mana(2000);
            p->mutable_base_attributes()->set_speed(100);
            return p;
        };
        const auto addPet = [](BattlePlayerSnapshot* owner, uint64_t petId) {
            auto* pet = owner->add_pets();
            pet->set_pet_id(petId);
            pet->set_owner_player_id(owner->player_id());
            pet->set_pet_table_id(12);
            pet->set_level(30);
            pet->set_max_health(5000);
            pet->mutable_base_attributes()->set_health(5000);
            pet->mutable_base_attributes()->set_speed(80);
            return pet;
        };
        addPet(addPlayer(kAttacker, 0, false), kTradedPet);
        auto* stale = addPlayer(kStaleGuard, 1, true);
        for (uint64_t item : {11, 12, 13}) {  // 法宝上限 2 件:这份装备效果在当前规则下不合法
            auto* artifact = stale->mutable_equipment_effects()->add_artifacts();
            artifact->set_item_id(item);
            artifact->set_effect_id(1);
        }
        addPet(stale, kTradedPet);
        (*addPet(addPlayer(kSkilledGuard, 1, true), kSkilledPet)->mutable_skill_ranks())[kPetSkill] = 1;
        addPet(addPlayer(kLateGuard, 1, true), kSkilledPet);
        return req;
    };

    TurnBattleEngine engine(data);
    ASSERT_TRUE(engine.Initialize(makeRequest())) << "旧守旗快照不该拦住整局攻旗";
    uint64_t skilledPetActor = 0;
    std::map<uint64_t, uint64_t> petOwnerByPetId;
    for (const auto snapshot = engine.BuildStateSnapshot(); const auto& actor : snapshot.actors()) {
        if (actor.actor_id() == kStaleGuard) {
            EXPECT_FALSE(actor.has_equipment_effects()) << "对不上的装备效果不带";
        }
        if (actor.actor_type() != BATTLE_ACTOR_TYPE_PET) {
            continue;
        }
        EXPECT_TRUE(petOwnerByPetId.emplace(actor.pet_id(), actor.owner_player_id()).second) << "同一只灵宠只上场一次";
        if (actor.pet_id() == kSkilledPet) {
            skilledPetActor = actor.actor_id();
            EXPECT_TRUE(actor.is_auto()) << "守方灵宠没有真人出指令,一直托管";
        }
    }
    EXPECT_EQ(kAttacker, petOwnerByPetId[kTradedPet]) << "灵宠已在进攻方的真人快照里,守方那份不上场";
    EXPECT_EQ(kSkilledGuard, petOwnerByPetId[kSkilledPet]) << "守方之间按快照顺序先到先得";
    EXPECT_EQ(2u, petOwnerByPetId.size());
    ASSERT_NE(0u, skilledPetActor);
    EXPECT_TRUE(engine.SubmitAction(kAttacker, Defend())) << "进攻方交了指令就全员就绪,不等守方的灵宠到超时";

    auto liveWithBadEquipment = makeRequest();
    for (uint64_t item : {21, 22, 23}) {
        auto* artifact = liveWithBadEquipment.mutable_players(0)->mutable_equipment_effects()->add_artifacts();
        artifact->set_item_id(item);
        artifact->set_effect_id(1);
    }
    TurnBattleEngine strict(data);
    EXPECT_FALSE(strict.Initialize(liveWithBadEquipment)) << "真人快照取自这一刻,对不上照旧拒绝开局";
}

}  // namespace
