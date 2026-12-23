#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""第二轮战斗数值调优的配表补丁（docs/planning/balance-simulation-90pt-report-20261210.md「〇之二」，2026-12-19）。

依据 2026-12-18 按引擎重写的平衡仿真（tools/balance_sim）逐项试改、复跑，只改有仿真证据、且不牵连别的玩法的格子：
1. Skill.xlsx attack_multiplier：赛季免费技 15001/15002（S1，现开赛季）与 15101/15102（S2 预埋）0.85→1.30；
   门派技 1205 九霄归墟（玄霄）1.05→1.20、1105 破军决胜（破军）1.80→1.75。
2. Buff.xlsx per_level：赛季护盾 150030（固阵灵障）14→23、151030（玄脉灵幕）17→28；合纵星阵开场盾 160110 12→20。
3. Monster.xlsx health：野外小怪 201–219（无 210）×4，让 D202/D215 进 1.5～3 回合；
   灵障/玄毒首领与护卫 104–107、卷四野外试炼首领与随从 111–116 ×2.5。首领试炼不按等级缩放、普通不设等级门槛、
   普通与困难共用怪物行：×2.5 让 15 级单人带宝宝仍有九成以上胜率、20 级单人落在设计的 5～8 回合；
   再往上加，60～85 级仍是两三回合，低等级先打不过（×4 时 15 级单人胜率 15%～61%），高等级要按难度或等级分档缩放，是规则改动。
   首领试炼核心行 101–103 与策应卫 109/110 不动：101/102 同时是护卫救援（Dungeon 109，8 回合上限、借免费人宠）的怪，
   102/103 由 C++ 按 ID 认护卫角色，表上拆不开，见报告。

每格先核对旧值：已是新值就跳过（幂等）；既不是旧值也不是新值就报错退出、一格都不写（有人改过，先查清是谁改的）。
多个窗口会同时写这几张表：保存走 xlsx_atomic_save.save_unless_changed，读表之后文件被改过就中止，重跑即可；存后读回逐格核对。
Skill.xlsx 里别的窗口未提交的改动（如 16001–16007 的 ban_pool_category）原样保留：本脚本从磁盘读当前文件，只改下面列出的格子。

第三、四轮又改过这里的几格（野外小怪、合纵星阵的盾 160110 20→5 等），所以本脚本现在重跑会停在旧值核对、一格不写，属预期。

用法（仓库根目录）：python tools/scripts/battle_balance_round2_xlsx_patch.py [--dry-run]
之后照常导表（dev.bat gen），再按 docs/PROGRESS.md 本轮条目跑单测与仿真复跑。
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

REPO_ROOT = Path(__file__).resolve().parents[2]
DATA_DIR = REPO_ROOT / "data"
FIRST_DATA_ROW = 6  # data/AGENTS.md：第 1 行字段名，2–4 行空，第 5 行说明，第 6 行起数据

# (表, 列名, {行 id: (旧值, 新值)})
PATCHES: list[tuple[str, str, dict[int, tuple[float, float]]]] = [
    ("Skill", "attack_multiplier", {
        15001: (0.85, 1.3), 15002: (0.85, 1.3), 15101: (0.85, 1.3), 15102: (0.85, 1.3),
        1205: (1.05, 1.2), 1105: (1.8, 1.75),
    }),
    ("Buff", "per_level", {150030: (14, 23), 151030: (17, 28), 160110: (12, 20)}),
    ("Monster", "health", {
        # 灵障 104/105、玄毒 106/107：×2.5
        104: (6200, 15500), 105: (3300, 8250), 106: (6100, 15250), 107: (3100, 7750),
        # 卷四野外试炼 111–116：×2.5
        111: (6100, 15250), 112: (3100, 7750), 113: (6250, 15625), 114: (3350, 8375), 115: (6300, 15750), 116: (3250, 8125),
        # 野外小怪 201–219（无 210）：×4
        201: (520, 2080), 202: (350, 1400), 203: (360, 1440), 204: (560, 2240), 205: (340, 1360), 206: (380, 1520),
        207: (430, 1720), 208: (390, 1560), 209: (370, 1480), 211: (580, 2320), 212: (410, 1640), 213: (400, 1600),
        214: (620, 2480), 215: (430, 1720), 216: (390, 1560), 217: (560, 2240), 218: (410, 1640), 219: (400, 1600),
    }),
]


def fail(message: str) -> "NoReturn":
    sys.exit(f"[battle_balance_round2] ERROR: {message}")


def same(cell_value, expected: float) -> bool:
    return isinstance(cell_value, (int, float)) and not isinstance(cell_value, bool) and abs(float(cell_value) - float(expected)) < 1e-9


def locate(ws, sheet: str, column: str, ids) -> tuple[int, dict[int, int]]:
    header = {c.value: c.column for c in ws[1] if c.value is not None}
    names = [c.value for c in ws[1]]
    for name in ("id", column):
        if name not in header:
            fail(f"{sheet}.xlsx has no column {name!r} in row 1")
        if names.count(name) > 1:
            fail(f"{sheet}.xlsx has duplicate column {name!r} in row 1")
    rows: dict[int, int] = {}
    for r in range(FIRST_DATA_ROW, ws.max_row + 1):
        value = ws.cell(row=r, column=header["id"]).value
        if isinstance(value, (int, float)) and not isinstance(value, bool) and int(value) in ids:
            if int(value) in rows:
                fail(f"{sheet}.xlsx has id {int(value)} twice (rows {rows[int(value)]} and {r})")
            rows[int(value)] = r
    missing = sorted(set(ids) - set(rows))
    if missing:
        fail(f"{sheet}.xlsx is missing ids {missing}")
    return header[column], rows


def patch_table(sheet: str, column: str, changes: dict[int, tuple[float, float]], dry_run: bool) -> int:
    path = DATA_DIR / f"{sheet}.xlsx"
    loaded_digest = file_digest(path)
    wb = openpyxl.load_workbook(path)
    if len(wb.sheetnames) != 1:
        fail(f"{path.name} should have exactly one sheet, found {wb.sheetnames}")
    ws = wb.worksheets[0]
    col, rows = locate(ws, sheet, column, changes.keys())
    todo: list[tuple[int, int, float, float]] = []
    for rid, (old, new) in sorted(changes.items()):
        current = ws.cell(row=rows[rid], column=col).value
        if same(current, new):
            continue
        if not same(current, old):
            fail(f"{sheet}.xlsx id {rid} {column} is {current!r}, expected {old} (or already {new}); someone changed it -- check before rerunning")
        todo.append((rid, rows[rid], old, new))
    for rid, _row, old, new in todo:
        print(f"{'[dry-run] ' if dry_run else ''}{sheet}.xlsx id {rid} {column}: {old} -> {new}")
    if not todo:
        print(f"{sheet}.xlsx: all {len(changes)} cells already patched, nothing to do")
        return 0
    if dry_run:
        return len(todo)
    for _rid, row, _old, new in todo:
        ws.cell(row=row, column=col, value=new)
    save_unless_changed(wb, path, loaded_digest)

    check = openpyxl.load_workbook(path, read_only=True).worksheets[0]
    header = list(next(check.iter_rows(min_row=1, max_row=1, values_only=True)))
    id_col, value_col = header.index("id"), header.index(column)
    seen = {}
    for values in check.iter_rows(min_row=FIRST_DATA_ROW, values_only=True):
        if values and isinstance(values[id_col], (int, float)) and int(values[id_col]) in changes:
            seen[int(values[id_col])] = values[value_col]
    bad = {rid: seen.get(rid) for rid, (_old, new) in changes.items() if not same(seen.get(rid), new)}
    if bad:
        fail(f"after saving, {sheet}.xlsx read back wrong values {bad} -- restore it with git checkout -- data/{sheet}.xlsx")
    print(f"{sheet}.xlsx: wrote {len(todo)} cells, read back OK")
    return len(todo)


def self_check() -> None:
    """补丁表自身的一致性：新旧值不同；怪物血量首领行（id < 200）恰为旧值 ×2.5、野外小怪恰为 ×4。"""
    for sheet, column, changes in PATCHES:
        for rid, (old, new) in changes.items():
            assert old != new, (sheet, rid)
            if sheet == "Monster":
                assert new == old * (2.5 if rid < 200 else 4), (sheet, rid, old, new)


def main() -> None:
    parser = argparse.ArgumentParser(description="Apply round-2 battle balance table patches (idempotent).")
    parser.add_argument("--dry-run", action="store_true", help="print the changes without writing")
    args = parser.parse_args()
    self_check()
    total = sum(patch_table(sheet, column, changes, args.dry_run) for sheet, column, changes in PATCHES)
    print(f"done: {total} cell(s) {'would change' if args.dry_run else 'changed'}")


if __name__ == "__main__":
    main()
