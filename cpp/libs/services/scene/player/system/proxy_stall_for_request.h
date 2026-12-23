#pragma once

// 为「正在派发的这一条客户端请求」现读到的摊位目录条目
// (docs/design/craft-proxy-offline-and-support-enhance.md §8「下单现读目录」)。
//
// 为什么下单不用本节点的目录缓存:缓存每 5 秒整表刷一次。宗师在别的节点改了手工费、关了「同队免费」、收了摊,
// 这 5 秒里本节点还按旧条款成交。下单是按条款收钱的决定,所以只认本类:入口(SceneHandler::ProcessClientPlayerMessage)
// 在调 handler 之前现读目录里这名宗师的条目,只在这一次同步调用里有效。缓存只用来出摊位列表。
// 入口没读、或者没读到结论(Redis 不通、超过期限)时,这里什么都没有:查询答「没读过」,调用方按摊位不可用处理
// (fail-closed),不回退到缓存。
// 宗师就在本节点时不用它:实体上的摊位比目录更准(PlayerCraftSystem::ResolveSharedProxyStall 先看实体)。
//
// 请求级数据,不进 registry,理由同 team_roster_for_request.h:条目不落在任何长寿的地方,
// 也就没有哪份过时的条目能被后来的代码拿去成交。
//
// 线程:只在 scene loop 线程使用。作用域对象放在栈上,不可复制、不可移动,按嵌套顺序析构。

#include <cstdint>
#include <optional>
#include <utility>

#include "proto/scene/player_skill.pb.h"

class ProxyStallForRequest
{
public:
	enum class Reading : uint8_t
	{
		kNotRead, // 没有为这条请求读到这名宗师的条目:不得成交
		kNoStall, // 目录说这名宗师没有摊位
		kStall,	  // 目录说他挂着这份摊位
	};

	// stall 为空 = 目录里没有这名宗师。入口在调 handler 之前构造,handler 返回后析构;
	// 析构时恢复构造前的值(与 TeamRosterForRequest 同一做法)。
	ProxyStallForRequest(uint64_t masterPlayerId, std::optional<CraftProxyStallInfo> stall)
		: previous(std::exchange(current, Current{masterPlayerId, std::move(stall)}))
	{
	}

	~ProxyStallForRequest() { current = std::move(previous); }

	ProxyStallForRequest(const ProxyStallForRequest &) = delete;
	ProxyStallForRequest &operator=(const ProxyStallForRequest &) = delete;
	ProxyStallForRequest(ProxyStallForRequest &&) = delete;
	ProxyStallForRequest &operator=(ProxyStallForRequest &&) = delete;

	// 为这条请求现读到的 masterPlayerId 的摊位。答 kStall 时写进 out,其余情况不动 out。
	static Reading Lookup(uint64_t masterPlayerId, CraftProxyStallInfo &out)
	{
		if (!current || current->masterPlayerId != masterPlayerId)
		{
			return Reading::kNotRead;
		}
		if (!current->stall)
		{
			return Reading::kNoStall;
		}
		out = *current->stall;
		return Reading::kStall;
	}

private:
	// 没有成员默认值:只由构造函数整份给出。
	struct Current
	{
		uint64_t masterPlayerId;
		std::optional<CraftProxyStallInfo> stall;
	};

	// 本线程正在派发的那条请求读到的条目;没有就是空。
	inline static thread_local std::optional<Current> current;
	std::optional<Current> previous;
};
