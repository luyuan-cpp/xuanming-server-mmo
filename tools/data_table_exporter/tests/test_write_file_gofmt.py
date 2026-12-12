"""write_file 写 .go 时先过 gofmt(docs/design/go-format-gate.md)。

导表器写出的 Go 生成物(表代码、常量、tip 段表、多语言 ID 等)都经过 core.file_utils.write_file,
这里钉住三件事:Go 输出排好版再落盘;解析不了的 Go 不落盘;别的后缀原样写。
需要 gofmt 在 PATH 上:CI 由 exporter-tests.yml 装 Go,本机有 Go 工具链即可。
"""

from pathlib import Path

import pytest

from core.file_utils import write_file


def test_go_output_is_gofmt_formatted(tmp_path: Path):
    target = tmp_path / "pkg" / "sample.go"
    write_file(target, "\npackage sample\n\nconst (\n    A = 1\n    Longer = 2\n)\n\n\n")
    assert target.read_bytes() == b"package sample\n\nconst (\n\tA      = 1\n\tLonger = 2\n)\n"


def test_go_output_that_does_not_parse_is_not_written(tmp_path: Path):
    target = tmp_path / "broken.go"
    with pytest.raises(ValueError, match="does not parse"):
        write_file(target, "package broken\n\nfunc {\n")
    assert not target.exists()


def test_other_outputs_are_written_verbatim(tmp_path: Path):
    target = tmp_path / "sample.h"
    write_file(target, "    int value;\n\n\n")
    assert target.read_bytes() == b"    int value;\n\n\n"
