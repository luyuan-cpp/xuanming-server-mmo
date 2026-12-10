#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""万象阁支付拉起失败文案的 UiText 补丁（docs/design/payment-recharge.md §22.10，2026-12-09）。

平台支付桥拉起失败时把文字放进 PayLaunch.Error，交易窗口状态栏原样显示。
安卓 App（微信 / 支付宝）与小游戏（微信 / 抖音）这两个桥只在真机编译（#if UNITY_ANDROID / UNITY_WEBGL && !UNITY_EDITOR），
编辑器的编译体检扫不到，先前的本地化漏了它们：文字写死成中文，英文语种下也显示中文。
UiText_Game.xlsx 追加 GAME_JUBAOZHAI_0249..0256；「支付参数缺失，请重试。」复用商店桥已在用的 GAME_JUBAOZHAI_0220。
写表机制复用 trade_status_text_xlsx_patch.py：按 const_name 幂等、ID 与永久账本防冲突、保存前防并发改动、保存后读回核对。

用法（仓库根目录）：python tools/scripts/jubaozhai_pay_launch_text_xlsx_patch.py [--dry-run]
之后照常导表，客户端 UiTextIds 与多语言包随之更新。
"""

from __future__ import annotations

import argparse
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))

from trade_status_text_xlsx_patch import load_ledger, patch_additions  # noqa: E402  写表机制，见文件头

ANDROID = "Game/Jubaozhai/AndroidPayBridges.cs"
MINIGAME = "Game/Jubaozhai/MinigamePayBridges.cs"

# (id, const_name, zh_cn, en, 用到这条文案的客户端源文件)
ADDITIONS: list[tuple[int, str, str, str, str]] = [
    (303941, "GAME_JUBAOZHAI_0249", "支付界面不可用，请重试。", "Payment screen unavailable. Please try again.", ANDROID),
    (303942, "GAME_JUBAOZHAI_0250", "微信支付组件初始化失败。", "WeChat Pay failed to initialize.", ANDROID),
    (303943, "GAME_JUBAOZHAI_0251", "没能打开微信，请确认已安装微信。", "Failed to open WeChat. Please make sure WeChat is installed.", ANDROID),
    (303944, "GAME_JUBAOZHAI_0252", "这个安装包没有带微信支付组件。", "This build does not include WeChat Pay.", ANDROID),
    (303945, "GAME_JUBAOZHAI_0253", "打开微信支付失败，请稍后再试。", "Failed to open WeChat Pay. Please try again later.", ANDROID),
    (303946, "GAME_JUBAOZHAI_0254", "这个安装包没有带支付宝支付组件。", "This build does not include Alipay.", ANDROID),
    (303947, "GAME_JUBAOZHAI_0255", "打开支付宝失败，请稍后再试。", "Failed to open Alipay. Please try again later.", ANDROID),
    (303948, "GAME_JUBAOZHAI_0256", "支付没有完成。", "Payment was not completed.", MINIGAME),
]


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument("--dry-run", action="store_true")
    args = parser.parse_args()
    patch_additions(load_ledger(), ADDITIONS, args.dry_run)


if __name__ == "__main__":
    main()
