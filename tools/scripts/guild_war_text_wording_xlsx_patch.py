#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""帮战战报文案的用词统一（docs/design/localization-ui-text-system.md 第十一节 11.4，2026-12-11）。

帮战战报原先由服务端拼好中文整句下发，现在只发 ID 和数字，句子由客户端按 GAME_GUILD_0318..0328 拼。
1. UiText_Game.xlsx：这批文案的英文有几处与表里已有的说法不一致，统一成
   灵脉 = Vein / Spirit Vein、追杀令 = Bounty Order、约战 = Duel。中文不动。
2. UiText_Ui.xlsx 的 UI_GUILD_0109 去掉等级与出战宠物两个占位符：野外目标列表不再带这两项。

写表机制复用 trade_status_text_xlsx_patch.py：按 const_name 幂等、中文被人改过就报错退出、保存前防并发改动、保存后读回核对。

用法（仓库根目录）：python tools/scripts/guild_war_text_wording_xlsx_patch.py [--dry-run]
之后照常导表，客户端多语言包随之更新。
"""

from __future__ import annotations

import argparse
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))

from trade_status_text_xlsx_patch import patch_updates  # noqa: E402  写表机制，见文件头

# const_name -> (中文, 统一用词后的英文)
ENGLISH: dict[str, tuple[str, str]] = {
    "GAME_GUILD_0319": ("灵脉守卫", "Vein Guard"),
    "GAME_GUILD_0321": ("【{0}】击溃了【{1}】镇守的【{2}】大旗，灵脉回归无主！",
                        "[{0}] broke the banner [{1}] held at [{2}]. The vein is unclaimed again!"),
    "GAME_GUILD_0322": ("【{0}】{1} 追杀【{2}】{3} 得手，追杀令销单，赏金 {4} 银两归追兵！",
                        "[{0}] {1} hunted down [{2}] {3}. The Bounty Order is closed and the {4} Silver goes to the hunter!"),
    "GAME_GUILD_0323": ("【{0}】{1} 连续反杀追兵，撕毁追杀令，夺走一半赏金 {2} 银两！",
                        "[{0}] {1} kept beating the hunters, tore up the Bounty Order and took half the bounty: {2} Silver!"),
    "GAME_GUILD_0324": ("【{0}】{1} 反杀了【{2}】的追兵 {3}！不同追兵反杀 {4}/{5}，满数即撕毁追杀令。",
                        "[{0}] {1} beat hunter {3} from [{2}]! Different hunters beaten: {4}/{5}. "
                        "At the full count the Bounty Order is torn up."),
    "GAME_GUILD_0325": ("约战大捷：{0} {1}:{2} 胜 {3}", "Duel won: {0} beat {3} {1}:{2}"),
    "GAME_GUILD_0326": ("势均力敌：{0} {1}:{2} 平 {3}", "Duel drawn: {0} {1}:{2} {3}"),
    "GAME_GUILD_0328": ("追杀令赏金扣款未成功，追杀令已作废。", "The bounty payment failed. The Bounty Order has been voided."),
}

# const_name -> (旧中文, 新中文, 新英文)
TARGET_ROW: dict[str, tuple[str, str, str]] = {
    "UI_GUILD_0109": ("[{0}] {1}  Lv.{2}  出战：{3}  {4}人", "[{0}] {1}  {2}人", "[{0}] {1}  {2}p"),
}


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument("--dry-run", action="store_true")
    args = parser.parse_args()
    patch_updates(args.dry_run, {name: (zh, zh, en) for name, (zh, en) in ENGLISH.items()}, "UiText_Game.xlsx")
    patch_updates(args.dry_run, TARGET_ROW)


if __name__ == "__main__":
    main()
