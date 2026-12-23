// ---------------------------------------------------------------------------
//  由 Data Table Exporter 从 Pet.xlsx 生成。**不要手改**。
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
//    generated/tables/pet.json 不是 protojson,是导表器自己 json.dumps 出来的,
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

#include "CfgPetRow.generated.h"

/// Pet 的一行。字段名与 pet.json 的键逐字符一致(snake_case),
/// 见文件头「字段名口径」。
///
/// 数值类型取舍:proto 的 uint32/uint64 在这里是 int32/int64 —— UPROPERTY 的
/// 无符号整数**不能带 Blueprint 说明符**(UHT 报 "Type 'uint32' is not supported by
/// blueprint."),而配置行不能被 Blueprint 读就没什么用。代价是 >= 2^31 的 uint32
/// 会读成负数;本工程的表 id / 计数都远在这条线以下。真要放超过 2^31 的值,
/// 改成 int64 而不是改回 uint32。
/// 这个代价不再是静默的:PetTable.cpp 在装载路径上对**由无符号收窄而来**的列
/// 做值域检查,越界会打 Error 并点名表/行/列。
USTRUCT(BlueprintType)
struct FCfgPetRow : public FTableRowBase
{
	GENERATED_BODY()

	/** 宝宝种类 id */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Pet")
	int32 id = 0;

	/** 种类名(玩家未改名时的展示名) */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Pet")
	FString name;

	/** 说明(下发客户端 tooltip) */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Pet")
	FString desc;

	/** 客户端模型 id */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Pet")
	int32 model_id = 0;

	/** 品质(1 普通 2 精良 3 稀有 4 传说),纯展示与筛选 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Pet")
	int32 quality = 0;

	/** 可携带的最低主人等级 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Pet")
	int32 unlock_level = 0;

	/** 宝宝等级上限:实际等级 = min(主人等级, 本值) */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Pet")
	int32 level_cap = 0;

	/** 气血上限初值(不随等级,等价角色的 ClassTable.init_health) */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Pet")
	int64 init_health = 0;

	/** 法力上限初值 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Pet")
	int64 init_mana = 0;

	/** 出手速度初值 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Pet")
	int64 init_speed = 0;

	/** 资质下限(万分比,10000=100%),按维度 401 体质 / 402 灵力 / 403 力量 / 404 敏捷 顺序 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Pet")
	TArray<int32> aptitude_min;

	/** 资质上限(万分比),与 aptitude_min 一一对应;出生时在 [min,max] 闭区间随机 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Pet")
	TArray<int32> aptitude_max;

	/** 自带技能(SkillTable id) */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Pet")
	TArray<int32> skill;

	/** 宠物商店银两售价，0 表示不上架。 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Pet")
	int64 shop_price_gold = 0;

	/** 获取类别：0普通（银两/捕捉），1变异（令牌兑换），2神兽（活动/专属获取）。 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Pet")
	int32 acquisition_tier = 0;

	/** 独立五阶身份：1普通/2变异/3灵兽/4神兽/5圣兽。 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Pet")
	int32 cultivation_tier = 0;

	/** 流转策略：0普通可正常流转，1绑定角色（禁止玩家间交易、赠送、寄售或作为分解/合成材料，且普通发放/商店/捕捉禁用）。 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Pet")
	int32 transfer_policy = 0;

	/** 专属赠送容量：0占用普通 max_pets；>0表示该独占种类自带专属赠送位上限，不占普通携带容量，普通商店和捕捉不可占用。 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Pet")
	int32 exclusive_gift_slots = 0;

	/** true=固定首发资质模板（发放时按 aptitude_min 固定取值，且校验 aptitude_min == aptitude_max，不随机刷资质）。 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Pet")
	bool fixed_initial_aptitude = false;

	/** 自动加点方案(FK -> AttributeAutoPlan,须是宝宝池的行):PetSystem::AutoAllocate 按它给建议,0 = 用 class_id=0 的宝宝池通用方案。 2026-12-21 起全部种类自带的伤害技是法术群攻 10006,填法系方案 5(docs/planning/balance-round3-rules-20261221.md)。 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Pet")
	int32 auto_plan_id = 0;
};
