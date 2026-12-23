#pragma once

// 哪些客户端请求要先现读一次组队权威再派发(docs/design/team-system.md §F.2 末「按成员关系放行或定价:先读权威再派发」)。
//
// 这些请求的结果取决于「此刻谁和谁同队」:放行(在队伍里不能跨区),或者定价(同队免费代打)。实体上缓存的 TeamId
// 可能过时,所以入口(SceneHandler::ProcessClientPlayerMessage)先读权威、把名单装进 TeamRosterForRequest,再调 handler;
// handler 只认那份名单,读不到就不放行、不免费(services/scene/player/system/team_roster_for_request.h)。
//
// 往这里加方法之前先确认:它的 handler 确实用 TeamRosterForRequest 判;否则只是让玩家白等一次读。
// 反过来,handler 用了 TeamRosterForRequest 却没登记在这里,后果是 fail-closed(该放行的不放行、该免费的不免费),
// 不会按过时的名单放行。
//
// 找宗师代工的那三种请求另外还要现读目录里那名宗师的摊位(ProxyMasterNamedBy;
// docs/design/craft-proxy-offline-and-support-enhance.md §8「下单现读目录」):按条款收钱和按名单免费是同一个定价决定,
// 两样都得是派发前刚读到的。
//
// 与 player_handoff_gate.h 同一做法:单独成头文件、只读描述符与请求,cross_zone_test 直接测;
// 用生成的服务描述符与方法下标比较,不用名字字符串:服务或方法改名时这里编译不过,不会悄悄失效。
// 线程:只在 scene loop 线程调用。

#include <cstdint>

#include <google/protobuf/descriptor.h>
#include <google/protobuf/message.h>

#include "proto/scene/player_bag.pb.h"
#include "proto/scene/player_scene.pb.h"
#include "proto/scene/player_skill.pb.h"
#include "rpc/service_metadata/player_bag_service_metadata.h"
#include "rpc/service_metadata/player_scene_service_metadata.h"
#include "rpc/service_metadata/player_skill_service_metadata.h"

namespace scene_team_roster_gate
{
	// request 是不是 Request 类型。入口的请求对象是按 method 的请求原型建的,类型一定对得上;
	// 下面仍先问这里再转型:转错类型是未定义行为,对不上就按「不用读」处理。
	template <typename Request>
	bool IsRequestType(const google::protobuf::Message &request)
	{
		return request.GetDescriptor() == Request::descriptor();
	}

	// 这条客户端请求点名了哪位宗师代工;0 = 没有(不是代工请求,或者本人打造 / 亲自制书)。request 是已经解析好的内层请求。
	// 点名了宗师的请求,派发之前要现读目录里他的摊位,也要现读组队权威(同队免费)。
	inline uint64_t ProxyMasterNamedBy(const google::protobuf::MethodDescriptor &method, const google::protobuf::Message &request)
	{
		const google::protobuf::ServiceDescriptor *const service = method.service();
		const auto index = static_cast<uint32_t>(method.index());
		if (service == SceneSkillClientPlayer::descriptor())
		{
			// 找宗师代制(PlayerCraftSystem::CraftSkillBook)。
			if (index == SceneSkillClientPlayerCraftSkillBookIndex && IsRequestType<CraftSkillBookRequest>(request))
			{
				return static_cast<const CraftSkillBookRequest &>(request).proxy_master_player_id();
			}
			return 0;
		}
		if (service == SceneBagClientPlayer::descriptor())
		{
			// 找宗师代打:预览要报出此刻的价,提交要按它扣费(PlayerEquipmentV1System)。
			if (index == SceneBagClientPlayerPreviewEquipmentCraftIndex && IsRequestType<PreviewEquipmentCraftRequest>(request))
			{
				return static_cast<const PreviewEquipmentCraftRequest &>(request).choice().proxy_master_player_id();
			}
			if (index == SceneBagClientPlayerCommitEquipmentCraftIndex && IsRequestType<CommitEquipmentCraftRequest>(request))
			{
				return static_cast<const CommitEquipmentCraftRequest &>(request).choice().proxy_master_player_id();
			}
		}
		return 0;
	}

	// 这条客户端请求派发之前要不要先现读组队权威。request 是已经解析好的内层请求。
	inline bool NeedsTeamRoster(const google::protobuf::MethodDescriptor &method, const google::protobuf::Message &request)
	{
		const google::protobuf::ServiceDescriptor *const service = method.service();
		const auto index = static_cast<uint32_t>(method.index());
		// 在队伍里不能跨区(PlayerLifecycleSystem::RequestZoneTravel)。
		if (service == SceneSceneClientPlayer::descriptor() && index == SceneSceneClientPlayerTravelToZoneIndex)
		{
			return true;
		}
		// 摊位列表给每个摊位标「你可以免费」(PlayerCraftSystem::ListProxyStalls)。
		if (service == SceneSkillClientPlayer::descriptor() && index == SceneSkillClientPlayerListCraftProxyStallsIndex)
		{
			return true;
		}
		// 找宗师代工要按同队定价;本人打造、亲自制书不看队伍,不读。
		return ProxyMasterNamedBy(method, request) != 0;
	}
} // namespace scene_team_roster_gate
