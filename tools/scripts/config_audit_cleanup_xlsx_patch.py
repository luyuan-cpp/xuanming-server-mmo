#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""配表合规审计的收尾补丁（docs/planning/balance-simulation-90pt-report-20261210.md 0.19，2026-12-25）。

改表（默认执行）：
1. GuildDonate 与 RewardedAdSlot 的 daily_limit 列改名 weekly_limit，说明改成按周：服务端一直按周重置，旧名字误导人。
   两张表的 schema 已同步，字段号不变。表和 schema 要在同一次提交里，缺一个就整批读不了表。
2. MysteryMerchantGoods 10～12 号 weight 改 0 停售：卖的是旧规则装备（equip_profile = 0），强化要用的 2001 强化石
   没有任何来源，买到手也练不了。weight = 0 是 docs/design/mystery-merchant.md §3.2 写明的停售手段。
3. SpiritShopGoods 401 新春四喜大礼盒计入首套终身 300 份共享限额（1 号组，占 120 份），商品说明写明，中英文同步
   （docs/planning/spirit-shop-v2-festival-and-bundles.md 2.4）。限额不够时的提示原来只说「提速包」，礼盒也会弹它，一并改掉。

4. 首领名统一：试炼卡片和 31～34 号任务目标写的是「重甲 / 玄盾 / 幽毒首领、玄毒护卫」，战斗里、试炼志和策划文档写的是
   「破阵 / 灵障 / 玄毒首领、缚灵护卫」，玩家会当成不同的怪。中文统一成后一套，英文每个首领也只留一个译名。

删表（加 --drop-globalvariable 才执行）：
5. 删 GlobalVariable：只有一行「非正常下线时间 = 1200」，没有代码读它，数值列又没填 owner，从来没导出过。
   源表、schema、本仓与客户端的生成物、C++ 工程登记、导表配置一起删。各语言的加载器要重新导表才会去掉它，
   删完到导表之间编译不过，所以只在马上要导表时跑，并确认没有别的窗口在编译。

幂等：每处先核对旧值，已是新值就跳过；既不是旧值也不是新值就报错退出、那个文件一处都不写（有人改过，先查清楚）。
读改存复用第三轮脚本的工具：保存走 xlsx_atomic_save.save_unless_changed，读之后文件被改过就中止，重跑即可。

用法（仓库根目录）：python tools/scripts/config_audit_cleanup_xlsx_patch.py [--drop-globalvariable] [--dry-run]
之后照常导表（dev.bat gen）。
"""

from __future__ import annotations

import argparse
import os
import re
import subprocess
import sys
from pathlib import Path

try:
    import openpyxl
except ImportError as exc:  # pragma: no cover
    sys.exit(f"openpyxl is required: {exc}")
import battle_balance_round3_xlsx_patch as round3
from xlsx_atomic_save import file_digest, save_unless_changed


def fail(message: str) -> "NoReturn":
    sys.exit(f"[config_audit_cleanup] ERROR: {message}")


round3.fail = fail  # 第三轮的读改存工具报错时用本脚本前缀

WEEKLY_NOTES = {  # 表 -> 限次列的旧说明、新说明
    "GuildDonate": ("每游戏日次数上限(>=1);游戏日 = UTC+8 每天 05:00 切日", "每周次数上限(>=1);UTC+8 周一 05:00 切周"),
    "RewardedAdSlot": ("每日最大领取次数(UTC+8 05:00切日,默认2)", "每周最大领取次数(UTC+8 周一 05:00切周,默认14)"),
}

MERCHANT_WEIGHTS = {10: 40, 11: 40, 12: 15}  # 青锋剑、青纱袍、寒铁剑：旧权重，全部改 0

GIFT_BOX = 401
GIFT_BOX_CELLS = {
    "description": ("春节限时 4 合 1 绑定礼盒：含打造材料×60 + 百炼石×60 + 定星保底符×2 + 角色形象卡×1（全绑定仅自用，0 战力上限加成）。",
                    "春节限时绑定礼盒，仅自用：含 60 份打造材料 + 60 份百炼石（共 120 份），计入首套终身 300 份共享限额，不增加战力上限。"),
    "limit_group_id": (0, 1),
    "limit_group_weight": (0, 120),
}
# 译文表：文件、前三列（定位一行）、(中文, 英文) 旧值、新值。两张表的第 4、5 列都是 zh_cn、en
TEXT_ROWS = [
    ("TableText.xlsx", ("SpiritShopGoods", GIFT_BOX, "description"),
     (GIFT_BOX_CELLS["description"][0],
      "Spring Festival limited 4-in-1 bound gift box: Forging Materials x60 + Tempering Stones x60 + Star-Fix Pity Talismans x2 "
      "+ Appearance Card x1 (all bound self-use, 0 power cap boost)."),
     # 英文把限额写在最前面：横屏卡片的说明只有一行，超出的部分会被省略号截掉
     (GIFT_BOX_CELLS["description"][1],
      "Spring Festival bound gift box: its 120 materials count toward the 300-unit lifetime starter cap. "
      "Self-use only; does not raise max power ceiling.")),
    ("UiText_Game.xlsx", (302716, "GAME_SPIRITSHOP_0020", "Game_SpiritShop"),
     ("该类提速包已达终身限购总额。", "Lifetime purchase limit reached for this boost pack type."),
     ("首套终身共享限额剩余不足，买不了这一份。", "Not enough of the lifetime starter cap left for this item.")),
]

BOSS_NAMES = {  # 旧叫法 -> 统一后的叫法；旧叫法在这几张表里没有别的意思，见到就换
    "重甲首领": "破阵首领", "玄盾首领": "灵障首领", "幽毒首领": "玄毒首领", "玄毒护卫": "缚灵护卫",
    "Armored Boss": "Arraybreaker Boss", "Array Breaker Boss": "Arraybreaker Boss",
    "Mystic Shield Boss": "Spirit Barrier Boss", "Spirit Ward Boss": "Spirit Barrier Boss", "Spirit-Barrier Boss": "Spirit Barrier Boss",
    "Mystic Venom Boss": "Dark Venom Boss", "Dark-Venom Boss": "Dark Venom Boss",
    "Mystic Venom Guard": "Soulbind Guard", "Spirit-Bind Guard": "Soulbind Guard",
}
BOSS_NAME_FILES = ("Condition.xlsx", "localization/TableText.xlsx", "localization/UiText_Game.xlsx", "localization/UiText_Ui.xlsx")

CLIENT_ROOT = round3.REPO_ROOT.parent / "mmorpg-client"
GLOBALVARIABLE_NAME = re.compile(rb"global(?:variable|_abnormal_logout)", re.IGNORECASE)  # 后一个是它的常量文件
# generated/code/go 被 git 忽略也要清：导表器把它整棵拷到 go/shared/generated，留着旧文件就又回来了。
# robot/vendor 不在这里：重新 go mod vendor 时整棵重建
GLOBALVARIABLE_DIRS = {
    round3.REPO_ROOT: ("data", "generated", "cpp/generated/table", "go/shared/generated",
                       "java/config_node/src/main/java/com/game/table"),
    CLIENT_ROOT: ("Assets/Scripts/Table/Generated", "Assets/StreamingAssets/Tables"),
}
# 手工维护的工程登记（导表器不管）：文件 -> 要去掉的条目数。前一个是单行，后一个是三行一组
CPP_PROJECTS = {"CMakeLists.txt": 2, "table.vcxproj": 7, "table.vcxproj.filters": 7}
CPP_PROJECT_ENTRY = re.compile(
    rb'^[ \t]*(?:(?:code|proto)/globalvariable_table[\w.]*'
    rb'|<Cl(?:Include|Compile) Include="[^"\n]*(?:globalvariable_table|global_abnormal_logout)[^"\n]*"'
    rb'(?: />|>\r?\n[^\n]*\n[ \t]*</Cl(?:Include|Compile)>))\r?\n',
    re.MULTILINE)


def patch_weekly_column(name: str, old_note: str, new_note: str, dry_run: bool) -> int:
    sheet = round3.Sheet(name)
    old, new = "daily_limit", "weekly_limit"
    if old in sheet.header:
        sheet.header[new] = sheet.header.pop(old)
        sheet.ws.cell(row=1, column=sheet.header[new], value=new)
        sheet.changes.append(f"rename column {old!r} -> {new!r}")
    elif new not in sheet.header:
        fail(f"{name}.xlsx has neither {old!r} nor {new!r}")
    note = sheet.ws.cell(row=round3.DESC_ROW, column=sheet.header[new])
    if note.value != new_note:
        if note.value != old_note:
            fail(f"{name}.xlsx {new!r} note is {note.value!r}; someone changed it -- check before rerunning")
        note.value = new_note
        sheet.changes.append(f"note of {new!r}: per game day -> per week")
    return sheet.write_back(dry_run)


def patch_shops(dry_run: bool) -> int:
    merchant = round3.Sheet("MysteryMerchantGoods")
    for rid, weight in MERCHANT_WEIGHTS.items():
        merchant.set_cell(rid, "weight", weight, 0)
    shop = round3.Sheet("SpiritShopGoods")
    for column, (old, new) in GIFT_BOX_CELLS.items():
        shop.set_cell(GIFT_BOX, column, old, new)
    return merchant.write_back(dry_run) + shop.write_back(dry_run)


def patch_text(name: str, key: tuple, old: tuple, new: tuple, dry_run: bool) -> int:
    path = round3.DATA_DIR / "localization" / name
    digest = file_digest(path)
    wb = openpyxl.load_workbook(path)
    ws = wb.worksheets[0]
    if (columns := [c.value for c in ws[1][3:5]]) != ["zh_cn", "en"]:
        fail(f"{name} columns 4 and 5 should be zh_cn and en, found {columns}")
    rows = [row for row in ws.iter_rows(min_row=2, max_col=5) if tuple(c.value for c in row[:3]) == key]
    if len(rows) != 1:
        fail(f"{name} should have exactly one row for {key}, found {len(rows)}")
    current = tuple(c.value for c in rows[0][3:5])
    if current == new:
        print(f"{name}: already patched, nothing to do")
        return 0
    if current != old:
        fail(f"{name} row {key} is {current!r}; someone changed it -- check before rerunning")
    rows[0][3].value, rows[0][4].value = new
    print(f"{'[dry-run] ' if dry_run else ''}{name} rewrite {key} (zh_cn, en)")
    if not dry_run:
        save_unless_changed(wb, path, digest)
        print(f"{name}: saved 1 change(s)")
    return 1


def patch_boss_names(relative: str, dry_run: bool) -> int:
    path = round3.DATA_DIR / relative
    digest = file_digest(path)
    wb = openpyxl.load_workbook(path)
    changed = 0
    for cell in (cell for row in wb.worksheets[0].iter_rows() for cell in row if isinstance(cell.value, str)):
        text = cell.value
        for old, new in BOSS_NAMES.items():
            text = text.replace(old, new)
        if text != cell.value:
            cell.value = text
            changed += 1
            print(f"{'[dry-run] ' if dry_run else ''}{path.name} {cell.coordinate} boss name -> {text[:60]!r}")
    if not changed:
        print(f"{path.name}: boss names already patched, nothing to do")
    elif not dry_run:
        save_unless_changed(wb, path, digest)
        print(f"{path.name}: saved {changed} change(s)")
    return changed


def rewrite(path: Path, raw: bytes, new: bytes, what: str, dry_run: bool) -> int:
    if new == raw:
        print(f"{path.name}: already patched, nothing to do")
        return 0
    print(f"{'[dry-run] ' if dry_run else ''}{path.name} {what}")
    if not dry_run:
        temp = path.with_name(path.name + ".tmp")
        temp.write_bytes(new)
        if path.read_bytes() != raw:
            temp.unlink()
            fail(f"{path.name} was changed by another process; it was left alone, rerun this script")
        os.replace(temp, path)
    return 1


def drop_globalvariable(dry_run: bool) -> int:
    if not CLIENT_ROOT.is_dir():
        fail(f"client repository not found at {CLIENT_ROOT}; the exporter refuses to finish while its stale copies remain")
    total = 0
    # 先改登记和配置，再删文件：中途停下时重跑能接着做完
    for name, expected in CPP_PROJECTS.items():
        path = round3.REPO_ROOT / "cpp" / "generated" / "table" / name
        raw = path.read_bytes()
        new, count = CPP_PROJECT_ENTRY.subn(b"", raw)
        if count not in (0, expected) or GLOBALVARIABLE_NAME.search(new):
            fail(f"{name}: found {count} GlobalVariable entries, expected {expected}; check before rerunning")
        total += rewrite(path, raw, new, f"remove {count} GlobalVariable entries", dry_run)
    config = round3.REPO_ROOT / "tools" / "data_table_exporter" / "exporter_config.yaml"
    raw = config.read_bytes()
    total += rewrite(config, raw, raw.replace(b"constant_tables: [GlobalVariable]", b"constant_tables: []"),
                     "constant_tables: [GlobalVariable] -> []", dry_run)
    for root, dirs in GLOBALVARIABLE_DIRS.items():
        listed = subprocess.run(["git", "-C", str(root), "ls-files", "-z", "--cached", "--others", "--", *dirs],
                                check=True, capture_output=True).stdout.split(b"\0")
        stale = sorted({p.decode("utf-8") for p in listed if GLOBALVARIABLE_NAME.search(p.rsplit(b"/", 1)[-1])})
        stale = [p for p in stale if (root / p).exists()]
        for relative in stale:
            print(f"{'[dry-run] ' if dry_run else ''}{root.name} delete {relative}")
            if not dry_run:
                (root / relative).unlink()
        total += len(stale)
    return total


def main() -> None:
    parser = argparse.ArgumentParser(description="Finish the table compliance audit cleanups (idempotent).")
    parser.add_argument("--drop-globalvariable", action="store_true",
                        help="also remove the unused GlobalVariable table and its generated files; run the exporter right after")
    parser.add_argument("--dry-run", action="store_true", help="print the changes without writing")
    args = parser.parse_args()
    total = sum(patch_weekly_column(name, *notes, args.dry_run) for name, notes in WEEKLY_NOTES.items()) + patch_shops(args.dry_run)
    total += sum(patch_text(*row, args.dry_run) for row in TEXT_ROWS)
    total += sum(patch_boss_names(name, args.dry_run) for name in BOSS_NAME_FILES)
    if args.drop_globalvariable:
        total += drop_globalvariable(args.dry_run)
    print(f"done: {total} change(s) {'would be made' if args.dry_run else 'made'}")


if __name__ == "__main__":
    main()
