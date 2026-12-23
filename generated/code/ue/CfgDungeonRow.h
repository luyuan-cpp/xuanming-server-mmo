// ---------------------------------------------------------------------------
//  由 Data Table Exporter 从 Dungeon.xlsx 生成。**不要手改**。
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
//    generated/tables/dungeon.json 不是 protojson,是导表器自己 json.dumps 出来的,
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

#include "CfgDungeonRow.generated.h"

/// Dungeon 的一行。字段名与 dungeon.json 的键逐字符一致(snake_case),
/// 见文件头「字段名口径」。
///
/// 数值类型取舍:proto 的 uint32/uint64 在这里是 int32/int64 —— UPROPERTY 的
/// 无符号整数**不能带 Blueprint 说明符**(UHT 报 "Type 'uint32' is not supported by
/// blueprint."),而配置行不能被 Blueprint 读就没什么用。代价是 >= 2^31 的 uint32
/// 会读成负数;本工程的表 id / 计数都远在这条线以下。真要放超过 2^31 的值,
/// 改成 int64 而不是改回 uint32。
/// 这个代价不再是静默的:DungeonTable.cpp 在装载路径上对**由无符号收窄而来**的列
/// 做值域检查,越界会打 Error 并点名表/行/列。
USTRUCT(BlueprintType)
struct FCfgDungeonRow : public FTableRowBase
{
	GENERATED_BODY()

	UPROPERTY(BlueprintReadOnly, Category = "Config|Dungeon")
	int32 id = 0;

	/** FK -> BaseScene.id */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Dungeon")
	int32 scene_id = 0;

	UPROPERTY(BlueprintReadOnly, Category = "Config|Dungeon")
	int32 max_team_size = 0;

	UPROPERTY(BlueprintReadOnly, Category = "Config|Dungeon")
	int32 time_limit = 0;

	/** FK -> Monster.id(重复列,占 3 格)。源表 opts 写的是 fk:Monster。 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Dungeon")
	TArray<int32> monster;

	/** 仅普通野外遭遇档开启捕捉，活动与竞技仍拒绝。 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Dungeon")
	int32 allow_pet_capture = 0;

	/** 首领试炼/轮换玩法类型：0=常规，1=破阵首领·回春，2=破阵首领·护势，3=灵障首领，4=玄毒首领，5=护卫救援(PVE轮换)，6=物法易势(5V5轮换)，7=瑞兽迎春(限时单人神兽挑战)，8=破阵首领·双卫同阵(困难合阵)，15=技能克隆·镜像百法，16=技能克隆·暗弈共池，17=技能克隆·万法归一。 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Dungeon")
	int32 boss_trial_kind = 0;

	/** 试炼难度档：0=常规，1=普通，2=困难（用于困难胜局 +5 绑定材料与首领技能强度档）。 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Dungeon")
	int32 difficulty = 0;

	/** 显式逻辑回合上限：0=沿用 time_limit/6 换算，>0 直接采用本值，避免 8/12/15/16 回合被时长换算误掐。 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Dungeon")
	int32 round_limit = 0;

	/** 怪物按入场等级缩放：1=本副本全部怪物的气血与力量按队伍最高等级和难度放大（Monster 表数值是 15 级普通档基准，曲线见 turn_battle_constants.h 的 kEntryLevelScales；营救的被保护护卫随首领一起放大）；0=用 Monster 表原值，不随等级变。首领试炼、营救、野外开着；1～5 号固定关卡不开；五行幻境有自己的层数曲线，不叠加。 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|Dungeon")
	int32 scale_by_entry_level = 0;
};
