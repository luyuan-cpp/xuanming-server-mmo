# 《五行奇谈》「万法同源 · 技能克隆」公平竞技玩法与全端工程设计（V1）

> 日期：2026-12-07  
> 状态：**设计完成（待负责人确认后进入多仓实施）**  
> 上位红线：[项目设定](project-vision.md) · [官方 95:5 与时间保值总纲](economy-95to5-time-value-v1.md) · [全局玩法统一收口总账](gameplay-unified-design-v1.md)  
> 复用前置：[战前技能禁选 V1](battle-prep-skill-ban-v1.md) · [论剑 V3 战前明牌变阵](ranked-play-v3-tactical-prep.md) · [五行玩法三大扩展 V1](wuxing-gameplay-expansions-v1.md) · [论剑 V1 修复版](season-pvp-lunjian-v1-repaired.md)  
> 适用仓库：`xuanming-server-mmo-cpp`（C++ `battle` / `scene` + Go `match` 权威源）、`mmorpg-client`（Unity 客户端纯 C# 模型与 UGUI）、`xuanming-server-mmo`（Java 独立版对账）、`xuanming-server-mmo-python`（Python 平替版对账）

---

## 一、需求分析

### 1.1 意图与为什么做
《五行奇谈》的核心特色是无职业锁死的**自由技能体系**（现役已覆盖 59+ 项常驻事件化主动技与各季免费赛季主动技）。在现有「正式人宠会武（真实养成）」与「物法易势 5V5（6 套固定免费预设）」之外，引入**「万法同源 · 技能克隆」纯公平娱乐模式**：

1. **彻底消除装备/养成/选角门槛，开局投票即享 100% 镜像公平**：所有参战者以完全一致的免费双修均衡属性进场，开局 20～25 秒投票决定本局全场共享的技能组合，敌我双方技能栏完全一致，胜负纯粹取决于出招节奏、目标集火、解控/护盾时机与团队配合。
2. **用一套底座同时满足 3 种高差异趣味子玩法（负责人拍板 1/2/3 全要）**：
   - **子模式 1 · 镜像百法（全场共投 4 招）**：敌我共同投出 1 组 4 招核心技能，每局都是全新的“临时命题作文”。
   - **子模式 2 · 暗弈共池（双边暗投 2+2 拼池）**：A 队暗投 2 招 + B 队暗投 2 招，亮牌去重合并为全场共享池——既有心理博弈，亮牌后双方依然 100% 相同。
   - **子模式 3 · 万法归一（单技能极限克隆）**：全场共投唯一 1 个主打伤害技能，冷却压缩至 ≤1 回合、蓝耗折半，3～5 分钟高爽快度爆笑快局。
3. **零打卡、零数值付费、天然盘活合规纯外观**：挂入娱乐轮换场（冷启动支持 1V1 / 3V3 聚人秒排，可表扩 5V5）与《道友切磋坊》（1V1 好友随时自选 3 种规则），不计正式 Elo、无每日签到/打卡；且全场 6～10 人同屏施放同一套技能，天然成为衣柜外观与 `SkillVfxCosmetic` 技能特效皮肤的高光展示舞台。

### 1.2 目标、非目标与反目标
- **目标（Goals）**：
  - 一套统一协议与引擎底座同时承载 **3 种克隆投票规则**（`SKILL_CLONE_GLOBAL_SET = 1` / `SKILL_CLONE_TEAM_SPLIT = 2` / `SKILL_CLONE_SINGLE_SKILL = 3`）。
  - 入口双覆盖：**娱乐轮换公共匹配队列（`MATCH_MODE_SKILL_CLONE = 13`）** + **《道友切磋坊》（`MATCH_MODE_PVP_CHALLENGE` 1V1 自定义随时任选 3 种）**。
  - **零新 RPC、零新消息号、零新数据库表、零修改 `RankedPreset.xlsx` / `RankedRule.xlsx` 指纹**，完整复用既有 `BattlePrepState` / `UpdateBattlePrep` / `BuildCompetitiveBattleSnapshot` / `BattleReplayRecorder`。
  - 100% 数值镜像公平（同级、同血蓝、物法双攻相等、同防御、同速度、屏蔽局外阵法与赛季印差、每回合确定性公平破平速），战后零污染玩家场外存档与技能。
  - 兼容重连、公开观战与《名局录》战报回放（含「看配装」准确展示亮牌后的最终克隆技能）。
- **非目标（Non-Goals）**：
  - 不计正式论剑 Elo、不进正式赛季排行榜、不开启 3 Ban / 护招（避免投票环节冗长）。
  - 不做多轮交替选人大厅，不新增独立匹配微服务。
  - 不在克隆模式中混入玩家自养装备、灵宠或个人阵法属性差。
  - 首版复用既有 UGUI 战前技能网格与道家控件，不强依赖新美术生图（后续如需专属入口徽章可单独交付 Codex 切片）。
- **反目标（Anti-Goals）**：
  - 物攻模板投出法术技能（或法攻模板投出物理技能）导致面板失衡。
  - 单技能极限克隆投出纯治疗/纯护盾/纯复制（`A41 玄镜映法`）/限次自爆技导致死局或 20 回合平局。
  - 同速镜像局因 `actor_id` 大小固定导致老账号永远先手。
  - 3 种模式拆成 3 个独立 5V5 队列导致冷启动互相抽血排不到人。
  - 战报回放「看配装」残留投票前的占位技能而非最终克隆技能。

### 1.3 五问准入自检（[project-vision.md §二](project-vision.md)）

| 准入问题 | 核验结论 |
|---|---|
| **1. 普通零氪玩家（反「上班」）** | 0 装备门槛、0 技能解锁门槛（未学过的技能也能投票并在本局使用）、0 每日打卡/定时强制在线，有 5 分钟就能随时排一局或找好友切磋 1V1，不上线零损失。**通过**。 |
| **2. 个人开发者收入** | 不送工作室任何可交易货源，不影响官方 95:5 商业化底座；且完整保留角色衣柜外观与 `SkillVfxCosmetic` 技能特效皮肤，同场飙同一大招天然放大纯外观直购展示价值。**通过**。 |
| **3. 物价与长期循环** | 公共匹配沿用现役 `MATCH_MODE_POLARITY_5V5` 口径（并入阶段一 660 / 阶段二周 150 全绑定战利材料总账 + 负/平局四重防挂机门槛，0 可交易产出；经验、银两也按这一口径：胜 1,300 / 1,000，达标平负 800 / 500，`BattleProgressionReward` 第 21、22 行。这两行 2026-12-25 才补上，之前公共场打完经验、银两都是 0）；切磋坊克隆局 0 材料/0 银两/0 消耗，绝不引入刷料口子。**通过**。 |
| **4. 防骗与资产安全** | 纯战斗临时快照隔离，绝不读取或修改背包消耗品、装备耐久、已学技能或战法方案；无任何交易或对赌逻辑。**通过**。 |
| **5. 商店与平台过审/防下架安全** | 纯玩法与配置驱动，无新增付费/广告/外链/UGC 输入，文案全走国际化表 `UiText` / `ServerText`。**通过**。 |

---

## 二、设计分析

### 2.1 三种投票子规则与引擎行为口径

| 枚举 (`SkillCloneRuleKind`) | 中文名 | 投票窗 | 每人提名 | 投票可见性与聚合规则 | 最终全员技能栏（敌我 100% 一致） | 回合上限与加速规则 |
|---|---|---|---|---|---|---|
| `SKILL_CLONE_GLOBAL_SET = 1` | **镜像百法**（全场共投 4 招） | **25 秒**（全员锁定秒开） | 有序 `1..4` 招（下标 0 最高顺位） | 同队互见、对手盲选；亮牌按**全场所有真人总票数**取前 `4` 招 | 胜出 **4 招**（若 0 伤害技自动补 `10002 横戈裂岳`）+ `10015 太虚澄心` + 普攻/防御 | **16 回合**；第 9 回合起「战意渐盛」（伤 +10%/疗盾 -10%） |
| `SKILL_CLONE_TEAM_SPLIT = 2` | **暗弈共池**（双边暗投 2+2 拼池） | **25 秒**（全员锁定秒开） | 有序 `1..2` 招（下标 0 最高顺位） | 队内实时聚合预览、对手严密盲选；亮牌取 **A 队前 2 招 ∪ B 队前 2 招**去重合并 | 合并后的 **2～4 招**（撞车保留去重池，不乱塞陌生技；若 0 伤害技自动补 `10002`）+ `10015 太虚澄心` + 普攻/防御 | **16 回合**；第 9 回合起「战意渐盛」 |
| `SKILL_CLONE_SINGLE_SKILL = 3` | **万法归一**（单技能极限克隆） | **20 秒**（全员锁定秒开） | 单选 `1` 招（极限单技伤害池） | 同队互见、对手盲选；亮牌按**全场最高票**决出**唯一 1 招** | **唯一 1 招**（享「万法归一·急律」：**有效冷却 `min(1, rawCd)`、蓝耗折半**）+ `10015 太虚澄心` + 普攻/防御 | **12 回合**；第 5 回合起「战意渐盛」（3～5 分钟快节奏） |

#### 确定性聚合与平票/弃权兜底（C++ / Java / Python 逐位一致）
1. **子模式 1（全场共投 4 招）**：汇总全场所有非 AI 玩家提名 `s`：
   - ① `totalVotes(s)` 降序 → ② `bestSlotRank(s)` 升序 → ③ `SplitMix64(battleSeed ^ kPrepCloneGlobalSalt ^ uint64(s))` 升序 → ④ `s` 升序，取前 `min(count, 4)` 项。
   - **严格无阵营/无 ID 偏向**：跨队汇总不参考 `isTeamCaptain`、`teamIndex` 或 `player_id`。
2. **子模式 2（双边暗投 2+2 拼池）**：每队独立执行 `AggregateTeamCloneVotes(teamIndex, maxSlots=2)`：
   - ① `teamVotes(s)` 降序 → ② `bestSlotRank(s)` 升序 → ③ `nominatedByCaptain(s)` 降序（仅限组队开黑同队平票裁决）→ ④ `SplitMix64(battleSeed ^ kPrepCloneTeamSalt ^ (uint64(teamIndex) << 32) ^ uint64(s))` 升序 → ⑤ `s` 升序。
   - 亮牌分别冻结 `team_a_cloned_skill_ids`（0..2）与 `team_b_cloned_skill_ids`（0..2），合并去重升序生成 `cloned_skill_ids`。
3. **子模式 3（单技能极限克隆）**：汇总全场单选票 `s`：
   - ① `totalVotes(s)` 降序 → ② `SplitMix64(battleSeed ^ kPrepCloneSingleSalt ^ uint64(s))` 升序 → ③ `s` 升序，取第 1 名。
4. **全员未投票 / 单边弃权安全兜底（零空栏、零判逃）**：
   - 子模式 1 全场 0 票：按 `SplitMix64(battleSeed ^ kPrepCloneFallbackSalt ^ s)` 从综合池确定性补足 4 招（并确保至少含 2 个伤害技）。
   - 子模式 2 某队 0 票：仅为该空队按确定性哈希从综合池补足 2 招；若最终合并池仍无伤害技，自动追加 `10002 横戈裂岳`。
   - 子模式 3 全场 0 票：按确定性哈希从极限单技池抽 1 招。

### 2.2 候选技能池：`Skill.xlsx` 位图列 `clone_pool_mask = 64`
严格遵循位图优先规范（`docs/rules/bit-storage-and-table-ids.md`）与 schema 末尾追加原则，不在代码中硬编码技能 ID：

| `clone_pool_mask` 位 | 数值 | 含义 | 准入规则 |
|---|---:|---|---|
| `0` | `0` | 不入克隆池 | 排除旧职业技、被动/追击/开场、纯宠物技（`caster_mask == 2`）、限次/自杀血耗技（`max_battle_uses > 0 \|\| health_cost_mode > 0`）、保底自带的 `10015 太虚澄心`、以及镜像下无意义的 `10041 玄镜映法` |
| `bit 0` | `1` | **综合克隆池**（子模式 1 & 2） | 全部合法人物主动技（`battle_model == 1 && ability_kind == 1 && (caster_mask & 1) != 0`），自动按 `season_id == 0 \|\| season_id == battleActiveSeasonId` 纳入当季免费赛季主动技；若切磋开启 `ban_control_skills`，引擎自动剔除 `IsControlSkill(*row)` |
| `bit 1` | `2`（通常填 `3 = 1\|2`） | **极限单技克隆池**（子模式 3） | 必须是 `bit 0` 子集，且要求具备独立击杀能力（直伤 / 群攻 / 毒火爆发，排除纯治疗、纯护盾、纯增益、纯净化、纯零伤控场），精选约 20～24 招（如 `10002/10003/10006/10008/10019/10029/10030/10031/10039/10105/10106/10111..10114/16001/16002/16006` + 当季攻击赛季技） |

- **UI 页签零新增列**：复用现有 `ban_pool_category`（1 控场障碍 / 2 爆发与毒火 / 3 辅助与护盾）分组展示；对于 `ban_pool_category == 0` 但入克隆池的经典基础主动技（`10002/10006/10010`、`16001..16007`），前端按 `action_tags` 归类（物法攻→页签 2，治疗/辅助→页签 3）。（2026-12-18 修订：`16001..16007` 已补页签——`16001/16002/16006` 为 2、`16003/16004/16005/16007` 为 3，见 [禁选文档](battle-prep-skill-ban-v1.md) §3.2——按页签本身分组；按 `action_tags` 归类的只剩 `10002/10006/10010`。）

### 2.3 100% 数值镜像底座（零 `RankedPreset.xlsx` 修改、零指纹漂移）
1. **统一免费底板 + 纯身无宠**：
   - 克隆模式下 `match` 为全员冻结相同的免费人物预设（`character_preset_id = 101`, `pet_preset_id = 0`），`Scene.PrepareBattle` 复用既有 `BuildCompetitiveBattleSnapshot(..., allowEmptyPet = true)`（原仅给战术残局开，现扩充 `|| isSkillClone`），**全员无出战灵宠**——单回合聚焦人物技能博弈，5V5 场上 10 单位而非 20 单位，节奏提速一倍，且彻底杜绝“单技能克隆里宝宝带 4 个技能喧宾夺主”。
   - 保留玩家衣柜外观（`appearance_id`）与技能特效皮肤（`SkillVfxCosmetic`）。
2. **物法双修镜像均一化（`TurnBattleEngine::Initialize` 内 10 行完成）**：
   - 对所有人物单位将 `physical_attack` 与 `magic_attack` 统一设为 `max(physical_attack, magic_attack)`，彻底解决“物攻模板投出法术技能刮痧”的致命失衡；
   - 强制将本局 `teamAFormationId = 0`、`teamBFormationId = 0`（屏蔽局外阵法属性差与五行克制），并清空 `season_seal`（零外挂差异）；
   - 不改 `RankedPreset.xlsx` / `RankedRule.xlsx`，`ComputeConfigFingerprint()` 零变化，绝不影响活跃赛季排位！
3. **同速公平出手序（直接命中既有机制）**：
   - `TurnBattleEngine::BuildTurnOrder()` 在 `UsesFreePreset() == true` 时已启用 `RankedTurnTieKey(battleSeed, roundIndex, actor_id)`，同速单位每回合按确定性哈希公平重排，彻底消除“老账号小 ID 永远先手”。
4. **子模式 3「万法归一·急律」数值规则**：
   - 仅在 `skillCloneRule == SKILL_CLONE_SINGLE_SKILL` 且施放的是本局唯一克隆技能时：
     - 施放后写入冷却：`effectiveCooldown = std::min<uint32_t>(rawCooldown, 1u)`（原 CD 0 仍为 0；原 CD 2～4 压缩至 1，保证隔回合即可再轰大招）；
     - 蓝耗：`effectiveManaCost = rawManaCost / 2`（整数向下取整，配合保底 `10015 太虚澄心` 绝不空蓝罚站）。
5. **亮牌覆盖技能栏与战报回放同步**：
   - `TurnBattleEngine::FinalizePrepPhase()` 结算克隆投票后，原地清空每位人物的 `skill_table_ids` 与 `skill_ranks`，统一写入 `clonedSkillIds` + 保底 `10015`（全部 `rank = 1`），随后调用 `InitializeConfiguredAbilities()`。
   - `BattleRoomManager::FinalizeBattlePrep()` 在构造 `BattleReplayRecorder` 前刷新 `room->replayActorBuilds` 的 `skill_table_ids` 为最终克隆技能，确保回放与「一键看配装」100% 准确。

### 2.4 入口与防冷启动队列碎片化方案
- **《道友切磋坊》（`MATCH_MODE_PVP_CHALLENGE`，1V1）**：随时任选全部 3 种克隆子模式（勾选「公平模式」后可选 `关闭 / 镜像百法 / 暗弈共池 / 万法归一`，与 3 Ban 互斥），点名好友即开、零排队等待。
- **公共娱乐匹配场（`MATCH_MODE_SKILL_CLONE = 13`）**：
  - `Dungeon.xlsx` 新增 3 行模板：`116`（镜像百法，`boss_trial_kind = 15`, `round_limit = 16`）、`117`（暗弈共池，`boss_trial_kind = 16`, `round_limit = 16`）、`118`（万法归一，`boss_trial_kind = 17`, `round_limit = 12`），`max_team_size = 5`、`time_limit = 720`、`allow_pet_capture = 0`。
  - `PlayMode.xlsx` 新增 3 行入口：`302/303/304`（`match_mode = 13`, `battle_config_id = 116/117/118`, `team_size_max = 5`, `allowed_team_sizes = [1, 3]`）。
  - **冷启动防碎片化默认策略**：公共娱乐场默认仅将其中 **1 行 `enabled = true`**（随娱乐轮换周期切换 116 → 117 → 118，或按需由策划改 `PlayMode.enabled` 同时放开多行；人数档默认开 `[1, 3]` 即 1V1 / 3V3 保秒排，在线增长后改表即开 `5`）。玩家想随时玩非当期轮值的另外 2 种，直接走《道友切磋坊》即可，零等待、零打卡！

### 2.5 协议与配表增量清单（零新 RPC、零新消息号、零新 DB 表）
1. **配表增量**：
   - `data/schema/skill_table.proto` & `data/Skill.xlsx`：追加 `uint32 clone_pool_mask = 64;`（纳入 `BattleTableFingerprint`）。
   - `data/Dungeon.xlsx`：追加 `116 / 117 / 118`（`boss_trial_kind = 15 / 16 / 17`）。
   - `data/PlayMode.xlsx`：追加 `302 / 303 / 304`（`match_mode = 13`）。
2. **协议增量（严格末尾追加）**：
   - `proto/match/match_service.proto`：`MatchMode` 追加 `MATCH_MODE_SKILL_CLONE = 13;`。
   - `proto/battle/battle_data.proto`：
     - 新增 `enum SkillCloneRuleKind { SKILL_CLONE_NONE = 0; SKILL_CLONE_GLOBAL_SET = 1; SKILL_CLONE_TEAM_SPLIT = 2; SKILL_CLONE_SINGLE_SKILL = 3; }`
     - `RankedMatchContext` 追加 `SkillCloneRuleKind skill_clone_rule = 14;`
     - `CustomDuelRules` 追加 `SkillCloneRuleKind skill_clone_rule = 10;`
     - `BattlePrepPlayerState` 追加 `repeated uint32 nominated_clone_skill_ids = 10;`
     - `BattlePrepState` 追加 `SkillCloneRuleKind skill_clone_rule = 14;`、`uint32 clone_vote_slots_per_player = 15;`、`repeated uint32 clone_candidate_skill_ids = 16;`、`repeated uint32 team_effective_clone_skill_ids = 17;`
   - `proto/battle/player_battle.proto`：
     - `BattleStateS2C` 追加 `SkillCloneRuleKind skill_clone_rule = 48;`、`repeated uint32 cloned_skill_ids = 49;`、`repeated uint32 team_a_cloned_skill_ids = 50;`、`repeated uint32 team_b_cloned_skill_ids = 51;`
     - `UpdateBattlePrepRequest` 追加 `bool update_cloned_skills = 9;`、`repeated uint32 cloned_skill_ids = 10;`

---

## 三、思想分析

1. **一套底座吃透三种子玩法（KISS / Ponytail 原则）**：3 种克隆规则本质上只在“候选池掩码（bit0 vs bit1）+ 聚合域（全场 vs 分队）+ 槽位数（4 / 2+2 / 1）+ 急律开关（仅子模式 3）”四项参数不同，共用同一个 `InitTacticalPrep` / `UpdateBattlePrep` / `FinalizePrepPhase` 生命周期，绝不写三套平行状态机或新增选人 RPC。
2. **公平必须做到“隐性维度全归零”**：表面上只克隆技能远远不够——物攻/法攻偏向、阵法克制、赛季印、灵宠差距、同速按 `player_id` 排序，任意一项没收口都会破坏“双方公平”的承诺。因此在 `Initialize` 统一做物法双攻等强 + 零阵法 + 零赛季印 + 纯身无宠 + 确定性破平速，才能真正实现 100% 镜像。
3. **公共池聚人与切磋全开并行**：借鉴本仓 `season-pvp-lunjian-v1-repaired.md` §1.2 D2 的冷启动经验，切忌把新娱乐玩法拆成多个空队列互相抽血；用 `PlayMode.xlsx` 表控公共轮换单池 + 切磋坊 3 种全开，兼顾秒排体感与全天候自选自由。
4. **玩法闭环与不硬扩展**：首版只做 3 种核心投票克隆与完整回放/观战/结算闭环，不硬塞“克隆段位榜 / 克隆专属货币 / 克隆每日任务 / 宠物克隆”等稀释乐趣或滑向“上班打卡”的负担项。

---

## 四、漏洞分析与防线清单

| # | 潜在漏洞 / 隐蔽 Bug | 触发路径 | 硬防线设计 |
|---|---|---|---|
| **V1** | **物法属性错配失衡** | 玩家默认 `101 破阵`（全力量 0 灵力）却投出法术技能，伤害极低 | 克隆模式 `Initialize` 强制把所有人物 `physical_attack` 与 `magic_attack` 均一化为 `max(patk, matk)`，双攻等强、敌我逐位一致 |
| **V2** | **单技能克隆选出死局/废技** | 全场投票 `青莲润生` / `太清灵盾` / `玄镜映法` / `舍身救主` 导致互刷不死或自杀 | `Skill.xlsx` `clone_pool_mask` 严格分 bit0（综合池）与 bit1（极限单技伤害池），引擎 `InitTacticalPrep` 双重校验白名单，并在子模式 1/2 出现 0 伤害池时自动补 `10002 横戈裂岳` |
| **V3** | **单技能大招 4 回合 CD 坐牢** | 投出 `10039 天崩裂岳`（CD=4）后 3 回合只能平 A | 子模式 3 对唯一克隆技能开启「急律」：`effectiveCd = min(1, rawCd)` 且蓝耗折半，叠加 12 回合上限与 R5 起战意渐盛 |
| **V4** | **同速按 `actor_id` 固定先手** | 全员同模板同速，若退回 `actor_id` 升序则小 ID 永远先手 | `UsesFreePreset() == true` 强制命中 `BuildTurnOrder()` 中按 `(battleSeed, roundIndex, actor_id)` 的确定性公平破平速 |
| **V5** | **战报「看配装」显示投票前旧技能** | `BattleRoomManager` 在建房时已预采 `replayActorBuilds`，亮牌改写 `actor.skill_table_ids` 后若不刷新则回放摘要失真 | 在 `BattleRoomManager::FinalizeBattlePrep` 构造 `BattleReplayRecorder` 前，按亮牌后的最终 `actors` 重刷 `room->replayActorBuilds` |
| **V6** | **对手在投票期抓包偷窥己方提名** | 子模式 2（暗弈共池）需要双方盲选，若 `BattlePrepState` 下发敌方 `team_states` 即泄密 | 沿用 `PopulatePrepStateForViewer` 既有红线：仅投影同 `teamIndex` 的 `team_states` 与 `team_effective_clone_skill_ids`；对手与观众一律清空，直到 `FinalizePrepPhase` 统一亮牌 |
| **V7** | **切磋规则冲突注入** | 恶意客户端同时传 `skill_clone_rule != 0` 与 `use_free_preset = false` 或 `skill_ban_slots_per_team = 3` 或 `rematch_source_battle_id != 0` | Go `validateCustomDuelRules` + C++/Java/Python `TurnBattleEngine::Initialize` 两级 fail-closed 强校验，违规直接拒建房 |
| **V8** | **非法技能 ID / 重复提名 / 超槽位绕过** | 客户端在 `UpdateBattlePrepRequest.cloned_skill_ids` 塞入未开放赛季技、宠物技或重复 ID 刷票 | `UpdateBattlePrep` 严格校验 `size <= cloneVoteSlotsPerPlayer`、去重且每项均在 `cloneCandidateSkillSet` 内，违者回 `kInvalidParameter` |
| **V9** | **切磋互刷材料或污染场外技能** | 借助切磋克隆刷 660/150 材料，或战后把临时克隆技能写回 `PlayerSkillListComp` | 切磋沿用 0 材料/0 Elo 口径；克隆技能仅覆盖战斗房临时 `BattleActorState`，`BattleSettlement` 零技能回写 |
| **V10** | **跨端/四仓确定性漂移** | C++ / Java / Python 平票排序或哈希盐值不一致导致同局回放或双服表现分裂 | 统一定义 4 个固定 64 位盐值常量与四级全序规范，并在 C++ / Java / Python 各补齐同输入确定性单测 |

---

## 五、步骤分析

1. **阶段 1 · 契约与配表（权威源 `xuanming-server-mmo-cpp`）**：
   - 更新 `data/schema/skill_table.proto`、`data/Skill.xlsx`（补 `clone_pool_mask`）、`data/Dungeon.xlsx`（增 `116/117/118`）、`data/PlayMode.xlsx`（增 `302/303/304`）；
   - 更新 `proto/match/match_service.proto`、`proto/battle/battle_data.proto`、`proto/battle/player_battle.proto`；
   - 运行导表与 `dev_tools.ps1 -Command proto-gen-run`（低档模型执行生成）。
2. **阶段 2 · C++ 战斗引擎 + Scene + Go Match（权威后端闭环）**：
   - `TurnBattleEngine`：支持 `InitTacticalPrep`（收集克隆候选池）、`UpdateBattlePrep`（校验并写入提名）、`AggregateGlobalCloneVotes` / `AggregateTeamCloneVotes` / `AggregateSingleCloneVote`、`FinalizePrepPhase`（覆写人物技能栏 + 保底 + 伤害技防僵局）、`Initialize`（双攻等强 + 零阵法/零印）、子模式 3 冷却压缩与蓝耗折半；
   - `BattleRoomManager`：`HandleUpdateBattlePrep` 透传克隆提名、`FinalizeBattlePrep` 重刷 `replayActorBuilds`；
   - `Scene.PrepareBattle`：`isSkillClone` 复用 `BuildCompetitiveBattleSnapshot(..., allowEmptyPet = true)`，并对齐结算与 `battle_progression_rules.h` / `player_equipment_material_reward.cpp` / `player_travel_pass.cpp` 对 `MATCH_MODE_SKILL_CLONE` 的处理；
   - Go `match`：`catalog` 支持 `MATCH_MODE_SKILL_CLONE` 与 `allowed_team_sizes`、`global_match.go` 冻结 `RankedMatchContext{use_free_preset=true, skill_clone_rule=...}`（全员 `101 / pet=0`）、`challengelogic.go` + `global_challenge.go` 校验并透传 `CustomDuelRules.skill_clone_rule`、`battle_replay_policy.go` 开启录回放。
3. **阶段 3 · Unity 客户端（`mmorpg-client`）**：
   - 同步客户端 proto / message IDs / 表（`skill.pb` / `dungeon.pb` / `playmode.pb`）与多语言文案表；
   - 纯 C# 模型层更新 `BattleClient` / `CoreGameplayLoopClient` / `CoreGameplayLoopModels` / `WuxingExpansionModels`；
   - UGUI 接入 `SeasonRotationPanel`（娱乐轮换入口与 1V1/3V3 排队条）、`CustomDuelChallengePanel` + `BattleChallengePopup`（3 种克隆规则选择与弹窗展示）、`BattleScreen`（战前投票态复用既有技能页签网格 + 亮牌结果与急律 HUD 横幅）。
4. **阶段 4 · Java & Python 双服同步与全端验证**：
   - `xuanming-server-mmo`（Java）同步契约并实现同构引擎与匹配逻辑，更新 `PARITY.md`；
   - `xuanming-server-mmo-python`（Python）同步表/协议与同构逻辑；
   - 全端跑完 C++ `turn_battle_engine_test` + 静态门禁、Go `match` 单测、Unity `client_compile_check.ps1` + EditMode 单测、Java `mvnw test` 与 Python `pytest`。

---

## 六、执行步骤（待负责人确认后按序落地）

1. **确认与前置检查**：待当前工作区并行 `economy-95to5` 改动合入/清理完毕后，在 `xuanming-server-mmo-cpp` 确认 `git status -sb` 干净基线。
2. **落表与落协议**：
   - 编写幂等脚本为 `data/Skill.xlsx` 填充 `clone_pool_mask`（64 列）、`data/Dungeon.xlsx` 追加 `116/117/118`、`data/PlayMode.xlsx` 追加 `302/303/304`，并补 `UiText_Game.xlsx` / `UiText_Ui.xlsx` 文案；
   - 追加 `match_service.proto` / `battle_data.proto` / `player_battle.proto` 字段，执行导表与 `proto-gen-run`。
3. **C++ 与 Go 编码及单测**：
   - 在 `turn_battle_constants.h` / `turn_battle_engine.h/.cpp` / `battle_room_manager.cpp` / `player_battle.cpp` 完成引擎与房间改动，并补写专项 GTest（覆盖 3 种克隆投票、平票确定性、全员弃权兜底、0 伤害池自动补 `10002`、双攻等强、单技能 CD≤1 与半蓝耗、对手视角防泄密、战报 `actor_builds` 刷新、非法规则拒绝）；
   - 在 `go/match` 补齐 `MATCH_MODE_SKILL_CLONE` 与 `CustomDuelRules.skill_clone_rule` 校验、成局、回放策略与 Go 单测；
   - 跑 `test_cpp_no_raw_pointer_member.py`、`test_cpp_async_callback_capture.py`、`turn_battle_engine_test` 与 `go test ./...`。
4. **客户端编码与编译验收**：
   - 同步 `mmorpg-client` 的 proto / tables / localization；
   - 接入 `SeasonRotationPanel`、`CustomDuelChallengePanel`、`BattleChallengePopup` 与 `BattleScreen` 投票/亮牌 HUD；
   - 跑 `tools/client_compile_check.ps1` 与相关 EditMode 契约单测。
5. **Java / Python 对齐与文档收口**：
   - 同步 `xuanming-server-mmo`（更新 `PARITY.md`）与 `xuanming-server-mmo-python` 并跑对应测试；
   - 运行 `python tools/scripts/gen_docs_index.py` 更新 `docs/README.md` 索引，向负责人汇报全端验证证据（未经授权不执行 `git commit` / `git push`）。
