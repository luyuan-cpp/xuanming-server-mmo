#pragma once

#include <cstddef>
#include <cstdint>
#include <functional>
#include <string>
#include <string_view>
#include <utility>

#include "localization/server_text_ids.h"

namespace schemename
{

inline constexpr uint32_t kDefaultMaxNameCodePoints = 12u;

using NameFilterFn = std::function<bool(std::string_view)>;

enum class ValidateResult : uint8_t
{
	kOk = 0,
	kInvalidFormat = 1,
	kReservedTokenPrefix = 2,
	kFilterUnavailable = 3,
	kBlockedByFilter = 4,
};

// 全场景共享的 UGC 方案名内容安全过滤器槽位（装备/战法/加点/书签共用同一注入源，未注入时 fail-closed 拒绝）。
inline NameFilterFn& SharedNameFilterSlot()
{
	static NameFilterFn slot;
	return slot;
}

inline void SetNameFilter(NameFilterFn fn)
{
	SharedNameFilterSlot() = std::move(fn);
}

inline const NameFilterFn& GetNameFilter()
{
	return SharedNameFilterSlot();
}

// 场景节点启动时可注入的同步底线词表过滤函数（防止未接入外部异步审核服务时误拒合法方案名；
// ValidateSchemeNameDetailed 本身不默认回退到此函数，未调用 SetNameFilter 时仍严格 fail-closed）。
inline bool BaselineSyncNameFilter(std::string_view name)
{
	std::string lower;
	lower.reserve(name.size());
	for (const unsigned char ch : name)
	{
		if (ch >= 'A' && ch <= 'Z')
		{
			lower.push_back(static_cast<char>(ch + ('a' - 'A')));
		}
		else
		{
			lower.push_back(static_cast<char>(ch));
		}
	}
	static constexpr std::string_view kBaselineBlocked[] = {
		"官方", "客服", "管理员", "系统消息", "外挂", "代充", "私服", "gm", "admin",
	};
	for (const std::string_view term : kBaselineBlocked)
	{
		if (lower.find(term) != std::string::npos)
		{
			return false;
		}
	}
	return true;
}

inline bool IsInvisibleCodePoint(uint32_t cp)
{
	return cp == 0x20 || cp == 0xA0 || (cp >= 0x2000 && cp <= 0x200F) || cp == 0x2028 || cp == 0x2029 ||
		   cp == 0x202F || cp == 0x205F || cp == 0x2060 || cp == 0x3000 || cp == 0xFEFF;
}

inline bool HasReservedTokenPrefix(std::string_view name)
{
	if (name.starts_with(localization::kWireTokenPrefix))
	{
		return true;
	}
	// 同时拦截前导 ASCII 空白后紧跟 "@@i18n:" 的绕过尝试。
	std::size_t pos = 0;
	while (pos < name.size() && (name[pos] == ' ' || name[pos] == '\t'))
	{
		++pos;
	}
	return name.substr(pos).starts_with(localization::kWireTokenPrefix);
}

// 名称合法性校验：
// 1. UTF-8 1..maxCodePoints 字符、非全空白、无控制字符/非法序列/富文本尖括号；
// 2. 禁止以 "@@i18n:" 开头，防止玩家伪造服务端多语言令牌；
// 3. 必须经过注入的内容安全过滤器，未注入时 fail-closed 返回 kFilterUnavailable。
inline ValidateResult ValidateSchemeNameDetailed(std::string_view name,
												 const NameFilterFn& contentSafetyFilter = GetNameFilter(),
												 uint32_t maxCodePoints = kDefaultMaxNameCodePoints)
{
	if (name.empty() || maxCodePoints == 0u)
	{
		return ValidateResult::kInvalidFormat;
	}
	if (HasReservedTokenPrefix(name))
	{
		return ValidateResult::kReservedTokenPrefix;
	}
	uint32_t codePoints = 0;
	bool hasVisible = false;
	for (std::size_t i = 0; i < name.size();)
	{
		const auto c = static_cast<unsigned char>(name[i]);
		if (c < 0x20 || c == 0x7F || c == '<' || c == '>')
		{
			return ValidateResult::kInvalidFormat;
		}
		uint32_t cp = c;
		std::size_t len = 1;
		uint32_t minCp = 0;
		if (c < 0x80)
		{
			len = 1;
			minCp = 0;
		}
		else if ((c & 0xE0) == 0xC0)
		{
			cp = c & 0x1F;
			len = 2;
			minCp = 0x80;
		}
		else if ((c & 0xF0) == 0xE0)
		{
			cp = c & 0x0F;
			len = 3;
			minCp = 0x800;
		}
		else if ((c & 0xF8) == 0xF0)
		{
			cp = c & 0x07;
			len = 4;
			minCp = 0x10000;
		}
		else
		{
			return ValidateResult::kInvalidFormat;
		}
		if (i + len > name.size())
		{
			return ValidateResult::kInvalidFormat;
		}
		for (std::size_t k = 1; k < len; ++k)
		{
			const auto cc = static_cast<unsigned char>(name[i + k]);
			if ((cc & 0xC0) != 0x80)
			{
				return ValidateResult::kInvalidFormat;
			}
			cp = (cp << 6) | (cc & 0x3F);
		}
		if (cp < minCp || cp > 0x10FFFF || (cp >= 0xD800 && cp <= 0xDFFF) || (cp >= 0x80 && cp <= 0x9F))
		{
			return ValidateResult::kInvalidFormat;
		}
		i += len;
		++codePoints;
		if (codePoints > maxCodePoints)
		{
			return ValidateResult::kInvalidFormat;
		}
		if (!IsInvisibleCodePoint(cp))
		{
			hasVisible = true;
		}
	}
	if (!hasVisible)
	{
		return ValidateResult::kInvalidFormat;
	}
	if (!contentSafetyFilter)
	{
		return ValidateResult::kFilterUnavailable;
	}
	if (!contentSafetyFilter(name))
	{
		return ValidateResult::kBlockedByFilter;
	}
	return ValidateResult::kOk;
}

inline bool ValidateSchemeName(std::string_view name,
							   const NameFilterFn& contentSafetyFilter = GetNameFilter(),
							   uint32_t maxCodePoints = kDefaultMaxNameCodePoints)
{
	return ValidateSchemeNameDetailed(name, contentSafetyFilter, maxCodePoints) == ValidateResult::kOk;
}

// 默认方案名（统一产出多语言令牌，不走玩家自定义名过滤）。
inline std::string DefaultSchemeName(uint32_t schemeId)
{
	switch (schemeId)
	{
	case 1u: return localization::Encode(localization::kServerSchemeDefault1);
	case 2u: return localization::Encode(localization::kServerSchemeDefault2);
	case 3u: return localization::Encode(localization::kServerSchemeDefault3);
	case 4u: return localization::Encode(localization::kServerSchemeDefault4);
	case 5u: return localization::Encode(localization::kServerSchemeDefault5);
	case 6u: return localization::Encode(localization::kServerSchemeDefault6);
	case 7u: return localization::Encode(localization::kServerSchemeDefault7);
	case 8u: return localization::Encode(localization::kServerSchemeDefault8);
	case 9u: return localization::Encode(localization::kServerSchemeDefault9);
	default:
	{
		const std::string idStr = std::to_string(schemeId);
		return localization::Encode(localization::kServerSchemeDefaultFmt, {idStr});
	}
	}
}

} // namespace schemename
