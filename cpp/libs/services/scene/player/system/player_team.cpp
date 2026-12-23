#include "player_team.h"
#include "player_team_follow_scope.h"
#include "core/async/coroutine_callback.h"
#include "core/system/scene_task_scope.h"
#include "engine/core/type_define/player_guid_comp.h"

// 固定的 Cobalt 运行时已编入 third_party 静态库，由两套工程统一链接。
#define BOOST_COBALT_NO_LIB 1
#include <boost/cobalt/task.hpp>
#include <hiredis/hiredis.h>

#include <array>
#include <bit>
#include <cassert>
#include <cstdio>
#include <cmath>
#include <cstdlib>
#include <algorithm>
#include <limits>
#include <optional>
#include <string>
#include <string_view>
#include <unordered_set>
#include <utility>

#include "muduo/base/Logging.h"
#include "muduo/net/EventLoop.h"

#include "thread_context/ecs_context.h"
#include "thread_context/node_context_manager.h"
#include "infra/storage/redis_cluster/redis_cluster_client.h"

#include "network/network_utils.h"
#include "network/node_utils.h"
#include "type_alias/player_session_type_alias.h"

#include "hexagons_grid.h" // Hex:实体是否已被 AoiSystem::Update 放进格子

#include "battle/system/battle_lock_rules.h"
#include "battle/system/player_battle.h"
#include "core/security/service_call_auth.h"
#include "grpc_client/team/team_authority_grpc_client.h"
#include "player/system/role_admission_system.h"
#include "time/system/time.h"
#include "modules/scene/comp/scene_comp.h"
#include "player/comp/player_frozen_comp.h"
#include "player/comp/player_ownership_comp.h"
#include "player/system/afk_pass.h"            // AutoReturnCityOnTeamEnd:托管离队/解散自动回主城安全区偏好
#include "player/system/player_lifecycle.h"    // IsSceneChangeBusy / RequestSceneChange:普通 EnterScene 的发送侧闸与唯一发送入口
#include "player/system/team_follow_system.h"  // 同场景归队:声明了跟随的队员交给服务器驱动走位
#include "spatial/comp/scene_node_scene_comp.h" // AoiListComp:归队前判断队员与队长是否互相可见
#include "spatial/system/movement.h"            // TeleportWithinScene:归队瞬移
#include "table/code/world_table.h"             // 默认大世界主城配置号(与 Go scene_manager defaultWorldConfID 同源)
#include "time/comp/timer_task_comp.h"           // MembershipReadScheduleComp:组队读的重试与定期对账

#include "grpc_client/scene_manager/scene_manager_service_grpc_client.h"
#include "proto/common/component/actor_comp.pb.h" // Transform:归队时读队长位置
#include "proto/common/component/player_comp.pb.h"
#include "proto/common/component/player_network_comp.pb.h"
#include "proto/common/component/team_comp.pb.h"
#include "proto/scene/scene_info.pb.h"
#include "proto/scene_manager/scene_manager_service.pb.h"
#include "proto/scene_manager/storage.pb.h"

// PlayerTeamRefreshEvent:全局命名空间(team_event.proto 无 package),event_id=48,
// 由 scene_kafka_command_router.cpp 的 DispatchSceneKafkaCommand 白名单解包后直接调用 TeamEventHandler。
#include "proto/common/event/team_event.pb.h"

#include "player/system/team_follow_formation.h" // kTeamFollowSpacing / kTeamFollowMaxMembers:下面两条队形不变量
#include "spatial/constants/view.h"              // kMaxViewRadius

// 整列队形不靠显式关注就互相看得见(team-system.md V.7 第 5 条,2026-11-12 定案):
//   队尾离队长的路程 = 队员数 × 间距,不超过归队阈值,队形内的正常落后不触发旧客户端的瞬移归队;
//   归队阈值又小于视野半径,所以"不触发瞬移"的队员一定在队长的视野里。改间距、队伍人数或视野半径前先过这两条。
static_assert(static_cast<double>(kTeamFollowMaxMembers) * kTeamFollowSpacing <= kTeamRegroupDistance,
			  "the whole follow column must stay within the regroup distance");
static_assert(kTeamRegroupDistance < kMaxViewRadius,
			  "a member not regrouped must stay within the leader's view radius");

namespace
{
	namespace asio = boost::asio;
	namespace cobalt = boost::cobalt;
	using muduo::net::EventLoop;

	// 一次 GET 的自有结果。NIL、空串、ERROR、意外类型、空回复与未接纳各自分开;本地停止不在这里,由等待体交 nullopt。
	enum class GetStatus : uint8_t { kString, kNil, kError, kRejected, kNoReply, kUnexpectedReply };
	struct GetResult
	{
		GetStatus status;
		std::string bytes{};
	};

	// Redis 回复只借用到回调返回:在回调里转成自有结果,字符串按长度复制、保留内嵌零字节。
	GetResult ToGetResult(const redisReply* reply)
	{
		if (reply == nullptr) return {GetStatus::kNoReply};
		if (reply->type == REDIS_REPLY_NIL) return {GetStatus::kNil};
		if (reply->type == REDIS_REPLY_ERROR) return {GetStatus::kError};
		if (reply->type != REDIS_REPLY_STRING) return {GetStatus::kUnexpectedReply};
		if (reply->len == 0) return {GetStatus::kString};
		if (reply->str == nullptr) return {GetStatus::kError};
		return {GetStatus::kString, std::string(reply->str, reply->len)};
	}

	// 跟随的一次 GET 接到公共等待体:提交返回 REDIS_OK 才承诺回调,否则记 kRejected;提交栈里同步到达的回复
	// 走 Cobalt 的即时完成协议,提交返回之后才继续业务;正常回复在 Redis 回调栈上当场恢复,保留与其它 Redis 命令的先后。
	// 键只借用到提交返回(RedisGet 的约定),所以按值放进提交闭包。
	auto AwaitFollowGet(EventLoop& loop, const PlayerTeamFollowScope::RedisGet& get, std::string key)
	{
		return loop_async::AwaitCallback<GetResult>(loop,
			[&get, key = std::move(key)](auto done) {
				return get(key, [done](const redisReply* reply) { done(ToGetResult(reply)); }) == REDIS_OK;
			}, GetResult{GetStatus::kRejected});
	}

	// key 契约见 player_team.h 头注释;与 Go 侧 go/match/internal/team/keys.go 同一份口径。
	constexpr std::string_view kTeamReadMethod = "/teampb.TeamAuthority/ReadMembership";
	struct TeamSnapshotVersion { uint64_t epoch{0}, version{0}; bool isLeader{false}; };
	// 能发的 team 节点(SendableGrpcNodes:有 READY 只挑 READY,没有再挑 IDLE / CONNECTING)按 node_uuid 排序后按玩家取模。
	// 不只认 READY:match 进程换连接(MaxConnectionAge 约 15 分钟)后通道回 IDLE,只认 READY 时这一刻挑不到节点,这次组队读
	// 白白失败一次;IDLE / CONNECTING 上的调用排在通道上连上即发。真挑不到(全部 TRANSIENT_FAILURE、没有节点)时
	// RefreshMembership 按退避再读(MembershipReadScheduleComp)。
	entt::entity TeamAuthorityNode(uint64_t playerId)
	{
		auto& registry = tlsNodeContextManager.GetRegistry(common::base::TeamNodeService);
		auto sendable = SendableGrpcNodes(registry);
		std::sort(sendable.begin(), sendable.end(), [&registry](auto left, auto right) {
			return registry.get<NodeInfo>(left).node_uuid() < registry.get<NodeInfo>(right).node_uuid();
		});
		return sendable.empty() ? entt::null : sendable[playerId % sendable.size()];
	}

	// 组队读的发出序号,本线程单调递增(同 tlsEnterSceneCorrelationSeq 的用法)。一次读成功时,靠它判断这次读
	// 是不是在某次失败之后才发出的(SettleMembershipRead):只有更晚发出的读看到的权威才不会比失败那次该看到的旧。
	thread_local uint64_t tlsMembershipReadSeq = 0;

	// 有客户端请求在等的读没读成:告诉等的那一方。没人等时 done 为空。
	void ReportRosterNotRead(const PlayerTeamSystem::RosterReadDone& done)
	{
		if (done) done(std::nullopt);
	}

	// 连续第几次没读成起日志升到 WARN。到第 8 次已经过了约一分半(1+2+4+8+16+30+30 秒):换连接、match 滚动重启
	// 这类短暂故障早该恢复了,再没读成就得有人看。
	constexpr uint32_t kMembershipReadWarnFailures = 8;

	// 组队权威的回复自相矛盾时返回原因(英文,进日志),正常返回空串。自相矛盾的回复一个字段都不用,按没读成处理。
	std::string_view MembershipReplyDefect(const teampb::ReadTeamMembershipResponse& reply, uint64_t playerId)
	{
		const auto& record = reply.record();
		if (reply.team_id() == 0)
		{
			return record.team_id() == 0 ? std::string_view{} : "a team record is attached to a player without a team";
		}
		if (reply.membership_epoch() == 0 || reply.version() == 0 || record.team_id() != reply.team_id()
			|| record.leader_id() == 0 || record.members_size() < 1 || record.members_size() > 5)
		{
			return "the team record is incomplete";
		}
		bool hasPlayer = false;
		bool hasLeader = false;
		for (const auto& member : record.members())
		{
			hasPlayer = hasPlayer || member.player_id() == playerId;
			hasLeader = hasLeader || member.player_id() == record.leader_id();
		}
		return hasPlayer && hasLeader ? std::string_view{} : "the roster is missing the player or the leader";
	}

	// player:{id}:location 的键名与解析是共享的:player_ownership::LocationRedisKey /
	// player_ownership::ParsePlayerLocationElement(player_ownership_comp.h / player_lifecycle.h)。

	// 战斗锁与位置都是玩家域键,走 tlsPlayerRedis。这里为真只说明至少一个节点连着,具体 slot 可不可用要看 command() 的返回值。
	bool RedisReady()
	{
		return tlsPlayerRedis.connected();
	}

	uint64_t GuidOf(entt::entity player)
	{
		const auto* guid = tlsEcs.actorRegistry.try_get<PlayerGuidComp>(player);
		return guid != nullptr ? guid->value : 0;
	}

	// 多跳回调的统一核对:实体仍存在且仍是发命令时的那个玩家(槽位复用后 Guid 会不同)。
	bool IsSamePlayer(entt::entity player, uint64_t playerId)
	{
		return playerId != 0 && tlsEcs.actorRegistry.valid(player) && GuidOf(player) == playerId;
	}

	// 归属正在交接中的实体不得跟随(cross-zone-scene-travel.md CZ-4/CZ-5、player_ownership_comp.h)。
	// 交接在途时实体与 gate 会话都还在,所以 HasLiveSession 看不出来。两个组件由
	// PlayerLifecycleSystem::StartTravelHandoff 成对挂上(跨 zone 传送 / 同 zone 跨节点换图),查两个是防御:
	//   PlayerFrozenComp        —— 输入已冻结,盘上那份才是要交给目标节点的真值;
	//   PlayerTravelHandoffComp —— 交接意图(存盘在途,或 handoff 标记已写、EnterScene 已发)。
	// 此刻本节点手里的状态已落盘且不得再写,再替他发一次 EnterScene 会把刚交接出去的玩家按
	// "同节点换图"重新落回本节点(scene_manager 对同物理节点的落点不过换手门、不铸 epoch,
	// 见 enterscenelogic.go samePhysicalNode 分支),与在途的交接互相覆盖。应答虽已按 correlation_id
	// 对号、不会再被当成传送应答,这道闸仍然必需:要挡住的是这次同节点重落本身把交接覆盖掉。
	// 与仓库里其它业务系统按 PlayerFrozenComp 拦写(buff / skill / afk / 属性同步)同一道闸。
	bool IsOwnershipInFlight(entt::entity player)
	{
		return tlsEcs.actorRegistry.any_of<PlayerFrozenComp>(player) ||
			   tlsEcs.actorRegistry.any_of<PlayerTravelHandoffComp>(player);
	}

	// 该玩家已有一条普通 EnterScene 在途(客户端换图 / 镜像自动进场 / 上一次跟随),应答还没回来。
	// 在途记录(PlayerSceneChangeInFlightComp)只有一个槽,应答按 correlation_id 对号:跟随若此时再登记,
	// 会覆盖客户端那条的目标与号,客户端那条随后到达的 18 对不上号而被丢弃、同 zone 交接不发起,
	// 玩家既没换成图也收不到任何提示。与 EnterSceneC2S / 镜像自动进场共用同一道发送侧闸,
	// 玩家主动换图优先:跟随让路,下一次刷新信号(队长再换图 / 自己进场)会再查一遍。
	bool IsSceneChangeInFlight(entt::entity player)
	{
		return PlayerLifecycleSystem::IsSceneChangeBusy(player);
	}

	// 会话仍然活着才允许带 gate 请求 SceneManager(照 player_lifecycle.cpp HandlePlayerAsyncSaved 的判法):
	// 断线宽限期内仍绑在旧 session 上的实体,拿旧 gate_session_id 去切场景会改写离线玩家的
	// location,还会产生一次无效的 gate 路由。
	// 只管两件要客户端在场的事:带 gate 的跨场景跟随、旧客户端的归队瞬移。同场景里由服务器驱动的跟随
	// 不看它 —— 离线队员也照样被带着走(team-follow-server-trail.md §3.6);离线托管中的队员跨场景改发托管落点
	// (PlayerLifecycleSystem::OfflineHostedIdentity,§3.7),同样不看它。
	bool HasLiveSession(entt::entity player, uint64_t playerId)
	{
		if (tlsEcs.actorRegistry.any_of<UnregisterPlayer>(player))
		{
			return false;
		}
		const auto* snapshot = tlsEcs.actorRegistry.try_get<PlayerSessionSnapshotComp>(player);
		if (snapshot == nullptr || snapshot->gate_session_id() == 0 ||
			snapshot->gate_session_id() == kInvalidSessionId)
		{
			return false;
		}
		const auto& sessions = SessionMap();
		const auto it = sessions.find(snapshot->gate_session_id());
		return it != sessions.end() && it->second == playerId;
	}

	// 跳过计数(team_follow_stats)与下面每行日志一一对应;日志里的 reason= 字面量就是指标的 reason 标签取值。
	using team_follow_stats::SkipReason;

	bool CanFollow(entt::entity player, uint64_t playerId)
	{
		if (PlayerBattleSystem::IsInBattle(player))
		{
			team_follow_stats::CountSkipped(SkipReason::kInBattle);
			LOG_INFO << "[PlayerTeam] metric=team_follow_skipped reason=in_battle player_id=" << playerId;
			return false;
		}
		if (IsOwnershipInFlight(player))
		{
			team_follow_stats::CountSkipped(SkipReason::kOwnershipInFlight);
			LOG_INFO << "[PlayerTeam] metric=team_follow_skipped reason=ownership_in_flight player_id=" << playerId;
			return false;
		}
		if (IsSceneChangeInFlight(player))
		{
			team_follow_stats::CountSkipped(SkipReason::kSceneChangeInFlight);
			LOG_INFO << "[PlayerTeam] metric=team_follow_skipped reason=scene_change_in_flight player_id=" << playerId;
			return false;
		}
		// 不看会话:离线队员(断线保留、离线托管)在同一场景里照样接到队长身后、被服务器驱动。
		// 跨场景的 EnterScene 在线的带 gate、离线托管的发托管落点、其余离线的不发;旧客户端的归队瞬移只对在线的人。
		return true;
	}

	std::string BattleLockKey(uint64_t playerId)
	{
		std::array<char, sizeof(battle_lock::kBattleLockKeyFmt) + std::numeric_limits<uint64_t>::digits10 + 1> key{};
		std::snprintf(key.data(), key.size(), battle_lock::kBattleLockKeyFmt, static_cast<unsigned long long>(playerId));
		return key.data();
	}

	uint64_t CurrentSceneId(entt::entity player)
	{
		const auto* sceneEntity = tlsEcs.actorRegistry.try_get<SceneEntityComp>(player);
		if (sceneEntity == nullptr)
		{
			return 0;
		}
		const auto* sceneInfo = tlsEcs.sceneRegistry.try_get<SceneInfoComp>(sceneEntity->sceneEntity);
		return sceneInfo != nullptr ? sceneInfo->scene_id() : 0;
	}

	uint32_t CurrentSceneConfigId(entt::entity player)
	{
		const auto* sceneEntity = tlsEcs.actorRegistry.try_get<SceneEntityComp>(player);
		if (sceneEntity == nullptr)
		{
			return 0;
		}
		const auto* sceneInfo = tlsEcs.sceneRegistry.try_get<SceneInfoComp>(sceneEntity->sceneEntity);
		return sceneInfo != nullptr ? sceneInfo->scene_config_id() : 0;
	}

	// 托管角色在战斗中离队 / 解散时延后到战后解冻立即自动回默认主城安全区。
	struct AfkReturnCityPendingComp {};
	thread_local uint32_t tlsDefaultMainCityOverrideForTest = 0;

	uint32_t DefaultMainCityConfigId()
	{
		if (tlsDefaultMainCityOverrideForTest != 0)
		{
			return tlsDefaultMainCityOverrideForTest;
		}
		const auto& rows = WorldTableManager::Instance().GetSnapshot().data.data();
		return rows.empty() ? 0 : rows.Get(0).scene_id();
	}

	TeamFollowStyle ToFollowStyle(teampb::TeamFollowFormationStyle style)
	{
		switch (style)
		{
		case teampb::TEAM_FOLLOW_FORMATION_ECHELON:
			return TeamFollowStyle::kEchelon;
		case teampb::TEAM_FOLLOW_FORMATION_WUXING:
			return TeamFollowStyle::kWuxing;
		case teampb::TEAM_FOLLOW_FORMATION_COLUMN:
		default:
			return TeamFollowStyle::kColumn;
		}
	}

	// 离线托管角色离队 / 被踢 / 解散时按偏好自动回到默认主城安全区(与跨节点托管跟随共用 hosted_placement 链)。
	void TryReturnHostedPlayerToMainCity(entt::entity player)
	{
		auto& registry = tlsEcs.actorRegistry;
		if (!registry.valid(player))
		{
			return;
		}
		const uint64_t playerId = GuidOf(player);
		if (playerId == 0 || !AfkPassSystem::AutoReturnCityOnTeamEnd(player))
		{
			registry.remove<AfkReturnCityPendingComp>(player);
			return;
		}
		if (HasLiveSession(player, playerId))
		{
			registry.remove<AfkReturnCityPendingComp>(player);
			return; // 玩家已重连在线:绝不打断在线玩家自己决定去向
		}
		const auto hostedIdentity = PlayerLifecycleSystem::OfflineHostedIdentity(player);
		if (!hostedIdentity)
		{
			registry.remove<AfkReturnCityPendingComp>(player);
			return;
		}
		if (PlayerBattleSystem::IsInBattle(player))
		{
			registry.emplace_or_replace<AfkReturnCityPendingComp>(player);
			LOG_INFO << "[PlayerTeam] metric=hosted_auto_return_city_deferred reason=in_battle player_id=" << playerId;
			return;
		}
		if (!CanFollow(player, playerId))
		{
			return;
		}
		const uint32_t defaultCityConfId = DefaultMainCityConfigId();
		if (defaultCityConfId == 0 || CurrentSceneConfigId(player) == defaultCityConfId)
		{
			registry.remove<AfkReturnCityPendingComp>(player);
			return; // 已经在默认主城安全区或未配置大世界表
		}
		const auto smEntity = SelectSceneManagerEntity(playerId);
		if (smEntity == entt::null)
		{
			LOG_WARN << "[PlayerTeam] No available SceneManager node; hosted auto-return-city abandoned, player_id="
					 << playerId;
			return;
		}
		registry.remove<AfkReturnCityPendingComp>(player);

		::scene_manager::EnterSceneRequest request;
		request.set_player_id(playerId);
		request.set_scene_id(0);
		request.set_scene_conf_id(defaultCityConfId);
		request.set_gate_zone_id(GetZoneId());
		request.set_zone_id(GetZoneId());
		request.set_session_id(hostedIdentity->sessionId);
		request.set_login_generation(hostedIdentity->loginGeneration);
		request.set_hosted_placement(true);

		const uint64_t correlationId = PlayerLifecycleSystem::RequestSceneChange(player, smEntity, request,
																				 /*playerRequested=*/false);
		LOG_INFO << "[PlayerTeam] metric=hosted_auto_return_city player_id=" << playerId
				 << " target_scene_conf_id=" << defaultCityConfId << " corr=" << correlationId;
	}
} // namespace

struct PlayerTeamFollowScope::State
{
	EventLoop& loop;
	std::function<bool()> redisReady;
	RedisGet get;

	State(EventLoop& loop, std::function<bool()> ready, RedisGet submit)
		: loop(loop), redisReady(std::move(ready)), get(std::move(submit)) {}

	bool CheckRedis(uint64_t playerId, uint64_t leaderId) const
	{
		if (redisReady()) return true;
		LOG_WARN << "[PlayerTeam] Leader location read skipped(Redis disconnected), player_id=" << playerId << " leader_id=" << leaderId;
		return false;
	}

	static cobalt::task<void> FollowLeaderAsync(std::shared_ptr<State> state, entt::entity player, uint64_t playerId, uint64_t leaderId);
};

thread_local std::weak_ptr<PlayerTeamFollowScope::State> PlayerTeamFollowScope::current;

PlayerTeamFollowScope::PlayerTeamFollowScope(EventLoop& loop)
	: PlayerTeamFollowScope(loop, &RedisReady, [](std::string_view key, RedisReplyHandler reply) {
		return tlsPlayerRedis.command([reply = std::move(reply)](hiredis::Hiredis*, redisReply* value) { reply(value); },
			"GET %b", key.data(), key.size());
	}) {}

PlayerTeamFollowScope::PlayerTeamFollowScope(EventLoop& loop, std::function<bool()> redisReady, RedisGet get)
	: state(std::make_shared<State>(loop, std::move(redisReady), std::move(get)))
{
	loop.assertInLoopThread();
	assert(current.expired());
	current = state;
}

PlayerTeamFollowScope::~PlayerTeamFollowScope()
{
	state->loop.assertInLoopThread();
	current.reset();
}

void PlayerTeamFollowScope::Start(entt::entity player, uint64_t playerId, uint64_t leaderId)
{
	const auto state = current.lock();
	if (!state) return;
	state->loop.assertInLoopThread();
	(void)SceneTaskScope::TryStart(State::FollowLeaderAsync(state, player, playerId, leaderId), "[PlayerTeam] Follow");
}

void PlayerTeamSystem::OnEnteredScene(entt::entity player)
{
	// 入场通知已经发出,客户端把跟随状态清成了"没被驱动":仍接在队长身后的先补推一次,不等下面的组队读。
	TeamFollowSystem::ResendStateAfterEntry(player);
	RefreshMembership(player, FollowMode::kFollowLeaderAndFanout);
}

void PlayerTeamSystem::OnRefreshEvent(const PlayerTeamRefreshEvent& event)
{
	const uint64_t playerId = event.player_id();
	const auto player = tlsEcs.GetPlayer(playerId);
	if (player == entt::null || !tlsEcs.actorRegistry.valid(player))
	{
		// 玩家不在本节点(已下线 / 已被改派):下次进场会自己拉取,丢弃信号即可
		LOG_DEBUG << "[PlayerTeam] Refresh signal discarded: player is not on this node, player_id=" << playerId;
		return;
	}
	// 入队即跟随(J-12 修订):信号只发给 TeamId 变了的人,被移出者刷新后 TeamId 为 0、
	// 建队者是队长,两者都不会走到跟随;真正被带走的只有新加入的队员。不扇出。
	RefreshMembership(player, FollowMode::kFollowLeader);
}

void PlayerTeamSystem::OnBattleFreezeCleared(entt::entity player)
{
	if (tlsEcs.actorRegistry.valid(player) && tlsEcs.actorRegistry.any_of<AfkReturnCityPendingComp>(player))
	{
		TryReturnHostedPlayerToMainCity(player);
	}
	RefreshAndFollow(player);
}

void PlayerTeamSystem::OnClientFollowRequest(entt::entity player, bool follow)
{
	if (!tlsEcs.actorRegistry.valid(player))
	{
		return;
	}
	team_follow_stats::CountIntentChange(follow ? team_follow_stats::IntentChange::kClientFollow
												: team_follow_stats::IntentChange::kClientLeave);
	LOG_INFO << "[PlayerTeam] metric=team_follow_intent follow=" << follow << " player_id=" << GuidOf(player);
	TeamFollowSystem::SetFollowIntent(player, follow);
	if (!follow)
	{
		return;
	}
	// 声明跟随之后照常走一遍刷新与跟随检查(读组队权威、战斗锁与队长位置):队长在本节点别的场景就换过去,
	// 同一场景就由 RegroupToLeader 交给 TeamFollowSystem 接到队长身后。不另开捷径,守卫只有这一套。
	RefreshAndFollow(player);
}

void PlayerTeamSystem::ReadRosterForRequest(entt::entity player, RosterReadDone done)
{
	RefreshMembership(player, FollowMode::kRefreshOnly, std::move(done));
}

void PlayerTeamSystem::OnOfflineHostingStarted(entt::entity player)
{
	auto& registry = tlsEcs.actorRegistry;
	if (!registry.valid(player))
	{
		return;
	}
	const auto* team = registry.try_get<TeamId>(player);
	if (team != nullptr && team->team_id() == 0)
	{
		return; // 已确认不在队伍里(墓碑 team_id=0):没有可跟的人,也不为他发一次读
	}
	// 两种情形都要先挂上跟随意图:
	//   1. team == nullptr:跨节点托管落点刚建出实体,EnterScene 里的 ReadMembership 还没回包,
	//      先挂意图才能在回包到达时立即接到队长身后(否则 Probe 先于 ReadMembership 完成会永久丢意图);
	//   2. team->team_id() != 0:已在队里(含当前是队长 —— 若托管期间队长被惰性转让,刷新到达后立即跟上新队长)。
	team_follow_stats::CountIntentChange(team_follow_stats::IntentChange::kOfflineHosting);
	LOG_INFO << "[PlayerTeam] metric=team_follow_intent follow=1 source=offline_hosting player_id=" << GuidOf(player);
	TeamFollowSystem::SetFollowIntent(player, true);
	if (TeamFollowSystem::IsDriven(player))
	{
		return; // 已经接在队长身后:托管期间照常被带着走
	}
	if (const auto* snapshot = registry.try_get<TeamSnapshotVersion>(player); snapshot != nullptr && snapshot->isLeader)
	{
		return; // 已确认自己是队长:无需发冗余读
	}
	// 与客户端声明跟随同一条检查链;同场景接上不看会话,离线的人也能接上(§3.6)。
	RefreshAndFollow(player);
}

bool PlayerTeamSystem::NeedsFollowRecheck(entt::entity player)
{
	auto& registry = tlsEcs.actorRegistry;
	if (!registry.valid(player))
	{
		return false;
	}
	const auto* team = registry.try_get<TeamId>(player);
	if (team != nullptr && team->team_id() == 0)
	{
		return false; // 已确认不在队伍里:没有可跟的人(team == nullptr 表示尚未同步到组队权威,仍需补查)
	}
	if (const auto* snapshot = registry.try_get<TeamSnapshotVersion>(player); snapshot != nullptr && snapshot->isLeader)
	{
		return false; // 已确认自己是队长:不为队长周期发跟随读
	}
	// 已接在队长身后:照常被带着走,不必再读;没有跟随意图(托管开始时会挂上,缺了就是还没开始)也不读。
	return TeamFollowSystem::WantsFollow(player) && !TeamFollowSystem::IsDriven(player);
}

void PlayerTeamSystem::OnOfflineHostingHeartbeat(entt::entity player)
{
	if (!NeedsFollowRecheck(player))
	{
		return;
	}
	// 战斗、交接、换图在途由跟随链自己的守卫挡(CanFollow),这里不重复判。只记 DEBUG:没接上的托管队员每个周期都会走到这里。
	// 计数不受日志级别影响:一直没接上的托管队员在指标里看得见。
	team_follow_stats::CountRecheck(team_follow_stats::RecheckReason::kHostingHeartbeat);
	LOG_DEBUG << "[PlayerTeam] metric=team_follow_recheck reason=hosting_heartbeat player_id=" << GuidOf(player);
	RefreshAndFollow(player);
}

void PlayerTeamSystem::RefreshAndFollow(entt::entity player)
{
	RefreshMembership(player, FollowMode::kFollowLeader);
}

void PlayerTeamSystem::FollowAfterLeaderSettled()
{
	// 取走的是一份复用缓冲的引用;RefreshAndFollow 只发异步读,不会在本循环里回到 TakeFollowersWithSettledLeader。
	for (const auto follower : TeamFollowSystem::TakeFollowersWithSettledLeader())
	{
		team_follow_stats::CountRecheck(team_follow_stats::RecheckReason::kLeaderSettled);
		LOG_INFO << "[PlayerTeam] metric=team_follow_recheck reason=leader_settled player_id=" << GuidOf(follower);
		RefreshAndFollow(follower);
	}
}

// 组队读的排程(docs/design/team-system.md §F.2 末「组队读什么时候再读」)。组队事件只是提示、只发一次,会丢;
// 本节点的 TeamId 靠这里收敛到组队权威:没读成按退避再读、不放弃,读成了隔几分钟再对一次账。
// 一次读完成时要么结清(排下一次对账)、要么排重试,没有第三种;所以玩家在本节点、入场资格没换期间,总有一次读排着或在途。
// 纯运行时组件,不存盘,随实体销毁、定时器一并取消。
struct PlayerTeamSystem::MembershipReadScheduleComp
{
	TimerTaskComp nextRead;          // 没读成之后的重试,或者读成之后的下一次对账
	uint32_t consecutiveFailures{0}; // 连续没读成的次数,读成一次归零。非零时排着的一定是重试
	uint64_t lastFailedReadSeq{0};   // 没读成的读里最晚发出的那次;比它晚发出的读成了才算结清
	FollowMode unfinishedMode{FollowMode::kRefreshOnly}; // 没读成的读本来要做到哪一步,取最强的一种;由结清它们的那次补做
};

void PlayerTeamSystem::RefreshMembership(entt::entity player, FollowMode mode, RosterReadDone done)
{
    if (!tlsEcs.actorRegistry.valid(player)) {
        ReportRosterNotRead(done);
        return;
    }
    const uint64_t playerId = GuidOf(player);
    const auto admission = RoleAdmissionSystem::ConfirmedIdentity(playerId);
    const char* secret = std::getenv("MMORPG_ACCOUNT_DIRECTORY_SECRET_SCENE");
    // 没有已确认的入场资格就不读、也不排重试:玩家正在离开,或者新一代资格还没激活 —— 激活后进场会重新读(OnEnteredScene)。
    if (!admission || secret == nullptr) {
        ReportRosterNotRead(done);
        return;
    }
    const MembershipRead read{player, playerId, mode, ++tlsMembershipReadSeq};
    const auto node = TeamAuthorityNode(playerId);
    if (node == entt::null) {
        RetryMembershipReadLater(read, "no sendable team node");
        ReportRosterNotRead(done);
        return;
    }
    teampb::ReadTeamMembershipRequest request;
    *request.mutable_admission() = *admission;
    if (!service_call_auth::Sign(kTeamReadMethod, request, *request.mutable_auth(), "scene", secret,
                                TimeSystem::NowMillisecondsUTC())) {
        RetryMembershipReadLater(read, "the request could not be signed");
        ReportRosterNotRead(done);
        return;
    }
    // 有客户端请求在等的读用短时限,到时按没读成答复;后台的读不设(deadline 为 0 = 用这类节点的默认时限)。
    GrpcCallOptions options;
    if (done) options.deadline = kRosterReadForRequestDeadline;
    auto& registry = tlsNodeContextManager.GetRegistry(common::base::TeamNodeService);
    teampb::SendTeamAuthorityReadMembership(registry, node, request,
        [read, originalAdmission = admission->SerializeAsString(), requestDigest = service_call_auth::Digest(request),
         done = std::move(done)](const GrpcCallOutcome& outcome, const teampb::ReadTeamMembershipResponse* reply) {
            const bool applied = ApplyMembershipReply(read, originalAdmission, requestDigest, outcome, reply);
            if (!done) return;
            if (!applied) {
                done(std::nullopt);
                return;
            }
            // 名单取自刚核对并应用过的这份回复。在不在队伍里只看 team_id,和写进 TeamId 的是同一个字段:
            // 不在队伍里名单一定为空,哪怕回复里夹带了成员(核对只保证这时记录不带队伍号)。
            TeamRosterForRequest::MemberIds memberIds;
            if (reply->team_id() != 0) {
                for (const auto& member : reply->record().members()) memberIds.push_back(member.player_id());
            }
            done(std::move(memberIds));
        }, options);
}

bool PlayerTeamSystem::ApplyMembershipReply(const MembershipRead& read, const std::string& originalAdmission,
                                            const std::string& requestDigest, const GrpcCallOutcome& outcome,
                                            const teampb::ReadTeamMembershipResponse* reply)
{
    const auto player = read.player;
    const uint64_t playerId = read.playerId;
    if (!IsSamePlayer(player, playerId)) return false;
    if (!outcome.ok() || reply == nullptr) {
        RetryMembershipReadLater(read,
            "ReadMembership failed: code=" + std::to_string(outcome.code) + " msg=" + outcome.message);
        return false;
    }
    const auto current = RoleAdmissionSystem::ConfirmedIdentity(playerId);
    const char* responseSecret = std::getenv("MMORPG_ACCOUNT_DIRECTORY_SECRET_SCENE");
    // 这次读用的入场资格已经换代或撤掉:回复作废,也不排重试,理由同发出时。
    if (!current || current->SerializeAsString() != originalAdmission || responseSecret == nullptr) return false;
    if (reply->request_digest() != requestDigest
        || !service_call_auth::Verify(std::string(kTeamReadMethod) + "/reply", *reply, reply->auth(),
                                      "team", responseSecret, TimeSystem::NowMillisecondsUTC())) {
        RetryMembershipReadLater(read, "the reply proof is invalid");
        return false;
    }
    // 这一次没读成,队伍字段都是空的,不能当成没有队伍。和调用失败一样,这一轮不更新,按退避再读。
    if (reply->retry()) {
        RetryMembershipReadLater(read, "team authority could not read the membership");
        return false;
    }
    if (const auto defect = MembershipReplyDefect(*reply, playerId); !defect.empty()) {
        RetryMembershipReadLater(read, defect);
        return false;
    }
    // 比已经应用的还旧:多半是别的读先带回了更新的快照。这份不用,但这次读本来要做的跟随 / 扇出还没做,所以也再读一次;
    // 权威自己退回旧值时,重试不停、日志升 WARN,不会悄悄停在这里。
    const auto* applied = tlsEcs.actorRegistry.try_get<TeamSnapshotVersion>(player);
    if (applied != nullptr && (reply->membership_epoch() < applied->epoch
        || (reply->membership_epoch() == applied->epoch && reply->version() < applied->version))) {
        RetryMembershipReadLater(read, "the reply is older than the applied snapshot");
        return false;
    }
    // 每次成员关系变化都会换 epoch;同一个 epoch 给出两支队伍是权威自相矛盾。
    const auto* previous = tlsEcs.actorRegistry.try_get<TeamId>(player);
    if (previous != nullptr && previous->membership_epoch() == reply->membership_epoch()
        && previous->team_id() != reply->team_id()) {
        RetryMembershipReadLater(read, "one membership epoch names two different teams");
        return false;
    }
    const FollowMode mode = SettleMembershipRead(read);
    // 对账才发现换了队伍:通知这次变化的组队事件丢了,或者还在路上。记一行,事件丢得多不多看它。
    if (read.mode == FollowMode::kRefreshOnly && previous != nullptr && previous->team_id() != reply->team_id()) {
        LOG_INFO << "[PlayerTeam] metric=team_membership_corrected_by_reconcile player_id=" << playerId
                 << " old_team_id=" << previous->team_id() << " new_team_id=" << reply->team_id();
    }
    const auto& record = reply->record();
    ApplyMembership(player, reply->team_id(), reply->membership_epoch());
    const bool isLeader = reply->team_id() != 0 && record.leader_id() == playerId;
    tlsEcs.actorRegistry.emplace_or_replace<TeamSnapshotVersion>(
        player, TeamSnapshotVersion{reply->membership_epoch(), reply->version(), isLeader});
    // 服务器驱动跟随(TeamFollowSystem)要的两件事,与 mode 无关:名次(入队序号)、自己是不是队长。
    // 队长换人时组队服务给全员发刷新信号,新队长在这里停止被驱动,旧队长在这里解散队形。
    if (reply->team_id() != 0) {
        for (const auto& item : record.members()) {
            if (item.player_id() == playerId) TeamFollowSystem::RememberJoinSeq(player, item.join_seq());
        }
        if (record.leader_id() == playerId) {
            TeamFollowSystem::RememberFormationStyle(player, ToFollowStyle(record.follow_formation()));
            TeamFollowSystem::OnBecameLeader(player);
        } else {
            TeamFollowSystem::OnNotLeader(player);
        }
    }
    if (mode == FollowMode::kRefreshOnly || reply->team_id() == 0) return true;
    if (record.leader_id() != playerId) {
        CheckFollowLeader(player, record.leader_id());
        return true;
    }
    if (mode != FollowMode::kFollowLeaderAndFanout) return true;
    for (const auto& item : record.members()) {
        if (item.player_id() == playerId) continue;
        const auto member = tlsEcs.GetPlayer(item.player_id());
        if (member != entt::null && tlsEcs.actorRegistry.valid(member)) RefreshAndFollow(member);
    }
    return true;
}

void PlayerTeamSystem::RetryMembershipReadLater(const MembershipRead& read, std::string_view reason)
{
	auto& schedule = tlsEcs.actorRegistry.get_or_emplace<MembershipReadScheduleComp>(read.player);
	schedule.lastFailedReadSeq = std::max(schedule.lastFailedReadSeq, read.seq);
	schedule.unfinishedMode = std::max(schedule.unfinishedMode, read.mode);
	if (schedule.consecutiveFailures != 0 && schedule.nextRead.IsActive())
	{
		return; // 已排着一次重试:到点读到的就是那时的权威
	}
	++schedule.consecutiveFailures;
	const uint32_t delaySeconds = MembershipRetryDelaySeconds(schedule.consecutiveFailures);
	// 只在第 1、2、4、8……次没读成时记一行:组队服务长时间不可用时,每名玩家的日志条数只按对数涨。
	if (std::has_single_bit(schedule.consecutiveFailures))
	{
		const std::string message = "[PlayerTeam] team membership read not completed (" + std::string(reason)
			+ "): consecutive_failures=" + std::to_string(schedule.consecutiveFailures) + " next_read_in_seconds="
			+ std::to_string(delaySeconds) + " player_id=" + std::to_string(read.playerId);
		if (schedule.consecutiveFailures >= kMembershipReadWarnFailures)
		{
			LOG_WARN << message;
		}
		else
		{
			LOG_INFO << message;
		}
	}
	ScheduleMembershipRead(read.player, read.playerId, delaySeconds);
}

PlayerTeamSystem::FollowMode PlayerTeamSystem::SettleMembershipRead(const MembershipRead& read)
{
	auto& schedule = tlsEcs.actorRegistry.get_or_emplace<MembershipReadScheduleComp>(read.player);
	if (read.seq <= schedule.lastFailedReadSeq)
	{
		return read.mode; // 比最晚那次没读成的发得还早:它看到的权威可能更旧,已经排着的那次照排
	}
	const FollowMode mode = std::max(read.mode, schedule.unfinishedMode);
	if (schedule.consecutiveFailures >= kMembershipReadWarnFailures)
	{
		LOG_INFO << "[PlayerTeam] team membership read recovered: consecutive_failures=" << schedule.consecutiveFailures
				 << " player_id=" << read.playerId;
	}
	schedule.consecutiveFailures = 0;
	schedule.unfinishedMode = FollowMode::kRefreshOnly;
	ScheduleMembershipRead(read.player, read.playerId, MembershipReconcileDelaySeconds(read.playerId));
	return mode;
}

void PlayerTeamSystem::ScheduleMembershipRead(entt::entity player, uint64_t playerId, uint32_t delaySeconds)
{
	// 按值捕获实体句柄与玩家号(AGENTS §11.7);到点先核对仍是同一名玩家。
	tlsEcs.actorRegistry.get_or_emplace<MembershipReadScheduleComp>(player).nextRead.RunAfter(delaySeconds, [player, playerId] {
		if (!IsSamePlayer(player, playerId))
		{
			return;
		}
		const auto* schedule = tlsEcs.actorRegistry.try_get<MembershipReadScheduleComp>(player);
		RefreshMembership(player, schedule != nullptr ? schedule->unfinishedMode : FollowMode::kRefreshOnly);
	});
}

uint32_t PlayerTeamSystem::MembershipReadFailuresForTest(entt::entity player)
{
	const auto* schedule = tlsEcs.actorRegistry.try_get<MembershipReadScheduleComp>(player);
	return schedule != nullptr ? schedule->consecutiveFailures : 0;
}

bool PlayerTeamSystem::HasScheduledMembershipReadForTest(entt::entity player)
{
	const auto* schedule = tlsEcs.actorRegistry.try_get<MembershipReadScheduleComp>(player);
	return schedule != nullptr && schedule->nextRead.IsActive();
}

void PlayerTeamSystem::ApplyMembership(entt::entity player, uint64_t teamId, uint64_t epoch)
{
	const auto* current = tlsEcs.actorRegistry.try_get<TeamId>(player);
	const bool hasComponent = current != nullptr;
	const uint64_t currentEpoch = hasComponent ? current->membership_epoch() : 0;
	if (!ShouldApplyMembership(currentEpoch, hasComponent, epoch))
	{
		return;
	}

	// 先抄旧值:emplace_or_replace / remove 之后 current 指针失效
	const uint64_t oldTeamId = hasComponent ? current->team_id() : 0;

	// 无队也保留epoch墓碑，离队回包之后到达的旧入队回复不能复活成员关系。
	{
		auto& component = tlsEcs.actorRegistry.emplace_or_replace<TeamId>(player);
		component.set_team_id(teamId);
		component.set_membership_epoch(epoch);
	}

	if (oldTeamId != teamId)
	{
		LOG_INFO << "[PlayerTeam] TeamId changed: player_id=" << GuidOf(player) << " old_team_id=" << oldTeamId
				 << " new_team_id=" << teamId << " epoch=" << epoch;
		RefreshTeammateAoi(player);
		// 离队 / 被踢 / 解散 / 换队:作为队员停止被驱动,作为队长解散队形。
		TeamFollowSystem::OnTeamChanged(player);
		if (teamId != 0)
		{
			tlsEcs.actorRegistry.remove<AfkReturnCityPendingComp>(player);
		}
		else if (oldTeamId != 0)
		{
			TryReturnHostedPlayerToMainCity(player);
		}
	}
}

void PlayerTeamSystem::CheckFollowLeader(entt::entity player, uint64_t leaderId)
{
	PlayerTeamFollowScope::Start(player, GuidOf(player), leaderId);
}

cobalt::task<void> PlayerTeamFollowScope::State::FollowLeaderAsync(std::shared_ptr<State> state,
	entt::entity player, uint64_t playerId, uint64_t leaderId)
{
	auto& loop = state->loop;
	loop.assertInLoopThread();
	if (!IsSamePlayer(player, playerId) || !CanFollow(player, playerId) || !state->CheckRedis(playerId, leaderId))
	{
		co_return;
	}

	// 本人战斗锁与队长位置属于不同玩家 slot，顺序读取。登录时 InBattleComp 仍可能在异步重建。
	const auto lock = co_await AwaitFollowGet(loop, state->get, BattleLockKey(playerId));
	loop.assertInLoopThread();
	// nullopt 是本地停止;拿到结果之后也可能被同步代码重入停止,下一次等待前先查取消状态。
	if (!lock || (co_await cobalt::this_coro::cancelled) != asio::cancellation_type::none || !IsSamePlayer(player, playerId))
	{
		co_return;
	}
	if (lock->status == GetStatus::kError || lock->status == GetStatus::kRejected || lock->status == GetStatus::kNoReply)
	{
		team_follow_stats::CountSkipped(SkipReason::kRedisError);
		LOG_WARN << "[PlayerTeam] metric=team_follow_skipped reason=redis_error player_id=" << playerId;
		co_return;
	}
	if (lock->status != GetStatus::kNil)
	{
		team_follow_stats::CountSkipped(SkipReason::kBattleLock);
		LOG_INFO << "[PlayerTeam] metric=team_follow_skipped reason=battle_lock player_id=" << playerId;
		co_return;
	}
	if (!state->CheckRedis(playerId, leaderId))
	{
		co_return;
	}

	const auto location = co_await AwaitFollowGet(loop, state->get, player_ownership::LocationRedisKey(leaderId));
	loop.assertInLoopThread();
	if (!location || (co_await cobalt::this_coro::cancelled) != asio::cancellation_type::none || !IsSamePlayer(player, playerId))
	{
		co_return;
	}
	if (location->status == GetStatus::kRejected || location->status == GetStatus::kNoReply)
	{
		team_follow_stats::CountSkipped(SkipReason::kRedisError);
		LOG_WARN << "[PlayerTeam] metric=team_follow_skipped reason=redis_error player_id=" << playerId;
		co_return;
	}
	if (!CanFollow(player, playerId) || location->status != GetStatus::kString)
	{
		co_return;
	}

	storage::PlayerLocation leaderLocation;
	if (!player_ownership::ParsePlayerLocationBytes(location->bytes, leaderLocation))
	{
		co_return; // 队长不在任何场景(或位置缺失/损坏):不跟随
	}
	if (leaderLocation.zone_id() != GetZoneId())
	{
		team_follow_stats::CountSkipped(SkipReason::kCrossZone);
		LOG_INFO << "[PlayerTeam] metric=team_follow_skipped reason=cross_zone player_id=" << playerId
				 << " leader_id=" << leaderId << " leader_zone_id=" << leaderLocation.zone_id();
		co_return;
	}
	// 队长在本 zone 的别的节点上也跟(2026-11-10 起,team-follow-server-trail.md §3.7,取代 team-system.md DV-6 的
	// "只在同一节点内跟随"):换场景请求发出去,scene_manager 发现目标在别的节点就回 18,应答处理按同一个目标起服务器发起的
	// 同 zone 交接(冻结 → 存盘 → 写交接标记 → 重发),与玩家自己换图到别的节点是同一条链,不另开捷径。
	const uint64_t leaderSceneId = leaderLocation.scene_id();
	if (leaderSceneId == 0)
	{
		co_return;
	}
	if (leaderSceneId == CurrentSceneId(player))
	{
		// 已经和队长在同一个场景实例:不用换图,只需要把人带到队长看得见的地方
		PlayerTeamSystem::RegroupToLeader(player, leaderId);
		co_return;
	}

	// 换场景要经 SceneManager 改 location 并把人路由过去。三种队员:
	//   * 在线的:带 gate 会话发,scene_manager 推 gate 路由;
	//   * 离线托管中的(开通了挂机、客户端已关,§3.6):发托管落点 —— 不带 gate,带断开那次登录的身份,
	//     scene_manager 提交之后直接通知目标 scene 节点把他放进场景(player-connection-lost-hold.md §4.2);
	//   * 其余离线的(25 秒断线保留、没开通挂机):不切,留在原场景,队长回到这个场景时由扇出重新接上。
	//     拿已断开的旧会话去切会改写离线玩家的 location,还会产生一次无效的 gate 路由(见 HasLiveSession)。
	const bool liveSession = HasLiveSession(player, playerId);
	std::optional<PlayerLifecycleSystem::HostedIdentity> hostedIdentity;
	if (!liveSession)
	{
		hostedIdentity = PlayerLifecycleSystem::OfflineHostedIdentity(player);
	}
	if (!liveSession && !hostedIdentity)
	{
		team_follow_stats::CountSkipped(SkipReason::kSessionNotLive);
		LOG_INFO << "[PlayerTeam] metric=team_follow_skipped reason=session_not_live player_id=" << playerId
				 << " leader_scene_id=" << leaderSceneId;
		co_return;
	}

	const auto smEntity = SelectSceneManagerEntity(playerId);
	if (smEntity == entt::null)
	{
		LOG_WARN << "[PlayerTeam] No available SceneManager node;follow abandoned, player_id=" << playerId
				 << " leader_scene_id=" << leaderSceneId;
		co_return;
	}

	::scene_manager::EnterSceneRequest request;
	request.set_player_id(playerId);
	request.set_scene_id(leaderSceneId);
	request.set_gate_zone_id(GetZoneId());
	request.set_zone_id(leaderLocation.zone_id());
	if (hostedIdentity)
	{
		// 托管落点:会话号与登录代次是断开的那次登录,只作落点会话身份裁决与目标节点的角色登记,不绑定、不推送。
		request.set_session_id(hostedIdentity->sessionId);
		request.set_login_generation(hostedIdentity->loginGeneration);
		request.set_hosted_placement(true);
	}
	else
	{
		const auto* session = tlsEcs.actorRegistry.try_get<PlayerSessionSnapshotComp>(player);
		if (session == nullptr)
		{
			co_return;
		}
		// gate_instance_id 取会话所在的 gate 进程(BoundGateInstanceId:记下了实例就用它,没记下才按 node_id 查);
		// 为空时 scene_manager 侧的 gate 防僵尸过滤会失效,带成同一 node_id 上的另一个进程则投错进程(scene-enter-chain-residuals.md §14.6)
		const NodeId gateNodeId = GetGateNodeId(session->gate_session_id());
		request.set_session_id(session->gate_session_id());
		request.set_gate_id(std::to_string(gateNodeId));
		request.set_gate_instance_id(BoundGateInstanceId(player, session->gate_session_id()));
	}
	// 不设 request_id:同 player_lifecycle.cpp DispatchEmergencyRelocate 的理由,
	// SceneManager 的 60s 去重会吞掉同一玩家短时间内的第二次合法跟随

	// RequestSceneChange 在发送之前登记单槽在途记录(与上面的 IsSceneChangeInFlight 成对):跟随在途
	// 期间客户端再发换图会被 EnterSceneC2S 以"切换中"拒掉,不会覆盖这条记录;应答按 correlation_id
	// 对号。playerRequested=false:玩家没在等这条请求的结果,被拒只记日志、不回 tip;18(目标在别的节点)
	// 由应答处理起服务器发起的同 zone 交接(见 PlayerSceneChangeInFlightComp)。应答 / 进场路由到达即摘;
	// 应答丢失靠短 TTL 失效。
	const uint64_t correlationId = PlayerLifecycleSystem::RequestSceneChange(player, smEntity, request,
																			 /*playerRequested=*/false);

	// SceneManager 拒绝时只在其回包处理里记日志,队员留在原场景
	LOG_INFO << "[PlayerTeam] Requesting scene change to follow leader: player_id=" << playerId << " leader_id=" << leaderId
			 << " leader_scene_id=" << leaderSceneId << " leader_node_id=" << leaderLocation.node_id()
			 << " hosted=" << (hostedIdentity ? 1 : 0) << " corr=" << correlationId;
}

void PlayerTeamSystem::RegroupToLeader(entt::entity player, uint64_t leaderId)
{
	const uint64_t playerId = GuidOf(player);
	const auto leader = tlsEcs.GetPlayer(leaderId);
	if (leader == entt::null || !tlsEcs.actorRegistry.valid(leader) || leader == player)
	{
		return; // 队长实体不在本节点(位置记录滞后 / 刚下线):没有可对齐的目标
	}
	// Redis 里的位置记录可能滞后于 ECS:以两个实体此刻实际绑定的场景为准,不一致就等下一次信号
	const uint64_t sceneId = CurrentSceneId(player);
	if (sceneId == 0 || CurrentSceneId(leader) != sceneId)
	{
		return;
	}
	// 队长正在被交接出本节点:他马上就不在这个场景了,不往一个即将消失的位置上凑
	if (IsOwnershipInFlight(leader))
	{
		LOG_INFO << "[PlayerTeam] metric=team_regroup_skipped reason=leader_ownership_in_flight player_id="
				 << playerId << " leader_id=" << leaderId;
		return;
	}

	const auto* transform = tlsEcs.actorRegistry.try_get<Transform>(player);
	const auto* leaderTransform = tlsEcs.actorRegistry.try_get<Transform>(leader);
	if (transform == nullptr || leaderTransform == nullptr)
	{
		return;
	}

	// 兴趣表只有在双方都已经被 AoiSystem::Update 放进格子(有 Hex)之后才说明问题。
	// 任一方刚进场 / 刚被瞬移、还没轮到下一次 Update 时表是空的:那不是"看不见",而是"还没评估"。
	// 此时只看距离 —— 相距不超过 kTeamRegroupDistance(< 可见半径 50 = 格子尺寸)的两个人必在同格或邻格,
	// 后进格的那一方做首次进场评估时会把双向可见性一起建好。
	// 不这样区分的话:进场链(三跳 Redis 回调通常早于首次 Update)每次都会瞬移;
	// 一次瞬移之后、下一次 Update 之前再来一次跟随检查,还会重复瞬移。
	const bool visibilityEvaluated = tlsEcs.actorRegistry.any_of<Hex>(player) &&
									 tlsEcs.actorRegistry.any_of<Hex>(leader);
	const auto* ownAoi = tlsEcs.actorRegistry.try_get<AoiListComp>(player);
	const auto* leaderAoi = tlsEcs.actorRegistry.try_get<AoiListComp>(leader);
	const bool mutuallyVisible = !visibilityEvaluated ||
								 (ownAoi != nullptr && ownAoi->IsVisible(leader) && leaderAoi != nullptr &&
								  leaderAoi->IsVisible(player));
	// 服务器坐标的水平面是 x/y(z 为高度)
	const double dx = transform->location().x() - leaderTransform->location().x();
	const double dy = transform->location().y() - leaderTransform->location().y();
	const double distance = std::sqrt(dx * dx + dy * dy);
	// 声明了跟随的队员(新客户端)由服务器驱动走位:互相可见且不远就走到队尾,否则直接放进槽位。
	// 不看会话 —— 离线的队员照样接上、照样被带着走。
	if (TeamFollowSystem::TryAttach(player, leader, !ShouldRegroup(distance, mutuallyVisible)))
	{
		return;
	}
	// 声明了却没接上的(放过技能还在「战斗」、两边的 TeamId 还没对齐……)留在原地,等下一次跟随检查:
	// 照旧规则瞬移,会把正在打怪的队员一次次拽到队长脚下。
	if (TeamFollowSystem::WantsFollow(player))
	{
		return;
	}
	// 没声明的(旧客户端)照旧规则瞬移到队长脚下、由客户端自己排队。
	// 只对在线的人有意义(排队靠他自己的客户端);离线的不动,与以前跳过离线队员一致。
	if (!HasLiveSession(player, playerId) || !ShouldRegroup(distance, mutuallyVisible))
	{
		return;
	}

	// 落在队长脚下:那是队长刚被导航裁决过的合法点。排成一列是客户端的事 ——
	// 队员客户端看到队长之后会自己走到身后的槽位。
	// 先拷一份再传:TeleportWithinScene 会改写 player 的 Transform,不把别的实体组件的引用带进去。
	const Vector3 targetLocation = leaderTransform->location();
	const Rotation targetRotation = leaderTransform->rotation();
	LOG_INFO << "[PlayerTeam] metric=team_regroup player_id=" << playerId << " leader_id=" << leaderId
			 << " scene_id=" << sceneId << " distance=" << distance << " mutually_visible=" << mutuallyVisible
			 << " visibility_evaluated=" << visibilityEvaluated;
	MovementSystem::TeleportWithinScene(player, targetLocation, targetRotation, kTeleportReasonTeamRegroup);
}

void PlayerTeamSystem::SetLeadershipSnapshotForTest(entt::entity player, bool isLeader)
{
	if (!tlsEcs.actorRegistry.valid(player))
	{
		return;
	}
	auto& snapshot = tlsEcs.actorRegistry.get_or_emplace<TeamSnapshotVersion>(player);
	snapshot.isLeader = isLeader;
}

void PlayerTeamSystem::SetDefaultMainCityForTest(uint32_t sceneConfigId)
{
	tlsDefaultMainCityOverrideForTest = sceneConfigId;
}
