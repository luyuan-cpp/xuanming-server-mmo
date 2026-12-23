#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""把写成策划备注的玩家文案改成玩家看得懂的效果描述（2026-12-10 起）。

新旧对照与改写依据见 docs/planning/skill-planning/skill-player-description-rewrite.md，分两批：
- 第一批（2026-12-10）：66 条以「首测参数，待平衡」结尾的技能说明；备注改记在 first-test-parameters.md §6 平衡待办。
- 第二批（2026-12-11）：其余 21 条带设计口吻或与配置不符的技能说明、9 条技能卷宗说明、3 条露出内部技能代码的界面文字。

业务表的说明在两处各有一份，两处同步改（见 docs/design/localization-ui-text-system.md §七）：
1. data/Skill.xlsx、data/SkillScrollCraft.xlsx 的 description 列：业务表自带的中文，作兜底；
2. data/localization/TableText.xlsx 工作表 TableText 里 (表名, 行 id, description) 那一行的 zh_cn、en 两列：
   客户端按语种叠加到业务表上的文案。英文原文带着同样的备注，一并改。
界面文字只有一份，在 data/localization/UiText_Game.xlsx 的 zh_cn、en 两列。

按 id 定位，只写上面这些格子，不动 id、不动别的格子：
- 已是新文案：跳过。全部跳过时不保存文件，所以重跑无变化；
- 还是改写前的旧文案：替换；
- 是别的内容（策划或别的会话改过）：报错退出，哪张表都不写。
保存前核对源文件哈希，期间被别人改过就放弃保存；保存后读回核对。

用法（仓库根目录）：python tools/scripts/skill_player_description_xlsx_patch.py [--dry-run]
之后照常导表（dev.bat export），各端配表产物与客户端多语言包随之更新。
"""

from __future__ import annotations

import argparse
import sys
from pathlib import Path
from typing import NamedTuple

try:
    import openpyxl
except ImportError as exc:  # pragma: no cover
    sys.exit(f"openpyxl is required: {exc}")
from xlsx_atomic_save import file_digest, save_unless_changed

REPO_ROOT = Path(__file__).resolve().parents[2]
TABLE_TEXT_XLSX = REPO_ROOT / "data" / "localization" / "TableText.xlsx"
UI_TEXT_XLSX = REPO_ROOT / "data" / "localization" / "UiText_Game.xlsx"
BUSINESS_DATA_BEGIN_ROW = 6  # 业务表：第 1 行列名，第 2~4 行空，第 5 行中文说明
LOCALIZATION_DATA_BEGIN_ROW = 3  # 多语言表：第 1 行列名，第 2 行中文说明
DESIGN_NOTE_WORDS = ("首测参数", "待平衡", "承接", "原型", "草案", "率土", "稀释", "上位替代", "白嫖", "流派", "构筑", "反制", "克制")


class DescriptionRewrite(NamedTuple):
    row_id: int
    old_zh: str
    new_zh: str
    old_en: str
    new_en: str
    table: str = "Skill"  # 业务表名，同时是工作表名与 data/<表名>.xlsx


class UiTextRewrite(NamedTuple):
    ui_text_id: int
    old_zh: str
    new_zh: str
    old_en: str
    new_en: str


REWRITES: list[DescriptionRewrite] = [
    # A02 横戈裂岳
    DescriptionRewrite(
        10002,
        '常规物理群攻；承接普通物理输出及宝宝猛击原型；首测参数，待平衡。',
        '对多名敌人造成物理伤害。',
        'Standard physical AoE; inherits basic physical DPS and Pet Bash archetype (CBT params, TBD).',
        'Deals physical DMG to multiple enemies.',
    ),
    # A03 戈鸣断势
    DescriptionRewrite(
        10003,
        '物理群攻并降低目标物理攻击，用于压制物理输出和物理宝宝；首测参数，待平衡。',
        '对多名敌人造成物理伤害，并降低其物理攻击。',
        'Physical AoE that reduces target P.ATK to suppress physical DPS and P.ATK Pets (CBT params, TBD).',
        'Deals physical DMG to multiple enemies and reduces their P.ATK.',
    ),
    # A06 紫霄雷阵
    DescriptionRewrite(
        10006,
        '常规法术群攻；承接普通法术输出及宝宝灵弹原型；首测参数，待平衡。',
        '对多名敌人造成法术伤害。',
        'Standard magic AoE; inherits basic magic DPS and Pet Spirit Bolt archetype (CBT params, TBD).',
        'Deals magic DMG to multiple enemies.',
    ),
    # A08 九霄归墟
    DescriptionRewrite(
        10008,
        '高耗蓝、长冷却的法术群体爆发；首测参数，待平衡。',
        '对多名敌人造成高额法术伤害。',
        'High-MP, long-cooldown magic AoE burst (CBT params, TBD).',
        'Deals heavy magic DMG to multiple enemies.',
    ),
    # A10 青莲润生
    DescriptionRewrite(
        10010,
        '普通即时治疗；承接 A09、B04；首测参数，待平衡。',
        '为友方恢复气血。',
        'Basic instant heal; inherits A09 and B04 (CBT params, TBD).',
        'Restores ally HP.',
    ),
    # A12 丹心返照
    DescriptionRewrite(
        10012,
        '即时治疗，对残血目标额外提高治疗效果；首测参数，待平衡。',
        '为多名友方恢复气血，气血较低的目标恢复更多。',
        'Instant heal with bonus healing on low-HP targets (CBT params, TBD).',
        'Restores HP to multiple allies, healing low-HP allies more.',
    ),
    # A14 灵鼎护元
    DescriptionRewrite(
        10014,
        '提高物防、法防；承接 A13、B03；首测参数，待平衡。',
        '提高友方的防御。',
        'Increases P.DEF and M.DEF; inherits A13 and B03 (CBT params, TBD).',
        'Increases ally DEF.',
    ),
    # A15 太虚澄心
    DescriptionRewrite(
        10015,
        '消耗行动恢复自身法力；首测参数，待平衡。',
        '恢复自身部分法力。',
        'Consumes an action to restore self MP (CBT params, TBD).',
        'Restores part of self MP.',
    ),
    # A16 青羽催行
    DescriptionRewrite(
        10016,
        '提高速度；首测参数，待平衡。',
        '提高友方的速度，从下一回合起影响出手顺序。',
        'Increases SPD (CBT params, TBD).',
        'Increases ally SPD, affecting turn order from the next turn.',
    ),
    # A18 碎甲击
    DescriptionRewrite(
        10018,
        '少量物理伤害并降低防御。；首测参数，待平衡。',
        '对多名敌人造成物理伤害，并使其破甲、降低防御。',
        'Deals minor physical DMG and reduces DEF (CBT params, TBD).',
        'Deals physical DMG to multiple enemies and inflicts Armor Break, reducing their DEF.',
    ),
    # A19 蚀骨毒
    DescriptionRewrite(
        10019,
        '逐目标判定中毒，按回合持续伤害；首测参数，待平衡。',
        '尝试使多名敌人中毒（逐个判定），中毒者每回合受到持续伤害。',
        'Checks Poison per target, dealing DoT each turn (CBT params, TBD).',
        'Attempts to Poison multiple enemies (rolled per target); poisoned enemies take damage every turn.',
    ),
    # A20 封灵咒
    DescriptionRewrite(
        10020,
        '逐目标判定，限制所有主动技能；仍可普攻、防御、道具为草案；首测参数，待平衡。',
        '尝试封印多名敌人（逐个判定），被封印者无法施放主动技能。对人战命中率降低，最多选 1 名目标，每侧 3 人及以上时最多 2 名。',
        'Checks per target to restrict all active skills; Basic Attack, Defend, and Items remain usable in draft (CBT params, TBD).',
        'Attempts to seal multiple enemies (rolled per target); sealed enemies cannot use active skills. In PvP the hit chance is lower and it affects at most 1 target, or 2 when each side has 3 or more players.',
    ),
    # A21 闭灵锁魄
    DescriptionRewrite(
        10021,
        '逐目标条目判定，封锁法术攻击；首测参数，待平衡。',
        '尝试封锁多名敌人的法术攻击（逐个判定），被封锁者无法施放法术攻击技能。对人战命中率降低，最多选 1 名目标，每侧 3 人及以上时最多 2 名。',
        'Checks per target entry to seal magic attacks (CBT params, TBD).',
        'Attempts to seal the magic attacks of multiple enemies (rolled per target); sealed enemies cannot use magic attack skills. In PvP the hit chance is lower and it affects at most 1 target, or 2 when each side has 3 or more players.',
    ),
    # A22 禁武缚刃
    DescriptionRewrite(
        10022,
        '逐目标条目判定，封锁物理攻击；首测参数，待平衡。',
        '尝试封锁多名敌人的物理攻击（逐个判定），被封锁者无法普通攻击或施放物理攻击技能。对人战命中率降低，最多选 1 名目标，每侧 3 人及以上时最多 2 名。',
        'Checks per target entry to seal physical attacks (CBT params, TBD).',
        'Attempts to seal the physical attacks of multiple enemies (rolled per target); sealed enemies cannot use Basic Attacks or physical attack skills. In PvP the hit chance is lower and it affects at most 1 target, or 2 when each side has 3 or more players.',
    ),
    # A23 乱心惑神
    DescriptionRewrite(
        10023,
        '中混乱者行动时，仅以物理或法术攻击自己随机一名存活队友，按所用攻击正常耗蓝；首测参数，待平衡。',
        '尝试使多名敌人混乱（逐个判定），混乱者行动时会改为攻击自己的一名随机队友。对人战命中率降低，最多选 1 名目标，每侧 3 人及以上时最多 2 名。',
        'Confused targets attack 1 random living ally with a physical or magic attack when acting, paying normal MP cost (CBT params, TBD).',
        'Attempts to Confuse multiple enemies (rolled per target); confused enemies attack a random teammate of their own when acting. In PvP the hit chance is lower and it affects at most 1 target, or 2 when each side has 3 or more players.',
    ),
    # A24 七魄入梦
    DescriptionRewrite(
        10024,
        '昏睡，无法正常行动；受到伤害会醒；首测参数，待平衡。',
        '尝试使多名敌人昏睡（逐个判定），昏睡者无法行动，受到伤害后醒来。对人战命中率降低，最多选 1 名目标，每侧 3 人及以上时最多 2 名。',
        'Puts target to Sleep, preventing normal actions until damaged (CBT values, pending balance).',
        'Attempts to put multiple enemies to Sleep (rolled per target); sleeping enemies cannot act and wake up when they take damage. In PvP the hit chance is lower and it affects at most 1 target, or 2 when each side has 3 or more players.',
    ),
    # A25 战意昂扬
    DescriptionRewrite(
        10025,
        '按每个目标的物理/法术输出倾向提高对应伤害；首测参数，待平衡。',
        '提高友方造成的伤害：物理攻击较高者提高物理伤害，法术攻击较高者提高法术伤害。',
        "Boosts physical or magic damage dealt based on each target's offensive leaning (CBT values, pending balance).",
        'Increases ally DMG: physical DMG if their P.ATK is higher, magic DMG if their M.ATK is higher.',
    ),
    # A26 生生不息
    DescriptionRewrite(
        10026,
        '五次回合末持续恢复；持印目标倒地可复活；首测参数，待平衡。',
        '为友方施加回生印，每回合末恢复其气血；持印者倒地后会在回合末复活。可对已倒地的友方施放。',
        'Heals at end of turn 5 times; revives the marked target if downed (CBT values, pending balance).',
        'Grants allies a Revival Mark that restores HP at the end of each turn; a marked ally who falls is revived at the end of the turn. Can target downed allies.',
    ),
    # A27 幻影迷踪
    DescriptionRewrite(
        10027,
        '提高直接攻击闪避；首测参数，待平衡。',
        '提高友方闪避直接攻击的几率。',
        'Increases EVA against direct attacks (CBT values, pending balance).',
        "Increases allies' chance to dodge direct attacks.",
    ),
    # A29 蔓毒术
    DescriptionRewrite(
        10029,
        '延长已有毒的剩余结算次数，不凭空新上毒；首测参数，待平衡。',
        '延长多名敌人身上中毒的持续时间，不会让未中毒的敌人中毒。',
        'Extends remaining ticks of existing Poison without applying new stacks (CBT values, pending balance).',
        "Extends the duration of Poison on multiple enemies; does not Poison enemies that aren't already poisoned.",
    ),
    # A30 焚心炎
    DescriptionRewrite(
        10030,
        '少量法术伤害并附加灼烧；首测参数，待平衡。',
        '对多名敌人造成法术伤害，并有几率使其灼烧，每回合受到持续伤害。',
        'Deals minor magic damage and inflicts Burn (CBT values, pending balance).',
        'Deals magic DMG to multiple enemies with a chance to inflict Burn, which deals damage every turn.',
    ),
    # A31 毒火交攻
    DescriptionRewrite(
        10031,
        '法术群攻；同时有毒/灼烧时消费各部分剩余伤害，转为额外爆发；首测参数，待平衡。',
        '对多名敌人造成法术伤害；目标同时中毒和灼烧时，两者会立即提前结算一部分伤害。',
        'AoE magic attack; consumes remaining Poison/Burn damage on targets to deal bonus burst (CBT values, pending balance).',
        'Deals magic DMG to multiple enemies; on targets with both Poison and Burn, both immediately deal part of their remaining damage.',
    ),
    # A33 清心荡秽
    DescriptionRewrite(
        10033,
        '清除可净化有害状态；承接 A11；首测参数，待平衡。',
        '为友方移除减益状态，优先解除控制效果。',
        'Cleanses purifiable debuffs; chains from A11 (CBT values, pending balance).',
        'Removes debuffs from allies, prioritizing control effects.',
    ),
    # A34 驱灵散势
    DescriptionRewrite(
        10034,
        '清除可驱散有益状态；承接 B10；首测参数，待平衡。',
        '驱散敌人身上的增益状态。',
        'Dispels removable buffs; chains from B10 (CBT values, pending balance).',
        'Dispels buffs from enemies.',
    ),
    # A35 断脉咒
    DescriptionRewrite(
        10035,
        '降低受到的治疗，压制持续恢复，本身不禁止复活；首测参数，待平衡。',
        '尝试降低多名敌人受到的治疗效果（含持续恢复），不会阻止复活。',
        'Reduces healing received and suppresses regen, without blocking revival (CBT values, pending balance).',
        'Attempts to reduce healing received by multiple enemies (including healing over time); does not prevent revival.',
    ),
    # A36 同袍共济
    DescriptionRewrite(
        10036,
        '施法者为受保护友方分担部分单体直接伤害；首测参数，待平衡。',
        '为多名友方提供援护：他们受到单体攻击时，由施法者分担一部分伤害。',
        'Caster absorbs part of single-target direct damage for the protected ally (CBT values, pending balance).',
        'Guards multiple allies: when they take single-target attacks, the caster takes part of the damage.',
    ),
    # A38 冰封玄狱
    DescriptionRewrite(
        10038,
        '冰冻期间不能行动、不能受到伤害、不能新增其他障碍；首测参数，待平衡。',
        '尝试冰冻多名敌人（逐个判定），冰冻者无法行动，但也不会受到伤害或其他敌对效果。对人战命中率降低，最多选 1 名目标，每侧 3 人及以上时最多 2 名。',
        'Frozen targets cannot act, take damage, or receive other control effects (CBT values, pending balance).',
        'Attempts to Freeze multiple enemies (rolled per target); frozen enemies cannot act, but are also immune to damage and other hostile effects. In PvP the hit chance is lower and it affects at most 1 target, or 2 when each side has 3 or more players.',
    ),
    # A39 天崩裂岳
    DescriptionRewrite(
        10039,
        '高耗蓝、长冷却的物理群体爆发；承接 A04 普通物理爆发；首测参数，待平衡。',
        '对多名敌人造成高额物理伤害。',
        'High-MP, long-CD AoE physical burst; follows up A04 basic physical burst (CBT values, pending balance).',
        'Deals heavy physical DMG to multiple enemies.',
    ),
    # A40 太清灵盾
    DescriptionRewrite(
        10040,
        '独立主动施放，为各目标创建独立的伤害吸收容量；不恢复气血、不由过量治疗触发；首测参数，待平衡。',
        '为多名友方施加护盾，吸收其受到的直接伤害。',
        'Active cast creating an independent damage-absorbing shield per target; does not heal or trigger from overhealing (CBT values, pending balance).',
        'Grants shields to multiple allies that absorb direct DMG taken.',
    ),
    # A41 玄镜映法
    DescriptionRewrite(
        10041,
        '本回合复制指定敌方单位的可复制主动技能，以施法者自身属性与本技重数零耗蓝释放（伤害与数值按85%折算）；若目标本回合未施放可复制技能，则从其已学可复制主动技能中随机释放一招；首测参数，待平衡。',
        '复制单个敌人本回合施放的可复制主动技能，以自身属性、不耗法力施放，效果有所折减；若其本回合未施放可复制技能，则随机施放其已学的一招可复制主动技能。对首领无效。',
        "Copies a target enemy's copyable active skill this turn and casts it at 0 MP using caster's stats and skill rank (85% power); if none was cast this turn, casts one at random from their learned copyable skills (CBT values, pending balance).",
        'Copies the copyable active skill an enemy used this turn and casts it with self stats at no MP cost, at reduced power; if they used none this turn, casts a random copyable active skill they know. No effect on bosses.',
    ),
    # B05 如意灵环
    DescriptionRewrite(
        11005,
        '给目标施加抵挡直接法术伤害的护罩。；首测参数，待平衡。',
        '为单个友方施加护罩，吸收直接法术伤害。',
        'Grants target a barrier that blocks direct magic damage (CBT values, pending balance).',
        'Grants an ally a barrier that absorbs direct magic DMG.',
    ),
    # B06 神龙护体
    DescriptionRewrite(
        11006,
        '给目标施加抵挡直接物理伤害的护罩。；首测参数，待平衡。',
        '为单个友方施加护罩，吸收直接物理伤害。',
        'Grants target a barrier that blocks direct physical damage (CBT values, pending balance).',
        'Grants an ally a barrier that absorbs direct physical DMG.',
    ),
    # B07 乾坤反震
    DescriptionRewrite(
        11007,
        '使其受物理攻击时对攻击者造成物理反伤。；首测参数，待平衡。',
        '为单个友方施加反震：其受到物理攻击时，对攻击者造成物理反伤。',
        'Reflects physical damage back to attackers when hit by physical attacks (CBT values, pending balance).',
        'Grants an ally Recoil: when hit by physical attacks, they deal physical DMG back to the attacker.',
    ),
    # B08 五色返照
    DescriptionRewrite(
        11008,
        '使其受法术攻击时对攻击者造成法术反伤。；首测参数，待平衡。',
        '为单个友方施加返照：其受到法术攻击时，对攻击者造成法术反伤。',
        'Reflects magic damage back to attackers when hit by magic attacks (CBT values, pending balance).',
        'Grants an ally Reflection: when hit by magic attacks, they deal magic DMG back to the attacker.',
    ),
    # B09 游说退敌
    DescriptionRewrite(
        11009,
        '按劝退命中与目标抗劝退条目直接判定，成功则使目标离阵。；首测参数，待平衡。',
        '尝试劝退单个敌方宝宝，成功则使其暂时离场；目标的抗劝退越高，越难成功。',
        "Checked against Dismiss Hit and target's Dismiss Resist; forces target out of battle on success (CBT values, pending balance).",
        'Attempts to dismiss an enemy pet, removing it from battle for a while on success; higher Dismiss Resist makes success less likely.',
    ),
    # B11 连战之印
    DescriptionRewrite(
        11011,
        '挂上印记，强化受益者下一次普攻，使其附带一次弱追加攻击。；首测参数，待平衡。',
        '为单个友方施加连战之印，其下一次普通攻击命中后追加一段较弱的物理追击。',
        'Marks target to empower their next Basic Attack with a weak follow-up strike (CBT values, pending balance).',
        'Marks an ally so their next Basic Attack is followed by a weaker physical follow-up strike.',
    ),
    # B12 摄魂汲血
    DescriptionRewrite(
        11012,
        '攻击目标，并根据实际造成的伤害给施法宝宝自身恢复气血。；首测参数，待平衡。',
        '对多名敌人造成法术伤害，并按实际造成的伤害为自身恢复气血。',
        "Attacks target and restores the casting Pet's HP based on actual damage dealt (CBT values, pending balance).",
        'Deals magic DMG to multiple enemies and restores self HP based on the DMG dealt.',
    ),
    # B13 舍命破灵
    DescriptionRewrite(
        11013,
        '将宝宝自身气血降至 1，大量削减目标法力。自身气血已是 1 时无法施放。；首测参数，待平衡。',
        '将自身气血降至 1 点，大幅削减单个敌人的法力，付出的气血越多削减越多。自身气血仅剩 1 点时无法施放。',
        "Drops Pet's HP to 1 to heavily drain target's MP. Unusable at 1 HP (CBT values, pending balance).",
        "Drops self HP to 1 to drain an enemy's MP; the more HP paid, the more MP drained. Cannot be used at 1 HP.",
    ),
    # B14 法力护盾
    DescriptionRewrite(
        11014,
        '给目标施加法力盾。受护目标用自己的法力承受部分伤害。；首测参数，待平衡。',
        '为单个友方施加法力盾，其受到直接伤害时，改由其法力承担一部分。',
        'Grants target a Mana Shield that absorbs part of incoming damage using their MP (CBT values, pending balance).',
        'Grants an ally a Mana Shield; part of the direct DMG they take is absorbed by their MP instead.',
    ),
    # B15 移灵养元
    DescriptionRewrite(
        11015,
        '消耗自身法力，暂时提高自身气血上限，并补回相应气血。到期恢复原气血上限，当前气血按恢复后的上限封顶。；首测参数，待平衡。',
        '消耗法力，暂时提高自身气血上限并补回等量气血；效果结束后气血上限复原。',
        'Consumes own MP to temporarily raise Max HP and restore the added amount; reverts Max HP on expiry, capping current HP at the original max (CBT values, pending balance).',
        'Spends MP to temporarily raise self Max HP and restore the same amount of HP; Max HP returns to normal when the effect ends.',
    ),
    # B16 舍身救主
    DescriptionRewrite(
        11016,
        '宝宝牺牲自身，使自身倒地，为目标大量治疗并清除可净化有害状态。；首测参数，待平衡。',
        '牺牲自身（施放后自身倒地），为单个友方大量恢复气血并移除其减益状态。',
        'Pet sacrifices itself (downed) to heavily heal target and cleanse purifiable debuffs (CBT values, pending balance).',
        'Sacrifices itself (falls after casting) to heavily heal an ally and remove their debuffs.',
    ),
    # P01 砺刃藏锋
    DescriptionRewrite(
        12001,
        '常驻提升物理攻击属性。；首测参数，待平衡。',
        '常驻提高自身物理攻击。',
        'Permanently increases P.ATK (CBT values, pending balance).',
        'Passively increases self P.ATK.',
    ),
    # P02 灵台凝元
    DescriptionRewrite(
        12002,
        '常驻提升法术攻击属性。；首测参数，待平衡。',
        '常驻提高自身法术攻击。',
        'Permanently increases M.ATK (CBT values, pending balance).',
        'Passively increases self M.ATK.',
    ),
    # P03 铁骨铸魂
    DescriptionRewrite(
        12003,
        '常驻提升防御。；首测参数，待平衡。',
        '常驻提高自身防御。',
        'Permanently increases DEF (CBT values, pending balance).',
        'Passively increases self DEF.',
    ),
    # P04 百战归元
    DescriptionRewrite(
        12004,
        '提高自身气血上限。；首测参数，待平衡。',
        '常驻提高自身气血上限。',
        'Increases Max HP (CBT values, pending balance).',
        'Passively increases self Max HP.',
    ),
    # P05 悬壶济世
    DescriptionRewrite(
        12005,
        '提高自己施放的治疗效果。；首测参数，待平衡。',
        '常驻提高自身施放的治疗效果。',
        'Increases healing power of own heals (CBT values, pending balance).',
        'Passively increases outgoing healing.',
    ),
    # P06 流云轻身
    DescriptionRewrite(
        12006,
        '提高自身速度。；首测参数，待平衡。',
        '常驻提高自身速度。',
        'Increases SPD (CBT values, pending balance).',
        'Passively increases self SPD.',
    ),
    # P07 凝神节用
    DescriptionRewrite(
        12007,
        '降低技能法力消耗。；首测参数，待平衡。',
        '常驻降低自身技能的法力消耗。',
        'Reduces skill MP cost (CBT values, pending balance).',
        'Passively reduces skill MP cost.',
    ),
    # P08 借毒养元
    DescriptionRewrite(
        12008,
        '恢复自己的气血。；首测参数，待平衡。',
        '自己施加的中毒造成伤害后，为自身恢复气血。',
        'Restores own HP (CBT values, pending balance).',
        'Restores self HP when Poison you applied deals damage.',
    ),
    # P09 反戈一击
    DescriptionRewrite(
        12009,
        '使用自己的物理属性，零耗蓝释放来袭的同一个技能。；首测参数，待平衡。',
        '受到直接物理攻击后有几率反击：以自身属性、不耗法力，对攻击者施放同一招。',
        'Counters using own physical stats to cast the incoming skill at 0 MP (CBT values, pending balance).',
        'When hit by a direct physical attack, has a chance to counter with the same move against the attacker, using self stats at no MP cost.',
    ),
    # P14 灵障
    DescriptionRewrite(
        12014,
        '降低自己承受的法术伤害。；首测参数，待平衡。',
        '常驻降低自身受到的直接法术伤害。',
        'Reduces magic damage taken (CBT values, pending balance).',
        'Passively reduces direct magic DMG taken.',
    ),
    # P15 忠心护主
    DescriptionRewrite(
        12015,
        '提升自身抗劝退，参与 B09 游说退敌的条目判定。；首测参数，待平衡。',
        '常驻提高自身抗劝退，更难被劝退离场。',
        'Increases Dismiss Resist against B09 Persuasive Dismissal checks (CBT values, pending balance).',
        'Passively increases self Dismiss Resist, making it harder to be dismissed from battle.',
    ),
    # P16 凝心守神
    DescriptionRewrite(
        12016,
        '提升抗混乱、抗昏睡条目。；首测参数，待平衡。',
        '常驻提高自身对混乱和昏睡的抵抗。',
        'Increases Confusion and Sleep Resist (CBT values, pending balance).',
        'Passively increases self resistance to Confusion and Sleep.',
    ),
    # P17 卸力护身
    DescriptionRewrite(
        12017,
        '降低该次攻击中这些后续段的伤害。；首测参数，待平衡。',
        '常驻降低自身受到的连击伤害，以及同一招式中后续段的伤害。',
        'Reduces damage from subsequent hits of the same attack (CBT values, pending balance).',
        'Passively reduces DMG taken from combo hits and from later hits of the same attack.',
    ),
    # P18 灵息回转
    DescriptionRewrite(
        12018,
        '给自身恢复法力。；首测参数，待平衡。',
        '受到直接伤害后，为自身恢复法力。',
        'Restores own MP (CBT values, pending balance).',
        'Restores self MP after taking direct DMG.',
    ),
    # P19 法术反击
    DescriptionRewrite(
        12019,
        '使用自己的法术属性，零耗蓝释放来袭的同一个技能。；首测参数，待平衡。',
        '受到直接法术攻击后有几率反击：以自身属性、不耗法力，对攻击者施放同一招。',
        'Counters using own magic stats to cast the incoming skill at 0 MP (CBT values, pending balance).',
        'When hit by a direct magic attack, has a chance to counter with the same move against the attacker, using self stats at no MP cost.',
    ),
    # T01 乘胜追击
    DescriptionRewrite(
        13001,
        '宝宝物理追击最多作用2个敌方。；首测参数，待平衡。',
        '普通攻击命中后有几率追击，对该敌人及其他敌人追加物理伤害。',
        "Pet's physical follow-up strikes up to 2 enemies (CBT values, pending balance).",
        'Has a chance to follow up after a Basic Attack hits, dealing physical DMG to that enemy and other enemies.',
    ),
    # T05 裂甲追击
    DescriptionRewrite(
        13005,
        '给原命中的1名敌方施加破防，不含额外伤害。；首测参数，待平衡。',
        '普通攻击命中后，使该敌人破甲、降低防御，不追加伤害。',
        'Inflicts DEF Break on 1 originally hit enemy with no bonus damage (CBT values, pending balance).',
        'After a Basic Attack hits, inflicts Armor Break on that enemy, reducing their DEF; deals no extra DMG.',
    ),
    # T06 灵术回响
    DescriptionRewrite(
        13006,
        '追加法术伤害，宝宝攻击上限为最多2个敌方。；首测参数，待平衡。',
        '法术技能命中后有几率追击，对主目标及其他敌人追加法术伤害。',
        'Deals follow-up magic damage; Pet attacks hit up to 2 enemies max (CBT values, pending balance).',
        'Has a chance to follow up after a magic skill hits, dealing magic DMG to the primary target and other enemies.',
    ),
    # O01 后发制人
    DescriptionRewrite(
        14001,
        '第 3 轮起逐轮提高受益者的直接伤害，最多叠 3 层。来源阵亡暂停，复活恢复已有层。；首测参数，待平衡。',
        '开场作用于多名友方：战斗进行数回合后，每回合开始提高其造成的直接伤害，逐层叠加至上限；施法者倒地时暂停，复活后恢复。',
        "From Turn 3 onward, increases beneficiary's direct damage each turn (max 3 stacks). Pauses if source is downed; restores stacks on revival (CBT values, pending balance).",
        'At battle start, empowers multiple allies: after the first few turns, their direct DMG increases at the start of each turn, stacking up to a cap. Pauses while the caster is downed and resumes on revival.',
    ),
    # O02 固阵待敌
    DescriptionRewrite(
        14002,
        '开场前两轮减免直接伤害。来源阵亡时暂停，复活后恢复剩余时长。；首测参数，待平衡。',
        '开场后的前几回合，降低多名友方受到的直接伤害；施法者倒地时暂停，复活后继续。',
        'Reduces direct damage taken during the first 2 turns. Pauses if source is downed; resumes remaining duration on revival (CBT values, pending balance).',
        'Reduces direct DMG taken by multiple allies during the first few turns of battle. Pauses while the caster is downed and resumes on revival.',
    ),
    # O03 守主灵契
    DescriptionRewrite(
        14003,
        '前两轮给选定友方提供有容量的护盾。；首测参数，待平衡。',
        '开场时为主人施加护盾，在开场后的前几回合吸收其受到的直接伤害。',
        'Grants selected ally a capacity-based shield for the first 2 turns (CBT values, pending balance).',
        'At battle start, grants its owner a shield that absorbs direct DMG during the first few turns.',
    ),
    # SS101 破阵裂锋
    DescriptionRewrite(
        15001,
        '【破阵之季免费】物理攻击敌方最多3个目标并附加2回合破甲（防御-15%）；首测参数，待平衡。',
        '【破阵之季免费】对多名敌人造成物理伤害，并使其破甲、降低防御。',
        '[Breaker Season Free] Physically strikes up to 3 enemies and inflicts Armor Break (-15% DEF) for 2 turns (CBT values, pending balance).',
        '[Breaker Season Free] Deals physical DMG to multiple enemies and inflicts Armor Break, reducing their DEF.',
    ),
    # SS102 破阵灵雷
    DescriptionRewrite(
        15002,
        '【破阵之季免费】法术攻击敌方最多3个目标并附加2回合破阵减防（防御-15%）；首测参数，待平衡。',
        '【破阵之季免费】对多名敌人造成法术伤害，并使其破甲、降低防御。',
        '[Breaker Season Free] Magic attacks up to 3 enemies and inflicts -15% DEF for 2 turns (CBT values, pending balance).',
        '[Breaker Season Free] Deals magic DMG to multiple enemies and inflicts Armor Break, reducing their DEF.',
    ),
    # SS103 固阵灵障
    DescriptionRewrite(
        15003,
        '【破阵之季免费】为友方最多3个目标施加2回合护盾，短冷却保人应对重劈与集火；首测参数，待平衡。',
        '【破阵之季免费】为多名友方施加护盾，吸收其受到的直接伤害。',
        '[Breaker Season Free] Shields up to 3 allies for 2 turns; short-CD protection against heavy cleaves and focus fire (CBT values, pending balance).',
        '[Breaker Season Free] Grants shields to multiple allies that absorb direct DMG taken.',
    ),
    # SS104 破阵蓄势
    DescriptionRewrite(
        15004,
        '【破阵之季免费】为友方最多3个目标提升2回合双攻势能（+15%），短节奏爆发辅助；首测参数，待平衡。',
        '【破阵之季免费】提高多名友方造成的伤害：物理攻击较高者提高物理伤害，法术攻击较高者提高法术伤害。',
        '[Breaker Season Free] Boosts P.ATK & M.ATK power by +15% for up to 3 allies for 2 turns; fast-tempo burst support (CBT values, pending balance).',
        '[Breaker Season Free] Increases DMG of multiple allies: physical DMG if their P.ATK is higher, magic DMG if their M.ATK is higher.',
    ),
    # ---- 第二批（2026-12-11）----
    # 截锋令
    DescriptionRewrite(
        10101,
        '手选主目标，其余按敌方物攻最高补选（至多3名），削弱目标下一次物理攻击伤害25%，持续2回合、触发消耗。',
        '手选主目标，其余按敌方物攻最高补选（至多3名），尝试使其下一次物理攻击伤害降低25%，持续2回合，触发后消耗。',
        'Select primary target, auto-selecting remaining up to 3 enemies with highest P.ATK; reduces their next physical attack damage by 25% for 2 turns (consumed on trigger).',
        'Select a primary target; the remaining targets (up to 3 in total) are the enemies with the highest P.ATK. Attempts to reduce their next physical attack damage by 25% for 2 turns (consumed on trigger).',
    ),
    # 遏灵令
    DescriptionRewrite(
        10102,
        '手选主目标，其余按敌方法攻最高补选（至多3名），削弱目标下一次法术攻击伤害25%，持续2回合、触发消耗。',
        '手选主目标，其余按敌方法攻最高补选（至多3名），尝试使其下一次法术攻击伤害降低25%，持续2回合，触发后消耗。',
        'Select primary target, auto-selecting remaining up to 3 enemies with highest M.ATK; reduces their next magic attack damage by 25% for 2 turns (consumed on trigger).',
        'Select a primary target; the remaining targets (up to 3 in total) are the enemies with the highest M.ATK. Attempts to reduce their next magic attack damage by 25% for 2 turns (consumed on trigger).',
    ),
    # 截灵追击
    DescriptionRewrite(
        13101,
        '追击战法：普通攻击命中后45%概率触发（每回合至多1次），按条目判定尝试封锁目标法术攻击1回合。',
        '追击战法：普通攻击命中后45%概率触发（每回合至多1次），尝试封锁目标法术攻击1回合。',
        "Follow-up Tactic: 45% chance to trigger after Basic Attack hits (max 1/turn); checks stat to attempt sealing target's magic attacks for 1 turn.",
        "Follow-up Tactic: 45% chance to trigger after Basic Attack hits (max 1/turn); attempts to seal target's magic attacks for 1 turn.",
    ),
    # 封锋追击
    DescriptionRewrite(
        13102,
        '追击战法：法术主动命中后45%概率触发（每回合至多1次），按条目判定尝试封锁主目标物理攻击1回合。',
        '追击战法：主动法术命中后45%概率触发（每回合至多1次），尝试封锁主目标物理攻击1回合。',
        "Follow-up Tactic: 45% chance to trigger after magic active hits (max 1/turn); checks stat to attempt sealing primary target's physical attacks for 1 turn.",
        "Follow-up Tactic: 45% chance to trigger after magic active hits (max 1/turn); attempts to seal primary target's physical attacks for 1 turn.",
    ),
    # 玄脉灵幕
    DescriptionRewrite(
        15103,
        '【玄脉之季免费】为友方最多2个目标施加2回合高额护盾，稳守双核。',
        '【玄脉之季免费】为友方最多2个目标施加2回合高额护盾。',
        '[Mystic Vein Season Free] Grants a heavy shield to up to 2 allies for 2 turns to protect dual cores.',
        '[Mystic Vein Season Free] Grants a heavy shield to up to 2 allies for 2 turns.',
    ),
    # 冥水覆涛
    DescriptionRewrite(
        15402,
        '【玄水之季免费】法术攻击敌方最多3个目标并降低其2回合攻击力12%。',
        '【玄水之季免费】法术攻击敌方最多3个目标并降低其2回合物理攻击12%。',
        '[Dark Water Season Free] Magic attacks up to 3 enemies and reduces their ATK by 12% for 2 turns.',
        '[Dark Water Season Free] Magic attacks up to 3 enemies and reduces their P.ATK by 12% for 2 turns.',
    ),
    # 金钟镇岳
    DescriptionRewrite(
        15603,
        '【庚金之季免费】为单个友方目标施加2回合超厚护盾，保核抗集火。',
        '【庚金之季免费】为单个友方目标施加2回合超厚护盾。',
        '[Geng Metal Season Free] Grants 1 ally a massive shield for 2 turns to withstand focus fire.',
        '[Geng Metal Season Free] Grants 1 ally a massive shield for 2 turns.',
    ),
    # 锐金砺刃
    DescriptionRewrite(
        15604,
        '【庚金之季免费】为友方最多2个目标提升2回合双攻自适应伤害20%。',
        '【庚金之季免费】为友方最多2个目标提高2回合伤害20%：物理攻击较高者提高物理伤害，法术攻击较高者提高法术伤害。',
        '[Geng Metal Season Free] Boosts adaptive P.ATK/M.ATK damage by 20% for up to 2 allies for 2 turns.',
        '[Geng Metal Season Free] Boosts the DMG of up to 2 allies by 20% for 2 turns: physical DMG if their P.ATK is higher, magic DMG if their M.ATK is higher.',
    ),
    # 引雷蓄能
    DescriptionRewrite(
        15804,
        '【天雷之季免费】为友方最多2个目标提升2回合双攻势能15%并回复12%法力。',
        '【天雷之季免费】为友方最多2个目标回复12%法力，并提高其2回合伤害15%：物理攻击较高者提高物理伤害，法术攻击较高者提高法术伤害。',
        '[Tianlei Season Free] Increases P.ATK & M.ATK by 15% for 2 turns and restores 12% MP for up to 2 allies.',
        '[Tianlei Season Free] Restores 12% MP to up to 2 allies and boosts their DMG by 15% for 2 turns: physical DMG if their P.ATK is higher, magic DMG if their M.ATK is higher.',
    ),
    # 混元回生
    DescriptionRewrite(
        15904,
        '【混元之季免费】治疗友方最多3个目标并提升其2回合双攻势能10%。',
        '【混元之季免费】治疗友方最多3个目标，并提高其2回合伤害10%：物理攻击较高者提高物理伤害，法术攻击较高者提高法术伤害。',
        '[Hunyuan Season Free] Heals up to 3 allies and boosts their P.ATK & M.ATK by 10% for 2 turns.',
        '[Hunyuan Season Free] Heals up to 3 allies and boosts their DMG by 10% for 2 turns: physical DMG if their P.ATK is higher, magic DMG if their M.ATK is higher.',
    ),
    # 断盾剑气
    DescriptionRewrite(
        16001,
        '单体物理斩击并驱散目标 1 项增益状态，克制厚盾与护阵体系。',
        '对单个敌人造成物理伤害，并驱散其 1 项增益状态。',
        'Single-target physical slash that dispels 1 buff, countering heavy shield and ward setups.',
        'Deals physical DMG to 1 enemy and dispels 1 buff from them.',
    ),
    # 破咒焚心
    DescriptionRewrite(
        16002,
        '法术攻击至多 2 名敌方并降低目标 15% 速度（持续 3 回合），扰乱敌方先手节奏。',
        '对至多 2 名敌人造成法术伤害，并使其速度降低 15%，持续 3 回合。',
        'Magic attack hitting up to 2 enemies and reducing SPD by 15% for 3 turns, disrupting enemy turn order.',
        'Deals magic DMG to up to 2 enemies and reduces their SPD by 15% for 3 turns.',
    ),
    # 灵犀共济
    DescriptionRewrite(
        16003,
        '为至多 2 名友方回复适量气血并恢复 15% 法力，支撑拉锯战续航。',
        '为至多 2 名友方回复气血，并恢复其 15% 法力。',
        'Restores moderate HP and 15% MP to up to 2 allies, sustaining long battles.',
        'Restores HP and 15% MP to up to 2 allies.',
    ),
    # 清流洗尘
    DescriptionRewrite(
        16004,
        '为至多 3 名友方驱散 1 项减益状态（人物与灵宠均可研习），反制毒火与控制队。',
        '为至多 3 名友方各驱散 1 项减益状态（灵宠施放时至多 2 名）。人物与灵宠均可研习。',
        'Dispels 1 debuff from up to 3 allies (learnable by both heroes and pets), countering Poison, Burn, and control teams.',
        'Dispels 1 debuff from each of up to 3 allies (up to 2 when cast by a pet). Learnable by both heroes and pets.',
    ),
    # 守御联璧
    DescriptionRewrite(
        16005,
        '为至多 3 名友方施加持续 2 回合的联防护盾，化解敌方多目标爆发。',
        '为至多 3 名友方施加护盾，吸收其受到的直接伤害，持续 2 回合。',
        'Grants a 2-turn linked defense shield to up to 3 allies to absorb multi-target enemy bursts.',
        'Grants up to 3 allies a shield that absorbs direct DMG taken for 2 turns.',
    ),
    # 引火毒爆
    DescriptionRewrite(
        16006,
        '法术打击单体目标，并立即结算其身上 1 项中毒或灼烧的剩余持续伤害，协同毒火流派。',
        '对单个敌人造成法术伤害；若其带有中毒或灼烧，立即各催动 1 跳伤害。',
        'Magic strike on 1 enemy that instantly triggers the remaining damage of 1 Poison or Burn effect on them. Synergizes with DoT builds.',
        'Deals magic DMG to 1 enemy. If they are Poisoned or Burning, immediately triggers 1 tick of each effect.',
    ),
    # 借势反震
    DescriptionRewrite(
        16007,
        '为至多 2 名友方施加 2 回合 20% 物理反震，专门反制高频率物理连击流派。',
        '为至多 2 名友方施加反震，持续 2 回合：其受到直接物理攻击时，将所受伤害的 20% 反弹给攻击者。',
        'Grants 20% physical damage reflection for 2 turns to up to 2 allies, countering multi-hit physical combo builds.',
        'Grants Recoil to up to 2 allies for 2 turns: when hit by a direct physical attack, 20% of the damage taken is dealt back to the attacker.',
    ),
    # 伏兵协击
    DescriptionRewrite(
        16008,
        '追击战法（人物/灵宠共用）：普通攻击命中后每回合至多 1 次使目标防御降低 12%（持续 2 回合），为队友集火铺路。',
        '追击战法（人物/灵宠共用）：普通攻击命中后使目标防御降低 12%，持续 2 回合（每回合至多触发 1 次）。',
        'Pursuit Tactic (Hero/Pet): Up to once per turn after a basic attack hit, reduces target DEF by 12% for 2 turns to set up focus fire.',
        'Follow-up Tactic (Hero/Pet): after a Basic Attack hits, reduces target DEF by 12% for 2 turns (max 1/turn).',
    ),
    # 灵脉回响
    DescriptionRewrite(
        16009,
        '被动战法：每回合首次承受直接伤害时回复 4% 法力，有效反制吸蓝耗竭打法。',
        '被动战法：每回合首次承受直接伤害时回复 4% 法力。',
        'Passive Tactic: Restores 4% MP the first time direct damage is taken each turn, countering mana-drain strategies.',
        'Passive Tactic: Restores 4% MP the first time direct damage is taken each turn.',
    ),
    # 护主灵契
    DescriptionRewrite(
        16010,
        '灵宠专属被动：承受敌方物理直接伤害时有 22% 概率反击（每回合限 1 次），丰富防御反击型灵宠构筑。',
        '灵宠专属被动：受到直接物理攻击后有 22% 概率反击，以自身属性、不耗法力，对攻击者施放同一招，威力为 90%（每回合至多 1 次）。',
        'Pet-Exclusive Passive: 22% chance to counterattack when taking direct physical damage (max 1 per turn), enriching counter-tank pet builds.',
        'Pet-Exclusive Passive: 22% chance after being hit by a direct physical attack to counter with the same move against the attacker at 90% power, using self stats at no MP cost (max 1/turn).',
    ),
    # 合纵星阵
    DescriptionRewrite(
        16011,
        '开场绝学（稀世）：开场为友方至多 5 名目标展开持续 3 回合的星阵护盾并降低 8% 所受伤害，稳固全队前期阵脚。',
        '开场绝学（稀世）：开场时为至多 5 名友方施加护盾，并使其受到的直接伤害降低 3%，持续 3 回合。',
        'Opening Ultimate (Rare): Deploys a 3-turn Star Array Shield on up to 5 allies at battle start and reduces damage taken by 8%.',
        'Opening Ultimate (Rare): At battle start, grants up to 5 allies a shield and reduces the direct DMG they take by 3% for 3 turns.',
    ),
    # 五行本源卷
    DescriptionRewrite(
        1,
        '首发 56 项永久常规自由技能卷宗，池子永久冻结不稀释，支持随机可交易拓印与定向保底。',
        '收录攻击、控制、治疗、辅助各类常规技能。可随机拓印一项，也可多花残页定向拓印指定技能。',
        'Launch pool of 56 permanent standard free skill scrolls. Pool is permanently frozen against dilution, supporting random tradeable rubbings and targeted pity.',
        'Contains standard attack, control, healing and support skills. Transcribe one at random, or spend more Enlightenment Pages to choose the skill.',
        table='SkillScrollCraft',
    ),
    # 首发绝学卷
    DescriptionRewrite(
        2,
        '首发 6 项永久稀世绝学（占比 <= 10%），消耗玩法绝学残卷与绑定天工秘墨 100% 定向合成。',
        '收录首发的各项稀世绝学。消耗绝学残卷与天工秘墨，必定合成所选绝学。',
        'Launch pool of 6 permanent rare ultimates (<= 10% share). Consumes gameplay Ultimate Fragments and Bound Artisan Ink for 100% targeted crafting.',
        'Contains the launch set of rare ultimates. Spend a Secret Art Page and Heavenly Ink to craft the ultimate you choose, guaranteed.',
        table='SkillScrollCraft',
    ),
    # 兵法成长卷
    DescriptionRewrite(
        3,
        '率土式 5 层封顶回合叠加常青被动卷宗（愈战愈勇 / 深谋远虑 / 步步为营），永久保值不淘汰老被动。',
        '收录愈战愈勇、深谋远虑、步步为营三项成长被动：每回合开始提升自身，逐层叠加至战斗结束。可随机拓印，也可定向拓印。',
        'Tactical passive scroll stacking up to 5 turns (Battle-Hardened / Far-Sighted / Steady Advance), retaining permanent value without obsoleting older passives.',
        'Contains three growth passives: Fiercer in Battle, Deep Forethought and Steady Advance. Each strengthens you at the start of every turn, stacking until battle ends. Transcribe at random or choose the skill.',
        table='SkillScrollCraft',
    ),
    # 兵谋定向卷
    DescriptionRewrite(
        4,
        '策略定向 16 项永久常规技能卷宗（S01–S14 与宝宝 SP01–SP02），不稀释旧池，支持随机拓印与定向保底。',
        '收录策略战法：指定主目标后，其余目标按攻击、防御、气血或速度自动选取。可随机拓印，也可定向拓印。',
        'Strategic targeted pool of 16 permanent standard skill scrolls (S01-S14 and Pet SP01-SP02). Non-diluting, supporting random rubbings and targeted pity.',
        'Contains stratagem skills: after you select the primary target, the others are chosen automatically by attack, defense, HP or speed. Transcribe at random or choose the skill.',
        table='SkillScrollCraft',
    ),
    # 奇策战法卷
    DescriptionRewrite(
        5,
        '率土式构筑 6 项常规战法卷宗（蓄力爆发、纯物/纯法专精与追击封控），支持随机拓印与定向保底。',
        '收录蓄力群攻、物法专修与封锁追击类战法。可随机拓印，也可定向拓印。',
        'Tactical build pool of 6 standard combat scrolls (charge burst, pure P.ATK/M.ATK mastery, and pursuit seal/control), supporting random rubbings and targeted pity.',
        'Contains charged AoE attacks, physical and magic masteries, and sealing follow-ups. Transcribe at random or choose the skill.',
        table='SkillScrollCraft',
    ),
    # 奇策绝学卷
    DescriptionRewrite(
        6,
        '率土式构筑 2 项稀世开场绝学（连击破绽 / 净心护阵，占比 8.3%），消耗绝学残卷与天工秘墨 100% 定向合成。',
        '收录开场绝学连击破绽与净心护阵。消耗绝学残卷与天工秘墨，必定合成所选绝学。',
        'Tactical build pool of 2 rare opening ultimates (Combo Expose / Pure Heart Ward, 8.3% share). Consumes Ultimate Fragments and Artisan Ink for 100% targeted crafting.',
        'Contains the opening arts Combo Exploit and Pureheart Ward. Spend a Secret Art Page and Heavenly Ink to craft the ultimate you choose, guaranteed.',
        table='SkillScrollCraft',
    ),
    # 兵法叠势卷
    DescriptionRewrite(
        7,
        '率土式全交互事件触发 5 层封顶成长战法卷宗（承锋蓄势 / 循隙破甲 / 蚀骨愈深 / 磐石道心 / 厚泽蓄灵 / 兽威渐盛），零站桩白嫖、不稀释旧池，支持随机拓印与定向保底。',
        '收录六项成长被动：在受击、攻击、毒火结算、遭受控制或治疗护持时叠层，效果持续至战斗结束。可随机拓印，也可定向拓印。',
        'Interactive event-triggered 5-stack growth tactic scrolls (6 skills), zero AFK freeloading and non-diluting, supporting random rubbings and targeted pity.',
        'Contains six growth passives that stack as you take hits, attack, deal Poison or Burn damage, are targeted by control, or cast healing and shields, lasting until battle ends. Transcribe at random or choose the skill.',
        table='SkillScrollCraft',
    ),
    # 五行合纵卷
    DescriptionRewrite(
        8,
        '横向协作与反制常规战法卷宗（10 项：断盾/降速/回蓝/群净/联防/毒爆/反震/破防追击/承伤回蓝/灵宠反击），0 纯倍率上位替代、不稀释老卷宗，支持随机拓印与定向保底。',
        '收录驱散增益、降速、回蓝、群体净化、护盾、引爆毒火、反震、破防追击与灵宠反击等战法。可随机拓印，也可定向拓印。',
        'Horizontal synergy & counter standard tactic scrolls (10 skills: shield break, slow, MP restore, AoE cleanse, linked shield, DoT burst, reflect, DEF shred pursuit, hit-MP restore, pet counter). Non-diluting, supporting random rubbings and targeted pity.',
        'Contains skills that dispel buffs, slow, restore MP, cleanse groups, shield, detonate Poison and Burn, deal damage back, shred DEF on follow-ups, and let pets counter. Transcribe at random or choose the skill.',
        table='SkillScrollCraft',
    ),
    # 合纵绝学卷
    DescriptionRewrite(
        9,
        '横向合纵开场稀世绝学卷宗（合纵星阵，本批稀世占比 9.1% <= 10%），消耗玩法绝学残卷与绑定天工秘墨 100% 定向合成。',
        '收录开场绝学合纵星阵。消耗绝学残卷与天工秘墨，必定合成。',
        'Horizontal alliance opening rare ultimate scroll (Alliance Star Array, 9.1% <= 10% share). Consumes Ultimate Fragments and Bound Artisan Ink for 100% targeted crafting.',
        'Contains the opening art Alliance Star Array. Spend a Secret Art Page and Heavenly Ink to craft it, guaranteed.',
        table='SkillScrollCraft',
    ),
]

UI_TEXT_REWRITES: list[UiTextRewrite] = [
    UiTextRewrite(
        300595,  # GAME_CORELOOP_0021
        '驱散 A34 / 断脉 A35 方案 + 净化灵宠',
        '驱散 / 断脉方案 + 净化灵宠',
        'Dispel A34 / Vein-Block A35 + Cleanse Pet',
        'Dispel / Vein-Block + Cleanse Pet',
    ),
    UiTextRewrite(
        300601,  # GAME_CORELOOP_0027
        '蓄力爆发(E01/E02)/毒火方案 + 驱散副手',
        '蓄力爆发 / 毒火方案 + 驱散副手',
        'Charge Burst (E01/E02) / Poison-Burn + Dispel Offhand',
        'Charge Burst / Poison-Burn + Dispel Offhand',
    ),
    UiTextRewrite(
        300756,  # GAME_CORELOOP_0182
        '携带驱散技（A34）或留控打断护卫蓄力，崩势瞬间触发全队破绽窗口。',
        '携带驱散技或留控打断护卫蓄力，崩势瞬间触发全队破绽窗口。',
        "Bring a Dispel skill (A34) or save CC to interrupt the Guard's charge and open a party-wide Exposed window.",
        "Bring a Dispel skill or save CC to interrupt the Guard's charge and open a party-wide Exposed window.",
    ),
]


class PlannedWrite(NamedTuple):
    row: int
    column: int
    text: str
    location: str


def header_columns(ws, path: Path, required: tuple[str, ...]) -> dict[str, int]:
    columns: dict[str, int] = {}
    for column in range(1, ws.max_column + 1):
        value = ws.cell(1, column).value
        if isinstance(value, str) and value.strip() and value.strip() not in columns:
            columns[value.strip()] = column
    missing = [name for name in required if name not in columns]
    if missing:
        sys.exit(f"{path.name}: header columns not found: {missing}")
    return columns


def plan_cell(ws, row: int, column: int, old: str, new: str, location: str,
              writes: list[PlannedWrite], conflicts: list[str]) -> None:
    current = ws.cell(row, column).value
    if current == new:
        return
    if current == old:
        writes.append(PlannedWrite(row, column, new, location))
    else:
        conflicts.append(f"{location}: unexpected text {current!r}")


def rows_by_id(ws, id_column: int, begin_row: int, accept_row) -> dict[int, list[int]]:
    rows: dict[int, list[int]] = {}
    for row in range(begin_row, ws.max_row + 1):
        value = ws.cell(row, id_column).value
        if isinstance(value, (int, float)) and not isinstance(value, bool) and accept_row(row):
            rows.setdefault(int(value), []).append(row)
    return rows


def business_xlsx(table: str) -> Path:
    return REPO_ROOT / "data" / f"{table}.xlsx"


def plan_business_sheet(ws, conflicts: list[str]) -> list[PlannedWrite]:
    table = ws.title
    path = business_xlsx(table)
    columns = header_columns(ws, path, ("id", "description"))
    rows = rows_by_id(ws, columns["id"], BUSINESS_DATA_BEGIN_ROW, lambda row: True)
    writes: list[PlannedWrite] = []
    for item in REWRITES:
        if item.table != table:
            continue
        found = rows.get(item.row_id, [])
        if len(found) != 1:
            conflicts.append(f"{path.name}: row {item.row_id} found in {len(found)} rows, expected 1")
            continue
        plan_cell(ws, found[0], columns["description"], item.old_zh, item.new_zh,
                  f"{path.name} {table}[{item.row_id}].description", writes, conflicts)
    return writes


def plan_table_text_sheet(ws, conflicts: list[str]) -> list[PlannedWrite]:
    columns = header_columns(ws, TABLE_TEXT_XLSX, ("table_name", "row_id", "field_name", "zh_cn", "en"))
    writes: list[PlannedWrite] = []
    for table in sorted({item.table for item in REWRITES}):
        def is_description_of_table(row: int) -> bool:
            return (str(ws.cell(row, columns["table_name"]).value).strip() == table
                    and str(ws.cell(row, columns["field_name"]).value).strip() == "description")

        rows = rows_by_id(ws, columns["row_id"], LOCALIZATION_DATA_BEGIN_ROW, is_description_of_table)
        for item in REWRITES:
            if item.table != table:
                continue
            found = rows.get(item.row_id, [])
            location = f"TableText.xlsx {table}[{item.row_id}].description"
            if len(found) != 1:
                conflicts.append(f"{location} found in {len(found)} rows, expected 1")
                continue
            plan_cell(ws, found[0], columns["zh_cn"], item.old_zh, item.new_zh, location + "[zh_cn]", writes, conflicts)
            plan_cell(ws, found[0], columns["en"], item.old_en, item.new_en, location + "[en]", writes, conflicts)
    return writes


def plan_ui_text_sheet(ws, conflicts: list[str]) -> list[PlannedWrite]:
    columns = header_columns(ws, UI_TEXT_XLSX, ("id", "zh_cn", "en"))
    rows = rows_by_id(ws, columns["id"], LOCALIZATION_DATA_BEGIN_ROW, lambda row: True)
    writes: list[PlannedWrite] = []
    for item in UI_TEXT_REWRITES:
        found = rows.get(item.ui_text_id, [])
        location = f"{UI_TEXT_XLSX.name} UiText[{item.ui_text_id}]"
        if len(found) != 1:
            conflicts.append(f"{location} found in {len(found)} rows, expected 1")
            continue
        plan_cell(ws, found[0], columns["zh_cn"], item.old_zh, item.new_zh, location + "[zh_cn]", writes, conflicts)
        plan_cell(ws, found[0], columns["en"], item.old_en, item.new_en, location + "[en]", writes, conflicts)
    return writes


TARGETS = (
    (business_xlsx("Skill"), "Skill", plan_business_sheet),
    (business_xlsx("SkillScrollCraft"), "SkillScrollCraft", plan_business_sheet),
    (TABLE_TEXT_XLSX, "TableText", plan_table_text_sheet),
    (UI_TEXT_XLSX, "UiText_Game", plan_ui_text_sheet),
)


def check_rewrites() -> None:
    keys = [(item.table, item.row_id) for item in REWRITES]
    assert len(set(keys)) == len(keys) == 66 + 21 + 9, "REWRITES must list 66 + 21 skills and 9 scrolls, each once"
    for item in [*REWRITES, *UI_TEXT_REWRITES]:
        assert not any(word in item.new_zh for word in DESIGN_NOTE_WORDS), f"design note left in {item[0]}"
        assert item.new_zh != item.old_zh and item.new_en != item.old_en, f"no-op rewrite for {item[0]}"


def main() -> None:
    parser = argparse.ArgumentParser(description="Rewrite designer-note skill, scroll and UI texts into player-facing text.")
    parser.add_argument("--dry-run", action="store_true", help="print the cells that would change and save nothing")
    args = parser.parse_args()
    check_rewrites()

    conflicts: list[str] = []
    loaded = []
    for path, sheet_name, planner in TARGETS:
        digest = file_digest(path)
        workbook = openpyxl.load_workbook(path)
        if sheet_name not in workbook.sheetnames:
            sys.exit(f"{path.name}: sheet {sheet_name} not found")
        loaded.append((path, sheet_name, planner, digest, workbook, planner(workbook[sheet_name], conflicts)))
    if conflicts:
        sys.exit("Refusing to write anything; these cells hold neither the old nor the new text:\n  " + "\n  ".join(conflicts))

    if args.dry_run:
        for path, _, _, _, _, writes in loaded:
            print(f"{path.name}: {len(writes)} cells would change")
            for write in writes:
                print(f"  {write.location}")
        return

    for path, _, _, digest, _, writes in loaded:
        if writes and file_digest(path) != digest:
            sys.exit(f"{path.name} changed on disk while patching; nothing saved, rerun the script")

    for path, sheet_name, planner, digest, workbook, writes in loaded:
        if not writes:
            print(f"{path.name}: already up to date")
            continue
        sheet = workbook[sheet_name]
        for write in writes:
            sheet.cell(write.row, write.column).value = write.text
        save_unless_changed(workbook, path, digest)
        verify_conflicts: list[str] = []
        pending = planner(openpyxl.load_workbook(path)[sheet_name], verify_conflicts)
        if pending or verify_conflicts:
            sys.exit(f"{path.name}: read-back mismatch after save: {[w.location for w in pending] + verify_conflicts}")
        print(f"{path.name}: updated {len(writes)} cells")


if __name__ == "__main__":
    main()
