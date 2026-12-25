#include "player_attribute.h"
#include "player_support_effects.h"
#include "engine/core/type_define/player_guid_comp.h"

#include <algorithm>
#include <cmath>
#include <limits>
#include <utility>
#include <vector>

#include <muduo/base/Logging.h>

#include "engine/core/time/system/time.h"
#include "services/scene/player/system/player_lifecycle.h"
#include "network/client_message_sender.h"
#include "thread_context/ecs_context.h"

#include "actor/attribute/constants/actor_state_attribute_calculator_constants.h"
#include "actor/attribute/system/actor_attribute_calculator.h"
#include "battle/system/player_battle.h"
#include "modules/bag/comp/player_bags_comp.h"
#include "modules/currency/constants/currency.h"
#include "modules/currency/system/currency_system.h"
#include "player/comp/player_frozen_comp.h"
#include "player/system/afk_pass.h"
#include "player/system/afk_pass_rules.h"
#include "player/system/attribute_allocation_rules.h"
#include "player/system/equip_attribute_rules.h"
#include "player/system/player_equip.h"
#include "player/system/player_equipment_v1.h"
#include "proto/common/component/equipment_effects.pb.h"
#include "player/system/player_level_rules.h"
#include "player/system/player_mutability.h"
#include "player/system/player_pet.h"
#include "player/system/player_skill.h"
#include "player/system/player_mission.h"
#include "modules/mission/mission_events.h"
#include "modules/condition/condition_type.h"

#include "rpc/service_metadata/player_attribute_service_metadata.h"
#include "table/code/attributeallocratio_table.h"
#include "table/code/attributeautoplan_table.h"
#include "table/code/attributedimension_table.h"
#include "table/code/attributepool_table.h"
#include "table/code/attributerule_table.h"
#include "table/code/battleprogressionreward_table.h"
#include "table/code/battleprogressionrule_table.h"
#include "table/code/class_table.h"
#include "table/code/playerlevelexp_table.h"
#include "localization/server_text_ids.h"
#include "player/system/scheme_name_rules.h"
#include "table/proto/tip/attribute_error_tip.pb.h"
#include "table/proto/tip/common_error_tip.pb.h"
#include "table/proto/tip/skill_error_tip.pb.h"

#include "proto/common/component/actor_attribute_state_comp.pb.h"
#include "proto/common/component/actor_comp.pb.h"
#include "proto/common/component/player_attribute_comp.pb.h"
#include "proto/common/component/player_comp.pb.h"
#include "proto/scene/player_attribute.pb.h"

namespace {

using attributerules::AllocError;
using attributerules::PoolRule;

constexpr uint32_t kDefaultSchemeId = 1;

std::string DefaultSchemeName(uint32_t ordinal) {
	return schemename::DefaultSchemeName(ordinal);
}


// 玩法读的生效等级:存储等级经 playerlevel::CappedLevel(0 按 1、超上限按上限),存储值本身不改。
// 总点数、面板等级、自然成长、洗点免费线都读它。调用方均已过 CheckAttributeInputs。
uint32_t PlayerLevel(entt::entity player) {
	return playerlevel::CappedLevel(tlsEcs.actorRegistry.get<LevelComp>(player).level());
}

// 调用方均已过 CheckAttributeInputs。
uint32_t PlayerClassId(entt::entity player) {
	return tlsEcs.actorRegistry.get<PlayerUint32Comp>(player).class_();
}

const ClassTable* ResolveClassRow(entt::entity player) {
	// class_id 打通前全职业同首行(与 player_database_loader.cpp 的初始属性口径一致)
	const auto classId = PlayerClassId(player);
	if (classId != 0) {
		if (const auto [row, err] = ClassTableManager::Instance().FindByIdSilent(classId); row != nullptr) {
			return row;
		}
	}
	const auto& rows = ClassTableManager::Instance().FindAll().data();
	return rows.size() > 0 ? &rows.Get(0) : nullptr;
}

// 角色池 / 宝宝池分流:AttributePool.owner_type(0=角色,1=宝宝)。
// 两边共用同一套表与纯规则,但**面板与写入口互不可见** —— 角色面板不出宝宝池,
// 角色的 Allocate/Reset/AutoAllocate 拿到宝宝池一律按"池不存在"拒绝(宝宝走 PetSystem)。
constexpr uint32_t kPoolOwnerPlayer = 0;

bool IsPlayerPool(const AttributePoolTable& pool) { return pool.owner_type() == kPoolOwnerPlayer; }

// 已经拿着维度行时用这个;只有维度 id 的调用方(含别的系统)用公开的
// PlayerAttributeSystem::IsPlayerDimension(id),它查到行之后转到这里 —— 判定只有这一份。
// 名字刻意与那个公开成员不同:成员函数体内的非限定名先找到类成员,同名的话这里会被遮住。
bool IsPlayerDimensionRow(const AttributeDimensionTable& dim) {
	const auto [pool, err] = AttributePoolTableManager::Instance().FindByIdSilent(dim.pool_id());
	return pool != nullptr && IsPlayerPool(*pool);
}

PoolRule ToRule(const AttributePoolTable& row) {
	PoolRule rule;
	rule.poolId = row.id();
	rule.unlockLevel = row.unlock_level();
	rule.pointsPerLevel = row.points_per_level();
	rule.basePoints = row.base_points();
	rule.dimensionCap = row.dimension_cap();
	return rule;
}

const AttributeRuleTable* RuleRow() {
	const auto& rows = AttributeRuleTableManager::Instance().FindAll().data();
	return rows.size() > 0 ? &rows.Get(0) : nullptr;
}

uint32_t MaxSchemes() {
	const auto* rule = RuleRow();
	return (rule != nullptr && rule->max_schemes() > 0) ? rule->max_schemes() : 1;
}

uint32_t MaxSchemesFor(entt::entity player) {
	return std::max(MaxSchemes(), PlayerSkillSystem::UnlockedLoadoutSchemeCount(player));
}

const AttributePoolTable* PrimaryPlayerPool() {
	const auto& pools = AttributePoolTableManager::Instance().FindAll().data();
	for (const auto& pool : pools) {
		if (IsPlayerPool(pool)) {
			return &pool;
		}
	}
	return nullptr;
}

uint32_t BonusPoints(const PlayerAttributeComp& comp, uint32_t poolId) {
	const auto it = comp.bonus_points().find(poolId);
	return it == comp.bonus_points().end() ? 0 : it->second;
}

uint32_t BonusValue(const PlayerAttributeComp& comp, uint32_t dimensionId) {
	const auto it = comp.bonus_values().find(dimensionId);
	return it == comp.bonus_values().end() ? 0 : it->second;
}

AttributeScheme* FindScheme(PlayerAttributeComp& comp, uint32_t schemeId) {
	for (auto& scheme : *comp.mutable_schemes()) {
		if (scheme.scheme_id() == schemeId) {
			return &scheme;
		}
	}
	return nullptr;
}

AttributeScheme* FindOrCreateUnifiedScheme(PlayerAttributeComp& comp, uint32_t schemeId,
										   const std::string& fallbackName) {
	if (auto* existing = FindScheme(comp, schemeId); existing != nullptr) {
		return existing;
	}
	auto* created = comp.add_schemes();
	created->set_scheme_id(schemeId);
	created->set_name(fallbackName.empty() ? DefaultSchemeName(schemeId) : fallbackName);
	if (comp.next_scheme_id() <= schemeId) {
		comp.set_next_scheme_id(schemeId + 1);
	}
	return created;
}

const AttributeScheme* ActiveScheme(const PlayerAttributeComp& comp) {
	for (const auto& scheme : comp.schemes()) {
		if (scheme.scheme_id() == comp.active_scheme_id()) {
			return &scheme;
		}
	}
	return nullptr;
}

AttributeScheme* ActiveSchemeMutable(PlayerAttributeComp& comp) {
	return FindScheme(comp, comp.active_scheme_id());
}

uint32_t AllocatedIn(const AttributeScheme& scheme, uint32_t dimensionId) {
	const auto it = scheme.allocated().find(dimensionId);
	return it == scheme.allocated().end() ? 0 : it->second;
}

uint32_t TotalPoints(entt::entity player, const PlayerAttributeComp& comp, const AttributePoolTable& pool) {
	return attributerules::TotalPoints(ToRule(pool), PlayerLevel(player), BonusPoints(comp, pool.id()));
}

// 方案在某角色池上的存储加点汇总(加点统一规则 2,attribute_allocation_rules.h):
//   已知 = 本版本表里属于该池的角色维度;
//   未知 = IsPlayerDimension 答 false 的键(新版本加的维度、宝宝维度、所属池查不到的维度)。它们归不到任何
//         角色池,对每个角色池都计入 foreignUsed(规则 4)。
// 属于另一个角色池的已知维度两边都不计 —— 由那个池自己汇总。
// AttributeScheme 本层的未知字段(新版本给方案加的字段)不在这里判、也不加 HasUnknown 守卫:那会把退役字段的
// 残留误判成永久冻结;与加点语义耦合的新字段按混版本持久字段保护的 R5 走评审(规则 8)。
attributerules::StoredPoolAllocation StoredAllocationOf(const AttributeScheme& scheme, uint32_t poolId) {
	attributerules::StoredPoolAllocation stored;
	for (const auto& [dimensionId, points] : scheme.allocated()) {
		const auto [dim, err] = AttributeDimensionTableManager::Instance().FindByIdSilent(dimensionId);
		if (dim == nullptr || !IsPlayerDimensionRow(*dim)) {
			stored.AddForeign(points);
		} else if (dim->pool_id() == poolId) {
			stored.AddKnown(points);
		}
	}
	return stored;
}

// 方案在某角色池上的判定结果(加点统一规则 3 / 4)。面板、加点、洗点、自动加点、重算都从这里取,
// 不再各抄一份"总量 − 已用"。
struct PoolAllocationState {
	uint32_t total = 0;
	attributerules::StoredPoolAllocation stored;
	bool effective = true;
	uint32_t remaining = 0;
};

// scheme 为空(激活方案指向不存在的方案,原样保留不纠正)按"没有加点"处理。
PoolAllocationState EvaluatePool(entt::entity player, const PlayerAttributeComp& comp, const AttributeScheme* scheme,
								 const AttributePoolTable& pool) {
	PoolAllocationState state;
	state.total = TotalPoints(player, comp, pool);
	if (scheme != nullptr) {
		state.stored = StoredAllocationOf(*scheme, pool.id());
	}
	const auto rule = ToRule(pool);
	state.effective = attributerules::PoolAllocationEffective(rule, state.total, state.stored);
	state.remaining = attributerules::RemainingPoints(rule, state.total, state.stored);
	return state;
}

// 当前方案下各角色池是否生效,按 pool_id 查。Recalculate 用它决定哪些加点参与换算;
// BuildPanel 在填池信息的同一个循环里按同一个 EvaluatePool 建出同样的表 —— 面板 value 与实际换算不会分叉。
std::map<uint32_t, bool> EffectivePlayerPools(entt::entity player, const PlayerAttributeComp& comp,
											  const AttributeScheme* scheme) {
	std::map<uint32_t, bool> effective;
	for (const auto& pool : AttributePoolTableManager::Instance().FindAll().data()) {
		if (IsPlayerPool(pool)) {
			effective[pool.id()] = EvaluatePool(player, comp, scheme, pool).effective;
		}
	}
	return effective;
}

// 维度的生效加点:所属池生效时取存储值,否则按 0(加点统一规则 3)。存储值本身不动。
uint32_t EffectiveAllocatedIn(const AttributeScheme* scheme, const AttributeDimensionTable& dim,
							  const std::map<uint32_t, bool>& effectivePools) {
	if (scheme == nullptr) {
		return 0;
	}
	const auto it = effectivePools.find(dim.pool_id());
	if (it == effectivePools.end() || !it->second) {
		return 0;
	}
	return AllocatedIn(*scheme, dim.id());
}

// 装备加成在 equiprules 里是饱和到 uint64 上限的整数;这里再与别的量相加也保持饱和,不回绕
// (回绕会把一个巨大的加成变成接近 0 的数且零报错)。
uint64_t SaturatingAdd(uint64_t a, uint64_t b) {
	return b > std::numeric_limits<uint64_t>::max() - a ? std::numeric_limits<uint64_t>::max() : a + b;
}

uint32_t SaturateToU32(uint64_t value) {
	return value > std::numeric_limits<uint32_t>::max() ? std::numeric_limits<uint32_t>::max()
														: static_cast<uint32_t>(value);
}

// 维度的外部加成点数 = 落库的 bonus_values(丹药等,尚无写入方)+ 装备的一级属性点(单项 + 所有属性)。
// 装备那部分每次从装备栏现算、不落库(equipment-attributes.md §5 不变量 3),所以不写回 bonus_values。
// Recalculate 与 BuildPanel 共用这一个函数:面板显示的点数与实际参与换算的点数不会分叉。
// 只对角色池维度调用(调用点都已先过 IsPlayerDimensionRow):equiprules 不认识池,「所有属性」不该加到宝宝维度上。
uint64_t ExternalBonusPoints(const PlayerAttributeComp& comp, const equiprules::EquipBonus& equipBonus,
							 uint32_t dimensionId) {
	return SaturatingAdd(BonusValue(comp, dimensionId), equiprules::PrimaryPointsFor(equipBonus, dimensionId));
}

// 维度面板值 = 每级自然成长 × 等级 + 生效的已分配 + 外部加成(面板显示的是点数,与换算口径无关)。
// effectiveAllocated 由 EffectiveAllocatedIn 给:所属池不生效时是 0,与参与二级属性换算的是同一个数;
// 面板的 allocated 仍下发存储值。externalBonus 由调用方用 ExternalBonusPoints 算好传入,
// 同一个数也作为 AttributeDimensionInfo.bonus 下发。
uint64_t DimensionValue(entt::entity player, const AttributeDimensionTable& dim, uint32_t effectiveAllocated,
						uint64_t externalBonus) {
	const uint64_t value = static_cast<uint64_t>(dim.base_per_level()) * PlayerLevel(player) + effectiveAllocated;
	return SaturatingAdd(value, externalBonus);
}

// 六项二级属性的临时累加器(与 DerivedAttributesComp 同六项)
struct DerivedAccumulator {
	double maxHealth = 0.0;
	double maxMana = 0.0;
	double physicalAttack = 0.0;
	double magicAttack = 0.0;
	double speed = 0.0;
	double defense = 0.0;

	void AddLinear(const AttributeDimensionTable& dim, double points) {
		maxHealth += dim.max_health() * points;
		maxMana += dim.max_mana() * points;
		physicalAttack += dim.physical_attack() * points;
		magicAttack += dim.magic_attack() * points;
		speed += dim.speed() * points;
		defense += dim.defense() * points;
	}

	// 装备的二级属性平加(EquipAttribute.effect = 3 的六项,以及 effect = 4「伤害」摊到物伤 / 法伤的那两份)。
	// 必须按名字逐项加:equiprules::DerivedStat 的编号跟的是配表(kSpeed = 5、kDefense = 6),与 proto
	// DerivedAttributesComp 的字段号(defense = 5、speed = 6)正好相反,按号对拷会把速度加到防御上且零报错。
	// 加的是整数:累加器里原有的小数部分不受影响,向下取整后恰好多出这些点。
	void AddEquipFlat(const equiprules::EquipBonus& bonus) {
		using equiprules::DerivedFlatOf;
		using equiprules::DerivedStat;
		maxHealth += static_cast<double>(DerivedFlatOf(bonus, DerivedStat::kMaxHealth));
		maxMana += static_cast<double>(DerivedFlatOf(bonus, DerivedStat::kMaxMana));
		physicalAttack += static_cast<double>(DerivedFlatOf(bonus, DerivedStat::kPhysicalAttack));
		magicAttack += static_cast<double>(DerivedFlatOf(bonus, DerivedStat::kMagicAttack));
		speed += static_cast<double>(DerivedFlatOf(bonus, DerivedStat::kSpeed));
		defense += static_cast<double>(DerivedFlatOf(bonus, DerivedStat::kDefense));
	}
};

// double -> uint64:向下取整,负数与 0 归 0,越过 uint64 上限的夹到上限。
// 上界那一刀是装备接入后才需要的:装备加成会饱和到 UINT64_MAX,转成 double 正好是 2^64,
// 而越界的 double 再转回整数是未定义行为(正常数值远到不了这里)。
constexpr double kUint64Ceiling = 18446744073709551616.0;  // 2^64

uint64_t FloorToU64(double value) {
	if (value <= 0.0) {
		return 0;
	}
	if (value >= kUint64Ceiling) {
		return std::numeric_limits<uint64_t>::max();
	}
	return static_cast<uint64_t>(std::floor(value));
}

// ---- 战斗类属性(必杀 / 连击 / 抗性 … 15 项,equipment-attributes.md §3.3 / §4.4) ----
//
// equiprules::CombatStat 的数值 == proto CombatAttributes 的字段号 == EquipAttribute.effect_param。
// 下面两个函数都按名字逐字段读写,名字对了就不会写错格;但面板的 combat_id、战斗引擎和配表都按「号」
// 认这 15 项,号一旦错位,「抗冰冻」会悄悄变成「抗昏睡」且零报错。所以在唯一写 DerivedAttributesComp.combat
// 的这个文件里把对应关系钉死(纯规则单测 equip_attribute_rules_test.cpp 有同一组断言,但它不编进 scene.lib)。
constexpr bool CombatStatIsField(equiprules::CombatStat stat, int fieldNumber) {
	return static_cast<int>(equiprules::ToRaw(stat)) == fieldNumber;
}
static_assert(CombatStatIsField(equiprules::CombatStat::kPhysicalCritRate, CombatAttributes::kPhysicalCritRateFieldNumber),
			  "CombatStat must equal the CombatAttributes field number");
static_assert(CombatStatIsField(equiprules::CombatStat::kMagicCritRate, CombatAttributes::kMagicCritRateFieldNumber),
			  "CombatStat must equal the CombatAttributes field number");
static_assert(CombatStatIsField(equiprules::CombatStat::kComboRate, CombatAttributes::kComboRateFieldNumber),
			  "CombatStat must equal the CombatAttributes field number");
static_assert(CombatStatIsField(equiprules::CombatStat::kCounterRate, CombatAttributes::kCounterRateFieldNumber),
			  "CombatStat must equal the CombatAttributes field number");
static_assert(CombatStatIsField(equiprules::CombatStat::kReflectRate, CombatAttributes::kReflectRateFieldNumber),
			  "CombatStat must equal the CombatAttributes field number");
static_assert(CombatStatIsField(equiprules::CombatStat::kSkillLevelBonus, CombatAttributes::kSkillLevelBonusFieldNumber),
			  "CombatStat must equal the CombatAttributes field number");
static_assert(CombatStatIsField(equiprules::CombatStat::kIgnoreAilmentResist,
								CombatAttributes::kIgnoreAilmentResistFieldNumber),
			  "CombatStat must equal the CombatAttributes field number");
static_assert(CombatStatIsField(equiprules::CombatStat::kResistPoison, CombatAttributes::kResistPoisonFieldNumber),
			  "CombatStat must equal the CombatAttributes field number");
static_assert(CombatStatIsField(equiprules::CombatStat::kResistFreeze, CombatAttributes::kResistFreezeFieldNumber),
			  "CombatStat must equal the CombatAttributes field number");
static_assert(CombatStatIsField(equiprules::CombatStat::kResistSleep, CombatAttributes::kResistSleepFieldNumber),
			  "CombatStat must equal the CombatAttributes field number");
static_assert(CombatStatIsField(equiprules::CombatStat::kResistForget, CombatAttributes::kResistForgetFieldNumber),
			  "CombatStat must equal the CombatAttributes field number");
static_assert(CombatStatIsField(equiprules::CombatStat::kResistConfusion, CombatAttributes::kResistConfusionFieldNumber),
			  "CombatStat must equal the CombatAttributes field number");
static_assert(CombatStatIsField(equiprules::CombatStat::kResistAllAilment,
								CombatAttributes::kResistAllAilmentFieldNumber),
			  "CombatStat must equal the CombatAttributes field number");
static_assert(CombatStatIsField(equiprules::CombatStat::kMagicResist, CombatAttributes::kMagicResistFieldNumber),
			  "CombatStat must equal the CombatAttributes field number");
static_assert(CombatStatIsField(equiprules::CombatStat::kPhysicalResist, CombatAttributes::kPhysicalResistFieldNumber),
			  "CombatStat must equal the CombatAttributes field number");

// 把装备的战斗类加成整块写进 out:先清空再逐字段写。每次重算整块覆盖、不做增量维护 —— 卸下最后一件装备后
// 这里写出的就是全 0。另一个来源是职业技能的暴击被动,由 Recalculate 在本函数之后加到两项必杀率上。
void WriteCombatAttributes(const equiprules::EquipBonus& bonus, CombatAttributes& out) {
	using equiprules::CombatOf;
	using equiprules::CombatStat;
	out.Clear();
	out.set_physical_crit_rate(CombatOf(bonus, CombatStat::kPhysicalCritRate));
	out.set_magic_crit_rate(CombatOf(bonus, CombatStat::kMagicCritRate));
	out.set_combo_rate(CombatOf(bonus, CombatStat::kComboRate));
	out.set_counter_rate(CombatOf(bonus, CombatStat::kCounterRate));
	out.set_reflect_rate(CombatOf(bonus, CombatStat::kReflectRate));
	out.set_skill_level_bonus(CombatOf(bonus, CombatStat::kSkillLevelBonus));
	out.set_ignore_ailment_resist(CombatOf(bonus, CombatStat::kIgnoreAilmentResist));
	out.set_resist_poison(CombatOf(bonus, CombatStat::kResistPoison));
	out.set_resist_freeze(CombatOf(bonus, CombatStat::kResistFreeze));
	out.set_resist_sleep(CombatOf(bonus, CombatStat::kResistSleep));
	out.set_resist_forget(CombatOf(bonus, CombatStat::kResistForget));
	out.set_resist_confusion(CombatOf(bonus, CombatStat::kResistConfusion));
	out.set_resist_all_ailment(CombatOf(bonus, CombatStat::kResistAllAilment));
	out.set_magic_resist(CombatOf(bonus, CombatStat::kMagicResist));
	out.set_physical_resist(CombatOf(bonus, CombatStat::kPhysicalResist));
}

// 按 CombatStat 读 combat 里的一项(面板用);kNone / kCount 返回 0。
uint64_t CombatBonusOf(const CombatAttributes& combat, equiprules::CombatStat stat) {
	using equiprules::CombatStat;
	switch (stat) {
	case CombatStat::kPhysicalCritRate: return combat.physical_crit_rate();
	case CombatStat::kMagicCritRate: return combat.magic_crit_rate();
	case CombatStat::kComboRate: return combat.combo_rate();
	case CombatStat::kCounterRate: return combat.counter_rate();
	case CombatStat::kReflectRate: return combat.reflect_rate();
	case CombatStat::kSkillLevelBonus: return combat.skill_level_bonus();
	case CombatStat::kIgnoreAilmentResist: return combat.ignore_ailment_resist();
	case CombatStat::kResistPoison: return combat.resist_poison();
	case CombatStat::kResistFreeze: return combat.resist_freeze();
	case CombatStat::kResistSleep: return combat.resist_sleep();
	case CombatStat::kResistForget: return combat.resist_forget();
	case CombatStat::kResistConfusion: return combat.resist_confusion();
	case CombatStat::kResistAllAilment: return combat.resist_all_ailment();
	case CombatStat::kMagicResist: return combat.magic_resist();
	case CombatStat::kPhysicalResist: return combat.physical_resist();
	case CombatStat::kNone:
	case CombatStat::kCount:
		break;
	}
	return 0;
}

// 战斗类属性里「角色自带」的那部分:必杀率叠在基础暴击率上,抗物理 / 抗法术叠在基础抗性上
// (与回合引擎的取值口径一致,equipment-attributes.md §4.5);其余 11 项没有角色基础值。
uint64_t CombatBaseValue(const BaseAttributesComp* baseAttrs, equiprules::CombatStat stat) {
	using equiprules::CombatStat;
	if (baseAttrs == nullptr) {
		return 0;
	}
	switch (stat) {
	case CombatStat::kPhysicalCritRate:
	case CombatStat::kMagicCritRate:
		return baseAttrs->critchance();
	case CombatStat::kMagicResist:
	case CombatStat::kPhysicalResist:
		return baseAttrs->resistance();
	default:
		return 0;
	}
}

// 百分比类战斗属性的面板显示上限(整数百分点)。只管显示:DerivedAttributesComp.combat 里存的是未夹取的
// 加成原值,概率怎么封顶由战斗引擎自己决定。
constexpr uint64_t kPercentDisplayCap = 100;

// 面板「战斗属性」区:15 项逐项下发终值,按 sort 升序(sort 相同按 combat_id)。
// 是否百分比 / 排序来自 EquipAttribute 表(PlayerEquipSystem::DescribeCombatStat);名称由客户端按 attribute_id 查同一张表。
// 加成部分读 DerivedAttributesComp.combat —— 与六项二级属性同一个来源,也正是开战时拷进战斗快照的那一份,
// 面板与实战不会各算各的。表里没有显示行的项不下发(没有 attribute_id,客户端无从显示);表完整时恒为 15 项。
// 缺行在这里是静默的(每次开面板都会走到),由启动表校验 PlayerEquipSystem::ValidateTables 报 ERROR。
void FillCombatPanel(entt::entity player, AttributePanelInfo& panel) {
	struct Line {
		uint32_t combatId{0};
		PlayerEquipSystem::CombatStatDisplay display;
		uint64_t value{0};
	};

	const auto* derived = tlsEcs.actorRegistry.try_get<DerivedAttributesComp>(player);
	const auto* baseAttrs = tlsEcs.actorRegistry.try_get<BaseAttributesComp>(player);
	EquipmentEffects equipmentEffects;
	PlayerEquipmentV1System::CollectEffects(player, equipmentEffects);
	*panel.mutable_equipment_effects() = equipmentEffects;

	std::vector<Line> lines;
	lines.reserve(static_cast<std::size_t>(equiprules::CombatStat::kCount));
	for (uint32_t raw = equiprules::ToRaw(equiprules::CombatStat::kNone) + 1;
		 raw < equiprules::ToRaw(equiprules::CombatStat::kCount); ++raw) {
		const auto stat = equiprules::ToCombatStat(raw);
		Line line;
		line.combatId = raw;
		line.display = PlayerEquipSystem::DescribeCombatStat(stat);
		if (line.display.attributeId == 0) {
			continue;
		}
		const uint64_t bonus = derived != nullptr ? CombatBonusOf(derived->combat(), stat) : 0;
		line.value = SaturatingAdd(CombatBaseValue(baseAttrs, stat), bonus);
		// 旧面板使用整数百分点，详细万分比与新分类在equipment_effects中完整下发。
		uint32_t fixedBps = 0;
		if (stat == equiprules::CombatStat::kPhysicalCritRate) fixedBps = equipmentEffects.physical_crit_bps();
		else if (stat == equiprules::CombatStat::kMagicCritRate) fixedBps = equipmentEffects.magic_crit_bps();
		else if (stat == equiprules::CombatStat::kPhysicalResist) fixedBps = equipmentEffects.physical_resist_bps();
		else if (stat == equiprules::CombatStat::kMagicResist) fixedBps = equipmentEffects.magic_resist_bps();
		line.value = SaturatingAdd(line.value, fixedBps / 100);
		if (line.display.percent && line.value > kPercentDisplayCap) {
			line.value = kPercentDisplayCap;
		}
		lines.push_back(std::move(line));
	}
	std::sort(lines.begin(), lines.end(), [](const Line& lhs, const Line& rhs) {
		return lhs.display.sort != rhs.display.sort ? lhs.display.sort < rhs.display.sort
													 : lhs.combatId < rhs.combatId;
	});
	for (const auto& line : lines) {
		auto* info = panel.add_combat();
		info->set_combat_id(line.combatId);
		info->set_attribute_id(line.display.attributeId);
		info->set_value(line.value);
		info->set_percent(line.display.percent);
		info->set_sort(line.display.sort);
	}
}

DerivedAccumulator ClassInitialValues(const ClassTable* classRow) {
	DerivedAccumulator acc;
	if (classRow != nullptr) {
		acc.maxHealth = static_cast<double>(classRow->init_health());
		acc.maxMana = static_cast<double>(classRow->init_mana());
		acc.speed = static_cast<double>(classRow->init_speed());
	}
	return acc;
}

// "85 级标准基础属性" = 职业初值 + 每个角色维度的自然成长 × 等级上限(不含加点、不含装备)。
// 加点公式的分母基准。按表现算而不是单独配一套数:改职业初值或自然成长时它自动跟着变,
// 不会出现"标准值还是旧的、实际成长已经改了"的第二份真相(2026-09-13 用户选定)。
DerivedAccumulator StandardBaseAtLevelCap(const ClassTable* classRow) {
	auto acc = ClassInitialValues(classRow);
	const auto& dims = AttributeDimensionTableManager::Instance().FindAll().data();
	for (const auto& dim : dims) {
		if (!IsPlayerDimensionRow(dim) || dim.base_per_level() == 0) {
			continue;
		}
		acc.AddLinear(dim, static_cast<double>(dim.base_per_level()) * playerlevel::kMaxLevel);
	}
	return acc;
}

// 加点公式常量:bonus 取 AttributeRule 表;scale(满投点数)与除数按维度所属池 + 等级上限现算,
// 不进表(那是池表与 kMaxLevel 的第二份真相,见 attributerules 注释)。池若有单项上限,满投按上限算,
// 不会被属性点池的 425 尺度压小。
attributerules::AllocFormulaRule FormulaRuleFor(const AttributePoolTable& pool) {
	const auto* rule = RuleRow();
	const double bonus = rule != nullptr ? rule->alloc_efficiency_bonus() : attributerules::kDefaultEfficiencyBonus;
	return attributerules::MakeFormulaRule(
		bonus, attributerules::FullInvestmentPoints(ToRule(pool), playerlevel::kMaxLevel));
}

// 该维度对该职业的加点收益比例行:先找玩家职业专属行,没有退到 class_id=0 兜底;都没有返回 nullptr
// (= 这个维度不走百分比公式,继续按每点固定加值;2026-09-14 起角色只剩属性点池,四个维度都有比例行,这里只是兜底)
const AttributeAllocRatioTable* FindAllocRatio(uint32_t dimensionId, uint32_t classId) {
	const AttributeAllocRatioTable* fallback = nullptr;
	const auto& rows = AttributeAllocRatioTableManager::Instance().FindAll().data();
	for (const auto& row : rows) {
		if (row.dimension_id() != dimensionId) {
			continue;
		}
		if (classId != 0 && row.class_id() == classId) {
			return &row;
		}
		if (row.class_id() == 0) {
			fallback = &row;
		}
	}
	return fallback;
}

// 玩家分配的点按百分比公式换算(2026-09-13):增量 = 标准基础属性 × 比例 × E(n) ÷ d,逐项累加
void AddAllocatedByFormula(DerivedAccumulator& acc, const DerivedAccumulator& standard,
						   const AttributeAllocRatioTable& ratio, uint32_t allocated,
						   const attributerules::AllocFormulaRule& rule) {
	using attributerules::AllocatedIncrement;
	acc.maxHealth += AllocatedIncrement(standard.maxHealth, ratio.max_health(), allocated, rule);
	acc.maxMana += AllocatedIncrement(standard.maxMana, ratio.max_mana(), allocated, rule);
	acc.physicalAttack += AllocatedIncrement(standard.physicalAttack, ratio.physical_attack(), allocated, rule);
	acc.magicAttack += AllocatedIncrement(standard.magicAttack, ratio.magic_attack(), allocated, rule);
	acc.speed += AllocatedIncrement(standard.speed, ratio.speed(), allocated, rule);
	acc.defense += AllocatedIncrement(standard.defense, ratio.defense(), allocated, rule);
}

uint32_t MapAllocError(AllocError err) {
	switch (err) {
	case AllocError::kOk: return kSuccess;
	case AllocError::kPoolLocked: return kAttributePoolLocked;
	case AllocError::kDimensionNotInPool: return kAttributeDimensionNotFound;
	case AllocError::kCannotDecrease: return kAttributePointsCannotDecrease;
	case AllocError::kCapExceeded: return kAttributeDimensionCapExceeded;
	case AllocError::kNotEnoughPoints: return kAttributePointsNotEnough;
	case AllocError::kNothingToChange: return kAttributeNothingToChange;
	}
	return kInvalidParameter;
}

// 面板、重算与写入口共用的真实输入契约。没有背包/职业/等级不是「空装备/默认职业/1级」;
// 派生缓存只由 InitializeOnLoad 创建,缺任一输入都在扣费、改方案或夹 HP/MP 之前拒绝。
uint32_t CheckAttributeInputs(entt::entity player) {
	if (!tlsEcs.actorRegistry.valid(player)) {
		return kEntityIsNull;
	}
	const auto& registry = tlsEcs.actorRegistry;
	if (!registry.all_of<BaseAttributesComp, PlayerAttributeComp, LevelComp, PlayerUint32Comp,
						 PlayerBagsComp, DerivedAttributesComp>(player)) {
		LOG_ERROR << "[PlayerAttribute] Required input missing; operation skipped: entity="
				  << entt::to_integral(player) << " player_id=" << tlsEcs.GetPlayerId(player)
				  << " has_base=" << registry.all_of<BaseAttributesComp>(player)
				  << " has_attribute=" << registry.all_of<PlayerAttributeComp>(player)
				  << " has_level=" << registry.all_of<LevelComp>(player)
				  << " has_class=" << registry.all_of<PlayerUint32Comp>(player)
				  << " has_bags=" << registry.all_of<PlayerBagsComp>(player)
				  << " has_derived=" << registry.all_of<DerivedAttributesComp>(player);
		return kServiceUnavailable;
	}
	return kSuccess;
}

// 写操作额外限制不可写窗口(冻结、交接、退出、无归属围栏)与战斗;只读面板/自动建议不复用这些写限制。
uint32_t CheckWritable(entt::entity player) {
	if (const auto err = CheckAttributeInputs(player); err != kSuccess) {
		return err;
	}
	if (const auto mutability = player_mutability::ClassifyPlayerMutability(player);
		mutability != player_mutability::PlayerMutability::kMutable) {
		LOG_WARN << "[PlayerAttribute] Rejected: player not mutable reason="
				 << player_mutability::PlayerMutabilityName(mutability)
				 << " player_id=" << tlsEcs.GetPlayerId(player);
		return kInvalidParameter;
	}
	if (PlayerBattleSystem::IsInBattle(player)) {
		return kAttributeInBattle;
	}
	return kSuccess;
}

// 洗点金币:面板下发的 reset_cost_gold 与 Reset 实际扣的是这同一个函数。
// 池不生效时免费(加点统一规则 6):不生效的来源是改表缩点、等级降低或混版本,都不是玩家的操作,
// 而那时已知维度本来就按 0 参与计算 —— 照收的话等于让玩家为一份没有生效的加点付费。
uint64_t ResetCostFor(entt::entity player, const AttributePoolTable& pool, const PoolAllocationState& state) {
	if (!state.effective) {
		return 0;
	}
	if (pool.reset_free_below_level() > 0 && PlayerLevel(player) < pool.reset_free_below_level()) {
		return 0;
	}
	return pool.reset_cost_gold();
}

uint64_t CreateSchemeCostFor(const PlayerAttributeComp& comp) {
	const auto* rule = RuleRow();
	if (rule == nullptr) {
		return 0;
	}
	const auto freeCount = rule->free_scheme_count();
	return static_cast<uint32_t>(comp.schemes_size()) < freeCount ? 0 : rule->create_scheme_cost_gold();
}

// 方案名校验:非空、不超表定字符数(按 UTF-8 码点数)、不含控制字符、至少一个可见码点
// (全空格 / U+200B 零宽空格 / U+FEFF 之类在列表里是一片空白,玩家自己都分不清;与客户端
// IsNullOrWhiteSpace 校验对齐,评审 2026-09-04)。
uint32_t ValidateAttrSchemeName(std::string_view name) {
	const auto* rule = RuleRow();
	const uint32_t maxLen = (rule != nullptr && rule->scheme_name_max_len() > 0) ? rule->scheme_name_max_len() : 12u;
	const auto res = schemename::ValidateSchemeNameDetailed(name, schemename::GetNameFilter(), maxLen);
	if (res == schemename::ValidateResult::kFilterUnavailable) {
		return kServiceUnavailable;
	}
	return res == schemename::ValidateResult::kOk ? kSuccess : kAttributeSchemeNameInvalid;
}

// PlayerAttributeComp 是玩家必需组件,唯一创建点是加载时的 PlayerDatabaseMessageFieldsUnmarshal
// (从存档 emplace)。加载入口在这里取;其它入口先经 CheckAttributeInputs 统一验证真实输入,
// 只取不建:缺了说明加载链路没走完或组件被误删,记错误并由调用方拒绝本次操作。
// 以前这里 get_or_emplace 并顺手补默认方案,任何一次开面板都能造出一个「看起来完全正常」的空组件,
// 下一次存盘就把它当真数据写回,玩家的加点与方案就此清零且零报错。
PlayerAttributeComp* FindComp(entt::entity player) {
	auto* comp = tlsEcs.actorRegistry.try_get<PlayerAttributeComp>(player);
	if (comp == nullptr) {
		LOG_ERROR << "[PlayerAttribute] PlayerAttributeComp missing (load path incomplete?): entity="
				  << entt::to_integral(player) << " player_id=" << tlsEcs.GetPlayerId(player);
	}
	return comp;
}

// 旧存档 / 新号的默认值只在加载时补一次(InitializeOnLoad):没有方案补「方案一」,激活方案缺失就指向
// 第一个,next_scheme_id 缺失就接在最大号后面。读写路径不再顺手修数据,修补会掩盖组件被写坏的真实原因。
void NormalizeSchemesOnLoad(PlayerAttributeComp& comp) {
	if (comp.schemes_size() == 0 || comp.active_scheme_id() == 0) {
		if (comp.schemes_size() == 0) {
			auto* scheme = comp.add_schemes();
			scheme->set_scheme_id(kDefaultSchemeId);
			scheme->set_name(DefaultSchemeName(kDefaultSchemeId));
		}
		comp.set_active_scheme_id(comp.schemes(0).scheme_id());
	}
	if (comp.next_scheme_id() == 0) {
		uint32_t maxId = 0;
		for (const auto& scheme : comp.schemes()) {
			maxId = std::max(maxId, scheme.scheme_id());
		}
		comp.set_next_scheme_id(maxId + 1);
	}
}

}  // namespace

bool PlayerAttributeSystem::IsPlayerDimension(uint32_t dimensionId) {
	const auto [dim, err] = AttributeDimensionTableManager::Instance().FindByIdSilent(dimensionId);
	return dim != nullptr && IsPlayerDimensionRow(*dim);
}

void PlayerAttributeSystem::InitializeOnLoad(entt::entity player) {
	if (!tlsEcs.actorRegistry.valid(player)) {
		return;
	}
	// 存档组件由 Unmarshal 挂上;这里只补缺省方案,不替加载链路补建(FindComp 已记错误)。
	// 已分配点原样携带:表里查不到的维度不再清掉(加点统一规则 1,mixed-version-persist-field-protection.md §12.1 D1),
	// 它们是未知键,不生效但计入已用,由 Recalculate / 写入口按本版本表解释。
	auto* comp = FindComp(player);
	if (comp == nullptr) {
		return;
	}
	NormalizeSchemesOnLoad(*comp);
	// 二级属性是派生缓存、不入库,唯一创建点就是这里;之后 Recalculate 只写不建。
	// 每次加载从零开始:旧上限为 0 时 Recalculate(kLoad) 只把当前 HP/MP 向下夹到新上限。
	tlsEcs.actorRegistry.emplace_or_replace<DerivedAttributesComp>(player);
	Recalculate(player);
}

namespace {

// 加载期可观测性(只读,不写任何数据):每个方案里不生效的池、带未知键的方案各打一条 WARN。
// 加载不再改写已分配点(以前超额整池清零返还、查不到表的维度直接删),"改表缩点 / 等级降低 / 混版本回滚"
// 在线上唯一看得见的痕迹就是这两条日志。只在 kLoad 打:其它原因的重算每次写操作都走,重复刷同一件事没有信息量。
void WarnStoredAllocationsOnLoad(entt::entity player, const PlayerAttributeComp& comp) {
	const auto& pools = AttributePoolTableManager::Instance().FindAll().data();
	for (const auto& scheme : comp.schemes()) {
		for (const auto& pool : pools) {
			if (!IsPlayerPool(pool)) {
				continue;
			}
			const auto state = EvaluatePool(player, comp, &scheme, pool);
			if (!state.effective) {
				LOG_WARN << "[PlayerAttribute] metric=allocation_not_effective kind=pool player_id="
						 << tlsEcs.GetPlayerId(player) << " scheme=" << scheme.scheme_id() << " pool=" << pool.id()
						 << " known_used=" << state.stored.knownUsed << " known_largest=" << state.stored.knownLargest
						 << " total=" << state.total << " dimension_cap=" << pool.dimension_cap()
						 << "; stored allocation carried as-is, pool counts as 0";
			}
		}
		uint32_t unknownKeys = 0;
		uint64_t unknownPoints = 0;
		for (const auto& [dimensionId, points] : scheme.allocated()) {
			if (!PlayerAttributeSystem::IsPlayerDimension(dimensionId)) {
				++unknownKeys;
				unknownPoints += points;
			}
		}
		if (unknownKeys > 0) {
			LOG_WARN << "[PlayerAttribute] metric=allocation_not_effective kind=unknown_dimension player_id="
					 << tlsEcs.GetPlayerId(player) << " scheme=" << scheme.scheme_id() << " unknown_keys=" << unknownKeys
					 << " unknown_points=" << unknownPoints
					 << "; unknown dimensions carried as-is, never effective, counted as spent";
		}
	}
}

}  // namespace

void PlayerAttributeSystem::Recalculate(entt::entity player, RecalcReason reason) {
	if (CheckAttributeInputs(player) != kSuccess) {
		return;
	}
	// 输入已统一校验;重算会夹 HP/MP,不能带缺失输入继续执行。
	// 任何原因的重算都只读 PlayerAttributeComp、不改写不返还已分配点(加点统一规则 1):等级降低 / 改表缩点后
	// 超额的池整池按 0 生效,等级回来了同一份加点原样生效。
	auto* baseAttrs = &tlsEcs.actorRegistry.get<BaseAttributesComp>(player);
	const auto& comp = tlsEcs.actorRegistry.get<PlayerAttributeComp>(player);
	auto& derived = tlsEcs.actorRegistry.get<DerivedAttributesComp>(player);
	if (reason == RecalcReason::kLoad) {
		WarnStoredAllocationsOnLoad(player, comp);
	}
	const auto* scheme = ActiveScheme(comp);
	const auto* classRow = ResolveClassRow(player);
	const auto classId = PlayerClassId(player);
	const auto level = PlayerLevel(player);
	// 当前方案下各池是否生效;不生效的池,其已知维度在下面按 0 参与换算,未知键根本不进循环(只遍历表里的维度)。
	const auto effectivePools = EffectivePlayerPools(player, comp, scheme);

	// 装备加成每次重算都从装备栏现算(纯读,不写任何组件)。**不写** bonus_values:那是落库字段,写进去就成了
	// 「装备栏」之外的第二份真相,脱下时还得记得减回去(equipment-attributes.md §4.4、§5 不变量 3)。
	equiprules::EquipBonus equipBonus;
	PlayerEquipSystem::CollectBonus(player, equipBonus);

	// 二级属性 = 职业初值
	//          + Σ (自然成长 × 等级 + 外部加成) × 每点固定系数            ← 所有维度,老口径;外部加成 = bonus_values + 装备的一级属性点
	//          + Σ 玩家分配点 → 有比例表的维度走百分比公式(2026-09-13),没有的仍按每点固定系数
	//          + 装备的二级属性平加(气血 / 法力 / 物伤 / 法伤 / 速度 / 防御)
	// 自然成长与装备加成不走公式:策划公式只定义"加点收益",白送的点与装备值保持原样(用户 2026-09-13 选定)。
	// 所以有两处**不能**混进装备:standard(加点收益的分母基准,混进去后同样的加点收益会随装备浮动),
	// 以及下面传给公式的 allocated(装备点不是玩家分配的点,不享受集中投资加成)。
	auto acc = ClassInitialValues(classRow);
	const auto standard = StandardBaseAtLevelCap(classRow);

	const auto& dims = AttributeDimensionTableManager::Instance().FindAll().data();
	for (const auto& dim : dims) {
		if (!IsPlayerDimensionRow(dim)) {
			continue;  // 宝宝维度不进角色二级属性
		}
		const double natural = static_cast<double>(dim.base_per_level()) * level +
							   static_cast<double>(ExternalBonusPoints(comp, equipBonus, dim.id()));
		if (natural > 0.0) {
			acc.AddLinear(dim, natural);
		}
		const uint32_t allocated = EffectiveAllocatedIn(scheme, dim, effectivePools);
		if (allocated == 0) {
			continue;
		}
		const auto* ratio = FindAllocRatio(dim.id(), classId);
		const auto [pool, poolErr] = AttributePoolTableManager::Instance().FindByIdSilent(dim.pool_id());
		if (ratio != nullptr && pool != nullptr) {
			AddAllocatedByFormula(acc, standard, *ratio, allocated, FormulaRuleFor(*pool));
		} else {
			acc.AddLinear(dim, static_cast<double>(allocated));
		}
	}

	// 装备的二级属性平加:在维度循环之后、向下取整之前进累加器。
	acc.AddEquipFlat(equipBonus);

	// 职业技能被动(docs/design/class-skills.md §7):在全部加法项(职业初值 / 成长 / 加点 / 装备)之后按比例放大,
	// 向下取整之前进累加器。每次从技能列表现算、不读上一次的结果,所以重复重算 / 重登都不会叠加。
	// scene 是这六项与暴击被动唯一的消费者:战斗快照带的是放大后的值,引擎不再乘一次。
	const auto passive = PlayerSkillSystem::CollectPassiveBonus(player);
	EquipmentEffects equipmentEffects;
	PlayerEquipmentV1System::CollectEffects(player, equipmentEffects);
	acc.maxHealth *= 1.0 + passive.maxHealth +
		(equipmentEffects.max_health_bps() + equipmentEffects.season_max_health_bps()) / 10000.0;
	acc.maxMana *= 1.0 + passive.maxMana;
	acc.physicalAttack *= 1.0 + passive.physicalAttack + equipmentEffects.physical_attack_bps() / 10000.0;
	acc.magicAttack *= 1.0 + passive.magicAttack + equipmentEffects.magic_attack_bps() / 10000.0;
	acc.speed *= 1.0 + passive.speed + equipmentEffects.speed_bps() / 10000.0;
	acc.defense *= 1.0 + passive.defense + equipmentEffects.season_defense_bps() / 10000.0;

	const uint64_t oldMaxHealth = derived.max_health();
	const uint64_t oldMaxMana = derived.max_mana();
	derived.set_max_health(std::max<uint64_t>(FloorToU64(acc.maxHealth), 1));
	derived.set_max_mana(FloorToU64(acc.maxMana));
	derived.set_physical_attack(FloorToU64(acc.physicalAttack));
	derived.set_magic_attack(FloorToU64(acc.magicAttack));
	derived.set_speed(FloorToU64(acc.speed));
	derived.set_defense(FloorToU64(acc.defense));
	// 战斗类属性(必杀 / 连击 / 抗性 …):装备加成整块覆盖,开战时由 BuildBattleSnapshot 原样拷进快照。
	WriteCombatAttributes(equipBonus, *derived.mutable_combat());
	// 暴击被动的百分点加在物理 / 法术两项必杀率上(引擎的暴击率 = 基础暴击率 + 对应伤害类型的必杀率),
	// combat 是整数百分点,向下取整;加 1e-9 是为了 0.05 × 1.2 × 100 这类本应是整数的乘积不被浮点误差压低一点。
	if (passive.critPercentPoints > 0.0) {
		const uint64_t critPoints = FloorToU64(passive.critPercentPoints + 1e-9);
		auto* combat = derived.mutable_combat();
		combat->set_physical_crit_rate(SaturatingAdd(combat->physical_crit_rate(), critPoints));
		combat->set_magic_crit_rate(SaturatingAdd(combat->magic_crit_rate(), critPoints));
	}

	// 速度直写基础属性:回合引擎出手序 / 逃跑判定只读 BaseAttributesComp.speed。
	// 这里面含装备的速度 —— 它是重算结果的镜像,每次加载都在这里被覆盖、从不作为输入,落库的那份只是缓存。
	baseAttrs->set_speed(derived.speed());

	// 护甲按职业表直写(2026-09-14 防御单位 ×12 时加):护甲原本只在新号初始化时写一次、随存档落库,改表后已建的角色
	// (含本地测试号)不会跟着变;这里每次重算都以 Class.init_armor 为准,与上面 speed 直写同口径。
	// 全仓没有 buff / 装备 / GM 在运行时改护甲,这里直写不会冲掉任何东西;以后装备要加护甲,必须在这里累加,
	// 不能直接改 BaseAttributesComp.armor。装备的「防御」不是护甲:它已经加在上面的 derived.defense 里
	// (伤害公式里护甲与防御本来就相加),这里不碰 armor。
	if (classRow != nullptr) {
		baseAttrs->set_armor(classRow->init_armor());
	}

	// 当前 HP/MP 跟随上限(见 RecalcReason 注释):
	//   升级:抬高按绝对增量补(降级只夹);
	//   加载/加点/切方案/洗点/换装:按比例保持 —— 降后再升往返不净得(极低血量因"至少留 1"有上界的回升例外,
	//   见 RescaleCurrent),堵住"切方案/洗点当治疗"。换装(kEquipmentChanged)必须落在这个分支:
	//   走上面的补增量分支的话,脱下加血装再穿回就是一次免费回血。
	// 旧上限 / 新上限都是生效值(上一次重算按同一个生效判定算出):从不生效的池洗点时上限不变,HP/MP 也就不变,
	// 不会出现"先按存储值抬一次上限、再按生效值压回去"的往返(加点统一规则 7)。
	if (reason == RecalcReason::kLevelChanged) {
		if (baseAttrs->health() > 0 && derived.max_health() > oldMaxHealth && oldMaxHealth > 0) {
			baseAttrs->set_health(baseAttrs->health() + (derived.max_health() - oldMaxHealth));
		}
		if (derived.max_mana() > oldMaxMana && oldMaxMana > 0) {
			baseAttrs->set_mana(baseAttrs->mana() + (derived.max_mana() - oldMaxMana));
		}
		baseAttrs->set_health(std::min(baseAttrs->health(), derived.max_health()));
		if (derived.max_mana() > 0) {
			baseAttrs->set_mana(std::min(baseAttrs->mana(), derived.max_mana()));
		}
	} else {
		// 按比例保持:与宝宝共用 attributerules::RescaleCurrent,两边口径不会分叉
		baseAttrs->set_health(
			attributerules::RescaleCurrent(baseAttrs->health(), oldMaxHealth, derived.max_health()));
		baseAttrs->set_mana(
			attributerules::RescaleCurrent(baseAttrs->mana(), oldMaxMana, derived.max_mana()));
	}

	ActorAttributeCalculatorSystem::MarkAttributeForUpdate(player, kHealth);
	ActorAttributeCalculatorSystem::MarkAttributeForUpdate(player, kEnergy);
}

uint32_t PlayerAttributeSystem::BuildPanel(entt::entity player, AttributePanelInfo& panel) {
	panel.Clear();
	if (const auto err = CheckAttributeInputs(player); err != kSuccess) {
		return err;
	}
	// 只读路径:缺任何真实输入都回故障码和空面板,不拿默认值冒充已加载的数据。
	const auto& comp = tlsEcs.actorRegistry.get<PlayerAttributeComp>(player);
	const auto* scheme = ActiveScheme(comp);
	const auto level = PlayerLevel(player);
	panel.set_level(level);
	if (const auto* levelComp = tlsEcs.actorRegistry.try_get<LevelComp>(player); levelComp != nullptr) {
		const auto expRows = LoadLevelExpRows();
		const auto display = battleprogression::ComputeLevelExpDisplay(level, levelComp->total_exp(), expRows);
		panel.set_total_exp(display.totalExp);
		panel.set_current_level_exp(display.currentLevelExp);
		panel.set_next_level_exp(display.nextLevelExp);
		panel.set_is_max_level(display.isMaxLevel);
	}
	panel.set_active_scheme_id(comp.active_scheme_id());
	panel.set_max_schemes(MaxSchemesFor(player));
	panel.set_create_scheme_cost_gold(CreateSchemeCostFor(comp));
	if (const auto* rule = RuleRow(); rule != nullptr && rule->switch_cooldown_seconds() > 0) {
		panel.set_switch_cooldown_until(comp.last_switch_time() + rule->switch_cooldown_seconds());
	}

	// 池信息与下面维度 value 的生效判定出自同一个 EvaluatePool(与 Recalculate 的 EffectivePlayerPools 同一函数):
	// 剩余点、洗点费用、value 里算不算已分配,三处不会各说各话。
	std::map<uint32_t, bool> effectivePools;
	const auto& pools = AttributePoolTableManager::Instance().FindAll().data();
	for (const auto& pool : pools) {
		if (!IsPlayerPool(pool)) {
			continue;
		}
		const auto state = EvaluatePool(player, comp, scheme, pool);
		effectivePools[pool.id()] = state.effective;
		auto* info = panel.add_pools();
		info->set_pool_id(pool.id());
		info->set_total(state.total);
		info->set_remaining(state.remaining);
		info->set_dimension_cap(pool.dimension_cap());
		info->set_unlocked(attributerules::IsUnlocked(ToRule(pool), level));
		info->set_unlock_level(pool.unlock_level());
		info->set_reset_cost_gold(ResetCostFor(player, pool, state));
	}

	// 装备的一级属性点在这里再现算一次,而不是在 Recalculate 时缓存进一个运行时组件:
	//   * 一级属性的输入本来就都是现读的(等级、已分配、bonus_values),装备点与它们同口径;
	//   * 面板只在开窗与写操作之后才建,不在逐帧路径上,CollectBonus 是纯读,多算一次没有副作用;
	//   * 缓存就是装备栏之外的第二份真相,还要多一个「只许 Recalculate 写」的组件要守。
	// 二级属性与战斗类加成是产出,仍读上一次 Recalculate 写下的 DerivedAttributesComp(见下)。
	equiprules::EquipBonus equipBonus;
	PlayerEquipSystem::CollectBonus(player, equipBonus);

	const auto& dims = AttributeDimensionTableManager::Instance().FindAll().data();
	for (const auto& dim : dims) {
		if (!IsPlayerDimensionRow(dim)) {
			continue;
		}
		auto* info = panel.add_dimensions();
		info->set_dimension_id(dim.id());
		info->set_pool_id(dim.pool_id());
		// allocated 下发存储值(池不生效时也照实显示,玩家看得到自己的加点还在);value 只算生效的那部分。
		info->set_allocated(scheme != nullptr ? AllocatedIn(*scheme, dim.id()) : 0);
		// bonus 已含在 value 内(客户端显示成「170(+15)」);它不占点、也不抬高可分配上限。
		const uint64_t externalBonus = ExternalBonusPoints(comp, equipBonus, dim.id());
		info->set_value(DimensionValue(player, dim, EffectiveAllocatedIn(scheme, dim, effectivePools), externalBonus));
		info->set_bonus(SaturateToU32(externalBonus));
		if (const auto [pool, err] = AttributePoolTableManager::Instance().FindByIdSilent(dim.pool_id()); pool != nullptr) {
			info->set_cap(pool->dimension_cap());
		}
		info->set_sort(dim.sort());
	}

	for (const auto& s : comp.schemes()) {
		auto* info = panel.add_schemes();
		info->set_scheme_id(s.scheme_id());
		info->set_name(s.name());
	}

	auto* derivedInfo = panel.mutable_derived();
	const auto& derived = tlsEcs.actorRegistry.get<DerivedAttributesComp>(player);
	derivedInfo->set_max_health(derived.max_health());
	derivedInfo->set_max_mana(derived.max_mana());
	derivedInfo->set_physical_attack(derived.physical_attack());
	derivedInfo->set_magic_attack(derived.magic_attack());
	derivedInfo->set_speed(derived.speed());
	derivedInfo->set_defense(derived.defense());
	const auto& base = tlsEcs.actorRegistry.get<BaseAttributesComp>(player);
	derivedInfo->set_health(base.health());
	derivedInfo->set_mana(base.mana());

	FillCombatPanel(player, panel);
	PlayerSupportEffectSystem::Build(player, *panel.mutable_support_effects());
	return kSuccess;
}

uint32_t PlayerAttributeSystem::Allocate(entt::entity player, uint32_t poolId,
										 const std::map<uint32_t, uint32_t>& target) {
	if (const auto err = CheckWritable(player); err != kSuccess) {
		return err;
	}
	const auto [pool, poolErr] = AttributePoolTableManager::Instance().FindByIdSilent(poolId);
	if (pool == nullptr || !IsPlayerPool(*pool)) {
		return kAttributePoolNotFound;  // 宝宝池走 PetSystem,角色接口按不存在处理
	}
	auto* attributeComp = FindComp(player);
	if (attributeComp == nullptr) {
		return kServiceUnavailable;  // 缺必需组件 = 服务端故障,FindComp 已记错误
	}
	auto& comp = *attributeComp;
	auto* scheme = ActiveSchemeMutable(comp);
	if (scheme == nullptr) {
		return kAttributeSchemeNotFound;
	}

	// current 只含本池已知维度:目标里出现别的键(未知键、宝宝维度、别的池)一律 kDimensionNotInPool。
	std::map<uint32_t, uint32_t> current;
	for (const auto* dim : AttributeDimensionTableManager::Instance().GetByPoolId(poolId)) {
		current[dim->id()] = AllocatedIn(*scheme, dim->id());
	}
	// 剩余点按加点统一规则 4:未知键计入已用;池不生效时为 0,任何增量都回「点数不足」。
	const auto state = EvaluatePool(player, comp, scheme, *pool);

	uint32_t delta = 0;
	const auto err = attributerules::ValidateAllocation(ToRule(*pool), PlayerLevel(player), current, target,
														 state.remaining, delta);
	if (err != AllocError::kOk) {
		return MapAllocError(err);
	}
	// 只写真正变化的键:ValidateAllocation 已保证每个键都是本池已知维度且只增不减;want == current 的键
	// (客户端常把整池维度连同 0 一起发来)不落,存档里不会凭空多出 0 值新键。
	for (const auto& [dimensionId, want] : target) {
		if (const auto it = current.find(dimensionId); it != current.end() && it->second != want) {
			(*scheme->mutable_allocated())[dimensionId] = want;
		}
	}
	Recalculate(player, RecalcReason::kAllocate);
	LOG_INFO << "[PlayerAttribute] Points allocated: player_id=" << tlsEcs.GetPlayerId(player) << " pool=" << poolId
			 << " scheme=" << scheme->scheme_id() << " delta=" << delta
			 << " remaining=" << (state.remaining - delta);
	return kSuccess;
}

uint32_t PlayerAttributeSystem::Reset(entt::entity player, uint32_t poolId) {
	if (const auto err = CheckWritable(player); err != kSuccess) {
		return err;
	}
	const auto [pool, poolErr] = AttributePoolTableManager::Instance().FindByIdSilent(poolId);
	if (pool == nullptr || !IsPlayerPool(*pool)) {
		return kAttributePoolNotFound;  // 宝宝池走 PetSystem,角色接口按不存在处理
	}
	auto* attributeComp = FindComp(player);
	if (attributeComp == nullptr) {
		return kServiceUnavailable;  // 缺必需组件 = 服务端故障,FindComp 已记错误
	}
	auto& comp = *attributeComp;
	auto* scheme = ActiveSchemeMutable(comp);
	if (scheme == nullptr) {
		return kAttributeSchemeNotFound;
	}
	// 洗点只管本池已知维度(加点统一规则 6):只剩未知键时也是「无可洗」—— 未知键不归本池,洗点不碰它们,
	// 收了钱却什么都没清掉。
	const auto state = EvaluatePool(player, comp, scheme, *pool);
	if (state.stored.knownUsed == 0) {
		return kAttributeNothingToChange;
	}
	// 先扣费再清点:扣费失败则什么都不动(货币系统内部有冻结/封禁校验)。
	// 费用与面板下发的 reset_cost_gold 同一个函数:池不生效时免费。
	const auto cost = ResetCostFor(player, *pool, state);
	if (cost > 0) {
		if (!CurrencySystem::CanAffordGoldWithBind(player, static_cast<int64_t>(cost))) {
			return kAttributeGoldNotEnough;
		}
		if (const auto err = CurrencySystem::DeductGoldPreferBind(player, static_cast<int64_t>(cost));
			err != kSuccess) {
			return err;
		}
	}
	if (!state.effective) {
		LOG_WARN << "[PlayerAttribute] metric=allocation_reset_free_ineffective player_id=" << tlsEcs.GetPlayerId(player)
				 << " pool=" << poolId << " scheme=" << scheme->scheme_id() << " known_used=" << state.stored.knownUsed
				 << " known_largest=" << state.stored.knownLargest << " total=" << state.total
				 << " dimension_cap=" << pool->dimension_cap() << "; ineffective pool reset for free";
	}
	// 只清本池已知维度,未知键原样保留(它们在本版本归不到任何池,也就不归这次洗点)。
	for (const auto* dim : AttributeDimensionTableManager::Instance().GetByPoolId(poolId)) {
		scheme->mutable_allocated()->erase(dim->id());
	}
	Recalculate(player, RecalcReason::kReset);
	LOG_INFO << "[PlayerAttribute] Points reset: player_id=" << tlsEcs.GetPlayerId(player) << " pool=" << poolId
			 << " scheme=" << scheme->scheme_id() << " cost_gold=" << cost;
	return kSuccess;
}

uint32_t PlayerAttributeSystem::AutoAllocate(entt::entity player, uint32_t poolId,
											 std::map<uint32_t, uint32_t>& suggested) {
	suggested.clear();
	if (const auto err = CheckAttributeInputs(player); err != kSuccess) {
		return err;
	}
	const auto [pool, poolErr] = AttributePoolTableManager::Instance().FindByIdSilent(poolId);
	if (pool == nullptr || !IsPlayerPool(*pool)) {
		return kAttributePoolNotFound;  // 宝宝池走 PetSystem,角色接口按不存在处理
	}
	const auto level = PlayerLevel(player);
	if (!attributerules::IsUnlocked(ToRule(*pool), level)) {
		return kAttributePoolLocked;
	}
	auto* attributeComp = FindComp(player);
	if (attributeComp == nullptr) {
		return kServiceUnavailable;  // 缺必需组件 = 服务端故障,FindComp 已记错误
	}
	auto& comp = *attributeComp;
	const auto* scheme = ActiveScheme(comp);
	if (scheme == nullptr) {
		return kAttributeSchemeNotFound;
	}

	// 职业专属方案优先,缺则用 class_id=0 的通用兜底
	const AttributeAutoPlanTable* plan = nullptr;
	for (const auto classId : {PlayerClassId(player), 0u}) {
		for (const auto* row : AttributeAutoPlanTableManager::Instance().GetByClassId(classId)) {
			if (row->pool_id() == poolId) {
				plan = row;
				break;
			}
		}
		if (plan != nullptr) {
			break;
		}
	}
	if (plan == nullptr || plan->dimension_size() == 0) {
		return kAttributeNoAutoPlan;
	}

	for (const auto* dim : AttributeDimensionTableManager::Instance().GetByPoolId(poolId)) {
		suggested[dim->id()] = AllocatedIn(*scheme, dim->id());
	}
	std::vector<uint32_t> order;
	std::vector<uint32_t> weights;
	for (int i = 0; i < plan->dimension_size(); ++i) {
		const auto dimensionId = plan->dimension(i);
		if (suggested.find(dimensionId) == suggested.end()) {
			continue;  // 表配错池的维度直接忽略
		}
		order.push_back(dimensionId);
		weights.push_back(i < plan->weight_size() ? plan->weight(i) : 1);
	}
	// 剩余点与 Allocate 同一个判定(加点统一规则 4):建议能原样提交通过校验。
	const auto remaining = EvaluatePool(player, comp, scheme, *pool).remaining;
	if (remaining == 0) {
		return kAttributeNothingToChange;
	}
	attributerules::DistributePoints(ToRule(*pool), order, weights, remaining, suggested);
	return kSuccess;
}

uint32_t PlayerAttributeSystem::CreateScheme(entt::entity player, const std::string& name, uint32_t& schemeId) {
	schemeId = 0;
	if (const auto err = CheckWritable(player); err != kSuccess) {
		return err;
	}
	auto* attributeComp = FindComp(player);
	if (attributeComp == nullptr) {
		return kServiceUnavailable;  // 缺必需组件 = 服务端故障,FindComp 已记错误
	}
	auto& comp = *attributeComp;
	if (static_cast<uint32_t>(comp.schemes_size()) >= MaxSchemesFor(player)) {
		return kAttributeSchemeLimitReached;
	}
	std::string finalName;
	if (name.empty()) {
		finalName = DefaultSchemeName(static_cast<uint32_t>(comp.schemes_size()) + 1);
	} else {
		if (const auto nameErr = ValidateAttrSchemeName(name); nameErr != kSuccess) {
			return nameErr;
		}
		finalName = name;
	}
	const auto cost = CreateSchemeCostFor(comp);
	if (cost > 0) {
		if (!CurrencySystem::CanAffordGoldWithBind(player, static_cast<int64_t>(cost))) {
			return kAttributeGoldNotEnough;
		}
		if (const auto err = CurrencySystem::DeductGoldPreferBind(player, static_cast<int64_t>(cost));
			err != kSuccess) {
			return err;
		}
	}
	auto* scheme = comp.add_schemes();
	schemeId = comp.next_scheme_id();
	scheme->set_scheme_id(schemeId);
	scheme->set_name(finalName);
	comp.set_next_scheme_id(schemeId + 1);
	LOG_INFO << "[PlayerAttribute] New scheme created: player_id=" << tlsEcs.GetPlayerId(player) << " scheme=" << schemeId
			 << " cost_gold=" << cost;
	return kSuccess;
}

uint32_t PlayerAttributeSystem::SwitchScheme(entt::entity player, uint32_t schemeId, bool recalculate) {
	if (const auto err = CheckWritable(player); err != kSuccess) {
		return err;
	}
	auto* attributeComp = FindComp(player);
	if (attributeComp == nullptr) {
		return kServiceUnavailable;  // 缺必需组件 = 服务端故障,FindComp 已记错误
	}
	auto& comp = *attributeComp;
	if (FindScheme(comp, schemeId) == nullptr) {
		return kAttributeSchemeNotFound;
	}
	if (comp.active_scheme_id() == schemeId) {
		return kAttributeSchemeAlreadyActive;
	}
	const auto now = TimeSystem::NowSecondsUTC();
	if (const auto* rule = RuleRow(); rule != nullptr && rule->switch_cooldown_seconds() > 0 &&
									  comp.last_switch_time() + rule->switch_cooldown_seconds() > now) {
		return kAttributeSchemeSwitchCooldown;
	}
	comp.set_active_scheme_id(schemeId);
	comp.set_last_switch_time(now);
	if (recalculate) {
		Recalculate(player, RecalcReason::kSchemeSwitch);
	}
	LOG_INFO << "[PlayerAttribute] Scheme switched: player_id=" << tlsEcs.GetPlayerId(player) << " scheme=" << schemeId;
	return kSuccess;
}

uint32_t PlayerAttributeSystem::RenameScheme(entt::entity player, uint32_t schemeId, const std::string& name) {
	// 与其它写操作同一道门(跨 zone 冻结 / 战斗在途拒绝):改名虽不影响数值,
	// 但设计文档 §5 承诺"战斗在途拒绝一切写",不给协议层留特例
	if (const auto err = CheckWritable(player); err != kSuccess) {
		return err;
	}
	if (const auto nameErr = ValidateAttrSchemeName(name); nameErr != kSuccess) {
		return nameErr;
	}
	auto* attributeComp = FindComp(player);
	if (attributeComp == nullptr) {
		return kServiceUnavailable;  // 缺必需组件 = 服务端故障,FindComp 已记错误
	}
	auto& comp = *attributeComp;
	auto* scheme = FindScheme(comp, schemeId);
	if (scheme == nullptr) {
		return kAttributeSchemeNotFound;
	}
	scheme->set_name(name);
	return kSuccess;
}

bool PlayerAttributeSystem::FillSchemeAllocationSummary(entt::entity player, uint32_t schemeId,
														SchemeAllocationSummary& out) {
	out = SchemeAllocationSummary{};
	if (CheckAttributeInputs(player) != kSuccess) {
		return false;
	}
	const auto* pool = PrimaryPlayerPool();
	if (pool == nullptr) {
		return false;
	}
	const auto& comp = tlsEcs.actorRegistry.get<PlayerAttributeComp>(player);
	const AttributeScheme* scheme = nullptr;
	for (const auto& s : comp.schemes()) {
		if (s.scheme_id() == schemeId) {
			scheme = &s;
			break;
		}
	}
	const auto state = EvaluatePool(player, comp, scheme, *pool);
	out.totalPoints = state.total;
	out.remaining = state.remaining;
	for (const auto* dim : AttributeDimensionTableManager::Instance().GetByPoolId(pool->id())) {
		out.allocated[dim->id()] = scheme != nullptr ? AllocatedIn(*scheme, dim->id()) : 0u;
	}
	return true;
}

uint64_t PlayerAttributeSystem::PlayerPoolResetCostGold(entt::entity player) {
	if (CheckAttributeInputs(player) != kSuccess) {
		return 0;
	}
	const auto* pool = PrimaryPlayerPool();
	if (pool == nullptr) {
		return 0;
	}
	const auto& comp = tlsEcs.actorRegistry.get<PlayerAttributeComp>(player);
	const auto* scheme = ActiveScheme(comp);
	const auto state = EvaluatePool(player, comp, scheme, *pool);
	return ResetCostFor(player, *pool, state);
}

uint64_t PlayerAttributeSystem::SwitchCooldownUntil(entt::entity player) {
	if (!tlsEcs.actorRegistry.valid(player)) {
		return 0;
	}
	const auto* comp = tlsEcs.actorRegistry.try_get<PlayerAttributeComp>(player);
	const auto* rule = RuleRow();
	if (comp == nullptr || rule == nullptr || rule->switch_cooldown_seconds() == 0) {
		return 0;
	}
	return comp->last_switch_time() + rule->switch_cooldown_seconds();
}

uint32_t PlayerAttributeSystem::ActiveSchemeId(entt::entity player) {
	if (!tlsEcs.actorRegistry.valid(player)) {
		return 0;
	}
	const auto* comp = tlsEcs.actorRegistry.try_get<PlayerAttributeComp>(player);
	return comp != nullptr ? comp->active_scheme_id() : 0u;
}

uint32_t PlayerAttributeSystem::PrepareSchemeAllocation(entt::entity player, uint32_t schemeId,
														const std::map<uint32_t, uint32_t>& target,
														bool resetIfNeeded, PreparedSchemeAllocation& prepared) {
	prepared = PreparedSchemeAllocation{};
	if (const auto err = CheckWritable(player); err != kSuccess) {
		return err;
	}
	const auto* pool = PrimaryPlayerPool();
	if (pool == nullptr) {
		return kAttributePoolNotFound;
	}
	const auto* comp = FindComp(player);
	if (comp == nullptr) {
		return kServiceUnavailable;
	}
	const AttributeScheme* existing = nullptr;
	for (const auto& s : comp->schemes()) {
		if (s.scheme_id() == schemeId) {
			existing = &s;
			break;
		}
	}
	std::map<uint32_t, uint32_t> current;
	for (const auto* dim : AttributeDimensionTableManager::Instance().GetByPoolId(pool->id())) {
		current[dim->id()] = existing != nullptr ? AllocatedIn(*existing, dim->id()) : 0u;
	}
	for (const auto& [dimId, want] : target) {
		if (!current.contains(dimId)) {
			return kSkillLoadoutAttributeInvalid;
		}
		if (pool->dimension_cap() > 0 && want > pool->dimension_cap()) {
			return kSkillLoadoutAttributeInvalid;
		}
	}
	const auto state = EvaluatePool(player, *comp, existing, *pool);
	uint64_t newKnownUsed = 0;
	bool decreased = false;
	bool changed = false;
	for (const auto& [dimId, curVal] : current) {
		const auto it = target.find(dimId);
		const uint32_t want = it != target.end() ? it->second : 0u;
		newKnownUsed += want;
		if (want < curVal) {
			decreased = true;
		}
		if (want != curVal) {
			changed = true;
		}
		prepared.target[dimId] = want;
	}
	if (!attributerules::IsUnlocked(ToRule(*pool), PlayerLevel(player)) && newKnownUsed > 0) {
		return kSkillLoadoutAttributeInvalid;
	}
	if (newKnownUsed > state.total || state.stored.foreignUsed > state.total - newKnownUsed) {
		return kSkillLoadoutAttributeInvalid;
	}
	const bool needsReset = decreased || (!state.effective && changed);
	if (needsReset) {
		if (!resetIfNeeded) {
			return kSkillLoadoutAttributeResetRequired;
		}
		const uint64_t resetCost = state.stored.knownUsed > 0 ? ResetCostFor(player, *pool, state) : 0u;
		if (resetCost > 0 && !CurrencySystem::CanAffordGoldWithBind(player, static_cast<int64_t>(resetCost))) {
			return kAttributeGoldNotEnough;
		}
		prepared.needsReset = true;
		prepared.resetCostGold = resetCost;
	}
	prepared.poolId = pool->id();
	return kSuccess;
}

uint32_t PlayerAttributeSystem::CommitSchemeAllocationAndSwitch(entt::entity player, uint32_t schemeId,
																const std::string& schemeName,
																bool applyAllocation,
																const PreparedSchemeAllocation& prepared,
																std::string& notice) {
	notice.clear();
	auto* comp = tlsEcs.actorRegistry.try_get<PlayerAttributeComp>(player);
	if (comp == nullptr) {
		return applyAllocation ? kServiceUnavailable : kSuccess;
	}
	if (applyAllocation && prepared.needsReset && prepared.resetCostGold > 0) {
		if (const auto err = CurrencySystem::DeductGoldPreferBind(player, static_cast<int64_t>(prepared.resetCostGold));
			err != kSuccess) {
			return err;
		}
	}
	auto* scheme = FindOrCreateUnifiedScheme(*comp, schemeId, schemeName);
	if (!schemeName.empty()) {
		scheme->set_name(schemeName);
	}
	if (applyAllocation) {
		for (const auto& [dimId, want] : prepared.target) {
			if (want == 0) {
				scheme->mutable_allocated()->erase(dimId);
			} else {
				(*scheme->mutable_allocated())[dimId] = want;
			}
		}
		LOG_INFO << "[PlayerAttribute] Unified loadout allocation saved: player_id=" << tlsEcs.GetPlayerId(player)
				 << " scheme=" << schemeId << " reset_gold=" << prepared.resetCostGold;
	}
	if (comp->active_scheme_id() != schemeId) {
		const auto now = TimeSystem::NowSecondsUTC();
		const auto* rule = RuleRow();
		if (rule != nullptr && rule->switch_cooldown_seconds() > 0 &&
			comp->last_switch_time() + rule->switch_cooldown_seconds() > now) {
			notice = localization::Encode(localization::kServerAttrUnifiedSaveCooldownNotice);
		} else {
			comp->set_active_scheme_id(schemeId);
			comp->set_last_switch_time(now);
		}
	}
	return kSuccess;
}

void PlayerAttributeSystem::TrySyncLinkedScheme(entt::entity player, uint32_t schemeId,
												const std::string& schemeName, std::string& notice) {
	notice.clear();
	auto* comp = tlsEcs.actorRegistry.try_get<PlayerAttributeComp>(player);
	if (comp == nullptr) {
		return;
	}
	auto* scheme = FindOrCreateUnifiedScheme(*comp, schemeId, schemeName);
	if (!schemeName.empty() && scheme->name().empty()) {
		scheme->set_name(schemeName);
	}
	if (comp->active_scheme_id() == schemeId) {
		return;
	}
	const auto now = TimeSystem::NowSecondsUTC();
	const auto* rule = RuleRow();
	if (rule != nullptr && rule->switch_cooldown_seconds() > 0 &&
		comp->last_switch_time() + rule->switch_cooldown_seconds() > now) {
		notice = localization::Encode(localization::kServerAttrSyncLinkedCooldownNotice);
		return;
	}
	comp->set_active_scheme_id(schemeId);
	comp->set_last_switch_time(now);
}

uint32_t PlayerAttributeSystem::GmSetLevel(entt::entity player, uint32_t level) {
	if (const auto err = CheckWritable(player); err != kSuccess) {
		return err;
	}
	if (!playerlevel::IsValidLevel(level)) {
		return kInvalidParameter;
	}
	// LevelComp 由 Unmarshal 挂上(存档字段),这里只取不建:补建出的等级组件会被下一次存盘写回 DB。
	auto* levelCompPtr = tlsEcs.actorRegistry.try_get<LevelComp>(player);
	if (levelCompPtr == nullptr) {
		LOG_ERROR << "[PlayerAttribute] LevelComp missing (load path incomplete?); GM set level rejected: entity="
				  << entt::to_integral(player) << " player_id=" << tlsEcs.GetPlayerId(player);
		return kServiceUnavailable;
	}
	auto& levelComp = *levelCompPtr;
	// 写前取存储原值(player_level_rules.h 允许直读 LevelComp 的四处之一)。GM 是绝对设值:
	// 存储等级超上限(新版本提高上限后回滚 / 混版本带进来,读路径按上限生效、原值照常携带)时,这一下会把
	// 携带的等级覆写掉且不可恢复。GM 只在 dev/test 开放,这里留痕不拦。
	const auto oldLevel = levelComp.level();  // 直读存储等级:GmSetLevel(写前取旧值)
	if (oldLevel > playerlevel::kMaxLevel) {
		LOG_WARN << "[PlayerAttribute] GM level set overwrites a carried stored level above the cap: player_id="
				 << tlsEcs.GetPlayerId(player) << " stored_level=" << oldLevel << " cap=" << playerlevel::kMaxLevel
				 << " new_level=" << level;
	}
	levelComp.set_level(level);
	LOG_INFO << "[PlayerAttribute] GM level set: player_id=" << tlsEcs.GetPlayerId(player) << " " << oldLevel << " -> " << level;

	Recalculate(player, RecalcReason::kLevelChanged);
	PushPanel(player);
	PetSystem::RecalculateAll(player, PetSystem::RecalcReason::kLevelChanged);
	PetSystem::PushList(player);
	const ConditionEvent progress{player,
		static_cast<uint32_t>(eConditionType::kConditionLevelUp), {level}, level};
	PlayerMissionSystem::OnCondition(player, progress);
	PlayerLifecycleSystem::RequestKeyProgressSave(player, "level_changed");
	return kSuccess;
}

std::vector<battleprogression::LevelExpRow> PlayerAttributeSystem::LoadLevelExpRows() {
	std::vector<battleprogression::LevelExpRow> rows;
	const auto& data = PlayerLevelExpTableManager::Instance().FindAll().data();
	rows.reserve(static_cast<size_t>(data.size()));
	for (const auto& entry : data) {
		rows.push_back({entry.id(), entry.required_total_exp()});
	}
	std::sort(rows.begin(), rows.end(), [](const auto& a, const auto& b) { return a.level < b.level; });
	return rows;
}

std::vector<battleprogression::ModeRewardRow> PlayerAttributeSystem::LoadBattleProgressionRewards() {
	std::vector<battleprogression::ModeRewardRow> rows;
	const auto& data = BattleProgressionRewardTableManager::Instance().FindAll().data();
	rows.reserve(static_cast<size_t>(data.size()));
	for (const auto& entry : data) {
		rows.push_back({entry.match_mode(), entry.difficulty(), entry.outcome_tier(),
						entry.exp_gain(), entry.silver_gain()});
	}
	return rows;
}

bool PlayerAttributeSystem::LoadWeeklySilverRule(battleprogression::WeeklySilverRule& out) {
	const auto [row, err] = BattleProgressionRuleTableManager::Instance().FindByIdSilent(1);
	if (row == nullptr) {
		return false;
	}
	out.softCap = row->weekly_silver_soft_cap();
	out.diminishedRatePermyriad = row->diminished_rate_permyriad();
	out.hardCap = row->weekly_silver_hard_cap();
	return true;
}

bool PlayerAttributeSystem::ValidateProgressionTables() {
	const auto expRows = LoadLevelExpRows();
	if (!battleprogression::ValidateLevelExpRows(expRows)) {
		LOG_ERROR << "[PlayerProgression] PlayerLevelExp table validation failed: rows=" << expRows.size()
				  << " expected=" << playerlevel::kMaxLevel;
		return false;
	}
	const auto rewards = LoadBattleProgressionRewards();
	if (rewards.empty()) {
		LOG_ERROR << "[PlayerProgression] BattleProgressionReward table is empty";
		return false;
	}
	for (const auto& row : rewards) {
		if (row.outcomeTier != battleprogression::kOutcomeTierWin &&
			row.outcomeTier != battleprogression::kOutcomeTierQualifiedNonWin) {
			LOG_ERROR << "[PlayerProgression] BattleProgressionReward invalid outcome_tier=" << row.outcomeTier
					  << " match_mode=" << row.matchMode;
			return false;
		}
		if (battleprogression::IsGuildWarMode(row.matchMode) && row.silverGain != 0) {
			LOG_ERROR << "[PlayerProgression] BattleProgressionReward guild war mode must have silver_gain=0: match_mode="
					  << row.matchMode << " silver_gain=" << row.silverGain;
			return false;
		}
	}
	// 查不到奖励行时结算不报错，只是这一局经验、银两都是 0，玩家白打一场也没人知道，所以缺行在这里就拒绝。
	const auto hasReward = [&rewards](uint32_t matchMode, uint32_t outcomeTier) {
		if (battleprogression::FindModeReward(rewards, matchMode, /*difficulty=*/0, outcomeTier) != nullptr) {
			return true;
		}
		LOG_ERROR << "[PlayerProgression] BattleProgressionReward row missing: match_mode=" << matchMode
				  << " difficulty=0 outcome_tier=" << outcomeTier;
		return false;
	};
	for (const uint32_t matchMode : battleprogression::kPvpProgressionModes) {
		if (!hasReward(matchMode, battleprogression::kOutcomeTierWin) ||
			!hasReward(matchMode, battleprogression::kOutcomeTierQualifiedNonWin)) {
			return false;
		}
	}
	for (const uint32_t matchMode : battleprogression::kWinOnlyProgressionModes) {
		if (!hasReward(matchMode, battleprogression::kOutcomeTierWin)) {
			return false;
		}
	}
	battleprogression::WeeklySilverRule rule;
	if (!LoadWeeklySilverRule(rule) || !battleprogression::ValidateWeeklySilverRule(rule)) {
		LOG_ERROR << "[PlayerProgression] BattleProgressionRule table (id=1) missing or invalid";
		return false;
	}
	return true;
}

bool PlayerAttributeSystem::ApplyBattleExpAndLevelUp(entt::entity player, uint64_t expGain,
													 battleprogression::LevelProgressResult& out) {
	out = battleprogression::LevelProgressResult{};
	if (!tlsEcs.actorRegistry.valid(player)) {
		return false;
	}
	auto* levelComp = tlsEcs.actorRegistry.try_get<LevelComp>(player);
	if (levelComp == nullptr) {
		return false;
	}
	const uint32_t storedLevel = levelComp->level();  // 直读存储等级:经验升级
	const auto expRows = LoadLevelExpRows();
	if (!battleprogression::ResolveLevelForExp(storedLevel, levelComp->total_exp(), expGain, expRows, out)) {
		return false;
	}
	if (expGain > 0) {
		levelComp->set_total_exp(out.totalExpAfter);
	}
	if (out.leveledUp) {
		levelComp->set_level(out.storedLevelAfter);
		LOG_INFO << "[PlayerAttribute] Player leveled up via battle exp: player_id=" << tlsEcs.GetPlayerId(player)
				 << " " << out.levelBefore << " -> " << out.levelAfter
				 << " total_exp=" << out.totalExpAfter;
		Recalculate(player, RecalcReason::kLevelChanged);
		PetSystem::RecalculateAll(player, PetSystem::RecalcReason::kLevelChanged);
		for (uint32_t reached = out.levelBefore + 1; reached <= out.levelAfter; ++reached) {
			const ConditionEvent progress{player,
				static_cast<uint32_t>(eConditionType::kConditionLevelUp), {reached}, reached};
			PlayerMissionSystem::OnCondition(player, progress);
		}
	}
	return true;
}

void PlayerAttributeSystem::PushPanel(entt::entity player) {
	// 面板建不出来(实体无效 / 缺必需组件)就不推:客户端按整体覆盖处理面板,
	// 推一张空面板等于把真实数据抹掉。缺组件的错误 BuildPanel 已记过。
	AttributePanelChangedS2C message;
	if (BuildPanel(player, *message.mutable_panel()) != kSuccess) {
		return;
	}
	SendToPlayerClient(SceneAttributeClientPlayerNotifyAttributePanelChangedMessageId, message, player);
}
