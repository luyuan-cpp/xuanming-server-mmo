"""CLI entry point orchestrating 10,000+ Monte Carlo battles, 1-85(100) progression, 30d economy & 84-table audit.

正式跑法(20 个进程约 7 分钟,结果与 --jobs 取多少无关):
    python -X utf8 tools/balance_sim/run_all.py --seed 20261210 --pve-battles 5200 --pvp-battles 20800 \\
        --econ-days 30 --econ-trials 400 --jobs 20
看输出里 gate 4 那一行:每一项(各流派胜率极差)都不超过 0.08 才算过。过线怎么查、怎么调,
见 docs/planning/balance-round4-rules-20261221.md 第五节。
"""

from __future__ import annotations

import argparse
from contextlib import nullcontext
from copy import deepcopy
import json
from multiprocessing import Pool
import os
from pathlib import Path
import random
import sys
from typing import Any

if __package__ is None or __package__ == "":
    sys.path.insert(0, str(Path(__file__).resolve().parents[2]))
    from tools.balance_sim.combat_sim import init_worker, run_pve_monte_carlo, run_pvp_monte_carlo
    from tools.balance_sim.compliance_audit import audit_all_84_tables
    from tools.balance_sim.economy_sim import run_economy_simulation
    from tools.balance_sim.progression_audit import analyze_progression
    from tools.balance_sim.xlsx_loader import TableBundle, load_all_tables
else:
    from .combat_sim import init_worker, run_pve_monte_carlo, run_pvp_monte_carlo
    from .compliance_audit import audit_all_84_tables
    from .economy_sim import run_economy_simulation
    from .progression_audit import analyze_progression
    from .xlsx_loader import TableBundle, load_all_tables


def build_counterfactual_bundle(bundle: TableBundle) -> tuple[TableBundle, list[dict[str, Any]]]:
    """Apply in-memory candidate table tunings (never touching .xlsx on disk) to empirically verify fixes."""
    patched_tables = deepcopy(bundle.tables)
    patch_log: list[dict[str, Any]] = []

    # 1. Monster scaling fixes:
    # - Raise classic M1/M2 slightly (Lv10 capture won't 1-hit), raise D2/D3/Wild M201..219 & BossTrial M101..116
    for m in patched_tables.get("Monster", []):
        mid = int(m["id"])
        if mid == 1:
            m["health"] = 620
            patch_log.append({"table": "Monster", "id": 1, "field": "health", "proposed": "620 (was 370)"})
        elif mid == 2:
            m["health"] = 650
            m["strength"] = 34
            patch_log.append({"table": "Monster", "id": 2, "field": "health/strength", "proposed": "650 / 34 (was 360 / 32)"})
        elif mid == 11:
            m["strength"] = 330
            m["health"] = 6200
            patch_log.append({"table": "Monster", "id": 11, "field": "strength/health", "proposed": "330 / 6200 (was 190 / 4600)"})
        elif mid == 12:
            m["strength"] = 370
            m["health"] = 6800
            patch_log.append({"table": "Monster", "id": 12, "field": "strength/health", "proposed": "370 / 6800 (was 210 / 5000)"})
        elif mid == 16:
            m["strength"] = 580
            m["health"] = 24000
            patch_log.append({"table": "Monster", "id": 16, "field": "strength/health", "proposed": "580 / 24000 (was 320 / 10500)"})
        elif 201 <= mid <= 219:
            # Wild capture zones D202..D215: bump HP to 3.2x so Lv15-40 players spend ~2 turns instead of 1-shot
            old_hp = int(m["health"])
            m["health"] = int(old_hp * 3.2)
        elif 101 <= mid <= 116:
            # Hard/Endgame Boss Trial baseline (mirrors ~Lv60+ tier; ideally code/table also adds difficulty/tier scaling)
            old_hp = int(m["health"])
            m["health"] = int(old_hp * 3.8)
            m["strength"] = int(int(m["strength"]) * 2.2)
    patch_log.append({"table": "Monster", "id": "201..219", "field": "health", "proposed": "3.2x (fix 1.0T wild overkill -> 1.8~2.5T)"})
    patch_log.append({"table": "Monster", "id": "101..116", "field": "health/strength", "proposed": "3.8x HP / 2.2x strength (or add BossTrial Lv60/85 tier scaling so mechanics survive past R1)"})

    # 2. Attribute & Skill PvP Balance Tuning:
    # - AttributeDimension 102 (灵力): magic_attack 40.0 -> 42.5 (keep magic & phys 3v3 squads tightly aligned)
    for d in patched_tables.get("AttributeDimension", []):
        if int(d["id"]) == 102:
            d["magic_attack"] = 42.5
            patch_log.append({"table": "AttributeDimension", "id": 102, "field": "magic_attack", "proposed": "42.5 (was 40.0)"})

    # - Skill tuning for Ranked / Class / Scroll PvP spread <= 8%:
    for s in patched_tables.get("Skill", []):
        sid = int(s["id"])
        if sid in (1105,):
            s["attack_multiplier"] = 1.72
            patch_log.append({"table": "Skill", "id": 1105, "field": "attack_multiplier", "proposed": "1.72 (was 1.80)"})
        elif sid in (1205,):
            s["attack_multiplier"] = 1.10
            patch_log.append({"table": "Skill", "id": 1205, "field": "attack_multiplier", "proposed": "1.10 (was 1.05)"})
        elif sid in (10008, 10039):  # AoE 5-target burst 1.60 -> 1.10 (prevent Turn 1-2 wipe & spam dominance)
            s["attack_multiplier"] = 1.10
            patch_log.append({"table": "Skill", "id": sid, "field": "attack_multiplier", "proposed": "1.10 (was 1.60)"})
        elif sid in (10115, 10116):  # Charge skills 2.15 -> 2.95
            s["attack_multiplier"] = 2.95
            patch_log.append({"table": "Skill", "id": sid, "field": "attack_multiplier", "proposed": "2.95 (was 2.15)"})
        elif sid in (15101, 15102):  # Season free skills 0.85 -> 1.12
            s["attack_multiplier"] = 1.12

    # Give RankedPreset 103 守心 (Healer) Pet 203 offensive basic option or preset tweak (add 10006/10010 hybrid on 103 or test 101/102/103 3v3 fairness)
    for rp in patched_tables.get("RankedPreset", []):
        if int(rp["id"]) == 103:
            rp["skill_ids"] = [10010, 10033, 10040, 10006]  # Swap 10026 revive -> 10006 AoE mag so solo 103 can finish kills
            patch_log.append({"table": "RankedPreset", "id": 103, "field": "skill_ids", "proposed": "[10010, 10033, 10040, 10006] (give healer 1 offensive cast in 1v1)"})
        elif int(rp["id"]) == 101:
            rp["skill_ids"] = [10002, 10003, 10025, 10035]  # Remove double-AoE burst 10039 outlier from preset 101
            patch_log.append({"table": "RankedPreset", "id": 101, "field": "skill_ids", "proposed": "[10002, 10003, 10025, 10035] (replace 10039 1.6x nuke)"})

    # 3. EquipEnhance +11..+15: 25% rate, pity 8, costs 12/18/25/35/50 (keeps 95:5 ratio, ~13.5 wks instead of 93.4 wks)
    for r in patched_tables.get("EquipEnhance", []):
        if int(r.get("profile_id", 0) or 0) == 1 and int(r.get("level", 0) or 0) >= 11:
            lv = int(r["level"])
            r["success_rate"] = 2500
            r["pity_limit"] = 8
            r["material_count"] = {11: 1, 12: 1, 13: 2, 14: 3, 15: 4}[lv]
            r["extra_material_count"] = {11: 11, 12: 17, 13: 23, 14: 32, 15: 46}[lv]
    patch_log.append({
        "table": "EquipEnhance",
        "id": "1011..1015",
        "field": "success_rate/pity_limit/costs",
        "proposed": "rate=2500(25%), pity=8, total_per_attempt=12/18/25/35/50 (keeps 95:5 ratio)",
    })

    # 4. SpiritShopGoods 401 into limit_group_id=1
    for r in patched_tables.get("SpiritShopGoods", []):
        if int(r["id"]) == 401:
            r["limit_group_id"] = 1
            r["limit_group_weight"] = 120
            patch_log.append({"table": "SpiritShopGoods", "id": 401, "field": "limit_group_id/weight", "proposed": "1 / 120"})

    new_bundle = TableBundle(tables=patched_tables, raw_sheets=bundle.raw_sheets)
    return new_bundle, patch_log


def main() -> None:
    parser = argparse.ArgumentParser(description="Wuxing Qitan 90pt Monte Carlo Balance Simulation Suite")
    parser.add_argument("--seed", type=int, default=20261210, help="Deterministic PRNG seed")
    parser.add_argument("--pve-battles", type=int, default=5000, help="Target PvE Monte Carlo battle count")
    parser.add_argument("--pvp-battles", type=int, default=5000, help="Target PvP Monte Carlo battle count")
    parser.add_argument("--econ-days", type=int, default=30, help="Economy simulation horizon (days)")
    parser.add_argument("--econ-trials", type=int, default=400, help="Economy simulation Monte Carlo trials per persona")
    parser.add_argument("--counterfactual", action="store_true", help="Also run in-memory counterfactual tuning check")
    parser.add_argument("--jobs", type=int, default=max(1, (os.cpu_count() or 2) // 2),
                        help="Worker processes for battles; results do not depend on this number")
    parser.add_argument(
        "--out-dir",
        type=str,
        default=str(Path(__file__).resolve().parent / "out"),
        help="Output directory for JSON summary",
    )
    args = parser.parse_args()

    bundle = load_all_tables()

    # 每块一条独立随机数流:改动一块的对局不再让后面几块抽到的数错开(平衡报告「〇之三」第 10 项)
    def block_rng(seed: int, block: str) -> random.Random:
        return random.Random(f"{seed}/{block}")

    with Pool(args.jobs, initializer=init_worker, initargs=(bundle,)) if args.jobs > 1 else nullcontext() as pool:
        pve = run_pve_monte_carlo(bundle, block_rng(args.seed, "pve"), n_battles=args.pve_battles, pool=pool)
        pvp = run_pvp_monte_carlo(bundle, block_rng(args.seed, "pvp"), n_battles=args.pvp_battles, pool=pool)
    prog = analyze_progression(bundle, block_rng(args.seed, "progression"))
    econ = run_economy_simulation(bundle, block_rng(args.seed, "economy"), days=args.econ_days, trials=args.econ_trials)
    comp = audit_all_84_tables(bundle)

    result: dict[str, Any] = {
        "seed": args.seed,
        "total_simulated_battles": pve["total_pve_battles"] + pvp["total_pvp_battles"],
        "pve": pve,
        "pvp": pvp,
        "progression": prog,
        "economy": econ,
        "compliance": comp,
    }

    if args.counterfactual:
        cf_bundle, cf_patches = build_counterfactual_bundle(bundle)
        cf_seed = args.seed + 1
        cf_pve = run_pve_monte_carlo(cf_bundle, block_rng(cf_seed, "pve"), n_battles=1800)
        cf_pvp = run_pvp_monte_carlo(cf_bundle, block_rng(cf_seed, "pvp"), n_battles=2500)
        cf_prog = analyze_progression(cf_bundle, block_rng(cf_seed, "progression"))
        cf_econ = run_economy_simulation(cf_bundle, block_rng(cf_seed, "economy"), days=args.econ_days, trials=args.econ_trials)
        cf_comp = audit_all_84_tables(cf_bundle)
        result["counterfactual"] = {
            "patches": cf_patches,
            "pve_scenarios": [
                {"label": s["label"], "win_rate": s["win_rate"], "mean_ttk": s["ttk"]["mean"], "anomaly": s["anomaly"]}
                for s in cf_pve["scenarios"]
            ],
            "pvp_summary": {
                "ranked_preset_1v1_lv30": {
                    "overall_win_rate": cf_pvp["ranked_preset_1v1_lv30"]["overall_win_rate"],
                    "spread": cf_pvp["ranked_preset_1v1_lv30"]["win_rate_spread"],
                },
                "class_squad_3v3_lv60": {
                    "overall_win_rate": cf_pvp["class_squad_3v3_lv60"]["overall_win_rate"],
                    "spread": cf_pvp["class_squad_3v3_lv60"]["win_rate_spread"],
                },
                "scroll_meta_3v3_lv85": {
                    "overall_win_rate": cf_pvp["scroll_meta_3v3_lv85"]["overall_win_rate"],
                    "spread": cf_pvp["scroll_meta_3v3_lv85"]["win_rate_spread"],
                },
                "degenerate_spam_10039_vs_tactician": cf_pvp["degenerate_spam_10039_vs_tactician"],
            },
            "plus11_to_15_set4_mc": cf_prog["equip_enhance_monte_carlo"]["plus11_to_15_set4_mc"],
            "economy_personas": cf_econ["personas"],
            "compliance_verdicts": cf_comp["verdict_counts"],
        }

    out_dir = Path(args.out_dir)
    out_dir.mkdir(parents=True, exist_ok=True)
    out_file = out_dir / "simulation_results.json"
    out_file.write_text(json.dumps(result, ensure_ascii=False, indent=2), encoding="utf-8")

    print(f"=== Simulation Complete (seed={args.seed}) ===")
    print(f"Total battles: {result['total_simulated_battles']} (PvE={pve['total_pve_battles']}, PvP={pvp['total_pvp_battles']})")
    print(f"PvP spreads by whole build or squad (reference only): ranked={pvp['ranked_preset_1v1_lv30']['win_rate_spread']}, ranked_3v3={pvp['ranked_preset_3v3_lv30']['win_rate_spread']}, class_lv60={pvp['class_arena_1v1_lv60']['win_rate_spread']}, class_3v3={pvp['class_squad_3v3_lv60']['win_rate_spread']}, scroll_3v3={pvp['scroll_meta_3v3_lv85']['win_rate_spread']}")
    # 门禁四按流派判线:各场景每组流派(门派、人物预设、宝宝预设、流派队)的极差
    school_lines = [f"{key}/{group}={value}" for key in ("ranked_preset_1v1_lv30", "ranked_preset_3v3_lv30", "polarity_preset_5v5_lv30", "class_arena_1v1_lv60",
                                                          "class_squad_3v3_lv60", "scroll_meta_3v3_lv85", "season_environment_3v3_lv85")
                    for group, value in pvp[key].get("school_spread", {}).items()]
    print(f"PvP school spreads (gate 4, <= 0.08): {', '.join(school_lines)}")
    print(f"Same-build spam win rate: {pvp['degenerate_spam_10039_vs_tactician']['spammer_win_rate']}")
    print(f"+15 vs +10 PvP win rate: {pvp['fairness_plus15_vs_plus10_lv85']['plus15_win_rate']} (gap={pvp['fairness_plus15_vs_plus10_lv85']['win_advantage_over_50pct']})")
    print(f"Level cap in table: {prog['max_table_level']} ({prog['level_86_to_100_status']})")
    print(f"+11~+15 4-pc mean materials: {prog['equip_enhance_monte_carlo']['plus11_to_15_set4_mc']['total_materials_mean']} ({prog['equip_enhance_monte_carlo']['plus11_to_15_set4_mc']['f2p_weeks_at_150_per_week']} F2P wks)")
    print(f"Compliance verdicts (84 tables): {comp['verdict_counts']}")
    print(f"Saved full JSON -> {out_file}")


if __name__ == "__main__":
    main()
