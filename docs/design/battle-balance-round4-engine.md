# 第四轮战斗平衡的工程实现（2026-12-22）

> 规则、数值、证据与没采纳的方案见策划文档 [balance-round4-rules-20261221.md](../planning/balance-round4-rules-20261221.md)；本文只记代码落在哪、数据怎么流、兼容性与测试。
> 实现：Claude Code（Opus 5.6）。没有编译，也没有跑完整单测，交 Gemini；步骤见 `docs/PROGRESS.md` 2026-12-22 第四轮条目。
> 上一轮的实现见 [battle-balance-round3-engine.md](battle-balance-round3-engine.md)，控制递减、预设按人数开放、宝宝按种类加点都在那里。

## 一、需求分析

质量门禁四要求任意主流流派胜率差不超过 8%。第三轮结束时论剑 3v3、门派、秘籍 3v3 都还超线，第四轮要把它们全部拉进线，并且：

1. 对人战的修正不能碰打怪：首领、野外、节日的数值前两轮刚按打怪标好。
2. 改预设技能时，Go、C++、Unity 不再各抄一份名单，以免对不上。
3. 新人打得过该打的副本：按代表等级调血的老办法两次把低等级玩家挡在门外，要从机制上解决。
4. 仿真要快到愿意每次都跑，且结果不随机器核数变化；检查要自动跑。

约束：不开新线程，不加宏，不加裸指针成员；协议字段只加不改号；Java 版登记待办。

## 二、设计分析：代码位置与数据流

### 2.1 对人战规则（只在非打怪对局生效）

| 位置 | 内容 |
|---|---|
| `cpp/libs/services/battle/constants/turn_battle_constants.h` | `kPvpDamageScale` 0.3 → 0.25；`kPvpActionControlTargetCap` = 1、`kPvpTeamActionControlTargetCap` = 2、`kPvpTeamActionControlMinPlayersPerSide` = 3；`kPvpActionControlChanceFactor` = 0.8 |
| `configured_battle_effects.cpp` | `CarriesActionControl`：技能效果里有没有行动控制（状态 1～6）；`PvpActionControlTargetCap`：数两边玩家，都不少于 3 名时上限为 2，否则为 1；`SelectConfiguredTargets` 按它截目标数；`ExecuteConfiguredSkill` 放完一个控制技后，把自己其余控制技一起放进同样的冷却 |
| `equipment_battle_effects.cpp` | `EquipmentControlRoll`：命中与抗性折算、5%～85% 夹取之后，先乘控制递减，再乘 0.8 |
| `turn_battle_engine.cpp` | `EffectiveSpeed`：阵法速度只加人物，不加宝宝 |
| `wuxing_expansion_rules.h` | `kFormations` 五阵数值；玩家看到的说明在 `UiText_Game`，三处同值由仿真器单测核对 |

目标上限按「数玩家」而不是看玩法编号：排位、切磋、组队、以后新加的多人玩法都自动适用，不用逐个登记。

### 2.2 技能表的两列对人战系数

| 列 | 乘到哪里 | 代码 |
|---|---|---|
| `Skill.pvp_damage_pct`（字段 65） | 本技能的直接伤害；按攻击等属性折算的持续伤害；镜像反击、复制施放出来的同一技能 | `PvpSkillDamageFactor`，调用点：`ApplySkillToTarget`、`ApplyClassSkillToTarget`、`ApplyConfiguredEffect`（直伤与持续伤害两处）、`TriggerConfiguredBuffs` 的镜像 |
| `Skill.pet_pvp_value_pct`（字段 66） | 宝宝施放时按配置结算的数值：治疗、护盾、持续伤害、回蓝；直接伤害不在内 | `PetPvpSkillValueFactor`，只有一个调用点 `ConfiguredValue` |

两列都是「0 = 不调整」。新加的技能不填就和以前一样，漏填不会让技能变成零伤害。查不到技能行也按 1 倍算，不抛错。

### 2.3 预设只有一份来源：`RankedPreset` 表

残局工坊的禁招以前在 Go、C++、Unity 各写死一份「101 有哪几招」。这轮换了 102、103、203 的技能，三份都会过期，所以改成查表：

```
RankedPreset 表 ──导表──► Go ranked.Catalog.PresetCarriesSkill ──► puzzle.ValidateSpec（保存、发布、开局都查）
        │
        ├──► scene 按预设填玩家快照 skill_ranks ──► C++ SolverCarriesSkill（开局前最后一道，看快照不看名单）
        │
        └──► Unity RankedPresetTableManager ──► TacticalPuzzleModels（可禁技能列表）；技能名读 Skill 表
```

C++ 不查表而看快照：快照就是这一局真正要用的技能，比再查一次表更准，也省一份依赖。追击等被动也在 `skill_ranks` 里，所以同样能禁。

门派推荐加点也有一份手抄：客户端方案页的加点模板（`SkillBookModels.cs` 的 `SkillBuildTemplates`）前四套就是 `AttributeAutoPlan` 的 11、21、41、31 行。这轮改了逐风（41），模板的权重和按钮文字（`UiText_Ui` 403699）一起改。模板按钮要显示「2敏2体1力」这样的文字，改成查表就得拼字，所以保留手抄，由客户端单测拿随包的真实表核对。

`RankedRule.rule_version` 3 → 4：组队确认、开局提交点都校验它，改预设前后的队伍不会混着开局。

### 2.4 按入场等级缩放怪物，推广到任意副本

第三轮只有首领试炼按入场等级缩放。这轮把条件从「首领试炼或护卫救援，且副本开关打开」放宽为「副本开关打开」：

| 位置 | 内容 |
|---|---|
| `turn_battle_constants.h` | 改名 `kEntryLevelScales`、`EntryLevelScale`、`EntryLevelScalePct`（原 `kBossTrial…`，已不只用于首领试炼）；锚点 8 → 10 个，补了 1 级（气血 5%、力量 8%）和 9 级（气血 50%、力量 54%）；9 级到 10 级之间特意留一个陡坡，对应玩家 10 级才穿上带词条装备、学到第二招的那次战力跳档 |
| `turn_battle_engine.cpp` `InitMonsters` | `!hasTowerContext && dungeon.scale_by_entry_level() != 0` 时，全部怪物的气血、力量乘「等级百分比 × 难度百分比」。五行幻境有自己的层数曲线，不叠加 |
| `data/schema/dungeon_table.proto` 字段 10 | 只改注释；`Dungeon.xlsx` 第 5 行列说明同步改 |
| 配表 | 109（护卫救援）与野外 202、203、205、212、213、215 打开开关 |
| `tools/balance_sim/battle_engine.py` | `ENTRY_LEVEL_SCALES`、`entry_level_scale_pct`；单测直接解析 C++ 头文件的锚点表核对，不靠人工对照 |

护卫救援（109）的入场等级恒为 30：match 在两条入口都强制带上免费预设（单人 `ResolveFreePresetContext`，组队 `freezeFreePresetFormationContextTx`），scene 按 `RankedRule.competitive_level` 生成快照。开关仍然打开，以后改预设等级，首领会跟着变，不用重标。

入场等级取本局玩家的最高等级（已有的 `referenceLevel`，也用来算怪物的减伤系数），高等级带低等级时按高等级算，防止「小号开本、大号代打」。整数运算：先乘后除，最大乘积约 24000 × 5 × 91800，远小于 2^63；结果不小于 1。

### 2.5 仿真器

**并行，且结果与核数无关**。`run_all.py --jobs N`。每个任务是一小块对局（同一对阵、同一配装档、最多 40 局），自带种子 `{总种子}/{场景}/{甲}/{乙}/{档}/{第几块}`，不共享随机数；工人只读表、不留状态，结果按任务顺序累加。所以：

- 1 个进程和 26 个进程的结果逐位相同（`test_results_do_not_depend_on_worker_count`）；
- 可以水平扩展：任务之间没有依赖，以后局数再多，按同样的切法分到多台机器跑，再把胜场和局数相加即可；
- 全量仿真单进程要 21 分钟；现在局数多了约四成，20 个进程约 7 分钟。

**场景**（`combat_sim.py`）：

| 场景 | 量什么 | 为什么这样组 |
|---|---|---|
| 论剑 1v1、3v3（30 级） | 每个人物预设、每个宝宝预设 | 每侧每人独立随机抽预设，同一抽样左右互换各打一局 |
| 物法易势 5V5（30 级） | 同上 | 免费预设真正的主场。`Battle(polarity=True)`：开局随机一系强势，每两回合换系，同系直接主伤害 ×1.15，16 回合打满判平，战意渐盛因此从第 9 回合起 |
| 门派 1v1、3v3（60 级） | 每个门派 | 3v3 用七种均衡队伍，站位每局随机；一队全输出对一队带治疗不是门派差距 |
| 秘籍 3v3（85 级） | 六个流派、五种阵法 | 每队都是一物理、一法系、一治疗，三只宝宝相同，站位每局随机，差距只来自领队的打法；两档开场各打一半 |
| 逐季环境（85 级） | 每一季开放后的六个流派 | 全队每人都带本季同系免费直伤技；没开放的赛季也量 |
| 门派单刷 | 四个门派在每个小怪副本适用等级的两头，外加首领试炼 1、7、9 级 | 只量一个代表等级会漏掉低等级过不去的情况；玩家 10 级战力跳档，前几级要单独量 |
| 护卫救援（30 级） | 九种免费预设组合单人，外加 2～5 人随机组合：胜率、回合数、6 回合内完成率 | 这个玩法恒用免费预设开局，量玩家自己的角色没有意义（`run_guardian_rescue`） |

**场景要照真实入场方式搭**。加一个玩法之前，先在代码里查清三件事：match 给它带自己的角色还是免费预设，每侧几人，引擎有没有专属规则或回合上限。这一轮漏查过两次：护卫救援拿玩家自己的角色标定，首领血量定高一倍多；免费预设只量 1v1、3v3，漏了 5V5（策划文档 2.1、2.8）。

**3v3 站位必须随机**（`_build_class_squad`、`_build_scroll_team`）。仿真玩家先打气血比例最低的敌人，开局大家都是满血，于是人人先打名单里的第一个。原来名单顺序是写死的：门派队里破军永远排第一，秘籍队里领队永远排第一，等于指定了谁挨第一轮集火。这个错误藏得很深，因为各项极差都在线内，数值就是照着它标定的；直到写报告时发现门派队伍之间差到 35 个百分点才查出来。打散之后，秘籍 3v3 的真实极差是 26.5%，于是重新标定了一遍（策划文档 2.1、2.4）。

- 真实对局的站位按进队顺序，和流派无关，所以随机是对的口径；
- 每队正好一物理、一法系、一治疗，随机站位也等于把「先打物理」「先打法系」「先打治疗」三种集火习惯各算三分之一；
- 论剑 3v3 每人独立抽预设，站位本来就随机，不受影响；
- 单测 `test_squad_seats_are_shuffled` 守住：队里每个门派都轮得到一号位，宝宝跟着主人走。

**选招**（`choose_action`）这轮改了三处，都是为了让仿真玩家像真人一样打：按技能表的对人伤害百分比计分；直伤附带的持续伤害也计分；解毒、灭火只由治疗做，被控制的队友才人人都救。最后一条的来历见策划文档 2.6。

### 2.6 配表补丁与自动检查

- `tools/scripts/battle_balance_round4_xlsx_patch.py`：幂等，逐格核对旧值，既不是旧值也不是新值就停下、一处不写；写盘走 `xlsx_atomic_save`（临时文件、落盘、确认原表没被别人改过、再替换），存后读回核对。
- 第三轮脚本的 `LATER_ROUND_CELLS` 登记了被第四轮改掉的格子，按顺序重跑两份脚本都是 0 改动。
- `.github/workflows/balance-checks.yml`：每次推送和合并请求跑仿真器单测与 `verify_turn_balance.py`。红了怎么办写在文件头。
- 2026-12-24 补：同一个补丁脚本删掉 `Class` 表没做完的 5～9 号行；`verify_turn_balance.py` 加一条 `class_seed_skills_belong_to_class`，每个职业的初始技能必须是本职业的。来历见 [class-skills.md](class-skills.md) §3.3。

## 三、思想分析

- **谁的问题动谁的杠杆**。只有一种打法强，动那种打法的对人系数；规则本身让一类打法占便宜，才动引擎常量。打怪和对人战的杠杆分开，互不牵连。
- **同一件事只写一处**。预设技能查表；阵法数值以 C++ 为准，说明与仿真由单测核对；等级曲线以 C++ 为准，仿真单测直接解析头文件。
- **让错误在自动检查里出现，而不是在玩家手里**。这轮发现的两个打不过的副本，都是现成的校验脚本能抓到的，只是没人跑。所以把脚本接进 CI，并补上「每个副本量等级两头」的单测。
- **缩放代替固定值**。野外谁都能进，固定血量照顾得了新人就照顾不了老手；同一条曲线同时解决两头，也不用给每个等级段各配一套怪。

## 四、漏洞分析

| 风险 | 处理 |
|---|---|
| 表和程序不是同一版：新程序配旧表时开关列为 0，野外又变回固定值；旧程序配新表时 211～219 的血只有原来的六成 | `BattleTableFingerprint` 覆盖 Skill、Buff、Dungeon、Monster，跨区对局指纹不一致会被拒；野外是单人本，仍要求表与程序同批发布 |
| 改预设后，以前存下的残局禁了一个预设里已经没有的技能 | 开局时 `ValidateSpec` 返回 `ErrPuzzleSpecInvalid`，C++ 再挡一道；作者重新选禁招保存即可。不自动下架：残局还在，只是要改一处 |
| 共用冷却让「带多个控制」变得没意义，玩家看不懂为什么另一招也灰了 | 技能说明写明对人战的命中与目标限制；冷却显示走现有的 `skill_cooldown_rounds`，客户端会显示剩余回合 |
| 混乱、封印被复制、镜像、被动触发时绕过上限 | 上限在 `SelectConfiguredTargets`，复制施放也走它；被动触发的控制都是单体 |
| 开着缩放的副本里加了一只血量很低的怪，1 级时乘 5% 变成 0 | 结果取 `max(1, …)` |
| 有人给首领试炼以外的「困难」副本打开开关 | `battleDifficulty >= 2` 时同样乘困难倍数，行为与首领试炼一致；表里目前没有这样的副本 |
| 5V5 的预设按「物势、法势都加 15%」标定，旧引擎做不到：它把法势存成 0，和「没有易势」是同一个值，那一半回合没有加成，也不出横幅 | 12-22 由另一个窗口修掉（`kPolarityPhysical`、`kPolarityMagic`，单测 `PolarityRotationBoostsEachDamageTypeInItsOwnPhase`）；仿真从一开始就是修好后的口径。这处修复、预设和表要同批发布 |
| 引擎对「没有职业技能的职业」仍认旧占位技能，它基础伤害 `100 × 等级`、没有对人系数（12-24 查出） | 在 scene 侧断掉来源：`IsActiveFor` 不再放行旧占位技能，发种子前先判本职业能不能用。引擎不加过滤：宝宝与怪物也走同一条判定，引擎分不清来源（[class-skills.md](class-skills.md) §3.3） |
| 客户端可以在场景里对别的玩家实时施法，对人规则一条都不经过（12-24 查出） | 客户端入口拒绝以别的玩家为目标：`PlayerSkillSystem::IsSceneCastTargetAllowed`（同上 §3.4） |
| 仿真玩家和真人打法不同 | 平衡结论只在仿真玩家的打法下成立。上线后按真实胜率复核，边界写在策划文档第四节 |

## 五、步骤分析

1. 引擎规则与常量 → 仿真器同名实现 → 两边各补单测。
2. 技能表加两列 → 导表 → 引擎读列。
3. 预设改动 → Go、C++、Unity 去掉手抄名单 → `rule_version` 加一。
4. 仿真拆成独立任务 → 并行 → 单测保证与核数无关。
5. 定数值 → 补丁脚本 → 校验脚本 → CI。

顺序不能反：没有第 4 步，每调一次数值要等二十多分钟，第 5 步做不完。

## 六、执行步骤

已完成（Claude）：上面全部代码、配表、仿真器、单测代码、CI、文档。

待执行（Gemini，命令与红了怎么办见 `docs/PROGRESS.md` 2026-12-22 第四轮条目）：导表 → `proto-gen-run` → 编译 battle、scene、match → C++ 与 Go 单测 → 仿真器单测与 `verify_turn_balance.py` → 客户端同步表与编译检查。

### 单测清单

| 测试 | 覆盖 |
|---|---|
| `season_battle_test.cpp` `PvpActionControlHitsOnlySelectedTargetWhilePveKeepsGroup` | 单挑只控所选目标，打怪仍群控 |
| `PvpTeamActionControlHitsTwoTargetsAndSharesCooldown` | 每侧 3 人时控 2 个；其余控制技一起进冷却 |
| `PvpActionControlChanceFactorLowersLandingRateInPvpOnly` | 对人战命中 ×0.8，打怪不变 |
| `PvpSkillDamagePctScalesPvpDamageOnly` | 对人伤害百分比只在对人战生效 |
| `PetPvpValuePctScalesPetCastInPvpOnly` | 只有宝宝施放、只在对人战乘 |
| `FormationSpeedAppliesToPlayersOnly` | 阵法速度不加宝宝 |
| `BossTrialScalesBossAndGuardsByEntryLevelAndDifficultyOnlyWhenDungeonOptsIn` | 首领试炼缩放，含 1、3、7 级 |
| `OrdinaryDungeonScalesMonstersByEntryLevelOnlyWhenItOptsIn` | 普通副本开关开、关各一次 |
| `go/match/internal/puzzle/spec_test.go`、`ranked/catalog_test.go` | 禁招按预设目录校验；兜底目录与表同值 |
| 客户端 `TacticalPuzzleClientTests.cs`、`TrialJournalClientTests.cs` | 可禁技能来自预设表；救援显示的怪物编号 |
| 客户端 `SkillLoadoutDraftTests.cs` `ClassTemplatesMatchTheRecommendedAllocationTable` | 方案页四个门派的加点模板与 `AttributeAutoPlan` 表同值 |
| `cpp/tests/skill_test/player_skill_book_test.cpp` `SupportPreviewUsesAuthoritativeLevelCurvePassiveAndModernDuration` | 悬壶济世的治疗加成改为 40%，面板预览 1200 → 1680 |
| `player_skill_book_test.cpp` `LegacySkillsAreInactiveForEveryClass` | 旧占位技能对 0、1、5 号职业都不生效；没开放的职业拿不到初始技能（12-24） |
| `skill_test.cpp` `SceneCastTargetAllowsAnyoneButAnotherPlayer` | 实时施法不能选别的玩家，自己与 NPC 可以（12-24） |
| `tools/balance_sim/test_balance_sim.py`（22 条） | 与引擎逐条对齐，含物法易势轮换；锚点表、阵法、说明文字同值；四个门派在副本等级两头和首领试炼 1、7、9 级都过；九种免费预设组合都能过护卫救援；3v3 站位随机；与核数无关 |
