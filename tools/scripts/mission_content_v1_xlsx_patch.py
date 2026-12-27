#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""任务与奖励内容 V1 的配表补丁（docs/planning/mission-and-reward-content-v1.md）。

1. Mission 加 name、description 列，Condition 加 description 列（客户端按编号查这几列显示，服务端不下发文字）。
2. 加 8 个一次性任务（18～25）、15 条条件（30～44）、8 份奖励（8～15）。
3. 删开发期样例：Mission 1～17、Condition 1～29、Reward 1～7。它们从未发布，没有名称，奖励是没有名字的测试装备。
   Mission、Reward 是永久编号表，同一次把台账里的这些行改成 retired=<id>，编号永不复用。
4. 引用旧行的停用数据：ActivitySchedule 15～17 随任务删除；GuildActivity 2、3 号的 reward_id 改为 0（不发物品）。
5. data/localization/TableText.xlsx 补新文字的中英文。

幂等：每处先核对旧值，已是新值就跳过；既不是旧值也不是新值就报错退出、那张表一处都不写（有人改过，先查清楚）。
顺序固定为先加行、再清引用、最后删旧行和改台账：中途停下时，引用不会指向已经不在的行，重跑即可接着做完。
读改存复用第三轮脚本的工具：保存走 xlsx_atomic_save.save_unless_changed，读表之后文件被改过就中止；存后读回核对。

用法（仓库根目录）：python tools/scripts/mission_content_v1_xlsx_patch.py [--dry-run]
之后照常导表（dev.bat gen）；新编号由导表器自动记进台账。
"""

from __future__ import annotations

import argparse
import os
import sys
from pathlib import Path

try:
    import openpyxl
except ImportError as exc:  # pragma: no cover
    sys.exit(f"openpyxl is required: {exc}")
import battle_balance_round3_xlsx_patch as round3
from xlsx_atomic_save import file_digest, save_unless_changed


def fail(message: str) -> "NoReturn":
    sys.exit(f"[mission_content_v1] ERROR: {message}")


round3.fail = fail  # 第三轮的读改存工具报错时用本脚本前缀

TABLE_TEXT = round3.DATA_DIR / "localization" / "TableText.xlsx"
LEDGER_DIR = round3.REPO_ROOT / "tools" / "data_table_exporter" / "state" / "permanent_ids"
RETIRED_IDS = {"mission": range(1, 18), "reward": range(1, 8)}

ENLIGHTENMENT_PAGE, REFORGE_SAND, STAR_CHARM = 3406, 3403, 3405  # 悟道残页、重铸砂、定星保底符
CITY_LANTERN, CITY_FIREWORK = 3418, 3419  # 归元灵灯、庆功烟花
KILL, LEVEL_UP = 1, 6  # Condition.condition_category

# 奖励：id -> [物品, 数量, 物品, 数量]
REWARDS: dict[int, list[int]] = {
    8: [ENLIGHTENMENT_PAGE, 5, CITY_LANTERN, 1],
    9: [ENLIGHTENMENT_PAGE, 5, REFORGE_SAND, 3],
    10: [ENLIGHTENMENT_PAGE, 5, REFORGE_SAND, 3],
    11: [ENLIGHTENMENT_PAGE, 5, REFORGE_SAND, 2],
    12: [ENLIGHTENMENT_PAGE, 5, REFORGE_SAND, 2],
    13: [STAR_CHARM, 1, CITY_LANTERN, 1],
    14: [ENLIGHTENMENT_PAGE, 5, CITY_FIREWORK, 1],
    15: [ENLIGHTENMENT_PAGE, 10, CITY_LANTERN, 1],
}

# 条件：id -> (类别, condition1, 目标数, 目标文字, 英文)。等级目标写在目标数里，进度显示的就是当前等级。
CONDITIONS: dict[int, tuple[int, list[int], int, str, str]] = {
    30: (KILL, [], 1, "打赢首领试炼、野外首领或灵宠战斗，任选一场", "Win a Boss Trial, wild boss or Pet battle"),
    31: (KILL, [102], 1, "战胜破阵首领 · 回春阵", "Defeat Arraybreaker Boss · Rejuvenation Array"),
    32: (KILL, [103], 1, "战胜破阵首领 · 护势阵", "Defeat Arraybreaker Boss · Ward Array"),
    33: (KILL, [104, 105], 1, "战胜灵障首领", "Defeat the Spirit Barrier Boss"),
    34: (KILL, [106, 107], 1, "战胜玄毒首领", "Defeat the Dark Venom Boss"),
    35: (KILL, [111, 112], 1, "在观海长堤战胜风眼妖尊", "Defeat the Wind-Eye Demon Lord at Seaview Causeway"),
    36: (KILL, [113, 114], 1, "在瀑布镇战胜水镜妖尊", "Defeat the Water-Mirror Demon Lord at Waterfall Town"),
    37: (KILL, [115, 116], 1, "在古庙庭院战胜潮汐妖尊", "Defeat the Tidal Demon Lord at Ancient Temple Courtyard"),
    **{rid: (LEVEL_UP, [], level, f"人物达到 {level} 级", f"Reach character level {level}")
       for rid, level in ((38, 10), (39, 30), (40, 60), (41, 85))},
    # 三只珍稀灵宠 211、214、217 不放进来：遇到该去收服，不该为任务打死
    42: (KILL, [201, 202, 203, 212, 213], 1, "在观海长堤击败一只寻常灵宠", "Defeat a common Pet at Seaview Causeway"),
    43: (KILL, [204, 205, 206, 215, 216], 1, "在古庙庭院击败一只寻常灵宠", "Defeat a common Pet at Ancient Temple Courtyard"),
    44: (KILL, [207, 208, 209, 218, 219], 1, "在瀑布镇击败一只寻常灵宠", "Defeat a common Pet at Waterfall Town"),
}

# 任务：id -> (子类型, 条件, 奖励, 下一个, 名称, 英文名, 说明, 英文说明)。子类型 1 引路线、2 修为线、3 寻灵线。
MISSIONS: dict[int, tuple[int, list[int], int, int | None, str, str, str, str]] = {
    18: (1, [30], 8, 19, "初试身手", "First Steps",
         "选一场首领试炼、野外首领或灵宠战斗，打赢就好。输了随时再来，没有时限。结束时自己还站着才算。",
         "Win any Boss Trial, wild boss or Pet battle. Retry freely, no time limit. You must be standing at the end."),
    19: (1, [31, 32, 33, 34], 9, 20, "四阵识途", "Four Arrays",
         "四种首领阵各有破法：断回春、拆护势、破灵障、解玄毒。先后不论，普通难度即可。结束时自己还站着才算。",
         "Each of the four boss arrays has its own answer. Any order, Normal is enough. You must be standing at the end."),
    20: (1, [35, 36, 37], 10, None, "三境问首", "Three Demon Lords",
         "三处野外各有一位妖尊盘踞，走到当地就能挑战。独行或结伴都行，先后不论。结束时自己还站着才算。",
         "A Demon Lord holds each of three wild maps. Go there to fight, alone or in a party. Be standing at the end."),
    21: (2, [38], 11, 22, "初窥门径", "Foot in the Door",
         "打赢历练会攒下经验。升到 10 级就能来领，早到晚到都一样。",
         "Winning battles earns EXP. Reach level 10 and claim this whenever you like."),
    22: (2, [39], 12, 23, "渐入佳境", "Finding Rhythm",
         "招式渐熟，装备也慢慢成形了。升到 30 级就能来领，没有时限。",
         "Your skills are settling in and your gear is taking shape. Reach level 30 to claim. No time limit."),
    23: (2, [40], 13, 24, "登堂入室", "The Inner Hall",
         "走到这一步，首套装备大多已经齐整。升到 60 级就能来领，没有时限。",
         "By now your first set of gear is nearly complete. Reach level 60 to claim. No time limit."),
    24: (2, [41], 14, None, "功行圆满", "Full Mastery",
         "修为已到顶点。升到 85 级就能来领，去主城放一场烟花吧。",
         "You have reached the peak. Claim at level 85, then light a firework in the main city."),
    25: (3, [42, 43, 44], 15, None, "三境寻灵", "Pets of the Wild",
         "三处野外各有灵宠栖息。去当地遇上它们，打赢并击败一只寻常灵宠就算来过；收服的和珍稀灵宠不算。",
         "Pets live on three wild maps. Win there and defeat one common Pet on each. Captured and rare Pets do not count."),
}

# 加列：表 -> [(列名, 第 5 行说明, {行 id: 值})]。旧样例行在这几列上是空的。
NEW_COLUMNS: dict[str, list[tuple[str, str, dict[int, str]]]] = {
    "Condition": [("description", "目标文字,显示在任务目标和任务栏里", {rid: row[3] for rid, row in CONDITIONS.items()})],
    "Mission": [("name", "任务名称", {rid: row[4] for rid, row in MISSIONS.items()}),
                ("description", "任务说明", {rid: row[6] for rid, row in MISSIONS.items()})],
}

NEW_ROWS: dict[str, dict[int, dict[str, object]]] = {
    "Reward": {rid: {"reward": values} for rid, values in REWARDS.items()},
    "Condition": {
        rid: {"condition_category": category, "condition1": monsters, "quantity_type": 1 if category == LEVEL_UP else 0,
              "target_count": target, "comparison_op": 0, "description": text}
        for rid, (category, monsters, target, text, _en) in CONDITIONS.items()},
    "Mission": {
        rid: {"condition_id": conditions, "mission_type": 1, "mission_sub_type": sub_type, "condition_order": 0,
              "auto_reward": 0, "reward_id": reward, "next_mission_id": following, "name": name, "description": text}
        for rid, (sub_type, conditions, reward, following, name, _name_en, text, _text_en) in MISSIONS.items()},
}


def padded(values: tuple[int, ...], width: int) -> list[int | None]:
    return [*values, *[None] * (width - len(values))]


def old_condition(category: int, first: tuple[int, ...] = (), second: tuple[int, ...] = (), target: int = 1,
                  note: str | None = None) -> list[object]:
    # condition1 五格、condition2 四格、condition3 与 condition4 各两格、valid_duration；末尾是本脚本新加的 description
    return [category, *padded(first, 5), *padded(second, 4), *[None] * 5, 0, target, 0, note, None]


def old_mission(conditions: tuple[int, ...], mission_type: int, sub_type: int, order: int, auto: int,
                following: int | None = None) -> list[object]:
    # 旧表接续任务的编号在后面两格 target_count 里又重复填了一遍；末尾是本脚本新加的 name、description
    return [*padded(conditions, 6), mission_type, sub_type, order, auto, 1, following, following, following, None, None]


# 要删的旧行，第 1 列之后的整行旧值（含槽位列与新加的列）
OLD_ROWS: dict[str, dict[int, list[object]]] = {
    "Mission": {
        1: old_mission((1, 2, 3, 4, 4, 4), 1, 1, 0, 1), 2: old_mission((1, 6, 3, 8, 8, 8), 1, 2, 1, 0),
        3: old_mission((), 1, 2, 0, 1), 4: old_mission((1,), 1, 1, 0, 1), 5: old_mission((), 1, 1, 0, 1),
        6: old_mission((1, 15, 19, 22, 24, 23), 1, 1, 0, 1),
        7: old_mission((1,), 1, 1, 0, 1, 8), 8: old_mission((1,), 1, 1, 0, 1, 9), 9: old_mission((2,), 1, 1, 0, 1, 10),
        10: old_mission((3,), 1, 1, 0, 1, 11), 11: old_mission((4,), 1, 1, 0, 1, 12), 12: old_mission((1,), 1, 1, 0, 0),
        13: old_mission((5,), 9, 1, 0, 1), 14: old_mission((27, 28), 3, 1, 0, 1),
        15: old_mission((1,), 2, 2, 0, 1), 16: old_mission((1,), 2, 1, 0, 1), 17: old_mission((29,), 2, 1, 0, 1),
    },
    "Condition": {
        **{rid: old_condition(KILL, (rid,)) for rid in range(1, 5)},
        **{rid: old_condition(KILL, (rid - 4,), target=2) for rid in range(5, 9)},
        **{rid: old_condition(KILL, (rid - 8,), target=2) for rid in range(9, 14)},
        14: old_condition(KILL, target=2),
        **{rid: old_condition(2, (rid - 14,)) for rid in range(15, 19)},
        19: old_condition(3, (1, 2, 3, 4)), 20: old_condition(3, (5, 6, 7, 8)), 21: old_condition(3, (1, 2)),
        22: old_condition(4, (1,), (2, 2, 2, 2)), 23: old_condition(5, (1,), (1, 2, 3, 4)),
        24: old_condition(LEVEL_UP, (10,)), 25: old_condition(KILL), 26: old_condition(7),
        27: old_condition(8, (15,)), 28: old_condition(8, (16,)),
        29: old_condition(KILL, (1,), target=2, note="杀春节的年兽2个"),
    },
    "Reward": {rid: [1, 2, 1, 2] for rid in range(1, 8)},
    "ActivitySchedule": {rid: [False, 0, 0, f"activity.mission.{rid}.initial", 1, 0, None, None, None, 0] for rid in (15, 16, 17)},
}
GUILD_ACTIVITY_REWARD = {2: (1, 0), 3: (2, 0)}  # 行 id -> (旧 reward_id, 新 reward_id)

TEXT_ROWS: dict[tuple[str, int, str], tuple[str, str]] = {
    **{("Mission", rid, "name"): (row[4], row[5]) for rid, row in MISSIONS.items()},
    **{("Mission", rid, "description"): (row[6], row[7]) for rid, row in MISSIONS.items()},
    **{("Condition", rid, "description"): (row[3], row[4]) for rid, row in CONDITIONS.items()},
}


def add_content(dry_run: bool) -> int:
    """加列、加行。Reward、Condition 先存，Mission 最后存：任务行落盘时它引用的行已经在了。"""
    total = 0
    for name, rows in NEW_ROWS.items():
        sheet = round3.Sheet(name)
        for column, note, values in NEW_COLUMNS.get(name, []):
            sheet.add_column(column, note, values, None)
        for rid, values in rows.items():
            sheet.add_row(rid, values)
        total += sheet.write_back(dry_run)
    return total


def clear_references(dry_run: bool) -> int:
    activity = round3.Sheet("GuildActivity")
    for rid, (old, new) in GUILD_ACTIVITY_REWARD.items():
        activity.set_cell(rid, "reward_id", old, new)
    return activity.write_back(dry_run)


def delete_old_rows(dry_run: bool) -> int:
    """被引用的后删：排期引用任务，任务引用条件和奖励。"""
    total = 0
    for name in ("ActivitySchedule", "Mission", "Condition", "Reward"):
        sheet = round3.Sheet(name)
        if dry_run:  # 预演时新列还没落盘，旧行末尾少几格空值
            for column, note, values in NEW_COLUMNS.get(name, []):
                sheet.add_column(column, note, values, None)
            sheet.changes.clear()
        for rid, old in OLD_ROWS[name].items():
            sheet.delete_row(rid, [rid, *old])
        total += sheet.write_back(dry_run)
    return total


def add_table_text(dry_run: bool) -> int:
    digest = file_digest(TABLE_TEXT)
    wb = openpyxl.load_workbook(TABLE_TEXT)
    ws = wb.worksheets[0]
    names = [c.value for c in ws[1]]
    if names[:5] != ["table_name", "row_id", "field_name", "zh_cn", "en"]:
        fail(f"{TABLE_TEXT.name} header changed: {names}")
    existing = {tuple(row[:3]): tuple(row[3:5]) for row in ws.iter_rows(min_row=2, max_col=5, values_only=True) if row[0]}
    added = 0
    for key, texts in TEXT_ROWS.items():
        if key in existing:
            if existing[key] != texts:
                fail(f"{TABLE_TEXT.name} already has {key} as {existing[key]!r}, expected {texts!r}; check before rerunning")
            continue
        ws.append([*key, *texts])
        print(f"{'[dry-run] ' if dry_run else ''}{TABLE_TEXT.name} add {key}")
        added += 1
    if not added:
        print(f"{TABLE_TEXT.name}: already patched, nothing to do")
    elif not dry_run:
        save_unless_changed(wb, TABLE_TEXT, digest)
        print(f"{TABLE_TEXT.name}: saved {added} change(s)")
    return added


def retire_ids(dry_run: bool) -> int:
    """台账格式同 tools/data_table_exporter/core/permanent_ids.py：在册升序，退役升序排在后面，LF 换行。"""
    total = 0
    for name, ids in RETIRED_IDS.items():
        path = LEDGER_DIR / f"{name}_ids.txt"
        raw = path.read_bytes()
        lines = raw.decode("utf-8").splitlines()
        entries = [line for line in lines if line and not line.startswith("#")]
        live = {int(e) for e in entries if not e.startswith("retired=")}
        retired = {int(e.removeprefix("retired=")) for e in entries if e.startswith("retired=")}
        if unknown := set(ids) - live - retired:
            fail(f"{path.name} does not record ids {sorted(unknown)}; check before rerunning")
        if set(ids) <= retired:
            print(f"{path.name}: already patched, nothing to do")
            continue
        text = "\n".join([*(line for line in lines if line.startswith("#")), *map(str, sorted(live - set(ids))),
                          *(f"retired={rid}" for rid in sorted(retired | set(ids)))]) + "\n"
        print(f"{'[dry-run] ' if dry_run else ''}{path.name} retire {len(set(ids) - retired)} id(s)")
        total += len(set(ids) - retired)
        if not dry_run:
            temp = path.with_suffix(".tmp")
            temp.write_bytes(text.encode("utf-8"))
            if path.read_bytes() != raw:
                temp.unlink()
                fail(f"{path.name} was changed by another process; nothing was written, rerun this script")
            os.replace(temp, path)
    return total


def verify() -> None:
    """存后从磁盘重读，核对新行在、旧行不在、引用都落在表里。"""
    sheets = {name: round3.Sheet(name) for name in (*NEW_ROWS, "ActivitySchedule", "GuildActivity")}
    for name, rows in NEW_ROWS.items():
        bad = [rid for rid, values in rows.items() if rid not in sheets[name].rows or not sheets[name].row_matches(rid, values)]
        if bad:
            fail(f"after saving, {name}.xlsx rows {bad} are missing or differ")
        # 新行必须落在数据区：表头行之后有空行，加行时行号算错会写进导表器不读的位置
        if low := [rid for rid, row in sheets[name].rows.items() if row < round3.FIRST_DATA_ROW]:
            fail(f"after saving, {name}.xlsx rows {low} are above the data area")
    for name, rows in OLD_ROWS.items():
        if left := sorted(set(rows) & set(sheets[name].rows)):
            fail(f"after saving, {name}.xlsx still has retired rows {left}")
    for rid, (_old, new) in GUILD_ACTIVITY_REWARD.items():
        if sheets["GuildActivity"].cell(rid, "reward_id").value != new:
            fail(f"after saving, GuildActivity.xlsx id {rid} reward_id is not {new}")
    print("read back OK")


def self_check() -> None:
    """补丁内容自身的一致性。"""
    for rid, (_sub, conditions, reward, following, name, name_en, text, text_en) in MISSIONS.items():
        assert set(conditions) <= set(CONDITIONS) and reward in REWARDS, rid
        assert following is None or MISSIONS[following][0] == MISSIONS[rid][0], rid  # 只在同一条线里接续
        assert 0 < len(name) <= 8 and 0 < len(name_en) <= 18, rid  # 任务列表的名称栏宽
        assert 0 < len(text) <= 60 and 0 < len(text_en) <= 125, rid  # 说明区两行
    assert {c for row in MISSIONS.values() for c in row[1]} == set(CONDITIONS)
    assert sorted(row[2] for row in MISSIONS.values()) == sorted(REWARDS)
    assert len({text for *_rest, text, _en in CONDITIONS.values()}) == len(CONDITIONS)
    given: dict[int, int] = {}
    for item_a, count_a, item_b, count_b in REWARDS.values():
        given[item_a] = given.get(item_a, 0) + count_a
        given[item_b] = given.get(item_b, 0) + count_b
    # 策划文档 §2.4 的合计
    assert given == {ENLIGHTENMENT_PAGE: 40, REFORGE_SAND: 10, CITY_LANTERN: 3, STAR_CHARM: 1, CITY_FIREWORK: 1}, given
    for name, ids in RETIRED_IDS.items():
        assert set(ids) == set(OLD_ROWS[name.capitalize()])


def main() -> None:
    parser = argparse.ArgumentParser(description="Replace the sample missions and rewards with real content (idempotent).")
    parser.add_argument("--dry-run", action="store_true", help="print the changes without writing")
    args = parser.parse_args()
    self_check()
    total = add_content(args.dry_run) + add_table_text(args.dry_run) + clear_references(args.dry_run)
    total += delete_old_rows(args.dry_run) + retire_ids(args.dry_run)
    if not args.dry_run:
        verify()
    print(f"done: {total} change(s) {'would be made' if args.dry_run else 'made'}")


if __name__ == "__main__":
    main()
