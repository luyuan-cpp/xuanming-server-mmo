"""CLI entry point orchestrating 10,000+ Monte Carlo battles, 1-85(100) progression, 26-week economy & the config table audit.

正式跑法(20 个进程约 7 分钟,结果与 --jobs 取多少无关):
    python -X utf8 tools/balance_sim/run_all.py --seed 20261210 --pve-battles 5200 --pvp-battles 20800 \\
        --econ-trials 400 --jobs 20
看输出里 gate 4 那一行:每一项(各流派胜率极差)都不超过 0.08 才算过。过线怎么查、怎么调,
见 docs/planning/balance-round4-rules-20261221.md 第五节。
"""

from __future__ import annotations

import argparse
from contextlib import nullcontext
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
    from tools.balance_sim.compliance_audit import audit_all_tables
    from tools.balance_sim.economy_sim import run_economy_simulation
    from tools.balance_sim.progression_audit import analyze_progression
    from tools.balance_sim.xlsx_loader import load_all_tables
else:
    from .combat_sim import init_worker, run_pve_monte_carlo, run_pvp_monte_carlo
    from .compliance_audit import audit_all_tables
    from .economy_sim import run_economy_simulation
    from .progression_audit import analyze_progression
    from .xlsx_loader import load_all_tables


def main() -> None:
    parser = argparse.ArgumentParser(description="Wuxing Qitan 90pt Monte Carlo Balance Simulation Suite")
    parser.add_argument("--seed", type=int, default=20261210, help="Deterministic PRNG seed")
    parser.add_argument("--pve-battles", type=int, default=5000, help="Target PvE Monte Carlo battle count")
    parser.add_argument("--pvp-battles", type=int, default=5000, help="Target PvP Monte Carlo battle count")
    parser.add_argument("--econ-days", type=int, default=182, help="Economy simulation horizon (days)")
    parser.add_argument("--econ-trials", type=int, default=400, help="Economy simulation Monte Carlo trials per persona")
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
    comp = audit_all_tables(bundle)

    result: dict[str, Any] = {
        "seed": args.seed,
        "total_simulated_battles": pve["total_pve_battles"] + pvp["total_pvp_battles"],
        "pve": pve,
        "pvp": pvp,
        "progression": prog,
        "economy": econ,
        "compliance": comp,
    }

    out_dir = Path(args.out_dir)
    out_dir.mkdir(parents=True, exist_ok=True)
    out_file = out_dir / "simulation_results.json"
    out_file.write_text(json.dumps(result, ensure_ascii=False, indent=2), encoding="utf-8")

    print(f"=== Simulation Complete (seed={args.seed}) ===")
    print(f"Total battles: {result['total_simulated_battles']} (PvE={pve['total_pve_battles']}, PvP={pvp['total_pvp_battles']})")
    print(f"PvP spreads by whole build or squad (reference only): ranked={pvp['ranked_preset_1v1_lv30']['win_rate_spread']}, ranked_3v3={pvp['ranked_preset_3v3_lv30']['win_rate_spread']}, class_lv60={pvp['class_arena_1v1_lv60']['win_rate_spread']}, class_3v3={pvp['class_squad_3v3_lv60']['win_rate_spread']}, scroll_3v3={pvp['scroll_meta_3v3_lv85']['win_rate_spread']}")
    # 门禁四按流派判线:各场景每组流派(门派、人物预设、宝宝预设、流派队、本命五行、阴阳十态)的极差
    school_lines = [f"{key}/{group}={value}" for key in ("ranked_preset_1v1_lv30", "ranked_preset_3v3_lv30", "polarity_preset_5v5_lv30", "class_arena_1v1_lv60",
                                                          "class_squad_3v3_lv60", "scroll_meta_3v3_lv85", "season_environment_3v3_lv85", "wuxing_affinity_3v3_lv85")
                    for group, value in pvp[key].get("school_spread", {}).items()]
    print(f"PvP school spreads (gate 4, <= 0.08): {', '.join(school_lines)}")
    print(f"Same-build spam win rate: {pvp['degenerate_spam_10039_vs_tactician']['spammer_win_rate']}")
    print(f"+15 vs +10 PvP win rate: {pvp['fairness_plus15_vs_plus10_lv85']['plus15_win_rate']} (gap={pvp['fairness_plus15_vs_plus10_lv85']['win_advantage_over_50pct']})")
    print(f"Level cap in table: {prog['max_table_level']} ({prog['level_86_to_100_status']})")
    print(f"+11~+15 4-pc mean materials: {prog['equip_enhance_monte_carlo']['plus11_to_15_set4_mc']['total_materials_mean']} ({prog['equip_enhance_monte_carlo']['plus11_to_15_set4_mc']['f2p_weeks_at_150_per_week']} F2P wks)")
    silver_lines = [f"{p['persona'].split('(')[0]}={p['weekly_silver_in_after_skills']}/{p['weekly_silver_kept_after_skills']}" for p in econ["personas"]]
    print(f"Weekly silver after class skills are maxed (income/kept): {', '.join(silver_lines)}")
    print(f"Compliance verdicts: {comp['verdict_counts']}")
    print(f"Saved full JSON -> {out_file}")


if __name__ == "__main__":
    main()
