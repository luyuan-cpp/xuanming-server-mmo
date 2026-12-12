#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""群仙问道赛「海选没打满参与保底场次的队不进淘汰赛」(docs/planning/season-team-tournament-v1.md 第九节 9.6)的文案补丁。

规则改了,界面上讲淘汰赛资格的四句文案跟着改:海选说明补上打满保底场次才有淘汰赛资格,
「有效报名战队」改成「海选达标战队」(达标 = 海选打满 participation_min_matches 场)。
只改 UiText_Ui.xlsx 里这四行的 zh_cn / en,ID 与常量名不动,客户端引用不变。
幂等:已是新文案就只报告、不改文件;既不是旧文案也不是新文案(别人改过)就中止,不覆盖。
多个窗口会同时改这张表:保存前核对文件在载入后没被改过(同 tournament_level_tip_xlsx_patch.py),改过就中止,重跑即可。

用法(仓库根目录):python tools/scripts/tournament_knockout_entry_text_xlsx_patch.py [--dry-run]
之后照常导表(dev.bat gen),客户端的本地化数据才换成新文案。
"""

from __future__ import annotations

import argparse
import hashlib
from pathlib import Path

import openpyxl

REPO_ROOT = Path(__file__).resolve().parents[2]
UI_TEXT_XLSX = REPO_ROOT / "data" / "localization" / "UiText_Ui.xlsx"
# (永久 ID, 常量名, (旧中文, 旧英文), (新中文, 新英文))
TEXTS: list[tuple[int, str, tuple[str, str], tuple[str, str]]] = [
    (404628, "UI_TOURNAMENT_0074",
     ("{0} 人首发 + {1} 名替补，全服跨区自由组队。海选 7 天宽窗，打满 {2} 场即得参赛保底。",
      "{0} Starters + {1} Subs, cross-server teaming. 7-day open qualifiers; play {2} matches for guaranteed rewards."),
     ("{0} 人首发 + {1} 名替补，全服跨区自由组队。海选 7 天宽窗，打满 {2} 场即得参赛保底与淘汰赛资格。",
      "{0} Starters + {1} Subs, cross-server teaming. 7-day open qualifiers; play {2} matches for guaranteed rewards and playoff eligibility.")),
    (404649, "UI_TOURNAMENT_0095",
     ("本季有效报名战队不足 2 支，未开启淘汰赛；完赛战队将按保底档发奖。",
      "Under 2 valid teams; playoffs cancelled. Participating teams get baseline rewards."),
     ("本季海选达标战队不足 2 支，未开启淘汰赛；完赛战队将按保底档发奖。",
      "Under 2 teams met the qualifier minimum; playoffs cancelled. Participating teams get baseline rewards.")),
    (404730, "UI_TOURNAMENT_0176",
     ("海选积分赛结束后将按实际有效报名队数自动生成 2 / 4 / 8 / 16 强单败淘汰签表。",
      "A 2/4/8/16 single-elimination bracket will generate after qualifiers based on valid teams."),
     ("海选积分赛结束后将按海选达标（打满保底场次）的战队数自动生成 2 / 4 / 8 / 16 强单败淘汰签表。",
      "A 2/4/8/16 single-elimination bracket will generate after qualifiers from teams that met the qualifier minimum.")),
    (404731, "UI_TOURNAMENT_0177",
     ("本赛季有效报名战队不足 2 支，未开启淘汰赛；已完赛战队将直接按保底档发放赛季奖励。",
      "Under 2 valid teams; playoffs cancelled. Active teams receive baseline season rewards."),
     ("本赛季海选达标战队不足 2 支，未开启淘汰赛；已完赛战队将直接按保底档发放赛季奖励。",
      "Under 2 teams met the qualifier minimum; playoffs cancelled. Active teams receive baseline season rewards.")),
]


def digest(path: Path) -> str:
    return hashlib.sha256(path.read_bytes()).hexdigest()


def main() -> None:
    parser = argparse.ArgumentParser(description="Rewrite the tournament knockout entry texts in UiText_Ui.xlsx")
    parser.add_argument("--dry-run", action="store_true", help="report what would change without writing")
    args = parser.parse_args()

    loaded = digest(UI_TEXT_XLSX)
    wb = openpyxl.load_workbook(UI_TEXT_XLSX)
    ws = wb.worksheets[0]
    cols = {str(ws.cell(1, c).value).strip(): c for c in range(1, ws.max_column + 1) if ws.cell(1, c).value}
    missing = [name for name in ("id", "const_name", "zh_cn", "en") if name not in cols]
    if missing:
        raise SystemExit(f"{UI_TEXT_XLSX.name}: header columns {missing} not found")
    rows = {ws.cell(r, cols["id"]).value: r for r in range(3, ws.max_row + 1) if isinstance(ws.cell(r, cols["id"]).value, int)}

    todo: list[tuple[int, str, tuple[str, str]]] = []
    for text_id, name, old, new in TEXTS:
        row = rows.get(text_id)
        if row is None or ws.cell(row, cols["const_name"]).value != name:
            raise SystemExit(f"{UI_TEXT_XLSX.name}: row for {name} / id {text_id} not found")
        got = (ws.cell(row, cols["zh_cn"]).value, ws.cell(row, cols["en"]).value)
        if got == new:
            continue
        if got != old:
            raise SystemExit(f"{UI_TEXT_XLSX.name}: {name} reads {got!r}, neither the old nor the new text; refusing to overwrite")
        todo.append((row, name, new))
    if not todo:
        print(f"[ALREADY CURRENT] {UI_TEXT_XLSX.name}: all {len(TEXTS)} texts current; file unchanged")
        return
    names = [name for _, name, _ in todo]
    print(f"{UI_TEXT_XLSX.name}: rewriting {names}")
    if args.dry_run:
        print(f"[dry-run] {UI_TEXT_XLSX.name} not written")
        return

    for row, _, (zh, en) in todo:
        ws.cell(row, cols["zh_cn"], zh)
        ws.cell(row, cols["en"], en)
    # 整表写回会抹掉别人在这期间的改动,所以载入后文件变过就什么都不写。
    if digest(UI_TEXT_XLSX) != loaded:
        raise SystemExit(f"{UI_TEXT_XLSX.name} was changed by another process after this script loaded it; nothing was written, rerun this script")
    wb.save(UI_TEXT_XLSX)

    check = openpyxl.load_workbook(UI_TEXT_XLSX).worksheets[0]
    for row, name, new in todo:
        got = (check.cell(row, cols["zh_cn"]).value, check.cell(row, cols["en"]).value)
        if got != new:
            raise SystemExit(f"{UI_TEXT_XLSX.name}: read-back mismatch for {name} at row {row}: {got!r}")
    print(f"[OK] {UI_TEXT_XLSX.name}: {names} rewritten")


if __name__ == "__main__":
    main()
