"""check_launch_irreversible_parameters.py(上线后改不了的参数守卫)的单元测试;在临时目录里搭一棵小树,不扫真仓库。

全量检查由 CI 直接运行 tools/scripts/check_launch_irreversible_parameters.py 完成;这里钉住脚本头注释里的六条判定各自会红。
"""

import importlib.util
from pathlib import Path
import tempfile
import unittest


REPO = Path(__file__).resolve().parents[3]
SPEC = importlib.util.spec_from_file_location(
    "check_launch_irreversible_parameters", REPO / "tools/scripts/check_launch_irreversible_parameters.py")
CHECKER = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(CHECKER)

SOURCE = "go/a/shard.go"
REGISTRY = [("1.1", SOURCE, r"const Shards = 64\b")]
ROW = "| **1.1 片数** | 64 片。`go/a/shard.go` 的 `Shards` | 理由 | `TestShardsGolden` | **永不** |\n"
CLEAN = {
    CHECKER.DOC: ROW,
    SOURCE: "package a\n\nconst Shards = 64\n",
    "go/a/shard_test.go": "package a\n\nfunc TestShardsGolden(t *testing.T) {}\n",
}


class CheckTest(unittest.TestCase):
    def problems(self, files, registry=REGISTRY):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        root = Path(tmp.name)
        for rel, text in files.items():
            path = root / rel
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(text, encoding="utf-8")
        return CHECKER.check(root, registry)

    def assert_one(self, problems, *needles):
        self.assertEqual(len(problems), 1, problems)
        for needle in needles:
            self.assertIn(needle, problems[0])

    def test_consistent_tree_is_clean(self):
        self.assertEqual(self.problems(CLEAN), [])

    def test_changed_value_is_reported(self):
        self.assert_one(self.problems({**CLEAN, SOURCE: "package a\n\nconst Shards = 128\n"}), "row 1.1", SOURCE, "0 time(s)")

    def test_missing_source_file_is_reported(self):
        files = {rel: text for rel, text in CLEAN.items() if rel != SOURCE}
        problems = self.problems(files)  # 登记的文件没了,总表引用的路径也跟着不存在:两条都报
        self.assertEqual(len(problems), 2, problems)
        self.assertIn("row 1.1: " + SOURCE + " is missing", problems[0])
        self.assertIn("cites " + SOURCE + ", which does not exist", problems[1])

    def test_match_count_is_exact(self):
        registry = [("1.1", SOURCE, r"const Shards = 64\b", 2)]
        self.assert_one(self.problems(CLEAN, registry), "1 time(s), expected 2")

    def test_zero_count_means_must_not_appear(self):
        registry = REGISTRY + [("1.1", SOURCE, r"const Legacy\b", 0)]
        self.assertEqual(self.problems(CLEAN, registry), [])
        with_legacy = {**CLEAN, SOURCE: CLEAN[SOURCE] + "const Legacy = 1\n"}
        self.assert_one(self.problems(with_legacy, registry), "row 1.1", "1 time(s), expected 0")

    def test_no_proto_may_declare_nonclustered(self):
        proto = "proto/x/x_table.proto"
        declared = "message T {\n  option (OptionTiDBNonclusteredPK) = true;\n}\n"
        self.assert_one(self.problems({**CLEAN, proto: declared}), "row 1.11", proto)
        mentioned = "// 注释里提到 OptionTiDBNonclusteredPK 不算\nmessage T {}\n"
        self.assertEqual(self.problems({**CLEAN, proto: mentioned}), [])
        # 审过的例外:REGISTRY 给这个文件登记了次数,就按登记的次数核,不再按 0 次报
        registry = REGISTRY + [("1.1", proto, CHECKER._NONCLUSTERED_OPTION, 1)]
        row = ROW.replace("`go/a/shard.go`", "`go/a/shard.go`、`" + proto + "`")
        self.assertEqual(self.problems({**CLEAN, CHECKER.DOC: row, proto: declared}, registry), [])

    def test_table_and_registry_cover_each_other(self):
        extra_row = ROW + "| **1.2 另一行** | `go/a/shard.go` | 理由 | 无 | **永不** |\n"
        self.assert_one(self.problems({**CLEAN, CHECKER.DOC: extra_row}), "row 1.2", "REGISTRY pins nothing")
        registry = REGISTRY + [("9.9", SOURCE, r"package a")]
        self.assert_one(self.problems(CLEAN, registry), "row 9.9", "has no such row")

    def test_row_must_name_the_registered_file(self):
        row = ROW.replace("`go/a/shard.go`", "`shard.go`")
        self.assert_one(self.problems({**CLEAN, CHECKER.DOC: row}), "row 1.1", "does not name " + SOURCE)

    def test_cited_paths_and_go_tests_must_exist(self):
        cites_gone_file = ROW + "\n另见 `go/a/gone.go`。\n"
        self.assert_one(self.problems({**CLEAN, CHECKER.DOC: cites_gone_file}), "go/a/gone.go", "does not exist")
        files = {rel: text for rel, text in CLEAN.items() if not rel.endswith("_test.go")}
        self.assert_one(self.problems(files), "TestShardsGolden", "no _test.go")

    def test_missing_table_is_reported(self):
        files = {rel: text for rel, text in CLEAN.items() if rel != CHECKER.DOC}
        self.assert_one(self.problems(files), CHECKER.DOC, "is missing")


if __name__ == "__main__":
    unittest.main()
