#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""客户端写死的中文与拼接句子改走 UiText 的补丁（docs/design/localization-ui-text-system.md「写死文案清理」，2026-12-11）。

1. ADDITIONS：代码里写死的中文补成新条目。ID 写表时才取（表与永久账本里该段最大值的下一个），多个窗口同时加文案也不抢号；
   归哪本工作簿、哪个模块，跟着同前缀的现有行走。
2. UPDATES：「前半句 + 数值 + 后半句」的拆句条目改成带占位符的整句，英文才有正确语序；只补英文空格的也在这里。
   整句合并后不再被引用的条目留在表里，不删行、不回收 ID。
3. 全表规则 align_translation：首次抽取文案时英文两端的空白丢了、换行写成了字面反斜杠加 n，界面上单词粘在一起、
   显示出反斜杠。按中文那一侧补回。导表器 localization_gen.py 对同样的情况报错，以后进不来。

按 const_name 幂等，可反复重跑；同名文案与这里不一致、或旧文案被别人改过，报错退出，不覆盖。
写法同 trade_status_text_xlsx_patch.py：从磁盘载入 → 改 → 核对载入后没被别人改过 → 保存 → 读回核对。

用法（仓库根目录）：python tools/scripts/client_hardcoded_text_xlsx_patch.py [--dry-run]
之后照常导表，客户端 UiTextIds 与多语言包随之更新。
"""

from __future__ import annotations

import argparse
import re
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))

import openpyxl  # noqa: E402

from trade_status_text_xlsx_patch import LOC_DIR, header_index, load_ledger  # noqa: E402
from xlsx_atomic_save import file_digest, save_unless_changed  # noqa: E402  写表机制

# 工作簿 -> 新条目可用的 ID 段（首尾都含）。303951..304000、405357..405400 让给同时在加文案的 client_composed_text_xlsx_patch.py；
# 留空号无害：导表器只要求 ID 不重复、不改绑。UiText.xlsx 只加 COMMON_*，所以只用第一个千号段。
ID_RANGES = {
    "UiText.xlsx": (100001, 100999),
    "UiText_Game.xlsx": (304001, 399999),
    "UiText_Ui.xlsx": (405401, 499999),
    "UiText_WorldAndCore.xlsx": (500001, 599999),
}

# (const_name, zh_cn, en, 用到这条文案的客户端源文件，相对 Assets/Scripts)
ADDITIONS: list[tuple[str, str, str, str]] = [
    # 通用标点与句式：各语种标点不同，代码里不直接写「、」「：」「（）」
    ("COMMON_LIST_SEPARATOR", "、", ", ", "列表分隔符（人名/物品拼接）"),
    ("COMMON_CLAUSE_SEPARATOR", "；", "; ", "分句分隔符"),
    ("COMMON_LABEL_VALUE_FMT", "{0}：{1}", "{0}: {1}", "标签：值"),
    ("COMMON_NAME_NOTE_FMT", "{0}（{1}）", "{0} ({1})", "名称后接括注"),
    ("COMMON_NAME_TAG_FMT", "{0}【{1}】", "{0} [{1}]", "名称后接标记"),
    ("COMMON_BRACKETED_NAME_FMT", "【{0}】", "[{0}]", "方头括号括起的名称"),
    ("COMMON_BRACKETED_LEAD_FMT", "【{0}】{1}", "[{0}] {1}", "方头括号括起的名称，后面紧跟正文"),
    ("COMMON_BOOK_TITLE_FMT", "《{0}》", "\"{0}\"", "书名、篇名"),
    ("COMMON_QUOTED_FMT", "「{0}」", "\"{0}\"", "引号括起的名称"),
    ("COMMON_SENTENCE_FMT", "{0}。", "{0}.", "给拼好的句子收尾"),
    # 技能克隆（万法同源）
    ("GAME_BATTLE_0227", "镜像百法", "Mirrored Arts", "Game/Battle/BattleSkillBanModels.cs"),
    ("GAME_BATTLE_0228", "暗弈共池", "Blind Pool", "Game/Battle/BattleSkillBanModels.cs"),
    ("GAME_BATTLE_0229", "万法归一", "One Art", "Game/Battle/BattleSkillBanModels.cs"),
    ("GAME_BATTLE_0230", "全员暗投最多 4 招，按全局票数取前 4 招同源对决",
     "Everyone secretly votes for up to 4 skills; the top 4 overall are shared by both sides", "Game/Battle/BattleSkillBanModels.cs"),
    ("GAME_BATTLE_0231", "两队暗投各取前 2 招，开局合并去重为双方共池",
     "Each team secretly votes; both teams' top 2 skills merge into one shared pool at the start", "Game/Battle/BattleSkillBanModels.cs"),
    ("GAME_BATTLE_0232", "全员单投全局第 1 招，全场同招且冷却≤1、蓝耗减半",
     "Everyone casts one vote; the top skill is the only one in play, with cooldown ≤1 and half MP cost", "Game/Battle/BattleSkillBanModels.cs"),
    ("GAME_BATTLE_0233", "{0} · 甲方提名：{1} ｜ 乙方提名：{2} ｜ 共池生效：{3}",
     "{0} · Team A picks: {1} | Team B picks: {2} | Shared pool: {3}", "Game/Battle/BattleSkillBanModels.cs"),
    ("GAME_BATTLE_0234", "{0}（急律：冷却≤1、蓝耗减半） · 全场同招：{1}", "{0} (Swift Rule: cooldown ≤1, half MP cost) · Everyone uses: {1}", "Game/Battle/BattleSkillBanModels.cs"),
    ("GAME_BATTLE_0235", "{0} · 全场共享技能：{1}", "{0} · Shared skills: {1}", "Game/Battle/BattleSkillBanModels.cs"),
    ("GAME_BATTLE_0236", "请选择技能克隆玩法子模式", "Choose a Skill Clone rule first", "Game/Battle/BattleMatchEntryClient.cs"),
    ("GAME_BATTLE_0237", "已开始匹配万法同源 {0}V{0}…", "Shared Arts {0}V{0} matchmaking started...", "Game/Battle/BattleMatchEntryClient.cs"),
    ("GAME_BATTLE_0238", "万法同源", "Shared Arts", "Game/Battle/BattleReportClient.cs"),
    ("GAME_CORELOOP_0403", "技能克隆·{0}", "Skill Clone · {0}", "Game/CoreLoop/WuxingExpansionModels.cs"),
    ("UI_BATTLE_0530", "双方正在暗投技能克隆池…", "Both sides are secretly voting on the skill pool...", "UI/Ugui/Battle/BattleScreen.cs"),
    ("UI_BATTLE_0531", "{0} · 战前技能投票", "{0} · Pre-battle Skill Vote", "UI/Ugui/Battle/BattleScreen.cs"),
    ("UI_BATTLE_0532", "待选#{0}", "Pick #{0}", "UI/Ugui/Battle/BattleScreen.cs"),
    ("UI_BATTLE_0533", "已锁定 · 本队预览 {0}/{1} 招（等待全员锁定或倒计时结束）", "Locked · Team preview {0}/{1} (waiting for everyone or the timer)", "UI/Ugui/Battle/BattleScreen.cs"),
    ("UI_BATTLE_0534", "已锁定 · 暂定预览 {0}/{1} 招（等待全员锁定或倒计时结束）", "Locked · Tentative {0}/{1} (waiting for everyone or the timer)", "UI/Ugui/Battle/BattleScreen.cs"),
    ("UI_BATTLE_0535", "已投 {0}/{1} 招 · 本队预览 {2}/{3} 招（点击技能投票）", "Voted {0}/{1} · Team preview {2}/{3} (tap a skill to vote)", "UI/Ugui/Battle/BattleScreen.cs"),
    ("UI_BATTLE_0536", "已投 {0}/{1} 招 · 暂定预览 {2}/{3} 招（点击技能投票）", "Voted {0}/{1} · Tentative {2}/{3} (tap a skill to vote)", "UI/Ugui/Battle/BattleScreen.cs"),
    ("UI_BATTLE_0537", "本模式每人最多投票 {0} 个技能，可先取消已选再改投",
     "You can vote for up to {0} skills in this mode. Deselect one to change your vote", "UI/Ugui/Battle/BattleScreen.cs"),
    ("UI_BATTLE_0538", "{0} · 全场同源技能揭晓", "{0} · Shared Skills Revealed", "UI/Ugui/Battle/BattleScreen.cs"),
    ("UI_BATTLE_0539", "急律生效\n冷≤1·蓝减半", "Swift Rule\nCD ≤1 · Half MP", "UI/Ugui/Battle/BattleScreen.cs"),
    ("UI_BATTLE_0540", "双边合池\n共 {0} 招", "Merged Pool\n{0} skills", "UI/Ugui/Battle/BattleScreen.cs"),
    ("UI_BATTLE_0541", "全局同源\n共 {0} 招", "Shared Pool\n{0} skills", "UI/Ugui/Battle/BattleScreen.cs"),
    ("UI_CORELOOP_0377", "技能克隆模式", "Skill Clone Mode", "UI/Ugui/CoreLoop/CustomDuelChallengePanel.cs"),
    ("UI_CORELOOP_0378", "关闭", "Off", "UI/Ugui/CoreLoop/CustomDuelChallengePanel.cs"),
    ("UI_CORELOOP_0379", "镜像百法(共投4招)", "Mirrored Arts (4 shared)", "UI/Ugui/CoreLoop/CustomDuelChallengePanel.cs"),
    ("UI_CORELOOP_0380", "暗弈共池(2+2)", "Blind Pool (2+2)", "UI/Ugui/CoreLoop/CustomDuelChallengePanel.cs"),
    ("UI_CORELOOP_0381", "万法归一(单技极限)", "One Art (1 skill)", "UI/Ugui/CoreLoop/CustomDuelChallengePanel.cs"),
    ("UI_CORELOOP_0382", "纯人物无灵宠 · 双攻镜像对齐 · 零养成门槛 · 战前暗投同源技能",
     "No pets · Mirrored stats · No progression needed · Secret pre-battle skill vote", "UI/Ugui/CoreLoop/CustomDuelChallengePanel.cs"),
    ("UI_CORELOOP_0383", "匹配万法同源({0}V{0})", "Match Shared Arts ({0}V{0})", "UI/Ugui/CoreLoop/SeasonRotationPanel.cs"),
    # 主界面 HUD
    ("UI_CORELOOP_0384", "气血 —", "HP —", "UI/Ugui/CoreLoop/CoreGameplayUiRoot.cs"),
    ("UI_CORELOOP_0385", "气血 {0}/{1}", "HP {0}/{1}", "UI/Ugui/CoreLoop/CoreGameplayUiRoot.cs"),
    ("UI_CORELOOP_0386", "灵力 —", "MP —", "UI/Ugui/CoreLoop/CoreGameplayUiRoot.cs"),
    ("UI_CORELOOP_0387", "灵力 {0}/{1}", "MP {0}/{1}", "UI/Ugui/CoreLoop/CoreGameplayUiRoot.cs"),
    ("UI_CORELOOP_0388", "【仙友】点击展开世界/仙盟传音 [C]", "[Chat] Tap to open World/Guild chat [C]", "UI/Ugui/CoreLoop/CoreGameplayUiRoot.cs"),
    ("UI_CORELOOP_0389", "收起", "Hide", "UI/Ugui/CoreLoop/CoreGameplayUiRoot.cs"),
    ("UI_CORELOOP_0390", "【仙友】暂无传音 · 点击前往世界聊天 [C]", "[Chat] No messages yet · Tap for World chat [C]", "UI/Ugui/CoreLoop/CoreGameplayUiRoot.cs"),
    ("UI_WORLDHUDNAVIGATION_0031", "收", "Hide", "UI/Ugui/WorldHudNavigation.cs"),
    ("UI_WORLDHUDNAVIGATION_0032", "展", "Show", "UI/Ugui/WorldHudNavigation.cs"),
    # 帮会、残局、瑞兽
    ("GAME_GUILD_0340", "已开启{0}！", "{0} started!", "Game/Guild/GuildWarClient.cs"),
    ("GAME_TACTICALPUZZLE_0124", "常规残局", "Standard Puzzle", "Game/TacticalPuzzle/TacticalPuzzleModels.cs"),
    ("GAME_FESTIVALBEAST_0151", "春禧兽", "Spring Fortune Beast", "Game/FestivalBeast/FestivalBeastUiState.cs"),
    # 组队语音
    ("GAME_TEAM_0177", "开启语音", "Join Voice", "Game/Team/Voice/TeamVoiceStrings.cs"),
    ("GAME_TEAM_0178", "退出语音", "Leave Voice", "Game/Team/Voice/TeamVoiceStrings.cs"),
    ("GAME_TEAM_0179", "连接中…", "Joining...", "Game/Team/Voice/TeamVoiceStrings.cs"),
    ("GAME_TEAM_0180", "麦克风开", "Mic On", "Game/Team/Voice/TeamVoiceStrings.cs"),
    ("GAME_TEAM_0181", "已闭麦", "Mic Off", "Game/Team/Voice/TeamVoiceStrings.cs"),
    ("GAME_TEAM_0182", "听筒开", "Audio On", "Game/Team/Voice/TeamVoiceStrings.cs"),
    ("GAME_TEAM_0183", "已静音", "Muted", "Game/Team/Voice/TeamVoiceStrings.cs"),
    ("GAME_TEAM_0184", " [语音]", " [Voice]", "Game/Team/Voice/TeamVoiceStrings.cs"),
    ("GAME_TEAM_0185", "正在准备组队语音…", "Preparing team voice...", "Game/Team/Voice/TeamVoiceStrings.cs"),
    ("GAME_TEAM_0186", "正在申请语音凭证…", "Requesting voice credentials...", "Game/Team/Voice/TeamVoiceStrings.cs"),
    ("GAME_TEAM_0187", "队内语音已连接", "Team voice connected", "Game/Team/Voice/TeamVoiceStrings.cs"),
    ("GAME_TEAM_0188", "队伍变动，已自动退出语音", "Left voice due to team change", "Game/Team/Voice/TeamVoiceStrings.cs"),
    ("GAME_TEAM_0189", "连接断开，语音已退出", "Voice ended after disconnect", "Game/Team/Voice/TeamVoiceStrings.cs"),
    ("GAME_TEAM_0190", "语音已断开", "Voice disconnected", "Game/Team/Voice/TeamVoiceStrings.cs"),
    ("GAME_TEAM_0191", "语音凭证与当前队伍不匹配", "Voice credentials do not match current team", "Game/Team/Voice/TeamVoiceStrings.cs"),
    ("GAME_TEAM_0192", "语音准备失败", "Voice setup failed", "Game/Team/Voice/TeamVoiceStrings.cs"),
    ("GAME_TEAM_0193", "加入语音失败", "Failed to join voice", "Game/Team/Voice/TeamVoiceStrings.cs"),
    ("GAME_TEAM_0194", "获取语音凭证失败", "Failed to fetch voice credentials", "Game/Team/Voice/TeamVoiceStrings.cs"),
    ("GAME_TEAM_0195", "语音中断", "Voice interrupted", "Game/Team/Voice/TeamVoiceStrings.cs"),
    ("GAME_TEAM_0196", "当前区服暂未开放组队语音", "Team voice is not enabled on this server", "Game/Team/Voice/TeamVoiceStrings.cs"),
    ("GAME_TEAM_0197", "当前队伍状态已变更，请重试", "Team state changed, please try again", "Game/Team/Voice/TeamVoiceStrings.cs"),
    ("GAME_TEAM_0198", "操作过于频繁，请稍候再试", "Too many requests, please wait", "Game/Team/Voice/TeamVoiceStrings.cs"),
    ("GAME_TEAM_0199", "语音凭证获取失败({0})", "Voice credential error ({0})", "Game/Team/Voice/TeamVoiceStrings.cs"),
    ("GAME_TEAM_0200", "语音凭证获取失败", "Failed to fetch voice credentials", "Game/Team/Voice/TeamVoiceStrings.cs"),
    # 切线提示、世界地图区域与地名
    ("GAME_WORLDTRAVEL_0067", "正在切换场景，请稍候。", "Changing scenes. Please wait.", "Game/WorldTravel/SceneChannelClient.cs"),
    ("GAME_WORLDTRAVEL_0068", "当前无法切线（战斗中或服务器繁忙）。", "Can't switch channels right now (in battle or the server is busy).", "Game/WorldTravel/SceneChannelClient.cs"),
    ("GAME_WORLDTRAVEL_0069", "中州主城", "Central Plains", "Game/WorldTravel/WorldPortalCatalog.cs"),
    ("GAME_WORLDTRAVEL_0070", "东海仙岛", "East Sea Isles", "Game/WorldTravel/WorldPortalCatalog.cs"),
    ("GAME_WORLDTRAVEL_0071", "江南水乡", "Riverlands", "Game/WorldTravel/WorldPortalCatalog.cs"),
    ("GAME_WORLDTRAVEL_0072", "桃柳林野", "Peach Woods", "Game/WorldTravel/WorldPortalCatalog.cs"),
    ("GAME_WORLDTRAVEL_0073", "西岭道观", "West Peaks", "Game/WorldTravel/WorldPortalCatalog.cs"),
    ("GAME_WORLDTRAVEL_0074", "凌霄云坛", "Cloud Altars", "Game/WorldTravel/WorldPortalCatalog.cs"),
    ("GAME_WORLDTRAVEL_0075", "轩辕地宫", "Xuanyuan Tombs", "Game/WorldTravel/WorldPortalCatalog.cs"),
    ("GAME_WORLDTRAVEL_0076", "归元枢域 · 四门通衢", "Guiyuan Hub · Four-Gate Crossroads", "Game/WorldTravel/WorldPortalCatalog.cs"),
    ("GAME_WORLDTRAVEL_0077", "滨海港湾 · 仙岛渡口", "Coastal Bays · Island Ferries", "Game/WorldTravel/WorldPortalCatalog.cs"),
    ("GAME_WORLDTRAVEL_0078", "灵渡荷泽 · 飞瀑梯田", "Lotus Marshes · Waterfall Terraces", "Game/WorldTravel/WorldPortalCatalog.cs"),
    ("GAME_WORLDTRAVEL_0079", "翠谷花原 · 清溪石桥", "Flower Valleys · Brooks and Stone Bridges", "Game/WorldTravel/WorldPortalCatalog.cs"),
    ("GAME_WORLDTRAVEL_0080", "仙府山岳 · 叠瀑雄关", "Immortal Peaks · Cascades and Passes", "Game/WorldTravel/WorldPortalCatalog.cs"),
    ("GAME_WORLDTRAVEL_0081", "北冥雪峰 · 浮空仙坛", "Northern Snow Peaks · Floating Altars", "Game/WorldTravel/WorldPortalCatalog.cs"),
    ("GAME_WORLDTRAVEL_0082", "幽冥古窟 · 五龙秘潭", "Ancient Caverns · Five Dragons Pool", "Game/WorldTravel/WorldPortalCatalog.cs"),
    ("GAME_WORLDTRAVEL_0083", "叠云关", "Dieyun Pass", "Game/WorldTravel/WorldPortalCatalog.cs"),
    ("GAME_WORLDTRAVEL_0084", "赤陶集", "Red Clay Market", "Game/WorldTravel/WorldPortalCatalog.cs"),
    ("GAME_WORLDTRAVEL_0085", "瀑布镇", "Waterfall Town", "Game/WorldTravel/WorldPortalCatalog.cs"),
    ("GAME_WORLDTRAVEL_0086", "风月谷花坛", "Fengyue Valley Garden", "Game/WorldTravel/WorldPortalCatalog.cs"),
    ("GAME_WORLDTRAVEL_0087", "幽谷溪桥", "Quiet Valley Bridge", "Game/WorldTravel/WorldPortalCatalog.cs"),
    # 跨图寻路与传送
    ("UI_GAMEPLAY_1233", "暂无可用跨图路径。", "No cross-map route available.", "UI/Ugui/Gameplay/CityTravelUiRoot.cs"),
    ("UI_GAMEPLAY_1234", "寻路前往", "Auto-Path", "UI/Ugui/Gameplay/CityTravelWindow.cs"),
    ("UI_GAMEPLAY_1235", "当前位置：{0}", "Current location: {0}", "UI/Ugui/Gameplay/CityTravelWindow.cs"),
    ("UI_GAMEPLAY_1236", "全部 {0} 处", "All {0} Maps", "UI/Ugui/Gameplay/CityTravelWindow.Regions.cs"),
    ("UI_GAMEPLAY_1237", "返回全图", "World Map", "UI/Ugui/Gameplay/CityTravelWindow.Regions.cs"),
    ("UI_GAMEPLAY_1238", "{0}处地图 · 进入", "{0} maps · Enter", "UI/Ugui/Gameplay/CityTravelWindow.Regions.cs"),
    ("UI_GAMEPLAY_1239", "{0}（{1} 张已接入地图）", "{0} ({1} maps available)", "UI/Ugui/Gameplay/CityTravelWindow.Regions.cs"),
    ("UI_GAMEPLAY_1240", "{0} · 点击任意小地图直接进入，或选择「寻路前往」沿出口无缝走到",
     "{0} · Tap a map to enter, or use \"Auto-Path\" to walk there through the exits", "UI/Ugui/Gameplay/CityTravelWindow.Regions.cs"),
    ("UI_GAMEPLAY_1241", "{0} · 当前所在", "{0} · Current Location", "UI/Ugui/Gameplay/CityTravelWindow.Regions.cs"),
    ("UI_GAMEPLAY_1242", "景致切换", "Change Scenery", "UI/Ugui/Gameplay/CityTravelWindow.Regions.cs"),
    ("UI_GAMEPLAY_1243", "进入地图", "Enter Map", "UI/Ugui/Gameplay/CityTravelWindow.Regions.cs"),
    ("UI_GAMEPLAY_1244", "当前场景", "Current Scene", "UI/Ugui/Gameplay/CityTravelWindow.Regions.cs"),
    ("UI_GAMEPLAY_1245", "当前域 · {0}图", "Here · {0} maps", "UI/Ugui/Gameplay/CityTravelWindow.Regions.cs"),
    ("UI_GAMEPLAY_1246", "点击进入", "Tap to enter", "UI/Ugui/Gameplay/CityTravelWindow.Regions.cs"),
    ("UI_GAMEPLAY_1247", "独立场景", "Standalone area", "UI/Ugui/Gameplay/CityTravelWindow.Regions.cs"),
    ("UI_GAMEPLAY_1248", "{0} 等{1}处", "{0}... ({1})", "UI/Ugui/Gameplay/CityTravelWindow.Regions.cs"),
    ("UI_GAMEPLAY_1249", "{0}跳 · 通{1}", "{0} stops · To {1}", "UI/Ugui/Gameplay/CityTravelWindow.Regions.cs"),
    ("UI_GAMEPLAY_1250", "通{0}", "To {0}", "UI/Ugui/Gameplay/CityTravelWindow.Regions.cs"),
    ("UI_GAMEPLAY_1251", "前往{0}", "Go to {0}", "UI/Ugui/Gameplay/CityTravelWindow.cs"),
    ("UI_GAMEPLAY_1252", "选择{0}", "Select {0}", "UI/Ugui/Gameplay/EquipmentWindow.Crafting.cs"),
    # 世界地图城市预览弹窗（2026-12-18 改版后新写死的文字）
    ("UI_GAMEPLAY_1253", "连通邻城 · 点击切换预览", "Connected Cities · Tap to Preview", "UI/Ugui/Gameplay/CityTravelWindow.Regions.cs"),
    ("UI_GAMEPLAY_1254", "距归元城 {0} 跳", "Stops from Guiyuan City: {0}", "UI/Ugui/Gameplay/CityTravelWindow.Regions.cs"),
    ("UI_GAMEPLAY_1255", "中州主城枢纽", "Central Plains Hub", "UI/Ugui/Gameplay/CityTravelWindow.Regions.cs"),
    ("UI_GAMEPLAY_1256", "北", "North", "UI/Ugui/Gameplay/CityTravelWindow.Regions.cs 出口方位"),
    ("UI_GAMEPLAY_1257", "南", "South", "UI/Ugui/Gameplay/CityTravelWindow.Regions.cs 出口方位"),
    ("UI_GAMEPLAY_1258", "东", "East", "UI/Ugui/Gameplay/CityTravelWindow.Regions.cs 出口方位"),
    ("UI_GAMEPLAY_1259", "西", "West", "UI/Ugui/Gameplay/CityTravelWindow.Regions.cs 出口方位"),
    ("WORLD_TIANYONG_0040", "出口无缝流转 · {0}", "Through the exit · {0}", "World/Tianyong/ScenePortalRuntimePresenter.cs"),
    ("WORLD_TIANYONG_0041", "当前场景尚未就绪。", "The current scene isn't ready yet.", "World/Tianyong/ScenePortalRuntimePresenter.cs"),
    ("WORLD_TIANYONG_0042", "主角控制器尚未就绪。", "Your character isn't ready yet.", "World/Tianyong/ScenePortalRuntimePresenter.cs"),
    ("WORLD_TIANYONG_0043", "组队跟随期间无法独立跨图寻路。", "You can't auto-path across maps while following your team.", "World/Tianyong/ScenePortalRuntimePresenter.cs"),
    ("WORLD_TIANYONG_0044", "当前状态暂无法发起跨图寻路。", "You can't start cross-map auto-path right now.", "World/Tianyong/ScenePortalRuntimePresenter.cs"),
    ("WORLD_TIANYONG_0045", "暂无可通行路线前往该地图。", "There's no open route to that map.", "World/Tianyong/ScenePortalRuntimePresenter.cs"),
    ("WORLD_TIANYONG_0046", "自动寻路前往「{0}」· 下一站：{1}（{2}/{3}）", "Auto-pathing to {0} · Next: {1} ({2}/{3})", "World/Tianyong/ScenePortalRuntimePresenter.cs"),
    ("WORLD_TIANYONG_0047", "自动寻路前往「{0}」· 即将抵达", "Auto-pathing to {0} · Almost there", "World/Tianyong/ScenePortalRuntimePresenter.cs"),
    ("WORLD_TIANYONG_0048", "通往{0}", "To {0}", "World/Tianyong/ScenePortalRuntimePresenter.cs"),
    ("WORLD_TIANYONG_0049", "停止寻路", "Stop", "World/Tianyong/SeamlessSceneTransitionOverlay.cs"),
    ("WORLD_TIANYONG_0050", "踏入 · {0}", "Entering · {0}", "World/Tianyong/SeamlessSceneTransitionOverlay.cs"),
    ("WORLD_TIANYONG_0051", "山海通衢 · 无缝流转", "Across Mountains and Seas", "World/Tianyong/SeamlessSceneTransitionOverlay.cs"),
    # 灵宠、聚宝斋、传音、通行证网页
    ("UI_PET_0261", "参\n战", "Active", "UI/Ugui/Pet/PetPanel.Fidelity.cs"),
    ("UI_PET_0262", "休\n息", "Rest", "UI/Ugui/Pet/PetPanel.Fidelity.cs"),
    ("UI_PET_0263", "{0}技能", "{0} Skill", "UI/Ugui/Pet/PetCultivationPanel.Skills.cs"),
    ("UI_JUBAOZHAI_0340", "{0}（{1}）· {2}", "{0} ({1}) · {2}", "UI/Ugui/Jubaozhai/EconomyTradeUiViews.cs"),
    ("UI_SOCIAL_0188", "{0}传音", "{0} Chat", "UI/Ugui/Social/SocialWindow.cs"),
    ("NET_PASSPORTSIGNIN_0002", "官方通行证", "Official Passport", "Net/PassportSignIn.cs"),
    ("NET_PASSPORTSIGNIN_0003", "通行证授权已完成", "Sign-in Complete", "Net/PassportSignIn.cs"),
    ("NET_PASSPORTSIGNIN_0004", "请切回游戏继续，本页面可直接关闭。", "Return to the game to continue. You can close this page.", "Net/PassportSignIn.cs"),
    ("NET_PASSPORTSIGNIN_0005", "该授权页已过期", "Sign-in Page Expired", "Net/PassportSignIn.cs"),
    ("NET_PASSPORTSIGNIN_0006", "请切回游戏，按游戏内提示重新打开授权页。", "Return to the game and follow the prompt there to open the sign-in page again.", "Net/PassportSignIn.cs"),
]

# const_name -> (旧中文, 旧英文, 新中文, 新英文)
UPDATES: dict[str, tuple[str, str, str, str]] = {
    # 切线提示：整句模板
    "GAME_WORLDTRAVEL_0005": ("正在切换到 ", "Switching to", "正在切换到 {0}…", "Switching to {0}..."),
    "GAME_WORLDTRAVEL_0006": ("已切换到 ", "Switched to", "已切换到 {0}。", "Switched to {0}."),
    "GAME_WORLDTRAVEL_0007": ("已满，请选择其他线路。", "is full. Please select another channel.", "{0}已满，请选择其他线路。", "{0} is full. Please select another channel."),
    "GAME_WORLDTRAVEL_0008": ("正在回收，请选择其他线路。", "is closing. Please select another channel.", "{0}正在回收，请选择其他线路。", "{0} is closing. Please select another channel."),
    "GAME_WORLDTRAVEL_0009": ("切线失败（tip=", "Channel switch failed (tip=", "切线失败（tip={0}）。", "Channel switch failed (tip={0})."),
    "GAME_WORLDTRAVEL_0011": ("线", "Ch.", "{0}线", "Ch. {0}"),
    "GAME_WORLDTRAVEL_0040": ("灵潮余约 ", "Tide Ends ~", "灵潮余约 {0} 分", "Tide ends in ~{0} min"),
    "GAME_WORLDTRAVEL_0023": ("切线冷却中，", "Channel switch on cooldown,", "切线冷却中，{0}秒后可再次切线。", "Channel switch on cooldown. You can switch again in {0}s."),
    # 帮会：整句模板，以及「谁不能同往历练」的英文主谓
    "GAME_GUILD_0093": (
        "已同意同道历练，等待其他同道确认（", "Accepted Co-op Trial. Waiting for others (",
        "已同意同道历练，等待其他同道确认（{0}/{1}）。", "Accepted Co-op Trial. Waiting for others ({0}/{1})."),
    "GAME_GUILD_0142": ("同道历练邀请确认中（", "Confirming Co-op Trial invite (", "同道历练邀请确认中（{0}/{1}）。", "Confirming Co-op Trial invite ({0}/{1})."),
    "GAME_GUILD_0119": ("你", "You", "你", "You "),
    "GAME_GUILD_0120": ("有同道", "A guildmate", "有同道", "A guildmate "),
    "GAME_GUILD_0124": ("不是本帮成员。", "Not a member of this guild.", "不是本帮成员。", "cannot join: not a member of this guild."),
    "GAME_GUILD_0125": ("入帮时间不足。", "Insufficient guild membership duration.", "入帮时间不足。", "cannot join: not in the guild long enough."),
    "GAME_GUILD_0126": ("当前不在线。", "Currently offline.", "当前不在线。", "cannot join: currently offline."),
    "GAME_GUILD_0127": ("正在响应其他历练邀请。", "Responding to another Trial invite.", "正在响应其他历练邀请。", "cannot join: responding to another Trial invite."),
    "GAME_GUILD_0128": ("正在战斗中。", "Currently in combat.", "正在战斗中。", "cannot join: currently in combat."),
    "GAME_GUILD_0129": (
        "暂时无法入场（不在场景中或正在排队）。", "Cannot enter now (not in scene or in queue).",
        "暂时无法入场（不在场景中或正在排队）。", "cannot join right now (not in scene or in queue)."),
    "GAME_GUILD_0071": (
        "它可能已经到账，请先核对背包、捐献页与商店页；确认不再追查后，再点一次「恢复原请求」作废本机记录。", "It may have arrived—check Bag, Contribution, and Shop pages first. Tap \"Recover Request\" again to void the local record.",
        "它可能已经到账，请先核对背包、捐献页与商店页；确认不再追查后，再点一次「恢复原请求」作废本机记录。", " It may have arrived—check Bag, Contribution, and Shop pages first. Tap \"Recover Request\" again to void the local record."),
    "GAME_GUILD_0075": ("（原帮会）", "(Former Guild)", "（原帮会）", " (Former Guild)"),
    "UI_GUILD_0249": ("任命 ", "Promote", "任命 {0} 为长老。当前长老 {1}/{2}。", "Promote {0} to Elder. Current Elders: {1}/{2}."),
    "UI_GUILD_0291": ("（累计 ", "(Total", "（累计 ", " (Total "),
    "UI_GUILD_0295": (" 解锁", "Unlocks", "Lv.{0} 解锁", "Lv.{0}+"),
    "UI_GUILD_0298": ("：消耗 ", ": Cost", "{0}：消耗 {1} {2}，获得帮贡 +{3}，帮会资金 +{4}。", "{0}: Cost {1} {2}, gain Contrib. +{3}, Guild Funds +{4}."),
    "UI_GUILD_0310": ("消耗帮贡 ", "Spend Contrib.", "消耗帮贡 {0} 兑换 {1} ×{2}？", "Spend {0} Contrib. for {1} ×{2}?"),
    "UI_GUILD_0316": ("帮会 Lv.", "Guild Lv.", "帮会 Lv.{0} 解锁", "Guild Lv.{0}+"),
    "UI_GUILD_0352": (
        "你今日次数已满，胜利不再得奖。", "Your daily limit is reached; victories grant no more rewards.",
        "你今日次数已满，胜利不再得奖。", " Your daily limit is reached; victories grant no more rewards."),
    "UI_GUILD_0359": ("选择 ", "Select", "选择 {0} 位在线同道，对方同意后开战。已选 {1} 位。", "Select {0} online member(s) to battle once accepted. Selected: {1}."),
    "UI_GUILD_0362": ("（第 ", "(Page", "（第 ", " (Page "),
    "UI_GUILD_0397": (
        "需要帮会资金 ", "Requires Guild Funds:",
        "需要帮会资金 {0}（当前 {1}）。\n升级后帮会升至 Lv.{2}，成员上限提升。", "Requires Guild Funds: {0} (Current: {1}).\nUpgrades Guild to Lv.{2}, increasing max members."),
    "UI_GUILD_0203": (" 级帮会", "Lv. Guild", "{0} 级帮会", "Lv.{0} Guild"),
    "UI_GUILD_0370": (
        "每日 05:00 重置 · 距下次重置 ", "Resets daily at 05:00 · Next reset in",
        "每日 05:00 重置 · 距下次重置 {0} 小时 {1} 分", "Resets daily at 05:00 · Next reset in {0}h {1}m"),
    "UI_GUILD_0373": (" · 需帮会 ", "· Req. Guild Lv.", " · 需帮会 {0} 级", " · Guild Lv.{0}+"),
    "UI_GUILD_0374": (" 级", "+", "{0} 级", "Lv.{0}"),
    "UI_GUILD_0375": ("至 ", "Until", "至 {0} 结束", "Ends {0}"),
    "UI_GUILD_0388": (" 等 ", "(", " 等 {0} 种", " ({0} types)"),
    # 试炼志、神秘商人、江湖名帖
    "GAME_TRIALJOURNAL_0054": ("灵宠·", "Pet ·", "灵宠·", "Pet · "),
    "GAME_TRIALJOURNAL_0055": ("法宝·", "Treasure ·", "法宝·", "Treasure · "),
    "GAME_TRIALJOURNAL_0058": ("赛季印·", "Season Seal ·", "赛季印·", "Season Seal · "),
    "GAME_TRIALJOURNAL_0060": ("人合战", "-Player Co-op", "{0}人合战", "{0}-Player Co-op"),
    "GAME_TRIALJOURNAL_0061": ("（同行：", "(Allies:", "（同行：{0}）", " (Allies: {0})"),
    "GAME_TRIALJOURNAL_0070": ("新点亮战法印：", "New Battle Seals Lit:", "新点亮战法印：{0}", "New Battle Seals Lit: {0}"),
    "GAME_TRIALJOURNAL_0075": ("刷新誓约纪录（", "New Oath Record (", "刷新誓约纪录（{0}）", "New Oath Record ({0})"),
    "GAME_MYSTERYMERCHANT_0018": ("本线", "This Ch.", "本线", "this channel"),
    "GAME_MYSTERYMERCHANT_0019": ("出现在", "appears at", "{0}出现在{1}。", "{0} appears in {1}."),
    "GAME_MYSTERYMERCHANT_0020": ("，即将离开。", ", leaving soon.", "{0}出现在{1}，即将离开。", "{0} appears in {1}, leaving soon."),
    "GAME_MYSTERYMERCHANT_0021": ("，停留 ", ", staying", "{0}出现在{1}，停留 {2} 分钟。", "{0} appears in {1}, staying {2} min."),
    "GAME_CITYNPC_0015": ("【五行奇谈 · 江湖名帖】", "[Five Elements Chronicles · Calling Card]", "【五行奇谈 · 江湖名帖】", "[Five Elements Chronicles · Calling Card] "),
    "GAME_CITYNPC_0024": ("｜同行之约：「", "| Pact Motto: \"", "｜同行之约：「{0}」", " | Pact Motto: \"{0}\""),
    # 其余 Game 模块
    "GAME_CORELOOP_0387": ("（{0}行 · {1}", "({0} Elem · {1}", "{0}行 · {1}", "{0} Elem · {1}"),
    "GAME_CORELOOP_0391": ("★相生", "★Synergy", "★相生", " ★Synergy"),
    "GAME_BATTLESCRIPTS_0030": ("操作失败(", "Action failed (", "操作失败({0})。", "Action failed ({0})."),
    "GAME_BATTLESCRIPTS_0017": (" · 生效第 ", "· v", " · 生效第 {0} 版", " · v{0} Active"),
    "GAME_RANK_0007": ("第 ", "Rank #", "第 {0} 名", "#{0}"),
    "GAME_RANK_0017": ("排行榜读取失败(", "Failed to load leaderboard (", "排行榜读取失败({0})。", "Failed to load leaderboard ({0})."),
    "GAME_TEAM_0139": ("正在读取", "Loading", "正在读取{0}名单…", "Loading {0} list..."),
    "GAME_TEAM_0144": ("暂未读取到", "Unable to load", "暂未读取到{0}名单，请刷新重试。", "Unable to load {0} list. Please refresh and try again."),
    "GAME_GAMECLIENT_0050": ("请重新登录。", "Please log in again.", "请重新登录。", " Please log in again."),
    "GAME_PET_0038": (
        "灵阶突破结果未知，可重试确认。", "Spirit Tier Breakthrough result unknown. You may retry confirmation.",
        "灵阶突破结果未知，可重试确认。", "Spirit Tier Breakthrough result unknown. You may retry confirmation. "),
    "GAME_PET_0064": (
        "切换方案结果未知，可重试确认。", "Preset switch result unknown. You may retry confirmation.",
        "切换方案结果未知，可重试确认。", "Preset switch result unknown. You may retry confirmation. "),
    "GAME_PET_0074": (
        "购买结果尚未确认，请重试上次购买。", "Purchase result unconfirmed. Please retry the previous purchase.",
        "购买结果尚未确认，请重试上次购买。", "Purchase result unconfirmed. Please retry the previous purchase. "),
    "GAME_SPIRITSHOP_0049": ("(绑定)", "(Bound)", "(绑定)", " (Bound)"),
    "GAME_TRAVELPASS_0041": ("(零战力)", "(0 Power)", "(零战力)", " (0 Power)"),
    # 地图：占位编号换成正式地名（与世界地图拓扑 world_portals.json 同一套叫法）
    "UI_GAMEPLAY_1204": ("地图 01000", "Map 01000", "青溪古镇", "Qingxi Old Town"),
    "UI_GAMEPLAY_1205": ("地图 01007", "Map 01007", "溪桥梯田", "Brook Bridge Terraces"),
    "UI_GAMEPLAY_1206": ("地图 02000", "Map 02000", "清溪古林", "Clear Brook Woods"),
    "UI_GAMEPLAY_1207": ("地图 03000", "Map 03000", "碧溪石渡", "Jade Brook Ford"),
    "UI_GAMEPLAY_1208": ("地图 04000", "Map 04000", "翠野石桥", "Green Meadow Bridge"),
    "UI_GAMEPLAY_1209": ("地图 06000", "Map 06000", "林地双坛", "Twin Altars Grove"),
    "UI_GAMEPLAY_1210": ("地图 07001", "Map 07001", "溪洞草甸", "Brook Cave Meadow"),
    "UI_GAMEPLAY_1211": ("地图 08000", "Map 08000", "云纹太极崖", "Cloud Taiji Cliff"),
    "UI_GAMEPLAY_1213": ("地图 08100", "Map 08100", "幽洞石厅", "Hidden Cave Hall"),
    "UI_GAMEPLAY_1214": ("地图 08200", "Map 08200", "环坑石窟", "Ring Pit Grotto"),
    "UI_GAMEPLAY_1215": ("地图 09000", "Map 09000", "观海长堤", "Seaview Causeway"),
    "UI_GAMEPLAY_1216": ("地图 10100", "Map 10100", "翠崖深谷", "Verdant Cliff Gorge"),
    "UI_GAMEPLAY_1217": ("地图 11000", "Map 11000", "翠林渔村", "Greenwood Fishing Village"),
    "UI_GAMEPLAY_1219": ("地图 15000", "Map 15000", "飞瀑仙潭", "Fairy Falls Pool"),
    "UI_GAMEPLAY_1221": ("地图 19000", "Map 19000", "雪崖琼宫", "Snow Cliff Palace"),
    "UI_GAMEPLAY_1222": ("地图 19002", "Map 19002", "望星古镇", "Stargazer Old Town"),
    "UI_GAMEPLAY_1224": ("地图 23000", "Map 23000", "椰湾古村", "Coconut Bay Village"),
    "UI_GAMEPLAY_1225": ("地图 23007", "Map 23007", "听涛渔寨", "Wavesong Fishing Hamlet"),
    "UI_GAMEPLAY_1226": ("地图 24000", "Map 24000", "稻陌梯田", "Rice Path Terraces"),
    "UI_GAMEPLAY_1228": ("地图 40140", "Map 40140", "归元旧坊", "Guiyuan Old Quarter"),
    "UI_GAMEPLAY_1229": ("地图 41081", "Map 41081", "石像演武台", "Stone Guardian Arena"),
    "UI_GAMEPLAY_1230": ("地图 50001", "Map 50001", "云海莲台", "Cloud Sea Lotus Terrace"),
    "UI_GAMEPLAY_1231": ("地图 60000", "Map 60000", "仙海珠台", "Immortal Sea Pearl Terrace"),
    "UI_GAMEPLAY_1122": (
        "暂时无法前往，请稍后重试。（", "Unable to travel right now. Please try again later. (",
        "暂时无法前往，请稍后重试。（{0}）", "Unable to travel right now. Please try again later. ({0})"),
    # 装备与活动
    "UI_GAMEPLAY_0345": (
        "失败会降 {0} 级（+{1} → +{2}），消耗不退还。", "Failure drops {0} Lv (+{1} → +{2}); costs are not refunded.",
        "{0}，{1}。\n失败会降 {2} 级（+{3} → +{4}），消耗不退还。", "{0}, {1}.\nFailure drops {2} Lv (+{3} → +{4}); costs are not refunded."),
    "UI_GAMEPLAY_0352": ("持有 银两 ", "Owned Silver", "持有 银两 {0}", "Owned Silver {0}"),
    "UI_GAMEPLAY_0366": ("方案", "Preset", "方案{0}", "Preset {0}"),
    "UI_GAMEPLAY_0378": ("槽位", "Slot", "槽位{0}", "Slot {0}"),
    "UI_GAMEPLAY_0406": ("+方案", "+Preset", "+方案{0}", "+Preset {0}"),
    "UI_GAMEPLAY_0549": ("级 · ", "Lv ·", "{0}级 · {1}", "Lv.{0} · {1}"),
    "UI_GAMEPLAY_0557": ("安装", "Socket", "安装{0}", "Socket {0}"),
    "UI_GAMEPLAY_0558": ("已安装", "Socketed", "{0}已安装", "{0} Socketed"),
    "UI_GAMEPLAY_0731": ("穿戴到", "Equip to", "穿戴到{0}", "Equip to {0}"),
    "UI_GAMEPLAY_0948": ("活跃\n", "Activity\\n", "{0}活跃\n{1}", "{0} Activity\n{1}"),
    "UI_GAMEPLAY_0950": ("活跃奖励", "Activity Rewards", "{0}活跃奖励", "{0} Activity Rewards"),
    "UI_GAMEPLAY_0383": ("(锁)", "(Locked)", "(锁)", " (Locked)"),
    "UI_GAMEPLAY_0411": ("（必成）", "(Guaranteed)", "（必成）", " (Guaranteed)"),
    "UI_GAMEPLAY_0538": ("个百分点", "percentage pts", "个百分点", " percentage pts"),
    "UI_GAMEPLAY_0702": (
        "未领取份额保留，可分批自选。", "Unclaimed shares are saved and can be claimed in batches.",
        "未领取份额保留，可分批自选。", " Unclaimed shares are saved and can be claimed in batches."),
    # 属性、术法、灵宠、聚宝斋
    "UI_SKILLS_0401": (" · 已修习 ", "· Learned", " · 已修习 {0} 级", " · Learned Lv.{0}"),
    "UI_ATTRIBUTE_0078": ("最多 ", "Up to", "{0}最多 {1} 个", "{0}, up to {1}"),
    "UI_ATTRIBUTE_0079": (" 个", "total", "{0} {1} 个", "{0} ×{1}"),
    "UI_ATTRIBUTE_0082": ("（基础 ", "(Base", "{0}（基础 {1}）", "{0} (Base {1})"),
    "UI_ATTRIBUTE_0089": (" 重（当前生效）", "Rank (Active)", "{0} 重（当前生效）", "Rank {0} (Active)"),
    "UI_ATTRIBUTE_0092": (" 重", "Rank", "{0} 重", "Rank {0}"),
    "UI_PET_0068": ("灵阶", "Spirit Tier", "{0}灵阶", "{0} Spirit Tier"),
    "UI_PET_0081": ("点", "Pts", "{0}点", "{0} pts"),
    "UI_PET_0187": ("暂未开放。", "Not available yet.", "{0}暂未开放。", "{0} is not available yet."),
    "UI_JUBAOZHAI_0074": ("（好友不代表官方担保）", "(Friends are not officially guaranteed)", "（好友不代表官方担保）", " (Friends are not officially guaranteed)"),
    "UI_JUBAOZHAI_0086": (
        "上架「", "List [",
        "上架「{0}」，{1}，时长 {2} 小时{3}。\n公示规则：{4}。资产将移入官方托管。{5}", "List [{0}], {1}, Duration {2} hr(s){3}.\nPublic Notice: {4}. Asset will enter official escrow.{5}"),
    "UI_JUBAOZHAI_0087": ("起拍价 ", "Start Bid", "起拍价 {0}", "Start Bid {0}"),
    "UI_JUBAOZHAI_0088": ("价格 ", "Price", "价格 {0}", "Price {0}"),
    "UI_JUBAOZHAI_0098": (
        "向服务端角色编号 #", "Trade with Character #",
        "向服务端角色编号 #{0} 发起当面交易：交付「{1}」，收取 {2}。\n好友不代表官方担保；任一方修改条款均会清空双方锁定。{3}", "Trade with Character #{0} — Offer \"{1}\", Receive {2}.\nFriends are not officially guaranteed; any term edit unlocks both sides.{3}"),
    "UI_JUBAOZHAI_0119": (" · 【方案:", "· [Preset:", " · 【方案:{0}】", " · [Preset: {0}]"),
    # 排位、角色、传音、组队与登录
    "UI_RANKED_0049": ("新取得：", "Newly Unlocked:", "新取得：{0}", "Newly Unlocked: {0}"),
    "UI_RANKED_0052": ("（含 6 胜「锋芒」永久称号）。", "(includes permanent title 'Edge' at 6 wins).", "（含 6 胜「锋芒」永久称号）。", " (includes permanent title 'Edge' at 6 wins)."),
    "UI_ROLE_0016": ("人物：", "Portrait:", "人物：{0}（{1}）", "Portrait: {0} ({1})"),
    "UI_ROLE_0017": ("（图片准备中）", "(Loading)", "图片准备中", "Loading"),
    "UI_SOCIAL_0041": ("条新消息", "new messages", "{0}条新消息", "{0} new messages"),
    "UI_SOCIAL_0043": ("条新消息 ↓", "new messages ↓", "{0}条新消息 ↓", "{0} new messages ↓"),
    "UI_SOCIAL_0056": ("传音至", "Send to", "传音至{0}", "Send to {0}"),
    "UI_SOCIAL_0138": ("将此条发言提交审核（", "Submit this message for review (", "将此条发言提交审核（{0}）", "Submit this message for review ({0})"),
    "UI_SOCIAL_0158": ("频道", "Channel", "{0}频道", "{0} Channel"),
    "UI_SOCIAL_0162": ("在", "Chat in", "在{0}频道说点什么…", "Chat in {0} channel..."),
    "UI_SOCIAL_0166": ("人 · ", "members ·", "{0}人 · {1}人在线", "{0} members · {1} online"),
    "UI_TEAM_0021": ("阵·", "Form:", "阵·", "Form: "),
    "UI_TEAM_0034": ("（信息待确认，操作已暂停）", "(Info pending confirmation; actions paused)", "（信息待确认，操作已暂停）", " (Info pending confirmation; actions paused)"),
    "UI_TOURNAMENT_0200": ("【绑定】", "[Bound]", "【绑定】", "[Bound] "),
    "UI_FESTIVALBEAST_0004": ("（演示）", "(Demo)", "（演示）", " (Demo)"),
    "UI_QDAOSERVERSELECTVIEWREALNAME_0003": (
        "（信息仅用于国家网络游戏防沉迷实名认证）", "(Used solely for mandatory anti-addiction real-name verification)",
        "（信息仅用于国家网络游戏防沉迷实名认证）", " (Used solely for mandatory anti-addiction real-name verification)"),
}


def align_translation(zh: str, en: str) -> str:
    """英文两端的空白与换行跟中文一致；中文以冒号、逗号、分号收尾的，英文补一个空格（全角标点自带间距，半角没有）。"""
    if not zh or not en:
        return en
    en = en.replace("\\n", "\n")
    if zh[0].isspace() and not en[0].isspace() and not re.match(r"[.,;:!?)%\-]", en):  # 以附着标点开头的不加
        en = zh[: len(zh) - len(zh.lstrip())] + en
    if zh[-1].isspace() and not en[-1].isspace():
        en += zh[len(zh.rstrip()):]
    if re.search(r"[：，；:,;]\Z", zh) and re.search(r"[:,;]\Z", en):
        en += " "
    if zh.startswith("｜") and en.startswith("|"):
        en = " " + en
    return en


def module_prefix(const_name: str) -> str:
    head, _, last = const_name.rpartition("_")
    return head if last.isdigit() else const_name.split("_", 1)[0]


class Sheet:
    def __init__(self, filename: str) -> None:
        self.path = LOC_DIR / filename
        self.digest = file_digest(self.path)
        self.wb = openpyxl.load_workbook(self.path)
        self.ws = self.wb.worksheets[0]
        self.cols = header_index(self.ws, filename)
        self.rows: dict[str, int] = {}  # const_name -> 行号
        self.modules: dict[str, str] = {}  # const_name 前缀 -> module
        self.ids: set[int] = set()
        self.log: list[str] = []
        for r in range(3, self.ws.max_row + 1):
            name = self.get(r, "const_name")
            if isinstance(name, str) and name.strip():
                self.rows[name.strip()] = r
                self.modules.setdefault(module_prefix(name.strip()), self.get(r, "module"))
                self.ids.add(self.get(r, "id"))

    def get(self, row: int, column: str):
        return self.ws.cell(row, self.cols[column]).value

    def put(self, row: int, column: str, value) -> None:
        self.ws.cell(row, self.cols[column]).value = value

    def texts(self, row: int) -> tuple[str, str]:
        return self.get(row, "zh_cn") or "", self.get(row, "en") or ""


def apply_updates(sheets: list[Sheet]) -> None:
    for name, (old_zh, old_en, new_zh, new_en) in UPDATES.items():
        sheet = next((s for s in sheets if name in s.rows), None)
        if sheet is None:
            sys.exit(f"{name}: row not found in any UiText workbook")
        row = sheet.rows[name]
        current = sheet.texts(row)
        if current == (new_zh, new_en):
            continue
        # 旧英文也可能已经被第 3 条规则补过空格。
        if current not in ((old_zh, old_en), (old_zh, align_translation(old_zh, old_en))):
            sys.exit(f"{sheet.path.name}: {name} has been edited by someone else ({current!r}); refusing to overwrite")
        sheet.put(row, "zh_cn", new_zh)
        sheet.put(row, "en", new_en)
        sheet.log.append(f"update {name}")


def apply_additions(sheets: list[Sheet], ledger: dict[str, str]) -> None:
    ledger_by_name = {name: int(text_id) for text_id, name in ledger.items()}
    for name, zh, en, comment in ADDITIONS:
        owner = next((s for s in sheets if name in s.rows), None)
        if owner is not None:
            if owner.texts(owner.rows[name]) != (zh, en):
                sys.exit(f"{owner.path.name}: {name} already exists as {owner.texts(owner.rows[name])!r}; refusing to overwrite")
            continue
        prefix = module_prefix(name)
        sheet = next((s for s in sheets if prefix in s.modules), None)
        if sheet is None:
            sys.exit(f"{name}: no existing row starts with {prefix}; cannot tell which workbook it belongs to")
        first, last = ID_RANGES[sheet.path.name]
        taken = sheet.ids | {int(i) for i in ledger}
        # 账本里已有这个名字（行被别人的整表保存冲掉过）就沿用原 ID，永久账本不许改号。
        text_id = ledger_by_name.get(name) or max([first - 1, *(i for i in taken if first <= i <= last)]) + 1
        row = sheet.ws.max_row + 1
        for column, value in (("id", text_id), ("const_name", name), ("module", sheet.modules[prefix]),
                              ("zh_cn", zh), ("en", en), ("comment", comment)):
            sheet.put(row, column, value)
        sheet.rows[name] = row
        sheet.ids.add(text_id)
        sheet.log.append(f"add {text_id} {name}")


def apply_alignment(sheets: list[Sheet]) -> None:
    for sheet in sheets:
        for name, row in sheet.rows.items():
            zh, en = sheet.texts(row)
            aligned = align_translation(zh, en)
            if aligned != en:
                sheet.put(row, "en", aligned)
                sheet.log.append(f"align {name}")


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument("--dry-run", action="store_true")
    args = parser.parse_args()

    # 新文案自己也要满足第 3 条规则，否则重跑时会被当成「别人改过」。
    for name, zh, en in [(n, z, e) for n, z, e, _ in ADDITIONS] + [(n, v[2], v[3]) for n, v in UPDATES.items()]:
        if align_translation(zh, en) != en:
            sys.exit(f"{name}: new English text {en!r} does not follow the whitespace of {zh!r}; fix this script")

    sheets = [Sheet(filename) for filename in ID_RANGES]
    apply_updates(sheets)
    apply_additions(sheets, load_ledger())
    apply_alignment(sheets)

    for sheet in sheets:
        summary = ", ".join(f"{verb} {sum(line.startswith(verb) for line in sheet.log)}" for verb in ("add", "update", "align"))
        if not sheet.log:
            print(f"{sheet.path.name}: already up to date")
            continue
        if args.dry_run:
            print(f"{sheet.path.name}: would {summary}")
            continue
        expected = {name: (sheet.get(row, "id"), *sheet.texts(row)) for name, row in sheet.rows.items()}
        save_unless_changed(sheet.wb, sheet.path, sheet.digest)
        saved = Sheet(sheet.path.name)
        if {name: (saved.get(row, "id"), *saved.texts(row)) for name, row in saved.rows.items()} != expected:
            sys.exit(f"{sheet.path.name}: read-back mismatch after saving")
        print(f"{sheet.path.name}: {summary}")


if __name__ == "__main__":
    main()
