"""生成 ``data/AGENTS.md`` 里的配置表索引块。

索引是给**检索**用的:人或 agent 想知道「哪张表有 bit_index」「谁引用了 Reward」
「等级列叫什么」,应该 grep 这一份,而不是逐个打开 .proto 或 xlsx。

手写的散文部分在标记之外,不会被覆盖;只有 ``BEGIN`` 与 ``END`` 之间的内容会重写。
导表(core/orchestrator.py)每次收尾都重写它;CI 用 ``tools/gen_schema_index.py --check`` 兜底。
2026-12-19 之前要人记得改完表另跑工具,main 的导表器 CI 因此连红过 8 次
(docs/design/smoke-only-defect-gates.md §7 A)。
"""

from __future__ import annotations

import logging
from pathlib import Path

import openpyxl

from core.config_loader import ExporterConfig
from core.file_utils import list_xlsx
from core.table_source import index_schema_protos, read_all_tables

logger: logging.Logger = logging.getLogger(__name__)

BEGIN = "<!-- BEGIN GENERATED: schema-index -->"
END = "<!-- END GENERATED -->"


class SchemaIndexError(RuntimeError):
    """索引所在的文件或其中的标记缺失;硬写会毁掉手写部分,必须人工修好。"""


def _rows_of(xlsx: Path, sheet: str, begin_row: int) -> int:
    wb = openpyxl.load_workbook(xlsx, read_only=True)
    try:
        ws = wb[sheet]
        return sum(1 for r in ws.iter_rows(min_row=begin_row, values_only=True)
                   if r and r[0] is not None)
    finally:
        wb.close()


def _cell(items) -> str:
    return "`" + "` `".join(items) + "`" if items else "—"


def build_block(cfg: ExporterConfig) -> str:
    # 自己重读表,不收导表流水线里的 tables:生成器若改过 TableSchema,导表写的和 CI 查的就会永远对不上。
    tables = sorted(read_all_tables(cfg), key=lambda t: t.name)
    index = index_schema_protos(cfg.schema_dir)
    by_sheet = {t.name: t for t in tables}
    rows_cache = {}
    for xlsx in list_xlsx(cfg.data_dir):
        wb = openpyxl.load_workbook(xlsx, read_only=True)
        sheet = wb.sheetnames[0] if wb.sheetnames else ""
        wb.close()
        if sheet in by_sheet:
            rows_cache[sheet] = (xlsx.name, _rows_of(xlsx, sheet, cfg.data_begin_row))

    out: list[str] = [BEGIN, ""]
    out.append("<!-- 由 tools/data_table_exporter/core/generators/schema_index_gen.py 生成(导表时自动重写),不要手改 -->")
    out.append("")
    out.append("| 表 | 源表 | 权威 schema | 列 | 字段 | 行 | 唯一键 | 多值键 | 索引 | 外键 | 位序 | 表达式 | 子消息 |")
    out.append("|---|---|---|---:|---:|---:|---|---|---|---|---|---|---|")
    for t in tables:
        src, nrows = rows_cache.get(t.name, ("?", 0))
        proto = index[t.name].name if t.name in index else "—"
        uniq = [c.name for c in t.table_keys if not c.is_multi_key]
        multi = [c.name for c in t.table_keys if c.is_multi_key]
        idx = [c.name for c in t.index_columns]
        fks = ["%s→%s.%s" % (c.name, c.foreign_key.target_table, c.foreign_key.target_column)
               for c in t.foreign_key_columns]
        fks += ["%s→%s.id(组)" % (c.name, c.group_foreign_key.target_table)
                for c in t.group_foreign_key_columns]
        bits = [c.name for c in t.bit_index_columns]
        exprs = ["%s:%s" % (c.name, c.expression_type) for c in t.expression_columns]
        subs = sorted(t.groups)
        out.append("| **%s** | `%s` | `%s` | %d | %d | %d | %s | %s | %s | %s | %s | %s | %s |"
                   % (t.name, src, proto, len(t.columns), len(t.field_numbers), nrows,
                      _cell(uniq), _cell(multi), _cell(idx), _cell(fks),
                      _cell(bits), _cell(exprs), _cell(subs)))

    out.append("")
    out.append("合计 **%d** 张表、**%d** 个物理列、**%d** 个进产物的字段。"
               % (len(tables), sum(len(t.columns) for t in tables),
                  sum(len(t.field_numbers) for t in tables)))
    out.append("")
    out.append(END)
    return "\n".join(out)


def render_index(cfg: ExporterConfig, text: str) -> str:
    """返回把 *text* 两个标记之间换成当前索引后的全文。"""
    if BEGIN not in text or END not in text:
        raise SchemaIndexError("missing markers %s / %s" % (BEGIN, END))
    head, rest = text.split(BEGIN, 1)
    _old, tail = rest.split(END, 1)
    return head + build_block(cfg) + tail


def generate_schema_index(cfg: ExporterConfig) -> None:
    """导表收尾时重写索引块;没配 schema_index_file 就不做,内容没变就不碰文件。"""
    target = cfg.schema_index_file
    if target is None:
        return
    if not target.exists():
        raise SchemaIndexError("%s does not exist; the index block must live in that handwritten file" % target)
    text = target.read_text(encoding="utf-8")
    new = render_index(cfg, text)
    if new == text:
        return
    target.write_text(new, encoding="utf-8", newline="\n")
    logger.info("Updated the schema index in %s", target)
