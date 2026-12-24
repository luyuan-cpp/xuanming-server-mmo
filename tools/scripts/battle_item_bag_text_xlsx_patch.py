#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""战斗道具背包 1:1 界面双语文案补丁（UiText_Ui.xlsx）。

在 UiText_Ui.xlsx 尾部追加 UI_BATTLE_0542..0575（永久 ID 405464..405497），
供 BattleItemBagModel / BattleItemBagPanel / BattleScreen 全量走 UiTextIds，零硬编码中文。
写法、幂等与并发保护复用 tournament_level_tip_xlsx_patch.py 的 patch_ui_text。

用法（仓库根目录）：python tools/scripts/battle_item_bag_text_xlsx_patch.py [--dry-run]
"""

from __future__ import annotations

import argparse

from tournament_level_tip_xlsx_patch import LOC_DIR, patch_ui_text

UI_TEXTS: list[tuple[int, str, str, str]] = [
    (405464, "UI_BATTLE_0542", "战斗道具", "Battle Items"),
    (405465, "UI_BATTLE_0543", "当前行动：{0}", "Acting: {0}"),
    (405466, "UI_BATTLE_0544", "可用道具 {0} 种", "{0} Usable"),
    (405467, "UI_BATTLE_0545", "适用：友方角色 / 友方灵宠", "Targets: Ally Hero / Ally Pet"),
    (405468, "UI_BATTLE_0546", "本场用药：不限次", "Uses: Unlimited"),
    (405469, "UI_BATTLE_0547", "PVP 本场余次：{0} / {1}", "PVP Uses Left: {0} / {1}"),
    (405470, "UI_BATTLE_0548", "回血", "Heal HP"),
    (405471, "UI_BATTLE_0549", "回蓝", "Restore MP"),
    (405472, "UI_BATTLE_0550", "双补", "HP & MP"),
    (405473, "UI_BATTLE_0551", "仅展示本场可用道具 · 战中消耗于战后结算，未用原样留存",
     "Battle-usable items only · Consumed on settlement; unused items stay intact"),
    (405474, "UI_BATTLE_0552", "回血丹药", "HP Elixir"),
    (405475, "UI_BATTLE_0553", "回蓝丹药", "MP Elixir"),
    (405476, "UI_BATTLE_0554", "双补丹药", "Dual Elixir"),
    (405477, "UI_BATTLE_0555", "恢复气血 +{0}", "Restore HP +{0}"),
    (405478, "UI_BATTLE_0556", "恢复法力 +{0}", "Restore MP +{0}"),
    (405479, "UI_BATTLE_0557", "剩余 {0}", "Left {0}"),
    (405480, "UI_BATTLE_0558", "对象：友方角色 / 友方灵宠", "Target: Ally Hero / Ally Pet"),
    (405481, "UI_BATTLE_0559", "选择友方目标", "Select Ally Target"),
    (405482, "UI_BATTLE_0560", "角色 / 灵宠皆可用", "Hero & Pet Eligible"),
    (405483, "UI_BATTLE_0561", "队友", "Ally"),
    (405484, "UI_BATTLE_0562", "战场点选", "Pick on Field"),
    (405485, "UI_BATTLE_0563", "确认使用", "Confirm Use"),
    (405486, "UI_BATTLE_0564", "当前行囊暂无战斗可用道具\n战前可于药铺或市集备好丹药",
     "No battle-usable items in bag\nStock up on elixirs before battle"),
    (405487, "UI_BATTLE_0565", "未选中道具", "No Item Selected"),
    (405488, "UI_BATTLE_0566", "选定道具后可对友方角色或灵宠使用",
     "Select an item to use on an ally hero or pet"),
    (405489, "UI_BATTLE_0567", "当前分类暂无可用道具", "No usable items in this category"),
    (405490, "UI_BATTLE_0568", "请为【{0}】选择友方角色或灵宠", "Select an ally hero or pet for [{0}]"),
    (405491, "UI_BATTLE_0569", "本场活动战斗禁用道具", "Items are disabled in this event battle"),
    (405492, "UI_BATTLE_0570", "金疮丹", "Healing Elixir"),
    (405493, "UI_BATTLE_0571", "凝气露", "Spirit Dew"),
    (405494, "UI_BATTLE_0572", "培元丹", "Harmony Pill"),
    (405495, "UI_BATTLE_0573", "道门常备疗伤灵丹，临阵服之立补气血。",
     "A staple Taoist remedy that restores HP in battle."),
    (405496, "UI_BATTLE_0574", "清灵聚气之露，临阵服之立复法力。",
     "Clear spiritual dew that restores MP in battle."),
    (405497, "UI_BATTLE_0575", "调和阴阳之灵丹，临阵服之兼补气血与法力。",
     "Balanced Taoist elixir restoring both HP and MP in battle."),
]


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument("--dry-run", action="store_true")
    args = parser.parse_args()
    patch_ui_text(
        LOC_DIR / "UiText_Ui.xlsx",
        "Ui_Battle",
        "UI/Ugui/Battle/BattleItemBagPanel.cs",
        UI_TEXTS,
        args.dry_run,
    )


if __name__ == "__main__":
    main()
