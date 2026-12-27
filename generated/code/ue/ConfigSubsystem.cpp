// ---------------------------------------------------------------------------
//  由 Data Table Exporter 生成。**不要手改**。
//  重新生成:tools/data_table_exporter/run.py
//
//  模块依赖(Build.cs)见 ConfigSubsystem.h 顶部。
// ---------------------------------------------------------------------------
#include "ConfigSubsystem.h"

#include "Engine/GameInstance.h"
#include "Engine/World.h"
#include "Misc/Paths.h"

DEFINE_LOG_CATEGORY(LogConfigTable);

UConfigSubsystem* UConfigSubsystem::Get(const UObject* WorldContextObject)
{
	if (WorldContextObject == nullptr)
	{
		return nullptr;
	}
	const UWorld* World = WorldContextObject->GetWorld();
	if (World == nullptr)
	{
		return nullptr;
	}
	UGameInstance* GameInstance = World->GetGameInstance();
	return GameInstance != nullptr ? GameInstance->GetSubsystem<UConfigSubsystem>() : nullptr;
}

void UConfigSubsystem::Initialize(FSubsystemCollectionBase& Collection)
{
	Super::Initialize(Collection);

	// 只建管理器,**不装载**:配置文件从哪来是工程决策(Content 目录 / pak /
	// 下载目录),生成器不替工程猜。装载由调用方显式调 LoadAll。
	ActivityScheduleTable = NewObject<UActivityScheduleTable>(this);
	ActivityVitalityRewardTable = NewObject<UActivityVitalityRewardTable>(this);
	ActivityVitalityRuleTable = NewObject<UActivityVitalityRuleTable>(this);
	ActorActionCombatStateTable = NewObject<UActorActionCombatStateTable>(this);
	ActorActionStateTable = NewObject<UActorActionStateTable>(this);
	AfkPassRuleTable = NewObject<UAfkPassRuleTable>(this);
	AppearanceRuleTable = NewObject<UAppearanceRuleTable>(this);
	AppearanceSeriesTable = NewObject<UAppearanceSeriesTable>(this);
	AttributeAllocRatioTable = NewObject<UAttributeAllocRatioTable>(this);
	AttributeAutoPlanTable = NewObject<UAttributeAutoPlanTable>(this);
	AttributeDimensionTable = NewObject<UAttributeDimensionTable>(this);
	AttributePoolTable = NewObject<UAttributePoolTable>(this);
	AttributeRuleTable = NewObject<UAttributeRuleTable>(this);
	BaseSceneTable = NewObject<UBaseSceneTable>(this);
	BattleProgressionRewardTable = NewObject<UBattleProgressionRewardTable>(this);
	BattleProgressionRuleTable = NewObject<UBattleProgressionRuleTable>(this);
	BuffTable = NewObject<UBuffTable>(this);
	CharacterAppearanceTable = NewObject<UCharacterAppearanceTable>(this);
	ClassTable = NewObject<UClassTable>(this);
	ConditionTable = NewObject<UConditionTable>(this);
	CooldownTable = NewObject<UCooldownTable>(this);
	CosmeticShowcaseTable = NewObject<UCosmeticShowcaseTable>(this);
	DungeonTable = NewObject<UDungeonTable>(this);
	EquipAffixPoolTable = NewObject<UEquipAffixPoolTable>(this);
	EquipAffixQualityTable = NewObject<UEquipAffixQualityTable>(this);
	EquipAffixRuleTable = NewObject<UEquipAffixRuleTable>(this);
	EquipArtifactTable = NewObject<UEquipArtifactTable>(this);
	EquipAttributeTable = NewObject<UEquipAttributeTable>(this);
	EquipAttributeCapTable = NewObject<UEquipAttributeCapTable>(this);
	EquipEnhanceTable = NewObject<UEquipEnhanceTable>(this);
	EquipGemTable = NewObject<UEquipGemTable>(this);
	EquipGemSocketTable = NewObject<UEquipGemSocketTable>(this);
	EquipSlotTable = NewObject<UEquipSlotTable>(this);
	EquipV1AffixTable = NewObject<UEquipV1AffixTable>(this);
	FestivalBeastActivityTable = NewObject<UFestivalBeastActivityTable>(this);
	FestivalBeastTierTable = NewObject<UFestivalBeastTierTable>(this);
	GlobalVariableTable = NewObject<UGlobalVariableTable>(this);
	GuildActivityTable = NewObject<UGuildActivityTable>(this);
	GuildDonateTable = NewObject<UGuildDonateTable>(this);
	GuildEmblemTable = NewObject<UGuildEmblemTable>(this);
	GuildLevelTable = NewObject<UGuildLevelTable>(this);
	GuildRuleTable = NewObject<UGuildRuleTable>(this);
	GuildShopTable = NewObject<UGuildShopTable>(this);
	GuildWarMilestoneTable = NewObject<UGuildWarMilestoneTable>(this);
	GuildWarRuleTable = NewObject<UGuildWarRuleTable>(this);
	ItemTable = NewObject<UItemTable>(this);
	JianghuRuleTable = NewObject<UJianghuRuleTable>(this);
	MessageLimiterTable = NewObject<UMessageLimiterTable>(this);
	MirrorTable = NewObject<UMirrorTable>(this);
	MissionTable = NewObject<UMissionTable>(this);
	MonsterTable = NewObject<UMonsterTable>(this);
	MysteryMerchantGoodsTable = NewObject<UMysteryMerchantGoodsTable>(this);
	MysteryMerchantRuleTable = NewObject<UMysteryMerchantRuleTable>(this);
	MysteryMerchantSpotTable = NewObject<UMysteryMerchantSpotTable>(this);
	PetTable = NewObject<UPetTable>(this);
	PetCosmeticTable = NewObject<UPetCosmeticTable>(this);
	PetEntryTable = NewObject<UPetEntryTable>(this);
	PetRuleTable = NewObject<UPetRuleTable>(this);
	PetTierTable = NewObject<UPetTierTable>(this);
	PlayModeTable = NewObject<UPlayModeTable>(this);
	PlayerLevelExpTable = NewObject<UPlayerLevelExpTable>(this);
	RankedPresetTable = NewObject<URankedPresetTable>(this);
	RankedRuleTable = NewObject<URankedRuleTable>(this);
	RewardTable = NewObject<URewardTable>(this);
	RewardedAdSlotTable = NewObject<URewardedAdSlotTable>(this);
	RoleNameRuleTable = NewObject<URoleNameRuleTable>(this);
	SeasonRuleTable = NewObject<USeasonRuleTable>(this);
	SeasonSealTable = NewObject<USeasonSealTable>(this);
	SkillTable = NewObject<USkillTable>(this);
	SkillPermissionTable = NewObject<USkillPermissionTable>(this);
	SkillScrollCraftTable = NewObject<USkillScrollCraftTable>(this);
	SkillVfxCosmeticTable = NewObject<USkillVfxCosmeticTable>(this);
	SpiritShopGoodsTable = NewObject<USpiritShopGoodsTable>(this);
	SpiritShopLimitGroupTable = NewObject<USpiritShopLimitGroupTable>(this);
	TestTable = NewObject<UTestTable>(this);
	TestMultiKeyTable = NewObject<UTestMultiKeyTable>(this);
	TournamentRewardTable = NewObject<UTournamentRewardTable>(this);
	TournamentRuleTable = NewObject<UTournamentRuleTable>(this);
	TravelPassSeasonTable = NewObject<UTravelPassSeasonTable>(this);
	TravelPassTierTable = NewObject<UTravelPassTierTable>(this);
	TrialJournalEntryTable = NewObject<UTrialJournalEntryTable>(this);
	TrialJournalMilestoneTable = NewObject<UTrialJournalMilestoneTable>(this);
	TrialJournalSealTable = NewObject<UTrialJournalSealTable>(this);
	UtilityExpandRuleTable = NewObject<UUtilityExpandRuleTable>(this);
	WorldTable = NewObject<UWorldTable>(this);
	WorldTideRuleTable = NewObject<UWorldTideRuleTable>(this);
	ZoneGroupTable = NewObject<UZoneGroupTable>(this);
}

void UConfigSubsystem::Deinitialize()
{
	ActivityScheduleTable = nullptr;
	ActivityVitalityRewardTable = nullptr;
	ActivityVitalityRuleTable = nullptr;
	ActorActionCombatStateTable = nullptr;
	ActorActionStateTable = nullptr;
	AfkPassRuleTable = nullptr;
	AppearanceRuleTable = nullptr;
	AppearanceSeriesTable = nullptr;
	AttributeAllocRatioTable = nullptr;
	AttributeAutoPlanTable = nullptr;
	AttributeDimensionTable = nullptr;
	AttributePoolTable = nullptr;
	AttributeRuleTable = nullptr;
	BaseSceneTable = nullptr;
	BattleProgressionRewardTable = nullptr;
	BattleProgressionRuleTable = nullptr;
	BuffTable = nullptr;
	CharacterAppearanceTable = nullptr;
	ClassTable = nullptr;
	ConditionTable = nullptr;
	CooldownTable = nullptr;
	CosmeticShowcaseTable = nullptr;
	DungeonTable = nullptr;
	EquipAffixPoolTable = nullptr;
	EquipAffixQualityTable = nullptr;
	EquipAffixRuleTable = nullptr;
	EquipArtifactTable = nullptr;
	EquipAttributeTable = nullptr;
	EquipAttributeCapTable = nullptr;
	EquipEnhanceTable = nullptr;
	EquipGemTable = nullptr;
	EquipGemSocketTable = nullptr;
	EquipSlotTable = nullptr;
	EquipV1AffixTable = nullptr;
	FestivalBeastActivityTable = nullptr;
	FestivalBeastTierTable = nullptr;
	GlobalVariableTable = nullptr;
	GuildActivityTable = nullptr;
	GuildDonateTable = nullptr;
	GuildEmblemTable = nullptr;
	GuildLevelTable = nullptr;
	GuildRuleTable = nullptr;
	GuildShopTable = nullptr;
	GuildWarMilestoneTable = nullptr;
	GuildWarRuleTable = nullptr;
	ItemTable = nullptr;
	JianghuRuleTable = nullptr;
	MessageLimiterTable = nullptr;
	MirrorTable = nullptr;
	MissionTable = nullptr;
	MonsterTable = nullptr;
	MysteryMerchantGoodsTable = nullptr;
	MysteryMerchantRuleTable = nullptr;
	MysteryMerchantSpotTable = nullptr;
	PetTable = nullptr;
	PetCosmeticTable = nullptr;
	PetEntryTable = nullptr;
	PetRuleTable = nullptr;
	PetTierTable = nullptr;
	PlayModeTable = nullptr;
	PlayerLevelExpTable = nullptr;
	RankedPresetTable = nullptr;
	RankedRuleTable = nullptr;
	RewardTable = nullptr;
	RewardedAdSlotTable = nullptr;
	RoleNameRuleTable = nullptr;
	SeasonRuleTable = nullptr;
	SeasonSealTable = nullptr;
	SkillTable = nullptr;
	SkillPermissionTable = nullptr;
	SkillScrollCraftTable = nullptr;
	SkillVfxCosmeticTable = nullptr;
	SpiritShopGoodsTable = nullptr;
	SpiritShopLimitGroupTable = nullptr;
	TestTable = nullptr;
	TestMultiKeyTable = nullptr;
	TournamentRewardTable = nullptr;
	TournamentRuleTable = nullptr;
	TravelPassSeasonTable = nullptr;
	TravelPassTierTable = nullptr;
	TrialJournalEntryTable = nullptr;
	TrialJournalMilestoneTable = nullptr;
	TrialJournalSealTable = nullptr;
	UtilityExpandRuleTable = nullptr;
	WorldTable = nullptr;
	WorldTideRuleTable = nullptr;
	ZoneGroupTable = nullptr;
	ConfigDir.Reset();
	LoadVersion = 0;
	bAllTablesCoherent = false;
	Super::Deinitialize();
}

TArray<FString> UConfigSubsystem::TableFileNames()
{
	return TArray<FString>{
		UActivityScheduleTable::FileName(),
		UActivityVitalityRewardTable::FileName(),
		UActivityVitalityRuleTable::FileName(),
		UActorActionCombatStateTable::FileName(),
		UActorActionStateTable::FileName(),
		UAfkPassRuleTable::FileName(),
		UAppearanceRuleTable::FileName(),
		UAppearanceSeriesTable::FileName(),
		UAttributeAllocRatioTable::FileName(),
		UAttributeAutoPlanTable::FileName(),
		UAttributeDimensionTable::FileName(),
		UAttributePoolTable::FileName(),
		UAttributeRuleTable::FileName(),
		UBaseSceneTable::FileName(),
		UBattleProgressionRewardTable::FileName(),
		UBattleProgressionRuleTable::FileName(),
		UBuffTable::FileName(),
		UCharacterAppearanceTable::FileName(),
		UClassTable::FileName(),
		UConditionTable::FileName(),
		UCooldownTable::FileName(),
		UCosmeticShowcaseTable::FileName(),
		UDungeonTable::FileName(),
		UEquipAffixPoolTable::FileName(),
		UEquipAffixQualityTable::FileName(),
		UEquipAffixRuleTable::FileName(),
		UEquipArtifactTable::FileName(),
		UEquipAttributeTable::FileName(),
		UEquipAttributeCapTable::FileName(),
		UEquipEnhanceTable::FileName(),
		UEquipGemTable::FileName(),
		UEquipGemSocketTable::FileName(),
		UEquipSlotTable::FileName(),
		UEquipV1AffixTable::FileName(),
		UFestivalBeastActivityTable::FileName(),
		UFestivalBeastTierTable::FileName(),
		UGlobalVariableTable::FileName(),
		UGuildActivityTable::FileName(),
		UGuildDonateTable::FileName(),
		UGuildEmblemTable::FileName(),
		UGuildLevelTable::FileName(),
		UGuildRuleTable::FileName(),
		UGuildShopTable::FileName(),
		UGuildWarMilestoneTable::FileName(),
		UGuildWarRuleTable::FileName(),
		UItemTable::FileName(),
		UJianghuRuleTable::FileName(),
		UMessageLimiterTable::FileName(),
		UMirrorTable::FileName(),
		UMissionTable::FileName(),
		UMonsterTable::FileName(),
		UMysteryMerchantGoodsTable::FileName(),
		UMysteryMerchantRuleTable::FileName(),
		UMysteryMerchantSpotTable::FileName(),
		UPetTable::FileName(),
		UPetCosmeticTable::FileName(),
		UPetEntryTable::FileName(),
		UPetRuleTable::FileName(),
		UPetTierTable::FileName(),
		UPlayModeTable::FileName(),
		UPlayerLevelExpTable::FileName(),
		URankedPresetTable::FileName(),
		URankedRuleTable::FileName(),
		URewardTable::FileName(),
		URewardedAdSlotTable::FileName(),
		URoleNameRuleTable::FileName(),
		USeasonRuleTable::FileName(),
		USeasonSealTable::FileName(),
		USkillTable::FileName(),
		USkillPermissionTable::FileName(),
		USkillScrollCraftTable::FileName(),
		USkillVfxCosmeticTable::FileName(),
		USpiritShopGoodsTable::FileName(),
		USpiritShopLimitGroupTable::FileName(),
		UTestTable::FileName(),
		UTestMultiKeyTable::FileName(),
		UTournamentRewardTable::FileName(),
		UTournamentRuleTable::FileName(),
		UTravelPassSeasonTable::FileName(),
		UTravelPassTierTable::FileName(),
		UTrialJournalEntryTable::FileName(),
		UTrialJournalMilestoneTable::FileName(),
		UTrialJournalSealTable::FileName(),
		UUtilityExpandRuleTable::FileName(),
		UWorldTable::FileName(),
		UWorldTideRuleTable::FileName(),
		UZoneGroupTable::FileName()
	};
}

bool UConfigSubsystem::LoadAll(const FString& InConfigDir)
{
	bool bAllOk = true;
	// 单张表的 Load 成功 == 那张表换了代(失败时它原封不动留在旧一代)。
	// LoadVersion 是失效通知,所以只要**有一张**换了代就得 +1 —— 见 ConfigSubsystem.h。
	bool bAnySwapped = false;
	FString Error;

	if (ActivityScheduleTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[ActivitySchedule] table manager was not created"));
		bAllOk = false;
	}
	else if (!ActivityScheduleTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (ActivityVitalityRewardTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[ActivityVitalityReward] table manager was not created"));
		bAllOk = false;
	}
	else if (!ActivityVitalityRewardTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (ActivityVitalityRuleTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[ActivityVitalityRule] table manager was not created"));
		bAllOk = false;
	}
	else if (!ActivityVitalityRuleTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (ActorActionCombatStateTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[ActorActionCombatState] table manager was not created"));
		bAllOk = false;
	}
	else if (!ActorActionCombatStateTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (ActorActionStateTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[ActorActionState] table manager was not created"));
		bAllOk = false;
	}
	else if (!ActorActionStateTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (AfkPassRuleTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[AfkPassRule] table manager was not created"));
		bAllOk = false;
	}
	else if (!AfkPassRuleTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (AppearanceRuleTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[AppearanceRule] table manager was not created"));
		bAllOk = false;
	}
	else if (!AppearanceRuleTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (AppearanceSeriesTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[AppearanceSeries] table manager was not created"));
		bAllOk = false;
	}
	else if (!AppearanceSeriesTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (AttributeAllocRatioTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[AttributeAllocRatio] table manager was not created"));
		bAllOk = false;
	}
	else if (!AttributeAllocRatioTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (AttributeAutoPlanTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[AttributeAutoPlan] table manager was not created"));
		bAllOk = false;
	}
	else if (!AttributeAutoPlanTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (AttributeDimensionTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[AttributeDimension] table manager was not created"));
		bAllOk = false;
	}
	else if (!AttributeDimensionTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (AttributePoolTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[AttributePool] table manager was not created"));
		bAllOk = false;
	}
	else if (!AttributePoolTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (AttributeRuleTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[AttributeRule] table manager was not created"));
		bAllOk = false;
	}
	else if (!AttributeRuleTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (BaseSceneTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[BaseScene] table manager was not created"));
		bAllOk = false;
	}
	else if (!BaseSceneTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (BattleProgressionRewardTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[BattleProgressionReward] table manager was not created"));
		bAllOk = false;
	}
	else if (!BattleProgressionRewardTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (BattleProgressionRuleTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[BattleProgressionRule] table manager was not created"));
		bAllOk = false;
	}
	else if (!BattleProgressionRuleTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (BuffTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[Buff] table manager was not created"));
		bAllOk = false;
	}
	else if (!BuffTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (CharacterAppearanceTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[CharacterAppearance] table manager was not created"));
		bAllOk = false;
	}
	else if (!CharacterAppearanceTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (ClassTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[Class] table manager was not created"));
		bAllOk = false;
	}
	else if (!ClassTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (ConditionTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[Condition] table manager was not created"));
		bAllOk = false;
	}
	else if (!ConditionTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (CooldownTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[Cooldown] table manager was not created"));
		bAllOk = false;
	}
	else if (!CooldownTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (CosmeticShowcaseTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[CosmeticShowcase] table manager was not created"));
		bAllOk = false;
	}
	else if (!CosmeticShowcaseTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (DungeonTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[Dungeon] table manager was not created"));
		bAllOk = false;
	}
	else if (!DungeonTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (EquipAffixPoolTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[EquipAffixPool] table manager was not created"));
		bAllOk = false;
	}
	else if (!EquipAffixPoolTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (EquipAffixQualityTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[EquipAffixQuality] table manager was not created"));
		bAllOk = false;
	}
	else if (!EquipAffixQualityTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (EquipAffixRuleTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[EquipAffixRule] table manager was not created"));
		bAllOk = false;
	}
	else if (!EquipAffixRuleTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (EquipArtifactTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[EquipArtifact] table manager was not created"));
		bAllOk = false;
	}
	else if (!EquipArtifactTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (EquipAttributeTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[EquipAttribute] table manager was not created"));
		bAllOk = false;
	}
	else if (!EquipAttributeTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (EquipAttributeCapTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[EquipAttributeCap] table manager was not created"));
		bAllOk = false;
	}
	else if (!EquipAttributeCapTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (EquipEnhanceTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[EquipEnhance] table manager was not created"));
		bAllOk = false;
	}
	else if (!EquipEnhanceTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (EquipGemTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[EquipGem] table manager was not created"));
		bAllOk = false;
	}
	else if (!EquipGemTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (EquipGemSocketTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[EquipGemSocket] table manager was not created"));
		bAllOk = false;
	}
	else if (!EquipGemSocketTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (EquipSlotTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[EquipSlot] table manager was not created"));
		bAllOk = false;
	}
	else if (!EquipSlotTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (EquipV1AffixTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[EquipV1Affix] table manager was not created"));
		bAllOk = false;
	}
	else if (!EquipV1AffixTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (FestivalBeastActivityTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[FestivalBeastActivity] table manager was not created"));
		bAllOk = false;
	}
	else if (!FestivalBeastActivityTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (FestivalBeastTierTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[FestivalBeastTier] table manager was not created"));
		bAllOk = false;
	}
	else if (!FestivalBeastTierTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (GlobalVariableTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[GlobalVariable] table manager was not created"));
		bAllOk = false;
	}
	else if (!GlobalVariableTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (GuildActivityTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[GuildActivity] table manager was not created"));
		bAllOk = false;
	}
	else if (!GuildActivityTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (GuildDonateTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[GuildDonate] table manager was not created"));
		bAllOk = false;
	}
	else if (!GuildDonateTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (GuildEmblemTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[GuildEmblem] table manager was not created"));
		bAllOk = false;
	}
	else if (!GuildEmblemTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (GuildLevelTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[GuildLevel] table manager was not created"));
		bAllOk = false;
	}
	else if (!GuildLevelTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (GuildRuleTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[GuildRule] table manager was not created"));
		bAllOk = false;
	}
	else if (!GuildRuleTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (GuildShopTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[GuildShop] table manager was not created"));
		bAllOk = false;
	}
	else if (!GuildShopTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (GuildWarMilestoneTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[GuildWarMilestone] table manager was not created"));
		bAllOk = false;
	}
	else if (!GuildWarMilestoneTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (GuildWarRuleTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[GuildWarRule] table manager was not created"));
		bAllOk = false;
	}
	else if (!GuildWarRuleTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (ItemTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[Item] table manager was not created"));
		bAllOk = false;
	}
	else if (!ItemTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (JianghuRuleTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[JianghuRule] table manager was not created"));
		bAllOk = false;
	}
	else if (!JianghuRuleTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (MessageLimiterTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[MessageLimiter] table manager was not created"));
		bAllOk = false;
	}
	else if (!MessageLimiterTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (MirrorTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[Mirror] table manager was not created"));
		bAllOk = false;
	}
	else if (!MirrorTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (MissionTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[Mission] table manager was not created"));
		bAllOk = false;
	}
	else if (!MissionTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (MonsterTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[Monster] table manager was not created"));
		bAllOk = false;
	}
	else if (!MonsterTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (MysteryMerchantGoodsTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[MysteryMerchantGoods] table manager was not created"));
		bAllOk = false;
	}
	else if (!MysteryMerchantGoodsTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (MysteryMerchantRuleTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[MysteryMerchantRule] table manager was not created"));
		bAllOk = false;
	}
	else if (!MysteryMerchantRuleTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (MysteryMerchantSpotTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[MysteryMerchantSpot] table manager was not created"));
		bAllOk = false;
	}
	else if (!MysteryMerchantSpotTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (PetTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[Pet] table manager was not created"));
		bAllOk = false;
	}
	else if (!PetTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (PetCosmeticTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[PetCosmetic] table manager was not created"));
		bAllOk = false;
	}
	else if (!PetCosmeticTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (PetEntryTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[PetEntry] table manager was not created"));
		bAllOk = false;
	}
	else if (!PetEntryTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (PetRuleTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[PetRule] table manager was not created"));
		bAllOk = false;
	}
	else if (!PetRuleTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (PetTierTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[PetTier] table manager was not created"));
		bAllOk = false;
	}
	else if (!PetTierTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (PlayModeTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[PlayMode] table manager was not created"));
		bAllOk = false;
	}
	else if (!PlayModeTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (PlayerLevelExpTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[PlayerLevelExp] table manager was not created"));
		bAllOk = false;
	}
	else if (!PlayerLevelExpTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (RankedPresetTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[RankedPreset] table manager was not created"));
		bAllOk = false;
	}
	else if (!RankedPresetTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (RankedRuleTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[RankedRule] table manager was not created"));
		bAllOk = false;
	}
	else if (!RankedRuleTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (RewardTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[Reward] table manager was not created"));
		bAllOk = false;
	}
	else if (!RewardTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (RewardedAdSlotTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[RewardedAdSlot] table manager was not created"));
		bAllOk = false;
	}
	else if (!RewardedAdSlotTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (RoleNameRuleTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[RoleNameRule] table manager was not created"));
		bAllOk = false;
	}
	else if (!RoleNameRuleTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (SeasonRuleTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[SeasonRule] table manager was not created"));
		bAllOk = false;
	}
	else if (!SeasonRuleTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (SeasonSealTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[SeasonSeal] table manager was not created"));
		bAllOk = false;
	}
	else if (!SeasonSealTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (SkillTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[Skill] table manager was not created"));
		bAllOk = false;
	}
	else if (!SkillTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (SkillPermissionTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[SkillPermission] table manager was not created"));
		bAllOk = false;
	}
	else if (!SkillPermissionTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (SkillScrollCraftTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[SkillScrollCraft] table manager was not created"));
		bAllOk = false;
	}
	else if (!SkillScrollCraftTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (SkillVfxCosmeticTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[SkillVfxCosmetic] table manager was not created"));
		bAllOk = false;
	}
	else if (!SkillVfxCosmeticTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (SpiritShopGoodsTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[SpiritShopGoods] table manager was not created"));
		bAllOk = false;
	}
	else if (!SpiritShopGoodsTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (SpiritShopLimitGroupTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[SpiritShopLimitGroup] table manager was not created"));
		bAllOk = false;
	}
	else if (!SpiritShopLimitGroupTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (TestTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[Test] table manager was not created"));
		bAllOk = false;
	}
	else if (!TestTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (TestMultiKeyTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[TestMultiKey] table manager was not created"));
		bAllOk = false;
	}
	else if (!TestMultiKeyTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (TournamentRewardTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[TournamentReward] table manager was not created"));
		bAllOk = false;
	}
	else if (!TournamentRewardTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (TournamentRuleTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[TournamentRule] table manager was not created"));
		bAllOk = false;
	}
	else if (!TournamentRuleTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (TravelPassSeasonTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[TravelPassSeason] table manager was not created"));
		bAllOk = false;
	}
	else if (!TravelPassSeasonTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (TravelPassTierTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[TravelPassTier] table manager was not created"));
		bAllOk = false;
	}
	else if (!TravelPassTierTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (TrialJournalEntryTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[TrialJournalEntry] table manager was not created"));
		bAllOk = false;
	}
	else if (!TrialJournalEntryTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (TrialJournalMilestoneTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[TrialJournalMilestone] table manager was not created"));
		bAllOk = false;
	}
	else if (!TrialJournalMilestoneTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (TrialJournalSealTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[TrialJournalSeal] table manager was not created"));
		bAllOk = false;
	}
	else if (!TrialJournalSealTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (UtilityExpandRuleTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[UtilityExpandRule] table manager was not created"));
		bAllOk = false;
	}
	else if (!UtilityExpandRuleTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (WorldTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[World] table manager was not created"));
		bAllOk = false;
	}
	else if (!WorldTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (WorldTideRuleTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[WorldTideRule] table manager was not created"));
		bAllOk = false;
	}
	else if (!WorldTideRuleTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	if (ZoneGroupTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[ZoneGroup] table manager was not created"));
		bAllOk = false;
	}
	else if (!ZoneGroupTable->LoadFromDir(InConfigDir, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}

	ConfigDir = InConfigDir;
	bAllTablesCoherent = bAllOk;
	if (bAnySwapped)
	{
		++LoadVersion;
	}
	if (bAllOk)
	{
		UE_LOG(LogConfigTable, Log, TEXT("Loaded all %d config tables (generation %d): %s"), TableCount, LoadVersion, *InConfigDir);
	}
	else if (bAnySwapped)
	{
		// 失败的表留在旧一代 —— 这里是「部分新、部分旧」,不是一个一致的截面。
		// LoadVersion 照样 +1:混代恰恰是缓存最需要被通知的情形。
		UE_LOG(LogConfigTable, Error,
			TEXT("Some config tables failed to load; the table set now mixes generations (LoadVersion is now %d): %s"), LoadVersion, *InConfigDir);
	}
	else
	{
		// 一张都没换代:没有任何东西过期,版本号不动。
		UE_LOG(LogConfigTable, Error, TEXT("Every config table failed to load; the table set is unchanged (still generation %d): %s"), LoadVersion, *InConfigDir);
	}
	return bAllOk;
}

bool UConfigSubsystem::LoadAllWithProvider(TFunctionRef<bool(const TCHAR*, FString&)> TextProvider)
{
	bool bAllOk = true;
	bool bAnySwapped = false;
	FString Error;
	FString JsonText;

	JsonText.Reset();
	if (ActivityScheduleTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[ActivitySchedule] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UActivityScheduleTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[ActivitySchedule] the text provider did not return %s"), UActivityScheduleTable::FileName());
		bAllOk = false;
	}
	else if (!ActivityScheduleTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (ActivityVitalityRewardTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[ActivityVitalityReward] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UActivityVitalityRewardTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[ActivityVitalityReward] the text provider did not return %s"), UActivityVitalityRewardTable::FileName());
		bAllOk = false;
	}
	else if (!ActivityVitalityRewardTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (ActivityVitalityRuleTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[ActivityVitalityRule] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UActivityVitalityRuleTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[ActivityVitalityRule] the text provider did not return %s"), UActivityVitalityRuleTable::FileName());
		bAllOk = false;
	}
	else if (!ActivityVitalityRuleTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (ActorActionCombatStateTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[ActorActionCombatState] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UActorActionCombatStateTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[ActorActionCombatState] the text provider did not return %s"), UActorActionCombatStateTable::FileName());
		bAllOk = false;
	}
	else if (!ActorActionCombatStateTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (ActorActionStateTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[ActorActionState] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UActorActionStateTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[ActorActionState] the text provider did not return %s"), UActorActionStateTable::FileName());
		bAllOk = false;
	}
	else if (!ActorActionStateTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (AfkPassRuleTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[AfkPassRule] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UAfkPassRuleTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[AfkPassRule] the text provider did not return %s"), UAfkPassRuleTable::FileName());
		bAllOk = false;
	}
	else if (!AfkPassRuleTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (AppearanceRuleTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[AppearanceRule] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UAppearanceRuleTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[AppearanceRule] the text provider did not return %s"), UAppearanceRuleTable::FileName());
		bAllOk = false;
	}
	else if (!AppearanceRuleTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (AppearanceSeriesTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[AppearanceSeries] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UAppearanceSeriesTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[AppearanceSeries] the text provider did not return %s"), UAppearanceSeriesTable::FileName());
		bAllOk = false;
	}
	else if (!AppearanceSeriesTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (AttributeAllocRatioTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[AttributeAllocRatio] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UAttributeAllocRatioTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[AttributeAllocRatio] the text provider did not return %s"), UAttributeAllocRatioTable::FileName());
		bAllOk = false;
	}
	else if (!AttributeAllocRatioTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (AttributeAutoPlanTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[AttributeAutoPlan] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UAttributeAutoPlanTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[AttributeAutoPlan] the text provider did not return %s"), UAttributeAutoPlanTable::FileName());
		bAllOk = false;
	}
	else if (!AttributeAutoPlanTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (AttributeDimensionTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[AttributeDimension] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UAttributeDimensionTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[AttributeDimension] the text provider did not return %s"), UAttributeDimensionTable::FileName());
		bAllOk = false;
	}
	else if (!AttributeDimensionTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (AttributePoolTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[AttributePool] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UAttributePoolTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[AttributePool] the text provider did not return %s"), UAttributePoolTable::FileName());
		bAllOk = false;
	}
	else if (!AttributePoolTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (AttributeRuleTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[AttributeRule] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UAttributeRuleTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[AttributeRule] the text provider did not return %s"), UAttributeRuleTable::FileName());
		bAllOk = false;
	}
	else if (!AttributeRuleTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (BaseSceneTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[BaseScene] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UBaseSceneTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[BaseScene] the text provider did not return %s"), UBaseSceneTable::FileName());
		bAllOk = false;
	}
	else if (!BaseSceneTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (BattleProgressionRewardTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[BattleProgressionReward] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UBattleProgressionRewardTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[BattleProgressionReward] the text provider did not return %s"), UBattleProgressionRewardTable::FileName());
		bAllOk = false;
	}
	else if (!BattleProgressionRewardTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (BattleProgressionRuleTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[BattleProgressionRule] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UBattleProgressionRuleTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[BattleProgressionRule] the text provider did not return %s"), UBattleProgressionRuleTable::FileName());
		bAllOk = false;
	}
	else if (!BattleProgressionRuleTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (BuffTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[Buff] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UBuffTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[Buff] the text provider did not return %s"), UBuffTable::FileName());
		bAllOk = false;
	}
	else if (!BuffTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (CharacterAppearanceTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[CharacterAppearance] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UCharacterAppearanceTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[CharacterAppearance] the text provider did not return %s"), UCharacterAppearanceTable::FileName());
		bAllOk = false;
	}
	else if (!CharacterAppearanceTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (ClassTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[Class] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UClassTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[Class] the text provider did not return %s"), UClassTable::FileName());
		bAllOk = false;
	}
	else if (!ClassTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (ConditionTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[Condition] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UConditionTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[Condition] the text provider did not return %s"), UConditionTable::FileName());
		bAllOk = false;
	}
	else if (!ConditionTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (CooldownTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[Cooldown] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UCooldownTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[Cooldown] the text provider did not return %s"), UCooldownTable::FileName());
		bAllOk = false;
	}
	else if (!CooldownTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (CosmeticShowcaseTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[CosmeticShowcase] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UCosmeticShowcaseTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[CosmeticShowcase] the text provider did not return %s"), UCosmeticShowcaseTable::FileName());
		bAllOk = false;
	}
	else if (!CosmeticShowcaseTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (DungeonTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[Dungeon] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UDungeonTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[Dungeon] the text provider did not return %s"), UDungeonTable::FileName());
		bAllOk = false;
	}
	else if (!DungeonTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (EquipAffixPoolTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[EquipAffixPool] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UEquipAffixPoolTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[EquipAffixPool] the text provider did not return %s"), UEquipAffixPoolTable::FileName());
		bAllOk = false;
	}
	else if (!EquipAffixPoolTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (EquipAffixQualityTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[EquipAffixQuality] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UEquipAffixQualityTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[EquipAffixQuality] the text provider did not return %s"), UEquipAffixQualityTable::FileName());
		bAllOk = false;
	}
	else if (!EquipAffixQualityTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (EquipAffixRuleTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[EquipAffixRule] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UEquipAffixRuleTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[EquipAffixRule] the text provider did not return %s"), UEquipAffixRuleTable::FileName());
		bAllOk = false;
	}
	else if (!EquipAffixRuleTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (EquipArtifactTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[EquipArtifact] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UEquipArtifactTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[EquipArtifact] the text provider did not return %s"), UEquipArtifactTable::FileName());
		bAllOk = false;
	}
	else if (!EquipArtifactTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (EquipAttributeTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[EquipAttribute] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UEquipAttributeTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[EquipAttribute] the text provider did not return %s"), UEquipAttributeTable::FileName());
		bAllOk = false;
	}
	else if (!EquipAttributeTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (EquipAttributeCapTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[EquipAttributeCap] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UEquipAttributeCapTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[EquipAttributeCap] the text provider did not return %s"), UEquipAttributeCapTable::FileName());
		bAllOk = false;
	}
	else if (!EquipAttributeCapTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (EquipEnhanceTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[EquipEnhance] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UEquipEnhanceTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[EquipEnhance] the text provider did not return %s"), UEquipEnhanceTable::FileName());
		bAllOk = false;
	}
	else if (!EquipEnhanceTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (EquipGemTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[EquipGem] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UEquipGemTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[EquipGem] the text provider did not return %s"), UEquipGemTable::FileName());
		bAllOk = false;
	}
	else if (!EquipGemTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (EquipGemSocketTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[EquipGemSocket] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UEquipGemSocketTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[EquipGemSocket] the text provider did not return %s"), UEquipGemSocketTable::FileName());
		bAllOk = false;
	}
	else if (!EquipGemSocketTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (EquipSlotTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[EquipSlot] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UEquipSlotTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[EquipSlot] the text provider did not return %s"), UEquipSlotTable::FileName());
		bAllOk = false;
	}
	else if (!EquipSlotTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (EquipV1AffixTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[EquipV1Affix] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UEquipV1AffixTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[EquipV1Affix] the text provider did not return %s"), UEquipV1AffixTable::FileName());
		bAllOk = false;
	}
	else if (!EquipV1AffixTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (FestivalBeastActivityTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[FestivalBeastActivity] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UFestivalBeastActivityTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[FestivalBeastActivity] the text provider did not return %s"), UFestivalBeastActivityTable::FileName());
		bAllOk = false;
	}
	else if (!FestivalBeastActivityTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (FestivalBeastTierTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[FestivalBeastTier] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UFestivalBeastTierTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[FestivalBeastTier] the text provider did not return %s"), UFestivalBeastTierTable::FileName());
		bAllOk = false;
	}
	else if (!FestivalBeastTierTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (GlobalVariableTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[GlobalVariable] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UGlobalVariableTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[GlobalVariable] the text provider did not return %s"), UGlobalVariableTable::FileName());
		bAllOk = false;
	}
	else if (!GlobalVariableTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (GuildActivityTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[GuildActivity] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UGuildActivityTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[GuildActivity] the text provider did not return %s"), UGuildActivityTable::FileName());
		bAllOk = false;
	}
	else if (!GuildActivityTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (GuildDonateTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[GuildDonate] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UGuildDonateTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[GuildDonate] the text provider did not return %s"), UGuildDonateTable::FileName());
		bAllOk = false;
	}
	else if (!GuildDonateTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (GuildEmblemTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[GuildEmblem] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UGuildEmblemTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[GuildEmblem] the text provider did not return %s"), UGuildEmblemTable::FileName());
		bAllOk = false;
	}
	else if (!GuildEmblemTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (GuildLevelTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[GuildLevel] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UGuildLevelTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[GuildLevel] the text provider did not return %s"), UGuildLevelTable::FileName());
		bAllOk = false;
	}
	else if (!GuildLevelTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (GuildRuleTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[GuildRule] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UGuildRuleTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[GuildRule] the text provider did not return %s"), UGuildRuleTable::FileName());
		bAllOk = false;
	}
	else if (!GuildRuleTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (GuildShopTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[GuildShop] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UGuildShopTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[GuildShop] the text provider did not return %s"), UGuildShopTable::FileName());
		bAllOk = false;
	}
	else if (!GuildShopTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (GuildWarMilestoneTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[GuildWarMilestone] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UGuildWarMilestoneTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[GuildWarMilestone] the text provider did not return %s"), UGuildWarMilestoneTable::FileName());
		bAllOk = false;
	}
	else if (!GuildWarMilestoneTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (GuildWarRuleTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[GuildWarRule] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UGuildWarRuleTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[GuildWarRule] the text provider did not return %s"), UGuildWarRuleTable::FileName());
		bAllOk = false;
	}
	else if (!GuildWarRuleTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (ItemTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[Item] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UItemTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[Item] the text provider did not return %s"), UItemTable::FileName());
		bAllOk = false;
	}
	else if (!ItemTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (JianghuRuleTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[JianghuRule] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UJianghuRuleTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[JianghuRule] the text provider did not return %s"), UJianghuRuleTable::FileName());
		bAllOk = false;
	}
	else if (!JianghuRuleTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (MessageLimiterTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[MessageLimiter] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UMessageLimiterTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[MessageLimiter] the text provider did not return %s"), UMessageLimiterTable::FileName());
		bAllOk = false;
	}
	else if (!MessageLimiterTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (MirrorTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[Mirror] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UMirrorTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[Mirror] the text provider did not return %s"), UMirrorTable::FileName());
		bAllOk = false;
	}
	else if (!MirrorTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (MissionTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[Mission] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UMissionTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[Mission] the text provider did not return %s"), UMissionTable::FileName());
		bAllOk = false;
	}
	else if (!MissionTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (MonsterTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[Monster] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UMonsterTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[Monster] the text provider did not return %s"), UMonsterTable::FileName());
		bAllOk = false;
	}
	else if (!MonsterTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (MysteryMerchantGoodsTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[MysteryMerchantGoods] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UMysteryMerchantGoodsTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[MysteryMerchantGoods] the text provider did not return %s"), UMysteryMerchantGoodsTable::FileName());
		bAllOk = false;
	}
	else if (!MysteryMerchantGoodsTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (MysteryMerchantRuleTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[MysteryMerchantRule] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UMysteryMerchantRuleTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[MysteryMerchantRule] the text provider did not return %s"), UMysteryMerchantRuleTable::FileName());
		bAllOk = false;
	}
	else if (!MysteryMerchantRuleTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (MysteryMerchantSpotTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[MysteryMerchantSpot] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UMysteryMerchantSpotTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[MysteryMerchantSpot] the text provider did not return %s"), UMysteryMerchantSpotTable::FileName());
		bAllOk = false;
	}
	else if (!MysteryMerchantSpotTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (PetTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[Pet] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UPetTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[Pet] the text provider did not return %s"), UPetTable::FileName());
		bAllOk = false;
	}
	else if (!PetTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (PetCosmeticTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[PetCosmetic] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UPetCosmeticTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[PetCosmetic] the text provider did not return %s"), UPetCosmeticTable::FileName());
		bAllOk = false;
	}
	else if (!PetCosmeticTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (PetEntryTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[PetEntry] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UPetEntryTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[PetEntry] the text provider did not return %s"), UPetEntryTable::FileName());
		bAllOk = false;
	}
	else if (!PetEntryTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (PetRuleTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[PetRule] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UPetRuleTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[PetRule] the text provider did not return %s"), UPetRuleTable::FileName());
		bAllOk = false;
	}
	else if (!PetRuleTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (PetTierTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[PetTier] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UPetTierTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[PetTier] the text provider did not return %s"), UPetTierTable::FileName());
		bAllOk = false;
	}
	else if (!PetTierTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (PlayModeTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[PlayMode] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UPlayModeTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[PlayMode] the text provider did not return %s"), UPlayModeTable::FileName());
		bAllOk = false;
	}
	else if (!PlayModeTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (PlayerLevelExpTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[PlayerLevelExp] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UPlayerLevelExpTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[PlayerLevelExp] the text provider did not return %s"), UPlayerLevelExpTable::FileName());
		bAllOk = false;
	}
	else if (!PlayerLevelExpTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (RankedPresetTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[RankedPreset] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(URankedPresetTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[RankedPreset] the text provider did not return %s"), URankedPresetTable::FileName());
		bAllOk = false;
	}
	else if (!RankedPresetTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (RankedRuleTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[RankedRule] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(URankedRuleTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[RankedRule] the text provider did not return %s"), URankedRuleTable::FileName());
		bAllOk = false;
	}
	else if (!RankedRuleTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (RewardTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[Reward] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(URewardTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[Reward] the text provider did not return %s"), URewardTable::FileName());
		bAllOk = false;
	}
	else if (!RewardTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (RewardedAdSlotTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[RewardedAdSlot] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(URewardedAdSlotTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[RewardedAdSlot] the text provider did not return %s"), URewardedAdSlotTable::FileName());
		bAllOk = false;
	}
	else if (!RewardedAdSlotTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (RoleNameRuleTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[RoleNameRule] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(URoleNameRuleTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[RoleNameRule] the text provider did not return %s"), URoleNameRuleTable::FileName());
		bAllOk = false;
	}
	else if (!RoleNameRuleTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (SeasonRuleTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[SeasonRule] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(USeasonRuleTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[SeasonRule] the text provider did not return %s"), USeasonRuleTable::FileName());
		bAllOk = false;
	}
	else if (!SeasonRuleTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (SeasonSealTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[SeasonSeal] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(USeasonSealTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[SeasonSeal] the text provider did not return %s"), USeasonSealTable::FileName());
		bAllOk = false;
	}
	else if (!SeasonSealTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (SkillTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[Skill] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(USkillTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[Skill] the text provider did not return %s"), USkillTable::FileName());
		bAllOk = false;
	}
	else if (!SkillTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (SkillPermissionTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[SkillPermission] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(USkillPermissionTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[SkillPermission] the text provider did not return %s"), USkillPermissionTable::FileName());
		bAllOk = false;
	}
	else if (!SkillPermissionTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (SkillScrollCraftTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[SkillScrollCraft] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(USkillScrollCraftTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[SkillScrollCraft] the text provider did not return %s"), USkillScrollCraftTable::FileName());
		bAllOk = false;
	}
	else if (!SkillScrollCraftTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (SkillVfxCosmeticTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[SkillVfxCosmetic] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(USkillVfxCosmeticTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[SkillVfxCosmetic] the text provider did not return %s"), USkillVfxCosmeticTable::FileName());
		bAllOk = false;
	}
	else if (!SkillVfxCosmeticTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (SpiritShopGoodsTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[SpiritShopGoods] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(USpiritShopGoodsTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[SpiritShopGoods] the text provider did not return %s"), USpiritShopGoodsTable::FileName());
		bAllOk = false;
	}
	else if (!SpiritShopGoodsTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (SpiritShopLimitGroupTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[SpiritShopLimitGroup] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(USpiritShopLimitGroupTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[SpiritShopLimitGroup] the text provider did not return %s"), USpiritShopLimitGroupTable::FileName());
		bAllOk = false;
	}
	else if (!SpiritShopLimitGroupTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (TestTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[Test] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UTestTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[Test] the text provider did not return %s"), UTestTable::FileName());
		bAllOk = false;
	}
	else if (!TestTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (TestMultiKeyTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[TestMultiKey] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UTestMultiKeyTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[TestMultiKey] the text provider did not return %s"), UTestMultiKeyTable::FileName());
		bAllOk = false;
	}
	else if (!TestMultiKeyTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (TournamentRewardTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[TournamentReward] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UTournamentRewardTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[TournamentReward] the text provider did not return %s"), UTournamentRewardTable::FileName());
		bAllOk = false;
	}
	else if (!TournamentRewardTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (TournamentRuleTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[TournamentRule] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UTournamentRuleTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[TournamentRule] the text provider did not return %s"), UTournamentRuleTable::FileName());
		bAllOk = false;
	}
	else if (!TournamentRuleTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (TravelPassSeasonTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[TravelPassSeason] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UTravelPassSeasonTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[TravelPassSeason] the text provider did not return %s"), UTravelPassSeasonTable::FileName());
		bAllOk = false;
	}
	else if (!TravelPassSeasonTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (TravelPassTierTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[TravelPassTier] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UTravelPassTierTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[TravelPassTier] the text provider did not return %s"), UTravelPassTierTable::FileName());
		bAllOk = false;
	}
	else if (!TravelPassTierTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (TrialJournalEntryTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[TrialJournalEntry] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UTrialJournalEntryTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[TrialJournalEntry] the text provider did not return %s"), UTrialJournalEntryTable::FileName());
		bAllOk = false;
	}
	else if (!TrialJournalEntryTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (TrialJournalMilestoneTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[TrialJournalMilestone] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UTrialJournalMilestoneTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[TrialJournalMilestone] the text provider did not return %s"), UTrialJournalMilestoneTable::FileName());
		bAllOk = false;
	}
	else if (!TrialJournalMilestoneTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (TrialJournalSealTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[TrialJournalSeal] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UTrialJournalSealTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[TrialJournalSeal] the text provider did not return %s"), UTrialJournalSealTable::FileName());
		bAllOk = false;
	}
	else if (!TrialJournalSealTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (UtilityExpandRuleTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[UtilityExpandRule] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UUtilityExpandRuleTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[UtilityExpandRule] the text provider did not return %s"), UUtilityExpandRuleTable::FileName());
		bAllOk = false;
	}
	else if (!UtilityExpandRuleTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (WorldTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[World] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UWorldTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[World] the text provider did not return %s"), UWorldTable::FileName());
		bAllOk = false;
	}
	else if (!WorldTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (WorldTideRuleTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[WorldTideRule] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UWorldTideRuleTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[WorldTideRule] the text provider did not return %s"), UWorldTideRuleTable::FileName());
		bAllOk = false;
	}
	else if (!WorldTideRuleTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}
	JsonText.Reset();
	if (ZoneGroupTable == nullptr)
	{
		UE_LOG(LogConfigTable, Error, TEXT("[ZoneGroup] table manager was not created"));
		bAllOk = false;
	}
	else if (!TextProvider(UZoneGroupTable::FileName(), JsonText))
	{
		UE_LOG(LogConfigTable, Error, TEXT("[ZoneGroup] the text provider did not return %s"), UZoneGroupTable::FileName());
		bAllOk = false;
	}
	else if (!ZoneGroupTable->LoadFromJson(JsonText, Error))
	{
		UE_LOG(LogConfigTable, Error, TEXT("%s"), *Error);
		bAllOk = false;
	}
	else
	{
		bAnySwapped = true;
	}

	ConfigDir.Reset();
	bAllTablesCoherent = bAllOk;
	if (bAnySwapped)
	{
		++LoadVersion;
	}
	if (bAllOk)
	{
		UE_LOG(LogConfigTable, Log, TEXT("Loaded all %d config tables (generation %d, provider)"), TableCount, LoadVersion);
	}
	else if (bAnySwapped)
	{
		UE_LOG(LogConfigTable, Error,
			TEXT("Some config tables failed to load; the table set now mixes generations (LoadVersion is now %d, provider)"), LoadVersion);
	}
	else
	{
		UE_LOG(LogConfigTable, Error, TEXT("Every config table failed to load; the table set is unchanged (still generation %d, provider)"), LoadVersion);
	}
	return bAllOk;
}

bool UConfigSubsystem::ReloadAll()
{
	if (ConfigDir.IsEmpty())
	{
		UE_LOG(LogConfigTable, Warning, TEXT("ReloadAll has no directory to reload from: the last load was not LoadAll(ConfigDir)"));
		return false;
	}
	// 拷一份再传:LoadAll 会写回 ConfigDir,直接把成员按 const& 传进去是自赋值。
	const FString Dir = ConfigDir;
	return LoadAll(Dir);
}
