"""check_log_text_english.py(AGENTS.md §2 日志文案英文守卫)的单元测试;只喂内存里的源码片段,不扫仓库。

全仓扫描由 CI 直接运行 tools/scripts/check_log_text_english.py 完成;这里钉住每种语言「该报的报、
不该报的不报」,以及例外登记的匹配与失效判定。
"""

import importlib.util
from pathlib import Path
import sys
import tempfile
import unittest


REPO = Path(__file__).resolve().parents[3]
SPEC = importlib.util.spec_from_file_location("check_log_text_english", REPO / "tools/scripts/check_log_text_english.py")
CHECKER = importlib.util.module_from_spec(SPEC)
# dataclass 解析延迟注解时通过 sys.modules 查找模块，按正常导入顺序先登记。
sys.modules[SPEC.name] = CHECKER
SPEC.loader.exec_module(CHECKER)

ZH = "中文"


def sinks(rel, src):
    return [(f.line, f.sink) for f in CHECKER.scan_file(rel, src)]


class GoTest(unittest.TestCase):
    REL = "go/demo/internal/logic/demo.go"

    def test_direct_log_calls_are_reported(self):
        src = (
            "package logic\n"
            f'func a() {{ logx.Errorf("{ZH} %v", err) }}\n'
            f'func b() {{ l.Logger.Infof("{ZH}") }}\n'
            f'func c() {{ logger.Global.Warn("{ZH}", zap.Error(err)) }}\n'
            f'func d() {{ zap.L().Debug("{ZH}") }}\n'
            f'func e() {{ panic("{ZH}") }}\n'
            f'func f() {{ fmt.Fprintf(os.Stderr, "{ZH}\\n") }}\n'
            f'func g() {{ fmt.Println("{ZH}") }}\n'
        )
        self.assertEqual([2, 3, 4, 5, 6, 7, 8], [line for line, _ in sinks(self.REL, src)])

    def test_literal_nested_inside_a_log_call_is_reported(self):
        src = f'package x\nfunc a() {{ logx.Error(fmt.Sprintf("{ZH}: %v", err)) }}\n'
        self.assertEqual([(2, "logx.Error")], sinks(self.REL, src))

    def test_error_values_are_reported(self):
        # 2026-12-07 起 Go 的错误值也在范围内(负责人定,见脚本文件头)。
        src = (
            "package logic\n"
            f'func a() error {{ return fmt.Errorf("{ZH} %w", err) }}\n'
            f'func b() error {{ return errors.New("{ZH}") }}\n'
            f'func c() error {{ return status.Error(codes.Internal, "{ZH}") }}\n'
            f'func d() error {{ return status.Errorf(codes.Internal, "{ZH} %d", n) }}\n'
            f'var errE = errors.New(fmt.Sprintf("{ZH}"))\n'
        )
        self.assertEqual(
            [(2, "fmt.Errorf"), (3, "errors.New"), (4, "status.Error"), (5, "status.Errorf"), (6, "errors.New")],
            sinks(self.REL, src),
        )

    def test_error_method_bodies_are_reported(self):
        # 2026-12-08 起实现 error 接口的 Error() string 方法体也在范围内;同名的日志方法与包级函数不算。
        src = (
            "package logic\n"
            f'func (e *adoptionError) Error() string {{ return "{ZH}" }}\n'
            "func (e httpError) Error() string {\n"
            f'\treturn fmt.Sprintf("{ZH} %d", e.Status)\n'
            "}\n"
            f'func (l *Logger) Error(msg string) {{ l.write("{ZH}") }}\n'
            f'func Error() string {{ return "{ZH}" }}\n'
        )
        self.assertEqual([(2, "Error() string"), (4, "Error() string")], sinks(self.REL, src))

    def test_format_wrapper_calls_are_reported(self):
        # 2026-12-08 起同一个包里格式化包装函数的调用点也在范围内(口径参照 go vet 的 printf 检查):把 format 与
        # args... 转交给错误构造或日志(含嵌在里面、经另一个包装函数、结果类型就是 error)的算;拼 SQL、只拼字符串的不算。
        src = (
            "package logic\n"
            'func refuse(format string, args ...any) error { return notAllowed("refused: "+format, args...) }\n'
            "func notAllowed(format string, args ...any) error {\n"
            '\treturn fmt.Errorf("%w: %s", ErrNotAllowed, fmt.Sprintf(format, args...))\n'
            "}\n"
            "func stepFail(step, format string, args ...interface{}) *stepError {\n"
            "\treturn &stepError{step: step, err: fmt.Errorf(format, args...)}\n"
            "}\n"
            'func (s *suite) failf(format string, args ...any) { s.log.Errorf("[suite] "+format, args...) }\n'
            "func wrapf(format string, args ...any) error { return &codeError{msg: fmt.Sprintf(format, args...)} }\n"
            "func exec(query string, args ...any) error { _, err := db.Exec(query, args...); return err }\n"
            "func render(format string, args ...any) string { return fmt.Sprintf(format, args...) }\n"
            f'func a() error {{ return notAllowed("{ZH} %d", n) }}\n'
            f'func b() error {{ return stepFail("O5", "{ZH}") }}\n'
            f'func (s *suite) c() {{ s.failf("{ZH}") }}\n'
            f'func d() error {{ return refuse("{ZH}") }}\n'
            f'func e() error {{ return wrapf("{ZH}") }}\n'
            f"func f() error {{ return exec(\"UPDATE t SET name = '{ZH}' WHERE id = ?\", id) }}\n"
            f'func g() string {{ return render("{ZH}") }}\n'
        )
        self.assertEqual(
            [(13, "notAllowed"), (14, "stepFail"), (15, "s.failf"), (16, "refuse"), (17, "wrapf")],
            sinks(self.REL, src),
        )

    def test_format_wrapper_from_another_file_of_the_same_package_is_reported(self):
        # 包装函数常定义在同包的另一个文件里:scan_repository 先按目录汇总;别的包(目录)里同名的调用不算。
        files = {
            "go/demo/logic/errors.go":
                "package logic\nfunc notAllowed(format string, args ...any) error { return fmt.Errorf(format, args...) }\n",
            "go/demo/logic/use.go": f'package logic\nfunc a() error {{ return notAllowed("{ZH}") }}\n',
            "go/demo/other/use.go": f'package other\nfunc a() error {{ return notAllowed("{ZH}") }}\n',
        }
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            for rel, src in files.items():
                (root / rel).parent.mkdir(parents=True, exist_ok=True)
                (root / rel).write_text(src, encoding="utf-8")
            found = [(f.path, f.line, f.sink) for f in CHECKER.scan_repository(root)]
        self.assertEqual([("go/demo/logic/use.go", 2, "notAllowed")], found)

    def test_format_wrapper_closures_are_reported(self):
        # 2026-12-08 起赋给变量的函数字面量同样算,如 robot 各场景的 fail := func(step, format string, args ...any);
        # 只拼字符串、不落到错误或日志上的闭包不算。
        src = (
            "package robot\n"
            "func run() {\n"
            "\tfail := func(step, format string, args ...any) {\n"
            '\t\tzap.L().Error(fmt.Sprintf("X_FAIL step=%s reason=%s", step, fmt.Sprintf(format, args...)))\n'
            "\t}\n"
            '\tvar pass = func(step, format string, args ...interface{}) { zap.L().Info("PASS " + fmt.Sprintf(format, args...)) }\n'
            "\trender := func(format string, args ...any) string { return fmt.Sprintf(format, args...) }\n"
            f'\tfail("S1", "{ZH} %d", 1)\n'
            f'\tpass("S1", "{ZH}")\n'
            f'\t_ = render("{ZH}")\n'
            "}\n"
        )
        self.assertEqual([(8, "fail"), (9, "pass")], sinks(self.REL, src))

    def test_comments_writers_and_plain_strings_are_not_reported(self):
        src = (
            "package logic\n"
            f"// {ZH}\n"
            f'func a() error {{ return errors.New("ok") }}\n'
            f'func d() {{ fmt.Fprintf(w, "{ZH}") }}\n'
            f'func e() string {{ return fmt.Sprintf("{ZH}") }}\n'
            f'var tip = "{ZH}"\n'
        )
        self.assertEqual([], sinks(self.REL, src))

    def test_test_and_generated_files_are_skipped(self):
        src = f'package x\nfunc a() {{ logx.Info("{ZH}") }}\n'
        self.assertEqual([], sinks("go/demo/demo_test.go", src))
        self.assertEqual([], sinks(self.REL, "// Code generated by protoc. DO NOT EDIT.\n" + src))
        self.assertEqual([], sinks("go/demo/vendor/x/x.go", src))


class CppTest(unittest.TestCase):
    REL = "cpp/libs/services/scene/player/system/demo.cpp"

    def test_log_and_console_statements_are_reported(self):
        src = (
            f'void a() {{ LOG_ERROR << "{ZH} id=" << id; }}\n'
            f'void b() {{ std::cerr << "{ZH}" << std::endl; }}\n'
            "void c() {\n"
            "    LOG_INFO << \"prefix \"\n"
            f'             << "{ZH}";\n'
            "}\n"
        )
        self.assertEqual([1, 2, 5], [line for line, _ in sinks(self.REL, src)])

    def test_throw_assert_and_comments_are_not_reported(self):
        src = (
            f'// {ZH}\n'
            f'void a() {{ throw std::runtime_error("{ZH}"); }}\n'
            f'static_assert(sizeof(int) == 4, "{ZH}");\n'
            f'const char* kTip = "{ZH}";\n'
        )
        self.assertEqual([], sinks(self.REL, src))

    def test_tests_and_generated_sources_are_skipped(self):
        src = f'void a() {{ LOG_ERROR << "{ZH}"; }}\n'
        self.assertEqual([], sinks("cpp/tests/bag_test/demo_test.cpp", src))
        self.assertEqual([], sinks("cpp/generated/proto/demo.pb.cc", src))


class JavaTest(unittest.TestCase):
    REL = "java/gateway_node/src/main/java/com/game/gateway/Demo.java"

    def test_logger_and_console_calls_are_reported(self):
        src = (
            "class Demo {\n"
            f'  void a() {{ log.warn("{ZH} {{}}", x); }}\n'
            f'  void b() {{ System.err.println("{ZH}"); }}\n'
            "}\n"
        )
        self.assertEqual([2, 3], [line for line, _ in sinks(self.REL, src)])

    def test_exceptions_and_test_sources_are_not_reported(self):
        src = f'class Demo {{ void a() {{ throw new IllegalStateException("{ZH}"); }} }}\n'
        self.assertEqual([], sinks(self.REL, src))
        logged = f'class Demo {{ void a() {{ log.info("{ZH}"); }} }}\n'
        self.assertEqual([], sinks("java/gateway_node/src/test/java/com/game/gateway/DemoTest.java", logged))


class PythonTest(unittest.TestCase):
    REL = "tools/scripts/demo.py"

    def test_console_logging_exit_and_local_wrappers_are_reported(self):
        src = (
            "import logging, sys\n"
            "logger = logging.getLogger(__name__)\n"
            "def fail(message):\n"
            "    sys.exit(f'[ABORT] {message}')\n"
            f'print("{ZH}")\n'
            f'logger.warning("{ZH}")\n'
            f'sys.exit("{ZH}")\n'
            f'fail("{ZH}")\n'
            f'print("x", file=sys.stderr, sep="{ZH}")\n'
        )
        self.assertEqual([5, 6, 7, 8, 9], [line for line, _ in sinks(self.REL, src)])

    def test_raise_file_output_docstrings_and_help_are_not_reported(self):
        src = (
            f'"""{ZH}"""\n'
            "import argparse\n"
            f"# {ZH}\n"
            "def a(fh):\n"
            f'    print("{ZH}", file=fh)\n'
            f'    raise ValueError("{ZH}")\n'
            "parser = argparse.ArgumentParser()\n"
            f'parser.add_argument("--x", help="{ZH}")\n'
            f'ROWS = [("{ZH}", 1)]\n'
        )
        self.assertEqual([], sinks(self.REL, src))

    def test_tests_and_archived_tools_are_skipped(self):
        src = f'print("{ZH}")\n'
        self.assertEqual([], sinks("tools/scripts/tests/test_demo.py", src))
        self.assertEqual([], sinks("tools/archived/demo.py", src))


class PowerShellTest(unittest.TestCase):
    REL = "tools/scripts/demo.ps1"

    def test_output_cmdlets_are_reported_including_continued_statements(self):
        src = (
            f"Write-Host '{ZH}'\n"
            f'if ($x) {{ Write-Warning "{ZH}: $x" }}\n'
            "Write-Warning ($summary + ': prefix ' +\n"
            f"    '{ZH}')\n"
            "Write-Host `\n"
            f'    "{ZH}"\n'
            f'Write-Host "a $(if ($y) {{ "{ZH}" }}) b"\n'
        )
        self.assertEqual([1, 2, 4, 6, 7], [line for line, _ in sinks(self.REL, src)])

    def test_throw_assignments_comments_and_next_statements_are_not_reported(self):
        src = (
            f"# {ZH}\n"
            f"<# {ZH}\n{ZH} #>\n"
            f'throw "{ZH}"\n'
            f"$reason = '{ZH}'\n"
            "Write-Host 'ok'\n"
            f"$next = '{ZH}'\n"
            f"Write-Error '{ZH}'\n"
            "Write-Host @'\n"
            "plain english here-string\n"
            "'@\n"
        )
        self.assertEqual([], sinks(self.REL, src))

    def test_here_string_passed_to_write_host_is_reported(self):
        src = "Write-Host @\"\n" f"{ZH}\n" "\"@\n"
        self.assertEqual([1], [line for line, _ in sinks(self.REL, src)])


class ShellTest(unittest.TestCase):
    REL = "tools/scripts/demo.sh"

    def test_echo_and_printf_lines_are_reported(self):
        src = (
            "#!/usr/bin/env bash\n"
            f"echo '{ZH}' >&2\n"
            f'[ -f "$x" ] || {{ echo "{ZH}: $x" >&2; exit 1; }}\n'
            f"printf '%s\\n' '{ZH}'\n"
        )
        self.assertEqual([2, 3, 4], [line for line, _ in sinks(self.REL, src)])

    def test_comments_heredocs_and_dockerfile_rules(self):
        src = (
            f"# {ZH}\n"
            "cat > \"$cfg\" <<EOF\n"
            f"echo {ZH}\n"
            "EOF\n"
            f"value='{ZH}'  # {ZH}\n"
        )
        self.assertEqual([], sinks(self.REL, src))
        docker = f'RUN test -x /bin/app || (echo "{ZH}" && exit 1)\n'
        self.assertEqual([1], [line for line, _ in sinks("deploy/k8s/Dockerfile.go-svc", docker)])


class AllowlistTest(unittest.TestCase):
    def test_matching_entry_suppresses_and_unused_entry_is_stale(self):
        findings = CHECKER.scan_file("tools/scripts/demo.py", f'print("{ZH}")\nprint("other {ZH}")\n')
        entries = [
            CHECKER.AllowEntry("tools/scripts/demo.py", "other", "demo reason", 1),
            CHECKER.AllowEntry("tools/scripts/gone.py", "x", "fixed already", 2),
        ]
        remaining, stale = CHECKER.apply_allowlist(findings, entries)
        self.assertEqual([1], [f.line for f in remaining])
        self.assertEqual(["tools/scripts/gone.py"], [e.path for e in stale])

    def test_malformed_line_is_rejected(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "allow.txt"
            path.write_text("# header\ntools/scripts/demo.py\tonly-two-columns\n", encoding="utf-8")
            with self.assertRaises(ValueError):
                CHECKER.load_allowlist(path)

    def test_repository_allowlist_parses(self):
        CHECKER.load_allowlist(REPO / CHECKER.ALLOWLIST_REL)


if __name__ == "__main__":
    unittest.main()
