#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""聚宝斋交易状态文案的 UiText 补丁（docs/design/jubaozhai-rmb-consignment-plan.md §3.13，2026-12-09）。

服务端下发的这几种状态都是机器码，客户端按码查本地化表显示，未知码显示「处理中」，不显示原码：
人民币寄售的 state / phase、提现单的 state、材料市场挂单与竞拍拍品的 state（合同阶段名）。
1. UiText_Game.xlsx 追加 GAME_JUBAOZHAI_0225..0248 共 24 条状态文案。
   码到文案的对应写在客户端 Game/Jubaozhai/EconomyTradeModels.cs 的 TradeStatusText。
2. UiText_Ui.xlsx 的 UI_JUBAOZHAI_0031 去掉第三个占位符：原先拼「phase / state」两个原码，改为一条本地化状态。

按 const_name 定位：已是目标文案就跳过（幂等）；常量或 ID 已被别的文案占用、或旧文案被人改过，报错退出，不覆盖。
写法同 guild_war_reward_text_xlsx_patch.py：从磁盘载入 → 改 → 保存 → 读回核对。
多个窗口会同时写这两张表，整表写回会抹掉别人的改动：保存前核对文件在载入后没被改过（同 mail_xlsx_patch.py），改过就中止、什么都不写，重跑即可。
patch_additions 也给 jubaozhai_pay_launch_text_xlsx_patch.py 用，patch_updates 也给 guild_war_text_wording_xlsx_patch.py 用。

用法（仓库根目录）：python tools/scripts/trade_status_text_xlsx_patch.py [--dry-run]
之后照常导表，客户端 UiTextIds 与多语言包随之更新。
"""

from __future__ import annotations

import argparse
import hashlib
import json
import os
import sys
from pathlib import Path

try:
    import openpyxl
except ImportError as exc:  # pragma: no cover
    sys.exit(f"openpyxl is required: {exc}")

REPO_ROOT = Path(__file__).resolve().parents[2]
LOC_DIR = REPO_ROOT / "data" / "localization"
LEDGER = REPO_ROOT / "tools" / "data_table_exporter" / "state" / "localization" / "uitext_ids.json"
MODULE = "Game_Jubaozhai"
SOURCE_SCRIPT = "Game/Jubaozhai/EconomyTradeModels.cs"

# (id, const_name, zh_cn, en)，行尾注释是对应的服务端码。
ADDITIONS: list[tuple[int, str, str, str]] = [
    (303907, "GAME_JUBAOZHAI_0225", "公示中", "In Notice"),  # 寄售 PUBLIC_NOTICE
    (303908, "GAME_JUBAOZHAI_0226", "在售", "On Sale"),  # 寄售 ON_SALE
    (303909, "GAME_JUBAOZHAI_0227", "已到期", "Expired"),  # 寄售 ENDED
    (303910, "GAME_JUBAOZHAI_0228", "交易中", "In Trade"),  # 寄售 LOCKED
    (303911, "GAME_JUBAOZHAI_0229", "已售出", "Sold"),  # 寄售 SOLD、rmb_delivered；竞拍 done + SETTLED
    (303912, "GAME_JUBAOZHAI_0230", "退回中", "Returning"),  # 寄售 RETURNING、rmb_return；市场 / 竞拍 return
    (303913, "GAME_JUBAOZHAI_0231", "已退回", "Returned"),  # 寄售 RETURNED、rmb_returned；市场 / 竞拍 done + CANCELLED
    (303914, "GAME_JUBAOZHAI_0232", "人工处理中", "Under Review"),  # 寄售 MANUAL；寄售 / 市场 / 竞拍 manual
    (303915, "GAME_JUBAOZHAI_0233", "人工处理已结案", "Review Closed"),  # 寄售 FORFEITED
    (303916, "GAME_JUBAOZHAI_0234", "撤回中", "Cancelling"),  # 寄售 CANCEL_PENDING
    (303917, "GAME_JUBAOZHAI_0235", "上架中", "Listing"),  # rmb_ready、rmb_registering
    (303918, "GAME_JUBAOZHAI_0236", "已上架", "Listed"),  # rmb_listed
    (303919, "GAME_JUBAOZHAI_0237", "交付中", "Delivering"),  # rmb_delivery；竞拍 deliver
    (303920, "GAME_JUBAOZHAI_0238", "退款中", "Refunding"),  # rmb_refund
    (303921, "GAME_JUBAOZHAI_0239", "处理中", "Processing"),  # 未知码兜底
    (303922, "GAME_JUBAOZHAI_0240", "待出款", "Payout Pending"),  # 提现 REQUESTED
    (303923, "GAME_JUBAOZHAI_0241", "已到账", "Paid Out"),  # 提现 PAID
    (303924, "GAME_JUBAOZHAI_0242", "出款失败", "Payout Failed"),  # 提现 FAILED
    (303925, "GAME_JUBAOZHAI_0243", "托管中", "In Escrow"),  # rmb_escrow、rmb_freezing；市场 / 竞拍 escrow
    (303926, "GAME_JUBAOZHAI_0244", "挂单中", "Open"),  # 市场 market_open
    (303927, "GAME_JUBAOZHAI_0245", "竞拍中", "Bidding"),  # 竞拍 lot_open
    (303928, "GAME_JUBAOZHAI_0246", "结算中", "Settling"),  # 市场 market_wait
    (303929, "GAME_JUBAOZHAI_0247", "已结束", "Ended"),  # 市场 / 竞拍 done 但没带 order_state（Java 版补上之前）
    (303930, "GAME_JUBAOZHAI_0248", "已成交", "Filled"),  # 市场 done + SETTLED（全部成交）
]

# const_name -> (旧中文, 新中文, 新英文)
UPDATES: dict[str, tuple[str, str, str]] = {
    "UI_JUBAOZHAI_0031": (
        "珍宝阁单 #{0} 状态已更新：{1} / {2}",
        "珍宝阁单 #{0} 状态已更新：{1}",
        "Vault Order #{0} updated: {1}",
    ),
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


def load_ledger() -> dict[str, str]:
    return json.loads(LEDGER.read_text(encoding="utf-8"))["ids"]


def file_digest(path: Path) -> str:
    return hashlib.sha256(path.read_bytes()).hexdigest()


def save_unless_changed(wb, path: Path, loaded_digest: str) -> None:
    """先写同目录的临时文件并落盘，再原子替换。直接往原文件上写，写到一半断电就只剩空壳（2026-12-12 UiText_WorldAndCore.xlsx 因此只剩 22 字节）。"""
    temp = path.with_name(path.name + ".tmp")
    try:
        wb.save(temp)
        with temp.open("r+b") as f:
            os.fsync(f.fileno())
        if file_digest(path) != loaded_digest:
            sys.exit(f"{path.name} was changed by another process after this script loaded it; nothing was written, rerun this script")
        os.replace(temp, path)
    finally:
        temp.unlink(missing_ok=True)


def patch_additions(ledger: dict[str, str], additions: list[tuple[int, str, str, str, str]], dry_run: bool) -> None:
    """additions 每行是 (id, const_name, zh_cn, en, comment)，comment 填用到这条文案的客户端源文件。"""
    path = LOC_DIR / "UiText_Game.xlsx"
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
    for text_id, name, zh, en, comment in additions:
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
        for key, value in (("id", text_id), ("const_name", name), ("module", MODULE), ("zh_cn", zh), ("en", en), ("comment", comment)):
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
    for text_id, name, zh, en, _ in additions:
        if check.get(name) != (text_id, zh, en):
            sys.exit(f"{path.name}: read-back mismatch for {name}: {check.get(name)!r}")
    print(f"{path.name}: added {added}")


def patch_updates(dry_run: bool, updates: dict[str, tuple[str, str, str]] = UPDATES, filename: str = "UiText_Ui.xlsx") -> None:
    path = LOC_DIR / filename
    loaded_digest = file_digest(path)
    wb = openpyxl.load_workbook(path)
    ws = wb.worksheets[0]
    cols = header_index(ws, path.name)
    rows: dict[str, int] = {}
    for r in range(3, ws.max_row + 1):
        name = ws.cell(r, cols["const_name"]).value
        if isinstance(name, str) and name.strip() in updates:
            rows[name.strip()] = r
    missing = sorted(set(updates) - set(rows))
    if missing:
        sys.exit(f"{path.name}: const_name rows not found: {missing}")

    changed = []
    for name, (old_zh, new_zh, new_en) in updates.items():
        r = rows[name]
        cur_zh = ws.cell(r, cols["zh_cn"]).value
        if cur_zh == new_zh and ws.cell(r, cols["en"]).value == new_en:
            continue
        if cur_zh not in (old_zh, new_zh):
            sys.exit(f"{path.name}: {name} zh_cn has been edited by someone else ({cur_zh!r}); refusing to overwrite")
        ws.cell(r, cols["zh_cn"]).value = new_zh
        ws.cell(r, cols["en"]).value = new_en
        changed.append(name)

    if not changed:
        print(f"{path.name}: updated texts already present")
        return
    if dry_run:
        print(f"{path.name}: would update {changed}")
        return
    save_unless_changed(wb, path, loaded_digest)

    check = {}
    for row in openpyxl.load_workbook(path, read_only=True).worksheets[0].iter_rows(min_row=3, values_only=True):
        if row[cols["const_name"] - 1] in updates:
            check[row[cols["const_name"] - 1]] = (row[cols["zh_cn"] - 1], row[cols["en"] - 1])
    for name, (_, new_zh, new_en) in updates.items():
        if check.get(name) != (new_zh, new_en):
            sys.exit(f"{path.name}: read-back mismatch for {name}: {check.get(name)!r}")
    print(f"{path.name}: updated {changed}")


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument("--dry-run", action="store_true")
    args = parser.parse_args()
    patch_additions(load_ledger(), [(*row, SOURCE_SCRIPT) for row in ADDITIONS], args.dry_run)
    patch_updates(args.dry_run)


if __name__ == "__main__":
    main()
