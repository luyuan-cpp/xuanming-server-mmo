#include "player_skill.h"
#include "player_support_effects.h"

#include <algorithm>
#include <limits>
#include <map>
#include <unordered_set>
#include <vector>

#include "muduo/base/Logging.h"
#include "engine/core/time/system/time.h"
#include "engine/core/type_define/player_guid_comp.h"
#include "battle/system/player_battle.h"
#include "modules/currency/constants/currency.h"
#include "modules/currency/system/currency_system.h"
#include "player/comp/player_frozen_comp.h"
#include "player/comp/player_ownership_comp.h"  // PlayerTravelHandoffComp
#include "localization/server_text_ids.h"
#include "player/system/afk_pass.h"
#include "player/system/client_request_ledger.h"
#include "player/system/player_attribute.h"
#include "player/system/player_craft.h"
#include "player/system/player_level_rules.h"
#include "player/system/player_lifecycle.h"
#include "player/system/player_mutability.h"
#include "player/system/player_season.h"
#include "player/system/scheme_name_rules.h"
#include "player/system/skill_loadout_rules.h"
#include "player/system/utility_expand_rule.h"
#include "services/battle/constants/turn_battle_constants.h"
#include "services/battle/constants/wuxing_expansion_rules.h"
#include "services/battle/system/class_skill_rules.h"
#include "services/battle/system/season_rules.h"
#include "table/code/buff_table.h"
#include "table/code/class_table.h"
#include "table/code/skill_table.h"
#include "table/proto/tip/common_error_tip.pb.h"
#include "table/proto/tip/season_error_tip.pb.h"
#include "table/proto/tip/skill_error_tip.pb.h"
#include "proto/battle/battle_data.pb.h"
#include "proto/common/component/actor_comp.pb.h"
#include "proto/common/component/player_attribute_comp.pb.h"
#include "proto/common/component/player_comp.pb.h"
#include "proto/common/component/player_skill_comp.pb.h"
#include "proto/common/rollback/transaction_log.pb.h"
#include "proto/scene/player_skill.pb.h"
#include <thread_context/ecs_context.h>

namespace
{
	uint64_t GuidForLog(entt::entity player)
	{
		const auto *guid = tlsEcs.actorRegistry.try_get<PlayerGuidComp>(player);
		return guid != nullptr ? guid->value : 0;
	}

	// 职业与等级是技能判定的两项持久输入,都由加载挂上(PlayerDatabaseMessageFieldsUnmarshal;组件访问规则)。
	// 缺任一项是加载不变量被破坏:记 ERROR 并返回 false,调用方按 fail-closed 处理 —— 没有技能、没有被动、
	// 不补发初始技能。不按 0 号职业 / 1 级补默认值继续算:那样故障会变成「技能少了、等级低了」,看不出是加载出了错。
	bool HasClassAndLevel(entt::entity player, const char *where)
	{
		const auto &registry = tlsEcs.actorRegistry;
		if (registry.all_of<PlayerUint32Comp, LevelComp>(player))
		{
			return true;
		}
		LOG_ERROR << "[PlayerSkill] " << where << " skipped: persisted input missing (load invariant broken), player_id="
				  << GuidForLog(player) << " has_class=" << registry.all_of<PlayerUint32Comp>(player)
				  << " has_level=" << registry.all_of<LevelComp>(player);
		return false;
	}

	// 下面两个取值函数的调用方都已确认组件在:HasClassAndLevel,或 BuildSkillBook / UpgradeSkill 开头的 all_of。
	uint32_t PlayerClassId(entt::entity player)
	{
		return tlsEcs.actorRegistry.get<PlayerUint32Comp>(player).class_();
	}

	// 玩法用的角色等级 = CappedLevel(存储等级):新号加载时 LevelComp 还是 0(InitPlayerFromAllData 随后才写 1)
	// 按 1 级算;超过本版本 kMaxLevel 的存储等级(新版本写入 / 上限下调)按上限算,存储值原样携带不改写。
	uint32_t PlayerLevel(entt::entity player)
	{
		return playerlevel::CappedLevel(tlsEcs.actorRegistry.get<LevelComp>(player).level());
	}

	const SkillTable *FindSkillRow(uint32_t skillTableId)
	{
		if (skillTableId == 0)
		{
			return nullptr;
		}
		return SkillTableManager::Instance().FindByIdSilent(skillTableId).first;
	}

	uint32_t ActiveSeasonIdNow()
	{
		return PlayerSeasonSystem::ActiveSeasonId(TimeSystem::NowMillisecondsUTC());
	}

	bool IsActiveSeasonalPlayerSkill(const SkillTable &row, uint32_t activeSeasonId)
	{
		return row.season_id() != 0 && activeSeasonId != 0 && row.season_id() == activeSeasonId &&
			   PlayerSkillSystem::IsFreeSkillFor(row, 1);
	}

	// 条目对当前职业是否生效(class-skills.md §3.2)。不生效的条目留在存档里、但所有读路径都当它不存在:
	// 别的职业的职业技能(转职后)与职业技能上线前发下的旧占位技能都属于这一类 —— 不删,是为了不静默丢掉
	// 玩家已经花过钱的等级,以后做转职 / 返还时还查得到。
	// 旧占位技能(class_id = 0、battle_model = 0)是调试数值(固定伤害 100 × 等级),对任何职业都不生效,
	// 包括表里没有的职业与 0 号职业:class_id 要非零才比对。
	bool IsActiveFor(const SkillTable &row, uint32_t classId)
	{
		if (row.battle_model() != 0)
		{
			return PlayerSkillSystem::IsFreeSkillFor(row, 1);
		}
		return row.class_id() != 0 && row.class_id() == classId;
	}

	PlayerSkillComp *FindEntry(PlayerSkillListComp &list, uint32_t skillTableId)
	{
		for (auto &skill : *list.mutable_skill_list())
		{
			if (skill.skill_table_id() == skillTableId)
			{
				return &skill;
			}
		}
		return nullptr;
	}

	const PlayerSkillComp *FindEntry(const PlayerSkillListComp &list, uint32_t skillTableId)
	{
		for (const auto &skill : list.skill_list())
		{
			if (skill.skill_table_id() == skillTableId)
			{
				return &skill;
			}
		}
		return nullptr;
	}

	uint32_t StoredRank(const PlayerSkillListComp &list, uint32_t skillTableId)
	{
		const auto *entry = FindEntry(list, skillTableId);
		return entry != nullptr ? entry->rank() : 0;
	}

	// 生效等级 = min(存储重数, RankLimit(角色等级)),RankLimit 不超过本版本 max_rank:存储重数高于上限
	// (新版本写入 / 上限下调)时原样携带、按上限生效;rank 0 与未学同义,生效为 0
	uint32_t EffectiveRankOf(const SkillTable &row, uint32_t storedRank, uint32_t playerLevel)
	{
		return classskill::EffectiveRank(storedRank, playerLevel, row.unlock_level(), row.max_rank());
	}

	// 一条已拥有的条目现在能不能用:对当前职业生效,且生效等级 > 0
	bool IsUsable(const SkillTable &row, const PlayerSkillComp &entry, uint32_t classId, uint32_t playerLevel)
	{
		return IsActiveFor(row, classId) && EffectiveRankOf(row, entry.rank(), playerLevel) > 0;
	}

	// 战斗 / 结算在途、跨 zone 冻结、交接已发起、退出在途或无归属围栏:技能等级是持久化数据,这些窗口里不写。
	// 可写回 kSuccess,否则回 kSkillUpgradeBusy。
	uint32_t CheckSkillWritable(entt::entity player)
	{
		if (PlayerBattleSystem::IsInBattle(player))
		{
			return kSkillUpgradeBusy;
		}
		if (!player_mutability::IsPlayerMutable(player))
		{
			return kSkillUpgradeBusy;
		}
		return kSuccess;
	}

	// 回的是 stop_tip_id 的取值:没有停止原因时为 0(协议约定「按请求次数全部修成为 0」),不是成功码。
	uint32_t StopTipOf(classskill::UpgradeStop stop)
	{
		switch (stop)
		{
		case classskill::UpgradeStop::kMaxRank:
			return kSkillMaxRankReached;
		case classskill::UpgradeStop::kLevelLimit:
			return kSkillLevelNotEnough;
		case classskill::UpgradeStop::kGold:
			return kSkillGoldNotEnough;
		case classskill::UpgradeStop::kNone:
		case classskill::UpgradeStop::kCount:
			break;
		}
		return 0;
	}

	uint32_t MapLoadoutError(skillloadout::Error err)
	{
		switch (err)
		{
		case skillloadout::Error::None:
			return kSuccess;
		case skillloadout::Error::InvalidScheme:
		case skillloadout::Error::InvalidRoleTag:
			return kSkillLoadoutSchemeInvalid;
		case skillloadout::Error::NotLearned:
			return kSkillLoadoutNotLearned;
		case skillloadout::Error::SlotLimitReached:
			return kSkillLoadoutSlotLimitReached;
		case skillloadout::Error::ExclusiveConflict:
			return kSkillLoadoutConflict;
		case skillloadout::Error::WrongCategory:
		case skillloadout::Error::DuplicateSkill:
		default:
			return kInvalidParameter;
		}
	}

	const SkillLoadoutScheme *FindLoadoutScheme(const PlayerSkillListComp &list, uint32_t schemeId)
	{
		for (const auto &scheme : list.loadout_schemes())
		{
			if (scheme.scheme_id() == schemeId)
			{
				return &scheme;
			}
		}
		return nullptr;
	}

	SkillLoadoutScheme *FindOrCreateLoadoutScheme(PlayerSkillListComp &list, uint32_t schemeId)
	{
		for (auto &scheme : *list.mutable_loadout_schemes())
		{
			if (scheme.scheme_id() == schemeId)
			{
				return &scheme;
			}
		}
		auto *created = list.add_loadout_schemes();
		created->set_scheme_id(schemeId);
		created->set_role_tag(0);
		return created;
	}

	// 计算当前生效的非主动战法集合（被动 / 追击 / 开场）：
	//   - active_loadout_scheme_id == 0（未自定义前）：全量已学且无互斥冲突（同 exclusive_group 按 ID 升序取首条）；
	//   - active_loadout_scheme_id in 1..3：严格按当前方案已装配且仍合法的战法生效。
	std::unordered_set<uint32_t> CollectEquippedNonActiveSkills(const PlayerSkillListComp &list, uint32_t classId,
																uint32_t level)
	{
		std::unordered_set<uint32_t> equipped;
		std::unordered_set<uint32_t> occupiedGroups;

		const auto canUseSkill = [&](uint32_t skillId) -> const SkillTable * {
			const auto *row = FindSkillRow(skillId);
			if (row == nullptr || row->battle_model() != 1 || row->season_id() != 0 || row->ability_kind() <= 1)
			{
				return nullptr;
			}
			const auto *entry = FindEntry(list, skillId);
			if (entry == nullptr || !IsUsable(*row, *entry, classId, level))
			{
				return nullptr;
			}
			return row;
		};

		if (skillloadout::ValidSchemeId(list.active_loadout_scheme_id()))
		{
			const auto *scheme = FindLoadoutScheme(list, list.active_loadout_scheme_id());
			if (scheme == nullptr)
			{
				return equipped;
			}
			const auto addFrom = [&](const google::protobuf::RepeatedField<uint32_t> &ids, uint32_t expectedKind,
									 size_t limit) {
				size_t count = 0;
				for (const uint32_t id : ids)
				{
					if (count >= limit)
					{
						break;
					}
					const auto *row = canUseSkill(id);
					if (row == nullptr || row->ability_kind() != expectedKind)
					{
						continue;
					}
					if (row->exclusive_group() != 0 && !occupiedGroups.insert(row->exclusive_group()).second)
					{
						continue;
					}
					if (equipped.insert(id).second)
					{
						++count;
					}
				}
			};
			addFrom(scheme->passive_skill_ids(), 2u, skillloadout::kMaxPassiveSlots);
			addFrom(scheme->pursuit_skill_ids(), 3u, skillloadout::kMaxPursuitSlots);
			addFrom(scheme->opening_skill_ids(), 4u, skillloadout::kMaxOpeningSlots);
			return equipped;
		}

		// 兼容态（未手动启用自定义方案）：按 skill_table_id 升序全部生效，仅拦截同 exclusive_group 互斥冲突。
		std::vector<uint32_t> learnedIds;
		for (const auto &entry : list.skill_list())
		{
			if (canUseSkill(entry.skill_table_id()) != nullptr)
			{
				learnedIds.push_back(entry.skill_table_id());
			}
		}
		std::sort(learnedIds.begin(), learnedIds.end());
		for (const uint32_t id : learnedIds)
		{
			const auto *row = FindSkillRow(id);
			if (row == nullptr)
			{
				continue;
			}
			if (row->exclusive_group() != 0 && !occupiedGroups.insert(row->exclusive_group()).second)
			{
				continue;
			}
			equipped.insert(id);
		}
		return equipped;
	}

	uint32_t MapRentError(skillloadout::RentError err)
	{
		switch (err)
		{
		case skillloadout::RentError::None:
			return kSuccess;
		case skillloadout::RentError::SlotsInvalid:
			return kSkillLoadoutRentSlotsInvalid;
		case skillloadout::RentError::StackLimit:
			return kSkillLoadoutRentStackLimit;
		case skillloadout::RentError::InvalidParam:
		default:
			return kInvalidParameter;
		}
	}

	uint32_t FreeSchemesFor(entt::entity player)
	{
		const uint32_t level = tlsEcs.actorRegistry.all_of<LevelComp>(player) ? PlayerLevel(player) : 1u;
		return skillloadout::FreeSchemesForLevel(level);
	}

	uint32_t UnlockedSchemesFor(entt::entity player, uint64_t nowUnixSec)
	{
		const uint32_t freeSchemes = FreeSchemesFor(player);
		const bool lightCardActive = AfkPassSystem::IsActive(player, nowUnixSec);
		const auto *list = tlsEcs.actorRegistry.try_get<PlayerSkillListComp>(player);
		const uint32_t rented = list != nullptr ? list->rented_extra_slots() : 0u;
		const uint64_t expiresAt = list != nullptr ? list->rent_expires_at_sec() : 0u;
		return skillloadout::UnlockedSchemes(freeSchemes, lightCardActive, rented, expiresAt, nowUnixSec);
	}

	void FillLoadoutSnapshot(entt::entity player, const PlayerSkillListComp &list, uint32_t classId,
							 uint32_t level, uint64_t nowUnixSec, SkillLoadoutSnapshot &out)
	{
		out.Clear();
		const uint32_t freeSchemes = skillloadout::FreeSchemesForLevel(level);
		const bool lightCardActive = AfkPassSystem::IsActive(player, nowUnixSec);
		const uint32_t activeRented =
			skillloadout::ActiveRentedSlots(list.rented_extra_slots(), list.rent_expires_at_sec(), nowUnixSec);
		const uint32_t unlockedSchemes =
			skillloadout::UnlockedSchemes(freeSchemes, lightCardActive, list.rented_extra_slots(), list.rent_expires_at_sec(), nowUnixSec);
		const bool customEnabled = skillloadout::ValidSchemeId(list.active_loadout_scheme_id());
		out.set_custom_enabled(customEnabled);
		out.set_active_scheme_id(customEnabled ? list.active_loadout_scheme_id() : 1u);
		out.set_state_version(skillloadout::Version(list.loadout_state_version()));
		out.set_max_passive_slots(skillloadout::kMaxPassiveSlots);
		out.set_max_pursuit_slots(skillloadout::kMaxPursuitSlots);
		out.set_max_opening_slots(skillloadout::kMaxOpeningSlots);
		out.set_last_request_id(list.loadout_last_request_id());
		out.set_unlocked_schemes(unlockedSchemes);
		out.set_max_schemes(skillloadout::kMaxSchemes);
		out.set_free_schemes(freeSchemes);
		out.set_light_card_bonus_schemes(lightCardActive ? skillloadout::kLightCardBonusSchemes : 0u);
		out.set_rented_extra_slots(activeRented);
		out.set_rent_expires_at_sec(0u);
		out.set_server_now_sec(nowUnixSec);
		out.set_rent_unit_price_diamond(UtilityExpandRule().loadout_slot_price_diamond());
		out.set_rent_period_days(skillloadout::kRentPeriodDays);
		out.set_rent_max_remaining_days(skillloadout::kRentMaxRemainingDays);
		out.set_diamond_balance(CurrencySystem::GetBalance(player, kCurrencyDiamond));
		out.set_attribute_reset_cost_gold(PlayerAttributeSystem::PlayerPoolResetCostGold(player));
		out.set_attribute_switch_cooldown_until(PlayerAttributeSystem::SwitchCooldownUntil(player));
		out.set_active_attribute_scheme_id(PlayerAttributeSystem::ActiveSchemeId(player));

		for (uint32_t schemeId = 1; schemeId <= skillloadout::kMaxSchemes; ++schemeId)
		{
			const auto *stored = FindLoadoutScheme(list, schemeId);
			if (schemeId > unlockedSchemes && stored == nullptr)
			{
				continue;
			}
			auto *info = out.add_schemes();
			info->set_scheme_id(schemeId);
			info->set_name(stored != nullptr && !stored->name().empty() ? stored->name()
																		: skillloadout::DefaultSchemeName(schemeId));
			PlayerAttributeSystem::SchemeAllocationSummary attrSummary;
			if (PlayerAttributeSystem::FillSchemeAllocationSummary(player, schemeId, attrSummary))
			{
				for (const auto &[dimId, pts] : attrSummary.allocated)
				{
					(*info->mutable_attribute_allocated())[dimId] = pts;
				}
				info->set_attribute_remaining(attrSummary.remaining);
				info->set_attribute_total_points(attrSummary.totalPoints);
			}
			if (stored != nullptr)
			{
				info->set_role_tag(stored->role_tag());
				info->set_wuxing_element(stored->wuxing_element());
				info->set_yinyang_stance(stored->yinyang_stance());
				for (const uint32_t id : stored->passive_skill_ids()) info->add_passive_skill_ids(id);
				for (const uint32_t id : stored->pursuit_skill_ids()) info->add_pursuit_skill_ids(id);
				for (const uint32_t id : stored->opening_skill_ids()) info->add_opening_skill_ids(id);
			}
			else if (!customEnabled && schemeId == 1)
			{
				// 未自定义前为方案 1 生成一份建议初始装配（按 ID 升序填满 3 被动 / 1 追击 / 1 开场），便于客户端直接微调保存。
				std::vector<uint32_t> learnedIds;
				for (const auto &entry : list.skill_list())
				{
					const auto *row = FindSkillRow(entry.skill_table_id());
					if (row != nullptr && row->battle_model() == 1 && row->season_id() == 0 &&
						row->ability_kind() > 1 && IsUsable(*row, entry, classId, level))
					{
						learnedIds.push_back(entry.skill_table_id());
					}
				}
				std::sort(learnedIds.begin(), learnedIds.end());
				std::unordered_set<uint32_t> groups;
				for (const uint32_t id : learnedIds)
				{
					const auto *row = FindSkillRow(id);
					if (row == nullptr) continue;
					if (row->exclusive_group() != 0 && groups.contains(row->exclusive_group())) continue;
					bool added = false;
					if (row->ability_kind() == 2 &&
						static_cast<uint32_t>(info->passive_skill_ids_size()) < skillloadout::kMaxPassiveSlots)
					{
						info->add_passive_skill_ids(id);
						added = true;
					}
					else if (row->ability_kind() == 3 &&
							 static_cast<uint32_t>(info->pursuit_skill_ids_size()) < skillloadout::kMaxPursuitSlots)
					{
						info->add_pursuit_skill_ids(id);
						added = true;
					}
					else if (row->ability_kind() == 4 &&
							 static_cast<uint32_t>(info->opening_skill_ids_size()) < skillloadout::kMaxOpeningSlots)
					{
						info->add_opening_skill_ids(id);
						added = true;
					}
					if (added && row->exclusive_group() != 0)
					{
						groups.insert(row->exclusive_group());
					}
				}
			}
		}
	}

	void TryAutoSlotNewlyLearned(PlayerSkillListComp &list, const SkillTable &row)
	{
		if (row.battle_model() != 1 || row.season_id() != 0 || row.ability_kind() <= 1 ||
			!skillloadout::ValidSchemeId(list.active_loadout_scheme_id()))
		{
			return;
		}
		auto *scheme = FindOrCreateLoadoutScheme(list, list.active_loadout_scheme_id());
		auto *slotList = row.ability_kind() == 2 ? scheme->mutable_passive_skill_ids()
						 : row.ability_kind() == 3 ? scheme->mutable_pursuit_skill_ids()
												   : scheme->mutable_opening_skill_ids();
		const uint32_t limit = row.ability_kind() == 2 ? skillloadout::kMaxPassiveSlots
							   : row.ability_kind() == 3 ? skillloadout::kMaxPursuitSlots
														 : skillloadout::kMaxOpeningSlots;
		if (static_cast<uint32_t>(slotList->size()) >= limit)
		{
			return;
		}
		if (std::find(slotList->begin(), slotList->end(), row.id()) != slotList->end())
		{
			return;
		}
		if (row.exclusive_group() != 0)
		{
			const auto conflictsWith = [&](const google::protobuf::RepeatedField<uint32_t> &ids) {
				for (const uint32_t existingId : ids)
				{
					const auto *existing = FindSkillRow(existingId);
					if (existing != nullptr && existing->exclusive_group() == row.exclusive_group())
					{
						return true;
					}
				}
				return false;
			};
			if (conflictsWith(scheme->passive_skill_ids()) || conflictsWith(scheme->pursuit_skill_ids()) ||
				conflictsWith(scheme->opening_skill_ids()))
			{
				return;
			}
		}
		slotList->Add(row.id());
		std::sort(slotList->begin(), slotList->end());
	}

	// 附带增减益的持续回合(技能书展示用):effect[] 第一个 buff 行的时长换成回合
	uint32_t DurationRoundsOf(const SkillTable &row)
	{
		for (const auto buffId : row.effect())
		{
			const auto *buffRow = BuffTableManager::Instance().FindByIdSilent(buffId).first;
			if (buffRow == nullptr || buffRow->infinite_duration() != 0)
			{
				continue;
			}
			if (buffRow->battle_op() != 0 && buffRow->duration_rounds() > 0) return buffRow->duration_rounds();
			if (buffRow->duration() > 0) return turnbattle::RoundsFromSeconds(buffRow->duration());
		}
		return 0;
	}

	// 按 Class.skill 补初始技能(1 重,仍须到解锁等级),返回补了几条。种子只能是本职业用得上的技能,配错的不发。
	// rank 0 的条目与未学同义:种子已有这样一条时原地补到 1 重(复用条目,条目上的未知字段与位置不动),
	// 不另加一条。已学(rank >= 1)的不碰。幂等。
	uint32_t GrantInitialSkills(entt::entity player, PlayerSkillListComp &list)
	{
		if (!HasClassAndLevel(player, "Initial skill grant"))
		{
			return 0;
		}
		const auto classId = PlayerClassId(player);
		const auto *classRow = ClassTableManager::Instance().FindByIdSilent(classId).first;
		if (classRow == nullptr)
		{
			// 职业 0 / 表里没有的职业:没有种子可补(旧实现会遍历所有职业的种子,正是要修掉的行为)
			return 0;
		}
		const auto level = PlayerLevel(player);
		uint32_t granted = 0;
		for (const auto skillTableId : classRow->skill())
		{
			const auto *row = FindSkillRow(skillTableId);
			if (row == nullptr)
			{
				if (skillTableId != 0)
				{
					LOG_WARN << "[PlayerSkill] Class seed skill missing from Skill table: class_id=" << classId
							 << " skill_table_id=" << skillTableId;
				}
				continue;
			}
			auto *existing = FindEntry(list, skillTableId);
			if (existing != nullptr && existing->rank() > 0)
			{
				continue;
			}
			if (!IsActiveFor(*row, classId) || EffectiveRankOf(*row, 1, level) == 0)
			{
				// 种子配成别的职业的技能或旧占位技能 / 初始技能解锁等级配高了:是表错,不发(已有的 rank 0 条目也原样不动)
				LOG_WARN << "[PlayerSkill] Class seed skill cannot be learned: class_id=" << classId
						 << " skill_table_id=" << skillTableId << " skill_class=" << row->class_id()
						 << " unlock_level=" << row->unlock_level() << " level=" << level;
				continue;
			}
			auto *entry = existing;
			if (entry == nullptr)
			{
				entry = list.add_skill_list();
				entry->set_skill_table_id(skillTableId);
			}
			entry->set_rank(1);
			++granted;
			LOG_INFO << "[PlayerSkill] Initial skill granted: player_id=" << GuidForLog(player)
					 << " class_id=" << classId << " skill_table_id=" << skillTableId << " rank=" << entry->rank()
					 << " reused_entry=" << (existing != nullptr);
		}
		return granted;
	}
} // namespace

bool PlayerSkillSystem::IsClassSkill(const SkillTable &row)
{
	// 保留既有 API 名称；这里判断的是需要等级和现代规则的技能，不再等于职业锁。
	return row.class_id() != 0 || row.battle_model() == 1;
}

bool PlayerSkillSystem::IsFreeSkillFor(const SkillTable& row, uint32_t casterMask)
{
	return row.battle_model() == 1 && (row.caster_mask() & casterMask) != 0;
}

bool PlayerSkillSystem::IsPassiveSkill(const SkillTable &row)
{
	return row.battle_model() == 1 ? row.ability_kind() != 1 : !row.passive_stat().empty();
}

bool PlayerSkillSystem::IsTurnBattleCastable(const SkillTable &row)
{
	if (row.battle_model() != 0)
	{
		return row.battle_model() == 1 && row.ability_kind() == 1;
	}
	// 被动技能没有施放动作、开关技能是状态切换、持续施法依赖引擎已删除的相位概念;
	// 三者若进了快照,引擎会把它们当普通技能按 damage 表达式打出伤害。
	// 职业被动只能靠 passive_stat 认:被动位号是 0,导表器会把重复槽位里的 0 当空格丢掉,skill_type 里写不出来。
	if (IsPassiveSkill(row))
	{
		return false;
	}
	// 表里存的是位号(0..5)不是掩码,别和 scene 侧 eSkillType 的 1<<n 混用
	for (const auto skillTypeBit : row.skill_type())
	{
		if (skillTypeBit == turnbattle::kSkillTypeBitPassive ||
			skillTypeBit == turnbattle::kSkillTypeBitToggle ||
			skillTypeBit == turnbattle::kSkillTypeBitChannel)
		{
			return false;
		}
	}
	return true;
}

bool PlayerSkillSystem::IsConfiguredSkill(const uint32_t skillTableId)
{
	return skillTableId != 0 && SkillTableManager::Instance().Exists(skillTableId);
}

void PlayerSkillSystem::EnsureInitialSkills(entt::entity player)
{
	auto *list = tlsEcs.actorRegistry.try_get<PlayerSkillListComp>(player);
	if (list == nullptr)
	{
		LOG_ERROR << "[PlayerSkill] EnsureInitialSkills: PlayerSkillListComp missing (load path incomplete?), player_id="
				  << GuidForLog(player);
		return;
	}
	// 加载时 InitializeOnLoad 已经补过一次,这里通常什么都不加;真加了(种子表在两步之间热更)就补算被动
	if (GrantInitialSkills(player, *list) > 0)
	{
		PlayerAttributeSystem::Recalculate(player, PlayerAttributeSystem::RecalcReason::kSkillChanged);
	}
}

void PlayerSkillSystem::InitializeOnLoad(entt::entity player)
{
	auto *list = tlsEcs.actorRegistry.try_get<PlayerSkillListComp>(player);
	if (list == nullptr)
	{
		LOG_ERROR << "[PlayerSkill] InitializeOnLoad: PlayerSkillListComp missing, player_id=" << GuidForLog(player);
		return;
	}
	SanitizeSkillList(player);
	GrantInitialSkills(player, *list);
}

bool PlayerSkillSystem::HasSkill(entt::entity player, const uint32_t skillTableId)
{
	return CheckSkillUsable(player, skillTableId) == kSuccess;
}

uint32_t PlayerSkillSystem::CheckSkillUsable(entt::entity player, const uint32_t skillTableId)
{
	if (!tlsEcs.actorRegistry.valid(player))
	{
		return kEntityIsNull;
	}
	const auto *row = FindSkillRow(skillTableId);  // 0 与本版本表里查不到的 id 都是 nullptr
	if (row == nullptr)
	{
		return kInvalidTableId;
	}
	// 技能列表、职业、等级都是加载时挂上的持久数据:缺了是服务端故障,不能答成"没有这个技能"
	const auto *list = tlsEcs.actorRegistry.try_get<PlayerSkillListComp>(player);
	if (list == nullptr)
	{
		LOG_ERROR << "[PlayerSkill] Skill usability check skipped: PlayerSkillListComp missing (load invariant broken), "
				  << "player_id=" << GuidForLog(player);
		return kServiceUnavailable;
	}
	if (!HasClassAndLevel(player, "Skill usability check"))
	{
		return kServiceUnavailable;
	}
	if (row->season_id() != 0)
	{
		const uint32_t activeSeasonId = ActiveSeasonIdNow();
		if (!IsActiveSeasonalPlayerSkill(*row, activeSeasonId) ||
			seasonrules::EffectiveSeasonalSkillRank(PlayerLevel(player), row->unlock_level(), row->max_rank()) == 0)
		{
			return kInvalidTableId;
		}
		return kSuccess;
	}
	const auto *entry = FindEntry(*list, skillTableId);
	if (entry == nullptr || !IsUsable(*row, *entry, PlayerClassId(player), PlayerLevel(player)))
	{
		return kInvalidTableId;
	}
	return kSuccess;
}

bool PlayerSkillSystem::IsSceneCastTargetAllowed(const entt::entity player, const entt::entity target)
{
	return target == player || !tlsEcs.actorRegistry.valid(target) || !tlsEcs.actorRegistry.any_of<Player>(target);
}

uint32_t PlayerSkillSystem::EffectiveRank(entt::entity player, const uint32_t skillTableId)
{
	if (!tlsEcs.actorRegistry.valid(player))
	{
		return 0;
	}
	const auto *list = tlsEcs.actorRegistry.try_get<PlayerSkillListComp>(player);
	const auto *row = FindSkillRow(skillTableId);
	if (list == nullptr || row == nullptr || !IsClassSkill(*row) || !HasClassAndLevel(player, "EffectiveRank") ||
		!IsActiveFor(*row, PlayerClassId(player)))
	{
		return 0;
	}
	if (row->season_id() != 0)
	{
		return IsActiveSeasonalPlayerSkill(*row, ActiveSeasonIdNow())
				   ? seasonrules::EffectiveSeasonalSkillRank(PlayerLevel(player), row->unlock_level(), row->max_rank())
				   : 0u;
	}
	return EffectiveRankOf(*row, StoredRank(*list, skillTableId), PlayerLevel(player));
}

void PlayerSkillSystem::SanitizeSkillList(entt::entity player)
{
	auto *skillList = tlsEcs.actorRegistry.try_get<PlayerSkillListComp>(player);
	if (skillList == nullptr)
	{
		return;
	}

	// 只剔除与版本无关的坏记录(ID 为 0、重复 ID 保留首条);其余条目一律原样携带,加载期不按本版本的表改写
	// (docs/design/mixed-version-persist-field-protection.md §12.1 D5 / D6):以前这里会把职业技能重数压回 max_rank、
	// 删掉 rank 0 的职业技能、把通用技能的 rank 清 0,随下一次存盘落库;新版本调大上限或改了归属后回滚 scene,
	// 玩家修过的重数就再也回不来。现在这些值只在运行期按本版本的表解释:
	//   * 生效等级 = min(存储重数, RankLimit),上限之上的部分不生效(EffectiveRankOf);
	//   * rank 0 的职业技能与未学同义(修习复用这一条,初始种子原地补 1 重,见 GrantInitialSkills);
	//   * 旧占位技能一律不生效,写着的 rank 原样携带。
	PlayerSkillListComp sanitizedSkillList;
	std::unordered_set<uint32_t> seenSkillIds;
	bool changed = false;
	uint32_t unknownSkills = 0;
	uint32_t ranksAboveMax = 0;

	for (const auto &skill : skillList->skill_list())
	{
		const auto skillId = skill.skill_table_id();
		if (skillId == 0)
		{
			LOG_WARN << "Removing player skill with skill_table_id=0 entity=" << entt::to_integral(player);
			changed = true;
			continue;
		}

		if (!seenSkillIds.emplace(skillId).second)
		{
			LOG_WARN << "Removing duplicate player skill_table_id=" << skillId
					 << " entity=" << entt::to_integral(player);
			changed = true;
			continue;
		}

		sanitizedSkillList.add_skill_list()->CopyFrom(skill);

		// 本版本技能表查不到的技能**保留但不生效**(docs/design/mixed-version-persist-field-protection.md §12,第 5 批):
		// 新版本加了技能后回滚 scene,旧表里没有这一行;以前这里直接删掉,旧版本一存盘玩家就永久失去这个技能。
		// 生效与否由消费侧各自按表判定:HasSkill、BuildSkillBook、战斗快照、被动加成都用 FindSkillRow 查不到即跳过,
		// 与 IsConfiguredSkill 同一口径。
		const auto *row = FindSkillRow(skillId);
		if (row == nullptr)
		{
			++unknownSkills;
			continue;
		}
		// 存储重数高于本版本 max_rank:可能是新版本调大上限后写入的,也可能是本版本把上限调低了。
		// 两种都原样携带、按上限生效,只计数告警
		if (IsClassSkill(*row) && skill.rank() > row->max_rank())
		{
			++ranksAboveMax;
		}
	}

	if (unknownSkills > 0 || ranksAboveMax > 0)
	{
		// 每次加载只打一行汇总:混版本窗口里这是正常现象;表被裁掉技能 / 下调上限时同一行也足够定位。
		LOG_WARN << "Carrying player skills this version's SkillTable cannot fully apply: unknown_skill_ids="
				 << unknownSkills << " (inactive) ranks_above_max_rank=" << ranksAboveMax
				 << " (effective capped at max_rank) entity=" << entt::to_integral(player);
	}

	if (changed)
	{
		// 保留战法构筑方案与乐观锁状态，防止清洗 skill_list 时误丢装配方案。
		sanitizedSkillList.set_active_loadout_scheme_id(skillList->active_loadout_scheme_id());
		*sanitizedSkillList.mutable_loadout_schemes() = skillList->loadout_schemes();
		sanitizedSkillList.set_loadout_state_version(skillList->loadout_state_version());
		sanitizedSkillList.set_loadout_last_request_id(skillList->loadout_last_request_id());
		sanitizedSkillList.set_loadout_last_base_version(skillList->loadout_last_base_version());
		sanitizedSkillList.set_loadout_last_scheme_id(skillList->loadout_last_scheme_id());
		sanitizedSkillList.set_rented_extra_slots(skillList->rented_extra_slots());
		sanitizedSkillList.set_rent_expires_at_sec(skillList->rent_expires_at_sec());
		// 整体替换会丢掉组件本层的未知字段(新版本给 PlayerSkillListComp 加的),先并过来再换
		// (docs/design/mixed-version-persist-field-protection.md §4.2 L5)。逐条技能经 CopyFrom 已各自带着。
		sanitizedSkillList.mutable_unknown_fields()->MergeFrom(skillList->unknown_fields());
		skillList->Swap(&sanitizedSkillList);
	}
}

uint32_t PlayerSkillSystem::BuildSkillBook(entt::entity player, ListSkillsResponse &response)
{
	return BuildSkillBookAt(player, TimeSystem::NowSecondsUTC(), response);
}

uint32_t PlayerSkillSystem::BuildSkillBookAt(entt::entity player, uint64_t nowUnixSec, ListSkillsResponse &response)
{
	response.Clear();
	if (!tlsEcs.actorRegistry.valid(player))
	{
		return kEntityIsNull;
	}
	if (!tlsEcs.actorRegistry.all_of<PlayerSkillListComp, PlayerUint32Comp, LevelComp>(player))
	{
		LOG_ERROR << "[PlayerSkill] Skill book input missing: player_id=" << GuidForLog(player)
				  << " has_skills=" << tlsEcs.actorRegistry.all_of<PlayerSkillListComp>(player)
				  << " has_class=" << tlsEcs.actorRegistry.all_of<PlayerUint32Comp>(player)
				  << " has_level=" << tlsEcs.actorRegistry.all_of<LevelComp>(player);
		return kServiceUnavailable;
	}

	const auto &list = tlsEcs.actorRegistry.get<PlayerSkillListComp>(player);
	const auto classId = PlayerClassId(player);
	const auto level = PlayerLevel(player);
	const uint64_t balance = CurrencySystem::GetSpendableGoldWithBind(player);

	// skill_list 只放现在能用的条目:robot / 旧客户端拿它当"可施放技能",不生效的条目放进去会被拿去施放然后被拒。
	// 字段本身必须在场(哪怕是空表):robot 把缺字段读成"技能被清空"。
	// 显式投影、不 CopyFrom 存档条目:只带 skill_table_id 与存储重数(与 catalog.rank 同口径)。
	// 存档条目的内部 id 与本版本解释不了的未知字段(新版本加的)不下发。
	const uint32_t activeSeasonId = ActiveSeasonIdNow();
	auto *owned = response.mutable_skill_list();
	for (const auto &entry : list.skill_list())
	{
		const auto *row = FindSkillRow(entry.skill_table_id());
		if (row == nullptr || row->season_id() != 0 || !IsUsable(*row, entry, classId, level))
		{
			continue;
		}
		auto *ownedEntry = owned->add_skill_list();
		ownedEntry->set_skill_table_id(entry.skill_table_id());
		ownedEntry->set_rank(entry.rank());
	}
	response.set_class_id(classId);
	response.set_player_level(level);
	response.set_currency_balance(balance);

	std::vector<const SkillTable *> rows;
	const auto& configured = SkillTableManager::Instance().FindAll().data();
	const bool hasFreeCatalog = std::any_of(configured.begin(), configured.end(),
		[activeSeasonId](const auto& row) {
			return IsFreeSkillFor(row, 1) && seasonrules::IsSkillActiveInSeason(row.season_id(), activeSeasonId);
		});
	for (const auto &row : SkillTableManager::Instance().FindAll().data())
	{
		if (!seasonrules::IsSkillActiveInSeason(row.season_id(), activeSeasonId))
		{
			continue;
		}
		if (hasFreeCatalog ? IsFreeSkillFor(row, 1) : IsClassSkill(row) && row.class_id() == classId)
		{
			rows.push_back(&row);
		}
	}
	std::sort(rows.begin(), rows.end(),
			  [](const SkillTable *lhs, const SkillTable *rhs) { return lhs->id() < rhs->id(); });

	// 当季免费赛季技能自动并入已拥有列表（按 skill_table_id 升序），不写入永久存档。
	for (const auto *row : rows)
	{
		if (!IsActiveSeasonalPlayerSkill(*row, activeSeasonId))
		{
			continue;
		}
		const uint32_t effRank = seasonrules::EffectiveSeasonalSkillRank(level, row->unlock_level(), row->max_rank());
		if (effRank > 0)
		{
			auto *ownedEntry = owned->add_skill_list();
			ownedEntry->set_skill_table_id(row->id());
			ownedEntry->set_rank(effRank);
		}
	}

	// 目录的 busyTip 按 upgrade_block_tip_id 的约定以 0 表示不阻挡,可写(kSuccess)时传 0
	const uint32_t writableTip = CheckSkillWritable(player);
	const uint32_t busyTip = writableTip == kSuccess ? 0 : writableTip;
	SupportEffectSummary support;
	PlayerSupportEffectSystem::Build(player, support);
	const bool craftGateEnabled = PlayerCraftSystem::IsCraftUnlockGateEnabled();
	const auto equippedNonActive = CollectEquippedNonActiveSkills(list, classId, level);
	FillLoadoutSnapshot(player, list, classId, level, nowUnixSec, *response.mutable_loadout());
	for (const auto *row : rows)
	{
		auto* entry = response.add_catalog();
		const uint32_t rank = row->season_id() != 0
			? seasonrules::EffectiveSeasonalSkillRank(level, row->unlock_level(), row->max_rank())
			: StoredRank(list, row->id());
		const bool craftRequired = craftGateEnabled && row->season_id() == 0 && row->scroll_id() > 0;
		const bool unlockedByBook = PlayerCraftSystem::IsSkillBookUnlocked(player, row->id());
		const bool equipped = rank > 0 && (row->season_id() != 0 || row->battle_model() != 1 ||
			row->ability_kind() == 1 || equippedNonActive.contains(row->id()));
		FillCatalogEntry(*row, rank, level, balance, busyTip, false, *entry, craftRequired, unlockedByBook, equipped);
		for (const auto& preview : support.previews()) if (preview.skill_table_id() == row->id()) {
			*entry->mutable_support_preview() = preview; break;
		}
	}
	return kSuccess;
}

void PlayerSkillSystem::FillCatalogEntry(const SkillTable& row, uint32_t rank, uint32_t level,
	uint64_t balance, uint32_t busyTip, bool pet, SkillCatalogEntry& view,
	bool craftUnlockRequired, bool unlockedByBook, bool equipped)
{
	const auto rankLimit = classskill::RankLimit(level, row.unlock_level(), row.max_rank());
	const bool isSeasonal = row.season_id() != 0;
	const auto nextCost = (!isSeasonal && rank < row.max_rank()) ? classskill::UpgradeCost(rank + 1, row.unlock_level()) : 0;
	view.set_skill_table_id(row.id());
	view.set_icon_key(row.icon_key());
	view.set_class_id(row.class_id());
	view.set_passive(IsPassiveSkill(row));
	view.set_target_team(row.target_team());
	view.set_max_targets(pet && row.battle_model() == 1 ? row.pet_max_targets() : row.max_targets());
	view.set_unlock_level(row.unlock_level());
	view.set_max_rank(row.max_rank());
	view.set_rank(rank);
	view.set_rank_limit(rankLimit);
	view.set_mana_percent(row.mana_percent());
	view.set_cooldown_rounds(row.cooldown_rounds());
	view.set_next_rank_cost(nextCost);
	view.set_duration_rounds(DurationRoundsOf(row));
	view.set_allow_dead_target(row.allow_dead_target() != 0);
	view.set_ability_kind(row.ability_kind());
	view.set_caster_mask(row.caster_mask());
	view.set_action_tags(row.action_tags());
	view.set_season_id(row.season_id());
	view.set_scroll_id(row.scroll_id());
	view.set_rarity_tier(row.rarity_tier());
	view.set_craft_unlock_required(craftUnlockRequired);
	view.set_unlocked_by_book(unlockedByBook);
	view.set_secondary_target_policy(row.secondary_target_policy());
	view.set_exclusive_group(row.exclusive_group());
	view.set_equipped(equipped);
	const bool blockedByBook = craftUnlockRequired && !unlockedByBook && rank == 0;
	view.set_upgrade_block_tip_id(isSeasonal ? static_cast<uint32_t>(kSeasonSkillNoUpgrade) :
		busyTip != 0 ? busyTip : blockedByBook ? static_cast<uint32_t>(kSkillCraftBookRequired) :
		rank >= row.max_rank() ? kSkillMaxRankReached :
		rank >= rankLimit ? kSkillLevelNotEnough : nextCost > balance ? kSkillGoldNotEnough : 0);
}

void PlayerSkillSystem::UpgradeSkill(entt::entity player, const UpgradeSkillRequest &request,
									 UpgradeSkillResponse &response)
{
	response.Clear();
	// 每个出口都回一份处理之后的完整技能书:客户端整体替换,不在本地推算等级与余额
	const auto finish = [&](uint32_t errorTip) {
		if (errorTip != kSuccess)
		{
			response.mutable_error_message()->set_id(errorTip);
		}
		if (const auto bookErr = BuildSkillBook(player, *response.mutable_state()); bookErr != kSuccess)
		{
			response.clear_state();
			if (errorTip == kSuccess)
			{
				response.mutable_error_message()->set_id(bookErr);
			}
		}
	};

	if (!tlsEcs.actorRegistry.valid(player))
	{
		response.mutable_error_message()->set_id(kEntityIsNull);
		return;
	}
	if (!tlsEcs.actorRegistry.all_of<PlayerSkillListComp, PlayerUint32Comp, LevelComp>(player))
	{
		finish(kServiceUnavailable);  // BuildSkillBook 会记 ERROR
		return;
	}
	// 纯参数校验先于状态校验:非法次数永远不可能成功,不该被报成"稍后再试"
	if (!classskill::IsValidUpgradeCount(request.count()))
	{
		finish(kSkillUpgradeCountInvalid);
		return;
	}
	const auto *row = FindSkillRow(request.skill_table_id());
	if (row == nullptr)
	{
		finish(kInvalidTableId);
		return;
	}
	if (row->season_id() != 0)
	{
		finish(kSeasonSkillNoUpgrade);
		return;
	}
	const auto classId = PlayerClassId(player);
	if (!IsActiveFor(*row, classId))
	{
		finish(kSkillNotInClass);
		return;
	}
	if (const auto busyTip = CheckSkillWritable(player); busyTip != kSuccess)
	{
		finish(busyTip);
		return;
	}

	auto &list = tlsEcs.actorRegistry.get<PlayerSkillListComp>(player);
	const auto storedRank = StoredRank(list, row->id());
	if (storedRank == 0 && PlayerCraftSystem::IsCraftUnlockGateEnabled() && row->scroll_id() > 0 &&
		!PlayerCraftSystem::IsSkillBookUnlocked(player, row->id()))
	{
		finish(kSkillCraftBookRequired);
		return;
	}
	// 乐观比较:客户端按它看到的等级提交。对不上说明这是旧请求的重放或别处已经改过,整笔拒绝、不扣钱
	if (storedRank != request.expected_rank())
	{
		finish(kSkillRankChanged);
		return;
	}

	// 存储重数可能高于本版本 max_rank(新版本写入 / 上限下调,加载期原样携带)。这里不另加守卫:
	// PlanUpgrade 每一步先判"已到 max_rank",存储重数 >= max_rank 时第一步就停在 kMaxRank,
	// steps = 0、totalCost = 0,走下面的整笔拒绝(不扣钱、不改等级,也不会算 rank + 1 回绕)。
	const auto level = PlayerLevel(player);
	const auto rankLimit = classskill::RankLimit(level, row->unlock_level(), row->max_rank());
	const auto plan = classskill::PlanUpgrade(storedRank, row->max_rank(), rankLimit, row->unlock_level(),
											  CurrencySystem::GetSpendableGoldWithBind(player), request.count());
	if (plan.steps == 0)
	{
		finish(StopTipOf(plan.stop));
		return;
	}

	// 扣费与改等级在同一个 scene 回调里先后完成:扣费失败(冻结 / 封禁 / 余额被并发花掉)什么都不改;
	// 扣费成功之后改等级不会失败。两者同属一条 player_database 记录,由常规存盘一起落库。
	if (const auto err = CurrencySystem::DeductGoldPreferBind(player, static_cast<int64_t>(plan.totalCost),
															  TX_CURRENCY_DEDUCT, row->id());
		err != kSuccess)
	{
		finish(err);
		return;
	}
	// 已有条目(含 rank 0 的未学条目)原地改等级,保留其未知字段;没有才新增,列表里不会出现重复 id
	auto *entry = FindEntry(list, row->id());
	if (entry == nullptr)
	{
		entry = list.add_skill_list();
		entry->set_skill_table_id(row->id());
	}
	entry->set_rank(plan.finalRank);
	if (storedRank == 0)
	{
		TryAutoSlotNewlyLearned(list, *row);
	}

	response.set_upgraded_count(plan.steps);
	if (plan.steps < request.count())
	{
		response.set_stop_tip_id(StopTipOf(plan.stop));
	}
	LOG_INFO << "[PlayerSkill] Skill upgraded: player_id=" << GuidForLog(player) << " skill_table_id=" << row->id()
			 << " rank=" << storedRank << " -> " << plan.finalRank << " cost_gold=" << plan.totalCost
			 << " requested=" << request.count();

	// 被动吃进派生属性:立刻重算并推属性面板。上限变化按比例保持当前 HP/MP(kSkillChanged 与换装同口径),
	// 反复修习 / 重登都不会凭空回血回蓝
	if (IsPassiveSkill(*row))
	{
		PlayerAttributeSystem::Recalculate(player, PlayerAttributeSystem::RecalcReason::kSkillChanged);
	}
	// 主动技能的重数也改变辅助基础预览；同一次修习同步刷新属性来源，避免常驻面板持有旧预览。
	PlayerLifecycleSystem::RequestKeyProgressSave(player, "skill_upgraded");
	PlayerAttributeSystem::PushPanel(player);
	finish(kSuccess);
}

void PlayerSkillSystem::LearnFromBook(entt::entity player, const SkillTable &row)
{
	auto &list = tlsEcs.actorRegistry.get<PlayerSkillListComp>(player);
	auto *entry = FindEntry(list, row.id());
	if (entry == nullptr)
	{
		entry = list.add_skill_list();
		entry->set_skill_table_id(row.id());
	}
	if (entry->rank() != 0)
	{
		return;
	}
	entry->set_rank(1);
	TryAutoSlotNewlyLearned(list, row);
}

void PlayerSkillSystem::FillBattleSnapshot(entt::entity player, BattlePlayerSnapshot &snapshot)
{
	// 这里是第一道过滤,引擎 InitPlayers 还有一道(快照来自本进程也不能单点信任)。
	const auto *list = tlsEcs.actorRegistry.try_get<PlayerSkillListComp>(player);
	if (list == nullptr || !HasClassAndLevel(player, "Battle snapshot skills"))
	{
		return;
	}
	const auto classId = PlayerClassId(player);
	const auto level = PlayerLevel(player);
	const uint64_t snapshotNowMs = TimeSystem::NowMillisecondsUTC();
	const uint32_t activeSeasonId = PlayerSeasonSystem::ActiveSeasonId(snapshotNowMs);
	const auto equippedNonActive = CollectEquippedNonActiveSkills(*list, classId, level);
	snapshot.set_active_season_id(activeSeasonId);
	snapshot.set_season_weekly_affix_id(PlayerSeasonSystem::ActiveWeeklyAffixId(snapshotNowMs));
	for (const auto &skill : list->skill_list())
	{
		const auto *row = FindSkillRow(skill.skill_table_id());
		if (row == nullptr || row->season_id() != 0 || !IsUsable(*row, skill, classId, level))
		{
			continue;
		}
		if (row->battle_model() == 1 && row->ability_kind() > 1 && !equippedNonActive.contains(row->id()))
		{
			continue;
		}
		(*snapshot.mutable_skill_ranks())[row->id()] = EffectiveRankOf(*row, skill.rank(), level);
		if (IsTurnBattleCastable(*row))
		{
			snapshot.add_skill_table_ids(row->id());
		}
	}
	// 当季免费赛季技能：按 skill_table_id 升序并入快照，开局即随 snapshot.active_season_id 冻结。
	if (activeSeasonId != 0)
	{
		std::vector<const SkillTable *> seasonalRows;
		for (const auto &row : SkillTableManager::Instance().FindAll().data())
		{
			if (IsActiveSeasonalPlayerSkill(row, activeSeasonId))
			{
				seasonalRows.push_back(&row);
			}
		}
		std::sort(seasonalRows.begin(), seasonalRows.end(),
				  [](const SkillTable *lhs, const SkillTable *rhs) { return lhs->id() < rhs->id(); });
		for (const auto *row : seasonalRows)
		{
			const uint32_t effRank = seasonrules::EffectiveSeasonalSkillRank(level, row->unlock_level(), row->max_rank());
			if (effRank == 0)
			{
				continue;
			}
			(*snapshot.mutable_skill_ranks())[row->id()] = effRank;
			if (IsTurnBattleCastable(*row))
			{
				snapshot.add_skill_table_ids(row->id());
			}
		}
	}
}

PlayerSkillSystem::PassiveBonus PlayerSkillSystem::CollectPassiveBonus(entt::entity player)
{
	PassiveBonus bonus;
	const auto *list = tlsEcs.actorRegistry.try_get<PlayerSkillListComp>(player);
	if (list == nullptr || !HasClassAndLevel(player, "Passive bonus"))
	{
		return bonus;
	}
	const auto classId = PlayerClassId(player);
	const auto level = PlayerLevel(player);
	const uint32_t activeSeasonId = ActiveSeasonIdNow();
	const auto equippedNonActive = CollectEquippedNonActiveSkills(*list, classId, level);
	const auto accumulatePassive = [&](const SkillTable &row, uint32_t rank) {
		if (rank == 0 || row.passive_stat().empty())
		{
			return;
		}
		const double value = row.passive_percent() * classskill::PassiveRankFactor(rank);
		switch (classskill::ParsePassiveStat(row.passive_stat()))
		{
		case classskill::PassiveStat::kDefense:
			bonus.defense += value;
			break;
		case classskill::PassiveStat::kPhysicalAttack:
			bonus.physicalAttack += value;
			break;
		case classskill::PassiveStat::kMagicAttack:
			bonus.magicAttack += value;
			break;
		case classskill::PassiveStat::kMaxHealth:
			bonus.maxHealth += value;
			break;
		case classskill::PassiveStat::kMaxMana:
			bonus.maxMana += value;
			break;
		case classskill::PassiveStat::kSpeed:
			bonus.speed += value;
			break;
		case classskill::PassiveStat::kCrit:
			bonus.critPercentPoints += value * 100.0;
			break;
		case classskill::PassiveStat::kOutgoingHeal:
			// 战斗专用:唯一消费者是回合引擎(按快照 skill_ranks 现算),这里不进派生属性
			break;
		case classskill::PassiveStat::kNone:
		case classskill::PassiveStat::kCount:
			LOG_WARN << "[PlayerSkill] Unknown passive_stat ignored: skill_table_id=" << row.id()
					 << " passive_stat=" << row.passive_stat();
			break;
		}
	};
	for (const auto &skill : list->skill_list())
	{
		const auto *row = FindSkillRow(skill.skill_table_id());
		if (row == nullptr || row->season_id() != 0 || row->passive_stat().empty() || !IsActiveFor(*row, classId))
		{
			continue;
		}
		if (row->battle_model() == 1 && row->ability_kind() > 1 && !equippedNonActive.contains(row->id()))
		{
			continue;
		}
		accumulatePassive(*row, EffectiveRankOf(*row, skill.rank(), level));
	}
	if (activeSeasonId != 0)
	{
		for (const auto &row : SkillTableManager::Instance().FindAll().data())
		{
			if (!IsActiveSeasonalPlayerSkill(row, activeSeasonId) || row.passive_stat().empty())
			{
				continue;
			}
			accumulatePassive(row, seasonrules::EffectiveSeasonalSkillRank(level, row.unlock_level(), row.max_rank()));
		}
	}
	return bonus;
}

bool PlayerSkillSystem::IsSkillEquipped(entt::entity player, uint32_t skillTableId)
{
	if (!tlsEcs.actorRegistry.valid(player) || !HasClassAndLevel(player, "IsSkillEquipped"))
	{
		return false;
	}
	const auto *list = tlsEcs.actorRegistry.try_get<PlayerSkillListComp>(player);
	const auto *row = FindSkillRow(skillTableId);
	if (list == nullptr || row == nullptr)
	{
		return false;
	}
	const auto classId = PlayerClassId(player);
	const auto level = PlayerLevel(player);
	if (row->season_id() != 0)
	{
		return IsActiveSeasonalPlayerSkill(*row, ActiveSeasonIdNow()) &&
			   seasonrules::EffectiveSeasonalSkillRank(level, row->unlock_level(), row->max_rank()) > 0;
	}
	const auto *entry = FindEntry(*list, skillTableId);
	if (entry == nullptr || !IsUsable(*row, *entry, classId, level))
	{
		return false;
	}
	if (row->battle_model() != 1 || row->ability_kind() <= 1)
	{
		return true;
	}
	return CollectEquippedNonActiveSkills(*list, classId, level).contains(skillTableId);
}

void PlayerSkillSystem::SaveLoadout(entt::entity player, const SaveSkillLoadoutRequest &request,
									SaveSkillLoadoutResponse &response)
{
	response.Clear();
	response.set_request_id(request.request_id());

	const auto finish = [&](uint32_t errorTip) {
		if (errorTip != kSuccess)
		{
			response.mutable_error_message()->set_id(errorTip);
		}
		if (const auto bookErr = BuildSkillBook(player, *response.mutable_state()); bookErr != kSuccess)
		{
			response.clear_state();
			if (errorTip == kSuccess)
			{
				response.mutable_error_message()->set_id(bookErr);
			}
		}
	};

	if (!tlsEcs.actorRegistry.valid(player))
	{
		response.mutable_error_message()->set_id(kEntityIsNull);
		return;
	}
	if (!tlsEcs.actorRegistry.all_of<PlayerSkillListComp, PlayerUint32Comp, LevelComp>(player))
	{
		finish(kServiceUnavailable);
		return;
	}
	if (!skillloadout::ValidRequestId(request.request_id()))
	{
		finish(kInvalidParameter);
		return;
	}

	auto &list = tlsEcs.actorRegistry.get<PlayerSkillListComp>(player);
	if (list.loadout_last_request_id() == request.request_id())
	{
		const bool sameRequest =
			list.loadout_last_base_version() == request.state_version() &&
			list.loadout_last_scheme_id() == request.scheme_id();
		if (!sameRequest)
		{
			finish(kInvalidParameter);
			return;
		}
		response.set_replayed(true);
		finish(kSuccess);
		return;
	}

	if (const auto busyTip = CheckSkillWritable(player); busyTip != kSuccess)
	{
		finish(busyTip);
		return;
	}
	if (request.state_version() != skillloadout::Version(list.loadout_state_version()) ||
		list.loadout_state_version() == std::numeric_limits<uint64_t>::max())
	{
		finish(kSkillLoadoutVersionChanged);
		return;
	}

	const auto classId = PlayerClassId(player);
	const auto level = PlayerLevel(player);
	const uint64_t nowSec = TimeSystem::NowSecondsUTC();

	if (!request.name().empty())
	{
		const auto nameRes = schemename::ValidateSchemeNameDetailed(
			request.name(), schemename::GetNameFilter(), skillloadout::kMaxNameCodePoints);
		if (nameRes == schemename::ValidateResult::kFilterUnavailable)
		{
			finish(kServiceUnavailable);
			return;
		}
		if (nameRes != schemename::ValidateResult::kOk)
		{
			finish(kSkillLoadoutNameInvalid);
			return;
		}
	}

	std::vector<uint32_t> passiveIds(request.passive_skill_ids().begin(), request.passive_skill_ids().end());
	std::vector<uint32_t> pursuitIds(request.pursuit_skill_ids().begin(), request.pursuit_skill_ids().end());
	std::vector<uint32_t> openingIds(request.opening_skill_ids().begin(), request.opening_skill_ids().end());

	const auto validationErr = skillloadout::ValidateScheme(
		request.scheme_id(), request.role_tag(), passiveIds, pursuitIds, openingIds,
		[&](uint32_t skillId) -> skillloadout::SkillMeta {
			skillloadout::SkillMeta meta;
			const auto *row = FindSkillRow(skillId);
			if (row == nullptr || row->battle_model() != 1 || row->season_id() != 0 || !IsFreeSkillFor(*row, 1))
			{
				return meta;
			}
			meta.valid = true;
			meta.abilityKind = row->ability_kind();
			meta.exclusiveGroup = row->exclusive_group();
			const auto *entry = FindEntry(list, skillId);
			meta.learned = entry != nullptr && IsUsable(*row, *entry, classId, level);
			return meta;
		},
		UnlockedSchemesFor(player, nowSec));
	if (validationErr != skillloadout::Error::None)
	{
		finish(MapLoadoutError(validationErr));
		return;
	}
	if (request.wuxing_element() != 0 &&
		!PlayerSeasonSystem::IsWuxingElementUnlockedForSwitch(player, request.wuxing_element()))
	{
		finish(kInvalidParameter);
		return;
	}
	if (request.yinyang_stance() != 0 &&
		!turnbattle::wuxing::IsValidYinYangStance(request.yinyang_stance()))
	{
		finish(kInvalidParameter);
		return;
	}

	PlayerAttributeSystem::PreparedSchemeAllocation preparedAttr;
	if (request.update_attribute_allocation())
	{
		std::map<uint32_t, uint32_t> targetAlloc;
		for (const auto &[dimId, pts] : request.attribute_allocated())
		{
			targetAlloc[dimId] = pts;
		}
		if (const auto attrErr = PlayerAttributeSystem::PrepareSchemeAllocation(
				player, request.scheme_id(), targetAlloc, request.reset_attribute_if_needed(), preparedAttr);
			attrErr != kSuccess)
		{
			finish(attrErr);
			return;
		}
	}

	const auto *existingScheme = FindLoadoutScheme(list, request.scheme_id());
	const std::string finalName = !request.name().empty()
									  ? request.name()
									  : (existingScheme != nullptr && !existingScheme->name().empty()
											 ? existingScheme->name()
											 : skillloadout::DefaultSchemeName(request.scheme_id()));

	std::string attrNotice;
	if (request.update_attribute_allocation() || tlsEcs.actorRegistry.all_of<PlayerAttributeComp>(player))
	{
		if (const auto commitErr = PlayerAttributeSystem::CommitSchemeAllocationAndSwitch(
				player, request.scheme_id(), finalName, request.update_attribute_allocation(), preparedAttr, attrNotice);
			commitErr != kSuccess)
		{
			finish(commitErr);
			return;
		}
	}

	std::sort(passiveIds.begin(), passiveIds.end());
	std::sort(pursuitIds.begin(), pursuitIds.end());
	std::sort(openingIds.begin(), openingIds.end());

	auto *scheme = FindOrCreateLoadoutScheme(list, request.scheme_id());
	const uint32_t finalWuxingElement =
		request.wuxing_element() != 0 ? request.wuxing_element() : scheme->wuxing_element();
	const uint32_t finalYinYangStance =
		request.yinyang_stance() != 0 ? request.yinyang_stance() : scheme->yinyang_stance();
	scheme->set_name(finalName);
	scheme->set_role_tag(request.role_tag());
	scheme->set_wuxing_element(finalWuxingElement);
	scheme->set_yinyang_stance(finalYinYangStance);
	scheme->clear_passive_skill_ids();
	scheme->clear_pursuit_skill_ids();
	scheme->clear_opening_skill_ids();
	for (const uint32_t id : passiveIds) scheme->add_passive_skill_ids(id);
	for (const uint32_t id : pursuitIds) scheme->add_pursuit_skill_ids(id);
	for (const uint32_t id : openingIds) scheme->add_opening_skill_ids(id);
	if (request.wuxing_element() != 0 || request.yinyang_stance() != 0)
	{
		(void)PlayerSeasonSystem::TryApplyLinkedWuxingAffinity(player, finalWuxingElement, finalYinYangStance);
	}

	list.set_active_loadout_scheme_id(request.scheme_id());
	list.set_loadout_state_version(skillloadout::Version(list.loadout_state_version()) + 1);
	list.set_loadout_last_request_id(request.request_id());
	list.set_loadout_last_base_version(request.state_version());
	list.set_loadout_last_scheme_id(request.scheme_id());

	if (!attrNotice.empty())
	{
		response.set_attribute_sync_notice(attrNotice);
	}
	PlayerAttributeSystem::Recalculate(player, PlayerAttributeSystem::RecalcReason::kSchemeSwitch);
	PlayerLifecycleSystem::RequestKeyProgressSave(player, "skill_loadout_saved");
	PlayerAttributeSystem::PushPanel(player);
	LOG_INFO << "[PlayerSkill] Loadout saved: player_id=" << GuidForLog(player)
			 << " scheme_id=" << request.scheme_id()
			 << " role_tag=" << request.role_tag()
			 << " passives=" << passiveIds.size()
			 << " pursuits=" << pursuitIds.size()
			 << " openings=" << openingIds.size()
			 << " attr_updated=" << request.update_attribute_allocation()
			 << " version=" << list.loadout_state_version();
	finish(kSuccess);
}

void PlayerSkillSystem::SwitchLoadout(entt::entity player, const SwitchSkillLoadoutRequest &request,
									  SwitchSkillLoadoutResponse &response)
{
	response.Clear();
	response.set_request_id(request.request_id());

	const auto finish = [&](uint32_t errorTip) {
		if (errorTip != kSuccess)
		{
			response.mutable_error_message()->set_id(errorTip);
		}
		if (const auto bookErr = BuildSkillBook(player, *response.mutable_state()); bookErr != kSuccess)
		{
			response.clear_state();
			if (errorTip == kSuccess)
			{
				response.mutable_error_message()->set_id(bookErr);
			}
		}
	};

	if (!tlsEcs.actorRegistry.valid(player))
	{
		response.mutable_error_message()->set_id(kEntityIsNull);
		return;
	}
	if (!tlsEcs.actorRegistry.all_of<PlayerSkillListComp, PlayerUint32Comp, LevelComp>(player))
	{
		finish(kServiceUnavailable);
		return;
	}
	if (!skillloadout::ValidRequestId(request.request_id()))
	{
		finish(kInvalidParameter);
		return;
	}
	if (!skillloadout::ValidSchemeId(request.scheme_id(), skillloadout::kMaxSchemes))
	{
		finish(kSkillLoadoutSchemeInvalid);
		return;
	}

	auto &list = tlsEcs.actorRegistry.get<PlayerSkillListComp>(player);
	if (list.loadout_last_request_id() == request.request_id())
	{
		const bool sameRequest =
			list.loadout_last_base_version() == request.state_version() &&
			list.loadout_last_scheme_id() == request.scheme_id();
		if (!sameRequest)
		{
			finish(kInvalidParameter);
			return;
		}
		response.set_replayed(true);
		finish(kSuccess);
		return;
	}

	const uint64_t nowSec = TimeSystem::NowSecondsUTC();
	if (!skillloadout::ValidSchemeId(request.scheme_id(), UnlockedSchemesFor(player, nowSec)))
	{
		finish(kSkillLoadoutSchemeInvalid);
		return;
	}
	if (const auto busyTip = CheckSkillWritable(player); busyTip != kSuccess)
	{
		finish(busyTip);
		return;
	}
	if (request.state_version() != skillloadout::Version(list.loadout_state_version()) ||
		list.loadout_state_version() == std::numeric_limits<uint64_t>::max())
	{
		finish(kSkillLoadoutVersionChanged);
		return;
	}

	auto *scheme = FindOrCreateLoadoutScheme(list, request.scheme_id());
	const std::string schemeName = scheme->name().empty() ? skillloadout::DefaultSchemeName(request.scheme_id())
														  : scheme->name();
	list.set_active_loadout_scheme_id(request.scheme_id());
	list.set_loadout_state_version(skillloadout::Version(list.loadout_state_version()) + 1);
	list.set_loadout_last_request_id(request.request_id());
	list.set_loadout_last_base_version(request.state_version());
	list.set_loadout_last_scheme_id(request.scheme_id());

	std::string attrNotice;
	if (!request.skip_attribute_sync())
	{
		PlayerAttributeSystem::TrySyncLinkedScheme(player, request.scheme_id(), schemeName, attrNotice);
		if (!attrNotice.empty())
		{
			response.set_attribute_sync_notice(attrNotice);
		}
	}
	if (scheme->wuxing_element() != 0 || scheme->yinyang_stance() != 0)
	{
		(void)PlayerSeasonSystem::TryApplyLinkedWuxingAffinity(player, scheme->wuxing_element(),
															  scheme->yinyang_stance());
	}

	PlayerAttributeSystem::Recalculate(player, PlayerAttributeSystem::RecalcReason::kSchemeSwitch);
	PlayerLifecycleSystem::RequestKeyProgressSave(player, "skill_loadout_switched");
	PlayerAttributeSystem::PushPanel(player);
	LOG_INFO << "[PlayerSkill] Loadout switched: player_id=" << GuidForLog(player)
			 << " scheme_id=" << request.scheme_id()
			 << " skip_attr_sync=" << request.skip_attribute_sync()
			 << " version=" << list.loadout_state_version();
	finish(kSuccess);
}

void PlayerSkillSystem::RentLoadoutSlots(entt::entity player, const RentSkillLoadoutSlotsRequest &request,
										 RentSkillLoadoutSlotsResponse &response)
{
	RentLoadoutSlotsAt(player, request, TimeSystem::NowSecondsUTC(), response);
}

void PlayerSkillSystem::RentLoadoutSlotsAt(entt::entity player, const RentSkillLoadoutSlotsRequest &request,
										   uint64_t nowUnixSec, RentSkillLoadoutSlotsResponse &response)
{
	response.Clear();
	const uint64_t clientRequestId = request.client_request_id();
	response.set_client_request_id(clientRequestId);

	const auto finish = [&](uint32_t errorTip) {
		if (errorTip != kSuccess)
		{
			response.mutable_error_message()->set_id(errorTip);
		}
		if (const auto bookErr = BuildSkillBookAt(player, nowUnixSec, *response.mutable_state()); bookErr != kSuccess)
		{
			response.clear_state();
			if (errorTip == kSuccess)
			{
				response.mutable_error_message()->set_id(bookErr);
			}
		}
	};

	if (!tlsEcs.actorRegistry.valid(player))
	{
		response.mutable_error_message()->set_id(kEntityIsNull);
		return;
	}
	if (!tlsEcs.actorRegistry.all_of<PlayerSkillListComp, PlayerUint32Comp, LevelComp>(player))
	{
		finish(kServiceUnavailable);
		return;
	}
	if (clientRequestId == 0)
	{
		finish(kInvalidParameter);
		return;
	}

	// 1. 持久化幂等键查账排在一切状态预检之前（避免首次成交后重放因价格/租期已变而被拒）。
	std::string fingerprint = ClientRequestFingerprint(request);
	ClientRequestResult first;
	switch (client_request_dedup::Check(player, clientRequestId, ClientRequestKind::kRentSkillLoadoutSlots,
										fingerprint, first))
	{
	case ClientRequestVerdict::kReplay:
		response.set_replayed(true);
		response.set_rented_extra_slots(first.skillLoadoutRentedSlots);
		response.set_rent_expires_at_sec(first.skillLoadoutRentExpiresAtSec);
		response.set_spent_diamond(first.skillLoadoutRentSpentDiamond);
		finish(kSuccess);
		return;
	case ClientRequestVerdict::kMismatch:
		finish(kInvalidParameter);
		return;
	case ClientRequestVerdict::kUnavailable:
		finish(kServiceUnavailable);
		return;
	default:
		break;
	}

	// 2. 可写闸（战斗中/冻结/交接/退出拒绝）。
	if (const auto busyTip = CheckSkillWritable(player); busyTip != kSuccess)
	{
		finish(busyTip);
		return;
	}

	auto &list = tlsEcs.actorRegistry.get<PlayerSkillListComp>(player);
	const uint32_t freeSchemes = FreeSchemesFor(player);
	const bool lightCardActive = AfkPassSystem::IsActive(player, nowUnixSec);
	const auto plan = skillloadout::PlanRent(lightCardActive, list.rented_extra_slots(), list.rent_expires_at_sec(),
											 nowUnixSec, request.target_rented_slots(), request.add_periods(),
											 UtilityExpandRule().loadout_slot_price_diamond(), freeSchemes);
	if (plan.error != skillloadout::RentError::None)
	{
		finish(MapRentError(plan.error));
		return;
	}
	if (request.expected_cost_diamond() != plan.totalCostDiamond)
	{
		finish(kSkillLoadoutRentPriceChanged);
		return;
	}
	// 严格仅消耗真实非绑灵石（kCurrencyDiamond = 1），禁止混扣绑定灵石。
	if (plan.totalCostDiamond == 0 ||
		plan.totalCostDiamond > static_cast<uint64_t>(std::numeric_limits<int64_t>::max()))
	{
		finish(kInvalidParameter);
		return;
	}
	const auto cost = static_cast<int64_t>(plan.totalCostDiamond);
	if (!CurrencySystem::CanAfford(player, kCurrencyDiamond, cost))
	{
		finish(kSkillLoadoutRentDiamondNotEnough);
		return;
	}
	if (const auto err = CurrencySystem::DeductCurrency(player, kCurrencyDiamond, cost, TX_SKILL_LOADOUT_RENT,
														clientRequestId);
		err != kSuccess)
	{
		LOG_ERROR << "[PlayerSkill] Loadout slot rent charge failed after precheck: player_id=" << GuidForLog(player)
				  << " cost_diamond=" << cost << " err=" << err << " client_request_id=" << clientRequestId;
		finish(err);
		return;
	}

	list.set_rented_extra_slots(plan.newRentedSlots);
	list.set_rent_expires_at_sec(plan.newExpiresAtSec);
	if (list.loadout_state_version() < std::numeric_limits<uint64_t>::max())
	{
		list.set_loadout_state_version(skillloadout::Version(list.loadout_state_version()) + 1);
	}

	ClientRequestResult receipt;
	receipt.skillLoadoutRentedSlots = plan.newRentedSlots;
	receipt.skillLoadoutRentExpiresAtSec = plan.newExpiresAtSec;
	receipt.skillLoadoutRentSpentDiamond = plan.totalCostDiamond;
	client_request_dedup::Remember(player, clientRequestId, ClientRequestKind::kRentSkillLoadoutSlots,
								   std::move(fingerprint), receipt);

	PlayerLifecycleSystem::RequestKeyProgressSave(player, "skill_loadout_rented");
	if (tlsEcs.actorRegistry.all_of<PlayerAttributeComp>(player))
	{
		PlayerAttributeSystem::PushPanel(player);
	}

	response.set_rented_extra_slots(plan.newRentedSlots);
	response.set_rent_expires_at_sec(plan.newExpiresAtSec);
	response.set_spent_diamond(plan.totalCostDiamond);
	LOG_INFO << "[PlayerSkill] metric=skill_loadout_slots_rented player_id=" << GuidForLog(player)
			 << " rented_slots=" << plan.newRentedSlots
			 << " add_periods=" << request.add_periods()
			 << " spent_diamond=" << plan.totalCostDiamond
			 << " prorate_diamond=" << plan.prorateCostDiamond
			 << " renew_diamond=" << plan.renewCostDiamond
			 << " expires_at=" << plan.newExpiresAtSec
			 << " client_request_id=" << clientRequestId;
	finish(kSuccess);
}

uint32_t PlayerSkillSystem::UnlockedLoadoutSchemeCount(entt::entity player)
{
	return UnlockedLoadoutSchemeCountAt(player, TimeSystem::NowSecondsUTC());
}

uint32_t PlayerSkillSystem::UnlockedLoadoutSchemeCountAt(entt::entity player, uint64_t nowUnixSec)
{
	if (!tlsEcs.actorRegistry.valid(player))
	{
		return skillloadout::kBaseFreeSchemes;
	}
	return UnlockedSchemesFor(player, nowUnixSec);
}

bool PlayerSkillSystem::TrySwitchLinkedLoadout(entt::entity player, uint32_t schemeId, std::string &notice)
{
	notice.clear();
	if (schemeId == 0)
	{
		return true;
	}
	if (!tlsEcs.actorRegistry.valid(player) || !tlsEcs.actorRegistry.all_of<PlayerSkillListComp>(player))
	{
		notice = localization::Encode(localization::kServerLoadoutLinkedSkillUnavailable);
		return false;
	}
	const uint32_t unlocked = UnlockedSchemesFor(player, TimeSystem::NowSecondsUTC());
	if (!skillloadout::ValidSchemeId(schemeId, unlocked))
	{
		notice = localization::Encode(localization::kServerLoadoutLinkedSkillLocked);
		return false;
	}
	auto &list = tlsEcs.actorRegistry.get<PlayerSkillListComp>(player);
	const auto *targetScheme = FindLoadoutScheme(list, schemeId);
	if (targetScheme != nullptr && (targetScheme->wuxing_element() != 0 || targetScheme->yinyang_stance() != 0))
	{
		(void)PlayerSeasonSystem::TryApplyLinkedWuxingAffinity(player, targetScheme->wuxing_element(),
															  targetScheme->yinyang_stance());
	}
	if (list.active_loadout_scheme_id() == schemeId)
	{
		return true;
	}
	FindOrCreateLoadoutScheme(list, schemeId);
	list.set_active_loadout_scheme_id(schemeId);
	if (list.loadout_state_version() < std::numeric_limits<uint64_t>::max())
	{
		list.set_loadout_state_version(skillloadout::Version(list.loadout_state_version()) + 1);
	}
	LOG_INFO << "[PlayerSkill] Linked loadout switched: player_id=" << GuidForLog(player)
			 << " scheme_id=" << schemeId << " version=" << list.loadout_state_version();
	return true;
}
