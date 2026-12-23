# 宝宝(宠物)系统 —— 核心线

> **[2026-11-25 权威口径收口]** 本稿保留宝宝基础数据结构、四维资质推导与普通商店/野外捕捉的落地记录；以下两项后续已正式演进，请勿沿用旧述：① **宝宝战内已支持玩家按「攻击 / 障碍 / 辅助」三分类手动选招（每回合 1 招），并已扩展 3 套免费条目预设与五阶升阶（条目点 20→28 点）**，详见 [skill-planning/combat-rules.md](../planning/skill-planning/combat-rules.md) 与 [battle-skill-and-pet-cultivation-expansion.md](../planning/battle-skill-and-pet-cultivation-expansion.md)；② **已按 [project-vision.md](../planning/project-vision.md) 彻底废止“神兽充值抽奖”口径**，神兽（如春禧兽 `Pet.id = 101`）走免费定向活动领取与专属赠送容量（见 [battle-festival-beast-implementation-contract.md](../planning/battle-festival-beast-implementation-contract.md)）。

> 核心线落地日期:2026-09-09；2026-11-16 已补齐普通商店与野外捕捉，并通过本机 Docker 严格获取冒烟。
> §9 保留原始交接清单，当前实现与实际验证边界见 §10、§11。实现分布:
> `proto/common/component/player_pet_comp.proto`、`proto/scene/player_pet.proto`、
> `proto/battle/battle_data.proto`(宝宝快照 / 参战单位 / 结算)、
> `cpp/libs/services/scene/player/system/player_pet.{h,cpp}`、
> `cpp/libs/services/scene/player/system/pet_rules.h`(纯规则)、
> `cpp/nodes/scene/handler/rpc/player/player_pet_handler.cpp`(守护段)、
> `cpp/libs/services/battle/system/turn_battle_engine.cpp`(`InitPets`)、
> 策划表 `data/Pet.xlsx` / `data/PetRule.xlsx` + `AttributePool/AttributeDimension/AttributeAutoPlan`
> 中 `owner_type=1` 的新行。

## 1. 目标与非目标

**目标**(用户 2026-09-09 选定的"核心线"):宝宝数据与携带槽位、四个一级属性
(体质 / 灵力 / 力量 / 敏捷)+ 资质、按宝宝等级发点的手动加点与自动加点、
召唤 / 收回、以及**作为独立行动单位参加回合制战斗**。

2026-11-15/16 补齐普通宠物商店与战斗内野外捕捉，入口和限制见 §10。

**非目标(二期见 §8)**:合宠、洗资质 / 洗成长、
放生、宝宝技能书学习、宝宝独立经验曲线、宝宝的服务器权威跟随位置(AOI 实体)。

## 2. 与角色属性加点的关系:复用同一套表和同一套纯规则

用户明确选择"复用角色那套"。落地方式是给 `AttributePool` 加一列 **`owner_type`**
(0 = 角色,1 = 宝宝),两边共用同一份表、同一份 `attributerules`:

| 复用的东西 | 在哪 | 宝宝这边怎么用 |
|---|---|---|
| 点数总量换算 | `attributerules::TotalPoints` | 传**宝宝等级**而不是主人等级 |
| "目标已分配"校验(只增不减 / 单项上限 / 不超剩余) | `attributerules::ValidateAllocation` | 逐字节同一套 |
| 自动加点分配 | `attributerules::DistributePoints` | 同一套,方案取 `AttributeAutoPlan` 里 `class_id=0 && pool_id=宝宝池` 的行 |
| HP/MP 随上限变化按比例保持 | `attributerules::RescaleCurrent` | 同一个函数(本次把角色侧的私有副本提到共享头,两边口径不会再分叉) |
| 维度系数矩阵 | `AttributeDimension` 的六列 | 新增 401-404 四行,`pool_id=4` |

**互不可见是强制的**:`PlayerAttributeSystem` 的面板与三个写入口(Allocate / Reset /
AutoAllocate)现在都过 `IsPlayerPool()`,拿到宝宝池一律按"池不存在"拒绝;
`Recalculate` 也跳过宝宝维度。反过来 `PetSystem` 只认 `owner_type=1` 的池。
不加这道闸的话,角色面板会凭空多出一个"宝宝属性点"池,而角色的加点接口能直接改宝宝的维度。

## 3. 计算口径

### 3.1 数据分层(与角色同构)

| 层 | 载体 | 是否落库 |
|---|---|---|
| 宝宝等级 | `PetInstance.level` | ✅(派生自主人等级,存下来只为离线展示与结算夹取) |
| 已分配点 | `PetInstance.allocated` | ✅ |
| 资质 | `PetInstance.aptitude` | ✅(出生随机,终身不变) |
| 当前 HP/MP | `PetInstance.health / mana` | ✅(残血跨登录保留) |
| 点数总量 | 无 | ❌ 按宝宝等级 + `AttributePool` 实时算 |
| 二级属性 | 无 | ❌ **每次现算**(`PetSystem::ComputeDerived`) |

二级属性连缓存都没有:宝宝数量以 `PetRule.max_pets` 计(2026-10-13 调至22),现算成本可忽略,
换来的是"已分配点 + 资质 + 主人等级"三个输入之外**没有第二份真相**。

**上线前置:DB 新列**。`player_database.pet_component`(字段 12)是一列新的 MEDIUMBLOB,
与 `attribute_component` 当初同一个坑:proto2mysql 的 SELECT/REPLACE 枚举 descriptor 全部字段,
存量库缺这一列时**整行玩家数据读写都报 Unknown column**,不只是宝宝丢失。部署前必须
`cd go/db && go run ./cmd/migrate -command up`;`go/db/model`、`go/login/model`、
`go/player_locator` 三份 `mysql_database_table.sql` 已同步加列。〔2026-12-18 更正:这三份文件已删除,建表只走迁移。〕

### 3.2 等级:跟随主人,不设第二个等级真相

```
宝宝等级 = min(主人等级, PetTable.level_cap)
```

角色战斗经验已累计入账，但升级曲线仍未接(角色等级只能 `GmSetPlayerLevel`)，给宝宝单开一条经验曲线就是造第二份
"等级从哪来"的真相。因此核心线让宝宝等级完全派生:主人升级 → `PlayerUpgradeEvent` →
`PetSystem::RecalculateAll(kLevelChanged)` → 推列表。宝宝的独立经验是二期(§8)。

主人等级一律读生效等级 `playerlevel::CappedLevel`(0 按 1、超上限的存储等级按上限,2026-10-23)。
主人等级低于出战宝宝时取消出战**只在 `kLevelChanged` 做**;加载(`kLoad`)不写 `active_pet_id` ——
召唤与战斗快照本来就按主人等级拦截,留着的出战指针带不进战斗,而加载期按本版本解读改写出战状态会随存盘落库。

宝宝自己的存储等级只升不降(换低级主人、主人降级都不回落),所以它可能高于本版本的 `PetTable.level_cap`
(新版本调高上限后回滚,或经交易从上限更高的版本带进来)。这时存储等级原样携带,玩法一律读**宝宝生效等级**
`min(存储等级, level_cap)`(`player_pet.cpp` 的 `PetEffectiveLevel`,2026-10-30):总点数、二级属性、列表与战斗快照的等级、
召唤 / 参战的"主人生效等级 ≥ 宝宝生效等级"判定都用它;只有成长的只升不降比较读存储等级。与主人的 `CappedLevel` 同一条规则
(`mixed-version-persist-field-protection.md` §12.2)。

### 3.3 一级 → 二级

```
维度值(面板显示) = AttributeDimension.base_per_level × 宝宝等级 + 已分配点
二级属性 = PetTable 初值(init_health / init_mana / init_speed)
           + Σ(维度值 × 该维度系数 × 资质[该维度] / 10000)
```

**资质只放大贡献,不放大面板上的维度值** —— 玩家看到的"力量 50"是实打实的 50 点,
资质高低体现在这 50 点换来多少物伤。这样"我加了 5 点力量,物伤涨了多少"始终线性可预期,
而不同资质的同种宝宝差在斜率上。

**"成长率"是派生展示量**,`= 四维资质的算术平均`,由服务器算好塞进 `PetInfo.growth`,
**不落库**。存第二份就会和 `aptitude` 分叉,而它只是给玩家一眼看的概括数。

当前 HP/MP 随上限变化的规则与角色**逐条对齐**(`PetSystem::RecalcReason`):
- **升级**(`kLevelChanged` 且等级真的涨了):上限抬高按绝对增量补当前值;降级只夹。
- **加载 / 加点 / 洗点**:按比例保持 `hp × newMax / oldMax`(活着至少留 1)。
  不这么做的话"洗点降上限 → 再把点加回来"就是宝宝的免费回血,和角色那条 2026-09-04
  被堵掉的白嫖路径一模一样。
- **已分配 > 总量不再收敛**(2026-10-23,`mixed-version-persist-field-protection.md` §12.1 D3 / D4):
  与角色同一套"加点统一规则"(`player-attribute-allocation.md` §3.3,纯规则在 `attribute_allocation_rules.h`):
  - 加载与重算不改写、不返还 `PetInstance.allocated`;以前加载时删掉不属于宝宝池的键(`SanitizeAllocations`)、
    超额整只清空返还(`RecalculateOne`),回滚一次就删、升回也恢复不了;
  - 已知维度 = 本版本表里属于宝宝池的维度;其余的键(新版本加的维度、角色维度、表里查不到的)是未知键:原样携带、永不生效、计入已用;
  - 宝宝池生效 ⇔ Σ已知 ≤ 按宝宝等级算的总量且不超单项上限;不生效时全部已知维度按 0 参与二级属性、列表 `value`、
    战斗快照与结算夹取 —— 唯一出处是 `BuildDimensionInputs`(`ComputeDerived` 与 `FillPetInfo` 都经它,不另写判定);
  - 剩余点 = 生效 ? max(0, 总量 − Σ已知 − Σ未知) : 0;加点只写变化的键,不生效时回 `kPetPointsNotEnough`;
  - 洗点只清宝宝池已知维度、未知键原样保留;Σ已知 == 0 回 `kPetNothingToChange` 不扣费;不生效时免费并打 WARN
    (`metric=allocation_reset_free_ineffective`),列表 `reset_cost_gold` 与实际扣费同一个函数;
  - 旧上限 / 新上限都按生效值算,从不生效状态洗点 HP/MP 不变;
  - `kLoad` 时对不生效 / 带未知键的宝宝各打一条 WARN(`metric=allocation_not_effective`),不写数据。
  用例:`player_feature_handler_test.cpp` 的 `PetAllocationTest`(未编译,待 Gemini 验证)。

## 4. 协议(`proto/scene/player_pet.proto`,service `ScenePetClientPlayer`)

| rpc | 语义 |
|---|---|
| `GetPetList` | 拉全量列表(上限 / 剩余点 / 资质 / 成长率全在里面;维度名 / 说明 / 种类名由客户端按 ID 查表（2026-12-11 修订，见 [localization-ui-text-system.md](localization-ui-text-system.md) 第九节）) |
| `GetPetShop`（402） | 普通宠物商品、银两价格、当前余额与下一购买序号 |
| `BuyPet`（403） | 按服务端报价与单调序号购买，返回实例、余额和全量列表；原号原参数重试复用回执 |
| `SummonPet` / `RecallPet` | 出战 / 收回(同时只能出战 1 只) |
| `AllocatePetPoints` | 确认加点:提交该宝宝的"目标已分配值"(全量、幂等) |
| `ResetPetPoints` | 洗点,按 `AttributePool.reset_cost_gold` 扣金币 |
| `AutoAllocatePetPoints` | 算推荐分配,**只算不落** |
| `RenamePet` | 改名,按 `PetRule.rename_cost_gold` 扣金币 |
| `NotifyPetListChanged` | 服务器主动推列表(主人升级 / 结算回写) |
| `GmGrantPet` | GM 测试发宝宝，**仅 dev/test 可用**，普通获取不依赖它；见 §8 第 1 条与 `cpp/nodes/gate/SECURITY.md` §3 |

**写口径与角色一致**:每个写操作成功后回全量列表,客户端整体覆盖,不做增量合并。
所有面板写操作在**跨 zone 冻结(`PlayerFrozenComp`)与战斗在途(`InBattleComp`)期间一律拒绝** ——
快照已经出去了,这时候改宝宝会让局内单位和面板分叉。

**消息号与限流**:消息号以正式生成的 `proto/message_id.txt` 为准，新增商店两条为 402/403，已加入 `MessageLimiter`。
新协议上线前必须给 `data/MessageLimiter.xlsx` 加行,否则吃默认档(3 次/窗口),
UI 连点第 4 个包就 `kRateLimitExceeded(1008)`,现象是"请求无响应"而不是错误提示。
改表后要重启 gate。**这一步依赖生成后的实际号,见 §9 交接清单第 3 条。**

## 5. 战斗:宝宝是独立行动单位

用户选定"独立参战单位"。实现只在三处接缝:

1. **scene 组快照**:`BuildBattleSnapshot` 在主人快照里挂 `BattlePlayerSnapshot.pets`
   (repeated,核心线恒为 0 或 1 只)。属性逐项对齐玩家快照:`base_attributes` 带 speed
   与当前 HP/MP,`max_*` 与物伤 / 法伤 / 防御来自现算的二级属性。
   **死宝宝(health==0)不参战** —— 带进去就是开局即倒的空单位。
2. **引擎 `InitPets`**:在 `InitPlayers` 之后追加(阵位按插入序,主人先站前排),
   宝宝的 `actor_id` 是**引擎局内号**(`kPetActorIdBase + 序号`),真实 pet_id 存在
   `BattleActorState.pet_id`,结算回写只认后者。
   **为什么不能直接用 pet_id(2026-09-11 修正)**:scene 经
   `tlsGuidSegmentRegistry.Get(GuidKind::kItem).TryNext` 从 item 号段取 pet_id,而号段改造后
   player_id 与 item id **都从 1 起递增**。最初的 `actor_id = pet_id` 让 N 号玩家带 N 号宝宝必然同号,
   `InitPets` 查重后拒绝开局 —— 上线第一天就会出现"带宝宝进不了战斗"。本机当时靠把 item 号段起点
   抬到 2^40 临时躲开,那只是数据库里的一次性处理,不是修复。
   现在非玩家单位(怪物 / 宝宝)的局内号统一放进 bit63 打标的保留段(`kEngineLocalActorIdFlag`),
   `InitPlayers` 对落进这个段的 player_id 直接拒绝开局,所以撞号在构造上不可能发生。
   怪物顺手一起迁了:旧的 `kMonsterActorIdBase = 1000000` 在第 100 万个玩家进 PVE 时会与 0 号怪同号,
   而怪物追加不查重,是静默打错单位。
   宝宝的归属只认所在快照的 `player_id`,快照自带的 `owner_player_id` 只用于对账,
   `team_index` 跟随主人,`actor_type = BATTLE_ACTOR_TYPE_PET`。
3. **结算**:`BuildSettlement` 把该主人名下的宝宝终值塞进
   `BattleSettlementData.pets`;scene 的 `ApplySettlementToEntity` 按现算上限夹后落实例。

**宝宝没有客户端行动权**,这是核心线最重要的一条取舍:

- `is_auto = true`,每回合由 `FillDefaultActions` 代打。2026-10-13 起,按快照中的技能顺序
  选择第一个满足既有施法校验的技能,目标取单位插入序中的首个存活敌方;没有可用技能则普攻。
  冷却、法力和沉默复用玩家的施法规则,出手时再次校验,失败回落普攻;
- `SubmitAction` 本来就只收 `BATTLE_ACTOR_TYPE_PLAYER`,`SetActorAuto` 同样只认玩家 ——
  所以客户端既不能指挥宝宝,也不能把它的自动关掉;
- `AllPlayersReady` 只数玩家单位,**带宝宝不会拖慢任何一个回合**。

代价:玩家不能给宝宝下指令(问道里可以)。指挥宝宝需要一条"主人代宝宝提交行动 + 归属校验"
的新路径,留给二期(§8)。选技能与预选目标不消费 RNG;无技能宠物的随机普攻路径保持原样。
非挂机玩家超时、怪物的默认行为仍是普攻;挂机玩家优先选职业主动技能,选不出才普攻(class-skills.md §6.5)。
引擎过滤缺表、被动、开关、持续施法技能,
同种子同输入保持确定性;配置技能的宠物会产生真实 `SKILL` / `MANA` / `DAMAGE` 事件,
客户端依事件播放施法和受击动作,不由客户端伪造战斗结果。

已知语义(有意为之,不是缺陷):
- 主人逃跑 / 阵亡后宝宝仍在场,直到本方全灭 —— `SideWiped` 数的是全部单位;
- 宝宝阵亡后由结算回满(`ApplyBattleSettlement`)。不回满的话 0 血宝宝会被
  `BuildBattleSnapshot` 一直挡在门外,玩家再也带不出去且没有任何提示。

## 6. 表

- **`Pet`** —— 种类:`name` / `desc` / `model_id` / `quality` / `unlock_level`(可携带的最低主人等级)/
  `level_cap` / `init_health` / `init_mana` / `init_speed` / `aptitude_min[4]` / `aptitude_max[4]` / `skill[4]`，
  2026-11-15 新增 `shop_price_gold` 与 `acquisition_tier`（获取档次独立于品质，见 §10）。
  资质区间按维度顺序 401 体质 / 402 灵力 / 403 力量 / 404 敏捷 排。原四行:灵狐(快 / 法)、
  石灵(肉)、金猊(物理)、云鹤(法系)。2026-10-13 接入归档宠物时保留原种类 ID 与数值,
  新增18种类;灵狐/云鹤沿用原1/4身份绑定灵玥/云啾啾美术,石灵/金猊保持原无技能行为。
  20只归档宠物通过种类自带技能14施法,技能号来自正式 `Skill.xlsx`,不写入存量实例副本。
  2026-12-01 / 12-02 上线前清理旧宠:删掉 1–5、7、9、11、13–15、19、21、22 号(原四行全在内),
  台账 `permanent_ids/pet_ids.txt` 同提交删 id;起步首宠改 6 号绛铃。2026-12-04 起 21、22 号复用给小赤兔、小的卢。
  2026-12-10 台账补记 `retired=` 1–5、7、9、11、13–15、19,这些 id 永不复用,表里再出现即导表失败;21、22 号已在用,不退役。
  上线后已发布的行不删、删掉的 id 不复用,见 data/AGENTS.md「行 id 只增不删」。
- **`PetRule`** —— 单行全局:`max_pets` / `name_max_len` / `rename_cost_gold` / `summon_cooldown_seconds`。
- **`AttributePool` 新增行 4**:宝宝属性点,1 级解锁、每级 5 点、`owner_type=1`、洗点 300 金、30 级以下免费。
- **`AttributeDimension` 新增 401-404**:宝宝的体质 / 灵力 / 力量 / 敏捷,系数比角色低一档。
  2026-09-11 随角色系数上调按原倍率同步:体质 42 血 + 3.75 防 / 灵力 7.5 蓝 + 33 法伤 / 力量 40 物伤 / 敏捷 2.5 速度
  (原 25 + 1.5 / 15 + 2.5 / 4 / 2.5;角色当时为 50 + 5 / 10 + 40 / 50 / 3,换算规则见 `player-attribute-allocation.md` §2.2)。
  2026-09-14 速度单位 ×12(与角色同步):敏捷 2.5 → 30 速度,`Pet.init_speed` 12 / 6 / 9 / 10 → 144 / 72 / 108 / 120。
  同日防御 ×12 / 法力 ×4(与角色同步):体质 3.75 → 45 防、灵力 7.5 → 30 蓝,`Pet.init_mana` 200 / 80 / 100 / 300 → 800 / 320 / 400 / 1200。
- **`AttributeAutoPlan` 新增行 4**:宝宝通用方案(力量 3 : 体质 2 : 敏捷 1)。
  初始方案按只普攻设计,没有灵力。2026-10-13 接入种类技能后仍保留这个通用方案,
  避免改变旧物理宠的分配;带法术宠物可手动投401-404。按宠物种类选择不同推荐方案尚未实现(2026-12-21 已实现,见下条)。
- **2026-12-21 按种类推荐加点**:`Pet` 加 `auto_plan_id`(外键 `AttributeAutoPlan`,必须是宝宝池 `pool_id=4` 的行);
  `AttributeAutoPlan` 新增行 5「宝宝法系」(灵力 3 : 体质 2 : 敏捷 1),现有种类全部填 5(自带伤害技都是法术群攻 `10006`);
  行 4 改称「宝宝物理」,种类没指定方案时用它。`PetSystem::AutoAllocate` 先取种类方案,行缺失或不是宝宝池的行时
  记错误日志并退回行 4。依据与仿真见 `docs/planning/balance-round3-rules-20261221.md` 2.6。
- **`Tip` 新增组** `//pet_error base=26000 width=1000`,17 个码。

**加一种宝宝 = 加一行 `Pet.xlsx`,不改任何代码**;
**改宝宝的属性收益 = 改 `AttributeDimension` 的 401-404 四行,不改任何代码**。

2026-10-13 客户端测试领取仍走现有 dev/test `GmGrantPet`,一次领取一只且遵守22格携带上限,
不在登录时批量送宠、不开放生产GM。出战、收回、战斗快照与结算沿现有 `PetSystem` 链路;
角色需满足种类 `unlock_level`,同时只出战一只。技能14为单体法术,无附加buff,每次消耗40法力,
使用冷却组3(10000ms折算2回合、回合末递减),法力足够时施法与普攻交替。
新增18种类按客户端交付清单顺序使用5–22号、模型1005–1022,初始属性、资质区间与解锁等级
先复用原灵狐行,仅独立名称、描述与模型身份;这是一套可测试的初始数值,不代表已完成种类平衡。

## 7. 不变量

1. `PlayerPetComp` 的任何写入只经 `PetSystem` 的静态函数,每次写完都 `RecalculateAll`。
2. `pet_id` 只由 scene 经 `tlsGuidSegmentRegistry.Get(GuidKind::kItem).TryNext` 铸,
   沿用 item 号段,且**铸号成功后才新增宠物**。号段未就绪或已耗尽等发号失败时
   返回 `kPetIdGenerateFailed`,不新增任何宠物。
3. 宝宝的二级属性任何时候都不落库、不缓存。
4. 战斗在途 / 跨 zone 冻结期间拒绝一切宝宝写操作。
5. 种类行缺失(改表 / 删行)时**保留实例**、召唤时拒绝、日志 WARN ——
   玩家资产不能因为策划删了一行表就悄悄消失。
6. 加载与重算不改写 `PetInstance.allocated`(未知键原样携带、超额整池按 0 生效),`kLoad` 不写 `active_pet_id`(§3.2 / §3.3)。

## 8. 已知缺口 / 二期

1. **普通获取渠道已接入（2026-11-15）**：银两商店及开放模板内的野外捕捉见文末。
   变异令牌兑换的名单与数量尚未制定，当前只预留分类并关闭普通商店/捕捉发放；**2026-11-25 已正式废止旧版“神兽充值抽奖”预留**，神兽改为免费定向活动取得（如「瑞兽迎春」，详见 [battle-festival-beast-implementation-contract.md](../planning/battle-festival-beast-implementation-contract.md)）。
   以下为此前 GM 入口的收口记录：
   ~~**`GmGrantPet` 今天没有任何鉴权**,任何客户端都能自助发宝宝~~
   **2026-09-18 已收口(未编译)**:gate 侧有了「按消息号的 GM 白名单」
   (`cpp/nodes/gate/gate_gm_client_messages.h`),六条客户端 GM 消息(含 187 `GmGrantPet`)
   在 `GATE_RUN_MODE` 非 dev/test 时一律拒绝;scene 侧另有第二道锁
   (`player_gm_guard.h`,判据 `SCENE_RUN_MODE`)。默认(未设置)= prod = 关闭,
   部署链从不注入这两个变量。见 `cpp/nodes/gate/SECURITY.md` §3。
   **注意这是"关掉",不是"给 GM 发宝宝做了鉴权"**；新普通渠道不依赖该 GM 开关。
2. ~~**宝宝不可指挥**:见 §5。~~（**已演进**：后续战斗引擎已实现宝宝按攻击/障碍/辅助三分类手动选招、每回合 1 招，并已支持 3 免费条目预设与五阶升阶，详见 [skill-planning/combat-rules.md](../planning/skill-planning/combat-rules.md) 与 [battle-skill-and-pet-cultivation-expansion.md](../planning/battle-skill-and-pet-cultivation-expansion.md)。）
3. **宝宝没有服务器权威位置**:召唤只是一个状态位 + 下发给客户端,场景里不生 AOI 实体,
   跟随表现由各自客户端推算。别的玩家看到的宝宝位置因此不是权威的。
4. **合宠 / 洗资质 / 洗成长 / 放生 / 技能书**:全部未做。资质字段已经就位,洗资质接上去
   只需要一条改 `aptitude` 的写入口。
5. **宝宝独立经验与升级**:见 §3.2。
6. **`summon_cooldown_seconds` 表列已在,但核心线未实施冷却**(召唤/收回是纯状态位切换,
   没有可被刷的副作用)。接跟随实体后需要补。
7. **宝宝在场景里没有跟随实体**:见缺口 3,客户端自行在主人身边挂模型。
8. **反复跑冒烟会把槽位塞满**:核心线没有放生,`pet_smoke` 每跑一次多一只宝宝;
   脚本在满槽时自动改为复用既有宝宝(所以永远可重复),但 `GmGrantPet` 那条断言会被跳过。
   接了放生之后应改成"跑完自己收拾"。

## 9. 2026-09-09 原始交接清单（历史，当前证据见 §11）

以下保留初次交接时尚未验证的清单，不代表当前验证结论；2026-11-16 已执行的构建、测试与实机获取验收见 §11。

1. **导表**(必须最先跑,后面全都依赖它):`dev.bat gen`。
   产出应包含 `pet_table` / `petrule_table` 的三语言管理器、
   `attributepool_table` 多出 `owner_type` 列与索引、`pet_error_tip` 的 pb。
   失败多半是 xlsx 列与 `data/schema/*.proto` 对不上,导表器会指出是哪一列。
   跑完补 `py tools/data_table_exporter/tools/gen_schema_index.py`。
2. **proto 生成**:按本机现行流程重生成 proto 产物 —— Go 侧走 `cd go && build.bat`,
   `proto/message_id.txt` 的发号与 scene handler 骨架由 `tools/proto_generator`(proto-gen)产出。
   **判据看产物而不是命令**:`message_id.txt` 出现 9 个 `ScenePetClientPlayer*` 新号、
   `cpp/nodes/scene/handler/rpc/player/player_pet_handler.{h,cpp}` 被重写且守护段内容仍在。生成器会重写
   `cpp/nodes/scene/handler/rpc/player/player_pet_handler.{h,cpp}` 与
   `player_service_interface.cpp` —— 守护段(`///<<< BEGIN WRITING YOUR CODE`)里的实现会被保留,
   若生成后守护段内容丢失请立刻停下报告。
3. **限流表**:第 2 步产出 `message_id.txt` 后,把 `ScenePetClientPlayer*` 的 9 个号
   加进 `data/MessageLimiter.xlsx`(建议:读类 10 次/秒,写类 5 次/秒,tip 1000),
   再跑一次 `dev.bat gen`,重启 gate。**漏了这步的现象是"点了没反应",不是报错。**
4. **DB 迁移**:`cd go/db && go run ./cmd/migrate -command up`,确认
   `player_database` 多出 `pet_component` 列。
5. **C++ 编译**(MSBuild 必须串行 `/m:1`):`table` → `scene`(lib)→ `scene`(node)→
   `battle` → `turn_battle_engine_test`。
6. **单测**:`build/cpp/tests/turn_battle_engine_test.exe`,重点看新增三条
   `PetJoinsOwnerTeamAndActsWithoutClientAction` /
   `PetIsNotControllableByClient` / `PetFinalStateGoesIntoOwnerSettlement`,
   以及既有全部用例仍为绿(宝宝改动动了 `Initialize` 与 `BuildSettlement`)。
7. **robot 端到端冒烟**:`cd robot && go build ./...` 后
   `robot.exe -c etc/pet_smoke.yaml`(账号 robot_9102,12 步,通过打 `PET_SMOKE_OK`)。
   **必须在第 3 步限流表补完并重启 gate 之后跑**,否则第 4 个包起就吃默认限流(3 次/窗口),
   现象是"等响应超时"而不是拒绝。冒烟里 `pool-isolation-char` 那两条断言守的是
   §2 的 owner_type 分流(角色面板不得出现宝宝池)。
8. **客户端**(独立仓库 `../mmorpg-client/`,已获用户 2026-09-09 授权改动):
   `pwsh -File tools/gen_proto.ps1`(已把两个 pet proto 加进列表)+
   `pwsh -File tools/gen_messageids.ps1`(要在服务端 `message_id.txt` 发号之后跑),
   再 `pwsh -File tools/client_compile_check.ps1`;EditMode 用例
   `Assets/Tests/EditMode/Battle/PetClientTests.cs`(11 条)。
   注意 Unity 命令行跑测试**不能带 `-quit`**(`-runTests` 自己会退出)。
9. **手动端到端**(最后的观感确认):登录 → HUD 右侧「宝宝」入口 → GM 发一只 →
   看资质/成长率/剩余点 → 自动加点 → 确认 → 出战 → 排一场 PVE,
   确认战报里有宝宝的普攻事件、战后面板里宝宝血量已回写。

## 10. 普通玩家获取渠道（2026-11-15/16）

### 10.1 商店、档次与持久回执

宝宝面板的「商店」读取服务端商品、价格、当前银两与最低携带等级。所有现有 22 种暂按普通宠物配置；`Pet.acquisition_tier` 的 0/1/2 分别表示普通/变异/神兽，独立于已有 `quality`。首版银两售价为 `1000 × quality × unlock_level`，由 `shop_price_gold` 控制，0 表示停售。变异与神兽均拒绝普通商店与野外捕捉；旧稿预留的“神兽充值抽奖”已按 [project-vision.md](../planning/project-vision.md) 废止，神兽改为免费定向活动渠道（如 [battle-festival-beast-implementation-contract.md](../planning/battle-festival-beast-implementation-contract.md) 的春禧兽）。

`BuyPet` 携带服务端下发的单调 `purchase_sequence`、种类和原报价 `price_gold`。最近成功的序号、种类、实例 ID、价格（`PlayerPetComp` 字段 3–6；Java 私有 `PetState` 对应字段）与银两、宠物一同持久化。原号原参数重试返回原实例；更旧序号、同号改参数或新购买报价不符时拒绝，不重复扣款或发放。Unity 超时、断线及刷新后保留待确认的原购买请求，重试不用新序号。

服务端在扣款前校验获取档次、价格、余额、等级、容量、宠物状态与未知表语义，并准备完整实例。战斗中和跨区冻结时拒绝购买。C++ 使用既有货币系统扣款，Java 在同一领域提交中写钱包、宠物和回执；审计仍按正式资产流水路径记录。Java 持久 schema 台账只追加 `0003.schema`，旧代原件和未知字段保留。

### 10.2 野外捕捉与结算

宝宝面板「捕捉」进入 `PVE_SOLO` 配置 4（`PlayMode` 行 7）；有未确认购买、匹配/战斗在途或携带位已满时不进入。`Dungeon.allow_pet_capture` 明确开放捕捉，`Monster.capture_pet_table_id/capture_rate` 指向普通宠物与概率。首版 Monster 1/2 对应宠物种类 1/2：满血 25%，按损失气血比例升至最多 75%。原副本档、活动、PvP、缺失怪物数据的兜底以及非普通宠物均不开放。

战斗命令环选择「捕捉」后选择符合条件的野怪，消耗本人本回合行动。服务器再次校验目标仍存活、种类、等级及进场快照中的 `pet_capture_slots`；同回合目标已被别人捕捉或击杀，不自动改选目标。成功后标记归属并使目标离场，不计击杀或产生该怪物掉落；客户端按正式捕捉事件显示结果，不自行发宠物。

`captured_pet_table_ids` 随本人战斗结算提交。scene 先准备整批实例并复核容量、表语义、号源与原宠物状态，所有资产预检成功后沿既有战斗结果账本一次提交。失败时保留结果等待重试，重复结算不会重复发宠物。C++ 与 Java 均已实现，默认旧快照的可捕捉数量为 0。

## 11. 2026-11-16 实际验证与部署边界

- **普通获取实机通过**：严格 robot 使用新建独立开发账号，仅用 GM 准备等级和银两，宠物全部由普通 RPC/战斗取得。读取 22 个商品，以 1,000 银两购买一只；立即原号重试未重复扣款或发宠；配置 4 实际捕捉成功，`SIDE_A_WIN` 后 scene 结算为两只；退出重登列表完全相同，持久购买回执重试仍不扣款。进程退出 0，日志含 `PET_ACQUISITION_SMOKE_OK`：`build/verification/pet-acquisition-live-20261116-strict-final.log`。
- **客户端**：Unity 原生 EditMode 78/78，零失败、零跳过；当前 Editor Play 已加载新版功能并从 `127.0.0.1:8081` 读到 zone-1。独立 release 在资源打包阶段中断，没有可用 exe；本次实际测试客户端为 Editor。证据在客户端 `.codex-artifacts/pet-acquisition-20261115/native-tests.xml` 与 `current-test-client-status.json`，机器人端到端不冒充 Unity 人工点击验收。
- **Java 完整游戏服**：版本 `0.1.0-SNAPSHOT`，ContractSync 通过。battle-engine 2,395（跳过 1）、player-store 211（跳过 8）、audit 38（跳过 1）、scene 1,975（跳过 9）均零失败/错误，合计 4,619 项、19 跳过；capture 最终定向 5/5。缺该版本 TiDB fixture 的 `AuthorityPoolTiDbTest`、`SceneMaintenanceDrainTiDbTest` 明确排除，不算通过。日志与两版对齐记录在 Java 仓 `.codex-artifacts/pet-acquisition/`、`PARITY.md`。
- **Docker 构建**：C++ 三节点、Go 11 个服务/构建目标、Java gateway 全部构建成功。最终 C++ 镜像 `local/xuanming-node:debug-20261116t054035.765162z`，ID `sha256:dd6057beda2f6f610a0b9fe62f27f4fe239dd7c98a6ae9b012dc72702d2a1afc`；它修复了将内部 `kSuccess=1000` 错写为客户端错误码的问题，成功回包保留 0/无 `error_message`。正式构建回执在 `build/verification/docker-rebuild-cpp-20261116T053755.815540Z/build/result.json`。C++ native 测试套件本轮未完整执行，不能用镜像编译成功代替测试通过。
- **Docker Java 网关测试与 Java 游戏服分开计数**：统一恢复批 `build/verification/docker-rebuild-all-20261116T050548.859818Z/java/` 共 469 项，464 通过、5 项既有外部 DB 测试跳过、0 失败/错误/异常跳过；authority_jdbc 32/32 含真实 owned TiDB 权限测试，Redis 14 项实际执行。没有放宽跳过名单，fixture 经正式新 boot 验证后关闭。
- **运行数据**：活动地图原覆盖目录保留旧表，不能只更新镜像。新批 `build/verification/authored-festival-pet-acquisition-20261116/` 由 `tools/navmesh_baker/refresh_authored_runtime_tables.py` 调正式沙盒导表产生；保留旧 BaseScene/World 四产物，仅更新 Pet/Monster/Dungeon/PlayMode/MessageLimiter 十产物及真实 manifest。旧批、正式源表未改；4 项保护测试、现有 receipt/overlay 校验及独立只读审查通过。最终六消费者已运行健康并使用新覆盖表；match 镜像内表原已是本次版本，不额外挂载。
- **恢复与最终校验**：统一构建后首次更新曾因一次性注册容器临时占用静态地址、gateway 注册未知结果而失败；正式注册/串行重建后恢复，业务数据、密钥与卷保留。旧失败回执不改写，后续表部署原回执还保留了未重建服务标签使用旧 overlay 导致的快照校验失败；只读补验收精确区分新旧标签后确认部署成功。最终六消费者源码、运行产物、新表只读挂载与导航 SHA 全部匹配：gate/scene/battle 各 22,078 个源码输入，login 774、scene-manager 752、player-locator 704，均无差异；其他服务的容器 ID 与启动时间保持。证据为 `build/verification/pet-acquisition-apply-20261116/verification-result.json`（`DEPLOYED_AND_VERIFIED`）及 `source-and-runtime-data-check.json`，均 `success=true`。独立临时 Redis 测试容器已删除，现有 Redis Cluster 和玩家数据保留。
