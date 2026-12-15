# 只有冒烟才暴露的问题：怎么变成自动门禁

> 状态：2026-12-10 Claude Code 起草。第 6 节「已落」的检查里，Python 守卫已在本机实跑；Go 测试 **未编译、未运行，待 Gemini 验证**。第 7 节的三路后续工作各开一个窗口做。Java 版：本文只涉及本仓的构建、测试与启动脚本，没有客户端契约变化；Java 仓的同类门禁待做。
> 起因：[2026-12-10 事故报告](../ops/incident-battle-create-crash-and-unknown-recovery-hang-2026-12-10.md)（A1、A2、B1、B2、B3 与 §6.1、§6.2）。Gemini 在该报告 §7.3 提了四层补强方案，本文是对它的审核与定案。

## 0. 负责人原话

> 「这些问题怎么加多点测试用例测这种，这种只有冒烟测试才会知道问题，但是我是纯ai开发，压力和冒烟以及正常的测试用例不够，那到线上就会出现问题」（2026-12-10）

## 1. 需求分析

要解决的不是「再多写几条单测」，而是三件事：

1. 这两天的问题为什么全靠人进客户端点才发现；
2. 每一类问题换成机器来发现，最便宜的办法是什么；
3. 纯 AI 开发没有人盯着，谁来看结果、看到红了之后怎么办。

约束：Claude Code 不跑编译和测试（[AI 协作分工](../rules/ai-workflow.md)），Gemini 跑；本机全核编译会把宿主机打挂，Go 用 `GOMAXPROCS=2`、`GOFLAGS=-p=2`，C++ 串行 `/m:1`；不为测试开新线程、不碰生产集群。

## 2. 先说最要紧的发现：门禁早就有，红了两周没人看

查的是 GitHub Actions 在 `main` 上的记录（2026-12-10 晚用 `gh run list` 只读查询，每个工作流取最近 60 次）：

| 工作流 | 最近一次 | 最近 60 次里的成功 |
|---|---|---|
| Go 全模块门禁 | 失败（12-10） | 0 次，最早一次是 11-26 |
| C++ 构建门禁 | 失败（12-10） | 0 次，最早一次是 11-27 |
| Login Path Tests | 失败（12-10） | 0 次，最早一次是 11-26 |
| 导表器单元测试 | 失败（12-10） | 0 次，最早一次是 11-20 |
| 部署配置契约测试 | 被取消（12-10） | 0 次，最早一次是 11-21 |
| 玩家文字字段送检守卫 | 失败（12-10） | 最后一次成功是 11-27，之后 49 次都没过 |
| 日志文案英文守卫 | 成功 | 正常 |

当前提交 `2209dc302` 上「Go 全模块门禁」红了 11 个模块：`robot`、`go/trade`、`go/table_sync`、`go/shared`、`go/scene_manager`、`go/player_inbox`、`go/match`、`go/mail`、`go/guild`、`go/friend`、`go/chat`；绿的是 `schemamigrate`、`rank`、`proto`、`player_locator`、`payment`、`login`、`db`、`data_service`、`content_guard`、`client_rpc_router` 和存盘结构台账。

各模块的第一处报错（`gh run view 48503161566 --log-failed`）：

| 模块 | 第一处报错 |
|---|---|
| `go/scene_manager` | `holder_lease_test.go:264:40` 与 `:290:40` 参数类型不对，编不过 |
| `go/mail` | `internal/data/sweep_test.go:58:12: string literal not terminated`；`TestPrebuiltZeroSeries` |
| `go/guild` | `guild_emblem_refund_flow_test.go:30:9: undefined: newEconomyFlowEnv` 等四个未定义标识符 |
| `go/chat` | `internal/svc/world_push.go:9:2: package chat/generated/pb/game is not in std` |
| `robot` | `vendor/proto/mail/mail_admin.pb.go:49:22: undefined: base.AdminApproval` |
| `go/friend` | `TestEtcYamlContractValues` |
| `go/player_inbox` | `TestEnsureSchema`、`TestNewServiceContextWiresDependencies` |
| `go/table_sync` | `TestVerifyDirManifestAcceptsRealExporterOutput` |
| `go/match` | `TestLoadGeneratedTablesIncludesBossTrialsAndColdStartWhitelist`、`TestBuildFromRealTables` |
| `go/shared` | `shared/generated/table` 失败；`TestVerifyTableDirManifestMatchesRealRepoTables` |
| `go/trade` | 退出码 1，报错行本次没有摘到 |

`go/scene_manager` 那一条就是事故报告 §6.1：上面这次运行是 12-10 03:17（本机时间）触发的，当时就红在这一行；Gemini 是当晚 20:31 手工跑测试才撞到的，中间隔了 17 个小时。（前一个提交 `17b25fe83` 的那次运行同样是失败，日志本次没有拉。）

所以第一位的问题不是缺门禁，是**门禁的结果没有进入任何人的工作流程**。在这个前提下再加多少层测试，结果都一样：红了没人看。下面每一层都以「有人读、读到红就停」为前提。

没有查的：`C++ 构建门禁`、`Login Path Tests`、`导表器单元测试`、`玩家文字字段送检守卫` 四个工作流的失败日志本次没有拉；上表的报错是提交 `2209dc302` 上的，工作区里可能已经改掉了一部分。

## 3. 设计分析：这两天的问题各自该由哪一层挡住

| 问题 | 性质 | 事发前有没有信号 | 最便宜的挡法 |
|---|---|---|---|
| A1 旧 `.obj` 与新协议头错位，`battle.exe` 建房即崩 | 构建产物与源码不一致 | 没有 | 构建后逐个 `.obj` 对照它包含的头文件的修改时间（已落，第 6 节） |
| B1 `go/match` 引用已删的协议字段，编不过 | 编译错误 | CI 会红，但一直红着 | 把 CI 修绿并盯住；提交前对改过的模块跑 `go vet ./...` |
| §6.1 `go/scene_manager` 测试编不过 | 编译错误 | CI 当天就红在这一行 | 同上 |
| B2 `chat -migrate` 的建表语句不在围栏白名单里 | 两个包之间的隐式约定 | 启动输出里一行警告，收尾仍是绿色的 `Server started` | 跨包契约测试（已落）；启动收尾把被跳过的服务用红字点名（已落）；真库迁移冒烟（第 7 节 B） |
| B3 只读事务撞写者围栏，MySQL Error 1792 | 假库单测走不到的真库行为 | 没有 | 源码扫描禁掉只读事务（已落）；真库接口冒烟（第 7 节 B） |
| A2 建房途中战斗服崩溃，卡「连接战斗中」32 分钟 | 故障路径上少接了一根线 | 没有 | 按源码结构核对接线的测试（已落）；故障注入演练（第 7 节 C） |
| §6.2 清理窗口里进场被拒，弹 3023 | 时序竞态 | 没有 | 单测钉住等待与重做（已落）；故障注入演练（第 7 节 C） |

七个问题里，两个是 CI 已经报出来的，三个能改成不用起服的静态检查，两个必须真的跑起来才能看到。

## 4. 思想分析

1. **红的门禁没人读，等于没有门禁。** 纯 AI 开发里没有「同事路过看一眼」，所以读结果必须写成流程里的一步，而不是靠自觉：开工先看主分支 CI，推送之后回来看这次提交的结果，红了先修。
2. **冒烟每抓到一个问题，就补一条不用起服的检查，挡住它那一类。** 冒烟贵、慢、要人看；静态检查秒级、每次改动都能跑。A1 补的是「所有 `.obj` 都不比头文件旧」，不是「`equipment_battle_effects.obj` 要重编」；B3 补的是「全仓不开只读事务」，不是「`LoadRankedProfile` 别开」。
3. **确实要跑起来才知道的，让机器判结果。** 起服、跑机器人、扫日志，输出一个退出码。靠人看日志里有没有 ERROR，迟早会漏（B2 的警告就是这么漏的）。
4. **故障路径要成矩阵。** 有中间状态的流程（成局、进场、换手、结算），对每个中间状态做「这时候杀掉 A」「这时候重启 B」。A2 和 12-09 的进场屏障都是正常路径全绿、只有中间态崩溃才出事。
5. **信号要出现在收尾。** 中途的一行警告会被后面的输出盖过去；最后一行是绿的，人和 AI 都会当成全过了。

## 5. 对 Gemini 四层方案的审核（事故报告 §7.3）

| Gemini 的提法 | 定案 | 理由 |
|---|---|---|
| 第 1 层：提交前跑 `go test -run=^$ ./...` 把编译错误挡在合入前 | 采纳，写法调整 | CI 的「Go 全模块门禁」本来就对每个模块跑构建、vet 和测试，缺的是有人读（第 2 节）。本机由 Gemini 在提交前对改过的模块跑 `gofmt -l .`、`go vet ./...`（vet 会编译测试代码）、`go test ./... -count=1`，都带低核参数 |
| 第 1 层：改了 `proto/**` 就在 CI 里跑生成器并检查没有差异 | 原则采纳，交第 7 节 A 评估 | 生成器在 CI 里能不能跑、要多久，要先看现有工作流；CI 里已有一个存盘结构台账的检查可以参照 |
| 第 1 层：构建脚本比较协议头与 `.obj` 的时间，旧了就报错或清整个模块 | 采纳，做法更细（已落） | 不只看协议头，也不清整个模块：逐个 `.obj` 算出它实际包含的仓内头文件，只删真正旧的那几个。清整个模块在本机要多编很久 |
| 第 2 层：把所有服务的建表语句统一喂给围栏白名单做单测 | 不照做 | 全仓扫 TiDB 注释会误报：`go/shared/ownerauthority` 的 `DDLTiDB` 里有 `/*T![auto_rand] AUTO_RANDOM(5) */`，不在白名单里，但这段建表语句没有任何代码经围栏通道执行（只在报错提示里当名字用）。按 `authoritysql.OpenForMigration` 的调用方看，走围栏迁移通道的只有 chat、guild 和 data_service 的写者授权工具；chat 今天已补契约测试，通用而可靠的挡法是真库跑一遍各服务的 `-migrate`（第 7 节 B） |
| 第 2 层：真 MySQL（开围栏）加 Redis，把各服务的读写接口各打一遍 | 采纳，第 7 节 B | 这是 B3 这一类唯一挡得全的办法 |
| 第 3 层：一键跑完全部机器人冒烟，断言零错误、零进程退出 | 采纳，第 7 节 B | 仓里已有二十多个 `robot/*_smoke_scenario.go` 和对应的 `robot/etc/*_smoke.yaml`，但 `tools/scripts` 下没有把它们串起来的脚本，也没有日志零错误的判定 |
| 第 3 层：三个强杀场景（场景服与场景管理、建房期的战斗服、租约边界重登） | 采纳，第 7 节 C | 第三个场景的期望值今天已经定了：服务端等待后一次成功，客户端不出现 3023（[位置释放绑定](location-release-binding.md) §19） |
| 第 4 层：压测加随机杀节点加浸泡，自动判红线 | 采纳，排在 B、C 之后 | 它用的杀节点脚本和日志判定就是 B、C 的产物；压测本身按 [压测纪律](../rules/stress-testing.md) 做 |

分档（Gemini 请求裁决的部分）：

| 档 | 什么时候跑 | 内容 | 谁跑 |
|---|---|---|---|
| 0 | 每次改动，秒级，不起服 | Python 守卫、源码扫描类的 Go 测试 | Claude Code 跑 Python 守卫；其余随 CI |
| 1 | 提交前，分钟级，不起服 | 改过的 Go 模块：`gofmt -l .`、`go vet ./...`、`go test ./... -count=1`；C++ 串行构建加 `run_cpp_tests.ps1`；构建后跑 `test_cpp_obj_freshness.py` | Gemini |
| 1 | 推送后 | 看这次提交的 CI 结果，红了先修 | 推送的那一方 |
| 2 | 大改动之后、起服验收 | 一键起服，全部机器人冒烟，日志零错误判定（第 7 节 B） | Gemini |
| 3 | 动了有中间状态的流程之后 | 故障注入矩阵（第 7 节 C） | Gemini |
| 4 | 发版前 | 带随机杀节点的压测与浸泡 | Gemini |

## 6. 今天已经落的检查

| 挡哪一类 | 检查 | 状态 |
|---|---|---|
| A1：`.obj` 没跟上头文件 | `tools/scripts/tests/test_cpp_obj_freshness.py`。读 MSBuild 的 `CL*.write.1.tlog` 找到每个 `.obj` 的源文件，自己从源码逐层找 `#include`（不信 MSBuild 的依赖记录，要防的就是它缺了一块），`.obj` 比源文件或任一头文件旧就判红 | 已在本机构建目录实跑：868 个登记在册的 `.obj`，1.2 秒 |
| 同上，自动处置 | `build_and_start_game.ps1` 在构建之前用 `--delete-stale` 删掉 `lib` 与 `nodes` 下判旧的 `.obj`，删过就强制构建一次（MSBuild 见产物缺失必然重编） | 脚本只做了语法解析，未实跑 |
| A1 的上游：构建被打断 | `go_services.ps1` 的 `build` 入口默认限成两路（`GOMAXPROCS=2`、`GOFLAGS=-p=2`），构建完还原。全核构建在本机触发过多次宿主机重启，被打断的构建留下了没重编的旧 `.obj`（事故报告 §4 第 1 条） | 语法解析通过；限核与还原的逻辑用假的构建函数演练过四种调用方环境；未实跑构建 |
| B2：服务被跳过却显示启动成功 | `start_game.ps1` 收尾在 `Server started` 之后用红字列出被跳过的服务 | 只做了语法解析，未实跑 |
| B2：chat 的保留期属性与白名单不一致 | `go/shared/authoritysql/statement_test.go` 的 `TestSchemaAcceptsChatRetentionAttributes`，读 chat 的源码拼出真实属性，过一遍白名单 | 未运行 |
| B3：只读事务撞围栏 | `go/shared/authoritysql/readonly_tx_guard_test.go` 的 `TestNoReadOnlyTransactionInServiceSources`，扫 `go/` 下所有非测试源码 | Go 测试未运行；同一条正则已用 Python 预演，现状 0 处命中 |
| 同上，运行时兜底（12-11） | 围栏驱动在写者池上直接拒绝只读事务（`driver.go` 的 `ErrReadOnlyTxOnWriterPool`），在 `BEGIN` 之前返回；`go/shared/authoritysql/readonly_tx_refusal_test.go` 两条不连库的用例 | 未运行 |
| 同上，这条读本身（12-11） | `go/match/internal/authority/ranked_test.go` 的 `TestRankedTiDBLoadProfileOnFencedWriterPool`：在带写者围栏的真库池上调 `LoadRankedProfile`，不带、带往季历史各一次。这个函数此前没有任何测试 | 未运行。没设 `MATCH_IT_TIDB` 时跳过，CI 不提供这个变量，由 Gemini 在本机跑（事故报告 §8.10 第 11 条） |
| A2：故障路径少接线 | `go/match/internal/logic/instance_loss_suspect_wiring_test.go` 与 `go/match/deadline_evidence_wiring_test.go`，按源码结构核对两处记可疑和启动顺序 | 未运行 |
| §6.2：清理窗口 | `go/login`、`go/player_locator` 共七条用例（[位置释放绑定](location-release-binding.md) §19.6） | 未运行 |
| 短重连在租约末尾的窗口（12-11） | `go/player_locator`、`go/login` 共十一条用例（同上 §19.6） | 未运行 |
| 服务端把配置表的中文塞进应答，英文客户端显示中文（12-11） | `tools/scripts/tests/test_cpp_no_table_text_to_client.py`：服务端 C++ 代码不许读配置表的展示文字列，CI「C++ 构建门禁」的 `test_cpp*` 自动跑。规则见 [localization-ui-text-system.md](localization-ui-text-system.md) 第九节 | 已在本机跑过，通过；拿改之前的代码跑，7 个文件报出 65 处 |
| 客户端配置表的文字漏译（12-11） | `tools/data_table_exporter/tools/check_table_text_coverage.py`：客户端可见的中文格子都要在 `TableText.xlsx` 里有译文，且中文基准没过期。CI「导表器单元测试」单独一步跑真实数据 | 已在本机跑过，通过；补译之前的数据报 411 处 |
| 写坏的配置表推上 main（12-13） | `tools/scripts/check_commit_completeness.py` 规则 D：每个 `.xlsx` 都要打得开、校验和对得上、里面有 `xl/workbook.xml`。CI「提交完整性守卫」每次推送跑，提交前钩子在改到 `.xlsx` 时也跑。来由：补丁脚本直接往原表上写，写到一半被打断，`UiText_WorldAndCore.xlsx` 只剩 22 字节，随 `3ede93711` 推上了 main，没有一条检查红。写表的做法改成先写临时文件再原子替换，规则在 `data/AGENTS.md` | 已在本机跑过：93 张表全好；只看暂存区时报出这一张坏表。单测未运行 |
| 只在真机编译的客户端代码没有人编（12-13） | 客户端仓 `tools/client_compile_check.ps1` 加 `-Platform`（Android、WebGL、iOS），见第 7 节 A「客户端仓的 CI」 | 未运行，只做了语法解析 |

`test_cpp_obj_freshness.py` 第一次实跑时误报了 274 个，改了两处才准：批量编译时一行登记几十个源文件，要按文件名对上各自的 `.obj`；构建被打断的工程留下的是带进程号的 `CL.<pid>.write.1.tlog`，也要读。改后判旧 80 个，抽查的三条包含链都对得上。

## 7. 后续三路（各开一个窗口）

### A. 把主分支 CI 修绿

按第 2 节的表逐个模块、逐个工作流定位。先核对工作区是否已经改掉，再看是代码错、测试过时，还是提交时漏了文件（`go/guild` 的未定义标识符、`go/chat` 的包不存在、`robot` 的 vendor 副本落后，都像是这一种）。顺带评估能不能在 CI 里跑协议生成器并检查没有差异。做完的标志：`main` 上每个工作流最近一次都是成功。

#### A 的落地（2026-12-11）

2026-12-10 在提交 `2209dc302` 上红的六个工作流都已定位，能在工作区里改的都改了，没有提交。**除下面写明「本机跑过」的几项只读检查外，所有修复都没有编译、没有运行，待 Gemini 验证；工作流文件的改动只有推上去才能验证。** 所以这一路现在的状态是「原因都找到了、改动待验证」，不是「CI 已经绿了」。负责人 12-11 05:27 把第一轮的改动提交成 `81189e208` 之后 CI 上还剩的红、以及第二轮的修复，见本节末尾「A 的第二轮」。（12-13 实况：两轮的改动都已提交并在 CI 上跑过，结果见本节末尾「A 的 CI 实况与第三轮」。）

**各工作流的结论**

Go 全模块门禁（运行 `48503161566`）：

| 模块 | 第一处报错 | 属于哪一种 | 处置 |
|---|---|---|---|
| `go/chat` | `world_push.go:9:2: package chat/generated/pb/game is not in std` | 漏提交：`.gitignore` 把被引用的生成目录 `go/chat/generated/` 整个忽略了 | `.gitignore` 已放开（`go/trade/generated/` 没人引用，仍忽略）；负责人 `git add go/chat/generated/` |
| `go/trade` | `commerce_logic.go:98 / 108: unknown field OrderState` | 生成物没提交：`2209dc302` 的 `go/proto/trade/commerce.pb.go` 比 proto 源旧 | 工作区里已经重新生成过；负责人把 `go/proto/**.pb.go` 连同 proto 源一起提交 |
| `robot` | `vendor/proto/mail/mail_admin.pb.go:49:22: undefined: base.AdminApproval` | `robot/vendor` 里本仓模块的副本落后（500 个文件里 184 个与源目录不同） | Gemini 在 `robot/` 下跑 `go mod vendor`，负责人提交 |
| `go/mail` | `sweep_test.go:58:12: string literal not terminated`；`TestPrebuiltZeroSeries` | 测试文件语法错（字符串字面量里有一个真换行）；测试过时（清扫表多了 `mail_asset_op`，预置序列数 3 / 6 / 3 应为 4 / 8 / 4） | 已改 |
| `go/guild` | `guild_emblem_refund_flow_test.go: undefined: newEconomyFlowEnv` 等 | 测试缺构建标签：它用的夹具只在带 `integration` 标签的文件里 | 已补 `//go:build integration` |
| `go/scene_manager` | `holder_lease_test.go:264:40`、`:290:40` 参数类型 | 测试过时 | 工作区里已有别的窗口的修复，没提交 |
| `go/friend` | `TestEtcYamlContractValues` | 测试过时：yaml 出厂值是 `Mode: delete` | 已改期望值 |
| `go/player_inbox` | `TestEnsureSchema`、`TestNewServiceContextWiresDependencies` | 测试过时：表数 3 应为 4，指标名 `reconcile_owners` 已改成 `shard_owners` | 已改。别的窗口 12-11 又改了 `player_inbox.go`（建表后预切 TiDB），这两条用例在那之后过不过要看 Gemini 的结果 |
| `go/table_sync`、`go/match`、`go/shared` | `open …/generated/tables/attributeautoplan.json: no such file or directory` | 入库的文件名大小写错：导表器写的是全小写，索引里留着四个旧的大写名（`AttributeAutoPlan.json` 等）。Windows 不分大小写所以能读到 | 已 `git mv` 成小写，改名在暂存区 |

`go/chat`、`go/trade`、`robot` 三个模块此前停在编译，它们的测试结果不知道；改名之后那三个模块后面还有没有别的失败也不知道。

其余五个工作流：

| 工作流（运行） | 结论 | 处置 |
|---|---|---|
| C++ 构建门禁（`48612970317`） | 「真编译 gate + scene (Linux)」停在子模块初始化：`third_party/releases.lock.json` 里 `ue5navmesh` 的固定提交是 `aacf2f82…`，主仓指针 11-30 就换成了 `4c6b8217…`，锁文件没跟 | 锁文件已改；`verify_release_lock.py --check-index --path third_party/ue5navmesh` 本机跑过，退出码 0。这个作业近 60 次没有绿过，这一步过了以后编译本身过不过，不知道 |
| Login Path Tests（`48503161642`） | 「robot client tests」同上，vendor 落后；「Java Gateway tests」是 `Could not find artifact com.game:authority-jdbc`：网关依赖同仓的 `authority_jdbc` 与 `server_startup`，作业里没先装 | 工作流改成先装固定版本的 protoc、再 `install` 这两个模块（跳过它们自己的测试）。网关自己的测试此前在 CI 上一次都没跑到，结果不知道 |
| 导表器单元测试（`48502624737`） | `6 failed, 155 passed`：五条是 runner 上没有 protoc，一条是夹具参数名写错（`data_type` 应为 `type`） | 新增复合 action `.github/actions/setup-protoc`（下载官方 protoc 35.1、核对 SHA256、核对锁文件里的版本）；夹具已改。后面的漂移检查、Java `config_node` 编译两步此前从没跑到 |
| 玩家文字字段送检守卫（`48503161555`） | 七个客户端可见的文字字段没有表态 | 已登记：三个送检（残局草稿的标题与提示、观战聊天），四个豁免（id 列表、广告参数、赠礼目标、小游戏登录码）。本机跑过：`Ran 2 tests … OK` |
| 部署配置契约测试（`48502624751`，被取消） | 不是几个脚本失败，是整套两周没有跑完过，见下 | 见下 |

**部署配置契约测试的实情**

1. **一直在超时。** 作业上限 20 分钟。近 40 次运行（11-26 起）：29 次在约 1218 秒被超时取消，8 次被后一次推送顶掉，3 次失败，0 次成功。唯一自己跑完的是 11-27（提交 `8a6697af0`）：79 个脚本 1004 秒，24 个失败。12-10 这次只起了 38 个脚本，`k8s_deploy_contract.tests.ps1` 的 390 条用例做到第 345 条（944 秒）被切断，字母序排在它后面的 49 个脚本没有执行。
2. **同一批用例比两周前慢约一倍。** 两次运行里排在 `k8s_deploy_contract` 之前的同名脚本合计从 130 秒变成 250 秒，`k8s_deploy_contract` 里同名的 333 条用例从 401 秒变成 893 秒；runner 镜像与 pwsh 版本相同。原因没查出来，要有人在同一台机器上分别在两个提交量一次 `k8s_deploy.ps1 -DryRun`。**12-11 复查**：两个提交之间没改过的 23 个脚本也从 34 秒变成 50 秒（1.47 倍）；改过的 11 个从 96 秒变成 200 秒（2.08 倍），多出的时间大半在 `k8s_client_entry_contract` 一个脚本（86 秒到 187 秒）。测试骨架两次相同，`k8s_deploy.ps1` 新增的 1070 行里没看出新的重活。结论：约 1.5 倍是两台 runner 本身的快慢差，余下的集中在 DryRun 最重的两个脚本；确切原因仍要在同一台机器上量。处置不变，就是下面第 3 条。
3. **处置：拆成两台 runner，上限 45 分钟。** `k8s_deploy_contract.tests.ps1` 独占一台（按 12-10 的速度约 18 分钟），其余脚本一台（估约 20 分钟）。任何一台涨过 30 分钟就接着拆，不要只调上限。本机核对过：工作流文件能解析，挑脚本的循环空跑一遍是 90 个脚本（12-11 02:10 的工作区）分成 1 + 83，另有 6 个跳过。
4. **六个脚本在 Linux 上不可能过，改成标记跳过。**（12-11 第二轮订正：分成两种标记，能在 Windows runner 上跑的由 CI 自动跑。原先这里写的「这六个从此没有自动跑的地方」已不成立。）头五行里写一行标记，`deploy-config-tests.yml` 与 `release.yml` 的 Linux 作业见到就不执行，并在汇总里逐个列出：
   - `# ci-linux-skip: <原因>`：Linux 上跑不了、Windows runner 上能跑。由共用工作流 `.github/workflows/contract-tests-windows.yml`（`windows-latest`，上限 20 分钟，只跑带这个标记的脚本）自动跑；`deploy-config-tests.yml` 的 job `pwsh-contract-tests-windows` 与 `release.yml` 的 job `windows-contract-tests` 都调用它，`release` 要等它绿才开始。现在三个：`dev_tools_proto_gen_exit.tests.ps1`（进程桩用 Windows 自带的 `csc.exe` 编译）、`sql_boot_catalog_local.tests.ps1`（被测脚本自己拒绝非 Windows）、`no_raw_pointer_setup.tests.ps1`（找 Program Files 下的 LLVM）。
   - `# ci-skip: <原因>`：哪种 runner 都跑不了，要本机的编译产物或必填参数。三个：`no_raw_pointer_check.tests.ps1`（要先在本机编出 LLVM 检查器插件）、`no_raw_pointer_project.tests.ps1`（必填参数 `MSBuildPath`、`EvidenceDir`）、`run_ownership_fault_fullstack.ps1`（不是测试，是带四个必填参数的演练脚本）。这三个在改到被测的工具时、以及发版前，由 Gemini 在 Windows 开发机上跑，红了先修再提交。
5. **12-10 看到的失败**（八个脚本，加 `k8s_deploy_contract` 里两条用例）：

| 脚本 | 原因 | 处置 |
|---|---|---|
| `clock_alerts_contract` | `table-sync` 的入口没有核对时钟；取服务名的正则不认连字符 | `go/table_sync/cmd/table-sync/main.go` 补 `clockcheck.MustPass("table-sync")`；正则放开连字符 |
| `cpp_node_resource_alerts_contract` | 契约里的字面量过时：`node.cpp` 的抓取回调中间多拼了 `RenderGrpcServerMetrics()` | 模式放开中间那一段 |
| `etcd_maintenance_contract`（三条） | 取 compose 服务块的函数从文件头找起，先撞上 `x-infra-deps` 锚点里的 `etcd:`，真正的服务在 `services:` 之后 | 只在 `services:` 段里找；`redis_maxclients_contract` 里是同一份函数，一并改。两份 compose 的取值用 Python 重放过，能对上 |
| `gateway_zone_policy_alerts_contract` | `[regex]::Escape($gauge -replace '\.', '_')` 里的逗号被当成第二个实参 | 补一层括号；新生效的两个断言对照过源码 |
| `go_services_local_mysql` | 子进程写死 `pwsh.exe` | 用当前进程的路径 |
| `hiredis_adapter_copies_contract`（两条） | 测试骨架 `Test-Case` 的形参 `$Name` 盖住了测试体要读的循环变量 `$name`，把用例标题当成了文件名 | 骨架形参改名（留 `Name` / `Body` 别名，调用方不用改） |
| `id_issuer_deploy_contract` | 按裸函数名找「第一个写操作」，先搜到了注释里提到的 `New-GoSvcConfigMapYaml`；部署函数里真正的先后顺序是对的 | 工作区里已有改成按调用写法找的修复（两处）。不是本窗口写的，内容核对过 |
| `k8s_deploy_contract` 的两条 Redis 总账用例 | `Get-RedisMatchPoolMirror` 不在按语法树抽取的函数名单里 | 名单补上 |
| `dev_tools_proto_gen_exit` | 只能在 Windows 上跑 | 标记跳过（上面第 4 点） |

6. **11-27 那次失败、之后两周没再执行过的脚本**，逐个对照了现在的代码：

| 脚本 | 原因 | 处置 |
|---|---|---|
| `k8s_table_bundle_contract` | 文末调 `Complete-TestSuite`，骨架里只有 `Complete-TestRun`；`Resolve-ImagePullPolicy` 在 `lib/release_common.ps1`，不在 `k8s_deploy.ps1`，按语法树抽不到 | 文末改成 `exit (Complete-TestRun …)`；整份点引那个 lib。`Complete-TestRun` 只返回退出码，光调它不 `exit`，用例失败时进程仍退出 0，判成绿的（本窗口第一次就这样改错了，原来至少会因为函数不存在而红）。新加 `harness_exit_contract.tests.ps1` 挡这一类：点引骨架的脚本必须把结果交给 `exit`。用 Python 照它的正则重放过：现在 79 个脚本 0 处；把这一行改回光调，能报出来 |
| `scene_planned_drain_deploy` | 给必填的 `[string]$Indent` 传了空串，参数绑定失败 | 改传一个空格（12-11 第二轮：过了这一处，又停在读不到部署脚本的常量，见「A 的第二轮」） |
| `k8s_log_collection_contract`（三条）、`loki_ha_deploy_contract`（两条） | `-match` 不分大小写，查占位符的 `__[A-Z]…__` 匹配到了 Alloy 配置里的 `__path__`；给 `battle-canary` 又加了一层 `-canary`；建桶改成循环后清单里不再有写死的 `-name loki` | 模式加 `(?-i)`（全目录八处，含另外两个脚本里还没出事的五处）；已是金丝雀名的不再加后缀；按循环核对 |
| `k8s_login_auth_provider_guard` | 断言照传串里不出现 `AllowOpenId`，但线上开着微信时 `-LoginWeChatAllowOpenId` 本来就该在 | 只查 Apple、Google 两段的 |
| `k8s_migrate_gate`（两条）、`sql_writer_slot_retirer_contract`（六条） | kubectl 替身的形参写成不带 `[Parameter()]` 的 `$Args`，自动变量 `$args` 把它盖成空数组，记下来的 kubectl 参数全是空串；另一条按裸名字搜到了注释 | 五个替身补 `[Parameter(Mandatory = $true)]`（与正式函数的签名一致）；改成只认调用行，同一用例其余的位置断言用 Python 对当前脚本重放过，成立 |
| `muduo_acceptor_copies_contract` | 截取「交回调用方」那一段时，把标记行后半截的注释也截了进来，里面写着 `LOG_SYSERR` | 从标记行的下一行截起；三份 `SocketsOps.cc` 用 Python 重放过，五个断言都成立 |
| `k8s_scene_roll` | 点引 `k8s_scene_roll.ps1` 时，它的形参 `[string]$Fleet` 带着类型进了测试的作用域，`$fleet = @(…)` 被转成一个字符串 | 变量改名 |
| `lobby_authority_render` | 当时报「帮会AssetOp.Enabled未镜像权威配置」 | 这句断言现在的文件里已经没有（测试改过）。现在过不过，只能跑了才知道（12-11 第二轮：`81189e208` 上跑到了，确实还红，第一轮漏修，原因与修复见「A 的第二轮」） |

   上面「自动变量盖住形参」和「点引带进带类型的变量」两条，在本机 pwsh 7.6.11 上各用一个最小脚本复现过（验证的是语言行为，没有跑项目的测试）；它们与平台无关，Windows 上同样失败。
7. **还不知道的。** 上面每个脚本只修了当时停下的那一处，后面的断言从没在 CI 上执行过；`k8s_gm_admin_deploy_contract`、`passport_k8s_contract`、`player_inbox_alerts_contract`、`previous_run_log_archive`、`scene_manager_leader_candidacy_alerts_contract`、`smoke_gate` 六个脚本是 11-27 之后加的，一次都没在 CI 上跑完过。第一次完整跑完之后大概率还有红的，要接着逐个修。
8. **这批失败里反复出现的写法**，以后写契约测试时避开：按函数名搜源码要搜调用的写法（带第一个参数或行首），裸名字会搜到注释；查大写占位符要写 `(?-i)`；替身函数的签名照抄正式函数；测试里的变量不要与被点引脚本的形参同名；方法调用的实参里有 `-replace 'a', 'b'` 要加括号；子进程用 `(Get-Process -Id $PID).Path`，不写 `pwsh.exe`；脚本末尾写 `exit (Complete-TestRun …)`（这一条有守卫）。（12-11 第二轮补三条）渲染夹具要用正式脚本的函数与常量时，一律用 `tools/scripts/tests/lib/deploy_declarations.ps1` 导入，不手抄常量；按个数断言时引用钉住的清单（如 `$allKeys.Count`），不另写数字；找「没被注释掉的行」写 `^(?>[ \t]*)(?!#)`，不写 `^[ \t]*[^#\s]`（后者要求关键字前面还有一个非空白字符，匹配不到以关键字开头的行，如块写法的 `secretKeyRef:`）。

**新增：提交完整性守卫**

三处「提交时漏了东西」（`go/chat` 的生成目录、`robot/vendor`、四个大写文件名）在 Windows 开发机上都看不出来，CI 上要等十几分钟的编译才报成编译错误。`tools/scripts/check_commit_completeness.py` 不编译就查这三类（规则写在脚本头部）：被 import 的本仓 Go 包目录里要有「会被提交」的文件；`vendor` 里本仓模块的副本要与源目录相同；索引里的路径大小写要与磁盘一致。

- 谁跑、何时跑：CI 每次提交（`.github/workflows/commit-completeness.yml`）；Claude Code 交付 Go 或生成物改动之前在本机跑一次（第三条规则只有在不分大小写的本机才查得出）。
- 红了怎么办：第一条 `git add` 那个目录或去掉忽略它的规则；第二条让 Gemini 在 `robot/` 下跑 `go mod vendor`；第三条 `git mv` 成磁盘上的名字。
- 本机跑过：自身单测 9 条通过；全仓扫描第一类与第三类 0 处，第二类（vendor 副本落后）184 处（都在 `robot/vendor/proto` 与 `robot/vendor/shared`，其中 183 处在 `2209dc302` 上就已经不同）。**所以这个工作流在 `robot/vendor` 刷新并提交之前是红的**，和 `robot` 的编译失败是同一件事。
- 不查的：`*.pb.go` 比 proto 源旧（`go/trade` 那一种），见下一段。

**顺带评估：在 CI 里重跑协议生成器，再用 `git diff --exit-code` 检查**

结论：能做，但现在不该按逐字节比对全量开，先做便宜的一步。

- 已经具备的：runner 上现在有固定版本的 protoc 可装（`.github/actions/setup-protoc`）；导表那条工作流已经在用「重新生成、再看工作区有没有差异」的做法。
- 挡在前面的三件事：生成入口是 `dev_tools.ps1 -Command proto-gen-run` 加 `tools/proto_generator/protogen`，后者在 Linux 上只验证过 `internal/persistschema` 一个包，还要 Go、gRPC、C++、Java 各自的 protoc 插件，版本必须和开发机一字不差，否则生成物头部的版本行就不同；输出散在 `go/proto`、`cpp/generated`、`generated/proto/*`、`robot/proto` 等多棵树，Windows 与 Linux 生成的字节是否相同没人验证过；`2209dc302` 自己就不一致（`go/trade`；12-11 落地时核对，实际是 5 个文件，见下面「落地」一段），门禁一开就红。
- 这次三处漏提交，现有的 `go build ./...` 都拦住了，缺的是有人看结果。漂移门禁多拦的是「proto 改了、某一种语言的生成物没跟、代码又恰好还编得过」，那会让 C++ 与 Go 在线上对不上，值得拦。
- 建议的第一步：只装 protoc、不装任何插件，把全部 proto 编成一份描述符集，用一个 Go 测试把已入库的 `*.pb.go` 里内嵌的描述符逐个与它比对。不受生成器版本、换行、注释影响，两个平台都能跑。C++ 一侧等 Linux 真编译绿了再加（12-11 订正：比对 C++ 内嵌的描述符不需要编译 C++，已与 Go 一起落地）。全量重跑加 `git diff --exit-code` 等三个前提齐了再评估（12-11 定案：不采用，理由见下面「落地」一段）：生成器在 Linux 上整套跑通、插件版本钉死、工作区的生成物提交干净。

**落地：protobuf 生成物漂移门禁（2026-12-11）**

照上面「建议的第一步」做了，原定推后的 C++ 一侧、以及同一类缺口的配置表绑定一并做了。落码时测试与工作流都没有编译、没有运行，比对逻辑用 Python 照同一套规则只读预演过（本机 protoc 35.1，输出只写临时目录）；推送 `81189e208` 之后 CI 已在 Linux 上真跑，结果与预演一致，见本段末「CI 上的第一次结果」。C++ 的解码另把 Go 代码逐行移植到 Python，在两棵树全部 282 个 `.pb.cc` 上解出，长度与 protoc 记在 `DescriptorTable` 里的字节数逐一相等。下面的数字都出自预演。

- 查什么：`tools/proto_generator/protogen/internal/protobindingdrift/protobindingdrift_test.go` 里三条测试，都是先用 protoc 把 `.proto` 编成描述符集，再取出每个已入库生成物内嵌的文件描述符逐个比对：
  - `TestGoProtoBindingsMatchProtoSources`：`proto/` 下的源（去掉 `opentelemetry/`，与生成器 `internal/generator/go/unified.go` 的 `unifiedGoExcludedDirs` 同一份；proto_path 是仓库根）对 `go/proto` 下每个 `*.pb.go` 的常量 `file_*_rawDesc`（用 `go/parser` 取）。
  - `TestCppProtoBindingsMatchProtoSources`：`proto/` 下全部 159 个源对 `cpp/generated/proto` 下每个 `*.pb.cc` 的数组 `descriptor_table_protodef_*`。C++ 由生成器直接编原始源，按 `domain_meta` 收集，`proto/` 下每个第一级目录都登记了。数组不超过 64KB 时是一串 C 字符串字面量，更大时生成器改写逐字节的字符字面量（避开 MSVC 的字面量长度上限），两种都认；现在最大的是 `match_service` 的 35.6KB。转义只认生成器会写的那几种（`\n \r \t \" \' \\ \?` 与八进制），别的报错不猜；两棵树里实际出现的也只有这几种。
  - `TestTableProtoBindingsMatchTableProtos`：导表器从 xlsx 渲染到 `generated/code/proto` 的配置表 proto，照导表器分三批编（根目录一批、不递归；`tip/`、`operator/` 各一批，以各自目录为第一个 proto_path，所以描述符里的文件名相对各批目录），对服务端编译的两份部署副本 `go/shared/generated/pb/table` 与 `cpp/generated/table/proto`。导表那条工作流只核对了 tip 的枚举值和表数据，「表 proto → Go / C++ 绑定」这一层此前没有任何检查。

  三种情形判红：有源没有生成物；生成物内嵌的描述符与源不同（报出第一处不同所在的消息）；生成物对应的源已经不在。只读源码文本、不编译生成物，「代码恰好还编得过」不影响结论。服务的方法也在内嵌描述符里；`*_grpc.pb.go` 本身不比，它与 `.pb.go` 出自同一次 protoc。
- 比对前抹掉生成器有意做的改写，每一条都先在本机核对过、没有多做：
  - 协议的 Go：生成器先在暂存副本里把每个文件的 `go_package` 改写成 `proto/<相对目录>`，再调 protoc（`unified.go` 的 `setUnifiedGoPackage`），比对时源一侧照样改写；不做这一条，155 个文件里 154 个对不上。`json_name` 两边每个字段都有（`2209dc302` 上描述符集 9829 个字段、Go 绑定 9839 个，全部带），不处理。
  - C++：直接编原始源，`go_package` 保持原值；但 C++ 生成器内嵌时不带 `json_name`（只保留 `.proto` 里显式写的，本仓没有显式写的，C++ 一侧 9940 个字段一个都没有），描述符集里每个字段都有，两边都去掉。不去掉，159 个里 151 个对不上。
  - 配置表的 Go：不改写，原样比。
  - `source_code_info` 哪边都没有（两种生成器内嵌时都去掉，测试也不加 `--include_source_info`）。`google/protobuf/*.proto` 由 protoc 从自己旁边的 `include/` 找，官方发行包与本机 `third_party/protobuf/install_vs2026_dbg` 都是这种布局；本机只给 `--proto_path=.` 编过，找得到。`proto/` 里的 import 路径与索引里的文件名逐字一致（Linux 区分大小写，本机核对过）。
- 挂在哪：`.github/workflows/go-modules-ci.yml` 的 job `proto-binding-drift`（「protobuf 生成物与源一致」），用 `.github/actions/setup-protoc` 装 protoc 35.1，环境变量 `PROTOC` 指向它，只跑这一个包，结果并进「Go 门禁汇总」；`pull_request` 的路径过滤加了两条生成链的源与生成物（`cpp/generated/proto/**`、`generated/code/proto/**`、`cpp/generated/table/proto/**`，`go/**` 与 `proto/**` 原来就在）和 `.github/actions/setup-protoc/**`。放在生成器模块而不放进 `go/proto`：`go/proto` 是生成物输出树，生成器模块已有同样形状的 `persist-schema-ledger`。测试在本机找不到 protoc 时跳过，在 CI 里（`CI=true`）找不到直接判红，少了装 protoc 那一步会红，不会空转成绿。
- 故意删一个 proto 字段而不重新生成时怎么红：protoc 编出的描述符少了这个字段，生成物内嵌的还有，`proto.Equal` 不等。Go 与 C++ 两条测试各报一行（行号与空格以实际输出为准）：
  `proto/common/base/statistics.proto: go/proto/common/base/statistics.pb.go is out of date (first difference in message_type name: "MessageStatistics", line …: source "}", generated "field: {"); run tools/scripts/dev_tools.ps1 -Command proto-gen-run and commit the regenerated outputs together with the proto change`
  另一行同样，路径是 `cpp/generated/proto/common/base/statistics.pb.cc`。删的是消息里最后一个字段时两边是这一对，删中间的字段时是相邻两个字段的内容。这个 job 红，「Go 门禁汇总」跟着红。预演时在临时目录的 `2209dc302` 副本上删了 `MessageStatistics.second`，漂移从 5 个变成 6 个，多出的正是这一个。每条测试末尾还有一道自检：取一份对得上的文件，在源一侧删掉一个字段，必须判成不一致，防止以后把比对改成空转。
- 不比的：注释、生成器头部的版本行、换行（描述符里没有）；Java（主仓的 `generated/code/proto/java` 与 `java/config_node` 里的表绑定，以及 Java 版服务端，记为 Java 待办）；导表器自己用的 Python `*_pb2.py` 与客户端用的 C#；生成器从描述符算出来的非 protoc 产物（消息号、路由表、处理器登记等，见下面「全量重跑」一条）；配置表「xlsx → 表 proto」那一层（导表那条工作流管）。`robot/vendor` 里的副本由上面的提交完整性守卫比对。
- 顺带删掉的三个旧副本：`go/scene_manager/base/empty.pb.go`、`go/scene_manager/base/node.pb.go`、`go/scene_manager/internal/storage/storage.pb.go`。它们是 2026-04 统一到 `go/proto` 之前按服务生成的，此后生成器不再更新，全仓没有任何代码、脚本或文档引用；而 `scene_manager` 链接着 `go/proto/common/base`，谁误引用了旧副本，同一个 `proto/common/base/node.proto` 会在 protobuf 全局注册表里注册两次，进程启动时 panic。两个包都没有调用方，删掉不影响构建。
- **全量重跑生成器加 `git diff --exit-code`：定案不采用。** 描述符比对已经覆盖服务端编译的全部 protoc 产物（协议的 Go、C++，配置表的 Go、C++），拦的正是会造成线上不一致的那一类，而且不受插件版本、平台、换行影响。全量重跑多拦的只是版本行、排版这类没有行为差异的东西，代价是把 Go、gRPC、C++、Java 四种插件的版本钉死，并让只在 Windows 上跑过的生成器在 Linux 上整套跑通（它还会往同级的客户端仓库写调用桩）。没覆盖的是生成器从描述符推导出来的产物：持久 schema 台账已有 `persist-schema-ledger` 守着；消息号与路由表漏生成时，新方法在客户端和机器人那里没有号、调不到，原来只有冒烟场景覆盖到它才会报（第 7 节 B）。（12-13 已补上：同包的 `derived_ids_test.go` 比名字与号，见「A 的 CI 实况与第三轮」。）
- 这次学到的一条：预编译的 `proto-gen.exe` 是按源码文件的写入时间判新旧的（`dev_tools.ps1` 的 `Get-ProtoGenBinaryStaleReason`，只比时间、不比内容，`*_test.go` 不算）。改生成器的任何非测试源码，哪怕只加一行注释，下一次 `proto-gen-run` 都会改走 `go run ./cmd` 现编生成器（加 `-UseBinary` 时直接拒绝）。所以本门禁照抄的两条生成器规则只在测试里注明出处，不回头给生成器源码加互相引用的注释。本窗口加过又撤回了，撤回后把 `unified.go` 的写入时间设回它最后一次提交的时间（2026-11-13），已按同一规则复核 `proto-gen.exe` 不被判旧。
- **它现在是红的，负责人提交之后也不一定绿。** 两个状态都预演过：
  - `2209dc302`：协议的 Go 与 C++ 各 5 个文件漂移，是同样 5 个，不止 `commerce`：`proto/trade/commerce.proto`（生成物缺 `MarketOrderView.order_state`，`go/trade` 编不过的就是它）、`proto/common/database/bag_quest_mail_data.proto`、`proto/battle/battle_data.proto`、`proto/match/match_authority.proto`、`proto/match/match_service.proto`。五个 proto 都在 `17b25fe83` 改过，生成物在那次提交里没重新生成，或重新生成之后 proto 又改过。两门语言彼此一致、都与 proto 源对不上；客户端按 proto 源生成，所以实际是服务端与客户端对不上。后四个代码恰好还编得过，正是这道门禁要拦的一类，此前没有任何检查发现。
  - 12-11 04:02 的工作区：`commerce` 与 `bag_quest_mail_data` 已重新生成、对上了；但 27 个 proto 源有别的窗口未提交的改动，其中 26 个改了协议本身而生成物没跟，Go 与 C++ 是同一份清单（`battle_data`、`match_authority`、`match_service` 重新生成过，之后源又改了）：`battle/battle_data`；`common/component/` 下 `equipment_effects`、`player_battle_result_comp`、`player_comp`、`player_festival_beast_comp`、`player_travel_pass_comp`、`player_trial_journal_comp`；`common/database/` 下 `mysql_database_table`、`rollback_database_table`；`friend/friend_table`；`guild/` 下 `guild`、`guild_db`；`mail/mail_table`；`match/` 下 `match_authority`、`match_service`；`player_inbox/player_inbox_table`；`scene/` 下 `player_activity`、`player_afk_pass`、`player_appearance`、`player_attribute`、`player_bag`、`player_pet`、`player_season`、`player_skill`；`team/team_authority`；`trade/trade_table`。
  - 配置表：`2209dc302` 与工作区都是 0 个漂移（123 个表 proto，Go、C++ 两份部署副本全部对得上），这条测试一上来就该是绿的。

  要它变绿：等各窗口的 proto 改动定稿，提交前由 Gemini 跑一次 `dev_tools.ps1 -Command proto-gen-run`，把 `go/proto`、`cpp/generated/proto` 与 proto 源（连同其它生成物）一起提交。只重新生成一部分就提交，它照样红，这是它该做的事。

**CI 上的第一次结果（12-11，提交 `81189e208`，运行 `48763973929`）**

- job `proto-binding-drift` 红，红在该红的地方：protoc 35.1 的摘要核对通过，测试包在 Linux 上编译通过，整包 0.55 秒。`TestGoProtoBindingsMatchProtoSources` 与 `TestCppProtoBindingsMatchProtoSources` 各报 26 行 `is out of date`，正是上面 04:02 那份清单；`TestTableProtoBindingsMatchTableProtos` 通过。没有「没有生成物」「源已不在」，也没有任何测试自身出错的报错。一行实例：`proto/battle/battle_data.proto: go/proto/battle/battle_data.pb.go is out of date (first difference in message_type name: "BattlePrepSealOption", line 1539: source "reserved_range: {", generated "field: {")`，即源里删了字段、保留了字段号，生成物还是旧的。
- 原因是这次提交带上了 proto 源、没带重新生成的生成物。同一次运行里 `go/match`（`undefined: matchpb.GmAdvanceTournamentStageRequest`）与 `go/guild`（`GuildWarBannerHonorView` 没有 `WeeklyMvpPlayerIds`）编不过，`robot` 与提交完整性守卫红在 `robot/vendor` 落后，都是同一件事的后果；漂移门禁的报错直接点出了根因，不用逐个模块去猜。
- 提交之后工作区已经全量重新生成过：10:39 本机预演协议的 Go、C++ 与配置表都是 0 个漂移，`check_commit_completeness.py` 本机也是 OK。把 `go/proto`、`cpp/generated/proto` 和刷新过的 `robot/vendor` 提交上去，这一条与上面几处编译错误应当一起转绿；`go/shared`、`go/db`、`go/data_service`、`go/chat` 另有几条测试失败，第一处报错看不出与生成物有关，归「把主分支 CI 修绿」那一路。

这道门禁交 Gemini 的验证命令（仓库根目录，PowerShell；Go 低核，缓存放 C: 盘）：

```powershell
$env:GOMAXPROCS = '2'; $env:GOFLAGS = '-p=2'; $env:GOCACHE = "$env:LOCALAPPDATA\go-build-proto-drift"; $env:PROTOC = (Resolve-Path third_party\protobuf\install_vs2026_dbg\bin\protoc.exe).Path
```

1. 在当前工作区编译、vet、跑一次：

```powershell
Push-Location tools/proto_generator/protogen; go vet ./internal/protobindingdrift/...; go test -count=1 -v ./internal/protobindingdrift/...; Pop-Location
```

   预期（12-11 10:39 起工作区已全量重新生成，现在应当三条都 PASS；下面是落码时 04:02 的预期，留作对照）：`TestGoProtoBindingsMatchProtoSources` 与 `TestCppProtoBindingsMatchProtoSources` FAIL，各报一串 `is out of date`，文件正是工作区里改了协议、生成物没跟的那些（上面的清单，或其后又有窗口改过的），两条测试的清单应当相同；`TestTableProtoBindingsMatchTableProtos` PASS。出现 `no embedded file descriptor`、`no descriptor_table_protodef_* array`、`descriptor array:`、`both embed`、`self-check`、`protoc … failed` 中任何一种，是测试自己有问题，把输出原样报回来。
2. 各窗口的 proto 定稿后跑 `proto-gen-run`，再跑第 1 条，三条都应当 PASS。
3. 删字段演练（随时可做；只动一个工作区里没改过的文件，用副本还原；从删到还原之间不要有人跑 `proto-gen-run`，否则删过字段的源会被生成进去）：

```powershell
Copy-Item proto\common\base\statistics.proto $env:TEMP\statistics.proto.bak; (Get-Content proto\common\base\statistics.proto) | Where-Object { $_ -notmatch 'uint32 second = 4;' } | Set-Content proto\common\base\statistics.proto
```

```powershell
Push-Location tools/proto_generator/protogen; go test -count=1 ./internal/protobindingdrift/...; Pop-Location; Copy-Item $env:TEMP\statistics.proto.bak proto\common\base\statistics.proto -Force; git diff --quiet -- proto/common/base/statistics.proto; "restored, git diff exit=$LASTEXITCODE"
```

   预期：Go 与 C++ 两条测试各比第 1 条多出 `proto/common/base/statistics.proto` 这一行（内容同上面「怎么红」）；还原后 `git diff` 退出码 0。
4. Linux 上的结果只能推上去看「Go 全模块门禁」里的 `proto-binding-drift`。

**交 Gemini 的验证命令**（仓库根目录，PowerShell；Go 一律低核，缓存放 C: 盘）

```powershell
$env:GOMAXPROCS = '2'; $env:GOFLAGS = '-p=2'; $env:GOCACHE = "$env:LOCALAPPDATA\go-build-ci-green"
```

先重新生成：等各窗口的 proto 与表定稿后跑。12-11 第二轮起用 `dev.bat gen`，先导表、再 `proto-gen-run`，一条命令做完（`81189e208` 上导表的产物也没跟，见本节末尾）；协议这一半和上面漂移门禁的第 2 条是同一次（`GOMAXPROCS=2` 时生成器一次只起一个 protoc）。不先生成，验的就不是要提交的状态：工作区里有 26 个 proto 的 Go 绑定还没跟上，下面第 2 步若报 proto 新字段的编译错误，是没生成，不是这一路的修复有问题。客户端可见的 proto 有改动时，接着按 `AGENTS.md` §4 在 `mmorpg-client` 跑那三步。

```powershell
.\dev.bat gen
```

跑完 `git status` 应当看到：`go/proto`、`cpp/generated/proto` 等协议生成物；`generated/tables/manifest.json` 与 `generated/code/` 下 `AfkPassRule`、`TravelPassTier` 两张表的产物；新台账 `tools/data_table_exporter/state/permanent_ids/afkpassrule_ids.txt`。全部交负责人一起提交。

1. `robot`：先刷新 vendor，再编、再测；然后跑提交完整性守卫，应当退出码 0。`go mod vendor` 必须在最后一次生成之后跑（导表与 `proto-gen-run` 都算，12-11 第二轮订正）：`robot/vendor/proto` 是 `go/proto` 的副本，`robot/vendor/shared/generated/` 是导表写进 `go/shared/generated/` 的副本，之后每重新生成一次就要再 vendor 一次，否则提交完整性守卫在 CI 上报红。

```powershell
Push-Location robot; go mod vendor; go build ./...; if ($LASTEXITCODE -eq 0) { go test -count=1 ./... }; "== robot exit=$LASTEXITCODE"; Pop-Location
```

```powershell
python -X utf8 -B tools/scripts/check_commit_completeness.py
```

2. Go 各模块，与 CI 同一顺序（先编、再测）。一个模块红了记下第一处报错，接着跑下一个：

```powershell
foreach ($m in 'go/mail','go/guild','go/friend','go/player_inbox','go/scene_manager','go/table_sync','go/shared','go/match','go/chat','go/trade') { Push-Location $m; go build ./...; if ($LASTEXITCODE -eq 0) { go test -count=1 ./... }; "== $m exit=$LASTEXITCODE"; Pop-Location }
```

3. 带 `integration` 标签的 guild 用例（要它依赖的本机环境，起不来就如实报），在 `go/guild` 下：`go test -count=1 -tags integration -run TestEconomyFlowEmblemRefundOwedIsRefundedOnce ./internal/logic/`
4. 导表器：在 `tools/data_table_exporter` 下 `python -m pytest tests/ -q`，PATH 里要有 35.1 版的 `protoc`。然后在仓库根跑 `py tools/data_table_exporter/tools/sandbox_export.py --out $env:TEMP\export-check --compare`（对仓库只读：导一份到临时目录，再与仓内 `generated/` 逐字节比），应当没有差异。有差异就是还没导表或导完没提交，与 CI 上「校验业务表 JSON、PB 与 manifest 无漂移」「校验六门语言的表管理器产物无漂移」两步是同一件事。
5. 契约测试全量，记下每个脚本的耗时和退出码。带 `# ci-skip:` 的三个（`no_raw_pointer_check`、`no_raw_pointer_project`、`run_ownership_fault_fullstack`）要本机编译产物或必填参数，这样跑失败不算数。`81189e208` 上红的六个先看：`go_services_stop`、`k8s_migrate_gate`、`k8s_netpol_probe`、`lobby_authority_render`、`scene_planned_drain_deploy`、`k8s_deploy_contract`：

```powershell
Get-ChildItem tools/scripts/tests -Filter *.ps1 -File | Where-Object Name -notlike '_*' | Sort-Object Name | ForEach-Object { $sw = [Diagnostics.Stopwatch]::StartNew(); pwsh -NoProfile -File $_.FullName *> (Join-Path $env:TEMP "contract-$($_.BaseName).log"); '{0,6:n0}s exit={1} {2}' -f $sw.Elapsed.TotalSeconds, $LASTEXITCODE, $_.Name }
```

6. Java 网关（JDK 23）：先在 `java` 下装同仓的两个模块，再在 `java/gateway_node` 下跑测试。

```powershell
Push-Location java; .\gateway_node\mvnw.cmd -B --no-transfer-progress -pl authority_jdbc,server_startup install -DskipTests "-Dprotoc.spec=file:/<protoc 的绝对路径>"; Pop-Location
```

```powershell
Push-Location java/gateway_node; .\mvnw.cmd -B --no-transfer-progress test; Pop-Location
```

7. 提交完整性守卫自身的单测（第二轮加了暂存模式）：`python -X utf8 -B -m unittest discover -s tools/scripts/tests -p 'test_commit_completeness*'`，应当 11 条通过（本窗口跑过一次，就是这 11 条）。负责人 `git add` 完要提交的文件之后，再跑 `python -X utf8 -B tools/scripts/check_commit_completeness.py --staged`，应当退出码 0。
8. 本机 compose 的 redis、mysql 换了版本（见本节末尾「A 的第二轮」第 6 条）：下次 `start_game` 之前按那里的步骤删一次两个旧卷。

Windows 上的结果代替不了 Linux：路径分隔符、可执行文件名、大小写这几类只在 runner 上出现。C++ 的 Linux 真编译、改过的四个工作流和新加的一个工作流，本机验证不了，只能推上去看。

**要负责人做或定的事**

1. 提交时带上：未跟踪的 `go/chat/generated/` 与 `.github/actions/`、暂存区里的四个改名、工作区里重新生成的 `go/proto/**.pb.go` 和 proto 源；Gemini 跑完 `go mod vendor` 之后的 `robot/vendor`（vendor 要在最后一次 `proto-gen-run` 之后，见上面命令清单第 1 步）。`go/proto` 与 `cpp/generated/proto` 要在各窗口的 proto 定稿后由 Gemini 全量跑一次 `proto-gen-run` 再提交：12-11 04:02 工作区还有 26 个 proto 改了协议而 Go 与 C++ 生成物都没跟，只提交现在这几个重新生成过的文件，新加的漂移门禁照样红（见上面「落地：protobuf 生成物漂移门禁」）。同时提交三个旧副本的删除（`go/scene_manager/base/*.pb.go`、`go/scene_manager/internal/storage/storage.pb.go`）。（12-11 05:27 已随 `81189e208` 提交；第二轮要提交的见「A 的第二轮」末尾。）
2. 推送之后看这次提交的 CI（[AI 协作分工](../rules/ai-workflow.md) 已有这一步）。契约作业第一次完整跑完后剩下的红，接着开一路修。（12-11 第二轮就是这一步：`81189e208` 上的红见「A 的第二轮」。）
3. （12-11 第二轮已办）只能在 Windows 上跑的脚本：加了 Windows runner 的共用工作流，三个自动跑；另三个哪种 runner 都跑不了，标 `# ci-skip:`，由 Gemini 在本机跑（上面第 4 条）。
4. （12-11 第二轮已办，剩一步要负责人做）提交完整性守卫已挂进 `.githooks/pre-commit`（`--staged`，见「A 的第二轮」第 5 条）。钩子要每个检出启用一次：`git config core.hooksPath .githooks`。本窗口不改 git 配置，这一步由负责人执行。
5. （12-11 第二轮已办）「交付 Go、`go.mod`、`vendor/` 或 `generated/` 改动前跑 `check_commit_completeness.py`」已写进 `AGENTS.md` §10.1，细则在 `docs/rules/ai-workflow.md`；`docs/rules/cpp-runtime-and-build.md` 的提交前门禁一段、`tools/scripts/README.md` 同步。

**没有采纳的做法**

- 契约作业只把上限调到 60 分钟：串行一遍估计 35～40 分钟，余量太小，再超时还是只显示成 cancelled。
- 给那六个脚本改文件名让 CI 不跑：别的脚本和文档按名字引用它们。（这一条原先还写着「也不加 Windows runner」，理由是那种作业本机验证不了。12-11 第二轮改了主意：推上去看一次就能验证，比「没有任何自动跑的地方」好得多；只有要本机编译产物或必填参数的三个仍不上 runner，见上面第 4 条。）
- 把测试骨架的 `Assert-Match` / `Assert-NotMatch` 整体改成区分大小写：会改变几百条现有断言的含义，只在八处占位符模式上加 `(?-i)`。
- 导表器测试在没有 protoc 时跳过、或用 apt / 第三方 action 装 protoc：前者等于不测，后者不符合「版本和摘要都钉死」。
- 在 CI 里跑 `authority_jdbc` 与 `server_startup` 自己的测试：`AuthorityHikariTiDbTest` 没有真实 TiDB 夹具就抛异常。
- 删掉 `ue5navmesh` 的补丁登记：留着当断言，固定提交若退回不含补丁的版本会被重新补上。
- 手改 `vendor/`、`*.pb.go`：交给生成命令。
- 用静态扫描找「按语法树抽函数时漏了依赖」（`Get-RedisMatchPoolMirror` 那一种）：试过，函数名同时被大量用作搜索源码的字符串，误报上百条，没有保留。这一类靠契约作业真的跑完来发现。
- 提交完整性守卫反过来查「源目录有、vendor 里没有的文件」：`go mod vendor` 只拷被引用的包，反向比对会误报；缺文件会在编译时报出来。

**顺带看到、不属于这一路的**

- `go/mail`、`go/guild/internal/logic`、`go/friend/internal/config`、`go/player_inbox` 下约 15 个 Go 文件 `gofmt -l` 有输出（整文件 CRLF），不是这一路改的，CI 也不查。这一路改过的七个 Go 文件 `gofmt -l` 为空。（12-11 订正：只是工作区副本是 CRLF。`.gitattributes` 是 `* text=auto eol=lf`，提交时归一成 LF，入库的内容没有这个问题。）
- `verify_release_lock.py` 打到标准错误的诊断、`dev_tools.ps1` 第 443 行的 `throw` 文案是中文，按规定应为英文；`check_log_text_english.py` 本机跑过是通过的，说明这两处不在它的覆盖范围里。（12-11 订正：这几处是 Python 的 `raise RuntimeError(...)` 与 PowerShell 的 `throw`，按 `check_log_text_english.py` 头注释的口径可以是中文，不是问题。）
- `deploy/docker-compose.yml` 的 redis 段里有 `:latest` 镜像标签。（12-11 第二轮已改，见「A 的第二轮」第 6 条。）
- `node.cpp` 的指标抓取回调按 `[this]` 捕获。（12-11 订正：`cpp/libs/engine/core/node/system/node/node.cpp` 那一处的注释写明是 §11.7「与被绑对象同寿命的成员」的例外，不是问题。）

#### A 的第二轮（2026-12-11，`81189e208` 之后）

负责人 12-11 05:27 把第一轮的改动连同别的窗口的工作提交成 `81189e208`。这次提交上的 CI：依赖图、日志文案英文守卫、文档仓库路径守卫、上线单向门参数守卫、玩家文字字段送检守卫、AI 验证入口回归是绿的。其余的红分成三类：生成物没跟（交 Gemini 重新生成）、别的窗口已修未提交、部署契约测试第一次跑完露出的老问题（本窗口修）。负责人 12-11 要求「推迟的事现在就按最标准的做法定」，第一轮留下的几处一并在这一轮做完。**第二轮的改动同样没有编译、没有运行，待 Gemini 验证。**（12-13 实况：第二轮已随 `3ede93711` 提交，在 CI 上跑过并通过，见「A 的 CI 实况与第三轮」。）

**1. 生成物没跟：Gemini 重新生成，负责人提交（Claude 不手改生成物，也不改测试去迁就旧产物）**

| 哪里红 | 第一处报错 | 原因 |
|---|---|---|
| Go 全模块门禁的 `proto-binding-drift`、`go/match`、`go/guild`；C++ 的 Linux 真编译 | `is out of date`；`undefined: GmAdvanceTournamentStage*`；guild 缺视图字段；`travel_pass_rules.h:179`：`PlayerTravelPassComp` 没有 `bonus_frame_granted_plan_mask` | proto 改了、生成物没重新生成。`bonus_frame_granted_plan_mask`、`GmAdvanceTournamentStageRequest`、`weekly_mvp_player_ids` 在 `proto/` 里有、生成物里没有，而工作区的生成物树是干净的，所以是没生成，不是生成了没提交。漂移门禁第一次上 CI 就拦下了这一类，这正是它该做的 |
| `go/db` 的 `TestRegisteredTableSchemaContract`、`go/data_service` 的 `TestGlobalTableDDLContract` | 建表语句里还有 `NONCLUSTERED`、`SHARD_ROW_ID_BITS` | 同一个原因换了个样子：`proto2mysql` 从编译进 `.pb.go` 的描述符取表选项。proto 已经去掉 `OptionTiDBNonclusteredPK`，旧 `.pb.go` 里还在。改测试会把旧表选项写回契约，所以不改 |
| `robot`、Login Path Tests 的机器人一段、提交完整性守卫（规则 B 184 处） | `undefined: base.AdminApproval` | `robot/vendor` 落后。要在最后一次生成之后 `go mod vendor` |
| 导表器单元测试 | 168 条全过；两步漂移检查红：`M generated/tables/manifest.json`，`M generated/code/ue/CfgAfkPassRuleRow.h`、`CfgTravelPassTierRow.h` | `81189e208` 给 `afkpassrule` 表加了表级 `(cfg_ids_permanent)`，仓里 manifest 的这张表还是 `ids_permanent: false`，导表器发现表标记变了就重写 manifest。两张表的 schema 注释也改过，生成的 UE 行结构跟着变。改完没重新导表。导表后还会新出一个台账 `tools/data_table_exporter/state/permanent_ids/afkpassrule_ids.txt`，要与产物同一次提交（`data/AGENTS.md`） |

导表器这条工作流 12-06 到 12-10 一直红在「执行单元测试」（第一轮修的就是它）；`81189e208` 是两步漂移检查第一次跑到。

处置：Gemini 按上面的命令清单先 `dev.bat gen`（导表、再 `proto-gen-run`），再在 `robot/` 下 `go mod vendor`；负责人把产物、台账、vendor 一起提交。

**2. 别的窗口已修、在工作区未提交**：`go/shared` 的 idsegment 用例（等高水位到 81 再断言）、`go/chat` 的运维口令用例、契约测试 `go_services_stop`（见下表）。本窗口核对过内容，没有再改。

**3. 部署配置契约测试：近三个月来第一次跑完**

这个工作流上一次成功是 2026-09-17（`4069f33b0`）；11-26 起每次不是超时被取消就是失败（第一轮第 1 条）。第一轮拆成两台 runner 之后，`81189e208` 上两台都跑完了，一直被超时盖住的失败才露出来，六个脚本红：

| 脚本 | 原因 | 处置 |
|---|---|---|
| `go_services_stop` | 夹具把仓库根写死成 `C:\repo`，Linux 上 `Join-Path` 报找不到驱动器 | 别的窗口已改成系统临时目录（未提交）。本窗口静态核对：被测的 `Test-InstanceProcessIdentity` 比命令行和配置路径前两边都把 `/` 换成 `\`，exe 路径两边用同一个 `Join-Path` 拼，两个平台都成立 |
| `k8s_migrate_gate`（两处断言） | 写死「生成 16 把密钥」；同一文件里钉住的清单已是 17 把（新增 `player-store-scene`） | 改成 `$allKeys.Count`，把数只在钉住的清单里写一次 |
| `k8s_netpol_probe` | 测试按管理标签取全部策略名，取到了同一标签下的 `gm-admin-ingress-deny`（拒绝入站的策略，不是准入名单），当成准入名单去解析 | 只认准入名单表的行（`@{ PolicyName = '...'`）。Python 照新正则重放：12 个名字，全部以 `-grpc-allowlist` 结尾。被测的探针脚本本来就按这个后缀过滤，没问题 |
| `lobby_authority_render`、`scene_planned_drain_deploy` | 两个渲染夹具只按语法树导入了部署脚本的函数，没导入脚本顶层的常量。被测函数读 `$script:ControlRedisConfigHashAnnotation` 这类常量时是空的，报 `Index operation failed` | 根治，见下面第 4 条 |
| `lobby_authority_render`（另两处） | 断言过时：资产通道关着（`-AssetOps off`，缺省，夹具即此）时部署脚本给帮会写 `AssetOp.Enabled: false`，不照抄服务 yaml；scene 也不该拿到资产签名密钥（mail 本来就不是资产调用方） | 按部署脚本的规则断言：关着时写 `false`；scene、fleet、gate 都没有资产调用方（guild、trade）的签名密钥环境变量。开着的情形由 `k8s_deploy_contract` 的「zone-up -AssetOps on」一案覆盖 |
| `k8s_deploy_contract`：content-guard 一案 | 找「没被注释掉的 `secretKeyRef` 行」的正则 `^[ \t]*[^#\s][^\r\n]*secretKeyRef` 要求关键字前面还有一个非空白字符；11-26 `a0b3d195e` 把 `valueFrom` 改成块写法以后，那一行以 `secretKeyRef:` 开头，一处也匹配不到 | 改成 `^(?>[ \t]*)(?!#)[^\r\n]*secretKeyRef`：原子组吃掉全部缩进，再看第一个字符不是 `#`。Python 照两版正则重放：旧的 0 处，新的正好是要找的那一处 |
| `k8s_deploy_contract`：gateway 官方通行证回调密钥一案 | **部署脚本的真缺陷**：没设 `MMORPG_GATEWAY_PASSPORT_WEBHOOK_SECRET` 时只是不注入，以前留下的 Secret `gateway-passport-webhook` 不删。测试要的「不粘滞」是对的 | `k8s_deploy.ps1` 的 `Apply-JavaSvcManifests` 在 gateway 工作负载 apply 之后补删；`official-passport-registration.md` §3.7 第 5 条同步 |

最后一条的口径：可选的第三方凭据「不粘滞」，这次没给就删，不留着。工作负载密钥目录只建不删，所以各服务要在自己的 apply 里显式删；放在工作负载 apply 之后，新 Pod 才不会因为引用了缺失的 Secret 卡在 `CreateContainerConfigError`。login、content-guard、player-inbox、资产通道早就是这个口径，gateway 这一把漏了。

`lobby_authority_render` 在 11-27 那次就红过，第一轮表里写的是「现在过不过只能跑了才知道」，当时漏修，这次补上。

**4. 根治「只导函数」：`tools/scripts/tests/lib/deploy_declarations.ps1`**

- 问题：渲染类夹具不能跑部署脚本的入口（入口会初始化密钥、连集群），所以只按语法树把函数定义取出来执行。可是函数读的不只是参数：`k8s_deploy.ps1` 顶层有几十个 `$script:` 常量（注解名、服务目录、资产调用方表……）。函数取出来了、常量没有，读到的就是 `$null`：有的直接报错（对 `$null` 取下标），有的悄悄走错分支。以前哪个夹具红了，就在那个夹具里手抄一两个常量，等于打地鼠，抄下来的值还会和正式脚本走岔。
- 做法：共用函数 `Get-DeployScriptDeclarations -Ast <ScriptBlockAst>` 按固定的语法规则从正式脚本取两类声明：一是全部顶层函数定义；二是顶层的「纯数据常量」，即左边是变量、右边不含任何命令调用也不含脚本块、读到的变量只有 `$true`/`$false`/`$null` 或在它之前已取出的纯常量。夹具一行导入：`foreach ($declaration in (Get-DeployScriptDeclarations -Ast $ast)) { . $declaration }`。
- 不导入的：带命令调用的赋值（读环境变量、读文件、算路径）依赖入口参数或机器状态；`$script:WorkloadSecretCatalog` 里有解析密钥的脚本块，要等密钥初始化之后才能用，导进来反而是半成品；入口段、密钥初始化、任何 kubectl 调用一律不碰。规则只看语法、不看名字，正式脚本以后加常量，夹具自动跟上。
- 本机核对（PowerShell 只解析、不执行部署脚本）：对 `k8s_deploy.ps1` 取出 407 个函数（全部）、92 个常量；`WorkloadSecretCatalog` 被排除，`ControlRedisConfigHashAnnotation`、`GoSvcCatalogue`、`AssetOpCallers` 在内；与两个夹具自己的变量、正式脚本的形参都不重名。两个夹具改用它，原来手抄的常量删掉了。另外静态核对了两个夹具调用部署脚本的 25 处：函数名与具名参数都存在，必填参数都给了，用到的环境变量名在部署脚本或它的库里都有。

**5. 提交完整性守卫接进提交前钩子**

- `check_commit_completeness.py --staged`：文件表和文件内容都取自索引（`git ls-files -s` 拿到每个文件的 blob id，一次 `git cat-file --batch` 读出），查的就是要提交的那一份：没 `git add` 的文件不会让它误报，`git add` 了一半的也查得出来。vendor 副本在暂存模式下直接比 blob id（内容相同 id 就相同），不读内容。本机量过：从索引读出 3182 个非 vendor 的 `.go` 文件（39.8 MB）用 0.6 秒。
- `.githooks/pre-commit`：暂存区改到 `go/`、`robot/`、`generated/` 或 `.gitignore` 时跑它；改到 `cpp/` 时照旧跑两个 C++ 检查；两类都没改到就不启动 Python。Go 一侧不按增改过滤：删掉一个被别处 import 的包同样要查。钩子要每个检出启用一次 `git config core.hooksPath .githooks`（负责人执行）。CI 上的 `commit-completeness.yml` 照旧每次推送全量查。
- 单测：新增两条暂存模式的用例，在临时 git 仓库里造场景：没 `git add` 的生成包，工作区模式通过、暂存模式判红；暂存区里的 vendor 副本与暂存区里的源比，不与工作区比。本窗口跑过这个纯 Python 单测文件：11 条通过（只跑了它，没跑别的测试）。
- 规范：`AGENTS.md` §10.1、`docs/rules/ai-workflow.md`、`docs/rules/cpp-runtime-and-build.md`、`tools/scripts/README.md`。

**6. 本机 compose 的镜像版本**

- 改了什么：`redis:latest` 改成 `redis:7.2`、`mysql:latest` 改成 `mysql:8.0`，与 K8s 清单（`deploy/k8s/manifests/infra/redis.yaml`、`mysql.yaml`）同一标签；Redis Cluster 的六个节点原来就是 `7.2`。（12-11 同日订正：这句把「是 7.2」当成了已对齐。这六个节点是 match 私有集群在本机的对应物，K8s 的 `redis-match-cluster.yaml` 11-12 已升到 `redis:8.10.2` 摘要，本机没跟上；调试栈 `deploy/debug/compose.game.yml` 的 mysql、kafka 缺省也还是 `latest`。三处已由 Kafka 消费组那一路补齐，并新增 `tools/scripts/tests/infra_image_pin_contract.tests.ps1`，以 K8s 清单为准逐字核对本机与调试栈的 kafka、mysql、单实例 redis、match 集群镜像，见 `docs/design/kafka-bound-consumer-group.md` §16.10。）`kafka-ui` 改成上游最后一个正式发行版 `v0.7.2`（无数据卷，换版本不涉及数据）。`nacos` 只给 Java 的 `nacos` profile 做 Dubbo 注册中心，start_game 不起它，按 Java 版的客户端版本定，记进 `docs/notes/todo_zh.md` 第 297 条。
- 为什么：`latest` 会随上游漂移，本机会跑到 Redis 8.x、MySQL 9.x，线上是 7.2、8.0（TiDB）。本机能用的命令和 SQL 线上未必有，冒烟过了不代表线上能过；漂到新大版本时旧数据卷还会直接起不来。（12-11 同日再订正：线上的 Redis 不是 7.2。生产只剩 Redis Cluster，钉 `redis:8.10.2` 摘要；`redis.yaml` 那个 7.2 的单实例只在 dev 部署，本机的 `latest` 2026-10 拉到的也是 8.10.2。本机与调试栈的单实例、dev 的 `redis.yaml` 已改成 8.10.2，见 `docs/design/kafka-bound-consumer-group.md` §16.11。）
- 定案：跟 K8s 一样钉标签，不钉摘要。线上的版本以 K8s 清单为准，compose 跟着它；要钉摘要就两处一起钉，那是供应链加固，不是这一路要解决的「本机与线上不同版本」。（12-11 同日订正：改为 K8s 与 compose 一起钉摘要，mysql 钉 `8.0.46`（当天 `8.0` 标签指向的就是它），redis 钉 `8.10.2`，`infra_image_pin_contract.tests.ps1` 要求「补丁版本@摘要」。只钉标签时补丁版本本身就会在机器之间、本机与线上之间不同，也是这一路要解决的问题。见 `docs/design/kafka-bound-consumer-group.md` §16.11。）
- 一次性处理（项目没上线，负责人 12-11 确认玩家数据可以清空）：换版本以后 redis 或 mysql 容器起不来（日志是 `Can't handle RDB format version` 或 `Downgrade is not supported`）时，先停服（本仓的 Go 服务、C++ 节点、网关都停掉），再删两个旧卷重起。卷名前缀是 compose 的项目名，默认取 compose 文件所在目录名 `deploy`；设过 `COMPOSE_PROJECT_NAME` 的以第二条列出的名字为准。etcd 的卷不动（发号器的 `/id_issuer/`、`/id_registry/` 要留着）。之后照常 `start_game`。

```powershell
docker --context desktop-linux compose -f deploy/docker-compose.yml rm -s -f redis mysql
```

```powershell
docker --context desktop-linux volume ls --filter name=redis-data --filter name=mysql-data
```

```powershell
docker --context desktop-linux volume rm deploy_redis-data deploy_mysql-data
```

**7. 这一轮值得记下的做法**

- 夹具从正式脚本取声明，按语法规则取、不按名字挑。规则只看语法（顶层函数、右边没有命令调用的赋值），正式脚本加了常量夹具自动跟上；按名字手抄，每加一个常量就可能有一个夹具在 CI 上悄悄变红。
- 提交前检查读索引、不读工作区。检查的对象就是要提交的那一份；vendor 副本比 blob id，不用读文件。
- 跳过标记分两种。「Linux 跑不了」和「CI 跑不了」是两回事：前者交给 Windows runner 自动跑，后者才交给人。只有一种标记时两类混在一起，结果六个都没有自动跑的地方。
- 本机基础设施与线上同一版本：compose 跟 K8s 清单钉同一个标签，不用 `latest`。（12-11 同日补：光靠约定漏了三处，改由 `infra_image_pin_contract.tests.ps1` 以 K8s 为准逐字核对，不写死版本号。）
- 按个数断言时引用钉住的清单（`$allKeys.Count`），一个数只写一处。
- 可选的第三方凭据不粘滞：关掉就删 Secret，放在工作负载 apply 之后。
- 生成物的问题先分清「没生成」还是「生成了没提交」：工作区的生成物树干净、proto 源里却有新字段，就是没生成。交给生成命令，不手改生成物，也不改测试去迁就旧产物。

**8. 还不知道的**

- 第二轮的全部改动都没跑过。两个渲染夹具后面的断言（Fleet 版本、battle 表单、gate 环境变量）在 CI 上几周没执行到，只做了上面第 4 条的静态核对。（12-13 实况：在 CI 上两次跑完，这些断言都过了。）
- 重新生成以后，Go 各模块、C++ 的 Linux 编译后面还有没有别的错，要生成以后才知道。（12-13 实况：C++ 的 Linux 编译已绿；Go 只剩两个模块各一条，见下。）
- Windows runner 的作业只能推上去验证。（12-13 实况：第一次真跑就绿，约一分钟。）

**9. Java**：本路的改动都在本仓的 CI、部署脚本与测试里，Java 版服务端没有要跟的东西。留给 Java 的三件记在 `docs/notes/todo_zh.md` 第 297 条：漂移门禁的 Java 一侧、nacos 镜像版本、通行证回调密钥不粘滞。

**要负责人做的事（第二轮）**

1. Gemini 按命令清单重新生成以后一起提交：协议生成物（`go/proto`、`cpp/generated/proto` 等）、导表产物（`generated/tables/manifest.json`、`generated/code/**`）、新台账 `afkpassrule_ids.txt`、`robot/vendor`，以及工作区里本窗口和别的窗口的改动。本窗口第二轮改过的：`.github/workflows/` 下 `contract-tests-windows.yml`（新）、`deploy-config-tests.yml`、`release.yml`；`.githooks/pre-commit`；`tools/scripts/check_commit_completeness.py` 与 `tools/scripts/tests/test_commit_completeness.py`；`tools/scripts/tests/lib/deploy_declarations.ps1`（新）；`tools/scripts/tests/` 下 `k8s_migrate_gate`、`k8s_netpol_probe`、`lobby_authority_render`、`scene_planned_drain_deploy`、`k8s_deploy_contract`、`k8s_table_bundle_contract`、`no_raw_pointer_check`、`no_raw_pointer_project` 八个 `.tests.ps1` 与 `run_ownership_fault_fullstack.ps1`；`tools/scripts/k8s_deploy.ps1`；`deploy/docker-compose.yml`；文档 `AGENTS.md`、`docs/rules/ai-workflow.md`、`docs/rules/cpp-runtime-and-build.md`、`tools/scripts/README.md`、`docs/design/official-passport-registration.md`、`docs/notes/todo_zh.md`、本文与 `docs/PROGRESS.md`。（12-13 实况：已随 `3ede93711` 提交。）
2. 每个检出执行一次 `git config core.hooksPath .githooks`。（12-13 查过，本机还没设。）
3. 推送之后看 CI；契约作业、导表器、Go、C++ 再有红，接着修。

#### A 的 CI 实况与第三轮（2026-12-13）

负责人 12-12 02:02 提交 `3ede93711`（含第二轮的全部改动、重新生成的产物和下面第三轮的代码）、12-13 01:24 提交 `d6352dcb8`。CI 上的结果：

| 工作流 | `3ede93711` | `d6352dcb8` | 说明 |
|---|---|---|---|
| 部署配置契约测试 | 绿 | 绿 | 09-17 以来第一次绿。三台都跑完：`k8s_deploy_contract` 约 10 分钟，其余脚本约 21 分钟，Windows 专属的三个约 1 分钟（第一次真跑） |
| C++ 构建门禁（含 Linux 真编译） | 绿（跑了两次） | 没触发 | 此前近 60 次没有绿过 |
| 提交完整性守卫 | 绿 | 绿 | `robot/vendor` 已刷新 |
| Login Path Tests | 绿 | 绿 | |
| Go 全模块门禁里的 protobuf 漂移门禁 | 绿 | 绿 | 含第三轮新加的号文件检查 |
| Go 全模块门禁 | 红 | 红 | 只剩 `go/shared`、`go/scene_manager` 各一条，见下 |
| 导表器单元测试 | 红 | 没触发 | 见下 |

还红的三处都有别的窗口在修，修复都还没提交：

- `go/shared` 的 `TestSchemaAcceptsMatchHashPartitions`：测试要读 `go/match/internal/authority/table_placement.go`。匹配库热表分区只提交了共享库那一半，匹配服务这个文件还没写；负责的窗口正在写。
- `go/scene_manager` 的世界地图总览用例：下发顺序改成按地图 ID 升序，断言没跟。
- 导表器的两条文件锁用例：把 `os.name` 改成 `"nt"` 来模拟 Windows，pathlib 在 Linux 上就去造 `WindowsPath`，直接抛错。修复是改打补丁一个模块常量。另外 `3ede93711` 里的 `data/localization/UiText_WorldAndCore.xlsx` 只有 22 字节（写到一半被打断），工作区里已有恢复的版本，要一起提交；同一窗口给提交完整性守卫加了规则 D 挡这一类。

**第三轮：再复审一遍，推后的事现在做**

1. 声明导入库的规则补全（`tools/scripts/tests/lib/deploy_declarations.ps1`）。
   - 查出的问题：说明里写着「读环境变量、读文件算出来的常量不导入」，代码却只排除了命令调用和脚本块，没排除 .NET 方法调用，`[Environment]::GetEnvironmentVariable(...)` 照样会导进来。只解析部署脚本核对过：现有 92 个常量里没有这种，所以没有实际后果；但以后加一个，夹具就会读到机器状态。
   - 改法：右边含方法调用的也不导入。取出的仍是 407 个函数、92 个常量。
   - 新增 `tools/scripts/tests/deploy_declarations.tests.ps1` 钉住规则：一段小脚本里逐类核对该取与不该取的；对 `k8s_deploy.ps1` 核对函数一个不少、两个渲染夹具依赖的常量都在、含脚本块的密钥目录不在。两次 CI 都过。
2. 生成器推导出来的号与路由表（`tools/proto_generator/protogen/internal/protobindingdrift/derived_ids_test.go`）。第一轮把它记成「以后要补」。
   - 为什么要补：生成器先写 Go / C++ 绑定、后定消息号。定号的自检不过就中止，例如一次删掉 5 个以上 RPC 方法。这时绑定是新的，号文件和路由表还是旧的，绑定比对照样绿；新方法在客户端、机器人和网关那里没有号，或者路由服拒绝转发，只有冒烟碰得到。
   - 查什么：
     - `proto/message_id.txt` 的活号与 proto 里的 RPC 方法（服务名 + 方法名）一一对应；`proto/event_id.txt` 与两个事件目录里的事件消息一一对应。
     - 各 Go 服务与机器人的号常量、C++ `service_metadata` 头文件里的号，都与号文件逐个相同。
     - 路由服的路由表收齐了客户端协议的 gRPC 方法，每条的路径和标记与 proto 一致。
   - 设计：
     - 分两层比（proto → 号文件、号文件 → 各语言常量），报错能直接说清是没重新生成，还是某一份常量没跟上。
     - 只比名字与号，不重算发号：空洞和墓碑的规则由生成器自己的单测守着。
     - 与绑定比对一样不依赖生成器的其他包；客户端协议的标记从描述符里按扩展号读，不引入选项的 Go 包。
     - 写测试之前，先用 Python 在工作区上照同样的规则跑一遍：569 个 RPC、19 个事件、20 份 Go 消息号常量、19 份 Go 事件号常量、C++ 头文件、224 个客户端协议方法全部对得上，规则成立了才写成测试。
   - 谁跑、何时跑：挂在原来的 `proto-binding-drift` job 里，每次推送都跑。红了照报错里的命令重新生成，与 proto 一起提交。
3. 复审过、不用改的：网关回调密钥「没设就删」的条件，与会部署网关的路径是同一组（只有 `zone-up`、`all-up` 部署网关），不会误删；提交完整性守卫的暂存模式；准入名单扫描（12 条名单全部扫到，`gm-admin-ingress-deny` 不是名单）；发布工作流的依赖关系。

#### 客户端仓的 CI（2026-12-13）

`mmorpg-client` 的两个工作流一直是红的，没有人看：开工检查只查本仓。`ci` 查不到一次成功；`Character, pet and map resources` 最后一次成功是 2026-10-29。下表以提交 `37c36ef82` 的两次运行为准：

| 作业 | 现象 | 原因 | 处置 |
|---|---|---|---|
| 宠物动作校验 | 红 | `catalog.json` 里 `07-cangzhanglin` 在 `4b4a5fa20` 丢过一次，`c11a58f70` 补回来时放到了 `15-landuoxian` 前面，和生成器的输出顺序相反 | **已改**：顺序改回去，内容没变。本机 `python tools/import_pet_actions.py --verify` 通过 |
| 地图、节庆地图（8 个作业） | 红 | 作业要跑的 `import_current_maps.py`、`import_completed_map_tiles.py`（11-24）和 `import_festival_maps.py`（12-01）随退役地图删掉了，作业没跟着删 | **待负责人点头**：删掉这两组作业 |
| PowerShell 静态检查 | 红 | 退出码等于警告条数。104 条里 71 条是不许用 `Write-Host`，其余 33 条看过，也是写法提醒，没有会让脚本出错的 | **待负责人点头**：只留查真问题的规则 |
| Unity 测试与三端出包 | **绿，其实什么都没做** | 没配 `UNITY_LICENSE`，测试和出包两步被跳过，作业照样显示成功。三端各花 12 到 16 分钟，只做了检出 | **待负责人点头**：没有许可证就显示「跳过」 |

后三行要改工作流文件，等于减少或放宽检查，所以现在一行没改。别的窗口看到这几处红，不用再查一遍原因。

**假绿的后果**：三端出包显示成功，会让人以为安卓和 WebGL 能编过。`#if UNITY_ANDROID && !UNITY_EDITOR` 这类只在真机编译的代码（支付、登录、语音、广告的平台桥等，`Assets/Scripts` 下 27 个文件）其实查不到编译记录：离线编译检查用编辑器的宏，整段跳过；CI 的出包又没有真跑。12-09 聚宝斋文字本地化改到的 `AndroidPayBridges.cs`、`MinigamePayBridges.cs` 就在里面。

**补上的检查**：`tools/client_compile_check.ps1 -Platform Android`（或 `WebGL`、`iOS`），不用开 Unity，也不用许可证。

- 做法：去掉编辑器和桌面端的宏，换成 `UNITY_<平台>`，再去掉 `UnityEditor` 的引用。不带参数时和以前一样。
- 抓得到：拼写、签名对不上、缺 `using`、真机代码里误用 `UnityEditor`。抓不到：平台专有 DLL 的差异（其余引用仍是编辑器那一套）、代码裁剪、安卓侧的 Java 代码，这几样要真出包。
- 单测：`tools/tests/test_client_compile_check.ps1` 的 `platform-switch-compiles-device-only-code`。同一段写坏的安卓代码，默认不报，安卓报错，WebGL 不报。
- 谁跑、何时跑：Gemini；改到平台宏里的代码时，三个平台各跑一次（客户端 `AGENTS.md` 门禁第 3 步）。红了改代码，不改脚本里的宏去迁就。

### B. 一键冒烟门禁

一个脚本：起服（`start_game.ps1` 已有）、对每个走迁移通道的服务确认建表成功、依次跑全部机器人冒烟场景、扫各进程日志，输出退出码。判红条件至少包括：任何服务被跳过或退出；C++ 节点日志出现 `Check failed` 或崩溃；Go 服务日志出现 `panic`、MySQL 错误 1792 / 1364 / 1213；任一冒烟场景失败。补齐现有场景没覆盖的接口（论剑资料、锦标赛、残局、真实 PvE 打完结算）。

#### B 的落地（2026-12-11）

脚本、契约测试和一个新场景已写，契约测试 14 条在 Windows 上全过；**门禁本体、robot 编译与新场景未运行，待 Gemini 首次实跑**。第 5 节分档表第 2 档写的「日志零错误判定」落地为下面的按规则判红，原因见「否决的方案」第一条。

同日第二轮补了锦标赛报名写路径、残局两个场景和单人 PvE 的收益断言，并修了补场景时查出的三处服务端问题，见本节末「第二轮补齐」。第三轮补了锦标赛报名期之后的整季流程（match 加开发期 GM「推进到下一阶段」，新场景 `tournament_season_smoke`），并修了补场景时查出的两处结算问题，见本节末「第三轮补齐」；下面的文件表、场景清单、盘点表和预期输出已按第三轮改过。同日又续补了淘汰赛 8 强对阵树的确定性冒烟 `tournament_bracket_smoke` 和整季冒烟里的 BO3 局间自动开局，并修了补的时候查出的四处问题，见本节末「第三轮补齐（续）」；文件表、场景清单、盘点表和预期输出也已按续补改过。

**文件**

| 文件 | 作用 |
|---|---|
| `tools/scripts/smoke_gate.ps1` | 门禁本体：起服 → 验活 → 跑场景 → 扫日志 → 汇总，退出码 0 = 全过 |
| `tools/scripts/lib/smoke_gate.ps1` | 场景清单、判红规则、白名单、日志扫描、进程清单（只定义函数） |
| `tools/scripts/tests/smoke_gate.tests.ps1` | 不起服的契约测试，15 条（2026-12-11 加「日志原文：go-kafka-group-not-joined …」一条，见 [Kafka 消费组 owner](kafka-bound-consumer-group.md) §16.8）；CI 在 Linux 上也跑（「子进程」一条只在 Windows 跑） |
| `robot/ranked_tournament_read_smoke_scenario.go`、`robot/etc/ranked_tournament_read_smoke.yaml` | 新场景：论剑资料与锦标赛两页的只读接口（模式名登记在 `robot/main.go` 与 `robot/config/config.go`） |
| `robot/tournament_registration_smoke_scenario.go`、`robot/etc/tournament_registration_smoke.yaml` | 第二轮新场景：锦标赛建队、邀请、接受、排阵、锁定报名，含两条等级不足的拒绝（第三轮起不在报名期时先用 GM 推到下一个报名期） |
| `robot/tournament_season_smoke_scenario.go`、`robot/etc/tournament_season_smoke.yaml` | 第三轮新场景：GM 推进赛季，两队海选、淘汰赛决赛、结算、领奖，顺带助威与预测；判定用的纯函数单测在 `robot/tournament_season_smoke_scenario_test.go` |
| `robot/tournament_bracket_smoke_scenario.go`、`robot/etc/tournament_bracket_smoke.yaml` | 第三轮续补的新场景：5 支队海选真打，淘汰赛 8 强一局不打、由 GM 拨钟同批到期裁决，按种子号断言名次、奖励档、助威与竞猜奖励和积分榜；纯函数单测在 `robot/tournament_bracket_smoke_scenario_test.go` |
| `robot/tournament_smoke_run.go` | 第三轮续补：两个锦标赛场景共用的登录、GM 推进、建队、成局、打一局、领奖 |
| `robot/tactical_puzzle_smoke_scenario.go`、`robot/etc/tactical_puzzle_smoke.yaml` | 第二轮新场景：残局草稿的新建、查询、修改、删除，列表三个页签，四条拒绝路径 |
| `robot/battle_smoke_scenario.go` 的 `battleSmokeSoloRewardError`、`robot/battle_smoke_reward_test.go` | 第二轮：单人 PvE 终局推送里的经验、银两、等级断言与它的表驱动单测；机器人记下整条结束推送（`robot/logic/gameobject/player.go` 的 `SignalBattleEndPush` / `BattleEndPush`） |

**用法**（仓库根目录，不带参数；只面向本机回环环境）：

```powershell
pwsh -NoProfile -File tools/scripts/smoke_gate.ps1
```

输出目录 `run/logs/smoke-gate/<时间戳>/`：起服输出、robot 编译输出、每个场景的输出、`summary.txt`。结论在输出的最后：先列全部红的原因，末行是 `SMOKE_GATE_OK` 或 `SMOKE_GATE_FAIL reasons=N`。

**五步各自怎么判**

1. **起服**。子进程跑 `start_game.ps1`，用它的默认拓扑：1 / 2 / 3 三个区，每区 1 gate + 1 scene，全局 1 battle；Go 服务里 `db`、`scene_manager`、`player_locator`、`login` 每区一份，其余全局一份。退出码非 0、或 30 分钟没结束 → 红，不再往下跑。跨区场景要两个区，所以门禁不提供只起一个区的参数。
2. **服务被跳过**。起服输出里有 `Started WITHOUT: …` → 每个服务一条红；那一行在却解析不出服务名，按 `unknown` 判红。可选服务缺 exe 或建表失败时 `start_game.ps1` 仍退出 0 的取舍不动（第 8 节）。本节开头说的「对每个走迁移通道的服务确认建表成功」就落在这两步上：必需服务建表失败，`start_game.ps1` 自己退出 1；可选服务建表失败，进 `Started WITHOUT`。
3. **进程退出**。起服后读 `run/pids` 下三份记录，定下本次的进程清单。起服后、每个场景跑完各核对一次：PID 还在，而且可执行文件路径相符（网关按进程名 `java`）。有进程退出 → 红，并写明是在哪个场景期间退出的；之后的场景不再跑，记 `NOT_RUN`，同样红。
4. **场景**。先在 `robot/` 下 `go build -o robot.exe .`（限两路并行，和 `go_services.ps1` 的构建同一条限制），再按清单逐个跑，单个场景 10 分钟超时。只有退出码 0 且输出里没有 `*_SMOKE_SKIP` 才算 `PASS`；`FAIL`、`TIMEOUT`、`SKIP`、`NOT_RUN` 都红。汇总里带各场景第一条 `*_FAIL` 行。
5. **日志**。只扫进程清单里各实例的 `run/logs/cpp_nodes/<实例>.{stdout,stderr}.log` 与 `run/logs/go_services/<实例>.{stdout,stderr}.log`，整份都看（进程自启动以来）。`run/logs` 顶层会留着别的拓扑的旧日志，`archive/` 下是更早几次启动的，都不算本次，所以按进程清单取文件而不是按目录扫。日志文件不在 → 红；文件在却读不了，扫描函数直接抛错（没法判断不能当成过了）。

门禁自己中途出错也是红（`smoke gate aborted: …`，带出错的脚本行号）。

**判红规则**（逐行匹配，区分大小写；每条只对一类日志生效）

| 规则 | 日志 | 匹配 | 说明 |
|---|---|---|---|
| `cpp-check-failed` | C++ | `Check failed` | protobuf / abseil 的 CHECK 让节点退出（事故 A1） |
| `cpp-absl-fatal-log` | C++ | 行首 `F月日 时:分:秒.微秒 线程 文件:行]` | abseil 的 FATAL 级别日志行；把 A1 那一类里不带 `Check failed` 字样的也挡住 |
| `cpp-fatal-signal-dump` | C++ | `=== FATAL SIGNAL` | 崩溃转储（`node.cpp` 的信号处理器，SIGSEGV / SIGABRT / SIGFPE / SIGILL） |
| `cpp-muduo-fatal` | C++ | muduo 日志行的级别列是 `FATAL` | `LOG_FATAL` / `LOG_SYSFATAL`，打完即退出 |
| `cpp-assertion-failed` | C++ | `Assertion failed` | C 运行库断言 |
| `cpp-unhandled-exception` | C++ | `Unhandled exception` 或 `terminate called` | 未捕获异常（与 `start_game.ps1` 起节点后的检查同一组字样） |
| `cpp-player-store-save-retry` | C++ | muduo 日志行的级别列是 `ERROR`，且带 `(metric=player_store_save_retry)` | 玩家存盘没有结论：发出去在 deadline（14 秒）内没回音、回了可重试的拒绝（`NO_OWNER` 之类），或连续 13 次没发出去（约 48 秒没有 READY 的 go/db）。go/db 换连接之后第一次没发出去记 WARN，不命中（2026-12-11 补，见本节「顺带发现」第三条） |
| `go-panic` | Go | `panic` | 崩溃输出，或被 RPC 拦截器接住后打出的调用栈 |
| `go-fatal-error` | Go | `fatal error: ` | Go 运行时致命错误（并发写 map、死锁、内存耗尽），`recover` 接不住 |
| `go-mysql-1792` | Go | `Error 1792` | 只读事务里写（事故 B3） |
| `go-mysql-1364` | Go | `Error 1364` | 列没有默认值：写入方与表结构对不上 |
| `go-mysql-1213` | Go | `Error 1213` | 死锁 |
| `go-dependency-refused` | Go | `actively refused` 或 `connection refused` | 依赖端点拒连（MySQL / Redis / Kafka / etcd / 对端服务没起来） |
| `go-kafka-group-not-joined` | Go | `[kafka-bound] group=<组>: waiting for the next generation failed (<n> in a row); STILL NOT IN THE GROUP` | 一个 Kafka 消费组连续 8 次入组失败（一分钟上下或更久），这期间一条也不消费。前 7 次是 info、不带这句，不命中（2026-12-11 补，见本节「顺带发现」kafka-bound 一条与 [Kafka 消费组 owner](kafka-bound-consumer-group.md) §16.8） |

崩溃处理器安装时打的那行 `Fatal-signal crash-dump handler installed …` 不命中任何一条（契约测试里有这一条）。

**白名单**（写在 `lib/smoke_gate.ps1` 的 `Get-SmokeGateLogWhitelist`，每条绑定一条规则，只能放行那条规则命中的行）

| 白名单 | 绑定的规则 | 匹配 | 为什么无害 |
|---|---|---|---|
| `otlp-collector-absent` | `go-dependency-refused` | 同一行里既有 `[otel] error:` 又有 `dial tcp 127.0.0.1:4317:` | 本机不起 OTLP Collector，每个 Go 服务的链路追踪导出器每隔几秒重试并打一行拒连；丢的只是追踪数据 |

放行的行数会打在汇总的 `whitelisted noise lines` 里，不是悄悄丢掉。白名单放行不了别的规则：OTLP 那一行里要是夹了 `panic`，照样判红；同一个端口但不是 `[otel] error:` 打的行、或 `[otel] error:` 打的但拒连的是别的端口，也照样判红（契约测试各有一条）。C++ 一侧不需要白名单：C++ 节点的 OTLP 导出失败是 WARN 级别的 `[Tracing] OTLP span export to http://127.0.0.1:4318/… failed`，不命中任何 C++ 规则。

**场景清单**（`lib/smoke_gate.ps1` 的 `Get-SmokeGateScenarioConfigs`，顺序即执行顺序）

跑 27 个：`attribute_smoke`、`pet_smoke`、`pet_acquisition_smoke`、`equip_smoke`、`equip_forge_smoke`、`channel_smoke`、`heartbeat_idle_smoke`、`ordering_smoke`、`ranked_tournament_read_smoke`（新）、`tactical_puzzle_smoke`（第二轮新）、`tournament_registration_smoke`（第二轮新）、`tournament_season_smoke`（第三轮新）、`tournament_bracket_smoke`（第三轮续补）、`battle_smoke`、`battle_smoke_cross_zone`、`battle_smoke_lobby`、`chat_smoke`、`friend_smoke`、`sync_smoke`、`mail_smoke`、`team_smoke`、`team_follow_smoke`、`team_backfill_smoke`、`trade_smoke`、`travel_smoke`、`rank_smoke`、`guild_smoke`。

两个场景有额外处理：

- `guild_smoke`：活动段的个人次数按玩家、按游戏日记，解散帮会清不掉，固定账号同一游戏日第二次跑会在 S1 以 `same-game-day-rerun` 失败。门禁每次从 `robot/etc/guild_smoke.yaml` 派生一份只换了 `activity_accounts` 的配置（四个 `robot_92<秒级时间戳><0–3>` 新账号），写在本次输出目录里。
- `mail_smoke`：需要 MailAdmin 令牌。只在跑它的这一小段把令牌放进环境（`lib/mail_admin_dev_token.ps1`），跑完还原，值不回显；起服在此之前，所以各服务不会继承到它。

不跑 6 个（每次汇总都会列出来，不会悄悄消失）：

| 配置 | 默认起服缺什么 |
|---|---|
| `afk_pass_follow_smoke` | 同一个区至少 2 个 scene 节点、起步地图至少 3 条分线；默认每区 1 个 scene |
| `gate_migrate_smoke` | 同一个区 2 台 gate，而且要人在场景等待时去 Redis 给其中一台打排空标记 |
| `mall_arrival_smoke` | `java/mall_game`（127.0.0.1:18120，自带数据库）与 `trade.yaml` 的改动；`start_game.ps1` 不起它 |
| `merchant_smoke` | `scene_manager` 的 `MysteryMerchant` 覆盖块，仓里的配置必须保持注释状态；不开就以 `MERCHANT_SMOKE_SKIP` 结束 |
| `pvp_team_smoke` | 三个手工阶段：prepare → `go/match` 的 `cmd/ratingfixture` 写评分进 MySQL → run |
| `robot_smoke` | `mode: stress`，不会自己退出，没有退出码可判 |

新增一个 `robot/etc/*_smoke*.yaml` 却没放进这两张清单之一，门禁判红，契约测试也判红。CI 的触发路径里登记了 `robot/etc/*_smoke*.yaml`，所以加配置的那次推送就会红。

**接口覆盖盘点**（本节开头点名的四项）

| 接口 | 盘点结果 | 还缺什么 |
|---|---|---|
| 论剑资料 `GetRankedProfile` | 原来没有任何场景调它。**已补**：新场景 R2，带 `include_history`，断言业务码 0、有当前赛季、有服务器时间 | — |
| 锦标赛 | 第一轮补了两个只读接口：`GetTournamentOverview`（R3，库里没有赛季时会建出第一赛季，同时盖住赛季表的写入）、`ListTournamentStandings`（R4）。**第二轮补了报名写路径**（`tournament_registration_smoke`）：建队、邀请、接受、排阵、锁定报名，以及低等级建队、低等级接受邀请两条拒绝。补的时候查出服务端根本没校验参赛等级，已修（「第二轮补齐」第 1 条）。**第三轮补了报名期之后的整季流程**（`tournament_season_smoke`）：match 的开发期 GM 推进赛季阶段、两队海选（打满保底完赛场次）、淘汰赛决赛逐局打到决出胜负、结算名次、冠亚军与助威领奖（带附件的走邮件）、预测与神机问道榜结算；补的时候查出并修了两处结算问题（「第三轮补齐」第 2 条）。**续补了 8 强对阵树**（`tournament_bracket_smoke`）：轮空、八进四、半决赛败者进季军战、季军战、多轮同批到期裁决、名次与奖励档、助威与竞猜奖励、结算后的积分榜；整季冒烟的决赛第 2 局改由 match 在局间到点自动开局；补的时候修了四处问题（「第三轮补齐（续）」第 1～4 条） | 淘汰赛按真实时间逐轮到期、季军战真打、16 强对阵树，见「第三轮补齐（续）」第 11 条（续补后已改，原写的四强以上对阵树、超时判负、局间代开、预测奖励都已覆盖） |
| 残局（`ListTacticalPuzzles` 等 7 个） | **第二轮已补**（`tactical_puzzle_smoke`）：列表（我的创作、最新、热门三个页签）、详情、新建草稿、修改草稿（题面版本加 1）、删除；拒绝路径四条：非法题面、草稿不能开攻关战、草稿不能点赞、删除后查不到。补的时候查出新建草稿在 SQL 事务里发号，已修（「第二轮补齐」第 2 条）。先决条件是 robot 的 vendor 与 `go/proto` 同步（交 Gemini 的命令第一步） | 作者验题对局、发布、他人破局、点赞、标准解回放，原因见「第二轮补齐」第 5 条 |
| 真实 PvE 进战打完结算 | **已有覆盖**：`battle_smoke`（单人 PvE：排队 → 建局 → 直连 → 自动战斗 → 等终局推送）、`team_smoke`（S7 整队开战，自动战斗到终局）、`guild_smoke` 历练段（三人副本打完，断言帮贡、资金、物品到账）。事故 A1（建局时 battle 崩溃）会被 `battle_smoke` 失败、进程退出、`Check failed` 三处同时抓到。**第二轮在 `battle_smoke` 补了收益断言**：赢了必须有经验、总经验不小于本局所得、等级不倒退、有银两或带每周封顶标记；输了经验银两都是 0（「第二轮补齐」第 4 条） | 掉落物品与任务进度没有断言，原因见「第二轮补齐」第 5 条 |

**否决的方案**

- **日志里出现 error 级别就判红**。2026-12-10 一次健康的本机启动里，Go 服务有七类 error 级别的行：OTLP 拒连、`[kafka-bound] … waiting for the next generation failed … EOF`（每个消费组一百多次）、`ContentGuard.Optional: true` 的提示、`bad resolver state`、两条 `SECURITY WARNING`、`schemamigrate.Plan warning`、scene_manager 的重入屏障提示。C++ 的 `Connector::handleError` 不带对端地址，分不清连的是谁。这样的规则只能配一份很宽的忽略表，等于没有规则。等这些行降到该有的级别之后可以重新考虑（见下面的顺带发现）。
- **`-Only` / `-SkipStart` 之类的参数**。跑了一部分的绿容易被读成全过；`start_game.ps1` 对已在运行的进程是原样复用，重复起服没有代价。单个场景照旧在 `robot/` 下直接跑。
- **给 `start_game.ps1` 加退出码**。第 8 节、第 10 节已有结论，判定放在门禁里。
- **实时转发 `start_game.ps1` 的输出**。它拉起的后台服务会继承管道，读管道等不到结束（`start_game.ps1` 的 `Invoke-Program` 为同一个原因改用文件）。门禁把输出落到文件，结束后打印末尾 15 行。
- **`SKIP` 算过**。运行清单里的场景，前置条件都该由默认起服满足；跳过说明这个场景这次什么都没验。
- **进程退出后接着跑剩下的场景**。结果没有意义，还要各等一遍超时；停下来并写明是哪个场景期间退出的，更容易定位。
- **guild 活动段重跑时由门禁连库清计数，或者把活动段关掉**。前者让门禁碰数据库，后者丢覆盖；每次换四个新账号两样都不用（`pet-acquisition-smoke` 已是每次用新账号）。
- **扫 `bin/logs` 下 muduo 的滚动日志**。内容与 `run/logs` 里的标准输出重复。
- **扫 Java 网关的日志**。网关只验活；它的判红模式归 Java 版自己的门禁。
- **绕开 vendor 补残局**（用无类型消息手拼请求、手改 vendor）。前者读不懂，后者是手改生成物。
- **靠函数里设 `$ErrorActionPreference = 'Stop'` 保证「读不了日志就报错」**。实测（pwsh 7.6）：带 `[Parameter()]` 的函数里这样做，没设这个变量、也没有 `try` 的调用方只在调用点看到一条错误，然后照样往下走；原样重抛（`catch { throw }`）更糟，连错误都不显示。只有 `catch` 里抛一条新的错误才能让调用方停下，`Find-SmokeGateLogRedLines` 用的是这一种，契约测试用一个默认设置的子进程验证。由来：2026-12-11 F: 盘掉线时手工调这个函数扫日志，每个文件都打不开，得到的却是一份「0 red」。

**谁跑、何时跑、红了怎么办**

| 检查 | 谁跑 | 何时 | 红了 |
|---|---|---|---|
| `pwsh -File tools/scripts/tests/smoke_gate.tests.ps1` | Claude | 改了门禁脚本、`start_game.ps1` 收尾那一行，或增删 `robot/etc/*_smoke*.yaml` 之后 | 先修到绿，再交 Gemini 跑门禁 |
| 同一份契约测试 | CI「部署配置契约测试」的 `rest` 那一台（`.github/workflows/deploy-config-tests.yml`，Linux 上的 pwsh） | 推送或 PR 改到 `tools/scripts/**`、`robot/etc/*_smoke*.yaml` 时 | 看失败的用例名。判红规则、白名单的样例不过，改 `lib/smoke_gate.ps1`；「场景清单」不过，说明新加的冒烟配置没归类，放进运行清单或排除清单 |
| `pwsh -NoProfile -File tools/scripts/smoke_gate.ps1` | Gemini | 第 2 档（大改动之后、起服验收）：先跑 `build_and_start_game.ps1`（它会停服、重编），再跑门禁 | 把输出最后的 `Red (N):` 整段和 `run/logs/smoke-gate/<时间戳>/` 交回 Claude；场景失败看 `robot.<场景>.stderr.log`，日志判红看汇总里给出的文件名与行号 |

**已做的验证**（Claude，2026-12-11，都不起服）

- 三个脚本语法解析 0 错误；契约测试在 Windows 上 14 条全过；新增与修改的三个 Go 文件 `gofmt -l` 为空。
- 契约测试在 Linux 的 pwsh 上没有实跑过（本机 WSL 里没装 pwsh，Docker 没开）。CI 在 Linux 上跑 `tools/scripts/tests/` 一级目录下每个脚本，所以把三处只在 Windows 能用的写法改掉了：「读不了的日志」改用调用运算符起子进程，「验活」改用 `[Diagnostics.Process]::Start`，「子进程」一条只在 Windows 跑，Linux 上打一行 `[SKIP]`（它测的 `Invoke-SmokeGateProcess` 只给门禁本体用，门禁只在 Windows 开发机上跑）。
- 日志文案检查 `python -X utf8 -B tools/scripts/check_log_text_english.py`（全仓）通过。
- 新场景没有编译，改为逐个核对它用到的标识符：`robot/vendor/proto` 里的取值函数、`robot/generated/pb/game` 里的三个消息号、`robot/` 下辅助函数的签名，都在。
- 用门禁的规则扫本机真实日志（只读）：最近一次本机启动（单区，18 个进程）的 34 份日志零红，969 行 OTLP 拒连走白名单；归档里事故 A1 的 battle 日志命中 `cpp-check-failed`（同一行也命中 `cpp-absl-fatal-log`），两份 match 日志各有一行命中 `go-mysql-1792`。

**交 Gemini 的实跑命令与预期输出**

```powershell
pwsh -File tools/scripts/tests/smoke_gate.tests.ps1
pwsh -NoProfile -File tools/scripts/build_and_start_game.ps1
pwsh -NoProfile -File tools/scripts/smoke_gate.ps1
```

第一条预期 `total=16 pass=16 fail=0`，退出码 0（续补之后的条数，第一轮时是 14 条）。第三条预期退出码 0，输出末尾形如下面这样（耗时以首次实跑为准；进程数与日志份数是按默认三区拓扑推算的：7 个 C++ 节点、22 个 Go 实例、1 个网关）：

```
==================== Smoke gate summary ====================
Servers:   start_game.ps1 exit 0; skipped services: none
Processes: 30 tracked, 0 exited
Scenarios: 27 of 27 passed
  PASS    attribute_smoke                      12s
  ...
Excluded scenarios (never run by this gate):
  afk_pass_follow_smoke: needs at least 2 scene nodes in one zone ...
  ...
Logs:      58 files scanned, 0 red line(s); whitelisted noise lines: otlp-collector-absent=<几百到几千>
Details:   <仓库>\run\logs\smoke-gate\<时间戳>
SMOKE_GATE_OK
```

**首次实跑要盯的几处**（都是读配置与代码得出的，没有运行证据）

- 运行清单里哪些场景在默认起服下真能过，只核对过各配置头注释里的前置条件与本机配置（帮会的 `AssetOp` / `MatchRpc` / 历练结果消费、1 号图 16 条线、match 的排行榜发布密钥、组队跟随用的地图）。首次跑红了的场景要逐个分清：是服务端的问题，还是这个场景不该进默认清单。
- `rank_smoke.yaml` 的头注释自己写着「本轮仅适配源码，未运行冒烟或测试」。
- 固定账号的场景要求账号首次在指定的区建角。本机库里这些账号以前在别的区登过的话会失败，需要清库或换账号。
- 复用了早先启动的进程时，日志判红看的是那个进程的整份日志，早先留下的 `panic` 之类同样判红。要只看本轮，先停服再跑。
- 每跑一次门禁，本机库里多 32 个机器人账号（帮会活动 4 个，宠物获取 1 个，锦标赛报名 4 个、整季 7 个、对阵树 16 个）和 8 支已锁定报名的战队；锦标赛赛季号加 4（两个锦标赛场景都是开头推到一个新赛季，结尾再推到下一季的报名期），GM 推进使赛季日程整体后移，见「第三轮补齐」第 1 条。
- `tournament_registration_smoke` 原来只能在赛季的报名期跑，报名期过了判失败、要清库。第三轮起它不在报名期时先用 match 的 GM 指令推到下一个报名期（步骤名 `T1-roll`），推不动才判失败，失败信息里带 GM 的回包。等级改了要等落盘，它对等级不足的回包每 3 秒重发、最多 90 秒，正常几秒就过。
- `tournament_season_smoke` 要 match 是 dev 运行模式（`MATCH_RUN_MODE`，`start_game.ps1` 默认设好），并且 match 能发邮件（锦标赛奖励的附件只经邮件发）。它打 4~5 局真战斗，还要等一次 60 秒的 BO3 局间换阵，预计 5~8 分钟。`tournament_bracket_smoke` 前置相同，另要规则表开着季军战与竞猜，打 5 局海选，也是 5~8 分钟。门禁给这两个场景各 1200 秒（「第三轮补齐（续）」第 8 条，续补后已改：原写超过 8 分钟交回 Claude 单独给超时）。首次实跑记下它们的耗时（日志里每步有 `elapsed=`），超过 15 分钟交回 Claude 查慢在哪一步。
- 新场景没有编译过（Claude 不跑 `go build`）；门禁第 3 步会编 robot，编不过门禁直接红，并打印编译输出的前 20 行。
- 门禁本体（`smoke_gate.ps1` 的编排部分）除了语法解析没有执行过；库函数由契约测试覆盖。
- 推送之后看 CI「部署配置契约测试」里 `rest` 那一台：`smoke_gate.tests.ps1` 第一次在 Linux 上跑，预期 13 条通过、1 行 `[SKIP]`。红了把那条用例的输出交回 Claude；不要给它加 `ci-linux-skip`，判红规则那几条在 Linux 上本该能过。
- `cpp-player-store-save-retry` 红了：按玩家号和序号找同一玩家前后的 `[player_store]` 行，再对 go/db 日志里同一序号的 `SavePlayer`（读法见 [存盘规格](player-save-direct-commit.md) §5.2「go/db 换连接之后」）。分三种：`has not reached a definite result` 且前一行是 `will retry: <结果>` 的是可重试的拒绝，没有前一行的是发出去没回音；`still could not be sent` 是持续发不出去，先看 go/db 进程在不在、scene 日志里这条通道有没有回到 READY。三种都是存盘路径的真异常，交回 Claude。
- 跑门禁的那个 shell 里不要事先带着 `MAIL_PRODUCER_SECRET_ADMIN`：门禁从自己的环境起服，带着它各服务都会继承到（`lib/mail_admin_dev_token.ps1` 头注释：取过令牌的 shell 不要用来起栈）。门禁不替调用方清它。

**顺带发现，没有在这里修**

- `robot/vendor/proto` 落后于 `go/proto`：四十多个 `.pb.go` 不一致，最后一次同步是 2026-11-26。现有场景靠 proto3 的前向兼容照常工作，但 robot 用不了之后新增的消息（残局就是这样）。`mail` / `rank` 两个域有生成后自动同步的钩子，其余没有。归本节 A。
- `[kafka-bound] … waiting for the next generation failed … EOF` 在三个消费组上各出现一百多次。**2026-12-11 已查明并修**（另开的窗口，证据与原因写在 [Kafka 消费组 owner](kafka-bound-consumer-group.md) §16）：是缺陷，不是启动期的重试。data_service 两个审计组与 `guild-trial` 在本机从没入过组、一条也没消费；这些模块用的 kafka-go v0.4.47 只会发 JoinGroup v1，而本机 `kafka` 容器是 Kafka 4.0.0（不是 compose 钉的 4.3.1），4.0.0 不收 v1，直接断开连接。改动：13 个模块的 kafka-go 升到 v0.4.50，go/shared 加版本下限检查 `TestGoModulesRequireKafkaGoThatSendsJoinGroupV2`。日志级别当晚修订（原写「日志级别不变：修好之后健康启动里应为 0 行，出现就是真异常，按 error 判红正合适」；负责人定不等证据、先按最标准的做法）：按连续失败次数分级，连续第 1–7 次记 info，第 8 次起记 error 并写明 `STILL NOT IN THE GROUP`，上表加 `go-kafka-group-not-joined` 只认 error 档（同文 §16.8）。本机 kafka 停在 4.0.0 八天的根因是 `start_game.ps1` 一律 `--no-recreate`、compose 的改动到不了已有容器，同晚改成游戏进程都没在跑时让 compose 按定义重建不一致的容器（同文 §16.7）。**都没编译、没运行**，交 Gemini。
- scene 的 `[player_store] save of player … has not reached a definite result` 在健康启动里出现过两次。**2026-12-11 已查明并修**（另开的窗口，证据与时间线写在[存盘规格](player-save-direct-commit.md) §5.2「go/db 换连接之后」）：不是缺陷，与起服无关。go/db 的 gRPC 服务端按连接寿命（`MaxConnectionAge` 15 分钟，±10% 抖动）送 `GOAWAY debug='max_age'`，scene 的通道回到 IDLE、不主动重连；下一笔存盘只认 READY 的节点，这一次没发出去（未接纳：go/db 没有这一笔，不记未确认序号，没有要作废的），退避不到 0.5 秒后重试提交。两次各在一次换连接之后。改动：`ScheduleRetry` 把「没发出去」和「发出去没结论」分开数，没发出去的第一次记 WARN、连续第 13 次才记 ERROR，发出去没结论照旧第一次就记 ERROR；同时加了上表的 `cpp-player-store-save-retry`（这两行修之前会命中，修之后只剩真异常命中）。单测 `PlayerStoreClientTest.UnsentRetryWarnsFirstAndErrorsOnlyWhenItPersists`；契约测试「各判一条红」「健康启动的行不判红」两条各加了一行样例，条数仍是 14。**都没编译、没运行**，交 Gemini。
- 若干告警按 error 级别打（内容安全可选的提示、`schemamigrate.Plan warning`、`bad resolver state`），它们挡着「error 级别即判红」这条更严的规则。

#### 第二轮补齐（2026-12-11，Claude）

**补场景时查出并修掉的服务端问题**

1. **锦标赛不校验参赛等级**。`TournamentRule.min_level`（首测 15）从开赛起就在规则表和下发给客户端的赛季视图里，match 的建队、邀请、接受、报名都没读过它，1 级小号可以报名拿奖。已在两个入队点（建队、接受邀请）查 data_service 里已落盘的等级，不够回新码 `MatchTournamentLevelTooLow`；查不到等级就拒绝（fail-closed）。设计、取舍与否决的做法写在[群仙问道赛 v1 第八节](../planning/season-team-tournament-v1.md)。客户端对这个码显示「角色达到 N 级才能参加」，N 取总览里本季的 `min_level`。
2. **残局新建草稿在 SQL 事务里发号**。发号函数被传进 authority、在持锁的事务里调用；号段用完时发号要 RPC 到 data_service（最长 2 秒），违反 `AGENTS.md` §7「事务内不调 RPC」。已改成 logic 层在事务前发好号再传进去（[残局工坊 v1](../planning/tactical-puzzle-workshop-v1.md) 接口第 3 条）。
3. **试炼约战帖同样在事务里发号**，同样改掉（[试炼志 v3](../planning/trial-journal-v3-wild-bosses-vows-replay-share.md) `CreateTrialChallengeCard` 第 5 条）。随后在 Go 各服务里搜了「把发号函数传进存储层」的写法，没有别处；锦标赛建淘汰赛对阵和赛季发奖用的是事务外预分配好的号，本来就对。

**4. 单人 PvE 收益断言怎么定的**

收益规则见 [角色升级与战斗经济 v1](../planning/player-leveling-and-battle-economy-v1.md) §2.4：单人 PvE 只有胜局产出；胜局经验取规则表（单人 PvE、胜）与怪物经验的较大者，所以一定大于 0，满级照加；银两受每周上限，到了硬上限可以是 0，但这时一定带 `battle_silver_diminished`（`EvaluateWeeklySilverCap`：硬上限分支直接置位）。断言只用这些不随账号状态变化的性质，不比具体数值，换表不用改冒烟。

个人的 `BattleEndS2C` 只由 scene 在结算随存档落盘之后发（battle 节点只发公共终局帧，见 `battle_room_manager.cpp` 的注释），收益字段与近期战斗结果同源，所以机器人收到推送时这些字段一定已经填好，不用另外查。机器人记下整条推送时只认当前对局的那一条，登录补推的旧局照旧被过滤。

**5. 还没覆盖的，以及标准的补法**

- **锦标赛海选、淘汰、助威、预测、领奖**：要等报名期（42 天）过去。标准做法是给 match 加一条只在 dev 运行模式放行的 GM 指令「把当前赛季推进到下一阶段」，走与 `GmSetPlayerLevel` 同一条放行链（`cpp/nodes/gate/SECURITY.md` §3），内部调用现有的 `AdvanceTournamentSeason`（它已经有 `nowOverrideMs` 参数，生产调用传 0），再加一个至少两支队伍打满海选、淘汰、领奖的场景。否决的做法：直接改库的夹具（像 `ratingfixture` 那样要分段手工跑，进不了一键门禁）；在规则表里把阶段时长配短（表是所有环境共用的，会被带上线）；在 match 配置里加赛程覆盖项（线上误开的风险面，又和 GM 放行链重复）。这是一项独立的工作，单独开任务做。（2026-12-11 第三轮已按此落地，见下文「第三轮补齐」。）
- **残局的验题对局、发布、他人破局、点赞、标准解回放**：验题要求作者在限定回合内打赢，而每道新题的 `puzzle_seed` 不同，自动战斗的胜负不可预期，断言会时红时绿。要补得先证明某个题面（敌人血量压到下限 10%、回合给满 6）在自动战斗下必胜，或让测试能固定验题局的种子；没有运行证据前不加。
- **单人 PvE 的掉落与任务进度**：掉落有概率（2 号怪的物品 50% / 20%）；1 号怪的物品必掉，但背包满时整批改投邮件（`items_mailed`）；任务进度要账号先接任务。断言前要先清背包、接任务，属于账号前置状态的准备，和锦标赛那条一起做最省。

**6. 场景里的取舍**

- 锦标赛场景每次用新账号 `robot_95<毫秒时间戳><序号>`：锁定报名后不能退队，固定账号第二次跑会撞「已在本赛季其他战队」。
- 等级用 GM 设到 `min_level`，match 读的是已落盘的等级：GM 改等级当场请求存盘（`RequestKeyProgressSave`），场景对等级不足的回包每 3 秒重发、最多等 90 秒；等级不足时服务端什么都不写，重发安全。
- 不在报名期就判失败而不是跳过：门禁把 `SKIP` 也算红，而且报名期过了说明本机库该清了，失败信息里写明。（第三轮修订：不在报名期时先用 match 的 GM 指令推到下一个报名期，推不动才判失败，不再要求清库，见「第三轮补齐」第 4 条。）
- 残局场景用固定账号 `robot_9973`，开头删掉这个账号上次留下的全部题目，所以能重复跑（每人最多 10 题，不清会被上限挡住）。
- 同一账号两次请求之间隔 1.1 秒：gate 默认按账号每个窗口限 3 次。

**7. 否决的做法（第二轮）**

- 给锦标赛场景加「跳过等级校验」的开关或测试后门：后门会跟着代码上线；用 GM 升级走的是真实路径。
- 只在锁定报名时统一查全队等级、让 match 缓存等级：见群仙问道赛 v1 第八节 8.3。
- 收益断言比对具体数值（1000 经验、600 银两）：数值随策划调表变，冒烟会因为调数值而红，挡的却不是缺陷。

**8. 第二轮已做的验证**（Claude，都不起服、不编译）

- 新增和改过的 Go 文件 `gofmt -l` 为空；契约测试在 Windows 上 14 条全过（新场景放进运行清单之后重跑）。
- 配表补丁 `tools/scripts/tournament_level_tip_xlsx_patch.py` 写了 `Tip.xlsx`、`TipText.xlsx`、`UiText_Game.xlsx` 各自的行，读回核对一致，重跑三张表都报 `[ALREADY CURRENT]`。改前的三张表备份在会话共享笔记目录。
- 新场景只核对了用到的消息号、取值函数和辅助函数签名；新码 `kMatchTournamentLevelTooLow` 与两个 `GAME_TOURNAMENT_025x` 常量要导表后才有定义。

**9. 交 Gemini 的命令**（按顺序；前一步红了就停下，把首错交回 Claude）

```powershell
dev.bat gen
```

导表：生成新码与客户端文案常量。然后在同级 `mmorpg-client` 里：

```powershell
.\gen.bat client
```

```powershell
pwsh -File tools/client_compile_check.ps1
```

回到本仓：

```powershell
Push-Location go/match; go build ./...; if ($LASTEXITCODE -eq 0) { go test -count=1 ./internal/constants/ ./internal/logic/ ./internal/authority/ }; "== match exit=$LASTEXITCODE"; Pop-Location
```

```powershell
Push-Location robot; go mod vendor; go build ./...; if ($LASTEXITCODE -eq 0) { go test -count=1 ./... }; "== robot exit=$LASTEXITCODE"; Pop-Location
```

```powershell
pwsh -File tools/scripts/tests/smoke_gate.tests.ps1
```

```powershell
pwsh -NoProfile -File tools/scripts/build_and_start_game.ps1
```

```powershell
pwsh -NoProfile -File tools/scripts/smoke_gate.ps1
```

预期：match 与 robot 两行都是 `exit=0`；契约测试 `total=14 pass=14 fail=0`；门禁 `Scenarios: 25 of 25 passed`、末行 `SMOKE_GATE_OK`（第三轮及其续补各加了一个场景，现在契约测试 16 条、门禁 `27 of 27`，按「第三轮补齐」第 8 条的命令跑）。客户端 EditMode 的 `TournamentClientTests` 新加了两条断言，在 Unity 里跑一遍。

**Java 版**：本门禁只覆盖 C++ / Go 版。Java 版没有对应的门禁，待做；两版共用的只有 robot 场景本身（它们打的是客户端契约）。

#### 第三轮补齐（2026-12-11，Claude）：锦标赛报名期之后的整季流程

按「第二轮补齐」第 5 条定下的标准做法实现。玩法侧的定案（为什么要这条 GM、为什么一步一推、两处结算问题）另写在[群仙问道赛 v1 第九节](../planning/season-team-tournament-v1.md)。

**1. match 的开发期 GM：把当前赛季推进到下一阶段**

- 协议：`proto/match/match_service.proto` 新增 `rpc GmAdvanceTournamentStage`。请求带调用方看到的 `season_id` 与 `expected_stage`，回包带推进之后的 `TournamentSeasonView`。不加新 tip 码：现状与请求不一致回 `kMatchTournamentStageClosed`（同时回现状），被拒回 `kFeatureUnavailable`（与 gate、scene 拒 GM 客户端指令同一个码）。
- 放行链与 `GmSetPlayerLevel`（消息号 175）相同，见 `cpp/nodes/gate/SECURITY.md` §3：
  1. gate 按消息号拦。消息号登记在 `cpp/nodes/gate/gate_gm_client_messages.h`（现在 9 条），`GATE_RUN_MODE` 不是 dev / test 就回信封 `kFeatureUnavailable`。
  2. match 按新环境变量 `MATCH_RUN_MODE` 再拦一次，防绕开 gate 直连 match 的 gRPC（`go/match/internal/svc/run_mode.go`）。解析规则与 C++ 的 `ParseRunMode` 相同：没设、prod、拼错都按生产处理；值不认识时启动日志记一行 error。
  3. 生产部署不注入任何 `*_RUN_MODE`，两道都关，没有配置项能打开。刻意不用 go-zero 配置里的 `Mode`：K8s 的 dev 档也写 `Mode: dev`，配置能打开的闸不算闸。
  4. 本地联调的 `start_game.ps1`、`go_services.ps1` 与 `deploy/debug/compose.game.yml` 把 `MATCH_RUN_MODE` 设成 dev，前两个只在没设时兜底。match 启动日志有一行 `[match] GM client RPCs allowed=<true|false> (MATCH_RUN_MODE="…")`。
- 推进的做法：把赛季时钟拨到当前阶段的结束时刻，再调定时推进用的同一个入口 `AdvanceTournamentSeason(ctx, 该时刻, 发号)`（`go/match/internal/logic/tournament_gm_logic.go`）。各阶段的结束时刻：报名 → `qualifier_start_ms`，海选 → `knockout_start_ms`，淘汰 → `settle_start_ms`，展示 → `end_ms`。
  - 每次只走一步，走的全是生产代码：报名截止转海选、海选截止排对阵树、淘汰赛到期裁决并结算发奖、展示期满开下一赛季。
  - 永久 ID 照旧在事务外预分配。发号器抽成 `tournamentIDAllocator`，定时推进也改用它，两处同一份。
- 防重与并发：只有请求里的（赛季号, 阶段）与现状一致才推进。所以重发不会连推两步，定时器先走了一步，GM 也不会再推一步。推进之后重读；时钟已拨到结束时刻却没走动，回内部错误并记 error，不让调用方以为推进了。
- 时间上的副作用：
  - 推进一整圈之后，下一赛季从上一季的 `end_ms` 开始，所以各时间点比按真实日程整体后移约 56 天。写入口只看阶段、不看时间，不影响玩法。
  - 淘汰赛的单轮截止按拨过的时钟算，落在将来，按真实时间走的定时器不会提前判负。
  - 本机库跑多了，客户端显示的倒计时会越来越长。要回到真实日程就清库（游戏未上线）。

**2. 补场景时查出并修掉的结算问题**（`go/match/internal/authority/tournament.go`）

1. **全季只有 1 支已报名战队时，这支队拿冠军档**。
   - 原因：不办淘汰赛（对阵树大小 0）时，没进淘汰赛的队按海选种子定名次，唯一一支队就是第 1 名。它拿到冠军档奖励和冠军称号，一场没打。策划 V1 2.2「M < 2」写的是只发参与保底。
   - 改法：新增 `tournament.FinalRankWithoutKnockout`。不办淘汰赛时名次为 0，只按完赛场次发参与保底；一场没打就什么都不发。
   - 本机很容易触发：报名冒烟每跑一次留一支锁定报名、没有对手的队。
   - 用例：`TestFinalRankWithoutKnockout`，以及真库的 `TestTournamentAdvanceLoneSquadGetsNoPlacement`。
2. **淘汰赛到期裁决按快照判**。
   - 原因：`resolveOverdueKnockoutMatches` 一次查出全部到期对局，再逐个裁决。前一场刚把胜者（半决赛还有败者）填进后面轮次的槽位，快照里那还是空槽，于是后面一轮要么整场被跳过，要么刚填进来的一方被当成缺席、判给另一方。
   - 几轮同批到期的情形：停服跨过几轮截止，或时钟一次拨到结算时刻。被跳过的决赛没有冠军，赛季照样按结算时刻结算。
   - 改法：每场按本事务里的最新行重读，已不在等待 / 就绪状态的跳过。
   - 用例：真库的 `TestTournamentAdvanceSettlesWholeBracketWhenRoundsExpireTogether`（3 支队、4 强对阵树带一个轮空，半决赛和决赛同批到期，整树判完、冠亚季军各得其位）。

**3. 新场景 `tournament_season_smoke`**

- S1：观众账号登录，用 GM 推到一个全新赛季的报名期。
- S2：两队队员登录。
- S3：GM 把队员升到参赛等级。
- S4：两队建队、入队、排阵、锁定报名。
- S5：观众给甲队助威。
- S6：GM 推进到海选。
- S7：两队打保底完赛场次（规则表 2 场）的海选，每局六人直连、锁定战前变阵、自动战斗到终局，再核对两队的海选场次。
- S8：GM 推进到淘汰赛，确认是两强决赛（BO3）。
- S9：观众预测甲队赢。
- S10：逐局打决赛，直到决出胜负。
- S11：等 match 的赛季驱动结算（冠军 1、亚军 2）。
- S12：队员与观众领奖（冠军档 / 亚军档 / 助威档），带附件的必须回邮件号。
- S13：观众读神机问道榜，决赛那条预测已结算、命中与否和冠军一致。
- S14：GM 推进到下一赛季的报名期。

每次用新账号 `robot_96<毫秒时间戳><序号>`。结论行是 `TOURNAMENT_SEASON_SMOKE_OK …` 或 `TOURNAMENT_SEASON_SMOKE_FAIL step=… reason=…`；每步通过另记一行 `PASS step=… elapsed=…s`，首次实跑据此看耗时分布。

**4. 场景里的取舍**

1. **开头总是推到一个全新赛季**。这一季只有本场景的两支队：海选里两队最多交手 2 次（不超过 4 支队时放宽），淘汰赛是两强 BO3 决赛。前面报名冒烟留下的队不进这一季。推进途中，定时器可能先把 0 支队的淘汰赛结算掉；GM 这时回 `StageClosed` 和已经前进的现状，场景采纳现状接着推。
2. **海选打满保底完赛场次（2 场），不打满 6 场上限**。后 4 场走的是同一条路径，只多 4 局战斗、3~4 分钟，不多覆盖代码。任务里「打满海选对局」按这个理解。
3. **锦标赛对局有战前变阵**（开了禁技，最长 25 秒）。变阵期间开自动战斗会被拒，所以场景先在直连上发 `UpdateBattlePrep{ready:true}` 锁定，等变阵结束后的第二个 `BattleStart`，再开自动战斗。全员锁定就立即开打，不等满 25 秒。
4. **上一局的战斗锁没释放时开下一局，回 `kMatchTournamentMatchNotReady`**。这时对局已退回可重开的状态，场景每秒重发，最多 20 秒。
5. **预测只断言神机问道榜，不断言预测奖励**：规则表命中 2 场才发，两队只有一场决赛。（续补后：预测奖励由对阵树冒烟断言，见「第三轮补齐（续）」第 6 条。）
6. **冠军是谁不定**（自动战斗）。只断言冠军是两队之一、两队名次一个 1 一个 2，奖励档按名次核对。
7. **结尾推到下一赛季的报名期**，下次门禁的报名冒烟直接可跑。报名冒烟的 T1 也改了：不在报名期时先用 GM 推到下一个报名期（步骤 `T1-roll`），推不动才判失败。这样整季冒烟中途失败、停在海选或淘汰赛，也不会把下一次门禁的报名冒烟带红，不用再清库。「第二轮补齐」第 6 条已就地标明修订。
8. 领奖的 RPC 是 `ClaimTournamentReward`（单数），一次领本季的全部奖励。任务原文写的 `ClaimTournamentRewards` 就是它。
9. 判定写成纯函数，各有单测（`robot/tournament_season_smoke_scenario_test.go`）：GM 回包怎么采纳、推到报名期的循环（含步数上限、定时器抢先、被拒）、领奖回包、预测榜。用例对每个判定都有放行与拦截两面，防止「该红不红」。

**5. 还没覆盖的**（续补后已改：下面的对阵树、局间代开和预测奖励都已覆盖，现状以「第三轮补齐（续）」第 11 条为准）

- **四强以上的对阵树**（半决赛、季军赛、轮空）：要 4 支以上的队，账号和战斗数翻倍，超出单个场景 600 秒的预算。这部分的推进逻辑有上面第 2 条的真库用例。要补就另起一个场景，并给它单独的超时。
- **淘汰赛超时判负、BO3 局间超时代开**：要等真实时间（单轮 4 小时、局间 60 秒）。局间代开能等，但场景要再长 1 分钟以上，没加。
- **预测奖励**：见上面第 4 条第 5 点。

**6. 否决的做法（第三轮）**

- GM 直接改阶段字段：跳过报名截止转海选、排对阵树、结算发奖这些生产代码，等于没测。
- GM 一次推到底：海选、淘汰赛的对局要在中间阶段打，只能一步一推；多步由调用方循环。
- 推进请求不带期望阶段：重发或与定时器并发时会连推两步，整个阶段被跳过。
- 为「阶段不对」新加 tip 码：调用方只需要知道「没推，现状是这个」，`StageClosed` 加回包里的现状够用。
- 用 go-zero 的 `Mode` 或 match 配置开关放行：见上面第 1 条第 3 点。

**7. 第三轮已做的验证**（Claude，都不起服、不编译）

- 新增和改过的 Go 文件 `gofmt -l` 为空；契约测试 `smoke_gate.tests.ps1` 在 Windows 上 14 条全过（新场景放进运行清单之后跑的）。
- 新场景用到的协议取值函数、枚举与消息号，逐个对照 `go/proto` 与 `robot/generated/pb/game` 核对过，都在。`GmAdvanceTournamentStage*` 的 Go 类型与消息号要 proto 生成之后才有，所以 match 与 robot 现在都编不过，这是预期的。
- match 单测、真库用例、robot 单测、gate 编译、新场景都没有运行。

**8. 交 Gemini 的命令**（按顺序；前一步红了就停下，把首错交回 Claude）。续补之后已按「第三轮补齐（续）」改过，这里就是完整清单。

```powershell
dev.bat gen
```

导表加 proto 生成一起做。截至续补，GM 指令的消息号（605）与第二轮的 `kMatchTournamentLevelTooLow` 都已生成过；这一步现在是为了导出「第三轮补齐（续）」第 1 条改的 4 句界面文案，所以不能只跑 `proto-gen-run`。

预期：退出码 0，末行 `All generation complete (tables + proto).`。`proto/message_id.txt` 里 `605=MatchServiceGmAdvanceTournamentStage` 还在，本节没有新协议。导出的界面文案换成新文案，用下面这条核对，预期输出 `zh True en True`：

```powershell
python -X utf8 -c "z=open('generated/client_localization/locale_zh_cn.pb','rb').read(); e=open('generated/client_localization/locale_en.pb','rb').read(); print('zh', '本季海选达标战队不足 2 支'.encode() in z, 'en', b'Under 2 teams met the qualifier minimum' in e)"
```

输出里有 `False`，说明导表没读到新的 `UiText_Ui.xlsx`：先跑 `python tools/scripts/tournament_knockout_entry_text_xlsx_patch.py --dry-run`，应报 `[ALREADY CURRENT]`；报别的就交回 Claude。然后在同级 `mmorpg-client` 里：

```powershell
.\gen.bat client
```

```powershell
pwsh -File tools/client_compile_check.ps1
```

预期：编译检查通过。续补改了客户端的 `TournamentUiRoot.cs`、`TournamentModels.cs` 与 EditMode 用例 `TournamentClientTests.cs`（「第三轮补齐（续）」第 4 条）：在 Unity 的 Test Runner 里跑 `TournamentClientTests`，新用例 `SquadMayStartMatch_OnlyForAliveSquadsWhileMatchesCanStart` 应通过。回到本仓：

```powershell
Push-Location go/match; go build ./...; if ($LASTEXITCODE -eq 0) { go vet ./internal/svc/ ./internal/logic/ ./internal/tournament/ ./internal/authority/ ./internal/server/ }; if ($LASTEXITCODE -eq 0) { go test -count=1 ./internal/svc/ ./internal/logic/ ./internal/tournament/ ./internal/authority/ ./internal/server/ }; "== match exit=$LASTEXITCODE"; Pop-Location
```

预期 `== match exit=0`。新用例：`TestGmClientRpcAllowedByRunMode`、`TestGmAdvanceTournamentStage*` 五条（续补加了 `TestGmAdvanceTournamentStageWaitsForLiveKnockoutGames`）、`TestFinalRankWithoutKnockout`、`TestTournamentStandingsOrder`。没设 `MATCH_IT_TIDB` 时三条真库用例 SKIP，另用一次性 TiDB 跑（清库后由用例自己建表）：

```powershell
Push-Location go/match; $env:MATCH_IT_TIDB='127.0.0.1:<端口>'; $env:MATCH_IT_REQUIRE_TIDB='1'; go test -count=1 -v ./internal/authority/ -run 'TestTournamentAdvance'; "== match tidb exit=$LASTEXITCODE"; Remove-Item Env:MATCH_IT_TIDB, Env:MATCH_IT_REQUIRE_TIDB; Pop-Location
```

预期三条都 PASS、0 SKIP（续补加了 `TestTournamentAdvanceSeedsOnlySquadsThatPlayedTheMinimum`），`== match tidb exit=0`。

```powershell
Push-Location robot; go mod vendor; go build ./...; if ($LASTEXITCODE -eq 0) { go test -count=1 ./... }; if ($LASTEXITCODE -eq 0) { go build -o robot.exe . }; "== robot exit=$LASTEXITCODE"; Pop-Location
```

预期 `== robot exit=0`。新用例：`TestTournamentSmokeGmOutcome`、`TestTournamentSmokeRollToRegistration`、`TestTournamentSmokeRollToRegistrationStopsWhenStuck`、`TestTournamentSmokeClaimError`、`TestTournamentSmokePredictionError`（续补把这两条从 `TestTournamentSeasonSmoke*` 改名并扩成多档、多条），以及对阵树冒烟的 `TestTournamentBracketSmokeSeeds`、`TestTournamentBracketSmokeLayoutError`、`TestTournamentBracketSmokeStandingsError`、`TestTournamentBracketSmokeExpectations`。

```powershell
pwsh -File tools/scripts/tests/smoke_gate.tests.ps1
```

预期 `total=16 pass=16 fail=0`。

```powershell
pwsh -NoProfile -File tools/scripts/build_and_start_game.ps1
```

预期：gate 带新的 GM 消息号编过；启动输出的 GM 那一行带 `MATCH_RUN_MODE=dev`；match 日志有 `[match] GM client RPCs allowed=true (MATCH_RUN_MODE="dev")`。先单跑新场景，好分清问题在哪：

```powershell
Push-Location robot; .\robot.exe -c etc/tournament_season_smoke.yaml; "== season smoke exit=$LASTEXITCODE"; Pop-Location
```

预期最后一行形如 `TOURNAMENT_SEASON_SMOKE_OK season=<N> champion_squad=<甲或乙队号> qualifier_battles=2 final_games=<2 或 3> auto_launched_games=1 rewards_claimed=7 next_season=<N+1> elapsed=<秒>s`，`== season smoke exit=0`。把每步 `PASS step=… elapsed=…s` 的耗时一并交回。门禁给这个场景 1200 秒，总耗时超过 900 秒就交回 Claude 查慢在哪一步。S10 卡在第 2 局时，失败行会提示去 match 日志找 `[tournament] auto-launch BO3 game failed`。

```powershell
Push-Location robot; .\robot.exe -c etc/tournament_bracket_smoke.yaml; "== bracket smoke exit=$LASTEXITCODE"; Pop-Location
```

预期最后一行形如 `TOURNAMENT_BRACKET_SMOKE_OK season=<N+2> champion_squad=<1 号种子的战队号> qualifier_battles=5 bracket=8 rewards_claimed=17 next_season=<N+3> elapsed=<秒>s`，`== bracket smoke exit=0`。`season` 比整季冒烟的 `next_season` 大 1：B1 总是推到一个新赛季。总耗时超过 900 秒同样交回。

```powershell
pwsh -NoProfile -File tools/scripts/smoke_gate.ps1
```

预期 `Scenarios: 27 of 27 passed`、末行 `SMOKE_GATE_OK`。

可选，验证第二道锁 fail-closed（停服之后做）：

```powershell
$env:MATCH_RUN_MODE='prod'; pwsh -NoProfile -File tools/scripts/start_game.ps1; Push-Location robot; .\robot.exe -c etc/tournament_season_smoke.yaml; "== exit=$LASTEXITCODE"; Pop-Location; Remove-Item Env:MATCH_RUN_MODE
```

预期 `TOURNAMENT_SEASON_SMOKE_FAIL step=S1-roll reason=…MATCH_RUN_MODE…`，`== exit=1`；match 日志有一行 `[tournament] GmAdvanceTournamentStage refused player=…`。做完停服，不带这个变量重新起服。

**红了怎么分**：失败行的 `step=` 指出是哪一步。

- `S1-roll` 带 `MATCH_RUN_MODE`：match 不是 dev 模式。
- 业务码非 0：看 match 日志里对应的 `[tournament] … failed` 行。
- `S7` / `S10` 等结果超时：战斗结果经 battle → Kafka → match 回写，先看 match 日志里的 `[tournament]` 错误。
- `S12` 缺邮件号：match 的发件没装配（`MAIL_PRODUCER_SECRET_MATCH`）。
- `S1-roll` / `B1-roll` 报还有对局在打或在局间：上一轮场景停在了淘汰赛中途。局间换阵会接着自动开下一局，最省事是停服、清库后重跑（游戏未上线）。
- `B7` 种子或对阵树形状不对、`B10` 名次或榜序不对：失败行写明了实际与预期，连同 match 日志的 `[tournament]` 行交回。
- 都交回 Claude，附失败行与对应进程日志的那几行。

**Java 版**：同样的 GM 指令、两处结算修正和整季冒烟记为待办，见 Java 仓 `PARITY.md`。

#### 第三轮补齐（续）（2026-12-11，Claude）：淘汰赛对阵树、BO3 局间自动开局，以及补的时候查出的问题

接着「第三轮补齐」第 5 条列的缺口往下补，过程中查出的问题当场修掉。玩法侧的定案写在[群仙问道赛 v1](../planning/season-team-tournament-v1.md) 9.6～9.9。

**1. 海选没打满参与保底场次的队不进淘汰赛**（`go/match/internal/authority/tournament.go` 的 `transitionToKnockout`）

- 查出的问题：原来海选截止时，所有已报名的队都排种子、进对阵树，一场海选没打的也算。淘汰赛里对手不就绪时按种子判胜负，所以一支队可以一场不打，靠对手缺席晋级、拿名次奖。这违反 project-vision 红线 2「零操作收益倒挂正常游玩」。策划 2.2 第 3 点按「海选有效战队数 M」定对阵树规模，却没定义什么叫「有效」。
- 改法：「有效」定为海选打满 `participation_min_matches` 场（规则表 2 场），与参与保底是同一个门槛。
  - 海选截止时，没打满的已报名队转为出局，种子和名次都是 0：不进对阵树，没有名次档。参与保底本来就要打满这个场数，所以这种队什么奖励都没有。
  - 达标队按海选积分序排种子，对阵树规模按达标队数定。
- 用例：真库 `TestTournamentAdvanceSeedsOnlySquadsThatPlayedTheMinimum`。
- 界面文案：讲淘汰赛资格的 4 句（`UI_TOURNAMENT_0074`、`0095`、`0176`、`0177`）改为「海选达标」的说法，ID 与常量名不动。
  - 补丁脚本 `tools/scripts/tournament_knockout_entry_text_xlsx_patch.py`，已在本机改好 `data/localization/UiText_Ui.xlsx`。脚本先核旧文再写；保存前核对文件在载入之后没被别的窗口改过；已是新文案就只报告。
  - 导表之后客户端才换文案。截至写本节，`generated/client_localization/` 里导出的还是旧文案。

**2. 积分榜分段排序，客户端按种子画晋级线**（同文件的 `tournamentStandingsBand`、`tournamentStandingsLess`）

- 查出的问题：淘汰赛期间，已出局（有名次）的队排在还在对阵树里（名次未定）的队前面。客户端按名次画晋级线，可入围数不是 2 的幂时没有第 K 名，名次有并列，没打满海选场次的队没有种子，线会画错。
- 改法：服务端把积分榜分 4 段。
  - 0：已定冠亚军。
  - 1：还在对阵树里（已排种子、仍是已报名、名次未定），段内按种子。
  - 2：其余已定名次的，按名次。
  - 3：没有名次的，按海选积分序。海选期人人都在这一段。
  - 还在打的队名次只会比已出局的好，所以排在已定名次的前面。唯一例外是决赛先于季军战打完：这时还在打的只剩季军战双方，排在冠亚军之后。
- 客户端（`TournamentWindow.cs`）：晋级线画在最后一支对阵树里的队（种子 1..`KnockoutTeamCount`）之后，晋级队数就是这一行的全榜序号。
- 用例：`TestTournamentStandingsOrder`。对阵树冒烟的 B10 在真库上断言结算后的榜序。

**3. GM 推进遇到在打的淘汰赛对局时不拨钟**（`go/match/internal/logic/tournament_gm_logic.go`、`CountLiveTournamentKnockoutGames`）

- 查出的问题：淘汰赛期间还有对局在打（`IN_BATTLE`）或在 BO3 局间换阵（`INTERMISSION`）时，GM 照样把时钟拨到 `settle_start_ms`，会出两个错：
  - 到期裁决把依赖这一场的下一轮按缺席判掉，赛季当场结算。
  - 这一场的战斗结果晚到，`ApplyTournamentBattleResult` 不看阶段，还会改写已经结算的对局和名次。
- 实时推进碰不到这种情形：各轮截止相隔 `knockout_round_timeout_seconds`（4 小时）。冒烟里却常见：上一轮场景在淘汰赛中途失败，下一轮的 B1 / S1 一开头就推进赛季。
- 改法：淘汰赛阶段推进之前，先数处在这两种状态的淘汰赛对局，有就回 `kMatchTournamentMatchNotReady` 和现状，不拨钟。robot 的 `tournamentSmokeGmOutcome` 把这个码翻成：还有对局在打或在局间，等它打完，或者清库后重跑。
- 留下的窗口：检查和推进不在同一个事务里。两步之间双方队长恰好都就绪开打的窗口是毫秒级，而且只在开发环境。
- 用例：`TestGmAdvanceTournamentStageWaitsForLiveKnockoutGames`；robot 的 `TestTournamentSmokeGmOutcome` 加了一条。

**4. 客户端：没在操作的队员地域探测过期，淘汰赛和局间自动开局成不了局**（客户端仓 `luhailong-cpp/mmorpg-client` 的 `TournamentUiRoot.cs`、`TournamentModels.cs`）

- 查出的问题：这是生产缺陷，冒烟碰不到，因为 robot 每局开打前自己探测。
  - 锦标赛成局要求阵容里每名队员的地域探测都没过期（match 的 `buildGlobalDirect`，默认 120 秒）。
  - 客户端原来只在本人操作时探测：开赛事界面、点就绪。
  - 可淘汰赛是后就绪的队长一就绪就开打，BO3 后面几局在局间到点由 match 自动开。这些时候多数队员没在操作，探测早已过期，开局失败。
- 改法：本队可能被拉进一局时，客户端后台续探测，与组队同一做法（`TeamClient` 每 25 秒）。
  - 判断写在 `TournamentOverviewSnapshot.SquadMayStartMatch`：赛季在海选或淘汰赛，本队还没出局。
  - 不开赛事界面的队员，总览可能停在报名期，所以报名期的快照按估算的服务端时刻判断海选是否已开始。草稿队也算：海选开始时人数够的草稿队会自动转为已报名。
  - 探测提交成功后缓存 30 秒，缓存期内不发包，所以实际约 50 秒探测一次，在 120 秒有效期之内。
  - 不开赛事界面的队员没有总览，不知道自己在战队里，所以进游戏后先拉一次总览（不带历届），失败一分钟后再拉。先排好下一次再发请求，被熔断或限流拒绝时也不会每帧重试。
- 报名期（一季 42 天）、出局之后、结算之后都不探测。
- 用例：EditMode 的 `SquadMayStartMatch_OnlyForAliveSquadsWhileMatchesCanStart`。真实效果要人工看：两个客户端各在一队，一方挂机不开界面，另一方就绪后能开局。

**5. BO3 局间自动开局进了整季冒烟**（`robot/tournament_season_smoke_scenario.go` 的 S10）

- 决赛第 2 局不再由队长发起，而是等 match 在局间到点（规则表 `intermission_seconds`，默认 60 秒）自动开局。
  - 先给六名出战队员续探测（就是第 4 条那个问题），再等到 `IntermissionDeadlineMs` 加 60 秒余量。
  - 期间每 20 秒续一次探测，同时轮询总览，直到这一局进入在打状态、带上战斗号。
  - 超时的失败行提示去 match 日志找 `[tournament] auto-launch BO3 game failed`。
- 第 1、3 局仍由队长发起，两条开局路径都覆盖。结论行多了 `auto_launched_games=1`。

**6. 新场景 `tournament_bracket_smoke`：8 强对阵树的确定性冒烟**（`robot/tournament_bracket_smoke_scenario.go`）

- 为什么要它：整季冒烟只有两支队，淘汰赛是两强决赛。对阵树里的轮空、八进四、半决赛败者进季军战、季军战、多轮同批到期裁决都碰不到。
- 做法：5 支队报名，海选真打；淘汰赛是 8 强，但一局都不打。
  - 只让 5 号种子的队长在八进四就绪，然后 GM 把时钟拨到结算时刻，各轮同一批到期裁决：只有一方就绪时就绪的一方胜，双方都没就绪时海选种子高者胜。
  - 结果只取决于种子号，所以每个名次、每档奖励、每条预测都能事先断言。淘汰赛真打与局间自动开局由整季冒烟覆盖。
- 海选打一个 5 队的环：甲乙、乙丙、丙丁、丁戊、戊甲。
  - 每队恰好 2 场，等于保底完赛场次；每对只交手一场，报名超过 4 队时同一对至多交手一场。
  - 每场由先手队长挂单、后手队长配对。新赛季全服只有这一张挂单，配对是确定的。
- 按种子号的预期结果：

| 种子 | 八进四 | 半决赛 | 决赛 / 季军战 | 名次 | 奖励档 |
|---|---|---|---|---|---|
| 1 | 轮空 | 胜 5 号（种子高） | 决赛胜 2 号（种子高） | 1 | 冠军 |
| 2 | 轮空 | 胜 3 号（种子高） | 决赛负 1 号 | 2 | 亚军 |
| 3 | 轮空 | 负 2 号 | 季军战胜 5 号（种子高） | 3 | 季军 |
| 4 | 负 5 号（没就绪） | — | — | 5 | 八强 |
| 5 | 胜 4 号（就绪） | 负 1 号 | 季军战负 3 号 | 4 | 四强 |

- 观众给 1 号种子助威，1 号进了四强，领助威档。观众预测八进四 5 号胜、第二个半决赛 2 号胜，两条都命中，达到规则表 `prediction_reward_min_hits`（2 场），领竞猜纪念礼。
- 这一个场景在真库上走过的生产代码：
  - 排种子与建对阵树：轮空预填进第二轮，季军战预建。
  - 到期裁决：只有一方就绪、按种子判、多轮同批到期（「第三轮补齐」第 2 条第 2 点修的就是这里）。
  - 晋级：半决赛败者进季军战，季军战定第 3、4 名，八进四败者第 5 名。
  - 奖励：季军档先于四强档判定；助威档与竞猜纪念礼在这里真实发放。
  - 积分榜：结算后按名次排（本节第 2 条）。
- 判定写成纯函数，各有放行与拦截两面的单测（`robot/tournament_bracket_smoke_scenario_test.go`）：读种子、对阵树的形状、结算后的积分榜、预期表自洽（名次到奖励档的对应与奖励表的名次区间一致）。
- 账号 `robot_97<毫秒时间戳><序号>`：0 是观众，1..15 是 5 支队的队员。每跑一次，本机库多 16 个角色、两个已结算的赛季。
- 结论行 `TOURNAMENT_BRACKET_SMOKE_OK season=… champion_squad=… qualifier_battles=5 bracket=8 rewards_claimed=17 next_season=… elapsed=…s`。17 是 15 名队员各领一档，加观众的助威档与竞猜纪念礼。

**7. 两个锦标赛场景共用一份骨架**（`robot/tournament_smoke_run.go`）

- 从整季冒烟里抽出来、两个场景共用：登录，同一账号两次请求之间隔 1.1 秒，GM 推进，升级，建队，成局（上一局的战斗锁没释放时每秒重试），打一局，领奖。
- 领奖与预测的判定改成多档、多条的通用版（`tournamentSmokeClaimError`、`tournamentSmokePredictionError`）：每个预期档恰好一条，多领、漏领、领错都算失败。

**8. 门禁按场景给超时**（`tools/scripts/lib/smoke_gate.ps1` 的 `Get-SmokeGateScenarioTimeoutSeconds`）

- 原来所有场景统一 600 秒。两个锦标赛场景都要真打 5 局左右，整季冒烟还要等一次 60 秒的局间换阵，正常 5～8 分钟，贴着 600 秒。
- 现在这两个场景给 1200 秒，其余仍是 600 秒。
  - 超时是最后一道防线：每一步有自己的等待预算，卡住时多半先以 `*_FAIL step=…` 失败，并说清卡在哪。
  - 1200 秒是正常时长的两倍以上，容得下几局打满回合上限、等级落盘慢这类慢而健康的情形。
- 契约测试加了一条：默认 600 秒，两个长场景 1200 秒，运行清单里每个场景都不小于 600 秒。

**9. 水平扩展**

- match 多副本时，GM 请求经 client_rpc_router 落到任一副本：
  - 每次推进都在事务里 `FOR UPDATE` 锁住赛季行，再核对阶段和时间，只有先提交的那次生效。
  - 加上请求里的期望阶段：两个副本同时收到同一个 GM 请求，或者 GM 与定时推进同时到，都只推一步，后到的回 `StageClosed` 和现状。
- 定时推进只在持有 `OwnsWork("tournament:driver")` 租约的副本上跑。GM 不需要这个租约，因为它走的是同一组按状态守卫、可以重入的 SQL。
- 到期裁决每场按事务里的最新行重读，同批多轮到期、多副本并发都不会按旧快照判。
- 地域探测：
  - 探测目标按玩家 ID 在同一地域的 battle 节点之间做一致性分配（`workshard.Owner`），没有热点节点。
  - 提交结果在 match 权威库里按玩家行锁写入（`CommitProfile`），任一副本成局时都读得到。
  - 第 4 条带来的负载与在赛期在线、本队还在赛的人数成正比，每人约 50 秒一次探测，跟着 battle 与 match 的副本数线性扩展。
- 第 3 条留下的窗口与副本数无关：只在开发环境，毫秒级。

**10. 否决的做法（续补）**

- **对阵树冒烟真打淘汰赛**：名次取决于自动战斗，事先断言不了；7 场对局里 4 场是 BO3，场景要 20 分钟以上。
- **对阵树冒烟用 4 支队**：4 强没有轮空，也没有八进四。5 支是同时覆盖轮空、首轮实际对阵与季军战的最少队数。3 支队、4 强带一个轮空的情形已有真库用例。
- **把对阵树并进整季冒烟**：一个场景要 15 分钟以上，红了分不清是哪一段。分开之后，整季冒烟管真打路径，对阵树冒烟管确定性裁决。
- **让结算等在打的对局（推进条件里加「没有在打的对局」），以此关掉第 3 条的窗口**：锦标赛对局没有卡死回收。battle 丢了一局的结果，对局就永远停在在打状态，整季都结算不了，生产上也一样。
- **把第 3 条的检查挪进推进事务**：那是生产路径的推进条件，为开发期毫秒级的窗口改它不值。
- **放宽 match 的探测有效期，或者成局时允许用过期的探测**：所有直连玩法共用这个有效期，过期的地域结果会决定开在哪个地域，不为一个玩法放宽。
- **客户端不分阶段一直续探测**：一季 42 天的报名期和结算后的 5 天全是白耗，所以按阶段和本队状态来判断。
- **门禁统一加长超时**：真卡死的场景要多等 10 分钟才被杀，所以只给两个长场景加。

**11. 还没覆盖的**（取代「第三轮补齐」第 5 条，那里已就地标明修订）

- **淘汰赛按真实时间逐轮到期**（单轮 4 小时）：对阵树冒烟用 GM 拨钟让各轮同批到期，裁决是同一段代码。差的只是定时器按真实时间触发；定时推进本身，整季冒烟 S11 等结算时走过。
- **季军战真打、16 强对阵树**：开局与战斗结果回写，和 8 强、两强决赛走同一条路径；16 强的规模与对位有单测 `TestKnockoutBracketSizeAndSeeding`。
- **第 4 条的客户端续探测**：robot 自己探测，冒烟测不到，只有 EditMode 单测和人工验证。

**12. 续补已做的验证**（Claude，都不起服、不编译）

- 改过和新增的 Go 文件 `gofmt -l` 为空。`check_go_format.py` 只点名 `robot/logic/handler/message_body_handler.go`，那是等重新生成的 protogen 产物，不是本节的改动（见 [Go 格式门禁](go-format-gate.md)）。
- `check_log_text_english.py`、`check_commit_completeness.py`、两个 C++ 预检（各 13 条）都通过。
- 契约测试 `smoke_gate.tests.ps1` 在 Windows 上 16 条全过，其中一条是别的窗口新加的。
- 文案补丁脚本 `--dry-run` 报 4 句都已是新文案。
- 新场景用到的协议取值函数、枚举与消息号，都对照 `robot/vendor/proto/match` 与 `robot/generated/pb/game` 核对过。GM 指令的消息号（605）与 `kMatchTournamentLevelTooLow` 都已生成。
- match 单测、真库用例、robot 编译与单测、客户端编译与 EditMode、两个锦标赛场景、门禁都没有运行。命令见「第三轮补齐」第 8 条，已按本节改过。

**Java 版**：参与保底门槛、积分榜分段、GM 遇到在打的对局不拨钟，记为待办，见 Java 仓 `PARITY.md`。客户端两版共用，第 4 条不用 Java 版做。

### C. 故障注入矩阵

三个脚本化的场景，各自输出退出码：

1. 机器人在线时强杀场景服与场景管理，重启后第一次进场就成功、不出现 3023（12-09 事故）；
2. 建房前、建房中、建房后分别强杀战斗服并重启，再各做一次同时重启匹配服：约 40 秒内作废，能重新开局（A2；12-11 修订：「约 40 秒」没算取证退避，按新实例就绪起算的上界约 70 秒，见下文「C 的落地」）；
3. 网关崩溃后，卡在孤儿会话 30 秒租约到期的那一秒重登：一次成功、不出现 3023（§6.2）。

仓里可参照的现成做法：`robot/ownership_fault_fullstack_test.go`、`tools/scripts/currency_crash_window.ps1`、[跨区故障演练手册](../ops/cross-zone-failure-test-runbook.md)。

#### C 的落地（2026-12-11）

三个演练脚本、共用库、机器人的 `fault-drill` 模式和判定逻辑的契约测试已写。**契约测试 36 条在 Windows 上全过（不起服、不构建，Claude 跑的）；三个脚本除语法解析外没有执行过；机器人新代码、战斗服故障点和 Go 修复都没有编译，C++ 与 Go 单测没有运行，全部待 Gemini 首次实跑。** 写演练时顺带查出两处代码问题（本节末「演练查出的两处问题」），已在 `main` 的工作区里改掉，同样未编译、未运行。

同日第二轮：负责人要求「以后再修」的现在就修，先按最标准的做法定，不等压测。第一轮登记的限制因此都已处理：
- 「建房中」改由战斗服里的故障点确定地卡住，不再碰运气；
- 读日志改为增量跟随；
- 通用判红直接用 B 的规则；
- 问题 A 的死实例原来熔断 30 秒后会被再选中，改为递增熔断，认定换了实例就不再选；
- 问题 B 原来只提前第一次重试，改为由 scene_manager 按已等时长给重试间隔。

做法、理由和否决的做法写在下面对应的段落里。

**文件**

| 文件 | 作用 |
|---|---|
| `tools/scripts/fault_drill_scene_restart.ps1` | 场景 1：强杀场景服与 scene_manager，重启后第一次进场 |
| `tools/scripts/fault_drill_battle_crash.ps1` | 场景 2：建房前、中、后强杀战斗服，乘以是否同时重启 match，共六格 |
| `tools/scripts/fault_drill_gate_orphan_lease.ps1` | 场景 3：网关崩溃后，在孤儿会话租约到期清理的那一刻重登 |
| `tools/scripts/lib/fault_drill_common.ps1` | 判定（纯函数，只吃日志事件与机器人结果）和运行期辅助（杀进程、读注册中心、补起、起机器人、读日志） |
| `tools/scripts/tests/fault_drill_judgement.tests.ps1` | 不起服的契约测试 36 条：喂样例日志跑判定；日志解码、跟随读和按日志类别判红；三个脚本语法解析；判定认的日志原文、故障点原文与阶段文件名仍在对应源码里 |
| `robot/fault_drill_scenario.go`、`robot/config/fault_drill.go` | 机器人 `fault-drill` 模式的三条腿，配置由脚本现生成；模式名登记在 `robot/main.go` 与 `robot/config/config.go` |
| `cpp/nodes/battle/battle_fault_point.h`；`main.cpp` 的 `ConfigureFaultPoint`；`logic/battle_room_manager.{h,cpp}`；单测 `cpp/nodes/battle/tests/battle_fault_point_test.cpp` | 战斗服故障点，「建房中」的卡点。单测编进 `rpc_controller_test`，与 `battle_minor_play_deadline_test.cpp` 同一种组织方式；头文件登记在 `battle.vcxproj(.filters)` |
| `go/scene_manager/internal/logic/leave_release.go`、`dead_holder_release.go`；新单测 `leave_release_retry_hint_test.go` | 问题 B：「等持有者释放」随错误带回重试间隔 |
| `go/player_locator/internal/logic/leasemonitor.go`、`markofflinelogic.go`；新单测 `holder_release_retry_test.go` | 问题 B：按提示排重试，处理完的认领从心跳交还。新单测替换第一轮的 `lease_expiry_first_retry_test.go`（已删） |
| `go/scene_manager/go.mod`、`go/player_locator/go.mod` | `google.golang.org/genproto/googleapis/rpc` 从间接依赖改为直接依赖（读写 `RetryInfo`；版本不变，go.sum 已有） |
| `go/match/internal/battleplace/battleplace.go`（单测 `battleplace_test.go`）；`go/match/internal/logic/gather.go`（单测 `capability_failure_cooldown_wiring_test.go`）；`go/match/internal/metrics/pool.go` | 问题 A：递增熔断；认定换了实例的不再选；选点指标多一个取值 `gone` |
| `.github/workflows/deploy-config-tests.yml` | 触发路径加上契约测试读的那几份源码（第二轮加了故障点的两份 C++） |

**用法**（仓库根目录。前提：这套服已经用 `start_game.ps1` 起好；只面向本机回环环境）：

```powershell
pwsh -NoProfile -File tools/scripts/fault_drill_scene_restart.ps1
pwsh -NoProfile -File tools/scripts/fault_drill_gate_orphan_lease.ps1
pwsh -NoProfile -File tools/scripts/fault_drill_battle_crash.ps1
```

三个脚本不要同时跑：都要杀进程、重跑 `start_game.ps1`，启动器有全局互斥，演练之间也会互相踩。每个脚本先在 `robot/` 下编 `robot.exe`（两路并行，`-SkipRobotBuild` 跳过）。常用参数：`-Account`（场景 1、3）、`-AccountBase`（场景 2）换账号；`-Zone` 选区；`-OutDir` 指定现场目录；场景 2 另有 `-Points before,during,after`、`-MatchRestart both|no|yes`（第一轮的 `-KillDelayMs` 已随「排队受理后就杀」的卡法删掉）。场景 2 要求 `battle.exe` 已编进故障点；本 shell 里设着 `BATTLE_FAULT_POINT` 时脚本拒绝运行（见下文「战斗服故障点」）。

**退出码与输出**（三个脚本一致）

- 0 = 期望全部成立；1 = 期望被违反、等待超时或环境没备好（服没起、注册中心读不到）；2 = 没走到要演练的路径，不算通过。
- 最后一行是 `FAULT_DRILL_PASS`、`FAULT_DRILL_FAIL` 或 `FAULT_DRILL_INCONCLUSIVE`，后面是 `scenario=…`、事实（`key=value`）和原因（`reasons=…`），同一行写进现场目录的 `result.txt`。
- 现场目录默认 `run/logs/fault-drill/<场景>-<时刻>/`：每条机器人腿的配置、输出和阶段文件，`start_game.ps1` 的输出。服务端日志不复制，结果行之后打印它们的位置；演练里重启过的服务，上一轮的日志在 `run/logs/<cpp_nodes|go_services>/archive/<启动时刻>/`，判定已经连归档一起读。
- 中途出错（等待超时、机器人腿提前退出）按失败收尾，原因以 `drill aborted:` 开头；杀过进程的会尽力重跑 `start_game.ps1` 把服补回来，补不回来只打印，不盖过原因。

| 场景 | 预计耗时 | 期望的最后一行 |
|---|---|---|
| 1 | 5~6 分钟（大头是等旧场景服注册过期，最长 180 秒，再补起一次） | `FAULT_DRILL_PASS scenario=scene-restart player_id=… enter_elapsed_ms=<几百> path=owner-replaced` |
| 3 | 6~8 分钟（等死网关的注册过期，再过清扫器至多两拍） | `FAULT_DRILL_PASS scenario=gate-orphan-lease player_id=… cleanup_window_s=<约 2> enter_elapsed_ms=<约 3000> pending_rounds=<3~4>` |
| 2 | 每格 3~6 分钟；「建房中」两格各多等一次旧注册过期（约 3 分钟）；六格约 26~43 分钟（每格开始前要等上一格被杀的战斗服注册过期） | 每格一行 `FAULT_DRILL_CELL_PASS scenario=battle-crash match_restart=… point=… … landed=…`（也写进 `cells.txt`），最后 `FAULT_DRILL_PASS scenario=battle-crash cells=6 landed=<逐格落点，与时点一致> passed=6` |

**机器人这一侧**（`mode: fault-drill`）

脚本负责杀进程、补起、读日志和判定；机器人只做客户端的动作，每到一个阶段写一个阶段文件（先写临时文件再改名，脚本不会读到半个），需要卡时点的地方等脚本放的放行文件。三条腿：

- `hold`：登录进场后留在线上，直到脚本放停止文件。不发下线：场景 1 要它的会话和位置留在服务端，场景 3 要它在网关被杀后成为孤儿会话。
- `enter-once`：登录（没有角色就建）、可选地等放行文件，然后**只发一次** `EnterGame`，把进没进场、收到过哪些提示码写进结果文件。现成的 `loginAndEnter` 被拒会重试，会把要看的「第一次」盖过去。
- `battle`：单人 PVE。登录后先做地域探测（要连战斗服，得趁它活着），排队到开战；配置要求时，第一局拿到战斗直连后不开自动战斗，写 `battle.direct` 等脚本动手；直连不通时像客户端一样每隔几秒向 match 补签（已开打的局只有补签能让 match 起疑，[battle-instance-loss-early-abort.md](battle-instance-loss-early-abort.md) 4.1）；被放出来就重新排队，直到正常打完一局。

提示码不写数字（`AGENTS.md` §7 第 4 条）：机器人把导表生成的「进入场景失败」枚举值和有没有收到它一起写进结果文件，脚本只看那个布尔值。

**读日志与判红**（第二轮）

- **增量跟随**（`lib/fault_drill_common.ps1` 的 `New-FaultDrillLogFollower`、`Read-FaultDrillLogFollower`）：
  - 每个服务实例记住每份日志读到哪里，每轮只读新写完的行；没写完的最后一行留到下一轮。
  - 按 4 MB 一块读，不把整份读进内存。
  - 第一轮每轮整份重读，日志几百 MB 时一次轮询慢到秒级，场景 3 的放行会跟着晚。
- **换文件的认法**：
  - 归档目录里出现这份日志的新一代，说明服务重启过，当前路径上已是新文件：从头读；新的一代本身也从头读。读重几行对「等某一行出现」无害，漏读才有害。
  - 当前文件比读到的位置还短，或开头 64 字节变了，也从头读。
  - 不用文件的创建时刻认：NTFS 有「文件系统隧道」，同一目录里 15 秒内删掉或改名、再新建的同名文件会继承旧文件的创建时刻。重启正是先把旧日志挪走、紧接着建同名的新文件。
- **时刻**：
  - Go 服务一行一个 JSON，取 `@timestamp`。
  - C++ 节点取 muduo 行首的 `yyyyMMdd HH:mm:ss.ffffff`。它固定按 UTC+8 写（`Node::SetupTimeZone`），与本机时区无关；Windows 上行首的控制台颜色码先去掉。
  - muduo 一条日志跨行时，续行沿用它那一条的时刻：同一块里往前找，块首的续行用上一块最后一条的时刻。
  - 别的没有时刻的行不按时间筛，例如 stderr 里各来源的输出、Go 日志里混进来的非 JSON 行（崩溃时的 panic 原文）。它们和前一行不是同一条日志，前一行的时刻只是下界；拿来筛，会把时间窗开始之后才写的 panic 筛掉。
- **判红用 B 的规则与白名单**（`lib/smoke_gate.ps1` 的 `Get-SmokeGateLogRedRules`、`Get-SmokeGateLogWhitelist`），不另维护一份：
  - 按日志类别分开套：`cpp` 套 gate / scene / battle，`go` 套 Go 服务。区分大小写；白名单只免掉它绑定的那一条规则。
  - 只去掉 `go-dependency-refused` 一条：演练本来就在杀进程，别的服务连它被拒是预期的症状。真正的后果（作废晚了、进不了场）由各场景的判定去抓。
  - `go-kafka-group-not-joined` 照样判红：它只在连续第 8 次入组失败（约一分钟以上）才打，前 7 次只记 info，几个实例同时起停的正常再平衡碰不到它。碰到了，就是重启后消费组一直入不了组，正是演练要抓的恢复缺陷。
  - MySQL 1213（死锁）照 B 的口径算红，红了看原文决定。
  - 故障点的 armed、fired 两行不含判红关键字，契约测试钉住它们不红。

**场景 1：强杀场景服与 scene_manager（12-09 事故）**

做法：hold 腿进场 → 记下场景服的注册 → 强杀场景服与 scene_manager → 等旧场景服的注册从 etcd 过期 → 重跑 `start_game.ps1` 补起 → 再等 25 秒 → enter-once 腿用同一账号重登（顶掉 hold 那条连接），只发一次 `EnterGame` → 判定。

时点怎么卡：

- **补起之前等旧注册过期**。新场景服取最小的空闲节点号；旧注册还占着号时，它拿到的是另一个号，scene_manager 走的是「节点已判死」的放行，碰不到 12-09 修的「原节点号被新进程顶替」那条路径。本机注册租约 180 秒，脚本最多等 240 秒。不主动撤销租约：要演练的就是没人替崩溃的进程收尾。
- **补起后再等 25 秒才进场**。屏障 20 秒，从「scene_manager 起来」与「新场景服注册」两者里晚的那个算起；屏障没过时被挡是事故报告登记的残余（scene_manager 起来不满 20 秒），不是这次要验的。修复之前屏障从第一次有人来进场才起算，等多久第一次进场都会被挡，所以这 25 秒不会把回归藏掉。

判定：第一次进场成功、客户端没收到进入场景失败的提示；login 没有这名玩家的进场失败，没有任何带 `reentry barrier` 的行；scene_manager 没有「屏障从现在起算」（修复之前的行为）；scene_manager 有这名玩家的 `[OwnerReplaced] Location owner process was replaced … treating as unowned` 才算走到（`path=owner-replaced`），走的是节点判死的放行、或根本没有放行日志，退出码 2。另对 login、scene_manager、player_locator、场景服、网关做最小的通用判红：Go 的 `panic:` 与 `fatal error:`、MySQL 1792 / 1364 / 1213、C++ 的 `Check failed` 与 `Assertion failed`（自带实现，不依赖本节 B 的门禁）。

否决的做法：不等旧注册过期就补起（走不到要验的路径）；进场用现成的 `loginAndEnter`（被拒会重试，12-09「要登好几次」的症状正好被它盖住）。

**场景 2：强杀战斗服（A2）**

做法：每格 battle 腿登录、做完地域探测 → 按时点让 `battle.exe` 崩溃（建房前、建房后由脚本强杀；建房中由故障点自己退出，这一格开始前先把战斗服换成开着故障点的，见下）；该格要求时紧接着杀 match → **立刻**重跑 `start_game.ps1` 补起（不带故障点）→ 记下就绪时刻（新战斗服的注册出现；match 也重启时再等它换了进程、端口连得上，两者取晚）→ 等机器人自救到正常打完一局 → 判定。每格开始前先等上一格留下的旧战斗服注册过期，每格都从「只有一个战斗服在册」开始。六格用六个账号（`robot_9963` 起），互不影响。

时点怎么卡：

- **建房前**：机器人登录、探测完先停住，等脚本放 `battle.go` 才排队；脚本先杀再放行。不这样卡的话，排队到建房只要几十毫秒，脚本来不及。
- **建房后**：机器人第一局拿到战斗直连后不开自动战斗，写 `battle.direct`；脚本见到就杀。这一局确定已经建成，时点是确定的。
- **建房中：用战斗服里的故障点确定地卡住**（第二轮）。第一轮的做法是排队第一次被受理就杀、事后按 match 日志归类落点，落点要碰运气。从外面杀卡不准，是因为 match 的能力查询成功到发出建房请求之间只有两次落库（约 5~30 毫秒），战斗服从收到请求到回应答也只有几毫秒。现在的流程：
  1. 这一格开始前先停掉战斗服，等它的注册过期；
  2. 带上 `BATTLE_FAULT_POINT=crash_before_create_battle_reply` 补起（只传给这一次补起的子进程）；
  3. 等新进程注册上，并在它的 stderr 里见到 `[FaultPoint] armed: …` 那一行。此时它是唯一在册的战斗服，然后才起机器人；
  4. 机器人排队成局，match 的建房请求只能落到这个战斗服上。它建好房间与定时器、把开局公告与确认事件交给 Kafka producer 后，应答还没发回时，往 stderr 写 `[FaultPoint] crash_before_create_battle_reply fired: battle_id=<局号>`，然后立即退出；
  5. 脚本等到进程退出，从那一行取局号；该格要求时紧接着杀 match，再补起不带故障点的战斗服。

  这一局在 match 那边是「建房请求结果未知」，正是 12-10 事故 A2 的样子。结果行的 `landed=` 由卡法确定：建房中看故障点有没有触发，建房后看机器人报的持有局，只有建房前按 match 日志归类（没有局被作废）。确定性的单测覆盖另有 `go/match/internal/logic/instance_loss_suspect_wiring_test.go`（建房请求没成时记可疑的接线）。
- **立刻补起、不等旧注册过期**：新实例在原地址（本机战斗服固定端口 20010）应答，match 取证看到的是 E1（原地址上是另一个实例）。等注册过期再补起就只剩 E2，每格多等 3 分钟，也碰不到下面的问题 A。

**战斗服故障点**（`cpp/nodes/battle/battle_fault_point.h`，第二轮）

业界通行的做法是在代码里留命名故障点，由环境变量或测试命令点名开启，例如：
- etcd 的 gofail（`GOFAIL_FAILPOINTS`）；
- TiKV 的 fail-rs（`FAILPOINTS`）；
- MongoDB 的 `configureFailPoint`（要先开 `enableTestCommands`）；
- RocksDB 的 `TEST_SYNC_POINT`（只编进测试构建）。

这里取最小的一种：进程启动时读一次环境变量，点了名的故障点到达时退出进程。目前只有一个故障点 `crash_before_create_battle_reply`，位置在 `BattleRoomManager::HandleCreateBattle` 成功路径的末尾；幂等命中与拒绝都在前面返回，碰不到它。

- **安全边界（fail-closed）**：
  - 只在 `BATTLE_RUN_MODE` 为 `dev` / `test` 时认，与直连开发旁路同一个运行模式判定（`battle_security.h`）。
  - 生产模式下点了名也不开，启动日志打 ERROR。部署链（`k8s_deploy.ps1`）从不注入 `BATTLE_RUN_MODE`，生产恒为 `prod`。
  - 认不出的名字不开，同样打 ERROR；拼错名字不会在意外的地方崩。
  - 只在启动时读一次，运行期没有开关入口，不多一块攻击面。
- **脚本这一侧**：
  - 故障点只经 `start_game.ps1` 的子进程环境传给那一次补起的战斗服（`Invoke-FaultDrillWithEnvironment` 设置、用完还原，动作抛错也还原）。
  - 本 shell 里设着 `BATTLE_FAULT_POINT` 时脚本拒绝运行，否则别的格子、中途失败时的补起也会把它带给战斗服。
  - 正在跑的战斗服如果开着故障点（看它当前 stderr 里有没有 armed 行），脚本会把它换回不带故障点的。这种情况出在「建房中」一格没走到建房就失败，或上一次演练留下的；不换就会留给下一格或之后的冒烟。
- **armed、fired 两行直写 stderr**：控制台日志重定向到文件时 stdout 整块缓冲，什么时候落盘说不准；stderr 不缓冲。两行的原文由 C++ 单测与契约测试一起钉住。
- **退出方式**：`std::_Exit`，退出码 86，不跑析构、不刷日志缓冲，就是要像崩溃。不用 `abort()`：Windows Debug 构建的 `abort()` 会弹断言框等人点，进程不退（与 `config.cpp` 的 `RejectStartup` 同一理由）。
- **退出前不刷 Kafka**：开局公告送没送到不确定，与真实崩溃一样。
- **代价**：「建房中」两格各多等一次旧注册过期（本机 180 秒），六格从 20~35 分钟变成 26~43 分钟。

判定（每格）：

- 开战成功的局要么正常打完、要么被提前作废，否则就是冻到权威截止（事故那一局的症状）；
- 机器人最后正常打完一局，这一局在 match 日志里有开战记录、没有被作废；请求建房后时，持有的那一局必须被提前作废；
- 建房中：故障点那一局（fired 行里的局号）必须被提前作废，并且 match 里没有它开战成功的记录（应答没发出去，match 不能当它开战成功）；故障点没触发（没有 fired 行）这一格就失败；
- 落在建房中、建房后：作废之前有同一实例的 `confirmed gone`；作废不晚于就绪后 75 秒（落在建房中且 match 也重启时再加 120 秒）；作废后 60 秒内开出新局；
- 落在建房前：就绪后 60 秒内开出一局；
- match 出现 `answered after it was confirmed gone`（两次观察都错、撤回了确认）即失败；另对 match、战斗服做通用判红。

**作废期限为什么是就绪后 75 秒，而不是上面写的「约 40 秒」**：设计文档第 7 节的 30~40 秒是从「原地址上已经有新实例应答、第一次观察就看到 E1」算的。本机用 `start_game.ps1` 补起要几十秒，这段时间原地址拒连、旧注册还在册，每次观察都判不了，取证节拍已从 5 秒翻倍退避到 30 秒；新实例就绪后的第一次观察最多再晚 30 秒，加复核 30 秒、到点没问到的重试 5 秒和事务，按就绪起算的上界约 70 秒。这是口径，不是缺陷，不改代码；结果行打印实测的 `abort_after_ready_s`。match 也重启且落在建房中时，新进程要等旧进程持着的工作租约（120 秒）到期才恢复这一局，所以期限再加 120 秒。[battle-instance-loss-early-abort.md](battle-instance-loss-early-abort.md) 第 7 节末尾已补这段口径。

否决的做法（建房中的卡点；最后五行是第二轮定故障点时比较过的）：

| 做法 | 原因 |
|---|---|
| 排队第一次被受理就杀、事后按 match 日志归类落点（第一轮的做法） | 落点碰运气，请求建房中却落在别处时这一格白跑；第二轮换成故障点 |
| 排队后固定延时再杀 | 成局时刻取决于 match 的成局节拍与负载，落点照样随机，还给人「卡准了」的错觉 |
| 挂起战斗服进程（不杀） | 挂起的进程还占着端口、连接不断，是「卡住」不是「崩溃」，取证的结论不同，也不是事故里发生的事 |
| 给 match 的落库加锁拖慢 | 要动共享的本机库，影响别的服务；窗口照样不确定 |
| 在 match 与战斗服之间架代理、按消息断开 | 要改战斗服的注册地址，脚本变成一套网络设施，维护成本远大于收益 |
| 桩战斗服、多人成局 | 桩测不到真进程崩溃；多人只会更难卡 |
| 战斗服里加「收到建房请求就崩溃」的故障点 | 第一轮认为是新功能、要负责人定，没做；第二轮负责人要求按最标准的做法定，已采用（上面「战斗服故障点」） |
| 运行期开关接口（管理 RPC / HTTP，在线打开故障点，省掉换进程） | 战斗服有对客户端开放的直连端口，运行期开关要鉴权，还要保证生产关得死；代码和风险都比「启动时读一次、只认 dev / test」多。MongoDB 要求启动时先开 `enableTestCommands` 也是这个道理 |
| 只编进测试构建（宏开关，RocksDB `TEST_SYNC_POINT` 的做法） | 要多一套构建配置，演练的就不是平时跑的那个二进制；`AGENTS.md` §11 也要求非必要不写宏。运行模式判定已经挡住生产 |
| 故障点退出前先把 Kafka producer 里的消息送完 | 真实崩溃不会替你送完。事故 A2 里开局公告送没送到正是不确定的，match 两种情况都得能处理；送完了只演练了较友好的那一种 |
| 用 `etcdctl` 删掉被换下的战斗服的注册，省掉等它过期（每格约 3 分钟） | 撤销租约、删键是生产里没有的收尾动作，没人替崩溃的进程收尾，与场景 1「不主动撤销租约」同一理由；脚本还得写死注册键的布局与租约，和注册实现绑死。多等的 3 分钟换来现场和真实崩溃一致 |

**场景 3：网关崩溃后在孤儿会话清理的那一刻重登（§6.2）**

做法：hold 腿进场 → 强杀网关，hold 腿不发下线直接退出 → **立刻**补起网关 → 等 player_locator 出现这名玩家的 `GateSweeper: orphaned ONLINE session -> DISCONNECTING` → enter-once 腿登录待命（不发 `EnterGame`）→ 盯 player_locator 的清理日志，一出现 `LeaseMonitor: waiting for location holder to release player=<该玩家>` 就放行 `EnterGame` → 判定。

时点怎么卡：

- **不按「孤儿行出现后数 30 秒」**。租约到期之后，清理器按 slot 轮转（每秒一拍、16 秒轮完全部 slot），清理在到期后 0~16 秒才开始，数秒卡不准。改为盯清理器自己的日志：它第一次处理这条租约时先删会话键，再请 scene_manager 离场；场景服上的实体还在，于是记「等持有者释放」。这一刻会话已删、认领未结，正是重登会撞上「清理中」的窗口。脚本 100 毫秒读一次日志，机器人 20 毫秒看一次放行文件。
- 先看到 `lease expired`（没有「等持有者释放」这一步）也放行，判定给退出码 2：没碰到清理窗口。
- **网关立刻补起**：清扫器按实例认死网关，新旧网关同时在册不影响它；反过来，在册的网关一个都没有时，存活集闸门（`shared/liveview`）会一直压住、不判任何网关死。孤儿行最早在旧注册过期（≤180 秒）之后、再过清扫器至多两拍（每拍 60 秒）出现，脚本最多等 360 秒。
- 孤儿行出现后才让 enter-once 腿登录：离租约到期还有约 30 秒，登录一两秒就够。
- **待命期间连接靠机器人的心跳保活**（第二轮按代码核对，没有实跑）。待命最长约是孤儿行出现到租约到期的 30 秒，再加清理轮转的 0~16 秒。
  - 机器人验签成功就起心跳 goroutine（`robot/pkg/heartbeat.go` 的 `onVerified`），与收包循环无关；enter-once 腿等放行文件时照常发。
  - 网关这边（`cpp/nodes/gate/handler/rpc/client_heartbeat.h`）：空闲 30 秒断开，任何一帧都重新计时；验签后 60 秒内必须登录成功一次，按距验签的时长算，心跳不续。待命之前已经登录，这一条已经满足。
  - 登录之后到 `EnterGame` 之间没有找到别的超时。

判定：第一次进场成功、客户端没收到进入场景失败的提示；login 没有这名玩家的进场失败；login 有 `[enter-session] previous session cleanup is still pending, waiting before redoing the commit`，且之后有 `EnterGame complete`；没有这条等待日志则退出码 2。结果行另报 `cleanup_window_s`（「等持有者释放」到 `lease expired` 的间隔）和 `pending_rounds`（login 等了几轮）。

否决的做法：数 30 秒（上面说过，卡不准）；连发几次 `EnterGame`（总有一次能进，被拒的那一次就看不见了）。

**演练查出的两处问题**（已在 `main` 的工作区里改，未编译、未运行）

- **问题 B：只有网关崩溃时，「清理中」持续 30~46 秒，login 的 5 秒等待盖不住，重登仍收到 3023。** [位置释放绑定](location-release-binding.md) §19 的等待按事故实测的 1.1 秒定，那一次场景服也一起重启了，离场一次就成。只杀网关时场景服还活着、实体没人释放，租约到期清理的第一次离场回「等持有者释放」，认领保留到 30 秒超时、再等轮转（最多 16 秒）才重试。第一轮改为第一次就把重试提前到 2 秒后，并到点叫醒清理器（`hastenFirstHolderReleaseRetry`），之后按认领超时。这留下两处退化：
  - 持有节点几秒后才放实体时，又退回 30 秒节拍；
  - 一批认领处理得久（超过 10 秒的心跳间隔）时，心跳给整批续期，把提前排好的截止续回 30 秒。

  第二轮按最标准的做法定：重试间隔由知道情况的一方给，用 gRPC 富错误模型的 `google.rpc.RetryInfo`（AIP-193）。
  - **scene_manager**（`leave_release.go`）：回「等持有者释放」时附上 `RetryInfo`。
    - 这份 location 已等 t，就建议再等 t，钳在 2~30 秒（`holderReleaseRetryMin` / `holderReleaseRetryMax`）。从第一次算起就是指数退避（2、4、8、16 秒……），持有节点卡住时调用方不会每 2 秒问一轮。
    - 由它给、调用方不猜：等待计时用的是 Redis 服务端时钟（各副本同一个钟），只有它知道这份 location 已经等了多久。
    - 上限与 player_locator 认领清理任务的超时同长（30 秒）。更长没有意义：认领超时之后任务本来也会被重新领走。
    - 交接源宽限没走完时（`dead_holder_release.go`），提示「宽限还剩多久」，同样钳在上下限之间。
    - 别的 `FailedPrecondition` 不带提示，调用方按自己的默认节拍。这包括：持有实例在判死节点上在册、location 已变、标记仍在、写权行已变。
    - 读等待计时失败时按「刚开始等」，提示 2 秒，与计时的既有口径一致。
  - **player_locator**（`leasemonitor.go`）：
    - 读到提示，就把这条认领的截止续到提示之后，并到点叫醒本进程处理这个 slot（`scheduleHolderReleaseRetry`）。
    - 没有提示时，只有第一次处理（会话键还在）提前到 2 秒，之后按认领超时。这一条兼容不带提示的 scene_manager。
    - 提示来自另一个服务，在信任边界上钳住：读不出、不大于 0 按没给；超过认领超时按认领超时。
    - 登出入队（`markofflinelogic.go`）的首拍同样按提示。
    - 错误类型：`notifySceneManagerLeave` 把 `FailedPrecondition` 包成 `holderReleasePendingError`，带着提示的间隔，`errors.Is(err, errHolderReleasePending)` 照旧成立；经 `errors.Join` 之后用 `holderReleaseRetryAfter` 取间隔。原 gRPC 状态是用 `%v` 拼进文案的，不在错误链上，所以提示在这里当场读出。
  - **心跳只续还没处理完的认领**（`leaseClaimHeartbeat`）：
    - 处理完一条就从心跳交还（`release`），之后心跳不再碰它，排好的截止不会被这一批后面的处理续回 30 秒。
    - 续期那一轮在整个 Redis 调用期间持锁，交还会等在途的那一轮做完才返回；否则那一轮的写可能落在排好的截止之后。
    - 心跳按玩家号记要续的认领：同一批认领共用一个令牌（`claimExpiredLeases` 的 `batchToken`），不能按令牌做键。
  - **不加随机抖动**：每名玩家的等待各自从自己的第一次算起，彼此本来就错开；清理任务按 slot 分给各副本，也没有成批同时重试的源头。

  单测：
  - scene_manager `leave_release_retry_hint_test.go`：`TestHolderReleasePendingError_CarriesRetryDelayFromTheWait`、`TestHolderElsewhereWaiting_RetryDelayIsTheRestOfTheGrace`。
  - player_locator `holder_release_retry_test.go`：提示的读取与钳制、经 Join 取得到、租约清理三种情形的间隔、`processSlots` 端到端排截止与叫醒、登出入队按提示、交还之后心跳不再续。它替换第一轮的 `lease_expiry_first_retry_test.go`（已删）。

  设计见 [位置释放绑定](location-release-binding.md) §19.8。场景 3 结果行的 `cleanup_window_s` 约 2 秒说明生效，30 秒以上说明没有。
- **问题 A：战斗服崩溃后立刻重启，死实例的注册过期之前（本机最长 180 秒）可能一局都开不出来。** 选点在同机房负载相同时取节点号小的，重启出来的新进程拿到的是更大的号，死实例的注册会一再被选中；建房前的能力查询打到原地址，拒连或者应答的是新实例（实例号对不上），本局干净失败回队，但不熔断这个实例，下一拍又选中它。作废的局放出来的人同样排不进新局。第一轮改为能力查询失败也熔断该实例 30 秒（`gather.go` 里 `queryOutcomeCapability` 失败的分支调 `Placement.MarkUnavailable`，与「节点不接新房」同一处理）。留下的代价是熔断到期后死实例会再被选中、再坏一局，直到注册过期。

  第二轮按 Envoy 离群摘除的做法定：
  - **认定换了实例的，本副本不再选**（`Placement.MarkGone`）。
    - 判据：能力查询的回包是空包，而请求带了建房操作号，说明登记地址上应答的已经是另一个实例（`errBattleInstanceReplaced`）。
    - battle 的 `HandleQueryBattleCreation` 对带操作号的请求，只在实例号对不上时回空包（另一种空包是节点对象已析构，那时 gRPC 已经停了，回不了包）。节点的实例号是进程启动时生成一次的 UUID，match 的操作号每次都是新的 UUID，所以这不会是同一进程的空回显。
    - 一次观察就作数：认错的代价只是本副本少一台可选的节点，到它的注册过期、或本副本重启就恢复。作废对局才要两次观察复核（`global_deadline_evidence.go` 的 `classifyInstanceSighting`），因为认错的代价是把一局正在打的对局作废。
  - **别的失败（拒连、超时、回包对不上）递增熔断**：时长 = 30 秒 × 连续失败次数，封顶 300 秒（`battleplace.MaxCooldown`）。这与 Envoy 的「`base_ejection_time` × 连续摘除次数、封顶 `max_ejection_time`（默认 300 秒）」同一做法。
    - 熔断期内再报的失败算同一次：同一拍里几局同时撞上，不会把次数刷上去。
    - 建房成功（`Observe` 收到这个实例的读数）时清零。
    - 上次熔断结束满 300 秒之后再出事，次数从 1 重来。
    - 结果：死实例在前 3 分钟至多坏 3 局（0、30、90 秒各一局），封顶之后每 5 分钟至多一局。
  - 两张表不主动清理：条目只在出过事的实例上才有，与原来的熔断表一样；注册过期之后它不在候选里，条目只是不再被读。
  - 选点指标（`go/match/internal/metrics/pool.go`）多一个取值 `gone`：登记地址上应答的已是另一个实例，本副本不再选。`stress_summarize.ps1` 的 `bn_all` 对所有取值求和，自动带上它。
  - **考虑过、没做**：让取证循环（`global_instance_loss.go`，确认某实例已不在时）也通知选点 `MarkGone`。理由：
    - 取证只盯可疑的对局，没有对局的死实例它看不到，选点仍得靠自己；
    - K8s 上 Pod 删了注册就跟着删，本机的 180 秒窗口才需要这层，而递增熔断已经把它压到前 3 分钟至多 3 局；
    - 多一条跨模块回调会增加耦合，收益很小。

  单测：
  - `battleplace_test.go`：`TestCooldownGrowsWithConsecutiveFailuresUpToTheCap`、`TestFailuresWithinOneCooldownCountOnce`、`TestFailureCountStartsOverAfterSuccessOrAQuietCap`、`TestGoneInstanceIsNeverPickedAgain`、`TestCensusCountsEveryState`。
  - `capability_failure_cooldown_wiring_test.go`：`TestCapabilityQueryFailureTakesTheInstanceOutOfPlacement` 按源码结构核对接线，因为这条路径要连库、场景服和战斗服才跑得起来；`TestQueryOutcomeCapabilityTellsAReplacedInstanceApart` 起一个桩战斗服，核对原实例、别的实例、空操作号、局已在场四种回包。第一轮的 `TestCapabilityQueryFailureCoolsDownTheInstance` 改名为前者，文件沿用。

  场景 2 的「作废后、就绪后 60 秒内开出新局」是它的演练门禁；没有这处修复时是否必现，取决于死实例在本副本记下的负载，没有实跑过。

**交 Gemini 的实跑**（本机低核：`GOMAXPROCS=2`、`GOFLAGS=-p=2`、独立 `GOCACHE`）

0. 前置：`robot/vendor` 落后，robot 现在编不过（本节 A，`vendor/proto/mail/mail_admin.pb.go` 的 `undefined: base.AdminApproval`），先按 A 在 `robot/` 下 `go mod vendor`。机器人新代码引用的消息与枚举在 `go/proto`、`go/shared` 的源里都在，重新 vendor 不影响它。
1. robot（工作目录 `robot`）：`go vet ./...`；`go build ./...`；`go test ./config/ -count=1`（`TestEveryDispatchedModePassesWhitelist` 核对新模式两处都登记了）。
2. C++（第二轮）：按 [cpp-runtime-and-build.md](../rules/cpp-runtime-and-build.md) 的串行命令编 `battle` 与 `rpc_controller_test`（Debug|x64）。跑 `rpc_controller_test.exe --gtest_filter=BattleFaultPoint.*`，应有 `[       OK ]`：开关判定、契约原文、armed 行、`ExitProcessNow` 的退出码与 fired 行。演练用的 `battle.exe` 必须是这次编出来的，「建房中」两格靠它。
3. go/scene_manager：`go mod tidy` 之后 `git diff go.mod go.sum` 应为空（第二轮手工把 `google.golang.org/genproto/googleapis/rpc` 挪成了直接依赖，有差异就采用 tidy 的结果并回报）；`go vet ./...`；`go test ./internal/logic/ -count=1 -run "TestHolderReleasePendingError_|TestHolderElsewhereWaiting_|TestLeaveScene_OwnerDead|HolderReleasePending"`；再 `go test ./... -count=1`。
4. go/player_locator：同样先 `go mod tidy` 核对；`go vet ./...`；`go test ./internal/logic/ -count=1 -run "TestLeaseExpiry_|TestMarkOffline_|TestNotifySceneManagerLeave_|TestIsOnlyHolderReleasePending|TestHolderReleaseRetryHint_|TestProcessSlots_|TestLeaseClaimHeartbeat_|TestLeaseMonitor_|TestWakeLeaseMonitorAt_"`；再 `go test ./... -count=1`。
5. go/match：`go vet ./...`；`go test ./internal/battleplace/ -count=1`；`go test ./internal/logic/ -count=1 -run "TestCapabilityQueryFailureTakesTheInstanceOutOfPlacement|TestQueryOutcomeCapabilityTellsAReplacedInstanceApart|TestCreateOutcomeUnknownSuspectsBattleInstanceLoss|TestInstanceLoss|NoRoom"`；再 `go test ./... -count=1`。
6. `pwsh -NoProfile -File tools/scripts/tests/fault_drill_judgement.tests.ps1`（Claude 已在 Windows 上跑过，36 条全过）。推送之后看 CI「部署配置契约测试」`rest` 那一台，这个脚本第一次在 Linux 上跑。
7. 起服后依次跑三个演练（命令见上），不要并行。红了把结果行、`result.txt` 和现场目录交回 Claude。

**谁跑、何时跑、红了怎么办**

- Gemini 在 Windows 开发机上跑；CI 跑不了（要起整套服、杀进程）。契约测试例外：改到 `tools/scripts/**` 或它读的那几份源码时 CI 自动跑。
- 何时跑：改了登录、进场、会话与租约清理（login、player_locator、scene_manager）或匹配与战斗服生命周期（match、battle）的代码之后，以及发版前。第 9 节第 6 步带随机杀节点的压测复用这里杀进程、补起的做法。
- 红了：先看结果行的 `reasons=`，再看现场目录里机器人的输出和 `start_game.ps1` 的输出，保留首错日志。退出码 2 不是通过：这一次没碰到要验的路径，看 `path=` 或 `landed=` 判断是不是环境原因，换个账号或过一会儿重跑；连续几次都是 2，说明脚本的卡点或期望要改，交回 Claude。

**已知限制**（都没有运行证据）

- 三个脚本除语法解析外没有执行过，机器人 `fault-drill` 模式与战斗服故障点没有编译过；演练第一步就编机器人，编不过直接失败并打印编译输出；`battle.exe` 没编进故障点时「建房中」一格等不到 armed 行，失败并提示重编。
- 没有时刻的行（stderr 里各来源的输出、Go 日志里混进来的非 JSON 行）不按时间筛（理由见上文「读日志与判红」），所以时间窗之前就有的这类判红行也会算进来。这类行多是进程崩溃的原文，误判的机会很小，红了看原文决定。MySQL 1213（死锁）照 B 的口径算红，正常的死锁重试也会让演练判红，那时同样看原文。
- 跟着读日志按开头 64 字节认文件有没有被换过：新文件的开头恰好和旧文件一样、长度又不短于读到的位置时认不出，会漏读新文件开头那一段。启动器每次启动先把旧日志挪进归档，归档出现新一代时会从头重读，这种情形只在日志被别的工具原地截断重写时才可能出现。
- 账号固定，要求首次在指定的区建角；上一次失败留下的会话可能还没清完，立刻重跑时换一个账号。
- match 重启后，机器人缓存的地域探测结果如果被服务端认为失效，排队会一直被拒，到时限判失败，原因里带最后一次排队的结果。
- 只面向本机 `start_game.ps1` 起的那一套（`run/pids` 的记录、etcd 容器 `etcd`、docker 上下文 `desktop-linux`、网关 `127.0.0.1:8081`），不能对集群用。

**Java 版**：三个脚本、机器人模式和战斗服故障点只覆盖 C++ / Go 版。两处修复是服务端内部实现，客户端契约不变；Java 版的匹配与定位服务有没有同样的问题没有核对。已登记在 Java 仓 `PARITY.md`：第一轮在「2026-12-11 故障演练三个场景……」一条，第二轮另起「2026-12-11 故障演练第二轮……」一条。

## 8. 漏洞分析：今天落的检查挡不住什么

- `test_cpp_obj_freshness.py` 看修改时间，不看内容。看不到宏拼出来的 `#include` 和仓外的头文件（vcpkg、SDK）；升级第三方库之后仍要整体重编。头文件按路径后缀匹配，同名的都算，只会多报。
- 只读事务的源码扫描只认 `TxOptions{... ReadOnly: true}` 这种字面写法；别的写法由驱动层的拒绝在运行时兜底（12-11），但要那条代码路径真被测试或冒烟走到才会报。
- 接线测试核对的是「源码里有这次调用、顺序对」，不证明跑起来的行为；行为要靠第 7 节 C 的演练。
- 启动收尾的红字只对读输出的人和 AI 有用，不改退出码：可选服务被跳过时仍然退出 0，这是启动脚本既有的取舍（为一个聊天服务拒绝启动会让登录、匹配一起不可用）。要退出码的是第 7 节 B 的冒烟脚本。
- 短重连在租约末尾的窗口 12-11 已处理（[位置释放绑定](location-release-binding.md) §19.5）。`Reconnect` 结果未知（超时、断连）时「未知但已经提交」的既有缺口还在（[scene-enter-chain-residuals.md](scene-enter-chain-residuals.md) §2.8）。
- CI 跑不了真库和起服冒烟，第 2、3 档只能在本机由 Gemini 跑，仍然依赖流程里有这一步。
- 第 6 节的 Go 测试在 Gemini 跑之前都没有执行过。

## 9. 步骤分析与执行步骤

顺序有依赖：CI 不绿，后面每一层的结果都淹在旧的红里；冒烟脚本的日志判定和杀进程的做法是故障矩阵和压测的基础。

1. Gemini 验证今天这一批（命令见事故报告 §8.10）。
2. 第 7 节 A：修绿主分支 CI。
3. 流程规则（12-11 已写进 `AGENTS.md` 会话启动门禁第 6 步与 [ai-workflow.md](../rules/ai-workflow.md) §2，条文是 Claude 拟的，负责人可以改）：开工先看主分支 CI，红了先修；推送之后回来看这次提交的结果。查法：
   - `gh run list --branch main --limit 12 --json workflowName,conclusion,headSha,databaseId --jq '.[] | "\(.headSha[0:9]) \(.conclusion) \(.workflowName) #\(.databaseId)"'`
   - 红的那一条：`gh run view <编号> --log-failed`
4. 第 7 节 B：一键冒烟门禁。
5. 第 7 节 C：故障注入矩阵。
6. 发版前：带随机杀节点的压测与浸泡，用 4、5 的脚本，按压测纪律出对比表。

## 10. 没有采纳的做法

| 做法 | 原因 |
|---|---|
| ~~在围栏驱动里直接拒绝只读事务~~（12-11 改为采纳，见表下） | 12-10 的理由：源码扫描已经在 CI 里挡住这一类；驱动是安全关键代码，别的窗口当晚正在改同一个包，为一条重复的保险去动它不值 |
| 给「看 CI」写一个包装脚本 | 两条 `gh` 命令就够，不值得多维护一个脚本 |
| 启动脚本在可选服务被跳过时返回非 0 | 改变既有取舍，会让缺一个可选服务的日常启动整体判失败；判定放在专门的冒烟脚本里 |
| 提交钩子里编译所有 Go 模块 | 本机全核编译会把宿主机打挂，低核跑一遍全部模块又太慢；改过哪个模块跑哪个 |

12-11 修订：「在围栏驱动里直接拒绝只读事务」改为采纳，已写进第 6 节。重新看过之后，12-10 的三条理由都站不住：源码扫描只认字面写法，先建变量再赋值就漏；`database/sql/driver` 对 `ConnBeginTx` 的约定是支持不了只读事务就返回错误，交给数据库去报 1792 才是偏离约定；改动只是 `beginLocked` 里发语句之前的一个判断，`driver.go` 当时也没有别的窗口在改。
