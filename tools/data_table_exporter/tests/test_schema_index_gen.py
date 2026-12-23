"""导表收尾重写 data/AGENTS.md 的索引块:只动两个标记之间,手写部分原样保留;没配目标就一个字节都不写。"""

from __future__ import annotations

import pytest

from conftest import Field, TableSpec, write_xlsx
from core.generators.schema_index_gen import BEGIN, END, SchemaIndexError, generate_schema_index


def _seed(cfg) -> None:
    write_xlsx(cfg.data_dir, TableSpec(
        name="Reward",
        fields=[Field(name="id", options="key"), Field(name="item_id")],
        rows=[[1, 101], [2, 102]],
    ))


def test_rewrites_only_the_marked_block(cfg):
    _seed(cfg)
    cfg.schema_index_file = cfg.data_dir / "AGENTS.md"
    cfg.schema_index_file.write_text("# 手写\n" + BEGIN + "\n过期的块\n" + END + "\n尾巴\n", encoding="utf-8")

    generate_schema_index(cfg)

    text = cfg.schema_index_file.read_text(encoding="utf-8")
    assert text.startswith("# 手写\n" + BEGIN)
    assert text.endswith(END + "\n尾巴\n")
    assert "过期的块" not in text
    assert "| **Reward** | `Reward.xlsx` |" in text

    generate_schema_index(cfg)
    assert cfg.schema_index_file.read_text(encoding="utf-8") == text


def test_missing_markers_abort(cfg):
    _seed(cfg)
    cfg.schema_index_file = cfg.data_dir / "AGENTS.md"
    cfg.schema_index_file.write_text("# 标记被删了\n", encoding="utf-8")

    with pytest.raises(SchemaIndexError):
        generate_schema_index(cfg)
    assert cfg.schema_index_file.read_text(encoding="utf-8") == "# 标记被删了\n"


def test_unconfigured_target_writes_nothing(cfg):
    _seed(cfg)
    assert cfg.schema_index_file is None

    generate_schema_index(cfg)

    assert sorted(p.name for p in cfg.data_dir.iterdir()) == ["Reward.xlsx"]
