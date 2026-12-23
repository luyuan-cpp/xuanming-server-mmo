#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""群仙问道赛总览卡助威区在助威截止以后的说明文字(docs/design/smoke-only-defect-gates.md 第 7 节 B「第四轮补齐」D30)。

UiText_Ui.xlsx 追加一条:本人没投、服务端说不再收助威(cheer_window_open=false)时,说明行不再邀请玩家去助威,
改说已截止、去榜单看各队的助威人气(榜单那一列就叫「助威人气」)。
写法、幂等与并发保护全用 tournament_level_tip_xlsx_patch.py 的 patch_ui_text:已是目标内容只报告、不改文件;
同名或同号已被别的内容占用就中止;保存前核对文件载入后没被别的窗口改过,改过就中止,重跑即可。

用法(仓库根目录):python tools/scripts/tournament_cheer_closed_text_xlsx_patch.py [--dry-run]
之后照常导表(dev.bat gen),客户端的 UiTextIds.UI_TOURNAMENT_0317 才有定义。
"""

from __future__ import annotations

import argparse

from tournament_level_tip_xlsx_patch import LOC_DIR, patch_ui_text

# (永久 ID, 常量名, 中文, 英文);ID 取写脚本时全部 UiText 表与台账里 UiText_Ui 号段的下一个空号。
UI_TEXTS: list[tuple[int, str, str, str]] = [
    (405461, "UI_TOURNAMENT_0317", "本季助威已截止，可在榜单查看各战队的助威人气。",
     "Cheering has closed for this season. Check each team's Cheers on the rankings."),
]


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument("--dry-run", action="store_true")
    args = parser.parse_args()
    patch_ui_text(LOC_DIR / "UiText_Ui.xlsx", "Ui_Tournament", "UI/Ugui/Tournament/TournamentWindow.cs", UI_TEXTS, args.dry_run)


if __name__ == "__main__":
    main()
