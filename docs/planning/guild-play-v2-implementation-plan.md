# 帮会玩法 V2（全天无匹配帮战、三灵脉争夺与江湖追杀令）实施计划

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 在 `xuanming-server-mmo-cpp`（C++/Go 权威服）、`xuanming-server-mmo`（Java 独立服）与 `mmorpg-client`（Unity 非 UI 客户端绑定与纯 C# 状态层）三仓中，按两阶段零返工方式落地「全天无匹配帮战 + 三灵脉争夺 + 守旗阵踢馆 + 江湖追杀令 + 4 层丰厚帮会奖励 + 野外路上任意异帮直打」，并向异机 ChatGPT/Codex 交付冻结的协议与纯 C# 客户端接口供 UI 并行制作。

**Architecture:** 彻底摒弃匹配队列，复用既有 `MatchInternal` 直开管线（`PrepareBattle -> CreateBattle`）与 `battle:lock` 原子占用，由 `go/guild` 独占 `mmorpg_guild` 管理三座灵脉、守旗阵快照、连胜悬赏、仇敌与追杀令托管及 4 层奖励结算，经 Kafka `match-results` 幂等消费回流；`battle` 引擎新增 `ai_controlled` 守旗托管与第 12 回合「决胜煞气」；`scene` 接入 `EvaluateBattle` 660 首套池、资产通道白名单及阶段 2 野外安全/点人直打校验；Unity 客户端提供纯 C#（无 `UnityEngine` 依赖）的 `GuildWarClient` 与不可变视图模型供 UI 绑定。

**Tech Stack:** Protobuf3 / Go (`go-zero`, MySQL/TiDB `schemamigrate`, Redis, Kafka) / C++20 (`entt`, `muduo_grpc`, GoogleTest, MSBuild `/m:1`) / Java 21 (Spring Boot, Dubbo Triple, Maven, `ContractSync`) / C# (.NET / Unity WebGL2 & IL2CPP 兼容纯 C# 模型与 `IBattleTransport`)。

**Spec:** [guild-play-v2.md](guild-play-v2.md) · [guild-play-v2-ui-handoff.md](ui-handoff/guild-play-v2-ui-handoff.md)

---

## Global Constraints

- 严格遵守 `xuanming-server-mmo-cpp/AGENTS.md`、`xuanming-server-mmo/AGENTS.md`、`mmorpg-client/AGENTS.md`：中文协作与注释、英文结构化运行日志；绝不手改生成产物；绝不覆盖同工作区其他会话的未提交改动；未获授权不执行 `git commit` / `git push` / `git tag`。
- 逻辑库自治（`AGENTS.md §7`）：`go/guild` 只写 `mmorpg_guild`，`go/match` 只写 `mmorpg_match`，`scene` 独占玩家存档，跨服只走签名 RPC 与 Kafka 发件箱；**事务内绝不调 RPC**。
- `mmorpg_guild` 锁序严格单调追加（接 `tables.go` 位置 12 `guild_name_hold` 之后：位置 13 `guild_war_leyline` < 14 `guild_war_garrison` < 15 `guild_war_weekly_progress` < 16 `guild_war_bounty` < 17 `guild_war_battle`）；同步更新 `guildTestDropTables` 与 `economyFlowDropTables`。
- C++ 硬门禁：严禁类/结构体非静态裸指针成员（交付前跑 `python tools/scripts/tests/test_cpp_no_raw_pointer_member.py`）；严禁新增 C++ 线程；MSVC 串行 `/m:1`；`entt::entity` lambda 使用 `[entity = entity]` 初始化捕获。
- 配表与 Tip 红线：`Tip.xlsx` 单轴发号（`guild_error` 从 `14048` 顺延），严禁手写数字或私有 fault map；周宝箱与周期数据按 `(player_id, week_key)` 独立存储，**不塞入永久全局位图**（`AGENTS.md §13`）；商店硬货（重铸砂 `3403`、悟道残页 `3406`、帮战限定形象）全部仅自用绑定且禁复用旧 ID。
- 客户端双形态（微信/抖音小游戏 WebGL2 + iOS/Android IL2CPP）：`GuildWarClient` 严禁使用 `Thread`/`Task.Run`/`Task.Delay`/`Socket`/`Reflection.Emit`，全部回调受 `(connectionIdentity, playerId, generation)` 代次围栏保护，倒计时以服务端 `server_time_ms` + 单调时钟锚定。
- 指标红线：Prometheus label 严禁包含 `player_id`，只允许 `{zone_id, leyline_id, mode, outcome}` 等有限枚举。

## Review Focus

1. **混编小队 / 和平免战成员误拖入战**：野外或界面发起帮战时，若被点方小队含未入帮、低于等级门槛、已开和平免战或与发起方同帮成员，必须整单拒绝并返回 `kGuildWarTeamInvalid`，绝不将无关或和平玩家拖入战斗。（验证绑定至 Task 5 & Task 8；这条 2026-12-24 才真正有代码，哪些队友会拦、哪些不拦见「参战名单规则」一节）
2. **远程界面偷拉野外跑图玩家**：帮会界面 `StartGuildWarBattle(TARGET_KIND_LIVE_PLAYER)` 只允许命中已主动开启「挂牌迎战」或位于灵脉战区内的异帮活人；普通野外路上跑图玩家只能由同图同线身边的敌帮现场点战，远程点名必须拒绝。（验证绑定至 Task 6；这条 2026-12-24 才真正有代码，见「参战名单规则」一节）
3. **跨副本灵脉 1 小时分红重复发放**：多 `go/guild` 副本并发运行周期分红巡检时，必须在 `guild_war_leyline` 行 `SELECT ... FOR UPDATE` 事务内校验 `now - last_dividend_at_ms >= 3600_000` 并推进时间戳，保证每小时仅产 1 份分红且周上限 24 份不被并发击穿。（验证绑定至 Task 6；这个巡检 2026-12-25 才真正有，见「灵脉分红改成后台入账」一节）
4. **守旗阵 AI 快照污染个人存档或触发 660 额度**：`BattlePlayerSnapshot.ai_controlled = true` 的守旗单位绝不产生 `BattleSettlementData` 个人回写、绝不发送 `BattleEndS2C` 给守旗本人、绝不扣减或增加守旗本人 660 装备材料额度。（验证绑定至 Task 3 & Task 4）
5. **追杀令洗钱 / 换帮白嫖周宝箱 / 重复 Kafka 投递**：同一目标全区同时仅限 1 张活跃追杀令且仅允许固定档位 + 10% 销毁税 + 禁同帮/好友发单 + 每日领赏上限 5 次；周里程碑领奖按 `(player_id, week_key)` 持久化防跳槽重领；`match-results` 重复投递同一 `battle_id` 经 `guild_war_battle` 主键幂等闸门拦截零重复发奖。（验证绑定至 Task 6；其中禁好友发单 2026-12-24 才真正有代码，见「参战名单规则」一节）

---

## 契约冻结总览（所有 Batch 共同遵循，同步交接给异机 ChatGPT UI）

### 1. Proto 增量清单

| 文件 | 新增类型 / 字段（精确字段号） |
|---|---|
| `proto/common/rollback/transaction_log.proto` | `TX_GUILD_BOUNTY_ESCROW = 41;`（`GUILD_DEBIT` 预扣追杀银两）<br>`TX_GUILD_WAR_REWARD = 42;`（`GUILD_CREDIT` 帮战银两/周宝箱/灵脉分红）<br>`TX_GUILD_BOUNTY_PAYOUT = 43;`（`GUILD_CREDIT` 追杀赏金/反杀赏金；2026-12-07 起不再含退款）<br>`TX_GUILD_BOUNTY_REFUND = 63;`（`GUILD_CREDIT` 发布人本金退还：到期退回、撕单退发布人那一半；不判获取封禁，2026-12-07 追加，见文末「帮战资产指令终结之后的提示」） |
| `proto/match/match_service.proto` | `MatchMode`: `MATCH_MODE_GUILD_WAR_PVP = 9;`（真人帮战）、`MATCH_MODE_GUILD_WAR_SIEGE = 10;`（踢守旗阵/灵脉守卫） |
| `proto/battle/battle_data.proto` | `BattlePlayerSnapshot`: `bool ai_controlled = 25;`（守旗阵托管单位）<br>`eBattleActivityKind`: `BATTLE_ACTIVITY_KIND_GUILD_WAR = 2;`<br>`BattleActivityContext`: `uint64 defender_guild_id = 8;`、`uint32 leyline_id = 9;`、`uint32 war_battle_kind = 10;`（1=界面真人/2=守旗踢馆/3=野外路遇/4=灵脉现场/5=追杀结单）、`uint64 bounty_id = 11;`、`repeated uint64 attacker_player_ids = 12;`、`repeated uint64 defender_player_ids = 13;`、`uint32 week_key = 14;`（仅紧凑 ID，绝不塞快照） |
| `proto/battle/player_battle.proto` | `BattleStateS2C`: `uint32 guild_war_frenzy_stacks = 12;`（第 12 回合起每回合 +1，每层伤害 +15%、疗盾 -15%，客户端据此展示「决胜煞气」徽标）。**没有加这个字段**：和论剑共用 `escalation_stacks = 22`、`escalation_start_round = 23`、`escalation_step_pct = 53`，见文末「决胜煞气」一节 |
| `proto/match/match_internal.proto` | `StartGuildWarBattleRequest` / `StartGuildWarBattleResponse`（`MatchInternal.StartGuildWarBattle`）：带 `battle_config_id`、`match_mode`、`attacker_player_ids`、`defender_player_ids`、`repeated BattlePlayerSnapshot ai_defender_snapshots`、`BattleActivityContext activity_context`、`request_id`、`ServiceCallAuth auth`；拒绝时 `offender_player_id` + `offender_battle_id`（支持并发抢点落败直转 `WatchBattle`） |
| `proto/guild/guild_db.proto` | 枚举追加：`GUILD_ASSET_OP_KIND_WAR_REWARD = 5`、`GUILD_ASSET_OP_KIND_BOUNTY_ESCROW = 6`、`GUILD_ASSET_OP_KIND_BOUNTY_PAYOUT = 7`；`GUILD_DAILY_COUNTER_KIND_WAR_BOUNTY_CLAIM = 4`、`GUILD_DAILY_COUNTER_KIND_WAR_PUBLIC_BOUNTY = 5`。<br>追加 5 张表（锁序位置 13–17）：`GuildWarLeylineRecord`、`GuildWarGarrisonRecord`、`GuildWarWeeklyProgressRecord`、`GuildWarBountyRecord`、`GuildWarBattleRecord`（另加 `GuildWarPlayerStateRecord` 存个人和平免战/挂牌迎战/连胜/周领奖位图） |
| `proto/guild/guild.proto` | `GuildChangeKind`: `GUILD_CHANGE_KIND_WAR_UPDATED = 15;`<br>9 个客户端 RPC + 1 个推送占位（全部加入 `GuildService`）：<br>① `GetGuildWarOverview`<br>② `SetGuildWarStance`<br>③ `RegisterGuildWarGarrison`<br>④ `StartGuildWarBattle`<br>⑤ `ClaimGuildWarMilestone`<br>⑥ `ClaimGuildWarDividend`<br>⑦ `PostGuildWarBounty`<br>⑧ `TrackGuildWarBounty`<br>⑨ `GetGuildWarBattleResult`<br>⑩ `NotifyGuildWarAlert` (`CLIENT_RPC_PUSH`) |
| `proto/scene/player_guild_war.proto`（阶段 2） | `SceneGuildWarClientPlayer`: `AttackFieldGuildPlayer`、`TravelToGuildWarTarget`；`SceneActorView` 追加 `guild_id`、`guild_name`、`war_peace_mode`、`war_streak_count`、`active_bounty_id`、`watchable_battle_id` |

### 2. 配置表与 Tip 清单

- `data/schema/guildwarrule_table.proto` + `data/GuildWarRule.xlsx`（`id = 1` 单行全局规则）：`min_level=15`、`peace_cooldown_sec=60`、`post_battle_protect_sec=10`、`leyline_max_banner_hp=1000`、`leyline_capture_init_hp=600`、`leyline_shield_sec=900`、`pvp_win_banner_damage=100`、`pvp_defend_banner_heal=60`、`siege_win_banner_damage=35`、`garrison_max_slots=5`、`garrison_refresh_cooldown_sec=60`、`frenzy_start_round=12`、`frenzy_damage_step_bps=1500`、`frenzy_heal_reduce_step_bps=1500`、`frenzy_max_stacks=10`（**`frenzy_damage_step_bps`、`frenzy_heal_reduce_step_bps`、`frenzy_max_stacks` 三列没有建**，幅度写在引擎常量里，见文末「决胜煞气」一节）、`bounty_normal_silver=5000`、`bounty_heavy_silver=15000`、`bounty_tax_bps=1000`、`bounty_public_funds=2000`、`bounty_public_daily_limit=2`、`bounty_ttl_sec=86400`、`bounty_protect_sec=1800`、`bounty_counter_kill_tear=2`、`bounty_daily_payout_limit=5`、`track_cooldown_sec=15`、`diminish_window_sec=1800`、`dividend_interval_sec=3600`、`dividend_guild_weekly_cap=24`、`dividend_player_weekly_cap=12`、`dividend_min_personal_merit=30`。
- `data/schema/guildwarmilestone_table.proto` + `data/GuildWarMilestone.xlsx`（4 档：`id=1..4`，战功 `300/1200/3000/6000`，关联 `Reward` 或明确物品包：重铸砂 `3403`、悟道残页 `3406`、灵兽口粮 `20`、银两、帮贡）。
- `data/GuildShop.xlsx` 追加 5 行：`105` 仅自用重铸砂（`item_id=3403`，2 级，120 帮贡，周限 10）、`205` 悟道残页（`item_id=3406`，3 级，100 帮贡，周限 12）、`206` 聚宝银两袋（1 级，80 帮贡，周限 10）、`304` 帮战战旗名签/称号令（4 级，1,200 帮贡，永久限 1）、`305` 帮战限定形象兑换符（6 级，3,600 帮贡，永久限 1，联动 `CharacterAppearance` 新增 `card_unlockable=0` 形象）。
- `data/tip/Tip.xlsx` `//guild_error` 段顺延 `14048..14071`（共 24 个码，仅 `kGuildWarServiceBusy = 14071` 填 `fault=1`）。

---

## 分批实施拆解（4 个可独立验收的 Batch）

> 每批预计手改文件 ≤ 18 个（不含生成产物），每批结束有明确的编译、单测与门禁证据；全部改动均叠加在当前工作区之上，严禁回退或修改他人未提交代码。

---

### Batch 1 · 契约、配表、Tip 与跨端生成闭环（Task 1–2）

#### Task 1: 协议源与配置表源定义

**Files:**
- Modify: `proto/common/rollback/transaction_log.proto`
- Modify: `proto/match/match_service.proto`
- Modify: `proto/match/match_internal.proto`
- Modify: `proto/battle/battle_data.proto`
- Modify: `proto/battle/player_battle.proto`
- Modify: `proto/guild/guild.proto`
- Modify: `proto/guild/guild_db.proto`
- Create: `data/schema/guildwarrule_table.proto`
- Create: `data/schema/guildwarmilestone_table.proto`
- Create: `data/GuildWarRule.xlsx`
- Create: `data/GuildWarMilestone.xlsx`
- Modify: `data/GuildShop.xlsx`
- Modify: `data/tip/Tip.xlsx`

**Interfaces:**
- Produces: 上文「契约冻结总览」全部 proto 消息、枚举、`GuildService` 10 个新方法、`MatchInternal.StartGuildWarBattle`、2 张新配置表、5 行新商店货与 `14048..14071` 24 个 tip 码。

- [ ] **Step 1: 按「契约冻结总览」追加 proto 源定义**
  逐文件只在末尾追加字段与枚举，绝不改动或复用已有字段号。
- [ ] **Step 2: 编写 `guildwarrule_table.proto`、`guildwarmilestone_table.proto` 及配套 `.xlsx` 源表，扩充 `GuildShop.xlsx` 与 `Tip.xlsx`**
  使用 Python `openpyxl` 严格按仓库既有表头格式写入 `data/GuildWarRule.xlsx`、`data/GuildWarMilestone.xlsx`、追加 `data/GuildShop.xlsx` 与 `data/tip/Tip.xlsx`（不触碰其他 sheet/行）。
- [ ] **Step 3: 校验配表外键与字段号唯一性**
  确认所有新增 `item_id`（`3403` / `3406` / `20`）均存在于 `data/Item.xlsx`，新 tip 码名全局唯一。

#### Task 2: 官方导表、协议生成与同级 Unity 客户端同步体检

**Files:**
- Generated only (禁止手改): `generated/*`, `cpp/generated/*`, `go/proto/*`, `go/shared/generated/*`, `../mmorpg-client/Assets/Scripts/{Proto,Net,Table}/Generated/*`, `../mmorpg-client/Assets/StreamingAssets/Tables/*`
- Modify (仅生成表清单注册): `cpp/generated/table/CMakeLists.txt`（若导表器未自动写入）, `go/guild/internal/constants/constants.go` + `constants_test.go`, `go/guild/internal/data/tables.go`

**Interfaces:**
- Consumes: Task 1 全部源 proto 与 xlsx。
- Produces: C++ / Go / Unity 全链路最新绑定与可编译客户端程序集（此时即可把生成的 `Guildpb` C# 定义同步给异机 ChatGPT 做 UI 联编）。

- [ ] **Step 1: 运行服务端导表与 proto-gen**
  Run: `pwsh -File tools/scripts/dev_tools.ps1 -Command proto-gen-run`（及导表命令 `dev.bat gen` 或 `data_table_exporter`）
  Expected: 退出码 0，无 schema/FK/tip 冲突告警。
- [ ] **Step 2: 同步同级 Unity 客户端并执行编译体检**
  Run: `cd <客户端仓根> && .\gen.bat client`
  Expected: `sync_tables.ps1`、`gen_proto.ps1`、`gen_messageids.ps1`、`client_compile_check.ps1` 全部 0 错误。
- [ ] **Step 3: 登记 `go/guild/internal/constants/constants.go` 新 tip 常量并跑静态护栏单测**
  Run: `cd <本仓根目录>\go\guild && go test ./internal/constants/...`
  Expected: `TestNoHandWrittenTipCodes` PASS。

---

### Batch 2 · C++ 战斗/场景底座 + Go Match 无匹配池直打核心（Task 3–5）

#### Task 3: C++ Battle 引擎支持守旗阵 AI 托管（`ai_controlled`）与第 12 回合「决胜煞气」

**Files:**
- Modify: `cpp/libs/services/battle/constants/turn_battle_constants.h`
- Modify: `cpp/libs/services/battle/system/turn_battle_engine.h`
- Modify: `cpp/libs/services/battle/system/turn_battle_engine.cpp`
- Modify: `cpp/nodes/battle/logic/battle_room_manager.cpp`
- Test: `cpp/tests/turn_battle_engine_test/guild_war_battle_test.cpp`（或追加到既有测试文件并登记 `.vcxproj`/`CMakeLists.txt`）

**Interfaces:**
- Consumes: `BattlePlayerSnapshot.ai_controlled`、`MatchMode::{GUILD_WAR_PVP, GUILD_WAR_SIEGE}`、`BattleStateS2C.guild_war_frenzy_stacks`（没有加，见文末「决胜煞气」一节）。
- Produces: `TurnBattleEngine::IsGuildWarBattle()`、`GuildWarFrenzyStacks()`、`IsAiControlledPlayer(uint64_t playerId)`；`BattleRoomManager` 跳过 `ai_controlled` 玩家的直连/票据/个人结算下发。

- [ ] **Step 1: 写失败单测 `GuildWarBattleTest`**
  覆盖 4 个断言：① `AiControlledDefenderAutoActsAndProducesNoPersonalSettlement`（`ai_controlled=true` 的守方人物与宝宝自动按剧本/默认行动，不阻塞 `AllPlayersReady()`，且不被当作真人结算）；② `FrenzyStacksStartAtRound12AndScaleDamageAndHealShield`（第 11 回合 0 层、第 12 回合 1 层伤害 `+15%`/疗盾 `-15%`；原写的「第 22 回合封顶 10 层」作废，一局只有 20 回合，重连/回放状态一致）；③ `GuildWarRoundLimitDrawsSymmetrically`（打满 20 回合双方存活判 `BATTLE_OUTCOME_DRAW` 而非 B 胜）；④ `GuildWarZeroBagConsumableDeduction`（不消耗背包药）。
- [ ] **Step 2: 实现引擎与房间层最小改动**
  - `InitPlayers`：当 `snap.ai_controlled()` 为真时强制 `actor.set_is_auto(true)` 且标记进 `aiControlledPlayerIds_`（不参与人工手动等待、`SubmitAction` 拒绝、不发个人 `BattleSettlementData`）；
  - `ResolveCurrentRound` / 伤害与疗盾公式：若为帮战模式且 `roundIndex >= 12`，按 `min(roundIndex - 11, 10)` 层施加伤害 `*(10000 + 1500*stacks)/10000`、治疗与护盾 `*(10000 - min(7500, 1500*stacks))/10000`（保留最低 25% 护底），写入 `BattleStateS2C.guild_war_frenzy_stacks`；（落地时改了：起算回合读开战时冻结的值，不写死 12；层数不封顶；疗盾护底 20%；状态写论剑那几个字段，见文末「决胜煞气」一节）
  - `BuildStateSnapshot` 与回合上限判定把 `MATCH_MODE_GUILD_WAR_PVP/SIEGE` 纳入平局分支；
  - `BattleRoomManager`：发票/推帧/生成个人结算列表时过滤 `ai_controlled` 快照。
- [ ] **Step 3: 跑 C++ 无裸指针门禁与串行构建单测**
  Run: `python tools/scripts/tests/test_cpp_no_raw_pointer_member.py`
  Run: `msbuild game.sln /m:1 /t:battle;turn_battle_engine_test /p:Configuration=Debug /p:Platform=x64` 并运行 `turn_battle_engine_test.exe --gtest_filter=GuildWarBattleTest.*`
  Expected: 0 裸指针违例，构建 0 错误，4/4 PASS。

#### Task 4: C++ Scene 接入 660 装备材料平权、帮战资产通道白名单与只读守旗快照

**Files:**
- Modify: `cpp/libs/services/scene/player/system/player_equipment_material_reward.cpp`
- Modify: `cpp/libs/services/scene/player/system/asset_op_system.cpp`
- Modify: `cpp/libs/services/scene/battle/system/player_battle.cpp`
- Test: `cpp/tests/bag_test/player_battle_settlement_test.cpp`

**Interfaces:**
- Consumes: `MatchMode::{GUILD_WAR_PVP, GUILD_WAR_SIEGE}`、`TransactionType::{TX_GUILD_BOUNTY_ESCROW, TX_GUILD_WAR_REWARD, TX_GUILD_BOUNTY_PAYOUT, TX_GUILD_BOUNTY_REFUND}`（`TX_GUILD_BOUNTY_REFUND` 2026-12-07 追加）。
- Produces: `EvaluateBattle` 支持帮战真人（胜 15 / 达门槛负平 10）与守旗踢馆（胜 10 / 负 0）；`GUILD_DEBIT` 放行 `TX_GUILD_BOUNTY_ESCROW`、`GUILD_CREDIT` 放行 `TX_GUILD_WAR_REWARD`、`TX_GUILD_BOUNTY_PAYOUT` 与 `TX_GUILD_BOUNTY_REFUND`（后者 `GainBlockService::CountsAsGain` 返回 false，获取封禁不拦）；`ApplySettlementToEntity` 对帮战模式实行零战损（不扣血蓝、不回写伤亡、不扣背包药，仅结算 660 材料与近况）；只读快照构建函数供守旗阵抓拍复用。

- [ ] **Step 1: 写失败单测**
  断言：① `GuildWarPvpWinGives15AndEligibleLossGives10`；② `GuildWarPvpAfkLossGives0`（1 回合速败 `pvpLossIneligible=true`）；③ `GuildWarSiegeWinGives10AndLossGives0`；④ `GuildWarSettlementDoesNotDrainHpMpOrItems`；⑤ `AssetOpAllowsGuildBountyEscrowAndWarRewards`。
- [ ] **Step 2: 实现 Scene 最小改动**
  - `player_equipment_material_reward.cpp`：`EvaluateBattle` 中 `MATCH_MODE_GUILD_WAR_PVP` 并入 PVP 15/10 分支，`MATCH_MODE_GUILD_WAR_SIEGE` 并入 PVE 胜 10（无困难加奖）分支；
  - `asset_op_system.cpp`：`kAssetOpStreamRules` 放行 `TX_GUILD_BOUNTY_ESCROW`（`GUILD_DEBIT`）及 `TX_GUILD_WAR_REWARD` / `TX_GUILD_BOUNTY_PAYOUT` / `TX_GUILD_BOUNTY_REFUND`（`GUILD_CREDIT`；退款 2026-12-07 追加，每流白名单上限随之由 4 改 5，并允许 `GUILD_CREDIT` 同时发货币+绑定物品，复用现有 `AssetBundle`）；
  - `player_battle.cpp`：识别 `MATCH_MODE_GUILD_WAR_PVP/SIEGE` 走无损战后满血满蓝恢复。
- [ ] **Step 3: 跑 C++ 无裸指针门禁与串行构建单测**
  Run: `python tools/scripts/tests/test_cpp_no_raw_pointer_member.py`
  Run: `msbuild game.sln /m:1 /t:scene;bag_test /p:Configuration=Debug /p:Platform=x64` 并跑 `bag_test.exe --gtest_filter=*GuildWar*:*AssetOp*`
  Expected: 0 错误，全部新增用例 PASS。

#### Task 5: Go Match 无匹配池直打管线（`MatchInternal.StartGuildWarBattle`）与公开观战/回放策略

**Files:**
- Create: `go/match/internal/logic/start_guild_war_battle.go`
- Create: `go/match/internal/logic/start_guild_war_battle_test.go`
- Modify: `go/match/internal/server/matchinternalserver.go`
- Modify: `go/match/internal/logic/gather.go`
- Modify: `go/match/internal/logic/spectate_visibility.go` + `spectate_visibility_test.go`
- Modify: `go/match/internal/logic/battle_replay_policy.go` + `battle_replay_policy_test.go`

**Interfaces:**
- Consumes: `MatchInternal.StartGuildWarBattleRequest`、`BattleActivityContext{kind=GUILD_WAR}`。
- Produces: `StartGuildWarBattle` 原子抢占全部真人成员 `battle:lock` / 占用（并发落败方返回占用者的 `offender_battle_id` 供一键观战）、支持 `LIVE_PVP` 显式双侧分队（attacker=`team_index 0`, defender=`team_index 1`）与 `GARRISON_SIEGE`（把 `ai_defender_snapshots` 强制置 `team_index=1, ai_controlled=true` 直接拼入 `CreateBattleRequest.Players` 跳过 `PrepareBattle`）；`spectateVisibilityFor` 对 `BATTLE_ACTIVITY_KIND_GUILD_WAR` 返回 `SPECTATE_VISIBILITY_PUBLIC`；`recordReplayFor` 对 `MATCH_MODE_GUILD_WAR_PVP` 返回 `true`。

- [ ] **Step 1: 写失败单测**
  覆盖：① `TestSpectateVisibilityDecidesEveryMatchMode`（帮战返回 `PUBLIC`）；② `TestReplayPolicyGuildWar`（真人帮战录回放、守旗踢馆不录）；③ `TestStartGuildWarBattleLivePvpSplitsTwoSidesAndSkipsQueue`；④ `TestStartGuildWarBattleSiegeAttachesAiSnapshots`；⑤ `TestStartGuildWarBattleConcurrentTargetReturnsOffenderBattleId`。
- [ ] **Step 2: 实现 `start_guild_war_battle.go` 及 `gather.go` 扩展**
  复用 `StartActivityBattle` 验签、发号、SQL 成局与 `runFormationGather` 补偿链，绝不新造排队池；严禁把快照塞进 `activity_context`。
- [ ] **Step 3: 跑 `go/match` 测试**
  Run: `cd <本仓根目录>\go\match && go test ./internal/logic/... ./internal/server/...`
  Expected: 全绿 PASS。

---

### Batch 3 · Go Guild 帮战/灵脉/守旗/追杀令核心业务 + Unity 客户端纯 C# 适配（Task 6–7）

#### Task 6: Go Guild 全天灵脉帮战、守旗阵、4 层奖励与江湖追杀令完整落地

**Files:**
- Create: `go/guild/internal/war/rules.go`（纯函数：旗势、连胜悬赏、30 分钟同对手递减、追杀税与反杀撕单、每帮限占 1 座、周宝箱资格）
- Create: `go/guild/internal/war/rules_test.go`
- Create: `go/guild/internal/data/war_repo.go`（MySQL 事务严格遵 `tables.go` 13–17 锁序：`leyline` / `garrison` / `weekly_progress` / `bounty` / `battle` 幂等闸门 + 周期分红幂等推进 + 退帮/解散清理）
- Create: `go/guild/internal/logic/war_logic.go`（9 个客户端 RPC 实现 + `SettleGuildWarResult` Kafka 结算 + 踢馆/追兵预警推送 + 15 秒追踪定位节流）
- Create: `go/guild/internal/logic/war_logic_test.go`
- Modify: `go/guild/internal/data/tables.go`（追加 5+1 张表）与 `guild_repo_test.go` / `economy_flow_integration_test.go` 删表清单
- Modify: `go/guild/internal/kafka/trial_result_consumer.go`（按 `kind` 分发 `GUILD_TRIAL` vs `GUILD_WAR`）
- Modify: `go/guild/internal/server/guild_server.go`（薄委托 9 个 RPC + `NotifyGuildWarAlert` 占位）
- Modify: `go/guild/internal/logic/guild_manage_logic.go` / `guild_manage_repo.go`（退帮/踢人清理守旗槽、解散清理灵脉与活跃守旗）

**Interfaces:**
- Consumes: Task 1–2 表与 proto、Task 5 `MatchInternal.StartGuildWarBattle`、既有 `assetop.Loop` / `GuildNotifier` / `OnlineStatusResolver` / `PlayerLocatorRedisClient`。
- Produces: 全部 9 个客户端 RPC + 1 个推送 + Kafka `match-results` 帮战幂等结算。

- [ ] **Step 1: 写纯规则失败单测 `war/rules_test.go`**
  断言：① 同对手 30 分钟递减 `100% -> 50% -> 20% -> 0%` 且第 2 场起不叠连胜；② 悬赏需 `>= 2` 不同对手；③ 追杀令 5,000/15,000 银两扣 10% 销毁税、反杀 2 名不同追兵撕单并没收 50% 托管赏金；④ 每帮限占 1 座灵脉（已占帮打空第 2 座只发破旗赏金、灵脉归无主）。
- [ ] **Step 2: 写集成/逻辑失败单测 `logic/war_logic_test.go`**
  覆盖 Review Focus 全部 5 项：远程界面禁拉野外普通跑图玩家、混编/和平小队拒战、多副本并发周期分红不重发、跳槽不重领本周已领里程碑档位、Kafka 重复投递同一 `battle_id` 零重复发奖、同一目标同时仅 1 张活跃追杀令 + 30 分钟免再挂保护 + 每日 5 次赏金上限、并发抢点返回 `offender_battle_id`。
- [ ] **Step 3: 实现 `war/rules.go`、`data/war_repo.go`、`logic/war_logic.go` 并接线 `guild_server.go` 与 `trial_result_consumer.go`**
  严格守：事务内零 RPC（守旗快照先取后入库、调用 `MatchInternal.StartGuildWarBattle` 在事务外、通过 `guild_asset_op` outbox 异步可靠发银两/物品与预扣追杀银两）。
- [ ] **Step 4: 跑 `go/guild` 全量单测**
  Run: `cd <本仓根目录>\go\guild && go test ./...`
  Expected: 全部单测（含锁序、表数守卫、`TestNoHandWrittenTipCodes` 与新增帮战单测）PASS。

#### Task 7: Unity 客户端纯 C# 非 UI 网络与状态层（`GuildWarClient`）

**Files:**
- Create: `../mmorpg-client/Assets/Scripts/Game/Guild/GuildWarModels.cs`（+ `.meta`）
- Create: `../mmorpg-client/Assets/Scripts/Game/Guild/GuildWarClient.cs`（+ `.meta`）
- Create: `../mmorpg-client/Assets/Tests/EditMode/Guild/GuildWarClientTests.cs`（+ `.meta`）
- Modify: `../mmorpg-client/Assets/Scripts/Game/Guild/GuildClient.cs`（处理 `GUILD_CHANGE_KIND_WAR_UPDATED` 通知与动态帮旗状态联动）

**Interfaces:**
- Consumes: Task 2 生成的 `Guildpb` / `GuildServiceRpc`、`IBattleTransport`、`RpcGuard`。
- Produces: 供异机 ChatGPT UI 直接绑定的唯一纯 C# 真源 `GuildWarClient`（零 `UnityEngine` 依赖，详尽签名见 [guild-play-v2-ui-handoff.md](ui-handoff/guild-play-v2-ui-handoff.md) §五）。

- [ ] **Step 1: 写 EditMode 单测 `GuildWarClientTests.cs`**
  断言：① 切号/断线/换连接后旧回调被 `(connectionIdentity, playerId, generation)` 丢弃；② 并发抢点返回 `kGuildWarTargetInBattle` 时正确暴露 `LastConflictBattleId` 供 UI 弹一键观战；③ 结算查询 `PENDING` 走有界退避轮询并在终态发出 `SettlementOpened`；④ 切和平冷却与追踪 15 秒冷却均以服务端锚点 + 单调时钟计算；⑤ `NotifyGuildWarAlert` 正确分发踢馆/追兵预警事件。
- [ ] **Step 2: 实现 `GuildWarModels.cs` 与 `GuildWarClient.cs`**
  遵守 WebGL2 单线程与 IL2CPP 约束（无 `Task.Run`/`Thread`/`Reflection.Emit`）。
- [ ] **Step 3: 跑 Unity 客户端编译与测试体检**
  Run: `cd <客户端仓根> && pwsh -File tools/client_compile_check.ps1`
  Expected: 主程序集与 EditMode 测试程序集 0 错误。

---

### Batch 4 · Java 独立服全量对齐 + 阶段 2 野外现场任意异帮点人直打（Task 8–9）

#### Task 8: 阶段 2 · 野外三图路上任意异帮直点开战、跨图追杀追踪与灵脉战旗 `WorldPoi`（C++/Go + Unity 适配）

**Files:**
- Create: `proto/scene/player_guild_war.proto`
- Modify: `proto/scene/player_scene.proto`（AOI 头顶帮名/连胜/追杀标/免战/激战中 `watchable_battle_id`）
- Create: `cpp/libs/services/scene/player/system/player_guild_war.h` + `.cpp`
- Create: `cpp/nodes/scene/handler/rpc/player/player_guild_war_handler.h` + `.cpp`
- Modify: `../mmorpg-client/Assets/Scripts/Game/Guild/GuildWarClient.cs`（接入 `AttackFieldGuildPlayer` 与 `TravelToGuildWarTarget`）
- Test: `cpp/tests/bag_test/player_guild_war_test.cpp`

**Interfaces:**
- Consumes: Batch 1–3 全部能力 + [world-map-play-v2.md](world-map-play-v2.md) M1/M2（1 线聚人与 `WorldPoi`）。
- Produces: 天墉城安全区硬拦截、三张野外图同图同线点任意异帮直打（含 10s 战后保护、60s 和平切回冷却、普通路 `<= 目标人数 + 1` 与灵脉战区不限人数）、跨图追杀一键传送入口并向目标推 `GUILD_WAR_ALERT_PURSUER_ENTERED_MAP`。

- [ ] **Step 1: 写 Scene 野外点战单测**
  断言：天墉城拒战、未入帮/低于 15 级/和平免战/10s 保护拒战、普通路 5v1 拒战而灵脉战区内放行、合法任意两帮路上 0 秒直调 `StartGuildWarBattle`、追杀进图向目标推预警。
- [ ] **Step 2: 落实 proto、C++ Scene 域系统、生成同步与客户端编译检查**
  跑 `test_cpp_no_raw_pointer_member.py`、`/m:1` 构建与 `client_compile_check.ps1`。

#### Task 9: Java 独立服（`xuanming-server-mmo`）双端契约同步与全量对齐

**Files:**
- Sync (工具生成，禁手改): `java tools/ContractSync.java --mmorpg <本仓根目录>`
- Modify: `game-battle-engine`（`TurnBattleEngine.java` / `BattleUnit.java`：`aiControlled` + 第 12 回合决胜煞气 + 平局）
- Modify: `game-battle`（`BattleRoomServiceImpl.java`）
- Modify: `game-scene`（`BattleSettlementService.java` / `PlayerBattleService.java` / 资产流白名单 / 阶段 2 野外点战）
- Modify: `game-match`（`MatchModes.java` / `GatherPipeline.java` / `SpectateVisibilityPolicy.java` / `StartGuildWarBattle`）
- Modify/Create: `game-guild`（三灵脉、守旗阵、追杀令、4 层奖励、周里程碑与分红、Kafka 消费）
- Modify: `PARITY.md`（登记完整对账行与实跑测试证据）

- [ ] **Step 1: 执行 `ContractSync` 并 `./mvnw -B clean install -DskipTests`**
- [ ] **Step 2: 按 Java 21 惯用法逐模块实现并补充 JUnit 5 对齐测试（覆盖本计划全部 Review Focus）**
- [ ] **Step 3: 执行受影响模块与 `game-robot` 门禁测试并登记 `PARITY.md`**
  Run: `./mvnw -B -pl game-battle-engine,game-battle,game-scene,game-match,game-guild,game-robot -am test`
  Expected: 全模块 0 错误、全部测试 PASS。

---

## 帮战追杀令与灵脉结算的数据一致性定案（2026-11-26，数据覆写审计 r2 第 4 轮）

> 状态：代码已落（proto 未生成、未编译、未运行），验证交 Gemini，命令见 §6。审计条目 r2-gw#1～#4，来源 [第 4 轮交接单](../handoff/data-overwrite-audit-r2-round4-handoff-20261126.md)。
> 涉及：`go/guild/internal/{war/rules.go, data/war_repo.go, data/asset_store.go, logic/war_logic.go, logic/trial_background.go}`、`proto/guild/{guild.proto, guild_db.proto}`。

### 0. 两条事务的完整步骤（读代码前先看这里）

**结算事务 `WarRepo.SettleWarBattle`**（锁序严格单调：护栏副本 → G → M → Q → O → C → 灵脉 → 周进度 → 个人态 → 追杀令 → 对局 → 宿敌 → 约战 → 待入账；护栏副本与待入账两步是 r2-gw#5 / #6 加的，见本节 §7、§8；第 6 步的个人态复核与约战一步是 2026-12-07 加的，见末节「帮战奖励数值对齐策划表」）：

| 步 | 做什么 | 关键点 |
|---|---|---|
| 0 | 幂等预查；**普通读**追杀令行与领赏人当日领赏次数，用 `war.ResolveBounty` 定出本局计划（销单 / 反杀计数 / 撕单 / 不动） | 领赏人当日已满 → 计划改成「不动」，输出 `BountyHeldRecipientID` |
| F | 按 player_id 升序锁全部入账目标（参战者、领赏人、撕单退款的发布者）的**角色护栏副本**，逐人判在役 / 冻结中 / 已删除 | 事务第一把锁；领赏人已删除 → 计划改成「不动」（`BountyHeldRecipientRemoved`）；要自愈时整笔重来一次 |
| 1 | 按 guild_id 升序锁帮会、加资金（含公费档撕单退给发单帮的一半） | 发单帮已解散 → 这一半不退，输出 `BountyIssuerGuildGone` |
| 2 | 按 (guild, player) 升序锁成员行、加帮贡；撕单退银两时一并锁发布者成员行 | 只作 seq 建行守卫，不要求领赏 / 退款人此刻仍在帮内 |
| 3 | 战后奖励指令与追杀令转账指令（领赏、撕单退发布者）并成**一个按 player_id 升序的序列**插入 | 指令号事务前预发，用不上就丢弃；某人护栏冻结中或本流未决已满 → 他那一笔不插、记待入账（第 10 步），已删除 → 放弃 |
| 3b | 占领赏人当日领赏次数（`upsertCounterWithLimit`，此时已持他的 GUILD_CREDIT seq 行） | 第 0 步之后被并发占满 → `ErrWarSettleStale` |
| 4 | 按 leyline_id 升序**逐行点锁本区全部灵脉**，与算 `BannerDelta` 用的快照逐项比对后写新旗势；易主时分红时钟从占领那一刻重新起算，只进不退（2026-12-25） | 不符 → `ErrWarSettleStale`。原主人守满的几份分红，在本事务之前另用一笔事务结清 |
| 5 | 按 guild_id 升序锁两方帮的**本周进度行**（缺行先建），加帮会周战功；赢的一方再锁本帮的建帮首胜行 | 没加战功也没赢的一方照样先锁、不写：第 6 步改功臣榜是整行写回，行没锁住会盖掉并发事务加的帮会战功与分红池（2026-12-18 复核，见「灵脉易主与追杀令播报」§10） |
| 6 | 个人态；追杀成功时给目标 30 分钟免再挂保护 | 目标必在守方名单里，行已在本步锁住；两方首人的个人态与事务外读到的 `PlayerStateBasis` 逐项比对，不符 → `ErrWarSettleStale`（2026-12-07）。上周打完、这周才结算的一局不动他本周的战功、宝箱位、分红领取记录和功臣榜（2026-12-25） |
| 7 | **点锁追杀令**，按锁内的行再调一次 `ResolveBounty`，与第 0 步计划逐字段相同才写 | 不同 → `ErrWarSettleStale`，前面按旧计划做的转账一并回滚 |
| 9b | 本局按宿敌约战结算时（`FeudID` 非 0）点锁约战行（锁序位置 22），复核仍在进行，计入胜场与两方帮本局实际入账的战功（2026-12-07） | 已收官、或本局结束时已过约战结束时刻 → `ErrWarSettleStale`，重算成非约战局 |
| 10 | 第 3 步没能当场插指令的那几笔插进 `guild_war_credit_owed`（锁序位置 24，全序末尾） | 对局幂等闸门（第 8 步）已保证首次落定；转换时原样用预发的 op_id |

`SettleGuildWarResult` 遇 `ErrWarSettleStale` 从头重读重算（含发号、读灵脉快照、算奖励），进程内最多 3 次，仍冲突就返回错误交 Kafka 退避重投。

**到期收尾事务 `WarRepo.ExpireBounty`**（每张一个事务）：发布者护栏副本（银两档）→ G（公费档退资金）→ M（发布者成员行，seq 建行守卫）→ Q → O（银两档退款指令，不持租约、立刻可被重投循环领走；发布者冻结中或本流未决已满时改记待入账，已删除时退款放弃）→ 点锁追杀令，复核仍是到期的 ACTIVE 且本金不变 → 置 EXPIRED → 待入账行；复核不过就整笔回滚。候选由 `ListDueBounties` 按 `(expires_at_ms, bounty_id)` 游标翻页普通读（新索引 `status,expires_at_ms`），挂在待入队物品循环上约每分钟一轮、每轮至多 100 张，只收过期超过 15 分钟的单。

### 1. r2-gw#1 开战与结算不核对被击败方（high，成立）

**问题（含触发时序）**
1. 甲帮发一张全区江湖榜追杀令（银两档 4,500 入托管，状态 2）。任意别帮成员 H 在帮战总览里读到它的 `bounty_id`。
2. H 调 `StartGuildWarBattle`，`target_kind` 填 LEYLINE_GARRISON（打 AI 守旗阵）或 LIVE_PLAYER / FIELD_PLAYER（打任意别的异帮玩家），请求里带上这个 `bounty_id`。旧代码只有 BOUNTY 分支按追杀令查目标，其余分支把客户端的值原样冻结进 `GuildWarBattleContext.bounty_id`；直打活人只在 `bounty_id == 0` 时才自动挂钩。
3. H 赢下这一局。结算第 7 步只判「status=2 且未过期」，不比对本局防守方是不是追杀令目标、不比区服与接单资格，直接销单并把托管发给 H。反向同理：两名不同攻方带着这张单故意输两局，追杀令被判「反杀撕单」。
4. 同一缺口在灵脉上：LIVE_PLAYER 不改写客户端的 `leyline_id`，FIELD_PLAYER 在非灵脉图上也不清零；结算只要 `leyline_id > 0` 就对那座灵脉算旗势，`ApplyBannerImpact` 不核灵脉主人是不是本局防守帮 —— 打赢任意异帮玩家即可削第三方帮会的旗、拿破旗赏金 5,000 银两 + 1,500 帮会资金。连「两个外帮在别人灵脉所在的地图上打架」也会改第三方的旗。

**方案**
- 开战入口只信服务端推出来的目标信息，判据收在纯函数 `clientWarTargetHints` 一处：`leyline_id` 只在打守旗阵（含一键开战回落到守旗阵）时采信，照常校验、以灵脉主人为防守帮；野外直打按目标所在场景推；直打活人与一键开战选到活人时一律为 0。`bounty_id` 只在追杀榜直打（BOUNTY）时采信；直打活人一律丢弃客户端值，只由服务端按目标自动挂钩；守旗阵与一键开战一律为 0。
- 「这张单此刻能不能由这个帮接」收在 `war.BountyHuntable` 一处：同区、ACTIVE 未过期、全区江湖榜或本帮发的单。追杀榜直打、自动挂钩、追踪行踪与结算第 7 步共用。追杀榜直打的防守帮按目标**此刻**所在的帮记，不按单上的旧帮。
- 结算第 7 步在追杀令行锁内再核（`war.ResolveBounty`）：本局是追杀局、区服一致、攻方帮有接单资格、status=2 且按对局结束时刻未过期、**本局守方真人首人就是 `TargetPlayerId`**（2026-12-24 起守方可以带队友，首人仍是目标本人）；任一不满足就不动追杀令，这一局的其余结算照常。
- 灵脉旗势只在「本局防守帮就是灵脉此刻的主人」时才变（无主灵脉 = 打灵脉守卫，防守帮为 0）。

**为什么这样选**：开战上下文由 guild 自己签名发给 match、原样随结算消息回来，它可信的前提是写进去的值本身是服务端推出来的。所以修在两头：入口只放行服务端推出的号，结算在锁内按本局事实再判一次。判定写成纯函数，入口、追踪与结算三处同源，单测不连库就能穷举。

**被否决的做法**
- **只在开战入口校验**：追杀令在开战与结算之间会变（被别人结单、到期、撕单、扣款作废），入口那一刻成立不代表结算时成立；结算必须在追杀令行锁内再核。
- **结算时信任上下文里的 bounty_id、只补状态校验**：上下文里的号正是要防的输入，不比对被击败方就等于没校验。
- **旗势按「攻方是否赢」无条件结算**：两个外帮在第三方灵脉上的私斗会改写第三方的旗，与策划「攻方真人击败占领帮在线守军才扣旗」不符。

**代价与边界**：客户端发来的 `leyline_id` / `bounty_id` 在非对应分支被静默丢弃（不报错），客户端不必改。合服后旧区的追杀令按区服不符不可接单，到期原路退回。野外直打挂钩时若目标正好在灵脉图上，本局既结追杀令也按灵脉规则动旗（前提仍是目标帮就是灵脉主人）。灵脉主人帮的成员在自家灵脉图上主动点外帮，打赢打输都不动旗势：防守帮不是灵脉主人，按「攻方真人击败占领帮在线守军才扣旗」不算守军失守；旧代码会在这种局里削主人帮自己的旗，属于同一缺口，不是要保留的玩法（2026-11-30 复核第 4 轮单 §7.1「剩余与取舍」时写明）。

**回归用例**：纯函数 `clientWarTargetHints` 的表格用例在 `war_logic_test.go`；2026-11-30 补了走完整请求路径的集成用例 `go/guild/internal/logic/war_start_integration_test.go`（`-tags integration`，真 MySQL + miniredis + 抓包的 match 替身），钉住各分支怎么用它：野外直打按目标场景推灵脉、非灵脉野外清零；直打活人不采信客户端的两个号，自动挂钩只挂 `BountyHuntable` 成立的单；追杀榜直打不合格的单整笔拒绝、不开局；打守旗阵只采信灵脉号、防守帮取灵脉此刻的主人。运行：`cd go/guild`，设 `GUILD_TEST_MYSQL_DSN`，`go test -tags integration ./internal/logic -run TestWarStartIntegration -count=1 -v`，全 PASS、不得 SKIP。

### 2. r2-gw#2 追杀令托管只进不出（high，成立）

**问题（含触发时序）**
- A（确定性）：全仓对 `guild_war_bounty` 的写只有建单 INSERT、结算第 7 步 UPDATE、扣款终结（1→2）三处，没有到期处理；24 小时没人结单，托管永远留在表里，策划要求的「到期原路退回」没有实现。
- B（确定性）：撕单只给目标发一半，另一半没有退给发布者。
- C（要故障）：结算事务先把追杀令置 COMPLETED / TORN、写下对局幂等行并提交，赏金指令在事务外另起一笔；这时发号失败、建指令出错、进程在两步之间崩溃都被吞掉，Kafka 重投走「已幂等结算」直接返回，赏金再也不发。
- D（确定性）：事务外那一笔在领赏人已离帮时静默不发；当日满 5 次时 `AllocateSeq` 已推进 seq 却不插指令就提交。追杀令已销单，托管既不给猎手也不退发布者。

**方案**
- 赏金与退款指令并进 `SettleWarBattle` 同一事务（第 3 步与战后奖励指令合成一个按 player_id 升序的序列），删掉事务外的 `EnqueueBountyPayout`。有挂钩追杀令时事务前预发两枚指令号（领赏 / 撕单退发布者），用不上的丢弃；发号失败整笔返回错误交 Kafka 重投。领赏与退款都不要求领赏人此刻仍在帮内（与战后奖励一致，钱是他本人的）。
- 撕单：同事务置 TORN，托管的一半（向下取整）给目标，其余退发布者 —— 银两档退扣税后托管的另一半银两给发布者本人；公费档的赏金池是系统配给的、不是谁出的，退的是**发单帮实付帮会资金的一半**，直接在 SQL 里加 `funds`，帮会已解散就跳过并打日志。
- 公费档实付资金写进单上的新列 `escrow_guild_funds`（`GuildWarBountyRecord` 字段 18），到期与撕单都按它退，不按退款那一刻的配表。
- 每日领赏上限在改追杀令之前判：领赏人当日已满就**整笔不转移** —— 追杀令保持 ACTIVE、反杀数不加、托管不动，本局其余结算照常，打一条英文日志（含 bounty_id；player_id 只进日志，不进指标 label）。
- 到期收尾：status=2 且过期超过 15 分钟的追杀令置 EXPIRED 并原路退回（银两档给发布者插 GUILD_CREDIT，交易类型原先复用 `TX_GUILD_BOUNTY_PAYOUT`，2026-12-07 改为专用的 `TX_GUILD_BOUNTY_REFUND`，撕单退发布人那一半同样改用它：退的是发布人自己托管的本金，不是获取，单玩家获取封禁不该拦它 —— 与拍卖退回、约战退款、赠礼退款同一口径，理由见文末「帮战资产指令终结之后的提示」；公费档退帮会资金）。每张一个事务，行锁 + 状态复核，多副本并发也只退一次。status=1（扣款尚未终结）的不动，扣款终结成 ACTIVE 之后的下一轮再处理。
- 扣款失败（预扣被拒 / 中止 / 放弃）改置新终态 `GUILD_WAR_BOUNTY_STATUS_ESCROW_FAILED = 6`；`EXPIRED = 5` 只表示「到期且托管已原路退回」。
- 到期收尾挂在待入队物品循环上（与合服榜折叠同理，借它的节拍与排空接入），按轮数折成约每分钟一轮，每轮至多 100 张，按游标翻页。

**为什么这样选**
- 同事务插指令是战后奖励、里程碑、分红已经在用的标准做法：状态变更与转账一起提交、一起回滚，没有中间态，Kafka 重投由对局幂等闸门兜住。
- 锁序上追杀令排在 seq / 指令 / 计数行之后，转账指令却要先插。做法是「普通读定计划 → 按锁序加锁做转账 → 到追杀令的位置点锁、按锁内的行重算一遍、与计划逐字段比对」，与 `ClaimDividend`「先按估算预留指令、锁内实算不同即回滚」同一模式，不需要任何锁序例外。
- 满上限时整笔不转移，是唯一既不让发布者白拿回本金、也不销毁玩家钱的处理；追杀令继续挂着，留给其他猎手或次日再领，最终没人结单就到期原路退回。
- 公费档按实付资金的一半退：撕单时目标拿系统赏金池的一半，发单帮退回实付的一半，「资金换赏金」的比例与销单时相同，撕单不会让发单帮倒赚。
- 到期收尾的 15 分钟宽限：结算按对局结束时刻判到期，结束在到期之前、结算消息晚到（消费者退避重投到转死信约 7.5 分钟）的那一局要先落定，否则猎手赢了却被退款抢先；多等一刻钟只推迟退款，不改金额。
- 游标翻页而不是每轮只取最老一页：某张单的退款一时进不了队（发布者未决指令已满）会留在原处，不能挡住排在后面的单。

**被否决的做法**
- **赏金在事务外入账、另加补偿扫描**：多一条要维护的链路，还要能区分「已发 / 没发 / 发了一半」；同事务插指令是战后奖励已经在用的标准做法。
- **满上限照样结单并把托管退给发布者**：发布者白拿回本金，猎手白打，等于给了发布者一条「找满次的人来结单」的免费撤单通道。
- **满上限照样结单并没收托管**：销毁玩家的钱。
- **读路径惰性过期退款**（像约战战书那样在总览里顺手收口）：没人打开总览就永远不退；读路径也不该带资产副作用。
- **另起一个到期收尾循环**：要新增循环活性点位与告警；待入队物品循环本来就每个 stable 副本无条件跑、带排空接入，挂上去零新增基础设施。
- **公费档撕单把赏金池另一半银两折成帮会资金退回**：赏金池是系统配给的，退它等于凭空造资金（发单花 2,000 资金、撕单退回 3,000），可被双开刷。
- **退款时按当时的配表重算公费档金额**：配表热更会让退款多退或少退；实付额必须记在单上。
- **扣款失败与到期退回共用 EXPIRED**：同一个状态既表示「退过了」又表示「根本没扣成」，审计时会去找一笔不存在的退款。

**代价与边界**：新增一列一个索引（schemamigrate 不给已存在的表补索引，本地库要重建 `guild_war_bounty`；项目未上线，可清表）。`guild.proto` 枚举追加一个值，客户端要重新生成；客户端 `BountyStatusLabel` 2026-11-27 已补状态 6「扣款未成，已作废」（列表本来只显示状态 1/2，补上是为了详情与日后的历史列表不显示「未知状态」）。EXPIRED 的协议注释同日改成实际含义：托管原路退回，发布者暂时收不了时退款排队晚到，发布者已注销时银两退款作废（§7、§8）。到期退款最晚在到期后约 16 分钟发出。发布者 GUILD_CREDIT 未决指令已满（16 条）或护栏冻结中时，追杀令照样到期、退款在同一事务记进待入账行，由待入队物品循环补插（§7、§8；原先是整笔失败、等游标转回来再试，还会打排空 Hold）。领赏 / 退款指令被 scene 拒收（REJECTED / ABANDONED）时与其它纯入账指令一样只留审计、不回滚追杀令（既有口径）。

### 3. r2-gw#3 灵脉旗势事务外读、事务内按绝对值盲写（medium，成立）

**问题（含触发时序）**：结果 topic `match-results` 的 key 是 `battle_id`（`go/match/internal/svc/servicecontext.go` 的 `publishResult`），同一座灵脉上的几局落在不同分区；guild 默认 2 副本（`deploy/k8s/manifests/go-svc/guild.yaml`）同在消费组 `guild-trial`，各自消费分到的分区（单进程内经 `serial` 串行，跨副本并发）。两场同一灵脉的结算几乎同时到达两个副本：两边都在事务外 `ListLeylines` 读到同一份旗势、各自算出结果（旗势够低时两边都算出破旗），两个事务的幂等键各不相同，都执行 `UPDATE … SET owner_guild_id=?, banner_hp=?, shield_until_ms=?` 写算好的绝对值。结果：先提交的扣减被覆盖；两场的首位胜者各拿一次破旗银两 5,000、攻方帮各拿一次 1,500 资金；「每帮限占 1 座」的判定也来自事务外读，两场不同灵脉的破旗并发时一帮能同时占两座。解散帮会释放灵脉（owner 置 0）与结算并发时，结算还可能把已解散的帮写回主人。

**方案**：事务外读照旧（奖励依赖旗势结果，规则计算留在 logic）。`BannerDelta` 记下算它时的快照（`OwnerBefore` / `HPBefore` / `ShieldUntilBefore` / `AttackerOwnsOther`）；结算事务第 4 步按 leyline_id 升序**逐行主键点锁本区全部灵脉**（锁序位置不变），用 `war.FindLeylineBasis` 在锁内重新取出目标灵脉与「攻方是否已占别的灵脉」，经 `BannerDelta.BasisHolds` 逐项比对；任一项不同就回 `ErrWarSettleStale`，整笔回滚。`SettleGuildWarResult` 遇它整笔重读重算，进程内最多 3 次，仍冲突就返回错误交 Kafka 重投。不改 Kafka key。

**为什么这样选**：标准的乐观并发 —— 读快照、带着快照去提交、提交点在锁内比对。锁本区全部三行而不只是目标灵脉，是为了把「攻方是否已占别的灵脉」也纳入同一把锁：两场分别拿下两座灵脉的结算会在锁上串行，后到者看到攻方已占一座 → 冲突重算 → 只破旗不兼并。点锁按固定升序，所有结算者同序取锁，只排队不成环；主键等值点锁符合本库「锁定语句只做完整主键点操作」的纪律（TiDB 走 Point_Get）。

**被否决的做法**
- **灵脉按区串行消费 / 把 Kafka key 改成 zone**：违反 AGENTS §7「topic key = 业务实体 ID」；`match-results` 还被 match 评分等别的消费组读，改 key 牵连全部消费者；还会把全区结算压到一个分区上。
- **在锁内重算全部奖励**：旗势结果决定破旗赏金、帮会资金与结算页展示，锁内重算等于把规则计算搬进数据层，两处各有一份规则。
- **把 UPDATE 改成带旧值条件的 CAS**（`WHERE banner_hp = ?`）：只能护住目标灵脉一行，护不住「每帮限占 1 座」那条跨行不变量；带复核谓词的写在 TiDB 上还要先补主键点锁。
- **用 `ErrWriteConflict` 表示快照过时**：它同时表示锁等待超时，那种情况进程内立刻重算只会再撞一次，交给 Kafka 退避更合适；专用的 `ErrWarSettleStale` 只在「重读就能成功」时触发进程内重试。

**代价与边界**：同一区的灵脉结算在三行锁上串行，冲突时多一次重读重算（同时收官的局数有限，3 次之内基本都能落定）。护盾期内（旗势不变）的局也要锁三行、比快照。

### 4. r2-gw#4 发号失败用墙钟自造持久 ID（low，成立）

**问题（含触发时序）**：发号器暂时取不到号时，`PostGuildWarBounty` 保留 `UnixNano` 当 `bounty_id`，`IssueGuildWarFeud` 用毫秒时间戳当 `feud_id`，`StartGuildWarBattle` 客户端不带 `client_request_id` 时开战请求号也是 `UnixNano`。它们与发号器打散后的 63 位号同处一个值域，违反 AGENTS §7 第 1 条。后果有界（INSERT 撞键只会让这一次失败），所以评 low。

**方案**：三处发号失败一律回 `ErrIDGenUnavailable`（复用现有 tip，不新增）。客户端没带 `client_request_id` 时用帮战发号器（与 op_id 同一个）现发一个。

**为什么这样选 / 被否决的做法**：同文件里 op_id 早已是「发不出号就整体失败」；墙钟回退被否决，理由就是不变量本身（值域重叠、多副本同一纳秒相撞、排障时分不清来源）。

**代价与边界**：发号器不可用期间发追杀令、下约战书、不带请求号的开战都会失败并提示稍后再试。

### 5. 顺带收口

- `GuildWarBountyRecord` 的全部读路径改用同一份列清单 `guildWarBountyColumns` 与 `scanBountyRow`（与约战的 `scanFeudRow` 同形），加列只改两处；不连库的 `TestGuildWarBountyColumnsCoverEveryProtoField` 守列序。
- 结算事务被 1213 整段重跑时，第 7 步改过的两列（`bounty_outcome_tag` / `jackpot_silver`）与输出都从原值重来，不再重复累加。
- 结算时读灵脉快照失败改为返回错误交重投，不再静默跳过这一局的旗势变化。

### 6. 给 Gemini 的验证

1. 生成（仓库根目录）：`pwsh -File tools/scripts/dev_tools.ps1 -Command proto-gen-run`。`guild.proto` 是客户端可见协议，按 AGENTS §4 在客户端仓（`luhailong-cpp/mmorpg-client`）跑 `tools/gen_proto.ps1`、`tools/gen_messageids.ps1`、`tools/client_compile_check.ps1`。
2. 编译与静态检查：`cd go/guild; go build ./...; go vet ./...`；仓库根目录 `python tools/scripts/check_log_text_english.py`。
3. 纯单测：`cd go/guild; go test ./internal/war/... ./internal/logic/... -count=1`（重点 `TestBountyHuntable*`、`TestResolveBounty*`、`TestBountyExpiryRefund*`、`TestBannerDeltaBasisHolds*`、`TestClientWarTargetHints*`、`TestWarBountyExpiryEveryRounds*`）。
4. 真库：设 `GUILD_TEST_MYSQL_DSN`（库名 `guild_test`），`cd go/guild; go test ./internal/data -run "GuildWarBounty|SettleWarBattle_|ExpireBounty_" -count=1 -v`，全部 PASS、不得 SKIP；再跑 `go test ./internal/data -count=1` 全包。
5. 已有本地库：schemamigrate 不给已存在的 `guild_war_bounty` 补新索引，重建这张表（未上线，可清）。

### 7. r2-gw#5 一名玩家的未决指令满上限挡住整局结算（medium，成立）

> §7～§10 是批 V 之后的续修（2026-11-26，r2-gw#5～#8 由批 V 的修复代理顺带发现，逐条复核后都成立）。涉及：`go/guild/internal/data/{war_credit_owed.go（新）, war_repo.go, role_fence_pending.go, tables.go}`、`go/guild/internal/logic/{war_logic.go, trial_background.go}`、`proto/guild/guild_db.proto`（新表 `GuildWarCreditOwedRecord`、`guild_war_bounty` 加索引 `escrow_op_id`）。未生成、未编译、未运行，验证命令见 §11。

**问题（含触发时序）**
1. 帮会给玩家入账一律走 GUILD_CREDIT 流，每人每流的未决指令至多 16 条、跨度 512（`assetop.DefaultLimits`，是 scene 窗口证明的前提，不能放宽）。物品指令永不中止，背包一直满、人久不上线，这条流就会积满。
2. 积满的人参加了一局帮战（或者他是追杀令的领赏人、撕单要退款的发布者）。结算第 3 步给他 `AllocateSeq` 回 `ErrTooManyPending`，旧代码原样上抛，整笔事务回滚：同局所有人的帮贡、银两、帮会资金、战功、灵脉旗势、追杀令结单一样都没写。
3. 消费者（消费组 `guild-trial`）把它当暂时性失败退避重投，他的积压不会自己消失；20 次（约 4～7.5 分钟）之后整局写进死信 `guild-trial-dlq`。帮战没有历练那样的巡检器从 match 的 SQL 终局兜底，只能人工重放。一个人的积压挡住了同局所有人。
4. 到期收尾同理：发布者流满时 `ExpireBounty` 整笔失败，追杀令停在 ACTIVE、每轮重扫都失败一次，失败还把待入队物品循环的排空证明打成 Hold。

**方案**
- 沿用历练「待入队物品」那一套（`guild_trial_reward_owed` 加待入队物品循环，「绝不跳过」，06 §6.32）：结算第 3 步某人 `AllocateSeq` 回 `ErrTooManyPending` 时不插指令、seq 不前进，把这一笔原样记进新表 `guild_war_credit_owed`，**同一事务**在全序末尾插入（第 10 步，锁序位置 24）；到期收尾同样（追杀令照样置 EXPIRED）。
- 待入账行存的是结算事务前预发的指令号 `op_id`，转换时原样用作 `guild_asset_op.op_id`，不另发号 —— 同一笔至多变成一条指令（幂等键）。行里还存种类（WAR_REWARD / BOUNTY_PAYOUT）、交易类型、ref_id、period_key、奖励包与来源（battle_id 或 bounty_id）。主键 `(player_id, op_id)`：同一局同一人可以有两笔（猎手的战后奖励与追杀赏金）。
- 转换挂在待入队物品循环上，与历练待入队物品同一节拍（`logic.convertWarCreditOwed`，每轮都跑；每页 50 行、每轮至多 500 行；游标翻页，读到表尾回表头；某人本轮已判仍满或仍冻结，他名下其余行本轮不再试）。事务 `WarRepo.ConvertWarCreditOwed`：

| 步 | 做什么 | 关键点 |
|---|---|---|
| 1 | 锁他的角色护栏副本，按 §8 的判据判 | 已删除：点删本行放弃；冻结中：回滚留着（不算失败，不 Hold 排空）；要自愈时整笔重来一次 |
| 2 | 建 seq 行（已有则不写）→ `AllocateSeq` | 仍满：回滚留着 |
| 3 | 持着护栏副本与 seq 行，普通读本行还在不在 | 不在 = 别的副本刚转走：回滚；指令号是预发的，直接插会撞主键，所以先判再插 |
| 4 | 插指令（PENDING、不持租约、`next_attempt_ms = now`，重投循环立刻可领）→ 完整主键点删本行 | 同一事务 |

- 领赏人这一笔记进待入账也照占当日领赏次数（钱只是晚到，不是没领）；满上限与冻结两种情况 seq 行锁都照持，满足领赏计数行写者的守卫前提（C6）。
- 新表进角色护栏的挂起全集（`RoleFencePending` 的 blocker `guild_war_credit_owed`）：有待入账行就挡过户与删角冻结，与历练待入队物品同一口径。

**为什么这样选**
- 「一个人收不了，只延后他自己那一笔」是唯一同时满足三条的做法：不挡别人（整局照常提交）、不丢（同事务落进待入账行，后台补插）、不重复（预发的 op_id 就是幂等键；对局幂等闸门保证这一局只落一次；转换先判本行在不在再插，两个副本并发转同一行时先在护栏副本行锁上串行，后到者读到本行已不在就回滚；即使绕过这一层，op_id 主键也让后到者失败）。
- 现成机制：历练结算在同一种情况下早就这么做（I21），循环、游标、「本轮已判仍满就跳过」照抄；挂在同一个循环上，不新起 goroutine，不新增循环活性点位。

**被否决的做法**
- **满上限照样整笔失败、交给 Kafka 重投**：现状，一个人的积压挡住全局所有人，最后进死信。
- **复用 `guild_trial_reward_owed`**：主键 `(player_id, battle_id)` 装不下同一局同一人的两笔；转换写死了 ACTIVITY_REWARD / TX_GUILD_ACTIVITY_REWARD；表名是「历练」，装帮战行会误导。改主键与转换要动历练的锁序论证与一串静态测试，比新开一张同形的表风险大。
- **把这一笔记在对局行 `guild_war_battle` 的一列里**：挂起全集要按玩家查「他还有没有没到账的」，对局行按 battle_id 存，查不了；同局多人转换还会在对局行上互相排队。
- **满上限时多分一个 seq 先插再说**：16 / 512 是 scene 窗口证明的前提，越过就可能让未决 seq 滑出窗口、结局查不回来。
- **满上限时放弃这一笔**：丢玩家的钱。
- **转换时另发新号（历练的做法）**：要处理发号失败；行里已经有一个从没用过的号，直接用它还白得一个幂等键。

**代价与边界**
- 新增一张表（锁序位置 24）与一个索引（`created_ms`）。
- 收不了的那一笔晚到：窗口腾出来之后最多等循环一轮（缺省 10 秒）。积压 2026-11-27 起有 gauge `guild_war_credit_owed_rows`（照 `guild_trial_owed_rows`：同一循环每轮数一次、数到 10000 封顶，`CountWarCreditOwed` + `reportWarCreditOwedBacklog`）与告警 `GuildWarCreditOwedBacklog`（`deploy/k8s/asset-channel-alerts.yaml`，`max > 1000` 持续 1 小时，warning）。只看总量、不看最老年龄：护栏冻结的那部分（寄售）可能合法地留几天，按年龄判会常响。每轮的汇总日志（`owed war credit round`）与每笔的 Info 日志照旧。
- 结算提交后的同步投递（`syncDeliverWarOp`）只对当场插了的指令；补插的走重投循环。
- 待入账行转换之前，客户端看不到这一笔（不进 `my_pending_reward_count`）。

### 8. r2-gw#6 帮战结算与到期退款不过角色护栏（medium，成立）

**问题（含触发时序）**
1. 角色过户（人民币寄售）与删角之前，协调者先让全部参与者冻结这名角色：guild 的 `PrepareRoleFreeze` 在一个事务里冻结本库副本、读本库的挂起全集（未终态的资产指令、历练待入队物品等），有挂起就不准冻结。冻结之后，guild 每一笔给这名角色写资产的事务都必须先锁他的护栏副本、见冻结就拒（[水平扩展](../design/horizontal-scale-logical-db.md) §3.1、§3.4：「冻结之后的业务事务在 Lock 上被拒」）。
2. 历练结算经 `withRoleTargets` 锁全部候选人的副本，`SettleWarBattle` 与 `ExpireBounty` 不锁。时序：帮战一局在 match 提交终局（占用随之释放）→ 玩家马上挂出寄售（或注销执行）→ guild 的挂起全集里没有这一局（帮战没有历练那样的 launch 原件行挡着）→ 冻结成功 → 结算消息这时才被消费（正常几十毫秒，消费者积压或重投时可以是几分钟）→ 结算给已冻结的角色插了 GUILD_CREDIT 指令。协调者以为他在 guild 已无挂起，过户照常完成，这条指令在过户之后才落到角色身上。
3. 删角更糟：墓碑之后删角收尾删了他的 seq 行；迟到的结算 `ensureSeqRowTx` 用新纪元把 seq 行建回来，再插一条永远投不出去的指令 —— 违反「墓碑之后本库不许再有他的业务写入」（删角收尾不用两阶段的前提，[账号注销](../design/account-deletion.md) §6.1）。到期收尾给已冻结、已删除的发布者退款同理。

**方案**
- 结算事务第 F 步（第一把锁，先于 guild 行）按 player_id 升序锁本局全部入账目标的护栏副本：参战者、追杀令领赏人、撕单退款的发布者；到期收尾锁发布者（只锁银两档，公费档退的是帮会资金）。判据收在纯函数 `classifyCreditFence`，结算、到期收尾、待入账转换三处共用：
  - **在役**（未冻结、未删除）：照常入账（流满时按 §7 记待入账）。
  - **冻结中**（过户投票、寄售中、删角投票）：先让 `Guard.RunTx` 自愈一次（冻结的副本可能只是解冻推送丢了），还冻结才是真冻结 —— 这名玩家的**资产入账**（战后银两、领赏、退款）不插指令、不分 seq，记进待入账行（与 §7 同一张表）；帮贡与个人帮战态照写（它们不是挂起项，不经 scene 落到角色身上；过户本来就要求先离帮）。
  - **已删除**（墓碑）：他的行一律不写 —— 资产入账放弃，帮贡、个人态、seq 行都不碰。领赏人已删除则追杀令整笔不转移（`BountyHeldRecipientRemoved`：托管不销毁，没人结单就到期原路退回发布者，与批 V「领赏人当日满上限」同一处理）；撕单时发布者已删除，目标那一半照发、发布者那一半放弃；到期时发布者已删除，追杀令照样到期、银两退款放弃。
- 判的是「目标」口径（只有角色号，没有原身份）：只看冻结与删除，不看归属，与历练结算的候选人、待入队物品转换同一判据（`withRoleTargets` 的 Expect 只带 PlayerID）。所以**已换主**的角色（过户完成、副本解冻）照常入给这名角色；冻结期间记下的待入账行在解冻之后照常补插。
- 结算输出 `FencedPlayers` / `RemovedPlayers`，logic 打英文日志（player_id 只进日志，不进指标 label）。

**为什么这样选**
- 口径与历练一致：判据就是 `withRoleTargets` 那一套（冻结拒、删除拒、换主不拒），只是**拒的粒度**从整笔改成这名玩家。历练能整笔拒，是因为参与者在 launch 原件行（`guild_trial_launch_role`）里挂着，挂起全集挡住冻结直到结算 —— 结算时候选人实际上不可能冻结，整笔拒只是第二道防线；帮战没有这样的原件行，冻结能插进「终局提交」与「结算消费」之间，整笔拒就是 §7 同样的「一个人挡住全局」，寄售中的角色能冻好几天，必进死信。它还能被利用：输的一方马上挂寄售，就能让对面这一局的奖励、破旗、追杀结单全部卡住。
- 冻结中记待入账而不是直接插指令：冻结期间不出现会经 scene 落到角色身上的资产指令（护栏要防的正是这个），过户期间没有在途的指令；冻结撤销（投票被否、寄售撤回）后照常补发，不丢。
- 已删除直接放弃：rank「收件人已注销的奖励直接放弃」、mail「收件人已删除拒收」是既定口径；墓碑不会再变回在役，留着也永远发不出去。领赏人已删除时不结单而不是结单后放弃：托管是发布者的钱，结单后发不出去就等于销毁。
- 锁序：护栏副本是全部服务共同的第一把锁、按 player_id 升序（与 `rolefence.LockAll` 同序），结算同时锁多名玩家只会排队、不成环；要自愈的一次收齐。

**被否决的做法**
- **照历练整笔 `withRoleTargets`**：一名参战者冻结或删除就让整局回滚重投直到死信，见上。
- **冻结中照常插指令**：破坏冻结的前提（挂起全集读完之后又新增），过户之后指令才落到新主身上。
- **冻结中直接放弃**：投票被否、寄售撤回是常态（试探通过、正式投票被别的参与者否掉），玩家白打一局。
- **待入账行存原身份（账号、修订号），换主就放弃**：帮战结果里没有参战者的原身份（不像历练原件），只能取结算那一刻副本上的；也与历练的目标口径不一致。
- **事务外按副本预读分流、事务内再整笔 `withRoleTargets`**：两次判定之间副本可能变，变了又是整笔回滚；在事务里锁着判一次更简单。

**代价与边界**
- 每局结算多锁几行护栏副本（每名参战者一行）；副本缺行（这名玩家从没在 guild 走过带护栏的写）时第一次结算要经 data_service 自愈一次，之后不再。data_service 不可达时自愈失败，这一局回可重试错误交 Kafka 重投（与 guild 其它带护栏的写同一口径）。
- 冻结中的待入账行每轮转换都自愈一次（每名冻结玩家每轮一次 `GetRoleFenceState`），寄售可能持续几天；只多 RPC，不写库。
- 已删除者的帮贡、个人态不写，但帮会周战功仍按参战人数算，不扣他那一份。
- 过户完成之后补入账给这名角色：卖家打的最后一局，奖励随角色走（目标口径）。

### 9. r2-gw#7 扣款终结按指令号全表扫、追杀令终态旧行不清理（low，成立）

**问题（含触发时序）**
- 银两档追杀令的预扣指令终结时（scene 回执到达或重投循环判定），`asset_store.go` 的 BOUNTY_ESCROW 分支执行 `UPDATE guild_war_bounty … WHERE escrow_op_id = ? AND status = 1`。表上四个索引都不以 `escrow_op_id` 开头，每次终结都全表扫（MySQL 下还会在扫过的行上短暂加锁）；表只增不删，越扫越慢。
- 追杀令终态行（已完成 3、撕单 4、到期退回 5、扣款作废 6）永远留在表里，没有任何清理。

**方案**
- `GuildWarBountyRecord` 的 `OptionIndex` 末尾追加 `escrow_op_id`（第 5 个索引 `idx_guild_war_bounty_4`，与批 V 加 `status,expires_at_ms` 同一写法）。终结语句不改，走新索引定位。
- 终态旧行按保留期删：`WarRepo.PurgeTerminalBounties` 普通读一批「终态且 `expires_at_ms` 早于 now − 保留期」的候选（走已有索引 `status,expires_at_ms`；2026-12-22 起是 `work_shard,status,expires_at_ms`），逐行一个短事务：主键点锁 → 锁内复核仍是终态、仍过期 → 完整主键点删（与资产指令终态清理 `execCleanupDelete` 同一纪律，TiDB 下不与同一行的悲观写者各持一半）。挂在批 V 到期收尾的同一个节拍上（约每分钟一轮），每轮至多 200 行，没删完的下一轮接着删；只是清理，失败只记日志、不 Hold 排空。
- 保留期是常量 `warBountyTerminalRetention = 30 天`。

**为什么这样选**
- 删之前逐个核过引用，终态行谁都不再需要：
  - 扣款终结按 `escrow_op_id` 找行，但只改 `status = 1` 的行（重复投递的终结对终态行本来就是空操作，删了也一样）；状态 1、2 永远不删。
  - 结算按 `bounty_id` 读追杀令：读到终态行与读不到行，`ResolveBounty` 都是「不动追杀令」，结论相同；即使是保留期之外的死信重放，删掉也不改变结算结果。
  - 战报只读对局行自己的列（`bounty_outcome_tag`、`jackpot_silver`），不回查追杀令表；追杀榜、点选、开战挂钩、追踪只看状态 2（追杀榜含 1）；发单前判「目标已有未结单」只数 1、2。
  - `bounty_id` 是发号器永久 ID，不会被新单复用，删了不会撞键；终态不会再变（扣款终结只认 1，结算与到期收尾锁内只认 2），清理不必与谁协调。
- 30 天：远长于结果消息可能被重投的窗口（`match-results` 保留 7 天，死信修好后重放），并与资产指令终态行的缺省保留期（`AssetOp.TerminalRetentionDays = 30`）对齐 —— 预扣、领赏、退款指令还查得到的时候追杀令行也在，客服与对账两头都有据。
- 按到期时刻判龄：终态时刻不晚于到期后约 16 分钟（到期收尾 15 分钟宽限加一轮），复用已有的 `status,expires_at_ms` 索引，不为清理再加按 `resolved_at_ms` 的索引。

**被否决的做法**
- **终结改成「按指令号普通读出 bounty_id → 主键点锁 → 点改」**：要动资产指令终结的通用分支与它的锁序论证；加索引之后同一条语句已按索引定位，收益不值。
- **保留期跟 `AssetOp.TerminalRetentionDays` 配置走**：要把配置接进帮战依赖；调大指令保留期时追杀令行先删只少对账材料、不影响正确性，先用常量。
- **到期收尾时顺手删**：终态行要留一段给客服与对账查。

**代价与边界**
- schemamigrate 不给已存在的表补建索引：本地已有的 `guild_war_bounty` 要重建（未上线，可清）。
- 调大 `AssetOp.TerminalRetentionDays` 之后，超过 30 天的追杀令行会比它的指令行先删（只少对账材料）。

### 10. r2-gw#8 野外点选面板露出别帮「仅本帮可见」的追杀令（low，成立）

**问题（含触发时序）**：发单帮发一张仅本帮可见（`public_board = 0`）的追杀令。任意别帮成员在野外点选目标（`InspectFieldWarTargets`），旧代码对每名目标调 `ActiveBountyByTarget`，只要有 ACTIVE 的单就把单号、赏金、档位原样回给客户端，不看接单资格。追杀榜 `ListActiveBounties` 按 `public_board = 1 OR issuer_guild_id = 本帮` 过滤，点选面板没过滤，私单被别帮看到（信息面：没资格的帮拿到单号也开不了这张单，批 V 的 `BountyHuntable` 已在开战、追踪、结算挡住）。

**方案**：点选面板改用纯函数 `fieldTargetBounty`，判据就是批 V 的 `war.BountyHuntable`（同区、ACTIVE 未过期、全区江湖榜或本帮发的单）；不满足时单号、赏金、档位一律为空。

**为什么这样选**：「这张单此刻能不能由这个帮接」只收在 `BountyHuntable` 一处，追杀榜（SQL 条件同义）、开战挂钩、追踪、结算第 7 步与点选面板同一口径；不满足就当没有，客户端不必改。

**被否决的做法**：**只藏单号、照显赏金**：赏金与档位同样是发单帮不想公开的信息。**在 `ActiveBountyByTarget` 的 SQL 里加 `public_board` 条件**：开战入口的自动挂钩也用它，它要先拿到行、再按攻方帮判资格，把条件塞进 SQL 会让两处口径分叉。（2026-12-24 修订：逐人查的 `ActiveBountyByTarget` 已换成一批查完的 `ActiveBountiesByTargets`，SQL 里仍然不带 `public_board` 条件，理由不变。）

**代价与边界**：别帮看不到私单，也就不知道这名目标正被追杀（与追杀榜一致）；合服后别区的单同样不显示。

### 11. 给 Gemini 的验证（§7～§10）

1. 生成（仓库根目录）：本批只改 `guild_db.proto`（库表，不进客户端）。批 V 的 `guild.proto` 若还没生成，按 §6 第 1 步用缺省配置一起生成并同步客户端；否则 `pwsh -File tools/scripts/dev_tools.ps1 -Command proto-gen-run -ConfigPath tools/proto_generator/protogen/etc/proto_gen.no-unity.yaml`。通过：`go/proto/guild/guild_db.pb.go` 有 `GuildWarCreditOwedRecord`，`guild_war_bounty` 的索引串末尾是 `escrow_op_id`。
2. 编译与静态检查：`cd go/guild; gofmt -l internal/; go build ./...; go vet ./...`（gofmt 无输出）；仓库根目录 `python tools/scripts/check_log_text_english.py`。
3. 纯单测：`cd go/guild; go test ./internal/data -run 'TestWarCreditOwedColumnsCoverEveryProtoField|TestClassifyCreditFence|TestLockCreditFencesWithoutGuardAndVerdictLists|TestWarCreditRecordCarriesTheOwedCreditVerbatim|TestDropListCoversTables|TestGuildWarBountyColumnsCoverEveryProtoField' -count=1 -v`；`go test ./internal/logic -run 'TestFieldTargetBountyHidesGuildOnlyBountiesFromOtherGuilds|TestWarBountyExpiryEveryRounds' -count=1 -v`；再 `go test ./internal/war/... ./internal/logic/... -count=1`。
4. 真库 MySQL：设 `GUILD_TEST_MYSQL_DSN`（库名 `guild_test`），`go test ./internal/data -run 'SettleWarBattle_|ExpireBounty_|PurgeTerminalBounties_' -count=1 -v`，全部 PASS、不得 SKIP（新增 `TestSettleWarBattle_FullCreditWindowDefersOnlyThatPlayer`、`TestSettleWarBattle_BountyPayoutOwedWhenHunterWindowIsFull`、`TestExpireBounty_FullIssuerWindowExpiresAndOwesTheRefund`、`TestPurgeTerminalBounties_DeletesOnlyOldTerminalRows`，批 V 的原用例不得回归）。
5. 真库 TiDB（护栏）：设 `GUILD_ROLE_TEST_DSN`（本地独占 TiDB，见 `role_identity_tidb_test.go`），`go test ./internal/data -run 'TestTiDBWarSettle|TestTiDBExpireBountyOwes|TestTiDBPendingGuildBlocksFreezeAndRemoval' -count=1 -v` 全部 PASS、不得 SKIP。
6. 全包：`go test ./internal/data -count=1`、`go test ./... -count=1`；带 integration 标签的经济端到端：`go test -tags integration ./internal/logic -count=1`（删表清单新增 `guild_war_credit_owed`，`resetEconomyFlowSchema` 按表数守着）。
7. 已有本地库：重建 `guild_war_bounty`（补索引）；新表由 schemamigrate 补建。

---

## 帮战资产指令终结之后的提示（2026-12-05～07）

> 在 Opus 5.5 上写，建议 2026-12-10 之后用 Fable 5.2 Max 独立复核。技术口径、取舍与没选的做法见 [05-economy.md](../design/guild-phase2/05-economy.md) §5.30.1，资产通道相关的三条见 [fair-monetization-v2-asset-seams.md](../design/fair-monetization-v2-asset-seams.md) §1.7。编译、生成与单测都没有运行记录，交 Gemini（见本节末）。

### 1. 需求

帮战发给玩家的银两（战后奖励、战功宝箱、灵脉分红、追杀赏金、追杀令本金退还）和发追杀令时的托管扣款，都经 scene 资产通道落到角色身上。当场投不进去的（背包满、不在线、scene 忙、预算不够）交给后台重投循环。玩家要能知道后台那一笔的结局，口径与当场到账一致；帮徽买断后台终结而没扣成时，下单人也要有提示。

### 2. 查到的问题

| # | 问题 | 玩家看到的 |
|---|---|---|
| 1 | 资产指令终结回调对帮战三种指令走「未知种类」：打 ERROR、不推 | 后台补到账的银两一直显示旧数，直到他自己重拉背包；发追杀令的人看到的一直是「扣款确认中」 |
| 2 | 帮战结算（Kafka 消费）当场投递时打了「同步投递」标记，终结回调因此不推 | 结算当场到账的那几笔同样一直显示旧数（结算时没人拿着回包） |
| 3 | 帮战当场投递带 0 作租约令牌 | scene 回「稍后再投」时改期失败，这一笔要干等插行租约过期（缺省 `AssetOp.LeaseMs` = 10 秒）才轮到重投，重投次数也不加 |
| 4 | 领取回包只要投递不报错就报「已到账」 | 被改期、被拒的也提示「已领取」 |
| 5 | 发追杀令的回包报发单事务里的「扣款确认中」 | 当场已经扣到账或判拒，界面仍停在「扣款确认中」 |
| 6 | 托管只扣到一部分时追杀令永远卡在「扣款确认中」 | 发布人的钱被扣了一部分，追杀令既不生效也不作废（扣款包只有银两一种货币，scene 正常路径走不到，只可能来自人工终结；改成作废是防御） |
| 7 | 追杀令本金退还与赏金同一交易类型，单玩家获取封禁会把退款当获取拦掉 | 被封禁获取期间到期的追杀令，发布人自己的本金退不回来 |
| 8 | 帮徽买断后台终结而没扣成，下单人没有任何提示 | 下单人不知道要重新买断 |
| 9 | 帮战窗口关着时来的 `WAR_UPDATED` 被丢掉，打开窗口只在没拉过时才拉 | 关窗期间的变动（追杀令生效、作废、结单）要等重登才看得到 |

### 3. 做法（玩家视角）

- **帮战银两到账**：全部到账推「入账结算」（`DELIVERY_DONE`），客户端重拉背包；被拒、中止、放弃或只到一部分推新类 `WAR_CREDIT_NOT_DELIVERED`（20），客户端重拉背包并提示「奖励发放异常，未能全部到账，请联系客服处理。」—— 与领取回包报异常同一句，帮战窗口重拉总览后提示仍留着。
- **追杀令托管**：后台扣到账推 `WAR_BOUNTY_ACTIVATED`（18），客户端重拉背包与帮战总览，提示已发布；没扣成（含只扣到一部分，追杀令作废）推 `WAR_BOUNTY_ESCROW_FAILED`（19），提示「追杀令赏金扣款未成功，追杀令已作废。」。只告诉发布人，与发单当场到账时一致。
- **帮徽买断后台没扣成**：只给下单人推 `EMBLEM_UNLOCK_NOT_CHARGED`（17），提示「帮会徽记买断未成交，灵石未扣除，可重新买断。」，不重拉帮会。扣款途中帮会解散、灵石扣了却没能解锁的那一笔，2026-12-22 起只给下单人推 `EMBLEM_UNLOCK_REFUNDING`（21），提示「帮会徽记未能解锁，扣除的灵石正在原额退回。」并重拉背包。
- **当场投递**：领取、发单这类玩家 RPC 的结局在回包里，不推；回包只在这一次真的终结了才报终态，否则报「已登记 / 正在确认」，到账另有推送。发追杀令的回包回读追杀令的真实状态。帮战结算没人拿着回包，照常推。
- **追杀令本金退还**（到期退回、撕单退发布人那一半）改用新交易类型 `TX_GUILD_BOUNTY_REFUND = 63`，获取封禁不拦（与拍卖退回、约战退款、赠礼退款同一口径）；赏金仍用 `TX_GUILD_BOUNTY_PAYOUT`，照常判获取封禁。2026-12-19 起 scene 另校验本金退还的包恰好一条货币、不带物品（与帮徽退款同一道包校验；guild 两处都只装银两），分析见 [fair-monetization-v2-asset-seams.md](../design/fair-monetization-v2-asset-seams.md) §5.4 的 F5。
- **帮战窗口**：关着时收到 `WAR_UPDATED` 只记「总览已过时」，下次打开重拉；结算按攻守两方各推一次 `WAR_UPDATED`。

**按规则不补的结局**（不是缺陷，提示照常给）：获取封禁期间被拒的帮战奖励与赏金按封禁规则作废；溢出或配置坏导致的被拒由 scene 记 ERROR，转人工；玩家离线超过 180 天的未决指令由全局放弃策略收尾。托管与帮徽买断的扣款包都只有一种货币，scene 扣款在改动之前全部预检、唯一一笔扣不成时什么也没改（回 RETRY），所以「只扣到一部分」在正常路径上走不到，只可能来自人工终结；万一出现，追杀令照样作废并提示发布人，扣掉的部分随人工流程处理。

### 4. 水平扩展

提示只从终结这一行的那个 guild 副本发出：终结是 `status = PENDING` 的条件更新，一行只有一个赢家，推送至多一次；不新增状态、锁或副本间协调。推送走既有的 gate 命令通道，摘要写核心 Redis。客户端提示只看推送类型与 target 是否本人，不依赖推送先后。

### 5. 执行步骤（已完成的代码，待 Gemini 生成、编译、跑测）

1. 协议：`proto/guild/guild.proto` 推送类型 17～20；`proto/common/rollback/transaction_log.proto` 交易类型 63；`proto/guild/guild_db.proto` 注释。
2. C++：`gain_block_service.h`（63 不算获取）、`asset_op_system.cpp`（`GUILD_CREDIT` 放行 63，每流白名单上限 4 → 5）、`asset_op_system_test.cpp`（`BountyRefundOfOwnEscrowIgnoresCurrencyGainBlock`）。
3. Go guild：`economy_logic.go`、`war_logic.go`、`guild_emblem_logic.go`、`push.go`、`data/asset_store.go`、`data/war_repo.go` 与对应单测（清单见 05-economy §5.30.1「测试」）。
4. 客户端：`GuildClient.cs`、`GuildWarClient.cs`、`GuildUiRoot.cs`、`GuildWarWindow.cs`，EditMode `GuildUiTests.cs`、`GuildWarClientAndUiTests.cs`；三句新文案待导表。
5. Java 版：同口径对齐，记入 Java 仓 `PARITY.md` 待做。

### 6. 给 Gemini 的验证

1. `pwsh -File tools/scripts/dev_tools.ps1 -Command proto-gen-run`，重编 scene 与 guild。
2. C++：构建后跑 `asset_op_system_test`（新增用例与全部既有用例）。
3. Go：`cd go/guild; go build ./...; go vet ./...; go test ./internal/logic/... -count=1`；`go test ./internal/data/... -count=1`（需要 `GUILD_TEST_MYSQL_DSN`，新增 `TestPostBountyEscrowFinalizeSettlesTheBounty`，退款按交易类型断言的既有用例）。
4. 客户端：`tools/gen_proto.ps1`、`tools/gen_messageids.ps1`、`pwsh -File tools/run_localization_extractor.ps1 --apply` 并补三句英文（「帮会徽记买断未成交，灵石未扣除，可重新买断。」→ "Guild emblem purchase did not go through. No Spirit Stones were deducted; you can buy it again."；「追杀令赏金扣款未成功，追杀令已作废。」→ "The bounty escrow could not be collected; the bounty has been voided."；「奖励发放异常，未能全部到账，请联系客服处理。」→ "Reward delivery failed or was incomplete. Please contact customer support."），再跑 `tools/client_compile_check.ps1` 与 EditMode 两个测试类。
5. `python tools/scripts/check_log_text_english.py`。

## 灵脉易主与追杀令播报（2026-12-07）

> 在 Opus 5.5 上写（AGENTS §10.3 要求写代码用 Fable 5.2 Max，本次未满足），建议之后用 Fable 5.2 Max 独立复核。编译、生成与单测都没有运行记录，交 Gemini（见本节第 9 步）。

### 1. 需求

- 协议早就有 `GUILD_WAR_ALERT_KIND_LEYLINE_CAPTURED = 2`（灵脉易主）与 `GUILD_WAR_ALERT_KIND_BOUNTY_RESOLVED = 4`（追杀令结案），客户端也有横幅文案，但服务端从来没发过。
- 策划依据（[guild-play-v2.md](guild-play-v2.md)）：灵脉破旗易主要让攻守两帮第一时间知道；追杀成功「全帮播报雪耻」；被追杀者「成功击退追杀者……并全帮播报」；反杀够撕单数的不同追兵撕单。
- 完成标准：在对的时间推给对的人；Kafka 重投不重复播；不连库的单测；客户端文案与字段对得上；设计落盘。

### 2. 动手时查到的问题（全部当场修，不留到以后）

| # | 问题 | 后果 | 处理 |
|---|---|---|---|
| 1 | 破旗却占不了（攻方帮已占着别座，每帮限占 1 座不兼并）时，灵脉回归无主。原协议只有「易主」一种，客户端文案是「攻占了」 | 照原样发会把「回归无主」说成「被某帮攻占」 | 新增 `LEYLINE_RETURNED_UNOWNED = 9` |
| 2 | `BOUNTY_RESOLVED` 只有一种，客户端分不清是追兵雪耻还是目标撕单 | 文案只能写含糊的「追杀令已结案」 | 新增 `GuildWarAlertS2C.bounty_status = 17`（COMPLETED / TORN_BY_TARGET） |
| 3 | 策划写了单次反杀「全帮播报」，代码没有 | 反杀博弈的高光时刻没人知道 | 新增 `BOUNTY_COUNTER_KILL = 10` 与 `counter_kills = 18`、`counter_kill_tear = 19` |
| 4 | 解散帮会释放灵脉在解散事务**提交之后**另跑两条自动提交语句，错误用 `_ =` 丢弃；结算破旗时也不看攻方帮还在不在 | ①两条语句之间进程崩溃或语句失败，灵脉永远插着一个已不存在的帮的旗；②解散提交、释放跑完之后，一场开战更早的结算才提交，把灵脉判给已解散的帮，同样永久插旗（还会播一条「某帮攻占」） | 释放灵脉、删守旗快照挪进解散事务（锁序 13、14）；结算破旗时第 1 步锁攻方帮会行复核「攻方帮还在不在」，算旗势时攻方帮已解散则破旗回归无主（见第 5 节） |
| 5 | 发追杀令回包的 `counter_kills_to_tear` 写死默认值，结算与总览用的是配表值 | 配表改了撕单数，发单界面显示的撕单数与实际不符 | 抽出 `war.CounterKillTearOf(rule)`，回包与结算同一口径 |
| 6 | 客户端横幅同一时刻只显示一条，新的直接顶掉正在显示的；同一局结算会连着到两三条播报（连胜终结 + 易主 + 追杀令结案） | 前面的播报一闪而过，等于漏看 | 横幅改为有界队列逐条显示（第 3 节末） |
| 7 | 客户端收到改变帮战局面的播报不刷新总览；服务端的 `WAR_UPDATED` 只发给本局参战人，播报却发给整帮 | 没参战的帮众看到「灵脉易主」横幅，帮战页还是旧主人；宿敌战书、开战、收官本来就只有播报、没有 `WAR_UPDATED`，目标帮缓存的总览里看不到战书，要手动点刷新 | 收到这几类播报与 `WAR_UPDATED` 同样处理（第 3 节末） |
| 8 | `proto/guild/guild.proto` 里 `TORN_BY_TARGET` 的注释写死「反杀 2 人」 | 撕单数其实是配表 `GuildWarRule.bounty_counter_kill_tear`（未填默认 2），读协议的人会被误导 | 注释改为指向配表 |

### 3. 收件人、时点与字段

| 种类 | 什么时候发 | 推给谁 | 字段 |
|---|---|---|---|
| `LEYLINE_CAPTURED = 2` | 结算提交后，本局把灵脉判给攻方帮（原属别帮或无主） | 攻方帮、原占领帮此刻的全体成员（原来无主就只有攻方帮） | `leyline_id`、`scene_config_id`、`attacker_guild_name`、`defender_guild_name`（原来无主不填：守方是灵脉守卫，不是帮）、`battle_id` |
| `LEYLINE_RETURNED_UNOWNED = 9` | 结算提交后，本局破旗但攻方帮占不了（已占别座，或开战后已解散），灵脉回归无主 | 攻方帮、原占领帮 | 同上（原来一定有主，`defender_guild_name` 一定有） |
| `BOUNTY_RESOLVED = 4` | 结算提交后，本局把追杀令结了案：追杀成功销单（COMPLETED）或目标反杀够数撕单（TORN_BY_TARGET） | 发单帮、本局追兵帮、目标帮 | `bounty_id`、`battle_id`、`bounty_status`、`actor_name` = 本局追兵、`target_name` = 追杀目标、`attacker_guild_name` / `defender_guild_name` = 两人所在帮、`reward_silver`（COMPLETED：追兵领走的赏金；TORN：目标拿走的那一半，另一半退发布方） |
| `BOUNTY_COUNTER_KILL = 10` | 结算提交后，目标反杀了一名（与上一名不同的）追兵、还没到撕单数，追杀令仍挂单 | 同上 | 同上（不填 `bounty_status` 与 `reward_silver`），加 `counter_kills`（含本局的累计数）、`counter_kill_tear`（撕单所需数，与本局判定用的是同一个配表值） |

不播的情形：只扣 / 回旗势、护盾期内、灵脉守卫被已占别座的帮打破（仍是无主，主人没变）、本局没挂追杀令、同一名追兵再被反杀（反杀数不加）、领赏人当日领满而整笔不转移。

旗势只在本局防守帮就是灵脉此刻的主人时才变（r2-gw#1），锁内再按 `BasisHolds` 复核，所以「原占领帮」就是本局防守帮，`defender_guild_name` 取对局摘要里的守方帮名不会张冠李戴。

收件以帮为单位：帮号去重、0 跳过，成员表读帮会缓存（Redis，miss 回源 MySQL），在线才推（推送层统一处理）。播报只是提示，事实以库为准：离线的人、推送丢了的人，打开帮战页拉总览就看到结果。

**客户端（`mmorpg-client`）**：

- 快照 `GuildWarAlertSnapshot` 带上 `BountyStatus`、`CounterKills`、`CounterKillTear`。
- 文案（`GuildWarText.FormatAlert`）：种类 2 沿用原句「【攻方帮】攻占了【灵脉】！」；种类 9「【攻方帮】击溃了【原占领帮】镇守的【灵脉】大旗，灵脉回归无主！」；种类 4 按 `BountyStatus` 分两句——COMPLETED「【追兵帮】追兵 追杀【目标帮】目标 得手，追杀令销单，赏金 N 银两归追兵！」、TORN_BY_TARGET「【目标帮】目标 连续反杀追兵，撕毁追杀令，夺走一半赏金 N 银两！」，没带结局退回原来的笼统句；种类 10「【目标帮】目标 反杀了【追兵帮】的追兵 追兵名！不同追兵反杀 k/n，满数即撕毁追杀令。」。种类 9、10 用追杀 / 攻城同一套横幅底图，种类 10 与追杀类一样带「查看追杀」。
- 横幅队列（`GuildWarWindow`）：一条在展示、至多 4 条排队，后到的不顶掉正在展示的；点「忽略」、点横幅上的动作或 6 秒到时都收起当前这条并接着展示下一条；积压超限丢最早排队的那条（横幅只是提醒，总览与状态栏照样刷到最新局面）；换角色、窗口销毁时连排队的一起清掉（`ClearAlerts`），旧角色的播报不留给新角色看。
- 总览刷新（`GuildUiRoot`）：种类 2、9、4、10、5、6、7、8 说明局面变了（`GuildWarAlertSnapshot.ChangesWarOverview`），与 `WAR_UPDATED` 走同一处理——记「总览已过时」，帮战窗口开着或身在野外帮战图时立即重拉，否则下次打开时重拉；正在拉的那次不重复发。种类 1（踢馆预警，开战时发）与 3（追兵逼近）只是提醒，局面没变，不重拉。同一局的几条播报加 `WAR_UPDATED` 最多触发一次在途请求。

### 4. 判据与幂等：只看「这一次提交的结果」

- 灵脉：用结算事务第 4 步在行锁内复核过、原样写回的那份 `BannerDelta`（`OwnerAfter != OwnerBefore` 才播；`CapturedByWinner` 决定是攻占还是回归无主）。
- 追杀令：用第 7 步锁内重算、与第 0 步计划相等之后写回的去向（`SettleWarBattleOutput.BountyResolution`，连同发单帮 `BountyIssuerGuildID`）。不在提交之后再读一次追杀令：那时读到的可能是之后别的事务（到期收尾、另一局）改过的状态，不等于这一次提交的结果。
- 重复：`guild_war_battle` 主键是一局一行的幂等闸门。Kafka 重投在结算入口的「已结算」预查处返回，走不到提交后的播报；两个副本在再均衡期间同时消费同一局时，后提交的那个在第 4 / 7 步复核不符（`ErrWarSettleStale`）或第 8 步插对局行撞主键，整笔回滚，同样不播。所以同一局的每种播报至多发一次。
- 1213 死锁重跑：`out` 在事务闭包开头整体重置，重跑不会带着上一轮的去向。
- 至多一次：提交成功、推送之前进程崩溃，这条播报就没了——与全部帮会推送同一纪律（推送只在提交之后、至多一次、异步、不影响 RPC 结果）。没有做成至少一次，理由见第 7 节。

### 5. 解散与破旗占灵脉（问题 4）的修法

不变量：**把灵脉判给某帮（`owner_guild_id` 写成 G）的写者，都先持有 G 的 `guild` 行锁。** 写者只有帮战结算破旗。

- 结算 `SettleWarBattle` 第 1 步：本局破旗（`BannerDelta.BrokeBanner`）时，攻方帮会行即便不加资金也入锁集（锁序位置 1，主键点锁，与别的帮会行一起按 guild_id 升序）。锁内读到的「帮会行在不在」与算旗势时的 `BannerDelta.AttackerGuildGone` 不一致 → `ErrWarSettleStale`，整笔重读重算。
- 算旗势（logic）：`WarRepo.GuildRowExists` 普通读 MySQL 的帮会行（不读缓存：解散提交后的缓存失效可能落后），作为 `war.ApplyBannerImpact` 的新参数 `attackerGuildGone`；攻方帮已解散时破旗与「已占别座」同样回归无主。破旗首功的银两照发给攻方首人（个人奖励，人还在）；首功帮会资金因帮会行已不在，第 1 步不入账。帮会行删了不会复活（永久 ID 不复用），所以重算必然收敛，不会在 3 次有界重试里来回打转。
- 解散事务（`DisbandGuild` 与删角收尾共用的 `disbandLockedGuild`）：在删历练对局之后、删 `guild` 行之前调用 `releaseGuildWarHoldingsTx`——普通读本帮占着的灵脉候选 → 按主键 `(zone_id, leyline_id)` 升序逐行点锁 → 锁内复核主人仍是本帮再点改（主人、护盾清零）；守旗快照普通读本帮槽位 → 按主键 `(guild_id, slot_index)` 升序逐行点删。候选集完整：本事务一直持有本帮 `guild` 行锁，按不变量不会有新的灵脉判给本帮；事务是 READ COMMITTED，拿锁之后的普通读看得见此前已提交的全部占领。守旗快照的写者第一把锁是本帮成员行，本事务已锁住并删了全体成员行。
- 两边在攻方帮会行上串行：结算先拿到锁 → 结算先提交，解散随后在同一事务里把这座灵脉释放；解散先拿到锁 → 解散提交后结算第 1 步读到帮会行没了，重算为回归无主。
- 无死锁：两类事务都按全序升序取锁（结算 G → M → Q → O → 灵脉 13 → …；解散 G → S → M → A → O → P → T → 灵脉 13 → 守旗 14 → 删同一行 G），解散等灵脉行时持锁的结算不会回头要解散持有的任何锁。
- 原先提交之后的两处 `CleanupGuildWarOnDisband` 调用（`guild_logic.go` 解散、`role_fence_purge.go` 删角收尾）连同该方法一起删除。

### 6. 水平扩展

- 播报只由提交成功的那个副本、在提交之后发出。谁是那个副本由 MySQL / TiDB 里的 `guild_war_battle` 主键唯一决定，副本之间不需要任何协调：不加分布式锁、不在 Redis 放去重键、不选主。
- guild 服务副本无状态：结算消费按 Kafka 分区（key = battle_id，业务实体 ID）分摊到各副本，帮会成员表读现有的 Redis Cluster 帮会缓存（按帮会 id 分槽），按 CPU 加减副本即可；再均衡期间的重复消费由主键闸门挡住。
- 推送走现有的 Kafka gate 定向命令（按玩家投递到其所在 gate），每条播报的扇出 = 至多 3 个帮的成员数，有帮会人数上限兜底，与副本数无关；不新建全区扇出通道。
- 客户端重拉总览的请求量：一次播报最多让收件帮的在线成员各拉一次总览，且只有窗口开着或身在野外帮战图的人当场拉，其余人记过时、打开窗口时才拉；同一局的几条推送在客户端合并成至多一次在途请求。
- 数据库成本：破旗那一局多锁一行攻方帮会行（主键点锁）；解散事务多点锁至多 1 座灵脉（每帮限占 1 座）与守旗槽位行。不新增表、不新增索引。
- 不新增指标；`player_id` 只进日志，不进指标 label。

### 7. 没选的做法

- **灵脉易主全区广播**（世界频道 / 全服广播）：策划只要求攻守两帮第一时间知道；全区广播要新建按区在线名单的扇出通道，还会刷屏。只推相关帮，不设计新扇出。
- **只推 `WAR_UPDATED` 让客户端拉总览自己比对**：客户端分不清易主、回归无主还是结案原因，横幅文案做不出来；仍保留 `WAR_UPDATED` 给参战人刷新数据。
- **把 `WAR_UPDATED` 扩到整帮来解决问题 7**：`WAR_UPDATED` 的口径是「本局参战人的数据变了」，改成整帮会让每一局普通对局都让两帮全员重拉；客户端收到「局面变了」的播报才重拉，请求量只跟着这些少见的事件走。
- **提交之后再读一次追杀令决定播什么**：读到的不一定是这一次提交的结果（第 4 节）。
- **「回归无主」用一个布尔字段挂在 `LEYLINE_CAPTURED` 上**：同一种类两种语义，客户端分支更容易写错；新枚举值向后兼容（旧客户端忽略未知种类）。
- **单次反杀复用 `BOUNTY_RESOLVED` + ACTIVE 状态**：名不副实，「结案」播报里出现「仍在悬赏」。
- **播报做成至少一次**（outbox 表 + 投递者，或在幂等行上记「已播」再补发）：播报是非关键提示，事实在库里、客户端拉总览可见；为它加一张 outbox 表与一个投递循环，成本与收益不匹配，补发还会在玩家已经看过总览之后再弹一次过时横幅。
- **解散竞态用「提交后重试释放」或「后台巡检扫孤儿灵脉」**：仍有窗口、只是最终一致；同事务释放 + 破旗锁攻方帮会行是强一致、最标准的做法。
- **客户端横幅叠成多条同时显示，或按种类排优先级插队**：屏幕顶部一次只放得下一条；有界先进先出加「忽略即下一条」已经够用，优先级规则要另定、还会让顺序难以预期。
- **客户端轮询总览**：浪费且有延迟；收到局面类播报时标记过时再重拉即可。

### 8. 执行步骤（已完成的代码，待 Gemini 生成、编译、跑测）

1. `proto/guild/guild.proto`：种类 9、10，字段 17、18、19，`TORN_BY_TARGET` 注释（客户端可见，跑 `proto-gen-run` 并同步客户端生成）。
2. `go/guild/internal/war/rules.go`：`BannerDelta.AttackerGuildGone`、`ApplyBannerImpact` 新参数 `attackerGuildGone`、`CounterKillTearOf`。
3. `go/guild/internal/data/war_repo.go`：`SettleWarBattleOutput.BountyResolution / BountyIssuerGuildID`（第 7 步写回）；第 1 步破旗锁攻方帮会行复核；`GuildRowExists`；`releaseGuildWarHoldingsTx`；删 `CleanupGuildWarOnDisband`。`guild_manage_repo.go` 解散事务调用释放；`tables.go` 锁序注释写明灵脉不变量。
4. `go/guild/internal/logic/war_logic.go`：算旗势前读攻方帮会行；提交后 `leylineOwnerChangeAlert` / `bountyOutcomeAlert` / `notifyWarAlertToGuilds`；发单回包撕单数取配表。`guild_logic.go`、`role_fence_purge.go` 删提交后的清理调用。
5. 服务端单测：`internal/logic/war_alert_test.go`（不连库：两个播报构造函数按 `war.ApplyBannerImpact` / `war.ResolveBounty` 真算、帮号去重推一次）；`internal/war/rules_test.go`（攻方帮已解散破旗回归无主）；`internal/data/war_repo_test.go`（连库：结算写回的追杀令去向、解散后的结算回冲突并重算为回归无主、解散同事务释放灵脉与守旗）。
6. 客户端：`Assets/Scripts/Game/Guild/GuildWarModels.cs`（快照三字段、`ChangesWarOverview`、四句新文案）、`Assets/Scripts/UI/Ugui/Guild/GuildWarWindow.cs`（横幅队列、`ClearAlerts`、追杀类横幅含种类 10）、`Assets/Scripts/UI/Ugui/Guild/GuildUiRoot.cs`（订阅 `AlertReceived`，绑定 / 解绑三处成对；换角色改调 `ClearAlerts`）；EditMode `Assets/Tests/EditMode/Guild/GuildWarClientAndUiTests.cs`（既有「新的顶掉旧的」断言改为排队；新增文案与字段、局面类判定、队列三条用例）。
7. 文档：本节、`guild-play-v2.md` 对应条目旁注、`docs/PROGRESS.md`、Java 仓 `PARITY.md` 待做。

### 9. 给 Gemini 的验证

1. `pwsh -File tools/scripts/dev_tools.ps1 -Command proto-gen-run`，重编 guild。
2. Go：`cd go/guild; gofmt -l ./internal; go build ./...; go vet ./...; go test ./internal/war/... ./internal/logic/... -count=1`；连库 `go test ./internal/data/... -count=1`（需要 `GUILD_TEST_MYSQL_DSN`；解散事务改了，`TestDisband*` 全部要过，结算与到期收尾看 `TestSettleWarBattle*`、`TestExpireBounty*`）。`gofmt -l` 列出的若只是本次之前就有的对齐差异，不在本任务范围。
3. 客户端：`tools/gen_proto.ps1`、`tools/gen_messageids.ps1`、`pwsh -File tools/run_localization_extractor.ps1 -Apply`（脚本参数是 PowerShell 开关 `-Apply`），四句新文案的英文（占位符序号按提取后模板里的顺序）：
   - 「【{0}】击溃了【{1}】镇守的【{2}】大旗，灵脉回归无主！」→ "[{0}] broke [{1}]'s banner at [{2}]. The leyline is unowned again!"
   - 「【{0}】{1} 追杀【{2}】{3} 得手，追杀令销单，赏金 {4} 银两归追兵！」→ "[{0}] {1} hunted down [{2}] {3}! Bounty Order closed; the hunter claims {4} Silver!"
   - 「【{0}】{1} 连续反杀追兵，撕毁追杀令，夺走一半赏金 {2} 银两！」→ "[{0}] {1} fought off the hunters and tore up the Bounty Order, taking half the bounty: {2} Silver!"
   - 「【{0}】{1} 反杀了【{2}】的追兵 {3}！不同追兵反杀 {4}/{5}，满数即撕毁追杀令。」→ "[{0}] {1} struck down [{2}]'s hunter {3}! Different hunters defeated: {4}/{5}. Reach the total to tear up the Bounty Order."
   
   再跑 `tools/client_compile_check.ps1` 与 EditMode `GuildWarClientAndUiTests`。
4. `python tools/scripts/check_log_text_english.py`。

### 10. 独立复核（2026-12-18，Fable 5.2 Max；改动未编译、未运行）

本节的代码 12-07 在 Opus 5.5 上写成，PROGRESS 里标了要用最高档模型独立复核。12-18 按当前代码（不是旧 diff）重读了结算事务全文、到期收尾、解散事务、提交后的播报与客户端对种类 9 / 10 的处理。

**成立、不改的**

- 解散与破旗占灵脉（第 5 节）：把灵脉判给某帮的写者只有结算破旗，它先锁攻方帮会行并复核「帮会行在不在」与算旗势时一致；解散从头到尾持同一行锁、在同一事务里释放。两种先后都收敛：解散先提交，结算锁内读到帮会行没了，回 `ErrWarSettleStale` 重算成回归无主；结算先提交，解散在 READ COMMITTED 下读得到新主人并释放。
- 每帮限占一座：结算第 4 步锁住本区全部灵脉之后用 `FindLeylineBasis` 复核「攻方是否已占别的灵脉」，两场同时破旗的结算在这把锁上排队，后到的那场基准不符、重算。
- 播报判据（第 4 节）：只用本次提交写回的 `BannerDelta` 与 `BountyResolution`，不在提交之后再读。重投在「已结算」预查处返回；两个副本同时结算同一局，后提交的在第 4 / 7 步复核不符或第 8 步撞对局行主键，整笔回滚，不播。
- 追杀令结案：第 7 步点锁之后按锁内的行重算一次去向，与第 0 步计划逐字段相同才写；到期收尾（`ExpireBounty`）在同一行上串行，状态复核挡住重复退款。
- 指令号每次尝试现发，回滚即作废；待入账行与指令二选一，在同一事务里落定。
- 提交之后进程崩溃只丢提示：指令行带租约，由资产重投循环接手。租约按对局结束时刻算，消费滞后时当场投递与循环可能各投一次，scene 按 seq 幂等、终结 CAS 一行只有一个赢家，不会重复入账。
- 客户端：种类 9（回归无主）、10（单次反杀）有文案，并触发总览重拉（`ChangesWarOverview`）；横幅是有界队列。

**查出并当场修的一处：结算第 5、6 步在本周进度行上丢更新，两方帮的行还按攻守次序取锁**

- 问题。`guild_war_weekly_progress` 一帮一周一行，放帮会周战功、分红池份数、功臣榜前两名。第 6 步给每名入账的人调 `updateWeeklyMvpTx`：普通读整行 → 改功臣榜 → 全列写回。第 5 步原先只在「这一方加了战功或赢了」时才锁这一行，一方既没加战功也没赢（全员逃跑、没过防挂机门槛）时在取锁之前就返回。这一方只要有人本周战功大于 0 且在功臣榜上（或够上榜），第 6 步就拿没锁住时读到的整行写回去。
- 后果。并发事务先持有这一行、后提交时，它加的数被旧值盖掉：另一局结算加的帮会周战功丢失（影响周里程碑宝箱），`ClaimDividend` 加的分红池份数丢失（灵脉上的分红累计已经推进、不会再产出这几份，还没领的成员都领不到）。READ COMMITTED 下窗口是对方事务从取锁到提交的整段时间。不在任何 `ErrWarSettleStale` 的基准里，事后复核发现不了。
- 另一处同源的问题。两方帮的本周行原先按「先攻方、后守方」取锁，甲打乙与乙打甲两局同时结算时各持一行等对方，靠 1213 整事务重跑收场；第 6 步按入账人的 player_id 次序碰两方帮的行，次序同样不定。
- 修法（`go/guild/internal/data/war_repo.go`）：
  1. 第 5 步对两方帮的本周行一律先 `FOR UPDATE`（缺行先建），没加战功也没赢的一方锁住之后不写。
  2. 两方按 guild_id 升序走（同一张表里的行序，与第 1、2 步同理）；无主灵脉的守方帮号是 0，直接跳过。
  3. `updateWeeklyMvpTx` 的注释写明前置条件：调用方已在本事务里锁住这一行。入账人的帮会号只会是本局的攻方帮或守方帮（logic 的 `appendSide` 按对局上下文填），所以第 6 步碰到的行都已在第 5 步锁住，不再新取锁。
- 没选的做法：
  - 把 `updateWeeklyMvpTx` 里的读改成 `FOR UPDATE`：堵得住丢更新，但取锁挪到了个人态（锁序 16）之后回头取周进度（锁序 15），行序还跟着 player_id 走，两头都不合全序。
  - 写回改成只更新功臣榜四列：盖不掉别的列了，但功臣榜自己的「读、改、写」仍没有锁，两局同时改同一帮的榜会互相覆盖。锁行一次解决两件事，改动也最小。
  - 把周进度行加进 `ErrWarSettleStale` 的基准：这一行每局都在变，加进去等于同一帮的结算互相打回重算。
- 代价：输且没战功的一方多一次主键点锁；这一方本周还没有行时会建一行全 0 的行（读者把缺行与全 0 同等对待，每帮每周至多一行）。同一帮的结算与领分红本来就在这一行上排队，不新增争用面。
- 水平扩展：只靠行锁，不看副本内存，与副本数无关。
- 用例（真库，`GUILD_TEST_MYSQL_DSN` 未设即跳过，跳过不算通过）：`internal/data/war_repo_test.go` 的 `TestSettleWarBattle_LoserWithoutMeritKeepsConcurrentProgressWrites`。另一个连接持着目标帮的本周行、加了战功与分红池不提交；结算跑到这一行上等锁；对方提交后断言两处修改都还在、功臣榜不变、对局行一行。修复之前这条用例稳定失败（帮会战功被写回旧值）。
- 给 Gemini：`cd go/guild; gofmt -l ./internal/data; go build ./...; go vet ./...`；连库 `go test ./internal/data/... -run "TestSettleWarBattle|TestClaimDividend|TestExpireBounty|TestDisband" -count=1`，其中新用例必须是 PASS 而不是 SKIP。红了把第一条报错原文交回 Claude Code。
- Java 版：待做，记在 Java 仓 `PARITY.md`「2026-12-18 独立复核」一条与 `docs/notes/todo_zh.md`。

## 帮战奖励数值对齐策划表（2026-12-07）

> 在 Opus 5.5 上写（AGENTS §10.3 要求写代码用 Fable 5.2 Max，本次未满足），建议之后用 Fable 5.2 Max 独立复核。只跑过 `gofmt`；协议生成、编译、单测都没有运行记录，交 Gemini（见第 9 节）。

### 1. 需求与取舍依据

- 数值依据是 [guild-play-v2.md](guild-play-v2.md)「第 2 层：每场即时战利品 + 连胜悬赏暴击」奖励表。代码原先的数值与口径和表对不上：终结连胜悬赏写成 5 / 8 连胜两档、数额翻倍；负 / 平不看防挂机门槛；破旗首功、追杀成功与反杀的帮贡 / 资金 / 战功没有发；守旗阵打输也给钱。
- 表在先、代码写偏了，所以按表改代码，不改表。表里没写清、代码必须定的口径（谁拿额外奖励、帮会资金按人还是按方、平局归哪档、逃跑怎么算）按「最不容易被刷、玩家最容易理解」定，写在第 2 节。
- 完成标准：数值与口径和表一致；并发结算、Kafka 重投、宕机重跑都不多发、不漏发；结算页按查看者本人展示；无库与连库单测；文档落盘。

### 2. 对齐后的数值与口径

| 情景 | 每人帮贡 / 银两 / 周战功 | 帮会资金（每方一份） | 谁拿 | 防刷 |
|---|---|---|---|---|
| 真人帮战胜 | 80 / 3,000 / 30 | 400 | 胜方每名没逃跑的参战者 | 同对手递减 |
| 真人帮战负或平 | 35 / 1,200 / 12 | 150 | 负 / 平方过了防挂机门槛、没逃跑的参战者 | 防挂机门槛 + 同对手递减 |
| 踢守旗阵 / 灵脉守卫胜 | 40 / 1,500 / 12 | 150 | 攻方每名没逃跑的参战者 | 同一座守旗阵 30 分钟内前 6 场全额，之后 50% / 20% / 0% |
| 踢守旗阵 / 灵脉守卫负 | 0 | 0 | — | 打 AI 输了不给，免得挂机送分 |
| 终结敌方连胜悬赏（3 / 5 / 8+） | 100 / 200 / 350 帮贡，3,000 / 6,000 / 10,000 银两，20 战功 | 200 | 胜方首人 | 被终结的连胜要来自 ≥ 2 名不同对手；AI 局不计连胜 |
| 破旗首功 | 120 / 5,000 / 50 | 800 | 胜方首人（打空的是**敌帮**战旗） | 每帮限占 1 座；无主灵脉的守卫旗不算 |
| 执行追杀成功 | 100 帮贡 + 全部托管银两 + 25 战功 | 200 | 猎手（攻方首人） | 每人每日领赏 5 次 |
| 反杀追兵（每一次计数的反杀，撕单那一次也算） | 80 / 3,000 / 20（撕单再加一半托管） | 150 | 追杀目标（守方首人） | 同上；同一名追兵连续输给目标只算一次反杀 |

- **基础奖励每人一份，帮会资金每方一份**：这一方至少有一人拿到基础奖励，才给这一方的帮入账基础资金；帮会周战功 = 这一方每人实际入账的战功之和（含额外奖励）。
- **逃跑的什么都不拿**（`BattleResultEvent.fled_player_ids`）；赢的一方照拿；**负 / 平要过防挂机门槛**：≥ 3 回合、本人或本人宝宝 ≥ 2 个手动回合、整场有非零有效战斗贡献，与 scene 的 660 材料、PVP 战斗银两同源（`war.EarnsBaseReward`，读战斗服终局前冻结的本人结算原件）。没有原件时负 / 平一律不给（判不了就不发）。
- **额外奖励只给胜方首人，而且他本人没逃跑**：终结连胜、破旗首功、追杀成功都是他打下来的；反杀奖励给目标（守方首人），同样要求本人没逃跑。额外奖励不吃同对手递减与金脉 / 宿敌倍率，各自另有防刷规则（上表最后一列）。
- **平局归「负 / 平」一档**：`BattleRewardInput` 去掉 `Draw` 字段，负与平同一档。
- **同对手递减**按本局两名首人（2026-12-24 起改成交手最多的那一对对手，见文末「参战名单规则」）在近 30 分钟里交过手的场数（谁攻谁守都算）：100% / 50% / 20% / 0%；宿敌约战期间前 3 场 100%、第 4 场 20%、之后 0%。数的是两帮之间双向的近期对局（见第 4 节）。
- **守旗阵递减**按「同一座守旗阵」计：同攻方帮、同守方帮（无主灵脉为 0）、同灵脉，且本局攻方首人（2026-12-24 起改成攻方里上场最多的那个人）打过的场次。
- **AI 局不碰连胜**（`PlayerSettlementCredit.ExcludedFromStreak`）：赢了不叠、输了不断。否则先踢 AI 把连胜刷高，再让熟人终结，就能套走最高档悬赏。
- **AI 守住了不给守旗帮任何东西**：守旗阵的守方是 AI 快照，结果里没有守方真人（battle 的 `BuildResult` 只遍历有路由的真人），守方没人拿基础奖励，所以不入资金；也不记「建帮首胜史记」（原先会记一条没有名字的史记）。
- **660 装备材料由 scene 发**（`EvaluateBattle`），guild 拿不到，`GetGuildWarBattleResultResponse` 的三项材料字段从来没填过：删除并 `reserved 7, 8, 9`；结算页改取客户端本局 `BattleEndS2C`（同一 `battle_id`）里的同名事实，没有就不显示这一行。
- **结局标记**（`bounty_outcome_tag`）：1 终结连胜、2 追杀成功、3 反杀、4 撕单、5 破旗首功。同局几项都有时后写的盖前面（破旗盖连胜，结算事务第 7 步写的追杀令去向盖前两项）；横幅数额（`jackpot_*`）是胜方首人这一局全部额外奖励的合计，新增 `jackpot_merit = 27` 记其中的战功。

### 3. 动手时查到的问题（全部当场修，不留到以后）

| # | 问题 | 后果 | 处理 |
|---|---|---|---|
| 1 | 数值与表不一致（悬赏档位与数额、各情景基础值） | 产出比策划多或少 | 按表改（第 2 节） |
| 2 | 负 / 平不看防挂机门槛，逃跑的人也拿 | 挂机送分、开局就逃也有钱 | `EarnsBaseReward` |
| 3 | 守旗阵打输也给钱；守旗阵没有递减 | 对着 AI 挂机刷 | 输了 0；同一座守旗阵 6 场后递减 |
| 4 | AI 局计连胜 | 刷连胜套悬赏 | `ExcludedFromStreak` |
| 5 | 追杀成功、反杀的帮贡 / 资金 / 战功没发，反杀 3,000 银两也没发 | 与表不符，反杀博弈没有回报 | `BountyHuntBonus` / `BountyCounterKillBonus`，在结算事务里随追杀令去向一起入账；反杀银两与托管份额合成一条领赏指令，占一次当日领赏次数 |
| 6 | 帮会资金每方照发，不看这一方有没有人真拿到基础奖励 | 挂机的一方也给帮里送资金 | 这一方有人拿到基础奖励才发 |
| 7 | 打空**无主灵脉的守卫旗**也给破旗首功 | 已占别座的帮对着同一座无主灵脉反复打空刷首功（打空后灵脉仍无主、旗势重置） | 只有打空敌帮战旗才给 |
| 8 | 终结连胜悬赏按事务外读到的连胜算，结算事务不复核 | 同一段连胜被并发的两局各终结一次，悬赏发两份 | `PlayerStateBasis`（第 4 节） |
| 9 | 同一对人的两局并发结算，谁也看不见对方 | 两局都按 100% 发，递减被绕过 | 同上 |
| 10 | 同对手递减只看攻方帮最近 20 场 | 帮里打得多时同一对人更早的交手被挤出去，递减失效 | 两帮之间双向的 30 分钟窗口查询 + 精确索引 |
| 11 | 约战比分在结算提交之后另记，错误被丢弃 | 宕机或出错时这一局不进比分，约战胜负算错 | 挪进结算事务第 9b 步，锁约战行复核仍在进行 |
| 12 | 约战惰性收官按事务外读到的比分定胜负 | 读完到写之间有一局计入了比分，胜负按旧比分定 | 收官的 UPDATE 以读到的比分为条件 |
| 13 | 约战一到点，打开帮战面板就立刻收官 | 约战结束前打完、结果还在 Kafka 路上的对局查不到进行中的约战，被当成非约战局：不进比分、不给 +25%，势均力敌时能翻转胜负 | 结算宽限 `FeudSettleGraceSec = 600`（第 4 节） |
| 14 | 加了宽限后，宽限内面板不显示约战，发战书按钮却还能点 | 点了被「已有约战」拒（库里的约战还没收官） | `feudPanelOf`：宽限内不展示约战条，发战书按钮冷却到收官时刻 |
| 15 | 查进行中约战出错时被忽略 | 数据库抖一下，这一局就按非约战局结算 | 返回错误，交 Kafka 重投 |
| 16 | AI 守住守旗阵时，给守旗帮发资金、记一条没有名字的建帮首胜史记 | 守旗帮躺着拿钱 | 守方没有真人入账就不给、不记 |
| 17 | 结算页把一方的数值与横幅给这一方所有人看 | 挂机的人看到自己「拿了」80 帮贡；不是首人的人看到破旗赏金 | 按查看者本人算（第 5 节） |
| 18 | `streak_after` 从来没填 | 结算页连胜层数永远是 0 | 填查看者此刻的连胜 |
| 19 | 结算页的材料三项从来没填 | 永远显示「+0 份」 | 删字段、改取 `BattleEndS2C`（第 2 节） |
| 20 | 破旗 / 追杀 / 反杀横幅文案写的数额与实际不符 | 玩家对不上账 | 改 5 条 `UiText`（第 5 节） |
| 21 | 结算后的帮贡变化同步漏了追杀令领赏人 | 领赏人帮贡显示是旧数 | `bumpSync` 带上他 |
| 22 | 作废（VOID）或未知终局会被当成平局结算 | 按约定到不了 match-results（Match 只发布 COMPLETE），万一到了就按平局发奖、记交锋与约战比分 | 只结算胜 / 负 / 平三种终局，其余打 ERROR 日志后跳过（与江湖恩怨、同道历练两个结果消费者同一口径） |
| 23 | 动到的几个 Go 文件原本就有 `gofmt` 对齐差异 | CI 的格式检查红 | 一并格式化 |

### 4. 一致性设计

**结算事务**（`WarRepo.SettleWarBattle`，步骤表见「帮战追杀令与灵脉结算的数据一致性定案」§0）在原有基础上：

- 第 0 步的追杀令计划多出 `Bonus`（追杀成功 / 反杀奖励）。第 1 步把奖励资金加给领赏人这一局所在的帮（成局时冻结的帮会号）；第 2 步把奖励帮贡并进领赏人这一局的入账；第 3 / 3b 步的领赏指令银两 = 托管份额 + 反杀银两（`PayoutSilver`），占一次当日领赏次数；第 5 / 6 步加奖励战功；第 7 步在锁内重算一遍，与计划逐字段相同才写。日上限已满的人这一局整笔不转移：追杀令原样保留、反杀数不加、奖励不发。
- **第 6 步复核首人个人态（`PlayerStateBasis`；2026-12-24 起复核全部参战者：递减改看每一对对手，只比首人会漏掉队友之间的互刷）**：事务外算奖励时读两方首人的个人态（保护截止、连胜数、连胜内不同对手数、上一名对手），再读近期对局算递减、按输方首人的连胜算悬赏。第 6 步锁住每人的个人态时逐项比对，不符回 `ErrWarSettleStale`、整笔重算。依据：每一局结算都会改参战者的保护截止（本局结束时刻 + 保护秒数）与连胜；比对不符就说明期间另一局涉及同一人的结算先提交了，它的对局行也已经提交，重算时一定看得见。这样同一段连胜不会被两局各终结一次，同一对人的两局也不会都按 100% 发。这几列只有结算写（其余写者都是「锁住 → 读 → 原样写回」），没有个人态行时两边都按全 0 记，跨周归零只动周战功与里程碑、不动这几列，所以不会误判。
- **第 9b 步计约战比分**（锁序位置 22，在对局 18、宿敌 19 之后，待入账 24 之前，全序单调）：点锁约战行，复核仍在进行、本局结束时刻没过约战结束时刻、交战的正是约战两帮，然后加胜场与两方帮本局实际入账的周战功（含追杀令奖励）。复核不过回冲突：结算按「约战进行中」给了 +25% 与免递减，约战已结束就该重算成非约战局。
- **约战收官**：`GetActiveOrPendingFeud` 惰性收官，收官的 UPDATE 带上读到的比分作条件，读后有结算计入了比分就不收、下次读再收。**到点后先留 10 分钟结算宽限**（`war.FeudSettleGraceSec`，流处理里的 allowed lateness）：宽限内库里的约战还没收官，约战结束前打完、宽限内结算到的对局照常计分；过了宽限才收官，更晚到的查不到进行中的约战，按非约战局结算。10 分钟的依据：结果消费者对同一条结果失败重试的退避 1 秒起翻倍、30 秒封顶，第 20 次失败（约 4–7.5 分钟）转死信；再加一次重平衡（kafka-go 默认会话超时 30 秒）。宽限盖住整条重试链，代价只是战报晚到几分钟。转了死信的结果已经不在正常路径上，人工重放时按非约战局结算；guild 全部副本停摆超过宽限、恢复后积压的约战期内对局可能晚于收官，也按非约战局结算 —— 这是固定宽限的语义边界，接受。
- **宽限内的面板**（`feudPanelOf`）：不再展示为进行中（新开的局不算约战，免得玩家以为还在计分），发战书按钮冷却到收官时刻（收官前 `IssueFeud` 认库里没结束的约战，会拒）。
- **发战书先锁两帮的帮会行（2026-12-22）**：「一个帮同时至多一封待应答或进行中的战书」是先查再插，还没有战书时没有行可锁，两个帮同时向同一个帮发战书会都写进去。`IssueFeud` 改成先按帮会号升序锁两帮的帮会行（锁序位置 1）再查，后到的一封查得到先提交的。用例 `war_feud_issue_test.go` 的 `TestIssueFeud_TwoChallengesAtOnceLeaveOne`（真库，没运行）。为什么查不到就锁不住，见[逻辑库水平扩展](../design/horizontal-scale-logical-db.md) §8.7「锁不存在的行等于没锁」。
- **有界重试必然收敛**：`ErrWarSettleStale` 表示期间另一笔涉及同一行的结算或解散已提交。进程内最多重算 3 次，仍冲突就把错误交给 Kafka 退避重投，不在进程里无限转。
- **1213 死锁重跑**：事务闭包每次开头把对局记录恢复成进事务时的原值（`baseRec`），重跑不会重复累加额外奖励。
- **幂等**：`guild_war_battle` 主键是一局一行的闸门，Kafka 重投在入口「已结算」处返回。

**同对手递减的查询**：`ListRecentBattlesBetweenGuilds` 用 `UNION ALL` 两个方向各查一次（攻 = A 守 = B，攻 = B 守 = A），每个方向至多 200 场，摘要里解析两名首人有没有分处两方；守旗阵递减用 `ListRecentSiegesOnGarrison`。新加组合索引 `(attacker_guild_id, defender_guild_id, finished_at_ms)`（`idx_guild_war_battle_2`），两帮之间的对局与同一座守旗阵的对局都只读这两帮之间的行；原来两个索引继续服务「本帮近期对局」。

### 5. 结算页（玩家视角）

- `viewWarBattleResult` 按查看者本人给数：参战者按参战名单定一方（战后换了帮也不变），没参战的按所在帮定一方、只看得到本帮这一局入账的资金；基础奖励只给参战且拿到了的人（没拿到的记在对局摘要 `nr` 里，显示 0）；额外奖励与横幅只给胜方首人，数额是他这一局全部额外奖励的合计；与这一局无关的人什么都看不到。
- `streak_after` 是查看者此刻的连胜层数。
- 材料一行取客户端本局 `BattleEndS2C`（只认同一 `battle_id` 的那份），没有就不显示。
- `UiText` 改 5 条（脚本 `tools/scripts/guild_war_reward_text_xlsx_patch.py`，先核旧文再写、写完回读）：0154 追杀成功、0155 反杀、0156 撕单、0157 破旗首功（帮贡与银两两个数）、0159 材料行（「含可交易」）；中英两列一起改。

### 6. 水平扩展

- guild 副本无状态，按 CPU 加减。结算消费按 Kafka 分区（key = battle_id）分摊到各副本；事实全部在 MySQL / TiDB：不加分布式锁、不在 Redis 放计数、不选主。
- 并发正确性只靠三样：行锁、锁内对事务外基准的逐项复核（灵脉快照、追杀令计划、首人个人态、约战状态）、冲突时整笔重算。两个副本同时结算涉及同一人 / 同一座灵脉 / 同一张追杀令 / 同一场约战的两局，后提交的那局一定复核不过、重算，不会多发。
- 每局结算多出的数据库成本：两名首人的个人态主键普通读；递减查询走新索引的两段范围读（守旗阵一段）；约战进行中时多一次约战行主键点锁。不新增表，不新增指标。

### 7. 没选的做法

- **按「每对玩家」建计数表做递减**：每局要写 n×m 行、要清理、多一个锁序位置；两帮窗口查询 + 精确索引已经够用。换帮重开递减与多开小号等价（递减本来就只管同一对人），真正兜底的是防挂机门槛与各额外奖励的防刷规则。每个方向至多读 200 场：要把同一对人更早的交手挤出窗口，得在 30 分钟里先打 200 场，而那些场本身也吃递减，不划算。
- **对近期对局做 `SELECT ... FOR UPDATE` 范围锁来串行同一对人的结算**：MySQL 会加间隙锁，与对局行的插入互相阻塞、容易死锁；TiDB 悲观事务的范围锁同样重。锁两名首人的个人态行再复核，已经把涉及同一人的结算串行化。
- **在 Redis 里做滑动窗口计数**：与结算事务不在同一个提交里，提交之后、写 Redis 之前宕机就少记一次；也多一处要扩容的状态。
- **结算页横幅把每一项额外奖励分行列出**（协议加 repeated 明细）：横幅只放得下一句话；给合计数加「后写的结局」标记已经够用，不加协议。
- **guild 自己填 660 材料三项**：要么结算时同步调 scene（事务内禁止 RPC，事务外调又多一条失败路径），要么在 guild 复制一份 660 规则（两处口径必然漂移）。客户端本来就收到同一局的 `BattleEndS2C`。
- **把宽限之后才到的约战期内对局也计入已收官的约战**：会改动已经播报过的胜负；宽限内收齐、宽限之后不改，结果只公布一次。
- **按结果消费水位收官**（确认约战结束前的结果都已消费完再收）：要跨 Kafka 分区汇总消费位点与事件时间，guild 没有这套设施；固定宽限已经盖住单条结果的整条重试链。
- **宽限内把约战照旧展示为进行中**（倒计时停在 0）：面板上的「立即开战」还在，玩家会以为新开的局也计分。
- **约战收官改成后台定时扫描**：惰性收官加宽限已经保证结果正确；收官播报跟着宽限过后第一个打开帮战面板的人发出，与原先一致。（2026-12-25 起，发战书时顺手收掉的、因帮会解散了结的也会播，见文末「灵脉分红改成后台入账」一节的约战部分。）
- **按全体参战者两两计递减**（不只首人）。**2026-12-24 已改成这样做**：整队开战之后，只看首人的话换个人当队长就能绕过递减；两方仍用同一个倍率，取最熟的那一对，所以下面担心的「倍率不同」不会出现。原先的理由：策划表按「对手对」计、奖励按方结算；首人对首人已经覆盖单挑与带队互刷，再细分会让同一方的人拿到不同倍率、结算页解释不清。
- **两帮串通循环刷破旗首功**（接受，不另加限制）：一轮要守方帮先占下灵脉（无主守卫旗势 600，踢阵胜每场扣 80，要 8 场），占下后 15 分钟护盾，攻方再用 5 场真人胜（每场扣 120）或 8 场踢阵胜打空；一轮只多出一份首功（120 帮贡 / 5,000 银两 / 800 资金 / 50 战功，约 1.5 场真人胜），十几场战斗换一份，不划算。数字是默认配置、非金脉时的值。

### 8. 执行步骤（已完成的代码，待 Gemini 生成、编译、跑测）

1. 协议：`proto/guild/guild_db.proto` 加 `GuildWarBattleRecord.jackpot_merit = 27`、组合索引 `attacker_guild_id,defender_guild_id,finished_at_ms`、字段语义注释；`proto/guild/guild.proto` 的 `GetGuildWarBattleResultResponse` 删材料三项并 `reserved 7, 8, 9`（客户端可见）。
2. `go/guild/internal/war/rules.go`：`BonusReward`、三项额外奖励常量、`EarnsBaseReward`、`SiegeDiminishPercent`、`StreakBountyJackpot` 三档、`ComputeSideReward` 新数值、`BattleRewardInput` 去掉 `Draw`、破旗首功只给敌帮战旗、`BountyResolution.Bonus` / `PayoutSilver`、`FeudSettleGraceSec` 与 `FeudSettleAtMs`。
3. `go/guild/internal/data/war_repo.go`：结算事务各步的追杀令奖励、`PlayerStateBasis` 复核、第 9b 步 `recordFeudBattleTx`（取代提交后另记的约战比分）、`jackpot_merit` 读写、`ListRecentBattlesBetweenGuilds` / `ListRecentSiegesOnGarrison`、AI 守住不记首胜史记、约战收官的比分条件与结算宽限（宽限内照实按进行中返回）。`tables.go` 锁序注释补约战一步。
4. `go/guild/internal/logic/war_logic.go`：`settleGuildWarResultOnce` 按第 2 节重写奖励计算（先读首人个人态，再读递减，再算奖励）；只结算三种终局；`viewWarBattleResult` 与结算页；`bumpSync` 带上领赏人；帮战面板的约战条与发战书冷却（`feudPanelOf`）。
5. 服务端单测：`internal/war/rules_test.go`（奖励表、防挂机门槛、守旗阵递减、悬赏三档、无主守卫旗不给首功、追杀 / 反杀奖励与 `PayoutSilver`）；`internal/logic/war_reward_view_test.go`（新文件，不连库：按查看者取值、递减计数）；`internal/logic/war_feud_panel_test.go`（新文件，不连库：宽限内的约战条与发战书冷却）；`internal/data/war_repo_test.go`（连库：追杀成功与撕单的奖励入账、反杀发奖并占领赏次数、领赏满额时反杀不计、AI 局不碰连胜与不记首胜、首人个人态冲突、约战比分同事务与复核、约战结算宽限、递减查询）。
6. 客户端（`mmorpg-client`）：`GuildWarModels.cs`（`HasMaterialFacts`、结算快照只取同一局的 `BattleEndS2C`）、`GuildWarClient.cs`（注入 `lastBattleEnd`）、`GuildUiRoot.cs`（接 `game.Battle?.LastBattleEnd`）、`GuildWarWindow.cs`（没有材料事实不显示材料行）、EditMode `GuildWarClientAndUiTests.cs`（同一局才取材料事实）。
7. 配表文案：`data/localization/UiText_Ui.xlsx` 5 行（第 5 节），脚本 `tools/scripts/guild_war_reward_text_xlsx_patch.py`。
8. 文档：本节；§0 结算事务步骤表的第 6 步与第 9b 步；[guild-play-v2.md](guild-play-v2.md) 第 2 层奖励表下的「代码口径」；`docs/PROGRESS.md`；Java 仓 `PARITY.md`（待做）。

### 9. 给 Gemini 的验证

1. `pwsh -File tools/scripts/dev_tools.ps1 -Command proto-gen-run`（`guild_db.proto` 字段 27 与新索引、`guild.proto` 的 reserved），重编 guild。开发库的 `guild_war_battle` 缺新索引时 schemamigrate 只报 Warning 不自动建：游戏未上线，清库重建，或手动 `ALTER TABLE guild_war_battle ADD INDEX idx_guild_war_battle_2 (attacker_guild_id, defender_guild_id, finished_at_ms)`；`jackpot_merit` 列由 schemamigrate 补。
2. Go：`cd go/guild; gofmt -l internal/war internal/data/war_repo.go internal/data/war_repo_test.go internal/data/tables.go internal/logic/war_logic.go internal/logic/war_reward_view_test.go internal/logic/war_feud_panel_test.go`（应无输出；`./internal` 下另有 14 个别的文件本来就没格式化，不在本次范围）；`go build ./...; go vet ./...; go test ./internal/war/... ./internal/logic/... -count=1`；连库 `go test ./internal/data/... -count=1 -run 'TestSettleWarBattle|TestExpireBounty|TestGetActiveOrPendingFeud|TestListRecentWarBattles|TestDisband'`（需要 `GUILD_TEST_MYSQL_DSN`），再全量跑一次 `./internal/data/...`。
3. 配表：`dev.bat gen`（`UiText_Ui.xlsx` 5 行）。
4. 客户端：`tools/gen_proto.ps1`、`tools/gen_messageids.ps1`、`tools/client_compile_check.ps1`，EditMode `GuildWarClientAndUiTests`。
5. `python tools/scripts/check_log_text_english.py`。

## 守旗阵按成员真实养成登记（2026-12-18）

> 状态：代码已写完（服务端 C++ / Go 与单测），未提交；协议生成、编译、单测与冒烟交给 Gemini，见第 9 节。客户端不用改。

### 1. 需求

[策划 §2.1 第 2 条「守旗阵登记」](guild-play-v2.md)要求：成员一键把自己**当前真实养成**存成守旗快照（复用 `PrepareBattle` 那一套快照构建，不冻结角色、不预留道具）；5 个槽位，单人刷新冷却 60 秒；帮主 / 长老可调整槽位优先序；`guild` 在开事务之前向 `scene` 取快照并限制大小；退帮 / 被踢在同一事务里移除守旗槽；开打时守方按托管自动出手，用本人选用的剧本或官方默认剧本；旧快照里失效的技能、法宝按 fail-safe 忽略，不阻塞踢馆（[§4 漏洞分析](guild-play-v2.md#四漏洞分析)）。

### 2. 动手时查到的问题（全部当场修，不留到以后）

| # | 问题 | 后果 | 修法 |
|---|---|---|---|
| 1 | 登记存的是写死公式的 60 级模板快照（职业 1，属性按等级套公式），外观、灵宠名、灵宠种类从没填过 | 守旗阵与成员真实养成无关；界面上「登记本人真实养成快照」（`UI_GUILD_0120`）名不副实 | 登记时由 `scene` 抓拍本人此刻的养成（新 RPC `CaptureGarrisonSnapshot`），展示列取自快照 |
| 2 | `action = 3`（置顶）没有实现，落进登记分支；未知取值也按登记处理；长老还能「替别人登记」 | 长老点「置顶」反而把对方的快照覆盖成模板、开始对方的冷却，槽位不动 | 三种操作分开实现；替别人登记与未知取值回 `kGuildNoPermission` |
| 3 | 退帮 / 被踢时在提交之后另跑一条删除守旗槽的语句，错误被丢弃 | 失败时离开的人照样替原帮守旗；他在新帮登记时，`player_id` 唯一键让 `ON DUPLICATE KEY UPDATE` 悄悄改写了**原帮**那一行 | 踢人、退帮事务里同一事务删他的槽位（`deleteGarrisonOfPlayerTx`） |
| 4 | 守旗阵为空时两人同时登记：读已有槽位的 `FOR UPDATE` 锁不住不存在的行（RC 没有间隙锁，TiDB 也没有），两人都选中 1 号槽 | 后提交的那条 `ON DUPLICATE KEY UPDATE` 把先登记的人整行覆盖，先登记的人却收到成功 | 守旗阵的全部写者先锁本帮 `guild` 行（第 3 节） |
| 5 | 冷却只在「已有槽位」时判 | 先下阵再登记就绕开冷却，每次都要 `scene` 现组快照 | 冷却按本人上一次登记判，与有没有槽位无关 |
| 6 | 攻旗开局读守旗阵出错时忽略错误 | 换成比守旗阵弱的灵脉守卫开打，削的是有守旗阵的帮的旗 | 读库失败回 `kGuildWarServiceBusy`，不开局 |
| 7 | 帮战总览读了最多四个帮的整份快照载荷，只为显示名字和数人数 | 真实快照一份几 KiB，读量白白放大 | 展示读只取展示列（`ListGarrisonSlots`），载荷只在开战时读（`ListGarrisonSnapshots`） |
| 8 | 引擎：守方灵宠带技能等级时被设成手动；守方的灵宠若已交易给进攻方或另一名守方，同一只灵宠出现两次，整局拒开；旧快照里装备效果或灵宠数据对不上，整局拒开 | 每回合等守方灵宠出指令等到超时；**两名成员先后带同一只灵宠登记，就能让本帮灵脉永远打不了**；改一次配表，所有守旗阵都打不了 | 只对托管快照放宽：灵宠一直托管；真人快照里已有的、或排在前面的守方已带上的灵宠，这份不上场；装备效果不合法就不带装备上阵；灵宠数据不合法就跳过这只。真人快照照旧严格拒绝 |
| 9 | 快照里的赛季号、周词缀是登记那一刻的 | 引擎只在全员快照周词缀一致时启用它，一份旧词缀让整局失去周词缀；旧赛季号让守方还能用上一季的赛季技能；引擎不查赛季印是不是这一季的 | `match` 组局时把守方的赛季号、周词缀换成进攻方这一刻的；登记时的赛季印不是本局赛季就不带 |
| 10 | `battle` 节点逐份比对快照里的配表指纹，enforce 模式下不一致就拒开 | 快照里存下的旧指纹会让配表更新之后的每一局攻旗都开不了 | 抓拍时清掉指纹，`match` 组局时再清一次 |
| 11 | 守方从来没有剧本：`resolveTeamScripts` 只从成局成员里取，守旗快照不在其中 | 策划承诺的「本人选用的剧本或官方默认剧本」没有兑现 | 守方按槽位顺序进 1 队，置顶的那位是选用者 |
| 12 | 帮战找玩家所在分线时写死了旧地图号 `1, 6, 3, 4`；2026-12-15～17 换图之后灵脉在 9000、34、23007（2026-12-25 删图后 3 号改在图 30） | 野外直打在灵脉上被当成普通野外：不削旗、不记灵脉；集成用例 `TestWarStartIntegrationFieldPlayerOnLeylineUsesTheTargetScene` 也会红 | 地图清单取 `war.AllLeylines` 加安全区主城（`warSceneConfigIDs`），换图时跟着走 |
| 13 | 策划文档与协议注释里的灵脉地图还写着八仙岛、碧渊水宫、月汐湾 | 读文档的人对不上代码 | 改成以 `AllLeylines` 为准，见第 8 节 |

### 3. 设计

**数据流**：客户端「登记本人」→ `guild.RegisterGuildWarGarrison(action = 1)` → 普通读冷却（冷却中直接回，不去 `scene`）→ 事务之外按 `player:{id}:location` 找到玩家所在的 `scene` 节点，调 `SceneNodeGrpc/CaptureGarrisonSnapshot` → 校验（快照是本人的、序列化后 ≤ 64 KiB）→ 事务入库 → 回本帮槽位列表。

**快照里有什么**：本人此刻的养成（属性、技能、首只出战灵宠、装备效果、外观、阵法），满血满蓝；不带路由、参战 buff、战斗道具、捕捉格、配表指纹；`ai_controlled = true`、`team_index = 1`。`scene` 侧只读：不挂 `InBattleComp`、不写战斗锁、不建道具预留。入口检查取 `PrepareBattle` 里与读快照有关的三项（封存、不在本节点、正在离开本节点），会话不在线由组快照本身拒绝；冻结、换图在途、重登认领这些只挡「进战斗」的检查不做。

**养成随登记，环境随开战**。登记时冻结的是养成；与这一局有关的环境由 `match` 组局时按开战这一刻改写（`garrisonDefenderSnapshots`）：

| 字段 | 处理 |
|---|---|
| `active_season_id`、`season_weekly_affix_id` | 取进攻方这一刻的备战快照 |
| `equipment_effects.season_seal` | 登记时的赛季不是本局赛季就不带；赛季印给的气血、防御加成在登记时已算进属性，随养成保留，刷新一次就按新赛季重算 |
| 路由、道具、捕捉格、参战 buff、配表指纹 | 清掉 |

**引擎只对托管快照放宽**（`turn_battle_engine.cpp` 的 `InitPlayers`、`InitPets`、`BuildPetActor`）：装备效果不合法就不带装备上阵（`InitializeEquipment` 校验不过时不改单位）；灵宠已在真人快照里，或已被排在前面的守方带上，这份不上场；灵宠数据不合法就跳过；守方灵宠一直托管。真人快照取自这一刻，对不上照旧拒绝开局。这正是策划 §4 漏洞分析里「非法条目按 fail-safe 忽略，不阻塞踢馆」的落地。

**剧本**：守方按槽位顺序进 1 队，置顶的那位是选用者：用他为这一模式选用的剧本，没选用就用官方绑定；攻旗不计分，玩家剧本可用（`resolveTeamScripts`）。

**三种操作与权限**（职位一律读锁住的 MySQL 成员行，不信缓存）：

| `action` | 谁能做 | 说明 |
|---|---|---|
| 1 登记 / 刷新 | 只能本人 | 冷却 60 秒（`GuildWarRule.garrison_refresh_cooldown_sec`），按本人上一次登记判；新登记占最小的空槽，刷新留在原槽 |
| 2 下阵 | 本人；帮主 / 长老可撤下他人 | 没有槽位按幂等成功；下阵不动冷却 |
| 3 置顶 | 帮主 / 长老（含置顶自己） | 目标移到当前占用的最小槽号，前面的槽按原顺序各后移一格；只在已占用的槽号之间轮换，空槽留在原处；没有槽位或已在最前按幂等成功 |

**一致性**：守旗阵的全部写者先持本帮 `guild` 行锁——登记 / 下阵 / 置顶（`war_repo.go`：G → M → 守旗阵 → 个人帮战状态）、踢人与退帮（`guild_manage_repo.go`：G → S → M → A → O → 删他的槽位）、解散（`releaseGuildWarHoldingsTx`）、删角收尾（持他所在帮的 G）。持锁之后的普通读就是本帮槽位全集，写只做完整主键点操作；不变量登记在 `go/guild/internal/data/tables.go`。置顶时主键 `(guild_id, slot_index)` 不能直接互换：目标先挪到临时槽号 0（槽号从 1 起，0 永远空着），前面的槽从后往前各后移，最后放回最小槽号（`garrisonPromoteMoves`）。冷却在锁住个人帮战状态行之后判，槽位已写也没关系，冷却未到整笔回滚。

**提示码**：`scene` 的拒绝原因原样回给客户端；此刻没有节点持有他（跨区落点在途、节点镜像还没同步）回 `kGuildBusyRetry`；其余抓拍故障与资产通道关着时回 `kGuildWarServiceBusy`；替别人登记、未知操作回 `kGuildNoPermission`。没有新增提示码，客户端不用改：它只用应答里的槽位列表，刷新冷却取自总览。

**装配**：抓拍复用资产通道的 `scene` 定位件（`AssetPipeline.SceneLocator`，同一份 etcd 节点镜像），不另起一套。资产通道关着时登记回 `kGuildWarServiceBusy`，攻旗照常能打（读已登记的快照，或打灵脉守卫）。

### 4. 水平扩展

- `guild` 照旧无状态，任何副本都能处理任何人的登记；抓拍是玩家所在 `scene` 节点上的一次同步只读，`scene` 不需要任何协调。
- 新增的锁只有本帮 `guild` 行一把；登记每人 60 秒至多一次，置顶 / 下阵是帮主长老的低频操作，与捐献等同帮写入排队的代价可忽略。
- 攻旗开局按主键前缀读本帮至多 5 行；总览不再读载荷。
- 载荷上限 64 KiB：一局攻旗至多带 3 份进 `match` 开局原件与建房请求，原件大小有上界。

### 5. 思想分析：值得留下的做法

1. **养成随登记，环境随开战**：存下来的快照把字段分成两类——属于这个人的（属性、技能、灵宠、装备）在登记时冻结；属于这一局的（赛季、周词缀、路由、配表指纹）在开战时按当前改写或清掉。
2. **托管的旧快照不许拦住整局**：真人快照取自这一刻，对不上就是编排或数据错误，照旧严格拒绝；托管快照可能是几天前的，对不上的那一部分丢掉，人照样上场。否则一份旧数据就能让一座灵脉永远打不了。
3. **一张表的全部写者先锁同一把锁**，持锁后的普通读就是全集，不靠范围锁（RC 与 TiDB 都没有间隙锁）。
4. **连带数据与成员行同一事务删**，不在提交之后「尽力补删」。
5. **写死的配置号跟着表走**：地图号取 `war.AllLeylines`，换图不用再找散落的常量。

### 6. 漏洞分析

| 风险 | 处理 |
|---|---|
| 连点登记，把 `scene` 当成组快照的打桩机 | 冷却先普通读，冷却中不去 `scene`；锁内再判一次 |
| 两名成员先后带同一只灵宠登记，或把灵宠交易给进攻方 | 托管快照里重号的灵宠不上场，真人快照优先 |
| 畸形或超大的快照 | 序列化后超过 64 KiB 按故障拒绝、不入库 |
| 定位错节点、拿回别人的快照 | 校验快照的玩家号必须是本人 |
| 长老撤下帮主的守旗、或成员越权置顶 | 撤下他人与置顶只认锁住的成员行里的帮主 / 长老；撤下不比对双方职位高低（守旗排兵是帮主长老的职权，与踢人不同） |
| 上线前留下的跨帮残留行 | 项目未上线，清库；残留会让新帮登记撞唯一键、按内部错误失败（fail-closed），不会悄悄改写别帮的行 |
| 资产通道关闭的环境 | 登记回 `kGuildWarServiceBusy`，攻旗不受影响；本地开发配置 `go/guild/etc/guild.yaml` 里资产通道是开的 |
| 赛季切换后守方带着上一季的赛季印 | 不带；赛季印给的属性加成随养成保留到下次刷新 |

### 7. 没选的做法

- **客户端向 `scene` 取快照再上传给 `guild`**：快照要签名，`guild` 还得验签；由 `guild` 在内网控制面直接取，快照不经客户端，不需要签名。
- **开战时再向 `scene` 抓拍守方**：守方本人可能离线，策划要求「零占用」，守旗阵本来就是为离线准备的。
- **加一个「优先级」列表示置顶**：槽号本身就是优先序，多一列就多一处要与槽号保持一致的状态。
- **开战时重新查守方的名字**：每局多一次 `data_service` 读；名字随下一次刷新更新已经够用。
- **只锁守旗阵自己的行（范围 `FOR UPDATE`）**：守旗阵为空时什么都锁不住，问题 4 就是这么来的。
- **在 `match` 里按新赛季重算赛季印的属性加成**：要把 `scene` 的属性公式搬一份到 Go，两处口径必然漂移。

### 8. 执行步骤（已完成的代码，待 Gemini 生成、编译、跑测）

1. 协议：`proto/scene/scene.proto` 新增 `CaptureGarrisonSnapshotRequest` / `Response`；`proto/scene_manager/scene_node_service.proto` 新增 `rpc CaptureGarrisonSnapshot`；`proto/guild/guild.proto`（`RegisterGuildWarGarrisonRequest.action` 的语义）、`proto/guild/guild_db.proto`（灵脉所在地图、快照载荷）、`proto/battle/battle_data.proto`（灵脉号）只改注释。
2. `scene`：`player_battle.{h,cpp}` 新增 `PlayerBattleSystem::CaptureGarrisonSnapshot`，把「满血满蓝、不带道具与捕捉格」抽成 `IsolateSnapshotFromFieldState`（隔离局备战与抓拍共用）；`cpp/nodes/scene/handler/grpc/scene_node_service.{h,cpp}` 按生成器的原样格式加了新接口的骨架，`Handle` 体在守护段里，重新生成会原样保留。
3. `battle` 引擎：`turn_battle_engine.cpp` 的 `InitPlayers`、`InitPets`、`BuildPetActor`（第 3 节）。
4. `match`：新文件 `internal/logic/guild_war_garrison.go`（`garrisonDefenderSnapshots`）；`gather.go` 改用它；`battle_script_gather.go` 的 `resolveTeamScripts` 多收守方快照。
5. `guild`：`internal/svc/garrison_snapshot.go`（新，抓拍的 `scene` 调用）、`asset_op.go`（`SceneLocator`）、`guild.go`（装配）；`internal/data/war_repo.go`（`RegisterGarrison` / `WithdrawGarrison` / `PromoteGarrison` / `ListGarrisonSlots` / `ListGarrisonSnapshots`，删 `UpsertGarrison`、`RemovePlayerGarrison`、`lockGuildGarrisonTx`）、`guild_manage_repo.go`（踢人、退帮同事务删槽）、`tables.go`（不变量）；`internal/logic/war_logic.go`（三种操作、`registerOwnGarrison`、`garrisonRecordOf`、`garrisonDefenders`、`warSceneConfigIDs`，删模板快照 `buildGarrisonSnapshot`）、`guild_logic.go` 与 `guild_manage_logic.go`（删提交之后的补删）。
6. 单测：`cpp/tests/bag_test/player_battle_settlement_test.cpp` 的 `GarrisonSnapshotKeepsOnlyTheBuildAndChangesNothing`；`cpp/tests/turn_battle_engine_test/ranked_battle_test.cpp` 的 `GuildWarBattleTest.StaleGarrisonSnapshotFightsWithoutWhatNoLongerFits`；`go/match/internal/logic/guild_war_garrison_test.go`；`go/guild/internal/logic/war_logic_test.go`（`garrisonRecordOf`、`warSceneConfigIDs`）；`go/guild/internal/data/war_repo_test.go`（置顶换槽步骤不连库；登记 / 冷却 / 满员、下阵与置顶的权限与顺序、踢人退帮同事务删槽要 `GUILD_TEST_MYSQL_DSN`）。
7. 文档：本节；[guild-play-v2.md](guild-play-v2.md) 灵脉地图与守旗阵登记两处的修订注；`docs/PROGRESS.md`。

已跑的只读预检（Claude，12-18）：`check_go_format.py`、`check_commit_completeness.py`、`test_cpp_no_raw_pointer_member.py`、`test_cpp_async_callback_capture.py`、`check_log_text_english.py`、`test_go_no_display_text_to_client.py` 全部通过。没有编译、没有跑单测。

### 9. 给 Gemini 的验证

1. 协议生成：`pwsh -File tools/scripts/dev_tools.ps1 -Command proto-gen-run`。新 RPC 与两条消息会进 C++ / Go 生成物与 `proto/message_id.txt`；`scene_node_service.{h,cpp}` 重新生成后应与工作区一致（若有差异以生成器为准，但 `HandleCaptureGarrisonSnapshot` 的守护段内容必须保留）。随后在 `robot/` 下 `go mod vendor`。
2. C++：重编 scene、battle 节点与 `bag_test`、`turn_battle_engine_test`；跑 `PlayerBattleSettlementTest.GarrisonSnapshotKeepsOnlyTheBuildAndChangesNothing` 与 `GuildWarBattleTest.*`。
3. Go：`cd go/match; go build ./...; go vet ./...; go test ./internal/logic -count=1`；`cd go/guild; go build ./...; go vet ./...; go test ./... -count=1`，再设 `GUILD_TEST_MYSQL_DSN` 跑 `go test ./internal/data -run "Garrison|KickAndLeave|DisbandGuild_Releases" -count=1` 与 `go test -tags integration ./internal/logic -run TestWarStartIntegration -count=1`。
4. 客户端（`mmorpg-client`）：`tools/gen_proto.ps1`、`tools/gen_messageids.ps1`、`tools/client_compile_check.ps1`（这次客户端可见的协议只改了注释，预期无代码变化）。
5. 冒烟（清库后）：A 帮占一座灵脉；成员甲登记守旗 → 60 秒内再登记回冷却，下阵后立刻登记仍回冷却；成员乙登记；长老把乙置顶，列表顺序变成乙、甲；B 帮成员攻打这座灵脉：守方是甲乙的真实养成（等级、灵宠、外观与登记时一致），守方灵宠自己出手，回合不卡到超时；甲退帮后列表里没有甲；全部下阵后再攻打，守方变成灵脉守卫怪物。另验野外直打：两帮成员在 9000、34、30 任一张图上直打，大事记记的是灵脉局（不是普通野外）。
6. 红了：把第一条编译或单测错误报回来；冒烟哪一步不对，记下步骤、帮会号与玩家号。

### 10. Java 版与 Python 版：TODO

Java 版（`luyuan-java/xuanming-server-mmo`）与 Python 版（`luhailong-python/xuanming-server-mmo-python`）按同一客户端契约补：守旗登记改成向场景抓拍本人快照（只读、满血满蓝、不带路由道具指纹）；三种操作与权限；冷却与有没有槽位无关；守旗阵写者先锁帮会行；踢人、退帮同事务删槽；开局读守旗失败不开局；组局时守方的赛季号与周词缀取进攻方、跨季赛季印不带、清指纹；引擎对托管快照放宽装备与灵宠校验、守方灵宠一直托管；守方剧本取置顶成员；找分线的地图清单跟着灵脉表。已登记 `docs/notes/todo_zh.md` 与 Java 仓 `PARITY.md`「2026-12-18 帮战守旗阵按成员真实养成登记」。

## 战况总览的读有了上界，对局行有了保留期（2026-12-22）

> 状态：代码和单测已写完，未提交；协议生成、编译、单测交给 Gemini。客户端不用改。规则、为什么这样选、漏洞分析与否决的做法写在[横向扩展设计](../design/horizontal-scale-logical-db.md) §8.7「按人读历史表,只读没终结的」「两个列的 OR 要拆开查」「只增不减的表要有保留期」，这里只记帮战改了什么。

**问题。** 打开一次战况总览有六条读，读的行数跟着本帮打过的全部对局、发过的全部战书涨；帮战的几张表又没有任何语句删旧行。开服越久，这一页越慢。

| 改了什么 | 原来 | 现在 |
|---|---|---|
| 近期战报 `ListRecentBattles` | 攻方或守方写成一条 `OR`，把本帮有史以来的对局连同战报全读出来再排 | 攻、守两边各沿索引取最近 30 场，合起来再取 30 场 |
| 宿敌 `ListRivals`、表 `guild_war_rivalry` | 一对帮会一周一行，往周的没人看也没人删 | 一对帮会一行，换周重置；跨周时刻提交得晚的旧周结算整笔不算，盖不掉新一周的 |
| 约战战书四条读 | 发出方或接收方写成一条 `OR`；冷却把历来发过的战书翻一遍 | 两边各查一次；冷却只看冷却窗里发出的 |
| 连胜榜 `ListStreakLeaders` | 把本区有过帮战状态的人全读一遍再排 | 索引 `(zone_id, streak_count, updated_ms)` 倒着读前几名 |
| 每周战功 `guild_war_weekly_progress` | 一帮一周一行，不删 | 写出新一周那一行的事务，顺手删本帮往周的；首胜史记（`week_key=0`）留着 |
| 对局行 `guild_war_battle` | 不删 | 满 101 天由后台删；更旧的结果在消费入口拒收，不会重复入账 |

**锁序不变。** 宿敌仍在第 19 位、战功在第 15 位；删往周的行和写新一周的行在同一个帮会号下，不多锁别的行。

**给 Gemini 的验证。** 先跑协议生成（`guild_db.proto` 的索引、主键和三列新字段），帮会库删库重建，再连库跑（`GUILD_TEST_MYSQL_DSN`）：

```
cd go/guild; go test ./internal/data/ -run 'TestRivalry_OneRowPerPairStartsOverEachWeek|TestListRecentBattles_NewestOfBothSides|TestFeudReadsCoverBothSides|TestWarPlayerLists_OrderedWithinTheZone|TestPurgeSettledRows_DeletesOnlyRowsPastRetention|TestWeeklyProgress_NewWeekDropsThisGuildsPastWeeks|TestAssetTablesShape' -count=1
```

**Java 版**：待做，记在 `PARITY.md`。

## 参战名单规则（2026-12-24）

> 状态：代码和用例已写完，未提交；协议生成、编译、跑测试交给 Gemini，命令见[冒烟门禁](../design/smoke-only-defect-gates.md)第七轮第 9 条。客户端协议没有加减字段。

### 1. 需求分析

谁能被点、点了之后双方各上几个人，[帮会玩法 V2](guild-play-v2.md) §2.1 早就写明了。2026-12-24 查出大半没有代码执行：等级没人查；对方在线就能隔空点；组着队也只有两个人单挑；追杀令谁都能发、对谁都能发。

这一节记两件事：规则在代码里到底怎么判，以及策划表没有说死的几处为什么这样定。

### 2. 规则

**发起人自己**：在帮里，到等级门槛（`GuildWarRule.min_level`，15 级），没开免战，没在打。组着队的话必须是队长，整队一起上。

**能点谁**：

| 从哪里点 | 目标要满足 |
|---|---|
| 野外当面点 | 和我在同一条分线上，两人都不在主城 |
| 面板点人、一键开战 | 正挂着迎战，或者带着战意站在本区灵脉图上 |
| 追杀榜 | 不在主城；并且追到了同一条分线上，或者他正处在上一行说的状态 |
| 哪里点都要 | 在线、异帮、同区（合服后按最终区）、到等级门槛、没开免战、不在保护期、没在打 |

**队友怎么算**：

| | 一起上 | 整局不开 | 不拉也不拦 |
|---|---|---|---|
| 进攻方 | 全队 | 有人不同帮、没到门槛、开着免战；当面点时有人不在同一条分线上 | 没有这一类 |
| 防守方 | 和目标在一块的同帮队友 | 在一块的人里有没入帮的、没到门槛的、开着免战的，或者是进攻方的同帮；该一起上的人正在保护期或正在打 | 不在一块的；第三个帮的；隔空点时，自己没挂迎战、也不在灵脉图上的 |

「在一块」：当面点时指同一条分线，隔空点时指在线。

**人数**：双方各 1～5 人。普通野外路上最多比对方多一个人；灵脉图上、隔空点、踢守旗阵不限。

**免战**：在主城立刻能切回。在城外要等战后冷却，正在打的时候不能切：不然打到一半切成免战，一出战斗就没人能还手。

**追杀令**：

- 目标：近 24 小时内打赢过本帮，此刻是异帮、同区、到了门槛。
- 发的人：输掉的那一局他在场；不在场的，要长老以上。公费档本来就只给长老以上。
- 好友不能发，同一个账号下的两个角色也不能发。赏金会付给接单的人，自己人之间互挂就是倒银两的通道。

### 3. 策划表没说死的几处，为什么这样定

1. **不在一块的队友，不拦。** 拦的话，队里挂一个没入帮的小号放在主城，整队就永远没人点得动。
2. **第三个帮的队友，不拉也不拦。** 一局帮战的奖励、战功、旗势、榜单只记攻守两个帮，他进来了没有账可记。拦的话，找个别帮的朋友组队就成了免战牌。
3. **隔空点时，没挂牌的队友不拉。** 他没答应过被隔空拉走。这是策划表的底线（Review Focus 2）。
4. **进攻方有一个队友不行，整局不开，不把他落下。** 发起的人有得选：提示里带着这个人的名字，让他切一下姿态，或者请他离队。落下他，就成了不声不响地少一个人。
5. **灵脉战区按整张图算。** 原计划由场景服判战旗周围的范围（Task 8），后来改由帮会服判，而帮会服不知道人站在图上哪里。所以在三张灵脉图上，五个人可以点落单的人；「最多多一个人」管的是别的野外图。
6. **「同图同线」只核分线，不核距离。** 理由同上：坐标只在场景服手里，多一趟跨服去问，回来时两边都已经走开了。客户端能点到的只有自己视野里的人。
7. **面板的名单只列挂牌的人。** 「站在灵脉图上、没挂牌」的人库里没有办法按图找，不列；从追杀榜或者当面点他，规则照认。
8. **一键开战最多连试 3 名挂牌的人。** 都打不成就去踢馆，不让玩家等。
9. **「主动点别人，立刻解除自己的保护期」不单独做。** 保护期只有 10 秒，开战之后人在战斗里，本来就点不了；打完按这一局的胜负重新给。

### 4. 做法

1. **一批读齐，再判。** 目标（一键开战至多 3 名）加自己 → 问匹配服一次「各在哪支队伍」→ 并上全部队友 → 帮会、姿态、位置、战斗锁、等级，每样一批。判定全是纯函数，在 `go/guild/internal/logic/war_roster.go`，不碰库，单测逐条钉住。
2. **没读到就不开局。** 队伍、等级没读到回「服务繁忙」，别的读不到报错。当成「没组队」会把一队人拆开打，当成「够等级」会把新手拖进来。
3. **匹配服守最后一关。** 它开局前逐个人核在线、没在排队，再抢战斗锁。名单定好之后有人刚进了别的战斗，整局不开，并说明是谁；出问题的是自己的队友，就不说成「目标不行」（`warStartRefusal`）。
4. **名单连同次序一起冻结在开战上下文里。** 战斗服送回来的名单按角色号从小到大排，直接取第一个会认错「首人」。连胜悬赏、破旗首功、追杀令都只看首人，所以结算先按冻结的次序排回来（`inFrozenOrder`）。
5. **收益递减改按「最熟的一对」算。** 看这一局里哪一对对手半小时内交手次数最多；踢守旗阵看攻方里上场最多的那个人。写成「有任意两人打过就算一场」的话，五人队每一局都会撞上别人打过的，一起玩的人越多越拿不到收益。
6. **发令资格放在能锁住的地方核。** 职位、是不是同一个账号，在写追杀令的那个事务里核（锁着成员行；账号看角色护栏那一行）；好友关系在事务外问好友服，问不到就回「服务繁忙」，不当成「不是好友」。
7. **踢馆警报由一条带条件的更新抢。** `WarRepo.ClaimSiegeAlert`：占领帮没变、离上一次满 60 秒才更新得到，更新到的那个副本负责推。多个副本同时开局也只响一次。

### 5. 水平扩展

- 帮会服不缓存名单，每次现读，加副本就能分担。只有「到过门槛的人」记在进程里，丢了就再问一次。
- 开一局多出来的读不随队伍大小涨：问一次队伍、问一次等级，帮会和姿态各一条语句，Redis 批量读三次（人在哪个场景、那是哪张图的第几线、有没有在打）。
- 匹配服 `ReadPlayerTeams` 只读自己的库，一次最多问 64 人，带内部签名，只有帮会服能调。
- 总览里每个可打的人要显示「几人队」，也是一次问完；问不到时这一项显示「?」，不拦整页。

### 6. 思想分析：值得照搬的做法

1. **先把事实读齐，再用纯函数判。** 规则改了只改一个文件，不用连库就能把每一条都测到。
2. **每条规则都问一句：谁能拿它当挡箭牌。** 「队里有一个不合格就不能打」听着是保护，实际是给老玩家发免战牌。
3. **最后落锁的那一关必须留着。** 前面读到的都是几毫秒之前的事，名单对不对由规则定，能不能开由锁定。

### 7. 漏洞分析

| 情形 | 结果 |
|---|---|
| 队里挂一个没入帮的小号，想让整队免战 | 小号不在一块就不算。真的带在身边确实点不动：策划表写明没入帮的人绝不能被拖进来，而他也得一直跟着 |
| 名单读完、开局之前，有人切了免战或退了帮 | 照开，按读到的那一刻算。这个空档只有几十毫秒，切免战的人是先被点中的 |
| 名单读完，有人进了别的战斗 | 匹配服抢锁失败，整局不开，谁都没有损失 |
| 改客户端，直接发请求去点不该点的人 | 服务端逐条判，客户端的按钮只是提示 |
| 让别的服务冒充帮会服查队伍 | 内部签名不对，直接拒绝 |
| 两个自己人互挂追杀令倒银两 | 要先真的输一局给他；好友、同账号都不行；一人一天最多领 5 次；手续费 10% 销毁。两个不同账号、又不是好友的人串通，仍然可以，每天的量被次数和固定档位封住 |

### 8. 没选的做法

- **让匹配服自己按队伍把人补齐。** 它不知道谁在哪个帮，得反过来问帮会服，开一局两边互相调。
- **让匹配服代问好友关系。** 它已经连着好友服，能省一处配置；但追杀令和匹配没有关系，绕一道就多一处会坏的地方。
- **防守方人不齐时，只拉目标一个人。** 五个打一个，正是策划表要防的。
- **为判距离给场景服加一个接口。** 见第 3 条第 6 点。

### 9. 执行步骤与验证

代码都已写完：`war_roster.go`（新）、`war_logic.go` 的开战、发令、切姿态、结算、警报，`war_repo.go`、`guild_manage_repo.go` 的批量读，匹配服的 `ReadPlayerTeams`，好友服客户端的接线与部署配置。用例：`war_roster_test.go`、`war_start_integration_test.go`、`war_overview_test.go`、`player_teams_test.go`。冒烟：机器人帮会冒烟的帮战段（`robot/guild_war_smoke.go`），其中一步专门试「没挂牌时隔空点不动」。

Gemini 的命令、预期与红了怎么分，在[冒烟门禁](../design/smoke-only-defect-gates.md)第七轮第 9 条。

### 10. Java 版与 Python 版

两版都还没有这些规则。Java 登记在 `PARITY.md`。Python 由「Python 版跟上四张战斗表的改动」窗口照这一节做；协议多了 `MatchInternal.ReadPlayerTeams`，Python 仓要先同步协议。

## 灵脉分红改成后台入账，周进度不再被晚到的对局清掉（2026-12-25）

> 状态：代码和用例已写完，未提交；协议生成、编译、跑测试交给 Gemini，命令见 §9。客户端不用改。

### 1. 需求分析

占着灵脉每满 1 小时，帮会资金 +600，本周个人战功满 15 的成员各多一份可领的分红（每份 1,500 银两 + 40 帮贡）。全帮每周至多 24 份，每人每周至多领 12 份。

玩家看到的应该是：守一小时就有一份，不用谁去点；灵脉被抢走时，守满的几份照样归原来的帮。

### 2. 动手时查到的问题（全部当场修，不留到以后）

| # | 玩家碰到的 | 原因 |
|---|---|---|
| 1 | 分红一直显示「可领 0 份」，按钮是灰的，谁也领不到 | 份数只在有人领取时才顺带算出来，面板却只显示已经算出来的。没人领就没有份数，没有份数就不能领 |
| 2 | 占着灵脉，帮会资金从来没涨过 | 每份 600 资金，没有任何代码去加 |
| 3 | 刚抢下灵脉的帮能一次领走满满 24 份，原来的帮守的时间全作废 | 分红时钟从建区那天走起，易主时既没有重新起算，也没有先给原主人结 |
| 4 | 一周满了 24 份之后多守的时间会攒着，周一一早又是 24 份 | 封顶之后时钟停在原处 |
| 5 | 周日打完、周一才结算的一局，把本周的战功清成 0；宝箱和分红的领取记录也没了，可以再领一遍 | 个人态见到周键不同就清零，没分是更旧还是更新 |
| 6 | 切一下免战或挂牌，今日领赏次数、守旗和追踪的冷却都变成 0；领完分红，已领份数和本帮已产出变成 0 | 客户端拿到回包就整块替换，服务端只填了一部分 |
| 7 | 今日领赏次数、今日公费追杀张数、距每周重置的时间一直是 0 | 总览没有填这三项 |
| 8 | 金脉正好是自家的时候，一键开战直接提示不能打同帮 | 一键开战只认金脉 |
| 9 | 刚占下的灵脉显示「踢馆中」 | 没看警报是占领之前还是之后响的 |
| 10 | 半小时内又打赢同一个人，「5 连胜」捷报再播一遍；终结别人 3 连胜的同时自己涨到 5，两件事混成一条；被终结的连胜没有悬赏时，播出「达成 1 连胜」 | 提交之后另读一次连胜数，也没分清该报谁的 |
| 11 | 资产通道没装配时领分红：帮贡到账，份数算领过，银两没有 | 没有指令号也照样往下走 |
| 12 | 未到账的奖励太多时领分红，或者领宝箱撞上并发写，看到的是「服务器内部错误」 | 这两种情况没有对应到提示 |
| 13 | 合服之后：源区来的人不在挂牌名单和连胜榜上，源区发的追杀令看不到也接不了；占着源区灵脉的帮每周照领分红，谁也抢不走 | 行上存的是写入时的区号，合服不改写。帮战按「区号相等」去查、去比 |
| 14 | 先打完的一局后结算，把后一局给的保护期和免战冷却拨回去 | 结算时直接覆盖，没比先后 |
| 15 | 约战打到一半对方解散了帮会，自己的帮最长还要等 2 小时 10 分钟，才能再发、再接战书 | 解散只收回灵脉和守旗阵，没管约战。约战还算「进行中」，把对手占住了 |
| 16 | 上一场约战打完了，谁也没看到收官横幅 | 发战书会顺手把到点的旧约战收掉，收完没有播 |
| 17 | 应战时碰上并发写，看到的是「服务器内部错误」 | 应战自己开事务，没走统一入口 `inTx`：没有角色护栏，死锁不重跑，提交结果不明也不归类 |

### 3. 设计分析

**产出和领取拆开。** 原来是一件事，所以才有问题 1。

- **产出** `WarRepo.AccrueLeylineDividend`：锁主人的帮会行 → 点锁灵脉行，核对主人没变 → 看守满了几个整小时，时钟往前推这么多格，零头留着 → 锁本周进度行，按周上限截断 → 加份数，加帮会资金。一笔事务。
- **领取** `WarRepo.ClaimDividend`：只看本周产出了几份、自己领过几份，不再锁灵脉行和周进度行。锁序 M → Q → O → 个人态。
  - 指令里要写银两数，而个人态排在指令后面，所以先普通读定下份数，锁住个人态之后再核一遍。领过的份数变了，或者已经跨到下一周，就回「稍后再试」。
  - 分红池一周之内只增不减，普通读到的份数一定还在。

**谁来触发产出。**

1. 后台：`accrueDueLeylineDividends` 挂在待入队物品循环上，约每分钟一轮，先到期的先结，一轮至多 100 座。每个副本都跑。
2. 结算：这一局会让灵脉换主人或者打回无主，就先给原主人结清，再提交这一局。

**时间上的规则。**

- 时钟（`guild_war_leyline.last_dividend_at_ms`）只进不退。占领时取「现在」和「时钟原来的位置」中较晚的一个。
- 封顶之后时钟照样走，多守的时间不攒到下一周。
- 停服期间欠的份数，恢复后第一轮一次补上，记进恢复那一刻所在的周，同样按周上限截断。
- 不满一小时的零头，易主和解散时都不给。

**周进度只往新的一周换。** 行上的周比这一局旧，清零换周；行上更新，说明来的是上周晚到的一局，本周的数一个都不动，也不拿本周的战功去排上周的功臣榜。帮会战功照旧记进打的那一周。连胜不分周，照常算。

**一个数只存一处。** 本帮本周产出了几份只在 `guild_war_weekly_progress.dividend_pool_count`。灵脉行上原来还有一份（`dividend_week_key`、`weekly_dividend_count`），删掉，字段号和名字保留不再用。

**回包。** 「我的姿态」和「分红」各由一个函数拼（`warStanceView`、`warDividendView`），总览和操作回包共用。

**连胜捷报。** 结算事务把「这一局谁的连胜涨到了几」带出来（`SettleWarBattleOutput.GrownStreaks`），报什么只由 `war.StreakAlert` 定：终结了有悬赏的 5 连胜以上，报被终结的场数和赏银；否则自己刚涨到 5 或 8，报自己的场数；都不是就不播。客户端按有没有赏银念「终结」还是「达成」。

**合服。** 全仓的约定是：存下来的区号不改写，按区查要连并进来的原始区一起查，两个区号比较之前先解析到最终区（`GuildRepo.ZoneMembers`、`FinalZone`）。帮战照这个约定改：

- 挂牌名单、连胜榜、追杀榜按全部原始区查（`WarRepo.zoneFilter`）。
- 追杀令读出来就换成最终区，接单、挂钩、追踪、结单都不用再各自换算。写回时不带区号，换过的值不会落库。
- 源区的灵脉由后台入账那一轮收回：守满的份数先结清，再把主人清零（`WarRepo.ReleaseLeyline`）。

**先打完的一局后结算。** 保护期和免战冷却只往后延。结算事务用来发现「我算的时候别人先写了」的依据，从保护期改成个人态的最后写入时刻：晚到的平局不改保护期，也不改连胜，只看这两样会漏掉它。

**一键开战。** 没有活人可打时去踢馆。金脉是自家的就换一座，三座都是自家的才提示打不了。

**约战随解散了结。** 和收回灵脉、删守旗阵在同一笔事务里（`closeFeudsOfDisbandedGuildTx`），按约战此刻的状态分三种：

- 还没应的战书：作废。
- 正在打的：算对手赢，结束时刻改成解散那一刻，提交之后播收官。
- 已经到点、只等最后几局结果的：不动，照旧按比分收。它本来就快收官了，胜负也已经打出来了。

**收官只播一次。** 谁把约战写成终局，谁播。读约战只走 `currentFeud`，总览和发战书都用它；解散的那一场由事务带出来（`DisbandResult.ForfeitedFeud`）。

### 4. 水平扩展

- **没有主副本。** 每个副本都跑同一轮，由灵脉行锁和时钟决定谁算到，晚来的看到时钟已经推过，什么都不做。加减副本不改配置，停掉任何一个副本，分红照出。
- **每一轮只碰到期的灵脉。** 每座一笔短事务，不同帮的互不等待。这张表每区三行，一千个区也就三千行，不为它单建索引。
- **全帮一起领不再排队。** 原来每个人都要锁灵脉和周进度两行全帮公用的行，现在只锁自己的行。

### 5. 思想分析：值得留下的做法

1. **到点就该有的东西，由后台按时钟补，不挂在玩家的点击上。** 挂在点击上，就得回答「没人点怎么办」。这次的答案是永远没有。
2. **时钟记在被占的东西上，换主人之前先给旧主人结清。** 时钟只要一直往前，就不用流水、不用选主、不用分布式锁，同一段时间最多结一次。
3. **按周期存的行，只许往新的周期换。** 判断写成「更旧才清」，不写成「不同就清」。
4. **客户端整块替换的数据，服务端只留一个地方拼。** 拼两遍，迟早有一遍少填。
5. **提交之后要用的数，由事务带出来。** 提交之后再读，读到的可能是下一局的。
6. **一个数存两处，迟早对不上。** 能算出来或者查得到，就不要再存一份。
7. **存下来的区号是历史，不是现状。** 合服只加一条映射，不改老数据，所以每一处按区查、按区比的代码都要先过映射。新加按区的表，先想清楚合服之后这些行归谁、谁来收。

### 6. 漏洞分析

| 情形 | 结果 |
|---|---|
| 两个副本同时给一座灵脉入账 | 后一个拿到行锁时时钟已经推过，0 份 |
| 给原主人结清之后，这一局结算失败、整局重来 | 时钟已经推过，重来时 0 份；先结的几份本来就是他的 |
| 入账和占领同时发生 | 两边都锁灵脉行；入账核对主人，换了人就不给 |
| 入账和解散同时发生 | 两边都先锁帮会行；帮会没了就不给 |
| 小号挂着只领分红 | 本周个人战功要满 15，至少得真打一两场，挂机输掉的不给战功；每人每周 12 份封顶 |
| 换个帮再领一遍 | 领过的份数跟着人走，换帮不清零 |
| 连点两次领取 | 个人态行锁让两次排队，第二次回「没有可领的分红」 |
| 几个帮轮流让灵脉，想把一份时间结两遍 | 时钟在灵脉上，只进不退 |
| 合服前开的局，合服后才结算 | 灵脉还按开局时的区写，之后由后台收回；追杀令按最终区比，照常结 |
| 快输了就解散帮会，想赖掉这场约战 | 算对手赢 |
| 一边应战、一边解散 | 两边都锁约战那一行。先应战的，解散时按「正在打」收；先解散的，应战回「战书不存在」 |
| 一边发战书、一边解散 | 发战书先锁两帮的帮会行，帮没了就回「约战对象不存在」 |
| 解散前打完、解散后才结算的一局 | 约战已经收官，按普通帮战结算：奖励照发，没有约战那 25% |

### 7. 没选的做法

- **面板显示估算的份数，点领取时再真的产出。** 帮会资金还是没人点就没有，易主时的账也更乱。
- **只让一个副本跑（选主或 Redis 锁）。** 多出一个会卡住、要切换的角色，而行锁和时钟已经保证不重复。
- **每份分红写一行流水来防重。** 一座灵脉一小时一行，只为防重；时钟一个数就够。
- **易主时原主人没结的份数作废。** 玩家守的时间平白没了。
- **分红里再放灵兽口粮和悟道残页。** 原稿没定数量，周战功宝箱已经在发这两样；多一处发放，就多一处要限量。
- **解散时把约战改成平局，或者直接删掉。** 快输的一方解散就能赖掉；删了，对手的上一场战报也没了。
- **约战进行中不许解散帮会。** 应一封战书就能把对方的帮主锁住两个小时。

### 8. 执行步骤

- [x] `go/guild/internal/war/rules.go`：`DividendRule`（周期、两个周上限、战功门槛，以及能产几份、能领几份）、`StreakAlert`、`DefaultDividendFundsPerShare`。
- [x] `proto/guild/guild_db.proto`：灵脉行删两列，字段号 8、9 和名字保留。
- [x] `go/guild/internal/data/war_repo.go`：产出与领取拆开；占领时重置时钟；周进度只往新的一周换；`GrownStreaks`；两种日计数的读取；灵脉行和个人态各共用一份列清单。`tables.go` 补全灵脉行的写者。
- [x] `go/guild/internal/logic/`：`war_logic.go` 的总览、切姿态、领取、结算、播报、一键开战；`trial_background.go` 挂上后台入账。
- [x] 合服与晚到的结算（上表 13、14）：`war_repo.go` 的 `zoneFilter`、`scanBountyRow`、`ReleaseLeyline`、`PlayerStateBasis`，`war_logic.go` 的后台入账与结算。
- [x] 用例（新）：`internal/war/rules_test.go` 的 `TestDividendRule` 与连胜捷报表；`internal/data/war_dividend_test.go`；`internal/logic/war_siege_shown_test.go`；`internal/logic/war_dividend_integration_test.go`。
- [x] 约战（上表 15～17）：`war_repo.go` 的 `closeFeudsOfDisbandedGuildTx`、`lockFeudRow`、`RespondFeud`；`guild_manage_repo.go` 的 `DisbandResult.ForfeitedFeud`；`guild_logic.go`、`war_logic.go` 的播报与 `currentFeud`。用例：`internal/data/war_feud_issue_test.go` 的 `TestRespondFeud`、`TestDisbandGuild_ClosesItsOpenFeud`，`internal/logic/war_feud_integration_test.go`（新）。
- [x] Claude 的只读检查：Go 格式、日志英文、SQL 读上界与行锁、提交完整性、文档路径，都通过。没有编译，没有跑任何用例。

### 9. 给 Gemini 的验证

顺序不能换：不先生成协议，`TestGuildWarRowColumnsCoverEveryProtoField` 会红。

1. 仓库根：`pwsh -File tools/scripts/dev_tools.ps1 -Command proto-gen-run`。
2. `go/guild`：`go build ./...`、`go vet ./...`、`go vet -tags integration ./...`、`go test ./... -count=1`。
3. 真库：仓库根 `python tools/scripts/go_real_db_tests.py go/guild`。没有真库时这一批里连库的用例会跳过，跳过不算通过。
4. 冒烟：先打赢一场活人局（本周战功满 15），占一座灵脉，把 `guild_war_leyline.last_dividend_at_ms` 往前拨 2 小时，一分多钟之后看帮会资金 +1,200、面板可领 2 份；领取之后银两 +3,000、帮贡 +80。

已经建过表的开发库不用处理：灵脉行多出来的两个旧列有缺省值，留着不影响。

谁来看：第 2 步推送后 CI「Go 全模块门禁」会跑，第 3 步 CI「Go 真库用例」会跑，推送的人回来看这次提交的结果。红了把第一条报错原文交回 Claude Code，不要改用例绕过。

### 10. Java 版与 Python 版

- **Java**：待做，逐条写在 Java 仓 `PARITY.md` 文末「2026-12-25 灵脉分红」和 `docs/notes/todo_zh.md`。
- **Python**：分红、捷报跟着改，见 Python 仓移植文档帮战一段。

## 决胜煞气从第几回合起、每层多少，改成一处说了算（2026-12-25）

### 1. 需求分析

帮战打到后面，每回合伤害加、治疗和护盾减，逼双方分出胜负。策划要能调「第几回合开始」，玩家要在界面上看到现在加了多少。

### 2. 查到的问题

| # | 玩家或策划会碰到什么 | 原因 |
|---|---|---|
| 1 | 策划改了 `GuildWarRule.frenzy_start_round`，打起来没有变化 | 三个服务端都没有人读这一列，战斗引擎各自写死 12 |
| 2 | 帮战里角标写「伤害 +10%」，实际是 +15% | 客户端自己按论剑的每层 10% 算，它不知道这一局是帮战 |
| 3 | Python 版的帮战从第 13 回合起、每层 10% | 走了普通对人局的规则 |
| 4 | 协议里 `week_key`、`started_at_ms` 两个字段一直是 0 | 加了字段，三个版本都没有人填、没有人读 |

### 3. 做法

- **起算回合**：帮会服开战时把 `frenzy_start_round` 抄进 `GuildWarBattleContext`（13 号字段），战斗引擎只看这个值。0 或超过本局回合上限就是不启用。
- **每层多少**：引擎常量，帮战 15、其余对人局 10，增伤和疗盾削减同幅。引擎把本局的数写进 `BattleStateS2C.escalation_step_pct`（53 号字段），客户端用「层数 × 每层」算出角标和下一回合的预告。
- **没人用的两个字段**：删掉，编号写进 `reserved 7, 12`。一局算哪一周，按打完的时刻算，不按开战的周。

### 4. 思想分析：为什么这样分

- **战斗节点不读帮战表。** 它只认开局请求里带来的东西，和灵脉金脉加成、宿敌加成是同一个做法。这样改表热更时，打到一半的那一局不会中途变规则；同一局在重连、回放、崩溃后重建时算出来也一样。
- **显示的数由算伤害的那一方给。** 客户端自己再写一份公式，服务端多一种模式它就会错，而且没有报错。
- **一列配表，写完要能说出谁在读它。** 这次是把配表的列逐个反查读者才发现的。查不到读者，就是没做。

### 5. 漏洞分析

- 旧请求（字段还没生成、没填）带来的是 0，这一局就没有煞气，不会误用一个写死的数。协议没有重新生成之前不要拿这份代码开服。
- 填得太小（比如 1）会从第一回合就开始加，这是配表能表达的意思，引擎不拦。
- 层数随回合走，不存额外状态，掉线重连、换观战人都不影响。
- 加减战斗节点、帮会服副本不受影响：没有新增跨进程状态。

### 6. 没选的做法

- **战斗节点读 `GuildWarRule`**：热更时进行中的局会变规则，战斗节点还要多认一张和战斗无关的表。
- **把每层幅度也做成配表列**：现在没有人要调它。真要调时，加一列、照起算回合的路子抄进上下文就行。
- **客户端按模式选 10 或 15**：等于把规则再抄一份。

### 7. 执行步骤与验证（给 Gemini）

1. 仓库根 `pwsh -File tools/scripts/dev_tools.ps1 -Command proto-gen-run`。不先做这一步，C++、Go、客户端都编译不过。
2. 导表：仓库根 `dev.bat gen`。动过 `data/localization/UiText_Ui.xlsx` 第 400638 行：每回合的百分比改成由程序填，不再写死 10。
3. C++：`pwsh -File tools/scripts/run_cpp_tests.ps1 -Build -Filter turn_battle_engine`。看 `GuildWarBattleTest.AiDefenderAutoActsAndRound12EscalationDrawsAtMaxRounds` 和 `RankedBattleTest.SuddenDeathEscalationBoostsDamageAndReducesHealAndShieldFromRound13`。
4. Go：`go/guild` 下 `go build ./...`、`go vet -tags integration ./...`；仓库根 `python tools/scripts/go_real_db_tests.py go/guild`，含新用例 `TestWarStartIntegrationFreezesTheFrenzyStartRound`。没有真库会跳过，跳过不算通过。
5. 客户端仓：`tools/gen_proto.ps1`、`tools/gen_messageids.ps1`、`tools/client_compile_check.ps1`，再跑 EditMode 的 `BattleClientAutoBattleTests`。
6. 实机：打一场帮战到第 12 回合，角标应写 +15%；第 14 回合写 +45%、疗盾 -45%。论剑第 13 回合仍是 +10%。

红了把第一条报错原文交回 Claude Code，不要改用例绕过。

### 8. Java 版与 Python 版

- **Java**：待做，见 Java 仓 `PARITY.md`「2026-12-25 灵脉分红」一节第 14 条。
- **Python**：引擎侧已改。协议同步到这一版之后，帮会服开战时要填 13 号字段，不填就没有煞气。
