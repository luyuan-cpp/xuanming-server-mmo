# Go 错误值文案英文化：口径、改法与核查流程

> 负责人 2026-12-07 定：Go 的错误值文案与日志一样用英文（AGENTS §2）。守卫 `tools/scripts/check_log_text_english.py` 的文件头是范围的权威说明，本文不重复范围清单。本文记录三件事：为什么这样定；怎么改才不改变行为；守卫看不到的地方怎么查。另附各模块的英文术语表。
>
> 全仓按目录分窗口推进，进度见 [data-overwrite-rollback-audit-r2-20261019.md](data-overwrite-rollback-audit-r2-20261019.md) §3.13 末与 PROGRESS。本文的 §5、§6 先写了 go/match；其它模块改完后，把自己的术语表和结果追加在后面。

## 1. 决定与理由

- **错误值最终都会变成日志**。`%w` 把下层错误拼进上层错误，再写进日志；跨服务调用时，错误又作为 gRPC status message 传给调用方，调用方再记一遍。日志已经要求英文，错误值不改，日志里照样中英混排。
- **玩家看不到错误文案**。玩家看到的文字只走 tip 码与本地化表：gate / scene 给客户端回的是 tip ID（`error_message().set_id`），不转发 gRPC status 文本；match 给客户端的响应只带 `tipErr(...)`。所以把错误文案改成英文不影响玩家，也不需要为玩家登记例外。
- **机器比对的文本不随翻译改**。少数文本被别的进程按原文比对，例如 match 的 `battleNotAllocatableMessage = "battle_not_allocatable"`，C++ `battle_node.cpp` 按原文比对它。这类文本应当是机器可读的英文常量，判断方式是「状态码 + 常量全等」，不能靠一段人读的句子。中文包装错误改英文时，要把常量原样拼进去，例如 `"battle node temporarily not allocatable (" + battleNotAllocatableMessage + ")"`。

## 2. 改法：只改字面量，不改行为

- 只改字符串字面量里的中文。以下都不动：
  - 构造方式（`errors.New`、`fmt.Errorf`、`status.*`）；
  - `%w` 包装、格式动词与参数顺序；
  - 哨兵变量名、返回值和控制流。
- `errors.Is` / `errors.As` 按身份和类型判断，不看文本，所以改哨兵错误的文本不会改变行为。会受影响的只有按文本断言的测试和引用原文的文档，见 §3。
- 英文写法（Go 惯例）：
  - 小写开头，结尾不加标点。专有名词、缩写、配置键名和标识符可以大写开头，例如 `Team.Voice.LiveKit.ServerURL is required ...`。
  - 保留既有前缀，例如 `match: `、`team: `、`scope: `。
  - 包装链路写成「动作 + 对象: %w」，例如 `read player session: %w`、`register TeamNodeService: %w`、`verify global match authority schema: %w`。RPC 失败写 `<Name> RPC failed: %w`。
  - 写出对象和状态，不写光秃秃的 failed，例如 `team: version exhausted`、`spectate ticket secret not configured`。
  - 沿用代码里已有的英文术语（§5）。同一个概念全仓只用一种说法。
- 「区」有歧义，要按代码上下文分清：
  - 区服是 zone，例如 `home zone`、`launch roster spans different zones`；
  - 地域或机房是 region，例如 `CrossRegionWaitSeconds`、`PhysicalRegion` 一侧的 `cross-region formation`；
  - 大区是 zone group。

## 3. 改前核查（每条都做）

1. **正向检索**。取字面量里不少于 4 个字的中文片段，在 `go/`、`robot/`、`tools/`、`cpp/`、`java/`、`deploy/`、`docs/`、`proto/`、`data/` 全仓搜索，命中后按下表处理：

   | 命中的情况 | 处理 |
   |---|---|
   | 测试按这段文案断言 | 断言改成新的英文片段 |
   | 跨进程按原文比对 | 两边一起改，或者都不改，并记录下来 |
   | 原样给玩家看 | 保留中文，在 `tools/scripts/log_text_english_allowlist.txt` 登记例外，格式为 `路径<TAB>原文片段<TAB>原因` |
   | 文档引用了原文 | 同步文档 |

2. **反向扫描**。取各测试断言调用（`Contains`、`ErrorContains`、`EqualError`、`Equal` 等）里的中文片段，逐条和待改字面量比对。正向检索只搜不少于 4 个字的片段，2～3 个字的短片段断言要靠这一步找出来。
3. **文档引号扫描**。在 `docs/` 里查「」、反引号和引号包住的旧文案。
4. **间接字符串追踪**。守卫看不到这类字符串，查法见 §4。

测试夹具里自造的中文错误不用改，例如替身返回的 `errors.New("来源SQL提交未知")`：用例按 `errors.Is` 或状态码判断，不依赖文本，而且测试代码不在守卫范围内。

## 4. 守卫的盲区与补法

〔2026-12-22 更正：本节写的是 2026-12-08 时的守卫，那时以「守卫零发现」为完成标准还要人工补查。现在 Go 注释以外的中文字面量都要登记，存进变量、经过几层函数、跨包转手的都会报出来，不用再人工补查，见 §13.10。〕

守卫只认直接写在汇点调用里的字面量。以「守卫零发现」为完成标准时，还要人工补查。下表是各模块查出的守卫看不到的中文：前三行出自 go/match，后四行出自 go/trade 与它牵出的 robot、scene_manager。

| 形态 | 实例 | 处理 |
|---|---|---|
| 先存进常量或变量，再交给 `errors.New` | `go/match/internal/authority/policy.go` 的 `const policyMismatch`，后面 `errors.New(policyMismatch)` | 人工核对；已改英文，`policy_test.go` 断言同步为 `policy mismatch` |
| 自定义错误类型的 `Error() string` | `go/match/internal/logic/gather.go` 的 `outcomeAdoptionError.Error()`；`robot/commerce_mock_payer.go` 的 `commerceHTTPError.Error()` | 两处已改英文。**2026-12-08 守卫补上了这一类**：实现 error 接口的方法体当作汇点，单测 `test_error_method_bodies_are_reported`。同名的日志方法 `Error(msg string)` 与包级函数 `func Error() string` 不算 |
| 中文作为参数传进日志 | `go/match/internal/logic/tactical_puzzle_logic.go` 里 `joinRejection(derr, "残局开战暂不可用")`，这个 stage 只进 `logx.Errorf("... stage=%s ...")` | 人工核对；改成与其它调用方一致的 snake_case：`tactical_puzzle_direct` |
| 格式化包装函数：最后两个参数是 `format string, args ...any`，转交给错误构造或日志 | `go/trade/internal/commerce` 的 `notAllowed(format, args...)`，90 个调用点；`robot/ordering_smoke_groups.go` 的 `orderingStepFail` / `orderingReorderFail`，32 个调用点 | 都已改英文。**2026-12-08 守卫补上了这一类**，判据见下文「格式化包装函数的判据」。单测：`test_format_wrapper_calls_are_reported`、`test_format_wrapper_from_another_file_of_the_same_package_is_reported`。同日 robot 窗口把赋给变量的函数字面量（如 `fail := func(step, format string, args ...any)`）也纳入 |
| 写进落库记录、由运维工具打到标准输出的诊断 | trade 的 `markManual(r, w, reason, detail, now)`：detail 写进合同的转人工记录，`cmd/commercefix` 按 `quarantine: ... detail=%q` 打到标准输出。`ManualVerdict.Detail` 也由 `commercefix` 打印，并经 `logic/manual_contract_ops.go` 回给 GM 后台 | 属于 §2 说的「标准输出中的诊断信息」，已改英文：detail 7 条，Detail 5 条。守卫看不到，因为文本是普通参数和结构体字段 |
| 写进 RPC 应答字符串字段、由对端打进日志的诊断 | scene_manager 的 `errResp(code, msg)` 把 msg 写进 `EnterSceneResponse.error_message`。C++ scene 节点在 `cpp/libs/services/scene/player/system/player_lifecycle.cpp` 里用 `<< " msg=" << resp.error_message()` 原样打日志；玩家只看 `error_code` 对应的 tip。共 20 条：`enterscenelogic.go` 11 条；`channel_pick.go` 8 条，其中 5 条经 `rejectChannelPick` 的 message 参数；`home_zone.go` 1 条 | 2026-12-08 已改英文，判定过程见 §10.1。守卫看不到，要看对端怎么用这个字段才能判断 |
| 给玩家的「代码」字段里塞了中文展示文字 | trade `logic/rmb_logic.go` 的撤单回包 `RmbConsignmentView{State: "CANCEL_PENDING", Phase: "等待托管回退"}`。Phase 是机器码：商城对非 LISTED 状态写 phase = state，LISTED 时是 `PUBLIC_NOTICE` / `ON_SALE` / `ENDED`；客户端按子串 `NOTICE` 判断 | 改为 `Phase: "CANCEL_PENDING"`，与 State 同口径。展示文字只能由客户端按码查本地化表，约定写在 [jubaozhai-rmb-consignment-plan.md](jubaozhai-rmb-consignment-plan.md) §3.13。客户端现在直接显示 `{Phase}/{State}` 原码，这是既有的本地化缺口，另开客户端任务补 |

**格式化包装函数的判据**（`go_format_wrappers`，参照 go vet 的 printf 检查）：

1. 函数（含方法、泛型函数，以及赋给变量的函数字面量 `fail := func(...)`）的最后两个参数是 `F string, A ...any`（或 `...interface{}`），前面可以有别的参数，例如 `orderingStepFail(step, format string, args ...any)`。
2. 函数体里有一处 printf 类调用同时用到 `F` 和 `A...`。printf 类调用包括：`fmt.Sprintf`、`fmt.Errorf`、`fmt.Printf`、`fmt.Fprintf`、`status.Errorf`、`status.Newf`、日志的 `*f` 方法，以及另一个包装函数。允许 `"[migrate] "+format` 这类拼接。
3. 结果落到错误或日志上，满足任一条即可：
   - 这个调用本身是错误构造或日志；
   - 它嵌在错误构造或日志里面，例如 `fmt.Errorf("%w: %s", ErrX, fmt.Sprintf(format, args...))`；
   - 它是另一个包装函数；
   - 包装函数的结果类型就是 `error`。
4. 按包（目录）汇总，因为包装函数常定义在同包的另一个文件里。包级函数只与裸调用 `name(...)` 配对，方法只与 `x.name(...)` 配对。包装函数套包装函数的，迭代到不再增加为止。赋值闭包按变量名与裸调用配对，也按包汇总，不分析作用域（取舍见 §9.2）。

不算包装函数的有两类：
- 拼 SQL 的 `exec(query string, args ...any)`：它转交给 `db.Exec`，不是 printf 类调用。
- 只拼字符串的 `render(format string, args ...any) string`：结果去向不定，由调用方所在的汇点判断。

2026-12-08 全仓量过：认出 10 个包里的包装函数（含赋值闭包），补上后新增发现 0 条，因为调用点都已改完。这 10 个包里的包装函数是：
- trade 的 `notAllowed`；
- robot 的 `orderingStepFail`、`orderingReorderFail`，以及赋值闭包 `fail`、`pass`、`skip`、`skipAll`；
- tools/dbmove 的 `refusedf`、`unknownf`，tools/merge_zone 的 `refusedf`；
- db/cmd/migrate 的 `logf`；
- player_locator 的 `sessionChangedError`；
- scene_manager 的 `logOwnerAuthorityFailure`；
- client_rpc_router 的 `sampledErrorf`；
- guild/internal/data 的赋值闭包 `invalid`（`activity_repo.go`）；
- shared/idsegment 的 `Errorf`、`Infof` 方法。

守卫仍然看不到、留给评审的有两类（2026-12-08 时；2026-12-22 起由登记制覆盖，见 §13.10）：

- **参数不是 format + args 形态的包装函数**，例如 `reject(reason string)` 再写进日志。这类函数要逐个参数追踪去向才能判准；只看调用里有没有中文，会把交给应答字段的参数也算进去。例如 `rejectChannelPick` 的中文实际进的是 message 参数，不是写日志的 reason。2026-12-08 全仓量过：含中文的包里有 550 个这样的函数，候选调用点 5 个，全是 `rejectChannelPick`；逐个参数核对后，没有一个把中文交给写日志的参数。为零发现的一类加逐参数数据流分析不划算，所以不进守卫。
- **跨包调用的包装函数**：守卫逐包认包装函数，不解析 import。

查法：列出模块非测试代码里的全部中文字面量（可复用守卫的 `_go_tokens`），逐条看去向，只要流进错误或日志就改。下列文本不在范围内：

- （已修订）写本节时还列了 flag 帮助、工具用法说明和指标 Help，2026-12-18 起它们也在范围内，见 §13；
- 玩家可见内容，例如赛季名、邮件标题与正文、称号、昵称、内置配置数据；
- 返回后被调用方丢弃的说明文本，例如 `code, _ :=`。

## 5. go/match 英文术语表

| 中文 | 英文 | 中文 | 英文 |
|---|---|---|---|
| 终局 | terminal outcome / outcome | 原件 | original |
| 成局 | formation | 创建原件 | Create original |
| 完整结算来源 | completion source | 个人结算 | personal settlement |
| 终局发件箱 | outcome outbox | 摘要 | digest |
| 收据、回执 | receipt | 原字节 | raw bytes |
| 提交未知 | commit outcome unknown | 追认 | retroactive confirmation |
| 提前 ABORT / 截止 ABORT | early ABORT / deadline ABORT | 人工处置 | manual resolution |
| 匹配票 | match ticket | 在途票 | in-flight ticket |
| 建房 | battle room | 备战 | preparation |
| 整队 | whole-team | 名册 | roster |
| 归属区 | home zone | 大区 | zone group |
| 机房 | data center | 地域探测 | region probe |
| 跨区（地域） | cross-region | 世代 | epoch |
| 观战 | spectate | 观战凭证 | spectate ticket |
| 赛事局 | featured battle | 切磋 | challenge |
| 拒战 | decline-battle | 历练 | trial |
| 瑞兽迎春 | festival beast | 评级榜代次 | rating board generation |
| 投榜 | rating board publish | 角色护栏 | role fence |
| 原请求号 | original request id | 发号器 | allocator |
| 未装配 | not wired | 接流 | accept traffic |

## 6. go/match 结果（2026-12-07～08）

- **守卫发现**：402 条全部改完，涉及 62 个文件，剩 0 条，没有登记例外。
- **间接中文**：另改 3 处（§4）。
- **测试断言同步**（均在 `go/match/internal/` 下）：
  - `authority/completion_test.go`
  - `authority/manual_abort_test.go`
  - `authority/terminal_abort_test.go`
  - `authority/ready_recovery_test.go`
  - `authority/role_identity_native_test.go`
  - `authority/policy_test.go`
  - `logic/festival_beast_match_test.go`
  - `kafka/result_consumer_test.go`
- **文档同步**：
  - [match-formation-manual-abort-runbook.md](../ops/match-formation-manual-abort-runbook.md)
  - [cross-zone-matchmaking.md](cross-zone-matchmaking.md)（两处）
  - [horizontal-scale-logical-db.md](horizontal-scale-logical-db.md)
  - [battle-script-review-retention-handoff-20261126.md](../handoff/battle-script-review-retention-handoff-20261126.md)
- **顺带修**：`authority/direct_cancel_test.go`、`server/activity_cancel_tidb_test.go` 原来读的是全仓没人设置的 `MATCH_REQUIRE_TIDB`，所以「缺 TiDB 不得跳过」的守卫从未生效。已统一为包内其它用例用的 `MATCH_IT_REQUIRE_TIDB`。
- **未验证**：没有编译，也没有运行。交 Gemini 时，先在 `go/match` 下跑 `go build ./...`、`go vet ./...`、`go test ./... -count=1`。再在真 TiDB 上跑一次，不得 SKIP：设置 `MATCH_IT_TIDB=127.0.0.1:<端口>` 和 `MATCH_IT_REQUIRE_TIDB=1`，执行 `go test ./internal/authority/ ./internal/logic/ ./internal/kafka/ ./internal/server/ -count=1`。

## 7. 其它模块与 Java

- **其它目录**：guild、db、player_inbox、friend、scene_manager、login、mail、rank、client_rpc_router，以及 `tools/` 下的 proto_generator 与 battle_art_gen，由其它窗口按 §2～§4 的流程在改。进度以审计文档 §3.13 末与 PROGRESS 为准，各模块的术语表追加在 §5 后面。

- **跨模块同文案**：同一句话在几个模块里出现时用同一种译法。例如「先执行迁移计划再接流」，go/match 译为 `run the migration plan before accepting traffic`，`go/player_inbox/internal/inbox/role_authority.go` 也有这一句。
- **Java 版：TODO**。本专题没有改 Java 仓（`luyuan-java/xuanming-server-mmo`）。要做两件事，做完在 Java 仓的 `PARITY.md` 登记：
  - **定异常消息的口径**。C++ / Java 的 `throw` 目前不在守卫范围内。要定的问题是：会进日志或跨服务返回的异常消息，是否与 Go 错误值同口径改成英文。
  - **命令行帮助与指标说明照 §13 改英文**：启动参数、运维工具的帮助，Micrometer 的 `description`。口径已定，不用再问；译法照抄 §13.5～§13.8 的「可复用的译法」。本仓的 java/gateway_node 已改（§13.8）。

## 8. go/trade 术语表与结果（2026-12-07～08）

### 8.1 术语表

| 中文 | 英文 | 中文 | 英文 |
|---|---|---|---|
| 交易合同 | contract | 腿（资产操作分腿） | leg |
| 托管 | escrow | 托管完整快照 | escrow full snapshot |
| 扣款 | debit | 入账、发放 | credit |
| 缺口 | shortfall | 资产操作行 | asset op row |
| 部分到账（APPLIED_PARTIAL） | partially applied | 在途 | in flight |
| 角色护栏 | role fence | 原归属身份 | original identity |
| 改绑 | redirect | 人工终结 | finalize |
| 转人工 | manual（隔离记录 quarantine） | 补发 | reissue |
| 人民币寄售 | RMB consignment | 退回 | return |
| 商城发货意图 | mall delivery intent | 官方订单冲正 | payment reversal |
| 付款修订号 | payment revision | 货款（卖家所得） | seller proceeds |
| 拍品 | auction lot | 出价 | bid |
| 竞价退款 | bid refund | 作废拍卖 | void auction |
| 求购单 | wanted order | 履约 | fulfillment |

「部分到账」的腿可能是扣款，也可能是入账，所以统一译 `partially applied`。只有确知腿的方向时，才写 `partially credited` / `partially debited`。

### 8.2 结果

- **守卫发现**：265 条全部改完，涉及 27 个文件，剩 0 条，没有登记例外。
- **守卫看不到的中文**（§4），共改 104 处：
  - `notAllowed` 的 90 个调用点：`commerce/manual.go` 34 个，`manual_plan.go` 49 个，`official_reversal.go` 7 个。
  - `Rejection.Error()` 1 处，改为 `trade request rejected`。`Rejection` 带 tip 码，玩家只看到 tip。
  - 运维可见的诊断 12 条：
    - `markManual` 的 detail 7 条，分布在 `delivery_order.go`、`engine.go`（2 条）、`official_reversal.go`、`rmb.go`（2 条）、`wanted_skill_book.go`；
    - `ManualVerdict.Detail` 5 条，在 `manual.go`。
  - `RmbConsignmentView.Phase` 1 处：`等待托管回退` 改为 `CANCEL_PENDING`。
- **用词校正**：原先有 4 处把「部分到账」译成 `partially credited`，统一改为 `partially applied`。这 4 处是：
  - `engine.go` 的转人工说明；
  - `manual.go` 中 partial 动作的前置条件；
  - `official_reversal.go` 的两条拒绝。
- **同步**：
  - **测试断言**：`reconcile/pipeline_test.go` 跟随 shared 的新文案 `assetop: manual resolver not configured`。这处由 err-en-shared 窗口改，我已核对。go/trade 其余测试都不按中文文案断言。`commerce/manual_db_test.go` 断言的 `seller player=131` 出自 `role_authority.go`，原本就是英文。
  - **测试注释**：`commerce/tick_isolation_db_test.go` 引用的旧文案改为 `bid refund is missing the committed bid debit`。
  - **文档**：[jubaozhai-rmb-consignment-plan.md](jubaozhai-rmb-consignment-plan.md) 引用的「托管完整快照缺失」改为 `escrow full snapshot is missing`，同段过时的行号一并校正。
  - **robot**：`robot/mall_arrival_smoke_scenario.go` 排障提示里引用的旧文案已同步。
- **跨进程**：没有按原文比对的地方。Java gm_admin 只把 trade 回的拒绝原样显示给 GM 运维。
- **不在范围、未改**：
  - 测试夹具里自造的中文错误，只测 `errors.Is` 和分类；
  - Prometheus Help；
  - 命令行 flag 说明，以及 `assetopfix` 的用法文本。
- **未验证**：没有编译，也没有运行。交 Gemini 执行：
  - `go/trade` 下跑 `go build ./...`、`go vet ./...`、`go test ./...`；
  - `robot` 下跑 `go build ./...`、`go vet ./...`；
  - 跑 `python tools/scripts/check_log_text_english.py` 与守卫单测。
- **后续**：
  - 客户端把 RMB 寄售的 phase / state 原码直接显示出来，要另开任务按码本地化。
  - Java 版：TODO。要核对 Java 版 trade 有没有同类的中文转人工说明、预判结果和 Phase 文本（见 §7）。

## 9. robot（测试客户端）：口径、术语表与结果（2026-12-07～08）

### 9.1 额外口径

- **robot 的诊断都按日志处理**。robot 是测试客户端，下列文字只进它自己的日志（例如 `TRAVEL_SMOKE_FAIL step=… reason=…`、`[x-smoke] PASS step=…`），全部改英文：
  - 失败、通过、跳过的原因：`fail` / `pass` / `skip` 闭包与 `orderingStepFail` 的格式串；
  - 排障提示：`*TipHint`、`equipForgeResetHint`、`equipDisplayHint` 等辅助函数的返回值；
  - 超时描述：`travelSmokeDescribeTimeout`。
- **发给服务器的载荷保留中文**。帮会名、帮会公告、交易种子的 Summary / Description 是测试数据，用来走通服务器处理中文的路径，不是日志。robot 非测试代码里只剩这 10 行中文字面量：
  - `guild_activity_smoke.go:220`、`guild_economy_smoke.go:160`；
  - `guild_smoke_scenario.go:287`、`:310`、`:359`、`:430`、`:716`；
  - `ordering_smoke_groups.go:222`；
  - `trade_smoke_scenario.go:681`、`:682`。
- **提示串的拼接约定**：
  - 拼在 `tip=%d%s` 后面的提示自带前导空格和括号，例如 `" (kRateLimitExceeded: ...)"`；
  - 调用方已经用 `(%s)` 包住的提示（`actTipHint`、`actTrialTipHint`、`econTipHint`）不再带外层括号。
- **PASS 行的键用 snake_case**，例如 `first_login_domains_to_pull=`、`channels_keeping_first_channel_no=`、`digest_after=`、`reordered_rounds=`、`busy_retry_rounds=`。原来的中文键（如「待拉取域=」）改成键名后，日志可以直接按 `key=` 检索。
- **大小写随文件**：channel、sync 两个场景原来就用首字母大写的英文句子，沿用；其余场景按 §2 小写开头。

### 9.2 守卫补上赋值闭包（2026-12-08）

- **问题**：robot 有 37 个形如 `fail := func(step, format string, args ...any)` 的局部闭包，分布在 28 个文件里：`fail` 28 个，`pass` 7 个，`skip`、`skipAll` 各 1 个。各场景的失败、通过、跳过原因都经它们写进日志。§4 的包装函数判据原先只认具名函数和方法，函数字面量没有名字，被跳过。所以 robot 里中文最多的这批调用点，守卫一条也看不到。
- **补法**：`_go_assigned_name` 认出 `name := func(...)`、`name = func(...)` 与 `var name = func(...)`，把等号左边的变量名当作函数名，再套 §4 的同一套判据：参数形态、转交给 printf 类调用、结果落到错误或日志。以下几种不认：赋给字段的 `x.f = func(...)`、多变量赋值、立即调用或当参数传的函数字面量。
- **取舍**：闭包只在定义它的函数里可见，守卫却和对待具名包装函数一样按「同包同名」配对，所以同包别处若有同名的非包装调用会多报。全仓实测多报 0 条，因此先不做作用域分析；真出现误报时，再把配对范围收窄到定义它的那个函数。
- **实测**：在同一份磁盘快照上，对比认与不认赋值闭包两种情况：新增发现 0 条，减少 0 条。共认出 5 个闭包，即 robot 的 `fail`、`pass`、`skip`、`skipAll`，以及 `go/guild/internal/data/activity_repo.go` 的 `invalid`。它们的调用点都已是英文。
- **单测**：`test_format_wrapper_closures_are_reported`。去掉闭包识别后这条单测会失败，说明它确实钉住了这条判据。

### 9.3 术语表

| 中文 | 英文 | 中文 | 英文 |
|---|---|---|---|
| （gate）信封拒绝 tip=%d | rejected by the gate envelope tip=%d | （scene）业务拒绝 | rejected by the (scene) business logic |
| 被拒：tip=%d | rejected: tip=%d | 期望 …，实际 … | want …, got … |
| 等回包超时 | timed out waiting for the reply | 受理后失败 | failed after acceptance |
| 受理但 X=0 | accepted but X=0 | 需先导表 | export the tables first |
| 实例未初始化 / 实例被复制 | instance not initialized / instance duplicated | 清号 | reset the account |
| 人物背包 / 装备栏 | inventory / equipment bag | 背包存档 | bag save |
| 顶号 | logged in elsewhere | 重登 / 严格重登 | relogin / strict relogin |
| 归属区映射 | home zone mapping | 换手门 | handoff gate |
| scene 已解冻 | scene has unfrozen the player | 引导登录 | bootstrap login |
| 月卡 | AFK pass | 托管（月卡挂机托管） | hosting / hosted |
| 分线、线 | channel | 线号 | channel number |
| 强化石 | enhancement stone | 孔 / 镶嵌 / 取下 | socket / inlay / remove |
| 同批产物 | same build output | 种子脚本 | seed script |
| 乱序轮次 | reordered_rounds | 撞锁 | lock conflict |
| 前置条件不满足 | precondition not met | 进场推送 | scene-entry push |
| 待付款 / 待发货 / 已发货 | awaiting payment / delivery pending / delivered | 摘要 | digest |
| 待拉取域 | domains_to_pull | 基线 | baseline |
| 归队 | regroup | 落点 | landing point |
| 历练 / 团圆 / 灯会 | trial / reunion / lantern | 拉黑 | block |
| 待审 | pending | 帮主 | guild leader |
| 回收中（分线） | draining | | |

- 「托管」有两个意思：交易里的资金、物品托管是 escrow（§8.1）；月卡挂机时由服务器代管角色是 hosting。
- 「线」指分线时一律写 channel，与代码里的 `ChannelSwitch`、`GetChannelNo` 一致。afk_pass 与 team_follow 场景起初译成 line，2026-12-08 统一改为 channel。
- 分线「回收中」写 draining，与 scene_manager 代码（`worldDrainingSetKey`、`sweepDrainingWorldChannels`）和 §10.2 一致；客户端看到的状态名是 `SCENE_CHANNEL_STATE_CLOSING`。robot 起初译成 recycling，2026-12-08 改为 draining。

### 9.4 结果

- **第一轮（守卫发现）**：447 条全部改完，涉及 24 个文件，剩 0 条，没有登记例外。robot 的错误只进它自己的日志和 FAIL 原因，不给玩家看；全仓也没有跨进程按这些文本比对的地方。
- **第二轮（守卫看不到的间接中文）**：用守卫的 `_go_tokens` 列出 robot 非测试代码里全部含中文的字面量，共 253 行。其中 10 行是载荷，保留（§9.1）；1 行已被别的窗口改掉；其余 242 行改英文，涉及 18 个文件。
- **译名统一**：指分线的「线」统一为 channel，共改 18 行：afk_pass 12 行，channel 5 行，team_follow 1 行。分线「回收中」统一为 draining，改的是 channel 场景的 2 行，这 2 行也在上面 channel 的 5 行里。
- **测试同步**：
  - 第一轮：`robot/sync_smoke_scenario_test.go` 8 处断言子串，包括信封拒绝、受理后失败、`got no reply within`、业务拒绝。
  - 第二轮：`sync_smoke_scenario_test.go` 的 `nothingArrived`（`neither the reply nor msg 124 arrived`）与 `relogin has not started`；`equip_forge_topup_scenario_test.go` 的 `gold should have gained`。
  - 核对过、不用改的：`equip_forge_smoke_scenario_test.go` 只断言账号名和 `reused=true/false`；`network_probe_test.go` 断言的 `tip=<N>` 仍命中；各超时哨兵都按 `errors.Is` 判断。
- **文档与配置同步**：
  - [cross-zone-failure-test-runbook.md](../ops/cross-zone-failure-test-runbook.md)：引文改为英文。过期行号一并校正，例如 `travel_smoke_scenario.go` 的 `:246` → `:382`、`:762` → `:931`，`redirect_to_gate.go:64` → `:65`，`handlers.go:42-47` → `:43-47`，金币增量常量 `:91-99` → `:97-105`。
  - [cross-zone-scene-travel.md](cross-zone-scene-travel.md)：第 10 条的引文和行号（`travel_smoke_wire.go:41`、`travel_smoke_scenario.go:930-931`）。
  - [team-follow-afk-hosting-handoff-20261120.md](../handoff/team-follow-afk-hosting-handoff-20261120.md)：排障要点里的引文改为新英文，并括注 2026-12-07 前的中文原文，方便对照旧日志。
  - `robot/etc/travel_smoke.yaml`、`equip_forge_smoke.yaml`、`guild_smoke.yaml` 注释里的引文。`guild_smoke.yaml` 原来写的「历练=DISABLED」在改之前就已过期，现在改成实际输出 `trial=GUILD_ACTIVITY_STATE_DISABLED`。
  - `docs/PROGRESS.md` 的旧条目也引用了旧中文。PROGRESS 只追加不改，由新条目说明。

### 9.5 核查方法（本轮新增，可复用）

- **逐段比对格式动词序列**：对 diff 的每个 hunk，分别抽出删除行与新增行里的 printf 动词序列（`%s`、`%d`、`%.2f`、`%v`、`%t`、`%q` 等）并比较。翻译时调整语序，最容易让动词和参数对不上，而编译照样能过。`go vet` 能否核对这些调用，取决于它能不能把 `fail` 这类闭包认成 printf 包装；即使认出，同类型参数互换（例如两个 `%s`）它也查不出来。
  - 本窗口翻译时出过 3 处错：afk_pass 的 P6-relogin 与 team_follow 的 F2-regroup-landing 动词顺序与参数不符，channel 的 C6-cooldown-reject 留了半截句子。之后写了这个比对脚本，全量 638 个 hunk 复核，0 处不一致。
  - 动词序列一致的 hunk 仍要人读一遍，确认同类型的参数没有换位。
- **字符串收尾检查**：改过的行里，每个字符串字面量都要闭合，`+` 拼接两边都有内容，行尾没有空白。
- **中文字面量清单**：守卫零发现不等于干净。用 `_go_tokens` 列出全部含中文的字面量，逐条判断去向：日志、错误还是载荷。第二轮的 242 行就是这样找出来的。

### 9.6 未验证与交接

- 没有编译，也没有运行（AGENTS §10.1）。交 Gemini 执行：
  - 在 `robot` 下跑 `go build ./...`、`go vet ./...`、`go test ./...`、`gofmt -l .`，最后一条应无输出；
  - 在仓库根跑 `python tools/scripts/check_log_text_english.py`，以 `robot/` 开头的发现应为 0；再跑 `python -m unittest discover -s tools/scripts/tests -p 'test_log_text_english*'`。
- 冒烟只改了日志与错误文案，没有改判定逻辑。按旧中文检索 robot 日志的脚本或习惯，要换成新的英文关键字。
- **Java 版**：TODO，见 §7。

## 10. go/scene_manager、go/player_inbox、go/friend：口径、术语表与结果（2026-12-07～08）

### 10.1 额外口径与判定

- **应答里的字符串字段要追到每个对端**。scene_manager 的 `errResp(code, msg)` 把 msg 写进 `EnterSceneResponse.error_message`，守卫看不到。判断它是不是玩家文案，要把每个读这个字段的进程都查一遍，只要有一处原样显示给玩家，就保留中文并登记例外。本批逐个核实的结果：
  - **C++ scene**：`player_lifecycle.cpp:550`、`:556`、`:7989` 用 `<< " msg=" << resp.error_message()` 打日志；
  - **login**：`entergamelogic.go:700` 把它包进 `scene_manager rejected EnterScene ... msg=%s` 这个 error，只进日志，客户端收的是 `kEnterSceneFailed`。那里的注释写明「具体拒绝码只进这条 error 的日志,不外发」；
  - **player_locator**：`hosted_resume.go:279` 只打 Info 日志。

  三方都只记日志，玩家只看 `error_code` 对应的 tip，所以这 20 条都是诊断，已改英文：
  - `enterscenelogic.go` 11 条；
  - `channel_pick.go` 8 条，其中 5 条经 `rejectChannelPick` 的 message 参数；
  - `home_zone.go` 1 条。

  同名的 `CreateSceneResponse.error_message` 在 `player_scene.cpp:586` 也只进日志，玩家收 `kEnterSceneFailed`。
- **间接拼进错误的理由串**。`go/player_inbox/internal/config/config.go` 的 `v1DisabledEnqueueTypes` 理由串经 `%s` 拼进 `PlayerInbox.EnqueueTypes must not contain %s: not open in v1, %s; ...`，已改为 `debt merge semantics and the revocation path are not ready (handoff §6 M2 / M3)`。
- **flag 帮助（超出 §4 的范围，本窗口顺手改）**。§4 把 flag 帮助列为不在范围内；本窗口按 AGENTS §2「标准输出和标准错误中的诊断信息用英文」，把这三个模块的 12 条 flag 帮助也改成了英文：scene_manager 2 条、player_inbox 4 条、friend 6 条。flag 帮助在 `-h` 与参数解析出错时打到 stderr，改了不影响行为，也没有测试或文档引用。
  - 同款 flag 已有的英文写法，本批照抄：`-version` 是 `print version and exit`，`-allow-modify` 是 `only with -migrate: allow MODIFY COLUMN after manual review; never for resident startup`。
  - 四个维护排空 flag 原先全仓都是中文，本批定的英文如下，别的服务要改时照抄：

    | flag | 英文说明 |
    |---|---|
    | `-maintenance-drain-plan` | `path to the formal typed maintenance drain runtime manifest` |
    | `-maintenance-drain-dir` | `private directory holding the drain originals` |
    | `-maintenance-drain-sha256` | `SHA256 of the runtime manifest file` |
    | `-maintenance-drain-control-dir` | `private directory where this boot receives drain requests` |
  - `-f`（常驻服务的配置文件参数）一律写 `the config file`，即 go-zero goctl 生成模板的原文。2026-12-19 起 16 个 Go 常驻服务逐字相同，login 的参数名也由 `-loginService` 改成了 `-f`（§13.7）。运维工具读的是别的服务的配置，要写清是哪个服务的，如 `trade service config file (the same one the service process uses)`。
  - 可重复的 flag 写 `may be repeated`，Go 与 Python 同一句（§13.7、§13.8）。
  - 其它服务（chat、match、trade、guild、data_service 等）的 flag 帮助仍是中文。是否把 flag 帮助纳入全仓范围，由负责人定。（2026-12-18 已定：纳入范围，各服务已全部改完，见 §13。）
- **跨模块同文案用同一种译法**：
  - trade 的克隆文案逐字沿用：`-allow-modify` 校验、禁止自动 DDL、启动期表结构检查、缺普通索引三行文案、lifecycle 两条，以及 config 的 ListenOn、ZoneId、Timeout、Etcd、LeaseTTL、MySQL、ControlRedis.PasswordEnv 各条；
  - SQL boot 两条与 guild、trade、friend 同一写法：`<service> SQL boot wiring failed: %w`、`<service> SQL boot or SOURCE/RELAY wiring missing, or roles reused`；
  - 「先执行迁移计划再接流」沿用 go/match 的 `run the migration plan before accepting traffic`；
  - 应答里的「未修改玩家状态」「请稍后重试」沿用 scene_manager 既有的 `player state untouched`、`retry later`。
- **文档里过期的「仍是中文」**。runbook 还写着 `[Handoff] <site>` 的取值是 `场景交接` / `跨区重定向`、`[Travel] map=` 的取值是 `指定地图` / `默认大世界`，并注明「仍是中文」。核对时代码里已经是 `scene handoff` / `cross-zone redirect`、`requested map` / `default world`，HEAD 里也是。按日志原文 grep 的引用已全部改成英文，并括注更早的二进制打的是中文。

### 10.2 术语表

| 中文 | 英文 | 中文 | 英文 |
|---|---|---|---|
| 再入屏障 | reentry barrier | 判死时刻 | death_at |
| 负载集合 | load set | 死节点清理任务 | dead node cleanup task |
| 交接标记 | handoff marker | 交接栅栏 | handoff fence |
| 撤回交接 | withdrew the handoff marker | 源场景未落盘 | source scene has not persisted yet |
| 存档写权行 | player_store write row | 铸造（owner_epoch） | mint |
| 同落点身份写 | same-placement identity write | 归属修订 | owner_revision |
| 只读角色目录 | read-only role directory | 强读 | strong read |
| 在役 / 回收中的分线集合 | active / draining world channel set | 线号 | channel number |
| 分线目录 | channel directory | 切线 | channel switch |
| 落点会话 | placement session | 未修改玩家状态 | player state untouched |
| 神秘商人 | mystery merchant | 货架 | shelf |
| 收件箱 | inbox | 结算原件 | settlement original |
| 准入签名密钥 | admission signing secret | 角色护栏 | role fence |
| 永久冲突 | permanent conflict | 待处理索引 | pending index |
| 好友申请代次 | friend request generation | 号段 / 号源 | ID segment / ID source |
| 补号 | backfill | 混版申请 | mixed-version requests |
| 在线目录 | online directory | 好友展示依赖 | friend display dependency |
| 好友权威池 | friend authority pool | RC 悲观强读会话 | READ-COMMITTED pessimistic strong-read session |

- 「线号」随对外字段 `channel_no`（`proto/scene/player_scene.proto`）与 §9.3 译 channel number。scene_manager 内部的变量名与 Redis 键是 `lineNo`、`world_channel_lineno`，不改；本批起初把分配脚本的 8 条错误译成 line number，已统一改成 channel number。

### 10.3 结果

- **守卫发现**：226 条全部改完（scene_manager 83 条，13 个文件；player_inbox 75 条，8 个文件；friend 68 条，12 个文件），剩 0 条，没有登记例外。
- **守卫看不到的中文**（§10.1）：errResp 20 条，理由串 1 条，flag 帮助 12 条。改完后用中文字面量清单复核，三个模块的非测试代码里已没有中文字面量。
- **测试同步**：
  - `go/friend/internal/data/request_generation_mysql_test.go:152`、`:154`：`"多条记录"` 改为 `"multiple rows"`，对应新文案 `friend request generation %d maps to multiple rows, refusing to process`。这条用例要设 `FRIEND_TEST_MYSQL_DSN` 才会跑；
  - `go/player_locator/internal/logic/hosted_resume_test.go:209`：这个夹具照抄 scene_manager 的应答，同步为 `the owner_revision of the original role is no longer current`。用例只按状态码断言，同步是为了让夹具和真实应答一致。
- **核对过、不用改的断言**：
  - friend：`friend_test.go` 的 `:393`、`:396`、`:492`、`:601`，断的是 `missingIndexMessage`、库名、`migrateRemedyCommand`、`-migrate`，新文案里都还在；`session_lock_wait_test.go` 的 `wantErr` 本来就是英文；`friend_test.go:182` 的「好友库过载」是测试自造的夹具。
  - player_inbox：`config_test.go:283` 断的是枚举名；`:262`、`:342` 是不回显密钥的反向断言；`player_inbox_test.go:241` 断的是 `migrateRemedyCommand`。
  - scene_manager：没有按中文文案断言的测试。
- **文档同步**：[cross-zone-failure-test-runbook.md](../ops/cross-zone-failure-test-runbook.md) 的 `:444`（`fence the player_store write row before revoking`）、`:915`（`err=write death_at: …`）、`:1460`（v2.8 条目补注）；以及 §10.1 所说的 `<site>`、`map=` 过期引用（`:413`、`:433`、`:570`、`:620`、`:713`、`:777`、`:829`、`:1029`）。
- **跨进程**：没有按这些文本比对的地方。player_locator 只看 `status.Code(err)`（`hosted_resume.go:267`），match 只认 tip ID，C++ 的 `error_message()` 在别的 RPC 里是 TipInfoMessage。
- **格式动词核对**：用 §9.5 的方法逐段比对 diff，0 处不一致。
- **未验证**：没有编译，也没有运行（AGENTS §10.1）。交 Gemini 执行：
  - 在 `go/scene_manager`、`go/player_inbox`、`go/friend` 下各跑 `go build ./...`、`go vet ./...`、`go test ./...`；
  - 在 `go/player_locator` 下跑 `go test ./internal/logic/`；
  - 设 `FRIEND_TEST_MYSQL_DSN` 后，在 `go/friend` 下跑 `go test ./internal/data/ -run TestRequestGeneration_DuplicateIDFailsClosedAndListsIgnoreStaleCache -count=1`；
  - 在仓库根跑 `python tools/scripts/check_log_text_english.py`，三个前缀的发现应为 0。
- **Java 版**：TODO，见 §7。

## 11. go/db、go/guild：口径、术语表与结果（2026-12-07～08）

### 11.1 额外口径与判定

- **「原件」按代码里这件东西的英文名译**，不强求一个词：
  - 帮会历练的发起与取消：`original`，与 go/match（§5）、data_service 一致，例如 `trial launch original identity contract was not committed`；
  - 维护排空（`go/db/internal/maintenancephase`）：阶段回执译 `receipt`，代码类型是 `SqlWriterMaintenanceReceipt_*`；权威与恢复核对用的原件译 `evidence`，代码里是 `SourceEvidence`、`ManualConsumerEvidence`、`VerifyAuthorityEvidence`；Redis 的原件摘要译 `dump digest`（DUMP 载荷）。§10.1 的 flag 帮助 `drain originals` 泛指目录里的各类原件，与此不冲突。
- **范围校验分两种句式**，各自在模块内统一：
  - 配置项（`internal/config`）：`<Key> (%d) must be within [a, b]`；带单位或口径时写 `(%d ms)`、`(effective %d)`。与 trade、friend、player_inbox 的 config 同一句式。
  - 配表行（activity、economy、guild_manage）：`<Table>[%d].<column>=%d is out of range, must be in [a,b]`。
- **克隆自 trade 的文案逐字沿用 trade 的英文**。guild 的资产通道配置（`AssetOp.*`）、`cmd/assetopfix`、禁止自动 DDL、`ControlRedis.PasswordEnv` 都是从 trade 照搬的，中文原文相同。本窗口起初译法与 trade 不同，用下面的扫描找出 14 处后改齐：`AssetOp` 8 处、`assetopfix` 4 处、禁止自动 DDL 1 处、`PasswordEnv` 1 处。为免同一个函数里出现两种句式，`go/guild/internal/config/config.go` 其余 25 条范围类文案和 kafka 消费者的 1 条也改成了同一句式。
- **方法：跨模块同文案扫描（可复用）**。对 `git diff -U0 -- go/` 的每个 hunk，删除行与新增行行数相等时，按位置配对两边的字符串字面量，得到「中文原文 → 英文」表；再按中文原文分组，列出同一原文在不同模块被译成不同英文的条目。行数不等的 hunk 和跨行拼接的长句不会被配上，要人工补看。改完后复跑，go/db、go/guild 与其它模块之间为 0 条。
- **顺带修的问题**（不留到以后）：
  - `go/guild/guild_test.go` 的 `TestEnsureSchemaStrategy`：常驻入口改为拒绝 `AutoMigrate=true` 之后，7 条 AutoMigrate=true 用例在循环里提前返回，`wantErr` / `wantCalls` 从来没被断言，其中 3 条期望的还是已不存在的中文文案。现在用例名写明「AutoMigrate=true 拒启(Up 本会…)」，循环断言错误含 `must not run automatic DDL` 且 up、plan 两个 runner 都是 0 次调用，不再读取的字段已删掉。
  - `go/guild/guild.go`：启动期只跑只读 `schemamigrate.Plan`。Plan 不取迁移锁，不会返回 `ErrLockBusy`，所以 `runWithLockRetry` 和 `lockBusyAttempts` / `lockBusyRetryDelay` 是永远不会重试的死代码，注释还让读者以为常驻实例之间会互等建表锁。已删除，`ensureSchema` 直接调用 `plan`。锁忙只会出现在 `-migrate` 的 Up，以退出码 3 交给 Job 的 backoff。[01-storage.md](guild-phase2/01-storage.md) §7.4 已加现状更正，§13、§15、§16 与评审记录第 11 条也加了注。

### 11.2 术语表

| 中文 | 英文 | 中文 | 英文 |
|---|---|---|---|
| 拒绝启动、拒启 | refusing to start | 表名守卫 | table name guard |
| 普通索引（proto2mysql 的 `idx_<表>_<n>`） | non-unique index | 维护排空 | maintenance drain |
| 资产通道 | asset channel | 资产发件箱 | outbox store（`GuildAssetStore`） |
| 落地唤醒 | landing wakeup | 停放档 | offline parking tier |
| 放弃（资产操作） | abandon | 日对账 | audit |
| 角色护栏 | role fence | 历练占用 | trial occupancy |
| 奖励包 | reward pack | 原文含口令，不打印 | not printed because it contains the password |

### 11.3 结果

- **守卫发现**：412 条全部改完（go/db 221 条，8 个文件；go/guild 191 条，20 个文件），剩 0 条，没有登记例外。
- **守卫看不到的中文**：经 `%s` 拼进错误的常量 2 处，即 go/db `proto_sql/db.go` 的 `migrateRemedyCommand` 与 go/guild `data/server_version.go` 的 `why`，已改英文。非测试代码里其余的中文字面量都不进错误或日志：flag 帮助与用法文本、Prometheus Help，以及帮战里玩家可见的名字与战报，例如 `war_logic.go` 的「道友%d」、`war/rules.go` 的「约战大捷」。玩家可见的部分不在本文范围，由帮战窗口判断。
- **测试同步**：
  - `go/guild/internal/config/config_test.go`：`超时预算不足` 改为 `timeout budget too small`；
  - `go/guild/internal/activity/rules_test.go` 的 `TestValidateRowsRejects`：`第 4 行`、`奖励包为空`、`物品 1`、`重叠`（2 处）改为 `row 4`、`empty reward pack`、`item 1`、`overlapping`；
  - `go/guild/guild_test.go` 的 `TestEnsureSchemaStrategy`：`缺 1 个` 改为 `missing 1 proto-declared`（2 处），以及 §11.1 的失效用例修复。
- **核对过、不用改的断言**：go/db 的 `schema_gate_test` 引用常量、`drain_test` 只判 nil；go/guild 的 `server_version_test` 断言 `8.0.29`（新文案保留），`economy_config_test` 与 `guild_manage_logic_test` 断言英文表名列名，`assetopfix/main_test` 本来就是英文，`ErrTrialMatchUnavailable` 按 `errors.Is` 判断。
- **文档同步**：[01-storage.md](guild-phase2/01-storage.md) 的 Validate 代码片段、缺普通索引报错、§16 的两处断言片段；[02-management.md](guild-phase2/02-management.md) `:661`；[merge-zone-runbook-stop-the-world.md](../archive/merge-zone-runbook-stop-the-world.md) `:325`、`:326`、`:328`；[zone_data_rollback_discard_tool.md](zone_data_rollback_discard_tool.md) `:301`。
- **跨进程**：没有按这些文本比对的地方。`tools/scripts/maintenance_drain.ps1` 只读字典键和退出码。
- **格式动词核对**：用 §9.5 的方法比对 go/db、go/guild 的 415 个翻译 hunk，0 处不一致。
- **未验证**：没有编译，也没有运行（AGENTS §10.1）。交 Gemini 执行：
  - 在 `go/db`、`go/guild` 下各跑 `go build ./...`、`go vet ./...`、`go test ./...`；
  - go/guild 的真库用例读 `GUILD_TEST_MYSQL_DSN`，没配会 SKIP，SKIP 不算通过；
  - 在仓库根跑 `python tools/scripts/check_log_text_english.py`，以 `go/db/`、`go/guild/` 开头的发现应为 0。
- **Java 版**：TODO，见 §7。Java 版 guild 若也有「启动期锁忙重试」，同样随「常驻不建表」一并删除。

## 12. go/schemamigrate、go/chat、go/login、go/mail、go/rank、go/client_rpc_router、tools/proto_generator、tools/battle_art_gen：口径、术语表与结果（2026-12-07～08）

### 12.1 额外口径与判定

- **status 文本与哨兵错误都不给玩家看**，逐条核实过：
  - login 的 `status.Error(codes.Unavailable, "maintenance drain admission closed")`（`login.go:408`）：网关按状态码查 `messageForRpcStatus(code)`，路由服只看 `status.Code`，C++ 不转发 gRPC status 的 `error_message()`；
  - mail、rank 的哨兵错误（`ErrNotFound`、`ErrExpired`、`ErrBoxFull` 等）在 `server.go` 的 `rejection()` 里经 `errors.Is` 映射成 tip。docs 与导表补丁脚本里的「邮件已过期」是 tip 文案，与 Go 文本无关；
  - mail、rank 的 `status.Error(codes.Unauthenticated, "internal call is not authorized")` 只回给内部调用方。
- **schemamigrate 是共享库**，它的错误会进 friend、guild、mail、match、payment、player_inbox、rank、trade 的日志。这些服务的测试按 `Report.MissingIndexes` 等结构化类别判断，没有一处按它的中文文案断言；`go/schemamigrate/plan_test.go` 里「文案改措辞不改变判断」的用例钉住了这一点。
- **守卫看不到的中文，共改 43 处**：
  - persistschema `apply.go` 16 条：11 条经 `r.Errors` 拼进 `generate.go` 的 `%d violations of the player persist field rules ...`，4 条 `r.Notes`，1 条是 `sealViolationSummary` 的后缀；
  - codeParser 14 处：`problemf` 的 8 条问题、`reportSkippedSection` 的 3 条问题与 2 个段标签、`sectionProblemf` 的行号前缀 `line %d: `。它们写进 `CodeSectionProblem.Message`，再由 `RefuseLostCodeSections` 拼进拒绝生成的 error。`problemf` 的结果落在结构体字段上，不在错误或日志上，所以 §4 的包装函数判据认不出它；
  - gRPC handler 生成器报错清单里的段名 6 处：常量 `legacyGrpcPreDispatchSectionName`、`strayGrpcUnnamedSectionName`、`outsideGrpcFunctionLabel`，`orphanGrpcHandleSectionName` 与 `refuseNamedSectionsTakenAsUnnamed` 拼的「 体」，以及段数后缀「(%d 段)」。`checkLegacyGrpcSections` 注释里引用的四个段名同步改了；
  - `utils.RunProtoc` 的 `actionDesc` 1 处，它进 zap 日志的 `action` 字段：`grpc_handler_target.go` 传的值改为 `generate the descriptor set for a single gRPC handler`。另一个调用方原本就是英文 `generate C++ serialization code`；
  - battle_art_gen 6 处：打到标准输出的统计与警告。
- **不在范围、保留中文**（§4 列表之外、本批逐条判定的）：
  - persistschema 的 `ledgerHeader`：台账文件 `proto/persist_schema_gen.txt` 的表头，属于数据文件内容；
  - `persistschema/render.go`、`route_table.go`、`client_callable_methods.go` 往生成文件里写的注释；
  - `player_service_gen.go` 模板里 C++ `static_assert` 的文本：它是生成的 C++ 里的编译期诊断，不是运行期日志；改它要重新生成 `cpp/generated`；
  - `prototools/cpp_build_projects.go` 的 `<Filter>` 名「源文件」「头文件」：写进 `.vcxproj.filters`，要和工程里已有的筛选器名一致；
  - battle_art_gen 写进 MANIFEST JSON 的 note、Desc、assertions，以及怪物名、flag 帮助；
  - `go/login/cmd/sandbox_mock/nppa.go` 按模拟输入里的中文姓名分支，属于测试替身数据；
  - 各服务的 flag 帮助与指标 Help（是否纳入见 §10.1）。
- **跨模块同句对齐**（§7）：
  - chat 有 5 句与 trade、friend、player_inbox 同源，起初译法不同，已改成它们的写法：
    - `RPCs did not drain within %v, forced connection close requested`（原为分号）；
    - `framework shutdown or Start did not exit within %v`（原为 did not return）；
    - `ListenOn port is invalid: %q`；
    - `Etcd.Hosts must not be empty (node registration and the killswitch both depend on etcd)`；
    - ZoneId 一句改用 `use CurrentZoneId injected by ...`。

    chat 原文就带 `chat: ` 前缀，保留。
  - mail 的 `ErrAttachment` 改为 `mail attachment invalid`，与 `go/shared/mailgrant` 的 `ErrInvalid` 原文相同、译法相同。
  - mail、rank 的 schema 闸门三句与 payment 写法相同，只换服务名：
    - `<svc> schema needs manual action`；
    - `<svc> schema is not deployed; run <svc> -migrate first`；
    - `the resident service refuses automatic DDL; run <svc> -migrate explicitly`。

### 12.2 术语表

| 中文 | 英文 | 中文 | 英文 |
|---|---|---|---|
| 台账（持久 schema） | ledger | 世代 | generation |
| 封存 / 封存行 | seal / seal line | 退役（字段） | retired |
| 引导期 | bootstrap | 存储分组 | storage group |
| 冻结类型 | frozen type | 携带（未知字段） | carry |
| 写方 | writer | 字段身份 | field identity |
| 守护段 | code section（与 `CodeSection*` 标识符一致） | 命名段 / 无名段 | named section / unnamed section |
| 开始标记 / 结束标记 | begin marker / end marker | 拒绝生成 | refusing to generate |
| 宁可拒绝也不吞代码 | refuse rather than swallow code | Handle* 体 | Handle* body |
| 函数外 | outside any function | 无名投递前段 | unnamed pre-dispatch section |
| 没有去处 | has no place to go | 顶格 | unindented |
| 源契约 | source contract | 描述（protoc 产物） | descriptor set |
| 受管生成目录 | managed generated directory | 官方 gRPC 产物 | official gRPC output |
| 入口标注 | ingress option | 属性同步 option | attribute sync option |
| 实体句柄字段 | entity handle field | 扩展编号 | extension number |
| 未装配 | not wired | 角色护栏 | role fence |
| 内部调用无权访问 | internal call is not authorized | 需人工处理 | needs manual action |
| SQL 原件库（chat） | SQL original store | 目录 RPC | directory RPC |
| 号段预取 | ID segment prefetch | 排空属主 | drain owner |
| SQL 目录提交未知 | SQL directory commit outcome unknown | 绑定会话事件 | bind session event |

### 12.3 结果

- **守卫发现**：348 条全部改完，剩 0 条，没有登记例外。

  | 模块 | 条数 | 文件 |
  |---|---|---|
  | go/schemamigrate | 49 | `plan.go`、`runner.go`、`schemamigrate.go` |
  | go/chat | 44 | `chat.go`；`internal/authority/` 的 `platform_recheck.go`、`schema.go`、`store.go`、`system_notice.go`、`world_window.go`；`internal/config/config.go`、`internal/lifecycle/lifecycle.go`、`internal/svc/authority.go` |
  | go/login | 40 | `login.go`；`internal/config/` 的 `auth_providers.go`、`config.go`、`secrets.go`；`internal/svc/` 的 `gate_command.go`、`servicecontext.go`；`internal/logic/clientplayerlogin/createplayerlogic.go`；`internal/logic/pkg/` 的 `auth/password_quota.go`、`playernamereg/playernamereg.go`、`token/token.go` |
  | go/mail | 30 | `mail.go`、`cmd/mailadmin/main.go`；`internal/data/` 的 `asset_store.go`、`policy.go`、`repo.go`；`internal/maintenance/sweep.go`、`internal/notify/notify.go`、`internal/server/server.go` |
  | go/rank | 16 | `rank.go`；`internal/data/` 的 `remove.go`、`repo.go`、`scores.go`；`internal/reward/worker.go`、`internal/server/server.go` |
  | go/client_rpc_router | 9 | `internal/config/config.go`、`internal/rawcodec/rawcodec.go` |
  | tools/proto_generator | 108 | `protogen/internal/` 下：`persistschema/` 的 `ledger.go`、`generate.go`；`code_parser.go`、`grpc_code_sections.go`、`grpc_handler_gen.go`、`handler_gen.go`；`generator/cpp/` 的 `event_ingress.go`、`gate_kafka_command_router.go`、`grpc_handler_target.go`、`options/message_table.go`；`prototools/` 的 `cpp_build_projects.go`、`option/value.go` |
  | tools/battle_art_gen | 52 | `buffs.go`、`characters.go`、`digits.go`、`main.go`、`monsters.go`、`monsters_verify.go` |

- **守卫看不到的中文**：43 处，见 §12.1。另有 6 句跨模块对齐：chat 5 句，mail 1 句。
- **测试同步**：
  - `go/schemamigrate/plan_test.go`、`runner_test.go`：表驱动用例的期望片段；
  - `go/chat/internal/authority/store_tidb_test.go`：`索引` 改为 `required indexes`，`原件` 改为 `original`。这两条要设 `CHAT_IT_TIDB` 才会跑；
  - `tools/proto_generator/protogen/internal/` 下：
    - `persistschema/persistschema_test.go` 12 处；
    - `code_parser_test.go` 14 处，含行号前缀 `line %d: `；
    - `grpc_code_section_consistency_test.go` 5 处，`grpc_handler_preservation_test.go` 3 处，`generator/cpp/grpc_handler_routing_test.go` 1 处。

    用段名常量（`legacyGrpcPreDispatchSectionName` 等）拼的期望随常量自动跟上。
- **核对过、不用改的断言**：login、mail、rank、client_rpc_router、battle_art_gen 的测试只判 `wantErr`、`errors.Is` 或结构化类别。`go/chat/chat_test.go:157` 的「聊天刷屏」是测试自己写进 killswitch 的原因。
- **文档同步**：[grpc-muduo-transport.md](grpc-muduo-transport.md) 两处。一处是 §15.8 旧段检查的迁移提示引文，改为新英文，并括注旧版是中文；另一处是「第四种形状」一条里的清单格式，改为 `Handle<M> body`。
- **跨进程**：没有按这些文本比对的地方。`tools/scripts/release_preflight.ps1` 调生成器的 `--persist-schema-verify`，只按退出码判定，失败时把输出末 3 行原样附进结论，不匹配报错文本。
- **格式动词核对**：用 §9.5 的方法比对 507 个翻译 hunk，0 处不一致；字符串闭合与行尾空白检查也是 0 处。另有 2 个只增不删的 hunk，是别的窗口在 go/login 的功能改动，不是翻译。
- **gofmt**：对本批改过的全部 Go 文件跑只读的 `gofmt -l`，无输出。顺带修了一处原有问题：`go/chat/chat.go` 的 import 顺序（`shared/grpcstats` 排在 `shared/grpckeepalive` 前面），HEAD 里就不合 gofmt。已手工对调这两行，没有用 `gofmt -w`。
- **未验证**：没有编译，也没有运行（AGENTS §10.1）。交 Gemini 执行：
  - 在 `go/schemamigrate`、`go/chat`、`go/login`、`go/mail`、`go/rank`、`go/client_rpc_router` 下各跑 `go build ./...`、`go vet ./...`、`go test ./...`；
  - schemamigrate 的其它使用方 `go/friend`、`go/guild`、`go/match`、`go/payment`、`go/player_inbox`、`go/trade` 各跑 `go build ./...`；
  - chat 真库：设 `CHAT_IT_TIDB=127.0.0.1:<端口>` 与 `CHAT_IT_REQUIRE_TIDB=1`，在 `go/chat` 下跑 `go test ./internal/authority/ -count=1`；
  - 在 `tools/proto_generator/protogen` 与 `tools/battle_art_gen` 下各跑 `go build ./...`、`go vet ./...`、`go test ./...`；
  - 在仓库根跑 `python tools/scripts/check_log_text_english.py`，应全仓通过；再跑 `python -m unittest discover -s tools/scripts/tests -p 'test_log_text_english*'`；
  - proto_generator 只改了报错文案，生成物不变，不用重跑 proto-gen。
- **Java 版**：TODO，见 §7。

### 12.4 核查方法（本轮新增，可复用）

- **共享工作区里分清本窗口的改动**。几个会话同时改同一目录时，`git diff` 里混着别人的功能改动；本批 go/login 的 diff 里就有 EnterChainPool、player_locker 等。分法是按 hunk 判断：删除行含中文字面量、新增行不含中文的是翻译 hunk，其余归别的窗口。go/login 这样分出 40 个翻译 hunk，正好等于守卫条数。统计条数、列文件、做格式动词核对，都只看翻译 hunk。
- **按语料判过期断言**（补 §3 第 2 步）。把模块全部非测试源码拼成一份语料，再扫测试里比对文本的行（`Contains`、`HasPrefix`、`want` 等），跳过 `t.Run`、`t.Fatalf` 这类只是用例名或报错的行。中文片段在语料里已找不到的，要么是过期断言，要么是测试自造的夹具文本，再逐条人工判断。这个办法不需要知道改了哪句，2～3 个字的短片段也兜得住。
- **跨模块同句扫描的补充**。§11.1 的扫描按中文原文分组，原文只差一个前缀时分不到一组。例如 chat 的 `chat: RPC 未在 %v 内排空...` 与 trade 的 `RPC 未在 %v 内排空...`，§12.1 的 chat 5 句漂移就是这样漏过去的。补法：对已英文化的兄弟服务，按英文关键词（`did not drain`、`must be positive`、`refuses automatic DDL` 等）反查，看同一句的写法是否一致。

## 13. flag 帮助、用法说明与指标 Help（2026-12-18 定）

### 13.1 决定与理由

- **问题**：§4 原先把 flag 帮助、工具用法说明和指标 Help 列为不在范围。§10.1 的窗口顺手把 scene_manager、player_inbox、friend 的 12 条 flag 帮助改成了英文，别的服务仍是中文，同一类文字两种口径。
- **决定**：负责人 2026-12-18 定，这三类文字也用英文。Python 的命令行帮助、Java 的指标说明同口径。2026-12-19 经负责人同意写进 AGENTS.md §2。
- **理由**：
  - 它们和日志一样是给运维看的进程输出：`-h` 与用法错误打到标准错误；指标 Help 出现在 `/metrics`、Prometheus 与 Grafana 的说明里。排障时它们和日志、指标名、标签值放在一起读，一半中文一半英文就没法按英文关键词统一检索。
  - 和 §1 一样，这些文字到不了玩家那里，改英文不影响玩家。
  - 全仓一个口径，守卫才能查；否则每个服务各说各的，只能靠评审记忆。
- **仍用中文、不改的**：
  - 注释与文档字符串，包括 argparse 用 `description=__doc__` 复用的文档字符串（AGENTS §2：文档用中文）；PowerShell 基于注释的帮助（它就是注释）。
  - 写进配表或数据、最终给玩家看的文字，例如 `tools/scripts/*_xlsx_patch.py` 里道具的 `description=`、玩法目录里的名字、内容安全词表。
  - 建表语句里列的 `COMMENT`（库表元数据，与注释同类）；工具写进清单文件、给美术看的数据，例如 battle_art_gen 的 `Usage:` 字段。

### 13.2 守卫的判据

守卫文件头是范围的权威说明，这里记判据和取舍。2026-12-22 起，中文剩得少的语言改成「注释以外的中文一律报，是数据的逐条登记」，下面的判据只在中文剩得多的地方还起作用，分法见 §13.10：

- **Go**：
  - 定义 flag 的调用：`flag.String` / `StringVar` / `Var` / `Func` 等，接收者是 `flag`、`flag.CommandLine`，或本文件里用 `flag.NewFlagSet(...)` 赋值、声明成 `*flag.FlagSet` 的名字。只按名字配对，不看类型，所以别的类型上同名的 `String(...)` 不会被当成 flag。
  - 用法说明：`X.Usage = func() {...}` 的函数体；`fmt.Fprint*(X.Output(), ...)`（`Output()` 是 flag 包打印用法的去处）；名字含 usage 的常量与变量的字符串值，例如 `const usageText = ...`。
  - 指标：复合字面量里 `Help:` 键的值（Prometheus 与 go-zero 的指标选项都用这个键），以及 `prometheus.NewDesc(...)`。
- **Java**：Micrometer 各类 Meter 的 `builder(...)` 链上的 `description(...)`。只认挂在 builder 链上的，别的同名方法不算。
- **Python**：argparse 的 `ArgumentParser` / `add_argument` / `add_parser` / `add_subparsers` / `add_argument_group` / `add_mutually_exclusive_group` 调用里，`help`、`description`、`epilog`、`usage`、`title`、`metavar` 这几个关键字参数，以及 `add_argument_group` 的位置参数。`choices`、`default` 是取值，不算。`parser.error` / `parser.exit` 打到标准错误，也算。2026-12-22 起另查间接打印的文字，判据见 §13.9。
- **C++**（2026-12-22 补）：注释以外的中文一律报，日志、`assert`、指标说明、UE 配表模板的 `UE_LOG` 与 `OutError` 都在内。`static_assert` 是编译期报错，`throw` 按异常处理，这两种不算。
- **Shell、批处理**（2026-12-22 补）：注释以外的中文一律报，含 heredoc 正文与 Dockerfile。
- **PowerShell**（2026-12-22 补）：`Write-*` 与 `[Console]::Error.WriteLine` 一组。先存进变量、属性、列表，或经函数返回、当参数传入再打印的，跨函数、跨脚本追，见 §13.10。
- **YAML**（2026-12-22 补）：内嵌脚本里 `echo` / `printf` / `Write-*` 所在行；写进 `$GITHUB_STEP_SUMMARY` 的步骤摘要不算。compose 必填变量 `${变量:?说明}` 的说明也算（2026-12-24 补，见 §13.11）。
- **查哪些文件**（2026-12-22 改）：扫描目录下手写的源码都查，语言按文件名认，代码模板按它生成的语言查。`tools/archived` 不再整目录豁免。
- **顺带补的盲区**：`tools/scripts/third_party/` 原来按目录名被当成引入的三方代码整个跳过，日志也没查。它其实是本仓自己写的三方库构建与校验脚本，已改为照常检查。
- **守卫仍看不到的**：只剩 §13.10「还看不到的」列的几种。〔2026-12-22 更正：原来这里列着 flag 说明先存进变量再传入、辅助函数造出来的 FlagSet、`Help:` 引用的常量、先赋给结构体字段再随报告打出来的诊断；这些现在都由登记制覆盖。〕

### 13.3 英文写法

- **flag 帮助**：照 Go 标准库的写法，小写开头，结尾不加句号，写清取值和单位。默认值、取值范围、格式参数、标识符和环境变量名照搬。Go 的 `flag.PrintDefaults` 会把帮助里第一处反引号包住的词当成参数名显示（如 `-f file`），原文用了反引号的，译文保留。
- **用法说明**：照 Go 命令行工具的惯例，开头写 `usage: <程序名> <子命令> [flags]`，小节标题用英文，命令示例原样保留。
- **指标 Help**：
  - 照仓库里已有的英文 Help（如 go/chat），首字母大写，以句号结尾。标签取值写在括号里，如 `by outcome (ok|error)`。
  - 中文 Help 里的排障提示照样译出，不要删，例如「长期为 0 而表在长，说明清理没在跑」。
  - 同一进程里同名指标的 Help 必须逐字相同，否则 client_golang 注册时报描述冲突。同一指标名在两处注册的，两处改成同一句。
- **Python**：`help=` 小写开头、不加句号（与 argparse 自带的 `show this help message and exit` 一致）；`description=` / `epilog=` 是整段说明，按句子写；`parser.error` 小写开头、不加句号。
- **Java**：Micrometer 的 `description` 照同模块已有的英文写法，首字母大写，句末不加句号，例如 `RoleCapacityGuard`、`ZoneHealthPublisher`。
- **术语**：沿用 §5、§8.1、§9.3、§10.2、§11.2、§12.2 的术语表，同一个概念全仓一种说法。

### 13.4 分工

2026-12-18 扩守卫后全仓报 429 条，分四个窗口改，各自把结果写到共享笔记目录：

| 组 | 范围 | 条数 |
|---|---|---|
| 一 | go/data_service、go/db、go/shared | 140 |
| 二 | go/match、go/guild | 116 |
| 三 | go/trade、mail、rank、payment、login、chat、client_rpc_router、content_guard、player_locator；tools/battle_art_gen、tools/proto_generator；另加守卫看不到的 tools/data_consistency_check 4 条 | 115 |
| 四 | Python（tools/scripts、tools/data_table_exporter、tools/navmesh_baker、tools/patches）与 java/gateway_node | 62 |

每组照 §3 的步骤做：按文本断言的测试、引用原文的文档同步改。

**进度（2026-12-19）**：四组都已改完，没有登记例外，各组结果见 §13.5～§13.8。

- 发起窗口复跑了全仓守卫，0 条。
- 守卫单测、`test_go_no_display_text_to_client.py`、`check_go_format.py` 都通过。
- `check_commit_completeness.py` 仍红，只红在 robot/vendor 的 8 个协议副本过期。这些副本与本专题无关，要在 robot/ 下跑一次 `go mod vendor`。

**进度（2026-12-22）**：把守卫看不到的地方全仓普查了一遍，又查出 109 行（Python 45 行，Shell 与 PowerShell 34 行，UE 配表模板 22 行，C++ 8 行），已改完；守卫同时补上了这几类检查。过程与结论见 §13.9。

**进度（2026-12-22 第二轮）**：上一轮留给评审核对的写法也收进了守卫，又查出部署脚本里 115 行中文诊断，已改完；引用旧日志原文的 13 份文档一并改了。见 §13.10。

**进度（2026-12-24 第三轮）**：前两轮已随 `9637643df` 提交，到 `1b3848507` CI 全绿，下面「提交时注意」各条都已办完，只留作记录。第三轮按文件类型又普查一遍，查出 compose 里 118 处中文报错，已改完并收进守卫。见 §13.11。

**提交时注意**：

- 守卫的扩展必须和下面这些一起提交，否则 CI 的日志文案英文守卫会红：四组的改动；§13.9 表里列的 19 个文件及两个测试文件；§13.10 表里列的 6 个脚本及 7 个测试文件；守卫自己的单测；例外清单 `tools/scripts/log_text_english_allowlist.txt`。AGENTS.md §2 新加的那一条规则也放进同一次提交。
- 改了 UE 配表模板，提交前要先重新导表，见 §13.9「交 Gemini 执行」。
- 组四改过的 `tools/data_table_exporter/tools/strip_header_rows.py` 现在依赖 `tools/scripts/xlsx_atomic_save.py`。这个文件是别的窗口新加的，还没进 git，要一起提交。
- 组三把 login 的配置参数从 `-loginService` 改成了 `-f`，用到它的部署文件和脚本已同步改。本机若有用旧参数起着的 login 进程，`go_services.ps1` 认不出它，要手工结束一次。

编译、测试、协议生成和冒烟都交 Gemini，命令见各组小节的「没做的」或「交 Gemini 执行」。

### 13.5 组二结果（go/match、go/guild，2026-12-18）

- **结果**：116 条全部改成英文，剩 0 条，没有登记例外。父窗口在开组之前中断，本组由 err-en-match 窗口接手，没有另开窗口。
  - go/match 60 条：三个运维工具的 flag 帮助与 formationfix 的用法说明 25 条，启动参数 8 条，指标 Help 27 条。
  - go/guild 56 条：assetopfix 的用法说明与 flag 帮助 14 条，启动参数 6 条，指标 Help 36 条。
  - 条数按守卫的行计。一个 Help 用 `+` 拼成几行的，算几条。
- **同步改的文档**：
  - `docs/design/guild-phase2/02-management.md` §13.4 的代码片段里，`guild_push_total` 的 Help 改成现行英文。正文「新增一项 Help」那句的中文原文保留，就地注明 2026-12-18 起改英文、以代码为准。
  - 顺带查出一处过期引用，已改：`docs/design/guild-phase2/06-activities.md` 的排障步骤让值班搜 `历练结果处理失败` 和 `历练结果在第 N 次处理成功`。这两句日志早已改成英文（`Trial result processing failed`、`Trial result processed successfully on attempt N`），按旧文搜不到。
  - 查法：把文档里「日志 … `含中文的原文`」这类引用拿到对应模块的非测试源码里找，找不到的就是过期引用。go/match 相关文档查过，没有。
  - 没有测试按这些文字断言。运行手册和设计文档也没有逐字引用 flag 帮助或用法说明。
- **可复用的译法**（其它组照抄，全仓保持一个说法）：
  - 循环活性指标（`*_last_run_unixtime`）沿用 go/db `audit_outbox.go` 已有的英文：`Unix time at which the <loop> loop last finished a pass (success or failure both count, a pass that panicked does not; also written once when the loop starts). The series exists only while the loop runs; a value that stops advancing means the loop is stuck.` go/shared 的 assetop 重投循环、go/trade 的清理循环原文与此同句，照抄即可。
  - 合服映射刷新（`*_merged_zone_refresh_total`）各服务用同一句：`Periodic reads of the merged zone mapping from data_service by result (ok|error). On error the previous mapping stays in use.` match 原来就是这句，guild 已照抄。
  - 资产指令人工终结工具 assetopfix 在 guild 和 trade 各有一份，flag 帮助几乎逐字相同。trade 那份照 guild 的译文改：
    - `-f`：`<service> service config file (the same one the service process uses)`
    - `-min-age-min`：`only list PENDING rows created more than this many minutes ago`
    - `-limit`：`maximum rows to list (1..%d)`
    - `-op`：`op_id to finalize`
    - `-as`：`outcome judged by hand: applied (the committed ledger proves it applied) or aborted (the committed ledger proves it was rejected or never applied)`
    - `-operator`：`operator name (written to resolved_by, at most 64 characters)`
    - `-reason`：`basis of the judgment (written to resolve_reason, at most 191 characters), e.g. the ticket number and the ledger evidence conclusion`
    - `-confirm`：`second confirmation: must equal -op`
    - `-txlog-checked`：`the checklist has been worked through (the conclusion rests on the committed ledger the tool reads; the transaction log is only a lead)`
    - `-force`：`skip the "last_outcome=UNKNOWN and attempts>=10" precondition (the other preconditions and the evidence are still checked)`
    - 用法说明的结构：先是 `usage:` 行，列出各子命令；空一行，用一句话说工具做什么；再写证据规则、前置条件、注意事项，最后是 `Exit codes:`。
  - 运维工具的通用参数：
    - `-endpoint` 写 `match gRPC address (host:port)`。
    - `-timeout` 写 `call timeout`；按每次调用分别计时的写 `timeout for each call`。
    - `-confirm` 写 `second confirmation: must equal -<flag>`。
    - 字节上限写 `at most %d bytes`，不用 `≤`。
  - 术语：
    - 灵石写 diamonds（协议里是 `CURRENCY_TYPE_DIAMOND`），真实灵石写 non-bound diamonds。
    - 写权行写 owner row，与 go/shared/assetop 的输出一致。
    - 机房写 data center，跨机房段写 cross-data-center segment。
    - 锁内演练写 in-lock dry run。
    - 续冻上限写 freeze hold cap，对应 C++ 常量 `kFreezeHoldCapMs`。
  - 指标 Help 里提到别的指标时写全名，如 `match_pool_claim_total`。不写「上一项」「同 pool_owned」这类只有放在源码里才看得懂的说法。
- **顺带的修正**：guild `-validate-tables` 的中文原文只列了帮会管理、经济、活动三项，代码还校验帮战表（`war.ValidateTablesIn`）。译文补上了 war。
- **没做的**：没编译，也没跑 Go 测试，交给 Gemini，命令见 §6。本组只改了字符串，`check_go_format.py` 已通过。
- Java 版（`luyuan-java/xuanming-server-mmo`）：TODO，见 §7。那边与 match、guild 对应的启动参数、运维工具和指标说明若有中文，照本节同口径改。

### 13.6 组一结果（go/data_service、go/db、go/shared，2026-12-18）

- **结果**：守卫报的 140 条全部改成英文，剩 0 条，没有登记例外。条数按守卫的行计，一个 Help 用 `+` 拼成几行的算几条。
  - go/shared 61 条：
    - 指标 Help 48 条：`assetop/metrics.go` 28 条；`serverbase`、`dbplacement` 各 4 条；`authoritysql`、`killswitch` 各 3 条；`callerauth`、`scenenode` 各 2 条；`clientendpoint`、`roleidentity` 各 1 条。
    - 命令行工具的 flag 帮助 13 条：`cmd/sql_file_surface` 10 条，`cmd/private_control_file` 3 条。
  - go/data_service 59 条：route_tool（`internal/routetoolcli/cli.go`）的用法说明 1 条与 flag 帮助 10 条；`cmd/writer_authority` 18 条、`cmd/create_residual` 17 条、`cmd/admission_recover` 8 条；`data_service.go` 启动参数 5 条（`-version` 与四个排空 flag）。
  - go/db 20 条：`cmd/maintenance_phase` 10 条、`cmd/migrate` 5 条、`db.go` 启动参数 5 条（同上）。
- **同步改的测试与文档**：
  - `go/data_service/internal/routetoolcli/cli_test.go`，共改 17 处断言：
    - 三处断言「已打印用法说明」的 `用法:` 改成 `usage:`。
    - 「ticket 不是十六进制」那条原先断言 `ticket ID`。新用法说明里有 `<ticket ID>`，出错时用法说明跟在报错后面一起打印，这条不管报什么错都会过。改成只在报错里出现的 `need the formal ticket ID`。
    - 同一个毛病还有 13 条，改英文之前就有：坏参数退出 2 的 6 条与子命令 flag 作用域的 7 条只断言 flag 名（`-zones`、`reason` 等），这些名字用法说明里本来就有。改成只出现在报错里的片段，如 `missing -zones`、`-zones=0`、`has an empty item`、`not defined: -reason`。每个片段都对过 `cli.go` 的报错文字与 Go `flag` 包的 `flag provided but not defined: -X`。
  - `tools/scripts/tests/test_go_no_display_text_to_client.py`：`cli.go` 不再有中文字面量，删掉 `LITERALS` 里 `route_tool 的命令行用法` 那一项。跑过，5 条通过。这个文件其余的改动是别的窗口的，没动。
  - [data_service_role_and_scope.md](data_service_role_and_scope.md)：
    - 「断言片段不能同时出现在 usage 文本里」那条下面就地注 2026-12-18 修订，写明上面两处断言改了什么；
    - 「中文只剩…」那句补注：flag 帮助和用法说明已改英文，现在只剩 DDL 列注释和 storetest 的 `t.Fatal` 两类。
  - 别处没有测试或运行手册逐字引用这些文字。查法同 §13.7：每条原文里不少于 4 个字的中文片段，用 `git grep -F --untracked` 全仓搜，排除原文所在文件。命中的都是用自己的话讲参数或指标的中文注释和设计文档，按 AGENTS §2 保留。
- **可复用的译法**（其它组照抄）：
  - 排空 flag：
    - data_service 的四条与 §10.1 逐字相同。
    - go/db 的中文与 login 几乎相同（§13.7），照 login 的做法：前半句用 §10.1 的共用英文，原文多出的事实放在分号后面。`-maintenance-drain-control-dir` 写 `...; the drain does not rely on a restart that poses as the old boot`。`-maintenance-drain-plan` 的后半句与 login 不同，go/db 到 SQL_RELEASED 阶段是照常起的，见「顺带的修正」。
    - `-maintenance-drain-dir` 原文是「私有stop/report目录」，写 `private directory holding the drain originals (stop / report files)`；`maintenance_phase` 的原文多「已固定」，写 `pinned private directory holding the drain originals (stop / report files)`。
  - 运维工具的通用参数：
    - `-dsn-env`：`name of the environment variable holding the <库> DSN`，连接用的身份写在括号里，如 `(repair identity)`；原文有「不传明文」的补 `(the DSN itself is never passed on the command line)`。与 §13.7 mailadmin 的 `-secret-env` 同一句式。
    - `-timeout`：管整次运行的写 `time limit for the whole run`；只管单次尝试、不自动重试的写 `deadline of a single attempt; no automatic retry`；按每次调用计时的照 §13.5 写 `timeout for each call`。
    - `-mode`：`plan only checks; apply writes`。
    - 新建结果文件写 `new private result file (must not exist yet)`，与 §13.8 的 `(must not exist yet)` 一致。「原bytes」写 `raw bytes`。
    - Go 字符串里的摘要写 `SHA256`，不写 `SHA-256`，也不单写 `SHA`，例如 `SHA256 of the raw bytes of the original ticket`。理由见下文「2026-12-19 补改」。
  - route_tool 用法说明的结构：`usage:` 下列出三个子命令，括号里注明 K8s 上经主程序调用的写法；空一行写控制账号（`Control account (environment variables; the account in the yaml is never used):`），每个子命令一行；最后是 `Exit codes:`。与 §13.5 的结构相同。
  - 指标 Help：
    - 标签取值一律写 `by <label> (a|b|c)`，要说明的取值随后写 `x means ...`，与 §13.7 相同。原文写成「a / b / c」或「a=…,b=…」的都照此改写，例如 `Reschedules by reason (await_durable|retry|offline|alert). offline means the row was moved to the offline parking tier.`
    - 原文没列全取值、只说明其中几个的，照原文只说明那几个，不另列取值，例如 `Asset RPCs by outcome. error means a transport failure; no_location means the RPC was never sent.`
    - assetop 重投循环的活性 Help 照 §13.5 的固定句式，`<loop>` 写 `redelivery`。
  - 术语（补 §8.1、§12.2）：

    | 中文 | 英文 | 中文 | 英文 |
    |---|---|---|---|
    | 落地唤醒 | landing wakeup | 停放档 | offline parking tier |
    | 日对账 | daily audit | 放弃（ABANDONED） | abandon |
    | 写权行 / 持有者 | owner row / holder | 对侧账 | counterpart ledger |
    | 全局库 | global DB | 修复身份 | repair identity |
    | 判重键（name_norm） | dedup key | 落点（idx_route_storage） | placement |
    | 原件（维护、排空） | original | 冻结票据 | freeze ticket |
    | 控制账号 | control account | 写者闸门 | writer gate |
    | 写资格 | write grant | 搬库窗口 | database move window |
    | 逻辑库映射 | logical database mapping | 热关停规则 | hot killswitch rule |
    | 节点镜像（etcd） | node mirror | 落盘 | persisted |
- **顺带的修正**：
  - `assetop_abandon_skipped_total` 的中文 Help 列着 `locate_error`、`sql_evidence_behind`、`redis_unverified` 三个原因，代码里早没有了。2026-10-30 玩家存盘改由 scene 直接提交 `player_store`（`fc504300b`），放弃判据从「玩家没有位置」改成「写权行已释放」，这三个原因随之删掉，`abandonSkipNames` 现在只有八个取值。处理：
    - 译文按代码只列现行八个，并说明 `located` 现在指写权行没释放；
    - 同文件 `primeAbandonSkipped` 的注释说「告警按 increase() 判 sql_evidence_behind、redis_unverified」，`deploy/` 下并没有这样的告警，改成只讲预置 0 的理由；
    - [landing-recovery-sync-digest.md](landing-recovery-sync-digest.md) §6.3 的放弃条件第 3 条与 reason 清单还是 2026-10-30 之前的说法（「没有位置」「`locate_error`」「无 blob」），按 `abandon.go` 文件头改成现行判据，就地注明修订；
    - 另外两份提到这些原因的设计稿文首已有 2026-10-30 的过期说明，没动：[db-write-fencing-mysql.md](db-write-fencing-mysql.md)、[zone-redis-regression-guard-20261022.md](zone-redis-regression-guard-20261022.md)。
  - go/db `-maintenance-drain-plan` 原文「本模式不serve/EnsureTopics/bootstrap」与代码不符：go/db 既不调 EnsureTopics，也没有 bootstrap。SQL_RELEASED 之前的阶段只跑排空，跑完退出、不对外服务；到 SQL_RELEASED 照常起，RPC 入口先关着，等正式开放（`db.go` 的 `dbdrain.Run` 与 `drainproof.NewPrepared`）。译文按代码写成 `...; before SQL_RELEASED the process only runs the drain and exits without serving, at SQL_RELEASED it starts with the RPC entry closed until the formal open`。
  - `db_placement_rejected_total` 的原文只用中文说了四种原因，没给 label 值。译文按 `dbplacement/watcher.go` 补上 `(bad_value|version_regress|deleted_after_move|revision_regress)`。
  - `private_control_file` 的 `-command` 原文「固定文件操作」没说有哪几种，`-max-bytes`「正文上限」没写单位和范围。译文按代码写出 `read-file, create-file or validate-directory` 与 `in bytes (1 to 16 MiB)`。
  - `sql_file_surface` 原有的英文 `-endpoint` 帮助首字母大写，按 §13.3 改成小写。
- **2026-12-19 补改**（负责人要求查出的问题当场修，不留到以后）：
  - **Go 字符串里的 SHA 拼法统一为 `SHA256`。**
    - 问题：本组的 flag 帮助原先照原文译，`SHA`、`SHA256`、`SHA-256` 三种都有；writer_authority 的报错也混着单写的 `SHA` 和 `SHA-256`。全仓 Go 字符串里别处一律写 `SHA256`：12 个常驻服务与 `maintenance_phase` 的 `-maintenance-drain-sha256`（§10.1 的共用句），以及 guild assetopfix。
    - 定为 `SHA256` 的理由：它是 Go 标准库 `crypto/sha256` 文档的拼法（§13.3 规定 flag 帮助照 Go 标准库写），与 flag 名 `-*-sha256`、环境变量名 `*_SHA256` 一致；改成别的写法反而要动上面这 14 处。单写 `SHA` 看不出是哪种摘要，也一并写全。
    - 改了 19 处，都在本组目录：flag 帮助 7 处（writer_authority 3 处、maintenance_phase 2 处、route_tool 与 sql_file_surface 各 1 处），writer_authority 的报错 12 处。只换这个词，句子其余部分没动。
    - 改完，全仓 Go 字符串里没有 `SHA-256`，也没有单写的 `SHA`（中文注释不算）。没有测试、文档或脚本引用这些原文，逐条用 `git grep -F --untracked` 查过；writer_authority 测试里出现的 `SHA` 是 `t.Fatal` 的中文说明和用例名，不是断言。
    - 只管 Go。Java 的 `MessageDigest.getInstance("SHA-256")` 是 JCA 规定的算法名，不能改；Python 与 PowerShell 的文案按各自的写法，navmesh_baker 的测试还按 `SHA mismatch` 断言，不在本专题范围。
  - **writer_authority 的 `-h` 改为退出 0。** 它用 `flag.ContinueOnError` 解析，`-h` 时 `run` 返回 `flag.ErrHelp`。`main` 原先把它当错误：打完用法再补一行 `writer_authority: flag: help requested`，退出 1。现在 `main` 遇到 `flag.ErrHelp` 直接返回，与标准库 `ExitOnError` 及 route_tool 一样退出 0；参数写错仍退出 1。没有测试或脚本依赖原来的退出码。
- **没做的**：
  - 没编译，没跑 Go 测试（AGENTS §10.1）。做过的只读自查（2026-12-19 补改后全部复跑，结果相同）：
    - 守卫：全仓通过，本组三个目录 0 条；
    - 守卫单测 29 条、`test_go_no_display_text_to_client.py` 5 条通过；
    - `check_go_format.py` 通过；
    - 按 §9.5 逐段比对翻译段的格式动词（`%d`、`%s`），0 处不一致；改过的文件都是 LF，行尾没有空白；
    - 原本就是英文的文字也按 §13.3 查过（2026-12-19 复核）。查法：复用守卫的 `_go_tokens`、`_go_flag_sets`、`_go_keyed_texts`，列出三个目录非测试代码里的 flag 帮助、指标 Help（含 `prometheus.NewDesc` 的第二个参数）与用法说明，共 262 条，逐条看首字母和句末。结果都合规：大写开头的 flag 帮助只有缩写和 SQL 关键字（`SHA256`、`CREATE DATABASE`）；小写开头的 Help 都以数字、标识符（`player_route`）或 `gRPC` 开头；`sqlpoolstats` 经局部函数传入的 Help 人工看过，也合规；
    - 中文字面量复核：三个目录的非测试代码里只剩三类，都不在范围：建表 `COMMENT`（§13.1）、测试辅助包 `callerauth/callerauthtest` 的 `t.Fatalf`（测试代码，§3）、`playername` 的玩家名保留词（给玩家看的数据）；
    - `check_commit_completeness.py` 仍红，只有 robot/vendor 的 8 个协议副本过期，是别的窗口改协议带出来的，与本组无关。
  - 交 Gemini 执行：
    - 在 `go/shared`、`go/data_service`、`go/db` 下各跑 `go build ./...`、`go vet ./...`、`go test ./...`。重点看 `go/data_service` 下的 `go test ./internal/routetoolcli/ -count=1`，17 处断言改过；
    - 帮助能渲染，输出应全是英文：在 `go/data_service` 下跑 `go run ./cmd/route_tool -h`、`go run ./cmd/admission_recover -h`、`go run ./cmd/create_residual -h`、`go run ./cmd/writer_authority -h`，在 `go/db` 下跑 `go run ./cmd/migrate -h`、`go run ./cmd/maintenance_phase -h`，退出码都应是 0（writer_authority 原先退出 1，见「2026-12-19 补改」）。`private_control_file` 与 `sql_file_surface` 把 flag 输出丢弃，帮助本来就不显示；
    - 指标 Help 改了文字，注册时不应报描述冲突。本组改的指标名在同一进程里只注册一处，起 db、data_service 和一个带 assetop 的服务（guild、trade 或 mail）各一个实例，看一次 `/metrics` 即可。
  - 没统一的：
    - SHA 的拼法照原文，`SHA`、`SHA256`、`SHA-256` 都有。§10.1 的共用句是 `SHA256 of the runtime manifest file`；
      - 2026-12-19 已统一为 `SHA256`，见「2026-12-19 补改」。
    - `-f`：route_tool 照 §13.5 assetopfix 的句式写 `data_service config file (the same one the service process uses)`，服务名里已有 service，没再重复；go/db migrate 照原文写 `db config file`。各服务的说法连同 §13.7 列的三种，由汇总窗口定。
      - 2026-12-19 汇总定：常驻服务一律写 `the config file`；运维工具照 §10.1 写 `<服务> service config file (the same one the service process uses)`。go/db `cmd/migrate` 与 go/match `cmd/ratingfixture` 读的就是服务进程那份配置，已照此改；route_tool 保留现写法。
  - 不是本组的：`cmd/writer_authority/main.go` 里另有别的窗口未提交的功能改动（`RequireEveryTableClustered` 一带）。本组只改了它的 flag 帮助、报错里的 SHA 拼法和 `main` 对 `-h` 的处理。`go/db/cmd/migrate/presplit.go` 里新加的一行注释也是那个窗口的。
  - Java 版（`luyuan-java/xuanming-server-mmo`）：TODO，见 §7。那边与 data_service、db 对应的运维工具和共用指标若有中文帮助或指标说明，照本节同口径改。
  - PROGRESS：这个专题原来没有条目，2026-12-21 组一补了一条（「补记 12-18～19『flag 帮助、用法说明与指标 Help 改英文』」）。

### 13.7 组三结果（go/trade 等，2026-12-18）

- **结果**：守卫报的 111 条全部改成英文，剩 0 条，没有登记例外。另改守卫看不到的 4 条（tools/data_consistency_check）。条数按守卫的行计，一个 Help 或一条 flag 帮助用 `+` 拼成几行的算几条。
  - go/trade 25 条：`cmd/assetopfix` 的用法说明 1 条与 flag 帮助 10 条；`trade.go` 启动参数 7 条；指标 Help 7 条（`commerce/tick_isolation.go` 4 条，`data/asset_op_repo.go` 3 条）。
  - go/mail 21 条：`mail.go` 启动参数 8 条；`cmd/mailadmin` 的 flag 帮助 12 条；`internal/notify` 指标 Help 1 条。
  - go/rank 12 条：`rank.go` 启动参数 8 条；`internal/metrics` 指标 Help 4 条。
  - go/payment 11 条：`internal/core` 的 9 个指标的 Help，`minor_gate_total` 占 3 行。
  - go/login 10 条：`login.go` 启动参数 6 条；指标 Help 4 行，即 `auth/password_quota.go` 1 个、`callerauth/metrics.go` 2 个。
  - go/chat 6 条（`-version`、`-migrate` 与四个排空 flag）；go/client_rpc_router、go/content_guard、go/player_locator 各 1 条（`-version`）。
  - tools/battle_art_gen 20 条：`main.go` 的 17 个 flag，其中三个拼成两行。tools/proto_generator 3 条：`protogen/cmd/root.go` 的 `-grpc-handler`、`-persist-schema-seal`、`-persist-schema-verify`。
  - 守卫看不到的 4 条都在 `tools/data_consistency_check/main.go`：赋给 `r.SampleNotes` 的两条诊断（账号目录关联检查的 block / info 结论），以及经 `%v` 拼进 `NOT CHECKED` 说明的两条建表提示（friend、mail），照同文件 guild 那条现行英文写成 `(created by go/schemamigrate: <svc> -f etc/<svc>.yaml -migrate)`。改完用中文字面量清单复核本组 12 个目录的非测试代码，剩下的中文都不在范围：payment 发给支付渠道的商品名与退款原因、login `cmd/sandbox_mock` 的模拟数据、content_guard 的内容安全词表、battle_art_gen 写进 `ART_MANIFEST.json` / `CHARACTER_MANIFEST.json` 的说明与职业标签、proto_generator 写进生成文件的注释与 `static_assert` 文本、`.vcxproj.filters` 的筛选器名（§12.1）。
- **同步改的测试与文档**：
  - 没有测试按这些文字断言。查法：把守卫报的每条原文里不少于 4 个字的中文片段，在 `go/`、`robot/`、`tools/`、`cpp/`、`java/`、`deploy/`、`docs/`、`proto/`、`data/`、`.github/` 全仓搜。data_consistency_check 的测试断言的是 `NOT CHECKED: mail_state unreadable` 前缀与错误号，新文案里都还在。
  - 文档和运行手册没有逐字引用这些帮助或 Help。命中的都是用自己的话讲指标或参数的中文说明，按 AGENTS §2 文档用中文，没改：`trade-commerce-quarantine-runbook.md` §5 的指标表、`deploy/k8s/asset-channel-alerts.yaml` 与 `payment-alerts.yaml` 的告警说明、`tools/battle_art_gen/README.md` 的参数表。
  - flag 帮助不会写进别处：battle_art_gen 写清单只用参数的值，不读帮助文字。
- **可复用的译法**（其它组照抄）：
  - 启动参数：
    - `-migrate`：mail、rank 的原文只写「仅按proto迁移领域库」。译文照 friend、guild、payment、player_inbox、trade 写成 `run schemamigrate.Up on mmorpg_<svc> and exit (0 ok / 1 error / 3 lock busy / 4 manual)`：这两个服务的 `-migrate` 同样跑完即退出，退出码经各自的 `exitCode` 走 `schemamigrate.ExitCode`，缺索引升级为 4，与那几个服务相同。
    - `-validate-tables`：没有校验钩子的照 scene_manager 写 `only validate the config table directory (manifest + parsing), then exit`；有钩子的把钩子查的东西写进括号，与 match、guild 同一结构。
    - login 的四个排空 flag 中文是另一种写法（「runtime Receipt」「私有stop/report目录」），但走的是同一套 `drainproof.LoadRuntime` / `WaitRuntime`，所以照 §10.1 的共用英文。`-maintenance-drain-plan` 保留原文多出的一句：`; the drain run neither serves nor declares topics`。go/db 的四条中文与 login 几乎相同，译法已写进共享笔记 `group3-flag-english-for-siblings.md`，供组一对齐。
  - 运维工具参数（mailadmin）：
    - `-target`：原文是「直连…地址」的写 `<Service> gRPC address to dial directly (host:port)`；没有「直连」的照 §13.5 的 `-endpoint` 写法。
    - `-secret-env`：`name of the environment variable holding the <role> signing secret; never pass the secret value itself`。
    - 重试必须沿用首次的值：`a retry must reuse the one from the first attempt`。
    - `-timeout`：沿用 §13.5 的 `call timeout`。
    - 可重复的 flag 全仓写 `may be repeated`，与 §13.8 给 Python 定的一致（§13.3「同一个概念全仓一种说法」）。2026-12-19 把 Go 里原有的 7 处 `repeatable` 一并改了：`content_guard/cmd/lexicon` 2 处、`data_service/cmd/writer_authority` 1 处、`trade/cmd/commercefix` 2 处（含用法说明那一行）、`mail/cmd/mailadmin` 2 处。
  - 指标 Help：
    - 标签取值逐个带说明的（payment 七个、rank 的 `write_total`、`reward_dispatch_total`），先在括号里列全取值，再逐个说明，例如 `by channel and outcome (handled|rejected|retry). handled means processed; ...`。与 go/match `internal/metrics/battle_script.go` 已有的写法相同。
    - 告警阈值照样译出，例如 `Alert when it exceeds 10 minutes (payment-recharge.md §15).`。原文只写「设计 §15」「手册 §4.1」的，译文写出文件名，读的人不用再猜是哪份文档。
    - 「>0 说明…」写 `Above 0 means ...`；「稳态应恒 0」写 `Should stay 0 in steady state.`。
    - trade 清理循环的活性 Help 照 §13.5 的固定句式，并补上原文没有的半句 `a value that stops advancing means the loop is stuck`。
  - assetopfix：trade 的 flag 帮助逐条照 guild 的现行英文，用法说明照 guild 的结构。两份中文原文有三处不同，trade 按自己的原文译：流水那句（两份 2026-12-19 都已按审计发件箱改写，见下文「2026-12-19 补改」）；账本说不清的行多一项 `receipt of another request`，并多一句 `they stay PENDING and the stuck-row alert sends them to case-by-case review`；结尾的注意事项是隔离后的托管扣款与维护排空两条，不是 guild 的传输失败说明。
  - 术语（补 §8.1、§12.2）：

    | 中文 | 英文 | 中文 | 英文 |
    |---|---|---|---|
    | 盘口 | order book | 对手单（挂在盘口上的） | resting order |
    | 撮合 / 重撮 | matching / matched again | 子预算 | sub-budget |
    | 持久奖励工作器 | durable reward worker | 可领取（到期）奖励 | due reward |
    | 原回执重放 | replaying the original receipt | 未知提交 | unknown commit outcome |
    | 支付意图 | payment intent | 付款事实 | payment fact |
    | 记账 | booked | 渠道翻转 | the channel flipped the payment |
    | 渠道收尾（Google consume） | channel finalization | 签出调起参数 | the client launch parameters were signed and issued |
    | 未成年人充值限额闸 | minor top-up limit gate | 预占 | reservation |
    | 实名 | real-name info | 迟到付款 | late payment |
    | 验签 | signature verification | 翻代（nonce 表） | rotate its generation |
    | 立绘 | portrait | 帧条 | strip |
    | 朝向 | facing | 战斗地台 | battle platform |
    | 数字字集 | damage digit set | 账号目录（行） | account directory row |
    | 墓碑 | tombstone | 反向键 | reverse key |
- **顺带的修正**：
  - trade `-validate-tables` 的中文原文只写了 manifest 与解析。实际上 `svc.ValidateTables` 还要求候选表集里有 Skill 与 SkillScrollCraft，求购单要用这两张表。译文补上了 `the Skill/SkillScrollCraft check for wanted orders`。login 的「角色名/职业表校验」与 `svc.ValidateLoginTables` 一致，照原文译。
  - battle_art_gen `-font` 原文只列了两种字体，代码（`digits.go`）按顺序试四种。译文写全：`simhei.ttf, msyhbd.ttc, msyh.ttc and simsun.ttc in that order`。
  - payment 的四个排空 flag 和 `-version` 原先已是英文，但说法与 §10.1 不同（`typed drain runtime receipt`、`print the version and exit` 等），已改成共用英文。本组 9 个 Go 服务的 `-version` 现在逐字相同；有排空 flag 的 6 个（trade、mail、rank、payment、login、chat）四条也逐字相同，只有 login 的 `-maintenance-drain-plan` 多出原文那半句。
  - `tools/data_consistency_check/route_source_test.go` 的 `TestPlayerHomeZoneCountFailureFailsCheck` 早已过期。账号目录关联检查改成只读全局 SQL 之后，不再调 `CountPlayers`。这条用例只给了 `routes`，走的是「缺全局句柄」那条 warn 分支，与同文件的 `TestPlayerHomeZoneMissingGlobalHandleAndSQLFailureAreVisible` 用同样的输入期望相反的结果，所以 `go test` 必挂。这个模块的测试不在 CI 里跑，所以一直没人发现。已改为让全局 SQL 读失败，原来的断言照旧：判 fail、说明含 `CHECK FAILED` 与原始错误、`printReport` 计 1 行失败。
- **2026-12-19 补改**（负责人要求查出的问题当场修，不留到以后）：
  - **assetopfix 的流水说法按审计发件箱改正。**
    - 流水的发送时机改过三次：2026-11-05 之前在内存改动时就发，早于存盘提交；11-05 改为提交之后从 scene 内存直发 Kafka，发送失败只打日志；11-11 起与存档在同一个 TiDB 事务里写进 go/db 的发件箱，至少投一次（[player-audit-outbox.md](player-audit-outbox.md)）。
    - guild 的用法说明和文件头停在第一阶段，trade 的停在第二阶段（trade 的英文是照它的原文译的），都已改成现状。
    - 结论不变：有流水最多说明已提交，没流水证明不了没应用。原因换成现在的：转发会积压、也可以暂停，scene 一侧还会丢个别记录（同文 §5.6）。两份用法说明现在是同一句：`a log record is written to the audit outbox in the same transaction as the save, so it at most shows that the op was committed; its absence does not prove that the op was never applied (the relay can lag, and scene can drop individual records)`。
    - 同一个旧说法还在四处注释里，一并改了：`go/shared/assetop/manual_evidence.go`（共用判据的说明，补全三个阶段）、`receipt_identity.go`、guild `cmd/assetopfix/main_test.go`、`proto/data_service/data_service.proto` 的 `RecallReviewReason`。proto 只改了注释，生成物由 Gemini 重新生成。
  - **数据一致性总表的一处过头说法。** [data-consistency-guarantee-map-20261020.md](data-consistency-guarantee-map-20261020.md) 的总表与 §6.3 第 1 条写「流水里有这条 ⇔ 改动已提交，两个方向都成立」，漏了发件箱设计 §5.6 的例外：scene 一侧丢掉的个别记录（队列到上限、单条超 64 KiB 等），改动照常提交，只少这一条流水，有计数与告警。已就地订正并注明日期。
  - **`-f` 统一。**
    - 16 个 Go 常驻服务的 `-f` 都写 `the config file`，即 go-zero goctl 生成模板的原文。原先 guild、player_locator 写 `config file path`，payment 写 `config file`。共用写法已补进 §10.1。
    - login 的配置参数名原来是 `-loginService`，与其它 15 个服务的 `-f` 不一致，按 AGENTS §8「拒绝误导性历史名」改成 `-f`。项目未上线，不留旧名兼容。
    - 传这个参数的地方同时改了：`deploy/k8s/manifests/go-svc/login.yaml`、`deploy/debug/compose.game.yml`、`deploy/debug/compose.debug.yml`、`tools/scripts/go_services.ps1`（服务目录与注释）、`tools/scripts/k8s_deploy.ps1`（服务目录；清单参数校验改为只认 `-f`）、[wechat-qq-sandbox-runbook.md](../ops/wechat-qq-sandbox-runbook.md) 的本地启动命令。该手册「2026-10-18 订正说明」里的旧参数名是历史记录，保留并就地注明已改；`docs/PROGRESS.md` 的旧条目按只追加规则不动。
    - 运维工具的 `-f` 读的是别的服务的配置，仍写清是哪个服务的，不改。
  - **「可重复」统一为 `may be repeated`**，见上文「可复用的译法」。
- **没做的**：
  - 没编译，没跑 Go 测试（AGENTS §10.1）。做过的只读自查：
    - 守卫：本组 12 个目录 0 条。写完本节时复跑，全仓 0 条、退出码 0（组一的 go/db 也已改完）；
    - 守卫单测 29 条、`test_go_no_display_text_to_client.py` 5 条通过；
    - `check_go_format.py` 通过；
    - 按 §9.5 逐段比对本组 23 个文件翻译段的格式动词，0 处不一致；2026-12-19 补改的都是不含格式动词的整句替换；
    - 改过的 `go_services.ps1`、`k8s_deploy.ps1` 用 PowerShell 解析器检查，0 处语法错误；改过的 22 个文件换行符各自一致（按字节数）；
    - `check_commit_completeness.py` 仍红，只有 robot/vendor 的 8 个协议副本过期，是别的窗口改协议带出来的，与本组无关。
  - 交 Gemini 执行：
    - 在 `go/trade`、`go/mail`、`go/rank`、`go/payment`、`go/login`、`go/chat`、`go/client_rpc_router`、`go/content_guard`、`go/player_locator`、`go/guild`、`go/shared`、`go/data_service` 下各跑 `go build ./...`、`go vet ./...`、`go test ./...`（后三个是 2026-12-19 补改涉及的模块）；
    - `proto/data_service/data_service.proto` 只改了注释，跑一次 `pwsh -File tools/scripts/dev_tools.ps1 -Command proto-gen-run`，让生成物跟上。它不是客户端可见协议，客户端不用同步；
    - 部署脚本契约用例：`tools/scripts/tests/` 下的 `k8s_deploy_contract.tests.ps1`、`docker_debug_sql_boot.tests.ps1`、`go_services_ports.tests.ps1`、`go_services_local_mysql.tests.ps1`，各用 `pwsh -NoProfile -File` 跑；
    - login 冒烟：用 `go_services.ps1` 起一次 login，确认按 `-f` 读到配置；`go run . -h`（在 go/login 下）应列出 `-f`，不再有 `-loginService`。本机若有用旧参数起着的 login 进程，`go_services.ps1` 按新参数认不出它，先手工结束一次；
    - 在 `tools/battle_art_gen`、`tools/proto_generator/protogen`、`tools/data_consistency_check` 下各跑 `go build ./...`、`go vet ./...`、`go test ./...`。data_consistency_check 重点看 `TestPlayerHomeZoneCountFailureFailsCheck`；
    - 帮助能渲染：`go run ./cmd/assetopfix -h`（在 go/trade 下）、`go run ./cmd/mailadmin personal -h`（在 go/mail 下）、`go run . -h`（在 tools/battle_art_gen 下），输出应全是英文。assetopfix 与 battle_art_gen 对 `-h` 退出码为 0；mailadmin 对 `-h` 一向按用法错误返回 2（`exitUsage`），不算失败；
    - 指标 Help 改了文字，进程启动时注册不应报描述冲突。本组改的指标名全仓只注册一处，起 trade、mail、rank、payment、login 各一个实例，看一次 `/metrics` 即可。
  - Java 版（`luyuan-java/xuanming-server-mmo`）：TODO，见 §7。那边与 trade、mail、rank、payment、login 等对应的启动参数、运维工具和指标说明若有中文，照本节同口径改。

### 13.8 组四结果（Python 与 java/gateway_node，2026-12-18）

- **结果**：62 条全部改成英文，剩 0 条，没有登记例外。本组五个目录在守卫里 0 条发现，也没有 `syntax-error`。
  - tools/scripts 34 条，18 个文件；命令行帮助 26 条，`parser.error` 8 条：
    - 改表补丁与 postgen 脚本的 `--dry-run` 12 条：10 个 `*_xlsx_patch.py`，加 `mail_postgen.py`、`rank_postgen.py`；
    - 这两个 postgen 脚本的 `--allow-missing`、`--allow-unknown` 4 条；
    - Docker 调试构建 16 条：`build_docker_cpp_debug.py`、`build_docker_go_debug.py`、`docker_debug_manifest.py`、`rebuild_docker_debug.py`，其中帮助 8 条、`parser.error` 8 条；
    - `third_party/` 的 `refresh_boost_headers.py`、`verify_release_lock.py` 各 1 条。
  - tools/data_table_exporter 24 条：`description=` 6 条，`help=` 18 条。分布：`core/orchestrator.py` 5 条；`tools/` 下 `bootstrap_schema.py` 4 条、`gen_schema_index.py` 3 条、`sandbox_export.py` 6 条、`strip_header_rows.py` 2 条、`verify_schema_parity.py` 4 条。
  - tools/navmesh_baker 1 条：`deploy_authored_local.py` 的 `--execute`。tools/patches 1 条：`boost/restore_local_source.py` 的 `--output`。
  - java/gateway_node 2 条：`AssignGateRateLimiter` 里 `gateway.rate_limit.decisions` 与 `gateway.rate_limit.fail_open` 的 description。
  - 条数按守卫的行计。一条 help 用隐式拼接跨了几行的，守卫只在首行报一次，算一条。
- **同步改的测试与文档**：
  - 没有测试按这些文字断言。查过的范围：
    - `tools/scripts/tests/`，含导入或调用被改脚本的 `test_mail_postgen.py`、`rebuild_all_docker_debug_test.py`、`start_docker_debug_test.py`、`runtime_data_overlay_test.py`、`refresh_docker_cpp_sdk_test.py`、`docker_debug_sql_boot.tests.ps1`；
    - `tools/data_table_exporter/tests/`、`tools/navmesh_baker/test_deploy_authored_local.py`；
    - `java/gateway_node/src/test`：没有读取 description 的断言。
  - `.github/workflows/`：`cpp-build-ci.yml` 调用 `verify_release_lock.py` 与 `refresh_boost_headers.py`，`exporter-tests.yml` 调用 `gen_schema_index.py --check`，都只看退出码，不匹配帮助或报错文本，所以没改。
  - 文档和运行手册里没有逐字引用这些帮助或 `parser.error` 原文的地方。改表补丁脚本文档字符串里的「加 --dry-run 只打印将要做什么,不写文件」是文档字符串，按 §13.1 保留中文。
  - `tools/patches/local-worktree-20260929.json` 恢复命令里的占位符 `<尚不存在的独立恢复目录>` 与旧帮助同义。它是存档记录里的中文说明，属于数据文件，不在守卫范围，保留。
- **可复用的译法**（其它 Python 工具照抄）：
  - `--dry-run`：
    - 「只打印将要做什么,不写文件」写 `print what would be done without writing files`，本组 11 处是同一句；
    - 「只打印计划,不写文件」写 `print the plan without writing files`，即第 12 处（`rename_content_safety_xlsx_patch.py`）；
    - 仓里已有的 `report what would change without writing`、`print the cells that would change and save nothing` 原文不同，不强行统一。
  - postgen 的两个开关（mail、rank 两份只差域名）：
    - `--allow-missing`：`register-cpp: if expected generated files are missing, register only the ones that exist (for the stage before proto-gen)`
    - `--allow-unknown`：`register-cpp: continue even if cpp/generated has <domain> outputs this script does not recognize (only after confirming they need no registration)`
  - 通用写法：
    - `--protoc` 写 `path to protoc; defaults to the one bundled in the repository`；
    - 「可重复」写 `may be repeated`，「缺省 X」写 `defaults to X`；
    - 输出目录写 `output directory must be under build/ in this repository`；要求全新目录时，加 `that does not exist yet` 或 `(must not exist yet)`。
  - 句式：
    - Python 的 `description=` 按 §13.3 写成整句：首字母大写，句号结尾，例如 `Seed the authoritative schema protos (only adds new files).`；
    - 原文是两句的 `help=` 用分号连成一句，仍然小写开头、不加句号；原文的 `**...**` 强调保留；
    - argparse 显示帮助前会把 help 当 `%` 格式串展开（`%(default)s` 这类占位就靠它）。译文里要出现字面的 `%` 时写成 `%%`，否则 `-h` 抛 `ValueError`。本组译文里没有 `%`；
    - Java 的 description 照 `RoleCapacityGuard` 写名词短语，带标签的以 `by <标签名>` 结尾，例如 `Front rate limit decisions, one per check, by outcome`、`Requests let past both token buckets because Redis failed or the breaker was open, by reason`。
  - 术语表。前四行照导表器已有的英文：`core/table_source.py` 与 `verify_schema_parity.py` 的日志、`bit_index_gen.py` 的 `Bit-index state file is missing ...` 告警、`localization_gen.py` 文件头的 `Tip multi-language packs`：

    | 中文 | 英文 | 中文 | 英文 |
    |---|---|---|---|
    | 权威 schema | authoritative schema | 旧表头（旧路） | legacy headers |
    | 位序 / 位序状态文件 | bit positions / bit-index state file | tip 码轴 | tip code axis |
    | 语种包 | language pack | 沙盒导表 | sandbox export |
    | 对拍 | parity comparison | 产物 | outputs |
    | 登记（进工程文件） | register | 注释行（xlsx 第 5 行） | comment row |
    | 前置限流 | front rate limit | 令牌桶 | token bucket |
    | 熔断中 | breaker open | 放过（不经令牌桶） | let past |
- **顺带的修正**：
  - `strip_header_rows.py --no-decorate` 原文说「不把注释投影回第 2 行」，与代码不符。代码把注释写回注释行 `metadata_rows.comment`，`exporter_config.yaml` 里是第 5 行，代码注释也写明不写第 2 行；readme 与 [excel-6row-header-format_zh.md](excel-6row-header-format_zh.md) 都写第 5 行。处理：
    - 译文按实际行为写 `the comment row (row 5)`；
    - 同文件文档字符串里的行布局（原写「第 2 行 中文说明、第 3~5 行空」）和三处「第 2 行」，一并改成第 5 行。
  - 这个脚本没有 `--decorate` 参数：投影默认开，只能用 `--no-decorate` 关。照文档敲 `--decorate` 会报 `unrecognized arguments`。三处引用已改：
    - `data/AGENTS.md` 的「中文说明」节，在生成块之外，`gen_schema_index.py --check` 不受影响；
    - `tools/data_table_exporter/readme.md` 的表头表；
    - [05-economy.md](guild-phase2/05-economy.md) 更正表的 §5.9 行，就地注明 2026-12-19 更正。
  - `rebuild_docker_debug.py --services` 原文只列了 C++、Go、Java 的缺省值，漏了 check（代码缺省 `scene`）。译文补上，并按位置参数的取值 cpp / go / java / check 来写。
  - `strip_header_rows.py` 的缺省备份目录（2026-12-19 修）：
    - 问题：原先写死成另一台机器上某个旧会话的临时目录（用户 `ADMINI~1` 的 scratchpad 下的 `xlsx_backup`）。别的机器上建不出这个目录，不带 `--backup-dir` 跑，到第一张要改的表就报错退出。它还是固定目录，重跑时会用已经清过的表覆盖上一次备份的原件。
    - 改法：每次运行在仓库 `build/xlsx_backup/strip_header_rows-<UTC 时间>/` 下新建目录。`build/` 已在 `.gitignore` 里；命名照 `rebuild_docker_debug.py` 的 `build/verification/<名>-<时间戳>`。`--backup-dir` 补了英文帮助，文档字符串同步改了。
- **核查方法（本组新增，可复用）**：
  - **Python 的盲区查法**（补 §13.2）：
    - 用 `ast` 遍历 `ArgumentParser`、`add_argument`、`add_parser`、`add_subparsers`、`add_argument_group`、`add_mutually_exclusive_group` 调用，取 `help`、`description`、`epilog`、`usage`、`title`、`metavar` 关键字，以及 `add_argument_group` 的位置参数；再取 `parser.error`、`parser.exit` 的参数。
    - 跳过字符串字面量和 `description=__doc__`。其余的（变量、`+` 拼接、f-string、函数调用）逐条列出；变量能在同一文件里追到字符串常量的，一并解开。最后人工看有没有中文。
    - 本组五个目录查出两条，都是 `pb2json.py` 的英文 f-string。
  - **正向检索怎么降噪**（补 §3 第 1 步）：
    - 按标点和空白把中文原文切成片段，只检索不少于 4 个汉字的片段，用 `git grep -F --untracked`，并排除原文所在的那一行。
    - 「不写文件」这类常见说法会大量命中注释。看命中时只盯测试、`.github/workflows/`、`docs/`、运行手册和数据文件。
- **没做的**：
  - 没编译，没跑被改脚本的单测，没跑 Maven（AGENTS §10.1）。做过的只读自查：
    - 守卫：本组五个目录 0 条；
    - `python -m unittest discover -s tools/scripts/tests -p 'test_log_text_english*'`：29 条通过；
    - 改过的文件都是 LF，行尾没有空白；
    - 按 §13.2 补查了经变量、拼接或 f-string 传给 argparse 与 `parser.error` 的文字，本组目录里只有 `pb2json.py` 的两条英文 f-string。
  - 交 Gemini 执行（仓库根目录）：
    - `python tools/scripts/check_log_text_english.py`：以本组五个目录开头的发现应为 0；再跑上面的守卫单测；
    - 导入被改脚本的单测：`python -m unittest discover -s tools/scripts/tests -p 'test_mail_postgen.py'`，`-p` 依次换成 `rebuild_all_docker_debug_test.py`、`start_docker_debug_test.py`、`runtime_data_overlay_test.py`、`refresh_docker_cpp_sdk_test.py`；`python -m unittest discover -s tools/navmesh_baker -p 'test_deploy_authored_local.py'`；
    - 导表器：在 `tools/data_table_exporter` 下跑 `python -m pytest tests/ -q`（PATH 里要有 35.1 版 protoc，见 [smoke-only-defect-gates.md](smoke-only-defect-gates.md)），再跑 `python tools/gen_schema_index.py --check`；
    - 帮助能渲染：本组改过的 26 个 Python 脚本各跑一次 `-h`，都应退出 0。argparse 会对 help 做 `%` 格式化，译文里没有 `%`，这一步是兜底；
    - Java：`cd java\gateway_node && mvn -Dtest=AssignGateRateLimiterTest test`，再跑全量 `mvn test`。
  - 不在范围、没动：Python 的 `raise XxxError("中文")`（守卫文件头写明 raise 可以是中文）。本组脚本里这类仍是中文，例如 `restore_local_source.py`、`verify_release_lock.py`、`docker_debug_manifest.py`。
  - Java 版（`luyuan-java/xuanming-server-mmo`）：TODO，见 §7。那边的限流指标若也有中文 description，照本节同口径改。

### 13.9 守卫盲区普查与补检（2026-12-22）

- **问题**：守卫报 0 条，只说明它扫到的文件里「直接写在输出调用里的文字」都是英文。下面四种它看不到：文字先放进变量或列表再打印；由别的函数转手打印；输出写法不在守卫的清单里；整个文件按目录名或文件名被跳过。§4 与 §13.2 把这些留给评审人工核对，可实际没有人逐条查，中文会慢慢长回来。
- **怎么查**（可复用）：
  1. 用守卫自己的分词，列出每种语言里非测试、非生成代码剩下的全部中文字面量，逐条看最后去了哪里。进了日志、标准输出、标准错误、错误值、帮助或指标说明的就改。
  2. PowerShell 改按变量、集合和函数返回值往 `Write-*` 追，只看追得到的。
  3. 反过来查输出写法：列出会打到标准输出或标准错误、守卫却没列的写法（`assert`、`Write-Error`、`[Console]::Error`、heredoc、`warnings.warn`、`os.Stderr.WriteString` 等），数用量，看有没有中文。
  4. 守卫按名字跳过的文件，逐类去掉豁免实际扫一遍：跳过的目录、生成文件、认不出语言的文件名、扫描目录之外的脚本、代码模板，以及工作流 YAML、CMake、bat、前端这些守卫不支持的文件。扫出中文的，再查谁在调用它（Dockerfile、workflow、README、别的脚本），确认真的没人用才放过。
  5. 给守卫加规则前先写原型，在工作区和 `HEAD` 上各跑一遍：工作区上看有没有误报，`HEAD` 上看已经改掉的那些抓不抓得到。误报多的写法不收。
- **普查结果**：

  | 语言 | 查了多少 | 不用改的中文是什么 | 该改的 |
  |---|---|---|---|
  | Go | 307 条，38 个文件 | 内容安全词表、角色名保留词、赛季与赛事目录、支付商品名、建表 `COMMENT`、测试夹具、给美术的清单、写进生成文件的注释 | 0 |
  | C++ | 248 条，65 个文件 | `static_assert` 233 条；方案名禁用词 7 条；Lua 脚本里的注释 1 条 | 7 |
  | Python | 全部字面量 | 改表脚本写进配表的数据约 2000 条；`raise` 约 300 条；其余是生成器与文档的模板、写进文件的仿真报告、检查脚本里登记项的理由 | 45 |
  | PowerShell | 74 处能追到输出的变量 | 来源里真有中文的只有 4 个变量，同一段文字在另一个分支里是 `throw` 的内容，按异常处理 | 0〔同日更正：这一遍只在单个文件里追，跨函数、跨脚本追出 115 行，见 §13.10〕 |
  | Shell | 全部代码行 | 没有 | 1 |
  | Java | 864 条，49 个文件 | 日志与指标说明已是英文；剩下多是 `throw` 与给 GM 看的文字 | TODO，见 §7 |
  | 守卫按名字跳过的文件 | 仓里其余的文本文件 | GM 后台前端给 GM 看的界面提示 38 行；写进 CI 步骤摘要的 15 行；告警规则的说明；一个测试工程的 CMake 配置期报错 4 行；退役脚本打印的策划文档 4 行（已登记例外） | 56 |

- **改了什么**（109 行，19 个文件；按改动的源码行计，和前几组口径一致）：

  | 文件 | 行数 | 是什么文字 |
  |---|---|---|
  | `tools/scripts/rank_xlsx_patch.py` | 10 | 交给从 `mail_xlsx_patch.py` 导入的 `fail()`，打印后退出。译文照那边的同义句 |
  | `tools/scripts/appearance_switch_xlsx_patch.py` | 1 | 同样是导入的 `fail()`；英文句子里夹着中文角色名 |
  | `tools/scripts/equip_xlsx_patch.py` | 5 | 计划列表 3 条、重名清单 1 条、`first_difference()` 的返回 1 条 |
  | `tools/scripts/mail_xlsx_patch.py`、`player_inbox_xlsx_patch.py` | 2 | 各有一份 `first_difference()` |
  | `tools/data_table_exporter/core/foreign_key.py`、`primary_key.py` | 9 | 校验结果，加进 `report.errors` / `report.warnings`，由 `orchestrator.py` 写进日志 |
  | `tools/data_table_exporter/core/schema_parity.py`、`tools/data_table_exporter/tools/verify_schema_parity.py` | 9 | 新旧 schema 对拍的差异，攒齐后打印 |
  | `tools/scripts/verify_turn_balance.py` | 9 | 打到标准输出的 JSON 报告里的 `scope` 与 `assumptions` |
  | `cpp/libs/modules/bag/bag_system.cpp`、`container_layout.h` | 7 | `assert` 的说明。译文照前一行 `LOG_ERROR` 的说法 |
  | `tools/scripts/stress-linux-tier.sh` | 1 | 结尾提示里引用文档小节的「§二」，改为 `section 2` |
  | `tools/archived/setup_dependencies.sh` | 29 | Linux 镜像编第三方库的正式入口，文字进镜像构建日志。译文照同文件里 muduo、nghttp2 两段已有的英文 |
  | `tools/archived/sync_submodules.sh`、`sync_submodules.ps1` | 4 | `tools/scripts/README.md` 写明的子模块同步入口 |
  | `tools/data_table_exporter/templates/ue_config.cpp.j2`、`ue_table_loader.cpp.j2` | 22 | 生成 UE 配表代码的模板，`UE_LOG` 与错误文案。其余五门语言的模板早已是英文 |
  | `third_party/muduo/muduo/base/Thread.cc` | 1 | 主仓自带的 muduo 副本，不参与编译；改成与实际编译的 `muduo_windows` 那份一致 |

  - `tools/archived` 那 33 行，第一遍普查漏了：当时只看目录名，把它们记成「不再使用的脚本」。其实 `setup_dependencies.sh` 由 `deploy/k8s/Dockerfile.cpp` 与 `build_linux.sh` 调用，每次构建 Linux 镜像都要跑。豁免的理由要查证，不能看名字。
  - 只有一处不是逐字翻译：`foreign_key.py` 列缺失取值时，截断后缀由「等 N 个」（总数）改成 `and N more`（没列出来的个数），总数在句首已经写了。
  - 同步改了两处测试断言：`tools/data_table_exporter/tests/` 下的 `test_foreign_key.py`、`test_primary_key.py`。没有别的测试或文档引用这些原文。
- **守卫补了什么**：
  - **Python 的间接打印**：
    - 从别的脚本导入的包装函数（如 `from mail_xlsx_patch import fail`），与本文件里定义的同样对待。
    - 先攒起来再打印的：从输出调用里的变量往回追，追赋值、`append` / `extend` / `insert`、`for` 的遍历对象和本文件函数的 `return`，追到没有新来源为止。变量按最外层函数分作用域，内嵌函数算在里面，因为有 3 处是内嵌函数往外层的列表里加文字。
    - 往 `x.errors` / `x.warnings` 里加的文字直接算：它们由别的模块写进日志。
    - 三种不算，都是量过才定的。全大写的常量是数据表，64 处使用逐条看过，打印的是条数、键名或正要写进配表的行。直接写在 `for` 里的字面量，收进来只多出 2 条，都是误报（写进配表的备注）。同一个变量也进了 `raise` 的，按异常处理〔同日更正：这条豁免已去掉，既打印又抛出的按打印算；去掉后没有新增发现〕。
  - **C++**：指标说明与 `assert`。指标说明有 534 条字面量，原来没人查，结果全是英文。UE 配表模板里另认 `UE_LOG` 与 `OutError`，后者由装载器原样打进日志。
  - **PowerShell**：`Write-Error` 与 `[Console]::Error.WriteLine` 一组。单测原先写明 `Write-Error` 不报，但没有记录理由；它打到标准错误，仓里现有的又都是英文，所以改成要查。
  - **Shell**：`cat <<EOF` 直接打出来的正文。写进文件、接管道、喂给别的命令的 heredoc 不是输出，不查。
  - **扫描目录**：Python 与 PowerShell 脚本原来只查 `tools/`、`deploy/`，Shell 另加 `robot/`；现在 `go/`、`cpp/`、`java/`、`robot/` 下的都查。Go、C++ 也不再限定顶层目录，`deploy/` 下的 Go、`tools/` 下的 C++（含 Linux 镜像用的 muduo 覆盖件）都查。`.githooks/` 下的钩子按 Shell 查。
  - **归档目录**：取消 `tools/archived` 的整目录豁免。剩下的中文只有退役脚本 `skill_catalog.py` 打印的策划文档正文，4 行登记进例外清单，写明理由。
    - 没有只把还在用的几个文件摘出来：下次再有归档脚本被用起来，还会漏。
    - 也没有把它们搬出 `tools/archived`：文档之外有 96 个文件写着现在的路径（Dockerfile、CI 路径过滤、SDK 来源守卫、生成的 CMake 注释等），搬了对行为没有好处。
  - **Dockerfile**：先认 Dockerfile，再看扩展名。`Dockerfile.cpp`、`Dockerfile.go`、`Dockerfile.java` 原来被当成源码，又因为不在源码目录而丢掉；`mail-Dockerfile` 这种命名也认不出。共 6 个文件从来没查过，这次扫过，没有中文。
  - **代码模板**：`*.cpp.j2`、`*.go.tmpl` 这类按它生成的语言查。模板开头那句 `DO NOT EDIT` 是写给生成物的，不当生成文件跳过。生成物本身不查：文字都来自模板，报在模板上能直接改，也不会因为还没重新生成而误报。
  - **生成文件的判断**：原来文件开头 2000 个字符里出现 `DO NOT EDIT` 就整个跳过。生成器源码会把这句话写在字符串里，4 个手写文件因此一直没查过。现在只认写在注释行开头的标记；全仓 3677 个文件对比过，除这 4 个文件外判断结果不变。
- **还看不到的**（量过，有意不收。同日第二轮把其中的大半补上了，现在还剩哪些以 §13.10 为准）：
  - 由别的文件的函数 `return` 过来再打印的：返回中文的函数还有 14 个，都是数据、文档模板或写进文件的报告；真正的违规只有 `schema_parity.py` 的 `diff()` 一处，已改。为它跨文件追返回值不划算。
  - 放进字典、由 `json.dumps` 整份打出来的：25 个脚本这样打印，只有 `verify_turn_balance.py` 带中文，已改。按字典的值查，会把写进文件的报告一起算进来。
  - （已补上）Python 以外的语言先存进变量再打印的，以及 §4 末尾列的 Go 包装函数和 RPC 应答里的字符串字段。
  - 守卫不支持的文件：工作流 YAML 里内联的脚本（已补上）、CMake、bat / cmd（已补上）、SQL、C#、前端。Python 模板不是合法的 Python，解析不出语法树；文件名里没有写明语言的三个模板（`_cpp_fk_helpers.j2`、`handler_func.tmpl`、`service_header.tmpl`）也认不出来。这些都看过，没有要改的：模板里剩下的中文只有注释和文档字符串。
- **只读自查**（第一轮收尾时的数字，第二轮的见 §13.10）：
  - 守卫全仓 0 条；守卫单测 40 条通过（原有 29 条，新增 11 条）。
  - 用新守卫扫 `HEAD` 版的 Python 文件，报 94 行，没有误报：60 行是前面几组已经改掉的（命令行帮助 52 行、`parser.error` 8 行），30 行是本节改的，4 行是登记了例外的 `skill_catalog.py`。本节另外 15 行它抓不到，正是「还看不到的」前两类：`diff()` 6 行、JSON 报告 9 行。C++ 与 Shell 的 8 行都抓得到。
  - 按名字跳过的那 6 个文件，56 行改前改后逐行对过，占位符的个数与顺序都没变。新守卫扫它们的 `HEAD` 版，55 行都抓得到；剩下 1 行在 `third_party/`，不在扫描范围。
  - 改过的文件换行符与 BOM 没变（按字节数），Python 与 PowerShell 文件都能解析，三个 Shell 脚本过了 `bash -n`。
  - 两个 C++ 预检（裸指针成员、异步回调捕获）、`test_go_no_display_text_to_client.py`、`check_go_format.py`、`check_docs_repo_paths.py` 都通过。
  - `check_commit_completeness.py` 仍红，27 处全是 `robot/vendor` 的副本落后于 2026-12-22 重新生成的协议与配表，与本专题无关。在 `robot/` 下跑一次 `go mod vendor` 就消掉，已由那边的窗口记进 PROGRESS。
- **交 Gemini 执行**（没编译，没跑被改的脚本和它们的测试，AGENTS §10.1）：
  - C++：`pwsh tools/scripts/run_cpp_tests.ps1 -Build -Filter bag_test`。只改了断言说明，行为不变。
  - 导表器：在 `tools/data_table_exporter` 下跑 `python -m pytest tests/ -q`，重点看 `test_foreign_key.py`、`test_primary_key.py`、`test_schema_proto.py`、`test_orchestrator_gate.py`；再在仓库根目录跑 `python tools/data_table_exporter/tools/verify_schema_parity.py`。
  - 改表脚本：`python -m unittest discover -s tools/scripts/tests -p 'test_xlsx_patch_and_verify.py'`；表里那 5 个 `*_xlsx_patch.py` 各跑一次 `--dry-run`，不写文件，除了表里的数据，输出应全是英文。
  - `python tools/scripts/verify_turn_balance.py`：打出来的 JSON 里 `scope`、`assumptions` 应是英文。
  - 重新导表：改了 UE 模板，要跑 `dev.bat gen`，把 `generated/code/ue` 的变化和模板放进同一次提交。不重新生成，`exporter-tests.yml` 的「校验六门语言的表管理器产物无漂移」会红。
  - Linux 镜像：`setup_dependencies.sh` 变了，`deploy/k8s/Dockerfile.cpp` 依赖层的缓存失效，下一次构建会把第三方库整个重编一遍。这是正常的，只发生一次；构建日志里依赖部分的提示应全是英文。留有 `build/docker-debug-current/cpp-toolchain.json` 的机器，要先跑 `python -X utf8 -B tools/scripts/refresh_docker_cpp_sdk.py`。
- Java 版（`luyuan-java/xuanming-server-mmo`）：TODO，见 §7。

### 13.10 不再留给评审：剩得少的逐条登记，剩得多的追到底（2026-12-22 第二轮）

- **问题**：§13.9 收尾时还有五类写法留给评审核对。可评审核对靠不住，正是 §13.9 开头写的那个问题；负责人也要求查出来的当天就补，不往后放。
- **办法**：不再一律问「这段中文会不会被打印」，先问「注释以外还剩多少中文」。
  - **剩得少的，一律报**，是数据的逐条登记进例外清单并写明用途。不看文字流到哪里，所以存进变量、放进列表、经过几层函数、跨包转手，怎么写都漏不掉。代价只有登记，全仓 21 条。
  - **剩得多的，才追去向**，只报会打印出来的。几百条数据也逐条登记的话，没人会看那份清单，登记就失去了意义。
- **各语言怎么分**：

  | 范围 | 注释以外还剩的中文 | 查法 |
  |---|---|---|
  | C++，含 UE 配表模板 | `static_assert` 234 条（编译期报错，不算）；另有 8 条，在 2 个文件里 | 一律报，登记 2 条 |
  | Go：`robot/`、各服务的 `cmd/`、`tools/`、`deploy/` | 24 条，在 10 个文件里：冒烟用的帮会名、战队名、残局标题，沙箱桩的判定词 | 一律报，登记 16 条 |
  | Go：`go/` 各服务 | 85 条：赛季与赛事目录、敏感词表、商品名等 | 已由 `tools/scripts/tests/test_go_no_display_text_to_client.py` 按文件登记条数，守卫不重复做 |
  | Go：`tools/battle_art_gen`、`tools/proto_generator` | 199 条，在 15 个文件里：给美术的清单、写进生成代码的文字 | 只报打印的 |
  | Java：`java/gm_admin` 以外 | 9 条，在 3 个文件里 | 一律报（`throw` 与异常构造除外），登记 3 条 |
  | Java：`java/gm_admin` | 216 条，在 10 个文件里：后台界面与接口文案，本来就是中文 | 只报打印的 |
  | Shell、Dockerfile、Git 钩子、批处理 | 没有 | 一律报 |
  | Python | 约 2000 条，绝大多数是写进配表的数据 | 只报打印的，含先攒后打印的（§13.9） |
  | PowerShell | 不进 `throw` 的 337 条，多数是数据 | 只报打印的，跨函数、跨脚本追 |
  | YAML（工作流与部署清单） | `echo` 一类 15 行，全部写进 CI 步骤摘要 | 只报打印的，步骤摘要不算 |

- **PowerShell 怎么追**（守卫里的 `_PsTextFlow`）：
  - **为什么必须跨脚本**：部署诊断常由 `tools/scripts/lib/*.ps1` 里的函数拼好，放进返回对象的 `Reason`，再由另一个脚本 `Write-Warning`。这次查出的 115 行里，只看单个函数能发现 21 行，另外 94 行要跨函数才看得到。
  - **做法**：先读完全部脚本，记下每个变量、对象属性、列表、函数返回值和形参的来源；再从每条输出语句往回找，找到写死的中文为止，报在中文所在的那一行。对象按属性区分，所以打印 `$result.Commit` 不会连累同一个对象里的 `Reason`。84 个脚本一起追，约 3 秒。
  - **`throw` 与打印**：只进 `throw` 的不报；同一段文字既打印又抛出的，按打印算。
  - **准不准**：拿 2026-10-13 全仓英文化之前的旧树对比，旧守卫报 171 行，新守卫报 375 行，旧守卫报过的一行没少。多出的 204 行看过，除 `go_services.ps1` 的 5 行外都该报。
  - **已知的近似**：同一个函数的所有调用点共用形参，所以报告里写的输出语句可能是另一处调用的；中文所在的行号不受影响。
- **改了什么**（115 行，6 个脚本，都在 `tools/scripts/` 下）：

  | 文件 | 行数 | 是什么文字 |
  |---|---|---|
  | `lib/k8s_client_entry.ps1` | 45 | 切换工作负载前「会断开谁」的说明；读线上 login ConfigMap 里登录渠道配置的解析问题与漂移 |
  | `k8s_deploy.ps1` | 33 | 收件箱消费开关的核对；battle、gate、login 与线上现状的漂移 |
  | `lib/release_common.ps1` | 16 | 版本号、镜像 tag、提交状态为什么不合格 |
  | `dev_tools.ps1` | 8 | 用法说明里夹着的中文 |
  | `k8s_gate_drain.ps1` | 7 | 排空 gate 时外部命令失败的原因 |
  | `k8s_route_tool.ps1` | 6 | `-RouteToolArgs` 的参数校验 |

  同步改了 7 个测试文件的断言：`k8s_client_entry_contract`、`k8s_deploy_contract`、`k8s_gate_drain`、`k8s_login_auth_provider_guard`、`k8s_route_tool`、`make_release`、`release_common_version`。
- **改文案时最容易漏的两处**，以后照这样查：
  1. **否定断言**。「输出里不应出现某句中文」这种断言，原文改成英文后永远成立：测试照样绿，却什么也拦不住。改文案要拿原句搜一遍测试，正向、否定一起改；这次改了 3 条。改完把全仓匹配式带中文的否定断言列了一遍，检查脚本输出的只有 4 条，对应的都是仍为中文的 `throw` 文字，还有效。
  2. **引用日志原文的文档**。运维手册让人按原文搜日志；日志改了英文、手册没改，照着搜什么也搜不到，很容易误判成「没有出错」。
     - **查法**：取几个历史提交里源码字符串中的中文，减去现在源码字符串里还有的，剩下的就是「以前打印、现在不打印」的；再看文档的行内代码与代码块有没有引用它们。漏过两次，都要防：
       - 只能拿字符串比，不能连注释一起比，否则注释里还留着同样几个字的会漏掉（`selectGateTargets` 那条）。
       - 按连续汉字取片段会漏掉中英夹杂、每段只有两三个字的（`CreateBattle 成功`、`scene 回 UNKNOWN,不终结`）。行内代码要再按整句比一遍，占位符处断开。
     - **注意**：本机仓库是部分克隆，读历史文件要设 `GIT_NO_LAZY_FETCH=1`，否则 git 会逐个去网上取，像卡死一样。设好之后全仓一遍约 25 秒。
     - **改了** 13 份文档 35 处，多数是 2026-10-13 那次全仓英文化留下的：`docs/design/` 下的 `k8s-client-entry.md`、`turn-based-battle-server.md`、`microservice-zone-contract-20260914.md`、`pve-team-size-matching.md`、`guild-phase2/` 的 01、02、04、06、07、92；`docs/ops/` 下的 `cross-zone-failure-test-runbook.md`、`player-inbox-runbook.md`、`wechat-qq-sandbox-runbook.md`。写进去的每句英文都在源码里核对过原文。
     - **有 3 处不只是换文字**，步骤本身已经过期，一并更正：`pve-team-size-matching.md` 要看的 `[matcher] 凑单成功` 已随旧撮合循环删除，改看 battle 的建房日志；`guild-phase2/01-storage.md` 的两条按「启动期自动建表」写，而常驻 guild 早已只读核对。
     - **没改**：真实运行留下的证据、已经就地注明是旧文案的句子、描述已删代码的段落。
     - 脚本与监控规则也用同样的办法查过，没有拿旧中文去匹配日志的。
- **口径**（沿用，写明免得再问）：`throw` 的文字可以是中文，里面包着一段英文原因也不改，例如 `拒绝部署:uncommitted changes against HEAD …`。异常被 `catch` 住再打印出来的同样不改，它仍是异常文字。要不要连异常一起改英文是另一个决定，和 §7 里 Java 版那条待定的是同一个问题。
- **量过但没采用的**：
  - **Go 也追去向**：原型在旧树的 262 条里只抓到 26 条，另有 11 条误报；拿现在的代码跑，没有真问题，误报 18 条。登记制更简单，也更全。
  - **PowerShell 也逐条登记**：337 条，多数是数据，清单没人会看。
  - **Python 按函数名跨文件追**：得到 9613 条流向，几乎全是写进配表的数据。
- **还看不到的**（逐条查过，现有代码里没有要改的；评审新代码时只需要看这几处）〔2026-12-24 更正：这句话 12-22 写下时不对，漏了 compose 的 `${变量:?说明}`，已改并收进守卫，见 §13.11；下面的清单已按那次普查更新〕：
  - Python：由别的文件的函数 `return` 过来再打印的；经过类方法的；放在字典里由 `json.dumps` 整份打出来的。
  - `tools/battle_art_gen`、`tools/proto_generator`、`java/gm_admin` 与 YAML 内嵌脚本：先存进变量再打印的。
  - 守卫不认的文件：CMake、SQL、C#、前端、补丁（`.patch`）、Python 代码模板，以及文件名里没写明语言的三个模板（§13.9 列了名字）。
- **只读自查**：
  - 守卫全仓 0 条，例外清单 25 条全部命中；守卫单测 51 条通过（新增 11 条）。拿旧守卫跑新单测，12 条不通过，说明这些用例拦得住倒退。
  - 新守卫扫改之前的脚本，报的正是表里那 115 行。
  - 改过的 13 个 PowerShell 文件都能解析，换行符与 BOM 没变（按字节数）。
  - `test_go_no_display_text_to_client.py`、两个 C++ 预检、`check_go_format.py`、`check_docs_repo_paths.py` 都通过。`check_commit_completeness.py` 仍只红 `robot/vendor` 的 27 个旧副本，见 §13.9。
- **交 Gemini 执行**（除 §13.9 列的以外；被改的部署脚本和它们的测试都没跑，AGENTS §10.1）：
  - 上面 7 个测试文件各跑一次：`pwsh -NoProfile -File tools/scripts/tests/<名字>.tests.ps1`。`k8s_deploy_contract` 约 18 分钟，放后台跑；其余几个可以同时跑。
  - 失败时先看是不是断言里还写着旧中文：脚本这一轮只改了字符串，没有改判断。
- Java 版（`luyuan-java/xuanming-server-mmo`）：TODO，见 §7。

### 13.11 第三轮：按文件类型普查，再拿真实日志核对（2026-12-24）

- **又漏了一类**：compose 必填变量的说明。变量没配时，docker compose 会把 `${变量:?说明}` 里的说明接在 `required variable … is missing a value:` 后面，打到标准错误。`deploy/debug/compose.game.yml` 有 118 处写的是「请先准备配置」。前两轮从「打印语句」出发，YAML 只想到内嵌脚本里的 `echo`，没想到工具会替我们打印。
- **改了什么**：
  - 118 处改成 `run tools/scripts/prepare_docker_debug.py first`。没有照字面译，直接点名要跑的脚本，与文件开头的说明一致。用同一套变量渲染，改前改后的配置完全相同（31 个服务）。
  - 守卫把 YAML 里 `${变量:?说明}` 所在行也算打印；`${变量:-缺省值}` 是数据，不算。拿新守卫扫改之前的文件，报的正是这 118 处。
  - `deploy/gm-admin/mail-scene.compose.patch` 里还有 6 处，没改：`mail-README.md` 写明它只留作证据，对现在的 compose 也已经应用不上。
- **会影响谁**：GM Scene 提升回执记着 `compose.game.yml` 的 SHA-256。文件一改，旧回执就作废，核对时报 `GM Scene reviewed base Compose changed`。正在用这种回执的机器，要用 `deploy/gm-admin/scene-deploy.py` 重新生成一次；本机没有生效中的回执。
- **这一轮的查法**（可复用，与前两轮互补）：
  1. **按文件类型查**：把守卫不认的文件按扩展名归类，列出注释以外的中文，每一类问一句「谁会把它打印出来」。
  2. **YAML 按所在的键归类**，不只看 `echo`。
  3. **拿真实日志核对**：CI 的作业日志就是程序真正打出来的东西。这次下载了 C++ 单测、Go 各模块、网关、机器人、导表器和部署脚本测试的日志，挑出带日志级别又带中文的行，只有测试自己塞的数据和用例名。取日志用 `gh api --allow-escape-sequences "repos/<owner>/<repo>/actions/jobs/<作业号>/logs"`，不加这个参数会报错，一个字也取不到。

  | 范围 | 注释以外的中文是什么 | 要改的 |
  |---|---|---|
  | YAML，1747 行（不含上面 118 处） | 告警说明 1545 行，步骤名与任务名 109 行，内嵌的日志采集配置里的注释 55 行，CI 步骤摘要 33 行，商品名与界面名 5 行 | 0 |
  | 前端：GM 后台、赞助页 | 界面文字 | 0 |
  | JSON | 看板标题、玩法预设名、流水线任务名、仿真结果 | 0 |
  | 归档的 `.mjs` | 写进配表的数据 | 0 |
  | 代码模板、SQL、MSBuild | 注释、文档字符串、建表 `COMMENT` | 0 |

- **CI 抓到上一轮漏改的一条断言**：`k8s_deploy_contract` 断言输出里有「可变 tag」，文案已改成 `is mutable`，断言没跟着改，已在 `c23b59a86` 补上。
  - **为什么漏**：当时判断一条断言过没过期，看的是这几个字「源码里还有没有」，而注释里还有。§13.10 给文档定的「只能拿字符串比」，对断言同样适用。
  - **补查**：按这个口径把 PowerShell、Python 测试里带中文的断言重查了一遍，没有别的。Go、Java、C++ 先只查了否定断言，以为肯定断言漏改了 CI 会红。
  - **这个「以为」不成立**：带构建标签的 45 个 Go 测试文件、没配连接串就跳过的约 980 条 Go 用例、`gateway_node` 与 `config_node` 以外的 Java 测试，CI 都没有真正跑过。这部分的肯定断言已单独查过：带中文的期望 96 处，85 处是用例自己塞的数据，11 处源码里还在；英文短语也逐条核过，都对得上。
  - **记住**：肯定断言漏改会红，前提是 CI 真的跑它；否定断言漏改照样绿，只能靠查。
- **§13.5～§13.10 交 Gemini 执行的，CI 大多已经跑过**：`go/` 各模块的编译与测试、7 个部署脚本测试、`bag_test`（1391 条通过，2 条要专用 Redis，跳过）、导表器单测、改表脚本的单测、`verify_turn_balance.py`、网关的 `mvn test`、C++ 镜像的依赖层与节点编译；`generated/code/ue` 也已随模板重新生成。
- **CI 原先跑不到的，这一轮接了进去**：§13.7 的 `tools/battle_art_gen`、`tools/data_consistency_check`、`tools/proto_generator/protogen`，§13.8 的 5 个 `tools/scripts/tests` 单测与 navmesh 的 `test_deploy_authored_local.py`。其中 `data_consistency_check` 从 11-13 起就编不过，依赖清单已补。推送后看第一次 CI；protogen 整个模块先放观察窗口，只跑不判红。来龙去脉见 [CI 从来不跑的测试](smoke-only-defect-gates.md#ci-从来不跑的测试2026-12-24)。
- **仍待 Gemini 的**：
  - 各工具的 `-h`、login 冒烟、看一次 `/metrics`（§13.6～§13.8）；
  - 5 个改表脚本的 `--dry-run` 与 `verify_schema_parity.py`（§13.9）；
  - 留有 `build/docker-debug-current/cpp-toolchain.json` 的机器，跑一次 `refresh_docker_cpp_sdk.py`（§13.9）。
- **只读自查**：守卫全仓 0 条，单测 52 条通过（新增 1 条）。`docker compose config` 在变量没配时打出来的就是新的英文。
- **这一轮不用另外交 Gemini**：读这份 compose 的 4 个合同测试（`docker_debug_sql_boot`、`etcd_maintenance_contract`、`infra_image_pin_contract`、`logical_db_deploy_contract`），`deploy/debug/` 有改动推送后 CI 会自动跑。
- Java 版（`luyuan-java/xuanming-server-mmo`）：TODO，见 §7。
