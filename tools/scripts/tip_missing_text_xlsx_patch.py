#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""清理 Tip.xlsx 里 61 个没有中文文案的码：还在用的补文案，没人用的退役（2026-12-11）。

导表器对 B 列为空的码只告警「no Chinese text」(main 81189e208 的 exporter-tests 报 61 个)，这些码到了
客户端只能显示裸编号或客户端自己的兜底文案。逐个查过四个仓的产生方之后分三类处理，理由见
docs/design/tip-code-axis.md §2.11：

1. TEXTS：有产生方的 31 个码补中文文案，并在 TipText.xlsx 补英文(原来 626 个码都有英文，补完继续全覆盖)。
2. RETIRED：30 个码整行删掉，号留在 tip_enum_ids.json 里当墓碑，永不复用(§2.3)。27 个没有任何产生方
   (2027 另是 2029 的错拼重复；2022 只剩一条走不到的分支，已一起删掉)；另外 3 个有产生方，但名字说的
   不是实际发生的事，产生方改发别的码：
     2020 LoginDataSerializeFailed → LoginCreatePlayerBusy / LoginAccountDeletionBusy / 2029
     3022 CheckEnterSceneCreator   → 3007(只有 Python 版单机模式发过)
     6006 BagItemNotStacked        → 6014 BagInsufficientBagSpace
3. NEW：新码接在各自组的末尾，号由导表器发(脚本不写号)。

2026-12-18 追加两个 NEW：login 的 Login 有两处拒绝原先回 2015 LoginUnknownError(fault=1)，每来一次都记成服务端故障、
打告警，可这两处都是客户端那一侧的事，按 §2.9 的判定原则不算故障。改发两个不标 fault 的专用码：
     LegacyGateLoginEnabled 关掉以后，gate 上的口令 / 第三方凭据首认证 → LoginLegacyGateLoginDisabled
     这条连接的 gate 票据是发给别的账号的                         → LoginGateTicketAccountMismatch

写之前逐个对 state 核对号，对不上就中止(表被别人改过，按名字写可能写错行)；B 列已有别的文案也中止，不覆盖。
先写同目录的临时文件并落盘，核对原表在载入后没被别的窗口改过，再原子替换(data/AGENTS.md)；写完读回逐格比对。
幂等：已是目标内容就只报告、不改文件。

用法(仓库根目录)：python tools/scripts/tip_missing_text_xlsx_patch.py [--dry-run]
之后照常导表(dev.bat gen)。C++ / Go / 客户端的代码已经引用 NEW 里的码名，必须先导表再编译；
客户端照 docs/rules/proto-and-tables.md 第 2 节重新生成。
"""

from __future__ import annotations

import argparse
import json
from pathlib import Path

import openpyxl
from xlsx_atomic_save import file_digest, save_unless_changed

REPO_ROOT = Path(__file__).resolve().parents[2]
TIP_XLSX = REPO_ROOT / "data" / "tip" / "Tip.xlsx"
TIP_TEXT_XLSX = REPO_ROOT / "data" / "localization" / "TipText.xlsx"
TIP_STATE = REPO_ROOT / "tools" / "data_table_exporter" / "state" / "mapping" / "tip_enum_ids" / "tip_enum_ids.json"
# 与 enum_gen._TIP_DATA_BEGIN_ROW 一致：第 1 行表头，2~17 行元数据与留白。
TIP_BEGIN_ROW = 18
# TipText.xlsx 第 1 行表头、第 2 行说明。
TIP_TEXT_BEGIN_ROW = 3

# (号, 码名, 中文文案, 英文文案)
TEXTS: list[tuple[int, str, str, str]] = [
    # login_error
    (2017, "LoginBeKickByAnOtherAccount", "账号已在别处登录，当前连接已断开",
     "Your account logged in elsewhere. This connection has been closed."),
    (2018, "LoginSessionIdNotFound", "连接已失效，请重新登录", "Connection expired. Please log in again."),
    (2021, "LoginRedisError", "服务器繁忙，请稍后重试", "Server is busy. Please try again later."),
    (2023, "LoginRedisSetFailed", "服务器繁忙，请稍后重试", "Server is busy. Please try again later."),
    (2024, "TooManyDevices", "该账号同时登录的设备数已达上限，请先在其他设备上退出",
     "This account is logged in on too many devices. Please log out on another device first."),
    (2028, "LoginSessionNotFound", "登录状态已失效，请重新登录", "Login session expired. Please log in again."),
    (2029, "LoginAccountDataLoadFailed", "账号数据加载失败，请稍后重试", "Failed to load account data. Please try again later."),
    # scene_error
    (3005, "EnterSceneParamError", "目标场景无效，无法进入", "Invalid target scene. Unable to enter."),
    (3006, "EnterSceneSceneFull", "该线路人数已满，请选择其他线路", "This channel is full. Please select another channel."),
    (3007, "EnterSceneSceneNotFound", "目标地图不存在或未开放", "Target map does not exist or is not open."),
    (3008, "EnterSceneYouInCurrentScene", "你已在该场景中", "You are already in this scene."),
    (3014, "EnterSceneChangingScene", "正在切换场景，请稍候再试", "Scene change in progress. Please wait a moment and try again."),
    (3023, "EnterSceneFailed", "进入场景失败，请稍后再试", "Failed to enter the scene. Please try again later."),
    # mission_error
    (5000, "MissionTypeAlreadyExists", "已有同类型任务在进行中，请先完成",
     "A quest of the same type is already in progress. Please complete it first."),
    (5001, "MissionAlreadyCompleted", "该任务已完成", "This quest is already completed."),
    (5002, "MissionIdNotInRewardList", "任务尚未完成，暂时不能领取奖励", "Quest is not completed yet. Rewards cannot be claimed."),
    (5004, "MissionIdRepeated", "已接取该任务", "Quest already accepted."),
    # bag_error
    (6000, "BagDeleteItemFindGuid", "背包里没有这件物品，请刷新后再试", "Item not found in your bag. Refresh and try again."),
    (6001, "BagDeleteItemAlreadyHasGuid", "这件物品已在背包中，请刷新后再试", "This item is already in your bag. Refresh and try again."),
    (6003, "BagAddItemInvalidGuid", "物品数据异常，请稍后重试", "Invalid item data. Please try again later."),
    (6004, "BagAddItemInvalidParam", "该物品不能放入这个背包", "This item cannot be placed in this bag."),
    (6005, "BagAddItemBagFull", "背包已满", "Bag is full."),
    (6007, "BagInsufficientItems", "物品数量不足", "Insufficient item quantity."),
    (6008, "BagDelItemPos", "该位置没有物品，请刷新后再试", "No item in this slot. Refresh and try again."),
    (6009, "BagDelItemConfig", "物品信息已变化，请刷新后再试", "Item information has changed. Refresh and try again."),
    (6010, "BagDelItemGuid", "物品信息已变化，请刷新后再试", "Item information has changed. Refresh and try again."),
    (6011, "BagDelItemFindItem", "背包里没有这件物品，请刷新后再试", "Item not found in your bag. Refresh and try again."),
    (6012, "BagDelItemSize", "物品数量无效", "Invalid item quantity."),
    (6013, "BagItemDeletionSizeMismatch", "物品数量不符，请刷新后再试", "Item quantity does not match. Refresh and try again."),
    (6014, "BagInsufficientBagSpace", "背包空间不足，放不下这些物品", "Not enough bag space for these items."),
    # cross_server_error
    (13000, "SceneTransferInProgress", "上一次传送仍在处理中，请稍后再试",
     "Your previous teleport is still being processed. Please try again later."),
]

# (组名, 码名, 中文文案, fault, 英文文案)
NEW: list[tuple[str, str, str, int | None, str]] = [
    ("login_error", "LoginCreatePlayerBusy", "服务器繁忙，暂时无法创建角色，请稍后重试", 1,
     "Server is busy and cannot create characters right now. Please try again later."),
    ("login_error", "LoginAccountDeletionBusy", "服务器繁忙，申请或撤销注销未能完成，请稍后重试", 1,
     "Server is busy. Your account deletion or cancellation request was not completed. Please try again later."),
    ("scene_error", "SceneChannelUnavailable", "该线路暂不可进入，请选择其他线路", None,
     "This channel is currently unavailable. Please select another channel."),
    ("scene_error", "SceneChannelSwitchCooldown", "切线冷却中，请稍后再试", None,
     "Channel switch on cooldown. Please try again later."),
    # 2026-12-18
    ("login_error", "LoginLegacyGateLoginDisabled", "当前客户端的登录方式已停用，请更新客户端", None,
     "This client's login method is no longer supported. Please update the client."),
    ("login_error", "LoginGateTicketAccountMismatch", "连接凭证与当前账号不符，请重新登录", None,
     "This connection's ticket does not match the account. Please log in again."),
]

# (号, 码名)：删掉这一行，号在 state 里留作墓碑。
RETIRED: list[tuple[int, str]] = [
    (2013, "LoginCreateConnectionAccountEmpty"),
    (2014, "LoginEnterGameConnectionAccountEmpty"),
    (2016, "LoginSessionDisconnect"),
    (2019, "LoginFsmFailed"),
    (2020, "LoginDataSerializeFailed"),
    (2022, "LoginDataParseFailed"),
    (2025, "LoginFSMLoadFailed"),
    (2026, "LoginFSMEventFailed"),
    (2027, "LoginAccountDataLoadFaile"),
    (2030, "LoginFsmInvalidEvent"),
    (2031, "LoginTimeout"),
    (3001, "EnterSceneNotFull"),
    (3009, "EnterSceneEnterCrossRoomScene"),
    (3010, "EnterSceneGsInfoNull"),
    (3011, "EnterSceneGsFull"),
    (3012, "EnterSceneYourSceneIsNull"),
    (3013, "EnterSceneChangeSceneOffLine"),
    (3015, "EnterSceneChangingGs"),
    (3016, "ChangeScenePlayerQueueNotFound"),
    (3017, "ChangeScenePlayerQueueFull"),
    (3018, "ChangeScenePlayerQueueComponentGsNull"),
    (3019, "ChangeScenePlayerQueueComponentEmpty"),
    (3020, "ChangeSceneEnQueueNotSameGs"),
    (3021, "InvalidEnterSceneParameters"),
    (3022, "CheckEnterSceneCreator"),
    (5003, "PlayerMissionComponentNotFound"),
    (5005, "ConditionIdOutOfRange"),
    (5006, "MissionNotInProgress"),
    (6002, "BagAddItemHasNotBaseComponent"),
    (6006, "BagItemNotStacked"),
]


def text_of(value) -> str:
    return str(value).strip() if value is not None else ""


def is_group_header(value) -> bool:
    return text_of(value).startswith("//")


def code_rows(ws, begin_row: int) -> dict[str, int]:
    """码名 → 行号。组头与注释行(以 // 开头)不是码。"""
    out: dict[str, int] = {}
    for row in range(begin_row, ws.max_row + 1):
        name = text_of(ws.cell(row, 1).value)
        if name and not name.startswith("//"):
            if name in out:
                raise SystemExit(f"code name {name} appears twice (rows {out[name]} and {row}); fix the table first")
            out[name] = row
    return out


def group_end(ws, group: str) -> int:
    """这一组最后一个码的下一行：新码插在这里。"""
    header = next((r for r in range(TIP_BEGIN_ROW, ws.max_row + 1)
                   if text_of(ws.cell(r, 1).value).startswith(f"//{group} ")), None)
    if header is None:
        raise SystemExit(f"Tip.xlsx: group {group} not found")
    row = header + 1
    while row <= ws.max_row and text_of(ws.cell(row, 1).value) and not is_group_header(ws.cell(row, 1).value):
        row += 1
    return row


def snapshot(ws) -> list[tuple]:
    rows = [tuple(ws.cell(r, c).value for c in range(1, ws.max_column + 1)) for r in range(1, ws.max_row + 1)]
    # 只带格式的空行算不算进 max_row，保存前后可能不同；比内容，不比尾部空行。
    while rows and all(v is None for v in rows[-1]):
        rows.pop()
    return rows


def state_ids() -> dict[str, int]:
    groups = json.loads(TIP_STATE.read_text(encoding="utf-8"))["groups"]
    return {name: int(code) for g in groups.values() for name, code in g["ids"].items()}


def save_and_verify(wb, ws, path: Path, loaded: str) -> None:
    expected = snapshot(ws)
    save_unless_changed(wb, path, loaded)
    if snapshot(openpyxl.load_workbook(path).worksheets[0]) != expected:
        raise SystemExit(f"{path.name}: read-back differs from the intended edit; restore the file from git and investigate")


def patch_tip(dry_run: bool) -> None:
    ids = state_ids()
    for code, name in [(c, n) for c, n, _, _ in TEXTS] + RETIRED:
        if ids.get(name) != code:
            raise SystemExit(f"tip state maps {name} to {ids.get(name)}, expected {code}; the table moved on, recheck before patching")

    loaded = file_digest(TIP_XLSX)
    wb = openpyxl.load_workbook(TIP_XLSX)
    ws = wb.worksheets[0]
    rows = code_rows(ws, TIP_BEGIN_ROW)

    fill = []
    for code, name, text, _ in TEXTS:
        if name not in rows:
            raise SystemExit(f"Tip.xlsx: code {name}({code}) not found; refusing to guess")
        current = text_of(ws.cell(rows[name], 2).value)
        if not current:
            fill.append((rows[name], text))
        elif current != text:
            raise SystemExit(f"Tip.xlsx: {name}({code}) already has text {current!r}; refusing to overwrite")
    add = []
    for group, name, text, fault, en in NEW:
        if name not in rows:
            add.append((group, name, text, fault))
        elif (text_of(ws.cell(rows[name], 2).value), ws.cell(rows[name], 3).value) != (text, fault):
            raise SystemExit(f"Tip.xlsx: {name} already exists with different content; refusing to overwrite")
    retire = sorted((rows[name] for _, name in RETIRED if name in rows), reverse=True)

    if not (fill or add or retire):
        print("[ALREADY CURRENT] Tip.xlsx")
        return
    print(f"Tip.xlsx: {len(fill)} texts to fill, {len(retire)} codes to retire, {len(add)} codes to add")
    if dry_run:
        return
    for row, text in fill:
        ws.cell(row, 2).value = text
    for row in retire:
        ws.delete_rows(row)
    for group, name, text, fault in add:
        row = group_end(ws, group)
        ws.insert_rows(row)
        for column, value in enumerate((name, text, fault), start=1):
            ws.cell(row, column).value = value

    after = code_rows(ws, TIP_BEGIN_ROW)
    if set(after) != (set(rows) | {n for _, n, _, _ in add}) - {n for _, n in RETIRED}:
        raise SystemExit("Tip.xlsx: the code set after patching is not the intended one; nothing was written")
    empty = [name for name, row in after.items() if not text_of(ws.cell(row, 2).value)]
    if empty:
        raise SystemExit(f"Tip.xlsx: codes still without Chinese text: {empty}; nothing was written")
    save_and_verify(wb, ws, TIP_XLSX, loaded)
    print(f"[OK] Tip.xlsx: {len(after)} codes")


def patch_tip_text(dry_run: bool) -> None:
    loaded = file_digest(TIP_TEXT_XLSX)
    wb = openpyxl.load_workbook(TIP_TEXT_XLSX)
    ws = wb.worksheets[0]
    if [text_of(ws.cell(1, c).value) for c in (1, 2, 3)] != ["tip_name", "en", "comment"]:
        raise SystemExit("TipText.xlsx: unexpected header row")
    rows = code_rows(ws, TIP_TEXT_BEGIN_ROW)
    add = []
    for name, zh, en in [(n, zh, en) for _, n, zh, en in TEXTS] + [(n, zh, en) for _, n, zh, _, en in NEW]:
        if name not in rows:
            add.append((name, en, zh))
        elif text_of(ws.cell(rows[name], 2).value) != en:
            raise SystemExit(f"TipText.xlsx: {name} already has a different translation; refusing to overwrite")
    if not add:
        print("[ALREADY CURRENT] TipText.xlsx")
        return
    print(f"TipText.xlsx: {len(add)} translations to append")
    if dry_run:
        return
    row = max(rows.values()) + 1
    for offset, values in enumerate(add):
        for column, value in enumerate(values, start=1):
            ws.cell(row + offset, column).value = value
    save_and_verify(wb, ws, TIP_TEXT_XLSX, loaded)
    print(f"[OK] TipText.xlsx: {len(rows) + len(add)} translations")


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument("--dry-run", action="store_true")
    args = parser.parse_args()
    patch_tip(args.dry_run)
    patch_tip_text(args.dry_run)


if __name__ == "__main__":
    main()
