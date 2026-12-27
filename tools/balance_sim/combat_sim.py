"""万局数值仿真的场景层:按表建人物、宝宝、怪物,给出仿真玩家的选招策略,批量跑对局。

结算规则全部在 battle_engine.py(C++ TurnBattleEngine 的镜像)里,这里不写任何伤害、状态或回合公式。
"""

from __future__ import annotations

from collections import defaultdict
from functools import partial
import math
import random
from typing import Any

from .battle_engine import (
    BOSS_TRIAL_KINDS,
    DEFAULT_CLASS_WUXING,
    K_DEFAULT_MAX_ROUNDS,
    K_POLARITY_MAX_ROUNDS,
    K_RANKED_MAX_ROUNDS,
    K_ROUND_SECONDS,
    MAGIC,
    PHYSICAL,
    TEAM_ALLY,
    TEAM_ENEMY,
    TEAM_SELF,
    WUXING_STANCES,
    Action,
    Battle,
    CombatActor,
    Op,
    StateKind,
    entry_scale_bp,
    is_active_skill,
)
from .xlsx_loader import TableBundle

K_MAX_LEVEL = 85
K_APTITUDE_BASE = 10000
K_MAX_SCALED_PVE_MONSTERS = 10  # kMaxScaledPveMonsterCount
K_PET_POOL_ID = 4  # AttributePool 里 owner_type=1 的宝宝池
K_PET_PLAN_PHYSICAL = 4  # AttributeAutoPlan 宝宝池物理方案(力量 3 : 体质 2 : 敏捷 1)


K_TASK_BATTLES = 40  # 一个并行任务最多打几局

_worker_bundle: TableBundle | None = None


def init_worker(bundle: TableBundle) -> None:
    """进程池的初始化函数:每个工作进程收一次表。"""
    global _worker_bundle
    _worker_bundle = bundle


def _call_in_worker(fn: Any, args: tuple[Any, ...]) -> Any:
    return fn(_worker_bundle, *args)


def run_tasks(bundle: TableBundle, pool: Any, fn: Any, tasks: list[tuple[Any, ...]]) -> list[Any]:
    """按任务顺序返回 fn(bundle, *task);pool 为 None 时在本进程里依次跑,否则交给用 init_worker 建的进程池。

    每个任务自己用种子建随机数流,结果只由种子和表决定,与进程数、调度先后无关(第四轮)。
    fn 与任务参数要能被 pickle:用模块顶层函数,不用闭包。
    """
    if pool is None:
        return [fn(bundle, *task) for task in tasks]
    return pool.starmap(_call_in_worker, [(fn, task) for task in tasks], chunksize=1)


def _split_battles(total: int) -> list[int]:
    """把 total 局拆成每份不超过 K_TASK_BATTLES 的若干份。"""
    return [min(K_TASK_BATTLES, total - start) for start in range(0, total, K_TASK_BATTLES)]


def scenario_rng(token: int, label: str) -> random.Random:
    """每个场景一条独立的随机数流,种子是本次运行的令牌加场景名。

    以前全部对局共用一个随机数发生器,前面任何一局变长,后面所有场景抽到的数都会错开,
    前后对照分不清差别来自改动还是噪声(平衡报告「〇之三」第 10 项)。
    """
    return random.Random(f"{token}/{label}")


def jitter_stats(actor: CombatActor, rng: random.Random) -> CombatActor:
    """同职业、同养成的两个人并不完全一样(装备词条、宝石、加点各有出入):速度 ±3%,气血与攻防 ±2%。

    不加这层离散时,镜像对局两边速度逐点相同,阵法的速度加成就成了每回合必定先手(「〇之三」第 2 项)。
    """
    actor.speed = max(1, round(actor.speed * rng.uniform(0.97, 1.03)))
    for field in ("max_hp", "phys_atk", "mag_atk", "defense"):
        value = getattr(actor, field)
        if value > 0:
            setattr(actor, field, max(1, round(value * rng.uniform(0.98, 1.02))))
    actor.hp = actor.max_hp
    return actor


def pet_auto_plan_weights(bundle: TableBundle, pet_row: dict[str, Any]) -> tuple[int, int, int, int]:
    """PetSystem::AutoAllocate 选方案:种类的 auto_plan_id 优先,0 或不是宝宝池的行退回 class_id=0 的宝宝池通用行。"""
    return auto_plan_weights(bundle, int(pet_row.get("auto_plan_id", 0) or 0))


def auto_plan_weights(bundle: TableBundle, plan_id: int) -> tuple[int, int, int, int]:
    """AttributeAutoPlan 宝宝池方案的权重,返回 (体质 401, 灵力 402, 力量 403, 敏捷 404);查不到退回通用行。

    仿真里学了物理技能的宝宝直接指定物理方案,代表玩家照技能手动加点(自动加点只给建议,确认前可改)。
    """
    plan = bundle.get("AttributeAutoPlan", plan_id)
    if plan is None or int(plan.get("pool_id", 0) or 0) != K_PET_POOL_ID:
        plan = next(r for r in bundle.rows("AttributeAutoPlan")
                    if int(r.get("class_id", 0) or 0) == 0 and int(r.get("pool_id", 0) or 0) == K_PET_POOL_ID)
    weights = {401: 0, 402: 0, 403: 0, 404: 0}
    plan_weights = list(plan.get("weight") or [])
    for i, dim in enumerate(plan.get("dimension") or []):
        if int(dim) in weights:
            weights[int(dim)] = int(plan_weights[i]) if i < len(plan_weights) else 1
    return weights[401], weights[402], weights[403], weights[404]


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
    wuxing_element: int = 0,
    yinyang_stance: int = 0,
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
        if is_active_skill(srow):
            # Keep active skills either from configured override or class skills
            if skills is None or sid in extra_skills:
                unlocked_actives.append(sid)
        else:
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
                unlocked_actives.append(sid)  # Keep passive / pursuit / opening skills in the list so init_effect activates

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
        resist_pct=base_res,
        skill_ids=combat_skills,
        skill_ranks=skill_ranks,
        formation_id=formation_id,
        wuxing_element=wuxing_element,
        yinyang_stance=yinyang_stance,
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
    weights: tuple[int, int, int, int] | None = None,  # con(401), spi(402), str(403), agi(404);None = 种类的自动加点方案
    skill_ids: list[int] | None = None,
    entry_ids: list[int] | None = None,
    entry_points: list[int] | None = None,
    pet_tier: int = 1,
    archetype: str = "pet_dps",
) -> CombatActor:
    """Exact mirror of petrules::ComputeDerived + PetTier + PetEntry."""
    prow = bundle.get("Pet", pet_id) or bundle.rows("Pet")[0]
    if weights is None:
        weights = pet_auto_plan_weights(bundle, prow)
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
    """InitMonsters / AppendMonsterActor:怪物只带表里的气血、力量、护甲、抗性、暴击、速度,物攻法攻为 0。"""
    drow = bundle.get("Dungeon", dungeon_id)
    assert drow is not None, f"Missing dungeon {dungeon_id}"
    bt_kind = int(drow.get("boss_trial_kind", 0) or 0)
    difficulty = int(drow.get("difficulty", 0) or 0)
    # 回合上限:round_limit 优先,其次 time_limit(秒)按每回合 6 秒换算,都没有取 300(TurnBattleEngine::Initialize)
    time_limit = int(drow.get("time_limit", 0) or 0)
    round_limit = int(drow.get("round_limit", 0) or 0) or (
        max(1, math.ceil(time_limit / K_ROUND_SECONDS)) if time_limit > 0 else K_DEFAULT_MAX_ROUNDS)
    m_ids = [int(m) for m in (drow.get("monster", []) or []) if m]
    trial = bt_kind in BOSS_TRIAL_KINDS
    if m_ids and not trial and bt_kind != 5:
        # 普通副本每名玩家一组怪,循环补满,全场最多 10 只
        count = min(party_size * min(len(m_ids), K_MAX_SCALED_PVE_MONSTERS), K_MAX_SCALED_PVE_MONSTERS)
        m_ids = [m_ids[i % len(m_ids)] for i in range(count)]
    if trial:
        # 首领试炼精简精英阵:单卫战阵 2 人起加破军卫、4 人起加鼓噪卫;双卫同阵 3 人起加破军卫
        if bt_kind == 8:
            if party_size >= 3 and bundle.get("Monster", 109):
                m_ids.append(109)
        else:
            if party_size >= 2 and bundle.get("Monster", 109):
                m_ids.append(109)
            if party_size >= 4 and bundle.get("Monster", 110):
                m_ids.append(110)
    hp_scale = max(1, party_size) if trial or bt_kind == 5 else 1
    # 副本开了 scale_by_entry_level 就按入场等级与难度缩放:首领试炼、护卫救援(护卫一起缩放)、野外(第四轮)
    scaled = int(drow.get("scale_by_entry_level", 0) or 0) != 0
    health_bp, strength_bp = entry_scale_bp(ref_level, difficulty >= 2) if scaled else (10000, 10000)
    monsters: list[CombatActor] = []
    for idx, mid in enumerate(m_ids):
        mrow = bundle.get("Monster", mid)
        if not mrow:
            continue
        is_support = mid in (109, 110)
        is_boss = bool(int(mrow.get("is_boss", 0) or 0))
        base_hp = int(mrow.get("health", 0) or 0)
        if bt_kind == 8 and not is_boss and not is_support:
            base_hp = max(1, base_hp * 75 // 100)
        final_hp = base_hp * (max(1, (party_size + 1) // 2) if is_support else hp_scale)
        strength = int(mrow.get("strength", 0) or 0)
        if scaled:
            final_hp = max(1, final_hp * health_bp // 10000)
            strength = max(1, strength * strength_bp // 10000) if strength > 0 else 0
        monsters.append(
            CombatActor(
                actor_id=10000 + idx,
                name=f"M{mid}",
                team=1,
                actor_type="monster",
                level=ref_level,
                max_hp=final_hp,
                hp=final_hp,
                max_mp=0,
                mp=0,
                armor=int(mrow.get("armor", 0) or 0),
                strength=strength,
                speed=int(mrow.get("speed", 0) or 0) or 240,
                crit_chance=int(mrow.get("critchance", 0) or 0),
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


def choose_action(battle: Battle, actor: CombatActor) -> Action | None:
    """仿真玩家与宝宝的选招:救人、复活、解控、上盾、回蓝、控场,再挑预估收益最高的攻击。

    怪物按引擎默认(FillDefaultActions)普攻随机目标;副本智能 AI 不在仿真范围。
    """
    if actor.actor_type == "monster":
        return ("attack", 0, 0)
    enemies = battle.alive_enemies(actor)
    allies = battle.alive_allies(actor)
    if not enemies:
        return ("defend", 0, 0)
    if actor.actor_type == "player":
        for pet in battle.actors:
            if pet.owner_id == actor.actor_id and battle.action_allowed(actor, ("recall", 0, pet.actor_id)):
                return ("recall", 0, pet.actor_id)

    def hp_ratio(unit: CombatActor) -> float:
        return unit.hp / max(1, unit.max_hp)

    lowest_ally = min(allies, key=hp_ratio)
    focus_enemy = min(enemies, key=lambda e: (hp_ratio(e), 0 if e.actor_type == "player" else 1))
    usable = [battle.skills[s] for s in actor.skill_ids
              if s in battle.skills and not battle.skill_blocked(actor, battle.skills[s])]

    def ops(skill: Any) -> set[int]:
        return {battle.buffs[e].op for e in skill.effect if e in battle.buffs}

    def first_cast(skills: list[Any], ally: CombatActor | None = None, enemy: CombatActor | None = None) -> Action | None:
        # 想打的目标不合法(如劝退只能点宝宝)就换同阵营下一个合法目标
        for skill in skills:
            if skill.target_team == TEAM_SELF:
                candidates = [actor]
            elif skill.target_team == TEAM_ALLY:
                candidates = [ally or lowest_ally] + allies
            else:
                candidates = [enemy or focus_enemy] + enemies
            for target in candidates:
                action = ("skill", skill.id, target.actor_id)
                if battle.action_allowed(actor, action):
                    return action
        return None

    if actor.spam_skill_id:
        action = first_cast([s for s in usable if s.id == actor.spam_skill_id], ally=allies[0], enemy=enemies[0])
        if action:
            return action
    fallen = [a for a in battle.actors if a.team == actor.team and a.dead and not a.fled]
    if fallen:
        action = first_cast([s for s in usable if s.allow_dead_target and Op.REVIVE_MARK in ops(s)], ally=fallen[0])
        if action:
            return action
    if hp_ratio(lowest_ally) < 0.65:
        heals = sorted((s for s in usable if s.heals or ops(s) & {Op.HEAL, Op.REVIVE_MARK}),
                       key=lambda s: (s.max_targets, s.heal_multiplier), reverse=True)
        action = first_cast(heals)
        if action:
            return action
    # 被控制的队友谁有净化谁救;只是中毒、灼烧就留给治疗。输出和控制手为解毒花掉一次出手不划算,
    # 不分开的话,人人都能挂灼烧的赛季里控制队整局都在解毒,胜率从五成掉到三成(第四轮)。
    curable = {Op.CONTROL, Op.PERIODIC_DAMAGE} if actor.archetype in ("healer", "pet_support") else {Op.CONTROL}
    troubled = [a for a in allies if any(st.spec.op in curable and battle.is_debuff(st) for st in a.states)]
    if troubled:
        action = first_cast([s for s in usable if s.dispel_count > 0 or Op.DISPEL_DEBUFF in ops(s)], ally=troubled[0])
        if action:
            return action
    if hp_ratio(lowest_ally) < 0.85 or battle.round == 1:
        shields = [s for s in usable if ops(s) & {Op.SHIELD, Op.MANA_SHIELD}]
        if shields and (actor.archetype in ("healer", "pet_support", "tactician") or hp_ratio(lowest_ally) < 0.70):
            action = first_cast(shields)
            if action:
                return action
    if actor.max_mp > 0 and actor.mp < actor.max_mp * 0.20:
        action = first_cast([s for s in usable if s.restore_mana_percent > 0 or Op.RESTORE_MANA in ops(s)], ally=actor)
        if action:
            return action
    if actor.archetype == "control" or len(usable) >= 2:
        controls = [s for s in usable if Op.CONTROL in ops(s)]
        free = sorted((e for e in enemies if not any(st.spec.op == Op.CONTROL for st in e.states)),
                      key=lambda e: (0 if e.actor_type == "player" else 1, -(e.phys_atk + e.mag_atk)))
        if controls and free and (actor.archetype == "control" or battle.rng.random() < 0.45):
            action = first_cast(controls, enemy=free[0])
            if action:
                return action
    scored: list[tuple[float, Any]] = []
    for skill in usable:
        specs = [battle.buffs[e] for e in skill.effect if e in battle.buffs]
        targets = min(len(enemies), max(1, battle.subject_max_targets(actor, skill)))
        score = 0.0
        if skill.target_team == TEAM_ENEMY:
            if skill.attack_multiplier > 0:
                attack = actor.phys_atk if skill.damage_type == PHYSICAL else actor.mag_atk
                # 对人战按技能表的对人伤害百分比计分:玩家看得到技能在对人战的实际伤害,不会去放对人战被削弱的招(第四轮)
                pvp = battle.pvp_skill_damage_factor(skill.id)
                score += attack * skill.attack_multiplier * pvp * (1.0 + 0.55 * max(0, targets - 1))
                # 直伤附带的持续伤害与纯持续伤害技能同口径计分;只算直伤时,焚心炎这类「直伤 + 灼烧」排在纯直伤后面,
                # 毒火队的出手顺序会随倍率细微变化来回翻转(第四轮 4.3)。
                score += sum(actor.mag_atk * 0.45 * targets * pvp for spec in specs if spec.op == Op.PERIODIC_DAMAGE)
                detonators = [spec for spec in specs if spec.op == Op.CONSUME_PERIODIC]
                if any(battle.has_tag(e, d.required_tag) and battle.has_tag(e, d.second_required_tag)
                       for d in detonators for e in enemies):
                    score *= 1.45
                if any(spec.op == Op.PREPARE_CAST for spec in specs):
                    score *= 0.80  # 蓄力晚一回合出手
                if skill.initiative > 0:
                    score += 120.0
            else:
                for spec in specs:
                    if spec.op == Op.PERIODIC_DAMAGE:
                        score += actor.mag_atk * 0.45 * targets * battle.pvp_skill_damage_factor(skill.id)
                    elif spec.op in (Op.DISPEL_BUFF, Op.MODIFIER, Op.DRAIN_MANA, Op.RETREAT_PET, Op.COPY_TARGET_SKILL):
                        score += actor.level * 12.0 + 180.0
        else:
            for spec in specs:
                if spec.op == Op.MODIFIER:
                    score += 380.0 if battle.round <= 3 else 180.0
                elif spec.op in (Op.SHARE_DAMAGE, Op.REFLECT_DAMAGE, Op.MIRROR_SKILL, Op.TEMPORARY_HEALTH):
                    score += 240.0
                elif spec.op == Op.REVIVE_MARK and actor.archetype == "healer":
                    score += 320.0
        if score > 80.0:
            scored.append((score, skill))
    scored.sort(key=lambda item: item[0], reverse=True)
    action = first_cast([skill for _, skill in scored])
    if action:
        return action
    if battle.has_state(actor, StateKind.SEAL_PHYSICAL) or battle.physical_forbidden(actor):
        return ("defend", 0, 0)
    target = min(enemies, key=lambda e: (0 if e.actor_type == "player" else 1, e.hp))
    return ("attack", 0, target.actor_id)


def simulate_battle(
    bundle: TableBundle,
    team_a: list[CombatActor],
    team_b: list[CombatActor],
    rng: random.Random,
    is_pvp: bool = True,
    max_rounds: int | None = None,
    boss_meta: dict[str, Any] | None = None,
    polarity: bool = False,
) -> dict[str, Any]:
    """跑一场:人战按正式会武(默认 20 回合,打满判平;polarity 为物法易势,16 回合),打怪默认 300 回合、打满算玩家方输。"""
    if max_rounds is None:
        max_rounds = K_DEFAULT_MAX_ROUNDS if not is_pvp else K_POLARITY_MAX_ROUNDS if polarity else K_RANKED_MAX_ROUNDS
    return Battle(bundle, team_a, team_b, rng, choose_action, is_pvp=is_pvp, max_rounds=max_rounds,
                  boss_meta=boss_meta, polarity=polarity).run()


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


def _run_pve_scenario(bundle: TableBundle, token: int, sc: dict[str, Any], trials: int) -> dict[str, Any]:
    sc_rng = scenario_rng(token, sc["label"])
    wins = 0
    turns: list[float] = []
    win_turns: list[float] = []
    rem_hps: list[float] = []
    for i in range(trials):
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
        res = simulate_battle(bundle, party_actors, monsters, sc_rng, is_pvp=False, max_rounds=meta["round_limit"], boss_meta=meta)
        turns.append(float(res["rounds"]))
        rem_hps.append(float(res["a_hp_pct"]))
        if res["winner"] == "A":
            wins += 1
            win_turns.append(float(res["rounds"]))

    t_stats = _pct_stats(turns)
    win_rate = round(wins / trials, 4)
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

    return {
        "label": sc["label"],
        "dungeon_id": sc["dungeon_id"],
        "kind": sc["kind"],
        "player_level": sc["level"],
        "party_size": sc["party"],
        "trials": trials,
        "win_rate": win_rate,
        "ttk": t_stats,
        "mean_party_hp_pct": round(sum(rem_hps) / len(rem_hps), 3),
        "anomaly": anomaly,
    }


def _run_festival_tier(bundle: TableBundle, token: int, fbrow: dict[str, Any]) -> dict[str, Any]:
    """节日守护兽的一档,用该档等级段中点的玩家打 60 局。"""
    activity = bundle.rows("FestivalBeastActivity")[0]
    festival_meta = {"festival": {
        "lead": int(activity["telegraph_lead_rounds"]), "first": int(activity["first_heavy_round"]),
        "cycle": int(activity["cycle_rounds"]), "heavy_pct": int(activity["heavy_damage_percent"]),
    }}
    min_lv = int(fbrow["min_level"])
    max_lv = int(fbrow["max_level"])
    if min_lv > K_MAX_LEVEL:
        # 档位按玩家等级选(FindTierForLevel),最低等级高于等级上限的档位现在进不去:不跑、不进结论(「〇之三」第 9 项)
        return {
            "tier_id": int(fbrow["id"]),
            "level_range": f"{min_lv}-{max_lv}",
            "reachable": False,
            "trials": 0,
            "note": f"min_level {min_lv} > level cap {K_MAX_LEVEL}",
        }
    test_lv = min(K_MAX_LEVEL, (min_lv + max_lv) // 2)
    enh = min(10, max(0, (test_lv // 10) + 1))
    fb_rng = scenario_rng(token, f"festival_T{fbrow['id']}")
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
            max_mp=0,
            mp=0,
            phys_atk=int(fbrow["boss_physical_attack"]),
            mag_atk=0,
            defense=int(fbrow["boss_defense"]),
            armor=0,
            strength=0,
            speed=int(fbrow["boss_speed"]),
            crit_chance=0,
            resist_pct=int(fbrow["boss_resistance"]),
            is_boss=True,
            monster_table_id=108,
        )
        res = simulate_battle(bundle, [p, pet], [boss], fb_rng, is_pvp=False,
                              max_rounds=int(activity["round_limit"]), boss_meta=festival_meta)
        fb_turns.append(float(res["rounds"]))
        if res["winner"] == "A":
            wins += 1
    return {
        "tier_id": int(fbrow["id"]),
        "level_range": f"{min_lv}-{max_lv}",
        "reachable": True,
        "trials": 60,
        "tested_player_level": test_lv,
        "win_rate": round(wins / 60, 4),
        "mean_ttk": round(sum(fb_turns) / len(fb_turns), 2),
    }


# 四个门派单人都要打得过、又不能一刀秒的副本:(副本, 等级, 强化)。每个副本量适用等级的两头,不能只量一个代表等级——
# 第三轮只按 25～30 级给 2 号副本加血、只按 15 级给野外加血,结果 10 级过不了 2 号副本、1～2 级进野外必败(第四轮)。
# 首领试炼 101 另量 7、9 级:玩家 10 级战力跳一档,怪物在 5～10 级若是一条直线往上长,这几级反而最难。
CLASS_SOLO_CHECKS = [
    (2, 10, 0), (2, 25, 5),
    (202, 1, 0), (202, 15, 3), (202, 85, 10),
    (215, 1, 0), (215, 40, 6), (215, 85, 10),
    (101, 1, 0), (101, 7, 0), (101, 9, 0),
]


def run_class_solo(bundle: TableBundle, token: int, dungeon_id: int, level: int, enhance: int, cid: int,
                   battles: int = 100) -> dict[str, Any]:
    """一个门派带宝宝单人打一个副本。"""
    rng = scenario_rng(token, f"class_solo_{dungeon_id}_{level}_{cid}")
    wins = rounds = 0
    for _ in range(battles):
        p = build_player_actor(bundle, 1, 0, cid, level=level, enhance_level=enhance, archetype="healer" if cid == 3 else "burst")
        pet = build_pet_actor(bundle, 2, 0, 1, pet_id=18 if cid != 2 else 6, owner_level=level)
        ms, meta = build_dungeon_monsters(bundle, dungeon_id, party_size=1, ref_level=level)
        res = simulate_battle(bundle, [p, pet], ms, rng, is_pvp=False, max_rounds=meta["round_limit"], boss_meta=meta)
        rounds += res["rounds"]
        wins += res["winner"] == "A"
    return {"dungeon_id": dungeon_id, "level": level, "class_id": cid,
            "win_rate": round(wins / battles, 4), "mean_ttk": round(rounds / battles, 2)}


PRESET_PAIRS = [(char_preset, pet_preset) for char_preset in (101, 102, 103) for pet_preset in (201, 202, 203)]
RESCUE_FAST_ROUNDS = 6  # 护卫救援「6 回合速援」印(TrialJournalSeal);设计承诺免费预设的任何组合都能拿到


def run_guardian_rescue(bundle: TableBundle, token: int, pairs: list[tuple[int, int]], team_size: int,
                        battles: int = 100) -> dict[str, Any]:
    """一支队伍打护卫救援(副本 109),每人从 pairs 里随机抽一组免费预设;给一组就固定用它。

    这个玩法单人、组队都强制用免费预设开局(match 的 ResolveFreePresetContext、freezeFreePresetFormationContextTx),
    人物恒为 RankedRule.competitive_level 级,和玩家自己的等级、装备无关。第四轮先拿玩家自己的角色标定,
    把首领气血加到九种组合里六种打不过。
    """
    rng = scenario_rng(token, f"guardian_rescue_{team_size}_{pairs}")
    level = int(bundle.rows("RankedRule")[0]["competitive_level"])
    wins = fast_wins = rounds = 0
    for _ in range(battles):
        party: list[CombatActor] = []
        for slot in range(team_size):
            party.extend(build_ranked_preset_actors(bundle, *rng.choice(pairs), 0, 1 + slot * 10, level))
        monsters, meta = build_dungeon_monsters(bundle, 109, party_size=team_size, ref_level=level)
        res = simulate_battle(bundle, party, monsters, rng, is_pvp=False, max_rounds=meta["round_limit"], boss_meta=meta)
        won = res["winner"] == "A"
        wins += won
        fast_wins += won and res["rounds"] <= RESCUE_FAST_ROUNDS
        rounds += res["rounds"]
    return {"presets": "+".join(map(str, pairs[0])) if len(pairs) == 1 else "random", "team_size": team_size,
            "trials": battles, "win_rate": round(wins / battles, 4), "win_rate_within_6_rounds": round(fast_wins / battles, 4),
            "mean_ttk": round(rounds / battles, 2)}


def run_pve_monte_carlo(bundle: TableBundle, rng: random.Random, n_battles: int = 5000, pool: Any = None) -> dict[str, Any]:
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
    token = rng.getrandbits(64)
    per_sc = max(1, n_battles // len(scenarios))
    results = run_tasks(bundle, pool, _run_pve_scenario, [(token, sc, per_sc) for sc in scenarios])
    fb_results = run_tasks(bundle, pool, _run_festival_tier, [(token, fbrow) for fbrow in bundle.rows("FestivalBeastTier")])
    class_solo = run_tasks(bundle, pool, run_class_solo, [(token, *check, cid) for check in CLASS_SOLO_CHECKS for cid in (1, 2, 3, 4)])
    rescue = run_tasks(bundle, pool, run_guardian_rescue,
                       [(token, [pair], 1) for pair in PRESET_PAIRS] + [(token, PRESET_PAIRS, size) for size in (2, 3, 4, 5)])
    return {
        "total_pve_battles": (per_sc * len(scenarios) + sum(row["trials"] for row in fb_results + rescue)
                              + 100 * len(class_solo)),
        "scenarios": results,
        "festival_beast_tiers": fb_results,
        "class_solo": class_solo,
        "guardian_rescue": rescue,
    }


def _team_win_share(res: dict[str, Any], team: int) -> float:
    """本局记给 team 边(0 = A, 1 = B)的胜场:赢 1、平 0.5、输 0。"""
    if res["winner"] == "DRAW":
        return 0.5
    return 1.0 if res["winner"] == ("A" if team == 0 else "B") else 0.0


def _play_matchup_task(
    bundle: TableBundle, builder: Any, i: int, j: int, loadout: int, battles: int, max_rounds: int, seed: str,
) -> tuple[float, int, list[tuple[int, int, float]]]:
    """有序对 (i, j) 的一段对局,i 在 A 边:返回 A 边胜场、回合数合计,以及每局的 (A 边阵法, B 边阵法, A 边得分)。"""
    rng = random.Random(seed)
    a_won = 0.0
    rounds = 0
    formations: list[tuple[int, int, float]] = []
    for _ in range(battles):
        ta = [jitter_stats(a, rng) for a in builder(bundle, i, 0, 100, rng, loadout)]
        tb = [jitter_stats(a, rng) for a in builder(bundle, j, 1, 500, rng, loadout)]
        res = simulate_battle(bundle, ta, tb, rng, is_pvp=True, max_rounds=max_rounds)
        share = _team_win_share(res, 0)
        a_won += share
        rounds += res["rounds"]
        formations.append((ta[0].formation_id, tb[0].formation_id, share))
    return a_won, rounds, formations


def _run_matrix_matchups(
    names: list[str],
    builder: Any,
    bundle: TableBundle,
    seed: str,
    battles_per_pair: int,
    max_rounds: int = 20,
    school_groups: dict[str, list[list[str]]] | None = None,
    formation_names: dict[int, str] | None = None,
    loadouts: tuple[str, ...] = ("",),
    pairs: list[tuple[int, int]] | None = None,
    pool: Any = None,
) -> dict[str, Any]:
    """每个有序对 (i, j) 打 battles_per_pair 局,i 在 A 边;两边单位都加 jitter_stats 的属性离散。

    builder(bundle, 条目, 边, 起始实体号, 随机数, 配装档) 造一队,要能被 pickle(模块顶层函数或它的 partial)。
    pairs 不给时所有条目两两互打;给了就只打这些有序对,两个方向都要列。

    矩阵格子是 i 作 A 边打 j 的胜率。综合胜率按双向算:i 作 A 边的胜场加上 (j, i) 那组里 i 作 B 边的胜场,
    除以两边总局数。以前只算 A 边,同样的局数只用了一半样本,还混进了 A、B 边的先后偏差(「〇之三」第 10 项)。

    school_groups 按质量门禁四的原意判 8% 线:组名 → 每个条目所含的流派(门派、预设或流派队)。
    一个流派的胜率 = 含它的全部条目的双向胜场之和 / 局数之和;同一条目里出现两次只算一次。
    给了 school_groups 时,exceeds_8pct_gate 按各组流派极差的最大值判,组合层面的极差只作参考(第四轮)。

    formation_names 给了时(造队函数每局给每队随机摆一种阵法),多一组「阵法」,和流派用同一条线:
    一种阵法的胜率 = 摆它的一方的胜场 / 局数,双方摆同一种阵法的局不算。

    loadouts 是双方共用的配装档(如「不带通用开场 / 三开场齐备」),每个有序对的局数平均分给各档;
    多于一档时另给 by_loadout,列出每一档单独的流派胜率与极差。
    """
    pairs = pairs or [(i, j) for i in range(len(names)) for j in range(len(names)) if i != j]
    assert battles_per_pair % len(loadouts) == 0, "battles_per_pair must split evenly across loadouts"
    tasks = [(builder, i, j, v, battles, max_rounds, f"{seed}/{i}/{j}/{v}/{k}")
             for i, j in pairs for v in range(len(loadouts))
             for k, battles in enumerate(_split_battles(battles_per_pair // len(loadouts)))]
    cells: dict[tuple[int, int, int], list[float]] = defaultdict(lambda: [0.0, 0])  # (配装档, i, j) → [A 边胜场, 局数]
    formation_won: dict[int, float] = defaultdict(float)
    formation_played: dict[int, int] = defaultdict(int)
    rounds_sum = 0
    for task, (a_won, rounds, formations) in zip(tasks, run_tasks(bundle, pool, _play_matchup_task, tasks), strict=True):
        _, i, j, v, battles, *_ = task
        cells[v, i, j][0] += a_won
        cells[v, i, j][1] += battles
        rounds_sum += rounds
        for form_a, form_b, share in formations:
            if form_a != form_b:
                for form, won in ((form_a, share), (form_b, 1.0 - share)):
                    formation_won[form] += won
                    formation_played[form] += 1

    def rates(schools: list[list[str]], loadout: int | None = None) -> tuple[dict[str, float], int]:
        """每个流派的双向综合胜率,以及出场最少的流派的局数。"""
        won: dict[str, float] = defaultdict(float)
        played: dict[str, int] = defaultdict(int)
        for (v, i, j), (a_won, battles) in cells.items():
            if loadout is not None and v != loadout:
                continue
            for entry, share in ((i, a_won), (j, battles - a_won)):
                for school in set(schools[entry]):
                    won[school] += share
                    played[school] += battles
        return {k: round(won[k] / played[k], 4) for k in sorted(played)}, min(played.values())

    def spread(values: dict[str, float]) -> float:
        return round(max(values.values()) - min(values.values()), 4)

    def stderr(battles: int) -> float:
        """单个综合胜率的抽样标准差上限(真实胜率 50% 时),判 8% 线前先看它够不够小。"""
        return round(math.sqrt(0.25 / battles), 4)

    overall, games_per_entry = rates([[name] for name in names])
    matrix: dict[str, dict[str, float]] = {name: {name: 0.5} for name in names}
    for i, j in pairs:
        a_won, battles = (sum(cells[v, i, j][part] for v in range(len(loadouts))) for part in (0, 1))
        matrix[names[i]][names[j]] = round(a_won / battles, 4)
    total = len(pairs) * battles_per_pair
    result: dict[str, Any] = {
        "battles": total,
        "mean_rounds": round(rounds_sum / total, 2),
        "matrix": matrix,
        "overall_win_rate": {name: overall[name] for name in names},
        "games_per_entry": games_per_entry,
        "overall_stderr": stderr(games_per_entry),
        "win_rate_spread": spread(overall),
        "exceeds_8pct_gate": spread(overall) > 0.08,
    }
    if school_groups:
        school_rates: dict[str, dict[str, float]] = {}
        school_stderr: dict[str, float] = {}
        for group, schools in school_groups.items():
            assert len(schools) == len(names), group
            school_rates[group], battles = rates(schools)
            school_stderr[group] = stderr(battles)
        if formation_names:
            school_rates["阵法"] = {formation_names[f]: round(formation_won[f] / formation_played[f], 4)
                                  for f in sorted(formation_played)}
            school_stderr["阵法"] = stderr(min(formation_played.values()))
        result["school_win_rate"] = school_rates
        result["school_spread"] = {group: spread(values) for group, values in school_rates.items()}
        result["school_stderr"] = school_stderr
        result["exceeds_8pct_gate"] = max(result["school_spread"].values()) > 0.08
        if len(loadouts) > 1:
            result["by_loadout"] = {}
            for v, loadout in enumerate(loadouts):
                per_group = {group: rates(schools, v) for group, schools in school_groups.items()}
                result["by_loadout"][loadout] = {
                    "school_win_rate": {group: values for group, (values, _) in per_group.items()},
                    "school_spread": {group: spread(values) for group, (values, _) in per_group.items()},
                    "school_stderr": {group: stderr(battles) for group, (_, battles) in per_group.items()},
                }
    return result


PresetPicks = list[tuple[int, int]]  # 一侧每名玩家选的 (人物预设, 宝宝预设)


def _play_mixed_preset_task(
    bundle: TableBundle, chars: tuple[int, ...], pets: tuple[int, ...], team_size: int, polarity: bool, pairs: int, seed: str,
) -> list[tuple[PresetPicks, PresetPicks, float, int]]:
    """抽 pairs 组双方选择,左右互换各打一局:返回每局的 (A 边选择, B 边选择, A 边得分, 回合数)。"""
    rng = random.Random(seed)

    def build(picks: PresetPicks, team: int, base_id: int) -> list[CombatActor]:
        actors: list[CombatActor] = []
        for slot, (char_preset, pet_preset) in enumerate(picks):
            actors.extend(build_ranked_preset_actors(bundle, char_preset, pet_preset, team, base_id + slot * 2, 30))
        return [jitter_stats(a, rng) for a in actors]

    records: list[tuple[PresetPicks, PresetPicks, float, int]] = []
    for _ in range(pairs):
        sides = [[(rng.choice(chars), rng.choice(pets)) for _slot in range(team_size)] for _side in range(2)]
        for left, right in ((sides[0], sides[1]), (sides[1], sides[0])):
            res = simulate_battle(bundle, build(left, 0, 100), build(right, 1, 500), rng, is_pvp=True, polarity=polarity)
            records.append((left, right, _team_win_share(res, 0), res["rounds"]))
    return records


def _run_mixed_preset_teams(
    bundle: TableBundle,
    seed: str,
    preset_names: dict[int, str],
    chars: tuple[int, ...],
    pets: tuple[int, ...],
    team_size: int,
    polarity: bool,
    pairs: int,
    pool: Any = None,
) -> dict[str, Any]:
    """论剑多人局:每侧每名玩家独立均匀地抽人物预设和宝宝预设,同一抽样左右互换各打一局。

    预设胜率 = 含它的那侧胜场按出场人次合计 / 出场人次(一侧两人选同一预设算两人次)。
    标准差按「含该预设的侧数」估:同侧几人次的胜负完全相关,按人次算会偏乐观。
    """
    groups = ("人物预设", "宝宝预设")
    won: dict[str, dict[str, float]] = {g: defaultdict(float) for g in groups}
    played: dict[str, dict[str, int]] = {g: defaultdict(int) for g in groups}
    sides_with: dict[str, dict[str, int]] = {g: defaultdict(int) for g in groups}
    tasks = [(chars, pets, team_size, polarity, count, f"{seed}/{k}") for k, count in enumerate(_split_battles(pairs))]
    records = [record for chunk in run_tasks(bundle, pool, _play_mixed_preset_task, tasks) for record in chunk]
    for left, right, a_share, _rounds in records:
        for picks, share in ((left, a_share), (right, 1.0 - a_share)):
            for index, group in enumerate(groups):
                for pick in picks:
                    won[group][preset_names[pick[index]]] += share
                    played[group][preset_names[pick[index]]] += 1
                for name in {preset_names[pick[index]] for pick in picks}:
                    sides_with[group][name] += 1
    school_rates = {g: {k: round(won[g][k] / played[g][k], 4) for k in sorted(played[g])} for g in groups}
    spreads = {g: round(max(v.values()) - min(v.values()), 4) for g, v in school_rates.items()}
    return {
        "battles": len(records),
        "mean_rounds": round(sum(record[3] for record in records) / len(records), 2),
        "sampling": f"each of {team_size} players per side draws presets independently; mirrored pairs",
        "school_win_rate": school_rates,
        "school_spread": spreads,
        "school_stderr": {g: round(math.sqrt(0.25 / min(sides_with[g].values())), 4) for g in groups},
        # 没有固定组合,组合层面的极差不存在;这里放各组流派极差的最大值,和门禁四同口径
        "win_rate_spread": max(spreads.values()),
        "exceeds_8pct_gate": max(spreads.values()) > 0.08,
    }


def _play_series_task(bundle: TableBundle, battle_fn: Any, first_index: int, battles: int, seed: str) -> float:
    rng = random.Random(seed)
    return sum(battle_fn(bundle, first_index + k, rng) for k in range(battles))


def _series_win_rate(bundle: TableBundle, battle_fn: Any, trials: int, seed: str, pool: Any = None) -> float:
    """同一种对局打 trials 局;battle_fn(bundle, 第几局, 随机数) 返回被考察一方的得分。"""
    tasks = [(battle_fn, k * K_TASK_BATTLES, battles, f"{seed}/{k}") for k, battles in enumerate(_split_battles(trials))]
    return round(sum(run_tasks(bundle, pool, _play_series_task, tasks)) / trials, 4)


# ---------------------------------------------------------------- 论剑预设(30 级)
PRESET_NAMES = {101: "101破阵", 102: "102控场", 103: "103守心", 201: "201破甲", 202: "202灵咒", 203: "203护主"}


def _build_ranked_pair(pairs: list[tuple[int, int]], bundle: TableBundle, idx: int, team: int, base_id: int,
                       rng: random.Random, loadout: int) -> list[CombatActor]:
    return build_ranked_preset_actors(bundle, pairs[idx][0], pairs[idx][1], team, base_id, 30)


def run_ranked_preset_1v1(bundle: TableBundle, token: int, n_battles: int, pool: Any = None) -> dict[str, Any]:
    """论剑免费预设(30 级,人宠两两配对)。

    RankedPreset.min_pvp_team_size 大于 1 的预设(103 守心、203 护主)只在每侧 3 人及以上的对人局开放:
    1V1 矩阵只放其余组合,支援组合在 3V3 的预设队伍里出场。人物预设与宝宝预设在论剑里各选各的,
    所以把可选的两类预设交叉配对,按人物预设、宝宝预设各自合计(门禁四)。
    """
    presets = bundle.by_id("RankedPreset")
    solo = [p for p in PRESET_NAMES if int(presets[p].get("min_pvp_team_size", 0) or 0) <= 1]
    pairs = [(c, p) for c in solo if c < 200 for p in solo if p > 200]
    return _run_matrix_matchups(
        [f"{PRESET_NAMES[c]}+{PRESET_NAMES[p]}" for c, p in pairs], partial(_build_ranked_pair, pairs), bundle,
        f"{token}/ranked_preset_1v1_lv30", max(60, (n_battles // 4) // (len(pairs) * (len(pairs) - 1))),
        school_groups={"人物预设": [[PRESET_NAMES[c]] for c, _ in pairs], "宝宝预设": [[PRESET_NAMES[p]] for _, p in pairs]},
        pool=pool)


def run_ranked_preset_teams(bundle: TableBundle, token: int, key: str, team_size: int, polarity: bool, pairs: int,
                            pool: Any = None) -> dict[str, Any]:
    """免费预设的多人局(30 级):每侧每名玩家和真实对局一样各选各的,人物预设、宝宝预设各自独立均匀地抽(第四轮)。

    以前全队同一套宝宝预设,三只护主宝宝打三只输出宝宝是极端组合,不代表选护主的玩家平时的队伍。
    """
    return _run_mixed_preset_teams(bundle, f"{token}/{key}", PRESET_NAMES, chars=(101, 102, 103), pets=(201, 202, 203),
                                   team_size=team_size, polarity=polarity, pairs=pairs, pool=pool)


# ---------------------------------------------------------------- 门派(60 级 +10)
DUEL_CLASSES = [(1, "破军(物理/金)"), (2, "玄霄(法群/火)"), (4, "逐风(高速/风)")]
# 三个输出门派的出场结构要相同:各有一支双人队、两支搭配队和一支不带治疗的三人队。以前五支队里逐风只进两支,
# 其中一支还是不带治疗的强攻队,门派胜率里混进了阵容优势(第四轮)。
CLASS_SQUADS = [
    ("双破军+丹心", [1, 1, 3]),
    ("双玄霄+丹心", [2, 2, 3]),
    ("双逐风+丹心", [4, 4, 3]),
    ("破军+玄霄+丹心", [1, 2, 3]),
    ("破军+逐风+丹心", [1, 4, 3]),
    ("玄霄+逐风+丹心", [2, 4, 3]),
    ("破军+玄霄+逐风", [1, 2, 4]),
]
CLASS_NAMES = {1: "破军", 2: "玄霄", 3: "丹心", 4: "逐风"}


def _build_class_duelist(bundle: TableBundle, idx: int, team: int, base_id: int, rng: random.Random, loadout: int) -> list[CombatActor]:
    cid = DUEL_CLASSES[idx][0]
    player = build_player_actor(bundle, base_id, team, cid, level=60, enhance_level=10, archetype="burst")
    # 学了物理技能的宝宝按物理方案加点(玩家照技能手动加);法系宝宝用种类的自动加点方案
    if cid == 2:
        pet = build_pet_actor(bundle, base_id + 1, team, base_id, 6, 60, skill_ids=[10006, 13006])
    else:
        pet = build_pet_actor(bundle, base_id + 1, team, base_id, 18, 60, skill_ids=[10002, 13005],
                              weights=auto_plan_weights(bundle, K_PET_PLAN_PHYSICAL))
    return [player, pet]


def run_class_arena_1v1(bundle: TableBundle, token: int, n_battles: int, pool: Any = None) -> dict[str, Any]:
    """门派 1v1(门派技 + 宝宝)。只比三个伤害门派:丹心是治疗门派,单挑结构性弱,
    作为已接受的取舍记在设计文档里,不进 1v1 极差(「〇之三」第 6 项)。
    只有三个门派,对局数少;单局又快,局数取 8 倍,把标准差压到 1 个百分点以内再判 8% 线。
    """
    return _run_matrix_matchups([name for _, name in DUEL_CLASSES], _build_class_duelist, bundle,
                                f"{token}/class_arena_1v1_lv60", 8 * max(100, (n_battles // 3) // 12),
                                school_groups={"门派": [[name] for _, name in DUEL_CLASSES]}, pool=pool)


def _build_class_squad(bundle: TableBundle, idx: int, team: int, base_id: int, rng: random.Random, loadout: int) -> list[CombatActor]:
    # 站位每局随机:大家满血时仿真玩家先打一号位,固定站位等于让某个门派专门挨第一轮集火(第四轮)
    actors: list[CombatActor] = []
    for slot, cid in enumerate(rng.sample(CLASS_SQUADS[idx][1], 3)):
        uid = base_id + slot * 2
        actors.append(build_player_actor(bundle, uid, team, cid, level=60, enhance_level=10,
                                         archetype="healer" if cid == 3 else "burst"))
        actors.append(build_pet_actor(bundle, uid + 1, team, uid, {1: 18, 2: 6, 3: 12, 4: 18}[cid], 60))
    return actors


def run_class_squad_3v3(bundle: TableBundle, token: int, n_battles: int, pool: Any = None) -> dict[str, Any]:
    """门派 3v3:治疗门派在组队里评。局数是原来的 4 倍,配合双向综合胜率判 8% 线(「〇之三」第 10 项)。"""
    return _run_matrix_matchups([name for name, _ in CLASS_SQUADS], _build_class_squad, bundle,
                                f"{token}/class_squad_3v3_lv60", 4 * max(30, max(100, (n_battles // 3) // 12) // 2),
                                school_groups={"门派": [[CLASS_NAMES[c] for c in cids] for _name, cids in CLASS_SQUADS]}, pool=pool)


# ---------------------------------------------------------------- 自由战法 3v3(85 级 +10)
# 组队口径(第四轮),让差距只来自流派打法本身:
# - 每队都是一名物理输出、一名法系输出、一名治疗,领队占掉自己那一格,其余两格由同样的队友补齐,三只宝宝也相同;
# - 领队技能栏 = 招牌技能 + 两本战法,伤害流派再带一个无冷却群攻,守服务端上限(被动 3、追击 1、开场 1);
# - 阵法是全员免费、随时可换的,每队每局随机摆一种,不再按流派固定;
# - 开场绝学对全队生效、一人只能带一招,所以分两档各打一半:只带招牌技,和三人各带一招通用开场(领队自带开场的不换)。
ScrollLead = tuple[str, int, list[int], str]  # (名字, 门派, 技能栏, 打法)
SCROLL_ARCHETYPES: list[ScrollLead] = [
    ("物理爆发核(天崩+断盾+愈战)", 1, [10002, 10039, 16001, 12020, 12102], "burst"),
    ("法术群爆核(归墟+紫霄+深谋)", 2, [10006, 10008, 10034, 12021, 12101], "burst"),
    ("极致蓄力核(蓄锋+寻隙+断盾)", 1, [10115, 10111, 16001, 10002, 12024, 12102], "burst"),
    ("全封控场队(混乱+封灵+冰封)", 4, [10002, 10023, 10020, 10038, 10033, 12102, 12026], "control"),
    ("毒火引爆队(蚀骨+焚心+毒火)", 2, [10006, 10019, 10030, 10031, 12025, 12101], "burst"),
    ("守心净阵队(净心+青莲+生生+映法)", 3, [14102, 10010, 10026, 10041, 12005, 12022], "healer"),
]
_PHYSICAL_MATE = (1, [10002, 10034, 10025, 12020], "burst")
_MAGIC_MATE = (2, [10006, 10019, 10031, 12021], "burst")
_HEALER_MATE = (3, [10010, 10033, 10040, 10026], "healer")
SCROLL_MATES = {1: (_MAGIC_MATE, _HEALER_MATE), 4: (_MAGIC_MATE, _HEALER_MATE),
                2: (_PHYSICAL_MATE, _HEALER_MATE), 3: (_PHYSICAL_MATE, _MAGIC_MATE)}  # 领队门派 → 两名队友
FORMATION_NAMES = {1: "天覆阵", 2: "地载阵", 3: "风扬阵", 4: "云垂阵", 5: "虎翼阵"}
OPENING_LOADOUTS = ("只带招牌技", "三开场齐备")
TEAM_OPENINGS = (14002, 16011, 14101)  # 固阵待敌、合纵星阵、连击破绽:领队、两名队友依次带
K_ABILITY_OPENING = 4  # Skill.ability_kind:开场绝学


def season_attack_skills(bundle: TableBundle, season_id: int) -> dict[int, int]:
    """某一季的免费直伤技:伤害类型 → 技能 id(每季物理、法术各一招)。"""
    return {int(row.get("damage_type") or 0): int(row["id"]) for row in bundle.rows("Skill")
            if int(row.get("season_id") or 0) == season_id and float(row.get("attack_multiplier") or 0)}


def _build_scroll_team(season_id: int, bundle: TableBundle, idx: int, team: int, base_id: int,
                       rng: random.Random, loadout: int) -> list[CombatActor]:
    """season_id:开着哪一季,全队每人都自动会该季的同系免费直伤技;0 = 没有赛季。

    免费技必须全员都带:只给一队的局面真实对局里不存在(第四轮曾这样标定,把法术免费技抬得过高)。
    护盾、治疗类免费技不带:仿真玩家不会挑时机放,量出来的是它的失误,不是技能。
    """
    _, lead_class, lead_skills, lead_style = SCROLL_ARCHETYPES[idx]
    season_attacks = season_attack_skills(bundle, season_id) if season_id else {}
    formation_id = rng.choice(list(FORMATION_NAMES))
    seats = [base_id + seat * 2 for seat in rng.sample(range(3), 3)]  # 站位每局随机,理由同 _build_class_squad
    players: list[CombatActor] = []
    for slot, (cid, skills, style) in enumerate(((lead_class, lead_skills, lead_style), *SCROLL_MATES[lead_class])):
        kit = list(skills)
        if season_attacks:
            kit.append(season_attacks[PHYSICAL if cid in (1, 4) else MAGIC])
        if loadout == 1 and all(int(bundle.by_id("Skill")[s].get("ability_kind") or 0) != K_ABILITY_OPENING for s in kit):
            kit.append(TEAM_OPENINGS[slot])
        players.append(build_player_actor(bundle, seats[slot], team, cid, 85, enhance_level=10, skills=kit,
                                          formation_id=formation_id, wuxing_element=rng.randint(1, 5),
                                          yinyang_stance=rng.choice((1, 2)), archetype=style))
    pets = [
        build_pet_actor(bundle, seats[0] + 1, team, seats[0], 18, 85, skill_ids=[10002, 13005],
                        weights=auto_plan_weights(bundle, K_PET_PLAN_PHYSICAL)),
        build_pet_actor(bundle, seats[1] + 1, team, seats[1], 6, 85, skill_ids=[10006, 13006]),
        build_pet_actor(bundle, seats[2] + 1, team, seats[2], 12, 85, skill_ids=[10010, 11006]),
    ]
    return sorted(players + pets, key=lambda actor: actor.actor_id)


def run_scroll_meta_3v3(bundle: TableBundle, token: int, n_battles: int, pool: Any = None) -> dict[str, Any]:
    """六个固定流派两两互打,没有赛季的环境。"""
    names = [lead[0] for lead in SCROLL_ARCHETYPES]
    return _run_matrix_matchups(names, partial(_build_scroll_team, 0), bundle, f"{token}/scroll_meta_3v3_lv85",
                                8 * max(30, (n_battles // 3) // (len(names) * (len(names) - 1))),
                                school_groups={"流派": [[name] for name in names]}, formation_names=FORMATION_NAMES,
                                loadouts=OPENING_LOADOUTS, pool=pool)


def run_season_environment_3v3(bundle: TableBundle, token: int, n_battles: int, pool: Any = None) -> dict[str, Any]:
    """逐季开放后的六个固定流派:人人都多一招本季免费直伤技,流派之间仍要打得平。没开放的赛季也量,换季时不用再调。"""
    names = [lead[0] for lead in SCROLL_ARCHETYPES]
    battles_per_pair = 2 * max(40, n_battles // 90)  # 两档开场各一半
    by_season = {}
    for season_id in (int(row["id"]) for row in bundle.rows("SeasonRule")):
        played = _run_matrix_matchups(names, partial(_build_scroll_team, season_id), bundle, f"{token}/season_{season_id}_3v3_lv85",
                                      battles_per_pair, school_groups={"流派": [[name] for name in names]},
                                      loadouts=OPENING_LOADOUTS, pool=pool)
        by_season[f"第{season_id}季"] = {
            "battles": played["battles"], "mean_rounds": played["mean_rounds"], "school_win_rate": played["school_win_rate"]["流派"],
            "spread": played["school_spread"]["流派"], "stderr": played["school_stderr"]["流派"]}
    return {
        "battles": sum(season["battles"] for season in by_season.values()),
        "by_season": by_season,
        "school_spread": {"各季流派": max(season["spread"] for season in by_season.values())},
    }


# ---------------------------------------------------------------- 养成公平与打法克制(85 级)
def _fairness_battle(bundle: TableBundle, index: int, rng: random.Random) -> float:
    """同门派镜像,+15 一方(A 边)的得分。"""
    cid = 1 + (index % 4)
    sides = [[jitter_stats(build_player_actor(bundle, base, team, cid, 85, enhance_level=enhance,
                                              archetype="healer" if cid == 3 else "burst"), rng),
              jitter_stats(build_pet_actor(bundle, base + 1, team, base, 18, 85), rng)]
             for team, base, enhance in ((0, 100, 15), (1, 200, 10))]
    return _team_win_share(simulate_battle(bundle, *sides, rng, is_pvp=True), 0)


_SPAM_KIT = [10039, 10002, 12001, 12102]


def _same_build_spam_battle(bundle: TableBundle, index: int, rng: random.Random) -> float:
    """无脑连按 10039:双方同一套构建,一边能按就按,一边按局势选技,A、B 边轮换;返回连按方的得分。

    原来的「伤害养成连按方对防御养成策略方」比的是两套养成,改记为养成克制,不再当连按判据(「〇之三」第 4 项)。
    """
    spam_team = index % 2
    sides = [[jitter_stats(build_player_actor(bundle, base, team, 1, 85, enhance_level=10, skills=_SPAM_KIT,
                                              spam_skill_id=10039 if team == spam_team else 0,
                                              archetype="burst" if team == spam_team else "tactician"), rng),
              jitter_stats(build_pet_actor(bundle, base + 1, team, base, 18, 85), rng)]
             for team, base in ((0, 100), (1, 200))]
    return _team_win_share(simulate_battle(bundle, *sides, rng, is_pvp=True), spam_team)


def _build_counter_battle(bundle: TableBundle, index: int, rng: random.Random) -> float:
    """养成克制:纯伤害构建连按 10039 打纯支援构建,返回伤害构建(A 边)的得分。"""
    spammer = [
        jitter_stats(build_player_actor(bundle, 100, 0, 1, 85, enhance_level=10, skills=_SPAM_KIT, spam_skill_id=10039), rng),
        jitter_stats(build_pet_actor(bundle, 101, 0, 100, 18, 85), rng),
    ]
    tactician = [
        jitter_stats(build_player_actor(bundle, 200, 1, 1, 85, enhance_level=10, skills=[10002, 10034, 16005, 16007, 12023],
                                        archetype="tactician"), rng),
        jitter_stats(build_pet_actor(bundle, 201, 1, 200, 12, 85, skill_ids=[10014, 11006]), rng),
    ]
    return _team_win_share(simulate_battle(bundle, spammer, tactician, rng, is_pvp=True), 0)


WUXING_ELEMENT_NAMES = {1: "1金", 2: "2木", 3: "3水", 4: "4火", 5: "5土"}
WUXING_STANCE_NAMES = {
    (1, 1): "阳金·破障", (1, 2): "阴金·敛锋",
    (2, 1): "阳木·蔓生", (2, 2): "阴木·盘根",
    (3, 1): "阳水·寒潮", (3, 2): "阴水·澄心",
    (4, 1): "阳火·燎原", (4, 2): "阴火·余烬",
    (5, 1): "阳土·裂岳", (5, 2): "阴土·镇岳",
}
WUXING_STANCE_ORDER = tuple(sorted(WUXING_STANCES))


def _play_wuxing_affinity_task(
    bundle: TableBundle, pairs: int, seed: str,
) -> list[tuple[list[tuple[int, int]], list[tuple[int, int]], float, int]]:
    """本命五行 × 阴阳十态 3V3 对抗:每侧三名玩家(物理控场 + 法术毒火 + 治疗护盾)各自独立均匀抽取 10 种五行阴阳姿态,左右镜像互换各打一局。"""
    rng = random.Random(seed)
    squad_template = (
        (4, [10002, 10023, 10020, 12020, 12102], "control"),
        (2, [10006, 10019, 10030, 10031, 12021], "burst"),
        (3, [10010, 10033, 10040, 10026, 16007], "healer"),
    )

    def build_side(picks: list[tuple[int, int]], team: int, base_id: int, form_id: int, seat_perm: list[int]) -> list[CombatActor]:
        seats = [base_id + seat * 2 for seat in seat_perm]
        players: list[CombatActor] = []
        for slot, ((cid, kit, style), (elem, stance)) in enumerate(zip(squad_template, picks, strict=True)):
            players.append(build_player_actor(bundle, seats[slot], team, cid, 85, enhance_level=10, skills=list(kit),
                                              formation_id=form_id, wuxing_element=elem, yinyang_stance=stance,
                                              archetype=style))
        pets = [
            build_pet_actor(bundle, seats[0] + 1, team, seats[0], 18, 85, skill_ids=[10002, 13005],
                            weights=auto_plan_weights(bundle, K_PET_PLAN_PHYSICAL)),
            build_pet_actor(bundle, seats[1] + 1, team, seats[1], 6, 85, skill_ids=[10006, 13006]),
            build_pet_actor(bundle, seats[2] + 1, team, seats[2], 12, 85, skill_ids=[10010, 11006]),
        ]
        return [jitter_stats(a, rng) for a in sorted(players + pets, key=lambda actor: actor.actor_id)]

    records: list[tuple[list[tuple[int, int]], list[tuple[int, int]], float, int]] = []
    for _ in range(pairs):
        picks_0 = [rng.choice(WUXING_STANCE_ORDER) for _ in range(3)]
        picks_1 = [rng.choice(WUXING_STANCE_ORDER) for _ in range(3)]
        forms = (rng.choice(list(FORMATION_NAMES)), rng.choice(list(FORMATION_NAMES)))
        perms = (rng.sample(range(3), 3), rng.sample(range(3), 3))
        for (left, l_form, l_perm), (right, r_form, r_perm) in (
            ((picks_0, forms[0], perms[0]), (picks_1, forms[1], perms[1])),
            ((picks_1, forms[1], perms[1]), (picks_0, forms[0], perms[0])),
        ):
            res = simulate_battle(bundle, build_side(left, 0, 100, l_form, l_perm),
                                  build_side(right, 1, 500, r_form, r_perm), rng, is_pvp=True)
            records.append((left, right, _team_win_share(res, 0), res["rounds"]))
    return records


def run_wuxing_affinity_3v3(bundle: TableBundle, token: int, n_battles: int, pool: Any = None) -> dict[str, Any]:
    """门禁四专项:衡量五系生克双环(5 系)与阴阳攻守拨片(10 态)在 85 级 3V3 下的双向胜率极差(均须 <= 0.08)。"""
    pairs = max(1200, n_battles // 3)
    tasks = [(count, f"{token}/wuxing_affinity_3v3_lv85/{k}") for k, count in enumerate(_split_battles(pairs))]
    records = [rec for chunk in run_tasks(bundle, pool, _play_wuxing_affinity_task, tasks) for rec in chunk]
    groups = ("本命五行", "阴阳十态")
    won: dict[str, dict[str, float]] = {g: defaultdict(float) for g in groups}
    played: dict[str, dict[str, int]] = {g: defaultdict(int) for g in groups}
    sides_with: dict[str, dict[str, int]] = {g: defaultdict(int) for g in groups}
    for left, right, a_share, _rounds in records:
        for picks, share in ((left, a_share), (right, 1.0 - a_share)):
            for elem, stance in picks:
                e_name = WUXING_ELEMENT_NAMES[elem]
                s_name = WUXING_STANCE_NAMES[(elem, stance)]
                won["本命五行"][e_name] += share
                played["本命五行"][e_name] += 1
                won["阴阳十态"][s_name] += share
                played["阴阳十态"][s_name] += 1
            for e_name in {WUXING_ELEMENT_NAMES[e] for e, _ in picks}:
                sides_with["本命五行"][e_name] += 1
            for s_name in {WUXING_STANCE_NAMES[p] for p in picks}:
                sides_with["阴阳十态"][s_name] += 1
    school_rates = {g: {k: round(won[g][k] / played[g][k], 4) for k in sorted(played[g])} for g in groups}
    spreads = {g: round(max(v.values()) - min(v.values()), 4) for g, v in school_rates.items()}
    return {
        "battles": len(records),
        "mean_rounds": round(sum(rec[3] for rec in records) / len(records), 2),
        "school_win_rate": school_rates,
        "school_spread": spreads,
        "school_stderr": {g: round(math.sqrt(0.25 / min(sides_with[g].values())), 4) for g in groups},
        "win_rate_spread": max(spreads.values()),
        "exceeds_8pct_gate": max(spreads.values()) > 0.08,
    }


def run_pvp_monte_carlo(bundle: TableBundle, rng: random.Random, n_battles: int = 5000, pool: Any = None) -> dict[str, Any]:
    """Run the PvP suite: ranked presets, class arena, scroll meta builds, season free kits, wuxing 5x2 affinity, and +10 vs +15 fairness."""
    token = rng.getrandbits(64)
    result: dict[str, Any] = {
        "ranked_preset_1v1_lv30": run_ranked_preset_1v1(bundle, token, n_battles, pool),
        "ranked_preset_3v3_lv30": run_ranked_preset_teams(bundle, token, "ranked_preset_3v3_lv30", 3, False,
                                                          max(500, n_battles // 4), pool),
        # 免费预设真正的主场:轮换玩法「物法易势」,5V5、物势与法势每两回合轮换、16 回合
        "polarity_preset_5v5_lv30": run_ranked_preset_teams(bundle, token, "polarity_preset_5v5_lv30", 5, True,
                                                            max(500, n_battles // 8), pool),
        "class_arena_1v1_lv60": run_class_arena_1v1(bundle, token, n_battles, pool),
        "class_squad_3v3_lv60": run_class_squad_3v3(bundle, token, n_battles, pool),
        "scroll_meta_3v3_lv85": run_scroll_meta_3v3(bundle, token, n_battles, pool),
        "season_environment_3v3_lv85": run_season_environment_3v3(bundle, token, n_battles, pool),
        "wuxing_affinity_3v3_lv85": run_wuxing_affinity_3v3(bundle, token, n_battles, pool),
    }
    total = sum(block["battles"] for block in result.values())
    # +15 对 +10 公平线:8 个百分点的红线要求置信区间明显窄于 ±8pp,2000 局约 ±2.2pp
    fair_trials, spam_trials, counter_trials = 2000, 1000, 400
    plus15 = _series_win_rate(bundle, _fairness_battle, fair_trials, f"{token}/fairness_plus15_vs_plus10_lv85", pool)
    spam = _series_win_rate(bundle, _same_build_spam_battle, spam_trials, f"{token}/degenerate_spam_same_build", pool)
    counter = _series_win_rate(bundle, _build_counter_battle, counter_trials, f"{token}/build_counter_spam_vs_tactician", pool)
    return {
        "total_pvp_battles": total + fair_trials + spam_trials + counter_trials,
        **result,
        "fairness_plus15_vs_plus10_lv85": {
            "trials": fair_trials,
            "plus15_win_rate": plus15,
            "win_advantage_over_50pct": round(abs(plus15 - 0.5), 4),
        },
        "degenerate_spam_10039_vs_tactician": {"method": "same_build", "trials": spam_trials, "spammer_win_rate": spam},
        "build_counter_spam_vs_tactician": {"trials": counter_trials, "damage_build_win_rate": counter},
    }
