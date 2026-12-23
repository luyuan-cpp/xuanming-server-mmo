"""equip_xlsx_patch.apply_patches_and_verify：十几个改表脚本共用的「只往空格子里写 → 写回 → 读回核对」。

为什么：2026-12-18 改成原子写回时，它判断「表在读取之后有没有被别的窗口改过」靠按内容比对，拿调用方传的 before
去比磁盘上的表。2026-12-19 查出，先在内存里插行的三个调用方（activity_vitality、equip 的 forge-tip-codes、
rename_content_safety）传的 before 是插行后的预期，和磁盘上的原表必然不同，表永远写不进去。现在和别的改表脚本一样：
调用方在读表之前取 file_digest，按名字传 loaded_digest。这个函数此前没有用例，也没人跑过。
设计见 docs/design/smoke-only-defect-gates.md「改表脚本的写回」。

查什么：在临时目录里建一张小表，跑三种情形——往空行追加、先插行再写、读表之后被别人改过。

谁跑、何时跑：每次推送 main 和每个合并请求，由 .github/workflows/xlsx-atomic-save.yml 跑。本机：
    pip install -r tools/data_table_exporter/requirements.txt
    python -m unittest discover -s tools/scripts/tests -p "test_xlsx_*.py" -v
要 openpyxl 和 PyYAML（equip_xlsx_patch 导入导表器的 schema 解析器），缺了直接报错，不跳过。

红了怎么办：插行那条红，先看 apply_patches_and_verify 是不是又拿 before 去比磁盘上的表；被改过那条红（别人的改动
被覆盖了），是写回前的核对失效，修好之前不要跑任何经 apply_patches_and_verify 写表的脚本。
"""

from __future__ import annotations

import sys
import tempfile
import unittest
from pathlib import Path

import openpyxl

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import equip_xlsx_patch  # noqa: E402
from xlsx_atomic_save import file_digest  # noqa: E402

# 两组 tip 码，a 组后面紧跟 b 组：往 a 组尾追加只能插行。
ROWS = [["name", "commen"], ["//a base=1 width=10", None], ["a_one", "one"],
        ["//b base=11 width=10", None], ["b_one", "b one"]]


class ApplyPatchesAndVerifyTest(unittest.TestCase):
    def setUp(self) -> None:
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.path = Path(folder.name) / "Tip.xlsx"
        wb = openpyxl.Workbook()
        for row in ROWS:
            wb.active.append(row)
        wb.save(self.path)

    def load(self):
        """和改表脚本一样：先取摘要，再读表。"""
        digest = file_digest(self.path)
        wb = openpyxl.load_workbook(self.path)
        return digest, wb, wb.active, equip_xlsx_patch.sheet_matrix(wb.active)

    def rows_on_disk(self) -> list[list]:
        return equip_xlsx_patch.sheet_matrix(openpyxl.load_workbook(self.path).active)

    def test_appending_to_empty_rows(self) -> None:
        digest, wb, ws, before = self.load()
        equip_xlsx_patch.apply_patches_and_verify(self.path, None, wb, ws, before, [(6, 1, "b_two"), (6, 2, "b two")],
                                                  bind_schema=False, loaded_digest=digest)
        self.assertEqual(self.rows_on_disk(), ROWS + [["b_two", "b two"]])

    def test_rows_inserted_in_memory_are_written(self) -> None:
        digest, wb, ws, before = self.load()
        ws.insert_rows(4)
        shifted = before[:3] + [[None, None]] + before[3:]
        equip_xlsx_patch.apply_patches_and_verify(self.path, None, wb, ws, shifted, [(4, 1, "a_two"), (4, 2, "two")],
                                                  bind_schema=False, loaded_digest=digest)
        self.assertEqual(self.rows_on_disk(), ROWS[:3] + [["a_two", "two"]] + ROWS[3:])

    def test_a_table_changed_after_loading_is_not_written(self) -> None:
        digest, wb, ws, before = self.load()
        _, other_wb, other_ws, _ = self.load()
        other_ws.cell(row=6, column=1, value="someone_else")
        other_wb.save(self.path)
        with self.assertRaises(SystemExit):
            equip_xlsx_patch.apply_patches_and_verify(self.path, None, wb, ws, before, [(7, 1, "mine")],
                                                      bind_schema=False, loaded_digest=digest)
        self.assertEqual(self.rows_on_disk(), ROWS + [["someone_else", None]])


if __name__ == "__main__":
    unittest.main()
