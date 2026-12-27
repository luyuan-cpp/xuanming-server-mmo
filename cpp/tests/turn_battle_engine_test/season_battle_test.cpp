// Battle 引擎侧赛季技能复核与单槽赛季印（方案 A）机制回归测试（docs/design/season-skills-and-seal-design.md）。

#include <gtest/gtest.h>

#include <algorithm>
#include <cstdint>
#include <functional>
#include <map>
#include <memory>
#include <utility>
#include <vector>

#include "memory_battle_data_provider.h"
#include "system/combat_damage_rules.h"
#include "system/season_rules.h"
#include "system/trial_journal_rules.h"
#include "system/turn_battle_engine.h"
#include "system/battle_replay_recorder.h"
#include "table/proto/tip/common_error_tip.pb.h"

namespace {

using turnbattle::BattleEffectOp;
using turnbattle::BattleModifier;
using turnbattle::TurnBattleEngine;

constexpr uint64_t kHero = 101;
constexpr uint64_t kEnemy = 201;

BattleAction Command(eBattleActionType type, uint64_t target = 0, uint32_t skill = 0) {
    BattleAction action;
    action.set_action_type(type);
    action.set_target_id(target);
    action.set_skill_table_id(skill);
    return action;
}

const BattleActorState& ActorOf(const BattleStateS2C& state, uint64_t id) {
    for (const auto& actor : state.actors()) {
        if (actor.actor_id() == id) return actor;
    }
    ADD_FAILURE() << "Missing actor " << id;
    return BattleActorState::default_instance();
}

uint64_t ShieldCapacity(const BattleStateS2C& state, uint64_t actorId, uint32_t buffId) {
    for (const auto& buff : ActorOf(state, actorId).buffs()) {
        if (buff.buff_table_id() == buffId) return buff.remaining_capacity();
    }
    return 0;
}

class SeasonBattleTest : public ::testing::Test {
protected:
    void SetUp() override {
        data = std::make_shared<MemoryBattleDataProvider>();
        request.set_battle_id(91001);
        request.set_match_mode(3);
        request.set_seed(7);
        for (const uint64_t id : {kHero, kEnemy}) {
            auto* p = request.add_players();
            p->set_player_id(id);
            p->set_team_index(id == kHero ? 0 : 1);
            p->set_level(30);
            p->set_max_health(10000);
            p->set_max_mana(10000);
            p->mutable_base_attributes()->set_health(10000);
            p->mutable_base_attributes()->set_mana(10000);
            p->mutable_base_attributes()->set_speed(id == kHero ? 300 : 200);
            p->set_physical_attack(1000);
            p->set_magic_attack(1000);
            p->set_defense(100);
        }
    }

    BattlePlayerSnapshot& Player(uint64_t id) {
        for (auto& p : *request.mutable_players()) {
            if (p.player_id() == id) return p;
        }
        return *request.mutable_players(0);
    }

    SkillTable& AddModernSkill(uint32_t id, uint32_t seasonId, uint32_t damageType, double flatDamage) {
        auto& row = data->AddSkill(id);
        row.Clear();
        row.set_id(id);
        row.set_battle_model(1);
        row.set_caster_mask(1);
        row.set_ability_kind(1);
        row.set_unlock_level(1);
        row.set_max_rank(10);
        row.set_target_team(1);
        row.set_max_targets(1);
        row.set_pet_max_targets(1);
        row.add_skill_type(1);
        row.set_damage_type(damageType);
        row.set_mana_percent(0.05);
        row.set_season_id(seasonId);
        row.add_effect(id * 10);
        auto& buff = data->AddBuff(id * 10);
        buff.Clear();
        buff.set_id(id * 10);
        buff.set_battle_op(static_cast<uint32_t>(BattleEffectOp::Damage));
        buff.set_flat_value(flatDamage);
        data->SetSkillDamage(id, flatDamage);
        return row;
    }

    void AddShieldBuff(uint64_t actorId, uint32_t buffId, uint64_t capacity) {
        auto& row = data->AddBuff(buffId);
        row.Clear();
        row.set_id(buffId);
        row.set_infinite_duration(1);
        row.set_battle_op(static_cast<uint32_t>(BattleEffectOp::Shield));
        row.set_effect_priority(20);
        auto* entry = Player(actorId).add_buffs();
        entry->set_buff_id(buffId);
        entry->set_buff_table_id(buffId);
        entry->set_caster_id(actorId);
        entry->set_layer(1);
        entry->set_remaining_capacity(capacity);
        entry->set_snapshot_value(capacity);
        entry->set_tick_round(999);
    }

    std::shared_ptr<MemoryBattleDataProvider> data;
    CreateBattleRequest request;
};

} // namespace

TEST_F(SeasonBattleTest, RejectsOverCapSeasonStatsOrInvalidSeasonSeal) {
    // 超过 500 bps 硬上限拒绝开局
    Player(kHero).mutable_equipment_effects()->set_season_max_health_bps(501);
    TurnBattleEngine overStat(data);
    EXPECT_FALSE(overStat.Initialize(request));

    Player(kHero).mutable_equipment_effects()->set_season_max_health_bps(300);
    auto* badSeal = Player(kHero).mutable_equipment_effects()->mutable_season_seal();
    badSeal->set_season_id(1);
    badSeal->set_seal_id(0); // 非法 seal_id
    badSeal->set_effect_id(1);
    badSeal->set_bonus_bps(1000);
    badSeal->set_per_round_limit(1);
    TurnBattleEngine badSealEngine(data);
    EXPECT_FALSE(badSealEngine.Initialize(request));
}

TEST_F(SeasonBattleTest, ValidatesSeasonalSkillAgainstFrozenActiveSeasonId) {
    AddModernSkill(15001, /*seasonId=*/1, /*damageType=*/1, 500);
    Player(kHero).set_active_season_id(2); // 非第 1 季快照伪造第 1 季技能
    Player(kHero).add_skill_table_ids(15001);
    (*Player(kHero).mutable_skill_ranks())[15001] = 10;

    TurnBattleEngine wrongSeason(data);
    ASSERT_TRUE(wrongSeason.Initialize(request));
    const auto stateWrong = wrongSeason.BuildStateSnapshot();
    EXPECT_TRUE(ActorOf(stateWrong, kHero).skill_table_ids().empty()) << "非当季技能被引擎剔除";

    // 匹配冻结赛季 1 时放行
    Player(kHero).set_active_season_id(1);
    TurnBattleEngine rightSeason(data);
    ASSERT_TRUE(rightSeason.Initialize(request));
    const auto stateRight = rightSeason.BuildStateSnapshot();
    ASSERT_EQ(ActorOf(stateRight, kHero).skill_table_ids_size(), 1);
    EXPECT_EQ(ActorOf(stateRight, kHero).skill_table_ids(0), 15001u);
}

TEST_F(SeasonBattleTest, SeasonSealShieldBreakExecutesAndTagsSeasonSealEvent) {
    AddModernSkill(15001, 1, /*physical=*/1, 1000);
    Player(kHero).set_active_season_id(1);
    Player(kHero).add_skill_table_ids(15001);
    (*Player(kHero).mutable_skill_ranks())[15001] = 1;
    auto* seal = Player(kHero).mutable_equipment_effects()->mutable_season_seal();
    seal->set_season_id(1);
    seal->set_seal_id(101);
    seal->set_effect_id(1);
    seal->set_bonus_bps(1000);
    seal->set_per_round_limit(1);
    AddShieldBuff(kEnemy, 9901, 5000);

    TurnBattleEngine engine(data);
    ASSERT_TRUE(engine.Initialize(request));
    engine.SubmitAction(kHero, Command(BATTLE_ACTION_SKILL, kEnemy, 15001));
    engine.SubmitAction(kEnemy, Command(BATTLE_ACTION_DEFEND));
    const auto turn = engine.ResolveCurrentRound();

    bool sawSealEvent = false;
    for (const auto& ev : turn.events()) {
        if (ev.event_type() == BATTLE_EVENT_ARTIFACT && ev.season_seal_id() == 101u) {
            EXPECT_EQ(ev.artifact_item_id(), 0u);
            EXPECT_EQ(ev.artifact_effect_id(), 1u);
            EXPECT_GT(ev.value(), 0u);
            sawSealEvent = true;
        }
    }
    EXPECT_TRUE(sawSealEvent);
    EXPECT_LT(ShieldCapacity(engine.BuildStateSnapshot(), kEnemy, 9901), 5000u);
}

TEST_F(SeasonBattleTest, SeasonSealOpeningDamageReductionAndDefendManaRestoreCoexistWithTwoArtifacts) {
    // kHero 带满 2 件永久归元葫 + 1 枚聚息援印(104)，验证三者共存且互不冲突
    for (uint64_t itemId : {uint64_t{501}, uint64_t{502}}) {
        auto* art = Player(kHero).mutable_equipment_effects()->add_artifacts();
        art->set_item_id(itemId);
        art->set_effect_id(7);
        art->set_bonus_bps(500);
        art->set_per_round_limit(1);
        art->set_battle_limit(3);
    }
    auto* heroSeal = Player(kHero).mutable_equipment_effects()->mutable_season_seal();
    heroSeal->set_season_id(1);
    heroSeal->set_seal_id(104);
    heroSeal->set_effect_id(7);
    heroSeal->set_bonus_bps(400);
    heroSeal->set_per_round_limit(1);
    heroSeal->set_battle_limit(3);
    Player(kHero).mutable_base_attributes()->set_mana(5000); // 缺 5000 蓝

    // kEnemy 带固阵守印(103)：前两回合首伤减免 10%，上限入战最大气血 3% (300)
    auto* enemySeal = Player(kEnemy).mutable_equipment_effects()->mutable_season_seal();
    enemySeal->set_season_id(1);
    enemySeal->set_seal_id(103);
    enemySeal->set_effect_id(6);
    enemySeal->set_bonus_bps(1000);
    enemySeal->set_cap_bps(300);
    enemySeal->set_active_rounds(2);
    enemySeal->set_battle_limit(1);

    TurnBattleEngine engine(data);
    ASSERT_TRUE(engine.Initialize(request));

    // 客户端状态快照必须清除 season_seal_state
    BattleStateS2C publicState = engine.BuildStateSnapshot();
    TurnBattleEngine::StripEngineOnlyState(publicState);
    EXPECT_FALSE(ActorOf(publicState, kHero).has_season_seal_state());

    // Round 1: kHero 防御（回蓝 500+500+400 = 1400），kEnemy 普攻
    engine.SubmitAction(kHero, Command(BATTLE_ACTION_DEFEND));
    engine.SubmitAction(kEnemy, Command(BATTLE_ACTION_ATTACK, kHero));
    const auto r1 = engine.ResolveCurrentRound();
    EXPECT_EQ(ActorOf(engine.BuildStateSnapshot(), kHero).attributes().mana(), 6400u);
    bool sawHeroSeal = false;
    for (const auto& ev : r1.events()) {
        if (ev.event_type() == BATTLE_EVENT_ARTIFACT && ev.season_seal_id() == 104u) {
            EXPECT_EQ(ev.value(), 400u);
            sawHeroSeal = true;
        }
    }
    EXPECT_TRUE(sawHeroSeal);

    // Round 2: kHero 攻击 kEnemy，触发 kEnemy 的固阵守印(103)
    engine.SubmitAction(kHero, Command(BATTLE_ACTION_ATTACK, kEnemy));
    engine.SubmitAction(kEnemy, Command(BATTLE_ACTION_DEFEND));
    const auto r2 = engine.ResolveCurrentRound();
    bool sawEnemySeal = false;
    for (const auto& ev : r2.events()) {
        if (ev.event_type() == BATTLE_EVENT_ARTIFACT && ev.season_seal_id() == 103u) {
            EXPECT_GT(ev.value(), 0u);
            EXPECT_LE(ev.value(), 300u) << "减伤受入战最大气血 3% 上限约束";
            sawEnemySeal = true;
        }
    }
    EXPECT_TRUE(sawEnemySeal);
}

// ---- 赛季首领试炼（3 大首领 + 慢速重击）、护卫救援、物法易势 5V5 与防挂机参与事实 ----

namespace {

CreateBattleRequest MakeBossTrialRequest(uint64_t battleId, uint32_t dungeonId, uint32_t playerCount,
                                         uint64_t playerSpeed = 100) {
    CreateBattleRequest req;
    req.set_battle_id(battleId);
    req.set_match_mode(playerCount > 1 ? turnbattle::kMatchModePveTeam : turnbattle::kMatchModePveSolo);
    req.set_battle_config_id(dungeonId);
    req.set_seed(20261124ULL + battleId);
    for (uint32_t i = 0; i < playerCount; ++i) {
        auto* p = req.add_players();
        p->set_player_id(30001ULL + i);
        p->set_team_index(0);
        p->set_player_name("TrialHero" + std::to_string(i));
        p->set_level(60);
        p->set_max_health(20000);
        p->set_max_mana(5000);
        p->mutable_base_attributes()->set_health(20000);
        p->mutable_base_attributes()->set_mana(5000);
        p->mutable_base_attributes()->set_speed(playerSpeed);
        p->set_physical_attack(500);
        p->set_magic_attack(500);
        p->set_defense(200);
    }
    return req;
}

void SetupBossTrialData(MemoryBattleDataProvider& data, uint32_t dungeonId, uint32_t trialKind,
                        uint32_t difficulty, uint32_t roundLimit, uint64_t bossHp = 6000, uint64_t guardHp = 3000) {
    data.AddBattleReward(0, "").set_exp_gain(100);
    auto& d = data.AddDungeon(dungeonId);
    d.Clear();
    d.set_id(dungeonId);
    d.set_boss_trial_kind(trialKind);
    d.set_difficulty(difficulty);
    d.set_round_limit(roundLimit);
    data.SetDungeonMonsters(dungeonId, {101, 102});
    data.SetDungeonMonstersPerPlayer(dungeonId, 2); // 验证试炼不按人数复制怪，而是缩放血量。
    auto& boss = data.AddMonster(101);
    boss.Clear();
    boss.set_id(101);
    boss.set_is_boss(1);
    boss.set_health(bossHp);
    boss.set_strength(300);
    boss.set_armor(100);
    boss.set_speed(900); // 故意比玩家快，验证慢速重击仍晚于低速玩家防御。
    auto& guard = data.AddMonster(102);
    guard.Clear();
    guard.set_id(102);
    guard.set_is_boss(0);
    guard.set_health(guardHp);
    guard.set_strength(120);
    guard.set_armor(80);
    guard.set_speed(600);
}

} // namespace

TEST_F(SeasonBattleTest, BossTrialRejuvScalesHpNotCountAndSlowCleaveRespectsLowSpeedDefendAndStunCancel) {
    auto mem = std::make_shared<MemoryBattleDataProvider>();
    SetupBossTrialData(*mem, 102, turnbattle::kBossTrialKindBreakRejuv, /*difficulty=*/2, /*roundLimit=*/15, 6000, 3000);
    // 注册一个必定眩晕敌方的技能用于测控场取消重击。
    auto& stunBuff = mem->AddBuff(8801);
    stunBuff.Clear();
    stunBuff.set_id(8801);
    stunBuff.set_buff_type(turnbattle::kBuffTypeStun);
    stunBuff.set_duration(6.0); // 1 回合
    auto& stunSkill = mem->AddSkill(8801);
    stunSkill.Clear();
    stunSkill.set_id(8801);
    stunSkill.add_skill_type(turnbattle::kSkillTypeBitGeneral);
    stunSkill.add_targeting_mode(1);
    stunSkill.add_effect(8801);
    mem->SetSkillDamage(8801, 0);

    // 2 人组队进本：只生成 2 只怪且血量 ×2（首领 12000、护卫 6000）。
    auto req = MakeBossTrialRequest(5001, 102, /*playerCount=*/2, /*playerSpeed=*/100);
    req.mutable_players(0)->add_skill_table_ids(8801);

    // 对比三局完全相同种子：A 局 R2 被点名低速玩家防御，B 局不防御，C 局眩晕首领。
    TurnBattleEngine engDefend(mem), engNoDefend(mem), engStun(mem);
    ASSERT_TRUE(engDefend.Initialize(req));
    ASSERT_TRUE(engNoDefend.Initialize(req));
    ASSERT_TRUE(engStun.Initialize(req));

    const auto initSnap = engDefend.BuildStateSnapshot();
    uint64_t bossId = 0, guardId = 0;
    uint32_t monsterCount = 0;
    for (const auto& a : initSnap.actors()) {
        if (a.actor_type() == BATTLE_ACTOR_TYPE_MONSTER) {
            ++monsterCount;
            if (a.is_boss()) {
                bossId = a.actor_id();
                EXPECT_EQ(a.max_health(), 12000u);
            } else {
                guardId = a.actor_id();
                EXPECT_EQ(a.max_health(), 6000u);
            }
        }
    }
    ASSERT_EQ(monsterCount, 2u);
    ASSERT_NE(bossId, 0u);
    ASSERT_NE(guardId, 0u);

    // 开局 R1 快照应预告 R2 首领慢速重击 + R2 困难回春护卫回血。
    uint64_t cleaveTargetId = 0;
    bool sawGuardHealTelegraph = false;
    for (const auto& t : initSnap.telegraphs()) {
        if (t.intent_kind() == turnbattle::kTelegraphKindSlowCleave && t.execute_round() == 2) {
            cleaveTargetId = t.target_actor_id();
        }
        if (t.intent_kind() == turnbattle::kTelegraphKindGuardHeal && t.execute_round() == 2) {
            sawGuardHealTelegraph = true;
        }
    }
    ASSERT_NE(cleaveTargetId, 0u);
    EXPECT_TRUE(sawGuardHealTelegraph);

    // R1 三局均让首领受一点伤（测试 R2 护卫回血），双方常规执行。
    for (auto* eng : {&engDefend, &engNoDefend, &engStun}) {
        eng->SubmitAction(30001, Command(BATTLE_ACTION_ATTACK, bossId));
        eng->SubmitAction(30002, Command(BATTLE_ACTION_DEFEND));
        eng->ResolveCurrentRound();
    }

    // R2：A 局被点名者防御（速度 100 远慢于首领 900），B 局不防御，C 局玩家1给首领挂眩晕。
    const uint64_t hpBeforeDef = ActorOf(engDefend.BuildStateSnapshot(), cleaveTargetId).attributes().health();
    const uint64_t hpBeforeNoDef = ActorOf(engNoDefend.BuildStateSnapshot(), cleaveTargetId).attributes().health();
    ASSERT_EQ(hpBeforeDef, hpBeforeNoDef);

    engDefend.SubmitAction(cleaveTargetId, Command(BATTLE_ACTION_DEFEND));
    engDefend.SubmitAction(cleaveTargetId == 30001 ? 30002 : 30001, Command(BATTLE_ACTION_DEFEND));
    const auto r2Def = engDefend.ResolveCurrentRound();

    engNoDefend.SubmitAction(cleaveTargetId, Command(BATTLE_ACTION_ATTACK, guardId));
    engNoDefend.SubmitAction(cleaveTargetId == 30001 ? 30002 : 30001, Command(BATTLE_ACTION_DEFEND));
    const auto r2NoDef = engNoDefend.ResolveCurrentRound();

    engStun.SubmitAction(30001, Command(BATTLE_ACTION_SKILL, bossId, 8801));
    engStun.SubmitAction(30002, Command(BATTLE_ACTION_DEFEND));
    const auto r2Stun = engStun.ResolveCurrentRound();

    uint64_t bossDmgDef = 0, bossDmgNoDef = 0, bossDmgStun = 0;
    uint64_t guardHealAmt = 0;
    for (const auto& ev : r2Def.events()) {
        if (ev.event_type() == BATTLE_EVENT_DAMAGE && ev.source_id() == bossId && ev.target_id() == cleaveTargetId)
            bossDmgDef += ev.value();
        if (ev.event_type() == BATTLE_EVENT_HEAL && ev.source_id() == guardId && ev.target_id() == bossId)
            guardHealAmt += ev.value();
    }
    for (const auto& ev : r2NoDef.events()) {
        if (ev.event_type() == BATTLE_EVENT_DAMAGE && ev.source_id() == bossId && ev.target_id() == cleaveTargetId)
            bossDmgNoDef += ev.value();
    }
    for (const auto& ev : r2Stun.events()) {
        if (ev.event_type() == BATTLE_EVENT_DAMAGE && ev.source_id() == bossId)
            bossDmgStun += ev.value();
    }
    EXPECT_GT(bossDmgNoDef, 0u);
    EXPECT_GT(bossDmgDef, 0u);
    EXPECT_LT(bossDmgDef, bossDmgNoDef) << "慢速重击晚于低速目标防御结算，防御必然减伤";
    EXPECT_EQ(bossDmgStun, 0u) << "首领被眩晕控制时慢速重击必须直接取消且不回退普攻";
    EXPECT_GT(guardHealAmt, 0u) << "困难难度回春护卫在 R2 与首领重击同轮回血";
}

TEST_F(SeasonBattleTest, BossTrialStanceAndBarrierAndDispelWorkCorrectly) {
    auto mem = std::make_shared<MemoryBattleDataProvider>();
    SetupBossTrialData(*mem, 103, turnbattle::kBossTrialKindBreakStance, /*difficulty=*/1, /*roundLimit=*/12, 10000, 4000);
    auto& dispelSkill = mem->AddSkill(8802);
    dispelSkill.Clear();
    dispelSkill.set_id(8802);
    dispelSkill.set_battle_model(1);
    dispelSkill.set_caster_mask(1);
    dispelSkill.set_ability_kind(1);
    dispelSkill.set_unlock_level(1);
    dispelSkill.set_max_rank(10);
    dispelSkill.set_target_team(1); // 敌方
    dispelSkill.set_max_targets(1);
    dispelSkill.add_skill_type(turnbattle::kSkillTypeBitGeneral);
    dispelSkill.set_mana_percent(0.01);
    dispelSkill.add_effect(88020);
    auto& dispelBuff = mem->AddBuff(88020);
    dispelBuff.Clear();
    dispelBuff.set_id(88020);
    dispelBuff.set_battle_op(static_cast<uint32_t>(BattleEffectOp::DispelBuff));
    dispelBuff.set_effect_count(1);

    auto req = MakeBossTrialRequest(5002, 103, 1, 500);
    req.mutable_players(0)->add_skill_table_ids(8802);
    (*req.mutable_players(0)->mutable_skill_ranks())[8802] = 1;
    req.mutable_trial_context()->set_journal_entry_id(1);

    TurnBattleEngine eng(mem);
    ASSERT_TRUE(eng.Initialize(req));
    uint64_t bossId = 0;
    for (const auto snapshot = eng.BuildStateSnapshot(); const auto& a : snapshot.actors()) {
        if (a.is_boss()) bossId = a.actor_id();
    }
    ASSERT_NE(bossId, 0u);
    // R1 护势护卫展开物理护势。
    eng.SubmitAction(30001, Command(BATTLE_ACTION_DEFEND));
    eng.ResolveCurrentRound();
    // R2 物理普攻吃 30% 物理护势减伤。
    eng.SubmitAction(30001, Command(BATTLE_ACTION_ATTACK, bossId));
    const auto r2 = eng.ResolveCurrentRound();
    uint64_t dmgWithStance = 0;
    for (const auto& ev : r2.events()) {
        if (ev.event_type() == BATTLE_EVENT_DAMAGE && ev.source_id() == 30001 && ev.target_id() == bossId)
            dmgWithStance += ev.value();
    }
    // R3 驱散首领护势。
    eng.SubmitAction(30001, Command(BATTLE_ACTION_SKILL, bossId, 8802));
    eng.ResolveCurrentRound();
    // R4 护势刷新在慢速阶段（普通行动之后），玩家普攻打在无护势首领上伤害应更高，且试炼事实记录驱散成功。
    eng.SubmitAction(30001, Command(BATTLE_ACTION_ATTACK, bossId));
    const auto r4 = eng.ResolveCurrentRound();
    uint64_t dmgWithoutStance = 0;
    for (const auto& ev : r4.events()) {
        if (ev.event_type() == BATTLE_EVENT_DAMAGE && ev.source_id() == 30001 && ev.target_id() == bossId)
            dmgWithoutStance += ev.value();
    }
    EXPECT_GT(dmgWithoutStance, dmgWithStance);
    EXPECT_TRUE(eng.BuildSettlement(30001).trial_facts().guard_stance_dispelled());
}

TEST_F(SeasonBattleTest, GuardianRescueFailsImmediatelyWhenGuardDiesEvenIfBossDies) {
    auto mem = std::make_shared<MemoryBattleDataProvider>();
    SetupBossTrialData(*mem, 109, turnbattle::kBossTrialKindGuardianRescue, /*difficulty=*/1, /*roundLimit=*/8, 50000, 1);
    auto req = MakeBossTrialRequest(5003, 109, 1, 100);
    TurnBattleEngine eng(mem);
    ASSERT_TRUE(eng.Initialize(req));
    const auto snap = eng.BuildStateSnapshot();
    ASSERT_NE(snap.protected_guard_actor_id(), 0u);
    uint64_t bossId = 0;
    for (const auto& a : snap.actors()) {
        if (a.is_boss()) bossId = a.actor_id();
        if (a.actor_id() == snap.protected_guard_actor_id()) {
            EXPECT_EQ(a.team_index(), 0u);
        }
    }
    ASSERT_NE(bossId, 0u);
    for (int r = 0; r < 3 && eng.Outcome() == BATTLE_OUTCOME_ONGOING; ++r) {
        eng.SubmitAction(30001, Command(BATTLE_ACTION_DEFEND));
        eng.ResolveCurrentRound();
    }
    EXPECT_EQ(eng.Outcome(), BATTLE_OUTCOME_SIDE_B_WIN) << "待保护护卫阵亡必须立刻判负";
}

TEST_F(SeasonBattleTest, Polarity5v5RotatesEveryTwoRoundsBoostsMatchingDamageDrawsAt16AndTracksAntiAfk) {
    auto mem = std::make_shared<MemoryBattleDataProvider>();
    auto& d = mem->AddDungeon(110);
    d.Clear();
    d.set_id(110);
    d.set_boss_trial_kind(turnbattle::kBossTrialKindPolarity5v5);
    d.set_round_limit(16);

    CreateBattleRequest req;
    req.set_battle_id(5004);
    req.set_match_mode(turnbattle::kMatchModePolarity5v5);
    req.set_battle_config_id(110);
    req.set_seed(777);
    const auto addP = [&](uint64_t pid, uint32_t team) {
        auto* p = req.add_players();
        p->set_player_id(pid);
        p->set_team_index(team);
        p->set_player_name("P" + std::to_string(pid));
        p->set_level(60);
        p->set_max_health(500000);
        p->set_max_mana(5000);
        p->mutable_base_attributes()->set_health(500000);
        p->mutable_base_attributes()->set_mana(5000);
        p->mutable_base_attributes()->set_speed(500);
        p->set_physical_attack(1000);
        p->set_magic_attack(1000);
        p->set_defense(200);
    };
    addP(40001, 0);
    addP(40002, 1);

    TurnBattleEngine eng(mem);
    ASSERT_TRUE(eng.Initialize(req));
    const uint32_t r1Polarity = eng.BuildStateSnapshot().active_polarity();
    ASSERT_TRUE(r1Polarity == combatdamage::kPhysicalDamage || r1Polarity == combatdamage::kMagicDamage);
    EXPECT_EQ(eng.BuildStateSnapshot().next_polarity_switch_round(), 3u);

    // 40001 手动攻击 4 个回合（含物理易势与法术易势段对比），40002 只防御且仅手动 1 回合（测试防挂机统计）。
    uint64_t physDmgDuringPhysPolarity = 0;
    uint64_t physDmgDuringMagicPolarity = 0;
    for (int r = 1; r <= 16; ++r) {
        const uint32_t curPolarity = eng.BuildStateSnapshot().active_polarity();
        if (r <= 2) EXPECT_EQ(curPolarity, r1Polarity);
        else if (r <= 4) EXPECT_NE(curPolarity, r1Polarity);

        if (r <= 4) {
            eng.SubmitAction(40001, Command(BATTLE_ACTION_ATTACK, 40002));
        }
        if (r == 1) {
            eng.SubmitAction(40002, Command(BATTLE_ACTION_DEFEND));
        } else {
            // 40002 其余回合全程挂机防御（不手动提交）。
            eng.SetActorAuto(40002, true);
        }
        const auto turn = eng.ResolveCurrentRound();
        if (r == 2 || r == 4) {
            for (const auto& ev : turn.events()) {
                if (ev.event_type() == BATTLE_EVENT_DAMAGE && ev.source_id() == 40001 && ev.target_id() == 40002) {
                    if (curPolarity == combatdamage::kPhysicalDamage) physDmgDuringPhysPolarity = ev.value();
                    else physDmgDuringMagicPolarity = ev.value();
                }
            }
        }
    }
    EXPECT_EQ(eng.Outcome(), BATTLE_OUTCOME_DRAW) << "物法易势满 16 回合双方存活必须判平局";
    EXPECT_GT(physDmgDuringPhysPolarity, physDmgDuringMagicPolarity) << "物理易势下物理直接伤害应按 ×1.15 放大";

    const auto settleActive = eng.BuildSettlement(40001);
    EXPECT_EQ(settleActive.total_rounds(), 16u);
    EXPECT_EQ(settleActive.manual_action_rounds(), 4u);
    EXPECT_TRUE(settleActive.effective_combat_contribution());
    EXPECT_EQ(settleActive.boss_trial_kind(), turnbattle::kBossTrialKindPolarity5v5);

    const auto settlePassive = eng.BuildSettlement(40002);
    EXPECT_EQ(settlePassive.manual_action_rounds(), 1u);
}

TEST_F(SeasonBattleTest, BossTrialV2FocusSplashAndParryExposedAndV1DeadTargetNoExpose) {
    auto mem = std::make_shared<MemoryBattleDataProvider>();
    SetupBossTrialData(*mem, 101, turnbattle::kBossTrialKindBreakRejuv, /*difficulty=*/1, /*roundLimit=*/12, 20000, 10000);
    // 注册 5 目标物理群攻（battle_model=1）用于验证主目标聚火 100% vs 副目标溅射 60%。
    auto& aoeSkill = mem->AddSkill(8901);
    aoeSkill.Clear();
    aoeSkill.set_id(8901);
    aoeSkill.set_battle_model(1);
    aoeSkill.set_caster_mask(1);
    aoeSkill.set_ability_kind(1);
    aoeSkill.set_unlock_level(1);
    aoeSkill.set_max_rank(10);
    aoeSkill.set_target_team(1);
    aoeSkill.set_max_targets(5);
    aoeSkill.set_damage_type(combatdamage::kPhysicalDamage);
    aoeSkill.set_attack_multiplier(1.0);
    aoeSkill.add_skill_type(turnbattle::kSkillTypeBitGeneral);
    aoeSkill.set_mana_percent(0.01);
    aoeSkill.add_effect(89010);
    mem->SetSkillDamage(8901, 200);
    auto& aoeDmg = mem->AddBuff(89010);
    aoeDmg.Clear();
    aoeDmg.set_id(89010);
    aoeDmg.set_battle_op(static_cast<uint32_t>(BattleEffectOp::Damage));
    aoeDmg.set_value_basis(1);
    aoeDmg.set_ratio(1.0);

    auto req = MakeBossTrialRequest(5101, 101, /*playerCount=*/1, /*playerSpeed=*/100);
    req.mutable_players(0)->add_skill_table_ids(8901);
    (*req.mutable_players(0)->mutable_skill_ranks())[8901] = 1;
    req.mutable_trial_context()->set_journal_entry_id(101);
    req.mutable_trial_context()->set_trial_rule_version(1);

    TurnBattleEngine eng(mem);
    ASSERT_TRUE(eng.Initialize(req));
    EXPECT_TRUE(eng.IsBossTrialBattle());
    const auto s1 = eng.BuildStateSnapshot();
    EXPECT_EQ(s1.boss_phase(), 1u);
    EXPECT_EQ(s1.boss_trial_kind(), turnbattle::kBossTrialKindBreakRejuv);
    EXPECT_EQ(s1.battle_difficulty(), 1u);
    uint64_t bossId = 0, guardId = 0;
    for (const auto& a : s1.actors()) {
        if (a.actor_type() == BATTLE_ACTOR_TYPE_MONSTER) {
            if (a.is_boss()) bossId = a.actor_id();
            else guardId = a.actor_id();
        }
    }
    ASSERT_NE(bossId, 0u);
    ASSERT_NE(guardId, 0u);

    // R1：主目标选首领放 5 目标群攻，首领吃 100%，护卫吃 60% 溅射且事件标记 is_splash_reduced。
    eng.SubmitAction(30001, Command(BATTLE_ACTION_SKILL, bossId, 8901));
    const auto r1 = eng.ResolveCurrentRound();
    uint64_t bossDmgR1 = 0, guardDmgR1 = 0;
    bool bossSplash = false, guardSplash = false;
    for (const auto& ev : r1.events()) {
        if (ev.event_type() == BATTLE_EVENT_DAMAGE && ev.source_id() == 30001 && ev.skill_table_id() == 8901) {
            if (ev.target_id() == bossId) { bossDmgR1 = ev.value(); bossSplash = ev.is_splash_reduced(); }
            if (ev.target_id() == guardId) { guardDmgR1 = ev.value(); guardSplash = ev.is_splash_reduced(); }
        }
    }
    EXPECT_GT(bossDmgR1, 0u);
    EXPECT_GT(guardDmgR1, 0u);
    EXPECT_FALSE(bossSplash);
    EXPECT_TRUE(guardSplash);
    EXPECT_GT(bossDmgR1, guardDmgR1);

    // R2：低速玩家防御化解慢重劈 -> 首领挂「破绽 +35%」至 R3 末。
    eng.SubmitAction(30001, Command(BATTLE_ACTION_DEFEND));
    const auto r2 = eng.ResolveCurrentRound();
    bool sawParryMechanic = false;
    for (const auto& ev : r2.events()) {
        if (ev.event_type() == BATTLE_EVENT_BOSS_MECHANIC &&
            ev.mechanic_kind() == turnbattle::kBossMechanicCleaveParryExpose &&
            ev.value() == turnbattle::kBossExposedFullPct) {
            sawParryMechanic = true;
        }
    }
    EXPECT_TRUE(sawParryMechanic);
    EXPECT_EQ(r2.state().boss_exposed_pct(), turnbattle::kBossExposedFullPct);
    EXPECT_EQ(r2.state().boss_exposed_until_round(), 3u);

    // R3：趁破绽再次对首领放同技能，伤害显著高于 R1（约 +35%）。
    eng.SubmitAction(30001, Command(BATTLE_ACTION_SKILL, bossId, 8901));
    const auto r3 = eng.ResolveCurrentRound();
    uint64_t bossDmgR3 = 0;
    for (const auto& ev : r3.events()) {
        if (ev.event_type() == BATTLE_EVENT_DAMAGE && ev.source_id() == 30001 &&
            ev.skill_table_id() == 8901 && ev.target_id() == bossId) {
            bossDmgR3 = ev.value();
        }
    }
    EXPECT_GT(bossDmgR3, (bossDmgR1 * 125ULL) / 100ULL);
    EXPECT_EQ(r3.state().boss_exposed_pct(), 0u) << "破绽在 R3 末到期清理";

    // 首领试炼确定退出验证（必成功且不消耗 RNG）。
    eng.SubmitAction(30001, Command(BATTLE_ACTION_FLEE));
    const auto r4 = eng.ResolveCurrentRound();
    EXPECT_EQ(eng.Outcome(), BATTLE_OUTCOME_SIDE_B_WIN);
    const auto settle = eng.BuildSettlement(30001);
    EXPECT_TRUE(settle.fled());
    EXPECT_EQ(settle.trial_facts().cleave_parry_count(), 1u);
    EXPECT_TRUE(settle.trial_facts().all_self_cleaves_parried());

    // V1 防线：被点名目标在重劈兑现前死亡 -> 取消重劈且绝不给首领挂破绽。
    auto reqV1 = MakeBossTrialRequest(5102, 101, /*playerCount=*/2, /*playerSpeed=*/100);
    reqV1.mutable_players(0)->mutable_base_attributes()->set_health(1);
    reqV1.mutable_players(1)->mutable_base_attributes()->set_health(50000);
    // 让玩家 0 成为极低血量并提前被护卫/首领打死（两人都给 1 血或只盯被点名者）
    TurnBattleEngine engV1(mem);
    ASSERT_TRUE(engV1.Initialize(reqV1));
    uint64_t marked = 0;
    for (const auto snapshot = engV1.BuildStateSnapshot(); const auto& t : snapshot.telegraphs()) {
        if (t.intent_kind() == turnbattle::kTelegraphKindSlowCleave) marked = t.target_actor_id();
    }
    ASSERT_NE(marked, 0u);
    // 被点名者逃跑使其在 R2 重劈前失效（确定退出），另一人存活。
    engV1.SubmitAction(marked, Command(BATTLE_ACTION_FLEE));
    engV1.SubmitAction(marked == 30001 ? 30002 : 30001, Command(BATTLE_ACTION_DEFEND));
    engV1.ResolveCurrentRound();
    engV1.SubmitAction(marked == 30001 ? 30002 : 30001, Command(BATTLE_ACTION_DEFEND));
    const auto r2V1 = engV1.ResolveCurrentRound();
    EXPECT_EQ(r2V1.state().boss_exposed_pct(), 0u) << "V1防线：目标失效取消重劈绝不能白嫖破绽";
}

TEST_F(SeasonBattleTest, BossTrialV2HardRejuvCleanseAntiHealBacklashAndPhaseTwo) {
    auto mem = std::make_shared<MemoryBattleDataProvider>();
    SetupBossTrialData(*mem, 102, turnbattle::kBossTrialKindBreakRejuv, /*difficulty=*/2, /*roundLimit=*/15, 20000, 100);
    // 注册减疗技能（IncomingHeal -0.5）用于验证阻止净化并挂气馁。
    auto& antiHealSkill = mem->AddSkill(8902);
    antiHealSkill.Clear();
    antiHealSkill.set_id(8902);
    antiHealSkill.set_battle_model(1);
    antiHealSkill.set_caster_mask(1);
    antiHealSkill.set_ability_kind(1);
    antiHealSkill.set_unlock_level(1);
    antiHealSkill.set_max_rank(10);
    antiHealSkill.set_target_team(1);
    antiHealSkill.set_max_targets(5);
    antiHealSkill.add_skill_type(turnbattle::kSkillTypeBitGeneral);
    antiHealSkill.set_mana_percent(0.01);
    antiHealSkill.add_effect(89020);
    auto& antiHealBuff = mem->AddBuff(89020);
    antiHealBuff.Clear();
    antiHealBuff.set_id(89020);
    antiHealBuff.set_battle_op(static_cast<uint32_t>(BattleEffectOp::Modifier));
    antiHealBuff.set_modifier_stat(static_cast<uint32_t>(BattleModifier::IncomingHeal));
    antiHealBuff.set_ratio(-0.5);
    antiHealBuff.set_duration_rounds(5);
    antiHealBuff.set_tick_on_apply(1);
    (*antiHealBuff.mutable_tag())["Debuff"] = true;

    // 场景 A：R1 对首领上减疗 -> R2 回春被压制，触发「气馁」且不净化减疗。
    auto req = MakeBossTrialRequest(5103, 102, 1, 1000);
    req.mutable_players(0)->add_skill_table_ids(8902);
    (*req.mutable_players(0)->mutable_skill_ranks())[8902] = 1;
    req.mutable_trial_context()->set_journal_entry_id(103);
    req.mutable_trial_context()->set_trial_rule_version(1);

    TurnBattleEngine engA(mem);
    ASSERT_TRUE(engA.Initialize(req));
    uint64_t bossId = 0, guardId = 0;
    for (const auto snapshot = engA.BuildStateSnapshot(); const auto& a : snapshot.actors()) {
        if (a.actor_type() == BATTLE_ACTOR_TYPE_MONSTER) {
            if (a.is_boss()) bossId = a.actor_id();
            else guardId = a.actor_id();
        }
    }
    engA.SubmitAction(30001, Command(BATTLE_ACTION_SKILL, bossId, 8902));
    engA.ResolveCurrentRound();
    engA.SubmitAction(30001, Command(BATTLE_ACTION_ATTACK, bossId));
    const auto r2A = engA.ResolveCurrentRound();
    bool sawDishearten = false, sawCleanse = false;
    for (const auto& ev : r2A.events()) {
        if (ev.event_type() == BATTLE_EVENT_BOSS_MECHANIC) {
            if (ev.mechanic_kind() == turnbattle::kBossMechanicAntiHealDishearten) sawDishearten = true;
            if (ev.mechanic_kind() == turnbattle::kBossMechanicRejuvCleanse) sawCleanse = true;
        }
    }
    EXPECT_TRUE(sawDishearten);
    EXPECT_FALSE(sawCleanse);

    // 场景 B：R1 击杀已发出治疗预告的 100 血回春护卫 -> 触发 6% 断疗反噬 + 破绽 + 回合末进二阶段「决战姿态」且绝不双劈。
    TurnBattleEngine engB(mem);
    ASSERT_TRUE(engB.Initialize(req));
    engB.SubmitAction(30001, Command(BATTLE_ACTION_ATTACK, guardId));
    const auto r1B = engB.ResolveCurrentRound();
    bool sawBacklash = false, sawPhaseTwo = false;
    for (const auto& ev : r1B.events()) {
        if (ev.event_type() == BATTLE_EVENT_BOSS_MECHANIC) {
            if (ev.mechanic_kind() == turnbattle::kBossMechanicHealBacklash && ev.value() >= 1200u) sawBacklash = true;
            if (ev.mechanic_kind() == turnbattle::kBossMechanicPhaseTwoEnrage) sawPhaseTwo = true;
        }
    }
    EXPECT_TRUE(sawBacklash) << "击杀读条中的回春护卫必须触发 6% 灵力反噬";
    EXPECT_TRUE(sawPhaseTwo) << "特殊护卫全灭回合末必须进入二阶段决战姿态";
    EXPECT_EQ(r1B.state().boss_phase(), 2u);
    EXPECT_EQ(r1B.state().boss_exposed_pct(), turnbattle::kBossExposedFullPct);
    EXPECT_EQ(engB.BuildSettlement(30001).trial_facts().heal_interrupt_backlash_count(), 1u);

    // V7 防线：R1 已预告 R2 重劈，进二阶段后 R2 仅正常兑现 R2 重劈，R3 才发下一次 2 回合循环预告（R4 兑现）。
    engB.SubmitAction(30001, Command(BATTLE_ACTION_DEFEND));
    const auto r2B = engB.ResolveCurrentRound();
    uint32_t r3BossCleaves = 0;
    for (const auto& t : r2B.state().telegraphs()) {
        if (t.source_actor_id() == bossId && t.intent_kind() == turnbattle::kTelegraphKindSlowCleave) {
            EXPECT_EQ(t.execute_round(), 4u) << "二阶段 2 回合循环：R2 兑现后应于 R3 预告 R4 兑现";
            ++r3BossCleaves;
        }
    }
    EXPECT_EQ(r3BossCleaves, 1u);
}

TEST_F(SeasonBattleTest, BossTrialV2HardStanceDynamicSwitchMomentumAndDispelBreak) {
    auto mem = std::make_shared<MemoryBattleDataProvider>();
    SetupBossTrialData(*mem, 104, turnbattle::kBossTrialKindBreakStance, /*difficulty=*/2, /*roundLimit=*/15, 40000, 20000);
    auto& magicSkill = mem->AddSkill(8903);
    magicSkill.Clear();
    magicSkill.set_id(8903);
    magicSkill.set_battle_model(1);
    magicSkill.set_caster_mask(1);
    magicSkill.set_ability_kind(1);
    magicSkill.set_unlock_level(1);
    magicSkill.set_max_rank(10);
    magicSkill.set_target_team(1);
    magicSkill.set_max_targets(1);
    magicSkill.set_damage_type(combatdamage::kMagicDamage);
    magicSkill.set_attack_multiplier(1.5);
    magicSkill.add_skill_type(turnbattle::kSkillTypeBitGeneral);
    magicSkill.set_mana_percent(0.01);
    magicSkill.add_effect(89030);
    mem->SetSkillDamage(8903, 250);
    auto& magicDmg = mem->AddBuff(89030);
    magicDmg.Clear();
    magicDmg.set_id(89030);
    magicDmg.set_battle_op(static_cast<uint32_t>(BattleEffectOp::Damage));
    magicDmg.set_value_basis(2);
    magicDmg.set_ratio(1.5);

    auto& dispelSkill = mem->AddSkill(8904);
    dispelSkill.Clear();
    dispelSkill.set_id(8904);
    dispelSkill.set_battle_model(1);
    dispelSkill.set_caster_mask(1);
    dispelSkill.set_ability_kind(1);
    dispelSkill.set_unlock_level(1);
    dispelSkill.set_max_rank(10);
    dispelSkill.set_target_team(1);
    dispelSkill.set_max_targets(1);
    dispelSkill.add_skill_type(turnbattle::kSkillTypeBitGeneral);
    dispelSkill.set_mana_percent(0.01);
    dispelSkill.add_effect(89040);
    auto& dispelBuff = mem->AddBuff(89040);
    dispelBuff.Clear();
    dispelBuff.set_id(89040);
    dispelBuff.set_battle_op(static_cast<uint32_t>(BattleEffectOp::DispelBuff));
    dispelBuff.set_effect_count(1);

    auto req = MakeBossTrialRequest(5104, 104, 1, 1000);
    req.mutable_players(0)->add_skill_table_ids(8903);
    req.mutable_players(0)->add_skill_table_ids(8904);
    (*req.mutable_players(0)->mutable_skill_ranks())[8903] = 1;
    (*req.mutable_players(0)->mutable_skill_ranks())[8904] = 1;
    req.mutable_trial_context()->set_journal_entry_id(104);
    req.mutable_trial_context()->set_trial_rule_version(1);

    TurnBattleEngine eng(mem);
    ASSERT_TRUE(eng.Initialize(req));
    uint64_t bossId = 0, guardId = 0;
    for (const auto snapshot = eng.BuildStateSnapshot(); const auto& a : snapshot.actors()) {
        if (a.actor_type() == BATTLE_ACTOR_TYPE_MONSTER) {
            if (a.is_boss()) bossId = a.actor_id();
            else guardId = a.actor_id();
        }
    }
    // R1：护势展开物防阵 + 困难切阵叠 1 层蓄势。
    eng.SubmitAction(30001, Command(BATTLE_ACTION_DEFEND));
    const auto r1 = eng.ResolveCurrentRound();
    EXPECT_EQ(r1.state().boss_stance_type(), turnbattle::kBossStancePhysical);
    EXPECT_EQ(r1.state().boss_momentum_stacks(), 1u);

    // R2：物理普攻打在物防阵上 -> 触发轻反制蓄势（但在 R2 重劈发动时消耗清零）；先验事件中有蓄势叠加。
    eng.SubmitAction(30001, Command(BATTLE_ACTION_ATTACK, guardId));
    const auto r2 = eng.ResolveCurrentRound();
    bool sawCounterMomentum = false;
    for (const auto& ev : r2.events()) {
        if (ev.event_type() == BATTLE_EVENT_BOSS_MECHANIC &&
            ev.mechanic_kind() == turnbattle::kBossMechanicMomentumGain && ev.value() == 2u) {
            sawCounterMomentum = true;
        }
    }
    EXPECT_TRUE(sawCounterMomentum) << "打中联防物防阵应触发轻反制叠蓄势";

    // R3：先对护卫施放法术大招压高法伤，再测 R4 顺势应变切法防阵。
    eng.SubmitAction(30001, Command(BATTLE_ACTION_SKILL, bossId, 8903));
    const auto r3 = eng.ResolveCurrentRound();
    bool sawDynamicMagicStance = false;
    for (const auto& t : r3.state().telegraphs()) {
        if (t.intent_kind() == turnbattle::kTelegraphKindGuardStanceMagic && t.execute_round() == 4u) {
            sawDynamicMagicStance = true;
        }
    }
    EXPECT_TRUE(sawDynamicMagicStance) << "困难护势进阶在 R2-R3 法伤更高时，R4 必须动态切法防阵";

    // R4 让法防阵落地，R5 驱散护卫触发崩势（清护势与蓄势，且首领挂破绽 +35%）。
    eng.SubmitAction(30001, Command(BATTLE_ACTION_DEFEND));
    const auto r4 = eng.ResolveCurrentRound();
    EXPECT_EQ(r4.state().boss_stance_type(), turnbattle::kBossStanceMagic);
    eng.SubmitAction(30001, Command(BATTLE_ACTION_SKILL, guardId, 8904));
    const auto r5 = eng.ResolveCurrentRound();
    EXPECT_EQ(r5.state().boss_stance_type(), 0u);
    EXPECT_EQ(r5.state().boss_momentum_stacks(), 0u);
    EXPECT_EQ(r5.state().boss_exposed_pct(), turnbattle::kBossExposedFullPct);
    EXPECT_EQ(eng.BuildSettlement(30001).trial_facts().stance_break_count(), 1u);
}

TEST_F(SeasonBattleTest, BossTrialV2HardDualGuardEliteFormationAndDualCleavePartialParry) {
    auto mem = std::make_shared<MemoryBattleDataProvider>();
    // 配置 Dungeon 112（困难·双卫同阵：101首领 + 102回春 + 103护势）及策应卫 109破军 / 110鼓噪。
    const auto addMon = [&](uint32_t id, uint64_t hp, bool isBoss) {
        auto& m = mem->AddMonster(id);
        m.Clear();
        m.set_id(id);
        m.set_health(hp);
        m.set_strength(120);
        m.set_armor(150);
        m.set_resistance(10);
        m.set_speed(700);
        m.set_is_boss(isBoss ? 1 : 0);
    };
    addMon(101, 10000, true);
    addMon(102, 4000, false);
    addMon(103, 4000, false);
    addMon(109, 2200, false);
    addMon(110, 2000, false);

    mem->AddBattleReward(0, "").set_exp_gain(100);
    auto& d112 = mem->AddDungeon(112);
    d112.Clear();
    d112.set_id(112);
    d112.set_max_team_size(5);
    d112.set_boss_trial_kind(turnbattle::kBossTrialKindBreakDualGuard);
    d112.set_difficulty(2);
    d112.set_round_limit(15);
    mem->SetDungeonMonsters(112, {101, 102, 103});
    mem->SetDungeonMonstersPerPlayer(112, 3);

    // 单人双卫同阵：3 怪，两位护卫压缩至 75% 血（3000）。
    {
        auto reqSolo = MakeBossTrialRequest(5105, 112, 1, 500);
        TurnBattleEngine engSolo(mem);
        ASSERT_TRUE(engSolo.Initialize(reqSolo));
        const auto snap = engSolo.BuildStateSnapshot();
        uint32_t monCount = 0;
        for (const auto& a : snap.actors()) {
            if (a.actor_type() == BATTLE_ACTOR_TYPE_MONSTER) {
                ++monCount;
                if (!a.is_boss()) EXPECT_EQ(a.max_health(), 3000u) << "双卫同阵核心护卫血量应压缩至 75%";
            }
        }
        EXPECT_EQ(monCount, 3u);
    }

    // 3 人双卫同阵：4 怪（含破军卫 109），首领裂地双劈点名 2 人，1/2 化解触发轻破绽 +20%（V3 防线）。
    auto req3p = MakeBossTrialRequest(5106, 112, 3, 200);
    TurnBattleEngine eng3p(mem);
    ASSERT_TRUE(eng3p.Initialize(req3p));
    const auto s1 = eng3p.BuildStateSnapshot();
    uint32_t monCount3p = 0;
    bool hasBreaker = false;
    for (const auto& a : s1.actors()) {
        if (a.actor_type() == BATTLE_ACTOR_TYPE_MONSTER) {
            ++monCount3p;
            if (a.monster_table_id() == turnbattle::kBossTrialMonsterSupportBreaker) hasBreaker = true;
        }
    }
    EXPECT_EQ(monCount3p, 4u);
    EXPECT_TRUE(hasBreaker);
    std::vector<uint64_t> dualTargets;
    bool r1HasStance = false, r1HasHeal = false;
    for (const auto& t : s1.telegraphs()) {
        if (t.intent_kind() == turnbattle::kTelegraphKindSlowCleave) {
            for (const uint64_t tid : t.target_actor_ids()) dualTargets.push_back(tid);
        }
        if (t.intent_kind() == turnbattle::kTelegraphKindGuardStancePhys) r1HasStance = true;
        if (t.intent_kind() == turnbattle::kTelegraphKindGuardHeal) r1HasHeal = true;
    }
    ASSERT_EQ(dualTargets.size(), 2u) << "3人局裂地双劈应点名2名不同目标";
    EXPECT_NE(dualTargets[0], dualTargets[1]);
    EXPECT_TRUE(r1HasStance);
    EXPECT_FALSE(r1HasHeal) << "双卫同阵 R1 护势/R2 重劈/R3 回春错峰";

    // R1 推进，R2 仅第 1 个点名目标防御，第 2 个不防 -> 触发 20% 轻破绽（V3）。
    for (uint64_t pid : {30001ULL, 30002ULL, 30003ULL}) eng3p.SubmitAction(pid, Command(BATTLE_ACTION_DEFEND));
    eng3p.ResolveCurrentRound();
    for (uint64_t pid : {30001ULL, 30002ULL, 30003ULL}) {
        eng3p.SubmitAction(pid, Command(pid == dualTargets[0] ? BATTLE_ACTION_DEFEND : BATTLE_ACTION_ATTACK, 1000001));
    }
    const auto r2 = eng3p.ResolveCurrentRound();
    EXPECT_EQ(r2.state().boss_exposed_pct(), turnbattle::kBossExposedPartialPct)
        << "3人裂地双劈 1/2 化解应触发 +20% 轻破绽";

    // 4 人单卫战阵：应生成 4 怪（首领 + 特殊护卫 + 破军卫 109 + 鼓噪卫 110），且鼓噪卫回合末叠蓄势。
    auto& d101 = mem->AddDungeon(101);
    d101.Clear();
    d101.set_id(101);
    d101.set_max_team_size(5);
    d101.set_boss_trial_kind(turnbattle::kBossTrialKindBreakRejuv);
    d101.set_difficulty(1);
    d101.set_round_limit(12);
    mem->SetDungeonMonsters(101, {101, 102});
    mem->SetDungeonMonstersPerPlayer(101, 2);
    auto req4p = MakeBossTrialRequest(5107, 101, 4, 200);
    TurnBattleEngine eng4p(mem);
    ASSERT_TRUE(eng4p.Initialize(req4p));
    uint32_t monCount4p = 0;
    bool hasDrummer = false;
    for (const auto snapshot = eng4p.BuildStateSnapshot(); const auto& a : snapshot.actors()) {
        if (a.actor_type() == BATTLE_ACTOR_TYPE_MONSTER) {
            ++monCount4p;
            if (a.monster_table_id() == turnbattle::kBossTrialMonsterSupportDrummer) hasDrummer = true;
        }
    }
    EXPECT_EQ(monCount4p, 4u);
    EXPECT_TRUE(hasDrummer);
    for (uint64_t pid : {30001ULL, 30002ULL, 30003ULL, 30004ULL}) eng4p.SubmitAction(pid, Command(BATTLE_ACTION_DEFEND));
    const auto r1_4p = eng4p.ResolveCurrentRound();
    EXPECT_EQ(r1_4p.state().boss_momentum_stacks(), 1u) << "鼓噪卫存活回合末应给首领 +1 蓄势";
}

TEST_F(SeasonBattleTest, BossTrialV2TrialJournalSealConditionsWorkCorrectly) {
    BattleSettlementData settle;
    settle.set_battle_id(9001);
    settle.set_player_id(1001);
    settle.set_outcome(BATTLE_OUTCOME_SIDE_A_WIN);
    settle.set_player_team_index(0);
    settle.set_total_rounds(6);
    auto* f = settle.mutable_trial_facts();
    f->set_journal_entry_id(105);
    f->set_trial_rule_version(1);
    f->set_initial_human_count(1);
    f->set_guard_stance_dispelled(true);
    f->set_boss_guard_heal_total(500);
    f->set_heal_interrupt_backlash_count(1);
    f->set_all_self_cleaves_parried(true);

    EXPECT_TRUE(trialjournal::IsValidConditionType(static_cast<uint32_t>(trialjournal::SealConditionType::kDualGuardBreak)));
    EXPECT_TRUE(trialjournal::IsValidConditionType(static_cast<uint32_t>(trialjournal::SealConditionType::kPerfectCleaveParry)));
    EXPECT_TRUE(trialjournal::EvaluateSealCondition(
        static_cast<uint32_t>(trialjournal::SealConditionType::kDualGuardBreak), 0, settle));
    EXPECT_TRUE(trialjournal::EvaluateSealCondition(
        static_cast<uint32_t>(trialjournal::SealConditionType::kPerfectCleaveParry), 0, settle));

    f->set_heal_interrupt_backlash_count(0);
    EXPECT_FALSE(trialjournal::EvaluateSealCondition(
        static_cast<uint32_t>(trialjournal::SealConditionType::kDualGuardBreak), 0, settle));
}

TEST_F(SeasonBattleTest, BossTrialV2BarrierShatterAndVenomParryTriggerExposed) {
    // 1. 灵障首领（kind=3）：击破灵障护盾立即触发 +35% 破绽与崩势破盾事件。
    auto memBarrier = std::make_shared<MemoryBattleDataProvider>();
    SetupBossTrialData(*memBarrier, 105, turnbattle::kBossTrialKindBarrier, /*difficulty=*/1, /*roundLimit=*/12, 10000, 4000);
    auto reqBarrier = MakeBossTrialRequest(5110, 105, 1, 200);
    reqBarrier.mutable_players(0)->set_physical_attack(5000);
    reqBarrier.mutable_trial_context()->set_journal_entry_id(201);
    TurnBattleEngine engBarrier(memBarrier);
    ASSERT_TRUE(engBarrier.Initialize(reqBarrier));
    uint64_t barrierBossId = 0;
    for (const auto snapshot = engBarrier.BuildStateSnapshot(); const auto& a : snapshot.actors()) {
        if (a.is_boss()) barrierBossId = a.actor_id();
    }
    ASSERT_NE(barrierBossId, 0u);
    // R1：灵障护卫为首领附加 12% 灵障护盾（1200）。
    engBarrier.SubmitAction(30001, Command(BATTLE_ACTION_DEFEND));
    engBarrier.ResolveCurrentRound();
    // R2：单点普攻击破灵障护盾 -> 首领陷入 +35% 破绽并记录 stance_break_count。
    engBarrier.SubmitAction(30001, Command(BATTLE_ACTION_ATTACK, barrierBossId));
    const auto br2 = engBarrier.ResolveCurrentRound();
    EXPECT_EQ(br2.state().boss_exposed_pct(), turnbattle::kBossExposedFullPct);
    bool sawShieldShatterExpose = false;
    for (const auto& ev : br2.events()) {
        if (ev.event_type() == BATTLE_EVENT_BOSS_MECHANIC &&
            ev.mechanic_kind() == turnbattle::kBossMechanicStanceBreak &&
            ev.value() == turnbattle::kBossExposedFullPct) {
            sawShieldShatterExpose = true;
        }
    }
    EXPECT_TRUE(sawShieldShatterExpose);
    EXPECT_GE(engBarrier.BuildSettlement(30001).trial_facts().stance_break_count(), 1u);

    // 2. 幽毒首领（kind=4）：2 人局 R2 群体玄毒 1/2 防御触发 +20% 轻破绽，全员防御触发 +35% 完整破绽。
    auto memVenom = std::make_shared<MemoryBattleDataProvider>();
    SetupBossTrialData(*memVenom, 107, turnbattle::kBossTrialKindVenom, /*difficulty=*/1, /*roundLimit=*/12, 30000, 8000);
    auto reqVenomHalf = MakeBossTrialRequest(5111, 107, 2, 200);
    auto reqVenomFull = MakeBossTrialRequest(5112, 107, 2, 200);
    TurnBattleEngine engHalf(memVenom);
    TurnBattleEngine engFull(memVenom);
    ASSERT_TRUE(engHalf.Initialize(reqVenomHalf));
    ASSERT_TRUE(engFull.Initialize(reqVenomFull));
    // R1 预告玄毒群体冲击 -> R2 兑现。
    for (uint64_t pid : {30001ULL, 30002ULL}) {
        engHalf.SubmitAction(pid, Command(BATTLE_ACTION_DEFEND));
        engFull.SubmitAction(pid, Command(BATTLE_ACTION_DEFEND));
    }
    engHalf.ResolveCurrentRound();
    engFull.ResolveCurrentRound();
    // R2：半数防御 vs 全员防御。
    engHalf.SubmitAction(30001, Command(BATTLE_ACTION_DEFEND));
    engHalf.SubmitAction(30002, Command(BATTLE_ACTION_ATTACK, 0));
    const auto vrHalf = engHalf.ResolveCurrentRound();
    EXPECT_EQ(vrHalf.state().boss_exposed_pct(), turnbattle::kBossExposedPartialPct);

    engFull.SubmitAction(30001, Command(BATTLE_ACTION_DEFEND));
    engFull.SubmitAction(30002, Command(BATTLE_ACTION_DEFEND));
    const auto vrFull = engFull.ResolveCurrentRound();
    EXPECT_EQ(vrFull.state().boss_exposed_pct(), turnbattle::kBossExposedFullPct);
}

// ---- 五行阵法 × 人宠相生合击 × 五行幻境周常爬塔 × 道友切磋坊 × 战报配装摘要 ----

// 组队取 1 号位的阵法(wuxing-gameplay-expansions-v1.md 模块 A)。修复前 1 号位没布阵时会往后找第一个布了阵的队友。
TEST_F(SeasonBattleTest, TeamFormationComesFromTheFirstMemberOnly) {
    BattlePlayerSnapshot teammate = Player(kHero);
    teammate.set_player_id(kHero + 1);
    teammate.set_formation_id(2);
    *request.add_players() = teammate;
    for (const uint32_t leadFormation : {0u, 1u}) {
        Player(kHero).set_formation_id(leadFormation);
        TurnBattleEngine engine(data);
        ASSERT_TRUE(engine.Initialize(request));
        EXPECT_EQ(leadFormation, engine.BuildStateSnapshot().team_a_formation_id());
    }
}

TEST_F(SeasonBattleTest, WuxingFormationCounterAndHumanPetSynergy) {
    // 1. 天覆阵(1, 人物速度+1% / 直伤+5%, 克地载阵+5%) vs 地载阵(2, 开局4%盾 / 减伤-7%)
    Player(kHero).set_formation_id(1);
    Player(kHero).set_class_id(1); // 金
    auto* pet = Player(kHero).add_pets();
    pet->set_pet_id(77001);
    pet->set_owner_player_id(kHero);
    pet->set_pet_table_id(18); // 水（金生水 → 触发每 3 回合相生合击）
    pet->set_pet_name("碧水绯耳灵");
    pet->set_level(60);
    pet->set_max_health(5000);
    pet->set_max_mana(1000);
    pet->mutable_base_attributes()->set_health(5000);
    pet->mutable_base_attributes()->set_mana(1000);
    pet->mutable_base_attributes()->set_speed(90);
    pet->set_physical_attack(400);
    pet->set_defense(100);

    Player(kEnemy).set_formation_id(2);
    Player(kEnemy).set_class_id(4); // 火

    TurnBattleEngine engine(data);
    ASSERT_TRUE(engine.Initialize(request));
    const auto initState = engine.BuildStateSnapshot();
    EXPECT_EQ(initState.team_a_formation_id(), 1u);
    EXPECT_EQ(initState.team_b_formation_id(), 2u);
    // 地载阵开局 4% 最大气血护盾（10000 * 4% = 400）
    EXPECT_EQ(engine.TournamentEarthShieldOf(kEnemy), 400u);
    EXPECT_FALSE(initState.wuxing_synergy_active_this_round());

    // Round 1 & Round 2 不触发相生合击
    for (int r = 1; r <= 2; ++r) {
        engine.SubmitAction(kHero, Command(BATTLE_ACTION_DEFEND));
        engine.SubmitAction(kEnemy, Command(BATTLE_ACTION_DEFEND));
        const auto turn = engine.ResolveCurrentRound();
        EXPECT_FALSE(turn.state().wuxing_synergy_active_this_round());
    }
    // Round 3 触发金生水「人宠五行相生合击」事件 (+10%)
    engine.SubmitAction(kHero, Command(BATTLE_ACTION_DEFEND));
    engine.SubmitAction(kEnemy, Command(BATTLE_ACTION_DEFEND));
    const auto turn3 = engine.ResolveCurrentRound();
    EXPECT_TRUE(turn3.state().wuxing_synergy_active_this_round());
    bool sawSynergyEvent = false;
    for (const auto& ev : turn3.events()) {
        if (ev.event_type() == BATTLE_EVENT_WUXING_SYNERGY && ev.source_id() == kHero &&
            ev.value() == turnbattle::wuxing::kSynergyBonusPct) {
            sawSynergyEvent = true;
        }
    }
    EXPECT_TRUE(sawSynergyEvent);
}

namespace {

void AddTestPet(BattlePlayerSnapshot& owner, uint64_t petId, uint64_t speed) {
    auto* pet = owner.add_pets();
    pet->set_pet_id(petId);
    pet->set_owner_player_id(owner.player_id());
    pet->set_level(30);
    pet->set_max_health(5000);
    pet->mutable_base_attributes()->set_health(5000);
    pet->mutable_base_attributes()->set_speed(speed);
}

uint64_t PetActorOf(const BattleStateS2C& state, uint64_t ownerId) {
    for (const auto& actor : state.actors()) {
        if (actor.actor_type() == BATTLE_ACTOR_TYPE_PET && actor.owner_player_id() == ownerId) return actor.actor_id();
    }
    return 0;
}

// 群体行动控制:最多 5 个目标、状态 6(冰冻),只用来数本回合被判定过的目标。
void AddGroupFreezeSkill(MemoryBattleDataProvider& data, uint32_t skillId, uint32_t buffId) {
    auto& skill = data.AddSkill(skillId);
    skill.Clear();
    skill.set_id(skillId);
    skill.set_battle_model(1);
    skill.set_caster_mask(1);
    skill.set_ability_kind(1);
    skill.set_unlock_level(1);
    skill.set_max_rank(10);
    skill.set_target_team(1);
    skill.set_max_targets(5);
    skill.set_pet_max_targets(1);
    skill.add_skill_type(turnbattle::kSkillTypeBitGeneral);
    skill.set_mana_percent(0.01);
    skill.add_effect(buffId);
    auto& freeze = data.AddBuff(buffId);
    freeze.Clear();
    freeze.set_id(buffId);
    freeze.set_battle_op(static_cast<uint32_t>(BattleEffectOp::Control));
    freeze.set_state_kind(6);
    freeze.set_application_chance(0.5);
    freeze.set_duration_rounds(1);
}

// 单体物理伤害技:固定伤害 2000,pvpDamagePct 写进技能表 pvp_damage_pct。
void AddPlainDamageSkill(MemoryBattleDataProvider& data, uint32_t skillId, uint32_t pvpDamagePct) {
    auto& skill = data.AddSkill(skillId);
    skill.Clear();
    skill.set_id(skillId);
    skill.set_battle_model(1);
    skill.set_caster_mask(1);
    skill.set_ability_kind(1);
    skill.set_unlock_level(1);
    skill.set_max_rank(10);
    skill.set_target_team(1);
    skill.set_max_targets(1);
    skill.set_pet_max_targets(1);
    skill.add_skill_type(turnbattle::kSkillTypeBitGeneral);
    skill.set_damage_type(combatdamage::kPhysicalDamage);
    skill.set_mana_percent(0.01);
    skill.set_pvp_damage_pct(pvpDamagePct);
    skill.add_effect(skillId * 10);
    auto& damage = data.AddBuff(skillId * 10);
    damage.Clear();
    damage.set_id(skillId * 10);
    damage.set_battle_op(static_cast<uint32_t>(BattleEffectOp::Damage));
    data.SetSkillDamage(skillId, 2000);
}

// 单体治疗技:每级 20 点治疗,人宠都能放,petPvpValuePct 写进技能表 pet_pvp_value_pct。
void AddPlainHealSkill(MemoryBattleDataProvider& data, uint32_t skillId, uint32_t petPvpValuePct) {
    auto& heal = data.AddSkill(skillId);
    heal.Clear();
    heal.set_id(skillId);
    heal.set_battle_model(1);
    heal.set_caster_mask(3);
    heal.set_ability_kind(1);
    heal.set_unlock_level(1);
    heal.set_max_rank(10);
    heal.set_target_team(2);
    heal.set_max_targets(1);
    heal.set_pet_max_targets(1);
    heal.add_skill_type(turnbattle::kSkillTypeBitGeneral);
    heal.set_mana_percent(0.01);
    heal.set_pet_pvp_value_pct(petPvpValuePct);
    heal.add_effect(skillId * 10);
    auto& healBuff = data.AddBuff(skillId * 10);
    healBuff.Clear();
    healBuff.set_id(skillId * 10);
    healBuff.set_battle_op(static_cast<uint32_t>(BattleEffectOp::Heal));
    healBuff.set_per_level(20);
}

// 宠物会放 skillId:给足法力并学会该技能。
void TeachPetSkill(BattlePetSnapshot& pet, uint32_t skillId) {
    pet.set_max_mana(1000);
    pet.mutable_base_attributes()->set_mana(1000);
    pet.add_skill_table_ids(skillId);
    (*pet.mutable_skill_ranks())[skillId] = 1;
}

uint64_t HealDealt(const TurnResultS2C& turn, uint64_t casterId, uint64_t targetId) {
    uint64_t total = 0;
    for (const auto& ev : turn.events()) {
        if (ev.event_type() == BATTLE_EVENT_HEAL && ev.source_id() == casterId && ev.target_id() == targetId) total += ev.value();
    }
    return total;
}

uint64_t SkillDamageDealt(const TurnResultS2C& turn, uint64_t casterId, uint32_t skillId) {
    uint64_t total = 0;
    for (const auto& ev : turn.events()) {
        if (ev.event_type() == BATTLE_EVENT_DAMAGE && ev.source_id() == casterId && ev.skill_table_id() == skillId)
            total += ev.value();
    }
    return total;
}

// 落地出 BUFF_ADD,没落地出 RESIST:两者都算这个目标被判定过一次。
std::vector<uint64_t> ControlRolledTargets(const TurnResultS2C& turn, uint64_t casterId, uint32_t buffId) {
    std::vector<uint64_t> rolled;
    for (const auto& ev : turn.events()) {
        if ((ev.event_type() == BATTLE_EVENT_BUFF_ADD || ev.event_type() == BATTLE_EVENT_RESIST) &&
            ev.source_id() == casterId && ev.buff_table_id() == buffId &&
            std::find(rolled.begin(), rolled.end(), ev.target_id()) == rolled.end()) {
            rolled.push_back(ev.target_id());
        }
    }
    return rolled;
}

} // namespace

// 第四轮:阵法速度只加人物。风扬阵(+2%)让英雄 1000 → 1020 抢在敌方 1015 之前;
// 英雄的宝宝仍按自身 1000 出手,排在敌方宝宝 1010 之后(宝宝也吃阵法的话会变成 1020 抢先)。
TEST_F(SeasonBattleTest, FormationSpeedAppliesToPlayersOnly) {
    Player(kHero).set_formation_id(3);
    Player(kHero).mutable_base_attributes()->set_speed(1000);
    Player(kEnemy).mutable_base_attributes()->set_speed(1015);
    AddTestPet(Player(kHero), 77101, 1000);
    AddTestPet(Player(kEnemy), 77102, 1010);

    TurnBattleEngine engine(data);
    ASSERT_TRUE(engine.Initialize(request));
    const auto state = engine.BuildStateSnapshot();
    const uint64_t heroPet = PetActorOf(state, kHero);
    const uint64_t enemyPet = PetActorOf(state, kEnemy);
    ASSERT_NE(heroPet, 0u);
    ASSERT_NE(enemyPet, 0u);

    engine.SubmitAction(kHero, Command(BATTLE_ACTION_DEFEND));
    engine.SubmitAction(kEnemy, Command(BATTLE_ACTION_DEFEND));
    engine.ResolveCurrentRound();
    const std::vector<uint64_t> expected{kHero, kEnemy, enemyPet, heroPet};
    EXPECT_EQ(engine.LastActionOrder(), expected);
}

// 第四轮:对人战里带行动控制的技能只作用于所选目标;打怪仍按表里的目标数。
TEST_F(SeasonBattleTest, PvpActionControlHitsOnlySelectedTargetWhilePveKeepsGroup) {
    AddGroupFreezeSkill(*data, 8951, 89510);
    Player(kHero).add_skill_table_ids(8951);
    (*Player(kHero).mutable_skill_ranks())[8951] = 1;
    AddTestPet(Player(kEnemy), 77202, 10);

    TurnBattleEngine pvp(data);
    ASSERT_TRUE(pvp.Initialize(request));
    ASSERT_NE(PetActorOf(pvp.BuildStateSnapshot(), kEnemy), 0u);
    pvp.SubmitAction(kHero, Command(BATTLE_ACTION_SKILL, kEnemy, 8951));
    pvp.SubmitAction(kEnemy, Command(BATTLE_ACTION_DEFEND));
    const auto pvpTurn = pvp.ResolveCurrentRound();
    EXPECT_EQ(ControlRolledTargets(pvpTurn, kHero, 89510), std::vector<uint64_t>{kEnemy});

    auto mem = std::make_shared<MemoryBattleDataProvider>();
    SetupBossTrialData(*mem, 101, turnbattle::kBossTrialKindBreakRejuv, /*difficulty=*/1, /*roundLimit=*/15);
    AddGroupFreezeSkill(*mem, 8951, 89510);
    auto req = MakeBossTrialRequest(5201, 101, /*playerCount=*/1);
    req.mutable_players(0)->add_skill_table_ids(8951);
    (*req.mutable_players(0)->mutable_skill_ranks())[8951] = 1;
    TurnBattleEngine pve(mem);
    ASSERT_TRUE(pve.Initialize(req));
    uint64_t bossId = 0;
    const auto pveSnapshot = pve.BuildStateSnapshot();
    for (const auto& actor : pveSnapshot.actors()) {
        if (actor.actor_type() == BATTLE_ACTOR_TYPE_MONSTER && actor.is_boss()) bossId = actor.actor_id();
    }
    ASSERT_NE(bossId, 0u);
    pve.SubmitAction(30001, Command(BATTLE_ACTION_SKILL, bossId, 8951));
    const auto pveTurn = pve.ResolveCurrentRound();
    EXPECT_EQ(ControlRolledTargets(pveTurn, 30001, 89510).size(), 2u) << "首领与护卫都被判定";
}

// 第四轮:每侧 3 名及以上玩家时行动控制最多作用于 2 个目标;放了一个控制,自己其余控制技能一起进入同样的冷却。
TEST_F(SeasonBattleTest, PvpTeamActionControlHitsTwoTargetsAndSharesCooldown) {
    request.set_match_mode(7);  // MATCH_MODE_PVP_TEAM
    for (const uint64_t id : {uint64_t{102}, uint64_t{103}, uint64_t{202}, uint64_t{203}}) {
        auto* p = request.add_players();
        *p = Player(id < 200 ? kHero : kEnemy);
        p->set_player_id(id);
    }
    AddGroupFreezeSkill(*data, 8951, 89510);
    AddGroupFreezeSkill(*data, 8952, 89520);
    for (const uint32_t skillId : {8951u, 8952u}) {
        data->AddSkill(skillId).set_cooldown_rounds(3);
        Player(kHero).add_skill_table_ids(skillId);
        (*Player(kHero).mutable_skill_ranks())[skillId] = 1;
    }

    TurnBattleEngine engine(data);
    ASSERT_TRUE(engine.Initialize(request));
    engine.SubmitAction(kHero, Command(BATTLE_ACTION_SKILL, kEnemy, 8951));
    for (const uint64_t id : {uint64_t{102}, uint64_t{103}, kEnemy, uint64_t{202}, uint64_t{203}}) {
        engine.SubmitAction(id, Command(BATTLE_ACTION_DEFEND));
    }
    const auto turn = engine.ResolveCurrentRound();
    const auto rolled = ControlRolledTargets(turn, kHero, 89510);
    ASSERT_EQ(rolled.size(), 2u);
    EXPECT_EQ(rolled.front(), kEnemy);

    const auto state = engine.BuildStateSnapshot();
    const auto& cooldowns = ActorOf(state, kHero).skill_cooldown_rounds();
    const auto cast = cooldowns.find(8951);
    const auto shared = cooldowns.find(8952);
    ASSERT_NE(cast, cooldowns.end());
    ASSERT_NE(shared, cooldowns.end()) << "没放的控制技能也进入冷却";
    EXPECT_EQ(shared->second, cast->second);
}

// 第四轮:对人战行动控制的最终命中率再乘 kPvpActionControlChanceFactor,打怪不乘。
// 表里命中率取 0.8、双方没有装备命中与抗性,碰不到 5%~85% 的夹取:对人战应落在 64% 上下,打怪仍是 80%。
TEST_F(SeasonBattleTest, PvpActionControlChanceFactorLowersLandingRateInPvpOnly) {
    constexpr double kTableChance = 0.8;
    constexpr uint32_t kSeeds = 400;
    const auto landedOn = [](const TurnResultS2C& turn, uint64_t casterId, uint64_t targetId) {
        for (const auto& ev : turn.events()) {
            if (ev.event_type() == BATTLE_EVENT_BUFF_ADD && ev.source_id() == casterId &&
                ev.target_id() == targetId && ev.buff_table_id() == 89510) return true;
        }
        return false;
    };

    AddGroupFreezeSkill(*data, 8951, 89510);
    data->AddBuff(89510).set_application_chance(kTableChance);
    Player(kHero).add_skill_table_ids(8951);
    (*Player(kHero).mutable_skill_ranks())[8951] = 1;
    uint32_t pvpLanded = 0;
    for (uint32_t seed = 1; seed <= kSeeds; ++seed) {
        request.set_seed(seed);
        TurnBattleEngine engine(data);
        ASSERT_TRUE(engine.Initialize(request));
        engine.SubmitAction(kHero, Command(BATTLE_ACTION_SKILL, kEnemy, 8951));
        engine.SubmitAction(kEnemy, Command(BATTLE_ACTION_DEFEND));
        if (landedOn(engine.ResolveCurrentRound(), kHero, kEnemy)) ++pvpLanded;
    }
    EXPECT_NEAR(static_cast<double>(pvpLanded) / kSeeds, kTableChance * turnbattle::kPvpActionControlChanceFactor, 0.08);

    auto mem = std::make_shared<MemoryBattleDataProvider>();
    SetupBossTrialData(*mem, 101, turnbattle::kBossTrialKindBreakRejuv, /*difficulty=*/1, /*roundLimit=*/15);
    AddGroupFreezeSkill(*mem, 8951, 89510);
    mem->AddBuff(89510).set_application_chance(kTableChance);
    auto req = MakeBossTrialRequest(5203, 101, /*playerCount=*/1);
    req.mutable_players(0)->add_skill_table_ids(8951);
    (*req.mutable_players(0)->mutable_skill_ranks())[8951] = 1;
    uint32_t pveLanded = 0;
    for (uint32_t seed = 1; seed <= kSeeds; ++seed) {
        req.set_seed(seed);
        TurnBattleEngine engine(mem);
        ASSERT_TRUE(engine.Initialize(req));
        uint64_t bossId = 0;
        const auto initialSnapshot = engine.BuildStateSnapshot();
        for (const auto& actor : initialSnapshot.actors()) {
            if (actor.actor_type() == BATTLE_ACTOR_TYPE_MONSTER && actor.is_boss()) bossId = actor.actor_id();
        }
        ASSERT_NE(bossId, 0u);
        engine.SubmitAction(30001, Command(BATTLE_ACTION_SKILL, bossId, 8951));
        if (landedOn(engine.ResolveCurrentRound(), 30001, bossId)) ++pveLanded;
    }
    EXPECT_NEAR(static_cast<double>(pveLanded) / kSeeds, kTableChance, 0.08);
}

// 第四轮:技能表 pvp_damage_pct 只在对人战乘到本技能的伤害上(0 = 不调整);打首领时同一技能伤害不变。
TEST_F(SeasonBattleTest, PvpSkillDamagePctScalesPvpDamageOnly) {
    Player(kHero).add_skill_table_ids(8961);
    (*Player(kHero).mutable_skill_ranks())[8961] = 1;
    const auto pvpDamage = [&](uint32_t pct) {
        AddPlainDamageSkill(*data, 8961, pct);
        TurnBattleEngine engine(data);
        EXPECT_TRUE(engine.Initialize(request));
        engine.SubmitAction(kHero, Command(BATTLE_ACTION_SKILL, kEnemy, 8961));
        engine.SubmitAction(kEnemy, Command(BATTLE_ACTION_DEFEND));
        return SkillDamageDealt(engine.ResolveCurrentRound(), kHero, 8961);
    };
    const uint64_t unchanged = pvpDamage(0);
    ASSERT_GT(unchanged, 10u);
    EXPECT_EQ(pvpDamage(100), unchanged);
    EXPECT_NEAR(static_cast<double>(pvpDamage(200)), 2.0 * static_cast<double>(unchanged), 2.0);

    const auto pveDamage = [](uint32_t pct) {
        auto mem = std::make_shared<MemoryBattleDataProvider>();
        SetupBossTrialData(*mem, 101, turnbattle::kBossTrialKindBreakRejuv, /*difficulty=*/1, /*roundLimit=*/15);
        AddPlainDamageSkill(*mem, 8961, pct);
        auto req = MakeBossTrialRequest(5301, 101, /*playerCount=*/1);
        req.mutable_players(0)->add_skill_table_ids(8961);
        (*req.mutable_players(0)->mutable_skill_ranks())[8961] = 1;
        TurnBattleEngine engine(mem);
        EXPECT_TRUE(engine.Initialize(req));
        uint64_t bossId = 0;
        const auto initialSnapshot = engine.BuildStateSnapshot();
        for (const auto& actor : initialSnapshot.actors()) {
            if (actor.actor_type() == BATTLE_ACTOR_TYPE_MONSTER && actor.is_boss()) bossId = actor.actor_id();
        }
        EXPECT_NE(bossId, 0u);
        engine.SubmitAction(30001, Command(BATTLE_ACTION_SKILL, bossId, 8961));
        return SkillDamageDealt(engine.ResolveCurrentRound(), 30001, 8961);
    };
    const uint64_t pveUnchanged = pveDamage(0);
    EXPECT_GT(pveUnchanged, 0u);
    EXPECT_EQ(pveDamage(200), pveUnchanged);
}

// 第四轮:技能表 pet_pvp_value_pct 只在对人战、宝宝施放时乘到按配置结算的效果数值上(人宠同原型参数可以不同);
// 人物施放不变,打首领时宝宝施放也不变。
TEST_F(SeasonBattleTest, PetPvpValuePctScalesPetCastInPvpOnly) {
    AddPlainHealSkill(*data, 8962, 300);
    Player(kHero).mutable_base_attributes()->set_health(5000);
    Player(kHero).add_skill_table_ids(8962);
    (*Player(kHero).mutable_skill_ranks())[8962] = 1;
    AddTestPet(Player(kHero), 77103, 100);
    TeachPetSkill(*Player(kHero).mutable_pets(0), 8962);

    TurnBattleEngine engine(data);
    ASSERT_TRUE(engine.Initialize(request));
    const uint64_t heroPet = PetActorOf(engine.BuildStateSnapshot(), kHero);
    ASSERT_NE(heroPet, 0u);
    ASSERT_EQ(engine.ValidateAction(kHero, Command(BATTLE_ACTION_SKILL, kHero, 8962)), kSuccess);
    engine.SubmitAction(kHero, Command(BATTLE_ACTION_SKILL, kHero, 8962));
    ASSERT_EQ(engine.ValidateActorAction(kHero, heroPet, Command(BATTLE_ACTION_SKILL, kHero, 8962)), kSuccess);
    engine.SubmitActorAction(kHero, heroPet, Command(BATTLE_ACTION_SKILL, kHero, 8962));
    ASSERT_TRUE(engine.SubmitAction(kEnemy, Command(BATTLE_ACTION_DEFEND)));
    const auto turn = engine.ResolveCurrentRound();
    const uint64_t heroHeal = HealDealt(turn, kHero, kHero);
    ASSERT_GT(heroHeal, 0u);
    EXPECT_NEAR(static_cast<double>(HealDealt(turn, heroPet, kHero)), 3.0 * static_cast<double>(heroHeal), 3.0);

    const auto pvePetHeal = [](uint32_t pct) {
        auto mem = std::make_shared<MemoryBattleDataProvider>();
        SetupBossTrialData(*mem, 101, turnbattle::kBossTrialKindBreakRejuv, /*difficulty=*/1, /*roundLimit=*/15);
        AddPlainHealSkill(*mem, 8962, pct);
        auto req = MakeBossTrialRequest(5302, 101, /*playerCount=*/1);
        auto& hero = *req.mutable_players(0);
        hero.mutable_base_attributes()->set_health(10000);
        AddTestPet(hero, 77104, 100);
        TeachPetSkill(*hero.mutable_pets(0), 8962);
        TurnBattleEngine engine(mem);
        EXPECT_TRUE(engine.Initialize(req));
        const uint64_t trialPet = PetActorOf(engine.BuildStateSnapshot(), 30001);
        EXPECT_NE(trialPet, 0u);
        engine.SubmitAction(30001, Command(BATTLE_ACTION_DEFEND));
        EXPECT_TRUE(engine.SubmitActorAction(30001, trialPet, Command(BATTLE_ACTION_SKILL, 30001, 8962)));
        return HealDealt(engine.ResolveCurrentRound(), trialPet, 30001);
    };
    const uint64_t pveUnchanged = pvePetHeal(0);
    EXPECT_GT(pveUnchanged, 0u);
    EXPECT_EQ(pvePetHeal(300), pveUnchanged);
}

TEST_F(SeasonBattleTest, WuxingRealmNodeScalingOpeningShieldAndSettlementEcho) {
    auto mem = std::make_shared<MemoryBattleDataProvider>();
    SetupBossTrialData(*mem, 101, turnbattle::kBossTrialKindBreakRejuv, /*difficulty=*/1, /*roundLimit=*/15, 2000, 1000);
    auto req = MakeBossTrialRequest(6001, 101, 1, 200);
    auto* p = req.mutable_players(0);
    p->set_physical_attack(6000);
    auto* tc = p->mutable_tower_context();
    tc->set_week_key(202648);
    tc->set_run_id(7);
    tc->set_floor(5);
    tc->set_realm_version(turnbattle::wuxing::kRealmV2Version);
    tc->set_node_kind(turnbattle::wuxing::kRealmNodeElite);
    tc->set_leyline_element(TOURNAMENT_LEYLINE_EARTH);
    for (const uint32_t boonId : {turnbattle::wuxing::kBoonEarthDoubleReflect, turnbattle::wuxing::kBoonEarthClutchShield,
                                  turnbattle::wuxing::kBoonEarthShieldStrike}) {
        tc->add_active_sigil_ids(boonId);
    }

    TurnBattleEngine engine(mem);
    ASSERT_TRUE(engine.Initialize(req));
    // 开局护盾 = 20000 * (土厚灵脉 8% + 643 坤元借力 18% + 三土共鸣 10%)
    EXPECT_EQ(engine.TournamentEarthShieldOf(30001), 7200u);
    const auto state = engine.BuildStateSnapshot();
    ASSERT_TRUE(state.has_tower_context());
    EXPECT_EQ(state.tower_context().floor(), 5u);
    // 第 5 关精英的怪物气血 138%（82 + 4*10 + 16）：首领 2000 -> 2760
    for (const auto& a : state.actors()) {
        if (a.is_boss()) {
            EXPECT_EQ(a.max_health(), 2760u);
        }
    }
    // 自动战斗快速打穿验证结算回传
    engine.SetActorAuto(30001, true);
    for (int i = 0; i < 15 && engine.Outcome() == BATTLE_OUTCOME_ONGOING; ++i) {
        engine.ResolveCurrentRound();
    }
    EXPECT_EQ(engine.Outcome(), BATTLE_OUTCOME_SIDE_A_WIN);
    const auto settle = engine.BuildSettlement(30001);
    ASSERT_TRUE(settle.has_tower_settlement());
    EXPECT_EQ(settle.tower_settlement().week_key(), 202648u);
    EXPECT_EQ(settle.tower_settlement().run_id(), 7u);
    EXPECT_EQ(settle.tower_settlement().floor(), 5u);
    EXPECT_GT(settle.tower_settlement().total_rounds(), 0u);
    EXPECT_EQ(settle.defeated_monsters_size(), 0) << "五行幻境不发放常规野怪击杀与掉落";
}

TEST_F(SeasonBattleTest, CustomDuelRulesPolarityBanControlAndRoundLimitDraw) {
    // 非法回合上限 10 必须被 Initialize 拒绝
    auto badReq = request;
    badReq.mutable_custom_duel_rules()->set_round_limit_override(10);
    TurnBattleEngine badEngine(data);
    EXPECT_FALSE(badEngine.Initialize(badReq));

    // 注册控制技能用于验证 ban_control_skills
    auto& stunBuff = data->AddBuff(8901);
    stunBuff.Clear();
    stunBuff.set_id(8901);
    stunBuff.set_buff_type(turnbattle::kBuffTypeStun);
    stunBuff.set_duration(6.0);
    auto& stunSkill = data->AddSkill(8901);
    stunSkill.Clear();
    stunSkill.set_id(8901);
    stunSkill.add_skill_type(turnbattle::kSkillTypeBitGeneral);
    stunSkill.add_targeting_mode(1);
    stunSkill.add_effect(8901);
    Player(kHero).add_skill_table_ids(8901);

    auto* rules = request.mutable_custom_duel_rules();
    rules->set_enable_polarity_rotation(true);
    rules->set_ban_control_skills(true);
    rules->set_round_limit_override(8);
    rules->set_allow_public_spectate(true);

    TurnBattleEngine engine(data);
    ASSERT_TRUE(engine.Initialize(request));
    const auto initState = engine.BuildStateSnapshot();
    EXPECT_EQ(initState.round_limit(), 8u);
    EXPECT_NE(initState.active_polarity(), 0u);
    EXPECT_TRUE(initState.custom_duel_rules().ban_control_skills());
    // 禁控模式下，提交控制技能必须被校验拒绝
    EXPECT_NE(engine.ValidateAction(kHero, Command(BATTLE_ACTION_SKILL, kEnemy, 8901)), kSuccess);

    // 双方防御打满 8 回合必判平局
    for (int r = 0; r < 8 && engine.Outcome() == BATTLE_OUTCOME_ONGOING; ++r) {
        engine.SubmitAction(kHero, Command(BATTLE_ACTION_DEFEND));
        engine.SubmitAction(kEnemy, Command(BATTLE_ACTION_DEFEND));
        engine.ResolveCurrentRound();
    }
    EXPECT_EQ(engine.Outcome(), BATTLE_OUTCOME_DRAW);
}

// 物法易势每 2 回合换一次势,强势那一系的直接伤害 ×1.15。快照 1=物势、2=法势:
// 法势曾按伤害类型存成 0,等于没有易势,一半回合既不加成也不出横幅。
TEST_F(SeasonBattleTest, PolarityRotationBoostsEachDamageTypeInItsOwnPhase) {
    constexpr uint32_t kPhysicalSkill = 8911;
    constexpr uint32_t kMagicSkill = 8912;
    AddModernSkill(kPhysicalSkill, 0, combatdamage::kPhysicalDamage, 500.0);
    AddModernSkill(kMagicSkill, 0, combatdamage::kMagicDamage, 500.0);
    for (const uint32_t skillId : {kPhysicalSkill, kMagicSkill}) {
        Player(kHero).add_skill_table_ids(skillId);
        (*Player(kHero).mutable_skill_ranks())[skillId] = 1;
    }
    request.mutable_custom_duel_rules()->set_enable_polarity_rotation(true);
    TurnBattleEngine engine(data);
    ASSERT_TRUE(engine.Initialize(request));

    std::map<std::pair<uint32_t, uint32_t>, uint64_t> damageBySkillAndPolarity;
    for (uint32_t round = 1; round <= 4; ++round) {
        const auto state = engine.BuildStateSnapshot();
        EXPECT_EQ(state.next_polarity_switch_round(), round <= 2 ? 3u : 5u);
        const uint32_t skillId = round % 2 == 1 ? kPhysicalSkill : kMagicSkill;
        engine.SubmitAction(kHero, Command(BATTLE_ACTION_SKILL, kEnemy, skillId));
        engine.SubmitAction(kEnemy, Command(BATTLE_ACTION_ATTACK, kHero));
        const auto turn = engine.ResolveCurrentRound();
        for (const auto& ev : turn.events()) {
            if (ev.event_type() == BATTLE_EVENT_DAMAGE && ev.skill_table_id() == skillId) {
                damageBySkillAndPolarity[{skillId, state.active_polarity()}] = ev.value();
            }
        }
    }
    using turnbattle::kPolarityMagic;
    using turnbattle::kPolarityPhysical;
    ASSERT_EQ(damageBySkillAndPolarity.size(), 4u) << "两招都该各遇到一次物势和一次法势";
    const uint64_t plainPhysical = damageBySkillAndPolarity[{kPhysicalSkill, kPolarityMagic}];
    const uint64_t plainMagic = damageBySkillAndPolarity[{kMagicSkill, kPolarityPhysical}];
    ASSERT_GT(plainPhysical, 0u);
    ASSERT_GT(plainMagic, 0u);
    EXPECT_EQ((damageBySkillAndPolarity[{kPhysicalSkill, kPolarityPhysical}]), plainPhysical * 115u / 100u);
    EXPECT_EQ((damageBySkillAndPolarity[{kMagicSkill, kPolarityMagic}]), plainMagic * 115u / 100u);
}

TEST_F(SeasonBattleTest, BattleReplayHeaderCarriesSanitizedActorBuilds) {
    TurnBattleEngine engine(data);
    ASSERT_TRUE(engine.Initialize(request));
    ::BattleActorBuildSummary build;
    build.set_player_id(kHero);
    build.set_name("Hero");
    build.set_formation_id(3);
    build.set_wuxing_element(2);
    build.set_season_seal_id(101);
    build.add_skill_table_ids(15001);

    turnbattle::BattleReplayHeader header;
    header.battleId = request.battle_id();
    header.matchMode = request.match_mode();
    header.battleConfigId = request.battle_config_id();
    header.startedAtMs = 1764000000000ULL;
    header.actorBuilds.push_back(build);

    turnbattle::BattleReplayRecorder recorder(header, engine.BuildStateSnapshot());
    const auto env = recorder.Freeze(BATTLE_OUTCOME_DRAW, 1, 1764000060000ULL);
    ASSERT_TRUE(env.has_value());
    const auto raw = turnbattle::GzipDecompress(env->payload(), turnbattle::kMaxBattleReplayRawBytes);
    ASSERT_TRUE(raw.has_value());
    ::BattleReplay decoded;
    ASSERT_TRUE(decoded.ParseFromString(*raw));
    ASSERT_EQ(decoded.actor_builds_size(), 1);
    EXPECT_EQ(decoded.actor_builds(0).player_id(), kHero);
    EXPECT_EQ(decoded.actor_builds(0).formation_id(), 3u);
    EXPECT_EQ(decoded.actor_builds(0).season_seal_id(), 101u);
}

TEST_F(SeasonBattleTest, SymmetricWeeklyAffixesApplyCleanlyAndFailClosedOnMismatch) {
    // 1. 双方词缀不一致时 fail-closed 退回 0
    Player(kHero).set_season_weekly_affix_id(seasonrules::kWeeklyAffixSpiritRecovery);
    Player(kEnemy).set_season_weekly_affix_id(seasonrules::kWeeklyAffixOpeningGuard);
    TurnBattleEngine mismatchEngine(data);
    ASSERT_TRUE(mismatchEngine.Initialize(request));
    EXPECT_EQ(mismatchEngine.BuildStateSnapshot().season_weekly_affix_id(), 0u);

    // 2. 灵息充盈周 (2)：双方防御额外回复 3% 最大法力（10000 -> +300）
    Player(kHero).set_season_weekly_affix_id(seasonrules::kWeeklyAffixSpiritRecovery);
    Player(kEnemy).set_season_weekly_affix_id(seasonrules::kWeeklyAffixSpiritRecovery);
    Player(kHero).mutable_base_attributes()->set_mana(5000);
    Player(kEnemy).mutable_base_attributes()->set_mana(5000);
    TurnBattleEngine manaEngine(data);
    ASSERT_TRUE(manaEngine.Initialize(request));
    EXPECT_EQ(manaEngine.BuildStateSnapshot().season_weekly_affix_id(),
              seasonrules::kWeeklyAffixSpiritRecovery);
    manaEngine.SubmitAction(kHero, Command(BATTLE_ACTION_DEFEND));
    manaEngine.SubmitAction(kEnemy, Command(BATTLE_ACTION_DEFEND));
    manaEngine.ResolveCurrentRound();
    const auto manaState = manaEngine.BuildStateSnapshot();
    EXPECT_EQ(ActorOf(manaState, kHero).attributes().mana(), 5300u);
    EXPECT_EQ(ActorOf(manaState, kEnemy).attributes().mana(), 5300u);

    // 3. 锦标赛五行灵脉存在时压制周词缀，防多层环境叠加
    request.mutable_tournament_context()->set_match_id(99);
    request.mutable_tournament_context()->set_leyline_element(TOURNAMENT_LEYLINE_WATER);
    TurnBattleEngine leylineEngine(data);
    ASSERT_TRUE(leylineEngine.Initialize(request));
    EXPECT_EQ(leylineEngine.BuildStateSnapshot().season_weekly_affix_id(), 0u);
    request.clear_tournament_context();

    // 4. 先机守势周 (3) 降低前 2 回合直伤 vs 锋芒竞速周 (4) 对无盾目标增伤 5%
    auto measureRound1AttackDamage = [&](uint32_t affixId) -> uint64_t {
        Player(kHero).set_season_weekly_affix_id(affixId);
        Player(kEnemy).set_season_weekly_affix_id(affixId);
        Player(kEnemy).mutable_base_attributes()->set_health(10000);
        TurnBattleEngine eng(data);
        EXPECT_TRUE(eng.Initialize(request));
        eng.SubmitAction(kHero, Command(BATTLE_ACTION_ATTACK, kEnemy));
        eng.SubmitAction(kEnemy, Command(BATTLE_ACTION_ATTACK, kHero));
        eng.ResolveCurrentRound();
        return 10000u - ActorOf(eng.BuildStateSnapshot(), kEnemy).attributes().health();
    };
    const uint64_t baseDmg = measureRound1AttackDamage(seasonrules::kWeeklyAffixNone);
    const uint64_t guardDmg = measureRound1AttackDamage(seasonrules::kWeeklyAffixOpeningGuard);
    const uint64_t sharpDmg = measureRound1AttackDamage(seasonrules::kWeeklyAffixSharpTempo);
    EXPECT_LT(guardDmg, baseDmg) << "先机守势周第 1 回合直伤应降低 8%";
    EXPECT_GT(sharpDmg, baseDmg) << "锋芒竞速周攻击无盾目标直伤应提升 5%";

    // 5. 护盾过载周 (1)：双方技能护盾 +15%
    auto& shieldSkill = data->AddSkill(15999);
    shieldSkill.Clear();
    shieldSkill.set_id(15999);
    shieldSkill.set_battle_model(1);
    shieldSkill.set_ability_kind(1);
    shieldSkill.set_caster_mask(1);
    shieldSkill.set_target_team(2);
    shieldSkill.set_max_targets(1);
    shieldSkill.set_pet_max_targets(1);
    shieldSkill.add_skill_type(1);
    shieldSkill.set_unlock_level(1);
    shieldSkill.set_max_rank(10);
    shieldSkill.add_effect(159990);
    auto& shieldBuff = data->AddBuff(159990);
    shieldBuff.Clear();
    shieldBuff.set_id(159990);
    shieldBuff.set_battle_op(static_cast<uint32_t>(BattleEffectOp::Shield));
    shieldBuff.set_duration_rounds(2);
    shieldBuff.set_max_layer(1);
    shieldBuff.set_refresh_policy(2);
    shieldBuff.set_effect_priority(20);
    shieldBuff.set_flat_value(1000.0);
    Player(kHero).add_skill_table_ids(15999);
    (*Player(kHero).mutable_skill_ranks())[15999] = 1;

    auto measureShield = [&](uint32_t affixId) -> uint64_t {
        Player(kHero).set_season_weekly_affix_id(affixId);
        Player(kEnemy).set_season_weekly_affix_id(affixId);
        TurnBattleEngine eng(data);
        EXPECT_TRUE(eng.Initialize(request));
        eng.SubmitAction(kHero, Command(BATTLE_ACTION_SKILL, kHero, 15999));
        eng.SubmitAction(kEnemy, Command(BATTLE_ACTION_DEFEND));
        eng.ResolveCurrentRound();
        return ShieldCapacity(eng.BuildStateSnapshot(), kHero, 159990);
    };
    const uint64_t normalShield = measureShield(seasonrules::kWeeklyAffixNone);
    const uint64_t overloadShield = measureShield(seasonrules::kWeeklyAffixShieldOverload);
    EXPECT_GT(normalShield, 0u);
    EXPECT_GT(overloadShield, normalShield) << "护盾过载周护盾量应提升 15%";
}

TEST_F(SeasonBattleTest, BossTrialWeeklyAffixRotationIsolationAndInvalidOverride) {
    // 1. 确定性 5 周轮换（UTC+8 周一 05:00 基准，零漂移）
    EXPECT_EQ(turnbattle::bossaffix::AffixIdForTimestamp(0ULL), turnbattle::bossaffix::kAffixNone);
    for (uint64_t w = 0; w < 6; ++w) {
        const uint64_t ts = turnbattle::bossaffix::kFirstMonday05Utc8Ms + w * turnbattle::bossaffix::kWeekMs + 12345ULL;
        EXPECT_EQ(turnbattle::bossaffix::AffixIdForTimestamp(ts), static_cast<uint32_t>((w % 5ULL) + 1ULL));
    }

    auto mem = std::make_shared<MemoryBattleDataProvider>();
    SetupBossTrialData(*mem, 101, turnbattle::kBossTrialKindBreakRejuv, /*difficulty=*/1, /*roundLimit=*/12, 10000, 4000);

    // 2. 真实首领试炼自动按 created_at_ms 冻结词缀并回显到 BattleStateS2C
    auto reqAuto = MakeBossTrialRequest(5901, 101, 1, 500);
    reqAuto.set_created_at_ms(turnbattle::bossaffix::kFirstMonday05Utc8Ms + 2ULL * turnbattle::bossaffix::kWeekMs + 1000ULL);
    TurnBattleEngine engAuto(mem);
    ASSERT_TRUE(engAuto.Initialize(reqAuto));
    EXPECT_EQ(engAuto.BossWeeklyAffixId(), turnbattle::bossaffix::kAffixWater);
    EXPECT_EQ(engAuto.BuildStateSnapshot().boss_weekly_affix_id(), turnbattle::bossaffix::kAffixWater);

    // 3. 五行幻境爬塔复用首领试炼副本时强制隔离（恒为 0）
    auto reqTower = MakeBossTrialRequest(5902, 101, 1, 500);
    reqTower.set_created_at_ms(reqAuto.created_at_ms());
    reqTower.mutable_players(0)->mutable_tower_context()->set_floor(1);
    reqTower.mutable_players(0)->mutable_tower_context()->set_run_id(77);
    reqTower.mutable_players(0)->mutable_tower_context()->set_realm_version(turnbattle::wuxing::kRealmV2Version);
    reqTower.mutable_players(0)->mutable_tower_context()->set_node_kind(turnbattle::wuxing::kRealmNodeNormal);
    TurnBattleEngine engTower(mem);
    ASSERT_TRUE(engTower.Initialize(reqTower));
    EXPECT_EQ(engTower.BossWeeklyAffixId(), turnbattle::bossaffix::kAffixNone);
    EXPECT_EQ(engTower.BuildStateSnapshot().boss_weekly_affix_id(), 0u);

    // 4. 非法覆盖 ID (> 5) 建房 fail-closed 拒绝
    auto reqBad = MakeBossTrialRequest(5903, 101, 1, 500);
    reqBad.set_boss_weekly_affix_id(6u);
    TurnBattleEngine engBad(mem);
    EXPECT_FALSE(engBad.Initialize(reqBad));

    // 5. 非首领试炼（护卫救援 109）强制隔离（恒为 0）
    SetupBossTrialData(*mem, 109, turnbattle::kBossTrialKindGuardianRescue, /*difficulty=*/1, /*roundLimit=*/8, 10000, 1000);
    auto reqRescue = MakeBossTrialRequest(5904, 109, 1, 500);
    reqRescue.set_created_at_ms(reqAuto.created_at_ms());
    TurnBattleEngine engRescue(mem);
    ASSERT_TRUE(engRescue.Initialize(reqRescue));
    EXPECT_EQ(engRescue.BossWeeklyAffixId(), turnbattle::bossaffix::kAffixNone);
}

TEST_F(SeasonBattleTest, BossTrialWeeklyAffixMetalWoodAndWaterEffects) {
    auto mem = std::make_shared<MemoryBattleDataProvider>();
    SetupBossTrialData(*mem, 103, turnbattle::kBossTrialKindBreakStance, /*difficulty=*/1, /*roundLimit=*/12, 10000, 4000);

    // 驱散技能（8951）与蓄力爆发技能（8952 -> PrepareCast 89520 -> Damage 89521）
    auto& dispelSkill = mem->AddSkill(8951);
    dispelSkill.Clear();
    dispelSkill.set_id(8951);
    dispelSkill.set_battle_model(1);
    dispelSkill.set_caster_mask(1);
    dispelSkill.set_ability_kind(1);
    dispelSkill.set_unlock_level(1);
    dispelSkill.set_max_rank(10);
    dispelSkill.set_target_team(1);
    dispelSkill.set_max_targets(1);
    dispelSkill.add_skill_type(turnbattle::kSkillTypeBitGeneral);
    dispelSkill.set_mana_percent(0.10);
    dispelSkill.add_effect(89510);
    auto& dispelBuff = mem->AddBuff(89510);
    dispelBuff.Clear();
    dispelBuff.set_id(89510);
    dispelBuff.set_battle_op(static_cast<uint32_t>(BattleEffectOp::DispelBuff));
    dispelBuff.set_effect_count(1);

    auto& chargeSkill = mem->AddSkill(8952);
    chargeSkill.Clear();
    chargeSkill.set_id(8952);
    chargeSkill.set_battle_model(1);
    chargeSkill.set_caster_mask(1);
    chargeSkill.set_ability_kind(1);
    chargeSkill.set_unlock_level(1);
    chargeSkill.set_max_rank(10);
    chargeSkill.set_target_team(1);
    chargeSkill.set_max_targets(1);
    chargeSkill.set_damage_type(combatdamage::kMagicDamage);
    chargeSkill.set_attack_multiplier(1.5);
    chargeSkill.add_skill_type(turnbattle::kSkillTypeBitGeneral);
    chargeSkill.set_mana_percent(0.20);
    chargeSkill.add_effect(89520);
    mem->SetSkillDamage(8952, 300);
    auto& prepareBuff = mem->AddBuff(89520);
    prepareBuff.Clear();
    prepareBuff.set_id(89520);
    prepareBuff.set_battle_op(static_cast<uint32_t>(BattleEffectOp::PrepareCast));
    prepareBuff.set_duration(2);
    prepareBuff.add_sub_buff(89521);
    auto& chargeDmg = mem->AddBuff(89521);
    chargeDmg.Clear();
    chargeDmg.set_id(89521);
    chargeDmg.set_battle_op(static_cast<uint32_t>(BattleEffectOp::Damage));
    chargeDmg.set_value_basis(2);
    chargeDmg.set_ratio(1.5);

    auto makeReq = [&](uint64_t bid, uint32_t affixId) {
        auto req = MakeBossTrialRequest(bid, 103, 1, 1000);
        req.set_boss_weekly_affix_id(affixId);
        auto* p = req.mutable_players(0);
        p->mutable_base_attributes()->set_mana(500);
        p->set_max_mana(1000);
        p->mutable_base_attributes()->set_critchance(0);
        p->add_skill_table_ids(8951);
        p->add_skill_table_ids(8952);
        (*p->mutable_skill_ranks())[8951] = 1;
        (*p->mutable_skill_ranks())[8952] = 1;
        return req;
    };

    // 1. 金周（1）：敌方全体开局获 8% 金甲护盾（10000 * 8% = 800）
    {
        TurnBattleEngine eng(mem);
        ASSERT_TRUE(eng.Initialize(makeReq(5911, turnbattle::bossaffix::kAffixMetal)));
        uint64_t bossId = 0;
        for (const auto snapshot = eng.BuildStateSnapshot(); const auto& a : snapshot.actors()) {
            if (a.actor_type() == BATTLE_ACTOR_TYPE_MONSTER && a.is_boss()) bossId = a.actor_id();
        }
        ASSERT_NE(bossId, 0u);
        EXPECT_EQ(eng.TournamentEarthShieldOf(bossId), 800u) << "金周首领开局应有 8% 金甲护盾";
    }

    // 2. 木周（2）：驱散护势触发 12% 回蓝（120）与机制播报，且 R2 末首领若缺血会触发 4% 生机反哺回血
    {
        TurnBattleEngine eng(mem);
        ASSERT_TRUE(eng.Initialize(makeReq(5912, turnbattle::bossaffix::kAffixWood)));
        uint64_t bossId = 0, guardId = 0;
        for (const auto snapshot = eng.BuildStateSnapshot(); const auto& a : snapshot.actors()) {
            if (a.actor_type() == BATTLE_ACTOR_TYPE_MONSTER) {
                if (a.is_boss()) bossId = a.actor_id();
                else guardId = a.actor_id();
            }
        }
        // R1 先打首领一下让首领缺血，同时护势卫立起物防阵
        eng.SubmitAction(30001, Command(BATTLE_ACTION_ATTACK, bossId));
        const auto r1 = eng.ResolveCurrentRound();
        EXPECT_EQ(r1.state().boss_stance_type(), turnbattle::kBossStancePhysical);
        // R2 驱散护势卫：扣蓝 100（10%）后木周返还 120（12%），净增 +20 -> 520；同时 R2 末首领回 4% 血（400）
        eng.SubmitAction(30001, Command(BATTLE_ACTION_SKILL, guardId, 8951));
        const auto r2 = eng.ResolveCurrentRound();
        uint64_t playerManaAfter = 0;
        for (const auto& a : r2.state().actors()) {
            if (a.actor_id() == 30001) playerManaAfter = a.attributes().mana();
        }
        EXPECT_EQ(playerManaAfter, 520u) << "木周驱散应立即返还 12% 最大法力";
        bool sawManaAffix = false, sawBossRegen = false;
        for (const auto& ev : r2.events()) {
            if (ev.event_type() == BATTLE_EVENT_BOSS_MECHANIC &&
                ev.mechanic_kind() == turnbattle::kBossMechanicWeeklyAffixTrigger) {
                if (ev.source_id() == 30001) sawManaAffix = true;
                if (ev.source_id() == bossId) sawBossRegen = true;
            }
        }
        EXPECT_TRUE(sawManaAffix);
        EXPECT_TRUE(sawBossRegen) << "木周 R2 末未受控首领应触发 4% 生机反哺";
    }

    // 3. 水周（3）：蓄力技耗蓝 -20%（200 -> 160）、兑现伤害 +20%，且偶数回合 R2 末首领额外 +1 层蓄势
    {
        auto runCharge = [&](uint64_t bid, uint32_t affixId, uint64_t& outManaSpent, uint64_t& outDamage,
                             uint32_t& outR2Momentum) {
            TurnBattleEngine eng(mem);
            ASSERT_TRUE(eng.Initialize(makeReq(bid, affixId)));
            uint64_t bossId = 0;
            for (const auto snapshot = eng.BuildStateSnapshot(); const auto& a : snapshot.actors()) {
                if (a.actor_type() == BATTLE_ACTOR_TYPE_MONSTER && a.is_boss()) bossId = a.actor_id();
            }
            eng.SubmitAction(30001, Command(BATTLE_ACTION_SKILL, bossId, 8952));
            const auto r1 = eng.ResolveCurrentRound();
            uint64_t manaAfterR1 = 0;
            for (const auto& a : r1.state().actors()) {
                if (a.actor_id() == 30001) manaAfterR1 = a.attributes().mana();
            }
            outManaSpent = 500u - manaAfterR1;
            const auto r2 = eng.ResolveCurrentRound();
            outDamage = 0;
            for (const auto& ev : r2.events()) {
                if (ev.event_type() == BATTLE_EVENT_DAMAGE && ev.source_id() == 30001 && ev.target_id() == bossId) {
                    outDamage += ev.value();
                }
            }
            outR2Momentum = r2.state().boss_momentum_stacks();
        };
        uint64_t baseMana = 0, waterMana = 0, baseDmg = 0, waterDmg = 0;
        uint32_t baseMom = 0, waterMom = 0;
        runCharge(5913, turnbattle::bossaffix::kAffixNone, baseMana, baseDmg, baseMom);
        runCharge(5914, turnbattle::bossaffix::kAffixWater, waterMana, waterDmg, waterMom);
        EXPECT_EQ(baseMana, 200u);
        EXPECT_EQ(waterMana, 160u) << "水周蓄力技耗蓝应减免 20%";
        EXPECT_GT(waterDmg, baseDmg) << "水周蓄力技兑现伤害应 +20%";
        EXPECT_GT(waterMom, baseMom) << "水周偶数回合 R2 末未受控首领应额外获得 +1 层蓄势";
    }
}

TEST_F(SeasonBattleTest, BossTrialWeeklyAffixFireAndEarthEffects) {
    auto mem = std::make_shared<MemoryBattleDataProvider>();
    SetupBossTrialData(*mem, 101, turnbattle::kBossTrialKindBreakRejuv, /*difficulty=*/1, /*roundLimit=*/12, 10000, 10000);

    // 1. 火周（4）：首领血量降到 55%（>50% 但 <=60%）即在 R1 末提前切二阶段，且灵宠直攻伤害 +18%
    {
        auto makeFireReq = [&](uint64_t bid, uint32_t affixId, uint64_t playerStrength) {
            auto req = MakeBossTrialRequest(bid, 101, 1, 1000);
            req.set_boss_weekly_affix_id(affixId);
            auto* p = req.mutable_players(0);
            p->mutable_base_attributes()->set_strength(playerStrength);
            p->mutable_base_attributes()->set_critchance(0);
            auto* pet = p->add_pets();
            pet->set_pet_id(7001);
            pet->set_level(50);
            pet->set_max_health(5000);
            pet->set_max_mana(500);
            pet->mutable_base_attributes()->set_health(5000);
            pet->mutable_base_attributes()->set_mana(500);
            pet->mutable_base_attributes()->set_strength(400);
            pet->mutable_base_attributes()->set_speed(900);
            return req;
        };
        auto runPetAndPhase = [&](uint64_t bid, uint32_t affixId, uint64_t& outPetDmg, uint32_t& outPhase) {
            TurnBattleEngine eng(mem);
            ASSERT_TRUE(eng.Initialize(makeFireReq(bid, affixId, 3800)));
            uint64_t bossId = 0, petActorId = 0;
            for (const auto snapshot = eng.BuildStateSnapshot(); const auto& a : snapshot.actors()) {
                if (a.actor_type() == BATTLE_ACTOR_TYPE_MONSTER && a.is_boss()) bossId = a.actor_id();
                if (a.actor_type() == BATTLE_ACTOR_TYPE_PET) petActorId = a.actor_id();
            }
            ASSERT_NE(bossId, 0u);
            ASSERT_NE(petActorId, 0u);
            eng.SubmitAction(30001, Command(BATTLE_ACTION_ATTACK, bossId));
            eng.SubmitActorAction(30001, petActorId, Command(BATTLE_ACTION_ATTACK, bossId));
            const auto r1 = eng.ResolveCurrentRound();
            outPetDmg = 0;
            for (const auto& ev : r1.events()) {
                if (ev.event_type() == BATTLE_EVENT_DAMAGE && ev.source_id() == petActorId && ev.target_id() == bossId) {
                    outPetDmg += ev.value();
                }
            }
            outPhase = r1.state().boss_phase();
        };
        uint64_t basePetDmg = 0, firePetDmg = 0;
        uint32_t basePhase = 0, firePhase = 0;
        runPetAndPhase(5921, turnbattle::bossaffix::kAffixNone, basePetDmg, basePhase);
        runPetAndPhase(5922, turnbattle::bossaffix::kAffixFire, firePetDmg, firePhase);
        EXPECT_GT(firePetDmg, basePetDmg) << "火周灵宠直攻伤害应提升 18%";
        // 确认测试刚好压在 50%..60% 区间时火周提前二阶段
        if (basePhase == 1u) {
            EXPECT_EQ(firePhase, 2u) << "火周首领气血 <=60% 应提前进入二阶段决战姿态";
        }
    }

    // 2. 土周（5）：化劲化解首领 R2 慢重劈后，全队立即获 8% 厚土护盾 + R3 全伤害 +12%
    {
        auto runEarth = [&](uint64_t bid, uint32_t affixId, uint64_t& outR2Shield, uint64_t& outR3Dmg) {
            auto req = MakeBossTrialRequest(bid, 101, 1, 1000);
            req.set_boss_weekly_affix_id(affixId);
            req.mutable_players(0)->mutable_base_attributes()->set_critchance(0);
            TurnBattleEngine eng(mem);
            ASSERT_TRUE(eng.Initialize(req));
            uint64_t bossId = 0;
            for (const auto snapshot = eng.BuildStateSnapshot(); const auto& a : snapshot.actors()) {
                if (a.actor_type() == BATTLE_ACTOR_TYPE_MONSTER && a.is_boss()) bossId = a.actor_id();
            }
            eng.SubmitAction(30001, Command(BATTLE_ACTION_DEFEND));
            (void)eng.ResolveCurrentRound(); // R1 预告 R2 慢重劈
            eng.SubmitAction(30001, Command(BATTLE_ACTION_DEFEND));
            (void)eng.ResolveCurrentRound(); // R2 化劲防御成功
            outR2Shield = eng.TournamentEarthShieldOf(30001);
            eng.SubmitAction(30001, Command(BATTLE_ACTION_ATTACK, bossId));
            const auto r3 = eng.ResolveCurrentRound();
            outR3Dmg = 0;
            for (const auto& ev : r3.events()) {
                if (ev.event_type() == BATTLE_EVENT_DAMAGE && ev.source_id() == 30001 && ev.target_id() == bossId) {
                    outR3Dmg += ev.value();
                }
            }
        };
        uint64_t baseShield = 0, earthShield = 0, baseR3Dmg = 0, earthR3Dmg = 0;
        runEarth(5923, turnbattle::bossaffix::kAffixNone, baseShield, baseR3Dmg);
        runEarth(5924, turnbattle::bossaffix::kAffixEarth, earthShield, earthR3Dmg);
        EXPECT_EQ(baseShield, 0u);
        EXPECT_GT(earthShield, 0u) << "土周化劲破绽应立刻赐予我方 8% 最大气血厚土护盾";
        EXPECT_GT(earthR3Dmg, baseR3Dmg) << "土周化劲后下一回合我方全伤害应额外 +12%";
    }
}

TEST_F(SeasonBattleTest, SkillSealResonancesAndSettlementContributions) {
    // 1. 破阵锐印(101) × 破阵裂锋(15001)：先用厚盾测出一次未击碎（不返蓝），再按直伤+10 盾厚精确由锐印击碎（返蓝 180）
    {
        auto& skill = AddModernSkill(seasonrules::kSkillPozhenLiefeng, 1, combatdamage::kPhysicalDamage, 1000.0);
        skill.set_mana_percent(0.06); // max_mana 10000 -> cost 600, 30% refund = 180
        auto reqThick = request;
        reqThick.mutable_players(0)->set_active_season_id(1);
        reqThick.mutable_players(0)->add_skill_table_ids(seasonrules::kSkillPozhenLiefeng);
        (*reqThick.mutable_players(0)->mutable_skill_ranks())[seasonrules::kSkillPozhenLiefeng] = 1;
        auto* seal = reqThick.mutable_players(0)->mutable_equipment_effects()->mutable_season_seal();
        seal->set_season_id(1);
        seal->set_seal_id(seasonrules::kSealPozhenRuiyin);
        seal->set_effect_id(1);
        seal->set_bonus_bps(1000);
        seal->set_per_round_limit(1);
        seal->set_resonance_skill_id(seasonrules::kSkillPozhenLiefeng);
        seal->set_resonance_kind(seasonrules::kResonanceSharpManaRefund);
        seal->set_resonance_param(30);

        auto& shieldRow = data->AddBuff(96002);
        shieldRow.Clear();
        shieldRow.set_id(96002);
        shieldRow.set_infinite_duration(1);
        shieldRow.set_battle_op(static_cast<uint32_t>(BattleEffectOp::Shield));
        shieldRow.set_effect_priority(20);
        auto* thickEntry = reqThick.mutable_players(1)->add_buffs();
        thickEntry->set_buff_id(96002);
        thickEntry->set_buff_table_id(96002);
        thickEntry->set_caster_id(kEnemy);
        thickEntry->set_layer(1);
        thickEntry->set_remaining_capacity(50000);
        thickEntry->set_snapshot_value(50000);
        thickEntry->set_tick_round(999);

        TurnBattleEngine noShatterEng(data);
        ASSERT_TRUE(noShatterEng.Initialize(reqThick));
        noShatterEng.SubmitAction(kHero, Command(BATTLE_ACTION_SKILL, kEnemy, seasonrules::kSkillPozhenLiefeng));
        noShatterEng.SubmitAction(kEnemy, Command(BATTLE_ACTION_DEFEND));
        const auto turnNoShatter = noShatterEng.ResolveCurrentRound();
        uint64_t directAbsorbed = 0;
        uint64_t sealStripped = 0;
        bool sawResonance = false;
        for (const auto& ev : turnNoShatter.events()) {
            if (ev.event_type() == BATTLE_EVENT_DAMAGE && ev.source_id() == kHero) {
                directAbsorbed = ev.absorbed();
            }
            if (ev.event_type() == BATTLE_EVENT_ARTIFACT && ev.season_seal_id() == seasonrules::kSealPozhenRuiyin) {
                if (ev.artifact_effect_id() == 1u) sealStripped = ev.value();
                if (ev.artifact_effect_id() == seasonrules::kResonanceEventSharpManaRefund) sawResonance = true;
            }
        }
        ASSERT_GT(directAbsorbed, 0u);
        ASSERT_GT(sealStripped, 0u);
        EXPECT_FALSE(sawResonance) << "未击碎护盾不应触发锐印返蓝共鸣";
        EXPECT_EQ(ActorOf(turnNoShatter.state(), kHero).attributes().mana(), 9400u);
        const auto noShatterSettle = noShatterEng.BuildSettlement(kHero);
        EXPECT_EQ(noShatterSettle.final_season_seal_id(), seasonrules::kSealPozhenRuiyin);
        EXPECT_EQ(noShatterSettle.season_seal_contribution_value(), sealStripped);
        EXPECT_EQ(noShatterSettle.season_seal_trigger_count(), 1u);
        EXPECT_EQ(noShatterSettle.season_seal_resonance_count(), 0u);

        // 精确设置盾厚 = 直伤吸收 + min(sealStripped, 10)，保证由锐印额外破盾击碎最后一层盾
        auto reqShatter = reqThick;
        const uint64_t exactCap = directAbsorbed + std::min<uint64_t>(sealStripped, 10u);
        reqShatter.mutable_players(1)->mutable_buffs(0)->set_remaining_capacity(exactCap);
        reqShatter.mutable_players(1)->mutable_buffs(0)->set_snapshot_value(exactCap);
        TurnBattleEngine shatterEng(data);
        ASSERT_TRUE(shatterEng.Initialize(reqShatter));
        shatterEng.SubmitAction(kHero, Command(BATTLE_ACTION_SKILL, kEnemy, seasonrules::kSkillPozhenLiefeng));
        shatterEng.SubmitAction(kEnemy, Command(BATTLE_ACTION_DEFEND));
        const auto turnShatter = shatterEng.ResolveCurrentRound();
        uint64_t refundEventVal = 0;
        for (const auto& ev : turnShatter.events()) {
            if (ev.event_type() == BATTLE_EVENT_ARTIFACT &&
                ev.season_seal_id() == seasonrules::kSealPozhenRuiyin &&
                ev.artifact_effect_id() == seasonrules::kResonanceEventSharpManaRefund) {
                refundEventVal = ev.value();
            }
        }
        EXPECT_EQ(refundEventVal, 180u) << "锐印击碎护盾应返还 30% 耗蓝(600 * 30% = 180)";
        EXPECT_EQ(ActorOf(turnShatter.state(), kHero).attributes().mana(), 9580u);
        const auto shatterSettle = shatterEng.BuildSettlement(kHero);
        EXPECT_EQ(shatterSettle.season_seal_trigger_count(), 1u);
        EXPECT_EQ(shatterSettle.season_seal_resonance_count(), 1u);
        EXPECT_EQ(shatterSettle.season_seal_contribution_value(), std::min<uint64_t>(sealStripped, 10u));
    }

    // 2. 破阵玄印(102) × 破阵灵雷(15002)：命中有盾目标触发破盾，减防持续回合 2 -> 3 + 共鸣事件 102
    {
        auto& magicSkill = AddModernSkill(seasonrules::kSkillPozhenLinglei, 1, combatdamage::kMagicDamage, 1000.0);
        magicSkill.set_mana_percent(0.06);
        magicSkill.add_effect(96021);
        auto& debuff = data->AddBuff(96021);
        debuff.Clear();
        debuff.set_id(96021);
        debuff.set_battle_op(static_cast<uint32_t>(BattleEffectOp::Modifier));
        debuff.set_modifier_stat(static_cast<uint32_t>(BattleModifier::Defense));
        debuff.set_ratio(-0.15);
        debuff.set_duration_rounds(2);

        auto reqMystic = request;
        reqMystic.mutable_players(0)->set_active_season_id(1);
        reqMystic.mutable_players(0)->add_skill_table_ids(seasonrules::kSkillPozhenLinglei);
        (*reqMystic.mutable_players(0)->mutable_skill_ranks())[seasonrules::kSkillPozhenLinglei] = 1;
        auto* seal = reqMystic.mutable_players(0)->mutable_equipment_effects()->mutable_season_seal();
        seal->set_season_id(1);
        seal->set_seal_id(seasonrules::kSealPozhenXuanyin);
        seal->set_effect_id(2);
        seal->set_bonus_bps(1000);
        seal->set_per_round_limit(1);
        seal->set_resonance_skill_id(seasonrules::kSkillPozhenLinglei);
        seal->set_resonance_kind(seasonrules::kResonanceBreakExtendDebuff);
        seal->set_resonance_param(1);
        auto* shieldEntry = reqMystic.mutable_players(1)->add_buffs();
        shieldEntry->set_buff_id(96002);
        shieldEntry->set_buff_table_id(96002);
        shieldEntry->set_caster_id(kEnemy);
        shieldEntry->set_layer(1);
        shieldEntry->set_remaining_capacity(50000);
        shieldEntry->set_snapshot_value(50000);
        shieldEntry->set_tick_round(999);

        TurnBattleEngine eng(data);
        ASSERT_TRUE(eng.Initialize(reqMystic));
        eng.SubmitAction(kHero, Command(BATTLE_ACTION_SKILL, kEnemy, seasonrules::kSkillPozhenLinglei));
        eng.SubmitAction(kEnemy, Command(BATTLE_ACTION_DEFEND));
        const auto turn = eng.ResolveCurrentRound();
        uint32_t debuffRemain = 0;
        for (const auto& b : ActorOf(turn.state(), kEnemy).buffs()) {
            if (b.buff_table_id() == 96021u) debuffRemain = b.remain_rounds();
        }
        bool sawExtendEvent = false;
        for (const auto& ev : turn.events()) {
            if (ev.event_type() == BATTLE_EVENT_ARTIFACT &&
                ev.season_seal_id() == seasonrules::kSealPozhenXuanyin &&
                ev.artifact_effect_id() == seasonrules::kResonanceEventMysticExtendDebuff &&
                ev.value() == 1u) {
                sawExtendEvent = true;
            }
        }
        EXPECT_EQ(debuffRemain, 3u) << "玄印破盾共鸣应使 15002 减防回合 2 -> 3";
        EXPECT_TRUE(sawExtendEvent);
        const auto settle = eng.BuildSettlement(kHero);
        EXPECT_EQ(settle.final_season_seal_id(), seasonrules::kSealPozhenXuanyin);
        EXPECT_GT(settle.season_seal_contribution_value(), 0u);
        EXPECT_EQ(settle.season_seal_resonance_count(), 1u);
    }

    // 3. 固阵守印(103) × 固阵灵障(15003)：R1 受直伤触发守印 -> R2 灵障护盾 +10%；R3 不再重复增盾
    {
        auto& shieldSkill = data->AddSkill(seasonrules::kSkillGuzhenLingzhang);
        shieldSkill.Clear();
        shieldSkill.set_id(seasonrules::kSkillGuzhenLingzhang);
        shieldSkill.set_battle_model(1);
        shieldSkill.set_ability_kind(1);
        shieldSkill.set_caster_mask(1);
        shieldSkill.set_target_team(2);
        shieldSkill.set_max_targets(1);
        shieldSkill.set_pet_max_targets(1);
        shieldSkill.add_skill_type(1);
        shieldSkill.set_season_id(1);
        shieldSkill.set_unlock_level(1);
        shieldSkill.set_max_rank(10);
        shieldSkill.add_effect(96030);
        auto& shieldBuff = data->AddBuff(96030);
        shieldBuff.Clear();
        shieldBuff.set_id(96030);
        shieldBuff.set_battle_op(static_cast<uint32_t>(BattleEffectOp::Shield));
        shieldBuff.set_duration_rounds(2);
        shieldBuff.set_max_layer(1);
        shieldBuff.set_refresh_policy(2);
        shieldBuff.set_effect_priority(20);
        shieldBuff.set_flat_value(1000.0);

        auto reqGuard = request;
        reqGuard.mutable_players(0)->set_active_season_id(1);
        reqGuard.mutable_players(0)->add_skill_table_ids(seasonrules::kSkillGuzhenLingzhang);
        (*reqGuard.mutable_players(0)->mutable_skill_ranks())[seasonrules::kSkillGuzhenLingzhang] = 1;
        auto* seal = reqGuard.mutable_players(0)->mutable_equipment_effects()->mutable_season_seal();
        seal->set_season_id(1);
        seal->set_seal_id(seasonrules::kSealGuzhenShouyin);
        seal->set_effect_id(6);
        seal->set_bonus_bps(1000);
        seal->set_cap_bps(300);
        seal->set_active_rounds(2);
        seal->set_battle_limit(1);
        seal->set_resonance_skill_id(seasonrules::kSkillGuzhenLingzhang);
        seal->set_resonance_kind(seasonrules::kResonanceGuardShieldBoost);
        seal->set_resonance_param(10);

        TurnBattleEngine eng(data);
        ASSERT_TRUE(eng.Initialize(reqGuard));
        // R1: 敌方普攻打主角触发固阵守印减伤
        eng.SubmitAction(kHero, Command(BATTLE_ACTION_DEFEND));
        eng.SubmitAction(kEnemy, Command(BATTLE_ACTION_ATTACK, kHero));
        const auto r1 = eng.ResolveCurrentRound();
        uint64_t r1Mitigated = 0;
        for (const auto& ev : r1.events()) {
            if (ev.event_type() == BATTLE_EVENT_ARTIFACT &&
                ev.season_seal_id() == seasonrules::kSealGuzhenShouyin &&
                ev.artifact_effect_id() == 6u) {
                r1Mitigated = ev.value();
            }
        }
        ASSERT_GT(r1Mitigated, 0u);

        // R2: 施放 15003 固阵灵障 -> 护盾量 1000 * 1.10 = 1100（额外 +100）
        eng.SubmitAction(kHero, Command(BATTLE_ACTION_SKILL, kHero, seasonrules::kSkillGuzhenLingzhang));
        eng.SubmitAction(kEnemy, Command(BATTLE_ACTION_DEFEND));
        const auto r2 = eng.ResolveCurrentRound();
        EXPECT_EQ(ShieldCapacity(r2.state(), kHero, 96030u), 1100u) << "固阵守印次轮释放固阵灵障护盾应 +10%";
        uint64_t boostEventVal = 0;
        for (const auto& ev : r2.events()) {
            if (ev.event_type() == BATTLE_EVENT_ARTIFACT &&
                ev.season_seal_id() == seasonrules::kSealGuzhenShouyin &&
                ev.artifact_effect_id() == seasonrules::kResonanceEventGuardShieldBoost) {
                boostEventVal = ev.value();
            }
        }
        EXPECT_EQ(boostEventVal, 100u);
        const auto settle = eng.BuildSettlement(kHero);
        EXPECT_EQ(settle.final_season_seal_id(), seasonrules::kSealGuzhenShouyin);
        EXPECT_EQ(settle.season_seal_contribution_value(), r1Mitigated + 100u);
        EXPECT_EQ(settle.season_seal_trigger_count(), 1u);
        EXPECT_EQ(settle.season_seal_resonance_count(), 1u);
    }

    // 4. 聚息援印(104) × 破阵蓄势(15004)：R1 防御回蓝 -> R2 破阵蓄势耗蓝减半(500 -> 250)，R3 恢复全价 500
    {
        auto& auraSkill = data->AddSkill(seasonrules::kSkillPozhenXushi);
        auraSkill.Clear();
        auraSkill.set_id(seasonrules::kSkillPozhenXushi);
        auraSkill.set_battle_model(1);
        auraSkill.set_ability_kind(1);
        auraSkill.set_caster_mask(1);
        auraSkill.set_target_team(2);
        auraSkill.set_max_targets(1);
        auraSkill.set_pet_max_targets(1);
        auraSkill.add_skill_type(1);
        auraSkill.set_season_id(1);
        auraSkill.set_unlock_level(1);
        auraSkill.set_max_rank(10);
        auraSkill.set_mana_percent(0.05); // max_mana 10000 -> full cost 500, half cost 250
        auraSkill.add_effect(96040);
        auto& auraBuff = data->AddBuff(96040);
        auraBuff.Clear();
        auraBuff.set_id(96040);
        auraBuff.set_battle_op(static_cast<uint32_t>(BattleEffectOp::Modifier));
        auraBuff.set_modifier_stat(static_cast<uint32_t>(BattleModifier::PhysicalAttack));
        auraBuff.set_ratio(0.15);
        auraBuff.set_duration_rounds(2);

        auto reqBreath = request;
        reqBreath.mutable_players(0)->set_active_season_id(1);
        reqBreath.mutable_players(0)->mutable_base_attributes()->set_mana(5000);
        reqBreath.mutable_players(0)->add_skill_table_ids(seasonrules::kSkillPozhenXushi);
        (*reqBreath.mutable_players(0)->mutable_skill_ranks())[seasonrules::kSkillPozhenXushi] = 1;
        auto* seal = reqBreath.mutable_players(0)->mutable_equipment_effects()->mutable_season_seal();
        seal->set_season_id(1);
        seal->set_seal_id(seasonrules::kSealJuxiYuanyin);
        seal->set_effect_id(7);
        seal->set_bonus_bps(400); // +400 mana
        seal->set_per_round_limit(1);
        seal->set_battle_limit(3);
        seal->set_resonance_skill_id(seasonrules::kSkillPozhenXushi);
        seal->set_resonance_kind(seasonrules::kResonanceDefendManaDiscount);
        seal->set_resonance_param(50);

        TurnBattleEngine eng(data);
        ASSERT_TRUE(eng.Initialize(reqBreath));
        // R1: 普通防御 -> 援印回蓝 400 (5000 -> 5400)
        eng.SubmitAction(kHero, Command(BATTLE_ACTION_DEFEND));
        eng.SubmitAction(kEnemy, Command(BATTLE_ACTION_DEFEND));
        const auto r1 = eng.ResolveCurrentRound();
        EXPECT_EQ(ActorOf(r1.state(), kHero).attributes().mana(), 5400u);

        // R2: 施放 15004 破阵蓄势 -> 耗蓝减半 250 (5400 -> 5150)，省蓝 250
        eng.SubmitAction(kHero, Command(BATTLE_ACTION_SKILL, kHero, seasonrules::kSkillPozhenXushi));
        eng.SubmitAction(kEnemy, Command(BATTLE_ACTION_DEFEND));
        const auto r2 = eng.ResolveCurrentRound();
        EXPECT_EQ(ActorOf(r2.state(), kHero).attributes().mana(), 5150u) << "聚息援印次轮释放破阵蓄势应耗蓝减半";
        uint64_t savedEventVal = 0;
        for (const auto& ev : r2.events()) {
            if (ev.event_type() == BATTLE_EVENT_ARTIFACT &&
                ev.season_seal_id() == seasonrules::kSealJuxiYuanyin &&
                ev.artifact_effect_id() == seasonrules::kResonanceEventBreathHalfMana) {
                savedEventVal = ev.value();
            }
        }
        EXPECT_EQ(savedEventVal, 250u);

        // R3: 未防御再放 15004 -> 恢复全价 500 (5150 -> 4650)
        eng.SubmitAction(kHero, Command(BATTLE_ACTION_SKILL, kHero, seasonrules::kSkillPozhenXushi));
        eng.SubmitAction(kEnemy, Command(BATTLE_ACTION_DEFEND));
        const auto r3 = eng.ResolveCurrentRound();
        EXPECT_EQ(ActorOf(r3.state(), kHero).attributes().mana(), 4650u);

        const auto settle = eng.BuildSettlement(kHero);
        EXPECT_EQ(settle.final_season_seal_id(), seasonrules::kSealJuxiYuanyin);
        EXPECT_EQ(settle.season_seal_contribution_value(), 650u); // 400 回蓝 + 250 省蓝
        EXPECT_EQ(settle.season_seal_trigger_count(), 1u);
        EXPECT_EQ(settle.season_seal_resonance_count(), 1u);
    }
}

TEST_F(SeasonBattleTest, DataDrivenResonancePrimitivesR5ToR8AndEffect4And5AndRollback) {
    // 1. 拒绝禁用的控命(3)/控抗(8)赛季印以及超硬帽共鸣参数
    {
        auto reqBad3 = request;
        auto* s3 = reqBad3.mutable_players(0)->mutable_equipment_effects()->mutable_season_seal();
        s3->set_season_id(2); s3->set_seal_id(299); s3->set_effect_id(3);
        s3->set_bonus_bps(500); s3->set_per_round_limit(1); s3->set_battle_limit(1);
        TurnBattleEngine badEng3(data);
        EXPECT_FALSE(badEng3.Initialize(reqBad3)) << "SeasonSeal must forbid control-hit effect_id=3";

        auto reqBad8 = request;
        auto* s8 = reqBad8.mutable_players(0)->mutable_equipment_effects()->mutable_season_seal();
        s8->set_season_id(2); s8->set_seal_id(298); s8->set_effect_id(8);
        s8->set_bonus_bps(500); s8->set_per_round_limit(1); s8->set_battle_limit(1);
        TurnBattleEngine badEng8(data);
        EXPECT_FALSE(badEng8.Initialize(reqBad8)) << "SeasonSeal must forbid control-resist effect_id=8";

        auto reqBadRes = request;
        auto* sr = reqBadRes.mutable_players(0)->mutable_equipment_effects()->mutable_season_seal();
        sr->set_season_id(2); sr->set_seal_id(204); sr->set_effect_id(4);
        sr->set_bonus_bps(1200); sr->set_per_round_limit(1); sr->set_health_threshold_bps(5000);
        sr->set_resonance_skill_id(15104); sr->set_resonance_kind(5); sr->set_resonance_param(36); // > 35 cap
        TurnBattleEngine badResEng(data);
        EXPECT_FALSE(badResEng.Initialize(reqBadRes)) << "Resonance param exceeding hard cap must fail-closed";
    }

    // 2. effect_id=4(急救增疗) + R5(105 急救返蓝 30%)：S2 玄脉息印(204) × 玄脉归元(15104)
    {
        auto& healSkill = data->AddSkill(15104);
        healSkill.Clear();
        healSkill.set_id(15104);
        healSkill.set_battle_model(1);
        healSkill.set_ability_kind(1);
        healSkill.set_caster_mask(1);
        healSkill.set_target_team(2);
        healSkill.set_max_targets(1);
        healSkill.set_pet_max_targets(1);
        healSkill.add_skill_type(1);
        healSkill.set_season_id(2);
        healSkill.set_unlock_level(1);
        healSkill.set_max_rank(10);
        healSkill.set_mana_percent(0.06); // cost 600, 30% refund = 180
        healSkill.add_effect(96140);
        auto& healBuff = data->AddBuff(96140);
        healBuff.Clear();
        healBuff.set_id(96140);
        healBuff.set_battle_op(static_cast<uint32_t>(BattleEffectOp::Heal));
        healBuff.set_flat_value(1000.0);

        auto reqHeal = request;
        reqHeal.mutable_players(0)->set_active_season_id(2);
        reqHeal.mutable_players(0)->mutable_base_attributes()->set_health(4000); // 40% <= 50% threshold
        reqHeal.mutable_players(0)->mutable_base_attributes()->set_mana(5000);
        reqHeal.mutable_players(0)->add_skill_table_ids(15104);
        (*reqHeal.mutable_players(0)->mutable_skill_ranks())[15104] = 1;
        auto* seal = reqHeal.mutable_players(0)->mutable_equipment_effects()->mutable_season_seal();
        seal->set_season_id(2);
        seal->set_seal_id(204);
        seal->set_effect_id(4);
        seal->set_bonus_bps(1200);
        seal->set_per_round_limit(1);
        seal->set_health_threshold_bps(5000);
        seal->set_resonance_skill_id(15104);
        seal->set_resonance_kind(seasonrules::kResonanceEmergencyHealRefund);
        seal->set_resonance_param(30);

        TurnBattleEngine eng(data);
        ASSERT_TRUE(eng.Initialize(reqHeal));
        eng.SubmitAction(kHero, Command(BATTLE_ACTION_SKILL, kHero, 15104));
        eng.SubmitAction(kEnemy, Command(BATTLE_ACTION_DEFEND));
        const auto turn = eng.ResolveCurrentRound();
        EXPECT_EQ(ActorOf(turn.state(), kHero).attributes().health(), 5120u) << "1000 * 1.12 = 1120 heal";
        EXPECT_EQ(ActorOf(turn.state(), kHero).attributes().mana(), 4580u) << "5000 - 600 + 180 = 4580 mana";
        uint64_t r5Val = 0;
        for (const auto& ev : turn.events()) {
            if (ev.event_type() == BATTLE_EVENT_ARTIFACT && ev.season_seal_id() == 204u &&
                ev.artifact_effect_id() == seasonrules::kResonanceEventEmergencyHealRefund) {
                r5Val = ev.value();
            }
        }
        EXPECT_EQ(r5Val, 180u);
        const auto settle = eng.BuildSettlement(kHero);
        EXPECT_EQ(settle.season_seal_contribution_value(), 120u);
        EXPECT_EQ(settle.season_seal_trigger_count(), 1u);
        EXPECT_EQ(settle.season_seal_resonance_count(), 1u);

        // Emergency rollback: resonance_kind = 0 keeps base effect_id=4 heal boost, disables mana refund
        reqHeal.mutable_players(0)->mutable_equipment_effects()->mutable_season_seal()->set_resonance_kind(0);
        TurnBattleEngine rbEng(data);
        ASSERT_TRUE(rbEng.Initialize(reqHeal));
        rbEng.SubmitAction(kHero, Command(BATTLE_ACTION_SKILL, kHero, 15104));
        rbEng.SubmitAction(kEnemy, Command(BATTLE_ACTION_DEFEND));
        const auto rbTurn = rbEng.ResolveCurrentRound();
        EXPECT_EQ(ActorOf(rbTurn.state(), kHero).attributes().health(), 5120u);
        EXPECT_EQ(ActorOf(rbTurn.state(), kHero).attributes().mana(), 4400u);
        EXPECT_EQ(rbEng.BuildSettlement(kHero).season_seal_resonance_count(), 0u);
    }

    // 3. effect_id=5(首盾增容) + R6(106 首盾回蓝 250 bps)：S2 玄脉护印(203) × 玄脉灵幕(15103)
    {
        auto& shSkill = data->AddSkill(15103);
        shSkill.Clear();
        shSkill.set_id(15103);
        shSkill.set_battle_model(1);
        shSkill.set_ability_kind(1);
        shSkill.set_caster_mask(1);
        shSkill.set_target_team(2);
        shSkill.set_max_targets(1);
        shSkill.set_pet_max_targets(1);
        shSkill.add_skill_type(1);
        shSkill.set_season_id(2);
        shSkill.set_unlock_level(1);
        shSkill.set_max_rank(10);
        shSkill.set_mana_percent(0.06); // cost 600
        shSkill.add_effect(96130);
        auto& shBuff = data->AddBuff(96130);
        shBuff.Clear();
        shBuff.set_id(96130);
        shBuff.set_battle_op(static_cast<uint32_t>(BattleEffectOp::Shield));
        shBuff.set_duration_rounds(2);
        shBuff.set_max_layer(1);
        shBuff.set_refresh_policy(2);
        shBuff.set_effect_priority(20);
        shBuff.set_flat_value(1000.0);

        auto reqSh = request;
        reqSh.mutable_players(0)->set_active_season_id(2);
        reqSh.mutable_players(0)->mutable_base_attributes()->set_mana(5000);
        reqSh.mutable_players(0)->add_skill_table_ids(15103);
        (*reqSh.mutable_players(0)->mutable_skill_ranks())[15103] = 1;
        auto* seal = reqSh.mutable_players(0)->mutable_equipment_effects()->mutable_season_seal();
        seal->set_season_id(2);
        seal->set_seal_id(203);
        seal->set_effect_id(5);
        seal->set_bonus_bps(1200);
        seal->set_per_round_limit(1);
        seal->set_resonance_skill_id(15103);
        seal->set_resonance_kind(seasonrules::kResonanceFirstShieldMana);
        seal->set_resonance_param(250); // 2.5% of 10000 = 250 mana

        TurnBattleEngine eng(data);
        ASSERT_TRUE(eng.Initialize(reqSh));
        eng.SubmitAction(kHero, Command(BATTLE_ACTION_SKILL, kHero, 15103));
        eng.SubmitAction(kEnemy, Command(BATTLE_ACTION_DEFEND));
        const auto turn = eng.ResolveCurrentRound();
        EXPECT_EQ(ShieldCapacity(turn.state(), kHero, 96130u), 1120u) << "1000 * 1.12 = 1120 shield";
        EXPECT_EQ(ActorOf(turn.state(), kHero).attributes().mana(), 4650u) << "5000 - 600 + 250 = 4650 mana";
        uint64_t r6Val = 0;
        for (const auto& ev : turn.events()) {
            if (ev.event_type() == BATTLE_EVENT_ARTIFACT && ev.season_seal_id() == 203u &&
                ev.artifact_effect_id() == seasonrules::kResonanceEventFirstShieldMana) {
                r6Val = ev.value();
            }
        }
        EXPECT_EQ(r6Val, 250u);
        const auto settle = eng.BuildSettlement(kHero);
        EXPECT_EQ(settle.season_seal_contribution_value(), 120u);
        EXPECT_EQ(settle.season_seal_trigger_count(), 1u);
        EXPECT_EQ(settle.season_seal_resonance_count(), 1u);
    }

    // 4. R7(107 守印次轮增疗 12%)：S5 静水守印(503) × 碧波净尘(15403)
    {
        auto& s5Heal = data->AddSkill(15403);
        s5Heal.Clear();
        s5Heal.set_id(15403);
        s5Heal.set_battle_model(1);
        s5Heal.set_ability_kind(1);
        s5Heal.set_caster_mask(1);
        s5Heal.set_target_team(2);
        s5Heal.set_max_targets(1);
        s5Heal.set_pet_max_targets(1);
        s5Heal.add_skill_type(1);
        s5Heal.set_season_id(5);
        s5Heal.set_unlock_level(1);
        s5Heal.set_max_rank(10);
        s5Heal.add_effect(96140);

        auto reqR7 = request;
        reqR7.mutable_players(0)->set_active_season_id(5);
        reqR7.mutable_players(0)->mutable_base_attributes()->set_health(5000);
        reqR7.mutable_players(0)->add_skill_table_ids(15403);
        (*reqR7.mutable_players(0)->mutable_skill_ranks())[15403] = 1;
        auto* seal = reqR7.mutable_players(0)->mutable_equipment_effects()->mutable_season_seal();
        seal->set_season_id(5);
        seal->set_seal_id(503);
        seal->set_effect_id(6);
        seal->set_bonus_bps(1000);
        seal->set_cap_bps(300);
        seal->set_active_rounds(2);
        seal->set_battle_limit(1);
        seal->set_resonance_skill_id(15403);
        seal->set_resonance_kind(seasonrules::kResonanceGuardHealBoost);
        seal->set_resonance_param(12);

        TurnBattleEngine eng(data);
        ASSERT_TRUE(eng.Initialize(reqR7));
        eng.SubmitAction(kHero, Command(BATTLE_ACTION_DEFEND));
        eng.SubmitAction(kEnemy, Command(BATTLE_ACTION_ATTACK, kHero));
        const auto r1 = eng.ResolveCurrentRound();
        const uint64_t hpAfterR1 = ActorOf(r1.state(), kHero).attributes().health();
        ASSERT_LT(hpAfterR1, 5000u);

        eng.SubmitAction(kHero, Command(BATTLE_ACTION_SKILL, kHero, 15403));
        eng.SubmitAction(kEnemy, Command(BATTLE_ACTION_DEFEND));
        const auto r2 = eng.ResolveCurrentRound();
        EXPECT_EQ(ActorOf(r2.state(), kHero).attributes().health(), hpAfterR1 + 1120u)
            << "Guard next-round heal resonance should boost 1000 -> 1120";
        uint64_t r7Val = 0;
        for (const auto& ev : r2.events()) {
            if (ev.event_type() == BATTLE_EVENT_ARTIFACT && ev.season_seal_id() == 503u &&
                ev.artifact_effect_id() == seasonrules::kResonanceEventGuardHealBoost) {
                r7Val = ev.value();
            }
        }
        EXPECT_EQ(r7Val, 120u);
        EXPECT_EQ(eng.BuildSettlement(kHero).season_seal_resonance_count(), 1u);
    }

    // 5. R8(108 聚息次轮增盾 10%)：S4 灵木息印(404) × 苍木灵盖(15304)
    {
        auto& s4Sh = data->AddSkill(15304);
        s4Sh.Clear();
        s4Sh.set_id(15304);
        s4Sh.set_battle_model(1);
        s4Sh.set_ability_kind(1);
        s4Sh.set_caster_mask(1);
        s4Sh.set_target_team(2);
        s4Sh.set_max_targets(1);
        s4Sh.set_pet_max_targets(1);
        s4Sh.add_skill_type(1);
        s4Sh.set_season_id(4);
        s4Sh.set_unlock_level(1);
        s4Sh.set_max_rank(10);
        s4Sh.add_effect(96130);

        auto reqR8 = request;
        reqR8.mutable_players(0)->set_active_season_id(4);
        reqR8.mutable_players(0)->mutable_base_attributes()->set_mana(5000);
        reqR8.mutable_players(0)->add_skill_table_ids(15304);
        (*reqR8.mutable_players(0)->mutable_skill_ranks())[15304] = 1;
        auto* seal = reqR8.mutable_players(0)->mutable_equipment_effects()->mutable_season_seal();
        seal->set_season_id(4);
        seal->set_seal_id(404);
        seal->set_effect_id(7);
        seal->set_bonus_bps(400);
        seal->set_per_round_limit(1);
        seal->set_battle_limit(3);
        seal->set_resonance_skill_id(15304);
        seal->set_resonance_kind(seasonrules::kResonanceDefendShieldBoost);
        seal->set_resonance_param(10);

        TurnBattleEngine eng(data);
        ASSERT_TRUE(eng.Initialize(reqR8));
        eng.SubmitAction(kHero, Command(BATTLE_ACTION_DEFEND));
        eng.SubmitAction(kEnemy, Command(BATTLE_ACTION_DEFEND));
        const auto r1 = eng.ResolveCurrentRound();
        EXPECT_EQ(ActorOf(r1.state(), kHero).attributes().mana(), 5400u);

        eng.SubmitAction(kHero, Command(BATTLE_ACTION_SKILL, kHero, 15304));
        eng.SubmitAction(kEnemy, Command(BATTLE_ACTION_DEFEND));
        const auto r2 = eng.ResolveCurrentRound();
        EXPECT_EQ(ShieldCapacity(r2.state(), kHero, 96130u), 1100u)
            << "Defend next-round shield resonance should boost 1000 -> 1100";
        uint64_t r8Val = 0;
        for (const auto& ev : r2.events()) {
            if (ev.event_type() == BATTLE_EVENT_ARTIFACT && ev.season_seal_id() == 404u &&
                ev.artifact_effect_id() == seasonrules::kResonanceEventDefendShieldBoost) {
                r8Val = ev.value();
            }
        }
        EXPECT_EQ(r8Val, 100u);
        const auto settle = eng.BuildSettlement(kHero);
        EXPECT_EQ(settle.season_seal_contribution_value(), 500u); // 400 mana + 100 extra shield
        EXPECT_EQ(settle.season_seal_resonance_count(), 1u);
    }
}

TEST_F(SeasonBattleTest, WuxingRealmV2BoonsResonanceRecursionGuardAndSettlementEcho) {
    auto mem = std::make_shared<MemoryBattleDataProvider>();
    SetupBossTrialData(*mem, 101, turnbattle::kBossTrialKindBreakRejuv, /*difficulty=*/1, /*roundLimit=*/12, 5000, 200);
    // 挂一个耗蓝主动技能用于验证 621 润脉免耗（每回合首招 0 蓝）
    auto& skill = mem->AddSkill(98001);
    skill.Clear();
    skill.set_id(98001);
    skill.set_battle_model(1);
    skill.set_caster_mask(1);
    skill.set_ability_kind(1);
    skill.set_unlock_level(1);
    skill.set_max_rank(10);
    skill.set_target_team(1);
    skill.set_max_targets(1);
    skill.set_pet_max_targets(1);
    skill.add_skill_type(1);
    skill.set_damage_type(combatdamage::kMagicDamage);
    skill.set_mana_percent(0.20);
    skill.add_effect(980010);
    auto& skillBuff = mem->AddBuff(980010);
    skillBuff.Clear();
    skillBuff.set_id(980010);
    skillBuff.set_battle_op(static_cast<uint32_t>(BattleEffectOp::Damage));
    skillBuff.set_flat_value(400.0);
    mem->SetSkillDamage(98001, 400.0);

    auto req = MakeBossTrialRequest(6801, 101, 1, 200);
    auto* p = req.mutable_players(0);
    p->set_physical_attack(500);
    p->set_magic_attack(500);
    p->set_max_mana(1000);
    p->mutable_base_attributes()->set_mana(1000);
    p->add_skill_table_ids(98001);
    auto* tc = p->mutable_tower_context();
    tc->set_week_key(202648);
    tc->set_run_id(19);
    tc->set_floor(5);
    tc->set_realm_version(turnbattle::wuxing::kRealmV2Version);
    tc->set_node_kind(turnbattle::wuxing::kRealmNodeElite);
    tc->set_use_free_preset(true);
    tc->set_leyline_element(TOURNAMENT_LEYLINE_FIRE);
    // 3 火奇策（631 焚盾爆炎 + 632 孤注焚天 + 633 离火燃魂 -> 触发 3 火共鸣）+ 621 润脉免耗 + 643 坤元借力
    tc->add_active_sigil_ids(turnbattle::wuxing::kBoonFireShieldBlast);
    tc->add_active_sigil_ids(turnbattle::wuxing::kBoonFireLowHpFury);
    tc->add_active_sigil_ids(turnbattle::wuxing::kBoonFireRoundEndBurn);
    tc->add_active_sigil_ids(turnbattle::wuxing::kBoonWaterFreeFirstCast);
    tc->add_active_sigil_ids(turnbattle::wuxing::kBoonEarthShieldStrike);

    TurnBattleEngine engine(mem);
    ASSERT_TRUE(engine.Initialize(req));
    EXPECT_TRUE(engine.UsesFreePreset());
    // 643 坤元借力赋予 18% 最大气血护盾（20000 * 18% = 3600）
    EXPECT_EQ(engine.TournamentEarthShieldOf(30001), 3600u);

    const auto initState = engine.BuildStateSnapshot();
    ASSERT_TRUE(initState.has_tower_context());
    EXPECT_EQ(initState.tower_context().realm_version(), 2u);
    EXPECT_EQ(initState.tower_context().node_kind(), turnbattle::wuxing::kRealmNodeElite);
    EXPECT_EQ(initState.tower_context().active_resonance_element(), turnbattle::wuxing::kElementFire);

    uint64_t bossId = 0;
    for (const auto& a : initState.actors()) {
        if (a.team_index() == 1 && a.is_boss()) {
            bossId = a.actor_id();
            // 5 层精英气血倍率：82 + 4*10 + 16 = 138%（5000 -> 6900）
            EXPECT_EQ(a.max_health(), 6900u);
        }
    }
    ASSERT_NE(bossId, 0u);

    // 第 1 回合施放耗蓝 200 的技能 98001：621 润脉免耗必须免除蓝耗，且回合末 633 离火燃魂触发灼伤
    ASSERT_EQ(engine.SubmitAction(30001, Command(BATTLE_ACTION_SKILL, bossId, 98001)), 0u);
    const auto r1 = engine.ResolveCurrentRound();
    uint64_t manaAfterR1 = 0;
    uint64_t bossHpAfterR1 = 0;
    for (const auto& a : r1.state().actors()) {
        if (a.actor_id() == 30001) manaAfterR1 = a.attributes().mana();
        if (a.actor_id() == bossId) bossHpAfterR1 = a.attributes().health();
    }
    EXPECT_EQ(manaAfterR1, 1000u) << "621 润脉免耗应使每回合首招法力消耗降至 0";
    EXPECT_LT(bossHpAfterR1, 6900u);

    // 校验结算回传携带 V2 realm_version / node_kind / use_free_preset
    engine.SetActorAuto(30001, true);
    for (int i = 0; i < 11 && engine.Outcome() == BATTLE_OUTCOME_ONGOING; ++i) {
        engine.ResolveCurrentRound();
    }
    const auto settle = engine.BuildSettlement(30001);
    ASSERT_TRUE(settle.has_tower_settlement());
    EXPECT_EQ(settle.tower_settlement().realm_version(), 2u);
    EXPECT_EQ(settle.tower_settlement().node_kind(), turnbattle::wuxing::kRealmNodeElite);
    EXPECT_TRUE(settle.tower_settlement().use_free_preset());
    EXPECT_TRUE(settle.use_free_preset());

    // 非法 V2 节点类型（如 4=奇遇非战斗节点）必须被 BattleEngine 拒绝建房
    auto badReq = req;
    badReq.mutable_players(0)->mutable_tower_context()->set_node_kind(turnbattle::wuxing::kRealmNodeEvent);
    TurnBattleEngine badEngine(mem);
    EXPECT_FALSE(badEngine.Initialize(badReq));
}

// ---- 配置化技能与旧技能同一套规则(2026-12-22 补):奇策 622 / 612、誓约禁控、有效贡献 ----

namespace {

constexpr uint64_t kTrialHero = 30001;  // MakeBossTrialRequest 的第一个玩家

void LearnSkills(BattlePlayerSnapshot& player, const std::vector<uint32_t>& skillIds) {
    for (const uint32_t skillId : skillIds) {
        player.add_skill_table_ids(skillId);
        (*player.mutable_skill_ranks())[skillId] = 1;
    }
}

// 单体控制技:封灵(不像冰冻那样挡伤害),持续 2 回合,带 Control 标签供免疫判定。
void AddSingleSealSkill(MemoryBattleDataProvider& data, uint32_t skillId, double chance) {
    AddGroupFreezeSkill(data, skillId, skillId * 10);
    data.AddSkill(skillId).set_max_targets(1);
    auto& seal = data.AddBuff(skillId * 10);
    seal.set_state_kind(1);
    seal.set_application_chance(chance);
    seal.set_duration_rounds(2);
    (*seal.mutable_tag())["Control"] = true;
}

// 单体技能,唯一效果是一条持续 5 回合的配置化 buff;返回这条 buff 供用例补字段。
BuffTable& AddLastingEffectSkill(MemoryBattleDataProvider& data, uint32_t skillId, BattleEffectOp op, uint32_t targetTeam) {
    AddPlainDamageSkill(data, skillId, 0);
    data.AddSkill(skillId).set_target_team(targetTeam);
    auto& buff = data.AddBuff(skillId * 10);
    buff.Clear();
    buff.set_id(skillId * 10);
    buff.set_battle_op(static_cast<uint32_t>(op));
    buff.set_duration_rounds(5);
    buff.set_effect_priority(20);
    return buff;
}

// 五行幻境 V2 单人局:第 5 关精英,主角先手。
CreateBattleRequest MakeRealmRequest(const std::vector<uint32_t>& boonIds, const std::vector<uint32_t>& skillIds) {
    auto req = MakeBossTrialRequest(6811, 101, /*playerCount=*/1, /*playerSpeed=*/2000);
    LearnSkills(*req.mutable_players(0), skillIds);
    auto* tower = req.mutable_players(0)->mutable_tower_context();
    tower->set_week_key(202648);
    tower->set_run_id(19);
    tower->set_floor(5);
    tower->set_realm_version(turnbattle::wuxing::kRealmV2Version);
    tower->set_node_kind(turnbattle::wuxing::kRealmNodeElite);
    for (const uint32_t boonId : boonIds) tower->add_active_sigil_ids(boonId);
    return req;
}

// 只带 boonId 一枚奇策(0 = 不带)。
CreateBattleRequest MakeRealmRequest(uint32_t boonId, const std::vector<uint32_t>& skillIds) {
    return MakeRealmRequest(boonId == 0u ? std::vector<uint32_t>{} : std::vector<uint32_t>{boonId}, skillIds);
}

uint64_t BossActorOf(const BattleStateS2C& state) {
    for (const auto& actor : state.actors()) {
        if (actor.team_index() == 1 && actor.is_boss()) return actor.actor_id();
    }
    ADD_FAILURE() << "Missing boss";
    return 0;
}

uint64_t SkillDamageOn(const TurnResultS2C& turn, uint64_t targetId, uint32_t skillId) {
    for (const auto& ev : turn.events()) {
        if (ev.event_type() == BATTLE_EVENT_DAMAGE && ev.target_id() == targetId && ev.skill_table_id() == skillId) return ev.value();
    }
    return 0;
}

double DamageRatio(uint64_t boosted, uint64_t plain) {
    return static_cast<double>(boosted) / static_cast<double>(plain);
}

bool BuffLanded(const TurnResultS2C& turn, uint32_t buffId) {
    return std::any_of(turn.events().begin(), turn.events().end(), [buffId](const auto& ev) {
        return ev.event_type() == BATTLE_EVENT_BUFF_ADD && ev.buff_table_id() == buffId;
    });
}

// 幻境里的普通一关:一个首领加一个护卫,只会普攻,没有蓄力、破绽这些会改伤害的首领机制。
std::shared_ptr<MemoryBattleDataProvider> MakePlainRealmData() {
    auto data = std::make_shared<MemoryBattleDataProvider>();
    SetupBossTrialData(*data, 101, turnbattle::kBossTrialKindNone, /*difficulty=*/0, /*roundLimit=*/12,
                       /*bossHp=*/500000, /*guardHp=*/500000);
    return data;
}

uint64_t GuardActorOf(const BattleStateS2C& state) {
    for (const auto& actor : state.actors()) {
        if (actor.team_index() == 1 && !actor.is_boss()) return actor.actor_id();
    }
    ADD_FAILURE() << "Missing guard";
    return 0;
}

// sourceId 打到 targetId 身上、但不属于任何技能的伤害。
std::vector<uint64_t> ProcDamage(const TurnResultS2C& turn, uint64_t sourceId, uint64_t targetId) {
    std::vector<uint64_t> values;
    for (const auto& ev : turn.events()) {
        if (ev.event_type() == BATTLE_EVENT_DAMAGE && ev.source_id() == sourceId && ev.target_id() == targetId &&
            ev.skill_table_id() == 0u) {
            values.push_back(ev.value());
        }
    }
    return values;
}

// 主角整局不普攻时,这些就是奇策派生的真伤。
std::vector<uint64_t> HeroProcDamageOn(const TurnResultS2C& turn, uint64_t targetId) {
    return ProcDamage(turn, kTrialHero, targetId);
}

// 旧式单体物理技(battle_model = 0),基础伤害 500;classId 非 0 时是职业技能。
void AddPlainStrikeSkill(MemoryBattleDataProvider& data, uint32_t skillId, uint32_t classId) {
    auto& skill = data.AddSkill(skillId);
    skill.Clear();
    skill.set_id(skillId);
    skill.add_skill_type(turnbattle::kSkillTypeBitGeneral);
    skill.set_damage_type(combatdamage::kPhysicalDamage);
    skill.set_attack_multiplier(1.0);
    if (classId == 0u) {
        skill.add_targeting_mode(1);
    } else {
        skill.set_class_id(classId);
        skill.set_target_team(1);
        skill.set_max_targets(1);
        skill.set_unlock_level(1);
        skill.set_max_rank(10);
    }
    data.SetSkillDamage(skillId, 500);
}

constexpr uint32_t kPlainStrike = 8981;
constexpr uint32_t kClassStrike = 8982;
constexpr uint32_t kClassStrikeClassId = 2;

// 双方都没有配置化状态、装备和宝宝培养的锦标赛单挑:kHero 会一个旧式技能、一个职业技能。
void SetupPlainTournamentDuel(MemoryBattleDataProvider& data, CreateBattleRequest& request) {
    AddPlainStrikeSkill(data, kPlainStrike, 0);
    AddPlainStrikeSkill(data, kClassStrike, kClassStrikeClassId);
    data.AddDungeon(5).set_round_limit(20);
    request.set_battle_config_id(5);
    request.set_match_mode(turnbattle::kMatchModeSeasonTournament);
    request.mutable_tournament_context()->set_match_id(88001);
    request.mutable_players(0)->set_class_id(kClassStrikeClassId);
    LearnSkills(*request.mutable_players(0), {kPlainStrike, kClassStrike});
}

// skillId = 0 表示普攻。
BattleAction Strike(uint64_t targetId, uint32_t skillId) {
    return Command(skillId == 0u ? BATTLE_ACTION_ATTACK : BATTLE_ACTION_SKILL, targetId, skillId);
}

} // namespace

// 622 寒渊延控:控制命中多持续 1 回合;被抵抗或目标免疫时改挂易伤,下一回合打它伤害 +18%。
TEST_F(SeasonBattleTest, RealmBoonExtendControlCoversConfiguredControlSkills) {
    constexpr uint32_t kSeal = 8953;
    constexpr uint32_t kWard = 8954;
    constexpr uint32_t kDamage = 8961;
    constexpr uint32_t kBoon = turnbattle::wuxing::kBoonWaterExtendControl;
    auto mem = std::make_shared<MemoryBattleDataProvider>();
    SetupBossTrialData(*mem, 101, turnbattle::kBossTrialKindBreakRejuv, /*difficulty=*/1, /*roundLimit=*/12, /*bossHp=*/500000);
    AddSingleSealSkill(*mem, kSeal, /*chance=*/0.5);
    AddPlainDamageSkill(*mem, kDamage, 0);
    auto& ward = AddLastingEffectSkill(*mem, kWard, BattleEffectOp::Modifier, /*targetTeam=*/1);

    struct Probe {
        uint32_t sealRemainRounds = 0;  // 施放控制那回合结束时的剩余回合,0 = 没挂上
        uint64_t nextRoundDamage = 0;
    };
    const auto run = [&](uint32_t boonId, uint64_t seed) {
        auto req = MakeRealmRequest(boonId, {kWard, kSeal, kDamage});
        req.set_seed(seed);
        TurnBattleEngine engine(mem);
        EXPECT_TRUE(engine.Initialize(req));
        const uint64_t bossId = BossActorOf(engine.BuildStateSnapshot());
        Probe probe;
        for (const uint32_t skillId : {kWard, kSeal, kDamage}) {
            engine.SubmitAction(kTrialHero, Command(BATTLE_ACTION_SKILL, bossId, skillId));
            const auto turn = engine.ResolveCurrentRound();
            if (skillId == kSeal) {
                for (const auto& buff : ActorOf(turn.state(), bossId).buffs()) {
                    if (buff.buff_table_id() == kSeal * 10) probe.sealRemainRounds = buff.remain_rounds();
                }
            }
            if (skillId == kDamage) probe.nextRoundDamage = SkillDamageOn(turn, bossId, kDamage);
        }
        return probe;
    };

    bool sawLanded = false;
    bool sawResisted = false;
    for (uint64_t seed = 1; seed <= 20; ++seed) {
        const auto plain = run(0, seed);
        const auto boosted = run(kBoon, seed);
        ASSERT_GT(plain.nextRoundDamage, 0u);
        if (plain.sealRemainRounds > 0u) {
            sawLanded = true;
            EXPECT_EQ(boosted.sealRemainRounds, plain.sealRemainRounds + 1u) << "seed " << seed;
        } else {
            sawResisted = true;
            EXPECT_EQ(boosted.sealRemainRounds, 0u) << "seed " << seed;
            EXPECT_NEAR(DamageRatio(boosted.nextRoundDamage, plain.nextRoundDamage), 1.18, 0.01) << "seed " << seed;
        }
    }
    EXPECT_TRUE(sawLanded);
    EXPECT_TRUE(sawResisted);

    // 目标带免疫 Control 的 buff:不掷骰,控制挂不上,同样改挂易伤。
    (*ward.mutable_immune_tag())["Control"] = true;
    const auto plainImmune = run(0, 1);
    const auto boostedImmune = run(kBoon, 1);
    EXPECT_EQ(plainImmune.sealRemainRounds, 0u);
    EXPECT_EQ(boostedImmune.sealRemainRounds, 0u);
    ASSERT_GT(plainImmune.nextRoundDamage, 0u);
    EXPECT_NEAR(DamageRatio(boostedImmune.nextRoundDamage, plainImmune.nextRoundDamage), 1.18, 0.01);
}

// 612 生机反哺:技能给的护盾也算「获得护盾」,下 1 次攻击直伤 +20%,只生效一次。
TEST_F(SeasonBattleTest, RealmBoonHealEmpowerCoversConfiguredShieldSkills) {
    constexpr uint32_t kShield = 8955;
    constexpr uint32_t kDamage = 8961;
    auto mem = std::make_shared<MemoryBattleDataProvider>();
    SetupBossTrialData(*mem, 101, turnbattle::kBossTrialKindBreakRejuv, /*difficulty=*/1, /*roundLimit=*/12, /*bossHp=*/500000);
    AddPlainDamageSkill(*mem, kDamage, 0);
    AddLastingEffectSkill(*mem, kShield, BattleEffectOp::Shield, /*targetTeam=*/2).set_flat_value(100000.0);

    const auto run = [&](uint32_t boonId) {
        TurnBattleEngine engine(mem);
        EXPECT_TRUE(engine.Initialize(MakeRealmRequest(boonId, {kShield, kDamage})));
        const uint64_t bossId = BossActorOf(engine.BuildStateSnapshot());
        engine.SubmitAction(kTrialHero, Command(BATTLE_ACTION_SKILL, kTrialHero, kShield));
        const auto shielded = engine.ResolveCurrentRound();
        EXPECT_GT(ShieldCapacity(shielded.state(), kTrialHero, kShield * 10), 0u);
        std::vector<uint64_t> damage;
        for (int attack = 0; attack < 2; ++attack) {
            engine.SubmitAction(kTrialHero, Command(BATTLE_ACTION_SKILL, bossId, kDamage));
            damage.push_back(SkillDamageOn(engine.ResolveCurrentRound(), bossId, kDamage));
        }
        return damage;
    };
    const auto plain = run(0);
    const auto boosted = run(turnbattle::wuxing::kBoonWoodHealEmpower);
    ASSERT_GT(plain[0], 0u);
    EXPECT_NEAR(DamageRatio(boosted[0], plain[0]), 1.20, 0.01);
    EXPECT_EQ(boosted[1], plain[1]) << "the bonus is spent on the first attack after the shield";
}

// 誓约「禁控硬破」禁用己方一切控制:由子效果或被动带出的控制不经过选技能,施加时也要拦下。
TEST_F(SeasonBattleTest, BanControlVowBlocksControlCarriedByChildEffect) {
    constexpr uint32_t kSeal = 8953;
    constexpr uint32_t kCarrier = 8956;
    auto mem = std::make_shared<MemoryBattleDataProvider>();
    SetupBossTrialData(*mem, 101, turnbattle::kBossTrialKindBreakRejuv, /*difficulty=*/1, /*roundLimit=*/12, /*bossHp=*/500000);
    AddSingleSealSkill(*mem, kSeal, /*chance=*/0.8);
    AddLastingEffectSkill(*mem, kCarrier, BattleEffectOp::Modifier, /*targetTeam=*/1).add_sub_buff(kSeal * 10);

    const auto landedCount = [&](uint32_t vowMask) {
        uint32_t landed = 0;
        for (uint64_t seed = 1; seed <= 10; ++seed) {
            auto req = MakeBossTrialRequest(6813, 101, /*playerCount=*/1, /*playerSpeed=*/2000);
            req.set_seed(seed);
            req.mutable_trial_context()->set_journal_entry_id(401);
            req.mutable_trial_context()->set_trial_rule_version(1);
            req.mutable_trial_context()->set_challenge_vow_mask(vowMask);
            LearnSkills(*req.mutable_players(0), {kCarrier});
            TurnBattleEngine engine(mem);
            EXPECT_TRUE(engine.Initialize(req));
            engine.SubmitAction(kTrialHero, Command(BATTLE_ACTION_SKILL, BossActorOf(engine.BuildStateSnapshot()), kCarrier));
            const auto turn = engine.ResolveCurrentRound();
            EXPECT_TRUE(BuffLanded(turn, kCarrier * 10)) << "the carrier effect itself is not a control";
            if (BuffLanded(turn, kSeal * 10)) ++landed;
        }
        return landed;
    };
    EXPECT_GT(landedCount(trialjournal::kVowNone), 0u);
    EXPECT_EQ(landedCount(trialjournal::kVowBanControl), 0u);
}

// 有效贡献 = 有效伤害、治疗、护盾吸收、控制、驱散任一项(core-gameplay-loop.md);PVP 负平局的保底奖励按它判。
TEST_F(SeasonBattleTest, LandedControlAndAbsorbedShieldCountAsEffectiveContribution) {
    constexpr uint32_t kSeal = 8953;
    constexpr uint32_t kShield = 8955;
    AddSingleSealSkill(*data, kSeal, /*chance=*/0.6);
    AddLastingEffectSkill(*data, kShield, BattleEffectOp::Shield, /*targetTeam=*/2).set_flat_value(100000.0);
    LearnSkills(Player(kHero), {kSeal, kShield});

    // 整局只放控制:挂上才算,被抵抗不算。
    bool sawLanded = false;
    bool sawResisted = false;
    for (uint64_t seed = 1; seed <= 20; ++seed) {
        request.set_seed(seed);
        TurnBattleEngine engine(data);
        ASSERT_TRUE(engine.Initialize(request));
        engine.SubmitAction(kHero, Command(BATTLE_ACTION_SKILL, kEnemy, kSeal));
        engine.SubmitAction(kEnemy, Command(BATTLE_ACTION_DEFEND));
        const bool landed = BuffLanded(engine.ResolveCurrentRound(), kSeal * 10);
        (landed ? sawLanded : sawResisted) = true;
        EXPECT_EQ(engine.BuildSettlement(kHero).effective_combat_contribution(), landed) << "seed " << seed;
    }
    EXPECT_TRUE(sawLanded);
    EXPECT_TRUE(sawResisted);

    // 整局只给护盾:真正挡下伤害才算,光挂着不算。
    TurnBattleEngine engine(data);
    ASSERT_TRUE(engine.Initialize(request));
    engine.SubmitAction(kHero, Command(BATTLE_ACTION_SKILL, kHero, kShield));
    engine.SubmitAction(kEnemy, Command(BATTLE_ACTION_DEFEND));
    engine.ResolveCurrentRound();
    EXPECT_FALSE(engine.BuildSettlement(kHero).effective_combat_contribution());
    engine.SubmitAction(kHero, Command(BATTLE_ACTION_DEFEND));
    engine.SubmitAction(kEnemy, Command(BATTLE_ACTION_ATTACK, kHero));
    engine.ResolveCurrentRound();
    EXPECT_TRUE(engine.BuildSettlement(kHero).effective_combat_contribution());
}

// 旧技能同一口径:只挂上增益减益不算;控住敌人、持续伤害和持续恢复真跳出数值才算。
TEST_F(SeasonBattleTest, LegacyBuffsCountAsContributionOnlyWhenTheyTakeEffect) {
    constexpr uint32_t kSlow = 8971;
    constexpr uint32_t kStun = 8972;
    constexpr uint32_t kBurn = 8973;
    constexpr uint32_t kRegen = 8974;
    // 旧式技能:没有伤害,唯一效果是一条同号的旧式 buff,持续 2 回合、每回合跳一次。
    const auto addLegacySkill = [&](uint32_t id, uint32_t buffType) -> BuffTable& {
        auto& skill = data->AddSkill(id);
        skill.Clear();
        skill.set_id(id);
        skill.add_skill_type(turnbattle::kSkillTypeBitGeneral);
        skill.add_targeting_mode(1);
        skill.add_effect(id);
        Player(kHero).add_skill_table_ids(id);
        auto& buff = data->AddBuff(id);
        buff.Clear();
        buff.set_id(id);
        buff.set_buff_type(buffType);
        buff.set_duration(12.0);
        buff.set_interval(6.0);
        return buff;
    };
    addLegacySkill(kSlow, turnbattle::kBuffTypeMovementSpeedBoost);
    addLegacySkill(kStun, turnbattle::kBuffTypeStun);
    auto& burn = addLegacySkill(kBurn, turnbattle::kBuffTypeBurn);
    addLegacySkill(kRegen, turnbattle::kBuffTypeHealthRegeneration);
    Player(kHero).mutable_base_attributes()->set_health(5000);

    const auto contributed = [&](uint32_t skillId, uint64_t targetId) {
        TurnBattleEngine engine(data);
        EXPECT_TRUE(engine.Initialize(request));
        engine.SubmitAction(kHero, Command(BATTLE_ACTION_SKILL, targetId, skillId));
        engine.SubmitAction(kEnemy, Command(BATTLE_ACTION_DEFEND));
        EXPECT_TRUE(BuffLanded(engine.ResolveCurrentRound(), skillId)) << "skill " << skillId;
        return engine.BuildSettlement(kHero).effective_combat_contribution();
    };
    EXPECT_FALSE(contributed(kSlow, kEnemy));
    EXPECT_TRUE(contributed(kStun, kEnemy));

    EXPECT_FALSE(contributed(kBurn, kEnemy)) << "no periodic damage configured yet";
    burn.add_interval_effect(10.0);
    EXPECT_TRUE(contributed(kBurn, kEnemy));

    EXPECT_FALSE(contributed(kRegen, kHero)) << "no regeneration configured yet";
    data->SetBuffRegen(kRegen, 25.0);
    EXPECT_TRUE(contributed(kRegen, kHero));

    // 跳出来的伤害全被开局护盾接住,也算。
    request.set_match_mode(turnbattle::kMatchModeSeasonTournament);
    request.mutable_tournament_context()->set_match_id(88001);
    request.mutable_tournament_context()->set_leyline_element(TOURNAMENT_LEYLINE_EARTH);
    EXPECT_TRUE(contributed(kBurn, kEnemy));
}

// 普攻、旧式技能、职业技能与配置化技能走同一套落血:先过护盾再扣气血,打在护盾上也算有效贡献。
TEST_F(SeasonBattleTest, PlainStrikesSpendOpeningShieldBeforeHealth) {
    SetupPlainTournamentDuel(*data, request);
    struct Hit {
        uint64_t value = 0;
        uint64_t absorbed = 0;
        bool killed = false;
        bool contributed = false;
    };
    for (const uint32_t skillId : {0u, kPlainStrike, kClassStrike}) {
        SCOPED_TRACE(skillId);
        const auto strike = [&](TournamentLeylineElement leyline, uint64_t enemyHealth) {
            request.mutable_tournament_context()->set_leyline_element(leyline);
            Player(kEnemy).set_max_health(enemyHealth);
            Player(kEnemy).mutable_base_attributes()->set_health(enemyHealth);
            TurnBattleEngine engine(data);
            EXPECT_TRUE(engine.Initialize(request));
            engine.SubmitAction(kHero, Strike(kEnemy, skillId));
            engine.SubmitAction(kEnemy, Command(BATTLE_ACTION_DEFEND));
            const auto turn = engine.ResolveCurrentRound();
            Hit hit;
            for (const auto& ev : turn.events()) {
                if (ev.event_type() != BATTLE_EVENT_DAMAGE || ev.target_id() != kEnemy) continue;
                EXPECT_EQ(ev.skill_table_id(), skillId);
                hit.value += ev.value();
                hit.absorbed += ev.absorbed();
            }
            hit.killed = engine.Outcome() == BATTLE_OUTCOME_SIDE_A_WIN;
            hit.contributed = engine.BuildSettlement(kHero).effective_combat_contribution();
            return hit;
        };
        const auto plain = strike(TOURNAMENT_LEYLINE_UNSPECIFIED, 10000);
        ASSERT_GT(plain.value, 54u);
        ASSERT_LT(plain.value, 800u);
        EXPECT_EQ(plain.absorbed, 0u);

        // 土厚灵脉给 8% 最大气血的开局护盾(800),整下接住;灵脉本身还让伤害 -5%。
        const auto shielded = strike(TOURNAMENT_LEYLINE_EARTH, 10000);
        EXPECT_EQ(shielded.value, 0u);
        EXPECT_NEAR(DamageRatio(shielded.absorbed, plain.value), 0.95, 0.01);
        EXPECT_TRUE(shielded.contributed);

        // 50 点气血加 4 点护盾挡不住这一下。先把伤害截到 50 再吸盾的话,会剩 4 点气血活下来。
        EXPECT_TRUE(strike(TOURNAMENT_LEYLINE_EARTH, 50).killed);
    }
}

// 战意渐盛:起算回合起所有直接伤害每层 +10%,普攻、旧式技能、职业技能不例外(ranked-play-v2-overhaul.md 2.2)。
TEST_F(SeasonBattleTest, EscalationBoostsPlainStrikes) {
    SetupPlainTournamentDuel(*data, request);
    constexpr uint32_t kFirstStackRound = 13;  // 20 回合上限 - 7
    for (const uint32_t skillId : {0u, kPlainStrike, kClassStrike}) {
        SCOPED_TRACE(skillId);
        const auto damageInRound = [&](uint32_t strikeRound) {
            TurnBattleEngine engine(data);
            EXPECT_TRUE(engine.Initialize(request));
            EXPECT_EQ(engine.EscalationStartRound(), kFirstStackRound);
            for (uint32_t round = 1; round < strikeRound; ++round) {
                engine.SubmitAction(kHero, Command(BATTLE_ACTION_DEFEND));
                engine.SubmitAction(kEnemy, Command(BATTLE_ACTION_DEFEND));
                engine.ResolveCurrentRound();
            }
            engine.SubmitAction(kHero, Strike(kEnemy, skillId));
            engine.SubmitAction(kEnemy, Command(BATTLE_ACTION_DEFEND));
            return SkillDamageOn(engine.ResolveCurrentRound(), kEnemy, skillId);
        };
        const uint64_t before = damageInRound(kFirstStackRound - 1);
        ASSERT_GT(before, 0u);
        EXPECT_NEAR(DamageRatio(damageInRound(kFirstStackRound), before), 1.10, 0.01);
    }
}

// 641 镇岳倍反:装备反震率弹回去的那一下也翻倍,不只是它自带的反震。
TEST_F(SeasonBattleTest, RealmBoonDoubleReflectCoversEquipmentReflect) {
    const auto mem = MakePlainRealmData();
    for (const uint32_t boonId : {0u, turnbattle::wuxing::kBoonEarthDoubleReflect}) {
        SCOPED_TRACE(boonId);
        auto req = MakeRealmRequest(boonId, {});
        req.mutable_players(0)->mutable_combat()->set_reflect_rate(100);
        TurnBattleEngine engine(mem);
        ASSERT_TRUE(engine.Initialize(req));
        uint32_t reflected = 0;
        for (int round = 0; round < 3; ++round) {
            engine.SubmitAction(kTrialHero, Command(BATTLE_ACTION_DEFEND));
            const auto turn = engine.ResolveCurrentRound();
            uint64_t hit = 0;
            for (const auto& ev : turn.events()) {
                if (ev.event_type() != BATTLE_EVENT_DAMAGE) continue;
                if (ev.target_id() == kTrialHero) hit = ev.value();
                if (ev.source_id() != kTrialHero ||
                    ev.damage_origin() != static_cast<uint32_t>(turnbattle::BattleDamageOrigin::Reflect)) {
                    continue;
                }
                ++reflected;
                EXPECT_EQ(ev.value(), (hit + 1) / 2 * (boonId == 0u ? 1u : 2u));  // 反震 = 实扣的 50%,向上取整
            }
        }
        EXPECT_GT(reflected, 0u);
    }
}

// 601 破盾返元 / 631 焚盾爆炎:打碎任意一面护盾就算破盾,爆炎按这面护盾的上限算;法力护盾不是护盾。
TEST_F(SeasonBattleTest, RealmBoonShieldBreakJudgesEachShieldByItsCapacity) {
    constexpr uint32_t kDamage = 8961;
    constexpr uint32_t kFirstShield = 8955;
    constexpr uint32_t kSecondShield = 8957;
    constexpr uint32_t kWard = 8954;
    const auto mem = MakePlainRealmData();
    AddPlainDamageSkill(*mem, kDamage, 0);
    auto& firstShield = AddLastingEffectSkill(*mem, kFirstShield, BattleEffectOp::Shield, /*targetTeam=*/1);
    AddLastingEffectSkill(*mem, kSecondShield, BattleEffectOp::Shield, /*targetTeam=*/1).set_flat_value(100000.0);

    const auto cast = [&](uint32_t boonId, const std::vector<uint32_t>& skillIds) {
        TurnBattleEngine engine(mem);
        EXPECT_TRUE(engine.Initialize(MakeRealmRequest(boonId, {kFirstShield, kSecondShield, kDamage})));
        const uint64_t bossId = BossActorOf(engine.BuildStateSnapshot());
        std::vector<TurnResultS2C> turns;
        for (const uint32_t skillId : skillIds) {
            engine.SubmitAction(kTrialHero, Command(BATTLE_ACTION_SKILL, bossId, skillId));
            turns.push_back(engine.ResolveCurrentRound());
        }
        return turns;
    };
    const auto bare = cast(0, {kDamage});
    const uint64_t bossId = BossActorOf(bare[0].state());
    const uint64_t guardId = GuardActorOf(bare[0].state());
    const uint64_t hit = SkillDamageOn(bare[0], bossId, kDamage);
    ASSERT_GT(hit, 100u);

    // 首领身上两面护盾:第一面要打两下才碎,第二面打不完。
    firstShield.set_flat_value(static_cast<double>(hit + hit / 2));
    const std::vector<uint32_t> sequence = {kFirstShield, kSecondShield, kDamage, kDamage, kDamage};
    constexpr size_t kBreakTurn = 3;
    const auto blastTurns = cast(turnbattle::wuxing::kBoonFireShieldBlast, sequence);
    const uint64_t capacity = ShieldCapacity(blastTurns[0].state(), bossId, kFirstShield * 10);
    ASSERT_GT(capacity, hit);
    ASSERT_LT(capacity, hit * 2);
    for (size_t turn = 2; turn < sequence.size(); ++turn) {
        SCOPED_TRACE(turn);
        const std::vector<uint64_t> expected = turn == kBreakTurn
            ? std::vector<uint64_t>{std::min(turnbattle::wuxing::kBoonShieldShatterDamageCap, capacity * 30 / 100)}
            : std::vector<uint64_t>{};
        EXPECT_EQ(HeroProcDamageOn(blastTurns[turn], bossId), expected);
        EXPECT_EQ(HeroProcDamageOn(blastTurns[turn], guardId), expected);
    }
    EXPECT_GT(ShieldCapacity(blastTurns[kBreakTurn].state(), bossId, kSecondShield * 10), 0u);

    const auto refundTurns = cast(turnbattle::wuxing::kBoonMetalBreakRefund, sequence);
    for (size_t turn = 2; turn < sequence.size(); ++turn) {
        SCOPED_TRACE(turn);
        EXPECT_EQ(HeroProcDamageOn(refundTurns[turn], bossId).size(), turn == kBreakTurn ? 1u : 0u);
        EXPECT_TRUE(HeroProcDamageOn(refundTurns[turn], guardId).empty());
    }
    // 每次施法耗 1% 法力(50);破盾那次先付 50,再返 50% 最大法力,补满。
    EXPECT_EQ(ActorOf(refundTurns[kBreakTurn - 1].state(), kTrialHero).attributes().mana(), 4850u);
    EXPECT_EQ(ActorOf(refundTurns[kBreakTurn].state(), kTrialHero).attributes().mana(), 5000u);

    // 己方的护盾被怪物打碎同样引爆;法力护盾挡下伤害不算破盾。
    const auto blastsWhileGuardedBy = [&](BattleEffectOp op) {
        auto& ward = AddLastingEffectSkill(*mem, kWard, op, /*targetTeam=*/2);
        if (op == BattleEffectOp::Shield) {
            ward.set_flat_value(10.0);
        } else {
            ward.set_ratio(0.5);
        }
        TurnBattleEngine engine(mem);
        EXPECT_TRUE(engine.Initialize(MakeRealmRequest(turnbattle::wuxing::kBoonFireShieldBlast, {kWard})));
        engine.SubmitAction(kTrialHero, Command(BATTLE_ACTION_SKILL, kTrialHero, kWard));
        std::vector<uint64_t> blasts;
        uint64_t absorbed = 0;
        for (int round = 0; round < 3; ++round) {
            const auto turn = engine.ResolveCurrentRound();
            for (const auto value : HeroProcDamageOn(turn, guardId)) blasts.push_back(value);
            for (const auto& ev : turn.events()) {
                if (ev.event_type() == BATTLE_EVENT_DAMAGE && ev.target_id() == kTrialHero) absorbed += ev.absorbed();
            }
            engine.SubmitAction(kTrialHero, Command(BATTLE_ACTION_DEFEND));
        }
        EXPECT_GT(absorbed, 0u);
        return blasts;
    };
    EXPECT_EQ(blastsWhileGuardedBy(BattleEffectOp::Shield), std::vector<uint64_t>{3});
    EXPECT_TRUE(blastsWhileGuardedBy(BattleEffectOp::ManaShield).empty());
}

// 灵障首领的灵障也是护盾:打碎它同样触发 601。
TEST_F(SeasonBattleTest, RealmBoonShieldBreakCoversBossBarrier) {
    auto mem = std::make_shared<MemoryBattleDataProvider>();
    SetupBossTrialData(*mem, 105, turnbattle::kBossTrialKindBarrier, /*difficulty=*/1, /*roundLimit=*/12, 5000, 4000);
    const auto manaAfterShatter = [&](uint32_t boonId) {
        auto req = MakeRealmRequest(boonId, {});
        req.set_battle_config_id(105);
        auto* hero = req.mutable_players(0);
        hero->set_physical_attack(5000);
        hero->mutable_base_attributes()->set_mana(1000);
        TurnBattleEngine engine(mem);
        EXPECT_TRUE(engine.Initialize(req));
        const uint64_t bossId = BossActorOf(engine.BuildStateSnapshot());
        // 第 1 回合护卫给首领套上灵障,第 2 回合一下打碎。
        engine.SubmitAction(kTrialHero, Command(BATTLE_ACTION_DEFEND));
        engine.ResolveCurrentRound();
        engine.SubmitAction(kTrialHero, Command(BATTLE_ACTION_ATTACK, bossId));
        const auto turn = engine.ResolveCurrentRound();
        EXPECT_TRUE(std::any_of(turn.events().begin(), turn.events().end(), [](const auto& ev) {
            return ev.event_type() == BATTLE_EVENT_BOSS_MECHANIC &&
                ev.mechanic_kind() == turnbattle::kBossMechanicStanceBreak;
        }));
        return ActorOf(turn.state(), kTrialHero).attributes().mana();
    };
    EXPECT_EQ(manaAfterShatter(turnbattle::wuxing::kBoonMetalBreakRefund), manaAfterShatter(0) + 2500u);
}

// 623 镜花水月按出手次数数:一次群攻打中几个目标都只算一次,第 3 次出手的每下命中都连发 55%。
TEST_F(SeasonBattleTest, RealmBoonSkillEchoCountsCastsInsteadOfHits) {
    constexpr uint32_t kVolley = 8961;
    const auto mem = MakePlainRealmData();
    AddPlainDamageSkill(*mem, kVolley, 0);
    mem->AddSkill(kVolley).set_max_targets(2);
    TurnBattleEngine engine(mem);
    ASSERT_TRUE(engine.Initialize(MakeRealmRequest(turnbattle::wuxing::kBoonWaterSkillEcho, {kVolley})));
    const auto initial = engine.BuildStateSnapshot();
    const uint64_t bossId = BossActorOf(initial);
    const uint64_t guardId = GuardActorOf(initial);
    for (int cast = 1; cast <= 3; ++cast) {
        SCOPED_TRACE(cast);
        engine.SubmitAction(kTrialHero, Command(BATTLE_ACTION_SKILL, bossId, kVolley));
        const auto turn = engine.ResolveCurrentRound();
        for (const uint64_t targetId : {bossId, guardId}) {
            const uint64_t hit = SkillDamageOn(turn, targetId, kVolley);
            ASSERT_GT(hit, 0u);
            EXPECT_EQ(HeroProcDamageOn(turn, targetId),
                      cast == 3 ? std::vector<uint64_t>{hit * 55 / 100} : std::vector<uint64_t>{});
        }
    }
}

// 3 水共鸣:主动技能冷却少 1 回合(最低 1 回合),不是每回合掉 2;技能给的法力也多 30%。
TEST_F(SeasonBattleTest, RealmWaterResonanceShortensCooldownByOneRoundAndBoostsManaRestore) {
    constexpr uint32_t kSkill = 8961;
    constexpr uint32_t kRestore = 8958;
    const auto mem = MakePlainRealmData();
    AddPlainDamageSkill(*mem, kSkill, 0);
    AddPlainStrikeSkill(*mem, kClassStrike, kClassStrikeClassId);
    AddLastingEffectSkill(*mem, kRestore, BattleEffectOp::RestoreMana, /*targetTeam=*/2).set_flat_value(1000.0);

    const auto makeRequest = [&](bool resonance) {
        auto req = MakeRealmRequest(0, {kSkill, kClassStrike, kRestore});
        auto* hero = req.mutable_players(0);
        hero->set_class_id(kClassStrikeClassId);
        hero->mutable_base_attributes()->set_mana(1000);
        if (resonance) {
            for (const uint32_t boonId : {621u, 622u, 623u}) hero->mutable_tower_context()->add_active_sigil_ids(boonId);
        }
        return req;
    };
    // 施放之后还有几个回合放不了。
    const auto lockedRounds = [&](bool resonance, uint32_t skillId) {
        TurnBattleEngine engine(mem);
        EXPECT_TRUE(engine.Initialize(makeRequest(resonance)));
        engine.SubmitAction(kTrialHero, Command(BATTLE_ACTION_SKILL, BossActorOf(engine.BuildStateSnapshot()), skillId));
        auto turn = engine.ResolveCurrentRound();
        uint32_t rounds = 0;
        for (; rounds < 8u; ++rounds) {
            const auto& cooldowns = ActorOf(turn.state(), kTrialHero).skill_cooldown_rounds();
            const auto it = cooldowns.find(skillId);
            if (it == cooldowns.end() || it->second == 0u) break;
            engine.SubmitAction(kTrialHero, Command(BATTLE_ACTION_DEFEND));
            turn = engine.ResolveCurrentRound();
        }
        return rounds;
    };
    for (const uint32_t cooldown : {1u, 2u, 3u, 4u}) {
        SCOPED_TRACE(cooldown);
        mem->AddSkill(kSkill).set_cooldown_rounds(cooldown);
        mem->AddSkill(kClassStrike).set_cooldown_rounds(cooldown);
        const uint32_t shortened = std::max(cooldown - 1u, 1u);
        // 配置化技能的冷却把施放那回合也算进去,职业技能从下一回合数起。
        EXPECT_EQ(lockedRounds(false, kSkill), cooldown - 1u);
        EXPECT_EQ(lockedRounds(true, kSkill), shortened - 1u);
        EXPECT_EQ(lockedRounds(false, kClassStrike), cooldown);
        EXPECT_EQ(lockedRounds(true, kClassStrike), shortened);
    }

    const auto restored = [&](bool resonance) -> uint64_t {
        TurnBattleEngine engine(mem);
        EXPECT_TRUE(engine.Initialize(makeRequest(resonance)));
        engine.SubmitAction(kTrialHero, Command(BATTLE_ACTION_SKILL, kTrialHero, kRestore));
        const auto turn = engine.ResolveCurrentRound();
        for (const auto& ev : turn.events()) {
            if (ev.event_type() == BATTLE_EVENT_MANA && ev.mana_delta() > 0) return ev.value();
        }
        return 0;
    };
    const uint64_t plain = restored(false);
    ASSERT_GT(plain, 0u);
    EXPECT_EQ(restored(true), plain * 130 / 100);
}

// 642 绝境磐石:首次跌破 35% 就给护盾,不管掉血来自持续伤害还是自己付出的气血。
TEST_F(SeasonBattleTest, RealmBoonClutchShieldTriggersOnAnyHealthLoss) {
    constexpr uint32_t kVenom = 8959;
    constexpr uint32_t kSacrifice = 8961;
    const auto mem = MakePlainRealmData();
    auto& venom = AddLastingEffectSkill(*mem, kVenom, BattleEffectOp::PeriodicDamage, /*targetTeam=*/2);
    venom.set_state_kind(7);
    venom.set_flat_value(14000.0);  // 20000 气血跳一次就只剩三成
    venom.set_tick_count(1);
    AddPlainDamageSkill(*mem, kSacrifice, 0);
    mem->AddSkill(kSacrifice).set_health_cost_mode(1);  // 付出全部气血,只留 1 点

    const auto shieldAfterVenomTick = [&](uint32_t boonId) -> uint64_t {
        TurnBattleEngine engine(mem);
        EXPECT_TRUE(engine.Initialize(MakeRealmRequest(boonId, {kVenom})));
        const uint64_t bossId = BossActorOf(engine.BuildStateSnapshot());
        engine.SubmitAction(kTrialHero, Command(BATTLE_ACTION_SKILL, kTrialHero, kVenom));
        for (int round = 0; round < 3; ++round) {
            const auto turn = engine.ResolveCurrentRound();
            for (const auto& ev : turn.events()) {
                if (ev.event_type() == BATTLE_EVENT_DAMAGE && ev.target_id() == kTrialHero &&
                    ev.damage_origin() == static_cast<uint32_t>(turnbattle::BattleDamageOrigin::Periodic)) {
                    return engine.TournamentEarthShieldOf(kTrialHero);
                }
            }
            engine.SubmitAction(kTrialHero, Command(BATTLE_ACTION_ATTACK, bossId));  // 防御会让毒伤减半
        }
        ADD_FAILURE() << "the poison never ticked";
        return 0;
    };
    EXPECT_EQ(shieldAfterVenomTick(0), 0u);
    EXPECT_EQ(shieldAfterVenomTick(turnbattle::wuxing::kBoonEarthClutchShield), 5000u);  // 25% 最大气血

    TurnBattleEngine engine(mem);
    ASSERT_TRUE(engine.Initialize(MakeRealmRequest(turnbattle::wuxing::kBoonEarthClutchShield, {kSacrifice})));
    engine.SubmitAction(kTrialHero,
                        Command(BATTLE_ACTION_SKILL, BossActorOf(engine.BuildStateSnapshot()), kSacrifice));
    const auto turn = engine.ResolveCurrentRound();
    EXPECT_FALSE(ActorOf(turn.state(), kTrialHero).is_dead());
    EXPECT_GT(engine.TournamentEarthShieldOf(kTrialHero), 0u);
}

// 场景进程与战斗进程不是同一版时宁可不开战:规则版本、轮次、关数、节点类型、奇策编号,任何一样对不上都拒绝建房。
TEST_F(SeasonBattleTest, RealmContextFromAnotherRuleVersionIsRejected) {
    const auto mem = MakePlainRealmData();
    const auto accepted = [&](const std::function<void(WuxingTowerBattleContext&)>& change) {
        auto req = MakeRealmRequest(turnbattle::wuxing::kBoonFireShieldBlast, {});
        change(*req.mutable_players(0)->mutable_tower_context());
        return TurnBattleEngine(mem).Initialize(req);
    };
    EXPECT_TRUE(accepted([](auto&) {}));
    for (const uint32_t version : {0u, 1u, turnbattle::wuxing::kRealmV2Version + 1u}) {
        EXPECT_FALSE(accepted([version](auto& tower) { tower.set_realm_version(version); })) << "version " << version;
    }
    EXPECT_FALSE(accepted([](auto& tower) { tower.set_run_id(0); }));
    EXPECT_FALSE(accepted([](auto& tower) { tower.set_floor(turnbattle::wuxing::kRealmV2MaxNodes + 1u); }));
    for (const uint32_t nodeKind : {turnbattle::wuxing::kRealmNodeNeedBranch, turnbattle::wuxing::kRealmNodeEvent,
                                    turnbattle::wuxing::kRealmNodeRest, 9u}) {
        EXPECT_FALSE(accepted([nodeKind](auto& tower) { tower.set_node_kind(nodeKind); })) << "node kind " << nodeKind;
    }
    for (const uint32_t boonId : {0u, 101u, 503u, 604u}) {  // 101、503 是删掉的旧版符印
        EXPECT_FALSE(accepted([boonId](auto& tower) { tower.add_active_sigil_ids(boonId); })) << "boon " << boonId;
    }
}

// 3 火共鸣:每次直伤溅 15% 给另一个敌人;633 回合末给气血最高的敌人叠灼伤,611 把每一跳的一半带给其余敌人。派生伤害不再派生。
TEST_F(SeasonBattleTest, RealmFireResonanceSplashesAndRoundEndBurnSpreads) {
    constexpr uint32_t kDamage = 8961;
    auto mem = std::make_shared<MemoryBattleDataProvider>();
    // 首领比护卫厚得多,灼伤一直落在首领身上;4% 最大气血还没到封顶。
    SetupBossTrialData(*mem, 101, turnbattle::kBossTrialKindNone, /*difficulty=*/0, /*roundLimit=*/12, 10000, 5000);
    AddPlainDamageSkill(*mem, kDamage, 0);
    mem->SetSkillDamage(kDamage, 100);
    TurnBattleEngine engine(mem);
    ASSERT_TRUE(engine.Initialize(MakeRealmRequest(
        std::vector<uint32_t>{turnbattle::wuxing::kBoonFireShieldBlast, turnbattle::wuxing::kBoonFireLowHpFury,
                              turnbattle::wuxing::kBoonFireRoundEndBurn, turnbattle::wuxing::kBoonWoodDotSpread},
        {kDamage})));
    const auto initial = engine.BuildStateSnapshot();
    const uint64_t bossId = BossActorOf(initial);
    const uint64_t guardId = GuardActorOf(initial);
    for (uint64_t stacks = 1; stacks <= 2; ++stacks) {
        SCOPED_TRACE(stacks);
        engine.SubmitAction(kTrialHero, Command(BATTLE_ACTION_SKILL, bossId, kDamage));
        const auto turn = engine.ResolveCurrentRound();
        const uint64_t burn = 13800u * 4u * stacks / 100u;  // 第 5 关精英气血 138%
        ASSERT_LT(burn, turnbattle::wuxing::kBoonRoundEndBurnCap);
        EXPECT_EQ(HeroProcDamageOn(turn, bossId), std::vector<uint64_t>{burn});
        EXPECT_EQ(HeroProcDamageOn(turn, guardId),
                  (std::vector<uint64_t>{SkillDamageOn(turn, bossId, kDamage) * 15u / 100u, burn / 2u}));
    }
}

// 3 木共鸣:每回合初回 6% 最大气血,敌方身上的持续伤害多跳半次(不再蔓延);回合末那一跳照样由 611 蔓延。
TEST_F(SeasonBattleTest, RealmWoodResonanceHealsAndTicksHalfAtRoundStart) {
    constexpr uint32_t kVenom = 8959;
    const auto mem = MakePlainRealmData();
    // 不标中毒:敌方中毒要掷命中,这里要它必中。
    auto& venom = AddLastingEffectSkill(*mem, kVenom, BattleEffectOp::PeriodicDamage, /*targetTeam=*/1);
    venom.set_flat_value(1000.0);
    venom.set_tick_count(3);
    std::vector<uint64_t> heroHealth;
    for (const bool resonance : {false, true}) {
        SCOPED_TRACE(resonance);
        auto req = MakeRealmRequest(resonance ? std::vector<uint32_t>{turnbattle::wuxing::kBoonWoodDotSpread,
                                                                      turnbattle::wuxing::kBoonWoodHealEmpower,
                                                                      turnbattle::wuxing::kBoonWoodPetFollowUp}
                                              : std::vector<uint32_t>{},
                                    {kVenom});
        req.mutable_players(0)->mutable_base_attributes()->set_health(10000);
        TurnBattleEngine engine(mem);
        ASSERT_TRUE(engine.Initialize(req));
        const auto initial = engine.BuildStateSnapshot();
        const uint64_t bossId = BossActorOf(initial);
        engine.SubmitAction(kTrialHero, Command(BATTLE_ACTION_SKILL, bossId, kVenom));
        const auto first = engine.ResolveCurrentRound();
        heroHealth.push_back(ActorOf(first.state(), kTrialHero).attributes().health());
        EXPECT_TRUE(HeroProcDamageOn(first, bossId).empty());

        engine.SubmitAction(kTrialHero, Command(BATTLE_ACTION_DEFEND));
        const auto second = engine.ResolveCurrentRound();
        const uint64_t tick = SkillDamageOn(second, bossId, kVenom);
        ASSERT_GT(tick, 0u);
        EXPECT_EQ(HeroProcDamageOn(second, bossId), resonance ? std::vector<uint64_t>{500u} : std::vector<uint64_t>{});
        EXPECT_EQ(HeroProcDamageOn(second, GuardActorOf(initial)),
                  resonance ? std::vector<uint64_t>{tick / 2u} : std::vector<uint64_t>{});
        // 回合初的伤害不属于任何一次出手:编号为 0。带着上一回合最后一组的编号,客户端会把它并进上一回合那次出手里播。
        for (const auto& ev : second.events()) {
            if (ev.event_type() != BATTLE_EVENT_DAMAGE) continue;
            EXPECT_EQ(ev.group_id() == 0u, resonance);
            break;
        }
    }
    EXPECT_EQ(heroHealth[1], heroHealth[0] + 1200u);
}

// 3 金共鸣:打到斩杀线(首领 12%、其余 20%)以下直接斩杀,线上不斩。
TEST_F(SeasonBattleTest, RealmMetalResonanceExecutesBelowThreshold) {
    constexpr uint32_t kDamage = 8961;
    const auto mem = MakePlainRealmData();
    AddPlainDamageSkill(*mem, kDamage, 0);
    const std::vector<uint32_t> metal = {turnbattle::wuxing::kBoonMetalBreakRefund, turnbattle::wuxing::kBoonMetalCritSplash,
                                         turnbattle::wuxing::kBoonMetalFirstPierce};
    struct Case {
        bool boss;
        uint64_t healthPctOfHit;  // 最大气血是一击的百分之几
        bool executed;
    };
    for (const Case& test : {Case{true, 110, true}, Case{true, 118, false}, Case{false, 120, true}, Case{false, 140, false}}) {
        SCOPED_TRACE(::testing::Message() << "boss=" << test.boss << " health=" << test.healthPctOfHit << "% of one hit");
        const auto targetOf = [&test](const BattleStateS2C& state) {
            return test.boss ? BossActorOf(state) : GuardActorOf(state);
        };
        const auto strike = [&] {
            TurnBattleEngine engine(mem);
            EXPECT_TRUE(engine.Initialize(MakeRealmRequest(metal, {kDamage})));
            engine.SubmitAction(kTrialHero, Command(BATTLE_ACTION_SKILL, targetOf(engine.BuildStateSnapshot()), kDamage));
            return engine.ResolveCurrentRound();
        };
        auto& monster = mem->AddMonster(test.boss ? 101 : 102);
        monster.set_health(500000);
        const auto probe = strike();
        const uint64_t hit = SkillDamageOn(probe, targetOf(probe.state()), kDamage);
        ASSERT_GT(hit, 1000u);

        monster.set_health(hit * test.healthPctOfHit / 138u);  // 第 5 关精英气血 138%
        const auto turn = strike();
        const auto& target = ActorOf(turn.state(), targetOf(turn.state()));
        EXPECT_EQ(HeroProcDamageOn(turn, target.actor_id()),
                  test.executed ? std::vector<uint64_t>{target.max_health() - hit} : std::vector<uint64_t>{});
        EXPECT_EQ(target.is_dead(), test.executed);
        monster.set_health(500000);
    }
}

// 603 裂甲先手:每回合只有第一下多 35%。602 绝锋连斩:单体暴击溅 40% 给另一个敌人,群攻暴击不溅。
TEST_F(SeasonBattleTest, RealmBoonFirstPierceOncePerRoundAndCritSplash) {
    constexpr uint32_t kDamage = 8961;
    const auto mem = MakePlainRealmData();
    AddPlainDamageSkill(*mem, kDamage, 0);
    const auto comboAttack = [&](uint32_t boonId) {
        auto req = MakeRealmRequest(boonId, {});
        req.mutable_players(0)->mutable_combat()->set_combo_rate(100);
        TurnBattleEngine engine(mem);
        EXPECT_TRUE(engine.Initialize(req));
        const uint64_t bossId = BossActorOf(engine.BuildStateSnapshot());
        std::vector<uint64_t> hits;
        for (int round = 0; round < 2; ++round) {
            engine.SubmitAction(kTrialHero, Command(BATTLE_ACTION_ATTACK, bossId));
            const auto damage = HeroProcDamageOn(engine.ResolveCurrentRound(), bossId);
            hits.insert(hits.end(), damage.begin(), damage.end());
        }
        return hits;
    };
    const auto plain = comboAttack(0);
    const auto pierced = comboAttack(turnbattle::wuxing::kBoonMetalFirstPierce);
    ASSERT_EQ(plain.size(), pierced.size());
    ASSERT_GE(plain.size(), 4u);
    const size_t hitsPerRound = plain.size() / 2;
    for (size_t i = 0; i < plain.size(); ++i) {
        SCOPED_TRACE(i);
        // 两边各自向上取整,放宽两点。
        EXPECT_NEAR(static_cast<double>(pierced[i]), static_cast<double>(plain[i]) * (i % hitsPerRound == 0 ? 1.35 : 1.0), 2.0);
    }

    for (const uint32_t maxTargets : {1u, 2u}) {
        SCOPED_TRACE(maxTargets);
        mem->AddSkill(kDamage).set_max_targets(maxTargets);
        auto req = MakeRealmRequest(turnbattle::wuxing::kBoonMetalCritSplash, {kDamage});
        req.mutable_players(0)->mutable_combat()->set_physical_crit_rate(100);
        TurnBattleEngine engine(mem);
        ASSERT_TRUE(engine.Initialize(req));
        const uint64_t bossId = BossActorOf(engine.BuildStateSnapshot());
        engine.SubmitAction(kTrialHero, Command(BATTLE_ACTION_SKILL, bossId, kDamage));
        const auto turn = engine.ResolveCurrentRound();
        const uint64_t hit = SkillDamageOn(turn, bossId, kDamage);
        ASSERT_GT(hit, 0u);
        EXPECT_EQ(HeroProcDamageOn(turn, GuardActorOf(turn.state())),
                  maxTargets == 1u ? std::vector<uint64_t>{hit * 40u / 100u} : std::vector<uint64_t>{});
    }
}

// 632 孤注焚天:气血低于六成才起效,按已损比例加伤(见底 +35%)加暴击(见底 +20%)。
TEST_F(SeasonBattleTest, RealmBoonLowHpFuryScalesWithLostHealth) {
    constexpr uint32_t kDamage = 8961;
    const auto mem = MakePlainRealmData();
    AddPlainDamageSkill(*mem, kDamage, 0);
    const auto strike = [&](uint32_t boonId, uint64_t health, uint64_t critRate, uint64_t seed) {
        auto req = MakeRealmRequest(boonId, {kDamage});
        req.set_seed(seed);
        req.mutable_players(0)->mutable_base_attributes()->set_health(health);
        req.mutable_players(0)->mutable_combat()->set_physical_crit_rate(critRate);
        TurnBattleEngine engine(mem);
        EXPECT_TRUE(engine.Initialize(req));
        const uint64_t bossId = BossActorOf(engine.BuildStateSnapshot());
        engine.SubmitAction(kTrialHero, Command(BATTLE_ACTION_SKILL, bossId, kDamage));
        return SkillDamageOn(engine.ResolveCurrentRound(), bossId, kDamage);
    };
    constexpr uint32_t kBoon = turnbattle::wuxing::kBoonFireLowHpFury;
    // 暴击率拉满,只剩加伤这一个变量。
    struct Case {
        uint64_t health;
        double bonus;
    };
    for (const Case& test : {Case{12000, 1.0}, Case{6000, 1.17}, Case{1, 1.35}}) {
        SCOPED_TRACE(test.health);
        const uint64_t plain = strike(0, test.health, 100, 1);
        ASSERT_GT(plain, 0u);
        EXPECT_NEAR(DamageRatio(strike(kBoon, test.health, 100, 1), plain), test.bonus, 0.01);
    }
    // 自己没有暴击率:没有奇策永远不暴击,见底时有奇策就会暴击。
    const uint64_t normal = strike(0, 1, 0, 1);
    bool sawCritical = false;
    for (uint64_t seed = 1; seed <= 60; ++seed) {
        EXPECT_EQ(strike(0, 1, 0, seed), normal) << "seed " << seed;
        sawCritical = sawCritical || DamageRatio(strike(kBoon, 1, 0, seed), normal) > 2.0;
    }
    EXPECT_TRUE(sawCritical);
}

// 613 灵宠协战:主角单体出手后灵宠免费追一刀(七成威力),一回合只追一次;群攻不追。
TEST_F(SeasonBattleTest, RealmBoonPetFollowUpStrikesOncePerRound) {
    constexpr uint32_t kVolley = 8961;
    const auto mem = MakePlainRealmData();
    AddPlainDamageSkill(*mem, kVolley, 0);
    mem->AddSkill(kVolley).set_max_targets(2);
    for (const bool singleTarget : {true, false}) {
        SCOPED_TRACE(singleTarget);
        auto req = MakeRealmRequest(turnbattle::wuxing::kBoonWoodPetFollowUp, {kVolley});
        auto& hero = *req.mutable_players(0);
        hero.mutable_combat()->set_combo_rate(100);  // 连击必出:同一回合主角打中不止一下
        AddTestPet(hero, 77105, 100);
        hero.mutable_pets(0)->set_physical_attack(1000);
        TurnBattleEngine engine(mem);
        ASSERT_TRUE(engine.Initialize(req));
        const auto initial = engine.BuildStateSnapshot();
        const uint64_t bossId = BossActorOf(initial);
        const uint64_t petId = PetActorOf(initial, kTrialHero);
        engine.SubmitActorAction(kTrialHero, petId, Command(BATTLE_ACTION_DEFEND));
        engine.SubmitAction(kTrialHero, Strike(bossId, singleTarget ? 0u : kVolley));
        const auto turn = engine.ResolveCurrentRound();
        if (singleTarget) {
            EXPECT_GT(HeroProcDamageOn(turn, bossId).size(), 1u);
        } else {
            EXPECT_GT(SkillDamageOn(turn, bossId, kVolley), 0u);
        }
        EXPECT_EQ(ProcDamage(turn, petId, bossId), singleTarget ? std::vector<uint64_t>{700u} : std::vector<uint64_t>{});
    }
}

// 3 土共鸣:开局护盾 18% + 10%,护盾接住的伤害也按 641 的双倍反震弹回去;被弹的一方破甲,下一回合多吃 15%。
TEST_F(SeasonBattleTest, RealmEarthResonanceReflectsShieldedDamageAndBreaksArmor) {
    constexpr uint32_t kDamage = 8961;
    const auto mem = MakePlainRealmData();
    AddPlainDamageSkill(*mem, kDamage, 0);
    TurnBattleEngine engine(mem);
    ASSERT_TRUE(engine.Initialize(MakeRealmRequest(
        std::vector<uint32_t>{turnbattle::wuxing::kBoonEarthDoubleReflect, turnbattle::wuxing::kBoonEarthClutchShield,
                              turnbattle::wuxing::kBoonEarthShieldStrike},
        {})));
    EXPECT_EQ(engine.TournamentEarthShieldOf(kTrialHero), 5600u);
    engine.SubmitAction(kTrialHero, Command(BATTLE_ACTION_DEFEND));
    const auto turn = engine.ResolveCurrentRound();
    std::vector<BattleEventItem> damage;
    for (const auto& ev : turn.events()) {
        if (ev.event_type() == BATTLE_EVENT_DAMAGE) damage.push_back(ev);
    }
    ASSERT_GE(damage.size(), 2u);
    const auto& taken = damage[0];
    const auto& reflected = damage[1];
    EXPECT_EQ(taken.target_id(), kTrialHero);
    EXPECT_EQ(taken.value(), 0u);
    ASSERT_GT(taken.absorbed(), 8u);
    EXPECT_EQ(reflected.source_id(), kTrialHero);
    EXPECT_EQ(reflected.target_id(), taken.source_id());
    EXPECT_EQ(reflected.hit_kind(), BATTLE_HIT_REFLECT);
    EXPECT_EQ(reflected.value(), taken.absorbed() * 12u / 100u * 2u);

    const auto strikeAfterBeingHit = [&](uint32_t boonId) {
        TurnBattleEngine duel(mem);
        EXPECT_TRUE(duel.Initialize(MakeRealmRequest(boonId, {kDamage})));
        const uint64_t bossId = BossActorOf(duel.BuildStateSnapshot());
        duel.SubmitAction(kTrialHero, Command(BATTLE_ACTION_DEFEND));
        duel.ResolveCurrentRound();
        duel.SubmitAction(kTrialHero, Command(BATTLE_ACTION_SKILL, bossId, kDamage));
        return SkillDamageOn(duel.ResolveCurrentRound(), bossId, kDamage);
    };
    const uint64_t plain = strikeAfterBeingHit(0);
    ASSERT_GT(plain, 0u);
    EXPECT_NEAR(DamageRatio(strikeAfterBeingHit(turnbattle::wuxing::kBoonEarthDoubleReflect), plain), 1.15, 0.01);
}

// ---- 怪物按入场等级缩放(balance-round3-rules-20261221.md 第 7 项、第四轮接入营救与野外):Monster 表数值是 15 级普通档基准 ----

namespace {

struct SpawnedTrialMonsters {
    uint64_t bossHp = 0;
    uint64_t bossStrength = 0;
    uint64_t guardHp = 0;
    uint64_t guardStrength = 0;
};

SpawnedTrialMonsters SpawnTrialMonsters(uint32_t dungeonId, uint32_t trialKind, uint32_t difficulty,
                                        uint32_t scaleByEntryLevel, uint32_t playerLevel) {
    auto mem = std::make_shared<MemoryBattleDataProvider>();
    SetupBossTrialData(*mem, dungeonId, trialKind, difficulty, /*roundLimit=*/12, 6000, 3000);  // 首领 6000/300,护卫 3000/120
    mem->AddDungeon(dungeonId).set_scale_by_entry_level(scaleByEntryLevel);
    auto req = MakeBossTrialRequest(5101, dungeonId, /*playerCount=*/1);
    req.mutable_players(0)->set_level(playerLevel);
    TurnBattleEngine eng(mem);
    EXPECT_TRUE(eng.Initialize(req));
    SpawnedTrialMonsters spawned;
    const auto snapshot = eng.BuildStateSnapshot();
    for (const auto& a : snapshot.actors()) {
        if (a.actor_type() != BATTLE_ACTOR_TYPE_MONSTER) {
            continue;
        }
        (a.is_boss() ? spawned.bossHp : spawned.guardHp) = a.max_health();
        (a.is_boss() ? spawned.bossStrength : spawned.guardStrength) = a.attributes().strength();
    }
    return spawned;
}

} // namespace

TEST_F(SeasonBattleTest, BossTrialScalesBossAndGuardsByEntryLevelAndDifficultyOnlyWhenDungeonOptsIn) {
    using turnbattle::EntryLevelScalePct;
    // 15 级普通档 = Monster 表原值。
    const auto base = SpawnTrialMonsters(101, turnbattle::kBossTrialKindBreakRejuv, 1, 1, 15);
    EXPECT_EQ(base.bossHp, 6000u);
    EXPECT_EQ(base.bossStrength, 300u);
    EXPECT_EQ(base.guardHp, 3000u);
    EXPECT_EQ(base.guardStrength, 120u);

    // 60 级普通档:首领与护卫按同一条曲线放大气血和力量。
    const auto lv60 = SpawnTrialMonsters(101, turnbattle::kBossTrialKindBreakRejuv, 1, 1, 60);
    EXPECT_EQ(lv60.bossHp, 6000u * EntryLevelScalePct(60, true) / 100u);
    EXPECT_EQ(lv60.bossStrength, 300u * EntryLevelScalePct(60, false) / 100u);
    EXPECT_EQ(lv60.guardHp, 3000u * EntryLevelScalePct(60, true) / 100u);
    EXPECT_EQ(lv60.guardStrength, 120u * EntryLevelScalePct(60, false) / 100u);
    EXPECT_GT(lv60.bossHp, base.bossHp * 4u);

    // 困难档在等级倍数上再乘一道。
    const auto hard60 = SpawnTrialMonsters(102, turnbattle::kBossTrialKindBreakRejuv, 2, 1, 60);
    EXPECT_EQ(hard60.bossHp, 6000u * EntryLevelScalePct(60, true) * turnbattle::kBossTrialHardHealthPct / 10000u);
    EXPECT_EQ(hard60.bossStrength,
              300u * EntryLevelScalePct(60, false) * turnbattle::kBossTrialHardStrengthPct / 10000u);
    EXPECT_GT(hard60.bossHp, lv60.bossHp);

    // 锚点之间线性插值,两端夹住:最低 1 级,85 级以上按 85 级。
    EXPECT_EQ(EntryLevelScalePct(25, true), 143u + (221u - 143u) * 5u / 10u);
    EXPECT_EQ(EntryLevelScalePct(1, true), 5u);
    EXPECT_EQ(EntryLevelScalePct(1, false), 8u);
    EXPECT_EQ(EntryLevelScalePct(3, true), 5u + (30u - 5u) * 2u / 4u);
    EXPECT_EQ(EntryLevelScalePct(7, true), 30u + (50u - 30u) * 2u / 4u) << "5 to 9 climbs slower than 9 to 10";
    EXPECT_EQ(EntryLevelScalePct(100, false), EntryLevelScalePct(85, false));

    // 副本没开 scale_by_entry_level:60 级也用 Monster 表原值。
    const auto off = SpawnTrialMonsters(101, turnbattle::kBossTrialKindBreakRejuv, 1, 0, 60);
    EXPECT_EQ(off.bossHp, 6000u);
    EXPECT_EQ(off.bossStrength, 300u);

    // 护卫救援开了也按同一条曲线缩放(balance-round4 第 3 项):首领与挪到玩家侧的受保护护卫一起放大。
    // 真实入场恒用免费预设,人物等级固定为 RankedRule.competitive_level(30 级);这里用 60 级只为核对公式。
    const auto rescue = SpawnTrialMonsters(109, turnbattle::kBossTrialKindGuardianRescue, 1, 1, 60);
    EXPECT_EQ(rescue.bossHp, 6000u * EntryLevelScalePct(60, true) / 100u);
    EXPECT_EQ(rescue.bossStrength, 300u * EntryLevelScalePct(60, false) / 100u);
    EXPECT_EQ(rescue.guardHp, 3000u * EntryLevelScalePct(60, true) / 100u);
    // 没开开关的护卫救援仍用 Monster 表原值。
    const auto rescueOff = SpawnTrialMonsters(109, turnbattle::kBossTrialKindGuardianRescue, 1, 0, 60);
    EXPECT_EQ(rescueOff.bossHp, 6000u);
    EXPECT_EQ(rescueOff.guardHp, 3000u);
}

// 野外任何等级都能进:血量写死时,照顾 15 级新人就打不过,照顾新人高等级就一刀秒、没法抓宠(balance-round4)。
TEST_F(SeasonBattleTest, OrdinaryDungeonScalesMonstersByEntryLevelOnlyWhenItOptsIn) {
    using turnbattle::EntryLevelScalePct;
    const auto lv1 = SpawnTrialMonsters(202, turnbattle::kBossTrialKindNone, 0, 1, 1);
    EXPECT_EQ(lv1.bossHp, 6000u * 5u / 100u);
    EXPECT_EQ(lv1.guardHp, 3000u * 5u / 100u);
    EXPECT_EQ(lv1.guardStrength, 120u * 8u / 100u);
    const auto lv15 = SpawnTrialMonsters(202, turnbattle::kBossTrialKindNone, 0, 1, 15);
    EXPECT_EQ(lv15.guardHp, 3000u);
    EXPECT_EQ(lv15.guardStrength, 120u);
    const auto lv60 = SpawnTrialMonsters(202, turnbattle::kBossTrialKindNone, 0, 1, 60);
    EXPECT_EQ(lv60.guardHp, 3000u * EntryLevelScalePct(60, true) / 100u);
    EXPECT_EQ(lv60.guardStrength, 120u * EntryLevelScalePct(60, false) / 100u);

    // 没开开关的普通副本是固定关卡值,不随等级变。
    const auto fixedDungeon = SpawnTrialMonsters(2, turnbattle::kBossTrialKindNone, 0, 0, 60);
    EXPECT_EQ(fixedDungeon.guardHp, 3000u);
    EXPECT_EQ(fixedDungeon.guardStrength, 120u);
}

TEST_F(SeasonBattleTest, WuxingAffinityDualCycleTenStancesAndSwitchedEarthPetSynergy) {
    namespace wuxing = turnbattle::wuxing;
    auto& magicStrike = AddModernSkill(15980, 0, combatdamage::kMagicDamage, 400.0);
    magicStrike.set_attack_multiplier(1.0);
    auto& physStrike = AddModernSkill(15981, 0, combatdamage::kPhysicalDamage, 400.0);
    physStrike.set_attack_multiplier(1.0);

    auto measureSkillDamage = [&](uint32_t skillId, uint32_t elemA, uint32_t stanceA,
                                  uint32_t elemB, uint32_t stanceB, uint64_t enemyStartHp = 10000) -> uint64_t {
        CreateBattleRequest req = request;
        auto& hero = *req.mutable_players(0);
        auto& enemy = *req.mutable_players(1);
        hero.set_wuxing_element(elemA);
        hero.set_yinyang_stance(stanceA);
        hero.add_skill_table_ids(skillId);
        (*hero.mutable_skill_ranks())[skillId] = 1u;
        enemy.set_wuxing_element(elemB);
        enemy.set_yinyang_stance(stanceB);
        enemy.set_max_health(10000);
        enemy.mutable_base_attributes()->set_health(enemyStartHp);
        TurnBattleEngine eng(data);
        EXPECT_TRUE(eng.Initialize(req));
        const uint64_t hpBefore = ActorOf(eng.BuildStateSnapshot(), kEnemy).attributes().health();
        eng.SubmitAction(kHero, Command(BATTLE_ACTION_SKILL, kEnemy, skillId));
        eng.SubmitAction(kEnemy, Command(BATTLE_ACTION_DEFEND));
        const auto res = eng.ResolveCurrentRound();
        for (const auto& ev : res.events()) {
            if (ev.event_type() == BATTLE_EVENT_DAMAGE && ev.source_id() == kHero && ev.target_id() == kEnemy) {
                return ev.value();
            }
        }
        return hpBefore - ActorOf(eng.BuildStateSnapshot(), kEnemy).attributes().health();
    };

    // 1. 生克双环 + 法术/物理/半血减伤姿态
    const uint64_t baseMagic = measureSkillDamage(15980, 0, 0, 0, 0);
    const uint64_t yangMetalVsWood = measureSkillDamage(15980, wuxing::kElementMetal, wuxing::kStanceYang,
                                                        wuxing::kElementWood, wuxing::kStanceYang); // +3% 法伤 +5% 克木 = +8%
    const uint64_t yinFireVsEarth = measureSkillDamage(15980, wuxing::kElementFire, wuxing::kStanceYin,
                                                       wuxing::kElementEarth, wuxing::kStanceYang); // 火生土泄劲 -3%
    const uint64_t vsYinMetal = measureSkillDamage(15980, wuxing::kElementWater, wuxing::kStanceYin,
                                                   wuxing::kElementMetal, wuxing::kStanceYin); // 阴金受法伤 -3%
    const uint64_t vsLowHpYinFire = measureSkillDamage(15980, wuxing::kElementWater, wuxing::kStanceYin,
                                                       wuxing::kElementFire, wuxing::kStanceYin, 4000); // 水克火+5%, 但阴火半血下 -5%
    const uint64_t vsFullHpYinFire = measureSkillDamage(15980, wuxing::kElementWater, wuxing::kStanceYin,
                                                        wuxing::kElementFire, wuxing::kStanceYin, 10000);
    EXPECT_GT(yangMetalVsWood, baseMagic);
    EXPECT_LT(yinFireVsEarth, baseMagic);
    EXPECT_LT(vsYinMetal, baseMagic);
    EXPECT_LT(vsLowHpYinFire, vsFullHpYinFire);

    const uint64_t basePhys = measureSkillDamage(15981, 0, 0, 0, 0);
    const uint64_t yangEarthPhys = measureSkillDamage(15981, wuxing::kElementEarth, wuxing::kStanceYang,
                                                      wuxing::kElementMetal, wuxing::kStanceYang); // 阳土 +3% 物伤 +4% 无视防御(土生金泄劲-3%抵消后仍吃破甲或对木+8%)
    const uint64_t yangEarthVsWater = measureSkillDamage(15981, wuxing::kElementEarth, wuxing::kStanceYang,
                                                         wuxing::kElementWater, wuxing::kStanceYang); // 土克水+5% +3%物伤 +4%穿透
    EXPECT_GT(yangEarthVsWater, basePhys);
    (void)yangEarthPhys;

    // 2. 阴木(+4% 战斗气血上限)、阴土(开局 4% 护盾)与阳金(+12% 首段主目标破盾) + 阴金(回合初 +2% 回蓝)
    {
        CreateBattleRequest req = request;
        auto& hero = *req.mutable_players(0);
        auto& enemy = *req.mutable_players(1);
        hero.set_wuxing_element(wuxing::kElementMetal);
        hero.set_yinyang_stance(wuxing::kStanceYang);
        hero.add_skill_table_ids(15980);
        (*hero.mutable_skill_ranks())[15980] = 1u;
        enemy.set_wuxing_element(wuxing::kElementWood);
        enemy.set_yinyang_stance(wuxing::kStanceYin);
        TurnBattleEngine eng(data);
        ASSERT_TRUE(eng.Initialize(req));
        EXPECT_EQ(ActorOf(eng.BuildStateSnapshot(), kEnemy).max_health(), 10400u);
    }
    {
        CreateBattleRequest req = request;
        auto& hero = *req.mutable_players(0);
        auto& enemy = *req.mutable_players(1);
        hero.set_wuxing_element(wuxing::kElementMetal);
        hero.set_yinyang_stance(wuxing::kStanceYin);
        hero.mutable_base_attributes()->set_mana(5000);
        enemy.set_wuxing_element(wuxing::kElementEarth);
        enemy.set_yinyang_stance(wuxing::kStanceYin);
        TurnBattleEngine eng(data);
        ASSERT_TRUE(eng.Initialize(req));
        EXPECT_EQ(eng.TournamentEarthShieldOf(kEnemy), 400ULL); // 10000 * 4%
        eng.SubmitAction(kHero, Command(BATTLE_ACTION_DEFEND));
        eng.SubmitAction(kEnemy, Command(BATTLE_ACTION_DEFEND));
        eng.ResolveCurrentRound();
        EXPECT_EQ(ActorOf(eng.BuildStateSnapshot(), kHero).attributes().mana(), 5200u); // +2% 回蓝 = +200
    }

    // 3. 阳火人物速度 +1%(灵宠不加速) + 切换本命五行为 5=土 后与金系灵宠(pet_table_id=1 -> 金)在第 3 回合触发土生金人宠相生合击
    {
        CreateBattleRequest req = request;
        auto& hero = *req.mutable_players(0);
        hero.set_class_id(2); // 玄霄原本默认金，切到 5=土 后才能与金系灵宠(1=金)相生（金与金原本不相生！）
        hero.set_wuxing_element(wuxing::kElementEarth);
        hero.set_yinyang_stance(wuxing::kStanceYang);
        auto* pet = hero.add_pets();
        pet->set_pet_id(501);
        pet->set_owner_player_id(kHero);
        pet->set_pet_table_id(1); // ElementOfPet(1) == kElementMetal(1), 土(5)生金(1)
        pet->set_level(30);
        pet->set_max_health(5000);
        pet->set_max_mana(2000);
        pet->mutable_base_attributes()->set_health(5000);
        pet->mutable_base_attributes()->set_mana(2000);
        pet->mutable_base_attributes()->set_speed(220);
        pet->set_physical_attack(400);
        pet->set_defense(80);

        TurnBattleEngine eng(data);
        ASSERT_TRUE(eng.Initialize(req));
        bool sawSynergyRound3 = false;
        for (int r = 1; r <= 3; ++r) {
            eng.SubmitAction(kHero, Command(BATTLE_ACTION_DEFEND));
            eng.SubmitAction(kEnemy, Command(BATTLE_ACTION_DEFEND));
            const auto res = eng.ResolveCurrentRound();
            if (r < 3) {
                EXPECT_FALSE(res.state().wuxing_synergy_active_this_round());
            } else {
                sawSynergyRound3 = res.state().wuxing_synergy_active_this_round();
            }
        }
        EXPECT_TRUE(sawSynergyRound3) << "玄霄切换本命五行为土后，应与金系灵宠在第 3 回合激活土生金人宠合击";
    }
}
