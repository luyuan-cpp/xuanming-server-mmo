"""客户端可见的配置表文字都要在 data/localization/TableText.xlsx 里有译文行,且中文基准与源表一致。

服务端只下发行 ID,玩家看到的名字和说明都来自客户端配置表(docs/design/localization-ui-text-system.md §九)。
TableText 漏一格,英文客户端就显示中文,而编译、冒烟都不会报错。导表在任何产物落盘前查这一条
(core/orchestrator.py,2026-12-19 起);CI 用 tools/check_table_text_coverage.py 再查一遍兜底。
"""

from __future__ import annotations

import re

from core.config_loader import ExporterConfig
from core.excel_reader import read_data_rows
from core.generators.localization_gen import TableTextRowEntry
from core.schema import TableSchema

CJK = re.compile("[一-鿿]")

# 客户端表里有中文、但不直接显示给玩家的列。
NOT_DISPLAYED = {
    ("RoleNameRule", "generated_prefix"): "系统生成角色名的前缀;角色名是玩家数据,不随语种变",
}


def find_untranslated_cells(cfg: ExporterConfig, tables: list[TableSchema], entries: list[TableTextRowEntry]) -> list[str]:
    languages = [lang.code for lang in cfg.localization.languages]
    default_language = cfg.localization.default_language
    translated = {(e.table_name, e.row_id, e.field_name): e.translations for e in entries}
    problems = []
    for table in tables:
        columns = [c.name for c in table.columns
                   if c.data_type == "string" and c.owner in cfg.client_owner_types and (table.name, c.name) not in NOT_DISPLAYED]
        for row in read_data_rows(table, cfg) if columns else ():
            for column in columns:
                source = row.get(column)
                if not isinstance(source, str) or not CJK.search(source):
                    continue
                cell = f"{table.name}[{row['id']}].{column}"
                texts = translated.get((table.name, int(row["id"]), column))
                if texts is None:
                    problems.append(f"{cell}: missing in TableText.xlsx")
                elif texts.get(default_language) != source:
                    problems.append(f"{cell}: {default_language} in TableText.xlsx is out of date")
                else:
                    problems += [f"{cell}: {code} is empty" for code in languages if not texts.get(code)]
    return problems
