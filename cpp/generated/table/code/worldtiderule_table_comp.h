
#pragma once
#include <cstdint>
#include <span>
#include <string_view>
#include "table/proto/worldtiderule_table.pb.h"

// ============================================================
// Per-column ECS components for WorldTideRuleTable
// ============================================================
// Scalar columns → value components
// String columns → std::string_view (points into proto memory)
// Repeated columns → std::span (points into proto RepeatedField)
// ============================================================


struct WorldTideRuleIdComp {
    uint32_t value;
};

struct WorldTideRuleInterval_secondsComp {
    uint32_t value;
};

struct WorldTideRuleDuration_secondsComp {
    uint32_t value;
};

struct WorldTideRuleScene_idsComp {
    std::span<const uint32_t> values;
};


// ============================================================
// Factory helpers — build component from a proto row
// ============================================================

inline WorldTideRuleIdComp MakeWorldTideRuleIdComp(const WorldTideRuleTable& row) {
    return { row.id() };
}
inline WorldTideRuleInterval_secondsComp MakeWorldTideRuleInterval_secondsComp(const WorldTideRuleTable& row) {
    return { row.interval_seconds() };
}
inline WorldTideRuleDuration_secondsComp MakeWorldTideRuleDuration_secondsComp(const WorldTideRuleTable& row) {
    return { row.duration_seconds() };
}
inline WorldTideRuleScene_idsComp MakeWorldTideRuleScene_idsComp(const WorldTideRuleTable& row) {
    const auto& rf = row.scene_ids();
    return { std::span<const uint32_t>(rf.data(), rf.size()) };
}
