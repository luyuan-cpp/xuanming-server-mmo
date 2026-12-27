#pragma once

#include "table/code/utilityexpandrule_table.h"

// 便利扩容价目(UtilityExpandRule 单行表,全是真实灵石),按值返回;缺行时各项为 0。
// 价格 0 = 当前不卖:调用方必须先拒绝 0,再比对客户端报价,否则客户端报 0 就等于白送。
inline UtilityExpandRuleTable UtilityExpandRule()
{
	const auto* row = UtilityExpandRuleTableManager::Instance().FindByIdSilent(1u).first;
	return row != nullptr ? *row : UtilityExpandRuleTable{};
}
