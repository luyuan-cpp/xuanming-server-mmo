#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""帮战灵脉守卫的配表补丁(docs/design/localization-ui-text-system.md 第八节「灵脉守卫改成怪物」)。

没有守旗阵可打时(无主灵脉、占领帮没登记守旗阵),攻旗局的守方由 guild 伪造玩家快照改成副本模板里的镇守使怪物:
1. Monster.xlsx 追加 401..403,三座灵脉各一名镇守使;
2. Dungeon.xlsx 追加 401..403,scene_id 是灵脉所在地图。编号与 go/guild/internal/war/rules.go 的
   AllLeylines[].GuardianBattleConfigID 一一对应,guild 启动时校验这三行存在且配了怪物组。

数值与原来的 55 级快照等价,手感不变(引擎口径见 cpp/libs/services/battle/system/combat_damage_rules.h):
- 普攻:快照是 10 × (1 + 395 × 0.1) + 物攻 1130 = 1535;怪物没有攻击列,10 × (1 + 力量 × 0.1) = 1535 得力量 1525;
- 防御:护甲与防御在公式里直接相加,320 + 660 = 980;
- 抗性:快照 255 按百分比夹到 100,受伤比例落在常驻减伤封顶 40%;怪物填 60,任何等级下同样落在封顶。
没有经验、银两、掉落:帮战奖励由 guild 结算发放。

按 id 幂等:行已存在且内容相同就跳过,内容不同就中止,不覆盖。
多个窗口会同时写这两张表:保存前核对文件在载入后没被改过,改过就中止、什么都不写,重跑即可。

用法(仓库根目录):python tools/scripts/guild_war_guardian_xlsx_patch.py [--dry-run]
之后照常导表。
"""

from __future__ import annotations

import argparse
import hashlib
from pathlib import Path

import openpyxl

DATA_DIR = Path(__file__).resolve().parents[2] / "data"
FIRST_DATA_ROW = 6

# (表名, 列数, 行)。列序见各表第 1 行。
MONSTER_ROWS = [
    # id, designer, 气血, 力量, 护甲, 抗性, 必杀, 速度, 掉落 2 槽(物品, 数量, 万分比), 经验, 银两, 可捕宠物, 捕捉率, 首领
    (monster_id, None, 7875, 1525, 980, 60, 0, 195, None, None, None, None, None, None, 0, 0, 0, 0, 0)
    for monster_id in (401, 402, 403)
]
DUNGEON_ROWS = [
    # id, 地图, 队伍上限, 时限秒, 怪物 3 槽, 可捕宠, 首领玩法, 难度, 回合上限(0 = 按时限换算,帮战再夹到 20 回合)
    (401, 6, 5, 1800, 401, None, None, 0, 0, 0, 0),  # 灵脉 1 沧澜港
    (402, 4, 5, 1800, 402, None, None, 0, 0, 0, 0),  # 灵脉 2 青岚镇
    (403, 3, 5, 1800, 403, None, None, 0, 0, 0, 0),  # 灵脉 3 月汐湾
]
MONSTER_HEADER = ("id", "designer", "health", "strength", "armor", "resistance", "critchance", "speed",
                  "drop", None, None, None, None, None, "exp_reward", "gold_reward",
                  "capture_pet_table_id", "capture_rate", "is_boss")
DUNGEON_HEADER = ("id", "scene_id", "max_team_size", "time_limit", "monster", None, None,
                  "allow_pet_capture", "boss_trial_kind", "difficulty", "round_limit")


def digest(path: Path) -> str:
    return hashlib.sha256(path.read_bytes()).hexdigest()


def row_values(ws, row: int, width: int) -> tuple:
    return tuple(ws.cell(row, col).value for col in range(1, width + 1))


def append_rows(filename: str, header: tuple, rows: list[tuple], dry_run: bool) -> None:
    path = DATA_DIR / filename
    loaded = digest(path)
    wb = openpyxl.load_workbook(path)
    ws = wb.worksheets[0]
    width = len(header)
    if row_values(ws, 1, width) != header:
        raise SystemExit(f"{filename}: unexpected header {row_values(ws, 1, width)!r}")
    row_of = {}
    last_row = FIRST_DATA_ROW - 1
    for row in range(FIRST_DATA_ROW, ws.max_row + 1):
        row_id = ws.cell(row, 1).value
        if row_id is not None:
            row_of[int(row_id)] = row
            last_row = row

    added = []
    for values in rows:
        existing = row_of.get(values[0])
        if existing is not None:
            got = row_values(ws, existing, width)
            if got != values:
                raise SystemExit(f"{filename}: id {values[0]} already exists as {got!r}; refusing to overwrite")
            continue
        last_row += 1
        for col, value in enumerate(values, 1):
            ws.cell(last_row, col, value)
        added.append((last_row, values))
    if not added:
        print(f"{filename}: rows already present")
        return
    print(f"{filename}: adding {[values[0] for _, values in added]}")
    if dry_run:
        return
    if digest(path) != loaded:
        raise SystemExit(f"{filename} was changed by another process after this script loaded it; nothing was written, rerun this script")
    wb.save(path)

    check = openpyxl.load_workbook(path).worksheets[0]
    for row, values in added:
        got = row_values(check, row, width)
        if got != values:
            raise SystemExit(f"{filename}: read-back mismatch at row {row}: {got!r}")


def main() -> None:
    parser = argparse.ArgumentParser(description="Append the guild war leyline guardian rows")
    parser.add_argument("--dry-run", action="store_true", help="report what would change without writing")
    args = parser.parse_args()
    append_rows("Monster.xlsx", MONSTER_HEADER, MONSTER_ROWS, args.dry_run)
    append_rows("Dungeon.xlsx", DUNGEON_HEADER, DUNGEON_ROWS, args.dry_run)


if __name__ == "__main__":
    main()
