"""改表脚本把 xlsx 写回磁盘的唯一入口（data/AGENTS.md「脚本改表」）。

直接 wb.save(原表) 有两个毛病：
- 写到一半断电、掉盘或被杀，表只剩空壳（2026-12-12 UiText_WorldAndCore.xlsx 只剩 22 字节，还推上了 main）；
- 几个窗口同时改同一张表时，后存的整表写回，悄悄抹掉先存的改动。

所以先写同目录的临时文件并落盘，确认原表从本脚本读取以来没变过，再一步替换。
临时文件每次另起名字：两个进程同时写同一张表时，若共用一个临时文件名，一个会把另一个写到一半的文件换上去。
tools/scripts/tests/test_xlsx_atomic_save.py 扫 tools/ 下的脚本，直接调 .save(...) 写表就报错。
"""

from __future__ import annotations

import hashlib
import os
import shutil
import sys
import tempfile
from pathlib import Path


def file_digest(path: Path) -> str | None:
    """文件内容的 SHA-256；文件还不存在（本脚本要新建的表）时为 None。在读表之前取，写回时交给 save_unless_changed。"""
    try:
        return hashlib.sha256(Path(path).read_bytes()).hexdigest()
    except FileNotFoundError:
        return None


def save_unless_changed(wb, path: Path, loaded_digest: str | None) -> None:
    """把 wb 写回 path。loaded_digest 是读表之前的 file_digest(path)：那之后表被别的进程改过、或要新建的表已被别人建了，就什么都不写并退出。"""
    path = Path(path)
    handle, temp_name = tempfile.mkstemp(dir=path.parent, prefix=f".{path.name}.", suffix=".tmp")
    os.close(handle)
    temp = Path(temp_name)
    try:
        wb.save(temp)
        with temp.open("r+b") as f:
            os.fsync(f.fileno())
        if path.exists():
            shutil.copymode(path, temp)  # mkstemp 建的文件只有本人可读写，换上去之前沿用原表的权限
        if file_digest(path) != loaded_digest:
            sys.exit(f"{path.name} was changed by another process after this script read it; nothing was written, rerun this script")
        os.replace(temp, path)
    finally:
        temp.unlink(missing_ok=True)
