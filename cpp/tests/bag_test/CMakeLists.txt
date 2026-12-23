# === GENERATED FILE -- DO NOT EDIT ===
# Produced by tools/archived/vcxproj2cmake.py from bag_test.vcxproj.
# Every Linux build regenerates it; hand edits are lost without warning.
# Change the generator instead.

cmake_minimum_required(VERSION 3.22)
project(bag_test)

set(CMAKE_VERBOSE_MAKEFILE ON)
set(CMAKE_CXX_STANDARD 23)
set(CMAKE_CXX_STANDARD_REQUIRED ON)

set(CMAKE_CXX_FLAGS "${CMAKE_CXX_FLAGS} -O0 -g -ggdb")
set(CMAKE_CXX_FLAGS "${CMAKE_CXX_FLAGS} -Wall -Wextra")
set(CMAKE_CXX_FLAGS "${CMAKE_CXX_FLAGS} -Wno-unused-parameter -Wno-sign-conversion")
set(CMAKE_CXX_FLAGS "${CMAKE_CXX_FLAGS} -pthread -fPIC")

set(EXECUTABLE_OUTPUT_PATH "${CMAKE_CURRENT_SOURCE_DIR}/../../../build/cpp/tests")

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
    ../../../third_party/
    ../../../third_party/boost/
    ../../../third_party/entt/single_include
    ../../../third_party/fmt/include
    ../../../third_party/googletest/googlemock/include/
    ../../../third_party/googletest/googletest/include/
    ../../../third_party/hexagons_grids/
    ../../../third_party/librdkafka/src-cpp/
    ../../../third_party/muduo-linux/
    ../../../third_party/redis/
    ../../../third_party/redis/deps/
    ../../../third_party/spdlog/include
    ../../../third_party/spdlog/include/
    ../../../third_party/ue5navmesh/Public
    ../../../third_party/xxhash/
    ../../../third_party/zlib/
    ../../generated/
    ../../libs/
    ../../libs/engine/
    ../../libs/engine/config/
    ../../libs/engine/core/
    ../../libs/engine/infra/
    ../../libs/engine/modules/
    ../../libs/services/player/
    ../../libs/services/scene/
    ./
    /usr/local/include
)

set(SOURCE_FILES
    bag_test.cpp
    bag_remove_by_guid_test.cpp
    bag_remove_exact_test.cpp
    bag_instance_data_test.cpp
    bag_selection_order_test.cpp
    player_store_client_test.cpp
    bag_java_parity_test.cpp
    bag_temporary_retrieve_test.cpp
    bag_space_freed_test.cpp
    player_equip_test.cpp
    player_equip_loadout_test.cpp
    player_equip_target_slot_test.cpp
    player_equip_v1_test.cpp
    player_equipment_craft_test.cpp
    player_craft_quality_test.cpp
    player_equipment_material_reward_test.cpp
    player_equip_attribute_test.cpp
    player_mystery_merchant_test.cpp
    client_request_ledger_test.cpp
    afk_pass_test.cpp
    player_appearance_test.cpp
    player_season_test.cpp
    player_trial_journal_test.cpp
    player_festival_beast_test.cpp
    player_spirit_shop_test.cpp
    player_jianghu_test.cpp
    player_rewarded_ad_test.cpp
    player_travel_pass_test.cpp
    player_rename_test.cpp
    player_feature_snapshot_test.cpp
    player_feature_handler_test.cpp
    ../../nodes/scene/handler/rpc/player/player_bag_handler.cpp
    ../../nodes/scene/handler/rpc/player/player_mission_handler.cpp
    ../../nodes/scene/handler/rpc/player/player_activity_handler.cpp
    ../../nodes/scene/handler/rpc/player/player_attribute_handler.cpp
    ../../nodes/scene/handler/rpc/player/player_pet_handler.cpp
    player_battle_settlement_test.cpp
    battle_freeze_hold_test.cpp
    item_hold_test.cpp
    mail_outbox_test.cpp
    player_mission_system_test.cpp
    player_activity_schedule_test.cpp
    player_activity_system_test.cpp
    player_feature_persistence_test.cpp
    persist_round_trip_test.cpp
    player_item_gain_block_test.cpp
    scene_spawn_test.cpp
    festival_navigation_test.cpp
    player_save_cost_test.cpp
    player_save_metrics_test.cpp
)

find_package(absl CONFIG REQUIRED)
find_package(protobuf CONFIG REQUIRED)
find_package(OpenSSL CONFIG REQUIRED PATHS /usr/local/lib/cmake/OpenSSL NO_DEFAULT_PATH)

link_directories(
    "${CMAKE_CURRENT_SOURCE_DIR}/../../../lib"
    "${CMAKE_CURRENT_SOURCE_DIR}/../../../build/cpp/googletest/lib"
    /usr/local/lib
    /usr/lib/x86_64-linux-gnu
)

add_executable(bag_test ${SOURCE_FILES})

target_link_libraries(bag_test
    -lgtest_main
    -lgmock
    -lgtest
    -Wl,--start-group
    -lgate
    -lscene
    -lbattle
    -lmodules
    -lmuduo_grpc
    -lthread_context
    -linfra
    -lsession
    -lconfig
    -lcore
    -lgrpc_client
    -ltable
    -lproto_helpers
    -lrpc
    -lproto
    -lthird_party
    -Wl,--end-group
    protobuf::libprotobuf
    -Wl,--exclude-libs,libnghttp2.a
    nghttp2
    muduo_protobuf_codec
    muduo_hiredis
    muduo_http
    muduo_net
    muduo_base
    rdkafka++
    rdkafka
    yaml-cpp
    hiredis
    curl
    z
    zstd
    OpenSSL::SSL
    OpenSSL::Crypto
    pthread
    dl
    absl::absl_check
    absl::absl_log
    absl::algorithm
    absl::base
    absl::bind_front
    absl::bits
    absl::btree
    absl::cleanup
    absl::cord
    absl::core_headers
    absl::debugging
    absl::die_if_null
    absl::dynamic_annotations
    absl::flags
    absl::flags_parse
    absl::flat_hash_map
    absl::flat_hash_set
    absl::function_ref
    absl::hash
    absl::layout
    absl::log_initialize
    absl::log_severity
    absl::memory
    absl::node_hash_map
    absl::node_hash_set
    absl::optional
    absl::span
    absl::status
    absl::statusor
    absl::strings
    absl::synchronization
    absl::time
    absl::type_traits
    absl::utility
    absl::variant
)

