"""check_hot_tail_indexes.py(末尾热点索引守卫)的单元测试;在临时目录里搭一棵小树,不扫真仓库。

全量检查由 CI 直接运行 tools/scripts/check_hot_tail_indexes.py 完成;这里钉住哪种形状算、哪种不算,以及登记的两个方向都会红。
"""

import importlib.util
from pathlib import Path
import tempfile
import unittest


REPO = Path(__file__).resolve().parents[3]
SPEC = importlib.util.spec_from_file_location("check_hot_tail_indexes", REPO / "tools/scripts/check_hot_tail_indexes.py")
CHECKER = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(CHECKER)


def table(name, index, primary="order_id"):
    return (f'message Row {{\n  option(OptionTableName) = "{name}";\n  option(OptionPrimaryKey) = "{primary}";\n'
            f'  // option(OptionIndex) = "status,created_ms"; 注释里的不算\n  option (OptionIndex) = "{index}";\n  uint64 order_id = 1;\n}}\n')


class ShapeTest(unittest.TestCase):
    def test_few_values_then_time_is_a_hot_tail(self):
        for columns in ("created_ms", "status,updated_ms", "kind,status,expires_ms,order_id", "period_key", "season_id,created_ms",
                        "item_config_id,settled_at", "status,mall_due,next_attempt_ms"):
            self.assertTrue(CHECKER.hot_tail(columns.split(",")), columns)

    def test_a_scattering_column_before_the_time_is_fine(self):
        for columns in ("work_shard,status,updated_ms", "player_id,created_ms", "order_hi,order_lo,created_ms", "content_hash,accepted_ms",
                        "zone_id,status,ends_at_ms", "stream_key,state,accepted_ms", "status,order_id,created_ms"):
            self.assertFalse(CHECKER.hot_tail(columns.split(",")), columns)

    def test_a_key_without_time_is_not_judged(self):
        for columns in ("status", "market_zone,status,price_fen", "kind,status,order_id"):
            self.assertFalse(CHECKER.hot_tail(columns.split(",")), columns)


class CheckTest(unittest.TestCase):
    def problems(self, files, judged=None):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        root = Path(tmp.name)
        for rel, text in {"proto/a.proto": "", "go/a.go": "package a\n", **files}.items():
            path = root / rel
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(text, encoding="utf-8")
        return CHECKER.check(root, judged or {})

    def assert_one(self, problems, *needles):
        self.assertEqual(len(problems), 1, problems)
        for needle in needles:
            self.assertIn(needle, problems[0])

    def test_unregistered_proto_index_is_reported(self):
        files = {"proto/a.proto": table("orders", "player_id;status,updated_ms")}
        self.assert_one(self.problems(files), "proto/a.proto", "(status,updated_ms)", "table orders")
        self.assertEqual(self.problems(files, {("orders", "status,updated_ms"): "bounded"}), [])

    def test_primary_and_unique_keys_count_too(self):
        self.assert_one(self.problems({"proto/a.proto": table("orders", "player_id", primary="created_ms,order_id")}), "(created_ms,order_id)")

    def test_sharded_index_is_clean(self):
        self.assertEqual(self.problems({"proto/a.proto": table("orders", "work_shard,status,updated_ms")}), [])

    def test_stale_registration_is_reported(self):
        self.assert_one(self.problems({"proto/a.proto": table("orders", "player_id")}, {("orders", "status,updated_ms"): "bounded"}),
                        "no longer declared")

    def test_hand_written_ddl_is_scanned(self):
        ddl = ('package a\n\nconst ddl = "CREATE TABLE IF NOT EXISTS `log` (id BIGINT, note VARCHAR(64)," +\n'
               '\t" PRIMARY KEY (id), KEY `idx_day` (`state`, `created_at`(3)))"\n')
        self.assert_one(self.problems({"go/a.go": ddl}), "go/a.go", "(state,created_at)", "table log")
        self.assertEqual(self.problems({"go/a_test.go": ddl, "go/vendor/x/a.go": ddl, "go/a.pb.go": ddl}), [])


if __name__ == "__main__":
    unittest.main()
