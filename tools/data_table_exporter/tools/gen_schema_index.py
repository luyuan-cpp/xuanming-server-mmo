#!/usr/bin/env python3
"""重写或检查 ``data/AGENTS.md`` 里的配置表索引块。

索引怎么生成见 ``core/generators/schema_index_gen.py``。导表每次收尾都会重写它,
所以平时不用手跑本工具;只想刷新索引而不导表时才用。CI 用 ``--check`` 兜底:
提交的索引和表对不上就红,照报错重新导表(或跑本工具)后把 data/AGENTS.md 一起提交。

用法::

    py tools/data_table_exporter/tools/gen_schema_index.py
    py tools/data_table_exporter/tools/gen_schema_index.py --check   # CI:过期即失败
"""

from __future__ import annotations

import argparse
import logging
import sys
from pathlib import Path

_HERE = Path(__file__).resolve().parent
_ROOT = _HERE.parent
if str(_ROOT) not in sys.path:
    sys.path.insert(0, str(_ROOT))

from core.config_loader import load_config                         # noqa: E402
from core.generators.schema_index_gen import SchemaIndexError, render_index  # noqa: E402

logger = logging.getLogger("gen_schema_index")


def main(argv: list[str] | None = None) -> int:
    ap = argparse.ArgumentParser(description="Generate the config table index block in data/AGENTS.md.")
    ap.add_argument("config", nargs="?", default=None)
    ap.add_argument("--target", default=None, help="defaults to <data_dir>/AGENTS.md")
    ap.add_argument("--check", action="store_true", help="only check whether the block is up to date; do not write to disk")
    args = ap.parse_args(argv)

    logging.basicConfig(level=logging.INFO, format="%(levelname)s %(message)s")
    cfg = load_config(args.config)
    target = Path(args.target) if args.target else (cfg.schema_index_file or cfg.data_dir / "AGENTS.md")
    if not target.exists():
        logger.error("%s does not exist; the index block must be embedded in a handwritten knowledge-base file, so create that file first", target)
        return 1

    text = target.read_text(encoding="utf-8")
    try:
        new = render_index(cfg, text)
    except SchemaIndexError as exc:
        logger.error("%s: %s", target.name, exc)
        return 1

    if args.check:
        if new != text:
            logger.error("The index block in %s is out of date; rerun the table export (or this tool) "
                         "and commit %s with the tables", target.name, target.name)
            return 1
        logger.info("The index block in %s is up to date", target.name)
        return 0

    if new == text:
        logger.info("%s unchanged", target.name)
        return 0
    target.write_text(new, encoding="utf-8", newline="\n")
    logger.info("Updated %s", target)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
