// PlayerTeamSystem::RefreshTeammateAoi(team-system.md §F.4)。
//
// 刻意与 player_team.cpp 分成两个编译单元:这里只依赖 ECS + InterestSystem。
// cpp/tests/aoi_test 链接 scene.lib 测这个函数时,静态库只会拉进本 .obj;
// 若写在 player_team.cpp 里,会连带拉进 PlayerBattleSystem(battle.lib)与
// scene_manager gRPC 客户端,而 aoi_test.vcxproj 不链接 battle.lib。

#include "player_team.h"

#include "proto/common/component/team_comp.pb.h"
#include "spatial/comp/scene_node_scene_comp.h"
#include "spatial/constants/aoi_priority.h"
#include "spatial/system/interest.h"
#include "thread_context/ecs_context.h"

namespace
{
	// 与 aoi.cpp DetermineAoiPriority 同一条判定:双方都有 TeamId,team_id 非 0 且相等。
	bool IsSameTeam(entt::entity lhs, entt::entity rhs)
	{
		const auto* lhsTeam = tlsEcs.actorRegistry.try_get<TeamId>(lhs);
		const auto* rhsTeam = tlsEcs.actorRegistry.try_get<TeamId>(rhs);
		return lhsTeam != nullptr && rhsTeam != nullptr && lhsTeam->team_id() != 0 &&
			   lhsTeam->team_id() == rhsTeam->team_id();
	}

	// 按双方当前的 TeamId 修正 watcher 对 target 的空间标签(只有显式来源的条目没有这个标签,两个调用都静默不动)。
	void FixTeammateEntry(entt::entity watcher, entt::entity target)
	{
		if (IsSameTeam(watcher, target))
		{
			InterestSystem::UpgradePriority(watcher, target, AoiPriority::kTeammate);
		}
		else
		{
			InterestSystem::DowngradePriority(watcher, target, AoiPriority::kTeammate, AoiPriority::kNormal);
		}
	}
} // namespace

void PlayerTeamSystem::RefreshTeammateAoi(entt::entity player)
{
	if (!tlsEcs.actorRegistry.valid(player))
	{
		return;
	}

	// 按已有的关注关系找人,不按格子找:离开半径大于本格加六邻格保证覆盖的范围(spatial/constants/view.h),
	// 仍互相可见的两人可能已在七格之外。两张索引各管一个方向,关系不对称(容量满被淘汰 / CanSee 单向)也不会漏。
	// 修正只改标签、不增删关系,可以边遍历边改。
	if (const auto* list = tlsEcs.actorRegistry.try_get<AoiListComp>(player))
	{
		for (const auto& [target, entry] : list->entries)
		{
			FixTeammateEntry(player, target); // 我关注的
		}
	}
	if (const auto* index = tlsEcs.actorRegistry.try_get<AoiWatchersComp>(player))
	{
		for (const auto& [watcher, visible] : index->watchers)
		{
			FixTeammateEntry(watcher, player); // 关注我的
		}
	}
}
