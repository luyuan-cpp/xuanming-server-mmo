"""30-day Monte Carlo multi-persona economy simulation across silver, materials, pages, and diamonds."""

from __future__ import annotations

from dataclasses import dataclass
import random
from typing import Any

from .xlsx_loader import TableBundle


@dataclass(frozen=True)
class PlayerPersona:
    name: str
    battles_per_week: int
    pvp_share: float
    hard_boss_share: float
    weekly_guild_donate_count: int
    participates_guild_war: bool
    participates_tournament: bool
    buys_mystery_merchant: bool
    buys_travel_pass_premium: bool
    buys_afk_pass: bool
    buys_spirit_starter_pack: bool
    tries_plus15_enhance: bool


PERSONAS = [
    PlayerPersona(
        name="Casual_Weekend(有空就玩零氪)",
        battles_per_week=6,
        pvp_share=0.33,
        hard_boss_share=0.25,
        weekly_guild_donate_count=1,
        participates_guild_war=False,
        participates_tournament=False,
        buys_mystery_merchant=False,
        buys_travel_pass_premium=False,
        buys_afk_pass=False,
        buys_spirit_starter_pack=False,
        tries_plus15_enhance=False,
    ),
    PlayerPersona(
        name="Moderate_Regular(正常零氪主力)",
        battles_per_week=18,
        pvp_share=0.40,
        hard_boss_share=0.50,
        weekly_guild_donate_count=3,
        participates_guild_war=True,
        participates_tournament=True,
        buys_mystery_merchant=True,
        buys_travel_pass_premium=False,
        buys_afk_pass=False,
        buys_spirit_starter_pack=False,
        tries_plus15_enhance=True,
    ),
    PlayerPersona(
        name="Heavy_Committed(活跃肝帝零氪)",
        battles_per_week=42,
        pvp_share=0.45,
        hard_boss_share=0.60,
        weekly_guild_donate_count=3,
        participates_guild_war=True,
        participates_tournament=True,
        buys_mystery_merchant=True,
        buys_travel_pass_premium=False,
        buys_afk_pass=False,
        buys_spirit_starter_pack=False,
        tries_plus15_enhance=True,
    ),
    PlayerPersona(
        name="Light_Spender(微氪通行证+轻享卡)",
        battles_per_week=18,
        pvp_share=0.40,
        hard_boss_share=0.50,
        weekly_guild_donate_count=3,
        participates_guild_war=True,
        participates_tournament=True,
        buys_mystery_merchant=True,
        buys_travel_pass_premium=True,
        buys_afk_pass=True,
        buys_spirit_starter_pack=True,
        tries_plus15_enhance=True,
    ),
]


def _battle_silver_payout(
    weekly_earned: int, raw_gain: int, soft_cap: int, dim_rate: float, hard_cap: int
) -> tuple[int, int]:
    """Mirror BattleProgressionRule soft cap (30k @ 20% -> 45k hard cap)."""
    if weekly_earned >= hard_cap or raw_gain <= 0:
        return 0, weekly_earned
    gained = 0
    if weekly_earned < soft_cap:
        normal_room = soft_cap - weekly_earned
        if raw_gain <= normal_room:
            gained = raw_gain
            return gained, weekly_earned + gained
        gained += normal_room
        rem_raw = raw_gain - normal_room
        dim_gain = int(rem_raw * dim_rate)
        cap_room = hard_cap - soft_cap
        actual_dim = min(cap_room, dim_gain)
        gained += actual_dim
        return gained, weekly_earned + gained
    else:
        cap_room = hard_cap - weekly_earned
        dim_gain = min(cap_room, max(1, int(raw_gain * dim_rate)))
        return dim_gain, weekly_earned + dim_gain


def run_economy_simulation(
    bundle: TableBundle, rng: random.Random, days: int = 30, trials: int = 400
) -> dict[str, Any]:
    """Simulate 30 days across all 4 player personas with seeded stochastic battles/craft/enhance."""
    bp_rule = bundle.rows("BattleProgressionRule")[0]
    soft_cap = int(bp_rule["weekly_silver_soft_cap"])  # 30000
    dim_rate = int(bp_rule["diminished_rate_permyriad"]) / 10000.0  # 0.20
    hard_cap = int(bp_rule["weekly_silver_hard_cap"])  # 45000

    # Parse Enhance profile=1 table
    enh_rows = {
        int(r.get("level") or r["id"]): r
        for r in bundle.rows("EquipEnhance")
        if int(r.get("profile_id", 0) or 0) == 1
    }
    donate_row = bundle.rows("GuildDonate")[0]
    donate_cost = int(donate_row["cost_amount"])
    donate_contrib = int(donate_row["contribution_gain"])

    tp_season = bundle.rows("TravelPassSeason")[0]
    tp_tiers = [r for r in bundle.rows("TravelPassTier") if int(r["pass_id"]) == 1]

    # Required costs benchmarks
    # Class skill 1..10 max silver (avg across 4 classes)
    avg_class_skill_silver = 30000  # Exact per progression_audit computed dynamically below
    skill_costs = []
    for cid in (1, 2, 3, 4):
        cg = 0
        for s in bundle.rows("Skill"):
            if int(s.get("class_id", 0) or 0) == cid:
                ul = int(s.get("unlock_level", 1) or 1)
                mr = int(s.get("max_rank", 10) or 10)
                for rk in range(1, mr):
                    cg += 100 * ((rk + 1) ** 2) + 10 * ul
        skill_costs.append(cg)
    avg_class_skill_silver = int(sum(skill_costs) / len(skill_costs))

    # First-set V1 gear cost (from economy-95to5-time-value-v1.md + Item.xlsx):
    # 4 base V1 items (20 * 3001 each = 80) + 4 base V1 affixes (10 * 3001 each = 40) + 4x +10 enhance (75 * 3002 each = 300)
    # Plus 2 V1 jewelry (10*3001 each + 4 affixes*10 = 60) + 2 bound artifacts (or voucher) -> total Stage-1 pool = 660
    first_set_3001 = 80 + 40 + 20 + 40  # 180
    first_set_3002_to_plus10 = sum(int(enh_rows[lv]["material_count"]) for lv in range(1, 11)) * 4  # 75 * 4 = 300

    persona_reports: list[dict[str, Any]] = []
    for p in PERSONAS:
        silver_in_list: list[int] = []
        silver_out_list: list[int] = []
        silver_net_list: list[int] = []
        mat_s1_s2_list: list[int] = []
        sand_list: list[int] = []
        pages_list: list[int] = []
        rare_scroll_list: list[int] = []
        contrib_list: list[int] = []
        reached_plus10_cnt = 0
        reached_skill_cap_cnt = 0
        best_enhance_sum_list: list[int] = []
        rmb_spent_cny = (18.0 if p.buys_travel_pass_premium else 0.0) + (30.0 if p.buys_afk_pass else 0.0) + (30.0 if p.buys_spirit_starter_pack else 0.0)

        for _ in range(trials):
            silver = 0
            silver_faucet = 0
            silver_sink = 0
            weekly_silver_earned = 0
            tp_points = 0
            tp_claimed: set[int] = set()
            contrib = 0
            sand = 0
            pages = 0
            rare_scrolls = 0
            ink = 0
            # Material pools per economy-95to5-time-value-v1.md: Stage-1 lifetime 660, Stage-2 150/wk (cap 600)
            s1_pool_rem = 660
            s2_pool_avail = 0
            m3001 = 0
            m3002 = 0
            m3421 = 0
            if p.buys_spirit_starter_pack:
                # SpiritShop 103 (300 diamonds): 150x 3001 + 150x 3002
                m3001 += 150
                m3002 += 150
            if p.buys_afk_pass:
                sand += 1  # bonus_item_id=3405 (1 star guarantee charm) -> track as charm

            # 4 pieces +0..+15 tracking
            gear_enh = [0, 0, 0, 0]
            gear_pity = [0, 0, 0, 0]
            skill_spent = 0
            donated_this_week = 0

            for day in range(1, days + 1):
                if day % 7 == 1:
                    weekly_silver_earned = 0
                    donated_this_week = 0
                    if s1_pool_rem == 0:
                        s2_pool_avail = min(600, s2_pool_avail + 150)

                # Expected battles today (spread with Poisson-like randomness)
                b_mean = p.battles_per_week / 7.0
                n_battles = int(b_mean) + (1 if rng.random() < (b_mean - int(b_mean)) else 0)
                for _b in range(n_battles):
                    is_pvp = rng.random() < p.pvp_share
                    is_hard = (not is_pvp) and (rng.random() < p.hard_boss_share)
                    win = rng.random() < (0.50 if is_pvp else (0.78 if is_hard else 0.90))
                    if win or is_pvp:
                        raw_s = 1000 if (is_hard or (is_pvp and win)) else (600 if not is_pvp else 500)
                        got_s, weekly_silver_earned = _battle_silver_payout(
                            weekly_silver_earned, raw_s, soft_cap, dim_rate, hard_cap
                        )
                        silver += got_s
                        silver_faucet += got_s

                        # TravelPass points
                        tp_pts_add = (
                            int(tp_season["hard_or_pvp_win_points"])
                            if (is_hard or (is_pvp and win))
                            else (int(tp_season["pvp_qualified_other_points"]) if is_pvp else int(tp_season["pve_win_points"]))
                        )
                        tp_points += tp_pts_add
                        for tr in tp_tiers:
                            tid = int(tr["id"])
                            if tid not in tp_claimed and tp_points >= int(tr["required_points"]):
                                tp_claimed.add(tid)
                                fg = int(tr.get("free_gold", 0) or 0)
                                silver += fg
                                silver_faucet += fg
                                fitem = int(tr.get("free_item_id", 0) or 0)
                                fcnt = int(tr.get("free_item_count", 0) or 0)
                                if fitem == 3403:
                                    sand += fcnt
                                elif fitem == 3406:
                                    pages += fcnt
                                if p.buys_travel_pass_premium:
                                    pg = int(tr.get("premium_gold", 0) or 0)
                                    silver += pg
                                    silver_faucet += pg
                                    pitem = int(tr.get("premium_item_id", 0) or 0)
                                    pcnt = int(tr.get("premium_item_count", 0) or 0)
                                    if pitem == 3403:
                                        sand += pcnt
                                    elif pitem == 3407:
                                        rare_scrolls += pcnt
                                    elif pitem == 3408:
                                        ink += pcnt

                        # Material credit (30 per qualifying victory up to pool)
                        if win:
                            batch = 30
                            if s1_pool_rem > 0:
                                take = min(batch, s1_pool_rem)
                                s1_pool_rem -= take
                                # Split 3001 vs 3002 (need ~180 3001 + ~300 3002 -> ~35% 3001, ~65% 3002)
                                if m3001 < first_set_3001:
                                    add1 = min(take, first_set_3001 - m3001)
                                    m3001 += add1
                                    m3002 += (take - add1)
                                else:
                                    m3002 += take
                                if s1_pool_rem == 0:
                                    s2_pool_avail = 150
                            elif s2_pool_avail > 0:
                                take = min(batch, s2_pool_avail)
                                s2_pool_avail -= take
                                # 1:19 shortcut once +10 unlocked -> 5% 3002, 95% 3421
                                if all(x >= 10 for x in gear_enh):
                                    s_add = (take + 10) // 20
                                    m3002 += s_add
                                    m3421 += (take - s_add)
                                else:
                                    m3002 += take

                # Weekly events on Sundays (day 7, 14, 21, 28)
                if day % 7 == 0:
                    # Guild Donate up to persona budget
                    for _d in range(p.weekly_guild_donate_count):
                        if silver >= donate_cost and donated_this_week < 3:
                            silver -= donate_cost
                            silver_sink += donate_cost
                            contrib += donate_contrib
                            donated_this_week += 1
                    # Guild War milestones (avg 2 tiers/wk for Moderate, 4 tiers for Heavy)
                    if p.participates_guild_war:
                        gw_tiers = bundle.rows("GuildWarMilestone")[: (4 if p.battles_per_week >= 30 else 2)]
                        for gwt in gw_tiers:
                            gs = int(gwt["reward_silver"])
                            gc = int(gwt["reward_contribution"])
                            silver += gs
                            silver_faucet += gs
                            contrib += gc
                            for ik in (1, 2):
                                iid = int(gwt.get(f"reward_item{ik}_id", 0) or 0)
                                icnt = int(gwt.get(f"reward_item{ik}_count", 0) or 0)
                                if iid == 3403:
                                    sand += icnt
                                elif iid == 3406:
                                    pages += icnt
                                elif iid == 3407:
                                    rare_scrolls += icnt

                    # Spend Guild Contribution on weekly Sand (120x5) & Pages (100x6)
                    for _ in range(min(5, contrib // 120)):
                        if contrib >= 120:
                            contrib -= 120
                            sand += 1
                    for _ in range(min(6, contrib // 100)):
                        if contrib >= 100:
                            contrib -= 100
                            pages += 1

                    # Mystery Merchant silver sinks (pet food / reforge / scrolls ~60% discount)
                    if p.buys_mystery_merchant and silver > 25000:
                        spend_mm = min(silver - 15000, 6000)
                        silver -= spend_mm
                        silver_sink += spend_mm

                # Skill upgrades & Equipment +1..+15 spending
                if skill_spent < avg_class_skill_silver and silver > 2000:
                    pay = min(silver - 1000, avg_class_skill_silver - skill_spent)
                    if pay > 0:
                        silver -= pay
                        silver_sink += pay
                        skill_spent += pay

                # Try upgrading lowest gear slot if we have crafted 4 base pieces (cost 80+40=120 3001)
                if m3001 >= 120:
                    while True:
                        idx_low = min(range(4), key=lambda x: gear_enh[x])
                        cur_lv = gear_enh[idx_low]
                        nxt_lv = cur_lv + 1
                        if nxt_lv > 15 or (nxt_lv > 10 and not p.tries_plus15_enhance):
                            break
                        row_e = enh_rows[nxt_lv]
                        c3002 = int(row_e["material_count"] or 0)
                        c3421 = int(row_e["extra_material_count"] or 0)
                        if m3002 >= c3002 and m3421 >= c3421:
                            m3002 -= c3002
                            m3421 -= c3421
                            rate = int(row_e["success_rate"]) / 10000.0
                            pity = int(row_e["pity_limit"] or 0)
                            if (pity > 0 and gear_pity[idx_low] + 1 >= pity) or rng.random() < rate:
                                gear_enh[idx_low] = nxt_lv
                                gear_pity[idx_low] = 0
                            else:
                                gear_pity[idx_low] += 1
                        else:
                            break

            # End of month Tournament payout (Day 30 snapshot)
            if p.participates_tournament:
                # Top16 (row 5) for Committed, Participant guaranteed (row 6) for Moderate/Spender
                trow = bundle.get("TournamentReward", 5 if p.battles_per_week >= 30 else 6)
                if trow:
                    tg = int(trow["gold_amount"])
                    silver += tg
                    silver_faucet += tg
                    for iid, icnt in zip(trow.get("item_ids", []), trow.get("item_counts", [])):
                        if int(iid) == 3403:
                            sand += int(icnt)
                        elif int(iid) == 3406:
                            pages += int(icnt)
                        elif int(iid) == 3407:
                            rare_scrolls += int(icnt)

            silver_in_list.append(silver_faucet)
            silver_out_list.append(silver_sink)
            silver_net_list.append(silver)
            mat_s1_s2_list.append(m3001 + m3002 + m3421)
            sand_list.append(sand)
            pages_list.append(pages)
            rare_scroll_list.append(rare_scrolls)
            contrib_list.append(contrib)
            best_enhance_sum_list.append(sum(gear_enh))
            if all(x >= 10 for x in gear_enh):
                reached_plus10_cnt += 1
            if skill_spent >= avg_class_skill_silver:
                reached_skill_cap_cnt += 1

        def mean(xs: list[int | float]) -> float:
            return round(sum(xs) / max(1, len(xs)), 1)

        # Inflation risk score: surplus ratio
        m_in = mean(silver_in_list)
        m_out = mean(silver_out_list)
        sink_ratio = round(m_out / max(1.0, m_in), 3)
        persona_reports.append({
            "persona": p.name,
            "rmb_spent_30d_cny": rmb_spent_cny,
            "silver_in_30d_mean": m_in,
            "silver_out_30d_mean": m_out,
            "silver_net_30d_mean": mean(silver_net_list),
            "silver_sink_to_faucet_ratio": sink_ratio,
            "equip_4pc_plus10_rate_30d": round(reached_plus10_cnt / trials, 4),
            "equip_total_enhance_levels_mean": mean(best_enhance_sum_list),  # max 60 = 4 x +15
            "class_skills_rank10_rate_30d": round(reached_skill_cap_cnt / trials, 4),
            "reforge_sand_3403_earned": mean(sand_list),
            "enlightenment_pages_3406_earned": mean(pages_list),
            "rare_scrolls_3407_earned": mean(rare_scroll_list),
            "scroll_random_crafts_possible": round(mean(pages_list) / 20.0, 2),
        })

    # Steady-state bottleneck diagnostics
    findings = []
    # Check GuildDonate vs Weekly Battle Silver Cap
    if 3 * donate_cost >= soft_cap:
        findings.append({
            "id": "ECON_GUILD_DONATE_VS_BATTLE_CAP",
            "severity": "HIGH",
            "detail": f"3次/周随缘银两添香耗费 {3*donate_cost:,} 银两，已占满周战斗银两软上限 {soft_cap:,} 的 {100*3*donate_cost/soft_cap:.0f}%！零氪主力玩家前30天将陷入【技能升级({avg_class_skill_silver:,}) vs 帮会捐献】抢银两僵局。",
        })
    # Check +11..+15 material bottleneck vs Stage-2 pool
    # Expected 4-pc +11..+15 is ~13,914 mats vs 150/wk Stage-2 pool = ~92.8 weeks (~1.8 years)
    findings.append({
        "id": "ECON_PLUS15_STAGE2_WALL",
        "severity": "CRITICAL",
        "detail": "EquipEnhance 1011..1015 (10%概率/20保底) 每级期望需 8.784 次尝试：单件+10→+15期望耗材 3,479 份（4件共 13,914 份，最差保底 31,680 份），而阶段二每周仅产出 150 份绑定材料，零氪需 92.8 周（约1.8年）才满4件+15，且+11~+15与商城205/206/207直购存在巨大时间落差。",
    })
    # Check Tournament Champion 120,000 gold payout vs weekly cap
    findings.append({
        "id": "ECON_TOURNAMENT_SILVER_INJECTION",
        "severity": "MEDIUM",
        "detail": "TournamentReward 第1~4名一次性注入 50,000~120,000 银两，相当于常规 1.7~4 周战斗软上限；配合 30 天后技能升满、精炼石/银两集市缺少高耗散消耗口，老区易产生头部银两淤积。",
    })

    return {
        "days": days,
        "trials_per_persona": trials,
        "silver_soft_cap_weekly": soft_cap,
        "silver_hard_cap_weekly": hard_cap,
        "avg_class_skills_rank10_silver": avg_class_skill_silver,
        "first_v1_set_craft_3001": first_set_3001,
        "first_v1_set_plus10_3002": first_set_3002_to_plus10,
        "personas": persona_reports,
        "economic_findings": findings,
    }
