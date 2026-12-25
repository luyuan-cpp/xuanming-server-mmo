"""check_sql_read_bounds_and_row_locks.py(读量上界、先查再插、成批改、两个列的 OR、扔掉的错误守卫)的单元测试;在临时目录里搭一棵小树,不扫真仓库。

全量检查由 CI 直接运行 tools/scripts/check_sql_read_bounds_and_row_locks.py 完成;这里钉住哪种写法算、哪种不算,以及登记的两个方向都会红。
"""

import importlib.util
from pathlib import Path
import tempfile
import unittest


REPO = Path(__file__).resolve().parents[3]
SPEC = importlib.util.spec_from_file_location("check_sql_read_bounds_and_row_locks", REPO / "tools/scripts/check_sql_read_bounds_and_row_locks.py")
CHECKER = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(CHECKER)


def func(body, name="Save"):
    return f"package a\n\nfunc (s *Store) {name}(ctx context.Context) error {{\n{body}\n}}\n"


LOCK = '\tq("SELECT n FROM quota WHERE player_id=? FOR UPDATE", id)\n'
INSERT = '\tx("INSERT INTO quota(player_id,n) VALUES(?,?)", id, n)\n'


class AggregateTest(unittest.TestCase):
    def test_reads_that_grow_with_the_whole_server(self):
        for sql in ("SELECT COUNT(*) FROM op WHERE status=1", "SELECT MIN(created_ms) FROM op WHERE state IN(2,3) AND due_ms<=?",
                    "SELECT SUM(n) FROM tally WHERE season_id=? AND kind=?", "SELECT COUNT(*) FROM op WHERE owner_id=0 AND kind=1",
                    "SELECT DISTINCT zone_id FROM guild WHERE zone_id>?"):
            self.assertTrue(CHECKER.unbounded(sql), sql)

    def test_reads_with_a_bound(self):
        for sql in ("SELECT COUNT(*) FROM op WHERE player_id=? AND day_key=?", "SELECT COUNT(*) FROM (SELECT 1 FROM op WHERE status=1 LIMIT ?) AS head",
                    "SELECT COUNT(*) FROM op o WHERE o.battle_id IN( {sqlPlaceholders} {ids} )", "SELECT COUNT(*) FROM meta WHERE id=1",
                    "SELECT id FROM op WHERE status=1", "SELECT DISTINCT zone_id FROM op WHERE player_id=?", "friend count differs (check: SELECT COUNT(*) FROM friend)"):
            self.assertFalse(CHECKER.unbounded(sql), sql)


class ReadThenInsertTest(unittest.TestCase):
    def found(self, source):
        return [(function, table) for function, table, _ in CHECKER.read_then_insert(source)]

    def test_lock_does_not_help_when_the_row_is_missing(self):
        self.assertEqual(self.found(func(LOCK + INSERT)), [("Save", "quota")])
        self.assertEqual(self.found(func(LOCK.replace(" FOR UPDATE", "") + INSERT)), [("Save", "quota")])

    def test_table_name_from_a_constant(self):
        body = '\tq("SELECT n FROM `"+quotaTable+"` WHERE id=?", id)\n\tx("INSERT IGNORE INTO `"+quotaTable+"` (id) VALUES (?)", id)\n'
        self.assertEqual(self.found(func(body)), [("Save", "{quotaTable}")])

    def test_insert_first_then_lock_is_the_fix(self):
        self.assertEqual(self.found(func(INSERT + LOCK)), [])
        self.assertEqual(self.found(func('\tlockRowTx(ctx, tx,\n\t\t"SELECT n FROM quota WHERE id=? FOR UPDATE",\n\t\t"INSERT INTO quota(id) VALUES(?)", key)\n')), [])

    def test_functions_are_judged_one_by_one(self):
        self.assertEqual(self.found(func(LOCK, "Load") + func(INSERT, "Save")), [])

    def test_a_code_block_after_an_empty_string_is_not_part_of_the_string(self):
        self.assertEqual(self.found(func('\tif name == "" {\n\t\treturn nil\n\t}\n' + LOCK + INSERT)), [("Save", "quota")])


class BatchLockTest(unittest.TestCase):
    def test_one_statement_that_locks_many_rows(self):
        for sql in ("UPDATE ticket SET state=4 WHERE state=1 AND mode=? LIMIT ?", "DELETE FROM log WHERE shard=? AND created_ms<? LIMIT ?",
                    "SELECT player_id FROM ticket WHERE state=1 ORDER BY player_id LIMIT 16 FOR UPDATE",
                    "SELECT score FROM rank WHERE board_id=? AND entity_id IN ( {placeholders} {ids} ) FOR UPDATE",
                    "UPDATE mail SET deleted_ms=? WHERE player_id=? AND mail_id IN (? {strings} {Repeat} ,? )",
                    "DELETE FROM intent WHERE (player_id,request_id) IN ( {keys} ) AND state=5",
                    "INSERT INTO rank(id,score) VALUES {rows} {n} ON DUPLICATE KEY UPDATE score=VALUES(score)"):
            self.assertTrue(CHECKER._BATCH_LOCK.match(sql), sql)
        for sql in ("UPDATE ticket SET state=4 WHERE player_id=? AND state=1", "SELECT player_id FROM ticket WHERE state=1 LIMIT ?",
                    "SELECT player_id FROM ticket WHERE player_id=? AND state IN(1,2) FOR UPDATE",
                    "SELECT id FROM game WHERE side_id=? AND state IN( {states} ) ORDER BY round LIMIT 1 FOR UPDATE",
                    "UPDATE op SET state=3 WHERE op_id=? AND state IN (?,?)", "INSERT INTO log(id,at) VALUES {rows}",
                    "INSERT INTO rank(id,score) VALUES( {marks} ) ON DUPLICATE KEY UPDATE score=VALUES(score)"):
            self.assertFalse(CHECKER._BATCH_LOCK.match(sql), sql)


class EitherColumnTest(unittest.TestCase):
    def test_either_side_is_a_different_key(self):
        for sql in ("SELECT id FROM battle WHERE season_id=? AND (side_a=? OR side_b=?) AND state IN(1,2)", "SELECT id FROM battle WHERE side_a=? OR side_b=?",
                    "SELECT id FROM battle WHERE (side_a IN( {marks} {ids} ) OR side_b IN( {marks} {ids} )) AND state=1", "(from_player = ? OR to_player = ?)",
                    "UPDATE battle SET state=3 WHERE (side_a=? AND state=1) OR (side_b=? AND state=2)"):
            self.assertTrue(CHECKER.either_column(sql), sql)

    def test_a_key_shared_by_every_branch_or_no_key_at_all(self):
        for sql in ("SELECT 1 FROM friend WHERE (player_id=? AND friend_id=?) OR (player_id=? AND friend_id=?)", "SELECT id FROM op WHERE owner_id=? AND (end_ms=0 OR end_ms>?)",
                    "SELECT id FROM op WHERE owner_id=? AND (due_ms>? OR (due_ms=? AND op_id>?))", "SELECT id FROM bounty WHERE zone_id=? AND (public_board=1 OR issuer_id=?)",
                    "(SELECT id FROM battle WHERE side_a=? LIMIT ?) UNION ALL (SELECT id FROM battle WHERE side_b=? LIMIT ?)", "SELECT id FROM op ORDER BY owner_id"):
            self.assertFalse(CHECKER.either_column(sql), sql)


class DroppedErrorTest(unittest.TestCase):
    def test_a_failed_call_that_looks_like_nothing_there(self):
        for line in ("rivals, _ := l.war.Repo.ListRivals(ctx, guildID)", "_ = store.Finish(ctx, f, true)", "_, _ = tx.ExecContext(ctx, statement, id)",
                     "if g, _ := l.repo.GetGuild(l.ctx, id); g != nil {", "raw, _ := s.rdb.Get(lookupCtx, key).Result()",
                     "resp, _ := s.GuildClient.GetPlayerGuild(\n\t\tctx, in)",
                     'if err := s.DB.QueryRowContext(ctx, "SELECT ...").Scan(&n); err == nil && n > 0 {\n\t\tuse(n)\n\t}'):
            self.assertEqual(len(list(CHECKER.dropped_errors(func("\t" + line)))), 1, line)

    def test_errors_that_are_looked_at_and_calls_that_reach_no_store(self):
        for line in ("rivals, err := l.war.Repo.ListRivals(ctx, guildID)", "defer func() { _ = tx.Rollback() }()", "md, _ := metadata.FromIncomingContext(ctx)",
                     "if g, err := l.repo.GetGuild(ctx, id); err != nil {\n\t\treturn err\n\t}",
                     "if g, err := l.repo.GetGuild(ctx, id); err == nil {\n\t\tuse(g)\n\t} else {\n\t\treturn err\n\t}"):
            self.assertEqual(list(CHECKER.dropped_errors(func("\t" + line))), [], line)


class CheckTest(unittest.TestCase):
    def problems(self, files, aggregates=None, inserts=None, batches=None, either_columns=None, dropped=None):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        root = Path(tmp.name)
        for rel, text in files.items():
            path = root / rel
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(text, encoding="utf-8")
        return CHECKER.check(root, aggregates or {}, inserts or {}, batches or {}, either_columns or {}, dropped or {})

    def assert_one(self, problems, *needles):
        self.assertEqual(len(problems), 1, problems)
        for needle in needles:
            self.assertIn(needle, problems[0])

    def test_every_rule_is_reported_until_registered(self):
        count = {"go/a.go": func('\tq("SELECT COUNT(*) FROM op WHERE status=?", 1)')}
        self.assert_one(self.problems(count), "go/a.go:4", "without an upper bound")
        self.assertEqual(self.problems(count, aggregates={("go/a.go", "FROM op WHERE status=?"): "bounded"}), [])
        insert = {"go/a.go": func(LOCK + INSERT)}
        self.assert_one(self.problems(insert), "go/a.go:4", "Save reads quota")
        self.assertEqual(self.problems(insert, inserts={("go/a.go", "Save", "quota"): "ordered"}), [])
        batch = {"go/a.go": func('\tx("DELETE FROM log WHERE shard=?"+\n\t\t" AND created_ms<? LIMIT ?", shard, cutoff, n)')}
        self.assert_one(self.problems(batch), "go/a.go:4", "one statement locks many rows")
        self.assertEqual(self.problems(batch, batches={("go/a.go", "DELETE FROM log"): "insert only"}), [])
        either = {"go/a.go": func('\tq("SELECT id FROM battle WHERE side_a=?"+\n\t\t" OR side_b=?", id, id)')}
        self.assert_one(self.problems(either), "go/a.go:4", "either of two columns")
        self.assertEqual(self.problems(either, either_columns={("go/a.go", "FROM battle"): "tiny table"}), [])
        dropped = {"go/a.go": func("\tnames, _ := s.repo.Names(ctx, ids)")}
        self.assert_one(self.problems(dropped), "go/a.go:4", "the error is thrown away")
        self.assertEqual(self.problems(dropped, dropped={("go/a.go", "s.repo.Names(ctx"): "display only"}), [])

    def test_stale_registration_is_reported(self):
        clean = {"go/a.go": func("\treturn nil")}
        self.assert_one(self.problems(clean, aggregates={("go/a.go", "FROM op"): "bounded"}), "stale registration")
        self.assert_one(self.problems(clean, inserts={("go/a.go", "Save", "quota"): "ordered"}), "stale registration")
        self.assert_one(self.problems(clean, batches={("go/a.go", "DELETE FROM log"): "insert only"}), "stale registration")
        self.assert_one(self.problems(clean, either_columns={("go/a.go", "FROM battle"): "tiny table"}), "stale registration")
        self.assert_one(self.problems(clean, dropped={("go/a.go", "s.repo.Names(ctx"): "display only"}), "stale registration")

    def test_tests_vendor_and_generated_code_are_skipped(self):
        bad = func(LOCK + INSERT)
        self.assertEqual(self.problems({"go/a_test.go": bad, "go/x/vendor/b/a.go": bad, "go/a.pb.go": bad, "go/x/storetest/a.go": bad}), [])


if __name__ == "__main__":
    unittest.main()
