#include <gtest/gtest.h>

#include <cstdint>
#include <map>
#include <memory>
#include <vector>

#include "constants/turn_battle_constants.h"
#include "memory_battle_data_provider.h"
#include "system/dungeon_monster_ai.h"
#include "system/turn_battle_engine.h"

namespace
{

using turnbattle::BossPhaseId;
using turnbattle::BuildTrainedDefaultMonsterAiProfile;
using turnbattle::DungeonMonsterAiController;
using turnbattle::DungeonMonsterAiProfile;
using turnbattle::MonsterDecisionInput;
using turnbattle::TurnBattleEngine;

constexpr uint32_t kPveTeamMode = 5;
constexpr uint32_t kDungeonId = 41;
constexpr uint32_t kBossTableId = 201;
constexpr uint64_t kBossActorId = turnbattle::kMonsterActorIdBase + 0;
constexpr uint64_t kTankPlayerId = 9101;
constexpr uint64_t kLowHpPlayerId = 9102;
constexpr uint32_t kBossSlamSkillId = 9701;
constexpr uint32_t kCostlySkillId = 9702;

std::shared_ptr<MemoryBattleDataProvider> MakeDungeonProvider()
{
    auto provider = std::make_shared<MemoryBattleDataProvider>();
    provider->AddBattleReward(0);

    auto& slam = provider->AddSkill(kBossSlamSkillId);
    slam.add_targeting_mode(1);
    slam.add_skill_type(turnbattle::kSkillTypeBitGeneral);
    provider->SetSkillDamage(kBossSlamSkillId, 40.0);

    auto& costly = provider->AddSkill(kCostlySkillId);
    costly.add_targeting_mode(1);
    costly.add_skill_type(turnbattle::kSkillTypeBitGeneral);
    auto* cost = costly.add_cost_resource();
    cost->set_cost_resource_id(turnbattle::kSkillCostResourceMana);
    cost->set_cost_resource_cost(20);

    auto& boss = provider->AddMonster(kBossTableId);
    boss.set_health(2000);
    boss.set_strength(25);
    boss.set_speed(50);

    provider->AddDungeon(kDungeonId);
    provider->SetDungeonMonsters(kDungeonId, {kBossTableId});
    return provider;
}

CreateBattleRequest MakeDungeonRequest(uint64_t tankHp, uint64_t lowHp, uint64_t playerAtk = 50)
{
    CreateBattleRequest req;
    req.set_battle_id(88001);
    req.set_battle_config_id(kDungeonId);
    req.set_match_mode(kPveTeamMode);
    req.set_seed(20261120);

    auto addPlayer = [&](uint64_t pid, uint64_t hp, uint64_t speed) {
        auto* snap = req.add_players();
        snap->set_player_id(pid);
        snap->set_player_name("hero");
        snap->set_level(30);
        snap->set_team_index(0);
        snap->set_max_health(1000);
        snap->set_max_mana(100);
        snap->set_physical_attack(playerAtk);
        auto* attr = snap->mutable_base_attributes();
        attr->set_health(hp);
        attr->set_mana(100);
        attr->set_speed(speed);
        attr->set_strength(10);
    };
    addPlayer(kTankPlayerId, tankHp, 120);
    addPlayer(kLowHpPlayerId, lowHp, 150);
    return req;
}

TEST(DungeonMonsterAiTest, TrainedBossFocusesLowHpTargetWithZeroManaSkillAndFiltersCostlySkill)
{
    auto provider = MakeDungeonProvider();
    TurnBattleEngine engine(provider);

    DungeonMonsterAiProfile profile = BuildTrainedDefaultMonsterAiProfile();
    profile.monsterSkillIds = {kBossSlamSkillId, kCostlySkillId};
    engine.SetMonsterAiProfiles({{kBossTableId, profile}});

    const auto req = MakeDungeonRequest(/*tankHp=*/1000, /*lowHp=*/250);
    ASSERT_TRUE(engine.Initialize(req));
    EXPECT_EQ(BossPhaseId::kPhaseOpening, engine.MonsterAiPhaseOf(kBossActorId));

    // 开局快照里怪物只挂上了零耗蓝的 kBossSlamSkillId,耗蓝技能被闸门过滤。
    const auto initSnap = engine.BuildStateSnapshot();
    bool checkedBossSkills = false;
    for (const auto& actor : initSnap.actors())
    {
        if (actor.actor_id() == kBossActorId)
        {
            checkedBossSkills = true;
            ASSERT_EQ(1, actor.skill_table_ids_size());
            EXPECT_EQ(kBossSlamSkillId, actor.skill_table_ids(0));
        }
    }
    ASSERT_TRUE(checkedBossSkills);

    BattleAction defend;
    defend.set_action_type(BATTLE_ACTION_DEFEND);
    engine.SubmitAction(kTankPlayerId, defend);
    engine.SubmitAction(kLowHpPlayerId, defend);

    const auto turn = engine.ResolveCurrentRound();
    bool bossUsedSkillOnLowHp = false;
    for (const auto& ev : turn.events())
    {
        if (ev.source_id() == kBossActorId && ev.event_type() == BATTLE_EVENT_SKILL &&
            ev.skill_table_id() == kBossSlamSkillId && ev.target_id() == kLowHpPlayerId)
        {
            bossUsedSkillOnLowHp = true;
        }
    }
    EXPECT_TRUE(bossUsedSkillOnLowHp) << "训练后的副本 Boss 应优先用零耗蓝技能集火残血高速目标";
}

TEST(DungeonMonsterAiTest, BossHfsmTransitionsThroughEnrageAndDesperateWithoutReenteringCombat)
{
    DungeonMonsterAiProfile profile = BuildTrainedDefaultMonsterAiProfile();
    profile.enrageHpPermyriad = 6000;
    profile.desperateHpPermyriad = 3000;
    profile.emergencyDefendHpPermyriad = 2500;
    profile.defendCooldownRounds = 3;

    DungeonMonsterAiController controller(profile);
    EXPECT_EQ(BossPhaseId::kPhaseOpening, controller.CurrentPhase());
    EXPECT_EQ(1u, controller.CombatEnterCount());
    EXPECT_EQ(0u, controller.CombatExitCount());

    auto makeInput = [](uint32_t round, uint32_t hpPermyriad) {
        MonsterDecisionInput in;
        in.roundIndex = round;
        in.selfHpPermyriad = hpPermyriad;
        in.selfAlive = true;
        in.selfCanDefend = true;
        turnbattle::MonsterActionCandidate cand;
        cand.action.set_action_type(BATTLE_ACTION_ATTACK);
        cand.action.set_target_id(kTankPlayerId);
        cand.formationSlot = 0;
        cand.features = {5000, 10000, 5000, 0, 0, 10000};
        in.candidates.push_back(cand);
        return in;
    };

    // Round 1: 50% HP -> Opening 切到 Enrage,共享父态 Combat 不退出不重入。
    const auto a1 = controller.DecideAction(makeInput(1, 5000));
    ASSERT_TRUE(a1.has_value());
    EXPECT_EQ(BATTLE_ACTION_ATTACK, a1->action_type());
    EXPECT_EQ(BossPhaseId::kPhaseEnrage, controller.CurrentPhase());
    EXPECT_EQ(1u, controller.CombatEnterCount());
    EXPECT_EQ(0u, controller.CombatExitCount());

    // Round 2: 20% HP -> Enrage 切到 Desperate,且行为树高优分支触发 DEFEND。
    const auto a2 = controller.DecideAction(makeInput(2, 2000));
    ASSERT_TRUE(a2.has_value());
    EXPECT_EQ(BATTLE_ACTION_DEFEND, a2->action_type());
    EXPECT_EQ(BossPhaseId::kPhaseDesperate, controller.CurrentPhase());
    EXPECT_EQ(1u, controller.CombatEnterCount());
    EXPECT_EQ(0u, controller.CombatExitCount());

    // Round 3: 仍在 3 回合防御冷却内,回落到效用打分分支出击。
    const auto a3 = controller.DecideAction(makeInput(3, 2000));
    ASSERT_TRUE(a3.has_value());
    EXPECT_EQ(BATTLE_ACTION_ATTACK, a3->action_type());

    // Round 5: 冷却结束(2 + 3 = 5),再次触发防御自保。
    const auto a5 = controller.DecideAction(makeInput(5, 2000));
    ASSERT_TRUE(a5.has_value());
    EXPECT_EQ(BATTLE_ACTION_DEFEND, a5->action_type());

    // 阵亡事件冒泡至 Root -> Dead,退出 Combat 一次。
    controller.NotifyDead();
    EXPECT_EQ(BossPhaseId::kDead, controller.CurrentPhase());
    EXPECT_FALSE(controller.IsInCombat());
    EXPECT_EQ(1u, controller.CombatExitCount());
}

TEST(DungeonMonsterAiTest, SameSeedAndAiProfileProducesByteIdenticalTurnResults)
{
    auto provider = MakeDungeonProvider();
    DungeonMonsterAiProfile profile = BuildTrainedDefaultMonsterAiProfile();
    profile.monsterSkillIds = {kBossSlamSkillId};

    auto runOnce = [&]() {
        TurnBattleEngine engine(provider);
        engine.SetMonsterAiProfiles({{0, profile}});
        EXPECT_TRUE(engine.Initialize(MakeDungeonRequest(1000, 600, 180)));
        std::vector<std::string> rounds;
        for (int r = 0; r < 3 && engine.Outcome() == BATTLE_OUTCOME_ONGOING; ++r)
        {
            BattleAction atk;
            atk.set_action_type(BATTLE_ACTION_ATTACK);
            atk.set_target_id(kBossActorId);
            engine.SubmitAction(kTankPlayerId, atk);
            engine.SubmitAction(kLowHpPlayerId, atk);
            rounds.push_back(engine.ResolveCurrentRound().SerializeAsString());
        }
        return rounds;
    };

    const auto first = runOnce();
    const auto second = runOnce();
    ASSERT_FALSE(first.empty());
    EXPECT_EQ(first, second);
}

TEST(DungeonMonsterAiTest, UnconfiguredBattleLeavesDefaultMonsterBehaviorUnchanged)
{
    auto provider = MakeDungeonProvider();
    TurnBattleEngine engineA(provider);
    TurnBattleEngine engineB(provider);
    const auto req = MakeDungeonRequest(1000, 500);
    ASSERT_TRUE(engineA.Initialize(req));
    ASSERT_TRUE(engineB.Initialize(req));
    EXPECT_FALSE(engineA.MonsterAiPhaseOf(kBossActorId).has_value());

    BattleAction defend;
    defend.set_action_type(BATTLE_ACTION_DEFEND);
    engineA.SubmitAction(kTankPlayerId, defend);
    engineA.SubmitAction(kLowHpPlayerId, defend);
    engineB.SubmitAction(kTankPlayerId, defend);
    engineB.SubmitAction(kLowHpPlayerId, defend);
    EXPECT_EQ(engineA.ResolveCurrentRound().SerializeAsString(),
              engineB.ResolveCurrentRound().SerializeAsString());
}

TEST(DungeonMonsterAiTest, HumanLikeMemoryCountersHealerAndTurtleDefense)
{
    DungeonMonsterAiProfile profile = turnbattle::BuildArchetypeMonsterAiProfile(turnbattle::MonsterAiArchetype::kTactician);
    profile.humanImperfectionPermyriad = 0; // 聚焦验证记忆反制权重,关闭随机微扰动
    DungeonMonsterAiController controller(profile);

    MonsterDecisionInput in;
    in.roundIndex = 3;
    in.selfHpPermyriad = 8000;
    in.selfAlive = true;
    in.selfCanDefend = true;

    // 候选 1: 连续 3 回合龟缩防御的前排坦克(技能砸防御收益低)
    turnbattle::MonsterActionCandidate tankSkill;
    tankSkill.action.set_action_type(BATTLE_ACTION_SKILL);
    tankSkill.action.set_skill_table_id(kBossSlamSkillId);
    tankSkill.action.set_target_id(kTankPlayerId);
    tankSkill.formationSlot = 0;
    tankSkill.features = {3000, 10000, 5000, 10000, 0, 10000};
    tankSkill.targetDefendStreak = 3;
    in.candidates.push_back(tankSkill);

    // 候选 2: 后台高频抬血的奶妈(近期治疗占比满)
    turnbattle::MonsterActionCandidate healerSkill;
    healerSkill.action.set_action_type(BATTLE_ACTION_SKILL);
    healerSkill.action.set_skill_table_id(kBossSlamSkillId);
    healerSkill.action.set_target_id(kLowHpPlayerId);
    healerSkill.formationSlot = 1;
    healerSkill.features = {3000, 10000, 5000, 10000, 0, 10000};
    healerSkill.targetHealerScore = 10000;
    in.candidates.push_back(healerSkill);

    const auto chosen = controller.DecideAction(in);
    ASSERT_TRUE(chosen.has_value());
    EXPECT_EQ(kLowHpPlayerId, chosen->target_id()) << "博弈型首领应反制连防坦克并优先转火后台持续奶妈";
}

TEST(DungeonMonsterAiTest, SquadCoordinationFocusesBossTargetAndAvoidsOverlappingControl)
{
    DungeonMonsterAiProfile profile = turnbattle::BuildArchetypeMonsterAiProfile(turnbattle::MonsterAiArchetype::kTactician);
    profile.humanImperfectionPermyriad = 0;
    DungeonMonsterAiController minion(profile);

    MonsterDecisionInput in;
    in.roundIndex = 2;
    in.selfHpPermyriad = 9000;
    in.squadFocusTargetId = kLowHpPlayerId;
    in.plannedAttackersByTarget[kLowHpPlayerId] = 1;
    in.plannedControlTargets.insert(kLowHpPlayerId);

    // 同目标控制技(队友已规划施控 -> 应降权防重叠交控)
    turnbattle::MonsterActionCandidate overlapControl;
    overlapControl.action.set_action_type(BATTLE_ACTION_SKILL);
    overlapControl.action.set_skill_table_id(kBossSlamSkillId);
    overlapControl.action.set_target_id(kLowHpPlayerId);
    overlapControl.formationSlot = 1;
    overlapControl.features = {4000, 10000, 5000, 10000, 0, 10000};
    overlapControl.isControlSkill = true;
    in.candidates.push_back(overlapControl);

    // 同目标非控技能(既响应首领集火又不重叠交控 -> 应胜出)
    turnbattle::MonsterActionCandidate assistSkill;
    assistSkill.action.set_action_type(BATTLE_ACTION_SKILL);
    assistSkill.action.set_skill_table_id(kBossSlamSkillId + 1);
    assistSkill.action.set_target_id(kLowHpPlayerId);
    assistSkill.formationSlot = 1;
    assistSkill.features = {4000, 10000, 5000, 10000, 0, 10000};
    assistSkill.isControlSkill = false;
    in.candidates.push_back(assistSkill);

    // 另一完全同等条件但非首领集火目标
    turnbattle::MonsterActionCandidate otherTarget;
    otherTarget.action.set_action_type(BATTLE_ACTION_SKILL);
    otherTarget.action.set_skill_table_id(kBossSlamSkillId + 1);
    otherTarget.action.set_target_id(kTankPlayerId);
    otherTarget.formationSlot = 0;
    otherTarget.features = {4000, 10000, 5000, 10000, 0, 10000};
    otherTarget.isControlSkill = false;
    in.candidates.push_back(otherTarget);

    const auto chosen = minion.DecideAction(in);
    ASSERT_TRUE(chosen.has_value());
    EXPECT_EQ(kLowHpPlayerId, chosen->target_id());
    EXPECT_EQ(kBossSlamSkillId + 1, chosen->skill_table_id());
}

TEST(DungeonMonsterAiTest, HumanImperfectionMarginNeverSkipsLethalAndStaysDeterministic)
{
    DungeonMonsterAiProfile profile = turnbattle::BuildArchetypeMonsterAiProfile(turnbattle::MonsterAiArchetype::kBerserker);
    profile.humanImperfectionPermyriad = 3500;

    auto makeInput = [](bool bestIsLethal, uint32_t round) {
        MonsterDecisionInput in;
        in.roundIndex = round;
        in.selfHpPermyriad = 9000;
        in.decisionSeed = 0x123456789ABCDEF0ULL;

        turnbattle::MonsterActionCandidate c1;
        c1.action.set_action_type(BATTLE_ACTION_ATTACK);
        c1.action.set_target_id(kLowHpPlayerId);
        c1.formationSlot = 0;
        c1.features = {5200, 10000, 5000, 0, 0, 10000};
        c1.likelyLethal = bestIsLethal;
        in.candidates.push_back(c1);

        turnbattle::MonsterActionCandidate c2;
        c2.action.set_action_type(BATTLE_ACTION_ATTACK);
        c2.action.set_target_id(kTankPlayerId);
        c2.formationSlot = 1;
        c2.features = {5000, 10000, 5000, 0, 0, 10000};
        c2.likelyLethal = false;
        in.candidates.push_back(c2);
        return in;
    };

    // 非斩杀接近分时,20 回合内至少有部分回合偶发切到次优目标,且相同输入两次运行完全一致。
    uint32_t switchedCount = 0;
    for (uint32_t r = 1; r <= 20; ++r)
    {
        DungeonMonsterAiController a(profile);
        DungeonMonsterAiController b(profile);
        const auto in = makeInput(/*bestIsLethal=*/false, r);
        const auto resA = a.DecideAction(in);
        const auto resB = b.DecideAction(in);
        ASSERT_TRUE(resA.has_value());
        ASSERT_TRUE(resB.has_value());
        EXPECT_EQ(resA->target_id(), resB->target_id());
        if (resA->target_id() == kTankPlayerId)
        {
            ++switchedCount;
        }
    }
    EXPECT_GT(switchedCount, 0u);
    EXPECT_LT(switchedCount, 20u);

    // 斩杀线候选绝不因为拟人不完美而漏杀。
    for (uint32_t r = 1; r <= 20; ++r)
    {
        DungeonMonsterAiController ctrl(profile);
        const auto res = ctrl.DecideAction(makeInput(/*bestIsLethal=*/true, r));
        ASSERT_TRUE(res.has_value());
        EXPECT_EQ(kLowHpPlayerId, res->target_id());
    }
}

TEST(DungeonMonsterAiTest, DirectorDirectiveClampsWeightsRejectsStaleEpochAndSanitizesUtf8Callout)
{
    auto provider = MakeDungeonProvider();
    TurnBattleEngine engine(provider);
    engine.SetAutoHumanLikeMonsterAi(true);
    ASSERT_TRUE(engine.Initialize(MakeDungeonRequest(1000, 900)));
    ASSERT_TRUE(engine.HasMonsterAiControllers());

    // 1. 合法指令: 极端权重被夹紧至 [-4000, 4000],TTL 夹紧至 [1, 5],控制字符被剥离,中文按 UTF-8 边界安全截断。
    turnbattle::MonsterAiDirectorDirective extreme;
    extreme.issuedRound = 1;
    extreme.expectedPhase = static_cast<uint32_t>(BossPhaseId::kPhaseOpening);
    extreme.ttlRounds = 99;
    extreme.stance = turnbattle::MonsterAiStance::kHuntHealer;
    extreme.preferredTargetId = kLowHpPlayerId;
    extreme.focusLowHpDelta = 999999;
    extreme.focusHealerDelta = -999999;
    extreme.callout = "休\n想\t偷\x07奶，先斩你这后排医修！再多说一句超长截断测试一二三四五六七八九十一二三四五六七八九十";
    ASSERT_TRUE(engine.ApplyMonsterAiDirectorDirective(extreme));

    ASSERT_TRUE(engine.ActiveMonsterAiDirective().has_value());
    const auto& applied = *engine.ActiveMonsterAiDirective();
    EXPECT_EQ(turnbattle::kMaxDirectorTtlRounds, applied.ttlRounds);
    EXPECT_EQ(turnbattle::kMaxDirectorWeightDelta, applied.focusLowHpDelta);
    EXPECT_EQ(-turnbattle::kMaxDirectorWeightDelta, applied.focusHealerDelta);
    EXPECT_EQ(kLowHpPlayerId, applied.preferredTargetId);
    EXPECT_LE(applied.callout.size(), turnbattle::kMaxDirectorCalloutBytes);
    EXPECT_EQ(std::string::npos, applied.callout.find('\x07'));
    EXPECT_EQ(applied.callout, engine.LastMonsterAiCallout());

    // 2. 阶段不匹配直接拒绝。
    turnbattle::MonsterAiDirectorDirective wrongPhase = extreme;
    wrongPhase.expectedPhase = static_cast<uint32_t>(BossPhaseId::kPhaseDesperate);
    EXPECT_FALSE(engine.ApplyMonsterAiDirectorDirective(wrongPhase));

    // 推进 3 个回合使 roundIndex = 4,检验过期 epoch(issuedRound=1, 4 > 1+2)被拒绝。
    for (int i = 0; i < 3; ++i)
    {
        BattleAction defend;
        defend.set_action_type(BATTLE_ACTION_DEFEND);
        engine.SubmitAction(kTankPlayerId, defend);
        engine.SubmitAction(kLowHpPlayerId, defend);
        engine.ResolveCurrentRound();
    }
    EXPECT_EQ(4u, engine.CurrentRoundIndex());
    turnbattle::MonsterAiDirectorDirective stale = extreme;
    stale.issuedRound = 1;
    EXPECT_FALSE(engine.ApplyMonsterAiDirectorDirective(stale));

    // 3. 构造脱敏局势摘要,确认包含连防记忆与正确回合号。
    const auto summary = engine.BuildMonsterAiTacticalSummary();
    ASSERT_TRUE(summary.has_value());
    EXPECT_EQ(4u, summary->roundIndex);
    EXPECT_EQ(kBossActorId, summary->bossActorId);
    ASSERT_EQ(2u, summary->enemies.size());
    EXPECT_EQ(3u, summary->enemies[0].defendStreak);
    EXPECT_EQ(3u, summary->enemies[1].defendStreak);
}

TEST(DungeonMonsterAiTest, AutoHumanLikeMonsterAiProducesDeterministicReplays)
{
    auto provider = MakeDungeonProvider();
    auto runOnce = [&]() {
        TurnBattleEngine engine(provider);
        engine.SetAutoHumanLikeMonsterAi(true);
        EXPECT_TRUE(engine.Initialize(MakeDungeonRequest(1000, 650, 120)));
        std::vector<std::string> rounds;
        for (int r = 0; r < 4 && engine.Outcome() == BATTLE_OUTCOME_ONGOING; ++r)
        {
            BattleAction atk;
            atk.set_action_type(BATTLE_ACTION_ATTACK);
            atk.set_target_id(kBossActorId);
            engine.SubmitAction(kTankPlayerId, atk);
            BattleAction defend;
            defend.set_action_type(BATTLE_ACTION_DEFEND);
            engine.SubmitAction(kLowHpPlayerId, defend);
            rounds.push_back(engine.ResolveCurrentRound().SerializeAsString());
        }
        return rounds;
    };
    const auto first = runOnce();
    const auto second = runOnce();
    ASSERT_FALSE(first.empty());
    EXPECT_EQ(first, second);
}

} // namespace
