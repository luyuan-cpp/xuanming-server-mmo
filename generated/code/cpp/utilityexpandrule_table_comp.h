
#pragma once
#include <cstdint>
#include <span>
#include <string_view>
#include "table/proto/utilityexpandrule_table.pb.h"

// ============================================================
// Per-column ECS components for UtilityExpandRuleTable
// ============================================================
// Scalar columns → value components
// String columns → std::string_view (points into proto memory)
// Repeated columns → std::span (points into proto RepeatedField)
// ============================================================


struct UtilityExpandRuleIdComp {
    uint32_t value;
};

struct UtilityExpandRuleWarehouse_expand_slotsComp {
    uint32_t value;
};

struct UtilityExpandRuleWarehouse_expand_price_diamondComp {
    uint64_t value;
};

struct UtilityExpandRulePet_squad_slot_price_diamondComp {
    uint64_t value;
};

struct UtilityExpandRuleSaved_build_expand_price_diamondComp {
    uint64_t value;
};

struct UtilityExpandRuleLoadout_slot_price_diamondComp {
    uint64_t value;
};


// ============================================================
// Factory helpers — build component from a proto row
// ============================================================

inline UtilityExpandRuleIdComp MakeUtilityExpandRuleIdComp(const UtilityExpandRuleTable& row) {
    return { row.id() };
}
inline UtilityExpandRuleWarehouse_expand_slotsComp MakeUtilityExpandRuleWarehouse_expand_slotsComp(const UtilityExpandRuleTable& row) {
    return { row.warehouse_expand_slots() };
}
inline UtilityExpandRuleWarehouse_expand_price_diamondComp MakeUtilityExpandRuleWarehouse_expand_price_diamondComp(const UtilityExpandRuleTable& row) {
    return { row.warehouse_expand_price_diamond() };
}
inline UtilityExpandRulePet_squad_slot_price_diamondComp MakeUtilityExpandRulePet_squad_slot_price_diamondComp(const UtilityExpandRuleTable& row) {
    return { row.pet_squad_slot_price_diamond() };
}
inline UtilityExpandRuleSaved_build_expand_price_diamondComp MakeUtilityExpandRuleSaved_build_expand_price_diamondComp(const UtilityExpandRuleTable& row) {
    return { row.saved_build_expand_price_diamond() };
}
inline UtilityExpandRuleLoadout_slot_price_diamondComp MakeUtilityExpandRuleLoadout_slot_price_diamondComp(const UtilityExpandRuleTable& row) {
    return { row.loadout_slot_price_diamond() };
}
