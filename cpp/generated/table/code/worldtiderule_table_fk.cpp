#include "worldtiderule_table_fk.h"
#include "worldtiderule_table.h"
#include "basescene_table.h"

// ---------------------------------------------------------------------------
// Foreign key helpers for WorldTideRuleTable
// ---------------------------------------------------------------------------

/// Resolve WorldTideRule.scene_ids[] -> BaseScene rows.
std::vector<const BaseSceneTable*> GetWorldTideRuleSceneIdsRows(const WorldTideRuleTable& row) {
    std::vector<const BaseSceneTable*> result;
    for (auto id : row.scene_ids()) {
        auto [ptr, _] = BaseSceneTableManager::Instance().FindByIdSilent(id);
        if (ptr) result.push_back(ptr);
    }
    return result;
}

/// Resolve WorldTideRule.scene_ids[] -> BaseScene rows (by WorldTideRule id).
std::vector<const BaseSceneTable*> GetWorldTideRuleSceneIdsRows(uint32_t tableId) {
    auto [row, _] = WorldTideRuleTableManager::Instance().FindByIdSilent(tableId);
    if (!row) return {};
    return GetWorldTideRuleSceneIdsRows(*row);
}

// ---------------------------------------------------------------------------
// Reverse FK (HasMany): find source rows by FK column value
// 只碰本表的 manager,不需要任何目标表的类型。
// ---------------------------------------------------------------------------
