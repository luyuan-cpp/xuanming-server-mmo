#!/usr/bin/env python3
"""客户端可见的配置表文字都要在 data/localization/TableText.xlsx 里有译文行,且中文基准与源表一致。只读。

服务端只下发行 ID,玩家看到的名字和说明都来自客户端配置表(docs/design/localization-ui-text-system.md §九)。TableText
漏一格,英文客户端就显示中文,而编译、冒烟都不会报错。2026-12-11 加这条检查时实测漏了 410 格(后加的名著角色与灵宠)。

谁跑、何时跑:导表在任何产物落盘前就查这一条,漏译直接导表失败(2026-12-19 起,规则在
core/table_text_coverage.py);CI「导表器单元测试」每次动到 data/ 下的 xlsx 或导表器时用本脚本再查一遍。
不想导表、只想单查时本地跑
    cd tools/data_table_exporter && python tools/check_table_text_coverage.py
红了怎么办:按输出里的「表[行 ID].列」在 TableText.xlsx 补一行(table_name | row_id | field_name | zh_cn | en);
报 out of date 的,把 zh_cn 改成源表现在的文字,并重译 en。
"""

from __future__ import annotations

import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from core.config_loader import load_config  # noqa: E402
from core.generators.localization_gen import _read_table_overlay_workbook  # noqa: E402
from core.table_source import read_all_tables  # noqa: E402
from core.table_text_coverage import find_untranslated_cells  # noqa: E402


def main() -> int:
    cfg = load_config()
    loc = cfg.localization
    errors: list[str] = []
    entries = _read_table_overlay_workbook(
        loc.table_overlay_file, lang_codes=[lang.code for lang in loc.languages],
        default_lang=loc.default_language, begin_row=loc.data_begin_row, errors=errors)
    problems = errors + find_untranslated_cells(cfg, read_all_tables(cfg), entries)
    for problem in problems:
        print(problem, file=sys.stderr)
    if problems:
        print(f"table text coverage check failed: {len(problems)} problem(s); see this script's header", file=sys.stderr)
        return 1
    print(f"table text coverage check passed: {len(entries)} translated cells")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
