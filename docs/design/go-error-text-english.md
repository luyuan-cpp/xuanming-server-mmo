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

守卫仍然看不到、留给评审的有两类：

- **参数不是 format + args 形态的包装函数**，例如 `reject(reason string)` 再写进日志。这类函数要逐个参数追踪去向才能判准；只看调用里有没有中文，会把交给应答字段的参数也算进去。例如 `rejectChannelPick` 的中文实际进的是 message 参数，不是写日志的 reason。2026-12-08 全仓量过：含中文的包里有 550 个这样的函数，候选调用点 5 个，全是 `rejectChannelPick`；逐个参数核对后，没有一个把中文交给写日志的参数。为零发现的一类加逐参数数据流分析不划算，所以不进守卫。
- **跨包调用的包装函数**：守卫逐包认包装函数，不解析 import。

查法：列出模块非测试代码里的全部中文字面量（可复用守卫的 `_go_tokens`），逐条看去向，只要流进错误或日志就改。下列文本不在范围内：

- flag 帮助与工具用法说明；
- 指标 Help；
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
- **Java 版：TODO**。Java 仓的异常消息口径还没定。C++ / Java 的 `throw` 目前不在守卫范围内。要定的问题是：会进日志或跨服务返回的异常消息，是否与 Go 错误值同口径改成英文。定下来后，在 Java 仓的 `PARITY.md` 登记。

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
  - 其它服务（chat、match、trade、guild、data_service 等）的 flag 帮助仍是中文。是否把 flag 帮助纳入全仓范围，由负责人定。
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
