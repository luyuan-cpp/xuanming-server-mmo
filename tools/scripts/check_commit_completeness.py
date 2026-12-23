#!/usr/bin/env python3
"""提交完整性守卫(只读):本机能编过、Linux 上的 CI 却缺文件的三类情况,以及写坏的配置表,不用编译就查出来。

2026-12-10 main 上「Go 全模块门禁」红了 11 个模块,其中三类是「提交时漏了东西」,在 Windows 开发机上都看不出来:

1. 被 import 的本仓 Go 包目录没有入库(go/chat/generated/ 被 .gitignore 整个忽略,本机文件在,CI 上没有)。
   规则 A:go/ 与 robot/ 下每个 .go 文件 import 的本仓包(本模块的,或经 `replace X => ../Y` 指到本仓的),
   对应目录里必须有「会被提交」的非测试 .go 文件;带 vendor 的模块(robot)按 vendor 目录找,第三方包也一样。
2. robot/vendor 里本仓模块的副本落后于源目录(robot 用 -mod=vendor,编的是副本)。
   规则 B:vendor/<本仓模块>/ 下的每个文件都要与源目录里的同名文件内容相同。
3. 入库的文件名大小写与磁盘上的不一样(generated/tables/AttributeAutoPlan.json:导表器写的是全小写,
   索引里留着旧的大写名;Windows 不分大小写所以能读到,Linux 上按小写名找不到)。
   规则 C:索引里每一段路径的大小写都要与磁盘上的一致。只在不分大小写的文件系统上才可能不一致,在 Linux 的 CI 上恒过。
4. 配置表写到一半被打断,只剩一个空壳(2026-12-12 的 3ede93711 把 22 字节的 data/localization/UiText_WorldAndCore.xlsx
   推上了 main,没有一条检查红;换一台机器拉下来,导表就打不开这张表)。
   规则 D:每个 .xlsx 都要是完整的工作簿:压缩包能打开、每个部件的校验和对得上、里面有 xl/workbook.xml。只看文件坏没坏,不看表的内容。
5. 提交前钩子入库时没有可执行位(2026-12-19 发现 .githooks/pre-commit 是 100644:Windows 的 core.fileMode=false,
   磁盘上的可执行位进不了索引;换到 Linux 或 macOS 的检出,git 会跳过这个钩子,只打一行提示)。
   规则 E:.githooks/ 下每个文件在索引里都要是 100755。

「会被提交」:不带参数时 = 已入库的文件 + 没入库也没被忽略的文件(`git add -A` 会带上的),工作区里已删除的不算,
内容读工作区;带 --staged 时 = 暂存区里的条目,内容也读暂存区(提交前钩子用这个,查的正是这次要提交的东西)。
生成物与协议不同步(go/proto 的 *.pb.go 比 proto/ 旧)不在这里查:那要跑 protoc,见
docs/design/smoke-only-defect-gates.md 第 7 节 A。

谁跑、何时跑:CI 每次提交(.github/workflows/commit-completeness.yml);提交前钩子 .githooks/pre-commit 在暂存区改到
go/、robot/、generated/ 或 .xlsx 时带 --staged 跑(钩子要每个检出启用一次:git config core.hooksPath .githooks);
Claude 交付 Go、生成物或 .xlsx 改动之前在本机跑一次(docs/rules/ai-workflow.md §1)。规则 C 只有在不分大小写的本机查得出,CI 上恒过。
红了怎么办:规则 A —— 把目录 git add 进来,或去掉忽略它的 .gitignore 规则;规则 B —— 让 Gemini 在 robot/ 下跑
`go mod vendor` 后一起提交;规则 C —— `git mv <索引里的名字> <磁盘上的名字>`;规则 D —— 从最后一次完好的提交取回
(`git log -- <表>` 找提交,`git show <提交>:<表>` 取内容),再重跑写它的补丁脚本;`~$` 开头的是 Excel 的锁文件,删掉即可;
规则 E —— `git update-index --chmod=+x <钩子文件>` 后一起提交。

用法:python -X utf8 -B tools/scripts/check_commit_completeness.py [--staged]    (有发现时退出码 1)
"""

import io
import os
import posixpath
import re
import subprocess
import sys
import zipfile
from pathlib import Path

REPO = Path(__file__).resolve().parents[2]
GO_ROOTS = ("go", "robot")

_MODULE = re.compile(r"^module\s+(\S+)", re.M)
# replace 单行与 replace ( ... ) 块里的行都认;只要指向本仓目录(./ 或 ../ 开头)的。
_LOCAL_REPLACE = re.compile(r"^\s*(?:replace\s+)?(\S+)(?:\s+v\S+)?\s+=>\s+(\.\.?/\S*)", re.M)
_IMPORT_BLOCK = re.compile(r"^import\s*\((.*?)^\)", re.S | re.M)
_IMPORT_SINGLE = re.compile(r'^import\s+(?:[\w.]+\s+)?"([^"]+)"', re.M)
_IMPORT_LINE = re.compile(r'^\s*(?:[\w.]+\s+)?"([^"]+)"', re.M)
# import 只能出现在其它顶层声明之前,截到这里为止,不去认后面字符串里长得像 import 的内容。
_FIRST_DECLARATION = re.compile(r"^(?:func|type|var|const)\b", re.M)


def parse_go_mod(text):
    """go.mod 文本 -> (模块名, {被 replace 的模块名: 相对目录})。"""
    module = _MODULE.search(text)
    return (module.group(1) if module else ""), dict(_LOCAL_REPLACE.findall(text))


def parse_imports(text):
    """.go 文件文本 -> import 的包路径列表。"""
    declaration = _FIRST_DECLARATION.search(text)
    head = text[: declaration.start()] if declaration else text
    found = _IMPORT_SINGLE.findall(head)
    for block in _IMPORT_BLOCK.findall(head):
        found.extend(_IMPORT_LINE.findall(block))
    return found


def missing_go_packages(files, read_text):
    """规则 A。files:会被提交的路径(正斜杠);read_text(path) 取文件内容。返回逐条说明。"""
    file_set = set(files)
    package_dirs = {posixpath.dirname(p) for p in files if p.endswith(".go") and not p.endswith("_test.go")}
    modules = {}
    for path in files:
        if posixpath.basename(path) == "go.mod" and path.split("/")[0] in GO_ROOTS and "/vendor/" not in path:
            name, replaces = parse_go_mod(read_text(path))
            if name:
                modules[posixpath.dirname(path)] = (name, replaces)

    problems = []
    for path in sorted(files):
        if not path.endswith(".go") or path.split("/")[0] not in GO_ROOTS:
            continue
        module_dir = max((d for d in modules if path.startswith(d + "/")), key=len, default=None)
        if module_dir is None or path.startswith(module_dir + "/vendor/"):
            continue
        name, replaces = modules[module_dir]
        vendored = (module_dir + "/vendor/modules.txt") in file_set
        for imported in parse_imports(read_text(path)):
            if imported == name or imported.startswith(name + "/"):
                target = posixpath.normpath(posixpath.join(module_dir, imported[len(name):].lstrip("/")))
            else:
                replaced = next((m for m in replaces if imported == m or imported.startswith(m + "/")), None)
                third_party = "." in imported.split("/")[0]
                if vendored and (replaced or third_party):
                    target = posixpath.join(module_dir, "vendor", imported)
                elif replaced:
                    target = posixpath.normpath(posixpath.join(module_dir, replaces[replaced], imported[len(replaced):].lstrip("/")))
                else:
                    continue  # 标准库,或不带 vendor 的模块的第三方包(在模块缓存里,不归本仓管)
            if target not in package_dirs:
                problems.append(f'{path}: imports "{imported}" but {target}/ has no committed non-test .go file')
    return problems


def stale_vendor_copies(files, read_text, content_key):
    """规则 B。content_key(path) 返回可比较的内容(工作区:换行统一成 LF 的字节;暂存区:blob id)。返回逐条说明。"""
    file_set = set(files)
    problems = []
    for modules_txt in sorted(p for p in files if p.endswith("/vendor/modules.txt") and p.split("/")[0] in GO_ROOTS):
        module_dir = posixpath.dirname(posixpath.dirname(modules_txt))
        go_mod = module_dir + "/go.mod"
        if go_mod not in file_set:
            continue
        _, replaces = parse_go_mod(read_text(go_mod))
        for replaced, relative_dir in sorted(replaces.items()):
            copy_root = f"{module_dir}/vendor/{replaced}/"
            source_root = posixpath.normpath(posixpath.join(module_dir, relative_dir))
            for copy in sorted(p for p in files if p.startswith(copy_root)):
                source = f"{source_root}/{copy[len(copy_root):]}"
                if source not in file_set:
                    problems.append(f"{copy}: no such file in {source_root}/ any more")
                elif content_key(copy) != content_key(source):
                    problems.append(f"{copy}: differs from {source}")
    return problems


def case_mismatches(tracked, list_dir):
    """规则 C。tracked:索引里的路径;list_dir(dir) 返回磁盘上该目录的名字集合(目录不存在返回 None)。"""
    listings = {}
    problems = set()
    for path in tracked:
        parent = ""
        for part in path.split("/"):
            if parent not in listings:
                listings[parent] = list_dir(parent)
            names = listings[parent]
            if names is None:
                break
            if part not in names:
                on_disk = next((n for n in names if n.lower() == part.lower()), None)
                if on_disk is not None:
                    problems.add(f"{posixpath.join(parent, part)}: the index says '{part}' but the name on disk is '{on_disk}'")
                break  # 这一段在磁盘上不存在(工作区里删掉了)或大小写不同,再往下没有可比的
            parent = posixpath.join(parent, part)
    return sorted(problems)


def incomplete_workbooks(files, read_bytes):
    """规则 D。files:会被提交的 .xlsx;read_bytes(path) 取文件内容。返回逐条说明。"""
    problems = []
    for path in sorted(files):
        try:
            with zipfile.ZipFile(io.BytesIO(read_bytes(path))) as book:
                damaged = book.testzip()
                reason = f"damaged part {damaged}" if damaged else None
                if reason is None and "xl/workbook.xml" not in book.namelist():
                    reason = "no xl/workbook.xml inside"
        except Exception as error:  # 坏文件在 zipfile 里会抛好几种异常;读不出来就是坏的,不挑种类
            reason = f"{type(error).__name__}: {error}"
        if reason:
            problems.append(f"{path}: {reason}")
    return problems


def non_executable_hooks(modes):
    """规则 E。modes:{.githooks/ 下的路径: 索引里的文件模式}。返回逐条说明。"""
    return [f"{path}: mode {mode}; git skips a hook that is not executable" for path, mode in sorted(modes.items())
            if mode != "100755"]


def index_modes(repo, *pathspecs):
    """索引里这些路径的文件模式:{路径: 模式}。可执行位只记在索引里,Windows(core.fileMode=false)从磁盘上看不出来。"""
    out = subprocess.run(["git", "-C", str(repo), "ls-files", "-z", "-s", "--", *pathspecs], capture_output=True, check=True).stdout
    return {record.split("\t", 1)[1]: record.split(" ", 1)[0] for record in out.decode("utf-8").split("\0") if record}


def _git_paths(repo, *args):
    out = subprocess.run(["git", "-C", str(repo), "ls-files", "-z", *args], capture_output=True, check=True).stdout
    return [p for p in out.decode("utf-8").split("\0") if p]


def index_entries(repo, *pathspecs):
    """暂存区里的普通文件:{路径: blob id}。子模块(160000)与合并冲突中的条目(stage 非 0)不算。"""
    out = subprocess.run(["git", "-C", str(repo), "ls-files", "-z", "-s", "--", *pathspecs], capture_output=True, check=True).stdout
    entries = {}
    for record in out.decode("utf-8").split("\0"):
        if not record:
            continue
        meta, path = record.split("\t", 1)
        mode, oid, stage = meta.split()
        if stage == "0" and mode != "160000":
            entries[path] = oid
    return entries


def read_blobs(repo, oids):
    """一次 `git cat-file --batch` 读出这些 blob:{blob id: 字节}。"""
    wanted = sorted(set(oids))
    if not wanted:
        return {}
    out = subprocess.run(["git", "-C", str(repo), "cat-file", "--batch"], input="".join(o + "\n" for o in wanted).encode(),
                         capture_output=True, check=True).stdout
    blobs, pos = {}, 0
    while pos < len(out):
        header_end = out.index(b"\n", pos)
        oid, _kind, size = out[pos:header_end].decode().split()
        start = header_end + 1
        blobs[oid] = out[start:start + int(size)]
        pos = start + int(size) + 1  # 内容后面跟一个换行
    return blobs


def collect_findings(repo, staged):
    """跑五条规则。staged=False 查工作区里「git add -A 后会提交」的内容;staged=True 查暂存区。"""
    if staged:
        index = index_entries(repo, *GO_ROOTS)
        go_files = sorted(index)
        # 规则 A 读非 vendor 的 .go 与 go.mod;规则 B 只比 blob id(暂存区里文本已按 .gitattributes 统一成 LF)。
        blobs = read_blobs(repo, [index[p] for p in go_files
                                  if "/vendor/" not in p and (p.endswith(".go") or posixpath.basename(p) == "go.mod")])
        read_text = lambda p: blobs[index[p]].decode("utf-8", errors="replace")
        content_key = index.__getitem__
        workbooks = index_entries(repo, "*.xlsx")
        workbook_blobs = read_blobs(repo, workbooks.values())
        read_workbook = lambda p: workbook_blobs[workbooks[p]]
    else:
        go_files = sorted({p for p in _git_paths(repo, "-c", "-o", "--exclude-standard", "--", *GO_ROOTS) if (repo / p).is_file()})
        read_text = lambda p: (repo / p).read_text(encoding="utf-8", errors="replace")
        content_key = lambda p: (repo / p).read_bytes().replace(b"\r\n", b"\n")
        workbooks = {p for p in _git_paths(repo, "-c", "-o", "--exclude-standard", "--", "*.xlsx") if (repo / p).is_file()}
        read_workbook = lambda p: (repo / p).read_bytes()
    return go_files, {
        "A: imported Go package that would not be committed": missing_go_packages(go_files, read_text),
        "B: vendored copy of an in-repo module is out of date (run `go mod vendor` in that module)": stale_vendor_copies(
            go_files, read_text, content_key),
        "C: path case in the git index differs from the disk (fix with `git mv`)": case_mismatches(
            _git_paths(repo, "-c"), lambda d: _list_dir(repo, d)),
        "D: workbook is damaged or cut short (restore it from the last good commit)": incomplete_workbooks(workbooks, read_workbook),
        # 两种模式都读索引:可执行位只有索引里有。
        "E: hook is not executable in the git index (fix with `git update-index --chmod=+x`)": non_executable_hooks(
            index_modes(repo, ".githooks")),
    }


def _list_dir(repo, relative):
    try:
        return set(os.listdir(repo / relative))
    except OSError:
        return None


def main(argv):
    staged = "--staged" in argv
    go_files, findings = collect_findings(REPO, staged)
    total = sum(len(v) for v in findings.values())
    for title, problems in findings.items():
        if problems:
            print(f"[commit-completeness] {title}: {len(problems)}", file=sys.stderr)
            for line in problems[:40]:
                print(f"  {line}", file=sys.stderr)
            if len(problems) > 40:
                print(f"  ... and {len(problems) - 40} more", file=sys.stderr)
    if total:
        print(f"[commit-completeness] FAILED: {total} problem(s); what to do for each rule is in this script's header", file=sys.stderr)
        return 1
    print(f"[commit-completeness] OK: {len(go_files)} Go-side files checked, no missing package, stale vendor copy, path case mismatch, damaged workbook or non-executable hook")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
