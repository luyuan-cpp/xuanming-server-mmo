#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""宗师代打 / 代制「收费比买家看到的报价高」的提示码(docs/design/team-system.md §F.2 末「按成员关系放行或定价」)的配表补丁。

1. Tip.xlsx:在 //equip_error 段末尾追加一条码(已有码号不变)。码名沿用 EquipProxy* 前缀:装备代打与典籍代制共用,
   与 EquipProxyMasterUnavailable 同一做法。
2. TipText.xlsx:末尾追加这条码的英文译文(按码名精确匹配,未填会回退中文)。
3. UiText_Game.xlsx:追加客户端显示这条码用的文案(PlayerFeaturesClient.DescribeEquipTip 与 SkillBookMapper.DescribeTip
   按码查界面文案,查不到只显示编号)。
写法同 tournament_level_tip_xlsx_patch.py:码名全表唯一才写 → 插在段尾 → 保存 → 读回核对。
幂等:已是目标内容就只报告、不改文件;同名或同号已被别的内容占用就中止,不覆盖。
多个窗口会同时改这几张表:保存前核对文件在载入后没被改过,改过就中止,重跑即可。

用法(仓库根目录):python tools/scripts/craft_proxy_fee_changed_tip_xlsx_patch.py [--dry-run]
之后照常导表(dev.bat gen),scene 引用的 kEquipProxyFeeChanged 和客户端的 UiTextIds 才有定义;
Tip.xlsx 改了,客户端也要照 docs/rules/proto-and-tables.md 第 2 节重新生成。
"""

from __future__ import annotations

import argparse
import json
from pathlib import Path

import openpyxl
from xlsx_atomic_save import file_digest, save_unless_changed

REPO_ROOT = Path(__file__).resolve().parents[2]
TIP_XLSX = REPO_ROOT / "data" / "tip" / "Tip.xlsx"
LOC_DIR = REPO_ROOT / "data" / "localization"
TIP_TEXT_XLSX = LOC_DIR / "TipText.xlsx"
UI_TEXT_XLSX = LOC_DIR / "UiText_Game.xlsx"
UI_TEXT_LEDGER = REPO_ROOT / "tools" / "data_table_exporter" / "state" / "localization" / "uitext_ids.json"
GROUP = "//equip_error"
# (码名, 中文, 英文)
TIPS: list[tuple[str, str, str]] = [
    ("EquipProxyFeeChanged", "代打手工费已变化,请刷新后再试",
     "The proxy crafting fee has changed. Please refresh and try again."),
]
# (永久 ID, 常量名, 中文, 英文);ID 取写脚本时全部 UiText 表与台账里的下一个空号。
UI_TEXTS: list[tuple[int, str, str, str]] = [
    (304064, "GAME_PLAYERFEATURES_0186", "代打手工费已变化，请刷新后再试",
     "The proxy crafting fee has changed. Please refresh and try again."),
]
UI_TEXT_MODULE = "Game_PlayerFeatures"
UI_TEXT_SOURCE = "Game/PlayerFeatures/PlayerFeaturesClient.cs"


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
    loaded = file_digest(TIP_XLSX)
    wb = openpyxl.load_workbook(TIP_XLSX)
    ws = wb.active
    existing = names_by_row(ws)
    present = [name for name, _, _ in TIPS if name in existing]
    if len(present) == len(TIPS):
        for name, text, _ in TIPS:
            if ws.cell(existing[name], 2).value != text:
                raise SystemExit(f"Tip.xlsx: {name} already exists with another text; refusing to overwrite")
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
    save_unless_changed(wb, TIP_XLSX, loaded)

    check = openpyxl.load_workbook(TIP_XLSX).active
    after = names_by_row(check)
    for offset, (name, text, _) in enumerate(TIPS):
        row = insert_at + offset
        if after.get(name) != row or check.cell(row, 2).value != text or check.cell(row, 3).value is not None:
            raise SystemExit(f"Tip.xlsx: read-back mismatch for {name} at row {row}")
    if len(after) != len(existing) + len(TIPS) or any(after.get(name) is None for name in existing):
        raise SystemExit("Tip.xlsx: read-back lost or duplicated existing codes")
    print(f"[OK] Tip.xlsx: {', '.join(name for name, _, _ in TIPS)} appended to {GROUP}")


def patch_tip_text(dry_run: bool) -> None:
    loaded = file_digest(TIP_TEXT_XLSX)
    wb = openpyxl.load_workbook(TIP_TEXT_XLSX)
    ws = wb.worksheets[0]
    cols = {str(ws.cell(1, c).value).strip(): c for c in range(1, ws.max_column + 1) if ws.cell(1, c).value}
    missing = [name for name in ("tip_name", "en", "comment") if name not in cols]
    if missing:
        raise SystemExit(f"{TIP_TEXT_XLSX.name}: header columns {missing} not found")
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
    row = max((r for r in range(1, ws.max_row + 1) if ws.cell(r, 1).value not in (None, "")), default=0) + 1
    print(f"{TIP_TEXT_XLSX.name}: appending {[name for name, _, _ in todo]} at row {row}")
    if dry_run:
        print(f"[dry-run] {TIP_TEXT_XLSX.name} not written")
        return
    for offset, (name, zh, en) in enumerate(todo):
        ws.cell(row + offset, cols["tip_name"], name)
        ws.cell(row + offset, cols["en"], en)
        ws.cell(row + offset, cols["comment"], zh)
    save_unless_changed(wb, TIP_TEXT_XLSX, loaded)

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

    loaded = file_digest(UI_TEXT_XLSX)
    wb = openpyxl.load_workbook(UI_TEXT_XLSX)
    ws = wb.worksheets[0]
    cols = {str(ws.cell(1, c).value).strip(): c for c in range(1, ws.max_column + 1) if ws.cell(1, c).value}
    keys = ("id", "const_name", "module", "zh_cn", "en", "comment")
    missing = [name for name in keys if name not in cols]
    if missing:
        raise SystemExit(f"{UI_TEXT_XLSX.name}: header columns {missing} not found")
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
    row = max((r for r in range(1, ws.max_row + 1) if ws.cell(r, 1).value not in (None, "")), default=0) + 1
    print(f"{UI_TEXT_XLSX.name}: appending {[name for _, name, _, _ in todo]} at row {row}")
    if dry_run:
        print(f"[dry-run] {UI_TEXT_XLSX.name} not written")
        return
    for offset, (text_id, name, zh, en) in enumerate(todo):
        values = {"id": text_id, "const_name": name, "module": UI_TEXT_MODULE, "zh_cn": zh, "en": en, "comment": UI_TEXT_SOURCE}
        for key, value in values.items():
            ws.cell(row + offset, cols[key], value)
    save_unless_changed(wb, UI_TEXT_XLSX, loaded)

    check = openpyxl.load_workbook(UI_TEXT_XLSX).worksheets[0]
    for offset, (text_id, name, zh, en) in enumerate(todo):
        got = tuple(check.cell(row + offset, cols[key]).value for key in keys)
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
