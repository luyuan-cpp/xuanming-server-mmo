#pragma once
#include <cstdint>
#include <vector>
#include <string>
#include "proto/battle/battle_data.pb.h"

#include "table/proto/skill_table.pb.h"
#include "table/proto/buff_table.pb.h"
#include "table/proto/skillpermission_table.pb.h"
#include "table/proto/dungeon_table.pb.h"
#include "table/proto/monster_table.pb.h"
#include "table/proto/item_table.pb.h"
#include "table/proto/pet_table.pb.h"

// 回合制战斗引擎的表数据供给接口(设计文档 §5.1)。
//
// 引擎只经由本接口读配置:生产实现(TableBattleDataProvider)读全局表管理器,
// 单测实现喂内存数据,使引擎单测不依赖 Excel 数据与表加载流程。
// 返回的行指针生命周期由实现方保证覆盖整场战斗(表管理器快照/测试内存表均满足)。

namespace turnbattle {

class BattleDataProvider {
public:
    virtual ~BattleDataProvider() = default;

    // ---- 行查询:查不到返回 nullptr,引擎侧视为配置缺失 ----

    virtual const SkillTable* FindSkill(uint32_t skillTableId) const = 0;
    virtual const BuffTable* FindBuff(uint32_t buffTableId) const = 0;
    virtual const SkillPermissionTable* FindSkillPermission(uint32_t combatStateId) const = 0;
    virtual const DungeonTable* FindDungeon(uint32_t dungeonTableId) const = 0;
    virtual const MonsterTable* FindMonster(uint32_t monsterTableId) const = 0;
    // 物品行:引擎只读 battle_usable / battle_heal_hp / battle_heal_mp 三列,
    // 用于 ITEM 行动的合法性与效果。查不到 = 配置缺失,ITEM 一律拒绝。
    virtual const ItemTable* FindItem(uint32_t itemTableId) const = 0;
    virtual const PetTable* FindPet(uint32_t petTableId) const { return nullptr; }
    // 返回允许进入竞技战前技能禁选白名单的 SkillTable ID（升序，activeSeasonId 过滤赛季技；默认空保旧单测零回归）。
    virtual std::vector<uint32_t> GetBanEligibleSkillIds(uint32_t activeSeasonId) const {
        (void)activeSeasonId;
        return {};
    }
    // 返回允许进入技能克隆投票池的 SkillTable ID（升序，按 requiredPoolMask 筛选综合池/极限单技池）。
    virtual std::vector<uint32_t> GetCloneEligibleSkillIds(uint32_t activeSeasonId, uint32_t requiredPoolMask) const {
        (void)activeSeasonId;
        (void)requiredPoolMask;
        return {};
    }

    // 按副本与服务端识别的战斗策略选档；返回值复制进引擎，整场不受后续配置变化影响。
    virtual const BattleRewardProfile* FindBattleReward(uint32_t battleConfigId,
                                                       const std::string& strategyKey) const = 0;

    // 冷却时长(毫秒;CooldownTable.duration 与实时战斗同口径),查不到返回 0
    virtual uint64_t GetCooldownDurationMs(uint32_t cooldownTableId) const = 0;

    // 副本怪物组:DungeonTable 目前缺怪物组列,生产实现返回空表,
    // 引擎按保守默认值生成怪物侧(建议 Excel 加列,见任务 open_issues)
    virtual std::vector<uint32_t> GetDungeonMonsterIds(uint32_t dungeonTableId) const = 0;

    // 该副本每名参战玩家对应几只怪(docs/design/pve-team-size-matching.md §2):
    //   0   = 只数不随人数变,怪物组原样生成(GetDungeonMonsterIds 的顺序与只数);
    //   N>0 = 只数 = 进攻方玩家数 × N,种类按怪物组顺序循环取。
    // 返回怪物组的只数就是「每人一整组」:单人打到的与原样生成完全相同,多一个人多一组。
    // 怪物组为空时本值不生效(引擎走"按玩家人数生成兜底怪"的既有路径)。
    virtual uint32_t GetDungeonMonstersPerPlayer(uint32_t dungeonTableId) const = 0;

    // ---- 表达式求值:镜像表管理器 SetXxxParam + GetXxx 两步调用 ----

    // 技能伤害:参数 {casterLevel},对应 SkillTableManager::SetDamageParam + GetDamage
    virtual double GetSkillDamage(uint32_t skillTableId, double casterLevel) = 0;

    // buff 回血:参数 {level, lostHealth},对应 BuffTableManager::SetHealthRegenerationParam
    // + GetHealthRegeneration(镜像 ModifierBuffImplSystem 的调用方式)
    virtual double GetBuffHealthRegeneration(uint32_t buffTableId, double level, double lostHealth) = 0;

    // buff 附加伤害:对应 BuffTableManager::GetBonusDamage
    virtual double GetBuffBonusDamage(uint32_t buffTableId) = 0;
};

}  // namespace turnbattle
