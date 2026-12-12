#!/usr/bin/env python3
"""Go 排版守卫(只读):入库的 *.go 必须与 gofmt 的输出逐字节相同。

2026-12-11 对全仓跑 `gofmt -l`,已跟踪的 .go 有 311 个不是 gofmt 排版(vendor/ 除外),提交前钩子与 CI 里都没有这道检查。
手写的已经 gofmt -w;生成物改成由生成器先排版再落盘(导表器 core/file_utils.write_file、protogen 的 robot 注册表),
重新生成后归零。来龙去脉、取舍与否决的做法见 docs/design/go-format-gate.md。

查哪些文件:
- 不带参数(CI 用):`git add -A` 会提交的 *.go —— 已入库的加上没入库也没被忽略的,工作区里已删除的不算;内容读工作区,
  CRLF 当 LF 看(.gitattributes 让 *.go 入库时转成 LF,本机工作区里的 CRLF 副本不算违规)。
- --staged(提交前钩子用):暂存区里这次新增、复制、改过、改名的 *.go,内容读暂存区 —— 查的正是这次要提交的东西,
  没暂存的改动不影响结论;这次没碰的旧文件不拦,全仓由 CI 那一遍兜底。
- 不查 vendor/(go mod vendor 原样拷来的副本,go fmt ./... 也不进 vendor)与 deploy/debug/Dockerfile.go
  (它是 Dockerfile,沿用 Dockerfile.<family> 的命名,不是 Go 源码)。
做法:把要查的内容写进临时目录,在里面跑一次 `gofmt -l .` —— 一个进程,也撞不上 Windows 命令行的长度上限。

谁跑、何时跑:CI 每次推送与 PR(.github/workflows/go-format.yml);提交前钩子 .githooks/pre-commit 在暂存区有 *.go 时
带 --staged 跑(钩子要每个检出启用一次:git config core.hooksPath .githooks);Claude 交付 Go 改动之前在本机跑一次
(AGENTS.md §10.1)。找不到 gofmt 判失败,不跳过:装 Go(gofmt 随 Go 一起装)。
红了怎么办:
- 手写文件:在仓库根跑 `gofmt -w <文件>` 再 git add。gofmt 会把文档注释里成对的单引号 '' 改成 ”、成对的反引号 `` 改成 “,
  SQL 空串这类写法要换个说法(见设计文档「漏洞分析」)。
- 生成物(路径里有 generated 目录,或 package 子句之前有 `// Code generated ... DO NOT EDIT.`):不要手改。修生成器,
  让它落盘前过 gofmt(Python 经 core/file_utils.write_file,Go 用 go/format),再重新生成。
- gofmt 解析不了:按报出的行号修语法。

用法:python -X utf8 -B tools/scripts/check_go_format.py [--staged]    (有发现时退出码 1)
"""

import re
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path

REPO = Path(__file__).resolve().parents[2]
NOT_GO_SOURCE = {"deploy/debug/Dockerfile.go"}
# Go 约定的生成头(https://go.dev/s/generatedcode),只认 package 子句之前的:手写测试里拿它当字符串用的不算。
_GENERATED_HEADER = re.compile(rb"^// Code generated .* DO NOT EDIT\.$", re.M)
_PACKAGE_CLAUSE = re.compile(rb"^package\s", re.M)

HAND_WRITTEN = "hand-written files not in gofmt format (run `gofmt -w <file>` from the repo root, then git add)"
GENERATED = "generated files not in gofmt format (do not edit them by hand: make the generator format its output, then regenerate)"
UNPARSABLE = "files gofmt cannot parse (fix the syntax error it reports)"


def is_checked(path):
    return path.endswith(".go") and "vendor" not in path.split("/")[:-1] and path not in NOT_GO_SOURCE


def is_generated(path, content):
    if "generated" in path.split("/")[:-1]:
        return True
    package = _PACKAGE_CLAUSE.search(content)
    return _GENERATED_HEADER.search(content[:package.start()] if package else content) is not None


def _git(repo, *args, data=None):
    return subprocess.run(["git", "-C", str(repo), *args], input=data, capture_output=True, check=True).stdout


def _split_z(raw):
    return [p for p in raw.decode("utf-8").split("\0") if p]


def worktree_files(repo):
    """`git add -A` 会提交的 *.go:{路径: 工作区内容(CRLF 换成 LF)}。"""
    paths = _split_z(_git(repo, "ls-files", "-z", "-c", "-o", "--exclude-standard", "--", "*.go"))
    return {p: (repo / p).read_bytes().replace(b"\r\n", b"\n")
            for p in sorted(set(paths)) if is_checked(p) and (repo / p).is_file()}


def staged_files(repo):
    """暂存区里这次新增、复制、改过、改名的 *.go:{路径: 暂存区内容}。"""
    paths = [p for p in _split_z(_git(repo, "diff", "--cached", "--name-only", "-z", "--diff-filter=ACMR", "--", "*.go"))
             if is_checked(p)]
    if not paths:
        return {}
    out = _git(repo, "cat-file", "--batch", data="".join(f":{p}\n" for p in paths).encode("utf-8"))
    files, pos = {}, 0
    for path in paths:  # 每条回 "<blob id> blob <字节数>\n<内容>\n",顺序与输入相同
        header_end = out.index(b"\n", pos)
        start = header_end + 1
        end = start + int(out[pos:header_end].split()[-1])
        files[path] = out[start:end]
        pos = end + 1
    return files


def run_gofmt(gofmt, files):
    """把 files 写进临时目录跑一次 gofmt -l。回 (没排版的路径, gofmt 报的错)。"""
    with tempfile.TemporaryDirectory(prefix="go-format-") as root:
        for path, content in files.items():
            target = Path(root, path)
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_bytes(content)
        result = subprocess.run([gofmt, "-l", "."], cwd=root, capture_output=True)
    unformatted = sorted(_repo_path(line) for line in result.stdout.decode("utf-8").splitlines() if line)
    errors = []
    for line in result.stderr.decode("utf-8", errors="replace").splitlines():
        if line:
            path, colon, message = line.partition(":")
            errors.append(_repo_path(path) + colon + message)
    if result.returncode != 0 and not errors:
        errors.append(f"gofmt exited with status {result.returncode}")
    return unformatted, errors


def _repo_path(gofmt_path):
    # gofmt 走目录时按本机分隔符拼路径(Windows 上是反斜杠)
    path = gofmt_path.replace("\\", "/")
    return path[2:] if path.startswith("./") else path


def collect_findings(repo, staged, gofmt):
    """回 (查了几个文件, {类别: [路径或报错]})。staged=False 查工作区,staged=True 查暂存区。"""
    files = staged_files(repo) if staged else worktree_files(repo)
    findings = {HAND_WRITTEN: [], GENERATED: [], UNPARSABLE: []}
    if files:
        unformatted, findings[UNPARSABLE] = run_gofmt(gofmt, files)
        for path in unformatted:
            findings[GENERATED if is_generated(path, files[path]) else HAND_WRITTEN].append(path)
    return len(files), findings


def main(argv):
    staged = "--staged" in argv
    gofmt = shutil.which("gofmt")
    if gofmt is None:
        print("[go-format] FAILED: gofmt not found on PATH; install Go (gofmt ships with it)", file=sys.stderr)
        return 1
    checked, findings = collect_findings(REPO, staged, gofmt)
    total = sum(len(v) for v in findings.values())
    for title, problems in findings.items():
        if problems:
            print(f"[go-format] {title}: {len(problems)}", file=sys.stderr)
            for line in problems:
                print(f"  {line}", file=sys.stderr)
    if total:
        print(f"[go-format] FAILED: {total} problem(s) among {checked} Go file(s); what to do is in this script's header",
              file=sys.stderr)
        return 1
    print(f"[go-format] OK: {checked} {'staged' if staged else 'committable'} Go file(s) checked, all in gofmt format")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
