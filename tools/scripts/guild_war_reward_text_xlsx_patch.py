#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""帮战结算页文案对齐 2026-12-07 奖励口径的 UiText_Ui.xlsx 补丁。

额外奖励横幅(UI_GUILD_0154~0157)的数额改为胜方首人这一局全部额外奖励的合计:撕单时是「一半托管 + 反杀赏金」,
同局叠了终结连胜 / 破旗首功时也一并计入;旧文案只点名一项来源(如「没收赏金 +X」),数额对不上。
660 材料行(UI_GUILD_0159)按本局实际可交易份数显示,不再写死「全绑定自用」。
口径见 docs/planning/guild-play-v2-implementation-plan.md「帮战奖励数值对齐策划表」。

按 const_name 定位行:当前中文是旧文案才改,已是新文案就跳过(幂等);都不是说明有人改过这一行,报错退出、不覆盖。
写法同 economy_95to5_time_value_xlsx_patch.py:从磁盘载入 → 改 → 保存 → 读回核对。

用法(仓库根目录):python tools/scripts/guild_war_reward_text_xlsx_patch.py [--dry-run]
之后照常导表(dev.bat gen),客户端 UiTextIds 注释与多语言数据随之更新。
"""

from __future__ import annotations

import argparse
import sys
from pathlib import Path

try:
    import openpyxl
except ImportError as exc:  # pragma: no cover
    sys.exit(f"openpyxl is required: {exc}")
from xlsx_atomic_save import file_digest, save_unless_changed

UI_XLSX = Path(__file__).resolve().parents[2] / "data" / "localization" / "UiText_Ui.xlsx"

# const_name -> (旧中文, 新中文, 新英文)
UPDATES: dict[str, tuple[str, str, str]] = {
    "UI_GUILD_0154": (
        "追杀成功，替帮雪耻！领走托管赏金 +{0} 银两",
        "追杀成功，替帮雪耻！领走托管赏金，本局额外奖励 +{0} 银两",
        "Bounty Claimed! Escrow collected; extra rewards this battle +{0} Silver",
    ),
    "UI_GUILD_0155": (
        "反杀追兵成功！获得反杀赏金 +{0} 银两",
        "反杀追兵成功！获得反杀赏金，本局额外奖励 +{0} 银两",
        "Hunter Defeated! Counter bounty claimed; extra rewards this battle +{0} Silver",
    ),
    "UI_GUILD_0156": (
        "连退追兵，撕毁追杀令！没收赏金 +{0} 银两",
        "连退追兵，撕毁追杀令！没收一半托管赏金，本局额外奖励 +{0} 银两",
        "Hunters Repelled! Bounty torn up, half the escrow seized; extra rewards this battle +{0} Silver",
    ),
    "UI_GUILD_0157": (
        "破旗首功！击溃敌方灵脉战旗 +{0} 帮贡 / +{1} 银两",
        "破旗首功！击溃敌方灵脉战旗，本局额外奖励 +{0} 帮贡 / +{1} 银两",
        "Banner Breaker! Extra rewards this battle +{0} Contrib / +{1} Silver",
    ),
    "UI_GUILD_0159": (
        "660 首套装备材料：+{0} 份（全绑定自用）",
        "660 首套装备材料：+{0} 份（含可交易 {1} 份）",
        "660 Starter Mats: +{0} ({1} tradable)",
    ),
}


def header_index(ws) -> dict[str, int]:
    cols = {}
    for c in range(1, ws.max_column + 1):
        v = ws.cell(1, c).value
        if isinstance(v, str) and v.strip():
            cols[v.strip()] = c
    for need in ("const_name", "zh_cn", "en"):
        if need not in cols:
            sys.exit(f"UiText_Ui.xlsx: header column {need} not found")
    return cols


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument("--dry-run", action="store_true")
    args = parser.parse_args()

    loaded_digest = file_digest(UI_XLSX)
    wb = openpyxl.load_workbook(UI_XLSX)
    ws = wb.worksheets[0]
    cols = header_index(ws)
    rows: dict[str, int] = {}
    for r in range(3, ws.max_row + 1):
        name = ws.cell(r, cols["const_name"]).value
        if isinstance(name, str) and name.strip() in UPDATES:
            if name.strip() in rows:
                sys.exit(f"UiText_Ui.xlsx: const_name {name.strip()} appears twice (rows {rows[name.strip()]} and {r})")
            rows[name.strip()] = r
    missing = sorted(set(UPDATES) - set(rows))
    if missing:
        sys.exit(f"UiText_Ui.xlsx: const_name rows not found: {missing}")

    changed = []
    for name, (old_zh, new_zh, new_en) in UPDATES.items():
        r = rows[name]
        cur_zh = ws.cell(r, cols["zh_cn"]).value
        cur_en = ws.cell(r, cols["en"]).value
        if cur_zh == new_zh and cur_en == new_en:
            continue
        if cur_zh not in (old_zh, new_zh):
            sys.exit(f"UiText_Ui.xlsx: {name} zh_cn has been edited by someone else ({cur_zh!r}); refusing to overwrite")
        ws.cell(r, cols["zh_cn"]).value = new_zh
        ws.cell(r, cols["en"]).value = new_en
        changed.append(name)

    if not changed:
        print("UiText_Ui.xlsx: guild war reward texts already up to date")
        return
    if args.dry_run:
        print(f"UiText_Ui.xlsx: would update {changed}")
        return
    save_unless_changed(wb, UI_XLSX, loaded_digest)

    check = openpyxl.load_workbook(UI_XLSX, read_only=True).worksheets[0]
    got = {}
    for row in check.iter_rows(min_row=3, values_only=True):
        name = row[cols["const_name"] - 1]
        if name in UPDATES:
            got[name] = (row[cols["zh_cn"] - 1], row[cols["en"] - 1])
    for name, (_, new_zh, new_en) in UPDATES.items():
        if got.get(name) != (new_zh, new_en):
            sys.exit(f"UiText_Ui.xlsx: read-back mismatch for {name}: {got.get(name)!r}")
    print(f"UiText_Ui.xlsx: updated {changed}")


if __name__ == "__main__":
    main()
