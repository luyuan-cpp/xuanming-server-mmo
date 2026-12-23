# === GENERATED FILE -- DO NOT EDIT ===
# Produced by tools/archived/vcxproj2cmake.py from routing_identity_test.vcxproj.
# Every Linux build regenerates it; hand edits are lost without warning.
# Change the generator instead.

cmake_minimum_required(VERSION 3.22)
project(routing_identity_test)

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
    ../../../third_party/yaml-cpp/include/
    ../../../third_party/zlib/
    ../../generated/
    ../../libs/
    ../../libs/engine/
    ../../libs/engine/config/
    ../../libs/engine/core/
    ../../libs/engine/infra/
    ../../libs/engine/modules/
    ../../libs/services/gate/
    ../../libs/services/gate/session/comp/
    ../../libs/services/scene/
    ../../nodes/gate/
    ./
    /usr/local/include
)

set(SOURCE_FILES
    routing_identity_test.cpp
    gate_client_entry_admission_test.cpp
    scene_client_call_reply_test.cpp
    scene_manager_selector_test.cpp
    session_details_builder_test.cpp
    ../../nodes/gate/spectate/gate_spectate_hub.cpp
    ../../nodes/gate/spectate/gate_spectate_ticket.cpp
    ../../nodes/gate/tests/gate_spectate_hub_test.cpp
    ../../nodes/gate/tests/gate_spectate_ticket_test.cpp
    ../../nodes/gate/handler/gate_push_delivery.cpp
    ../../nodes/gate/tests/gate_push_delivery_test.cpp
    ../../nodes/gate/handler/rpc/client_heartbeat.cpp
    ../../nodes/gate/tests/client_heartbeat_test.cpp
    ../../nodes/gate/tests/client_liveness_test.cpp
    ../../nodes/gate/handler/rpc/drain_migration.cpp
    ../../nodes/gate/tests/drain_migration_test.cpp
    ../../nodes/gate/handler/rpc/login_session_renewal.cpp
    ../../nodes/gate/tests/login_session_renewal_test.cpp
    ../../nodes/gate/handler/rpc/minor_play_deadline.cpp
    ../../nodes/gate/tests/minor_play_deadline_test.cpp
    ../../nodes/gate/handler/rpc/connection_admission.cpp
    ../../nodes/gate/tests/connection_admission_test.cpp
    ../../nodes/gate/tests/pre_auth_message_limit_test.cpp
    ../../nodes/gate/tests/router_subset_test.cpp
    ../../nodes/gate/tests/world_chat_push_budget_test.cpp
    ../../nodes/gate/handler/rpc/client_request_lane.cpp
    ../../nodes/gate/tests/router_lane_test.cpp
    client_request_lane_test.cpp
    ../../nodes/gate/handler/rpc/client_scene_lane.cpp
    ../../nodes/gate/tests/scene_lane_test.cpp
    client_scene_lane_test.cpp
    ../../nodes/gate/handler/event/scene_entry_dispatch.cpp
    drain_migration_lane_busy_test.cpp
    ../../nodes/gate/handler/gate_redirect_delivery.cpp
    ../../nodes/gate/tests/gate_redirect_delivery_test.cpp
    ../../nodes/gate/tests/websocket_entry_test.cpp
    ../../nodes/gate/handler/rpc/client_entry_admission.cpp
    ../../nodes/gate/tests/client_entry_admission_test.cpp
    ../../nodes/gate/tests/gate_security_test.cpp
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

add_executable(routing_identity_test ${SOURCE_FILES})

target_link_libraries(routing_identity_test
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

