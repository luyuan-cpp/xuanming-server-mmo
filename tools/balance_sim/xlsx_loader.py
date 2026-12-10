"""Load all 84 authoritative .xlsx tables via data_table_exporter + raw openpyxl schema inspection."""

from __future__ import annotations

from dataclasses import dataclass
from pathlib import Path
import sys
from typing import Any

import openpyxl

REPO_ROOT = Path(__file__).resolve().parents[2]
EXPORTER_DIR = REPO_ROOT / "tools" / "data_table_exporter"
EXPORTER_CONFIG = EXPORTER_DIR / "exporter_config.yaml"
DATA_DIR = REPO_ROOT / "data"

if str(EXPORTER_DIR) not in sys.path:
    sys.path.insert(0, str(EXPORTER_DIR))

from core.config_loader import load_config  # noqa: E402
from core.excel_reader import read_data_rows  # noqa: E402
from core.table_source import read_all_tables  # noqa: E402


@dataclass(frozen=True)
class RawSheetAuditInfo:
    file_name: str
    table_name: str
    total_excel_rows: int
    data_row_count: int
    names: list[str]
    types: list[str]
    owners: list[str]
    descs: list[str]


class TableBundle:
    """In-memory index over all 84 root .xlsx tables plus raw sheet headers."""

    def __init__(
        self,
        tables: dict[str, list[dict[str, Any]]],
        raw_sheets: dict[str, RawSheetAuditInfo],
    ) -> None:
        self.tables = tables
        self.raw_sheets = raw_sheets
        self._by_id: dict[str, dict[int, dict[str, Any]]] = {}
        for name, rows in tables.items():
            id_map: dict[int, dict[str, Any]] = {}
            for r in rows:
                if "id" in r and r["id"] is not None:
                    try:
                        id_map[int(r["id"])] = r
                    except (TypeError, ValueError):
                        pass
            self._by_id[name] = id_map

    def rows(self, table_name: str) -> list[dict[str, Any]]:
        return self.tables.get(table_name, [])

    def by_id(self, table_name: str) -> dict[int, dict[str, Any]]:
        return self._by_id.get(table_name, {})

    def get(self, table_name: str, row_id: int) -> dict[str, Any] | None:
        return self._by_id.get(table_name, {}).get(int(row_id))


def _scan_raw_sheets(data_dir: Path) -> dict[str, RawSheetAuditInfo]:
    out: dict[str, RawSheetAuditInfo] = {}
    for xlsx_path in sorted(data_dir.glob("*.xlsx")):
        if xlsx_path.name.startswith("~$"):
            continue
        wb = openpyxl.load_workbook(xlsx_path, data_only=True, read_only=True)
        ws = wb.active
        header_rows: list[list[Any]] = []
        non_empty_data = 0
        for r_idx, row in enumerate(ws.iter_rows(values_only=True)):
            vals = list(row)
            if r_idx < 5:
                header_rows.append(vals)
            elif any(v is not None and str(v).strip() != "" for v in vals):
                non_empty_data += 1
        max_row = ws.max_row or 0
        wb.close()
        names = [str(x or "").strip() for x in (header_rows[0] if len(header_rows) > 0 else [])]
        types = [str(x or "").strip() for x in (header_rows[1] if len(header_rows) > 1 else [])]
        owners = [str(x or "").strip() for x in (header_rows[2] if len(header_rows) > 2 else [])]
        descs = [str(x or "").strip() for x in (header_rows[4] if len(header_rows) > 4 else [])]
        table_name = xlsx_path.stem
        out[table_name] = RawSheetAuditInfo(
            file_name=xlsx_path.name,
            table_name=table_name,
            total_excel_rows=max_row,
            data_row_count=non_empty_data,
            names=names,
            types=types,
            owners=owners,
            descs=descs,
        )
    return out


def load_all_tables(config_path: Path = EXPORTER_CONFIG) -> TableBundle:
    """Load all 84 root tables using the official exporter schema parser."""
    cfg = load_config(config_path)
    schemas = read_all_tables(cfg)
    tables: dict[str, list[dict[str, Any]]] = {}
    for schema in schemas:
        tables[schema.name] = read_data_rows(schema, cfg)
    raw_sheets = _scan_raw_sheets(DATA_DIR)
    return TableBundle(tables=tables, raw_sheets=raw_sheets)
