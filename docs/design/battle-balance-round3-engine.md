# 第三轮战斗规则的工程实现（2026-12-21）

> 规则、取舍与证据见策划文档 [balance-round3-rules-20261221.md](../planning/balance-round3-rules-20261221.md)；本文只记代码落在哪、数据怎么流、兼容性与测试。实现：Claude Code（Opus 5.5），未编译、未跑单测，交 Gemini，步骤见 `docs/PROGRESS.md` 2026-12-21 第三轮条目。

> **2026-12-22 第四轮改过本文的部分代码，现状以 [battle-balance-round4-engine.md](battle-balance-round4-engine.md) 为准**：`kBossTrialLevelScales`、`BossTrialLevelScale`、`BossTrialLevelScalePct` 改名 `kEntryLevelScales`、`EntryLevelScale`、`EntryLevelScalePct`，锚点 8 → 9 个；缩放条件从「首领试炼」放宽为「副本开关打开」，护卫救援与野外也走它；控制掷骰多乘一个对人战系数。

## 一、需求分析

把策划文档里要动代码的五项落到 C++ 引擎与场景、Go 匹配、Unity 客户端和仿真器：控制递减（第 1 项）、论剑预设按人数开放（第 5 项）、宝宝按种类加点（第 6 项）、首领试炼分档缩放（第 7 项）、两组新怪物行的客户端映射（第 7、8 项）。约束：不开新线程、不加宏、不加裸指针成员；异步回调不涉及；协议只改注释；Java 版登记待办。

## 二、设计分析：代码位置与数据流

### 2.1 控制递减

| 位置 | 内容 |
|---|---|
| `cpp/libs/services/battle/constants/turn_battle_constants.h` | `kControlDiminishFactors`、`kControlDiminishResetRounds` |
| `cpp/libs/services/battle/system/turn_battle_engine.h` | `ControlDiminishFactor`、`RecordControlLanded`；状态 `controlDiminishByTarget`（`std::map<actor_id, {landedCount, lastLandedRound}>`，一局内有效） |
| `turn_battle_engine.cpp` | `Initialize` 清空状态 |
| `configured_battle_effects.cpp` | 控制施加链（2026-12-22 更新）：标签免疫 → 刷新判定 → 切磋禁控、誓约禁控 → **递减免疫（出抵抗事件、触发「控制结算后」、返回）** → 清心 → 装备命中判定 → **落地后记次**、给施法者记有效贡献。奇策 622 在这条链上怎么生效、为什么两条技能路径要共用规则，见 [turn-based-battle-server.md](turn-based-battle-server.md) §25 |
| `equipment_battle_effects.cpp` | `EquipmentControlRoll` 夹取后的命中率乘递减系数（状态 1～6 且为控制操作） |
| `tools/balance_sim/battle_engine.py` | 同名常量、`control_diminish_factor`、`record_control_landed`，调用点与 C++ 一一对应 |

记次只记玩家与宝宝（`RecordControlLanded` 跳过怪物类型），所以怪物查不到状态、系数恒为 1。免疫判定放在清心之前：免疫时不消耗清心与法宝，也不掷骰。

### 2.2 论剑预设按人数开放

| 位置 | 内容 |
|---|---|
| `data/schema/rankedpreset_table.proto` | `min_pvp_team_size = 16` |
| `cpp/libs/services/scene/battle/system/ranked_preset_rules.h` | `IsAvailableForPvpTeamSize`；规则指纹加 `,team=N`；表校验要求默认预设在 1 人局可选 |
| `cpp/libs/services/scene/battle/system/player_battle.cpp` | `BuildCompetitiveBattleSnapshot` 多一个 `pvpTeamSize` 参数（PvE 传 0 = 不限），不可选按 `kInvalidParameter` 拒绝 |
| `go/match/internal/ranked/catalog.go` | `DefaultFallback`：`RuleVersion` 3、默认宝宝预设 201、103/203 的门槛 3；建目录时拒绝默认预设门槛大于 1；指纹同步 |
| `go/match/internal/logic/global_challenge.go` | 切磋坊公平模板的默认回退 101/201，1 人局校验门槛 |
| 客户端 `RankedModels.cs`、`BattleChallengePopup.cs`、`CustomDuelChallengePanel.cs` | 默认宝宝预设 201；1V1 不显示门槛 3 的预设 |
| `proto/battle/battle_data.proto`、`proto/match/*.proto` | 只改注释（默认值说明） |

### 2.3 宝宝按种类加点

| 位置 | 内容 |
|---|---|
| `data/schema/pet_table.proto` | `auto_plan_id = 20`（外键 `AttributeAutoPlan`） |
| `cpp/libs/services/scene/player/system/player_pet.cpp` | `PetSystem::AutoAllocate`：种类指定且是宝宝池的方案优先，否则记错误日志并退回通用方案 |
| `tools/balance_sim/combat_sim.py` | `auto_plan_weights` 按种类取方案 |
| 配表（连带） | 宝宝按法系加点后输出上来，野外一档 201～209 气血 ×1.75、二档 211～219 ×2.5、D2 的 6、7 ×2（补丁脚本 `WILD_MONSTER_HEALTH`，20 格）。理由与复验见策划文档 2.6.2；门派对战的连带差距见 2.6.3，本轮不改 |

### 2.4 首领试炼分档缩放

| 位置 | 内容 |
|---|---|
| `data/schema/dungeon_table.proto` | `scale_by_entry_level = 10` |
| `turn_battle_constants.h` | `BossTrialLevelScale`、`kBossTrialLevelScales`（8 个锚点；第四轮改名并补成 9 个）、`kBossTrialHardHealthPct`、`kBossTrialHardStrengthPct`、`constexpr BossTrialLevelScalePct`；两条 `static_assert`（锚点递增且不减、15 级为 100%） |
| `turn_battle_engine.cpp` `InitMonsters` | `IsBossTrialKind && 无幻境上下文 && 副本开关为 1` 时，在人数倍数之后把气血、力量乘「等级百分比 × 难度百分比」（万分比整数，下限 1）。入场等级 = 请求里玩家的最高等级（已有的 `referenceLevel`） |
| `tools/balance_sim/battle_engine.py`、`combat_sim.py` | `BOSS_TRIAL_LEVEL_SCALES` 等同名常量，`build_dungeon_monsters` 同条件缩放 |
| 配表 | 12 个首领试炼副本开关填 1；Monster `101–103` 气血 ×2.6；新增 117、118（抄 101、102 改前整行），副本 109 改用 |
| 客户端 | `BattleArtCatalog`（立绘、名字）、`Qdao2DSkeletalRigCatalog`（骨骼）、`TrialJournalModels`（护卫救援关卡格 301、3021～3101 → 117/118） |

整数运算与仿真逐位一致：C++ 用 `uint64_t`、先乘后除；Python 用 `//`。最大乘积约 15600 × 5 × 91800，远小于 2^63。

### 2.5 抓宠本 D4

配表新增 Monster 17、18，副本 4 改用；客户端骨骼映射补 17、18。引擎不改。

## 三、思想分析

- 规则常量只有一份：C++ 常量是权威，仿真镜像同名常量，并有单测核对。
- 默认关闭的开关保护存量：`scale_by_entry_level` 缺省 0，内存表单测与其他玩法不受影响；`min_pvp_team_size` 缺省 0 = 都可选。
- 失败要显式：表校验拒绝「默认预设在 1V1 不可选」；指纹包含门槛，混跑时 fail-closed；加点方案缺失记错误日志。

## 四、漏洞分析：兼容性

- 回放：存的是每回合状态帧，不靠种子重算，规则变化不影响旧回放。
- 论剑：`rule_version` 2 → 3，指纹多了 `,team=N`，新旧服务混跑时指纹不一致即拒绝，与既有约定相同。项目未上线，不需要迁移。
- 表字段号：三张表各加一个新字段号，没有复用。
- 新怪物 ID 17、18、117、118：Monster 表没有永久 ID 台账，ID 此前无人使用；客户端骨骼全覆盖测试已改为 67 行。
- 首领缩放与五行幻境：有幻境上下文时不缩放，避免与层数曲线叠加。

## 五、步骤分析：测试清单

| 测试 | 覆盖 |
|---|---|
| `turn_battle_engine_test/equipment_v1_battle_test.cpp` 新增两条 | 第 2、3 次命中率减半、四分之一，第 4 次免疫；窗口满 3 回合清零 |
| `festival_beast_battle_test.cpp` 新增一条 | 怪物不吃递减，可连控 4 回合 |
| `growing_passive_skill_test.cpp` | 磐石道心统计用例种子 40 → 80（递减后余量） |
| `season_battle_test.cpp` 新增一条 | 15 级原值；60 级按曲线；困难再乘；插值与两端夹取；开关为 0 不缩放；护卫救援不缩放（第四轮已改：护卫救援也缩放，用例同步改） |
| `bag_test/bag_test.cpp` 新增两条 | 宝宝按种类方案加点；支援预设只在 3 人及以上可选 |
| Go `ranked/catalog_test.go`、`logic/wuxing_expansions_test.go`、`catalog/catalog_test.go` | 默认预设门槛校验、1V1 拒绝支援预设、护卫救援的护卫 ID 118 |
| 客户端 `TrialJournalClientTests`、`BattleArtCatalogCacheTests`、`QdaoClassicsPureQIntegrationTests` | 117/118 映射、67 行骨骼全覆盖 |
| `tools/balance_sim/test_balance_sim.py` 新增两条 | 递减与引擎一致；首领缩放与 `InitMonsters` 一致（两条已在本机直接调用通过） |

## 六、执行步骤

见 `docs/PROGRESS.md` 2026-12-21 第三轮条目（导表 → 协议生成 → 客户端生成与编译检查 → C++、Go、客户端、仿真单测 → 每步红了怎么办）。Java 版待办见 `docs/notes/todo_zh.md`。
