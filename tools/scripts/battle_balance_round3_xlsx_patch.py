#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""第三轮战斗数值与规则的配表补丁（docs/planning/balance-round3-rules-20261221.md，2026-12-21）。

平衡报告 0.10 的十项不再等拍板，按标准做法定下来；本脚本只管其中要动配表的几项：
1. 宝宝自动加点（第 6 项）：AttributeAutoPlan 加 5 号「宝宝法系」方案（灵力 3 : 体质 2 : 敏捷 1）；
   Pet 加 auto_plan_id 列，全部种类填 5（各种类自带的伤害技都是法术群攻 10006，旧的通用方案 4 不投灵力，
   按推荐加点的宝宝法攻为 0）；4 号改称宝宝物理方案，说明同步改。
2. 论剑支援预设按人数开放（第 5 项）：RankedPreset 加 min_pvp_team_size 列，103 守心、203 护主填 3
   （只在每侧 3 人及以上的对人局提供），说明各补一句；RankedRule 默认宝宝预设 203→201（默认预设必须 1V1 可选），
   rule_version 2→3。
   （第四轮改过：RankedRule.rule_version 3 → 4，103、203 的说明随预设内容重写，见 LATER_ROUND_CELLS。）
3. 抓宠本 D4（第 8 项）：新增怪物 17、18，抄自新手本 D1 的怪物 1、2（抓宠字段原样），气血 ×4；Dungeon 4 改用 17、18。
   D1 不动。Monster 表不是只增不删表（没有 cfg_ids_permanent，也就没有台账），新行只需用没人占的 id。
4. 首领分档缩放（第 7 项）：Dungeon 加 scale_by_entry_level 列，首领试炼（类型 1～4、8、12～14）各行填 1，引擎按入场等级与难度
   放大首领、护卫、策应卫的气血与力量，Monster 表数值改作 15 级普通档基准：核心行 101～103 气血 ×2.6（见 MONSTER_HEALTH），
   第二轮 ×2.5 的几行按 15 级标定过，不动。护卫救援（副本 109）不缩放，也不跟着 101、102 加血：新增 117、118 抄 101、102 的现值，
   109 改用它们。（第四轮改过：109 也按入场等级缩放，117 气血 6000 → 8500，按免费预设标定，
   见 battle_balance_round4_xlsx_patch.py。）
5. 野外与中段小怪气血（第 6 项的连带）：宝宝按法系方案加点后输出上来了，第二轮按「宝宝没法攻」标定的小怪又回到一回合清场。
   野外一档 201～209 ×1.75、二档 211～219 ×2.5、新手中段本 D2 的 6、7 ×2，回到第二轮的 1.5～3 回合（见 WILD_MONSTER_HEALTH）。
   （第四轮改过：6、7 与 211～219 的气血重定，野外六个副本改为按入场等级缩放，见 battle_balance_round4_xlsx_patch.py。）
改了玩家看得到的说明（AttributeAutoPlan.desc、RankedPreset.desc），同步 data/localization/TableText.xlsx 的中英文。

每处先核对旧值：已是新值就跳过（幂等）；既不是旧值也不是新值就报错退出、一处都不写（有人改过，先查清楚）。
多个窗口会同时写这几张表：保存走 xlsx_atomic_save.save_unless_changed，读表之后文件被改过就中止，重跑即可；存后读回核对。
各表里别的窗口未提交的改动原样保留：本脚本从磁盘读当前文件，只改下面列出的格子、行和列。

用法（仓库根目录）：python tools/scripts/battle_balance_round3_xlsx_patch.py [--dry-run]
之后照常导表（dev.bat gen），再按 docs/PROGRESS.md 本轮条目跑单测与仿真复跑。
"""

from __future__ import annotations

import argparse
import copy
import sys
from pathlib import Path

try:
    import openpyxl
except ImportError as exc:  # pragma: no cover
    sys.exit(f"openpyxl is required: {exc}")
from xlsx_atomic_save import file_digest, save_unless_changed

REPO_ROOT = Path(__file__).resolve().parents[2]
DATA_DIR = REPO_ROOT / "data"
TABLE_TEXT = DATA_DIR / "localization" / "TableText.xlsx"
FIRST_DATA_ROW = 6  # data/AGENTS.md：第 1 行字段名，2–4 行空，第 5 行说明，第 6 行起数据
DESC_ROW = 5

PET_PLAN_MAGIC = 5
SUPPORT_PRESETS = (103, 203)
D4_MONSTERS = {17: 1, 18: 2}  # 新 id: 抄自的 D1 怪物 id
D4_HEALTH_MULTIPLIER = 4
RESCUE_MONSTERS = {117: (101, 6000), 118: (102, 3200)}  # 新 id: (抄自的 id, 抄时的气血)；抄完 101、102 才加血
# 第四轮（battle_balance_round4_xlsx_patch.py）又改过的格子：(表, 行 id, 列) → 第四轮的值。
# 按顺序重跑本脚本时，这几格是第四轮的值就照收，不当成被人改过而报错。
LATER_ROUND_CELLS = {
    ("Monster", 117, "health"): 8500,
    ("Monster", 6, "health"): 3000,
    ("Monster", 7, "health"): 3600,
    **{("Monster", rid, "health"): health for rid, health in (
        (211, 3480), (212, 2460), (213, 2400), (214, 3720), (215, 2580), (216, 2340), (217, 3360), (218, 2460), (219, 2400))},
    **{("Dungeon", did, "scale_by_entry_level"): 1 for did in (109, 202, 203, 205, 212, 213, 215)},
    ("RankedRule", 1, "rule_version"): 4,
    ("RankedPreset", 103, "desc"): "偏生存、治疗、净化、独立护盾与驱散敌方增益，攻防拉扯扎实；组队专属：每侧 3 人及以上的对局可选",
    ("RankedPreset", 203, "desc"): "苍嶂麟护主宝宝，紫霄雷阵与灵术回响补法术输出，青莲润生单体治疗配法术如意灵环护主；组队专属：每侧 3 人及以上的对局可选",
}
BOSS_TRIAL_DUNGEONS = (101, 102, 103, 104, 105, 106, 107, 108, 112, 113, 114, 115)
BOSS_TRIAL_KINDS = {1, 2, 3, 4, 8, 12, 13, 14}  # 引擎 IsBossTrialKind

# 新增的整行：表 -> [(id, {列名: 值或槽位列表})]。行已存在且逐格相同 = 已打过补丁。
NEW_ROWS: dict[str, list[tuple[int, dict[str, object]]]] = {
    "AttributeAutoPlan": [
        (PET_PLAN_MAGIC, {
            "class_id": 0, "pool_id": 4, "dimension": [402, 401, 404], "weight": [3, 2, 1],
            "desc": "宝宝法系：灵力为主、体质次之、敏捷补（带法术伤害技的宝宝）",
        }),
    ],
}

# 新增的列：(表, 列名, 第 5 行说明, {行 id: 值}, 其余行的值)
NEW_COLUMNS: list[tuple[str, str, str, dict[int, int], int | None]] = [
    ("Pet", "auto_plan_id", "自动加点方案(AttributeAutoPlan 宝宝池行;0=通用方案)", {}, PET_PLAN_MAGIC),
    ("RankedPreset", "min_pvp_team_size", "对人局每侧最少人数(0/1=都可选;3=仅3V3、5V5)",
     {pid: 3 for pid in SUPPORT_PRESETS}, 0),
    ("Dungeon", "scale_by_entry_level", "首领试炼按入场等级缩放(1=按队伍最高等级与难度放大首领与护卫;0=Monster表原值)",
     {did: 1 for did in BOSS_TRIAL_DUNGEONS}, 0),
]

# 改格子：(表, 列名, {行 id: (旧值, 新值)})
CELLS: list[tuple[str, str, dict[int, tuple[object, object]]]] = [
    ("RankedRule", "rule_version", {1: (2, 3)}),
    ("RankedRule", "default_pet_preset_id", {1: (203, 201)}),
    ("AttributeAutoPlan", "desc", {
        4: ("宝宝通用:力量为主、体质次之、敏捷补(核心线宝宝只普攻,不投灵力)",
            "宝宝物理：力量为主、体质次之、敏捷补（学了物理伤害技的宝宝；不指定方案的种类也用它）"),
    }),
    ("RankedPreset", "desc", {
        103: ("偏生存、治疗、净化、独立护盾与生生不息复活印，攻防拉扯扎实",
              "偏生存、治疗、净化、独立护盾与生生不息复活印，攻防拉扯扎实；组队专属：每侧 3 人及以上的对局可选"),
        203: ("苍嶂麟护主治疗宝宝，双防治疗配物理神龙护体与法术如意灵环无偏科",
              "苍嶂麟护主治疗宝宝，双防治疗配物理神龙护体与法术如意灵环无偏科；组队专属：每侧 3 人及以上的对局可选"),
    }),
]

# 多槽位列的单格：(表, 列名, 槽位下标, {行 id: (旧值, 新值)})
SLOT_CELLS: list[tuple[str, str, int, dict[int, tuple[object, object]]]] = [
    ("Dungeon", "monster", 0, {4: (1, 17), 109: (101, 117)}),
    ("Dungeon", "monster", 1, {4: (2, 18), 109: (102, 118)}),
]

# TableText：(表名, 行 id, 字段) -> (旧中文或 None 表示新增, 新中文, 新英文)
TABLE_TEXT_ROWS: dict[tuple[str, int, str], tuple[str | None, str, str]] = {
    ("AttributeAutoPlan", PET_PLAN_MAGIC, "desc"): (
        None, NEW_ROWS["AttributeAutoPlan"][0][1]["desc"],
        "Pet Magic: Prioritize SPI, then CON, then AGI (for pets with magic damage skills)"),
    ("AttributeAutoPlan", 4, "desc"): (
        CELLS[2][2][4][0], CELLS[2][2][4][1],
        "Pet Physical: Prioritize STR, then CON, then AGI (for pets that learned physical damage skills; "
        "also used by species without a plan)"),
    ("RankedPreset", 103, "desc"): (
        CELLS[3][2][103][0], CELLS[3][2][103][1],
        "Focused on survival, healing, cleanse, standalone shields, and Endless Cycle revive seals for steady sustain. "
        "Team only: available in matches with 3 or more players per side."),
    ("RankedPreset", 203, "desc"): (
        CELLS[3][2][203][0], CELLS[3][2][203][1],
        "Azure Peak Guardian Healer Pet: balanced dual-DEF healing paired with physical Dragon Ward and magical Ruyi Ring. "
        "Team only: available in matches with 3 or more players per side."),
}


def fail(message: str) -> "NoReturn":
    sys.exit(f"[battle_balance_round3] ERROR: {message}")


def later_round_value(table: str, rid: int, column: str, value: object) -> bool:
    """这一格是第四轮写过的值(LATER_ROUND_CELLS 里有这一格且值相同)。"""
    key = (table, rid, column)
    return key in LATER_ROUND_CELLS and same(value, LATER_ROUND_CELLS[key])


def same(a: object, b: object) -> bool:
    if isinstance(a, bool) or isinstance(b, bool):
        return a is b
    if isinstance(a, (int, float)) and isinstance(b, (int, float)):
        return abs(float(a) - float(b)) < 1e-9
    return a == b


def header_of(ws, sheet: str) -> dict[str, int]:
    names = [c.value for c in ws[1]]
    header: dict[str, int] = {}
    for idx, name in enumerate(names, start=1):
        if name is None:
            continue
        if name in header:
            fail(f"{sheet}.xlsx has duplicate column {name!r} in row 1")
        header[name] = idx
    if "id" not in header:
        fail(f"{sheet}.xlsx has no id column")
    return header


def rows_by_id(ws, header: dict[str, int], sheet: str) -> dict[int, int]:
    rows: dict[int, int] = {}
    for r in range(FIRST_DATA_ROW, ws.max_row + 1):
        value = ws.cell(row=r, column=header["id"]).value
        if isinstance(value, (int, float)) and not isinstance(value, bool):
            if int(value) in rows:
                fail(f"{sheet}.xlsx has id {int(value)} twice (rows {rows[int(value)]} and {r})")
            rows[int(value)] = r
    return rows


def slot_width(header: dict[str, int], column: str, max_col: int) -> int:
    """多槽位列占的列数：从列名所在列起，到下一个有名字的列之前。"""
    start = header[column]
    following = [c for c in header.values() if c > start]
    return (min(following) if following else max_col + 1) - start


class Sheet:
    """一张表的一次读改存：读时记下摘要，存时文件被别人改过就中止。"""

    def __init__(self, sheet: str) -> None:
        self.sheet = sheet
        self.path = DATA_DIR / f"{sheet}.xlsx"
        self.digest = file_digest(self.path)
        self.wb = openpyxl.load_workbook(self.path)
        if len(self.wb.sheetnames) != 1:
            fail(f"{self.path.name} should have exactly one sheet, found {self.wb.sheetnames}")
        self.ws = self.wb.worksheets[0]
        self.header = header_of(self.ws, sheet)
        self.rows = rows_by_id(self.ws, self.header, sheet)
        self.changes: list[str] = []

    def cell(self, rid: int, column: str, slot: int = 0):
        if column not in self.header:
            fail(f"{self.sheet}.xlsx has no column {column!r}")
        if rid not in self.rows:
            fail(f"{self.sheet}.xlsx is missing id {rid}")
        if slot and slot >= slot_width(self.header, column, self.ws.max_column):
            fail(f"{self.sheet}.xlsx column {column!r} has no slot {slot}")
        return self.ws.cell(row=self.rows[rid], column=self.header[column] + slot)

    def set_cell(self, rid: int, column: str, old: object, new: object, slot: int = 0) -> None:
        cell = self.cell(rid, column, slot)
        if same(cell.value, new) or (slot == 0 and later_round_value(self.sheet, rid, column, cell.value)):
            return
        if not same(cell.value, old):
            fail(f"{self.sheet}.xlsx id {rid} {column}[{slot}] is {cell.value!r}, expected {old!r} (or already {new!r}); "
                 "someone changed it -- check before rerunning")
        cell.value = new
        self.changes.append(f"id {rid} {column}[{slot}]: {old!r} -> {new!r}")

    def write_row_values(self, row: int, values: dict[str, object]) -> None:
        for column, value in values.items():
            if column not in self.header:
                fail(f"{self.sheet}.xlsx has no column {column!r}")
            if isinstance(value, list):
                width = slot_width(self.header, column, self.ws.max_column)
                if len(value) > width:
                    fail(f"{self.sheet}.xlsx column {column!r} has {width} slots, got {len(value)} values")
                for i in range(width):
                    self.ws.cell(row=row, column=self.header[column] + i, value=value[i] if i < len(value) else None)
            else:
                self.ws.cell(row=row, column=self.header[column], value=value)

    def row_matches(self, rid: int, values: dict[str, object]) -> bool:
        for column, value in values.items():
            if isinstance(value, list):
                width = slot_width(self.header, column, self.ws.max_column)
                actual = [self.cell(rid, column, i).value for i in range(width)]
                if [v for v in actual if v is not None] != value:
                    return False
            elif not same(self.cell(rid, column).value, value):
                return False
        return True

    def add_row(self, rid: int, values: dict[str, object]) -> None:
        if rid in self.rows:
            if not self.row_matches(rid, values):
                fail(f"{self.sheet}.xlsx already has id {rid} with different values; someone took the id -- check before rerunning")
            return
        row = self.ws.max_row + 1
        self.ws.cell(row=row, column=self.header["id"], value=rid)
        self.write_row_values(row, values)
        self.rows[rid] = row
        self.changes.append(f"add row id {rid}")

    def copy_row(self, src: int, rid: int, overrides: dict[str, object]) -> None:
        """整行抄 src（全部列，含无名的槽位列），再覆盖 overrides；已存在时要求与抄出来的结果逐格相同。"""
        if src not in self.rows:
            fail(f"{self.sheet}.xlsx is missing source id {src}")
        values = [self.ws.cell(row=self.rows[src], column=c).value for c in range(1, self.ws.max_column + 1)]
        values[self.header["id"] - 1] = rid
        for column, value in overrides.items():
            values[self.header[column] - 1] = value
        if rid in self.rows:
            current = [self.ws.cell(row=self.rows[rid], column=c).value for c in range(1, self.ws.max_column + 1)]
            for column, col in self.header.items():
                if later_round_value(self.sheet, rid, column, current[col - 1]):
                    values[col - 1] = current[col - 1]
            if any(not same(a, b) for a, b in zip(current, values)):
                fail(f"{self.sheet}.xlsx id {rid} differs from a copy of id {src} with {overrides}; check before rerunning")
            return
        row = self.ws.max_row + 1
        for c, value in enumerate(values, start=1):
            self.ws.cell(row=row, column=c, value=value)
        self.rows[rid] = row
        self.changes.append(f"add row id {rid} (copy of id {src}, {overrides})")

    def delete_row(self, rid: int, old: list[object]) -> None:
        """删一行：整行要与 old（第 1 列起，含槽位列）逐格相同；行已经不在就跳过。"""
        if rid not in self.rows:
            return
        row = self.rows[rid]
        current = [self.ws.cell(row=row, column=c).value for c in range(1, self.ws.max_column + 1)]
        if len(current) != len(old) or any(not same(a, b) for a, b in zip(current, old)):
            fail(f"{self.sheet}.xlsx id {rid} is {current}, expected {old}; someone changed it -- check before rerunning")
        self.ws.delete_rows(row)
        self.rows = {i: r - (r > row) for i, r in self.rows.items() if i != rid}
        self.changes.append(f"delete row id {rid}")

    def add_column(self, column: str, desc: str, values: dict[int, int], default: int | None) -> None:
        expected = {rid: values.get(rid, default) for rid in self.rows}
        if column in self.header:
            bad = {rid: self.cell(rid, column).value for rid, v in expected.items()
                   if not same(self.cell(rid, column).value, v)
                   and not later_round_value(self.sheet, rid, column, self.cell(rid, column).value)}
            if bad:
                fail(f"{self.sheet}.xlsx column {column!r} exists with unexpected values {bad}; check before rerunning")
            return
        col = self.ws.max_column + 1
        self.ws.cell(row=1, column=col, value=column)
        self.ws.cell(row=DESC_ROW, column=col, value=desc)
        for rid, row in self.rows.items():
            self.ws.cell(row=row, column=col, value=expected[rid])
        self.header[column] = col
        self.changes.append(f"add column {column!r} ({len(self.rows)} rows)")

    def write_back(self, dry_run: bool) -> int:
        for line in self.changes:
            print(f"{'[dry-run] ' if dry_run else ''}{self.sheet}.xlsx {line}")
        if not self.changes:
            print(f"{self.sheet}.xlsx: already patched, nothing to do")
            return 0
        if not dry_run:
            save_unless_changed(self.wb, self.path, self.digest)
            print(f"{self.sheet}.xlsx: saved {len(self.changes)} change(s)")
        return len(self.changes)


def patch_tables(dry_run: bool) -> int:
    sheets: dict[str, Sheet] = {}

    def sheet(name: str) -> Sheet:
        if name not in sheets:
            sheets[name] = Sheet(name)
        return sheets[name]

    for name, rows in NEW_ROWS.items():
        for rid, values in rows:
            sheet(name).add_row(rid, values)
    for name, column, desc, values, default in NEW_COLUMNS:
        sheet(name).add_column(column, desc, values, default)
    for name, column, changes in CELLS:
        for rid, (old, new) in changes.items():
            sheet(name).set_cell(rid, column, old, new)
    for name, column, slot, changes in SLOT_CELLS:
        for rid, (old, new) in changes.items():
            sheet(name).set_cell(rid, column, old, new, slot)
    monsters = sheet("Monster")
    for rid, src in D4_MONSTERS.items():
        health = monsters.cell(src, "health").value
        monsters.copy_row(src, rid, {"health": int(health) * D4_HEALTH_MULTIPLIER})
    for rid, (src, health) in RESCUE_MONSTERS.items():
        monsters.copy_row(src, rid, {"health": health})
    for name, column, changes in MONSTER_HEALTH + WILD_MONSTER_HEALTH:
        for rid, (old, new) in changes.items():
            monsters.set_cell(rid, column, old, new)
    return sum(s.write_back(dry_run) for s in sheets.values())


def patch_table_text(dry_run: bool) -> int:
    digest = file_digest(TABLE_TEXT)
    wb = openpyxl.load_workbook(TABLE_TEXT)
    ws = wb.worksheets[0]
    names = [c.value for c in ws[1]]
    try:
        col = {n: names.index(n) + 1 for n in ("table_name", "row_id", "field_name", "zh_cn", "en")}
    except ValueError:
        fail(f"{TABLE_TEXT.name} header changed: {names}")
    index: dict[tuple[str, int, str], int] = {}
    for r in range(2, ws.max_row + 1):
        key = (ws.cell(r, col["table_name"]).value, ws.cell(r, col["row_id"]).value, ws.cell(r, col["field_name"]).value)
        if key[0] is None:
            continue
        if isinstance(key[1], float):
            key = (key[0], int(key[1]), key[2])
        index[key] = r
    changes: list[str] = []
    for key, (old_zh, new_zh, new_en) in TABLE_TEXT_ROWS.items():
        row = index.get(key)
        if row is None:
            if old_zh is not None:
                fail(f"{TABLE_TEXT.name} has no row for {key}")
            row = ws.max_row + 1
            ws.cell(row, col["table_name"], key[0])
            ws.cell(row, col["row_id"], key[1])
            ws.cell(row, col["field_name"], key[2])
            ws.cell(row, col["zh_cn"], new_zh)
            ws.cell(row, col["en"], new_en)
            changes.append(f"add {key}")
            continue
        zh, en = ws.cell(row, col["zh_cn"]).value, ws.cell(row, col["en"]).value
        if (zh == new_zh and en == new_en) or later_round_value(key[0], key[1], key[2], zh):
            continue
        if old_zh is None or zh != old_zh:
            fail(f"{TABLE_TEXT.name} {key} zh_cn is {zh!r}, expected {old_zh!r} (or already {new_zh!r}); check before rerunning")
        ws.cell(row, col["zh_cn"], new_zh)
        ws.cell(row, col["en"], new_en)
        changes.append(f"update {key}")
    for line in changes:
        print(f"{'[dry-run] ' if dry_run else ''}{TABLE_TEXT.name} {line}")
    if not changes:
        print(f"{TABLE_TEXT.name}: already patched, nothing to do")
        return 0
    if not dry_run:
        save_unless_changed(wb, TABLE_TEXT, digest)
        print(f"{TABLE_TEXT.name}: saved {len(changes)} change(s)")
    return len(changes)


# 首领试炼怪物行的基准气血（第 7 项分档缩放落地后重定）：(表, 列名, {行 id: (旧值, 新值)})
MONSTER_HEALTH: list[tuple[str, str, dict[int, tuple[int, int]]]] = [
    ("Monster", "health", {101: (6000, 15600), 102: (3200, 8320), 103: (3400, 8840)}),
]

# 野外与中段小怪的气血（第 6 项的连带，按种类法系加点的宝宝重新标定）：倍数 → 旧值（第二轮改后的值），新值取整到十位
WILD_MONSTER_MULTIPLIERS: dict[float, dict[int, int]] = {
    1.75: {201: 2080, 202: 1400, 203: 1440, 204: 2240, 205: 1360, 206: 1520, 207: 1720, 208: 1560, 209: 1480},
    2.5: {211: 2320, 212: 1640, 213: 1600, 214: 2480, 215: 1720, 216: 1560, 217: 2240, 218: 1640, 219: 1600},
    2.0: {6: 2000, 7: 2400},
}
WILD_MONSTER_HEALTH: list[tuple[str, str, dict[int, tuple[int, int]]]] = [
    ("Monster", "health", {rid: (old, int(round(old * factor / 10.0)) * 10)
                           for factor, rows in WILD_MONSTER_MULTIPLIERS.items() for rid, old in rows.items()}),
]


def verify() -> None:
    """存后从磁盘重读，逐项核对本脚本该有的结果。"""
    for name, rows in NEW_ROWS.items():
        s = Sheet(name)
        for rid, values in rows:
            if rid not in s.rows or not s.row_matches(rid, values):
                fail(f"after saving, {name}.xlsx id {rid} does not match")
    for name, column, _desc, values, default in NEW_COLUMNS:
        s = Sheet(name)
        bad = {rid: s.cell(rid, column).value for rid in s.rows if not same(s.cell(rid, column).value, values.get(rid, default))
               and not later_round_value(name, rid, column, s.cell(rid, column).value)}
        if bad:
            fail(f"after saving, {name}.xlsx {column} has {bad}")
    for name, column, changes in CELLS + MONSTER_HEALTH + WILD_MONSTER_HEALTH:
        s = Sheet(name)
        bad = {rid: s.cell(rid, column).value for rid, (_o, new) in changes.items()
               if not same(s.cell(rid, column).value, new) and not later_round_value(name, rid, column, s.cell(rid, column).value)}
        if bad:
            fail(f"after saving, {name}.xlsx {column} has {bad}")
    for name, column, slot, changes in SLOT_CELLS:
        s = Sheet(name)
        bad = {rid: s.cell(rid, column, slot).value for rid, (_o, new) in changes.items()
               if not same(s.cell(rid, column, slot).value, new)}
        if bad:
            fail(f"after saving, {name}.xlsx {column}[{slot}] has {bad}")
    s = Sheet("Monster")
    for rid, src in D4_MONSTERS.items():
        if not same(s.cell(rid, "health").value, s.cell(src, "health").value * D4_HEALTH_MULTIPLIER):
            fail(f"after saving, Monster.xlsx id {rid} health is not id {src} x{D4_HEALTH_MULTIPLIER}")
        for column in ("capture_pet_table_id", "capture_rate", "is_boss", "strength", "speed"):
            if not same(s.cell(rid, column).value, s.cell(src, column).value):
                fail(f"after saving, Monster.xlsx id {rid} {column} differs from id {src}")
    for rid, (src, health) in RESCUE_MONSTERS.items():
        if not same(s.cell(rid, "health").value, health) and not later_round_value("Monster", rid, "health", s.cell(rid, "health").value):
            fail(f"after saving, Monster.xlsx id {rid} health is not {health}")
        for column in s.header:
            if column not in ("id", "health") and not same(s.cell(rid, column).value, s.cell(src, column).value):
                fail(f"after saving, Monster.xlsx id {rid} {column} differs from id {src}")
    d = Sheet("Dungeon")
    flagged = {did for did in d.rows if d.cell(did, "scale_by_entry_level").value == 1}
    trials = {did for did in d.rows if int(d.cell(did, "boss_trial_kind").value or 0) in BOSS_TRIAL_KINDS}
    trials |= {rid for rid in d.rows if later_round_value("Dungeon", rid, "scale_by_entry_level", d.cell(rid, "scale_by_entry_level").value)}
    if flagged != trials:
        fail(f"after saving, Dungeon.xlsx scale_by_entry_level rows {sorted(flagged)} != boss trial rows {sorted(trials)}")
    print("read back OK")


def self_check() -> None:
    """补丁内容自身的一致性。"""
    for _name, _column, changes in CELLS:
        for rid, (old, new) in changes.items():
            assert not same(old, new), rid
    assert set(D4_MONSTERS.values()) == {1, 2} and not set(D4_MONSTERS) & {1, 2}
    assert {src for src, _h in RESCUE_MONSTERS.values()} == {101, 102}
    assert all(MONSTER_HEALTH[0][2][src][0] == health for src, health in RESCUE_MONSTERS.values())
    wild = WILD_MONSTER_HEALTH[0][2]
    assert len(wild) == 20 and not set(wild) & (set(MONSTER_HEALTH[0][2]) | set(D4_MONSTERS) | set(RESCUE_MONSTERS))
    assert wild[201] == (2080, 3640) and wild[211] == (2320, 5800) and wild[7] == (2400, 4800)
    for key, (old_zh, new_zh, new_en) in TABLE_TEXT_ROWS.items():
        assert new_zh and new_en and old_zh != new_zh, key


def main() -> None:
    parser = argparse.ArgumentParser(description="Apply round-3 battle balance table patches (idempotent).")
    parser.add_argument("--dry-run", action="store_true", help="print the changes without writing")
    args = parser.parse_args()
    self_check()
    total = patch_tables(args.dry_run) + patch_table_text(args.dry_run)
    if not args.dry_run:
        verify()
    print(f"done: {total} change(s) {'would be made' if args.dry_run else 'made'}")


if __name__ == "__main__":
    main()
