# 战斗技能可施放判定与技能面板展示（单一判定链 + 服务端逐技能禁用原因）

> 日期：2026-12-09（2026-12-13 补目标高亮与聚火角标，见 §2.5）
> 来源：《论剑 / 人宠会武》V2 交接单任务 E 第 2 条（[ranked-play-v2-ui-handoff.md](../planning/ui-handoff/ranked-play-v2-ui-handoff.md)）
> 状态：C++ 服务端、Unity 客户端代码与文案已落。战斗库与 `battle.exe` 在 2026-12-11 的本机构建里已含本改动；**单测与客户端没有运行记录**，交 Gemini 按 §6.2 跑。Java、Python 版 TODO（§8）。
> 相关：[turn-based-battle-server.md](turn-based-battle-server.md) · [class-skills.md](class-skills.md) · [battle-spectate-tiered-fanout.md](battle-spectate-tiered-fanout.md)

## 1 需求分析

交接单 E.2 三条：

1. 宝宝技能面板加「主动攻击 / 障碍 / 辅助」显式分组头；条件追击、被动技能（如 13005 裂甲追击、13006 灵术回响）只读展示说明，不可点施放。
2. 主动技能按钮补齐「法力不足 / 被封灵 / 被封物 / 被封法 / 受控」的禁用态与原因。
3. 战斗单位名牌对多条预告目标加短字角标（如「重劈」「回春」「护卫」），不只靠红 / 金圆点。

查现状找到的根因：

- **被动从没下发**：`skill_table_ids` 只含可施放的主动技能（`IsTurnBattleCastableSkill` 剔掉 `ability_kind ≠ 1` 的配置技能和带 `passive_stat` 的职业被动），`runtime_skills`（本局生效的全部配置技能）又在 `StripEngineOnlyState` 里被清空，客户端根本拿不到被动列表。
- **客户端自己猜禁用原因，和服务端分叉**：
  - 耗蓝按 `max_mana × mana_percent` 原价算；服务端按减耗后的 `SkillManaCost`（ManaCost 修正、装备减耗）判。有减耗时客户端误报「法力不足」。
  - 不认禁物理 / 禁法术修正、本场次数上限、蓄力中、沉默、气血消耗。
  - 誓约禁控在客户端复刻了一份控制技能判定（`BattleSkillBanModels.IsSkillBlockedByTrialVow`），而且不看阵营；服务端只约束立誓的 0 队。切磋规则禁控（`ban_control_skills`）客户端完全不知道，按钮亮着、提交被拒。
  - 宝宝的三个页签一次只能看一类，没有分组头。

顺带查出的服务端问题，按「查出的问题现在修」一并修了：

- **a. 受控玩家让整回合空等**：眩晕、冰冻、昏睡、混乱的玩家仍在 `pending_actor_ids` 里，`AllPlayersReady` 要等他提交，整回合空等到 25 秒超时。
- **b. 受控被当成挂机**：修完 a，受控玩家这回合不提交，会被累计成「连续空闲回合」，可能误触发投降排除与挂机判定。
- **c. 封印对职业技能和旧技能无效**：封物 / 封法只看配置技能的 `action_tags`，职业技能与旧技能的 `action_tags` 是 0，封不住。另外这两类技能对敌施放失败时会降级成普攻，封物时也不该降级。
- **d. 混乱选技另立口径**：`ExecuteConfiguredControl` 用的 `CheckConfiguredSkill` 与提交校验各写一份，迟早分叉。

## 2 设计分析

### 2.1 单一判定链

`TurnBattleEngine` 只保留一条判定链，两个函数：

| 函数 | 管什么 | 返回 |
|---|---|---|
| `CheckSkillCastable(actor, row)` | 与目标无关的全部条件 | `SkillCastVerdict{reason, tip}`：原因枚举 + 提交时回给客户端的 tip 码 |
| `ValidateSkillCastTarget(actor, row, targetId)` | 目标是否合法；`targetId = 0` 表示「场上有没有任何合法目标」 | tip 码 |

调用点全部改走它：提交校验 `CheckActionPrerequisites`、出手复核、托管 / AI 候选过滤、混乱选技 `CheckConfiguredSkill`、快照回填 `FillSkillCastStateForViewer`。

判定顺序即展示优先级，先命中先返回：

不可施放类型 → 规则禁控（切磋 / 誓约）→ 战前禁招 → 配置技能主体与等级 → 职业技能未学 → 沉默 → 封灵 → 封物 / 封法（含禁物理 / 禁法术修正）→ 蓄力中 → 冷却 → 等级 → 本场次数 → 气血 → 法力。

封物 / 封法挡哪些技能：

- 配置技能看 `action_tags` 的物攻 / 法攻位；
- 职业技能对敌、旧技能按 `damage_type` 折算（1 物理，0 法术）；
- 治疗与自身增益只受封灵。

受无法行动类控制时（`IsActionLocked`：旧眩晕 / 冰冻 buff，或配置的冰冻 / 昏睡 / 混乱），回填时所有技能统一记为「受控」。

### 2.2 原因下发：`BattleActorState.skill_block_reasons`

协议（`proto/battle/battle_data.proto`）：

- `enum eBattleSkillBlockReason`：NONE、ACTION_LOCKED、SEALED_ACTIVE、SEALED_PHYSICAL、SEALED_MAGIC、SILENCED、MANA、HEALTH、COOLDOWN、USES_EXHAUSTED、CHARGING、BANNED、DUEL_RULE_NO_CONTROL、TRIAL_VOW_NO_CONTROL、NO_TARGET、UNAVAILABLE。
- `map<uint32, eBattleSkillBlockReason> skill_block_reasons = 51;`：只放此刻不可施放的主动技能，可施放的不占字节。

只给本人与本人宝宝，沿用节点已有的「先脱敏、再按收信人回填」：

- `BattleRoomManager::RedactStateForViewer` 对所有单位清空 `skill_block_reasons`；
- `FillSelfItems` 末尾调 `engine.FillSkillCastStateForViewer(state, viewer)` 只给本人单位回填；
- 观战、回放走 `Redact(0)`，一律为空。

几处取舍：

- **为什么不让客户端算**：客户端没有修正、装备减耗、配置技能次数这些权威数据，算了也会分叉。原因由提交校验的同一个函数产出，天然一致。
- **为什么拆两种禁控**：切磋规则和试炼誓约给玩家的说法不同（「切磋禁控」「誓约禁控」），客户端不该再推断是哪一种。
- **NO_TARGET 只对配置技能算**：复活、驱散这类可能整场没目标；职业技能和旧技能出手时按规则另选目标，不因此判不可放。
- **回填读引擎里的权威单位，不读传入的拷贝**：拷贝可能是终局冻结帧；战斗已结束时不填。

### 2.3 `runtime_skills` 对本人可见，`skill_ranks` 也只给本人

- `StripEngineOnlyState` 不再清 `runtime_skills`；
- `RedactStateForViewer` 对非本人单位清空（与禁用原因同一规则）；
- 客户端用 `runtime_skills − skill_table_ids` 得到只读的被动、条件追击、开场技能。
- `skill_ranks`（每个技能的本局生效等级）原先发给所有收信人。它是配装强度，属于对手情报；客户端从不读别人的，战报公开配装摘要 `BattleActorBuildSummary` 也只列技能、不列等级。所以 `RedactStateForViewer` 对非本人单位一并清空，观战与回放同样不带。技能清单 `skill_table_ids` 本身是公开信息，照旧下发。

### 2.4 受控回合的等待与空闲计数

- `AllPlayersReady` 与快照的 `pending_actor_ids` 跳过 `IsActionLocked` 的单位：其余人交齐即结算，不再空等。
- `ResolveCurrentRound` 在本回合开始前记下受控玩家集合，这些人本回合不累计连续空闲；`hadOperableTurnPlayers` 也不把受控玩家算作「本可操作」。
- 受控玩家的提交一律拒收，`ValidateAction` 与 `SubmitAction` 同口径，返回「当前状态不能释放该技能」（`kSkillCannotBeCastInCurrentState`）：
  - 眩晕 / 冰冻 / 昏睡本来就被 `CheckState` 拒收；
  - 混乱原先会收下指令，出手时再被 `ExecuteConfiguredControl` 随机代打改写，客户端以为提交成功，其实作废。现在与面板的「受控」一致地拒收。
  - 拒收只加在玩家提交边界，`CheckState` 本身不动：它还决定反击资格、AI 选技和先手判定，把混乱塞进去会改变战斗结果和随机数消耗。

### 2.5 客户端

- 新增纯逻辑 `UI/Ugui/Battle/BattleSkillPanelLogic.cs`：
  - `BuildEntries`：分组（攻击 / 障碍 / 辅助 / 只读被动）+ 服务端原因；
  - `BlockReasonText`：原因 → 文案；冷却有回合数时显示「冷却 N 回合」，没有时显示「冷却中」；不认识的码显示「当前不可施放」；
  - `IsRuleBan`：战前禁招与规则禁控盖禁用戳。
- `BattleScreen`：
  - 去掉宝宝三页签，改为一张列表，分组头「主动攻击 / 障碍 / 辅助 / 被动 · 条件触发」；
  - 被动整行只读，展示名字与说明；主动键不可放时禁用并显示原因；
  - 宝宝仍显示「三类合计施放 1 招」；
  - `OnSkillPicked` 的兜底提示也只看服务端原因；
  - 删掉 `ResolveSkillBlockReason`、`SkillCategory` 与 `BattleSkillBanModels.IsSkillBlockedByTrialVow`（及其测试段）。
- 预告短字角标：
  - `CoreGameplayLoopModels.TelegraphShortLabel(intent)` 给出两字短标；
  - `CollectTelegraphTargetLabels(telegraphs)` 得到「目标 → 重劈·回春」：已发动（Status 3）、已取消（4、5）不标，同一目标多条按顺序以「·」连接并去重；
  - `BattleScreen.SetCoreLoopActorMarkers` 改收这张表，按单位传给名牌；
  - `BattleUnitView` 在护卫盾标上方加「护卫」字；
  - 名牌头顶从上到下固定为「战术标记 → 聚火牌 → 预告短字」，首领身上可能三样同时出现，互不重叠（2026-12-13 修：聚火牌原先压住短字上缘 7 像素）。
- 目标高亮（2026-12-13 补）：服务端 `ConfiguredTargetAllowed` 在阵营、生死之外还有三条限制，客户端原先只按技能 id 特判了「玄镜映法不认首领」。
  - 漏掉的两条都在宝宝技能上：「游说退敌」只能对宝宝放，「舍身救主」不能对自己放。点不了的单位也亮着，确认后被服务端拒绝。
  - 改为 `BattleTargetPresentation.AllowsConfiguredTarget`，读同一份技能表和效果表（`health_cost_mode`、`battle_op`），三条规则与服务端逐条对应，不再按技能 id 特判；只有首领身上「首领不可复制」这句提示还认玄镜映法的 id。
  - 用正式配表穷举核对：140 个主动技能，人物 / 宝宝施法者，8 类目标，再分生死与逃离，共 5952 种组合，没有一种「客户端能点、服务端会拒」。
  - 自身技能选中后直接预选本人，不再借用单位点击入口：战术标记已点选时，那个入口会把这次当成给自己发标记，技能反而没选上。
- 首领试炼「聚火 100% / 溅射 60%」角标（2026-12-13 补）：规则只管**目标上限 ≥ 2 的直接伤害技能**（[boss-trial-planning-ui.md §4.1](../planning/boss-trial-planning-ui.md)），客户端原先只看人物列 `max_targets`。
  - 群体封印、驱散、减益这类没有直伤的技能也被标上，人物 14 个、宝宝 2 个。
  - 改为 `DirectDamageTargetCount`：有直伤（含蓄力后直伤）才算，宝宝看 `pet_max_targets`，与服务端 `isMultiTargetSkill` 同口径。用正式表核对过，§4.1 点名的人物与宝宝技能都会标，功能技都不标。

## 3 思想分析

- **权威在服务端，客户端只展示**：校验和原因出自同一个函数，「按钮亮着却提交失败」「按钮灰着其实能放」两类分叉从结构上消失。
- **最小下发**：只下发不可施放的技能，只发给本人；不新增 RPC，不新增推送，搭现有状态帧。
- **哪些下发、哪些由客户端读表**：看依据在哪里。
  - 依据是战斗内权威数据的（减耗后的耗蓝、封印、冷却、次数），客户端没有完整输入，必须由服务端算好下发。
  - 依据只有共享配表和公开快照的（目标阵营、只认宝宝、不认首领、目标上限），客户端读同一份表用同一组规则算，不占协议字段，改表两边一起变。
  - 判定都不按技能 id 写：新技能配上同样的效果就自动生效。
  - 同一组规则不得不写两份时：两处代码用注释互相指到对方，再用正式配表把所有组合穷举比对一遍，不靠挑几个例子。
- **水平扩展**：判定是纯函数，输入只有本房间的引擎状态；每帧按收信人计算，代价是本人单位数 × 技能数。不引入任何跨房间、跨节点的共享状态，战斗节点仍是「房间粒度、无共享」，按房间数加减副本即可，不需要 Redis 或锁。
- **数据强一致**：原因与快照同帧生成；每次状态推送整体覆盖，没有增量补丁错位的可能。
- **失败封闭**：客户端遇到不认识的原因码显示「当前不可施放」并禁用；服务端提交校验始终兜底。

## 4 漏洞分析

| 风险 | 对策 |
|---|---|
| 原因与提交校验分叉 | 同一个函数；单测逐项断言「原因为空 ⇔ `ValidateAction` 成功」（三种封印、减耗后耗蓝、冷却、受控） |
| 对手看到我的原因、被动、技能等级 | 脱敏时清空、只给本人回填；节点契约单测覆盖本人 / 他人 / 观战三种视角 |
| 终局帧冻结拷贝算出过期原因 | 回填读引擎权威单位；战斗结束不填 |
| 受控不再被等待，但客户端仍提交 | 提交边界按 `IsActionLocked` 拒收，混乱也拒收，与面板同口径 |
| 受控回合被算成挂机 | 本回合开始前记下受控玩家，不累计空闲 |
| 封物时技能失败降级普攻 | 降级前检查 SealPhysical 与禁物理修正 |
| 客户端高亮的目标与服务端目标规则分叉 | 两边读同一份配表、同一组规则，代码互指，单测逐条对应；提交校验兜底，被拒后可以重选 |
| 旧技能按 `cooldown_id` 分组共享冷却，本技能键上没有回合数 | 客户端显示「冷却中」 |
| 新旧版本混跑 | 项目未上线，服务端与客户端同批发布；proto3 新字段，旧客户端会忽略 |

出手期「封物不降级普攻」与「受控不计空闲」各有专门单测（见 §6.1）。前者让施法者被先手打中后给自己挂封物：自己施加不算敌对控制，不掷命中，结果确定，不依赖随机种子。

## 5 步骤分析

1. 读交接单与现状，定位根因（§1）。
2. 抽出单一判定链，所有调用点改走它（§2.1）。
3. 加协议字段与枚举，节点脱敏后按收信人回填（§2.2、§2.3）。
4. 修受控空等、空闲计数、封印对职业 / 旧技能无效、封物降级普攻（§2.1、§2.4）。
5. 服务端单测。
6. 客户端：纯逻辑类 + 面板重排 + 预告短字角标 + 删掉客户端自判。
7. 文案走补丁脚本追加，查永久 ID 台账。
8. 文档、进度、交接单与对账本登记；编译与测试交 Gemini。

## 6 执行步骤

### 6.1 已完成（本仓与 `mmorpg-client`）

服务端：

- `proto/battle/battle_data.proto`：`eBattleSkillBlockReason`、`skill_block_reasons = 51`，`runtime_skills` 注释改为仅本人可见。
- `cpp/libs/services/battle/system/turn_battle_engine.{h,cpp}`：`CheckSkillCastable`、`ValidateSkillCastTarget`、`IsActionLocked`、`FillSkillCastStateForViewer`；提交校验（含受控拒收）、等待、空闲计数、降级普攻的修改。
- `cpp/libs/services/battle/system/configured_battle_effects.cpp`：`CheckConfiguredSkill` 改走判定链。
- `cpp/nodes/battle/logic/battle_room_manager.cpp`：脱敏清空（含他人 `skill_ranks`）、`FillSelfItems` 回填。
- 单测：
  - `skill_trigger_test.cpp`：三种封印的原因与提交一致；减耗后耗蓝、冷却与只给本人；受控单位不被等待、所有技能显示受控、技能与普攻提交都拒收；受控回合不计空闲（投降必要票数不排除被连睡的队友）。
  - `class_skill_test.cpp`：封印按伤害类型挡职业技能，原因与提交一致；回合中途被封物时物理技能作废，不降级成普攻。
  - `battle_observer_contract_test.cpp`：`runtime_skills` 与 `skill_ranks` 只留本人单位，技能清单照旧公开，`skill_block_reasons` 脱敏时一律清空。
  - `turn_battle_engine_test.cpp`：观战视图辅助函数同步清这三个字段。
- 文案：`tools/scripts/battle_skill_cast_text_xlsx_patch.py` 已跑过（幂等，重跑无变化）。
  - `UiText_Ui.xlsx`：UI_BATTLE_0515..0522（ID 405349..405356）。
  - `UiText_Game.xlsx`：GAME_CORELOOP_0393..0402（ID 303931..303940）。
  - 复用的既有文案：UI_BATTLE_0305/0306/0311..0316、UI_BATTLE_0176、UI_BATTLE_0221、UI_BATTLE_0310、GAME_BATTLE_0054、GAME_BATTLE_0167、UI_BATTLE_0249、UI_PET_0157、UI_GUILD_0095。

客户端（`mmorpg-client`）：

- 新增 `Assets/Scripts/UI/Ugui/Battle/BattleSkillPanelLogic.cs`（含 `.meta`）。
- 改 `BattleScreen.cs`、`BattleUnitView.cs`、`UI/Ugui/CoreLoop/BattleCoreHudOverlay.cs`、`Game/CoreLoop/CoreGameplayLoopModels.cs`、`Game/Battle/BattleSkillBanModels.cs`。
- 单测：新增 `Assets/Tests/EditMode/Battle/BattleSkillPanelLogicTests.cs`（含 `.meta`）；`BattleSkillTargetSelectionTests.cs` 加 5 个用例（三条目标规则、直伤目标数、退敌技能只高亮敌方宝宝、战术标记已点选时自身技能照常预选、头顶三样角标不重叠），「玄镜映法」用例改为自带配表行；`Role/CoreGameplayLoopTests.cs` 加 `TelegraphTargetLabels_JoinIntentsPerTargetAndSkipResolved`；`Role/TrialJournalClientTests.cs` 删掉已移除函数的测试段并改名为 `V3_InBattleHudVol4TelegraphQuickParryAndTidePhases`。

### 6.2 交 Gemini（只跑；红了保留首错原文交回 Claude Code）

1. 服务端导表与协议生成：`dev.bat gen`（或 `dev_tools.ps1 -Command proto-gen-run`）。
   - `UiTextIds` 应新增 UI_BATTLE_0515..0522、GAME_CORELOOP_0393..0402 共 18 个常量，`uitext_ids.json` 新增对应 18 条登记。
   - C++ / Go 生成物应出现 `eBattleSkillBlockReason` 与 `skill_block_reasons`。
2. C++ 编译，跑 `turn_battle_engine_test`（重点：`SkillTriggerTest.SkillBlockReasons*`、`SkillTriggerTest.ActionLockedUnitsAreNotAwaitedAndEverySkillShowsLocked`、`SkillTriggerTest.ActionLockedRoundsDoNotCountAsIdleForSurrenderVotes`、`ClassSkillEngineTest.SealsBlockClassSkillsByDamageTypeAndVerdictMatchesSubmission`、`ClassSkillEngineTest.PhysicalSealLandingMidRoundVoidsTheSkillInsteadOfFallingBackToAttack`）与战斗节点测试（`BattleObserverContract.RuntimeSkillsAndRanksStayWithOwnUnitsAndBlockReasonsAreAlwaysRedacted`），再全量回归。
3. 客户端（`mmorpg-client` 下）：
   - `pwsh -File tools/sync_tables.ps1`（同步 `UiTextIds.cs` 与多语言包）；
   - `pwsh -File tools/gen_proto.ps1`、`pwsh -File tools/gen_messageids.ps1`（`battle_data.proto` 是客户端可见协议）；
   - `pwsh -File tools/client_compile_check.ps1`，应 0 错误；
   - EditMode：`BattleSkillPanelLogicTests`、`BattleSkillTargetRangeTests`、`BattleSkillTargetSelectionTests`、`CoreGameplayLoopTests`、`TrialJournalClientTests` 全过，其余不回归；
   - `pwsh -File tools/run_localization_tests.ps1`。
4. robot：`cd robot`，`go mod vendor`，再 `go build ./... && go vet ./...`。

看结果时注意：`C++ 构建门禁`（`cpp-build-ci.yml`）从 12-15 起在 Linux 上编 gate、scene、battle，并跑 `turn_battle_engine_test` 的全部用例，第 2 步里点名的引擎用例都在其中，它绿了就算这部分验证过。战斗节点测试（`rpc_controller_test` 的 `BattleObserverContract.*`）和客户端仍不在 CI 里，以第 2、3 步的输出为准（12-22 补：`rpc_controller_test` 也接进 CI 了，代码未提交；推送之后这部分同样看 CI，只剩客户端以第 3 步为准）。（12-18 修订：原先这里写的是它只编 gate 与 scene、不跑战斗单测。接进 CI 后第一次真跑，`SkillTriggerTest.SkillBlockReasons*`、`SkillTriggerTest.ActionLockedRoundsDoNotCountAsIdleForSurrenderVotes` 就红了，`3abf28a5f` 改了用例，经过见 [cpp-linux-unit-test-ci.md](cpp-linux-unit-test-ci.md) 第 7 节。）

## 7 本次不改、留给后续的观察

- 技能表 192 条里有 66 条说明带策划备注「；首测参数，待平衡。」。被动行会把说明原样展示给玩家（技能书原本也展示）。这是配表内容，交策划清理，客户端不做字符串裁剪。2026-12-10 已改写为效果描述（中英文两处同步），对照见 [skill-player-description-rewrite.md](../planning/skill-planning/skill-player-description-rewrite.md)，「待平衡」改记在 [first-test-parameters.md §6](../planning/skill-planning/first-test-parameters.md)。
- 宝宝页签删除后，UI_BATTLE_0302..0304（「暂无可施放的攻击 / 障碍 / 辅助技能」）不再被引用。文案 ID 永不复用，行保留。

## 8 另一版状态

- **Java 版**：TODO，已在 Java 仓 `PARITY.md` 顶部登记。两版共享客户端契约：Java 战斗节点要按收信人回填 `skill_block_reasons`，`runtime_skills` 只给本人单位，原因码与本文 §2.1 的判定顺序一致；受控不等待、不计空闲、提交拒收（含混乱），他人 `skill_ranks` 脱敏，封印对职业 / 旧技能生效且封物时不降级普攻，同样要做。
- **Python 版**（`xuanming-server-mmo-python` 的 `nodes/battle*.py`）：TODO，契约同上。不做时客户端看到的是「全部可点 + 无被动列表」，提交仍由服务端校验，不会出错，只是缺展示。
