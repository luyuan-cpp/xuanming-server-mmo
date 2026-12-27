"""回合制战斗引擎的 Python 镜像,只给数值平衡仿真用;事实源是 C++ TurnBattleEngine。

每个方法的文档串写明对应的 C++ 函数,任何一边改了规则都据此找到另一边。没有镜像的玩法
(装备与宝宝条目的命中/抗性、回响铃、人宠五行合击、赛季印、周常词缀、锦标赛灵脉、副本智能 AI、
连击/反击/反震三项装备概率)写在 docs/planning/balance-simulation-90pt-report-20261210.md 的仿真器口径一节。
"""

from __future__ import annotations

import copy
from dataclasses import dataclass, field
from enum import IntEnum
import math
import random
import re
from typing import Any, Callable

from .xlsx_loader import TableBundle

# ---- 常量:combat_damage_rules.h / turn_battle_constants.h / class_skill_rules.h ----
K_MAX_LEVEL = 85
K_BASIC_ATTACK_BASE_DAMAGE = 10.0
K_MIN_RECEIVED_RATIO = 0.40  # 护甲、防御、抗性合计最多减伤 60%
K_CRIT_MULT = 2.0
K_PVP_DAMAGE_SCALE = 0.25  # 2026-12-21 第四轮由 0.3 下调,同 C++ kPvpDamageScale
K_PVP_PRIMARY_FOCUS = 1.2
# 对人战行动控制目标上限(第四轮,同 C++ kPvpActionControlTargetCap / kPvpTeamActionControlTargetCap):
# 默认只作用于所选目标,每侧都有 3 名及以上玩家时最多 2 个
K_PVP_ACTION_CONTROL_TARGET_CAP = 1
K_PVP_TEAM_ACTION_CONTROL_TARGET_CAP = 2
K_PVP_TEAM_ACTION_CONTROL_MIN_PLAYERS_PER_SIDE = 3
# 对人战行动控制的命中系数(第四轮,同 C++ kPvpActionControlChanceFactor):乘在夹取之后的最终命中率上
K_PVP_ACTION_CONTROL_CHANCE_FACTOR = 0.8
K_ESCALATION_MIN_MAX_ROUNDS = 10
K_ESCALATION_LEAD_ROUNDS = 7
K_ESCALATION_STEP = 0.10
K_ESCALATION_SUPPORT_FLOOR = 0.20
K_RANKED_MAX_ROUNDS = 20
K_POLARITY_MAX_ROUNDS = 16  # 物法易势 5V5 的回合上限(kPolarityDefaultMaxRounds)
K_POLARITY_DAMAGE_PCT = 115  # 物法易势:与当前强势一系同类的直接主伤害(kPolarityDamageNum / Den)
K_DEFAULT_MAX_ROUNDS = 300
K_ROUND_SECONDS = 6
K_MAX_SUB_BUFF_DEPTH = 8
K_MIN_CLASS_BUFF_MULT = 0.1
K_FORMATION_COUNTER_PCT = 5
# 控制递减(TurnBattleEngine::ControlDiminishFactor,docs/planning/balance-round3-rules-20261221.md 第 1 项):
# 敌方行动控制(状态 1..6)落地后,同一目标再中控制的最终命中率依次乘 0.5、0.25,第 4 次起免疫;
# 距上次中控满 K_CONTROL_DIMINISH_RESET_ROUNDS 回合清零。只护玩家和宝宝,怪物不吃递减。
K_CONTROL_DIMINISH_FACTORS = (1.0, 0.5, 0.25, 0.0)
K_CONTROL_DIMINISH_RESET_ROUNDS = 3

PHYSICAL, MAGIC = 1, 0  # combatdamage::kPhysicalDamage / kMagicDamage
TEAM_ENEMY, TEAM_ALLY, TEAM_SELF = 1, 2, 3
TAG_PHYSICAL, TAG_MAGIC = 1, 2


class Op(IntEnum):
    """BattleEffectOp。"""

    NONE = 0
    DAMAGE = 1
    HEAL = 2
    RESTORE_MANA = 3
    DISPEL_DEBUFF = 4
    DISPEL_BUFF = 5
    MODIFIER = 6
    PERIODIC_DAMAGE = 7
    REVIVE_MARK = 8
    SHIELD = 9
    MANA_SHIELD = 10
    SHARE_DAMAGE = 11
    REFLECT_DAMAGE = 12
    CONTROL = 13
    CONSUME_PERIODIC = 14
    EXTEND_PERIODIC = 15
    DRAIN_MANA = 16
    RETREAT_PET = 17
    TEMPORARY_HEALTH = 18
    MIRROR_SKILL = 19
    PURSUIT_DAMAGE = 20
    APPLY_CHILDREN = 21
    CONDITIONAL_HEAL = 22
    CONDITIONAL_MANA = 23
    EVASION_CHARGE = 24
    GROWING_AURA = 25
    COPY_TARGET_SKILL = 26
    PREPARE_CAST = 27
    HIT_VULNERABILITY = 28
    CONTROL_IMMUNITY = 29


# Persistent() 为假的操作:当场结算,不在身上留状态
INSTANT_OPS = frozenset({
    Op.DAMAGE, Op.HEAL, Op.RESTORE_MANA, Op.DISPEL_DEBUFF, Op.DISPEL_BUFF, Op.CONSUME_PERIODIC,
    Op.EXTEND_PERIODIC, Op.DRAIN_MANA, Op.RETREAT_PET, Op.COPY_TARGET_SKILL,
})


class Stat(IntEnum):
    """BattleModifier。"""

    PHYSICAL_ATTACK = 1
    MAGIC_ATTACK = 2
    DEFENSE = 3
    SPEED = 4
    OUTGOING_DAMAGE = 5
    INCOMING_HEAL = 6
    EVASION = 7
    OUTGOING_HEAL = 8
    MANA_COST = 9
    MAGIC_REDUCTION = 10
    RETREAT_RESIST = 11
    CONTROL_RESIST = 12
    LATER_HIT_REDUCTION = 13
    NEXT_DIRECT_DAMAGE = 14
    ADAPTIVE_DAMAGE = 15
    INCOMING_DAMAGE = 16
    OUTGOING_SHIELD = 17
    OUTGOING_PHYSICAL = 18
    OUTGOING_MAGIC = 19
    SELF_GROWING_DEFENSE = 20
    NEXT_PHYSICAL_ATTACK = 21
    NEXT_MAGIC_ATTACK = 22
    FORBID_PHYSICAL = 23
    FORBID_MAGIC = 24
    SELF_GROWING_DIRECT_DAMAGE = 25
    DEFENSE_PENETRATION = 26
    PERIODIC_DAMAGE_BONUS = 27
    ALL_CONTROL_RESIST = 28


class StateKind(IntEnum):
    """BattleStateKind。"""

    SEAL_ACTIVE = 1
    SEAL_MAGIC = 2
    SEAL_PHYSICAL = 3
    CONFUSION = 4
    SLEEP = 5
    FREEZE = 6
    POISON = 7
    BURN = 8


class Trigger(IntEnum):
    """BattleTrigger。"""

    AFTER_BASIC = 1
    AFTER_SKILL = 2
    AFTER_TAKE = 3
    AFTER_PERIODIC = 4
    AFTER_DODGE = 5
    ROUND_START = 6
    AFTER_DIRECT_ATTACK = 7
    AFTER_CONTROL_ATTEMPT = 8
    AFTER_SUPPORT_CAST = 9


class Origin(IntEnum):
    """BattleDamageOrigin。"""

    DIRECT = 0
    PERIODIC = 1
    REFLECT = 2
    REDIRECT = 3
    RESOURCE_COST = 4
    PURSUIT = 5
    MIRROR = 6
    CONFUSION = 7


DIRECT_LIKE_ORIGINS = frozenset({Origin.DIRECT, Origin.PURSUIT, Origin.MIRROR, Origin.CONFUSION})

# 五行阵法(wuxing_expansion_rules.h kFormations),按队生效
FORMATIONS: dict[int, dict[str, int]] = {
    0: {},
    1: {"counters": 2, "damage_pct": 5, "speed_pct": 1},
    2: {"counters": 3, "taken_reduce_pct": 7, "opening_shield_pct": 4},
    3: {"counters": 4, "speed_pct": 2, "heal_shield_pct": 4},
    4: {"counters": 5, "taken_reduce_pct": 7, "control_resist_pct": 8, "mana_regen_pct": 3},
    5: {"counters": 1, "crit_pct": 4, "pet_damage_pct": 12},
}

# 本命五行 × 阴阳攻守拨片(wuxing_expansion_rules.h kAffinityStances):
# 1=金, 2=木, 3=水, 4=火, 5=土; 1=阳势(攻·破招), 2=阴势(守·化劲); 0=未启用(合成单测 / 公平预设)
DEFAULT_CLASS_WUXING: dict[int, int] = {1: 5, 2: 1, 3: 2, 4: 4}
WUXING_COUNTER_MAP: dict[int, int] = {1: 2, 2: 5, 5: 3, 3: 4, 4: 1}  # 金克木→木克土→土克水→水克火→火克金
WUXING_GENERATE_MAP: dict[int, int] = {1: 3, 3: 2, 2: 4, 4: 5, 5: 1}  # 金生水→水生木→木生火→火生土→土生金
K_WUXING_COUNTER_PCT = 5
K_WUXING_DRAIN_REDUCE_PCT = 3

WUXING_STANCES: dict[tuple[int, int], dict[str, int]] = {
    (1, 1): {"magic_damage_bps": 300, "shield_break_bps": 1200},
    (1, 2): {"magic_damage_bps": 150, "round_mana_regen_pct": 2, "magic_taken_reduce_pct": 3},
    (2, 1): {"heal_shield_pct": 4, "periodic_damage_pct": 6},
    (2, 2): {"max_hp_pct": 4, "incoming_heal_shield_pct": 4},
    (3, 1): {"control_hit_bps": 300, "vs_controlled_damage_pct": 5},
    (3, 2): {"defense_pct": 4, "control_resist_pct": 5},
    (4, 1): {"player_speed_pct": 1, "opening_3round_damage_pct": 4},
    (4, 2): {"crit_pct": 3, "low_hp_taken_reduce_pct": 5},
    (5, 1): {"physical_damage_bps": 300, "physical_penetration_bps": 400},
    (5, 2): {"opening_shield_pct": 4, "reflect_bonus_pct": 8},
}


def wuxing_stance_of(actor: "CombatActor") -> dict[str, int]:
    """AffinityStanceOf:wuxing_element 为 1..5 时返回对应阴阳姿态词条(未填姿态按 1=阳势)。"""
    if not 1 <= actor.wuxing_element <= 5:
        return {}
    stance = actor.yinyang_stance if actor.yinyang_stance in (1, 2) else 1
    return WUXING_STANCES.get((actor.wuxing_element, stance), {})

# 职业技能增减益的 buff_type → 作用属性(ClassSkillStatOfBuffType)
CLASS_BUFF_STAT = {10: "physical_attack", 11: "defense", 13: "speed"}
LEGACY_DEBUFF_BUFF_TYPES = frozenset({4, 5, 6, 7, 8})  # 毒、灼烧、眩晕、沉默、冰冻(IsDebuffEntry 旧行)

# 首领试炼(turn_battle_constants.h)
BOSS_TRIAL_KINDS = frozenset({1, 2, 3, 4, 8, 12, 13, 14})
BOSS_RESCUE_KIND = 5  # 护卫救援:护卫挪到玩家侧受保护,首领蓄力劈砍点名护卫;不是首领试炼类型(无蓄势、破绽、二阶段)
BOSS_STANCE_KINDS = frozenset({2, 8})
BOSS_REJUV_KINDS = frozenset({1, 8})
MONSTER_GUARD_REJUV, MONSTER_GUARD_STANCE = 102, 103
MONSTER_SUPPORT_BREAKER, MONSTER_SUPPORT_DRUMMER = 109, 110
BOSS_EXPOSED_FULL_PCT, BOSS_EXPOSED_PARTIAL_PCT = 35, 20
BOSS_PHASE_TWO_VULN_PCT = 15
BOSS_MOMENTUM_MAX, BOSS_MOMENTUM_STEP_PCT = 3, 12
BOSS_HEAL_BACKLASH_PCT, BOSS_DRUMMER_SHOCK_PCT = 6, 4
BOSS_SPLASH_KEEP_PCT = 60
# 怪物按入场等级缩放(turn_battle_constants.h kEntryLevelScales):(等级, 气血%, 力量%)。Dungeon.scale_by_entry_level=1 的副本里,
# 全部怪物的气血与力量按队内最高等级在锚点之间线性插值(整数除法),首领试炼困难档再乘一道
ENTRY_LEVEL_SCALES: tuple[tuple[int, int, int], ...] = (
    (1, 5, 8), (5, 30, 30), (9, 50, 54), (10, 70, 70), (15, 100, 100),
    (20, 143, 130), (30, 221, 190), (45, 343, 275), (60, 473, 370), (85, 680, 520),
)
BOSS_TRIAL_HARD_HEALTH_PCT = 135
BOSS_TRIAL_HARD_STRENGTH_PCT = 120


def entry_level_scale_pct(level: int, health: bool) -> int:
    """EntryLevelScalePct:低于首锚取首锚,高于末锚取末锚,中间线性插值(锚点单调不减,整数除法与 C++ 一致)。"""
    column = 1 if health else 2
    anchors = ENTRY_LEVEL_SCALES
    if level <= anchors[0][0]:
        return anchors[0][column]
    for lo, hi in zip(anchors, anchors[1:]):
        if level <= hi[0]:
            return lo[column] + (hi[column] - lo[column]) * (level - lo[0]) // (hi[0] - lo[0])
    return anchors[-1][column]


def entry_scale_bp(level: int, hard: bool) -> tuple[int, int]:
    """InitMonsters 按入场等级的缩放(万分比):(气血, 力量) = 等级百分比 × 难度百分比。"""
    return (entry_level_scale_pct(level, True) * (BOSS_TRIAL_HARD_HEALTH_PCT if hard else 100),
            entry_level_scale_pct(level, False) * (BOSS_TRIAL_HARD_STRENGTH_PCT if hard else 100))


class UnmodelledEffectError(RuntimeError):
    """表里出现了本镜像不认识的效果操作:宁可停下也不悄悄算错。"""


def eval_damage_expr(expr: Any, level: float) -> float:
    """Skill.damage 表达式求值(只认数字、level 和四则运算)。"""
    if expr is None:
        return 0.0
    if isinstance(expr, (int, float)):
        return float(expr)
    text = str(expr).strip()
    if not text or not re.fullmatch(r"[0-9+\-*/().\slevel]+", text):
        return 0.0
    try:
        return float(eval(text, {"__builtins__": {}}, {"level": float(level)}))
    except Exception:  # noqa: BLE001 - 坏表达式按 0 处理,与导表器的求值失败口径一致
        return 0.0


def is_active_skill(row: dict[str, Any]) -> bool:
    """PlayerSkillSystem::IsPassiveSkill 的反面:新技能看 ability_kind,职业技能看有没有被动属性。"""
    if int(row.get("battle_model", 0) or 0) == 1:
        return int(row.get("ability_kind", 0) or 0) == 1
    return not row.get("passive_stat")


def floor_bps(value: int, bps: int) -> int:
    """equipbattle::FloorBps。"""
    return value * min(bps, 10000) // 10000


def rank_factor(rank: int, step: float) -> float:
    """classskill::LinearRankFactor:伤害、辅助每重 +2%,被动每重 +5%,0 重按 1 重算。"""
    return 1.0 + step * max(0, rank - 1)


def whole(value: float) -> int:
    """Whole():非正、非有限数为 0,其余向下取整。"""
    return int(value) if value > 0 and math.isfinite(value) else 0


# ---------------------------------------------------------------------------
# 表行:只取战斗用到的列,建一次复用
# ---------------------------------------------------------------------------

def _num(row: dict[str, Any], key: str, default: float = 0) -> Any:
    value = row.get(key)
    return default if value in (None, "") else value


@dataclass(frozen=True)
class BuffSpec:
    id: int
    op: int
    stat: int
    ratio: float
    secondary_ratio: float
    per_level: float
    value_basis: int
    state_kind: int
    duration: int
    tick_count: int
    tick_on_apply: bool
    effect_target: int
    effect_count: int
    chance: float
    refresh_policy: int
    key: int
    hit_limit: int
    damage_filter: int
    priority: int
    trigger: int
    trigger_chance: float
    per_round_limit: int
    stack_limit: int
    start_round: int
    keep_on_death: bool
    require_living_caster: bool
    required_tag: str
    second_required_tag: str
    tags: frozenset[str]
    sub_buff: tuple[int, ...]
    target_sub_buff: tuple[int, ...]
    target_count: int
    pet_target_count: int
    buff_type: int
    duration_seconds: float

    @staticmethod
    def from_row(row: dict[str, Any]) -> "BuffSpec":
        op = int(_num(row, "battle_op"))
        if not 0 <= op <= max(Op):
            raise UnmodelledEffectError(f"Buff {row['id']} uses battle_op {op}, which the simulator does not mirror")
        return BuffSpec(
            id=int(row["id"]), op=op, stat=int(_num(row, "modifier_stat")), ratio=float(_num(row, "ratio")),
            secondary_ratio=float(_num(row, "secondary_ratio")), per_level=float(_num(row, "per_level")),
            value_basis=int(_num(row, "value_basis")), state_kind=int(_num(row, "state_kind")),
            duration=int(_num(row, "duration_rounds")), tick_count=int(_num(row, "tick_count")),
            tick_on_apply=bool(_num(row, "tick_on_apply")), effect_target=int(_num(row, "effect_target")),
            effect_count=int(_num(row, "effect_count")), chance=float(_num(row, "application_chance")),
            refresh_policy=int(_num(row, "refresh_policy")), key=int(_num(row, "stack_key")) or int(row["id"]),
            hit_limit=int(_num(row, "hit_limit")), damage_filter=int(_num(row, "damage_filter")),
            priority=int(_num(row, "effect_priority")), trigger=int(_num(row, "trigger_event")),
            trigger_chance=float(_num(row, "trigger_chance")), per_round_limit=int(_num(row, "per_round_limit")),
            stack_limit=int(_num(row, "stack_limit")), start_round=int(_num(row, "start_round")),
            keep_on_death=bool(_num(row, "keep_on_death")), require_living_caster=bool(_num(row, "require_living_caster")),
            required_tag=str(row.get("required_tag") or ""), second_required_tag=str(row.get("second_required_tag") or ""),
            tags=frozenset((row.get("tag") or {}).keys()), sub_buff=tuple(row.get("sub_buff") or ()),
            target_sub_buff=tuple(row.get("target_sub_buff") or ()), target_count=int(_num(row, "target_count")),
            pet_target_count=int(_num(row, "pet_target_count")), buff_type=int(_num(row, "buff_type")),
            duration_seconds=float(_num(row, "duration")),
        )


@dataclass(frozen=True)
class SkillSpec:
    id: int
    battle_model: int
    class_id: int
    target_team: int
    max_targets: int
    pet_max_targets: int
    mana_percent: float
    cooldown: int
    damage_type: int
    attack_multiplier: float
    damage_expr: Any
    effect: tuple[int, ...]
    init_effect: tuple[int, ...]
    ability_kind: int
    caster_mask: int
    unlock_level: int
    action_tags: int
    health_cost_mode: int
    allow_dead_target: bool
    max_battle_uses: int
    forbid_copy: bool
    secondary_policy: int
    initiative: int
    heal_multiplier: float
    heal_per_level: float
    execute_threshold: float
    execute_bonus: float
    restore_mana_percent: float
    dispel_count: int
    buff_percent: float
    passive_stat: str
    passive_percent: float
    active: bool
    pvp_damage_pct: int  # 对人战伤害百分比:0 = 不调整;其余按百分比乘本技能的直接伤害与按属性折算的持续伤害(第四轮)
    pet_pvp_value_pct: int  # 宝宝施放时的对人战效果数值百分比:0 = 不调整;只在对人战乘到宝宝施放时按配置结算的治疗、护盾等数值上(第四轮)

    @property
    def configured(self) -> bool:
        return self.battle_model == 1

    @property
    def heals(self) -> bool:
        return self.heal_multiplier > 0 or self.heal_per_level > 0

    @staticmethod
    def from_row(row: dict[str, Any]) -> "SkillSpec":
        return SkillSpec(
            id=int(row["id"]), battle_model=int(_num(row, "battle_model")), class_id=int(_num(row, "class_id")),
            target_team=int(_num(row, "target_team")), max_targets=int(_num(row, "max_targets")),
            pet_max_targets=int(_num(row, "pet_max_targets")), mana_percent=float(_num(row, "mana_percent")),
            cooldown=int(_num(row, "cooldown_rounds")), damage_type=int(_num(row, "damage_type")),
            attack_multiplier=float(_num(row, "attack_multiplier")), damage_expr=row.get("damage"),
            effect=tuple(row.get("effect") or ()), init_effect=tuple(row.get("init_effect") or ()),
            ability_kind=int(_num(row, "ability_kind")), caster_mask=int(_num(row, "caster_mask")),
            unlock_level=int(_num(row, "unlock_level")), action_tags=int(_num(row, "action_tags")),
            health_cost_mode=int(_num(row, "health_cost_mode")), allow_dead_target=bool(_num(row, "allow_dead_target")),
            max_battle_uses=int(_num(row, "max_battle_uses")), forbid_copy=bool(_num(row, "forbid_copy")),
            secondary_policy=int(_num(row, "secondary_target_policy")), initiative=int(_num(row, "initiative")),
            heal_multiplier=float(_num(row, "heal_multiplier")), heal_per_level=float(_num(row, "heal_per_level")),
            execute_threshold=float(_num(row, "execute_heal_threshold")), execute_bonus=float(_num(row, "execute_heal_bonus")),
            restore_mana_percent=float(_num(row, "restore_mana_percent")), dispel_count=int(_num(row, "dispel_count")),
            buff_percent=float(_num(row, "buff_percent")), passive_stat=str(row.get("passive_stat") or ""),
            passive_percent=float(_num(row, "passive_percent")), active=is_active_skill(row),
            pvp_damage_pct=int(_num(row, "pvp_damage_pct")),
            pet_pvp_value_pct=int(_num(row, "pet_pvp_value_pct")),
        )


@dataclass(frozen=True)
class ArtifactSpec:
    """EquipArtifact 一行(效果 id 与行 id 相同)。"""

    effect: int
    bonus_bps: int
    cap_bps: int
    per_round_limit: int
    battle_limit: int
    active_rounds: int
    health_threshold_bps: int


@dataclass(frozen=True)
class TableSpecs:
    skills: dict[int, SkillSpec]
    buffs: dict[int, BuffSpec]
    artifacts: dict[int, ArtifactSpec]


_SPEC_CACHE: dict[int, tuple[TableBundle, TableSpecs]] = {}


def table_specs(bundle: TableBundle) -> TableSpecs:
    """按表包对象缓存;反事实仿真会新建表包,自然拿到新的一份。"""
    cached = _SPEC_CACHE.get(id(bundle))
    if cached is not None and cached[0] is bundle:
        return cached[1]
    specs = TableSpecs(
        skills={int(r["id"]): SkillSpec.from_row(r) for r in bundle.rows("Skill")},
        buffs={int(r["id"]): BuffSpec.from_row(r) for r in bundle.rows("Buff")},
        artifacts={int(r["id"]): ArtifactSpec(
            effect=int(r["id"]), bonus_bps=int(_num(r, "bonus_bps")), cap_bps=int(_num(r, "cap_bps")),
            per_round_limit=int(_num(r, "per_round_limit")), battle_limit=int(_num(r, "battle_limit")),
            active_rounds=int(_num(r, "active_rounds")), health_threshold_bps=int(_num(r, "health_threshold_bps")),
        ) for r in bundle.rows("EquipArtifact")},
    )
    _SPEC_CACHE[id(bundle)] = (bundle, specs)
    return specs


# ---------------------------------------------------------------------------
# 局内单位与状态
# ---------------------------------------------------------------------------

@dataclass(eq=False)
class State:
    """BattleBuffEntry:身上的一条状态(新技能状态,或 battle_op = 0 的职业技能增减益)。"""

    spec: BuffSpec
    caster_id: int
    skill_id: int
    instance: int
    snapshot: int = 0
    capacity: int = 0
    hits: int = 0
    ticks: int = 0
    remain_rounds: int = 0
    applied_round: int = 0
    tick_round: int = 0
    stacks: int = 0
    extensions_used: int = 0
    heal_snapshot: float | None = None
    chosen_stat: int = 0
    secondary_value: int = 0
    last_trigger_round: int = 0
    trigger_count: int = 0
    stat_percent: float = 0.0


@dataclass(eq=False)
class CombatActor:
    actor_id: int
    name: str
    team: int  # 0 = A 方(进攻方 / 玩家方), 1 = B 方
    actor_type: str  # "player" / "pet" / "monster"
    level: int
    class_id: int = 0
    archetype: str = "balanced"
    max_hp: int = 100
    hp: int = 100
    max_mp: int = 100
    mp: int = 100
    phys_atk: int = 0
    mag_atk: int = 0
    defense: int = 0
    armor: int = 0
    strength: int = 0
    speed: int = 240
    crit_chance: int = 0  # 整数百分比
    resist_pct: int = 0
    skill_ids: list[int] = field(default_factory=list)  # 本局可施放的主动技能(skill_table_ids)
    skill_ranks: dict[int, int] = field(default_factory=dict)  # 已学技能的生效重数(含被动)
    pet_entry_mods: dict[int, float] = field(default_factory=dict)  # 宝宝条目通道 → 加成比例
    formation_id: int = 0
    wuxing_element: int = 0
    yinyang_stance: int = 0
    is_boss: bool = False
    monster_table_id: int = 0
    owner_id: int = 0
    artifacts: list[int] = field(default_factory=list)  # 法宝效果 id(EquipArtifact.id)
    spam_skill_id: int = 0

    # 局内状态
    dead: bool = False
    fled: bool = False
    withdraw_until_round: int = 0
    defending: bool = False
    cooldowns: dict[int, int] = field(default_factory=dict)
    use_counts: dict[int, int] = field(default_factory=dict)
    states: list[State] = field(default_factory=list)
    artifact_usage: dict[int, list[int]] = field(default_factory=dict)  # 效果 → [本场次数, 上次回合, 该回合次数]
    round_effect_usage: dict[int, int] = field(default_factory=dict)
    entry_max_hp: int = 0
    entry_max_mp: int = 0

    def alive(self) -> bool:
        """IsActorActive。"""
        return not self.dead and not self.fled


@dataclass
class Ctx:
    """EffectContext:一次效果调用的临时上下文。"""

    skill_id: int = 0
    rank: int = 1
    paid_health: int = 0
    paid_mana: int = 0
    actual_damage: int = 0
    origin: Origin = Origin.DIRECT
    scale: float = 1.0
    hit_ordinal: int = 0
    periodic_state: int = 0
    critical: bool = False
    primary: int = 0
    heal_ordinal: int = 0
    shield_ordinal: int = 0
    equipment_heal: bool = False
    healing_snapshot: bool = False
    multi_target: bool = False
    focus_bonus: bool = False
    is_primary_focus: bool = False
    prepared_cast: bool = False


Action = tuple[str, int, int]  # (attack / skill / defend / recall, 技能 id, 目标 id)
Policy = Callable[["Battle", CombatActor], "Action | None"]


@dataclass
class DamageRecord:
    """一条伤害事件里 InspectDirectStrike 与首领化劲判定要看的字段。"""

    source_id: int
    target_id: int
    skill_id: int
    origin: Origin
    dealt: int
    absorbed: int
    reflect: bool


# ---------------------------------------------------------------------------
# 战斗
# ---------------------------------------------------------------------------

class Battle:
    """一场战斗,对应 TurnBattleEngine 的一个实例。"""

    def __init__(
        self,
        bundle: TableBundle,
        team_a: list[CombatActor],
        team_b: list[CombatActor],
        rng: random.Random,
        policy: Policy,
        *,
        is_pvp: bool,
        max_rounds: int,
        boss_meta: dict[str, Any] | None = None,
        polarity: bool = False,
    ) -> None:
        specs = table_specs(bundle)
        self.skills, self.buffs, self.artifact_specs = specs.skills, specs.buffs, specs.artifacts
        self.rng = rng
        self.policy = policy
        self.is_pvp = is_pvp  # 仿真里的人战都按正式会武算:回合打满判平,有主目标凝锋与战意渐盛
        self.max_rounds = max_rounds
        self.actors = team_a + team_b
        self.by_id = {a.actor_id: a for a in self.actors}
        # 护卫救援(InitMonsters):第一只非首领怪挪到玩家侧当受保护护卫,不走怪物 AI,每回合默认防御
        self.protected_guard_id = 0
        if boss_meta and int(boss_meta.get("boss_trial_kind", 0) or 0) == BOSS_RESCUE_KIND:
            guard = next((a for a in team_b if a.actor_type == "monster" and not a.is_boss), None)
            if guard is not None:
                guard.team = 0
                self.protected_guard_id = guard.actor_id
        self.round = 1
        # 物法易势(InitSpecialEncounterState):开局强势的一系随机;不开易势就不抽随机数
        self.first_polarity: int | None = rng.choice((PHYSICAL, MAGIC)) if polarity else None
        self.control_diminish: dict[int, tuple[int, int]] = {}  # actor_id → (窗口内已中控次数, 最近一次中控的回合)
        self.group_id = 0
        self.next_instance = 1
        self.pending: dict[int, Action] = {}
        self.round_start_speeds: dict[int, int] = {}
        self.damage_log: list[DamageRecord] = []
        # 每队的阵法取请求里这一侧排在最前的玩家(队长);他没摆阵,全队就没有阵
        self.formation = {
            team: next((a.formation_id for a in self.actors if a.team == team and a.actor_type == "player"), 0)
            for team in (0, 1)
        }
        self.has_wuxing_affinity = any(1 <= a.wuxing_element <= 5 for a in self.actors)
        for actor in self.actors:
            max_hp_pct = wuxing_stance_of(actor).get("max_hp_pct", 0)
            if max_hp_pct > 0 and actor.max_hp > 0:
                old_max = actor.max_hp
                new_max = max(1, old_max * (100 + max_hp_pct) // 100)
                actor.max_hp = new_max
                actor.hp = new_max if actor.hp >= old_max else (max(1, actor.hp * new_max // old_max) if actor.hp > 0 else 0)
            actor.entry_max_hp, actor.entry_max_mp = actor.max_hp, actor.max_mp
        self.boss = BossEncounter(self, boss_meta) if boss_meta and (
            boss_meta.get("festival") or boss_meta.get("boss_trial_kind", 0) in BOSS_TRIAL_KINDS
            or boss_meta.get("boss_trial_kind", 0) == BOSS_RESCUE_KIND) else None
        for actor in self.actors:
            self.initialize_abilities(actor)
        # 地载阵 / 阴土开局护盾:独立的吸收池,不是状态,驱散不掉、也不会到期(Initialize 末尾)
        self.opening_shield = {}
        for a in self.actors:
            shield_pct = (FORMATIONS[self.formation[a.team]].get("opening_shield_pct", 0)
                          + wuxing_stance_of(a).get("opening_shield_pct", 0))
            if a.alive() and a.max_hp > 0 and shield_pct > 0:
                self.opening_shield[a.actor_id] = max(1, a.max_hp * shield_pct // 100)
        if self.boss is not None:
            self.boss.refresh_telegraphs()

    def actor_wuxing_element(self, actor: CombatActor) -> int:
        if 1 <= actor.wuxing_element <= 5:
            return actor.wuxing_element
        if self.has_wuxing_affinity and actor.actor_type == "monster" and actor.monster_table_id > 0:
            return ((actor.monster_table_id - 1) % 5) + 1
        return 0

    # ---- 查询 ----

    def skill(self, skill_id: int) -> SkillSpec | None:
        return self.skills.get(skill_id)

    def alive_enemies(self, actor: CombatActor) -> list[CombatActor]:
        return [a for a in self.actors if a.team != actor.team and a.alive()]

    def alive_allies(self, actor: CombatActor) -> list[CombatActor]:
        return [a for a in self.actors if a.team == actor.team and a.alive()]

    def has_configured_states(self, actor: CombatActor) -> bool:
        return any(st.spec.op != Op.NONE for st in actor.states)

    def has_state(self, actor: CombatActor, kind: int) -> bool:
        """HasConfiguredState。"""
        return any(st.spec.op == Op.CONTROL and st.spec.state_kind == kind for st in actor.states)

    def has_tag(self, actor: CombatActor, tag: str) -> bool:
        """HasBuffTag:空标签恒为真。"""
        return not tag or any(tag in st.spec.tags for st in actor.states)

    def modifier(self, actor: CombatActor, stat: int) -> float:
        """ConfiguredModifier:同一属性取一个最强正项加一个最强负项,依赖施法者存活的条目在施法者倒下后不算。"""
        gain = loss = 0.0
        for st in actor.states:
            spec = st.spec
            if spec.stat != stat or (spec.op != Op.MODIFIER and spec.op != Op.GROWING_AURA):
                continue
            if spec.require_living_caster:
                caster = self.by_id.get(st.caster_id)
                if caster is None or not caster.alive():
                    continue
            value = spec.ratio * (st.stacks if spec.op == Op.GROWING_AURA else 1)
            gain, loss = max(gain, value), min(loss, value)
        return gain + loss

    def class_buff_multiplier(self, actor: CombatActor, stat: str) -> float:
        """ClassBuffStatMultiplier:职业技能增减益同向只取最强,正负相加,下限 0.1。"""
        gain = loss = 0.0
        found = False
        for st in actor.states:
            if st.spec.op == Op.NONE and st.stat_percent != 0.0 and CLASS_BUFF_STAT.get(st.spec.buff_type) == stat:
                found = True
                gain, loss = max(gain, st.stat_percent), min(loss, st.stat_percent)
        return max(K_MIN_CLASS_BUFF_MULT, 1.0 + gain + loss) if found else 1.0

    def effective_physical_attack(self, actor: CombatActor) -> int:
        multiplier = self.class_buff_multiplier(actor, "physical_attack") * max(0.1, 1 + self.modifier(actor, Stat.PHYSICAL_ATTACK))
        if actor.is_boss and self.boss is not None and self.boss.disheartened_until >= self.round:
            multiplier *= 0.85
        return actor.phys_atk if multiplier == 1.0 else math.floor(actor.phys_atk * multiplier)

    def effective_magic_attack(self, actor: CombatActor) -> int:
        return whole(actor.mag_atk * max(0.1, 1.0 + self.modifier(actor, Stat.MAGIC_ATTACK)))

    def effective_defense(self, actor: CombatActor) -> int:
        multiplier = self.class_buff_multiplier(actor, "defense") * max(
            0.1, 1 + self.modifier(actor, Stat.DEFENSE) + self.modifier(actor, Stat.SELF_GROWING_DEFENSE))
        if self.boss is not None and self.boss.sunder_until.get(actor.actor_id, 0) >= self.round:
            multiplier *= 0.80
        def_pct = wuxing_stance_of(actor).get("defense_pct", 0)
        if def_pct:
            multiplier *= (100 + def_pct) / 100
        return actor.defense if multiplier == 1.0 else math.floor(actor.defense * multiplier)

    def effective_speed(self, actor: CombatActor) -> int:
        multiplier = self.class_buff_multiplier(actor, "speed") * max(0.1, 1 + self.modifier(actor, Stat.SPEED))
        # 阵法与阳火速度只加人物,宝宝按自身速度出手(第四轮):同养成的宝宝不再因阵法整队抢在对面宝宝之前
        speed_pct = (FORMATIONS[self.formation[actor.team]].get("speed_pct", 0)
                     + wuxing_stance_of(actor).get("player_speed_pct", 0)) if actor.actor_type == "player" else 0
        if speed_pct:
            multiplier *= (100 + speed_pct) / 100
        return actor.speed if multiplier == 1.0 else math.floor(actor.speed * multiplier)

    def physical_forbidden(self, actor: CombatActor) -> bool:
        return self.modifier(actor, Stat.FORBID_PHYSICAL) > 0

    def magic_forbidden(self, actor: CombatActor) -> bool:
        return self.modifier(actor, Stat.FORBID_MAGIC) > 0

    def action_locked(self, actor: CombatActor) -> bool:
        """IsActionLocked:冻结、昏睡、混乱的单位没有指令权。"""
        return any(self.has_state(actor, k) for k in (StateKind.FREEZE, StateKind.SLEEP, StateKind.CONFUSION))

    def control_locked(self, actor: CombatActor) -> bool:
        """IsActorControlLocked:首领与护卫的预告机制被任何行动控制打断。"""
        return any(self.has_state(actor, k) for k in range(1, 7))

    def is_listener(self, st: State) -> bool:
        """IsConfiguredListenerBuff:被动、追击技能开场挂上的监听条目。"""
        skill = self.skills.get(st.skill_id)
        return (skill is not None and skill.configured and skill.ability_kind in (2, 3)
                and st.spec.id in skill.init_effect)

    def is_debuff(self, st: State) -> bool:
        """IsDebuffEntry。"""
        spec = st.spec
        if spec.op != Op.NONE:
            if "Debuff" in spec.tags:
                return True
            if "Buff" in spec.tags:
                return False
            if spec.op in (Op.CONTROL, Op.PERIODIC_DAMAGE):
                return True
            if spec.op in (Op.MODIFIER, Op.GROWING_AURA):
                return spec.ratio > 0 if spec.stat in (Stat.MANA_COST, Stat.INCOMING_DAMAGE) else spec.ratio < 0
            return False
        return st.stat_percent < 0 or "Debuff" in spec.tags or spec.buff_type in LEGACY_DEBUFF_BUFF_TYPES

    def active_polarity(self) -> int | None:
        """UpdatePolarityForRound:从开局那一系起,每两回合换到另一系;不开物法易势时为 None。"""
        if self.first_polarity is None or (self.round - 1) // 2 % 2 == 0:
            return self.first_polarity
        return MAGIC if self.first_polarity == PHYSICAL else PHYSICAL

    def escalation_stacks(self) -> int:
        """EscalationStacks:正式会武回合上限 >= 10 时,自 max_rounds - 7 回合起每回合一层。"""
        if not self.is_pvp or self.max_rounds < K_ESCALATION_MIN_MAX_ROUNDS:
            return 0
        start = self.max_rounds - K_ESCALATION_LEAD_ROUNDS
        return self.round - start + 1 if self.round >= start else 0

    def escalation_support_multiplier(self) -> float:
        return max(K_ESCALATION_SUPPORT_FLOOR, 1.0 - K_ESCALATION_STEP * self.escalation_stacks())

    def subject_allowed(self, actor: CombatActor, skill: SkillSpec) -> bool:
        """ConfiguredSubjectAllowed。"""
        mask = 2 if actor.actor_type == "pet" else 1
        return skill.configured and skill.caster_mask & mask != 0 and actor.level >= skill.unlock_level

    def configured_rank(self, actor: CombatActor, skill: SkillSpec | None) -> int:
        if skill is None or not self.subject_allowed(actor, skill):
            return 0
        return actor.skill_ranks.get(skill.id, 0)

    def outgoing_heal_bonus(self, actor: CombatActor) -> float:
        """OutgoingHealBonus:「治疗加成」被动(1306)按被动重数系数。"""
        bonus = 0.0
        for skill_id in sorted(actor.skill_ranks):
            skill = self.skills.get(skill_id)
            if skill is not None and skill.passive_stat == "outgoingHeal":
                bonus += skill.passive_percent * rank_factor(actor.skill_ranks[skill_id], 0.05)
        return bonus

    def equipment_outgoing_heal(self, actor: CombatActor) -> float:
        """EquipmentOutgoingHeal:治疗被动 + 修正 + 宝宝治疗条目(装备治疗词条未镜像)。"""
        pet_heal = actor.pet_entry_mods.get(3, 0.0) if actor.actor_type == "pet" else 0.0
        return self.outgoing_heal_bonus(actor) + self.modifier(actor, Stat.OUTGOING_HEAL) + pet_heal

    def mana_cost(self, actor: CombatActor, skill: SkillSpec) -> int:
        """SkillManaCost:按最大法力比例向上取整、至少 1;新技能再按耗蓝修正打折(最多 30%,不会加价)。"""
        if skill.mana_percent <= 0:
            return 0
        original = max(1, math.ceil(round(actor.max_mp * skill.mana_percent, 6)))
        if not skill.configured:
            return original
        discount = int(min(max(-10000 * self.modifier(actor, Stat.MANA_COST), 0.0), 3000.0))
        return max(1, original - floor_bps(original, discount))

    # ---- 法宝(只人物有) ----

    def available_artifacts(self, actor: CombatActor, effect: int) -> list[ArtifactSpec]:
        """AvailableArtifacts。"""
        spec = self.artifact_specs.get(effect)
        if spec is None or actor.actor_type != "player" or not actor.alive() or effect not in actor.artifacts:
            return []
        used, last_round, round_count = actor.artifact_usage.get(effect, [0, 0, 0])
        if spec.active_rounds > 0 and self.round > spec.active_rounds:
            return []
        if spec.battle_limit > 0 and used >= spec.battle_limit:
            return []
        if spec.per_round_limit > 0 and last_round == self.round and round_count >= spec.per_round_limit:
            return []
        return [spec]

    def use_artifact(self, actor: CombatActor, spec: ArtifactSpec) -> None:
        used, last_round, round_count = actor.artifact_usage.get(spec.effect, [0, 0, 0])
        actor.artifact_usage[spec.effect] = [used + 1, self.round, round_count + 1 if last_round == self.round else 1]

    # ---- 行动校验 ----

    def skill_blocked(self, actor: CombatActor, skill: SkillSpec) -> bool:
        """CheckSkillCastable 为假:类型、重数、封印、禁物法、蓄力中、冷却、次数、气血、法力。"""
        if not skill.active:
            return True
        if skill.configured:
            if not self.subject_allowed(actor, skill) or self.configured_rank(actor, skill) == 0:
                return True
        elif skill.class_id and actor.skill_ranks.get(skill.id, 0) == 0:
            return True
        if self.has_state(actor, StateKind.SEAL_ACTIVE):
            return True
        tags = skill.action_tags & (TAG_PHYSICAL | TAG_MAGIC)
        if not skill.configured and (not skill.class_id or skill.target_team == TEAM_ENEMY):
            tags = TAG_PHYSICAL if skill.damage_type == PHYSICAL else TAG_MAGIC
        if tags & TAG_PHYSICAL and (self.has_state(actor, StateKind.SEAL_PHYSICAL) or self.physical_forbidden(actor)):
            return True
        if tags & TAG_MAGIC and (self.has_state(actor, StateKind.SEAL_MAGIC) or self.magic_forbidden(actor)):
            return True
        if skill.configured and self.charging_skill(actor) and any(
                self.buffs.get(e) is not None and self.buffs[e].op == Op.PREPARE_CAST for e in skill.effect):
            return True
        if actor.cooldowns.get(skill.id, 0) > 0:
            return True
        if skill.configured and skill.max_battle_uses > 0 and actor.use_counts.get(skill.id, 0) >= skill.max_battle_uses:
            return True
        if skill.configured and skill.health_cost_mode == 1 and actor.hp <= 1:
            return True
        return self.mana_cost(actor, skill) > actor.mp

    def configured_target_allowed(self, actor: CombatActor, target: CombatActor, skill: SkillSpec) -> bool:
        """ConfiguredTargetAllowed。"""
        if target.fled or (target.dead and not skill.allow_dead_target):
            return False
        if skill.target_team == TEAM_SELF:
            return target is actor
        if (target.team == actor.team) != (skill.target_team == TEAM_ALLY):
            return False
        if skill.health_cost_mode == 2 and target is actor:
            return False
        for effect_id in skill.effect:
            spec = self.buffs.get(effect_id)
            if spec is None:
                continue
            if spec.op == Op.RETREAT_PET and target.actor_type != "pet":
                return False
            if spec.op == Op.COPY_TARGET_SKILL and target.is_boss:
                return False
        return True

    def skill_target_valid(self, actor: CombatActor, skill: SkillSpec, target_id: int) -> bool:
        """ValidateSkillCastTarget:点了目标就要合法;没点就要场上有合法目标。职业技能点中已倒下的单位不算错。"""
        if skill.configured:
            if target_id:
                target = self.by_id.get(target_id)
                return target is not None and self.configured_target_allowed(actor, target, skill)
            return any(self.configured_target_allowed(actor, c, skill) for c in self.actors)
        if skill.target_team == TEAM_SELF:
            return target_id in (0, actor.actor_id)
        if target_id == 0:
            return True
        target = self.by_id.get(target_id)
        return target is not None and (target.team == actor.team) == (skill.target_team == TEAM_ALLY)

    def action_allowed(self, actor: CombatActor, action: Action) -> bool:
        """CheckActionPrerequisites。"""
        if self.has_state(actor, StateKind.FREEZE) or self.has_state(actor, StateKind.SLEEP) or not actor.alive():
            return False
        kind, skill_id, target_id = action
        if kind == "attack":
            return not (self.has_state(actor, StateKind.SEAL_PHYSICAL) or self.physical_forbidden(actor))
        if kind == "defend":
            return True
        if kind == "recall":
            pet = self.by_id.get(target_id)
            return (actor.actor_type == "player" and pet is not None and pet.actor_type == "pet"
                    and pet.owner_id == actor.actor_id and pet.fled and not pet.dead
                    and 0 < pet.withdraw_until_round <= self.round)
        skill = self.skills.get(skill_id)
        if kind != "skill" or skill is None or skill_id not in actor.skill_ids:
            return False
        return not self.skill_blocked(actor, skill) and self.skill_target_valid(actor, skill, target_id)

    def charging_skill(self, actor: CombatActor) -> int:
        """SyncChargingSkillId:身上蓄力状态的来源技能。"""
        return next((st.skill_id for st in actor.states if st.spec.op == Op.PREPARE_CAST), 0)

    def action_initiative(self, actor: CombatActor) -> int:
        """ActionInitiative:只有本回合真能放出去的技能才带先手优先级。"""
        action = self.pending.get(actor.actor_id)
        if action is None or action[0] != "skill":
            return 0
        skill = self.skills.get(action[1])
        if skill is None or skill.initiative == 0 or not (skill.configured or skill.class_id):
            return 0
        return skill.initiative if self.action_allowed(actor, action) else 0

    # ---- 选目标 ----

    def subject_max_targets(self, actor: CombatActor, skill: SkillSpec) -> int:
        if actor.actor_type == "pet":
            return skill.pet_max_targets or skill.max_targets
        return skill.max_targets

    def select_configured_targets(self, actor: CombatActor, skill: SkillSpec, primary_id: int) -> list[int]:
        """SelectConfiguredTargets:选中的合法主目标排第一,其余按副目标策略补满,并列与随机策略都用引擎随机数。"""
        count = max(1, skill.pet_max_targets if actor.actor_type == "pet" else skill.max_targets)
        if skill.target_team == TEAM_SELF:
            count = 1
        elif self.is_pvp and self.carries_action_control(skill):
            count = min(count, self.pvp_action_control_target_cap())
        targets: list[int] = []
        candidates: list[CombatActor] = []
        for candidate in self.actors:
            if not self.configured_target_allowed(actor, candidate, skill):
                continue
            if candidate.actor_id == primary_id:
                targets.append(primary_id)
            else:
                candidates.append(candidate)
        policy = skill.secondary_policy
        while len(targets) < count and candidates:
            if policy == 0:
                pool = candidates
            else:
                best = max(self._policy_score(policy, c) for c in candidates)
                pool = [c for c in candidates if abs(self._policy_score(policy, c) - best) <= 1e-12]
            chosen = pool[0] if len(pool) == 1 else pool[self.rng.randrange(len(pool))]
            targets.append(chosen.actor_id)
            candidates.remove(chosen)
        return targets

    def pvp_skill_damage_factor(self, skill_id: int) -> float:
        """PvpSkillDamageFactor:对人战乘技能表 pvp_damage_pct(0 = 不调整);打怪恒为 1(第四轮)。"""
        skill = self.skills.get(skill_id)
        return skill.pvp_damage_pct / 100.0 if self.is_pvp and skill is not None and skill.pvp_damage_pct > 0 else 1.0

    def pvp_action_control_target_cap(self) -> int:
        """PvpActionControlTargetCap:每侧都有 3 名及以上玩家时 2,否则 1(第四轮)。"""
        players = [sum(1 for a in self.actors if a.team == team and a.actor_type == "player") for team in (0, 1)]
        return (K_PVP_TEAM_ACTION_CONTROL_TARGET_CAP if min(players) >= K_PVP_TEAM_ACTION_CONTROL_MIN_PLAYERS_PER_SIDE
                else K_PVP_ACTION_CONTROL_TARGET_CAP)

    def carries_action_control(self, skill: SkillSpec) -> bool:
        """CarriesActionControl:技能效果里有行动控制(状态 1~6);对人战只作用于所选目标(第四轮)。"""
        return any(
            (spec := self.buffs.get(e)) is not None and spec.op == Op.CONTROL and 1 <= spec.state_kind <= 6
            for e in skill.effect)

    def _policy_score(self, policy: int, actor: CombatActor) -> float:
        """副目标策略的「越大越优先」分数(SecondaryTargetPolicy 1-7)。"""
        if policy == 1:
            return self.effective_physical_attack(actor)
        if policy == 2:
            return self.effective_magic_attack(actor)
        if policy == 3:
            return -actor.hp
        if policy == 4:
            return -(actor.hp / actor.max_hp if actor.max_hp else 1.0)
        if policy in (5, 6):
            return -self.mitigation_score(actor, magic=policy == 6)
        if policy == 7:
            return -self.round_start_speeds.get(actor.actor_id, self.effective_speed(actor))
        return 0.0

    def mitigation_score(self, actor: CombatActor, magic: bool) -> float:
        """EffectiveMitigationScore:1 - 承受比例,越大越肉(装备抗性未镜像)。"""
        return 1.0 - self.received_ratio(actor.armor, self.effective_defense(actor), actor.resist_pct, actor.level)

    def select_class_targets(self, actor: CombatActor, skill: SkillSpec, primary_id: int) -> list[int]:
        """SelectClassSkillTargets:选中的主目标优先,治疗按气血比例,其余按阵位(插入序)。"""
        if skill.target_team == TEAM_SELF:
            return [actor.actor_id] if actor.alive() else []
        if skill.target_team not in (TEAM_ENEMY, TEAM_ALLY):
            return []
        want_ally = skill.target_team == TEAM_ALLY
        candidates = [a for a in self.actors if a.alive() and (a.team == actor.team) == want_ally]
        order = {a.actor_id: i for i, a in enumerate(self.actors)}
        candidates.sort(key=lambda a: (
            0 if primary_id and a.actor_id == primary_id else 1,
            a.hp / a.max_hp if skill.heals and a.max_hp else 0.0,
            order[a.actor_id],
        ))
        return [a.actor_id for a in candidates[:max(1, skill.max_targets)]]

    # ---- 伤害与治疗公式 ----

    @staticmethod
    def received_ratio(armor: int, defense: int, resist_pct: int, level: int) -> float:
        """combatdamage::ReceivedRatio。"""
        coefficient = 360.0 + 120.0 * min(max(level, 1), K_MAX_LEVEL)
        resistance = min(max(resist_pct / 100.0, 0.0), 1.0)
        return max(K_MIN_RECEIVED_RATIO, coefficient / (armor + defense + coefficient) * (1.0 - resistance))

    def damage_before_crit(self, caster: CombatActor, target: CombatActor, base: float, attack: int,
                           multiplier: float, damage_type: int = PHYSICAL) -> float:
        """DamageBeforeCriticalRoll。"""
        if not base > 0:
            return 0.0
        src_stance = wuxing_stance_of(caster)
        dst_stance = wuxing_stance_of(target)
        pen_bonus = (src_stance.get("physical_penetration_bps", 0) / 10000.0) if damage_type == PHYSICAL else 0.0
        penetration = min(max(self.modifier(caster, Stat.DEFENSE_PENETRATION) + pen_bonus, 0.0), 0.5)
        armor, defense = target.armor, self.effective_defense(target)
        if penetration > 0:
            armor, defense = math.floor(armor * (1 - penetration)), math.floor(defense * (1 - penetration))
        raw = base * (1.0 + caster.strength * 0.1) + attack * max(multiplier, 0.0)
        damage = raw * self.received_ratio(armor, defense, target.resist_pct, target.level)
        if self.is_pvp:
            damage *= K_PVP_DAMAGE_SCALE
        own, other = FORMATIONS[self.formation[caster.team]], self.formation[target.team]
        bonus = own.get("damage_pct", 0) + (K_FORMATION_COUNTER_PCT if other and own.get("counters") == other else 0)
        if caster.actor_type == "pet":
            bonus += own.get("pet_damage_pct", 0)
        if bonus:
            damage *= (100 + bonus) / 100
        reduce_pct = FORMATIONS[other].get("taken_reduce_pct", 0)
        if reduce_pct:
            damage *= max(0.1, (100 - min(reduce_pct, 80)) / 100)
        affinity_bonus_bps = src_stance.get("physical_damage_bps" if damage_type == PHYSICAL else "magic_damage_bps", 0)
        if 1 <= self.round <= 3:
            affinity_bonus_bps += src_stance.get("opening_3round_damage_pct", 0) * 100
        if self.control_locked(target):
            affinity_bonus_bps += src_stance.get("vs_controlled_damage_pct", 0) * 100
        src_elem, dst_elem = self.actor_wuxing_element(caster), self.actor_wuxing_element(target)
        elem_interact = (src_elem and dst_elem and caster.team != target.team
                         and not (caster.actor_type == "monster" and target.actor_type == "monster"))
        if elem_interact and WUXING_COUNTER_MAP.get(src_elem) == dst_elem:
            affinity_bonus_bps += K_WUXING_COUNTER_PCT * 100
        if affinity_bonus_bps > 0:
            damage *= (10000 + affinity_bonus_bps) / 10000
        affinity_reduce_pct = K_WUXING_DRAIN_REDUCE_PCT if (elem_interact and WUXING_GENERATE_MAP.get(src_elem) == dst_elem) else 0
        if damage_type == MAGIC:
            affinity_reduce_pct += dst_stance.get("magic_taken_reduce_pct", 0)
        if target.max_hp > 0 and target.hp * 2 < target.max_hp:
            affinity_reduce_pct += dst_stance.get("low_hp_taken_reduce_pct", 0)
        if affinity_reduce_pct > 0:
            damage *= max(0.1, (100 - min(affinity_reduce_pct, 80)) / 100)
        return damage

    def calc_final_damage(self, caster: CombatActor, target: CombatActor, base: float, attack: int,
                          multiplier: float, damage_type: int = PHYSICAL) -> tuple[float, bool]:
        """CalculateFinalDamage:暴击率为 0 时不掷骰。"""
        damage = self.damage_before_crit(caster, target, base, attack, multiplier, damage_type)
        crit_bonus = FORMATIONS[self.formation[caster.team]].get("crit_pct", 0) + wuxing_stance_of(caster).get("crit_pct", 0)
        chance = min(max((caster.crit_chance + crit_bonus) / 100, 0.0), 1.0)
        if chance > 0 and self.rng.random() < chance:
            return damage * K_CRIT_MULT, True
        return max(damage, 0.0), False

    def configured_value(self, caster: CombatActor, receiver: CombatActor, spec: BuffSpec, ctx: Ctx) -> float:
        """ConfiguredValue:(固定 + 每级 × 等级 + 基数 × 比例) × 辅助重数系数。"""
        basis = 0.0
        if spec.value_basis == 1:
            basis = self.effective_physical_attack(caster)
        elif spec.value_basis == 2:
            basis = caster.mag_atk * max(0.1, 1 + self.modifier(caster, Stat.MAGIC_ATTACK))
        elif spec.value_basis == 3:
            basis = receiver.max_hp
        elif spec.value_basis == 4:
            basis = receiver.max_mp
        elif spec.value_basis == 5:
            basis = ctx.paid_health
        elif spec.value_basis == 6:
            basis = ctx.paid_mana
        elif spec.value_basis == 7:
            basis = ctx.actual_damage
        value = max(0.0, spec.per_level * caster.level + basis * spec.ratio) * rank_factor(ctx.rank, 0.02)
        return value * self.pet_pvp_skill_value_factor(caster, ctx.skill_id)

    def pet_pvp_skill_value_factor(self, caster: CombatActor, skill_id: int) -> float:
        """PetPvpSkillValueFactor:对人战里宝宝施放时乘技能表 pet_pvp_value_pct(0 = 不调整);人物施放与打怪恒为 1(第四轮)。"""
        skill = self.skills.get(skill_id)
        if not self.is_pvp or caster.actor_type != "pet" or skill is None or skill.pet_pvp_value_pct <= 0:
            return 1.0
        return skill.pet_pvp_value_pct / 100.0

    def landed_heal(self, target: CombatActor, raw: float) -> int:
        """LandedHeal:战意渐盛削弱治疗,按缺口封顶后取整。"""
        if not raw > 0 or not math.isfinite(raw) or target.dead:
            return 0
        if self.escalation_stacks() > 0:
            raw *= self.escalation_support_multiplier()
        return int(min(raw, max(0, target.max_hp - target.hp)))

    def apply_heal(self, target: CombatActor, raw: float) -> int:
        healed = self.landed_heal(target, raw)
        target.hp += healed
        return healed

    def resolve_heal(self, source: CombatActor, target: CombatActor, amount: float, ctx: Ctx) -> int:
        """ResolveConfiguredHeal。"""
        if ctx.healing_snapshot:
            bonus = 0.0
        elif ctx.equipment_heal:
            bonus = self.equipment_outgoing_heal(source)
        else:
            bonus = self.modifier(source, Stat.OUTGOING_HEAL)
        received = max(0.0, 1 + self.modifier(target, Stat.INCOMING_HEAL))
        used: list[ArtifactSpec] = []
        if ctx.equipment_heal and ctx.origin == Origin.DIRECT and ctx.primary == target.actor_id and ctx.heal_ordinal == 0:
            for art in self.available_artifacts(source, 4):
                if target.hp * 10000 > target.max_hp * art.health_threshold_bps:
                    continue
                before = self.landed_heal(target, amount * max(0.0, 1 + bonus) * received)
                bonus += art.bonus_bps / 10000
                if self.landed_heal(target, amount * max(0.0, 1 + bonus) * received) > before:
                    used.append(art)
        heal_pct = (FORMATIONS[self.formation[source.team]].get("heal_shield_pct", 0)
                    + wuxing_stance_of(source).get("heal_shield_pct", 0))
        if heal_pct:
            amount *= (100 + heal_pct) / 100
        in_heal_pct = wuxing_stance_of(target).get("incoming_heal_shield_pct", 0)
        if in_heal_pct:
            amount *= (100 + in_heal_pct) / 100
        healed = self.apply_heal(target, amount * max(0.0, 1 + bonus) * received)
        for art in used:
            self.use_artifact(source, art)
        return healed

    def equipment_shield(self, source: CombatActor, target: CombatActor, base: float, ctx: Ctx,
                         used: list[ArtifactSpec]) -> float:
        """EquipmentShield:宝宝吃护盾条目与修正;人物吃修正与固元印(主目标、首个护盾)。"""
        if source.actor_type == "pet":
            return base * max(0.0, 1 + source.pet_entry_mods.get(4, 0.0) + self.modifier(source, Stat.OUTGOING_SHIELD))
        if source.actor_type != "player":
            return base
        bonus = self.modifier(source, Stat.OUTGOING_SHIELD)
        if ctx.origin == Origin.DIRECT and ctx.primary == target.actor_id and ctx.shield_ordinal == 0:
            for art in self.available_artifacts(source, 5):
                if math.floor(base * (1 + bonus + art.bonus_bps / 10000)) > math.floor(base * (1 + bonus)):
                    used.append(art)
                bonus += art.bonus_bps / 10000
        return base * max(0.0, 1 + bonus)

    def hit_vulnerability_bonus(self, target: CombatActor) -> float:
        return sum(st.spec.ratio * st.stacks for st in target.states
                   if st.spec.op == Op.HIT_VULNERABILITY and st.stacks > 0)

    def increment_hit_vulnerability(self, target: CombatActor) -> None:
        """IncrementHitVulnerability:同一行动对同一目标至多叠一层。"""
        for st in target.states:
            if st.spec.op != Op.HIT_VULNERABILITY:
                continue
            if st.last_trigger_round == self.round and st.secondary_value == self.group_id:
                continue
            if st.stacks >= max(1, st.spec.stack_limit):
                continue
            st.stacks += 1
            st.last_trigger_round, st.secondary_value = self.round, self.group_id

    @staticmethod
    def matches_damage(spec: BuffSpec, damage_type: int) -> bool:
        return (spec.damage_filter == 0 or (spec.damage_filter == 1 and damage_type == PHYSICAL)
                or (spec.damage_filter == 2 and damage_type == MAGIC))

    def resolve_damage(self, source: CombatActor, target: CombatActor, damage: float, damage_type: int,
                       ctx: Ctx, reflect: bool = False) -> int:
        """ResolveConfiguredDamage。"""
        if not target.alive() or self.has_state(target, StateKind.FREEZE):
            return 0
        direct = ctx.origin in DIRECT_LIKE_ORIGINS
        if direct:
            dodge = min(max(self.modifier(target, Stat.EVASION), 0.0), 0.75)
            if dodge > 0 and self.rng.random() < dodge:
                if ctx.origin == Origin.DIRECT:
                    self.trigger(target, source, Trigger.AFTER_DODGE, damage_type, ctx)
                return 0
            typed = self.modifier(source, Stat.OUTGOING_PHYSICAL if damage_type == PHYSICAL else Stat.OUTGOING_MAGIC)
            one_shot = self.modifier(source, Stat.NEXT_PHYSICAL_ATTACK if damage_type == PHYSICAL else Stat.NEXT_MAGIC_ATTACK) \
                if ctx.origin == Origin.DIRECT else 0.0
            damage *= max(0.0, 1 + self.modifier(source, Stat.OUTGOING_DAMAGE) + typed
                          + self.modifier(source, Stat.SELF_GROWING_DIRECT_DAMAGE) + one_shot)
            if source.actor_type == "pet" and ctx.origin == Origin.DIRECT:
                damage *= max(0.0, 1 + source.pet_entry_mods.get(1 if damage_type == PHYSICAL else 2, 0.0))
            damage *= max(0.0, 1 + self.modifier(target, Stat.INCOMING_DAMAGE) + self.hit_vulnerability_bonus(target))
            if damage_type == MAGIC:
                damage *= max(0.0, 1 - self.modifier(target, Stat.MAGIC_REDUCTION))
            if ctx.hit_ordinal > 0:
                damage *= max(0.0, 1 - self.modifier(target, Stat.LATER_HIT_REDUCTION))
            spent: list[State] = []
            for st in source.states:
                if st.spec.op != Op.MODIFIER:
                    continue
                if st.spec.stat == Stat.ADAPTIVE_DAMAGE and st.chosen_stat == (1 if damage_type == PHYSICAL else 2):
                    damage *= 1 + st.spec.ratio
                if st.spec.stat == Stat.NEXT_DIRECT_DAMAGE and ctx.origin == Origin.DIRECT:
                    skill = self.skills.get(ctx.skill_id)
                    if skill is None or self.subject_max_targets(source, skill) <= 1:
                        damage *= 1 + st.spec.ratio
                        spent.append(st)
            for st in spent:
                self.remove_state(source, st)
        elif ctx.origin == Origin.PERIODIC:
            damage *= max(0.0, 1 + self.modifier(source, Stat.PERIODIC_DAMAGE_BONUS))
            dot_pct = wuxing_stance_of(source).get("periodic_damage_pct", 0)
            if dot_pct:
                damage *= (100 + dot_pct) / 100
        if target.defending and ctx.origin not in (Origin.REFLECT, Origin.REDIRECT):
            damage *= 0.5
        if self.escalation_stacks() > 0 and ctx.origin not in (Origin.REDIRECT, Origin.RESOURCE_COST):
            damage *= 1 + K_ESCALATION_STEP * self.escalation_stacks()
        remaining = math.ceil(damage) if damage > 0 and math.isfinite(damage) else 0
        if direct and ctx.origin == Origin.DIRECT and damage_type == self.active_polarity():
            remaining = remaining * K_POLARITY_DAMAGE_PCT // 100
        if self.boss is not None:
            remaining = self.boss.encounter_modifiers(
                source, target, remaining, damage_type, direct and ctx.origin == Origin.DIRECT, ctx)
        absorbed = 0
        defenses = sorted(((st.spec.priority, st.instance, st) for st in target.states
                           if self.matches_damage(st.spec, damage_type)), key=lambda item: item[:2]) if direct else []
        original_shields = [st for _, _, st in defenses if st.spec.op == Op.SHIELD and st.spec.hit_limit == 0]
        shield_damage = remaining
        for phase in (0, 1):  # 先分担,再进本人吸收链;法宝破盾基数锁在两段之间
            if phase == 1:
                shield_damage = remaining
            for _, _, st in defenses:
                if remaining == 0 or st not in target.states:
                    continue
                op = st.spec.op
                if (op == Op.SHARE_DAMAGE) != (phase == 0):
                    continue
                if op == Op.SHARE_DAMAGE and ctx.origin != Origin.REDIRECT:
                    remaining = self._share_damage(source, target, st, remaining, damage_type, ctx)
                elif op == Op.MANA_SHIELD:
                    conversion = st.spec.secondary_ratio if st.spec.secondary_ratio > 0 else 1.0
                    cover = min(math.floor(remaining * min(max(st.spec.ratio, 0.0), 1.0)), whole(target.mp / conversion))
                    cost = min(target.mp, math.ceil(round(cover * conversion, 6)))
                    target.mp -= cost
                    remaining -= cover
                    absorbed += cover
                elif op == Op.SHIELD:
                    cover = min(remaining, st.capacity)
                    hits_before = st.hits
                    remaining -= cover
                    absorbed += cover
                    st.capacity -= cover
                    if st.hits > 0:
                        st.hits -= 1
                    if st.capacity == 0 or hits_before == 1:
                        self.remove_state(target, st)
        remaining = self.equipment_reduce_damage(source, target, remaining, ctx)
        pool = self.opening_shield.get(target.actor_id, 0)
        if pool and remaining:
            used = min(pool, remaining)
            self.opening_shield[target.actor_id] = pool - used
            remaining -= used
            absorbed += used
        dealt = min(target.hp, remaining)
        target.hp -= dealt
        if self.boss is not None and ctx.origin == Origin.DIRECT:
            self.boss.record_player_damage(source, target, damage_type, dealt + absorbed)
        self.damage_log.append(DamageRecord(source.actor_id, target.actor_id, ctx.skill_id, ctx.origin, dealt, absorbed, reflect))
        if dealt > 0:
            for st in [s for s in target.states if s.spec.op == Op.CONTROL and s.spec.state_kind == StateKind.SLEEP]:
                self.remove_state(target, st)
        if target.hp == 0:
            self.handle_death(target, source)
        if dealt + absorbed > 0 and ctx.origin in (Origin.DIRECT, Origin.PURSUIT) and target.alive():
            self.increment_hit_vulnerability(target)
        self.equipment_break_shields(source, target, shield_damage, damage_type, ctx, original_shields)
        triggered = copy.copy(ctx)
        triggered.actual_damage = dealt
        if dealt > 0 and ctx.origin in (Origin.DIRECT, Origin.REDIRECT) and target.alive():
            self.trigger(target, source, Trigger.AFTER_TAKE, damage_type, triggered)
        if dealt > 0 and ctx.origin == Origin.PERIODIC and source.alive():
            self.trigger(source, target, Trigger.AFTER_PERIODIC, damage_type, triggered)
        return dealt

    def _share_damage(self, source: CombatActor, target: CombatActor, st: State, remaining: int,
                      damage_type: int, ctx: Ctx) -> int:
        """援护分担(ShareDamage):单体攻击的一部分转给施法者承受,按回合预算封顶。"""
        attack_skill = self.skills.get(ctx.skill_id)
        if attack_skill is not None and self.subject_max_targets(source, attack_skill) > 1:
            return remaining
        protector = self.by_id.get(st.caster_id)
        if protector is None or protector is target or not protector.alive() or self.has_state(protector, StateKind.FREEZE):
            return remaining
        budget = math.floor(protector.max_hp * st.spec.secondary_ratio) if st.spec.secondary_ratio > 0 else 1 << 62
        spent = protector.round_effect_usage.get(st.skill_id, 0)
        share = min(remaining, math.floor(remaining * min(max(st.spec.ratio, 0.0), 0.8)), max(0, budget - spent))
        protector.round_effect_usage[st.skill_id] = spent + share
        redirected = copy.copy(ctx)
        redirected.origin, redirected.critical = Origin.REDIRECT, False
        self.resolve_damage(source, protector, float(share), damage_type, redirected)
        return remaining - share

    def equipment_reduce_damage(self, source: CombatActor, target: CombatActor, damage: int, ctx: Ctx) -> int:
        """EquipmentReduceDamage:护心珠(法宝 6)。"""
        if damage == 0 or source.team == target.team or ctx.origin not in (Origin.DIRECT, Origin.PURSUIT, Origin.MIRROR):
            return damage
        reduction = 0
        for art in self.available_artifacts(target, 6):
            part = min(damage - reduction, floor_bps(damage, art.bonus_bps), floor_bps(target.entry_max_hp, art.cap_bps))
            if part:
                reduction += part
                self.use_artifact(target, art)
        return damage - reduction

    def equipment_break_shields(self, source: CombatActor, target: CombatActor, damage: int, damage_type: int,
                                ctx: Ctx, shields: list[State]) -> None:
        """EquipmentBreakShields:破阵刃 / 照影镜削主目标首段命中前已有的无次数护盾。"""
        if (not target.alive() or ctx.origin != Origin.DIRECT or ctx.primary != target.actor_id
                or ctx.hit_ordinal != 0 or damage == 0):
            return
        accumulated = 0
        for art in self.available_artifacts(source, 1 if damage_type == PHYSICAL else 2):
            before = floor_bps(damage, accumulated)
            accumulated += art.bonus_bps
            left, removed = floor_bps(damage, accumulated) - before, 0
            for st in shields:
                if left == 0:
                    break
                if st not in target.states:
                    continue
                part = min(left, st.capacity)
                if part == 0:
                    continue
                left -= part
                removed += part
                st.capacity -= part
                if st.capacity == 0:
                    self.remove_state(target, st)
            if removed > 0:
                self.use_artifact(source, art)
        sb_bps = wuxing_stance_of(source).get("shield_break_bps", 0)
        if sb_bps > 0:
            before = floor_bps(damage, accumulated)
            accumulated += sb_bps
            left = floor_bps(damage, accumulated) - before
            for st in shields:
                if left == 0:
                    break
                if st not in target.states:
                    continue
                part = min(left, st.capacity)
                if part == 0:
                    continue
                left -= part
                st.capacity -= part
                if st.capacity == 0:
                    self.remove_state(target, st)
            pool = self.opening_shield.get(target.actor_id, 0)
            if left > 0 and pool > 0:
                self.opening_shield[target.actor_id] = pool - min(left, pool)

    # ---- 状态 ----

    def remove_state(self, actor: CombatActor, st: State) -> None:
        """RemoveConfiguredBuff:临时气血到期时把上限和当前气血一起收回。"""
        if st not in actor.states:
            return
        actor.states.remove(st)
        if st.spec.op == Op.TEMPORARY_HEALTH:
            actor.max_hp = actor.max_hp - st.secondary_value if actor.max_hp > st.secondary_value else 1
            actor.hp = min(actor.max_hp, actor.hp)

    def handle_death(self, target: CombatActor, source: CombatActor) -> None:
        """HandleDeath:除常驻(keep_on_death)、监听条目和被动标签外清空状态,非常驻的成长层数归零。"""
        if target.dead or target.hp != 0:
            return
        target.dead, target.defending = True, False
        if not self.has_configured_states(target):
            target.states.clear()
        else:
            for st in list(target.states):
                if not st.spec.keep_on_death and not self.is_listener(st) and "Passive" not in st.spec.tags:
                    self.remove_state(target, st)
            self.reset_volatile_growing_stacks(target)
        if self.boss is not None and target.actor_type == "monster" and target.team == 1:
            self.boss.on_monster_death(target)

    @staticmethod
    def reset_volatile_growing_stacks(actor: CombatActor) -> None:
        for st in actor.states:
            if st.spec.op == Op.GROWING_AURA and not st.spec.keep_on_death:
                st.stacks = 0

    def try_consume_control_immunity(self, target: CombatActor) -> bool:
        """TryConsumeControlImmunity:一层清心挡下一次敌方行动控制。"""
        for st in target.states:
            if st.spec.op == Op.CONTROL_IMMUNITY:
                if st.hits <= 1:
                    self.remove_state(target, st)
                else:
                    st.hits -= 1
                return True
        return False

    def control_diminish_factor(self, target: CombatActor) -> float:
        """ControlDiminishFactor:窗口内已中控次数对应的命中率系数(1 / 0.5 / 0.25 / 0 免疫);窗口过了按 0 次算。"""
        landed, last_round = self.control_diminish.get(target.actor_id, (0, 0))
        if landed == 0 or self.round - last_round >= K_CONTROL_DIMINISH_RESET_ROUNDS:
            return K_CONTROL_DIMINISH_FACTORS[0]
        return K_CONTROL_DIMINISH_FACTORS[min(landed, len(K_CONTROL_DIMINISH_FACTORS) - 1)]

    def record_control_landed(self, target: CombatActor) -> None:
        """RecordControlLanded:敌方行动控制落地记一次,窗口过了先清零;怪物不记。"""
        if target.actor_type == "monster":
            return
        landed, last_round = self.control_diminish.get(target.actor_id, (0, 0))
        if self.round - last_round >= K_CONTROL_DIMINISH_RESET_ROUNDS:
            landed = 0
        self.control_diminish[target.actor_id] = (landed + 1, self.round)

    def control_roll(self, caster: CombatActor, target: CombatActor, spec: BuffSpec, ctx: Ctx) -> bool:
        """EquipmentControlRoll:基础概率 + (命中 - 抗性) / 10000,夹在 5% 与 85%(中毒 95%)之间。"""
        kind = spec.state_kind
        if not 1 <= kind <= 7 or spec.chance <= 0:
            return False
        hit = float(wuxing_stance_of(caster).get("control_hit_bps", 0)) if (kind <= 6 and spec.op == Op.CONTROL) else 0.0
        resist = 0.0
        if kind in (StateKind.CONFUSION, StateKind.SLEEP):
            resist += 10000 * self.modifier(target, Stat.CONTROL_RESIST)
        if kind <= 6:
            resist += 10000 * self.modifier(target, Stat.ALL_CONTROL_RESIST)
        resist += 100 * (FORMATIONS[self.formation[target.team]].get("control_resist_pct", 0)
                         + wuxing_stance_of(target).get("control_resist_pct", 0))
        if ctx.origin == Origin.DIRECT and ctx.primary != 0 and kind <= 6:
            for art in self.available_artifacts(target, 8):
                resist += art.bonus_bps
                self.use_artifact(target, art)
        chance = min(max(spec.chance + (hit - max(0.0, resist)) / 10000, 0.05), 0.95 if kind == StateKind.POISON else 0.85)
        if kind <= 6 and spec.op == Op.CONTROL:
            chance *= self.control_diminish_factor(target)
            if self.is_pvp:
                chance *= K_PVP_ACTION_CONTROL_CHANCE_FACTOR
        return chance > 0 and self.rng.random() < chance

    def new_instance(self) -> int:
        self.next_instance += 1
        return self.next_instance

    def apply_effect(self, caster: CombatActor, target: CombatActor, buff_id: int, ctx: Ctx, depth: int = 0) -> None:
        """ApplyConfiguredEffect。"""
        if depth > K_MAX_SUB_BUFF_DEPTH:
            return
        spec = self.buffs.get(buff_id)
        if spec is None:
            return
        op = spec.op
        if op == Op.NONE:
            raise UnmodelledEffectError(f"Buff {buff_id} has battle_op 0 inside a configured skill")
        receiver = caster if spec.effect_target in (1, 3) else target
        if receiver.fled or (receiver.dead and op != Op.REVIVE_MARK):
            return
        hostile = receiver.team != caster.team
        if hostile and self.has_state(receiver, StateKind.FREEZE):
            return
        value = self.configured_value(caster, receiver, spec, ctx) * ctx.scale
        if op == Op.PERIODIC_DAMAGE and spec.value_basis != 0 and self.is_pvp:
            # 按属性折算的持续伤害与直接伤害同量级,对人战同样乘对人系数与本技能的对人伤害百分比
            value *= K_PVP_DAMAGE_SCALE * self.pvp_skill_damage_factor(ctx.skill_id)
        if op == Op.PERIODIC_DAMAGE and spec.state_kind == StateKind.POISON and caster.actor_type == "pet":
            value *= max(0.0, 1 + caster.pet_entry_mods.get(7, 0.0))
        if op == Op.REVIVE_MARK:
            value *= max(0.0, 1 + self.equipment_outgoing_heal(caster))
        shield_artifacts: list[ArtifactSpec] = []
        if op == Op.SHIELD:
            if spec.hit_limit == 0 or caster.actor_type == "pet":
                value = self.equipment_shield(caster, receiver, value, ctx, shield_artifacts)
            heal_pct = (FORMATIONS[self.formation[caster.team]].get("heal_shield_pct", 0)
                        + wuxing_stance_of(caster).get("heal_shield_pct", 0))
            if heal_pct:
                value *= (100 + heal_pct) / 100
            in_shield_pct = wuxing_stance_of(receiver).get("incoming_heal_shield_pct", 0)
            if in_shield_pct:
                value *= (100 + in_shield_pct) / 100
            if self.escalation_stacks() > 0:
                value *= self.escalation_support_multiplier()
        if op in INSTANT_OPS and spec.trigger == 0:
            self._apply_instant(caster, receiver, spec, value, ctx, hostile)
            return
        strength = whole(abs(spec.ratio) * 1_000_000) if op in (Op.MODIFIER, Op.GROWING_AURA) else whole(value)
        existing: State | None = None
        for st in receiver.states:
            if st.spec.key != spec.key or (spec.refresh_policy == 0 and st.caster_id != caster.actor_id):
                continue
            old = st.capacity if spec.refresh_policy == 2 else st.snapshot
            if spec.refresh_policy != 0 and strength < old:
                return  # 更弱的同类覆盖不了:不掷骰、不消耗清心
            existing = st
            break
        hostile_action_control = hostile and op == Op.CONTROL and 1 <= spec.state_kind <= 6
        if hostile_action_control and self.control_diminish_factor(receiver) <= 0:
            # 递减到免疫:不掷骰、不消耗清心,仍算一次控制尝试
            self.trigger(receiver, caster, Trigger.AFTER_CONTROL_ATTEMPT, 0, ctx)
            return
        if hostile_action_control and self.try_consume_control_immunity(receiver):
            self.trigger(receiver, caster, Trigger.AFTER_CONTROL_ATTEMPT, 0, ctx)
            return
        if hostile and 1 <= spec.state_kind <= 7 and op in (Op.CONTROL, Op.PERIODIC_DAMAGE):
            if not self.control_roll(caster, receiver, spec, ctx):
                if hostile_action_control:
                    self.trigger(receiver, caster, Trigger.AFTER_CONTROL_ATTEMPT, 0, ctx)
                return
        elif hostile and 0 < spec.chance < 1 and self.rng.random() >= spec.chance:
            return
        if hostile_action_control:
            self.record_control_landed(receiver)
            self.trigger(receiver, caster, Trigger.AFTER_CONTROL_ATTEMPT, 0, ctx)
        extensions = 0
        if existing is not None and existing in receiver.states:
            extensions = existing.extensions_used
            self.remove_state(receiver, existing)
        added = self.add_state(receiver, spec, caster, ctx, snapshot=strength, capacity=whole(value),
                               extensions_used=extensions)
        if op == Op.REVIVE_MARK:
            added.heal_snapshot = value
        if op == Op.MODIFIER and spec.stat == Stat.ADAPTIVE_DAMAGE:
            added.chosen_stat = 1 if receiver.phys_atk >= receiver.mag_atk else 2
        if op == Op.PREPARE_CAST:
            added.secondary_value = ctx.primary
        if op == Op.TEMPORARY_HEALTH:
            extra = min(whole(value), receiver.max_hp)
            added.secondary_value = extra
            receiver.max_hp += extra
            receiver.hp += extra
        for art in shield_artifacts:
            self.use_artifact(caster, art)
        if spec.trigger == 0 and op not in (Op.PURSUIT_DAMAGE, Op.PREPARE_CAST):
            for child in spec.sub_buff:
                if added not in receiver.states:
                    break
                self.apply_effect(caster, receiver, child, ctx, depth + 1)

    def add_state(self, receiver: CombatActor, spec: BuffSpec, caster: CombatActor, ctx: Ctx, **values: Any) -> State:
        """新状态排在末尾;未标 tick_on_apply 的,施加当轮不计回合末。"""
        st = State(spec=spec, caster_id=caster.actor_id, skill_id=ctx.skill_id, instance=self.new_instance(),
                   hits=spec.hit_limit, ticks=spec.tick_count, remain_rounds=spec.duration,
                   applied_round=self.round, tick_round=self.round if spec.tick_on_apply else self.round + 1)
        for name, value in values.items():
            setattr(st, name, value)
        receiver.states.append(st)
        return st

    def _apply_instant(self, caster: CombatActor, receiver: CombatActor, spec: BuffSpec, value: float, ctx: Ctx,
                       hostile: bool) -> None:
        op = spec.op
        if op == Op.DAMAGE:
            skill = self.skills.get(ctx.skill_id)
            if skill is None or receiver.dead:
                return
            attack = self.effective_physical_attack(caster) if skill.damage_type == PHYSICAL else self.effective_magic_attack(caster)
            amount, critical = self.calc_final_damage(
                caster, receiver, eval_damage_expr(skill.damage_expr, caster.level), attack, skill.attack_multiplier,
                skill.damage_type)
            amount *= rank_factor(ctx.rank, 0.02) * ctx.scale * self.pvp_skill_damage_factor(skill.id)
            damage_ctx = copy.copy(ctx)
            damage_ctx.critical = critical
            if ctx.focus_bonus and receiver.actor_id == ctx.primary:
                amount *= K_PVP_PRIMARY_FOCUS
                damage_ctx.is_primary_focus = True
            dealt = self.resolve_damage(caster, receiver, amount, skill.damage_type, damage_ctx)
            if spec.secondary_ratio > 0 and dealt > 0 and caster.alive():
                self.apply_heal(caster, dealt * spec.secondary_ratio)
        elif op == Op.HEAL:
            skill = self.skills.get(ctx.skill_id)
            healing = value
            if skill is not None and receiver.max_hp > 0 and receiver.hp / receiver.max_hp < skill.execute_threshold:
                healing *= 1 + skill.execute_bonus
            heal_ctx = copy.copy(ctx)
            heal_ctx.equipment_heal = skill is not None and skill.configured
            self.resolve_heal(caster, receiver, healing, heal_ctx)
        elif op in (Op.RESTORE_MANA, Op.DRAIN_MANA):
            if op == Op.DRAIN_MANA:
                receiver.mp -= min(receiver.mp, whole(value))
            else:
                receiver.mp += min(max(0, receiver.max_mp - receiver.mp), whole(value))
        elif op in (Op.DISPEL_DEBUFF, Op.DISPEL_BUFF):
            wanted_debuff = op == Op.DISPEL_DEBUFF
            removable = [st for st in receiver.states if self.is_debuff(st) == wanted_debuff and not self.is_listener(st)]
            removable.sort(key=lambda st: 0 if st.spec.op == Op.CONTROL else 1)  # 控制先解,其余按挂上的先后
            for st in removable[:spec.effect_count or len(removable)]:
                self.remove_state(receiver, st)
            if wanted_debuff and self.boss is not None:
                self.boss.sunder_until.pop(receiver.actor_id, None)
            if not wanted_debuff and caster.team != receiver.team and self.boss is not None:
                self.boss.dispel_stance(caster, receiver)
        elif op in (Op.CONSUME_PERIODIC, Op.EXTEND_PERIODIC):
            self._consume_or_extend_periodic(caster, receiver, spec, ctx)
        elif op == Op.RETREAT_PET:
            if receiver.actor_type != "pet" or not hostile:
                return
            chance = min(max((spec.chance if spec.chance > 0 else 1.0) - self.modifier(receiver, Stat.RETREAT_RESIST), 0.0), 1.0)
            if chance >= 1 or (chance > 0 and self.rng.random() < chance):
                receiver.fled = True
                receiver.withdraw_until_round = self.round + max(1, spec.duration) + 1
                self.reset_volatile_growing_stacks(receiver)
        elif op == Op.COPY_TARGET_SKILL:
            self._copy_target_skill(caster, receiver, spec, ctx)

    def _consume_or_extend_periodic(self, caster: CombatActor, receiver: CombatActor, spec: BuffSpec, ctx: Ctx) -> None:
        """催毒 / 毒火交攻提前结算持续伤害(每条至多 effect_count 跳),延长类每条只延一次。"""
        matching = [st for st in receiver.states if st.spec.op == Op.PERIODIC_DAMAGE and (
            spec.required_tag in st.spec.tags or (spec.second_required_tag and spec.second_required_tag in st.spec.tags))]
        for st in matching:
            if st not in receiver.states:
                continue
            if spec.op == Op.EXTEND_PERIODIC:
                if st.extensions_used == 0:
                    st.ticks += max(1, spec.effect_count)
                    st.extensions_used = 1
                continue
            count = min(st.ticks, max(1, spec.effect_count))
            st.ticks -= count
            original = self.by_id.get(st.caster_id, caster)
            periodic = copy.copy(ctx)
            periodic.origin, periodic.skill_id, periodic.periodic_state = Origin.PERIODIC, st.skill_id, st.spec.state_kind
            for _ in range(count):
                if receiver.dead:
                    break
                self.resolve_damage(original, receiver, float(st.snapshot), MAGIC, periodic)
            if st in receiver.states and st.ticks == 0:
                self.remove_state(receiver, st)

    def _copy_target_skill(self, caster: CombatActor, receiver: CombatActor, spec: BuffSpec, ctx: Ctx) -> None:
        """玄镜映法:优先照搬目标本回合选定的可复制主动技能,否则从其已学可复制技能里随机一招,以镜像身份按比例施放。"""
        if ctx.origin == Origin.MIRROR or receiver.is_boss:
            return
        candidates = sorted({s for s in receiver.skill_ids if self._copyable(caster, s)})
        planned = self.pending.get(receiver.actor_id)
        if planned is not None and planned[0] == "skill" and self._copyable(caster, planned[1]):
            copied = planned[1]
        elif candidates:
            copied = candidates[0] if len(candidates) == 1 else candidates[self.rng.randrange(len(candidates))]
        else:
            return
        skill = self.skills[copied]
        if skill.target_team in (TEAM_ALLY, TEAM_SELF):
            target_id = caster.actor_id if self.configured_target_allowed(caster, caster, skill) else 0
        else:
            target_id = receiver.actor_id if self.configured_target_allowed(caster, receiver, skill) else 0
        self.execute_configured_skill(caster, skill, target_id, Origin.MIRROR, spec.ratio if spec.ratio > 0 else 1.0, ctx.rank)

    def _copyable(self, caster: CombatActor, skill_id: int) -> bool:
        """IsSkillCopyableFor。"""
        skill = self.skills.get(skill_id)
        if skill is None or not skill.configured or skill.ability_kind != 1 or skill.forbid_copy:
            return False
        if skill.health_cost_mode or skill.max_battle_uses:
            return False
        for effect_id in skill.effect:
            spec = self.buffs.get(effect_id)
            if spec is not None and (spec.op == Op.COPY_TARGET_SKILL or spec.value_basis in (5, 6)):
                return False
        return any(self.configured_target_allowed(caster, c, skill) for c in self.actors)

    def trigger(self, owner: CombatActor, other: CombatActor, trigger: Trigger, damage_type: int, ctx: Ctx) -> None:
        """TriggerConfiguredBuffs。"""
        redirected_take = trigger == Trigger.AFTER_TAKE and ctx.origin == Origin.REDIRECT
        control_attempt = trigger == Trigger.AFTER_CONTROL_ATTEMPT
        if not owner.alive() or (ctx.origin != Origin.DIRECT and trigger != Trigger.AFTER_PERIODIC
                                 and not redirected_take and not control_attempt):
            return
        for st in list(owner.states):
            if st not in owner.states or not owner.alive():
                continue
            spec = st.spec
            if spec.op == Op.NONE:
                continue
            if not (spec.trigger == trigger or (spec.trigger == Trigger.AFTER_DIRECT_ATTACK
                                                and trigger in (Trigger.AFTER_BASIC, Trigger.AFTER_SKILL))):
                continue
            if not self.matches_damage(spec, damage_type):
                continue
            if redirected_take and spec.op != Op.GROWING_AURA:
                continue
            periodic_tag = trigger == Trigger.AFTER_PERIODIC and spec.required_tag
            if periodic_tag and not ((spec.required_tag == "Poison" and ctx.periodic_state == StateKind.POISON)
                                     or (spec.required_tag == "Burn" and ctx.periodic_state == StateKind.BURN)):
                continue
            if trigger == Trigger.AFTER_PERIODIC and not spec.required_tag and ctx.periodic_state not in (
                    StateKind.POISON, StateKind.BURN):
                continue
            if (not periodic_tag and spec.required_tag and not self.has_tag(other, spec.required_tag)
                    and (not spec.second_required_tag or not self.has_tag(other, spec.second_required_tag))):
                continue
            if spec.op == Op.GROWING_AURA and trigger != Trigger.AFTER_SUPPORT_CAST and owner.team == other.team:
                continue
            if spec.per_round_limit > 0 and st.last_trigger_round == self.round and st.trigger_count >= spec.per_round_limit:
                continue
            if 0 < spec.trigger_chance < 1 and self.rng.random() >= spec.trigger_chance:
                continue
            st.trigger_count = st.trigger_count + 1 if st.last_trigger_round == self.round else 1
            st.last_trigger_round = self.round
            fired = copy.copy(ctx)
            fired.skill_id = st.skill_id
            source_skill = self.skills.get(st.skill_id)
            fired.rank = self.configured_rank(owner, source_skill) if source_skill is not None else 1
            hits_before = st.hits
            self._fire(owner, other, st, spec, damage_type, ctx, fired)
            if hits_before > 0 and st in owner.states:
                if hits_before == 1:
                    self.remove_state(owner, st)
                else:
                    st.hits -= 1

    def _fire(self, owner: CombatActor, other: CombatActor, st: State, spec: BuffSpec, damage_type: int,
              ctx: Ctx, fired: Ctx) -> None:
        op = spec.op
        ratio = spec.ratio if spec.ratio > 0 else 1.0
        if op == Op.MIRROR_SKILL:
            if self.has_state(owner, StateKind.FREEZE) or self.has_state(owner, StateKind.SLEEP) or not other.alive():
                return
            if (damage_type == PHYSICAL and self.physical_forbidden(owner)) or (damage_type == MAGIC and self.magic_forbidden(owner)):
                return
            incoming = self.skills.get(ctx.skill_id)
            if incoming is not None and (other.is_boss or incoming.forbid_copy):
                return
            if incoming is not None and incoming.configured:
                self.execute_configured_skill(owner, incoming, other.actor_id, Origin.MIRROR, ratio)
                return
            base = K_BASIC_ATTACK_BASE_DAMAGE if incoming is None else eval_damage_expr(incoming.damage_expr, owner.level)
            attack = self.effective_physical_attack(owner) if damage_type == PHYSICAL else self.effective_magic_attack(owner)
            amount, critical = self.calc_final_damage(
                owner, other, base, attack, 1.0 if incoming is None else incoming.attack_multiplier, damage_type)
            mirror = copy.copy(ctx)
            mirror.origin, mirror.critical = Origin.MIRROR, critical
            pvp_factor = 1.0 if incoming is None else self.pvp_skill_damage_factor(incoming.id)
            self.resolve_damage(owner, other, amount * ratio * pvp_factor, damage_type, mirror)
        elif op == Op.REFLECT_DAMAGE:
            reflected = copy.copy(fired)
            reflected.origin, reflected.critical = Origin.REFLECT, False
            reflect_ratio = spec.secondary_ratio + wuxing_stance_of(owner).get("reflect_bonus_pct", 0) / 100.0
            self.resolve_damage(owner, other, ctx.actual_damage * reflect_ratio, damage_type, reflected, reflect=True)
        elif op == Op.PURSUIT_DAMAGE:
            if not other.alive():
                return
            count = max(1, spec.pet_target_count if owner.actor_type == "pet" else spec.target_count)
            targets = [other]
            candidates = [e for e in self.alive_enemies(owner) if e is not other]
            while len(targets) < count and candidates:
                targets.append(candidates.pop(0 if len(candidates) == 1 else self.rng.randrange(len(candidates))))
            fired.origin = Origin.PURSUIT
            pursuit_type = MAGIC if spec.damage_filter == 2 else PHYSICAL
            for target in targets:
                if not target.alive():
                    continue
                attack = self.effective_physical_attack(owner) if pursuit_type == PHYSICAL else self.effective_magic_attack(owner)
                amount, fired.critical = self.calc_final_damage(
                    owner, target, K_BASIC_ATTACK_BASE_DAMAGE, attack, 1.0, pursuit_type)
                self.resolve_damage(owner, target, amount * ratio, pursuit_type, fired)
        elif op == Op.CONDITIONAL_HEAL:
            self.resolve_heal(owner, owner, self.configured_value(owner, owner, spec, fired), fired)
        elif op in (Op.CONDITIONAL_MANA, Op.DRAIN_MANA):
            recipient = owner if op == Op.CONDITIONAL_MANA else other
            if not recipient.alive():
                return
            amount = whole(self.configured_value(owner, recipient, spec, fired))
            if op == Op.DRAIN_MANA:
                recipient.mp -= min(recipient.mp, amount)
            else:
                recipient.mp += min(max(0, recipient.max_mp - recipient.mp), amount)
        elif op in (Op.APPLY_CHILDREN, Op.EVASION_CHARGE):
            for child in spec.sub_buff:
                self.apply_effect(owner, owner, child, fired, 1)
            for child in spec.target_sub_buff:
                self.apply_effect(owner, other, child, fired, 1)
        elif op == Op.GROWING_AURA:
            st.stacks = min(max(1, spec.stack_limit), st.stacks + 1)

    # ---- 施放 ----

    def initialize_abilities(self, actor: CombatActor) -> None:
        """InitializeConfiguredAbilitiesForActor:被动、追击、开场技能挂上开场效果。"""
        for skill_id in sorted(actor.skill_ranks):
            skill = self.skills.get(skill_id)
            if skill is None or not self.subject_allowed(actor, skill):
                continue
            ctx = Ctx(skill_id=skill_id, rank=self.configured_rank(actor, skill))
            if skill.ability_kind == 4:
                primary = actor.owner_id if actor.actor_type == "pet" else actor.actor_id
                targets = self.select_configured_targets(actor, skill, primary)
            else:
                targets = [actor.actor_id]
            for target_id in targets:
                for effect_id in skill.init_effect:
                    self.apply_effect(actor, self.by_id[target_id], effect_id, ctx)

    def inspect_direct_strike(self, begin: int, source_id: int, skill_id: int) -> tuple[bool, bool]:
        """InspectDirectStrike:(掉了血, 落到身上 —— 含被护盾整段接住)。"""
        dealt = landed = False
        for record in self.damage_log[begin:]:
            if record.source_id == source_id and record.skill_id == skill_id and record.origin == Origin.DIRECT:
                dealt = dealt or record.dealt > 0
                landed = landed or record.dealt > 0 or record.absorbed > 0
        return dealt, landed

    def consume_one_shot_marks(self, actor: CombatActor, damage_type: int) -> None:
        """ConsumeOneShotAttackModifiers。"""
        stat = Stat.NEXT_PHYSICAL_ATTACK if damage_type == PHYSICAL else Stat.NEXT_MAGIC_ATTACK
        for st in [s for s in actor.states if s.spec.op == Op.MODIFIER and s.spec.stat == stat]:
            self.remove_state(actor, st)

    def finish_active_cast(self, actor: CombatActor, damage_type: int, begin: int, support_cast: bool, ctx: Ctx) -> None:
        """FinishActiveSkillCast:新技能、蓄力释放、职业技能共用的收尾。"""
        dealt, landed = self.inspect_direct_strike(begin, actor.actor_id, ctx.skill_id)
        if landed and actor.alive():
            self.consume_one_shot_marks(actor, damage_type)
        if dealt and actor.alive():
            primary = self.by_id.get(ctx.primary)
            if primary is not None:
                self.trigger(actor, primary, Trigger.AFTER_SKILL, damage_type, ctx)
        if support_cast and actor.alive():
            self.trigger(actor, actor, Trigger.AFTER_SUPPORT_CAST, 0, ctx)

    def execute_configured_skill(self, actor: CombatActor, skill: SkillSpec, target_id: int,
                                 origin: Origin = Origin.DIRECT, scale: float = 1.0, rank_override: int = 0) -> None:
        """ExecuteConfiguredSkill。"""
        normal = origin == Origin.DIRECT
        if normal:
            # 主目标出手前已倒下时按本技能的规则补位;付气血的技能不补位(引擎同口径)
            recheck_target = target_id if skill.health_cost_mode else 0
            if not self.action_allowed(actor, ("skill", skill.id, recheck_target)):
                return
        targets = [target_id] if origin == Origin.CONFUSION else self.select_configured_targets(actor, skill, target_id)
        if not targets:
            return
        ctx = Ctx(skill_id=skill.id, rank=rank_override or self.configured_rank(actor, skill), origin=origin,
                  scale=scale, primary=targets[0])
        if origin == Origin.MIRROR:
            ctx.rank = max(1, ctx.rank)
        cap = self.subject_max_targets(actor, skill)
        ctx.focus_bonus = (self.is_pvp and normal and actor.actor_type == "player" and cap > 1
                           and target_id != 0 and targets[0] == target_id and len(targets) < cap)
        ctx.multi_target = cap > 1
        if normal or origin == Origin.CONFUSION:
            ctx.paid_mana = self.mana_cost(actor, skill)
            actor.mp = max(0, actor.mp - ctx.paid_mana)
            if skill.cooldown > 0:
                actor.cooldowns[skill.id] = skill.cooldown
                if self.is_pvp and self.carries_action_control(skill):  # 对人战行动控制共用冷却(第四轮)
                    for other_id in actor.skill_ids:
                        other = self.skills.get(other_id)
                        if other_id != skill.id and other is not None and self.carries_action_control(other):
                            actor.cooldowns[other_id] = max(actor.cooldowns.get(other_id, 0), skill.cooldown)
            actor.use_counts[skill.id] = actor.use_counts.get(skill.id, 0) + 1
            if skill.health_cost_mode > 0:
                after = 1 if skill.health_cost_mode == 1 else 0
                ctx.paid_health = actor.hp - after
                actor.hp = after
                self.damage_log.append(DamageRecord(actor.actor_id, actor.actor_id, skill.id, Origin.RESOURCE_COST,
                                                    ctx.paid_health, 0, False))
                if after == 0:
                    self.handle_death(actor, actor)
        begin = len(self.damage_log)
        support_cast = False
        for index, tid in enumerate(targets):
            target = self.by_id.get(tid)
            if target is None or target.fled:
                continue
            effects: list[BuffSpec] = []
            for effect_id in skill.effect:
                spec = self.buffs.get(effect_id)
                if spec is None or (index > 0 and spec.effect_target == 1):
                    continue
                if spec.op == Op.CONSUME_PERIODIC and not (self.has_tag(target, spec.required_tag)
                                                           and self.has_tag(target, spec.second_required_tag)):
                    continue
                effects.append(spec)
            target_ctx = copy.copy(ctx)
            for spec in effects:
                self.apply_effect(actor, target, spec.id, target_ctx)
                if spec.op == Op.DAMAGE:
                    target_ctx.hit_ordinal += 1
                elif spec.op == Op.HEAL:
                    target_ctx.heal_ordinal += 1
                    support_cast = True
                elif spec.op == Op.SHIELD:
                    target_ctx.shield_ordinal += 1
                    support_cast = True
                elif spec.op == Op.REVIVE_MARK:
                    support_cast = True
        if normal:
            self.finish_active_cast(actor, skill.damage_type, begin, support_cast, ctx)

    def execute_prepared_cast(self, actor: CombatActor) -> bool:
        """ExecutePreparedCastIfReady:上回合蓄的力本回合放出;被冻结、昏睡、混乱、封印打断则蓄力作废,照常行动。"""
        st = next((s for s in actor.states if s.spec.op == Op.PREPARE_CAST and s.applied_round < self.round), None)
        if st is None:
            return False
        skill = self.skills.get(st.skill_id)
        blocked = skill is None or any(self.has_state(actor, k) for k in (
            StateKind.FREEZE, StateKind.SLEEP, StateKind.CONFUSION, StateKind.SEAL_ACTIVE))
        if not blocked and skill.action_tags & TAG_PHYSICAL:
            blocked = self.has_state(actor, StateKind.SEAL_PHYSICAL) or self.physical_forbidden(actor)
        if not blocked and skill.action_tags & TAG_MAGIC:
            blocked = self.has_state(actor, StateKind.SEAL_MAGIC) or self.magic_forbidden(actor)
        self.remove_state(actor, st)
        if blocked:
            return False
        targets = self.select_configured_targets(actor, skill, st.secondary_value)
        if not targets:
            return True
        cap = self.subject_max_targets(actor, skill)
        ctx = Ctx(skill_id=skill.id, rank=max(1, self.configured_rank(actor, skill)), primary=targets[0],
                  prepared_cast=True, multi_target=cap > 1)
        ctx.focus_bonus = (self.is_pvp and actor.actor_type == "player" and cap > 1 and st.secondary_value != 0
                           and targets[0] == st.secondary_value and len(targets) < cap)
        begin = len(self.damage_log)
        for tid in targets:
            target = self.by_id.get(tid)
            if target is None or target.fled:
                continue
            target_ctx = copy.copy(ctx)
            for child in st.spec.sub_buff:
                self.apply_effect(actor, target, child, target_ctx, 1)
                if self.buffs.get(child) is not None and self.buffs[child].op == Op.DAMAGE:
                    target_ctx.hit_ordinal += 1
        self.finish_active_cast(actor, skill.damage_type, begin, False, ctx)
        return True

    def execute_class_skill(self, actor: CombatActor, skill: SkillSpec, target_id: int) -> None:
        """ExecuteClassSkill:放不出来时敌方技能降级普攻,友方/自身技能整手作废。"""
        if not self.action_allowed(actor, ("skill", skill.id, target_id)):
            if (skill.target_team == TEAM_ENEMY and not self.has_state(actor, StateKind.SEAL_PHYSICAL)
                    and not self.physical_forbidden(actor)):
                self.execute_attack(actor, target_id)
            return
        targets = self.select_class_targets(actor, skill, target_id)
        if not targets:
            return
        rank = actor.skill_ranks.get(skill.id, 0)
        if skill.cooldown > 0:
            actor.cooldowns[skill.id] = skill.cooldown + 1  # 本回合末先扣一回合
        actor.mp = max(0, actor.mp - self.mana_cost(actor, skill))
        base = eval_damage_expr(skill.damage_expr, actor.level) if skill.target_team == TEAM_ENEMY else 0.0
        begin = len(self.damage_log)
        primary = target_id or targets[0]
        for tid in targets:
            target = self.by_id[tid]
            if target.alive():
                self.apply_class_skill_to_target(actor, skill, rank, base, target, primary)
        self.finish_active_cast(actor, skill.damage_type, begin, skill.heals,
                                Ctx(skill_id=skill.id, rank=rank, primary=targets[0]))

    def apply_class_skill_to_target(self, actor: CombatActor, skill: SkillSpec, rank: int, base: float,
                                    target: CombatActor, primary: int) -> None:
        """ApplyClassSkillToTarget:伤害 → 治疗 → 回蓝 → 驱散 → 增减益。"""
        if skill.target_team == TEAM_ENEMY and base > 0:
            attack = self.effective_physical_attack(actor) if skill.damage_type == PHYSICAL else self.effective_magic_attack(actor)
            amount, critical = self.calc_final_damage(
                actor, target, base, attack, skill.attack_multiplier, skill.damage_type)
            ctx = Ctx(skill_id=skill.id, rank=rank, critical=critical, primary=primary,
                      multi_target=self.subject_max_targets(actor, skill) > 1)
            self.resolve_damage(actor, target, amount * rank_factor(rank, 0.02) * self.pvp_skill_damage_factor(skill.id),
                                skill.damage_type, ctx)
        if target.dead:
            return
        if skill.heals:
            amount = (self.effective_magic_attack(actor) * skill.heal_multiplier + actor.level * skill.heal_per_level) \
                * rank_factor(rank, 0.02) * (1 + self.outgoing_heal_bonus(actor))
            if skill.execute_threshold > 0 and target.max_hp and target.hp / target.max_hp < skill.execute_threshold:
                amount *= 1 + skill.execute_bonus
            self.resolve_heal(actor, target, amount, Ctx(skill_id=skill.id, rank=rank))
        if skill.restore_mana_percent > 0:
            target.mp += min(max(0, target.max_mp - target.mp),
                             math.ceil(round(target.max_mp * skill.restore_mana_percent * rank_factor(rank, 0.02), 6)))
        if skill.dispel_count > 0:
            if actor.team != target.team:
                if self.boss is not None:
                    self.boss.dispel_stance(actor, target)
            elif self.boss is not None:
                self.boss.sunder_until.pop(target.actor_id, None)
            removable = [st for st in target.states if not self.is_listener(st) and self.is_debuff(st)]
            for st in removable[:skill.dispel_count]:  # DispelDebuffs:按挂上的先后,不分控制
                self.remove_state(target, st)
        stat_percent = skill.buff_percent * rank_factor(rank, 0.02)
        for effect_id in skill.effect:
            self.add_class_buff(target, effect_id, actor, stat_percent)

    def add_class_buff(self, target: CombatActor, buff_id: int, caster: CombatActor, stat_percent: float) -> None:
        """AddBuffToActor(职业技能增减益):同表同施法者刷新时长、幅度取更强;持续按秒换算成回合。"""
        spec = self.buffs.get(buff_id)
        if spec is None or target.dead:
            return
        rounds = max(1, math.ceil(spec.duration_seconds / K_ROUND_SECONDS)) if spec.duration_seconds > 0 else 0
        for st in target.states:
            if st.spec.id == buff_id and st.caster_id == caster.actor_id:
                if st.remain_rounds > 0 and rounds > 0:
                    st.remain_rounds = rounds
                if abs(stat_percent) > abs(st.stat_percent):
                    st.stat_percent = stat_percent
                st.applied_round = self.round
                return
        target.states.append(State(spec=spec, caster_id=caster.actor_id, skill_id=0, instance=self.new_instance(),
                                   remain_rounds=rounds, applied_round=self.round, stat_percent=stat_percent))

    def execute_attack(self, actor: CombatActor, target_id: int) -> None:
        """ExecuteAttack:目标失效时随机打一个活着的敌人(那时不算主目标,法宝 1/2 不生效)。"""
        target = self.by_id.get(target_id)
        primary_ok = target_id == 0 or (target is not None and target.alive() and target.team != actor.team)
        if target is None or not target.alive() or target.team == actor.team:
            enemies = self.alive_enemies(actor)
            if not enemies:
                return
            target = enemies[0] if len(enemies) == 1 else enemies[self.rng.randrange(len(enemies))]
        begin = len(self.damage_log)
        if not self.resolve_basic_hit(actor, target, target_id if primary_ok else 0):
            if actor.alive() and self.inspect_direct_strike(begin, actor.actor_id, 0)[1]:
                self.consume_one_shot_marks(actor, PHYSICAL)
            return
        if actor.alive():
            self.consume_one_shot_marks(actor, PHYSICAL)

    def resolve_basic_hit(self, attacker: CombatActor, target: CombatActor, primary: int) -> bool:
        """ResolveBasicAttackHit:普攻首段。"""
        amount, critical = self.calc_final_damage(
            attacker, target, K_BASIC_ATTACK_BASE_DAMAGE, self.effective_physical_attack(attacker), 1.0)
        ctx = Ctx(critical=critical, primary=primary)
        dealt = self.resolve_damage(attacker, target, amount, PHYSICAL, ctx)
        ctx.actual_damage = dealt
        if (dealt > 0 and target.alive() and self.boss is not None and self.boss.trial
                and attacker.monster_table_id == MONSTER_SUPPORT_BREAKER and attacker.team == 1):
            self.boss.sunder_until[target.actor_id] = self.round + 2  # 破军卫破甲:防御 -20% 两回合
        if dealt > 0 and attacker.alive():
            self.trigger(attacker, target, Trigger.AFTER_BASIC, PHYSICAL, ctx)
        return dealt > 0

    def execute_control(self, actor: CombatActor, action: Action) -> bool:
        """ExecuteConfiguredControl:冻结、昏睡失去回合;混乱改打一名随机队友;被封物的普攻作废。"""
        if self.has_state(actor, StateKind.FREEZE) or self.has_state(actor, StateKind.SLEEP):
            return True
        if self.has_state(actor, StateKind.CONFUSION):
            allies = [a for a in self.actors if a.team == actor.team and a is not actor and a.alive()]
            if not allies:
                actor.defending = True
                return True
            target = allies[0] if len(allies) == 1 else allies[self.rng.randrange(len(allies))]
            for skill_id in actor.skill_ids:
                skill = self.skills.get(skill_id)
                if (skill is None or not skill.configured or not skill.action_tags & (TAG_PHYSICAL | TAG_MAGIC)
                        or self.mana_cost(actor, skill) > actor.mp):
                    continue
                if self.skill_blocked(actor, skill) or not self.skill_target_valid(actor, skill, 0):
                    continue
                self.execute_configured_skill(actor, skill, target.actor_id, Origin.CONFUSION)
                return True
            if self.has_state(actor, StateKind.SEAL_PHYSICAL) or self.physical_forbidden(actor):
                actor.defending = True
                return True
            amount, critical = self.calc_final_damage(
                actor, target, K_BASIC_ATTACK_BASE_DAMAGE, self.effective_physical_attack(actor), 1.0)
            self.resolve_damage(actor, target, amount, PHYSICAL, Ctx(origin=Origin.CONFUSION, critical=critical))
            return True
        return action[0] == "attack" and (self.has_state(actor, StateKind.SEAL_PHYSICAL) or self.physical_forbidden(actor))

    def execute_action(self, actor: CombatActor, action: Action) -> None:
        """ExecuteAction。"""
        self.group_id += 1
        if self.execute_prepared_cast(actor) or self.execute_control(actor, action):
            return
        kind, skill_id, target_id = action
        if kind == "attack":
            if not self.physical_forbidden(actor):
                self.execute_attack(actor, target_id)
        elif kind == "skill":
            skill = self.skills.get(skill_id)
            if skill is None:
                return
            if skill.configured:
                self.execute_configured_skill(actor, skill, target_id)
            elif skill.class_id:
                self.execute_class_skill(actor, skill, target_id)
            else:
                raise UnmodelledEffectError(f"Skill {skill_id} is neither configured nor a class skill")
        elif kind == "defend":
            actor.defending = True
            gained = 0
            for art in self.available_artifacts(actor, 7):  # 归元葫:防御回入战最大法力 5%
                gain = min(max(0, actor.max_mp - actor.mp) - gained, floor_bps(actor.entry_max_mp, art.bonus_bps))
                if gain > 0:
                    gained += gain
                    self.use_artifact(actor, art)
            actor.mp += gained
        elif kind == "recall" and self.action_allowed(actor, action):
            pet = self.by_id[target_id]
            pet.fled, pet.withdraw_until_round = False, 0

    # ---- 回合 ----

    def begin_round(self) -> None:
        """BeginConfiguredRound + 回合初法力回复。"""
        for actor in self.actors:
            actor.round_effect_usage.clear()
            for st in actor.states:
                spec = st.spec
                if (spec.op != Op.GROWING_AURA or spec.trigger != Trigger.ROUND_START
                        or self.round < max(1, spec.start_round)):
                    continue
                caster = self.by_id.get(st.caster_id)
                if spec.require_living_caster and (caster is None or not caster.alive()):
                    continue
                st.stacks = min(max(1, spec.stack_limit), st.stacks + 1)
        for actor in self.actors:
            regen_pct = (FORMATIONS[self.formation[actor.team]].get("mana_regen_pct", 0)
                         + wuxing_stance_of(actor).get("round_mana_regen_pct", 0))
            if actor.alive() and regen_pct and actor.max_mp > 0 and actor.mp < actor.max_mp:
                actor.mp = min(actor.max_mp, actor.mp + max(1, actor.max_mp * regen_pct // 100))

    def tick_round_end(self) -> None:
        """TickBuffsAtRoundEnd(职业增减益)+ TickConfiguredBuffs(全场先伤害、后复苏、再到期)。"""
        for actor in self.actors:
            if actor.dead:
                continue
            for st in [s for s in actor.states if s.spec.op == Op.NONE]:
                if st.remain_rounds == 0 or st.applied_round == self.round:
                    continue
                if st.remain_rounds == 1:
                    self.remove_state(actor, st)
                else:
                    st.remain_rounds -= 1
        for phase in (0, 1, 2):
            for actor in self.actors:
                if actor.fled or not self.has_configured_states(actor):
                    continue
                self.group_id += 1
                for st in list(actor.states):
                    if st not in actor.states or st.spec.op == Op.NONE or st.tick_round > self.round:
                        continue
                    op = st.spec.op
                    caster = self.by_id.get(st.caster_id, actor)
                    if phase == 0 and op == Op.PERIODIC_DAMAGE and not actor.dead and st.ticks > 0:
                        ctx = Ctx(skill_id=st.skill_id, origin=Origin.PERIODIC, periodic_state=st.spec.state_kind)
                        self.resolve_damage(caster, actor, float(st.snapshot),
                                            PHYSICAL if st.spec.damage_filter == 1 else MAGIC, ctx)
                        if st in actor.states:
                            st.ticks -= 1
                    elif phase == 1 and op == Op.REVIVE_MARK and st.ticks > 0:
                        if actor.dead:
                            ratio = st.spec.secondary_ratio if st.spec.secondary_ratio > 0 else 0.2
                            actor.dead = False
                            actor.hp = max(1, min(actor.max_hp, math.floor(actor.max_hp * ratio)))
                            self.remove_state(actor, st)
                        else:
                            ctx = Ctx(skill_id=st.skill_id, healing_snapshot=st.heal_snapshot is not None)
                            self.resolve_heal(caster, actor, st.heal_snapshot if st.heal_snapshot is not None
                                              else float(st.snapshot), ctx)
                            if st in actor.states:
                                st.ticks -= 1
                    elif phase == 2:
                        if op in (Op.PERIODIC_DAMAGE, Op.REVIVE_MARK):
                            if st.ticks == 0:
                                self.remove_state(actor, st)
                        elif st.spec.duration > 0:
                            if st.remain_rounds <= 1:
                                self.remove_state(actor, st)
                            else:
                                st.remain_rounds -= 1

    def outcome(self) -> str | None:
        """UpdateOutcome:双方同灭判平;打满回合人战判平,打怪算玩家方输。"""
        if self.protected_guard_id:
            # 护卫救援:护卫阵亡即判负(同一行动击杀首领也算负)、玩家全倒判负、首领方全灭才胜、回合打满判负
            guard = self.by_id.get(self.protected_guard_id)
            if guard is None or not guard.alive():
                return "B"
            if not any(a.alive() for a in self.actors if a.team == 0 and a.actor_type == "player"):
                return "B"
            if not any(a.alive() for a in self.actors if a.team == 1):
                return "A"
            return "B" if self.round >= self.max_rounds else None
        a_wiped = not any(a.alive() for a in self.actors if a.team == 0)
        b_wiped = not any(a.alive() for a in self.actors if a.team == 1)
        if a_wiped and b_wiped:
            return "DRAW"
        if a_wiped:
            return "B"
        if b_wiped:
            return "A"
        if self.round >= self.max_rounds:
            return "DRAW" if self.is_pvp else "B"
        return None

    def play_round(self) -> None:
        """ResolveCurrentRound 的结算部分。"""
        self.pending = {}
        for actor in self.actors:
            if not actor.alive() or self.action_locked(actor) or actor.actor_id == self.protected_guard_id:
                continue
            action = self.policy(self, actor)
            if action is not None and self.action_allowed(actor, action):
                self.pending[actor.actor_id] = action
        self.begin_round()
        for actor in self.actors:  # FillDefaultActions:没提交的默认普攻随机目标,禁物的防御
            if actor.alive() and actor.actor_id not in self.pending:
                defend = actor.actor_id == self.protected_guard_id or self.physical_forbidden(actor)
                self.pending[actor.actor_id] = ("defend", 0, 0) if defend else ("attack", 0, 0)
        ordered = [a for a in self.actors if a.alive()]
        self.round_start_speeds = {a.actor_id: self.effective_speed(a) for a in ordered}
        keys = {a.actor_id: (self.action_initiative(a), self.round_start_speeds[a.actor_id], self.rng.random())
                for a in ordered}
        ordered.sort(key=lambda a: keys[a.actor_id], reverse=True)
        for actor in ordered:
            if self.boss is not None and self.boss.acts_in_slow_phase(actor.actor_id):
                continue
            if actor.alive() and actor.actor_id in self.pending:
                self.execute_action(actor, self.pending[actor.actor_id])
        if self.boss is not None:
            self.boss.execute_slow_phase()
        self.tick_round_end()
        for actor in self.actors:  # DecayCooldowns:倒下的也照扣
            for skill_id in list(actor.cooldowns):
                actor.cooldowns[skill_id] -= 1
                if actor.cooldowns[skill_id] <= 0:
                    del actor.cooldowns[skill_id]
            actor.defending = False

    def run(self) -> dict[str, Any]:
        while True:
            self.play_round()
            result = self.outcome()
            if result is None and self.boss is not None and self.boss.trial:
                self.boss.round_end()
                result = self.outcome()
            if result is not None:
                break
            self.round += 1
            if self.boss is not None:
                self.boss.advance_round()
        team_a = [a for a in self.actors if a.team == 0]
        team_b = [a for a in self.actors if a.team == 1]
        return {
            "winner": result,
            "rounds": self.round,
            "a_hp_pct": round(sum(max(0, a.hp) for a in team_a if not a.dead) / max(1, sum(a.max_hp for a in team_a)), 4),
            "b_hp_pct": round(sum(max(0, a.hp) for a in team_b if not a.dead) / max(1, sum(a.max_hp for a in team_b)), 4),
        }


# ---------------------------------------------------------------------------
# 首领试炼与瑞兽(慢速预告机制)
# ---------------------------------------------------------------------------

@dataclass
class Telegraph:
    source_id: int
    target_ids: list[int]
    execute_round: int
    intent: str  # cleave / magic_strike / wind_gust / venom / heal / stance_physical / stance_magic / barrier / bind / festival


class BossEncounter:
    """首领试炼 V2 与瑞兽迎春:预告、慢速结算、破绽、蓄势、护卫机制、二阶段(周常词缀未镜像)。"""

    def __init__(self, battle: Battle, meta: dict[str, Any]) -> None:
        self.battle = battle
        self.kind = int(meta.get("boss_trial_kind", 0) or 0)
        self.difficulty = int(meta.get("difficulty", 1) or 1)
        self.festival: dict[str, int] | None = meta.get("festival")
        self.trial = self.kind in BOSS_TRIAL_KINDS
        self.rescue = self.kind == BOSS_RESCUE_KIND
        self.telegraphs: list[Telegraph] = []
        self.phase = 1
        self.momentum = 0
        self.stance = 0  # 1 物防阵 / 2 法防阵
        self.stance_remain = 0
        self.last_stance = 0
        self.barrier = 0
        self.exposed: dict[int, tuple[int, int]] = {}  # actor → (百分比, 截止回合)
        self.sunder_until: dict[int, int] = {}
        self.disheartened_until = 0
        self.next_phase_two_round = 0
        self.stance_counter_attackers: set[int] = set()
        self.player_damage: dict[int, list[int]] = {}  # 回合 → [物理, 法术] 玩家方直伤
        self.human_count = sum(1 for a in battle.actors if a.team == 0 and a.actor_type == "player")

    @property
    def hard(self) -> bool:
        return self.difficulty >= 2

    def _boss(self) -> CombatActor | None:
        return next((a for a in self.battle.actors if a.actor_type == "monster" and a.team == 1 and a.is_boss and a.alive()), None)

    def _expose(self, actor_id: int, pct: int) -> None:
        """ApplyBossExposed:高值覆盖低值,不叠乘;截止到下回合末。"""
        old_pct, old_until = self.exposed.get(actor_id, (0, 0))
        until = max(old_until, self.battle.round + 1)
        self.exposed[actor_id] = (max(pct, old_pct) if old_until >= self.battle.round else pct, until)

    def _exposed_pct(self, actor_id: int) -> int:
        pct, until = self.exposed.get(actor_id, (0, 0))
        return pct if until >= self.battle.round else 0

    def _pick_enemy(self, caster: CombatActor) -> int:
        enemies = self.battle.alive_enemies(caster)
        if not enemies:
            return 0
        if self.rescue:  # pickEnemyTarget:护卫救援先点受保护护卫
            guard = self.battle.by_id.get(self.battle.protected_guard_id)
            if guard is not None and guard.alive():
                return guard.actor_id
        return enemies[0].actor_id if len(enemies) == 1 else enemies[self.battle.rng.randrange(len(enemies))].actor_id

    def _pick_cleave(self, caster: CombatActor, dual: bool) -> list[int]:
        first = self._pick_enemy(caster)
        if not first:
            return []
        chosen = [first]
        enemies = self.battle.alive_enemies(caster)
        if not dual or len(enemies) < 2:
            return chosen

        def owner_of(actor: CombatActor) -> int:
            return actor.owner_id if actor.actor_type == "pet" else actor.actor_id

        first_owner = owner_of(self.battle.by_id[first])
        others = [e for e in enemies if e.actor_id != first]
        pool = [e for e in others if owner_of(e) != first_owner] or others
        chosen.append(pool[0].actor_id if len(pool) == 1 else pool[self.battle.rng.randrange(len(pool))].actor_id)
        return chosen

    def refresh_telegraphs(self) -> None:
        """RefreshEncounterTelegraphs:开局与每回合开始时排下一次慢速动作。"""
        battle = self.battle
        r = battle.round
        self.telegraphs = [t for t in self.telegraphs if t.execute_round >= r]
        boss = self._boss()
        guards = [a for a in battle.actors if a.actor_type == "monster" and a.team == 1 and not a.is_boss and a.alive()
                  and a.monster_table_id not in (MONSTER_SUPPORT_BREAKER, MONSTER_SUPPORT_DRUMMER)]

        def scheduled(source_id: int, execute_round: int) -> bool:
            return any(t.source_id == source_id and t.execute_round == execute_round for t in self.telegraphs)

        if self.festival is not None:
            execute = r + self.festival["lead"]
            if (boss is not None and execute <= battle.max_rounds and execute >= self.festival["first"]
                    and (execute - self.festival["first"]) % self.festival["cycle"] == 0
                    and not scheduled(boss.actor_id, execute)):
                target = self._pick_enemy(boss)
                if target:
                    self.telegraphs.append(Telegraph(boss.actor_id, [target], execute, "festival"))
            return
        if not (self.trial or self.rescue) or boss is None:
            return
        due = (self.next_phase_two_round != 0 and r == self.next_phase_two_round) if self.phase >= 2 else r % 3 == 1
        if due and r + 1 <= battle.max_rounds and not scheduled(boss.actor_id, r + 1):
            if self.kind == 3:
                target = self._pick_enemy(boss)
                self.telegraphs.append(Telegraph(boss.actor_id, [target] if target else [], r + 1, "magic_strike"))
            elif self.kind == 4:
                self.telegraphs.append(Telegraph(boss.actor_id, [], r + 1, "venom"))
            elif self.kind == 12:
                self.telegraphs.append(Telegraph(boss.actor_id, self._pick_cleave(boss, self.human_count >= 3), r + 1, "wind_gust"))
            else:
                dual = self.trial and self.human_count >= 3  # 双劈只给首领试炼,护卫救援单点
                self.telegraphs.append(Telegraph(boss.actor_id, self._pick_cleave(boss, dual), r + 1, "cleave"))
            if self.phase >= 2:
                self.next_phase_two_round = r + 2
        rejuv = stance = other = None
        for guard in guards:
            if self.kind == 8:
                if guard.monster_table_id == MONSTER_GUARD_REJUV and rejuv is None:
                    rejuv = guard
                elif guard.monster_table_id == MONSTER_GUARD_STANCE and stance is None:
                    stance = guard
                elif rejuv is None:
                    rejuv = guard
                elif stance is None:
                    stance = guard
            elif self.kind == 1:
                rejuv = rejuv or guard
            elif self.kind == 2:
                stance = stance or guard
            else:
                other = other or guard
        if rejuv is not None and self.kind in BOSS_REJUV_KINDS:
            trigger_mod = 1 if (self.kind == 1 and self.hard) else 2
            if r % 3 == trigger_mod and r + 1 <= battle.max_rounds and not scheduled(rejuv.actor_id, r + 1):
                self.telegraphs.append(Telegraph(rejuv.actor_id, [boss.actor_id], r + 1, "heal"))
        if stance is not None and self.kind in BOSS_STANCE_KINDS and r % 3 == 1 and not scheduled(stance.actor_id, r):
            physical = self._choose_stance() == 1
            self.telegraphs.append(Telegraph(stance.actor_id, [boss.actor_id], r,
                                             "stance_physical" if physical else "stance_magic"))
        if other is not None and self.kind == 3 and r % 3 == 1 and not scheduled(other.actor_id, r):
            self.telegraphs.append(Telegraph(other.actor_id, [boss.actor_id], r, "barrier"))
        elif other is not None and self.kind == 4 and r % 3 == 1 and r + 1 <= battle.max_rounds and not scheduled(other.actor_id, r + 1):
            target = self._pick_enemy(other)
            self.telegraphs.append(Telegraph(other.actor_id, [target] if target else [], r + 1, "bind"))

    def _choose_stance(self) -> int:
        """ChooseDynamicStanceType:困难按前两回合玩家物法直伤的高侧开阵,平票反切。"""
        r = self.battle.round
        if r <= 1:
            return 1
        if not self.hard:
            return 1 if ((r - 1) // 3) % 2 == 0 else 2
        physical = sum(self.player_damage.get(x, [0, 0])[0] for x in range(max(1, r - 2), r))
        magic = sum(self.player_damage.get(x, [0, 0])[1] for x in range(max(1, r - 2), r))
        if physical != magic:
            return 1 if physical > magic else 2
        return 2 if self.last_stance == 1 else 1

    def acts_in_slow_phase(self, actor_id: int) -> bool:
        """IsEncounterSlowPhaseActor:本回合要兑现预告的单位不参加普通出手。"""
        return any(t.execute_round == self.battle.round and t.source_id == actor_id for t in self.telegraphs)

    def _parry_protected(self, target: CombatActor, damage_type: int) -> bool:
        """ActorHasBossCleaveParryProtection。"""
        return any(st.spec.op in (Op.SHIELD, Op.MANA_SHIELD, Op.SHARE_DAMAGE, Op.REFLECT_DAMAGE)
                   and Battle.matches_damage(st.spec, damage_type) for st in target.states)

    def _strike(self, source: CombatActor, target: CombatActor, damage_type: int, scale: float) -> bool:
        """dealBossStrike;返回这一下是否被化解(防御、护盾类保护、真实吸收或反伤)。"""
        battle = self.battle
        parried = target.defending or self._parry_protected(target, damage_type)
        attack = battle.effective_physical_attack(source)
        if damage_type == MAGIC:
            attack = max(battle.effective_magic_attack(source), attack)
        amount, critical = battle.calc_final_damage(
            source, target, K_BASIC_ATTACK_BASE_DAMAGE * scale, attack, scale, damage_type)
        begin = len(battle.damage_log)
        battle.resolve_damage(source, target, amount, damage_type, Ctx(critical=critical, primary=target.actor_id))
        for record in battle.damage_log[begin:]:
            if (record.target_id == target.actor_id and record.absorbed > 0) or (record.reflect and record.source_id == target.actor_id):
                parried = True
        return parried

    def _scaled(self, scale: float) -> float:
        if self.momentum:
            scale *= 1 + self.momentum * BOSS_MOMENTUM_STEP_PCT / 100
        if self.phase >= 2:
            scale *= 1.10
        return scale

    def execute_slow_phase(self) -> None:
        """ExecuteBossTrialSlowAndGuardianActions:常规行动之后、回合末结算之前。"""
        battle = self.battle
        for entry in [t for t in self.telegraphs if t.execute_round == battle.round]:
            source = battle.by_id.get(entry.source_id)
            if source is None or not source.alive():
                continue
            boss = self._boss()
            if battle.control_locked(source):
                if not self.trial:
                    continue
                if entry.intent in ("cleave", "magic_strike", "venom", "wind_gust"):
                    self._expose(source.actor_id, BOSS_EXPOSED_FULL_PCT)
                elif entry.intent == "heal" and boss is not None:
                    self._backlash(boss)
                elif entry.intent.startswith("stance"):
                    self._expose(source.actor_id, BOSS_EXPOSED_FULL_PCT)
                    if boss is not None:
                        self._expose(boss.actor_id, BOSS_EXPOSED_FULL_PCT)
                elif entry.intent in ("barrier", "bind") and boss is not None:
                    self._expose(boss.actor_id, BOSS_EXPOSED_PARTIAL_PCT)
                continue
            battle.group_id += 1
            if entry.intent == "festival":
                target = battle.by_id.get(entry.target_ids[0])
                if target is not None and target.alive():
                    self._strike(source, target, PHYSICAL, self.festival["heavy_pct"] / 100)
            elif entry.intent in ("cleave", "magic_strike", "wind_gust"):
                wind = entry.intent == "wind_gust"
                magic = entry.intent == "magic_strike" or wind
                scale = 1.75 if wind else ((2.0 if self.hard else 1.7) if magic else (2.1 if self.hard else 1.8))
                scale = self._scaled(scale)
                valid = invalid = parried = 0
                for target_id in entry.target_ids:
                    target = battle.by_id.get(target_id)
                    if target is None or not target.alive():
                        invalid += 1
                        continue
                    valid += 1
                    parried += self._strike(source, target, MAGIC if magic else PHYSICAL, scale)
                self.momentum = 0
                if not self.trial:  # 护卫救援:化解不给破绽
                    pass
                elif valid and parried == len(entry.target_ids) and invalid == 0:
                    self._expose(source.actor_id, BOSS_EXPOSED_FULL_PCT)
                elif valid and len(entry.target_ids) >= 2 and parried >= 1:
                    self._expose(source.actor_id, BOSS_EXPOSED_PARTIAL_PCT)
            elif entry.intent == "venom":
                scale = self._scaled(1.05 if self.hard else 0.85)
                valid = parried = 0
                for target in battle.alive_enemies(source):
                    valid += 1
                    parried += self._strike(source, target, MAGIC, scale)
                self.momentum = 0
                if valid and parried == valid:
                    self._expose(source.actor_id, BOSS_EXPOSED_FULL_PCT)
                elif valid >= 2 and parried * 2 >= valid:
                    self._expose(source.actor_id, BOSS_EXPOSED_PARTIAL_PCT)
            elif entry.intent == "heal" and boss is not None:
                incoming = battle.modifier(boss, Stat.INCOMING_HEAL)
                received = max(0.0, 1 + incoming)
                healed = battle.apply_heal(boss, max(1, boss.max_hp * (10 if self.hard else 8) // 100) * received) if received > 0 else 0
                if incoming < 0:
                    self.disheartened_until = battle.round + 1  # 断脉压制:首领气馁一回合,物攻 -15%
                elif self.hard and healed > 0:
                    removable = next((st for st in boss.states if battle.is_debuff(st) and not battle.is_listener(st)), None)
                    if removable is not None:
                        battle.remove_state(boss, removable)
            elif entry.intent.startswith("stance") and boss is not None:
                self.stance = 1 if entry.intent == "stance_physical" else 2
                self.stance_remain = 3
                self.last_stance = self.stance
                if self.kind == 2 and self.hard and self.momentum < BOSS_MOMENTUM_MAX:
                    self.momentum += 1
            elif entry.intent == "barrier" and boss is not None:
                self.barrier += max(1, boss.max_hp * (18 if self.hard else 12) // 100)
            elif entry.intent == "bind":
                target = battle.by_id.get(entry.target_ids[0]) if entry.target_ids else None
                if target is not None and target.alive():
                    target.mp -= min(target.mp, max(1, target.max_mp * 15 // 100))

    def _backlash(self, boss: CombatActor) -> None:
        """TriggerRejuvBacklash:断疗反噬扣首领 6% 最大气血并给完整破绽。"""
        if not boss.alive():
            return
        boss.hp -= min(boss.hp, max(1, boss.max_hp * BOSS_HEAL_BACKLASH_PCT // 100))
        self._expose(boss.actor_id, BOSS_EXPOSED_FULL_PCT)
        if boss.hp == 0:
            self.battle.handle_death(boss, boss)

    def encounter_modifiers(self, source: CombatActor, target: CombatActor, damage: int, damage_type: int,
                            direct_primary: bool, ctx: Ctx) -> int:
        """ApplyEncounterDamageModifiers 的首领部分(物法易势在 resolve_damage 里算;爬塔、周常词缀不在仿真范围)。"""
        battle = self.battle
        if not self.trial or damage == 0:
            return damage
        r = battle.round
        if direct_primary and self.kind == 13 and source.team == 0 and target.team == 1:
            yang = ((r - 1) // 2) % 2 == 0
            damage = damage * (115 if yang == (damage_type == PHYSICAL) else 88) // 100
        if self.kind == 14 and source.team == 0 and target.team == 1 and target.is_boss:
            damage = damage * (120 if ((r - 1) // 2) % 2 == 1 else 75) // 100
        is_primary = ctx.primary == 0 or target.actor_id == ctx.primary
        if direct_primary and source.team == 0 and target.team == 1 and ctx.multi_target and not is_primary:
            damage = damage * BOSS_SPLASH_KEEP_PCT // 100
        polarity = 1 if damage_type == PHYSICAL else 2
        if (direct_primary and self.kind in BOSS_STANCE_KINDS and target.team == 1 and self.stance
                and self.stance_remain > 0 and self.stance == polarity):
            damage = damage * (65 if self.kind == 8 else (60 if self.hard else 65)) // 100
            if source.team == 0 and source.actor_id not in self.stance_counter_attackers:
                self.stance_counter_attackers.add(source.actor_id)
                self.momentum = min(BOSS_MOMENTUM_MAX, self.momentum + 1)
        if source.team != target.team and target.team == 1:
            vulnerability = self._exposed_pct(target.actor_id) + (BOSS_PHASE_TWO_VULN_PCT if target.is_boss and self.phase >= 2 else 0)
            if vulnerability:
                damage = damage * (100 + vulnerability) // 100
        if self.kind == 3 and target.is_boss and self.barrier > 0 and damage > 0:
            pre_barrier = damage
            absorbed = min(damage, self.barrier)
            self.barrier -= absorbed
            damage -= absorbed
            if direct_primary and is_primary and ctx.hit_ordinal == 0 and self.barrier > 0:
                sb_bps = wuxing_stance_of(source).get("shield_break_bps", 0)
                if sb_bps > 0:
                    self.barrier -= min(self.barrier, floor_bps(pre_barrier, sb_bps))
            if self.barrier == 0:
                self._expose(target.actor_id, BOSS_EXPOSED_FULL_PCT)
        return damage

    def record_player_damage(self, source: CombatActor, target: CombatActor, damage_type: int, amount: int) -> None:
        """RecordTrialDirectDamage:困难护势按前两回合玩家方物法直伤(含被吸收的)选阵。"""
        if amount and source.team == 0 and target.team == 1:
            self.player_damage.setdefault(self.battle.round, [0, 0])[0 if damage_type == PHYSICAL else 1] += amount

    def dispel_stance(self, source: CombatActor, target: CombatActor) -> None:
        """TryDispelBossStance:驱散解开联防阵(首领与护势护卫破绽)并清空蓄势。"""
        if not self.trial or source.team == target.team or target.team != 1:
            return
        if self.kind in BOSS_STANCE_KINDS and self.stance:
            self.stance = self.stance_remain = 0
            for actor in self.battle.actors:
                if actor.actor_type != "monster" or actor.team != 1 or not actor.alive():
                    continue
                support = actor.monster_table_id in (MONSTER_SUPPORT_BREAKER, MONSTER_SUPPORT_DRUMMER)
                if actor.is_boss or actor.monster_table_id == MONSTER_GUARD_STANCE or (self.kind == 2 and not support):
                    self._expose(actor.actor_id, BOSS_EXPOSED_FULL_PCT)
        self.momentum = 0

    def on_monster_death(self, dead: CombatActor) -> None:
        """HandleBossTrialMonsterDeath。"""
        if dead.is_boss or not self.trial:
            return
        battle = self.battle
        boss = self._boss()
        support = dead.monster_table_id in (MONSTER_SUPPORT_BREAKER, MONSTER_SUPPORT_DRUMMER)
        if self.kind in BOSS_STANCE_KINDS and self.stance and (
                dead.monster_table_id == MONSTER_GUARD_STANCE or (self.kind == 2 and not support)):
            self.stance = self.stance_remain = 0
        pending_heal = [t for t in self.telegraphs if t.source_id == dead.actor_id and t.intent == "heal"
                        and t.execute_round >= battle.round]
        if pending_heal:
            self.telegraphs = [t for t in self.telegraphs if t not in pending_heal]
            if boss is not None:
                self._backlash(boss)
        if dead.monster_table_id == MONSTER_SUPPORT_BREAKER and boss is not None:
            self.momentum = max(0, self.momentum - 1)
        elif dead.monster_table_id == MONSTER_SUPPORT_DRUMMER and boss is not None:
            self.momentum = 0
            boss.hp -= min(boss.hp, max(1, boss.max_hp * BOSS_DRUMMER_SHOCK_PCT // 100))
            if boss.hp == 0:
                battle.handle_death(boss, dead)

    def round_end(self) -> None:
        """ProcessBossTrialRoundEnd:鼓噪卫蓄势、联防阵计时、二阶段切换。"""
        battle = self.battle
        boss = self._boss()
        if boss is None:
            return
        special_guard_alive = any(
            a.actor_type == "monster" and a.team == 1 and not a.is_boss and a.alive()
            and a.monster_table_id not in (MONSTER_SUPPORT_BREAKER, MONSTER_SUPPORT_DRUMMER) for a in battle.actors)
        for actor in battle.actors:
            if (actor.monster_table_id == MONSTER_SUPPORT_DRUMMER and actor.team == 1 and actor.alive()
                    and not battle.control_locked(actor) and self.momentum < BOSS_MOMENTUM_MAX):
                self.momentum += 1
        if self.stance_remain > 0:
            self.stance_remain -= 1
            if self.stance_remain == 0:
                self.stance = 0
        if self.phase < 2 and (not special_guard_alive or boss.hp * 2 <= boss.max_hp):
            self.phase = 2
            next_cleave = any(t.source_id == boss.actor_id and t.execute_round == battle.round + 1 for t in self.telegraphs)
            self.next_phase_two_round = battle.round + (2 if next_cleave else 1)

    def advance_round(self) -> None:
        self.stance_counter_attackers.clear()
        self.refresh_telegraphs()
