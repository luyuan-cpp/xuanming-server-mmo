// ---------------------------------------------------------------------------
//  由 Data Table Exporter 从 Item.xlsx 生成。**不要手改**。
//  重新生成:tools/data_table_exporter/run.py
//
//  模块依赖:Core、CoreUObject、Engine、Json、JsonUtilities。
//  可直接抄的一行见 ConfigSubsystem.h 顶部的「Build.cs」一节。
// ---------------------------------------------------------------------------
#include "ItemTable.h"

#include "ConfigSubsystem.h"

#include "Dom/JsonObject.h"
#include "Dom/JsonValue.h"
#include "JsonObjectConverter.h"
#include "Misc/FileHelper.h"
#include "Misc/Paths.h"
#include "Serialization/JsonReader.h"
#include "Serialization/JsonSerializer.h"

// 文件内的静态量一律带表名前缀:UBT 的 unity build 会把多个 .cpp 拼进同一个翻译单元,
// 两张表里同名的文件级 static 会当场重定义。
static const TArray<int32> GItemEmptyIndices;

/// 把 JSON 里出现过、但 FCfgItemRow 里没有对应 UPROPERTY 的键报出来。
///
/// 这是本门语言唯一的**静默失效**面:FJsonObjectConverter 找不到同名属性时不报错、
/// 不返回 false,只是跳过 —— 表面上装载成功,那一列全是默认值。改列名 / 改大小写风格
/// 都会踩到。这个审计让它在日志里现形,而不是在玩法里现形。
///
/// 它只查「键有没有对应 UPROPERTY」,**不查值域** —— 值域是下面
/// ItemTableCheckNarrowedRow 的事。
static void ItemTableAuditJsonKeys(const TSharedPtr<FJsonObject>& RowObject, TSet<FString>& CheckedKeys)
{
	const UScriptStruct* RowStruct = FCfgItemRow::StaticStruct();
	// 用 const auto&:FJsonObject::Values 的**键类型跨 UE 版本变过**(FString -> FSharedString),
	// 写死 TPair<FString, ...> 在新引擎上编不过。键取 *Pair.Key 拿 const TCHAR*。
	for (const auto& Pair : RowObject->Values)
	{
		bool bAlready = false;
		CheckedKeys.Add(Pair.Key, &bAlready);
		if (bAlready)
		{
			continue;
		}
		if (RowStruct->FindPropertyByName(FName(*Pair.Key)) == nullptr)
		{
			UE_LOG(LogConfigTable, Warning,
				TEXT("[Item] item.json key '%s' has no matching UPROPERTY in FCfgItemRow; the column is silently dropped. Are the exported table and the UE code from different generations?"),
				*Pair.Key);
		}
	}
}

/// 一个「由无符号收窄而来」的值的值域检查。
///
/// proto 的 uint32/uint64 在 UE 这门是 int32/int64(UHT 不让无符号整数带 Blueprint
/// 说明符,见 CfgItemRow.h)。收窄本身是刻意的,**但从前是完全静默的**:
/// JSON 里一个 3000000000 会变成 -1294967296,FJsonObjectConverter 一声不吭。
/// 这里在装载路径上把越界值点名报出来。
///
/// 只对**由无符号收窄而来**的列调用 —— 本来就是 int32/int64 的列不查,
/// 负数对它们是合法值,查了就是误报。
///
/// 精度说明:JSON 数字在 FJsonValue 里是 double,超过 2^53 的整数在**解析那一步**
/// 就已经不精确了。所以 uint64 列的边界判定是近似的:它抓得住量级错误(> 2^63),
/// 抓不住 2^53 附近的最后几位 —— 那是 JSON 数字类型本身的下限,不是这个函数的。
static void ItemTableCheckNarrowedValue(const TSharedPtr<FJsonValue>& Value, const TCHAR* ColumnName,
	int32 RowIndex, double MaxValue, const TCHAR* SourceType)
{
	if (!Value.IsValid() || Value->Type != EJson::Number)
	{
		// 缺席(空单元格)/ 非数字:不归这个函数管,键的审计在 AuditJsonKeys。
		return;
	}
	const double Number = Value->AsNumber();
	if (Number < 0.0 || Number > MaxValue)
	{
		UE_LOG(LogConfigTable, Error,
			TEXT("[Item] item.json data[%d] column '%s' (proto %s) value %.0f is outside the range [0, %.0f] of the UE type that holds it; ")
			TEXT("UE narrows unsigned integers to signed ones (see CfgItemRow.h), so the value reads back negative or truncated. Use an int64 column or a smaller value."),
			RowIndex, ColumnName, SourceType, Number, MaxValue);
	}
}

/// 取一个键的值做检查;键是数组时逐个元素查。
static void ItemTableCheckNarrowedField(const TSharedPtr<FJsonObject>& Object, const TCHAR* Key,
	const TCHAR* ColumnName, int32 RowIndex, double MaxValue, const TCHAR* SourceType)
{
	// 与本文件其它地方一致,用 Values.Find 而不是 TryGetField:
	// FJsonObject 的取值 API 跨 UE 版本改过签名,Values 这条路最稳。
	const TSharedPtr<FJsonValue>* Field = Object->Values.Find(Key);
	if (Field == nullptr || !Field->IsValid())
	{
		return;
	}
	if ((*Field)->Type == EJson::Array)
	{
		for (const TSharedPtr<FJsonValue>& Element : (*Field)->AsArray())
		{
			ItemTableCheckNarrowedValue(Element, ColumnName, RowIndex, MaxValue, SourceType);
		}
		return;
	}
	ItemTableCheckNarrowedValue(*Field, ColumnName, RowIndex, MaxValue, SourceType);
}

/// 一行里全部「由无符号收窄而来」的列的值域检查。
static void ItemTableCheckNarrowedRow(const TSharedPtr<FJsonObject>& RowObject, int32 RowIndex)
{
	ItemTableCheckNarrowedField(RowObject, TEXT("id"), TEXT("id"), RowIndex, 2147483647.0, TEXT("uint32"));
	ItemTableCheckNarrowedField(RowObject, TEXT("max_stack_size"), TEXT("max_stack_size"), RowIndex, 2147483647.0, TEXT("uint32"));
	ItemTableCheckNarrowedField(RowObject, TEXT("equip_kind"), TEXT("equip_kind"), RowIndex, 2147483647.0, TEXT("uint32"));
	ItemTableCheckNarrowedField(RowObject, TEXT("battle_usable"), TEXT("battle_usable"), RowIndex, 2147483647.0, TEXT("uint32"));
	ItemTableCheckNarrowedField(RowObject, TEXT("battle_heal_hp"), TEXT("battle_heal_hp"), RowIndex, 9223372036854775807.0, TEXT("uint64"));
	ItemTableCheckNarrowedField(RowObject, TEXT("battle_heal_mp"), TEXT("battle_heal_mp"), RowIndex, 9223372036854775807.0, TEXT("uint64"));
	ItemTableCheckNarrowedField(RowObject, TEXT("equip_level"), TEXT("equip_level"), RowIndex, 2147483647.0, TEXT("uint32"));
	ItemTableCheckNarrowedField(RowObject, TEXT("equip_class"), TEXT("equip_class"), RowIndex, 2147483647.0, TEXT("uint32"));
	ItemTableCheckNarrowedField(RowObject, TEXT("affix_pool"), TEXT("affix_pool"), RowIndex, 2147483647.0, TEXT("uint32"));
	ItemTableCheckNarrowedField(RowObject, TEXT("affix_rule"), TEXT("affix_rule"), RowIndex, 2147483647.0, TEXT("uint32"));
	ItemTableCheckNarrowedField(RowObject, TEXT("equip_profile"), TEXT("equip_profile"), RowIndex, 2147483647.0, TEXT("uint32"));
	ItemTableCheckNarrowedField(RowObject, TEXT("forge_material_id"), TEXT("forge_material_id"), RowIndex, 2147483647.0, TEXT("uint32"));
	ItemTableCheckNarrowedField(RowObject, TEXT("forge_material_count"), TEXT("forge_material_count"), RowIndex, 2147483647.0, TEXT("uint32"));
	ItemTableCheckNarrowedField(RowObject, TEXT("artifact_id"), TEXT("artifact_id"), RowIndex, 2147483647.0, TEXT("uint32"));
	// 子消息 base_attr[]:每个元素是一个对象,逐个元素查它的收窄列。
	if (const TSharedPtr<FJsonValue>* BaseAttrField = RowObject->Values.Find(TEXT("base_attr")))
	{
		if (BaseAttrField->IsValid() && (*BaseAttrField)->Type == EJson::Array)
		{
			for (const TSharedPtr<FJsonValue>& Element : (*BaseAttrField)->AsArray())
			{
				if (!Element.IsValid() || Element->Type != EJson::Object)
				{
					continue;
				}
				const TSharedPtr<FJsonObject>& ElementObject = Element->AsObject();
				ItemTableCheckNarrowedField(ElementObject, TEXT("base_attr_id"), TEXT("base_attr[].base_attr_id"), RowIndex, 2147483647.0, TEXT("uint32"));
				ItemTableCheckNarrowedField(ElementObject, TEXT("base_attr_value"), TEXT("base_attr[].base_attr_value"), RowIndex, 2147483647.0, TEXT("uint32"));
			}
		}
	}
}

bool UItemTable::LoadFromJson(const FString& JsonText, FString& OutError)
{
	TSharedPtr<FJsonObject> Root;
	const TSharedRef<TJsonReader<TCHAR>> Reader = TJsonReaderFactory<TCHAR>::Create(JsonText);
	if (!FJsonSerializer::Deserialize(Reader, Root) || !Root.IsValid())
	{
		OutError = FString::Printf(TEXT("[Item] %s is not valid JSON: %s"), TEXT("item.json"), *Reader->GetErrorMessage());
		return false;
	}

	// 顶层形状是 {"data": [ {...}, ... ]}(见 core/generators/json_gen.py)。
	const TSharedPtr<FJsonValue>* DataField = Root->Values.Find(TEXT("data"));
	if (DataField == nullptr || !DataField->IsValid() || (*DataField)->Type != EJson::Array)
	{
		OutError = TEXT("[Item] item.json has no top-level array field \"data\"");
		return false;
	}
	const TArray<TSharedPtr<FJsonValue>>& DataArray = (*DataField)->AsArray();

	// 整批建新快照;中途任何一行失败都直接返回,**现有快照原封不动**。
	TSharedRef<FSnapshot> NewSnapshot = MakeShared<FSnapshot>();
	NewSnapshot->Rows.Reserve(DataArray.Num());

	TSet<FString> CheckedKeys;
	for (int32 RowIndex = 0; RowIndex < DataArray.Num(); ++RowIndex)
	{
		const TSharedPtr<FJsonValue>& Element = DataArray[RowIndex];
		if (!Element.IsValid() || Element->Type != EJson::Object)
		{
			OutError = FString::Printf(TEXT("[Item] data[%d] is not an object"), RowIndex);
			return false;
		}
		const TSharedPtr<FJsonObject>& RowObject = Element->AsObject();
		ItemTableAuditJsonKeys(RowObject, CheckedKeys);
		// 值域检查只打日志、不中断装载:一个越界的格子不该让整张表停在旧一代,
		// 但它必须在日志里有名有姓。
		ItemTableCheckNarrowedRow(RowObject, RowIndex);

		// 必须 value-init:导表器的 JSON **按行省略空单元格**,而 FJsonObjectConverter
		// 对缺席的键是静默跳过、不写。写成 `Row;` 那些列就是未初始化内存 ——
		// 不是 0,不报错,shipping 里一样。
		FCfgItemRow Row{};
		// CheckFlags/SkipFlags 都传 0:全部 UPROPERTY 都参与匹配。
		// 匹配靠「属性名 == JSON 键」(TMap<FString> 查找,忽略大小写),所以
		// FCfgItemRow 的字段名是 snake_case —— 见 CfgItemRow.h 的文件头。
		if (!FJsonObjectConverter::JsonObjectToUStruct<FCfgItemRow>(RowObject.ToSharedRef(), &Row, 0, 0))
		{
			OutError = FString::Printf(TEXT("[Item] failed to convert data[%d] to FCfgItemRow"), RowIndex);
			return false;
		}
		NewSnapshot->Rows.Add(MoveTemp(Row));
	}

	BuildIndices(NewSnapshot.Get());

	// 原子换代:旧快照在最后一个 PinSnapshot() 持有者放手时析构。
	Snapshot = NewSnapshot;
	UE_LOG(LogConfigTable, Log, TEXT("[Item] loaded %d rows"), NewSnapshot->Rows.Num());
	return true;
}

bool UItemTable::LoadFromDir(const FString& ConfigDir, FString& OutError)
{
	const FString Path = FPaths::Combine(ConfigDir, FileName());
	FString JsonText;
	if (!FFileHelper::LoadFileToString(JsonText, *Path))
	{
		OutError = FString::Printf(TEXT("[Item] failed to read config file: %s"), *Path);
		return false;
	}
	return LoadFromJson(JsonText, OutError);
}

void UItemTable::BuildIndices(FSnapshot& Snap)
{
	const int32 RowCount = Snap.Rows.Num();
	Snap.IdIndex.Reserve(RowCount);
	for (int32 RowIndex = 0; RowIndex < RowCount; ++RowIndex)
	{
		const FCfgItemRow& Row = Snap.Rows[RowIndex];
		// 重复 id 会覆盖前一行。这张表的主键**不是** (cfg_multi),重复即配置错误。
		if (int32* Existing = Snap.IdIndex.Find(Row.id))
		{
			UE_LOG(LogConfigTable, Error,
				TEXT("[Item] duplicate id=%s (rows %d and %d); the table is not marked (cfg_multi), so the later row overwrites the earlier one"),
				*LexToString(Row.id), *Existing, RowIndex);
		}
		Snap.IdIndex.Add(Row.id, RowIndex);
		Snap.AffixRuleIndex.FindOrAdd(Row.affix_rule).Add(RowIndex);
		Snap.ForgeMaterialIdIndex.FindOrAdd(Row.forge_material_id).Add(RowIndex);
		Snap.ArtifactIdIndex.FindOrAdd(Row.artifact_id).Add(RowIndex);
	}
}

const FCfgItemRow* UItemTable::FindById(int32 Id) const
{
	const FCfgItemRow* Row = FindByIdSilent(Id);
	if (Row == nullptr)
	{
		UE_LOG(LogConfigTable, Warning, TEXT("[Item] id=%s not found"), *LexToString(Id));
	}
	return Row;
}

const FCfgItemRow* UItemTable::FindByIdSilent(int32 Id) const
{
	const int32* RowIndex = Snapshot->IdIndex.Find(Id);
	return RowIndex != nullptr ? &Snapshot->Rows[*RowIndex] : nullptr;
}

bool UItemTable::K2_FindById(int32 Id, FCfgItemRow& OutRow) const
{
	if (const FCfgItemRow* Row = FindByIdSilent(Id))
	{
		OutRow = *Row;
		return true;
	}
	OutRow = FCfgItemRow();
	return false;
}

TArray<const FCfgItemRow*> UItemTable::FindByIds(const TArray<int32>& Ids) const
{
	TArray<const FCfgItemRow*> Result;
	Result.Reserve(Ids.Num());
	for (const int32 Id : Ids)
	{
		if (const FCfgItemRow* Row = FindByIdSilent(Id))
		{
			Result.Add(Row);
		}
	}
	return Result;
}

const FCfgItemRow* UItemTable::RandOne() const
{
	// 返回的指针属于当前快照,只在下一次 Load() 之前有效 —— 调用方只存 id。
	if (Snapshot->Rows.Num() == 0)
	{
		return nullptr;
	}
	return &Snapshot->Rows[FMath::RandRange(0, Snapshot->Rows.Num() - 1)];
}

TArray<const FCfgItemRow*> UItemTable::GetByAffixRule(int32 Key) const
{
	TArray<const FCfgItemRow*> Result;
	const TArray<int32>& Indices = GetAffixRuleIndices(Key);
	Result.Reserve(Indices.Num());
	for (const int32 RowIndex : Indices)
	{
		Result.Add(&Snapshot->Rows[RowIndex]);
	}
	return Result;
}

const TArray<int32>& UItemTable::GetAffixRuleIndices(int32 Key) const
{
	const TArray<int32>* Found = Snapshot->AffixRuleIndex.Find(Key);
	return Found != nullptr ? *Found : GItemEmptyIndices;
}

int32 UItemTable::CountByAffixRuleIndex(int32 Key) const
{
	return GetAffixRuleIndices(Key).Num();
}

TArray<const FCfgItemRow*> UItemTable::GetByForgeMaterialId(int32 Key) const
{
	TArray<const FCfgItemRow*> Result;
	const TArray<int32>& Indices = GetForgeMaterialIdIndices(Key);
	Result.Reserve(Indices.Num());
	for (const int32 RowIndex : Indices)
	{
		Result.Add(&Snapshot->Rows[RowIndex]);
	}
	return Result;
}

const TArray<int32>& UItemTable::GetForgeMaterialIdIndices(int32 Key) const
{
	const TArray<int32>* Found = Snapshot->ForgeMaterialIdIndex.Find(Key);
	return Found != nullptr ? *Found : GItemEmptyIndices;
}

int32 UItemTable::CountByForgeMaterialIdIndex(int32 Key) const
{
	return GetForgeMaterialIdIndices(Key).Num();
}

TArray<const FCfgItemRow*> UItemTable::GetByArtifactId(int32 Key) const
{
	TArray<const FCfgItemRow*> Result;
	const TArray<int32>& Indices = GetArtifactIdIndices(Key);
	Result.Reserve(Indices.Num());
	for (const int32 RowIndex : Indices)
	{
		Result.Add(&Snapshot->Rows[RowIndex]);
	}
	return Result;
}

const TArray<int32>& UItemTable::GetArtifactIdIndices(int32 Key) const
{
	const TArray<int32>* Found = Snapshot->ArtifactIdIndex.Find(Key);
	return Found != nullptr ? *Found : GItemEmptyIndices;
}

int32 UItemTable::CountByArtifactIdIndex(int32 Key) const
{
	return GetArtifactIdIndices(Key).Num();
}

TArray<const FCfgItemRow*> UItemTable::Where(TFunctionRef<bool(const FCfgItemRow&)> Pred) const
{
	TArray<const FCfgItemRow*> Result;
	for (const FCfgItemRow& Row : Snapshot->Rows)
	{
		if (Pred(Row))
		{
			Result.Add(&Row);
		}
	}
	return Result;
}

const FCfgItemRow* UItemTable::First(TFunctionRef<bool(const FCfgItemRow&)> Pred) const
{
	for (const FCfgItemRow& Row : Snapshot->Rows)
	{
		if (Pred(Row))
		{
			return &Row;
		}
	}
	return nullptr;
}
