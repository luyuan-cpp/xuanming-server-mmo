#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""新手四步非阻塞情景弱引导与路牌任务一键直达（V1）中英文多语言表补丁。

参见 docs/design/starter-onboarding-weak-guide-v1.md。
向 data/localization/UiText_Game.xlsx 幂等追加中英双语词条（304146..304166），
保存前走 tournament_level_tip_xlsx_patch.patch_ui_text 校验并发指纹与唯一性。

用法（仓库根目录）：
  python tools/scripts/starter_onboarding_v1_text_xlsx_patch.py [--dry-run]
之后执行导表，生成客户端 UiTextIds.cs 与 locale_zh_cn.pb / locale_en.pb。
"""

from __future__ import annotations

import argparse

from tournament_level_tip_xlsx_patch import LOC_DIR, patch_ui_text

UI_TEXTS: list[tuple[int, str, str, str]] = [
    (304146, "GAME_ONBOARD_TAG", "新手指引", "Starter Guide"),
    (304147, "GAME_ONBOARD_STEP1_TRIAL",
     "新手指引 (1/4)：灵宠【绛铃】已随行出战，前往【首领试炼】初试身手",
     "Starter Guide (1/4): Pet Jiangling is ready! Enter Boss Trial for your first battle"),
    (304148, "GAME_ONBOARD_BTN_GO_TRIAL", "前往试炼", "Go to Trial"),
    (304149, "GAME_ONBOARD_STEP2_CHAR_CMD",
     "新手指引 (2/4)：每回合人宠各出 1 招，请先为【角色】选择攻击或法术",
     "Starter Guide (2/4): Character & Pet each act once -- pick a Character move first"),
    (304150, "GAME_ONBOARD_STEP2_PET_CMD",
     "新手指引 (2/4)：轮到【灵宠】出手！任选攻击/障碍/辅助 1 招即可开战",
     "Starter Guide (2/4): Now command your Pet! Pick 1 Attack/Control/Support move"),
    (304151, "GAME_ONBOARD_STEP3_QUICK_PARRY",
     "新手指引 (3/4)：首领本轮蓄力重击！点下方【一键化劲防御】减伤并震出破绽",
     "Starter Guide (3/4): Boss heavy strike incoming! Tap Quick Parry Defend below to counter"),
    (304152, "GAME_ONBOARD_BTN_GOT_IT", "知道了", "Got It"),
    (304153, "GAME_ONBOARD_STEP4_CLAIM_MISSION",
     "新手指引 (4/4)：首战告捷！【初试身手】已达成，可先领取路牌奖励",
     "Starter Guide (4/4): First win! Claim your First Steps roadsign reward"),
    (304154, "GAME_ONBOARD_BTN_CLAIM_MISSION", "领任务奖", "Claim Reward"),
    (304155, "GAME_ONBOARD_STEP4_CLAIM_MAT_FMT",
     "新手指引 (4/4)：现有 {0} 份待自选额度，领取【打造材料】可铸造首把武器",
     "Starter Guide (4/4): {0} material units ready -- claim Crafting Materials for your first weapon"),
    (304156, "GAME_ONBOARD_BTN_CLAIM_MAT", "去领材料", "Claim Materials"),
    (304157, "GAME_ONBOARD_STEP4_NEED_MORE_FMT",
     "新手指引 (4/4)：已有打造材料 {0}/{1}，再胜 1 场首领试炼即可造出首把武器",
     "Starter Guide (4/4): Crafting Materials {0}/{1} -- win 1 more Boss Trial to forge your weapon"),
    (304158, "GAME_ONBOARD_BTN_NEXT_TRIAL", "继续试炼", "Next Trial"),
    (304159, "GAME_ONBOARD_STEP4_CRAFT_WEAPON",
     "新手指引 (4/4)：打造材料已备齐！前往打造第一把 1 级基础武器",
     "Starter Guide (4/4): Materials ready! Forge your first Lv.1 weapon now"),
    (304160, "GAME_ONBOARD_BTN_CRAFT_WEAPON", "去造武器", "Forge Weapon"),
    (304161, "GAME_ONBOARD_STEP4_EQUIP_WEAPON_FMT",
     "新手指引 (4/4)：【{0}】已铸成！点击立即穿戴上身",
     "Starter Guide (4/4): [{0}] forged! Tap to equip it right away"),
    (304162, "GAME_ONBOARD_BTN_EQUIP_NOW", "立即穿戴", "Equip Now"),
    (304163, "GAME_ONBOARD_GRADUATED_TOAST",
     "新手指引完成！已穿戴首件装备，后续可按任务路牌自由探索四阵与三境",
     "Starter Guide complete! First gear equipped -- explore Boss Arrays and Wild Realms freely."),
    (304164, "GAME_ONBOARD_BTN_FILL_ALL_CRAFT", "全选打造材料", "All Crafting Mat."),
    (304165, "GAME_ONBOARD_BTN_ROADSIGN_GO", "前往", "Go"),
    (304166, "GAME_ONBOARD_PREP_RECOMMEND_TAG", "新手首战推荐 · 单人即开", "Starter Pick · Solo Ready"),
]


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument("--dry-run", action="store_true")
    args = parser.parse_args()
    patch_ui_text(
        LOC_DIR / "UiText_Game.xlsx",
        "Game_Onboarding",
        "Game/Onboarding/StarterOnboardingModels.cs",
        UI_TEXTS,
        args.dry_run,
    )


if __name__ == "__main__":
    main()
