"""本机 C++ 增量构建留下的 .obj 不得比它的源文件或它包含的仓内头文件旧。不编译、不访问网络或运行服务。

来由是 2026-12-10 事故 A1:协议重生成之后,一个包含了新 battle_data.pb.h 的编译单元没有被增量构建重编,
旧 .obj 按旧的字段位布局写 protobuf 的 has-bits,battle.exe 建房时当场崩溃
(docs/ops/incident-battle-create-crash-and-unknown-recovery-hang-2026-12-10.md)。这类错位编译期和链接期都不报,
只有跑到那条路径才炸,所以在构建之后、起服之前用这条检查把它挡住。

怎么判:
  - .obj 对应哪个源文件,读 MSBuild 的 CL*.write.1.tlog(它记的是编译器实际写出的文件;构建被打断时留下的是带进程号的
    CL.<pid>.write.1.tlog,一样读)。批量编译时一行登记多个源文件,按文件名对上各自的 .obj;
  - 源文件包含了哪些头文件,自己从源码文本里逐层找 #include,不读 MSBuild 的 CL.read.1.tlog ——
    要防的正是那份依赖记录缺了一块;
  - .obj 比源文件或任何一个找到的头文件旧,就是没重编的旧产物。哪份 tlog 里都没有登记的 .obj 同样判红:
    来历不明,增量构建不会去管它。

什么时候跑:构建成功之后、起服之前。改了源码还没构建时跑,刚改的文件当然比 .obj 新,那是「该构建了」,不是故障。

看不到的:宏拼出来的 #include、仓外的头文件(vcpkg、SDK、muduo 之外的第三方);升级第三方库之后要整体重编。
头文件按路径后缀在 cpp/ 下找,同名的都算上,所以只会多报,不会漏报。

没有本机构建目录(CI、刚检出的仓库)时跳过。

两种用法:
  - 当测试跑(unittest):只报告,不动文件;
  - `python tools/scripts/tests/test_cpp_obj_freshness.py --delete-stale`:把旧产物删掉、每删一个打印一行。
    build_and_start_game.ps1 在构建之前这样调(只管 lib 与 nodes),删过就强制构建一次:MSBuild 见产物缺失必然重编,
    所以即便是多报,代价也只是多编几个文件。
"""

from pathlib import Path
import os
import re
import sys
import unittest


REPO = Path(__file__).resolve().parents[3]
INTERMEDIATE = REPO / "build" / "cpp" / "intermediate"
SOURCE_ROOT = REPO / "cpp"

HEADER_SUFFIXES = {".h", ".hpp", ".hh", ".inc", ".inl", ".ipp"}
INCLUDE = re.compile(rb'^[ \t]*#[ \t]*include[ \t]*["<]([^">\r\n]+)[">]', re.M)
# 报告里每类最多列这么多条,其余只给数量。
LISTED = 40
# 只查 build/cpp/intermediate 下的这些子目录(分号分隔);不设 = 全查。启动脚本只构建节点,设成 lib;nodes,不管测试工程。
SCOPE = [name for name in os.environ.get("CPP_OBJ_FRESHNESS_SCOPE", "").split(";") if name]


def stem(path: str) -> str:
    """文件名去掉最后一段扩展名:player_bag.pb.cc 与 player_bag.pb.obj 都是 player_bag.pb。"""
    return re.split(r"[\\/]", path)[-1].rsplit(".", 1)[0]


def read_tlog_outputs(tlog: Path) -> dict:
    """CL*.write.1.tlog:^源文件(批量编译时用 | 分隔)一行,后面跟它写出的文件。返回 {输出文件: [源文件]},路径全大写。"""
    try:
        text = tlog.read_bytes().decode("utf-16", errors="replace")
    except OSError:
        return {}
    outputs = {}
    sources = []
    for line in text.splitlines():
        line = line.strip().lstrip("﻿")
        if not line:
            continue
        if line.startswith("^"):
            sources = [s for s in line[1:].upper().split("|") if s]
        elif line.upper().endswith(".OBJ"):
            obj = line.upper()
            # 批量编译:这一行登记的源文件里,文件名对得上的才是这个 .obj 的;一个都对不上就全算(只会多报)。
            same_name = [s for s in sources if stem(s) == stem(obj)]
            outputs.setdefault(obj, []).extend(same_name or sources)
    return outputs


class HeaderIndex:
    """cpp/ 下的头文件,按文件名建索引;一次 #include 按路径后缀匹配,同名同后缀的都返回。"""

    def __init__(self, root: Path):
        self.by_name = {}
        for directory, _, names in os.walk(root):
            for name in names:
                if os.path.splitext(name)[1].lower() in HEADER_SUFFIXES:
                    full = os.path.join(directory, name)
                    self.by_name.setdefault(name.lower(), []).append((full.replace("\\", "/").lower(), full))
        self.includes = {}
        self.closure_mtime = {}

    def resolve(self, include: str) -> list:
        include = include.replace("\\", "/").lower()
        while include.startswith("../") or include.startswith("./"):
            include = include.split("/", 1)[1]
        suffix = "/" + include
        return [full for key, full in self.by_name.get(include.rsplit("/", 1)[-1], ()) if key.endswith(suffix)]

    def direct_includes(self, path: str) -> list:
        cached = self.includes.get(path)
        if cached is None:
            try:
                with open(path, "rb") as handle:
                    data = handle.read()
            except OSError:
                data = b""
            cached = []
            for raw in INCLUDE.findall(data):
                cached.extend(self.resolve(raw.decode("utf-8", errors="replace")))
            self.includes[path] = cached
        return cached

    def newest_dependency(self, source: str) -> tuple:
        """返回 (最新修改时间, 是哪个文件):源文件自己加上它逐层包含的仓内头文件。"""
        newest, culprit = 0.0, source
        seen, stack = set(), [source]
        while stack:
            path = stack.pop()
            if path in seen:
                continue
            seen.add(path)
            try:
                mtime = os.path.getmtime(path)
            except OSError:
                continue
            if mtime > newest:
                newest, culprit = mtime, path
            stack.extend(self.direct_includes(path))
        return newest, culprit


def find_problems() -> tuple:
    """返回 (旧产物 [(.obj, 比谁旧)], 没登记的 [.obj], 查过的登记在册的 .obj 数)。"""
    outputs = {}
    for tlog in INTERMEDIATE.rglob("CL*.write.1.tlog"):
        for obj, sources in read_tlog_outputs(tlog).items():
            outputs.setdefault(obj, []).extend(sources)

    headers = HeaderIndex(SOURCE_ROOT)
    stale, untracked, checked = [], [], 0
    roots = [INTERMEDIATE / name for name in SCOPE] if SCOPE else [INTERMEDIATE]
    for root in roots:
        for obj in root.rglob("*.obj"):
            # tlog 里的路径是全大写的;Windows 上路径不分大小写,直接拿来读。
            sources = outputs.get(str(obj).upper())
            if not sources:
                untracked.append(obj)
                continue
            checked += 1
            obj_mtime = obj.stat().st_mtime
            for source in sorted(set(sources)):
                newest, culprit = headers.newest_dependency(source)
                if newest > obj_mtime:
                    stale.append((obj, Path(culprit).name))
                    break
    return stale, untracked, checked


def delete_stale() -> int:
    """启动脚本在构建之前调:把旧产物和没登记的 .obj 删掉,每删一个打印一行。MSBuild 见产物缺失必然重编。"""
    if not INTERMEDIATE.is_dir():
        return 0
    stale, untracked, _ = find_problems()
    for obj, reason in stale + [(obj, "") for obj in untracked]:
        try:
            obj.unlink()
        except OSError as error:
            print(f"cannot delete {obj}: {error}", file=sys.stderr)
            return 1
        why = f"older than {reason}" if reason else "not recorded in any CL*.write.1.tlog"
        print(f"{obj.relative_to(REPO).as_posix()}  ({why})")
    return 0


class CppObjFreshnessTest(unittest.TestCase):
    def test_no_obj_is_older_than_its_source_or_headers(self):
        if not INTERMEDIATE.is_dir():
            self.skipTest(f"no local MSBuild output at {INTERMEDIATE}")
        if not any(INTERMEDIATE.rglob("CL*.write.1.tlog")):
            self.skipTest("no CL*.write.1.tlog under the local MSBuild output; nothing to compare against")

        stale, untracked, checked = find_problems()
        problems = []
        if stale:
            lines = sorted(f"{obj.relative_to(REPO).as_posix()}  <  {culprit}" for obj, culprit in stale)
            problems.append(
                f"{len(stale)} object file(s) are older than their source or a header it includes "
                f"(not recompiled after the header changed):\n  " + "\n  ".join(lines[:LISTED])
            )
        if untracked:
            lines = sorted(obj.relative_to(REPO).as_posix() for obj in untracked)
            problems.append(
                f"{len(untracked)} object file(s) are not recorded in any CL*.write.1.tlog "
                f"(origin unknown; an incremental build will never refresh them):\n  " + "\n  ".join(lines[:LISTED])
            )
        self.assertFalse(
            problems,
            "\n\n".join(problems)
            + f"\n\nchecked {checked} tracked object file(s). Build again; if the list stays, delete the listed "
            "files (python tools/scripts/tests/test_cpp_obj_freshness.py --delete-stale) and build once more.",
        )


if __name__ == "__main__":
    if sys.argv[1:] == ["--delete-stale"]:
        sys.exit(delete_stale())
    unittest.main()
