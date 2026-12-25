#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""第四轮战斗数值与规则的配表补丁（docs/planning/balance-round4-rules-20261221.md，2026-12-22；第 15 项 12-24 补）。

第四轮按「任意主流流派胜率差 ≤ 8%」把各流派拉进线；本脚本只管其中要动配表的几项，规则与阵法数值在 C++ 与仿真里：
1. Skill 加 pvp_damage_pct 列（对人战伤害百分比，0 = 不调整）：天崩裂岳 10039、九霄归墟 10008、蓄锋破阵 10115、
   蓄雷天刑 10116、焚心炎 10030、破阵惊锋 1101、逐影穿云 1401 与十季免费直伤技按仿真定值（见 PVP_DAMAGE_PCT），打怪不受影响。
2. Skill 加 pet_pvp_value_pct 列（宝宝施放时的对人战效果数值百分比，0 = 不调整）：青莲润生 10010 宝宝版对人战 380
   （宝宝只治疗单体，对人战每目标 3.8 倍；人物施放、打怪不变）。
3. 乱心惑神的混乱 Buff 100230 命中率 0.65 → 0.52：混乱比封灵咒多一个「打自己人」的效果，同样命中率时全面优于封灵咒。
4. 逐风自动加点 AttributeAutoPlan 41：敏体力 3:1:1 → 2:2:1，说明同步改；客户端方案页的同名加点模板一起改
   （按钮文字 UiText_Ui 403699，权重在 SkillBookModels.cs 的 SkillBuildTemplates，客户端单测核对与本表同值）。
5. 论剑预设：控场 102 的封灵咒 10020、玄镜映法 10041 换乱心惑神 10023、焚心炎 10030，加点体灵敏 1:2:2 → 2:1:2；
   守心 103 的生生不息 10026 换驱灵散势 10034；护主 203 改为紫霄雷阵、灵术回响、青莲润生、如意灵环，
   加点体灵敏 2:2:1 → 1:2:2，条目治疗、护盾各 10 点 → 法术伤害 20 点；三行的说明与定位标签同步改；
   护主只在每侧 3 人及以上的对局可选，改它不影响 1V1，3V3 与预设的主场 5V5（物法易势）一起进线；
   改了预设，RankedRule.rule_version 3 → 4（表结构注释：修改预设时递增，组队确认与开局提交点校验它）。
   go/match/internal/ranked/catalog.go 的 DefaultFallback（只给没装配表的单测用）是这几行的手抄本，一起改。
6. 护卫救援（副本 109）：怪物 117 气血 6000 → 8500，Dungeon 109 按入场等级缩放（scale_by_entry_level 0 → 1）。
   这个玩法单人、组队都强制用免费预设开局，人物恒为 30 级、不带装备，定值只能拿预设量：九种人宠组合单人都必胜，
   3～5.5 回合打完，全部赶得上「6 回合速援」印。拿玩家自己的角色量会定高一倍多，六种组合打不过。
   这两格第三轮脚本的 LATER_ROUND_CELLS 已登记，按顺序重跑第三轮不会报错。
7. 阵法说明 UiText_Game 300884～300892：五阵的数值按第四轮改（数值在 C++ kFormations，仿真与说明由
   tools/balance_sim/test_balance_sim.py 核对同值），速度写明只加人物。
8. 切磋邀请里的预设按钮名 UiText 103008「法宗·灵」→「法宗·控」、103012「护主血宠」→「护主灵宠」：
   控场不再以灵力为主，护主也不再堆体质，旧名会误导玩家。
9. 十季免费技（见 SEASON_ATTACKS、SEASON_SHIELDS）：第二轮只把第 1、2 季的倍率 ×1.53、护盾 ×1.65，后八季漏了，
   倍率还不如随时能放的群攻；按同一比例补齐。直伤技对人战一律 80%（SEASON_PVP_DAMAGE_PCT）：本季人人都会，
   对人战太强会盖过各流派的招牌技。
10. 开场绝学与反击类战法：固阵待敌 14002、合纵星阵 16011、连击破绽 14101 单带一招就让 3v3 胜率涨 15%～23%，
   反戈一击 12009、法术反击 12019 涨 8%～15%。第二轮为了抬季节队把合纵星阵的盾加到 20，是错的杠杆：谁都能带。
   全部降到「单带一招涨 10% 以内」（见 OPENING_CELLS）；合纵星阵、连击破绽的说明里写了百分比，一起改。
11. 八招群体行动控制（见 CONTROL_SKILL_DESC）的说明补一句对人战的限制：面板写着「敌方 5」，对人战却只选 1～2 名，
   以前没有任何地方告诉玩家。
12. 2 号副本的怪 6、7（第三轮气血 ×2 的返工）：第三轮只按 25～30 级定倍数，10 级玩家只靠普攻打不过了，
   而设计文档要求 10 级四个职业只靠普攻都能过（verify_turn_balance.py 的 intro_all_classes_complete）。
   改成原值的气血 ×1.5、力量 ×0.7：10 级只靠普攻全过，10～25 级带技能和宝宝单人 2～3 回合。
13. 野外六个副本（202、203、205、212、213、215）按入场等级缩放：野外什么等级都能进，血量写死时照顾 15 级新人就打不过
   （两轮共 ×7 之后 1～2 级必败），照顾新人高等级就一刀秒、没法抓宠。打开 Dungeon.scale_by_entry_level，Monster 表的值
   就是 15 级基准：一档 201～209 本来就按 15 级定的，不动；灵潮档 211～219 以前按 40 级定，气血 ×0.6 折回 15 级基准。
14. 常驻战法（见 PASSIVE_CELLS）：灵法专修 12101、兵锋专修 12102 增伤 22% → 15%，说明里的百分比同步改；悬壶济世 12005 治疗 15% → 40%。
   五个输出流派的领队都带专修，守心队的领队是治疗，能带的只有悬壶济世；两边的被动给队伍添的胜率要相当，治疗流派才站得住。
15. Class 删掉没开放的 5～9 号职业：登录服建角只核对职业在不在表里，改过的客户端能选中它们，而它们的初始技能是调试占位技能 1 号
   （固定伤害 100 × 等级，门派技能都是 10），等于绕过前面所有平衡。以后做新职业，技能配齐了再加行。
改了玩家看得到的说明（AttributeAutoPlan.desc、RankedPreset.desc 与 role_tag、Skill.description），
同步 data/localization/TableText.xlsx 的中英文。

每处先核对旧值：已是新值就跳过（幂等）；既不是旧值也不是新值就报错退出、一处都不写（有人改过，先查清楚）。
读改存复用第三轮脚本的工具：保存走 xlsx_atomic_save.save_unless_changed，读表之后文件被改过就中止，重跑即可；存后读回核对。
各表里别的窗口未提交的改动原样保留：本脚本从磁盘读当前文件，只改下面列出的格子与列。
要求先打过第二、三轮补丁与玩家说明补丁（skill_player_description_xlsx_patch.py）：这里的旧值是它们之后的值。

用法（仓库根目录）：python tools/scripts/battle_balance_round4_xlsx_patch.py [--dry-run]
之后照常导表（dev.bat gen），再按 docs/PROGRESS.md 本轮条目跑单测与仿真复跑。
"""

from __future__ import annotations

import argparse
import sys
from pathlib import Path

try:
    import openpyxl
except ImportError as exc:  # pragma: no cover
    sys.exit(f"openpyxl is required: {exc}")
import battle_balance_round3_xlsx_patch as round3
from xlsx_atomic_save import file_digest, save_unless_changed


def fail(message: str) -> "NoReturn":
    sys.exit(f"[battle_balance_round4] ERROR: {message}")


round3.fail = fail  # 第三轮的读改存工具报错时用本轮前缀

LOCALIZATION_DIR = round3.DATA_DIR / "localization"
TABLE_TEXT = LOCALIZATION_DIR / "TableText.xlsx"
UI_TEXT_GAME = LOCALIZATION_DIR / "UiText_Game.xlsx"
UI_TEXT = LOCALIZATION_DIR / "UiText.xlsx"
UI_TEXT_UI = LOCALIZATION_DIR / "UiText_Ui.xlsx"

# 季节免费直伤技：技能 id -> (攻击倍率旧值, 新值)。第 1、2 季的倍率第二轮提过，这里旧值 = 新值
SEASON_ATTACKS: dict[int, tuple[float, float]] = {
    15001: (1.3, 1.3), 15002: (1.3, 1.3), 15101: (1.3, 1.3), 15102: (1.3, 1.3),
    15201: (0.8, 1.22), 15202: (1.1, 1.68), 15301: (0.85, 1.3), 15302: (0.8, 1.22),
    15401: (0.95, 1.45), 15402: (0.85, 1.3), 15501: (0.95, 1.45), 15502: (0.9, 1.38),
    15601: (1.12, 1.71), 15602: (0.85, 1.3), 15701: (0.92, 1.41), 15702: (0.85, 1.3),
    15801: (0.92, 1.41), 15802: (0.85, 1.3), 15901: (0.92, 1.41), 15902: (0.82, 1.25),
}
# 季节直伤技的对人战伤害百分比，十季同一个数：人人都会的技能在对人战不该比随时能放的群攻强，否则谁的招牌技都白练。
# 1.3 倍率 × 80% ≈ 群攻的 1.0，好处只在附带的破甲、易伤等效果。以后加新赛季先照填 80，再看仿真的「逐季环境」过不过线
SEASON_PVP_DAMAGE_PCT = 80
# 季节护盾 Buff：每级盾量 (旧值, 新值)
SEASON_SHIELDS = {152030: (14, 23), 153040: (13, 21), 155030: (15, 25), 156030: (22, 36),
                  157040: (14, 23), 158030: (14, 23), 159030: (14, 23)}
PVP_DAMAGE_PCT = {10039: 76, 10008: 83, 10115: 117, 10116: 117, 10030: 137, 1101: 92, 1401: 104,
                  **dict.fromkeys(SEASON_ATTACKS, SEASON_PVP_DAMAGE_PCT)}
PET_PVP_VALUE_PCT = {10010: 380}

# 新增的列：(表, 列名, 第 5 行说明)。缺列才加，各行先填 0（不调整），要调整的行由 CELLS 从 0 改起。
NEW_COLUMNS: list[tuple[str, str, str]] = [
    ("Skill", "pvp_damage_pct", "对人战伤害百分比(0=不调整;只在对人战乘到本技能的直接伤害与按属性折算的持续伤害上)"),
    ("Skill", "pet_pvp_value_pct", "宝宝施放时的对人战效果数值百分比(0=不调整;只在对人战乘到宝宝施放时按配置结算的治疗、护盾等数值上)"),
]

# 没开放的职业：五行除 id 外全相同，整行核对后删掉。(初始技能 ×3, 初始属性 ×7)
CLOSED_CLASSES = range(5, 10)
CLOSED_CLASS_VALUES = [1, 1, 1, 500, 800, 20, 120, 5, 10, 240]

# 按入场等级缩放怪物的副本（首领试炼第三轮已开）：护卫救援 109 与野外六个
SCALED_DUNGEONS = (109, 202, 203, 205, 212, 213, 215)
# 野外灵潮档小怪气血：(按 40 级定的旧值, 折回 15 级基准的新值)，×0.6
WILD_TIDE_HEALTH = {211: (5800, 3480), 212: (4100, 2460), 213: (4000, 2400), 214: (6200, 3720), 215: (4300, 2580),
                    216: (3900, 2340), 217: (5600, 3360), 218: (4100, 2460), 219: (4000, 2400)}
# 开场绝学与反击类战法的 Buff：(列名, {Buff id: (旧值, 新值)})
OPENING_CELLS: list[tuple[str, dict[int, tuple[float, float]]]] = [
    ("ratio", {140020: (-0.2, -0.06), 160111: (-0.08, -0.03), 141010: (0.06, 0.02)}),
    ("per_level", {160110: (20, 5)}),
    ("trigger_chance", {120090: (0.2, 0.1), 120190: (0.2, 0.1)}),
]
OPENING_SKILL_DESC: dict[int, tuple[str, str, str]] = {  # 技能 id -> (旧中文, 新中文, 新英文)
    14101: ("开场绝学：开场为敌方至多5名目标附加可驱散弱点（持续4回合）；此后每次直接攻击或追击命中叠1层（同行动每目标至多1层，上限5层），"
            "每层使目标承受伤害提高6%。",
            "开场绝学：开场为敌方至多5名目标附加可驱散弱点（持续4回合）；此后每次直接攻击或追击命中叠1层（同行动每目标至多1层，上限5层），"
            "每层使目标承受伤害提高2%。",
            "Opening Art: Inflicts dispellable Weakness on up to 5 enemies at start (4 turns); each direct or follow-up hit adds 1 stack "
            "(max 1/target per action, up to 5 stacks), increasing damage taken by 2% per stack."),
    16011: ("开场绝学（稀世）：开场时为至多 5 名友方施加护盾，并使其受到的直接伤害降低 8%，持续 3 回合。",
            "开场绝学（稀世）：开场时为至多 5 名友方施加护盾，并使其受到的直接伤害降低 3%，持续 3 回合。",
            "Opening Ultimate (Rare): At battle start, grants up to 5 allies a shield and reduces the direct DMG they take by 3% for 3 turns."),
}
# 常驻战法的 Buff.ratio：Buff id -> (旧值, 新值)。两招专修的说明写了百分比，随 SKILL_DESC 一起改
PASSIVE_CELLS = {121010: (0.22, 0.15), 121020: (0.22, 0.15), 120050: (0.15, 0.40)}
SPECIALIZATION_SKILL_DESC: dict[int, tuple[str, str, str]] = {  # 技能 id -> (旧中文, 新中文, 新英文)
    12101: ("被动专精（与兵锋专修互斥）：放弃普通攻击、物理主动及物理反击能力，换取自身法术伤害提高22%（不影响治疗与辅助）。",
            "被动专精（与兵锋专修互斥）：放弃普通攻击、物理主动及物理反击能力，换取自身法术伤害提高15%（不影响治疗与辅助）。",
            "Passive Mastery (mutually exclusive with Martial Mastery): Forgoes Basic Attacks, physical actives, and physical counters "
            "to gain +15% magic damage (does not affect healing or support)."),
    12102: ("被动专精（与灵法专修互斥）：放弃法术主动及法术反击能力，换取自身物理伤害提高22%（不影响治疗与辅助）。",
            "被动专精（与灵法专修互斥）：放弃法术主动及法术反击能力，换取自身物理伤害提高15%（不影响治疗与辅助）。",
            "Passive Mastery (mutually exclusive with Arcane Mastery): Forgoes magic actives and magic counters "
            "to gain +15% physical damage (does not affect healing or support)."),
}
# 群体行动控制的对人战限制（引擎 PvpActionControlTargetCap 与 kPvpActionControlChanceFactor）
CONTROL_PVP_NOTE_ZH = "对人战命中率降低，最多选 1 名目标，每侧 3 人及以上时最多 2 名。"
CONTROL_PVP_NOTE_EN = " In PvP the hit chance is lower and it affects at most 1 target, or 2 when each side has 3 or more players."
CONTROL_SKILL_DESC: dict[int, tuple[str, str]] = {  # 技能 id -> 补注之前的 (中文, 英文)
    10020: ("尝试封印多名敌人（逐个判定），被封印者无法施放主动技能。",
            "Attempts to seal multiple enemies (rolled per target); sealed enemies cannot use active skills."),
    10021: ("尝试封锁多名敌人的法术攻击（逐个判定），被封锁者无法施放法术攻击技能。",
            "Attempts to seal the magic attacks of multiple enemies (rolled per target); sealed enemies cannot use magic attack skills."),
    10022: ("尝试封锁多名敌人的物理攻击（逐个判定），被封锁者无法普通攻击或施放物理攻击技能。",
            "Attempts to seal the physical attacks of multiple enemies (rolled per target); "
            "sealed enemies cannot use Basic Attacks or physical attack skills."),
    10023: ("尝试使多名敌人混乱（逐个判定），混乱者行动时会改为攻击自己的一名随机队友。",
            "Attempts to Confuse multiple enemies (rolled per target); confused enemies attack a random teammate of their own when acting."),
    10024: ("尝试使多名敌人昏睡（逐个判定），昏睡者无法行动，受到伤害后醒来。",
            "Attempts to put multiple enemies to Sleep (rolled per target); sleeping enemies cannot act and wake up when they take damage."),
    10038: ("尝试冰冻多名敌人（逐个判定），冰冻者无法行动，但也不会受到伤害或其他敌对效果。",
            "Attempts to Freeze multiple enemies (rolled per target); frozen enemies cannot act, "
            "but are also immune to damage and other hostile effects."),
    10103: ("手选主目标，副目标按敌方物攻最高补选（至多2名），尝试封锁物理攻击2回合。",
            "Select primary target, auto-selecting secondary up to 2 enemies with highest P.ATK; attempts to seal physical attacks for 2 turns."),
    10104: ("手选主目标，副目标按敌方法攻最高补选（至多2名），尝试封锁法术攻击2回合。",
            "Select primary target, auto-selecting secondary up to 2 enemies with highest M.ATK; attempts to seal magic attacks for 2 turns."),
}
SKILL_DESC: dict[int, tuple[str, str, str]] = OPENING_SKILL_DESC | SPECIALIZATION_SKILL_DESC | {
    sid: (zh, zh + CONTROL_PVP_NOTE_ZH, en + CONTROL_PVP_NOTE_EN) for sid, (zh, en) in CONTROL_SKILL_DESC.items()}

PLAN_41_DESC = ("逐风：3敏1体1力，抢速并保留生存与输出", "逐风：2敏2体1力，抢速同时多留生存")
PRESET_DESC = {
    102: ("偏速度与法术控场，封灵咒通封物法奶并以玄镜映法反制对手招式",
          "偏生存与速度的法术控场，乱心惑神让敌方自相攻击，驱灵散势驱散敌方增益，焚心炎群攻并持续灼烧"),
    103: ("偏生存、治疗、净化、独立护盾与生生不息复活印，攻防拉扯扎实；组队专属：每侧 3 人及以上的对局可选",
          "偏生存、治疗、净化、独立护盾与驱散敌方增益，攻防拉扯扎实；组队专属：每侧 3 人及以上的对局可选"),
    203: ("苍嶂麟护主治疗宝宝，双防治疗配物理神龙护体与法术如意灵环无偏科；组队专属：每侧 3 人及以上的对局可选",
          "苍嶂麟护主宝宝，紫霄雷阵与灵术回响补法术输出，青莲润生单体治疗配法术如意灵环护主；组队专属：每侧 3 人及以上的对局可选"),
}
PRESET_ROLE_TAG = {102: ("全封映法", "乱心灼烧"), 103: ("奶盾复苏", "奶盾驱散"), 203: ("双罩护主", "攻疗护主")}

# 改格子：(表, 列名, {行 id: (旧值, 新值)})
CELLS: list[tuple[str, str, dict[int, tuple[object, object]]]] = [
    ("Skill", "pvp_damage_pct", {sid: (0, pct) for sid, pct in PVP_DAMAGE_PCT.items()}),
    ("Skill", "pet_pvp_value_pct", {sid: (0, pct) for sid, pct in PET_PVP_VALUE_PCT.items()}),
    ("Skill", "attack_multiplier", {sid: (old, new) for sid, (old, new) in SEASON_ATTACKS.items() if old != new}),
    ("Skill", "description", {sid: (old, new) for sid, (old, new, _en) in SKILL_DESC.items()}),
    ("Buff", "application_chance", {100230: (0.65, 0.52)}),
    ("Buff", "ratio", PASSIVE_CELLS),
    ("Buff", "per_level", SEASON_SHIELDS),
    *(("Buff", column, changes) for column, changes in OPENING_CELLS),
    ("Monster", "health", {117: (6000, 8500), 6: (4000, 3000), 7: (4800, 3600), **WILD_TIDE_HEALTH}),
    ("Monster", "strength", {6: (140, 98), 7: (165, 116)}),
    ("Dungeon", "scale_by_entry_level", {did: (0, 1) for did in SCALED_DUNGEONS}),
    ("RankedRule", "rule_version", {1: (3, 4)}),
    ("AttributeAutoPlan", "desc", {41: PLAN_41_DESC}),
    ("RankedPreset", "weight_con", {102: (1, 2), 203: (2, 1)}),
    ("RankedPreset", "weight_spi", {102: (2, 1)}),
    ("RankedPreset", "weight_agi", {203: (1, 2)}),
    ("RankedPreset", "desc", PRESET_DESC),
    ("RankedPreset", "role_tag", PRESET_ROLE_TAG),
]

# 列说明（第 5 行，给策划看的）：(表, 列名) -> (旧, 新)
COLUMN_NOTES = {
    ("Dungeon", "scale_by_entry_level"): (
        "首领试炼按入场等级缩放(1=按队伍最高等级与难度放大首领与护卫;0=Monster表原值)",
        "怪物按入场等级缩放(1=本副本全部怪物按队伍最高等级与难度放大;0=Monster表原值)"),
    ("Class", "id"): (
        None,
        "登录服建角只认这张表里有的职业(createplayerlogic.go),所以没做完的职业不要加行:加了就能被改过的客户端选中。"),
    ("Class", "skill"): (
        None,
        "初始技能,只能填本职业的技能(Skill.class_id 等于本行 id),verify_turn_balance.py 核对。"),
}

# 多槽位列的单格：(表, 列名, 槽位下标, {行 id: (旧值, 新值)})
SLOT_CELLS: list[tuple[str, str, int, dict[int, tuple[object, object]]]] = [
    ("AttributeAutoPlan", "weight", 0, {41: (3, 2)}),
    ("AttributeAutoPlan", "weight", 1, {41: (1, 2)}),
    ("RankedPreset", "skill_ids", 0, {203: (10014, 10006)}),
    ("RankedPreset", "skill_ids", 1, {102: (10020, 10023), 203: (10010, 13006)}),
    ("RankedPreset", "skill_ids", 2, {203: (11006, 10010)}),
    ("RankedPreset", "skill_ids", 3, {102: (10041, 10030), 103: (10026, 10034)}),
    ("RankedPreset", "pet_entry_ids", 0, {203: (503, 502)}),
    ("RankedPreset", "pet_entry_ids", 1, {203: (504, None)}),
    ("RankedPreset", "pet_entry_points", 0, {203: (10, 20)}),
    ("RankedPreset", "pet_entry_points", 1, {203: (10, None)}),
]

# TableText：(表名, 行 id, 字段) -> (旧中文, 新中文, 新英文)
TABLE_TEXT_ROWS: dict[tuple[str, int, str], tuple[str, str, str]] = {
    **{("Skill", sid, "description"): texts for sid, texts in SKILL_DESC.items()},
    ("AttributeAutoPlan", 41, "desc"): (
        *PLAN_41_DESC, "Zhufeng: 2 AGI / 2 CON / 1 STR to seize first strike while keeping more survivability"),
    ("RankedPreset", 102, "desc"): (
        *PRESET_DESC[102],
        "Magic control built on survival and SPD: Mind-Bewitching Chaos turns enemies against each other, "
        "Spirit Dispel strips enemy buffs, and Heartfire Blaze burns the whole group."),
    ("RankedPreset", 102, "role_tag"): (*PRESET_ROLE_TAG[102], "Confuse / Burn"),
    ("RankedPreset", 103, "desc"): (
        *PRESET_DESC[103],
        "Focused on survival, healing, cleanse, standalone shields, and dispelling enemy buffs for steady sustain. "
        "Team only: available in matches with 3 or more players per side."),
    ("RankedPreset", 103, "role_tag"): (*PRESET_ROLE_TAG[103], "Heal / Shield / Dispel"),
    ("RankedPreset", 203, "desc"): (
        *PRESET_DESC[203],
        "Azure Peak Guardian Pet: Zixiao Thunder Array and Spirit Echo add magic damage, while single-target "
        "Azure Lotus Renewal and the magical Ruyi Spirit Ring protect the owner. "
        "Team only: available in matches with 3 or more players per side."),
    ("RankedPreset", 203, "role_tag"): (*PRESET_ROLE_TAG[203], "Strike / Heal / Guard"),
}

# UiText_Game：id -> (旧中文, 新中文, 新英文)。数值的事实源是 C++ wuxing_expansion_rules.h 的 kFormations。
UI_TEXT_ROWS: dict[int, tuple[str, str, str]] = {
    300884: ("直伤 +5% · 速度 +2%（克地载阵）", "直伤 +5% · 人物速度 +1%（克地载阵）",
             "Direct DMG +5% · Character SPD +1% (Counters Earth)"),
    300886: ("受击减伤 +6% · 开局 4% 护盾（克风扬阵）", "受击减伤 +7% · 开局 4% 护盾（克风扬阵）",
             "DMG Taken -7% · Start Shield 4% (Counters Wind)"),
    300888: ("速度 +6% · 治疗与护盾 +4%（克云垂阵）", "人物速度 +2% · 治疗与护盾 +4%（克云垂阵）",
             "Character SPD +2% · Healing & Shield +4% (Counters Cloud)"),
    300890: ("控制抗性 +8% · 回合初 +3% 法力（克虎翼阵）", "受击减伤 +7% · 控制抗性 +8% · 回合初 +3% 法力（克虎翼阵）",
             "DMG Taken -7% · CC RES +8% · Turn-Start MP +3% (Counters Tiger)"),
    300892: ("暴击率 +4% · 出战灵宠伤害 +8%（克天覆阵）", "暴击率 +4% · 出战灵宠伤害 +12%（克天覆阵）",
             "CRIT +4% · Active Pet DMG +12% (Counters Heaven)"),
}
# UiText：切磋邀请里的预设按钮名，含义跟着 RankedPreset 的加点走
PRESET_BUTTON_ROWS: dict[int, tuple[str, str, str]] = {
    103008: ("法宗·灵", "法宗·控", "Mage · Control"),
    103012: ("护主血宠", "护主灵宠", "Guardian Pet"),
}
# UiText_Ui：方案页的加点模板按钮，前四套就是四个门派的推荐加点，逐风的跟着 AttributeAutoPlan 41 改
TEMPLATE_BUTTON_ROWS: dict[int, tuple[str, str, str]] = {
    403699: ("3敏1体1力", "2敏2体1力", "2 AGI 2 VIT 1 STR"),
}
# (本地化表, 键列, 要改的行)
TEXT_FILES = (
    (TABLE_TEXT, ("table_name", "row_id", "field_name"), TABLE_TEXT_ROWS),
    (UI_TEXT_GAME, ("id",), {(k,): v for k, v in UI_TEXT_ROWS.items()}),
    (UI_TEXT, ("id",), {(k,): v for k, v in PRESET_BUTTON_ROWS.items()}),
    (UI_TEXT_UI, ("id",), {(k,): v for k, v in TEMPLATE_BUTTON_ROWS.items()}),
)


def patch_tables(dry_run: bool) -> int:
    sheets: dict[str, round3.Sheet] = {}

    def sheet(name: str) -> round3.Sheet:
        if name not in sheets:
            sheets[name] = round3.Sheet(name)
        return sheets[name]

    for name, column, desc in NEW_COLUMNS:
        if column not in sheet(name).header:
            sheet(name).add_column(column, desc, {}, 0)
    for name, column, changes in CELLS:
        for rid, (old, new) in changes.items():
            sheet(name).set_cell(rid, column, old, new)
    for name, column, slot, changes in SLOT_CELLS:
        for rid, (old, new) in changes.items():
            sheet(name).set_cell(rid, column, old, new, slot)
    for (name, column), (old, new) in COLUMN_NOTES.items():
        note = sheet(name).ws.cell(row=round3.DESC_ROW, column=sheet(name).header[column])
        if note.value != new:
            if note.value != old:
                fail(f"{name}.xlsx note of {column!r} is {note.value!r}, expected {old!r}; check before rerunning")
            note.value = new
            sheet(name).changes.append(f"note of column {column!r}")
    for rid in CLOSED_CLASSES:
        sheet("Class").delete_row(rid, [rid, *CLOSED_CLASS_VALUES])
    return sum(s.write_back(dry_run) for s in sheets.values())


def text_rows(path: Path, key_columns: tuple[str, ...]):
    """读一张本地化表：返回 (wb, ws, 列号, {键: 行号})；键按 key_columns 取，数字统一成 int。"""
    wb = openpyxl.load_workbook(path)
    if len(wb.sheetnames) != 1:
        fail(f"{path.name} should have exactly one sheet, found {wb.sheetnames}")
    ws = wb.worksheets[0]
    names = [c.value for c in ws[1]]
    try:
        col = {n: names.index(n) + 1 for n in (*key_columns, "zh_cn", "en")}
    except ValueError:
        fail(f"{path.name} header changed: {names}")
    index: dict[tuple, int] = {}
    for r in range(2, ws.max_row + 1):
        key = tuple(ws.cell(r, col[n]).value for n in key_columns)
        if key[0] is None:
            continue
        key = tuple(int(v) if isinstance(v, float) else v for v in key)
        if key in index:
            fail(f"{path.name} has {key} twice (rows {index[key]} and {r})")
        index[key] = r
    return wb, ws, col, index


def patch_text(path: Path, key_columns: tuple[str, ...], rows: dict[tuple, tuple[str, str, str]], dry_run: bool) -> int:
    digest = file_digest(path)
    wb, ws, col, index = text_rows(path, key_columns)
    changes: list[str] = []
    for key, (old_zh, new_zh, new_en) in rows.items():
        row = index.get(key)
        if row is None:
            fail(f"{path.name} has no row for {key}")
        zh, en = ws.cell(row, col["zh_cn"]).value, ws.cell(row, col["en"]).value
        if zh == new_zh and en == new_en:
            continue
        if zh not in (old_zh, new_zh):
            fail(f"{path.name} {key} zh_cn is {zh!r}, expected {old_zh!r} (or already {new_zh!r}); check before rerunning")
        ws.cell(row, col["zh_cn"], new_zh)
        ws.cell(row, col["en"], new_en)
        changes.append(f"update {key}")
    for line in changes:
        print(f"{'[dry-run] ' if dry_run else ''}{path.name} {line}")
    if not changes:
        print(f"{path.name}: already patched, nothing to do")
        return 0
    if not dry_run:
        save_unless_changed(wb, path, digest)
        print(f"{path.name}: saved {len(changes)} change(s)")
    return len(changes)


def verify() -> None:
    """存后从磁盘重读，逐项核对本脚本该有的结果。"""
    for name, column, changes in CELLS:
        s = round3.Sheet(name)
        bad = {rid: s.cell(rid, column).value for rid, (_o, new) in changes.items() if not round3.same(s.cell(rid, column).value, new)}
        if bad:
            fail(f"after saving, {name}.xlsx {column} has {bad}")
    for name, column, slot, changes in SLOT_CELLS:
        s = round3.Sheet(name)
        bad = {rid: s.cell(rid, column, slot).value for rid, (_o, new) in changes.items()
               if not round3.same(s.cell(rid, column, slot).value, new)}
        if bad:
            fail(f"after saving, {name}.xlsx {column}[{slot}] has {bad}")
    for (name, column), (_old, new) in COLUMN_NOTES.items():
        s = round3.Sheet(name)
        if s.ws.cell(row=round3.DESC_ROW, column=s.header[column]).value != new:
            fail(f"after saving, {name}.xlsx note of {column!r} is not updated")
    if left := set(round3.Sheet("Class").rows) & set(CLOSED_CLASSES):
        fail(f"after saving, Class.xlsx still has closed classes {sorted(left)}")
    for path, key_columns, rows in TEXT_FILES:
        _wb, ws, col, index = text_rows(path, key_columns)
        for key, (_old, new_zh, new_en) in rows.items():
            row = index[key]
            if (ws.cell(row, col["zh_cn"]).value, ws.cell(row, col["en"]).value) != (new_zh, new_en):
                fail(f"after saving, {path.name} {key} does not match")
    print("read back OK")


def self_check() -> None:
    """补丁内容自身的一致性。"""
    for _name, _column, changes in CELLS:
        for rid, (old, new) in changes.items():
            assert not round3.same(old, new), rid
    for _name, _column, _slot, changes in SLOT_CELLS:
        for rid, (old, new) in changes.items():
            assert not round3.same(old, new), rid
    assert all(v > 0 for v in (*PVP_DAMAGE_PCT.values(), *PET_PVP_VALUE_PCT.values()))
    assert all(new == round(old * 0.6) for old, new in WILD_TIDE_HEALTH.values())
    # 天崩裂岳、九霄归墟对人战单次仍不低于无冷却的同目标数群攻(1.6 倍 × 百分比 ≥ 1.0),不然对人战没人放
    assert all(1.6 * PVP_DAMAGE_PCT[sid] / 100 >= 1.0 for sid in (10039, 10008))
    for (table, rid, field), (old_zh, new_zh, new_en) in TABLE_TEXT_ROWS.items():
        assert new_zh and new_en and old_zh != new_zh, (table, rid, field)
    assert TABLE_TEXT_ROWS[("RankedPreset", 103, "desc")][1] == PRESET_DESC[103][1]
    for rid, (old_zh, new_zh, new_en) in (UI_TEXT_ROWS | PRESET_BUTTON_ROWS | TEMPLATE_BUTTON_ROWS).items():
        assert new_zh and new_en and old_zh != new_zh, rid


def main() -> None:
    parser = argparse.ArgumentParser(description="Apply round-4 battle balance table patches (idempotent).")
    parser.add_argument("--dry-run", action="store_true", help="print the changes without writing")
    args = parser.parse_args()
    self_check()
    total = patch_tables(args.dry_run)
    total += sum(patch_text(path, key_columns, rows, args.dry_run) for path, key_columns, rows in TEXT_FILES)
    if not args.dry_run:
        verify()
    print(f"done: {total} change(s) {'would be made' if args.dry_run else 'made'}")


if __name__ == "__main__":
    main()
