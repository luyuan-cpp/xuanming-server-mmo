"""Deterministic Monte Carlo turn-based combat simulator mirroring C++ TurnBattleEngine."""

from __future__ import annotations

from collections import defaultdict
from dataclasses import dataclass, field
import math
import random
import re
from typing import Any

from .xlsx_loader import TableBundle

# Exact C++ constants from combat_damage_rules.h, turn_battle_constants.h, class_skill_rules.h, wuxing_expansion_rules.h
K_MAX_LEVEL = 85
K_BASIC_ATTACK_BASE_DAMAGE = 10.0
K_MINIMUM_DAMAGE_RATIO = 0.40
K_CRIT_MULT = 2.0
K_PVP_DAMAGE_SCALE = 0.3
K_PVP_PRIMARY_FOCUS_MULT = 1.20
K_PVP_ESCALATION_TAIL_ROUNDS = 7
K_PVP_ESCALATION_STEP = 0.10
K_PVP_ESCALATION_MIN_SUPPORT = 0.20
K_DEFAULT_PVP_MAX_ROUNDS = 20
K_DEFAULT_PVE_MAX_ROUNDS = 30
K_BOSS_MOMENTUM_STEP_PCT = 10
K_BOSS_EXPOSED_FULL_PCT = 50
K_BOSS_EXPOSED_PARTIAL_PCT = 20
K_APTITUDE_BASE = 10000

# Five-Element Formations from wuxing_expansion_rules.h kFormations
FORMATIONS = {
    0: {"name": "无阵", "elem": 0, "counters": 0},
    1: {"name": "天覆阵(金)", "elem": 1, "counters": 2, "dmg_pct": 5, "spd_pct": 2},
    2: {"name": "地载阵(土)", "elem": 5, "counters": 3, "taken_reduce_pct": 6, "open_shield_pct": 4},
    3: {"name": "风扬阵(木)", "elem": 2, "counters": 4, "spd_pct": 6, "heal_shield_pct": 4},
    4: {"name": "云垂阵(水)", "elem": 3, "counters": 5, "ctrl_resist_pct": 8, "mana_regen_pct": 3},
    5: {"name": "虎翼阵(火)", "elem": 4, "counters": 1, "crit_pct": 4, "pet_dmg_pct": 8},
}


def eval_damage_expr(expr: Any, level: int) -> float:
    if expr is None:
        return 0.0
    if isinstance(expr, (int, float)):
        return float(expr)
    s = str(expr).strip()
    if not s:
        return 0.0
    # Strictly evaluate safe arithmetic involving level (mirror table formulas like "4*level", "10", "5.5*level")
    if not re.fullmatch(r"[0-9+\-*/().\slevel]+", s):
        return 0.0
    try:
        return float(eval(s, {"__builtins__": {}}, {"level": float(level)}))
    except Exception:
        return 0.0


def class_skill_rank_limit(player_level: int, unlock_level: int, max_rank: int) -> int:
    if max_rank <= 0:
        return 0
    if player_level < unlock_level:
        return 0
    return min(max_rank, 1 + (player_level - unlock_level) // 2)


def allocate_weighted_points(total_points: int, dim_weights: list[tuple[int, int]]) -> dict[int, int]:
    """Mirror RankedPreset / AttributeAutoPlan remainder-largest allocation."""
    sum_w = sum(w for _, w in dim_weights)
    result = {d: 0 for d, _ in dim_weights}
    if sum_w <= 0 or total_points <= 0:
        return result
    rems: list[tuple[int, int, int]] = []
    assigned = 0
    for dim_id, w in dim_weights:
        num = total_points * w
        base = num // sum_w
        rem = num % sum_w
        result[dim_id] = base
        assigned += base
        rems.append((-rem, dim_id, 1))
    leftover = max(0, total_points - assigned)
    rems.sort()
    for i in range(min(leftover, len(rems))):
        result[rems[i][1]] += 1
    return result


def v1_enhance_bonus_bps(bundle: TableBundle, enhance_level: int, profile: int = 1) -> int:
    if enhance_level <= 0:
        return 0
    for row in bundle.rows("EquipEnhance"):
        if int(row.get("profile_id", 0) or 0) == profile:
            lvl = int(row.get("level", 0) or row.get("id", 0) or 0)
            if lvl == enhance_level:
                return min(2500, int(row.get("bonus_permyriad", 0) or 0))
    return 0


def pick_best_equip_tier(level: int) -> int:
    tiers = [1, 10, 20, 30, 40, 50, 60, 70, 80]
    best = 1
    for t in tiers:
        if level >= t:
            best = t
    return best


@dataclass
class CombatActor:
    actor_id: int
    name: str
    team: int  # 0 = party A, 1 = party B / monsters
    actor_type: str  # "player", "pet", "monster"
    level: int
    class_id: int = 0
    archetype: str = "balanced"
    max_hp: int = 100
    hp: int = 100
    max_mp: int = 100
    mp: int = 100
    phys_atk: int = 50
    mag_atk: int = 50
    defense: int = 50
    armor: int = 120
    strength: int = 20
    speed: int = 240
    crit_chance: int = 10  # integer %
    mag_crit_chance: int = 10
    resist_pct: int = 5
    phys_resist_bps: int = 0
    mag_resist_bps: int = 0
    combo_rate: int = 0
    counter_rate: int = 0
    reflect_rate: int = 0
    skill_level_bonus: int = 0
    skill_ids: list[int] = field(default_factory=list)
    skill_ranks: dict[int, int] = field(default_factory=dict)
    pet_entry_mods: dict[int, float] = field(default_factory=dict)  # channel -> value
    formation_id: int = 0
    is_boss: bool = False
    monster_table_id: int = 0
    owner_id: int = 0
    artifacts: list[int] = field(default_factory=list)
    spam_skill_id: int = 0

    # Runtime in-battle state
    defending: bool = False
    cooldowns: dict[int, int] = field(default_factory=dict)
    shields: list[dict[str, Any]] = field(default_factory=list)
    buffs: list[dict[str, Any]] = field(default_factory=list)
    dots: list[dict[str, Any]] = field(default_factory=list)
    controls: dict[int, int] = field(default_factory=dict)  # state_kind -> rem_rounds
    mods: dict[int, float] = field(default_factory=lambda: defaultdict(float))
    class_buffs: dict[int, float] = field(default_factory=dict)  # mod key -> strongest/weakest
    growing_stacks: dict[int, int] = field(default_factory=dict)
    revive_mark: dict[str, Any] | None = None
    vuln_stacks: int = 0
    vuln_rounds: int = 0
    ctrl_immunity_charges: int = 0
    ctrl_immunity_rounds: int = 0
    prepared_cast: dict[str, Any] | None = None
    retreated: bool = False
    artifact_used_battle: dict[int, int] = field(default_factory=lambda: defaultdict(int))
    artifact_used_round: dict[int, int] = field(default_factory=lambda: defaultdict(int))
    first_damage_taken_this_round: bool = False
    boss_exposed_pct: int = 0
    boss_exposed_until_round: int = 0
    boss_stance_type: int = 0  # 0=none, 1=phys, 2=mag
    boss_stance_until: int = 0

    def alive(self) -> bool:
        return self.hp > 0 and not self.retreated

    def is_hard_controlled(self) -> bool:
        return (5 in self.controls) or (6 in self.controls)

    def can_cast_skill(self, dmg_type: int, is_active: bool = True) -> bool:
        if 5 in self.controls or 6 in self.controls or 4 in self.controls:
            return False
        if is_active and 1 in self.controls:
            return False
        if dmg_type == 1 and (3 in self.controls or self.mods.get(23, 0.0) > 0):
            return False
        if dmg_type == 0 and (2 in self.controls or self.mods.get(24, 0.0) > 0):
            return False
        return True


def build_player_actor(
    bundle: TableBundle,
    actor_id: int,
    team: int,
    class_id: int,
    level: int,
    enhance_level: int = 0,
    with_equip: bool = True,
    with_gems: bool = True,
    with_v1_affixes: bool = True,
    skills: list[int] | None = None,
    weight_override: dict[int, int] | None = None,
    formation_id: int = 0,
    artifacts: list[int] | None = None,
    archetype: str = "balanced",
    spam_skill_id: int = 0,
) -> CombatActor:
    """Exact mirror of C++ PlayerAttributeSystem::Recalculate + EquipV1 + Passives."""
    cls_row = bundle.get("Class", class_id) or bundle.get("Class", 1)
    assert cls_row is not None
    dims = {int(r["id"]): r for r in bundle.rows("AttributeDimension") if int(r.get("pool_id", 0) or 0) == 1}
    alloc_ratios: dict[int, dict[str, float]] = {}
    for r in bundle.rows("AttributeAllocRatio"):
        c = int(r.get("class_id", 0) or 0)
        d = int(r["dimension_id"])
        if c == class_id or (c == 0 and d not in alloc_ratios):
            alloc_ratios[d] = r
    # Override with class-specific row if present
    for r in bundle.rows("AttributeAllocRatio"):
        if int(r.get("class_id", 0) or 0) == class_id:
            alloc_ratios[int(r["dimension_id"])] = r

    # Auto plan weights
    if weight_override is not None:
        dw = sorted(weight_override.items())
    else:
        plan_row = None
        for r in bundle.rows("AttributeAutoPlan"):
            if int(r.get("pool_id", 0) or 0) == 1 and int(r.get("class_id", 0) or 0) == class_id:
                plan_row = r
                break
        if plan_row is None:
            for r in bundle.rows("AttributeAutoPlan"):
                if int(r.get("pool_id", 0) or 0) == 1 and int(r.get("class_id", 0) or 0) == 0:
                    plan_row = r
                    break
        dw = list(zip(plan_row["dimension"], plan_row["weight"])) if plan_row else [(103, 4), (101, 1)]

    total_pts = 5 * level
    allocated = allocate_weighted_points(total_pts, [(int(d), int(w)) for d, w in dw])
    full_points = 5 * K_MAX_LEVEL  # 425

    # StandardBaseAtLevelCap
    stats_keys = ["max_health", "max_mana", "physical_attack", "magic_attack", "speed", "defense"]
    init_map = {
        "max_health": float(cls_row.get("init_health", 500) or 500),
        "max_mana": float(cls_row.get("init_mana", 800) or 800),
        "speed": float(cls_row.get("init_speed", 240) or 240),
    }
    std_cap: dict[str, float] = {k: init_map.get(k, 0.0) for k in stats_keys}
    acc: dict[str, float] = {k: init_map.get(k, 0.0) for k in stats_keys}

    for dim_id, dim_row in dims.items():
        bpl = float(dim_row.get("base_per_level", 1) or 1)
        nat = bpl * level
        alloc_pt = float(allocated.get(dim_id, 0))
        ratio_row = alloc_ratios.get(dim_id, {})
        for sk in stats_keys:
            coeff = float(dim_row.get(sk, 0.0) or 0.0)
            std_cap[sk] += coeff * bpl * K_MAX_LEVEL
            acc[sk] += coeff * nat

    for dim_id, alloc_pt in allocated.items():
        if alloc_pt <= 0:
            continue
        ratio_row = alloc_ratios.get(dim_id, {})
        for sk in stats_keys:
            r_val = float(ratio_row.get(sk, 0.0) or 0.0)
            if r_val != 0.0:
                acc[sk] += std_cap[sk] * r_val * (alloc_pt / float(full_points))

    # Equipment V1 base + enhance + gems
    equip_v1_bps: dict[str, int] = defaultdict(int)
    equip_crit_bps = 0
    equip_resist_bps = 0
    if with_equip:
        tier_lvl = pick_best_equip_tier(level)
        enh_bps = v1_enhance_bonus_bps(bundle, enhance_level, profile=1)
        scale_enh = (10000 + enh_bps) / 10000.0
        # Look up V1 items (31xx) matching tier_lvl
        for item in bundle.rows("Item"):
            if int(item.get("equip_profile", 0) or 0) == 1 and int(item.get("equip_level", 0) or 0) == tier_lvl:
                for ba in item.get("base_attr", []) or []:
                    aid = int(ba.get("base_attr_id", 0) or 0)
                    val = float(ba.get("base_attr_value", 0) or 0)
                    if aid == 1:  # Damage -> both attacks, enhanced
                        scaled = math.floor(val * scale_enh)
                        acc["physical_attack"] += scaled
                        acc["magic_attack"] += scaled
                    elif aid == 8:  # Defense -> enhanced
                        acc["defense"] += math.floor(val * scale_enh)
                    elif aid == 11:  # Speed -> NEVER enhanced
                        acc["speed"] += val
                    elif aid == 9:
                        acc["max_health"] += math.floor(val * scale_enh)
        if with_gems and level >= 15:
            gem_tier = 1 if level < 40 else (2 if level < 65 else 3)
            # Standard 6 sockets: weapon(atk+any atk), hat(hp), armor(def+hp), shoe(spd)
            atk_val = {1: 30, 2: 60, 3: 100}[gem_tier]
            def_val = {1: 12, 2: 24, 3: 40}[gem_tier]
            hp_val = {1: 60, 2: 120, 3: 200}[gem_tier]
            spd_val = {1: 12, 2: 24, 3: 40}[gem_tier]
            acc["physical_attack"] += atk_val * 2
            acc["magic_attack"] += atk_val * 2
            acc["defense"] += def_val
            acc["max_health"] += hp_val * 2
            acc["speed"] += spd_val
        if with_v1_affixes and level >= 10:
            # 4 base V1 affixes + up to 4 accessory affixes matching class role, max capped at 3200/800/1600
            if class_id in (1, 4):
                equip_v1_bps["physical_attack"] = 2400
                equip_crit_bps = 400
                equip_resist_bps = 600
            elif class_id == 2:
                equip_v1_bps["magic_attack"] = 2400
                equip_crit_bps = 400
                equip_resist_bps = 600
            else:
                equip_v1_bps["max_health"] = 800
                equip_resist_bps = 600

    # Determine skills (class active + class passives + any extra configured skills)
    class_active = [class_id * 100 + 1001 + i for i in range(5)]  # e.g. 1101..1105
    class_passive = [class_id * 100 + 1006 + i for i in range(3)]  # e.g. 1106..1108
    extra_skills = list(skills) if skills is not None else []
    all_skills = list(dict.fromkeys([s for s in (class_active + class_passive + extra_skills)]))

    skill_ranks: dict[int, int] = {}
    unlocked_actives: list[int] = []
    passive_bps: dict[str, float] = defaultdict(float)
    passive_crit_pts = 0
    skills_by_id = bundle.by_id("Skill")

    for sid in all_skills:
        srow = skills_by_id.get(sid)
        if not srow:
            continue
        ulvl = int(srow.get("unlock_level", 1) or 1)
        mrank = int(srow.get("max_rank", 10) or 10)
        rk = class_skill_rank_limit(level, ulvl, mrank)
        if rk <= 0:
            continue
        skill_ranks[sid] = rk
        cat = str(srow.get("category", "") or "")
        if cat == "主动":
            # Keep active skills either from configured override or class skills
            if skills is None or sid in extra_skills:
                unlocked_actives.append(sid)
        elif cat == "被动":
            pstat = str(srow.get("passive_stat", "") or "")
            ppct = float(srow.get("passive_percent", 0.0) or 0.0)
            factor = 1.0 + 0.05 * (rk - 1) if sid < 10000 else 1.0
            val = ppct * factor
            if pstat == "crit":
                passive_crit_pts += int(math.floor(val * 100.0 + 1e-9))
            elif pstat == "maxHp":
                passive_bps["max_health"] += val
            elif pstat == "maxMp":
                passive_bps["max_mana"] += val
            elif pstat == "physicalAttack":
                passive_bps["physical_attack"] += val
            elif pstat == "magicAttack":
                passive_bps["magic_attack"] += val
            elif pstat == "defense":
                passive_bps["defense"] += val
            elif pstat == "speed":
                passive_bps["speed"] += val
            if sid >= 10000:
                unlocked_actives.append(sid)  # Keep passives in skill list so battle init_effect activates
        elif sid >= 10000:
            unlocked_actives.append(sid)

    if skills is None:
        combat_skills = unlocked_actives
    else:
        combat_skills = list(dict.fromkeys([s for s in skills if s in skill_ranks] + [s for s in class_passive if s in skill_ranks]))

    # Final stat calculation matching player_attribute.cpp
    final_stats = {}
    for sk in stats_keys:
        mult = 1.0 + passive_bps.get(sk, 0.0) + equip_v1_bps.get(sk, 0) / 10000.0
        final_stats[sk] = max(1 if sk == "max_health" else 0, int(math.floor(acc[sk] * mult)))

    base_crit = int(cls_row.get("init_critchance", 10) or 10) + passive_crit_pts + equip_crit_bps // 100
    base_res = int(cls_row.get("init_resistance", 5) or 5) + equip_resist_bps // 100
    # C++ player_attribute.cpp & ranked_preset_rules.h keep base_attributes.strength = class.init_strength (20)
    base_strength = int(cls_row.get("init_strength", 20) or 20)

    class_names = {1: "破军(金)", 2: "玄霄(火/法)", 3: "丹心(木/奶)", 4: "逐风(风/速)"}
    return CombatActor(
        actor_id=actor_id,
        name=f"{class_names.get(class_id, f'C{class_id}')}@Lv{level}+{enhance_level}",
        team=team,
        actor_type="player",
        level=level,
        class_id=class_id,
        archetype=archetype,
        max_hp=final_stats["max_health"],
        hp=final_stats["max_health"],
        max_mp=final_stats["max_mana"],
        mp=final_stats["max_mana"],
        phys_atk=final_stats["physical_attack"],
        mag_atk=final_stats["magic_attack"],
        defense=final_stats["defense"],
        armor=int(cls_row.get("init_armor", 120) or 120),
        strength=base_strength,
        speed=final_stats["speed"],
        crit_chance=base_crit,
        mag_crit_chance=base_crit,
        resist_pct=base_res,
        skill_ids=combat_skills,
        skill_ranks=skill_ranks,
        formation_id=formation_id,
        artifacts=list(artifacts or ([1, 6] if class_id in (1, 4) else ([2, 8] if class_id == 2 else [4, 5]))),
        spam_skill_id=spam_skill_id,
    )


def build_pet_actor(
    bundle: TableBundle,
    actor_id: int,
    team: int,
    owner_id: int,
    pet_id: int,
    owner_level: int,
    weights: tuple[int, int, int, int] = (2, 0, 3, 1),  # con(401), spi(402), str(403), agi(404)
    skill_ids: list[int] | None = None,
    entry_ids: list[int] | None = None,
    entry_points: list[int] | None = None,
    pet_tier: int = 1,
    archetype: str = "pet_dps",
) -> CombatActor:
    """Exact mirror of petrules::ComputeDerived + PetTier + PetEntry."""
    prow = bundle.get("Pet", pet_id) or bundle.rows("Pet")[0]
    eff_lvl = min(max(1, owner_level), int(prow.get("level_cap", 120) or 120))
    dims = {int(r["id"]): r for r in bundle.rows("AttributeDimension") if int(r.get("pool_id", 0) or 0) == 4}
    dim_ids = [401, 402, 403, 404]
    dw = list(zip(dim_ids, weights))
    alloc = allocate_weighted_points(5 * eff_lvl, dw)
    apt_min = prow.get("aptitude_min", [10000, 10000, 10000, 10000])
    apt_max = prow.get("aptitude_max", [10000, 10000, 10000, 10000])
    # Midpoint deterministic aptitude
    apts = {dim_ids[i]: (int(apt_min[i]) + int(apt_max[i])) // 2 for i in range(4)}

    hp = float(prow.get("init_health", 400) or 400)
    mp = float(prow.get("init_mana", 800) or 800)
    spd = float(prow.get("init_speed", 144) or 144)
    patk = 0.0
    matk = 0.0
    dfs = 0.0
    for did in dim_ids:
        drow = dims[did]
        val = float(int(drow.get("base_per_level", 1) or 1) * eff_lvl + alloc[did])
        w_val = val * (float(apts[did]) / float(K_APTITUDE_BASE))
        hp += float(drow.get("max_health", 0.0) or 0.0) * w_val
        mp += float(drow.get("max_mana", 0.0) or 0.0) * w_val
        patk += float(drow.get("physical_attack", 0.0) or 0.0) * w_val
        matk += float(drow.get("magic_attack", 0.0) or 0.0) * w_val
        spd += float(drow.get("speed", 0.0) or 0.0) * w_val
        dfs += float(drow.get("defense", 0.0) or 0.0) * w_val

    e_mods: dict[int, float] = defaultdict(float)
    pe_by_id = bundle.by_id("PetEntry")
    if entry_ids and entry_points:
        for eid, pts in zip(entry_ids, entry_points):
            erow = pe_by_id.get(eid)
            if erow:
                ch = int(erow["channel"])
                bps = int(erow["per_point_bps"]) * min(int(erow["cap"]), pts)
                e_mods[ch] += bps / 10000.0

    sids = list(skill_ids) if skill_ids is not None else list(prow.get("skill", [10006]) or [10006])
    sranks = {sid: 1 for sid in sids}  # Ranked & Battle snapshot rank=1 for configured skills

    # C++ BuildCompetitivePetSnapshot / PetSystem leaves pet armor=0, strength=0, crit=0, resist=0
    return CombatActor(
        actor_id=actor_id,
        name=str(prow.get("name", f"Pet{pet_id}")),
        team=team,
        actor_type="pet",
        level=eff_lvl,
        archetype=archetype,
        max_hp=max(1, int(math.floor(hp))),
        hp=max(1, int(math.floor(hp))),
        max_mp=max(0, int(math.floor(mp))),
        mp=max(0, int(math.floor(mp))),
        phys_atk=int(math.floor(patk)),
        mag_atk=int(math.floor(matk)),
        defense=int(math.floor(dfs)),
        armor=0,
        strength=0,
        speed=int(math.floor(spd)),
        crit_chance=0,
        mag_crit_chance=0,
        resist_pct=0,
        skill_ids=sids,
        skill_ranks=sranks,
        pet_entry_mods=e_mods,
        owner_id=owner_id,
    )


def build_ranked_preset_actors(
    bundle: TableBundle, char_preset_id: int, pet_preset_id: int, team: int, base_id: int, level: int = 30
) -> list[CombatActor]:
    cp = bundle.get("RankedPreset", char_preset_id)
    pp = bundle.get("RankedPreset", pet_preset_id)
    rule = bundle.rows("RankedRule")[0]
    ref_cls = int(rule.get("reference_class_id", 1) or 1)
    assert cp and pp
    w_map = {101: int(cp["weight_con"]), 102: int(cp["weight_spi"]), 103: int(cp["weight_str"]), 104: int(cp["weight_agi"])}
    arch_map = {101: "burst", 102: "control", 103: "healer"}
    player = build_player_actor(
        bundle,
        actor_id=base_id,
        team=team,
        class_id=ref_cls,
        level=level,
        enhance_level=0,
        with_equip=False,
        skills=list(cp["skill_ids"]),
        weight_override=w_map,
        archetype=arch_map.get(char_preset_id, "balanced"),
    )
    # Mirror player_battle.cpp line 1470: ranked preset skills are all rank 1
    player.skill_ranks = {sid: 1 for sid in player.skill_ids}
    player.name = f"{cp['name']}+{pp['name']}"
    pet = build_pet_actor(
        bundle,
        actor_id=base_id + 1,
        team=team,
        owner_id=player.actor_id,
        pet_id=int(pp["pet_table_id"]),
        owner_level=level,
        weights=(int(pp["weight_con"]), int(pp["weight_spi"]), int(pp["weight_str"]), int(pp["weight_agi"])),
        skill_ids=list(pp["skill_ids"]),
        entry_ids=list(pp.get("pet_entry_ids", []) or []),
        entry_points=list(pp.get("pet_entry_points", []) or []),
    )
    return [player, pet]


def build_dungeon_monsters(
    bundle: TableBundle, dungeon_id: int, party_size: int = 1, ref_level: int = 30
) -> tuple[list[CombatActor], dict[str, Any]]:
    drow = bundle.get("Dungeon", dungeon_id)
    assert drow is not None, f"Missing dungeon {dungeon_id}"
    bt_kind = int(drow.get("boss_trial_kind", 0) or 0)
    difficulty = int(drow.get("difficulty", 0) or 0)
    round_limit = int(drow.get("round_limit", 0) or 0) or K_DEFAULT_PVE_MAX_ROUNDS
    m_ids = list(drow.get("monster", []) or [])
    if bt_kind > 0:
        if bt_kind == 8:
            if party_size >= 3 and bundle.get("Monster", 109):
                m_ids.append(109)
        else:
            if party_size >= 2 and bundle.get("Monster", 109):
                m_ids.append(109)
            if party_size >= 4 and bundle.get("Monster", 110):
                m_ids.append(110)

    is_trial_or_rescue = bt_kind in (1, 2, 3, 4, 5, 8, 12, 13, 14)
    hp_scale = max(1, party_size) if is_trial_or_rescue else 1
    monsters: list[CombatActor] = []
    for idx, mid in enumerate(m_ids):
        mrow = bundle.get("Monster", mid)
        if not mrow:
            continue
        is_support = mid in (109, 110)
        is_boss = bool(int(mrow.get("is_boss", 0) or 0))
        base_hp = int(mrow.get("health", 500) or 500)
        if bt_kind == 8 and not is_boss and not is_support:
            base_hp = max(1, (base_hp * 75) // 100)
        u_scale = max(1, (party_size + 1) // 2) if is_support else hp_scale
        final_hp = base_hp * u_scale
        strength = int(mrow.get("strength", 30) or 30)
        monsters.append(
            CombatActor(
                actor_id=10000 + idx,
                name=f"M{mid}",
                team=1,
                actor_type="monster",
                level=ref_level,
                max_hp=final_hp,
                hp=final_hp,
                max_mp=9999,
                mp=9999,
                phys_atk=max(strength * 2, 10),
                mag_atk=max(strength * 2, 10),
                defense=0,
                armor=int(mrow.get("armor", 36) or 36),
                strength=strength,
                speed=int(mrow.get("speed", 240) or 240),
                crit_chance=int(mrow.get("critchance", 0) or 0),
                mag_crit_chance=int(mrow.get("critchance", 0) or 0),
                resist_pct=int(mrow.get("resistance", 0) or 0),
                is_boss=is_boss,
                monster_table_id=mid,
            )
        )
    meta = {
        "boss_trial_kind": bt_kind,
        "difficulty": difficulty,
        "round_limit": round_limit,
        "dungeon_id": dungeon_id,
    }
    return monsters, meta


def _apply_class_buff_mult(actor: CombatActor, key: int) -> float:
    return max(0.1, 1.0 + actor.class_buffs.get(key, 0.0))


def _calc_damage(
    attacker: CombatActor,
    target: CombatActor,
    base_dmg: float,
    atk_mult: float,
    dmg_type: int,
    rng: random.Random,
    is_pvp: bool = True,
    rank: int = 1,
    is_primary: bool = True,
    is_multi: bool = False,
    escalation_stacks: int = 0,
    ignore_def_pct: float = 0.0,
) -> tuple[int, bool]:
    # Attack selection matching combat_damage_rules.h & configured_battle_effects.cpp
    if dmg_type == 1:
        raw_atk = attacker.phys_atk * _apply_class_buff_mult(attacker, 1) * max(0.1, 1.0 + attacker.mods.get(1, 0.0))
    else:
        raw_atk = attacker.mag_atk * max(0.1, 1.0 + attacker.mods.get(2, 0.0))
    raw = base_dmg * (1.0 + attacker.strength * 0.1) + raw_atk * atk_mult

    tgt_lvl = max(1, min(K_MAX_LEVEL, target.level))
    lvl_factor = 360.0 + 120.0 * tgt_lvl
    eff_def = target.defense * _apply_class_buff_mult(target, 3) * max(0.1, 1.0 + target.mods.get(3, 0.0))
    pen = min(0.8, max(0.0, ignore_def_pct + attacker.mods.get(26, 0.0)))
    resist = max(0.0, min(1.0, target.resist_pct / 100.0))
    denom = max(1.0, (target.armor + eff_def) * (1.0 - pen) + lvl_factor)
    ratio = max(K_MINIMUM_DAMAGE_RATIO, (lvl_factor / denom) * (1.0 - resist))
    dmg = raw * ratio

    if is_pvp:
        dmg *= K_PVP_DAMAGE_SCALE
        if is_multi and is_primary:
            dmg *= K_PVP_PRIMARY_FOCUS_MULT

    # Rank factor
    dmg *= 1.0 + 0.02 * max(0, rank - 1)

    # Configured outgoing/incoming modifiers + Formations + Pet Entries
    out_mod = attacker.mods.get(5, 0.0) + attacker.mods.get(15, 0.0) + attacker.mods.get(25, 0.0)
    if dmg_type == 1:
        out_mod += attacker.mods.get(18, 0.0) + attacker.mods.get(21, 0.0) + attacker.pet_entry_mods.get(1, 0.0)
    else:
        out_mod += attacker.mods.get(19, 0.0) + attacker.mods.get(22, 0.0) + attacker.pet_entry_mods.get(2, 0.0)
    out_mod += attacker.mods.get(14, 0.0)

    # Formation bonuses
    f_atk = FORMATIONS.get(attacker.formation_id, {})
    f_def = FORMATIONS.get(target.formation_id, {})
    out_mod += f_atk.get("dmg_pct", 0) / 100.0
    if f_atk.get("counters", 0) == target.formation_id and target.formation_id > 0:
        out_mod += 0.05
    if attacker.actor_type == "pet":
        out_mod += f_atk.get("pet_dmg_pct", 0) / 100.0

    dmg *= max(0.1, 1.0 + out_mod)

    # Target vulnerability & Boss exposed
    in_mod = target.mods.get(16, 0.0) - f_def.get("taken_reduce_pct", 0) / 100.0
    if target.vuln_rounds > 0:
        in_mod += 0.06 * target.vuln_stacks
    if dmg_type == 0:
        in_mod -= target.mods.get(10, 0.0)
    if target.is_boss and target.boss_exposed_pct > 0:
        in_mod += target.boss_exposed_pct / 100.0
    if target.boss_stance_type == (1 if dmg_type == 1 else 2):
        dmg *= 0.5
    dmg *= max(0.2, 1.0 + in_mod)

    if escalation_stacks > 0:
        dmg *= 1.0 + K_PVP_ESCALATION_STEP * escalation_stacks

    crit_pct = (attacker.crit_chance if dmg_type == 1 else attacker.mag_crit_chance) + f_atk.get("crit_pct", 0)
    is_crit = rng.random() < min(1.0, max(0.0, crit_pct / 100.0))
    if is_crit:
        dmg *= K_CRIT_MULT
    if target.defending:
        dmg *= 0.5

    return max(1, int(math.floor(dmg))), is_crit


def _apply_damage_and_shields(
    attacker: CombatActor, target: CombatActor, amount: int, dmg_type: int, buffs_by_id: dict[int, dict[str, Any]],
    periodic: bool = False,
) -> int:
    rem = amount
    # Freeze blocks every kind of damage (engine: ResolveConfiguredDamage returns 0)
    if rem <= 0 or not target.alive() or 6 in target.controls:
        return 0
    # Evasion check
    if target.mods.get(7, 0.0) > 0:
        # Simplified evasion factor applied cleanly in caller or here via deterministic expected/RNG if needed
        pass
    # Absorb via shields; periodic damage (Poison / Burn) goes straight through them
    new_shields = []
    for sh in target.shields:
        flt = sh.get("filter", 0)
        if periodic or flt != 0 and ((flt == 1 and dmg_type != 1) or (flt == 2 and dmg_type != 0)):
            new_shields.append(sh)
            continue
        if rem > 0 and sh["cap"] > 0:
            used = min(rem, sh["cap"])
            sh["cap"] -= used
            rem -= used
            # Artifact 1 (破阵刃) / 2 (照影镜): +20% remaining shield burn
            if (dmg_type == 1 and 1 in attacker.artifacts) or (dmg_type == 0 and 2 in attacker.artifacts):
                burn = int(amount * 0.20)
                sh["cap"] = max(0, sh["cap"] - burn)
        if sh["cap"] > 0:
            new_shields.append(sh)
    target.shields = new_shields

    # Artifact 6 (护心珠): first 2 rounds reduce first HP dmg by 20% capped at 6% maxHp
    if rem > 0 and not periodic and 6 in target.artifacts and target.artifact_used_battle[6] == 0:
        target.artifact_used_battle[6] += 1
        red = min(int(rem * 0.20), int(target.max_hp * 0.06))
        rem = max(0, rem - red)

    dealt = min(target.hp, rem)
    target.hp -= dealt
    # Wake Sleep on damage
    if dealt > 0 and 5 in target.controls:
        target.controls.pop(5, None)
    # Trigger Growing Aura on taking damage (G04 120230)
    if dealt > 0 and not target.first_damage_taken_this_round and 12023 in target.skill_ids:
        target.first_damage_taken_this_round = True
        st = min(300, target.growing_stacks.get(12023, 0) + 1)
        target.growing_stacks[12023] = st
        target.mods[25] = 0.01 * st
    # Death revive check (生生不息)
    if target.hp == 0 and target.revive_mark is not None:
        rev_hp = max(1, int(target.max_hp * target.revive_mark["revive_ratio"]))
        target.hp = rev_hp
        target.revive_mark = None
    return dealt


K_STATE_KIND_BY_TAG = {"Poison": 7, "Burn": 8}


def _required_state_kinds(brow: dict[str, Any]) -> list[int]:
    return [K_STATE_KIND_BY_TAG[tag] for tag in (brow.get("required_tag"), brow.get("second_required_tag")) if tag]


def _add_dot(target: CombatActor, dot: dict[str, Any]) -> None:
    """One instance per stack key: a weaker one never replaces a stronger one, a refresh keeps the spent extension."""
    for i, old in enumerate(target.dots):
        if old["key"] == dot["key"]:
            if dot["dmg"] >= old["dmg"]:
                target.dots[i] = {**dot, "extended": old["extended"]}
            return
    target.dots.append(dot)


def _tick_dot(
    attacker: CombatActor, target: CombatActor, dot: dict[str, Any], escalation_stacks: int,
    buffs_by_id: dict[int, dict[str, Any]],
) -> None:
    dmg = dot["dmg"] * (1.0 + K_PVP_ESCALATION_STEP * escalation_stacks) * (0.5 if target.defending else 1.0)
    _apply_damage_and_shields(attacker, target, max(1, int(dmg)), 0, buffs_by_id, periodic=True)


def _can_detonate(target: CombatActor, brow: dict[str, Any]) -> bool:
    """ConsumePeriodic needs every state the row names: two tags mean Poison AND Burn."""
    return {d["kind"] for d in target.dots}.issuperset(_required_state_kinds(brow))


def _detonate_dots(
    attacker: CombatActor, target: CombatActor, brow: dict[str, Any], escalation_stacks: int,
    buffs_by_id: dict[int, dict[str, Any]],
) -> None:
    """Resolve effect_count ticks of each matching DoT early; those ticks are spent, the rest stay."""
    if not _can_detonate(target, brow):
        return
    for dot in [d for d in target.dots if d["kind"] in _required_state_kinds(brow)]:
        for _ in range(min(dot["rounds"], max(1, int(brow.get("effect_count", 1) or 1)))):
            dot["rounds"] -= 1
            _tick_dot(attacker, target, dot, escalation_stacks, buffs_by_id)
    target.dots = [d for d in target.dots if d["rounds"] > 0]


def _extend_dots(target: CombatActor, brow: dict[str, Any]) -> None:
    """ExtendPeriodic: any matching state, once per DoT instance."""
    for dot in target.dots:
        if dot["kind"] in _required_state_kinds(brow) and not dot["extended"]:
            dot["rounds"] += max(1, int(brow.get("effect_count", 1) or 1))
            dot["extended"] = True


def _choose_action(
    actor: CombatActor,
    allies: list[CombatActor],
    enemies: list[CombatActor],
    skills_by_id: dict[int, dict[str, Any]],
    buffs_by_id: dict[int, dict[str, Any]],
    round_idx: int,
    rng: random.Random,
    boss_meta: dict[str, Any] | None = None,
) -> tuple[str, int, int]:
    """Select tactical action (action_type, skill_id, target_id) mirroring smart player/AI decisions."""
    if not enemies or not actor.alive():
        return ("defend", 0, 0)
    if actor.is_hard_controlled():
        return ("defend", 0, 0)
    if 4 in actor.controls:  # Confusion attacks random ally
        valid = [a for a in allies if a.alive()]
        tgt = rng.choice(valid) if valid else actor
        return ("attack", 0, tgt.actor_id)
    if actor.prepared_cast is not None:
        return ("prepared", actor.prepared_cast["skill_id"], enemies[0].actor_id)

    # Spam mode for degenerate-strategy tests
    if actor.spam_skill_id:
        srow = skills_by_id.get(actor.spam_skill_id)
        if srow and actor.cooldowns.get(actor.spam_skill_id, 0) == 0:
            mana_cost = int(math.floor(actor.max_mp * float(srow.get("mana_percent", 0.0) or 0.0)))
            dt = int(srow.get("damage_type", 0) or 0)
            if actor.mp >= mana_cost and actor.can_cast_skill(dt, True):
                tgt_team = int(srow.get("target_team", 1) or 1)
                tgt = allies[0] if tgt_team in (2, 3) else enemies[0]
                return ("skill", actor.spam_skill_id, tgt.actor_id)

    # Usable active skills
    usable: list[dict[str, Any]] = []
    cost_mult = max(0.1, 1.0 + actor.mods.get(9, 0.0))
    for sid in actor.skill_ids:
        srow = skills_by_id.get(sid)
        if not srow or str(srow.get("category", "")) != "主动":
            continue
        if actor.cooldowns.get(sid, 0) > 0:
            continue
        mana_cost = int(math.floor(actor.max_mp * float(srow.get("mana_percent", 0.0) or 0.0) * cost_mult))
        if actor.mp < mana_cost:
            continue
        dt = int(srow.get("damage_type", 0) or 0)
        if not actor.can_cast_skill(dt, True):
            continue
        usable.append(srow)

    # Low HP ally healing or control cleansing priority for healers/support
    lowest_ally = min(allies, key=lambda a: a.hp / max(1, a.max_hp))
    lowest_ally_pct = lowest_ally.hp / max(1, lowest_ally.max_hp)
    lowest_enemy = min(enemies, key=lambda e: e.hp / max(1, e.max_hp))

    # 1. Urgent heal if ally < 65% HP
    if lowest_ally_pct < 0.65:
        heals = [
            s for s in usable
            if (float(s.get("heal_multiplier", 0) or 0) > 0)
            or any(buffs_by_id.get(bid, {}).get("battle_op") in (2, 8) for bid in (s.get("effect") or []))
        ]
        if heals:
            heals.sort(key=lambda s: (int(s.get("max_targets", 1) or 1), float(s.get("heal_multiplier", 0) or 0)), reverse=True)
            return ("skill", int(heals[0]["id"]), lowest_ally.actor_id)

    # 2. Dispel if an ally is controlled or heavily debuffed
    controlled_allies = [a for a in allies if a.controls or a.dots]
    if controlled_allies:
        cleanses = [
            s for s in usable
            if int(s.get("dispel_count", 0) or 0) > 0
            or any(buffs_by_id.get(bid, {}).get("battle_op") == 4 for bid in (s.get("effect") or []))
        ]
        if cleanses:
            return ("skill", int(cleanses[0]["id"]), controlled_allies[0].actor_id)

    # 3. Shield if round 1..2 or ally < 80% HP and actor is support/balanced
    if lowest_ally_pct < 0.85 or round_idx == 1:
        shields = [
            s for s in usable
            if any(buffs_by_id.get(bid, {}).get("battle_op") in (9, 10) for bid in (s.get("effect") or []))
        ]
        if shields and (actor.archetype in ("healer", "pet_support", "tactician") or lowest_ally_pct < 0.70):
            return ("skill", int(shields[0]["id"]), lowest_ally.actor_id)

    # 4. Mana restore if < 20% MP
    if actor.max_mp > 0 and actor.mp < actor.max_mp * 0.20:
        regens = [
            s for s in usable
            if float(s.get("restore_mana_percent", 0) or 0) > 0
            or any(buffs_by_id.get(bid, {}).get("battle_op") == 3 for bid in (s.get("effect") or []))
        ]
        if regens:
            return ("skill", int(regens[0]["id"]), actor.actor_id)

    # 5. Control skills on highest threat uncontrolled enemy
    if actor.archetype == "control" or len(usable) >= 2:
        ctrls = [
            s for s in usable
            if any(buffs_by_id.get(bid, {}).get("battle_op") == 13 for bid in (s.get("effect") or []))
        ]
        uncontrolled = [e for e in enemies if not e.controls]
        if ctrls and uncontrolled and (actor.archetype == "control" or rng.random() < 0.45):
            # Prefer enemy player over pet
            uncontrolled.sort(key=lambda e: (0 if e.actor_type == "player" else 1, -e.phys_atk - e.mag_atk))
            return ("skill", int(ctrls[0]["id"]), uncontrolled[0].actor_id)

    # 6. Offensive / DoT Detonate / Buff skills scored by estimated impact
    scored: list[tuple[float, int, int]] = []
    for s in usable:
        sid = int(s["id"])
        tgt_team = int(s.get("target_team", 1) or 1)
        effs = s.get("effect") or []
        dt = int(s.get("damage_type", 0) or 0)
        atk_mult = float(s.get("attack_multiplier", 0.0) or 0.0)
        m_tgts = min(len(enemies), int(s.get("pet_max_targets" if actor.actor_type == "pet" else "max_targets", 1) or 1))
        score = 0.0
        if tgt_team == 1:
            if atk_mult > 0:
                atk_stat = actor.phys_atk if dt == 1 else actor.mag_atk
                score += atk_stat * atk_mult * (1.0 + 0.55 * max(0, m_tgts - 1))
                # DoT detonate bonus
                detonators = [buffs_by_id[bid] for bid in effs if buffs_by_id.get(bid, {}).get("battle_op") == 14]
                if any(_can_detonate(e, brow) for brow in detonators for e in enemies):
                    score *= 1.45
                # Charge bonus (slightly discounted for 1-turn delay)
                if any(buffs_by_id.get(bid, {}).get("battle_op") == 27 for bid in effs):
                    score *= 0.80
                if int(s.get("initiative", 0) or 0) > 0:
                    score += 120.0
            else:
                for bid in effs:
                    op = buffs_by_id.get(bid, {}).get("battle_op", 0)
                    if op == 7:  # DoT
                        score += actor.mag_atk * 0.45 * m_tgts
                    elif op in (5, 6, 16, 17):
                        score += actor.level * 12.0 + 180.0
            # Focus primary player/lowest enemy
            enemies_sorted = sorted(enemies, key=lambda e: (e.hp / max(1, e.max_hp), 0 if e.actor_type == "player" else 1))
            tgt_id = enemies_sorted[0].actor_id
            scored.append((score, sid, tgt_id))
        else:
            # Buffs / Heals when full
            for bid in effs:
                op = buffs_by_id.get(bid, {}).get("battle_op", 0)
                if op == 6:  # Buff ally atk/spd
                    score += 380.0 if round_idx <= 3 else 180.0
                elif op in (11, 12, 19, 26):
                    score += 240.0
                elif op == 8 and actor.archetype == "healer":
                    score += 320.0
            tgt_id = lowest_ally.actor_id if tgt_team == 2 else actor.actor_id
            if score > 0:
                scored.append((score, sid, tgt_id))

    if scored:
        scored.sort(reverse=True)
        if scored[0][0] > 80.0:
            return ("skill", scored[0][1], scored[0][2])

    # Fallback: basic physical attack if allowed, else heal/defend
    if not actor.can_cast_skill(1, is_active=False) or actor.mods.get(23, 0.0) > 0:
        return ("defend", 0, 0)
    tgt = min(enemies, key=lambda e: (0 if e.actor_type == "player" else 1, e.hp))
    return ("attack", 0, tgt.actor_id)


def simulate_battle(
    bundle: TableBundle,
    team_a: list[CombatActor],
    team_b: list[CombatActor],
    rng: random.Random,
    is_pvp: bool = True,
    max_rounds: int | None = None,
    boss_meta: dict[str, Any] | None = None,
) -> dict[str, Any]:
    """Simulate 1 full turn-based combat and return outcome, rounds, remaining HP/MP, and telemetry."""
    skills_by_id = bundle.by_id("Skill")
    buffs_by_id = bundle.by_id("Buff")
    if max_rounds is None:
        max_rounds = K_DEFAULT_PVP_MAX_ROUNDS if is_pvp else K_DEFAULT_PVE_MAX_ROUNDS

    actors = team_a + team_b
    actor_map = {a.actor_id: a for a in actors}

    # Pre-battle / Formation opening shields & passives (opening skills like 14001/14002/14003/14101/14102/16011)
    for a in actors:
        f = FORMATIONS.get(a.formation_id, {})
        if f.get("open_shield_pct", 0) > 0:
            a.shields.append({"cap": int(a.max_hp * f["open_shield_pct"] / 100.0), "rounds": 2, "filter": 0})
        if f.get("ctrl_resist_pct", 0) > 0:
            a.mods[12] += f["ctrl_resist_pct"] / 100.0
        for sid in a.skill_ids:
            srow = skills_by_id.get(sid)
            if not srow:
                continue
            for bid in (srow.get("init_effect") or []):
                brow = buffs_by_id.get(bid)
                if not brow:
                    continue
                op = int(brow.get("battle_op", 0) or 0)
                if op == 6:  # Static passive modifier (120050/120070/120140/120160/121010/121020/140020)
                    ms = int(brow.get("modifier_stat", 0) or 0)
                    rt = float(brow.get("ratio", 0.0) or 0.0)
                    if sid in (14002,):  # opening 2 rounds all allies
                        for ally in actors:
                            if ally.team == a.team:
                                ally.buffs.append({"stat": ms, "ratio": rt, "rounds": 2, "is_mod": True})
                    else:
                        a.mods[ms] += rt
                elif op == 9 and int(srow.get("ability_kind", 0) or 0) == 4:  # opening shield (14003/16011)
                    max_tgts = int(srow.get("max_targets", 1) or 1)
                    allies_t = [x for x in actors if x.team == a.team][:max_tgts]
                    cap = int((float(brow.get("per_level", 0) or 0) * a.level + float(brow.get("ratio", 0) or 0) * a.mag_atk))
                    for ally in allies_t:
                        ally.shields.append({"cap": cap, "rounds": int(brow.get("duration_rounds", 2) or 2), "filter": 0})
                elif op == 28:  # 14101 连击破绽
                    for enemy in [x for x in actors if x.team != a.team][:int(srow.get("max_targets", 5) or 5)]:
                        enemy.vuln_rounds = 4
                elif op == 29:  # 14102 净心护阵
                    for ally in [x for x in actors if x.team == a.team][:int(srow.get("max_targets", 7) or 7)]:
                        ally.ctrl_immunity_charges = 1
                        ally.ctrl_immunity_rounds = 2

    bt_kind = (boss_meta or {}).get("boss_trial_kind", 0)
    difficulty = (boss_meta or {}).get("difficulty", 1)
    boss_momentum = 0
    boss_phase = 1
    rounds_played = 0

    for round_idx in range(1, max_rounds + 1):
        rounds_played = round_idx
        esc_stacks = max(0, round_idx - (max_rounds - K_PVP_ESCALATION_TAIL_ROUNDS)) if is_pvp else 0
        sup_mult = max(K_PVP_ESCALATION_MIN_SUPPORT, 1.0 - K_PVP_ESCALATION_STEP * esc_stacks)

        # Round start maintenance
        for a in actors:
            a.defending = False
            a.first_damage_taken_this_round = False
            a.artifact_used_round.clear()
            if a.boss_exposed_until_round < round_idx:
                a.boss_exposed_pct = 0
            if a.boss_stance_until < round_idx:
                a.boss_stance_type = 0
            f = FORMATIONS.get(a.formation_id, {})
            if f.get("mana_regen_pct", 0) > 0 and a.alive():
                a.mp = min(a.max_mp, a.mp + int(a.max_hp * 0 + a.max_mp * f["mana_regen_pct"] / 100.0))
            if a.is_boss and a.hp < a.max_hp * 0.50:
                boss_phase = 2
            # Growing aura RoundStart (G01/G02/G03/O01)
            if a.alive():
                for sid in a.skill_ids:
                    if sid == 12020:
                        st = min(5, a.growing_stacks.get(sid, 0) + 1)
                        a.growing_stacks[sid] = st
                        a.mods[18] = 0.05 * st
                    elif sid == 12021:
                        st = min(5, a.growing_stacks.get(sid, 0) + 1)
                        a.growing_stacks[sid] = st
                        a.mods[19] = 0.05 * st
                    elif sid == 12022:
                        st = min(5, a.growing_stacks.get(sid, 0) + 1)
                        a.growing_stacks[sid] = st
                        a.mods[3] = 0.05 * st
                    elif sid == 14001 and round_idx >= 3:
                        st = min(3, a.growing_stacks.get(sid, 0) + 1)
                        a.growing_stacks[sid] = st
                        a.mods[5] = 0.05 * st

        # Action selection before sort (for initiative check)
        actions: dict[int, tuple[str, int, int, int]] = {}  # actor_id -> (type, skill_id, tgt_id, initiative)
        for a in actors:
            if not a.alive():
                continue
            al = [x for x in actors if x.team == a.team and x.alive()]
            en = [x for x in actors if x.team != a.team and x.alive()]
            act_type, sid, tgt_id = _choose_action(a, al, en, skills_by_id, buffs_by_id, round_idx, rng, boss_meta)
            init_val = 0
            if act_type == "skill":
                srow = skills_by_id.get(sid)
                if srow:
                    init_val = int(srow.get("initiative", 0) or 0)
            if act_type == "defend":
                a.defending = True
                if 7 in a.artifacts and a.artifact_used_battle[7] < 3:
                    a.artifact_used_battle[7] += 1
                    a.mp = min(a.max_mp, a.mp + int(a.max_mp * 0.05))
            actions[a.actor_id] = (act_type, sid, tgt_id, init_val)

        # Turn order: initiative desc, effective speed desc, deterministic tiebreak
        order = sorted(
            [a for a in actors if a.alive() and a.actor_id in actions],
            key=lambda a: (
                actions[a.actor_id][3],
                a.speed * _apply_class_buff_mult(a, 4) * max(0.1, 1.0 + a.mods.get(4, 0.0)),
                rng.random(),
            ),
            reverse=True,
        )

        # Execute each actor
        for actor in order:
            if not actor.alive():
                continue
            act_type, sid, tgt_id, _ = actions[actor.actor_id]
            enemies = [x for x in actors if x.team != actor.team and x.alive()]
            allies = [x for x in actors if x.team == actor.team and x.alive()]
            if not enemies:
                break

            # BossTrial slow telegraphs / guard ticks (if boss/guard)
            if bt_kind > 0 and actor.actor_type == "monster":
                # Guard Rejuv heals boss every 3 rounds
                if actor.monster_table_id in (102,) and round_idx % 3 == 0:
                    boss = next((m for m in allies if m.is_boss), None)
                    if boss and not actor.is_hard_controlled():
                        heal_pct = 0.10 if difficulty >= 2 else 0.08
                        ih = max(0.0, 1.0 + boss.mods.get(6, 0.0))
                        heal_amt = int(boss.max_hp * heal_pct * ih)
                        boss.hp = min(boss.max_hp, boss.hp + heal_amt)
                        continue
                # Guard Stance / Barrier every 3 rounds (1, 4, 7...)
                if actor.monster_table_id in (103, 105) and round_idx % 3 == 1 and not actor.is_hard_controlled():
                    boss = next((m for m in allies if m.is_boss), None)
                    if boss:
                        boss.boss_stance_type = 1 if (round_idx % 2 == 1) else 2
                        boss.boss_stance_until = round_idx + 2
                        if bt_kind == 3:
                            boss.shields.append({"cap": int(boss.max_hp * 0.25), "rounds": 2, "filter": 0})
                        continue
                # Boss heavy cleave on round 2, 5, 8... (or every 2 rounds in phase 2)
                is_cleave = actor.is_boss and ((round_idx % 3 == 2) if boss_phase == 1 else (round_idx % 2 == 0))
                if is_cleave and not actor.is_hard_controlled():
                    scale = (2.1 if difficulty >= 2 else 1.8) * (1.0 + 0.1 * boss_momentum) * (1.10 if boss_phase >= 2 else 1.0)
                    dtype = 0 if bt_kind in (3, 4, 12) else 1
                    tgt = rng.choice(enemies)
                    dmg, _ = _calc_damage(actor, tgt, K_BASIC_ATTACK_BASE_DAMAGE * scale, scale, dtype, rng, is_pvp=False)
                    _apply_damage_and_shields(actor, tgt, dmg, dtype, buffs_by_id)
                    if tgt.defending:
                        actor.boss_exposed_pct = K_BOSS_EXPOSED_FULL_PCT
                        actor.boss_exposed_until_round = round_idx + 1
                    boss_momentum = 0
                    continue

            if act_type == "defend":
                continue

            if act_type == "prepared":
                pcast = actor.prepared_cast
                actor.prepared_cast = None
                if pcast:
                    sid = pcast["skill_id"]
                    srow = skills_by_id.get(sid)
                    if srow:
                        dt = int(srow.get("damage_type", 0) or 0)
                        b_dmg = eval_damage_expr(srow.get("damage"), actor.level)
                        mult = float(srow.get("attack_multiplier", 1.0) or 1.0)
                        max_t = int(srow.get("max_targets", 5) or 5)
                        tgts = enemies[:max_t]
                        for idx_t, t in enumerate(tgts):
                            dmg, _ = _calc_damage(actor, t, b_dmg, mult, dt, rng, is_pvp=is_pvp, rank=actor.skill_ranks.get(sid, 1), is_primary=(idx_t == 0), is_multi=(len(tgts) > 1), escalation_stacks=esc_stacks)
                            _apply_damage_and_shields(actor, t, dmg, dt, buffs_by_id)
                continue

            if act_type == "attack":
                tgt = actor_map.get(tgt_id) if (tgt_id in actor_map and actor_map[tgt_id].alive()) else rng.choice(enemies)
                dmg, _ = _calc_damage(actor, tgt, K_BASIC_ATTACK_BASE_DAMAGE, 1.0, 1, rng, is_pvp=is_pvp, escalation_stacks=esc_stacks)
                dealt = _apply_damage_and_shields(actor, tgt, dmg, 1, buffs_by_id)
                if dealt > 0 and tgt.vuln_rounds > 0:
                    tgt.vuln_stacks = min(5, tgt.vuln_stacks + 1)
                # Pursuit trigger after basic (13001/13101/16008)
                if dealt > 0 and tgt.alive():
                    for psid in actor.skill_ids:
                        if psid == 13001 and rng.random() < 0.35:
                            pdmg, _ = _calc_damage(actor, tgt, K_BASIC_ATTACK_BASE_DAMAGE, 0.5, 1, rng, is_pvp=is_pvp, escalation_stacks=esc_stacks)
                            _apply_damage_and_shields(actor, tgt, pdmg, 1, buffs_by_id)
                        elif psid == 16008:
                            tgt.mods[3] = max(-0.4, tgt.mods.get(3, 0.0) - 0.12)
                continue

            # Execute active skill
            srow = skills_by_id.get(sid)
            if not srow:
                continue
            rk = actor.skill_ranks.get(sid, 1)
            cd = int(srow.get("cooldown_rounds", 0) or 0)
            if cd > 0:
                actor.cooldowns[sid] = cd + 1
            cost_mult = max(0.1, 1.0 + actor.mods.get(9, 0.0))
            mana_cost = int(math.floor(actor.max_mp * float(srow.get("mana_percent", 0.0) or 0.0) * cost_mult))
            actor.mp = max(0, actor.mp - mana_cost)

            tgt_team = int(srow.get("target_team", 1) or 1)
            max_tgts = int(srow.get("pet_max_targets" if actor.actor_type == "pet" else "max_targets", 1) or 1)
            if tgt_team == 3:
                targets = [actor]
            elif tgt_team == 2:
                pool = sorted(allies, key=lambda x: (0 if x.actor_id == tgt_id else 1, x.hp / max(1, x.max_hp)))
                targets = pool[:max_tgts]
            else:
                pool = sorted(enemies, key=lambda x: (0 if x.actor_id == tgt_id else 1, x.hp / max(1, x.max_hp)))
                targets = pool[:max_tgts]

            eff_ids = list(srow.get("effect") or [])
            # Check for PrepareCast (27)
            if any(int(buffs_by_id.get(b, {}).get("battle_op", 0) or 0) == 27 for b in eff_ids):
                actor.prepared_cast = {"skill_id": sid}
                continue

            # Class skill direct damage / heal / mana / dispel / buff (model == 0)
            b_model = int(srow.get("battle_model", 0) or 0)
            rank_fac = 1.0 + 0.02 * max(0, rk - 1)
            dt = int(srow.get("damage_type", 0) or 0)
            atk_mult = float(srow.get("attack_multiplier", 0.0) or 0.0)

            if b_model == 0:
                b_dmg = eval_damage_expr(srow.get("damage"), actor.level)
                for idx_t, t in enumerate(targets):
                    if not t.alive():
                        continue
                    if tgt_team == 1 and b_dmg > 0 and atk_mult > 0:
                        dmg, _ = _calc_damage(
                            actor, t, b_dmg, atk_mult, dt, rng, is_pvp=is_pvp, rank=rk,
                            is_primary=(idx_t == 0), is_multi=(len(targets) > 1), escalation_stacks=esc_stacks
                        )
                        _apply_damage_and_shields(actor, t, dmg, dt, buffs_by_id)
                    if not t.alive():
                        continue
                    hm = float(srow.get("heal_multiplier", 0.0) or 0.0)
                    hl = float(srow.get("heal_per_level", 0.0) or 0.0)
                    if hm > 0 or hl > 0:
                        # Compute OutgoingHeal passive
                        out_h = actor.mods.get(8, 0.0) + actor.pet_entry_mods.get(3, 0.0) + FORMATIONS.get(actor.formation_id, {}).get("heal_shield_pct", 0) / 100.0
                        for psid in (1306,):
                            if psid in actor.skill_ranks:
                                out_h += 0.08 * (1.0 + 0.05 * (actor.skill_ranks[psid] - 1))
                        raw_h = (actor.mag_atk * hm + actor.level * hl) * rank_fac * (1.0 + out_h)
                        ex_th = float(srow.get("execute_heal_threshold", 0.0) or 0.0)
                        if ex_th > 0 and (t.hp / max(1, t.max_hp)) < ex_th:
                            raw_h *= 1.0 + float(srow.get("execute_heal_bonus", 0.0) or 0.0)
                        in_h = max(0.0, 1.0 + t.mods.get(6, 0.0))
                        heal_amt = int(math.floor(raw_h * sup_mult * in_h))
                        t.hp = min(t.max_hp, t.hp + heal_amt)
                    rmp = float(srow.get("restore_mana_percent", 0.0) or 0.0)
                    if rmp > 0:
                        sup_fac = 1.0 + 0.03 * max(0, rk - 1)
                        t.mp = min(t.max_mp, t.mp + int(t.max_mp * rmp * sup_fac))
                    disp = int(srow.get("dispel_count", 0) or 0)
                    if disp > 0 and t.team == actor.team:
                        for _ in range(disp):
                            if t.controls:
                                t.controls.pop(next(iter(t.controls)))
                            elif t.dots:
                                t.dots.pop(0)
                    bpct = float(srow.get("buff_percent", 0.0) or 0.0)
                    if bpct != 0.0:
                        sup_fac = 1.0 + 0.03 * max(0, rk - 1)
                        stat_v = bpct * sup_fac
                        if sid == 1103 or sid == 1304:
                            t.class_buffs[3] = max(t.class_buffs.get(3, 0.0), stat_v)
                        elif sid == 1104:
                            t.class_buffs[1] = min(t.class_buffs.get(1, 0.0), stat_v)
                        elif sid == 1403:
                            t.class_buffs[4] = max(t.class_buffs.get(4, 0.0), stat_v)
                        elif sid in (1203, 1404):
                            t.class_buffs[4] = min(t.class_buffs.get(4, 0.0), stat_v)
            else:
                # Configured Battle Model (battle_model == 1)
                b_dmg = eval_damage_expr(srow.get("damage"), actor.level)
                for idx_t, t in enumerate(targets):
                    if not t.alive():
                        continue
                    dealt_direct = 0
                    for bid in eff_ids:
                        brow = buffs_by_id.get(bid)
                        if not brow:
                            continue
                        op = int(brow.get("battle_op", 0) or 0)
                        per_lvl = float(brow.get("per_level", 0.0) or 0.0)
                        ratio = float(brow.get("ratio", 0.0) or 0.0)
                        dur = int(brow.get("duration_rounds", 2) or 2)
                        if op == 1:  # Damage
                            dmg, _ = _calc_damage(
                                actor, t, b_dmg, atk_mult, dt, rng, is_pvp=is_pvp, rank=rk,
                                is_primary=(idx_t == 0), is_multi=(len(targets) > 1), escalation_stacks=esc_stacks
                            )
                            dealt = _apply_damage_and_shields(actor, t, dmg, dt, buffs_by_id)
                            dealt_direct += dealt
                            if dealt > 0 and t.vuln_rounds > 0:
                                t.vuln_stacks = min(5, t.vuln_stacks + 1)
                            sec_r = float(brow.get("secondary_ratio", 0.0) or 0.0)
                            if sec_r > 0 and dealt > 0:
                                actor.hp = min(actor.max_hp, actor.hp + int(dealt * sec_r))
                        elif op == 2:  # Heal
                            out_h = actor.mods.get(8, 0.0) + actor.pet_entry_mods.get(3, 0.0) + FORMATIONS.get(actor.formation_id, {}).get("heal_shield_pct", 0) / 100.0
                            base_v = (per_lvl * actor.level + ratio * t.max_hp) * rank_fac * (1.0 + out_h)
                            ex_th = float(srow.get("execute_heal_threshold", 0.0) or 0.0)
                            if ex_th > 0 and (t.hp / max(1, t.max_hp)) < ex_th:
                                base_v *= 1.0 + float(srow.get("execute_heal_bonus", 0.0) or 0.0)
                            in_h = max(0.0, 1.0 + t.mods.get(6, 0.0))
                            t.hp = min(t.max_hp, t.hp + int(base_v * sup_mult * in_h))
                        elif op == 3:  # RestoreMana
                            t.mp = min(t.max_mp, t.mp + int(t.max_mp * ratio * rank_fac))
                        elif op == 4:  # DispelDebuff
                            cnt = int(brow.get("effect_count", 1) or 1)
                            for _ in range(cnt):
                                if t.controls:
                                    t.controls.pop(next(iter(t.controls)))
                                elif t.dots:
                                    t.dots.pop(0)
                        elif op == 5:  # DispelBuff
                            if t.shields:
                                t.shields.pop(0)
                            if t.is_boss:
                                t.boss_stance_type = 0
                        elif op == 6:  # Modifier
                            ms = int(brow.get("modifier_stat", 0) or 0)
                            ch = float(brow.get("application_chance", 1.0) or 1.0)
                            if ch >= 1.0 or rng.random() < ch:
                                t.buffs.append({"stat": ms, "ratio": ratio * rank_fac, "rounds": dur, "is_mod": True})
                                t.mods[ms] += ratio * rank_fac
                        elif op == 7:  # PeriodicDamage (Poison / Burn)
                            sk = int(brow.get("state_kind", 7) or 7)
                            ch = float(brow.get("application_chance", 0.75) or 0.75)
                            if rng.random() < ch:
                                dot_dmg = int((per_lvl * actor.level + ratio * actor.mag_atk) * rank_fac * (1.0 + actor.pet_entry_mods.get(7, 0.0)) * (K_PVP_DAMAGE_SCALE if is_pvp else 1.0))
                                _add_dot(t, {
                                    "kind": sk, "key": int(brow.get("stack_key", 0) or 0) or bid, "dmg": max(1, dot_dmg),
                                    "rounds": int(brow.get("tick_count", dur) or dur), "extended": False,
                                })
                        elif op == 8:  # ReviveMark
                            regen = int(per_lvl * actor.level * rank_fac * sup_mult)
                            t.revive_mark = {"regen": regen, "rounds": dur, "revive_ratio": float(brow.get("secondary_ratio", 0.2) or 0.2)}
                        elif op == 9:  # Shield
                            out_sh = actor.pet_entry_mods.get(4, 0.0) + FORMATIONS.get(actor.formation_id, {}).get("heal_shield_pct", 0) / 100.0
                            basis_v = actor.mag_atk if int(brow.get("value_basis", 0) or 0) == 2 else 0.0
                            cap = int((per_lvl * actor.level + ratio * basis_v) * rank_fac * (1.0 + out_sh) * sup_mult)
                            t.shields.append({"cap": max(1, cap), "rounds": dur, "filter": int(brow.get("damage_filter", 0) or 0)})
                        elif op == 13:  # Control
                            sk = int(brow.get("state_kind", 1) or 1)
                            ch = float(brow.get("application_chance", 0.65) or 0.65)
                            res = t.mods.get(12, 0.0) + t.mods.get(28, 0.0)
                            if 8 in t.artifacts and t.artifact_used_battle[8] < 2:
                                t.artifact_used_battle[8] += 1
                                res += 0.08
                            if t.ctrl_immunity_charges > 0 and t.ctrl_immunity_rounds > 0:
                                t.ctrl_immunity_charges -= 1
                            elif rng.random() < max(0.05, ch - res):
                                t.controls[sk] = max(t.controls.get(sk, 0), dur)
                        elif op == 14:  # ConsumePeriodic (毒火交攻 / 引火毒爆 / 炎刃引爆)
                            _detonate_dots(actor, t, brow, esc_stacks, buffs_by_id)
                        elif op == 15:  # ExtendPeriodic
                            _extend_dots(t, brow)
                        elif op == 26:  # CopyTargetSkill (玄镜映法) - simplified mirror cast of best enemy dmg skill at 85%
                            cdmg, _ = _calc_damage(actor, t, 4.0 * actor.level, 0.9 * ratio, 0, rng, is_pvp=is_pvp, escalation_stacks=esc_stacks)
                            _apply_damage_and_shields(actor, t, cdmg, 0, buffs_by_id)

        # Round End ticks (Dots, Revive regen, Cooldown decay, Duration decay)
        for a in actors:
            # Cooldown decay
            for c_sid in list(a.cooldowns.keys()):
                a.cooldowns[c_sid] -= 1
                if a.cooldowns[c_sid] <= 0:
                    a.cooldowns.pop(c_sid)
            if not a.alive():
                continue
            # DoT ticks
            new_dots = []
            for d in a.dots:
                _tick_dot(a, a, d, esc_stacks, buffs_by_id)
                d["rounds"] -= 1
                if d["rounds"] > 0 and a.alive():
                    new_dots.append(d)
            a.dots = new_dots
            # Revive regen
            if a.revive_mark and a.alive():
                a.hp = min(a.max_hp, a.hp + a.revive_mark["regen"])
                a.revive_mark["rounds"] -= 1
                if a.revive_mark["rounds"] <= 0:
                    a.revive_mark = None
            # Buff & Shield & Control decay
            new_buffs = []
            for b in a.buffs:
                b["rounds"] -= 1
                if b["rounds"] > 0:
                    new_buffs.append(b)
                elif b.get("is_mod"):
                    a.mods[b["stat"]] -= b["ratio"]
            a.buffs = new_buffs
            a.shields = [s for s in a.shields if s["rounds"] > 1 and s["cap"] > 0]
            for s in a.shields:
                s["rounds"] -= 1
            for sk in list(a.controls.keys()):
                a.controls[sk] -= 1
                if a.controls[sk] <= 0:
                    a.controls.pop(sk)
            if a.vuln_rounds > 0:
                a.vuln_rounds -= 1
            if a.ctrl_immunity_rounds > 0:
                a.ctrl_immunity_rounds -= 1

        if bt_kind > 0 and boss_momentum < 3:
            boss_momentum += 1

        a_alive = any(x.alive() for x in team_a)
        b_alive = any(x.alive() for x in team_b)
        if not a_alive or not b_alive:
            break

    a_hp_pct = sum(max(0, x.hp) for x in team_a) / max(1, sum(x.max_hp for x in team_a))
    b_hp_pct = sum(max(0, x.hp) for x in team_b) / max(1, sum(x.max_hp for x in team_b))
    a_alive_end = any(x.alive() for x in team_a)
    b_alive_end = any(x.alive() for x in team_b)
    if a_alive_end and not b_alive_end:
        winner = "A"
    elif b_alive_end and not a_alive_end:
        winner = "B"
    else:
        winner = "A" if a_hp_pct > b_hp_pct + 1e-6 else ("B" if b_hp_pct > a_hp_pct + 1e-6 else "DRAW")

    return {
        "winner": winner,
        "rounds": rounds_played,
        "a_hp_pct": round(a_hp_pct, 4),
        "b_hp_pct": round(b_hp_pct, 4),
    }


def _pct_stats(vals: list[float]) -> dict[str, float]:
    s = sorted(vals)
    n = len(s)
    if n == 0:
        return {"mean": 0.0, "p50": 0.0, "p95": 0.0, "min": 0.0, "max": 0.0}
    return {
        "mean": round(sum(s) / n, 3),
        "p50": round(s[n // 2], 3),
        "p95": round(s[min(n - 1, int(0.95 * n))], 3),
        "min": round(s[0], 3),
        "max": round(s[-1], 3),
    }


def run_pve_monte_carlo(bundle: TableBundle, rng: random.Random, n_battles: int = 5000) -> dict[str, Any]:
    """Run n_battles PvE Monte Carlo encounters across dungeons, player levels, and FestivalBeast."""
    scenarios = [
        # Classic / Wild trash dungeons
        {"label": "D1_Lv1_Solo_Trash(M1,M2)", "dungeon_id": 1, "level": 1, "enhance": 0, "party": 1, "kind": "trash"},
        {"label": "D4_Lv10_Solo_Capture(M1,M2)", "dungeon_id": 4, "level": 10, "enhance": 3, "party": 1, "kind": "trash"},
        {"label": "D2_Lv25_Solo_Mid(M6,M7)", "dungeon_id": 2, "level": 25, "enhance": 5, "party": 1, "kind": "trash"},
        {"label": "D3_Lv45_3Man_Boss(M11,12,16)", "dungeon_id": 3, "level": 45, "enhance": 8, "party": 3, "kind": "elite"},
        {"label": "D3_Lv85_Solo_Overgeared(M11,12,16)", "dungeon_id": 3, "level": 85, "enhance": 10, "party": 1, "kind": "trash"},
        {"label": "D202_Lv15_Wild_T1(M201-203)", "dungeon_id": 202, "level": 15, "enhance": 3, "party": 1, "kind": "trash"},
        {"label": "D215_Lv40_Wild_T2(M217-219)", "dungeon_id": 215, "level": 40, "enhance": 6, "party": 1, "kind": "trash"},
        # Boss Trials Normal & Hard across classes/party sizes
        {"label": "BT101_NormalRejuv_Lv30_Solo", "dungeon_id": 101, "level": 30, "enhance": 6, "party": 1, "kind": "boss_normal"},
        {"label": "BT101_NormalRejuv_Lv30_3Man", "dungeon_id": 101, "level": 30, "enhance": 6, "party": 3, "kind": "boss_normal"},
        {"label": "BT102_HardRejuv_Lv60_3Man", "dungeon_id": 102, "level": 60, "enhance": 10, "party": 3, "kind": "boss_hard"},
        {"label": "BT103_NormalStance_Lv45_3Man", "dungeon_id": 103, "level": 45, "enhance": 8, "party": 3, "kind": "boss_normal"},
        {"label": "BT104_HardStance_Lv85_3Man", "dungeon_id": 104, "level": 85, "enhance": 10, "party": 3, "kind": "boss_hard"},
        {"label": "BT106_HardBarrier_Lv85_3Man", "dungeon_id": 106, "level": 85, "enhance": 10, "party": 3, "kind": "boss_hard"},
        {"label": "BT108_HardVenom_Lv85_3Man", "dungeon_id": 108, "level": 85, "enhance": 10, "party": 3, "kind": "boss_hard"},
        {"label": "BT112_DualGuard_Lv85_5Man", "dungeon_id": 112, "level": 85, "enhance": 10, "party": 5, "kind": "boss_hard"},
        {"label": "BT113_WildWind_Lv60_3Man", "dungeon_id": 113, "level": 60, "enhance": 8, "party": 3, "kind": "boss_normal"},
        {"label": "BT114_WildBell_Lv60_3Man", "dungeon_id": 114, "level": 60, "enhance": 8, "party": 3, "kind": "boss_normal"},
        {"label": "BT115_WildTide_Lv60_3Man", "dungeon_id": 115, "level": 60, "enhance": 8, "party": 3, "kind": "boss_normal"},
    ]
    per_sc = max(1, n_battles // len(scenarios))
    results: list[dict[str, Any]] = []
    total_run = 0

    for sc in scenarios:
        wins = 0
        turns: list[float] = []
        win_turns: list[float] = []
        rem_hps: list[float] = []
        for i in range(per_sc):
            cls_seq = [1, 2, 4, 3, 1]
            party_actors: list[CombatActor] = []
            for p_idx in range(sc["party"]):
                cid = cls_seq[p_idx % len(cls_seq)] if sc["party"] > 1 else (1 + (i % 4))
                # Use class 1/2/4 mainly for solo, full comp for 3/5 man
                if sc["party"] == 1 and cid == 3:
                    cid = 1  # Healer solo fights slower; also test separately below!
                p = build_player_actor(
                    bundle,
                    actor_id=1 + p_idx * 10,
                    team=0,
                    class_id=cid,
                    level=sc["level"],
                    enhance_level=sc["enhance"],
                    archetype="healer" if cid == 3 else "burst",
                )
                pet = build_pet_actor(bundle, actor_id=2 + p_idx * 10, team=0, owner_id=p.actor_id, pet_id=18 if cid != 2 else 6, owner_level=sc["level"])
                party_actors.extend([p, pet])
            monsters, meta = build_dungeon_monsters(bundle, sc["dungeon_id"], party_size=sc["party"], ref_level=sc["level"])
            res = simulate_battle(bundle, party_actors, monsters, rng, is_pvp=False, max_rounds=meta["round_limit"], boss_meta=meta)
            total_run += 1
            turns.append(float(res["rounds"]))
            rem_hps.append(float(res["a_hp_pct"]))
            if res["winner"] == "A":
                wins += 1
                win_turns.append(float(res["rounds"]))

        t_stats = _pct_stats(turns)
        win_rate = round(wins / per_sc, 4)
        mean_ttk = t_stats["mean"]
        anomaly = None
        if sc["kind"] == "trash":
            if mean_ttk < 1.5:
                anomaly = f"OVERKILL_ONE_ROUND (mean TTK {mean_ttk} < 1.5T target)"
            elif mean_ttk > 3.0 or win_rate < 0.90:
                anomaly = f"TRASH_TOO_SLOW_OR_LETHAL (TTK={mean_ttk}, win={win_rate})"
        elif "boss" in sc["kind"]:
            if mean_ttk < 2.0:
                anomaly = f"BOSS_TRIVIAL_MELT (mean TTK {mean_ttk} < 2.0T)"
            elif win_rate < 0.70 and sc["kind"] == "boss_normal":
                anomaly = f"NORMAL_BOSS_TOO_HARD (win={win_rate})"
            elif win_rate < 0.45 and sc["kind"] == "boss_hard":
                anomaly = f"HARD_BOSS_WALL (win={win_rate})"

        results.append({
            "label": sc["label"],
            "dungeon_id": sc["dungeon_id"],
            "kind": sc["kind"],
            "player_level": sc["level"],
            "party_size": sc["party"],
            "trials": per_sc,
            "win_rate": win_rate,
            "ttk": t_stats,
            "mean_party_hp_pct": round(sum(rem_hps) / len(rem_hps), 3),
            "anomaly": anomaly,
        })

    # FestivalBeast Tiers 1..8 check (each tested at its tier midpoint level)
    fb_results: list[dict[str, Any]] = []
    for fbrow in bundle.rows("FestivalBeastTier"):
        min_lv = int(fbrow["min_level"])
        max_lv = int(fbrow["max_level"])
        test_lv = min(85, (min_lv + max_lv) // 2)  # Capped at player max level 85!
        enh = min(10, max(0, (test_lv // 10) + 1))
        wins = 0
        fb_turns: list[float] = []
        for i in range(60):
            p = build_player_actor(bundle, actor_id=1, team=0, class_id=1 + (i % 3 == 1), level=test_lv, enhance_level=enh)
            pet = build_pet_actor(bundle, actor_id=2, team=0, owner_id=1, pet_id=18, owner_level=test_lv)
            boss = CombatActor(
                actor_id=900,
                name=f"FestivalBeast_T{fbrow['id']}",
                team=1,
                actor_type="monster",
                level=test_lv,
                max_hp=int(fbrow["boss_health"]),
                hp=int(fbrow["boss_health"]),
                max_mp=9999,
                mp=9999,
                phys_atk=int(fbrow["boss_physical_attack"]),
                mag_atk=0,
                defense=int(fbrow["boss_defense"]),
                armor=0,
                strength=0,
                speed=int(fbrow["boss_speed"]),
                crit_chance=0,
                mag_crit_chance=0,
                resist_pct=int(fbrow["boss_resistance"]),
                is_boss=True,
                monster_table_id=108,
            )
            res = simulate_battle(bundle, [p, pet], [boss], rng, is_pvp=False, max_rounds=12)
            total_run += 1
            fb_turns.append(float(res["rounds"]))
            if res["winner"] == "A":
                wins += 1
        fb_results.append({
            "tier_id": int(fbrow["id"]),
            "level_range": f"{min_lv}-{max_lv}",
            "tested_player_level": test_lv,
            "win_rate": round(wins / 60, 4),
            "mean_ttk": round(sum(fb_turns) / len(fb_turns), 2),
        })

    # Also test Class 1..4 solo PvE speed on Lv 30 D2 (M6, M7)
    class_pve: dict[int, dict[str, Any]] = {}
    for cid in (1, 2, 3, 4):
        c_wins = 0
        c_turns: list[float] = []
        for _ in range(100):
            p = build_player_actor(bundle, 1, 0, cid, level=30, enhance_level=6, archetype="healer" if cid == 3 else "burst")
            pet = build_pet_actor(bundle, 2, 0, 1, pet_id=18 if cid != 2 else 6, owner_level=30)
            ms, meta = build_dungeon_monsters(bundle, 2, party_size=1, ref_level=30)
            res = simulate_battle(bundle, [p, pet], ms, rng, is_pvp=False, max_rounds=20)
            total_run += 1
            c_turns.append(float(res["rounds"]))
            if res["winner"] == "A":
                c_wins += 1
        class_pve[cid] = {"win_rate": round(c_wins / 100, 4), "mean_ttk": round(sum(c_turns) / len(c_turns), 2)}

    return {
        "total_pve_battles": total_run,
        "scenarios": results,
        "festival_beast_tiers": fb_results,
        "class_solo_d2_lv30": class_pve,
    }


def _run_matrix_matchups(
    names: list[str],
    builder_fn,
    bundle: TableBundle,
    rng: random.Random,
    battles_per_pair: int,
    max_rounds: int = 20,
) -> dict[str, Any]:
    n = len(names)
    wins = [[0] * n for _ in range(n)]
    rounds_sum = 0
    total = 0
    for i in range(n):
        for j in range(n):
            if i == j:
                continue
            for k in range(battles_per_pair):
                # Alternate first-mover symmetry cleanly (speed breaks ties stochastically)
                ta = builder_fn(i, team=0, base_id=100)
                tb = builder_fn(j, team=1, base_id=500)
                res = simulate_battle(bundle, ta, tb, rng, is_pvp=True, max_rounds=max_rounds)
                total += 1
                rounds_sum += res["rounds"]
                if res["winner"] == "A":
                    wins[i][j] += 1
                elif res["winner"] == "DRAW":
                    wins[i][j] += 0.5
    matrix: dict[str, dict[str, float]] = {}
    overall: dict[str, float] = {}
    for i, ni in enumerate(names):
        row = {}
        tot_w = 0.0
        tot_g = 0
        for j, nj in enumerate(names):
            if i == j:
                row[nj] = 0.500
            else:
                wr = wins[i][j] / battles_per_pair
                row[nj] = round(wr, 4)
                tot_w += wins[i][j]
                tot_g += battles_per_pair
        matrix[ni] = row
        overall[ni] = round(tot_w / max(1, tot_g), 4)
    vals = list(overall.values())
    spread = round(max(vals) - min(vals), 4) if vals else 0.0
    return {
        "battles": total,
        "mean_rounds": round(rounds_sum / max(1, total), 2),
        "matrix": matrix,
        "overall_win_rate": overall,
        "win_rate_spread": spread,
        "exceeds_8pct_gate": spread > 0.08,
    }


def run_pvp_monte_carlo(bundle: TableBundle, rng: random.Random, n_battles: int = 5000) -> dict[str, Any]:
    """Run >= 5,000 PvP battles across Ranked Presets, Class Skill Arena, Scroll Meta Builds, and +10 vs +15."""
    total = 0

    # 1. Ranked Preset 1v1 + Pet (Lv 30 fair)
    ranked_combos = [(101, 201), (102, 202), (103, 203)]
    ranked_names = ["101破阵+201破甲", "102控场+202灵咒", "103守心+203护主"]
    bpp_1 = max(120, (n_battles // 4) // 6)
    ranked_1v1 = _run_matrix_matchups(
        ranked_names,
        lambda idx, team, base_id: build_ranked_preset_actors(bundle, ranked_combos[idx][0], ranked_combos[idx][1], team, base_id, 30),
        bundle,
        rng,
        battles_per_pair=bpp_1,
    )
    total += ranked_1v1["battles"]

    # 2. Class Arena 4x4 (Lv 60 standard +10 gear, Class skills + Pet)
    class_names = ["破军(物理/金)", "玄霄(法群/火)", "丹心(治疗/木)", "逐风(高速/风)"]
    bpp_2 = max(100, (n_battles // 3) // 12)

    def build_class_team(idx: int, team: int, base_id: int) -> list[CombatActor]:
        cid = idx + 1
        p = build_player_actor(
            bundle, base_id, team, cid, level=60, enhance_level=10,
            archetype="healer" if cid == 3 else "burst",
        )
        pet_id = 18 if cid in (1, 4) else (6 if cid == 2 else 12)
        pet_skills = [10002, 13005] if cid in (1, 4) else ([10006, 13006] if cid == 2 else [10010, 11006])
        pet = build_pet_actor(bundle, base_id + 1, team, base_id, pet_id, 60, skill_ids=pet_skills)
        return [p, pet]

    class_1v1_lv60 = _run_matrix_matchups(class_names, build_class_team, bundle, rng, battles_per_pair=bpp_2)
    total += class_1v1_lv60["battles"]

    # 2b. Also run 3v3 Class Squads at Lv 60 (to properly evaluate healer Class 3 丹心 in party format!)
    squad_defs = [
        ("双破军+丹心", [1, 1, 3]),
        ("破军+玄霄+丹心", [1, 2, 3]),
        ("双玄霄+丹心", [2, 2, 3]),
        ("逐风+破军+丹心", [4, 1, 3]),
        ("纯攻速三核(破+玄+风)", [1, 2, 4]),
    ]
    squad_names = [s[0] for s in squad_defs]

    def build_class_squad(idx: int, team: int, base_id: int) -> list[CombatActor]:
        team_list: list[CombatActor] = []
        for s_i, cid in enumerate(squad_defs[idx][1]):
            uid = base_id + s_i * 2
            p = build_player_actor(
                bundle, uid, team, cid, level=60, enhance_level=10,
                archetype="healer" if cid == 3 else "burst",
            )
            pet_id = 18 if cid in (1, 4) else (6 if cid == 2 else 12)
            pet = build_pet_actor(bundle, uid + 1, team, uid, pet_id, 60)
            team_list.extend([p, pet])
        return team_list

    class_3v3_lv60 = _run_matrix_matchups(squad_names, build_class_squad, bundle, rng, battles_per_pair=max(30, bpp_2 // 2))
    total += class_3v3_lv60["battles"]

    # 3. Scroll Meta 3v3 Archetypes at Lv 85 +10
    scroll_archetypes = [
        ("物理爆发核(天崩+断盾+愈战)", 1, [10002, 10039, 16001, 12020, 12102], "burst", 1),
        ("法术群爆核(归墟+紫霄+深谋)", 2, [10006, 10008, 10034, 12021, 12101], "burst", 5),
        ("极致蓄力核(蓄锋+寻隙+断盾)", 1, [10115, 10111, 16001, 12024], "burst", 1),
        ("全封控场队(封灵+混乱+冰封)", 4, [10020, 10023, 10038, 10033], "control", 3),
        ("毒火引爆队(蚀骨+焚心+毒火)", 2, [10019, 10030, 10031, 12025], "burst", 5),
        ("守心净阵队(净心+青莲+生生+映法)", 3, [14102, 10010, 10026, 10041], "healer", 2),
        ("季节免费印(合纵+玄脉4技)", 1, [15101, 15103, 10033, 16011], "tactician", 4),
    ]
    scroll_names = [s[0] for s in scroll_archetypes]
    bpp_3 = max(40, (n_battles // 3) // (len(scroll_names) * (len(scroll_names) - 1)))

    def build_scroll_3v3(idx: int, team: int, base_id: int) -> list[CombatActor]:
        _, lead_cls, sids, arch, form_id = scroll_archetypes[idx]
        # Build 3v3 composition: 1 lead archetype + 1 off-DPS + 1 support/healer (with their pets)
        p1 = build_player_actor(bundle, base_id, team, lead_cls, 85, enhance_level=10, skills=sids, formation_id=form_id, archetype=arch)
        p2 = build_player_actor(bundle, base_id + 2, team, 1 if lead_cls != 1 else 2, 85, enhance_level=10, skills=[10002, 10034, 10025, 12020] if lead_cls != 1 else [10006, 10019, 10031, 12021], formation_id=form_id, archetype="burst")
        p3 = build_player_actor(bundle, base_id + 4, team, 3, 85, enhance_level=10, skills=[10010, 10033, 10040, 10026], formation_id=form_id, archetype="healer")
        pet1 = build_pet_actor(bundle, base_id + 1, team, base_id, 18, 85, skill_ids=[10002, 13005])
        pet2 = build_pet_actor(bundle, base_id + 3, team, base_id + 2, 6, 85, skill_ids=[10006, 13006])
        pet3 = build_pet_actor(bundle, base_id + 5, team, base_id + 4, 12, 85, skill_ids=[10010, 11006])
        return [p1, pet1, p2, pet2, p3, pet3]

    scroll_3v3_lv85 = _run_matrix_matchups(scroll_names, build_scroll_3v3, bundle, rng, battles_per_pair=bpp_3)
    total += scroll_3v3_lv85["battles"]

    # 4. +10 F2P vs +15 Heavy Investor Fairness Check & Brainless Spam Check
    enh_trials = max(400, n_battles - total)
    half = enh_trials // 2
    p15_wins = 0.0
    for i in range(half):
        cid = 1 + (i % 4)
        a = [
            build_player_actor(bundle, 100, 0, cid, 85, enhance_level=15, archetype="healer" if cid == 3 else "burst"),
            build_pet_actor(bundle, 101, 0, 100, 18, 85),
        ]
        b = [
            build_player_actor(bundle, 200, 1, cid, 85, enhance_level=10, archetype="healer" if cid == 3 else "burst"),
            build_pet_actor(bundle, 201, 1, 200, 18, 85),
        ]
        res = simulate_battle(bundle, a, b, rng, is_pvp=True)
        total += 1
        p15_wins += 1.0 if res["winner"] == "A" else (0.5 if res["winner"] == "DRAW" else 0.0)

    # Degenerate brainless spam check: Skill 10039 天崩裂岳 spam vs Balanced Purify+Break tactic
    spam_wins = 0.0
    spam_trials = max(100, enh_trials - half)
    for _ in range(spam_trials):
        spammer = [
            build_player_actor(bundle, 100, 0, 1, 85, enhance_level=10, skills=[10039, 10002, 12001, 12102], spam_skill_id=10039),
            build_pet_actor(bundle, 101, 0, 100, 18, 85),
        ]
        tactician = [
            build_player_actor(bundle, 200, 1, 1, 85, enhance_level=10, skills=[10002, 10034, 16005, 16007, 12023], archetype="tactician"),
            build_pet_actor(bundle, 201, 1, 200, 12, 85, skill_ids=[10014, 11006]),
        ]
        res = simulate_battle(bundle, spammer, tactician, rng, is_pvp=True)
        total += 1
        spam_wins += 1.0 if res["winner"] == "A" else (0.5 if res["winner"] == "DRAW" else 0.0)

    return {
        "total_pvp_battles": total,
        "ranked_preset_1v1_lv30": ranked_1v1,
        "class_arena_1v1_lv60": class_1v1_lv60,
        "class_squad_3v3_lv60": class_3v3_lv60,
        "scroll_meta_3v3_lv85": scroll_3v3_lv85,
        "fairness_plus15_vs_plus10_lv85": {
            "trials": half,
            "plus15_win_rate": round(p15_wins / max(1, half), 4),
            "win_advantage_over_50pct": round(abs(p15_wins / max(1, half) - 0.5), 4),
        },
        "degenerate_spam_10039_vs_tactician": {
            "trials": spam_trials,
            "spammer_win_rate": round(spam_wins / max(1, spam_trials), 4),
        },
    }
