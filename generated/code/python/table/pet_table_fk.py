"""Pet 的外键跨表查询助手（自动生成，请勿手改）。

DO NOT EDIT — regenerate from Excel via Data Table Exporter.

这里只做一件事：把 Pet 行里存的**目标表 id** 解析成目标表的行。
解析结果和源行一样属于「当前快照」，同样的热更契约：**只存 id，不存行**。

放在独立模块而不是塞进 pet_table.py，是因为它要 import 目标表的
管理器；写在一起时两张互相引用的表就会在 import 期成环。
"""

from __future__ import annotations

import pet_table_pb2 as _pb
import attributeautoplan_table_pb2 as _pb_attributeautoplan

from .pet_table import PetTableManager
from .attributeautoplan_table import AttributeAutoPlanTableManager

Row = _pb.PetTable


def get_auto_plan_id_row(row: Row) -> _pb_attributeautoplan.AttributeAutoPlanTable | None:
    """解析 Pet.auto_plan_id -> AttributeAutoPlan 行；解析不到返回 ``None``。"""
    return AttributeAutoPlanTableManager.instance().find_by_id(row.auto_plan_id)


def get_auto_plan_id_row_by_id(table_id: int) -> _pb_attributeautoplan.AttributeAutoPlanTable | None:
    """同上，入参换成 Pet 自己的 id。"""
    row = PetTableManager.instance().find_by_id(table_id)
    if row is None:
        return None
    return get_auto_plan_id_row(row)


# ---- 反向外键（HasMany）：按外键列的值反查源表的行 ----


def find_rows_by_auto_plan_id(key: int) -> tuple[Row, ...]:
    """反查：全部 auto_plan_id == key 的 Pet 行。走的是已建好的二级索引。"""
    return PetTableManager.instance().get_by_auto_plan_id(key)
