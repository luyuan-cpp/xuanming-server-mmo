#!/usr/bin/env python3
r"""docs/ 下不得只用本机盘符路径指关联仓库(AGENTS.md §9)的静态守卫。

为什么有这个脚本:AGENTS.md §9 规定关联主仓库按 GitHub 地址定位、不写死盘符。本地克隆目录因机器而异,
换电脑或换 Agent 后照着盘符路径找不到仓库,或者找到一份旧副本。2026-12-08 清理过一次 docs/(88 份文档,
见 docs/PROGRESS.md 同日条目),两天后新提交的数值仿真报告又写进了 file:///f:/work/... 链接。本脚本把
清理后的状态钉住:CI 每次提交都跑。

判定:一份文档里出现了某个关联仓库的本机检出路径,这份文档就必须同时写出这个仓库的 GitHub 地址
(owner/repo,写在文中任意位置都算)。查 docs/ 下全部受跟踪和未忽略的文本文件,两处例外:
  docs/PROGRESS.md                     只追加的流水账,旧条目不改(AGENTS.md §5);
  docs/stress/ 下的 *prev-summary*.txt  压测前固化的 stress_summarize.ps1 原样输出(AGENTS.md §6),
                                       只作对比基线,不改写。

怎么认路径:盘符开头的路径(含 file:/// 链接和 JSON 里成对的反斜杠),按路径里第一个关联仓库检出目录名
认是哪个仓,见 repository_of。图仓 D:\work\image\designs\、Claude 侧会话笔记目录、Python 安装目录这类
不属于关联仓库的路径不管;不带盘符的相对路径也不管。换了新机器、检出目录起了新名字,在 repository_of
里补一条。

红了怎么改:
  指本仓文件            改成仓内相对路径;Markdown 链接写相对于文档的路径,命令写「在本仓根目录执行」;
  指别的仓              写 GitHub 地址,命令里的仓根用 <客户端仓根> 这类占位符;
  带日期的历史记录      原文照留,在首次出现处加〔YYYY-MM-DD 更正:指 owner/repo …〕。

用法:python3 tools/scripts/check_docs_repo_paths.py [--root <仓库根>]
退出码:0 = 干净;1 = 有违规;2 = 用法或环境错误。
"""
from __future__ import annotations

import argparse
import re
import subprocess
import sys
from pathlib import Path

THIS_REPO = 'luyuan-cpp/xuanming-server-mmo'
JAVA_REPO = 'luyuan-java/xuanming-server-mmo'
PYTHON_REPO = 'luhailong-python/xuanming-server-mmo-python'
CLIENT_REPO = 'luhailong-cpp/mmorpg-client'
PROTO2MYSQL_REPO = 'luyuan-cpp/proto2mysql'
PANDORA_REPO = 'luyuan-go/xuanming-server'

# 盘符前面不能紧挨字母数字,这样 https:// 不算;路径段只认 ASCII 目录名,遇到标点、引号、中文就停。
DRIVE_PATH = re.compile(r'(?<![A-Za-z0-9])([A-Za-z]):((?:[\\/]+[A-Za-z0-9._-]+)+)')
EXCLUDED = re.compile(r'^docs/PROGRESS\.md$|^docs/stress/.*prev-summary[^/]*\.txt$')


def repository_of(drive: str, segments: list[str]) -> str | None:
    """按路径里第一个关联仓库检出目录名认仓;不是关联仓库的路径返回 None。"""
    for index, name in enumerate(segments):
        name = name.lower()
        if name in ('xuanming-server-mmo-cpp', 'mmorpg'):  # mmorpg 是本仓旧目录名
            return THIS_REPO
        if name == 'xuanming-server-mmo-java':
            return JAVA_REPO
        if name == 'xuanming-server-mmo-python':
            return PYTHON_REPO
        if name.startswith('mmorpg-client'):
            return CLIENT_REPO
        if name == 'proto2mysql':
            return PROTO2MYSQL_REPO
        if name == 'xuanming-server':  # Pandora 仓,也写作 F:\XuanMing-Server
            return PANDORA_REPO
        if name.startswith('xuanming-server-mmo'):
            # 机器 A 把本仓检出在 E:\work\xuanming-server-mmo,工作树叫 -team2、-guild 等;别处这个名字是 Java 仓。
            on_machine_a = drive.upper() == 'E' and index == 1 and segments[0].lower() == 'work'
            return THIS_REPO if on_machine_a or name != 'xuanming-server-mmo' else JAVA_REPO
    return None


def missing_addresses(text: str) -> dict[str, list[int]]:
    """返回文中写了本机检出路径、却从没写出 GitHub 地址的仓库,及路径所在行号。"""
    lines_by_repo: dict[str, list[int]] = {}
    for lineno, line in enumerate(text.splitlines(), 1):
        for match in DRIVE_PATH.finditer(line):
            segments = [s for s in re.split(r'[\\/]+', match.group(2)) if s]
            repo = repository_of(match.group(1), segments)
            if repo is None:
                continue
            lines = lines_by_repo.setdefault(repo, [])
            if not lines or lines[-1] != lineno:
                lines.append(lineno)
    return {repo: lines for repo, lines in lines_by_repo.items() if repo not in text}


def list_docs(root: Path) -> list[str]:
    out = subprocess.run(['git', '-C', str(root), 'ls-files', '-z', '-co', '--exclude-standard', '--', 'docs'],
                         capture_output=True, check=True)
    names = out.stdout.decode('utf-8', 'replace').split('\0')
    return sorted(rel for rel in set(names) if rel and not EXCLUDED.search(rel))


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(
        description='Fail when a doc locates an associated repository only by a local drive path (AGENTS.md §9).')
    parser.add_argument('--root', default=str(Path(__file__).resolve().parents[2]), help='repository root')
    args = parser.parse_args(argv)
    root = Path(args.root).resolve()
    if not (root / 'AGENTS.md').is_file():
        print(f'error: {root} does not look like the repository root (AGENTS.md not found)', file=sys.stderr)
        return 2
    try:
        files = list_docs(root)
    except (OSError, subprocess.CalledProcessError) as exc:
        print(f'error: git ls-files failed: {exc}', file=sys.stderr)
        return 2
    violations = 0
    for rel in files:
        path = root / rel
        if not path.is_file():  # 工作区里已删除、还没提交的文件
            continue
        data = path.read_bytes()
        if b'\0' in data:  # 二进制
            continue
        for repo, lines in sorted(missing_addresses(data.decode('utf-8', 'replace')).items()):
            violations += 1
            shown = ', '.join(map(str, lines[:8])) + (', ...' if len(lines) > 8 else '')
            print(f'{rel}: local checkout path of {repo} at line(s) {shown}, but the file never names {repo}')
    if violations:
        print(f'docs repo path check FAILED: {violations} file/repository pair(s). Link files of this repository by '
              f'repo-relative path; name other repositories by GitHub address (owner/repo); in dated records keep '
              f'the path and add a dated correction note naming the address. Rule: AGENTS.md §9; details in the '
              f'header of tools/scripts/check_docs_repo_paths.py.', file=sys.stderr)
        return 1
    print(f'docs repo path check passed: {len(files)} files scanned')
    return 0


if __name__ == '__main__':
    sys.exit(main())
