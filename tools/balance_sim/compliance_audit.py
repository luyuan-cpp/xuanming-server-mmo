"""Automated 84-table compliance, anti-chore ('像上班'), zero-P2W, ad-safety, and FK integrity auditor."""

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


def _classify_table(name: str) -> str:
    if name in ("Class", "Skill", "Buff", "Monster", "Dungeon", "PlayMode", "RankedPreset", "RankedRule", "Condition", "ActorActionState", "ActorActionCombatState"):
        return "COMBAT"
    if name.startswith("Attribute") or name in ("PlayerLevelExp", "Pet", "PetEntry", "PetRule", "PetTier"):
        return "PROGRESSION"
    if name.startswith("Equip") or name in ("Item", "SkillScrollCraft", "MysteryMerchantGoods", "MysteryMerchantRule", "MysteryMerchantSpot", "SpiritShopGoods", "SpiritShopLimitGroup", "BattleProgressionRule", "BattleProgressionReward", "Reward", "AfkPassRule", "TravelPassSeason", "TravelPassTier"):
        return "ECONOMY_&_SHOP"
    if name.startswith(("Guild", "Activity", "FestivalBeast", "Tournament", "Season", "TrialJournal")) or name in ("JianghuRule", "RewardedAdSlot", "Mission"):
        return "ACTIVITY_&_COMPLIANCE"
    if name in ("Test", "TestMultiKey", "GlobalVariable"):
        return "SYSTEM_/_LEGACY"
    return "WORLD_/_COSMETIC"


def audit_all_84_tables(bundle: TableBundle) -> dict[str, Any]:
    """Run exhaustive compliance, anti-chore, zero-P2W, and data-integrity checks over all 84 .xlsx files."""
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

    # 1. Raw openpyxl cell scan across ALL 84 .xlsx for prohibited/risky Chinese strings & header names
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

    # GuildDonate
    for r in bundle.rows("GuildDonate"):
        raw_hdr = bundle.raw_sheets["GuildDonate"].names
        if "daily_limit" in raw_hdr:
            add_finding(
                "GuildDonate",
                r["id"],
                "ANTI_CHORE_NAMING",
                "MEDIUM",
                "column:daily_limit",
                f"daily_limit={r.get('daily_limit')} (实际服务端按每周3次解释)",
                "列名建议重命名为 weekly_limit（同步三服/schema），防止后续误改回每日限次或引起客户端显示歧义",
            )

    # GuildActivity
    for r in bundle.rows("GuildActivity"):
        if int(r.get("daily_limit", 0) or 0) > 0:
            sev = "LOW" if not bool(r.get("enabled")) else "HIGH"
            add_finding(
                "GuildActivity",
                r["id"],
                "ANTI_CHORE_DORMANT",
                sev,
                "daily_limit / reward_id",
                f"enabled={r.get('enabled')}, daily_limit={r.get('daily_limit')}, reward_id={r.get('reward_id')}",
                "虽然 enabled=false，仍保留 daily_limit>0 且 reward_id 指向占位 Reward 表，建议清零 daily_limit=0 或改为 weekly_pool_limit，并修复 reward_id",
            )

    # RewardedAdSlot
    for r in bundle.rows("RewardedAdSlot"):
        if int(r.get("enabled", 0) or 0) != 0:
            add_finding("RewardedAdSlot", r["id"], "STORE_COMPLIANCE", "CRITICAL", "enabled", r.get("enabled"), "未完成合规与审核开关前必须保持 enabled=0")
        if int(r.get("currency_type", 0) or 0) != 3:
            add_finding("RewardedAdSlot", r["id"], "STORE_COMPLIANCE", "CRITICAL", "currency_type", r.get("currency_type"), "激励视频只允许发放不可交易绑定币 currency_type=3")
        if int(r.get("reward_amount", 0) or 0) == 0:
            add_finding(
                "RewardedAdSlot",
                r["id"],
                "DATA_HYGIENE_AD",
                "LOW",
                "reward_amount / daily_limit",
                f"reward_amount=0, daily_limit={r.get('daily_limit')}, reward_kind={r.get('reward_kind')}",
                "槽位 2/3/4 reward_amount=0 且列名仍叫 daily_limit；建议补实额或清理冗余行并将列名语义对齐周池 weekly_limit",
            )

    # SpiritShopGoods (95:5 & Starter Cap Integrity)
    for r in bundle.rows("SpiritShopGoods"):
        gid = int(r["id"])
        for slot in (1, 2, 3, 4):
            iid = int(r.get(f"item_id_{slot}", 0) or 0)
            icnt = int(r.get(f"item_count_{slot}", 0) or 0)
            bnd = int(r.get(f"item_bound_{slot}", 0) or 0)
            if iid > 0 and bnd != 1:
                add_finding("SpiritShopGoods", gid, "ZERO_P2W", "CRITICAL", f"item_bound_{slot}", bnd, "商城售出一切道具必须永久绑定 item_bound=1")
        # Check Festival Pack 401 bypassing Starter Limit Group 1 (300 units cap)
        if gid == 401 and int(r.get("limit_group_id", 0) or 0) == 0:
            has_mats = any(int(r.get(f"item_id_{s}", 0) or 0) in (3001, 3002) for s in (1, 2, 3, 4))
            if has_mats:
                add_finding(
                    "SpiritShopGoods",
                    401,
                    "ZERO_P2W_LIMIT_BYPASS",
                    "HIGH",
                    "limit_group_id / limit_group_weight",
                    "limit_group_id=0, 含 3001×60 + 3002×60 = 120 份",
                    "新春四喜大礼盒含 120 份打造/百炼材料但未纳入 limit_group_id=1（首套300份共享限额），可使微氪绕过首套限额多买 120 份（建议纳入 limit_group_id=1, weight=120 或将材料换为定星保底符/纯外观）",
                )

    # 3. Structural / FK / Legacy Placeholder Checks
    # Reward.xlsx placeholder check
    reward_rows = bundle.rows("Reward")
    if all(
        all(int(x.get("reward_item", 0) or 0) == 1 for x in (r.get("reward") or []))
        for r in reward_rows
    ):
        add_finding(
            "Reward",
            "1..7",
            "PLACEHOLDER_DATA",
            "HIGH",
            "reward",
            "全7行均指向 test item id=1 (equip_kind=1) x2",
            "Mission(1..17) 与 GuildActivity(2..3) 仍引用 Reward 1..7，需替换为真实绑定银两/经验/悟道残页等正式掉落条目",
        )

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

    # EquipEnhance legacy rows 1..12 vs V1 1001..1015
    legacy_enh = [r for r in bundle.rows("EquipEnhance") if int(r.get("profile_id", 0) or 0) == 0]
    if legacy_enh:
        add_finding(
            "EquipEnhance",
            "1..12",
            "LEGACY_DATA",
            "MEDIUM",
            "profile_id=0 / material_id=2001",
            f"存在 {len(legacy_enh)} 条旧版高额耗银(1,000~100,000)强化行与 V1 行(1001..1015)混表",
            "建议标注废弃或校验运行时不会向玩家掉落/开放 equip_profile=0 装备强化入口",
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

    # Test / TestMultiKey in production data/
    for test_tbl in ("Test", "TestMultiKey"):
        if bundle.rows(test_tbl):
            add_finding(
                test_tbl,
                "1..6",
                "TEST_TABLE_IN_PROD",
                "LOW",
                "all",
                f"{len(bundle.rows(test_tbl))} rows",
                "自动化测试夹具表与正式配表混放于 data/ 目录，建议打包发布管线排除或移至 test_data/",
            )

    # GlobalVariable empty owner columns
    gv_raw = bundle.raw_sheets.get("GlobalVariable")
    if gv_raw:
        empty_owners = [n for n, o in zip(gv_raw.names, gv_raw.owners) if n in ("to_uint32", "to_int32", "to_string", "to_float", "to_double") and not o]
        if empty_owners:
            add_finding(
                "GlobalVariable",
                "header/2..16",
                "SCHEMA_WARNING",
                "MEDIUM",
                "owner_row",
                f"{len(empty_owners)} value columns have empty owner & rows 2..16 all None",
                "GlobalVariable.xlsx 第3行 owner 留空导致导出时整列数值被丢弃并刷出 5 条告警，应按规则补齐 `server`/`all` 并清理空行 2..16",
            )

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
