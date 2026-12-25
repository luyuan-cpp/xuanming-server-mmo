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
| 1 | 提交前，起一次性容器（2026-12-24 加） | 改过存储、Redis、etcd、Kafka 读写的 Go 模块：`python tools/scripts/go_real_db_tests.py <模块>`（第 7 节 D） | Gemini；推送后 CI 全跑一遍 |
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
| 同上，这条读本身（12-11） | `go/match/internal/authority/ranked_test.go` 的 `TestRankedTiDBLoadProfileOnFencedWriterPool`：在带写者围栏的真库池上调 `LoadRankedProfile`，不带、带往季历史各一次。这个函数此前没有任何测试 | 未运行。没设 `MATCH_IT_TIDB` 时跳过；2026-12-24 起由 CI「Go 真库用例」和本机同一条命令跑（第 7 节 D） |
| A2：故障路径少接线 | `go/match/internal/logic/instance_loss_suspect_wiring_test.go` 与 `go/match/deadline_evidence_wiring_test.go`，按源码结构核对两处记可疑和启动顺序 | 未运行 |
| §6.2：清理窗口 | `go/login`、`go/player_locator` 共七条用例（[位置释放绑定](location-release-binding.md) §19.6） | 未运行 |
| 短重连在租约末尾的窗口（12-11） | `go/player_locator`、`go/login` 共十一条用例（同上 §19.6） | 未运行 |
| 服务端把配置表的中文塞进应答，英文客户端显示中文（12-11） | `tools/scripts/tests/test_cpp_no_table_text_to_client.py`：服务端 C++ 代码不许读配置表的展示文字列，CI「C++ 构建门禁」的 `test_cpp*` 自动跑。规则见 [localization-ui-text-system.md](localization-ui-text-system.md) 第九节 | 已在本机跑过，通过；拿改之前的代码跑，7 个文件报出 65 处 |
| 同一类，Go 服务一侧：拼一句中文或把配置表文字抄进应答（12-18） | `tools/scripts/tests/test_go_no_display_text_to_client.py`：Go 服务代码的中文字符串只许出现在命令行参数说明和指标 Help 里，其余要登记去处；不许读配置表的展示文字列。CI「玩家文字字段送检守卫」的第二个作业每次推送跑。规则见 [localization-ui-text-system.md](localization-ui-text-system.md) §8.9 | 已在本机跑过，通过；拿 12-09 的代码（`1313d539b`）跑，读表文字 14 处全部报出，下发中文的文件全部报出 |
| 客户端配置表的文字漏译（12-11） | `tools/data_table_exporter/tools/check_table_text_coverage.py`：客户端可见的中文格子都要在 `TableText.xlsx` 里有译文，且中文基准没过期。CI「导表器单元测试」单独一步跑真实数据 | 已在本机跑过，通过；补译之前的数据报 411 处 |
| 写坏的配置表推上 main（12-13） | `tools/scripts/check_commit_completeness.py` 规则 D：每个 `.xlsx` 都要打得开、校验和对得上、里面有 `xl/workbook.xml`。CI「提交完整性守卫」每次推送跑，提交前钩子在改到 `.xlsx` 时也跑。来由：补丁脚本直接往原表上写，写到一半被打断，`UiText_WorldAndCore.xlsx` 只剩 22 字节，随 `3ede93711` 推上了 main，没有一条检查红。写表的做法改成先写临时文件再原子替换，规则在 `data/AGENTS.md` | 已在本机跑过：93 张表全好；只看暂存区时报出这一张坏表。单测未运行 |
| 只在真机编译的客户端代码没有人编（12-13） | 客户端仓 `tools/client_compile_check.ps1` 加 `-Platform`（Android、WebGL、iOS），见第 7 节 A「客户端仓的 CI」 | 未运行，只做了语法解析 |
| 补丁脚本直接覆盖原表；几个窗口同时改同一张表，后存的抹掉先存的（12-18） | 改表脚本写回 xlsx 只走 `tools/scripts/xlsx_atomic_save.py` 的 `save_unless_changed`；`tools/scripts/tests/test_xlsx_atomic_save.py` 扫 `tools/` 下直接调 `.save(...)` 的脚本；`test_xlsx_patch_and_verify.py` 测十几个脚本共用的打补丁写回函数，扫描也查摘要取晚了（两项都是 12-19 补）。CI「改表脚本写回守卫」每次推送跑。见第 7 节 A「改表脚本的写回」 | 未运行；同一套扫描已在本机只读跑过，改完后 0 处 |
| 战斗引擎单测没有机器跑，表一改基线就悄悄过期（12-13） | CI「C++ 构建门禁」的 compile-nodes 在 Linux 上编 `turn_battle_engine_test` 并整体运行，读真实配置表；改到配置表、战斗代码或测试的每次推送和 PR 都跑。另外 `test_cpp_generated_cmakelists_in_sync.py` 查写了用例却没登记进工程的文件。设计见 [cpp-linux-unit-test-ci.md](cpp-linux-unit-test-ci.md) | 12-15 起在 CI 上实跑。头两次红：gcc 编译错误 1 处、过期用例 5 条，修好后 560 条全过 |
| Windows 上测得过、Linux 上读到已释放的内存（12-13） | `tools/scripts/tests/test_cpp_dangling_temporaries.py`：range-for 不许遍历按值返回的对象的成员，指针和引用不许指进按值返回的消息；CI「C++ 构建门禁」的 `test_cpp*` 自动跑 | 已在本机和 CI 上跑过，通过；拿改之前的代码跑，报出 26 处 |
| 战斗引擎两种成功码并存，新用例按错了成功码（12-15）；战斗之外的场景技能可写闸、gate 换角闸也用 0 表示成功 / 放行（12-21）；跨服旅行的 0 写成具名常量，扫描看不见（12-22） | `tools/scripts/tests/test_cpp_tip_success_code.py`（12-21 由 `test_cpp_battle_tip_success_code.py` 更名，从只扫战斗扩到 `cpp/libs`、`cpp/nodes` 全部；12-22 加查调用方与应答收尾）：① 返回 tip 码的函数和 lambda，return 不许是 0，只转发别人结果的函数也算；② 调用方（连同 `cpp/tests` 的用例）不许拿它们的结果与 0 比较或当布尔用；③ 不许按「形参 != 0」决定写不写应答的 `error_message`；④ 不许把配置表的 tip 格子原样返回（没填就是 0，客户端读成成功）。值为 0 的 `k*_errorOK` 和具名整数常量同样算 0。0 确实不是成功码的按条数登记 `ALLOWED`（现有 `StopTipOf`、`ValidateActorAction` 各一条）；CI「C++ 构建门禁」的 `test_cpp*` 自动跑。约定、方案比较与边界见 `docs/design/tip-code-axis.md` §2.14 | 已在本机跑过，通过，对现状零误报；把改过的文件换回 HEAD `fe2e71d89` 的内容再跑，报出回 0 的 13 处、按 0 判的收尾 4 处，手工改过的 90 处用例断言一处不漏 |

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
4. （12-11 第二轮已办，剩一步要负责人做）提交完整性守卫已挂进 `.githooks/pre-commit`（`--staged`，见「A 的第二轮」第 5 条）。钩子要每个检出启用一次：`git config core.hooksPath .githooks`。本窗口不改 git 配置，这一步由负责人执行。（本机（这份检出）12-18 已启用，负责人确认后执行；启用前按钩子的调用方式把四个检查各跑过一遍都通过，又用一份临时暂存区放进一个没排版的 Go 文件演练过，钩子拒绝提交（退出码 1）。）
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
2. 每个检出执行一次 `git config core.hooksPath .githooks`。（12-13 查过，本机还没设。12-18 已启用，负责人确认后执行；启用前按钩子的调用方式把四个检查各跑过一遍都通过，又用一份临时暂存区放进一个没排版的 Go 文件演练过，钩子拒绝提交（退出码 1）。）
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
| 宠物动作校验 | 红 | `catalog.json` 里 `07-cangzhanglin` 在 `4b4a5fa20` 丢过一次，`c11a58f70` 补回来时放到了 `15-landuoxian` 前面，和生成器的输出顺序相反 | **已改**：顺序改回去，内容没变。本机 `python tools/import_pet_actions.py --verify` 通过；负责人 12-15 在 `f3cfd44bf` 里做了同样的改动 |
| 地图、节庆地图（8 个作业） | 红 | 作业要跑的 `import_current_maps.py`、`import_completed_map_tiles.py`（11-24）和 `import_festival_maps.py`（12-01）随退役地图删掉了，作业没跟着删 | **12-15 已删**（`f3cfd44bf`，负责人提交） |
| PowerShell 静态检查 | 红 | 退出码等于警告条数。104 条里 71 条是不许用 `Write-Host`，其余 33 条看过，也是写法提醒，没有会让脚本出错的 | **12-15 已改**（`f3cfd44bf`）：仓库根加 `PSScriptAnalyzerSettings.psd1` 排除写法提醒，并修了没用的变量、覆盖自动变量 `$args` 和空 `catch` |
| Unity 测试与三端出包 | **绿，其实什么都没做** | 测试和出包两步每次都被跳过，作业照样显示成功。三端各花 12 到 16 分钟，只做了检出 | **12-18 已删**（负责人定；本窗口改的 `ci.yml`，未提交），见表下「Unity 作业」 |

后三行要改工作流文件，等于减少或放宽检查，12-13 本窗口没有改，等负责人定。12-15 负责人提交了前两处，此后两个工作流都绿。Unity 这一行 12-18 负责人定删掉。

**Unity 作业（12-18 查清）**：配了授权也真跑不起来。

- 工程是 Unity `7000.0.0a22`（7 的预览版），GameCI 的出包镜像只到 Unity 6：Docker Hub `unityci/editor` 有 `6000.6.0f1` 的 114 个标签，`7000` 开头的一个也没有。工作流写死的 `6000.6.0f1` 要打开的是更新版本存下的工程，结果不可信。
- 密钥写在步骤级，判断条件读的是同一步的 `env`。GitHub 文档说密钥不能直接写在 `if` 里，建议设成作业级环境变量再判断；现在这样写，配了密钥也可能照样跳过。
- 仓库配没配密钥，本机 `gh` 没有权限查（HTTP 403）。12-13 写的「没配」应为「看不到」，表里已改。
- **12-18 已删**（负责人定）：`ci.yml` 只剩 PowerShell 静态检查，删掉的位置留了注释，写明原因和加回来的条件；原写法用 `git show f3cfd44bf:.github/workflows/ci.yml` 取回。客户端仓的 `main` 没有分支保护，也没有必需的检查项，删了不会卡住推送。
- 加回来的条件：`unityci/editor` 有了与 `ProjectSettings/ProjectVersion.txt` 同版本的镜像，或者工程换回 Unity 6。加回来时改两处：三项密钥设成作业级 `env`，再在步骤的 `if` 里判断（GitHub 文档的做法）；没配密钥要显示跳过而不是成功，做法是先用一个小作业判断有没有密钥、把结果作为输出，Unity 作业 `needs` 它，按输出决定跑不跑。
- 在那之前：真机代码靠 Gemini 在本机跑 `-Platform` 编译检查，发版前在本机用 Unity 7 真出包。不给公开仓库挂自托管运行机：别人提的合并请求也能在那台机器上跑代码。

**假绿的后果**：三端出包显示成功，会让人以为安卓和 WebGL 能编过。`#if UNITY_ANDROID && !UNITY_EDITOR` 这类只在真机编译的代码（支付、登录、语音、广告的平台桥等，`Assets/Scripts` 下 27 个文件）其实查不到编译记录：离线编译检查用编辑器的宏，整段跳过；CI 的出包又没有真跑。12-09 聚宝斋文字本地化改到的 `AndroidPayBridges.cs`、`MinigamePayBridges.cs` 就在里面。

**补上的检查**：`tools/client_compile_check.ps1 -Platform Android`（或 `WebGL`、`iOS`），不用开 Unity，也不用许可证。

- 做法：去掉编辑器和桌面端的宏，换成 `UNITY_<平台>`，再去掉 `UnityEditor` 的引用。不带参数时和以前一样。
- 抓得到：拼写、签名对不上、缺 `using`、真机代码里误用 `UnityEditor`。抓不到：平台专有 DLL 的差异（其余引用仍是编辑器那一套）、代码裁剪、安卓侧的 Java 代码，这几样要真出包。
- 单测：`tools/tests/test_client_compile_check.ps1` 的 `platform-switch-compiles-device-only-code`。同一段写坏的安卓代码，默认不报，安卓报错，WebGL 不报。
- 谁跑、何时跑：Gemini；改到平台宏里的代码时，三个平台各跑一次（客户端 `AGENTS.md` 门禁第 3 步）。红了改代码，不改脚本里的宏去迁就。

#### 改表脚本的写回（2026-12-18）

**问题**：12-13 加规则 D 时，只在 `data/AGENTS.md` 写了「不要直接 `wb.save(原表)`」，没改旧脚本，也没加检查。12-18 盘点：`tools/` 下 38 个脚本还有 60 处直接覆盖原表；另有 4 个脚本各写了一份「先写临时文件再替换」，写法各不相同。当天另一个窗口新写的 `craft_proxy_fee_changed_tip_xlsx_patch.py` 照抄了旧写法。只写规定拦不住。

**两个风险**：

- 写到一半被打断（断电、F: 盘掉线、进程被杀），表只剩空壳。规则 D 能在提交前发现，但工作区里没提交的改动已经丢了。
- 几个窗口同时改同一张表，各自读表、各自整表写回，后存的悄悄抹掉先存的。

**做法**：

- 写回只走一个函数：`tools/scripts/xlsx_atomic_save.py` 的 `save_unless_changed(wb, 路径, loaded_digest)`。`loaded_digest` 是读表之前的 `file_digest(路径)`；要新建的表还不存在，取到的是 `None`。
- 先写同目录的临时文件并落盘，再比对原表的摘要，对得上才一步替换（`os.replace`）；对不上就什么都不写、退出，重跑即可。
- 临时文件每次另起名字（`tempfile.mkstemp`）。原先几份写法都用固定的 `<表名>.tmp`：两个进程同时写同一张表时，一个会把另一个写到一半的临时文件换上去，表照样写坏。
- 替换前沿用原表的权限：`mkstemp` 建的文件只有本人可读写，Linux 上直接换上去，别的账号就读不了这张表。
- 新建的表也走这个函数：读表前文件不存在，写回时要求仍不存在。别人抢先建了，就不覆盖。
- `equip_xlsx_patch.py` 的 `apply_patches_and_verify` 被 12 个脚本导入，共 31 处调用。它和别的脚本一样：调用方在读表之前取摘要，按名字传 `loaded_digest`（必传，漏了当场报错，不会悄悄不核对）。12-18 起初为了不改这 12 个脚本，改成写回前按内容比对，12-19 查出这样做会让插行的脚本永远写不进去，改回取摘要，见下面「12-19 复查」。

**检查**：`tools/scripts/tests/test_xlsx_atomic_save.py`，CI「改表脚本写回守卫」（`.github/workflows/xlsx-atomic-save.yml`）在每次推送和每个合并请求时跑。

- 扫 `tools/` 下（不含 `archived/` 和各级 `tests/`）导入了 openpyxl 的脚本，出现 `.save(...)` 就报红。规则只有一条：除了共用函数，谁都不许自己存。这样就不用去判断某处 `.save` 算不算原子写。
- 摘要取晚了也报红（12-19 加）：同一个函数里先读了这张表才把它的摘要存进变量，或者写回时当场取摘要（`file_digest` 直接当 `save_unless_changed` / `apply_patches_and_verify` 的参数）。两种都会漏掉读表之后别人做的改动，而且平时不会出错，只有真撞上并发才漏，所以靠扫描而不是靠跑。按路径的源码写法配对；用表达式比 `file_digest(...)` 的结果（写回前再核一遍）不算取晚。
- 例外只有一个：`tools/navmesh_baker/prepare_yuexi_bay.py`，它只改自己在输出目录里复制的那份 `BaseScene.xlsx`，从不写 `data/`。登记时写了理由；文件删了或不再存表，测试会要求把登记删掉。
- 共用函数本身有四条用例：正常替换且不留临时文件、读后被改就不写、新建时被别人抢先就不写、写到一半出错时原表不动。Linux 上另有一条查权限。
- 共用的打补丁函数 `apply_patches_and_verify` 有三条用例（`test_xlsx_patch_and_verify.py`，12-19 补）：往空行追加、先插行再写、读表之后被别人改过就不写。它要 openpyxl 和 PyYAML，CI 先装导表器的依赖再跑；缺了直接报错，不跳过。
- 不进提交前钩子：钩子只看暂存区，这个扫描读的是工作区，会被别的窗口还没暂存的脚本拦住。和日志英文守卫一样，只在 CI 跑。

**改了哪些**：

- 58 处改走共用函数。其中 27 个写法规整的脚本是机械替换：在读表前插一行取摘要，`wb.save(路径)` 换成 `save_unless_changed`。另外 14 个按各自写法手改：自带摘要比对的、包了一层保存函数的、把工作簿传进别的函数再存的。
- 4 份各写的原子写换成共用函数：`equip`、`skill_player_description`、`tip_missing_text`、`trade_status_text`。共用函数就是从 `trade_status_text` 拆出来的，从它导入的两个脚本跟着改了导入。其中 `skill_player_description` 那份没有落盘，也不比对原表。
- `tools/data_table_exporter/migrate_xlsx.py` 挪进 `tools/archived/`。这是旧表头迁移，早就跑完了，所以不再改它。
- 机械替换之前，先查了三种会改错的写法，27 个文件里都没有：
  - 存盘在循环里，而摘要只取一次：第二次存盘必然判成被改过。
  - 读表和存盘之间，路径变量被重新赋值。
  - 函数里已经有同名变量。

**12-19 复查**：

- **查出的问题**：`apply_patches_and_verify` 判断表有没有被别人改过，原来是拿调用方传的 `before` 去比磁盘上的表。`before` 本来是读回核对的底。三个脚本要往一组 tip 码的组尾追加，而后面还有别的组，就先在内存里插行，`before` 传的是插行后的预期：`activity_vitality`、`equip` 的 `forge-tip-codes`、`rename_content_safety`。这时拿 `before` 去比磁盘上的原表，必然对不上，于是报「被别的进程改过」，什么都不写，重跑也一样。
- **来由**：按内容比对是 12-18 另一个窗口加进 `equip_xlsx_patch.py` 的，当时还没有共用函数。我改成走共用函数时原样保留，没有逐个查调用方。这个函数此前没有用例，也没人跑过。
- **修法**：改回最标准的做法，和其余 58 处一致：调用方在读表之前取摘要，按名字传 `loaded_digest`，写回由 `save_unless_changed` 比摘要。31 处调用由脚本机械改完；改之前逐个核对过，插摘要的位置正是产出那个工作簿的那次读表。按内容比对的那段删掉了。
- **为什么不只给三个插行的调用方另传一个「读表时的原矩阵」**：那样能修好这一个错，但按内容比对还有一个缺口：别人只改了格式（列宽、底色、批注），单元格的值没变，比对看不出来，这次写回会把别人的改动盖掉。比摘要没有这个缺口，插行也不再是特例。
- **回归用例**：`test_xlsx_patch_and_verify.py`。插行那条，拿按内容比对的旧写法跑必红。
- **同时复查了全部取摘要的地方**：用只读脚本查了 `tools/` 下 46 个取摘要的文件，没发现问题：
  - 每个函数里，摘要都在读同一张表之前取。
  - 交给两次写回的摘要只有 3 份（`appearance_switch` 两处、`spirit_shop` 一处），逐个看过：第一次写回之后紧接着 `return`，两次不会在同一次运行里都发生。

**没采用的做法**：

- 只管新脚本、旧脚本不改：当天新写的脚本就照抄了旧写法。旧脚本也会被重跑，比如 `tip_missing_text_xlsx_patch.py` 当天就追加了新条目。
- 扫描时把「先写临时文件再 `os.replace`」的写法也算合格：已有的 4 份互不相同，有的不落盘，有的不比对，都用固定的临时文件名。只认一个函数，最不容易写错。

**挡不住的**：

- 不用 openpyxl 写表的脚本（`pandas.to_excel`、`xlsxwriter`）。今天没有，扫描也不查。
- `tools/` 以外的 Python。今天没有写表的，扫描也不查。
- 摘要取晚了，而读表和取摘要不在同一个函数里（比如一个函数读表后把工作簿返回给调用方，调用方再取摘要）：扫描按函数配对，配不上，只能读代码。今天没有这种写法。

**谁跑、何时跑**：

- Gemini 先 `pip install -r tools/data_table_exporter/requirements.txt`，再跑 `python -m unittest discover -s tools/scripts/tests -p "test_xlsx_*.py" -v`，此后由 CI 每次推送跑。
- 这批改动没有实跑过任何一个补丁脚本。下次要重跑哪个，先带 `--dry-run` 跑一遍。

#### 导表器作业连红的根因（2026-12-19）

**问题**：负责人要 main 的 CI 全绿。12-19 查各工作流在 main 上的最近一次，只有「导表器单元测试」是红的。它红在 `711ac04d0`（12-17 删 7000 号地图）的「校验配置表索引未腐坏」那一步。这个作业 12-01 以来只绿过两次（`7a42bd5f6`、`7ffed09c2`）。12-16 到 12-17 连红 7 次，每次都是同样两步：配置表索引过期、客户端可见的表文字缺译文。

**为什么一直红**：

- 两条检查都只在 CI 上跑，导表时不跑。
  - `data/AGENTS.md` 里的索引由表和权威 schema 推出来，却要人记得改完表另跑 `gen_schema_index.py`。`711ac04d0` 导了表，`generated/tables` 也提交了，就是没跑这一步。
  - 译文同理，要人记得跑 `check_table_text_coverage.py`。
- main 上直接推送，CI 红了也拦不住提交。只能等下一个按启动门禁第 6 步看 CI 的会话发现，于是红挂了两天。
- 触发面漏了输入：这个作业只在 xlsx 变化时跑。`data/schema/*.proto` 或 `data/AGENTS.md` 变了不跑，所以只改 schema 的提交，索引过期也查不出来。

**做法**：

| 改了什么 | 文件 | 为什么 |
|---|---|---|
| 导表收尾时重写索引块 | `core/generators/schema_index_gen.py`、`core/orchestrator.py`、`exporter_config.yaml` 新增 `output.schema_index_file` | 生成物应由生成它的流程产出，靠人记得的那一步迟早会漏。生成逻辑原样从 `tools/gen_schema_index.py` 搬进来，工具只剩命令行。重写索引时自己重读表，不用流水线里的 `TableSchema`：生成器要是改过它，导表写出的和 CI 查的就会永远对不上 |
| 导表在任何产物落盘前查译文覆盖，缺一格整批不产出 | `core/table_text_coverage.py`、`core/orchestrator.py` | 规则原样从 `tools/check_table_text_coverage.py` 搬来，放在外键、主键、本地化校验那一处，口径相同。改表的窗口当场就知道缺哪一格，不用等 CI |
| 触发面补上 `data/schema/**` 和 `data/AGENTS.md` | `.github/workflows/exporter-tests.yml`（push 与 PR 两处） | 这两样都是这个作业的输入 |
| `--check` 的报错从 corrupted 改成 out of date，并写明怎么修 | `tools/gen_schema_index.py` | 原来的措辞让人以为文件被改坏了 |
| 改表说明去掉「另跑 `gen_schema_index.py`」 | `data/AGENTS.md`：加一张表第 3 步、ANTI-PATTERNS、COMMANDS | |

`schema_index_file` 做成配置项，是因为沙盒导表（`tools/sandbox_export.py`）读的是真实的 `data/`，又承诺对仓库只读。沙盒重建 `output` 时只带固定的几项，不带这一项，所以不会写索引。测试夹具的配置里也没有这一项。新增 `tools/data_table_exporter/tests/test_schema_index_gen.py` 钉住三件事：只改两个标记之间的内容、标记缺了就报错、没配目标就一个字节都不写。

**顺手修的**：

- **提交前钩子没有可执行位**（ci-11-go-5 窗口报的）：`.githooks/pre-commit` 入库时是 100644。
  - 原因：Windows 上 `core.fileMode=false`，磁盘上的可执行位进不了索引。换到 Linux 或 macOS 的检出，git 会跳过这个钩子，只打一行提示。
  - 已用 `git update-index --chmod=+x` 暂存，内容没变。
  - 提交完整性守卫加了规则 E：`.githooks/` 下的文件在索引里必须是 100755。CI 每次推送都查，附一条用例。
- **读了已销毁的临时对象**：`cpp/tests/turn_battle_engine_test/ranked_battle_test.cpp` 2175 行写的是 `for (const auto& actor : engine.BuildStateSnapshot().actors())`，循环里读的是已销毁临时对象的成员。
  - 这一行是别的窗口 12-18 的未提交改动，`test_cpp_dangling_temporaries.py` 在本机报了出来；原样推上去，CI 的「C++ 静态契约」会红。
  - 改成同一文件 1515 行的写法，先把快照存进变量。

**12-11 那一轮（`81189e208` 之前，已入库）**：当时 pytest 那一步一红，后面三处红就被盖住了，因为 GitHub Actions 某一步失败后，默认跳过后面所有步骤。

- 两个检查步骤还在用 `core.excel_reader.read_all_tables`。它只认旧的 5 行表头，从 09-03 起 84 张表都读不了。换成导表正式入口用的 `core.table_source.read_all_tables`。
- `cpp/generated/table/CMakeLists.txt` 等 7 份由 `tools/archived/vcxproj2cmake.py` 生成的文件落后于各自的 `.vcxproj`。用生成器自己的函数重新生成，并加了 `tools/scripts/tests/test_cpp_generated_cmakelists_in_sync.py` 守住：差一行就红，在 CI「C++ 静态契约」里跑。
- 索引块过期，重新生成。

这一轮还做了三件事：

- pytest 之后的 8 个检查步骤都加上 `if: !cancelled() && steps.deps.outcome == 'success'`，一步红不再盖住其他步。
- 导表器的读表函数只留一份：删掉 `excel_reader.read_all_tables` 和 `TableReadError`。读不开的 xlsx 由 `table_source` 报出文件名。
- 两条用例改走正式的读表路径。

**没采用的做法**：

- 把索引检查和译文检查放进提交前钩子。钩子只看暂存区，这两条检查读的却是工作区的 xlsx，两边不一致时会误判。要按暂存区查，就得把整份 `data/` 从暂存区导到临时目录再跑，又复杂又慢。改表后本来就要导表，挂在导表上更直接。
- 缺译文时导表只打警告、照常产出。警告埋在几百行日志里没人看，CI 照样红，等于没改。
- 别的工作流也加 `!cancelled()`。逐个看过：那些作业里被跳过的步骤都依赖前一步（编不过就不跑测试），跳过是对的。

**挡不住的**：

- 改了表却没导表就提交：索引、产物、译文全对不上，只有 CI 报。这和「改了 proto 不重新生成」是同一类，由这个作业里的产物漂移检查兜底。
- `--localization-only` 只导多语言、不读业务表，所以不查表文字的译文覆盖。只改 `TableText.xlsx` 的提交，由 CI 的译文检查兜底。

**谁跑、何时跑**：

- 本机已跑（只读；没编译，也没跑 pytest）：
  - 索引 `--check` 通过，译文覆盖检查通过（2242 格）。
  - 新的重写逻辑：用真实的表重写一份临时副本，结果和工具生成的逐字节相同；标记缺了会报错；没配目标时不写。
  - 提交完整性守卫 16 条用例通过（含规则 E），`--staged` 通过。
  - `test_cpp*` 79 项里只有本机 obj 过期那一项不过，它在 CI 上跳过。
  - 其余只读守卫全过。
- 工作区现在（12-19）提交上去还会红的：`robot/vendor` 有 8 份副本落后于 `go/proto` 与 `go/shared`，是别的窗口改协议留下的，要等它们改完再跑 `go mod vendor`。
- 交给 Gemini 的执行顺序：
  1. 等工作区里别的窗口收工。
  2. `.\dev.bat gen`。导表这次会顺带重写索引、查译文。
  3. 在 `robot/` 下跑 `go mod vendor`。
  4. 跑 `check_commit_completeness.py` 与 `check_go_format.py`。
  5. 导表器 pytest。
  6. 按「A 的落地」里的低核命令（`GOMAXPROCS=2`）编译并测试 Go 各模块与 robot。
     C++ 编 `turn_battle_engine_test`，跑 `RankedBattleTest.*`（本次改了其中一行）。
  7. 由负责人决定提交与推送；推送后看 CI。
- Java 版不涉及：导表器只在本仓，Java 版吃的是它的产物，产物内容没有变。

#### CI 从来不跑的测试（2026-12-24）

**问题**：日志文案改完英文后，回头核对「改过的测试 CI 到底跑没跑」，查出五类测试从来没有任何 workflow 真正跑过，而且没人知道：

| 哪一类 | 漏了多少 | 为什么漏 |
|---|---|---|
| Python 测试 | 63 个文件里的 23 个，最早的写于三月 | workflow 按文件名点名。新文件名对不上，就没人跑，也不报错 |
| `tools/`、`deploy/` 下的 Go 模块 | 7 个（生成器 protogen 只有两个包在跑） | 模块清单是自动发现的，但只扫 `go/` 和 `robot/` |
| 带构建标签的 Go 测试 | 373 条，45 个文件 | 要连真库，CI 不跑；可是连编译也没人看着 |
| 不带标签、没配连接串就跳过的 Go 测试 | 约 980 条，183 个文件 | CI 一个连接串都没配，它们全部跳过 |
| Java 模块 | 5 个，共 52 个测试文件 | CI 只点名了 `gateway_node` 和 `config_node` |

**绿了不等于跑过**。跳过的用例也算通过，`go test` 不带 `-v` 时连跳过了几条都不显示，从作业结果看不出来。`go/match` 的 1056 条用例里有 310 条是这样绿的。

**已经造成的后果**：两个运维工具整个模块编不过。

- `tools/data_consistency_check`（数据一致性检查）：11-13 的 `6914a1af8` 把 go-redis 升到 v9.17.3，`go.sum` 没跟着换。
- `tools/merge_zone`（合服）：11-27 的 `bcea63be6` 加了 etcd 客户端，`go.mod` 缺 10 行间接依赖。文档里写了「要先 `go mod tidy`」，但没有人做，也没有检查催着做。
- 这两个工具平时用不到。等合服停服了才发现编不过，就得在停机窗口里修依赖。

**做法**：

| 改了什么 | 文件 |
|---|---|
| 补齐两个模块的依赖清单 | `tools/data_consistency_check/go.sum`、`tools/merge_zone/go.mod` |
| 模块发现扩到 `tools/` 和 `deploy/`，以后在那里新建 `go.mod` 自动进门禁 | `.github/workflows/go-modules-ci.yml` |
| 每个模块多一步「带构建标签的测试编得过」：只编译，不运行，不连库。标签从文件里收，加新标签不用改 workflow | 同上 |
| 新 workflow「脚本单测（Python）」收了 18 个文件。`tools/scripts/tests` 下的 `*_test.py` 按通配收，新文件自动进来 | `.github/workflows/python-script-tests.yml` |
| 另外两个接进现成的作业：战斗房间读表守卫、真实配置表冒烟 | `.github/workflows/cpp-build-ci.yml`、`.github/workflows/exporter-tests.yml` |
| 守卫：每个 Python 测试文件都要有 workflow 跑到；确实跑不了的要登记，写明谁在什么时候跑 | `tools/scripts/tests/test_python_tests_run_in_ci.py` |

**几个决定**：

- **守卫看的是 workflow 真正执行的命令**，不是文件名出现没出现。只在注释或 `paths` 里提到，不算跑过。
- **新 workflow 用 Windows 机**。被测脚本是给本机 Docker Desktop 用的，文件锁、结束进程都走 Windows 分支，放到 Linux 上测的就是另一条分支。
- **新 workflow 不设路径过滤**。被测脚本读的东西分散在 `tools/`、`deploy/`、`java/`、`proto/`，列路径等于又一次点名，漏一个就不跑。
- **protogen 整个模块先放观察窗口**（照跑，不判红）：它的 44 个测试文件没在 Linux 上实测过。窗口里绿了，就删掉 `EXCLUDED` 里那一条。台账与生成物漂移那两个包照旧判红。

**没有编译、没有跑测试，凭什么接进去**（AGENTS §10.1 不让 Claude 跑）：

1. 用只读脚本逐个核对引用：包、函数、结构体字段还在不在，参数个数对不对，依赖清单里有没有对应的校验和。
2. 同一个脚本先跑 CI 天天编过的代码，当对照组。对照组里报出来的都是脚本的误报，修到每一条都能解释，才信它对目标代码的结论。
3. 查「本机有、干净检出没有」的输入：子模块、被忽略的文件、`build/` 里的状态、写死的盘符、环境变量。查出一处：Java 镜像构建的用例要读 protobuf 子模块里的 `descriptor.proto`，新 workflow 因此单独拉这个子模块。

类型不匹配这类错，静态核对看不出来。**推送后的第一次 CI 才是真正的验证。**

**谁看、红了怎么办**：推送的人看这次提交的结果；之后由每个会话按 AGENTS 启动门禁第 6 步看。

| 红在哪 | 多半是什么 | 怎么修 |
|---|---|---|
| 「Go 全模块门禁」里 `tools/…` 的 `go build` | 依赖清单又落后了 | 在那个模块下跑 `go mod tidy`，结果入库 |
| 「带构建标签的测试编得过」 | 源码改了签名，测试没跟上 | 改测试 |
| 「脚本单测（Python）」的用例 | 改了脚本没改用例，或反过来 | 看失败用例，把脚本或用例修到绿，不要把用例挪出去 |
| 守卫报某个文件没人跑 | 新写的测试没接进 CI | 在对应的 workflow 加一步；要先编译或要真环境的才登记 |

**还在外面的**：

- **Java 的 5 个模块**（`authority_jdbc`、`mall_game`、`gm_admin`、`server_startup`、`springboot_satoken_auth_starter`）：负责人定了 Java 先留 TODO。接的时候要先处理两处：`authority_jdbc` 的 `AuthorityHikariTiDbTest` 没配 `MMORPG_AUTHORITY_IT_JDBC_URL` 就直接报错，要改成跳过；`gm_admin` 有自己的 pom，要先跑 `java/gm_admin/prepare.py`。
- **要连真库的 Go 测试**：这一轮只保证带标签的编得过。让它们真正跑起来是单独一件事，同日已落地，见 D。
- **导航图的 3 个测试**：要先编出 `navmesh_baker.exe`，由 Gemini 在本机跑，已登记在守卫里。

### B. 一键冒烟门禁

一个脚本：起服（`start_game.ps1` 已有）、对每个走迁移通道的服务确认建表成功、依次跑全部机器人冒烟场景、扫各进程日志，输出退出码。判红条件至少包括：任何服务被跳过或退出；C++ 节点日志出现 `Check failed` 或崩溃；Go 服务日志出现 `panic`、MySQL 错误 1792 / 1364 / 1213；任一冒烟场景失败。补齐现有场景没覆盖的接口（论剑资料、锦标赛、残局、真实 PvE 打完结算）。

#### B 的落地（2026-12-11）

脚本、契约测试和一个新场景已写，契约测试 14 条在 Windows 上全过；**门禁本体、robot 编译与新场景未运行，待 Gemini 首次实跑**。第 5 节分档表第 2 档写的「日志零错误判定」落地为下面的按规则判红，原因见「否决的方案」第一条。（2026-12-22 起两样都要：先按规则判红，没有规则认领的错误级别的行也一律判红。契约测试现在 23 条。见「第六轮」第 6 条。）

同日第二轮补了锦标赛报名写路径、残局两个场景和单人 PvE 的收益断言，并修了补场景时查出的三处服务端问题，见本节末「第二轮补齐」。第三轮补了锦标赛报名期之后的整季流程（match 加开发期 GM「推进到下一阶段」，新场景 `tournament_season_smoke`），并修了补场景时查出的两处结算问题，见本节末「第三轮补齐」；下面的文件表、场景清单、盘点表和预期输出已按第三轮改过。同日又续补了淘汰赛 8 强对阵树的确定性冒烟 `tournament_bracket_smoke` 和整季冒烟里的 BO3 局间自动开局，并修了补的时候查出的四处问题，见本节末「第三轮补齐（续）」；文件表、场景清单、盘点表和预期输出也已按续补改过。12-19 第四轮复审锦标赛的开局路径，修了没打成的退回、并发配对、切阶段等对局落定、助威与预测的截止等二十三处问题，场景不变，见本节末「第四轮补齐」。

**文件**

| 文件 | 作用 |
|---|---|
| `tools/scripts/smoke_gate.ps1` | 门禁本体：起服 → 验活 → 跑场景 → 扫日志 → 汇总，退出码 0 = 全过 |
| `tools/scripts/lib/smoke_gate.ps1` | 场景清单、判红规则、白名单、日志扫描、进程清单（只定义函数） |
| `tools/scripts/tests/smoke_gate.tests.ps1` | 不起服的契约测试，2026-12-22 起 23 条（第一轮 14 条；2026-12-11 加的「日志原文：go-kafka-group-not-joined …」一条见 [Kafka 消费组 owner](kafka-bound-consumer-group.md) §16.8，之后各轮加的见各轮的说明）；CI 在 Linux 上也跑（「子进程」一条只在 Windows 跑） |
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

起服之前先核对程序（2026-12-22 加）：C++ 节点、Go 服务、Java 网关任何一样比源码旧或者缺着，就停下、退出 1，并指出哪份源码比程序新。不核对的话，改了代码忘了重编，跑二十多分钟得到的是上一版的结论。判据直接用 `build_and_start_game.ps1` 决定要不要重编的三个函数，不另写一套；门禁自己不编译，理由见「第六轮」第 6 条。

1. **起服**。子进程跑 `start_game.ps1`，用它的默认拓扑：1 / 2 / 3 三个区，每区 1 gate + 1 scene，全局 1 battle；Go 服务里 `db`、`scene_manager`、`player_locator`、`login` 每区一份，其余全局一份。退出码非 0、或 30 分钟没结束 → 红，不再往下跑。跨区场景要两个区，所以门禁不提供只起一个区的参数。
2. **服务被跳过**。起服输出里有 `Started WITHOUT: …` → 每个服务一条红；那一行在却解析不出服务名，按 `unknown` 判红。可选服务缺 exe 或建表失败时 `start_game.ps1` 仍退出 0 的取舍不动（第 8 节）。本节开头说的「对每个走迁移通道的服务确认建表成功」就落在这两步上：必需服务建表失败，`start_game.ps1` 自己退出 1；可选服务建表失败，进 `Started WITHOUT`。
3. **进程退出**。起服后读 `run/pids` 下三份记录，定下本次的进程清单。起服后、每个场景跑完各核对一次：PID 还在，而且可执行文件路径相符（网关按进程名 `java`）。有进程退出 → 红，并写明是在哪个场景期间退出的；之后的场景不再跑，记 `NOT_RUN`，同样红。
4. **场景**。先在 `robot/` 下 `go build -o robot.exe .`（限两路并行，和 `go_services.ps1` 的构建同一条限制），再按清单逐个跑，单个场景 10 分钟超时。只有退出码 0 且输出里没有「没验」的标记才算 `PASS`；`FAIL`、`TIMEOUT`、`SKIP`、`NOT_RUN` 都红。「没验」不只是 `*_SMOKE_SKIP`：某一步跳过、`mode=degraded`、`某项=skipped…` 也算（2026-12-22 加，`Get-SmokeGateUnverifiedStepLine`）——这些场景照样以 `*_OK` 收尾、退出码 0，帮会经济段就这样静悄悄地一整天什么都没验过。汇总里带各场景第一条 `*_FAIL` 行。
5. **日志**。只扫进程清单里各实例的 `run/logs/cpp_nodes/<实例>.{stdout,stderr}.log` 与 `run/logs/go_services/<实例>.{stdout,stderr}.log`，整份都看（进程自启动以来）。`run/logs` 顶层会留着别的拓扑的旧日志，`archive/` 下是更早几次启动的，都不算本次，所以按进程清单取文件而不是按目录扫。日志文件不在 → 红；文件在却读不了，扫描函数直接抛错（没法判断不能当成过了）。
   同时数各接口的慢请求（`rpc_slow`，一次 500 毫秒以上，由 `go/shared/serverbase/interceptor.go` 打）：全部日志里同一个接口达到 5 次就红（2026-12-22 加，`Get-SmokeGateRepeatedlySlowRpcs`）。`EnterScene` 不算，它签发新归属时要等 Redis 刷盘，约半秒是定下的代价。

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
| `go-mysql-other-error` | Go | `Error <四位数>`，上面三个号除外 | MySQL / TiDB 用别的错误码拒了一条语句，服务没有把它变成正常应答（2026-12-22 补） |
| `cpp-error-level` | C++ | muduo 日志行的级别列是 `ERROR` | 兜底：前面没有规则认领的 ERROR 行一律判红（2026-12-22 补，见「第六轮」第 6 条） |
| `go-error-level` | Go | `"level"` 是 `error` / `severe` / `fatal` / `alert` | 兜底，同上 |

一行命中几条规则时逐条判：某条规则的白名单只免掉那一条。两条兜底规则例外，前面有规则认领了这一行（判了红，或按白名单放行）就不再看它。兜底规则一条能命中好几种不相干的错误，汇总里按错误的种类分行列。

崩溃处理器安装时打的那行 `Fatal-signal crash-dump handler installed …` 不命中任何一条（契约测试里有这一条）。

**白名单**（写在 `lib/smoke_gate.ps1` 的 `Get-SmokeGateLogWhitelist`，每条绑定一条规则，只能放行那条规则命中的行；2026-12-22 起 14 条）

| 白名单 | 绑定的规则 | 匹配 | 为什么无害 |
|---|---|---|---|
| `otlp-collector-absent` | `go-dependency-refused` | 同一行里既有 `[otel] error:` 又有 `dial tcp 127.0.0.1:4317:` | 本机不起 OTLP Collector，每个 Go 服务的链路追踪导出器每隔几秒重试并打一行拒连；丢的只是追踪数据 |
| `otlp-export-timeout` | `go-error-level` | `[otel] error: traces export:` 开头 | 同一个原因，只是导出的期限先到了 |
| `legacy-gate-login` | `go-error-level` | `[DEPRECATION] ClientPlayerLogin.Login called via legacy cpp gate credential path` | 机器人走的是留给老客户端的登录入口，登录服故意提醒一句 |
| `content-guard-not-started` | `go-error-level` | 内容审查一个实例都没登记，或 `ContentGuard.Optional: true` 的提示 | 本机默认不起内容审查，配置允许。起着却报错、超时，照样判红 |
| `rpc-target-not-registered-yet` | `go-error-level` | go-zero 的 `bad resolver state`（2026-12-24 起是 `[grpcclient] … is unresolved, existing connections stay in use: no instance is registered in etcd`：服务发现换成了 `shared/grpcclient`；读不到 etcd、watch 断了是另外两种原因，照样判红） | 对端还没到 etcd 登记，登记后自动接上；一直不登记，调用它的那一行自己会报错 |
| `scene-node-not-registered-yet` | `go-error-level` | 建场景、离场放人时 `scene node <号> not found in etcd` | 重启后 Redis 里还是上次的分线和位置，场景节点还没登记；两处都会重试 |
| `local-development-secrets` | `go-error-level` | 占位密钥、`robot_` / `dev_` 账号的密码登录两种 `SECURITY WARNING` | 本机配置就是这样，提醒是给正式环境看的 |
| `previous-session-releasing` | `go-error-level` | 上一次会话还在收尾；离场在等场景放人，且已等的时长是个位数的秒 | 场景正在存盘，调用方会重试。等到 `waited=16s` 以上就不放行 |
| `leaving-role-no-longer-exists` | `go-error-level` | scene_manager 查 `LookupAccountRole` 得到 `NotFound` | 在清理一个已经不存在的角色的位置，这个应答它会处理（「第六轮」第 3 条）；清不掉时另有一行，照样判红 |
| `cpp-connect-failed` | `cpp-error-level` | muduo 的 `Connector::handleError state=1` | muduo 不写对端是谁：这里是没起的 OTLP Collector（4318），和起服时还没监听的节点。对端一直不起，验活和场景会红 |
| `cpp-rpc-port-of-previous-run` | `cpp-error-level` | RPC 端口仍被上一次启动的登记占着 | 每秒重试，等旧租约过期就拿到。一直拿不到就登记不上，起服失败 |
| `cpp-send-to-closed-client` | `cpp-error-level` | `connection reset (errno=108) TcpConnection::sendInLoop` | 机器人先关了连接，网关正往它发 |
| `cpp-channel-switch-cooldown` | `cpp-error-level` | `EnterScene` 回 24「换线冷却中」 | `channel_smoke` 故意在 10 秒冷却里换回去，要的就是这个拒绝 |
| `cpp-first-id-segment-request` | `cpp-error-level` | 取号段失败，且 `consecutive_failures=1` | 场景还没连上 data_service 就要号，0.5 秒后重试；第二次起照样判红 |

放行的行数会打在汇总的 `whitelisted noise lines` 里，不是悄悄丢掉。白名单放行不了别的规则：OTLP 那一行里要是夹了 `panic`，照样判红；同一个端口但不是 `[otel] error:` 打的行、或 `[otel] error:` 打的但拒连的是别的端口，也照样判红（契约测试各有一条）。加一条的规矩：写准那一行，准到能和同一处代码的真故障分开；写清为什么无害；契约测试里放两行样例，一行放行，一行相近但必须判红。（2026-12-22 修订：原写「C++ 一侧不需要白名单」，那时没有兜底规则；加了 `cpp-error-level` 之后有五条。）

**场景清单**（`lib/smoke_gate.ps1` 的 `Get-SmokeGateScenarioConfigs`，顺序即执行顺序）

跑 28 个：`attribute_smoke`、`pet_smoke`、`pet_acquisition_smoke`、`equip_smoke`、`equip_forge_smoke`、`craft_proxy_smoke`（第五轮新）、`channel_smoke`、`heartbeat_idle_smoke`、`ordering_smoke`、`ranked_tournament_read_smoke`（新）、`tactical_puzzle_smoke`（第二轮新）、`tournament_registration_smoke`（第二轮新）、`tournament_season_smoke`（第三轮新）、`tournament_bracket_smoke`（第三轮续补）、`battle_smoke`、`battle_smoke_cross_zone`、`battle_smoke_lobby`、`chat_smoke`、`friend_smoke`、`sync_smoke`、`mail_smoke`、`team_smoke`、`team_follow_smoke`、`team_backfill_smoke`、`trade_smoke`、`travel_smoke`、`rank_smoke`、`guild_smoke`。

两个场景有额外处理：

- `guild_smoke`：捐献和活动的个人次数按玩家、按游戏日记，解散帮会清不掉。固定账号同一游戏日第二次跑，活动段在 S1 以 `same-game-day-rerun` 失败；经济段更隐蔽，自己降成 `mode=degraded`、照样退出 0，捐献、升级、兑换一样都没验。门禁每次从 `robot/etc/guild_smoke.yaml` 派生一份只换了账号的配置，写在本次输出目录里：`activity_accounts`、`economy_leader`、`economy_member` 三项，换成 `robot_92<秒级时间戳><0–5>` 六个新账号（经济段的两个是 2026-12-22 加的）。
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

2026-12-22 把四处一直关着的可选检查打开了。它们要的条件默认起服早就满足，关着等于门禁里有、却从来没验过：`sync_smoke` 的跨区落地（`cross_zone`）、`battle_smoke_lobby` 的首回合等满 25 秒（`manual_hold_25s`）、`rank_smoke` 的限流（`rate_limit_check`）、`guild_smoke` 经济段的新账号（见上）。

新增一个 `robot/etc/*_smoke*.yaml` 却没放进这两张清单之一，门禁判红，契约测试也判红。CI 的触发路径里登记了 `robot/etc/*_smoke*.yaml`，所以加配置的那次推送就会红。

**接口覆盖盘点**（本节开头点名的四项）

| 接口 | 盘点结果 | 还缺什么 |
|---|---|---|
| 论剑资料 `GetRankedProfile` | 原来没有任何场景调它。**已补**：新场景 R2，带 `include_history`，断言业务码 0、有当前赛季、有服务器时间 | — |
| 锦标赛 | 第一轮补了两个只读接口：`GetTournamentOverview`（R3，库里没有赛季时会建出第一赛季，同时盖住赛季表的写入）、`ListTournamentStandings`（R4）。**第二轮补了报名写路径**（`tournament_registration_smoke`）：建队、邀请、接受、排阵、锁定报名，以及低等级建队、低等级接受邀请两条拒绝。补的时候查出服务端根本没校验参赛等级，已修（「第二轮补齐」第 1 条）。**第三轮补了报名期之后的整季流程**（`tournament_season_smoke`）：match 的开发期 GM 推进赛季阶段、两队海选（打满保底完赛场次）、淘汰赛决赛逐局打到决出胜负、结算名次、冠亚军与助威领奖（带附件的走邮件）、预测与神机问道榜结算；补的时候查出并修了两处结算问题（「第三轮补齐」第 2 条）。**续补了 8 强对阵树**（`tournament_bracket_smoke`）：轮空、八进四、半决赛败者进季军战、季军战、多轮同批到期裁决、名次与奖励档、助威与竞猜奖励、结算后的积分榜；整季冒烟的决赛第 2 局改由 match 在局间到点自动开局；补的时候修了四处问题（「第三轮补齐（续）」第 1～4 条） | 淘汰赛按真实时间逐轮到期、季军战真打、16 强对阵树，见「第三轮补齐（续）」第 11 条（续补后已改，原写的四强以上对阵树、超时判负、局间代开、预测奖励都已覆盖） |
| 残局（`ListTacticalPuzzles` 等 7 个） | **第二轮已补**（`tactical_puzzle_smoke`）：列表（我的创作、最新、热门三个页签）、详情、新建草稿、修改草稿（题面版本加 1）、删除；拒绝路径四条：非法题面、草稿不能开攻关战、草稿不能点赞、删除后查不到。补的时候查出新建草稿在 SQL 事务里发号，已修（「第二轮补齐」第 2 条）。先决条件是 robot 的 vendor 与 `go/proto` 同步（交 Gemini 的命令第一步） | 作者验题对局、发布、他人破局、点赞、标准解回放，原因见「第二轮补齐」第 5 条 |
| 真实 PvE 进战打完结算 | **已有覆盖**：`battle_smoke`（单人 PvE：排队 → 建局 → 直连 → 自动战斗 → 等终局推送）、`team_smoke`（S7 整队开战，自动战斗到终局）、`guild_smoke` 历练段（三人副本打完，断言帮贡、资金、物品到账）。事故 A1（建局时 battle 崩溃）会被 `battle_smoke` 失败、进程退出、`Check failed` 三处同时抓到。**第二轮在 `battle_smoke` 补了收益断言**：赢了必须有经验、总经验不小于本局所得、等级不倒退、有银两或带每周封顶标记；输了经验银两都是 0（「第二轮补齐」第 4 条） | 掉落物品与任务进度没有断言，原因见「第二轮补齐」第 5 条 |

**否决的方案**

- **日志里出现 error 级别就判红**。2026-12-10 一次健康的本机启动里，Go 服务有七类 error 级别的行：OTLP 拒连、`[kafka-bound] … waiting for the next generation failed … EOF`（每个消费组一百多次）、`ContentGuard.Optional: true` 的提示、`bad resolver state`、两条 `SECURITY WARNING`、`schemamigrate.Plan warning`、scene_manager 的重入屏障提示。C++ 的 `Connector::handleError` 不带对端地址，分不清连的是谁。这样的规则只能配一份很宽的忽略表，等于没有规则。等这些行降到该有的级别之后可以重新考虑（见下面的顺带发现）。**2026-12-22 改为采用。** 12-18 那次真跑里，下线清理死循环、撮合轮次超时、写库慢引出的开战失败、登录服监控端口没开起来，日志里都有错误级别的行，却没有一条规则认识它们，门禁报的是「0 行判红」。上面担心的「很宽的忽略表」没有出现：把那次 58 份日志里没人认领的行逐种查了一遍，该修的修、该降级的降级，真正无害的 13 种各写成一条准到那一行的白名单。见「第六轮」第 6 条。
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

第一条预期 `total=23 pass=23 fail=0`，退出码 0（2026-12-22 的条数，第一轮时是 14 条）。第三条预期退出码 0，输出末尾形如下面这样（耗时以首次实跑为准；进程数与日志份数是按默认三区拓扑推算的：7 个 C++ 节点、22 个 Go 实例、1 个网关）：

```
==================== Smoke gate summary ====================
Servers:   start_game.ps1 exit 0; skipped services: none
Processes: 30 tracked, 0 exited
Scenarios: 28 of 28 passed
  PASS    attribute_smoke                      12s
  ...
Excluded scenarios (never run by this gate):
  afk_pass_follow_smoke: needs at least 2 scene nodes in one zone ...
  ...
Logs:      58 files scanned, 0 red line(s); whitelisted noise lines: content-guard-not-started=<几十>, cpp-connect-failed=<几十>, legacy-gate-login=<十几>, otlp-collector-absent=<几百到几千>, ...
Details:   <仓库>\run\logs\smoke-gate\<时间戳>
SMOKE_GATE_OK
```

**首次实跑要盯的几处**（都是读配置与代码得出的，没有运行证据）

- 运行清单里哪些场景在默认起服下真能过，只核对过各配置头注释里的前置条件与本机配置（帮会的 `AssetOp` / `MatchRpc` / 历练结果消费、1 号图 16 条线、match 的排行榜发布密钥、组队跟随用的地图）。首次跑红了的场景要逐个分清：是服务端的问题，还是这个场景不该进默认清单。
- `rank_smoke.yaml` 的头注释自己写着「本轮仅适配源码，未运行冒烟或测试」。
- 固定账号的场景要求账号首次在指定的区建角。本机库里这些账号以前在别的区登过的话会失败，需要清库或换账号。
- 复用了早先启动的进程时，日志判红看的是那个进程的整份日志，早先留下的 `panic` 之类同样判红。要只看本轮，先停服再跑。
- 每跑一次门禁，本机库里多 37 个机器人账号（属性 1 个，帮会活动 4 个、帮会经济 2 个，宠物获取 1 个，代工 2 个，锦标赛报名 4 个、整季 7 个、对阵树 16 个）和 8 支已锁定报名的战队；锦标赛赛季号加 4（两个锦标赛场景都是开头推到一个新赛季，结尾再推到下一季的报名期），GM 推进使赛季日程整体后移，见「第三轮补齐」第 1 条。
- `tournament_registration_smoke` 原来只能在赛季的报名期跑，报名期过了判失败、要清库。第三轮起它不在报名期时先用 match 的 GM 指令推到下一个报名期（步骤名 `T1-roll`），推不动才判失败，失败信息里带 GM 的回包。等级改了要等落盘，它对等级不足的回包每 3 秒重发、最多 90 秒，正常几秒就过。
- `tournament_season_smoke` 要 match 是 dev 运行模式（`MATCH_RUN_MODE`，`start_game.ps1` 默认设好），并且 match 能发邮件（锦标赛奖励的附件只经邮件发）。它打 4~5 局真战斗，还要等一次 60 秒的 BO3 局间换阵，预计 5~8 分钟。`tournament_bracket_smoke` 前置相同，另要规则表开着季军战与竞猜，打 5 局海选，也是 5~8 分钟。门禁给这两个场景各 1200 秒（「第三轮补齐（续）」第 8 条，续补后已改：原写超过 8 分钟交回 Claude 单独给超时）。首次实跑记下它们的耗时（日志里每步有 `elapsed=`），超过 15 分钟交回 Claude 查慢在哪一步。
- 新场景没有编译过（Claude 不跑 `go build`）；门禁第 3 步会编 robot，编不过门禁直接红，并打印编译输出的前 20 行。
- 门禁本体（`smoke_gate.ps1` 的编排部分）除了语法解析没有执行过；库函数由契约测试覆盖。
- 推送之后看 CI「部署配置契约测试」里 `rest` 那一台：`smoke_gate.tests.ps1` 第一次在 Linux 上跑，预期 22 条通过、1 行 `[SKIP]`（2026-12-22 的条数）。红了把那条用例的输出交回 Claude；不要给它加 `ci-linux-skip`，判红规则那几条在 Linux 上本该能过。
- `cpp-player-store-save-retry` 红了：按玩家号和序号找同一玩家前后的 `[player_store]` 行，再对 go/db 日志里同一序号的 `SavePlayer`（读法见 [存盘规格](player-save-direct-commit.md) §5.2「go/db 换连接之后」）。分三种：`has not reached a definite result` 且前一行是 `will retry: <结果>` 的是可重试的拒绝，没有前一行的是发出去没回音；`still could not be sent` 是持续发不出去，先看 go/db 进程在不在、scene 日志里这条通道有没有回到 READY。三种都是存盘路径的真异常，交回 Claude。
- 跑门禁的那个 shell 里不要事先带着 `MAIL_PRODUCER_SECRET_ADMIN`：门禁从自己的环境起服，带着它各服务都会继承到（`lib/mail_admin_dev_token.ps1` 头注释：取过令牌的 shell 不要用来起栈）。门禁不替调用方清它。

**顺带发现，没有在这里修**

- `robot/vendor/proto` 落后于 `go/proto`：四十多个 `.pb.go` 不一致，最后一次同步是 2026-11-26。现有场景靠 proto3 的前向兼容照常工作，但 robot 用不了之后新增的消息（残局就是这样）。`mail` / `rank` 两个域有生成后自动同步的钩子，其余没有。归本节 A。
- `[kafka-bound] … waiting for the next generation failed … EOF` 在三个消费组上各出现一百多次。**2026-12-11 已查明并修**（另开的窗口，证据与原因写在 [Kafka 消费组 owner](kafka-bound-consumer-group.md) §16）：是缺陷，不是启动期的重试。data_service 两个审计组与 `guild-trial` 在本机从没入过组、一条也没消费；这些模块用的 kafka-go v0.4.47 只会发 JoinGroup v1，而本机 `kafka` 容器是 Kafka 4.0.0（不是 compose 钉的 4.3.1），4.0.0 不收 v1，直接断开连接。改动：13 个模块的 kafka-go 升到 v0.4.50，go/shared 加版本下限检查 `TestGoModulesRequireKafkaGoThatSendsJoinGroupV2`。日志级别当晚修订（原写「日志级别不变：修好之后健康启动里应为 0 行，出现就是真异常，按 error 判红正合适」；负责人定不等证据、先按最标准的做法）：按连续失败次数分级，连续第 1–7 次记 info，第 8 次起记 error 并写明 `STILL NOT IN THE GROUP`，上表加 `go-kafka-group-not-joined` 只认 error 档（同文 §16.8）。本机 kafka 停在 4.0.0 八天的根因是 `start_game.ps1` 一律 `--no-recreate`、compose 的改动到不了已有容器，同晚改成游戏进程都没在跑时让 compose 按定义重建不一致的容器（同文 §16.7）。**都没编译、没运行**，交 Gemini。
- scene 的 `[player_store] save of player … has not reached a definite result` 在健康启动里出现过两次。**2026-12-11 已查明并修**（另开的窗口，证据与时间线写在[存盘规格](player-save-direct-commit.md) §5.2「go/db 换连接之后」）：不是缺陷，与起服无关。go/db 的 gRPC 服务端按连接寿命（`MaxConnectionAge` 15 分钟，±10% 抖动）送 `GOAWAY debug='max_age'`，scene 的通道回到 IDLE、不主动重连；下一笔存盘只认 READY 的节点，这一次没发出去（未接纳：go/db 没有这一笔，不记未确认序号，没有要作废的），退避不到 0.5 秒后重试提交。两次各在一次换连接之后。改动：`ScheduleRetry` 把「没发出去」和「发出去没结论」分开数，没发出去的第一次记 WARN、连续第 13 次才记 ERROR，发出去没结论照旧第一次就记 ERROR；同时加了上表的 `cpp-player-store-save-retry`（这两行修之前会命中，修之后只剩真异常命中）。单测 `PlayerStoreClientTest.UnsentRetryWarnsFirstAndErrorsOnlyWhenItPersists`；契约测试「各判一条红」「健康启动的行不判红」两条各加了一行样例，条数仍是 14。**都没编译、没运行**，交 Gemini。
- 若干告警按 error 级别打（内容安全可选的提示、`schemamigrate.Plan warning`、`bad resolver state`），它们挡着「error 级别即判红」这条更严的规则。**2026-12-22 已解决**：再入屏障那一行降成 info，网关「客户端发得太快」降成 WARN（都是正常过程，不是出错）；其余几种确实该醒目、只是在本机无害的，进白名单。规则已经采用，见「第六轮」第 6 条。

#### 第二轮补齐（2026-12-11，Claude）

**补场景时查出并修掉的服务端问题**

1. **锦标赛不校验参赛等级**。`TournamentRule.min_level`（首测 15）从开赛起就在规则表和下发给客户端的赛季视图里，match 的建队、邀请、接受、报名都没读过它，1 级小号可以报名拿奖。已在两个入队点（建队、接受邀请）查 data_service 里已落盘的等级，不够回新码 `MatchTournamentLevelTooLow`；查不到等级就拒绝（fail-closed；2026-12-22 起应答里没有这名玩家也算查不到，回服务内部错误，不再当成 0 级，见「第六轮」第 8 条）。设计、取舍与否决的做法写在[群仙问道赛 v1 第八节](../planning/season-team-tournament-v1.md)。客户端对这个码显示「角色达到 N 级才能参加」，N 取总览里本季的 `min_level`。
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
  - （12-19 第四轮补：对阵树行的 `updated_ms` 不跟拨过的时钟走，取库时钟，否则就绪超时释放永远等不到，见「第四轮补齐」D19。）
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

**8. 交 Gemini 的命令**（按顺序；前一步红了就停下，把首错交回 Claude）。续补之后已按「第三轮补齐（续）」改过。12-22 起由「第六轮」第 11 条的清单接替，这里留作记录。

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

预期 `== match exit=0`。新用例：`TestGmClientRpcAllowedByRunMode`、`TestGmAdvanceTournamentStage*` 五条（续补加了 `TestGmAdvanceTournamentStageWaitsForLiveKnockoutGames`；12-19 第四轮改名为 `TestGmAdvanceTournamentStageWaitsForGamesInFlight`）、`TestFinalRankWithoutKnockout`、`TestTournamentStandingsOrder`。没设 `MATCH_IT_TIDB` 时三条真库用例 SKIP，另用一次性 TiDB 跑（清库后由用例自己建表）：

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

预期最后一行形如 `TOURNAMENT_SEASON_SMOKE_OK season=<N> champion_squad=<甲或乙队号> qualifier_battles=2 final_games=<2 或 3> auto_launched_games=1 rewards_claimed=7 next_season=<N+1> elapsed=<秒>s`，`== season smoke exit=0`。把每步 `PASS step=… elapsed=…s` 的耗时一并交回。门禁给这个场景 1200 秒，总耗时超过 900 秒就交回 Claude 查慢在哪一步。S10 卡在第 2 局时，失败行会提示去 match 日志找 `[tournament] auto-launch BO3 game failed`（12-19 第四轮：改为 `[tournament] driver intermission` 开头的行）。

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
- `S1-roll` / `B1-roll` 报还有对局在打或在局间：上一轮场景停在了淘汰赛中途。（12-19 第四轮：局间换阵不再挡推进，挡的只有已就绪或在打的对局，海选、淘汰赛都算；那一局打完，或被 match 作废退回以后自然放行，见「第四轮补齐」第 4 条。）局间换阵会接着自动开下一局，最省事是停服、清库后重跑（游戏未上线）。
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
- （12-19 第四轮修订：这不只是开发期的问题，生产上海选截止、结算时刻同样可能有对局在打。检查已挪进推进事务、在赛季行锁之下做，覆盖切淘汰赛与结算，窗口关上；局间换阵不再算在打，由截止裁决收掉；`CountLiveTournamentKnockoutGames` 与上面的用例已删，新用例 `TestGmAdvanceTournamentStageWaitsForGamesInFlight`。见「第四轮补齐」第 2 条 D7、D8 与第 4 条。）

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
- 报名期（一季 42 天）、出局之后、结算之后都不探测。（12-19 第四轮修订：报名期人数够出战的队也续探测，因为热身挂单要全员探测有效；人数不够的队员界面没开时每分钟重拉一次总览，拉满以后开始续探测。见「第四轮补齐」第 7 条。）
- 用例：EditMode 的 `SquadMayStartMatch_OnlyForAliveSquadsWhileMatchesCanStart`。真实效果要人工看：两个客户端各在一队，一方挂机不开界面，另一方就绪后能开局。

**5. BO3 局间自动开局进了整季冒烟**（`robot/tournament_season_smoke_scenario.go` 的 S10）

- 决赛第 2 局不再由队长发起，而是等 match 在局间到点（规则表 `intermission_seconds`，默认 60 秒）自动开局。
  - 先给六名出战队员续探测（就是第 4 条那个问题），再等到 `IntermissionDeadlineMs` 加 60 秒余量。
  - 期间每 20 秒续一次探测，同时轮询总览，直到这一局进入在打状态、带上战斗号。
  - 超时的失败行提示去 match 日志找 `[tournament] auto-launch BO3 game failed`。（12-19 第四轮修订：驱动的日志改为 `[tournament] driver intermission …`，失败行已跟着改。）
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
- 第 3 条留下的窗口与副本数无关：只在开发环境，毫秒级。（12-19 第四轮修订：窗口已关，检查挪进了推进事务；开局一路的水平扩展见「第四轮补齐」第 8 条。）

**10. 否决的做法（续补）**

- **对阵树冒烟真打淘汰赛**：名次取决于自动战斗，事先断言不了；7 场对局里 4 场是 BO3，场景要 20 分钟以上。
- **对阵树冒烟用 4 支队**：4 强没有轮空，也没有八进四。5 支是同时覆盖轮空、首轮实际对阵与季军战的最少队数。3 支队、4 强带一个轮空的情形已有真库用例。
- **把对阵树并进整季冒烟**：一个场景要 15 分钟以上，红了分不清是哪一段。分开之后，整季冒烟管真打路径，对阵树冒烟管确定性裁决。
- **让结算等在打的对局（推进条件里加「没有在打的对局」），以此关掉第 3 条的窗口**：锦标赛对局没有卡死回收。battle 丢了一局的结果，对局就永远停在在打状态，整季都结算不了，生产上也一样。（12-19 第四轮推翻，已采用：卡死回收现在有了。battle 丢了结果的局，成局的到期恢复会写 ABORT，ABORT 在同一事务里把对局退回；而不等的话，迟到的结果会改写已排的种子和已结算的名次，生产上也会发生。见「第四轮补齐」第 4 条。）
- **把第 3 条的检查挪进推进事务**：那是生产路径的推进条件，为开发期毫秒级的窗口改它不值。（12-19 第四轮推翻，已采用，理由同上一条。）
- **放宽 match 的探测有效期，或者成局时允许用过期的探测**：所有直连玩法共用这个有效期，过期的地域结果会决定开在哪个地域，不为一个玩法放宽。
- **客户端不分阶段一直续探测**：一季 42 天的报名期和结算后的 5 天全是白耗，所以按阶段和本队状态来判断。
- **门禁统一加长超时**：真卡死的场景要多等 10 分钟才被杀，所以只给两个长场景加。

**11. 还没覆盖的**（取代「第三轮补齐」第 5 条，那里已就地标明修订）

- **淘汰赛按真实时间逐轮到期**（单轮 4 小时）：对阵树冒烟用 GM 拨钟让各轮同批到期，裁决是同一段代码。差的只是定时器按真实时间触发；定时推进本身，整季冒烟 S11 等结算时走过。
- **季军战真打、16 强对阵树**：开局与战斗结果回写，和 8 强、两强决赛走同一条路径；16 强的规模与对位有单测 `TestKnockoutBracketSizeAndSeeding`。
- **第 4 条的客户端续探测**：robot 自己探测，冒烟测不到，只有 EditMode 单测和人工验证。
- （12-19 第四轮：开局一路的并发与没打成的退回，冒烟只走得到正常路径，由真库用例覆盖，见「第四轮补齐」第 9 条。）

**12. 续补已做的验证**（Claude，都不起服、不编译）

- 改过和新增的 Go 文件 `gofmt -l` 为空。`check_go_format.py` 只点名 `robot/logic/handler/message_body_handler.go`，那是等重新生成的 protogen 产物，不是本节的改动（见 [Go 格式门禁](go-format-gate.md)）。
- `check_log_text_english.py`、`check_commit_completeness.py`、两个 C++ 预检（各 13 条）都通过。
- 契约测试 `smoke_gate.tests.ps1` 在 Windows 上 16 条全过，其中一条是别的窗口新加的。
- 文案补丁脚本 `--dry-run` 报 4 句都已是新文案。
- 新场景用到的协议取值函数、枚举与消息号，都对照 `robot/vendor/proto/match` 与 `robot/generated/pb/game` 核对过。GM 指令的消息号（605）与 `kMatchTournamentLevelTooLow` 都已生成。
- match 单测、真库用例、robot 编译与单测、客户端编译与 EditMode、两个锦标赛场景、门禁都没有运行。命令见「第三轮补齐」第 8 条，已按本节改过。

**Java 版**：参与保底门槛、积分榜分段、GM 遇到在打的对局不拨钟，记为待办，见 Java 仓 `PARITY.md`。客户端两版共用，第 4 条不用 Java 版做。

#### 第四轮补齐（2026-12-19，Claude）：锦标赛开局的生命周期、并发与水平扩展

负责人 12-18 要求查出的问题当场修、按最标准的做法定、过程写进文档。复审群仙问道赛从就绪到打完的整条开局路径，查出下面这些问题，全部在代码里改掉了。冒烟只走得到正常路径，并发与没打成的分支由真库用例覆盖。玩法侧的定案见[群仙问道赛 v1](../planning/season-team-tournament-v1.md) 9.10。**本节的改动都没有编译、没有运行，待 Gemini 验证（命令见第 11 条）。**

**1. 一次开局怎么走**（`go/match/internal/authority/tournament_launch.go` 的文件头）

- 对局行：等待（WAITING）→ 就绪（READY）→ 在打（IN_BATTLE）→ 打完；或者没打成，退回可重开的状态。
- 一次开局由「双方都就绪的那一刻」标识。对局转就绪时写进 `updated_ms` 的时刻叫就绪时刻，它就是直接开局意图键的 `request_low`：`(Kind=4, OwnerId=对局号, RequestHigh=局序, RequestLow=就绪时刻)`。
- `updated_ms` 同时是行版本，每写一次都严格变大：Go 侧是 `nextTournamentStamp`，SQL 侧是 `GREATEST(?,updated_ms+1)`。各 TiDB 节点的时钟可能差几毫秒，只取库时钟会倒退，两次就绪就可能撞同一个键，条件写也会认错版本。
- 绑定开打在成局事务里做：`direct_admission.go` 的 `completePreparedDirectOnce` 调 `lockTournamentLaunchTx`、`bindTournamentLaunchTx`。对局还是意图键记的那次就绪才绑；不是（释放过、又就绪过、已开打），就按过期关掉这次意图，不会开出一局没人认的战斗。
- 没打成，有三条退回的路：
  - 局开过又作废（ABORT），或者发房前失败：成局侧在写 formation→5 的同一事务里退回（`terminal_abort.go` 的 `commitAbortTx`、`store.go` 的 `finish`，都调 `releaseTournamentBattleTx`），同时删掉这一局没打完的小局行。
  - 建房前就失败：发起方按就绪时刻释放（`ReleaseTournamentLaunch`）。
  - 发起方中途退出（崩溃、超时）：驱动把就绪超过 30 秒还没绑定的释放掉（`ReleaseStaleTournamentLaunches`）。正常从就绪到绑定是一两秒；提交了准入却没走完的，准入恢复每 500 毫秒补一次，也远在 30 秒之内。
- 不变量：就绪的行只由绑定与释放改写。别的写入口只碰等待和局间的行，碰到就绪原样返回。
- 退回成什么样，由纯函数 `tournamentReopen` 定：
  - 海选：局没开始的，缺席的一方退出，另一方留在原单上继续等配对；认不出谁缺席，就是后挂的 B 方退出；两方都缺席就关单。作废的直接关单，由队长重新按开始：作废多在开打十几分钟之后，自动再配会把可能已经走开的人拉进新局。
  - 热身：关单。
  - 淘汰赛首局之前：回等待。局没开始的只撤缺席一方的就绪，认不出就两方都撤；作废的两方都撤。到本场截止还没打，按截止裁决。
  - 淘汰赛局间：回局间。局没开始的 15 秒后再试，开局时刻不变；作废的给满一段换阵时间，开局时刻顺延到换阵结束。

**2. 查出并修掉的问题**

| 编号 | 问题 | 后果 | 改法 |
|---|---|---|---|
| D1 | 一局作废（ABORT）以后，对局行不知道 | 对局永远停在在打，两队这一季再也开不了下一局 | 成局侧在 ABORT 的同一事务里退回对局（第 1 条） |
| D2 | 发房前失败同样不通知对局；原来建房之前就把对局绑成了在打 | 同 D1 | 绑定挪进成局事务；`finish` 判开局没成功时退回，确知缺席的人那一方退出 |
| D3 | 意图键只有对局号和局序，同一局再开时复用旧键 | 已失败的成局被再次绑定却没开出来；被取消的意图让这一局永远开不出来 | 键里带就绪时刻（第 1 条） |
| D4 | 局间换阵没有终点 | 一方凑不齐阵容时，过了本场截止、甚至结算以后，仍每 15 秒重试一次 | 过了下一局开局时刻 30 秒仍只有一方凑不齐，那一方这一局判负；两方都凑不齐不判，到本场截止按胜场裁决（`tournamentIntermissionDecision`、`takeDueIntermissionTx`） |
| D5 | 就绪提交以后、意图写下之前，发起的副本崩溃 | 对局永远停在就绪 | 驱动兜底释放（第 1 条） |
| D6 | 到期裁决不看 BO3 比分，只看就绪与种子 | 1:0 领先的一方可能被判负 | 依次比系列赛胜场、只有一方就绪、海选种子（`tournamentOverdueWinner`） |
| D7 | 迟到的战斗结果不核对阶段与对局状态 | 排完种子以后改海选积分，结算以后改名次 | 结果只认仍在打这一局、battle_id 相同的对局；切淘汰赛与结算都先等已就绪或在打的对局落定（第 4 条） |
| D8 | GM 的在打检查与推进不在同一个事务里 | 两步之间开打的一局照样被越过 | 检查挪进推进事务，在赛季行锁之下做；`CountLiveTournamentKnockoutGames` 删除 |
| D9 | 海选配对总拿最早挂的那张单。它的队掉线、正忙或没有共同机房时开局失败，单又回到池子最前面；两张都在等的单彼此从不配对。热身的随机池一样 | 一支掉线的队挡住全服海选（上线阻塞） | 整池按「双方都能开战、有共同机房」配对（第 3 条） |
| D10 | 淘汰赛备战、禁脉、预测先用查出的对局行，后判数据库错误 | 数据库出错时空指针崩溃 | 先判错误再用行（`queryTournamentMatchTx`） |
| D11 | 淘汰赛已就绪时，队长再按开始会换掉阵容 | 同一个意图键下阵容变了，开局冲突，对局被重置 | 已就绪或在打时原样返回，开局用就绪那一刻的阵容 |
| D12 | 多处吞掉数据库错误：对阵推进、预测计数、小局号、总览 | 事务带着半截数据提交 | 全部向上返回 |
| D13 | 到期裁决时，另一个槽位的上游对局还在打 | 在场的一方不战而胜，上游那场白打 | 上游没落定就不裁这一场（`tournamentFeederSlots`、`knockoutFeederDoneTx`） |
| D14 | 上游都落定了，季军战两个槽位却都空 | 原来照样判给空槽 | 无人可判，关场，不定胜者 |
| D15 | 回放的各局 battle_id 列表跳过没开打的局 | 有判负局时，局序与回放对不上 | 没开打的局留 0 占位，下标就是局序减一（`loadMatchGameBattleIDsTx`；客户端本来就跳过 0） |
| D16 | 就绪以后还能禁灵脉 | 就绪那一刻的灵脉已写进开局规格，再改就和正在开的那一局对不上 | 禁脉只在等待时允许（服务端 `BanTournamentLeyline`，客户端 `CanBanLeyline`） |
| D17 | 切淘汰赛的事务提交时，一个按旧阶段的海选挂单请求正在等本队的锁 | 切阶段之后多出一张没人关的海选单 | 见第 5 条 |
| D18 | 报名期的热身要全员探测有效，客户端在报名期却不探测 | 报名期的热身开不出来 | 见第 7 条 |
| D19 | GM 推进把时钟拨到将来，排对阵树时对阵树行的 `updated_ms` 也取了拨过的时钟；之后每次写只能 +1，就绪时刻一直落在将来 | GM 推进过的赛季（开发期），开局方崩溃或重启后，那场淘汰赛永远停在就绪：超时释放按库时钟判，永远等不到；结算也一直等它 | 对阵树行的 `updated_ms` 取库时钟，赛程字段（开局时刻、截止）照旧按拨过的时钟排（`transitionToKnockout`）。别的写入口拿的都是库时钟；到期裁决在 GM 推到结算时刻那一次也会拿到拨过的时钟，但那一批把全部对局收掉，不留活着的行 |
| D20 | 草稿队有人退队，本队的热身等待单还记着旧阵容 | 配对只复核队的状态与人数，四人队走一个仍够三人，就会把已经走了的人（可能已进了别的队）拉进热身 | 退队的同一事务里关掉本队的热身等待单，队长按新名单重新按开始；已就绪或在打的那一局照常打完（`LeaveTournamentSquad`）。已报名的队不能增减队员，海选与淘汰赛的单不受影响 |
| D21 | 助威先用查出的战队行，后判数据库错误（与 D10 同一类） | 数据库出错时空指针崩溃 | 先判错误再用行（`CheerTournamentSquad`） |
| D22 | 淘汰赛开打以后到结算之前都能助威 | 助威猜的是谁进四强，结果渐渐明朗以后晚投稳中；只剩四队时投谁都中，观赛纪念礼成了白拿 | 淘汰赛期只在开打之前收：对阵树里有一局就绪、在打、打完、判负或在局间，就回「当前阶段不可操作」（服务端 `tournamentKnockoutStartedTx`；客户端原先照着再推一遍，`TournamentUiModel.CheerOpen`，12-21 D28 改成只认服务端给的 `cheer_window_open`，`CheerOpen` 已删）。排对阵树时定下的轮空不算开打；报名期、海选期照收。依据是策划 V1 阶段表的「开赛前」 |
| D23 | 预测只看对局状态是不是等待或就绪；BO3 打完一局、下一局就绪时对局也是就绪 | 首局结果出来以后预测又开了几秒到一分钟，可以改投领先的一方 | 首局开打即锁整个系列赛：比分不是 0:0 就拒（服务端 `PredictTournamentMatch`，客户端 `CanPredictMatch`）。淘汰赛每局必出胜者（平局按决胜规则判），比分就是「打过一局」的准确信号 |
| D24 | 应邀先锁邀请、再锁队，和发邀、报名、解散、切海选的锁序（本队 → 本人成员行 → 邀请）反着来 | 队长重邀或报名与受邀者应邀同时发生时互等，TiDB 检出死锁回滚一方，玩家看到内部错误 | 应邀改成同样的锁序；本人同时应两队的邀请，两边在本人的护栏行上排队，后到的一边读到已入队（`RespondTournamentInvite`；12-22 更正：原先写的是「卡在自己的成员行上排队」，可他还没入队时这一行不存在，读已提交下什么都锁不住，两边会各持一队互等）。拒绝只改自己那张邀请，不锁队 |
| D25 | 退队与踢人读目标成员时，数据库出错也回「战队不存在」（`ErrTournamentSquadNotFound`） | 库抖一下，队长以为对方已经不在队里，不会重试 | 只有查不到行才算不在队，其余错误向上返回（`LeaveTournamentSquad`）；顺带把转交队长那段的注释改对 |
| D26 | 名局录把打完的对局里轮次最大的当决赛 | 决赛没打之前，半决赛（或更早一轮）被标成「决赛」 | 决赛轮按对阵树规模算（`TotalKnockoutRounds(knockout_team_count)`）；顺带只读上榜对局的两队，不读整季战队（`LoadTournamentHighlights`） |
| D27 | 建房时回填名册的角色名与外观（`SyncTournamentMemberProfiles`）吞掉每条更新的错误，调用方也丢掉返回值 | 回填一直失败也没有任何日志，冠军殿堂、玉座显示旧名字查不出原因 | 返回首个错误，`gather.go` 打英文错误日志；开战照常不等它 |
| D28 | 收不收助威由客户端自己推：列表页的助威按钮照服务端规则再写一遍（`CheerOpen`），总览卡的「去选队助威」只看本人投没投 | 淘汰赛开打（D22 封盘）以后总览卡仍显示「去选队助威」，点进列表页却没有助威按钮；规则两份，以后改一处就会漏一处 | 赛季视图加 `cheer_window_open`（`TournamentSeasonView` 第 34 号字段），总览与积分榜应答里由服务端填，和助威入口的拦截调同一个函数 `tournamentCheerWindowOpenTx`；客户端总览卡与列表页都只认它（`TournamentUiModel.CanCheer`），关着时总览卡的按钮换成「查看榜单」（与投过以后相同）。理由与否决的做法见第 7、10 条 |
| D29 | 赛事总开关关着时，`cheer_window_open` 仍按阶段答「收」（D28 复核时查出） | 助威入口先被 `ensureTournamentOpen` 拒掉（「赛事未开放」），字段却说收。现在的客户端在总开关关着时整页显示未开放，碰不到这个字段；可字段的约定是「客户端只认它」，Java 版和以后的界面照约定用，就会亮出点了必拒的按钮 | `tournamentCheerWindowOpenTx` 改成 `Store` 的方法，先看总开关，关着就答不收；proto 字段注释同步。真库用例加了总开关关着的断言 |
| D30 | 助威截止以后，本人没投时总览卡助威区的说明行仍是邀请去投的那句（「免费为看好的晋级战队打 Call……」，D28 复核时查出） | 按钮已换成「查看榜单」，说明却还在邀请，玩家不知道为什么投不了 | 新文案 `UI_TOURNAMENT_0317`「本季助威已截止，可在榜单查看各战队的助威人气。」（`UiText_Ui.xlsx`，补丁脚本 `tools/scripts/tournament_cheer_closed_text_xlsx_patch.py`，复用 `tournament_level_tip_xlsx_patch.py` 的 `patch_ui_text`）。没投且服务端说不收时显示；投过的照旧显示投给了谁。玩家看得见的文字不用「封盘」，避开押注的联想 |
| D31 | 列表页的助威按钮会照旧数据显示（D28 复核时查出）：总览卡的「去选队助威」切到列表页时，只有本地还没有积分榜才拉（`SwitchTab`）；海选期总览为了显示前 5 强自动拉过一份，那时还收助威，会被直接拿来显示。在列表页点助威被拒以后，自动恢复也只重拉总览、不重拉积分榜 | 淘汰赛开打以后点「去选队助威」，列表页每行仍有助威按钮，点了被拒，再点还被拒，要手动刷新才消失；竞猜被拒（已截止）时对阵树同样停在旧数据上 | 总览卡的按钮点下就重拉当季第 1 页积分榜（`TournamentWindow`）。可恢复的拒绝自动重拉总览时，如果正在看列表页，积分榜一起重拉（`TournamentUiRoot`，与手动刷新同一个做法） |

D32 往后的编号见下面「锦标赛第四次复读」第 3 条。

**3. 海选与热身怎么配对**（`PairTournamentEntries`）

- 队长按开始：海选登记或刷新本队的等待单（热身另记定向约战点名的对手和自选灵脉），接着由收到请求的副本当场为本队配一次（`logic.pairTournamentEntryNow`）。配上了，回包直接带 battle_id。
- 驱动每 5 秒整池配一遍，兜住两张都在等的单。它跳过 2 秒之内刚登记或刷新的单，留给按开始的那次请求当场配。等待中的队长不用再按，所以客户端等待时把按钮置灰的做法不用改。
- 挑对手在内存里做：一张单只配「双方阵容都能开战、有共同机房」的对手（`canFight`），点名约它的单排在前面，其余按读到的次序。一次最多看 100 张单：给一支队配时从它自己的号往后读、到头绕回来，驱动从随机的号读起（12-22 修订 D38：原先总读号最小的 100 张，还写成「按挂单先后」；对局号是打散的永久 ID，与先后无关，号大的单会一直没人看）。
- 每一对各开一个事务复核再写：先按 squad_id 升序锁两队（2026-12-22 修订：热身不锁两队，只普通读，原因见下一节第 7 条），再按 match_id 升序锁两张单，复核两张单都没变、两队的状态与场次、这一对的交手次数、阶段。先挂的单（按挂单时刻 `scheduled_start_ms`，同时刻比对局号）转就绪，后挂的单关掉，阵容并进先挂那张单的 B 方。复核不过就换下一个对手；一张单连续被 4 个对手拒掉就留到下一轮，配对事务的数量有上界。
- 掉线的队：阵容里有人探测过期（离线超过探测有效期）的等待单，驱动撤掉（`WithdrawOfflineTournamentEntries`）。这是条件写，单的状态和 `updated_ms` 都没变才关，队长刚刷新过的不动。不撤的话，它们永远配不上，却一直占着这 100 张里的位置。
- 开局前的探测检查：备战与配对都要求阵容全员探测有效、没有被别的排队或对局占着（刚打完一局的票不算，开局时会先释放）。不满足时回组队的「有队员暂时无法开战」（`kTeamMemberNotReady`），机器人和客户端据此稍后再按。

**4. 切阶段先等对局落定**

（12-21 起，这一条和第 5 条里「锁全部已报名的队」「锁本队以后重读阶段」都换成了闸：切淘汰赛锁全部配对闸，挂单与配对锁自己那一条，见下一节第 4 条。等待的规则没有变。）

- 切淘汰赛（`transitionToKnockout`）：锁赛季，再按升序锁全部已报名的队，然后看还有没有已就绪或在打的海选对局；有就回 `ErrTournamentGamesInFlight`，什么都不改。海选配对要锁住两队才能把对局转就绪，所以锁完全部已报名的队以后，不会再冒出新的。热身不计积分，不等。
- 结算：到期裁决（`resolveOverdueKnockoutMatches`）锁住赛季和还在比的队以后，看还有没有已就绪或在打的淘汰赛对局（淘汰赛备战要锁本队才能转就绪，道理同上）；结算事务（`settleTournamentSeason`）再看一遍有没有没落定的淘汰赛对局。局间换阵不算在打，到了截止由裁决按胜场收掉。
- 驱动把 `ErrTournamentGamesInFlight` 当作正常等待，不记错误；GM 回「对局未就绪」和现状。
- 为什么现在可以等（「第三轮补齐（续）」第 10 条原先否决了它，那里已就地标明）：
  - battle 丢了一局的结果时，成局的到期恢复会在截止加宽限之后取证、写 ABORT，最晚到硬上限（`terminal_abort.go` 的 `judgeDeadlineAbort`）；ABORT 在同一事务里退回对局（D1）。所以等在打的对局不会把整季卡死。
  - 不等的代价生产上也会发生：海选截止、结算时刻都可能有对局在打，迟到的结果会改写排好的种子和结算后的名次（D7）。
- 每场淘汰赛的截止都不晚于结算时刻（本轮开始加本轮时长，与结算时刻取小），到了结算时刻全部可以裁，不会有一场一直挡着结算。

**5. 切阶段那一刻的挂单**（`tournamentStageTx`）

- 问题：挂单请求一开头读一次赛季阶段，然后锁本队。切淘汰赛的事务正在提交时，挂单请求在等本队的行锁；拿到锁以后，它照旧按海选登记一张单，而切阶段时要关的单已经关完，这张单就没人关了。
- 改法：海选挂单、热身登记、淘汰赛备战都在锁住本队以后重读一次赛季阶段，和开头读到的不同就回「阶段已关闭」，让队长按新阶段重来。
- 为什么够：切淘汰赛的事务先锁赛季、再锁全部已报名的队，本队锁要等它提交才拿得到；拿到以后，这一条语句读到的是最新提交（READ-COMMITTED）。海选期已经没有草稿队（报名截止时，人数够的转为已报名，其余作废），能挂海选单的队都在那次加锁之内。
- 配对也在锁住两队以后复核阶段与淘汰赛开始时刻（`tournamentEntryStageOpen`）。

**6. 按队找对局的两条索引**（`proto/match/match_authority.proto` 的 `MatchTournamentMatchRecord`）

- 备战、热身、同一对的交手次数，都按 `squad_a_id=? OR squad_b_id=?` 找对局。原来只有 `(season_id, phase, state, match_id)` 可用，要在整季同状态的对局里扫。
- 加两条索引 `(season_id, squad_a_id, squad_b_id)`、`(season_id, squad_b_id, squad_a_id)`，TiDB 用两条索引合并取并集。
  - 2026-12-22 修订：不再靠优化器合并两条索引，五处都改成 A 位、B 位各查一次（`lockSquadTournamentMatchTx`、总览里本队对局的那条 `UNION ALL`、同一对的交手次数）。写成一条 OR 时，只要优化器没选索引合并，就会退回到按 `season_id` 扫整季的对局，而整季的量跟着报名队数涨。规则与守卫见 `horizontal-scale-logical-db.md` §8.7「两个列的 OR 要拆开查」。
- 本机已有的库：match 启动时核对 proto 声明的普通索引，缺了就拒绝启动（`schema.go` 的 `missingIndexError`，12-18 起），而迁移器不给已有的表补建普通索引。所以要么停服后删掉 `mmorpg_match` 库，让起服脚本重建（游戏未上线，玩家数据可以清），要么照报错里列的表名、索引名手工 `ALTER TABLE … ADD INDEX`。
- 没有加进 `CheckCandidateIndexes` 的手写清单：缺索引已由上面那道全量核对拦住。

**7. 客户端**（客户端仓 `luhailong-cpp/mmorpg-client`）

- 报名期的热身：热身挂单和配对都要求全员探测有效，客户端原来报名期不探测。现在报名期本队人数够出战时也续探测（`TournamentModels.cs` 的 `SquadMayStartMatch`）。
- 报名期人数不够的队：队长把人拉满时，不在操作的队员收不到通知，总览只靠拉取。界面没开时每分钟重拉一次总览（`SquadShortOfMembers`，`TournamentUiRoot.cs` 的 `KeepSquadRegionProbeFresh`），拉满以后开始续探测。界面开着时由界面自己的刷新去拉，不动它的加载状态和报错；重拉沿用快照带不带历届，不改城里冠军像的显示。
- 负载：每名在线、本队人数不够、没开赛事界面的报名期队员，每分钟一次总览读。总览是不加锁的几条读，请求按玩家分散到各 match 副本。
- 禁脉按钮只在等待时可点（`TournamentUiModel.cs` 的 `CanBanLeyline`）。
- 收不收助威只认服务端（D28，12-21）：总览卡的「去选队助威」与列表页每行的助威按钮都看赛季视图的 `cheer_window_open`，本人投过也不给（`CanCheer`）。12-22 起列表页还看那一行的队是不是还在赛（`CanCheerSquad`，「第六轮」第 8 条 D55）：没进对阵树的队已经出局，投了一定被拒。为什么由服务端给：
  - 规则要读的数据客户端看不全：淘汰赛有没有一局开打要看整棵对阵树，总览应答里只有在打的精选对局；结算开没开工（`settle_step`）客户端根本看不到。客户端要自己推，总览卡就得多拉一次积分榜，结算开工到翻 SETTLED 之间仍以为开着。
  - 规则只写一份：入口拦截与界面显示调同一个函数，以后改截止条件只改服务端；客户端两版共用，不用动。
  - 与同屏数据一致：总览、积分榜各在自己的读事务里算，列表页的按钮与页上的对阵树来自同一次应答（12-22 更正：读已提交下每条语句各读最新提交，两者之间可能差一次刚提交的开打；差了也由入口拦住）。
  - 字段放在赛季视图上：总览和积分榜都带它，列表页不用再借总览的阶段；看历届赛季时服务端按那一季算，结算过的一律为假。
  - 字段的意思就是「现在点助威会不会被收」（本人投没投除外）：赛事总开关关着时入口回「赛事未开放」，字段也答不收（D29），不靠界面另看 `enabled`。
  - 过期：玩家停在总览上时淘汰赛开打，按钮要到下次拉总览才变；点进列表页会重拉积分榜，按钮随之消失；在旧页上点了，入口照样拒，回「当前阶段不可操作」。（12-21 修订，D31：原先「点进列表页会重拉积分榜」不成立，本地已有积分榜时不拉，海选期总览自动拉的那份会被拿来显示。现在总览卡的按钮点下就重拉当季第 1 页；在旧页上点了被拒，客户端重拉总览的同时也重拉正在看的积分榜，按钮随之消失。）
  - 说明行跟着字段变：没投且不收时，总览卡助威区不再写邀请去投的那句，改成「本季助威已截止，可在榜单查看各战队的助威人气。」（D30）。
  - 负载：报名、海选期按阶段直接判，不查库；淘汰赛期总览、积分榜每次多一条走 `(season_id, phase, state, match_id)` 索引、`LIMIT 1` 的读。总览本来就按这条索引读在打的淘汰赛对局，量级相同，不另加缓存。
- 用例：EditMode `TournamentUiModelTests` 加了禁脉、`SquadMayStartMatch`、`SquadShortOfMembers` 的断言。

**8. 水平扩展**

- match 副本无状态，协调全靠赛季、战队、对局这几张表的行和行锁。
- 按开始的请求落在哪个副本，就由哪个副本当场配对、开局。驱动（`OwnsWork("tournament:driver")`，同一时刻一个副本）只做兜底：整池配对、局间开局、超时释放、撤离线单。它挂了，租约转到别的副本接着跑；驱动只省掉重复的活，正确性不靠它。
- 配对、撤单、释放、绑定都是锁内复核或条件写。几个副本同时做同一件事，只有一个生效，其余复核不过、什么都不改。
- 锁序防死锁（完整次序以下一节第 7 条为准）：成局侧（原 P 护栏 → 意图与成局 → 票）在前，其后是赛季 → 战队（squad_id 升序）→ 对局（match_id 升序）→ 小局。成局侧的事务只锁对局与小局，从不锁赛季与战队；赛季侧的事务从不锁成局侧的行。
- 挂单与备战不锁赛季行：赛季行是全服热点，每次按开始都去锁它，所有队长就排成一队。切阶段的竞争改由「锁本队以后重读阶段」解决（第 5 条）。
- 局间开局每场一个事务，一场出错不拖累别的场；驱动整池配对一轮最多看 100 张单、每张最多试 4 个对手。

**9. 用例**（都没有运行）

- 纯函数（`tournament_launch_test.go`）：`TestNextTournamentStampNeverGoesBackwards`、`TestTournamentReopenAfterALostGame`（十种情形）、`TestTournamentOverdueWinner`、`TestTournamentFightersCanFight`、`TestTournamentFeederSlots`、`TestTournamentIntermissionDecision`、`TestTournamentEntryPairingRules`。
- 真库（要 `MATCH_IT_TIDB`）：
  - `TestTournamentQualifierPairsAroundAnOfflineSquad`：三队挂单、一队掉线，配对绕开它，随后它的单被撤。
  - `TestTournamentVoidedGameReleasesTheMatchAndItsLateResultIsIgnored`：就绪与在打时阶段不切；意图键对不上不绑定；作废以后对局退回、小局行删掉、迟到的结果不记分；落定以后照常切到淘汰赛。
  - `TestTournamentLaunchReleaseDropsOnlyTheAbsentSquad`：键对不上的释放不动它；就绪超时由驱动释放；再次就绪是新键；发房前失败时只退出缺席的一方。
  - `TestTournamentOverdueRulingWaitsForAFeederStillInBattle`、`TestTournamentOverdueRulingKeepsTheSeriesScore`、`TestTournamentSettleWaitsForKnockoutGamesInFlight`。
  - `TestTournamentKnockoutReadyTimesOutAfterAGmAdvance`（D19）：GM 推进到淘汰赛以后，对阵树行的 `updated_ms` 不在将来；两队就绪、超时以后照样被释放。
  - `TestTournamentLeavingMemberClosesTheSquadWarmupEntry`（D20）：四人草稿队挂了热身单，一人退队，单被关掉。
  - `TestTournamentCheerClosesOnceTheKnockoutStarts`（D22、D28、D29）：对阵树排好、没开打时能助威，总览与积分榜的 `cheer_window_open` 为真；换上关了总开关的目录，入口回 `ErrTournamentNotOpen`，两处都为假，换回原目录；有一局在打以后回 `ErrTournamentStageClosed`，两处都为假。
  - `TestTournamentPredictionLocksForTheWholeSeries`（D23）：首局开打之前能预测；BO3 第二局就绪、比分 0:1 时改投回 `ErrTournamentPredictionClosed`。
  - `TestTournamentHighlightsTagTheFinalByBracketSize`（D26）：四强对阵树打完半决赛、决赛还没打时，半决赛不标成决赛。
- logic（`tournament_launch_logic_test.go`）：错误码映射、当场配对只碰等待单、开局后回给队长的视图不改原视图。GM（`tournament_gm_logic_test.go`）：`TestGmAdvanceTournamentStageWaitsForGamesInFlight`。
- 客户端 EditMode（`TournamentUiModelTests`）：比分不是 0:0 时 `CanPredictMatch` 为假；`CanCheer` 只认服务端给的 `CheerWindowOpen`，开着且本人没投为真，关着、投过、没有赛季视图都为假（12-21 D28 改；原先测的是客户端自己推规则的 `CheerOpen`，已删）。
- robot：成局遇到「有队员暂时无法开战」也重试（`tournament_smoke_run.go`）；对阵树冒烟 B9 就绪前先给 4 号种子续探测；整季冒烟对「对局未就绪」的说明、局间开局超时的提示改成新说法。12-21 D28–D31 之后，整季冒烟在 S5（报名期）、S8（淘汰赛还没开打）核总览的 `cheer_window_open` 为真，S10（决赛打完）为假，判定的三个分支各走一次（客户端只认这个字段，服务端漏填就看不到助威按钮）。

**10. 否决的做法**

- **开局次数从意图行里数**：要读成局侧的表，越过锁序；就绪时刻本来就在对局行上，每次重开都变大。
- **新加一列存开局号**：就绪时刻已经够用，加列要迁移、要两版对齐。
- **按 battle_id 串起各次开局**：建房前就失败的那次没有 battle_id。
- **GM 的在打检查放在单独的事务里**（原做法）：两步之间开打的一局照样被越过（D8）。
- **一个事务处理全部到点的局间开局**（原做法）：一场出错整批回滚，多场的锁也攥在同一个事务里。
- **只配池子最前面的单**（原做法）：一张配不上的单挡住全服（D9）。
- **驱动兜底关掉切阶段时漏掉的海选单**：用不着，第 5 条的重读保证不会漏。
- **挂单与备战时锁赛季行**：全服热点行（第 8 条）。
- **作废的海选局自动再配**：作废多在开打十几分钟之后，会把可能已经走开的人拉进新局。
- **服务端推送「战队满员」**：要新增推送协议与两版实现；总览本来就靠拉取，每分钟一次的读足够便宜（第 7 条）。
- **客户端照服务端规则再推一遍封盘**（D22 原做法，`CheerOpen`）：规则两份，已经漏了总览卡（D28）；客户端看不到结算进度，总览应答里也没有对阵树。只给总览卡补上同样的推导，规则仍是两份。
- **下发封盘时刻，客户端按时钟判**：淘汰赛哪一刻开打由两队就绪决定，没有事先定的时刻；客户端时钟也不可信。
- **按钮一直亮，点了由服务端拒**：玩家以为还能投，点了才报错，就是 D28 要修的样子。
- **字段放在总览应答顶层**：列表页拿不到，还得借总览；放在赛季视图上，总览、积分榜都带。
- **服务端推送封盘**：要新增推送协议与两版实现；过期由入口拦截兜住，拉取足够。

**11. 交 Gemini 的命令**（12-22 起以「锦标赛第四次复读」第 8 条的完整清单为准，这里留作记录，「红了怎么分」仍可用）

本节改了 proto 里的一条索引选项和一句注释，没有新方法、没有新 tip 码。

```powershell
pwsh -File tools/scripts/dev_tools.ps1 -Command proto-gen-run
```

预期退出码 0；`go/proto/match/match_authority.pb.go`、`match_service.pb.go` 有变化；`proto/message_id.txt` 不变。然后在同级 `mmorpg-client` 里依次跑（`docs/rules/proto-and-tables.md` §2）：

```powershell
pwsh -File tools/gen_proto.ps1
```

```powershell
pwsh -File tools/gen_messageids.ps1
```

```powershell
pwsh -File tools/client_compile_check.ps1
```

预期编译检查通过。在 Unity 的 Test Runner 里跑 EditMode `TournamentUiModelTests`，应全过。回到本仓：

```powershell
Push-Location go/match; go build ./...; if ($LASTEXITCODE -eq 0) { go vet ./internal/logic/ ./internal/authority/ ./internal/tournament/ }; if ($LASTEXITCODE -eq 0) { go test -count=1 ./internal/logic/ ./internal/authority/ ./internal/tournament/ ./internal/svc/ }; "== match exit=$LASTEXITCODE"; Pop-Location
```

预期 `== match exit=0`，第 9 条的纯函数与 logic 用例都过；没设 `MATCH_IT_TIDB` 时真库用例 SKIP。再用一次性 TiDB 把 authority 包整包跑一遍：作废、发房失败与成局三条共用路径都改过，别的玩法的真库用例也要过。

```powershell
Push-Location go/match; $env:MATCH_IT_TIDB='127.0.0.1:<端口>'; $env:MATCH_IT_REQUIRE_TIDB='1'; go test -count=1 -timeout 60m ./internal/authority/; "== match tidb exit=$LASTEXITCODE"; Remove-Item Env:MATCH_IT_TIDB, Env:MATCH_IT_REQUIRE_TIDB; Pop-Location
```

预期 `== match tidb exit=0`，第 9 条的十一条真库用例都 PASS。

```powershell
Push-Location robot; go mod vendor; go build ./...; if ($LASTEXITCODE -eq 0) { go test -count=1 ./... }; if ($LASTEXITCODE -eq 0) { go build -o robot.exe . }; "== robot exit=$LASTEXITCODE"; Pop-Location
```

预期 `== robot exit=0`。

起服之前处理本机的 match 库（第 6 条）：停服后删掉 `mmorpg_match` 库，让起服脚本重建；或者先起一次，照 match 拒启报错里列的表名、索引名手工补建。然后按「第三轮补齐」第 8 条从 `build_and_start_game.ps1` 往下跑：两个锦标赛场景单跑，再跑整个门禁。预期与那里写的相同：`TOURNAMENT_SEASON_SMOKE_OK … auto_launched_games=1 …`、`TOURNAMENT_BRACKET_SMOKE_OK …`、`Scenarios: 27 of 27 passed`、末行 `SMOKE_GATE_OK`；match 日志里没有 `missing … plain indexes`。

**红了怎么分**：

- match 起不来、报缺索引：本机库没按第 6 条处理。
- 真库用例红：把用例名和首个失败断言交回。断言里的中文说明写明了它守的是哪条规则。
- 冒烟卡在成局、反复回「有队员暂时无法开战」：看 match 日志里 `[tournament] pair entry failed` 与 `[tournament] driver … failed` 行，连同 robot 的失败行交回。
- 整季冒烟 S10 等局间开局超时：看 match 日志里 `[tournament] driver intermission` 开头的行。
- 都交回 Claude，附失败行和对应进程日志的那几行。

**12. 已做的只读检查**（Claude，都不起服、不编译）

- `gofmt -l`：本轮新增、改动的 Go 文件都干净。`go/match/internal/logic` 下另有十来个文件被列出，都是整文件 CRLF 的旧文件，不是本轮改的；`check_go_format.py` 不报它们。
- `check_go_format.py`：OK（3353 个文件）。`check_log_text_english.py`：通过。
- `check_commit_completeness.py`：报 8 处，都是 `robot/vendor` 里过期的生成物副本（battle、guild、scene 的 proto，equip、login 的 tip 表），由别的窗口改 proto、导表留下，不是本轮的改动。第 11 条 robot 那一步先跑 `go mod vendor` 就能消掉。
- `gen_docs_index.py --check`：索引是最新的。`check_docs_repo_paths.py`：通过（663 个文件）。
- C++ 两项预检（`test_cpp_no_raw_pointer_member.py`、`test_cpp_async_callback_capture.py`；本机没装 pytest，用 `python -m unittest` 跑）：各 13 项 OK。本轮没改 C++。
- `smoke_gate.tests.ps1`：16/16 通过。
- `git diff --check`：服务端仓、客户端仓、Java 仓 `PARITY.md` 都干净。换行符按字节数核过：Go、文档、proto、`PARITY.md` 是 LF；客户端四个 C# 文件的 CRLF 行数与编辑前相同。
- 新用例没有编译器可用，逐条对照代码核对了用到的辅助函数、字段名、枚举名、函数签名，以及每条断言的期望值。核对中发现 `lockTournamentLaunchTx` 比对局序时没有像意图键和绑定那样按 `max(局序, 1)` 归一，已改成一致。对局行建出来局序都是 1，这个差异实际触发不到。
- 交付后换个角度把开局一路（备战、配对、结果、局间、到期裁决、结算、GM 推进、退队）又读了一遍，查出 D19、D20，已改，各补了一条真库用例；两处改动与新用例同样过了 `gofmt -l`、`git diff --check`，换行符仍是 LF。
- 负责人再次要求复查后，把助威、预测、禁脉、领奖又读了一遍，查出 D21–D23，已改，补了两条真库用例与客户端断言；禁脉、领奖没有新问题（领奖的邮件请求号就是奖励的永久 ID，确认拿到邮件号才落已领取，重领不会双发）。顺带把策划 v3、v4 里还写着「就绪时也能预测、禁脉」的两处标了修订。客户端三个 C# 文件的 CRLF 行数与编辑前相同。
- 12-21 负责人又要求复查，把整条锦标赛路径第三次读了一遍，查出 D24–D27，已改，补了一条真库用例；同时按 DAU 1 亿复审，见下一节「锦标赛按 DAU 1 亿复审」。
- 改动过程中误跑过一次 `go vet ./internal/authority/`。它会做类型检查，等于编译过一次；它报出的缺 `slices` 导入已经补上。除此以外没有编译、没有跑测试、没有起服，结果都等 Gemini 按第 11 条跑。

**Java 版**：开局的生命周期（就绪时刻作意图键、没打成的三条退回、成局事务里绑定）、整池配对与撤离线单、切阶段等对局落定、到期裁决的比分与上游检查、切阶段时重读阶段、助威开打即关与预测锁整个系列赛，以及总览、积分榜填 `cheer_window_open`（D28，与助威入口共用一个判定），记为待办，见 Java 仓 `PARITY.md`。客户端两版共用，第 7 条不用 Java 版做。

#### 锦标赛按 DAU 1 亿复审（2026-12-21，Claude）：分批推进、热点拆分与水平扩展

负责人 12-21 再次要求：查出的问题现在修；数据强一致、代码可读、可水平扩展；先按最标准的定，不等压测；流程、设计、分析和没想到的方案都写进文档。这一轮先把整条锦标赛路径又读了一遍，查出 D24–D27（已并进「第四轮补齐」第 2 条的表）；再按容量模型的 S3 档（DAU 1 亿、同时在线 2000 万，见 [capacity-model-hok-scale.md](capacity-model-hok-scale.md)）逐个事务、逐次读看全服规模下还成不成立，查出下面这些，全部在代码里改掉了。玩家看得见的变化见[群仙问道赛 v1](../planning/season-team-tournament-v1.md) 9.11。**本节的改动都没有编译、没有运行，待 Gemini 验证（命令见第 10 条）。**

**1. 需求分析：全服规模下过不去的地方**

| 编号 | 原来的做法 | 规模（S3） | 后果 |
|---|---|---|---|
| C1 | 报名截止时，一个事务把全部草稿队转已报名或作废 | 草稿队可达上百万支 | 超出 TiDB 单事务上限（默认 100 MB）或超时，推进永远失败，赛季卡在报名期 |
| C2 | 切淘汰赛时，一个事务锁住全部已报名队，给全部队定名次 | 已报名队上百万支 | 同 C1；锁住期间全服的挂单、备战都在等 |
| C3 | 结算时，一个事务给全部成员、助威者、竞猜者发奖 | 几千万行 | 同 C1 |
| C4 | 单场预测在战果事务里一条 UPDATE 改完整场 | 一场决赛几百万条预测 | 战果事务太大，提交不了，决赛结果落不了库 |
| C5 | 预测锁对局行，每次再 COUNT 两边人数 | 决赛开打前几分钟几百万人预测 | 全排在一行锁上，还挡住双方备战与战果落定；COUNT 随人数线性涨 |
| C6 | 助威数记在战队行上 | 热门战队 | 战队行成热点，挡住队长改阵容、备战 |
| C7 | 积分榜、竞猜榜每次读整季再排序；对阵树的预测人数每次 GROUP BY 整季预测 | 上百万支队、几千万条预测 | 每次请求的读量随全服规模涨 |
| C8 | 海选配对每次 COUNT 全部已报名队；总览、积分榜每次 COUNT 已报名队数；总览的精选观战整片排序 | 同上 | 同上 |

**2. 切阶段与结算分批做**（C1–C3；`go/match/internal/authority/tournament_scale.go`）

- 原则：翻阶段的事务只做有界的事，其余交给驱动分批。每批一个事务、至多 500 行（`tournamentSweepBatchSize`）；每拍每种至多 20 批（`tournamentSweepBatchesPerCall`），各种合计不超过 4 秒（`tournamentAdvanceBudget`），每种至少做一批（12-22 修订 D39：原先没有时间预算，写的是「一拍的活在驱动 10 秒的超时之内做得完」，积压时做不到，还会把同一拍后面几步的时间吃光）。每批锁赛季行读进度 → 处理一批 → 写回进度；副本崩了、驱动换了副本，下一拍从库里的进度接着做；定时驱动与 GM 推进同时跑，也只有一个生效。
- 切海选：翻阶段只改赛季行。`sweepTournamentDraftSquads` 分批处理草稿队：人数够出战的转已报名（报名时刻记海选开始时刻，与分到哪一批无关；算名次序键；已报名队数加一），不够的作废，各自待应答的邀请过期。草稿队的加人、退队、应邀、报名只在报名期做，翻阶段以后不会再变。扫完才切淘汰赛。
- 切淘汰赛：翻阶段的事务锁赛季 → 锁全部配对闸（第 4 条）→ 确认没有就绪或在打的海选对局 → 按名次序取前至多 16 支达标队排对阵树 → 赛季行 `knockout_ranked_count` 记成对阵树规模。其余由 `sweepTournamentKnockoutRanks` 分批：先按名次序锁住这一批队，关一批海选与热身没成局的等待单（`UPDATE … LIMIT`），再给这批对阵树以外的已报名队定名次（12-22 修订 D36：原先先关单、后锁队，与别处的锁序相反）：打满保底场次的接着往下排（种子与名次同号，`FinalRankWithoutKnockout`），没打满的出局、不定名次。配对闸已挡住新的海选对局，成绩不会再变，一批批排和一次排完结果相同。扫完才结算。
- 等着定名次的队（淘汰赛期仍是已报名、种子为 0）：备战、助威、各处视图一律按已出局处理（`tournamentSquadAwaitingRank`），扫到之前和之后看起来一样。
- 结算：`beginTournamentSettlement` 单独一个事务开工：锁赛季 → 锁全部观赛闸（第 4 条）→ 确认淘汰赛对局都已落定 → `settle_step` 翻到 1。此后不会再落新的助威与预测，此前落的全都看得见。驱动先把开工前最后落的预测结算完，再由 `settleTournamentSeasonBatch` 分三步发奖：成员名次奖与参与奖 → 助威了四强的纪念礼 → 命中够数的神机竞猜礼。每步按玩家 ID 升序一批 500 人，`settle_cursor_player_id` 记游标，最后一批在同一事务里翻 SETTLED。奖励 ID 由驱动在事务外按批预分配（事务内不调 RPC），没用完的作废；奖励行主键 `(season_id, player_id, tier_kind)` 加 `INSERT IGNORE`，重做一批不会重发。奖励行一落库就可领，不等整季结算完。
- 驱动在淘汰赛期每拍的顺序：定名次扫尾 → 到期裁决 → 打完的对局分批结算预测 → 能不能结算（决出冠军且季军战打完，或到了结算时刻）→ 开工 → 分批发奖。前一步没做完就返回，下一拍接着做。前三步每拍都跑，开工以后还没结算完的预测，下一拍先补完才发奖。
- GM 推进仍是调一次 `AdvanceTournamentSeason`：开发期的小赛季一拍做完，和原来一样。

**3. 热点计数拆成分片**（C5、C6、C8；表 `match_tournament_tally`）

- 助威数、预测两边人数、已报名队数都记在分片计数表里：每次加减落在「发起者玩家 ID 模 64」那一片，读时把 64 片求和。同一玩家改投时，一减一加落在同一片，片内不会减成负数。驱动批量转已报名的那几队，一批加一次，记在 0 号片。
- 计数与对应的明细（助威行、预测行、报名）在同一事务里改，和明细严格一致；发奖、判定只看明细，不看计数。
- 主键以片号打头 `(shard_id, season_id, tally_kind, subject_id)`：读的时候按主键逐片点查（`shard_id IN (0..63)` 加对象 ID 列表，走批量点查），不按 `season_id` 扫整张表；写入按片号预切成 16 段、禁止合并（第 6 条）。
- 预测事务里计数放在最后写，锁占得最短。
- 战队行删掉 `cheer_count`（字段号 15 保留不再用）。预测不再锁对局行（第 5 条）。
- 总览与积分榜上的计数走副本内一秒缓存（`tournamentTallyCache`，挂在 `Store.tournamentTallies`）：一个对象要 64 片点查，一页积分榜连同对阵树几十个对象就是几千次点查，全压在计数表那 16 个 Region 上；决赛前几百万人刷对阵树、报名期人数不够的队员每分钟重拉总览时，会成读热点。计数只给人看，晚一两秒可以接受：过期时先到的那次请求把旧值续一个周期再回库，其余照旧值返回，所以同一对象每个副本每秒至多回库一次，读量随副本数涨，不随请求数涨（12-22 修订 D40：原先过期那一刻正在读的请求会一起回库，这句话并不成立；头一回读没有旧值可用，同时到的几次仍各自回库）。助威、预测、报名、改阵容这些写路径的回包仍在事务里读最新值，玩家看到的计数总算进了自己刚投的那一票。缓存最多记 10 万个对象，超了先清过期的，仍超就整个清空。仓里同类的做法是论剑「问道名局」的 5 秒缓存（`ranked.go` 的 `rankedFeaturedCache`）。

**4. 闸代替「锁全部」**（C2、C3；表 `match_tournament_gate`）

- 问题：切淘汰赛原来锁全部已报名队，为的是挡住并发的海选配对（配对要锁住两队才能把对局转就绪）；结算开工同样要挡住并发的助威与预测。上百万行的锁做不到。
- 做法：每季每种 256 条锁条。~~表里不存行。悲观事务按主键点查 `FOR UPDATE`，行不存在也锁住这个键（TiDB 悲观事务的行为，应邀锁本人成员行同样靠它）。~~ **2026-12-22 更正：闸行必须真实存在。** 本库读已提交，TiDB 点查不存在的行什么都不锁（那只在可重复读下成立），原来这两种闸谁也没挡住谁。现在闸行第一次用到时插上、之后不删（`lockRowTx`，`go/match/internal/authority/row_lock.go`）；应邀入队改成先锁本人的角色护栏行。依据见 [horizontal-scale-logical-db.md](horizontal-scale-logical-db.md) §8.7「锁不存在的行等于没锁」。两种闸：
  - 配对闸：海选配对按两队里较小的 squad_id、海选挂单与热身登记按本队 ID，锁一条再重读阶段；切淘汰赛锁全部 256 条再翻阶段。
  - 观赛闸：助威、预测按本人玩家 ID 锁一条，再重读阶段与结算进度；结算开工锁全部 256 条再翻 `settle_step`。
- 为什么对：翻的一方要拿到全部 256 条，正在做的各持一条，翻的一方等它们提交；翻的一方提交以后，新来的锁住自己那一条再读，读到的是新状态（READ-COMMITTED 下每条语句读最新提交），就不做了。
- 全锁一季每种只做一次，两条语句：一条多行 `INSERT … ON DUPLICATE KEY UPDATE` 把没用过的条补齐，一条范围读 `FOR UPDATE` 全锁上。只锁一条的事务拿到自己那条以后不再要别的闸，不成环。（2026-12-22 前这里写的理由是「范围读锁不住不存在的键」，闸行真实存在以后不再是理由。）
- 主键以条号打头 `(stripe_id, season_id, gate_kind)`，按条号预切成 16 段、禁止合并（第 6 条），锁请求分到 16 个 Region。

**5. 预测、神机问道榜与积分榜**（C4、C5、C7）

- 预测只读对局行、不锁：读到未开战时这一局还没打，猜不到结果；对局转就绪、开打与这次读之间至多差一个事务的工夫，这次读就是预测的生效时刻。锁对局行会让决赛前几百万人排成一队，还挡住双方备战与战果落定。
- 锁住本人这场的预测行以后，已结算的（`result_state` 不为 0）不再改投，回 `ErrTournamentPredictionClosed`：对局行没锁，读到未开战以后它可能刚被到期裁决、当拍结算，改了选的队，命中与否还是旧的。
- 单场结算挪出战果事务：驱动按场分批（预测表索引改成 `(season_id, match_id, result_state)`），命中的给竞猜者行加命中与积分，重算榜单键。战果先落定，榜单按批跟上（每拍每场至多 1 万条，见第 8 条）。双方都缺席判负（没有胜者）的对局不结算预测。
- 新表 `match_tournament_predictor`，每个竞猜者一行：`board_key = PredictionBoardKey(积分, 命中场数, 最后一次命中的时刻, 报名开始)`，查榜按索引 `(season_id, board_key, player_id)` 读前 50 行。我的名次只在前 50 名里数，之外记 0（客户端显示「未上榜」）。
- 最后一次命中的时刻取命中那场对局的 `finished_ms`（几场取最大），不取结算批次的时刻：不然同分同命中的两人谁在前，要看驱动先结算哪一批。
- 积分榜：战队行加 `standings_key`，把海选名次序（积分降序 → 胜场降序 → 平局降序 → 锁定报名时刻升序）编成一个升序的 uint64（`tournament.StandingsKey`），同键再按 `squad_id` 升序；索引改成 `(season_id, state, standings_key, squad_id)`，海选成绩每变一次在同一事务里重算。积分、胜、平各占 8 位，所以加载配置时校验「海选最多场次 × 每场最多积分 ≤ 255」，超了 `Catalog.Build` 拒绝加载，不让名次静默算错（现行 6 场 × 3 分 = 18）。
  - 报名期与海选期：已报名的队顺着索引翻页，最多列到第 10000 名（OFFSET 越往后读得越多）；页码封顶，防 `(page-1)*pageSize` 溢出绕回前面的页。
  - 淘汰赛期以后：对阵树里的队（至多 16 支）在前；对阵树以外定了名次的队，名次从对阵树规模往下连号，按 `final_rank BETWEEN` 直接取这一页，不用 OFFSET。海选没打满保底场次的队不定名次、不上榜，玩家在「我的战队」里仍看得到自己的队。
  - 原来排名次的 `tournament.SortStandings` 删掉了：线上不再用它，单测改成直接核对名次序键。
- 配对复核「全服已报名是否不超过 4 队」只数到 5（`SELECT COUNT(*) FROM (SELECT 1 … LIMIT 5)`），不为它数整季。总览的精选观战拆成两条有界查询：在打的淘汰赛局，不足 10 场再从在打的海选局里补（按对局号倒序取；对局号是打散的永久 ID，不代表开打先后，等于随取几场）。

**6. 两张热表预切**（`go/match/internal/authority/table_placement.go`）

- 计数表与闸表首列是片号、条号（0..63、0..255），不是打散 ID，按 `i×2^59` 切会全落在第一段。所以 `presplitTables` 里给它们带上片数，按片号等分成 16 段（`shardCuts`），同样设 `merge_option=deny`。登记见 [horizontal-scale-logical-db.md](horizontal-scale-logical-db.md) §8.7「做法」第 4 条。
- 以 `season_id` 打头、后面跟打散玩家 ID 的表（预测、竞猜者、助威、奖励）照 §8.7 的结论不处理：一个赛季内写入均匀。

**7. 锁序**（改动时照此加锁；`tournament_launch.go` 文件头已同步）

- **玩家护栏行最先**（12-22 补，D32）：玩家的每笔写入第一步锁本人那一行；邀请连对方一起锁，按玩家 ID 升序；成局侧锁全部参战者。
- 其后成局侧（意图与成局 → 票）；再往后 赛季 → 闸（配对闸或观赛闸，同一事务只锁一种）→ 战队（squad_id 升序）→ 对局（match_id 升序）→ 小局 → 预测行或助威行 → 竞猜者行 → 计数分片（同一事务两片时先 A 后 B）。
- 注销收尾（`tournament_purge.go`，12-22 补，D36、D37；12-25 起分两步提交，次序不变）也照这个次序：赛季 → 战队 → 其余。只有对局行上的 MVP 名字放在成员行之后清：战果先锁成员行读名字、再写对局行，两边都从成员行开始，谁先谁后都不会留下他的名字。
- 助威、预测、挂单、备战都不锁赛季行（只读）。单场预测结算：预测行 → 竞猜者行，与预测路径同向。
- 结算发奖（12-25 补）：赛季 → 助威行或竞猜者行 → 奖励行。注销收尾也是先删前两种、再删奖励，同向。
- 切淘汰赛与结算开工：赛季 → 全部闸 → 战队或对局，与只锁一条闸的事务同向，不会互等成环。
- **一条语句锁一批战队的，要和逐支锁两支的先排开**（12-22 补）：切淘汰赛、到期裁决和两个分批扫尾，都用一条语句锁一批战队。TiDB 按 Region 并行拿锁，先拿哪一支不由我们定，加 `ORDER BY` 也没用。这时别的事务逐支锁其中两支，就可能各拿一支、互相等。所以要锁两支战队的事务都先和它们排开：
  - 淘汰赛结果、局间开局：先锁赛季行。
  - 海选配对：先锁一条配对闸。
  - 海选结果：两样都不锁。但它那一场还在打，阶段就切不走，而海选期间成批锁的只有草稿队。
  - 热身的配对和结果：跟谁都排不开，又从不改战队行，所以只普通读、不锁（`tournamentMatchSquadsTx`）。有人退队或队伍解散，会在同一个事务里关掉本队的热身等待单；锁住两张等待单、复核状态与版本就够了。用例 `TestTournamentWarmupDoesNotWaitForSquadLocks`。
  - 规则本身和全仓的清点见[横向扩展设计](horizontal-scale-logical-db.md) §8.7「一条语句改一批行」。

**8. 容量估算**（按 S3 推，没有压测，数字都是假设）

- 一个键上的悲观锁事务一次占几毫秒（加锁加两阶段提交），按每个键每秒 100–300 个事务估。
- 决赛开打前的预测：假设同时在线的 10%（200 万人）在开打前 10 分钟内预测，约每秒 3300 次。全押一边时每片每秒约 50 次；观赛闸每条每秒约 13 次。热门战队的助威同理。闸要拿到事务结束，计数片放在最后写、只占提交那一下：一个事务十几毫秒，一条闸每秒能过 70–100 个，离 13 还远（12-22 补）。
- 海选配对即使每秒几千对，分到 256 条配对闸上，每条每秒十几次。
- Region：两张表各 16 段；单个 Region 的写入按每秒 1000–3000 个事务估（假设），各能扛 16 倍。
- 分批：一批 500 行，带冻结邮件文案的奖励行也不过 1 MB 上下，远低于 TiDB 单事务上限。一批用几条多行语句写完，约几十毫秒；逐行改的话五百次往返要一两秒，4 秒的预算里做不了几批（12-22 改）。每拍每种至多 1 万行、5 秒一拍，即每秒至多 2000 行：100 万支草稿队约 8 分钟扫完；千万级的成员、助威、竞猜者发奖要几个小时，奖励行一落库就可领，早结算的人早拿到。单场预测每拍每场 1 万条，一场决赛 200 万条预测约 17 分钟结算完，整季结算等它。要更快就调大这两个常数，或按玩家 ID 分片让多个副本一起发（现在驱动同一时刻只在一个副本上跑）。
- 读：积分榜一页、竞猜榜前 50、对阵树至多 16 场，都与全服规模无关；计数读走副本内一秒缓存。

**9. 否决的做法**

- **计数放 Redis**：和明细不在一个事务里，崩在中间就对不上，还要另做对账。
- **每次读都实时 COUNT 明细**（原做法）：读量随全服规模涨。
- **计数按对象打头 `(season_id, tally_kind, subject_id, shard_id)`**：一个对象的 64 片挨在一起，读是一次范围扫；但一场决赛的写全落在一个 Region 上，要等按负载分裂才摊开。片号打头的写入从开服起就分在 16 个 Region，读的代价用一秒缓存抵掉。
- **只加缓存、不分片**：写还是挤在一行锁上。
- **积分榜、竞猜榜存快照表，定时重算**：快照要整季重算，晚、贵，还要处理重算期间的读；按索引读一页就够了。
- **排名交给排行榜服务**：多一个服务的一致性与对账；排的是本库的行，索引就是排名。
- **生成列算名次序键**：键里要用赛季行的报名开始时刻，生成列引用不了别的表；应用层在同一事务里算，与成绩一致。
- ~~**闸存成真实的行**：要预先插入，换季要补；不存行的点查锁更简单，效果相同。~~（2026-12-22 推翻：不存行就没有锁，见第 4 条的更正。不用预先插入，第一次用到时插。）
- **按时间留宽限（翻阶段后等几秒再做）代替闸**：时钟和事务时长都没有上界保证，仍可能漏。
- **发神机竞猜礼之前再查一遍有没有漏结算的预测**：观赛闸挡住了开工以后的新预测，开工后那一遍结算完就不会再有。
- **切淘汰赛照旧锁全部已报名队**：上百万行的锁做不到（C2）。

**10. 交 Gemini 的命令**（12-22 起以「锦标赛第四次复读」第 8 条的完整清单为准，这里留作记录，「红了怎么分」仍可用）

本节改了 `proto/match/match_authority.proto`：新表 `match_tournament_tally`、`match_tournament_gate`、`match_tournament_predictor`；战队表删 `cheer_count`、加 `standings_key`、改索引；赛季表加三列；预测表改索引。没有新方法、没有新 tip 码。（12-21 修订：之后又改了客户端可见的 `proto/match/match_service.proto`，`TournamentSeasonView` 加 `cheer_window_open = 34`（D28，见「第四轮补齐」第 2 条），客户端要重生成，见下面客户端那几步。12-21 再修订：D29–D31 又在 `UiText_Ui.xlsx` 加了客户端文案 `UI_TOURNAMENT_0317`，客户端编译要它，所以先导表。）

```powershell
dev.bat gen
```

导表：生成客户端的 `UiTextIds.UI_TOURNAMENT_0317`（导表器把 `UiTextIds.cs` 同步进 `mmorpg-client/Assets/Scripts/Localization/Generated`）。`dev.bat gen` 顺带重生成 proto，下一步再跑一次无妨。

```powershell
pwsh -File tools/scripts/dev_tools.ps1 -Command proto-gen-run
```

预期退出码 0；`go/proto/match/match_authority.pb.go`、`match_service.pb.go` 有变化；`proto/message_id.txt` 不变。然后在同级 `mmorpg-client` 里依次跑（`docs/rules/proto-and-tables.md` §2）：

```powershell
pwsh -File tools/gen_proto.ps1
```

```powershell
pwsh -File tools/gen_messageids.ps1
```

```powershell
pwsh -File tools/client_compile_check.ps1
```

预期生成的 `TournamentSeasonView` 有 `CheerWindowOpen`、`UiTextIds` 有 `UI_TOURNAMENT_0317`，编译检查通过。在 Unity 的 Test Runner 里跑 EditMode `TournamentUiModelTests`，应全过（D28 的 `CanCheer` 断言在里面）。回到本仓：

```powershell
Push-Location go/match; go build ./...; if ($LASTEXITCODE -eq 0) { go vet ./internal/logic/ ./internal/authority/ ./internal/tournament/ }; if ($LASTEXITCODE -eq 0) { go test -count=1 ./internal/logic/ ./internal/authority/ ./internal/tournament/ ./internal/svc/ }; "== match exit=$LASTEXITCODE"; Pop-Location
```

预期 `== match exit=0`。本节的纯函数用例：`tournament` 包的 `TestStandingsOrderAndDrawTieBreaker`、`TestStandingsKeyOrder`、`TestPredictionBoardKeyOrdersTheBoard`、`TestBuildRejectsQualifierPointsThatOverflowTheStandingsKey`；`authority` 包的 `TestTournamentTallyCacheReadsEachSubjectOncePerSecond`、`TestHotTablePlacementMatchesTableProtos`。

```powershell
Push-Location go/match; $env:MATCH_IT_TIDB='127.0.0.1:<端口>'; $env:MATCH_IT_REQUIRE_TIDB='1'; go test -count=1 -timeout 60m ./internal/authority/; "== match tidb exit=$LASTEXITCODE"; Remove-Item Env:MATCH_IT_TIDB, Env:MATCH_IT_REQUIRE_TIDB; Pop-Location
```

预期 `== match tidb exit=0`。本节的真库用例：

- `TestTournamentSweepsRanksAndSettlesAcrossBatches`：一批 2 行，18 支队跨批定名次，第一拍发不完奖、第二拍发完翻 SETTLED。
- `TestTournamentPredictionTalliesSettleAndRankTheBoard`：分片计数与改投、驱动结算预测、榜单顺序与我的名次、已结算的不能改投。
- `TestTournamentAdvanceSeedsOnlySquadsThatPlayedTheMinimum`：期望改了，没打满的队不上榜。
- `TestTiDBHotTablePlacement`：设 deny 的表随清单多了两张。
- `TestTournamentCheerClosesOnceTheKnockoutStarts`（D28、D29 加了断言）：总览与积分榜的 `cheer_window_open` 开打前为真、总开关关着时为假、开打后为假。

「第四轮补齐」的真库用例也要全过：切阶段、结算、预测都换了实现。

```powershell
Push-Location robot; go mod vendor; go build ./...; if ($LASTEXITCODE -eq 0) { go test -count=1 ./... }; if ($LASTEXITCODE -eq 0) { go build -o robot.exe . }; "== robot exit=$LASTEXITCODE"; Pop-Location
```

预期 `== robot exit=0`。`go mod vendor` 同时把新字段带进 `robot/vendor/proto/match/match_service.pb.go`；整季冒烟用到 `GetCheerWindowOpen`（D31 之后补的三处核对），不先 vendor 编不过。

起服之前停服，删掉本机的 `mmorpg_match` 库，让起服脚本重建：战队表、预测表的索引列变了，迁移会报 `FindingIndexColumnsMismatch` 拒绝启动（游戏未上线，数据可以清）。然后按「第三轮补齐」第 8 条从 `build_and_start_game.ps1` 往下跑两个锦标赛场景，再跑整个门禁，预期与「第四轮补齐」第 11 条相同。

**红了怎么分**：

- 编译错在 `MatchTournamentGateRecord`、`StandingsKey`、`SettleStep`、`CheerWindowOpen` 这类名字上：proto 没生成（客户端报 `CheerWindowOpen` 就是客户端那三步没跑）。客户端报 `UI_TOURNAMENT_0317`：第一步导表没跑。
- 真库用例红：把用例名和首个失败断言交回，断言里的中文说明写明了它守的规则。
- 冒烟卡在切阶段或结算：看 match 日志里 `[tournament] driver` 开头的行。
- 都交回 Claude，附失败行和对应进程日志的那几行。

**11. 已做的只读检查**（Claude，都不起服、不编译）

- `gofmt -l`：本节改动、新增的 Go 文件都干净。没有编译器可用，逐个核过改动文件的 import 都还在用；删掉的 `SortStandings`、`StandingEntry` 全仓没有残留引用。
- `check_log_text_english.py`：通过。`check_go_format.py`：OK（3357 个文件）。
- `check_commit_completeness.py`：仍报别的窗口留下的 8 处 `robot/vendor` 过期副本，与本节无关；第 10 条 robot 那一步先跑 `go mod vendor` 就消掉。
- `gen_docs_index.py`：误把它当成有 `--help` 调了一次，它直接重生成了 `docs/README.md`，多出别的窗口新加的三篇文档的索引行（生成物，内容正确，留着）；之后 `--check` 通过。`check_docs_repo_paths.py`：通过（665 个文件）。
- `git diff --check`：干净。换行符按字节数核过：Go、proto、文档都是 LF。
- 新用例与改过的用例逐条对照代码核了期望值；推进驱动的每拍顺序、开工后漏结算的预测下一拍先补完、GM 推进小赛季一拍做完，都按代码走了一遍。
- 没有编译、没有跑测试。本节没有改 C++、robot 与客户端，两项 C++ 预检与 `smoke_gate.tests.ps1` 没有重跑。
- 12-21 父会话要求当场修掉总览卡的「去选队助威」（D28）：改了 `match_service.proto`、`tournament.go`、`tournament_launch_test.go` 与客户端三个 C# 文件。逐个核了 `tournamentCheerWindowOpenTx` 的三个调用点都在 `*sql.Tx` 事务里、`err` 已声明；全仓没有 `CheerOpen` 的残留引用，测试文件因此不再用到的 `using System.Collections.Generic` 已删。客户端三个文件的 CRLF 行数与编辑前相同（1、1、0）。预检：`gofmt -l` 干净；`check_go_format.py` OK（3357 个文件）；`check_log_text_english.py` 通过；`check_commit_completeness.py` 仍只报别的窗口留下的那 8 处 `robot/vendor` 过期副本（proto 生成以后 `robot/vendor/proto/match/match_service.pb.go` 也会过期，第 10 条 robot 那一步的 `go mod vendor` 一并消掉）；`gen_docs_index.py --check` 是最新的；`check_docs_repo_paths.py` 通过（665 个文件）；三个仓的 `git diff --check` 都干净。没有编译、没有跑测试。
- 12-21 复核 D28 时又查出 D29–D31（见「第四轮补齐」第 2 条），已改：`tournament.go`、`tournament_launch_test.go`、`match_service.proto` 的字段注释、`robot/tournament_season_smoke_scenario.go`，客户端 `TournamentWindow.cs`、`TournamentUiRoot.cs`，`UiText_Ui.xlsx` 加 `UI_TOURNAMENT_0317`（新脚本 `tournament_cheer_closed_text_xlsx_patch.py` 已执行，改前备份在共享笔记目录 `smoke-gate-7B-UiText_Ui-before-cheer-closed-patch.xlsx`）。`tournamentCheerWindowOpenTx` 的三个调用点都改成了 `s.` 开头，没有漏的；新断言用的 `ErrTournamentNotOpen`、`SwapTournamentCatalog`、`tournament.Build` 核过签名，测完换回原目录。预检：`gofmt -l` 干净；`check_go_format.py` OK（3360 个文件）；`check_log_text_english.py` 通过；`check_commit_completeness.py` 仍只报那 8 处 `robot/vendor` 过期副本；`gen_docs_index.py --check` 最新；`check_docs_repo_paths.py` 通过（665 个文件）；服务端仓、客户端仓、Java 仓 `PARITY.md` 的 `git diff --check` 都干净；换行符按字节数核过，客户端两个文件的 CRLF 行数与改前相同（各 1 行）。没有编译、没有跑测试。

**12. 没验证的**

- ~~TiDB 悲观事务对不存在的键加点查锁：闸与应邀都靠它，真库用例只走单线程，没有并发覆盖。~~（2026-12-22：查源码证实读已提交下不成立，已改；补了两条并发真库用例 `TestTournamentTiDBGatesReallyExclude`、`TestTournamentTiDBAcceptingTwoInvitesAtOnceJoinsOneSquad`，还没有跑过。）
- 锁全部 256 条闸（一条多行插入加一条范围加锁读）的耗时，计数读是否真走了批量点查：没有 EXPLAIN 记录。
- 第 8 条的容量数字全是估算。

**Java 版**：分批推进、分片计数与展示缓存、两种闸、预测不锁对局行与驱动结算、竞猜者表与榜单键、名次序键与配置校验，记为待办，见 Java 仓 `PARITY.md`。客户端两版共用，本节原先没有改客户端；12-21 D28 改的客户端两版都不用再做，Java 版要在总览、积分榜的赛季视图里填 `cheer_window_open`，与助威入口共用一个判定。

#### 锦标赛第四次复读（2026-12-22，Claude，Opus 5.6）：写入先锁护栏、配对不饿死、观战不随观众数放大

负责人 12-22 再次要求：查出的问题现在修，按最标准的做法定，数据强一致、代码可读、可水平扩展，流程和没想到的方案都写进文档。这一轮换成 Opus 5.6（前三轮是 Opus 5.5），把锦标赛的服务端与客户端代码从头再读了一遍。

**先更正一句话：12-21 交付时说的「锦标赛没有已知的未修缺陷」不对。** 两种闸在读已提交下其实并不互斥、同一个人同时应两队的邀请会互等，这两处是别的窗口 12-22 查出并改掉的（[horizontal-scale-logical-db.md](horizontal-scale-logical-db.md) §8.7「锁不存在的行等于没锁」）；其余见第 3 条，是这一轮查出的，全部在代码里改掉了。玩家看得见的变化见[群仙问道赛 v1](../planning/season-team-tournament-v1.md) 9.12。**没有编译、没有运行，待 Gemini 验证；命令以本节第 8 条为准，前两节的清单不用再单跑。**

**1. 需求分析：这一轮拿哪几个问题去读**

对着每个事务、每次读，逐条问：

1. 玩家注销或换了主人以后，还有没有写得进去的路？（数据强一致）
2. 每个事务的加锁次序是不是同一个？（死锁）
3. 活干不完时，谁会一直轮不到？（饿死）
4. 读写量跟着什么涨：副本数，还是观众数？（水平扩展）
5. 数据库出错时，是报错，还是回一份残缺的「成功」？

客户端只问一个：屏幕上的数据是不是这一季、这一场的。

**2. 现在的流程**

- **玩家的一笔写入**（建队、邀请、应邀、退队与踢人、换阵、报名、助威、就绪、领奖、换队徽、热身、预测、禁灵脉，共 13 个入口）：
  1. gRPC 入口核对「这个连接还是不是这个角色的主人」，这一步不锁任何东西；
  2. 开事务，第一步锁本人的护栏副本行（`lockActor`）。角色已注销、换了主人，在这里拒掉；
  3. 需要时锁一条闸，再重读赛季阶段；
  4. 锁战队、对局、本人的明细行，改数据；
  5. 热点的分片计数放在最后。
- **注销收尾**（`tournament_purge.go`；12-25 改成两步，原因见 [account-deletion.md](account-deletion.md) §6.1 末尾）：注销先在护栏行立墓碑，所以上面第 2 步之后不会再有他的写入。
  1. 他在队里的赛季逐季做，一批最多 33 季：锁赛季行 → 锁他的战队，退队或交出队长 → 清成员行上的名字 → 清冠军名册与总决赛 MVP。
  2. 剩下的一条语句管全部赛季：再清一遍总决赛 MVP → 删助威、竞猜 → 清对局行上的 MVP 名字 → 删奖励与收到的邀请。
- **驱动的一拍**（每 5 秒一次，全程共用 10 秒超时）：推进赛季，合计至多 4 秒，每种活至少做一批 → 释放超时没开出局的就绪 → 开到点的 BO3 下一局 → 撤离线的等待单 → 整池配海选 → 整池配热身。
- **观战喝彩**：占本人的冷却键 → 进本副本这一场正在攒的一批 → 100 毫秒后查名字、一段 Lua 写完、读回近况 → 这一批的人一起得到应答。轮询只读本副本的 1 秒缓存。细节见 [localization-ui-text-system.md](localization-ui-text-system.md) §8.5。

**3. 查出并修掉的问题**（接「第四轮补齐」的 D31 往下编）

服务端：

| 编号 | 问题 | 后果 | 改法 |
|---|---|---|---|
| D32 | 玩家的写入只在入口核过归属，事务里不锁护栏行 | 入口核过之后注销收尾提交，这笔写入再提交：名册、助威、预测里又多出一个已注销的人 | 13 个入口的事务第一步都锁本人的护栏行，墓碑在就拒。`TestTournamentPlayerWritesLockTheFenceFirst` 扫源码守着：以后新加的写入口忘了锁，单测就红 |
| D33 | 邀请不核对方 | 不存在或已注销的玩家也能被邀请，写进一行没人会处理的邀请 | `InviteTournamentMember` 用 `captureChallengeOriginals` 按玩家 ID 升序锁两人的护栏行；对方不在就回 `kTeamPlayerNotFound`（客户端显示「未找到匹配的道友」；复用组队的提示码，没有新增） |
| D34 | 一个人待应答的邀请没有上限，总览只列最新 20 张 | 谁都能往他名下堆邀请，把真正想应的那张挤出列表，他再也看不见 | 上限 20（`tournamentPendingInviteCap`，与列表同一个常量），满了回「对方待处理的邀请过多」（`kTeamInviteLimit`）。在对方的护栏锁之下数，几个队长同时邀也数得准；过期的不算，同一队重邀不占新名额 |
| D35 | 注销收尾只清名字，不处理他的位置 | 草稿队里留下一个不在了的人白占名额，他要是队长，这队再没人能邀人、报名；已报名的队走了队长，没人能按开始、换阵、禁灵脉，整季一路判负 | `leaveTournamentSquadOnPurgeTx`：草稿队按退队处理（腾名额、交队长，走的是最后一人就解散并放出队名）；已报名的队把队长交给名单里排最前、还没注销的队友，人数不变（12-25 改：原来看名字空不空，没查到名字的队友会被当成已注销）。与退队、踢人共用 `removeTournamentDraftMemberTx` |
| D36 | 两处锁序和别处相反：切淘汰赛的扫尾先锁对局再锁战队；注销收尾先改竞猜、对局再锁赛季 | 和按「赛季 → 战队 → 对局」走的事务互等，TiDB 回滚一方：战果晚落、注销重来 | 全部改成同一个次序（「锦标赛按 DAU 1 亿复审」第 7 条，已更正）。推进对阵树时锁完对局又锁一遍赛季的那句也删了：调用方早已锁着，留着只会让人以为可以反着锁 |
| D37 | 战果写 MVP 名字与注销清名字抢跑：MVP 在热身期间换了队时，两边锁不到同一支队 | 战果读到旧名字，注销清完以后它又把旧名字写回对局行，已注销的人名字永远留着 | 战果读 MVP 名字时锁他的成员行；注销先清成员行、最后清对局行。战果要么先写完、随后被清掉，要么读到空名字、写成「#编号」 |
| D38 | 配对每次只看号最小的 100 张等待单，而对局号是打散的永久 ID，与挂单先后无关 | 池子超过 100 张以后，号大的单一直没人看；「先挂的先配」也并不成立；互相点名约热身的两队可能谁也不在对方那 100 张里 | 给一支队配：从它自己的号往后读，到头绕回来。驱动整池配：从随机的号读起。点名约它的、它点名的，另外按队号补读（`waitingTournamentEntries`）。两张单留哪一张，按挂单时刻 `scheduled_start_ms` 定，同时刻才比对局号 |
| D39 | 推进赛季没有时间预算，而驱动一拍的 10 秒是几步共用的 | 报名截止、切淘汰赛、结算那几天有积压时，推进这一步把 10 秒用完：卡住的开局没人释放、BO3 下一局不开、配对停摆 | 推进合计 4 秒（`tournamentAdvanceBudget`）；每种活每拍至少做一批，预算用完也往前走（`tournamentMayRunBatch`）。逐行改的几处换成一条语句改一批，一批从一两秒降到几十毫秒（估算） |
| D40 | 计数的展示缓存一过期，正在读它的请求一起回库 | 越热的战队，每过一秒同时回库的请求越多，每个都是 64 片点查，缓存在最该挡的时候没挡住 | 过期时先到的那次请求把旧值续一个周期再回库，其余照旧值返回（stale-while-revalidate）。头一回读没有旧值，同时到的几次各自回库，每个对象每个副本只有这一回 |
| D41 | 观战喝彩每条各写一次 Redis，每次轮询各读一次；冷却键和人气压在同一个槽；每条喝彩还查一次 TiDB「这是不是锦标赛的局」 | 读写量都跟着观众数涨，而一场的键全在一个槽上，加副本、加分片都分不开 | 写按副本攒批，读走 1 秒缓存，冷却键挪到玩家自己的槽，是不是锦标赛从建房原件读进房间事实缓存（`IsTournamentBattle` 已删）。见 [localization-ui-text-system.md](localization-ui-text-system.md) §8.5 |
| D42 | 观战交流的拉取同样每人每次读 Redis | 同上 | 同一份 1 秒缓存。发言有单房每秒 8 条的上限，写入不用改 |
| D43 | 淘汰赛判平比「剩余气血」时比的是气血点数，策划写的是百分比 | 气血上限高的一队天生占便宜：双方都剩一半，血厚的晋级 | 战斗结算带上人物与宝宝的气血上限（`BattleSettlementData.max_health = 58`、`BattlePetSettlementData.max_health = 5`），match 按各自的万分比相加（`extractKnockoutTieMetrics`） |
| D44 | 达标队不足 2 支、不办淘汰赛时，淘汰赛期助威仍然开着 | 没有四强可猜，投了也白投 | `tournamentCheerWindowOpenTx`：没有对阵树就不收 |
| D45 | 几处把「库查不成」当成「没有」：战报能不能公开回放、战前禁选同票时谁是队长 | 库抖一下，公开的战报回「没有这份战报」；开战少了队长标记，同票时队长说了不算，日志里都看不出来 | 错误向上返回：回放让客户端重试；开战按失败处理，走 D1、D2 的退回再开 |
| D46 | 多处循环读完没查 `rows.Err()` | 读到一半断了，把半张名单、半张榜当成完整结果返回，还算成功 | 逐处补查 |

客户端（两版服务端共用）：

| 编号 | 问题 | 后果 | 改法 |
|---|---|---|---|
| D47 | 换一场观战以后，上一场在途的喝彩应答照样生效 | 上一场的人气写进这一场，还提前放开这一场的「发送中」 | `TournamentClient` 每次清场把 `_cheerEpoch` 加一，对不上的应答丢掉 |
| D48 | 喝彩条和赛事窗口共用一条错误提示 | 喝彩点快了，赛事窗口里弹「操作过于频繁」，反过来也一样；后台轮询被限流也打扰玩家 | 喝彩条单独用 `SpectateCheerError`；后台轮询被挡住就等下一拍，不提示 |
| D49 | 服务端借用了组队、邮件的几个提示码，客户端没配文字 | 只显示笼统的「操作失败」 | `DescribeTip` 补上：有队员暂时无法开战、未找到匹配的道友、对方待处理的邀请过多、收件箱已满、服务内部错误 |
| D50 | 禁灵脉成功以后，用应答里的对局替换对阵树里那一场，而应答不带竞猜 | 本人投的票和两边人数当场变成 0，下次拉取才回来 | `WithUpdatedMatch` 沿用这一场现有的竞猜字段 |
| D51 | 列表页和总览的「前 5 强」不认手上那份榜单是哪一季、哪一页的；切到列表页时，有旧的就不重拉 | 看过往届或翻过页以后，往届的队伍顶着本季的标题，还亮着助威按钮；「前 5 强」显示的是第 21–25 名；对阵树还是上个阶段的 | `TopStandings` 只认本季第 1 页，`SelectedStandings` 只认所选赛季，对不上就当还没拉到，显示「正在拉取」和重试按钮；进列表页总要重拉。总览自动补拉时，同一份总览只补一次，免得被限流时原地反复拉 |
| D52 | 喝彩人气可能往回跳 | 两个副本各缓存 1 秒，下一次轮询落到另一个副本时答回来的可能略旧 | 人气只增不减，客户端取较大的那个 |
| D53 | 观战交流里自己那条由发送应答先到，拉取水位跟着跳过去 | 它前面别人刚发的几条再也拉不到 | 按序号插到该在的位置；水位只在中间没有空档时才前进（`BattleSpectateChatClient.AppendMessage`） |

另外改正了几处和实现对不上的注释。

**4. 思想分析：值得照搬的做法**

1. **写入量按副本数定，不按人数定。** 热点对象的写入先在副本里攒 100 毫秒，再一次写出：每场每秒的写入次数至多是「副本数 × 10」，来一千人还是一千万人都一样。发送者等到自己那一批写完才得到应答，没写成就是没写成，不会先答成功再丢。副本不因此变成有状态：进程里只有还没应答的那一批，停机时请求做完就空了，照样按 CPU 加减。
2. **键跟着谁走，要看谁在写它。** 冷却是每个玩家自己的，就放在玩家的槽上；人气和近期队列要一起改，才放在这一场的槽上。为了「一段 Lua 全搞定」把两者绑在一个槽，每次发送、连被冷却挡掉的那些，都压在同一个分片上。
3. **过期时让一个人去刷新，其余先用旧的。** 只设过期时间的缓存挡不住热点：越热，过期那一瞬间一起回源的人越多。旧值续一个周期，正好只放一个人过去，不用等待，也不用另起后台刷新。
4. **打散的号上做有界扫描，要从随机的地方开始、到头绕回来。** 永久 ID 是打散的，「按号取前 100」等于永远只看那 100 个。随机起点不用新列、不用新索引，多个副本同时扫也自然错开；要保证的只是每张单都有机会被看到。
5. **共用一个超时的几步，前面的要有预算，每种活至少做一批。** 只有预算，后面的活可能一批也轮不到；只有「至少一批」，前面的会把时间吃光。两条一起，积压时谁都在往前走。
6. **名额用一把本来就要拿的锁来数。** 邀请本来就要锁对方的护栏行，在这把锁下面 `COUNT` 就是准的，不用再建计数行，也不会少一个多一个。
7. **「每个写入口都要先锁」交给扫源码的单测守。** 漏锁编得过、测得过，只有恰好撞上注销时才出错，靠评审记不住。单测用语法树看每个带玩家参数的方法：第一次用到事务的那一句不是加锁，就报出方法名。
8. **判定要的数据由产生它的一方带出来。** 气血百分比要分母，战斗服结算时带上气血上限，match 不去查玩家档，也不按配置重算一遍（战斗里的加成它算不准）。
9. **人走了，位置也要有人接。** 注销不只是清名字：他占着的名额、握着的权限要一起交出去，否则留下的是一支动不了的队。帮主注销早就是交给继任者，战队照同一个规矩。

**5. 水平扩展与容量**（按 S3 推，没有压测，数字都是假设）

| 对象 | 原来 | 现在 |
|---|---|---|
| 一场的喝彩写入 | 每人每条一次；1000 万观众里 5% 每 5 秒发一条，就是每秒 10 万次，压在一个槽上（一个槽估计每秒 2 万次封顶） | 副本数 × 10 次；200 个副本是每秒 2000 次 |
| 一场的喝彩、交流读取 | 每人每 2–2.5 秒一次；1000 万观众是每秒 400 万次 | 每副本每秒一次 |
| 一个热门对象的计数读取 | 每秒过期时一起回库 | 每副本每秒一次 |
| 观赛闸 | （不变）助威与预测把自己那一条拿到事务结束：决赛前每秒约 3300 次，分到 256 条是每条约 13 次 | 一条每秒能过 70–100 个事务（一个事务十几毫秒），够用 |
| 邀请 | 不锁对方 | 每次多锁对方一行护栏；只有同时邀同一个人才会排队 |

副本照旧无状态。新加的进程内东西只有两种：最多 1 秒旧的展示缓存，和还没应答的喝彩批次；都不参与判定，丢了也不影响数据。

**6. 否决的做法**

- **喝彩改成推送**（经网关按场广播）：要新消息、网关白名单和两版实现；轮询读的是副本内缓存，加副本就能扛，没有必要。
- **人气拆成多片计数**：近期队列要一条递增的序号，客户端按它增量拉；拆开以后序号没有全局次序。攒批之后写入量已经和观众数无关，不用拆。
- **给一场的喝彩设总量上限，超了就丢**：人气条就不准了。
- **服务端按热度告诉客户端轮询间隔**：读的是缓存，现在用不上。
- **喝彩先答成功、后台再写**：进程一崩就丢，玩家却以为发出去了。
- **等待单加一列随机排序键，或按挂单时刻建索引**：前者要新列新索引；后者全服的新单都写在索引末尾，又是一个写热点。随机起点两样都不用。
- **配对时整池读进来再挑**：池子可能有几十万张。
- **推进赛季单独起一个驱动任务**：两个循环会同时改同一个赛季，还要各自抢租约；一个预算就够。
- **邀请上限另记一个计数**：要和邀请行对账，还要处理过期；锁内数一遍最多 20 行，便宜又准。
- **注销时把已报名的队员移出名单**：名单在报名时锁定，移走会让人数不够的队直接出局，连累队友。
- **注销后把整队作废**：同上，队友没有做错什么。
- **气血百分比由 match 按配置重算上限**：战斗里的加成、阵法、光环都会改上限，重算出来的不是那一局的真实值。
- **写入口靠一个统一的包装函数自动加锁**：有的入口要锁两个人（邀请），有的要在锁之后才知道锁谁；包装函数盖不住，看代码的人反而不知道锁在哪。写在每个函数第一行，加一条扫源码的单测。

**7. 用例**（都没有运行）

- 不用数据库：
  - `tournament_fence_test.go`：`TestTournamentPlayerWritesLockTheFenceFirst`（D32）。
  - `tournament_scale_test.go`：`TestTournamentTallyCacheReadsEachSubjectOncePerSecond` 加了「回库期间再读，拿到旧值、不再回库」（D40）；`TestTournamentBatchesStopWhenTheBudgetIsSpent`（D39）。
  - `TestExtractKnockoutTieMetricsFromBattleResult`（D43）。
  - miniredis：`tournament` 包 `TestSpectateCheerIsSharedAcrossReplicas`、`TestSpectateCheerBatchesConcurrentSends`、`TestSpectateCheerReportsRedisFailure`；`logic` 包 `TestTournamentSpectateCheerRejectsParticipants`、`TestTournamentSpectateCheerPollsShareOneRedisRead`、`TestSpectateChatPollsShareOneRedisRead`（D41、D42）。
- 真库（要 `MATCH_IT_TIDB`）：
  - `TestTournamentTiDBInviteChecksTheInviteeAndTheCap`（D32–D34）：对方不存在、已注销都被拒且不留行；第 21 张被拒；过期的不算；同一队重邀放行；已注销的队长写不进去。
  - `TestTournamentTiDBPurgeHandsTheSquadOver`（D35）：草稿队腾出名额、交出队长，最后一人注销就解散并放出队名；已报名的队把队长交给还没注销的队友，人数不变。
  - `TestTournamentTiDBPurgeTakesTheSeasonBeforeMatches`（D36）：和一个先锁赛季的事务同时跑，不死锁。
  - `TestTournamentTiDBResultWaitsForTheMvpsPurge`（D37）：MVP 已换到第三支队，注销先提交，战果里记的是「#编号」。
  - 12-25 补：`TestTournamentTiDBSettlementSkipsRemovedMembers`、`TestTournamentTiDBSettlementWaitsForSpectatorPurges`，结算不给已注销的人发奖。
  - `TestTournamentWaitingEntriesReachALargePool`（D38）：150 张单散在 63 位号段上，从任何一支队看都能绕回来；双向、单向点名都找得到；驱动随机读 40 次以内每张单都被看到过。
  - `TestTournamentAdvanceLoneSquadGetsNoPlacement` 加了断言：不办淘汰赛时助威关着，投了被拒（D44）。
  - 别的窗口 12-22 加的 `TestTournamentTiDBGatesReallyExclude`、`TestTournamentTiDBAcceptingTwoInvitesAtOnceJoinsOneSquad` 也在这里一起跑。
- C++：`turn_battle_engine_test` 的 `TurnBattleEngineTest.PetFinalStateGoesIntoOwnerSettlement`（D43，结算带气血上限）。
- 冒烟：整季冒烟的决赛第 1 局开打前加了一步 `S10-spectate`（`tournamentSmokeSpectate`）：观众喝一次彩、冷却里再喝一次被拒、拉一次，再发一句观战交流、拉一次。这两条路（D41、D42）的状态都在 match 私有 Redis，单测只跑过 miniredis；喝彩改成「一段 Lua 成批写这一场的槽、冷却键在玩家自己的槽」以后，真 Redis Cluster 上脚本能不能执行、键有没有跨槽，只有这一步能看出来。原先机器人没有一条冒烟走到观战喝彩和观战交流。
- 客户端 EditMode：`TournamentUiModelTests`（D51）、`TournamentClientTests`（D47–D50、D52）、`BattleSpectateChatClientTests`（D53）。
- 原有的真库用例里，凡是走应邀、报名的，夹具都先写一行真实的邀请再应邀（`joinTournamentTestSquad`）；要护栏行的改用 `nativeRoleStore`。

**8. 交 Gemini 的命令**（按顺序；前一步红了就停下，把首错交回 Claude。**2026-12-22 晚些时候起以「第六轮」第 11 条的清单为准**：又改了 `match_service.proto`、限流表和几个 Go 模块；这里的「红了怎么分」仍可用）

这一轮改了 `proto/battle/battle_data.proto`（客户端可见，两个新字段）。工作区里现有的生成物是 12-22 07:49 的，早于这次改动：**不先生成，go/match 编不过**，报 `GetMaxHealth` 未定义。没有新方法、没有新提示码、没有新表，没有改表结构。

```powershell
dev.bat gen
```

预期末行 `All generation complete (tables + proto).`；`go/proto/battle/battle_data.pb.go`、`cpp/generated/proto/battle/battle_data.pb.*` 有变化，`proto/message_id.txt` 不变。然后在同级 `mmorpg-client` 里依次跑：

```powershell
pwsh -File tools/gen_proto.ps1
```

```powershell
pwsh -File tools/gen_messageids.ps1
```

```powershell
pwsh -File tools/client_compile_check.ps1
```

预期编译检查通过。在 Unity 的 Test Runner 里跑 EditMode `TournamentUiModelTests`、`TournamentClientTests`、`BattleSpectateChatClientTests`，应全过。回到本仓，先跑 C++ 战斗引擎：

```powershell
pwsh -File tools/scripts/run_cpp_tests.ps1 -Build -Filter turn_battle_engine_test
```

预期全过，其中有 `TurnBattleEngineTest.PetFinalStateGoesIntoOwnerSettlement`。

```powershell
Push-Location go/match; go build ./...; if ($LASTEXITCODE -eq 0) { go vet ./... }; if ($LASTEXITCODE -eq 0) { go test -count=1 ./... }; "== match exit=$LASTEXITCODE"; Pop-Location
```

预期 `== match exit=0`；没设 `MATCH_IT_TIDB` 时真库用例 SKIP。再用一次性 TiDB 把 authority 整包跑一遍，注销收尾、成局、作废这几条路别的玩法也在用：

```powershell
Push-Location go/match; $env:MATCH_IT_TIDB='127.0.0.1:<端口>'; $env:MATCH_IT_REQUIRE_TIDB='1'; go test -count=1 -timeout 60m ./internal/authority/; "== match tidb exit=$LASTEXITCODE"; Remove-Item Env:MATCH_IT_TIDB, Env:MATCH_IT_REQUIRE_TIDB; Pop-Location
```

预期 `== match tidb exit=0`，第 7 条与前两节列的真库用例都 PASS、0 SKIP。

```powershell
Push-Location robot; go mod vendor; go build ./...; if ($LASTEXITCODE -eq 0) { go test -count=1 ./... }; if ($LASTEXITCODE -eq 0) { go build -o robot.exe . }; "== robot exit=$LASTEXITCODE"; Pop-Location
```

预期 `== robot exit=0`。

最后是冒烟。先停服，删掉本机的 `mmorpg_match` 库，让起服脚本重建：战队表、预测表的索引列变过，旧库会以 `FindingIndexColumnsMismatch` 拒绝启动（游戏未上线，数据可以清）。然后按「第三轮补齐」第 8 条从 `build_and_start_game.ps1` 往下跑：两个锦标赛场景单跑，再跑整个门禁。预期 `TOURNAMENT_SEASON_SMOKE_OK …`（前面有一行 `PASS step=S10-spectate`）、`TOURNAMENT_BRACKET_SMOKE_OK …`、`Scenarios: 28 of 28 passed`（12-21 加了 `craft_proxy_smoke`，不再是 27）、末行 `SMOKE_GATE_OK`。

**红了怎么分**：

- `GetMaxHealth` 未定义、`max_health` 不是成员：第一步没跑或没跑完。
- `TestTournamentPlayerWritesLockTheFenceFirst` 红：失败信息里有方法名。它是新加的写入口，第一步没锁玩家；补 `s.lockActor`，确实是只读的才加进单测的只读名单。
- 真库用例红：把用例名和首个失败断言交回，断言里的中文写明了它守的规则。
- `TestTournamentTiDBPurgeTakesTheSeasonBeforeMatches` 报死锁（1213）：有事务没按第 7 条的次序加锁，把整段日志交回。
- 冒烟卡在切阶段或结算：看 match 日志里 `[tournament] driver` 开头的行。
- 冒烟停在 `S10-spectate`：失败行写明是喝彩还是交流、答了什么。喝彩回内部错误，看 match 日志里 `[tournament] SendTournamentSpectateCheer failed` 那一行，里面有 `CROSSSLOT` 就是脚本的键跨了槽；第二次喝彩没被拒，是冷却键没写上；交流看 `[spectate_chat]` 开头的行，提示码是「审核暂不可用」时先查 contentguard 起没起。
- 都交回 Claude，附失败行和对应进程日志的那几行。

**9. 没验证的，以及留着不改的**

- 没有编译、没有跑测试、没有压测；第 5 条的数字都是估算。
- **一批几十毫秒是推的**：多行语句一次改 500 行，没有真库的耗时。慢过 4 秒也不会卡死，只是一拍一批地走。
- **赛季中途注销的队员，结算时仍会得到一行奖励**：12-25 已改，不再留。原来嫌每一批要多查一遍护栏，其实 500 人才多一条主键点查；注销清单写明奖励要删，留着就对不上。做法见 [account-deletion.md](account-deletion.md) §6.2「赛季中途注销的人，结算不再给他发奖」。
- **建房时回填名册名字**（`SyncTournamentMemberProfiles`）理论上可以在注销清完名字以后再写回来：要它从开战一直卡到打完、注销走完。在打的对局有票，票没清完注销过不去，碰不到，不改。
- **闸的容量**：观赛闸一条每秒 70–100 个事务是按一个事务十几毫秒推的。真到了瓶颈，把 `tournamentGateStripes` 往上翻倍（要整除 16，闸表按它预切）。上线以后改这个数要停服换：新旧副本条数不同，同一个人会锁到两条不同的闸，等于没锁。

**10. 已做的只读检查**

- 通过：`check_go_format.py`（3377 个文件）、`check_log_text_english.py`、`check_sql_read_bounds_and_row_locks.py`（12 处聚合读、56 处先查后插）、`check_account_deletion_inventory.py`（126 张表）、`gen_docs_index.py --check`、`check_docs_repo_paths.py`、`test_cpp_no_raw_pointer_member`（13 条）、`test_cpp_async_callback_capture`（13 条）、`test_go_no_display_text_to_client`（5 条）、`smoke_gate.tests.ps1`（19/19）、相关路径的 `git diff --check`。
- 红：`check_commit_completeness.py` 27 项，全是 `robot/vendor` 的副本落后于重新生成的协议与配表。第 8 条 robot 那一步先跑 `go mod vendor` 就消掉；跑完还红，就是这一轮之外的问题。
- 没有编译、没有跑测试：上面都是只读文本的检查，代替不了第 8 条。

**Java 版**：D32–D46 记为待办，见 Java 仓 `PARITY.md`。客户端两版共用，D47–D53 不用 Java 版做。Java 版的战斗结算同样要带气血上限（共享客户端可见 proto 已加字段）。

#### 第五轮（2026-12-21，Claude）：12-18 那次门禁红了六条，逐条查因

**证据。** 没有人跑过新的门禁；这一轮读的是 12-18 07:31–07:54 那一次的产物 `run/logs/smoke-gate/20261218-073148-819/`（`summary.txt`：27 条里 21 条通过）和同一时段归档的服务日志。那一次用的 `bin/scene.exe` 是 12-18 07:13 编出来的，日志里的行号和 12-18 的源码对得上，所以 12-18「先读组队权威再派发」那批改动是编译过、跑过的，`travel_smoke`、`equip_smoke`、`equip_forge_smoke` 都在通过的 21 条里。12-19 以后的改动没有任何运行证据。

**六条红各自的原因和处置。**

| 场景 | 原因 | 处置 |
|---|---|---|
| `team_smoke` S6 | 换图的候选地图写的是 2、3，这两张图 12-16、12-17 删掉了 | `robot/etc/team_smoke.yaml` 改成 15、34、1；补契约用例（下表第一条） |
| `team_follow_smoke` F6 | 让队员走开的那一段用的是八方向贪心，主城重烘导航之后会走进死角 | 队长走开时记下服务端接受过的落点，队员照这条路倒着走（`teamFollowSmokeWalkBack`） |
| `chat_smoke` | 世界频道回 18002「等级不足」：开发配置要求 5 级（`go/chat/etc/chat.yaml` 的 `WorldMinLevel`），机器人是 1 级 | 场景开头用 GM 指令把发言人升到 `world_sender_level`；聊天服从存档读等级、资料缓存 30 秒，所以第一句话被拒时用同一个 `request_id` 重发，最多等 90 秒；补契约用例（下表第二条） |
| `pet_acquisition_smoke` | 断言宠物商店正好 10 个报价；配表现在出 30 个 | 改成「至少一个」：数量跟着配表走，不是这条冒烟要守的东西 |
| `team_backfill_smoke` P2 | 队员等 `MATCH_QUEUED` 的队伍视图推送超时。**那一次的日志定不了因**：match 没有任何报错，而推送失败是会报错的 | 没有修，补了两处诊断，下一次红的时候能分出是哪一种（见下） |
| `guild_smoke` 经济段 | 整段流程建在捐献档位 2、3 上，11-26 重做数值时这两档删了（现在只有一档：10000 银两 → 20 贡献、2000 资金、每天 3 次）；升级费从 20000 降到 5000，商店从 11 件加到 17 件，花灯不再限购 | 照现在的三张表重排了 `robot/guild_economy_smoke.go`：捐满三次（资金 6000、帮贡 60）→ 第四次撞每日上限 → 成员银两不够被拒 → 升到 2 级（资金剩 1000）→ 兑一份培元丹（帮贡剩 30）→ 三种拒绝。原来「连兑 5 次花灯、第 6 次被限购拒绝」那一步去掉了：一天最多挣 60 帮贡，买不起任何限购商品，走不到上限；那条路由 `go/guild/internal/data/economy_repo_test.go` 的真库用例守着。步骤表同步改在 `docs/design/guild-phase2/05-economy.md` §5.40；补契约用例（下表第三条） |

`team_backfill_smoke` 读代码的结论：路径本身没有问题——全队的排队票在同一个事务里写下，随后 `publish` → `pushCommit` → `decorateQueueState` → 推送。能让队员收到的视图里没有排队状态、而且不留任何日志的只有两处，都在 `go/match/internal/team/party.go` 的 `decorateQueueState`：读排队票慢于 300 毫秒时熔断器打开（没有错误，原先不记日志）；读 `PartyQueueMode` 失败。这两处现在各记一行。机器人这边，等推送超时的报错现在会说明「这个消息号的推送一条都没到」还是「到了 N 条但内容不符，最后一条是什么」（`teamSmokeUnmatchedPushes`）。下一次这条再红，看这三样就能定因。

**新补的检查**（都在 `tools/scripts/tests/smoke_gate.tests.ps1`，现在共 19 条）：

| 检查 | 挡的是哪一类 | 谁跑、什么时候 | 红了怎么办 |
|---|---|---|---|
| 冒烟配置点名的地图都还在世界表里 | 删地图（或改地图号）时没有同步改 `robot/etc/*_smoke*.yaml`，要等到跑门禁才发现 | CI「部署配置契约测试」。触发路径这次加了 `generated/tables/world.json`，所以删地图的那次提交自己就会跑到 | 报错里列出哪份配置的哪个地图号不在表里；改那份 yaml，换成还在的地图 |
| 聊天冒烟给发言人升的等级不低于开发配置的世界频道发言等级 | 有人调高 `WorldMinLevel`，聊天冒烟又回到「等级不足」 | 同上；`go/*/etc/**` 和 `robot/etc/*_smoke*.yaml` 本来就在触发路径里 | 把 `robot/etc/chat_smoke.yaml` 的 `world_sender_level` 调到不低于新值 |
| 帮会经济冒烟里写死的期望值和配表一致（捐献档位的价钱、帮贡、资金、每周次数，升级费与人数上限，商店件数与用到的四件商品，以及流程走得通的三个前提：GM 发的银两够、捐满攒的资金够升级、挣的帮贡够兑一份） | 策划重做帮会数值，冒烟里的数没跟着改 | 同上；触发路径这次加了 `generated/tables/guilddonate.json`、`guildlevel.json`、`guildshop.json`、`item.json` 和 `robot/guild_economy_smoke.go`，改表的那次提交自己就会跑到 | 报错里写明是哪个常量对不上哪张表的哪一列；数值是有意改的就改 `robot/guild_economy_smoke.go` 里对应的常量（流程走不通的那三个前提红了，要重排流程，同时改 `05-economy.md` §5.40） |

**「配表改了，冒烟里写死的数字没跟着改」这一类怎么挡。** 这次碰到两处，处理不一样，理由也不一样：

- 宠物商店的 10：这个数不是那条冒烟要守的东西（它守的是购买流程），所以改成不依赖具体数量。
- 帮会经济段：这里的数是**故意写死**的。冒烟要同时盯住「服务端有没有按配表算」，期望值如果从服务端的视图里读、或者跟着表走，服务端算错了也看不出来。所以数照旧写死，另由契约用例拿它们去对配表（上表第三条）：表改了、冒烟没改，CI 当场红；表没改、服务端算错，冒烟红。两头各管一头。

没有通用的检查能找出「冒烟断言里哪些数字来自配表」，只能逐条看。以后写冒烟时的规矩：断言里出现配表里的数，要么让它不依赖这个数，要么写死并在 `smoke_gate.tests.ps1` 里加一条对表的用例，二选一，不留第三种。

**同一轮新加的一条场景：`craft_proxy_smoke`（运行清单 27 条变 28 条）。** 它不在那六条红里，是这一轮的服务端改动带出来的：找宗师代工的请求改成在 scene 入口先现读摊位目录再执行（[craft-proxy-offline-and-support-enhance.md](craft-proxy-offline-and-support-enhance.md) §8），入口那一段在节点层没有单测宿主，而原有的冒烟没有一条碰代工摊位，这段代码就没有任何自动化的运行证据。场景文件 `robot/craft_proxy_smoke_scenario.go`，配置 `robot/etc/craft_proxy_smoke.yaml`，模式名登记在 `robot/main.go` 与 `robot/config/config.go`，清单在 `tools/scripts/lib/smoke_gate.ps1`。两个新号：一个用 GM 发的残页和银两亲自制书到宗师档、开摊，另一个找他代制；关键的几步在宗师**下线之后**，那时买家所在的节点只能按现读到的目录条目成交。

写这条场景时发现的一个坑，以后写冒烟都用得上：**要靠「某人已经不在 scene 上」做判断，就必须让他正式下线并等到 LeaveGame 的回包。** 多数场景的收尾是「发 LeaveGame、不等回包、马上关连接」，对只想收尾的场景没有问题；但 LeaveGame 没送到时 scene 只看到断线，会按断线保留把角色留在原地 25 秒（`cpp/libs/services/scene/player/system/connection_lost_hold.h`），这期间实体照常可写。代工场景如果这样下线，买家下单走的是「宗师在本节点」那一支，整条场景照样全绿，要测的那段代码一行都没跑到。等回包为什么就够：gate 把 LeaveGame 发往 login 之前，先替这条会话通知 scene 立即退出（`gate_scene_entry::OnClientLeaveGame`），回包到手时退出通知早已发出。等回包的写法见 `currencyTopupLeave`（`robot/currency_topup_scenario.go`）与这条场景的 `leave`。

这条场景里和配表有关的数怎么处理（照上面那条规矩）：制一本要多少残页和银两从服务端回的卷宗目录里读，到宗师要制多少本由「制到档位变成宗师为止」决定，都不依赖具体数值；写死的只有场景自己选的代工费 60（合法区间是服务端代码里的常量，不是配表）。

**验证状态。** 本轮改的是 robot 的 Go 代码、三份 yaml（其中一份新增）、门禁的运行清单、契约测试和 CI 触发路径。契约测试在本机跑过：19/19（新场景的配置过了「场景清单」那一条）；「帮会经济」一条另外验过读常量的写法（读到的 18 个值与表一致、把升级费改回旧值会读成 20000 从而报不等、常量改名会直接报读不到）。`check_go_format.py` 通过。robot 没有编译、门禁没有重跑；新场景用到的每个生成符号都对着 `go/proto` 与 `robot/generated` 核过名字和类型，但这代替不了编译。`check_commit_completeness.py` 仍报 `robot/vendor` 落后于重新生成的协议 8 个文件，要先在 `robot` 目录下 `go mod vendor`（Gemini）；新场景用了其中两个文件里新加的字段和提示码，不重新 vendor，robot 编不过。

#### 第六轮（2026-12-22，Claude，Opus 5.6）：门禁说「0 行判红」，日志里却躺着四种故障

**来由。** 本节前几轮的代码是用 Opus 5.5 写的。换成 5.6 以后，把自己负责的部分从头再审一遍：门禁、机器人场景、锦标赛的服务端和客户端。没有新的真跑，手上最真的材料仍是 12-18 那次门禁的 58 份日志。那次报「0 行判红」，所以这次换了个问法：不问「规则命中了什么」，问「日志里还有哪些 error，没有一条规则认识」。

**1. 查出的问题（都已改，未运行）**

| 问题 | 后果 | 详见 |
|---|---|---|
| 多数 Go 服务的数据库连接没开 `InterpolateParams`，一条带参数的语句拆成三次发 | 帮会、好友、邮件、收件箱的写请求 0.6～2 秒；战斗结算信写得慢，又把开战前释放旧票的 0.5 秒期限拖过去，跟着报开战失败 | 第 2 条 |
| 离场清理遇到目录里没有的角色、挂牌中的角色，永远收不了尾 | 每 30 秒重试一次，没有尽头；已注销角色的位置记录一直留着；这样的失败多了还会触发熔断，挡住正常玩家离场 | 第 3 条 |
| 撮合每轮要顺序查约 320 次库，没人排队也一样 | 库稍慢就读不完：排在后面的池一直没人管，已经配好的组也提交不了 | 第 4 条 |
| 监控端口落进 Windows 的保留区间 | 一台登录服整轮没有指标，只在日志里留一行 | 第 5 条 |
| 门禁有五个盲区 | 上面四件都没有判红 | 第 6 条 |
| 限流表六行指到了别的消息上 | 读邮件、翻排行榜按错误的档位被拒，错了两个月 | 第 7 条 |
| 锦标赛三处（D54～D56） | 满级玩家被说「等级不足」；界面给出点了必拒的按钮 | 第 8 条 |
| 世界频道的等级门槛也把「存档库这会儿读不到」当成 0 级 | 满级玩家发不了世界频道，提示「等级不足」，存档库恢复后还要再挡 30 秒 | 第 9 条 |

**2. 写请求慢：一条语句拆成了三次**

根因：驱动默认把带参数的语句拆成准备、执行、关闭三步。准备多一次往返；关闭没有应答，紧跟着的下一条在本机 Docker 的端口转发上还要再停约 40 毫秒（这个数取自 match 和 data_service 代码里的注释，这一轮没有另测）。一个业务写十几条语句，就是半秒以上。驱动有个开关，开了就在本地把参数拼进语句，一条语句一次往返。原先要各服务自己写进连接串，只有 match 和 data_service 写了。

证据（12-18 那次，只统计达到 500 毫秒的请求）：

| 接口 | 次数 | 中位数（毫秒） | 最长（毫秒） |
|---|---|---|---|
| 加好友 `AddFriend` | 10 | 1974 | 2043 |
| 同意好友 `AcceptFriend` | 6 | 1256 | 1271 |
| 删好友 `RemoveFriend` | 7 | 1019 | 1039 |
| 审批入帮 `ReviewGuildApplication` | 5 | 859 | 882 |
| 锦标赛领奖 `ClaimTournamentReward` | 23 | 759 | 1558 |
| 申请入帮 `ApplyJoinGuild` | 14 | 747 | 1390 |
| 系统发信 `SendPersonalMail` | 26 | 746 | 790 |
| 收件箱取信 `FetchItems` | 297 | 695 | 1396 |
| 写战斗结算信 `EnqueueBattleSettlement` | 66 | 619 | 659 |

go/db 的存盘也一样：386 次存盘中位数 273 毫秒，114 次读档 239 毫秒。match 和 data_service 自己开着开关，它们自己的语句是几十毫秒；锦标赛领奖慢，是在等邮件服务发奖励信。

改法：

- 开池的地方统一打开，不再由连接串决定：`authoritysql.poolConfig`（各服务经 `authoritysql.Open` 都走它）、`ownerauthority.OpenStrongDB`、go/db 的 `newServiceMysqlConfig`。
- 单测 `TestServicePoolsInterpolateParams` 扫 `go/` 下的源码：常驻进程自己建池却没打开的，直接红。以后有人绕开公共函数，不用等到「感觉慢」才发现。

为什么安全：

- **不会注入。** 本地拼参数只在 ASCII 兼容的字符集下转义得住，GBK 一类能绕过去。驱动只拒绝不安全的排序规则，不看连接串里的 `charset`，所以每条连接开头钉死 `SET NAMES utf8mb4`。
- **字节不变。** `[]byte` 参数拼出来是 `_binary` 字面量，按字节比较，只能拿去比二进制列。逐个查了 1808 处执行和查询：`[]byte` 都进二进制列；没有 JSON、浮点、位类型的列；`LIMIT ?` 传的都是整数。
- **写者围栏不受影响。** 它检查语句是在拼参数之前。

否决的做法：

| 做法 | 原因 |
|---|---|
| 各服务自己写进连接串 | 原来就是这样，漏了一大半，而且漏了不报错 |
| 每条连接复用准备好的语句 | 要自己管失效；每条连接各存一份，连接多了数据库的内存也跟着涨 |
| 解析 `charset=`，不安全就拒绝启动 | 钉死更简单，也不依赖各处连接串写得对不对 |
| 换掉本机 Docker 的网络 | 只治本机；线上每条语句照样多两次收发 |

压测时如果 TiDB 解析语句的 CPU 成了瓶颈，在集群上打开 `tidb_enable_non_prepared_plan_cache`，不要退回三步走。

**3. 离场清理收不了尾**

`LeaveScene` 查角色目录时，用的是进场那个函数，它问的是「能不能进场」。目录里没有的角色、正在聚宝斋挂牌的角色都不能进场，于是离场也跟着失败，每 30 秒再来一次。现在拆成两个函数，离场只问「在不在、归谁」：

- 查不到这个角色：删不删位置只看持有者的释放证据，和别的角色一样严。
- 目录这会儿读不到：照旧保留、重试。

问题、安全论证、否决的做法、用例见 [location-release-binding.md](location-release-binding.md) §20。

**4. 撮合每轮空转几百次**

现在先用一句查询问清哪些池有人排队，再读页；读只用一轮 3 秒里的 2 秒，读不完就记住停在哪一段，下一轮从那里接着读；整队的票一条语句取一页。分析、否决的做法、代价见 [global-match-hierarchical-pools.md](global-match-hierarchical-pools.md) §5.3.1。

**5. 监控端口落进保留区间**

Windows 每次开机会成段保留一批端口，每段 100 个。12-18 那次，第二区登录服的监控端口 10101 正好在里面，绑不上；进程照常起来，只打了一行，那个实例整轮没有指标。业务端口早就会避开保留区间，监控端口没走那段代码。

改法：`go_services.ps1` 让监控端口也走 `Resolve-BindablePort`，落在保留区间或被占用就往后挪，并打一行警告，写明挪到了哪里。没有选「监控端口绑不上就不让起服」：没有别的服务要连它，拦起服不值得。用例在 `go_services_ports.tests.ps1`。

**6. 门禁自己的五个盲区**

| 盲区 | 12-18 那次漏掉了什么 | 现在 |
|---|---|---|
| 只认列在规则里的故障 | 离场清理死循环、撮合读页失败、开战失败、监控端口，都有 error 行，都没判红 | 兜底规则 `cpp-error-level`、`go-error-level`：没有规则认领的错误级别的行一律判红 |
| 不看快慢 | 写请求 0.6～2 秒，场景的等待时间都够，全绿 | 同一个接口有 5 次达到 500 毫秒就判红 |
| 把「没验」当成「验过了」 | 帮会经济段同一天第二次跑就降级，捐献、升级、兑换一样没验，照样退出 0 | 某一步跳过、`mode=degraded`、`=skipped…` 都按没过算；经济段每次换新账号 |
| 不核对程序新不新 | 改了代码忘了重编，跑出来的是上一版的结论 | 起服之前先比，旧了就停，并写明哪份源码比程序新 |
| 可选检查一直关着 | 跨区落地、等满 25 秒行动窗口、排行榜限流，从来没验过 | 前置条件默认起服就满足的都打开了 |

用新规则重扫那 58 份日志（2 秒），判红的正好是这几类，没有多余的：

| 日志 | 行数 | 是什么 | 处置 |
|---|---|---|---|
| z1、z3 的 player_locator | 72 | 离场清理反复失败 | 第 3 条 |
| match | 7 | 旧票没释放成 3 行、锦标赛开战失败 3 行、撮合读页失败 1 行 | 第 2、4 条 |
| player_inbox | 3 | 战斗结算信超时，没有拿到确认 | 第 2 条 |
| friend、trade、player_inbox | 各 1 | 漂移检查把 `role_fence` 报成多出来的表 | 第 9 条 |
| z1 的 scene、scene_manager | 各 1 | 冒烟配置里点名的 2 号图已经删了 | 第五轮已改配置 |
| z2_login | 1 | 监控端口 | 第 5 条 |

判为慢的有 10 个接口，除了第 2 条那张表里的 9 个，还有锦标赛开战 `StartTournamentMatch`（6 次）。白名单放行 11 种，共 1268 行，其中 1049 行是没起的 OTLP Collector。

还把留着的 786 份旧日志全部扫了一遍：别的判红只出现在基础设施自己断开的时段（12-17 09:10、12-18 06:00）和停服过程中，或者是已经修掉的。

顺带改了两处级别，都是「正常过程按出错记」：网关的「客户端发得太快」从 ERROR 改成 WARN；scene_manager 等再入屏障走完，从 error 改成 info。

否决的做法：

- **给网关那条限流日志开白名单。** 客户端发得太快本来就不是服务端出错，级别该改对；开白名单等于承认它是错误，再装作没看见。
- **门禁发现程序旧了就自己编译。** 等于再写一份 `build_and_start_game.ps1`，两份迟早不一致；停下来说清楚就够了。
- **慢一次就判红。** 冷启动、磁盘抖一下都会慢。门禁只有几个到几十个机器人，同一个接口慢上 5 次就是它自己慢。

它仍然挡不住的：

- 记成 info 的错误；慢了但不到 500 毫秒的；
- 几十个机器人凑不出来的并发问题；
- 停服时才打的错误（扫日志在停服之前）；Java 网关的日志（归 Java 版自己的门禁）；
- 「5 次、500 毫秒」是照着修之前的日志定的，修好之后没有跑过。第一次真跑，如果有接口擦着线红，先看它慢在哪，再决定要不要动这个数。

**7. 限流表指到了别的消息上**

网关按数字消息号查限流表。10 月的一次合并把消息号重排了，表里六行还是旧号，于是悄悄限到了别的消息上，哪里都不报错：

| 消息 | 该用的号 | 表里原来写的 | 实际按 | 应当按 |
|---|---|---|---|---|
| 读邮件 `ReadMail` | 285 | 269 | 默认 3 次/秒 | 10 次/秒 |
| 翻排行榜 `GetRankPage` | 292 | 275 | 默认 3 次/秒 | 5 次/秒 |
| 拉邮件列表 `ListMails` | 267 | 273 | 3 次/秒 | 5 次/秒 |
| 清已读 `ClearReadMails` | 273 | 267 | 5 次/秒 | 3 次/秒 |
| 删邮件 `DeleteMails` | 289 | 274 | 默认 3 次/秒 | 3 次/秒 |
| 领附件 `ClaimMailAttachments` | 296 | 270 | 默认 3 次/秒 | 3 次/秒 |

聚宝斋的一个写接口反而放到了 10 次/秒。客户端发请求前也查同一张表，所以连着点几封信，自己先就拦了。

改法：六行改到现号；多余的 68 号（服务器推给客户端的消息，不经这个限流器）删掉；每行加一列消息名 `message_name`，只给人看和核对用，不进产物；`test_xlsx_message_limiter_ids.py` 在每次推送时逐行核对名字与号，再核对这条消息是客户端能发的。`rank_smoke` 打开限流检查：一秒内连发 6 次，前 5 次受理，第 6 次被拒。连发是有意的：排行榜一页要约 0.25 秒，一次一次等应答，永远到不了每秒 5 次。

否决的做法：把消息名导出给各语言（没有人用）；只核对「这个号是客户端能发的」（两行互换就查不出来）；名字另放一个文件（和表分开，迟早又对不上）；导表时按名字现算号，这是更大的一步，仍按 [client-access-band-routing.md](client-access-band-routing.md) 的 D64 做。

**8. 锦标赛（接「第四次复读」的 D53 往下编）**

| 编号 | 问题 | 后果 | 改法 |
|---|---|---|---|
| D54 | data_service 碰到读不了的存档库时，只跳过那几名玩家，不报错；match 把应答里没有的人当成 0 级 | 存档库一时不可用，满级玩家建队、应邀会看到「等级不足」。等级不足是正常拒绝，不进告警，没人知道 | 应答里没有这名玩家，就是这会儿读不到：记 error，回服务内部错误。从没存过盘的新角色有资料行，仍然是 0 级，照旧回等级不足 |
| D55 | 淘汰赛开打之前，榜上还列着没进对阵树的队，每行都有「免费助威」 | 它们已经出局，点了一定回「未找到目标战队或已解散」 | 客户端 `CanCheerSquad` 多看一眼队伍状态；已出局的那一行显示「已止步」 |
| D56 | 规则表里的热身、竞猜、禁灵脉三个开关可以热更，客户端却不知道现在开没开 | 运营关掉一种，界面照样给按钮，每次点都被拒；竞猜连赛事总开关都没看 | 赛季视图带上三个开关（`warmup_spar_enabled = 35`、`prediction_enabled = 36`、`leyline_ban_enabled = 37`），三个按钮各看各的 |

否决的做法：

- D54：让整批查询一起失败（一个存档库坏了，好友、组队页也跟着打不开）；协议里给每名玩家加状态字段（应答里有没有这个人，已经说清楚了）。
- D55：协议里逐队加「能不能助威」（队伍状态已经在视图里）；只换提示的文字（按钮还是白点）。
- D56：客户端读自己那份规则表（服务端热更时，客户端手里的表不变）；仍由服务端拒（就是现在的毛病）。

已知边界：存档库里角色那一行坏了，也会读成 0 级。data_service 会记错误，这名角色本来也进不了游戏，不另外处理。

**9. 其余小修**

- 世界频道的等级门槛和 D54 是同一种毛病：data_service 替聊天查等级，存档库读不到时交出去的是 0 级。现在「没读到」单独说清，世界频道让玩家稍后再发，私聊不受影响；内容安全服务查渠道身份时不再顺带读存档库。是修完 D54 之后把全仓按等级设门槛的地方都查一遍找到的，一共就这两处。问题、做法、否决的做法见 [rename-and-content-safety.md](rename-and-content-safety.md) §7.6。
- 表结构漂移检查把每个库里的 `role_fence` 报成「多出来的表」：它是公共代码建的，补进 `schemamigrate` 的公共表名单。
- 数据库体检误报「平均行太宽」：只有一行的表，InnoDB 把整页 16 KB 算成行宽。现在满 100 行才判（`dbguard`）。
- 写者连接报「结局未知」时，日志分不清是超时、取消还是断开：文案带上原因。错误链上仍然查不出原因，上层不会误当成可以重试。

**10. 思想分析：值得照搬的做法**

1. **问「哪些错误没有人认领」。** 一条一条加规则，永远只挡得住上一次的故障。先让不认识的全部红，再逐条说清哪些无害，漏掉的就只剩没打日志的。
2. **白名单一条只准一行，配一个反例。** 每条写清为什么无害；测试里放一行该放行的，再放一行长得像、但必须判红的。
3. **全仓该一样的参数，写在唯一的入口里，再加一条查源码的单测。** 只靠约定，漏了不报错，只表现为「慢」。
4. **用数字当键的表，旁边放一列名字给检查看。** 号会重排，名字不会。号错了各处都不报错，名字对不上一眼就看得出来。
5. **「没有」和「这会儿读不到」分开回。** 这一轮在三处吃了同样的亏：离场清理把「没有」当成「读不到」，死循环；参赛等级和世界频道把「读不到」当成「没有」，冤枉玩家。协议里用 `optional`，没填就是没读到；不要加「没读到」的布尔字段，它漏填时的默认值正好是错的那个。
6. **先问谁需要，再去干活；这一问也要封顶。** 撮合只读有人排队的池；问的那一句最多看 10000 行，不会随排队人数一直变重。
7. **读和写各有各的时间；断在哪里，下次从哪里接着。** 共用一份预算时，读把时间用光，前面的成果全部作废；每次都从头来，排在后面的永远轮不到。
8. **能热更的开关，跟着数据一起下发给界面。** 客户端自己那份配表不会跟着变。

水平扩展：这一轮没有增加任何要在副本之间同步的状态。

- 写请求预计从几百毫秒回到几十毫秒（推算，未测）。一条数据库连接被占用的时间跟着变短，同样多的连接能扛更多请求，加副本时不会先撞上连接数上限。
- 撮合的段照旧按副本分工。游标和「从哪一段接着读」只在进程里，丢了就从头读；副本越多，每个副本的段越少，一轮越快。
- 限流计数仍在网关进程里，一条连接一份，加网关不用协调。
- 离场清理只看 Redis 里的释放证据，哪个副本来做都一样。

**11. 交 Gemini 的命令**（按顺序；前一步红了就停，把首个错误交回 Claude。这份清单接替「锦标赛第四次复读」第 8 条，那里的「红了怎么分」仍可用）

```powershell
dev.bat gen
```

预期末行 `All generation complete (tables + proto).`；`proto/message_id.txt` 不变；`generated/tables/messagelimiter.json` 是 148 条、有 285 和 292 号；`go/proto/match/match_service.pb.go` 里有 `LeylineBanEnabled`；`go/proto/data_service/data_service.pb.go` 里 `PlayerLevel` 是 `*uint32`。然后在同级 `mmorpg-client` 里（它依次同步配表、生成协议、生成消息号、做编译检查）：

```powershell
.\gen.bat client
```

预期末行 `All table + protocol generation and client compile checks passed.`。**跑完这一步之前，客户端编译不过**：代码已经在用三个新字段。在 Unity 的 Test Runner 里跑 EditMode `TournamentUiModelTests`、`TournamentClientTests`、`BattleSpectateChatClientTests`，应全过。回到本仓：

```powershell
pwsh -File tools/scripts/run_cpp_tests.ps1 -Build -Filter turn_battle_engine_test
```

```powershell
foreach ($m in 'shared','schemamigrate','db','data_service','content_guard','scene_manager','match','chat') { Push-Location "go/$m"; go build ./...; if ($LASTEXITCODE -eq 0) { go vet ./... }; if ($LASTEXITCODE -eq 0) { go test -count=1 ./... }; "== $m exit=$LASTEXITCODE"; Pop-Location }
```

预期八行都是 `exit=0`。这一轮新加的用例：

| 模块 | 用例 |
|---|---|
| shared | `TestPoolConfigOverridesWhatTheDSNSays`、`TestServicePoolsInterpolateParams`、`TestWriterDriverUnknownDoesNotExposeRetryableCause` |
| db | `TestNewServiceMysqlConfig_SetsTimeoutsAndSessionWaits`（加了断言） |
| data_service | `TestChatProfileLeavesTheLevelOutWhenTheStorageIsUnreadable`、`TestChatProfileReportsACancelledCaller`、`TestChatProfileReadsLevelAndCosmetics`、`TestGetPlayerChannelIdentityReadsTheStorageOnlyForChat` |
| chat | `TestWorldLevelTipTellsUnreadableFromTooLow`、`TestProfileCacheReReadsAMissingLevelOnlyWhenItIsNeeded` |
| scene_manager | `TestLeaveSceneCleansUpRoleThatCannotEnterAnyMore`、`TestLeaveSceneKeepsLocationWhileDirectoryIsUnreadable` |
| match | `TestEachSegmentResumesWhereTheReadBudgetRanOut`、`TestTournamentLevelTip`、`TestTournamentJoinEntriesCheckLevelFirst`、`TestTournamentSeasonViewCarriesTheRuleSwitches` |

真库（一次性 TiDB）。下面五条要在同一个 PowerShell 进程里跑：第一条设好写者资格夹具要的环境变量，不设的话后面四条一启动就报 `fixture physical authority digest missing`。

```powershell
. tools/scripts/sql_fixture_env.ps1 -Backend tidb -Endpoint 127.0.0.1:<端口> -ReceiptDir <固定盘上的绝对路径>
```

先跑邮件：它的用例走的就是业务用的那个连接池，本地拼参数在真库上对不对，看这一步：

```powershell
Push-Location go/mail; $env:MAIL_RANK_TEST_TIDB='127.0.0.1:<端口>'; $env:MAIL_RANK_REQUIRE_TESTS='1'; go test -count=1 -timeout 30m ./internal/data/; "== mail tidb exit=$LASTEXITCODE"; Remove-Item Env:MAIL_RANK_TEST_TIDB, Env:MAIL_RANK_REQUIRE_TESTS; Pop-Location
```

```powershell
Push-Location go/match; $env:MATCH_IT_TIDB='127.0.0.1:<端口>'; $env:MATCH_IT_REQUIRE_TIDB='1'; go test -count=1 -timeout 60m ./internal/authority/ ./internal/team/; "== match tidb exit=$LASTEXITCODE"; Remove-Item Env:MATCH_IT_TIDB, Env:MATCH_IT_REQUIRE_TIDB; Pop-Location
```

```powershell
Push-Location go/data_service; $env:ACCOUNT_DIRECTORY_TEST_DSN=$env:MMORPG_SQL_FIXTURE_ADMIN_DSN; $env:ACCOUNT_DIRECTORY_REQUIRE_TIDB='1'; go test -count=1 -timeout 30m ./internal/store/ -run 'TestTiDBReadPlayerDisplays|TestTiDBChatProfileOfPlayer'; "== data_service tidb exit=$LASTEXITCODE"; Remove-Item Env:ACCOUNT_DIRECTORY_TEST_DSN, Env:ACCOUNT_DIRECTORY_REQUIRE_TIDB; Pop-Location
```

```powershell
Push-Location go/chat; $env:CHAT_IT_TIDB='127.0.0.1:<端口>'; $env:CHAT_IT_REQUIRE_TIDB='1'; go test -count=1 -timeout 30m ./internal/authority/ -run 'TestAntiSpamRetractAndReportTiDB'; "== chat tidb exit=$LASTEXITCODE"; Remove-Item Env:CHAT_IT_TIDB, Env:CHAT_IT_REQUIRE_TIDB; Pop-Location
```

预期四行都是 `exit=0`、0 SKIP。Python 仓的等级读取也连这个库跑一条（不依赖上面第一条设的环境变量）：

```powershell
Push-Location ../xuanming-server-mmo-python; $env:XUANMING_TEST_MYSQL='127.0.0.1:<端口>:root:'; .\.venv\Scripts\python.exe -m pytest -q tests/test_data_service.py -k channel_identity; "== python exit=$LASTEXITCODE"; Remove-Item Env:XUANMING_TEST_MYSQL; Pop-Location
```

预期 `2 passed`、`exit=0`；出现 `skipped` 说明环境变量没生效。

```powershell
Push-Location robot; go mod vendor; go build ./...; if ($LASTEXITCODE -eq 0) { go test -count=1 ./... }; if ($LASTEXITCODE -eq 0) { go build -o robot.exe . }; "== robot exit=$LASTEXITCODE"; Pop-Location
```

```powershell
pwsh -File tools/scripts/tests/smoke_gate.tests.ps1
```

预期 `== robot exit=0`、`total=23 pass=23 fail=0`。

最后是冒烟。先停服，删掉本机的 `mmorpg_match` 库让起服脚本重建（战队表、预测表的索引列变过，旧库会拒绝启动；游戏未上线，数据可以清）。只删这一个库：角色目录库单独重建时，data_service 会因为 etcd 里还留着旧的登记而拒绝启动，报错里写了怎么处理。

```powershell
pwsh -NoProfile -File tools/scripts/build_and_start_game.ps1
```

```powershell
Push-Location robot; .\robot.exe -c etc/tournament_season_smoke.yaml; "== season smoke exit=$LASTEXITCODE"; .\robot.exe -c etc/tournament_bracket_smoke.yaml; "== bracket smoke exit=$LASTEXITCODE"; Pop-Location
```

```powershell
pwsh -NoProfile -File tools/scripts/smoke_gate.ps1
```

预期前两行 `exit=0`；门禁 `Scenarios: 28 of 28 passed`、末行 `SMOKE_GATE_OK`。

**红了怎么分**：

- `WarmupSparEnabled`、`PredictionEnabled`、`LeylineBanEnabled` 未定义，或者 `PlayerLevel` 报类型不符（`uint32` 与 `*uint32`）：第一步或客户端那一步没跑完。
- `TestServicePoolsInterpolateParams` 红：报错里有文件名。它自己建了连接池，没打开 `InterpolateParams`；改成走 `authoritysql.Open`，或在那里打开。
- 门禁一开始就停，写着 `server binaries do not match the current source`：没跑 `build_and_start_game.ps1`，或者跑完以后又有人改了代码。重跑它。
- `log …: N line(s) match cpp-error-level / go-error-level`：有一种没人认领的错误。把那一行交回 Claude：能修的修掉，确实无害的才加白名单。**不要自己加白名单，也不要把那条日志改低一级来让它变绿。**
- `slow RPC: … took 500 ms or more N times`：把那个服务日志里的 `rpc_slow` 行交回。
- `scenario …: SKIP …`：场景有一步没验，汇总里写了是哪一步。
- 锦标赛两个场景红：照「锦标赛第四次复读」第 8 条分。

**12. 已做的检查、没验证的**

- 只读检查都通过：Go 格式、日志英文、文档路径与索引、C++ 裸指针成员、异步回调捕获、改表脚本用例（14 条）、门禁契约测试（23 条）、起服端口用例（37 条）、本机数据库起服用例（40 条）。门禁本体真的跑过一次：正确地停在第 0 步，退出 1，因为现有的程序比源码旧。
- `check_commit_completeness.py` 红 27 项，全是 `robot/vendor` 落后于重新生成的协议，上面 robot 那一步先跑 `go mod vendor` 就消掉。
- **没有编译，没有跑 Go、C++、客户端的测试，没有真跑冒烟。** 「回到几十毫秒」是照着已经开着开关的两个服务推的，修好之后还没有量过。

**Python 版**：同一处的问题更直接，展示资料的等级写死成 0，世界频道的等级门槛一打开就谁也发不了。已改成从存档库读，做法见 `rename-and-content-safety.md` §7.6。受影响的六个测试文件都跑过：82 条通过，10 条要连真数据库的跳过了，所以新的查询语句还没在真库上跑过（命令在第 11 条）。

**Java 版**（只读核对过代码，登记在 Java 仓 `PARITY.md`「2026-12-22 参赛等级读不到要说读不到」一节）：

- 要做：参赛等级（连门槛本身都还没有）、赛季视图下发三个开关、重新同步限流表、给聊天接上档案读取器（世界频道门槛和新号私聊限制现在都不生效）。
- 没有这些问题：写请求慢（它的数据库驱动默认就在本地拼参数）；离场清理（场景服自己按归属代次删位置，不查角色目录，记录还带有效期）；撮合空转（只遍历登记过的非空队列，每条队列各有预算）。

#### 第七轮（2026-12-24，Claude，Opus 5.6）：真跑了一天，十条语句一次都没成功过

**来由。** 12-24 本机全服开了一整天（09:00～20:25），12-22 前后改的帮战、匹配、交易第一次真跑。匹配的错误日志里，两项对账每分钟各失败一次，共 1,100 行。那批代码 12-22 复核过，写的是「没查出问题」（`docs/PROGRESS.md` 12-22 那一条的第四节）。**那句话是错的。** 顺着这一行往下查，一共查出六类问题。

**1. 查出的问题（都已改，没有编译、没有运行）**

| 问题 | 玩家碰到的 | 详见 |
|---|---|---|
| 十条语句以左括号开头，业务连接池的校验不认，整句拒掉 | 两个帮之间的帮战打完不结算；战书下不出去；江湖恩怨录打不开；开着资产通道的环境里「我的订单」打不开 | 第 2 条 |
| 读失败了，代码当成「没有」接着往下走 | 帮战总览空着几块，没有报错；赛季榜可能绑到永久榜上；已经退过的款被判成退款失败 | 第 3 条 |
| 野外人人都在轮询的接口按人头逐个查库，读的时候还写 | 人一多，先打满的是数据库 | 第 4 条 |
| 客户端自己抄了一份野外地图清单，灵脉搬图时没跟着改 | 在观海长堤看不到帮战界面，也点不了人 | 第 5 条 |
| 策划写明的参战规则，配置列、表列、提示码都有，没有代码执行 | 1 级号能被拉进帮战；从面板上能隔空点任何在线的人；灵脉上每开一局都响一次警报 | 第 6 条 |
| 机器人从来不进帮战 | 上面这些，门禁一条都看不见 | 第 7 条 |

**2. 业务连接池拒掉自家的十条语句**

根因：各服务的业务连接都走 `go/shared/authoritysql`。它在发送之前校验每条语句，第一个词必须是 `SELECT`、`INSERT` 这类数据语句。「两边各查一次再合并」的标准写法是 `(SELECT … LIMIT ?) UNION ALL (SELECT … LIMIT ?)`，第一个字符是左括号，于是当成不认识的语句拒掉，根本没发到数据库。12-22 前后把「在 A 列或在 B 列」拆成两边各查一次（[水平扩展](horizontal-scale-logical-db.md) §8.7），一下子写进来十条：

| 语句 | 用在哪 | 后果 |
|---|---|---|
| guild `GetActiveFeudBetween`、`ListRecentBattlesBetweenGuilds` | 两个帮之间的结算 | 一局都结不了：不发奖，旗势不动，约战不计分。帮战和同道历练共用一个消费组，这条消息反复重试到转死信（约 4～7.5 分钟）之前，同一分区里排在后面的都要等 |
| guild `IssueFeud` 事务里的检查 | 下战书 | 每次都失败 |
| guild `ListRivals`、`ListRecentBattles`、`GetActiveOrPendingFeud`、`GetLastFinishedFeud` | 帮战总览 | 宿敌、战报、约战一直是空的；错误被丢掉了，日志里也没有（第 3 条） |
| match `dueFormationIDs` | 过期成局、到点中止两项对账 | 每分钟各一行错误，该收的局没人收 |
| match `ListActiveJianghuDuelInvitesForPlayer` | 江湖恩怨录 | 整页回「服务繁忙」 |
| trade `CommerceRepo.List` | 我的订单 | 资产通道开着的环境里打不开 |

为什么没有测试拦住：

- 那时 CI 没有数据库，要连库的用例全部跳过（12-24 起有了，见 D 节）。
- 帮会数据层的真库用例大多用普通连接，不走业务用的连接池。语句在数据库上没有错，跑了也是绿的。
- 交易那一条的真库用例走的就是业务连接池，跑了必红，但从来没人跑过。
- 12-22 复核时只看了写法对不对、索引用不用得上，没有拿它过一遍校验。

改法：

- 校验认括号：语句可以整个包在括号里，括号后面只认 `SELECT`，别的照旧拒绝，放行的语句种类没有变多（`statement.go`）。「跳过注释找第一个词」原来写了两份，合成一份 `leadingKeyword`。
- 守卫 `TestServicePoolsAcceptEveryFixedStatement`：把 `go/` 下写死的 1,800 多条语句逐条喂给业务用的那个校验函数，有一条被拒就红，报出文件和行号。它是 `go/shared` 的普通单测，不用数据库，CI「Go 全模块门禁」每次推送都跑。
- 它看不到的：拼进语句的变量按一个标识符算，看不到内容；建表、改表走迁移池，不归它查。

否决的做法：

| 做法 | 原因 |
|---|---|
| 把十条语句改写成不带括号的 | 每一半各带排序和 `LIMIT` 时，标准写法就是带括号。绕开要多套一层子查询，下一个人照标准写还会再踩 |
| 顺手把 `(WITH …)` 也放开 | 没有这样的语句。用不到的口子不开 |
| 在 Python 守卫里照着再写一份校验规则 | 两份规则迟早不一致。守卫直接调业务用的那个函数 |

**3. 读失败当成了「没有」**

总览那四条语句被拒了，打开面板的人也看不到报错，日志里也没有，因为代码写成 `rivals, _ := …`。这种写法有三个样子：

1. `x, _ := 读()`，错误直接丢掉；
2. `if x, err := 读(); err == nil { … }`，出错就跳过，没有下文；
3. 函数没有错误返回值，在里面把错误吞掉。

按这三个样子把 `go/` 找了一遍，改掉的：

| 哪里 | 原来读不到时 | 现在 |
|---|---|---|
| 帮战总览、附近的人 | 那一块显示成空的；目标的免战、保护期、追杀令当成没有 | 任何一条库读不到，整个请求报错，不给半真半假的面板 |
| 帮战开战 | 当成目标没开免战、没有保护、不是宿敌，照样开局 | 不开局 |
| 帮战结算 | 帮名空着；连胜数读不到就不报捷 | 不结算，消息重投，整局重来 |
| 总览里顺带把过期、打完的约战收口 | 写库失败丢掉，当成已经收了 | 写不成就报错，下次读再收 |
| 赛季榜绑定（match `bindRankBoard`） | 赛季行读不到，当成「没有赛季」去开一块永久榜；这一季的来源片绑上去就不再改 | 这一轮不绑，下一轮再来 |
| 赛季榜建立（match `ensureSeasonRankBoard`） | 先写赛季行，再写来源片，后一步的错误丢掉。赛季行有了榜号就不再进来，没写成的来源片一直没有榜 | 来源片先写，赛季行最后写；哪一步失败都报错重来 |
| 生死状下战书（match `resolvePureGuild`） | 帮会服问不到，当成「不是同帮小队」，这一场永远算不到两帮头上 | 不发战书，回「服务繁忙」 |
| 问道赛报名、应邀（match `lookupPlayerZone`） | 位置读不到，按 0 区记进成员行，之后不再改 | 回内部错误，玩家再点一次 |
| 解散闲置队伍（match `expireSQLTeams`） | 没解散成也不出声 | 错误带出来，每 10 秒至多记一条 |
| Google 退款（payment `Refund`） | 查不通购买状态也照样发起。已经退过的单再发起会被拒，被拒要转人工，而钱其实已经退了 | 一时查不通就稍后重试；只有 Google 明确不认这个令牌时才照旧发起 |

规则、怎么守住、否决的做法写在[水平扩展](horizontal-scale-logical-db.md) §8.7「失败的读不当成没有」。守卫是 `check_sql_read_bounds_and_row_locks.py` 的规则五；拿它扫改之前的版本，能指出这次改掉的 38 处。

反过来也有一处，正常的拒绝当成了故障：刚被移出帮会的人去领宝箱、领分红，回的是内部错误，客户端会当成断线去重连；切姿态、追踪碰上并发写也一样。现在和经济页走同一张错误映射，前者提示不在帮会，后者提示稍后再试。

**4. 人人都在轮询的两个接口**

站在野外的人每 3 秒问一次附近的人，开着面板的人反复读总览。原来附近 30 人要查约 62 条语句、读 125 次 Redis；总览约 67 条语句，其中 3 条是写，写的正是结算要锁的灵脉行。现在每样东西一批读齐，语句数不随人数涨，读的时候不写。客户端也改了：附近的人没变就不问，隔 15 秒才重问一次。数字、做法、否决的做法见[水平扩展](horizontal-scale-logical-db.md) §8.7「人人轮询的读」。

**5. 客户端**

| 问题 | 原因 | 改法 |
|---|---|---|
| 在观海长堤整个帮战界面都不出现 | 12-17 一号灵脉从沧澜港（6）搬到观海长堤（9000），服务端的灵脉表和客户端的战旗都改了，`GuildWarFieldHud.IsWildWarScene` 里另抄的一份没改 | 地图只留 `GuildWarLeylineWorldBanner.LeylineIdForScene` 这一份，「是不是野外战区」就问它 |
| 附近的人都走了，名单还在；换了图还带着上一张图的人 | 附近没有人时客户端既不去问，也不清 | 走开的当场去掉，换图清空 |
| 附近超过 30 人时，点中的人可能一直没有内容 | 一次只问 30 个，点中的人排在后面就问不到 | 点中的人排最前 |
| 「职位不足」「操作繁忙」「只有队长可以……」显示成一个错误码 | 帮战的文案只列了帮战自己的码 | 没列出来的用提示码自带的文案，文案表里也没有才报错误码 |
| 对方在线、只是没挂牌，提示却说「目标当前离线」；队友不合格时不知道是谁 | 这两个码客户端另写了一份文案，和提示码自带的对不上；回包里那个人的编号没人用 | 两个码改用提示码自带的文案；队友不合格时后面带上名字 |

**6. 策划写明、没有代码执行的规则**

怎么发现的：找读失败时看到 `GuildWarRule.min_level` 没有一行代码读它。顺着把帮战的配置列、表列、提示码逐个反查「谁在读、谁在写、谁在发」，查不到人的就是没实现的规则。

| 规则（[帮会玩法 V2](../planning/guild-play-v2.md) §2.1） | 原来 | 现在 |
|---|---|---|
| 双方都要到等级门槛（15 级） | 没有查 | 双方和一起上的队友都查 |
| 从面板隔空点人，只能点挂牌迎战的，或带着战意站在灵脉图上的 | 在线就能点 | 按规则 |
| 从追杀榜开战，要么对方正开着能隔空点的状态，要么追到同一条分线上 | 在线就能开，隔着地图也打得成 | 按规则 |
| 目标、追杀令、战书只对同区的帮 | 没有查对方在哪个区 | 查，合服后按最终区 |
| 只能对近 24 小时内打赢过本帮的人发追杀令；发的人是当时输的那个，或长老以上；好友、同账号不行 | 没有查 | 查 |
| 组队一起上，双方 2～5 人；路上最多比对方多一个人 | 总是一对一 | 双方各带队友，名单怎么定见[实施计划](../planning/guild-play-v2-implementation-plan.md)「参战名单规则」 |
| 回主城立刻能切回免战；在城外、正在打的时候不能切 | 一律等满冷却；打着也能切 | 按规则 |
| 灵脉被踢馆的警报 60 秒一次，只发给占着它的帮，带上旗势 | 每开一局都发；守方不是占领帮也发；旗势总写 0%。「上次报警时刻」那一列从来没人写 | 按规则 |

为了读队友和好友关系，多了两处跨服调用，都只读：匹配的内部接口 `ReadPlayerTeams`（新增），好友服的 `BatchCheckSocialRelations`（早就有，帮会第一次接：`guild.yaml` 的 `FriendRpc`，部署脚本、K8s 说明和开服手册都加了这一段）。好友服连不上时只有发追杀令不可用，其余照常。

灵脉分红同样是「写了规则、没人执行」，由另一个窗口在改，见实施计划「灵脉分红改成后台入账」一节。

**7. 冒烟：帮会冒烟加一段帮战**

`robot/guild_war_smoke.go`（`guild_smoke.yaml` 的 `war: true`）：两名帮主各建一个帮，约战 → 应战 → 点选对方 → 没挂牌时点不动 → 挂牌后直打 → 结算（打法、胜负、约战加成、收益不递减、胜方拿到帮贡）→ 两边总览里的战报和约战比分 → 江湖恩怨录。那十条语句，它直接走到八条；匹配的对账每分钟自己会跑，由门禁扫日志看住：没人认领的 error 一律判红（第六轮加的 `go-error-level`）。加了这条规则以后门禁还没有跑过，不然 12-24 之前就红了。

「我的订单」没有加步骤：默认配置里交易的资产通道是关的（`trade.yaml` 的 `AssetOp.Enabled: false`），接口在查库之前就回「功能未开放」，加了也走不到那条语句。它由真库用例 `TestRealDBPlayerHistoryPagesBothSidesInTimeOrder`（走业务连接池，CI 会跑）和第 2 条的守卫看住。

帮会冒烟现在要真打两局，门禁给它的超时从 600 秒加到 900 秒。

**8. 思想分析：值得照搬的做法**

1. **自己的语句先过自己的闸。** 校验、白名单是代码，语句也是代码，都在同一个仓库里，不该等到真跑才第一次见面。守卫就是把两边放在一起。
2. **真库用例要走业务用的那个入口。** 用普通连接，只能证明语句在数据库上没错，证明不了业务发得出去。
3. **「没有」和「没读到」是两个答案。** 宁可整个请求失败，也不给一半是真、一半是空的面板：空的看不出是坏了，也没有人会来报。
4. **一件事实只列一份。** 地图搬了家，抄出去的那份没人记得改，而且不报错。
5. **「做完了」的标记放在最后写。** 前面哪一步没写成，标记就不亮，下一轮自然重来。
6. **没人读的配置列、没人写的表列、没人发的提示码，就是没实现的规则。** 想知道一套玩法有没有漏做，从这三样反着查最快。
7. **复核不能只靠读，要让它过一遍真的闸。** 这次把语句喂给校验函数，几秒就全查出来了；12-22 逐条读过，没有看出来。

**9. 交 Gemini 的命令**（按顺序；前一步红了就停，把首个错误交回 Claude）

```powershell
.\dev.bat gen
```

预期末行 `All generation complete (tables + proto).`；`proto/message_id.txt` 多一行 `MatchInternalReadPlayerTeams`，原有的号不变；`go/proto/match/match_internal_grpc.pb.go` 里有 `ReadPlayerTeams`。**跑完这一步之前，`go/guild` 和 `go/match` 编译不过**：代码已经在用这个新接口。然后在同级 `mmorpg-client` 里：

```powershell
.\gen.bat client
```

预期末行 `All table + protocol generation and client compile checks passed.`。在 Unity 的 Test Runner 里跑 EditMode `GuildWarClientAndUiTests`，应全过。回到本仓：

```powershell
foreach ($m in 'shared','guild','match','trade','payment') { Push-Location "go/$m"; go build ./...; if ($LASTEXITCODE -eq 0) { go vet ./... }; if ($LASTEXITCODE -eq 0) { go test -count=1 ./... }; "== $m exit=$LASTEXITCODE"; Pop-Location }
```

```powershell
Push-Location robot; go mod vendor; go build ./...; if ($LASTEXITCODE -eq 0) { go test -count=1 ./... }; if ($LASTEXITCODE -eq 0) { go build -o robot.exe . }; "== robot exit=$LASTEXITCODE"; Pop-Location
```

预期六行都是 `exit=0`。真库用例要先停掉开发环境（它占着 2379 端口）：

```powershell
python tools/scripts/go_real_db_tests.py go/guild go/match go/trade
```

预期退出码 0，没有未登记的跳过。这一轮新加、改过的用例：

| 模块 | 用例 |
|---|---|
| shared | `TestServicePoolsAcceptEveryFixedStatement`、`TestReaderClassification` |
| guild 数据层 | `TestEnsureZoneLeylines_BuildsOnlyTheMissingRows`、`TestWarBatchReads_KeyedByPlayer`、`TestListLostBattles_BothSides`、`TestClaimSiegeAlert_OwnerOnlyOncePerMinute`、`TestUpsertPlayerStance_PeaceWaitsForTheCooldown`、`TestPostBounty_OnlyOfficersPostForTheGuild`、`TestTiDBPostBountyRefusesTheIssuersOwnAccount` |
| guild 逻辑层 | `war_roster_test.go`、`war_reads_test.go` 两个文件；`TestWarStartIntegration*` 里的组队、踢馆警报、追杀令资格、免战冷却、离帮后领分红、一键开战、附近的人、总览八条 |
| match | `TestReadPlayerTeamsNeverAnswersFailureAsNoTeam`、`TestBindRankBoardWaitsWhenTheSeasonCannotBeRead`、`TestJianghuDuel_GuildReadFailureSendsNoInvite`、`TestTournamentJoinEntriesRefuseWhenTheZoneCannotBeRead` |
| payment | `TestGoogleFinalizeAndRefund`（加了「查不通就不发起」） |
| robot | `TestGuildSmokeConfigAccounts` |

部署脚本多渲染了一段 `FriendRpc`，跑一遍它的契约测试（396 条，每条都要起子进程，本机可能要一两个小时；推送后 CI「部署配置契约测试」也会跑，约 18 分钟）：

```powershell
pwsh -NoProfile -File tools/scripts/tests/k8s_deploy_contract.tests.ps1
```

最后起服、过门禁。这一轮没有改表；同一个工作区里收件箱那一轮换了索引，建过表的开发库要先清库，或者照[收件箱手册](../ops/player-inbox-runbook.md) §12 重建那条索引，不然收件箱服务不肯启动。

```powershell
pwsh -NoProfile -File tools/scripts/build_and_start_game.ps1
```

```powershell
pwsh -NoProfile -File tools/scripts/smoke_gate.ps1
```

预期 `Scenarios: 28 of 28 passed`、末行 `SMOKE_GATE_OK`；`guild_smoke` 的输出里有 `GUILD_SMOKE_WAR_OK`。

**红了怎么分**：

| 看到的 | 是什么 |
|---|---|
| `ReadPlayerTeams` 未定义 | 第一步没跑完 |
| `the service connection pool refuses this statement` | 有人写了校验不认的语句，报错里有文件和行号。改写它，或者让 `statement.go` 认识它；不要给守卫加例外 |
| 规则五报某一处丢掉了错误 | 脚本头注释里写了怎么改、什么时候才能登记 |
| `GUILD_SMOKE_WAR_FAIL step=W0-level` | 场景服不在开发模式，或没放行客户端的 GM 消息 |
| `step=W3` | 帮会读不到对方的等级。先看 guild 日志里 `[GuildWar] read levels`，再看场景存盘有没有失败 |
| `step=W4-start` | 开战被拒，`reason` 里带着提示码。要是「服务繁忙」，看 guild 日志里是读队伍失败还是 match 拒的 |
| `step=W5-settle` | 打完没结算。看 guild 日志里这个局号的报错，再看消费组 `guild-trial` 在不在 |
| `step=W6` | 江湖恩怨录打不开，看 match 日志 `[jianghu]` |
| `log …: N line(s) match go-error-level`，行里是 `formation audit failed` 或 `deadline-abort audit failed` | 匹配的对账又失败了，把那一行交回 |

**10. 已做的检查、没验证的**

- 只读检查在 12-25 的最后状态上都通过：Go 格式、日志英文、SQL 读上界与行锁（含新的规则五）及其 15 条单测、热索引、上线后改不了的参数、注销清单、真库用例登记、提交完整性、门禁契约测试（23 条）、文档路径与索引；拿校验函数的等价扫描过了一遍全仓语句，1,867 条全部放行。
- 部署契约只挑了和帮会、好友接线有关的 9 条跑，都通过；全量 396 条没有跑。
- 改过的 Go 文件里，引用别的包的名字逐个核过有没有声明：缺的只有还没生成的 `ReadPlayerTeams` 一组。这代替不了编译。
- `check_commit_completeness.py` 现在是绿的。第一步生成协议之后，它会报 `robot/vendor` 落后，跑完 robot 那一步的 `go mod vendor` 就一致。
- **没有编译，没有跑 Go、客户端的测试，没有真跑冒烟。** 第 4 条的数字是数代码数出来的，没有压测。

**Python 版**：有第 3 条里的两处，生死状查帮会、Google 退款，已改并补了用例；相关的 8 条用例实跑通过。没有语句校验这一层，野外图只有一份清单，读也是成批的，其余几类没有。还差两件，12-25 都转给了「Python 版跟上四张战斗表的改动」窗口：

- 帮战的参战规则（第 6 条），照实施计划「参战名单规则」一节做。
- 生死状的三项检查没有接到正式进程：拉黑、免战与资费、是不是同帮小队。`match_service.py` 建 `JianghuManager` 时没有传，而没传就当作通过。好友服、场景服、帮会服那一头的接口都已经有了，只差接线。

**Java 版**：登记在 Java 仓 `PARITY.md`。要做的是第 3 条里 Google 退款、生死状查帮会两处，和第 6 条的参战规则；野外图清单、批量读、赛季榜绑定没有这些问题。

### C. 故障注入矩阵

三个脚本化的场景，各自输出退出码：

1. 机器人在线时强杀场景服与场景管理，重启后第一次进场就成功、不出现 3023（12-09 事故）；
2. 建房前、建房中、建房后分别强杀战斗服并重启，再各做一次同时重启匹配服：约 40 秒内作废，能重新开局（A2；12-11 修订：「约 40 秒」没算取证退避，按新实例就绪起算的上界约 70 秒，见下文「C 的落地」）；
3. 网关崩溃后，卡在孤儿会话 30 秒租约到期的那一秒重登：一次成功、不出现 3023（§6.2）。

仓里可参照的现成做法：`robot/ownership_fault_fullstack_test.go`、`tools/scripts/currency_crash_window.ps1`、[跨区故障演练手册](../ops/cross-zone-failure-test-runbook.md)。

#### C 的落地（2026-12-11）

三个演练脚本、共用库、机器人的 `fault-drill` 模式和判定逻辑的契约测试已写。**契约测试 36 条在 Windows 上全过（不起服、不构建，Claude 跑的）；三个脚本除语法解析外没有执行过；机器人新代码、战斗服故障点和 Go 修复都没有编译，C++ 与 Go 单测没有运行，全部待 Gemini 首次实跑。**（2026-12-18 补：12-11 晚第二轮之后契约测试是 38 条，在 CI「部署配置契约测试」上全过，run 48944872056；三个演练脚本仍没执行过。）写演练时顺带查出两处代码问题（本节末「演练查出的两处问题」），已在 `main` 的工作区里改掉，同样未编译、未运行。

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
| `tools/scripts/tests/fault_drill_judgement.tests.ps1` | 不起服的契约测试 36 条（12-11 晚起 38 条，CI 通过）：喂样例日志跑判定；日志解码、跟随读和按日志类别判红；三个脚本语法解析；判定认的日志原文、故障点原文与阶段文件名仍在对应源码里 |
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
| 1 | 约 2~3 分钟（2026-12-22 重估，没跑过：旧场景服的注册几秒就被同机别的节点撤掉；撤不掉时等它过期，最长 60 秒，共 3~4 分钟） | `FAULT_DRILL_PASS scenario=scene-restart player_id=… enter_elapsed_ms=<几百> path=owner-replaced`（12-11 晚起补起完立刻进场，login 替玩家等过屏障：`… enter_elapsed_ms=<至多约 20000> login_waited=True path=owner-replaced`；12-22 起 `path=session-cleanup` 也算通过，见下面「判定」） |
| 3 | 约 3~4 分钟（2026-12-22 重估，没跑过：死网关的注册几秒就被撤掉，再过清扫器至多两拍；撤不掉时等它过期，共 4~5 分钟） | `FAULT_DRILL_PASS scenario=gate-orphan-lease player_id=… cleanup_window_s=<约 2> enter_elapsed_ms=<约 3000> pending_rounds=<3~4>`（12-11 晚起结果行报 `login_waited=True`，不再报 `pending_rounds`） |
| 2 | 每格 3~6 分钟，六格约 20~35 分钟（2026-12-22 重估，没跑过：旧注册几秒就被撤掉，「建房中」两格不用再各多等 3 分钟；撤不掉时那两格各多等 1 分钟） | 每格一行 `FAULT_DRILL_CELL_PASS scenario=battle-crash match_restart=… point=… … landed=…`（也写进 `cells.txt`），最后 `FAULT_DRILL_PASS scenario=battle-crash cells=6 landed=<逐格落点，与时点一致> passed=6` |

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

做法：hold 腿进场 → 记下场景服的注册 → 强杀场景服与 scene_manager → 等旧场景服的注册从 etcd 过期 → 重跑 `start_game.ps1` 补起 → 再等 25 秒 → enter-once 腿用同一账号重登（顶掉 hold 那条连接），只发一次 `EnterGame` → 判定。（12-11 晚修订：不再等 25 秒，补起完立刻进场；屏障这时还没过，login 替玩家在服务端等，玩家只点一次。机器人等进场的上限改为 45 秒。）

时点怎么卡：

- **补起之前等旧注册过期**。新场景服取最小的空闲节点号；旧注册还占着号时，它拿到的是另一个号，scene_manager 走的是「节点已判死」的放行，碰不到 12-09 修的「原节点号被新进程顶替」那条路径。本机注册租约 60 秒，脚本最多等 120 秒（2026-12-22 前是 180 秒与 240 秒）。脚本不撤销租约：要演练的就是没人替崩溃的进程收尾。（2026-12-22 起，同机还活着的 C++ 节点几秒内就会替它撤销，这是产品自己的行为，见 [cross-zone-scene-travel.md](cross-zone-scene-travel.md) §11.9；脚本等的还是同一件事：旧注册消失。）
- **补起后再等 25 秒才进场**（12-11 晚已改为立刻进场，见上）。屏障 20 秒，从「scene_manager 起来」与「新场景服注册」两者里晚的那个算起；屏障没过时被挡是事故报告登记的残余（scene_manager 起来不满 20 秒），不是这次要验的。修复之前屏障从第一次有人来进场才起算，等多久第一次进场都会被挡，所以这 25 秒不会把回归藏掉。

判定：第一次进场成功、客户端没收到进入场景失败的提示；login 没有这名玩家的进场失败，没有任何带 `reentry barrier` 的行（12-11 晚修订：login 替玩家等屏障时会带出 scene_manager 的拒绝原文，这一条不再判红；改为要求 login 有 `[enter-scene] scene_manager asked for a later resend of EnterScene; waiting`，没有则退出码 2，结果行带 `login_waited`）；scene_manager 没有「屏障从现在起算」（修复之前的行为）；scene_manager 有这名玩家的 `[OwnerReplaced] Location owner process was replaced … treating as unowned` 才算走到（`path=owner-replaced`），走的是节点判死的放行、或根本没有放行日志，退出码 2。另对 login、scene_manager、player_locator、场景服、网关做最小的通用判红：Go 的 `panic:` 与 `fatal error:`、MySQL 1792 / 1364 / 1213、C++ 的 `Check failed` 与 `Assertion failed`（自带实现，不依赖本节 B 的门禁）。

**2026-12-22 修订**（脚本与判定单测已改，未运行）。旧注册一消失，网关约 3 秒后就会断开留在线上的玩家（[场景进程没了，玩家怎么自动回来](scene-node-loss-player-recovery.md)），hold 腿的 30 秒断线租约从那一刻开始走。判定跟着改两处：

- **网关必须断开 hold 腿**：网关日志里要有这名玩家的 `[SceneEntry] scene node is gone and no new route arrived, …`，没有就判失败。真实客户端靠它才会重连，没有它画面会一直冻着。
- **`path=session-cleanup` 也算走到**：补起超过约 30 秒时，断线租约先到期，login 等的不是 scene_manager 放行，而是 player_locator 清完上一条会话；清理也要等同一道再入屏障，等的是同一件事。判据是 login 有 `[enter-session] previous session cleanup is still pending`，并且 scene_manager 有 `[LeaveRelease] keeping location until the holder releases`。
- 没有采用：连网关一起杀（成了整服重启，看不出网关会不会主动断开）；另写第四个演练、每区起两台场景服（验的是改派到别的节点，[测试手册](../ops/cross-zone-failure-test-runbook.md)场景 E 已经是它）。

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
- **立刻补起、不等旧注册过期**：新实例在原地址（本机战斗服固定端口 20010）应答，match 取证看到的是 E1（原地址上是另一个实例）。等注册过期再补起就只剩 E2，每格多等 3 分钟，也碰不到下面的问题 A。（2026-12-22 订正：当时没看出来，新实例要先在 etcd 占到 20010 才能监听，而这把键还挂在死进程的租约上，实际照样要等旧注册过期，最多 180 秒，本机日志里就有等了 87 秒的。现在同机的 C++ 节点几秒内就撤掉死进程的登记，这一条才名副其实，见 [cross-zone-scene-travel.md](cross-zone-scene-travel.md) §11.9。补起要几十秒，match 因此常常先看到 E2（注册已不在、地址拒连），结论与 E1 相同。）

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
- **代价**：「建房中」两格各多等一次旧注册过期（本机当时 180 秒），六格从 20~35 分钟变成 26~43 分钟。（2026-12-22 起旧注册几秒就撤掉，这份代价基本没有了。）

判定（每格）：

- 开战成功的局要么正常打完、要么被提前作废，否则就是冻到权威截止（事故那一局的症状）；
- 机器人最后正常打完一局，这一局在 match 日志里有开战记录、没有被作废；请求建房后时，持有的那一局必须被提前作废；
- 建房中：故障点那一局（fired 行里的局号）必须被提前作废，并且 match 里没有它开战成功的记录（应答没发出去，match 不能当它开战成功）；故障点没触发（没有 fired 行）这一格就失败；
- 落在建房中、建房后：作废之前有同一实例的 `confirmed gone`；作废不晚于就绪后 75 秒（落在建房中且 match 也重启时再加 120 秒）；作废与就绪都发生之后 60 秒内开出新局（2026-12-22 改，原来只从作废算：旧注册几秒就撤掉以后，作废可以早于就绪，那段时间没有战斗服、开不出局，会误报失败）；
- 落在建房前：就绪后 60 秒内开出一局；
- match 出现 `answered after it was confirmed gone`（两次观察都错、撤回了确认）即失败；另对 match、战斗服做通用判红。

**作废期限为什么是就绪后 75 秒，而不是上面写的「约 40 秒」**：设计文档第 7 节的 30~40 秒是从「原地址上已经有新实例应答、第一次观察就看到 E1」算的。本机用 `start_game.ps1` 补起要几十秒，这段时间原地址拒连、旧注册还在册，每次观察都判不了，取证节拍已从 5 秒翻倍退避到 30 秒；新实例就绪后的第一次观察最多再晚 30 秒，加复核 30 秒、到点没问到的重试 5 秒和事务，按就绪起算的上界约 70 秒。这是口径，不是缺陷，不改代码；结果行打印实测的 `abort_after_ready_s`。（2026-12-22：旧注册几秒就撤掉以后，补起途中就能判出 E2，作废通常早于就绪，这个数会是负的；75 秒是撤不掉时的上限，不变。）match 也重启且落在建房中时，新进程要等旧进程持着的工作租约（120 秒）到期才恢复这一局，所以期限再加 120 秒。[battle-instance-loss-early-abort.md](battle-instance-loss-early-abort.md) 第 7 节末尾已补这段口径。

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
- **网关立刻补起**：清扫器按实例认死网关，新旧网关同时在册不影响它；反过来，在册的网关一个都没有时，存活集闸门（`shared/liveview`）会一直压住、不判任何网关死。孤儿行最早在旧注册过期（≤60 秒，2026-12-22 前 180 秒）之后、再过清扫器至多两拍（每拍 60 秒）出现，脚本最多等 240 秒（原 360 秒）。（2026-12-22 起旧注册 3~9 秒就被撤掉，孤儿行在杀掉后约 1~2 分钟出现，再过 30 秒租约到期。补起网关要赶在那之前做完：平时只要几十秒；万一没赶上，login 没有等待日志，退出码 2，重跑一次。）
- 孤儿行出现后才让 enter-once 腿登录：离租约到期还有约 30 秒，登录一两秒就够。
- **待命期间连接靠机器人的心跳保活**（第二轮按代码核对，没有实跑）。待命最长约是孤儿行出现到租约到期的 30 秒，再加清理轮转的 0~16 秒。
  - 机器人验签成功就起心跳 goroutine（`robot/pkg/heartbeat.go` 的 `onVerified`），与收包循环无关；enter-once 腿等放行文件时照常发。
  - 网关这边（`cpp/nodes/gate/handler/rpc/client_heartbeat.h`）：空闲 30 秒断开，任何一帧都重新计时；验签后 60 秒内必须登录成功一次，按距验签的时长算，心跳不续。待命之前已经登录，这一条已经满足。
  - 登录之后到 `EnterGame` 之间没有找到别的超时。

判定：第一次进场成功、客户端没收到进入场景失败的提示；login 没有这名玩家的进场失败；login 有 `[enter-session] previous session cleanup is still pending, waiting before redoing the commit`，且之后有 `EnterGame complete`；没有这条等待日志则退出码 2。结果行另报 `cleanup_window_s`（「等持有者释放」到 `lease expired` 的间隔）和 `pending_rounds`（login 等了几轮；12-11 晚起改报 `login_waited`，login 只在第一次等待时打一条日志，数不出轮数）。

否决的做法：数 30 秒（上面说过，卡不准）；连发几次 `EnterGame`（总有一次能进，被拒的那一次就看不见了）。

**演练查出的两处问题**（已在 `main` 的工作区里改，未编译、未运行）

- **问题 B：只有网关崩溃时，「清理中」持续 30~46 秒，login 的 5 秒等待盖不住，重登仍收到 3023。**（12-11 晚起 login 等 25 秒、清理按屏障剩余时间排；12-13 又查出那 1.1 秒里有 1 秒是 Kafka 写入白等的批超时，见[位置释放绑定](location-release-binding.md) §19.9。） [位置释放绑定](location-release-binding.md) §19 的等待按事故实测的 1.1 秒定，那一次场景服也一起重启了，离场一次就成。只杀网关时场景服还活着、实体没人释放，租约到期清理的第一次离场回「等持有者释放」，认领保留到 30 秒超时、再等轮转（最多 16 秒）才重试。第一轮改为第一次就把重试提前到 2 秒后，并到点叫醒清理器（`hastenFirstHolderReleaseRetry`），之后按认领超时。这留下两处退化：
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
    - 读到提示，就把这条认领的截止续到提示之后，并到点叫醒本进程处理这个 slot（`scheduleHolderReleaseRetry`，2026-12-22 改名 `scheduleCleanupRetry`：通知失败也用它，10 秒后重试）。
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
- **问题 A：战斗服崩溃后立刻重启，死实例的注册过期之前（本机最长 180 秒）可能一局都开不出来。** 选点在同机房负载相同时取节点号小的，重启出来的新进程拿到的是更大的号，死实例的注册会一再被选中；建房前的能力查询打到原地址，拒连或者应答的是新实例（实例号对不上），本局干净失败回队，但不熔断这个实例，下一拍又选中它。作废的局放出来的人同样排不进新局。第一轮改为能力查询失败也熔断该实例 30 秒（`gather.go` 里 `queryOutcomeCapability` 失败的分支调 `Placement.MarkUnavailable`，与「节点不接新房」同一处理）。留下的代价是熔断到期后死实例会再被选中、再坏一局，直到注册过期。（2026-12-22 补：重新拉起的战斗服启动时就撤销死实例的登记，这个窗口从最长 180 秒缩到一两秒，见 [cross-zone-scene-travel.md](cross-zone-scene-travel.md) §11.9；熔断照旧保留，管的是没人重新拉起的情形。）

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
6. `pwsh -NoProfile -File tools/scripts/tests/fault_drill_judgement.tests.ps1`（Claude 已在 Windows 上跑过 36 条；12-11 晚起 38 条，CI 上全过）。推送之后看 CI「部署配置契约测试」`rest` 那一台，这个脚本第一次在 Linux 上跑。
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

### D. 真库用例自动跑（2026-12-24，Claude，Opus 5.6 Max）

**问题**：A 节那张表的第三、四行（带构建标签的 373 条，没配地址就跳过的约 980 条），从来没有一次「全跑过、没有跳过」的记录。没人跑全，是因为太难跑对：

- 地址变量有十几套名字，每个包认的格式还不一样：有的要带库名，有的只要端口，有的把地址写死在用例里。
- 写者资格夹具要先设六个变量，再建一个只有当前账号能读写的目录。漏一个就报错或者跳过。
- 命令写在各份交付说明里，各写各的，写漏了也没人发现。收件箱和帮会两次交给 Gemini 的真库命令都漏了夹具这一步，**那些命令作废，改用下面这一条**。

**做法**：收成一张表、一条命令、一个守卫。

```powershell
python tools/scripts/go_real_db_tests.py go/guild go/match
```

不带模块名就是全部，`--run <用例名>` 只跑一条。

| 是什么 | 文件 |
|---|---|
| 表：哪个模块的哪些包、起哪些容器、配什么环境变量；跑不了的写明原因 | `tools/scripts/go_real_db_tests.py` 的 `SUITES`、`NOT_RUN` |
| 命令：起一次性容器、建库、跑用例、删容器、给结论 | 同一个脚本 |
| 守卫：带构建标签的、看环境变量决定跳不跳的测试，表里都要有；没有就红 | `tools/scripts/tests/test_go_real_db_suites.py` |
| CI：一个模块一个作业，跑的就是同一条命令 | `.github/workflows/go-real-db-tests.yml`（「Go 真库用例」） |

**几个决定**：

- **没登记的 SKIP 判红**。绿了必须等于真的跑过。各包原有的十几个 `*_REQUIRE_*` 开关只管自己那个包，漏设一个又回到静默跳过；现在由跑的那一头统一数，开关基本不用设。
- **守卫顺着同包的调用找**。读地址和跳过常分在两个函数里，只看「同一个函数里两样都有」会漏掉新写的包；放宽到「整个包里两样都有」又会误伤，例如 `go/chat` 拿环境变量起子进程的用例。
- **直接判红，不放观察窗口**。从没跑过的用例第一次跑，多半会红几条，那几条正是要找的问题；放观察窗口就没人看（第 4 节第 1 条）。
- **每组起全新的容器，跑完删掉**。不碰开发库的数据，组与组之间也没有残留；代价是每组都要重新等库起来。
- **要更快就加机器，不改脚本**。同一组的包共用一套库，在一台机器上一个接一个跑，才不会互相干扰；模块之间没有共用的东西，CI 上各占一台机器。
- **镜像版本只写在 `deploy/` 的 compose 里**，脚本去那里读。开发环境升级，测试跟着升。
- **CI 不设路径过滤**。哪些改动会碰到存储是列不全的，漏掉的那次正好没人跑。main 上也不取消正在跑的那次：推得勤时每次都取消，就永远没有一次跑完。

**表里不容易看懂的几处**：

- `go/data_service` 按库拆成两组：大部分用例在 MySQL 上跑，`TestTiDB*` 在 TiDB 上跑。`LOCK_TOUCH` 这个锁原语要列级授权，TiDB 8.5.6 才有，我们钉的是 8.5.5，所以只在 MySQL 组验。
- 发号器用五个 etcd：两对本地的，加一个全局登记处。两对用同样的引导令牌，就是同一份清单部署到两个 K8s 集群的样子：两边报的集群号相同，光看集群号认不出是两套，这是最难防的一种。
- 三个 Kafka broker 共用一个容器的网络。broker 之间按各自宣告的地址互联，宣告的又得是本机测试程序连得上的 `127.0.0.1`。

**没有覆盖的**（原因都写在表里）：

- 要整套服务在跑的：全栈、故障演练、机器人场景。它们归 B 和 C。
- 分几段、中间要人动手的：发号器的 etcd 快照恢复演练、带双向 TLS 的登记处。
- 只能对着真实环境跑的：登录口令库的只读核对、数据一致性检查里读正式全局库的那一条。
- 对端是 C++ 进程的：`go/shared/grpcinterop`。

**没有采纳的做法**：

| 做法 | 原因 |
|---|---|
| 每个包用 testcontainers-go 自己起容器 | 每个模块多一个依赖，近两百个文件的门控都要改。用例只认地址就够了，容器的起停放在跑的那一头，一个文件管完 |
| 用 GitHub Actions 的 `services:` 起库 | 本机用不了，会变成两套。CI 红了，本机要能用同一条命令复现 |
| 逐个包写起库脚本，或者继续写在交付说明里 | 就是现在的样子 |

**谁跑、何时跑**：

- **提交前**：改过存储、Redis、etcd、Kafka 读写的模块，Gemini 在本机跑上面那条命令。先停掉开发环境，它占着 2379 端口。
- **推送后**：CI 对每次推送和每个 PR 全跑，推送的那一方看结果。

**红了怎么办**：

| 输出里写的 | 是什么 | 怎么修 |
|---|---|---|
| `fail <用例>` | 代码或用例真有问题 | 本机加 `--run <用例>` 复现，修到绿 |
| `skip <用例>` | 这条没跑到：少配了变量，或者这里确实跑不了 | 把变量加进那一组；确实跑不了的，登记到 `allowed_skips`，写明原因 |
| `unfinished <用例>` | 超时，或者测试进程崩了 | 看它后面打印的输出 |
| `is not ready after` | 容器起来了但没就绪 | 看后面打印的容器日志 |
| `already in use`、`port is already allocated` | 端口或容器名被占 | 停掉开发环境；上次被强行结束留下的 `go-real-db-*` 容器，手工删掉再跑 |
| 守卫说没有哪一组会跑某个文件 | 新写了真库用例，没进表 | 加进 `SUITES`；这里确实跑不了的登记到 `NOT_RUN` |

**还没有验证的**：Claude 只跑了守卫、判定函数的单测和 `--list`，并逐个读过每组用例的入口，核对它认哪些变量、什么格式。MySQL、Redis（含 Cluster）、单节点和三节点 Kafka、etcd、发号器那五个 etcd，这几种容器用脚本自己的函数在本机起停过：能就绪、能读写、删得干净。TiDB 的容器没试（镜像不在本机）。这些用例一条都没有实跑（AGENTS §10.1），推送前先由 Gemini 在本机整个跑一遍。

**有没有漏**（2026-12-25 核对）：写 A 节的窗口另数了一份清单，228 个文件、1352 条，逐个对过，要么有一组在跑，要么登记了为什么跑不了。再按每组选中的用例逐条推算，需要的地址变量都设了，没有发现会意外跳过的。

**Java 版**：没有对应的问题要同步。Java 的真库用例怎么进 CI，随 A 节末尾那几个模块一起留 TODO。

## 8. 漏洞分析：今天落的检查挡不住什么

- `test_cpp_obj_freshness.py` 看修改时间，不看内容。看不到宏拼出来的 `#include` 和仓外的头文件（vcpkg、SDK）；升级第三方库之后仍要整体重编。头文件按路径后缀匹配，同名的都算，只会多报。
- 只读事务的源码扫描只认 `TxOptions{... ReadOnly: true}` 这种字面写法；别的写法由驱动层的拒绝在运行时兜底（12-11），但要那条代码路径真被测试或冒烟走到才会报。
- 接线测试核对的是「源码里有这次调用、顺序对」，不证明跑起来的行为；行为要靠第 7 节 C 的演练。
- 启动收尾的红字只对读输出的人和 AI 有用，不改退出码：可选服务被跳过时仍然退出 0，这是启动脚本既有的取舍（为一个聊天服务拒绝启动会让登录、匹配一起不可用）。要退出码的是第 7 节 B 的冒烟脚本。
- 短重连在租约末尾的窗口 12-11 已处理（[位置释放绑定](location-release-binding.md) §19.5）。`Reconnect` 结果未知（超时、断连）时「未知但已经提交」的既有缺口还在（[scene-enter-chain-residuals.md](scene-enter-chain-residuals.md) §2.8）。
- CI 跑不了起服冒烟，第 2、3 档只能在本机由 Gemini 跑，仍然依赖流程里有这一步。真库用例 2026-12-24 起 CI 会跑（第 7 节 D）。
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
