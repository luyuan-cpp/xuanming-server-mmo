# ────────────────────────────────────────────────────────────────
# Multi-stage Dockerfile for C++ game nodes (gate + scene + battle).
#
# Build context MUST be the repo root.
#
# Usage:
#   docker build -f deploy/k8s/Dockerfile.cpp -t mmorpg-node:v1 .
#
# Extract debug symbols (for crash analysis):
#   docker build -f deploy/k8s/Dockerfile.cpp --target=symbols -o ./debug-symbols .
#   # → debug-symbols/gate.debug, debug-symbols/scene.debug
#
# 编译并运行 C++ 单元测试(CI「C++ 构建门禁」每次都跑;见 docs/rules/cpp-runtime-and-build.md §5):
#   docker build -f deploy/k8s/Dockerfile.cpp --target=tests -t mmorpg-cpp-tests .
#   docker run --rm -v "<仓库根>:/repo:ro" -w /repo mmorpg-cpp-tests /app/tests/<工程名,如 turn_battle_engine_test>
#
# 首次构建需从独立源码编译 Protobuf、Abseil 和 BoringSSL。
# Docker layer caching speeds up subsequent builds significantly —
# as long as third_party/ hasn't changed, deps are reused.
#
# To skip the Docker multi-stage and build directly on a Linux host:
#   bash tools/scripts/build_linux.sh --release
#
# 版本注入(docs/design/release-packaging-standard-20260914.md 接口 D):
#   运行阶段接收 --build-arg BUILD_VERSION / BUILD_COMMIT / BUILD_TIME,写 OCI LABEL、
#   /app/BUILD_INFO 和环境变量 MMORPG_BUILD_* / GATE_BUILD_*。这些 ARG 只在最后几层声明,
#   不会击穿 deps / builder 的缓存。
#   builder 阶段另有显式开关 MMORPG_STAMP_BUILD=1 + MMORPG_BUILD_COMMIT=<12位sha>,把 commit
#   编进二进制(tools/scripts/build_linux.sh);默认关,因为它换一个 commit 就要全量重编 C++。
#
# 基础镜像钉 index digest,2026-09-16 用 `docker buildx imagetools inspect <image:tag>` 查得。
# 更新方法:重跑该命令取 "Digest:" 行替换 @sha256;运行阶段与 Dockerfile.runtime 必须同一 digest;
# 换 gcc 小版本等于换编译器,要单独提交并跑完 cpp-build-ci 的 compile-nodes。
# ────────────────────────────────────────────────────────────────

# ── Stage 1: Build dependencies (cached unless third_party changes) ──────
# gcc:13 在 2026-09-15 已滚到 13.5.0(arm/v7 仍是 13.4.0,正在滚动中);此前所有构建用的都是
# 13.4.0,这里钉住原版本,升级编译器另起一次改动。
FROM gcc:13.4.0@sha256:3617a214e52a25bde5375dc9503b5e67f01b6c7322a30137e2790aa8e6db5d1f AS deps

# 可按构建机内存覆盖；CPU数量不等于可同时容纳的C++编译器数量。
ARG BUILD_JOBS=4

RUN apt-get update && apt-get install -y --no-install-recommends \
    cmake \
    git \
    pkg-config \
    libssl-dev \
    libboost-dev \
    libzstd-dev \
    libpsl-dev \
    libcurl4-openssl-dev \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /src

# 独立源码来自主仓锁定的子模块；镜像内不 clone 官方 gRPC。
COPY third_party/protobuf/ third_party/protobuf/
COPY third_party/abseil-cpp/ third_party/abseil-cpp/
COPY third_party/boringssl/ third_party/boringssl/
COPY tools/scripts/third_party/build_linux_sdk.sh tools/scripts/third_party/build_linux_sdk.sh

# Copy the remaining (small) third-party sources and build them.
# 所有依赖均由下方同一入口按独立源码 stamp 构建。
COPY third_party/muduo-linux/ third_party/muduo-linux/
COPY third_party/redis/       third_party/redis/
COPY third_party/librdkafka/  third_party/librdkafka/
COPY tools/patches/librdkafka/v2.16.0-cgrp-rejoin-varargs.patch \
    tools/patches/librdkafka/v2.16.0-cgrp-rejoin-varargs.patch
COPY tools/patches/librdkafka/v2.16.0-boringssl-compat.patch \
    tools/patches/librdkafka/v2.16.0-boringssl-compat.patch
COPY third_party/yaml-cpp/    third_party/yaml-cpp/
COPY third_party/zlib/        third_party/zlib/
COPY third_party/curl/        third_party/curl/
# muduo 的公开类含 boost::any，依赖库与节点必须使用同一套锁定头文件。
# Boost 变更只重建消费它的依赖与节点。
COPY third_party/boost/boost/ third_party/boost/boost/
# nghttp2:muduo_grpc 的 HTTP/2 编解码核心库(docs/design/grpc-muduo-transport.md §9)。
# setup_dependencies.sh 只编静态核心库并装到 /usr/local;Windows 的安装目录
# third_party/nghttp2/install_vs2026_dbg/ 已被 .dockerignore 排除。
COPY third_party/nghttp2/     third_party/nghttp2/

COPY tools/archived/setup_dependencies.sh tools/archived/setup_dependencies.sh
# Local deltas applied over the muduo submodule (see the overlay header for
# why they cannot live in the submodule itself).
COPY tools/archived/muduo_linux_overlay/ tools/archived/muduo_linux_overlay/

# muduo-linux puts contrib/ at the tree root, but C++ includes reference
# muduo/contrib/.  Create a symlink so both paths resolve.
RUN ln -s ../contrib third_party/muduo-linux/muduo/contrib

# 同一入口先构建 zlib，再构建独立 Protobuf / Abseil / BoringSSL 及其消费者。
ARG SDK_BUILD_PROFILE=validated
RUN BUILD_JOBS="$BUILD_JOBS" SDK_BUILD_PROFILE="$SDK_BUILD_PROFILE" bash tools/archived/setup_dependencies.sh
# 镜像依赖层不能悄悄带回官方 SDK；自有 muduo_grpc 位于业务源码中。
RUN test ! -d /usr/local/include/grpc \
    && test ! -d /usr/local/include/grpcpp \
    && test ! -e /usr/local/lib/libgrpc.a \
    && test ! -e /usr/local/bin/grpc_cpp_plugin

# ── Stage 2: Build game nodes ────────────────────────────────────────────
FROM deps AS builder

RUN apt-get update && apt-get install -y --no-install-recommends \
    python3 \
    && rm -rf /var/lib/apt/lists/*

# Copy project sources (changes more often than third_party)
# 只拷节点真正编译到的源码,拷多了就会白白全量重编(CI 上约 30 分钟)。核实过(2026-12-13):
# 没有一个 Linux 工程读顶层 generated/(配置表)和 proto/;cpp/tests 由下面的 tests-builder 自己拷。
COPY cpp/generated/ cpp/generated/
COPY cpp/libs/      cpp/libs/
COPY cpp/nodes/     cpp/nodes/

# 节点编译所需的第三方头文件与少量源码。
# 序列化与 TLS 头库已经在 deps 阶段从独立源码安装。
# Cobalt 只编译队伍跟随所需的锁定源码。其余 Boost 模块只复制聚合头。
COPY third_party/boost/boost/       third_party/boost/boost/
COPY third_party/boost/libs/cobalt/src/detail/exception.cpp third_party/boost/libs/cobalt/src/detail/util.cpp third_party/boost/libs/cobalt/src/detail/
COPY third_party/boost/libs/cobalt/src/error.cpp third_party/boost/libs/cobalt/src/this_thread.cpp third_party/boost/libs/cobalt/src/
COPY third_party/entt/              third_party/entt/
COPY third_party/fmt/               third_party/fmt/
COPY third_party/spdlog/            third_party/spdlog/
COPY third_party/xxhash/            third_party/xxhash/
COPY third_party/sol2/              third_party/sol2/
COPY third_party/lua/               third_party/lua/
COPY third_party/cppcodec/          third_party/cppcodec/
COPY third_party/exprtk/            third_party/exprtk/
COPY third_party/hexagons_grids/    third_party/hexagons_grids/
COPY third_party/ue5navmesh/        third_party/ue5navmesh/
COPY third_party/recastnavigation/  third_party/recastnavigation/
COPY third_party/third_party.vcxproj third_party/third_party.vcxproj

# Copy build tooling
COPY tools/archived/vcxproj2cmake.py tools/archived/vcxproj2cmake.py
COPY tools/scripts/build_linux.sh    tools/scripts/build_linux.sh

# Generate CMakeLists.txt from vcxproj, then build all libs + executables.
# --skip-deps: deps already built in previous stage.
# --relwithdebinfo: Release optimizations + debug info for crash analysis.
# --split-debug: extract .debug symbol files, then strip the binaries.
# MMORPG_STAMP_BUILD / MMORPG_BUILD_COMMIT:发布流水线才传(k8s_image.ps1 在带 -Version 时自动传)。
# 默认值固定,不传时这层缓存照常命中;一旦传入新 commit,这层必然重编 —— 这是把 commit 编进
# 二进制的代价,所以刻意不复用运行阶段每次都变的 BUILD_COMMIT。builder 阶段没有 .git,
# 开关打开时 MMORPG_BUILD_COMMIT 必须给,否则 build_linux.sh 以 exit 2 失败。
# 编完就在同一层里删掉各工程的 .build(目标文件、CMake 中间产物):后面的阶段只用 lib/ 和 bin/,
# 这一层是 CI 缓存里最大的一项,留着它们会挤掉别的缓存。
ARG MMORPG_STAMP_BUILD=0
ARG MMORPG_BUILD_COMMIT=
RUN MMORPG_STAMP_BUILD="$MMORPG_STAMP_BUILD" MMORPG_BUILD_COMMIT="$MMORPG_BUILD_COMMIT" \
    bash tools/scripts/build_linux.sh --skip-deps --relwithdebinfo --split-debug --jobs "$BUILD_JOBS" \
    && find cpp third_party -type d -name .build -prune -exec rm -rf {} +

# ── Stage 2.5: Debug symbols archive (extract with --target=symbols) ────
FROM scratch AS symbols
COPY --from=builder /src/bin/symbols/ /symbols/

# ── Stage 3: Runtime base(生产镜像与测试镜像共用) ────────────────────────
# 与 Dockerfile.runtime 同一 digest(见文件头的更新方法)。
FROM ubuntu:24.04@sha256:69cecf4bbf72d2d44a9eef1b71fb98c7fb973d78af11399deccef19beb008ad9 AS runtime-base

RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates \
    libgcc-s1 \
    libstdc++6 \
    libcurl4 \
    libssl3t64 \
    libzstd1 \
    tzdata \
    && rm -rf /var/lib/apt/lists/*

# 非 root 运行(uid/gid 10001),理由与写路径审计见 Dockerfile.runtime 同名段落。
RUN groupadd --system --gid 10001 mmorpg \
    && useradd --system --uid 10001 --gid 10001 --home-dir /app --no-create-home \
       --shell /usr/sbin/nologin mmorpg

WORKDIR /app

# Shared libraries built in deps stage (only .so files — skip .a static libs)
COPY --from=builder /usr/local/lib/*.so*  /usr/local/lib/
RUN ldconfig

# ── Stage 4: C++ 单元测试(--target=tests;生产镜像不引用这两个阶段) ────────
# 链接 builder 编好的同一份静态库、装进同一个运行环境,测到的就是线上那份代码。
# 配置表不打进镜像,运行时挂载:只改表时这里的层全部命中缓存,几秒就能开跑。
FROM builder AS tests-builder
COPY third_party/googletest/ third_party/googletest/
# 整个目录拷进来:测试工程之间互相引用源文件(cross_zone_test 编 muduo_grpc_test 的 muduo_test_loop.cpp),
# 逐个 COPY 容易漏;一共不到 10 MB。只编 cpp/tests/linux_ci_tests.txt 列出的工程。
COPY cpp/tests/ cpp/tests/
# --relwithdebinfo 必须与 builder 一致:测试和库要用同一套编译选项。
RUN bash tools/scripts/build_linux.sh --skip-deps --relwithdebinfo --tests --jobs "$BUILD_JOBS" \
    && strip --strip-debug build/cpp/tests/* \
    && rm -rf cpp/tests/*/.build

FROM runtime-base AS tests
# redis_lifecycle_test 带 ASan/UBSan,运行库在 gcc 自己的目录里,runtime-base 没有。
COPY --from=tests-builder /usr/local/lib64/libasan.so.8* /usr/local/lib64/libubsan.so.1* /usr/local/lib/
RUN ldconfig
COPY --from=tests-builder /src/build/cpp/tests/ /app/tests/

# ── Stage 5: 生产镜像(默认 target,必须是最后一个阶段) ─────────────────────
FROM runtime-base

# Compiled C++ node binaries
COPY --from=builder /src/bin/gate  /app/bin/gate
COPY --from=builder /src/bin/scene /app/bin/scene
COPY --from=builder /src/bin/battle /app/bin/battle

# Generated data tables (checked-in under generated/tables/)
COPY generated/tables/ /app/generated/generated_tables/

# Navigation mesh binary data
COPY data/scene_nav_bin/ /app/data/scene_nav_bin/

# Table filenames are PascalCase on disk (Windows); C++ code expects lowercase.
RUN cd /app/generated/generated_tables/ \
    && for f in *.json; do lc="$(echo "$f" | tr '[:upper:]' '[:lower:]')"; \
    [ "$f" != "$lc" ] && mv "$f" "$lc" || true; done

# Timezone data — symlink system zoneinfo so nodes find it at bin/zoneinfo/
RUN ln -s /usr/share/zoneinfo /app/bin/zoneinfo

# 运行期只有 bin/logs(含 muduo 不会自建的 logs/cpp_nodes)需要写;其余保持 root 所有、只读。
RUN mkdir -p /app/bin/etc /app/bin/logs/cpp_nodes \
    && chmod +x /app/bin/gate /app/bin/scene /app/bin/battle \
    && chown -R 10001:10001 /app/bin/logs

# 每次构建都变的 ARG 放在最后,只让下面几层随 commit 失效。
ARG BUILD_VERSION=unknown
ARG BUILD_COMMIT=unknown
ARG BUILD_TIME=unknown

LABEL org.opencontainers.image.title="mmorpg-node" \
      org.opencontainers.image.version="${BUILD_VERSION}" \
      org.opencontainers.image.revision="${BUILD_COMMIT}" \
      org.opencontainers.image.created="${BUILD_TIME}" \
      org.opencontainers.image.source="https://github.com/luyuan-cpp/xuanming-server-mmo"

ENV MMORPG_BUILD_VERSION="${BUILD_VERSION}" \
    MMORPG_BUILD_COMMIT="${BUILD_COMMIT}" \
    GATE_BUILD_VERSION="${BUILD_VERSION}" \
    GATE_BUILD_COMMIT="${BUILD_COMMIT}"

# 一行一个键,与 Dockerfile.go-svc / Dockerfile.java-svc 同格式:`kubectl exec <pod> -- cat /app/BUILD_INFO`。
RUN printf 'version=%s\ncommit=%s\nbuilt_at=%s\n' "$BUILD_VERSION" "$BUILD_COMMIT" "$BUILD_TIME" > /app/BUILD_INFO

USER 10001:10001
