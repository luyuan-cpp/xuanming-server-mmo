#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""帮徽买断扣了款却没能解锁时的提示文案(docs/design/fair-monetization-v2-asset-seams.md 第 5.5 节)。

UiText_Game.xlsx 追加一条:扣款途中帮会解散了,徽记没能解锁,灵石正在原额退回。回包和推送(EMBLEM_UNLOCK_REFUNDING)共用这一句。
写法、幂等与并发保护全用 tournament_level_tip_xlsx_patch.py 的 patch_ui_text:已是目标内容只报告、不改文件;
同名或同号已被别的内容占用就中止;保存前核对文件载入后没被别的窗口改过,改过就中止,重跑即可。

用法(仓库根目录):python tools/scripts/guild_emblem_refunding_text_xlsx_patch.py [--dry-run]
之后照常导表(dev.bat gen),客户端的 UiTextIds.GAME_GUILD_0341 才有定义。
"""

from __future__ import annotations

import argparse

from tournament_level_tip_xlsx_patch import LOC_DIR, patch_ui_text

# (永久 ID, 常量名, 中文, 英文);ID 取写脚本时全部 UiText 表与台账里 UiText_Game 号段的下一个空号。
UI_TEXTS: list[tuple[int, str, str, str]] = [
    (304065, "GAME_GUILD_0341", "帮会徽记未能解锁，扣除的灵石正在原额退回。",
     "The guild emblem could not be unlocked. The Spirit Stones deducted are being refunded in full."),
]


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument("--dry-run", action="store_true")
    args = parser.parse_args()
    patch_ui_text(LOC_DIR / "UiText_Game.xlsx", "Game_Guild", "Game/Guild/GuildClient.cs", UI_TEXTS, args.dry_run)


if __name__ == "__main__":
    main()
