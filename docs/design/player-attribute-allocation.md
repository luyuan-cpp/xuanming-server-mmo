# 角色属性加点系统

> 落地日期:2026-09-03。实现分布:`proto/common/component/player_attribute_comp.proto`、
> `proto/scene/player_attribute.proto`、`cpp/libs/services/scene/player/system/player_attribute.{h,cpp}`、
> `cpp/libs/services/scene/player/system/attribute_allocation_rules.h`、
> `cpp/nodes/scene/handler/rpc/player/player_attribute_handler.cpp`(守护段)、
> 策划表 `data/AttributePool.xlsx` / `AttributeDimension.xlsx` / `AttributeAllocRatio.xlsx` / `AttributeRule.xlsx` / `AttributeAutoPlan.xlsx`。
> 客户端位于同级独立仓库 `../mmorpg-client/`。

2026-10-23 当前数值基线：角色分配点改为线性收益，恢复攻、体、敏之间的取舍，装备与技能按同一套气血和伤害预算重标定。
设计参考取自[问道官方属性职责说明](https://wd.gyyx.cn/GameHelp/GameHelpDetail.aspx?CurrentParentId=119&GameHelpTypeID=122&ParentId=10&level=2)
（页面注明为早期版本）与[幻唐志端游官方门派定位](https://htz.duoyi.com/)，仅借鉴输出、治疗、速度等职责；本作系数由本仓配表与验证确定，不声称复现原作精确公式。
本批调整七张数值表及验证、文档，未改协议；协议库与战斗测试工程已重新构建，完整战斗回归 282/282 通过，尚无本批联机验收。
Java 独立仓 `D:/luyuan/xuanming-server-mmo`〔2026-12-08 更正：指 Java 仓 `luyuan-java/xuanming-server-mmo`（AGENTS §9 按 GitHub 地址定位，不写死盘符）〕在本机不存在，本批配表待同步，不能声明双版本完成。

## 1. 目标与非目标

**目标**:玩家按等级获得属性点(2026-09-14 起删掉了相性点 / 仙魔点两池),分配到体质 / 灵力 / 力量 / 敏捷四个"一级属性维度"上,
由服务器换算成六项"二级属性"(气血 / 法力 / 物伤 / 法伤 / 速度 / 防御),并真正参与战斗结算。
支持多套加点方案(切换 / 新开 / 改名)、自动加点推荐、按池洗点。

**非目标(一期不做)**:
- 升级曲线与自动升级(本系统只消费 `LevelComp.level`,不产出等级；战斗经验已在结算时计入 `LevelComp.total_exp`，未来接入曲线后复用等级变化副作用);
- 洗点道具 / 分池部分洗点(只做整池重置 + 金币);
- 丹药写入 `bonus_values` 的具体来源(尚无写入方)；装备已由装备栏现算加入重算，不写回该持久字段；

## 2. 数据模型

### 2.1 三层数据

| 层 | 载体 | 是否落库 | 说明 |
|---|---|---|---|
| 点数总量 | 无(按 `LevelComp.level` + 表实时算) | ❌ | 等级换算,绝不存量,改表即刻全服生效、不需洗数据 |
| 已分配点 | `PlayerAttributeComp.schemes[].allocated`(dimension_id → 点) | ✅ `player_database.attribute_component`(字段 11) | 玩家唯一的持久化加点数据 |
| 二级属性 | `DerivedAttributesComp` | ❌ | 每次加载 / 加点 / 切方案 / 升级由 `Recalculate` 重算 |

**上线前置:DB 新列**。`player_database.attribute_component`(字段 11)是一列新的 MEDIUMBLOB。`go/db` 只在
`AutoMigrateSchema=true`(本地 `etc/db.yaml`)时启动补列;生产档默认不跑 DDL,而 proto2mysql 的 SELECT/REPLACE 枚举
descriptor 全部字段——存量库缺这一列时**整行玩家数据读写都报 Unknown column**,不只是属性丢失。部署本功能前必须
`cd go/db && go run ./cmd/migrate -command up`(Drift 自动产出 `ALTER TABLE player_database ADD COLUMN attribute_component`);
`go/db/model`、`go/login/model`、`go/player_locator` 三份 `mysql_database_table.sql` 已同步加列,按它手工建表的环境不会缺。〔2026-12-18 更正:这三份文件已删除,建表只走迁移。〕
〔2026-12-11 更正:「只在 `AutoMigrateSchema=true` 时启动补列」已不成立:常驻 go/db 一律不跑 DDL,打开 `AutoMigrateSchema` 直接拒启(本地 `etc/db.yaml` 也写 false)。任何环境加这一列都只走 `cmd/migrate`,现行命令要逐个存档库带 `-f etc/db.yaml -storage-id <编号>`(见 `go/db/cmd/migrate/main.go` 文件头);本机由 start_game.ps1 的写者启动目录生成器(`tools/scripts/lib/sql_boot_catalog_local.ps1`)逐库代跑。〕

**"总量不落库"是这套设计的核心取舍**:等级涨了就自动多点,策划改 `points_per_level` 不需要补发,
回档 / 跨 zone 迁移也只搬"已分配",不会出现"总量与等级对不上"的第二真相。
代价是任何"额外发点"必须走 `bonus_points`(pool_id → 点)显式存,不能偷偷改总量。

### 2.2 策划表(5 行表头,`tools/data_table_exporter`)

- **`AttributePool`** —— 池:`unlock_level` / `points_per_level` / `base_points` / `dimension_cap`(单维度上限,0=不限)/
  `reset_cost_gold` / `reset_free_below_level`。当前两行:属性点(行 1,1 级解锁,每级 5 点)与宝宝属性点(行 4,`owner_type=1`,见 `player-pet.md`)。
  相性点(行 2)/ 仙魔点(行 3)2026-09-14 按用户决定删除,连同维度 201-205 / 301-304 与自动加点方案 2 / 3 / 12 / 13 / 22 / 23;
  当时存档里分配到这些维度的点在加载时由 `SanitizeSchemes` 静默清掉。**2026-10-23 起加载不再清理**(§3.3):
  表里查不到的维度是未知键,原样携带、不生效、仍计入已用;项目未上线,本地存量号直接清档,不写迁移。
- **`AttributeDimension`** —— 维度 + **系数矩阵**:`pool_id`(idx)、`name` / `desc`(直接下发客户端做面板文案与悬浮说明)、
  `sort`、`base_per_level`(不占点的自然成长)、以及六列 double 系数 `max_health / max_mana / physical_attack /
  magic_attack / speed / defense`。**加一个新属性维度 = 加一行表,不改任何代码。**
  角色属性点当前系数(2026-09-10 策划定;**2026-09-13 起只作用于自然成长与装备加成**,玩家分配的点改走 §3.1 百分比公式):
  体质每点 +50 气血上限、+60 防御;灵力每点 +40 法伤、+40 法力上限(防御 / 法力为 2026-09-14 单位放大后的值);力量每点 +50 物伤;敏捷每点 +36 速度。
  宝宝池(401-404,每点固定加值):体质 42 血 + 45 防 / 灵力 30 蓝 + 33 法伤 / 力量 40 物伤 / 敏捷 30 速度(`player-pet.md` §6)。
  **速度单位 2026-09-14 起 ×12**(用户"按玩家能接受的范围调整"):敏捷原为每点 +3 速度,玩家分配 1 点只加约 0.09,面板纹丝不动。
  `Class.init_speed`(20 → 240)、维度 104 / 404 的速度系数(3 → 36、2.5 → 30)、`Pet.init_speed`、`Monster.speed`、
  引擎兜底速度(`kMonsterDefaultSpeed` 5 → 60、scene `kFallbackBattleSpeed` 10 → 120)一起乘 12,逃跑系数 `kFleeSpeedFactor` 同除 12。
  速度只用于出手序(纯相对比较)与逃跑(速度差 × 系数),整体放大不改变任何战斗结论;走路速度不读这个属性
  (客户端上报 Velocity,按 `kMaxTrustedClientSpeed` 截断),实时战斗、AOI、冷却也都不读,均不受影响。
  **防御单位 ×12、法力单位 ×4**(同日跟进,同一验收口径:体质分配每点原只 +0.08 防御、灵力 +0.31 法力):
  `Class.init_armor` 10 → 120、`Class.init_mana` 200 → 800,维度 101 / 401 防御 5 → 60、3.75 → 45,102 / 402 法力 10 → 40、7.5 → 30,
  `Pet.init_mana` ×4,`Monster.armor` ×12,引擎兜底 `kMonsterDefaultArmor` 2 → 24,伤害公式等级系数 30 + 10 × 等级 → 360 + 120 × 等级
  (`combat_damage_rules.h` 的 `kDefenseUnitScale`),`Skill` 1 号耗蓝 10 → 40。护甲、防御、等级系数同乘 12,受伤比例逐位不变
  (整数输入、同一个分数);法力上限与耗蓝同乘 4,一管蓝放几次技能不变。抗性是百分比,不乘。
  项目未上线、没有老存档,不做存档迁移;护甲由 `Recalculate` 每次按职业表重写(§3.1)。
  `desc` 只写定性说明、不写系数数字:面板不下发系数,文案里写数字就成了第二份真相,改系数时极易漏改。
- **角色等级上限 85**(`player_level_rules.h` 的 `playerlevel::kMaxLevel`,`PlayerAttributeSystem::kMaxLevel` 是它的别名;
  2026-09-10 由 200 改为 85)。经验表未落地前是代码常量。`GmSetPlayerLevel` 越界即 `kInvalidParameter`(绝对设值;
  覆写一份超上限的存储等级时打 WARN)。**2026-10-23 起存储等级与生效等级分开**:读存档(登录 / 跨 zone 落地 / 回档都走
  `PlayerDatabaseMessageFieldsUnmarshal`)时超上限的等级原样携带、只打 WARN,不再压回;总点数、面板等级、自然成长、
  洗点免费线等玩法一律按 `playerlevel::CappedLevel`(0 按 1、超上限按 85)读,存储等级只有加载 / 存盘 / GmSetLevel /
  管理端 dump 读原值(`mixed-version-persist-field-protection.md` §12.1)。按此口径属性点满级总量 = 85 × 5 = 425。
- **`AttributeRule`** —— 单行全局规则:方案数上限 / 免费方案数 / 开新方案金币 / 切换冷却秒 / 方案名长度;
  `alloc_efficiency_bonus` 当前为 **0.0**（2026-10-23），分配点线性换算，不再额外奖励集中投资。负数或非有限数仍按代码兜底 0.20。
  满投点数与除数**不进表**，由池表与等级上限现算；当前两者均为 425 —— 手抄进表就是第二份真相,
  改等级上限或每级点数时满投会悄悄超过表定比例且零报错(评审 2026-09-13)。
- **`AttributeAllocRatio`**(2026-09-13 新增)—— 角色属性点的**加点收益比例**:`dimension_id`(idx,fk)× `class_id`
  (idx,0 = 非对应职业兜底,N = 对应职业)× 六列 double 比例(1.0 = 满投增加标准基础属性的 100%)。每个维度两行,查找顺序与
  `AttributeAutoPlan` 一样先职业专属再 `class_id=0`。当前 8 行(职业 id 与客户端 `RoleFlowUi` 一致:1 破军 / 2 玄霄 / 3 丹心 / 4 逐风):

  | 维度 | 非对应职业 | 对应职业 |
  |---|---|---|
  | 力量 → 物伤 | +100% | 破军 +125% |
  | 灵力 → 法伤 / 法力 | +100% / +50% | 玄霄 +125% / +50% |
  | 敏捷 → 速度 | +100% | 逐风 +125% |
  | 体质 → 气血 / 防御 | +200% / +80% | 丹心 +250% / +100% |

  **只覆盖角色属性点池(101-104)**。宝宝池没有比例行,继续按 `AttributeDimension` 每点固定加值。
  满投点数按维度所属池现算,池若有单项上限则按上限算。
- **`AttributeAutoPlan`** —— 自动加点方案:`class_id`(idx,0 = 通用兜底)× `pool_id` × `dimension[]` 优先序 + `weight[]`。
  属性点池当前推荐：通用档（行 1）与破军（11）4 力 1 体；玄霄（21）4 灵 1 体；丹心（31）2 灵 2 体 1 敏；
  逐风（41）2 敏 2 体 1 力（2026-12-22 由 3 敏 1 体 1 力调整，理由见 [第四轮规则](../planning/balance-round4-rules-20261221.md) 2.4；客户端方案页的同名加点模板与本表同值，由客户端单测核对）。顺序即表里的维度优先序，余数逐点按此顺序补齐。线性收益下分散投资没有额外效率惩罚，
  推荐方案分别保留输出、生存、治疗与抢速的取舍；全投主属性仍是可选极端方案。宝宝方案本批未改。

### 2.3 组件

```proto
message AttributeScheme { uint32 scheme_id; string name; map<uint32,uint32> allocated; }
message PlayerAttributeComp {
  repeated AttributeScheme schemes; uint32 active_scheme_id; uint32 next_scheme_id;
  uint64 last_switch_time;                 // 切换冷却
  map<uint32,uint32> bonus_points;         // pool_id → 等级之外的额外点(道具/任务)
  map<uint32,uint32> bonus_values;         // dimension_id → 外部加成(装备/丹药),不占点、不随方案变
}
```

## 3. 计算口径

### 3.1 一级 → 二级

```
外部一级点 = bonus_values + 装备一级属性点（含所有属性）
加法基底   = ClassTable 初值（仅 max_health / max_mana / speed）
           + Σ((base_per_level × level + 外部一级点) × 该维度系数)
           + Σ 玩家分配点的增量 + 装备二级属性平加
二级属性   = floor(加法基底 × (1 + 对应职业技能被动加成))
```

**玩家分配点的增量**（通用公式保留，2026-10-23 配表令 b = 0；只对有 `AttributeAllocRatio` 行的角色维度）：

```
有效点数 E(n) = n × (1 + b × n ÷ s)          当前 b = 0，故 E(n) = n；s = 85 × 5 = 425（现算）
属性增量      = 标准基础属性 × 比例 × n ÷ 425        E(s) = s × (1 + b) = 425
标准基础属性  = 职业初值 + Σ(base_per_level × 85 × 系数)   ← "85 级标准基础属性",按现有表算,不单独配
```

计算要点：

- **满投正好拿满比例**：425 点力量给通用职业 +4250 物伤，破军 +5312.5；玄霄满灵 +4250 法伤、+2100 法力。
  通用满体 +9500 气血、+4080 防御，丹心 +11875 气血、+5100 防御；满敏给通用 +3300 速度、逐风 +4125。
  以上是被动放大前的增量，最后与其他项汇总后统一向下取整。
- **线性分配**：212 点得到满投收益的 `212 / 425 ≈ 49.88%`。拆分点数不会损失额外有效点，换来的是不同属性的取舍。
- **自然成长与装备不走分配点公式**：每级白送的 1 点仍按固定系数（85 级体质自然部分 +4250 气血），`bonus_values` 与装备一级点同理。
  同名装备点与分配点的单位仍不同；装备一级点上限已同步收紧，见 `equipment-attributes.md` §2.6。
- 没有比例行的维度保持每点固定加值,代码路径 `AddLinear`(2026-09-14 起角色四个维度都有比例行,该分支只是兜底)。纯规则在
  `attributerules::FullInvestmentPoints / MakeFormulaRule / EffectivePoints / AllocatedIncrement`(满投点数按池表 + 等级上限现算,
  除数 > 0 才做除法)。`AllocFormulaTest` 中旧比例与 b = 0.20 是纯函数夹具，不代表当前配表；当前表值由 §7 独立验证脚本消费。
- **面板 `value` 只是点数，不能反推收益**：通用职业 85 级力量 170 = 自然 85 点（+4250 物伤）+ 分配 85 点（+850 物伤）。
  当前分配单点在被动前给物伤 +10（破军 +12.5）、法伤 +8（玄霄 +10）、法力约 +4.94、速度约 +7.76（逐风约 +9.71）、
  气血约 +22.35（丹心约 +27.94）、防御 +9.6（丹心 +12）。汇总后向下取整。
  每分配 1 点，这一维影响的每项二级属性仍须至少 +1；当前真表镜像逐点实测最小增量为 +4。

`Recalculate` 一次算完六项写进 `DerivedAttributesComp`,并把 `speed` **同步直写**
`BaseAttributesComp.speed` —— 回合引擎的出手序与逃跑判定只读后者,不同步就等于加了敏捷不生效。
`BaseAttributesComp.armor` 同样每次按 `Class.init_armor` 重写(2026-09-14 起):护甲原本只在建号时写一次、随存档落库,
改表后已建的角色(含本地测试号)不会跟着变;重写后以职业表为准。全仓没有运行时改护甲的地方;
以后装备要加护甲,须在 `Recalculate` 里累加,不能直接改 `BaseAttributesComp.armor`。

当前 HP/MP 跟随上限的规则(`PlayerAttributeSystem::RecalcReason`;2026-09-04 评审后收紧):
- **升级**(`kLevelChanged`,`PlayerUpgradeEvent`):上限抬高按绝对增量补当前值(升级手感);降级只夹。
- **加载 / 加点 / 切方案 / 洗点**(其它 reason):**按比例保持** `hp = hp × newMax / oldMax`(活着至少留 1),
  一升一降往返不净得(唯一例外:极低血量因"至少留 1"往返最多回升到 floor(oldMax/newMax),有上界、再往返不再增长,
  见单测 `RescaleRoundTripHealingIsBounded`)。最初版本对所有路径都"抬高补增量、降低只夹",组合起来就是免费无限回血:
  残血 200/3950 → 洗点(30 级以下免费)夹到 200/1100 → 原样加回 → 200+2850;或开个空方案每 60 秒切一次。
  这直接绕过 `turn-based-battle-server.md` D4"残血带出战斗",故切方案 / 洗点 / 重新加点一律不得成为治疗手段。
- **已分配 > 总量不再收敛**(2026-10-23):以前 `kLoad` / `kLevelChanged` 会把超额的池整池清零返还(`ConvergeOverAllocation`),
  回滚 / 降级一次就删数据、升回也恢复不了。现在任何原因的重算都不改写已分配,超额的池整池按 0 生效(§3.3);
  低等级号照样带不着高等级面板进战斗快照。HP/MP 的旧上限 / 新上限都是生效值,从不生效的池洗点时上限不变、HP/MP 不变。
- 死人(health==0)不因加点复活,复活统一走 `player_revive.h` 的规则。

### 3.2 二级属性进战斗

| 二级属性 | 通道 | 公式位置 |
|---|---|---|
| 气血上限 | `DerivedAttributesComp.max_health` → `BattlePlayerSnapshot.max_health` | 引擎 `ApplyHeal` 封顶、scene 结算二次夹 |
| 法力上限 | `.max_mana` → `BattlePlayerSnapshot.max_mana` | 同上(此前全仓无蓝上限,靠本系统补齐) |
| 物伤 | `.physical_attack` → 快照 13 → `BattleActorState.physical_attack`(18) | 普攻,以及物理技能(`Skill.damage_type = 1`) |
| 法伤 | `.magic_attack` → 快照 14 → `BattleActorState`(19) | 法术技能(`Skill.damage_type = 0`,缺省);实时战斗 `skill.cpp` 同口径 |
| 防御 | `.defense` → 快照 15 → `BattleActorState`(20) | 与护甲合并按比例减伤(`combat_damage_rules.h`,回合 / 实时共用) |
| 速度 | 直写 `BaseAttributesComp.speed` | 引擎出手序 / 逃跑 |

伤害公式(2026-09-13 起回合引擎与实时技能共用 `cpp/libs/services/battle/system/combat_damage_rules.h`):

```
原始伤害 = base × (1 + strength × 0.1) + 攻击 × 攻击倍率
          攻击:普攻取物伤;技能按 Skill.damage_type 取物伤 / 法伤。攻击倍率 = Skill.attack_multiplier(0 按 1 倍,普攻恒为 1)
受伤比例 = max(0.4, 等级系数 ÷ (护甲 + 防御 + 等级系数) × (1 − 抗性%)),等级系数 = 360 + 120 × 目标等级(夹到 1..85;2026-09-14 防御单位 ×12,原 30 + 10 × 等级)
伤害     = 原始伤害 × 受伤比例
          回合制非 PVE 对局再 × kPvpDamageScale(0.25;2026-09-14 由 0.2 定为 0.3,2026-12-22 第四轮降到 0.25),技能表填了 pvp_damage_pct 的再 × 该百分比;然后 critchance/100 概率 ×2;DEFEND 再减半;向上取整、不超过当前气血
```

改前是"攻击减防御"(`base × (1 + strength × 0.1) + attackBonus − armor − defense`,再乘抗性):防御一旦超过攻击,伤害直接归零,
2026-09-10 系数上调后低级怪全体打不动人。2026-09-13 按用户批准的方案改为比例减伤:防御收益递减、常驻减伤封顶 60%,
任何命中至少打出四成。怪物没有防御,等级取参战玩家最高等级;实时战斗没有 PVP 对局概念,不乘 PVP 系数;
毒 / 灼烧等周期伤害是表里的固定值,两者都不乘(2026-12-11 修订:回合制里按攻击等属性折算的持续伤害——如蚀骨毒 2×等级 + 25% 法攻——对人战同样乘 `kPvpDamageScale` 与 `pvp_damage_pct`,表里写死的固定值仍不乘,推算见 [first-test-parameters.md](../planning/skill-planning/first-test-parameters.md) §7.1)。单测:`combat_damage_rules_test.cpp`(纯规则)与 `turn_battle_engine_test` 的
`DerivedDefenseReducesIncomingDamageProportionally` / `PvpDirectDamageIsScaled` / `PhysicalSkillUsesPhysicalAttackWithMultiplier`。

### 3.3 存储加点的生效判定(2026-10-23,`mixed-version-persist-field-protection.md` §12.1 D1 / D2)

背景:以前加载时按本版本表**破坏性改写**已分配并随存盘落库 —— `SanitizeSchemes` 删掉表里查不到的维度(D1),
`ConvergeOverAllocation` 把超过总量的池整池清零返还(D2)。新版本加维度 / 扩点 / 提高等级上限后回滚 scene、或混版本
跨 zone 迁移,一次加载就删掉玩家的加点布局,升回新版本也恢复不了。现在改为**加载与重算不改写持久值,生效值在运行期按本版本
配置算出,解释不了的内容只做保守处理(不生效、不让它变强)**。宝宝与角色同一套规则(`player-pet.md` §3.3)。

纯规则在 `attribute_allocation_rules.h`(`StoredPoolAllocation` / `PoolAllocationEffective` / `RemainingPoints`),
按表归类在 `PlayerAttributeSystem` 的 `StoredAllocationOf` / `EvaluatePool`。加点统一规则:

1. **加载与重算永不改写、不返还 `allocated`**。只有玩家主动的 Allocate / Reset 与 GM 会改它。
2. **已知 / 未知**:"已知维度" = 本版本表里属于该池、且属于该归属方(角色)的维度;`allocated` 里其余的键都是"未知键"
   (新版本加的维度、宝宝维度、所属池查不到的维度)。
3. **池生效** ⇔ Σ已知 ≤ 本版本总量(按 `CappedLevel` 算)且(`dimension_cap` 为 0,或每个已知维度 ≤ 上限)。
   不生效 ⇒ 该池全部已知维度按 0 参与二级属性、面板 `value` 与战斗快照;未知键永不生效。
4. **剩余点** = 生效 ? max(0, 总量 − Σ已知 − Σ未知) : 0,全部 64 位饱和求和。未知键归不到池,保守地**对每个角色池都扣**:
   否则旧版本里玩家能把这些点再加到别的维度上,升回新版本后正好超额。
5. **Allocate**:目标仍只能是本池已知维度;剩余点按第 4 条;只写 `want != current` 的键,不落 0 值新键。
   不生效时剩余为 0,自然回 `kAttributePointsNotEnough`。
6. **Reset**:只清本池已知维度,未知键原样保留;Σ已知 == 0(含只剩未知键)⇒ `kAttributeNothingToChange`、不扣费;
   池不生效(改表缩点 / 等级降低 / 混版本)⇒ **免费**,并打 WARN(`metric=allocation_reset_free_ineffective`);其余照常收费。
   面板 `reset_cost_gold` 与实际扣费是同一个函数(`ResetCostFor`)。
7. **HP/MP**:旧上限 / 新上限都按生效值算 —— 从不生效状态洗点,上限不变,HP/MP 不变,不制造往返回血。
8. 不给 `AttributeScheme` 本层未知字段加 `HasUnknown` 守卫(会把退役字段的残留误判成永久冻结);与加点语义耦合的新字段
   按混版本持久字段保护的 R5 走评审。

面板口径:`allocated` 下发存储值(玩家看得到自己的加点还在),`value` 只算生效部分,`remaining` 按第 4 条。
加载期可观测性:`Recalculate(kLoad)` 对每个方案里不生效的池、带未知键的方案各打一条 WARN(`metric=allocation_not_effective`),
不写数据。等级降低后超额的池按 0 生效,等级回来了同一份加点原样生效(`GmSetLevel` 降级再设回、`SwitchScheme` 切到超额方案同理)。

代价:表里真删了一个维度之后,点数不会再自动返还,要靠洗点(未知键不归任何池,洗点也不清它)或一次性迁移;
项目未上线,当前不写迁移。用例:`attribute_allocation_rules_test.cpp` 的 `StoredAllocationRulesTest`(含单项上限分支,
当前表里 `dimension_cap` 都是 0)、`player_equip_attribute_test.cpp` 的 `OverAllocatedPoolIsCarriedButIneffectiveOnEveryRecalculation`
等 8 条集成用例(未编译,待 Gemini 验证)。

## 4. 协议(`proto/scene/player_attribute.proto`,service `SceneAttributeClientPlayer`,消息号 167-175)

| rpc | 语义 |
|---|---|
| `GetAttributePanel` | 拉全量面板 |
| `AllocateAttributePoints` | **确认加点**:提交某池的"目标已分配值"(全量、幂等) |
| `ResetAttributePoints` | 整池洗点,按表扣金币 |
| `AutoAllocateAttributePoints` | 算推荐分配,**只算不落** |
| `CreateAttributeScheme` / `SwitchAttributeScheme` / `RenameAttributeScheme` | 方案管理。新建要扣金币,请求带客户端幂等键 `client_request_id`(2026-11-05):同键同名的重发不再建、不再扣,回首次的方案号并标 `replayed`,见 [client-request-idempotency.md](client-request-idempotency.md) |
| `NotifyAttributePanelChanged` | 服务器主动推面板(升级 / GM / 外部加成变化) |
| `GmSetPlayerLevel` | GM 设等级(**仅 dev/test 可用**,见 §8 与 `cpp/nodes/gate/SECURITY.md` §3) |

### 4.1 三条协议纪律

1. **面板全量下发**:单项上限、剩余点、二级属性全部在 `AttributePanelInfo` 里;维度名与悬浮说明由客户端按
   `dimension_id` / `pool_id` 查自己的配置表（2026-12-11 修订，见 [localization-ui-text-system.md](localization-ui-text-system.md) 第九节）。策划改数值不需要发客户端版本,改文字要更新客户端配置表。
2. **写操作一律回全量面板**,客户端整体覆盖本地状态,不做增量合并 —— 消除"客户端算的剩余点
   和服务器不一致"这类最常见的加点 bug。
3. **`Allocate` 是目标值语义,不是增量**:重发同一请求不会重复扣点(幂等)。这让"客户端连点"
   和"网络重试"都天然安全。

## 5. 校验与不变量

纯规则收敛在 `attribute_allocation_rules.h`(零 ECS / 零表 / 零 proto,可单测):

1. **池必须已解锁**(`level >= unlock_level`);
2. **只增不减**:目标值低于当前已分配即拒(`kAttributePointsCannotDecrease`)——
   减点唯一通道是「重置」,否则玩家可以靠"加了再减"绕过洗点收费;
3. **单维度不超 `dimension_cap`**(当前角色与宝宝池都是 0 = 不限,规则保留);
4. **增量总和 ≤ 剩余点**(64 位累加:目标值来自客户端、单项可达 `UINT32_MAX`,外挂发的负数在 uint32 字段里
   也会绕成超大正数;32 位累加时 `UINT32_MAX + 10` 绕成 9,会骗过本条);
5. **零增量拒绝**(`kAttributeNothingToChange`),避免空请求当成功回全量面板。

跨系统不变量(与既有纪律对齐):

- **跨 zone 冻结期间(`PlayerFrozenComp`)拒绝一切写** —— 源 zone 的写不会进目的 zone 的快照,
  写了就是数据分叉(`cross-zone-readiness-audit.md` §11.1);
- **战斗在途(`InBattleComp`)拒绝一切写** —— `BattlePlayerSnapshot` 已出,改属性会让局内数值与面板分叉;
- **加载与重算不改写已分配**(2026-10-23,§3.3):表里查不到的维度原样携带、不生效、计入已用;超额的池整池按 0 生效。
  (此前由 `SanitizeSchemes` 在加载时删掉、`ConvergeOverAllocation` 整池返还,回滚会删数据。)
- 洗点 / 开新方案的金币**必须走 `CurrencySystem`**(补缴与封禁钩子都在里面),禁止直写 `CurrencyComp`;
  先扣费成功再改数据,扣费失败什么都不动。

错误码:`data/tip/Tip.xlsx` 的 `//attribute_error` 组(25000-25014,base=25000),生成到
`table/proto/tip/attribute_error_tip.pb.h`。

## 6. 客户端(Unity uGUI)

- `Assets/Scripts/Game/Attribute/AttributeClient.cs` —— 网络状态机,复用 `IBattleTransport` 测试缝;
  `Busy` 单飞写请求;断线清面板。
- `Assets/Scripts/UI/Ugui/Attribute/` —— `AttributeUiRoot`(自有 Canvas,sortingOrder 160)、
  `AttributePanel`(两栏窗)、`AttributeUiWidgets`(**仓库第一个交互 `Slider`**)、`AttributeUiStyle`。
- 交互约束与服务端"只增不减"对齐:滑条下界 = 服务器已确认值,上界 = 已确认值 + 剩余点(再夹 cap);
  本地只保留"待提交增量",点「确认」才发;有未提交增量时切页签 / 切方案会被拦。
- 「重置」是两段语义:先撤销本地未提交增量(免费),没有未提交增量时才真发洗点请求(扣金币)。

## 7. 验证

**2026-12-22 更新（第四轮平衡之后的现值）**：同一脚本 11411 项检查、280 种组合、172 次主动技能重数比较，零失败。跑的时候导出表还没重新生成，
用的是把 xlsx 现值叠上去的副本；重新导表后由 Gemini 再跑一次，推送时 `.github/workflows/balance-checks.yml` 也会跑。
- 怪组 6/7 的气血/力量现在是 3000/98、3600/116（1/2、11/12/16 没变）。这三个关卡仍是固定值；野外、首领试炼、护卫救援改为按入场等级缩放，见 [第四轮规则](../planning/balance-round4-rules-20261221.md) 2.8。
- 普通装备、只靠普攻：1 级 config 1 破军 4、玄霄 8、丹心 8、逐风 6 轮；10 级 config 2 依次 6、11、11、11 轮；30 级 3 人 config 3 为 12 轮，全部胜。
- PVP 下数上限从 30 放宽到 36：30 是对人战系数 0.3 时定的，系数降到 0.25 后同一节奏折算为 36。

以下是 2026-10-23 首次验收的记录，数字保留当时的。

2026-10-23 当前七表由 `tools/scripts/verify_turn_balance.py` 从实际导出 JSON 与源码常量做独立公式镜像验收。
执行 `python -X utf8 tools/scripts/verify_turn_balance.py --output build/verification/turn-balance-20261023/current-design.json`。
新表 11101 项检查、280 种组合、172 次主动技能重数比较，零失败；同一最终脚本下旧表 108 项失败。完整证据为
`build/verification/turn-balance-20261023/official-balance.json` / `old-design-final.json`，均带输入与脚本 SHA。
普通装定义为可穿最高档四部位基础 + 两条互异蓝词条取 50% 上限（不低于下限），不含强化、粉黄、宝石；技能按已解锁最高重。
简化 PVE 仅破军标准加点普攻、固定集中目标、无暴击与宠物：1 级 config 1、10 级 config 2、30 级 3 人 config 3 普通装分别 4 / 4 / 12 轮胜。
教学与早期普通关另对四职业分别验收：普通装备仅普攻均能通过，破军 4/4 轮、玄霄 8/8 轮、丹心 8/8 轮、逐风 6/7 轮。
三个关卡仍分别引用怪组 1/2、6/7、11/12/16；当前对应气血/力量为 370/30、360/32，2000/140、2400/165，
4600/190、5000/210、10500/320。它们是固定关卡值，怪物只借用参战最高等级计算减伤系数，不会因此自动增加气血或攻击。
本次没有补出 30 级以后新的 PVE 关卡，85 级覆盖指角色成长、装备与 PVP 的数值基准。
1 级裸装 PVP 是最多 45 次普攻的教学基线；30 级首领裸装是装备差距参照，未要求裸装纯普攻通关。
镜像结果本身不证明原生或联机通过。本批另已重建协议库、重新链接战斗测试工程并完整运行：282/282 通过，零失败、跳过或未运行。
证据为同目录 `native-validation.json`、`native-tests.xml`；NoRaw 静态检查因工具缺失跳过，未重建完整节点、未运行穿脱存盘或联机链路。
下列旧验证条目保留各自日期与范围，不据此宣称本批重跑。

- **引擎单测**:`turn_battle_engine_test` 57/57(2026-09-03 落地时的数字,之后持续增加),其中属性线 3 条 ——
  物伤只进普攻、法伤只进技能、防御加法减伤且 defense=0 时与老公式逐字节一致。
- **纯规则**:`attribute_allocation_rules.h` 与 `player_level_rules.h` 的单测在
  `turn_battle_engine_test/attribute_allocation_rules_test.cpp`(2026-09-10 补;此前加点规则头文件没有任何用例)。
  覆盖客户端坏数据(uint32 绕回的负数、多项超大值 32 位求和溢出、塞非本池维度)、只增不减 / 跨维度挪点、
  剩余点与单项上限边界、幂等、解锁、85 级满级总量与总量饱和、等级合法范围与 `CappedLevel` 生效等级、
  自动加点逐维分配(权重比例 / 余数按优先序补齐 / 权重 0 跳过)且建议可原样通过校验、HP/MP 按比例往返不回血
  (极低血量有界例外)。2026-10-23 起:存储加点生效判定 `StoredAllocationRulesTest`(单项上限 0 / 恰好等于 / 超 1、
  已知等于总量、只有未知键只减剩余、超大存储值不回绕)、总量与技能重数上限随等级单调不减。
  旧的 `UsedPoints`(角色 / 宝宝各一份)已删,改由 `StoredAllocationOf` 按表归类、纯规则判定。
- **每点可见与单位放大**(2026-09-14):`AllocFormulaTest.EveryAllocatedPointRaisesEachStatByAtLeastOne`(1..425 点逐点);
  `CombatDamageRulesTest.DefenseUnitScaleKeepsReceivedRatio`(护甲 / 防御 / 等级系数同乘 12 后受伤比例不变)。
- **端到端**:`robot/robot.exe -c etc/attribute_smoke.yaml`(`attribute_smoke_scenario.go`,10 步):预备(等级归 1 /
  属性点池洗点 / 切回首方案 / GM 发币,同账号可反复跑)→ 面板形状 → 1→30 级属性点恰好 +145 → 自动加点只算不落 →
  确认后剩余归零、二级属性变大 → 幂等 / 只增不减(2026-09-14 删相性超上限 / 仙魔未解锁两步,规则由纯规则单测覆盖)→ 开方案精确扣金币、
  新方案干净、跨 60s 冷却切回不串档 → **下线重登后等级 / 方案 / 已分配 / 二级属性原样恢复**(落库往返 + db 列)→
  30 级洗点精确扣金币、全额返还。通过打 `ATTRIBUTE_SMOKE_OK`。
- **客户端**:Roslyn 离线编译 + 副本工程 EditMode(`AttributeClientTests` 11 条,含响应体 tip 拒绝路径)。

## 8. 已知缺口

- **经验入账与升级分开**（2026-11-15）：战斗结算的 `exp_gain` 已与金币、物品、收件箱账本同一次存盘计入 `LevelComp.total_exp`，近期战果同时记实际入账额；重复投递不重复加。旧存档累计值从 0 开始，不重放历史已经 APPLIED 的金币和物品。累计经验使用 uint64，溢出或缺失加载组件时整笔延后。没有策划升级曲线，当前不根据经验猜测等级，GM 调级也不清空累计值；自动升级仍待曲线落地。
- **`class_id` 下发 scene 已打通(2026-09-13,commit f5983bd86)**:login 入场前 `backfillPlayerIdentity`(`player_class_backfill.go`;2026-09-20 B3a-2 起同一次 CAS 也补名字,原名 `backfillPlayerClass`)
  把账号角色记录里的职业补进 `PlayerAllData.uint32_pb_component.class`,scene 加载后 `ResolveClassRow` / `AutoAllocate` /
  `FindAllocRatio` 按真实职业取行，当前破军全投力量拿标准基础物伤的 +125%。账号记录里职业本身为 0 的老号不猜测职业，仍走 `class_id=0` 兜底档。
  **尚未实测验证**(随本轮其它改动一起待 Gemini 冒烟)。
- **`bonus_values` / `bonus_points` 无写入方**：丹药、额外点奖励待接；装备已有独立现算输入，不通过这两个持久字段。
- **GM 鉴权(2026-09-18 已收口,未编译)**:`GmSetPlayerLevel`(175)与另外五条客户端 GM 消息
  (37 / 49 / 94 / 95 / 187)一起进了 gate 的按消息号白名单
  (`cpp/nodes/gate/gate_gm_client_messages.h` + `gate_security.h::ClassifyGmClientMessage`),
  `GATE_RUN_MODE` 非 dev/test 一律拒绝;scene 侧第二道锁在
  `handler/rpc/player/player_gm_guard.h`(判据 `SCENE_RUN_MODE`),防绕开 gate 直连。
  默认(未设置)= prod = 关闭,部署链从不注入这两个变量;本机启动器兜底 dev,
  `attribute-smoke` 不受影响。见 `cpp/nodes/gate/SECURITY.md` §3。
  **这是"关掉"不是"鉴权"** —— 线上没有设等级的通道,等经验系统接上才有正规升级路径。
  降级后超额的池整池按 0 生效(§3.3),存储加点不动,设回原等级即原样生效(2026-10-23 前是整池清零返还)。
- **历史数值平衡（2026-09-14，当时最终口径，已由 2026-10-23 基线取代）**。本条及下文 09-11 推算仅作历史记录，
  其中全投方案、b = 0.20、低比例加点、怪物值与胜率均不是当前配表，也不用于本批验收。用户当时先后拍板:加点改百分比 + 集中投资公式、伤害改比例减伤、
  加 PVP 伤害系数、删相性点 / 仙魔点、速度单位 ×12、防御单位 ×12 / 法力单位 ×4、怪物按新口径重定、"按玩家能接受的范围调整数值"。
  推算口径 = §3.1 加点公式 + §3.2 比例减伤 + 通用自动加点(属性点全投力量)+ 非对应职业档(保守基准:职业已随登录下发,对应职业全投主属性会比推算略强,怪物死得略快),出手序 / 暴击 / 随机目标按引擎语义
  各跑 3000 场模拟,**未经真实战斗验证**。
  - **怪物**(`Monster.xlsx` 1-16 的 health / strength / speed;护甲随防御单位 ×12 同乘、减伤比例不变;抗性 / 暴击 / 奖励不变),三档目标沿用 09-11 / 09-13:
    教学怪 1、2 号参照 1 级没加点的号 5 下打死、每下约 3% 气血;普通怪 3-15 号参照同级通用号 3 下、约 6%、速度 0.9 倍
    (参照等级 4 / 6 / 8 / 10 / 12 / 15 / 18 / 21 / 25 / 28 / 33 / 38 / 45);首领 16 号参照 30 级通用号 12 下(3 人队)、约 12%、速度持平。
    09-13 那版(另一会话)的参照号物伤里含相性土相(30 级 +1800),相性删掉后普通怪血量约减半;力量不变(相性没加气血 / 防御);
    速度随单位 ×12 重算。新值(血 / 力量 / 速度):
    1 号 370/14/240、2 号 360/14/252、3 号 760/53/346、4 号 1050/63/410、5 号 1380/73/475、6 号 1620/82/540、
    7 号 1920/92/605、8 号 2250/106/702、9 号 2690/121/799、10 号 2940/135/896、11 号 3500/154/1026、
    12 号 3670/168/1123、13 号 4340/192/1285、14 号 4670/216/1447、15 号 5550/249/1674、16 号 12130/365/1320。
  - **副本**(胜率 / 回合中位数 / 胜后剩余气血中位数):1 级没加点单人副本 1 = 100% / 9 / 57%(robot battle_smoke 场景,
    远低于 120 秒超时);10~12 级通用单人副本 2 = 100% / 6~7 / 30%~54%;25~28 级通用 3 人副本 3 = 100% / 6~8 / 49%~60%;
    30 级通用单人副本 3 = 0%(预期:首领要组队);10 级没加点单人副本 2 = 77%。
  - **PVP**:`kPvpDamageScale` 0.2 → 0.3。0.2 是按含相性的伤害标的,相性删掉后同级通用 1v1 在 7 / 10 / 30 / 60 / 85 级
    要 15 / 13 / 9 / 8 / 7 下,节奏慢了近一倍;0.3 时为 10 / 8 / 6 / 5 / 5 下(全暴击 5 / 5 / 3 / 3 / 3),
    贴近 09-13 定的"30 级以上约 5 下、全暴击 3~4 下"。(2026-12-22 第四轮降到 0.25:加点与 +10 装备上来之后又快回四下,拉回约五下。)1 级 PVP 要 29 下(全暴击 15),低等级 PVP 本就少见,不单独调。
  - **防御 ×12 / 法力 ×4**(同日跟进,§2.2):护甲、防御、等级系数同乘 12,受伤比例逐位不变,上面的怪物血量 / 力量、
    副本胜率与 PVP 下数全部照旧;法力上限与技能耗蓝同乘 4,续航不变。怪物 `armor` 列 3~35 → 36~420。
- **`bonus_points` 一旦有写入方**，角色属性点总量能超过 425，单维度 n 越过满投点数后收益会超过表定比例；当前 b = 0 时线性延伸，恢复 b > 0 时还会超线性增长。
  目前没有写入方,不做截断;接道具 / 任务发额外点时须决定是否把 n 截到满投点数。
- **历史数值平衡（2026-09-11，旧口径，仅保留作对照，不是当前值）**。2026-09-10 角色系数上调后曾出现"怪物打不出伤害 / 低级副本一两回合结束 / 其它池相对价值倒挂";
  2026-09-11 按用户选定处理:其它池同比上调(§2.2),怪物重定(下文)。以下数字均为静态推算(口径 =
  `CalculateFinalDamage` + `Recalculate` + 通用自动加点,不算暴击),**未经战斗实测**:
  ① **怪物重定**(`Monster.xlsx` 1-16 的 health / strength / speed;护甲、抗性、暴击、奖励不变)。设计目标:
     - 新手教学怪(副本 1 的 1、2 号):参照 1 级**没加点**的号,5 下打死,每下掉对方约 3% 气血;
     - 普通怪(3-15 号):参照同级**通用自动加点**的号,3 下打死,每下掉对方约 6% 气血,速度约为对方的 0.9 倍;
     - 首领 16 号(副本 3):参照 30 级通用号,12 下打死(按 3 人队),每下约 12% 气血,速度与对方持平。
     参照等级:1、2 号 1 级;3-15 号依次 4 / 6 / 8 / 10 / 12 / 15 / 18 / 21 / 25 / 28 / 33 / 38 / 45 级;16 号 30 级。
     换算:血量 = 次数 × 玩家普攻伤害;力量 = 目标伤害 ÷ 0.95 + 玩家防御(玩家护甲 10 与普攻基础伤害 10 抵消)。
     参照等级是本次的假设,改它就按同一换算重算这三列。
  ② 推算结果:1 级没加点单人副本 1 约 10 回合胜、剩约 60% 血(robot battle_smoke 的 robot_9001 就是这个场景);
     1 级加点 4 回合;10~12 级通用单人副本 2 约 7 回合、剩 30%~55%;3 人队 25~28 级副本 3 约 7~8 回合、剩 45%~60%;
     单人 30 级打副本 3 会输;10 级完全不加点打副本 2 会输。越级刷低级副本仍然无伤(防御超过怪物力量即归零,属常规设计)。
  ③ **PVP 仍是同级首击秒杀,且更严重**:土相同比上调后物伤更高,同级通用 1v1 在 7 / 30 / 85 级都是一下打死
     (30 级一击约 6450 对 3250 气血),同速按 player_id 升序先手。怪物表管不到 PVP,需要引擎加 PVP 伤害规则,待决。
  ④ 技能表占位值:`Skill.xlsx` 的 damage 仍是 `100*level` / `1000*level` / `10000*level`,职业 1 的 13 号技能
     (`10000*level`,冷却 5 回合)手动释放可秒杀首领;自动战斗不选旧通用技能,不受影响。属技能表待定项,与本次改动无关。
     **2026-12-24 已了结**:旧占位技能对任何职业都不生效,没开放的职业也从表里删了,见 [class-skills.md](class-skills.md) §3.3。
- **改系数后的存量角色**:`DerivedAttributesComp` 不落库,改表后首次登录走 kLoad(旧上限未知,只夹不补),存活角色 HP
  不随新上限抬高(例:30 级通用方案满血 2150,新上限 3250 后仍 2150),MP 被截到新上限(1300 → 750)。这是"改属性
  不当治疗"护栏的预期副作用;要满状态上线需一次性 GM 回满或数据迁移。
  2026-09-14 删相性 / 仙魔后同理:老号首登少了这两池的加成,上限下降,HP/MP 被夹到新上限;分配到 201-205 / 301-304 的点
  当时由 `SanitizeSchemes` 清掉,不返还(池已不存在)。2026-10-23 起不再清理:这类键是未知键,原样携带、不生效、计入已用(§3.3)。
  落库的 `BaseAttributesComp.speed` 是旧单位,登录时 `Recalculate` 按新单位覆盖。
  防御 ×12 / 法力 ×4:项目未上线、没有老存档,不做迁移。本地测试号登录时护甲按职业表重写;当前法力只夹不补,
  会偏低但可用(阵亡复活或重建号即回满)。
- **历史发布说明（2026-09，以下旧/新值仅指当时单位与算法版本，不是当前数值验收）**：`AttributeDimension` / `AttributeAllocRatio` / `AttributeRule` 都不在 `BattleTableFingerprint` 里
  (只算 skill / buff / cooldown / skillpermission / dungeon / monster),跨 zone PVP 的快照由各 zone 用本地表和本地 scene
  二进制算。2026-09-13 起分叉已不只是表值:旧 scene 根本不读比例表,按(自然 + 分配)× 每点系数算。新旧镜像的 zone
  同时开放匹配时,同一个 85 级力量满投的号,旧 zone 快照物伤 = (85 + 425) × 50 = 25500,新 zone ≈ 4250 + 1062.5 = 5312,
  差 4.8 倍且没有任何告警——这次发布须先全量替换 scene 二进制与这三张表,再开跨 zone 匹配。
  2026-09-14 速度单位 ×12 同理:`Class` / `AttributeDimension` / `Pet` / `Monster` 四张表与 battle(`kMonsterDefaultSpeed` /
  `kFleeSpeedFactor` / `kPvpDamageScale`)、scene(`kFallbackBattleSpeed`)两个二进制必须同一批替换;混跑时新旧单位的单位
  同场出手,旧单位一方几乎永远后手。发布前清掉在途战斗房间(快照是旧单位)。
  防御 ×12 / 法力 ×4 再加 `Skill` 表与两个二进制里的 `combat_damage_rules.h`
  (battle 回合引擎与 scene 实时技能都编进它)、`kMonsterDefaultArmor`:旧二进制配新表时等级系数仍是 30 + 10 × 等级、
  护甲却是 120、防御按新系数 60 / 点,10 级玩家常驻减伤(护甲 + 防御 + 抗性 5%)从约 35% 顶到 60% 封顶(不封顶约 85%);
  新二进制配旧表则反过来,护甲与防御一起几乎失效,减伤从约 35% 掉到约 8.5%。表与二进制必须同一批替换。
- **tip 文案**:服务端只下发裸编号;客户端 `AttributeClient.DescribeTip` 镜像了 `Tip.xlsx` 的 attribute_error 组
  (25000-25014,base=25000)做中文映射,改表要同步。全仓统一的 tip 文案下发机制仍是缺口。
