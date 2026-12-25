#pragma once

#include <algorithm>
#include <cstdint>

// 以弱胜强 V1：客观入场修为标尺（entry_power_score）与「束修破境」三档属性压制纯规则。
// 零 ECS / 零配置表单例 / 零 Protobuf 依赖，供 Scene（入场快照）与 TurnBattleEngine（开局折算与反杀评定）同源调用，便于独立单测。
// 设计文档：docs/design/growth-underdog-deeplink-and-coldstart-v1.md §2.1。
namespace underdog {

// 束修破境档位：0=常规 100%，1=束修一重 85%，2=束修二重 70%，3=束修三重 55%。
inline constexpr uint32_t kRestraintNone = 0u;
inline constexpr uint32_t kRestraintTier1 = 1u;
inline constexpr uint32_t kRestraintTier2 = 2u;
inline constexpr uint32_t kRestraintTier3 = 3u;
inline constexpr uint32_t kMaxRestraintTier = 3u;

// PVP 触发「以弱胜强 · 逆鳞反杀」战术徽记与名局榜准入的最低修为跨度百分比（12%）。
inline constexpr uint32_t kUnderdogReversalMinDeficitPct = 12u;

// PVP「以弱胜强神局」入榜最低穿戴正式装备槽数（8 槽全满防裸奔假赛）与最低完整回合数（4 回合）。
inline constexpr uint32_t kUnderdogFeaturedRequiredEquipSlots = 8u;
inline constexpr uint32_t kUnderdogFeaturedMinRounds = 4u;

inline constexpr bool IsValidRestraintTier(uint32_t tier) {
    return tier <= kMaxRestraintTier;
}

inline constexpr uint32_t RestraintScalePercent(uint32_t tier) {
    switch (tier) {
    case kRestraintTier1:
        return 85u;
    case kRestraintTier2:
        return 70u;
    case kRestraintTier3:
        return 55u;
    default:
        return 100u;
    }
}

// 按束修档位等比折算人物与灵宠的气血、双攻、防御（至少保留 1；速度不调用本函数，保留配速博弈）。
inline constexpr uint64_t ApplyRestraintStat(uint64_t rawValue, uint32_t tier) {
    if (rawValue == 0ULL) {
        return 0ULL;
    }
    const uint32_t pct = RestraintScalePercent(tier);
    if (pct >= 100u) {
        return rawValue;
    }
    const uint64_t scaled = (rawValue * static_cast<uint64_t>(pct)) / 100ULL;
    return scaled < 1ULL ? 1ULL : scaled;
}

// 同等级角色满槽白板基准分底线（防高等级大佬故意脱掉 7 件装备裸奔压低修为霸占 PVE《最低修为破关榜》）。
// 对齐当前属性单位基线（1 级基础约 800 分，85 级满槽白板底线约 7,520 分）。
inline constexpr uint32_t MinBaselinePowerForLevel(uint32_t level) {
    const uint32_t clampedLevel = std::clamp(level, 1u, 85u);
    return 720u + clampedLevel * 80u;
}

struct ActorPowerInputs {
    uint32_t level = 1u;
    uint64_t maxHealth = 0ULL;
    uint64_t physicalAttack = 0ULL;
    uint64_t magicAttack = 0ULL;
    uint64_t defense = 0ULL;
    uint64_t speed = 0ULL;
};

struct PetPowerInputs {
    bool present = false;
    uint64_t maxHealth = 0ULL;
    uint64_t physicalAttack = 0ULL;
    uint64_t magicAttack = 0ULL;
    uint64_t defense = 0ULL;
    uint64_t speed = 0ULL;
};

// 计算未加束修前的客观入场修为基准分（仅汇总面板有效三维与出战宠三维，技能与阵法选择不加分，换克制技能不虚增分数）。
// 注意：defense / speed 在仓库单位体系中为 ×12 放大后的整数（见 player-attribute-allocation.md §2.2），因此分别按 /12 折回同量纲。
inline constexpr uint32_t ComputeUnrestrainedEntryPower(const ActorPowerInputs& player,
                                                        const PetPowerInputs& pet) {
    const uint64_t mainAttack = std::max(player.physicalAttack, player.magicAttack);
    const uint64_t subAttack = std::min(player.physicalAttack, player.magicAttack);
    const uint64_t rawPlayerScore =
        (player.maxHealth / 8ULL) +
        (mainAttack * 2ULL) +
        (subAttack / 2ULL) +
        (player.defense / 6ULL) +
        (player.speed / 8ULL);

    const uint64_t floorScore = static_cast<uint64_t>(MinBaselinePowerForLevel(player.level));
    const uint64_t effectivePlayerScore = std::max(rawPlayerScore, floorScore);

    uint64_t petScore = 0ULL;
    if (pet.present) {
        const uint64_t petMainAtk = std::max(pet.physicalAttack, pet.magicAttack);
        petScore =
            (pet.maxHealth / 12ULL) +
            (petMainAtk * 3ULL / 2ULL) +
            (pet.defense / 10ULL) +
            (pet.speed / 12ULL);
    }

    const uint64_t total = effectivePlayerScore + petScore;
    if (total == 0ULL) {
        return 1u;
    }
    return total > 1000000000ULL ? 1000000000u : static_cast<uint32_t>(total);
}

inline constexpr uint32_t ApplyRestraintToPowerScore(uint32_t baseScore, uint32_t restraintTier) {
    if (baseScore == 0u) {
        return 0u;
    }
    const uint32_t pct = RestraintScalePercent(restraintTier);
    if (pct >= 100u) {
        return baseScore;
    }
    const uint64_t scaled = (static_cast<uint64_t>(baseScore) * static_cast<uint64_t>(pct)) / 100ULL;
    return scaled < 1ULL ? 1u : static_cast<uint32_t>(scaled);
}

// 计算本方低于敌方平均修为的反杀百分比：floor((opponentAvg - selfAvg) * 100 / opponentAvg)。
// 若本方不低于敌方或任一方为 0，返回 0。
inline constexpr uint32_t ComputeUnderdogDeficitPct(uint32_t selfAvgPower, uint32_t opponentAvgPower) {
    if (selfAvgPower == 0u || opponentAvgPower == 0u || selfAvgPower >= opponentAvgPower) {
        return 0u;
    }
    const uint64_t diff = static_cast<uint64_t>(opponentAvgPower - selfAvgPower);
    return static_cast<uint32_t>((diff * 100ULL) / static_cast<uint64_t>(opponentAvgPower));
}

inline constexpr bool QualifiesForUnderdogReversal(uint32_t selfAvgPower, uint32_t opponentAvgPower) {
    return ComputeUnderdogDeficitPct(selfAvgPower, opponentAvgPower) >= kUnderdogReversalMinDeficitPct;
}

}  // namespace underdog
