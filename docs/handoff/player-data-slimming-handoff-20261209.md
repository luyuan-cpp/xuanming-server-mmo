# 玩家数据瘦身第一批：交接单（2026-12-09，2026-12-10 更新）

> 设计与理由：[player-data-capacity-and-slimming-audit.md](../design/player-data-capacity-and-slimming-audit.md) §7–§9。
> 负责人口径：个人游戏、未上线、玩家数据可全清；全部在 main 上改、不开分支、不提交；按最标准的做法定，不等压测；Java 只登记待做。
> Claude 已改完代码与文档：2026-12-09 第一批；2026-12-10 补了成局表建房原件的清理、点名成局意图类型的统一、请求收据的保留期清理（服务端加客户端）；2026-12-11 做了已提交快照只留证据、删掉 10 个没人读的存档字段、灵市与游历手记的表行数启动校验；游历手记又补了档位序号上限 32（每期纪念键数按构造封顶）、开卡附赠框每个套餐只送一次（新存档字段）、三张表的 id 钉死（审计文档 §9.3 末尾）。写完时都没有编译、没有跑测。**2026-12-18 的状态**：服务端代码已随 `fe2e71d89` 在主分支 CI 上编译通过（Go 全模块含不连库的单测、C++ 三个节点的 Linux 编译、存档字段台账、协议生成物一致）；还没有运行结果的是 CI 不跑的那几样——`bag_test` / `cross_zone_test` 等 C++ 单测、带 `MATCH_IT_TIDB` 的真库用例、客户端编译体检与 EditMode 用例（客户端 CI 没配 Unity 许可证，测试一步被跳过）、冒烟、存档大小实测。§1 的生成已做过并提交，§2–§4 仍要 Gemini 在本机跑；§6 是没做的部分与原因。

## 1. 生成与编译

1. `dev_tools.ps1 -Command proto-gen-run`。改过的 proto：
   - `proto/common/database/bag_quest_mail_data.proto`：`ItemEntry` 只留 4 / 5 / 15，其余 `reserved`（B2）。
   - `proto/match/match_authority.proto`（2026-12-10 有字段与索引变化）：
     - `MatchJoinIntentRecord` 加 `created_ms = 13`，加索引 `created_ms,player_id,request_high,request_low`。
     - `MatchDirectIntentRecord` 加 `created_ms = 13`，加索引 `kind,created_ms,owner_id,request_high,request_low`。
     - 其余是注释（`MatchBattleSettlementSourceRecord`、`MatchDirectIntentRecord.kind`、`MatchFormationRecord.create_request`、`MatchBattleCompletionRecord` 的 `raw_payload` / `next_retry_ms`）。
   - `proto/team/team_authority.proto`：`TeamActionReceiptRecord` 加索引 `created_ms,actor_id,request_high,request_low`。
   - 2026-12-11 删掉的存档字段（都写了 `reserved`，见审计文档 §9.5）：
     - `proto/common/component/player_comp.proto`：`PlayerProfileComp` 20、21，`PlayerRenameOp` 6。
     - `proto/common/component/player_battle_result_comp.proto`：`PlayerBattleResult` 44、45。
     - `proto/common/component/player_festival_beast_comp.proto`：`FestivalBeastPeriodProgress` 4、`FestivalBeastPermanentEligibility` 6。
     - `proto/common/component/player_trial_journal_comp.proto`：`TrialJournalSoloRecord` 2、`TrialJournalCoopRecord` 3。
     - `proto/common/component/player_travel_pass_comp.proto`：`TravelPassSeasonProgress` 8。
   - 2026-12-11 新加的存档字段：`proto/common/component/player_travel_pass_comp.proto` 的 `PlayerTravelPassComp.bonus_frame_granted_plan_mask = 7`（服务端内部存档，不在客户端生成集合里）。
   - 生成器会重出 `proto/persist_schema_gen.txt`（`tools/proto_generator/protogen/internal/persistschema`），给删掉的字段补 `retired=` 行，不手改。生成器报「删字段没写 reserved」就是哪里漏写了，回报 Claude。
   - `PlayerComp`、`PlayerBattleResultComp`、`PlayerTrialJournalComp` 在客户端的生成集合里：服务端生成完，在 `mmorpg-client` 跑 `tools/gen_proto.ps1`、`tools/gen_messageids.ps1`（`docs/rules/proto-and-tables.md` §2）。客户端脚本没有读这些字段，重新生成后不用改客户端代码。
2. 编译 scene（C++）与受影响的 Go 服务：`shared`、`player_inbox`、`mail`、`match`、`data_service`、`friend`、`trade`、`guild`。
3. 客户端这次改了 C#（§5），并且要重新生成协议（见上），在 `mmorpg-client` 跑 `tools/client_compile_check.ps1`。
4. （2026-12-11 补）`dev.bat export` 导一次表。`data/schema/travelpassseason_table.proto`、`travelpasstier_table.proto`、`afkpassrule_table.proto` 加了表级 `(cfg_ids_permanent)`，缺台账时导表器打「台账缺失、按当前表初始化」的 WARNING 并新建 `tools/data_table_exporter/state/permanent_ids/` 下的 `travelpassseason_ids.txt`（1..6）、`travelpasstier_ids.txt`（101..610 共 60 行）、`afkpassrule_ids.txt`（1、2），这是预期的；三个台账和导出产物一起提交。别的报错回报 Claude。

## 2. 清档与建表（上线前一次性）

B1 / B2 让旧存档 fail-closed；2026-12-11 起，旧存档里有开卡附赠框、却没有套餐位（`bonus_frame_granted_plan_mask`）的也算坏存档，游历手记的界面、积点、领奖、佩戴都会被拒。按 [stress-testing.md](../rules/stress-testing.md) 的清场流程全清：
- MySQL 全部逻辑库，包括 Go 各服务的 seq 表；
- Redis；
- Kafka；
- etcd，但保留 `/id_issuer/` 与 `/id_registry/` 两组键。

match 库必须清掉重建，不能只在旧库上跑迁移：
- 新写法往 `match_join_intent`、`match_direct_intent` 写 `created_ms`，没有这一列时每次入队、每次点名成局都会报未知列。
- 三条新索引是普通索引。迁移器对已有的表只报计划、不擅自补；缺了它们 `CheckCandidateIndexes` 拒绝接流。
- 顺序：先做第 1 节的生成（描述符里才有新列和新索引），清库，再跑 `match -f etc/match_service.yaml -migrate`。

只在本地 / 测试环境做，不碰生产集群。

## 3. 要跑的测试

### 3.0 可以直接复制的命令（2026-12-18 补）

下面几条覆盖本交接单里 CI 不跑的全部用例；逐个文件、逐个用例的清单在本节后面，红了对着清单看是哪一批改动。每条命令的日志都留着，红了把首错原文交回 Claude Code。

C++ 单测（仓库根目录；脚本自己串行编译，一个工程整组跑完才算数）：

```powershell
pwsh tools/scripts/run_cpp_tests.ps1 -Build -Filter bag_test -LogDir build/verification/player-data-slimming
```

```powershell
pwsh tools/scripts/run_cpp_tests.ps1 -Build -Filter cross_zone_test -LogDir build/verification/player-data-slimming
```

```powershell
pwsh tools/scripts/run_cpp_tests.ps1 -Build -Filter currency_test -LogDir build/verification/player-data-slimming
```

- 存档大小的实测也在第一条里：`bag_test` 的日志里以 `[SaveCost]` 开头、带 `row_bytes` 的三行，原样交回 Claude Code，回填审计文档 §9.6。

match 的真库用例（在 `go/match` 目录；`<端口>` 换成一台一次性 TiDB 的本机端口，地址必须写成数字回环地址加端口。用例自己在上面建一个临时库并建表，不碰开发库，也不依赖第 2 节的清档）：

```powershell
$env:MATCH_IT_TIDB='127.0.0.1:<端口>'; $env:MATCH_IT_REQUIRE_TIDB='1'; go test ./internal/authority/ -count=1 -timeout 60m
```

- 设了 `MATCH_IT_REQUIRE_TIDB=1` 之后连不上库是失败，不是跳过；输出里不应该有 SKIP。
- 这一条整包跑，收据清理（`TestRequestReceiptTiDBPurge*`）、终局原件与建房原件清空（`TestTerminalTiDB*`）、点名成局意图类型（`TestDirectTiDB*`）、作废相关的几组都在里面。

客户端（在 `mmorpg-client` 目录）：

```powershell
pwsh -File tools/client_compile_check.ps1
```

- 编译体检只编运行时代码，不编测试。测试用 Unity 的 Test Runner 跑 EditMode，至少跑这几个类：`DurableRequestFileStoreTests`、`FileMatchJoinRecoveryTests`、`TeamActionRecoveryTests`、`TeamClientTests`、`RegionProbeClientTests`。客户端 CI 没有 Unity 作业（12-18 删了，原因写在客户端 `.github/workflows/ci.yml` 的注释里），这一步只能本机跑。

冒烟（仓库根目录，先重新编译起服，再跑门禁；门禁退出码 0 才算过）：

```powershell
pwsh -NoProfile -File tools/scripts/build_and_start_game.ps1
```

```powershell
pwsh -NoProfile -File tools/scripts/smoke_gate.ps1
```

- 第 2 节的清档要在起服之前做完，否则 match 会因为缺新索引拒绝启动，旧存档也会被判成坏存档。

### 3.1 逐项清单

C++：
- `cpp/tests/bag_test/`：`bag_instance_data_test.cpp`、`bag_java_parity_test.cpp`、`player_feature_persistence_test.cpp`、`player_equip_attribute_test.cpp`、`player_mission_system_test.cpp`。
- `cpp/tests/currency_test/`：`asset_op_ledger_test.cpp`、`asset_op_system_test.cpp`。
- `cpp/tests/cross_zone_test/cross_zone_test.cpp`（含 `ExitPersistCause.*`）。

Go 单测：
- `go/shared/assetop/...`
- `go/player_inbox/...`
- `go/mail/internal/...`
- `go/match/internal/...`，其中 2026-12-10 新加的不连库用例：
  - `internal/logic/request_receipt_purge_test.go`：`TestRequestReceiptPurgeWalksEveryKindThenEndsTheRound`、`TestRequestReceiptPurgeRetriesTheFailedPageNextRound`。
  - `internal/authority/request_receipt_purge_test.go`：`TestRequestReceiptPurgeRejectsUnknownKindAndNonPositiveRetention`。
  - `internal/authority/direct_admission_native_test.go`：`TestDirectIntentKindsInUseAndWhoStartsThem`。
- `go/data_service/internal/config/...`
- `go/friend/...`

Go 真库用例：
- `go/player_inbox/internal/inbox/payload_clear_integration_test.go`（`-tags integration`）。
- `go/mail/internal/data/sweep_test.go` 的 TiDB 用例，门控 `MAIL_RANK_TEST_TIDB`。
- `go/match/internal/authority/`（门控 `MATCH_IT_TIDB`；用例自己在那台 TiDB 上建临时库并建表，不依赖第 2 节的清档）：
  - `completion_test.go` 的 `TestTerminalTiDB*`，含 `TestTerminalTiDBPublishedCompletionPayloadClearedAfterRetention`（同时核建房原件清空）与 `TestTerminalTiDBAbortedFormationCreateRequestClearedAfterRetention`（ABORT 局）。
  - 2026-12-10 改了 ABORT 终局行的写法（`next_retry_ms` 写落库时刻，`terminal_abort.go` `commitAbortTx`），作废相关的用例整组重跑：`terminal_abort_test.go`、`deadline_evidence_test.go`、`manual_abort_test.go`、`instance_gone_test.go`、`rejected_original_abort_test.go`、`ready_recovery_test.go`。
  - 请求收据的保留期清理，`request_receipt_purge_test.go` 的五个 `TestRequestReceiptTiDBPurge*`：组队动作回执到期删除、待处理的入队意图不删、点名成局意图只删终态且只删 kind 1 / 8、整队关单连成员行与意图一起删、只动本副本的片。
  - 点名成局意图的类型，`direct_admission_native_test.go`：`TestDirectTiDBServerStartedIntentsNeedNoCallerSession`、`TestDirectTiDBPlayerStartedIntentStillRequiresTheOwnerSession`。
  - 这次给 `match_join_intent`、`match_direct_intent` 的全部写入语句加了一列，入队、撤销、切磋、整队开战、点名成局相关的用例整组重跑。
- `go/guild/internal/logic/`：`trial_background.go` 给「终局原件已过保留期」加了单独的 POISON 原因，跑历练巡检的用例。
- `go/match/internal/logic/` 万象残局坊用例：开局意图类型号由 7 改成 8（与天墉生死状分开）。
- 两个全链路用例：`go/mail/internal/data/asset_arrival_fullstack_integration_test.go`、`go/trade/internal/commerce/asset_arrival_fullstack_integration_test.go`。

C++（2026-12-11 新加或改过的，`bag_test`、`cross_zone_test`）：
- `cpp/tests/cross_zone_test/save_seq_test.cpp`：`SaveSeq.SnapshotKeepsOnlyCommitEvidence`（快照只留证据）、原有的 `SaveSeq.SnapshotStripsLastSaveSeq`。
- `cpp/tests/bag_test/player_travel_pass_test.cpp`：`PlayerTravelPassTest.MoreSeasonRowsThanThePlayerCapFailValidation`，加整个文件（`RevokePremiumFromChargeback` 少了时刻参数）。
  - 同日补的：`TierIndexChangedUnderTheSameIdFailsValidation`（档位 id 必须等于期次 id × 100 + 序号）、`TierIndexBeyondThePerSeasonCapFailsValidation`（档位序号不超过 32，每期纪念键数按构造不超过 64）、`TravelPassRulesTest.BonusFrameIsRecordedOncePerPlan`（开卡附赠框每个套餐只送一次）。期次数上限那条改成按档位 id 规则生成档位 id。
- `cpp/tests/bag_test/afk_pass_test.cpp`：`AfkPassSystemTest.BonusFrameThatCannotBeRecordedRefusesThePurchaseBeforeCharging`，加整个文件（`AfkPassSystem::Buy` 多了一步扣款前预检；坏存档零扣费拒绝，正常开卡后核套餐位）。
- `cpp/tests/bag_test/player_spirit_shop_test.cpp`：`PlayerSpiritShopTest.MoreLimitedGoodsRowsThanThePlayerCapFailValidation`。
- 删字段改到的：`persist_round_trip_test.cpp`、`player_battle_settlement_test.cpp`、`player_festival_beast_test.cpp`，以及试炼手记、改名的用例整组重跑。
- 读已提交快照的各组用例整组重跑：`asset_op_system_test.cpp`、`player_inbox_system_test.cpp`、`player_inbox_reply_test.cpp`、`player_activity_system_test.cpp`、`player_equipment_craft_test.cpp`、`player_equipment_material_reward_test.cpp`、`player_equip_loadout_test.cpp`、`player_feature_persistence_test.cpp`、`player_festival_beast_test.cpp`、`player_battle_settlement_test.cpp`、`cross_zone_test.cpp`。
- 实测存档大小：跑 `player_save_cost_test.cpp` 的 `PlayerSaveCostTest.ReportsStageCostsForThreeTiers`，把输出里的 `[SaveCost] ... row_bytes` 几行原样交回 Claude，回填审计文档 §9.6。

PowerShell 契约：
- `tools/scripts/tests/loop_liveness_alerts_contract.tests.ps1`：循环点位 17 个（新加 `match.request_receipt.purge`），保留期清理四个（新加 `purge="completion_payload"`、`purge="request_receipt"`）。

客户端 EditMode（`mmorpg-client`）：
- `Assets/Tests/EditMode/Net/DurableRequestFileStoreTests.cs`：六个保留期用例，加上原有用例（存储的首部解析改过，原有的归属修订号用例要一起过）。
- `Assets/Tests/EditMode/Tianyong/TeamActionRecoveryTests.cs`：`UnknownActionHeldInMemoryPastTheRetentionIsNotReplayed`、`UnknownActionHeldInMemoryPastTheRetentionNoLongerBlocksADifferentWrite`。
- `Assets/Tests/EditMode/Tianyong/TeamClientTests.cs`：`UnknownStartHeldInMemoryPastTheRetentionIsSentAsANewRequest`、`UnknownStartPastTheRetentionStopsBeingQueriedWhenTheServerHasNoAnswer`。
- `Assets/Tests/EditMode/Battle/RegionProbeClientTests.cs`：`UnknownJoinWhoseOriginalHasExpiredLeavesTheQueueOnNotQueued`，加整个文件。
- 用到这个存储的其余用例整组重跑：`FileMatchJoinRecoveryTests`、`GuildEconomyRecoveryTests`、`CommerceClientTests`，以及打造、活动领奖、瑞兽、技能制书的恢复用例。

失败保留首错日志，回报给 Claude 修。

## 4. 冒烟

保留期清理要等 30 天才动，冒烟看不到，靠第 3 节的真库用例。冒烟要看的是这次改到的写入路径没有坏：
- 入队、撤销入队；五行幻境或试炼誓约的单人开局（都要往 `match_join_intent` / `match_direct_intent` 写新列）。
- 组队后整队开战、开战后撤销；组队动作（邀请、踢人、转让、离队）。
- 点名成局的各个入口各开一局：赛事对局、瑞兽、天墉生死状、万象残局、切磋、帮战（意图类型的判定这次统一过，残局的类型号由 7 改成 8）。
- match 启动日志里没有 `CheckCandidateIndexes` 的拒绝；`match_loop_last_run_unixtime{point="match.request_receipt.purge"}` 每分钟前进，`match_retention_purge_failures_total{purge="request_receipt"}` 不增长。删除行数的计数器 `match_request_receipt_purged_total` 要等真有行被删才出现。
- 2026-12-11 改到的路径各走一遍：改名、瑞兽胜场与领取、试炼手记刷新最佳回合、游历手记积点 / 解锁典藏 / 领奖、战斗结算界面、资产到账与收件箱确认（已提交快照只留证据，确认要照常回）。scene 启动日志里有 `[SpiritShop] Table check finished ... ok=true`，没有 `[TravelPass] TravelPassSeason has ... rows` 这一行，也没有 `[TravelPass] Invalid TravelPassTier rows`（档位 id 规则、序号 1..32）。买一张季享卡，照常开卡并拿到附赠头像框；接着再买一张，照常加 90 天、头像框不重复送。

## 5. 客户端改动（`mmorpg-client`，同样没有编译、没有跑测）

- `Assets/Scripts/Net/DurableRequestFileStore.cs`：可选的保留期。首次落盘的时刻记在文件首部；过期记录与「角色换主人之前留下的记录」走同一条作废路径；新增 `Retired(player, value)`。
- `Assets/Scripts/Net/FileMatchJoinRecovery.cs`、`Assets/Scripts/Game/GameClient.cs`：入队、整队开战、组队动作三处存储开 7 天保留期。其余存储不变，文件格式也不变。
- `Assets/Scripts/Game/Team/TeamClient.cs`、`TeamClient.ActionRecovery.cs`：进程里还挂着的原件过了保留期不再重放；整队开战的恢复查询没有答复、原件又已过期时放下，不再反复查询。
- `Assets/Scripts/Game/Battle/BattleClient.cs`：结果不明的入队，原件过期之后服务端回「不在排」就离开排队，不再等撤销墓碑（服务端到期会清掉收据，不会再回「已撤销」）。
- 没有新增界面文案。（要导一次表是为了服务端的 id 台账，见 §1 第 4 条。）

## 6. 没做的部分

结论与逐表原因写在[审计文档](../design/player-data-capacity-and-slimming-audit.md) §9，这里只列要点，不重复：

- **请求收据类表里不清的**：各类邀约表、`mail_request_receipt`，以及点名成局意图里由服务端业务发起的类型（§9.1 末尾两处有原因）。
- **明确不清的表**：`match_rating_applied`（评分入账去重靠它；2026-12-22 之前换季检查也读它）、`match_grudge_applied`、`match_ranked_battle`、成局行本身，以及 trade / guild 的业务记录表（§9.2）。
- **`transaction_log` 索引**：7 条都有查询在用，不删（§7.4）。
- **§5.2 的 P1 上限收紧**：2026-12-11 逐项定了结论（§9.3），都不改存储结构，灵市与游历手记加了表行数启动校验。两处玩家看得见的上限（战报 100 条、临时格 200）按现值不动，理由见 §9.3。
- **扫到但留着的字段**：`BaseAttributesComp.stamina`、压测探针两个字段（§9.5）。

## 7. Java 版

不写代码，已在 Java 仓 `PARITY.md` 登记「2026-12-09 玩家数据瘦身第一批（Java 待做）」，2026-12-10 的三项补在同一节，2026-12-11 的几项也补在同一节。
