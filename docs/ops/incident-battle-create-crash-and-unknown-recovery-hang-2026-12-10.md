# 事故报告：联调进战触发 `battle.exe` 断言崩溃，重启后又卡死「连接战斗中」长达 32 分钟（含同批启动/编译阻塞与待审修复清单）

- **日期**：2026-12-10。现象发生在上午 08:14–09:07（本机时区 UTC−5）。
  - 本文时间一律按本机时区 UTC−5 写；C++ glog 行内时间戳为 UTC+8（比本机快 13 小时），文件名时间戳为 UTC；Go 日志带 `-05:00` 偏移。
- **级别**：主事故 A1（战斗节点进程崩溃，本地开发增量构建 ABI 错位）+ 主事故 A2（P2 级可用性缺陷：成局 `UNKNOWN` 态遇战斗节点崩溃换实例时，恢复循环未触发实例消失提前作废，玩家卡死到权威截止时间）；另含联调期间一并暴露并临时修复的 3 处代码问题（B1–B3）。项目未上线，无生产影响。
- **环境**：负责人本机 Windows，`start_game.ps1 -Zones 1` 单区本地服务器（C++ `gate`/`scene`/`battle`、14 个 Go 微服务、Java `gateway_node`、Docker MySQL/Redis/etcd/Kafka），Unity 客户端，账号 `dev_01`、角色 `8545318271738224235`，代码基线 `2209dc302`（含 `17b25fe83`）。
- **发现方式**：负责人要求编译并启动全套服务器进行全功能冒烟测试，实测中依次遇到：（1）编译失败与 `chat` 跳过；（2）进战连不上战斗服；（3）修好 `battle.exe` 重启后仍持续卡在「连接战斗中」。
- **当前状态**：5 处改动均已在本地工作区落码并完成对应二进制编译与 1 区拉起，**未提交 git，大部分未跑全量单测**，本文完整整理原始证据、改动范围与待审争议点，**交 Claude Code 逐项审计**。
- **审核后状态（Claude Code，2026-12-10 晚）**：五处改动与 §6 两项已逐项审核并当场修订，结论在 §8。A2、B3 现在的代码与 §2 里记的「Gemini 当时的改动」不同，以 §8 为准；§5 的待验证清单由 §8.10 取代。审核后的改动同样未编译、未运行、未提交。

---

## 0. 大白话总览（到底出了什么问题）

今天“战斗服连不上 → 一直卡在连接战斗中”其实是由**两件事前后连锁**造成的，加上期间顺手暴露的 3 处阻塞：

1. **第一跳（为什么 08:33 连不上战斗服）—— `battle.exe` 一接单就崩了**：
   - 上次提交 `17b25fe83` 改了 `proto/battle/battle_data.proto`（新增字段 51 `skill_block_reasons`），但没有重跑 `proto-gen-run`。今天补跑协议生成后，`BattleActorState` 的内部 `_has_bits_[1]` 发生位漂移（旧版 `entry_max_health` 占 `0x200`，新版 `pet_cultivation` Field=41 占 `0x200`）。
   - 编译过程中宿主多次中断重启，导致 MSBuild 依赖跟踪（`.tlog`）丢失，`equipment_battle_effects.obj`（全仓唯一调用 `actor.set_entry_max_health()` 的对象文件，仍是 12/09 编出的旧 `.obj`）等 8 个旧对象文件没有跟着重编。
   - 08:33 你点进战时，`battle.exe` 执行 `CreateBattle`，旧 `.obj` 写 `entry_max_health` 时把 `0x200` 置 1，新版 `proto.lib` 序列化时把它当成 `pet_cultivation`（Field=41）已置位但指针为空，Protobuf Debug 断言 `VerifyHasBitConsistency` 当场把 `battle.exe` 崩掉。
2. **第二跳（为什么修好 `battle.exe` 重启后，还一直卡在「连接战斗中」）—— `match` 恢复循环漏报原实例已死**：
   - 08:33 那局战斗 `7731557643264043019` 崩在 `CreateBattle` 返回之前，数据库 `match_formation` 里留下了 `UNKNOWN` 态记录，权威截止时间 `deadline_ms` 距开局长达 **32 分钟**（到 `09:05:12`）。
   - 08:45 重启全服后，新 `battle.exe` 虽然还是监听 `127.0.0.1:50010`，但实例 UUID 已换成新的（`7bcc181b...` → `0cd7c162...`）。
   - `match` 的恢复循环 `runGlobalFormation` 每 2 分钟去问一次 `QueryBattleCreation`，新 `battle.exe` 因 UUID 不符返回空包（`State=UNKNOWN`、`TargetInstanceId=""`）。但代码只把成局继续推后 2 分钟，**漏调了 `suspectBattleInstanceLoss(s, f.BattleId)`**（而正常进房后的补签路径 `globalRequestBattleTicket` 是有调的）。
   - 因为旧局没进过 `state 4`，客户端拿不到战斗服地址、只持续轮询 `GetQueueStatus` 显示「连接战斗中」，于是实例消失提前作废永远不会被触发，账号一直被旧局冻住直到 32 分钟到期。
3. **同批遇到的另外 3 处阻塞（已做最小修复，均需 Claude Code 复核）**：
   - `go/match` 还有 5 个文件残留已 `reserved` 的协议字段（`Name`/`RoleTag`/`Desc`/`HonorTitle`/`SeasonName`/`TagLabel`），补跑 `proto-gen-run` 后直接编不过；
   - `chat -migrate` 建表 DDL 带 3 条 TiDB TTL 保留期注释，被 `go/shared/authoritysql/statement.go` 的 `schemaTiDBAnnotation` 白名单拒绝，导致启动器跳过 `chat`；
   - `GetRankedProfile`（`go/match/internal/authority/ranked.go:770`）在带写者围栏（`LOCK_TOUCH`）的连接池上开了 `ReadOnly: true` 事务，MySQL 报 `Error 1792: Cannot execute statement in a READ ONLY transaction`。

---

## 1. 时间线（UTC−5）

| 时间 | 事件 | 关键证据 |
|---|---|---|
| 06:52 | 首次跑 `build_and_start_game.ps1 -SkipStart`，`battle.vcxproj` 编不过 | `turn_battle_engine.cpp` 引用 `eBattleSkillBlockReason` / `skill_block_reasons`，但 `cpp/generated/proto/battle/battle_data.pb.h` 停留在 12/07 |
| 06:56 | 补跑 `proto-gen-build` + `proto-gen-run`（`proto_gen.no-unity.yaml`） | 生成 `battle_data.pb.{h,cc,go}`、`match_*.pb.{h,cc,go}`、`commerce.pb.{h,cc,go}`、`persist_schema_gen.*` 等 38 个文件 |
| 06:57–07:34 | 串行编 C++（中途宿主重启 3 次、触发 `mspdbsrv C1902` 与 `gate.pdb LNK1285`） | `gate.exe`/`scene.exe`/`battle.exe` 产出于 `bin/`，但 `lib/battle` 3 个旧 `.obj` 与 `nodes/battle_node` 5 个旧 `.obj` 漏编 |
| 07:34–08:01 | 编译 Go 16 服务 + 4 工具（全核构建触发宿主机重启并写坏 `%LOCALAPPDATA%\go-build` 缓存） | 改用 `GOMAXPROCS=2` + `GOFLAGS=-p=2` + 独立 `GOCACHE`；修复 `go/match` 5 处 `reserved` 字段残留后全部编通 |
| 08:15 | 首次 `start_game.ps1 -Zones 1` 启动成功，但 `chat` 建表失败被跳过 | `sql-boot-catalog.stdout.log`: `chat -migrate failed: authority runtime pool only accepts supported single data statements` |
| 08:19–08:24 | 在 `statement.go` 白名单补齐 3 条 TiDB TTL 注释，单测通过，重编 `chat.exe` 并补起 | 18/18 服务全部 Ready |
| 08:25 | 发现脚本退出后 Windows Job Object 回收了子进程，改为 `IsDaemon: true` 驻留启动 | `08:28:35` 全服 Ready，`/api/server-list` 返回 Zone 1 `OPEN` |
| 08:30:51 | 角色 `8545318271738224235` 进游戏查询论剑档案失败 | `match.stderr.log`: `GetRankedProfile failed ... Error 1792 (25006): Cannot execute statement in a READ ONLY transaction.` |
| **08:33:12** | **发起 PvE 单人战 `battle_id=7731557643264043019`，`battle.exe` 在 `CreateBattle` 崩溃** | `z1_battle.stderr.log`: `Check failed: VerifyHasBitConsistency(msg, table) is OK (INTERNAL: Has bits mismatch for Type=BattleActorState Field=41)` |
| 08:36 | 电脑重启 | 服务端退出；MySQL 仍留着 `7731557643264043019` 的未完结 `UNKNOWN` 成局（`deadline_ms=1796911512360`，即 `09:05:12`） |
| 08:41–08:43 | 清理 `lib/battle` 与 `nodes/battle_node` 全部 8 个旧 `.obj` 重编 `battle.exe`、重链 `scene.exe`；改 `ranked.go:770` 重编 `match.exe` | 零错误完成 |
| 08:46:09 | 持久拉起 1 区 18 服务 | `GetRankedProfile` 于 `08:47:44` 正常返回（22.3ms，无错误） |
| **08:47–08:50** | **重新进游戏仍持续卡在「连接战斗中」** | `match.stdout.log` 每 3 秒收到 `GetQueueStatus`；`battle` 在 `21:46:13` / `21:48:13` / `21:50:13` 连续 3 次收到 `QueryBattleCreation` 均无后续作废 |
| 08:53–09:07 | 修改 `global_match.go:439-454` 补齐 `suspectBattleInstanceLoss`，重编 `match.exe` 并重新拉起全服 | 18/18 服务 Ready，`/api/server-list` 正常 |

---

## 2. 逐项根因分析与修改详情（供 Claude Code 审计）

### 问题 A1：`battle.exe` 在 `CreateBattle` 触发 Protobuf `Has bits mismatch` 崩溃

- **原始证据**：
  - `bin/logs/cpp_nodes/battle.20261210-132811.luyuan.40660.log:113-114`（UTC+8 `21:33:12`）：
    ```text
    20261210 21:33:12.415795 41532 INFO  battle table fingerprint validation mode: mode=warn - battle_room_manager.cpp:330
    20261210 21:33:12.418432 41532 INFO  [Agones] unit created key=7731557643264043019 unit_count=1 state=Disabled - agones_gameserver_lifecycle.cpp:534
    ```
  - `run/logs/cpp_nodes/z1_battle.stderr.log:1-2`（UTC `13:33:12`）：
    ```text
    F1210 13:33:12.418647   41532 generated_message_tctable_lite.cc:228] Check failed: VerifyHasBitConsistency(msg, table) is OK (INTERNAL: Has bits mismatch for Type=BattleActorState Field=41
    )
    ```
- **精确根因**：
  1. `proto/battle/battle_data.proto` 新增 `map<uint32, eBattleSkillBlockReason> skill_block_reasons = 51;` 后，重生成的 `cpp/generated/proto/battle/battle_data.pb.h` 中 `BattleActorState` 的 `_has_bits_[1]` 发生位移：
     - 旧版：`set_entry_max_health()` 写 `_has_bits_[1] |= 0x00000200U`，`has_pet_cultivation()` 查 `0x00000100U`。
     - 新版：`set_entry_max_health()` 改写 `0x00000400U`，**`has_pet_cultivation()`（Field=41）改查 `0x00000200U`**。
  2. 全仓唯一调用 `actor.set_entry_max_health(...)` 的文件是 `cpp/libs/services/battle/system/equipment_battle_effects.cpp:70`，其产物 `build/cpp/intermediate/lib/battle/system/equipment_battle_effects.obj` 停留在 `2026/12/09 00:36:04`（早于 `06:56:34` 协议生成）。
  3. 进战建房时该旧 `.obj` 把 `_has_bits_[1]` 的 `0x200` 置 1，而 `_impl_.pet_cultivation_` 仍为 `nullptr`；Protobuf Debug `TcParser::CheckHasBitConsistency` 检查到 `has_bit && ptr == nullptr` 当场 `ABSL_CHECK_OK` 中止进程。
- **处理动作（无代码改动）**：
  - 删除 `build/cpp/intermediate/lib/battle` 全部 3 个旧 `.obj`（`battle_table_fingerprint.obj`、`battle_script.obj`、`equipment_battle_effects.obj`）与 `build/cpp/intermediate/nodes/battle_node` 全部 5 个旧 `.obj`（`battle_connection_admission.obj`、`player_service_interface.obj`、`battle_spectate_relay.obj`、`pve_llm_director.obj`、`register_handler.obj`），单进程 `_CL_=/MP1` 重编 `battle.lib` 与 `battle.exe`，并重链 `scene.exe`。
- **请 Claude Code 复查的残余风险**：
  - 以下目录中仍存在早于 `2026-12-10 06:56:30` 的旧 `.obj`（本次尚未全量清理）：`lib/scene`（47 个）、`nodes/scene`（22 个）、`nodes/gate`（20 个）、`lib/gate`（1 个）、`lib/modules`（12 个）、`lib/grpc_client`（23 个）。若其中有编译单元 `#include` 了本次重生的 `battle_data.pb.h` / `bag_quest_mail_data.pb.h` / `match_*.pb.h` / `commerce.pb.h` 且曾漏过 `.tlog` 依赖，运行时可能复现同类 `Has bits mismatch` 或内存布局错位。建议评估是否执行一次干净重编（或在 `build_and_start_game.ps1` 增加 proto 变更/断电后清理策略）。
  - **审核答复（Claude Code）**：逐个核过，`lib` 与 `nodes` 下没有比重生成的头文件旧的 `.obj`，不需要整体清掉重编；四个测试工程里有 31 个，跑 C++ 单测前要重编。`build_and_start_game.ps1` 已加上构建前自动删旧 `.obj` 的一步。见 §8.2。

---

### 问题 A2：`runGlobalFormation` 恢复循环遇原战斗实例消失/换 UUID 时漏调 `suspectBattleInstanceLoss`

- **原始证据**：
  - `bin/logs/cpp_nodes/scene.20261210-132758.luyuan.39532.log:520`（旧一轮进战）：
    `battle_id=7731557643264043019 battle_node_id=1 deadline_ms=1796911512360 prepare_deadline_ms=1796909622360`（`deadline_ms` 距开局约 32 分钟，即 `09:05:12`）。
  - `bin/logs/cpp_nodes/battle.20261210-134543.luyuan.32724.log`（新一轮重启后）：
    `21:46:13` / `21:48:13` / `21:50:13` 连续 3 次 `methods={QueryBattleCreation:0=1/2/3}`，但无 `CreateBattle`、无客户端接入。
  - `run/logs/go_services/match.stdout.log`：
    `08:47:50`–`08:50:32` 持续每 3 秒收到 `GetQueueStatus`，无 `JoinQueue`、无 `RequestBattleTicket`。
- **精确根因**：
  - `go/match/internal/logic/global_match.go:439-454` 的 `runGlobalFormation` 负责恢复 `UNKNOWN` 态成局：当 `DialEndpoint(f.TargetEndpoint)` 失败，或 `QueryBattleCreation` 返回错误/空包（新 `battle.exe` 复用同端口但 UUID 不同，按协议不回显 `TargetInstanceId`，回 `State=BATTLE_CREATION_UNKNOWN`、`TargetInstanceId=""`）时，仅调用 `s.Authority.Unknown(ctx, f)` 推后重试，**未调用 `suspectBattleInstanceLoss(s, f.BattleId)`**。
  - 对比同文件 `globalRequestBattleTicket`（第 646–655 行）在同样两种条件（`e != nil` 或 `q.GetTargetInstanceId() == ""`）下都会调用 `suspectBattleInstanceLoss(s, id)`。
  - 当 `battle` 崩在 `CreateBattle` 返回前时，成局永远未进入 `state 4`，客户端拿不到 `battle_endpoint`，永远不会走 `RequestBattleTicket`，结果 `instanceLossWatcher` 永远不会被触发，玩家被迫卡在「连接战斗中」直到权威截止时间。
- **Gemini 当时的改动**（`go/match/internal/logic/global_match.go:439-457`）。**审核后已修订，下面这段不是现在的代码**：拨号失败分支里的 `suspectBattleInstanceLoss` 已撤掉；查询分支那一处保留，但挪到本轮 `s.Authority.Unknown(ctx, f)` 之后。理由见 §8.3。
  ```go
  	conn, e := discovery.DialEndpoint(f.TargetEndpoint)
  	if e != nil {
  		// 原执行实例不可达时送入实例消失复核，避免卡在 UNKNOWN 直到长达数十分钟的截止时间。
  		suspectBattleInstanceLoss(s, f.BattleId)
  		s.HoldRelay(errors.New("match external outcome UNKNOWN"))
  		s.HoldRelay(s.Authority.Unknown(ctx, f))
  		return
  	}
  	client := battlepb.NewBattleNodeClient(conn)
  	qctx, qcancel := context.WithTimeout(ctx, 3*time.Second)
  	result, e := client.QueryBattleCreation(qctx, &battlepb.QueryBattleCreationRequest{BattleId: f.BattleId, PlacementOperationId: f.OperationId, TargetInstanceId: f.TargetInstanceId})
  	qcancel()
  	if e != nil || result.State == battlepb.BattleCreationState_BATTLE_CREATION_UNKNOWN {
  		if e != nil || result.GetTargetInstanceId() == "" {
  			suspectBattleInstanceLoss(s, f.BattleId)
  		}
  		metrics.ObserveGlobalFlow("recover", "unknown")
  		s.HoldRelay(errors.New("match external outcome UNKNOWN"))
  		s.HoldRelay(s.Authority.Unknown(ctx, f))
  		return
  	}
  ```
- **验证状态**：仅验证 `match.exe` 编译通过与服务启动成功；**未跑过 `go/match` 单测，也未新增回归单测**（之前跑 `go test ./internal/logic` 编译超 60 秒被主动取消以优先拉起服务）。
- **请 Claude Code 重点审核点**：
  1. `state 2/3`（`UNKNOWN`）下经 `runGlobalFormation` 送入 `instanceLossWatcher` 是否完全符合 `docs/design/battle-instance-loss-early-abort.md` 与 `AbortInstanceGone` 的安全边界？
  2. `runGlobalFormation` 持有工作租约期间触发 `suspectBattleInstanceLoss`、随后调用 `s.Authority.Unknown(ctx, f)`，而异步 `instanceLossWatcher` 不持工作租约直接调 `AbortInstanceGone`，两者在 SQL 锁、租约和终局写入上的并发交错是否完全无竞态/无误作废？
  3. 是否还需要检查：当 `runGlobalFormation` 刚启动尚未轮到下一次 2 分钟 `next_retry_ms` 时，玩家重登轮询 `GetQueueStatus` 是否也应该有触发机制或缩短恢复等待？以及需补齐对应的单测用例。
- **审核答复（Claude Code）**：
  1. 符合。`AbortInstanceGone` 不看成局停在哪个在途状态，只要求证据所指的原操作与原实例和成局行逐字一致（进事务前比一次，锁内再比一次），并且原件归自动路径裁决；任一条不满足就不写库。建房目标在提交点写定，战斗服只接发给自己实例号的建房请求，原进程确认不在之后，这一局不可能再建成。证据要同一实例两次相隔不少于 30 秒的「已不在」观察，截止之前只做只读查询，不会把在途的建房打掉。
  2. 没有竞态。`Unknown` 是一条带条件的 `UPDATE`（工作租约的取值相符、租约未过期、状态仍在途）；`AbortInstanceGone` 按「全员原 P → 成局 → 原票」加锁，锁内先复读终局，本来就不要求工作租约。作废先提交：`Unknown` 更新 0 行，转去核对工作租约并返回错误，不写任何东西。`Unknown` 先提交：作废在状态 3 的行上照常进行。另外把记可疑挪到了 `Unknown` 之后，本轮自己的写做完才让取证循环看到这一局。
  3. 不在 `GetQueueStatus` 里触发：客户端每 3 秒轮询一次，是最热的读路径，等于按玩家数放大的全量巡检。缩短等待改用另外两处：建房请求没成时当场记可疑；修启动顺序，匹配服重启后第一拍记下的可疑局不再被丢。单测已补两条接线测试（§8.3、§8.8）。

---

### 问题 B1：`go/match` 残留已 `reserved` 协议字段导致编译失败

- **原始报错**（补跑 `proto-gen-run` 后编译 `match.exe`）：
  ```text
  internal\ranked\catalog.go:389:3: unknown field Name in struct literal of type match.RankedPresetView
  internal\ranked\catalog.go:390:3: unknown field RoleTag in struct literal of type match.RankedPresetView
  internal\ranked\catalog.go:397:3: unknown field Desc in struct literal of type match.RankedPresetView
  internal\tournament\catalog.go:229:4: unknown field Desc in struct literal of type match.TournamentRewardTierView
  internal\authority\tactical_puzzle.go:461:23: prof.HonorTitle undefined
  internal\authority\tournament.go:103/283/308/362/2913: SeasonName undefined / unknown field
  internal\authority\tournament.go:3870:4: unknown field TagLabel in struct literal of type match.TournamentHighlightEntry
  ```
- **根因**：提交 `17b25fe83` 在 `proto/match/match_service.proto` 与 `proto/match/match_authority.proto` 将上述中文展示字段标为 `reserved`（改为客户端查本地表/本地化渲染），但未同步重生成 `go/proto/match/*.pb.go` 也未清理上述 5 个 Go 文件里的引用。
- **当前改动**：
  - `go/match/internal/ranked/catalog.go`：删除 `toPresetView` 中的 `Name`、`RoleTag`、`Desc` 赋值。
  - `go/match/internal/tournament/catalog.go`：删除 `RewardTierViews` 中的 `Desc` 赋值。
  - `go/match/internal/authority/tactical_puzzle.go`：第 461 行改为 `prof.HonorTier, _ = puzzle.DeriveHonor(...)`。
  - `go/match/internal/authority/tournament.go`：从 `tournamentSeasonCols`、`scanTournamentSeason`、`buildNewTournamentSeason`、两处 `INSERT INTO match_tournament_season`（27 列 → 26 列）及 `toTournamentSeasonView` 移除 `season_name`/`SeasonName` 并删掉未用的 `tournamentSeasonName`；在 `GetTournamentHighlights` 移除 `TagLabel` 及未用的 `candidate.label`。
  - `go/match/internal/authority/role_fence_purge_native_test.go`：第 94 行测试夹具移除 `SeasonName: "第一赛季"`。
- **验证状态**：仅验证 `match.exe` 编译通过；**未跑 `go/match` 全量单测**。
- **请 Claude Code 重点审核点**：
  1. **旧库 `season_name` 列兼容性**：`match_tournament_season` 删除 `season_name` 后，如果本机或测试环境旧 MySQL 表里还留着 `season_name VARCHAR(...) NOT NULL`（无 `DEFAULT ''`），两处 26 列 `INSERT` 会触发 MySQL `1364 Field 'season_name' doesn't have a default value`（参照 `ranked.go` 同类处理核对 `match_ranked_season` 与 `match_tournament_season` 的 DDL 与清档约定）。
  2. `puzzle.DeriveHonor` 与 `tournament.ClassifyHighlightTag` 目前仍返回已不再下发的中文文案第二返回值（现被 `_` 丢弃），请核对是否应连带精简签名或保留给测试。
- **审核答复（Claude Code）**：
  1. 不会触发 1364。`season_name` 在旧表里是可空的 `MEDIUMTEXT`，不是 `NOT NULL`；迁移工具对多出来的列只告警；读写语句都写明了列名，三处列数对得上（§8.4）。
  2. 已精简：两个函数都去掉了那个只为已删字段存在的返回值，调用方与测试同步改了（§8.4）。

---

### 问题 B2：`chat -migrate` 因 TiDB TTL 注释不在 `authoritysql` 白名单而建表失败

- **原始报错**（`run/logs/game-launcher/20261210-081425-480/sql-boot-catalog.stdout.log:5`）：
  ```text
  警告: Schema step for chat failed; it will not be started by this catalog: chat -migrate failed (exit code 1): Chat SQL migration failed: authority runtime pool only accepts supported single data statements
  ```
- **根因**：`go/chat/internal/authority/schema.go:48` 在聊天原件建表 DDL 中拼接了 TiDB 保留期可执行注释：
  `/*T![ttl] TTL=`accepted_at` + INTERVAL 30 DAY */ /*T![ttl] TTL_ENABLE='ON' */ /*T![ttl] TTL_JOB_INTERVAL='24h' */`。
  `authoritysql.OpenForMigration` 使用 `permissionSchema` 校验 DDL，而 `go/shared/authoritysql/statement.go:201` 的 `schemaTiDBAnnotation` 未登记这 3 条 `T![TTL]` 注释，导致 `validateStatementEnvelope` 返回 `errUnsupportedStatement`。
- **当前改动**：
  - `go/shared/authoritysql/statement.go:207-212`：在 `schemaTiDBAnnotation` 的 `switch normalized` 白名单中新增：
    - `"T![TTL] TTL=\`ACCEPTED_AT\` + INTERVAL 30 DAY"`
    - `"T![TTL] TTL_ENABLE='ON'"`
    - `"T![TTL] TTL_JOB_INTERVAL='24H'"`
  - `go/shared/authoritysql/statement_test.go:11`：在 `TestOnlySchemaAcceptsExistingMigrationControl` 增加带上述 3 条注释的 `CREATE TABLE` 正向用例（同步验证 `permissionReader`/`permissionWriter`/`permissionOperator` 全部拒绝）。
- **验证状态**：
  - 已运行 `go test ./authoritysql -run '^TestOnlySchemaAcceptsExistingMigrationControl$|^TestRuntimeStatementEnvelope$' -v` -> **PASS (0.964s)**。
  - 重编 `chat.exe` 后重新执行 `start_game.ps1 -Zones 1`，`chat -migrate` 与 `chat` 启动均无告警通过。
  - 未跑 `go/shared/authoritysql` 与 `go/chat` 全量测试。
- **请 Claude Code 重点审核点**：
  1. 白名单把天数 `30` 写死在 `statement.go`，与 `chat/internal/constants.OriginalRetentionDays` 存在隐式耦合（改天数时 `chat -migrate` 会再被拦）；请决定保持字面量严格白名单（加跨包契约测试）还是改用受限正则。
- **审核答复（Claude Code）**：保持字面量白名单，已加跨包契约测试 `TestSchemaAcceptsChatRetentionAttributes`。白名单是安全边界，换成正则会放宽它（§8.5）。

---

### 问题 B3：`GetRankedProfile` 在写者围栏连接上开 `ReadOnly: true` 事务报 MySQL Error 1792

- **原始报错**（`run/logs/go_services/match.stderr.log`，`08:30:51.235`）：
  ```text
  {"@timestamp":"2026-12-10T08:30:51.235-05:00","caller":"logic/rankedlogic.go:56","content":"[ranked] GetRankedProfile failed player=8545318271738224235: Error 1792 (25006): Cannot execute statement in a READ ONLY transaction.","level":"error"}
  ```
- **根因**：`go/match/internal/authority/ranked.go:770` 调用 `s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})`。但 `s.DB` 是经 `authoritysql` 封装的写者连接池，本机 MySQL 档位使用 `LOCK_TOUCH`，`guardedConn.beginLocked`（`go/shared/authoritysql/driver.go:279`）在 `START TRANSACTION READ ONLY` 之后立刻执行 `attempt.enter(ctx, c.raw)`（写 `writer_slot`），MySQL 立即拒绝并报 Error 1792。
- **Gemini 当时的改动**（**审核后已换掉，不是现在的代码**；现在 `LoadRankedProfile` 不开事务，全部查询直接走连接池，见 §8.5）：
  - `go/match/internal/authority/ranked.go:770`：将 `s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})` 改为 `s.DB.BeginTx(ctx, nil)`。
- **验证状态**：重编 `match.exe` 并重启后，实测 `08:47:44.360` 角色 `8545318271738224235` 调用 `/match.MatchService/GetRankedProfile` 返回成功（`22.3ms`），`match.stderr.log` 无报错；未跑 `go/match` 单元测试。
- **请 Claude Code 重点审核点**：
  1. **架构归属决策**：`LoadRankedProfile` 是纯读路径，改成普通写者事务虽然能过 `LOCK_TOUCH`，但每次打开论剑面板都会 touch 一次 `writer_slot` 写锁。请裁决：保留当前修法、改为独立只读连接池，还是在 `authoritysql/driver.go` 中区分 `opts.ReadOnly`（并全仓扫描其余 Go 服务是否存在对写者池传 `ReadOnly: true` 的同类坑）。
- **审核答复（Claude Code）**：三种都不采纳，改成不开事务的纯读（§8.5）。全仓扫过，非测试代码里没有别的只读事务；扫描已固化成测试 `TestNoReadOnlyTransactionInServiceSources`。

---

## 3. 工作区未提交改动总清单（截至 2026-12-10 09:08）

### 手工修改的代码与测试文件（9 个，均待 Claude Code 审计）

> 这是 Gemini 交审时的清单。审核后的完整改动清单见 §8.8。

1. `go/match/internal/logic/global_match.go`（问题 A2）
2. `go/match/internal/authority/ranked.go`（问题 B3）
3. `go/match/internal/ranked/catalog.go`（问题 B1）
4. `go/match/internal/tournament/catalog.go`（问题 B1）
5. `go/match/internal/authority/tactical_puzzle.go`（问题 B1）
6. `go/match/internal/authority/tournament.go`（问题 B1）
7. `go/match/internal/authority/role_fence_purge_native_test.go`（问题 B1）
8. `go/shared/authoritysql/statement.go`（问题 B2）
9. `go/shared/authoritysql/statement_test.go`（问题 B2）

### 重新生成的协议产物（38 个，执行 `proto-gen-run -ConfigPath proto_gen.no-unity.yaml` 产出）
- `cpp/generated/persist_schema/persist_schema_gen.h`、`proto/persist_schema_gen.txt`
- `cpp/generated/proto/{battle/battle_data,common/database/bag_quest_mail_data,match/match_authority,match/match_service,trade/commerce}.pb.{h,cc}`
- `go/proto/{battle/battle_data,common/component/asset_op_ledger_comp,common/component/player_pet_comp,common/database/bag_quest_mail_data,common/database/mysql_database_table,match/match_authority,match/match_service,trade/commerce}.pb.go`
- `generated/proto/_unified/**` 与 `generated/robot/proto/**` 同步副本

### 本次新增/更新文档
- `docs/ops/incident-battle-create-crash-and-unknown-recovery-hang-2026-12-10.md`（本文）
- `docs/README.md`（经 `python tools/scripts/gen_docs_index.py` 刷新文档索引）
- 注：工作区另见 `docs/PROGRESS.md` 有既有的未提交改动，本次未触碰 `docs/PROGRESS.md`。

---

## 4. 关联环境观察（仅记录，未改代码）

1. **全核编译引发整机/宿主异常重启与缓存损坏**：本机 C++ 已有串行 `/m:1` 约定，但 `go_services.ps1` 的 `go build` 未限核，连续全核构建触发多次宿主重启并导致 `%LOCALAPPDATA%\go-build` 索引损坏（`corrupt index` / `bufio: buffer full`）与 `build/cpp/nodes/gate.pdb` 损坏（`LNK1285`）。本次编译临时使用 `GOMAXPROCS=2`、`GOFLAGS=-p=2` 与独立 `GOCACHE` 规避；后续本机普通终端跑 `go build` 前建议先执行 `go clean -cache`。
   - **处置（Claude Code）**：这一条当时只记了没有改，现在改了。`go_services.ps1` 的 `build` 入口默认限成两路（`GOMAXPROCS=2`、`GOFLAGS=-p=2`），构建完还原环境变量，不影响随后起的服务；调用方自己设了 `GOMAXPROCS` 或 `GOFLAGS` 里的 `-p` 就不动。`build_and_start_game.ps1`、`dev_tools.ps1 -Command go-svc-build`、压测脚本都走这个入口。直接敲 `go build` / `go test` / `go vet` 不经过它，仍要自己带低核参数。
2. **工具进程组回收**：通过短生命周期命令运行 `start_game.ps1` 退出时，Windows Job Object 会回收子进程；需要持续运行或独立在资源管理器双击 `start-server.cmd`。
3. **本机无 OTLP Collector**：`127.0.0.1:4317/4318` 未启动（未跑 `dev.bat obs`），Go/C++ 日志持续产生周期性 OTLP 拒连噪音，不影响业务。
4. **旧角色残留宠物表 ID 告警**：`scene.log` 仍有 `pet_table_id=1` 警告，与 12-09 事故复盘 `incident-local-restart-enter-scene-reentry-barrier-2026-12-09.md` §7.7 为同一历史角色数据，清档后消失。

---

## 5. 待验证清单（Claude Code 审核定案后交验证执行）

> 本节是交审时的清单，已由 §8.10 的命令清单取代，验证以 §8.10 为准。

1. 审核 A2 / B1 / B2 / B3 四项代码改动与设计一致性，裁决是否保留、调整或改走更优方案。
2. 补齐 `global_match.go` 恢复循环触发 `suspectBattleInstanceLoss` 的单元测试，并跑通：
   - `cd go/match && go test ./...`（含 `GOMAXPROCS=2`）
   - `cd go/shared && go test ./authoritysql/...`
   - `cd go/chat && go test ./...`
3. 核查 `lib/scene`、`nodes/scene`、`nodes/gate`、`lib/modules`、`lib/grpc_client` 中早于 `2026-12-10 06:56:30` 的旧 `.obj` 是否存在 `battle_data.pb.h` 等头文件 ABI 错位风险，必要时清理后重编 `gate.exe` / `scene.exe` 并跑 `turn_battle_engine_test` 等 C++ 单测。
4. 实机端到端冒烟：登录 → 论剑资料 → PvE 进战打完结算 → 模拟战斗中杀 `battle.exe` 重启后确认自动提前作废不再卡死「连接战斗中」 → 聊天收发。
5. 核对 `mmorpg-client` 是否同步了 `match_service.proto` / `commerce.proto` 最新变更，及 Java / Python 对应版本状态。

---

## 6. 关联进场复核项（2026-12-10 晚追加，未改代码，一并交 Claude Code 审阅）

### 6.1 12-09「重启后进场景要登多次」（GO-3 再入屏障起点）验证结果

- **代码归属说明**：该修复（[incident-local-restart-enter-scene-reentry-barrier-2026-12-09.md](incident-local-restart-enter-scene-reentry-barrier-2026-12-09.md)）由 **Claude Code 于 2026-12-09 落码并已合入提交 `17b25fe83`**，Gemini 本轮**未改动 `go/scene_manager` 代码**，仅在今天 `07:35:56` 编译产出 `bin/go_services/scene_manager.exe` 并按 §6 补跑验真。
- **实机日志已实锤生效（3/3 次一次放行）**：
  - `2026-12-10 08:30:49.172`（`run/logs/go_services/archive/20261210-084545-536/scene_manager.stdout.log:46`）、`08:47:42.544`（`archive/20261210-090644-158/scene_manager.stdout.log:44`）、`09:09:37.997`（`archive/20261210-091823-480/scene_manager.stdout.log:47`）三次整服重启后进场景，均命中新分支打出：
    `[OwnerReplaced] holder instance is gone from etcd; node 1 has been registered by instance ... since ... in this replica's mirror, so the holder was gone before then and the reentry barrier 20s has elapsed`
  - 当日全量 `login.stderr.log` **0 次再出现 `code=17` 再入屏障拒绝**。
- **但按 §6 跑单测编译打红（按 §6「只跑，红了保留首错原文交回」，未改代码）**：
  - 2026-12-10 20:31 在 `go/scene_manager` 执行 `gofmt -l ./internal/logic`、`go vet ./internal/logic/...`、`go test ./internal/logic/ -run 'OwnerReplaced|ReplacedOwner|RegistryMirror|ApplyNodeSnapshot' -count=1 -v`（`GOMAXPROCS=2`）：
    ```text
    # gofmt -l ./internal/logic:
    internal\logic\dead_holder_release.go
    internal\logic\owner_authority_bridge_test.go
    internal\logic\owner_read_interleave_test.go

    # go vet ./internal/logic/...:
    vet.exe: internal\logic\holder_lease_test.go:264:40: cannot use "44444444-4444-4444-8444-444444444444" (untyped string constant) as map[string]string value in argument to stubDeadHolderRegistryForTest

    # go test ./internal/logic/ ...:
    internal\logic\holder_lease_test.go:264:40: cannot use "44444444-4444-4444-8444-444444444444" (untyped string constant) as map[string]string value in argument to stubDeadHolderRegistryForTest
    internal\logic\holder_lease_test.go:290:40: cannot use "44444444-4444-4444-8444-444444444444" (untyped string constant) as map[string]string value in argument to stubDeadHolderRegistryForTest
    FAIL	scene_manager/internal/logic [build failed]
    ```
  - **直接定位**：`17b25fe83` 将 `dead_holder_release_test.go:43` 的 `stubDeadHolderRegistryForTest` 签名改为 `(t *testing.T, err error, registered map[string]string)`，同步改了 `dead_holder_release_test.go` 内全部调用，但**漏改了 `holder_lease_test.go:264` 与 `:290` 两处旧调用**；另上述 3 个文件未 `gofmt`。请 Claude Code 一并修复后重跑 §6 全量 `go test ./internal/... -count=1`。
  - **处置（Claude Code）**：两处调用已改，三个文件已 `gofmt`；未运行，重跑命令见 §8.10 第 4 条。这一处 CI 当天 03:17 就报了红，见 §8.7。
- **2026-12-11 追加（Claude Code）**：上面「实机日志已实锤生效」对应的是 `17b25fe83` 的代码。12-10 晚重审时给这条放行路径补了一道 etcd 证实（凭「现任实例在册起点」放行之前，核对镜像里那条注册没换过），补丁未提交、未编译、未冒烟，上面三次实机日志不覆盖它。原因、做法与重验命令见 [12-09 事故报告](incident-local-restart-enter-scene-reentry-barrier-2026-12-09.md) §5.7、§6.3；重验与 §8.10 第 4 条是同一组命令，另加一次带在线角色强杀 scene 后的整服重启冒烟。

### 6.2 2026-12-10 `08:30:48` 抓到的 1 秒偶发进场 `3023`（`player_locator` 旧会话清理窗口，未改代码）

- **原始证据**：
  - `run/logs/go_services/archive/20261210-084545-536/player_locator.stdout.log:31-40`：
    - `08:30:18.276`：`GateSweeper: orphaned ONLINE session -> DISCONNECTING player=8545318271738224235 session=131075 dead_gate_instance=4a645330-...`（30 秒 TTL 到 `08:30:48.276`）。
    - `08:30:48.131`–`08:30:49.242`：`LeaseMonitor` 对该到期会话执行 `SceneManager.LeaveScene` 收尾清理（约 1.1 秒）。（2026-12-13 补：这 1.1 秒里有 1 秒不是 `LeaveScene`，是 player_locator 先给网关写 Kafka 命令时白等的批超时；已修，见 [incident-local-restart-enter-scene-reentry-barrier-2026-12-09.md](incident-local-restart-enter-scene-reentry-barrier-2026-12-09.md) §7.11。）
    - `08:30:48.772`：玩家恰巧卡在这 1 秒清理窗口内首次 `EnterGame`，`player_locator SetSession` 拒单。
  - `run/logs/go_services/archive/20261210-084545-536/login.stderr.log:11`：
    ```text
    {"@timestamp":"2026-12-10T08:30:48.773-05:00","caller":"clientplayerlogin/entergamelogic.go:337","content":"EnterGame apply session failed [PlayerId=8545318271738224235]: player_locator SetSession: rpc error: code = Unknown desc = previous session cleanup is still pending for player 8545318271738224235","level":"error"}
    ```
  - `08:30:48.810`：`login` 推 `tip=3023`；`08:30:49.865`（1 秒后）第二次 `EnterGame` 立即成功进场。后续 `08:47`、`09:09` 两次重启也均为一次直接进场景。
- **请 Claude Code 评估**：该 1 秒清理中拒单属于按设计防竞态的可重试窗口，还是需要在 `login` 侧对 `previous session cleanup is still pending` 做短退避重试以免偶发弹 `3023`。
- **处置（Claude Code）**：要改，已改。不按错误文案匹配，改成 player_locator 回独立的状态码、login 限时等待后重做，见 §8.6。

---

## 7. 负责人原话记录与「纯 AI 开发」自动化测试补强方向（2026-12-10 20:57 追加）

### 7.1 负责人原话记录

> 「这些问题怎么加多点测试用例测这种，这种只有冒烟测试才会知道问题，但是我是纯ai开发，压力和冒烟以及正常的测试用例不够，那到线上就会出现问题」
> —— 项目负责人，2026-12-10

### 7.2 为什么这两天的 6 类问题靠现有单测没拦住（对症拆解）

回顾 12-09 至 12-10 集中暴露的全部问题（A1、A2、B1、B2、B3、12-09 GO-3、`holder_lease_test.go` 打红、08:30 `player_locator` 竞态），**仓里其实已有 `robot` 冒烟/压测/故障注入骨架**（`robot/*_smoke_scenario.go`、`robot/ownership_fault_fullstack_test.go`、`tools/scripts/currency_crash_window.ps1`、`tools/scripts/stress_round19.ps1`），漏进实机的真正原因是 **4 个断层**：

| 暴露问题 | 为什么单测没拦住 | 应该补在哪一层（自动判红绿） |
|---|---|---|
| **B1**（`go/match` 残留已删字段）、**`holder_lease_test.go`** 编译打红 | AI 改完未跑编译/单测就合入主干。**审核更正**：门禁不缺，CI 的「Go 全模块门禁」当天就报了 `holder_lease_test.go` 这一处，但 `main` 的 CI 已经连续红了两周没人看（§8.7） | **先把主分支 CI 修绿并定下谁来读结果**，其次才是提交前门禁 |
| **A1**（`battle.exe` 旧 `.obj` ABI 错位崩溃） | 改 `.proto` 未强制清旧 `.obj`、且未跑一次实机/机器人 `CreateBattle` | **第 1 层（构建防旧 `.obj`）+ 第 3 层（全功能机器人冒烟）** |
| **B2**（`chat -migrate` DDL 被 `authoritysql` 拒） | 建表 SQL 未做跨服务白名单契约测试 | **第 2 层 · 真实底座契约测试** |
| **B3**（`GetRankedProfile` 遇 `LOCK_TOUCH` 报 MySQL 1792） | 单测全用内存 fake DB，从未穿过真实 `authoritysql` + 真 MySQL | **第 2 层 · 真库 + 写者围栏全接口读/写遍历测试** |
| **A2**（`UNKNOWN` 战局卡死 32 分钟）、**12-09 GO-3**（重启进场 8 次 3023）、**08:30 清理竞态** | 只测正常路径/进房后崩，缺「中间态强杀 + 换 UUID 重启」矩阵与混沌冒烟 | **第 3 层 · 状态机故障矩阵单测 + 机器人强杀混沌冒烟** |
| 线上并发/长期运行隐患 | 压测脚本（`stress_round19.ps1` 等）未与随机杀节点、自动 SLA/零崩溃断言接成固定门禁 | **第 4 层 · 带故障注入的压力 + 浸泡回归门禁** |

### 7.3 面向纯 AI 开发的 4 层自动化测试补强方案（请 Claude Code 审核并排期落地）

1. **第 1 层：提交前强制“零漂移 + 全测试包可编译”门禁（秒级~分钟级）**
   - **协议一致性检查**：凡改 `proto/**`，CI/本地门禁自动跑 `proto-gen-run` 并检查 `git diff --exit-code`。
   - **全量 Go 测试编译校验**：所有 Go 模块跑 `go test -run=^$ ./...`（只编不跑，几秒就能把 B1 和 `holder_lease_test.go` 这类编译打红 100% 挡在合入前）。
   - **C++ proto 变更旧 `.obj` 护栏**：在 `build_and_start_game.ps1` / 构建脚本中校验 `cpp/generated/proto/*.pb.h` mtime，若存在比生成头文件更老的 `.obj`（或上次异常中断），自动报错或清该模块中间目录重编，彻底堵死 A1。

2. **第 2 层：真库 + 真实中间件契约测试（专杀 mock 测不出的 B2 / B3）**
   - **全服务 Schema DDL 统一过 `authoritysql` 校验单测**：遍历仓内所有服务的 `-migrate` 建表 SQL，直接喂给 `authoritysql.OpenForMigration` / 语句白名单校验（纯 Go 单测 1 秒跑完，以后任何服务新增 TiDB 注释或 DDL 变更立现原形）。
     - **审核结果**：不照做。全仓扫会误报（`ownerauthority.DDLTiDB` 里的 `AUTO_RANDOM` 注释不在白名单里，但它不经围栏通道执行）；可靠的挡法是真库跑一遍各服务的 `-migrate`（§8.7）。
   - **真 Docker MySQL（开启 `LOCK_TOUCH` 围栏）+ Redis 接口全扫**：用 `tools/scripts/sql_fixture_env.ps1` 拉真实本地库，对 `match`/`chat`/`guild`/`trade`/`friend`/`mail`/`rank`/`login`/`scene_manager` 的核心只读与写 RPC 各打一遍真实请求，确保不再出现「单测全绿、一连真 MySQL 就报 Error 1792 / 缺默认列 1364」。

3. **第 3 层：把「必须手动进客户端点」变成「`robot` 无人值守全功能 + 混沌强杀冒烟」**
   - **全功能一键机器人冒烟（每次大改必跑，~30–60 秒）**：串联仓里已有的 `robot/*_smoke_scenario.go`（`battle_smoke`、`chat_smoke`、`guild_smoke`、`trade_smoke`、`friend_smoke`、`mail_smoke`、`rank_smoke`、`pet_smoke`、`equip_smoke`、`travel_smoke`），并补齐 **论剑档案 `GetRankedProfile` / 锦标赛 / 残局 / 真实 PvE 进战打完结算**；断言 **全链路 0 错误、0 进程退出、0 stderr 致命断言**。
   - **状态机故障矩阵单测 + 3 个强杀混沌冒烟场景**（参考现成的 `robot/ownership_fault_fullstack_test.go` 与 `tools/scripts/currency_crash_window.ps1`）：
     1. **强杀 `scene` + `scene_manager` 重启秒进**：robot 在线 → `Stop-Process -Force` 杀 `scene`/`scene_manager` → 重启等 20s → robot 登录断言 **第 1 次进场成功、0 次 3023**（固化 12-09 GO-3）。
     2. **进战建房期强杀 `battle` 换 UUID 自愈**：robot 发起进战 → 在 `CreateBattle` 建房前/中/后注入故障或强杀 `battle.exe` 并重启换新 UUID → 断言 `match` 在提前作废窗口内（如 `< 30s`）解除旧局并允许重新开局，绝不卡死到 32 分钟（固化 A2）。
     3. **会话清理边界并发重登**：`GateSweeper` 刚把孤儿会话转 `DISCONNECTING` 且 `LeaseMonitor` 清理中的边界窗口内发起重登，断言明确结果（按设计决定是服务端短退避一次成功，还是可预期重试且不丢状态）。

4. **第 4 层：上线前必跑「带故障注入的压力 + 浸泡（Soak）」门禁**
   - 复用 `robot/etc/robot.stress-*.yaml`、`robot/etc/robot.match-stress-100.yaml`、`tools/scripts/stress_round19.ps1`、`tools/scripts/stress_summarize.ps1` 与 `docs/ops/cross-zone-failure-test-runbook.md`：
     - **混合压测 + 随机杀节点**：100–500 机器人持续执行「进场景 → 移动/切图 → 进战/结算 → 聊天/交易/论剑查询 → 断线重连」，同时每 2–3 分钟随机强杀 1 个 `battle` / `scene` / `match` / `gate` 实例并拉起；
     - **硬性自动判红线**：任一 C++ 节点出现 `Check failed` / Crash dump、任一 Go 服务出现 `panic` / MySQL `1792`/`1364`/`1213`、任一机器人被永久锁死超过 SLA（如 60 秒进不去场景或退不出战局）、或内存/goroutine 连续增长超阈值，整轮直接判 `FAIL`。

> **交 Claude Code 一并审阅**：请结合本仓现有 `robot` 场景清单、CI/本地算力约束（本机低核 `GOMAXPROCS=2`）与开发节奏，裁决哪些项直接纳入日常「提交前必跑（Tier 0/1）」，哪些项做成「大改动/发版前一键全跑脚本（Tier 2 混沌+压测）」，避免纯 AI 开发因冒烟和压测覆盖不足把同类问题带到线上。
>
> **审核结果（Claude Code）**：逐条定案、分档和后续三路工作见 [smoke-only-defect-gates.md](../design/smoke-only-defect-gates.md)，要点在 §8.7。

---

## 8. Claude Code 审核结论与处置（2026-12-10 晚追加）

> 状态：本节列出的代码与测试改动 **未编译、未运行，待 Gemini 验证**。本窗口只跑了 `gofmt`（格式化）、Python 只读守卫和 `gh` 只读查询，没有跑任何构建或测试。未提交、未推送。
> 范围：只审了 §2、§6 列出的改动与同批生成物。当晚别的窗口也在改同一个工作区（`go/match/internal/authority` 的多处、`go/shared/authoritysql` 的 `catalog.go` / `writer.go`、`cpp/libs/services/scene/player/system` 等），那些不在本次审核范围内。

### 8.1 逐项结论

| 项 | 结论 | 处置 |
|---|---|---|
| A1 旧 `.obj` | 根因判断成立。§5 第 3 条担心的「早于 06:56:30 的旧 `.obj`」逐个核过，见 8.2 | 新增旧目标文件守卫，启动脚本构建前自动清掉判旧的 |
| A2 提前作废漏触发 | 恢复循环查询分支补记可疑是对的；拨号失败分支那一处撤掉；另补一处触发并修了一个启动顺序的问题，见 8.3 | 已改，补了两条接线测试 |
| B1 引用已删字段 | 修法成立；旧库多出来的 `season_name` 列不碍事，见 8.4 | 顺手删掉两处只为那个字段存在的返回值 |
| B2 白名单 | 保持字面量严格白名单，加跨包契约测试，不改正则 | 已补测试 |
| B3 只读事务 | 不保留 `BeginTx(ctx, nil)`，改成不开事务的纯读，见 8.5 | 已改，补了全仓源码扫描 |
| §6.1 测试编不过 | 两处调用漏改，三个文件没格式化 | 已修 |
| §6.2 清理窗口弹 3023 | 不是可以接受的重试窗口，应当在服务端消化，见 8.6 | 已改，补了七条用例 |
| §7 测试补强方案 | 大部分采纳，一处不照做，并有一个更要紧的发现，见 8.7 | 落成 [smoke-only-defect-gates.md](../design/smoke-only-defect-gates.md) |

### 8.2 A1：旧 `.obj` 的残余风险已经有确切答案

新增 `tools/scripts/tests/test_cpp_obj_freshness.py`：读 MSBuild 的 `CL*.write.1.tlog` 找到每个 `.obj` 的源文件，自己从源码逐层找 `#include`，`.obj` 比源文件或任一仓内头文件旧就判红。它不读 MSBuild 的依赖记录，因为要防的正是那份记录缺了一块。

在当前构建目录上实跑的结果（2026-12-10 晚）：

- 登记在册的 `.obj` 868 个，其中早于 06:56:30 的 702 个。
- `lib` 与 `nodes`（gate / scene / battle 三个节点用到的全部）里，**没有一个 `.obj` 比它包含的重生成协议头旧**。所以不需要为了协议头把 scene / gate 整体清掉重编。
- 当前判旧 80 个，分两类：
  - 46 个在 `lib/scene`（35）、`nodes/scene`（9）、`lib/modules`（2），比 `player_lifecycle.h`、`player_lifecycle.cpp`、`player_store_client.cpp` 旧。这三个文件是当晚 20:28~20:37 别的窗口改的，属于正常的「该构建了」。
  - 34 个在四个测试工程：`turn_battle_engine_test`（18）、`rpc_controller_test`（10）、`bag_test`（3）、`skill_test`（3）。其中 31 个比生成的头文件旧（`battle_data.pb.h`、`match_service.pb.h`、`player_comp.pb.h`、`persist_schema_gen.h`），另 3 个是当晚改动的手写文件。**跑 C++ 单测之前这四个工程必须重编**，否则测试进程里是同样的错位。
  - 上面「`lib` 与 `nodes` 里没有」这一条单独核过：只看 `cpp/generated` 下的文件，`lib` 680 个、`nodes` 70 个 `.obj` 里比它们旧的是 0 个（没有被当晚的手写改动遮住）。
- 守卫能抓到事故那一个：从 `equipment_battle_effects.cpp` 经 `turn_battle_engine.h` 到 `battle_data.pb.h` 的包含链它找得到。

`build_and_start_game.ps1` 在构建之前调用它的 `--delete-stale`（只管 `lib` 与 `nodes`），把判旧的 `.obj` 删掉，删过就强制构建一次。MSBuild 见产物缺失必然重编，所以即便多报，代价也只是多编几个文件。

为什么 MSBuild 当时没有重编那个文件：§0 写的是编译途中宿主机多次重启，弄丢了 MSBuild 的依赖记录。这个解释说得通（本机另有四个工程至今留着构建被打断后没合并的跟踪文件 `CL.<进程号>.write.1.tlog`），但事发的两个工程已经删掉重编，事后核实不了，只能算推断。守卫不依赖这个答案。

### 8.3 A2：改了哪些，为什么

1. **撤掉拨号失败分支的记可疑**（Gemini 加的）。`discovery.DialEndpoint` 底下是 `grpc.NewClient`，不建连，只在地址写坏时出错；地址写坏的局取证循环同样拨不出去，永远拿不到证据，只会在可疑表里空转到截止。原实例不可达表现为查询失败，查询分支已经覆盖。
2. **查询分支的记可疑挪到本轮 `Unknown` 之后**：先把这一轮对成局行的写做完，再让取证循环看到它。
3. **补一处触发**：`runFormationGather` 的建房请求没成时当场记可疑。不补的话第一次怀疑要等工作租约到期后的恢复，最长多等 120 秒。
4. **启动顺序**：可疑表在取证循环跑过第一轮之前不收。恢复循环 500 毫秒一拍，取证循环 1 秒一拍，匹配服重启后恢复第一拍记下的可疑局会被丢掉，要等下一次工作租约到期才再记。改成 `StartBattleInstanceLossWatcher` 先同步跑一轮再起循环，`main` 里排到 `StartMatcherLoop` 之前。这一条是审核时发现的，Gemini 的修法单独上线的话，「匹配服也重启了」的情形会多等 120 秒。
5. **否决**：在排队状态轮询（`GetQueueStatus`）时触发。客户端每 3 秒轮询一次，是最热的读路径，等于按玩家数放大的全量巡检。

预期效果：建房途中战斗服崩溃，战斗服重启后约 30~40 秒作废，不再冻到权威截止。仍然慢的情形：战斗服不重启且 Pod 还在，要等注册租约过期，约 3.5 分钟。细节见 [battle-instance-loss-early-abort.md](../design/battle-instance-loss-early-abort.md) 4.1 与第 7 节。

### 8.4 B1 与生成物

- 旧库里多出来的 `season_name` 列不影响：列是可空的 `MEDIUMTEXT`，迁移工具对多出来的列只告警，读写语句都写明了列名。
- `puzzle.DeriveHonor` 与 `tournament.ClassifyHighlightTag` 各有一个中文标签返回值，只为已删的协议字段存在，一并删掉，调用方和测试同步改了。
- 生成物：`_unified` 与 `robot` 的协议副本只差 `go_package`；`proto/persist_schema_gen.txt` 的两份副本比主文件落后一轮，再跑一次 `proto-gen-run` 就齐了；`robot/vendor/proto` 没更新，要在 `robot` 下跑 `go mod vendor`；`mmorpg-client` 的同步没有做，也没有查。

### 8.5 B2、B3

- **B2**：保持字面量白名单。白名单是安全边界，换成正则会放宽它；天数两边各写一份的隐患由 `TestSchemaAcceptsChatRetentionAttributes` 挡住（读 chat 的源码拼出真实属性，过一遍白名单，改了天数没同步就红）。启动脚本此前在 chat 建表失败时只打一行警告，收尾仍是绿色的 `Server started`；现在收尾用红字列出被跳过的服务。这个问题此前是否早就存在、存在了多久，没有查证。
- **B3**：`LoadRankedProfile` 改成不开事务的纯读（全部查询直接走连接池，围栏对不带事务的读有单独的准入）。否决的三种：
  - 保留 `BeginTx(ctx, nil)`：每开一次论剑面板写一次 `writer_slot`，纯读变成写；
  - 单独的只读连接池：多一套连接与账号，只为一个面板；
  - 在驱动里区分 `ReadOnly`：等于在围栏里开一条不过围栏的路。
- 全仓扫过，非测试代码里没有别的只读事务。`readonly_tx_guard_test.go` 把这条扫描固化成测试。
- **2026-12-11 补**：围栏驱动现在在写者池上直接拒绝只读事务（`go/shared/authoritysql/driver.go` 的 `ErrReadOnlyTxOnWriterPool`），在 `BEGIN` 之前返回，一条语句都不发。它和上面否决的「在驱动里区分 `ReadOnly`」方向相反：不是给只读事务开一条路，而是明确告诉调用方这种池开不了只读事务。`database/sql/driver` 对 `ConnBeginTx` 的约定就是「支持不了只读事务要返回错误」，之前交给数据库去报 1792 才是偏离约定。源码扫描只认字面写法，这一道在运行时兜底，不连库的单测就能撞到（`readonly_tx_refusal_test.go`）。上一轮没做的理由（别的窗口在改同一个包）不成立：`driver.go` 当时没有未提交的改动。
- **2026-12-11 补（这条读本身的用例）**：`LoadRankedProfile` 此前没有任何测试。`go/match/internal/authority/ranked_test.go` 末尾加了 `TestRankedTiDBLoadProfileOnFencedWriterPool`：在夹具给的带写者围栏的池上（与线上同一种）调两次，不带、带往季历史各一次。它和同文件别的真库用例一样，没设 `MATCH_IT_TIDB` 时跳过；CI 里没有工作流提供这个变量，所以由 Gemini 在本机跑（8.10 第 11 条）。夹具只接受真实 TiDB（`SELECT_ONLY` 档），B3 是在 MySQL 的 `LOCK_TOUCH` 档上报的 1792，原样写法在 TiDB 上会不会报错没有核对；这条用例挡得住它，靠的是上面驱动层的拒绝，与后端无关。起服后的整条链路由冒烟门禁新加的场景覆盖（[smoke-only-defect-gates.md](../design/smoke-only-defect-gates.md) 第 7 节 B 的 R2）。

### 8.6 §6.2：清理窗口

结论是要改。3023 在客户端不是无感重试：有选角界面时退回选角要玩家再点一次，重定向、短重连或无界面时直接拆连接回选服，和 12-09 负责人反馈的「要登多次」是同一个体感。

做法：player_locator 把「上一条会话的清理还没做完」回成 `FAILED_PRECONDITION`（之前是裸错误，到 login 成了 `Unknown`，与故障分不开）；login 认这个码，等 200ms、400ms、800ms、1.6s、2s（合计 5 秒）逐次重做进场提交，同时在等的进场链不超过 64 条。5 秒还没好说明清理本身卡住了，照旧推 3023。完整的方案、安全论证和否决的六种做法见 [location-release-binding.md](../design/location-release-binding.md) §19。短重连在租约末尾的窗口 12-10 登记为没有改，12-11 已处理：player_locator 把「记录已不是调用方读到的那条断线会话」的三种回绝改回 `ABORTED`，login 重读重判，过时重连链的回绝仍不重做，见同文 §19.5。

### 8.7 §7 的审核，以及一个更要紧的发现

四层方案的逐条定案、分档和后续三路工作见 [smoke-only-defect-gates.md](../design/smoke-only-defect-gates.md)。两点要在这里说：

1. **§7.2 第一行的归因不准确。** 写的是「AI 改完未跑编译/单测就合入主干」，所以要加一道提交前门禁。实际情况是门禁早就有：CI 的「Go 全模块门禁」对每个模块跑构建、vet 和测试，§6.1 的 `holder_lease_test.go:264:40` 在 12-10 03:17 那次运行里就红了，比 Gemini 手工撞到早 17 个小时。问题是没人看：`main` 上「Go 全模块门禁」「C++ 构建门禁」「Login Path Tests」「导表器单元测试」最近 60 次运行没有一次成功，最早的一次在 11-20 到 11-27 之间；当前提交上 Go 红了 11 个模块。
2. **「全服务建表语句统一过白名单」不照做。** 全仓扫会误报（`ownerauthority.DDLTiDB` 里的 `AUTO_RANDOM` 注释不在白名单里，但它不经围栏通道执行）。可靠的挡法是真库跑一遍各服务的 `-migrate`。

### 8.8 本次改动的文件

- **A2**：`go/match/internal/logic/global_match.go`、`gather.go`、`global_instance_loss.go`，`go/match/match_service.go`，`internal/svc/servicecontext.go`（注释），`deadline_evidence_wiring_test.go`，新增 `internal/logic/instance_loss_suspect_wiring_test.go`。
- **B1**：`go/match/internal/puzzle/spec.go`、`spec_test.go`，`internal/tournament/rules.go`、`rules_test.go`，`internal/authority/tactical_puzzle.go`、`tournament.go`。
- **B2**：`go/shared/authoritysql/statement_test.go`，`statement.go`（只改注释）；`tools/scripts/start_game.ps1`。
- **B3**：`go/match/internal/authority/ranked.go`；新增 `go/shared/authoritysql/readonly_tx_guard_test.go`。12-11：`go/shared/authoritysql/driver.go`，新增 `readonly_tx_refusal_test.go`；`go/match/internal/authority/ranked_test.go`（末尾加一条真库用例）。
- **§6.1**：`go/scene_manager/internal/logic/holder_lease_test.go`。
- **§6.2**：`go/player_locator/internal/logic/session_cas.go`、`setsessionlogic.go`、`set_session_changed_test.go`；`go/login/internal/logic/pkg/sessionmanager/session_manager.go`、`session_manager_set_session_test.go`；`go/login/internal/logic/clientplayerlogin/entergamelogic.go`，新增 `entergame_session_cleanup_pending_test.go`。
- **短重连窗口（12-11）**：`go/player_locator/internal/logic/reconnectlogic.go`、`setsessionlogic.go`（注释）、`logic_test.go`、`session_reconciler_test.go`，新增 `reconnect_rejection_codes_test.go`；`go/login/internal/logic/pkg/sessionmanager/session_manager.go`，新增 `session_manager_reconnect_test.go`；`go/login/internal/logic/clientplayerlogin/entergamelogic.go`（注释）、`entergame_kick_test.go`（测试夹具），新增 `entergame_reconnect_changed_test.go`。
- **A1**：新增 `tools/scripts/tests/test_cpp_obj_freshness.py`；`tools/scripts/build_and_start_game.ps1`。
- **§4 第 1 条（全核构建打挂宿主机）**：`tools/scripts/go_services.ps1` 的 `build` 入口默认限核。
- **只做了格式化**（`gofmt -w`，内容不变）：`go/match` 的 `global_match.go`（工作区里是 CRLF，索引是 LF，统一回 LF）、`match_service.go`、`servicecontext.go`、`ranked.go`、`spec.go`；`go/scene_manager/internal/logic` 的 `dead_holder_release.go`、`owner_authority_bridge_test.go`、`owner_read_interleave_test.go`。
- **文档**：本节；新增 `docs/design/smoke-only-defect-gates.md`；`docs/design/location-release-binding.md`（§3.4、§6、新增 §19）、`gate-drain-session-migration.md`、`battle-instance-loss-early-abort.md`；`docs/PROGRESS.md`。

Java 版：以上都是服务端内部实现，客户端契约（帧格式、协议、提示码）没有变化；A2 的触发补全与 §6.2 的等待重做记入 Java 版待办；短重连回绝的分类与重做（12-11）同样记入。写者池拒绝只读事务是 Go 侧围栏驱动的改动，Java 版的连接池有没有同样的问题没有核对。

### 8.9 没有验证的，和仍然存在的

- 所有 Go 改动与新测试没有编译、没有运行。两个启动脚本只做了语法解析。
- 12-10 在这里登记的两项，12-11 做了：短重连在租约末尾的窗口（§19.5）；B3 加了驱动层的拒绝和不连库的单测，以及 `LoadRankedProfile` 的一条真库用例。它们同样没有编译、没有运行；真库用例 CI 不跑，只能由 Gemini 在本机跑（8.10 第 11 条）。
- A2 之后仍然慢的两种情形：战斗服不重启且 Pod 还在（约 3.5 分钟）；整机失联（等截止）。
- 主分支 CI 是红的（8.7），本次只修了其中 `go/scene_manager` 这一处。

### 8.10 交 Gemini 的命令清单

只跑，红了保留首错原文交回。Go 一律带低核参数：`GOMAXPROCS=2`、`GOFLAGS=-p=2`、独立 `GOCACHE`。

1. `go/match`：`gofmt -l .`（本批文件不得列出）；`go vet ./...`；`go build ./...`；`go test ./internal/logic/ . -count=1 -run "TestCreateOutcomeUnknownSuspectsBattleInstanceLoss|TestMainStartsBattleInstanceLossWatcherOnEveryTrack|TestMainBindsDeadlineAbortEvidenceBeforeLoopsAndRPC|TestInstanceLoss"`；`go test ./internal/puzzle/ ./internal/tournament/ ./internal/authority/ -count=1`；最后 `go test ./... -count=1`。
2. `go/shared`：`go test ./authoritysql/... -count=1`（含 `TestSchemaAcceptsChatRetentionAttributes`、`TestNoReadOnlyTransactionInServiceSources`，以及 12-11 加的 `TestWriterPoolRefusesReadOnlyTransactionBeforeAnyStatement`、`TestPoolWithoutWriterSlotStillOpensReadOnlyTransaction`）。
3. `go/chat`：`go test ./... -count=1`；再起服确认 `chat -migrate` 通过，启动收尾没有红字的 `Started WITHOUT`。
4. `go/scene_manager`：`gofmt -l ./internal/logic`（应为空）；`go vet ./internal/logic/...`；`go test ./internal/... -count=1`。
5. `go/player_locator`：`go vet ./...`；`go test ./internal/logic/ -count=1 -run "TestSetSession_|TestReconnect_|TestGateIndex_CleanupPendingDoesNotIndex"`；再 `go test ./... -count=1`。
6. `go/login`：`go vet ./...`；`go test ./internal/logic/pkg/sessionmanager/ ./internal/logic/clientplayerlogin/ -count=1 -run "TestSetSession_|TestReconnect_|TestEnterGame_"`；再 `go test ./... -count=1`。
7. 生成物：再跑一次 `proto-gen-run`；`robot` 下 `go mod vendor`；`mmorpg-client` 下 `tools/gen_proto.ps1`、`tools/gen_messageids.ps1`、`tools/client_compile_check.ps1`。这一条要先于编译。12-11 01:45 只读核对过（没有运行任何生成）：工作区里 `proto/guild/guild.proto`、`proto/scene/player_attribute.proto`、`proto/scene/player_bag.proto` 三个客户端可见协议有别的窗口 12-10 22:01 到 12-11 00:41 的未提交改动，客户端 `Assets/Scripts/Proto/Generated` 里缺其中 16 个字段（14、1、1 个）；服务端的 Go、C++ 生成物各抽查一个新字段，同样还没有。它们不是本次事故修复带来的（本次没有改任何 `.proto`）。
8. 启动脚本：`pwsh -File tools/scripts/tests/build_and_start_game.tests.ps1`、`pwsh -File tools/scripts/tests/start_game_command_contract.tests.ps1`；然后 `build_and_start_game.ps1` 实跑一次，确认「Removed N stale C++ object file(s)」之后构建通过。不设任何 Go 环境变量跑一次 `pwsh -File tools/scripts/dev_tools.ps1 -Command go-svc-build -GoServices login`，输出里应有 `[build] limited to 2 parallel jobs`，结束后 `$env:GOMAXPROCS` 仍为空。
9. C++：串行 `/m:1` 构建四个测试工程（`turn_battle_engine_test`、`rpc_controller_test`、`bag_test`、`skill_test`）后，跑 `python -X utf8 -B -m unittest discover -s tools/scripts/tests -p "test_cpp_obj_freshness.py" -v`，应为通过；仍有判旧的就按它的提示删掉再编一次。然后跑 C++ 单测。
10. 演练：
    - 建房途中杀 `battle.exe` 并重启，匹配服不重启：约 30~40 秒作废，匹配服日志有 `confirmed gone` 与 `aborted early`；再做一次同时重启匹配服。
    - 打开论剑资料：`match` 日志没有 Error 1792。
    - 整服重启后卡在孤儿会话 30 秒租约到期的那一秒进场：客户端不出现 3023；`login` 日志出现 `[enter-session] previous session cleanup is still pending, waiting before redoing the commit` 之后进场成功。
11. B3 真库用例（12-11 加）：自己起一个一次性 TiDB，不借别的会话的容器（起法照 [battle-script-review-retention-handoff-20261126.md](../handoff/battle-script-review-retention-handoff-20261126.md) 里「真 TiDB」那一条）。在同一个 PowerShell 进程里设环境变量再跑，要求 0 跳过、两条都过（`TestRankedTiDBFeaturedBuildUpsertAndReadback`、`TestRankedTiDBLoadProfileOnFencedWriterPool`）：
    ```powershell
    . tools/scripts/sql_fixture_env.ps1 -Backend tidb -Endpoint 127.0.0.1:<端口> -ReceiptDir <固定盘上的绝对路径>
    $env:MATCH_IT_TIDB = '127.0.0.1:<端口>'; $env:MATCH_IT_REQUIRE_TIDB = '1'
    cd go/match
    go test ./internal/authority/ -count=1 -v -run "TestRankedTiDB"
    ```
