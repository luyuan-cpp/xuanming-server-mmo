#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""高阶装备强化 +11~+15 与官方 7:3 双轨（docs/planning/equipment-enhance-v2-plus15-and-7to3.md）幂等 xlsx 补丁。

用法（在 xuanming-server-mmo-cpp 根目录执行）：
    python tools/scripts/equip_enhance_plus15_7to3_xlsx_patch.py
"""

from __future__ import annotations

import sys
from pathlib import Path

try:
    import openpyxl
except ImportError as exc:  # pragma: no cover
    sys.exit(f"openpyxl is required: {exc}")
from xlsx_atomic_save import file_digest, save_unless_changed

REPO_ROOT = Path(__file__).resolve().parents[2]
DATA_DIR = REPO_ROOT / "data"
HEADER_ROW = 1
COMMENT_ROW = 5
DATA_BEGIN_ROW = 6

REFINE_TALISMAN_ID = 3421
REFINE_TALISMAN_ICON = "UI/Ugui/CraftQualitySkill/Icons/item_star_guarantee_charm"

# +11..+15 官方 7:3 双轨强化表（30/45/68/101/152 等价，×1.5，+1%/级至 +25%，10% 概率 + 20 保底不掉级）
HIGH_ENHANCE_ROWS = [
    # id,   bonus, rate, fail_loss, gold, mat_id, mat_cnt, profile, level, pity, extra_id, extra_cnt
    (1011, 2100, 1000, 0, 0, 3002,  9, 1, 11, 20, REFINE_TALISMAN_ID,  21),
    (1012, 2200, 1000, 0, 0, 3002, 14, 1, 12, 20, REFINE_TALISMAN_ID,  31),
    (1013, 2300, 1000, 0, 0, 3002, 20, 1, 13, 20, REFINE_TALISMAN_ID,  48),
    (1014, 2400, 1000, 0, 0, 3002, 30, 1, 14, 20, REFINE_TALISMAN_ID,  71),
    (1015, 2500, 1000, 0, 0, 3002, 46, 1, 15, 20, REFINE_TALISMAN_ID, 106),
]

SPIRIT_SHOP_ROWS = [
    dict(
        id=205,
        tab_id=2,
        sort_order=50,
        enabled=1,
        name="天工淬灵符（60枚）",
        description="仅自用绑定高阶强化配套符箓：含 60 枚天工淬灵符（锚价 1 灵石/枚），配合百炼石用于 V1 装备 +11 至 +15 精进，免费二阶段蓄水池亦可自选获取，不突破战力上限。",
        icon_key=REFINE_TALISMAN_ICON,
        currency_type=1,
        price=60,
        max_buy_per_request=20,
        item_id_1=REFINE_TALISMAN_ID,
        item_count_1=60,
        item_bound_1=1,
        item_id_2=0,
        item_count_2=0,
        item_bound_2=0,
        limit_reset_kind=0,
        limit_count=0,
        limit_group_id=0,
        limit_group_weight=0,
        badge_text="高阶配套",
        start_time_ms=0,
        end_time_ms=0,
        grant_mode=0,
        item_id_3=0,
        item_count_3=0,
        item_bound_3=0,
        item_id_4=0,
        item_count_4=0,
        item_bound_4=0,
        original_price=0,
        min_level=0,
        max_level=0,
    ),
    dict(
        id=206,
        tab_id=2,
        sort_order=60,
        enabled=1,
        name="天工淬灵符匣（300枚）",
        description="仅自用绑定高阶强化配套符箓：含 300 枚天工淬灵符（锚价 1 灵石/枚），配合百炼石用于 V1 装备 +11 至 +15 精进，免费二阶段蓄水池亦可自选获取，不突破战力上限。",
        icon_key=REFINE_TALISMAN_ICON,
        currency_type=1,
        price=300,
        max_buy_per_request=10,
        item_id_1=REFINE_TALISMAN_ID,
        item_count_1=300,
        item_bound_1=1,
        item_id_2=0,
        item_count_2=0,
        item_bound_2=0,
        limit_reset_kind=0,
        limit_count=0,
        limit_group_id=0,
        limit_group_weight=0,
        badge_text="精进直达",
        start_time_ms=0,
        end_time_ms=0,
        grant_mode=0,
        item_id_3=0,
        item_count_3=0,
        item_bound_3=0,
        item_id_4=0,
        item_count_4=0,
        item_bound_4=0,
        original_price=0,
        min_level=0,
        max_level=0,
    ),
]


def header_index(ws) -> dict[str, int]:
    idx: dict[str, int] = {}
    for c in range(1, ws.max_column + 1):
        val = ws.cell(HEADER_ROW, c).value
        if val is not None and str(val).strip():
            idx[str(val).strip()] = c
    return idx


def find_row_by_id(ws, target_id: int) -> int | None:
    for r in range(DATA_BEGIN_ROW, ws.max_row + 1):
        v = ws.cell(r, 1).value
        if v is not None and int(v) == target_id:
            return r
    return None


def patch_item_xlsx() -> None:
    path = DATA_DIR / "Item.xlsx"
    loaded_digest = file_digest(path)
    wb = openpyxl.load_workbook(path)
    ws = wb.active
    cols = header_index(ws)
    row_idx = find_row_by_id(ws, REFINE_TALISMAN_ID)
    if row_idx is None:
        row_idx = ws.max_row + 1
    values = {
        "id": REFINE_TALISMAN_ID,
        "max_stack_size": 9999,
        "equip_kind": 0,
        "battle_usable": 0,
        "battle_heal_hp": 0,
        "battle_heal_mp": 0,
        "name": "天工淬灵符",
        "description": "仅自用绑定高阶强化配套符箓：用于 V1 基础装备 +11 至 +15 强化（与市场百炼石 3:7 配套），免费二阶段蓄水池每周可同步自选领取，也可于灵石百宝阁直接补齐提速，不突破免费同战力上限。",
        "icon_key": REFINE_TALISMAN_ICON,
        "equip_level": 0,
        "equip_class": 0,
        "affix_pool": 0,
        "affix_rule": 0,
        "equip_profile": 0,
        "forge_material_id": 0,
        "forge_material_count": 0,
        "artifact_id": 0,
    }
    for key, val in values.items():
        if key not in cols:
            sys.exit(f"Item.xlsx missing expected column: {key}")
        ws.cell(row_idx, cols[key]).value = val
    save_unless_changed(wb, path, loaded_digest)
    print(f"Patched {path.name}: item {REFINE_TALISMAN_ID} at row {row_idx}")


def patch_equip_enhance_xlsx() -> None:
    path = DATA_DIR / "EquipEnhance.xlsx"
    loaded_digest = file_digest(path)
    wb = openpyxl.load_workbook(path)
    ws = wb.active
    cols = header_index(ws)

    # 1. 确保新增列 extra_material_id / extra_material_count 位于末尾
    for col_name, comment in (
        ("extra_material_id", "第二配套材料物品（0=不需要）"),
        ("extra_material_count", "第二配套材料数量（成败都扣）"),
    ):
        if col_name not in cols:
            c = ws.max_column + 1
            ws.cell(HEADER_ROW, c).value = col_name
            ws.cell(COMMENT_ROW, c).value = comment
            cols[col_name] = c

    # 2. 既有行（1..12 与 1001..1010）缺失新列处填 0
    for r in range(DATA_BEGIN_ROW, ws.max_row + 1):
        rid = ws.cell(r, 1).value
        if rid is None:
            continue
        if ws.cell(r, cols["extra_material_id"]).value is None:
            ws.cell(r, cols["extra_material_id"]).value = 0
        if ws.cell(r, cols["extra_material_count"]).value is None:
            ws.cell(r, cols["extra_material_count"]).value = 0

    # 3. 幂等写入 1011..1015 (+11..+15)
    col_order = [
        "id", "bonus_permyriad", "success_rate", "fail_level_loss", "cost_gold",
        "material_id", "material_count", "profile_id", "level", "pity_limit",
        "extra_material_id", "extra_material_count",
    ]
    for entry in HIGH_ENHANCE_ROWS:
        row_id = entry[0]
        r = find_row_by_id(ws, row_id)
        if r is None:
            r = ws.max_row + 1
        for k, v in zip(col_order, entry):
            ws.cell(r, cols[k]).value = v

    save_unless_changed(wb, path, loaded_digest)
    print(f"Patched {path.name}: updated +11..+15 (ids 1011..1015) with dual-track 7:3 materials")


def patch_spirit_shop_xlsx() -> None:
    path = DATA_DIR / "SpiritShopGoods.xlsx"
    loaded_digest = file_digest(path)
    wb = openpyxl.load_workbook(path)
    ws = wb.active
    cols = header_index(ws)
    for row_data in SPIRIT_SHOP_ROWS:
        r = find_row_by_id(ws, row_data["id"])
        if r is None:
            r = ws.max_row + 1
        for k, v in row_data.items():
            if k not in cols:
                sys.exit(f"SpiritShopGoods.xlsx missing expected column: {k}")
            ws.cell(r, cols[k]).value = v
    save_unless_changed(wb, path, loaded_digest)
    print(f"Patched {path.name}: added goods 205 (60x3421) and 206 (300x3421)")


def main() -> None:
    patch_item_xlsx()
    patch_equip_enhance_xlsx()
    patch_spirit_shop_xlsx()


if __name__ == "__main__":
    main()
