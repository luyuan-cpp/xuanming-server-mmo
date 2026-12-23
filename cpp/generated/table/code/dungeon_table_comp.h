
#pragma once
#include <cstdint>
#include <span>
#include <string_view>
#include "table/proto/dungeon_table.pb.h"

// ============================================================
// Per-column ECS components for DungeonTable
// ============================================================
// Scalar columns → value components
// String columns → std::string_view (points into proto memory)
// Repeated columns → std::span (points into proto RepeatedField)
// ============================================================


struct DungeonIdComp {
    uint32_t value;
};

struct DungeonScene_idComp {
    uint32_t value;
};

struct DungeonMax_team_sizeComp {
    uint32_t value;
};

struct DungeonTime_limitComp {
    uint32_t value;
};

struct DungeonAllow_pet_captureComp {
    uint32_t value;
};

struct DungeonBoss_trial_kindComp {
    uint32_t value;
};

struct DungeonDifficultyComp {
    uint32_t value;
};

struct DungeonRound_limitComp {
    uint32_t value;
};

struct DungeonScale_by_entry_levelComp {
    uint32_t value;
};

struct DungeonMonsterComp {
    std::span<const uint32_t> values;
};


// ============================================================
// Factory helpers — build component from a proto row
// ============================================================

inline DungeonIdComp MakeDungeonIdComp(const DungeonTable& row) {
    return { row.id() };
}
inline DungeonScene_idComp MakeDungeonScene_idComp(const DungeonTable& row) {
    return { row.scene_id() };
}
inline DungeonMax_team_sizeComp MakeDungeonMax_team_sizeComp(const DungeonTable& row) {
    return { row.max_team_size() };
}
inline DungeonTime_limitComp MakeDungeonTime_limitComp(const DungeonTable& row) {
    return { row.time_limit() };
}
inline DungeonAllow_pet_captureComp MakeDungeonAllow_pet_captureComp(const DungeonTable& row) {
    return { row.allow_pet_capture() };
}
inline DungeonBoss_trial_kindComp MakeDungeonBoss_trial_kindComp(const DungeonTable& row) {
    return { row.boss_trial_kind() };
}
inline DungeonDifficultyComp MakeDungeonDifficultyComp(const DungeonTable& row) {
    return { row.difficulty() };
}
inline DungeonRound_limitComp MakeDungeonRound_limitComp(const DungeonTable& row) {
    return { row.round_limit() };
}
inline DungeonScale_by_entry_levelComp MakeDungeonScale_by_entry_levelComp(const DungeonTable& row) {
    return { row.scale_by_entry_level() };
}
inline DungeonMonsterComp MakeDungeonMonsterComp(const DungeonTable& row) {
    const auto& rf = row.monster();
    return { std::span<const uint32_t>(rf.data(), rf.size()) };
}
