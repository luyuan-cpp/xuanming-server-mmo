#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""战斗回合三阶段与自动指令的界面文案补丁（UiText_Ui.xlsx）。

在 UiText_Ui.xlsx 尾部追加 UI_BATTLE_0576、0577（永久 ID 405498、405499）：
「回合结束」是战斗屏的阶段提示，「系统选技能」显示在自动按钮上（还没保存指令时）。
设计见 docs/planning/battle-round-flow-and-auto-command-v1.md §7.5。
写法、幂等与并发保护复用 tournament_level_tip_xlsx_patch.py 的 patch_ui_text。

用法（仓库根目录）：python tools/scripts/battle_round_flow_text_xlsx_patch.py [--dry-run]
"""

from __future__ import annotations

import argparse

from tournament_level_tip_xlsx_patch import LOC_DIR, patch_ui_text

UI_TEXTS: list[tuple[int, str, str, str]] = [
    (405498, "UI_BATTLE_0576", "回合结束", "Turn over"),
    (405499, "UI_BATTLE_0577", "系统选技能", "Auto-pick skill"),
]


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument("--dry-run", action="store_true")
    args = parser.parse_args()
    patch_ui_text(
        LOC_DIR / "UiText_Ui.xlsx",
        "Ui_Battle",
        "UI/Ugui/Battle/BattleScreen.cs",
        UI_TEXTS,
        args.dry_run,
    )


if __name__ == "__main__":
    main()
