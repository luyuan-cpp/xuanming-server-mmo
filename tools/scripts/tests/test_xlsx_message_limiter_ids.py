"""data/MessageLimiter.xlsx 每行的消息号,必须还是 message_name 那条消息,而且是客户端能发的消息。

为什么:网关按数字消息号查限流档位。两条线各自生成过协议再合并,消息号会重排,表里的旧号就悄悄指到别的消息上,
哪里都不报错。2026-12-22 查出 10-17 登记的六行错位了两个月:读邮件和排行榜翻页落回默认档(原定每秒 10 次和 5 次,
默认 3 次),连着点几封就被拒;客户端的 RpcGuard 查的是同一张表,一样会拦。聚宝斋的一个写接口反而放到了每秒 10 次。
更早 119 号也错过一次。
分析见 docs/design/smoke-only-defect-gates.md「第六轮」。

查什么:每行的 id 在 proto/message_id.txt 里的名字等于这一行的 message_name;这条消息在生成的 IsClientMessageId 里
(服务器之间的消息、服务器推给客户端的消息不经这个限流器,配了也没有用)。

谁跑、何时跑:每次推送 main 和每个合并请求,由 .github/workflows/xlsx-atomic-save.yml 跑(它收全部 test_xlsx_*.py)。本机:
    python -m unittest discover -s tools/scripts/tests -p test_xlsx_message_limiter_ids.py -v

红了怎么办:
- 号和名字对不上:以 message_name 为准,把 id 改成报错里给的现号,再导表(dev.bat gen)并重启网关。不要反过来改名字。
- 名字已不在 message_id.txt 里:那个方法改名或删了,改成新名字,或者删掉这一行。
- 不是客户端能发的消息:删掉这一行。
"""

from __future__ import annotations

import re
import unittest
from pathlib import Path

import openpyxl

REPO_ROOT = Path(__file__).resolve().parents[3]
FIRST_DATA_ROW = 6  # 第 1 行列名,第 5 行中文说明(data/AGENTS.md)


class MessageLimiterIdsTest(unittest.TestCase):
    def test_every_row_still_limits_the_message_it_names(self) -> None:
        name_of = {int(number): name for number, name in
                   re.findall(r"^(\d+)=(\S+)$", (REPO_ROOT / "proto/message_id.txt").read_text(encoding="utf-8"), re.M)}
        id_of = {name: number for number, name in name_of.items()}
        registry = (REPO_ROOT / "cpp/generated/rpc/service_metadata/rpc_event_registry.cpp").read_text(encoding="utf-8")
        from_client = set(re.findall(r"case (\w+)MessageId:", registry[registry.index("bool IsClientMessageId("):]))
        self.assertGreater(len(from_client), 100, "没读到 IsClientMessageId 的清单,生成的写法变了要同步改这里")

        sheet = openpyxl.load_workbook(REPO_ROOT / "data/MessageLimiter.xlsx", read_only=True)["MessageLimiter"]
        rows = sheet.iter_rows(values_only=True)
        header = next(rows)
        id_column, name_column = header.index("id"), header.index("message_name")
        problems = []
        for row_number, row in enumerate(rows, start=2):
            message_id, name = row[id_column], row[name_column]
            if row_number < FIRST_DATA_ROW or message_id is None:
                continue
            if name_of.get(message_id) != name:
                problems.append(f"第 {row_number} 行:{message_id} 号现在是 {name_of.get(message_id)},"
                                f"而 {name} 现在是 {id_of.get(name, '(message_id.txt 里没有)')} 号")
            elif name not in from_client:
                problems.append(f"第 {row_number} 行:{name} 不是客户端能发的消息")
        self.assertEqual([], problems, "\n" + "\n".join(problems))


if __name__ == "__main__":
    unittest.main()
