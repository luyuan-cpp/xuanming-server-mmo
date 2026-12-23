"""check_account_deletion_inventory.py 的用例:在临时目录里搭一棵小仓库树,不碰真仓库。"""
from __future__ import annotations

import sys
import tempfile
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import check_account_deletion_inventory as guard  # noqa: E402

PROTO = '''message Mail {
  option (OptionTableName) = "mail_message";
  uint64 mail_id = 1;
  uint64 receiver_player_id = 2;
}
message Board {
  option(OptionTableName) = "rank_board";
  uint64 board_id = 1;
}
message NotATable {
  string account = 1;
}
'''
GO = '''package store

const ddl = "CREATE TABLE IF NOT EXISTS channel_identity (" +
	"login VARBINARY(191) NOT NULL," +
	"open_id VARCHAR(191) NOT NULL," +
	"PRIMARY KEY(login)) ENGINE=InnoDB"
'''


class InventoryTest(unittest.TestCase):
    def run_check(self, section: str, not_player_data: dict[str, str] | None = None, extra: dict[str, str] | None = None) -> list[str]:
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            files = {'proto/mail.proto': PROTO, 'go/data/ddl.go': GO, 'go/data/ddl_test.go': GO.replace('channel_identity', 'only_in_test'),
                     guard.INVENTORY: f'### 6.1 原则\n`outside`\n### 6.2 清单\n{section}\n### 6.3 帮主\n`mail_message`\n', **(extra or {})}
            for name, content in files.items():
                (root / name).parent.mkdir(parents=True, exist_ok=True)
                (root / name).write_text(content, encoding='utf-8')
            return guard.check(root, not_player_data or {})

    def test_listed_tables_pass(self):
        self.assertEqual(self.run_check('`mail_message` 与 `channel_identity.open_id`'), [])

    def test_unlisted_tables_are_reported_with_their_columns(self):
        problems = self.run_check('没有点名,只在别的小节里写过')
        self.assertEqual(len(problems), 2, problems)
        self.assertIn('channel_identity holds open_id', problems[0])
        self.assertIn('mail_message holds receiver_player_id', problems[1])

    def test_a_name_without_backticks_is_not_a_classification(self):
        self.assertEqual(len(self.run_check('mail_message channel_identity')), 2)

    def test_a_family_can_be_listed_by_prefix(self):
        self.assertEqual(self.run_check('`mail_*`、`channel_*`'), [])

    def test_registered_tables_pass_and_stale_registrations_fail(self):
        self.assertEqual(self.run_check('`mail_message`', {'channel_identity': '测试'}), [])
        self.assertEqual(self.run_check('`mail_message`、`channel_identity`', {'gone': '测试'}), ['stale registration, no such table any more: gone'])

    def test_sql_files_are_scanned(self):
        sql = {'deploy/mysql-init/a.sql': 'CREATE TABLE IF NOT EXISTS whitelist (\n  id BIGINT PRIMARY KEY,\n  account_id BIGINT NOT NULL\n) ENGINE=InnoDB;\n'}
        self.assertEqual(self.run_check('`mail_message`、`channel_identity`', extra=sql),
                         ['deploy/mysql-init/a.sql: table whitelist holds account_id but is not classified in docs/design/account-deletion.md section 6.2'])

    def test_the_repository_is_clean(self):
        self.assertEqual(guard.check(Path(__file__).resolve().parents[3], guard.NOT_PLAYER_DATA), [])


if __name__ == '__main__':
    unittest.main()
