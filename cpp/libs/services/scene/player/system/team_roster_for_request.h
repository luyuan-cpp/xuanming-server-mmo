#pragma once

// 为「正在派发的这一条客户端请求」现读到的队伍名单(docs/design/team-system.md §F.2 末「按成员关系放行或定价:先读权威再派发」)。
//
// 为什么不用实体上缓存的 TeamId:它只靠玩家自己的入队 / 离队事件刷新,事件只发一次、会丢;别人入队、离队也不通知自己。
// 拿它放行(在队伍里不能跨区)或定价(同队免费代打),就是按一份可能过时的名单做决定。所以这两类判断只认本类:
// 名单由入口(SceneHandler::ProcessClientPlayerMessage)在调 handler 之前现读组队权威得到,只在这一次同步调用里有效。
// 入口没读、或者读不到权威时,这里什么都没有:查询一律答「不知道」/「不是队友」(fail-closed),不回退到缓存。
//
// 请求级数据,不进 registry(ecs-component-access-rules.md「哪些数据进入 registry」):名单不落在实体上,
// 也就没有哪份过时的名单能被后来的代码拿去用。
// 只看买家自己这一侧的名单就能判同队(名单是整支队伍),不要求对方在本节点:玩家分散在多个 scene 节点上结果不变。
//
// 线程:只在 scene loop 线程使用。作用域对象放在栈上,不可复制、不可移动,按嵌套顺序析构。

#include <algorithm>
#include <cstdint>
#include <optional>
#include <utility>
#include <vector>

#include "entt/src/entt/entity/entity.hpp"

class TeamRosterForRequest
{
public:
	// 一支队伍全部成员的玩家号,含本人;不在队伍里为空。
	using MemberIds = std::vector<uint64_t>;

	enum class Standing : uint8_t
	{
		kUnknown,	// 没有为这条请求读到权威:不得放行、不得免费
		kNotInTeam, // 权威说不在任何队伍里
		kInTeam,	// 权威说在一支队伍里
	};

	// 入口在调 handler 之前构造,handler 返回后析构;析构时恢复构造前的值(与 tracing::ScopedPlayerId 同一做法)。
	TeamRosterForRequest(entt::entity player, MemberIds memberIds)
		: previous(std::exchange(current, Current{player, std::move(memberIds)}))
	{
	}

	~TeamRosterForRequest() { current = std::move(previous); }

	TeamRosterForRequest(const TeamRosterForRequest &) = delete;
	TeamRosterForRequest &operator=(const TeamRosterForRequest &) = delete;
	TeamRosterForRequest(TeamRosterForRequest &&) = delete;
	TeamRosterForRequest &operator=(TeamRosterForRequest &&) = delete;

	// player 此刻在不在队伍里。
	static Standing StandingOf(entt::entity player)
	{
		if (!current || current->player != player)
		{
			return Standing::kUnknown;
		}
		return current->memberIds.empty() ? Standing::kNotInTeam : Standing::kInTeam;
	}

	// otherPlayerId 是不是 player 此刻的队友。没有为这条请求读到权威时答 false。
	static bool IsTeammate(entt::entity player, uint64_t otherPlayerId)
	{
		return current && current->player == player &&
			   std::find(current->memberIds.begin(), current->memberIds.end(), otherPlayerId) != current->memberIds.end();
	}

private:
	// 没有成员默认值:只由构造函数整份给出。
	struct Current
	{
		entt::entity player;
		MemberIds memberIds;
	};

	// 本线程正在派发的那条请求的名单;没有就是空。
	inline static thread_local std::optional<Current> current;
	std::optional<Current> previous;
};
