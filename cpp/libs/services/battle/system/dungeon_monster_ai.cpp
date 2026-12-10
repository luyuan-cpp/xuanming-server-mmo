#include "system/dungeon_monster_ai.h"

#include <algorithm>
#include <array>
#include <cctype>
#include <limits>
#include <utility>

namespace turnbattle
{
namespace
{

constexpr uint32_t kBbDefendCooldownReadyRound = 1;
constexpr int32_t kControlOverlapPenaltyWeight = 3500;
constexpr int32_t kPreferredTargetBonusWeight = 3000;
constexpr int32_t kOverFocusPenaltyWeight = 1800;
constexpr uint64_t kHumanImperfectionHashSalt = 0x48554D414E414931ULL;

constexpr std::array<std::string_view, static_cast<std::size_t>(MonsterAiArchetype::kCount)> kArchetypeNames{{
    "balanced",
    "assassin",
    "disruptor",
    "tactician",
    "berserker",
}};
static_assert(kArchetypeNames.size() == static_cast<std::size_t>(MonsterAiArchetype::kCount));

constexpr std::array<std::string_view, static_cast<std::size_t>(MonsterAiStance::kCount)> kStanceNames{{
    "none",
    "hunt_healer",
    "burst_low_hp",
    "disrupt_carry",
    "fortify",
    "pressure_all",
}};
static_assert(kStanceNames.size() == static_cast<std::size_t>(MonsterAiStance::kCount));

struct ArchetypeTuning
{
    uint32_t enrageHpPermyriad;
    uint32_t desperateHpPermyriad;
    uint32_t emergencyDefendHpPermyriad;
    uint32_t defendCooldownRounds;
    std::array<int32_t, kMonsterFeatureCount> featureWeightBoosts;
    uint32_t humanImperfectionPermyriad;
    int32_t healerHateWeight;
    int32_t damageThreatWeight;
    int32_t defendCounterPenalty;
    int32_t focusStickinessBonus;
    int32_t squadAssistBonus;
    int32_t repeatSkillPenalty;
    int32_t lethalBonus;
};

// 平铺常量表定义 5 种性格参数(无宏,与 MonsterAiArchetype 一一对应)。
constexpr std::array<ArchetypeTuning, static_cast<std::size_t>(MonsterAiArchetype::kCount)> kArchetypeTunings{{
    // kBalanced: 老手均衡型
    {6000, 3000, 2500, 3, {0, 0, 0, 0, 0, 0}, 1200, 2200, 1800, 1600, 1400, 1600, 1400, 3200},
    // kAssassin: 收割刺客型(重残血斩杀、高奶/脆皮点杀、偏少防御)
    {6500, 2800, 1800, 4, {2600, 400, 800, 600, 500, 1200}, 1000, 3000, 1600, 2000, 1800, 1400, 1200, 4500},
    // kDisruptor: 控场压迫型(强压未受控高速核与辅核)
    {6200, 3200, 2600, 3, {-400, 2800, 2600, 1400, 400, 1000}, 1400, 2600, 2400, 1800, 1200, 1500, 1800, 2800},
    // kTactician: 阵地博弈型(强记忆反制龟缩防御、高协同集火、较稳防御)
    {6500, 3500, 3000, 3, {800, 1200, 1400, 800, 800, 1000}, 1500, 3200, 2600, 2800, 2000, 2400, 2200, 3600},
    // kBerserker: 狂暴猛攻型(低血不怯战、重爆发技能、极少防御)
    {7000, 3500, 1200, 5, {1400, 0, 1200, 2200, 2000, 800}, 1800, 1400, 2200, 1000, 1200, 1200, 900, 3800},
}};
static_assert(kArchetypeTunings.size() == static_cast<std::size_t>(MonsterAiArchetype::kCount));

uint64_t SplitMix64(uint64_t x) noexcept
{
    x += 0x9E3779B97F4A7C15ULL;
    x = (x ^ (x >> 30)) * 0xBF58476D1CE4E5B9ULL;
    x = (x ^ (x >> 27)) * 0x94D049BB133111EBULL;
    return x ^ (x >> 31);
}

char ToLowerAscii(char c) noexcept
{
    return (c >= 'A' && c <= 'Z') ? static_cast<char>(c - 'A' + 'a') : c;
}

bool EqualsIgnoreCaseAscii(std::string_view a, std::string_view b) noexcept
{
    if (a.size() != b.size())
    {
        return false;
    }
    for (std::size_t i = 0; i < a.size(); ++i)
    {
        if (ToLowerAscii(a[i]) != ToLowerAscii(b[i]))
        {
            return false;
        }
    }
    return true;
}

// 行为树单次 Tick 上下文(使用 reference_wrapper 借用不可空输入,无裸指针成员)。
struct MonsterBtCtx
{
    std::reference_wrapper<const MonsterDecisionInput> input;
    std::reference_wrapper<const DungeonMonsterAiProfile> profile;
    BossPhaseId currentPhase{BossPhaseId::kPhaseOpening};
    uint64_t lastFocusTargetId{0};
    uint32_t focusStickyRounds{0};
    uint32_t lastSkillId{0};
    uint32_t repeatSkillStreak{0};
    std::optional<BattleAction> selectedAction{};
};

constexpr combat_ai::HfsmStateId ToId(BossPhaseId id) noexcept
{
    return static_cast<combat_ai::HfsmStateId>(id);
}

struct CandidateKey
{
    int64_t score{0};
    uint32_t formationSlot{0};
    uint64_t targetId{0};
    uint32_t actionId{0};
};

bool IsBetterCandidate(const CandidateKey& lhs, const CandidateKey& rhs) noexcept
{
    if (lhs.score != rhs.score)
    {
        return lhs.score > rhs.score;
    }
    if (lhs.formationSlot != rhs.formationSlot)
    {
        return lhs.formationSlot < rhs.formationSlot;
    }
    if (lhs.targetId != rhs.targetId)
    {
        return lhs.targetId < rhs.targetId;
    }
    return lhs.actionId < rhs.actionId;
}

struct EffectiveDirectiveModifiers
{
    int32_t lowHpDelta{0};
    int32_t healerDelta{0};
    int32_t threatDelta{0};
    int32_t uncontrolledDelta{0};
    int32_t skillDelta{0};
    int32_t defendBiasDelta{0};
    uint64_t preferredTargetId{0};
};

EffectiveDirectiveModifiers BuildDirectiveModifiers(const std::optional<MonsterAiDirectorDirective>& optDirective) noexcept
{
    EffectiveDirectiveModifiers mods{};
    if (!optDirective.has_value())
    {
        return mods;
    }
    const auto& d = *optDirective;
    int32_t stanceLowHp = 0;
    int32_t stanceHealer = 0;
    int32_t stanceThreat = 0;
    int32_t stanceUncontrolled = 0;
    int32_t stanceSkill = 0;
    int32_t stanceDefend = 0;

    switch (d.stance)
    {
    case MonsterAiStance::kHuntHealer:
        stanceHealer = 2500;
        break;
    case MonsterAiStance::kBurstLowHp:
        stanceLowHp = 2500;
        break;
    case MonsterAiStance::kDisruptCarry:
        stanceThreat = 2000;
        stanceUncontrolled = 2000;
        break;
    case MonsterAiStance::kFortify:
        stanceDefend = 1500;
        break;
    case MonsterAiStance::kPressureAll:
        stanceSkill = 2000;
        break;
    case MonsterAiStance::kNone:
    case MonsterAiStance::kCount:
        break;
    }

    // 姿态预设与显式补丁叠加后再做二次限幅,避免外部 JSON 双重放大破坏数值护栏。
    constexpr int32_t kCombinedCap = kMaxDirectorWeightDelta + 2500;
    mods.lowHpDelta = std::clamp(stanceLowHp + d.focusLowHpDelta, -kCombinedCap, kCombinedCap);
    mods.healerDelta = std::clamp(stanceHealer + d.focusHealerDelta, -kCombinedCap, kCombinedCap);
    mods.threatDelta = std::clamp(stanceThreat + d.focusThreatDelta, -kCombinedCap, kCombinedCap);
    mods.uncontrolledDelta = std::clamp(stanceUncontrolled, -kCombinedCap, kCombinedCap);
    mods.skillDelta = std::clamp(stanceSkill + d.skillBiasDelta, -kCombinedCap, kCombinedCap);
    mods.defendBiasDelta = std::clamp(stanceDefend + d.defendBiasDelta, -kCombinedCap, kCombinedCap);
    mods.preferredTargetId = d.preferredTargetId;
    return mods;
}

int64_t EvaluateCandidateScore(const MonsterBtCtx& ctx,
                               const MonsterActionCandidate& cand,
                               int32_t phaseUrgency,
                               const EffectiveDirectiveModifiers& mods) noexcept
{
    const auto& in = ctx.input.get();
    const auto& prof = ctx.profile.get();

    combat_ai::FeatureVec<kMonsterFeatureCount> features = cand.features;
    features[kFeaturePhaseUrgency] = phaseUrgency;
    int64_t score = prof.utilityModel.Score(features);

    const bool isSkill = cand.action.action_type() == BATTLE_ACTION_SKILL;
    const uint64_t targetId = cand.action.target_id();
    const uint32_t skillId = isSkill ? cand.action.skill_table_id() : 0u;

    // 1. 慢脑姿态与权重补丁(沿用万分比特征乘法口径)
    score += static_cast<int64_t>(mods.lowHpDelta) * static_cast<int64_t>(features[kFeatureTargetMissingHp]);
    score += static_cast<int64_t>(mods.uncontrolledDelta) * static_cast<int64_t>(features[kFeatureTargetUncontrolled]);
    score += static_cast<int64_t>(mods.threatDelta) * static_cast<int64_t>(features[kFeatureTargetThreat]);
    score += static_cast<int64_t>(mods.skillDelta) * static_cast<int64_t>(features[kFeatureIsSkill]);

    // 2. 短期记忆反套路: 识别持续奶妈/辅核与近期高输出主核
    const int32_t effectiveHealerWeight = prof.healerHateWeight + mods.healerDelta;
    if (effectiveHealerWeight != 0 && cand.targetHealerScore > 0)
    {
        score += static_cast<int64_t>(effectiveHealerWeight) * static_cast<int64_t>(cand.targetHealerScore);
    }
    const int32_t effectiveDamageWeight = prof.damageThreatWeight + mods.threatDelta;
    if (effectiveDamageWeight != 0 && cand.targetDamageScore > 0)
    {
        score += static_cast<int64_t>(effectiveDamageWeight) * static_cast<int64_t>(cand.targetDamageScore);
    }

    // 3. 反制连续龟缩防御: 对方连续防御时大幅降低高价值技能浪费,引导转火或普攻试探
    if (prof.defendCounterPenalty > 0 && cand.targetDefendStreak > 0 && !cand.likelyLethal)
    {
        const int64_t streak = static_cast<int64_t>(std::min<uint32_t>(cand.targetDefendStreak, 3u));
        const int64_t actionFactor = isSkill ? 5000 : 2500;
        score -= static_cast<int64_t>(prof.defendCounterPenalty) * streak * actionFactor;
    }

    // 4. 集火目标黏性(最多连续维持 2 回合,避免帧间/回合间神经质乱切目标)
    if (prof.focusStickinessBonus > 0 && targetId != 0 &&
        targetId == ctx.lastFocusTargetId && ctx.focusStickyRounds < 2u)
    {
        score += static_cast<int64_t>(prof.focusStickinessBonus) * combat_ai::kUtilityScale;
    }

    // 5. 小队协同黑板: 配合首领集火焦点、避免 3+ 怪无脑溢出、避免同回合重叠交控
    if (prof.squadAssistBonus > 0 && targetId != 0)
    {
        const auto plannedIt = in.plannedAttackersByTarget.find(targetId);
        const uint32_t alreadyPlanned = (plannedIt != in.plannedAttackersByTarget.end()) ? plannedIt->second : 0u;
        if (in.squadFocusTargetId != 0 && targetId == in.squadFocusTargetId && alreadyPlanned < 2u)
        {
            score += static_cast<int64_t>(prof.squadAssistBonus) * combat_ai::kUtilityScale;
        }
        else if (alreadyPlanned >= 2u && !cand.likelyLethal)
        {
            score -= static_cast<int64_t>(kOverFocusPenaltyWeight) * combat_ai::kUtilityScale;
        }
    }
    if (cand.isControlSkill && targetId != 0 && in.plannedControlTargets.contains(targetId))
    {
        score -= static_cast<int64_t>(kControlOverlapPenaltyWeight) * combat_ai::kUtilityScale;
    }

    // 6. 防技能机械复读(斩杀收割不降权)
    if (prof.repeatSkillPenalty > 0 && isSkill && skillId != 0 &&
        skillId == ctx.lastSkillId && ctx.repeatSkillStreak > 0 && !cand.likelyLethal)
    {
        const int64_t streak = static_cast<int64_t>(std::min<uint32_t>(ctx.repeatSkillStreak, 3u));
        score -= static_cast<int64_t>(prof.repeatSkillPenalty) * streak * 5000;
    }

    // 7. 极残血斩杀收割加权
    if (prof.lethalBonus > 0 && cand.likelyLethal)
    {
        score += static_cast<int64_t>(prof.lethalBonus) * combat_ai::kUtilityScale;
    }

    // 8. 慢脑显式点名集火建议(有界加分,不强压斩杀或违背合法性)
    if (mods.preferredTargetId != 0 && targetId == mods.preferredTargetId)
    {
        score += static_cast<int64_t>(kPreferredTargetBonusWeight) * combat_ai::kUtilityScale;
    }

    return score;
}

// 全进程共享的一份不可变副本怪物行为树定义:
//   ReactiveSelector
//     1) 绝境防御分支: Desperate 阶段 && HP <= effectiveEmergencyDefendHp && 冷却就绪 -> DEFEND
//     2) 效用选招分支: 合成基础效用分 + 类玩家战术修正,带可控 Top-2 确定性微扰动
const combat_ai::BehaviorTreeDef<MonsterBtCtx>& SharedDungeonMonsterTree()
{
    static const combat_ai::BehaviorTreeDef<MonsterBtCtx> kTree = [] {
        combat_ai::BehaviorTreeBuilder<MonsterBtCtx> b;

        const auto desperateSurvival = b.Sequence({
            b.Condition([](const MonsterBtCtx& ctx, const combat_ai::Blackboard& bb) {
                const auto& in = ctx.input.get();
                const auto& prof = ctx.profile.get();
                if (!in.selfCanDefend || ctx.currentPhase != BossPhaseId::kPhaseDesperate)
                {
                    return false;
                }
                const auto mods = BuildDirectiveModifiers(in.activeDirective);
                // 慢脑防守倾向可适度上/下调绝境防御血线(限幅 [0, 5000])
                const int64_t adjustedThreshold = std::clamp<int64_t>(
                    static_cast<int64_t>(prof.emergencyDefendHpPermyriad) + mods.defendBiasDelta / 2,
                    0, 5000);
                if (static_cast<int64_t>(in.selfHpPermyriad) > adjustedThreshold)
                {
                    return false;
                }
                const uint64_t readyRound = bb.GetOr<uint64_t>(kBbDefendCooldownReadyRound, 0);
                return static_cast<uint64_t>(in.roundIndex) >= readyRound;
            }),
            b.Action([](MonsterBtCtx& ctx, combat_ai::Blackboard& bb) {
                const auto& in = ctx.input.get();
                const auto& prof = ctx.profile.get();
                const auto mods = BuildDirectiveModifiers(in.activeDirective);
                uint32_t cooldown = prof.defendCooldownRounds;
                if (mods.defendBiasDelta >= 1500 && cooldown > 1u)
                {
                    --cooldown;
                }
                BattleAction defend;
                defend.set_action_type(BATTLE_ACTION_DEFEND);
                defend.set_target_id(0);
                ctx.selectedAction = std::move(defend);
                bb.Set<uint64_t>(kBbDefendCooldownReadyRound,
                                 static_cast<uint64_t>(in.roundIndex) + cooldown);
                return combat_ai::BtStatus::kSuccess;
            }),
        });

        const auto utilityDecision = b.Action([](MonsterBtCtx& ctx, combat_ai::Blackboard&) {
            const auto& in = ctx.input.get();
            const auto& prof = ctx.profile.get();
            if (in.candidates.empty())
            {
                return combat_ai::BtStatus::kFailure;
            }
            const int32_t phaseUrgency =
                (ctx.currentPhase == BossPhaseId::kPhaseDesperate)
                    ? combat_ai::kUtilityScale
                    : (ctx.currentPhase == BossPhaseId::kPhaseEnrage ? (combat_ai::kUtilityScale / 2) : 0);
            const auto mods = BuildDirectiveModifiers(in.activeDirective);

            std::size_t bestIdx = 0;
            CandidateKey bestKey{};
            bool hasSecond = false;
            std::size_t secondIdx = 0;
            CandidateKey secondKey{};

            for (std::size_t i = 0; i < in.candidates.size(); ++i)
            {
                const auto& cand = in.candidates[i];
                CandidateKey key;
                key.score = EvaluateCandidateScore(ctx, cand, phaseUrgency, mods);
                key.formationSlot = cand.formationSlot;
                key.targetId = cand.action.target_id();
                key.actionId = cand.action.action_type() == BATTLE_ACTION_SKILL
                                   ? cand.action.skill_table_id()
                                   : static_cast<uint32_t>(cand.action.action_type());

                if (i == 0)
                {
                    bestIdx = 0;
                    bestKey = key;
                }
                else if (IsBetterCandidate(key, bestKey))
                {
                    secondIdx = bestIdx;
                    secondKey = bestKey;
                    hasSecond = true;
                    bestIdx = i;
                    bestKey = key;
                }
                else if (!hasSecond || IsBetterCandidate(key, secondKey))
                {
                    secondIdx = i;
                    secondKey = key;
                    hasSecond = true;
                }
            }

            std::size_t chosenIdx = bestIdx;
            // 可控拟人不完美: 仅在次优解与最优解接近且最优解非斩杀时,用确定性种子哈希偶发改选次优招。
            if (hasSecond && prof.humanImperfectionPermyriad > 0 && !in.candidates[bestIdx].likelyLethal &&
                bestKey.score > 0 && secondKey.score > 0)
            {
                const int64_t gap = bestKey.score - secondKey.score;
                const uint32_t marginPermyriad = std::min<uint32_t>(prof.humanImperfectionPermyriad, 3500u);
                const int64_t allowedGap = (bestKey.score / combat_ai::kUtilityScale) * marginPermyriad;
                if (gap >= 0 && gap <= allowedGap)
                {
                    const uint64_t roll = SplitMix64(
                        in.decisionSeed ^
                        (static_cast<uint64_t>(in.roundIndex) << 32) ^
                        kHumanImperfectionHashSalt) %
                        static_cast<uint64_t>(combat_ai::kUtilityScale);
                    if (roll < marginPermyriad)
                    {
                        chosenIdx = secondIdx;
                    }
                }
            }

            ctx.selectedAction = in.candidates[chosenIdx].action;
            return combat_ai::BtStatus::kSuccess;
        });

        const auto root = b.ReactiveSelector({desperateSurvival, utilityDecision});
        auto built = b.Build(root);
        return std::move(*built);
    }();
    return kTree;
}

} // namespace

std::string_view MonsterAiArchetypeName(MonsterAiArchetype archetype) noexcept
{
    const auto idx = static_cast<std::size_t>(archetype);
    return idx < kArchetypeNames.size() ? kArchetypeNames[idx] : std::string_view("balanced");
}

std::string_view MonsterAiStanceName(MonsterAiStance stance) noexcept
{
    const auto idx = static_cast<std::size_t>(stance);
    return idx < kStanceNames.size() ? kStanceNames[idx] : std::string_view("none");
}

std::optional<MonsterAiStance> ParseMonsterAiStance(std::string_view text) noexcept
{
    for (std::size_t i = 0; i < kStanceNames.size(); ++i)
    {
        if (EqualsIgnoreCaseAscii(text, kStanceNames[i]))
        {
            return static_cast<MonsterAiStance>(i);
        }
    }
    return std::nullopt;
}

std::string_view BossPhaseName(BossPhaseId phase) noexcept
{
    switch (phase)
    {
    case BossPhaseId::kPhaseOpening:
        return "opening";
    case BossPhaseId::kPhaseEnrage:
        return "enrage";
    case BossPhaseId::kPhaseDesperate:
        return "desperate";
    case BossPhaseId::kDead:
        return "dead";
    case BossPhaseId::kCombat:
        return "combat";
    case BossPhaseId::kRoot:
    default:
        return "root";
    }
}

std::string SanitizeDirectorCallout(std::string_view raw, std::size_t maxBytes)
{
    std::string cleaned;
    cleaned.reserve(std::min(raw.size(), maxBytes));
    bool lastSpace = true;
    for (const char ch : raw)
    {
        const auto byte = static_cast<unsigned char>(ch);
        if (byte == '\r' || byte == '\n' || byte == '\t' || byte == ' ')
        {
            if (!lastSpace)
            {
                cleaned.push_back(' ');
                lastSpace = true;
            }
            continue;
        }
        if (byte < 0x20 || byte == 0x7F)
        {
            continue;
        }
        cleaned.push_back(ch);
        lastSpace = false;
    }
    while (!cleaned.empty() && cleaned.back() == ' ')
    {
        cleaned.pop_back();
    }
    if (cleaned.size() <= maxBytes)
    {
        return cleaned;
    }
    // 按 UTF-8 码点边界安全截断,避免切在多字节中文字符中间导致客户端或 Protobuf UTF-8 校验失败。
    std::size_t cut = maxBytes;
    while (cut > 0 && (static_cast<unsigned char>(cleaned[cut]) & 0xC0u) == 0x80u)
    {
        --cut;
    }
    cleaned.resize(cut);
    while (!cleaned.empty() && cleaned.back() == ' ')
    {
        cleaned.pop_back();
    }
    return cleaned;
}

MonsterAiDirectorDirective SanitizeAndClampDirective(const MonsterAiDirectorDirective& raw)
{
    MonsterAiDirectorDirective out = raw;
    out.ttlRounds = std::clamp(raw.ttlRounds, kMinDirectorTtlRounds, kMaxDirectorTtlRounds);
    if (static_cast<std::size_t>(out.stance) >= static_cast<std::size_t>(MonsterAiStance::kCount))
    {
        out.stance = MonsterAiStance::kNone;
    }
    out.focusLowHpDelta = std::clamp(raw.focusLowHpDelta, -kMaxDirectorWeightDelta, kMaxDirectorWeightDelta);
    out.focusHealerDelta = std::clamp(raw.focusHealerDelta, -kMaxDirectorWeightDelta, kMaxDirectorWeightDelta);
    out.focusThreatDelta = std::clamp(raw.focusThreatDelta, -kMaxDirectorWeightDelta, kMaxDirectorWeightDelta);
    out.skillBiasDelta = std::clamp(raw.skillBiasDelta, -kMaxDirectorWeightDelta, kMaxDirectorWeightDelta);
    out.defendBiasDelta = std::clamp(raw.defendBiasDelta, -kMaxDirectorWeightDelta, kMaxDirectorWeightDelta);
    out.callout = SanitizeDirectorCallout(raw.callout, kMaxDirectorCalloutBytes);
    return out;
}

DungeonMonsterAiProfile TrainMonsterAiProfile(
    std::span<const combat_ai::PairwiseTrainingSample<kMonsterFeatureCount>> samples,
    const DungeonMonsterAiProfile& baseProfile,
    combat_ai::PairwiseTrainMetrics* outMetrics)
{
    DungeonMonsterAiProfile result = baseProfile;
    result.utilityModel = combat_ai::TrainPairwiseLinearModel<kMonsterFeatureCount>(samples, {}, outMetrics);
    return result;
}

DungeonMonsterAiProfile BuildTrainedDefaultMonsterAiProfile()
{
    // 标准副本战术偏好样本(顺序: 残血度 / 未被控 / 威胁度 / 技能优先 / 阶段紧迫 / 目标是玩家):
    // 1) 优先用技能集火残血且未受控的高威胁玩家;
    // 2) 同条件下优先攻击玩家而非宠物;
    // 3) 狂暴/绝境阶段更倾向释放技能抢伤害。
    static const std::array<combat_ai::PairwiseTrainingSample<kMonsterFeatureCount>, 8> kDefaultSamples{{
        {{8000, 10000, 8000, 10000, 5000, 10000}, {1000, 0, 2000, 0, 0, 3000}, 1.0},
        {{7500, 10000, 6000, 10000, 5000, 10000}, {7500, 10000, 6000, 0, 5000, 10000}, 1.0},
        {{9000, 10000, 5000, 0, 0, 10000}, {1500, 10000, 5000, 0, 0, 10000}, 1.0},
        {{4000, 10000, 9000, 10000, 5000, 10000}, {4000, 0, 3000, 10000, 5000, 10000}, 1.0},
        {{5000, 10000, 7000, 0, 0, 10000}, {5000, 10000, 7000, 0, 0, 3000}, 1.0},
        {{6500, 10000, 7500, 10000, 10000, 10000}, {2000, 0, 4000, 0, 10000, 10000}, 1.0},
        {{3000, 10000, 8500, 10000, 5000, 10000}, {3000, 10000, 2000, 10000, 5000, 10000}, 1.0},
        {{8500, 0, 6000, 10000, 10000, 10000}, {1000, 10000, 2000, 0, 0, 3000}, 1.0},
    }};
    return TrainMonsterAiProfile(kDefaultSamples);
}

DungeonMonsterAiProfile BuildArchetypeMonsterAiProfile(MonsterAiArchetype archetype)
{
    const auto idx = static_cast<std::size_t>(archetype) < static_cast<std::size_t>(MonsterAiArchetype::kCount)
                         ? static_cast<std::size_t>(archetype)
                         : 0u;
    const auto& tuning = kArchetypeTunings[idx];

    DungeonMonsterAiProfile profile = BuildTrainedDefaultMonsterAiProfile();
    profile.archetype = static_cast<MonsterAiArchetype>(idx);
    profile.enrageHpPermyriad = tuning.enrageHpPermyriad;
    profile.desperateHpPermyriad = tuning.desperateHpPermyriad;
    profile.emergencyDefendHpPermyriad = tuning.emergencyDefendHpPermyriad;
    profile.defendCooldownRounds = tuning.defendCooldownRounds;
    for (std::size_t i = 0; i < kMonsterFeatureCount; ++i)
    {
        profile.utilityModel.weights[i] += tuning.featureWeightBoosts[i];
    }
    profile.humanImperfectionPermyriad = tuning.humanImperfectionPermyriad;
    profile.healerHateWeight = tuning.healerHateWeight;
    profile.damageThreatWeight = tuning.damageThreatWeight;
    profile.defendCounterPenalty = tuning.defendCounterPenalty;
    profile.focusStickinessBonus = tuning.focusStickinessBonus;
    profile.squadAssistBonus = tuning.squadAssistBonus;
    profile.repeatSkillPenalty = tuning.repeatSkillPenalty;
    profile.lethalBonus = tuning.lethalBonus;
    return profile;
}

MonsterAiArchetype SelectArchetypeForMonster(uint32_t monsterTableId, bool isBoss) noexcept
{
    if (isBoss)
    {
        // 首领从 4 种鲜明打法性格里确定性分配,避免千篇一律。
        constexpr std::array<MonsterAiArchetype, 4> kBossPool{{
            MonsterAiArchetype::kTactician,
            MonsterAiArchetype::kAssassin,
            MonsterAiArchetype::kDisruptor,
            MonsterAiArchetype::kBerserker,
        }};
        return kBossPool[monsterTableId % kBossPool.size()];
    }
    constexpr std::array<MonsterAiArchetype, 5> kMinionPool{{
        MonsterAiArchetype::kBalanced,
        MonsterAiArchetype::kAssassin,
        MonsterAiArchetype::kDisruptor,
        MonsterAiArchetype::kTactician,
        MonsterAiArchetype::kBerserker,
    }};
    return kMinionPool[monsterTableId % kMinionPool.size()];
}

DungeonMonsterAiProfile BuildDefaultHumanLikeMonsterAiProfile(uint32_t monsterTableId, bool isBoss)
{
    return BuildArchetypeMonsterAiProfile(SelectArchetypeForMonster(monsterTableId, isBoss));
}

DungeonMonsterAiController::DungeonMonsterAiController(DungeonMonsterAiProfile profile)
    : profile(std::move(profile))
    , btState(SharedDungeonMonsterTree().CreateState())
{
    phaseCtx.enrageHpPermyriad = this->profile.enrageHpPermyriad;
    phaseCtx.desperateHpPermyriad = this->profile.desperateHpPermyriad;
    InitPhaseHfsm();
}

void DungeonMonsterAiController::InitPhaseHfsm()
{
    phaseHfsm.AddState(
        ToId(BossPhaseId::kRoot),
        {
            .parent = combat_ai::kInvalidHfsmState,
            .initialChild = ToId(BossPhaseId::kCombat),
            .onEvent = [](const PhaseEvent& ev, PhaseCtx&) {
                return ev == PhaseEvent::kDie
                           ? combat_ai::HfsmEventOutcome::TransitionTo(ToId(BossPhaseId::kDead))
                           : combat_ai::HfsmEventOutcome::Ignored();
            },
        });

    phaseHfsm.AddState(
        ToId(BossPhaseId::kCombat),
        {
            .parent = ToId(BossPhaseId::kRoot),
            .initialChild = ToId(BossPhaseId::kPhaseOpening),
            .onEnter = [](PhaseCtx& ctx) { ++ctx.combatEnterCount; },
            .onExit = [](PhaseCtx& ctx) { ++ctx.combatExitCount; },
        });

    phaseHfsm.AddState(
        ToId(BossPhaseId::kPhaseOpening),
        {
            .parent = ToId(BossPhaseId::kCombat),
            .onUpdate = [](PhaseCtx& ctx, uint32_t) -> std::optional<combat_ai::HfsmStateId> {
                if (ctx.selfHpPermyriad <= ctx.desperateHpPermyriad)
                {
                    return ToId(BossPhaseId::kPhaseDesperate);
                }
                if (ctx.selfHpPermyriad <= ctx.enrageHpPermyriad)
                {
                    return ToId(BossPhaseId::kPhaseEnrage);
                }
                return std::nullopt;
            },
        });

    phaseHfsm.AddState(
        ToId(BossPhaseId::kPhaseEnrage),
        {
            .parent = ToId(BossPhaseId::kCombat),
            .onUpdate = [](PhaseCtx& ctx, uint32_t) -> std::optional<combat_ai::HfsmStateId> {
                if (ctx.selfHpPermyriad <= ctx.desperateHpPermyriad)
                {
                    return ToId(BossPhaseId::kPhaseDesperate);
                }
                return std::nullopt;
            },
        });

    phaseHfsm.AddState(
        ToId(BossPhaseId::kPhaseDesperate),
        {
            .parent = ToId(BossPhaseId::kCombat),
        });

    phaseHfsm.AddState(
        ToId(BossPhaseId::kDead),
        {
            .parent = ToId(BossPhaseId::kRoot),
        });

    phaseHfsm.Start(ToId(BossPhaseId::kRoot), phaseCtx);
}

std::optional<BattleAction> DungeonMonsterAiController::DecideAction(const MonsterDecisionInput& input)
{
    if (!input.selfAlive)
    {
        NotifyDead();
        return std::nullopt;
    }

    phaseCtx.selfHpPermyriad = input.selfHpPermyriad;
    phaseHfsm.Update(phaseCtx, 1);

    MonsterBtCtx btCtx{
        std::cref(input),
        std::cref(profile),
        CurrentPhase(),
        lastFocusTargetId,
        focusStickyRounds,
        lastSkillId,
        repeatSkillStreak,
        std::nullopt,
    };
    const combat_ai::BtStatus status = SharedDungeonMonsterTree().Tick(btCtx, btState);
    if (status != combat_ai::BtStatus::kSuccess || !btCtx.selectedAction.has_value())
    {
        return std::nullopt;
    }

    // 确定性更新短期记忆: 记录连续集火黏性与技能复读计数。
    const BattleAction& chosen = *btCtx.selectedAction;
    if (chosen.target_id() != 0)
    {
        if (chosen.target_id() == lastFocusTargetId)
        {
            ++focusStickyRounds;
        }
        else
        {
            lastFocusTargetId = chosen.target_id();
            focusStickyRounds = 1;
        }
    }
    if (chosen.action_type() == BATTLE_ACTION_SKILL && chosen.skill_table_id() != 0)
    {
        if (chosen.skill_table_id() == lastSkillId)
        {
            ++repeatSkillStreak;
        }
        else
        {
            lastSkillId = chosen.skill_table_id();
            repeatSkillStreak = 1;
        }
    }
    else
    {
        lastSkillId = 0;
        repeatSkillStreak = 0;
    }
    return btCtx.selectedAction;
}

void DungeonMonsterAiController::NotifyDead()
{
    if (phaseHfsm.Started() && CurrentPhase() != BossPhaseId::kDead)
    {
        phaseHfsm.Dispatch(PhaseEvent::kDie, phaseCtx);
    }
}

BossPhaseId DungeonMonsterAiController::CurrentPhase() const noexcept
{
    return static_cast<BossPhaseId>(phaseHfsm.CurrentLeaf());
}

bool DungeonMonsterAiController::IsInCombat() const noexcept
{
    return phaseHfsm.IsInState(ToId(BossPhaseId::kCombat));
}

} // namespace turnbattle
