# === GENERATED FILE -- DO NOT EDIT ===
# Produced by tools/archived/vcxproj2cmake.py from rpc_controller_test.vcxproj.
# Every Linux build regenerates it; hand edits are lost without warning.
# Change the generator instead.

cmake_minimum_required(VERSION 3.22)
project(rpc_controller_test)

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
    ../../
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
    ../../libs/services/battle/
    ../../libs/services/scene/
    ../../node/centre/src/
    ../../nodes/battle/
    ../../nodes/battle/logic/
    ../../pkg/common/src/
    ../../pkg/config/src/
    ../../pkg/config/src/pbc/
    ../../pkg/logic/src/
    ../../pkg/pbc/
    ../../pkg/pbc/src/
    ../../pkg/pbc/src/proto/
    ../../third_party/
    ../../third_party/boost/
    ../../third_party/googletest/googletest/include/
    ../../third_party/muduo-linux/
    ../../third_party/redis/
    ./
    /usr/local/include
)

set(SOURCE_FILES
    rpc_controller_test.cpp
    rpc_client_lifecycle_test.cpp
    grpc_client_local_reject_test.cpp
    grpc_client_loopback_test.cpp
    hiredis_command_lifecycle_test.cpp
    hiredis_event_batch_windows_test.cpp
    redis_manager_auth_test.cpp
    redis_slot_test.cpp
    redis_cluster_logic_test.cpp
    redis_cluster_client_test.cpp
    prometheus_text_test.cpp
    process_fd_metrics_test.cpp
    dependency_link_metrics_test.cpp
    grpc_server_metrics_test.cpp
    acceptor_failure_policy_test.cpp
    acceptor_admission_test.cpp
    accept_admission_test.cpp
    inflight_index_test.cpp
    rpc_channel_loopback_test.cpp
    rpc_chain_test.cpp
    rpc_link_heartbeat_test.cpp
    trace_context_test.cpp
    log_context_suffix_test.cpp
    player_field_test.cpp
    error_reporter_test.cpp
    rpc_trace_envelope_test.cpp
    kill_switch_test.cpp
    span_recording_test.cpp
    span_export_queue_test.cpp
    otlp_trace_encoder_test.cpp
    otlp_http_test.cpp
    otlp_span_exporter_test.cpp
    ../../nodes/battle/tests/battle_admission_gate_test.cpp
    ../../nodes/battle/tests/battle_ticket_test.cpp
    ../../nodes/battle/tests/battle_room_table_test.cpp
    ../../nodes/battle/tests/battle_push_policy_test.cpp
    ../../nodes/battle/tests/battle_minor_play_deadline_test.cpp
    ../../nodes/battle/tests/battle_fault_point_test.cpp
    ../../nodes/battle/tests/battle_observer_contract_test.cpp
    ../../nodes/battle/tests/battle_spectate_relay_test.cpp
    ../../nodes/battle/logic/battle_room_manager.cpp
    ../../nodes/battle/logic/battle_spectate_relay.cpp
    ../../nodes/battle/logic/pve_llm_director.cpp
    ../../nodes/battle/tests/pve_llm_director_test.cpp
    ../../nodes/battle/client/battle_client_edge.cpp
    ../../nodes/battle/client/battle_connection_admission.cpp
    ../../nodes/battle/tests/battle_connection_admission_test.cpp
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

add_executable(rpc_controller_test ${SOURCE_FILES})

target_link_libraries(rpc_controller_test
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

