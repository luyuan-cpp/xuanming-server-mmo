#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""go/match 不再下发展示文字之后，客户端要用的 UiText 条目（docs/design/localization-ui-text-system.md §八，2026-12-18）。

1. 残局荣誉称谓：服务端只发档位 1..4（go/match 的 puzzle.DeriveHonor），客户端按档位取文案。表里原有「奇局宗师」
   「破局国手」「残局初窥」，补上 2 档「妙手破局」、1 档「初试棋局」。「万象棋圣」GAME_TACTICALPUZZLE_0099 不再引用，
   留行、不回收 ID。
2. 观战交流与喝彩的占位名：服务端查不到名字时发空串，客户端显示「参战道友」「观战道友」。它占的是一个人的名字，
   英文改成单数。

按 const_name 幂等，可反复重跑；同名条目与这里不一致、或旧文案被别人改过，报错退出，不覆盖。
写表机制同 trade_status_text_xlsx_patch.py：载入 → 改 → 核对载入后没被别人改过 → 先写临时文件再原子替换 → 读回核对。
新条目的 ID 写表时才取（表与永久账本里该段最大值的下一个），与 client_hardcoded_text_xlsx_patch.py 同一个号段。

用法（仓库根目录）：python tools/scripts/match_display_text_xlsx_patch.py [--dry-run]
之后照常导表，客户端 UiTextIds 与多语言包随之更新。
"""

from __future__ import annotations

import argparse
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))

import openpyxl  # noqa: E402

from trade_status_text_xlsx_patch import LOC_DIR, header_index, load_ledger  # noqa: E402
from xlsx_atomic_save import file_digest, save_unless_changed  # noqa: E402  写表机制

WORKBOOK = "UiText_Game.xlsx"
ID_RANGE = (304001, 399999)
MODULE = "Game_TacticalPuzzle"
SOURCE = "Proto/TableText/MatchService.TableText.cs"

# (const_name, zh_cn, en)
ADDITIONS = [
    ("GAME_TACTICALPUZZLE_0125", "妙手破局", "Deft Solver"),
    ("GAME_TACTICALPUZZLE_0126", "初试棋局", "Puzzle Initiate"),
]

# const_name -> (旧中文, 旧英文, 新中文, 新英文)
UPDATES = {
    "GAME_BATTLE_0176": ("参战道友", "Combatants", "参战道友", "Combatant"),
    "GAME_BATTLE_0177": ("观战道友", "Spectators", "观战道友", "Spectator"),
}


def read_rows(path: Path, cols: dict[str, int]) -> dict[str, tuple]:
    """const_name -> (id, zh_cn, en)，从磁盘重新读，用来核对写进去的内容。"""
    found = {}
    for row in openpyxl.load_workbook(path, read_only=True).worksheets[0].iter_rows(min_row=3, values_only=True):
        name = row[cols["const_name"] - 1]
        if isinstance(name, str) and name.strip():
            found[name.strip()] = (row[cols["id"] - 1], row[cols["zh_cn"] - 1] or "", row[cols["en"] - 1] or "")
    return found


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument("--dry-run", action="store_true")
    args = parser.parse_args()

    path = LOC_DIR / WORKBOOK
    digest = file_digest(path)
    wb = openpyxl.load_workbook(path)
    ws = wb.worksheets[0]
    cols = header_index(ws, WORKBOOK)
    rows: dict[str, int] = {}
    ids: set[int] = set()
    for r in range(3, ws.max_row + 1):
        name = ws.cell(r, cols["const_name"]).value
        if isinstance(name, str) and name.strip():
            rows[name.strip()] = r
        if isinstance(ws.cell(r, cols["id"]).value, int):
            ids.add(ws.cell(r, cols["id"]).value)

    def texts(r: int) -> tuple[str, str]:
        return ws.cell(r, cols["zh_cn"]).value or "", ws.cell(r, cols["en"]).value or ""

    log = []
    for name, (old_zh, old_en, new_zh, new_en) in UPDATES.items():
        if name not in rows:
            sys.exit(f"{WORKBOOK}: {name} not found")
        current = texts(rows[name])
        if current == (new_zh, new_en):
            continue
        if current != (old_zh, old_en):
            sys.exit(f"{WORKBOOK}: {name} has been edited by someone else ({current!r}); refusing to overwrite")
        ws.cell(rows[name], cols["zh_cn"]).value = new_zh
        ws.cell(rows[name], cols["en"]).value = new_en
        log.append(f"update {name}")

    ledger = load_ledger()
    ledger_by_name = {text_name: int(text_id) for text_id, text_name in ledger.items()}
    first, last = ID_RANGE
    for name, zh, en in ADDITIONS:
        if name in rows:
            if texts(rows[name]) != (zh, en):
                sys.exit(f"{WORKBOOK}: {name} already exists as {texts(rows[name])!r}; refusing to overwrite")
            continue
        taken = ids | {int(i) for i in ledger}
        # 账本里已有这个名字（行被别人的整表保存冲掉过）就沿用原 ID，永久账本不许改号。
        text_id = ledger_by_name.get(name) or max([first - 1, *(i for i in taken if first <= i <= last)]) + 1
        r = ws.max_row + 1
        for column, value in (("id", text_id), ("const_name", name), ("module", MODULE), ("zh_cn", zh), ("en", en), ("comment", SOURCE)):
            ws.cell(r, cols[column]).value = value
        rows[name] = r
        ids.add(text_id)
        log.append(f"add {text_id} {name}")

    if not log:
        print(f"{WORKBOOK}: already up to date")
        return
    if args.dry_run:
        print(f"{WORKBOOK}: would {log}")
        return
    expected = {name: (ws.cell(r, cols["id"]).value, *texts(r)) for name, r in rows.items()}
    save_unless_changed(wb, path, digest)
    if read_rows(path, cols) != expected:
        sys.exit(f"{WORKBOOK}: read-back mismatch after saving")
    print(f"{WORKBOOK}: {log}")


if __name__ == "__main__":
    main()
