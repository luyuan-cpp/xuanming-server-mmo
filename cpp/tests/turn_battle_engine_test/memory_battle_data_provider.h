#pragma once
#include <map>
#include <string>
#include <vector>

#include "data/battle_data_provider.h"

// 单测用内存数据供给:直接喂内存表行,隔离 Excel 数据与表管理器加载流程。
// 行指针指向 std::map 节点(节点稳定),生命周期覆盖整个测试用例。
//
// 表达式类(伤害/回血/附加伤害)在单测里退化为固定数值表:
// 生产实现的两步表达式调用(SetDamageParam+GetDamage)由 TableBattleDataProvider 覆盖,
// 引擎侧只关心求值结果。

class MemoryBattleDataProvider final : public turnbattle::BattleDataProvider {
public:
    // ---- 数据装配(测试用例在 Initialize 前填好) ----

    SkillTable& AddSkill(uint32_t skillTableId) {
        auto& row = skillRows[skillTableId];
        row.set_id(skillTableId);
        return row;
    }

    BuffTable& AddBuff(uint32_t buffTableId) {
        auto& row = buffRows[buffTableId];
        row.set_id(buffTableId);
        return row;
    }

    SkillPermissionTable& AddSkillPermission(uint32_t combatStateId) {
        auto& row = permissionRows[combatStateId];
        row.set_id(combatStateId);
        return row;
    }

    DungeonTable& AddDungeon(uint32_t dungeonTableId) {
        auto& row = dungeonRows[dungeonTableId];
        row.set_id(dungeonTableId);
        return row;
    }

    BattleRewardProfile& AddBattleReward(uint32_t battleConfigId, const std::string& strategyKey = "") {
        auto& row = rewardProfiles[{battleConfigId, strategyKey}];
        row.set_battle_config_id(battleConfigId);
        row.set_strategy_key(strategyKey);
        return row;
    }

    void ClearBattleRewards() { rewardProfiles.clear(); }

    PetTable& AddPet(uint32_t id) { auto& row = petRows[id]; row.set_id(id); return row; }
    const PetTable* FindPet(uint32_t id) const override {
        const auto it = petRows.find(id);
        return it == petRows.end() ? nullptr : &it->second;
    }

    MonsterTable& AddMonster(uint32_t monsterTableId) {
        auto& row = monsterRows[monsterTableId];
        row.set_id(monsterTableId);
        return row;
    }

    // 战斗道具行:battle_usable / battle_heal_hp / battle_heal_mp 三列由用例自己填
    ItemTable& AddItem(uint32_t itemTableId) {
        auto& row = itemRows[itemTableId];
        row.set_id(itemTableId);
        return row;
    }

    void SetCooldownMs(uint32_t cooldownTableId, uint64_t durationMs) {
        cooldownDurations[cooldownTableId] = durationMs;
    }

    void SetDungeonMonsters(uint32_t dungeonTableId, std::vector<uint32_t> monsterIds) {
        dungeonMonsterIds[dungeonTableId] = std::move(monsterIds);
    }

    // 怪物只数随人数放大的口径(见 BattleDataProvider::GetDungeonMonstersPerPlayer)。
    // **缺省 0 = 怪物组原样生成**,与生产实现(返回怪物组只数 = 每人一整组)不同:
    // 既有用例都是"手写怪物组 + 手算回合数 / 奖励",让它们跟着人数变会把断言全部作废。
    // 生产口径由 table_battle_data_provider_test.cpp 的契约用例钉住。
    void SetDungeonMonstersPerPlayer(uint32_t dungeonTableId, uint32_t monstersPerPlayer) {
        dungeonMonstersPerPlayer[dungeonTableId] = monstersPerPlayer;
    }

    void SetSkillDamage(uint32_t skillTableId, double damage) {
        skillDamageValues[skillTableId] = damage;
    }

    // 可选:让某个技能的伤害随引擎传来的等级参数线性增长(伤害 = 固定值 + 每级增量 × 等级参数)。
    // 用来验证「所有技能上升」确实抬高了技能伤害表达式的等级参数。
    // 没设过的技能沿用固定数值、忽略等级参数,所以既有用例的数值不受影响。
    void SetSkillDamagePerLevel(uint32_t skillTableId, double damagePerLevel) {
        skillDamagePerLevel[skillTableId] = damagePerLevel;
    }

    // 引擎最近一次求技能伤害时传进来的等级参数(还没求过为 0)
    double LastSkillDamageLevel() const { return lastSkillDamageLevel; }

    void SetBuffRegen(uint32_t buffTableId, double regen) {
        buffRegenValues[buffTableId] = regen;
    }

    void SetBuffBonusDamage(uint32_t buffTableId, double bonus) {
        buffBonusValues[buffTableId] = bonus;
    }

    // ---- BattleDataProvider 实现 ----

    const SkillTable* FindSkill(uint32_t skillTableId) const override {
        const auto it = skillRows.find(skillTableId);
        return it == skillRows.end() ? nullptr : &it->second;
    }

    std::vector<uint32_t> GetBanEligibleSkillIds(uint32_t activeSeasonId) const override {
        std::vector<uint32_t> ids;
        for (const auto& [skillId, row] : skillRows) {
            if (row.battle_model() != 1u || row.ability_kind() != 1u ||
                row.ban_pool_category() < 1u || row.ban_pool_category() > 4u) {
                continue;
            }
            if (row.season_id() != 0u && (activeSeasonId == 0u || row.season_id() != activeSeasonId)) {
                continue;
            }
            ids.push_back(skillId);
        }
        return ids;
    }

    std::vector<uint32_t> GetCloneEligibleSkillIds(uint32_t activeSeasonId,
                                                   uint32_t requiredPoolMask) const override {
        std::vector<uint32_t> ids;
        if (requiredPoolMask == 0u) {
            return ids;
        }
        for (const auto& [skillId, row] : skillRows) {
            if (row.battle_model() != 1u || row.ability_kind() != 1u || (row.caster_mask() & 1u) == 0u ||
                row.max_battle_uses() > 0u || row.health_cost_mode() > 0u ||
                (row.clone_pool_mask() & requiredPoolMask) != requiredPoolMask) {
                continue;
            }
            if (row.season_id() != 0u && (activeSeasonId == 0u || row.season_id() != activeSeasonId)) {
                continue;
            }
            ids.push_back(skillId);
        }
        return ids;
    }

    const BuffTable* FindBuff(uint32_t buffTableId) const override {
        const auto it = buffRows.find(buffTableId);
        return it == buffRows.end() ? nullptr : &it->second;
    }

    const SkillPermissionTable* FindSkillPermission(uint32_t combatStateId) const override {
        const auto it = permissionRows.find(combatStateId);
        return it == permissionRows.end() ? nullptr : &it->second;
    }

    const DungeonTable* FindDungeon(uint32_t dungeonTableId) const override {
        const auto it = dungeonRows.find(dungeonTableId);
        return it == dungeonRows.end() ? nullptr : &it->second;
    }

    const BattleRewardProfile* FindBattleReward(uint32_t battleConfigId,
                                               const std::string& strategyKey) const override {
        for (const auto& key : {std::make_pair(battleConfigId, strategyKey),
                               std::make_pair(battleConfigId, std::string{}),
                               std::make_pair(0u, strategyKey), std::make_pair(0u, std::string{})}) {
            const auto it = rewardProfiles.find(key);
            if (it != rewardProfiles.end()) return &it->second;
        }
        return nullptr;
    }

    const MonsterTable* FindMonster(uint32_t monsterTableId) const override {
        const auto it = monsterRows.find(monsterTableId);
        return it == monsterRows.end() ? nullptr : &it->second;
    }

    const ItemTable* FindItem(uint32_t itemTableId) const override {
        const auto it = itemRows.find(itemTableId);
        return it == itemRows.end() ? nullptr : &it->second;
    }

    uint64_t GetCooldownDurationMs(uint32_t cooldownTableId) const override {
        const auto it = cooldownDurations.find(cooldownTableId);
        return it == cooldownDurations.end() ? 0 : it->second;
    }

    std::vector<uint32_t> GetDungeonMonsterIds(uint32_t dungeonTableId) const override {
        const auto it = dungeonMonsterIds.find(dungeonTableId);
        return it == dungeonMonsterIds.end() ? std::vector<uint32_t>{} : it->second;
    }

    uint32_t GetDungeonMonstersPerPlayer(uint32_t dungeonTableId) const override {
        const auto it = dungeonMonstersPerPlayer.find(dungeonTableId);
        return it == dungeonMonstersPerPlayer.end() ? 0 : it->second;
    }

    double GetSkillDamage(uint32_t skillTableId, double casterLevel) override {
        lastSkillDamageLevel = casterLevel;
        const auto it = skillDamageValues.find(skillTableId);
        const double fixedDamage = it == skillDamageValues.end() ? 0.0 : it->second;
        // 默认固定数值、不做等级缩放;只有显式 SetSkillDamagePerLevel 过的技能才吃等级参数
        const auto perLevelIt = skillDamagePerLevel.find(skillTableId);
        if (perLevelIt == skillDamagePerLevel.end()) {
            return fixedDamage;
        }
        return fixedDamage + perLevelIt->second * casterLevel;
    }

    double GetBuffHealthRegeneration(uint32_t buffTableId, double level, double lostHealth) override {
        (void)level;
        (void)lostHealth;
        const auto it = buffRegenValues.find(buffTableId);
        return it == buffRegenValues.end() ? 0.0 : it->second;
    }

    double GetBuffBonusDamage(uint32_t buffTableId) override {
        const auto it = buffBonusValues.find(buffTableId);
        return it == buffBonusValues.end() ? 0.0 : it->second;
    }

private:
    std::map<uint32_t, SkillTable> skillRows;
    std::map<uint32_t, BuffTable> buffRows;
    std::map<uint32_t, SkillPermissionTable> permissionRows;
    std::map<uint32_t, DungeonTable> dungeonRows;
    std::map<std::pair<uint32_t, std::string>, BattleRewardProfile> rewardProfiles;
    std::map<uint32_t, MonsterTable> monsterRows;
    std::map<uint32_t, PetTable> petRows;
    std::map<uint32_t, ItemTable> itemRows;
    std::map<uint32_t, uint64_t> cooldownDurations;
    std::map<uint32_t, std::vector<uint32_t>> dungeonMonsterIds;
    std::map<uint32_t, uint32_t> dungeonMonstersPerPlayer;
    std::map<uint32_t, double> skillDamageValues;
    std::map<uint32_t, double> skillDamagePerLevel;
    double lastSkillDamageLevel = 0.0;
    std::map<uint32_t, double> buffRegenValues;
    std::map<uint32_t, double> buffBonusValues;
};
