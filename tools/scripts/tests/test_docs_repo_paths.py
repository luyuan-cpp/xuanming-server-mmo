"""check_docs_repo_paths.py(AGENTS.md §9 文档盘符路径守卫)的单元测试;只喂内存里的文本,不扫仓库。

全量扫描由 CI 直接运行 tools/scripts/check_docs_repo_paths.py 完成;这里钉住「哪条路径认成哪个仓」
「写了正确的 GitHub 地址才算过」和两处例外文件。
"""

import importlib.util
from pathlib import Path
import unittest


REPO = Path(__file__).resolve().parents[3]
SPEC = importlib.util.spec_from_file_location("check_docs_repo_paths", REPO / "tools/scripts/check_docs_repo_paths.py")
CHECKER = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(CHECKER)


class MissingAddressesTest(unittest.TestCase):
    def test_checkout_paths_map_to_their_repository(self):
        cases = {
            r"cd F:\work\xuanming-ai-workspace\xuanming-server-mmo-cpp\go\match": CHECKER.THIS_REPO,
            "[a.py](file:///f:/work/xuanming-ai-workspace/xuanming-server-mmo-cpp/tools/a.py)": CHECKER.THIS_REPO,
            r"D:\luyuan\wuxingqitan\mmorpg\robot": CHECKER.THIS_REPO,
            r"E:\work\xuanming-server-mmo\cpp": CHECKER.THIS_REPO,
            r"E:\work\xuanming-server-mmo-team2\cpp": CHECKER.THIS_REPO,
            r'"title": "写死本机 Java 仓路径 D:\\luyuan\\xuanming-server-mmo,违反"': CHECKER.JAVA_REPO,
            r"F:\work\xuanming-ai-workspace\xuanming-server-mmo\PARITY.md": CHECKER.JAVA_REPO,
            r"D:\luyuan\mmorpg-client\Assets": CHECKER.CLIENT_REPO,
            r"E:\work\proto2mysql": CHECKER.PROTO2MYSQL_REPO,
            "F:/XuanMing-Server/pkg": CHECKER.PANDORA_REPO,
        }
        for line, repo in cases.items():
            with self.subTest(line=line):
                self.assertEqual(CHECKER.missing_addresses(line), {repo: [1]})

    def test_paths_outside_associated_repositories_are_ignored(self):
        for line in (
            r"输出放 D:\work\image\designs\guild-ui\01.png",
            r"C:\Users\someone\AppData\Roaming\Claude\side-session-notes\notes.md",
            r"本机 C:\Python314 未安装 pytest",
            "仓内相对路径 tools/balance_sim/run_all.py 不带盘符",
            "https://github.com/luyuan-cpp/xuanming-server-mmo",
            "F: 盘掉线",
        ):
            with self.subTest(line=line):
                self.assertEqual(CHECKER.missing_addresses(line), {})

    def test_only_the_matching_github_address_satisfies_the_rule(self):
        noted = "D:\\luyuan\\xuanming-server-mmo\\PARITY.md\n\n〔2026-12-08 更正:指 Java 仓 luyuan-java/xuanming-server-mmo〕\n"
        self.assertEqual(CHECKER.missing_addresses(noted), {})
        wrong_repo = "D:\\luyuan\\xuanming-server-mmo\\PARITY.md\n本仓 luyuan-cpp/xuanming-server-mmo\n"
        self.assertEqual(CHECKER.missing_addresses(wrong_repo), {CHECKER.JAVA_REPO: [1]})

    def test_excluded_files(self):
        for rel in ("docs/PROGRESS.md", "docs/stress/prev-summary-round12.txt",
                    "docs/stress/stress-45k-2026-05-30.prev-summary.txt"):
            with self.subTest(rel=rel):
                self.assertTrue(CHECKER.EXCLUDED.search(rel))
        for rel in ("docs/stress/stress-round12.md", "docs/design/progress.md"):
            with self.subTest(rel=rel):
                self.assertFalse(CHECKER.EXCLUDED.search(rel))


if __name__ == "__main__":
    unittest.main()
