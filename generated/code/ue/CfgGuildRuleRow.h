// ---------------------------------------------------------------------------
//  由 Data Table Exporter 从 GuildRule.xlsx 生成。**不要手改**。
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
//    generated/tables/guildrule.json 不是 protojson,是导表器自己 json.dumps 出来的,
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

#include "CfgGuildRuleRow.generated.h"

/// GuildRule 的一行。字段名与 guildrule.json 的键逐字符一致(snake_case),
/// 见文件头「字段名口径」。
///
/// 数值类型取舍:proto 的 uint32/uint64 在这里是 int32/int64 —— UPROPERTY 的
/// 无符号整数**不能带 Blueprint 说明符**(UHT 报 "Type 'uint32' is not supported by
/// blueprint."),而配置行不能被 Blueprint 读就没什么用。代价是 >= 2^31 的 uint32
/// 会读成负数;本工程的表 id / 计数都远在这条线以下。真要放超过 2^31 的值,
/// 改成 int64 而不是改回 uint32。
/// 这个代价不再是静默的:GuildRuleTable.cpp 在装载路径上对**由无符号收窄而来**的列
/// 做值域检查,越界会打 Error 并点名表/行/列。
USTRUCT(BlueprintType)
struct FCfgGuildRuleRow : public FTableRowBase
{
	GENERATED_BODY()

	/** 规则行 id(固定 1) */
	UPROPERTY(BlueprintReadOnly, Category = "Config|GuildRule")
	int32 id = 0;

	/** 入帮申请有效期(小时),1-720 过期的申请在下一次写事务里顺手删掉,不占用下面两个上限;调小会让存量申请立刻失效 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|GuildRule")
	int32 application_expire_hours = 0;

	/** 每个玩家同时待审的申请上限,1-10 在申请人的 guild_player_state 行锁下计数,并发申请被串行化,所以这是硬上限不是估算值 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|GuildRule")
	int32 max_pending_applications_per_player = 0;

	/** 每个帮会同时待审的申请上限,1-200 防止外人灌满审批列表:超过即拒新申请,已入帮成员不受影响;再多,解散帮会时一次删不完 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|GuildRule")
	int32 max_pending_applications_per_guild = 0;

	/** 资产操作截止秒数(B5 读取) 捐献指令超过它还没结算就改发中止,避免玩家货币被扣住却永远拿不到帮贡 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|GuildRule")
	int32 asset_op_deadline_seconds = 0;

	/** 资产操作重投基准毫秒(B5 读取) 后台重投的退避基数(会叠加抖动),不是单次调用的超时时间 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|GuildRule")
	int32 asset_op_retry_base_ms = 0;

	/** 中秋团圆在线人数兜底阈值(B6a 读取) 帮会同时在线人数达到它才锁存团圆进度;活动表可按档期另配更高阈值,这里是下限 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|GuildRule")
	int32 reunion_min_online_members = 0;

	/** 参与帮会活动所需最短入帮时长(小时,B6a 读取),0-720 防"刷完活动就换帮再刷":团圆在线人数也只数满足它的成员。开发值 0,上线改 24 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|GuildRule")
	int32 activity_join_min_hours = 0;

	/** 同道历练邀请房间有效期(秒,B6b 读取),10-120 到期未全员同意即解散,避免被邀请人长时间被占在一个开不了战的房间里 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|GuildRule")
	int32 trial_invite_ttl_seconds = 0;

	/** 同一发起人两次成功建历练房间的最小间隔(秒,B6b 读取),0-600 防止反复建房刷邀请推送骚扰帮会成员 */
	UPROPERTY(BlueprintReadOnly, Category = "Config|GuildRule")
	int32 trial_invite_cooldown_seconds = 0;

	/** 两次帮会改名之间的冷却秒数(默认 604800 = 7 天;0 = 无冷却) */
	UPROPERTY(BlueprintReadOnly, Category = "Config|GuildRule")
	int32 rename_cooldown_seconds = 0;

	/** 帮会改名后旧名保护期秒数,期内他帮不可占用、本帮可改回(默认 604800 = 7 天) */
	UPROPERTY(BlueprintReadOnly, Category = "Config|GuildRule")
	int32 name_hold_seconds = 0;

	/** 帮会改名消耗帮会资金(0 = 免费,默认 1000) */
	UPROPERTY(BlueprintReadOnly, Category = "Config|GuildRule")
	int64 rename_cost_funds = 0;
};
