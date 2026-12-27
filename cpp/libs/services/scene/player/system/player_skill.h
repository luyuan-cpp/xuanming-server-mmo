#pragma once

#include <cstdint>
#include <string>

#include <entt/src/entt/entity/entity.hpp>

class BattlePlayerSnapshot;
class ListSkillsResponse;
class SkillTable;
class SkillCatalogEntry;
class UpgradeSkillRequest;
class UpgradeSkillResponse;
class SaveSkillLoadoutRequest;
class SaveSkillLoadoutResponse;
class SwitchSkillLoadoutRequest;
class SwitchSkillLoadoutResponse;
class RentSkillLoadoutSlotsRequest;
class RentSkillLoadoutSlotsResponse;

// 角色技能(docs/design/class-skills.md)。PlayerSkillListComp 的唯一写入口。
//
// 两类技能共用一张列表、按 Skill.class_id 区分:
//   * 职业技能(class_id = 1..4,四职业 32 个):有等级。已学为 rank >= 1;rank 0 的条目与不在列表里同义,都是未学
//     (修习复用这一条、初始种子原地补 1 重)。存储重数可能高于本版本 max_rank(新版本写入 / 上限下调):
//     原样携带不改写,按 min(存储重数, RankLimit) 生效。
//     职业、解锁等级、等级上限、价格全由 Skill 表 + classskill:: 纯规则决定,客户端只看服务端算好的技能书。
//   * 旧占位技能(class_id = 0 且 battle_model = 0,ID 1..14):调试数值,对任何职业都不生效;存档里已有的条目原样携带。
//     表行留着只给实时施法流程的单测当夹具。
// 加载与重算不按本版本的表改写持久值(docs/design/mixed-version-persist-field-protection.md §12.1):
// 本版本解释不了的内容(查不到表的 id、超上限的重数、归属变了的技能)原样携带,只在运行期不生效 / 按上限生效。
// 角色等级一律按 playerlevel::CappedLevel(LevelComp.level()) 参与计算,存储等级不改写。
//
// 组件归属:PlayerSkillListComp 由加载(PlayerDatabaseMessageFieldsUnmarshal)挂上;职业(PlayerUint32Comp)
// 与等级(LevelComp)同样由加载挂上。本类只取不建,缺组件按服务端故障处理:BuildSkillBook / UpgradeSkill 回
// kServiceUnavailable;缺职业或等级时,读接口(HasSkill / EffectiveRank / FillBattleSnapshot / CollectPassiveBonus)
// 记 ERROR 并按"没有技能 / 没有被动"作答,初始技能也不补发 —— 不按 0 号职业或 1 级补默认值继续算。
// 写操作只发生在 scene 线程(EventLoop),扣费与改等级在同一个回调里完成、同属一条 player_database 记录,
// 由常规存盘整份落库:不存在"钱扣了、等级没涨"或反过来的中间态(与属性洗点 Reset 同一口径)。
class PlayerSkillSystem {
public:
	// 新号创建入口:按当前职业补初始技能。与 InitializeOnLoad 共用同一段逻辑,幂等。
	static void EnsureInitialSkills(entt::entity player);
	// 非零技能表 ID 是否在本版本配置中存在；主动、被动均包含。
	// 不表示玩家已学习或满足职业、等级等使用条件，这些由 CheckSkillUsable 判定。
	static bool IsConfiguredSkill(uint32_t skillTableId);

	// 加载期整理,必须在职业与等级组件挂上之后、属性重算(PlayerAttributeSystem::InitializeOnLoad)之前调用:
	// 先 SanitizeSkillList,再按 Class.skill 补初始技能(职业技能 1 重;已有 rank 0 的种子条目原地补 1 重)。
	// 被动加成随后由属性重算吃进去。
	static void InitializeOnLoad(entt::entity player);

	// 清理存档里的技能列表(加载期与单测用),规则见 class-skills.md §3.2:
	//   * 只剔除 ID 为 0 与重复 ID(保留首条),各打一行 WARN;
	//   * 其余条目原样保留(含条目与组件本层的未知字段):查不到表的 ID、rank 0 的职业技能、超过本版本 max_rank
	//     的重数、旧占位技能、别的职业的技能都不改写,是否生效 / 生效几重由消费侧按本版本的表判定。
	// 查不到表的数量与超上限重数的数量每次加载汇总打一行 WARN。没有要剔除的条目时组件不被替换。
	static void SanitizeSkillList(entt::entity player);

	// 是否拥有且能用:新模型按人物 caster_mask 与生效等级；旧职业技能兼容原职业条件。rank 0 即未学。
	// 等于 CheckSkillUsable 回 kSuccess。
	static bool HasSkill(entt::entity player, uint32_t skillTableId);
	// 同一判定带上原因(施法入口用):能用回 kSuccess;没有这个技能、不生效或不能用回 kInvalidTableId;
	// 缺技能列表、职业或等级(加载不变量被破坏)回 kServiceUnavailable 并记 ERROR;实体无效回 kEntityIsNull。
	static uint32_t CheckSkillUsable(entt::entity player, uint32_t skillTableId);
	// 客户端发起的场景实时施法能不能选这个目标:别的玩家一律不能,玩家之间只在回合制里交手(切磋、匹配)。
	// 实时流程没有敌我、安全区与对人系数,门派技能在这里也不进冷却;以后开放实时对战,先补齐这些再改这里。
	// 目标不存在、不在同一场景等仍由 SkillSystem::ValidateTarget 判,这里放行。
	static bool IsSceneCastTargetAllowed(entt::entity player, entt::entity target);

	// 有等级技能的生效等级 = min(存储重数, 当前角色等级的上限),后者不超过本版本 max_rank;
	// 没学(含 rank 0)/ 不符合施法者资格 / 旧占位技能返回 0。
	static uint32_t EffectiveRank(entt::entity player, uint32_t skillTableId);

	// 技能书:已拥有列表 + 人物可学习的自由技能目录 + 等级 + 余额；没有新模型表时回退旧职业目录。
	// 已拥有列表是显式投影(只带 skill_table_id 与职业技能的存储重数,不带内部 id 与未知字段);
	// player_level 是 CappedLevel 之后的等级;目录 rank 是存储重数(可能高于 max_rank,此时按满重阻断)。
	// 返回 kSuccess;实体无效 kEntityIsNull;缺必需组件 kServiceUnavailable(此时 response 只有 error 以外的空值)。
	static uint32_t BuildSkillBook(entt::entity player, ListSkillsResponse& response);
	// 人物/宝宝共用的目录投影；身份与持有状态由各自唯一写入口校验。
	static void FillCatalogEntry(const SkillTable& row, uint32_t rank, uint32_t level,
		uint64_t balance, uint32_t busyTip, bool pet, SkillCatalogEntry& view,
		bool craftUnlockRequired = false, bool unlockedByBook = false, bool equipped = true);
	static bool IsFreeSkillFor(const SkillTable& row, uint32_t casterMask);

	// 人物「战法·加点」一体化流派方案（永久免费 2 套 + 轻享卡 +2 套 + 按套按月租用 0..5 套，封顶 7 套；每套含 3 被动 + 1 追击 + 1 开场 + 1:1 四维加点）。
	static bool IsSkillEquipped(entt::entity player, uint32_t skillTableId);
	static void SaveLoadout(entt::entity player, const SaveSkillLoadoutRequest& request,
		SaveSkillLoadoutResponse& response);
	static void SwitchLoadout(entt::entity player, const SwitchSkillLoadoutRequest& request,
		SwitchSkillLoadoutResponse& response);
	static void RentLoadoutSlots(entt::entity player, const RentSkillLoadoutSlotsRequest& request,
		RentSkillLoadoutSlotsResponse& response);
	static void RentLoadoutSlotsAt(entt::entity player, const RentSkillLoadoutSlotsRequest& request,
		uint64_t nowUnixSec, RentSkillLoadoutSlotsResponse& response);
	static uint32_t BuildSkillBookAt(entt::entity player, uint64_t nowUnixSec, ListSkillsResponse& response);
	static uint32_t UnlockedLoadoutSchemeCount(entt::entity player);
	static uint32_t UnlockedLoadoutSchemeCountAt(entt::entity player, uint64_t nowUnixSec);
	// 供装备流派方案切换联动使用：仅切激活方案与乐观锁版本，不触发属性重算/推面板（由调用方统一做一次）。
	static bool TrySwitchLinkedLoadout(entt::entity player, uint32_t schemeId, std::string& notice);

	// 修习(学习 = 0 → 1;rank 0 的已有条目原地复用)。整笔拒绝时填 error_message 且不扣钱、不改等级;
	// 部分成功时 upgraded_count < count、stop_tip_id 说明停在哪。无论成败 state 都是处理之后的完整技能书。
	// 存储重数 >= 本版本 max_rank(含超上限携带的)时 PlanUpgrade 一步不走,回 kSkillMaxRankReached、不扣钱。
	static void UpgradeSkill(entt::entity player, const UpgradeSkillRequest& request, UpgradeSkillResponse& response);
	// 研习技能书学会(PlayerCraftSystem::LearnSkillBook 核完书、职业与技能列表组件之后调):没学过(含 rank 0)的记成 1 重,
	// 已学的不动。新学会的和修习一样,自定义方案里当前那套有空槽就装上,不顶掉已装的。
	static void LearnFromBook(entt::entity player, const SkillTable& row);

	// 战斗快照:skill_table_ids 放回合制能施放的(已学的主动技能),skill_ranks 放全部生效技能(含被动)的生效等级。
	static void FillBattleSnapshot(entt::entity player, BattlePlayerSnapshot& snapshot);

	// 被动加成之和(给属性重算用;scene 是这几项被动唯一的消费者,引擎不再叠加)。
	// 比例项 0.08 = +8%;critPercentPoints 是暴击率百分点(5.0 = +5 个百分点)。
	struct PassiveBonus {
		double defense = 0.0;
		double physicalAttack = 0.0;
		double magicAttack = 0.0;
		double maxHealth = 0.0;
		double maxMana = 0.0;
		double speed = 0.0;
		double critPercentPoints = 0.0;
	};
	static PassiveBonus CollectPassiveBonus(entt::entity player);

	// 行分类(只看表,不看玩家)
	static bool IsClassSkill(const SkillTable& row);
	static bool IsPassiveSkill(const SkillTable& row);
	// 回合制能不能施放:被动(passive_stat 非空)、以及老行的被动 / 开关 / 持续施法位都不行。
	// 与引擎 TurnBattleEngine::IsTurnBattleCastableSkill 同一判据,两个进程各守一道。
	static bool IsTurnBattleCastable(const SkillTable& row);
};
