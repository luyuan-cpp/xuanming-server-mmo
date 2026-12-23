#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""卖家信用页上两条只给店主本人看的文字(docs/design/jubaozhai-market.md §15.14)。

UiText_Ui.xlsx 追加:
1. 「同时在售上限」,接在「当前持有者起算日」那一行后面:信用低的卖家要看得到自己为什么只能挂 5 单;
2. 信用被异地换机清 0 之后怎么补回,接在清 0 的说明后面。
服务端只在查自己的信用时给上限(SellerCreditView.listing_limit),看别人的店铺这两条都不显示。
写法、幂等与并发保护全用 tournament_level_tip_xlsx_patch.py 的 patch_ui_text:已是目标内容只报告、不改文件;
同名或同号已被别的内容占用就中止;保存前核对文件载入后没被别的窗口改过,改过就中止,重跑即可。

用法(仓库根目录):python tools/scripts/seller_listing_limit_text_xlsx_patch.py [--dry-run]
之后照常导表(dev.bat gen),客户端的 UiTextIds.UI_JUBAOZHAI_0341、_0342 才有定义。
"""

from __future__ import annotations

import argparse

from tournament_level_tip_xlsx_patch import LOC_DIR, patch_ui_text

# (永久 ID, 常量名, 中文, 英文);ID 取写脚本时全部 UiText 表与台账里 UiText_Ui 号段的下两个空号。
UI_TEXTS: list[tuple[int, str, str, str]] = [
    (405462, "UI_JUBAOZHAI_0341", "    同时在售上限：{0} 单", "    Active Listing Limit: {0}"),
    (405463, "UI_JUBAOZHAI_0342", "\n如果一直是你本人在用这个角色，请联系支持，核实后可以补回。",
     "\nIf you are the only one who has used this character, contact support: the credit can be restored once verified."),
]


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument("--dry-run", action="store_true")
    args = parser.parse_args()
    patch_ui_text(LOC_DIR / "UiText_Ui.xlsx", "Ui_Jubaozhai", "UI/Ugui/Jubaozhai/EconomyTradeUiViews.cs", UI_TEXTS, args.dry_run)


if __name__ == "__main__":
    main()
