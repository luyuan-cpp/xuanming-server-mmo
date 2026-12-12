"""Unit & C++ formula-parity tests for tools/balance_sim."""

from __future__ import annotations

from pathlib import Path
import random
import sys

if __package__ is None or __package__ == "":
    sys.path.insert(0, str(Path(__file__).resolve().parents[2]))
    from tools.balance_sim.combat_sim import (
        _add_dot,
        _detonate_dots,
        _extend_dots,
        allocate_weighted_points,
        build_dungeon_monsters,
        build_pet_actor,
        build_player_actor,
        class_skill_rank_limit,
        simulate_battle,
        v1_enhance_bonus_bps,
    )
    from tools.balance_sim.compliance_audit import audit_all_84_tables
    from tools.balance_sim.economy_sim import _battle_silver_payout
    from tools.balance_sim.xlsx_loader import load_all_tables
else:
    from .combat_sim import (
        _add_dot,
        _detonate_dots,
        _extend_dots,
        allocate_weighted_points,
        build_dungeon_monsters,
        build_pet_actor,
        build_player_actor,
        class_skill_rank_limit,
        simulate_battle,
        v1_enhance_bonus_bps,
    )
    from .compliance_audit import audit_all_84_tables
    from .economy_sim import _battle_silver_payout
    from .xlsx_loader import load_all_tables


def test_all_84_tables_load() -> None:
    bundle = load_all_tables()
    assert len(bundle.raw_sheets) == 84, f"Expected 84 xlsx files, got {len(bundle.raw_sheets)}"
    assert len(bundle.tables) == 84, f"Expected 84 exporter tables, got {len(bundle.tables)}"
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

    # Naked Class 1 (破军) Lv 1 exact C++ verification:
    # con: 500 + 50 + 4750*2.0*(1/425) = 572, str: 50 + 4250*1.25*(4/425) = 100
    p1 = build_player_actor(bundle, 1, 0, 1, level=1, with_equip=False)
    assert p1.max_hp == 572 and p1.phys_atk == 100 and p1.strength == 20
    p85_0 = build_player_actor(bundle, 1, 0, 1, level=85, enhance_level=0)
    p85_15 = build_player_actor(bundle, 1, 0, 1, level=85, enhance_level=15)
    assert p85_15.phys_atk > p85_0.phys_atk
    assert p85_15.speed == p85_0.speed, "V1 enhancement must never scale speed"

    # Pet parity
    pet = build_pet_actor(bundle, 2, 0, 1, pet_id=18, owner_level=30)
    assert pet.level == 30 and pet.max_hp > 1000 and pet.phys_atk > 0

    # Battle silver soft/hard cap
    g1, tot = _battle_silver_payout(29500, 1000, 30000, 0.20, 45000)
    assert g1 == 500 + 100 and tot == 30100
    g2, tot2 = _battle_silver_payout(44950, 1000, 30000, 0.20, 45000)
    assert g2 == 50 and tot2 == 45000


def test_deterministic_combat_and_boss_scale() -> None:
    bundle = load_all_tables()
    ms1, _ = build_dungeon_monsters(bundle, 101, party_size=1, ref_level=30)
    ms3, _ = build_dungeon_monsters(bundle, 101, party_size=3, ref_level=30)
    assert ms3[0].max_hp == ms1[0].max_hp * 3, "Boss Trial HP must scale linearly with party size"
    assert any(m.monster_table_id == 109 for m in ms3), "Support breaker 109 must spawn for party >= 2"

    r1 = simulate_battle(
        bundle,
        [build_player_actor(bundle, 1, 0, 1, 30, 6)],
        [build_player_actor(bundle, 2, 1, 2, 30, 6)],
        random.Random(99),
        is_pvp=True,
    )
    r2 = simulate_battle(
        bundle,
        [build_player_actor(bundle, 1, 0, 1, 30, 6)],
        [build_player_actor(bundle, 2, 1, 2, 30, 6)],
        random.Random(99),
        is_pvp=True,
    )
    assert r1 == r2


def test_periodic_damage_follows_engine_rules() -> None:
    """Same rules as modern_skill_test / skill_trigger_test: detonation gate, one tick each, shields ignored."""
    bundle = load_all_tables()
    skills, buffs = bundle.by_id("Skill"), bundle.by_id("Buff")

    def target_with(*kinds: int):
        target = build_player_actor(bundle, 1, 1, 1, level=30)
        target.shields = [{"cap": 10**6, "rounds": 2, "filter": 0}]
        for kind in kinds:
            _add_dot(target, {"kind": kind, "key": kind, "dmg": 100, "rounds": 3, "extended": False})
        return target

    # 10031 needs Poison AND Burn; 16006 detonates whichever is present.
    for skill_id, expected_ticks in ((10031, (0, 0, 0, 2)), (16006, (0, 1, 1, 2))):
        detonators = [buffs[b] for b in skills[skill_id]["effect"] if buffs.get(b, {}).get("battle_op") == 14]
        for kinds, ticks in zip(((), (7,), (8,), (7, 8)), expected_ticks):
            target = target_with(*kinds)
            hp = target.hp
            for brow in detonators:
                _detonate_dots(target, target, brow, 0, buffs)
            assert hp - target.hp == 100 * ticks, (skill_id, kinds)
            assert sum(d["rounds"] for d in target.dots) == 3 * len(kinds) - ticks, (skill_id, kinds)

    # Extension works once per instance and survives a refresh; a weaker poison never replaces a stronger one.
    target = target_with(7)
    for _ in range(2):
        _extend_dots(target, buffs[100290])
    assert target.dots[0]["rounds"] == 4
    _add_dot(target, {"kind": 7, "key": 7, "dmg": 99, "rounds": 3, "extended": False})
    assert (target.dots[0]["dmg"], target.dots[0]["rounds"]) == (100, 4)
    _add_dot(target, {"kind": 7, "key": 7, "dmg": 101, "rounds": 3, "extended": False})
    _extend_dots(target, buffs[100290])
    assert len(target.dots) == 1 and (target.dots[0]["dmg"], target.dots[0]["rounds"]) == (101, 3)


def test_compliance_audit_detects_known_anomalies() -> None:
    bundle = load_all_tables()
    report = audit_all_84_tables(bundle)
    assert report["verdict_counts"]["total_tables"] == 84
    tables_flagged = {(f["table"], f["category"]) for f in report["findings"]}
    assert ("SpiritShopGoods", "ZERO_P2W_LIMIT_BYPASS") in tables_flagged
    assert ("Reward", "PLACEHOLDER_DATA") in tables_flagged
    assert ("Class", "PLACEHOLDER_DATA") in tables_flagged
    assert ("Monster", "CURVE_REGRESSION") in tables_flagged
    assert ("GuildDonate", "ANTI_CHORE_NAMING") in tables_flagged


if __name__ == "__main__":
    test_all_84_tables_load()
    test_cpp_formula_parity()
    test_deterministic_combat_and_boss_scale()
    test_periodic_damage_follows_engine_rules()
    test_compliance_audit_detects_known_anomalies()
    print("ALL BALANCE_SIM UNIT TESTS PASSED")
