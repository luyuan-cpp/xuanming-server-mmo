#pragma once

// 合服映射的不可变快照。规则与 Go 的 placement.MergedZones(go/shared/placement/merged_zone.go)、Java 的 MergedZoneResolver
// 一致:沿「源区 → 目标区」一跳一跳走到没被合走的区为止;成环、超过 kMaxHops 跳、目标区是 0 都只可能是映射写坏了,整份不用。
//
// 合服只写这一份映射,不改业务数据(docs/ops/merge-zone-runbook.md),所以按区分组的地方都先解析成最终区再用。
// 映射由调用方从 data_service 读(GetMergedZones),这里只做计算。

#include <cstdint>
#include <map>
#include <optional>
#include <vector>

class MergedZones
{
public:
	static constexpr int kMaxHops = 16;

	// 没有任何合服。
	MergedZones() = default;

	// mergedInto 是原始映射(源区 → 目标区)。任何一条链解析不出最终区就回空:用错的映射会把人分进错的区,宁可沿用上一份。
	static std::optional<MergedZones> Build(const std::map<uint32_t, uint32_t> &mergedInto)
	{
		MergedZones zones;
		for (const auto &[sourceZone, _] : mergedInto)
		{
			uint32_t current = sourceZone;
			for (int hops = 0;; ++hops)
			{
				const auto next = mergedInto.find(current);
				if (next == mergedInto.end())
				{
					break;
				}
				if (next->second == 0 || hops == kMaxHops)
				{
					return std::nullopt;
				}
				current = next->second;
			}
			zones.finalZoneBySource[sourceZone] = current;
		}
		return zones;
	}

	// zoneId 沿映射解析到的最终区;没有被合走的区就是它自己。
	uint32_t Final(uint32_t zoneId) const
	{
		const auto merged = finalZoneBySource.find(zoneId);
		return merged == finalZoneBySource.end() ? zoneId : merged->second;
	}

	// 最终解析到 finalZoneId 的全部源区,不含它自己,升序。
	std::vector<uint32_t> SourcesOf(uint32_t finalZoneId) const
	{
		std::vector<uint32_t> sources;
		for (const auto &[sourceZone, finalZone] : finalZoneBySource)
		{
			if (finalZone == finalZoneId)
			{
				sources.push_back(sourceZone);
			}
		}
		return sources;
	}

private:
	std::map<uint32_t, uint32_t> finalZoneBySource;
};
