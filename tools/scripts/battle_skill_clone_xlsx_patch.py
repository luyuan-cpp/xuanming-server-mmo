#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""万法同源 · 技能克隆（V1）配表幂等增量补丁脚本。

改动目标（docs/planning/battle-skill-clone-mode-v1.md）：
1. data/Skill.xlsx：末尾追加 clone_pool_mask 列（bit0=1 综合克隆池，bit1=2 极限单技克隆池）。
2. data/Dungeon.xlsx：末尾追加 116（镜像百法）/ 117（暗弈共池）/ 118（万法归一）。
3. data/PlayMode.xlsx：末尾追加 302 / 303 / 304（match_mode=13，冷启动 allowed_team_sizes=[1,3]，team_size_max=5）。
"""

from __future__ import annotations

from pathlib import Path
import openpyxl
from xlsx_atomic_save import file_digest, save_unless_changed

REPO_ROOT = Path(__file__).resolve().parents[2]
DATA_DIR = REPO_ROOT / "data"

EXCLUDED_CLONE_SKILL_IDS = {
    10015,  # 太虚澄心：克隆模式默认赠送保底回蓝，无需占用投票位
    10041,  # 玄镜映法：完全镜像技能池下复制对手技能无意义
}

EXTRA_SINGLE_SKILL_IDS = {
    10029,  # 蔓毒术：虽 action_tags=16，但具备持续毒伤可独立击杀
}

DUNGEON_ROWS = [
    # (id, scene_id, max_team_size, time_limit, m1, m2, m3, allow_pet_capture, boss_trial_kind, difficulty, round_limit)
    (116, 17, 5, 720, None, None, None, 0, 15, 0, 16),  # 镜像百法（全场共投 4 招）
    (117, 17, 5, 720, None, None, None, 0, 16, 0, 16),  # 暗弈共池（双边暗投 2+2）
    (118, 17, 5, 720, None, None, None, 0, 17, 0, 12),  # 万法归一（单技能极限克隆）
]

PLAYMODE_ROWS = [
    # (id, match_mode, battle_config_id, enabled, s1, s2, s3, s4, s5, team_size_max)
    (302, 13, 116, True, 1, 3, None, None, None, 5),
    (303, 13, 117, True, 1, 3, None, None, None, 5),
    (304, 13, 118, True, 1, 3, None, None, None, 5),
]


def find_or_append_column(ws, col_name: str, comment_text: str) -> tuple[int, bool]:
    headers = {
        str(ws.cell(1, c).value).strip(): c
        for c in range(1, ws.max_column + 1)
        if ws.cell(1, c).value is not None
    }
    if col_name in headers:
        return headers[col_name], False
    col_idx = ws.max_column + 1
    ws.cell(1, col_idx, col_name)
    ws.cell(5, col_idx, comment_text)
    return col_idx, True


def header_map(ws) -> dict[str, int]:
    return {
        str(ws.cell(1, c).value).strip(): c
        for c in range(1, ws.max_column + 1)
        if ws.cell(1, c).value is not None
    }


def as_int(val) -> int:
    if val is None or val == "":
        return 0
    return int(val)


def patch_skill_xlsx() -> None:
    path = DATA_DIR / "Skill.xlsx"
    loaded_digest = file_digest(path)
    wb = openpyxl.load_workbook(path)
    ws = wb.active
    col_idx, created = find_or_append_column(
        ws,
        "clone_pool_mask",
        "技能克隆池位图：0不入池，bit0(1)综合克隆池(镜像百法/暗弈共池)，bit1(2)极限单技池(万法归一)",
    )
    h = header_map(ws)
    col_bm = h["battle_model"]
    col_cm = h["caster_mask"]
    col_ak = h["ability_kind"]
    col_tags = h["action_tags"]
    col_mu = h["max_battle_uses"]
    col_hc = h["health_cost_mode"]

    updated = 0
    general_count = 0
    single_count = 0
    for row_idx in range(6, ws.max_row + 1):
        raw_id = ws.cell(row_idx, 1).value
        if raw_id is None or raw_id == "":
            continue
        sid = int(raw_id)
        bm = as_int(ws.cell(row_idx, col_bm).value)
        cm = as_int(ws.cell(row_idx, col_cm).value)
        ak = as_int(ws.cell(row_idx, col_ak).value)
        tags = as_int(ws.cell(row_idx, col_tags).value)
        mu = as_int(ws.cell(row_idx, col_mu).value)
        hc = as_int(ws.cell(row_idx, col_hc).value)

        mask = 0
        if (
            bm == 1
            and ak == 1
            and (cm & 1) != 0
            and mu == 0
            and hc == 0
            and sid not in EXCLUDED_CLONE_SKILL_IDS
        ):
            mask |= 1
            general_count += 1
            if (tags & 3) != 0 or sid in EXTRA_SINGLE_SKILL_IDS:
                mask |= 2
                single_count += 1

        cur = ws.cell(row_idx, col_idx).value
        if mask != 0:
            if cur != mask:
                ws.cell(row_idx, col_idx, mask)
                updated += 1
        elif cur not in (None, "", 0):
            ws.cell(row_idx, col_idx, 0)
            updated += 1

    if general_count < 50 or single_count < 20:
        raise RuntimeError(
            f"Unexpected clone skill counts: general={general_count}, single={single_count}"
        )
    if created or updated > 0:
        save_unless_changed(wb, path, loaded_digest)
        print(
            f"[DONE] Skill.xlsx: col={col_idx}, created={created}, updated={updated}, "
            f"general={general_count}, single={single_count}"
        )
    else:
        print(f"[ALREADY CURRENT] Skill.xlsx: general={general_count}, single={single_count}")


def upsert_rows_by_id(filename: str, rows_to_upsert: list[tuple]) -> None:
    path = DATA_DIR / filename
    loaded_digest = file_digest(path)
    wb = openpyxl.load_workbook(path)
    ws = wb.active
    existing_row_by_id: dict[int, int] = {}
    for row_idx in range(6, ws.max_row + 1):
        raw_id = ws.cell(row_idx, 1).value
        if raw_id is not None and raw_id != "":
            existing_row_by_id[int(raw_id)] = row_idx

    changed = False
    for row_vals in rows_to_upsert:
        rid = int(row_vals[0])
        if rid in existing_row_by_id:
            target_row = existing_row_by_id[rid]
        else:
            target_row = ws.max_row + 1
            changed = True
        for col_offset, val in enumerate(row_vals, start=1):
            if ws.cell(target_row, col_offset).value != val:
                ws.cell(target_row, col_offset, val)
                changed = True

    if changed:
        save_unless_changed(wb, path, loaded_digest)
        print(f"[DONE] {filename}: upserted ids {[r[0] for r in rows_to_upsert]}")
    else:
        print(f"[ALREADY CURRENT] {filename}")


def main() -> None:
    patch_skill_xlsx()
    upsert_rows_by_id("Dungeon.xlsx", DUNGEON_ROWS)
    upsert_rows_by_id("PlayMode.xlsx", PLAYMODE_ROWS)


if __name__ == "__main__":
    main()
