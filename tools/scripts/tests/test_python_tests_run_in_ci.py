"""每个 Python 测试文件都要有 CI 在跑(docs/design/smoke-only-defect-gates.md §7 A「CI 从来不跑的测试」)。

PowerShell 测试由 deploy-config-tests.yml 扫目录收齐;Python 测试是各个 workflow 按名字点名的,新写一个、忘了点名,
就没有任何地方跑它,也没人知道。2026-12-24 查出 23 个,最早的写于三月,从来没在 CI 上跑过。
规则:git 里每个 test_*.py / *_test.py,要么有 workflow 的命令跑到它,要么登记在 NOT_RUN_IN_CI,写明谁在什么时候跑。
generated/ 下是生成物(名叫 Test 的配置表),不算测试。
红了:把它加进 .github/workflows/python-script-tests.yml 或对应专题的 workflow;CI 上确实跑不了的才登记。
"""
import fnmatch
import posixpath
import re
import subprocess
import unittest
from pathlib import Path

import yaml

REPO = Path(__file__).resolve().parents[3]
NEEDS_BAKER = '要先编出 navmesh_baker.exe;改烘焙器或导航图后由 Gemini 在本机跑,见 docs/design/scene-navmesh-pipeline.md'
NOT_RUN_IN_CI = {
    'tools/navmesh_baker/test_authored_flat.py': NEEDS_BAKER,
    'tools/navmesh_baker/test_baker.py': NEEDS_BAKER,
    'tools/navmesh_baker/test_navmesh_query.py': NEEDS_BAKER,
}


def commands(workflow_text):
    """一个 workflow 里每个 run 步骤的每一行:(工作目录, 命令行)。注释行不算。"""
    for job in yaml.safe_load(workflow_text)['jobs'].values():
        job_dir = job.get('defaults', {}).get('run', {}).get('working-directory', '.')
        for step in job.get('steps', []):
            for line in step.get('run', '').splitlines():
                if not line.lstrip().startswith('#'):
                    yield step.get('working-directory', job_dir), line


def runs(workdir, line, test):
    """这一行命令跑不跑 test(仓库相对路径)。认三种写法:unittest discover、pytest 目录或文件、python 直接跑文件。"""
    def at(target):
        return posixpath.normpath(posixpath.join(workdir, target))

    discover = re.search(r"unittest discover -s (\S+) -p ['\"]?([^'\"\s]+)", line)
    if discover:
        return posixpath.dirname(test) == at(discover[1]) and fnmatch.fnmatchcase(posixpath.basename(test), discover[2])
    pytest = re.search(r'-m pytest (.+)', line)
    if pytest:
        return any(test == at(arg) or test.startswith(at(arg) + '/') for arg in pytest[1].split())
    return re.search(r'\bpython3?\b', line) is not None and any(test == at(arg) for arg in line.split())


class PythonTestsRunInCiTest(unittest.TestCase):
    def test_every_python_test_file_is_run_or_registered(self):
        listed = subprocess.run(['git', 'ls-files', '-z', '-c', '-o', '--exclude-standard', '--', '*.py'],
                                cwd=REPO, capture_output=True, check=True).stdout.decode('utf-8').split('\0')
        tests = {p for p in listed if re.search(r'(^|/)(test_[^/]*|[^/]*_test)\.py$', p) and not p.startswith('generated/')}
        lines = [c for f in (REPO / '.github/workflows').glob('*.yml') for c in commands(f.read_text(encoding='utf-8'))]
        never_run = {t for t in tests if not any(runs(*c, t) for c in lines)}
        self.assertEqual(sorted(never_run - set(NOT_RUN_IN_CI)), [], '没有任何 workflow 跑这些测试,处理办法见文件头')
        self.assertEqual(sorted(set(NOT_RUN_IN_CI) - never_run), [], '登记过期:文件已经不在,或者已经有 CI 在跑,删掉这一条')

    def test_recognizes_each_way_of_running(self):
        discover = "python -X utf8 -B -m unittest discover -s tools/scripts/tests -p '*_test.py' -v"
        self.assertTrue(runs('.', discover, 'tools/scripts/tests/a_test.py'))
        self.assertFalse(runs('.', discover, 'tools/scripts/tests/test_a.py'))
        self.assertFalse(runs('.', discover, 'tools/other/a_test.py'))
        pytest = 'python -m pytest tests/ smoke_test.py -q'
        self.assertTrue(runs('tools/x', pytest, 'tools/x/tests/deep/test_a.py'))
        self.assertTrue(runs('tools/x', pytest, 'tools/x/smoke_test.py'))
        self.assertFalse(runs('tools/x', pytest, 'tools/x/other_test.py'))
        self.assertTrue(runs('.', 'python -X utf8 tools/b/test_b.py', 'tools/b/test_b.py'))
        commented = 'jobs:\n  a:\n    steps:\n      - run: |\n          # python tools/b/test_b.py\n          echo ok\n'
        self.assertFalse(any(runs(*c, 'tools/b/test_b.py') for c in commands(commented)))


if __name__ == '__main__':
    unittest.main()
