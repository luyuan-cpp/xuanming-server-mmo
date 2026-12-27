"""四类玩家的经济闭环蒙特卡洛:银两、材料、残页的产出与消耗,默认跑 26 周。

花钱顺序按玩家会做的来:先把当前等级学得到的技能学满,再逛神秘商人,最后有余钱才给帮会捐献。
"""

from __future__ import annotations

from bisect import bisect_right
from dataclasses import dataclass
import random
from typing import Any

from .xlsx_loader import TableBundle

ROLLOVER_WEEKS = 3  # battle_progression_rules.h kSilverRolloverMaxWeeks
SEASON_DAYS = 56  # 锦标赛每赛季一届,season-team-tournament-v1.md §2.1


@dataclass(frozen=True)
class PlayerPersona:
    name: str
    battles_per_week: int
    pvp_share: float
    hard_boss_share: float
    weekly_guild_donate_count: int
    guild_war_battles_per_week: int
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
        guild_war_battles_per_week=0,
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
        guild_war_battles_per_week=8,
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
        guild_war_battles_per_week=20,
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
        guild_war_battles_per_week=8,
        participates_tournament=True,
        buys_mystery_merchant=True,
        buys_travel_pass_premium=True,
        buys_afk_pass=True,
        buys_spirit_starter_pack=True,
        tries_plus15_enhance=True,
    ),
]


# 帮战真人局每人的(帮贡, 银两):负或平 / 胜。go/guild/internal/war/rules.go 的 ComputeSideReward,不含金脉、宿敌加成与连胜、破旗、追杀令的额外奖励。
GUILD_WAR_PVP_REWARD = ((35, 1200), (80, 3000))


def _battle_silver_payout(used: int, raw: int, soft_cap: int, permyriad: int, hard_cap: int) -> tuple[int, int]:
    """EvaluateWeeklySilverCap:软上限内全额,超出部分打折,累计不过硬上限。返回 (实得, 本周已用)。"""
    full = min(raw, max(0, soft_cap - used))
    gained = min(full + (raw - full) * permyriad // 10000, max(0, hard_cap - used))
    return gained, used + gained


def _next_week_cap(cap: int, used: int, weekly: int) -> int:
    """PrepareEconomyLedger:本周没用完的额度滚到下周,最多攒三周。"""
    return min(ROLLOVER_WEEKS * weekly, max(0, cap - used) + weekly)


def _class_skill_purchases(bundle: TableBundle, class_id: int) -> list[tuple[int, int]]:
    """学满一个职业的八个技能要买的每一重:(要到的人物等级, 银两),按等级、价格排好。class_skill_rules.h 的 RankLimit 与 UpgradeCost。"""
    seeds = {int(s) for s in bundle.get("Class", class_id)["skill"] if s}
    out = []
    for s in bundle.rows("Skill"):
        if int(s.get("class_id", 0) or 0) == class_id:
            unlock = int(s["unlock_level"])
            for rank in range(2 if int(s["id"]) in seeds else 1, int(s["max_rank"]) + 1):
                out.append((unlock + 2 * (rank - 1), 100 * rank * rank + 10 * unlock))
    return sorted(out)


def run_economy_simulation(
    bundle: TableBundle, rng: random.Random, days: int = 182, trials: int = 400
) -> dict[str, Any]:
    bp_rule = bundle.rows("BattleProgressionRule")[0]
    weekly_soft = int(bp_rule["weekly_silver_soft_cap"])  # 30000
    dim_rate = int(bp_rule["diminished_rate_permyriad"])  # 2000
    weekly_hard = int(bp_rule["weekly_silver_hard_cap"])  # 45000
    # (模式, 难度, 1 = 胜 / 2 = 达标的平负) -> (经验, 银两);打怪取单人本,对人取 3V3,各模式同值
    battle_rewards = {(int(r["match_mode"]), int(r.get("difficulty") or 0), int(r["outcome_tier"])): (int(r["exp_gain"]), int(r["silver_gain"]))
                      for r in bundle.rows("BattleProgressionReward")}
    level_exp = [int(r["required_total_exp"] or 0) for r in sorted(bundle.rows("PlayerLevelExp"), key=lambda r: int(r["id"]))]

    # Parse Enhance profile=1 table
    enh_rows = {
        int(r.get("level") or r["id"]): r
        for r in bundle.rows("EquipEnhance")
        if int(r.get("profile_id", 0) or 0) == 1
    }
    donate_row = bundle.rows("GuildDonate")[0]
    donate_cost = int(donate_row["cost_amount"])
    donate_contrib = int(donate_row["contribution_gain"])

    # 全部开放的战令按架上顺序一期接一期推进(ResolveActivePassId:当前这期满了,积分自动记到下一期)
    tp_seasons = sorted((s for s in bundle.rows("TravelPassSeason") if int(s["enabled"] or 0)), key=lambda s: int(s["sort_order"]))
    tp_tiers = {int(s["id"]): sorted((r for r in bundle.rows("TravelPassTier") if int(r["pass_id"]) == int(s["id"])),
                                     key=lambda r: int(r["required_points"])) for s in tp_seasons}

    skill_purchases = [_class_skill_purchases(bundle, cid) for cid in (1, 2, 3, 4)]
    avg_class_skill_silver = sum(cost for purchases in skill_purchases for _, cost in purchases) // len(skill_purchases)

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
        donations_list: list[int] = []
        skills_done_weeks: list[float] = []
        late_days = late_in = late_kept = 0  # 学满技能之后的天数、银两产出、银两增量
        reached_plus10_cnt = 0
        best_enhance_sum_list: list[int] = []
        rmb_spent_cny = (18.0 if p.buys_travel_pass_premium else 0.0) + (30.0 if p.buys_afk_pass else 0.0) + (30.0 if p.buys_spirit_starter_pack else 0.0)

        for trial in range(trials):
            silver = 0
            silver_faucet = 0
            silver_sink = 0
            exp = 0
            soft_cap, hard_cap, weekly_silver_earned = weekly_soft, weekly_hard, 0
            tp_index = tp_points = tp_claimed = 0  # 当前推进第几期、这一期的积分、已领到第几档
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
            to_learn = skill_purchases[trial % len(skill_purchases)][::-1]  # 末尾是下一重要买的
            donations = 0
            done_day = silver_when_done = faucet_when_done = 0

            for day in range(1, days + 1):
                if day % 7 == 1 and day > 1:
                    soft_cap = _next_week_cap(soft_cap, weekly_silver_earned, weekly_soft)
                    hard_cap = max(soft_cap, _next_week_cap(hard_cap, weekly_silver_earned, weekly_hard))
                    weekly_silver_earned = 0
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
                        exp_gain, raw_s = battle_rewards[(3, 0, 1 if win else 2) if is_pvp else (4, 2 if is_hard else 1, 1)]
                        exp += exp_gain
                        got_s, weekly_silver_earned = _battle_silver_payout(
                            weekly_silver_earned, raw_s, soft_cap, dim_rate, hard_cap
                        )
                        silver += got_s
                        silver_faucet += got_s

                        if tp_index < len(tp_seasons):
                            season = tp_seasons[tp_index]
                            tp_points = min(int(season["max_points"]), tp_points + int(
                                season["hard_or_pvp_win_points"] if (is_hard or (is_pvp and win))
                                else season["pvp_qualified_other_points" if is_pvp else "pve_win_points"]))
                            tiers = tp_tiers[int(season["id"])]
                            while tp_claimed < len(tiers) and tp_points >= int(tiers[tp_claimed]["required_points"]):
                                tr = tiers[tp_claimed]
                                tp_claimed += 1
                                # 典藏轨只买第一期
                                for track in ("free", "premium") if p.buys_travel_pass_premium and tp_index == 0 else ("free",):
                                    gold, item_id, count = (int(tr.get(f"{track}_{k}", 0) or 0) for k in ("gold", "item_id", "item_count"))
                                    silver += gold
                                    silver_faucet += gold
                                    if item_id == 3403:
                                        sand += count
                                    elif item_id == 3406:
                                        pages += count
                                    elif item_id == 3407:
                                        rare_scrolls += count
                            if tp_points >= int(season["max_points"]):
                                tp_index, tp_points, tp_claimed = tp_index + 1, 0, 0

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
                    # 帮战:每场的银两走每人每周额度(war.WeeklySilverRule,与平时战斗同一行数值、各记各的账、不结转),周里程碑另算
                    if p.guild_war_battles_per_week:
                        war_silver = 0
                        for _ in range(p.guild_war_battles_per_week):
                            war_contrib, raw_s = GUILD_WAR_PVP_REWARD[rng.random() < 0.5]
                            contrib += war_contrib
                            _, war_silver = _battle_silver_payout(war_silver, raw_s, weekly_soft, dim_rate, weekly_hard)
                        silver += war_silver
                        silver_faucet += war_silver
                        # Guild War milestones (avg 2 tiers/wk for Moderate, 4 tiers for Heavy)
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

                # 先把当前等级能学的学满
                level = bisect_right(level_exp, exp)
                while to_learn and to_learn[-1][0] <= level and silver >= to_learn[-1][1]:
                    cost = to_learn.pop()[1]
                    silver -= cost
                    silver_sink += cost
                if not to_learn and not done_day:
                    done_day, silver_when_done, faucet_when_done = day, silver, silver_faucet

                # 周日再花余钱:神秘商人(每周至多 6,000),然后随缘捐献;还有学得到却差钱的技能时两样都不碰
                if day % 7 == 0 and not (to_learn and to_learn[-1][0] <= level):
                    if p.buys_mystery_merchant and silver > 25000:
                        spend_mm = min(silver - 15000, 6000)
                        silver -= spend_mm
                        silver_sink += spend_mm
                    for _d in range(min(p.weekly_guild_donate_count, silver // donate_cost)):
                        silver -= donate_cost
                        silver_sink += donate_cost
                        contrib += donate_contrib
                        donations += 1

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

                # Tournament payout at season end: Top16 (row 5) for Committed, Participant guaranteed (row 6) for Moderate/Spender
                if p.participates_tournament and day % SEASON_DAYS == 0:
                    trow = bundle.get("TournamentReward", 5 if p.battles_per_week >= 30 else 6)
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

            donations_list.append(donations)
            if done_day:
                skills_done_weeks.append(done_day / 7)
                late_days += days - done_day
                late_in += silver_faucet - faucet_when_done
                late_kept += silver - silver_when_done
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

        def mean(xs: list[int | float]) -> float:
            return round(sum(xs) / max(1, len(xs)), 1)

        # Inflation risk score: surplus ratio
        m_in = mean(silver_in_list)
        m_out = mean(silver_out_list)
        sink_ratio = round(m_out / max(1.0, m_in), 3)
        persona_reports.append({
            "persona": p.name,
            "rmb_spent_cny": rmb_spent_cny,
            "silver_in_mean": m_in,
            "silver_out_mean": m_out,
            "silver_net_mean": mean(silver_net_list),
            "silver_sink_to_faucet_ratio": sink_ratio,
            "class_skills_maxed_rate": round(len(skills_done_weeks) / trials, 4),
            "class_skills_maxed_week_mean": mean(skills_done_weeks),
            "donations_per_week_mean": round(sum(donations_list) / trials / (days / 7), 2),
            "weekly_silver_in_after_skills": round(late_in / max(1, late_days) * 7),
            "weekly_silver_kept_after_skills": round(late_kept / max(1, late_days) * 7),
            "equip_4pc_plus10_rate": round(reached_plus10_cnt / trials, 4),
            "equip_total_enhance_levels_mean": mean(best_enhance_sum_list),  # max 60 = 4 x +15
            "reforge_sand_3403_earned": mean(sand_list),
            "enlightenment_pages_3406_earned": mean(pages_list),
            "rare_scrolls_3407_earned": mean(rare_scroll_list),
            "scroll_random_crafts_possible": round(mean(pages_list) / 20.0, 2),
        })

    return {
        "days": days,
        "trials_per_persona": trials,
        "silver_soft_cap_weekly": weekly_soft,
        "silver_hard_cap_weekly": weekly_hard,
        "guild_donate_cost_silver": donate_cost,
        "avg_class_skills_rank10_silver": avg_class_skill_silver,
        "first_v1_set_craft_3001": first_set_3001,
        "first_v1_set_plus10_3002": first_set_3002_to_plus10,
        "personas": persona_reports,
    }
