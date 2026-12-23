"""改表脚本只能经 tools/scripts/xlsx_atomic_save.py 写回 xlsx（data/AGENTS.md「脚本改表」）。

为什么：直接 wb.save(原表) 写到一半断电或被杀，表只剩空壳；几个窗口同时改一张表时，后存的悄悄抹掉先存的。
2026-12-18 盘点时 tools/ 下还有 38 个脚本这样写，当天新写的脚本也照抄了旧写法，只有规定拦不住，所以加这道检查。
设计和取舍见 docs/design/smoke-only-defect-gates.md「改表脚本的写回」。

查什么：tools/ 下（不含 archived/ 和各级 tests/）导入了 openpyxl 的 .py，出现 .save(...) 调用就算直接写表。
摘要取晚了也报（2026-12-19 加）：同一个函数里先读了这张表才把它的摘要存进变量，或者写回时当场取摘要
（file_digest 直接当 save_unless_changed / apply_patches_and_verify 的参数）。两种都会漏掉读表之后别人做的改动。
按路径的源码写法配对；读表和取摘要不在同一个函数里时配不上，这种只能读代码。
写回函数本身（替换、读后被改就不写、写到一半出错不留残文件）也在这里测。

谁跑、何时跑：每次推送 main 和每个合并请求，由 .github/workflows/xlsx-atomic-save.yml 跑。本机：
    python -m unittest discover -s tools/scripts/tests -p test_xlsx_atomic_save.py -v
只读仓库文件、不联网、不需要装 openpyxl，几秒跑完。

红了怎么办：报出的那行改成 save_unless_changed(wb, 路径, loaded_digest)，loaded_digest 在读表之前用 file_digest(路径) 取。
自己包了一层、里面已经走 save_unless_changed 的，把那个方法改名（如 write_back）：这里只认名字，叫 save 的都会报。
确实只写自己建的临时副本、从不写 data/ 的，登记进 SCRATCH_COPY_WRITERS 并写明理由；登记的文件删了或不再写表，登记跟着删。
摘要取晚了：把那行 file_digest 挪到同一张表的 load_workbook 之前，先存进变量再往下传。
"""

from __future__ import annotations

import ast
import os
import stat
import sys
import tempfile
import unittest
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[3]
TOOLS_DIR = REPO_ROOT / "tools"
HELPER = TOOLS_DIR / "scripts" / "xlsx_atomic_save.py"

sys.path.insert(0, str(HELPER.parent))
from xlsx_atomic_save import file_digest, save_unless_changed  # noqa: E402

# 只写自己建的临时副本、从不写 data/ 的脚本：相对仓库根的路径 -> 理由。
SCRATCH_COPY_WRITERS = {
    "tools/navmesh_baker/prepare_yuexi_bay.py": "edits the copy of BaseScene.xlsx it made under its own output folder",
}


def imports_openpyxl(tree: ast.AST) -> bool:
    for node in ast.walk(tree):
        if isinstance(node, ast.Import) and any(alias.name.split(".")[0] == "openpyxl" for alias in node.names):
            return True
        if isinstance(node, ast.ImportFrom) and (node.module or "").split(".")[0] == "openpyxl":
            return True
    return False


def direct_save_lines(path: Path) -> list[int]:
    tree = ast.parse(path.read_text(encoding="utf-8"), filename=str(path))
    if not imports_openpyxl(tree):
        return []
    return sorted(node.lineno for node in ast.walk(tree)
                  if isinstance(node, ast.Call) and isinstance(node.func, ast.Attribute) and node.func.attr == "save")


def call_name(node: ast.Call) -> str:
    if isinstance(node.func, ast.Attribute):
        return node.func.attr
    return node.func.id if isinstance(node.func, ast.Name) else ""


def late_digest_lines(path: Path) -> list[int]:
    """摘要取晚了的行：同一函数里先读了这张表才把它的摘要存进变量，或者写回时当场取摘要。"""
    text = path.read_text(encoding="utf-8")
    found: set[int] = set()
    for func in ast.walk(ast.parse(text, filename=str(path))):
        if not isinstance(func, (ast.FunctionDef, ast.AsyncFunctionDef)):
            continue
        first_read: dict[str, int] = {}
        stored_digests = []
        for node in ast.walk(func):
            if isinstance(node, ast.Call) and node.args and call_name(node) == "load_workbook":
                table = ast.get_source_segment(text, node.args[0])
                first_read[table] = min(first_read.get(table, node.lineno), node.lineno)
            elif isinstance(node, ast.Assign) and isinstance(node.value, ast.Call) and call_name(node.value) == "file_digest":
                stored_digests.append((node.lineno, ast.get_source_segment(text, node.value.args[0])))
            elif isinstance(node, ast.Call) and call_name(node) in ("save_unless_changed", "apply_patches_and_verify"):
                handed = list(node.args) + [keyword.value for keyword in node.keywords]
                found.update(arg.lineno for arg in handed if isinstance(arg, ast.Call) and call_name(arg) == "file_digest")
        found.update(line for line, table in stored_digests if first_read.get(table, line) < line)
    return sorted(found)


def tool_scripts() -> list[Path]:
    scripts = []
    for path in sorted(TOOLS_DIR.rglob("*.py")):
        parts = path.relative_to(TOOLS_DIR).parts
        if parts[0] == "archived" or "tests" in parts or path == HELPER:
            continue
        scripts.append(path)
    return scripts


class ToolScriptsSaveThroughHelperTest(unittest.TestCase):
    def test_no_tool_script_saves_a_workbook_directly(self):
        offenders = []
        for path in tool_scripts():
            rel = path.relative_to(REPO_ROOT).as_posix()
            if rel not in SCRATCH_COPY_WRITERS:
                offenders += [f"{rel}:{line}" for line in direct_save_lines(path)]
        self.assertEqual(offenders, [], "these lines write a workbook directly; use save_unless_changed from "
                                        "tools/scripts/xlsx_atomic_save.py (how: header of this test file)")

    def test_scratch_copy_writers_still_exist_and_still_save(self):
        for rel in SCRATCH_COPY_WRITERS:
            path = REPO_ROOT / rel
            self.assertTrue(path.is_file() and direct_save_lines(path),
                            f"{rel} is gone or no longer saves a workbook; remove it from SCRATCH_COPY_WRITERS")

    def test_digests_are_taken_before_the_table_is_read(self):
        offenders = [f"{path.relative_to(REPO_ROOT).as_posix()}:{line}" for path in tool_scripts()
                     for line in late_digest_lines(path)]
        self.assertEqual(offenders, [], "these digests are taken after the table was read, so changes made in between "
                                        "go unnoticed; move file_digest before load_workbook (how: header of this test file)")

    def test_the_scan_recognises_a_late_digest(self):
        # 认不出取晚了的摘要，上面那条永远是绿的；取对了的不能误报。
        with tempfile.TemporaryDirectory() as tmp:
            sample = Path(tmp) / "sample.py"
            sample.write_text("def late(path):\n"
                              "    wb = openpyxl.load_workbook(path)\n"
                              "    loaded = file_digest(path)\n"
                              "    save_unless_changed(wb, path, file_digest(path))\n"
                              "def in_order(path):\n"
                              "    loaded = file_digest(path)\n"
                              "    wb = openpyxl.load_workbook(path)\n"
                              "    if file_digest(path) != loaded:\n"
                              "        raise SystemExit('changed')\n"
                              "    save_unless_changed(wb, path, loaded)\n", encoding="utf-8")
            self.assertEqual(late_digest_lines(sample), [3, 4])

    def test_the_scan_recognises_a_direct_save(self):
        # 扫描认不出直接写表的话，上面那条永远是绿的。
        with tempfile.TemporaryDirectory() as tmp:
            sample = Path(tmp) / "sample.py"
            sample.write_text("import openpyxl\nwb = openpyxl.Workbook()\nwb.save('Table.xlsx')\n", encoding="utf-8")
            self.assertEqual(direct_save_lines(sample), [3])


class FakeWorkbook:
    """只实现 save：写入给定字节；fail_after 不为 None 时只写那么多字节就抛错，模拟写到一半被打断。"""

    def __init__(self, data: bytes, fail_after: int | None = None):
        self.data = data
        self.fail_after = fail_after

    def save(self, filename) -> None:
        with open(filename, "wb") as f:
            f.write(self.data if self.fail_after is None else self.data[:self.fail_after])
        if self.fail_after is not None:
            raise OSError("simulated interruption")


class SaveUnlessChangedTest(unittest.TestCase):
    def setUp(self):
        temp_dir = tempfile.TemporaryDirectory()
        self.addCleanup(temp_dir.cleanup)
        self.dir = Path(temp_dir.name)
        self.table = self.dir / "Table.xlsx"

    def leftovers(self) -> list[str]:
        return sorted(p.name for p in self.dir.iterdir() if p != self.table)

    def test_replaces_the_table_and_leaves_no_temp_file(self):
        self.table.write_bytes(b"old")
        loaded_digest = file_digest(self.table)
        save_unless_changed(FakeWorkbook(b"new"), self.table, loaded_digest)
        self.assertEqual(self.table.read_bytes(), b"new")
        self.assertEqual(self.leftovers(), [])

    def test_refuses_when_the_table_changed_after_it_was_read(self):
        self.table.write_bytes(b"old")
        loaded_digest = file_digest(self.table)
        self.table.write_bytes(b"another window's edit")
        with self.assertRaises(SystemExit):
            save_unless_changed(FakeWorkbook(b"new"), self.table, loaded_digest)
        self.assertEqual(self.table.read_bytes(), b"another window's edit")
        self.assertEqual(self.leftovers(), [])

    def test_creates_a_new_table_only_if_nobody_created_it_meanwhile(self):
        self.assertIsNone(file_digest(self.table))
        save_unless_changed(FakeWorkbook(b"first"), self.table, None)
        self.assertEqual(self.table.read_bytes(), b"first")
        with self.assertRaises(SystemExit):
            save_unless_changed(FakeWorkbook(b"second"), self.table, None)
        self.assertEqual(self.table.read_bytes(), b"first")
        self.assertEqual(self.leftovers(), [])

    def test_an_interrupted_write_leaves_the_table_untouched(self):
        self.table.write_bytes(b"old")
        loaded_digest = file_digest(self.table)
        with self.assertRaises(OSError):
            save_unless_changed(FakeWorkbook(b"new contents", fail_after=3), self.table, loaded_digest)
        self.assertEqual(self.table.read_bytes(), b"old")
        self.assertEqual(self.leftovers(), [])

    @unittest.skipUnless(os.name == "posix", "Windows keeps only the read-only flag")
    def test_keeps_the_table_permissions(self):
        self.table.write_bytes(b"old")
        self.table.chmod(0o644)
        save_unless_changed(FakeWorkbook(b"new"), self.table, file_digest(self.table))
        self.assertEqual(stat.S_IMODE(self.table.stat().st_mode), 0o644)


if __name__ == "__main__":
    unittest.main()
