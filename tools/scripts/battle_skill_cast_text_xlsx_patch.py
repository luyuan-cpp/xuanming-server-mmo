#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""战斗技能面板禁用原因与预告短字角标的 UiText 补丁（docs/design/battle-skill-cast-verdict.md，2026-12-09）。

1. UiText_Ui.xlsx 追加 UI_BATTLE_0515..0522：服务端 skill_block_reasons 里还没有文案的几种禁用原因，
   以及护卫单位头顶的「护卫」短字。原因码到文案的对应写在客户端 UI/Ugui/Battle/BattleSkillPanelLogic.cs。
2. UiText_Game.xlsx 追加 GAME_CORELOOP_0393..0402：首领预告目标头顶的两字短标（重劈、回春……），
   对应写在客户端 Game/CoreLoop/CoreGameplayLoopModels.cs 的 TelegraphShortLabel。

按 const_name 定位：已是目标文案就跳过（幂等）；常量或 ID 已被别的文案占用、或与永久 ID 台账冲突，报错退出，不覆盖。
写法同 trade_status_text_xlsx_patch.py：从磁盘载入 → 改 → 保存 → 读回核对。

用法（仓库根目录）：python tools/scripts/battle_skill_cast_text_xlsx_patch.py [--dry-run]
之后照常导表，客户端 UiTextIds 与多语言包随之更新。
"""

from __future__ import annotations

import argparse
import json
import sys
from pathlib import Path

try:
    import openpyxl
except ImportError as exc:  # pragma: no cover
    sys.exit(f"openpyxl is required: {exc}")
from xlsx_atomic_save import file_digest, save_unless_changed

REPO_ROOT = Path(__file__).resolve().parents[2]
LOC_DIR = REPO_ROOT / "data" / "localization"
LEDGER = REPO_ROOT / "tools" / "data_table_exporter" / "state" / "localization" / "uitext_ids.json"

# 文件 -> (模块, [(id, const_name, zh_cn, en, 客户端源文件)])，行尾注释是对应的服务端码 / 预告 intent_kind。
ADDITIONS: dict[str, tuple[str, list[tuple[int, str, str, str, str]]]] = {
    "UiText_Ui.xlsx": ("Ui_Battle", [
        (405349, "UI_BATTLE_0515", "被沉默不可施放", "Silenced", "UI/Ugui/Battle/BattleSkillPanelLogic.cs"),  # SILENCED
        (405350, "UI_BATTLE_0516", "气血不足", "Low HP", "UI/Ugui/Battle/BattleSkillPanelLogic.cs"),  # HEALTH
        (405351, "UI_BATTLE_0517", "本场次数已用完", "No Uses Left", "UI/Ugui/Battle/BattleSkillPanelLogic.cs"),  # USES_EXHAUSTED
        (405352, "UI_BATTLE_0518", "蓄力中", "Charging", "UI/Ugui/Battle/BattleSkillPanelLogic.cs"),  # CHARGING
        (405353, "UI_BATTLE_0519", "切磋禁控", "Rule-Locked", "UI/Ugui/Battle/BattleSkillPanelLogic.cs"),  # DUEL_RULE_NO_CONTROL
        (405354, "UI_BATTLE_0520", "无可选目标", "No Target", "UI/Ugui/Battle/BattleSkillPanelLogic.cs"),  # NO_TARGET
        (405355, "UI_BATTLE_0521", "当前不可施放", "Unavailable", "UI/Ugui/Battle/BattleSkillPanelLogic.cs"),  # UNAVAILABLE / 未知码
        (405356, "UI_BATTLE_0522", "护卫", "Guard", "UI/Ugui/Battle/BattleUnitView.cs"),  # protected_guard_actor_id
    ]),
    "UiText_Game.xlsx": ("Game_CoreLoop", [
        (303931, "GAME_CORELOOP_0393", "重劈", "Cleave", "Game/CoreLoop/CoreGameplayLoopModels.cs"),  # 1 慢动作重劈
        (303932, "GAME_CORELOOP_0394", "回春", "Heal", "Game/CoreLoop/CoreGameplayLoopModels.cs"),  # 2 回春治疗
        (303933, "GAME_CORELOOP_0395", "物防", "P.Ward", "Game/CoreLoop/CoreGameplayLoopModels.cs"),  # 3 物防护势
        (303934, "GAME_CORELOOP_0396", "法防", "M.Ward", "Game/CoreLoop/CoreGameplayLoopModels.cs"),  # 4 法防护势
        (303935, "GAME_CORELOOP_0397", "蓄盾", "Barrier", "Game/CoreLoop/CoreGameplayLoopModels.cs"),  # 5 灵障蓄盾
        (303936, "GAME_CORELOOP_0398", "封灵", "Seal", "Game/CoreLoop/CoreGameplayLoopModels.cs"),  # 6 玄毒封灵
        (303937, "GAME_CORELOOP_0399", "法击", "Spell", "Game/CoreLoop/CoreGameplayLoopModels.cs"),  # 7 灵障法术重击
        (303938, "GAME_CORELOOP_0400", "群毒", "Venom", "Game/CoreLoop/CoreGameplayLoopModels.cs"),  # 8 玄毒群体冲击
        (303939, "GAME_CORELOOP_0401", "重击", "Smash", "Game/CoreLoop/CoreGameplayLoopModels.cs"),  # 9 春禧重击
        (303940, "GAME_CORELOOP_0402", "强袭", "Gust", "Game/CoreLoop/CoreGameplayLoopModels.cs"),  # 10 风眼强袭
    ]),
}


def header_index(ws, filename: str) -> dict[str, int]:
    cols = {}
    for c in range(1, ws.max_column + 1):
        v = ws.cell(1, c).value
        if isinstance(v, str) and v.strip():
            cols[v.strip()] = c
    for need in ("id", "const_name", "module", "zh_cn", "en", "comment"):
        if need not in cols:
            sys.exit(f"{filename}: header column {need} not found")
    return cols


def patch_file(filename: str, module: str, rows: list[tuple[int, str, str, str, str]],
               ledger: dict[str, str], dry_run: bool) -> None:
    path = LOC_DIR / filename
    loaded_digest = file_digest(path)
    wb = openpyxl.load_workbook(path)
    ws = wb.worksheets[0]
    cols = header_index(ws, path.name)
    by_name: dict[str, int] = {}
    by_id: dict[int, int] = {}
    for r in range(3, ws.max_row + 1):
        rid = ws.cell(r, cols["id"]).value
        name = ws.cell(r, cols["const_name"]).value
        if isinstance(rid, int):
            by_id[rid] = r
        if isinstance(name, str) and name.strip():
            by_name[name.strip()] = r
    ledger_by_name = {v: k for k, v in ledger.items()}

    added = []
    for text_id, name, zh, en, source in rows:
        r = by_name.get(name)
        if r is not None:
            got = (ws.cell(r, cols["id"]).value, ws.cell(r, cols["zh_cn"]).value, ws.cell(r, cols["en"]).value)
            if got != (text_id, zh, en):
                sys.exit(f"{path.name}: {name} already exists as {got!r}; refusing to overwrite")
            continue
        if text_id in by_id:
            sys.exit(f"{path.name}: id {text_id} already taken at row {by_id[text_id]}")
        if ledger.get(str(text_id), name) != name or ledger_by_name.get(name, str(text_id)) != str(text_id):
            sys.exit(f"{path.name}: id {text_id} / {name} conflicts with the permanent id ledger {LEDGER.name}")
        r = ws.max_row + 1
        for key, value in (("id", text_id), ("const_name", name), ("module", module), ("zh_cn", zh), ("en", en), ("comment", source)):
            ws.cell(r, cols[key]).value = value
        by_name[name] = r
        by_id[text_id] = r
        added.append(name)

    if not added:
        print(f"{path.name}: texts already present")
        return
    if dry_run:
        print(f"{path.name}: would add {added}")
        return
    save_unless_changed(wb, path, loaded_digest)

    check = {}
    for row in openpyxl.load_workbook(path, read_only=True).worksheets[0].iter_rows(min_row=3, values_only=True):
        check[row[cols["const_name"] - 1]] = (row[cols["id"] - 1], row[cols["zh_cn"] - 1], row[cols["en"] - 1])
    for text_id, name, zh, en, _ in rows:
        if check.get(name) != (text_id, zh, en):
            sys.exit(f"{path.name}: read-back mismatch for {name}: {check.get(name)!r}")
    print(f"{path.name}: added {added}")


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument("--dry-run", action="store_true")
    args = parser.parse_args()
    ledger = json.loads(LEDGER.read_text(encoding="utf-8"))["ids"]
    for filename, (module, rows) in ADDITIONS.items():
        patch_file(filename, module, rows, ledger, args.dry_run)


if __name__ == "__main__":
    main()
