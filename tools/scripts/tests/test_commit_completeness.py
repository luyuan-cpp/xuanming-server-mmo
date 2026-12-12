"""check_commit_completeness.py(提交完整性守卫)的单元测试;只喂内存里的文件表,不扫仓库。

全量扫描由 CI 直接运行 tools/scripts/check_commit_completeness.py 完成;这里钉住三条规则各自认得出 2026-12-10
那次的形状(被忽略的生成目录、落后的 vendor 副本、索引里的大写文件名),并且对正常的仓库不误报。
"""

import importlib.util
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest


REPO = Path(__file__).resolve().parents[3]
SPEC = importlib.util.spec_from_file_location("check_commit_completeness", REPO / "tools/scripts/check_commit_completeness.py")
CHECKER = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(CHECKER)

CHAT_MAIN = 'package main\n\nimport (\n\t"fmt"\n\n\tgame "chat/generated/pb/game"\n\t"proto/common"\n\t_ "shared/clockcheck"\n)\n\nfunc main() {}\n'
ROBOT_MAIN = 'package main\n\nimport "proto/common"\nimport "github.com/x/y"\n\nvar text = `\nimport "not/an/import"\n`\n'
ROBOT_MOD = "module robot\n\nreplace (\n\tproto => ../go/proto\n\tshared => ../go/shared\n)\n"


def tree():
    return {
        "go/chat/go.mod": "module chat\n\nreplace proto => ../proto\n\nreplace shared => ../shared\n",
        "go/chat/chat.go": CHAT_MAIN,
        "go/chat/generated/pb/game/message_id.go": "package game\n",
        "go/proto/go.mod": "module proto\n",
        "go/proto/common/common.pb.go": "package common\n",
        "go/shared/go.mod": "module shared\n\nreplace proto => ../proto\n",
        "go/shared/clockcheck/clockcheck.go": "package clockcheck\n",
        "robot/go.mod": ROBOT_MOD,
        "robot/main.go": ROBOT_MAIN,
        "robot/vendor/modules.txt": "# proto v0.0.0 => ../go/proto\n",
        "robot/vendor/proto/common/common.pb.go": "package common\n",
        "robot/vendor/github.com/x/y/y.go": "package y\n",
    }


class MissingGoPackagesTest(unittest.TestCase):
    def check(self, files):
        return CHECKER.missing_go_packages(list(files), files.__getitem__)

    def test_complete_tree_has_no_findings(self):
        self.assertEqual([], self.check(tree()))

    def test_ignored_generated_package_is_reported(self):
        files = tree()
        del files["go/chat/generated/pb/game/message_id.go"]
        self.assertEqual(
            ['go/chat/chat.go: imports "chat/generated/pb/game" but go/chat/generated/pb/game/ has no committed non-test .go file'],
            self.check(files))

    def test_package_with_only_test_files_does_not_count(self):
        files = tree()
        del files["go/shared/clockcheck/clockcheck.go"]
        files["go/shared/clockcheck/clockcheck_test.go"] = "package clockcheck\n"
        self.assertEqual(1, len(self.check(files)))

    def test_vendored_module_resolves_inside_vendor(self):
        files = tree()
        del files["robot/vendor/proto/common/common.pb.go"]
        del files["robot/vendor/github.com/x/y/y.go"]
        self.assertEqual(
            ['robot/main.go: imports "proto/common" but robot/vendor/proto/common/ has no committed non-test .go file',
             'robot/main.go: imports "github.com/x/y" but robot/vendor/github.com/x/y/ has no committed non-test .go file'],
            self.check(files))

    def test_text_after_the_first_declaration_is_not_parsed_as_imports(self):
        self.assertEqual(["proto/common", "github.com/x/y"], CHECKER.parse_imports(ROBOT_MAIN))


class StaleVendorCopiesTest(unittest.TestCase):
    def check(self, files):
        return CHECKER.stale_vendor_copies(list(files), files.__getitem__, lambda p: files[p].replace("\r\n", "\n"))

    def test_identical_copy_passes_and_line_endings_do_not_matter(self):
        files = tree()
        files["robot/vendor/proto/common/common.pb.go"] = "package common\r\n"
        self.assertEqual([], self.check(files))

    def test_changed_source_and_removed_source_are_reported(self):
        files = tree()
        files["go/proto/common/common.pb.go"] = "package common\n\ntype OrderState int32\n"
        files["robot/vendor/proto/gone/gone.pb.go"] = "package gone\n"
        self.assertEqual(
            ["robot/vendor/proto/common/common.pb.go: differs from go/proto/common/common.pb.go",
             "robot/vendor/proto/gone/gone.pb.go: no such file in go/proto/ any more"],
            self.check(files))


class CaseMismatchesTest(unittest.TestCase):
    DISK = {"": {"generated"}, "generated": {"tables"}, "generated/tables": {"attributepool.json", "item.json"}}

    def test_index_name_in_another_case_is_reported_once(self):
        tracked = ["generated/tables/AttributePool.json", "generated/tables/item.json", "generated/tables/deleted.json"]
        self.assertEqual(
            ["generated/tables/AttributePool.json: the index says 'AttributePool.json' but the name on disk is 'attributepool.json'"],
            CHECKER.case_mismatches(tracked, self.DISK.get))

    def test_directory_case_is_checked_too(self):
        self.assertEqual(
            ["Generated: the index says 'Generated' but the name on disk is 'generated'"],
            CHECKER.case_mismatches(["Generated/tables/item.json", "Generated/tables/attributepool.json"], self.DISK.get))


class StagedModeTest(unittest.TestCase):
    """--staged 查的是暂存区:提交前钩子要拦的正是「文件在磁盘上、却没 git add」。在临时目录里建一个真 git 仓库。"""

    def setUp(self):
        self.repo = Path(tempfile.mkdtemp(prefix="commit-completeness-"))
        self.addCleanup(shutil.rmtree, self.repo, ignore_errors=True)
        self.git("init", "-q")
        for path, text in tree().items():
            target = self.repo / path
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_bytes(text.encode("utf-8"))

    def git(self, *args):
        subprocess.run(["git", "-C", str(self.repo), *args], check=True, capture_output=True)

    def findings(self, staged):
        return {title[0]: problems for title, problems in CHECKER.collect_findings(self.repo, staged)[1].items()}

    def test_unstaged_package_passes_the_worktree_mode_but_fails_the_staged_mode(self):
        self.git("add", "--", ".", ":!go/chat/generated")
        self.assertEqual({"A": [], "B": [], "C": []}, self.findings(staged=False))
        self.assertEqual(
            ['go/chat/chat.go: imports "chat/generated/pb/game" but go/chat/generated/pb/game/ has no committed non-test .go file'],
            self.findings(staged=True)["A"])

    def test_staged_vendor_copy_is_compared_with_the_staged_source(self):
        self.git("add", "-A")
        (self.repo / "go/proto/common/common.pb.go").write_bytes(b"package common\n\ntype OrderState int32\n")
        self.assertEqual([], self.findings(staged=True)["B"], "源目录改了但还没暂存:这次提交里两边仍一致")
        self.git("add", "go/proto/common/common.pb.go")
        self.assertEqual(["robot/vendor/proto/common/common.pb.go: differs from go/proto/common/common.pb.go"],
                         self.findings(staged=True)["B"])


if __name__ == "__main__":
    unittest.main()
