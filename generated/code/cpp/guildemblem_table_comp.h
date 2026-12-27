
#pragma once
#include <cstdint>
#include <span>
#include <string_view>
#include "table/proto/guildemblem_table.pb.h"

// ============================================================
// Per-column ECS components for GuildEmblemTable
// ============================================================
// Scalar columns → value components
// String columns → std::string_view (points into proto memory)
// Repeated columns → std::span (points into proto RepeatedField)
// ============================================================


struct GuildEmblemIdComp {
    uint32_t value;
};

struct GuildEmblemPrice_diamondComp {
    uint64_t value;
};


// ============================================================
// Factory helpers — build component from a proto row
// ============================================================

inline GuildEmblemIdComp MakeGuildEmblemIdComp(const GuildEmblemTable& row) {
    return { row.id() };
}
inline GuildEmblemPrice_diamondComp MakeGuildEmblemPrice_diamondComp(const GuildEmblemTable& row) {
    return { row.price_diamond() };
}
