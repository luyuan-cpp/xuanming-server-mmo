#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""拉新与防流失三大产品小闭环（以弱胜强 A+C / 小游戏分享直达 / 冷启动防鬼服）中英文多语言表补丁。

参见 docs/design/growth-underdog-deeplink-and-coldstart-v1.md。
向 data/localization/UiText_Game.xlsx 幂等追加中英双语词条（304066..304110），
保存前走 tournament_level_tip_xlsx_patch.patch_ui_text 校验并发指纹与唯一性。

用法（仓库根目录）：
  python tools/scripts/growth_loops_v1_text_xlsx_patch.py [--dry-run]
之后执行导表，生成客户端 UiTextIds.cs 与 locale_zh_cn.pb / locale_en.pb。
"""

from __future__ import annotations

import argparse

from tournament_level_tip_xlsx_patch import LOC_DIR, patch_ui_text

UI_TEXTS: list[tuple[int, str, str, str]] = [
    (304066, "GAME_UNDERDOG_BADGE_TITLE", "以弱胜强", "Underdog Reversal"),
    (304067, "GAME_UNDERDOG_STAMP_FMT", "以弱胜强 · 跨 {0}% 修为反杀", "Underdog Win · Overcame {0}% Power Gap"),
    (304068, "GAME_UNDERDOG_DIAG_CLEAVE_HEAD", "破招诊断：首领慢速重劈未防御化解，导致己方直接折损",
     "Counterplay Diagnosis: Unparried Boss Slow Cleave knocked out an ally"),
    (304069, "GAME_UNDERDOG_DIAG_CLEAVE_TIP", "解法：首领预告【慢速重劈】回合让点名目标切【防御】或挂盾，减伤同时反震出首领 +35% 化劲破绽！",
     "Tip: Switch the targeted unit to Defend or Shield on Slow Cleave telegraph turns to trigger +35% Parry Expose!"),
    (304070, "GAME_UNDERDOG_DIAG_HEAL_HEAD", "破招诊断：回春护卫累计为首领恢复超过 15% 气血且未触发断疗反噬",
     "Counterplay Diagnosis: Rejuvenation Guard healed Boss over 15% HP without backlash"),
    (304071, "GAME_UNDERDOG_DIAG_HEAL_TIP", "解法：携带【断脉咒】压制回春或控断、集火回春护卫，可触发【断疗反噬】反伤首领！",
     "Tip: Bring Pulse Sever to suppress healing or CC/focus the Rejuvenation Guard to trigger Heal Backlash!"),
    (304072, "GAME_UNDERDOG_DIAG_BARRIER_HEAD", "破招诊断：灵障首领护盾未在限期内击碎，触发了满额灵障强法爆发",
     "Counterplay Diagnosis: Barrier Boss shield remained unbroken and unleashed full-power blast"),
    (304073, "GAME_UNDERDOG_DIAG_BARRIER_TIP", "解法：佩戴法宝【破阵刃 / 照影镜】、切【破阵锐印】或带碎甲灵宠击碎护盾，可打断重击并令首领陷入 +35% 崩势易伤！",
     "Tip: Equip Breaker Blade / Mirror, Breaker Seal, or Armor-Break Pet to shatter the shield and inflict +35% Collapse vulnerability!"),
    (304074, "GAME_UNDERDOG_DIAG_CONTROL_HEAD", "破招诊断：己方累计被封控跳过 {0} 次行动且全场未触发净化解控",
     "Counterplay Diagnosis: Allies lost {0} actions to control effects with zero cleanses"),
    (304075, "GAME_UNDERDOG_DIAG_CONTROL_TIP", "解法：切换【云垂阵】、佩戴法宝【清心符】，或让尾速灵宠携带【清心荡秽】卡在敌方封控后解开主力！",
     "Tip: Switch to Cloud Canopy Formation, Clearheart Talisman, or a slow Cleanse Pet acting right after enemy CC!"),
    (304076, "GAME_UNDERDOG_VIEW_SOLUTIONS_BTN", "看最低修为破关录", "Lowest-Power Clears"),
    (304077, "GAME_UNDERDOG_WATCH_REPLAY_BTN", "看本局回放", "Watch Replay"),
    (304078, "GAME_UNDERDOG_SHARE_REPORT_BTN", "分享战报回放", "Share Replay"),
    (304079, "GAME_UNDERDOG_RESTRAINT_LABEL", "束修破境", "Power Restraint"),
    (304080, "GAME_UNDERDOG_RESTRAINT_NONE", "常规(100%)", "Normal (100%)"),
    (304081, "GAME_UNDERDOG_RESTRAINT_TIER1", "束修一重(85%)", "Restraint I (85%)"),
    (304082, "GAME_UNDERDOG_RESTRAINT_TIER2", "束修二重(70%)", "Restraint II (70%)"),
    (304083, "GAME_UNDERDOG_RESTRAINT_TIER3", "束修三重(55%)", "Restraint III (55%)"),
    (304084, "GAME_UNDERDOG_SOLUTIONS_HEADER", "全服最低修为破关录（Top 5）", "Lowest-Power Clear Records (Top 5)"),
    (304085, "GAME_UNDERDOG_SOLUTIONS_EMPTY", "本关暂无单人破关录像，单人通关即可留名解法录",
     "No solo clear replays recorded yet. Clear solo to claim the first spot!"),
    (304086, "GAME_UNDERDOG_SOLUTIONS_LOADING", "正在加载最低修为解法录...", "Loading lowest-power clear records..."),
    (304087, "GAME_UNDERDOG_SOLUTION_ROW_FMT", "#{0} {1} · 修为 {2} · {3} 回合", "#{0} {1} · Power {2} · {3} Rounds"),
    (304088, "GAME_UNDERDOG_SOLUTION_LOWER_FMT", "（比你当前修为低 {0}%）", "({0}% lower than yours)"),
    (304089, "GAME_UNDERDOG_APPLY_BUILD_BTN", "套用配招", "Apply Build"),
    (304090, "GAME_UNDERDOG_WATCH_SOLUTION_BTN", "看解法", "Watch"),
    (304091, "GAME_UNDERDOG_APPLY_DONE_FMT", "已套用已拥有配招：{0}", "Applied owned build items: {0}"),
    (304092, "GAME_UNDERDOG_APPLY_NONE", "暂未拥有该解法中的阵法、赛季印或同种灵宠，可先看录像学习出手时机",
     "You do not yet own the formation, seal, or pet in this clear. Watch the replay for turn timing!"),
    (304093, "GAME_UNDERDOG_RANKED_TAB_META", "高段热门流派", "Top Meta Builds"),
    (304094, "GAME_UNDERDOG_RANKED_TAB_UNDERDOG", "以弱胜强神局", "Underdog Reversals"),
    (304095, "GAME_UNDERDOG_RANKED_CARD_FMT", "跨 {0}% 修为反杀 · {1}V{1} · {2} 回合",
     "Overcame {0}% Gap · {1}v{1} · {2} Rounds"),
    (304096, "GAME_UNDERDOG_RANKED_EMPTY", "本季暂无跨 12% 以上修为的满装论剑反杀名局",
     "No full-gear ranked reversals (>=12% power gap) recorded this season yet."),
    (304097, "GAME_SHARE_TITLE_TJC_FMT", "《五行奇谈》试炼约战：{0} {1}回合破局，敢来同条件过招吗？",
     "Wuxing Tales Trial Challenge: {0} cleared in {1} rounds!"),
    (304098, "GAME_SHARE_TITLE_BR_FMT", "《五行奇谈》精彩战报：{0}（{1}回合），点开直接看回放",
     "Wuxing Tales Battle Replay: {0} ({1} rounds) -- tap to watch"),
    (304099, "GAME_SHARE_TITLE_BR_UNDERDOG_FMT", "《五行奇谈》以弱胜强：{0} 跨 {1}% 修为反杀（{2}回合），点开看回放",
     "Wuxing Tales Underdog Win: {0} overcame {1}% power gap ({2} rounds)!"),
    (304100, "GAME_SHARE_TITLE_DUEL_FMT", "《五行奇谈》1V1切磋约战：{0} 已摆下擂台，点开即刻应战",
     "Wuxing Tales 1v1 Duel: {0} is waiting in the arena -- tap to accept!"),
    (304101, "GAME_SHARE_COPIED_CLIPBOARD_FMT", "已复制分享口令：{0}（可粘贴至聊天或发给好友）",
     "Copied share code: {0} (paste in chat or send to friends)"),
    (304102, "GAME_SHARE_SENT_HOST", "已拉起好友分享卡片，好友点开即可直达本局",
     "Opened friend share card -- tapping the card jumps straight in."),
    (304103, "GAME_SHARE_OPEN_DUEL_BTN", "生成好友约战卡", "Create Friend Duel Card"),
    (304104, "GAME_SHARE_PASTE_CODE_BTN", "口令直达", "Open Code"),
    (304105, "GAME_SHARE_CODE_INVALID", "未识别到有效的约战帖、战报回放或切磋口令",
     "No valid trial card, battle replay, or duel code found."),
    (304106, "GAME_SHARE_DUEL_SELF_TIP", "这是你本人发起的 1V1 切磋约战卡，已再次复制口令供转发好友",
     "This is your own 1v1 duel card. Code copied again to share with a friend."),
    (304107, "GAME_SHARE_CHAT_REPLAY_BTN", "看战报回放", "Watch Replay"),
    (304108, "GAME_SHARE_CHAT_ACCEPT_DUEL_BTN", "应战 1V1", "Accept 1v1"),
    (304109, "GAME_WILD_BOSS_ARRIVED_FMT", "已抵达【{0}】，点击顶部明雷首领按钮即按已选誓约与束修开战",
     "Arrived at [{0}]. Tap the Wild Boss button above to start with your selected vows and restraint!"),
    (304110, "GAME_SHARE_REPORT_EXPIRED", "该战报分享卡不存在或已过 14 天有效期",
     "This shared battle replay was not found or has expired (14-day limit)."),
]


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument("--dry-run", action="store_true")
    args = parser.parse_args()
    patch_ui_text(
        LOC_DIR / "UiText_Game.xlsx",
        "Game_Share",
        "Game/Share/MiniGameDeepLinkModels.cs",
        UI_TEXTS,
        args.dry_run,
    )


if __name__ == "__main__":
    main()
