"""好友赠礼三封通知信的多语言文本（docs/design/fair-monetization-v2-asset-seams.md §7.13）。

在 data/localization/ServerText.xlsx 的邮件段（2010xx）紧接 201009 之后维护 7 行：
- 201010 / 201011：受赠方的礼物被收回，标题与正文，{0}=礼物名，{1}=礼单号；
- 201012 / 201013：受赠方收到礼物，标题与正文，{0}=送礼方名字，{1}=礼物名，{2}=礼单号；
- 201014 / 201015 / 201016：灵石退回送礼方，标题、「对方已经拥有」的正文、「没能送达」的正文，{0}=灵石数，{1}=礼单号。

可重复执行：行已在且内容一致时不动它；SUPERSEDED_ROWS 里登记的旧内容换成新的；id 或常量名已被别的内容占用时报错退出，
不覆盖（ID 永久不可复用）。写回只经 xlsx_atomic_save（读表之后表被别的窗口改过就不写）。
改完由 Gemini 跑本地化导出，生成 C++、Go、Java 与客户端的文本表。

用法（在 xuanming-server-mmo-cpp 根目录执行；openpyxl 装在用户目录时不要加 -I）：
    python tools/scripts/cosmetic_gift_notice_xlsx_patch.py
"""

from __future__ import annotations

import sys
from copy import copy
from pathlib import Path

try:
    import openpyxl
except ImportError as exc:  # pragma: no cover
    sys.exit(f"openpyxl is required: {exc}")
from xlsx_atomic_save import file_digest, save_unless_changed

REPO_ROOT = Path(__file__).resolve().parents[2]
SERVER_TEXT = REPO_ROOT / "data" / "localization" / "ServerText.xlsx"
SHEET = "ServerText"
COLUMNS = ["id", "const_name", "module", "zh_cn", "en", "comment"]
DATA_BEGIN_ROW = 3
ANCHOR_ID = 201009  # 新行插在它后面，留在邮件段里

ROWS = [
    (201010, "SERVER_MAIL_COSMETIC_GIFT_REVOKED_TITLE", "Server", "赠礼收回通知", "Gift Revoked",
     "好友赠礼因赠礼方付款被支付渠道撤销而收回的通知邮件标题"),
    (201011, "SERVER_MAIL_COSMETIC_GIFT_REVOKED_BODY_FMT", "Server",
     "好友赠送给您的礼物「{0}」，因赠礼方的付款被支付渠道撤销，已按规则收回。礼单号：{1}。如有疑问请联系客服。",
     "\"{0}\", a gift from a friend, has been revoked because the sender's payment was reversed by the payment channel. "
     "Gift order: {1}. Please contact customer support if you have any questions.",
     "好友赠礼收回通知邮件正文，{0}=礼物名，{1}=礼单号"),
    (201012, "SERVER_MAIL_COSMETIC_GIFT_RECEIVED_TITLE", "Server", "收到好友赠礼", "A Gift from a Friend",
     "受赠方收到好友赠礼的通知邮件标题"),
    (201013, "SERVER_MAIL_COSMETIC_GIFT_RECEIVED_BODY_FMT", "Server",
     "好友 {0} 送给您一份礼物「{1}」，已经到账。外观可在衣柜查看，手记典藏可在游历手记查看。礼单号：{2}。",
     "Your friend {0} sent you a gift: \"{1}\". It is yours now. Find cosmetics in your Wardrobe, or a Collector's Journal in "
     "the Travel Pass. Gift order: {2}.",
     "受赠方收到好友赠礼的通知邮件正文，{0}=送礼方名字，{1}=礼物名，{2}=礼单号"),
    (201014, "SERVER_MAIL_COSMETIC_GIFT_REFUNDED_TITLE", "Server", "赠礼退款通知", "Gift Refunded",
     "好友赠礼没送成、灵石退回送礼方的通知邮件标题"),
    (201015, "SERVER_MAIL_COSMETIC_GIFT_REFUNDED_OWNED_BODY_FMT", "Server",
     "您送给好友的礼物，对方已经拥有，{0} 灵石已原数退回。礼单号：{1}。",
     "Your friend already owns the gift you sent. {0} Spirit Stones have been refunded in full. Gift order: {1}.",
     "好友赠礼退款通知邮件正文（对方已经拥有），{0}=退回的灵石数，{1}=礼单号"),
    (201016, "SERVER_MAIL_COSMETIC_GIFT_REFUNDED_UNDELIVERED_BODY_FMT", "Server",
     "您送给好友的礼物没能送达，{0} 灵石已原数退回。礼单号：{1}。",
     "The gift you sent to a friend could not be delivered. {0} Spirit Stones have been refunded in full. Gift order: {1}.",
     "好友赠礼退款通知邮件正文（没能送达：角色已删、标的下架、投递过期），{0}=退回的灵石数，{1}=礼单号"),
]

# 本脚本以前写过、从没发布的旧内容：遇到就换成 ROWS 里的。2026-12-21 的收回正文不带礼物名。
SUPERSEDED_ROWS = {
    201011: (201011, "SERVER_MAIL_COSMETIC_GIFT_REVOKED_BODY_FMT", "Server",
             "好友赠送给您的一件外观，因赠礼方的付款被支付渠道撤销，已按规则收回。礼单号：{0}。如有疑问请联系客服。",
             "A cosmetic gifted to you by a friend has been revoked because the sender's payment was reversed by the payment "
             "channel. Gift order: {0}. Please contact customer support if you have any questions.",
             "好友赠礼收回通知邮件正文，{0}=礼单号"),
}


def find_row(ws, column: int, value) -> int | None:
    """column 列等于 value 的那一行的行号；没有返回 None。"""
    for r in range(DATA_BEGIN_ROW, ws.max_row + 1):
        if str(ws.cell(r, column).value).strip() == str(value):
            return r
    return None


def main() -> None:
    loaded_digest = file_digest(SERVER_TEXT)
    wb = openpyxl.load_workbook(SERVER_TEXT)
    ws = wb[SHEET]
    header = [ws.cell(1, c).value for c in range(1, len(COLUMNS) + 1)]
    if header != COLUMNS:
        sys.exit(f"{SERVER_TEXT.name}: unexpected header {header}, want {COLUMNS}")
    if find_row(ws, 1, ANCHOR_ID) is None:
        sys.exit(f"{SERVER_TEXT.name}: anchor id {ANCHOR_ID} not found")

    changed = []
    previous_id = ANCHOR_ID
    for row in ROWS:
        text_id, const_name = row[0], row[1]
        at = find_row(ws, 1, text_id)
        if at is None:
            if find_row(ws, 2, const_name) is not None:
                sys.exit(f"{SERVER_TEXT.name}: const_name {const_name} already exists under another id")
            at = find_row(ws, 1, previous_id) + 1
            ws.insert_rows(at)
            for c in range(1, len(COLUMNS) + 1):
                ws.cell(at, c)._style = copy(ws.cell(at - 1, c)._style)
        previous_id = text_id
        existing = tuple(ws.cell(at, c).value for c in range(1, len(COLUMNS) + 1))
        if existing == row:
            continue
        if any(value is not None for value in existing) and existing != SUPERSEDED_ROWS.get(text_id):
            sys.exit(f"{SERVER_TEXT.name}: id {text_id} is already used by {existing}; ids are never reused, pick another")
        for c, value in enumerate(row, start=1):
            ws.cell(at, c).value = value
        changed.append(text_id)
    if not changed:
        print(f"{SERVER_TEXT.name} already has rows {[row[0] for row in ROWS]}; nothing to do")
        return
    save_unless_changed(wb, SERVER_TEXT, loaded_digest)
    print(f"Patched {SERVER_TEXT.name}: wrote rows {changed}")


if __name__ == "__main__":
    main()
