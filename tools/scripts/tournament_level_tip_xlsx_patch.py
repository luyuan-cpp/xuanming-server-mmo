#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""群仙问道赛参赛等级在服务端校验(docs/planning/season-team-tournament-v1.md 第八节)的配表补丁。

1. Tip.xlsx:在 //match_error 段末尾追加一条码(已有码号不变),写法同 jianghu_fee_pending_tip_xlsx_patch.py:
   从磁盘重新载入 → 码名全表唯一才写 → 插在段尾 → 保存 → 读回核对。
2. TipText.xlsx:末尾追加这条码的英文译文(按码名精确匹配,未填会回退中文)。
3. UiText_Game.xlsx:追加客户端 TournamentClient.DescribeTip 显示的两条文案,
   知道本季 min_level 时说清要几级,不知道时退回不带数字的一句。
幂等:已是目标内容就只报告、不改文件;同名或同号已被别的内容占用就中止,不覆盖。
多个窗口会同时改这几张表:保存前核对文件在载入后没被改过(同 trade_status_text_xlsx_patch.py),改过就中止,重跑即可。

用法(仓库根目录):python tools/scripts/tournament_level_tip_xlsx_patch.py [--dry-run]
之后照常导表(dev.bat gen),match 引用的 kMatchTournamentLevelTooLow 和客户端的 UiTextIds 才有定义;
Tip.xlsx 改了,客户端也要照 docs/rules/proto-and-tables.md 第 2 节重新生成。
"""

from __future__ import annotations

import argparse
import hashlib
import json
from pathlib import Path

import openpyxl

REPO_ROOT = Path(__file__).resolve().parents[2]
TIP_XLSX = REPO_ROOT / "data" / "tip" / "Tip.xlsx"
LOC_DIR = REPO_ROOT / "data" / "localization"
TIP_TEXT_XLSX = LOC_DIR / "TipText.xlsx"
UI_TEXT_XLSX = LOC_DIR / "UiText_Game.xlsx"
UI_TEXT_LEDGER = REPO_ROOT / "tools" / "data_table_exporter" / "state" / "localization" / "uitext_ids.json"
GROUP = "//match_error"
# (码名, 中文, 英文)
TIPS: list[tuple[str, str, str]] = [
    ("MatchTournamentLevelTooLow", "角色等级不足，暂不能参加群仙问道赛",
     "Your level is too low to join the Immortal Dao Tournament."),
]
# (永久 ID, 常量名, 中文, 英文);ID 取写脚本时全部 UiText 表与台账里的下一个空号。
UI_TEXTS: list[tuple[int, str, str, str]] = [
    (303949, "GAME_TOURNAMENT_0258", "角色达到 {0} 级才能参加群仙问道赛。", "Reach level {0} to join the Immortal Dao Tournament."),
    (303950, "GAME_TOURNAMENT_0259", "角色等级不足，暂不能参加群仙问道赛。", "Your level is too low to join the Immortal Dao Tournament."),
]
UI_TEXT_MODULE = "Game_Tournament"
UI_TEXT_SOURCE = "Game/Tournament/TournamentClient.cs"


def names_by_row(ws) -> dict[str, int]:
    out: dict[str, int] = {}
    for row in range(1, ws.max_row + 1):
        value = ws.cell(row, 1).value
        if isinstance(value, str) and value.strip() and not value.strip().startswith("//"):
            if value.strip() in out:
                raise SystemExit(f"Tip.xlsx: code name {value.strip()} appears twice (rows {out[value.strip()]} and {row}); fix the table first")
            out[value.strip()] = row
    return out


def group_end(ws) -> int:
    """返回本段之后第一行的行号:下一个段头(含预留号段的注释行),或本段是最后一段时最后一个非空行的下一行。"""
    inside = False
    last_filled = 0
    for row in range(1, ws.max_row + 1):
        value = ws.cell(row, 1).value
        if isinstance(value, str) and value.strip().startswith("//"):
            if value.strip().startswith(GROUP + " "):
                inside = True
            elif inside:
                return row
        if inside and value is not None and str(value).strip():
            last_filled = row
    if not inside:
        raise SystemExit(f"Tip.xlsx: cannot find the {GROUP} group")
    return last_filled + 1


def patch_tip(dry_run: bool) -> None:
    wb = openpyxl.load_workbook(TIP_XLSX)
    ws = wb.active
    existing = names_by_row(ws)
    present = [name for name, _, _ in TIPS if name in existing]
    if len(present) == len(TIPS):
        print(f"[ALREADY CURRENT] Tip.xlsx: {', '.join(present)} present; file unchanged")
        return
    if present:
        raise SystemExit(f"Tip.xlsx: only some of the codes are present ({present}); find out who added them before patching")

    insert_at = group_end(ws)
    print(f"Tip.xlsx: inserting {len(TIPS)} codes at the end of {GROUP} (row {insert_at})")
    if dry_run:
        print("[dry-run] Tip.xlsx not written")
        return
    if insert_at <= ws.max_row:
        ws.insert_rows(insert_at, len(TIPS))
    for offset, (name, text, _) in enumerate(TIPS):
        ws.cell(insert_at + offset, 1, name)
        ws.cell(insert_at + offset, 2, text)
    wb.save(TIP_XLSX)

    check = openpyxl.load_workbook(TIP_XLSX).active
    after = names_by_row(check)
    for offset, (name, text, _) in enumerate(TIPS):
        row = insert_at + offset
        if after.get(name) != row or check.cell(row, 2).value != text or check.cell(row, 3).value is not None:
            raise SystemExit(f"Tip.xlsx: read-back mismatch for {name} at row {row}")
    print(f"[OK] Tip.xlsx: {', '.join(name for name, _, _ in TIPS)} appended to {GROUP}")


def digest(path: Path) -> str:
    return hashlib.sha256(path.read_bytes()).hexdigest()


def save_unchanged_since(wb, path: Path, loaded_digest: str) -> None:
    # 整表写回会抹掉别人在这期间的改动,所以载入后文件变过就什么都不写。
    if digest(path) != loaded_digest:
        raise SystemExit(f"{path.name} was changed by another process after this script loaded it; nothing was written, rerun this script")
    wb.save(path)


def last_filled_row(ws) -> int:
    return max((r for r in range(1, ws.max_row + 1) if ws.cell(r, 1).value not in (None, "")), default=0)


def header_columns(ws, path: Path, need: tuple[str, ...]) -> dict[str, int]:
    cols = {str(ws.cell(1, c).value).strip(): c for c in range(1, ws.max_column + 1) if ws.cell(1, c).value}
    missing = [name for name in need if name not in cols]
    if missing:
        raise SystemExit(f"{path.name}: header columns {missing} not found")
    return cols


def patch_tip_text(dry_run: bool) -> None:
    loaded = digest(TIP_TEXT_XLSX)
    wb = openpyxl.load_workbook(TIP_TEXT_XLSX)
    ws = wb.worksheets[0]
    cols = header_columns(ws, TIP_TEXT_XLSX, ("tip_name", "en", "comment"))
    rows = {str(ws.cell(r, cols["tip_name"]).value).strip(): r
            for r in range(3, ws.max_row + 1) if ws.cell(r, cols["tip_name"]).value}
    todo = []
    for name, zh, en in TIPS:
        if name in rows:
            got = (ws.cell(rows[name], cols["en"]).value, ws.cell(rows[name], cols["comment"]).value)
            if got != (en, zh):
                raise SystemExit(f"{TIP_TEXT_XLSX.name}: {name} already exists as {got!r}; refusing to overwrite")
            continue
        todo.append((name, zh, en))
    if not todo:
        print(f"[ALREADY CURRENT] {TIP_TEXT_XLSX.name}: translations present; file unchanged")
        return
    row = last_filled_row(ws) + 1
    print(f"{TIP_TEXT_XLSX.name}: appending {[name for name, _, _ in todo]} at row {row}")
    if dry_run:
        print(f"[dry-run] {TIP_TEXT_XLSX.name} not written")
        return
    for offset, (name, zh, en) in enumerate(todo):
        ws.cell(row + offset, cols["tip_name"], name)
        ws.cell(row + offset, cols["en"], en)
        ws.cell(row + offset, cols["comment"], zh)
    save_unchanged_since(wb, TIP_TEXT_XLSX, loaded)

    check = openpyxl.load_workbook(TIP_TEXT_XLSX).worksheets[0]
    for offset, (name, zh, en) in enumerate(todo):
        got = tuple(check.cell(row + offset, cols[key]).value for key in ("tip_name", "en", "comment"))
        if got != (name, en, zh):
            raise SystemExit(f"{TIP_TEXT_XLSX.name}: read-back mismatch at row {row + offset}: {got!r}")
    print(f"[OK] {TIP_TEXT_XLSX.name}: translations appended")


def patch_ui_text(dry_run: bool) -> None:
    ledger = json.loads(UI_TEXT_LEDGER.read_text(encoding="utf-8"))["ids"]
    ledger_by_name = {name: int(text_id) for text_id, name in ledger.items()}
    # ID 与常量名在全部 UiText 表里唯一(导表器跨表校验),所以别的表里也不能有。
    taken_ids: dict[int, str] = {}
    taken_names: dict[str, int] = {}
    for path in sorted(LOC_DIR.glob("UiText*.xlsx")):
        if path == UI_TEXT_XLSX:
            continue
        ws = openpyxl.load_workbook(path, read_only=True).worksheets[0]
        for values in ws.iter_rows(min_row=3, max_col=2, values_only=True):
            if isinstance(values[0], int):
                taken_ids[values[0]] = path.name
            if isinstance(values[1], str) and values[1].strip():
                taken_names[values[1].strip()] = values[0]

    loaded = digest(UI_TEXT_XLSX)
    wb = openpyxl.load_workbook(UI_TEXT_XLSX)
    ws = wb.worksheets[0]
    cols = header_columns(ws, UI_TEXT_XLSX, ("id", "const_name", "module", "zh_cn", "en", "comment"))
    by_name: dict[str, int] = {}
    by_id: dict[int, int] = {}
    for r in range(3, ws.max_row + 1):
        if isinstance(ws.cell(r, cols["id"]).value, int):
            by_id[ws.cell(r, cols["id"]).value] = r
        if isinstance(ws.cell(r, cols["const_name"]).value, str):
            by_name[ws.cell(r, cols["const_name"]).value.strip()] = r
    todo = []
    for text_id, name, zh, en in UI_TEXTS:
        if name in by_name:
            r = by_name[name]
            got = tuple(ws.cell(r, cols[key]).value for key in ("id", "zh_cn", "en"))
            if got != (text_id, zh, en):
                raise SystemExit(f"{UI_TEXT_XLSX.name}: {name} already exists as {got!r}; refusing to overwrite")
            continue
        if text_id in by_id or text_id in taken_ids or name in taken_names:
            raise SystemExit(f"{name} / id {text_id} is already used by another UiText row; pick the next free id")
        if ledger.get(str(text_id), name) != name or ledger_by_name.get(name, text_id) != text_id:
            raise SystemExit(f"{name} / id {text_id} conflicts with the permanent id ledger {UI_TEXT_LEDGER.name}")
        todo.append((text_id, name, zh, en))
    if not todo:
        print(f"[ALREADY CURRENT] {UI_TEXT_XLSX.name}: texts present; file unchanged")
        return
    row = last_filled_row(ws) + 1
    print(f"{UI_TEXT_XLSX.name}: appending {[name for _, name, _, _ in todo]} at row {row}")
    if dry_run:
        print(f"[dry-run] {UI_TEXT_XLSX.name} not written")
        return
    for offset, (text_id, name, zh, en) in enumerate(todo):
        values = {"id": text_id, "const_name": name, "module": UI_TEXT_MODULE, "zh_cn": zh, "en": en, "comment": UI_TEXT_SOURCE}
        for key, value in values.items():
            ws.cell(row + offset, cols[key], value)
    save_unchanged_since(wb, UI_TEXT_XLSX, loaded)

    check = openpyxl.load_workbook(UI_TEXT_XLSX).worksheets[0]
    for offset, (text_id, name, zh, en) in enumerate(todo):
        got = tuple(check.cell(row + offset, cols[key]).value for key in ("id", "const_name", "module", "zh_cn", "en", "comment"))
        if got != (text_id, name, UI_TEXT_MODULE, zh, en, UI_TEXT_SOURCE):
            raise SystemExit(f"{UI_TEXT_XLSX.name}: read-back mismatch at row {row + offset}: {got!r}")
    print(f"[OK] {UI_TEXT_XLSX.name}: texts appended")


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument("--dry-run", action="store_true")
    args = parser.parse_args()
    patch_tip(args.dry_run)
    patch_tip_text(args.dry_run)
    patch_ui_text(args.dry_run)


if __name__ == "__main__":
    main()
