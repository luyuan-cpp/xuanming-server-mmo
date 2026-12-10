"""Level 1-85(100) progression slope, stat curves, monster scaling, and +1..+15 cost analysis."""

from __future__ import annotations

import math
import random
from typing import Any

from .combat_sim import build_player_actor, pick_best_equip_tier
from .xlsx_loader import TableBundle


def simulate_enhance_costs(bundle: TableBundle, rng: random.Random, trials: int = 2000) -> dict[str, Any]:
    """Monte Carlo simulation of V1 EquipEnhance (profile=1, +1..+15) per item and 4-item set."""
    rows = {}
    for r in bundle.rows("EquipEnhance"):
        if int(r.get("profile_id", 0) or 0) == 1:
            lvl = int(r.get("level", 0) or r.get("id", 0) or 0)
            rows[lvl] = r

    # Deterministic 1..10 cost (100% rate)
    cost_1_to_10_3002 = sum(int(rows[lv]["material_count"]) for lv in range(1, 11) if lv in rows)

    def roll_stage(level: int) -> tuple[int, int, int]:
        r = rows[level]
        rate = int(r["success_rate"]) / 10000.0
        pity = int(r["pity_limit"] or 0)
        c_3002 = int(r["material_count"] or 0)
        c_3421 = int(r["extra_material_count"] or 0)
        fails = 0
        attempts = 0
        while True:
            attempts += 1
            if (pity > 0 and fails + 1 >= pity) or rng.random() < rate:
                return attempts, attempts * c_3002, attempts * c_3421
            fails += 1

    single_3002: list[int] = []
    single_3421: list[int] = []
    set4_3002: list[int] = []
    set4_3421: list[int] = []
    set4_attempts: list[int] = []

    for _ in range(trials):
        s3002 = 0
        s3421 = 0
        s_att = 0
        for slot in range(4):
            item_3002 = 0
            item_3421 = 0
            for lv in range(11, 16):
                att, u3002, u3421 = roll_stage(lv)
                s_att += att
                item_3002 += u3002
                item_3421 += u3421
            if slot == 0:
                single_3002.append(item_3002)
                single_3421.append(item_3421)
            s3002 += item_3002
            s3421 += item_3421
        set4_3002.append(s3002)
        set4_3421.append(s3421)
        set4_attempts.append(s_att)

    def stats(xs: list[int]) -> dict[str, float]:
        s = sorted(xs)
        n = len(s)
        return {
            "mean": round(sum(s) / n, 1),
            "p50": s[n // 2],
            "p95": s[int(0.95 * (n - 1))],
            "min": s[0],
            "max": s[-1],
        }

    # Also compute analytical expected attempts per +11..+15 stage
    per_level_analytic = {}
    for lv in range(11, 16):
        r = rows[lv]
        p = int(r["success_rate"]) / 10000.0
        pity = int(r["pity_limit"] or 20)
        e_att = sum((1.0 - p) ** k for k in range(pity))
        c_3002 = int(r["material_count"] or 0)
        c_3421 = int(r["extra_material_count"] or 0)
        per_level_analytic[f"+{lv}"] = {
            "rate": p,
            "pity": pity,
            "expected_attempts": round(e_att, 4),
            "single_attempt_cost": {"3002": c_3002, "3421": c_3421, "total": c_3002 + c_3421},
            "expected_cost_1_item": {"3002": round(e_att * c_3002, 1), "3421": round(e_att * c_3421, 1)},
            "worst_pity_cost_1_item": {"3002": pity * c_3002, "3421": pity * c_3421},
        }

    return {
        "trials": trials,
        "plus1_to_10_per_item_guaranteed_3002": cost_1_to_10_3002,
        "plus1_to_10_set4_guaranteed_3002": cost_1_to_10_3002 * 4,
        "per_level_11_to_15": per_level_analytic,
        "plus11_to_15_single_item_mc": {
            "3002": stats(single_3002),
            "3421": stats(single_3421),
        },
        "plus11_to_15_set4_mc": {
            "attempts": stats(set4_attempts),
            "3002": stats(set4_3002),
            "3421": stats(set4_3421),
            "total_materials_mean": round((sum(set4_3002) + sum(set4_3421)) / trials, 1),
            "f2p_weeks_at_150_per_week": round((sum(set4_3002) + sum(set4_3421)) / trials / 150.0, 1),
        },
    }


def analyze_progression(bundle: TableBundle, rng: random.Random) -> dict[str, Any]:
    """Analyze Lv 1-85(100) XP slope, class power progression, monster curve, and skill/enhance costs."""
    lvl_rows = sorted(bundle.rows("PlayerLevelExp"), key=lambda r: int(r["id"]))
    max_table_level = int(lvl_rows[-1]["id"]) if lvl_rows else 0

    exp_curve: list[dict[str, Any]] = []
    xp_breakpoints: list[dict[str, Any]] = []
    prev_total = 0
    prev_delta = 0
    avg_xp_per_battle = 1050.0  # BattleProgressionReward gives 800..1300 XP

    for idx, r in enumerate(lvl_rows):
        lv = int(r["id"])
        tot = int(r["required_total_exp"])
        delta = tot - prev_total if lv > 1 else 0
        pct_jump = ((delta - prev_delta) / prev_delta) if (lv > 2 and prev_delta > 0) else 0.0
        if lv in (1, 2, 5, 10, 11, 20, 30, 31, 40, 50, 60, 61, 70, 80, 81, 85) or abs(pct_jump) > 0.25:
            row_info = {
                "level": lv,
                "total_exp": tot,
                "delta_exp": delta,
                "delta_pct_change": round(pct_jump, 4),
                "battles_at_1050xp": round(delta / avg_xp_per_battle, 2),
            }
            if lv in (1, 10, 20, 30, 40, 50, 60, 70, 80, 85):
                exp_curve.append(row_info)
            if abs(pct_jump) > 0.25:
                xp_breakpoints.append(row_info)
        prev_total = tot
        if lv > 1:
            prev_delta = delta

    # Player combat power scaling across checkpoints Lv 1..85 (Classes 1..4)
    checkpoints = [1, 10, 20, 30, 40, 50, 60, 70, 80, 85]
    class_power_curve: dict[int, list[dict[str, Any]]] = {1: [], 2: [], 3: [], 4: []}
    power_spikes: list[dict[str, Any]] = []
    for cid in (1, 2, 3, 4):
        prev_atk = 0
        for lv in checkpoints:
            enh = 0 if lv < 10 else (4 if lv < 30 else (8 if lv < 60 else 10))
            p = build_player_actor(bundle, 1, 0, cid, level=lv, enhance_level=enh)
            primary_atk = max(p.phys_atk, p.mag_atk)
            # Effective HP assuming Lv factor mitigation baseline
            lf = 360.0 + 120.0 * lv
            mitig = max(0.40, lf / (p.armor + p.defense + lf) * (1.0 - p.resist_pct / 100.0))
            ehp = round(p.max_hp / mitig, 1)
            entry = {
                "level": lv,
                "equip_tier": pick_best_equip_tier(lv),
                "enhance": enh,
                "hp": p.max_hp,
                "mp": p.max_mp,
                "atk": primary_atk,
                "def": p.defense,
                "spd": p.speed,
                "ehp": ehp,
            }
            class_power_curve[cid].append(entry)
            if prev_atk > 0 and cid == 1:
                atk_jump = (primary_atk - prev_atk) / prev_atk
                if atk_jump > 1.2:
                    power_spikes.append({"class_id": cid, "to_level": lv, "atk_jump_ratio": round(atk_jump, 2)})
            prev_atk = primary_atk

    # Monster curve inspection (monotonicity + player stat mismatch)
    monsters_sorted = sorted(bundle.rows("Monster"), key=lambda r: int(r["id"]))
    monster_anomalies: list[dict[str, Any]] = []
    # Check sequential classic monsters 1..16
    classic_ms = [m for m in monsters_sorted if 1 <= int(m["id"]) <= 16]
    prev_m = None
    for m in classic_ms:
        mid = int(m["id"])
        hp = int(m["health"])
        str_v = int(m["strength"])
        arm = int(m["armor"])
        if prev_m is not None:
            pmid = int(prev_m["id"])
            if str_v < int(prev_m["strength"]) or hp < int(prev_m["health"]):
                monster_anomalies.append({
                    "monster_id": mid,
                    "prev_id": pmid,
                    "issue": "NON_MONOTONIC_STAT_REGRESSION",
                    "health": f"{prev_m['health']} -> {hp}",
                    "strength": f"{prev_m['strength']} -> {str_v}",
                })
        prev_m = m

    # Compare highest classic mob (M15/M16) vs Lv 85 player
    m15 = bundle.get("Monster", 15)
    m16 = bundle.get("Monster", 16)
    p85 = build_player_actor(bundle, 1, 0, 1, level=85, enhance_level=10)
    est_hit_on_m15 = round((10.0 * (1 + p85.strength * 0.1) + p85.phys_atk * 1.25) * max(0.4, (360 + 120 * 45) / (m15["armor"] + 360 + 120 * 45) * (1 - m15["resistance"] / 100.0)), 1) if m15 else 0.0

    # Skill upgrade gold cost total per class (ranks 1..10 across 8 class skills)
    skill_gold_by_class: dict[int, int] = {}
    for cid in (1, 2, 3, 4):
        total_g = 0
        for srow in bundle.rows("Skill"):
            if int(srow.get("class_id", 0) or 0) == cid:
                ul = int(srow.get("unlock_level", 1) or 1)
                mr = int(srow.get("max_rank", 10) or 10)
                for rk in range(1, mr):
                    next_r = rk + 1
                    total_g += 100 * (next_r ** 2) + 10 * ul
        skill_gold_by_class[cid] = total_g

    enhance_mc = simulate_enhance_costs(bundle, rng, trials=2000)

    # Check Level 86..100 missing vs 120-cap tables
    fb_max_tier = max(int(r["max_level"]) for r in bundle.rows("FestivalBeastTier"))
    pet_max_cap = max(int(r.get("level_cap", 0) or 0) for r in bundle.rows("Pet"))

    return {
        "max_table_level": max_table_level,
        "level_86_to_100_status": "ABSENT_FROM_PLAYERLEVELEXP",
        "level_86_to_100_cross_refs": {
            "FestivalBeastTier_max_level": fb_max_tier,
            "Pet_max_level_cap": pet_max_cap,
            "PlayerLevelExp_total_to_85": int(lvl_rows[-1]["required_total_exp"]) if lvl_rows else 0,
            "est_battles_1_to_85_at_1050xp": round(int(lvl_rows[-1]["required_total_exp"]) / avg_xp_per_battle, 1) if lvl_rows else 0.0,
        },
        "exp_checkpoints": exp_curve,
        "exp_slope_discontinuities": xp_breakpoints,
        "class_power_curve": class_power_curve,
        "power_spikes_gt_120pct": power_spikes,
        "monster_anomalies": monster_anomalies,
        "lv85_player_vs_max_classic_mob": {
            "p85_phys_atk": p85.phys_atk,
            "p85_max_hp": p85.max_hp,
            "m15_hp": int(m15["health"]) if m15 else 0,
            "m16_boss_hp": int(m16["health"]) if m16 else 0,
            "p85_basic_skill1101_est_dmg_on_m15": est_hit_on_m15,
            "note": "Monster table peaks at M15/16 (~Lv45 stat scale); Lv60-85 players one-shot classic M11-16",
        },
        "class_skill_max_upgrade_gold": skill_gold_by_class,
        "equip_enhance_monte_carlo": enhance_mc,
    }
