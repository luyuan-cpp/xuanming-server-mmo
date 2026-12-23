# 技能说明改写对照：66 条策划备注改为玩家效果描述（2026-12-10）

> 2026-12-11 第二批：其余 21 条技能说明、9 条技能卷宗说明、3 条界面文字，见第 8 节；同日起导表时拦截策划备注与内部技能代码，见第 9 节。

> 供负责人审阅。补丁脚本 `tools/scripts/skill_player_description_xlsx_patch.py`；「待平衡」标记移到 [首测参数 §6 平衡待办](first-test-parameters.md#6-平衡待办说明里去掉首测参数待平衡的-66-个技能2026-12-10)。

## 1. 背景

2026-12-09 的战斗技能面板改动（[battle-skill-cast-verdict.md](../../design/battle-skill-cast-verdict.md)）在战斗里把被动、条件追击技能做成只读行，原样显示技能说明；技能书本来也显示说明。复核时发现技能表 192 条里有 66 条说明是策划的设计备注：全部以「；首测参数，待平衡。」结尾，有的还夹着「承接 A09、B04」「宝宝猛击原型」「用于压制物理输出」「为草案」。英文译文带着同样的内容（`CBT params, TBD`、`inherits A09`、`archetype`）。这些都是玩家能直接看到的文字。

## 2. 改了什么

| 位置 | 改动 |
|---|---|
| `data/Skill.xlsx`，工作表 `Skill`，列 `description` | 66 格：业务表自带的中文，作兜底 |
| `data/localization/TableText.xlsx`，工作表 `TableText`，`(Skill, 技能 ID, description)` 行 | 这 66 行的 `zh_cn`、`en` 两列，共 132 格 |

- **两处的关系**：`TableText.xlsx` 是业务表文本字段的多语言覆盖表，客户端按语种叠加到业务表上，业务表原字段留作兜底（[本地化设计 §七](../../design/localization-ui-text-system.md)）。两处都由人工维护，导表各读各的，没有谁从谁生成，所以按仓里既有补丁（如 `economy_95to5_time_value_xlsx_patch.py`）的做法两处同步改。改前核对过：66 行的 `TableText.zh_cn` 与 `Skill.description` 逐字相同。
- **英文也改**：`en` 列是同一条说明的英文版，带着同样的备注，切到 English 的玩家照样看得到，一并改了。
- **只改文字**：ID、数值、Buff 一律不动。脚本按技能 ID 定位，格子是旧文案才替换，是新文案就跳过，是别的内容就报错退出、两张表都不写，不覆盖别人的改动。
- **两张表的其他格子**：执行前后逐格比对，只有这 198 格变了。

## 3. 改写规则

1. 只写效果，一两句。不写「承接…」「…原型」「用于压制…」「首测参数」「为草案」这类设计用语。
2. 不写具体数值：倍率、百分比、回合数、层数、目标数、概率都不写，数值还在平衡。目标数、耗蓝、冷却由客户端技能书与宝宝面板按配置单独显示。只留一处不属于平衡参数的机制常量：「舍命破灵」的「气血降至 1 点」，这是 `health_cost_mode=1` 的定义。
3. 目标数只用「多名」「单个」。人物、宝宝都能学但宝宝只打单体的技能（`caster_mask=3` 且 `pet_max_targets=1`：10010、10014、10016、10025、10026、10027、10033、10034），不写人数，免得宝宝施放时说错。
4. 有命中率的效果写「尝试」「有几率」；按目标逐个判定的写「（逐个判定）」。
5. 赛季技保留「【破阵之季免费】」前缀，与其他赛季技一致。
6. 2026-12-22 起，八个群体控制技的说明末尾加一句对人战的限制：「对人战命中率降低，最多选 1 名目标，每侧 3 人及以上时最多 2 名。」这句带数字，是规则不是平衡参数；不写的话，玩家看着面板上的「敌方 5」会以为是故障。涉及 10020～10024、10038、10103、10104。规则见 [第四轮规则](../balance-round4-rules-20261221.md) 2.2。
7. 每条都对照战斗代码（`cpp/libs/services/battle/system/configured_battle_effects.cpp`、`turn_battle_engine.cpp`）核过实际行为。下表「依据」列抄的是表里的配置。原说明没写清、这次按代码补准的几处：
   - 10022 封物理连普通攻击一起禁（普攻校验看 `SealPhysical`）；10021 封法只禁法术攻击技能；10020 封印禁全部主动技能。
   - 10031 只有目标同时中毒和灼烧时才催动（施放前按两个标签过滤）。
   - 10033 净化优先解除控制（驱散排序把控制排在前面）。
   - 10038 冰冻期间不吃伤害，也不吃任何敌方效果（施加入口遇到冰冻目标的敌对效果直接返回）。
   - 10040、15003、11005、11006、11014 的护盾、法力盾只挡直接伤害，不挡中毒、灼烧。
   - 11009 劝退只对宝宝生效，成功后暂时离场，主人过几回合可召回。
   - 12008 只在自己施加的中毒跳伤时回血；12018 只在受到直接伤害后回蓝。
   - 12009、12019 是受到直接物理、法术攻击后有几率触发的反击，原说明缺了触发条件。
   - 12017 减的是连击和同一招第二段起的伤害，原说明「这些后续段」缺上下文。
   - 13006 由法术技能命中触发，打主目标，再随机补其他敌人。
   - 14003 开场护盾优先给主人。
   - 10041 对首领无效。

## 4. 中文对照

`Skill.description` 与 `TableText.zh_cn` 改后仍逐字相同。依据列里「敌5／宝宝2」指人物施放最多 5 个目标、宝宝施放最多 2 个；Buff 写法为「Buff ID 操作 参数」。

| 原型 | ID | 名称 | 旧说明 | 新说明 | 依据（表配置） |
|---|---:|---|---|---|---|
| A02 | 10002 | 横戈裂岳 | 常规物理群攻；承接普通物理输出及宝宝猛击原型；首测参数，待平衡。 | 对多名敌人造成物理伤害。 | 人物/宝宝主动；敌5／宝宝2；物理×1；100020 直接伤害 |
| A03 | 10003 | 戈鸣断势 | 物理群攻并降低目标物理攻击，用于压制物理输出和物理宝宝；首测参数，待平衡。 | 对多名敌人造成物理伤害，并降低其物理攻击。 | 人物主动；敌5；物理×0.7；100030 直接伤害；100031 属性修正 物攻-20% 5回合 |
| A06 | 10006 | 紫霄雷阵 | 常规法术群攻；承接普通法术输出及宝宝灵弹原型；首测参数，待平衡。 | 对多名敌人造成法术伤害。 | 人物/宝宝主动；敌5／宝宝2；法术×1；100060 直接伤害 |
| A08 | 10008 | 九霄归墟 | 高耗蓝、长冷却的法术群体爆发；首测参数，待平衡。 | 对多名敌人造成高额法术伤害。 | 人物主动；敌5；法术×1.6；100080 直接伤害 |
| A10 | 10010 | 青莲润生 | 普通即时治疗；承接 A09、B04；首测参数，待平衡。 | 为友方恢复气血。 | 人物/宝宝主动；友7／宝宝1；100100 治疗 |
| A12 | 10012 | 丹心返照 | 即时治疗，对残血目标额外提高治疗效果；首测参数，待平衡。 | 为多名友方恢复气血，气血较低的目标恢复更多。 | 人物主动；友7；低于35%气血加疗；100120 治疗 |
| A14 | 10014 | 灵鼎护元 | 提高物防、法防；承接 A13、B03；首测参数，待平衡。 | 提高友方的防御。 | 人物/宝宝主动；友7／宝宝1；100140 属性修正 防御+25% 5回合 |
| A15 | 10015 | 太虚澄心 | 消耗行动恢复自身法力；首测参数，待平衡。 | 恢复自身部分法力。 | 人物主动；自身；100150 回蓝 |
| A16 | 10016 | 青羽催行 | 提高速度；首测参数，待平衡。 | 提高友方的速度，从下一回合起影响出手顺序。 | 人物/宝宝主动；友7／宝宝1；100160 属性修正 速度+25% 3回合 |
| A18 | 10018 | 碎甲击 | 少量物理伤害并降低防御。；首测参数，待平衡。 | 对多名敌人造成物理伤害，并使其破甲、降低防御。 | 宝宝主动；敌2；物理×0.55；100180 直接伤害；100181 属性修正 防御-25% 3回合 |
| A19 | 10019 | 蚀骨毒 | 逐目标判定中毒，按回合持续伤害；首测参数，待平衡。 | 尝试使多名敌人中毒（逐个判定），中毒者每回合受到持续伤害。 | 人物/宝宝主动；敌5／宝宝2；100190 持续伤害 毒 命中75% 3回合 |
| A20 | 10020 | 封灵咒 | 逐目标判定，限制所有主动技能；仍可普攻、防御、道具为草案；首测参数，待平衡。 | 尝试封印多名敌人（逐个判定），被封印者无法施放主动技能。对人战命中率降低，最多选 1 名目标，每侧 3 人及以上时最多 2 名。 | 人物主动；敌5；100200 控制 封主动 命中65% 1回合 |
| A21 | 10021 | 闭灵锁魄 | 逐目标条目判定，封锁法术攻击；首测参数，待平衡。 | 尝试封锁多名敌人的法术攻击（逐个判定），被封锁者无法施放法术攻击技能。对人战命中率降低，最多选 1 名目标，每侧 3 人及以上时最多 2 名。 | 人物主动；敌5；100210 控制 封法 命中75% 2回合 |
| A22 | 10022 | 禁武缚刃 | 逐目标条目判定，封锁物理攻击；首测参数，待平衡。 | 尝试封锁多名敌人的物理攻击（逐个判定），被封锁者无法普通攻击或施放物理攻击技能。对人战命中率降低，最多选 1 名目标，每侧 3 人及以上时最多 2 名。 | 人物主动；敌5；100220 控制 封物 命中75% 2回合 |
| A23 | 10023 | 乱心惑神 | 中混乱者行动时，仅以物理或法术攻击自己随机一名存活队友，按所用攻击正常耗蓝；首测参数，待平衡。 | 尝试使多名敌人混乱（逐个判定），混乱者行动时会改为攻击自己的一名随机队友。对人战命中率降低，最多选 1 名目标，每侧 3 人及以上时最多 2 名。 | 人物主动；敌5；100230 控制 混乱 命中49% 1回合（2026-12-22 由 65% 调） |
| A24 | 10024 | 七魄入梦 | 昏睡，无法正常行动；受到伤害会醒；首测参数，待平衡。 | 尝试使多名敌人昏睡（逐个判定），昏睡者无法行动，受到伤害后醒来。对人战命中率降低，最多选 1 名目标，每侧 3 人及以上时最多 2 名。 | 人物主动；敌7；100240 控制 昏睡 命中65% 2回合 |
| A25 | 10025 | 战意昂扬 | 按每个目标的物理/法术输出倾向提高对应伤害；首测参数，待平衡。 | 提高友方造成的伤害：物理攻击较高者提高物理伤害，法术攻击较高者提高法术伤害。 | 人物/宝宝主动；友7／宝宝1；100250 属性修正 自适应伤害+20% 5回合 |
| A26 | 10026 | 生生不息 | 五次回合末持续恢复；持印目标倒地可复活；首测参数，待平衡。 | 为友方施加回生印，每回合末恢复其气血；持印者倒地后会在回合末复活。可对已倒地的友方施放。 | 人物/宝宝主动；友7／宝宝1；可选倒地；100260 回生印 5回合 |
| A27 | 10027 | 幻影迷踪 | 提高直接攻击闪避；首测参数，待平衡。 | 提高友方闪避直接攻击的几率。 | 人物/宝宝主动；友7／宝宝1；100270 属性修正 闪避+15% 3回合 |
| A29 | 10029 | 蔓毒术 | 延长已有毒的剩余结算次数，不凭空新上毒；首测参数，待平衡。 | 延长多名敌人身上中毒的持续时间，不会让未中毒的敌人中毒。 | 人物主动；敌5；100290 延长持续伤害 需Poison 数量1 |
| A30 | 10030 | 焚心炎 | 少量法术伤害并附加灼烧；首测参数，待平衡。 | 对多名敌人造成法术伤害，并有几率使其灼烧，每回合受到持续伤害。 | 人物主动；敌5；法术×0.5；100300 直接伤害；100301 持续伤害 灼烧 命中80% 3回合 |
| A31 | 10031 | 毒火交攻 | 法术群攻；同时有毒/灼烧时消费各部分剩余伤害，转为额外爆发；首测参数，待平衡。 | 对多名敌人造成法术伤害；目标同时中毒和灼烧时，两者会立即提前结算一部分伤害。 | 人物主动；敌5；法术×0.85；100310 直接伤害；100311 催动持续伤害 需Poison+Burn 数量1 |
| A33 | 10033 | 清心荡秽 | 清除可净化有害状态；承接 A11；首测参数，待平衡。 | 为友方移除减益状态，优先解除控制效果。 | 人物/宝宝主动；友7／宝宝1；100330 净化 数量1 |
| A34 | 10034 | 驱灵散势 | 清除可驱散有益状态；承接 B10；首测参数，待平衡。 | 驱散敌人身上的增益状态。 | 人物/宝宝主动；敌7／宝宝1；100340 驱散 数量1 |
| A35 | 10035 | 断脉咒 | 降低受到的治疗，压制持续恢复，本身不禁止复活；首测参数，待平衡。 | 尝试降低多名敌人受到的治疗效果（含持续恢复），不会阻止复活。 | 人物主动；敌5；100350 属性修正 受疗-35% 命中80% 5回合 |
| A36 | 10036 | 同袍共济 | 施法者为受保护友方分担部分单体直接伤害；首测参数，待平衡。 | 为多名友方提供援护：他们受到单体攻击时，由施法者分担一部分伤害。 | 人物主动；友7；100360 援护 3回合 |
| A38 | 10038 | 冰封玄狱 | 冰冻期间不能行动、不能受到伤害、不能新增其他障碍；首测参数，待平衡。 | 尝试冰冻多名敌人（逐个判定），冰冻者无法行动，但也不会受到伤害或其他敌对效果。对人战命中率降低，最多选 1 名目标，每侧 3 人及以上时最多 2 名。 | 人物主动；敌7；100380 控制 冰冻 命中55% 1回合 |
| A39 | 10039 | 天崩裂岳 | 高耗蓝、长冷却的物理群体爆发；承接 A04 普通物理爆发；首测参数，待平衡。 | 对多名敌人造成高额物理伤害。 | 人物主动；敌5；物理×1.6；100390 直接伤害 |
| A40 | 10040 | 太清灵盾 | 独立主动施放，为各目标创建独立的伤害吸收容量；不恢复气血、不由过量治疗触发；首测参数，待平衡。 | 为多名友方施加护盾，吸收其受到的直接伤害。 | 人物主动；友7；100400 容量盾 2回合 |
| A41 | 10041 | 玄镜映法 | 本回合复制指定敌方单位的可复制主动技能，以施法者自身属性与本技重数零耗蓝释放（伤害与数值按85%折算）；若目标本回合未施放可复制技能，则从其已学可复制主动技能中随机释放一招；首测参数，待平衡。 | 复制单个敌人本回合施放的可复制主动技能，以自身属性、不耗法力施放，效果有所折减；若其本回合未施放可复制技能，则随机施放其已学的一招可复制主动技能。对首领无效。 | 人物主动；敌1；100410 复制敌方技能 |
| B05 | 11005 | 如意灵环 | 给目标施加抵挡直接法术伤害的护罩。；首测参数，待平衡。 | 为单个友方施加护罩，吸收直接法术伤害。 | 宝宝主动；友1；110050 容量盾 限法术 限2次 3回合 |
| B06 | 11006 | 神龙护体 | 给目标施加抵挡直接物理伤害的护罩。；首测参数，待平衡。 | 为单个友方施加护罩，吸收直接物理伤害。 | 宝宝主动；友1；110060 容量盾 限物理 限2次 3回合 |
| B07 | 11007 | 乾坤反震 | 使其受物理攻击时对攻击者造成物理反伤。；首测参数，待平衡。 | 为单个友方施加反震：其受到物理攻击时，对攻击者造成物理反伤。 | 宝宝主动；友1；110070 反射 受击后 限物理 3回合 |
| B08 | 11008 | 五色返照 | 使其受法术攻击时对攻击者造成法术反伤。；首测参数，待平衡。 | 为单个友方施加返照：其受到法术攻击时，对攻击者造成法术反伤。 | 宝宝主动；友1；110080 反射 受击后 限法术 3回合 |
| B09 | 11009 | 游说退敌 | 按劝退命中与目标抗劝退条目直接判定，成功则使目标离阵。；首测参数，待平衡。 | 尝试劝退单个敌方宝宝，成功则使其暂时离场；目标的抗劝退越高，越难成功。 | 宝宝主动；敌1；110090 劝退 劝退 命中50% 2回合 |
| B11 | 11011 | 连战之印 | 挂上印记，强化受益者下一次普攻，使其附带一次弱追加攻击。；首测参数，待平衡。 | 为单个友方施加连战之印，其下一次普通攻击命中后追加一段较弱的物理追击。 | 宝宝主动；友1；110110 追击 普攻后 限物理 目标1／宝宝1 限1次 2回合 |
| B12 | 11012 | 摄魂汲血 | 攻击目标，并根据实际造成的伤害给施法宝宝自身恢复气血。；首测参数，待平衡。 | 对多名敌人造成法术伤害，并按实际造成的伤害为自身恢复气血。 | 宝宝主动；敌2；法术×0.8；110120 直接伤害 |
| B13 | 11013 | 舍命破灵 | 将宝宝自身气血降至 1，大量削减目标法力。自身气血已是 1 时无法施放。；首测参数，待平衡。 | 将自身气血降至 1 点，大幅削减单个敌人的法力，付出的气血越多削减越多。自身气血仅剩 1 点时无法施放。 | 宝宝主动；敌1；气血降至1；110130 抽蓝 |
| B14 | 11014 | 法力护盾 | 给目标施加法力盾。受护目标用自己的法力承受部分伤害。；首测参数，待平衡。 | 为单个友方施加法力盾，其受到直接伤害时，改由其法力承担一部分。 | 宝宝主动；友1；110140 法力盾 3回合 |
| B15 | 11015 | 移灵养元 | 消耗自身法力，暂时提高自身气血上限，并补回相应气血。到期恢复原气血上限，当前气血按恢复后的上限封顶。；首测参数，待平衡。 | 消耗法力，暂时提高自身气血上限并补回等量气血；效果结束后气血上限复原。 | 宝宝主动；自身；110150 临时气血上限 3回合 |
| B16 | 11016 | 舍身救主 | 宝宝牺牲自身，使自身倒地，为目标大量治疗并清除可净化有害状态。；首测参数，待平衡。 | 牺牲自身（施放后自身倒地），为单个友方大量恢复气血并移除其减益状态。 | 宝宝主动；友1；牺牲至0；每场限1次；110160 治疗；110161 净化 数量3 |
| P01 | 12001 | 砺刃藏锋 | 常驻提升物理攻击属性。；首测参数，待平衡。 | 常驻提高自身物理攻击。 | 人物被动；自身；静态 physicalAttack+12% |
| P02 | 12002 | 灵台凝元 | 常驻提升法术攻击属性。；首测参数，待平衡。 | 常驻提高自身法术攻击。 | 人物被动；自身；静态 magicAttack+12% |
| P03 | 12003 | 铁骨铸魂 | 常驻提升防御。；首测参数，待平衡。 | 常驻提高自身防御。 | 人物被动；自身；静态 defense+12% |
| P04 | 12004 | 百战归元 | 提高自身气血上限。；首测参数，待平衡。 | 常驻提高自身气血上限。 | 人物/宝宝被动；自身；静态 maxHp+15% |
| P05 | 12005 | 悬壶济世 | 提高自己施放的治疗效果。；首测参数，待平衡。 | 常驻提高自身施放的治疗效果。 | 人物被动；自身；120050 属性修正 治疗量+15% |
| P06 | 12006 | 流云轻身 | 提高自身速度。；首测参数，待平衡。 | 常驻提高自身速度。 | 人物/宝宝被动；自身；静态 speed+10% |
| P07 | 12007 | 凝神节用 | 降低技能法力消耗。；首测参数，待平衡。 | 常驻降低自身技能的法力消耗。 | 人物被动；自身；120070 属性修正 耗蓝-15% |
| P08 | 12008 | 借毒养元 | 恢复自己的气血。；首测参数，待平衡。 | 自己施加的中毒造成伤害后，为自身恢复气血。 | 人物被动；自身；120080 条件回血 持续伤害后 需Poison 每回合1次 |
| P09 | 12009 | 反戈一击 | 使用自己的物理属性，零耗蓝释放来袭的同一个技能。；首测参数，待平衡。 | 受到直接物理攻击后有几率反击：以自身属性、不耗法力，对攻击者施放同一招。 | 人物被动；自身；120090 镜像反击 受击后 触发10%（2026-12-22 由 20% 调） 限物理 每回合1次 |
| P14 | 12014 | 灵障 | 降低自己承受的法术伤害。；首测参数，待平衡。 | 常驻降低自身受到的直接法术伤害。 | 宝宝被动；自身；120140 属性修正 受法伤+15% |
| P15 | 12015 | 忠心护主 | 提升自身抗劝退，参与 B09 游说退敌的条目判定。；首测参数，待平衡。 | 常驻提高自身抗劝退，更难被劝退离场。 | 宝宝被动；自身；120150 属性修正 抗劝退+25% |
| P16 | 12016 | 凝心守神 | 提升抗混乱、抗昏睡条目。；首测参数，待平衡。 | 常驻提高自身对混乱和昏睡的抵抗。 | 宝宝被动；自身；120160 属性修正 抗混乱/昏睡+20% |
| P17 | 12017 | 卸力护身 | 降低该次攻击中这些后续段的伤害。；首测参数，待平衡。 | 常驻降低自身受到的连击伤害，以及同一招式中后续段的伤害。 | 宝宝被动；自身；120170 属性修正 后续段受伤+30% |
| P18 | 12018 | 灵息回转 | 给自身恢复法力。；首测参数，待平衡。 | 受到直接伤害后，为自身恢复法力。 | 宝宝被动；自身；120180 条件回蓝 受击后 每回合1次 |
| P19 | 12019 | 法术反击 | 使用自己的法术属性，零耗蓝释放来袭的同一个技能。；首测参数，待平衡。 | 受到直接法术攻击后有几率反击：以自身属性、不耗法力，对攻击者施放同一招。 | 人物被动；自身；120190 镜像反击 受击后 触发10%（2026-12-22 由 20% 调） 限法术 每回合1次 |
| T01 | 13001 | 乘胜追击 | 宝宝物理追击最多作用2个敌方。；首测参数，待平衡。 | 普通攻击命中后有几率追击，对该敌人及其他敌人追加物理伤害。 | 宝宝追击；自身；130010 追击 普攻后 触发35% 限物理 目标1／宝宝2 每回合1次 |
| T05 | 13005 | 裂甲追击 | 给原命中的1名敌方施加破防，不含额外伤害。；首测参数，待平衡。 | 普通攻击命中后，使该敌人破甲、降低防御，不追加伤害。 | 宝宝追击；自身；130050 触发子Buff 普攻后 每回合1次 →130051 属性修正 防御-20% 3回合 |
| T06 | 13006 | 灵术回响 | 追加法术伤害，宝宝攻击上限为最多2个敌方。；首测参数，待平衡。 | 法术技能命中后有几率追击，对主目标及其他敌人追加法术伤害。 | 宝宝追击；自身；130060 追击 技能后 触发35% 限法术 目标2／宝宝2 每回合1次 |
| O01 | 14001 | 后发制人 | 第 3 轮起逐轮提高受益者的直接伤害，最多叠 3 层。来源阵亡暂停，复活恢复已有层。；首测参数，待平衡。 | 开场作用于多名友方：战斗进行数回合后，每回合开始提高其造成的直接伤害，逐层叠加至上限；施法者倒地时暂停，复活后恢复。 | 人物开场；友7；140010 成长光环 直接伤害+5% 回合开始 第3回合起 上限3层 |
| O02 | 14002 | 固阵待敌 | 开场前两轮减免直接伤害。来源阵亡时暂停，复活后恢复剩余时长。；首测参数，待平衡。 | 开场后的前几回合，降低多名友方受到的直接伤害；施法者倒地时暂停，复活后继续。 | 人物开场；友7；140020 属性修正 受直接伤害-6% 2回合（2026-12-22 由 -20% 调） |
| O03 | 14003 | 守主灵契 | 前两轮给选定友方提供有容量的护盾。；首测参数，待平衡。 | 开场时为主人施加护盾，在开场后的前几回合吸收其受到的直接伤害。 | 宝宝开场；友1；140030 容量盾 2回合 |
| SS101 | 15001 | 破阵裂锋 | 【破阵之季免费】物理攻击敌方最多3个目标并附加2回合破甲（防御-15%）；首测参数，待平衡。 | 【破阵之季免费】对多名敌人造成物理伤害，并使其破甲、降低防御。 | 人物主动；敌3；物理×1.30（2026-12-19 由 0.85 调）；150010 直接伤害；150011 属性修正 防御-15% 2回合 |
| SS102 | 15002 | 破阵灵雷 | 【破阵之季免费】法术攻击敌方最多3个目标并附加2回合破阵减防（防御-15%）；首测参数，待平衡。 | 【破阵之季免费】对多名敌人造成法术伤害，并使其破甲、降低防御。 | 人物主动；敌3；法术×1.30（2026-12-19 由 0.85 调）；150020 直接伤害；150021 属性修正 防御-15% 2回合 |
| SS103 | 15003 | 固阵灵障 | 【破阵之季免费】为友方最多3个目标施加2回合护盾，短冷却保人应对重劈与集火；首测参数，待平衡。 | 【破阵之季免费】为多名友方施加护盾，吸收其受到的直接伤害。 | 人物主动；友3；150030 容量盾 2回合 |
| SS104 | 15004 | 破阵蓄势 | 【破阵之季免费】为友方最多3个目标提升2回合双攻势能（+15%），短节奏爆发辅助；首测参数，待平衡。 | 【破阵之季免费】提高多名友方造成的伤害：物理攻击较高者提高物理伤害，法术攻击较高者提高法术伤害。 | 人物主动；友3；150040 属性修正 自适应伤害+15% 2回合 |

## 5. 英文对照（`TableText.en`）

| ID | 名称 | 旧英文 | 新英文 |
|---:|---|---|---|
| 10002 | 横戈裂岳 | Standard physical AoE; inherits basic physical DPS and Pet Bash archetype (CBT params, TBD). | Deals physical DMG to multiple enemies. |
| 10003 | 戈鸣断势 | Physical AoE that reduces target P.ATK to suppress physical DPS and P.ATK Pets (CBT params, TBD). | Deals physical DMG to multiple enemies and reduces their P.ATK. |
| 10006 | 紫霄雷阵 | Standard magic AoE; inherits basic magic DPS and Pet Spirit Bolt archetype (CBT params, TBD). | Deals magic DMG to multiple enemies. |
| 10008 | 九霄归墟 | High-MP, long-cooldown magic AoE burst (CBT params, TBD). | Deals heavy magic DMG to multiple enemies. |
| 10010 | 青莲润生 | Basic instant heal; inherits A09 and B04 (CBT params, TBD). | Restores ally HP. |
| 10012 | 丹心返照 | Instant heal with bonus healing on low-HP targets (CBT params, TBD). | Restores HP to multiple allies, healing low-HP allies more. |
| 10014 | 灵鼎护元 | Increases P.DEF and M.DEF; inherits A13 and B03 (CBT params, TBD). | Increases ally DEF. |
| 10015 | 太虚澄心 | Consumes an action to restore self MP (CBT params, TBD). | Restores part of self MP. |
| 10016 | 青羽催行 | Increases SPD (CBT params, TBD). | Increases ally SPD, affecting turn order from the next turn. |
| 10018 | 碎甲击 | Deals minor physical DMG and reduces DEF (CBT params, TBD). | Deals physical DMG to multiple enemies and inflicts Armor Break, reducing their DEF. |
| 10019 | 蚀骨毒 | Checks Poison per target, dealing DoT each turn (CBT params, TBD). | Attempts to Poison multiple enemies (rolled per target); poisoned enemies take damage every turn. |
| 10020 | 封灵咒 | Checks per target to restrict all active skills; Basic Attack, Defend, and Items remain usable in draft (CBT params, TBD). | Attempts to seal multiple enemies (rolled per target); sealed enemies cannot use active skills. In PvP the hit chance is lower and it affects at most 1 target, or 2 when each side has 3 or more players. |
| 10021 | 闭灵锁魄 | Checks per target entry to seal magic attacks (CBT params, TBD). | Attempts to seal the magic attacks of multiple enemies (rolled per target); sealed enemies cannot use magic attack skills. In PvP the hit chance is lower and it affects at most 1 target, or 2 when each side has 3 or more players. |
| 10022 | 禁武缚刃 | Checks per target entry to seal physical attacks (CBT params, TBD). | Attempts to seal the physical attacks of multiple enemies (rolled per target); sealed enemies cannot use Basic Attacks or physical attack skills. In PvP the hit chance is lower and it affects at most 1 target, or 2 when each side has 3 or more players. |
| 10023 | 乱心惑神 | Confused targets attack 1 random living ally with a physical or magic attack when acting, paying normal MP cost (CBT params, TBD). | Attempts to Confuse multiple enemies (rolled per target); confused enemies attack a random teammate of their own when acting. In PvP the hit chance is lower and it affects at most 1 target, or 2 when each side has 3 or more players. |
| 10024 | 七魄入梦 | Puts target to Sleep, preventing normal actions until damaged (CBT values, pending balance). | Attempts to put multiple enemies to Sleep (rolled per target); sleeping enemies cannot act and wake up when they take damage. In PvP the hit chance is lower and it affects at most 1 target, or 2 when each side has 3 or more players. |
| 10025 | 战意昂扬 | Boosts physical or magic damage dealt based on each target's offensive leaning (CBT values, pending balance). | Increases ally DMG: physical DMG if their P.ATK is higher, magic DMG if their M.ATK is higher. |
| 10026 | 生生不息 | Heals at end of turn 5 times; revives the marked target if downed (CBT values, pending balance). | Grants allies a Revival Mark that restores HP at the end of each turn; a marked ally who falls is revived at the end of the turn. Can target downed allies. |
| 10027 | 幻影迷踪 | Increases EVA against direct attacks (CBT values, pending balance). | Increases allies' chance to dodge direct attacks. |
| 10029 | 蔓毒术 | Extends remaining ticks of existing Poison without applying new stacks (CBT values, pending balance). | Extends the duration of Poison on multiple enemies; does not Poison enemies that aren't already poisoned. |
| 10030 | 焚心炎 | Deals minor magic damage and inflicts Burn (CBT values, pending balance). | Deals magic DMG to multiple enemies with a chance to inflict Burn, which deals damage every turn. |
| 10031 | 毒火交攻 | AoE magic attack; consumes remaining Poison/Burn damage on targets to deal bonus burst (CBT values, pending balance). | Deals magic DMG to multiple enemies; on targets with both Poison and Burn, both immediately deal part of their remaining damage. |
| 10033 | 清心荡秽 | Cleanses purifiable debuffs; chains from A11 (CBT values, pending balance). | Removes debuffs from allies, prioritizing control effects. |
| 10034 | 驱灵散势 | Dispels removable buffs; chains from B10 (CBT values, pending balance). | Dispels buffs from enemies. |
| 10035 | 断脉咒 | Reduces healing received and suppresses regen, without blocking revival (CBT values, pending balance). | Attempts to reduce healing received by multiple enemies (including healing over time); does not prevent revival. |
| 10036 | 同袍共济 | Caster absorbs part of single-target direct damage for the protected ally (CBT values, pending balance). | Guards multiple allies: when they take single-target attacks, the caster takes part of the damage. |
| 10038 | 冰封玄狱 | Frozen targets cannot act, take damage, or receive other control effects (CBT values, pending balance). | Attempts to Freeze multiple enemies (rolled per target); frozen enemies cannot act, but are also immune to damage and other hostile effects. In PvP the hit chance is lower and it affects at most 1 target, or 2 when each side has 3 or more players. |
| 10039 | 天崩裂岳 | High-MP, long-CD AoE physical burst; follows up A04 basic physical burst (CBT values, pending balance). | Deals heavy physical DMG to multiple enemies. |
| 10040 | 太清灵盾 | Active cast creating an independent damage-absorbing shield per target; does not heal or trigger from overhealing (CBT values, pending balance). | Grants shields to multiple allies that absorb direct DMG taken. |
| 10041 | 玄镜映法 | Copies a target enemy's copyable active skill this turn and casts it at 0 MP using caster's stats and skill rank (85% power); if none was cast this turn, casts one at random from their learned copyable skills (CBT values, pending balance). | Copies the copyable active skill an enemy used this turn and casts it with self stats at no MP cost, at reduced power; if they used none this turn, casts a random copyable active skill they know. No effect on bosses. |
| 11005 | 如意灵环 | Grants target a barrier that blocks direct magic damage (CBT values, pending balance). | Grants an ally a barrier that absorbs direct magic DMG. |
| 11006 | 神龙护体 | Grants target a barrier that blocks direct physical damage (CBT values, pending balance). | Grants an ally a barrier that absorbs direct physical DMG. |
| 11007 | 乾坤反震 | Reflects physical damage back to attackers when hit by physical attacks (CBT values, pending balance). | Grants an ally Recoil: when hit by physical attacks, they deal physical DMG back to the attacker. |
| 11008 | 五色返照 | Reflects magic damage back to attackers when hit by magic attacks (CBT values, pending balance). | Grants an ally Reflection: when hit by magic attacks, they deal magic DMG back to the attacker. |
| 11009 | 游说退敌 | Checked against Dismiss Hit and target's Dismiss Resist; forces target out of battle on success (CBT values, pending balance). | Attempts to dismiss an enemy pet, removing it from battle for a while on success; higher Dismiss Resist makes success less likely. |
| 11011 | 连战之印 | Marks target to empower their next Basic Attack with a weak follow-up strike (CBT values, pending balance). | Marks an ally so their next Basic Attack is followed by a weaker physical follow-up strike. |
| 11012 | 摄魂汲血 | Attacks target and restores the casting Pet's HP based on actual damage dealt (CBT values, pending balance). | Deals magic DMG to multiple enemies and restores self HP based on the DMG dealt. |
| 11013 | 舍命破灵 | Drops Pet's HP to 1 to heavily drain target's MP. Unusable at 1 HP (CBT values, pending balance). | Drops self HP to 1 to drain an enemy's MP; the more HP paid, the more MP drained. Cannot be used at 1 HP. |
| 11014 | 法力护盾 | Grants target a Mana Shield that absorbs part of incoming damage using their MP (CBT values, pending balance). | Grants an ally a Mana Shield; part of the direct DMG they take is absorbed by their MP instead. |
| 11015 | 移灵养元 | Consumes own MP to temporarily raise Max HP and restore the added amount; reverts Max HP on expiry, capping current HP at the original max (CBT values, pending balance). | Spends MP to temporarily raise self Max HP and restore the same amount of HP; Max HP returns to normal when the effect ends. |
| 11016 | 舍身救主 | Pet sacrifices itself (downed) to heavily heal target and cleanse purifiable debuffs (CBT values, pending balance). | Sacrifices itself (falls after casting) to heavily heal an ally and remove their debuffs. |
| 12001 | 砺刃藏锋 | Permanently increases P.ATK (CBT values, pending balance). | Passively increases self P.ATK. |
| 12002 | 灵台凝元 | Permanently increases M.ATK (CBT values, pending balance). | Passively increases self M.ATK. |
| 12003 | 铁骨铸魂 | Permanently increases DEF (CBT values, pending balance). | Passively increases self DEF. |
| 12004 | 百战归元 | Increases Max HP (CBT values, pending balance). | Passively increases self Max HP. |
| 12005 | 悬壶济世 | Increases healing power of own heals (CBT values, pending balance). | Passively increases outgoing healing. |
| 12006 | 流云轻身 | Increases SPD (CBT values, pending balance). | Passively increases self SPD. |
| 12007 | 凝神节用 | Reduces skill MP cost (CBT values, pending balance). | Passively reduces skill MP cost. |
| 12008 | 借毒养元 | Restores own HP (CBT values, pending balance). | Restores self HP when Poison you applied deals damage. |
| 12009 | 反戈一击 | Counters using own physical stats to cast the incoming skill at 0 MP (CBT values, pending balance). | When hit by a direct physical attack, has a chance to counter with the same move against the attacker, using self stats at no MP cost. |
| 12014 | 灵障 | Reduces magic damage taken (CBT values, pending balance). | Passively reduces direct magic DMG taken. |
| 12015 | 忠心护主 | Increases Dismiss Resist against B09 Persuasive Dismissal checks (CBT values, pending balance). | Passively increases self Dismiss Resist, making it harder to be dismissed from battle. |
| 12016 | 凝心守神 | Increases Confusion and Sleep Resist (CBT values, pending balance). | Passively increases self resistance to Confusion and Sleep. |
| 12017 | 卸力护身 | Reduces damage from subsequent hits of the same attack (CBT values, pending balance). | Passively reduces DMG taken from combo hits and from later hits of the same attack. |
| 12018 | 灵息回转 | Restores own MP (CBT values, pending balance). | Restores self MP after taking direct DMG. |
| 12019 | 法术反击 | Counters using own magic stats to cast the incoming skill at 0 MP (CBT values, pending balance). | When hit by a direct magic attack, has a chance to counter with the same move against the attacker, using self stats at no MP cost. |
| 13001 | 乘胜追击 | Pet's physical follow-up strikes up to 2 enemies (CBT values, pending balance). | Has a chance to follow up after a Basic Attack hits, dealing physical DMG to that enemy and other enemies. |
| 13005 | 裂甲追击 | Inflicts DEF Break on 1 originally hit enemy with no bonus damage (CBT values, pending balance). | After a Basic Attack hits, inflicts Armor Break on that enemy, reducing their DEF; deals no extra DMG. |
| 13006 | 灵术回响 | Deals follow-up magic damage; Pet attacks hit up to 2 enemies max (CBT values, pending balance). | Has a chance to follow up after a magic skill hits, dealing magic DMG to the primary target and other enemies. |
| 14001 | 后发制人 | From Turn 3 onward, increases beneficiary's direct damage each turn (max 3 stacks). Pauses if source is downed; restores stacks on revival (CBT values, pending balance). | At battle start, empowers multiple allies: after the first few turns, their direct DMG increases at the start of each turn, stacking up to a cap. Pauses while the caster is downed and resumes on revival. |
| 14002 | 固阵待敌 | Reduces direct damage taken during the first 2 turns. Pauses if source is downed; resumes remaining duration on revival (CBT values, pending balance). | Reduces direct DMG taken by multiple allies during the first few turns of battle. Pauses while the caster is downed and resumes on revival. |
| 14003 | 守主灵契 | Grants selected ally a capacity-based shield for the first 2 turns (CBT values, pending balance). | At battle start, grants its owner a shield that absorbs direct DMG during the first few turns. |
| 15001 | 破阵裂锋 | [Breaker Season Free] Physically strikes up to 3 enemies and inflicts Armor Break (-15% DEF) for 2 turns (CBT values, pending balance). | [Breaker Season Free] Deals physical DMG to multiple enemies and inflicts Armor Break, reducing their DEF. |
| 15002 | 破阵灵雷 | [Breaker Season Free] Magic attacks up to 3 enemies and inflicts -15% DEF for 2 turns (CBT values, pending balance). | [Breaker Season Free] Deals magic DMG to multiple enemies and inflicts Armor Break, reducing their DEF. |
| 15003 | 固阵灵障 | [Breaker Season Free] Shields up to 3 allies for 2 turns; short-CD protection against heavy cleaves and focus fire (CBT values, pending balance). | [Breaker Season Free] Grants shields to multiple allies that absorb direct DMG taken. |
| 15004 | 破阵蓄势 | [Breaker Season Free] Boosts P.ATK & M.ATK power by +15% for up to 3 allies for 2 turns; fast-tempo burst support (CBT values, pending balance). | [Breaker Season Free] Increases DMG of multiple allies: physical DMG if their P.ATK is higher, magic DMG if their M.ATK is higher. |

## 6. 已知遗留

- （2026-12-10 同日已处理）`skill_catalog.py` 是 62 项正式技能的初始化目录与校验脚本。它按「效果 + 「；首测参数，待平衡。」」拼说明，`check` 会把本次改写判成不一致。它读的 `docs/design/skill-planning/` 在 2026-11-25 拆目录后已不存在，本来就跑不起来；把路径改对再跑，也会先卡在别的漂移上（10040 已改名「太清灵盾」，目录里还是「独立护盾（名称待定）」）。现已连同另两个配套脚本退役，挪入 `tools/archived/`，不按现表重做。理由和校验的去向见 [first-test-parameters.md](first-test-parameters.md) 第 5 节。

## 7. 待 Gemini 执行

本窗口已执行补丁（两张表共 198 格），重跑脚本两张表都输出 `already up to date`，文件未被改写。导表、测试交 Gemini：

1. 复核补丁状态：`python tools/scripts/skill_player_description_xlsx_patch.py --dry-run`，应输出两张表各 `0 cells would change`。
2. 导表：`dev.bat export`（只改配表文字，不涉及 proto）。
3. 核对产物：`git grep -n "首测参数，待平衡" -- . ":!docs" ":!tools/archived" ":!tools/scripts/skill_player_description_xlsx_patch.py"` 应无命中（补丁脚本里存着旧文案用来比对，退役脚本已归档，都排除）；再抽查 `TableText` 英文产物里不再有 `CBT params` / `CBT values`。
4. 导表器单测：`cd tools/data_table_exporter; py -m pytest -q`。
5. 客户端抽看：技能书、战斗里宝宝的被动行与追击行，中英文各看几条（如 13005、13006、12009、14003），确认显示的是新说明。

另一版状态：Java 版与客户端只读导出的配表与多语言包，没有代码改动；导表部署后即一致。

## 8. 第二批（2026-12-11）：其余 30 条说明与 3 条界面文字

第一批只改了以「首测参数，待平衡」结尾的 66 条。逐条复核其余说明后，又有三类要改：

- **21 条技能说明**带设计口吻，或与配置不符：如 10101、10102「削弱目标下一次攻击」其实要逐个判定、可能被抵抗，改成「尝试使其……」；追击战法写「按条目判定」，玩家看不懂。
- **9 条技能卷宗说明**（`SkillScrollCraft`）用的是立项口吻：「率土」「不稀释」「上位替代」「白嫖」等，改成卷宗里能合出什么。
- **3 条界面文字**（`UiText_Game`）露出内部技能代码（A34、A35、E01/E02），改成技能名或玩法名。

同一个补丁脚本，按 id 只改这些格子；两张业务表的 `description` 与 `TableText.xlsx` 的中英文同步改，界面文字只有 `UiText_Game.xlsx` 一处。2026-12-18 复核：`python tools/scripts/skill_player_description_xlsx_patch.py --dry-run` 四张表都是 `0 cells would change`，已在表里。中文对照如下（英文同步改写，见脚本）：

| 表 | id | 改前（中文） | 改后（中文） |
|---|---:|---|---|
| Skill | 10101 | 手选主目标，其余按敌方物攻最高补选（至多3名），削弱目标下一次物理攻击伤害25%，持续2回合、触发消耗。 | 手选主目标，其余按敌方物攻最高补选（至多3名），尝试使其下一次物理攻击伤害降低25%，持续2回合，触发后消耗。 |
| Skill | 10102 | 手选主目标，其余按敌方法攻最高补选（至多3名），削弱目标下一次法术攻击伤害25%，持续2回合、触发消耗。 | 手选主目标，其余按敌方法攻最高补选（至多3名），尝试使其下一次法术攻击伤害降低25%，持续2回合，触发后消耗。 |
| Skill | 13101 | 追击战法：普通攻击命中后45%概率触发（每回合至多1次），按条目判定尝试封锁目标法术攻击1回合。 | 追击战法：普通攻击命中后45%概率触发（每回合至多1次），尝试封锁目标法术攻击1回合。 |
| Skill | 13102 | 追击战法：法术主动命中后45%概率触发（每回合至多1次），按条目判定尝试封锁主目标物理攻击1回合。 | 追击战法：主动法术命中后45%概率触发（每回合至多1次），尝试封锁主目标物理攻击1回合。 |
| Skill | 15103 | 【玄脉之季免费】为友方最多2个目标施加2回合高额护盾，稳守双核。 | 【玄脉之季免费】为友方最多2个目标施加2回合高额护盾。 |
| Skill | 15402 | 【玄水之季免费】法术攻击敌方最多3个目标并降低其2回合攻击力12%。 | 【玄水之季免费】法术攻击敌方最多3个目标并降低其2回合物理攻击12%。 |
| Skill | 15603 | 【庚金之季免费】为单个友方目标施加2回合超厚护盾，保核抗集火。 | 【庚金之季免费】为单个友方目标施加2回合超厚护盾。 |
| Skill | 15604 | 【庚金之季免费】为友方最多2个目标提升2回合双攻自适应伤害20%。 | 【庚金之季免费】为友方最多2个目标提高2回合伤害20%：物理攻击较高者提高物理伤害，法术攻击较高者提高法术伤害。 |
| Skill | 15804 | 【天雷之季免费】为友方最多2个目标提升2回合双攻势能15%并回复12%法力。 | 【天雷之季免费】为友方最多2个目标回复12%法力，并提高其2回合伤害15%：物理攻击较高者提高物理伤害，法术攻击较高者提高法术伤害。 |
| Skill | 15904 | 【混元之季免费】治疗友方最多3个目标并提升其2回合双攻势能10%。 | 【混元之季免费】治疗友方最多3个目标，并提高其2回合伤害10%：物理攻击较高者提高物理伤害，法术攻击较高者提高法术伤害。 |
| Skill | 16001 | 单体物理斩击并驱散目标 1 项增益状态，克制厚盾与护阵体系。 | 对单个敌人造成物理伤害，并驱散其 1 项增益状态。 |
| Skill | 16002 | 法术攻击至多 2 名敌方并降低目标 15% 速度（持续 3 回合），扰乱敌方先手节奏。 | 对至多 2 名敌人造成法术伤害，并使其速度降低 15%，持续 3 回合。 |
| Skill | 16003 | 为至多 2 名友方回复适量气血并恢复 15% 法力，支撑拉锯战续航。 | 为至多 2 名友方回复气血，并恢复其 15% 法力。 |
| Skill | 16004 | 为至多 3 名友方驱散 1 项减益状态（人物与灵宠均可研习），反制毒火与控制队。 | 为至多 3 名友方各驱散 1 项减益状态（灵宠施放时至多 2 名）。人物与灵宠均可研习。 |
| Skill | 16005 | 为至多 3 名友方施加持续 2 回合的联防护盾，化解敌方多目标爆发。 | 为至多 3 名友方施加护盾，吸收其受到的直接伤害，持续 2 回合。 |
| Skill | 16006 | 法术打击单体目标，并立即结算其身上 1 项中毒或灼烧的剩余持续伤害，协同毒火流派。 | 对单个敌人造成法术伤害；若其带有中毒或灼烧，立即各催动 1 跳伤害。 |
| Skill | 16007 | 为至多 2 名友方施加 2 回合 20% 物理反震，专门反制高频率物理连击流派。 | 为至多 2 名友方施加反震，持续 2 回合：其受到直接物理攻击时，将所受伤害的 20% 反弹给攻击者。 |
| Skill | 16008 | 追击战法（人物/灵宠共用）：普通攻击命中后每回合至多 1 次使目标防御降低 12%（持续 2 回合），为队友集火铺路。 | 追击战法（人物/灵宠共用）：普通攻击命中后使目标防御降低 12%，持续 2 回合（每回合至多触发 1 次）。 |
| Skill | 16009 | 被动战法：每回合首次承受直接伤害时回复 4% 法力，有效反制吸蓝耗竭打法。 | 被动战法：每回合首次承受直接伤害时回复 4% 法力。 |
| Skill | 16010 | 灵宠专属被动：承受敌方物理直接伤害时有 22% 概率反击（每回合限 1 次），丰富防御反击型灵宠构筑。 | 灵宠专属被动：受到直接物理攻击后有 22% 概率反击，以自身属性、不耗法力，对攻击者施放同一招，威力为 90%（每回合至多 1 次）。 |
| Skill | 16011 | 开场绝学（稀世）：开场为友方至多 5 名目标展开持续 3 回合的星阵护盾并降低 8% 所受伤害，稳固全队前期阵脚。 | 开场绝学（稀世）：开场时为至多 5 名友方施加护盾，并使其受到的直接伤害降低 3%，持续 3 回合。（2026-12-22 由 8% 调） |
| SkillScrollCraft | 1 | 首发 56 项永久常规自由技能卷宗，池子永久冻结不稀释，支持随机可交易拓印与定向保底。 | 收录攻击、控制、治疗、辅助各类常规技能。可随机拓印一项，也可多花残页定向拓印指定技能。 |
| SkillScrollCraft | 2 | 首发 6 项永久稀世绝学（占比 <= 10%），消耗玩法绝学残卷与绑定天工秘墨 100% 定向合成。 | 收录首发的各项稀世绝学。消耗绝学残卷与天工秘墨，必定合成所选绝学。 |
| SkillScrollCraft | 3 | 率土式 5 层封顶回合叠加常青被动卷宗（愈战愈勇 / 深谋远虑 / 步步为营），永久保值不淘汰老被动。 | 收录愈战愈勇、深谋远虑、步步为营三项成长被动：每回合开始提升自身，逐层叠加至战斗结束。可随机拓印，也可定向拓印。 |
| SkillScrollCraft | 4 | 策略定向 16 项永久常规技能卷宗（S01–S14 与宝宝 SP01–SP02），不稀释旧池，支持随机拓印与定向保底。 | 收录策略战法：指定主目标后，其余目标按攻击、防御、气血或速度自动选取。可随机拓印，也可定向拓印。 |
| SkillScrollCraft | 5 | 率土式构筑 6 项常规战法卷宗（蓄力爆发、纯物/纯法专精与追击封控），支持随机拓印与定向保底。 | 收录蓄力群攻、物法专修与封锁追击类战法。可随机拓印，也可定向拓印。 |
| SkillScrollCraft | 6 | 率土式构筑 2 项稀世开场绝学（连击破绽 / 净心护阵，占比 8.3%），消耗绝学残卷与天工秘墨 100% 定向合成。 | 收录开场绝学连击破绽与净心护阵。消耗绝学残卷与天工秘墨，必定合成所选绝学。 |
| SkillScrollCraft | 7 | 率土式全交互事件触发 5 层封顶成长战法卷宗（承锋蓄势 / 循隙破甲 / 蚀骨愈深 / 磐石道心 / 厚泽蓄灵 / 兽威渐盛），零站桩白嫖、不稀释旧池，支持随机拓印与定向保底。 | 收录六项成长被动：在受击、攻击、毒火结算、遭受控制或治疗护持时叠层，效果持续至战斗结束。可随机拓印，也可定向拓印。 |
| SkillScrollCraft | 8 | 横向协作与反制常规战法卷宗（10 项：断盾/降速/回蓝/群净/联防/毒爆/反震/破防追击/承伤回蓝/灵宠反击），0 纯倍率上位替代、不稀释老卷宗，支持随机拓印与定向保底。 | 收录驱散增益、降速、回蓝、群体净化、护盾、引爆毒火、反震、破防追击与灵宠反击等战法。可随机拓印，也可定向拓印。 |
| SkillScrollCraft | 9 | 横向合纵开场稀世绝学卷宗（合纵星阵，本批稀世占比 9.1% <= 10%），消耗玩法绝学残卷与绑定天工秘墨 100% 定向合成。 | 收录开场绝学合纵星阵。消耗绝学残卷与天工秘墨，必定合成。 |

| UiText_Game id | 改前（中文） | 改后（中文） |
|---:|---|---|
| 300595 | 驱散 A34 / 断脉 A35 方案 + 净化灵宠 | 驱散 / 断脉方案 + 净化灵宠 |
| 300601 | 蓄力爆发(E01/E02)/毒火方案 + 驱散副手 | 蓄力爆发 / 毒火方案 + 驱散副手 |
| 300756 | 携带驱散技（A34）或留控打断护卫蓄力，崩势瞬间触发全队破绽窗口。 | 携带驱散技或留控打断护卫蓄力，崩势瞬间触发全队破绽窗口。 |

## 9. 导表闸：策划备注与内部技能代码进不了玩家文案（2026-12-11）

**规则**：`dev.bat export` 时导表器（`tools/data_table_exporter/core/generators/localization_gen.py` 的 `validate_localization`）检查全部多语言源表的各语种文案——`UiText_*`、`TipText`、`TableText`（业务表说明列的中英文在 `TableText` 里）：

- 出现策划备注词（「首测参数」「待平衡」「率土」「不稀释」「上位替代」「白嫖」及英文 `CBT params`、`CBT values`、`pending balance`）即报错；
- 出现内部技能代码（`Skill.prototype_code` 的写法：A34、SP01、SS302 等；「S10 赛季」这类赛季标签不算）即报错；
- 报错时导表在写任何产物之前停下，错误信息写明哪张表、哪一格、哪个词。

只收在玩家文案里没有正当用法的词；「流派」「克制」「数值」这类玩家也看得懂的不收。

**谁跑、何时跑、红了怎么办**：

- **谁跑**：每次导表自动执行，不需要单独跑；本机导表由 Gemini 执行（AGENTS §10.1）。检查本身的单测（`test_localization_gen.py` 的 `test_rejects_design_notes_and_internal_skill_codes_in_player_text`、`test_season_labels_and_levels_are_not_mistaken_for_skill_codes`）由 CI「导表器单元测试」在改到导表器时跑。
- **何时跑**：每次改表或改多语言表之后导表时。
- **红了怎么办**：按报错位置把那一格改成玩家看得懂的效果描述（写法见第 3 节），参数是否待调记到 [首测参数 §6](first-test-parameters.md) 的平衡待办；两张业务表的说明与 `TableText.xlsx` 同步改。确实是玩家文案里的正当用法的，先和负责人确认，再从词表里删，并补一条用例。

## 10. 待 Gemini 执行（第二批与导表闸）

1. `dev.bat export`：第二批的表格改动随导表进入各端产物；导表闸在这一步生效，应无报错。
2. `cd tools/data_table_exporter; py -m pytest -q`：含导表闸的单测。
3. 客户端抽看：技能书里 10101、10102、13101、13102，技能卷宗界面九本卷宗的说明，首领试炼与历练界面里第 8 节那三条提示，中英文各看一遍。
