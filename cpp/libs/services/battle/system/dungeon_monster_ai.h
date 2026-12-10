#pragma once

#include <array>
#include <cstddef>
#include <cstdint>
#include <functional>
#include <map>
#include <optional>
#include <set>
#include <span>
#include <string>
#include <string_view>
#include <vector>

#include "modules/combat_ai/behavior_tree.h"
#include "modules/combat_ai/hfsm.h"
#include "modules/combat_ai/monster_utility_ai.h"
#include "proto/battle/battle_data.pb.h"

// 副本怪物类玩家智能决策模块(纯确定性,零随机数,零挂钟,无裸指针成员)。
//
// 架构分工:
// 1. Boss 宏观阶段(HFSM): Root -> Combat -> { Opening / Enrage / Desperate } 与 Dead;
//    阶段切换走 LCA,共享父态 Combat 不重复退出重入。
// 2. 战术行为树(BehaviorTree): 全节点共享一份不可变拓扑 BehaviorTreeDef,
//    每只怪仅持轻量 BehaviorTreeState(冷却按回合 tick 计数,确定性)。
//    - 高优分支(ReactiveSelector): 濒死阶段触发带冷却的防御自保(受慢脑防御倾向修正);
//    - 常规分支: 枚举已通过 CheckActionPrerequisites 的全部合法 (行动, 目标) 候选,
//      将定点整数效用模型基础分与类玩家战术修正(性格画像、短期记忆反套路、
//      小队协同黑板、慢脑权重补丁、防复读、Top-2 确定性微扰动)合成后选优。
// 3. 慢脑指令输入通道(纯值结构,零网络): 节点层异步协程 LLM 导演产出 MonsterAiDirectorDirective,
//    经由 SanitizeAndClampDirective 硬夹紧后按确定性输入注入引擎,保证回放与观战逐字节一致。

namespace turnbattle
{

inline constexpr std::size_t kMonsterFeatureCount = 6;
inline constexpr int32_t kMaxDirectorWeightDelta = 4000;
inline constexpr uint32_t kMinDirectorTtlRounds = 1;
inline constexpr uint32_t kMaxDirectorTtlRounds = 5;
inline constexpr std::size_t kMaxDirectorCalloutBytes = 96;

enum MonsterFeatureIndex : std::size_t
{
    kFeatureTargetMissingHp = 0,    // 目标已损失气血万分比(0..10000),鼓励集火残血
    kFeatureTargetUncontrolled = 1, // 目标尚未被控(眩晕/沉默/冰冻)为 10000,否则 0
    kFeatureTargetThreat = 2,       // 目标速度/压制威胁度万分比(0..10000)
    kFeatureIsSkill = 3,            // 本候选为技能施放为 10000,普攻为 0
    kFeaturePhaseUrgency = 4,       // Boss 阶段紧迫度: Opening=0, Enrage=5000, Desperate=10000
    kFeatureTargetIsPlayer = 5,     // 目标是玩家(10000) vs 宠物(3000)
};

enum class BossPhaseId : combat_ai::HfsmStateId
{
    kRoot = 0,
    kCombat = 1,
    kPhaseOpening = 2,
    kPhaseEnrage = 3,
    kPhaseDesperate = 4,
    kDead = 5,
};

// 5 种差异化类玩家性格画像(枚举宽度按种类数取 uint8_t,严禁宏展开)。
enum class MonsterAiArchetype : uint8_t
{
    kBalanced = 0,  // 老手均衡型: 收割+压制+绝境保命
    kAssassin = 1,  // 收割刺客型: 重残血斩杀、高奶/脆皮点杀
    kDisruptor = 2, // 控场压迫型: 优先压制未受控高速核与辅核
    kTactician = 3, // 阵地博弈型: 强记忆反制龟缩防御、重协同集火
    kBerserker = 4, // 狂暴猛攻型: 低血不怯战、偏爆发技能、极少防御
    kCount = 5,
};

// 慢脑宏观战术姿态(节点层异步 LLM 下发的低频策略标签,可与权重补丁协同生效)。
enum class MonsterAiStance : uint8_t
{
    kNone = 0,
    kHuntHealer = 1,   // 针对后台持续抬血/套盾目标集火
    kBurstLowHp = 2,   // 全力收割残血核心
    kDisruptCarry = 3, // 压制高输出/高速主核
    kFortify = 4,      // 稳守反击,提高绝境自保倾向
    kPressureAll = 5,  // 积极放技能施压并减少复读
    kCount = 6,
};

[[nodiscard]] std::string_view MonsterAiArchetypeName(MonsterAiArchetype archetype) noexcept;
[[nodiscard]] std::string_view MonsterAiStanceName(MonsterAiStance stance) noexcept;
[[nodiscard]] std::optional<MonsterAiStance> ParseMonsterAiStance(std::string_view text) noexcept;
[[nodiscard]] std::string_view BossPhaseName(BossPhaseId phase) noexcept;

// 慢脑导演单次下发的纯值策略指令(零网络、可序列化记录、100% 确定性回放)。
struct MonsterAiDirectorDirective
{
    uint32_t issuedRound{0};    // 发起推理时的回合号(epoch 校验)
    uint32_t expectedPhase{0};  // 发起时的 BossPhaseId(0 = 不限阶段)
    uint32_t ttlRounds{3};      // 持续有效回合数(硬夹紧至 [1, 5])
    MonsterAiStance stance{MonsterAiStance::kNone};
    uint64_t preferredTargetId{0}; // 可选建议集火目标(必须为当前存活敌方才生效)
    // 限幅权重偏移(万分比口径,硬夹紧至 [-4000, +4000],绝不破坏数值平衡或绕过技能校验)
    int32_t focusLowHpDelta{0};
    int32_t focusHealerDelta{0};
    int32_t focusThreatDelta{0};
    int32_t skillBiasDelta{0};
    int32_t defendBiasDelta{0};
    std::string callout{}; // 可选首领战术喊话(去控制字符、UTF-8 安全截断 <= 96 字节)
};

// 对外部/慢脑传入指令执行严格清洗与限幅(幂等纯函数)。
[[nodiscard]] MonsterAiDirectorDirective SanitizeAndClampDirective(const MonsterAiDirectorDirective& raw);

// 清洗并按 UTF-8 码点边界安全截断战术喊话文本。
[[nodiscard]] std::string SanitizeDirectorCallout(std::string_view raw,
                                                  std::size_t maxBytes = kMaxDirectorCalloutBytes);

// 发给慢脑导演的脱敏局势摘要(只含公开可观测态势,绝不泄露玩家装备概率或秘密冷却)。
struct EnemyTargetTacticalDigest
{
    uint64_t actorId{0};
    bool isPlayer{true};
    uint32_t hpPermyriad{10000};
    bool controlled{false};
    uint32_t defendStreak{0};
    int32_t healerScore{0};
    int32_t damageScore{0};
};

struct MonsterAiTacticalSummary
{
    uint64_t battleId{0};
    uint32_t roundIndex{1};
    uint64_t bossActorId{0};
    uint32_t bossTableId{0};
    BossPhaseId bossPhase{BossPhaseId::kPhaseOpening};
    uint32_t bossHpPermyriad{10000};
    MonsterAiArchetype bossArchetype{MonsterAiArchetype::kBalanced};
    uint32_t aliveMonsterCount{0};
    uint32_t aliveEnemyCount{0};
    MonsterAiStance activeStance{MonsterAiStance::kNone};
    std::vector<uint32_t> bossSkillIds{};
    std::vector<EnemyTargetTacticalDigest> enemies{};
};

struct DungeonMonsterAiProfile
{
    uint32_t enrageHpPermyriad{6000};          // HP <= 60% 进入狂暴阶段
    uint32_t desperateHpPermyriad{3000};       // HP <= 30% 进入绝境阶段
    uint32_t emergencyDefendHpPermyriad{2500}; // 绝境且 HP <= 25% 允许触发带冷却的防御自保
    uint32_t defendCooldownRounds{3};          // 防御自保冷却回合数(tick 计数)
    // 可选为该怪物挂载的零耗蓝回合制技能 id(初始化时经 IsTurnBattleCastableSkill + LegacySkillManaCost 校验)。
    std::vector<uint32_t> monsterSkillIds{};
    combat_ai::LinearUtilityModel<kMonsterFeatureCount> utilityModel{};

    // 类玩家行为扩展参数(缺省全 0,保持既有基础训练配置与单测 100% 兼容)。
    MonsterAiArchetype archetype{MonsterAiArchetype::kBalanced};
    // Top-2 拟人不完美容差(万分比): 0 = 纯最高分; >0 表示次优候选落后幅度在此比例内且非斩杀时,
    // 按纯确定性哈希(seed, round, actorId)偶发切到次优招,打破机械感且零消耗引擎 RNG。
    uint32_t humanImperfectionPermyriad{0};
    int32_t healerHateWeight{0};     // 识别到近期频繁治疗/套盾辅核时的仇恨加权
    int32_t damageThreatWeight{0};   // 识别到近期高输出主核时的仇恨加权
    int32_t defendCounterPenalty{0}; // 识别到目标连续龟缩防御时的反制转火减权
    int32_t focusStickinessBonus{0}; // 维持当前集火目标(1~2 回合)的黏性加权,防神经质切目标
    int32_t squadAssistBonus{0};     // 响应首领同回合集火焦点的协同加权
    int32_t repeatSkillPenalty{0};   // 连续复读同一技能的降权(斩杀除外)
    int32_t lethalBonus{0};          // 预估可斩杀极残血目标的收割加权
};

struct MonsterActionCandidate
{
    BattleAction action{};
    uint32_t formationSlot{0};
    combat_ai::FeatureVec<kMonsterFeatureCount> features{};
    // 类玩家上下文特征(缺省全 0,老调用方无需填写)。
    int32_t targetHealerScore{0};   // 目标近期治疗/护盾强度(0..10000)
    int32_t targetDamageScore{0};   // 目标近期输出威胁强度(0..10000)
    uint32_t targetDefendStreak{0}; // 目标连续防御回合数
    bool isControlSkill{false};     // 本候选是否为控制技能
    bool likelyLethal{false};       // 目标处于极残血斩杀线(<= 18% HP)
};

struct MonsterDecisionInput
{
    uint32_t roundIndex{1};
    uint32_t selfHpPermyriad{10000};
    bool selfAlive{true};
    bool selfCanDefend{true};
    std::vector<MonsterActionCandidate> candidates{};

    // 拟人化与协同上下文(全确定性,缺省安全无副作用)。
    uint64_t decisionSeed{0}; // 引擎 seed ^ actorId,仅用于 Top-2 确定性哈希
    uint64_t squadFocusTargetId{0};
    std::map<uint64_t, uint32_t> plannedAttackersByTarget{};
    std::set<uint64_t> plannedControlTargets{};
    std::optional<MonsterAiDirectorDirective> activeDirective{};
};

// 用离线/单测对战样本训练副本怪物效用权重(纯确定性批量逻辑回归,零随机数)。
DungeonMonsterAiProfile TrainMonsterAiProfile(
    std::span<const combat_ai::PairwiseTrainingSample<kMonsterFeatureCount>> samples,
    const DungeonMonsterAiProfile& baseProfile = {},
    combat_ai::PairwiseTrainMetrics* outMetrics = nullptr);

// 内置默认副本 Boss 配置:由确定性训练器基于标准副本战术样本产出量化整数权重(保留纯确定性基线)。
DungeonMonsterAiProfile BuildTrainedDefaultMonsterAiProfile();

// 按性格画像构造类玩家副本 AI 配置(含记忆反制、小队协同、防复读与 Top-2 拟人微扰动)。
DungeonMonsterAiProfile BuildArchetypeMonsterAiProfile(MonsterAiArchetype archetype);

// 按怪物表 ID 与是否首领确定性分派玩家打法性格(无需改配置表即可让不同怪物性格分化)。
[[nodiscard]] MonsterAiArchetype SelectArchetypeForMonster(uint32_t monsterTableId, bool isBoss) noexcept;

// 直接为指定怪物生成完整的默认类玩家 AI 配置。
DungeonMonsterAiProfile BuildDefaultHumanLikeMonsterAiProfile(uint32_t monsterTableId, bool isBoss);

// 单只副本怪的运行期 AI 控制器(存放在 TurnBattleEngine::monsterAiControllers 有序 map 中)。
class DungeonMonsterAiController
{
public:
    explicit DungeonMonsterAiController(DungeonMonsterAiProfile profile);

    // 推进本回合 HFSM 阶段并执行共享行为树,返回选定的合法行动(无候选返回 std::nullopt)。
    std::optional<BattleAction> DecideAction(const MonsterDecisionInput& input);

    // 单位阵亡时触发 HFSM 死亡事件(事件冒泡至 Root -> Dead,退出 Combat 链)。
    void NotifyDead();

    [[nodiscard]] BossPhaseId CurrentPhase() const noexcept;
    [[nodiscard]] bool IsInCombat() const noexcept;
    [[nodiscard]] uint32_t CombatEnterCount() const noexcept { return phaseCtx.combatEnterCount; }
    [[nodiscard]] uint32_t CombatExitCount() const noexcept { return phaseCtx.combatExitCount; }
    [[nodiscard]] const DungeonMonsterAiProfile& Profile() const noexcept { return profile; }
    [[nodiscard]] uint64_t LastFocusTargetId() const noexcept { return lastFocusTargetId; }
    [[nodiscard]] uint32_t LastSkillId() const noexcept { return lastSkillId; }

private:
    enum class PhaseEvent : uint32_t
    {
        kDie = 1,
    };

    struct PhaseCtx
    {
        uint32_t selfHpPermyriad{10000};
        uint32_t enrageHpPermyriad{6000};
        uint32_t desperateHpPermyriad{3000};
        uint32_t combatEnterCount{0};
        uint32_t combatExitCount{0};
    };

    void InitPhaseHfsm();

    DungeonMonsterAiProfile profile{};
    PhaseCtx phaseCtx{};
    combat_ai::Hfsm<PhaseCtx, PhaseEvent> phaseHfsm{};
    combat_ai::BehaviorTreeState btState{};

    // 短期决策记忆(确定性,用于集火黏性与防技能机械复读)。
    uint64_t lastFocusTargetId{0};
    uint32_t focusStickyRounds{0};
    uint32_t lastSkillId{0};
    uint32_t repeatSkillStreak{0};
};

} // namespace turnbattle
