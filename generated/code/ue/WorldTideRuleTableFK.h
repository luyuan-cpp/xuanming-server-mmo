// ---------------------------------------------------------------------------
//  由 Data Table Exporter 从 WorldTideRule.xlsx 生成。**不要手改**。
//  重新生成:tools/data_table_exporter/run.py
// ---------------------------------------------------------------------------
//
//  与 C++ 那门的差别只有一个:C++ 侧每张表是进程级单例(XxxTableManager::Instance()),
//  UE 侧表挂在 UConfigSubsystem(每个 GameInstance 一份)上,所以每个助手的第一个
//  参数是那个 subsystem。传 nullptr 一律返回空结果,不崩。
//
//  返回的 const FCfgWorldTideRuleRow* / const FCfg*Row* 属于**目标表当前快照**,
//  只在目标表下一次 Load 之前有效。调用方只存 id。
//
//  模块依赖(Build.cs)见 ConfigSubsystem.h 顶部:
//  PublicDependencyModuleNames 要有 Core / CoreUObject / Engine / Json / JsonUtilities。
// ---------------------------------------------------------------------------
#pragma once

#include "CoreMinimal.h"

#include "ConfigSubsystem.h"
#include "WorldTideRuleTable.h"
#include "BaseSceneTable.h"

/// 解析 WorldTideRule.scene_ids[] -> BaseScene 行。
inline TArray<const FCfgBaseSceneRow*> GetWorldTideRuleSceneIdsRows(const UConfigSubsystem* Config, const FCfgWorldTideRuleRow& Row)
{
	TArray<const FCfgBaseSceneRow*> Result;
	const UBaseSceneTable* Target = Config != nullptr ? Config->GetBaseSceneTable() : nullptr;
	if (Target == nullptr)
	{
		return Result;
	}
	for (const int32& RefId : Row.scene_ids)
	{
		if (const FCfgBaseSceneRow* Found = Target->FindByIdSilent(RefId))
		{
			Result.Add(Found);
		}
	}
	return Result;
}

/// 同上,按 WorldTideRule 的 id 取行再解析。
inline TArray<const FCfgBaseSceneRow*> GetWorldTideRuleSceneIdsRows(const UConfigSubsystem* Config, int32 TableId)
{
	const UWorldTideRuleTable* Source = Config != nullptr ? Config->GetWorldTideRuleTable() : nullptr;
	const FCfgWorldTideRuleRow* Row = Source != nullptr ? Source->FindByIdSilent(TableId) : nullptr;
	return Row != nullptr ? GetWorldTideRuleSceneIdsRows(Config, *Row) : TArray<const FCfgBaseSceneRow*>();
}

// ---------------------------------------------------------------------------
// 反向外键(HasMany):按外键列的值找源表的行
// ---------------------------------------------------------------------------
