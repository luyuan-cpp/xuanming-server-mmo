"""Go 的真库用例都要有人跑(docs/design/smoke-only-defect-gates.md §7 D)。

要连真库的用例没配地址就自己跳过,go test 照样是绿的。规则:带构建标签的测试,和「看环境变量决定跳不跳」的测试,
要么 tools/scripts/go_real_db_tests.py 的 SUITES 里有一组跑它,要么登记在 NOT_RUN,写明谁在什么时候跑。
红了:把用例的包和环境变量加进 SUITES;那里确实跑不了的才登记。这里只读源码,不起容器。
"""
import collections
import json
import posixpath
import re
import subprocess
import sys
import unittest
from pathlib import Path

REPO = Path(__file__).resolve().parents[3]
sys.path.insert(0, str(REPO / 'tools/scripts'))
import go_real_db_tests as runner  # noqa: E402

PLATFORMS = {'windows', 'linux', 'darwin', 'freebsd', 'unix'}


def build_tags(source):
    line = re.search(r'^//go:build (.+)$', source, re.M)
    return set(re.findall(r'\w+', line[1])) - PLATFORMS if line else set()


def skipped_by_environment(package):
    """package 是一个包的 {文件: 源码},返回哪些文件里有「看环境变量决定跳不跳」的用例。
    读变量和跳过常分在两个函数里,所以顺着同包的调用找:一条用例两样都走得到才算。"""
    functions = []
    for path, source in package.items():
        for body in re.split(r'^func ', source, flags=re.M)[1:]:
            functions.append((path, re.match(r'(?:\([^)]*\) )?(\w*)', body)[1], body, set(re.findall(r'(\w+)\(', body))))

    def reaching(pattern):
        found = {name for _, name, body, _ in functions if re.search(pattern, body)}
        while more := {name for _, name, _, calls in functions if name not in found and calls & found}:
            found |= more
        return found
    gated = reaching(r'\b(Getenv|LookupEnv)\(') & reaching(r'\.Skip(f|Now)?\(')
    return {path for path, name, _, _ in functions if name in gated and name.startswith('Test')}


def directories(suite):
    return {posixpath.normpath(posixpath.join(suite.module, package)) for package in suite.packages.split()}


def under(path, entry):
    return path == entry or path.startswith(entry + '/')


class GoRealDbSuitesTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        listed = subprocess.run(['git', 'ls-files', '-z', '-c', '-o', '--exclude-standard', '--', '*_test.go', ':!:*/vendor/*', ':!:third_party'],
                                cwd=REPO, capture_output=True, check=True).stdout.decode('utf-8').split('\0')
        cls.sources = {path: (REPO / path).read_text(encoding='utf-8') for path in listed if path and (REPO / path).exists()}

    def test_every_gated_test_is_run_or_registered(self):
        packages = collections.defaultdict(dict)
        for path, source in self.sources.items():
            packages[posixpath.dirname(path)][path] = source
        by_environment = set().union(*map(skipped_by_environment, packages.values()))
        gated = {path: build_tags(source) for path, source in self.sources.items() if build_tags(source) or path in by_environment}
        never_run = [path for path, tags in gated.items()
                     if not any(posixpath.dirname(path) in directories(suite) and tags <= set(suite.tags.split(',')) for suite in runner.SUITES)]
        self.assertEqual([path for path in never_run if not any(under(path, entry) for entry in runner.NOT_RUN)], [],
                         '没有哪一组会跑这些测试,处理办法见文件头')
        self.assertEqual([entry for entry in runner.NOT_RUN if not any(under(path, entry) for path in never_run)], [],
                         '登记过期:文件已经不在,或者已经有一组在跑,删掉这一条')

    def test_registered_skips_still_exist(self):
        for suite in runner.SUITES:
            here = '\n'.join(source for path, source in self.sources.items() if posixpath.dirname(path) in directories(suite))
            for name in suite.allowed_skips:
                self.assertIn(f"\nfunc {name.partition('/')[0]}(", here, f'{suite.module} {suite.packages}:登记的 SKIP 已经没有这条用例')

    def test_suite_table_is_consistent(self):
        for suite in runner.SUITES:
            services = set(suite.services.split())
            self.assertLessEqual(services, set(runner.SERVICES), suite)
            self.assertLessEqual({*suite.sql, *filter(None, [suite.fixture])}, services, suite)
        for containers in runner.SERVICES.values():
            for container in containers:
                self.assertRegex(runner.image_of(container.image), r':v?\d+\.\d+\.\d+')

    def test_only_registered_skips_are_green(self):
        def read(*events):
            shown = []
            lines = [json.dumps({'Package': 'p', 'Action': action, 'Test': test, 'Output': output}) for action, test, output in events]
            return *runner.read_results(lines, ('TestKnown', 'TestParent/known'), shown.append), ''.join(shown)

        passed, problems, shown = read(('output', 'TestA', 'noise'), ('pass', 'TestA', ''), ('skip', 'TestKnown', ''),
                                       ('skip', 'TestKnown/sub', ''), ('skip', 'TestParent/known', ''), ('pass', 'TestParent', ''))
        self.assertEqual((passed, problems), (2, []))
        self.assertNotIn('noise', shown)
        passed, problems, shown = read(('output', 'TestB/sub', 'why'), ('skip', 'TestB/sub', ''), ('pass', 'TestB', ''), ('skip', 'TestParent/other', ''),
                                       ('fail', 'TestC', ''), ('output', 'TestD', 'panic: test timed out'))
        self.assertEqual(problems, ['skip TestB/sub', 'skip TestParent/other', 'fail TestC', 'unfinished TestD'])
        self.assertIn('why', shown)
        self.assertIn('panic: test timed out', shown)

    def test_gate_detection(self):
        self.assertEqual(build_tags('//go:build integration && !windows\n\npackage a'), {'integration'})
        self.assertEqual(build_tags('//go:build !windows\n\npackage a'), set())
        package = {'use_test.go': 'package a\nfunc TestA(t *testing.T) {\n\topen(t)\n}\n',
                   'open_test.go': 'package a\nfunc dsn() string {\n\treturn os.Getenv("X")\n}\n'
                                   'func open(t *testing.T) {\n\tif dsn() == "" {\n\t\tt.Skip("X is not set")\n\t}\n}\n',
                   'other_test.go': 'package a\nfunc TestReads(t *testing.T) {\n\tdsn()\n}\nfunc TestSkips(t *testing.T) {\n\tt.Skip("no")\n}\n'}
        self.assertEqual(skipped_by_environment(package), {'use_test.go'})


if __name__ == '__main__':
    unittest.main()
