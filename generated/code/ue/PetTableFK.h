// ---------------------------------------------------------------------------
//  由 Data Table Exporter 从 Pet.xlsx 生成。**不要手改**。
//  重新生成:tools/data_table_exporter/run.py
// ---------------------------------------------------------------------------
//
//  与 C++ 那门的差别只有一个:C++ 侧每张表是进程级单例(XxxTableManager::Instance()),
//  UE 侧表挂在 UConfigSubsystem(每个 GameInstance 一份)上,所以每个助手的第一个
//  参数是那个 subsystem。传 nullptr 一律返回空结果,不崩。
//
//  返回的 const FCfgPetRow* / const FCfg*Row* 属于**目标表当前快照**,
//  只在目标表下一次 Load 之前有效。调用方只存 id。
//
//  模块依赖(Build.cs)见 ConfigSubsystem.h 顶部:
//  PublicDependencyModuleNames 要有 Core / CoreUObject / Engine / Json / JsonUtilities。
// ---------------------------------------------------------------------------
#pragma once

#include "CoreMinimal.h"

#include "ConfigSubsystem.h"
#include "PetTable.h"
#include "AttributeAutoPlanTable.h"

/// 解析 Pet.auto_plan_id -> AttributeAutoPlan 行。
inline const FCfgAttributeAutoPlanRow* GetPetAutoPlanIdRow(const UConfigSubsystem* Config, const FCfgPetRow& Row)
{
	const UAttributeAutoPlanTable* Target = Config != nullptr ? Config->GetAttributeAutoPlanTable() : nullptr;
	return Target != nullptr ? Target->FindByIdSilent(Row.auto_plan_id) : nullptr;
}

/// 同上,按 Pet 的 id 取行再解析。
inline const FCfgAttributeAutoPlanRow* GetPetAutoPlanIdRow(const UConfigSubsystem* Config, int32 TableId)
{
	const UPetTable* Source = Config != nullptr ? Config->GetPetTable() : nullptr;
	const FCfgPetRow* Row = Source != nullptr ? Source->FindByIdSilent(TableId) : nullptr;
	return Row != nullptr ? GetPetAutoPlanIdRow(Config, *Row) : nullptr;
}

// ---------------------------------------------------------------------------
// 反向外键(HasMany):按外键列的值找源表的行
// ---------------------------------------------------------------------------

/// 反查:auto_plan_id == Key 的全部 Pet 行。
inline TArray<const FCfgPetRow*> FindPetRowsByAutoPlanId(const UConfigSubsystem* Config, int32 Key)
{
	const UPetTable* Source = Config != nullptr ? Config->GetPetTable() : nullptr;
	return Source != nullptr ? Source->GetByAutoPlanId(Key) : TArray<const FCfgPetRow*>();
}
