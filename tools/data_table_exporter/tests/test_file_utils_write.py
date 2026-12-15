"""验证 write_file / write_file_bytes / md5_copy_file 抵御 Windows 瞬时只读 mmap 锁。

Windows 下当 git diff / TGitCache / 杀软等进程对目标文件持有只读内存映射时，
open(..., "w"/"wb") 或 shutil.copyfile 截断已有文件会触发 ERROR_USER_MAPPED_FILE (1224)，
UCRT 将其映射为 OSError(errno.EINVAL, "Invalid argument")；并发占用则报 PermissionError。
"""

from __future__ import annotations

import errno
import mmap
import shutil
import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

_PKG_ROOT = Path(__file__).resolve().parent.parent
if str(_PKG_ROOT) not in sys.path:
    sys.path.insert(0, str(_PKG_ROOT))

from core import file_utils  # noqa: E402
from core.file_utils import md5_copy_file, write_file  # noqa: E402


class TestFileUtilsWindowsLock(unittest.TestCase):
    def test_write_file_skips_unchanged_even_while_mmapped(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            target = Path(tmp) / "login_error_tip.proto"
            content = 'syntax = "proto3";\nenum LoginError { kOk = 0; }\n'
            write_file(target, content)

            with open(target, "rb") as rf:
                with mmap.mmap(rf.fileno(), 0, access=mmap.ACCESS_READ):
                    write_file(target, content)

            self.assertEqual(target.read_text(encoding="utf-8"), content)

    def test_write_file_retries_transient_windows_lock_and_writes_new_content(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            target = Path(tmp) / "login_error_tip.proto"
            write_file(target, "old\n")

            sleeps: list[float] = []
            attempts = 0
            real_write_bytes = Path.write_bytes

            def flaky_write_bytes(self_path: Path, data: bytes) -> int:
                nonlocal attempts
                if self_path == target:
                    attempts += 1
                    if attempts == 1:
                        raise OSError(errno.EINVAL, "Invalid argument", str(self_path))
                    if attempts == 2:
                        raise PermissionError(errno.EACCES, "Permission denied", str(self_path))
                return real_write_bytes(self_path, data)

            with (
                mock.patch.object(file_utils, "_IS_WINDOWS", True),
                mock.patch.object(file_utils.time, "sleep", side_effect=sleeps.append),
                mock.patch.object(Path, "write_bytes", autospec=True, side_effect=flaky_write_bytes),
            ):
                write_file(target, "new\n")

            self.assertEqual(target.read_text(encoding="utf-8"), "new\n")
            self.assertEqual(attempts, 3)
            self.assertEqual(len(sleeps), 2)

    def test_write_file_does_not_retry_einval_for_nonexistent_path(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            target = Path(tmp) / "does_not_exist.proto"
            sleeps: list[float] = []

            def always_einval(self_path: Path, data: bytes) -> int:
                raise OSError(errno.EINVAL, "Invalid argument", str(self_path))

            with (
                mock.patch.object(file_utils, "_IS_WINDOWS", True),
                mock.patch.object(file_utils.time, "sleep", side_effect=sleeps.append),
                mock.patch.object(Path, "write_bytes", autospec=True, side_effect=always_einval),
            ):
                with self.assertRaises(OSError) as ctx:
                    write_file(target, "content\n")

            self.assertEqual(ctx.exception.errno, errno.EINVAL)
            self.assertEqual(sleeps, [])

    def test_md5_copy_file_retries_transient_windows_lock(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            src = Path(tmp) / "src.proto"
            dst = Path(tmp) / "dst.proto"
            src.write_text("new\n", encoding="utf-8")
            dst.write_text("old\n", encoding="utf-8")

            sleeps: list[float] = []
            attempts = 0
            real_copyfile = shutil.copyfile

            def flaky_copyfile(s: str, d: str):
                nonlocal attempts
                attempts += 1
                if attempts == 1:
                    raise OSError(errno.EINVAL, "Invalid argument", d)
                return real_copyfile(s, d)

            with (
                mock.patch.object(file_utils, "_IS_WINDOWS", True),
                mock.patch.object(file_utils.time, "sleep", side_effect=sleeps.append),
                mock.patch.object(file_utils.shutil, "copyfile", side_effect=flaky_copyfile),
            ):
                md5_copy_file(src, dst)

            self.assertEqual(dst.read_text(encoding="utf-8"), "new\n")
            self.assertEqual(attempts, 2)
            self.assertEqual(len(sleeps), 1)


if __name__ == "__main__":
    unittest.main()
