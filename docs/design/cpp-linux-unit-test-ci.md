# C++ gtest 接进 Linux CI

> 状态：第 1–8 节讲第一个接入的 `turn_battle_engine_test`：代码 2026-12-13 由 Claude Code 写完，12-15 随 `7a42bd5f6` 提交推送（别的窗口一并提交）。此后 CI「C++ 构建门禁」每次都编译并运行这组用例：头两次红出真问题，第三次起全绿，实况见第 7 节。
> 其余测试工程见第 9 节：能在 Linux 上编的 28 个工程，加上只在 Linux 上编的 `redis_lifecycle_test`，代码 12-22 全部写完，未提交、CI 未跑。
> 日常怎么用（谁跑、何时跑、红了怎么办）写在 [cpp-runtime-and-build.md](../rules/cpp-runtime-and-build.md) §5，本文只讲为什么这样做。
> Java 版：不涉及。两版只共用客户端契约，Java 仓的战斗测试随它自己的构建跑。

## 1. 需求分析

- **起因**：`ModernSkillCatalogTest` 的夹具断言正式技能 95 条、主动施放 70 次。11-28 横向技能卷宗 16001–16011 入表后，导出表变成 106 条、78 次，整组用例在 SetUp 就失败，12 天没人发现（[first-test-parameters.md](../planning/skill-planning/first-test-parameters.md) 第 5 节）。
- **根因**：不是用例写得差，是没有机器跑它。`turn_battle_engine_test` 只有 Windows 工程，靠 Gemini 手动编译、手动运行；CI「C++ 构建门禁」只在 Linux 上编节点，不编测试。
- **要达到**：改到配置表、战斗代码或这组测试，推送和 PR 之后自动编译并整体运行；红了能在 CI 页面上分清是编译错、用例失败还是崩溃。
- **约束**：Claude Code 不编译、不跑测试（[AI 协作分工](../rules/ai-workflow.md)）；仓库公开，标准 runner 免费；Actions 缓存全仓共 10 GB，12-13 已用到约 10.3 GB，最大的一层约 1.8 GB。

## 2. 设计分析

```
推送 / PR / 每天北京时间 02:00
└─ compile-nodes（一个 job，一个 buildx 实例）
   ① docker build --target builder   编库与 gate、scene、battle，编完立即写缓存 scope=cpp-builder
   ② docker build --target tests     googletest 加测试源码，链接①的同一份静态库，写缓存 scope=cpp-tests
   ③ docker run，检出目录只读挂进容器   读真实配置表跑全部用例，再判定结果
```

| 决定 | 理由 |
|---|---|
| 在 Linux 上用 Docker 编，不用 Windows runner | 线上是 Linux 和 gcc，在 Linux 上测才是测线上那份。Windows 工程要 v145 工具集，还要在 CI 上从源码编一整套 Debug 第三方库。接入后第一次跑就红出一个只有 gcc 才报的编译错误（第 7 节） |
| 和节点放在同一个 job | 单开一个 job 要再清一遍磁盘、再拉一遍子模块、再编一遍库，编出的层和 builder 的去不了重，10 GB 的缓存放不下两份 |
| 配置表在运行时只读挂进容器，不打进镜像 | 只改表时①②全部命中缓存（实测各十几秒），只有③真跑。测试放进 `docker build` 的 `RUN` 里，层被缓存时根本不执行，会显示绿却没跑 |
| builder 只拷 `cpp/generated`、`cpp/libs`、`cpp/nodes` | 原来整份拷 `cpp/`、`generated/`、`proto/`，改一张表或一个测试文件就要把节点全部重编（30–50 分钟）。核实过没有一个 Linux 工程读顶层的 `generated/` 和 `proto/` |
| 测试镜像和生产镜像共用 `runtime-base`，链接同一份静态库 | 测到的就是上线那份代码、同一套运行库 |
| 先编节点并写缓存，再编测试；两个缓存 scope | 测试编不过时，下次不用把节点重编一遍。同一个 scope 后写的索引会盖掉先写的；两个 scope 里相同的层按内容去重，不多占空间 |
| 测试只链 Windows 工程那 14 个库，不链 scene、gate | 生成器在 battle 之后、scene 之前生成测试工程。战斗库要是用到了 scene、gate 的符号，链接这一步就会报出来 |
| 判定看三样：退出码、`[  PASSED  ] N`、点名的 `ModernSkillCatalogTest` | 只看退出码，一条用例都没跑也是 0；点名一组读正式技能表的用例，它从工程里掉了也会红 |
| PR 也跑，取消 `cpp-full-build` 标签条件 | 工作流原来约定「连续绿之后再挂到每个 PR」，12-12、12-13 已经连续绿了三次 |
| 触发路径加 `data/**`、`generated/tables/**`、`bin/etc/**` | 用例断言的是真实配置表的内容，表一改就要重跑 |

## 3. 思想分析

1. **断言「数据现在长什么样」的测试，触发条件里必须有那份数据。** 否则数据一改，测试就在没人看的地方变红。
2. **没有机器跑的测试一定会过期。** 纯 AI 开发里没有人顺手跑一遍，跑测试必须是 CI 里的一步。
3. **只在一个平台上测，查不出平台差异。** 这次接到 Linux 上，查出了两类 Windows 发现不了的问题（第 4 节、第 7 节）。
4. **编译可以缓存，数据必须每次真读。** 所以编译放进镜像，数据在运行时挂进去。
5. **绿要有证据。** 退出码之外，还要看到用例条数和点名的那组用例。
6. **「没人跑」本身要能被查出来。** 31 个工程里 30 个没有机器跑，另有 4 个目录没有工程编，都是人工盘点才发现的。现在由守卫每次查：每个写了用例的文件必须有工程编它，每个测试工程必须在 CI 清单里或写明原因（9.4）。
7. **一件事只写一处，用它的人都来读。** 接哪些工程、点名哪组用例只写在清单里，生成器、构建脚本、工作流、守卫读同一份，不会各写各的、慢慢对不上。
8. **带检查器的构建，只给能从源码整套重编的工程用。** 一半开 ASan、一半没开，链在一起内存布局对不上，报的错不可信（第 8 节、9.4）。

## 4. 漏洞分析

### 4.1 Windows 上测得过、Linux 上读到已释放的内存（已修，有守卫）

```cpp
for (const auto& actor : engine.BuildStateSnapshot().actors())                // 24 处
const auto* actorB = FindStateActor(engine.BuildStateSnapshot(), kPlayerB);   // 2 处
```

- **第一种**：`BuildStateSnapshot()` 按值返回，快照是临时对象。C++23 的 P2718 规定 range-for 冒号后面的临时对象要活到循环结束；按 cppreference 的 C++23 编译器支持表，gcc 15、MSVC 19.51 起才实现。Windows 工程用 v145 工具集，跟着这条规则走，用例全过；CI 用 gcc 13.4，循环还没开始快照就析构了，读的是已经释放的内存。
- **第二种**：快照在这条语句结束时析构，下一行起指针就悬空了，两个平台都错。这两处在 `FledPlayerOnWinningTeamGetsNoReward`、`DeadPlayerOnWinningTeamGetsNoReward` 里，读的是「逃没逃掉」「死没死」两个标志。Windows 的 Debug 运行库会把释放的内存填成 0xDD，读出来恒为真，循环第一轮就结束：用例一直是绿的，却没测到它想测的东西。（这一条按运行库的行为推断，没有实测。）
- **修法**：先把快照存下来，再从里面取。循环用带初始化语句的写法，作用域仍然只在循环里：
  `for (const auto snapshot = engine.BuildStateSnapshot(); const auto& actor : snapshot.actors())`
- **守卫**：`tools/scripts/tests/test_cpp_dangling_temporaries.py`，扫 `cpp/libs`、`cpp/nodes`、`cpp/tests` 的全部源码，随 CI 的 `test_cpp*` 跑。拿改之前的源码跑，正好报出这 26 处；12-13 对全仓 3116 个 range-for、7335 处指针或引用的初始化，没有误报。第二种只查返回 protobuf 消息的函数，因为整数、枚举、pair 按值传给查找函数是正常写法。认不出来的写法写在它的头注释里。

### 4.2 其余风险

| 风险 | 怎么挡 |
|---|---|
| 改了 `.vcxproj`，没有重新生成 `CMakeLists.txt` | `test_cpp_generated_cmakelists_in_sync.py`（原有） |
| 新加的测试文件没登记进 `.vcxproj`，两个平台都不编译，也不报错 | 同一个守卫里新加一条：`cpp/tests` 的工程目录里，写了用例的 `.cpp` 必须登记（12-22 起连没有工程的目录和 `cpp/nodes/*/tests` 一起查，见 9.4） |
| 用例从工程里掉了，还显示绿 | 判定步骤要求输出里有 `ModernSkillCatalogTest` |
| 有人为了变绿排除或跳过用例 | 规范里写明不许（cpp-runtime-and-build.md §5）；`ModernSkillCatalogTest` 的计数断言在夹具 SetUp 里，排除整组等于什么都没测 |
| 并发组 `cancel-in-progress`：后一次推送会取消前一次 | 后一次包含前一次的改动，不漏测；被取消的那次提交自己没有结论（12-22 改：只有 PR 还这样，main 上正在跑的不取消，见 9.4） |
| 缓存装不下 | 退化成冷编译，变慢但不会红；job 上限 240 分钟 |
| `--relwithdebinfo` 定义了 `NDEBUG`，`assert` 不生效 | 这组用例没有死亡测试，不靠 `assert` 判定 |
| Linux 和 Windows 的战斗结算不一致 | 核对过：所有 `std::sort` 的比较最后都落到唯一键；两个 `unordered_map` 只按键查，从不遍历；随机数是 `mt19937_64` 加手写换算，不用各平台实现不同的分布类 |

## 5. 步骤分析

1. **先修测试源码，再接 CI。** 26 处读已析构对象的写法不先修，第一次跑就会红在已知问题上，真问题反而被盖住。
2. **一层一层往上加，节点的编译路径不变。** 生成器支持测试工程 → 构建脚本加 `--tests` → Dockerfile 加测试阶段 → 工作流加编译和运行两步。
3. **最后补守卫和文档。** 这次查出的两类问题各补一条检查，挡住同一类写法。

## 6. 执行步骤（改了什么）

| 文件 | 改动 |
|---|---|
| `cpp/tests/turn_battle_engine_test/*.cpp` | 26 处改为先存再读；`ranked_battle_test.cpp` 补 `#include <initializer_list>` |
| `tools/archived/vcxproj2cmake.py` | 新增 `"test"` 类型：产物放 `build/cpp/tests`；`add_subdirectory` 子模块里的 googletest；只链 `gmock`、`gtest`，测试自带 `main`（12-22 修订：googletest 由构建脚本编一份共用，另加链 `gtest_main`，见 9.4） |
| `cpp/tests/turn_battle_engine_test/CMakeLists.txt` | 生成器产物，新增 |
| `tools/scripts/build_linux.sh` | `--tests` 只编 `TEST_PROJECTS`，并检查可执行文件存在 |
| `deploy/k8s/Dockerfile.cpp` | builder 只拷编译用到的目录；运行环境抽成 `runtime-base`；新增 `tests-builder`、`tests` 两个阶段；生产镜像仍是默认的最后一个阶段 |
| `.github/workflows/cpp-build-ci.yml` | 触发路径、PR 条件、子模块清单、编译和运行两步；契约步骤对 `--tests` 也跑一遍 dry-run |
| `tools/scripts/tests/test_cpp_dangling_temporaries.py` | 新守卫，见 4.1 |
| `tools/scripts/tests/test_cpp_generated_cmakelists_in_sync.py` | 加「写了用例的文件必须登记进工程」 |

~~再接一个测试工程要改四处~~（12-18 修订：现在只改 `cpp/tests/linux_ci_tests.txt` 一处，见 9.4）。只接在 Linux 上编得过的；依赖 Windows 专有代码的，先把那部分拆开。

## 7. CI 实况（2026-12-15 至 12-17）

| 运行 | 提交 | 结果 | 内容 |
|---|---|---|---|
| 49492466600 | `7a42bd5f6`（接入） | 红 | gcc 编译错误：`combat_damage_rules.h` 用了 `std::isfinite`、`std::ceil`，却没有包含 `<cmath>`。MSVC 经别的头文件间接带进来，所以 Windows 一直编得过；Linux 上节点也编得过，测试的 `pet_cultivation_test.cpp` 先包含了它才报错 |
| 49505772309 | `8d07bd0b1`（补 `<cmath>`） | 红 | 560 条里 5 条失败，都是规则或配表变了、用例没跟上：受控单位不收手动指令、减耗最多减 30%、投降投票的成功返回值、绑定银两成了合法货币、帮战灵脉镇守使不发普通奖励 |
| 49517475960 | `3abf28a5f`（改这 5 条用例） | 绿 | 560 条全过 |
| 此后 15 次 | 到 `fe2e71d89` | 14 次绿，1 次被后一次推送取消 | 推送和每日定时都有 |

**耗时（实测）**：真编节点 32–49 分钟，编测试 3–6 分钟，跑 560 条约 1 秒（gtest 自报 133 毫秒）。只改表或地图数据时，两步编译各十几秒，整个 job 6–8 分钟，大部分时间花在清磁盘和拉子模块上。

**5 条用例的改法核对过**：都是用例跟着规则改，没有放宽断言去凑绿。投降投票那条：`SubmitSurrenderVote` 成功时返回 0，唯一的调用方 `battle_room_manager.cpp` 也按 0 判成功；12-10 新写的用例误以为它返回 `kSuccess`（1000）。同一个引擎里 `ValidateAction` 成功返回 1000，两种成功码并存，正是这条用例写错的原因；统一成一种另行处理。（12-18 已统一：`SetActorAuto`、`SubmitSurrenderVote`、`UpdateBattlePrep`、`SubmitBattlePing` 成功都返回 `kSuccess`，调用方与用例一律与 `kSuccess` 比较，这条用例改回按 `kSuccess` 断言；守卫 `tools/scripts/tests/test_cpp_tip_success_code.py`（12-21 由 `test_cpp_battle_tip_success_code.py` 更名并扩到全仓）挡住再回 0。见 `docs/PROGRESS.md` 同日条目。）

## 8. 没采纳的做法

| 做法 | 为什么不用 | 什么时候再考虑 |
|---|---|---|
| Windows runner 上跑 MSBuild | 线上不是 Windows；要 v145 工具集，CI 上也没有现成的 Debug 第三方库，从源码编一整套比 Linux 慢得多 | 需要守住只在 MSVC 上才有的行为时 |
| 单独一个 workflow 或 job | 重复清磁盘、拉子模块、编库，缓存放不下两份 | 缓存改用镜像仓库（ghcr.io）之后 |
| 在 `docker build` 的 `RUN` 里跑测试 | 层被缓存就不执行，只改表时显示绿却没跑 | 不考虑 |
| 把配置表打进测试镜像 | 改一张表就要重做镜像层，丢掉「只改表几分钟出结果」 | 不考虑 |
| 单独切一个「编到 battle 为止」的阶段 | 只改 scene 时估计能省约 17 分钟，但构建脚本要多切一刀，边界不干净 | 测试反馈慢到影响干活时 |
| 删掉 builder 层里的 `.build` 中间产物 | 能让最大的一层小约 1.8 GB，缓存更宽裕，但和这次的目标无关 | ~~缓存被挤掉、开始冷编译时~~（12-22 已做：缓存只剩 0.4 GB，节点又正好要整个重编一次，见 9.4） |
| 只给测试工程开 ASan | abseil、protobuf 的头文件在 ASan 下换一套内存布局（例如 abseil 的 `ABSL_SWISSTABLE_ENABLE_GENERATIONS`），和没开 ASan 的库链在一起会对不上。`redis_lifecycle_test` 不链项目的库，不受这条限制，已开（9.4） | 连依赖一起出一套 ASan 构建，按天跑 |
| 把其余 30 个测试工程一起接进来 | 先用一个证明这条路走得通；它们各自可能有 gcc 不兼容和 Windows 专有依赖，一起接会让 CI 红在别处 | 12-22 已全部接入，见第 9 节 |

## 9. 其余测试工程接入（2026-12-18 至 12-22）

> 状态（12-22）：能接的全部接完，代码由 Claude Code 写（第一批 Opus 5.5，其余 Opus 5.6）。**未编译、未运行**，提交推送后看 CI 首跑，结果补在 9.7。
> 原计划一批一推、看过 CI 再接下一批；负责人 12-22 要求一次写完，改成三批一起推。
> 9.2、9.3 里没人用的 7 处，负责人同意后已在 12-22 删掉。

### 9.1 需求分析

- `cpp/tests/` 有 31 个 gtest 工程，接进 CI 的只有 `turn_battle_engine_test`。其余 30 个只能由 Gemini 在 Windows 上手跑 `tools/scripts/run_cpp_tests.ps1`，第 3 节「没有机器跑的测试一定会过期」对它们一样成立。
- 要达到：Linux 上编得过的全部在 compile-nodes 里编译、运行；接不了的写明原因，以及谁、什么时候跑；没有工程的测试文件逐个定去留。
- 约束同第 1 节，另外：不为变绿跳过或删用例；要连 Redis、Kafka、MySQL 的用例不进这个 job（runner 上没有这些服务）。

### 9.2 盘点

用例数是 12-22 按源码里的 `TEST` 宏数的，参数化用例只算一条，实际条数以 gtest 输出为准。

| 去向 | 工程 | 依据 |
|---|---|---|
| 第一批，已接，271 条 | `buff_test`、`client_endpoint_test`、`cool_down_time_test`、`ecs_context_test`、`message_limiter_test`、`node_sequence_test`、`proto_field_checker_test`、`readfile2string_test`、`reward_test`、`snow_flake_test`、`time_meter_test`、`time_util_test`、`timer_destroy_test`、`timer_queue_unit_test` | 纯逻辑，或只读 `bin/etc` 与配置表；Windows 专有代码都在 `#ifdef _WIN32` 里 |
| 第二批，已接，515 条 | `agones_lifecycle_test`、`aoi_delivery_test`、`aoi_test`、`configuration_table_test`、`kafka_command_test`、`missions_test`、`player_landing_test`、`skill_test` | 依赖面更大（scene 的系统、Kafka 客户端）。`kafka_command_test` 逐条看过：只测命令的构造、编解码和校验，从不连 Kafka；读不到配置才跳过的用例，CI 挂了 `bin/etc`，会真跑 |
| 第三批，已接，3761 条 | `bag_test`、`cross_zone_test`、`currency_test`、`muduo_grpc_test`、`routing_identity_test`、`rpc_controller_test` | 最大的几个。13 处死亡测试逐条看过，见 9.5 |
| 单独编，已接 | `redis_lifecycle_test`（产出 `redis_lifecycle_test`、`timer_queue_lifecycle_test` 两个程序） | 没有 `.vcxproj`，`CMakeLists.txt` 是手写的，见 9.3、9.4 |
| 已删（12-22） | `consistent_hash_node_test` | 被测的 `engine/core/utils/hash/consistent_hash_node.h` 已删，Windows 上也编不过；`run_cpp_tests.ps1` 早已把它排除 |
| 已删（12-22） | `mrediscli_test` | 引用的 `c2gw.pb.h` 已不存在，同上 |

game.sln 之外的 6 个工程（`aoi_delivery_test`、`consistent_hash_node_test`、`ecs_context_test`、`mrediscli_test`、`muduo_grpc_test`、`rpc_controller_test`）此前没有任何 CI 编它们；`run_cpp_tests.ps1` 按工程路径编，Gemini 手跑时其中 4 个会跑，两个坏工程被它排除，12-22 已删。这 4 个现在也由 CI 跑。

### 9.3 没有工程的测试文件

| 文件 | 现状 | 去留 |
|---|---|---|
| `cpp/tests/redis_lifecycle_test/` | 只有 Linux 用的 `CMakeLists.txt`：Debug 加 ASan/UBSan，自己从源码重编 muduo-linux 和覆盖层，用假的回环服务端，不连真 Redis | **已接**，产出 `redis_lifecycle_test`、`timer_queue_lifecycle_test` 两个程序。有记录的最后一次实跑，前者是 11-02，后者是 10-21；之后只在进度里写着「有环境时跑一轮」，没有人固定跑 |
| `cpp/nodes/gate/tests/gate_security_test.cpp` | 31 条，只用头文件和 ssl/crypto；文件头写着用 g++ 手工编 | **已接**：登记进 `routing_identity_test`（它本来就编 `cpp/nodes/gate/tests/` 下的其他文件），Windows 和 Linux 都会跑，文件头注释同步改了 |
| `cpp/tests/combat_ai_test/` | 自带 `main`、用 `assert` 的 4 个函数，`NDEBUG` 下 `assert` 不生效，原样编进来等于没测 | **已并入**。12-18 盘点时漏看了：`turn_battle_engine_test/combat_ai_gtest.cpp`（11-20 加入，随这个工程一起在 CI 里跑）就是它的 gtest 版，但断言少一些。少的已经补进去：未知动作与越界入态在回调之前就拒绝、转移动作排在离开与进入之间、`BeforeAny` / `AfterAny` 钩子的次序、取消后不再往下跑、祖先态判定、每只怪各有一份黑板、冷却期间落回普通分支、选招与同分决胜。旧目录没有独有的内容了，12-22 **已删** |
| `cpp/tests/double_buffer_queue_test/` | 被测的 `core/utils/data_structures/double_buffer_queue.h` 没有产品代码用；测试本身编不过（`CanProcessFixedBudgetPerFrame` 用了作用域外的 `value`），从没编过 | 12-22 **已删**，连同这个头文件和它的说明文档。跨线程投递一直用 muduo 的 `EventLoop::queueInLoop`，它本来就是锁内只追加、整批换出再执行，不需要另一个双缓冲队列 |
| `cpp/tests/duration_test/` | 被测的 `DurationManager.h` 已删，还包含 MSVC 专有的 `<xstddef>` | 12-22 **已删** |
| `cpp/tests/test_adapters/` | 两个桩文件，没有用例，没有任何工程引用 | 12-22 **已删** |
| `cpp/tests/aoi_test/mock_view.cpp`、`cpp/tests/skill_test/mockview.cpp` | 旧 `ViewSystem` 的桩，没有用例，两个工程都不编它们 | 12-22 **已删** |

### 9.4 设计分析

| 决定 | 理由 |
|---|---|
| 接哪些、点名哪组用例只写在 `cpp/tests/linux_ci_tests.txt` 一处；生成器、`build_linux.sh --tests`、工作流、守卫都读它 | 原来要改四处（第 6 节），漏一处就会出现「编了没人判」或「判了没编」。清单在 `cpp/tests/` 下，builder 阶段不拷这个目录：加一个工程只重编测试，不重编节点。否则每批都要把节点重编 30–50 分钟，还在快满的缓存里再写一份 1.8 GB 的 builder 层 |
| 新工程排在全部 16 个库之后生成，链全部库 | 它们在 Windows 上大多链 scene、gate。静态库里用不到的成员不进可执行文件，多链不改变结果。`turn_battle_engine_test` 仍排在 battle 之后、scene 之前（第 2 节），生成器跳过清单里的它 |
| googletest 由 `build_linux.sh --tests` 编一份，全部测试工程链接它 | 原来每个工程各 `add_subdirectory` 一份。CI 实测每份 13 秒（gtest 9.2 秒、gmock 3.4 秒），29 个工程就是 6 分多钟的重复劳动。vcxproj 里的 googletest 源文件照旧不编，再编一份会重复定义 |
| 测试工程一律加链 `gtest_main` | 9 个工程不写 `main`（Windows 工程自己编 `gtest_main.cc`）。静态库里的 `main` 只在可执行文件缺 `main` 时才被取出，自带 `main` 的不受影响 |
| 只加给个别源文件的头文件目录，并到测试工程的目录之后 | `routing_identity_test`、`rpc_controller_test` 直接编节点目录里的源文件，目录写在单个文件上。CMake 里逐个文件设置要多出一大段；逐个 `#include` 比对过，并在后面找到的是同一个头。库和节点不这样做：`core` 也有这种目录，它在 Linux 上用不着 |
| 产物名取 vcxproj 的 `TargetName`，没有就取 `ProjectName`，最后才取文件名 | 6 个工程的文件名和工程名不同（`message_limiter.vcxproj` 产出 `message_limiter_test`），按文件名取，Linux 与 Windows 的产物名对不上 |
| 头文件目录去掉 `$(MSBuildThisFileDirectory)`、`$(ProjectDir)` | 这两个宏就是工程目录，CMake 的相对目录本来就相对工程目录；不去掉会把宏原样写进 `CMakeLists.txt` |
| 手写 `CMakeLists.txt` 的工程在清单里写三列（产物名、点名的用例组、工程目录），按 Debug 加 ASan/UBSan 单独编 | 项目库里的 muduo 带 `NDEBUG`，`EventLoop::removeChannel` 等处的断言不生效，「回调里撤掉连接」这类错误只有这个工程查得出。它自己重编 muduo，不链项目的库，所以第 8 节说的布局问题与它无关。一个工程可以产出多个程序，所以产物名和目录分两列写 |
| UBSan 编成不可恢复（`-fno-sanitize-recover=undefined`） | UBSan 默认只打印一行，退出码仍是 0，CI 会判绿。写在工程里，谁来跑、带不带 `UBSAN_OPTIONS` 都会红 |
| 测试镜像从编译镜像里拷 `libasan.so.8`、`libubsan.so.1` | 运行库在 gcc 自己的 `/usr/local/lib64`，运行环境里没有。只进测试镜像，生产镜像不变 |
| `--tests` 一个工程编不过接着编下一个，同一工程内 `make -k` | 一次推送就能看到全部编译错误。三批一起推之后，这一条更要紧 |
| 每个工程一个容器、限时 10 分钟，一个红了接着跑下一个，最后一起判 | 一次看到全部失败；卡死的用例不会把 job 拖到 240 分钟 |
| 每个工程点名一组用例；镜像里的程序和清单必须一一对上 | 第 3 节「绿要有证据」推广到每个工程：用例掉出工程、工程掉出构建、编出来却没登记，都会红 |
| 判定里不写「某命令 `\|` `grep -q`」 | 步骤开着 `pipefail`，`grep -q` 一命中就退出，前面的命令可能收到 SIGPIPE，整条管道算失败，好的工程会被误判成「不在镜像里」。对日志文件直接 `grep`，对名单用字符串匹配 |
| 守卫：`cpp/tests/*`、`cpp/nodes/*/tests` 里写了用例的 `.cpp` 必须有工程编它；`cpp/tests` 的每个测试工程必须在清单里，或在守卫的 `NOT_IN_LINUX_CI` 写明原因 | 接完这一次，下一个新工程照样可能忘了接，又变成没人跑。都加在 `test_cpp_generated_cmakelists_in_sync.py` 里，随 `test_cpp*` 每次跑；目录删掉后表里留着旧行也会红 |
| `tests-builder` 整个拷 `cpp/tests/` | 测试工程之间互相引用源文件（`cross_zone_test` 编 `muduo_grpc_test` 的 `muduo_test_loop.cpp`），逐个 COPY 容易漏；整个目录 8.4 MB |
| builder 编完节点，在同一层里删掉各工程的 `.build` | 目标文件和 CMake 中间产物后面没人用：测试只链 `lib/`，运行镜像、符号和调试镜像只取 `bin/`。这一层是缓存里最大的一项，只改测试时也要先把它拉下来。生成器和构建脚本改了，节点反正要整个重编一次，这时一起做不多花一轮；单独做要多花一轮 30–50 分钟。必须写在同一条 `RUN` 里，另起一条删不掉上一层的体积 |
| main 上正在跑的不取消，排队的只留最新一次；PR 照旧取消旧的。并发限制只放在 compile-nodes 上 | 这个 job 从 40–60 分钟变成 60–90 分钟。12-17 一天有 10 次提交，其中 4 次离下一次不到 75 分钟：照原来「后一次取消前一次」，这 4 次都跑不完；推送再密一点，就哪一次都没有结论，编了一半的节点也白编。不取消正在跑的，每一到一个半小时必有一个结论，编好的层也进了缓存。静态契约那个 job 几分钟就完，不排队 |
| 测试步骤的缓存改为 `mode=min` | `tests-builder` 的层主要是测试程序，输入一变就整层重编，存下来用不上，却要在 10 GB 里再占一份；输入没变时最终镜像的层照样整步命中 |

### 9.5 漏洞分析

**接入时查出并修掉的问题**（都是读代码和静态检查查出来的，等 CI 首跑证实）：

| 问题 | 原因 | 修法 |
|---|---|---|
| `time_util_test.cpp` 在 Linux 上编不过 | 包含了只有 Windows 版 muduo 才有的 `muduo/base/CrossPlatformAdapterFunction.h`，没用到 | 删掉这一行 |
| `time_util_test.cpp` 两条「本地时间不早于 UTC」会偶发红 | 被比较的两个函数读的都是 UTC，先读的那次恰在毫秒或秒边界前就差 -1 | 允许 -1；上限常量从无符号改成有符号，否则 -1 和它比较时会被当成一个极大的数，照样红 |
| `redis_cluster_logic_test.cpp` 读已释放的内存 | `offendingKey` 是 `string_view`，指向临时的应答缓冲，整条语句一结束缓冲就没了。与 4.1 的第二种同类；4.1 的守卫只查 protobuf 消息，认不出这种 | 先把应答存成变量，再取 `offendingKey`。这个文件也由 `redis_lifecycle_test` 编，以后再犯由 ASan 判红 |
| `player_handoff_gate_test.cpp` 的 `SkillServiceIsListedPerMethod` 过期 | 技能服务后来加了可以重放的方法，用例里写死的判断没跟上 | 改成一份名单，列出 13 个可以重放的方法；其余方法一律必须不可重放，名单里有服务没有的方法名也红 |
| `festival_navigation_test.cpp` 的可走格数过期 | `fe2e71d89` 重烘了瀑布镇（地图 34），25021 变成 44495 | 改成 44495；其余 8 张地图的格数逐张比对过，都一致 |
| `persist_round_trip_test.cpp` 会红：11 种存盘类型没进样例 | 这条用例要求「能存进玩家档的每种类型都至少有一份样例」，后来加的 11 种都没补：技能方案、宠物的两种预设、改名单、待发的礼物、装备固定词缀、封印技能书、广告台账、战斗构筑收藏、五行塔、江湖 | 每种补一份会存下来、读回来不会被清掉的样例 |

**其余风险**：

- **首跑多半会红几处，先查用例，不急着改代码。** 能静态核对的都核对了：头文件（31 个工程的 `#include` 逐个解析）、gcc 专有的编译差异、地图数据、装备词缀上限。核对不了的是「用例的期望值还对不对」。风险最大的是 `bag_test`：1374 条，最后一次全量记录是 10-30 的 760/773，之后只有按组跑的记录。处理办法照规范 §5：规则或配表有意变了就改用例，否则改代码；不许跳过。
- **要连外部服务的用例**：没设环境变量就 `GTEST_SKIP`，在 CI 里显示为跳过，不算失败。逐条核实过，只有下面这些；其余要连「服务端」的用例连的都是进程内的回环服务端。

  | 用例 | 要的服务 | 环境变量 |
  |---|---|---|
  | `bag_test` 的 `player_battle_settlement_test.cpp` 2 处 | Redis | `MMORPG_TEST_REDIS_ADDR` |
  | `currency_test` 的真 Redis 用例 | Redis | `MMORPG_TEST_REDIS_ADDR` |
  | `muduo_grpc_test` 的 `go_interop_test.cpp` | Go 路由服 | `MUDUO_GRPC_INTEROP_ROUTER`、`MUDUO_GRPC_INTEROP_MAX_AGE` |
  | `muduo_grpc_test` 的 `server_interop_test.cpp` | Go 写的 gRPC 客户端（`go/shared/grpcinterop`） | `MUDUO_GRPC_SERVER_INTEROP_PORT` |

  由 Gemini 在本机起好服务后用 `run_cpp_tests.ps1` 跑，改到战斗锁、货币扣减或 muduo_grpc 时跑。
- **`--relwithdebinfo` 定义了 `NDEBUG`**：13 处死亡测试里，12 处的退出来自产品代码自己的检查，不靠 `assert`；剩下一处 `bag_java_parity_test.cpp` 用的是 `EXPECT_DEBUG_DEATH`，`NDEBUG` 下只执行那条语句、不要求退出。没有一组用例靠 `assert` 判定。
- **编译变慢**：全部测试约 260 个源文件。按 CI 实测（`turn_battle_engine_test` 26 个文件、4 个并行、157.6 秒）推算，测试整层重编约 25 分钟，ASan 那个工程另加两三分钟，整个 job 从 40–60 分钟变成 60–90 分钟。只改测试不重编节点，约 30 分钟；只改表两步编译都命中缓存，仍是 6–8 分钟。
- **缓存**：12-22 已用 9.58 GB / 10 GB（122 项；最大是 builder 层 1.78 GiB，十几份 setup-go 缓存各约 350–480 MB）。31 个测试程序去掉调试信息、压缩后估计约 220 MB，只存一份（`mode=min`）。生成器和构建脚本都改了，节点要重编一次，会再写一份 builder 层，旧的按最久未用淘汰，最先被挤掉的是 setup-go 那些。新的 builder 层不再带 `.build`，会比旧的小，小多少首跑后看缓存列表。
- **本机 Docker 调试栈会提示 SDK 过期**：`build_docker_cpp_debug.py` 把整个 `Dockerfile.cpp` 算进 SDK 指纹，改哪个阶段都会报「SDK 依赖输入已变化」。依赖阶段没有变，照提示跑 `python -X utf8 -B tools/scripts/refresh_docker_cpp_sdk.py` 重新登记即可。
- **ASan 在 CI 的机器上能不能跑**：内核 `vm.mmap_rnd_bits` 是 32 时，gcc 13 的 ASan 会随机崩在启动阶段。GitHub 的 Ubuntu 镜像已经设成 28（`actions/runner-images` 的 `configure-environment.sh`）；gcc 官方镜像编出来的程序默认又不是位置无关的，撞不上那段地址。以后换自建 runner 要先看这个值。泄漏检查要用 `ptrace`，Docker 在 4.8 以上内核默认放行，不用给容器加权限；真被拦下会打印 `LeakSanitizer has encountered a fatal error`，不会装作通过。

### 9.6 步骤分析

1. **第一批**：生成器、构建脚本、Dockerfile、工作流一次改好，再接 14 个依赖最少的工程。之后加工程只改清单。
2. **第二、三批**：先在本地静态核对（Windows 专有头、`_WIN32` 外的平台代码、外部服务、死亡测试、gcc 与 MSVC 的差异），查出的问题当场改，再加进清单。
3. **没有工程的文件**：先看它测的东西还在不在、有没有别处已经测了，再决定接、并或删。
4. **补守卫**：让「没人跑」以后会红。
5. **推送之后**：看 CI 首跑，按摘要页逐个工程处理；全绿后把 9.7 的结果补上。

### 9.7 执行步骤与 CI 实况

| 文件 | 改动 |
|---|---|
| `cpp/tests/linux_ci_tests.txt` | 新增：29 个生成的工程各一行，手写的工程两行（三列） |
| `tools/archived/vcxproj2cmake.py` | 读清单生成测试工程；产物名取 `TargetName` / `ProjectName`；去掉两个工程目录宏；合并只加给个别源文件的目录；不再各编一份 googletest，改链共用的那份和 `gtest_main` |
| `cpp/tests/*/CMakeLists.txt` | 生成器产物：新增 28 个，`turn_battle_engine_test` 的跟着变 |
| `tools/scripts/build_linux.sh` | `--tests` 读清单；先编一份 googletest；再编手写的那个工程；编不过的最后一起列出 |
| `deploy/k8s/Dockerfile.cpp` | builder 编完删 `.build`；`tests-builder` 整个拷 `cpp/tests/`；`tests` 带上 ASan/UBSan 运行库 |
| `.github/workflows/cpp-build-ci.yml` | 步骤与 job 改名；读清单逐个跑、限时、点名；缓存 `mode=min`；main 上不取消正在跑的 |
| `cpp/tests/redis_lifecycle_test/CMakeLists.txt` | UBSan 编成不可恢复 |
| `cpp/tests/routing_identity_test/routing_identity_test.vcxproj`、`cpp/nodes/gate/tests/gate_security_test.cpp` | 登记这个文件；文件头写明由谁编、谁跑 |
| `cpp/tests/turn_battle_engine_test/combat_ai_gtest.cpp` | 补上旧 `combat_ai_test` 里多出来的断言，见 9.3 |
| `cpp/tests/` 下 `time_util_test`、`rpc_controller_test/redis_cluster_logic_test.cpp`、`cross_zone_test/player_handoff_gate_test.cpp`、`bag_test/festival_navigation_test.cpp`、`bag_test/persist_round_trip_test.cpp` | 见 9.5 的表 |
| `tools/scripts/tests/test_cpp_generated_cmakelists_in_sync.py` | 两条新守卫，见 9.4；`NOT_IN_LINUX_CI` 现在是空表 |
| 删掉的 16 个文件，见 9.2、9.3 | 一起改的：`core.vcxproj` 和 `.filters` 各去一行，`run_cpp_tests.ps1` 的说明，`gen_docs_index.py`，`docs/notes/` 里把那个队列当依据的几行 |

| 内容 | 提交 | CI 运行 | 结果 |
|---|---|---|---|
| 三批 28 个工程，加 `redis_lifecycle_test` 的两个程序 | 未提交 | — | — |
