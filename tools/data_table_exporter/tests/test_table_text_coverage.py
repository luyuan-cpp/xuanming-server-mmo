"""check_table_text_coverage 的判据:哪些格子算漏译。真实表由 CI 里单独一步核对,这里只用现造的表。"""

from __future__ import annotations

import sys
from pathlib import Path

from conftest import Field, TableSpec, build_tables
from core.config_loader import LocalizationConfig, LocalizationLanguageConfig
from core.generators.localization_gen import TableTextRowEntry

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "tools"))
from check_table_text_coverage import find_untranslated_cells  # noqa: E402


def test_only_client_visible_chinese_cells_need_an_up_to_date_translation(cfg):
    cfg.localization = LocalizationConfig(default_language="zh_cn", languages=[
        LocalizationLanguageConfig(code="zh_cn"), LocalizationLanguageConfig(code="en")])
    tables = build_tables(cfg, [TableSpec(
        name="Gift",
        fields=[
            Field(name="id", type="uint32", owner="common", options="key"),
            Field(name="name", type="string", owner="common"),
            Field(name="icon_key", type="string", owner="common"),
            Field(name="note", type="string", owner="server"),
        ],
        rows=[
            [1, "青莲", "UI/1", "服务端备注"],
            [2, "红梅", "UI/2", None],
            [3, "新名字", "UI/3", None],
            [4, "没译完", "UI/4", None],
        ],
    )])
    entries = [
        TableTextRowEntry("Gift", 1, "name", {"zh_cn": "青莲", "en": "Azure Lotus"}, 3),
        TableTextRowEntry("Gift", 3, "name", {"zh_cn": "旧名字", "en": "Old Name"}, 4),
        TableTextRowEntry("Gift", 4, "name", {"zh_cn": "没译完"}, 5),
    ]

    assert find_untranslated_cells(cfg, tables, entries) == [
        "Gift[2].name: missing in TableText.xlsx",
        "Gift[3].name: zh_cn in TableText.xlsx is out of date",
        "Gift[4].name: en is empty",
    ]
