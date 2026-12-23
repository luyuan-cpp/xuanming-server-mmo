// ---------------------------------------------------------------------------
//  由 Data Table Exporter 从 Skill.xlsx 生成。**不要手改**。
//  重新生成:tools/data_table_exporter/run.py
// ---------------------------------------------------------------------------
//
//  模块依赖:这个头只要 Core + Engine(Engine/DataTable.h)。
//  整套产物要加的模块见 ConfigSubsystem.h 顶部的「Build.cs」一节 —— 那里有可以
//  直接抄进 Build.cs 的一行。
//
//  形态说明(为什么不是 UDataTable):
//    1. UDataTable 的填表 API 是 WITH_EDITOR-only,shipping 包里没有「再 Load 一次」
//       这个动作,而本导表器五门语言的产物全部建立在「Load() 整批建新快照再原子换掉
//       旧的」之上 —— 用 UDataTable 等于让 UE 这一门独家丢掉热更。
//    2. UDataTable 行名唯一,与本导表器的「主键可重复」(table.multi_primary_key)
//       结构性冲突。
//  继承 FTableRowBase 是零成本的:把「将来想丢进 UDataTable 看一眼」的门留着,
//  但运行时一行代码都不依赖它。
//
//  字段名口径(**这是整套 USTRUCT 的命门**):
//    generated/tables/skill.json 不是 protojson,是导表器自己 json.dumps 出来的,
//    键就是 proto 字段名本身 —— **snake_case**。
//    FJsonObjectConverter 用 `JsonAttributes.Find(Property->GetName())` 找值,
//    TMap<FString,...> 的比较/哈希大小写不敏感,所以匹配是「忽略大小写的逐字符相等」,
//    **它不做 snake_case <-> camelCase 转换**。因此下面每个 UPROPERTY 的名字都
//    刻意写成与 JSON 键逐字符相同的 snake_case。改成 UE 惯例的 PascalCase 的那一刻,
//    FJsonObjectConverter 会**静默跳过**这一列(找不到的字段不报错),整张表变成默认值。
//
//  UPROPERTY 说明符口径:
//    - Blueprint 能安全承接的列写 `UPROPERTY(BlueprintReadOnly, Category = ...)`;
//    - 其余列写**光板 `UPROPERTY()`**,不写 Category。光有 Category 而没有任何
//      Edit*/Visible*/BlueprintRead* 说明符,UHT 会对每个这种字段报一条警告
//      ("Property has a Category but is not editable or blueprint visible"),
//      21 张表能刷出一屏。光板 UPROPERTY() 一样有反射,
//      FJsonObjectConverter 照样认得 —— 装载不受影响。
// ---------------------------------------------------------------------------
#pragma once

#include "CoreMinimal.h"
#include "Engine/DataTable.h"

#include "CfgSkillRow.generated.h"

/// Skill.required_item 的子消息行。
USTRUCT(BlueprintType)
struct FCfgSkillRequiredItem
{
	GENERATED_BODY()

	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	int32 required_item_type = 0;

	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	int64 required_item_value = 0;
};

/// Skill.required_resource 的子消息行。
USTRUCT(BlueprintType)
struct FCfgSkillRequiredResource
{
	GENERATED_BODY()

	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	int32 required_resource_type = 0;

	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	int32 required_resource_value = 0;
};

/// Skill.cost_resource 的子消息行。
USTRUCT(BlueprintType)
struct FCfgSkillCostResource
{
	GENERATED_BODY()

	/** 资源条件 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	int32 cost_resource_id = 0;

	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	int32 cost_resource_cost = 0;
};

/// Skill 的一行。字段名与 skill.json 的键逐字符一致(snake_case),
/// 见文件头「字段名口径」。
///
/// 数值类型取舍:proto 的 uint32/uint64 在这里是 int32/int64 —— UPROPERTY 的
/// 无符号整数**不能带 Blueprint 说明符**(UHT 报 "Type 'uint32' is not supported by
/// blueprint."),而配置行不能被 Blueprint 读就没什么用。代价是 >= 2^31 的 uint32
/// 会读成负数;本工程的表 id / 计数都远在这条线以下。真要放超过 2^31 的值,
/// 改成 int64 而不是改回 uint32。
/// 这个代价不再是静默的:SkillTable.cpp 在装载路径上对**由无符号收窄而来**的列
/// 做值域检查,越界会打 Error 并点名表/行/列。
///
/// 表达式列:damage((cfg_expr:double))。
/// 这些列在 Excel 里填的是**公式**(例如 "100*level"),导表器原样搬进 JSON,
/// 所以 UE 侧的字段是 FString,里面躺着公式文本而不是求值结果。
/// 它们刻意**不带 BlueprintReadOnly**:带上就等于在蓝图面板里摆一个看起来是数据、
/// 实际是源码的字段,而 UE 这门没有 ExcelExpression 求值器(C++ 那门用
/// table_expression.h),蓝图侧拿到只会当字符串用错。要用先补 UE 版求值器,
/// 补好之后再决定暴露什么 —— 暴露的应该是**求值结果**,不是公式。
/// 字段名不能改(比如加 _expr 后缀):名字一改就与 JSON 键对不上,
/// FJsonObjectConverter 会静默跳过这一列。
USTRUCT(BlueprintType)
struct FCfgSkillRow : public FTableRowBase
{
	GENERATED_BODY()

	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	int32 id = 0;

	/** enum eSkillType : uint32_t { kPassiveSkill = 1 << 0, // 被动技能 kGeneralSkill = 1 << 1, // 普通施法技能 kChannelSkill = 1 << 2, // 持续施法技能 kToggleSkill = 1 << 3, // 开关类技能 kActivateSkill = 1 << 4, // 激活类技能 kBasicAttack = 1 << 5 // 普通攻击技能的单独枚举 }; */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	TArray<int32> skill_type;

	/** 0技能释放时不需要目标即可释放（如群疗，踩地板技能） -> 1 << 1 1技能释放时需要选定目标（单体指向性技能） -> 1 << 2 2技能释放时需要以指定地点为目标（常用于AOE技能） -> 1 << 3 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	TArray<int32> targeting_mode;

	/** 目标 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	int32 require_target = 0;

	/** 目标状态 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	int32 target_status = 0;

	/** CastPoint(毫秒Spell时间点）, 一般为动画抬手到攻击帧时长。比如说播放一个挥刀动画0.3秒后动画到攻击点，这时策划就配置CastPoint为0.3秒。 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	double cast_point = 0.0;

	/** 后摇阶段一般不能被其他技能打断，除非是连招或者强制立即释放类技能。我们的技能系统不需要引入公共CD这个概念，通过前摇后摇阶段的划分就足够满足各种需求了 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	double recovery_time = 0.0;

	/** 技能前摇阶段不允许其他技能释放，除非技能可强制立即释放（bImmediately=true）（如有些游戏要求滚动还有解控技可以立即打断当前技能） */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	int32 immediate = 0;

	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	TArray<int32> effect;

	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	int32 channel_think = 0;

	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	int32 channel_finish = 0;

	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	int32 think_interval = 0;

	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	int32 channel_time = 0;

	/** 技能范围 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	double range = 0.0;

	/** 最大距离 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	double max_range = 0.0;

	/** 最小距离 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	double min_range = 0.0;

	/** 自身状态 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	int32 self_status = 0;

	/** 所需状态 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	int32 required_status = 0;

	/** 所需状态 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	int32 cooldown_id = 0;

	/** ⚠ 表达式列((cfg_expr:double))。值是**公式文本**(如 "100*level"),不是数;
	 *  刻意不暴露给 Blueprint,见上面结构体注释的「表达式列」。 */
	UPROPERTY()
	FString damage;

	/** 伤害类型(2026-09-13):0 = 法术,吃法伤(缺省,老行保持原行为);1 = 物理,吃物伤。 与 skill_type(施法行为位)无关;取值见 cpp/libs/services/battle/system/combat_damage_rules.h */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	int32 damage_type = 0;

	/** 攻击倍率:伤害里物伤 / 法伤那部分乘以本值;0 = 按 1 倍(老行兼容),负数视为坏表、不加攻击 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	double attack_multiplier = 0.0;

	/** ---- 四职业技能(2026-10-19,docs/design/class-skills.md;内容基线 image/designs/class-skills-20260928/catalog.json)---- class_id = 0 的老行一律不读下面这些列,行为不变。比例列统一用 0~1 小数:0.20 = 20%。 职业(Class 表 id);0 = 旧通用技能(不分等级,不进技能书) */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	int32 class_id = 0;

	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	FString name;

	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	FString description;

	/** 客户端图标的 Resources 相对键,不带扩展名(如 UI/Skills/1101) */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	FString icon_key;

	/** 学习所需角色等级;等级上限 = min(max_rank, 1 + (角色等级 - unlock_level) / 2),未到解锁等级为 0 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	int32 unlock_level = 0;

	/** 最高重数(四职业统一 10) */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	int32 max_rank = 0;

	/** 目标阵营:1 = 敌方,2 = 友方(含自己与宝宝),3 = 仅自身 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	int32 target_team = 0;

	/** 最多命中几个目标(选中的合法主目标优先,其余按规则补足) */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	int32 max_targets = 0;

	/** 耗蓝 = ceil(最大法力 × 本值),本值 > 0 时至少 1 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	double mana_percent = 0.0;

	/** 施放后要隔几个完整回合才能再放;0 = 无冷却 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	int32 cooldown_rounds = 0;

	/** 治疗量 = (法伤 × heal_multiplier + 角色等级 × heal_per_level) × 等级系数 × (1 + 治疗加成被动) */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	double heal_multiplier = 0.0;

	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	double heal_per_level = 0.0;

	/** 目标气血比例低于 threshold 时,治疗量再 × (1 + bonus) */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	double execute_heal_threshold = 0.0;

	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	double execute_heal_bonus = 0.0;

	/** 回复目标最大法力的比例(按实际回复量封顶) */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	double restore_mana_percent = 0.0;

	/** 驱散目标身上几个减益 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	int32 dispel_count = 0;

	/** 先手优先级:本回合用它出手时排在速度之前(大的先动);0 = 不改出手序 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	int32 initiative = 0;

	/** 被动加成的属性:defense / physicalAttack / magicAttack / maxHp / maxMp / speed / crit / outgoingHeal;空 = 不是被动 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	FString passive_stat;

	/** 被动基础幅度(crit 为暴击率百分点 / 100,其余为比例) */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	double passive_percent = 0.0;

	/** effect[] 里那个增益 / 减益的基础幅度(带符号比例);生效值按施法者技能等级放大后存进局内 buff */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	double buff_percent = 0.0;

	/** 公共技能运行模型:0沿用旧职业/通用管线,1事件化回合技能。 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	int32 battle_model = 0;

	/** 学习主体位:1人物,2宝宝,3共用。 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	int32 caster_mask = 0;

	/** 1主动,2被动,3追击,4开场。 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	int32 ability_kind = 0;

	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	int32 pet_max_targets = 0;

	/** 开局挂载的事件监听/状态,不占用普通行动。 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	TArray<int32> init_effect;

	/** 策划追溯码,运行时不得按本字段分支。 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	FString prototype_code;

	/** 0不限;次数不因死亡、复活或离场重置。 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	int32 max_battle_uses = 0;

	/** 0无,1降至1点气血,2牺牲至0;在目标校验后支付。 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	int32 health_cost_mode = 0;

	/** 效果分类位:1物攻,2法攻,4治疗,8辅助,16障碍。 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	int32 action_tags = 0;

	/** 是否允许选择倒地目标。仅明确配置的复生印使用。 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	int32 allow_dead_target = 0;

	/** 1 = 禁止被复制技能（如 A41 玄镜映法）复制：用于 Boss 技能、复制技能自身、牺牲/资源转换/限次等特殊技能。 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	int32 forbid_copy = 0;

	/** 所属赛季编号：0 = 常驻永久技能（按原有机制修习与保留）；> 0 = 仅当当前激活赛季等于该值时免费自动生效的赛季限定技能。 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	int32 season_id = 0;

	/** 永久技能所属制书卷宗编号（SkillScrollCraft.id）：0 = 不参与卷宗制书（旧职业/占位/赛季技）；> 0 = 归属对应主题卷宗，永不稀释旧池。 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	int32 scroll_id = 0;

	/** 技能稀有度层级：0 = 常规（90% 池）；1 = 稀世绝学（每批硬锁 <= 10%，支持玩法残卷 + 绑定天工秘墨定向制作）。 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	int32 rarity_tier = 0;

	/** 副目标策略选人模式：0=随机补选，1=物攻最高，2=法攻最高，3=气血数值最低，4=气血比例最低，5=物防最低，6=法防最低，7=本回合排速最低。 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	int32 secondary_target_policy = 0;

	/** 战法构筑互斥组：0=无互斥；>0=同组被动/战法不可同时装配或同时生效（如 E03 灵法专修与 E04 兵锋专修同为 1）。 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	int32 exclusive_group = 0;

	/** 竞技战前技能禁选池分类（docs/planning/battle-prep-skill-ban-v1.md）：0=不可禁（豁免），1=控场障碍，2=爆发与毒火，3=辅助/护盾/绝学，4=灵宠策略。 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	int32 ban_pool_category = 0;

	/** 技能克隆玩法候选池位图（docs/planning/battle-skill-clone-mode-v1.md）：0=不入池，bit0(1)=综合克隆池(镜像百法/暗弈共池)，bit1(2)=极限单技克隆池(万法归一)。 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	int32 clone_pool_mask = 0;

	/** 对人战伤害百分比（docs/planning/balance-round4-rules-20261221.md）：只在对人战（非打怪）乘到本技能的直接伤害与按属性折算的持续伤害上； 0 = 不调整（按 100%），其余按百分比结算，如 70 = 七成、200 = 两倍。打怪、首领与野怪的数值不受影响。 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	int32 pvp_damage_pct = 0;

	/** 宝宝施放时的对人战效果数值百分比(docs/planning/balance-round4-rules-20261221.md):人宠共用的原型可以按各自目标规则配不同参数, 宝宝辅助只作用单体(技能规划第 19 条),对人战里每目标数值可以高于人物版。只在对人战乘到宝宝施放本技能时按配置数值结算的 治疗、护盾、持续伤害、回蓝等效果上,直接伤害不在内;0 = 不调整(按 100%),如 300 = 三倍。人物施放、打怪与首领都不受影响。 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	int32 pet_pvp_value_pct = 0;

	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	TArray<FCfgSkillRequiredItem> required_item;

	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	TArray<FCfgSkillRequiredResource> required_resource;

	UPROPERTY(BlueprintReadOnly, Category = "Config|Skill")
	TArray<FCfgSkillCostResource> cost_resource;
};
