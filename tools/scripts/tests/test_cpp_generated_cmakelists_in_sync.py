"""提交的 Linux CMakeLists.txt 必须与生成它的 .vcxproj 同步;只读,生成结果截在内存里,不写盘、不编译。

tools/archived/vcxproj2cmake.py 从各工程的 .vcxproj 生成同目录的 CMakeLists.txt。Linux 构建每次先重新生成,
所以提交的那份过期了编译也不报错,只有直接读它的地方会错:导表器 CI 的「Tip 三语言 protobuf 绑定与 C++ 工程 wiring」
读 cpp/generated/table/CMakeLists.txt,2026-11-26 起漏了 jianghu Tip 组与 9 张表的源文件;Windows 上进节点目录
`cmake -S . -B build` 单独构建也直接用它(docs/rules/cpp-runtime-and-build.md)。2026-12-11 查出时另有 6 份各差一行。

守卫:按生成器的完整主流程(同一顺序;可执行工程的链接列表依赖前面生成过的库)在内存里生成一遍,与提交的文件逐行比对。
生成器只读 .vcxproj,不需要子模块,也不需要源文件存在。
再往上一环也守住:cpp/tests 的工程目录里写了用例的 .cpp 必须登记在 .vcxproj 里。漏登记的文件 Windows 和 Linux 都不编译,
也没有任何报错,用例等于没写。
谁跑、何时跑:CI「C++ 构建门禁」的 C++ 静态契约一步(test_cpp*),改到 cpp/**、third_party/**、生成器或本文件就跑,
另有每天一次定时;本机改了 .vcxproj 的人交付前跑。
红了:报 CMakeLists.txt 过期的,在仓库根运行 python tools/archived/vcxproj2cmake.py,把重新生成的文件连同改动的 .vcxproj
一起提交;报用例文件没登记的,先在 .vcxproj 里加一行 <ClCompile Include="文件名" />,再做同样的事。
Windows 上它写出的是 CRLF,提交时按 .gitattributes 归一成 LF;本守卫按行比对,不受换行符影响。

运行(仓库根目录):python -X utf8 -B tools/scripts/tests/test_cpp_generated_cmakelists_in_sync.py -v
"""

import builtins
import contextlib
import io
import os
from pathlib import Path
import re
import runpy
import tempfile
import unittest


REPO = Path(__file__).resolve().parents[3]
GENERATOR = REPO / "tools" / "archived" / "vcxproj2cmake.py"


def generate_in_memory() -> tuple[dict[str, str], str]:
    """跑生成器主流程,返回 ({仓库相对路径: 生成内容}, 生成器的标准输出);任何写盘都截到内存。"""
    outputs: dict[str, str] = {}

    class _CapturedWrite(io.StringIO):
        def __init__(self, relative_path: str) -> None:
            super().__init__()
            self.relative_path = relative_path

        def close(self) -> None:
            outputs[self.relative_path] = self.getvalue()
            super().close()

    def open_capturing_writes(path, mode="r", *args, **kwargs):
        if set(mode) & set("wax+"):
            return _CapturedWrite(os.path.normpath(str(path)).replace("\\", "/"))
        return builtins.open(path, mode, *args, **kwargs)

    stdout = io.StringIO()
    previous_cwd = os.getcwd()
    os.chdir(REPO)  # 生成器里的工程路径都写成相对仓库根的 ./...
    try:
        with contextlib.redirect_stdout(stdout):
            runpy.run_path(str(GENERATOR), init_globals={"open": open_capturing_writes}, run_name="__main__")
    finally:
        os.chdir(previous_cwd)
    return outputs, stdout.getvalue()


def stale_files(outputs: dict[str, str], read_committed) -> list[str]:
    """逐个比对;read_committed(相对路径) 返回提交的内容,文件不存在返回 None。"""
    stale = []
    for relative_path, generated in sorted(outputs.items()):
        committed = read_committed(relative_path)
        if committed is None:
            stale.append(f"{relative_path} (missing)")
        elif committed.splitlines() != generated.splitlines():
            stale.append(relative_path)
    return stale


def unregistered_gtest_files(project_directory: Path) -> list[Path]:
    """目录里写了 TEST / TEST_F / TEST_P / TYPED_TEST 用例,却没登记进本目录任何 .vcxproj 的 .cpp。"""
    projects = "".join(path.read_text(encoding="utf-8-sig") for path in project_directory.glob("*.vcxproj"))
    return [path for path in sorted(project_directory.glob("*.cpp"))
            if f'Include="{path.name}"' not in projects
            and re.search(r"^(TYPED_)?TEST(_[FP])?\(", path.read_text(encoding="utf-8-sig", errors="replace"), re.M)]


def read_from_repo(relative_path: str) -> str | None:
    path = REPO / relative_path
    return path.read_text(encoding="utf-8") if path.is_file() else None


class GeneratedCMakeListsInSyncTest(unittest.TestCase):
    def test_committed_cmakelists_match_their_vcxproj(self) -> None:
        outputs, log = generate_in_memory()
        skipped = [line.strip() for line in log.splitlines() if "SKIP" in line]
        self.assertEqual(skipped, [], "vcxproj2cmake skipped a project, so its CMakeLists.txt is not being checked")
        self.assertTrue(outputs, "vcxproj2cmake produced no CMakeLists.txt; the generator's main flow changed")
        stale = stale_files(outputs, read_from_repo)
        self.assertEqual(
            stale, [],
            "CMakeLists.txt out of date with its .vcxproj; from the repo root run "
            "`python tools/archived/vcxproj2cmake.py` and commit the regenerated files: " + ", ".join(stale),
        )

    def test_every_gtest_file_is_registered_in_its_project(self) -> None:
        directories = sorted({path.parent for path in (REPO / "cpp" / "tests").glob("*/*.vcxproj")})
        self.assertIn(REPO / "cpp" / "tests" / "turn_battle_engine_test", directories)
        missing = [path.relative_to(REPO).as_posix() for directory in directories
                   for path in unregistered_gtest_files(directory)]
        self.assertEqual(
            missing, [],
            "these files contain gtest cases but no .vcxproj in their directory compiles them, so the cases never run; "
            "add <ClCompile Include=\"...\" />, then run `python tools/archived/vcxproj2cmake.py`: " + ", ".join(missing),
        )

    def test_only_unregistered_files_with_cases_are_flagged(self) -> None:
        with tempfile.TemporaryDirectory() as name:
            directory = Path(name)
            (directory / "a.vcxproj").write_text('<ClCompile Include="registered.cpp" />', encoding="utf-8")
            (directory / "registered.cpp").write_text("TEST(A, B) {}\n", encoding="utf-8")
            (directory / "forgotten.cpp").write_text("#include <x>\nTEST_F(A, B) {}\n", encoding="utf-8")
            (directory / "mock_helper.cpp").write_text("int helper() { return 1; }\n", encoding="utf-8")
            self.assertEqual([path.name for path in unregistered_gtest_files(directory)], ["forgotten.cpp"])

    def test_comparison_flags_a_dropped_line_and_ignores_line_endings(self) -> None:
        outputs = {"a/CMakeLists.txt": "set(SOURCE_FILES\n    x.cc\n    y.cc\n)\n"}
        self.assertEqual(stale_files(outputs, lambda _: "set(SOURCE_FILES\n    x.cc\n)\n"), ["a/CMakeLists.txt"])
        self.assertEqual(stale_files(outputs, lambda _: "set(SOURCE_FILES\r\n    x.cc\r\n    y.cc\r\n)\r\n"), [])
        self.assertEqual(stale_files(outputs, lambda _: None), ["a/CMakeLists.txt (missing)"])


if __name__ == "__main__":
    unittest.main()
