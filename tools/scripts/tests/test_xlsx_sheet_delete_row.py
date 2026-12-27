"""battle_balance_round3_xlsx_patch.Sheet.delete_row：改表脚本共用的「删一行」。

为什么：第四轮用它把没开放的 5～9 号职业从 Class 表删掉（那几行配着调试技能，改过的客户端能选中），任务奖励的改表
脚本也在用。它只有真的跑补丁时才走到，删错行、重跑时再删一行都不会报错，此前没有用例。

查什么：在临时目录里建一张小表，跑四种情形——删中间一行后别的行号跟着上移、连着删两行、重跑一次什么都不改、
那一行被别人改过就中止且表不动。

谁跑、何时跑：每次推送 main 和每个合并请求，由 .github/workflows/xlsx-atomic-save.yml 跑。本机：
    python -m unittest discover -s tools/scripts/tests -p "test_xlsx_*.py" -v
红了怎么办：修好 delete_row 之前，不要跑 battle_balance_round4_xlsx_patch.py 和 mission_content_v1_xlsx_patch.py。
"""

from __future__ import annotations

import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

import openpyxl

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import battle_balance_round3_xlsx_patch as round3  # noqa: E402

HEADER = ["id", "name", "skill", None]  # skill 占两个槽位
DATA = [[1, "one", 11, 12], [2, "two", 21, 22], [3, "three", 31, None], [4, "four", 41, 42]]


class SheetDeleteRowTest(unittest.TestCase):
    def setUp(self) -> None:
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.path = Path(folder.name) / "Small.xlsx"
        wb = openpyxl.Workbook()
        for row in [HEADER, [], [], [], ["说明"], *DATA]:
            wb.active.append(row)
        wb.save(self.path)
        patcher = mock.patch.object(round3, "DATA_DIR", Path(folder.name))
        patcher.start()
        self.addCleanup(patcher.stop)

    def rows_on_disk(self) -> list[list]:
        ws = openpyxl.load_workbook(self.path).active
        return [[c.value for c in row] for row in ws.iter_rows(min_row=round3.FIRST_DATA_ROW)]

    def test_rows_below_move_up_and_stay_addressable(self) -> None:
        sheet = round3.Sheet("Small")
        sheet.delete_row(2, DATA[1])
        sheet.set_cell(4, "skill", 42, 43, slot=1)  # 删完再改下面的行，要改到 4 号，不是错开一行
        sheet.delete_row(3, DATA[2])
        self.assertEqual(sheet.write_back(dry_run=False), 3)
        self.assertEqual(self.rows_on_disk(), [DATA[0], [4, "four", 41, 43]])

    def test_a_second_run_changes_nothing(self) -> None:
        for expected_changes in (1, 0):
            sheet = round3.Sheet("Small")
            sheet.delete_row(4, DATA[3])
            self.assertEqual(sheet.write_back(dry_run=False), expected_changes)
        self.assertEqual(self.rows_on_disk(), DATA[:3])

    def test_a_row_someone_changed_is_not_deleted(self) -> None:
        for old in ([2, "two", 21, 99], DATA[1][:3]):
            with self.assertRaises(SystemExit):
                round3.Sheet("Small").delete_row(2, old)
        self.assertEqual(self.rows_on_disk(), DATA)


if __name__ == "__main__":
    unittest.main()
