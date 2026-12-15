"""File I/O utilities: write, MD5-based copy, directory helpers."""

from __future__ import annotations

import errno
import hashlib
import logging
import os
import shutil
import subprocess
import time
from collections.abc import Callable
from pathlib import Path

logger = logging.getLogger(__name__)

# 单测要在 Linux 的 CI 上走到 Windows 分支:改这个常量。改 os.name 会让 pathlib 去造 WindowsPath,在 Linux 上直接抛错。
_IS_WINDOWS = os.name == "nt"

# Windows 下被 git diff / TGitCache / 杀软等进程瞬时只读 mmap 或占用时，覆盖写已有文件会报
# ERROR_USER_MAPPED_FILE(映射为 EINVAL/Errno 22)或 PermissionError(EACCES)，短暂退避即可恢复。
_WINDOWS_WRITE_RETRY_DELAYS: tuple[float, ...] = (0.05, 0.1, 0.2, 0.4, 0.8)


def _retry_windows_transient_write(path: Path, action: Callable[[], object]) -> None:
    """在 Windows 覆盖已有文件遇到瞬时占用锁(EINVAL/EACCES)时做有界重试。"""
    for attempt, delay in enumerate(_WINDOWS_WRITE_RETRY_DELAYS, start=1):
        try:
            action()
            return
        except OSError as exc:
            if (
                not _IS_WINDOWS
                or exc.errno not in (errno.EINVAL, errno.EACCES)
                or not path.is_file()
            ):
                raise
            logger.warning(
                "Retrying write to %s after transient Windows file lock (%s); attempt %d/%d",
                path,
                exc,
                attempt,
                len(_WINDOWS_WRITE_RETRY_DELAYS) + 1,
            )
            time.sleep(delay)
    action()


def write_file(path: Path | str, content: str) -> None:
    """Write *content* to *path*, creating parent directories as needed.

    Go 源码(``.go``)先过 gofmt 再落盘:生成物与手写代码守同一个排版标准,入库的 Go 由
    tools/scripts/check_go_format.py 在提交前与 CI 里查(docs/design/go-format-gate.md)。
    模板手拼做不到与 gofmt 逐字一致(常量块与 map 字面量的列对齐随名字长短变),所以统一在这里排。
    """
    path = Path(path)
    if path.suffix == ".go":
        content = gofmt_source(content, path)
    write_file_bytes(path, content.encode("utf-8"))


def gofmt_source(content: str, path: Path) -> str:
    """用 gofmt 排版一份 Go 源码;找不到 gofmt 或源码解析不了时抛错,调用方不会写出没排版或坏掉的文件。"""
    # shortcut: 每个 .go 起一个 gofmt 进程(本机约 25 ms,整次导表约多 6 秒);导表慢到要紧时改成写完后对输出目录跑一次 gofmt -w。
    gofmt = shutil.which("gofmt")
    if gofmt is None:
        raise RuntimeError(f"gofmt not found on PATH; install Go so generated Go code can be formatted: {path}")
    result = subprocess.run([gofmt], input=content.encode("utf-8"), capture_output=True)
    if result.returncode != 0:
        detail = result.stderr.decode("utf-8", errors="replace").strip()
        raise ValueError(f"generated Go code does not parse, refusing to write {path}: {detail}")
    return result.stdout.decode("utf-8")


def write_file_bytes(path: Path | str, data: bytes) -> None:
    """Write binary *data* to *path*, creating parent directories as needed."""
    path = Path(path)
    path.parent.mkdir(parents=True, exist_ok=True)
    if path.is_file():
        try:
            if path.read_bytes() == data:
                return
        except OSError:
            pass
    _retry_windows_transient_write(path, lambda: path.write_bytes(data))


def md5_hash(file_path: Path | str, block_size: int = 2 ** 20) -> str | None:
    """Return the hex MD5 digest of a file, or ``None`` on error."""
    try:
        md5 = hashlib.md5()
        with open(file_path, "rb") as f:
            while chunk := f.read(block_size):
                md5.update(chunk)
        return md5.hexdigest()
    except Exception as exc:
        logger.error("MD5 error for %s: %s", file_path, exc)
        return None


def sha256_hash(file_path: Path | str, block_size: int = 2 ** 20) -> str | None:
    """Return the hex SHA-256 digest of a file, or ``None`` on error.

    产物清单(manifest.json)用 sha256 而不是上面的 md5:清单是给 Go / C++ 双端做
    「两边加载的是不是同一批表」校验用的,属于一致性凭据,不该再用 md5。
    """
    try:
        digest = hashlib.sha256()
        with open(file_path, "rb") as f:
            while chunk := f.read(block_size):
                digest.update(chunk)
        return digest.hexdigest()
    except Exception as exc:
        logger.error("SHA-256 error for %s: %s", file_path, exc)
        return None


def md5_copy_file(src: Path, dst: Path) -> None:
    """Copy *src* → *dst* only when content differs (by MD5)."""
    dst.parent.mkdir(parents=True, exist_ok=True)
    src_digest = md5_hash(src)
    if src_digest is None:
        raise OSError(f"无法读取部署源文件: {src}")
    if dst.exists():
        dst_digest = md5_hash(dst)
        if dst_digest is None:
            raise OSError(f"无法读取部署目标文件: {dst}")
        if src_digest == dst_digest:
            return
    _retry_windows_transient_write(dst, lambda: shutil.copyfile(str(src), str(dst)))
    logger.debug("Copied %s → %s", src, dst)


def md5_copy_dir(src_dir: Path, dst_dir: Path) -> None:
    """Recursively copy *src_dir* → *dst_dir*, skipping unchanged files."""
    src_dir = Path(src_dir)
    dst_dir = Path(dst_dir)
    if not src_dir.exists():
        raise FileNotFoundError(f"部署源目录不存在: {src_dir}")
    dst_dir.mkdir(parents=True, exist_ok=True)
    for item in src_dir.iterdir():
        dst_item = dst_dir / item.name
        if item.is_dir():
            md5_copy_dir(item, dst_item)
        elif item.is_file():
            md5_copy_file(item, dst_item)


def md5_copy(src: str | Path, dst: str | Path) -> None:
    """Smart dispatcher: copy file or directory with MD5 change detection."""
    src, dst = Path(src), Path(dst)
    if src.is_file():
        md5_copy_file(src, dst)
    elif src.is_dir():
        md5_copy_dir(src, dst)
    else:
        raise FileNotFoundError(f"部署源不存在: {src}")


# 独立维护文件白名单:手写文件和其他生成器产物本就没有导表源文件,不算陈旧产物。
# 路径是相对目标目录的 posix 形式。新增手写文件必须登记在这里,否则每次导表都会告警。
_DEPLOY_KEEP: frozenset[str] = frozenset({
    "table/table_test.go",  # 手写的表加载冒烟测试
    "persistschema/persistschema.go",  # proto-gen 按 proto/persist_schema_gen.txt 生成
    "clientrpc/methods.go",  # proto-gen 按客户端协议服务与方法选项生成
})

# 只对这些后缀查陈旧产物(编译单元;.json/.pb 等数据产物由 manifest 与业务自行管理)。
_ORPHAN_SUFFIXES: frozenset[str] = frozenset(
    {".go", ".h", ".hpp", ".cpp", ".java", ".cs", ".py"})


def report_orphans(src_dirs: list[Path] | tuple[Path, ...], dst_dir: Path | str) -> list[Path]:
    """报告部署目标树里「所有源树都已经没有、但目标树还留着」的生成产物。

    src_dirs 必须是**部署到同一个 dst_dir 的全部源目录**,不能逐对调用:
    exporter_config.yaml 里 Java 就有两个不同的 src 部署到同一个
    `java/config_node/src/main/java/com/game/table`(代码树 + proto 产物树),
    逐对判定会把另一对的产物全报成陈旧。

    md5_copy_dir 只覆盖同名文件、**从不删除多余文件**。这带来一类会反复发生的事故:
    导表器一改输出布局(重命名、换目录、某张表下线),旧产物就永久留在目标树里,
    而且看起来和新产物一模一样。真实案例——Go 位序常量曾从平铺改为按包分子目录,
    平铺副本没人删,导致 `go/shared` 整模块 `go build ./...` 直接失败
    (一个目录两个 package),而各服务模块因为没 import 它反而是绿的,坑一直藏到 CI 全模块构建。

    **只报告不删除**:目标树里合法地混着手写文件(见 _DEPLOY_KEEP),自动删除的爆炸半径
    远大于收益。返回可疑文件列表供调用方打日志 / 在 CI 里升级为失败。
    """
    dst_dir = Path(dst_dir)
    sources = [Path(s) for s in src_dirs if Path(s).is_dir()]
    if not sources or not dst_dir.is_dir():
        return []

    orphans: list[Path] = []
    for dst_file in sorted(dst_dir.rglob("*")):
        if not dst_file.is_file() or dst_file.suffix not in _ORPHAN_SUFFIXES:
            continue
        rel = dst_file.relative_to(dst_dir)
        if rel.as_posix() in _DEPLOY_KEEP:
            continue
        if not any((src / rel).exists() for src in sources):
            orphans.append(dst_file)
    return orphans


def ensure_dirs(*dirs: Path | str) -> None:
    """Create directories if they do not already exist."""
    for d in dirs:
        Path(d).mkdir(parents=True, exist_ok=True)


def list_xlsx(directory: Path) -> list[Path]:
    """Return all *.xlsx* files directly under *directory*."""
    if not directory.exists():
        return []
    return sorted(
        f for f in directory.iterdir()
        if f.is_file() and f.suffix == ".xlsx" and not f.name.startswith("~$")
    )
