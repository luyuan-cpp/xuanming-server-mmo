#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""主城庆典「烟花与醒狮」V2（docs/planning/fair-monetization-city-celebration-v2.md）幂等 xlsx 补丁。

改动范围：
1. data/Item.xlsx：3418 更名为「归元灵灯」并清理 3418..3420 绑银描述；新增 3422 迎春小爆竹 / 3423 祥狮献瑞 / 3424 满城烟火·天官赐福；
2. data/SpiritShopGoods.xlsx：308..310 清理绑银与旧地名描述；新增 311(10灵石)/312(60灵石)/313(300灵石)；
3. data/CosmeticShowcase.xlsx：新增 14 迎春福气气泡 / 15 祥狮贺岁战报帖 / 16 万家灯火阵纹（永久福气值 10/100/300 自动解锁，纯外观 0 数值）；
4. data/tip/Tip.xlsx：更新 CityCelebration* 提示文案（去天墉、去绑银）；
5. data/localization/TableText.xlsx / UiText_Game.xlsx / UiText_Ui.xlsx：同步全量中英文译文。

用法（在 xuanming-server-mmo-cpp 根目录执行）：
    python tools/scripts/city_celebration_v2_xlsx_patch.py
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
TIP_XLSX = DATA_DIR / "tip" / "Tip.xlsx"
HEADER_ROW = 1
DATA_BEGIN_ROW = 6


ITEM_UPSERTS = [
    dict(
        id=3418, max_stack_size=99, equip_kind=0, battle_usable=0, battle_heal_hp=0, battle_heal_mp=0,
        name="归元灵灯",
        description="仅自用绑定主城庆典道具：在归元城/青岚镇和平分线放飞祈福灵灯（持续90秒，伴轻铃音效），施放必得+20永久福气值，路人可免费抱拳领纯视觉小红灯笼（0概率、0经济掉落）。",
        icon_key="UI/Ugui/ShowcaseCosmeticsV1/icon_city_lantern",
        equip_level=0, equip_class=0, affix_pool=0, affix_rule=0, equip_profile=0,
        forge_material_id=0, forge_material_count=0, artifact_id=0,
    ),
    dict(
        id=3419, max_stack_size=99, equip_kind=0, battle_usable=0, battle_heal_hp=0, battle_heal_mp=0,
        name="庆功烟花",
        description="仅自用绑定主城庆典道具：在归元城/青岚镇和平分线燃放庆功烟花（持续120秒，伴烟花绽放音效），施放必得+50永久福气值，路人可免费抱拳领纯视觉小福字（0概率、0经济掉落）。",
        icon_key="UI/Ugui/ShowcaseCosmeticsV1/icon_city_firework",
        equip_level=0, equip_class=0, affix_pool=0, affix_rule=0, equip_profile=0,
        forge_material_id=0, forge_material_count=0, artifact_id=0,
    ),
    dict(
        id=3420, max_stack_size=99, equip_kind=0, battle_usable=0, battle_heal_hp=0, battle_heal_mp=0,
        name="仙茶同乐席",
        description="仅自用绑定主城庆典道具：在归元城/青岚镇和平分线摆开仙茶席（持续150秒，伴清雅丝竹音效），施放必得+60永久福气值，路人可免费抱拳领纯视觉小红灯笼（0概率、0经济掉落）。",
        icon_key="UI/Ugui/ShowcaseCosmeticsV1/icon_city_tea_table",
        equip_level=0, equip_class=0, affix_pool=0, affix_rule=0, equip_profile=0,
        forge_material_id=0, forge_material_count=0, artifact_id=0,
    ),
    dict(
        id=3422, max_stack_size=99, equip_kind=0, battle_usable=0, battle_heal_hp=0, battle_heal_mp=0,
        name="迎春小爆竹",
        description="仅自用绑定主城春节庆典道具：在归元城/青岚镇和平分线燃放迎春小爆竹与红金火花（持续45秒，伴爆竹脆响音效），施放必得+10永久福气值（累计10福气解锁迎春气泡），路人可免费抱拳领纯视觉小福字（0概率、0经济掉落）。",
        icon_key="UI/Ugui/ShowcaseCosmeticsV1/icon_city_firecracker",
        equip_level=0, equip_class=0, affix_pool=0, affix_rule=0, equip_profile=0,
        forge_material_id=0, forge_material_count=0, artifact_id=0,
    ),
    dict(
        id=3423, max_stack_size=99, equip_kind=0, battle_usable=0, battle_heal_hp=0, battle_heal_mp=0,
        name="祥狮献瑞",
        description="仅自用绑定主城春节庆典道具：召唤Q版醒狮绕归元城主干道敲锣打鼓巡游150秒并抛洒红金彩纸，施放必得+60永久福气值，路人可点击摸狮头领纯视觉小醒狮头饰并致谢（0概率、0经济掉落）。",
        icon_key="UI/Ugui/ShowcaseCosmeticsV1/icon_city_lion_dance",
        equip_level=0, equip_class=0, affix_pool=0, affix_rule=0, equip_profile=0,
        forge_material_id=0, forge_material_count=0, artifact_id=0,
    ),
    dict(
        id=3424, max_stack_size=99, equip_kind=0, battle_usable=0, battle_heal_hp=0, battle_heal_mp=0,
        name="满城烟火 · 天官赐福",
        description="仅自用绑定主城春节庆典道具：在归元城/青岚镇和平分线绽放240秒全城多层礼花并奏响喜庆大鼓与走马灯祝福，施放必得+300永久福气值，路人可免费抱拳领纯视觉金红福星光环（0概率、0经济掉落）。",
        icon_key="UI/Ugui/ShowcaseCosmeticsV1/icon_city_grand_firework",
        equip_level=0, equip_class=0, affix_pool=0, affix_rule=0, equip_profile=0,
        forge_material_id=0, forge_material_count=0, artifact_id=0,
    ),
]


SHOP_UPSERTS = [
    dict(
        id=308, tab_id=3, sort_order=80, enabled=1, name="归元灵灯",
        description="主城和平分线纯视觉庆典道具：放飞祈福灵灯90秒（含轻铃音效），必得+20永久福气值，路人免费抱拳领小红灯笼装扮（0概率、0经济掉落）。",
        icon_key="UI/Ugui/ShowcaseCosmeticsV1/icon_city_lantern",
        currency_type=1, price=20, max_buy_per_request=10,
        item_id_1=3418, item_count_1=1, item_bound_1=1,
        item_id_2=0, item_count_2=0, item_bound_2=0,
        limit_reset_kind=0, limit_count=0, limit_group_id=0, limit_group_weight=0,
        badge_text="主城庆典", start_time_ms=0, end_time_ms=0, grant_mode=0,
        item_id_3=0, item_count_3=0, item_bound_3=0,
        item_id_4=0, item_count_4=0, item_bound_4=0,
        original_price=0, min_level=0, max_level=0,
    ),
    dict(
        id=309, tab_id=3, sort_order=90, enabled=1, name="庆功烟花",
        description="主城和平分线纯视觉庆典道具：燃放庆功烟花120秒（含绽放音效），必得+50永久福气值，路人免费抱拳领小福字装扮（0概率、0经济掉落）。",
        icon_key="UI/Ugui/ShowcaseCosmeticsV1/icon_city_firework",
        currency_type=1, price=50, max_buy_per_request=10,
        item_id_1=3419, item_count_1=1, item_bound_1=1,
        item_id_2=0, item_count_2=0, item_bound_2=0,
        limit_reset_kind=0, limit_count=0, limit_group_id=0, limit_group_weight=0,
        badge_text="主城庆典", start_time_ms=0, end_time_ms=0, grant_mode=0,
        item_id_3=0, item_count_3=0, item_bound_3=0,
        item_id_4=0, item_count_4=0, item_bound_4=0,
        original_price=0, min_level=0, max_level=0,
    ),
    dict(
        id=310, tab_id=3, sort_order=100, enabled=1, name="仙茶同乐席",
        description="主城和平分线纯视觉庆典道具：摆开仙茶同乐席150秒（含清雅音效），必得+60永久福气值，路人免费抱拳领小红灯笼装扮（0概率、0经济掉落）。",
        icon_key="UI/Ugui/ShowcaseCosmeticsV1/icon_city_tea_table",
        currency_type=1, price=60, max_buy_per_request=10,
        item_id_1=3420, item_count_1=1, item_bound_1=1,
        item_id_2=0, item_count_2=0, item_bound_2=0,
        limit_reset_kind=0, limit_count=0, limit_group_id=0, limit_group_weight=0,
        badge_text="主城庆典", start_time_ms=0, end_time_ms=0, grant_mode=0,
        item_id_3=0, item_count_3=0, item_bound_3=0,
        item_id_4=0, item_count_4=0, item_bound_4=0,
        original_price=0, min_level=0, max_level=0,
    ),
    dict(
        id=311, tab_id=3, sort_order=75, enabled=1, name="迎春小爆竹",
        description="主城春节庆典小礼（10灵石）：主城燃放45秒迎春爆竹与红金火花（含脆响音效），施放必得+10永久福气值（1发即解锁迎春气泡），0概率0经济掉落。",
        icon_key="UI/Ugui/ShowcaseCosmeticsV1/icon_city_firecracker",
        currency_type=1, price=10, max_buy_per_request=10,
        item_id_1=3422, item_count_1=1, item_bound_1=1,
        item_id_2=0, item_count_2=0, item_bound_2=0,
        limit_reset_kind=0, limit_count=0, limit_group_id=0, limit_group_weight=0,
        badge_text="新春爆竹", start_time_ms=0, end_time_ms=0, grant_mode=0,
        item_id_3=0, item_count_3=0, item_bound_3=0,
        item_id_4=0, item_count_4=0, item_bound_4=0,
        original_price=0, min_level=0, max_level=0,
    ),
    dict(
        id=312, tab_id=3, sort_order=76, enabled=1, name="祥狮献瑞",
        description="主城春节醒狮巡游（60灵石）：召唤Q版醒狮敲锣打鼓巡游归元城主街150秒，必得+60永久福气值，路人点醒狮摸狮头领小醒狮头饰并致谢（0概率0经济掉落）。",
        icon_key="UI/Ugui/ShowcaseCosmeticsV1/icon_city_lion_dance",
        currency_type=1, price=60, max_buy_per_request=10,
        item_id_1=3423, item_count_1=1, item_bound_1=1,
        item_id_2=0, item_count_2=0, item_bound_2=0,
        limit_reset_kind=0, limit_count=0, limit_group_id=0, limit_group_weight=0,
        badge_text="醒狮巡游", start_time_ms=0, end_time_ms=0, grant_mode=0,
        item_id_3=0, item_count_3=0, item_bound_3=0,
        item_id_4=0, item_count_4=0, item_bound_4=0,
        original_price=0, min_level=0, max_level=0,
    ),
    dict(
        id=313, tab_id=3, sort_order=77, enabled=1, name="满城烟火 · 天官赐福",
        description="主城全城盛典烟火（300灵石）：240秒全城多层天空礼花与喜庆大鼓齐鸣并留名走马灯祝福，必得+300永久福气值（直达万家灯火阵纹），0概率0经济掉落。",
        icon_key="UI/Ugui/ShowcaseCosmeticsV1/icon_city_grand_firework",
        currency_type=1, price=300, max_buy_per_request=10,
        item_id_1=3424, item_count_1=1, item_bound_1=1,
        item_id_2=0, item_count_2=0, item_bound_2=0,
        limit_reset_kind=0, limit_count=0, limit_group_id=0, limit_group_weight=0,
        badge_text="全城烟火", start_time_ms=0, end_time_ms=0, grant_mode=0,
        item_id_3=0, item_count_3=0, item_bound_3=0,
        item_id_4=0, item_count_4=0, item_bound_4=0,
        original_price=0, min_level=0, max_level=0,
    ),
]


SHOWCASE_UPSERTS = [
    dict(
        id=14, cosmetic_key="chat_bubble_spring_fortune", slot_kind=3, name="迎春福气气泡",
        asset_key="UI/Ugui/ShowcaseCosmeticsV1/chat_bubble_skin_02", secondary_asset_key="",
        card_item_id=0, card_item_count=0, spirit_shop_goods_id=0, enabled=1, sort_order=140,
        acquire_hint="主城庆典累计 10 永久福气值自动解锁",
        desc="纯视觉春节聊天气泡：累计 10 点主城庆典永久福气自动解锁，零数值加成，永久保有。",
    ),
    dict(
        id=15, cosmetic_key="share_card_lion_dance", slot_kind=4, name="祥狮贺岁战报帖",
        asset_key="UI/Ugui/ShowcaseCosmeticsV1/share_card_skin_02", secondary_asset_key="",
        card_item_id=0, card_item_count=0, spirit_shop_goods_id=0, enabled=1, sort_order=150,
        acquire_hint="主城庆典累计 100 永久福气值自动解锁",
        desc="纯视觉醒狮分享卡底纹：累计 100 点主城庆典永久福气自动解锁，发送 #TJC/#PUZ 卡片时呈现，零数值加成。",
    ),
    dict(
        id=16, cosmetic_key="formation_skin_lantern_fest", slot_kind=1, name="万家灯火阵纹",
        asset_key="UI/Ugui/ShowcaseCosmeticsV1/formation_skin_fire", secondary_asset_key="",
        card_item_id=0, card_item_count=0, spirit_shop_goods_id=0, enabled=1, sort_order=160,
        acquire_hint="主城庆典累计 300 永久福气值自动解锁",
        desc="纯视觉春节脚底阵纹：累计 300 点主城庆典永久福气自动解锁，进战全场与观战可见，零数值加成。",
    ),
]


TIP_UPDATES = {
    "CityCelebrationNotSafeCity": "只能在归元城或青岚镇和平分线施放主城庆典道具。",
    "CityCelebrationChannelFull": "当前分线同时进行的庆典已满 5 场，请稍候片刻再施放。",
    "CityCelebrationNoItem": "背包中缺少对应主城庆典道具，可前往灵石百宝阁获取。",
    "CityCelebrationNotFound": "该场主城庆典演出已结束，可期待下一次欢庆。",
    "CityCelebrationAlreadyClaimed": "你已经向本场庆典抱拳贺岁过了，每场演出每人限贺岁一次。",
    "CityCelebrationLevelTooLow": "当前暂不可参与本场庆典互动。",
    "CityCelebrationWeeklyCapReached": "当前已达本场互动上限，可继续观赏主城庆典特效。",
}


TABLE_TEXT_UPSERTS = [
    # Item 3418..3420, 3422..3424
    ("Item", 3418, "name", "归元灵灯", "Guiyuan Spirit Lantern"),
    ("Item", 3418, "description",
     "仅自用绑定主城庆典道具：在归元城/青岚镇和平分线放飞祈福灵灯（持续90秒，伴轻铃音效），施放必得+20永久福气值，路人可免费抱拳领纯视觉小红灯笼（0概率、0经济掉落）。",
     "Bound city celebration prop: release a glowing lantern for 90s with chime SFX (+20 Permanent Fortune; onlookers may salute for a cosmetic red lantern aura; zero RNG, zero currency drop)."),
    ("Item", 3419, "name", "庆功烟花", "Victory Fireworks"),
    ("Item", 3419, "description",
     "仅自用绑定主城庆典道具：在归元城/青岚镇和平分线燃放庆功烟花（持续120秒，伴烟花绽放音效），施放必得+50永久福气值，路人可免费抱拳领纯视觉小福字（0概率、0经济掉落）。",
     "Bound city celebration prop: launch victory fireworks for 120s with burst SFX (+50 Permanent Fortune; onlookers may salute for a cosmetic fortune halo; zero RNG, zero currency drop)."),
    ("Item", 3420, "name", "仙茶同乐席", "Immortal Tea Feast"),
    ("Item", 3420, "description",
     "仅自用绑定主城庆典道具：在归元城/青岚镇和平分线摆开仙茶席（持续150秒，伴清雅丝竹音效），施放必得+60永久福气值，路人可免费抱拳领纯视觉小红灯笼（0概率、0经济掉落）。",
     "Bound city celebration prop: host a festive tea table for 150s with serene chime SFX (+60 Permanent Fortune; onlookers may salute for a cosmetic red lantern aura; zero RNG, zero currency drop)."),
    ("Item", 3422, "name", "迎春小爆竹", "Spring Firecracker"),
    ("Item", 3422, "description",
     "仅自用绑定主城春节庆典道具：在归元城/青岚镇和平分线燃放迎春小爆竹与红金火花（持续45秒，伴爆竹脆响音效），施放必得+10永久福气值（累计10福气解锁迎春气泡），路人可免费抱拳领纯视觉小福字（0概率、0经济掉落）。",
     "Bound Spring Festival prop: ignite firecrackers & red-gold sparks for 45s with crackle SFX (+10 Permanent Fortune, unlocking the Spring Chat Bubble at 10; onlookers salute for a cosmetic halo; zero RNG, zero currency drop)."),
    ("Item", 3423, "name", "祥狮献瑞", "Auspicious Lion Dance"),
    ("Item", 3423, "description",
     "仅自用绑定主城春节庆典道具：召唤Q版醒狮绕归元城主干道敲锣打鼓巡游150秒并抛洒红金彩纸，施放必得+60永久福气值，路人可点击摸狮头领纯视觉小醒狮头饰并致谢（0概率、0经济掉落）。",
     "Bound Spring Festival prop: summon a festive Q-version Lion Dance parade through Guiyuan City for 150s with gong & drum SFX (+60 Permanent Fortune; onlookers may tap the lion for cosmetic mini-lion headgear; zero RNG, zero currency drop)."),
    ("Item", 3424, "name", "满城烟火 · 天官赐福", "Grand City Fireworks"),
    ("Item", 3424, "description",
     "仅自用绑定主城春节庆典道具：在归元城/青岚镇和平分线绽放240秒全城多层礼花并奏响喜庆大鼓与走马灯祝福，施放必得+300永久福气值，路人可免费抱拳领纯视觉金红福星光环（0概率、0经济掉落）。",
     "Bound Spring Festival prop: light up the entire city sky for 240s with multi-layer fireworks, grand drums, and a marquee blessing (+300 Permanent Fortune; onlookers salute for a cosmetic starlight aura; zero RNG, zero currency drop)."),
    # SpiritShopGoods 308..313
    ("SpiritShopGoods", 308, "name", "归元灵灯", "Guiyuan Spirit Lantern"),
    ("SpiritShopGoods", 308, "description",
     "主城和平分线纯视觉庆典道具：放飞祈福灵灯90秒（含轻铃音效），必得+20永久福气值，路人免费抱拳领小红灯笼装扮（0概率、0经济掉落）。",
     "Pure-visual city celebration: release a glowing lantern for 90s with chime SFX (+20 Permanent Fortune; onlookers salute for a cosmetic lantern aura; zero RNG, zero currency drop)."),
    ("SpiritShopGoods", 308, "badge_text", "主城庆典", "City Fest"),
    ("SpiritShopGoods", 309, "name", "庆功烟花", "Victory Fireworks"),
    ("SpiritShopGoods", 309, "description",
     "主城和平分线纯视觉庆典道具：燃放庆功烟花120秒（含绽放音效），必得+50永久福气值，路人免费抱拳领小福字装扮（0概率、0经济掉落）。",
     "Pure-visual city celebration: launch victory fireworks for 120s with burst SFX (+50 Permanent Fortune; onlookers salute for a cosmetic fortune halo; zero RNG, zero currency drop)."),
    ("SpiritShopGoods", 309, "badge_text", "主城庆典", "City Fest"),
    ("SpiritShopGoods", 310, "name", "仙茶同乐席", "Immortal Tea Feast"),
    ("SpiritShopGoods", 310, "description",
     "主城和平分线纯视觉庆典道具：摆开仙茶同乐席150秒（含清雅音效），必得+60永久福气值，路人免费抱拳领小红灯笼装扮（0概率、0经济掉落）。",
     "Pure-visual city celebration: host a tea feast for 150s with chime SFX (+60 Permanent Fortune; onlookers salute for a cosmetic lantern aura; zero RNG, zero currency drop)."),
    ("SpiritShopGoods", 310, "badge_text", "主城庆典", "City Fest"),
    ("SpiritShopGoods", 311, "name", "迎春小爆竹", "Spring Firecracker"),
    ("SpiritShopGoods", 311, "description",
     "主城春节庆典小礼（10灵石）：主城燃放45秒迎春爆竹与红金火花（含脆响音效），施放必得+10永久福气值（1发即解锁迎春气泡），0概率0经济掉落。",
     "Spring Festival starter (10 Spirit Stones): 45s firecracker & red-gold spark show with crackle SFX (+10 Permanent Fortune, instantly unlocking the Spring Chat Bubble; zero RNG, zero currency drop)."),
    ("SpiritShopGoods", 311, "badge_text", "新春爆竹", "Firecracker"),
    ("SpiritShopGoods", 312, "name", "祥狮献瑞", "Auspicious Lion Dance"),
    ("SpiritShopGoods", 312, "description",
     "主城春节醒狮巡游（60灵石）：召唤Q版醒狮敲锣打鼓巡游归元城主街150秒，必得+60永久福气值，路人点醒狮摸狮头领小醒狮头饰并致谢（0概率0经济掉落）。",
     "Spring Festival Lion Dance (60 Spirit Stones): 150s parade through Guiyuan City with gong & drum SFX (+60 Permanent Fortune; tap the lion for cosmetic headgear; zero RNG, zero currency drop)."),
    ("SpiritShopGoods", 312, "badge_text", "醒狮巡游", "Lion Dance"),
    ("SpiritShopGoods", 313, "name", "满城烟火 · 天官赐福", "Grand City Fireworks"),
    ("SpiritShopGoods", 313, "description",
     "主城全城盛典烟火（300灵石）：240秒全城多层天空礼花与喜庆大鼓齐鸣并留名走马灯祝福，必得+300永久福气值（直达万家灯火阵纹），0概率0经济掉落。",
     "Grand Festival Fireworks (300 Spirit Stones): 240s citywide sky fireworks, grand drums & marquee blessing (+300 Permanent Fortune, unlocking Lantern Formation; zero RNG, zero currency drop)."),
    ("SpiritShopGoods", 313, "badge_text", "全城烟火", "Fireworks"),
    # CosmeticShowcase 14..16
    ("CosmeticShowcase", 14, "name", "迎春福气气泡", "Spring Fortune Bubble"),
    ("CosmeticShowcase", 14, "acquire_hint", "主城庆典累计 10 永久福气值自动解锁", "Auto-unlocked at 10 Permanent City Fortune"),
    ("CosmeticShowcase", 14, "desc",
     "纯视觉春节聊天气泡：累计 10 点主城庆典永久福气自动解锁，零数值加成，永久保有。",
     "Pure-visual Spring Festival chat bubble auto-unlocked at 10 Permanent City Fortune. Zero stat bonus, permanently owned."),
    ("CosmeticShowcase", 15, "name", "祥狮贺岁战报帖", "Auspicious Lion Share Card"),
    ("CosmeticShowcase", 15, "acquire_hint", "主城庆典累计 100 永久福气值自动解锁", "Auto-unlocked at 100 Permanent City Fortune"),
    ("CosmeticShowcase", 15, "desc",
     "纯视觉醒狮分享卡底纹：累计 100 点主城庆典永久福气自动解锁，发送 #TJC/#PUZ 卡片时呈现，零数值加成。",
     "Pure-visual Lion Dance share card skin auto-unlocked at 100 Permanent City Fortune. Shown on #TJC/#PUZ cards, zero stat bonus."),
    ("CosmeticShowcase", 16, "name", "万家灯火阵纹", "Lantern Festival Formation"),
    ("CosmeticShowcase", 16, "acquire_hint", "主城庆典累计 300 永久福气值自动解锁", "Auto-unlocked at 300 Permanent City Fortune"),
    ("CosmeticShowcase", 16, "desc",
     "纯视觉春节脚底阵纹：累计 300 点主城庆典永久福气自动解锁，进战全场与观战可见，零数值加成。",
     "Pure-visual Lantern Festival battle formation skin auto-unlocked at 300 Permanent City Fortune. Visible to all & spectators, zero stat bonus."),
]


UI_GAME_UPDATES = {
    "GAME_APPEARANCE_0096": ("仅可在归元城或青岚镇和平分线施放主城庆典道具。", "City celebrations can only be cast in safe-zone channels of Guiyuan City or Qinglan Town."),
    "GAME_APPEARANCE_0097": ("当前分线同时进行的庆典已达 5 场上限，请稍后再放。", "This channel already has 5 active celebrations. Please try again shortly."),
    "GAME_APPEARANCE_0098": ("背包缺少对应的主城庆典道具，可前往百宝阁获取。", "Missing the required celebration item in your bag. Visit the Spirit Shop to obtain it."),
    "GAME_APPEARANCE_0099": ("该场主城庆典已结束或不存在。", "This city celebration has ended or no longer exists."),
    "GAME_APPEARANCE_0100": ("您已向本场庆典抱拳贺岁过，每场限贺岁一次。", "You have already saluted this celebration (once per event)."),
    "GAME_APPEARANCE_0101": ("当前暂不可参与本场庆典互动。", "You cannot join this celebration right now."),
    "GAME_APPEARANCE_0102": ("当前已达互动上限，可继续观赏主城庆典特效。", "Interaction limit reached; feel free to keep enjoying the celebration."),
    "GAME_APPEARANCE_0156": ("主城庆典已绽放！永久福气 +{0}，全城道友均可围观贺岁。", "City celebration launched! +{0} Permanent Fortune; everyone in town can enjoy and salute."),
    "GAME_APPEARANCE_0158": ("正在抱拳贺岁沾喜气…", "Sending festive salute..."),
    "GAME_APPEARANCE_0159": ("抱拳贺岁成功！获得「{0}」纯外观装扮（本场已获 {1} 次贺岁）。", "Salute sent! Received cosmetic aura \"{0}\" ({1} cheers on this show)."),
    "GAME_APPEARANCE_0164": ("{0} 正在主城施放「{1}」：{2}", "{0} launched \"{1}\" in the city: {2}"),
    "GAME_SPIRITSHOP_0046": ("归元灵灯", "Guiyuan Spirit Lantern"),
}

UI_GAME_ADDITIONS = [
    (303890, "GAME_CELEBRATION_0001", "Game_Appearance", "迎春小爆竹", "Spring Firecracker"),
    (303891, "GAME_CELEBRATION_0002", "Game_Appearance", "祥狮献瑞", "Auspicious Lion Dance"),
    (303892, "GAME_CELEBRATION_0003", "Game_Appearance", "满城烟火 · 天官赐福", "Grand City Fireworks"),
    (303893, "GAME_CELEBRATION_0004", "Game_Appearance", "头顶小福字", "Fortune Glyph Halo"),
    (303894, "GAME_CELEBRATION_0005", "Game_Appearance", "随身小红灯笼", "Festive Red Lantern"),
    (303895, "GAME_CELEBRATION_0006", "Game_Appearance", "小醒狮头饰", "Mini Lion Headgear"),
    (303896, "GAME_CELEBRATION_0007", "Game_Appearance", "金红福星光环", "Auspicious Starlight Aura"),
    (303897, "GAME_CELEBRATION_0008", "Game_Appearance", "恭贺新春，万事胜意！", "Happy New Year and best wishes!"),
    (303898, "GAME_CELEBRATION_0009", "Game_Appearance", "金狮献瑞，招财进宝！", "Auspicious lion brings wealth and joy!"),
    (303899, "GAME_CELEBRATION_0010", "Game_Appearance", "万家灯火，天官赐福！", "Citywide fireworks and heavenly blessings!"),
    (303900, "GAME_CELEBRATION_0011", "Game_Appearance", "归元灯明，道途顺遂！", "Lanterns shine bright across Guiyuan!"),
    (303901, "GAME_CELEBRATION_0012", "Game_Appearance", "今朝同欢，捷报频传！", "Celebrate together as good news pours in!"),
    (303902, "GAME_CELEBRATION_0013", "Game_Appearance", "以茶会友，岁岁常安！", "Share tea with friends for peace every year!"),
    (303903, "GAME_CELEBRATION_0014", "Game_Appearance", "帮会同心，旗开得胜！", "United guild, swift victory!"),
    (303904, "GAME_CELEBRATION_0015", "Game_Appearance", "福星高照，喜乐长安！", "Lucky stars shine with lasting joy!"),
    (303905, "GAME_CELEBRATION_0016", "Game_Appearance", "{0} 向你的主城庆典抱拳致谢！（累计获赞 {1}）", "{0} saluted your city celebration! ({1} total cheers)"),
    (303906, "GAME_CELEBRATION_0017", "Game_Appearance", "永久福气达标！已自动解锁纯外观并存入衣柜「排面装饰」。", "Fortune milestone reached! New cosmetic unlocked in Wardrobe Showcase."),
]


UI_UI_UPDATES = {
    "UI_GAMEPLAY_0048": ("主城庆典", "City Celebration"),
    "UI_GAMEPLAY_0049": ("纯视觉年味演出 · 0 概率 0 经济掉落 · 点击抱拳贺岁", "Pure visual show · Zero RNG · Tap to salute"),
    "UI_GAMEPLAY_0050": ("抱拳贺岁", "Salute"),
    "UI_GAMEPLAY_0052": ("主城庆典：", "Celebration:"),
    "UI_GAMEPLAY_0053": ("放迎春爆竹", "Firecracker"),
    "UI_GAMEPLAY_0054": ("放祥狮献瑞", "Lion Dance"),
    "UI_GAMEPLAY_0055": ("放满城烟火", "Grand Fireworks"),
    "UI_GAMEPLAY_0061": ("{0} 施放「{1}」· {2}", "{0} cast \"{1}\" · {2}"),
    "UI_GAMEPLAY_0062": ("已抱拳贺岁 · 本场共获 {0} 次贺岁（纯视觉 0 经济）", "Saluted · {0} cheers on this show (visual only)"),
    "UI_GAMEPLAY_0063": ("点击领纯外观装扮 · 本场已获 {0} 次贺岁（剩余 {1} 秒）", "Tap for cosmetic aura · {0} cheers ({1}s left)"),
    "UI_GAMEPLAY_0064": ("已贺岁", "Saluted"),
}

UI_UI_ADDITIONS = [
    (405337, "UI_CELEBRATION_0001", "Ui_Gameplay", "庆典", "Fest"),
    (405338, "UI_CELEBRATION_0002", "Ui_Gameplay", "主城烟花与醒狮庆典", "City Fireworks & Lion Dance"),
    (405339, "UI_CELEBRATION_0003", "Ui_Gameplay", "永久福气：{0}   |   累计获赞：{1}   |   0 概率 · 0 经济蹭包", "Permanent Fortune: {0}   |   Cheers: {1}   |   Zero RNG · Visual Only"),
    (405340, "UI_CELEBRATION_0004", "Ui_Gameplay", "静默观礼（屏蔽特效音效）", "Quiet Mode (Mute VFX & SFX)"),
    (405341, "UI_CELEBRATION_0005", "Ui_Gameplay", "静默中", "Muted"),
    (405342, "UI_CELEBRATION_0006", "Ui_Gameplay", "吉利话：{0}", "Blessing: {0}"),
    (405343, "UI_CELEBRATION_0007", "Ui_Gameplay", "背包余量：{0}  |  持续 {1} 秒  |  永久福气 +{2}", "Owned: {0}  |  {1}s show  |  +{2} Fortune"),
    (405344, "UI_CELEBRATION_0008", "Ui_Gameplay", "立即施放", "Launch"),
    (405345, "UI_CELEBRATION_0009", "Ui_Gameplay", "去百宝阁", "Spirit Shop"),
    (405346, "UI_CELEBRATION_0010", "Ui_Gameplay", "摸狮头贺岁", "Pet Lion"),
    (405347, "UI_CELEBRATION_0011", "Ui_Gameplay", "福气里程碑（永久不清零）：10 迎春气泡 · 100 祥狮战报帖 · 300 万家灯火阵纹", "Permanent Milestones: 10 Spring Bubble · 100 Lion Card · 300 Lantern Formation"),
    (405348, "UI_CELEBRATION_0012", "Ui_Gameplay", "点击摸狮头", "Tap Lion"),
]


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


def upsert_table_rows(filename: str, rows: list[dict]) -> None:
    path = DATA_DIR / filename
    loaded_digest = file_digest(path)
    wb = openpyxl.load_workbook(path)
    ws = wb.active
    cols = header_index(ws)
    for row_data in rows:
        r = find_row_by_id(ws, row_data["id"])
        if r is None:
            r = ws.max_row + 1
        for k, v in row_data.items():
            if k not in cols:
                sys.exit(f"{filename} missing expected column: {k}")
            ws.cell(r, cols[k]).value = None if v == "" else v
    save_unless_changed(wb, path, loaded_digest)
    print(f"Patched {filename}: upserted {len(rows)} rows")


def patch_tip_xlsx() -> None:
    loaded_digest = file_digest(TIP_XLSX)
    wb = openpyxl.load_workbook(TIP_XLSX)
    ws = wb.active
    seen: set[str] = set()
    for r in range(1, ws.max_row + 1):
        code = ws.cell(r, 1).value
        if isinstance(code, str) and code.strip() in TIP_UPDATES:
            key = code.strip()
            ws.cell(r, 2).value = TIP_UPDATES[key]
            seen.add(key)
    missing = set(TIP_UPDATES.keys()) - seen
    if missing:
        sys.exit(f"Tip.xlsx missing expected codes: {sorted(missing)}")
    save_unless_changed(wb, TIP_XLSX, loaded_digest)
    print(f"Patched Tip.xlsx: updated {len(seen)} rows")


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
    print(f"Patched TableText.xlsx: upserted {len(TABLE_TEXT_UPSERTS)} rows")


def patch_ui_text_xlsx(filename: str, updates: dict[str, tuple[str, str]], additions: list[tuple[int, str, str, str, str]]) -> None:
    path = LOC_DIR / filename
    loaded_digest = file_digest(path)
    wb = openpyxl.load_workbook(path)
    ws = wb.active
    cols = header_index(ws)
    const_to_row: dict[str, int] = {}
    id_to_row: dict[int, int] = {}
    for r in range(3, ws.max_row + 1):
        rid = ws.cell(r, cols["id"]).value
        cn = ws.cell(r, cols["const_name"]).value
        if rid is not None:
            id_to_row[int(rid)] = r
        if cn is not None:
            const_to_row[str(cn).strip()] = r

    seen_updates: set[str] = set()
    for const_name, (zh, en) in updates.items():
        r = const_to_row.get(const_name)
        if r is None:
            sys.exit(f"{filename} missing expected const_name: {const_name}")
        ws.cell(r, cols["zh_cn"]).value = zh
        ws.cell(r, cols["en"]).value = en
        seen_updates.add(const_name)

    for text_id, const_name, module, zh, en in additions:
        r = const_to_row.get(const_name)
        if r is None:
            if text_id in id_to_row:
                sys.exit(f"{filename} id collision: {text_id} already occupied at row {id_to_row[text_id]}")
            r = ws.max_row + 1
            ws.cell(r, cols["id"]).value = text_id
            ws.cell(r, cols["const_name"]).value = const_name
            ws.cell(r, cols["module"]).value = module
            const_to_row[const_name] = r
            id_to_row[text_id] = r
        ws.cell(r, cols["zh_cn"]).value = zh
        ws.cell(r, cols["en"]).value = en

    save_unless_changed(wb, path, loaded_digest)
    print(f"Patched {filename}: updated {len(seen_updates)}, upserted {len(additions)} rows")


def main() -> None:
    upsert_table_rows("Item.xlsx", ITEM_UPSERTS)
    upsert_table_rows("SpiritShopGoods.xlsx", SHOP_UPSERTS)
    upsert_table_rows("CosmeticShowcase.xlsx", SHOWCASE_UPSERTS)
    patch_tip_xlsx()
    patch_table_text_xlsx()
    patch_ui_text_xlsx("UiText_Game.xlsx", UI_GAME_UPDATES, UI_GAME_ADDITIONS)
    patch_ui_text_xlsx("UiText_Ui.xlsx", UI_UI_UPDATES, UI_UI_ADDITIONS)


if __name__ == "__main__":
    main()
