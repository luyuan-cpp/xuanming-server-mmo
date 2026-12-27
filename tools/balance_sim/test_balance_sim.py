"""tools/balance_sim 的单元测试:表加载、建角色公式、以及战斗核心与 C++ 引擎同口径的关键规则。

战斗规则的期望值来自 cpp/tests/turn_battle_engine_test 的同名场景;改引擎规则时两边一起改。
同一个 CI 里跑的 tools/scripts/verify_turn_balance.py 只读正式表,坏表能不能报出来也在这里测。
"""

from __future__ import annotations

import dataclasses
import json
import math
from multiprocessing import Pool
from pathlib import Path
import random
import re
import shutil
import subprocess
import sys
import tempfile
from types import SimpleNamespace

import openpyxl

REPO_ROOT = Path(__file__).resolve().parents[2]

if __package__ is None or __package__ == "":
    sys.path.insert(0, str(REPO_ROOT))
    from tools.balance_sim import battle_engine, combat_sim, economy_sim
    from tools.balance_sim.battle_engine import (
        BOSS_TRIAL_HARD_HEALTH_PCT,
        Battle,
        BuffSpec,
        Ctx,
        FORMATIONS,
        Op,
        Origin,
        Stat,
        UnmodelledEffectError,
        entry_level_scale_pct,
        is_active_skill,
    )
    from tools.balance_sim.combat_sim import (
        allocate_weighted_points,
        auto_plan_weights,
        build_dungeon_monsters,
        build_pet_actor,
        build_player_actor,
        choose_action,
        class_skill_rank_limit,
        jitter_stats,
        simulate_battle,
        v1_enhance_bonus_bps,
    )
    from tools.balance_sim.compliance_audit import audit_all_tables, columns_without_owner, daily_columns_noted_weekly
    from tools.balance_sim.xlsx_loader import TableBundle, load_all_tables
else:
    from . import battle_engine, combat_sim, economy_sim
    from .battle_engine import (
        BOSS_TRIAL_HARD_HEALTH_PCT,
        Battle,
        BuffSpec,
        Ctx,
        FORMATIONS,
        Op,
        Origin,
        Stat,
        UnmodelledEffectError,
        entry_level_scale_pct,
        is_active_skill,
    )
    from .combat_sim import (
        allocate_weighted_points,
        auto_plan_weights,
        build_dungeon_monsters,
        build_pet_actor,
        build_player_actor,
        choose_action,
        class_skill_rank_limit,
        jitter_stats,
        simulate_battle,
        v1_enhance_bonus_bps,
    )
    from .compliance_audit import audit_all_tables, columns_without_owner, daily_columns_noted_weekly
    from .xlsx_loader import TableBundle, load_all_tables


def fixed(actions: dict[int, tuple[str, int, int]]):
    """每回合都提交同一行动的策略;没写的单位防御。"""
    return lambda battle, actor: actions.get(actor.actor_id, ("defend", 0, 0))


def duel(bundle, classes=(1, 1), level=30, actions=None, max_rounds=20, is_pvp=True, seed=1):
    a, z = (build_player_actor(bundle, i + 1, i, c, level=level) for i, c in enumerate(classes))
    battle = Battle(bundle, [a], [z], random.Random(seed), fixed(actions or {}), is_pvp=is_pvp, max_rounds=max_rounds)
    return battle, a, z


def buff_id(bundle, op: int, **columns) -> int:
    """按操作和列值找一行 Buff,测试不写死与本用例无关的行号。"""
    for bid, row in sorted(bundle.by_id("Buff").items()):
        if row.get("battle_op") == op and all((row.get(k) or 0) == v for k, v in columns.items()):
            return bid
    raise LookupError((op, columns))


def test_all_tables_load() -> None:
    bundle = load_all_tables()
    assert bundle.tables.keys() == bundle.raw_sheets.keys(), bundle.tables.keys() ^ bundle.raw_sheets.keys()
    assert len(bundle.rows("PlayerLevelExp")) == 85
    assert len(bundle.rows("Skill")) >= 190


def test_cpp_formula_parity() -> None:
    bundle = load_all_tables()
    assert class_skill_rank_limit(1, 1, 10) == 1
    assert class_skill_rank_limit(9, 10, 10) == 0
    assert class_skill_rank_limit(10, 10, 10) == 1
    assert class_skill_rank_limit(85, 1, 10) == 10

    alloc = allocate_weighted_points(150, [(101, 1), (102, 0), (103, 3), (104, 1)])
    assert alloc == {101: 30, 102: 0, 103: 90, 104: 30}

    assert v1_enhance_bonus_bps(bundle, 0) == 0
    assert v1_enhance_bonus_bps(bundle, 10) == 2000
    assert v1_enhance_bonus_bps(bundle, 11) == 2100
    assert v1_enhance_bonus_bps(bundle, 15) == 2500

    # 裸装 1 级破军:体质 500 + 50 + 4750 × 2.0 × (1/425) = 572,力量 50 + 4250 × 1.25 × (4/425) = 100
    p1 = build_player_actor(bundle, 1, 0, 1, level=1, with_equip=False)
    assert p1.max_hp == 572 and p1.phys_atk == 100 and p1.strength == 20
    p85_0 = build_player_actor(bundle, 1, 0, 1, level=85, enhance_level=0)
    p85_15 = build_player_actor(bundle, 1, 0, 1, level=85, enhance_level=15)
    assert p85_15.phys_atk > p85_0.phys_atk
    assert p85_15.speed == p85_0.speed, "V1 enhancement must never scale speed"

    # 宝宝按种类的自动加点方案(Pet.auto_plan_id,PetSystem::AutoAllocate):法系种类灵力为主;显式给物理方案 4 时力量为主
    pet = build_pet_actor(bundle, 2, 0, 1, pet_id=18, owner_level=30)
    assert pet.level == 30 and pet.max_hp > 1000 and pet.mag_atk > pet.phys_atk > 0
    physical = build_pet_actor(bundle, 2, 0, 1, pet_id=18, owner_level=30, weights=auto_plan_weights(bundle, 4))
    assert physical.phys_atk > physical.mag_atk and physical.max_hp == pet.max_hp

    rng = random.Random(7)
    base = build_player_actor(bundle, 1, 0, 1, level=60, enhance_level=6)
    jittered = jitter_stats(build_player_actor(bundle, 1, 0, 1, level=60, enhance_level=6), rng)
    assert abs(jittered.speed - base.speed) <= base.speed * 0.03 + 1
    assert jittered.hp == jittered.max_hp and abs(jittered.max_hp - base.max_hp) <= base.max_hp * 0.02 + 1


def test_weekly_silver_allowances_follow_the_servers() -> None:
    """平时战斗(player_battle_settlement_test.cpp 同一组数):软上限外按两成、硬上限封顶,没用完的滚到下周、最多攒三周。
    帮战另有一份同数值、不结转的额度(war_weekly_silver_test.go):打得再多,一周也只进硬上限那么多。"""
    assert economy_sim._battle_silver_payout(29500, 1000, 30000, 2000, 45000) == (500 + 100, 30100)
    assert economy_sim._battle_silver_payout(44950, 1000, 30000, 2000, 45000) == (50, 45000)
    assert [economy_sim._next_week_cap(cap, 10000, cap) for cap in (30000, 45000)] == [50000, 80000]
    assert economy_sim._next_week_cap(30000, 45000, 30000) == 30000, "用过了软上限不倒扣下周"
    caps = [30000, 45000]
    for _ in range(10):
        caps = [economy_sim._next_week_cap(cap, 0, weekly) for cap, weekly in zip(caps, (30000, 45000))]
    assert caps == [90000, 135000]

    go_rules = (REPO_ROOT / "go/guild/internal/war/rules.go").read_text(encoding="utf-8")
    base = [(int(c), int(s)) for c, s in re.findall(r"baseContrib, baseSilver, baseFunds, baseMerit = (\d+), (\d+),", go_rules)]
    assert base[1:] == list(reversed(economy_sim.GUILD_WAR_PVP_REWARD)), base  # 第一档是踢守旗阵,后两档是真人局胜 / 负平

    bundle = load_all_tables()
    grinder = dataclasses.replace(economy_sim.PERSONAS[1], battles_per_week=0, guild_war_battles_per_week=500, participates_tournament=False)
    personas, economy_sim.PERSONAS = economy_sim.PERSONAS, [grinder]
    try:
        report = economy_sim.run_economy_simulation(bundle, random.Random(1), days=14, trials=1)["personas"][0]
    finally:
        economy_sim.PERSONAS = personas
    weekly = bundle.rows("BattleProgressionRule")[0]["weekly_silver_hard_cap"] + sum(r["reward_silver"] for r in bundle.rows("GuildWarMilestone")[:2])
    assert report["silver_in_mean"] == 2 * weekly, report


def test_class_skill_purchases_follow_the_rank_rules() -> None:
    """经济仿真里要买的每一重:到了标的那一级才学得到(RankLimit),价钱按 UpgradeCost,建角自带的第一重不用买。"""
    bundle = load_all_tables()
    for class_id in (1, 2, 3, 4):
        seeds = {int(s) for s in bundle.get("Class", class_id)["skill"] if s}
        want = []
        for skill in (s for s in bundle.rows("Skill") if s.get("class_id") == class_id):
            unlock, rank = int(skill["unlock_level"]), int(int(skill["id"]) in seeds)
            for level in range(1, 86):
                while rank < class_skill_rank_limit(level, unlock, int(skill["max_rank"])):
                    rank += 1
                    want.append((level, 100 * rank * rank + 10 * unlock))
        assert want and economy_sim._class_skill_purchases(bundle, class_id) == sorted(want), class_id


def test_monsters_and_round_caps_follow_init_monsters() -> None:
    """InitMonsters:怪物物攻法攻为 0,试炼按人数放大气血并加策应卫;回合上限 round_limit 优先,其次 time_limit 换算。"""
    bundle = load_all_tables()
    ms1, meta1 = build_dungeon_monsters(bundle, 101, party_size=1, ref_level=30)
    ms3, _ = build_dungeon_monsters(bundle, 101, party_size=3, ref_level=30)
    assert ms3[0].max_hp == ms1[0].max_hp * 3, "Boss Trial HP must scale linearly with party size"
    assert any(m.monster_table_id == 109 for m in ms3), "Support breaker 109 must spawn for party >= 2"
    assert all(m.phys_atk == 0 and m.mag_atk == 0 for m in ms1 + ms3)
    assert meta1["round_limit"] == 12
    trash, trash_meta = build_dungeon_monsters(bundle, 1, party_size=3, ref_level=10)
    assert len(trash) == 6 and trash_meta["round_limit"] == 300  # 每人一组;1800 秒 / 6 秒

    def duel_once():
        return simulate_battle(bundle, [build_player_actor(bundle, 1, 0, 1, 30, 6)],
                               [build_player_actor(bundle, 2, 1, 2, 30, 6)], random.Random(99), is_pvp=True)

    assert duel_once() == duel_once()


def test_monsters_scale_by_entry_level_like_init_monsters() -> None:
    """按入场等级缩放:Monster 表是 15 级普通档基准;开了 scale_by_entry_level 的副本按等级与难度放大,首领试炼、营救、野外同一条曲线。"""
    bundle = load_all_tables()
    boss = bundle.by_id("Monster")[101]
    lv15, _ = build_dungeon_monsters(bundle, 101, party_size=1, ref_level=15)
    lv60, _ = build_dungeon_monsters(bundle, 101, party_size=1, ref_level=60)
    hard60, _ = build_dungeon_monsters(bundle, 102, party_size=1, ref_level=60)
    assert (lv15[0].max_hp, lv15[0].strength) == (int(boss["health"]), int(boss["strength"]))
    assert lv60[0].max_hp == int(boss["health"]) * entry_level_scale_pct(60, True) // 100
    assert lv60[0].strength == int(boss["strength"]) * entry_level_scale_pct(60, False) // 100
    assert hard60[0].max_hp == int(boss["health"]) * entry_level_scale_pct(60, True) * BOSS_TRIAL_HARD_HEALTH_PCT // 10000
    monster_rows = bundle.by_id("Monster")
    rescue15, _ = build_dungeon_monsters(bundle, 109, party_size=1, ref_level=15)
    rescue60, _ = build_dungeon_monsters(bundle, 109, party_size=1, ref_level=60)
    assert [m.max_hp for m in rescue15] == [int(monster_rows[m.monster_table_id]["health"]) for m in rescue15]
    assert [m.max_hp for m in rescue60] == [
        int(monster_rows[m.monster_table_id]["health"]) * entry_level_scale_pct(60, True) // 100 for m in rescue60]
    assert entry_level_scale_pct(25, True) == 143 + (221 - 143) * 5 // 10
    assert (entry_level_scale_pct(1, True), entry_level_scale_pct(1, False)) == (5, 8)
    assert entry_level_scale_pct(3, True) == 5 + (30 - 5) * 2 // 4
    assert entry_level_scale_pct(7, True) == 30 + (50 - 30) * 2 // 4
    assert entry_level_scale_pct(100, False) == entry_level_scale_pct(85, False)
    header = (REPO_ROOT / "cpp/libs/services/battle/constants/turn_battle_constants.h").read_text(encoding="utf-8")
    anchors = header.split("kEntryLevelScales{{", 1)[1].split("}};", 1)[0]
    assert tuple(tuple(map(int, a)) for a in re.findall(r"\{(\d+), (\d+), (\d+)\}", anchors)) == battle_engine.ENTRY_LEVEL_SCALES
    # 野外(种类 0)同一条曲线;1~5 号固定关卡不随等级变
    wild1, _ = build_dungeon_monsters(bundle, 202, party_size=1, ref_level=1)
    assert [m.max_hp for m in wild1] == [int(monster_rows[m.monster_table_id]["health"]) * 5 // 100 for m in wild1]
    fixed60, _ = build_dungeon_monsters(bundle, 2, party_size=1, ref_level=60)
    assert [m.max_hp for m in fixed60] == [int(monster_rows[m.monster_table_id]["health"]) for m in fixed60]


def test_every_class_clears_dungeons_across_their_levels() -> None:
    """四个门派单人都必胜。小怪副本在适用等级的两头 2～3 回合打完:太硬新人过不去,太脆一刀秒、没法抓宠;
    首领试炼 1、7、9 级在 9.5 回合内(上限 12)打完:10 级以前不能比 10 级还难(第四轮)。"""
    bundle = load_all_tables()
    for check in combat_sim.CLASS_SOLO_CHECKS:
        longest = 9.5 if check[0] == 101 else 3.5
        for class_id in (1, 2, 3, 4):
            result = combat_sim.run_class_solo(bundle, 1, *check, class_id, battles=10)
            assert result["win_rate"] == 1.0 and 1.5 <= result["mean_ttk"] <= longest, result


def test_guardian_rescue_is_winnable_with_every_preset_pair() -> None:
    """护卫救援单人、组队都强制用免费预设开局:九种人宠组合都必胜、都赶得上「6 回合速援」印,也不能一两回合就打完(第四轮)。"""
    bundle = load_all_tables()
    parties = [([pair], 1) for pair in combat_sim.PRESET_PAIRS] + [(combat_sim.PRESET_PAIRS, 5)]
    for pairs, team_size in parties:
        result = combat_sim.run_guardian_rescue(bundle, 1, pairs, team_size, battles=10)
        assert result["win_rate_within_6_rounds"] == 1.0 and result["mean_ttk"] >= 2.5, result


def test_round_cap_and_escalation() -> None:
    """回合打满:人战判平、打怪算输;战意渐盛自 max_rounds - 7 回合起一层(TurnBattleEngine::EscalationStacks)。"""
    bundle = load_all_tables()
    for is_pvp, winner in ((True, "DRAW"), (False, "B")):
        battle, _, _ = duel(bundle, max_rounds=3, is_pvp=is_pvp)
        assert battle.run()["winner"] == winner
    battle, _, _ = duel(bundle, max_rounds=20)
    stacks = []
    for round_index in (12, 13, 20):
        battle.round = round_index
        stacks.append(battle.escalation_stacks())
    assert stacks == [0, 1, 8]
    battle, _, _ = duel(bundle, max_rounds=20, is_pvp=False)
    battle.round = 20
    assert battle.escalation_stacks() == 0


def test_periodic_damage_follows_engine_rules() -> None:
    """modern_skill_test / skill_trigger_test 同口径:引爆门槛、每条一跳、不进护盾、延长只一次、弱覆盖无效。"""
    bundle = load_all_tables()
    skills = bundle.by_id("Skill")
    poison, burn = 100190, 100301
    shield_id = buff_id(bundle, Op.SHIELD, hit_limit=0)

    def target_with(*states):
        battle, caster, target = duel(bundle, classes=(2, 1))
        battle.add_state(target, battle.buffs[shield_id], target, Ctx(), capacity=10**6)
        for state in states:
            battle.add_state(target, battle.buffs[state], caster, Ctx(), snapshot=100)
        return battle, caster, target

    # 10031 要求毒与灼烧同时在身(技能内两标签门槛);16006 拆成两行,哪种在身就引哪种
    for skill_id, expected_ticks in ((10031, (0, 0, 0, 2)), (16006, (0, 1, 1, 2))):
        detonators = [e for e in skills[skill_id]["effect"] if bundle.by_id("Buff")[e].get("battle_op") == Op.CONSUME_PERIODIC]
        for states, ticks in zip(((), (poison,), (burn,), (poison, burn)), expected_ticks):
            battle, caster, target = target_with(*states)
            hp = target.hp
            for effect in detonators:
                spec = battle.buffs[effect]
                if battle.has_tag(target, spec.required_tag) and battle.has_tag(target, spec.second_required_tag):
                    battle.apply_effect(caster, target, effect, Ctx(skill_id=skill_id))
            assert hp - target.hp == 100 * ticks, (skill_id, states)
            left = sum(s.ticks for s in target.states if s.spec.op == Op.PERIODIC_DAMAGE)
            assert left == 3 * len(states) - ticks, (skill_id, states)

    # 延长每条只一次;同类更强的覆盖(换一个友方施法者免掷骰)保留已用的延长次数,更弱的覆盖不了
    battle, caster, target = target_with(poison)
    for _ in range(2):
        battle.apply_effect(caster, target, 100290, Ctx())
    dot = next(s for s in target.states if s.spec.id == poison)
    assert dot.ticks == 4 and dot.extensions_used == 1
    friend = build_player_actor(bundle, 9, target.team, 2, level=30)
    battle.actors.append(friend)
    battle.by_id[friend.actor_id] = friend
    dot.snapshot = 10**9
    battle.apply_effect(friend, target, poison, Ctx(skill_id=10019))
    assert dot in target.states, "a weaker refresh must not replace the stronger poison"
    dot.snapshot = 1
    battle.apply_effect(friend, target, poison, Ctx(skill_id=10019))
    refreshed = next(s for s in target.states if s.spec.id == poison)
    assert refreshed is not dot and refreshed.extensions_used == 1 and refreshed.ticks == 3


def test_skills_are_cast_and_sealed_like_the_engine() -> None:
    """技能列没了会让所有人悄悄退回普攻:这里守住主动判定、选招与封印口径(CheckSkillCastable)。"""
    bundle = load_all_tables()
    skills = bundle.by_id("Skill")
    assert all(is_active_skill(skills[s]) for s in (1101, 1301, 10002, 10010))
    assert not any(is_active_skill(skills[s]) for s in (1106, 1306, 12005, 13001, 14001))

    for class_id in (1, 2, 3, 4):
        battle, actor, _ = duel(bundle, classes=(class_id, 1))
        actor.hp = actor.max_hp // 2  # 给奶妈一个要奶的人
        assert choose_action(battle, actor)[0] == "skill", class_id

    trained = build_player_actor(bundle, 1, 0, 1, level=85)
    skills[1108]["passive_percent"] = 0.0  # 本用例独占这个表包
    assert trained.max_hp > build_player_actor(bundle, 1, 0, 1, level=85).max_hp, "class passives must count"

    for kind, ids, expected in ((2, (10006, 10010, 1201, 1301, 10002), [False, True, False, True, True]),
                                (3, (10006, 10010, 1101, 1103, 10002), [True, True, False, True, False])):
        battle, actor, enemy = duel(bundle)
        actor.skill_ranks.update({s: 1 for s in ids})
        battle.add_state(actor, battle.buffs[buff_id(bundle, Op.CONTROL, state_kind=kind)], enemy, Ctx())
        assert [not battle.skill_blocked(actor, battle.skills[s]) for s in ids] == expected, kind


def test_states_last_and_stack_like_the_engine() -> None:
    """TickConfiguredBuffs / TickActorBuffs 的回合时钟、两种技能的冷却存法、同向修正只取最强。"""
    bundle = load_all_tables()
    skills = bundle.by_id("Skill")

    # 一回合冻结覆盖施加当轮与下一整回合(modern_skill_test: FreezeBlocksDamageAndNewControlUntilItExpires)
    for max_rounds, acted in ((2, False), (3, True)):
        battle, attacker, frozen = duel(bundle, actions={1: ("attack", 0, 2), 2: ("attack", 0, 1)}, max_rounds=max_rounds)
        battle.add_state(frozen, battle.buffs[100380], attacker, Ctx())
        battle.run()
        assert (attacker.hp < attacker.max_hp) == acted, max_rounds

    # 职业增减益施加当轮不扣:12 秒 = 2 回合,第 1 回合挂上,第 3 回合末到期
    battle, actor, _ = duel(bundle)
    battle.add_class_buff(actor, 11103, actor, 0.25)
    present = []
    for round_index in range(1, 5):
        battle.round = round_index
        present.append(any(s.spec.id == 11103 for s in actor.states))
        battle.tick_round_end()
    assert present == [True, True, True, False]

    # 混乱时身边没有别的队友就防御,不会打自己
    battle, attacker, confused = duel(bundle, actions={1: ("defend", 0, 0)}, max_rounds=1)
    battle.add_state(confused, battle.buffs[buff_id(bundle, Op.CONTROL, state_kind=4)], attacker, Ctx())
    battle.run()
    assert attacker.hp == attacker.max_hp and confused.hp == confused.max_hp

    # 施放回合末之后:新技能存表值、职业技能多存一回合,本回合末各扣一回合
    for skill_id, stored_extra in ((10039, 0), (1102, 1)):
        caster = build_player_actor(bundle, 1, 0, 1, level=30, skills=[skill_id], spam_skill_id=skill_id)
        target = build_player_actor(bundle, 2, 1, 1, level=30)
        target.max_hp = target.hp = 10**7
        simulate_battle(bundle, [caster], [target], random.Random(1), max_rounds=1)
        assert caster.cooldowns.get(skill_id, 0) == skills[skill_id]["cooldown_rounds"] + stored_extra - 1, skill_id

    # 同方向只取最强,正负相加(ModifierSelection)
    battle, actor, enemy = duel(bundle)
    battle.add_state(actor, battle.buffs[100181], enemy, Ctx())
    battle.add_state(actor, battle.buffs[150011], enemy, Ctx())
    assert battle.modifier(actor, Stat.DEFENSE) == -0.25
    battle.add_state(actor, battle.buffs[153041], actor, Ctx())
    assert abs(battle.modifier(actor, Stat.DEFENSE) - -0.13) < 1e-9


def test_control_diminishing_follows_the_engine() -> None:
    """ControlDiminishFactor / RecordControlLanded:窗口内 ×0.5、×0.25、免疫,满 3 回合清零,怪物不吃递减。"""
    bundle = load_all_tables()
    battle, caster, target = duel(bundle)
    factors = []
    for round_index in (1, 2, 3, 4):
        battle.round = round_index
        factors.append(battle.control_diminish_factor(target))
        if round_index < 4:
            battle.record_control_landed(target)
    assert factors == [1.0, 0.5, 0.25, 0.0]
    seal = buff_id(bundle, Op.CONTROL, state_kind=1)
    battle.apply_effect(caster, target, seal, Ctx())  # 免疫:不掷骰,也挂不上
    assert not any(s.spec.id == seal for s in target.states)
    battle.round = 3 + 3  # 距最近一次中控满 3 回合
    assert battle.control_diminish_factor(target) == 1.0

    monster = dataclasses.replace(target, actor_id=99, actor_type="monster")
    for round_index in (1, 2, 3):
        battle.round = round_index
        battle.record_control_landed(monster)
    assert battle.control_diminish_factor(monster) == 1.0


def test_round4_pvp_rules_follow_the_engine() -> None:
    """第四轮:对人战行动控制的目标上限、共用冷却与命中系数,阵法速度只加人物,技能表 pvp_damage_pct 只在对人战生效、
    pet_pvp_value_pct 只在对人战、宝宝施放时生效。"""
    bundle = load_all_tables()

    def teams(formation_id: int = 0):
        caster = build_player_actor(bundle, 1, 0, 4, level=60, formation_id=formation_id)
        pet = build_pet_actor(bundle, 2, 0, 1, 18, 60)
        foes = [build_player_actor(bundle, 10 + i, 1, 1, level=60) for i in range(3)]
        return caster, pet, foes

    for is_pvp, expected in ((True, 1), (False, 3)):  # CarriesActionControl + SelectConfiguredTargets
        caster, pet, foes = teams()
        battle = Battle(bundle, [caster, pet], foes, random.Random(1), fixed({}), is_pvp=is_pvp, max_rounds=20)
        seal = battle.skills[10020]
        assert seal.max_targets >= 3 and battle.carries_action_control(seal)
        assert not battle.carries_action_control(battle.skills[10002])
        assert len(battle.select_configured_targets(caster, seal, foes[0].actor_id)) == expected

    # 每侧 3 名及以上玩家:最多 2 个目标;放了一个控制,自己其余控制技能一起进入同样的冷却
    caster = build_player_actor(bundle, 1, 0, 4, level=60, skills=[10020, 10023])
    allies = [build_player_actor(bundle, 2 + i, 0, 1, level=60) for i in range(2)]
    foes = [build_player_actor(bundle, 10 + i, 1, 1, level=60) for i in range(3)]
    battle = Battle(bundle, [caster, *allies], foes, random.Random(1), fixed({}), is_pvp=True, max_rounds=20)
    assert battle.pvp_action_control_target_cap() == 2
    assert len(battle.select_configured_targets(caster, battle.skills[10020], foes[0].actor_id)) == 2
    battle.execute_configured_skill(caster, battle.skills[10020], foes[0].actor_id)
    assert caster.cooldowns[10023] == caster.cooldowns[10020] == battle.skills[10020].cooldown

    landed = {}  # EquipmentControlRoll:对人战行动控制的最终命中率再乘 0.8(封顶 85% → 68%),打怪不变
    for is_pvp in (True, False):
        caster, pet, foes = teams()
        battle = Battle(bundle, [caster, pet], foes, SimpleNamespace(random=lambda: 0.7), fixed({}), is_pvp=is_pvp, max_rounds=20)
        sure_seal = dataclasses.replace(battle.buffs[100200], chance=1.0)
        landed[is_pvp] = battle.control_roll(caster, foes[0], sure_seal, Ctx(skill_id=10020, primary=foes[0].actor_id))
    assert landed == {True: False, False: True}

    speeds = {}  # EffectiveSpeed:风扬阵加人物,不加宝宝
    for formation_id in (0, 3):
        caster, pet, foes = teams(formation_id)
        battle = Battle(bundle, [caster, pet], foes, random.Random(1), fixed({}), is_pvp=True, max_rounds=20)
        speeds[formation_id] = (battle.effective_speed(caster), battle.effective_speed(pet))
    assert speeds[3][0] > speeds[0][0] and speeds[3][1] == speeds[0][1]

    for is_pvp, expected in ((True, 2.0), (False, 1.0)):  # PvpSkillDamageFactor
        caster, pet, foes = teams()
        battle = Battle(bundle, [caster, pet], foes, random.Random(1), fixed({}), is_pvp=is_pvp, max_rounds=20)
        battle.skills = dict(battle.skills)  # 技能规格是各局共用的缓存,改前先复制
        battle.skills[10039] = dataclasses.replace(battle.skills[10039], pvp_damage_pct=200)
        battle.skills[10002] = dataclasses.replace(battle.skills[10002], pvp_damage_pct=0)
        assert battle.pvp_skill_damage_factor(10039) == expected
        assert battle.pvp_skill_damage_factor(10002) == 1.0

    for is_pvp, expected in ((True, 3.0), (False, 1.0)):  # PetPvpSkillValueFactor:对人战里宝宝施放乘表,人物施放与打怪恒为 1
        caster, pet, foes = teams()
        battle = Battle(bundle, [caster, pet], foes, random.Random(1), fixed({}), is_pvp=is_pvp, max_rounds=20)
        battle.skills = dict(battle.skills)
        battle.skills[10010] = dataclasses.replace(battle.skills[10010], pet_pvp_value_pct=300)
        battle.skills[10002] = dataclasses.replace(battle.skills[10002], pet_pvp_value_pct=0)
        assert battle.pet_pvp_skill_value_factor(pet, 10010) == expected
        assert battle.pet_pvp_skill_value_factor(caster, 10010) == 1.0
        assert battle.pet_pvp_skill_value_factor(pet, 10002) == 1.0


def test_polarity_alternates_like_the_engine() -> None:
    """物法易势:从随机一系起每两回合换一系,只放大同系的直接主伤害(×1.15,向下取整);不开易势就不受影响。"""
    bundle = load_all_tables()

    def dealt(round_index: int, damage_type: int, origin: Origin = Origin.DIRECT, polarity: bool = True) -> int:
        a, z = (build_player_actor(bundle, i + 1, i, 1, level=60) for i in range(2))
        battle = Battle(bundle, [a], [z], SimpleNamespace(random=lambda: 0.99, choice=lambda options: options[0]), fixed({}),
                        is_pvp=True, max_rounds=16, polarity=polarity)
        battle.round = round_index
        return battle.resolve_damage(a, z, 1000.0, damage_type, Ctx(skill_id=0, primary=z.actor_id, origin=origin))

    for kind, factors in ((battle_engine.PHYSICAL, (115, 115, 100, 100, 115)), (battle_engine.MAGIC, (100, 100, 115, 115, 100))):
        assert [dealt(r, kind) for r in range(1, 6)] == [
            dealt(r, kind, polarity=False) * factor // 100 for r, factor in enumerate(factors, start=1)]
    assert dealt(1, battle_engine.PHYSICAL, Origin.PURSUIT) == dealt(1, battle_engine.PHYSICAL, Origin.PURSUIT, polarity=False)


def test_formations_match_cpp_and_player_text() -> None:
    """五阵的数值写在三处:C++ kFormations(事实源)、模拟器 FORMATIONS、玩家看的 UiText_Game 说明;改了一处漏了别处就在这里红。"""
    header = (REPO_ROOT / "cpp/libs/services/battle/constants/wuxing_expansion_rules.h").read_text(encoding="utf-8")
    body = header.split("kFormations = {{", 1)[1].split("}};", 1)[0]
    fields = ("damage_pct", "taken_reduce_pct", "speed_pct", "heal_shield_pct", "control_resist_pct",
              "mana_regen_pct", "crit_pct", "pet_damage_pct", "opening_shield_pct")  # WuxingFormationDef 的字段顺序
    cpp = {}
    for formation_id, counters, values in re.findall(r"\{(\d+)u, kElement\w+,\s*(\d+)u, ([\du, ]+)\}", body):
        numbers = [int(v.strip().rstrip("u")) for v in values.split(",")]
        cpp[int(formation_id)] = {"counters": int(counters), **{f: n for f, n in zip(fields, numbers, strict=True) if n}}
    assert cpp == {k: v for k, v in FORMATIONS.items() if k}

    sheet = openpyxl.load_workbook(REPO_ROOT / "data/localization/UiText_Game.xlsx", read_only=True).worksheets[0]
    rows = sheet.iter_rows(values_only=True)
    columns = next(rows)
    texts = {row[0]: (row[columns.index("zh_cn")], row[columns.index("en")]) for row in rows}
    for formation_id, formation in cpp.items():
        numbers = sorted(n for field, n in formation.items() if field != "counters")
        for text in texts[300882 + 2 * formation_id]:  # GAME_CORELOOP_0310、0312…0318
            assert sorted(int(n) for n in re.findall(r"(\d+)%", text)) == numbers, (formation_id, text)


def test_team_formation_is_the_first_players() -> None:
    """全队只看排在最前的玩家(队长)摆的阵:队员带着阵不生效,队长没摆阵全队就没有阵。"""
    bundle = load_all_tables()
    for leader, member in ((2, 3), (0, 3), (3, 0)):
        team = [build_player_actor(bundle, 1, 0, 1, level=60, formation_id=leader),
                build_player_actor(bundle, 2, 0, 2, level=60, formation_id=member)]
        foe = build_player_actor(bundle, 10, 1, 1, level=60, formation_id=1)
        battle = Battle(bundle, team, [foe], random.Random(1), fixed({}), is_pvp=True, max_rounds=20)
        assert battle.formation == {0: leader, 1: 1}


def test_control_skills_tell_players_the_pvp_limit() -> None:
    """面板只写技能表里的目标数;群体行动控制在对人战只选 1~2 名,说明里必须写明,数字与引擎上限一致。"""
    bundle = load_all_tables()
    battle = Battle(bundle, [build_player_actor(bundle, 1, 0, 1, level=60)], [build_player_actor(bundle, 2, 1, 1, level=60)],
                    random.Random(1), choose_action, is_pvp=True, max_rounds=20)
    note = (f"最多选 {battle_engine.K_PVP_ACTION_CONTROL_TARGET_CAP} 名目标，"
            f"每侧 {battle_engine.K_PVP_TEAM_ACTION_CONTROL_MIN_PLAYERS_PER_SIDE} 人及以上时"
            f"最多 {battle_engine.K_PVP_TEAM_ACTION_CONTROL_TARGET_CAP} 名")
    group_controls = [s for s in battle.skills.values() if s.max_targets > 1 and battle.carries_action_control(s)]
    assert len(group_controls) >= 8, [s.id for s in group_controls]
    silent = [s.id for s in group_controls if note not in bundle.by_id("Skill")[s.id]["description"]]
    assert not silent, f"group control skills without the PvP note: {silent}"


def test_every_season_has_tuned_free_attack_skills() -> None:
    """每一季都要有物理、法术各一招免费直伤技,且标过对人系数;新加一季漏了哪样就在这里红(第四轮)。"""
    bundle = load_all_tables()
    seasons = [int(row["id"]) for row in bundle.rows("SeasonRule")]
    assert seasons
    for season_id in seasons:
        attacks = combat_sim.season_attack_skills(bundle, season_id)
        assert set(attacks) == {battle_engine.PHYSICAL, battle_engine.MAGIC}, (season_id, attacks)
        for skill_id in attacks.values():
            assert int(bundle.by_id("Skill")[skill_id].get("pvp_damage_pct") or 0) > 0, f"season skill {skill_id} has no pvp_damage_pct"


def test_squad_seats_are_shuffled() -> None:
    """3v3 每局随机站位,队里每个门派都轮得到一号位:大家满血时仿真玩家先打一号位,站位固定就等于指定谁挨第一轮集火(第四轮)。"""
    bundle = load_all_tables()
    rng = random.Random(1)
    for build in (combat_sim._build_class_squad, lambda *args: combat_sim._build_scroll_team(0, *args)):
        squads = [build(bundle, 0, 0, 100, rng, 0) for _ in range(40)]
        for squad in squads:
            assert [a.actor_id for a in squad] == list(range(100, 106))
            assert all(pet.owner_id == pet.actor_id - 1 for pet in squad if pet.actor_type == "pet")
        assert {squad[0].class_id for squad in squads} == {a.class_id for a in squads[0] if a.actor_type == "player"}


def test_results_do_not_depend_on_worker_count() -> None:
    """同一种子,单进程与两个进程的结果逐位相同:run_all.py --jobs 只影响用时。"""
    bundle = load_all_tables()
    battles = combat_sim.K_TASK_BATTLES + 4  # 至少拆成两个任务,才量得出任务之间互不影响

    def play(pool):
        return combat_sim._run_matrix_matchups([name for _, name in combat_sim.DUEL_CLASSES], combat_sim._build_class_duelist,
                                               bundle, "worker-count", battles, pairs=[(0, 1), (1, 2), (2, 0)], pool=pool)

    with Pool(2, initializer=combat_sim.init_worker, initargs=(bundle,)) as pool:
        assert play(pool) == play(None)


def test_triggers_fire_like_the_engine() -> None:
    """skill_trigger_test / growing_passive_skill_test 同口径的表驱动触发。"""
    bundle = load_all_tables()

    def tough(unit):
        unit.max_hp = unit.hp = 10**7
        return unit

    # 12024 循隙破甲:每回合首次直击扣血叠一层
    owner = build_player_actor(bundle, 1, 0, 1, level=30, skills=[12024])
    battle = Battle(bundle, [owner], [tough(build_player_actor(bundle, 2, 1, 1, level=30))], random.Random(5),
                    fixed({1: ("attack", 0, 2)}), is_pvp=True, max_rounds=3)
    battle.run()
    assert [s.stacks for s in owner.states if s.spec.id == 120240] == [3]

    # 13005 裂甲追击:宝宝普攻命中后给目标挂破甲,不追加伤害
    owner, pet = build_player_actor(bundle, 1, 0, 1, level=30), build_pet_actor(bundle, 5, 0, 1, 18, 30, skill_ids=[10002, 13005])
    enemy = tough(build_player_actor(bundle, 2, 1, 1, level=30))
    battle = Battle(bundle, [owner, pet], [enemy], random.Random(5), fixed({5: ("attack", 0, 2)}), is_pvp=True, max_rounds=1)
    battle.run()
    assert any(s.spec.id == 130051 for s in enemy.states)
    assert not any(r.origin == Origin.PURSUIT for r in battle.damage_log)

    # 13006 灵术回响:法术技能命中后按概率追击
    fired = 0
    for seed in range(30):
        owner, pet = build_player_actor(bundle, 1, 0, 1, level=30), build_pet_actor(bundle, 5, 0, 1, 6, 30, skill_ids=[10006, 13006])
        battle = Battle(bundle, [owner, pet], [tough(build_player_actor(bundle, 2, 1, 1, level=30))], random.Random(seed),
                        fixed({5: ("skill", 10006, 2)}), is_pvp=True, max_rounds=1)
        battle.run()
        fired += any(r.origin == Origin.PURSUIT and r.source_id == 5 for r in battle.damage_log)
    assert 0 < fired < 30

    # 16007 借势反震:受直接物理攻击后把实扣的 20% 反弹给攻击者,不受防御减半
    battle, attacker, target = duel(bundle, actions={1: ("attack", 0, 2), 2: ("defend", 0, 0)}, max_rounds=1)
    battle.add_state(target, battle.buffs[160070], target, Ctx(skill_id=16007))
    battle.run()
    hit = next(r for r in battle.damage_log if r.source_id == 1)
    back = next(r for r in battle.damage_log if r.source_id == 2)
    assert back.reflect and back.dealt == -(-hit.dealt * 2 // 10)

    # 12025 蚀骨愈深:自己施加的中毒造成扣血后叠一层
    owner = build_player_actor(bundle, 1, 0, 2, level=30, skills=[12025])
    enemy = build_player_actor(bundle, 2, 1, 1, level=30)
    battle = Battle(bundle, [owner], [enemy], random.Random(5), fixed({}), is_pvp=True, max_rounds=10)
    battle.add_state(enemy, battle.buffs[100190], owner, Ctx(skill_id=10019), snapshot=50)
    battle.tick_round_end()
    assert [s.stacks for s in owner.states if s.spec.id == 120250] == [1]


def test_revive_dispel_shield_and_refill_follow_engine() -> None:
    """回合末复活、驱散先解控制、两次护盾、出手前目标倒下的补位与付气血技能作废。"""
    bundle = load_all_tables()

    # 回生印贴在倒下的队友身上,回合末按 20% 气血拉起
    healer, ally, enemy = (build_player_actor(bundle, i, t, c, level=30) for i, t, c in ((1, 0, 3), (3, 0, 1), (2, 1, 1)))
    battle = Battle(bundle, [healer, ally], [enemy], random.Random(1), fixed({}), is_pvp=True, max_rounds=10)
    ally.hp = 0
    battle.handle_death(ally, enemy)
    battle.apply_effect(healer, ally, 100260, Ctx(skill_id=10026, rank=1))
    battle.tick_round_end()
    assert not ally.dead and ally.hp == int(ally.max_hp * 0.2)

    # 驱散一条时先解控制,再按挂上的先后
    battle, actor, enemy = duel(bundle, classes=(3, 1))
    battle.add_state(actor, battle.buffs[100181], enemy, Ctx())
    battle.add_state(actor, battle.buffs[100380], enemy, Ctx())
    dispel = dataclasses.replace(battle.buffs[buff_id(bundle, Op.DISPEL_DEBUFF)], effect_count=1)
    battle._apply_instant(actor, actor, dispel, 0.0, Ctx(), False)
    assert [s.spec.id for s in actor.states] == [100181]

    # 限次护盾:每挡一次扣一次,次数用完即碎
    battle, attacker, target = duel(bundle)
    shield = battle.add_state(target, battle.buffs[buff_id(bundle, Op.SHIELD)], target, Ctx(), capacity=10**6, hits=2)
    for remaining in (1, 0):
        battle.group_id += 1
        battle.execute_attack(attacker, target.actor_id)
        assert shield.hits == remaining and target.hp == target.max_hp
    assert shield not in target.states

    # 主目标出手前倒下:按本技能规则补位;付气血的技能不补位,也不扣气血法力
    caster = build_player_actor(bundle, 1, 0, 1, level=30, skills=[10002])
    fallen, other = build_player_actor(bundle, 2, 1, 1, level=30), build_player_actor(bundle, 4, 1, 1, level=30)
    battle = Battle(bundle, [caster], [fallen, other], random.Random(3), fixed({}), is_pvp=True, max_rounds=10)
    fallen.hp = 0
    battle.handle_death(fallen, caster)
    battle.execute_configured_skill(caster, battle.skills[10002], fallen.actor_id)
    assert other.hp < other.max_hp
    owner, pet = build_player_actor(bundle, 1, 0, 1, level=30), build_pet_actor(bundle, 5, 0, 1, 18, 30, skill_ids=[11013])
    fallen, other = build_player_actor(bundle, 2, 1, 1, level=30), build_player_actor(bundle, 4, 1, 1, level=30)
    battle = Battle(bundle, [owner, pet], [fallen, other], random.Random(3), fixed({}), is_pvp=True, max_rounds=10)
    fallen.hp = 0
    battle.handle_death(fallen, owner)
    hp, mp = pet.hp, pet.mp
    battle.execute_configured_skill(pet, battle.skills[11013], fallen.actor_id)
    assert (pet.hp, pet.mp, other.hp) == (hp, mp, other.max_hp)


def test_unknown_effect_op_is_refused() -> None:
    """表里出现镜像不认识的效果操作时停下,不悄悄按 0 处理。"""
    try:
        BuffSpec.from_row({"id": 1, "battle_op": 99})
    except UnmodelledEffectError:
        return
    raise AssertionError("battle_op 99 must be refused")


def test_live_tables_have_no_audit_findings() -> None:
    """正式表一条审计发现都不许有,提醒级的也算:提醒没有人会去看。红了按每条发现里写的改法改表。

    GlobalVariable 没有代码读,由 tools/scripts/config_audit_cleanup_xlsx_patch.py --drop-globalvariable 在导表前删掉;
    表删了就不会再有它的发现,这个例外随之失效。
    """
    report = audit_all_tables(load_all_tables())
    findings = [f for f in report["findings"] if f["table"] != "GlobalVariable"] + report["keyword_hits"]
    assert not findings, json.dumps(findings, ensure_ascii=False, indent=2)


def test_compliance_audit_detects_anomalies() -> None:
    """每类问题行都现造,审计要逐类抓到;旁边放一行写对的,不许误报。不断言正式表里有多少张表、有什么毛病。"""
    live = load_all_tables()

    def goods(gid: int, *items: tuple[int, int, int], **limits: int) -> dict:
        slots = {f"item_{key}_{n}": value for n, item in enumerate(items, 1) for key, value in zip(("id", "count", "bound"), item)}
        return {"id": gid, **slots, **limits}

    def mission(mid: int, condition: int, **changes) -> dict:
        return {"id": mid, "condition_id": [condition], "mission_type": 1, "mission_sub_type": 1, "reward_id": 8,
                "next_mission_id": [], "name": "名称", "description": "说明", **changes}

    def condition(cid: int, category: int, monster: int = 0, target: int = 1) -> dict:
        return {"id": cid, "condition_category": category, "condition1": [monster] if monster else [], "target_count": target, "description": "目标"}

    stones, forging = (3002, 60, 1), (3001, 60, 1)
    tables = {
        "SpiritShopGoods": [goods(401, forging, stones), goods(101, forging, stones, limit_group_id=1, limit_group_weight=60),
                            goods(102, forging, stones, limit_group_id=1, limit_group_weight=120), goods(207, stones),
                            goods(402, forging, stones, grant_mode=1, limit_group_id=1, limit_group_weight=60), goods(301, (3405, 1, 0))],
        "Reward": [{"id": 1, "reward": [{"reward_item": 1, "reward_count": 2}]}, {"id": 2, "reward": [{"reward_item": 3001, "reward_count": 5}]},
                   {"id": 8, "reward": [{"reward_item": 3406, "reward_count": 5}]}],
        "MysteryMerchantGoods": [{"id": 10, "item_id": 1102, "item_count": 1, "weight": 40}, {"id": 11, "item_id": 1302, "item_count": 1, "weight": 0}],
        "RewardedAdSlot": [{"id": n, "enabled": 0, "currency_type": 3, "reward_kind": kind, "reward_amount": amount}
                           for n, kind, amount in ((1, 1, 0), (2, 2, 300), (3, 1, 300), (4, 4, 0))],
        "GuildActivity": [{"id": 1, "enabled": True, "daily_limit": 1}, {"id": 2, "enabled": False, "daily_limit": 1}],
        "Class": [{"id": 5, "skill": [1, 1, 1]}],
        # 1 号副本打得到,2 号没有玩法入口,3 号是木桩(打赢不推进任务)
        "Dungeon": [{"id": 1, "monster": [1]}, {"id": 2, "monster": [2]}, {"id": 3, "monster": [3], "boss_trial_kind": 9}],
        "Monster": [{"id": 1, "strength": 100}, {"id": 2, "strength": 300}, {"id": 3, "strength": 200}],
        "PlayMode": [{"id": n, "match_mode": 4, "battle_config_id": n, "enabled": True} for n in (1, 3)],
        "Condition": [condition(1, 1, 1), condition(2, 1, 2), condition(3, 1, 3), condition(4, 6, target=999), condition(5, 3),
                      {**condition(6, 1, 1), "description": ""}],
        "Mission": [mission(1, 1), mission(2, 2), mission(3, 3), mission(4, 4), mission(5, 5), mission(6, 6), mission(7, 1, name=""),
                    mission(8, 1, reward_id=0), mission(9, 1, next_mission_id=[10]), mission(10, 1, next_mission_id=[9]),
                    mission(11, 1, next_mission_id=[12]), mission(12, 1, mission_sub_type=2), mission(13, 1, next_mission_id=[99])],
    }
    report = audit_all_tables(TableBundle({**live.tables, **tables}, live.raw_sheets))
    assert report["verdict_counts"]["total_tables"] == len(live.raw_sheets)
    assert {(f["table"], f["row_id"], f["category"]) for f in report["findings"] if f["table"] in tables} == {
        ("SpiritShopGoods", 401, "ZERO_P2W_LIMIT_BYPASS"), ("SpiritShopGoods", 101, "ZERO_P2W_LIMIT_BYPASS"), ("SpiritShopGoods", 301, "ZERO_P2W"),
        ("Reward", 1, "PLACEHOLDER_DATA"), ("Reward", 1, "LEGACY_EQUIPMENT"), ("Reward", 2, "STARTER_MATERIAL_LEAK"),
        ("MysteryMerchantGoods", 10, "LEGACY_EQUIPMENT"),
        ("RewardedAdSlot", 1, "DATA_HYGIENE_AD"), ("RewardedAdSlot", 2, "DATA_HYGIENE_AD"),
        ("GuildActivity", 1, "ANTI_CHORE"), ("Class", 5, "PLACEHOLDER_DATA"), ("Monster", "Dungeon 3", "CURVE_REGRESSION"),
        *(("Mission", mid, "MISSION_CONTENT") for mid in (2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 13)),
    }
    assert columns_without_owner('uint32 a = 1 [(cfg_owner) = "server"];\nuint32 b = 2 [(cfg_owner) = ""];\nstring c = 3 [(cfg_fk) = "Item", (cfg_owner) = ""];') == ["b", "c"]
    assert daily_columns_noted_weekly("// 每周上限(UTC+8 周一 05:00 切周)\n  uint32 daily_limit = 4;\n// 每游戏日次数\n  uint32 daily_count = 5;") == ["daily_limit"]


def test_class_rows_without_their_own_seed_skills_are_refused() -> None:
    """建角只核对职业在不在 Class 表里:职业配了别的职业的技能、调试技能或一个都没配,verify_turn_balance.py 都要红。"""
    with tempfile.TemporaryDirectory() as folder:
        for path in (REPO_ROOT / "generated" / "tables").glob("*.json"):
            shutil.copy(path, folder)
        table = Path(folder) / "class.json"
        content = json.loads(table.read_text(encoding="utf-8-sig"))
        rows = {row["id"]: row for row in content["data"]}
        rows[2]["skill"] = rows[1]["skill"]  # 别的职业的技能
        rows[3]["skill"] = [1, 1, 1]  # 调试技能,没开放的 5～9 号职业以前就是这样
        del rows[4]["skill"]
        table.write_text(json.dumps(content), encoding="utf-8")
        result = subprocess.run([sys.executable, "-X", "utf8", str(REPO_ROOT / "tools/scripts/verify_turn_balance.py"),
                                 "--table-dir", folder], capture_output=True, text=True, encoding="utf-8")
    refused = {f.get("class_id") for f in json.loads(result.stdout)["failures"] if f["check"] == "class_seed_skills_belong_to_class"}
    assert (result.returncode, refused) == (1, {2, 3, 4})


def test_wuxing_affinity_dual_cycle_and_10_yinyang_stances() -> None:
    """本命五行生克双环(+5% 克敌 / -3% 相生泄劲)与 5 行 × 2 态阴阳攻守拨片全部 10 态的确定性验证。"""
    bundle = load_all_tables()

    def make_pair(elem_a: int, stance_a: int, elem_b: int, stance_b: int, class_a: int = 1, class_b: int = 1):
        a = build_player_actor(bundle, 1, 0, class_a, level=60, wuxing_element=elem_a, yinyang_stance=stance_a, artifacts=[])
        b = build_player_actor(bundle, 2, 1, class_b, level=60, wuxing_element=elem_b, yinyang_stance=stance_b, artifacts=[])
        a.artifacts.clear()
        b.artifacts.clear()
        a.crit_chance = b.crit_chance = 0
        battle = Battle(bundle, [a], [b], random.Random(7), fixed({}), is_pvp=True, max_rounds=20)
        return battle, a, b

    # 1. 生克双环:金(1)克木(2) +5%; 火(4)打土(5) 相生泄劲 -3%; wuxing_element=0 不触发
    b_none, a0, z0 = make_pair(0, 0, 0, 0, class_a=2)
    base_magic = b_none.damage_before_crit(a0, z0, 100.0, a0.mag_atk, 1.0, battle_engine.MAGIC)
    b_cnt, a_m, z_w = make_pair(1, 1, 2, 1, class_a=2)  # 阳金(+3% 法伤)克阳木(+5%) = +8%
    assert abs(b_cnt.damage_before_crit(a_m, z_w, 100.0, a_m.mag_atk, 1.0, battle_engine.MAGIC) / base_magic - 1.08) < 1e-9
    b_drn, a_f, z_e = make_pair(4, 2, 5, 2, class_a=2)  # 阴火(0 法伤加成)打阴土(火生土泄劲 -3%)
    assert abs(b_drn.damage_before_crit(a_f, z_e, 100.0, a_f.mag_atk, 1.0, battle_engine.MAGIC) / base_magic - 0.97) < 1e-9

    # 2. (1,1) 阳金·破障 (+12% 破盾) vs (1,2) 阴金·敛锋 (+1.5% 法伤、回合初 +2% 回蓝、受法伤 -3%)
    b_ym, caster_ym, target_sh = make_pair(1, 1, 3, 1, class_a=2)  # 金 vs 水:金生水泄劲 -3%,不干扰破盾比例
    shield_id = buff_id(bundle, Op.SHIELD, hit_limit=0)
    sh_state = b_ym.add_state(target_sh, b_ym.buffs[shield_id], target_sh, Ctx(), capacity=10000)
    b_ym.resolve_damage(caster_ym, target_sh, 1000.0, battle_engine.MAGIC, Ctx(primary=target_sh.actor_id))
    assert sh_state.capacity == 10000 - 1000 - 120  # 1000 吸收 + 12% 额外破盾

    b_yin_m, atk_m, def_yin_m = make_pair(3, 2, 1, 2, class_a=2)  # 阴水(无攻击加成,水与金:金生水,水打金无生克)打阴金(受法伤 -3%)
    assert abs(b_yin_m.damage_before_crit(atk_m, def_yin_m, 100.0, atk_m.mag_atk, 1.0, battle_engine.MAGIC) / base_magic - 0.97) < 1e-9
    def_yin_m.mp = 0
    b_yin_m.begin_round()
    assert def_yin_m.mp == max(1, def_yin_m.max_mp * 2 // 100)

    # 3. (2,1) 阳木·蔓生 (+4% 治疗护盾, +6% 持续伤害) & (2,2) 阴木·盘根 (+4% 气血上限, +4% 受疗受盾)
    _, raw_wood, _ = make_pair(0, 0, 0, 0, class_a=3)
    b_w, yang_wood, yin_wood = make_pair(2, 1, 2, 2, class_a=3, class_b=3)
    assert yin_wood.max_hp == raw_wood.max_hp * 104 // 100
    yin_wood.hp = 1
    yang_wood.hp = 1
    h_self = b_w.resolve_heal(yang_wood, yang_wood, 500.0, Ctx())
    h_onto_yin = b_w.resolve_heal(yang_wood, yin_wood, 500.0, Ctx())
    assert h_self == int(500.0 * 1.04) and h_onto_yin == int(500.0 * 1.04 * 1.04)
    dot_target = build_player_actor(bundle, 9, 1, 1, level=60, artifacts=[])
    dot_target.artifacts.clear()
    b_w.actors.append(dot_target)
    b_w.by_id[dot_target.actor_id] = dot_target
    assert b_w.resolve_damage(yang_wood, dot_target, 100.0, battle_engine.MAGIC, Ctx(origin=Origin.PERIODIC)) == 106

    # 4. (3,1) 阳水·寒潮 (+3% 控命, 对受控 +5% 直伤) & (3,2) 阴水·澄心 (+4% 防御, +5% 抗控)
    b_wa, yang_water, yin_water = make_pair(3, 1, 3, 2)
    assert b_wa.effective_defense(yin_water) == int(yin_water.defense * 1.04)
    seal_spec = dataclasses.replace(b_wa.buffs[100200], chance=0.50)
    # 阳水(+300 bps) 打 白板 vs 打 阴水(-500 bps):0.53*0.8=0.424 vs 0.48*0.8=0.384
    b_wa.rng = SimpleNamespace(random=lambda: 0.40)
    assert b_wa.control_roll(yang_water, dot_target, seal_spec, Ctx(skill_id=10020, primary=dot_target.actor_id)) is True
    assert b_wa.control_roll(yang_water, yin_water, seal_spec, Ctx(skill_id=10020, primary=yin_water.actor_id)) is False
    dmg_free = b_wa.damage_before_crit(yang_water, dot_target, 100.0, yang_water.phys_atk, 1.0, battle_engine.PHYSICAL)
    b_wa.add_state(dot_target, b_wa.buffs[100200], yang_water, Ctx())
    dmg_ctrl = b_wa.damage_before_crit(yang_water, dot_target, 100.0, yang_water.phys_atk, 1.0, battle_engine.PHYSICAL)
    assert abs(dmg_ctrl / dmg_free - 1.05) < 1e-9

    # 5. (4,1) 阳火·燎原 (仅人物 +1% 速度, 前 3 回合 +4% 直伤) & (4,2) 阴火·余烬 (+3% 暴击, 半血下受直伤 -5%)
    yang_fire = build_player_actor(bundle, 1, 0, 4, level=60, wuxing_element=4, yinyang_stance=1)
    fire_pet = build_pet_actor(bundle, 2, 0, 1, 18, 60)
    yin_fire = build_player_actor(bundle, 3, 1, 4, level=60, wuxing_element=4, yinyang_stance=2)
    b_fi = Battle(bundle, [yang_fire, fire_pet], [yin_fire], random.Random(3), fixed({}), is_pvp=True, max_rounds=20)
    assert b_fi.effective_speed(yang_fire) == int(yang_fire.speed * 1.01)
    assert b_fi.effective_speed(fire_pet) == fire_pet.speed
    b_fi.round = 3
    d_r3 = b_fi.damage_before_crit(yang_fire, yin_fire, 100.0, yang_fire.phys_atk, 1.0, battle_engine.PHYSICAL)
    b_fi.round = 4
    d_r4 = b_fi.damage_before_crit(yang_fire, yin_fire, 100.0, yang_fire.phys_atk, 1.0, battle_engine.PHYSICAL)
    assert abs(d_r3 / d_r4 - 1.04) < 1e-9
    yin_fire.hp = yin_fire.max_hp // 2 - 1
    d_low = b_fi.damage_before_crit(yang_fire, yin_fire, 100.0, yang_fire.phys_atk, 1.0, battle_engine.PHYSICAL)
    assert abs(d_low / d_r4 - 0.95) < 1e-9

    # 6. (5,1) 阳土·裂岳 (+3% 物伤, 4% 物理无视防御) & (5,2) 阴土·镇岳 (开局 4% 护盾, 反震 +8%)
    b_ea, yang_earth, yin_earth = make_pair(5, 1, 5, 2)
    assert b_ea.opening_shield[yin_earth.actor_id] == yin_earth.max_hp * 4 // 100
    b_plain, p_a, p_b = make_pair(0, 0, 0, 0)
    assert b_ea.damage_before_crit(yang_earth, yin_earth, 100.0, yang_earth.phys_atk, 1.0, battle_engine.PHYSICAL) > (
        b_plain.damage_before_crit(p_a, p_b, 100.0, p_a.phys_atk, 1.0, battle_engine.PHYSICAL) * 1.03)
    b_ea.opening_shield.clear()
    b_ea.add_state(yin_earth, b_ea.buffs[160070], yin_earth, Ctx(skill_id=16007))  # 借势反震 20% + 阴土 8% = 28%
    b_ea.policy = fixed({1: ("attack", 0, 2), 2: ("defend", 0, 0)})
    b_ea.max_rounds = 1
    b_ea.run()
    hit = next(r for r in b_ea.damage_log if r.source_id == 1)
    back = next(r for r in b_ea.damage_log if r.source_id == 2)
    assert back.reflect and back.dealt == math.ceil(hit.dealt * 0.28)


def test_wuxing_affinity_cpp_python_uitext_sync() -> None:
    """静态对齐守卫:C++ wuxing_expansion_rules.h kAffinityStances == Python WUXING_STANCES == UiText_Game 304127..304136 数值。"""
    header_text = (REPO_ROOT / "cpp/libs/services/battle/constants/wuxing_expansion_rules.h").read_text(encoding="utf-8")
    elem_map = {"kElementMetal": 1, "kElementWood": 2, "kElementWater": 3, "kElementFire": 4, "kElementEarth": 5}
    stance_map = {"kStanceYang": 1, "kStanceYin": 2}
    col_keys = (
        ("physical_damage_bps", True),
        ("magic_damage_bps", True),
        ("shield_break_bps", True),
        ("round_mana_regen_pct", False),
        ("magic_taken_reduce_pct", False),
        ("heal_shield_pct", False),
        ("periodic_damage_pct", False),
        ("max_hp_pct", False),
        ("incoming_heal_shield_pct", False),
        ("control_hit_bps", True),
        ("vs_controlled_damage_pct", False),
        ("defense_pct", False),
        ("control_resist_pct", False),
        ("player_speed_pct", False),
        ("opening_3round_damage_pct", False),
        ("crit_pct", False),
        ("low_hp_taken_reduce_pct", False),
        ("physical_penetration_bps", True),
        ("opening_shield_pct", False),
        ("reflect_bonus_pct", False),
    )
    row_re = re.compile(
        r"\{(kElement(?:Metal|Wood|Water|Fire|Earth)),\s*(kStance(?:Yang|Yin)),\s*"
        + r"\s*".join(r"(\d+)u,?" for _ in range(20))
        + r"\}"
    )
    parsed_cpp: dict[tuple[int, int], dict[str, int]] = {}
    expected_pct_tokens: dict[int, list[str]] = {}
    for idx, m in enumerate(row_re.finditer(header_text)):
        key = (elem_map[m.group(1)], stance_map[m.group(2)])
        nums = [int(m.group(i + 3)) for i in range(20)]
        parsed_cpp[key] = {col_keys[i][0]: nums[i] for i in range(20) if nums[i] > 0}
        tokens: list[str] = []
        for i, val in enumerate(nums):
            if val <= 0:
                continue
            if col_keys[i][1]:
                tokens.append(f"{val // 100}%" if val % 100 == 0 else f"{val / 100:.1f}%")
            else:
                tokens.append(f"{val}%")
        expected_pct_tokens[304127 + idx] = tokens

    assert len(parsed_cpp) == 10, f"expected 10 kAffinityStances rows, got {len(parsed_cpp)}"
    assert parsed_cpp == battle_engine.WUXING_STANCES, f"C++ vs Python mismatch: {parsed_cpp} != {battle_engine.WUXING_STANCES}"

    wb = openpyxl.load_workbook(REPO_ROOT / "data/localization/UiText_Game.xlsx", read_only=True, data_only=True)
    try:
        ws = wb.active
        headers: list[str] = []
        found_texts: dict[int, tuple[str, str]] = {}
        for r_idx, row in enumerate(ws.iter_rows(values_only=True), start=1):
            if r_idx == 1:
                headers = [str(c or "").strip() for c in row]
                continue
            if not row or row[0] is None:
                continue
            try:
                tid = int(row[0])
            except (TypeError, ValueError):
                continue
            if 304127 <= tid <= 304136:
                zh = str(row[headers.index("zh_cn")] or "")
                en = str(row[headers.index("en")] or "")
                found_texts[tid] = (zh, en)
    finally:
        wb.close()

    assert set(found_texts.keys()) == set(range(304127, 304137))
    for tid, tokens in expected_pct_tokens.items():
        zh, en = found_texts[tid]
        for tok in tokens:
            assert tok in zh, f"UiText {tid} zh_cn={zh!r} missing {tok}"
            assert tok in en, f"UiText {tid} en={en!r} missing {tok}"


if __name__ == "__main__":
    # 按名字找全部 test_ 函数:原来手写名单,漏了三条也照样打印全部通过
    for name, test in list(globals().items()):
        if name.startswith("test_"):
            test()
    print("ALL BALANCE_SIM UNIT TESTS PASSED")
