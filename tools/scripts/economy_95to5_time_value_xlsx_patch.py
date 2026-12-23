#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""「官方 95:5 + 时间保值」升级方案（docs/planning/economy-95to5-time-value-v1.md）幂等 xlsx 补丁。

改动范围：
1. data/EquipEnhance.xlsx：+11..+15（id 1011..1015）双材由 7:3 改为 95:5（1/2/3/5/8 百炼石 + 29/43/65/96/144 天工淬灵符）；
2. data/Item.xlsx：更新 3421 天工淬灵符描述（5:95 配套与时间保值）；
3. data/SpiritShopGoods.xlsx：更新 205/206 描述并新增 207 绑定百炼石补给包（60 枚 / 60 灵石）；
4. data/localization/TableText.xlsx / ServerText.xlsx / UiText_Game.xlsx / UiText_Ui.xlsx：
   同步中英文译文（95:5、全绑定自用、轻享卡脱钩搬砖、第 3~7 套流派槽 60 灵石永久买断）。

用法（在 xuanming-server-mmo-cpp 根目录执行）：
    python tools/scripts/economy_95to5_time_value_xlsx_patch.py
"""

from __future__ import annotations

import sys
from pathlib import Path

try:
    import openpyxl
except ImportError as exc:  # pragma: no cover
    sys.exit(f"openpyxl is required: {exc}")
from xlsx_atomic_save import file_digest, save_unless_changed

REPO_ROOT = Path(__file__).resolve().parents[2]
DATA_DIR = REPO_ROOT / "data"
LOC_DIR = DATA_DIR / "localization"
HEADER_ROW = 1
DATA_BEGIN_ROW = 6

REFINE_TALISMAN_ID = 3421
ENHANCE_STONE_ID = 3002
REFINE_TALISMAN_ICON = "UI/Ugui/CraftQualitySkill/Icons/item_star_guarantee_charm"
STONE_PACK_ICON = "UI/Ugui/SpiritShopV1/pack_starter_60"

# +11..+15 官方 95:5 双轨强化表（总等价 30/45/68/101/152 = 396；19 百炼石 4.80% + 377 天工淬灵符 95.20%）
HIGH_ENHANCE_ROWS_95TO5 = [
    # id,   bonus, rate, fail_loss, gold, mat_id, mat_cnt, profile, level, pity, extra_id, extra_cnt
    (1011, 2100, 1000, 0, 0, ENHANCE_STONE_ID, 1, 1, 11, 20, REFINE_TALISMAN_ID,  29),
    (1012, 2200, 1000, 0, 0, ENHANCE_STONE_ID, 2, 1, 12, 20, REFINE_TALISMAN_ID,  43),
    (1013, 2300, 1000, 0, 0, ENHANCE_STONE_ID, 3, 1, 13, 20, REFINE_TALISMAN_ID,  65),
    (1014, 2400, 1000, 0, 0, ENHANCE_STONE_ID, 5, 1, 14, 20, REFINE_TALISMAN_ID,  96),
    (1015, 2500, 1000, 0, 0, ENHANCE_STONE_ID, 8, 1, 15, 20, REFINE_TALISMAN_ID, 144),
]

SPIRIT_SHOP_ROWS = [
    dict(
        id=205,
        tab_id=2,
        sort_order=50,
        enabled=1,
        name="天工淬灵符（60枚）",
        description="仅自用绑定高阶强化配套符箓：含 60 枚天工淬灵符（锚价 1 灵石/枚），按 95:5 配合百炼石用于 V1 装备 +11 至 +15 温和精进，免费二阶段蓄水池亦可自选获取，时间保值不突破战力上限。",
        icon_key=REFINE_TALISMAN_ICON,
        currency_type=1,
        price=60,
        max_buy_per_request=20,
        item_id_1=REFINE_TALISMAN_ID,
        item_count_1=60,
        item_bound_1=1,
        item_id_2=0,
        item_count_2=0,
        item_bound_2=0,
        limit_reset_kind=0,
        limit_count=0,
        limit_group_id=0,
        limit_group_weight=0,
        badge_text="高阶配套",
        start_time_ms=0,
        end_time_ms=0,
        grant_mode=0,
        item_id_3=0,
        item_count_3=0,
        item_bound_3=0,
        item_id_4=0,
        item_count_4=0,
        item_bound_4=0,
        original_price=0,
        min_level=0,
        max_level=0,
    ),
    dict(
        id=206,
        tab_id=2,
        sort_order=60,
        enabled=1,
        name="天工淬灵符匣（300枚）",
        description="仅自用绑定高阶强化配套符箓：含 300 枚天工淬灵符（锚价 1 灵石/枚），按 95:5 配合百炼石用于 V1 装备 +11 至 +15 温和精进，免费二阶段蓄水池亦可自选获取，时间保值不突破战力上限。",
        icon_key=REFINE_TALISMAN_ICON,
        currency_type=1,
        price=300,
        max_buy_per_request=10,
        item_id_1=REFINE_TALISMAN_ID,
        item_count_1=300,
        item_bound_1=1,
        item_id_2=0,
        item_count_2=0,
        item_bound_2=0,
        limit_reset_kind=0,
        limit_count=0,
        limit_group_id=0,
        limit_group_weight=0,
        badge_text="精进直达",
        start_time_ms=0,
        end_time_ms=0,
        grant_mode=0,
        item_id_3=0,
        item_count_3=0,
        item_bound_3=0,
        item_id_4=0,
        item_count_4=0,
        item_bound_4=0,
        original_price=0,
        min_level=0,
        max_level=0,
    ),
    dict(
        id=207,
        tab_id=2,
        sort_order=70,
        enabled=1,
        name="百炼石补给包（60枚）",
        description="仅自用绑定强化石补给：含 60 枚绑定百炼石（锚价 1 灵石/枚），用于首套后快速补齐 +11 至 +15 精进所需 5% 百炼石份额，免费蓄水池亦可自选获取，不突破战力上限。",
        icon_key=STONE_PACK_ICON,
        currency_type=1,
        price=60,
        max_buy_per_request=20,
        item_id_1=ENHANCE_STONE_ID,
        item_count_1=60,
        item_bound_1=1,
        item_id_2=0,
        item_count_2=0,
        item_bound_2=0,
        limit_reset_kind=0,
        limit_count=0,
        limit_group_id=0,
        limit_group_weight=0,
        badge_text="高阶补齐",
        start_time_ms=0,
        end_time_ms=0,
        grant_mode=0,
        item_id_3=0,
        item_count_3=0,
        item_bound_3=0,
        item_id_4=0,
        item_count_4=0,
        item_bound_4=0,
        original_price=0,
        min_level=0,
        max_level=0,
    ),
]

TABLE_TEXT_UPSERTS = [
    (
        "Item",
        3421,
        "name",
        "天工淬灵符",
        "Heavenly Refine Talisman",
    ),
    (
        "Item",
        3421,
        "description",
        "仅自用绑定高阶强化配套符箓：用于 V1 基础装备 +11 至 +15 精进（与百炼石 95:5 配套），免费二阶段蓄水池每周可同步自选领取，也可于灵石百宝阁直接补齐提速，时间保值不突破免费同战力上限。",
        "Bound self-use high-tier enhancement talisman: pairs 95:5 with Refine Stones for V1 basic gear +11 to +15. Obtainable free from the Stage 2 rollover pool or directly in the Spirit Shop without exceeding the free power cap.",
    ),
    (
        "SpiritShopGoods",
        205,
        "name",
        "天工淬灵符（60枚）",
        "Heavenly Refine Talisman (x60)",
    ),
    (
        "SpiritShopGoods",
        205,
        "description",
        "仅自用绑定高阶强化配套符箓：含 60 枚天工淬灵符（锚价 1 灵石/枚），按 95:5 配合百炼石用于 V1 装备 +11 至 +15 温和精进，免费二阶段蓄水池亦可自选获取，时间保值不突破战力上限。",
        "Bound self-use pack: 60 Heavenly Refine Talismans (1 Spirit Stone each). Pairs 95:5 with Refine Stones for V1 gear +11 to +15; also earnable free in Stage 2 without exceeding the power cap.",
    ),
    (
        "SpiritShopGoods",
        205,
        "badge_text",
        "高阶配套",
        "Refinement",
    ),
    (
        "SpiritShopGoods",
        206,
        "name",
        "天工淬灵符匣（300枚）",
        "Heavenly Refine Talisman Chest (x300)",
    ),
    (
        "SpiritShopGoods",
        206,
        "description",
        "仅自用绑定高阶强化配套符箓：含 300 枚天工淬灵符（锚价 1 灵石/枚），按 95:5 配合百炼石用于 V1 装备 +11 至 +15 温和精进，免费二阶段蓄水池亦可自选获取，时间保值不突破战力上限。",
        "Bound self-use chest: 300 Heavenly Refine Talismans (1 Spirit Stone each). Pairs 95:5 with Refine Stones for V1 gear +11 to +15; also earnable free in Stage 2 without exceeding the power cap.",
    ),
    (
        "SpiritShopGoods",
        206,
        "badge_text",
        "精进直达",
        "Bulk Pack",
    ),
    (
        "SpiritShopGoods",
        207,
        "name",
        "百炼石补给包（60枚）",
        "Bound Refine Stone Pack (x60)",
    ),
    (
        "SpiritShopGoods",
        207,
        "description",
        "仅自用绑定强化石补给：含 60 枚绑定百炼石（锚价 1 灵石/枚），用于首套后快速补齐 +11 至 +15 精进所需 5% 百炼石份额，免费蓄水池亦可自选获取，不突破战力上限。",
        "Bound self-use pack: 60 Bound Refine Stones (1 Spirit Stone each) to top up the 5% Refine Stone share for +11 to +15 refinement; also earnable free without exceeding the power cap.",
    ),
    (
        "SpiritShopGoods",
        207,
        "badge_text",
        "高阶补齐",
        "Stone Top-Up",
    ),
]

SERVER_TEXT_UPDATES = {
    "SERVER_MATERIAL_REWARD_WEEKLY_LIGHT_CARD": (
        "完成主要战斗可获得精进材料自选份数（每周一补充150份，最多滚存4周/600份，全绑定自用，时间保值不淘汰）。",
        "Earn selectable upgrade materials from main battles (150 replenished every Monday, rolls over up to 4 weeks/600, bound self-use with permanent time value).",
    ),
    "SERVER_MATERIAL_REWARD_WEEKLY_BOUND": (
        "完成主要战斗可获得精进材料自选份数（每周一补充150份，最多滚存4周/600份，全绑定自用，时间保值不淘汰）。",
        "Earn selectable upgrade materials from main battles (150 replenished every Monday, rolls over up to 4 weeks/600, bound self-use with permanent time value).",
    ),
}

UI_GAME_UPDATES = {
    "GAME_AFKPASS_0006": (
        "轻享卡生效：离线托管 · 共享流派席位 {0}/7 · 集市挂单 {1} 位 · 离线摆摊 {2}h · 本周衣柜随心试穿余 {3}/{4} 次（零打卡、零战力）",
        "Light Pass Active: Offline Auto-Assist · Shared Build Slots {0}/7 · Market Listings {1} · Offline Stall {2}h · Weekly Wardrobe Free Try-On {3}/{4} left (Zero Chore, Zero Power)",
    ),
    "GAME_AFKPASS_0007": (
        "开通「仙途轻享卡」解锁：离线托管 · 共享流派席位 +2 · 集市挂单 10→20 位 · 摆摊 48h→96h · 每周 3 次衣柜随心试穿（零每日打卡、零战力）",
        "Activate Immortal Light Pass to unlock: Offline Auto-Assist · Shared Build Slots +2 · Market Listings 10→20 · Stall 48h→96h · 3 Weekly Wardrobe Free Try-Ons (No Daily Chore, Zero Power)",
    ),
    "GAME_CORELOOP_0248": (
        "永久首套材料 · 全绑定自用",
        "Perm First-Set Materials · Bound Self-Use",
    ),
    "GAME_CORELOOP_0264": (
        "万象阁 · 银两自由集市",
        "Treasure Pavilion · Silver Market",
    ),
    "GAME_CORELOOP_0265": (
        "玩家间自由交易野生灵宠、宗师原子代工与常规技能书，首套与精进材料全绑定自用",
        "Trade wild pets, master proxy crafting, and regular skill books in Silver; battle upgrade materials stay bound self-use",
    ),
}

UI_UI_UPDATES = {
    "UI_CORELOOP_0068": (
        "离线托管便利与装备/战法/加点 7 套三合一共享流派席位（2 套永久免费 + 85 级赠 1 套 + 轻享卡 +2 套 + 60 真实灵石单套永久买断，永不过期、零战力加成）。",
        "Offline auto-play & 7 shared 3-in-1 Loadouts (Gear/Tactics/Stats): 2 free forever + 1 at Lv.85 + 2 via Light Pass + 60 Unbound Spirit Stones permanent slot buyout (zero power bonus).",
    ),
    "UI_CORELOOP_0096": (
        "托管生效 · 共享流派 {0}/7 套（零战力纯便利）",
        "Auto-Play Active · Shared Loadouts {0}/7 (Zero-Power Convenience)",
    ),
    "UI_CORELOOP_0097": (
        "离线托管 + 共享流派 +2 套（{0}/7 套 · 纯便利零数值）",
        "Offline Auto-Play +2 Shared Loadouts ({0}/7 · Pure Convenience)",
    ),
    "UI_CORELOOP_0105": (
        "永久首套 {0}/{1} · 全绑定自用（时间保值）",
        "Perm. First Set {0}/{1} · Bound Self-Use (Time Value)",
    ),
    "UI_GAMEPLAY_0370": ("永", "Perm"),
    "UI_GAMEPLAY_0393": (
        "【{0}】未解锁或已锁定（已存配置永久保留）：{1}开仙途轻享卡 +2 套，或前往「装备 → 流派方案」永久买断（{2} 真实灵石/套永久买断，装备+战法+加点三合一共享）",
        "[{0}] is locked (saved setup preserved): {1}activate Immortal Light Pass for +2 slots, or buy permanently in Gear → Loadouts ({2} Unbound Spirit Stones/set permanent, Gear+Tactics+Stats 3-in-1)",
    ),
    "UI_GAMEPLAY_0653": (
        "流派席位永久买断（装备+战法+加点三合一 · 7套封顶）",
        "Permanent Build Slots (Gear+Tactics+Stats 3-in-1 · Max 7)",
    ),
    "UI_GAMEPLAY_0656": (
        "{0}  ·  轻享卡 +{1} 套  ·  已永久买断 {2} 套  ·  共解锁 {3}/7 套",
        "{0}  ·  Lite Card +{1}  ·  Owned {2}  ·  Unlocked {3}/7",
    ),
    "UI_GAMEPLAY_0657": (
        "额外席位状态：{0}   |   当前真实灵石余额：{1}   |   三合一共享永久有效",
        "Extra Slots: {0}   |   Unbound Spirit Stones: {1}   |   3-in-1 Permanent",
    ),
    "UI_GAMEPLAY_0658": (
        "选择永久买断席位总数（单套 {0} 真实灵石永久买断 · 永不过期 · 仅补新增套数差额）",
        "Select Total Permanent Slots ({0} Unbound Spirit Stones/set · Permanent · Pay only for added slots)",
    ),
    "UI_GAMEPLAY_0660": ("已永久拥有", "Already owned"),
    "UI_GAMEPLAY_0666": (
        "本次应付：{0} 真实灵石（单套永久买断，仅扣非绑真实灵石，永不二次续费）",
        "Due Now: {0} Unbound Spirit Stones (Permanent buyout, Unbound only, no renewal ever)",
    ),
    "UI_GAMEPLAY_0667": (
        "生效后总计解锁 {0}/7 套（装备+战法+加点同步生效）   |   有效期：{1}",
        "After Activation: {0}/7 Sets (Gear+Tactics+Stats synced)   |   Term: {1}",
    ),
    "UI_GAMEPLAY_0669": (
        "时间保值保障：仅提供更多流派席位，零战力加成；永久买断席位永不过期永不锁槽，轻享卡到期仅收回附赠 +2 席，已保存配装与防误卖保护永久保留。",
        "Time-Value Guarantee: Extra loadout slots only with zero stat bonus. Permanent buyout slots never expire or lock; Light Pass expiry only pauses its +2 bonus slots while preserving saved data.",
    ),
    "UI_GAMEPLAY_0692": (
        "本批共 {1} 份全绑定自用（时间保值 · 永不淘汰）",
        "This batch: {1} Bound self-use (Permanent time value)",
    ),
    "UI_GAMEPLAY_0695": (
        "精进材料滚存池 {0}/{1} 份 · 每周滚存最多4周/600份全绑定自用\n",
        "Refinement Rollover Pool: {0}/{1} · Rolls over up to 4 weeks/600 bound self-use\n",
    ),
    "UI_GAMEPLAY_0697": (
        "首套永久总池 {0}/{1} 份 · 全绑定自用 · 隔月回来照样续打\n",
        "First-Set Permanent Pool {0}/{1} · Bound self-use · Resume anytime\n",
    ),
    "UI_GAMEPLAY_0701": (
        "按需要分配打造材料、百炼石与天工淬灵符（全绑定自用，时间保值永不过期）。",
        "Allocate crafting materials, Refine Stones, and Refine Talismans as needed (bound self-use, permanent value).",
    ),
    "UI_GUILD_0159": (
        "660 首套装备材料：+{0} 份（全绑定自用）",
        "660 Starter Mats: +{0} (bound self-use)",
    ),
    "UI_JUBAOZHAI_0177": (
        "官方 95:5 小额直售 · ",
        "Official 95:5 Micro Direct Sale · ",
    ),
    "UI_SKILLS_0268": (
        "方案{0}未解锁（装备+战法+加点三合一共享）：达 85 级满级自动永久免费 +1 套（共 3 套），也可开轻享卡 +2 套或点右侧「管理槽位」永久买断（60 真实灵石/套永久拥有，永不过期）。",
        "Loadout {0} locked (Gear + Tactics + Stats 3-in-1): Reach Lv.85 for +1 permanent free slot (3 total), activate Light Pass (+2), or click Manage Slots to buy permanently (60 Unbound Spirit Stones/slot forever).",
    ),
    "UI_SPIRITSHOP_0013": (
        "断线原地离线托管不掉线 + 共享流派席位 +2 套 + 集市挂单/摆摊与衣柜随心试穿便利（沿用 180 天上限，零战力纯便利）",
        "Offline auto-assist on disconnect + 2 Shared Loadout Slots + expanded market/stall & wardrobe try-on convenience (180-day cap, zero power)",
    ),
    "UI_SKILLS_0029": (
        "当前已有 {0} 套免费/轻享卡方案位，最多可永久买断 {1} 套（总计 7 套封顶）。",
        "You have {0} free/pass slot(s). Up to {1} extra can be bought permanently (7 max).",
    ),
    "UI_SKILLS_0030": (
        "已永久买断的方案位不可缩减，请选择更高套数扩容。",
        "Owned permanent slots cannot be reduced. Select a higher target slot count to expand.",
    ),
    "UI_SKILLS_0031": (
        "永久买断无需叠加租期，单次仅按新增套数一次性计费。",
        "Permanent buyout requires no duration stacking; billed once per added slot.",
    ),
    "UI_SKILLS_0032": (
        "请选择要新增的永久买断槽位套数。",
        "Please select the permanent slot count to unlock.",
    ),
    "UI_SKILLS_0033": (
        "请选择高于当前已买断套数的目标席位。",
        "Select a target slot count higher than your currently owned permanent slots.",
    ),
    "UI_SKILLS_0034": (
        "当前方案席位已达上限，无需重复购买。",
        "Build slots have already reached the cap; no additional purchase needed.",
    ),
    "UI_SKILLS_0316": (
        "方案槽位永久买断（装备+战法+加点三合一 · 7套封顶）",
        "Permanent Loadout Slots (Gear + Tactics + Stats 3-in-1 · Max 7)",
    ),
    "UI_SKILLS_0317": (
        "额外槽位状态：{0}   |   当前真实灵石余额：{1}",
        "Extra Slots: {0}   |   Paid Spirit Stones: {1}",
    ),
    "UI_SKILLS_0318": (
        "选择永久买断槽位总数（单套 {0} 真实灵石永久买断 · 永不过期 · 仅补新增套数差额）",
        "Select total permanent slots ({0} Paid Spirit Stones/slot · Permanent · Pay only for newly added slots)",
    ),
    "UI_SKILLS_0320": ("(已拥有)", "(Owned)"),
    "UI_SKILLS_0324": (
        "本次应付：{0} 真实灵石（单套永久买断，仅扣真实灵石，永不二次收费）",
        "Total Due: {0} Paid Spirit Stones (Permanent buyout, Paid Spirit Stones only, no renewal)",
    ),
    "UI_SKILLS_0325": (
        "生效后总计解锁 {0}/7 套方案   |   有效期：{1}",
        "Total Unlocked: {0}/7 Loadouts   |   Term: {1}",
    ),
    "UI_SKILLS_0327": (
        "时间保值保障：装备+战法+加点三合一共享席位、单套永久买断永不过期永不锁槽；无任何战力加成；轻享卡到期仅收回附赠 +2 席且数据永久保留。",
        "Time-Value Guarantee: Gear + Tactics + Stats share 3-in-1 slots; permanent buyout slots never expire or lock. Zero stat bonus; Light Pass expiry only pauses its +2 bonus slots without deleting saved data.",
    ),
    "UI_SKILLS_0331": (
        "确认永久买断（{0} 真实灵石）",
        "Confirm Permanent Buyout ({0} Paid Spirit Stones)",
    ),
}


def header_index(ws) -> dict[str, int]:
    idx: dict[str, int] = {}
    for c in range(1, ws.max_column + 1):
        val = ws.cell(HEADER_ROW, c).value
        if val is not None and str(val).strip():
            idx[str(val).strip()] = c
    return idx


def find_row_by_id(ws, target_id: int) -> int | None:
    for r in range(DATA_BEGIN_ROW, ws.max_row + 1):
        v = ws.cell(r, 1).value
        if v is not None and int(v) == target_id:
            return r
    return None


def patch_item_xlsx() -> None:
    path = DATA_DIR / "Item.xlsx"
    loaded_digest = file_digest(path)
    wb = openpyxl.load_workbook(path)
    ws = wb.active
    cols = header_index(ws)
    r = find_row_by_id(ws, REFINE_TALISMAN_ID)
    if r is None:
        sys.exit(f"Item.xlsx missing item {REFINE_TALISMAN_ID}")
    ws.cell(r, cols["description"]).value = (
        "仅自用绑定高阶强化配套符箓：用于 V1 基础装备 +11 至 +15 精进（与百炼石 95:5 配套），"
        "免费二阶段蓄水池每周可同步自选领取，也可于灵石百宝阁直接补齐提速，时间保值不突破免费同战力上限。"
    )
    save_unless_changed(wb, path, loaded_digest)
    print(f"Patched {path.name}: updated description of item {REFINE_TALISMAN_ID}")


def patch_equip_enhance_xlsx() -> None:
    path = DATA_DIR / "EquipEnhance.xlsx"
    loaded_digest = file_digest(path)
    wb = openpyxl.load_workbook(path)
    ws = wb.active
    cols = header_index(ws)
    col_order = [
        "id", "bonus_permyriad", "success_rate", "fail_level_loss", "cost_gold",
        "material_id", "material_count", "profile_id", "level", "pity_limit",
        "extra_material_id", "extra_material_count",
    ]
    for entry in HIGH_ENHANCE_ROWS_95TO5:
        r = find_row_by_id(ws, entry[0])
        if r is None:
            r = ws.max_row + 1
        for k, v in zip(col_order, entry):
            ws.cell(r, cols[k]).value = v
    save_unless_changed(wb, path, loaded_digest)
    print(f"Patched {path.name}: updated +11..+15 (ids 1011..1015) to 95:5 dual-track materials")


def patch_spirit_shop_xlsx() -> None:
    path = DATA_DIR / "SpiritShopGoods.xlsx"
    loaded_digest = file_digest(path)
    wb = openpyxl.load_workbook(path)
    ws = wb.active
    cols = header_index(ws)
    for row_data in SPIRIT_SHOP_ROWS:
        r = find_row_by_id(ws, row_data["id"])
        if r is None:
            r = ws.max_row + 1
        for k, v in row_data.items():
            if k not in cols:
                sys.exit(f"SpiritShopGoods.xlsx missing expected column: {k}")
            ws.cell(r, cols[k]).value = v
    save_unless_changed(wb, path, loaded_digest)
    print(f"Patched {path.name}: updated 205/206 and upserted 207 (60x3002 bound)")


def patch_table_text_xlsx() -> None:
    path = LOC_DIR / "TableText.xlsx"
    loaded_digest = file_digest(path)
    wb = openpyxl.load_workbook(path)
    ws = wb.active
    cols = header_index(ws)
    existing: dict[tuple[str, str, str], int] = {}
    for r in range(3, ws.max_row + 1):
        t = ws.cell(r, cols["table_name"]).value
        rid = ws.cell(r, cols["row_id"]).value
        fn = ws.cell(r, cols["field_name"]).value
        if t is not None and rid is not None and fn is not None:
            existing[(str(t).strip(), str(int(rid) if isinstance(rid, (int, float)) else rid).strip(), str(fn).strip())] = r
    for table_name, row_id, field_name, zh, en in TABLE_TEXT_UPSERTS:
        key = (table_name, str(row_id), field_name)
        r = existing.get(key)
        if r is None:
            r = ws.max_row + 1
            ws.cell(r, cols["table_name"]).value = table_name
            ws.cell(r, cols["row_id"]).value = row_id
            ws.cell(r, cols["field_name"]).value = field_name
            existing[key] = r
        ws.cell(r, cols["zh_cn"]).value = zh
        ws.cell(r, cols["en"]).value = en
    save_unless_changed(wb, path, loaded_digest)
    print(f"Patched {path.name}: upserted {len(TABLE_TEXT_UPSERTS)} bilingual rows")


def patch_const_text_xlsx(filename: str, updates: dict[str, tuple[str, str]]) -> None:
    path = LOC_DIR / filename
    loaded_digest = file_digest(path)
    wb = openpyxl.load_workbook(path)
    ws = wb.active
    cols = header_index(ws)
    seen: set[str] = set()
    for r in range(2, ws.max_row + 1):
        const_name = ws.cell(r, cols["const_name"]).value
        if const_name is None:
            continue
        key = str(const_name).strip()
        if key in updates:
            zh, en = updates[key]
            ws.cell(r, cols["zh_cn"]).value = zh
            ws.cell(r, cols["en"]).value = en
            seen.add(key)
    missing = set(updates.keys()) - seen
    if missing:
        sys.exit(f"{filename} missing expected const_name keys: {sorted(missing)}")
    save_unless_changed(wb, path, loaded_digest)
    print(f"Patched {path.name}: updated {len(seen)} bilingual rows")


def main() -> None:
    patch_item_xlsx()
    patch_equip_enhance_xlsx()
    patch_spirit_shop_xlsx()
    patch_table_text_xlsx()
    patch_const_text_xlsx("ServerText.xlsx", SERVER_TEXT_UPDATES)
    patch_const_text_xlsx("UiText_Game.xlsx", UI_GAME_UPDATES)
    patch_const_text_xlsx("UiText_Ui.xlsx", UI_UI_UPDATES)


if __name__ == "__main__":
    main()
