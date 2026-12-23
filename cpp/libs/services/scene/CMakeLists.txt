# === GENERATED FILE -- DO NOT EDIT ===
# Produced by tools/archived/vcxproj2cmake.py from scene.vcxproj.
# Every Linux build regenerates it; hand edits are lost without warning.
# Change the generator instead.

cmake_minimum_required(VERSION 3.22)
project(scene)

set(CMAKE_VERBOSE_MAKEFILE ON)
set(CMAKE_CXX_STANDARD 23)
set(CMAKE_CXX_STANDARD_REQUIRED ON)

set(CMAKE_CXX_FLAGS "${CMAKE_CXX_FLAGS} -O0 -g -ggdb")
set(CMAKE_CXX_FLAGS "${CMAKE_CXX_FLAGS} -Wall -Wextra")
set(CMAKE_CXX_FLAGS "${CMAKE_CXX_FLAGS} -Wno-unused-parameter -Wno-sign-conversion")
set(CMAKE_CXX_FLAGS "${CMAKE_CXX_FLAGS} -pthread -fPIC")

set(LIBRARY_OUTPUT_PATH "${CMAKE_CURRENT_SOURCE_DIR}/../../../../lib")

add_definitions(-D__LINUX__)
add_definitions(-D__linux__)
add_definitions(-DNOMINMAX)
add_definitions(-DENTT_ID_TYPE=uint64_t)
add_definitions(-DABSL_PROPAGATE_CXX_STD=TRUE)
add_definitions(-DGOOGLE_CHECK_EQ=ABSL_CHECK_EQ)
add_definitions(-DGOOGLE_LOG=ABSL_LOG)
add_definitions(-DGOOGLE_DCHECK=ABSL_DCHECK)
add_definitions(-DMMORPG_AGONES_CURL=1)

include_directories(
    ../../
    ../../....//third_party/redis/
    ../../../../third_party/
    ../../../../third_party/boost/
    ../../../../third_party/entt/single_include
    ../../../../third_party/fmt/include
    ../../../../third_party/hexagons_grids/
    ../../../../third_party/librdkafka/src-cpp/
    ../../../../third_party/lua/src/
    ../../../../third_party/muduo-linux/
    ../../../../third_party/recastnavigation/
    ../../../../third_party/redis/
    ../../../../third_party/redis/deps/
    ../../../../third_party/sol2/include/
    ../../../../third_party/spdlog/include
    ../../../../third_party/ue5navmesh/Public
    ../../../../third_party/ue5navmesh/Public/
    ../../../../third_party/xxhash/
    ../../../../third_party/zlib/
    ../../../generated/
    ../../engine/
    ../../engine/config/
    ../../engine/core/
    ../../engine/infra/
    ../../engine/infran/
    ../../engine/modules/
    ../third_party/
    ../third_party/boost/
    ../third_party/lua/src/
    ../third_party/muduo-linux/
    ../third_party/mysql/include/
    ../third_party/redis/
    ../third_party/redis/deps/
    ../third_party/sol2/include/
    ../third_party/zlib/
    ./
    /usr/local/include
    src/pb/pbc/common_proto/
    src/pb/pbc/logic_proto/
)

set(SOURCE_FILES
    player/system/player_pet_entries.cpp
    actor/action_state/system/actor_action_state.cpp
    actor/attribute/system/actor_attribute_calculator.cpp
    actor/attribute/system/actor_state_attribute_sync.cpp
    combat/buff/system/buff.cpp
    combat/buff/system/buff_impl.cpp
    combat/buff/system/modifier_buff_impl.cpp
    combat/buff/system/motion_modifier_impl.cpp
    combat/engagement/system/combat_engagement.cpp
    combat/skill/system/skill.cpp
    combat_state/system/combat_state.cpp
    core/config/config.cpp
    actor/actor_net_id.cpp
    core/system/id_generator.cpp
    core/system/redis.cpp
    core/system/scene_task_scope.cpp
    frame/manager/frame_time.cpp
    generated/attribute/actorbaseattributess2c_attribute_sync.cpp
    generated/attribute/attributedelta10framess2c_attribute_sync.cpp
    generated/attribute/attributedelta2framess2c_attribute_sync.cpp
    generated/attribute/attributedelta30framess2c_attribute_sync.cpp
    generated/attribute/attributedelta5framess2c_attribute_sync.cpp
    generated/attribute/attributedelta60framess2c_attribute_sync.cpp
    player/system/afk.cpp
    player/system/asset_op_auth.cpp
    player/system/asset_op_ledger.cpp
    player/system/asset_op_system.cpp
    player/system/client_request_ledger.cpp
    player/system/player_inbox_rules.cpp
    player/system/player_inbox_registry.cpp
    player/system/gm_sanction_inbox_executor.cpp
    player/system/player_inbox_system.cpp
    player/system/player_mail_outbox.cpp
    player/system/player_store_client.cpp
    player/system/player_store_projection.cpp
    player/system/player_database_loader.cpp
    battle/system/player_battle.cpp
    battle/system/battle_terminal_query.cpp
    player/system/player_lifecycle.cpp
    player/system/player_ownership_metrics.cpp
    player/system/player_save_metrics.cpp
    player/system/currency_metrics.cpp
    player/system/role_admission_system.cpp
    player/system/player_scene.cpp
    player/system/player_team.cpp
    player/system/player_team_aoi.cpp
    player/system/team_follow_formation.cpp
    player/system/team_follow_system.cpp
    player/system/afk_hosting.cpp
    player/system/afk_pass.cpp
    player/system/player_appearance.cpp
    player/system/player_season.cpp
    player/system/player_trial_journal.cpp
    player/system/player_craft.cpp
    player/system/player_rename.cpp
    player/system/player_landing.cpp
    player/system/player_skill.cpp
    player/system/player_support_effects.cpp
    player/system/player_attribute.cpp
    player/system/player_pet.cpp
    player/system/player_equip.cpp
    player/system/player_equipment_v1.cpp
    player/system/player_equipment_material_reward.cpp
    player/system/player_mystery_merchant.cpp
    player/system/player_jianghu.cpp
    player/system/player_tip.cpp
    player/system/content_guard_client.cpp
    player/system/cosmetic_gift_remote.cpp
    player/system/stress_test_probe.cpp
    player/system/bag_marshal.cpp
    spatial/system/actor_move_broadcast.cpp
    spatial/system/aoi.cpp
    spatial/system/aoi_load.cpp
    spatial/system/grid.cpp
    spatial/system/interest.cpp
    spatial/system/movement.cpp
    spatial/system/nav_query.cpp
    spatial/system/navigation.cpp
    spatial/system/recast.cpp
    spatial/system/scene_spawn.cpp
    spatial/system/view.cpp
    world/scene_lifecycle.cpp
    world/scene_ownership_reconciler.cpp
    world/world.cpp
    player/system/player_feature_snapshot.cpp
    player/system/player_mission.cpp
    player/system/mission_marshal.cpp
    player/system/player_activity_schedule.cpp
    player/system/player_activity.cpp
    player/system/player_festival_beast.cpp
    player/system/player_spirit_shop.cpp
    player/system/player_rewarded_ad.cpp
    player/system/player_travel_pass.cpp
    player/system/player_equip_loadout.cpp
)

add_library(scene STATIC ${SOURCE_FILES})

