#include "pet_table_fk.h"
#include "pet_table.h"
#include "attributeautoplan_table.h"

// ---------------------------------------------------------------------------
// Foreign key helpers for PetTable
// ---------------------------------------------------------------------------

/// Resolve Pet.auto_plan_id -> AttributeAutoPlan row.
const AttributeAutoPlanTable* GetPetAutoPlanIdRow(const PetTable& row) {
    auto [ptr, _] = AttributeAutoPlanTableManager::Instance().FindByIdSilent(row.auto_plan_id());
    return ptr;
}

/// Resolve Pet.auto_plan_id -> AttributeAutoPlan row (by Pet id).
const AttributeAutoPlanTable* GetPetAutoPlanIdRow(uint32_t tableId) {
    auto [row, _] = PetTableManager::Instance().FindByIdSilent(tableId);
    if (!row) return nullptr;
    return GetPetAutoPlanIdRow(*row);
}

// ---------------------------------------------------------------------------
// Reverse FK (HasMany): find source rows by FK column value
// 只碰本表的 manager,不需要任何目标表的类型。
// ---------------------------------------------------------------------------

/// Reverse FK: find all Pet rows whose auto_plan_id == key.
const std::vector<const PetTable*>& FindPetRowsByAutoPlanId(uint32_t key) {
    return PetTableManager::Instance().GetByAutoPlanId(key);
}
