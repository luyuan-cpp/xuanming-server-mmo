# 四职业技能(class skills)服务端设计

> 2026-11-16 新技能制作策划见 [自由技能体系分类总览](../planning/skill-planning/README.md)。新方案使用公共技能池、条目判控及同效果合并；人物常规群攻五目标、普通辅助七目标，宝宝物法攻击及蚀骨毒最多敌方两目标、辅助单体。最新复活/物法反击规则也在该目录。本文继续记录现有四职业实现与旧配表事实，不表示新策划已经实现；本次仅更新入口说明，不改写历史测试结论或正式数据。

更新：2026-10-23 当前数值基线。四职业技能结构与既有协议已落地，本批仅调整 `Skill.xlsx` 数值，未改协议。
状态：当前配表已正式导出并通过独立数值设计镜像；协议库与战斗测试工程已重建，完整战斗回归 282/282 通过，联机尚未验收。
2026-11-01：§6.5 挂机自动选技已落码，未编译、未运行，待 Gemini 验证；上面的 282/282 不含它。
2026-10-19 首次实现的历史交接见 `docs/handoff/class-skills-handoff-20261019.md`（已清理，见 `ccf2840b2`），其中首次生成待办不能当成当前状态。
需求来源:客户端仓 `Docs/SKILL_LOGIC_HANDOFF.md`(2026-10-09),本文按其 §4 A/B/C/D 实施;§6 宠物技能与截图机制不在本批。

## 1. 结论先说

- 玩家技能书里的 32 个职业技能(ID 1101–1408)进了服务端权威表(`data/Skill.xlsx`),可查询(ListSkills 回完整技能书)、
  可学习 / 修习(新 RPC `UpgradeSkill`,消息号 317)、进战斗能施放(快照带等级,回合引擎按职业技能规则执行)。
- 旧的"每个号都塞 1 / 2 / 13 号占位技能"修掉了:`EnsureInitialSkills` 只按**当前职业**的 `Class.skill` 发初始技能
  (职业 1~4 = 本职业首个主动 + 首个被动,1 重)。存量号在加载时自动补初始技能;旧占位技能留档但不再生效。
- 被动加成只有一个消费者:六项二级属性与暴击由 scene 属性重算吃进去,战斗用快照里的结果,不会重复叠加;
  治疗加成是战斗专用被动,只由引擎消费。

## 2. 内容基线与配表

技能身份、名称、图标与原始内容来自 `E:/work/image/designs/class-skills-20260928/catalog.json`，首次实施时与客户端资源目录对应。
2026-10-23 起当前倍率、治疗与耗蓝以 `data/Skill.xlsx` 及正式导出表为准，不再声称与旧素材目录的数值逐项一致。
职责参考仅取[问道官方属性说明](https://wd.gyyx.cn/GameHelp/GameHelpDetail.aspx?CurrentParentId=119&GameHelpTypeID=122&ParentId=10&level=2)
（早期版本页面）与[幻唐志端游官方门派定位](https://htz.duoyi.com/)的输出、治疗、速度分工，本作数值不冒充原作精确公式。

| 表 | 改动 |
|---|---|
| `data/schema/skill_table.proto` | 追加 26..46:`class_id` `name` `description` `icon_key` `category` `unlock_level` `max_rank` `target_team` `max_targets` `mana_percent` `cooldown_rounds` `heal_multiplier` `heal_per_level` `execute_heal_threshold` `execute_heal_bonus` `restore_mana_percent` `dispel_count` `initiative` `passive_stat` `passive_percent` `buff_percent`。`class_id = 0` 的老行不读这些列,行为不变。 |
| `data/Skill.xlsx` | 追加 32 行。老列口径:主动 `skill_type = [1]`(普通施放),被动不填 `skill_type`(被动位号 0 会被导表器当空格丢掉,被动改由 `passive_stat` 非空判定);敌 / 友单体 `targeting_mode = [1]`;伤害技 `damage = "10"`;耗蓝不走 `cost_resource`(全 0),走 `mana_percent`;`cooldown_id = 0`(走 `cooldown_rounds`)。 |
| `data/Buff.xlsx` | 追加 11103 / 11104 / 11203 / 11304 / 11403 / 11404:`buff_type` 标"改哪一项"(10 物伤、11 防御、13 速度),`no_caster = 1`、`max_layer = 1`、`duration = 12`(2 回合)、tag `ClassSkillBuff`(减益另带 `Debuff`)。**幅度不在 Buff 表**,在 `Skill.buff_percent`,施加时按技能等级算定写进局内 buff。 |
| `data/Class.xlsx` | 职业 1~4 的 `skill` 种子改为 `[x01, x06]`;职业 5~9 不动(仍是旧通用技能 1)。<br>**2026-12-24 改**:职业 5~9 的行已删,原因见 §3.3。 |
| `data/tip/Tip.xlsx` | `skill_error` 段追加 7007..7013:`SkillNotInClass` `SkillRankChanged` `SkillUpgradeCountInvalid` `SkillLevelNotEnough` `SkillMaxRankReached` `SkillGoldNotEnough` `SkillUpgradeBusy`。 |

战斗配表指纹(`battle_table_fingerprint.cpp`)整表序列化 Skill / Buff,新列自动进指纹,scene / battle 两端表版本不一致仍会被开局拒绝,无需改代码。

### 2.1 当前伤害、治疗与耗蓝（2026-10-23）

三种常用三目标群攻收紧每目标倍率，保留相对于单体技的总目标数收益。伤害基数仍为 `damage = "10"`，倍率作用于对应物伤或法伤；
其后照常计算减伤、PVP 系数与技能重数加成。

| 技能 | 每目标攻击倍率 | 最多目标 | 最大法力消耗 | 冷却回合 |
|---|---:|---:|---:|---:|
| 1102 横戈裂岳 | 物伤 ×0.70 | 3 | 6% | 1 |
| 1202 紫霄雷阵 | 法伤 ×0.75 | 3 | 6% | 1 |
| 1402 回岚掠阵 | 物伤 ×0.60 | 3 | 6% | 1 |

丹心治疗以「法伤系数 + 每角色等级固定值」标定；表中为重数、治疗被动及急救阈值加成前的基础量。

| 技能 | 每目标基础治疗 | 最多目标 | 最大法力消耗 | 冷却回合 |
|---|---|---:|---:|---:|
| 1301 丹华续脉 | `法伤 ×0.30 + 等级 ×2` | 1 | 4% | 0 |
| 1302 青莲润生 | `法伤 ×0.18 + 等级 ×1` | 3 | 7% | 1 |
| 1303 玉露涤尘 | `法伤 ×0.20 + 等级 ×1`，保留驱散 | 1 | 5% | 2 |
| 1305 丹心返照 | `法伤 ×0.55 + 等级 ×3`，保留残血额外加成 | 1 | 10% | 3 |

主动每重 +2%、被动每重 +5%、等级许可规则本批不变。PVP 直接伤害仍乘 0.3（2026-12-22 起为 0.25，`1101`、`1401` 另有对人战百分比，见 [第四轮规则](../planning/balance-round4-rules-20261221.md) 2.2、2.4），治疗仍不乘此系数，故本次同步下调治疗系数并核对治疗与伤害、典型血量的比例。
法力消耗仍按上限比例取整，多目标只扣一次；加灵力增加蓝上限也会同比增加耗蓝，不能用更大蓝上限推断可施法次数必然增加。

## 3. 持久化与加载整理

### 3.1 `PlayerSkillComp.rank`(字段 3)

2026-10-23 改(混版本持久字段保护 §12.1 D5 / D6):加载与重算**不按本版本的表改写** `rank`,本版本解释不了的值原样携带、运行期按本版本的表生效。

- 职业技能:已学为 `rank >= 1`。`rank = 0` 的条目与不在列表里同义,都是**未学**:读路径都当没学,修习复用这一条(不另加条目),
  是本职业初始种子时加载期原地补到 1 重。来源可能是新版本把通用技能改成了职业技能。
- 存储重数可能高于本版本 `max_rank`(新版本调大上限后写入,或本版本下调了上限):**原样携带、不压回**,
  按 `min(存储重数, RankLimit(角色等级))` 生效(`RankLimit` 不超过本版本 `max_rank`);修习停在满重、不扣钱(见 §8)。
- 旧占位技能(1~14,`class_id = 0`、`battle_model = 0`):**对任何职业都不生效**(2026-12-24 改,§3.3)。存档里已有的条目连同 `rank` 原样携带,
  但 `HasSkill`、技能书、战斗快照都看不见。改之前是「本职业没有职业技能时照常能用」。
- 生效等级 = `min(存档等级, RankLimit(角色等级))`:GM 降级 / 回档后不会带着超限等级进战斗,存档等级本身不动(钱花过)。
  角色等级按 `playerlevel::CappedLevel(LevelComp.level)` 算(0 按 1、超过 `kMaxLevel` 按上限),存储等级不改写。
- `ReleaseSkill`(实时场景)拒绝职业被动;职业主动在场景里仍可按老实时流程施放(robot login-test 的施法用例依赖它),
  但目标不能是别的玩家(2026-12-24 改,§3.4)。

### 3.2 加载整理(`PlayerSkillSystem::InitializeOnLoad`)

调用点从 `PlayerSkillListComp` emplace 之后挪到职业 / 等级挂上之后、`PlayerAttributeSystem::InitializeOnLoad` 之前
(被动是属性重算的输入)。顺序:`SanitizeSkillList` → 按 `Class.skill` 补初始技能(幂等)。

`SanitizeSkillList` 规则(2026-10-23 起只剔除与版本无关的坏记录):
- ID 为 0、重复 ID(保留首条):剔除,每条打一行 WARN;
- **其余条目原样保留**,含条目与组件本层的未知字段;没有要剔除的条目时组件不被替换,前后序列化逐字节相同:
  - 表里没有的 ID:保留但不生效,按混版本持久字段保护 §12 防止回退版本删掉新技能;
  - 职业技能 `rank = 0`(未学)、`rank > max_rank`(按上限生效)、旧通用技能写着的非 0 `rank`(忽略):都不改写;
  - 查不到表的数量与超上限重数的数量,每次加载汇总打一行 WARN;
- **不生效但保留**:别的职业的职业技能(将来转职)、旧占位技能(旧 RegisterPlayer 遍历所有职业种子发下的 1 / 2 / 13)。
  它们留在存档里,但 `HasSkill` / 技能书 / 战斗快照 / 被动全部看不见 —— 不静默删除玩家数据,转职 / 返还上线时再定处置。
- 消费侧(`HasSkill`、`BuildSkillBook`、战斗快照、被动加成)各自按 `FindSkillRow` 查表,查不到即跳过,与 `IsConfiguredSkill` 同口径。

补初始技能(`GrantInitialSkills`):种子不在列表里时追加 1 重;已有 `rank = 0` 的种子条目时**原地补到 1 重**(复用条目,位置与未知字段不动)。
种子必须是本职业能用的技能,否则不发、打一行 WARN(2026-12-24 改,§3.3)。

技能书已拥有列表(`ListSkillsResponse.skill_list`)是**显式投影**:只带 `skill_table_id`,职业技能再带存储重数;
不 `CopyFrom` 存档条目,内部 `id` 与新版本加的未知字段不下发。目录(`catalog`)的 `rank` 是存储重数(`expected_rank` 的比较口径),
高于本版本 `max_rank` 时 `next_rank_cost = 0`、阻断原因为满重。

项目未上线(AGENTS 会话门禁),不做存档版本号与迁移脚本;上面的整理每次加载都跑,幂等。

### 3.3 没开放的职业拿不到调试技能(2026-12-24)

**问题**。`Class` 表是建角的唯一名单:登录服只查「表里有没有这个职业」(`createplayerlogic.go`)。职业 5~9 没有做,行却在表里,种子是旧占位技能 1。
改过的客户端把职业填成 5 就能建出角色,而 C++ 又规定「本职业没有职业技能时,旧占位技能照常能用」。于是这个角色带着调试技能进战斗:
基础伤害 `100 × 等级`(门派技能都是 10),只耗 40 点蓝、一回合冷却。同一套属性下,一次伤害约是门派基础技的 2.2 倍,对人约 2.4 倍
(它不吃门派技能的对人战系数)。第四轮平衡只量四个门派,对它不成立。

**为什么三处都改**。只改一处,另外两处以后还会放它进来:

| 层 | 改法 | 挡住什么 |
|---|---|---|
| 表 | 删掉职业 5~9 的行(`battle_balance_round4_xlsx_patch.py`,执行前核对整行旧值) | 建角直接被拒,回参数错误 |
| 代码 | 删掉「没有职业技能就用旧占位技能」这条分支(`player_skill.cpp` 的 `IsActiveFor`);发种子前先判本职业能不能用 | 表填错、或存档里是别的来源的职业号,也拿不到调试技能 |
| 检查 | `verify_turn_balance.py` 的 `class_seed_skills_belong_to_class`:每个职业都要有种子,种子的 `class_id` 必须等于本职业 | 以后加职业填错种子,推送时 CI「战斗数值校验」就红 |

**没采纳的做法**:
- 只把 5~9 的种子清成 0(审计报告原来的建议):行还在,仍能建出一个没有任何职业技能的角色。
- 给职业加「是否开放」开关:多一处要维护的状态。没做完的职业不进表,效果一样。
- 在战斗引擎里过滤旧占位技能:引擎拿不到「为什么会有这个技能」,而且实时施法、技能书仍然认它。

**旧占位技能的行为什么不删**。实时施法流程的单测(`skill_test.cpp`)用 1、2、3、4、13 号行当样本;现在没有任何玩家能激活它们。

**以后加新职业**:先做完它的职业技能,再在 `Class` 表加行,种子填 `[x01, x06]` 这样的本职业技能。顺序反了,CI 会拦。
已存档的职业 5~9 角色(只可能是本地测试号):基础属性按表里第一行算,没有职业技能;项目未上线,直接清库即可。

### 3.4 场景里的实时施法不能选别的玩家(2026-12-24)

**问题**。`ReleaseSkill` 以前只校验目标「在同一场景、没冻结、不在战斗里」。场景里现在没有可攻击的 NPC,唯一能选的目标就是别的玩家;
职业主动走这条路时没有冷却(它们用的是回合冷却 `cooldown_rounds`)、不耗蓝、不乘对人系数。正式客户端没有调用入口,但改过的客户端可以在主城
连续施法,把任何人的气血打到 0。气血会存盘,也会带进下一场普通战斗;0 血时进不了野外和普通副本,要重新登录才恢复。

**做法**。客户端请求进来时先判目标:`PlayerSkillSystem::IsSceneCastTargetAllowed`,别的玩家一律拒绝(`kSkillInvalidTarget`),自己和 NPC 照旧。
玩家之间只在回合制里交手(切磋、匹配)。判定放在客户端入口,不放进 `SkillSystem`:引擎内部的施法流程(怪物、以后的实时对战)不受影响。

**没采纳的做法**:
- 整个关掉 `ReleaseSkill`:robot 登录冒烟用它验证「施法进入战斗状态、脱战后要离开」,关掉就少一条回归。
- 放行施法、落点时不扣血:别人会看见自己被打却没事,也照样能刷屏。

**对自己放,有害的一下不落在自己身上**(2026-12-25)。堵掉别的玩家以后,能选的目标只剩自己,于是同一个洞换了个样子:对自己连放攻击技能,
气血照样能打到 0,照样进不了野外和副本。做法是放行施法、只在落点挡:目标就是施法者时,`HandleSkillSpell` 不结算伤害,
`TriggerSkillEffect` 跳过带 `Debuff` 标签的效果,增益照挂,前摇后摇照走。
- 不在入口拒绝「攻击技能对自己放」:robot 登录冒烟靠它验证施法与脱战,入口也没法只看表就分清有害无害(同一招可以又有伤害又带增益)。
- 判据用「目标 == 施法者」,不看是不是玩家:怪物的技能打到自己,同样没有道理。

**以后要开放实时对战**,先补齐敌我判定、安全区、对人系数、实时冷却与耗蓝,再改入口这一个函数;落点「不伤自己」的规则不用动。

单测 `SkillUtilTest.SceneCastTargetAllowsAnyoneButAnotherPlayer`、`SkillUtilTest.HarmfulPartOfASkillNeverLandsOnItsCaster`(12-25,还没运行)。
robot 的两处施法改成对自己放。

## 4. 协议

| 消息 | 字段 | 说明 |
|---|---|---|
| `ListSkillsResponse` | 3 `catalog`、4 `player_level`、5 `class_id`、6 `currency_balance` | `skill_list`(2)保留,只放**现在能用**的条目(robot / 旧客户端拿它当可施放列表);`catalog` 是当前职业完整目录(按 id 升序,未学 rank = 0)。 |
| `SkillCatalogEntry` | 1..18 | 展示投影 + 本角色 `rank` / `rank_limit` / `next_rank_cost` / `upgrade_block_tip_id`(0 = 现在可修一重)/ `duration_rounds`。`icon_key` 是 Resources 相对键(`UI/Skills/1101`)。 |
| `UpgradeSkillRequest` | 1 `skill_table_id`、2 `expected_rank`、3 `count` | 修习者由会话确定;count 只收 1 / 10。 |
| `UpgradeSkillResponse` | 1 `error_message`、2 `state`、3 `upgraded_count`、4 `stop_tip_id` | 整笔拒绝才填 error;部分成功填 stop_tip_id;无论成败 state 都是处理后的完整技能书。 |
| `rpc UpgradeSkill` | 消息号 **317** | origin/main 的 `proto/message_id.txt` 0..316 无空洞,生成器只会发 317;已先登记,客户端 `MessageIds.UpgradeSkill = 317` 同号。 |
| `BattleBuffEntry` | 6 `stat_percent`、7 `applied_round` | 职业技能增减益的局内幅度与施加回合;快照带进来的 buff 一律清零这两个字段。 |
| `BattlePlayerSnapshot` | 21 `skill_ranks` | 已学职业技能(含被动)的生效等级。避开 `combat = 20`。 |
| `BattleActorState` | 28 `skill_ranks` | 引擎复核后的本局等级。避开 `combat = 27`。 |
| `BattleEventItem` | 15 `optional sint64 mana_delta` | 法力实际变化(负消耗 / 正恢复 / 0 无变化),只在 MANA / ITEM 上带。避开 `hit_kind = 14`。 |

## 5. 纯规则(`cpp/libs/services/battle/system/class_skill_rules.h`)

scene 与 battle 共用,零 ECS / 零表依赖:
- `RankLimit(level, unlock, max) = level < unlock ? 0 : min(max, 1 + (level − unlock) / 2)`;`EffectiveRank = min(存档, RankLimit)`。
  存档重数高于 `max` 时生效值不超过 `max`(例:`EffectiveRank(15, 30, 1, 10) = 10`);`level` 由调用方先过 `playerlevel::CappedLevel`。
- `UpgradeCost(n, unlock) = 100 × n² + 10 × unlock`(银两,`kCurrencyGold`)。
- 等级系数:主动伤害 / 治疗与辅助(增减益幅度、回蓝)每重 +2%,被动每重 +5%。
- `ManaCost = ceil(maxMana × mana_percent)`,比例 > 0 至少 1。
- `PlanUpgrade`:逐重修,碰到满重 / 等级上限 / 余额(扣完前几重后的余额)即停,返回步数、终级、总价、停止原因。
  每一步先判满重:起点 `currentRank >= maxRank`(含高于本版本上限携带的存储重数)时一步不走、总价 0、停在 `kMaxRank`,不会算 `rank + 1` 回绕。
- 比例运算用百万分之一整数算法(`CeilRatio` / `FloorRatio`):`0.07 × 100` 不会因浮点误差进成 8,且跨平台逐位一致。

## 6. 战斗

### 6.1 快照与复核
scene `PlayerSkillSystem::FillBattleSnapshot`:`skill_table_ids` 放能施放的(生效的职业主动与自由技能;2026-12-24 起不再有旧占位技能),`skill_ranks` 放全部生效技能等级。
引擎 `InitPlayers` 再按同一规则复核(表里有、职业对、夹到等级上限,0 级丢掉),职业技能在 `skill_ranks` 里没有正等级就不算拥有;宝宝不收职业技能。

### 6.2 施放(`TurnBattleEngine::ExecuteClassSkill`)
- 校验链:拥有 + 等级 > 0、目标阵营、冷却(按技能各自,`cooldown_rounds + 1` 记进 map,不锁 `cooldown_id` 同为 0 的老技能)、沉默许可、法力。
- 目标:`target_id = 0` 由引擎选;选中的合法主目标排第一,其余敌方按阵位 / actor_id,治疗按气血比例再阵位;只选存活未逃的单位(治疗不复活);取 `max(1, max_targets)` 个。主目标在出手前倒下就按规则补位,不消耗随机数。
- 一个合法目标都没有:整手作废,不扣蓝、不进冷却、不出事件。
- 出手时放不出来(被沉默 / 法力被抽干):敌方技能沿用老规则降级普攻;**友方 / 自身技能不降级**(降级等于去打一个随机敌人),这一手作废。
- 顺序:冷却 → SKILL 事件 → 耗蓝(多目标只扣一次,MANA 事件 `mana_delta = −耗蓝`)→ 逐目标:敌方 命中 → 伤害(公式伤害 × 等级系数,暴击照常)→ 死亡;存活目标再 治疗 → 回蓝 → 驱散 → 增减益。
- 治疗 = `(法伤 × heal_multiplier + 施法者等级 × heal_per_level) × 等级系数 × (1 + 治疗加成被动)`,目标气血比例低于阈值再 × `(1 + execute_heal_bonus)`;满血也发一条 HEAL(value 0)。
- 回蓝 = `ceil(目标最大法力 × restore_mana_percent × 辅助系数)`,按缺口封顶,MANA 事件报实际回复量(`mana_delta = +实际`)。
- 驱散:按身上顺序移除至多 `dispel_count` 个减益(局内幅度为负 / 带 `Debuff` 标签 / 毒、灼烧、眩晕、沉默、冰冻)。
- 收尾(2026-12-18 起与新技能、蓄力释放共用 `FinishActiveSkillCast`):直伤落到身上(掉血或被护盾整段接住)就花掉「下一次物理/法术攻击」印记;掉了血就触发「技能命中后」被动(如循隙破甲、封锋追击);治疗技能触发「施放治疗后」被动(如厚泽蓄灵)。此前职业技能三样都不做,与玩家看到的说明不符。
- 法伤(2026-12-18 起):伤害与治疗公式里的「法伤」读增减益后的法攻(`EffectiveMagicAttack`),与物伤读增减益后的物攻同口径;此前法攻增减益对职业法术、职业治疗都不生效。

### 6.3 先手与速度
回合开始时一次排定出手序:先手优先级(本回合行动是**通过校验**的职业技能才带 `Skill.initiative`)在前,再按吃了增减益的速度,再按 actor_id。
本回合新挂上的速度增减益因此从下一回合起生效。没有职业技能的对局里优先级全 0、速度原样,出手序与改动前逐位一致。

### 6.4 增减益
- 幅度 = `Skill.buff_percent × 辅助系数(施法者等级)`,写进 `BattleBuffEntry.stat_percent`,之后不随升级变化。
- 作用:`buff_type` 10 → 物伤(普攻与物理技能取攻击时)、11 → 防御(受击方减伤公式)、13 → 速度(出手序、逃跑)。
- 同一属性:同向只取最强的一个,正负相加,倍率下限 0.1。同一行重挂刷新持续、幅度取更强者。
- 施加 / 刷新的回合末不扣持续(`applied_round`),"持续 2 回合"是完整的 2 回合。
- 没有这类 buff 时属性原样返回(不经浮点),老对局逐位不变。

### 6.5 职业自动选技（2026-11-01 已落码，未编译，待 Gemini 验证）

接入点为 `FillDefaultActions`：先跳过非活跃单位及本轮已有 `pendingActions` 的单位，再仅对
`actor_type == PLAYER && is_auto()` 的玩家尝试职业主动技能（`SelectAutoClassSkill`）。自动状态不覆盖已提交的手动攻击、技能、防御或道具；
非自动玩家超时仍走原普攻，宝宝保留原先首个合法技能的选择，旧通用技能与怪物默认行动不变。没有合适职业技能时保留原普攻兜底。

候选来自本单位本局拥有的职业主动技能，复用 `CheckActionPrerequisites` 的职业重数、目标阵营、冷却、沉默许可与法力校验，
并用 `SelectClassSkillTargets` 获得实际存活目标集合。选择只读当前战斗状态，不扣蓝、不登记冷却、不发事件、不消费 RNG；
伤害估算不调用会掷暴击骰的 `CalculateFinalDamage`。按以下优先级选择有实际收益的候选：

| 优先级 | 条件与用途 | 同一优先级内比较的收益 | 行动目标 |
|---|---|---|---|
| 1 | 友方气血低于 30% 时的危急治疗，按缺血量封顶估算有效治疗，保留急救技能的残血加成。 | 各目标缺口封顶后的治疗量之和 | `0` |
| 2 | 可实际移除减益的驱散，复用 `IsDebuffEntry` 的判据并显式指定带减益的友方；无可清除状态时不因带驱散字段空放。 | 能移除的减益个数 | 带减益的友方 |
| 3 | 友方气血不高于 70% 时的常规治疗或群疗，按真实目标数与各自缺口比较收益。 | 同优先级 1 | `0` |
| 4 | 目标法力不高于 30% 且实际净回复为正的回蓝，考虑上限缺口及本次耗蓝，满蓝或净收益不正时跳过。 | 实际回蓝 − 本次耗蓝 | 法力低的目标 |
| 5 | 确实改善目标状态的增益或减益；防御增益仅用于气血不高于 60% 的目标。速度增减益需按当前速度比较有改变相对出手先后的价值，实际仍从下一回合生效（§6.3）。 | 属性实际改变的点数之和 | 受益的目标 |
| 6 | 预计有效伤害最高的输出，按实际目标集合、剩余气血及耗蓝、冷却评估单体与群攻。 | 剩余气血封顶后的预计伤害之和，须严格高于普攻基线 | 收益最高的主目标 |

预计有效伤害包含物伤 / 法伤选择、对应抗物理 / 抗法术、护甲与有效防御、PVP 系数、技能重数及暴击期望，
公式与真实结算共用一份（`DamageBeforeCriticalRoll`、`CriticalChance`、`LandedDamage`）。DEFEND 减半也在 `LandedDamage` 里，
但回合开始选招时上回合的防御已摘除、同轮他人已提交的 DEFEND 不读取，所以这一项目前不会改变选择。
普攻比较基线还包括连击期望；默认普攻目标随机，基线取各存活敌人的平均。期望值用概率计算，不掷骰、不改变后续真实战斗随机序列。
各类别比较有效收益，同分依次选耗蓝较低、冷却较短、技能 ID 较小、目标 ID 较小者，保证选择不依赖 protobuf map 或技能列表的遍历顺序。

增减益按同一属性、同一方向的已有最大强度比较，已有等强或更强效果时不重复选择；不能只比较正负抵消后的净倍率
（实现上比较假设挂上前后的倍率，`ClassBuffStatMultiplier` 的 `extraPercent`）。
还需检查属性是否实际受益，例如目标派生物攻为 0 时，降低物攻不会削弱其仅由 `strength` 产生的伤害；目标对这个 buff 免疫同样没有收益。
速度增减益要能翻转目标与对面任一存活单位的先后（同速按 actor_id，与 `BuildTurnOrder` 同口径）。
纯治疗行动使用 `target_id = 0`，执行期按最新气血动态排序，减少提前锁定已被其他治疗补满的目标；带驱散的治疗按驱散入选时仍显式指定驱散目标。

选择在回合行动执行之前完成。执行期不因 `is_auto` 再改招，以免覆盖自动玩家本轮手动提交的行动；所有技能仍沿既有路径在出手时重验。
这些阈值是当前基础 AI 策略，不代表人类全部战术，也不预演同轮其他人的治疗、驱散、控制或完整技能轮转。

`is_auto` 因此成了事件语义的输入：同样的快照和指令，挂机与否出手不同。battle 节点和引擎现在没有按指令流重算对局的回放，不受影响；
以后做这种回放要逐回合记录挂机开关（`configurable-templates.md` §8.6.5）。

残留（都不阻塞本批，联机或数值标定时再看）：
- 未编译、未运行。`AutoClassSkillEngineTest.*` 共 23 项（10-29 入库 16 项 + 本批 7 项）；旧 282 项原生证据仅覆盖此前版本。
- 阈值没有用真实对局标定。优先级 5 里不同属性按点数比较，只有破军的 1103（自身防御）和 1104（减敌物攻）会同时进入这一级。
- 普攻基线没算反震、反击（这两项只挂在普攻路径上），也没算技能的耗蓝价值：放技能只要严格高于普攻就放。
- 真表下的直接结果：怪物物攻为 0，1104 减物攻无收益，只能按伤害入选；0.85 倍伤害在低重数时不如普攻，所以 PVE 里挂机的破军基本不放 1104。丹心满血时普攻，不耗蓝。
- 不自动用道具，不扩到宠物职业技能。

## 7. 被动与属性

`PlayerAttributeSystem::Recalculate` 在全部加法项(职业初值 / 成长 / 加点 / 装备)之后按 `PlayerSkillSystem::CollectPassiveBonus` 放大六项二级属性,
暴击被动(百分点)加到 `combat` 的物理 / 法术必杀率(面板同步显示)。每次现算、不读上次结果,重复重算 / 重登不会叠加。
修习被动后立即 `Recalculate(kSkillChanged)` + 推属性面板;`kSkillChanged` 与换装同走"按比例保持当前 HP/MP",反复修习刷不出血蓝。
治疗加成(`outgoingHeal`)不进派生属性,唯一消费者是引擎(按快照 `skill_ranks` 现算)。

## 8. 写入窗口与一致性

- 拒绝窗口:战斗在途(`InBattleComp`)、跨 zone 冻结(`PlayerFrozenComp`)、交接已发起(`PlayerTravelHandoffComp`)→ `kSkillUpgradeBusy`。
- 判定顺序:组件缺失 → count → 技能存在 → 职业 → 写入窗口 → expected_rank(与存储重数比较)→ 满重 / 等级 / 余额(PlanUpgrade)→ 扣费。任何拒绝不扣钱、不改等级。
  存储重数 ≥ 本版本 `max_rank`(含超上限携带的)不另加守卫,由 PlanUpgrade 停在满重,回 `kSkillMaxRankReached`、不扣钱;
  `rank = 0` 的已有条目修习时原地改等级,不另加条目。
- 扣费(`CurrencySystem::DeductCurrency`,correlation_id = skill_table_id)与改等级在同一个 scene 回调里先后完成,同属一条 `player_database` 记录,由常规存盘整份落库;不存在一边成功一边丢失的中间态(与属性洗点 Reset 同口径)。
- 重放:同一旧请求的 expected_rank 已对不上,`kSkillRankChanged`,不会二次扣费;客户端超时不猜结果,等刷新。

## 9. 未做 / 遗留

- **宠物技能**(交接文档 §6):协议未定义,客户端宠物上下文只显示"服务端尚未开放",不伪造数据。
- **截图新机制**(五阶毒、法术吸收、友方普攻二连):不在本批,需另立技能表方案。
- **Java 版**：本机没有 `D:/luyuan/xuanming-server-mmo`〔2026-12-08 更正：指 Java 仓 `luyuan-java/xuanming-server-mmo`（AGENTS §9 按 GitHub 地址定位，不写死盘符）〕，无法读取或登记 `PARITY.md`，2026-10-23 当前共享数值表待同步。
  本批未改协议；既有客户端契约、消息号 317、tip 7007..7013 与 Skill/Buff/Class 表仍须由两版保持一致，不能声明 Java 已完成。
  2026-11-01 核对：`D:/luyuan/xuanming-server-mmo` 现已存在，上面「本机没有」不再成立；§6.5 挂机选技 Java 版待做（`fillDefaultActions` 玩家仍普攻），已登记 `PARITY.md`。
- 职业玩家挂机自动选技已按 §6.5 落码，未编译、未运行；非自动玩家超时仍普攻，宝宝沿用原有选技且不收职业技能。残留见 §6.5 末尾。
- 战斗选技目标高亮仍"任意存活单位",服务端按阵营校验并在 0 目标时自动选;客户端按 `targetTeam` 过滤高亮属 Gemini 的 UI 接线(见客户端交接文档 §8)。
- 当前基础职业 AI 的实施与验证边界见 §6.5；未扩充宠物职业技能、道具自动使用或完整战术规划。

## 10. 测试

2026-10-23 独立脚本 `tools/scripts/verify_turn_balance.py` 读取实际导出表并复刻现有确定性数值公式；运行命令与证据见
`player-attribute-allocation.md` §7。新表 11101 项检查、280 状态、172 次主动伤害 / 治疗的 1 重与许可最高重比较零失败；旧表同一最终脚本 108 项失败。
角色按标准加点、已解锁技能练至许可最高重；普通装为四部位基础及两条互异蓝词条取 50% 上限（不低于下限），无强化、粉黄或宝石。
85 级普通装丹心单奶理论量 3052，占四职业同档标准方案平均气血 9354.25 的 32.63%；破军 / 玄霄主招打该丹心的无暴击 PVP 伤害为 2696 / 2252，
治疗与两者之比分别 1.132 / 1.355。固定角色属性时，单奶从 1 重的 2586 增至 10 重的 3052。
急救 1305 的 85 级普通装理论治疗为 5521；目标气血低于 30% 时理论量 7178，冷却 3 回合。
实际引擎按目标缺失气血封顶，7178 不是每次必回的实际血量。验证额外覆盖该残血阈值边界 24 项，旧表新增 8 项急救爆发预算失败。
该镜像未覆盖真实施法链、随机暴击、溢出治疗、技能轮转或联机。本批另完成 `turn_battle_engine_test` 完整 282 项原生回归，
含 17 项职业技能引擎用例，零失败、跳过或未运行；证据见 `native-validation.json` 与 `native-tests.xml`。
NoRaw 静态检查因工具缺失跳过；未运行 scene 技能书测试与联机。下表中其它测试入口不视为本批已重跑。

| 用例 | 位置 |
|---|---|
| 纯规则 5 条(等级上限、价格、修习计划、耗蓝 / 整数比例、系数与被动名) | `cpp/tests/turn_battle_engine_test/class_skill_test.cpp` `ClassSkillRulesTest.*` |
| 引擎 17 条(快照复核、宝宝不收、坏阵营、多目标一次扣蓝、等级系数伤害、友方目标与血量排序、群疗不复活、治疗加成 + 残血加成、增益两整回合、防御增益减伤、冷却、先手、减速次回合生效、回蓝封顶、驱散、沉默后友方作废 / 敌方降级、同种子确定性) | 同上 `ClassSkillEngineTest.*` |
| 挂机选技 23 条(单体 / 群攻取舍、手动不被覆盖、过滤非法候选、蓝不够 / 沉默回落、冷却、不强于普攻不放、四档优先级、回蓝门槛、防御增益门槛与不重复、减速 / 加速要改变先后、同分决胜与不耗随机数、气血封顶、抗性分流、连击基线、物攻 0、无减益不驱散、PVE)。**未运行** | 同上 `AutoClassSkillEngineTest.*` |
| 真表契约(32 行形状、增减益行、职业种子) | `table_battle_data_provider_test.cpp` `ClassSkillCatalogMatchesContentBaseline` |
| scene 技能书 13 条(注册只发本职业、加载整理、旧占位技能对任何职业都不生效(12-24 前是「5~9 职业保留旧技能」)、学习扣价、被动修习、10 次停在等级 / 余额、拒绝不扣钱、重放只扣一次、无钱 / 满重 / 等级不足、战斗 / 冻结窗口、快照、被动按生效等级) | `cpp/tests/skill_test/player_skill_book_test.cpp` |
| 既有 `PlayerSkillSystemTest.*`(SanitizeSkillList / EnsureInitialSkills 不补建组件) | `cpp/tests/skill_test/skill_test.cpp`(行为不变,需复跑) |
