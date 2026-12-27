"""正式配表的合规与数据审计:反「像上班」、零付费变强、广告过审红线,以及没有入口、没有名字、没人发的死数据。

谁跑:test_balance_sim.py 的 test_live_tables_have_no_audit_findings,CI「战斗数值校验」每次推送和合并请求自动跑。
红了怎么办:每条发现都写了表、行、现值和改法,按改法改表;要放宽规则先改对应的策划文档。
"""

from __future__ import annotations

from pathlib import Path
import re
from typing import Any

import openpyxl

from .xlsx_loader import DATA_DIR, TableBundle

# Sensitive keywords for store-rejection, P2W, or anti-"feels like a job" detection
CHORE_KEYWORDS = [
    "每日签到", "连续登录", "补签", "活跃度", "日清", "每日必做",
    "整点在线", "定点领体力", "一条龙", "日限",
]
PAY_AD_REDLINE_KEYWORDS = [
    "微信转账", "支付宝转账", "收款码", "爱发电", "patreon", "ko-fi",
    "支持作者", "打赏", "点广告", "首充双倍", "累充", "战力礼包", "vip等级",
]

# 首套材料:打造材料、百炼石。免费途径终身一共 660 份,花钱最多再买 300 份,所以任务不发,商城里带它的商品都要占共享限额
STARTER_MATERIALS = {3001, 3002}
# 唯一不占限额的商品:百炼石补给包是 +11～+15 的官方石头价格锚,不是首套材料包(docs/planning/spirit-shop-v2-festival-and-bundles.md 2.4)
STARTER_CAP_EXEMPT_GOODS = {207}

# 有进度来源的任务条件(player_mission.cpp HasProgressSource)
KILL_MONSTER, LEVEL_UP, COMPLETE_MISSION = 1, 6, 8
# 打赢能推进击杀任务的副本:单人或组队 PVE 匹配,且是普通副本(0)、首领试炼(1～4、8)或野外首领(12～14)。
# 护卫救援、瑞兽、木桩、残局、奇谈等的结算与场外隔离,打赢了也不推进(player_battle.cpp);新类别默认当作不推进
PVE_MATCH_MODES = {4, 5}
MISSION_TRIAL_KINDS = {0, 1, 2, 3, 4, 8, 12, 13, 14}


def _classify_table(name: str) -> str:
    if name in ("Class", "Skill", "Buff", "Monster", "Dungeon", "PlayMode", "RankedPreset", "RankedRule", "Condition", "ActorActionState", "ActorActionCombatState"):
        return "COMBAT"
    if name.startswith("Attribute") or name in ("PlayerLevelExp", "Pet", "PetEntry", "PetRule", "PetTier"):
        return "PROGRESSION"
    if name.startswith("Equip") or name in ("Item", "SkillScrollCraft", "MysteryMerchantGoods", "MysteryMerchantRule", "MysteryMerchantSpot", "SpiritShopGoods", "SpiritShopLimitGroup", "BattleProgressionRule", "BattleProgressionReward", "Reward", "AfkPassRule", "TravelPassSeason", "TravelPassTier", "UtilityExpandRule"):
        return "ECONOMY_&_SHOP"
    if name.startswith(("Guild", "Activity", "FestivalBeast", "Tournament", "Season", "TrialJournal")) or name in ("JianghuRule", "RewardedAdSlot", "Mission"):
        return "ACTIVITY_&_COMPLIANCE"
    # 导表器与 configuration_table_test 的样例表,玩家看不到,跟着正式表一起导出是有意的
    if name in ("Test", "TestMultiKey"):
        return "SYSTEM_/_LEGACY"
    return "WORLD_/_COSMETIC"


def _num(value: Any) -> int:
    return int(value or 0)


def _item_ids(row: dict[str, Any]) -> set[int]:
    """一行里引用的物品编号:列名带 item 的编号列,连同嵌套结构;数量列和绑定标记列不算。"""
    found: set[int] = set()
    for column, value in row.items():
        for part in value if isinstance(value, list) else [value]:
            if isinstance(part, dict):
                found |= _item_ids(part)
            elif isinstance(part, int) and "item" in column and "count" not in column and "bound" not in column:
                found.add(part)
    return found - {0}


def columns_without_owner(schema_text: str) -> list[str]:
    """schema 里写了空 owner 的列:导表时整列丢掉,策划在这一列填的值进不了游戏。"""
    return re.findall(r'(\w+)\s*=\s*\d+\s*\[[^\]]*\(cfg_owner\)\s*=\s*""', schema_text)


def daily_columns_noted_weekly(schema_text: str) -> list[str]:
    """名字写着每日、说明却是每周的列:看表的人会按天理解上限,GuildDonate 和 RewardedAdSlot 都这样错过。"""
    columns = re.findall(r"//([^\n]*)\n\s*\w+\s+(\w*daily\w*)\s*=", schema_text)
    return [name for note, name in columns if re.search("每周|切周|周一", note)]


def audit_all_tables(bundle: TableBundle) -> dict[str, Any]:
    """逐表跑全部检查,返回各表结论、发现清单与敏感词命中。"""
    table_inventory: list[dict[str, Any]] = []
    findings: list[dict[str, Any]] = []

    def add_finding(table: str, row_id: Any, category: str, severity: str, field: str, current: Any, suggestion: str) -> None:
        findings.append({
            "table": table,
            "row_id": row_id,
            "category": category,
            "severity": severity,
            "field": field,
            "current": current,
            "suggestion": suggestion,
        })

    # 1. Raw openpyxl cell scan across every .xlsx for prohibited/risky Chinese strings & header names
    keyword_hits: list[dict[str, Any]] = []
    for xlsx_path in sorted(DATA_DIR.glob("*.xlsx")):
        if xlsx_path.name.startswith("~$"):
            continue
        tname = xlsx_path.stem
        raw_info = bundle.raw_sheets.get(tname)
        table_inventory.append({
            "table": tname,
            "file": xlsx_path.name,
            "category": _classify_table(tname),
            "data_rows": raw_info.data_row_count if raw_info else len(bundle.rows(tname)),
            "columns": len(raw_info.names) if raw_info else 0,
        })

        wb = openpyxl.load_workbook(xlsx_path, data_only=True, read_only=True)
        ws = wb.active
        headers: list[str] = []
        for r_idx, row in enumerate(ws.iter_rows(values_only=True)):
            if r_idx == 0:
                headers = [str(c or "") for c in row]
                continue
            if r_idx < 5:
                continue
            row_id = row[0] if row else None
            for c_idx, cell in enumerate(row):
                if cell is None:
                    continue
                s = str(cell)
                for kw in CHORE_KEYWORDS + PAY_AD_REDLINE_KEYWORDS:
                    if kw.lower() in s.lower():
                        # Skip explicitly negated compliance copy like "零每日打卡" / "禁...打卡" / "无每日..."
                        if any(neg in s for neg in ("零" + kw, "无" + kw, "非" + kw, "禁止", "取消", "绝不")):
                            continue
                        col_name = headers[c_idx] if c_idx < len(headers) else f"col_{c_idx}"
                        keyword_hits.append({
                            "table": tname,
                            "row_id": row_id,
                            "col": col_name,
                            "keyword": kw,
                            "snippet": s[:90],
                        })
        wb.close()

    # 2. Targeted Redline Audits on High-Risk Tables
    # ActivityVitalityRule / ActivityVitalityReward
    if len(bundle.rows("ActivityVitalityRule")) > 0 or len(bundle.rows("ActivityVitalityReward")) > 0:
        add_finding("ActivityVitalityRule/Reward", "*", "ANTI_CHORE", "CRITICAL", "row_count", ">0", "按 project-vision 彻底清空每日活跃条与奖励行")

    # ActivitySchedule
    for r in bundle.rows("ActivitySchedule"):
        if bool(r.get("enabled")) or int(r.get("vitality_points", 0) or 0) != 0:
            add_finding("ActivitySchedule", r["id"], "ANTI_CHORE", "HIGH", "enabled/vitality_points", f"{r.get('enabled')}/{r.get('vitality_points')}", "保持 enabled=false, vitality_points=0")

    # GuildActivity:三个活动都停用(每天限次就是每天催人来);停用行的次数上限没有影响
    for r in bundle.rows("GuildActivity"):
        if r.get("enabled") and _num(r.get("daily_limit")) > 0:
            add_finding("GuildActivity", r["id"], "ANTI_CHORE", "HIGH", "enabled / daily_limit", f"enabled, daily_limit={r['daily_limit']}",
                        "每天限次的帮会活动不能开;要重开先改成不按天限次,并写进策划文档")

    # RewardedAdSlot
    for r in bundle.rows("RewardedAdSlot"):
        if int(r.get("enabled", 0) or 0) != 0:
            add_finding("RewardedAdSlot", r["id"], "STORE_COMPLIANCE", "CRITICAL", "enabled", r.get("enabled"), "未完成合规与审核开关前必须保持 enabled=0")
        if int(r.get("currency_type", 0) or 0) != 3:
            add_finding("RewardedAdSlot", r["id"], "STORE_COMPLIANCE", "CRITICAL", "currency_type", r.get("currency_type"), "激励视频只允许发放不可交易绑定币 currency_type=3")
        # 1 号奖励发绑定银两,其余三种(奇策重随、衣柜试穿、商人换货)不许附带货币;服务端启动时按同一条拒绝(rewarded_ad_rules.h ValidateSlotConfig)
        if (_num(r.get("reward_kind")) in (0, 1)) != (_num(r.get("reward_amount")) > 0):
            add_finding("RewardedAdSlot", r["id"], "DATA_HYGIENE_AD", "HIGH", "reward_kind / reward_amount",
                        f"{r.get('reward_kind')} / {r.get('reward_amount')}", "reward_kind=1 的 reward_amount 必须大于 0,其余类型必须为 0")

    # SpiritShopGoods:商品一律绑定;含首套材料的必须按总份数占满 1 号共享限额,否则花钱能买到的首套材料超过终身 300 份
    for r in bundle.rows("SpiritShopGoods"):
        gid = int(r["id"])
        slots = [(_num(r.get(f"item_id_{n}")), _num(r.get(f"item_count_{n}")), _num(r.get(f"item_bound_{n}"))) for n in (1, 2, 3, 4)]
        if any(item and bound != 1 for item, _, bound in slots):
            add_finding("SpiritShopGoods", gid, "ZERO_P2W", "CRITICAL", "item_bound", slots, "商城售出的一切道具必须永久绑定 item_bound=1")
        starter = [count for item, count, _ in slots if item in STARTER_MATERIALS]
        units = max(starter, default=0) if _num(r.get("grant_mode")) == 1 else sum(starter)
        limit = (_num(r.get("limit_group_id")), _num(r.get("limit_group_weight")))
        if units and gid not in STARTER_CAP_EXEMPT_GOODS and limit != (1, units):
            add_finding("SpiritShopGoods", gid, "ZERO_P2W_LIMIT_BYPASS", "HIGH", "limit_group_id / limit_group_weight", limit,
                        f"含首套材料 {units} 份,应填 limit_group_id=1、limit_group_weight={units},说明里写明计入首套终身共享限额")

    # 3. Structural / FK / Legacy Placeholder Checks
    items = bundle.by_id("Item")

    # Reward:任务与活动的奖励。物品要有名字(没有名字的是测试物品),不发首套材料
    for r in bundle.rows("Reward"):
        entries = [(_num(e.get("reward_item")), _num(e.get("reward_count"))) for e in r.get("reward") or []]
        if not entries or any(count == 0 or not items.get(item, {}).get("name") for item, count in entries):
            add_finding("Reward", r["id"], "PLACEHOLDER_DATA", "HIGH", "reward", entries, "每一项都要是 Item 表里有名称的物品,数量大于 0")
        if any(item in STARTER_MATERIALS for item, _ in entries):
            add_finding("Reward", r["id"], "STARTER_MATERIAL_LEAK", "HIGH", "reward", entries,
                        "首套材料的免费总量锁定为终身 660 份,任务再发就改了那个数;换别的奖励,或先改经济文档")

    # 旧规则装备(equip_profile=0)按旧版强化行涨价、不进流派与词条体系,留着编号给单测用,不许再有任何来源发给玩家
    legacy_equipment = {i for i, r in items.items() if _num(r.get("equip_kind")) > 0 and _num(r.get("equip_profile")) == 0}
    for name, rows in bundle.tables.items():
        if name in ("Item", "Skill"):  # Skill 的 required_item 是调试技能的施放条件,不发东西
            continue
        for r in rows:
            if r.get("enabled", 1) and r.get("weight", 1) and (given := _item_ids(r) & legacy_equipment):
                add_finding(name, r.get("id"), "LEGACY_EQUIPMENT", "HIGH", "item", sorted(given),
                            "换成 equip_profile > 0 的装备;神秘商人的商品可以把 weight 改 0 停售")

    # Mission:接得了就要做得完,文字与奖励齐全(docs/planning/mission-and-reward-content-v1.md 7.3)
    missions, conditions, rewards, dungeons = (bundle.by_id(n) for n in ("Mission", "Condition", "Reward", "Dungeon"))
    playable = [dungeons.get(_num(m.get("battle_config_id")), {}) for m in bundle.rows("PlayMode")
                if m.get("enabled") and _num(m.get("match_mode")) in PVE_MATCH_MODES]
    monsters = {monster for d in playable if _num(d.get("boss_trial_kind")) in MISSION_TRIAL_KINDS for monster in d.get("monster") or []}
    max_level = max(bundle.by_id("PlayerLevelExp"), default=0)
    for mid, r in missions.items():
        problems = []
        if not r.get("name") or not r.get("description"):
            problems.append("缺名称或说明")
        if _num(r.get("reward_id")) not in rewards:
            problems.append(f"奖励 {r.get('reward_id')} 不存在")
        for index, cid in enumerate(r.get("condition_id") or []):
            condition = conditions.get(_num(cid), {})
            overrides = r.get("target_count") or []
            target = _num(overrides[index]) if index < len(overrides) else 0
            category, targets = _num(condition.get("condition_category")), set(condition.get("condition1") or [])
            if not condition.get("description"):
                problems.append(f"目标 {cid} 没有文字")
            if category not in (KILL_MONSTER, LEVEL_UP, COMPLETE_MISSION):
                problems.append(f"目标 {cid} 的类别 {category} 没有进度来源")
            elif category == KILL_MONSTER and (not monsters or targets - monsters):
                problems.append(f"目标 {cid} 的怪物 {sorted(targets - monsters)} 不在任何打得到又算进度的副本里")
            elif category == LEVEL_UP and (target or _num(condition.get("target_count"))) > max_level:
                problems.append(f"目标 {cid} 的等级超过满级 {max_level}")
        # 沿 next_mission_id 走一遍:每一环都要存在、同一条线,走回自己就是成环
        line, seen, queue = (r.get("mission_type"), r.get("mission_sub_type")), set(), list(r.get("next_mission_id") or [])
        while queue:
            following = _num(queue.pop())
            step = missions.get(following)
            if step is None or (step.get("mission_type"), step.get("mission_sub_type")) != line or following == mid:
                problems.append(f"接续任务 {following} 不存在、不在同一条线或绕回了自己")
            elif following not in seen:
                seen.add(following)
                queue.extend(step.get("next_mission_id") or [])
        if problems:
            add_finding("Mission", mid, "MISSION_CONTENT", "HIGH", "row", problems, "按 docs/planning/mission-and-reward-content-v1.md 7.3 逐条改")

    # Class.skill 的初始技能必须是本职业的：建角只核对职业在不在表里，配成调试占位技能（Skill 1..14）就等于发给玩家。
    # Skill 1..14 的行本身不算问题：只有实时施法流程的单测用它们，C++ 对任何职业都不启用（player_skill.cpp IsActiveFor）
    skill_by_id = bundle.by_id("Skill")
    for r in bundle.rows("Class"):
        seeds = [int(s) for s in (r.get("skill") or []) if s]
        if not seeds or any(int(skill_by_id.get(s, {}).get("class_id", 0) or 0) != int(r["id"]) for s in seeds):
            add_finding(
                "Class",
                r["id"],
                "PLACEHOLDER_DATA",
                "HIGH",
                "skill",
                str(seeds),
                f"职业 {r['id']} 的初始技能不是本职业的技能；没做完的职业不要留在 Class 表里，改过的客户端能选中它建角",
            )

    # 经典副本 1 → 2 → 3 逐本变强：后一本最弱的怪，力量不该低于前一本最强的怪。
    # 只看副本真在用的怪：按怪物编号比会把没有副本用的 10、15 号算进来，误报 3 号副本倒挂；强度合不合适由仿真的打怪场景量
    m_by_id, d_by_id = bundle.by_id("Monster"), bundle.by_id("Dungeon")
    strongest = 0
    for did in (1, 2, 3):
        strengths = [int(m_by_id[m]["strength"]) for m in (d_by_id.get(did, {}).get("monster") or []) if m]
        if strengths and min(strengths) < strongest:
            add_finding(
                "Monster",
                f"Dungeon {did}",
                "CURVE_REGRESSION",
                "HIGH",
                "strength",
                f"Dungeon {did} strengths={strengths}, strongest monster of the previous dungeon={strongest}",
                "经典副本后一本的怪比前一本弱，调 Monster.strength 让三本逐本变强",
            )
        strongest = max([strongest, *strengths])

    for schema in sorted((DATA_DIR / "schema").glob("*_table.proto")):
        text = schema.read_text(encoding="utf-8")
        sheet = re.search(r'\(cfg_sheet\)\s*=\s*"(\w+)"', text)
        table = sheet.group(1) if sheet else schema.name
        # 空 owner 的列导表时整列丢掉,策划填的值进不了游戏,导表器只打一行提醒
        if dropped := columns_without_owner(text):
            add_finding(table, "schema", "SCHEMA_WARNING", "MEDIUM", "cfg_owner", dropped,
                        f"在 {schema.name} 里给这些列填 owner,没人读的列或表就删掉")
        if misnamed := daily_columns_noted_weekly(text):
            add_finding(table, "schema", "SCHEMA_WARNING", "MEDIUM", "daily", misnamed,
                        f"{schema.name} 的列名和说明对不上:按周计的列改名 weekly_*,字段号不变,表头一起改")

    # Compute per-table summary verdicts
    findings_by_table: dict[str, list[dict[str, Any]]] = {}
    for f in findings:
        findings_by_table.setdefault(f["table"].split("/")[0], []).append(f)

    for entry in table_inventory:
        t = entry["table"]
        tf = findings_by_table.get(t, [])
        if any(x["severity"] in ("CRITICAL", "HIGH") for x in tf):
            entry["verdict"] = "FAIL_OR_ACTION_REQUIRED"
        elif tf:
            entry["verdict"] = "WARN"
        else:
            entry["verdict"] = "PASS"
        entry["finding_count"] = len(tf)

    verdict_counts = {
        "total_tables": len(table_inventory),
        "pass": sum(1 for e in table_inventory if e["verdict"] == "PASS"),
        "warn": sum(1 for e in table_inventory if e["verdict"] == "WARN"),
        "action_required": sum(1 for e in table_inventory if e["verdict"] == "FAIL_OR_ACTION_REQUIRED"),
    }

    return {
        "verdict_counts": verdict_counts,
        "findings": findings,
        "keyword_hits": keyword_hits[:50],
        "table_inventory": table_inventory,
    }
