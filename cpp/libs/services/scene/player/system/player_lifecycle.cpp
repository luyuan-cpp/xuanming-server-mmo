#include "player_lifecycle.h"
#include "player_mutability.h"
#include "services/scene/player/system/relocate_target.h"
#include "services/scene/world/scene_planned_drain_rules.h"
#include <deque>
#include <unordered_set>
#include "core/async/coroutine_callback.h"
#include <boost/asio/awaitable.hpp>
#include <boost/asio/this_coro.hpp>
#include "core/system/scene_task_scope.h"
#include "engine/core/metrics/prometheus_text.h" // WritePlayerExitMetrics
#include "engine/core/utils/registry/actor_log.h"
#include "engine/core/type_define/player_guid_comp.h"
#include "actor/actor_net_id.h"
#include "actor/action_state/system/actor_action_state.h"
#include "actor/attribute/system/actor_attribute_calculator.h"
#include "combat/buff/system/buff.h"  // RestoreSavedBuffs:存档里下线保留的 Buff 在建实体时生效

#include <cstdlib>

#include "proto/common/component/player_async_comp.pb.h"
#include "proto/common/component/player_comp.pb.h"
#include "proto/common/component/player_login_comp.pb.h"
#include "proto/common/component/player_network_comp.pb.h"

#include "infra/storage/redis_cluster/redis_cluster_client.h"
#include "time/system/time.h"
#include "type_alias/player_session_type_alias.h"
#include "network/node_utils.h"
#include "battle/system/player_battle.h"
#include "player/system/player_pet.h"
#include "proto/common/component/battle_comp.pb.h"
#include "player/comp/last_persisted_snapshot_comp.h"
#include "player/comp/player_frozen_comp.h"
#include "player/comp/player_ownership_comp.h"
#include "player/comp/player_save_seq_floor_comp.h" // 存盘序号的个人下限(db-write-fencing-mysql.md §7.2)
#include "player/comp/player_key_progress_save_comp.h"
#include "core/system/id_generator.h"              // tlsIdGeneratorManager.saveSeq:进程级存盘序号发号器
#include "player/system/save_seq.h"
#include "player/system/dirty_save_stats.h"
#include "player/system/handoff_mark_withdraw.h"
#include "player/system/handoff_sql_barrier.h"
#include "player/system/role_admission_system.h"
#include "player/system/player_data_loader.h"
#include "player/system/player_persist_marshal.h"
#include "player/system/player_store_client.h"
#include "player/system/player_store_projection.h"
#include "player/system/save_timing_stats.h"
#include "modules/audit/audit_outbox.h" // 审计记录随存盘提交进发件箱(MakePlayerStoreOptions,docs/design/player-audit-outbox.md)
#include "modules/transaction_log/transaction_log_system.h" // 资产变动通知(MakePlayerStoreOptions 接上存盘请求)
#include "utils/random/random.h"
#include "player/system/player_inbox_system.h" // FinishExitAfterPersist:销毁前尽力补发收件箱 Ack(评审 M4)
#include "player/system/player_mail_outbox.h" // FinishExitAfterPersist:销毁前把还欠着的待寄邮件各寄一次
#include "player/system/release_fence.h" // HandleReleaseFromSceneManager 的纯判定与计数
#include "player/system/afk_hosting.h" // 断线保留期间查挂机月卡:开通挂机的玩家离线托管、照常跟随
#include "player/system/afk_pass.h" // 挂机月卡投影:加载、存盘提交、托管心跳三处写出(docs/design/afk-monthly-card.md §5.2)
#include "player/system/player_appearance.h" // 角色形象切换与 1 小时试用(docs/design/character-appearance-switch.md)
#include "player/system/player_craft.h" // 开着代工摊位的宗师:进场之后照实体发布(craft-proxy-offline-and-support-enhance.md §9)
#include "player/system/player_equipment_material_reward.h" // 账号级阶段一可交易装备材料配额异步同步
#include "player/system/player_rename.h" // 角色改名:入场续做、存盘提交后发 RenameRole、销毁清理(docs/design/rename-and-content-safety.md §4)
#include "player/system/hosted_presence.h" // 托管在场心跳与托管归位信息(RefreshHostedPresence)
#include "engine/core/type_define/type_define.h"
#include "table/proto/tip/common_error_tip.pb.h"
#include "table/proto/tip/cross_server_error_tip.pb.h"
#include "node/system/grpc_call_deadline.h"      // 在途换图 TTL 从 SceneManager 的 gRPC deadline 派生
#include "player_tip.h"
#include "modules/scene/comp/scene_comp.h"
#include <engine/infra/messaging/kafka/kafka_producer.h>
#include "player_scene.h"
#include "player_skill.h"
#include "player_team.h"
#include "team_roster_for_request.h" // RequestZoneTravel:在不在队伍里只认为这条请求现读的名单
#include "player_landing.h"
#include "spatial/system/movement.h" // HaltMotion:退出、断线保留、交接冻结的停步
#include "spatial/system/aoi.h"
#include "spatial/constants/view.h" // kMaxViewRadius:玩家的视野半径,AOI 进出视野口径的唯一来源
#include "proto/common/component/actor_comp.pb.h"                     // Velocity
#include "proto/scene/player_state_attribute_sync.pb.h"                // ActorBaseAttributesS2C 字段号
#include "stress_test_probe.h"
#include <node_config_manager.h>
#include "modules/snapshot/snapshot_system.h"
#include <proto/scene/scene_info.pb.h>
#include "player/comp/afk_comp.h"
#include "frame/manager/frame_time.h"
#include "network/network_utils.h"
#include "network/client_message_sender.h"
#include "network/rpc_session.h"
#include "thread_context/node_context_manager.h"
#include "rpc/service_metadata/client_player_common_service_metadata.h"
#include "table/proto/tip/scene_error_tip.pb.h"
#include "table/code/world_table.h" // RequestZoneTravel:目标地图必须是 World 表登记的世界图
#include "proto/scene_manager/scene_manager_service.pb.h"
#include "proto/scene_manager/storage.pb.h" // storage::PlayerLocation:ResolveTravelOutcome 读 location 判要不要踢线
#include "grpc_client/scene_manager/scene_manager_service_grpc_client.h"
#include "muduo/net/EventLoop.h"
#include <algorithm>
#include <chrono>
#include <functional>
#include <iterator>
#include <limits>
#include <string>
#include <type_traits>
#include <unordered_map>
#include <vector>

bool player_ownership::ParsePlayerLocationElement(const redisReply *element, storage::PlayerLocation &out)
{
	if (element == nullptr || element->type != REDIS_REPLY_STRING || (element->len != 0 && element->str == nullptr))
	{
		return false;
	}
	return ParsePlayerLocationBytes({element->len == 0 ? "" : element->str, element->len}, out);
}

bool player_ownership::ParsePlayerLocationBytes(std::string_view bytes, storage::PlayerLocation &out)
{
	if (bytes.size() > static_cast<size_t>(std::numeric_limits<int>::max()))
	{
		return false;
	}
	return out.ParseFromArray(bytes.data(), static_cast<int>(bytes.size()));
}

thread_local PendingEnterMap tlsPendingEnterMap;

PendingEnterMap& PlayerLifecycleSystem::GetPendingEnterMap()
{
	return tlsPendingEnterMap;
}

// 紧急疏散票据:实体销毁后就再也拿不到 gate / session 了,所以必须在存盘前抄一份。
struct EmergencyRelocateTicket
{
	Guid playerId{kInvalidGuid};
	SessionId sessionId{kInvalidSessionId};
	NodeId gateNodeId{0};
	std::string gateInstanceId;
	// 改派 EnterScene 代表的登录代次(EnterSceneRequest.login_generation,scene-enter-chain-residuals.md §5.2 ④)。
	// 发票时不填(0);DispatchEmergencyRelocate 消费票据、实体还在时按票据会话用 enter_fence::ActingLoginGeneration 算出,
	// 票据随后按值进 Redis 回调,EnterScene 在 TrackRelocateDispatch → SendEmergencyRelocateEnterScene 里才发出(实体已销毁)。
	uint64_t loginGeneration{0};
	uint64_t ownerRevision{0};
	// 改派的去向提示(relocate_target.h,docs/design/scene-node-planned-drain.md §4.4):发票时按玩家此刻所在的场景算好,
	// 实体销毁之后就拿不到了。
	relocate_target::Target target;
	// 离线托管中的角色(断线保留 + 挂机月卡,没有客户端)的票据:断开那次登录的身份(player-connection-lost-hold.md §4.3)。
	// 有值时改派按托管落点发(不带 gate,scene_manager 放行后直接通知目标节点载入,同文 §4.2),sessionId 就是这次登录的会话号,
	// 只作身份、不绑定。与在线票据同样登记进待确认表(条目带 hosted 标志):核实没生效时不推送、只结清,能证明
	// scene_manager 没放行他时有界重发(relocate_confirm::ShouldResendHosted)。gateNodeId / gateInstanceId 留空。
	std::optional<PlayerLifecycleSystem::HostedIdentity> hosted;
};

thread_local bool tlsEmergencyRelocating = false;
thread_local std::unordered_map<Guid, EmergencyRelocateTicket> tlsEmergencyRelocateTickets;
// 票据已消费、handoff 标记正在写、EnterScene 还没发出去的改派数。票据在发起写标记时就删了,
// 不单独计这一段的话 IsEmergencyRelocateDrained 会在"改派请求其实还没发"时宣布收敛,
// 节点随即 quit loop,Redis 回调再也不会来,这批玩家的改派就丢了。
thread_local std::size_t tlsRelocateHandoffMarksInFlight = 0;
// 已发出、应答未到的断线释放标记条件写数(A1′、改派踢线前的凭证补写与会话结束凭证,exit_release_mark.h)。计入停机
// drain 谓词(main.cpp)与 IsEmergencyRelocateDrained(R6):节点在它归零之前 quit loop 的话回调再也不会来,计数与日志都丢。
thread_local std::size_t tlsExitReleaseMarksInFlight = 0;
// 疏散 / 排空改派的待确认表(契约见 relocate_confirm.h):每张被消费的票据一条,键 = player_id。
// tlsRelocateHandoffMarksInFlight 只覆盖"标记在写、EnterScene 还没发"这一段;发出之后改派有没有生效,由这张表盯到
// 有结论为止(已在别处 / 已落回本节点 / 已踢线 / 已放弃)。
// 线程模型:只在 scene 逻辑线程上读写 —— 登记(FinishExitAfterPersist → DispatchEmergencyRelocate)、写标记的 Redis
// 回调、EnterScene 的应答 / 传输失败(muduo_grpc 通道在节点 EventLoop 上经 queueInLoop 投递)、进场路由(PlayerEnterGameNode)、
// 核实的 Redis 回调、RedisSystem 的 1s 定时器,都跑在同一个 EventLoop 上,不需要锁。认领靠的 EnterScene
// 关联号也是线程内发号(tlsEnterSceneCorrelationSeq),两者作用域一致:号只在发出它的线程上有意义。
// 不随 tlsEcs.Clear() 清空;进程退出丢表无害(只是少踢,玩家自己重登)。
thread_local relocate_confirm::Table tlsRelocateConfirms;

// 托管落点的看护(契约见 hosted_placement_retry.h,设计 docs/design/player-connection-lost-hold.md §4.4):托管落点到达、本节点
// 没有这名玩家的实体时登记一条;这一次入场链没建出实体,就由 SweepHostedPlacementRetries 读一次权威落点、确认仍指着本节点后,
// 用同一条落点有限次重试。键 = player_id。线程模型同 tlsRelocateConfirms:登记(Kafka 事件 handler)、结清(载入回调、扫描)、
// 扫描(RedisSystem 的 1s 定时器)、读的 Redis 回调都在 scene 逻辑线程上,无锁。不随 tlsEcs.Clear() 清空;进程退出丢表 =
// 托管中的角色随节点一起不在世界里,数据在盘上,下次登录照常载入。
struct HostedPlacementWatchEntry
{
	PlayerLifecycleSystem::HostedPlacement placement;
	hosted_placement_retry::Watch watch;
};
thread_local std::unordered_map<Guid, HostedPlacementWatchEntry> tlsHostedPlacementWatches;

// 计划排空(docs/design/scene-node-planned-drain.md §4.7):开始之后 BeginSceneDrain 不再当场疏散全部住户,而是把他们放进
// 这个队列,由 PumpPlannedEvacuations 按 Pacer 限速取出 —— 一台节点上几千人同时存盘、改派、在新节点载入会压垮后端。
// 出队时按玩家那一刻所在的场景重新算去向(EnqueueRelocateTicket 读的是实体当时的状态)。
// 线程模型同 tlsRelocateConfirms:只在 scene 逻辑线程上读写。进程只排空一次,不复位。
struct PlannedDrainState
{
	bool active{false};
	scene_planned_drain::Pacer pacer;
	std::deque<Guid> queue;
	std::unordered_set<Guid> queued;
};
thread_local PlannedDrainState tlsPlannedDrain;

namespace
{
	// 按会话把一条消息直接推给会话所在的 gate。用在没有玩家实体可用的两种场合:载入在途(SendTipToPendingSession),
	// 以及实体已销毁、手里只剩改派票据抄下的会话(SendTipAndKickToSession)。有实体时走 SendToPlayerClient
	// 的实体重载,不要走这里。
	//   expectedGateInstanceId  会话所在 gate 进程的实例 uuid(入场请求的握手身份 / 发票时抄下的实例)。非空时只按它找 gate
	//                           (ResolveSessionGateEntity),那个进程已不在本节点上就不推、不改投同一 node_id 上的另一个进程:
	//                           同一 node_id 上还有别的 gate = 进程换过、会话随旧进程消失(kGateReplaced),否则 kGateGone。
	//                           空 = 不比对、按 node_id 找(载入在途的提示;发票时就没找到 gate、抄不到实例号的票据)。
	//   site                    失败原因的日志前缀。四种推不出去的原因各打一条 WARN,由本函数自己打。
	// playerId 是 gate 侧的身份栅栏(routing-identity-audit-20260908.md R13):会话号已被别的玩家占用时由 gate 在写
	// socket 之前拦下。这里没有玩家实体可取 Guid,调用方都拿得到 player_id —— 必须传下来,否则这条路径会成为整条
	// 推送链上唯一一个不带身份的口子。
	// 返回 kSent 只表示"已交给 RpcSession":底层发送没有返回值,不代表客户端收到。
	relocate_confirm::GatePushResult PushToSessionViaGate(SessionId sessionId, Guid playerId,
														  const std::string &expectedGateInstanceId, uint32_t messageId,
														  const google::protobuf::Message &message, const char *site)
	{
		// 不能写 `entt::entity{GetGateNodeId(sessionId)}` —— node_id 是业务编号,
		// 而 gate 实体槽位是 registry.create() 按发现顺序分配的(node_connector.cpp:118 /
		// registration_manager.cpp),两者早在 uuid 主键重构后就不再相等。
		// network_utils.h:27-30 明文禁止这种写法。单 gate 部署时 node_id 从 1 起、
		// 实体槽位从 0 起,valid() 必假,这条提示 100% 发不出去;多 gate 时更糟,
		// 会命中另一个 gate 的槽位、把提示发给没有这个会话的节点。
		// 本文件 EnqueueRelocateTicket 与 SendToPlayerClient 都按会话所在的 gate 进程找(network_utils.h 的
		// BoundGateInstanceId / ResolvePlayerGateEntity),按会话直推的函数同样按实例找。
		const auto gateEntityOpt = ResolveSessionGateEntity(sessionId, expectedGateInstanceId);
		if (!gateEntityOpt)
		{
			// 记着实例而那个进程已不在:按 node_id 还找得到 gate,就是同一 node_id 上换了进程(会话随旧进程消失)。
			if (!expectedGateInstanceId.empty() && ResolveLocalZoneGateEntity(sessionId))
			{
				LOG_WARN << site << ": gate instance replaced for session " << sessionId;
				return relocate_confirm::GatePushResult::kGateReplaced;
			}
			LOG_WARN << site << ": gate not found for session " << sessionId;
			return relocate_confirm::GatePushResult::kGateGone;
		}
		auto &gateNodeRegistry = tlsNodeContextManager.GetRegistry(eNodeType::GateNodeService);
		auto *gateSessionPtr = gateNodeRegistry.try_get<RpcSession>(*gateEntityOpt);
		if (gateSessionPtr == nullptr)
		{
			LOG_WARN << site << ": RpcSession missing for session " << sessionId;
			return relocate_confirm::GatePushResult::kGateGone;
		}
		// 连接已断时 RpcSession 不会发出(SendRequest 返回 false,CallMethod 以 kNotSent 回调);在这里先判,调用方才分得清"交出去了"与"根本没发"。
		if (!gateSessionPtr->IsConnected())
		{
			LOG_WARN << site << ": gate not connected for session " << sessionId;
			return relocate_confirm::GatePushResult::kGateGone;
		}
		SendToClientSession(messageId, message, *gateSessionPtr, sessionId, playerId);
		return relocate_confirm::GatePushResult::kSent;
	}

	// Sends a SendTipToClient message directly to the gate by session_id.
	// Used during the async-load window when the player entity does not yet
	// exist, so the entity-based PlayerTipSystem path is not available.
	// gateInstanceId 是这条会话所在的 gate 进程(入场请求所走入站连接的握手身份,PlayerEnterContext::gateInstanceId)。非空时只推给
	// 那个进程:同一 node_id 上换了进程、同号会话属于新进程上的另一个连接时不推(kGateReplaced)—— 被拒的往往正是老进程迟到的
	// 入场,按会话号推的话 3023 会落到新进程上同号的活玩家身上,客户端收到即断线(scene-enter-chain-residuals.md §14)。
	// 空 = 不比对(托管落点没有在场的客户端,本来就不推)。
	// 尽力而为:推不出去(gate 不在 / 连接已断 / 进程已换)只留 PushToSessionViaGate 的那条 WARN,调用方不看结果。
	void SendTipToPendingSession(SessionId sessionId, const std::string &gateInstanceId, Guid playerId, uint32_t tipId)
	{
		if (sessionId == 0)
		{
			return;
		}
		TipInfoMessage tip;
		tip.set_id(tipId);
		PushToSessionViaGate(sessionId, playerId, gateInstanceId, SceneClientPlayerCommonSendTipToClientMessageId, tip,
							 "SendTipToPendingSession");
	}

	// 疏散 / 排空改派核实出"没生效"之后的客户端出口:实体早已销毁,只能按票据里抄下的会话直推 —— 先回失败 tip,
	// tip 交出去了才紧跟踢线 KickPlayer(34,reason.id = 同一个 tip),客户端断线回选服重登。
	// 与 SendTipAndKickToClient 是两条路、同一份契约(先 tip 后 34、reason 同码):那个按实体踢,对象是还活着的冻结实体;
	// 这个按会话踢,对象是"实体已不在、会话还挂着"的票据。待确认条目存在期间本节点没有该玩家实体(或条目在等载入),
	// 两条路不会对同一玩家同时生效。
	// 票据的会话号可以是 0(发票条件只排除了 kInvalidSessionId):没有有效会话就什么都不发,按 gate 不在计。
	// 这个判定放在这里而不是 PushToSessionViaGate 里:后者还服务 SendTipToPendingSession,那边对无效会话号的既有
	// 日志原文不能变。
	// 返回值是踢线那一条的结果:tip 没交出去时直接返回它的失败原因,不再发 34。
	relocate_confirm::GatePushResult SendTipAndKickToSession(SessionId sessionId, Guid playerId,
															 const std::string &expectedGateInstanceId, uint32_t tipId)
	{
		static constexpr const char *kSite = "[RelocateConfirm] push";
		if (!player_exit::IsBoundSession(sessionId))
		{
			LOG_WARN << kSite << ": ticket has no bound session for player " << playerId << " (session=" << sessionId
					 << ")";
			return relocate_confirm::GatePushResult::kGateGone;
		}
		TipInfoMessage tip;
		tip.set_id(tipId);
		const auto tipResult = PushToSessionViaGate(sessionId, playerId, expectedGateInstanceId,
													SceneClientPlayerCommonSendTipToClientMessageId, tip, kSite);
		if (tipResult != relocate_confirm::GatePushResult::kSent)
		{
			return tipResult;
		}
		GameKickPlayerRequest kick;
		kick.mutable_reason()->set_id(tipId);
		return PushToSessionViaGate(sessionId, playerId, expectedGateInstanceId,
									SceneClientPlayerCommonKickPlayerMessageId, kick, kSite);
	}

	// 会话所在 gate 进程的实例 uuid 一律取 BoundGateInstanceId(network_utils.h):记下了实例就用它,没记下才按 node_id 查。

	// 交接的两道看门狗预算(存盘 30s / EnterScene 应答 30s)、冻结硬上限(70s)与晚发窗口(35s)统一定义在
	// travel_freeze_cap.h(kSaveBudget / kReplyBudget / kFreezeCap / kDispatchWindow),应答预算的下限约束也写在那里:
	// 几个常量之间有 static_assert 守着的时序关系,拆开放会让改一个忘改另一个。

	// 交接组件上的单调冻结起点必须与 travel_freeze_cap 用同一只时钟:组件头为了不依赖系统头直接写了
	// std::chrono::steady_clock,两边若走散,ElapsedSinceFreeze 的减法会编译不过或静默换算错。
	static_assert(std::is_same_v<decltype(PlayerTravelHandoffComp::frozenAtSteady), travel_freeze_cap::Clock::time_point>,
				  "PlayerTravelHandoffComp::frozenAtSteady 必须是 travel_freeze_cap::Clock::time_point");

	// PlayerSceneChangeInFlightComp 的有效期 = SceneManager 的 gRPC deadline + 1s,运行期取值
	// (docs/design/grpc-muduo-transport.md §16.3「上游比下游宽」)。
	// 生成的 gRPC 客户端保证每次调用在 deadline 内以应答或失败收场,两者都会摘掉在途组件
	// (DispatchEnterSceneReply / DispatchEnterSceneTransportFailure);TTL 只兜"完成通知永远不来"
	// (例如 SceneManager 节点在调用途中被摘除),不能把玩家永久挡在换图之外。
	// 必须比 deadline 宽:否则应答 / 失败通知到达之前槽位已过期、被下一次登记覆盖,号就对不上了。
	// 迟到完成按调用闭包捕获的 playerId / correlationId 认领,与下一条请求的号不同就丢弃。
	// 响应中非 0 回显逐字段校验,回显为 0 也不改变捕获的身份。requestCorrelationId 为 0 的旧兼容分支仍保留,
	// 只供绕过统一发送出口的直接调用使用;去留始终由 owner_epoch 比对裁决。
	constexpr uint64_t kSceneChangeInFlightMarginMs = 1000;

	uint64_t SceneChangeInFlightTtlMs()
	{
		return static_cast<uint64_t>(grpc_call_deadline::Get(eNodeType::SceneManagerNodeService).count()) +
			   kSceneChangeInFlightMarginMs;
	}

	// [TravelHandoff] 汇总行的周期,与 RedisSystem 的 [DirtySave] / [OwnerEpoch] 同为 30s。
	constexpr double kTravelHandoffStatsIntervalSec = 30.0;

	// 一次交接走到终态(放行 / 就地解决 / 未成 / 标记已发出而销毁)时调用:终态计数 +1,并累计这次交接的冻结时长。
	// 必须在摘 PlayerFrozenComp **之前**调 —— 冻结起点只记在那个组件上。
	// 时钟回拨(now < frozenAtMs)按 0 计,不让一个负数把累计值冲成天文数字。
	void ObserveTravelHandoffEnded(entt::entity player, std::atomic<uint64_t> &outcomeCounter)
	{
		travel_handoff_stats::Inc(outcomeCounter);
		if (!tlsEcs.actorRegistry.valid(player))
		{
			return;
		}
		const auto *frozen = tlsEcs.actorRegistry.try_get<PlayerFrozenComp>(player);
		if (frozen == nullptr)
		{
			return;
		}
		const int64_t nowMs = static_cast<int64_t>(TimeSystem::NowMillisecondsUTC());
		travel_handoff_stats::ObserveFrozenMs(nowMs > frozen->frozenAtMs
												  ? static_cast<uint64_t>(nowMs - frozen->frozenAtMs)
												  : uint64_t{0});
	}

	// 受理后未成、又没法在原地恢复(epoch 已被推进、玩家已不在本节点)时的客户端出口:先回失败 tip,
	// 紧跟踢线 KickPlayer(34,reason.id = 同一个 tip),客户端断线回选服重登。
	// 两条消息走同一条 scene→gate 连接(同一个 RpcSession),实际按发送顺序到达;client_message_sender.h
	// 声明 scene→玩家的推送不保证顺序,颠倒时客户端只是少显示一条 tip,踢线本身不受影响。
	// 必须在 DestroyDeposedPlayer **之前**调:它会摘会话(RemovePlayerSession),之后两条都发不出去。
	void SendTipAndKickToClient(entt::entity player, uint32_t tipId)
	{
		PlayerTipSystem::SendToPlayer(player, tipId, {});
		GameKickPlayerRequest kick;
		kick.mutable_reason()->set_id(tipId);
		SendToPlayerClient(SceneClientPlayerCommonKickPlayerMessageId, kick, player);
	}

	// 在当前线程的 EventLoop 上挂一个 30s 周期定时器,把 travel_handoff_stats 打成一行 [TravelHandoff]。
	// 挂的时机有两种,哪个先到算哪个:第一次发起交接(StartTravelHandoff),或第一次给 reply_uncorrelated /
	// reply_unmatched 计数(DispatchEnterSceneReply)。前缀与 key=value 布局是给 stress_summarize.ps1 之类的
	// 脚本解析用的,改格式要同步解析方(目前还没有解析方)。
	//
	// 为什么挂在这里而不是 RedisSystem 那个 30s 快照定时器里:这些计数只属于本文件的交接链,
	// 既没交接过、也没收到过异常 EnterScene 应答的进程(dev 旁路、单测宿主)不需要这个定时器,也不该多一行日志。
	// 从没交接过的节点(例如只跑普通换图的单节点部署)一旦出现那两项计数也要挂上:reply_uncorrelated 非 0
	// 说明 scene_manager 没升级(没回显 correlation_id)或有发送点绕过了统一出口,reply_unmatched 非 0 说明有
	// 外来 / 迟到应答被丢弃 —— 这两件事与本节点是否发起过交接无关,不打出来运维就看不见。
	// 回调不捕获任何对象、只读进程级原子计数,loop 析构时定时器随之销毁,不需要保存 TimerId 去取消
	// (AGENTS §11.7 管的是"绑了对象的回调",这里没有对象)。
	// 有变化才打:值都是累计值,长时间没有交接时不重复刷同一行。
	void EnsureTravelHandoffStatsTimer()
	{
		static thread_local bool armed = false;
		if (armed)
		{
			return;
		}
		auto *loop = muduo::net::EventLoop::getEventLoopOfCurrentThread();
		if (loop == nullptr)
		{
			return; // 单测 / 无 loop 的宿主:不打汇总行,计数本身照常累加
		}
		armed = true;
		loop->runEvery(kTravelHandoffStatsIntervalSec, [lastLogged = travel_handoff_stats::Snapshot{}]() mutable
		{
			const auto stats = travel_handoff_stats::Read();
			if (stats == lastLogged)
			{
				return;
			}
			lastLogged = stats;
			// 字段名与顺序取 travel_handoff_stats::kFields(与 Prometheus 导出同一份),输出与逐项拼写时逐字相同。
			std::string line = "[TravelHandoff]";
			for (const auto &field : travel_handoff_stats::kFields)
			{
				line += ' ';
				line += field.key;
				line += '=';
				line += std::to_string(stats.*field.value);
			}
			LOG_INFO << line;
		});
	}

	// 在 muduo 定时器上挂一个"按单调截止时刻 dueAt 执行 fn"的一次性任务。当前线程没有 EventLoop(单测宿主)时
	// 什么都不挂、返回 false,调用方自己决定怎么记录。
	//
	// 为什么还要复核:muduo 的 TimerQueue 自 2026-10-16 起按单调时钟到期(docs/design/muduo-timer-cancellation-hazards.md
	// 「定时器时钟」),墙钟前跳 / 回拨都不再让 runAfter 提前或推迟。复核保留为纵深防御:链进来的 muduo 若没带这项
	// 改动(例如 Linux 未应用 overlay),墙钟前跳会让看门狗提前裁决 —— 应答看门狗落进 scene_manager
	// "铸造 → 路由 / 回滚"窗口就会读到一个即将被回滚的 epoch(见 kReplyBudget 的下限约束)。
	// 所以醒来后按 steady_clock 再看一眼:离 dueAt 还差超过 travel_freeze_cap::kEarlyFireTolerance(1s)就按剩余时间
	// 重挂并计 watchdog_early_fire;差 1s 以内(微秒截断造成的伪提前)直接执行,
	// 正常运行不会抬高这个计数。每次重挂的剩余时间严格变小,次数有界。
	// 回调只按值捕获截止时刻与 fn,不绑任何对象(AGENTS §11.7);fn 自己也只能按值捕获 id 与代际。
	bool RunAtMonotonic(travel_freeze_cap::Clock::time_point dueAt, std::function<void()> fn)
	{
		auto *loop = muduo::net::EventLoop::getEventLoopOfCurrentThread();
		if (loop == nullptr)
		{
			return false;
		}
		const auto remaining = travel_freeze_cap::RemainingUntil(dueAt, travel_freeze_cap::Clock::now());
		loop->runAfter(std::chrono::duration<double>(remaining).count(), [dueAt, fn = std::move(fn)]()
		{
			const auto now = travel_freeze_cap::Clock::now();
			if (travel_freeze_cap::ShouldRearmEarlyFire(dueAt, now))
			{
				travel_handoff_stats::Inc(travel_handoff_stats::Get().watchdogEarlyFire);
				LOG_WARN << "[ZoneTravel] handoff watchdog fired "
						 << std::chrono::duration_cast<std::chrono::milliseconds>(
								travel_freeze_cap::RemainingUntil(dueAt, now)).count()
						 << "ms before its monotonic deadline (wall clock stepped forward?); re-arming"
						 << " (metric=watchdog_early_fire)";
				// 回调跑在 loop 线程上,当前线程必有 loop,重挂不会失败。
				RunAtMonotonic(dueAt, fn);
				return;
			}
			fn();
		});
		return true;
	}

	// 冻结硬上限的 1s 扫描(PlayerLifecycleSystem::EnforceTravelFreezeCaps)。写法同 EnsureTravelHandoffStatsTimer:
	// 第一次发起交接时在当前线程的 EventLoop 上挂一次(thread_local armed 防重复),没有 loop(单测宿主)直接返回;
	// 回调不捕获任何对象、只按 id 回查实体,loop 析构时定时器随之销毁,不需要保存 TimerId 去取消。
	// 为什么自挂、不借 RedisSystem 的 1s 节拍:那条节拍上的"不分家"(cross-zone-scene-travel.md §12.6.10 第 16 条)
	// 针对的是 Redis 命令的重试(撤回、A2′)—— 它们只由这一条节拍驱动,Redis 重连成功时不提前补发(负责人 2026-11-05
	// 定「重连成功不做业务逻辑」,infra-reconnect-overview.md R14)。本扫描管冻结怎么收敛:到上限的处置,没到上限的按组件上
	// 固定的候选重做结果未知的撤销与核实。它不该随 RedisSystem::BeginShutdown / Shutdown 一起被取消(Redis 不可用恰恰
	// 是上限要兜的情形)。平时交接实体为 0 到几个,空扫描只是一次空 view。
	void EnsureTravelFreezeCapTimer()
	{
		static thread_local bool armed = false;
		if (armed)
		{
			return;
		}
		auto *loop = muduo::net::EventLoop::getEventLoopOfCurrentThread();
		if (loop == nullptr)
		{
			return; // 单测 / 无 loop 的宿主:单测直接调 EnforceTravelFreezeCaps 并注入时间
		}
		armed = true;
		loop->runEvery(std::chrono::duration<double>(travel_freeze_cap::kSweepInterval).count(), []()
		{
			PlayerLifecycleSystem::EnforceTravelFreezeCaps(travel_freeze_cap::Clock::now());
		});
	}

	// 断线保留的到期扫描(PlayerLifecycleSystem::ExpireConnectionLostHolds,docs/design/player-connection-lost-hold.md)。
	// 写法同 EnsureTravelFreezeCapTimer:第一次进入保留时在当前线程的 EventLoop 上挂一次(thread_local armed 防重复),
	// 没有 loop(单测宿主)直接返回、单测直接调扫描并注入时间;回调不捕获任何对象、只按组件扫描,loop 析构时定时器随之销毁。
	// 不借 RedisSystem 的节拍:扫描本身不发 Redis 命令,到期退出走 HandleExitGameNode,存盘自有重试;
	// 也不该随 RedisSystem::BeginShutdown 一起被取消(停机时由停机存盘统一退出所有玩家,保留随退出摘掉)。
	void EnsureConnectionLostHoldTimer()
	{
		static thread_local bool armed = false;
		if (armed)
		{
			return;
		}
		auto *loop = muduo::net::EventLoop::getEventLoopOfCurrentThread();
		if (loop == nullptr)
		{
			return;
		}
		armed = true;
		loop->runEvery(std::chrono::duration<double>(connection_lost_hold::kSweepInterval).count(), []()
		{
			PlayerLifecycleSystem::ExpireConnectionLostHolds(connection_lost_hold::Clock::now());
		});
	}

	// 断线保留的事件累计(本线程)。随每条 [ConnectionLostHold] 日志打出,联调与压测复盘按日志核对:
	// held = resumed + expired + 被别的退出取代 + 随排空 / 疏散搬走的托管 + 仍在保留中。
	// 同一份计数由 WritePlayerExitMetrics 导出为 scene_connection_lost_hold_events_total{event},不另起汇总行;
	// 逐条日志的量级与原来每次断线一条退出日志相同。
	struct ConnectionLostHoldCounters
	{
		uint64_t held{0};
		uint64_t resumed{0};
		uint64_t expired{0};
		uint64_t supersededByExit{0};
		uint64_t exitNow{0};
		uint64_t hostedArrived{0}; // 托管落点到了本节点、按断线托管重建了保留(player-connection-lost-hold.md §4.2)
		uint64_t hostedRelocating{0}; // 离线托管中被排空 / 疏散,拿着托管票据退出、到目标节点接着托管(同文 §4.3)
	};
	thread_local ConnectionLostHoldCounters tlsConnectionLostHoldCounters;

	// ── EnterScene 关联号(EnterSceneRequest.correlation_id,契约见 player_lifecycle.h 的 enter_scene_reply)──
	//
	// 线程内计数器。完成回调在发出它的 loop 线程上执行,闭包带着本次发送的关联号。
	// 所以线程内唯一就够了;进程重启后从 1 重来无害 —— 旧进程发出的请求,其应答回不到新进程。
	// 号只在进程内有意义,排障时要与 player_id 一起看。
	thread_local uint64_t tlsEnterSceneCorrelationSeq = 0;

	// 只为 requestCorrelationId == 0 的兼容入口保留。生产关联号由闭包捕获,旧版 SM 不回显也走不到这里;
	// 仅单测或绕过统一出口的调用可能计 reply_uncorrelated,每线程只告警一次。
	thread_local bool tlsWarnedUncorrelatedReply = false;

	// 取下一个关联号:前置自增,从 1 开始,恒非 0(uint64 在进程寿命内不会回绕)。
	uint64_t NextEnterSceneCorrelationId()
	{
		return ++tlsEnterSceneCorrelationSeq;
	}

	// runbook 依赖这些日志的级别、字段顺序与文案。完成回调先分发、再打日志;身份来自发送时捕获的值。
	void LogEnterSceneReply(Guid playerId, uint64_t correlationId, const ::scene_manager::EnterSceneResponse &resp)
	{
		if (resp.error_code() != 0)
		{
			// ErrHandoffPending(18,定义与出处见 PlayerLifecycleSystem::kSmErrHandoffPending):
			// 生产配置下每次跨节点换图的第一条请求都会拿到它,随后由 DispatchEnterSceneReply
			// 起交接并重发 —— 这是常规路径,不是错误,打 ERROR 会把真正的失败淹没。
			if (resp.error_code() == PlayerLifecycleSystem::kSmErrHandoffPending)
			{
				LOG_INFO << "SceneManager.EnterScene deferred (handoff pending): player=" << playerId
						 << " corr=" << correlationId
						 << " code=" << resp.error_code()
						 << " msg=" << resp.error_message();
				return;
			}
			LOG_ERROR << "SceneManager.EnterScene error: player=" << playerId
					  << " corr=" << correlationId
					  << " code=" << resp.error_code()
					  << " msg=" << resp.error_message();
			return;
		}

		if (resp.has_redirect())
		{
			LOG_INFO << "SceneManager.EnterScene returned cross-zone redirect to "
					 << resp.redirect().target_gate_ip() << ":"
					 << resp.redirect().target_gate_port()
					 << " player=" << playerId << " corr=" << correlationId;
		}
	}

	struct EnterSceneCompletion
	{
		GrpcCallOutcome outcome;
		std::optional<::scene_manager::EnterSceneResponse> reply;
	};

	GrpcDone<::scene_manager::EnterSceneResponse> CopyEnterSceneCompletion(std::function<void(EnterSceneCompletion)> done)
	{
		return [done = std::move(done)](const GrpcCallOutcome& outcome, const ::scene_manager::EnterSceneResponse* reply)
		{
			EnterSceneCompletion result{outcome, std::nullopt};
			if (reply != nullptr) result.reply.emplace(*reply);
			done(std::move(result));
		};
	}

	void CompleteCorrelatedEnterScene(Guid playerId, uint64_t correlationId, const GrpcCallOutcome& outcome,
									  const ::scene_manager::EnterSceneResponse* reply)
	{
		if (outcome.ok() && reply != nullptr)
		{
			PlayerLifecycleSystem::DispatchEnterSceneReply(playerId, correlationId, *reply);
			LogEnterSceneReply(playerId, correlationId, *reply);
			return;
		}
		const uint32_t grpcStatusCode = outcome.ok() ? kGrpcStatusInternal : outcome.code;
		PlayerLifecycleSystem::DispatchEnterSceneTransportFailure(
			playerId, correlationId,
			"SceneManager.EnterScene code=" + std::to_string(grpcStatusCode) + " msg=" + outcome.message);
	}

	// scene 进程内 EnterScene 的唯一发送出口:发送前确保非 0 关联号,由闭包按值带回 DispatchEnterSceneReply;
	// 回显只作核对,即便旧版 SM 不回显也按发送时的号认领。有等待者的发送走 RequestSceneChange 或
	// PublishAndEnterTravel;疏散 / 排空的等待者由 SendEmergencyRelocateEnterScene 先 MarkSent、再发出。
	// 前置条件:调用方先把 correlationId 记到等待者上,且 sceneManagerEntity 非空(已查 SelectSceneManagerEntity)。
	void SendCorrelatedEnterScene(entt::entity sceneManagerEntity, ::scene_manager::EnterSceneRequest &request, uint64_t correlationId,
								  GrpcDone<::scene_manager::EnterSceneResponse> done = {})
	{
		if (correlationId == 0)
		{
			// 违反前置条件是调用方的 bug。生产回调必须携带非 0 号,不让本次完成误走按 player_id 的兼容入口。
			correlationId = NextEnterSceneCorrelationId();
			LOG_ERROR << "[EnterSceneReply] SendCorrelatedEnterScene called with correlation_id 0 for player "
					  << request.player_id() << "; sending with corr=" << correlationId << " instead";
		}
		request.set_correlation_id(correlationId);
		if (request.owner_revision() == 0)
		{
			const auto player = tlsEcs.GetPlayer(request.player_id());
			const auto* admission = tlsEcs.actorRegistry.try_get<PlayerRoleAdmissionComp>(player);
			if (admission != nullptr) request.set_owner_revision(admission->ownerRevision);
		}
		auto &sceneManagerRegistry = tlsNodeContextManager.GetRegistry(eNodeType::SceneManagerNodeService);
		if (!done)
		{
			done = [playerId = request.player_id(), correlationId](const GrpcCallOutcome& outcome,
				const ::scene_manager::EnterSceneResponse* reply)
			{
				CompleteCorrelatedEnterScene(playerId, correlationId, outcome, reply);
			};
		}
		scene_manager::SendSceneManagerEnterScene(sceneManagerRegistry, sceneManagerEntity, request, std::move(done));
	}

	// [ExitPersist]、[ExitRelease] 与 [RelocateConfirm] 三行汇总(计数含义见 player_lifecycle.h 的 exit_persist_stats /
	// exit_release_stats / relocate_confirm_stats;改派待确认表的每一项计数都发生在某次退出之后,所以借退出链的这个
	// 定时器就够了)。与上面的 [TravelHandoff] 同款:第一次有玩家退出(或第一次发起 A2′)时在当前线程的
	// EventLoop 上挂 30s 定时器,回调不捕获任何对象、只读进程级原子计数(AGENTS §11.7 管的是绑了对象的回调,
	// 这里没有对象),各自有变化才打。挂在本文件而不是 RedisSystem 的快照定时器里:计数只属于本文件的退出链,
	// 改动也只落在退出链自己的文件里。
	// 三行的 key 与顺序各由下面一个 Visit… 给出,/metrics(WritePlayerExitMetrics)用同一个函数把 key 写成 event 标签,
	// 两个出口不会各写一份名单。
	constexpr double kExitPersistStatsIntervalSec = 30.0;

	// 汇总行的追加器:每项追加 " key=value"。
	auto AppendStatsTo(std::string &line)
	{
		return [&line](std::string_view key, uint64_t value)
		{
			line += ' ';
			line += key;
			line += '=';
			line += std::to_string(value);
		};
	}

	// [ExitPersist] 行的 key(计数含义见 player_lifecycle.h 的 exit_persist_stats)。
	template <typename Emit>
	void VisitExitPersistStats(const exit_persist_stats::Snapshot &stats, Emit &&emit)
	{
		emit("exit_superseded", stats.superseded);
		emit("exit_intent_missing", stats.intentMissing);
		emit("exit_resave", stats.resave);
		emit("exit_resave_capped", stats.resaveExhausted);
		emit("exit_exhausted_rekick", stats.exhaustedRekick);
		emit("exit_fastpath_deferred", stats.fastpathDeferred);
		emit("exit_client_msg_rejected", stats.clientMsgRejected);
		emit("exit_deposed_on_reentry", stats.deposedOnReentry);
		emit("exit_save_outran_lease", stats.saveOutranLease); // 2026-11-27 追加在行尾,原有 key 的位置不变
	}

	// [ExitRelease] 行:key=value 平铺,key 取自 exit_release_mark 的两张名表与固定项。
	template <typename Emit>
	void VisitExitReleaseStats(const exit_release_stats::Snapshot &stats, Emit &&emit)
	{
		for (std::size_t i = 0; i < stats.decisions.size(); ++i)
		{
			emit(exit_release_mark::kExitReleaseDecisionNames[i], stats.decisions[i]);
		}
		emit("written", stats.written);
		emit("epoch_moved", stats.epochMoved);
		emit("failed", stats.failed);
		for (std::size_t i = 0; i < stats.fenceConfirmResults.size(); ++i)
		{
			emit(exit_release_mark::kFenceConfirmResultNames[i], stats.fenceConfirmResults[i]);
		}
		emit("fence_confirm_failed", stats.fenceConfirmFailed);
		emit("fence_confirm_refused", stats.fenceConfirmRefused);
		// 2026-10-23 追加在行尾:A1′ 条件写返回 -2,原 H 已被轮换。2026-12-07 载入放弃补写(M7)退役,
		// inherit_rewrite* 六个 key 随之删除(exit_release_mark.h A2′ 一节)。
		emit("superseded", stats.superseded);
	}

	std::string FormatExitReleaseStats(const exit_release_stats::Snapshot &stats)
	{
		std::string line = "[ExitRelease]";
		VisitExitReleaseStats(stats, AppendStatsTo(line));
		return line;
	}

	// [RelocateConfirm] 行:key=value 平铺。数组项的 key 取自 relocate_confirm 的名表(push / credential 两组加前缀,
	// 免得与 outcomes 里的同名项混淆),其余是固定项。顺序与原文是给 runbook 按原文 grep 的,改了要同步 runbook。
	template <typename Emit>
	void VisitRelocateConfirmStats(const relocate_confirm_stats::Snapshot &stats, Emit &&emit)
	{
		for (std::size_t i = 0; i < stats.ticketDecisions.size(); ++i)
		{
			emit(relocate_confirm::kTicketDecisionNames[i], stats.ticketDecisions[i]);
		}
		emit("untracked_overflow", stats.untrackedOverflow);
		emit("cancelled_on_reentry", stats.cancelledOnReentry);
		emit("ticket_dropped_deposed", stats.ticketsDroppedDeposed);
		emit("reply_verified", stats.replyVerified);
		emit("reply_ignored", stats.replyIgnored);
		emit("transport_failed", stats.transportFailed);
		emit("not_sent", stats.notSent);
		emit("mark_write_timeout", stats.markWriteTimeout);
		emit("reply_timeout", stats.replyTimeout);
		emit("verify_deferred", stats.verifyDeferred);
		emit("settle_waits", stats.settleWaits);
		for (std::size_t i = 0; i < stats.outcomes.size(); ++i)
		{
			emit(relocate_confirm::kOutcomeNames[i], stats.outcomes[i]);
		}
		for (std::size_t i = 0; i < stats.push.size(); ++i)
		{
			emit(std::string("push_") + relocate_confirm::kGatePushResultNames[i], stats.push[i]);
		}
		for (std::size_t i = 0; i < stats.credentialActions.size(); ++i)
		{
			emit(std::string("credential_") + relocate_confirm::kCredentialActionNames[i], stats.credentialActions[i]);
		}
		emit("credential_written", stats.credentialWritten);
		emit("credential_epoch_moved", stats.credentialEpochMoved);
		emit("credential_failed", stats.credentialFailed);
		emit("credential_superseded", stats.credentialSuperseded); // 2026-10-23 追加在行尾
		emit("hosted_resent", stats.hostedResent);				  // 2026-11-12 追加在行尾
	}

	std::string FormatRelocateConfirmStats(const relocate_confirm_stats::Snapshot &stats)
	{
		std::string line = "[RelocateConfirm]";
		VisitRelocateConfirmStats(stats, AppendStatsTo(line));
		return line;
	}

	void EnsureExitStatsTimer()
	{
		static thread_local bool armed = false;
		if (armed)
		{
			return;
		}
		auto *loop = muduo::net::EventLoop::getEventLoopOfCurrentThread();
		if (loop == nullptr)
		{
			return; // 单测 / 无 loop 的宿主:不打汇总行,计数本身照常累加
		}
		armed = true;
		loop->runEvery(kExitPersistStatsIntervalSec,
					   [lastLogged = exit_persist_stats::Snapshot{}, lastRelease = exit_release_stats::Snapshot{},
						lastRelocate = relocate_confirm_stats::Snapshot{}]() mutable
		{
			const auto release = exit_release_stats::Read();
			if (!(release == lastRelease))
			{
				lastRelease = release;
				LOG_INFO << FormatExitReleaseStats(release);
			}
			// [RelocateConfirm] 必须排在下面 [ExitPersist] 的"无变化就 return"之前:三行各看各的变化。
			const auto relocate = relocate_confirm_stats::Read();
			if (!(relocate == lastRelocate))
			{
				lastRelocate = relocate;
				LOG_INFO << FormatRelocateConfirmStats(relocate);
			}
			const auto stats = exit_persist_stats::Read();
			if (stats == lastLogged)
			{
				return;
			}
			lastLogged = stats;
			std::string line = "[ExitPersist]";
			VisitExitPersistStats(stats, AppendStatsTo(line));
			LOG_INFO << line;
		});
	}

	// handoff 标记的待撤回表(契约见 handoff_mark_withdraw.h)。只在 scene 逻辑线程上读写:
	// 登记(WithdrawHandoffMark)、Redis 回调销账、RedisSystem 的 1s 定时器重试,
	// 都跑在同一个 EventLoop 上,不需要锁。
	thread_local handoff_mark_withdraw::Queue tlsHandoffWithdrawQueue;

	// 发一次条件撤回。条目此刻必须已在 tlsHandoffWithdrawQueue 里:本函数只负责"发",销账只在拿到
	// 整数应答的回调里做,其余任何情形(没连上 / 命令没发出去 / 空应答 / ERROR 应答)条目都原样留在
	// 表里等下一轮重试。
	//
	// 不能只判 connected():hiredis 在连接断开时用空 reply 逐个回调挂起命令,那段时间 REDIS_CONNECTED
	// 标志还没清、connected() 仍为真,而 redisvAsyncCommand 已因 DISCONNECTING / FREEING 返回 ERR ——
	// 退出流程恰恰可能就跑在那样一个回调里。玩家域句柄的 connected() 还要更弱:只说明至少一个节点连着,这条命令所在的
	// slot 不一定可用。所以 command() 的返回值必须一并检查。
	//
	// withdraw_deferred 是趋势类计数,不是"未撤回的条数":同一条目可能先发送失败、重试后应答又失败,
	// 各计一次。回调只按值捕获 id、标记原文与"是否首发",不绑对象、不持连接(AGENTS §11.7)。
	//
	// 日志分级:Redis 不通时每个条目每 5s 重试一次、直到确认为止(没有截止,也不会被放弃或淘汰),逐次打 ERROR 会把
	// 故障期日志淹掉(每条每分钟 12 行)。ERROR 只留给首发失败(此刻起该玩家被拦);后续重试的失败降为 DEBUG,
	// 趋势看 withdraw_deferred,每轮重试另有一条 WARN 汇总(带积压条数 pending)。
	// 脚本串作为一个 %s 参数传入是安全的:hiredis 的格式化只按**格式串**里的空格切参数,%s 代入的
	// 内容整体算一个参数;key / 标记原文只含数字与冒号。
	//
	// 三份资格原件在登记处(WithdrawHandoffMark)校验过,这里不再校验;万一写坏,脚本按同一口径(handoff_sql_barrier.h
	// 的 fence())以 ERROR 应答拒掉,首发有 ERROR 日志。原先这里解析不过就直接 return:条目留在表里,却既不发命令
	// 也不留任何日志和计数。
	void SendHandoffWithdraw(const handoff_mark_withdraw::Entry &entry, const char *site)
	{
		const Guid playerId = entry.playerId;
		const bool firstAttempt = entry.attempts <= 1; // CollectDue 取走时已加一:1 = 首发
		const char *deferredReason = nullptr;
		if (!tlsPlayerRedis.connected())
		{
			deferredReason = "redis_unavailable";
		}
		else
		{
			const std::string key = player_ownership::HandoffRedisKey(playerId);
			const int ret = tlsPlayerRedis.command(
				[playerId, firstAttempt, markValue = entry.markValue, holderFence = entry.holderFence](hiredis::Hiredis *, redisReply *reply)
				{
					if (reply != nullptr && reply->type == REDIS_REPLY_INTEGER && (reply->integer == 0 || reply->integer == 1))
					{
						// 撤销脚本确实在 Redis 上执行过了(handoff_sql_barrier::kRevokeFenceLua):1 = 资格已写成本条的 R,
						// 标记还是本次的毫秒戳就一并删掉;0 = 旧资格已被更新世代取代、不可再写。两种都可以销账。
						tlsHandoffWithdrawQueue.Confirm(playerId, markValue, holderFence);
						if (reply->integer == 1)
						{
							LOG_INFO << "[ZoneTravel][WithdrawMark] withdrawn player=" << playerId
									 << " mark=" << markValue;
						}
						else
						{
							LOG_DEBUG << "[ZoneTravel][WithdrawMark] nothing to withdraw player=" << playerId
									  << " mark=" << markValue << " (mark absent or replaced)";
						}
						return;
					}
					// 空应答 = 连接在应答前断了,结果未知;ERROR 应答 = Redis 明确没执行(脚本被拒 / 只读副本 /
					// 正在加载数据集)。都不销账,等下一轮重试。
					const char *reason = reply == nullptr ? "reply_lost" : "reply_error";
					const std::string err =
						reply != nullptr && reply->str != nullptr ? std::string(" err=") + reply->str : std::string();
					if (firstAttempt)
					{
						LOG_ERROR << "[ZoneTravel][WithdrawMark] deferred player=" << playerId << " mark=" << markValue
								  << " reason=" << reason << err;
					}
					else
					{
						LOG_DEBUG << "[ZoneTravel][WithdrawMark] retry deferred player=" << playerId
								  << " mark=" << markValue << " reason=" << reason << err;
					}
					travel_handoff_stats::Inc(travel_handoff_stats::Get().withdrawDeferred);
				},
				"EVAL %s 3 %s %s %s %b %b %b %b", handoff_sql_barrier::kRevokeFenceLua.c_str(),
                player_ownership::OwnerEpochRedisKey(playerId).c_str(),
                player_ownership::HandoffFenceRedisKey(playerId).c_str(), key.c_str(),
                entry.holderFence.data(), entry.holderFence.size(), entry.publishedFence.data(), entry.publishedFence.size(),
                entry.revokedFence.data(), entry.revokedFence.size(),
                entry.markValue.substr(entry.markValue.find(':') + 1).data(), entry.markValue.substr(entry.markValue.find(':') + 1).size());
			if (ret != REDIS_OK)
			{
				deferredReason = "dispatch_failed"; // 命令没发出去,回调不会来
			}
		}
		if (deferredReason == nullptr)
		{
			return;
		}
		if (firstAttempt)
		{
			LOG_ERROR << "[ZoneTravel][WithdrawMark] deferred player=" << playerId << " mark=" << entry.markValue
					  << " site=" << site << " reason=" << deferredReason
					  << " pending=" << tlsHandoffWithdrawQueue.size()
					  << "; scene change stays refused for this player until the withdrawal is confirmed";
		}
		else
		{
			LOG_DEBUG << "[ZoneTravel][WithdrawMark] retry deferred player=" << playerId
					  << " mark=" << entry.markValue << " site=" << site << " reason=" << deferredReason
					  << " attempts=" << entry.attempts;
		}
		travel_handoff_stats::Inc(travel_handoff_stats::Get().withdrawDeferred);
	}

	// 把到期该重试的条目逐条发出去。到期只看条目自己的重试时刻:原来重连时用的 force(忽略重试
	// 间隔)已删,负责人 2026-11-05 定「重连成功不做业务逻辑」(infra-reconnect-overview.md R14)。
	// 从不放弃、从不丢条目:标记 TTL 到期不能证明撤销已生效,条目只靠 Redis 的整数应答销账(handoff_mark_withdraw.h)。
	void FlushDueHandoffWithdrawals(const char *site)
	{
		if (tlsHandoffWithdrawQueue.size() == 0)
		{
			return;
		}
		const auto due = tlsHandoffWithdrawQueue.CollectDue(handoff_mark_withdraw::Clock::now());
		std::size_t retried = 0;
		for (const auto &entry : due)
		{
			if (entry.attempts > 1)
			{
				++retried;
			}
			SendHandoffWithdraw(entry, site);
		}
		if (retried > 0)
		{
			// 逐条的重试失败只打 DEBUG(见 SendHandoffWithdraw),这里每轮汇总一条,让故障期仍看得见积压。
			LOG_WARN << "[ZoneTravel][WithdrawMark] retried " << retried << " unconfirmed withdrawal(s) site=" << site
					 << " pending=" << tlsHandoffWithdrawQueue.size();
		}
	}

	// 存盘要写的那份 PlayerAllData:统一入口 player_persist::MarshalPlayerForPersist 拼装全部字段、补两张子表的
	// player_id,并盖持久 schema 世代(docs/design/mixed-version-persist-field-protection.md §4.2)。
	// SavePlayerImpl 与退出分支的收敛比对共用,保证"比的"与"写的"是同一个形状;盖戳在快路径比较之前完成。
	// 不打压测探针:探针只在真正写盘的路径上打(见 SavePlayerImpl)。
	// 也不写存盘元数据(db-write-fencing-mysql.md §7.2、§7.3):last_save_seq 由 SavePlayerImpl 在快路径判定之后
	// 才发号写入(快路径比较时两侧都不带它);代次和序号在 player_store 的写权行上。
	// 返回 false = 持久化组件缺失(marshal 已打 ERROR 写明缺哪个),不得写盘或用于收敛判定。
	bool MarshalPlayerForSave(entt::entity player, Guid playerId, PlayerAllData &out)
	{
		return player_persist::MarshalPlayerForPersist(player, playerId, out);
	}

	// 为一次确定要写的存盘发 save_seq(db-write-fencing-mysql.md §7.2)。进程级发号器 Next;该玩家挂着个人下限
	// (PlayerSaveSeqFloorComp,加载时种子超界才有)时再取 max(进程 Next, 个人下限 + 1),并把个人下限推进到发出的值。
	// 饱和(进程水位或个人下限到了 UINT64_MAX)返回 nullopt:调用方拒绝本次存盘,不回绕。
	// 只在 SavePlayerImpl 的快路径之后调:被快路径跳过的存盘不消耗序号。个人下限只经 try_get 读写,这里不创建它
	// (创建入口见 PlayerSaveSeqFloorComp 的说明)。实体已经没了时查不到下限,只用进程发号器。
	std::optional<uint64_t> IssueSaveSeq(entt::entity player, Guid playerId)
	{
		const auto processSeq = tlsIdGeneratorManager.saveSeq.Next(TimeSystem::NowMillisecondsUTC());
		if (!processSeq)
		{
			save_seq_stats::Inc(save_seq_stats::Counter::kExhausted);
			LOG_ERROR << "[SaveSeq] process allocator saturated at UINT64_MAX; refusing save of player " << playerId
					  << " without wrapping (metric=exhausted)";
			return std::nullopt;
		}
		auto *personalFloor = tlsEcs.actorRegistry.try_get<PlayerSaveSeqFloorComp>(player);
		if (personalFloor == nullptr)
		{
			return processSeq;
		}
		const auto issued = save_seq::ApplyPersonalFloor(*processSeq, personalFloor->floor);
		if (!issued)
		{
			save_seq_stats::Inc(save_seq_stats::Counter::kExhausted);
			LOG_ERROR << "[SaveSeq] personal save_seq floor of player " << playerId
					  << " is UINT64_MAX; refusing save without wrapping (metric=exhausted)";
			return std::nullopt;
		}
		personalFloor->floor = *issued;
		save_seq_stats::Inc(save_seq_stats::Counter::kPersonalFloorIssued);
		return issued;
	}

	// 该玩家还有没有未落定的存盘(在途或排队)。
	bool HasUnsettledPlayerSave(Guid playerId)
	{
		return PlayerLifecycleSystem::PlayerStore().HasUnsettled(playerId);
	}

	// 新路径:认领已经播种,这次载入却放弃了,本节点不再持有这名玩家。写权行还停在「本次代次、本实例、released=0」,
	// 先发一笔空行释放,落定后由 onSettled 回收状态;不用发的(没认领成功过、上一笔就是释放等)照旧直接回收
	// (docs/design/player-save-direct-commit.md §5.4、§9 第 8 条第一款)。
	// 待入场条目还在说明载入还在往下走(暂存等 A2′ 应答),实体在就是持有者,都不动。认领还没结束也不动:
	// 它结束时(成功、被拒、放弃)都经 HandlePlayerStoreClaimed 再走到这里。
	// 交易封存的角色也发(不同于会话结束凭证):这笔释放不带数据行;RoleAdmissionSystem::Tick 等它落定才发排空确认,
	// 冻结证据读到的就是释放之后的行;确认带的存盘下限只是下界,不记这一笔也不会放过缺数据的证据。
	void ForgetPlayerStoreIfNotHeld(Guid playerId)
	{
		if (tlsEcs.playerList.count(playerId) != 0 || tlsPendingEnterMap.count(playerId) != 0)
		{
			return;
		}
		auto &store = PlayerLifecycleSystem::PlayerStore();
		if (store.HasPendingClaim(playerId))
		{
			return;
		}
		if (!store.ReleaseUnusedClaim(playerId, persist_schema::kPersistSchemaGen))
		{
			store.Forget(playerId);
		}
	}

	// 这次交接已冻结了多久(单调时钟)。冻结上限扫描与两个晚发闸都只经这里取冻结时长。
	// frozenAtSteady 没打点(缺省值 = 时钟纪元,某条挂交接组件的路径漏写了它):就地补记为 now、计 freeze_unstamped、
	// 打 ERROR,返回 0 —— 不当作到期。偏安全的一侧:漏打点只会让处置最多晚 kFreezeCap,不会下一拍就被销毁 / 拦下。
	// now 早于起点(调用方传入的时刻比打点早,只可能出现在单测注入时间时)按 0 计,不返回负值。
	travel_freeze_cap::Clock::duration ElapsedSinceFreeze(PlayerTravelHandoffComp &travel, Guid playerId,
														  travel_freeze_cap::Clock::time_point now)
	{
		if (travel.frozenAtSteady == travel_freeze_cap::Clock::time_point{})
		{
			travel.frozenAtSteady = now;
			travel_handoff_stats::Inc(travel_handoff_stats::Get().freezeUnstamped);
			LOG_ERROR << "[ZoneTravel][FreezeCap] handoff of player " << playerId
					  << " has no monotonic freeze stamp; stamping it now (metric=freeze_unstamped)";
			return travel_freeze_cap::Clock::duration::zero();
		}
		return now >= travel.frozenAtSteady ? now - travel.frozenAtSteady : travel_freeze_cap::Clock::duration::zero();
	}

	// 核实归属或随后的恢复没有结果(Redis 未连接 / 命令没发出 / 空应答或 ERROR):保持冻结,记下还欠一次核实,
	// 由 1s 冻结扫描重做(PlayerLifecycleSystem::EnforceTravelFreezeCaps)。
	void DeferTravelVerify(PlayerTravelHandoffComp &travel, const std::string &reason)
	{
		travel_handoff_stats::Inc(travel_handoff_stats::Get().verifyDeferred);
		travel.verifyRetryReason = reason;
	}

	// 该玩家的 gate 会话是否还活着:会话快照在、gate_session_id 有效、且 SessionMap 仍把它映射到本玩家
	// (与 player_team.cpp HasLiveSession 同一判法)。StartTravelHandoff 的发起校验与 ConcludeHandoffAfterMarkSent
	// 的"要不要踢线"共用这一把尺子:断线宽限期内的实体拿旧会话去请求会改写离线玩家的 location,
	// 往已被取代 / 已解绑的会话发 34 则可能踢掉别人。
	bool HasLiveGateSession(entt::entity player, Guid playerId)
	{
		const auto *session = tlsEcs.actorRegistry.try_get<PlayerSessionSnapshotComp>(player);
		if (session == nullptr || session->gate_session_id() == 0 || session->gate_session_id() == kInvalidSessionId)
		{
			return false;
		}
		const auto sessionIt = SessionMap().find(session->gate_session_id());
		return sessionIt != SessionMap().end() && sessionIt->second == playerId;
	}
} // namespace

bool player_exit::IsPersistedPayloadCurrent(const PlayerAllData &landed, const PlayerAllData &current)
{
	// 和存盘判脏同一把尺子:按行投影、确定性序列化,逐行比字节(PlayerStoreClient::DirtyKinds)。
	// last_save_seq 这类不进任何行的字段自然不参与;探针要先剔掉,理由见头文件。
	PlayerAllData landedStripped = landed;
	PlayerAllData currentStripped = current;
	player_store_rows::KindBytes landedRows;
	player_store_rows::KindBytes currentRows;
	for (auto [payload, rows] : {std::pair{&landedStripped, &landedRows}, std::pair{&currentStripped, &currentRows}})
	{
		payload->mutable_player_database_data()->clear_stress_test_probe();
		std::string error;
		if (!player_store_rows::ProjectPlayer(*payload->mutable_player_database_data(), *rows, error))
		{
			// 投影不了就说不清盘上是不是这一份。按不收敛处理:不销毁实体,重存那一笔会因同样的原因被拒,走拒存收尾。
			LOG_ERROR << "[PlayerExit] cannot project payload of player " << current.player_database_data().player_id()
					  << " for the convergence check: " << error;
			return false;
		}
	}
	return landedRows == currentRows;
}

namespace
{
	// ── 断线释放标记(A1′)与载入时核对交接资格(A2′)的粘合代码 ─────────────────────────
	// 判定、Lua 与结果枚举见 exit_release_mark.h;设计见 cross-zone-scene-travel.md §12.6.3 第二步 / 第三步。
	// 全部只在 scene 逻辑线程上跑(FinishExitAfterPersist、PlayerEnterGameNode、HandlePlayerAsyncLoaded、Redis 回调、
	// RedisSystem 的 1s 定时器同一个 EventLoop),不需要锁。
	// Redis 回调一律只按值捕获 id / 代际 / 标记原文,不绑对象、不持连接(AGENTS §11.7)。

	// 本节点身份探针(M3),由节点入口经 PlayerLifecycleSystem::SetNodeIdentityProbe 注入。
	thread_local std::function<bool()> tlsNodeIdentityProbe;

	// A2′ 载入生命周期号的发号器(节点内单调,0 保留给"未分配")。
	thread_local uint64_t tlsFenceConfirmLifecycleSeq = 0;

	bool ReadSwitchOnce(const char *envName, bool defaultValue)
	{
		const char *raw = std::getenv(envName);
		const bool value = exit_release_mark::ParseSwitch(raw, defaultValue);
		LOG_INFO << "[ExitRelease] " << envName << "=" << (raw != nullptr ? raw : "<unset>") << " -> "
				 << (value ? "on" : "off");
		return value;
	}

	// A1′ 总开关(M14),默认开;进程内第一次用到时读一次环境变量。回滚步骤见 exit_release_mark::kEnvExitReleaseMark。
	bool IsExitReleaseMarkEnabled()
	{
		static const bool enabled = ReadSwitchOnce(exit_release_mark::kEnvExitReleaseMark, true);
		return enabled;
	}

	// dev 旁路开关(M6),默认关;必须与 scene_manager 的 AllowUnsafeCrossNodeHandoff 同步打开。
	bool IsDevUnsafeCrossNodeHandoff()
	{
		static const bool enabled = ReadSwitchOnce(exit_release_mark::kEnvDevUnsafeCrossNode, false);
		return enabled;
	}

	// 本节点身份当前是否确认有效(M3):疏散中一律无效;其余看节点入口注入的探针(etcd 租约未推定过期)。
	// 没注入 = 不确认(fail-closed)。
	bool IsNodeIdentityConfirmed()
	{
		if (tlsEmergencyRelocating)
		{
			return false;
		}
		return tlsNodeIdentityProbe && tlsNodeIdentityProbe();
	}

	exit_release_mark::ReplyShape ToReplyShape(const redisReply *reply)
	{
		if (reply == nullptr)
		{
			return exit_release_mark::ReplyShape::kNone;
		}
		switch (reply->type)
		{
		case REDIS_REPLY_INTEGER:
			return exit_release_mark::ReplyShape::kInteger;
		case REDIS_REPLY_ERROR:
			return exit_release_mark::ReplyShape::kError;
		default:
			return exit_release_mark::ReplyShape::kOther;
		}
	}

	int64_t ReplyInteger(const redisReply *reply)
	{
		return reply != nullptr && reply->type == REDIS_REPLY_INTEGER ? static_cast<int64_t>(reply->integer) : 0;
	}

	// 失败应答的排障后缀:空应答 → reason=reply_lost;ERROR → reason=reply_error err=…;其余为空串。
	std::string ReplyFailureSuffix(const redisReply *reply)
	{
		if (reply == nullptr)
		{
			return " reason=reply_lost";
		}
		if (reply->type == REDIS_REPLY_INTEGER)
		{
			return std::string();
		}
		std::string suffix = " reason=reply_error";
		if (reply->type == REDIS_REPLY_ERROR && reply->str != nullptr)
		{
			suffix += " err=";
			suffix += reply->str;
		}
		return suffix;
	}

	// 计数归实际 Redis 命令。协程本地停止后，已接纳的命令仍由原回包归还计数。
	template<class Done, class... Args>
	bool SubmitCountedPlayerRedis(std::size_t& inFlight, Done done, const char* format, Args&&... args)
	{
		++inFlight;
		const int ret = tlsPlayerRedis.command(
			[&inFlight, done = std::move(done)](hiredis::Hiredis*, redisReply* reply)
			{
				--inFlight;
				done(reply);
			},
			format, std::forward<Args>(args)...);
		if (ret == REDIS_OK) return true;
		--inFlight;
		return false;
	}

	// 条件写标记的三个来源:A1′ 退出收尾,改派踢线前的凭证兜底补写(待确认表核实出"没变"、
	// 而 Redis 里已没有同代标记时,见 relocate_confirm::DecideCredential),会话结束释放时本节点完全不持有的凭证补写
	// (release_fence::DecideSessionEndedCredential,docs/design/location-release-binding.md §3.3)。
	// 原来的第四个来源 A2′ 载入放弃补写(M7)2026-12-07 退役(exit_release_mark.h A2′ 一节)。
	// 前两种消费调用方缓存的原 H;最后一种本节点完全不持有、没有缓存的原资格,消费的是 HGET 观察到并在回调里核对过的
	// 本进程实例 E 代资格原件(SendSessionEndedCredential,2026-10-23)。
	// 决定计到哪组计数、日志里写哪个 site、用哪段 Lua。
	enum class MarkWriteSite : uint8_t
	{
		kExitRelease,
		kRelocateRefresh,
		kSessionEndedCredential,

		kCount
	};
	constexpr const char *kMarkWriteSiteNames[] = {
		"exit_release",
		"relocate_refresh",
		"session_ended_credential",
	};
	static_assert(std::size(kMarkWriteSiteNames) == static_cast<std::size_t>(MarkWriteSite::kCount),
				  "kMarkWriteSiteNames 必须与 MarkWriteSite 一一对应");

	constexpr const char *MarkWriteSiteName(MarkWriteSite site)
	{
		const auto index = static_cast<std::size_t>(site);
		return index < std::size(kMarkWriteSiteNames) ? kMarkWriteSiteNames[index] : "?";
	}

	// 按 site 把一次条件写的结果计到各自那一组上。必须按 site 分路,不能再用"是不是 A2′ 补写"的二分:
	// 改派的凭证补写会被算进 A1′ 的 written / epoch_moved / failed,[ExitRelease] 行的 attempted 就对不上账了。
	void CountMarkWrite(MarkWriteSite site, exit_release_mark::MarkWriteResult result)
	{
		using Result = exit_release_mark::MarkWriteResult;
		auto &stats = exit_release_stats::Get();
		auto &relocateStats = relocate_confirm_stats::Get();
		// 每个 site 的四个去向:写成 / owner_epoch 已变没写 / 原资格已被轮换没写 / 失败。
		std::atomic<uint64_t> *written = nullptr;
		std::atomic<uint64_t> *epochMoved = nullptr;
		std::atomic<uint64_t> *superseded = nullptr;
		std::atomic<uint64_t> *failed = nullptr;
		switch (site)
		{
		case MarkWriteSite::kExitRelease:
			written = &stats.written;
			epochMoved = &stats.epochMoved;
			superseded = &stats.superseded;
			failed = &stats.failed;
			break;
		case MarkWriteSite::kRelocateRefresh:
			written = &relocateStats.credentialWritten;
			epochMoved = &relocateStats.credentialEpochMoved;
			superseded = &relocateStats.credentialSuperseded;
			failed = &relocateStats.credentialFailed;
			break;
		case MarkWriteSite::kSessionEndedCredential:
		{
			auto &releaseStats = release_fence_stats::Get();
			written = &releaseStats.credentialWritten;
			epochMoved = &releaseStats.credentialEpochMoved;
			superseded = &releaseStats.credentialSuperseded;
			failed = &releaseStats.credentialFailed;
			break;
		}
		case MarkWriteSite::kCount:
			break;
		}
		if (written == nullptr)
		{
			// 越界的 site 只可能是调用方传错:不计到任何一组上(计错组比不计更误导),留一条 ERROR。
			LOG_ERROR << "[ExitRelease] CountMarkWrite called with an unknown site "
					  << static_cast<uint32_t>(site) << "; result not counted";
			return;
		}
		switch (result)
		{
		case Result::kWritten:
			written->fetch_add(1, std::memory_order_relaxed);
			break;
		case Result::kEpochMoved:
			epochMoved->fetch_add(1, std::memory_order_relaxed);
			break;
		case Result::kSuperseded:
			superseded->fetch_add(1, std::memory_order_relaxed);
			break;
		default:
			failed->fetch_add(1, std::memory_order_relaxed);
			break;
		}
	}

	// 条件写 player:{id}:handoff "E:now_ms":把调用方给的原资格 CAS 到本轮 F 并写标记,owner_epoch 仍等于 E 才写。
	// A1′、改派踢线前的凭证补写(MarkWriteSite::kRelocateRefresh)消费缓存的原 H(handoff_sql_barrier::kReleaseMarkLua);
	// 会话结束凭证消费 SendSessionEndedCredential 观察并核对过的原件(kCredentialMarkLua,H / F / R 皆可)。
	// 走 tlsPlayerRedis。"排在退出存盘之后"来自回调链的因果:退出存盘的落地回调到了才调到这里,不靠连接 FIFO。
	// 防迟到也**不靠** FIFO(r2-lc#2):存活探测摘掉旧连接后,这条 EVAL 可能仍在内核重传、晚于新连接上的同节点重载登记
	// 才执行。脚本只认调用方给的原件,新登记 / 撤销 / 发布已换掉 handoff_fence 时返回 -2、一个字节都不写。
	// **一律不重试**(R7):写不成的后果只是这一次重登可能回 18、下一次重试放行;重试会把"这一刻已落盘"的
	// 凭证推迟到一个不再成立的时刻。在途计数:发出前 +1,回调或派发失败时 -1(R6)。
	void SendConditionalMarkWrite(Guid playerId, uint64_t epoch, MarkWriteSite site, const std::string& holderFence)
	{
        const bool observedQualification = site == MarkWriteSite::kSessionEndedCredential;
        const auto original = handoff_sql_barrier::ParseFence(holderFence);
        const auto published = handoff_sql_barrier::RotateFence(holderFence, handoff_sql_barrier::FenceState::kFrozen);
        if (!original || !published || original->ownerEpoch != epoch
            || (!observedQualification && original->state != handoff_sql_barrier::FenceState::kHeld)) {
            CountMarkWrite(site, exit_release_mark::MarkWriteResult::kFailed);
            LOG_WARN << "[ExitRelease] mark write refused player=" << playerId << " site=" << MarkWriteSiteName(site)
                     << " owner_epoch=" << epoch << ": no usable original holder qualification (not retried)";
            return;
        }
        const std::string& script = observedQualification ? handoff_sql_barrier::kCredentialMarkLua
                                                           : handoff_sql_barrier::kReleaseMarkLua;

		const std::string markValue = player_ownership::HandoffRedisValue(epoch, TimeSystem::NowMillisecondsUTC());
		if (!tlsPlayerRedis.connected())
		{
			CountMarkWrite(site, exit_release_mark::MarkWriteResult::kFailed);
			LOG_WARN << "[ExitRelease] mark write failed player=" << playerId << " mark=" << markValue
					 << " site=" << MarkWriteSiteName(site) << " reason=redis_unavailable (not retried)";
			return;
		}
		const std::string ownerEpochKey = player_ownership::OwnerEpochRedisKey(playerId);
		const std::string handoffKey = player_ownership::HandoffRedisKey(playerId);
		const std::string epochText = std::to_string(epoch);
		++tlsExitReleaseMarksInFlight;
		// 脚本串作为一个 %s 参数传入是安全的:hiredis 只按**格式串**里的空格切参数(同 SendHandoffWithdraw)。
		const int ret = tlsPlayerRedis.command(
			[playerId, markValue, site](hiredis::Hiredis *, redisReply *reply)
			{
				if (tlsExitReleaseMarksInFlight > 0)
				{
					--tlsExitReleaseMarksInFlight;
				}
				const auto result =
					exit_release_mark::ClassifyMarkWriteReply(ToReplyShape(reply), ReplyInteger(reply));
				CountMarkWrite(site, result);
				switch (result)
				{
				case exit_release_mark::MarkWriteResult::kWritten:
					LOG_INFO << "[ExitRelease] mark written player=" << playerId << " mark=" << markValue
							 << " site=" << MarkWriteSiteName(site);
					break;
				case exit_release_mark::MarkWriteResult::kEpochMoved:
					LOG_INFO << "[ExitRelease] mark not written player=" << playerId << " mark=" << markValue
							 << " site=" << MarkWriteSiteName(site) << ": owner_epoch moved on";
					break;
				case exit_release_mark::MarkWriteResult::kSuperseded:
					LOG_INFO << "[ExitRelease] mark not written player=" << playerId << " mark=" << markValue
							 << " site=" << MarkWriteSiteName(site)
							 << ": holder qualification superseded (handoff_fence rotated by a newer registration / revoke / publish)";
					break;
				default:
					LOG_WARN << "[ExitRelease] mark write failed player=" << playerId << " mark=" << markValue
							 << " site=" << MarkWriteSiteName(site) << ReplyFailureSuffix(reply) << " (not retried)";
					break;
				}
			},
			"EVAL %s 3 %s %s %s %s %s %d %b %b", script.c_str(), ownerEpochKey.c_str(),
            player_ownership::HandoffFenceRedisKey(playerId).c_str(), handoffKey.c_str(), epochText.c_str(),
            markValue.c_str(), player_ownership::kHandoffMarkTtlSec,
            holderFence.data(), holderFence.size(), published->data(), published->size());
		if (ret != REDIS_OK)
		{
			// 命令没发出去,回调不会来:自己把计数还回去。
			if (tlsExitReleaseMarksInFlight > 0)
			{
				--tlsExitReleaseMarksInFlight;
			}
			CountMarkWrite(site, exit_release_mark::MarkWriteResult::kFailed);
			LOG_WARN << "[ExitRelease] mark write failed player=" << playerId << " mark=" << markValue
					 << " site=" << MarkWriteSiteName(site) << " reason=dispatch_failed (not retried)";
		}
	}

	// 会话结束凭证判定的输入。HandleSessionEndedRelease 判一次;SendSessionEndedCredential 的读回调里再判一次(读到的
	// 原件可能正是本节点一条刚开始的持有写下的 H,那一刻它一定还在下面某张表里)。localHolderPossible 偏保守:
	// 任何一项本地内存态都算"可能持有",由那条流程自己收尾;误判只让这一次凭证不写。
	release_fence::SessionEndedFacts CollectSessionEndedFacts(Guid playerId, uint64_t expectedOwnerEpoch)
	{
		release_fence::SessionEndedFacts facts;
		facts.expectedOwnerEpoch = expectedOwnerEpoch;
		// playerList 里留着无效句柄也算(表不一致,不发证);在途载入与改派待确认条目由各自的流程收尾;登记在途时
		// handoff_fence 上可能已是它刚写的 H;有未落地的存盘时盘上还不是终态。
		facts.localHolderPossible = tlsEcs.playerList.count(playerId) != 0 || tlsPendingEnterMap.count(playerId) != 0 ||
									tlsRelocateConfirms.FindPlayer(playerId) != nullptr ||
									RoleAdmissionSystem::HasAdmissionInFlight(playerId) || HasUnsettledPlayerSave(playerId);
		facts.markFeatureEnabled = IsExitReleaseMarkEnabled();
		facts.devUnsafeCrossNode = IsDevUnsafeCrossNodeHandoff();
		facts.identityConfirmed = IsNodeIdentityConfirmed();
		return facts;
	}

	struct CredentialQualificationReply
	{
		bool accepted = false;
		bool isString = false;
		bool isNil = false;
		std::string fence;
		std::string failure;
	};

	// 日志只写代次、状态和实例是否相符。资格原件只交给最后一步 CAS。
	bool CheckSessionEndedQualification(Guid playerId, uint64_t expectedOwnerEpoch,
										const CredentialQualificationReply& reply)
	{
		using release_fence::CredentialQualification;
		const auto recheck =
			release_fence::DecideSessionEndedCredential(CollectSessionEndedFacts(playerId, expectedOwnerEpoch));

		release_fence::CredentialQualificationFacts facts;
		facts.replyUsable = reply.isString || reply.isNil;
		facts.stillWritable = recheck == release_fence::SessionEndedCredential::kWrite;
		facts.fencePresent = reply.isString;
		const auto fence = reply.isString ? handoff_sql_barrier::ParseFence(reply.fence) : std::nullopt;
		facts.fenceParsed = fence.has_value();
		const std::string localInstance = RoleAdmissionSystem::LocalInstanceId();
		if (fence)
		{
			facts.fenceMatchesExpectedEpoch = fence->ownerEpoch == expectedOwnerEpoch;
			facts.fenceOwnedByThisInstance = !localInstance.empty() && fence->sceneInstance == localInstance;
		}
		const auto qualification = release_fence::DecideCredentialQualification(facts);
		release_fence_stats::IncCredentialQualification(qualification);

		const char *const stateName = !fence ? "none"
									  : fence->state == handoff_sql_barrier::FenceState::kHeld   ? "H"
									  : fence->state == handoff_sql_barrier::FenceState::kFrozen ? "F"
																								 : "R";
		const std::string detail = " player=" + std::to_string(playerId) + " owner_epoch=" + std::to_string(expectedOwnerEpoch) +
								   " fence_epoch=" + (fence ? std::to_string(fence->ownerEpoch) : std::string("none")) +
								   " fence_state=" + stateName +
								   " fence_this_instance=" + (facts.fenceOwnedByThisInstance ? "1" : "0") +
								   " qualification=" + release_fence::CredentialQualificationName(qualification);
		switch (qualification)
		{
		case CredentialQualification::kQualified:
			LOG_INFO << "[ReleaseFence] session-ended credential:" << detail << "; writing the credential mark";
			return true;
		case CredentialQualification::kReadFailed:
			LOG_WARN << "[ReleaseFence] session-ended credential:" << detail << reply.failure
					 << "; not writing (not retried, the next release request reads again)";
			return false;
		case CredentialQualification::kHolderAppeared:
			LOG_INFO << "[ReleaseFence] session-ended credential:" << detail
					 << " recheck=" << release_fence::SessionEndedCredentialName(recheck)
					 << "; this node may hold the player again, leaving the release to that flow";
			return false;
		case CredentialQualification::kNoQualification:
			LOG_WARN << "[ReleaseFence] session-ended credential:" << detail
					 << "; no qualification of this instance for this owner_epoch, not writing"
					 << " (metric=credential_qualification_no_qualification)";
			return false;
		case CredentialQualification::kMalformed:
			LOG_ERROR << "[ReleaseFence] session-ended credential:" << detail
					  << "; handoff_fence is malformed, not writing (metric=credential_qualification_malformed)";
			return false;
		case CredentialQualification::kCount:
			break;
		}
		LOG_ERROR << "[ReleaseFence] session-ended credential:" << detail << "; unexpected qualification, not writing";
		return false;
	}

	struct DetachedReleaseReply
	{
		bool ok = false;
		playerstore::SavePlayerResult result = playerstore::SAVE_PLAYER_RESULT_UNSPECIFIED;
	};

	// 读资格、复核本地持有、空行释放、条件写凭证。在排空时继续完成，未知结果不重试。
	loop_async::Task<void> WriteSessionEndedCredentialAsync(Guid playerId, uint64_t expectedOwnerEpoch)
	{
		auto& loop = *muduo::net::EventLoop::getEventLoopOfCurrentThread();
		const std::string handoffFenceKey = player_ownership::HandoffFenceRedisKey(playerId);
		const auto qualification = co_await loop_async::AwaitCallback<CredentialQualificationReply>(loop,
			[&handoffFenceKey](auto done)
			{
				return SubmitCountedPlayerRedis(tlsExitReleaseMarksInFlight,
					[done = std::move(done)](const redisReply* reply)
					{
						CredentialQualificationReply result;
						result.accepted = true;
						result.isString = reply != nullptr && reply->type == REDIS_REPLY_STRING && reply->str != nullptr;
						result.isNil = reply != nullptr && reply->type == REDIS_REPLY_NIL;
						if (result.isString) result.fence.assign(reply->str, reply->len);
						else if (!result.isNil) result.failure = ReplyFailureSuffix(reply);
						done(std::move(result));
					},
					"HGET %b handoff_fence", handoffFenceKey.data(), handoffFenceKey.size());
			}, {});
		if (!qualification || (co_await boost::asio::this_coro::cancellation_state).cancelled() != boost::asio::cancellation_type::none)
			co_return;
		if (!qualification->accepted)
		{
			release_fence_stats::IncCredentialQualification(release_fence::CredentialQualification::kReadFailed);
			LOG_WARN << "[ReleaseFence] session-ended credential: player=" << playerId << " owner_epoch=" << expectedOwnerEpoch
					 << " qualification=read_failed reason=dispatch_failed; not writing (not retried)";
			co_return;
		}
		if (!CheckSessionEndedQualification(playerId, expectedOwnerEpoch, *qualification)) co_return;

		const auto release = co_await loop_async::AwaitCallback<DetachedReleaseReply>(loop,
			[playerId, expectedOwnerEpoch](auto done)
			{
				++tlsExitReleaseMarksInFlight;
				PlayerLifecycleSystem::PlayerStore().ReleaseDetached(playerId, expectedOwnerEpoch, persist_schema::kPersistSchemaGen,
					[done = std::move(done)](bool ok, playerstore::SavePlayerResult result)
					{
						--tlsExitReleaseMarksInFlight;
						done(DetachedReleaseReply{ok, result});
					});
				return true;
			}, {});
		if (!release || (co_await boost::asio::this_coro::cancellation_state).cancelled() != boost::asio::cancellation_type::none)
			co_return;
		if (!release->ok || !DetachedReleaseSettled(release->result))
		{
			LOG_WARN << "[ReleaseFence] session-ended credential: player=" << playerId << " owner_epoch=" << expectedOwnerEpoch
					 << " store release " << (release->ok ? playerstore::SavePlayerResult_Name(release->result) : std::string("got no reply (not sent, or outcome unknown)"))
					 << "; not writing (not retried, the next release request reads again)"
					 << " (metric=credential_store_release_failed)";
			co_return;
		}
		// 释放之后才开始的新持有会轮换原件。CAS 仍以资格读到的完整原件为准。
		SendConditionalMarkWrite(playerId, expectedOwnerEpoch, MarkWriteSite::kSessionEndedCredential, qualification->fence);
	}

	void SendSessionEndedCredential(Guid playerId, uint64_t expectedOwnerEpoch)
	{
		if (!tlsPlayerRedis.connected())
		{
			release_fence_stats::IncCredentialQualification(release_fence::CredentialQualification::kReadFailed);
			LOG_WARN << "[ReleaseFence] session-ended credential: player=" << playerId << " owner_epoch=" << expectedOwnerEpoch
					 << " qualification=read_failed reason=redis_unavailable; not writing (not retried)";
			return;
		}
		if (!SceneTaskScope::TryStartDurable(WriteSessionEndedCredentialAsync(playerId, expectedOwnerEpoch), "SessionEndedCredential"))
		{
			release_fence_stats::IncCredentialQualification(release_fence::CredentialQualification::kReadFailed);
			LOG_WARN << "[ReleaseFence] session-ended credential: player=" << playerId << " owner_epoch=" << expectedOwnerEpoch
					 << " qualification=read_failed reason=durable_tasks_closed; not writing (not retried)";
		}
	}

	// A1′:退出收尾时按 exit_release_mark::DecideExitReleaseMark 判定写不写断线释放标记,并按结果计数。
	// 只由 FinishExitAfterPersist 调用,位置在 DispatchEmergencyRelocate 之后、RemovePlayerSession 之前
	// (实体与意图组件此刻还在)。
	//   relocateTicketConsumed    本次改派消费了疏散票据:这次的标记归改派负责(条件写,可能没写成;没生效要踢线时
	//                             由待确认表在踢线前兜底补写),A1′ 不覆盖。票据作废(没发改派)时为 false,A1′ 照常判定
	//   exitWonOverIssuedHandoff  FinishExitAfterPersist 自己的"退出优先"分支里交接标记已写(M11)
	void WriteExitReleaseMarkIfEligible(Guid playerId, entt::entity playerEntity, bool relocateTicketConsumed,
										bool exitWonOverIssuedHandoff)
	{
		exit_release_mark::ExitReleaseFacts facts;
		facts.featureEnabled = IsExitReleaseMarkEnabled();
		facts.entityValid = tlsEcs.actorRegistry.valid(playerEntity);
		const PlayerExitIntentComp *intent =
			facts.entityValid ? tlsEcs.actorRegistry.try_get<PlayerExitIntentComp>(playerEntity) : nullptr;
		facts.hasIntent = intent != nullptr;
		if (intent != nullptr)
		{
			facts.cause = intent->cause;
			facts.releaseMarkSuppressed = intent->releaseMarkSuppressed;
			facts.suppressedBy = intent->suppressedBy;
		}
		facts.relocateTicketConsumed = relocateTicketConsumed;
		// 与改派的"更早请求可能还会被放行"共用同一个判据(player_exit_intent.h),两处不许各写一份。
		facts.handoffMarkInflight = player_exit::HandoffEnterSceneMayBeInFlight(exitWonOverIssuedHandoff, intent);
		if (facts.entityValid)
		{
			if (const auto *epochComp = tlsEcs.actorRegistry.try_get<PlayerOwnerEpochComp>(playerEntity))
			{
				facts.ownerEpoch = epochComp->epoch;
			}
		}
		facts.identityValid = IsNodeIdentityConfirmed();

		const auto decision = exit_release_mark::DecideExitReleaseMark(facts);
		exit_release_stats::Inc(exit_release_stats::Get().decisions[static_cast<std::size_t>(decision)]);
		if (decision == exit_release_mark::ExitReleaseDecision::kWrite)
		{
			const auto* holder = tlsEcs.actorRegistry.try_get<PlayerOwnerEpochComp>(playerEntity);
            SendConditionalMarkWrite(playerId, facts.ownerEpoch, MarkWriteSite::kExitRelease, holder ? holder->handoffFence : "");
			return;
		}
		// 常态的不写(原因不在可写集合 / 开关关闭 / epoch 未铸造 / 实体已无效)打 DEBUG:ReleasePlayer 每次跨节点
		// 换图都会走到 skip_cause;其余(压制 / 改派 / 交接在途 / 身份不确认 / 意图缺失)打 INFO,排障要看得见。
		switch (decision)
		{
		case exit_release_mark::ExitReleaseDecision::kSkipCause:
		case exit_release_mark::ExitReleaseDecision::kSkipDisabled:
		case exit_release_mark::ExitReleaseDecision::kSkipEpochUnknown:
		case exit_release_mark::ExitReleaseDecision::kSkipEntityInvalid:
			LOG_DEBUG << "[ExitRelease] not writing release mark player=" << playerId
					  << " reason=" << exit_release_mark::ExitReleaseDecisionName(decision)
					  << " cause=" << player_exit::ExitCauseName(facts.cause);
			break;
		default:
			LOG_INFO << "[ExitRelease] not writing release mark player=" << playerId
					 << " reason=" << exit_release_mark::ExitReleaseDecisionName(decision)
					 << " cause=" << player_exit::ExitCauseName(facts.cause) << " owner_epoch=" << facts.ownerEpoch;
			break;
		}
	}

	// 拒掉待入场条目、不建实体(A2′ 闸门 M2 / M10,以及建实体阶段的场景预检 / actor 网络号 / 新玩家入场)。写法照
	// HandlePlayerAsyncLoadFailed 的 RedisError 分支:回 kEnterSceneFailed、擦掉预登记会话与待入场条目(之后到达的
	// 载入结果找不到条目,按"孤儿载入"跳过)。不补写标记:载入放弃补写(M7)已退役,理由见 exit_release_mark.h A2′ 一节。
	// A2′ 的拒绝经 RefuseEntryOnFenceConfirm 进来、另计 fence_confirm_refused;这里不计,免得建实体阶段的拒绝被算到 A2′ 头上。
	// 推给客户端的固定是 kEnterSceneFailed,不接受调用方另传码:login 的进场失败契约是"tip 固定为 kEnterSceneFailed,
	// 具体原因只进服务端日志"(entergamelogic.go notifyEnterGameFailed),原因由调用方写进 reason 或自己的日志。
	void RefusePendingEntry(Guid playerId, const char *reason, const PlayerEnterContext& context)
	{
		constexpr uint32_t tipId = kEnterSceneFailed;
		const SessionId sessionId = context.enterInfo.session_id();
		const uint64_t ownerEpoch = context.ownerEpoch;

		LOG_ERROR << "[PendingEnter] refusing entry player=" << playerId << " owner_epoch=" << ownerEpoch
				  << " session=" << sessionId << " reason=" << reason
				  << " fence_confirm_attempts=" << context.fenceConfirm.attemptsSent << " hosted=" << context.hostedPlacement;
		// 托管落点没有在场的客户端,也没有预登记会话(HandleEnterGameNode 第 5 步不登记):不推、不擦。
		if (sessionId != 0 && !context.hostedPlacement)
		{
			// Best-effort tip; safe even if the gate session is already gone.
			SendTipToPendingSession(sessionId, context.gateInstanceId, playerId, tipId);
			// 只擦仍属于本玩家的预登记映射(scene-enter-session-fence.md §5.6):同号会话可能已被别的玩家占用。
			PlayerLifecycleSystem::EraseSessionMappingIfOwned(sessionId, playerId);
		}
	}

	// A2′ 闸门拒建实体(核对回 -1 / 重发耗尽 / 截止 / 没有针对本 owner_epoch 的确认):摘下待入场条目、计
	// fence_confirm_refused,其余同 RefusePendingEntry(日志是它那一行,reason 写明是哪一种)。
	void RefuseEntryOnFenceConfirm(Guid playerId, const char *reason)
	{
		auto pendingIt = tlsPendingEnterMap.find(playerId);
		if (pendingIt == tlsPendingEnterMap.end()) return;
		PlayerEnterContext context = std::move(pendingIt->second);
		tlsPendingEnterMap.erase(pendingIt);
		exit_release_stats::Inc(exit_release_stats::Get().fenceConfirmRefused);
		RefusePendingEntry(playerId, reason, context);
		ForgetPlayerStoreIfNotHeld(playerId);
	}

	void SendFenceConfirm(Guid playerId);

	// A2′ 失败(空应答 / ERROR / Redis 不可用 / 派发失败)后:没到上限就排下一次重发(期间保留已载入的数据),
	// 到了上限(次数或截止时刻,单调时钟)就拒建实体。
	void ScheduleFenceConfirmRetry(Guid playerId, const char *reason)
	{
		auto pendingIt = tlsPendingEnterMap.find(playerId);
		if (pendingIt == tlsPendingEnterMap.end())
		{
			return;
		}
		auto &state = pendingIt->second.fenceConfirm;
		state.phase = exit_release_mark::FenceConfirmPhase::kRetryWait;
		const auto now = exit_release_mark::Clock::now();
		if (exit_release_mark::IsFenceConfirmExhausted(state.attemptsSent, now - state.firstSentAt))
		{
			RefuseEntryOnFenceConfirm(playerId, "fence confirm kept failing");
			return;
		}
		state.nextRetryAt = now + exit_release_mark::FenceConfirmRetryDelay(state.attemptsSent);
		LOG_WARN << "[ExitRelease][FenceConfirm] confirm failed player=" << playerId << " epoch=" << state.targetEpoch
				 << " reason=" << reason << " attempt=" << state.attemptsSent << "/"
				 << exit_release_mark::kFenceConfirmMaxAttempts << "; will retry, loaded data (if any) is kept";
	}

	void HandleFenceConfirmReply(Guid playerId, uint64_t lifecycle, uint64_t epoch, uint32_t seq,
								 exit_release_mark::FenceConfirmResult result, const std::string &detail)
	{
		auto &stats = exit_release_stats::Get();
		exit_release_stats::Inc(stats.fenceConfirmResults[static_cast<std::size_t>(result)]);
		if (exit_release_mark::IsFenceConfirmFailure(result))
		{
			exit_release_stats::Inc(stats.fenceConfirmFailed);
		}
		// 成功类逐条 INFO(M15:验证步骤要看得见),核对不过与失败 WARN(拒建实体另有 ERROR)。
		if (exit_release_mark::IsFenceConfirmed(result))
		{
			LOG_INFO << "[ExitRelease][FenceConfirm] player=" << playerId << " epoch=" << epoch
					 << " result=" << exit_release_mark::FenceConfirmResultName(result);
		}
		else
		{
			LOG_WARN << "[ExitRelease][FenceConfirm] player=" << playerId << " epoch=" << epoch
					 << " result=" << exit_release_mark::FenceConfirmResultName(result) << detail;
		}

		auto pendingIt = tlsPendingEnterMap.find(playerId);
		if (pendingIt == tlsPendingEnterMap.end() || pendingIt->second.fenceConfirm.lifecycle != lifecycle)
		{
			// 这次载入已经结束(放弃了,或建出了实体):只计数。确认脚本只读,晚到的应答没有要收拾的东西。
			return;
		}

		auto &state = pendingIt->second.fenceConfirm;
		if (state.outstandingReplies > 0)
		{
			--state.outstandingReplies;
		}
		if (seq != state.attemptSeq || epoch != state.targetEpoch)
		{
			return; // 更早的一次(或针对别的 epoch):只记账,不参与闸门判定(M2:只认本 ctx.ownerEpoch 的那一次)
		}
		if (exit_release_mark::IsFenceConfirmed(result))
		{
			state.phase = exit_release_mark::FenceConfirmPhase::kConfirmed;
			if (state.stashedLoad != nullptr)
			{
				// 载入早已完成、在等这条应答:按原路径重走一遍(会话取消判定 → 闸门 → 建实体)。
				// 调用之后待入场条目会被擦掉,state 引用随之失效,不再使用。
				const std::shared_ptr<const PlayerAllData> stashed = std::move(state.stashedLoad);
				state.stashedLoad.reset();
				PlayerLifecycleSystem::HandlePlayerAsyncLoaded(playerId, *stashed);
				ForgetPlayerStoreIfNotHeld(playerId);
			}
			return;
		}
		if (result == exit_release_mark::FenceConfirmResult::kStale)
		{
			// 核对不过:owner_epoch 已不是本路由的 E,或本轮登记的原 H 已被轮换(M2)。立即拒绝、不重发;脚本只读。
			RefuseEntryOnFenceConfirm(playerId, "holder qualification is stale (confirm returned -1)");
			return;
		}
		ScheduleFenceConfirmRetry(playerId, exit_release_mark::FenceConfirmResultName(result));
	}

	// 针对待入场条目的 targetEpoch 发一次 A2′。条目此刻必须在 tlsPendingEnterMap 里。
	void SendFenceConfirm(Guid playerId)
	{
		auto pendingIt = tlsPendingEnterMap.find(playerId);
		if (pendingIt == tlsPendingEnterMap.end())
		{
			return;
		}
		auto &state = pendingIt->second.fenceConfirm;
		const uint64_t epoch = state.targetEpoch;
		++state.attemptSeq;
		++state.attemptsSent;
		if (state.attemptsSent == 1)
		{
			state.firstSentAt = exit_release_mark::Clock::now();
		}
		state.phase = exit_release_mark::FenceConfirmPhase::kInFlight;
		const uint64_t lifecycle = state.lifecycle;
		const uint32_t seq = state.attemptSeq;

		if (!tlsPlayerRedis.connected())
		{
			exit_release_stats::Inc(exit_release_stats::Get().fenceConfirmFailed);
			ScheduleFenceConfirmRetry(playerId, "redis_unavailable");
			return;
		}
		const std::string ownerEpochKey = player_ownership::OwnerEpochRedisKey(playerId);
		const std::string handoffKey = player_ownership::HandoffRedisKey(playerId);
		const std::string epochText = std::to_string(epoch);
		++state.outstandingReplies;
		RoleAdmissionSystem::BeginCallback(playerId);
		const auto onReply = [playerId, lifecycle, epoch, seq](hiredis::Hiredis *, redisReply *reply)
		{
			RoleAdmissionSystem::EndCallback(playerId);
			HandleFenceConfirmReply(
				playerId, lifecycle, epoch, seq,
				exit_release_mark::ClassifyFenceConfirmReply(ToReplyShape(reply), ReplyInteger(reply)),
				ReplyFailureSuffix(reply));
		};
		// 只读核对(handoff_sql_barrier::kConfirmFenceLua):owner_epoch 仍是 epoch、交接资格仍是本轮登记的原 H 才回 0,
		// 否则回 -1;不删任何键(继承来的标记已由入场登记原子删掉,见 exit_release_mark.h 的 A2′ 一节)。
        const auto& holder = pendingIt->second.handoffFence;
        const std::string handoffFenceKey = player_ownership::HandoffFenceRedisKey(playerId);
        const int ret = tlsPlayerRedis.command(onReply, "EVAL %s 3 %s %s %s %s %b", handoff_sql_barrier::kConfirmFenceLua.c_str(),
            ownerEpochKey.c_str(), handoffFenceKey.c_str(), handoffKey.c_str(), epochText.c_str(), holder.data(), holder.size());
		if (ret != REDIS_OK)
		{
			// 命令没发出去,回调不会来。command() 期间没有改过待入场表,state 引用仍有效。
			--state.outstandingReplies;
			RoleAdmissionSystem::EndCallback(playerId);
			exit_release_stats::Inc(exit_release_stats::Get().fenceConfirmFailed);
			ScheduleFenceConfirmRetry(playerId, "dispatch_failed");
		}
	}
} // namespace

namespace
{
	// ── 疏散 / 排空改派的待确认表:粘合代码 ──────────────────────────────────────────────
	// 判定、阶段迁移与预算全在 relocate_confirm.h(契约写在它的文件头,改这里之前先读一遍);设计见
	// cross-zone-scene-travel.md「CPP-3 疏散 / 排空改派的待确认表」。这一段只做粘合:读写 tlsRelocateConfirms、
	// 发核实命令、按会话推 gate、计数、打日志。
	// 全部只在 scene 逻辑线程上跑(线程模型见 tlsRelocateConfirms 的定义),不需要锁。Redis 回调只按值捕获
	// playerId、条目号与核实代际,不绑对象、不持连接(AGENTS §11.7);表内指针只在一次调用栈里用,任何可能结清条目的
	// 调用(含发 Redis 命令)之后一律重新 Find。不往任何实体上挂组件;读到的 owner_epoch 只当条件补写的参数与日志,
	// 不写进任何 PlayerOwnerEpochComp(player_ownership_comp.h:读 Redis 采纳 epoch 的入口只有归属取证那一个)。
	// 时间:定时扫描用调用方注入的时刻,其余入口在各自开头取一次单调时钟,一路往下传。

	using RelocateClock = relocate_confirm::Clock;

	int64_t RelocateMillis(RelocateClock::duration duration)
	{
		return std::chrono::duration_cast<std::chrono::milliseconds>(duration).count();
	}

	// 条目从登记到 now 过了多久(毫秒),只进日志。now 早于登记时刻(单测注入时间)按 0 计。
	int64_t RelocateAgeMs(const relocate_confirm::Entry &entry, RelocateClock::time_point now)
	{
		return now > entry.createdAt ? RelocateMillis(now - entry.createdAt) : 0;
	}

	// 日志里 evidence= 的取值。条目的 evidence 字段要到第一次转入核实(Table::BeginVerify)才写,此前是初值 kNotSent。
	// 从没进过核实就结清 / 被列进积压清单的条目(例如等应答时被进场路由直接带进落地),照打初值会读成"没发出去",
	// 而它其实已经发出。真正的 kNotSent 只在关联号为 0 时出现(没发出去,或写标记的回调超时 —— 那之后不会再发),
	// 所以"kNotSent 且关联号非 0"= 还没有任何证据,打成 none。
	const char *RelocateEvidenceText(const relocate_confirm::Entry &entry)
	{
		if (entry.evidence == relocate_confirm::Evidence::kNotSent && entry.correlationId != 0)
		{
			return "none";
		}
		return relocate_confirm::EvidenceName(entry.evidence);
	}

	// 一条**已经从表里取走**的条目按"不踢"收口:计 outcome、打 resolved 行。
	// verdictText = 日志里 verdict= 的取值:这次结清是由一次核实读数裁决出来的,传 relocate_confirm::VerdictName(读数);
	// 没有读数的一律传 relocate_confirm::kVerdictUnread。reply_code 与 unsettled 两项是给 gave_up_unverified 排障用的:
	// 分得出是"还有请求结局未定"还是"拒绝码不在可以盲踢的白名单里"。
	void ConcludeRelocateWithoutKick(const relocate_confirm::Entry &entry, relocate_confirm::Outcome outcome,
									 const char *verdictText, RelocateClock::time_point now)
	{
		using relocate_confirm::Outcome;
		relocate_confirm_stats::Inc(relocate_confirm_stats::Get().outcomes[static_cast<std::size_t>(outcome)]);
		const std::string line = "[RelocateConfirm] resolved player=" + std::to_string(entry.playerId) +
								 " seq=" + std::to_string(entry.seq) +
								 " outcome=" + relocate_confirm::OutcomeName(outcome) +
								 " evidence=" + RelocateEvidenceText(entry) +
								 " verdict=" + verdictText +
								 " reply_code=" + std::to_string(entry.replyErrorCode) +
								 " unsettled=" + (relocate_confirm::RequestOutcomeUnsettled(entry) ? "1" : "0") +
								 " age_ms=" + std::to_string(RelocateAgeMs(entry, now));
		switch (outcome)
		{
		case Outcome::kGranted:
		case Outcome::kMovedElsewhere:
		case Outcome::kLandedHere:
			LOG_INFO << line;
			return;
		case Outcome::kSuperseded:
		case Outcome::kIndeterminate:
			// 不踢,但值得留证据:会话换了 / 读到了却判不清。
			LOG_WARN << line;
			return;
		case Outcome::kGaveUpUnverified:
		case Outcome::kKickVerified:   // 两个踢线结果不该走到这里(它们由 KickRelocatedSession 打 kick 行);
		case Outcome::kKickUnverified: // 真走到了也按最高级别留痕。
		case Outcome::kCount:
			break;
		}
		// gave_up_unverified:读不到、又不能排除已被放行 —— 这条会话可能还挂在没有实体的玩家上,本节点不敢踢。
		LOG_ERROR << line;
	}

	// 取走条目并按"不踢"收口。条目已不在(另一条路径先结清了)时 no-op。
	void ResolveRelocate(Guid playerId, relocate_confirm::Outcome outcome, const char *verdictText,
						 RelocateClock::time_point now)
	{
		const std::optional<relocate_confirm::Entry> taken = tlsRelocateConfirms.Take(playerId);
		if (!taken.has_value())
		{
			return;
		}
		ConcludeRelocateWithoutKick(*taken, outcome, verdictText, now);
	}

	// 本节点上这名玩家的实体是不是条目代表的那一次登录(落地判定与踢线前的本地复核共用)。在线条目比快照会话(入场绑定的
	// 就是它);托管条目比登录身份 —— 托管落点不绑会话、快照会话恒无效;实体绑着活会话说明新登录接回过,不再是那一次。只读。
	bool RelocateEntryMatchesEntity(entt::entity player, const relocate_confirm::Entry &entry)
	{
		const auto *snapshot = tlsEcs.actorRegistry.try_get<PlayerSessionSnapshotComp>(player);
		if (!entry.hosted)
		{
			return snapshot != nullptr && snapshot->gate_session_id() == entry.sessionId;
		}
		if (snapshot != nullptr && player_exit::IsBoundSession(snapshot->gate_session_id()))
		{
			return false;
		}
		const auto *identity = tlsEcs.actorRegistry.try_get<PlayerLoginIdentityComp>(player);
		return identity != nullptr && identity->sessionId == entry.sessionId &&
			   identity->loginGeneration == entry.loginGeneration;
	}

	// 踢线:按票据里抄下的会话直推 tip(kEnterSceneFailed)+ KickPlayer(34),让客户端断线回选服重登。
	// 核实过的踢(kKickVerified)与读不到时的踢(kKickUnverified)都经这里。
	//   credentialAction / credentialEpoch  踢线前补不补写重登凭证,由调用方按同一次核实读数判好
	//                                       (relocate_confirm::DecideCredential);没有读数时传 kNone / 0;
	//   verdictText                         同 ConcludeRelocateWithoutKick。
	// tip 码用 kEnterSceneFailed:客户端按它识别"换图确定没成"并断线重登。不用 kEnterSceneServerBusy —— 那个码被客户端
	// 刻意排除在"确定没成"之外(见 DispatchEnterSceneTransportFailure)。
	// 托管条目(离线托管的角色,player-connection-lost-hold.md §4.3)只结清、不推送(push=no_client):没有在场的客户端;条目里
	// 的会话号是断开那次登录的,可能已被同一玩家的新登录拿回,推过去会踢掉合法会话。凭证判定与补写照常 —— 它让角色下一次
	// 登录到别的节点时过得了换手门。角色此后不在世界里,数据在盘上:下次登录照常载入,月卡到期后由租约到期的清理收尾。
	void KickRelocatedSession(Guid playerId, relocate_confirm::Outcome outcome,
							  relocate_confirm::CredentialAction credentialAction, uint64_t credentialEpoch,
							  const char *verdictText, RelocateClock::time_point now)
	{
		using relocate_confirm::Outcome;
		// 1. 先取走:下面的补写与推送都不会重入到同一条条目上,重复调用也拿不到第二次。
		const std::optional<relocate_confirm::Entry> taken = tlsRelocateConfirms.Take(playerId);
		if (!taken.has_value())
		{
			return;
		}
		const relocate_confirm::Entry &entry = *taken;
		auto &stats = relocate_confirm_stats::Get();

		// 2. 踢线前的本地复核:本节点此刻有他的有效实体就不踢、也不补写。"条目存在 ⇒ 本节点没有该玩家实体"只是契约,
		//    这里在代码里判一次:载入卡过落地预算才建出实体、或核实应答回来时实体已建出,踢下去打掉的是一条正在本节点
		//    上的合法会话,补写出来的标记还会在新持有期间留成一张免存盘的放行证(回档)。
		//    载入还在途(只在待入场表里)时照常踢,但不补写 —— 那一条由 DecideCredential 的 kSkipLocalHolder 挡。
		if (const auto localEntity = tlsEcs.GetPlayer(playerId); tlsEcs.actorRegistry.valid(localEntity))
		{
			const bool sameSession = RelocateEntryMatchesEntity(localEntity, entry);
			const Outcome withheld = sameSession ? Outcome::kLandedHere : Outcome::kSuperseded;
			relocate_confirm_stats::Inc(stats.outcomes[static_cast<std::size_t>(withheld)]);
			if (sameSession)
			{
				LOG_INFO << "[RelocateConfirm] kick withheld player=" << playerId << " seq=" << entry.seq
						 << ": entity is back on this node, outcome=" << relocate_confirm::OutcomeName(withheld);
			}
			else
			{
				LOG_WARN << "[RelocateConfirm] kick withheld player=" << playerId << " seq=" << entry.seq
						 << ": entity is back on this node, outcome=" << relocate_confirm::OutcomeName(withheld);
			}
			return;
		}

		// 3. 凭证:每次踢线按判定结果计一次;只有 kAttempt 真的去写。补写是 owner_epoch 条件写,一律不重试,
		//    计入 tlsExitReleaseMarksInFlight(因而进两个 drain 谓词),结果由 CountMarkWrite 记到 credential_* 上。
		//    先发凭证写、再推踢线:两条走的是不同的连接(zone Redis / gate 的 RpcSession),彼此没有顺序保证,
		//    这样排只是让客户端被踢后立刻重登时标记大概率已经落地。
		relocate_confirm_stats::Inc(stats.credentialActions[static_cast<std::size_t>(credentialAction)]);
		if (credentialAction == relocate_confirm::CredentialAction::kAttempt)
		{
			SendConditionalMarkWrite(playerId, credentialEpoch, MarkWriteSite::kRelocateRefresh, entry.holderFence);
		}

		// 4. 推送。gate 已不在 / 已换实例时推不出去,客户端仍然卡着:如实记成 push_gate_gone / push_gate_replaced。
		//    托管条目不推(push_no_client),理由见函数头。
		const relocate_confirm::GatePushResult push =
			entry.hosted ? relocate_confirm::GatePushResult::kNoClient
						 : SendTipAndKickToSession(entry.sessionId, playerId, entry.gateInstanceId,
												   static_cast<uint32_t>(kEnterSceneFailed));
		relocate_confirm_stats::Inc(stats.outcomes[static_cast<std::size_t>(outcome)]);
		relocate_confirm_stats::Inc(stats.push[static_cast<std::size_t>(push)]);
		const std::string line = "[RelocateConfirm] kick player=" + std::to_string(playerId) +
								 " seq=" + std::to_string(entry.seq) +
								 " outcome=" + relocate_confirm::OutcomeName(outcome) +
								 " push=" + relocate_confirm::GatePushResultName(push) +
								 " credential=" + relocate_confirm::CredentialActionName(credentialAction) +
								 " credential_epoch=" + std::to_string(credentialEpoch) +
								 " session=" + std::to_string(entry.sessionId) +
								 " evidence=" + relocate_confirm::EvidenceName(entry.evidence) +
								 " verdict=" + verdictText +
								 " reply_code=" + std::to_string(entry.replyErrorCode) +
								 " hosted=" + (entry.hosted ? "1" : "0") +
								 " hosted_resends=" + std::to_string(entry.hostedResends) +
								 " age_ms=" + std::to_string(RelocateAgeMs(entry, now));
		if (outcome == Outcome::kKickVerified && (push == relocate_confirm::GatePushResult::kSent ||
												  push == relocate_confirm::GatePushResult::kNoClient))
		{
			// 核实过、也推出去了:改派没成是异常信号,但处置是完整的。托管条目核实过就结清:没有客户端可推,处置同样完整
			// (角色下次登录照常载入)。
			LOG_WARN << line;
		}
		else
		{
			// 没核实就踢,或者踢线没推出去(客户端仍卡着):都要人看。
			LOG_ERROR << line;
		}
	}

	// 这次核实没读到:1s 后重试(Table::MarkVerifyDeferred),计 verify_deferred。
	// firstAttempt = 本轮核实里第一次没读到 → WARN;之后的重试失败降为 DEBUG(Redis 不通时每条每秒一次,逐次打 WARN
	// 会把故障期日志淹掉;趋势看 verify_deferred)。detail 是可选的排障后缀(ERROR 应答的原文)。
	void DeferRelocateVerify(relocate_confirm::Entry &entry, const char *reason, bool firstAttempt,
							 RelocateClock::time_point now, const std::string &detail = std::string())
	{
		relocate_confirm::Table::MarkVerifyDeferred(entry, now);
		relocate_confirm_stats::Inc(relocate_confirm_stats::Get().verifyDeferred);
		if (firstAttempt)
		{
			LOG_WARN << "[RelocateConfirm] verify deferred player=" << entry.playerId << " seq=" << entry.seq
					 << " reason=" << reason << detail;
		}
		else
		{
			LOG_DEBUG << "[RelocateConfirm] verify deferred player=" << entry.playerId << " seq=" << entry.seq
					  << " reason=" << reason << detail;
		}
	}

	// 核实读(SendRelocateVerify 发出的 EVAL)的应答。全部参数都是回调按值捕获的:条目号、发出时的核实代际、
	// 发出时是不是一次重试(只决定"没读到"的日志级别)。
	void HandleRelocateVerifyReply(Guid playerId, uint64_t seq, uint32_t gen, bool wasRetry, const redisReply *reply)
	{
		using relocate_confirm::Outcome;
		using relocate_confirm::VerifyAction;
		const RelocateClock::time_point now = RelocateClock::now();

		// 入口判据写死:条目号对得上,并且条目仍在核实阶段、仍有命令在途、代际就是这一条(AcceptsVerifyReply)。
		// 不通过的一律丢弃 —— 空应答 / ERROR / 正常应答一视同仁,不计数、不改条目。条目被转去落地(进场路由到了)或
		// 重新开始一轮核实之后,在途旧应答读到的"仍指向源场景"若照常裁决,会踢掉正在本节点载入的合法会话。
		relocate_confirm::Entry *entry = tlsRelocateConfirms.Find(playerId, seq);
		if (entry == nullptr || !relocate_confirm::AcceptsVerifyReply(*entry, gen))
		{
			LOG_DEBUG << "[RelocateConfirm] stale verify reply dropped player=" << playerId << " seq=" << seq
					  << " gen=" << gen << " phase="
					  << (entry != nullptr ? relocate_confirm::PhaseName(entry->phase) : "gone")
					  << " in_flight=" << (entry != nullptr && entry->verifyInFlight ? 1 : 0)
					  << " entry_gen=" << (entry != nullptr ? entry->verifyGen : 0u);
			return;
		}
		entry->verifyInFlight = false;

		// 应答必须是三元素数组、每个元素 STRING 或 NIL(MGET 对缺键 / 类型不对的键给 NIL)。空应答(连接断了)、
		// ERROR(带 shebang 的脚本在只读副本 / MISCONF / OOM 下整体被拒)、其它形状都算这次没读到。
		const char *deferReason = nullptr;
		std::string deferDetail;
		if (reply == nullptr)
		{
			deferReason = "reply_lost";
		}
		else if (reply->type == REDIS_REPLY_ERROR)
		{
			deferReason = "reply_error";
			if (reply->str != nullptr)
			{
				deferDetail = std::string(" err=") + reply->str;
			}
		}
		else if (reply->type != REDIS_REPLY_ARRAY || reply->elements != 3)
		{
			deferReason = "malformed";
		}
		else
		{
			for (std::size_t i = 0; i < 3; ++i)
			{
				const redisReply *element = reply->element[i];
				if (element == nullptr ||
					(element->type != REDIS_REPLY_STRING && element->type != REDIS_REPLY_NIL))
				{
					deferReason = "malformed";
				}
			}
		}
		if (deferReason != nullptr)
		{
			DeferRelocateVerify(*entry, deferReason, /*firstAttempt=*/!wasRetry, now, deferDetail);
			return;
		}
		const redisReply *epochElement = reply->element[0];
		const redisReply *locationElement = reply->element[1];
		const redisReply *handoffElement = reply->element[2];

		// owner_epoch:键不存在(NIL)或不是完整的十进制串一律按 0 —— 0 在凭证判定里就是"不写"。
		uint64_t redisOwnerEpoch = 0;
		if (epochElement->type == REDIS_REPLY_STRING && epochElement->str != nullptr)
		{
			redisOwnerEpoch =
				relocate_confirm::ParseOwnerEpoch(std::string_view(epochElement->str, epochElement->len));
		}

		// location:present 必须按元素类型单独取。ParsePlayerLocationElement 对"键不存在"与"解析失败"都返回 false,
		// 把解析失败当成不存在会让一条写坏的 location 判成 kAbsent(可踢),正确结果是判不清(不踢)。
		// 裁决只看 zone / node / scene:不读 rollback_receipt(它只证明凭这份标记的某条请求被回滚,证明不了本次改派已处理完),
		// 也不看 location 里记的 owner_epoch。
		storage::PlayerLocation location;
		relocate_confirm::PlacementFacts placement;
		placement.expectation = entry->expectation;
		placement.present = locationElement->type == REDIS_REPLY_STRING;
		placement.parsed = placement.present && player_ownership::ParsePlayerLocationElement(locationElement, location);
		placement.locationZoneId = placement.parsed ? location.zone_id() : 0;
		placement.selfZoneId = GetZoneId();
		// PlayerLocation.node_id 是十进制字符串(与归属取证、队伍跟随同一判法)。node_id 只在 zone 内唯一,
		// zone 由 ClassifyPlacement 另比;任一 zone 为 0 时它判"判不清",不把 0 当成本 zone。
		placement.nodeIsSelf = placement.parsed && location.node_id() == std::to_string(GetNodeInfo().node_id());
		placement.locationSceneId = placement.parsed ? location.scene_id() : 0;
		placement.sourceSceneId = entry->sourceSceneId;
		placement.evacuating = tlsEmergencyRelocating;
		const relocate_confirm::Verdict verdict = relocate_confirm::ClassifyPlacement(placement);
		const char *verdictText = relocate_confirm::VerdictName(verdict);

		// 读到"没变 / 已不存在"时现在许不许踢:过了 settleAt,或者没有请求结局未定且证据不是成功应答 / 结果未知。
		const bool requestUnsettled = relocate_confirm::RequestOutcomeUnsettled(*entry);
		const bool kickAllowedNow =
			now >= entry->settleAt || relocate_confirm::MayKickBeforeSettle(entry->evidence, requestUnsettled);
		switch (relocate_confirm::DecideAfterVerify(verdict, kickAllowedNow))
		{
		case VerifyAction::kResolveMoved:
			// 已在别处:有成功应答的算本次改派放行了(granted),否则是别的请求把他放走的。都不踢。
			ResolveRelocate(playerId,
							entry->evidence == relocate_confirm::Evidence::kReplySucceeded ? Outcome::kGranted
																							: Outcome::kMovedElsewhere,
							verdictText, now);
			return;
		case VerifyAction::kResolveIndeterminate:
			ResolveRelocate(playerId, Outcome::kIndeterminate, verdictText, now);
			return;
		case VerifyAction::kAwaitLanding:
			// scene_manager 把他放到了本节点的另一个场景:进场路由还在路上,转去等它。
			relocate_confirm::Table::BeginLanding(*entry, now, /*reentered=*/false, /*loadPending=*/false);
			LOG_INFO << "[RelocateConfirm] landing player=" << playerId << " seq=" << seq << " reentered=0";
			return;
		case VerifyAction::kWaitSettle:
			relocate_confirm::Table::WaitForSettle(*entry);
			relocate_confirm_stats::Inc(relocate_confirm_stats::Get().settleWaits);
			LOG_INFO << "[RelocateConfirm] waiting for settle player=" << playerId << " seq=" << seq
					 << " evidence=" << relocate_confirm::EvidenceName(entry->evidence) << " verdict=" << verdictText
					 << " settle_in_ms=" << RelocateMillis(entry->settleAt - now);
			return;
		case VerifyAction::kKick:
		{
			// 托管条目:能证明 scene_manager 没有放行他(没发出去 / 可重试的拒绝 / 已过 settle 的结果未知)就先有界重发,不结清
			// (relocate_confirm::ShouldResendHosted,player-connection-lost-hold.md §4.3)。第一次读到"没变"只定下重发、等一段;
			// 到点的那次核实仍读到"没变"才真发 —— 发之前总有一次刚读到的权威读数。
			if (entry->hosted &&
				relocate_confirm::ShouldResendHosted(
					true, entry->evidence, verdict,
					PlayerLifecycleSystem::SmRejectionRetryableForHostedRelocate(entry->replyErrorCode,
																				 entry->replyRejectedBeforePlacementOrRoute),
					entry->hostedResends))
			{
				if (entry->hostedResendArmed)
				{
					// entry 指针到此为止不再使用:ResendHostedRelocate 按 (playerId, seq) 重新对号。
					PlayerLifecycleSystem::ResendHostedRelocate(playerId, seq, now);
					return;
				}
				const RelocateClock::duration delay = *relocate_confirm::HostedResendDelay(entry->hostedResends);
				relocate_confirm::Table::ArmHostedResend(*entry, now, delay);
				LOG_INFO << "[RelocateConfirm] hosted relocate not placed player=" << playerId << " seq=" << seq
						 << " evidence=" << relocate_confirm::EvidenceName(entry->evidence) << " verdict=" << verdictText
						 << " reply_code=" << entry->replyErrorCode << " resends=" << entry->hostedResends << "/"
						 << relocate_confirm::kMaxHostedResends << "; re-reading in " << RelocateMillis(delay)
						 << "ms and re-sending if still unplaced";
				return;
			}
			// 凭证判定用的全是这一刻的事实:同一次读到的 owner_epoch 与 handoff,加上本节点此刻的状态。
			relocate_confirm::CredentialFacts credential;
			credential.verdict = verdict;
			credential.redisOwnerEpoch = redisOwnerEpoch;
			credential.markCarriesEpoch =
				handoffElement->type == REDIS_REPLY_STRING && handoffElement->str != nullptr &&
				relocate_confirm::MarkCarriesEpoch(std::string_view(handoffElement->str, handoffElement->len),
												   redisOwnerEpoch);
			credential.localHolderPossible = tlsEcs.actorRegistry.valid(tlsEcs.GetPlayer(playerId)) ||
											 tlsPendingEnterMap.count(playerId) != 0;
			credential.identityConfirmed = IsNodeIdentityConfirmed();
			credential.devUnsafeCrossNode = IsDevUnsafeCrossNodeHandoff();
			// entry 指针到此为止不再使用:KickRelocatedSession 会把条目取走。
			KickRelocatedSession(playerId, Outcome::kKickVerified, relocate_confirm::DecideCredential(credential),
								 redisOwnerEpoch, verdictText, now);
			return;
		}
		case VerifyAction::kCount:
			break;
		}
		// DecideAfterVerify 不会返回 kCount;真走到这里就让本轮核实自己到期,按"无法核实"处置(不在这里猜)。
		LOG_ERROR << "[RelocateConfirm] verify reply for player " << playerId << " seq=" << seq
				  << " produced no action (verdict=" << verdictText << "); leaving the entry to its verify deadline";
	}

	// 发一次核实读。条目必须在 kVerifying 且没有命令在途,否则 no-op。
	// 命令是只读脚本 relocate_confirm::kLuaReadPlacement(一次读回 owner_epoch / location / handoff,为什么带 shebang、
	// 为什么不删任何键见它的注释)。走 tlsPlayerRedis:路由层只重试确定没执行的命令,结果未知的绝不重放,
	// 所以读数之后的凭证补写不会被重放到一个不再成立的时刻(R7)。
	// 2026-10-23 更正(r2-lc#2):给活持有者发放行证的风险不再由"同一条 FIFO 连接 / 不重放"挡,同一条连接在存活探测
	// 摘连接重连时本来也保证不了跨连接顺序。补写在 Lua 里只消费条目缓存的原 H(handoff_fence 的 CAS),
	// 之后任何一次载入登记都会先轮换原件,迟到或被重放的补写只能回 -2、不写。
	// settle 之前不许读的情形(结果未知 / 还有请求结局未定,relocate_confirm::MustReadAfterSettle)在这里拦:
	// 不发命令,把下一次核实排到 settleAt。
	// now 由调用方传入,函数内不另取时钟。
	void SendRelocateVerify(Guid playerId, uint64_t seq, RelocateClock::time_point now)
	{
		relocate_confirm::Entry *entry = tlsRelocateConfirms.Find(playerId, seq);
		if (entry == nullptr || entry->phase != relocate_confirm::Phase::kVerifying || entry->verifyInFlight)
		{
			return;
		}
		const relocate_confirm::Evidence evidence = entry->evidence;
		const relocate_confirm::Expectation expectation = entry->expectation;
		if (now < entry->settleAt &&
			relocate_confirm::MustReadAfterSettle(evidence, relocate_confirm::RequestOutcomeUnsettled(*entry)))
		{
			relocate_confirm::Table::WaitForSettle(*entry);
			relocate_confirm_stats::Inc(relocate_confirm_stats::Get().settleWaits);
			LOG_INFO << "[RelocateConfirm] waiting for settle player=" << playerId << " seq=" << seq
					 << " evidence=" << relocate_confirm::EvidenceName(evidence)
					 << " verdict=" << relocate_confirm::kVerdictUnread
					 << " settle_in_ms=" << RelocateMillis(entry->settleAt - now);
			return;
		}

		// 上一次没读到、这次是重试:只决定"又没读到"时的日志级别。MarkVerifySent 会清掉这个位,先抄下来。
		const bool wasRetry = entry->retryPending;
		if (!tlsPlayerRedis.connected())
		{
			DeferRelocateVerify(*entry, "redis_unavailable", /*firstAttempt=*/!wasRetry, now);
			return;
		}
		const uint32_t gen = relocate_confirm::Table::MarkVerifySent(*entry);
		const std::string ownerEpochKey = player_ownership::OwnerEpochRedisKey(playerId);
		const std::string locationKey = player_ownership::LocationRedisKey(playerId);
		const std::string handoffKey = player_ownership::HandoffRedisKey(playerId);
		// 不能只判 connected():连接正在断开时它仍为真,而命令已经发不出去(理由见 SendHandoffWithdraw 上方的注释),
		// command() 的返回值必须一并检查。脚本串作为一个 %s 参数传入是安全的(同 SendHandoffWithdraw)。
		const int ret = tlsPlayerRedis.command(
			[playerId, seq, gen, wasRetry](hiredis::Hiredis *, redisReply *reply)
			{
				HandleRelocateVerifyReply(playerId, seq, gen, wasRetry, reply);
			},
			"EVAL %s 3 %s %s %s", relocate_confirm::kLuaReadPlacement, ownerEpochKey.c_str(), locationKey.c_str(),
			handoffKey.c_str());
		if (ret != REDIS_OK)
		{
			// 命令没发出去,回调不会来。command() 之后不沿用之前的指针,重新对号;仍是刚才那一条才记推迟。
			relocate_confirm::Entry *unsent = tlsRelocateConfirms.Find(playerId, seq);
			if (unsent != nullptr && relocate_confirm::AcceptsVerifyReply(*unsent, gen))
			{
				DeferRelocateVerify(*unsent, "dispatch_failed", /*firstAttempt=*/!wasRetry, now);
			}
			return;
		}
		// 重试的那几次降为 DEBUG(同 DeferRelocateVerify):Redis 连得上但脚本被拒时(只读副本 / MISCONF / 切主后的旧主)
		// 每条条目每秒重发一次,逐次打 INFO 会把故障期日志淹掉。
		if (wasRetry)
		{
			LOG_DEBUG << "[RelocateConfirm] verify player=" << playerId << " seq=" << seq << " gen=" << gen
					  << " evidence=" << relocate_confirm::EvidenceName(evidence)
					  << " expectation=" << relocate_confirm::ExpectationName(expectation);
		}
		else
		{
			LOG_INFO << "[RelocateConfirm] verify player=" << playerId << " seq=" << seq << " gen=" << gen
					 << " evidence=" << relocate_confirm::EvidenceName(evidence)
					 << " expectation=" << relocate_confirm::ExpectationName(expectation);
		}
	}

	// 有了证据:转入(新一轮)核实并立刻试着读一次。应答认领、传输失败认领、改派没发出去、落地两类共用。
	// 条目已不在时 no-op。读不读、何时读由 SendRelocateVerify 决定(settle 之前可能只是排到 settleAt)。
	void StartRelocateVerify(Guid playerId, uint64_t seq, relocate_confirm::Evidence evidence,
							 relocate_confirm::Expectation expectation, RelocateClock::time_point now)
	{
		relocate_confirm::Entry *entry = tlsRelocateConfirms.Find(playerId, seq);
		if (entry == nullptr)
		{
			return;
		}
		relocate_confirm::Table::BeginVerify(*entry, now, evidence, expectation);
		SendRelocateVerify(playerId, seq, now);
	}

	// kLanding 条目的每拍检查:实体建出来没有、载入是不是被放弃了、等没等过头(relocate_confirm::DecideLanding)。
	// "实体已建出且会话一致"就按 landed_here 结清 —— 它不保证玩家进了场景(目标场景在路由到达前被销毁时,
	// EnterScene 只回一条失败 tip 就返回,实体与会话都已在),这是进场链自己的既有缺口,不在这里收。
	void CheckRelocateLanding(Guid playerId, uint64_t seq, RelocateClock::time_point now)
	{
		using relocate_confirm::LandingAction;
		const relocate_confirm::Entry *entry = tlsRelocateConfirms.Find(playerId, seq);
		if (entry == nullptr || entry->phase != relocate_confirm::Phase::kLanding)
		{
			return;
		}
		const auto playerEntity = tlsEcs.GetPlayer(playerId);
		const bool entityValid = tlsEcs.actorRegistry.valid(playerEntity);
		// 在线条目比快照会话,托管条目比登录身份(托管落点不绑会话),见 RelocateEntryMatchesEntity。
		const bool sessionMatches = entityValid && RelocateEntryMatchesEntity(playerEntity, *entry);
		const bool loadPending = tlsPendingEnterMap.count(playerId) != 0;
		// entry 指针在 switch 之后不再使用:每一支要么结清条目,要么重新 Find。
		switch (relocate_confirm::DecideLanding(entityValid, sessionMatches, entry->reentered, loadPending,
												now >= entry->deadline))
		{
		case LandingAction::kWait:
			return;
		case LandingAction::kResolveLanded:
			ResolveRelocate(playerId, relocate_confirm::Outcome::kLandedHere, relocate_confirm::kVerdictUnread, now);
			return;
		case LandingAction::kResolveSuperseded:
			ResolveRelocate(playerId, relocate_confirm::Outcome::kSuperseded, relocate_confirm::kVerdictUnread, now);
			return;
		case LandingAction::kVerifyAbandoned:
			// 进场路由到过、载入却已不在途(继承标记核对不过 / 载入失败 / 会话在载入中取消):那几条出口只回 tip、不踢线,
			// 踢不踢由这里核实后决定 —— 读到仍指向本节点才踢。
			StartRelocateVerify(playerId, seq, relocate_confirm::Evidence::kLandingAbandoned,
								relocate_confirm::Expectation::kAtThisNode, now);
			return;
		case LandingAction::kVerifyTimeout:
			StartRelocateVerify(playerId, seq, relocate_confirm::Evidence::kLandingTimeout,
								relocate_confirm::Expectation::kAtThisNode, now);
			return;
		case LandingAction::kCount:
			return;
		}
	}

	// DispatchEnterSceneReply 在"实体已不在"分支里问一句:这条应答是不是本次改派的。返回 true = 已认领(调用方直接
	// 返回),false = 不是待确认表的(调用方照原样记一条 INFO)。
	// 认领按关联号精确匹配;回显号为 0(旧版 scene_manager)才退回按 player_id(relocate_confirm::DecideReplyClaim)。
	// 认领之后**只触发核实,从不直接定案**:成功不直接结清(可能是把他放回了正在排空的同一个场景、路由还在路上),
	// 拒绝不直接踢(推路由失败那一类拒绝在回滚没成时等于已放行到别处)。
	// 应答回显的 owner_epoch_after_rollback 只进日志,绝不采纳。
	bool ClaimRelocateEnterSceneReply(Guid playerId, uint64_t replyTag, const ::scene_manager::EnterSceneResponse &resp)
	{
		using relocate_confirm::ClaimAction;
		relocate_confirm::Entry *entry = tlsRelocateConfirms.FindPlayer(playerId);
		const ClaimAction claim = relocate_confirm::DecideReplyClaim(
			entry != nullptr, entry != nullptr ? entry->correlationId : 0,
			entry != nullptr ? entry->phase : relocate_confirm::Phase::kMarkWriting, replyTag);
		if (entry == nullptr || claim == ClaimAction::kNotMine || claim == ClaimAction::kCount)
		{
			return false;
		}
		const uint64_t seq = entry->seq;
		// 号精确匹配的认领才记"本次请求带应答体的完成通知已到"与它的拒绝码(只认第一次,见 Table::MarkCompletion)。
		// 回显号为 0 的退路认领归属不精确(那条应答可能是更早请求的),不记:条目继续按"还有请求结局未定"处理,
		// 只会多等到 settle、读不到时不盲踢。
		if (replyTag != 0)
		{
			relocate_confirm::Table::MarkCompletion(*entry, resp.error_code(), resp.rejected_before_placement_or_route());
		}
		if (claim == ClaimAction::kIgnore)
		{
			// 条目已不在等应答:还没发出(只可能是退路认领)/ 已有证据在核实 / 已落回本节点。结论由已排好的路径给。
			relocate_confirm_stats::Inc(relocate_confirm_stats::Get().replyIgnored);
			LOG_INFO << "[RelocateConfirm] reply ignored player=" << playerId << " seq=" << seq << " corr=" << replyTag
					 << " phase=" << relocate_confirm::PhaseName(entry->phase) << " error_code=" << resp.error_code();
			return true;
		}
		relocate_confirm_stats::Inc(relocate_confirm_stats::Get().replyVerified);
		const relocate_confirm::Evidence evidence = relocate_confirm::EvidenceForReply(resp.error_code());
		if (resp.has_redirect())
		{
			// 改派的目标 zone 就是本 zone,不该被重定向。只留痕,仍按应答码当证据(error_code 为 0 即成功),由核实定案。
			LOG_WARN << "[RelocateConfirm] reply for player=" << playerId << " seq=" << seq << " corr=" << replyTag
					 << " carries a cross-zone redirect, which a same-zone relocate should never get; verifying anyway";
		}
		LOG_INFO << "[RelocateConfirm] reply player=" << playerId << " seq=" << seq << " corr=" << replyTag
				 << " error_code=" << resp.error_code()
				 << " rejected_before_placement_or_route=" << resp.rejected_before_placement_or_route()
				 << " epoch_after_rollback=" << resp.owner_epoch_after_rollback()
				 << " evidence=" << relocate_confirm::EvidenceName(evidence);
		// 必须排在 MarkCompletion 之后:SendRelocateVerify 要读 completionSeen 决定是不是等到 settle 再读。
		StartRelocateVerify(playerId, seq, evidence, relocate_confirm::Expectation::kAtSource, RelocateClock::now());
		return true;
	}

	// DispatchEnterSceneTransportFailure 在"实体已不在"分支里问一句:这次传输失败是不是本次改派的。返回值同上。
	// 只按号精确匹配,没有 player_id 退路(relocate_confirm::DecideTransportFailureClaim)。
	// 传输失败 = **结果未知**:deadline 到期之后 scene_manager 的 handler 仍在跑,可能照样铸造、推路由、回滚。
	// 所以认领后只是换一种证据(kTransportFailed)转核实,而且要等到 settle 才读 —— 此刻读到窗口中间的"已在别处"
	// 会被结清为不踢,随后的回滚把 location 写回源场景,会话就永远挂着。
	bool ClaimRelocateTransportFailure(Guid playerId, uint64_t requestCorrelationId, const std::string &reason)
	{
		using relocate_confirm::ClaimAction;
		relocate_confirm::Entry *entry = tlsRelocateConfirms.FindPlayer(playerId);
		const ClaimAction claim = relocate_confirm::DecideTransportFailureClaim(
			entry != nullptr, entry != nullptr ? entry->correlationId : 0,
			entry != nullptr ? entry->phase : relocate_confirm::Phase::kMarkWriting, requestCorrelationId);
		if (entry == nullptr || claim == ClaimAction::kNotMine || claim == ClaimAction::kCount)
		{
			return false;
		}
		const uint64_t seq = entry->seq;
		relocate_confirm_stats::Inc(relocate_confirm_stats::Get().transportFailed);
		// **不**记 MarkCompletion:传输失败是"结果未知",不是结局。记成"已完成"的话,条目随后若被一条外来的同会话
		// 路由带进落地、载入又被放弃,重新核实时证据已换成 kLandingAbandoned,RequestOutcomeUnsettled 又为假,
		// "settle 之前不读、不提前踢、读不到不盲踢"三道保护就全没了 —— 而 scene_manager 的 handler 此刻可能正要把他
		// 放到别处。completionSeen 保持为假:落地路径上的核实同样等到 settle,读不到时放弃而不是盲踢。
		if (claim == ClaimAction::kIgnore)
		{
			// 条目已不在等完成通知(例如进场路由已先把他带回本节点):只记一笔,结论由已排好的路径给。
			LOG_INFO << "[RelocateConfirm] transport failure ignored player=" << playerId << " seq=" << seq
					 << " corr=" << requestCorrelationId << " phase=" << relocate_confirm::PhaseName(entry->phase) << " ("
					 << reason << ")";
			return true;
		}
		LOG_WARN << "[RelocateConfirm] transport failure player=" << playerId << " seq=" << seq << " corr=" << requestCorrelationId
				 << " (" << reason << "); outcome unknown, verifying after settle";
		StartRelocateVerify(playerId, seq, relocate_confirm::Evidence::kTransportFailed,
							relocate_confirm::Expectation::kAtSource, RelocateClock::now());
		return true;
	}
} // namespace

void PlayerLifecycleSystem::HandlePlayerAsyncLoadFailed(Guid playerId, PlayerLoadFailureReason reason)
{
	// 新号的初始行由建角事务写好。没有写权行也不能当成新号,否则路由错误会凭空造一份空存档覆盖玩家资产。
	// 与库故障共用失败通知与清 pending,始终不构造空存档。
	LOG_ERROR << "HandlePlayerAsyncLoadFailed: load failed for player " << playerId
			  << " reason=" << (reason == PlayerLoadFailureReason::kDataNotFound ? "data_not_found" : "store_error");

	auto pendingIt = tlsPendingEnterMap.find(playerId);
	if (pendingIt != tlsPendingEnterMap.end())
	{
		const SessionId sessionId = pendingIt->second.enterInfo.session_id();
		// 托管落点没有在场的客户端,也没有预登记会话:不推、不擦。载入放弃后角色不在任何节点上,数据还在盘上,
		// 重新登录照常载入,月卡到期后由租约到期的会话结束释放收尾(player-connection-lost-hold.md §4.2)。
		if (pendingIt->second.hostedPlacement)
		{
			LOG_WARN << "[HostedPlacement] load of hosted player " << playerId
					 << " failed; the character is not on any node until the next login (data stays on disk)";
		}
		else if (sessionId != 0)
		{
			// Best-effort tip; safe even if the gate session is already gone.
			SendTipToPendingSession(sessionId, pendingIt->second.gateInstanceId, playerId, kEnterSceneFailed);
			// 只擦仍属于本玩家的预登记映射(scene-enter-session-fence.md §5.6)。
			EraseSessionMappingIfOwned(sessionId, playerId);
		}
		// 载入放弃:不补写标记(M7 已退役,见 exit_release_mark.h A2′ 一节)。
		tlsPendingEnterMap.erase(pendingIt);
	}
	ForgetPlayerStoreIfNotHeld(playerId);
}

void PlayerLifecycleSystem::HandlePlayerAsyncLoaded(Guid playerId, const PlayerAllData &message)
{
	LOG_INFO << "HandlePlayerAsyncLoaded: Loading player " << playerId;

	// Consume the pending enter info. If absent, the load was orphaned.
	auto pendingIt = tlsPendingEnterMap.find(playerId);
	if (pendingIt == tlsPendingEnterMap.end())
	{
		LOG_WARN << "HandlePlayerAsyncLoaded: no pending enter info for player " << playerId << ", skipping";
		return;
	}
	if (!RoleAdmissionSystem::Allows(playerId, pendingIt->second.roleAdmissionGeneration, pendingIt->second.ownerRevision))
	{
		// 世代已不可激活(交易封存 / 被更新世代取代)时保留上下文到真实GET/A2回调结束，由 Tick 排空
		// (DrainInadmissiblePendingEntry)，不能让迟到载入激活资产。
		return;
	}

	// If the session was erased during async load (e.g. client disconnected
	// and ExitGame arrived before load completed), skip entity creation.
	// 还要求映射到本玩家(scene-enter-session-fence.md §5.4):gate 重启后同号会话可能已被别的玩家占用,
	// 那时预登记已被覆盖,这次载入同样作废。待入场上下文只会被入场栅栏放行的请求覆盖,所以走到下面的
	// 永远是已放行的最高代次;建出的实体随后在 EnterScene 里再复核一次。
	// 托管落点不预登记会话(没有客户端,不存在"载入期间断线"),跳过这一步:它的上下文只会被入场栅栏放行的更新的登录覆盖。
	const SessionId pendingSessionId = pendingIt->second.enterInfo.session_id();
	const auto pendingSessionIt = SessionMap().find(pendingSessionId);
	if (!pendingIt->second.hostedPlacement && pendingSessionId != 0 &&
		(pendingSessionIt == SessionMap().end() || pendingSessionIt->second != playerId))
	{
		LOG_INFO << "HandlePlayerAsyncLoaded: session " << pendingSessionId
		         << " cancelled during async load for player " << playerId << ", skipping";
		// 载入放弃:不补写标记(M7 已退役,见 exit_release_mark.h A2′ 一节)。
		tlsPendingEnterMap.erase(pendingIt);
		return;
	}

	// 存档必须带本玩家 ID。缺失或串号不能据异步 key 补成新号,
	// 否则损坏的旧存档会进入 registration_timestamp 首次注册分支并覆盖真实资产。
	if (playerId == kInvalidGuid || message.player_database_data().player_id() != playerId)
	{
		LOG_ERROR << "HandlePlayerAsyncLoaded: save identity does not match the current player, refusing to load player=" << playerId;
		HandlePlayerAsyncLoadFailed(playerId, PlayerLoadFailureReason::kStoreError);
		return;
	}

	// A2′ 闸门(§12.6.3 第三步,M10 三态):只认"针对本 ctx.ownerEpoch 的那一次核对回了 0"。
	// 不对 enter_gs_type == 0 fail-open:首登与重登走同一道闸。
	{
		auto &fenceConfirm = pendingIt->second.fenceConfirm;
		switch (exit_release_mark::DecideFenceConfirmGate(pendingIt->second.ownerEpoch, fenceConfirm.targetEpoch,
													 fenceConfirm.phase))
		{
		case exit_release_mark::FenceConfirmGateDecision::kProceed:
			break;
		case exit_release_mark::FenceConfirmGateDecision::kWait:
			// 应答未到 / 等重发:暂存载入结果,由应答(或重发后的应答)回来重走本函数;截止时刻到了由
			// RetryFenceConfirms 拒绝。待入场条目保留,期间的重连照常覆盖上下文、沿用核对状态。
			fenceConfirm.stashedLoad = std::make_shared<const PlayerAllData>(message);
			LOG_INFO << "HandlePlayerAsyncLoaded: player " << playerId << " loaded; waiting for the fence confirm (A2')"
					 << " of owner_epoch " << pendingIt->second.ownerEpoch << " before creating the entity";
			return;
		case exit_release_mark::FenceConfirmGateDecision::kRefuse:
		default:
			RefuseEntryOnFenceConfirm(playerId, "no fence confirm for this owner_epoch");
			return;
		}
	}

	PlayerEnterContext ctx = std::move(pendingIt->second);
	tlsPendingEnterMap.erase(pendingIt);

	InitPlayerFromAllData(message, ctx);
}

void PlayerLifecycleSystem::HandlePlayerAsyncSaved(Guid playerId, PlayerAllData &message)
{
	// 每次存盘落地都会走到这里,2026-10-20 起降为 DEBUG(演练取证见 cross-zone-failure-test-runbook §3.1)。
	LOG_DEBUG << "HandlePlayerAsyncSaved: Saving complete for player: " << playerId;

	// TODO: When should session be deleted?

	auto playerEntity = tlsEcs.GetPlayer(playerId);

	// ── 归属交接(CZ-5,跨 zone 传送 / 同 zone 跨节点换图):必须排在所有既有分支之前 ──
	// 这次落地就是"源已落盘"那道门的凭证:从这里开始才允许写 handoff 标记、再请求
	// scene_manager 放行。顺序反了(先请求后落盘)目标 zone 会读到旧数据 —— 与紧急疏散
	// "先存盘后改派"是同一条纪律。
	//
	// 退出优先于传送:实体若同时带 UnregisterPlayer(客户端在传送发起后断线 / 主动退出),
	// 传送意图作废、走下面的正常退出收尾。否则这里起了交接,而退出那条链又永远等不到
	// 第二次回调,实体会以冻结态悬挂。
	bool travelHandoffPending = false;
	// 退出被取代或意图缺失:落地的这一笔是退出存盘,实体却留下了。
	bool exitAbandoned = false;
	if (tlsEcs.actorRegistry.valid(playerEntity) &&
		tlsEcs.actorRegistry.any_of<PlayerTravelHandoffComp>(playerEntity))
	{
		if (tlsEcs.actorRegistry.any_of<UnregisterPlayer>(playerEntity))
		{
			// 先抄后摘(与 FinishExitAfterPersist 同一写法):交接若已发起(HandleExitGameNode 的 M4 分支在
			// requestedAtMs != 0 时不内联收尾、等的就是这次落地),"{markEpoch}:{requestedAtMs}" 标记已写,
			// 组件一摘 FinishExitAfterPersist 就再也看不到它,必须在这里撤回;否则旧资格与标记一直有效到 300s TTL
			// 或下一次入场登记,换手门会凭它放行不经本节点的跨节点落点。理由详见 FinishExitAfterPersist,
			// 那里也说明了 scene_manager 回滚转写出来的 "E+2:t" 为什么会被一并删掉且无害、为什么不许改成无条件 DEL。
			const auto &travelIntent = tlsEcs.actorRegistry.get<PlayerTravelHandoffComp>(playerEntity);
			const auto holderFence = travelIntent.holderFence;
            const auto publishedFence = travelIntent.publishedFence.empty() ? holderFence : travelIntent.publishedFence;
            const uint64_t handoffMarkEpoch = travelIntent.markEpoch;
			const uint64_t handoffRequestedAtMs = travelIntent.requestedAtMs;
			const bool handoffMarkWritten = handoffMarkEpoch != 0 && handoffRequestedAtMs != 0;
			LOG_WARN << "HandlePlayerAsyncSaved: player " << playerId
					 << " is exiting; dropping in-flight zone travel intent (exit wins)"
					 << " handoff_mark_written=" << handoffMarkWritten;
			travel_handoff_stats::Inc(travel_handoff_stats::Get().exitWins);
			tlsEcs.actorRegistry.remove<PlayerTravelHandoffComp>(playerEntity);
			if (!RoleAdmissionSystem::IsSealed(playerId)) tlsEcs.actorRegistry.remove<PlayerFrozenComp>(playerEntity);
			if (!holderFence.empty())
			{
				WithdrawHandoffMark(playerId, handoffMarkEpoch, handoffRequestedAtMs, "exit wins", holderFence, publishedFence);
				// 交接组件已摘,FinishExitAfterPersist 看不到它了:记在意图组件上,让 A1′ 不写断线释放标记(M11)。
				if (auto *exitIntent = tlsEcs.actorRegistry.try_get<PlayerExitIntentComp>(playerEntity))
				{
					exitIntent->travelHandoffMarkIssued = true;
				}
			}
		}
		else
		{
			travelHandoffPending = true;
		}
	}

	if (travelHandoffPending)
	{
		// 实体保留(冻结)直到 EnterScene 应答:放行 → 销毁;未成 → 解冻。
		// 快照仍在函数末尾更新,交接未成后快路径判定才正确。
		BeginTravelHandoff(playerId);
	}
	// 这里原先还有一条"只带 PlayerFrozenComp 就挂起、等 ACK 或 reaper 来解"的分支,属于已下线的
	// player_migrate 搬数据链(CZ-1)。现在 Frozen 只与 PlayerTravelHandoffComp 成对出现,上面已处理;
	// 留着那条分支,任何漏摘 Frozen 的实体退出时都会永久悬挂(ACK 与 reaper 都没了)。
	//
	// any_of 对陈旧句柄安全返回 false;先 valid 仍用于保护后续退出 / 重存中的实际写入。
	else if (tlsEcs.actorRegistry.valid(playerEntity) &&
			 tlsEcs.actorRegistry.any_of<UnregisterPlayer>(playerEntity))
	{
		// Detect saves that outran the player_locator reconnect lease (30s).
		// See todo.md #280, layer 3. logout_initiated_ms is stamped in
		// HandleExitGameNode; default value 0 from older proto runs is treated
		// as "unknown" and silently skipped.
		const auto& unregisterTag = tlsEcs.actorRegistry.get<UnregisterPlayer>(playerEntity);
		const int64_t logoutMs = unregisterTag.logout_initiated_ms();
		if (logoutMs > 0)
		{
			constexpr int64_t kReconnectLeaseMs = 30 * 1000;
			const int64_t elapsedMs = TimeSystem::NowMillisecondsUTC() - logoutMs;
			// 每次退出只打一条(意图组件上的 leaseOverrunWarned):Z1 修复后一次退出可能落地多次,
			// 不去重的话帮会值班 LogQL 的计数会从"事件数"变成"落地数"(§12.6.9 承诺保留的是原文与口径)。
			// 意图组件缺失(成对约定被破坏,下面 fail-closed)时无处去重,照旧打。
			auto *warnIntent = tlsEcs.actorRegistry.try_get<PlayerExitIntentComp>(playerEntity);
			const bool alreadyWarned = warnIntent != nullptr && warnIntent->leaseOverrunWarned;
			if (elapsedMs > kReconnectLeaseMs && !alreadyWarned)
			{
				if (warnIntent != nullptr)
				{
					warnIntent->leaseOverrunWarned = true;
				}
				exit_persist_stats::Inc(exit_persist_stats::Get().saveOutranLease);
				LOG_WARN << "HandlePlayerAsyncSaved: save outran reconnect lease for player "
						 << playerId << " — elapsed_ms=" << elapsedMs
						 << " lease_ms=" << kReconnectLeaseMs
						 << " (cross-node re-login during this window may have read stale data)";
			}
		}

		// ── Z1 修复(cross-zone-scene-travel.md §12.6.3 第一步)──────────────────────────────
		// 旧判据"快照里的会话仍在 SessionMap 里、映射到本玩家 → 重连已取代退出"是错的:HandleExitGameNode
		// 从不解绑会话,查到的就是退出会话本身,于是每一次真写盘的正常断线都被判成"被取代",实体成了
		// 僵尸(2026-09-06 实跑日志 "ignoring stale UnregisterPlayer … live session <退出会话>")。
		// 判定顺序:1 被取代 → 2 意图缺失(fail-closed)→ 3 收敛才销毁 → 4 不收敛则重存。
		auto *exitIntent = tlsEcs.actorRegistry.try_get<PlayerExitIntentComp>(playerEntity);

		// 1. 被取代:当前会话 ≠ 退出那一刻的会话,且它在 SessionMap 里映射到本玩家。正常重连在 EnterScene
		//    第 0 步就摘了标记、走不到这里,这是纵深防御。保留实体、摘两件退出标记;快照照常在函数末尾
		//    更新(这份字节确实落了盘,旧实现在这里 return、连快照都不更新)。
		if (exitIntent != nullptr)
		{
			SessionId currentSession = kInvalidSessionId;
			if (const auto *snapshot = tlsEcs.actorRegistry.try_get<PlayerSessionSnapshotComp>(playerEntity))
			{
				currentSession = snapshot->gate_session_id();
			}
			const auto sessionIt = SessionMap().find(currentSession);
			const bool mappedToPlayer = sessionIt != SessionMap().end() && sessionIt->second == playerId;
			if (player_exit::IsSupersedingSession(currentSession, exitIntent->sessionAtExit, mappedToPlayer))
			{
				LOG_WARN << "HandlePlayerAsyncSaved: exit of player " << playerId
						 << " superseded by a newer session " << currentSession
						 << " (session at exit " << exitIntent->sessionAtExit
						 << ", cause=" << player_exit::ExitCauseName(exitIntent->cause)
						 << "); keeping the entity (metric=exit_superseded)";
				exit_persist_stats::Inc(exit_persist_stats::Get().superseded);
				tlsEcs.actorRegistry.remove<UnregisterPlayer, PlayerExitIntentComp>(playerEntity);
				exitIntent = nullptr;
				exitAbandoned = true;
			}
		}
		// 2. 意图缺失:UnregisterPlayer 只在 HandleExitGameNode 里与意图组件成对挂,缺失说明成对约定被破坏。
		//    分不清是不是被取代、也不知道内存与盘上差多少,销毁可能踢掉活玩家或丢掉差额(§12.6.4 M9)。
		//    fail-closed 沿用旧行为:保留实体、摘 UnregisterPlayer(停机 drain 会对它重新发起退出)。
		else
		{
			LOG_ERROR << "HandlePlayerAsyncSaved: exiting player " << playerId
					  << " has UnregisterPlayer but no PlayerExitIntentComp; keeping the entity and dropping the"
					  << " unregister tag instead of destroying it (fail-closed, metric=exit_intent_missing)";
			exit_persist_stats::Inc(exit_persist_stats::Get().intentMissing);
			tlsEcs.actorRegistry.remove<UnregisterPlayer>(playerEntity);
			exitAbandoned = true;
		}

		if (exitIntent != nullptr)
		{
			// 3. 收敛判定(M1 "比对后才销毁"):落地的 payload 未必等于此刻的内存 —— 存盘在途期间的改动
			//    (停机期间照收的客户端操作、战斗结算,存盘结果未决后重试造成的新旧颠倒)今天靠僵尸的周期存盘补回,
			//    改成"落地即销毁"会让它们永久丢失。所以只在"刚落地的就是当前内存"时才销毁。
			PlayerAllData current;
			if (!MarshalPlayerForSave(playerEntity, playerId, current))
			{
				LOG_ERROR << "HandlePlayerAsyncSaved: persisted component missing for exiting player " << playerId
						  << "; discarding without persisting (metric=save_marshal_refused)";
				DestroyDeposedPlayer(playerId, "exit_save_refused");
				return;
			}
			const bool payloadCurrent = player_exit::IsPersistedPayloadCurrent(message, current);
			// 在落地回调里这个值恒为 false(OnPlayerStoreSaveDone 只在没有排队快照时走回调),收敛实际只看 payloadCurrent。
			// 仍然传入,只为与回调之外的收尾口(HandleExitGameNode 快路径 / rekick)共用 DecideAfterPersist 这一把尺子;
			// 日志里的 unsettled_save= 在这里恒为 0。
			const bool unsettledSave = HasUnsettledPlayerSave(playerId);
			switch (player_exit::DecideAfterPersist(payloadCurrent, unsettledSave, exitIntent->resaveRounds,
													player_exit::kMaxExitResaveRounds))
			{
			case player_exit::AfterPersistDecision::kFinish:
				LOG_INFO << "Player marked for unregistration: " << playerId
						 << " (cause=" << player_exit::ExitCauseName(exitIntent->cause)
						 << ", resave_rounds=" << static_cast<uint32_t>(exitIntent->resaveRounds) << ")";
				// 已提交的就是当前内存。快照先换成它再收尾:收尾时补发收件箱确认、补寄待寄邮件,拿快照当「已提交」的证据;
				// 还停在上一份的话,退出这一笔才写进去的条目会被当成没落盘。
				tlsEcs.actorRegistry.get_or_emplace<PlayerLastPersistedSnapshotComp>(playerEntity).Replace(message);
				FinishExitAfterPersist(playerId);
				return;
			case player_exit::AfterPersistDecision::kResave:
			{
				// 4. 不收敛:先把快照更新为刚落地的这份(它确实已在盘上),再存一次当前内存;保留
				//    UnregisterPlayer 与意图组件,等下一次落地再判。
				++exitIntent->resaveRounds;
				exit_persist_stats::Inc(exit_persist_stats::Get().resave);
				LOG_INFO << "HandlePlayerAsyncSaved: exiting player " << playerId
						 << " changed while its exit save was in flight (payload_current=" << payloadCurrent
						 << " unsettled_save=" << unsettledSave << "); re-saving before destroying, round "
						 << static_cast<uint32_t>(exitIntent->resaveRounds) << "/"
						 << static_cast<uint32_t>(player_exit::kMaxExitResaveRounds) << " (metric=exit_resave)";
				tlsEcs.actorRegistry.get_or_emplace<PlayerLastPersistedSnapshotComp>(playerEntity).Replace(message);
				const auto saveResult = SavePlayerImpl(playerEntity, /*allowSkipWhenPersisted=*/true);
				if (saveResult == SaveResult::kQueued)
				{
					return; // 等这次存盘的落地回调
				}
				if (saveResult != SaveResult::kAlreadyPersisted)
				{
					if (saveResult == SaveResult::kRejected)
					{
						DestroyDeposedPlayer(playerId, "exit_save_refused");
						return;
					}
					LOG_ERROR << "HandlePlayerAsyncSaved: exit re-save did not establish persistence for player "
							  << playerId << "; keeping the entity and exit intent";
					return;
				}
				// 此时已明确判定"盘上已是同一份"。还有未落地的存盘就等它的落地回调;
				// 否则盘上此刻就是当前内存,直接收尾。(本分支在落地回调里,下面的查询恒为 false;
				// 留着是防御:将来若有回调之外的调用方走到这里,仍然 fail-closed。)
				if (HasUnsettledPlayerSave(playerId))
				{
					LOG_INFO << "HandlePlayerAsyncSaved: exiting player " << playerId
							 << " has an unsettled save; finishing exit when it lands";
					return;
				}
				LOG_INFO << "Player marked for unregistration: " << playerId
						 << " (converged on re-save, cause=" << player_exit::ExitCauseName(exitIntent->cause) << ")";
				// 快照在上面已 Replace 过。
				FinishExitAfterPersist(playerId);
				return;
			}
			case player_exit::AfterPersistDecision::kRetainExhausted:
			default:
				// 重存到上限仍不收敛:还有别的东西在持续改这个实体。fail-closed 保留实体与两件退出标记,
				// 不销毁、不丢差额;IsPlayerExitPending 保持为真。出口:之后的任何一次落地(例如周期存盘)只要收敛了
				// 照样收尾;再来一次退出请求(停机 exitAllPlayers / s2s LeaveScene / 排空)会补发一次存盘
				// (HandleExitGameNode 的"已在退出中"分支);都不收敛时停机由 Node 的有界 drain 看门狗裁决;
				// 保留期间玩家若在别处玩过又被派回本节点,由 DiscardDeposedEntityOnReentry 丢弃重载、不复用。
				// 快照照常在函数末尾更新。
				LOG_ERROR << "HandlePlayerAsyncSaved: exiting player " << playerId << " did not converge after "
						  << static_cast<uint32_t>(exitIntent->resaveRounds)
						  << " re-save round(s) (payload_current=" << payloadCurrent
						  << " unsettled_save=" << unsettledSave
						  << "); keeping the entity, the node drain watchdog decides (metric=exit_resave_capped)";
				exit_persist_stats::Inc(exit_persist_stats::Get().resaveExhausted);
				break;
			}
		}
	}

	// Update last-persisted snapshot (todo.md #204 / #226 slice B).
	// Successful save (go/db Save returned COMMITTED / EQUAL) means the bytes
	// in `message` are now what the player_store TiDB transaction committed
	// (player data no longer lives in Redis); record them so the next SavePlayer can do a
	// dirty-equality fast-path check. Skip if the entity was already
	// destroyed above (UnregisterPlayer + DestroyPlayer path) — there's
	// nothing to attach the component to.
	if (tlsEcs.actorRegistry.valid(playerEntity))
	{
		auto& snap = tlsEcs.actorRegistry.get_or_emplace<PlayerLastPersistedSnapshotComp>(playerEntity);
		snap.Replace(message);
		// 新路径:这一笔带着 release 提交了,玩家却还在这里,写一笔把 released 清掉(同 EnterScene 取消退出)。
		if (exitAbandoned)
		{
			SavePlayerImpl(playerEntity, /*allowSkipWhenPersisted=*/true);
		}
	}

	// player_locator lease handles reconnect gating via Redis TTL.
}

// ── 入场会话栅栏的粘合(纯判定与组件见 enter_fence.h;设计 docs/design/scene-enter-session-fence.md §5)──
namespace
{
	using EnterIdentities = std::array<enter_fence::Identity, enter_fence::kIdentitySourceCount>;

	constexpr std::size_t IdentityIndex(enter_fence::IdentitySource source)
	{
		return static_cast<std::size_t>(source);
	}

	// 实体这一处的当前身份(§5.1 第 1 处):PlayerLoginIdentityComp;没有该组件(旧版实体、还没走过 EnterScene 第 1 步的
	// 实体)时退回快照会话、代次 0、gate 实例未知。实体无效时 exists = false。gateInstanceId 借用组件里的字符串,只在当次判定里用。
	enter_fence::Identity CurrentEntityIdentity(entt::entity player)
	{
		enter_fence::Identity identity;
		if (!tlsEcs.actorRegistry.valid(player))
		{
			return identity;
		}
		identity.exists = true;
		if (const auto *login = tlsEcs.actorRegistry.try_get<PlayerLoginIdentityComp>(player))
		{
			identity.sessionId = login->sessionId;
			identity.loginGeneration = login->loginGeneration;
			identity.gateInstanceId = login->gateInstanceId;
		}
		else if (const auto *snapshot = tlsEcs.actorRegistry.try_get<PlayerSessionSnapshotComp>(player))
		{
			identity.sessionId = snapshot->gate_session_id();
		}
		return identity;
	}

	// 一名玩家在本节点上的三处当前身份,按 enter_fence::IdentitySource 的顺序。只读。
	EnterIdentities CollectEnterIdentities(Guid playerId)
	{
		EnterIdentities identities{};
		identities[IdentityIndex(enter_fence::IdentitySource::kEntity)] = CurrentEntityIdentity(tlsEcs.GetPlayer(playerId));
		if (const auto pendingIt = tlsPendingEnterMap.find(playerId); pendingIt != tlsPendingEnterMap.end())
		{
			auto &pending = identities[IdentityIndex(enter_fence::IdentitySource::kPending)];
			pending.exists = true;
			pending.sessionId = pendingIt->second.enterInfo.session_id();
			pending.loginGeneration = pendingIt->second.loginGeneration;
			pending.gateInstanceId = pendingIt->second.gateInstanceId;
		}
		if (const relocate_confirm::Entry *entry = tlsRelocateConfirms.FindPlayer(playerId))
		{
			auto &relocate = identities[IdentityIndex(enter_fence::IdentitySource::kRelocateEntry)];
			relocate.exists = true;
			relocate.sessionId = entry->sessionId;
			relocate.loginGeneration = entry->loginGeneration;
			relocate.gateInstanceId = entry->gateInstanceId;
		}
		return identities;
	}

	// 只给拒绝日志用(拒绝是低频事件,拼字符串不在热路径上):"会话/代次",gate 实例已知时再接 "@实例",不存在为 "none"。
	std::string FormatEnterIdentity(const enter_fence::Identity &identity)
	{
		if (!identity.exists)
		{
			return "none";
		}
		std::string text = std::to_string(identity.sessionId) + "/" + std::to_string(identity.loginGeneration);
		if (!identity.gateInstanceId.empty())
		{
			text += '@';
			text += identity.gateInstanceId;
		}
		return text;
	}

	std::string FormatEnterIdentities(const EnterIdentities &identities)
	{
		std::string text;
		for (std::size_t i = 0; i < identities.size(); ++i)
		{
			if (i != 0)
			{
				text += ' ';
			}
			text += enter_fence::kIdentitySourceNames[i];
			text += '=';
			text += FormatEnterIdentity(identities[i]);
		}
		return text;
	}

	// 托管落点入场之后重建断线托管(docs/design/player-connection-lost-hold.md §4.2),只由 EnterScene 第 3.0 步调用。
	// 与 HandleClientConnectionLost 判定为 kHold 时的动作同一组,少两步:不停步(刚放进场景,队形下一 tick 再驱动)、
	// 不请求关键进度存盘(新实体刚从盘上认领载入;同节点换图的实体本来就在保留中,不走到这里)。
	// 已在保留中的不动:同节点换图时保留随实体留着,计时与月卡状态不重来。
	// 实体绑着活会话时不建(纵深防御,按构造走不到:入场栅栏只放行与实体同一次登录的托管落点,而有活会话的实体
	// 登录身份比断开的那次新)—— 有客户端在场就不是离线托管。
	void EnterHostedHold(entt::entity player, SessionId lostSessionId, uint64_t lostLoginGeneration)
	{
		auto &registry = tlsEcs.actorRegistry;
		if (!registry.valid(player) || registry.any_of<PlayerConnectionLostComp>(player))
		{
			return;
		}
		const auto *guid = registry.try_get<PlayerGuidComp>(player);
		const Guid playerId = guid != nullptr ? guid->value : kInvalidGuid;
		if (playerId == kInvalidGuid)
		{
			return;
		}
		if (HasLiveGateSession(player, playerId))
		{
			LOG_WARN << "[HostedPlacement] player " << playerId
					 << " has a live gate session; not rebuilding the offline hold (session=" << lostSessionId << ")";
			return;
		}
		// 断线时还在等的建镜像不再自动进场,与 HandleClientConnectionLost 同口径(新实体不会有,同节点的已摘)。
		registry.remove<PlayerMirrorCreateInFlightComp>(player);
		registry.emplace<PlayerConnectionLostComp>(
			player, PlayerConnectionLostComp{connection_lost_hold::Clock::now(), lostSessionId, lostLoginGeneration});
		EnsureConnectionLostHoldTimer();
		// 查挂机月卡:有效就接着托管(不按 25 秒窗口退出),第一次确认时由服务器开启组队跟随;结果回来之前按普通窗口计。
		AfkHostingSystem::Probe(player);

		auto &counters = tlsConnectionLostHoldCounters;
		++counters.hostedArrived;
		LOG_INFO << "[ConnectionLostHold] hosted placement arrived for player " << playerId
				 << "; holding it as an offline character (lost_session=" << lostSessionId
				 << " lost_login_generation=" << lostLoginGeneration << " hosted_arrived_total=" << counters.hostedArrived << ")";
	}

	// 复用本节点实体的这次入场是不是换了客户端:与 EnterScene 第 1 步判「换会话」同一口径(会话号不同、gate 实例不同、
	// 代次更新)。托管落点与不带会话的入场不算。是的话复用之前先认领一次写权(HandleEnterGameNode 第 4 步)。
	// 要在 HandleEnterGameNode 第 2 步之前判:旧版实体没有登录身份组件,退回的快照会话第 2 步就被置无效了。
	bool EntrySwitchesClient(entt::entity player, const PlayerEnterContext &ctx)
	{
		const SessionId sessionId = ctx.enterInfo.session_id();
		if (ctx.hostedPlacement || !player_exit::IsBoundSession(sessionId))
		{
			return false;
		}
		const enter_fence::Identity identity = CurrentEntityIdentity(player);
		return identity.sessionId != sessionId || !enter_fence::SameGateInstance(identity.gateInstanceId, ctx.gateInstanceId) ||
			ctx.loginGeneration > identity.loginGeneration;
	}

	// 把这次入场的登记(世代、归属修订、交接资格 H)装到实体上。登记在 SQL 与 Redis 里已经换成这一次的
	// (RoleAdmissionSystem::RequestEnter),实体跟上只是承认事实。owner_epoch 不在这里采纳:它是写权,要等认领或入场来定。
	// 两处调用:复用之前等认领的那一支(HandleEnterGameNode 第 4 步)与每一次入场(EnterScene)。
	void AdoptRoleAdmission(entt::entity player, Guid playerId, const PlayerEnterContext &ctx)
	{
		auto &registry = tlsEcs.actorRegistry;
		auto &admission = registry.get_or_emplace<PlayerRoleAdmissionComp>(player);
		admission.generation = ctx.roleAdmissionGeneration;
		admission.ownerRevision = ctx.ownerRevision;
		if (ctx.ownerEpoch == 0)
		{
			return; // 上游没填归属(旧版 gate / scene_manager),也就没有资格可装,实体手里的不动。
		}
		auto &owner = registry.get_or_emplace<PlayerOwnerEpochComp>(player);
		if (owner.handoffFence == ctx.handoffFence)
		{
			return;
		}
		// Redis 新 H 已原子撤销旧资格；迟到回调靠 holder 原文判定，不能再修改复用实体。
		registry.remove<PlayerTravelHandoffComp>(player);
		if (!RoleAdmissionSystem::IsSealed(playerId))
		{
			registry.remove<PlayerFrozenComp>(player);
		}
		owner.handoffFence = ctx.handoffFence;
	}
} // namespace

enter_fence::Verdict PlayerLifecycleSystem::JudgeEnter(Guid playerId, SessionId sessionId, uint64_t loginGeneration,
													   std::string_view gateInstanceId)
{
	const EnterIdentities identities = CollectEnterIdentities(playerId);
	return enter_fence::DecideAll(identities, sessionId, loginGeneration, gateInstanceId);
}

bool PlayerLifecycleSystem::IsStaleGateInstance(Guid playerId, SessionId sessionId, std::string_view gateInstanceId)
{
	// 先看待入场条目,再看实体。两者只在换了客户端的复用等认领时并存(IsReuseClaimPending):那时待入场条目是刚放行的新登录,
	// 同号会话(gate 以同一 node_id 重启后序号从头发)要按它记下的实例认;按实体上那次旧登录认,新客户端反被判成陈旧的。
	if (const auto pendingIt = tlsPendingEnterMap.find(playerId);
		pendingIt != tlsPendingEnterMap.end() && pendingIt->second.enterInfo.session_id() == sessionId)
	{
		return !enter_fence::SameGateInstance(pendingIt->second.gateInstanceId, gateInstanceId);
	}
	const auto player = tlsEcs.GetPlayer(playerId);
	if (player == entt::null)
	{
		return false;
	}
	const auto *identity = tlsEcs.actorRegistry.try_get<PlayerLoginIdentityComp>(player);
	return identity != nullptr && identity->sessionId == sessionId &&
		!enter_fence::SameGateInstance(identity->gateInstanceId, gateInstanceId);
}

bool PlayerLifecycleSystem::EraseSessionMappingIfOwned(SessionId sessionId, Guid playerId)
{
	auto &sessions = SessionMap();
	const auto sessionIt = sessions.find(sessionId);
	if (sessionIt == sessions.end())
	{
		return false;
	}
	if (sessionIt->second != playerId)
	{
		// 同号会话已属于别的玩家(gate 同 node_id 重启后会话序号从头发)。擦掉的话那名玩家"在线但无法操作"。
		LOG_WARN << "EraseSessionMappingIfOwned: session " << sessionId << " now belongs to player " << sessionIt->second
				 << "; not erasing it on behalf of player " << playerId;
		return false;
	}
	sessions.erase(sessionIt);
	return true;
}

void PlayerLifecycleSystem::RecordLoginIdentity(entt::entity player, SessionId sessionId, uint64_t loginGeneration,
												std::string_view gateInstanceId)
{
	if (!tlsEcs.actorRegistry.valid(player))
	{
		return;
	}
	auto &identity = tlsEcs.actorRegistry.get_or_emplace<PlayerLoginIdentityComp>(player);
	// 会话无效(0 / kInvalidSessionId)时保留原会话号与实例:没有会话的入场不改变"当前是谁"。代次只升不降(G4 允许落后,
	// 但本节点已放行过的最高值不能被同会话的旧值拉低)。
	// gate 实例跟着会话走:换了会话就换成这次的实例(未知也照写,旧会话的实例对新会话不成立);同一会话只在带来了已知实例时改 ——
	// 托管落点等不经 gate 连接的入场不带实例,不能把已知实例抹成未知(那会让老进程同号的迟到入场重新按会话号放行)。
	if (player_exit::IsBoundSession(sessionId))
	{
		if (identity.sessionId != sessionId || !gateInstanceId.empty())
		{
			identity.gateInstanceId = gateInstanceId;
		}
		identity.sessionId = sessionId;
	}
	identity.loginGeneration = std::max(identity.loginGeneration, loginGeneration);
}

PlayerLifecycleSystem::EnterGameNodeOutcome PlayerLifecycleSystem::HandleEnterGameNode(Guid playerId,
																					   PlayerEnterContext ctx)
{
	const SessionId sessionId = ctx.enterInfo.session_id();
	// 托管落点(ctx.hostedPlacement)的会话号只是断开那次登录的身份:栅栏照常拿它比,提示一律不推(没有在场的客户端)。
	const SessionId notifySessionId = ctx.NotifiableSessionId();
	if (!RoleAdmissionSystem::Allows(playerId, ctx.roleAdmissionGeneration, ctx.ownerRevision))
	{
		RejectRoleAdmission(playerId, notifySessionId, ctx.gateInstanceId);
		return EnterGameNodeOutcome::kRejected;
	}

	// 0. 入场会话栅栏(scene-enter-session-fence.md §5.2 / §5.3):只读、排在一切处置之前。被拒的请求不碰当前会话、
	//    待入场上下文、改派票据与待确认条目;只给**请求自己的会话**推 kEnterSceneFailed —— 陈旧会话多半已被踢,
	//    会话不在时 gate 侧是 no-op;仍连着的客户端按既有 3023 契约断线重登,不会干等。推不到别人身上:gate 写 socket
	//    前有 player_id 身份栅栏;被拒请求与当前身份不是同一会话(同一会话一律放行)—— 会话号不同,或会话号相同而出自另一个
	//    gate 进程(同一 node_id 上的老进程),后一种只推给请求出自的那个进程(SendTipToPendingSession 按实例核对)。
	//    请求身份是 (gate 实例, 会话号, 登录代次);gate 实例是入站连接的握手身份,组上下文时就已读出,不是栅栏之前的另一道判定。
	//    owner_epoch 在这里帮不上忙:同节点顶号两次路由的 epoch 相同,区分"谁更新"只能靠登录代次。
	const enter_fence::Verdict verdict = JudgeEnter(playerId, sessionId, ctx.loginGeneration, ctx.gateInstanceId);
	enter_fence_stats::IncVerdict(verdict);
	if (!enter_fence::Admits(verdict))
	{
		LOG_WARN << "[EnterFence] rejected enter player=" << playerId << " session=" << sessionId
				 << " gate_instance=" << ctx.gateInstanceId
				 << " login_generation=" << ctx.loginGeneration << " enter_gs_type=" << ctx.enterInfo.enter_gs_type()
				 << " owner_epoch=" << ctx.ownerEpoch << " verdict=" << enter_fence::VerdictName(verdict)
				 << " hosted=" << ctx.hostedPlacement << " current: " << FormatEnterIdentities(CollectEnterIdentities(playerId));
		if (player_exit::IsBoundSession(notifySessionId))
		{
			SendTipToPendingSession(notifySessionId, ctx.gateInstanceId, playerId, kEnterSceneFailed);
		}
		return EnterGameNodeOutcome::kRejected;
	}

	// 场景与权限是纯预检,必须先于会话摘除、改派票据收敛以及旧实体处置。
	const auto targetScene = PlayerSceneSystem::FindSceneById(ctx.enterInfo.scene_id());
	const auto existingPlayer = tlsEcs.GetPlayer(playerId);
	const uint32_t entryResult = existingPlayer != entt::null
		? PlayerSceneSystem::CheckEnterScene(existingPlayer, targetScene)
		: PlayerSceneSystem::CheckEnterScene(playerId, targetScene);
	if (entryResult != kSuccess)
	{
		// 推给客户端的固定是 kEnterSceneFailed(3023),具体原因只进日志:login 的进场失败契约就是"服务端经 gate 推
		// SendTipToClient,tip 固定为 kEnterSceneFailed"(entergamelogic.go notifyEnterGameFailed 的注释;
		// cross-zone-scene-travel.md §12.5.2 / §12.5.4 CL-1),客户端 IsEnterFailureTip 也只认 3023。生产入口
		// SceneHandler::PlayerEnterGameNode 先经 RoleAdmissionSystem::RequestEnter 用同一个 CheckEnterScene 预检,
		// 失败时 RejectRoleAdmission 推的就是 3023;这里覆盖的是登记窗口里场景消失的竞态,口径与它对齐。
		LOG_WARN << "[EnterGameNode] target scene check refused entry player=" << playerId << " session=" << sessionId
				 << " scene_id=" << ctx.enterInfo.scene_id() << " code=" << entryResult << " hosted=" << ctx.hostedPlacement
				 << "; pushing kEnterSceneFailed to the client";
		SendTipToPendingSession(notifySessionId, ctx.gateInstanceId, playerId, kEnterSceneFailed);
		return EnterGameNodeOutcome::kRejected;
	}
	// 托管落点撞上仍绑着活会话的实体:有客户端在场就不是离线托管(纵深防御,按构造走不到 —— 入场栅栏只放行与实体
	// 同一次登录的托管落点,而活会话一定属于更新的一次登录)。必须排在第 2 步之前:那一步会摘掉实体的会话,托管落点
	// 又不会重新绑定,在线的玩家就被无声地断开了。什么都不碰,直接拒。
	if (ctx.hostedPlacement && existingPlayer != entt::null && HasLiveGateSession(existingPlayer, playerId))
	{
		LOG_WARN << "[HostedPlacement] player " << playerId << " has a live gate session; hosted placement into scene "
				 << ctx.enterInfo.scene_id() << " refused without touching the session";
		return EnterGameNodeOutcome::kRejected;
	}

	// 1. 进场路由把玩家派回了本节点:先让疏散 / 排空改派的待确认表(relocate_confirm.h)知道。
	//    ① 他还没派发的改派票据作废 —— 这次进场要么复用实体并取消退出(EnterScene 第 0 步),要么在第 3 步把实体
	//       按"被废黜"销毁后重载,那次退出都不会再正常收尾;留着票据只会在下一次、会话已换的退出里被误消费。
	//       例外:整节点疏散中、带着票据那同一条有效会话的进场,票据留着(疏散只发一轮票,删掉的话被留在将死节点上的
	//       玩家既不改派也不踢);它若随后在第 3 步被废黜销毁,票据由 DestroyDeposedPlayer 删掉(计 ticket_dropped_deposed)。
	//    ② 本节点替他发的改派有了去向:同一条会话 → 条目转入"落地等载入",由待确认表每拍看实体建出来没有,载入被放弃
	//       (第 6 步的标记清理核对不过 / 载入失败)就核实后踢线;会话不同或为 0 → 玩家已重登、旧会话已死,结清不踢。
	//    排在栅栏放行之后:一条陈旧路由带着别的会话到达,会把条目误结清、玩家不被踢 —— 栅栏把条目当作一处当前身份,
	//    这样的请求在第 0 步就被拒了。排在第 2 步擦旧会话、第 3 步销毁旧实体(那里也会删票据,排在后面就分不清是谁删的)、
	//    第 5 步登记待入场条目之前 —— 它靠"此刻待入场表里有没有他"区分同一条路由被 gate 补发与真正的第二次进场。
	//    托管落点按它带来的会话号(断开那次登录)对账:本节点替离线托管的角色发的改派(托管条目,player-connection-lost-hold.md
	//    §4.3)落回本节点时就是它 —— 同一次登录 → 落地等载入;条目是别的会话的(在线条目,玩家已重登过)→ 已被取代、不踢。
	//    票据那一步对托管落点不作废:它从不取消退出(EnterScene 丢下退出中实体的托管落点),被"打断"的退出照常收尾、消费票据。
	ReconcileRelocateOnReentry(playerId, ctx.hostedPlacement ? sessionId : notifySessionId, ctx.hostedPlacement,
							   ctx.gateInstanceId);

	// 第 4 步复用实体之前要不要先认领,看这次入场换没换客户端;必须在第 2 步摘会话之前判(EntrySwitchesClient)。
	const bool entrySwitchesClient = existingPlayer != entt::null && EntrySwitchesClient(existingPlayer, ctx);

	// 2. Clear existing player session (handles rapid reconnect / account takeover).
	//    只擦仍映射到本玩家的那一条(RemovePlayerSession → EraseSessionMappingIfOwned,§5.6);登录身份组件不动。
	RemovePlayerSessionSilently(playerId);

	auto playerIt = tlsEcs.playerList.find(playerId);

	// 3. 本节点上的旧实体若正处于"归属交接已发起",且这次路由带来的 owner_epoch 比它缓存的新:
	//    那次交接其实已被放行(EnterScene 应答丢了,30s 看门狗还没到期),玩家在别的节点 / zone
	//    玩过之后又被派回本节点。旧实体的内存态停在交接那一刻,复用它 = 回档。
	//    按"被废黜"销毁(不存盘),然后落到第 5 步从盘上重新加载。
	//    更新的 epoch 也可能是"交接被 scene_manager 单调回滚到本节点"之后的同落点重连(E+2,本节点还没取证采纳):
	//    同样销毁重载,交接发起后实体不再写盘、Redis 包含冻结内存,零损失。
	//    epoch 相等(同 zone 重发后落回本节点)或为 0(上游未填)时返回 false,照旧复用实体。
	if (playerIt != tlsEcs.playerList.end() && DiscardStaleHandoffEntity(playerIt->second, ctx.ownerEpoch))
	{
		// 销毁会改 playerList,迭代器已失效,不得再用。
		playerIt = tlsEcs.playerList.end();
	}
	//    同一套路,针对其余旧实体(仍在退出中的,或没退出的活僵尸):owner_epoch 至少比它缓存的大 2 = 中间有别的
	//    持有者(退出被保留到租约之后 / 僵尸没退出,玩家在别处玩过又被派回来),复用它同样是回档,按"被废黜"
	//    销毁后重载。恰好 +1(落回本节点这一次自己铸的)照旧复用,退出中的由 EnterScene 第 0 步取消退出
	//    (cross-zone-scene-travel.md §12.6)。
	else if (playerIt != tlsEcs.playerList.end() && DiscardDeposedEntityOnReentry(playerIt->second, ctx.ownerEpoch))
	{
		playerIt = tlsEcs.playerList.end();
	}

	// 4. If player is already online, enter scene directly.
	//    重连 / 顶号复用实体:EnterScene 用 ctx 里的非 0 epoch 更新 PlayerOwnerEpochComp
	//    (Go 给重连发的是当前值),否则实体会一直拿首登那次的 epoch 存盘。
	//    换了客户端的复用先以本次路由的代次认领一次写权,有了结论再复用(player-save-direct-commit.md §9 第 13 条):
	//    同落点重连不铸造,判死释放或无资格撤销可能正把写权行围掉。不认领就复用,围写落地之后实体的存盘被拒、按被废黜销毁,
	//    复用之后的进度全丢。认领让 claim_seq 加 1,在途的比较并写落空;围写已经落地的,认领被拒,当场销毁,玩家重登从库里载入。
	//    这一支照第 5 步登记待入场条目、预登记会话,不发 A2′(复用一向不走 A2′),回 kLoadRequired 让调用方发起认领,
	//    入场由 HandlePlayerStoreClaimed 完成。同一次登录的重复路由、托管落点照旧同步复用。
	const bool reusingEntity = playerIt != tlsEcs.playerList.end();
	if (reusingEntity && !entrySwitchesClient)
	{
		return EnterScene(playerIt->second, ctx)
			? EnterGameNodeOutcome::kEnteredExisting : EnterGameNodeOutcome::kRejected;
	}
	if (reusingEntity)
	{
		// 登记不等认领:旧资格已经作废,实体还拿着它的话,窗口里旧的那次传送会把实体销毁(标记写不上,或冻结到上限),
		// 复用没成留下的实体也会一直带着对不上号的登记(记不上提交证据、发不了交接与改派)。
		AdoptRoleAdmission(playerIt->second, playerId, ctx);
	}

	// 5. Player not online (or reused by a new client, see step 4) — the caller kicks off the claim (kLoadRequired).
	//    After load completes, HandlePlayerAsyncLoaded -> InitPlayerFromAllData -> EnterScene
	//    will use enterInfo to bind session, find scene, and process the login.
	//
	//    Pre-register session so that client messages arriving during async load
	//    hit the "player not loaded" guard instead of "session id not found".
	//    insert_or_assign 防会话号复用:会话号是 gate 的 [node][seq] 临时号(SessionIdGenerator),
	//    seq 回绕或 gate 重启后都可能再发出旧号。
	//    托管落点不登记:会话早已断开,不会有它的客户端消息;登记了反而会让死会话号映射到这名玩家。
	if (sessionId != 0 && !ctx.hostedPlacement)
	{
		SessionMap().insert_or_assign(sessionId, playerId);
	}

	// Store enter info in PendingEnterMap. If a load is already in flight (rapid disconnect+reconnect),
	// this overwrites the old entry so the callback will use the latest admitted session/scene context
	// (只有栅栏放行的请求走得到这里,§5.5)。
	if (const auto pendingIt = tlsPendingEnterMap.find(playerId); pendingIt != tlsPendingEnterMap.end())
	{
		const PlayerEnterContext &previous = pendingIt->second;
		const SessionId previousSessionId = previous.enterInfo.session_id();
		// 同一会话 = 同一 (gate 实例, 会话号),与入场栅栏同一口径(enter_fence::SameGateInstance)。
		if (previousSessionId != sessionId || !enter_fence::SameGateInstance(previous.gateInstanceId, ctx.gateInstanceId))
		{
			// 不同会话:擦掉上一次在途载入的预登记会话,防迟到的 ExitGame(旧会话) 误杀新载入;
			// 只擦仍属于本玩家的那一条(§5.6)。会话号相同(另一个 gate 进程上的同号会话)时映射刚被上面的预登记
			// 改成这一次的,不擦;老进程迟到的 ExitGame 由 IsStaleGateInstance 按实例挡下。
			if (previousSessionId != 0 && previousSessionId != sessionId)
			{
				EraseSessionMappingIfOwned(previousSessionId, playerId);
			}
		}
		else
		{
			// 同一会话:合并而不是整体替换。"先登录类型、后 0 型换图路由"在载入完成前到达时,整体替换会丢掉登录类型 ——
			// 不置登录态。登录类型新值为 0 时保留旧的非 0 值;代次取 max(同一会话的旧值不得
			// 把已放行的代次拉低);scene_id / home_zone / owner_epoch 取新值(这一次路由决策)。
			if (ctx.enterInfo.enter_gs_type() == 0 && previous.enterInfo.enter_gs_type() != 0)
			{
				ctx.enterInfo.set_enter_gs_type(previous.enterInfo.enter_gs_type());
			}
			ctx.loginGeneration = std::max(ctx.loginGeneration, previous.loginGeneration);
		}
		// A2′ 的核对状态(生命周期号、已确认 / 在途的 epoch、暂存的载入结果)属于"这一次载入",
		// 覆盖在途条目时原样沿用 —— AsyncLoad 对在途 key 不重发 GET,载入仍是同一个(§12.6.3 第三步)。
		if (ctx.handoffFence == previous.handoffFence) ctx.fenceConfirm = previous.fenceConfirm;
	}
	tlsPendingEnterMap[playerId] = std::move(ctx);

	// 6. A2′:建实体之前核对本轮登记的交接资格仍是现任(只读,不删键;继承来的标记已由入场登记原子删掉)。
	//    必须在登记待入场上下文之后(应答按 player_id 找它)。与调用方随后发的载入(go/db 的 gRPC)之间没有顺序保证,也不靠它:
	//    载入先回来就暂存,等这条应答。结果决定 HandlePlayerAsyncLoaded 建不建实体。复用实体的认领不发(第 4 步)。
	if (!reusingEntity)
	{
		BeginFenceConfirm(playerId);
	}
	return EnterGameNodeOutcome::kLoadRequired;
}

// CONSIDER: handle reentry into a different scene node while load is still in progress
bool PlayerLifecycleSystem::EnterScene(const entt::entity player, const PlayerEnterContext &ctx, bool* stillOwnsEntry)
{
	if (stillOwnsEntry != nullptr) *stillOwnsEntry = false;
	const auto &enterInfo = ctx.enterInfo;
	if (!tlsEcs.actorRegistry.valid(player)) return false;
	const auto* guid = tlsEcs.actorRegistry.try_get<PlayerGuidComp>(player);
	if (guid == nullptr || guid->value == 0) return false;
	const Guid playerId = guid->value;
	if (tlsEcs.GetPlayer(playerId) != player) return false;
	if (!RoleAdmissionSystem::Allows(playerId, ctx.roleAdmissionGeneration, ctx.ownerRevision)) return false;
    const auto admissionFence = handoff_sql_barrier::ParseFence(ctx.handoffFence);
    if (!ctx.handoffFence.empty() && (!admissionFence || admissionFence->state != handoff_sql_barrier::FenceState::kHeld
        || admissionFence->ownerEpoch != ctx.ownerEpoch || admissionFence->generation != ctx.roleAdmissionGeneration)) return false;
	LOG_DEBUG << "EnterScene: Player " << playerId << " entering scene node"
	         << " session=" << enterInfo.session_id()
	         << " scene_id=" << enterInfo.scene_id()
	         << " enter_gs_type=" << enterInfo.enter_gs_type()
	         << " home_zone=" << ctx.homeZoneId
	         << " owner_epoch=" << ctx.ownerEpoch
	         << " login_generation=" << ctx.loginGeneration;

	// 前置:入场会话栅栏的绑定时复核(scene-enter-session-fence.md §5.4):只看实体自己的身份,判据与入口同一个 DecideAll。
	//     对入口(HandleEnterGameNode)是纵深防御 —— 入口已判过,两次判定之间入口只会把快照会话置无效、不动身份组件,
	//     结论不会由放行变成拒绝;它守的是 EnterScene 的其它调用方(载入回调建出的新实体没有身份组件,恒放行)。
	//     必须排在取消退出之前:被拒的请求不得碰任何状态。
	{
		const enter_fence::Identity current = CurrentEntityIdentity(player);
		const enter_fence::Verdict verdict = enter_fence::DecideAll(
			std::span<const enter_fence::Identity>(&current, 1), enterInfo.session_id(), ctx.loginGeneration,
			ctx.gateInstanceId);
		if (!enter_fence::Admits(verdict))
		{
			enter_fence_stats::Inc(enter_fence_stats::Get().bindRejected);
			LOG_ERROR << "[EnterFence] bind rejected player=" << playerId << " session=" << enterInfo.session_id()
					  << " gate_instance=" << ctx.gateInstanceId
					  << " login_generation=" << ctx.loginGeneration << " verdict=" << enter_fence::VerdictName(verdict)
					  << " entity=" << FormatEnterIdentity(current) << " (metric=bind_rejected)";
			return false;
		}
	}

	if (stillOwnsEntry != nullptr) *stillOwnsEntry = true;
	// 先验证目的地,被拒的入场不能取消退出或更改任何会话/归属状态。
	const SceneEntity targetScene = PlayerSceneSystem::FindSceneById(enterInfo.scene_id());
	if (const auto result = PlayerSceneSystem::CheckEnterScene(player, targetScene); result != kSuccess)
	{
		// 与 HandleEnterGameNode 的场景预检同一口径:原码只进日志,推给客户端的固定是 kEnterSceneFailed。两个调用方
		// 进来之前都做过同一个检查,这里是纵深防御;复用实体那条路(HandleEnterGameNode 第 4 步)失败时只有这一条 tip。
		LOG_WARN << "[EnterScene] target scene check refused entry player=" << playerId
				 << " session=" << enterInfo.session_id() << " scene_id=" << enterInfo.scene_id() << " code=" << result
				 << " hosted=" << ctx.hostedPlacement << "; pushing kEnterSceneFailed to the client";
		SendTipToPendingSession(ctx.NotifiableSessionId(), ctx.gateInstanceId, playerId, kEnterSceneFailed);
		return false;
	}
	// 托管落点不取消退出(player-connection-lost-hold.md §4.2):离线的角色已在退出中(托管到期、被别的退出取代),这条落点
	// 来晚了,让退出照常收尾。重连能取消退出是因为有一条活着的新会话要接回,托管落点没有。实体与会话都没动过。
	if (ctx.hostedPlacement && tlsEcs.actorRegistry.any_of<UnregisterPlayer>(player))
	{
		LOG_INFO << "[HostedPlacement] player " << playerId << " is already exiting; hosted placement into scene "
				 << enterInfo.scene_id() << " dropped, the exit finishes as before";
		return false;
	}

	// 身份授权是运行时写入口：新建/重连都只安装已登记的原修订。认领之后的复用在等认领时已经装过,这里是同值重写。
	AdoptRoleAdmission(player, playerId, ctx);
	// 0. Cancel any pending unregistration. If this player previously called
	//    HandleExitGameNode (disconnect) but the async save hasn't completed yet,
	//    the entity still carries the UnregisterPlayer tag and the save callback
	//    will destroy it. Reconnect supersedes the logout intent — clear the tag
	//    so HandlePlayerAsyncSaved leaves the live entity alone.
	//    PlayerExitIntentComp 与 UnregisterPlayer 成对摘(player_exit_intent.h 的成对约定),见 CancelExitOnReconnect。
	const bool exitCancelled = tlsEcs.actorRegistry.any_of<UnregisterPlayer>(player);
	CancelExitOnReconnect(player);
	// 0.1 断线保留:新的一次登录接回仍留在原地的角色(docs/design/player-connection-lost-hold.md §5)。之后第 1 步按新会话绑定,
	//     第 3 步按"换会话"把入场画面重发给新客户端(入场通知、自身与当前邻居),角色不离场。不是新的一次登录时 no-op。
	//     代次一起传:gate 以同一 node_id 重启后新登录可能拿回断开的那个会话号,只比号会漏接回,判据见 IsResumedBy。
	ResumeConnectionLostHold(player, enterInfo.session_id(), ctx.loginGeneration);

	// 0.5 归属:场景与权限已预检通过,现在才采纳本次路由的归属值。
	//     0 一律不覆盖(旧版 gate / scene_manager 未填,或首登时 Init 刚挂的零值组件);
	//     epoch 取 max:见 PlayerOwnerEpochComp 的说明。
	//     非 per-tick 路径,get_or_emplace 合规(AGENTS §7.5)。
	//
	//     先记下路由到达之前缓存的 epoch:下面按 max 覆盖之后,就分不出"这条路由带来的 epoch 与我
	//     手里的是同一代"与"路由带来了更新的一代"了,而 3.2 步只认前者。
	uint64_t epochBeforeRoute = 0;
	if (const auto *cachedEpoch = tlsEcs.actorRegistry.try_get<PlayerOwnerEpochComp>(player))
	{
		epochBeforeRoute = cachedEpoch->epoch;
	}
	if (ctx.homeZoneId != 0)
	{
		auto &homeZone = tlsEcs.actorRegistry.get_or_emplace<PlayerHomeZoneComp>(player);
		if (homeZone.homeZoneId != 0 && homeZone.homeZoneId != ctx.homeZoneId)
		{
			// home_zone 是 data_service 的稳定事实,同一玩家两次路由给出不同值只可能是
			// 上游配置 / 合服操作出了问题;以最新路由为准,但必须留下证据。
			LOG_WARN << "EnterScene: home_zone changed for player " << playerId
					 << " " << homeZone.homeZoneId << " -> " << ctx.homeZoneId;
		}
		homeZone.homeZoneId = ctx.homeZoneId;
	}
	if (ctx.ownerEpoch != 0)
	{
		auto &ownerEpoch = tlsEcs.actorRegistry.get_or_emplace<PlayerOwnerEpochComp>(player);
		if (ctx.ownerEpoch < ownerEpoch.epoch)
		{
			LOG_WARN << "EnterScene: ignoring stale owner_epoch " << ctx.ownerEpoch
					 << " for player " << playerId << " (cached " << ownerEpoch.epoch << ")";
		}
		ownerEpoch.epoch = std::max(ownerEpoch.epoch, ctx.ownerEpoch);
	}

	// 0.6 有客户端登录进来,离线托管就结束了:收获简报还开着的在这里封存并置待确认,由 GetAfkPass 下发。不看有没有接回保留 ——
	//     排空的退出先摘了保留又被这次入场取消,或者托管中节点停了、玩家从库里载入,都没有保留可接;那时不封,这份简报永远
	//     不弹,还会并进下一次托管。保留还在(同一次登录的迟到路由)与托管落点是托管没结束。没有开着的简报时是 no-op。
	//     必须排在采纳代次之后:从库里载入的实体在那之前代次是 0,不可改,封存请求的那一笔存盘会被静默丢掉。
	if (!ctx.hostedPlacement && player_exit::IsBoundSession(enterInfo.session_id()) &&
		!tlsEcs.actorRegistry.any_of<PlayerConnectionLostComp>(player))
	{
		AfkPassSystem::OnHostingEnded(player, TimeSystem::NowSecondsUTC(), /*requestSave=*/true);
	}

	// 退出存盘带着 release,可能已经提交或还在途。玩家又回来了,写一笔把 released 清掉,否则库里显示他已下线,
	// 放弃等判定会把在线玩家当成离线(规格 §4「释放不是终态」)。放在采纳代次之后:这一笔要带本次路由的 E。
	if (exitCancelled)
	{
		SavePlayerImpl(player, /*allowSkipWhenPersisted=*/true);
	}

	// 1. Bind session: map session_id -> player_id on this Scene node
	//    so session-addressed client messages (ProcessClientPlayerMessage) can find the player, and
	//    SendToPlayerClient can find the gate node.
	//    托管落点不绑:它的会话号是断开那次登录的身份,快照会话保持无效(与断线保留里的实体同一形态),
	//    下面照常把身份记进登录身份组件。没有换会话(同一次登录),已在目标场景时照常幂等。
	bool sessionChanged = false;
	if (ctx.hostedPlacement)
	{
		auto &snapshot = tlsEcs.actorRegistry.get_or_emplace<PlayerSessionSnapshotComp>(player);
		if (!player_exit::IsBoundSession(snapshot.gate_session_id()))
		{
			snapshot.set_gate_session_id(kInvalidSessionId);
		}
		snapshot.set_player_id(playerId);
	}
	else if (enterInfo.session_id() != 0)
	{
		// Clean up old session mapping if player already had a different session
		// (e.g. reconnect with new Gate connection). Prevents orphaned entries.
		auto &snapshot = tlsEcs.actorRegistry.get_or_emplace<PlayerSessionSnapshotComp>(player);
		const auto oldSessionId = snapshot.gate_session_id();
		// 「换没换会话」(第 3 步据此给已在目标场景的角色重发入场画面)比的是实体此前放行过的登录身份,与入场栅栏
		// 同一口径(CurrentEntityIdentity,scene-enter-session-fence.md §5.1),不比快照:HandleEnterGameNode 第 2 步与断线保留
		// 都已先把快照会话置无效,拿快照比,同一会话的重复路由(gate 补发、owner_epoch / 归属修订变了的 0 型转发)也恒判换了,
		// 同一个客户端重收入场通知、清掉已建好的画面(当时的做法还是先离场再入场,邻居会看到它先销毁再创建)。身份组件第 2 步不动。
		// 会话号相同而代次更新同样算换了:gate 以同一 node_id 重启后会话序号从头发,新登录可能拿回旧号,它的客户端没有入场
		// 基线。同一次登录的路由由 gate 按会话上记的代次盖章(scene_entry_dispatch.cpp),代次不变,不会被误判。
		// 会话号相同而出自另一个 gate 进程(同一 node_id 上的新进程)同样是换了客户端,与入场栅栏同一口径。
		const enter_fence::Identity identityBefore = CurrentEntityIdentity(player);
		sessionChanged = identityBefore.sessionId != enterInfo.session_id() ||
			!enter_fence::SameGateInstance(identityBefore.gateInstanceId, ctx.gateInstanceId) ||
			ctx.loginGeneration > identityBefore.loginGeneration;
		// 旧号只在仍映射到本玩家时才擦(scene-enter-session-fence.md §5.6)。
		if (oldSessionId != 0 && oldSessionId != enterInfo.session_id() &&
			EraseSessionMappingIfOwned(oldSessionId, playerId))
		{
			LOG_INFO << "EnterScene: cleaned up old session " << oldSessionId
			         << " for player " << playerId;
		}

		SessionMap().insert_or_assign(enterInfo.session_id(), playerId);
		snapshot.set_gate_session_id(enterInfo.session_id());
		snapshot.set_player_id(playerId);
	}
	// 登录身份与会话绑定同处写(§5.4):此后到达的陈旧入场拿它比。快照的会话会在下一次入场第 2 步被置无效,
	// 身份组件不会,所以必须单独记。gate 实例一并记下:之后出自另一个 gate 进程的同号消息与入场靠它认出来。
	RecordLoginIdentity(player, enterInfo.session_id(), ctx.loginGeneration, ctx.gateInstanceId);
	const PlayerSceneSystem::EntryOwnershipGuard ownership(player, enterInfo.session_id());
	const auto stopEntry = [&]
	{
		if (stillOwnsEntry != nullptr)
		{
			const auto* resident = tlsEcs.actorRegistry.try_get<SceneEntityComp>(player);
			*stillOwnsEntry = ownership.IsCurrent() && tlsEcs.GetPlayer(playerId) == player &&
				(resident == nullptr || resident->sceneEntity == targetScene);
		}
		return false;
	};
	const auto canContinueEntry = [&]
	{
		if (!ownership.IsCurrent() || tlsEcs.GetPlayer(playerId) != player) return false;
		const auto* resident = tlsEcs.actorRegistry.try_get<SceneEntityComp>(player);
		return resident != nullptr && resident->sceneEntity == targetScene &&
			PlayerSceneSystem::CheckEnterScene(player, targetScene) == kSuccess;
	};

	// 3. Enter the scene: bind player to scene entity and send client notification.
	//    这里有意不复查战斗(InBattleComp):活玩家的路由直接落地只有同节点一种(跨节点第一跳必拿 18,
	//    由 StartTravelHandoff 复查战斗),实体留在本节点,战斗冻结随人换场景,结算照常落地;scene_manager
	//    已先写了 location,这里拒绝只会让两边对不上。换图在途时新的备战由 PrepareBattle 挡掉
	//    (IsSceneChangeBusy);剩下的窗口(在途期间迟到的确认按锁重建 FIGHTING、在途槽过期之后才到的路由)
	//    与 Java 版同口径放行。
	// 新会话复用还在目标场景的实体(断线保留内重连、顶号先于旧会话退出、gate 排空迁移到另一台 gate):新客户端里没有
	// 入场画面,按「同一个客户端」幂等早退的话它收不到 NotifyEnterScene、自身 ActorCreate 和当前邻居,只能等到入场超时
	// (disconnect-reconnect-audit-20261020.md §9.1)。告诉 HandleEnterScene 这是换了客户端,它只把入场画面重发给新客户端,
	// 场景绑定、格子与 AOI 关系都不动:别的玩家看不到他先消失再出现,显式关注(队伍、交手)也不用清掉重建。
	// 2026-11-12 之前这里是先 LeaveCurrentScene 再完整入场,一台 gate 排空时它上面的每个人都会在邻居眼里闪一下。
	// 同一次登录的重复路由仍然幂等;判据见第 1 步。不在目标场景时这个参数不起作用,照常完整入场。
	const auto entryClient = sessionChanged ? PlayerSceneSystem::EntryClient::kNew : PlayerSceneSystem::EntryClient::kSame;
	if (!PlayerSceneSystem::HandleEnterScene(player, targetScene, entryClient))
	{
		LOG_ERROR << "EnterScene: scene transition interrupted, player_id=" << playerId;
		if (ownership.IsCurrent() && tlsEcs.GetPlayer(playerId) == player)
			SendTipToPendingSession(ctx.NotifiableSessionId(), ctx.gateInstanceId, playerId, kEnterSceneFailed);
		return stopEntry();
	}
	if (!canContinueEntry()) return stopEntry();

	// 3.0 托管落点:角色已经在新场景里了,按断线托管把保留状态建起来(player-connection-lost-hold.md §4.2)。同节点换图的实体
	//     本来就在保留中,原样留着;从别的节点搬来的新实体在本节点从没有过活会话,按"断开的那次登录"重建保留并查一次月卡 ——
	//     确认有效时算托管开始,由服务器开启组队跟随(OnOfflineHostingStarted),接到队长身后。排在组队刷新(3.5)之前:
	//     跟随检查读到的已是"离线托管中"。
	if (ctx.hostedPlacement)
	{
		EnterHostedHold(player, enterInfo.session_id(), ctx.loginGeneration);
		if (!canContinueEntry()) return stopEntry();
	}

	// 3.1 玩家已经被路由放进了场景:此前记下的"换图在途"(PlayerSceneChangeInFlightComp)到此兑现。
	//     不等 scene_manager 的 gRPC 应答来摘:路由(Kafka → gate → 本节点)与应答(gRPC)是两条
	//     通道,客户端收到 EnterSceneS2C 后立刻发下一次换图时,上一条的应答可能还没到,留着它会把
	//     这次合法请求误拒成"切换中"。随后到达的成功应答找不到在途组件,是静默 no-op。
	tlsEcs.actorRegistry.remove<PlayerSceneChangeInFlightComp>(player);
	// 权威落点已生效,它同时取代先前的建镜像意图;迟到完成只能丢弃。
	tlsEcs.actorRegistry.remove<PlayerMirrorCreateInFlightComp>(player);

	// 3.2 同 zone 交接"重发后落回本节点"的就地收尾:同样不等 gRPC 应答。
	//     交接重发的 EnterScene 若被 scene_manager 重新挑频道挑回了本节点(同物理节点不铸造 epoch),
	//     路由走到这里时实体还带着 PlayerFrozenComp:玩家人已在新场景,输入却全被冻结闸丢弃。应答
	//     正常到达时只差几毫秒;应答丢失(scene_manager 在路由 ACK 之后重启 / 断连:传输失败对交接只记日志、
	//     不当证据,见 DispatchEnterSceneTransportFailure)时要冻到应答看门狗,看门狗还会按"失败"回一条假的
	//     kEnterSceneFailed。
	//     判据:交接已发起、目标是本 zone 且没指定场景实例、路由带来的 epoch 非 0 且与路由到达前缓存的
	//     是同一代。
	//       * 指定了实例(sceneId != 0)的交接落不回本节点:实例所在节点是固定的,它在本节点的话
	//         第一条请求就不会被 18 拒。此时到达的同代路由不是这次重发的结果,不动交接;
	//       * 更新的一代到不了这里:HandleEnterGameNode 第 3 步已先走 DiscardStaleHandoffEntity 销毁重载;
	//       * 更旧的一代是乱序到达的旧路由,不是这次重发的结果,不动交接;
	//       * 跨 zone 传送不在此列:路由落到本节点说明不了那次传送的去留,仍由应答 / 看门狗裁决。
	//     不直接 AbortTravelHandoff:同一代的路由也可能是交接之前那次同节点换图迟到的路由,或顶号重连
	//     的同落点路由,此刻重发的那条请求也许正在 scene_manager 里铸造 epoch —— 未经核实就解冻,
	//     等于同一名玩家在两处同时活着。走 ResolveTravelOutcome:原子删掉本族标记再读 epoch 与 location,按判定表
	//     裁决 —— 没变就静默解冻(证据 kSucceeded 取的正是"归属没动 = 换图已就地完成,不回失败 tip"这层含义);
	//     变了且回执是本次标记原文就采纳解冻(B5);回执对不上交叉校验就按"标记已发出"收口(B6);其余按已放行
	//     销毁(同 zone,不踢线)。之后到达的应答 / 看门狗因交接意图已摘而成为 no-op。
	if (const auto *travel = tlsEcs.actorRegistry.try_get<PlayerTravelHandoffComp>(player);
		travel != nullptr && travel->requestedAtMs != 0 && travel->targetZoneId == GetZoneId() &&
		travel->sceneId == 0 && ctx.ownerEpoch != 0 && ctx.ownerEpoch == epochBeforeRoute)
	{
		LOG_INFO << "EnterScene: player " << playerId
				 << " was placed on this node while its same-zone handoff is in flight (owner_epoch "
				 << ctx.ownerEpoch << " unchanged); verifying and settling the handoff in place";
		ResolveTravelOutcome(playerId, travel->requestedAtMs, "placed on this node by route",
							 travel_outcome::Evidence::kSucceeded);
		if (!canContinueEntry()) return stopEntry();
	}

	// 3.5 组队:刷新 TeamId 并检查同节点跟随(team-system.md §F.2)。
	//     放在 HandleEnterScene 之外:它对"已在目标场景"幂等早退,30s 宽限期内同场景重连
	//     会走到那个早退,放在里面就会漏刷新。战斗在途的判定在跟随链内部直接读 battle:lock,
	//     不依赖第 6 步冻结重建与本链的回调先后。
	PlayerTeamSystem::OnEnteredScene(player);
	if (!canContinueEntry()) return stopEntry();
	ActorActionStateSystem::ResendStateFlagsAfterEntry(player);

	// 4. Set login state for downstream systems (reconnect, first-login logic, etc.).
	if (enterInfo.enter_gs_type() != 0)
	{
		auto &enterState = tlsEcs.actorRegistry.get_or_emplace<PlayerEnterGameStateComp>(player);
		const bool alreadyLoggedIn = (enterState.enter_gs_type() != 0);
		enterState.set_enter_gs_type(enterInfo.enter_gs_type());

		// 5. 只记录首次提交的登录态;重复入场不重复记录。
		if (!alreadyLoggedIn)
		{
			LOG_INFO << "Player logged in entity=" << entt::to_integral(player)
					 << " enter_gs_type=" << EnterGsType_Name(static_cast<EnterGsType>(enterInfo.enter_gs_type()));
		}
	}

	// 6. 回合制战斗登录后置钩子:先应用离线挂起结算(再放开排队),
	//    换会话(RECONNECT / REPLACE)且战斗在途时推重连提示,客户端据此补签重建直连后补拉
	//    (turn-based §22 D72)。
	//    放在场景绑定成功之后:会话快照与 gate 路由此时才可靠。
	PlayerBattleSystem::OnPlayerEnterScene(player, enterInfo.enter_gs_type());
	if (!canContinueEntry()) return stopEntry();

	// 6.5 起步首宠一次性发放（core-gameplay-loop.md §3）：无宠且未领过的新号/老号自动领 1 只绛铃并出战；已有宠只置标记不补发。
	PetSystem::EnsureStarterPetGranted(player);
	if (!canContinueEntry()) return stopEntry();

	// 7. 落地恢复钩子(landing-recovery-sync-digest.md §5.1):唤醒资产通道立即重投该玩家的 PENDING 行。
	//    放在结算补应用之后:战斗冻结若已在第 6 步解除,资产 RPC 此刻不会再因 kAssetInBattle 回 RETRY。
	PlayerLandingSystem::OnEnteredScene(player, enterInfo.enter_gs_type());
	return canContinueEntry() ? true : stopEntry();
}



void PlayerLifecycleSystem::HandleBindPlayerToGateOK(entt::entity player)
{
	// TODO: notify client that gate binding is ready; send initial scene state snapshot
}

// TODO: Validate session before removal
void PlayerLifecycleSystem::RemovePlayerSession(const Guid playerId)
{
	auto playerIt = tlsEcs.playerList.find(playerId);
	if (playerIt == tlsEcs.playerList.end())
	{
		LOG_ERROR << "RemovePlayerSession: player entity not found in session map for player: " << playerId;
		return;
	}
	RemovePlayerSession(playerIt->second);
}

void PlayerLifecycleSystem::RemovePlayerSession(entt::entity player)
{
	auto *const playerSessionSnapshotPB = tlsEcs.actorRegistry.try_get<PlayerSessionSnapshotComp>(player);
	if (playerSessionSnapshotPB == nullptr)
	{
		LOG_ERROR << "RemovePlayerSession: PlayerSessionSnapshotComp missing, " << ActorLog(player);
		return;
	}

	// 必须**先取值**再改字段,不能用 defer:defer 宏是 [&] 捕获、作用域结束才求值,
	// 旧写法 `defer(erase(snapshot->gate_session_id())); snapshot->set(kInvalid)` 的
	// 实际执行序是先把字段改成 kInvalidSessionId、defer 再拿着 kInvalidSessionId 去
	// erase —— 真正的旧 session 从来没被删掉过。后果:每次断线/顶号在 SessionMap
	// 残留一条 session→player 映射,长期运行的节点上无界增长;残留映射还会让
	// 已死 session 的消息一路查到玩家实体(幸有 PlayerSessionSnapshotComp 的
	// stale-session 守卫拦下投递,但那层守卫从来不是为兜这个漏设计的)。
	const auto sessionIdToErase = playerSessionSnapshotPB->gate_session_id();
	LOG_INFO << "Removing player session: sessionId = " << sessionIdToErase;

	// 快照里的旧号可能已被别的玩家占用(gate 同 node_id 重启后会话序号从头发):只擦仍映射到本玩家的那一条
	// (scene-enter-session-fence.md §5.6)。PlayerGuidComp 缺失时退回快照里的 player_id;两者都对不上时什么都不擦 ——
	// 最坏留一条孤儿映射,好过擦掉别人的在线映射。
	const auto *guid = tlsEcs.actorRegistry.try_get<PlayerGuidComp>(player);
	const Guid playerId = guid != nullptr ? guid->value : playerSessionSnapshotPB->player_id();
	playerSessionSnapshotPB->set_gate_session_id(kInvalidSessionId);
	EraseSessionMappingIfOwned(sessionIdToErase, playerId);
}

void PlayerLifecycleSystem::RemovePlayerSessionSilently(Guid playerId)
{
	auto playerIt = tlsEcs.playerList.find(playerId);
	if (playerIt == tlsEcs.playerList.end())
	{
		return;
	}
	RemovePlayerSession(playerIt->second);
}

void PlayerLifecycleSystem::DestroyPlayer(Guid playerId)
{
	LOG_INFO << "Destroying player: " << playerId;

	const auto playerEntity = tlsEcs.GetPlayer(playerId);

	// 销毁出口兜底走完整离场链,不能只擦一份反向索引而漏掉格子、邻格观察者及客户端通知。
	// 正常退出已离场,没有场景绑定时自然幂等。强制清理由出口直接调用,不依赖事件订阅。
	if (tlsEcs.actorRegistry.valid(playerEntity) && tlsEcs.actorRegistry.all_of<SceneEntityComp>(playerEntity))
	{
		LOG_WARN << "DestroyPlayer: missing prior scene detach, entity=" << entt::to_integral(playerEntity);
		PlayerSceneSystem::LeaveCurrentScene(playerEntity);
	}

	DestroyEntity(tlsEcs.actorRegistry, playerEntity);
	tlsEcs.playerList.erase(playerId);
	RoleAdmissionSystem::OnDestroyed(playerId);
	PlayerAppearanceSystem::OnPlayerDestroyed(playerId);
	PlayerRenameSystem::OnPlayerDestroyed(playerId);
	PlayerEquipmentMaterialRewardSystem::OnPlayerDestroyed(playerId);

	// 存盘状态:还有未落定的存盘时这次不生效,落定时由 onSettled 回收(连同没交出去的审计记录)。
	if (PlayerStore().Forget(playerId))
	{
		// 存盘都已落定:已提交的审计记录早已随存盘写进发件箱,还排着的描述的是没落库的改动。
		AuditOutbox::Discard(playerId, "entity destroyed and its saves settled");
	}
}

void PlayerLifecycleSystem::RejectRoleAdmission(Guid playerId, SessionId sessionId, const std::string &gateInstanceId)
{
	SendTipToPendingSession(sessionId, gateInstanceId, playerId, kEnterSceneFailed);
}

bool PlayerLifecycleSystem::DrainInadmissiblePendingEntry(Guid playerId)
{
	auto pending = tlsPendingEnterMap.find(playerId);
	if (pending == tlsPendingEnterMap.end()) return true;
	// 世代还能激活(正常载入中 / 等 A2′),或真实载入、A2′ 应答还没结束:不动它。
	if (RoleAdmissionSystem::Allows(playerId, pending->second.roleAdmissionGeneration, pending->second.ownerRevision) ||
		pending->second.fenceConfirm.outstandingReplies != 0)
	{
		return false;
	}
	if (HasPendingPlayerLoad(playerId)) return false;
	if (RoleAdmissionSystem::IsSealed(playerId))
	{
		// 交易封存:只清,冻结的角色不发释放凭证。
		EraseSessionMappingIfOwned(pending->second.enterInfo.session_id(), playerId);
		tlsPendingEnterMap.erase(pending);
	}
	else
	{
		// 被 SQL 已确认、本节点却没能激活的更新世代取代(scene-enter-chain-residuals.md §16):按载入放弃收尾 ——
		// 给它的会话推 kEnterSceneFailed、擦掉仍属于本玩家的预登记映射。不补写标记:载入放弃补写(M7)已退役,
		// 放弃时轮换原 H 还可能挡住同节点更新世代在途的登记(exit_release_mark.h A2′ 一节)。
		// 托管落点没有在场的客户端、也没有预登记会话:不推、不擦。
		const PlayerEnterContext context = std::move(pending->second);
		tlsPendingEnterMap.erase(pending);
		LOG_WARN << "[RoleAdmission] pending entry of player " << playerId << " (admission generation "
				 << context.roleAdmissionGeneration << ") can no longer be activated; abandoning it";
		const SessionId sessionId = context.enterInfo.session_id();
		if (sessionId != 0 && !context.hostedPlacement)
		{
			SendTipToPendingSession(sessionId, context.gateInstanceId, playerId, kEnterSceneFailed);
			EraseSessionMappingIfOwned(sessionId, playerId);
		}
	}
	ForgetPlayerStoreIfNotHeld(playerId);
	return true;
}

void PlayerLifecycleSystem::FreezeRoleForTrade(Guid playerId)
{
	const auto player = tlsEcs.GetPlayer(playerId);
	if (!tlsEcs.actorRegistry.valid(player)) return;
	// 备战/局中必须先走原战斗结算；此时挂Frozen或卸载会阻断结算自己的资产写。
	// SQL交易锁与本地封存仍保留，原请求重放在InBattle摘除后继续，不能拿旧存盘确认冻结。
	if (tlsEcs.actorRegistry.any_of<InBattleComp>(player)) return;
	// 独立交易封存不启用travel的35秒解冻/70秒回收；Frozen只复用已有资产写闸。
	auto& frozen = tlsEcs.actorRegistry.get_or_emplace<PlayerFrozenComp>(player);
	if (frozen.frozenAtMs == 0)
	{
		frozen.frozenAtMs = TimeSystem::NowMillisecondsUTC();
		// 会话尚未摘除时通知原卖家退出；授权撤销仍由原归属修订和SQL封存裁决，不以客户端断线作为排空证据。
		if (const auto* session = tlsEcs.actorRegistry.try_get<PlayerSessionSnapshotComp>(player);
			session != nullptr && player_exit::IsBoundSession(session->gate_session_id()))
		{
			SendTipAndKickToClient(player, kEnterSceneFailed);
		}
	}
	StopMotionForExit(player);
	tlsEmergencyRelocateTickets.erase(playerId);
	// 从这里开始提交的快照才算排空证据:封存时已经在途的那笔、局中结算自己的存盘都不含冻结之后的状态,
	// 算上的话,排队的冻结存盘被拒时交易会带着更旧的存档继续,局中封存则再也不会真的冻结。
	RoleAdmissionSystem::SetTradeFreezeSaving(playerId, true);
	// 即使业务快照没变也产生一次严格双表版本；SQL拒绝/不可用时封存持续等待。
	if (SavePlayerImpl(player, false) != SaveResult::kQueued)
	{
		RoleAdmissionSystem::SetTradeFreezeSaving(playerId, false);
		// 拒存不能转为“实体已销毁”的排空证明；保留冻结原件，重放同一封存继续恢复。
		return;
	}
	HandleExitGameNode(player, ExitCause::kRoleTradeFrozen);
}

void PlayerLifecycleSystem::RetireSupersededHolder(Guid playerId, uint64_t supersedingGeneration)
{
	const auto player = tlsEcs.GetPlayer(playerId);
	if (!tlsEcs.actorRegistry.valid(player)) return;
	// 已按这个世代或更新的世代复用过的实体不是被取代的那一份。没有入场组件的实体不可能合法持有,照样退场。
	const auto *admission = tlsEcs.actorRegistry.try_get<PlayerRoleAdmissionComp>(player);
	const uint64_t heldGeneration = admission != nullptr ? admission->generation : 0;
	if (heldGeneration >= supersedingGeneration) return;
	LOG_WARN << "[RoleAdmission] retiring player " << playerId << " held under admission generation " << heldGeneration
			 << ": generation " << supersedingGeneration << " was confirmed by SQL but failed to activate on this node";
	// 会话还绑着(同节点换图在栅栏登记阶段被拒,或别的会话的入场被拒时旧会话还在玩):先推进场失败再踢,
	// 客户端回选服重登,按新世代重新载入。
	if (const auto *session = tlsEcs.actorRegistry.try_get<PlayerSessionSnapshotComp>(player);
		session != nullptr && player_exit::IsBoundSession(session->gate_session_id()))
	{
		SendTipAndKickToClient(player, kEnterSceneFailed);
	}
	// 退出链照常强制存盘(存盘不看入场资格),落地之后按 A1′ 判释放标记:kAdmissionSuperseded 可写,只消费实体缓存的原 H。
	// 局中也立即退出:ConfirmedIdentity 已不认这个实体,结算本来就落不到它身上,与局中断线一样走收件箱,下次载入补应用。
	HandleExitGameNode(player, ExitCause::kAdmissionSuperseded);
}

void PlayerLifecycleSystem::StopMotionForExit(entt::entity player)
{
	// MovementSystem 积分 Velocity(不排除 UnregisterPlayer)。与 tick 系统排除 PlayerFrozenComp 同理:
	// 要落盘的那一刻起 Transform 不能再被逐帧推进;这里不去改 movement.cpp 的排除目录,而是在退出链自己的入口把矢量清掉。
	// 停步本身(只改已有组件、清速度、置脏位、给旁人补一条"停了")与挂机、备战、交接冻结是同一个 HaltMotion。
	MovementSystem::HaltMotion(player);
}

void PlayerLifecycleSystem::CancelExitOnReconnect(entt::entity player)
{
	if (tlsEcs.actorRegistry.any_of<UnregisterPlayer>(player))
	{
		const auto *guid = tlsEcs.actorRegistry.try_get<PlayerGuidComp>(player);
		tlsEcs.actorRegistry.remove<UnregisterPlayer>(player);
		LOG_INFO << "EnterScene: cancelled pending unregistration for reconnected player "
				 << (guid != nullptr ? guid->value : kInvalidGuid);
	}
	// remove 对不存在的组件是 no-op。意图组件无条件摘:成对约定被破坏(只剩意图)时也在这里收干净。
	tlsEcs.actorRegistry.remove<PlayerExitIntentComp>(player);
}

void PlayerLifecycleSystem::HandleClientConnectionLost(entt::entity player)
{
	// 断线保留(docs/design/player-connection-lost-hold.md §4,常量与判定见 connection_lost_hold.h)。
	// 只读预检全部做完再动实体;不保留的一律走原来的断线退出。
	if (!tlsEcs.actorRegistry.valid(player))
	{
		LOG_ERROR << "HandleClientConnectionLost: Player entity is not valid";
		return;
	}
	const auto *guid = tlsEcs.actorRegistry.try_get<PlayerGuidComp>(player);
	const Guid playerId = guid != nullptr ? guid->value : kInvalidGuid;
	const auto *snapshot = tlsEcs.actorRegistry.try_get<PlayerSessionSnapshotComp>(player);
	const SessionId lostSessionId = snapshot != nullptr ? snapshot->gate_session_id() : kInvalidSessionId;

	connection_lost_hold::Facts facts;
	facts.exiting = tlsEcs.actorRegistry.any_of<UnregisterPlayer>(player);
	facts.handoffInFlight = IsHandoffRequested(player);
	facts.nodeEvacuating = tlsEmergencyRelocating;
	// 没有 Guid 的实体到期时按 id 回查不到,同样不保留。
	facts.sessionBound = player_exit::IsBoundSession(lostSessionId) && playerId != kInvalidGuid;
	facts.alreadyHeld = tlsEcs.actorRegistry.any_of<PlayerConnectionLostComp>(player);

	auto &counters = tlsConnectionLostHoldCounters;
	const auto decision = connection_lost_hold::Decide(facts);
	if (decision == connection_lost_hold::Decision::kKeepHolding)
	{
		LOG_INFO << "[ConnectionLostHold] player " << playerId
				 << " is already held after a connection loss; ignoring the repeated notice (session=" << lostSessionId << ")";
		return;
	}
	if (decision != connection_lost_hold::Decision::kHold)
	{
		++counters.exitNow;
		LOG_INFO << "[ConnectionLostHold] player " << playerId << " exits now instead of being held (reason="
				 << connection_lost_hold::ExitNowReasonName(connection_lost_hold::ExitNowReasonOf(facts))
				 << " session=" << lostSessionId << " exit_now_total=" << counters.exitNow << ")";
		HandleExitGameNode(player, ExitCause::kClientDisconnect);
		return;
	}

	// 保留:角色停在原地、留在场景与 AOI 里。
	// 1. 停步,与退出同一写法:清速度并给观察者补一条停步广播,不然客户端掉线时角色会一直走下去。
	StopMotionForExit(player);
	// 2. 摘掉已断开的会话(快照会话置无效 + 擦仍属于本玩家的 SessionMap 映射):此刻起实体确实没有活会话。
	//    依赖"有没有活会话"的路径因此都把它当断线处理 —— 跨节点交接与队伍跟随不发起(HasLiveGateSession /
	//    player_team.cpp HasLiveSession),疏散 / 排空时离线托管中的按托管落点改派、其余只存盘不改派(EnqueueRelocateTicket),
	//    推送不再发往 gate。
	//    登录身份组件不动:租约到期的会话结束释放按它判"实体是不是还绑着这次登录"(location-release-binding.md §13)。
	RemovePlayerSession(player);
	// 3. 断线时还在等的建镜像不再自动进场,与退出同口径:没有客户端可以提示,重连后由玩家重新发起。
	tlsEcs.actorRegistry.remove<PlayerMirrorCreateInFlightComp>(player);
	// 4. 计时(单调时钟),并记下断开的那次登录:会话号 + 登录代次(接回判据 IsResumedBy)。代次取登录身份组件此刻的值,
	//    保留期间它不变。valid 已在入口判过;alreadyHeld 为假,emplace_or_replace 只是不依赖这一点。
	const uint64_t lostLoginGeneration = CurrentEntityIdentity(player).loginGeneration;
	tlsEcs.actorRegistry.emplace_or_replace<PlayerConnectionLostComp>(
		player, PlayerConnectionLostComp{connection_lost_hold::Clock::now(), lostSessionId, lostLoginGeneration});
	// 5. 原来断线即存盘;保留期间改为请求一次关键进度存盘(有节流),落盘时机不比原来晚多少,节点崩溃时不多丢。
	RequestKeyProgressSave(player, "connection_lost");
	EnsureConnectionLostHoldTimer();
	// 6. 查挂机月卡(player-connection-lost-hold.md §4.1):有效就离线托管 —— 不按窗口退出、由服务器开启组队跟随;
	//    结果回来之前按普通窗口计,查不出来时窗口内每次扫描重查(connection_lost_hold::JudgeHold)。
	AfkHostingSystem::Probe(player);

	++counters.held;
	LOG_INFO << "[ConnectionLostHold] holding player " << playerId << " in place for up to "
			 << connection_lost_hold::kHoldWindow.count() << "s after a connection loss, longer while an AFK pass is active"
			 << " (lost_session=" << lostSessionId << " lost_login_generation=" << lostLoginGeneration
			 << " held_total=" << counters.held << ")";
}

void PlayerLifecycleSystem::ResumeConnectionLostHold(entt::entity player, SessionId incomingSessionId,
													 uint64_t incomingLoginGeneration)
{
	if (!tlsEcs.actorRegistry.valid(player))
	{
		return;
	}
	const auto *held = tlsEcs.actorRegistry.try_get<PlayerConnectionLostComp>(player);
	if (held == nullptr || !connection_lost_hold::IsResumedBy(incomingSessionId, incomingLoginGeneration, held->sessionId,
															  held->loginGeneration))
	{
		return;
	}
	const auto heldMs =
		std::chrono::duration_cast<std::chrono::milliseconds>(connection_lost_hold::Clock::now() - held->lostAt).count();
	const SessionId lostSessionId = held->sessionId;
	const uint64_t lostLoginGeneration = held->loginGeneration;
	// held 指针此后悬空(remove 可能 swap-and-pop 搬动别的实体的组件),上面已把要用的字段抄出来。
	tlsEcs.actorRegistry.remove<PlayerConnectionLostComp>(player);

	const auto *guid = tlsEcs.actorRegistry.try_get<PlayerGuidComp>(player);
	auto &counters = tlsConnectionLostHoldCounters;
	++counters.resumed;
	LOG_INFO << "[ConnectionLostHold] player " << (guid != nullptr ? guid->value : kInvalidGuid)
			 << " resumed by a new session after " << heldMs << "ms (lost_session=" << lostSessionId
			 << " lost_login_generation=" << lostLoginGeneration << " new_session=" << incomingSessionId
			 << " new_login_generation=" << incomingLoginGeneration << " resumed_total=" << counters.resumed << ")";
}

std::optional<PlayerLifecycleSystem::HostedIdentity> PlayerLifecycleSystem::OfflineHostedIdentity(entt::entity player)
{
	auto &registry = tlsEcs.actorRegistry;
	if (!registry.valid(player) || registry.any_of<UnregisterPlayer>(player))
	{
		return std::nullopt;
	}
	const auto *held = registry.try_get<PlayerConnectionLostComp>(player);
	if (held == nullptr ||
		!connection_lost_hold::IsHosting(held->hostingStarted, held->afkPass, held->afkPassExpiresAtSec,
										 TimeSystem::NowSecondsUTC()))
	{
		return std::nullopt;
	}
	// 断开的那次登录:进入保留时实体的快照会话与登录代次(保留期间不变)。没有代次的旧实体给不出完整身份。
	if (!player_exit::IsBoundSession(held->sessionId) || held->loginGeneration == 0)
	{
		return std::nullopt;
	}
	return HostedIdentity{held->sessionId, held->loginGeneration};
}

namespace
{
	// ── 托管落点的看护:粘合代码(判定、预算与状态迁移在 hosted_placement_retry.h,契约写在它的文件头,改这里之前先读一遍)──
	// 设计 docs/design/player-connection-lost-hold.md §4.4。全部只在 scene 逻辑线程上跑;Redis 回调只按值捕获 player_id 与读的代际,
	// 不绑对象、不持连接(AGENTS §11.7);表项引用只在一次调用栈里用,任何可能改表的调用(发起入场链、发 Redis 命令)之后一律重新 find。

	using HostedRetryClock = hosted_placement_retry::Clock;

	// 看护的事件累计(本线程),随每条 [HostedPlacementRetry] 日志打出,联调按日志核对:
	// watched + replaced = landed + resolved + gave_up + 仍在看护中 + 被替换的(replaced 是被同一玩家更新的落点替换掉的旧看护)。
	struct HostedPlacementRetryCounters
	{
		uint64_t watched{0};
		uint64_t replaced{0};
		uint64_t retried{0};
		uint64_t landed{0};
		uint64_t resolved{0};
		uint64_t gaveUp{0};
		uint64_t untracked{0};
	};
	thread_local HostedPlacementRetryCounters tlsHostedPlacementRetryCounters;

	std::string HostedPlacementRetryTotals()
	{
		const auto &c = tlsHostedPlacementRetryCounters;
		return " (watched_total=" + std::to_string(c.watched) + " replaced_total=" + std::to_string(c.replaced) +
			   " retried_total=" + std::to_string(c.retried) + " landed_total=" + std::to_string(c.landed) +
			   " resolved_total=" + std::to_string(c.resolved) + " gave_up_total=" + std::to_string(c.gaveUp) +
			   " untracked_total=" + std::to_string(c.untracked) + ")";
	}

	// 本节点此刻还许不许替托管落点发起读与重试。疏散中(身份冲突)、计划排空中、持久任务已停都不许:节点要走了,新建的实体
	// 只会被再搬一次,或随停机退出(hosted_placement_retry.h 的契约)。
	bool HostedPlacementRetryAllowed()
	{
		return !tlsEmergencyRelocating && !tlsPlannedDrain.active && SceneTaskScope::IsDurableAccepting();
	}

	// 一次入场链还在不在途:角色登记有没结清的步骤,或待入场表里有他(载入 / 载入前资格核对 A2′ 在途)。
	bool HostedPlacementAttemptInFlight(Guid playerId)
	{
		return RoleAdmissionSystem::HasAdmissionInFlight(playerId) || tlsPendingEnterMap.count(playerId) != 0;
	}

	// 托管落点到达、本节点没有这名玩家的实体:登记(或替换)一条看护。表满不登记、只打 ERROR,入场链照常发起。
	void RegisterHostedPlacementWatch(const PlayerLifecycleSystem::HostedPlacement &placement, HostedRetryClock::time_point now)
	{
		auto &counters = tlsHostedPlacementRetryCounters;
		const bool replacing = tlsHostedPlacementWatches.count(placement.playerId) != 0;
		if (!replacing && tlsHostedPlacementWatches.size() >= hosted_placement_retry::kMaxTracked)
		{
			++counters.untracked;
			LOG_ERROR << "[HostedPlacementRetry] not watching player=" << placement.playerId
					  << " reason=table_full pending=" << tlsHostedPlacementWatches.size() << HostedPlacementRetryTotals();
			return;
		}
		++(replacing ? counters.replaced : counters.watched);
		tlsHostedPlacementWatches.insert_or_assign(placement.playerId,
												   HostedPlacementWatchEntry{placement, hosted_placement_retry::Begin(now)});
		LOG_INFO << "[HostedPlacementRetry] watching player=" << placement.playerId << " scene=" << placement.sceneId
				 << " owner_epoch=" << placement.ownerEpoch << " session=" << placement.sessionId
				 << " login_generation=" << placement.loginGeneration << " replaced=" << (replacing ? 1 : 0)
				 << HostedPlacementRetryTotals();
	}

	// 用这条落点走一遍入场链(与 gate 路由同一条:角色登记 → 交接栅栏 → 复用实体或认领载入)。首次由 HandleHostedPlacement 发,
	// 重试由读数确认之后发。字段在登记前已校验过,组不出上下文按构造不可达。
	void StartHostedPlacementAttempt(const PlayerLifecycleSystem::HostedPlacement &placement)
	{
		auto ctx = PlayerLifecycleSystem::HostedPlacementContext(placement);
		if (!ctx)
		{
			return;
		}
		RoleAdmissionSystem::RequestEnter(placement.playerId, std::move(*ctx));
	}

	// 看护怎么收尾:建出了实体 / 别人已经做了决定 / 放弃(角色不在世界里,数据在盘上)。只决定计数与日志级别。
	enum class HostedWatchEnd : uint8_t
	{
		kLanded,
		kResolved,
		kGaveUp,
	};

	// 取走看护并按 end 收尾。看护已不在时 no-op。reason 是日志里 reason= 的取值(低基数的固定串)。
	void EndHostedPlacementWatch(Guid playerId, HostedWatchEnd end, const char *reason)
	{
		const auto it = tlsHostedPlacementWatches.find(playerId);
		if (it == tlsHostedPlacementWatches.end())
		{
			return;
		}
		const PlayerLifecycleSystem::HostedPlacement placement = it->second.placement;
		const hosted_placement_retry::Watch watch = it->second.watch;
		tlsHostedPlacementWatches.erase(it);
		auto &counters = tlsHostedPlacementRetryCounters;
		const char *verb = "landed";
		switch (end)
		{
		case HostedWatchEnd::kLanded:
			++counters.landed;
			break;
		case HostedWatchEnd::kResolved:
			++counters.resolved;
			verb = "resolved";
			break;
		case HostedWatchEnd::kGaveUp:
			++counters.gaveUp;
			verb = "gave up";
			break;
		}
		const std::string line = std::string("[HostedPlacementRetry] ") + verb + " player=" + std::to_string(playerId) +
								 " reason=" + reason + " scene=" + std::to_string(placement.sceneId) +
								 " owner_epoch=" + std::to_string(placement.ownerEpoch) +
								 " retries=" + std::to_string(watch.retriesDone) + "/" +
								 std::to_string(hosted_placement_retry::kMaxRetries) +
								 " phase=" + hosted_placement_retry::PhaseName(watch.phase) + HostedPlacementRetryTotals();
		if (end == HostedWatchEnd::kGaveUp)
		{
			// 角色不在任何节点上:数据在盘上,下次登录照常载入;不再登录的,月卡到期后由租约到期的会话结束释放收尾。
			LOG_ERROR << line << "; the character stays out of the world until the next login";
			return;
		}
		LOG_INFO << line;
	}

	void HandleHostedPlacementReadReply(Guid playerId, uint32_t gen, const redisReply *reply);

	// 发一次重试前的权威读:relocate_confirm::kLuaReadPlacement 一次读回 owner_epoch / location / handoff(同一个 slot),这里只用
	// 前两个。用它而不是裸 GET 的理由与改派核实相同:带 shebang 的脚本在只读副本 / 切主后的旧主上整体被拒,不会拿滞后的读数
	// 去重试一条其实已被改走的落点。没读到一律过 kReadRetryInterval 再读(DeferRead),不盲试。
	void SendHostedPlacementRead(Guid playerId, HostedRetryClock::time_point now)
	{
		const auto it = tlsHostedPlacementWatches.find(playerId);
		if (it == tlsHostedPlacementWatches.end())
		{
			return;
		}
		if (!tlsPlayerRedis.connected())
		{
			hosted_placement_retry::DeferRead(it->second.watch, now);
			LOG_DEBUG << "[HostedPlacementRetry] read deferred player=" << playerId << " reason=redis_unavailable";
			return;
		}
		const uint32_t gen = hosted_placement_retry::MarkReadSent(it->second.watch);
		const std::string ownerEpochKey = player_ownership::OwnerEpochRedisKey(playerId);
		const std::string locationKey = player_ownership::LocationRedisKey(playerId);
		const std::string handoffKey = player_ownership::HandoffRedisKey(playerId);
		// connected() 为真时命令仍可能发不出去(连接正在断开),返回值一并检查(同 SendRelocateVerify)。
		const int ret = tlsPlayerRedis.command(
			[playerId, gen](hiredis::Hiredis *, redisReply *reply) { HandleHostedPlacementReadReply(playerId, gen, reply); },
			"EVAL %s 3 %s %s %s", relocate_confirm::kLuaReadPlacement, ownerEpochKey.c_str(), locationKey.c_str(),
			handoffKey.c_str());
		if (ret != REDIS_OK)
		{
			// 回调不会来。command() 之后不沿用之前的迭代器,重新对号;仍是刚才那一条才记推迟。
			const auto unsent = tlsHostedPlacementWatches.find(playerId);
			if (unsent != tlsHostedPlacementWatches.end() && hosted_placement_retry::AcceptsReadReply(unsent->second.watch, gen))
			{
				hosted_placement_retry::DeferRead(unsent->second.watch, now);
			}
			LOG_DEBUG << "[HostedPlacementRetry] read deferred player=" << playerId << " reason=dispatch_failed";
		}
	}

	// 权威读的应答。只受理看护仍在 kReading、代际就是这一条的(AcceptsReadReply);被新落点替换、已结清的一律丢弃。
	void HandleHostedPlacementReadReply(Guid playerId, uint32_t gen, const redisReply *reply)
	{
		const HostedRetryClock::time_point now = HostedRetryClock::now();
		auto it = tlsHostedPlacementWatches.find(playerId);
		if (it == tlsHostedPlacementWatches.end() || !hosted_placement_retry::AcceptsReadReply(it->second.watch, gen))
		{
			LOG_DEBUG << "[HostedPlacementRetry] stale read reply dropped player=" << playerId << " gen=" << gen;
			return;
		}
		// 读的这段时间里别的入场链可能已经建出他、或正在建:先看本节点,再决定要不要用这次读数。
		if (tlsEcs.actorRegistry.valid(tlsEcs.GetPlayer(playerId)))
		{
			EndHostedPlacementWatch(playerId, HostedWatchEnd::kLanded, "entity_present");
			return;
		}
		if (HostedPlacementAttemptInFlight(playerId) || !HostedPlacementRetryAllowed())
		{
			hosted_placement_retry::DeferRead(it->second.watch, now);
			return;
		}
		// 形状:三元素数组、每个元素 STRING 或 NIL(同 HandleRelocateVerifyReply)。空应答 / ERROR / 其它形状都算这次没读到。
		bool usable = reply != nullptr && reply->type == REDIS_REPLY_ARRAY && reply->elements == 3;
		for (std::size_t i = 0; usable && i < 3; ++i)
		{
			const redisReply *element = reply->element[i];
			usable = element != nullptr && (element->type == REDIS_REPLY_STRING || element->type == REDIS_REPLY_NIL);
		}
		if (!usable)
		{
			hosted_placement_retry::DeferRead(it->second.watch, now);
			LOG_WARN << "[HostedPlacementRetry] read deferred player=" << playerId << " reason="
					 << (reply == nullptr ? "reply_lost" : reply->type == REDIS_REPLY_ERROR ? "reply_error" : "malformed");
			return;
		}
		const redisReply *epochElement = reply->element[0];
		const redisReply *locationElement = reply->element[1];
		const PlayerLifecycleSystem::HostedPlacement placement = it->second.placement;

		hosted_placement_retry::ReadFacts facts;
		if (epochElement->type == REDIS_REPLY_STRING && epochElement->str != nullptr)
		{
			facts.ownerEpoch = relocate_confirm::ParseOwnerEpoch(std::string_view(epochElement->str, epochElement->len));
		}
		storage::PlayerLocation location;
		facts.present = locationElement->type == REDIS_REPLY_STRING;
		facts.parsed = facts.present && player_ownership::ParsePlayerLocationElement(locationElement, location);
		if (facts.parsed)
		{
			facts.locationZoneId = location.zone_id();
			facts.nodeIsSelf = location.node_id() == std::to_string(GetNodeInfo().node_id());
			facts.locationSceneId = location.scene_id();
			facts.locationSessionId = location.session_id();
			facts.locationLoginGeneration = location.login_generation();
		}
		facts.selfZoneId = GetZoneId();
		facts.sceneOnThisNode = tlsEcs.sceneRegistry.valid(PlayerSceneSystem::FindSceneById(placement.sceneId));
		const hosted_placement_retry::ExpectedPlacement expected{placement.sceneId, placement.ownerEpoch, placement.sessionId,
																 placement.loginGeneration};
		const hosted_placement_retry::ReadVerdict verdict = hosted_placement_retry::DecideAfterRead(facts, expected);
		switch (verdict)
		{
		case hosted_placement_retry::ReadVerdict::kRetry:
		{
			hosted_placement_retry::MarkRetryStarted(it->second.watch);
			const uint32_t attempt = it->second.watch.retriesDone;
			++tlsHostedPlacementRetryCounters.retried;
			LOG_WARN << "[HostedPlacementRetry] retrying player=" << playerId << " scene=" << placement.sceneId
					 << " owner_epoch=" << placement.ownerEpoch << " retry=" << attempt << "/"
					 << hosted_placement_retry::kMaxRetries << HostedPlacementRetryTotals();
			// it 此后不再使用:入场链可能当场拒绝(只改角色登记的状态,不碰本表),下一拍由扫描按"尝试结束"处理。
			StartHostedPlacementAttempt(placement);
			return;
		}
		case hosted_placement_retry::ReadVerdict::kResolveAbsent:
		case hosted_placement_retry::ReadVerdict::kResolveMoved:
		case hosted_placement_retry::ReadVerdict::kResolveNewLogin:
		case hosted_placement_retry::ReadVerdict::kResolveEpochMoved:
			EndHostedPlacementWatch(playerId, HostedWatchEnd::kResolved, hosted_placement_retry::ReadVerdictName(verdict));
			return;
		case hosted_placement_retry::ReadVerdict::kGiveUpIndeterminate:
		case hosted_placement_retry::ReadVerdict::kGiveUpSceneGone:
		case hosted_placement_retry::ReadVerdict::kCount:
			break;
		}
		EndHostedPlacementWatch(playerId, HostedWatchEnd::kGaveUp, hosted_placement_retry::ReadVerdictName(verdict));
	}
} // namespace

void WritePlayerExitMetrics(prometheus_text::Writer &writer)
{
	using prometheus_text::MetricType;
	const auto sampleEvent = [&writer](std::string_view key, uint64_t value) { writer.Sample({{"event", key}}, value); };

	writer.BeginFamily("scene_exit_persist_events_total",
					   "Exit save finishing events on this scene node since process start, by event "
					   "(same keys as the [ExitPersist] summary log line).",
					   MetricType::kCounter);
	VisitExitPersistStats(exit_persist_stats::Read(), sampleEvent);
	writer.BeginFamily("scene_exit_release_events_total",
					   "Disconnect release mark (A1') and load-time fence confirm (A2') events on this scene node since process start, by event "
					   "(same keys as the [ExitRelease] summary log line).",
					   MetricType::kCounter);
	VisitExitReleaseStats(exit_release_stats::Read(), sampleEvent);
	writer.BeginFamily("scene_relocate_confirm_events_total",
					   "Evacuation and drain relocation confirm events on this scene node since process start, by event "
					   "(same keys as the [RelocateConfirm] summary log line).",
					   MetricType::kCounter);
	VisitRelocateConfirmStats(relocate_confirm_stats::Read(), sampleEvent);

	// 下面两组是本线程(scene 逻辑线程)的计数:采集回调在同一个 loop 上执行。key 与逐条日志里的 *_total 同名。
	const auto &hold = tlsConnectionLostHoldCounters;
	writer.BeginFamily("scene_connection_lost_hold_events_total",
					   "Connection lost hold events on this scene node since process start, by event (same counters as the "
					   "*_total fields of the [ConnectionLostHold] log lines).",
					   MetricType::kCounter);
	sampleEvent("held", hold.held);
	sampleEvent("resumed", hold.resumed);
	sampleEvent("expired", hold.expired);
	sampleEvent("superseded_by_exit", hold.supersededByExit);
	sampleEvent("exit_now", hold.exitNow);
	sampleEvent("hosted_arrived", hold.hostedArrived);
	sampleEvent("hosted_relocating", hold.hostedRelocating);

	const auto &watch = tlsHostedPlacementRetryCounters;
	writer.BeginFamily("scene_hosted_placement_watch_events_total",
					   "Hosted placement watch events on this scene node since process start, by event (same counters as the "
					   "*_total fields of the [HostedPlacementRetry] log lines).",
					   MetricType::kCounter);
	sampleEvent("watched", watch.watched);
	sampleEvent("replaced", watch.replaced);
	sampleEvent("retried", watch.retried);
	sampleEvent("landed", watch.landed);
	sampleEvent("resolved", watch.resolved);
	sampleEvent("gave_up", watch.gaveUp);
	sampleEvent("untracked", watch.untracked);
}

std::optional<PlayerEnterContext> PlayerLifecycleSystem::HostedPlacementContext(const HostedPlacement &placement)
{
	// 字段都由 scene_manager 填(enter_hosted_placement.go):缺一个就组不出能过角色登记与入场栅栏的上下文。
	if (placement.playerId == kInvalidGuid || placement.sceneId == 0 || placement.ownerEpoch == 0 ||
		!player_exit::IsBoundSession(placement.sessionId) || placement.loginGeneration == 0 || placement.ownerRevision == 0)
	{
		return std::nullopt;
	}
	PlayerEnterContext ctx;
	ctx.enterInfo.set_session_id(placement.sessionId);
	// 与 0 型换图路由同口径:不是一次登录,不改登录态(EnterScene 第 4 步只在非 0 时写)。
	ctx.enterInfo.set_enter_gs_type(0);
	ctx.enterInfo.set_scene_id(placement.sceneId);
	ctx.homeZoneId = placement.homeZoneId;
	ctx.ownerEpoch = placement.ownerEpoch;
	ctx.loginGeneration = placement.loginGeneration;
	ctx.ownerRevision = placement.ownerRevision;
	// 不经 gate 连接,没有握手身份:取 location 为这次登录记下的实例,入场栅栏与登录身份照样按 (实例, 会话号) 认(§14.8)。
	ctx.gateInstanceId = placement.gateInstanceId;
	ctx.hostedPlacement = true;
	return ctx;
}

void PlayerLifecycleSystem::HandleHostedPlacement(const HostedPlacement &placement)
{
	auto ctx = HostedPlacementContext(placement);
	if (!ctx)
	{
		LOG_ERROR << "[HostedPlacement] malformed hosted placement dropped: player=" << placement.playerId
				  << " scene=" << placement.sceneId << " owner_epoch=" << placement.ownerEpoch
				  << " session=" << placement.sessionId << " login_generation=" << placement.loginGeneration
				  << " owner_revision=" << placement.ownerRevision;
		return;
	}
	const bool existingEntity = tlsEcs.GetPlayer(placement.playerId) != entt::null;
	LOG_INFO << "[HostedPlacement] hosted placement received: player=" << placement.playerId
			 << " scene=" << placement.sceneId << " owner_epoch=" << placement.ownerEpoch
			 << " session=" << placement.sessionId << " login_generation=" << placement.loginGeneration
			 << " existing_entity=" << existingEntity;
	// 跨节点搬来的(本节点没有他的实体):先登记看护,这一次入场链没建出实体时由 SweepHostedPlacementRetries 有限次重试
	// (hosted_placement_retry.h,player-connection-lost-hold.md §4.4)。同节点换图(有实体)不登记:失败了他还在原场景里。
	if (!existingEntity)
	{
		RegisterHostedPlacementWatch(placement, HostedRetryClock::now());
	}
	// 与 gate 路由同一条入场链:先在全局 SQL 登记角色入场、注册交接栅栏,再复用实体或认领载入(RoleAdmissionSystem 激活)。
	RoleAdmissionSystem::RequestEnter(placement.playerId, std::move(*ctx));
}

void PlayerLifecycleSystem::SweepHostedPlacementRetries(hosted_placement_retry::Clock::time_point now)
{
	if (tlsHostedPlacementWatches.empty())
	{
		return;
	}
	// 先收集、后处置:结清会改表;发读 / 发起入场链也可能当场改表(读发不出去时推迟,入场链同步拒绝)。
	const bool retryAllowed = HostedPlacementRetryAllowed();
	std::vector<std::pair<Guid, hosted_placement_retry::TickAction>> actions;
	for (const auto &[playerId, entry] : tlsHostedPlacementWatches)
	{
		hosted_placement_retry::TickFacts facts;
		facts.entityPresent = tlsEcs.actorRegistry.valid(tlsEcs.GetPlayer(playerId));
		facts.attemptInFlight = HostedPlacementAttemptInFlight(playerId);
		facts.pastWatchDeadline = now >= entry.watch.deadline;
		facts.pastNextAt = now >= entry.watch.nextAt;
		auto action = hosted_placement_retry::DecideTick(entry.watch, facts);
		if (action == hosted_placement_retry::TickAction::kRead && !retryAllowed)
		{
			action = hosted_placement_retry::TickAction::kWait; // 节点要走了:不读、不重试,到总预算自然放弃
		}
		if (action != hosted_placement_retry::TickAction::kWait)
		{
			actions.emplace_back(playerId, action);
		}
	}
	for (const auto &[playerId, action] : actions)
	{
		const auto it = tlsHostedPlacementWatches.find(playerId);
		if (it == tlsHostedPlacementWatches.end())
		{
			continue;
		}
		switch (action)
		{
		case hosted_placement_retry::TickAction::kResolveLanded:
			EndHostedPlacementWatch(playerId, HostedWatchEnd::kLanded, "entity_present");
			break;
		case hosted_placement_retry::TickAction::kGiveUpTimeout:
			EndHostedPlacementWatch(playerId, HostedWatchEnd::kGaveUp, "watch_budget_exceeded");
			break;
		case hosted_placement_retry::TickAction::kGiveUpExhausted:
			EndHostedPlacementWatch(playerId, HostedWatchEnd::kGaveUp, "retries_exhausted");
			break;
		case hosted_placement_retry::TickAction::kStartBackoff:
			hosted_placement_retry::StartBackoff(it->second.watch, now);
			LOG_INFO << "[HostedPlacementRetry] attempt ended without an entity player=" << playerId
					 << " scene=" << it->second.placement.sceneId << " retries=" << it->second.watch.retriesDone << "/"
					 << hosted_placement_retry::kMaxRetries << "; re-checking the placement in "
					 << std::chrono::duration_cast<std::chrono::milliseconds>(it->second.watch.nextAt - now).count() << "ms";
			break;
		case hosted_placement_retry::TickAction::kRead:
			SendHostedPlacementRead(playerId, now);
			break;
		case hosted_placement_retry::TickAction::kWait:
		case hosted_placement_retry::TickAction::kCount:
			break;
		}
	}
}

std::size_t PlayerLifecycleSystem::HostedPlacementRetriesPending()
{
	return tlsHostedPlacementWatches.size();
}

std::optional<hosted_placement_retry::Watch> PlayerLifecycleSystem::PeekHostedPlacementRetry(Guid playerId)
{
	const auto it = tlsHostedPlacementWatches.find(playerId);
	if (it == tlsHostedPlacementWatches.end())
	{
		return std::nullopt;
	}
	return it->second.watch;
}

void PlayerLifecycleSystem::ExpireConnectionLostHolds(connection_lost_hold::Clock::time_point now)
{
	// 先收集、后处置:退出会摘组件、可能当场销毁实体,遍历 view 时改 registry 是未定义行为。
	// 判定(含挂机月卡的离线托管)在 connection_lost_hold::JudgeHold:墙钟只用来比月卡的到期 Unix 秒,窗口仍按单调时钟。
	const uint64_t nowUnixSec = TimeSystem::NowSecondsUTC();
	const auto verdictOf = [now, nowUnixSec](const PlayerConnectionLostComp &held) {
		return connection_lost_hold::JudgeHold(now - held.lostAt, held.afkPass, held.afkPassExpiresAtSec, nowUnixSec,
											   held.afkProbeInFlight);
	};
	std::vector<Guid> due;
	std::vector<entt::entity> probe;
	std::vector<entt::entity> followRecheck;
	auto view = tlsEcs.actorRegistry.view<PlayerConnectionLostComp>();
	for (const auto entity : view)
	{
		const auto *guid = tlsEcs.actorRegistry.try_get<PlayerGuidComp>(entity);
		if (guid == nullptr)
		{
			// 只由 HandleClientConnectionLost 与托管落点入场(EnterHostedHold)挂,两处都要求实体有 Guid;没有 Guid 的实体回查不到也处置不了。
			continue;
		}
		const auto &held = view.get<PlayerConnectionLostComp>(entity);
		switch (verdictOf(held))
		{
		case connection_lost_hold::HoldVerdict::kExit:
			due.push_back(guid->value);
			break;
		case connection_lost_hold::HoldVerdict::kProbe:
			probe.push_back(entity);
			break;
		default:
			break;
		}
		// 托管中的队员到了自己的那一秒:替他重新检查一次跟随(没接在队长身后的才真发读,见 OnOfflineHostingHeartbeat)。
		if (connection_lost_hold::IsHosting(held.hostingStarted, held.afkPass, held.afkPassExpiresAtSec, nowUnixSec) &&
			connection_lost_hold::IsHostedFollowRecheckDue(guid->value, nowUnixSec))
		{
			followRecheck.push_back(entity);
		}
	}
	// 查月卡只改保留组件的字段、不增删组件,遍历结束后统一发。
	for (const auto entity : probe)
	{
		AfkHostingSystem::Probe(entity);
	}
	// 跟随检查只发异步读、不增删本系统的组件,同样在遍历之后、处置到期退出之前发(team-follow-server-trail.md §3.7)。
	for (const auto entity : followRecheck)
	{
		PlayerTeamSystem::OnOfflineHostingHeartbeat(entity);
	}

	auto &counters = tlsConnectionLostHoldCounters;
	for (const Guid playerId : due)
	{
		// 按 id 重查、重判:前一个玩家的退出可能已经改了 registry。
		const auto entity = tlsEcs.GetPlayer(playerId);
		if (!tlsEcs.actorRegistry.valid(entity))
		{
			continue;
		}
		const auto *held = tlsEcs.actorRegistry.try_get<PlayerConnectionLostComp>(entity);
		if (held == nullptr || verdictOf(*held) != connection_lost_hold::HoldVerdict::kExit)
		{
			continue;
		}
		const SessionId lostSessionId = held->sessionId;
		const bool hosted = held->hostingStarted;
		// 先摘保留再退出:到期是保留自己的收尾,不算"被别的退出取代"(HandleExitGameNode 只对仍挂着保留的实体计后者)。
		// held 指针此后悬空。退出原因本来就是 kClientDisconnect,退出意图照常记 clientDisconnected。
		tlsEcs.actorRegistry.remove<PlayerConnectionLostComp>(entity);
		++counters.expired;
		if (hosted)
		{
			// 月卡到期退出前封存收获简报,随下面的退出存盘一起落库,下次登录仍能看到完整托管收获。
			AfkPassSystem::OnHostingEnded(entity, nowUnixSec, /*requestSave=*/false);
			LOG_INFO << "[ConnectionLostHold] offline hosting of player " << playerId
					 << " ended (AFK pass expired or could not be confirmed); exiting as client disconnect"
					 << " (lost_session=" << lostSessionId << " expired_total=" << counters.expired << ")";
		}
		else
		{
			LOG_INFO << "[ConnectionLostHold] hold of player " << playerId << " expired after "
					 << connection_lost_hold::kHoldWindow.count() << "s without a reconnect; exiting as client disconnect"
					 << " (lost_session=" << lostSessionId << " expired_total=" << counters.expired << ")";
		}
		// 与原来断线即退出同一条路:存盘、落地后写断线释放标记、销毁。
		HandleExitGameNode(entity, ExitCause::kClientDisconnect);
	}
}

void PlayerLifecycleSystem::HandleExitGameNode(entt::entity player, ExitCause cause)
{
	// 陈旧句柄的 try_get 会返回空;这里先 valid 是为了保护后续 emplace 和实际退出副作用。
	if (!tlsEcs.actorRegistry.valid(player))
	{
		LOG_ERROR << "HandleExitGameNode: Player entity is not valid";
		return;
	}

	EnsureExitStatsTimer();

	const auto* g = tlsEcs.actorRegistry.try_get<PlayerGuidComp>(player);
	const Guid exitingPlayerId = g != nullptr ? g->value : kInvalidGuid;
	LOG_INFO << "HandleExitGameNode: Player " << exitingPlayerId << " is exiting the scene node"
			 << " (cause=" << player_exit::ExitCauseName(cause) << ")";

	// 断线保留中的角色被别的退出取代(租约到期的会话结束释放、排空 / 疏散、停机、交易封存……):摘掉保留,会话早已断开,
	// 下面首次挂退出意图时记 clientDisconnected,改派票据据此作废(docs/design/player-connection-lost-hold.md §4)。
	// 保留到期自己的收尾在调这里之前已摘掉组件,不走这一段。保留与退出不会同时存在(进入保留要求不在退出中),
	// 所以"已在退出中"分支不用再看它。
	const bool heldAfterConnectionLost = tlsEcs.actorRegistry.any_of<PlayerConnectionLostComp>(player);
	if (heldAfterConnectionLost)
	{
		tlsEcs.actorRegistry.remove<PlayerConnectionLostComp>(player);
		auto &holdCounters = tlsConnectionLostHoldCounters;
		// 排空 / 疏散刚给离线托管中的他发了托管票据(EnqueueRelocateTicket 在调这里之前登记):这次退出是搬家,不是托管结束 ——
		// 存盘落地后改派发托管落点,到目标节点按断线托管重建保留(player-connection-lost-hold.md §4.3)。
		const auto relocateTicket = tlsEmergencyRelocateTickets.find(exitingPlayerId);
		if (relocateTicket != tlsEmergencyRelocateTickets.end() && relocateTicket->second.hosted.has_value())
		{
			++holdCounters.hostedRelocating;
			LOG_INFO << "[ConnectionLostHold] offline-hosted player " << exitingPlayerId << " is being relocated (cause="
					 << player_exit::ExitCauseName(cause) << "); hosting continues on the destination node"
					 << " (hosted_relocating_total=" << holdCounters.hostedRelocating << ")";
		}
		else
		{
			++holdCounters.supersededByExit;
			LOG_INFO << "[ConnectionLostHold] exit of held player " << exitingPlayerId << " (cause="
					 << player_exit::ExitCauseName(cause) << ") supersedes the hold (superseded_total="
					 << holdCounters.supersededByExit << ")";
		}
	}

	if (tlsEcs.actorRegistry.all_of<UnregisterPlayer>(player))
	{
		// 已在退出中:不重挂,只合并原因(原因保持第一次的,按规则粘性置位 releaseMarkSuppressed)。
		// devBypassSuppressesTransfer 取 scene 侧 dev 开关(SCENE_DEV_UNSAFE_CROSS_NODE_HANDOFF,默认关 = 生产口径,
		// 须与 scene_manager 的 AllowUnsafeCrossNodeHandoff 同步打开,M6)。
		if (auto *intent = tlsEcs.actorRegistry.try_get<PlayerExitIntentComp>(player))
		{
			player_exit::MergeExitCause(*intent, cause, IsDevUnsafeCrossNodeHandoff());
			LOG_INFO << "Player " << exitingPlayerId << " is already marked for unregistration"
					 << " (cause=" << player_exit::ExitCauseName(intent->cause)
					 << ", incoming=" << player_exit::ExitCauseName(cause)
					 << ", release_mark_suppressed=" << intent->releaseMarkSuppressed << ")";

			// 重存到上限仍不收敛、被保留的实体:再来一次退出请求时补发一次存盘(轮次清零,重新计)。
			// 停机时 RedisSystem 已取消周期存盘、drain 只对不在退出中的实体重发退出,exitAllPlayers 这一次
			// 就是它最后的落盘机会;平时的 s2s LeaveScene / 排空 / 疏散同样给它一个出口。有在途 / 排队的存盘
			// 时不插手,等它落地由退出分支照常判定。
			if (exitingPlayerId != kInvalidGuid &&
				player_exit::ShouldRekickExhaustedExit(intent->resaveRounds, player_exit::kMaxExitResaveRounds,
													   HasUnsettledPlayerSave(exitingPlayerId)))
			{
				const Guid retainedPlayerId = exitingPlayerId;
				intent->resaveRounds = 0;
				exit_persist_stats::Inc(exit_persist_stats::Get().exhaustedRekick);
				LOG_WARN << "HandleExitGameNode: player " << retainedPlayerId
						 << " was retained after exhausting its exit re-saves; saving once more"
						 << " (incoming cause=" << player_exit::ExitCauseName(cause) << ", metric=exit_exhausted_rekick)";
				StopMotionForExit(player); // 纵深防御:退出发起时已清过,这里再清一次不改变语义
				const auto saveResult = SavePlayerImpl(player, /*allowSkipWhenPersisted=*/true);
				if (saveResult == SaveResult::kRejected)
				{
					LOG_ERROR << "HandleExitGameNode: retained player " << retainedPlayerId
							  << " could not be saved; discarding without persisting (metric=save_marshal_refused)";
					DestroyDeposedPlayer(retainedPlayerId, "exit_save_refused");
					return;
				}
				if ((saveResult == SaveResult::kAlreadyPersisted || saveResult == SaveResult::kHandoffAlreadyRequested) &&
					!HasUnsettledPlayerSave(retainedPlayerId))
				{
				// 没写盘(快路径判"盘上已是同一份",或交接已发起不得再写)且没有未落地的存盘:
				// 盘上就是当前内存,直接收尾。intent / g 此后悬空,不再使用。
				LOG_INFO << "Player marked for unregistration: " << retainedPlayerId
						 << " (converged on exhausted re-kick)";
				FinishExitAfterPersist(retainedPlayerId);
				}
			}
		}
		else
		{
			// 成对约定被破坏(不该发生)。不在这里补挂:补挂的意图抄不到退出那一刻的会话,只会让落地回调
			// 误判;留给落地回调按"意图缺失"fail-closed 处理(计 exit_intent_missing)。
			LOG_ERROR << "Player " << exitingPlayerId
					  << " is already marked for unregistration but has no PlayerExitIntentComp";
		}
		return;
	}

	auto& unregisterTag = tlsEcs.actorRegistry.emplace<UnregisterPlayer>(player);
	unregisterTag.set_logout_initiated_ms(TimeSystem::NowMillisecondsUTC());
	// 退出/疏散已提交,存盘等待期间实体仍可能活着;旧镜像完成不得再提示或自动进场。
	tlsEcs.actorRegistry.remove<PlayerMirrorCreateInFlightComp>(player);

	// 与 UnregisterPlayer 成对挂(见 player_exit_intent.h)。sessionAtExit 必须此刻抄:落地回调要凭它
	// 区分"退出会话本身还在 SessionMap 里"(不算取代,Z1)与"已被一个更新的会话取代"。
	{
		PlayerExitIntentComp intent;
		if (const auto *sessionSnapshot = tlsEcs.actorRegistry.try_get<PlayerSessionSnapshotComp>(player))
		{
			intent.sessionAtExit = sessionSnapshot->gate_session_id();
		}
		intent.cause = cause;
		// 会话是不是已经死了(粘性;之后再来的客户端断线由 MergeExitCause 置位)。改派票据据此作废。
		// 断线保留中的角色会话早已断开,无论这次退出的原因是什么都算(docs/design/player-connection-lost-hold.md §4)。
		intent.clientDisconnected = cause == ExitCause::kClientDisconnect || heldAfterConnectionLost;
		// 源场景必须此刻抄:下面的 LeaveCurrentScene 会摘掉 SceneEntityComp,而疏散 / 排空的改派要等退出收敛之后才发,
		// 那时已无从知道玩家是从哪个场景被排走的。改派的确认核实拿它与 Redis 里的 location 比:仍指向这个场景 = 改派
		// 没生效。对"整节点疏散时本来就已在退出中"的玩家同样有效(那时只合并原因,这里抄下的值还在)。
		// 源场景已销毁时 try_get 返回空,不记 sceneIdAtExit。
		if (const auto *sceneComp = tlsEcs.actorRegistry.try_get<SceneEntityComp>(player); sceneComp != nullptr)
		{
			if (const auto *sceneInfo = tlsEcs.sceneRegistry.try_get<SceneInfoComp>(sceneComp->sceneEntity))
			{
				intent.sceneIdAtExit = sceneInfo->scene_id();
			}
		}
		tlsEcs.actorRegistry.emplace_or_replace<PlayerExitIntentComp>(player, intent);
	}

	// 退出即冻结运动学,必须在第一次存盘之前:否则 MovementSystem 继续推进 Transform,落地内容永远追不上
	// 内存,退出分支重存到上限后保留实体(Z1 以"超限保留"的形态回来)。
	StopMotionForExit(player);

	// Remove entity from AOI grid immediately so the AOI system stops
	// sending messages to the (already-disconnected) gate session.
	PlayerSceneSystem::LeaveCurrentScene(player);

	// 下线审计快照(回档兜底):请求先进审计队列,紧接着的最终存盘(带 release)把它交给 go/db,
	// go/db 按这一笔提交后的行拼出整档、同一个事务写进发件箱(docs/design/player-audit-outbox.md §5.5)。
	// 只在会话真正结束时拍:换图、排空、疏散之后玩家在别处接着玩,那不是离场(player_exit::ContinuesSessionElsewhere)。
	if (!player_exit::ContinuesSessionElsewhere(cause))
	{
		(void)SnapshotSystem::RequestAuditSnapshot(player, SNAPSHOT_LOGOUT);
	}

	auto saveResult = SavePlayerImpl(player, /*allowSkipWhenPersisted=*/true);
	if (saveResult == SaveResult::kRejected)
	{
		LOG_ERROR << "HandleExitGameNode: save refused for player " << exitingPlayerId
				  << "; discarding without persisting (metric=save_marshal_refused)";
		DestroyDeposedPlayer(exitingPlayerId, "exit_save_refused");
		return;
	}

	// 快路径只比了"上次落地的快照",没看同 key 还有没有在途 / 排队中的存盘(§12.6.4 M4 / Z2):
	// 例如更早一次内容不同的周期存盘正在退避重试,此刻销毁实体,那笔写随后落地会把盘改回去,
	// 而内存里的最新态已经没了。有未落地的存盘就改走一次真实存盘(与排队值合并,只留最新),
	// 落地后由 HandlePlayerAsyncSaved 的退出分支按收敛规则收尾。
	if (saveResult != SaveResult::kQueued && exitingPlayerId != kInvalidGuid && HasUnsettledPlayerSave(exitingPlayerId))
	{
		exit_persist_stats::Inc(exit_persist_stats::Get().fastpathDeferred);
		LOG_INFO << "HandleExitGameNode: player " << exitingPlayerId
				 << " matches its last persisted snapshot but still has an unsettled save; forcing a real save"
				 << " before finishing exit (metric=exit_fastpath_deferred)";
		saveResult = SavePlayerImpl(player, /*allowSkipWhenPersisted=*/false);
		if (saveResult != SaveResult::kQueued)
		{
			if (saveResult == SaveResult::kRejected)
			{
				DestroyDeposedPlayer(exitingPlayerId, "exit_save_refused");
				return;
			}
			// 交接已发起时等旧存盘落地再判收敛;标记若已写,由回调的"退出优先"分支撤回。
			LOG_WARN << "HandleExitGameNode: player " << exitingPlayerId
					 << " could not force a save; keeping the entity until persistence is established";
			return;
		}
	}

	if (saveResult == SaveResult::kAlreadyPersisted || saveResult == SaveResult::kHandoffAlreadyRequested)
	{
		// proto-compare 快路径判定"Redis 里已经是同一份数据",于是本次不写盘,
		// HandlePlayerAsyncSaved **永远不会**被调用。
		//
		// 旧实现到这里就 return 了,于是 UnregisterPlayer 标记的实体、SessionMap 条目、
		// tlsEcs.playerList 条目全部留在内存里再也不清 —— 玩家看起来"还在线",
		// 重连时还得靠别的兜底路径。AFK 踢下线是最容易命中的场景:玩家挂机不动,
		// 数据与上一次周期存盘逐字节相同,快路径必然跳过。
		//
		// 数据已经在盘上,直接跑与存盘回调相同的收尾。
		LOG_INFO << "HandleExitGameNode: player " << exitingPlayerId
				 << " persistence prerequisite established; finishing exit inline"
				 << " handoff_already_requested=" << (saveResult == SaveResult::kHandoffAlreadyRequested);
		FinishExitAfterPersist(exitingPlayerId);
		return;
	}

	// Re-login race protection (todo.md #280). The save is now in flight.
	// THREE layers cover the read-stale-data window between SavePlayer
	// being enqueued here and HandlePlayerAsyncSaved firing:
	//
	//   1. Same-node reconnect — EnterScene() clears the UnregisterPlayer tag
	//      so HandlePlayerAsyncSaved drops the stale unregister intent and
	//      leaves the live entity alone (see EnterScene step 0).
	//
	//   2. Cross-node reconnect — player_locator holds a 30s Redis lease
	//      (DefaultTTLSeconds in player_locator.yaml). Any re-login within
	//      that window is steered back to the original node, which falls
	//      back to layer 1.
	//
	//   3. Save-exceeds-lease anomaly — if Redis/Kafka backoff pushes the
	//      save past 30s the player CAN appear on a fresh node before
	//      HandlePlayerAsyncSaved fires. HandlePlayerAsyncSaved logs a
	//      "save outran reconnect lease" warning by comparing
	//      logout_initiated_ms; ops watch the warning and follow up if
	//      it's not just a one-off spike.
	//
	// IsPlayerExitPending() exposes layers 1–2 for callers that want to query
	// rather than rely on the implicit ECS-marker convention.
}

void PlayerLifecycleSystem::FinishExitAfterPersist(Guid playerId)
{
	if (playerId == kInvalidGuid)
	{
		LOG_ERROR << "FinishExitAfterPersist: invalid player id";
		return;
	}
	// 换了客户端的复用正在等认领:实体留给认领的结论。认领成功就复用(EnterScene 取消退出);入场没成时
	// HandlePlayerStoreClaimed 强制补存一笔,退出借那一笔的落地回调重新收尾。这里收尾的话,复用到时实体已经没了。
	if (IsReuseClaimPending(playerId))
	{
		LOG_INFO << "FinishExitAfterPersist: player " << playerId
				 << " is being reused by a new client and the claim before reuse is pending; keeping the entity for its outcome";
		return;
	}

	const auto playerEntity = tlsEcs.GetPlayer(playerId);
	// 本分支里交接标记已写(交接 EnterScene 可能在途):A1′ 不写断线释放标记(M11)。
	bool exitWonOverIssuedHandoff = false;

	// 归属交接在途(PlayerTravelHandoffComp):退出优先。交接只在"状态已落盘 + 输入已冻结"
	// 之后发起,盘上就是最新状态,本地实体没有任何目的地还要等的东西 —— 直接按普通退出销毁。
	// scene_manager 那边的应答随后到达时实体已不在,DispatchEnterSceneReply 幂等忽略;
	// 它若已放行,location 已指向目标(跨 zone 时 node 为空),下次登录按 Offline-Return 规则处理。
	if (tlsEcs.actorRegistry.valid(playerEntity) &&
		tlsEcs.actorRegistry.any_of<PlayerTravelHandoffComp>(playerEntity))
	{
		// 先抄后摘:handoff 标记写没写过、原文是什么只有组件知道(markEpoch != 0 = BeginTravelHandoff
		// 的 SET 已发出,原文 = "{markEpoch}:{requestedAtMs}")。
		const auto &travelIntent = tlsEcs.actorRegistry.get<PlayerTravelHandoffComp>(playerEntity);
		const auto holderFence = travelIntent.holderFence;
            const auto publishedFence = travelIntent.publishedFence.empty() ? holderFence : travelIntent.publishedFence;
            const uint64_t handoffMarkEpoch = travelIntent.markEpoch;
		const uint64_t handoffRequestedAtMs = travelIntent.requestedAtMs;
		const bool handoffMarkWritten = handoffMarkEpoch != 0 && handoffRequestedAtMs != 0;
		LOG_INFO << "FinishExitAfterPersist: player " << playerId
				 << " exited during ownership handoff; dropping handoff intent (exit wins)"
				 << " handoff_mark_written=" << handoffMarkWritten;
		travel_handoff_stats::Inc(travel_handoff_stats::Get().exitWins);
		tlsEcs.actorRegistry.remove<PlayerTravelHandoffComp>(playerEntity);
		if (!RoleAdmissionSystem::IsSealed(playerId)) tlsEcs.actorRegistry.remove<PlayerFrozenComp>(playerEntity);

		// 这次交接的资格必须撤销、写过的标记必须撤回(WithdrawHandoffMark;在线的 AbortTravelHandoff 另走自己的撤销,
		// 确认之前保持冻结)。scene_manager 这次若没有推进 epoch(请求没发出去 / 回了非放行错误 / 重挑频道挑回本节点不铸造;
		// 路由失败回滚见下),标记 "{E}:{ms}" 在 300s TTL 内仍等于当前 owner_epoch,换手门会凭它放行跨节点落点。
		// 玩家回到本节点的那条路径有入场登记兜住:重新载入与接回原实体都先过 kRegisterFenceLua,它原子删掉继承下来的
		// 标记、换掉资格原件(有这道登记之前,接回原实体不经它,同落点重连后继续玩、再跨节点换图会凭旧标记免存盘
		// 过门 → 回档,这次撤回当初就是为它加的)。撤回现在管的是登记管不到的两样:不经本节点的跨节点落点(例如重登时
		// 原场景回落到别的节点)可能凭旧标记被放行,早于本节点的退出存盘收敛;标记还没写出(markEpoch == 0)时,发布命令
		// (H→F + 写标记)可能还在路上,资格先转成 R,迟到的发布必因 CAS 失败。
		// 撤回的最坏后果:scene_manager 恰好卡在预检与铸造 Lua 之间 → Lua 回"标记已撤回"(18)、
		// 未改任何状态,而玩家本来就在退出;它若已经铸造完,这次撤回无害。
		// 撤回脚本先核资格仍是本次交接的 H / F / R,再删毫秒戳相同的标记(handoff_sql_barrier::kRevokeFenceLua),
		// 所以不依赖"排在 DispatchEmergencyRelocate 之前":资格一旦被别的写者轮换(疏散改派写出自己的释放标记、新的入场登记),
		// 迟到 / 重发的撤回回 0、一个字节都不改,删不到它们的标记。Redis 不通或应答丢失时不靠 TTL 兜底:条目留在待撤回表里
		// 重试到确认为止,期间本节点不替该玩家发 EnterScene(IsSceneChangeBusy)。
		// HandlePlayerAsyncSaved 里同名的"退出优先"分支也做同样的撤回:交接发起之后 SavePlayer 虽然
		// 直接跳过,但 HandleExitGameNode 的 M4 分支会在那时改为等一笔更早的未落地存盘,它落地时
		// requestedAtMs 可能已非 0(标记已写)。
		// GO-2(§12.8):scene_manager 推路由失败后的单调回滚会把 "E:t" 转写成 "E+2:t",但不动资格原件。资格仍是本次交接的,
		// 撤回按毫秒戳会把转写标记一并删掉(与取证脚本 handoff_sql_barrier::kJudgeOutcomeLua 只删本族同一口径;2026-10-23 之前按原文
		// 比对、删不到它)。这是安全方向:标记只会让换手门放行,删掉它最多让跨节点重登多等(回 18,直到断线租约到期清掉
		// location,或落回本节点),不回档。
		// **禁止**为了"删干净"改成无条件 DEL:那会删掉现任持有者此刻的活标记(player_lifecycle.h 的 travel_outcome 段
		// "为什么只删本族")。
		if (!holderFence.empty())
		{
			WithdrawHandoffMark(playerId, handoffMarkEpoch, handoffRequestedAtMs, "exit wins", holderFence, publishedFence);
			exitWonOverIssuedHandoff = true;
		}
	}

	// 交易封存的Frozen由目录世代控制，随实体销毁；其余只应与PlayerTravelHandoffComp成对。
	// 非交易路径走到这里还带着 Frozen
	// 说明有路径漏摘 —— 记一条错误日志后解冻继续退出,绝不悬挂:这里原先是"等 ACK 或 reaper"的
	// 挂起分支,而 player_migrate 搬数据链已下线(CZ-1),没有任何人会再来解它。
	if (tlsEcs.actorRegistry.valid(playerEntity) &&
		tlsEcs.actorRegistry.any_of<PlayerFrozenComp>(playerEntity) && !RoleAdmissionSystem::IsSealed(playerId))
	{
		LOG_ERROR << "FinishExitAfterPersist: orphan PlayerFrozenComp without handoff intent, player "
				  << playerId << "; unfreezing (exit wins)";
		if (!RoleAdmissionSystem::IsSealed(playerId)) tlsEcs.actorRegistry.remove<PlayerFrozenComp>(playerEntity);
	}

	// 改派登记要记一笔"本节点替他发出的更早 EnterScene 还可能被 scene_manager 处理"(实体销毁之后就无从得知了):
	//   * 退出优先作废的那次交接,标记已写 → 它的 EnterScene 可能还在排队(与 A1′ 共用同一个判据,见 player_exit_intent.h);
	//   * 实体上还挂着在途的普通换图,发出不满一个 settle 窗口。
	// 换手门只比标记的代际:那条更早的请求可以凭改派刚写的同代标记过门。所以为真时,改派被拒也不能马上踢,
	// 核实要等到 settle 再读(relocate_confirm::RequestOutcomeUnsettled)。
	// 已知漏报:普通换图的传输失败会当场摘掉在途组件(DispatchEnterSceneTransportFailure),此后一个 settle 窗口内被
	// 排空的玩家读不到它。后果只伤活性(被瞬时拒绝后立即踢,那条换图随后才被放行,重登即恢复)。
	const bool exitEntityValid = tlsEcs.actorRegistry.valid(playerEntity);
	const PlayerExitIntentComp *exitIntent =
		exitEntityValid ? tlsEcs.actorRegistry.try_get<PlayerExitIntentComp>(playerEntity) : nullptr;
	bool earlierEnterSceneMayReply = player_exit::HandoffEnterSceneMayBeInFlight(exitWonOverIssuedHandoff, exitIntent);
	if (exitEntityValid)
	{
		if (const auto *inFlight = tlsEcs.actorRegistry.try_get<PlayerSceneChangeInFlightComp>(playerEntity))
		{
			// settle 窗口从 scene_manager 的 gRPC deadline 派生,与待确认表登记时用的是同一个取值。
			const auto settleWindow =
				relocate_confirm::BudgetsFor(grpc_call_deadline::Get(eNodeType::SceneManagerNodeService)).settleWindow;
			const auto settleWindowMs = std::chrono::duration_cast<std::chrono::milliseconds>(settleWindow).count();
			earlierEnterSceneMayReply =
				earlierEnterSceneMayReply ||
				relocate_confirm::SceneChangeReplyMayArrive(/*hasInFlight=*/true, TimeSystem::NowMillisecondsUTC(),
															inFlight->sentAtMs, static_cast<uint64_t>(settleWindowMs));
		}
	}

	// 顺序不能反:先改派再摘 session 的话,改派用到的 session 已经没了;
	// 先销毁实体再改派的话,票据里的 gate/session 也拿不到。
	// 改派只需要票据里抄下来的信息,所以放在最前面。
	const bool relocateTicketConsumed = DispatchEmergencyRelocate(playerId, earlierEnterSceneMayReply);

	// A1′ 断线释放标记(§12.6.3 第二步):改派之后(改派消费了票据就由它写标记,A1′ 不覆盖)、摘会话之前
	// (实体、意图组件、owner_epoch 此刻都还在)。条件与计数见 WriteExitReleaseMarkIfEligible。
	WriteExitReleaseMarkIfEligible(playerId, playerEntity, relocateTicketConsumed, exitWonOverIssuedHandoff);
	PlayerInboxSystem::OnPlayerLeaving(playerEntity); // 退出存盘已收敛:只对已落盘的待确认结局补发 Ack,不等回包(评审 M4)
	PlayerMailOutboxSystem::OnPlayerLeaving(playerEntity); // 同上:还欠着的待寄邮件各寄一次,不等他下次上线

	RemovePlayerSession(playerId);
	LOG_INFO << "Player session removed";
	DestroyPlayer(playerId);
}

namespace
{
	// 玩家此刻所在场景的改派去向提示(relocate_target.h,docs/design/scene-node-planned-drain.md §4.4)。
	// 没有场景绑定(载入中、绑定已摘)或读不到场景信息时按副本处理:回默认大世界。只读,不懒建。
	relocate_target::Target RelocateTargetOf(const entt::entity playerEntity)
	{
		const auto *binding = tlsEcs.actorRegistry.try_get<SceneEntityComp>(playerEntity);
		if (binding == nullptr || !tlsEcs.sceneRegistry.valid(binding->sceneEntity))
		{
			return relocate_target::Target{};
		}
		const auto *info = tlsEcs.sceneRegistry.try_get<SceneInfoComp>(binding->sceneEntity);
		if (info == nullptr)
		{
			return relocate_target::Target{};
		}
		return relocate_target::ForScene(info->scene_id(), info->scene_config_id(), info->mirror_config_id(),
										 info->dungeon_config_id());
	}
} // namespace

// 抄一份改派票据并把玩家推进退出流程。
//
// 票据必须在实体销毁前抄:改派要用的 gate / session 与去向提示都挂在实体上,
// HandleExitGameNode 的存盘回调会把实体销毁掉。
//
// 返回 true 表示登记了票据(玩家有活着的 gate 会话,稍后会被改派);
// false 表示玩家已经断线,只存盘不改派。
//
// 供三条路径共用:整节点疏散(身份冲突)、单场景排空(频道缩容、迁移拆老实体、归属对账)与计划排空的限速出队。
// 对玩家的处理完全一样 —— 存盘、带着去向提示改派、销毁本地实体 ——
// 区别只在于**范围**,以及节点自己要不要跟着退出。所以逻辑只写一份。
bool PlayerLifecycleSystem::EnqueueRelocateTicket(entt::entity playerEntity, const char *reasonTag, ExitCause cause)
{
	if (!tlsEcs.actorRegistry.valid(playerEntity))
	{
		return false;
	}
	const auto *guid = tlsEcs.actorRegistry.try_get<PlayerGuidComp>(playerEntity);
	if (guid == nullptr || guid->value == kInvalidGuid)
	{
		return false;
	}

	bool ticketed = false;
	const auto *session = tlsEcs.actorRegistry.try_get<PlayerSessionSnapshotComp>(playerEntity);
	if (session != nullptr && session->gate_session_id() != kInvalidSessionId)
	{
		EmergencyRelocateTicket ticket;
		ticket.playerId = guid->value;
		ticket.sessionId = session->gate_session_id();
		ticket.gateNodeId = GetGateNodeId(session->gate_session_id());
		// 票据的实例号同时是改派待确认条目在入场栅栏里的一处身份(enter_fence.h kRelocateEntry):取会话绑定时记下的实例。
		ticket.gateInstanceId = BoundGateInstanceId(playerEntity, session->gate_session_id());
		ticket.target = RelocateTargetOf(playerEntity);
		tlsEmergencyRelocateTickets.insert_or_assign(guid->value, std::move(ticket));
		ticketed = true;
	}
	else if (const auto hostedIdentity = OfflineHostedIdentity(playerEntity))
	{
		// 离线托管中的角色没有客户端,但服务器替它挂着(组队跟随等):按托管落点搬到别的节点接着托管,而不是存盘下线
		// (docs/design/player-connection-lost-hold.md §4.3、scene-node-planned-drain.md §4.4)。身份要在 HandleExitGameNode
		// 之前取:进了退出流程保留就被摘掉,OfflineHostedIdentity 不再认。普通 25 秒保留(还没确认月卡)不走这里,只存盘。
		EmergencyRelocateTicket ticket;
		ticket.playerId = guid->value;
		ticket.sessionId = hostedIdentity->sessionId;
		ticket.loginGeneration = hostedIdentity->loginGeneration;
		ticket.hosted = *hostedIdentity;
		ticket.target = RelocateTargetOf(playerEntity);
		tlsEmergencyRelocateTickets.insert_or_assign(guid->value, std::move(ticket));
		ticketed = true;
		LOG_INFO << "[" << reasonTag << "] player " << guid->value
				 << " is hosted offline; relocating it through a hosted placement (session=" << hostedIdentity->sessionId
				 << " login_generation=" << hostedIdentity->loginGeneration << ")";
	}
	else if (const auto existing = tlsEmergencyRelocateTickets.find(guid->value);
			 existing != tlsEmergencyRelocateTickets.end() && existing->second.hosted.has_value())
	{
		// 前一次排空 / 疏散已给离线托管中的他发过托管票据,那次退出摘掉了保留(这里不再认得出托管):票据留着,退出收敛时照样
		// 被消费。在线票据不走这里 —— 它们的会话快照还在,上面第一支每次都会按当前会话重抄。
		ticketed = true;
		LOG_INFO << "[" << reasonTag << "] player " << guid->value
				 << " already holds a hosted relocate ticket; keeping it";
	}
	else
	{
		// 没有 gate 会话就没法改派(玩家已经断线),存盘仍然要做。
		LOG_INFO << "[" << reasonTag << "] player " << guid->value
				 << " has no live gate session; persisting only";
	}

	// 已经在退出流程中的玩家这里只合并退出原因(见 HandleExitGameNode),票据仍然登记着,
	// 等它自己的存盘回调到达时一样会被消费。
	HandleExitGameNode(playerEntity, cause);
	return ticketed;
}

void PlayerLifecycleSystem::BeginEmergencyRelocateAll()
{
	if (tlsEmergencyRelocating)
	{
		return;
	}
	tlsEmergencyRelocating = true;

	// 存盘链路会在回调里销毁实体,先把实体列表固化下来再遍历。
	auto view = tlsEcs.actorRegistry.view<Player>();
	std::vector<entt::entity> players(view.begin(), view.end());

	LOG_WARN << "[EmergencyRelocate] node identity lost; persisting and relocating "
			 << players.size() << " online player(s) off this node";

	for (auto entity : players)
	{
		EnqueueRelocateTicket(entity, "EmergencyRelocate", ExitCause::kIdentityConflict);
	}
}

std::size_t PlayerLifecycleSystem::BeginSceneDrain(SceneEntity sceneEntity)
{
	if (!tlsEcs.sceneRegistry.valid(sceneEntity))
	{
		return 0;
	}

	// 场景成员唯一事实源是玩家的绑定。排空低频,接受 O(在线玩家);先快照再退出,不边遍历边删实体。
	std::vector<entt::entity> residents;
	for (const auto entity : tlsEcs.actorRegistry.view<SceneEntityComp, PlayerGuidComp>())
	{
		if (tlsEcs.actorRegistry.get<SceneEntityComp>(entity).sceneEntity == sceneEntity)
		{
			residents.push_back(entity);
		}
	}

	LOG_WARN << "[SceneDrain] draining scene entity " << entt::to_integral(sceneEntity)
			 << ": relocating " << residents.size() << " player(s)" << (tlsPlannedDrain.active ? " (paced)" : "");

	std::size_t relocating = 0;
	for (auto entity : residents)
	{
		// 计划排空期间排队限速(PumpPlannedEvacuations 出队时再发票);平时当场发票。
		const bool counted = tlsPlannedDrain.active ? QueuePlannedEvacuation(entity)
													: EnqueueRelocateTicket(entity, "SceneDrain", ExitCause::kSceneDrain);
		if (counted)
		{
			++relocating;
		}
	}
	return relocating;
}

// ── 计划排空(docs/design/scene-node-planned-drain.md §4.7)─────────────────────────────────────────────────────

void PlayerLifecycleSystem::BeginPlannedDrain(const uint32_t relocationsPerSecond)
{
	if (tlsPlannedDrain.active)
	{
		return;
	}
	tlsPlannedDrain.active = true;
	tlsPlannedDrain.pacer = scene_planned_drain::Pacer(relocationsPerSecond);
	LOG_INFO << "[PlannedDrain] evacuations are paced: relocations_per_second="
			 << (relocationsPerSecond == 0 ? std::string("unlimited") : std::to_string(relocationsPerSecond));
}

bool PlayerLifecycleSystem::QueuePlannedEvacuation(const entt::entity playerEntity)
{
	if (!tlsEcs.actorRegistry.valid(playerEntity))
	{
		return false;
	}
	const auto *guid = tlsEcs.actorRegistry.try_get<PlayerGuidComp>(playerEntity);
	if (guid == nullptr || guid->value == kInvalidGuid)
	{
		return false;
	}
	// 已经登记了改派票据(出队过、或别的路径发过)、或已在队里:不重复排。
	if (tlsEmergencyRelocateTickets.find(guid->value) != tlsEmergencyRelocateTickets.end() ||
		!tlsPlannedDrain.queued.insert(guid->value).second)
	{
		return false;
	}
	tlsPlannedDrain.queue.push_back(guid->value);
	return true;
}

std::size_t PlayerLifecycleSystem::QueueAllPlayersForPlannedDrain()
{
	if (!tlsPlannedDrain.active)
	{
		return 0;
	}
	std::size_t queued = 0;
	for (const auto entity : tlsEcs.actorRegistry.view<Player>())
	{
		const auto *guid = tlsEcs.actorRegistry.try_get<PlayerGuidComp>(entity);
		// 正在退出的(下线、交接、已排过)由各自的收尾处理,不再排。
		if (guid == nullptr || IsPlayerExitPending(guid->value))
		{
			continue;
		}
		if (QueuePlannedEvacuation(entity))
		{
			++queued;
		}
	}
	return queued;
}

void PlayerLifecycleSystem::PumpPlannedEvacuations(const std::chrono::steady_clock::time_point now)
{
	if (!tlsPlannedDrain.active || tlsPlannedDrain.queue.empty())
	{
		return;
	}
	std::size_t allowance = tlsPlannedDrain.pacer.Take(now, tlsPlannedDrain.queue.size());
	while (allowance > 0 && !tlsPlannedDrain.queue.empty())
	{
		const Guid playerId = tlsPlannedDrain.queue.front();
		tlsPlannedDrain.queue.pop_front();
		tlsPlannedDrain.queued.erase(playerId);
		const auto entity = tlsEcs.GetPlayer(playerId);
		if (!tlsEcs.actorRegistry.valid(entity))
		{
			continue; // 排队期间已经走了(下线、换到别的节点):不占名额
		}
		--allowance;
		EnqueueRelocateTicket(entity, "PlannedDrain", ExitCause::kSceneDrain);
	}
}

std::size_t PlayerLifecycleSystem::PlannedEvacuationsQueued()
{
	return tlsPlannedDrain.queue.size();
}

std::size_t PlayerLifecycleSystem::LocalPlayerCount()
{
	return tlsEcs.actorRegistry.view<Player>().size();
}

bool PlayerLifecycleSystem::IsPlannedDrainSettled()
{
	// 与 IsEmergencyRelocateDrained 同一组条件,另加限速队列为空:本地不再持有任何玩家,每一次改派都已发出并有了结论。
	return tlsPlannedDrain.queue.empty() && tlsEmergencyRelocateTickets.empty() &&
		   tlsRelocateHandoffMarksInFlight == 0 && tlsExitReleaseMarksInFlight == 0 && tlsRelocateConfirms.size() == 0 &&
		   tlsEcs.actorRegistry.view<Player>().size() == 0;
}

bool PlayerLifecycleSystem::IsEmergencyRelocateDrained()
{
	if (!tlsEmergencyRelocating)
	{
		return true;
	}
	// 票据清空 = 每个有会话的玩家都已存盘落地并进入改派;
	// 标记在途为 0 = 这些改派的 EnterScene 确实都发出去了(写 handoff 标记是异步的);
	// 实体清空 = 本地不再持有任何玩家状态。
	// 断线释放标记在途为 0(R6):疏散期间 A1′ 按"身份不确认"一律不写,这一项正常恒 0,纳入谓词只为不依赖那条判定。
	// 待确认表清空 = 每一次改派都有了结论(已在别处 / 已落回本节点 / 已踢线 / 已放弃)。不等它的话,节点在 quit loop 时
	// 会把即将到达的拒绝应答丢掉,被拒的玩家就挂在没有实体的会话上 —— 这正是待确认表要收的口。等待受 Node 的冲突
	// drain 看门狗约束;它到期后 Node 走 Shutdown,停机谓词同样等这张表、再给一道看门狗(头文件本函数的注释),
	// 两道都到期还剩的条目才只放弃、不踢。疏散中**这张表里的条目**只读 Redis、只推 gate(凭证补写被身份闸挡住),
	// 不给将死的节点新增任何写。(表之外有一处写:疏散中被同会话进场留下的票据,在停机阶段的退出收尾里照常
	// 做一次改派标记条件写,见 ReconcileRelocateOnReentry。)
	return tlsEmergencyRelocateTickets.empty() &&
		   tlsRelocateHandoffMarksInFlight == 0 &&
		   tlsExitReleaseMarksInFlight == 0 &&
		   tlsRelocateConfirms.size() == 0 &&
		   tlsEcs.actorRegistry.view<Player>().size() == 0;
}

struct PlayerLifecycleSystem::RelocateMarkAttempt
{
	Guid playerId;
	uint64_t seq;
	uint64_t ownerEpoch;
	EmergencyRelocateTicket ticket;
	std::string markValue;
	std::string holderFence;
	std::string publishedFence;
};

bool PlayerLifecycleSystem::DispatchEmergencyRelocate(Guid playerId, bool earlierEnterSceneMayReply)
{
	auto it = tlsEmergencyRelocateTickets.find(playerId);
	if (it == tlsEmergencyRelocateTickets.end())
	{
		return false; // 不在疏散中,或者已经派发过
	}
	// 可写副本:下面读身份组件时要把改派代表的登录代次填进票据(票据之后按值进 Redis 回调)。
	EmergencyRelocateTicket ticket = it->second;
	tlsEmergencyRelocateTickets.erase(it);

	// 实体此刻还在(FinishExitAfterPersist 在本函数返回之后才销毁它):意图组件、当前会话、缓存的 owner_epoch 都要
	// 现在读,之后只剩按值抄下来的东西。实体已无效(不该发生)时三样都按"没有"处理。
	const auto playerEntity = tlsEcs.GetPlayer(playerId);
	const bool entityValid = tlsEcs.actorRegistry.valid(playerEntity);
	const PlayerExitIntentComp *exitIntent =
		entityValid ? tlsEcs.actorRegistry.try_get<PlayerExitIntentComp>(playerEntity) : nullptr;
	SessionId currentSession = kInvalidSessionId;
	uint64_t ownerEpoch = 0;
	// 登录代次与 owner_epoch 同处读:实体销毁之后条目是本节点上唯一记着他的地方,入场会话栅栏拿条目的
	// (会话, 代次) 当他的当前身份(scene-enter-session-fence.md §5.1 第 3 处)。没有身份组件按 0(未知)登记。
	uint64_t loginGeneration = 0;
	if (entityValid)
	{
		if (const auto *snapshot = tlsEcs.actorRegistry.try_get<PlayerSessionSnapshotComp>(playerEntity))
		{
			currentSession = snapshot->gate_session_id();
		}
		if (const auto *epochComp = tlsEcs.actorRegistry.try_get<PlayerOwnerEpochComp>(playerEntity))
		{
			ownerEpoch = epochComp->epoch;
		}
		if (const auto *loginIdentity = tlsEcs.actorRegistry.try_get<PlayerLoginIdentityComp>(playerEntity))
		{
			loginGeneration = loginIdentity->loginGeneration;
		}
		// 改派 EnterScene 的盖章(scene-enter-chain-residuals.md §5.2 ④)按**票据会话**取:会话不符或没有身份组件为 0。
		// 与上面登记进待确认条目的 loginGeneration 不同 —— 那个是实体的当前身份,不看会话。只读,不懒建。
		ticket.loginGeneration = enter_fence::ActingLoginGeneration(
			tlsEcs.actorRegistry.try_get<PlayerLoginIdentityComp>(playerEntity), ticket.sessionId);
		if (const auto* admission = tlsEcs.actorRegistry.try_get<PlayerRoleAdmissionComp>(playerEntity))
		{
			ticket.ownerRevision = admission->ownerRevision;
		}
	}

	// 离线托管的票据(没有客户端,player-connection-lost-hold.md §4.3):断线是它的前提 —— 保留中的角色一进退出,意图就记了
	// clientDisconnected,保留组件也已在 HandleExitGameNode 入口摘掉 —— 所以不按 DecideTicket 判,改按 DecideHostedTicket:
	// 实体又绑上了活会话(新登录接回过),或登录身份已不是票据那一次,就作废,由接回的那次登录照常收尾。改派代表的
	// 登录代次就是托管的那次登录(发票时抄下的)。
	const bool hostedTicket = ticket.hosted.has_value();
	// 托管条目的 gate 实例:断开那次登录所在的进程(登录身份组件记下的),只作条目在入场栅栏里的身份(enter_fence.h kRelocateEntry)。
	// 票据自己的实例号留空:它会进 EnterScene,托管落点不带 gate(scene-enter-chain-residuals.md §14.8)。
	std::string hostedGateInstanceId;
	relocate_confirm::TicketDecision ticketDecision = relocate_confirm::TicketDecision::kDispatch;
	if (hostedTicket)
	{
		const auto *identity = entityValid ? tlsEcs.actorRegistry.try_get<PlayerLoginIdentityComp>(playerEntity) : nullptr;
		const bool identityIsTicketIdentity = identity != nullptr && identity->sessionId == ticket.hosted->sessionId &&
											  identity->loginGeneration == ticket.hosted->loginGeneration;
		ticketDecision = relocate_confirm::DecideHostedTicket(player_exit::IsBoundSession(currentSession),
															  identityIsTicketIdentity);
		ticket.loginGeneration = ticket.hosted->loginGeneration;
		if (identityIsTicketIdentity)
		{
			hostedGateInstanceId = identity->gateInstanceId;
		}
	}
	else
	{
		// 票据作废:本次退出期间客户端已断线(会话已死),或实体当前的会话已不是发票时那一条。给这样的会话改派,
		// scene_manager 放行后路由会在 gate 被丢掉,location 停在一个从未载入该玩家的节点上,租约内重登被挑到别处时
		// 拿不出那一代的标记。不发改派、返回 false:由 A1′ 按第一次退出原因决定写不写断线释放标记(排空时写、疏散时不写)。
		ticketDecision = relocate_confirm::DecideTicket(exitIntent != nullptr && exitIntent->clientDisconnected,
														player_exit::IsBoundSession(currentSession),
														currentSession == ticket.sessionId);
	}
	relocate_confirm_stats::Inc(relocate_confirm_stats::Get().ticketDecisions[static_cast<std::size_t>(ticketDecision)]);
	if (ticketDecision != relocate_confirm::TicketDecision::kDispatch)
	{
		LOG_INFO << "[RelocateConfirm] ticket voided player=" << playerId
				 << " decision=" << relocate_confirm::TicketDecisionName(ticketDecision) << " hosted=" << hostedTicket
				 << " ticket_session=" << ticket.sessionId << " current_session=" << currentSession;
		return false;
	}

	// 换手门(CZ-4):scene_manager 只凭 player:{id}:handoff 放行"已有位置记录的跨节点落点"。
	// 走到这里时存盘已经落地(FinishExitAfterPersist 的前置条件),正是可以写标记的那一刻;
	// 不写的话生产配置(AllowUnsafeCrossNodeHandoff=false)下疏散 / 排空的每一个玩家都会被
	// ErrHandoffPending 挡回来,而本地实体马上就要销毁,玩家只能自己重登。
	// 标记落地之后再发 EnterScene;实体此后立刻销毁,回调只用按值捕获的票据与条目号。
	const auto* originalHolder = tlsEcs.actorRegistry.try_get<PlayerOwnerEpochComp>(playerEntity);
    const std::string holderFence = originalHolder ? originalHolder->handoffFence : "";
    const auto publishedFence = handoff_sql_barrier::RotateFence(holderFence, handoff_sql_barrier::FenceState::kFrozen);
    const bool writeMark = ownerEpoch != 0 && tlsPlayerRedis.connected() && publishedFence.has_value();
	if (writeMark && !SceneTaskScope::IsDurableAccepting())
	{
		relocate_confirm_stats::Inc(relocate_confirm_stats::Get().notSent);
		LOG_WARN << "[EmergencyRelocate] durable tasks stopped before dispatch for player " << playerId;
		return false;
	}
	// 本次**尝试**写的标记原文;不写时为空。只记到条目上进日志。
	const std::string value =
		writeMark ? player_ownership::HandoffRedisValue(ownerEpoch, TimeSystem::NowMillisecondsUTC()) : std::string();

	// 登记进待确认表:必须在销毁实体之前、与票据消费同一个调用栈里做(契约见 relocate_confirm.h)。从这一刻起这次
	// 改派有人盯到有结论为止。逐字段显式赋值:Registration 的缺省值取的是保守一侧,漏赋会让条目白等到 settle。
	relocate_confirm::Registration registration;
	registration.playerId = playerId;
	registration.sessionId = ticket.sessionId;
	registration.loginGeneration = loginGeneration;
	registration.gateNodeId = ticket.gateNodeId;
	registration.gateInstanceId = hostedTicket ? hostedGateInstanceId : ticket.gateInstanceId;
	registration.ownerEpoch = ownerEpoch; // 可能落后于 Redis(回滚把 epoch 推进了而本节点还没取证),只进日志
	registration.sourceSceneId = exitIntent != nullptr ? exitIntent->sceneIdAtExit : 0;
	registration.markValue = value;
    registration.holderFence = holderFence;
    registration.publishedFence = publishedFence.value_or("");
	registration.earlierEnterSceneMayReply = earlierEnterSceneMayReply;
	// 托管条目:会话号、代次与 gate 实例是断开那次登录(上面已填),不推送;重发时要原样带回去向提示与归属修订。
	registration.hosted = hostedTicket;
	registration.target = ticket.target;
	registration.ownerRevision = ticket.ownerRevision;
	const relocate_confirm::Clock::time_point registeredAt = relocate_confirm::Clock::now();
	// "更早请求"还有第三个来源:同一玩家**上一次改派**自己的请求。上一条条目还没收口(只可能在等载入:他刚被一条
	// 路由带回本节点、1s 节拍还没来得及结清)、它的请求结局未定、又还没过它的 settle —— 那条请求仍可能被
	// scene_manager 处理,而且可以凭这次改派刚写的同代标记过门。照样记成"更早请求可能被放行":这次改派被瞬时
	// 拒绝时不立即踢,等到 settle 再读。只覆盖得到旧条目尚未结清的那不到 1s;旧条目已按 landed_here 结清之后
	// 再被排空的,仍是已知漏报(只伤活性,见设计文档 CPP-3 一节的残余)。
	// 这个判据偏保守,会有"假阳性",不要当成漏洞去修:上一条的成功应答若在实体建出之后才到,它走的是
	// DispatchEnterSceneReply 的实体有效分支、不经认领,completionSeen 一直为假 —— 其实那条请求已经完成。
	// 判错的一侧只是这次改派被瞬时拒绝时多等到 settle 才踢、读不到时不盲踢。
	if (const relocate_confirm::Entry *previous = tlsRelocateConfirms.FindPlayer(playerId);
		previous != nullptr && registeredAt < previous->settleAt && relocate_confirm::RequestOutcomeUnsettled(*previous))
	{
		registration.earlierEnterSceneMayReply = true;
	}
	// settle 窗口与等完成通知的预算从 scene_manager 的 gRPC deadline 派生(grpc_call_deadline.h 的要求)。
	const relocate_confirm::Budgets budgets =
		relocate_confirm::BudgetsFor(grpc_call_deadline::Get(eNodeType::SceneManagerNodeService));
	std::optional<relocate_confirm::Entry> superseded;
	// 托管票据与在线票据同样进表(条目带 hosted 标志):表要盯到「已在别处 / 落回本节点 / 结清」,托管条目没生效时不推送、
	// 能证明没被放行就有界重发(relocate_confirm.h 文件头)。不进表的话,停机谓词也不会等它的应答。
	const uint64_t seq = tlsRelocateConfirms.Add(registration, registeredAt, budgets, superseded);
	if (superseded.has_value())
	{
		// 同一玩家上一次改派的条目还没收口就又被排空:只可能是他刚落回本节点、1s 节拍还没来得及把 kLanding 条目结清。
		// 旧条目按 superseded 结清(不踢:玩家本人就在本节点上,正要被再次改派)。别的阶段出现在这里说明"条目存在期间
		// 本节点没有该玩家实体"的契约被破坏了,留一条 ERROR。
		if (superseded->phase != relocate_confirm::Phase::kLanding)
		{
			LOG_ERROR << "[RelocateConfirm] entry of player " << playerId << " seq=" << superseded->seq
					  << " was replaced while in phase " << relocate_confirm::PhaseName(superseded->phase)
					  << " (expected landing): the player had an entity on this node while its relocate was unresolved";
		}
		ConcludeRelocateWithoutKick(*superseded, relocate_confirm::Outcome::kSuperseded,
									relocate_confirm::kVerdictUnread, registeredAt);
	}
	if (seq == 0)
	{
		// 表满:不淘汰在途条目(淘汰 = 放弃对某个玩家的确认),这一次按旧行为发出、不跟踪。
		relocate_confirm_stats::Inc(relocate_confirm_stats::Get().untrackedOverflow);
		LOG_ERROR << "[RelocateConfirm] untracked player=" << playerId << " reason=table_full pending="
				  << tlsRelocateConfirms.size() << " (metric=untracked_overflow)";
	}
	else
	{
		LOG_INFO << "[RelocateConfirm] tracking player=" << playerId << " seq=" << seq << " session=" << ticket.sessionId
				 << " gate=" << ticket.gateNodeId << " owner_epoch=" << ownerEpoch
				 << " source_scene=" << registration.sourceSceneId
				 << " mark=" << (value.empty() ? std::string("none") : value)
				 << " earlier_reply_possible=" << (registration.earlierEnterSceneMayReply ? 1 : 0)
				 << " hosted=" << (hostedTicket ? 1 : 0);
	}

	if (!writeMark)
	{
		// epoch 为 0(按构造不可达:角色登记拒掉 epoch 0 的路由)或 Redis 不可用:照旧直接发。
		// 后者在生产下会被换手门拒绝 —— 写不出落盘凭证就不该被放行,这是 fail-closed 的本意。
		// 被拒之后由待确认表核实并踢线,不再让玩家挂着。
		if (ownerEpoch != 0)
		{
			LOG_ERROR << "[EmergencyRelocate] zone redis unavailable; handoff mark not written for player "
					  << playerId << ", scene_manager will refuse the re-home until the player re-enters";
		}
		TrackRelocateDispatch(playerId, seq, ticket, relocate_confirm::MarkWrite::kNotAttempted);
		return true;
	}
	if (relocate_confirm::Entry *entry = tlsRelocateConfirms.Find(playerId, seq); entry != nullptr)
	{
		entry->markWrite = relocate_confirm::MarkWrite::kPending; // seq 为 0(未跟踪)时 Find 找不到,跳过
	}
	if (!SceneTaskScope::TryStartDurable(PublishAndDispatchRelocate({
			playerId, seq, ownerEpoch, std::move(ticket), value, holderFence, *publishedFence}), "EmergencyRelocate"))
	{
		relocate_confirm_stats::Inc(relocate_confirm_stats::Get().notSent);
		if (const auto* entry = tlsRelocateConfirms.Find(playerId, seq);
			entry != nullptr && entry->phase == relocate_confirm::Phase::kMarkWriting)
		{
			ResolveRelocate(playerId, relocate_confirm::Outcome::kGaveUpUnverified,
							relocate_confirm::kVerdictUnread, relocate_confirm::Clock::now());
		}
		LOG_WARN << "[EmergencyRelocate] durable tasks stopped before dispatch for player " << playerId << " seq=" << seq;
		return false;
	}
	return true;
}

loop_async::Task<void> PlayerLifecycleSystem::PublishAndDispatchRelocate(RelocateMarkAttempt attempt)
{
	auto& loop = *muduo::net::EventLoop::getEventLoopOfCurrentThread();
	const auto playerId = attempt.playerId;
	const auto seq = attempt.seq;
	const auto& value = attempt.markValue;
	// 条件写(GO-2 §12.8):owner_epoch 仍等于本实体缓存的 E 才写 "E:now"(handoff_sql_barrier::kReleaseMarkLua,
	// 与 A1′ 同一段 Lua)。旧写法无条件 SET:scene_manager 推路由失败、已把归属单调回滚到本节点并把标记转写成
	// "E+2:t"、而本节点还没来得及取证时,恰逢疏散 / 排空就会用过期的 E 盖掉转写标记,改派与之后的重登都回 18。
	// 条件写在 epoch 已变时不写,转写标记留着,改派凭它过门;对已被废黜的节点同样不写,比无条件写严格更安全。
	// 无论写没写成都照常发改派,由 scene_manager 的换手门裁决(与改动前一致)。
	// 残余:疏散在回滚**之前**撤回了原标记时回滚回 marker_gone,改派会回 18(三重巧合,cross-zone-scene-travel.md §12.8)。
	// 写的结局(写成 / owner_epoch 已变没写 / 实体缓存的原 H 已被轮换没写(-2,2026-10-23)/ 失败)只记到条目上进日志,
	// **不进任何判定**:没写时 scene_manager 凭的是别人的标记,从"这份原文写没写成"推不出改派有没有被放行、被回滚。
	// 改派没生效要踢线时,凭证由待确认表按那一次核实读到的 owner_epoch、消费条目缓存的原 H 兜底补写
	// (relocate_confirm::DecideCredential)。
	struct MarkReply
	{
		exit_release_mark::MarkWriteResult result = exit_release_mark::MarkWriteResult::kFailed;
		std::string failure = " reason=dispatch_failed";
	};
	const auto reply = co_await loop_async::AwaitCallback<MarkReply>(loop,
		[&attempt, playerId](auto done)
		{
			return SubmitCountedPlayerRedis(tlsRelocateHandoffMarksInFlight,
				[done = std::move(done)](const redisReply* reply)
				{
					const auto result = exit_release_mark::ClassifyMarkWriteReply(ToReplyShape(reply), ReplyInteger(reply));
					done(MarkReply{result, ReplyFailureSuffix(reply)});
				},
				"EVAL %s 3 %s %s %s %s %s %d %b %b", handoff_sql_barrier::kReleaseMarkLua.c_str(),
				player_ownership::OwnerEpochRedisKey(playerId).c_str(), player_ownership::HandoffFenceRedisKey(playerId).c_str(),
				player_ownership::HandoffRedisKey(playerId).c_str(), std::to_string(attempt.ownerEpoch).c_str(),
				attempt.markValue.c_str(), player_ownership::kHandoffMarkTtlSec,
				attempt.holderFence.data(), attempt.holderFence.size(), attempt.publishedFence.data(), attempt.publishedFence.size());
		}, {});
	if (!reply || (co_await boost::asio::this_coro::cancellation_state).cancelled() != boost::asio::cancellation_type::none)
		co_return;

	relocate_confirm::MarkWrite markWrite = relocate_confirm::MarkWrite::kFailed;
	switch (reply->result)
	{
	case exit_release_mark::MarkWriteResult::kWritten:
		markWrite = relocate_confirm::MarkWrite::kWritten;
		break;
	case exit_release_mark::MarkWriteResult::kEpochMoved:
		markWrite = relocate_confirm::MarkWrite::kEpochMoved;
		LOG_INFO << "[EmergencyRelocate] handoff mark not written for player " << playerId << " mark=" << value
				 << ": owner_epoch moved on (e.g. rolled back past this node's cached epoch); keeping the"
				 << " existing mark, requesting re-home anyway (scene_manager decides)";
		break;
	case exit_release_mark::MarkWriteResult::kSuperseded:
		markWrite = relocate_confirm::MarkWrite::kSuperseded;
		LOG_INFO << "[EmergencyRelocate] handoff mark not written for player " << playerId << " mark=" << value
				 << ": the entity's holder qualification was superseded (handoff_fence rotated); requesting"
				 << " re-home anyway (scene_manager decides)";
		break;
	default:
		LOG_ERROR << "[EmergencyRelocate] conditional handoff mark write failed for player " << playerId
				  << " mark=" << value << reply->failure << "; requesting re-home anyway (scene_manager decides)";
		break;
	}

	uint64_t correlationId = 0;
	const auto enter = co_await loop_async::AwaitCallback<EnterSceneCompletion>(loop,
		[&](auto done)
		{
			correlationId = TrackRelocateDispatch(playerId, seq, attempt.ticket, markWrite, CopyEnterSceneCompletion(std::move(done)));
			return correlationId != 0;
		}, {});
	if (!enter || correlationId == 0 || (co_await boost::asio::this_coro::cancellation_state).cancelled() != boost::asio::cancellation_type::none)
		co_return;
	CompleteCorrelatedEnterScene(playerId, correlationId, enter->outcome, enter->reply ? &*enter->reply : nullptr);
}

uint64_t PlayerLifecycleSystem::TrackRelocateDispatch(Guid playerId, uint64_t seq, const EmergencyRelocateTicket &ticket,
													 relocate_confirm::MarkWrite markWrite, EnterSceneDone done)
{
	if (seq == 0)
	{
		// 没被跟踪(登记时表满):按旧行为直接发,发没发出去、有没有生效都不再过问。
		return SendEmergencyRelocateEnterScene(playerId, ticket, /*trackSeq=*/0, std::move(done));
	}
	relocate_confirm::Entry *entry = tlsRelocateConfirms.Find(playerId, seq);
	if (entry != nullptr)
	{
		entry->markWrite = markWrite; // 只进日志
	}
	if (entry == nullptr || entry->phase != relocate_confirm::Phase::kMarkWriting)
	{
		// 写标记的回调到达时这次改派已经有了去向:已结清,进场路由已先把他带回本节点(条目在等载入),或回调来得
		// 太晚、条目已按"没发出去"转核实。再发一条 EnterScene 只会给一条已经处置过的会话重新改派。
		LOG_INFO << "[RelocateConfirm] not sending player=" << playerId << " seq=" << seq << " phase="
				 << (entry != nullptr ? relocate_confirm::PhaseName(entry->phase) : "gone")
				 << ": entry already moved on";
		return 0;
	}
	const uint64_t correlationId = SendEmergencyRelocateEnterScene(playerId, ticket, seq, std::move(done));
	if (correlationId == 0)
	{
		// 没发出去(scene_manager 注册表为空):改派不可能生效,核实一下 location 没被别的请求动过就踢。
		relocate_confirm_stats::Inc(relocate_confirm_stats::Get().notSent);
		StartRelocateVerify(playerId, seq, relocate_confirm::Evidence::kNotSent,
							relocate_confirm::Expectation::kAtSource, relocate_confirm::Clock::now());
		return 0;
	}
	// 发送之后不沿用之前的指针,重新对号再读条目上的两个预算(SendEmergencyRelocateEnterScene 里 MarkSent 时定的)。
	entry = tlsRelocateConfirms.Find(playerId, seq);
	if (entry == nullptr)
	{
		return correlationId;
	}
	LOG_INFO << "[RelocateConfirm] sent player=" << playerId << " seq=" << seq << " corr=" << correlationId
			 << " mark_write=" << relocate_confirm::MarkWriteName(markWrite)
			 << " settle_ms=" << RelocateMillis(entry->settleAt - entry->sentAt)
			 << " reply_wait_ms=" << RelocateMillis(entry->deadline - entry->sentAt);
	return correlationId;
}

uint64_t PlayerLifecycleSystem::SendEmergencyRelocateEnterScene(Guid playerId, const EmergencyRelocateTicket &ticket,
																uint64_t trackSeq, EnterSceneDone done)
{
	// SelectSceneManagerEntity 只在 scene_manager 注册表为空时返回 null;"全是坏通道"时照样挑出一个,请求随后以传输失败
	// 收场(由待确认表按结果未知处理)。所以本函数判得出的"没发出去"只有注册表为空这一种。
	// 它的最末一级还会挑出"挂了 NodeInfo、通道还没建"的实体,而生成的发送函数对实体上的通道组件没有保护 ——
	// 这是所有 EnterScene 发送点共有的既有风险(正常路径下通道先于 NodeInfo 挂上),不是改派特有的,这里不处理。
	const auto smEntity = SelectSceneManagerEntity(playerId);
	if (smEntity == entt::null)
	{
		if (trackSeq != 0)
		{
			LOG_ERROR << "[EmergencyRelocate] no SceneManager node reachable; player " << playerId
					  << " was not re-homed, will verify and kick";
		}
		else
		{
			LOG_ERROR << "[EmergencyRelocate] no SceneManager node reachable; player " << playerId
					  << " keeps its gate session and has to re-enter through the normal login flow";
		}
		return 0;
	}
	::scene_manager::EnterSceneRequest req;
	req.set_player_id(playerId);
	// 去向提示 + 疏散标志(docs/design/scene-node-planned-drain.md §4.4):scene_id 是原频道(副本、镜像为 0),
	// scene_conf_id 是原地图(副本为 0),发票时按玩家当时所在的场景算好。落到哪由 SceneManager 决定 —— 原频道
	// (排空迁移之后它在别的节点上)→ 同图最空的频道 → 默认大世界,不选排空中的节点;C++ 侧不复制一份地图 / 频道
	// 选择规则(权威只有一份)。以前两项都留 0,玩家一律落到默认大世界,换了地图。
	req.set_scene_id(ticket.target.sceneId);
	req.set_scene_conf_id(ticket.target.sceneConfId);
	req.set_evacuation(true);
	req.set_session_id(ticket.sessionId);
	if (ticket.hosted.has_value())
	{
		// 离线托管的角色:托管落点不带 gate(scene_manager 放行后直接通知目标节点载入),会话号与登录代次是断开的
		// 那次登录,只作身份(EnterSceneRequest.hosted_placement 的契约)。
		req.set_hosted_placement(true);
	}
	else
	{
		req.set_gate_id(std::to_string(ticket.gateNodeId));
		req.set_gate_instance_id(ticket.gateInstanceId);
	}
	req.set_gate_zone_id(GetZoneId());
	req.set_zone_id(GetZoneId());
	// 实体已放行的登录代次(DispatchEmergencyRelocate 消费票据时按票据会话算好),供 scene_manager 做落点会话身份裁决
	// (scene-enter-chain-residuals.md §5.2 ④)。0 = 未知,scene_manager 按 legacy 处理。
	req.set_login_generation(ticket.loginGeneration);
	req.set_owner_revision(ticket.ownerRevision);
	// 刻意不设 request_id。SceneManager 的 request_id 去重是 60s SETNX,一旦填一个
	// 按 (node, player) 稳定的键,同一个玩家在 60s 内被排空第二次(频道缩容会发生)
	// 就会被静默丢掉,玩家卡在原地。这里本来也不需要去重:票据在发送前就已经从
	// tlsEmergencyRelocateTickets 里删掉了,每张票最多发一次,也没有重试。
	// 其它 EnterScene 调用点(player_scene.cpp)同样不带 request_id。
	// 关联号(统一出口要求每条都带非 0 号):这次改派的等待者是待确认表里的条目,不是实体 —— 发出时本地实体随即销毁。
	// **先把号记到条目上再发**(SendCorrelatedEnterScene 的前置条件,与 RequestSceneChange / PublishAndEnterTravel
	// 同一纪律):应答 / 传输失败回来时走到 DispatchEnterSceneReply / DispatchEnterSceneTransportFailure 的"实体已不在"
	// 分支,由 ClaimRelocateEnterSceneReply / ClaimRelocateTransportFailure 按这个号认领。实体若已在本节点重建,
	// 应答照旧进 Classify,对不上任何等待者的号(kNoWaiter / kUnmatched)—— 那时条目已在等载入,本来就不看应答。
	// 未跟踪(trackSeq == 0,表满)的这一次没有等待者,号只进日志。
	const uint64_t correlationId = NextEnterSceneCorrelationId();
	if (trackSeq != 0)
	{
		// 调用方(TrackRelocateDispatch)已确认条目在 kMarkWriting;这里再对一次号,只在仍然如此时迁移。
		// 应答与 settle 的钟都从这一刻起算,预算从 scene_manager 的 gRPC deadline 派生。
		if (relocate_confirm::Entry *entry = tlsRelocateConfirms.Find(playerId, trackSeq);
			entry != nullptr && entry->phase == relocate_confirm::Phase::kMarkWriting)
		{
			relocate_confirm::Table::MarkSent(
				*entry, relocate_confirm::Clock::now(), correlationId,
				relocate_confirm::BudgetsFor(grpc_call_deadline::Get(eNodeType::SceneManagerNodeService)));
		}
	}
	SendCorrelatedEnterScene(smEntity, req, correlationId, std::move(done));

	LOG_INFO << "[EmergencyRelocate] requested evacuation for player " << playerId << " (scene_hint="
			 << ticket.target.sceneId << ", conf_hint=" << ticket.target.sceneConfId << ", session=" << ticket.sessionId
			 << ", gate=" << ticket.gateNodeId << ", corr=" << correlationId
			 << ", hosted=" << (ticket.hosted.has_value() ? 1 : 0) << ")";
	return correlationId;
}

void PlayerLifecycleSystem::ResendHostedRelocate(Guid playerId, uint64_t seq, relocate_confirm::Clock::time_point now)
{
	relocate_confirm::Entry *entry = tlsRelocateConfirms.Find(playerId, seq);
	if (entry == nullptr || !entry->hosted || entry->phase != relocate_confirm::Phase::kVerifying)
	{
		return;
	}
	// 按条目重建托管票据:身份是断开那次登录(条目登记时抄下),没有 gate;去向提示与归属修订是派发时的。
	EmergencyRelocateTicket ticket;
	ticket.playerId = playerId;
	ticket.sessionId = entry->sessionId;
	ticket.loginGeneration = entry->loginGeneration;
	ticket.ownerRevision = entry->ownerRevision;
	ticket.target = entry->target;
	ticket.hosted = HostedIdentity{entry->sessionId, entry->loginGeneration};
	const relocate_confirm::MarkWrite markWrite = entry->markWrite;
	relocate_confirm::Table::BeginHostedResend(*entry, now);
	relocate_confirm_stats::Inc(relocate_confirm_stats::Get().hostedResent);
	LOG_WARN << "[RelocateConfirm] re-sending hosted relocate player=" << playerId << " seq=" << seq
			 << " resend=" << entry->hostedResends << "/" << relocate_confirm::kMaxHostedResends
			 << " scene_hint=" << ticket.target.sceneId << " conf_hint=" << ticket.target.sceneConfId
			 << " (metric=hosted_resent)";
	// entry 指针此后不再使用:TrackRelocateDispatch 按 (playerId, seq) 重新对号;条目已在 kMarkWriting,照派发路径发出
	// (发不出去时它自己转核实,证据 not_sent)。
	TrackRelocateDispatch(playerId, seq, ticket, markWrite);
}

void PlayerLifecycleSystem::ReconcileRelocateOnReentry(Guid playerId, SessionId sessionId, bool hostedPlacement,
													   std::string_view gateInstanceId)
{
	// 1. 还没派发的票据作废。任何把玩家路由回本节点的进场,要么复用实体并取消退出(EnterScene 第 0 步),要么废黜实体
	//    后重新载入;两种情况下那次退出都不会再正常收尾。留着票据,它会在下一次、会话已换的退出里被误消费。
	//    整节点疏散中、带着票据那同一条有效会话的进场例外,票据留着(relocate_confirm::CancelsTicketOnReentry):
	//    进场若取消了他的退出,他就留在这个将死的节点上,而 BeginEmergencyRelocateAll 只发一轮票(疏散开始后不再
	//    补发)。留着的票据在他下一次退出收敛时被消费 —— 通常就是节点最后的 exitAllPlayers;票据判定不看退出原因,
	//    疏散期间别的原因发起的退出(例如 scene_manager 的 ReleasePlayer)同样会消费它 —— 把同一条会话改派出去。
	//    那是将死节点多做的一次"改派标记条件写 + EnterScene"(owner_epoch 条件写把关,与疏散开始时那一轮同样的写);
	//    删掉的话这名玩家既不改派也不踢。另一条会话或会话 0 的进场照旧作废;被打断的那次退出已经记过客户端断线的
	//    也作废(取消退出会把断线位一起摘掉,留着票据等于给一条判过"已断线"的会话改派)。
	//    进场若走的是"废黜实体后重载"(HandleEnterGameNode 的第 3 步),留下的票据随后由 DestroyDeposedPlayer
	//    删掉,计的是 ticket_dropped_deposed 而不是 cancelled_on_reentry。
	if (const auto ticketIt = tlsEmergencyRelocateTickets.find(playerId); ticketIt != tlsEmergencyRelocateTickets.end())
	{
		// 被这次进场打断的那次退出有没有记过客户端断线:此刻实体与意图组件都还在(本函数排在进场的一切处置之前)。
		bool exitSawClientDisconnect = false;
		if (const auto reentryEntity = tlsEcs.GetPlayer(playerId); tlsEcs.actorRegistry.valid(reentryEntity))
		{
			const auto *exitIntent = tlsEcs.actorRegistry.try_get<PlayerExitIntentComp>(reentryEntity);
			exitSawClientDisconnect = exitIntent != nullptr && exitIntent->clientDisconnected;
		}
		// 托管落点例外(hostedPlacement):它从不取消退出,EnterScene 对退出中的实体直接丢下这条落点,被"打断"的退出照常收尾、
		// 票据照常被消费;票据只在实体退出中才存在,所以这里一律留着(废黜重载那一支同上,由 DestroyDeposedPlayer 删)。
		// "就是票据那条会话"按 (gate 实例, 会话号) 认:另一个 gate 进程上的同号会话是另一条会话。
		const bool reentryIsTicketSession = sessionId == ticketIt->second.sessionId &&
			enter_fence::SameGateInstance(ticketIt->second.gateInstanceId, gateInstanceId);
		if (!hostedPlacement &&
			relocate_confirm::CancelsTicketOnReentry(tlsEmergencyRelocating, player_exit::IsBoundSession(sessionId),
													 reentryIsTicketSession, exitSawClientDisconnect))
		{
			tlsEmergencyRelocateTickets.erase(ticketIt);
			relocate_confirm_stats::Inc(relocate_confirm_stats::Get().cancelledOnReentry);
			LOG_INFO << "[RelocateConfirm] cancelled on reentry player=" << playerId << " session=" << sessionId
					 << " (metric=cancelled_on_reentry)";
		}
		else
		{
			// 不计数:票据还在,之后要么被消费(计 dispatch / void_*),要么随废黜销毁(计 ticket_dropped_deposed)。
			LOG_INFO << "[RelocateConfirm] ticket kept on reentry player=" << playerId << " session=" << sessionId
					 << (hostedPlacement ? " (hosted placement never cancels the exit; the exit consumes the ticket)"
										 : " (node is evacuating; left for the next exit to consume)");
		}
	}

	// 2. 本节点替他发的改派有了去向。
	relocate_confirm::Entry *entry = tlsRelocateConfirms.FindPlayer(playerId);
	if (entry == nullptr)
	{
		return;
	}
	const relocate_confirm::Clock::time_point now = relocate_confirm::Clock::now();
	if (!player_exit::IsBoundSession(sessionId) || sessionId != entry->sessionId ||
		!enter_fence::SameGateInstance(entry->gateInstanceId, gateInstanceId))
	{
		// 进场带来的不是票据那条会话(或根本没带会话;或会话号相同却出自另一个 gate 进程):玩家已经重登,票据里的旧会话已死。不踢。
		ResolveRelocate(playerId, relocate_confirm::Outcome::kSuperseded, relocate_confirm::kVerdictUnread, now);
		return;
	}
	// 同一条会话被路由回了本节点:转入"落地等载入",由 SweepRelocateConfirms 每拍看实体建出来没有;载入被放弃
	// (继承标记核对不过 / 载入失败 / 会话在载入中取消)时核实后踢。条目若还在写标记 / 等应答 / 核实,那些阶段的
	// 回调与应答此后都因阶段已变而不再生效(在途的核实应答由 AcceptsVerifyReply 丢弃)。
	// loadPending 取的是"上一次载入还在不在":本函数排在登记这一次的待入场条目之前。同一条路由被 gate 补发时
	// 上一次载入还在途,BeginLanding 据此不重置截止时刻;上一次已结束则是真正的第二次进场,截止时刻重新起算。
	const bool loadPending = tlsPendingEnterMap.count(playerId) != 0;
	const bool wasLanding = entry->phase == relocate_confirm::Phase::kLanding;
	const bool wasReentered = entry->reentered;
	const relocate_confirm::Clock::time_point previousDeadline = entry->deadline;
	relocate_confirm::Table::BeginLanding(*entry, now, /*reentered=*/true, loadPending);
	if (!wasLanding || !wasReentered || entry->deadline != previousDeadline)
	{
		LOG_INFO << "[RelocateConfirm] landing player=" << playerId << " seq=" << entry->seq << " reentered=1";
	}
	else
	{
		LOG_DEBUG << "[RelocateConfirm] duplicate route for a landing entry, player=" << playerId
				  << " seq=" << entry->seq << "; deadline unchanged";
	}
}

void PlayerLifecycleSystem::SweepRelocateConfirms(relocate_confirm::Clock::time_point now)
{
	if (tlsRelocateConfirms.size() == 0)
	{
		return;
	}
	auto &stats = relocate_confirm_stats::Get();
	// CollectDue 只归类、只给出 (playerId, seq);逐个处置时会结清条目,所以每一个都重新对号,不持有表内指针。
	const relocate_confirm::Table::Due due = tlsRelocateConfirms.CollectDue(now);
	if (due.markWriteTimedOut > 0)
	{
		stats.markWriteTimeout.fetch_add(due.markWriteTimedOut, std::memory_order_relaxed);
	}
	if (due.replyTimedOut > 0)
	{
		stats.replyTimeout.fetch_add(due.replyTimedOut, std::memory_order_relaxed);
	}
	for (const auto &[playerId, seq] : due.toVerify)
	{
		SendRelocateVerify(playerId, seq, now);
	}
	for (const auto &[playerId, seq] : due.verifyExpired)
	{
		// 一轮核实到期仍读不到。本节点读不到 ≠ scene_manager 写不了(脚本在被降级的旧主上被拒、本节点与 Redis 之间
		// 的分区),所以只有"本节点替他发的请求里没有一条可能写过落点"才踢,其余放弃、不踢(relocate_confirm::
		// ShouldKickUnverified;被拒的要过 SmReplyProvesNoPlacementWrite:应答明说没写过,且拒绝码在白名单里)。没有读数,也就不补写凭证。
		const relocate_confirm::Entry *entry = tlsRelocateConfirms.Find(playerId, seq);
		if (entry == nullptr || entry->phase != relocate_confirm::Phase::kVerifying)
		{
			continue;
		}
		if (relocate_confirm::ShouldKickUnverified(entry->evidence, relocate_confirm::RequestOutcomeUnsettled(*entry),
												   SmReplyProvesNoPlacementWrite(entry->replyErrorCode,
																		 entry->replyRejectedBeforePlacementOrRoute)))
		{
			KickRelocatedSession(playerId, relocate_confirm::Outcome::kKickUnverified,
								 relocate_confirm::CredentialAction::kNone, /*credentialEpoch=*/0,
								 relocate_confirm::kVerdictUnread, now);
		}
		else
		{
			ResolveRelocate(playerId, relocate_confirm::Outcome::kGaveUpUnverified, relocate_confirm::kVerdictUnread,
							now);
		}
	}
	for (const auto &[playerId, seq] : due.landingToCheck)
	{
		CheckRelocateLanding(playerId, seq, now);
	}
}

std::size_t PlayerLifecycleSystem::RelocateConfirmsPending()
{
	return tlsRelocateConfirms.size();
}

void PlayerLifecycleSystem::LogRelocateConfirmBacklog(const char *site)
{
	if (tlsRelocateConfirms.size() == 0)
	{
		return;
	}
	const auto counts = tlsRelocateConfirms.CountByPhase();
	std::string summary = "[RelocateConfirm] backlog site=";
	summary += site;
	summary += " total=";
	summary += std::to_string(tlsRelocateConfirms.size());
	for (std::size_t i = 0; i < counts.size(); ++i)
	{
		summary += ' ';
		summary += relocate_confirm::kPhaseNames[i];
		summary += '=';
		summary += std::to_string(counts[i]);
	}
	LOG_WARN << summary;
	// 逐条列出:drain 看门狗到期后这些条目只放弃、不踢,事后要查得出是哪些玩家可能还挂着。player_id 只进日志,
	// 不做指标 label。不在任何定时路径上(调用方保证每次 drain 只调一次)。
	const relocate_confirm::Clock::time_point now = relocate_confirm::Clock::now();
	for (const relocate_confirm::Entry &entry : tlsRelocateConfirms.Snapshot())
	{
		LOG_INFO << "[RelocateConfirm] backlog entry player=" << entry.playerId << " seq=" << entry.seq
				 << " phase=" << relocate_confirm::PhaseName(entry.phase)
				 << " evidence=" << RelocateEvidenceText(entry) << " session=" << entry.sessionId
				 << " hosted=" << (entry.hosted ? 1 : 0) << " hosted_resends=" << entry.hostedResends
				 << " age_ms=" << RelocateAgeMs(entry, now);
	}
}

std::optional<relocate_confirm::Entry> PlayerLifecycleSystem::PeekRelocateConfirm(Guid playerId)
{
	const relocate_confirm::Entry *entry = tlsRelocateConfirms.FindPlayer(playerId);
	if (entry == nullptr)
	{
		return std::nullopt;
	}
	return *entry;
}

entt::entity PlayerLifecycleSystem::InitPlayerFromAllData(const PlayerAllData &playerAllData, const PlayerEnterContext &ctx)
{
	auto playerId = playerAllData.player_database_data().player_id();

	if (playerId == 0)
	{
		LOG_ERROR << "[InitPlayerFromAllData] Rejecting player with id=0 (empty data)";
		return entt::null;
	}

	if (!RoleAdmissionSystem::Allows(playerId, ctx.roleAdmissionGeneration, ctx.ownerRevision)) return entt::null;
	LOG_INFO << "[InitPlayerFromAllData] Init player: " << playerId;

	// 先查重再建实体:旧写法先 create 再 emplace 进 playerList,重复时直接返回,刚建的实体
	// 既没有任何组件、也不在 playerList 里,成了谁都找不到、永远不销毁的孤儿。
	if (tlsEcs.playerList.contains(playerId))
	{
		LOG_ERROR << "[InitPlayerFromAllData] Player already exists in GlobalPlayerList: " << playerId;
		return entt::null;
	}

	// 目的地权限无需实体,拒绝应先于创建/网络号分配,不消耗有限序号。
	const auto targetScene = PlayerSceneSystem::FindSceneById(ctx.enterInfo.scene_id());
	if (const auto result = PlayerSceneSystem::CheckEnterScene(playerId, targetScene); result != kSuccess)
	{
		// 原码只进日志,推给客户端的走 RefusePendingEntry 的缺省 kEnterSceneFailed,理由同 HandleEnterGameNode 的场景预检。
		LOG_WARN << "[InitPlayerFromAllData] target scene check refused entry player=" << playerId
				 << " scene_id=" << ctx.enterInfo.scene_id() << " code=" << result;
		RefusePendingEntry(playerId, "target scene missing or entry not permitted", ctx);
		return entt::null;
	}
	auto player = tlsEcs.actorRegistry.create();
	// 先取得独立的客户端 actor 号,失败时还没有发布playerList或触发初始化副作用。
	if (actor_net_id::Assign(tlsEcs.actorRegistry, player) == 0)
	{
		DestroyEntity(tlsEcs.actorRegistry, player);
		// 载入回调已取走待入场条目,仍用本次上下文执行既有拒绝与会话清理。
		RefusePendingEntry(playerId, "actor network id unavailable", ctx);
		return entt::null;
	}
	// Register in global player-entity map
	tlsEcs.playerList.emplace(playerId, player);

	tlsEcs.actorRegistry.emplace<Player>(player);
	tlsEcs.actorRegistry.emplace<PlayerGuidComp>(player, playerId);
	tlsEcs.actorRegistry.emplace<LastActiveFrameComp>(player, tlsFrameTimeManager.frameTime.current_frame());

	// 归属组件建实体即挂(零值),真实值由随后的 EnterScene 按本次路由上下文赋(ctx 为 0 时保持 0)。
	// 先挂零值而不是等 EnterScene:存盘路径按"组件缺失 == 0"处理也行,但统一存在能让
	// try_get 分支少一种形态。
	tlsEcs.actorRegistry.emplace<PlayerHomeZoneComp>(player);
	tlsEcs.actorRegistry.emplace<PlayerOwnerEpochComp>(player);

	// 存盘序号播种(db-write-fencing-mysql.md §7.2):写权行的序号经 Observe 进进程级发号器。种子超界(超过「(now + 60s) << 10」)
	// 时不抬进程水位,只给这名玩家挂个人下限 —— PlayerSaveSeqFloorComp 在加载链上的创建入口就在这里。
	const uint64_t saveSeqSeed = playerAllData.last_save_seq();
	const uint64_t saveSeqNowMs = TimeSystem::NowMillisecondsUTC();
	if (tlsIdGeneratorManager.saveSeq.Observe(saveSeqSeed, saveSeqNowMs) == save_seq::ObserveResult::kBeyondBound)
	{
		tlsEcs.actorRegistry.emplace<PlayerSaveSeqFloorComp>(player).floor = saveSeqSeed;
		save_seq_stats::Inc(save_seq_stats::Counter::kObserveBeyondBound);
		LOG_ERROR << "[SaveSeq] loaded save_seq seed of player " << playerId << " is beyond the bound (seed=" << saveSeqSeed
				  << " bound=" << save_seq::ObserveUpperBound(saveSeqNowMs)
				  << "); kept as this player's personal floor, process allocator not raised (metric=observe_beyond_bound)";
	}

	PlayerAllDataMessageFieldsUnmarshal(player, playerAllData);
	// 必需派生投影由加载链直接创建,不依赖事件订阅。
	ActorAttributeCalculatorSystem::InitializeOnCreate(player);
	// 下线保留的 Buff 在实体初始化完之后、进场景之前生效:生效回调(战斗状态、隐身标签)要用到上面的派生投影。
	// 所有从存档重建实体的路径(重登、跨节点交接、跨 zone 传送)都经过这里(docs/design/realtime-cooldown-buff-persistence.md §4)。
	BuffSystem::RestoreSavedBuffs(player);

	// First-time registration: initialize defaults
	if (playerAllData.player_database_data().uint64_pb_component().registration_timestamp() <= 0)
	{
		// 两个组件刚由上面的 Unmarshal(持久化组件的唯一创建点)无条件 emplace,这里只改值、不补建。
		tlsEcs.actorRegistry.get<PlayerUint64Comp>(player).set_registration_timestamp(TimeSystem::NowSecondsUTC());
		tlsEcs.actorRegistry.get<LevelComp>(player).set_level(1);

		// 默认技能由加载链直接初始化。
		PlayerSkillSystem::EnsureInitialSkills(player);
	}

	// 视野半径取 AOI 口径常量(与 Java 版一致,spatial/constants/view.h 里有格子覆盖的 static_assert),不另写数字。
	tlsEcs.actorRegistry.emplace<ViewRadius>(player).set_radius(static_cast<float>(kMaxViewRadius));

	// player_locator (Go) owns the canonical session/location record.

	bool stillOwnsEntry = false;
	if (!EnterScene(player, ctx, &stillOwnsEntry))
	{
		if (!stillOwnsEntry) return entt::null;
		// 只撤销本次新建实体;通知中登记的同号替身及其会话必须保留。
		if (tlsEcs.actorRegistry.valid(player))
		{
			if (tlsEcs.GetPlayer(playerId) == player)
			{
				RemovePlayerSession(player);
				DestroyPlayer(playerId);
			}
			else
			{
				PlayerSceneSystem::LeaveCurrentScene(player);
				DestroyEntity(tlsEcs.actorRegistry, player);
			}
		}
		if (tlsEcs.GetPlayer(playerId) == entt::null)
			RefusePendingEntry(playerId, "new player entry did not complete", ctx);
		return entt::null;
	}

	// 托管落点在本节点建出了实体:它的看护当场结清(hosted_placement_retry.h)。不等下一拍扫描 —— 刚建出的托管角色可能很快
	// 因月卡到期等原因退出,到那时扫描看到"没有实体"会误以为这一次没建成。
	if (ctx.hostedPlacement)
	{
		EndHostedPlacementWatch(playerId, HostedWatchEnd::kLanded, "loaded");
	}

	// 进场审计快照(回档兜底):请求先进审计队列,要等这名玩家下一笔存盘才落库。请求一笔关键进度存盘(1 秒节流),
	// 让快照约 1 秒内随存盘提交,内容是进场初始化之后提交的状态(docs/design/player-audit-outbox.md §5.5)。
	// 只在会话开始时拍(首登 / 顶号 / 重连,enter_gs_type 非 LOGIN_NONE)。换图、换线、排空 / 疏散改派、托管落点都以
	// LOGIN_NONE 进场,是同一段会话换了地方,不拍(离场一侧对应 player_exit::ContinuesSessionElsewhere)。
	if (ctx.enterInfo.enter_gs_type() != static_cast<uint32_t>(LOGIN_NONE) &&
		SnapshotSystem::RequestAuditSnapshot(player, SNAPSHOT_LOGIN) != 0)
	{
		RequestKeyProgressSave(player, "audit_snapshot_login");
	}

	// 挂机月卡投影按刚从库里读出的值重建一次(docs/design/afk-monthly-card.md §5.2):回档、投影写丢、Redis 丢键都在这里改正。
	AfkPassSystem::OnPlayerLoaded(player, TimeSystem::NowSecondsUTC());
	// 角色形象试用入场清理/挂入到期表,并记录已提交永久外观(docs/design/character-appearance-switch.md)。
	PlayerAppearanceSystem::OnPlayerLoaded(player, TimeSystem::NowSecondsUTC());
	// 角色改名未完结记录随存档入场立即续发 RenameRole(docs/design/rename-and-content-safety.md §4.5)。
	PlayerRenameSystem::OnPlayerLoaded(player, TimeSystem::NowMillisecondsUTC());
	// 开着代工摊位的宗师照实体发布到归属区的目录。归属区由上面的 EnterScene 写进实体,灌存档那时还是 0,在那里发布会挂错区。
	PlayerCraftSystem::OnPlayerLoaded(player);
	// 账号级阶段一可交易装备材料配额同步(跨角色/删角共享终身 60 份硬上限)。
	PlayerEquipmentMaterialRewardSystem::OnPlayerLoaded(player, TimeSystem::NowMillisecondsUTC());

	return player;
}

bool PlayerLifecycleSystem::SavePlayer(entt::entity player)
{
	return SavePlayerImpl(player, /*allowSkipWhenPersisted=*/true) == SaveResult::kQueued;
}

bool PlayerLifecycleSystem::SavePlayerForAssetCommit(entt::entity player)
{
	return SavePlayerImpl(player, /*allowSkipWhenPersisted=*/false) == SaveResult::kQueued;
}

bool PlayerLifecycleSystem::SavePlayerPeriodic(entt::entity player)
{
	return SavePlayerImpl(player, /*allowSkipWhenPersisted=*/true, SaveTrigger::kPeriodic) == SaveResult::kQueued;
}

// ── 存盘直接提交 TiDB(docs/design/player-save-direct-commit.md)─────────────────────
namespace
{
	PlayerStoreClient::Options MakePlayerStoreOptions()
	{
		PlayerStoreClient::Options options;
		options.send = SendPlayerStoreSaveOverGrpc;
		options.schedule = [](double delaySec, std::function<void()> fn)
		{
			auto *loop = muduo::net::EventLoop::getEventLoopOfCurrentThread();
			if (loop == nullptr)
			{
				LOG_ERROR << "[PlayerStore] no event loop on this thread; a save retry is dropped";
				return;
			}
			loop->runAfter(delaySec, std::move(fn));
		};
		options.jitter = [](double delaySec) { return delaySec * tlsRandom.RandReal(0.5, 1.0); };
		// 实体可能已经没了(无状态释放、被废黜后排队的快照):IssueSaveSeq 查不到个人下限,只用进程发号器。
		options.nextSeq = [](Guid playerId) { return IssueSaveSeq(tlsEcs.GetPlayer(playerId), playerId); };
		options.instanceId = [] { return RoleAdmissionSystem::LocalInstanceId(); };
		if (stresstest_probe::IsEnabled())
		{
			options.stampProfile = [](Guid playerId, uint64_t, std::string &profileBytes)
			{
				// protobuf 拼接即合并:临时消息只带探针。打戳算法要用玩家号,序列化之前清掉,元数据不进 payload。
				player_database stamp;
				stamp.set_player_id(playerId);
				stresstest_probe::StampPlayerDatabase(stamp);
				stamp.clear_player_id();
				(void)stamp.AppendToString(&profileBytes);
			};
		}
		// 审计记录(流水、快照请求)随存盘提交进发件箱(AuditOutbox 类注释,docs/design/player-audit-outbox.md):
		// 开关和四个钩子在这里一起接上,建状态机的地方就是开发件箱的地方。只开不接钩子,审计记录永远交不出去;
		// 只接钩子不开,流水和快照请求都被拒(没有别的出路:C++ 不直接发审计 topic)。
		AuditOutbox::Enable(true);
		// 资产一变就尽快存(总体方案 §4.5、§4.7):货币、物品的每次变动都由 CurrencySystem、BagService 记一条流水,
		// 玩法代码绕不开。在这一个收口处请求关键进度存盘(1 秒内合并成一笔),不靠强化、商店、技能这些玩法各自记得触发,
		// 新加的玩法只要走货币、背包接口就自动带上。通知跟着资产变动走:流水被拒收(号段断供、单条超限)时货币、物品照样变了,
		// 照样请求存盘(TransactionLogSystem::SetAssetChangedHook 的注释)。钩子只登记定时器:调用点在改动函数中间,
		// 存盘要等这次处理返回之后才跑。实体不在本节点(查不到)时 RequestKeyProgressSave 直接返回。
		TransactionLogSystem::SetAssetChangedHook([](uint64_t playerId)
		{
			PlayerLifecycleSystem::RequestKeyProgressSave(tlsEcs.GetPlayer(playerId), "asset_changed");
		});
		options.commitMark = [] { return AuditOutbox::Mark(); };
		options.auditDue = [](Guid playerId, uint64_t commitMark) { return AuditOutbox::HasDue(playerId, commitMark); };
		options.attachAudit = [](Guid playerId, uint64_t commitMark, playerstore::SavePlayerRequest &request)
		{
			// 到期的一笔全部带上:队列上限 AuditOutbox::kMaxBytesPerPlayer 装得进一笔存盘(PlayerStoreClient::Options::attachAudit)。
			AuditOutbox::AttachDue(playerId, commitMark, *request.mutable_transaction_logs(), *request.mutable_audit_snapshots());
		};
		options.onCommittedThrough = [](Guid playerId, uint64_t commitMark) { AuditOutbox::AckThrough(playerId, commitMark); };
		options.onSettled = [](Guid playerId)
		{
			// 实体在存盘未落定时销毁(被废黜):DestroyPlayer 那次 Forget 没有生效,这里补上。
			if (!tlsEcs.actorRegistry.valid(tlsEcs.GetPlayer(playerId)))
			{
				PlayerLifecycleSystem::PlayerStore().Forget(playerId);
				// 实体没了、存盘都落定了:还没交出去的审计记录描述的改动没有落库,随改动一起丢。
				AuditOutbox::Discard(playerId, "entity gone and its saves settled");
			}
		};
		options.sendClaim = SendPlayerStoreClaimOverGrpc;
		// 新旧版本混跑:一行里本二进制不认识的顶层字段由状态机按行保管,写这一行时原样接回去(混版本设计 §4.2)。
		// 这一行不能少:不接的话,本二进制第一次重写某一行,就会把更新版本写在那一行里的字段抹掉。
		options.carriedBytes = player_store_rows::CarriedTopLevelBytes;
		options.claimRequest = [](Guid playerId) -> std::optional<playerstore::LoadAndClaimRequest>
		{
			const auto pending = tlsPendingEnterMap.find(playerId);
			if (pending == tlsPendingEnterMap.end())
			{
				return std::nullopt;
			}
			// 换了客户端的复用(实体在):不低于实体已采纳的代次。按低于它的代次认领会被实体自己的写权行拒掉,合法的持有者反被
			// 当成被废黜的销毁。入场按 owner_epoch 登记,正常时路由代次不会更低;玩家域 Redis 回退过才可能。
			uint64_t ownerEpoch = pending->second.ownerEpoch;
			if (const auto player = tlsEcs.GetPlayer(playerId); player != entt::null)
			{
				if (const auto *entityEpoch = tlsEcs.actorRegistry.try_get<PlayerOwnerEpochComp>(player))
				{
					ownerEpoch = std::max(ownerEpoch, entityEpoch->epoch);
				}
			}
			playerstore::LoadAndClaimRequest request;
			request.set_player_id(playerId);
			request.set_owner_epoch(ownerEpoch);
			request.set_instance_id(RoleAdmissionSystem::LocalInstanceId());
			request.set_binary_schema_gen(persist_schema::kPersistSchemaGen);
			return request;
		};
		options.onClaimed = [](Guid playerId, const playerstore::LoadAndClaimResponse *response)
		{
			// 载入的认领只在本节点没有这名玩家的实体、存盘都已落定时发生:审计队列里还剩的,只可能是上一个实体没落库的改动。
			// 在载入建实体之前丢掉,否则新实体第一次提交会把它们当成自己的改动交出去(初始化发的物品就会记两遍)。
			// 实体还在是换了客户端的复用(HandleEnterGameNode 第 4 步):队列里是这个实体还没交出去的改动,留着随它下一笔提交。
			if (tlsEcs.GetPlayer(playerId) == entt::null)
			{
				AuditOutbox::Discard(playerId, "claimed again on this node");
			}
			PlayerLifecycleSystem::HandlePlayerStoreClaimed(playerId, response);
		};
		// 实体还在的认领只有换了客户端的复用(载入的实体在认领之后才建):实体手里的进度按哪个代次写、要不要销毁,都等这个结论,
		// 结果未知不按预算放弃(player-save-direct-commit.md §9 第 13 条)。玩家这期间等着;客户端断开按载入期间断线取消入场。
		options.claimOutcomeRequired = [](Guid playerId) { return tlsEcs.GetPlayer(playerId) != entt::null; };
		// 只顺带的行(位置)最多被定时存盘推迟多少秒(player-save-direct-commit.md §1.1)。缺省 300 秒,2026-11-12 定案
		// (理由在 player-data-tidb-scaling-plan.md §4.5);环境变量留给运维和压测对照。
		// 0 = 不推迟,定时存盘遇到位置变化也写。不是非负整数就按缺省并报错,不静默关掉。
		if (const char *raw = std::getenv("SCENE_PLAYER_PIGGYBACK_FALLBACK_SECONDS"))
		{
			char *end = nullptr;
			const long seconds = std::strtol(raw, &end, 10);
			if (end != raw && *end == '\0' && seconds >= 0)
			{
				options.piggybackFallbackSec = static_cast<double>(seconds);
			}
			else
			{
				LOG_ERROR << "[PlayerStore] SCENE_PLAYER_PIGGYBACK_FALLBACK_SECONDS=" << raw
						  << " is not a non-negative integer; keeping " << options.piggybackFallbackSec << "s";
			}
		}
		LOG_INFO << "[PlayerStore] piggyback rows deferred by periodic saves for at most " << options.piggybackFallbackSec << "s";
		return options;
	}
} // namespace

std::unique_ptr<PlayerStoreClient> &PlayerLifecycleSystem::PlayerStoreSlot()
{
	// 线程局部:活得比 scene 的事件循环长,状态机的定时器与回包闭包可以捕获它(AGENTS §11.7 的同寿命例外)。
	thread_local std::unique_ptr<PlayerStoreClient> slot;
	return slot;
}

PlayerStoreClient &PlayerLifecycleSystem::PlayerStore()
{
	auto &slot = PlayerStoreSlot();
	if (!slot)
	{
		slot = std::make_unique<PlayerStoreClient>(MakePlayerStoreOptions());
	}
	return *slot;
}

void PlayerLifecycleSystem::InstallPlayerStoreTransport(const PlayerStoreTransport &transport)
{
	auto options = MakePlayerStoreOptions();
	options.send = transport.send;
	options.schedule = transport.schedule;
	options.sendClaim = transport.sendClaim;
	options.now = transport.now;
	PlayerStoreSlot() = std::make_unique<PlayerStoreClient>(std::move(options));
}

bool PlayerLifecycleSystem::IsPlayerSaveUnsettled(Guid playerId)
{
	return HasUnsettledPlayerSave(playerId);
}

bool PlayerLifecycleSystem::MayPlayerStoreBeMarkedReleased(Guid playerId)
{
	const auto &store = PlayerStoreSlot();
	return store != nullptr && store->MayBeMarkedReleased(playerId);
}

void PlayerLifecycleSystem::RequestPlayerLoad(Guid playerId)
{
	PlayerStore().RequestClaim(playerId);
}

bool PlayerLifecycleSystem::HasPendingPlayerLoad(Guid playerId)
{
	return PlayerStore().HasPendingClaim(playerId);
}

namespace
{
	// 单测注入的发送函数,生产恒为空。
	thread_local PlayerLifecycleSystem::StoreObservedOwnerEpochSender tlsStoreObservedOwnerEpochSenderForTest;

	// 把认领被拒时写权行的代次报给 scene_manager(player_ownership::kRecordStoreObservedOwnerEpochLua,只升不降),
	// 它下一次铸造越过这个值(docs/design/player-save-direct-commit.md §9 第 8 条第三款)。
	// 发出去就不管,不进停机排空的在途计数:报丢了,这名玩家下一次认领还会被拒、再报一次;只影响多快恢复,不影响围栏。
	void ReportStoreObservedOwnerEpoch(Guid playerId, uint64_t rowOwnerEpoch)
	{
		if (tlsStoreObservedOwnerEpochSenderForTest)
		{
			tlsStoreObservedOwnerEpochSenderForTest(playerId, rowOwnerEpoch);
			return;
		}
		const std::string key = player_ownership::OwnerEpochStoreObservedRedisKey(playerId);
		const std::string epoch = std::to_string(rowOwnerEpoch);
		const std::string_view script = player_ownership::kRecordStoreObservedOwnerEpochLua;
		const std::string_view ttlSec = player_ownership::kOwnerEpochStoreObservedTtlSec;
		const int sent = tlsPlayerRedis.command(
			[playerId](hiredis::Hiredis *, redisReply *reply)
			{
				if (reply != nullptr && reply->type == REDIS_REPLY_INTEGER)
				{
					return;
				}
				LOG_WARN << "[PlayerStore] reporting the player_store owner_epoch of player " << playerId << " to scene_manager failed"
						 << ReplyFailureSuffix(reply) << "; the next refused claim reports it again";
			},
			"EVAL %b 1 %b %b %b", script.data(), script.size(), key.data(), key.size(), epoch.data(), epoch.size(),
			ttlSec.data(), ttlSec.size());
		if (sent != REDIS_OK)
		{
			LOG_WARN << "[PlayerStore] could not send the player_store owner_epoch " << rowOwnerEpoch << " of player " << playerId
					 << " to scene_manager (player Redis unavailable); the next refused claim reports it again";
		}
	}
} // namespace

void PlayerLifecycleSystem::SetStoreObservedOwnerEpochSenderForTest(StoreObservedOwnerEpochSender sender)
{
	tlsStoreObservedOwnerEpochSenderForTest = std::move(sender);
}

void PlayerLifecycleSystem::HandlePlayerStoreClaimed(Guid playerId, const playerstore::LoadAndClaimResponse *response)
{
	// 实体在 = 换了客户端的复用在等这次认领(HandleEnterGameNode 第 4 步):认领只确认写权,不读行、不建实体,
	// 入场由 CompleteReuseAfterClaim 完成。载入路径的实体只在本函数之后才建,认领期间不会有。
	const auto reusedPlayer = tlsEcs.GetPlayer(playerId);
	if (response == nullptr)
	{
		HandlePlayerAsyncLoadFailed(playerId, PlayerLoadFailureReason::kStoreError);
		if (reusedPlayer != entt::null)
		{
			// 实体在时结果未知不会走到这里(存盘状态机一直重试到有结论,Options::claimOutcomeRequired),走到这里的是没有可用的结果:
			// 行坏了、组不出请求。写权代次不采纳(登记在等认领时已经换成这一次的),实体留着,由补存那一笔的结局定去留。
			ResaveAfterAbandonedReuse(reusedPlayer, playerId);
		}
		return;
	}
	if (response->result() != playerstore::LOAD_AND_CLAIM_CLAIMED)
	{
		LOG_ERROR << "[PlayerStore] claim of player " << playerId << " refused: "
				  << playerstore::LoadAndClaimResult_Name(response->result()) << " row_owner_epoch=" << response->owner_epoch()
				  << " row_schema_gen=" << response->schema_gen();
		// 写权行已在这个代次(STALE_OWNER 比路由给的大,NOT_HOLDER 相等但归了别的实例;路由已给了更大代次的那种,
		// 认领状态机已经换代次重认领,走不到这里):报给 scene_manager,下一次铸造越过它。玩家域 Redis 回退、铸造的墙钟
		// 又落后时,不报就会一直铸出被拒的代次(规格 §9 第 8 条第三款)。
		if ((response->result() == playerstore::LOAD_AND_CLAIM_STALE_OWNER
			 || response->result() == playerstore::LOAD_AND_CLAIM_NOT_HOLDER)
			&& response->owner_epoch() != 0)
		{
			ReportStoreObservedOwnerEpoch(playerId, response->owner_epoch());
		}
		// 只有写权行不存在才是「没有这份存档」,不造空档(规格 §3)。
		HandlePlayerAsyncLoadFailed(playerId, response->result() == playerstore::LOAD_AND_CLAIM_NO_OWNER
			? PlayerLoadFailureReason::kDataNotFound : PlayerLoadFailureReason::kStoreError);
		if (reusedPlayer != entt::null)
		{
			// 复用的实体已被废黜:写权不在本实例了(判死释放或无资格撤销的围写先落地,或者更新的代次已经认领过)。
			// 内存作废,不存盘销毁。重载交给玩家重登:铸造越过上面报的代次,从库里载入;同一个代次当场重载,认领一定还被拒。
			DestroyDeposedPlayer(playerId, "reuse_claim_refused");
		}
		return;
	}

	// 认领已经把写权行推到响应里的版本:不管后面建不建实体,交易排空都要看到这个版本才算数。
	// 代次取响应,不取待入场上下文:认领在途时新路由可能把上下文覆盖成更高的代次,写权行上仍是这次认领的代次,
	// 排空下限记高了就再也等不到(没有实体、不会再有存盘)。
	RoleAdmissionSystem::ObserveSave(playerId, response->owner_epoch(), response->save_seq());
	if (reusedPlayer != entt::null)
	{
		CompleteReuseAfterClaim(reusedPlayer, playerId, response->owner_epoch());
		return;
	}

	PlayerAllData data;
	auto *db = data.mutable_player_database_data();
	std::string assembleError;
	if (!player_store_rows::AssemblePlayer(response->rows(), *db, assembleError))
	{
		LOG_ERROR << "[PlayerStore] claim of player " << playerId << " returned rows that cannot be loaded: " << assembleError;
		HandlePlayerAsyncLoadFailed(playerId, PlayerLoadFailureReason::kStoreError);
		return;
	}
	// 元数据不在片段里,从写权行填回来。InitPlayerFromAllData 按它们播种序号、记加载世代。
	db->set_player_id(playerId);
	db->set_persist_schema_gen(response->schema_gen());
	data.set_last_save_seq(response->save_seq());

	HandlePlayerAsyncLoaded(playerId, data);
	ForgetPlayerStoreIfNotHeld(playerId);
}

void PlayerLifecycleSystem::CompleteReuseAfterClaim(entt::entity player, Guid playerId, uint64_t claimedOwnerEpoch)
{
	// 认领成功:写权行是 (认领代次, 本实例)。在途的判死释放比较并写因 claim_seq 变了而落空,无资格撤销的围写因库里已比 E−1 新
	// 而不动。认领时库里的行已播种进存盘状态机,下一笔按内存与库的差异写,复用窗口里的进度不丢。
	// 入场的前提与载入完成时同一套(HandlePlayerAsyncLoaded):待入场条目还在、世代还能激活、预登记的会话还映射到本玩家。
	bool entered = false;
	if (const auto pendingIt = tlsPendingEnterMap.find(playerId); pendingIt == tlsPendingEnterMap.end())
	{
		LOG_WARN << "[ReuseClaim] claim of player " << playerId << " succeeded but the pending entry is gone; not entering";
	}
	else if (!RoleAdmissionSystem::Allows(playerId, pendingIt->second.roleAdmissionGeneration, pendingIt->second.ownerRevision))
	{
		// 世代已不可激活(交易封存,或被更新的世代取代):与载入同一口径放弃这次入场(封存只清,其余推 kEnterSceneFailed、擦预登记)。
		DrainInadmissiblePendingEntry(playerId);
	}
	else
	{
		const SessionId sessionId = pendingIt->second.enterInfo.session_id();
		const auto sessionIt = SessionMap().find(sessionId);
		if (sessionIt == SessionMap().end() || sessionIt->second != playerId)
		{
			// 认领期间这条会话断了(ExitGame 擦了预登记),或者同号会话已归了别的玩家:与载入期间断线同一口径,入场作废。
			LOG_INFO << "[ReuseClaim] session " << sessionId << " of player " << playerId
					 << " was cancelled while the claim before reuse was pending; not entering";
			tlsPendingEnterMap.erase(pendingIt);
		}
		else
		{
			// 等认领期间排空可能替离线托管的角色发起了退出、签了改派票据,这次入场会取消那次退出,票据要跟着作废,所以再对一次账:
			// HandleEnterGameNode 第 1 步那一次时票据还没签。必须在擦待入场条目之前(落地条目据它判这仍是同一次载入,不重置
			// 截止时刻),也必须在 EnterScene 之前(对账要读退出意图,入场会摘掉它)。
			ReconcileRelocateOnReentry(playerId, sessionId, /*hostedPlacement=*/false, pendingIt->second.gateInstanceId);
			const PlayerEnterContext ctx = std::move(pendingIt->second);
			tlsPendingEnterMap.erase(pendingIt);
			entered = EnterScene(player, ctx);
			if (!entered && tlsEcs.actorRegistry.valid(player))
			{
				// 绑定会话之前就被拒的:擦掉预登记的映射,与同步复用被拒时一样(那里还没绑上)。绑上之后才失败的照旧留着。
				const auto *snapshot = tlsEcs.actorRegistry.try_get<PlayerSessionSnapshotComp>(player);
				if (snapshot == nullptr || snapshot->gate_session_id() != sessionId)
				{
					EraseSessionMappingIfOwned(sessionId, playerId);
				}
			}
		}
	}

	if (!tlsEcs.actorRegistry.valid(player))
	{
		return;
	}
	// 不管入场成没成,实体都要采纳认领代次:之后它的存盘都带这个代次,按旧代次写会被刚认领的写权行拒掉。
	// 入场成了的 EnterScene 已采纳路由代次,这里只在认领代次更高时补上。登记(世代、交接资格)在发起认领时就装上了,这里不动。
	auto &ownerEpoch = tlsEcs.actorRegistry.get_or_emplace<PlayerOwnerEpochComp>(player);
	ownerEpoch.epoch = std::max(ownerEpoch.epoch, claimedOwnerEpoch);
	if (!entered)
	{
		ResaveAfterAbandonedReuse(player, playerId);
	}
}

void PlayerLifecycleSystem::ResaveAfterAbandonedReuse(entt::entity player, Guid playerId)
{
	// 复用没成(认领没有可用的结果,或者认领成功而入场作废):实体的内存与登录身份还是上一次的,登记(世代、交接资格)已经是这一次的
	// (HandleEnterGameNode 第 4 步),与 SQL、Redis 一致。等认领期间落地的退出存盘、被拒的存盘都留给了认领
	// (FinishExitAfterPersist、HandlePlayerSaveRejected、DisposeRefusedSave),没有别人再来收。
	// 这里强制写一笔:退出中的借它的落地回调收尾(带 release),其余的借它核对一次写权,被拒照常按被废黜处置。
	const SaveResult saveResult = SavePlayerImpl(player, /*allowSkipWhenPersisted=*/false);
	if (!tlsEcs.actorRegistry.any_of<UnregisterPlayer>(player))
	{
		return;
	}
	// 退出中的按 HandleExitGameNode 强制存盘那一步的规则处置。
	if (saveResult == SaveResult::kRejected)
	{
		DestroyDeposedPlayer(playerId, "exit_save_refused");
		return;
	}
	if ((saveResult == SaveResult::kAlreadyPersisted || saveResult == SaveResult::kHandoffAlreadyRequested) &&
		!HasUnsettledPlayerSave(playerId))
	{
		FinishExitAfterPersist(playerId);
	}
}

// 窗口里实体的存盘被拒、退出收尾都留给认领的结论(HandlePlayerStoreClaimed),当场处置会让本可以成功的复用丢掉进度。
bool PlayerLifecycleSystem::IsReuseClaimPending(Guid playerId)
{
	return tlsEcs.playerList.count(playerId) != 0 && tlsPendingEnterMap.count(playerId) != 0;
}

bool PlayerLifecycleSystem::IsReuseEntryPendingForSession(Guid playerId, SessionId sessionId)
{
	// 与 IsReuseClaimPending 同一判据,再要求待入场条目就是这条会话。
	if (tlsEcs.playerList.count(playerId) == 0)
	{
		return false;
	}
	const auto pendingIt = tlsPendingEnterMap.find(playerId);
	return pendingIt != tlsPendingEnterMap.end() && pendingIt->second.enterInfo.session_id() == sessionId;
}

void PlayerLifecycleSystem::LogUnsettledPlayerStoreSaves()
{
	const auto unsettled = PlayerStore().UnsettledPlayers();
	if (unsettled.empty())
	{
		return;
	}
	constexpr std::size_t kMaxLoggedIds = 64;
	std::string idList;
	for (std::size_t i = 0; i < std::min(unsettled.size(), kMaxLoggedIds); ++i)
	{
		if (i != 0)
		{
			idList += ',';
		}
		idList += std::to_string(unsettled[i]);
	}
	LOG_ERROR << "[PlayerStore] shutting down with " << unsettled.size() << " player(s) whose last save has no definite result;"
			  << " progress after their last commit is lost: ids=[" << idList << "]"
			  << (unsettled.size() > kMaxLoggedIds ? " (truncated)" : "") << " (metric=player_store_shutdown_unsettled)";
}

void PlayerLifecycleSystem::RequestKeyProgressSave(entt::entity player, const char *reason)
{
	if (!tlsEcs.actorRegistry.valid(player))
	{
		return;
	}
	const auto *guid = tlsEcs.actorRegistry.try_get<PlayerGuidComp>(player);
	auto *loop = muduo::net::EventLoop::getEventLoopOfCurrentThread();
	if (guid == nullptr || guid->value == kInvalidGuid || loop == nullptr)
	{
		return;
	}
	auto &throttle = tlsEcs.actorRegistry.get_or_emplace<PlayerKeyProgressSaveComp>(player);
	if (throttle.armed)
	{
		return;
	}
	throttle.armed = true;
	const Guid playerId = guid->value;
	LOG_DEBUG << "[PlayerStore] key progress save requested for player " << playerId << " reason=" << reason;
	const auto delay = key_progress_save::DelayUntilNextSave(throttle.lastSaveAt, PlayerKeyProgressSaveComp::Clock::now());
	// 闭包只捕获 Guid:到期时实体可能已经没了或重建过,都按回查的结果走。
	loop->runAfter(std::chrono::duration<double>(delay).count(), [playerId]()
	{
		const auto entity = tlsEcs.GetPlayer(playerId);
		auto *current = tlsEcs.actorRegistry.valid(entity) ? tlsEcs.actorRegistry.try_get<PlayerKeyProgressSaveComp>(entity) : nullptr;
		if (current == nullptr || !current->armed)
		{
			return;
		}
		current->armed = false;
		current->lastSaveAt = PlayerKeyProgressSaveComp::Clock::now();
		SavePlayerImpl(entity, /*allowSkipWhenPersisted=*/true);
	});
}

PlayerLifecycleSystem::SaveResult PlayerLifecycleSystem::SubmitPlayerSave(entt::entity player, Guid playerId,
	const std::shared_ptr<PlayerAllData> &message, bool allowSkipWhenPersisted, SaveTrigger trigger)
{
	// 新路径没有「不带代次」的写法(规格 §4),go/db 也会回 INVALID。路由总带 E,走到这里说明入场链出了问题。
	const auto *epochComp = tlsEcs.actorRegistry.try_get<PlayerOwnerEpochComp>(player);
	const uint64_t ownerEpoch = epochComp != nullptr ? epochComp->epoch : 0;
	if (ownerEpoch == 0)
	{
		LOG_ERROR << "[PlayerStore] save refused: owner_epoch unknown for player " << playerId;
		return SaveResult::kRejected;
	}

	player_store_rows::KindBytes rows;
	std::string projectError;
	const auto projectStart = save_timing_stats::Clock::now();
	const bool projected = player_store_rows::ProjectPlayer(*message->mutable_player_database_data(), rows, projectError);
	save_timing_stats::ObserveSince(save_timing_stats::Stage::kProject, projectStart);
	if (!projected)
	{
		dirty_save_stats::IncMarshalRefused();
		LOG_ERROR << "[PlayerStore] save refused for player " << playerId << ": " << projectError;
		return SaveResult::kRejected;
	}

	auto &client = PlayerStore();
	client.SetOwnerEpoch(playerId, ownerEpoch);
	PlayerStoreClient::SubmitOptions options;
	options.release = tlsEcs.actorRegistry.any_of<UnregisterPlayer>(player);
	// 快照上没有这个代次的提交就不能跳过。资产、结算、收件箱拿快照当「已提交」的证据,
	// 加载之后第一笔哪怕没有脏行也要写,否则它们等不到快照,确认永远发不出去。
	const auto *snap = tlsEcs.actorRegistry.try_get<PlayerLastPersistedSnapshotComp>(player);
	const bool commitMatchesOwner = snap != nullptr && snap->committed_owner_epoch == ownerEpoch && snap->committed_save_seq != 0;
	options.force = !allowSkipWhenPersisted || !commitMatchesOwner;
	options.schemaGen = message->player_database_data().persist_schema_gen();
	// 定时存盘只遇到位置变化时推迟(规格 §1.1「只顺带」)。release、强制写(含加载后第一笔)都不推迟;
	// 推迟的快照不进状态机,所以没有回调,也不会被当成落盘证据。
	// 这次判断本身也是逐行比字节,计进 compare 段;不推迟时 Start 还会再比一次,两次都计。
	if (trigger == SaveTrigger::kPeriodic && !options.release && !options.force)
	{
		const auto deferStart = save_timing_stats::Clock::now();
		const bool deferred = client.DeferPeriodicSave(playerId, rows);
		save_timing_stats::ObserveSince(save_timing_stats::Stage::kCompare, deferStart);
		if (deferred)
		{
			dirty_save_stats::IncPiggybackDeferred();
			return SaveResult::kDeferred;
		}
	}
	// 只有冻结发起之后提交的快照才是交易的排空证据,在提交的时候才知道,所以在这里记下(见 FreezeRoleForTrade)。
	const bool tradeFreezeSave = RoleAdmissionSystem::IsTradeFreezeSaving(playerId);
	const auto submitStart = save_timing_stats::Clock::now();
	const auto submitted = client.Submit(playerId, std::move(rows), options,
		[playerId, message, tradeFreezeSave](const PlayerStoreSaveResult &result) { OnPlayerStoreSaveDone(playerId, message, tradeFreezeSave, result); });
	save_timing_stats::ObserveSince(save_timing_stats::Stage::kSubmit, submitStart);
	switch (submitted)
	{
	case PlayerStoreClient::SubmitResult::kAccepted:
		return SaveResult::kQueued;
	case PlayerStoreClient::SubmitResult::kAlreadyPersisted:
		dirty_save_stats::IncSkipped();
		return SaveResult::kAlreadyPersisted;
	case PlayerStoreClient::SubmitResult::kStopped:
		return SaveResult::kRejected;
	case PlayerStoreClient::SubmitResult::kSeqExhausted:
		return SaveResult::kRejected; // IssueSaveSeq 已打 ERROR
	case PlayerStoreClient::SubmitResult::kNotSeeded:
	default:
		LOG_ERROR << "[PlayerStore] save refused: player " << playerId << " has no claim on this node (never seeded)";
		return SaveResult::kRejected;
	}
}

void PlayerLifecycleSystem::OnPlayerStoreSaveDone(Guid playerId, const std::shared_ptr<PlayerAllData> &message,
	bool tradeFreezeSave, const PlayerStoreSaveResult &result)
{
	if (result.superseded)
	{
		return; // 这份快照没有被写,结局属于取代它的那份
	}
	if (result.status != PlayerStoreSaveStatus::kRejected)
	{
		// 挂机月卡投影只写已提交的值(docs/design/afk-monthly-card.md §5.2)。排在下面可能销毁实体的退出收尾之前。
		AfkPassSystem::OnSaveCommitted(playerId, *message, TimeSystem::NowSecondsUTC());
		// 角色永久形象变动在落盘提交后同步到选角目录(DataService.UpdateRoleAppearance)。
		PlayerAppearanceSystem::OnSaveCommitted(playerId, *message, TimeSystem::NowMillisecondsUTC());
		// 角色改名仅在 rename_op 与改名卡预留提交落盘后才发 DataService.RenameRole。
		PlayerRenameSystem::OnSaveCommitted(playerId, *message, TimeSystem::NowMillisecondsUTC());
		if (result.saveSeq != 0)
		{
			// 提交证据只记给这一笔的原对象,HandlePlayerAsyncSaved 里的 Replace 才能对上。
			message->set_last_save_seq(result.saveSeq);
			if (const auto remember = RoleAdmissionSystem::CaptureSnapshotCommit(tlsEcs.GetPlayer(playerId), message, result.ownerEpoch, result.saveSeq))
			{
				remember();
			}
			RoleAdmissionSystem::ObserveSave(playerId, result.ownerEpoch, result.saveSeq);
			if (tradeFreezeSave)
			{
				RoleAdmissionSystem::ObserveTradeSaveQueued(playerId, result.ownerEpoch, result.saveSeq);
			}
		}
		// 还有排队的快照时这份不是最终态,不能触发交接、退出(规格 §5.1 第 8 条)。
		if (!PlayerStore().HasUnsettled(playerId))
		{
			HandlePlayerAsyncSaved(playerId, *message);
		}
		else if (result.saveSeq != 0)
		{
			// 但它确实提交了,快照要跟上(第 6 条):排队那笔要是被拒,结算、收件箱的确认不能卡在更旧的快照上。
			if (const auto entity = tlsEcs.GetPlayer(playerId); tlsEcs.actorRegistry.valid(entity))
			{
				tlsEcs.actorRegistry.get_or_emplace<PlayerLastPersistedSnapshotComp>(entity).Replace(*message);
			}
		}
		return;
	}

	// 只进日志。
	const std::string logKey = "player_store:" + std::to_string(playerId);
	const std::string rejectedEpoch = std::to_string(result.ownerEpoch);
	// 排队的快照内容更新,可能提交得了(比如玩家卖掉物品后不再超预算):这一笔的确定性拒绝不是结论,最后一笔决定怎么处置。
	// 写权拒绝和序号落后照常走:同代次的写权拒绝已经把排队的丢了,代次变了和序号落后都要马上重存。
	const bool lastSaveDecides = PlayerStore().HasUnsettled(playerId);
	switch (result.result)
	{
	case playerstore::SAVE_PLAYER_STALE_OWNER:
	case playerstore::SAVE_PLAYER_NOT_HOLDER:
	case playerstore::SAVE_PLAYER_UNCLAIMED:
		// 语义与 Redis 的 owner CAS 拒绝相同:缓存的代次已变就用新代次重存,否则本节点已被废黜。
		HandlePlayerSaveRejected(playerId, logKey, rejectedEpoch);
		return;
	case playerstore::SAVE_PLAYER_SCHEMA_REGRESSED:
		if (!lastSaveDecides)
		{
			HandlePlayerSaveSchemaRejected(playerId, logKey, rejectedEpoch);
		}
		return;
	case playerstore::SAVE_PLAYER_OLDER_SEQ:
	{
		// 持有者和代次都对,序号却落后:本进程的发号器低于库里(上一任进程时钟超前,或加载时漏了播种)。抬过去再存一次。
		LOG_ERROR << "[PlayerStore] save of player " << playerId << " seq " << result.saveSeq
				  << " is older than the row seq " << result.rowSaveSeq << "; raising the allocator and saving again"
				  << " (metric=player_store_older_seq)";
		const auto entity = tlsEcs.GetPlayer(playerId);
		const bool alive = tlsEcs.actorRegistry.valid(entity);
		if (tlsIdGeneratorManager.saveSeq.Observe(result.rowSaveSeq, TimeSystem::NowMillisecondsUTC()) == save_seq::ObserveResult::kBeyondBound)
		{
			save_seq_stats::Inc(save_seq_stats::Counter::kObserveBeyondBound);
			// 超界的值不抬进程水位,只挂这名玩家的个人下限(同 InitPlayerFromAllData)。
			if (alive)
			{
				auto &floor = tlsEcs.actorRegistry.get_or_emplace<PlayerSaveSeqFloorComp>(entity);
				floor.floor = std::max(floor.floor, result.rowSaveSeq);
			}
		}
		if (!alive)
		{
			return;
		}
		const auto saveResult = SavePlayerImpl(entity, /*allowSkipWhenPersisted=*/false);
		if (saveResult == SaveResult::kRejected && tlsEcs.actorRegistry.any_of<UnregisterPlayer>(entity))
		{
			DestroyDeposedPlayer(playerId, "exit_save_refused");
		}
		return;
	}
	default:
		if (!lastSaveDecides)
		{
			HandlePlayerSaveRefused(playerId, result);
		}
		return;
	}
}

PlayerLifecycleSystem::SaveResult PlayerLifecycleSystem::SavePlayerImpl(
	entt::entity player, bool allowSkipWhenPersisted, SaveTrigger trigger)
{
	if (!tlsEcs.actorRegistry.valid(player))
	{
		LOG_ERROR << "[SavePlayer] Invalid player entity";
		return SaveResult::kRejected;
	}

	// 身份缺失也属于拒绝保存,调用方不得据此推进退出或交接。
	const auto *guid = tlsEcs.actorRegistry.try_get<PlayerGuidComp>(player);
	if (guid == nullptr || guid->value == kInvalidGuid)
	{
		dirty_save_stats::IncMarshalRefused();
		LOG_ERROR << "[SavePlayer] PlayerGuidComp missing or invalid; not saving: entity="
				  << entt::to_integral(player);
		return SaveResult::kRejected;
	}
	const Guid playerId = guid->value;

	auto message = std::make_shared<PlayerAllData>();

	// Marshal + set player_id on each sub-table (not set by generated marshal code),
	// shared with the exit-convergence compare in HandlePlayerAsyncSaved.
	const auto marshalStart = save_timing_stats::Clock::now();
	const bool marshaled = MarshalPlayerForSave(player, playerId, *message);
	save_timing_stats::ObserveSince(save_timing_stats::Stage::kMarshal, marshalStart);
	if (!marshaled)
	{
		dirty_save_stats::IncMarshalRefused();
		// 持久化组件缺失 = 加载不变量已被破坏(marshal 刚打了 ERROR,写明缺哪个)。fail-closed:不写库、
		// 不碰落盘快照,盘上保留最后一次成功落盘的那份,绝不被零值覆盖。不重试:缺的组件也不会自己回来。
		// 只增加独立拒存计数,不进入快路径尝试/跳过率的分母。
		// 内部显式返回拒绝,退出与交接必须保留源状态;对外 bool facade 仍只回答有没有排入写入。
		LOG_ERROR << "[SavePlayer] Save refused (persisted component missing; nothing written, disk keeps the"
				  << " last successful save): entity=" << entt::to_integral(player) << " player_id=" << playerId
				  << " allow_skip_when_persisted=" << allowSkipWhenPersisted
				  << " exiting=" << tlsEcs.actorRegistry.any_of<UnregisterPlayer>(player)
				  << " handoff_pending=" << tlsEcs.actorRegistry.any_of<PlayerTravelHandoffComp>(player);
		return SaveResult::kRejected;
	}

	// 完整性校验必须在交接跳过之前:缺组件不能借"已经发过标记"伪装成有效落盘凭据。
	// 标记发出后 scene_manager 随时可能推进 epoch,本节点仍不得再写。
	if (const auto *travel = tlsEcs.actorRegistry.try_get<PlayerTravelHandoffComp>(player);
		travel != nullptr && travel->requestedAtMs != 0)
	{
		LOG_INFO << "[SavePlayer] skip: zone travel handoff already requested for player "
				 << playerId << " (target_zone=" << travel->targetZoneId << ")";
		return SaveResult::kHandoffAlreadyRequested;
	}

	// Count every save attempt that reaches the fast-path check (i.e. we
	// already paid the marshal cost). The pre-condition failures above
	// (invalid entity) are not interesting for the skip-rate denominator —
	// they'd skew the ratio without telling us anything about dirty-save
	// effectiveness.
	dirty_save_stats::IncTotal();

	return SubmitPlayerSave(player, playerId, message, allowSkipWhenPersisted, trigger);
}

void PlayerLifecycleSystem::HandlePlayerSaveRejected(Guid playerId, const std::string &redisKey, const std::string &rejectedEpoch)
{
	// 换了客户端的复用正在等认领:这一笔被拒交给认领的结论(HandlePlayerStoreClaimed)。认领成功说明写权还能归本实例,
	// 比如无资格撤销先把写权行围成「E、无持有者」,E−1 的退出存盘因此被拒,以 E 认领照样成功,复用内存接着写,一点不丢;
	// 认领被拒才按被废黜销毁;没有可用的结果就强制补存一笔,由它的结局定去留。当场销毁的话,本可以成功的复用就丢了进度。
	if (IsReuseClaimPending(playerId))
	{
		LOG_WARN << "HandlePlayerSaveRejected: save of player " << playerId << " at owner_epoch " << rejectedEpoch
				 << " was rejected while the claim before reusing the entity is pending; the claim decides";
		return;
	}
	// 被拒的是"发出那次存盘时缓存的 epoch"。实体此刻缓存的值若已经不同,说明那只是
	// 一笔旧代际的在途写(存盘发出之后、应答回来之前,新的路由事件把更新的 epoch 送到了
	// 本实体)——本节点仍是合法持有者,不能自毁,用当前 epoch 重新存一次把状态落地。
	// 只有被拒的值就是实体当前缓存的值,才说明 scene_manager 已把玩家改派给别人。
	if (const auto playerEntity = tlsEcs.GetPlayer(playerId); tlsEcs.actorRegistry.valid(playerEntity))
	{
		const auto *epochComp = tlsEcs.actorRegistry.try_get<PlayerOwnerEpochComp>(playerEntity);
		const std::string currentEpoch = std::to_string(epochComp != nullptr ? epochComp->epoch : 0);
		if (currentEpoch != rejectedEpoch)
		{
			LOG_WARN << "HandlePlayerSaveRejected: stale in-flight save rejected for player " << playerId
					 << " key=" << redisKey << " rejected_epoch=" << rejectedEpoch
					 << " current_epoch=" << currentEpoch << " — still the owner, re-saving with current epoch";
			const auto saveResult = SavePlayerImpl(playerEntity, /*allowSkipWhenPersisted=*/true);
			if (saveResult == SaveResult::kQueued)
			{
				return;
			}
			if (saveResult == SaveResult::kRejected)
			{
				if (tlsEcs.actorRegistry.any_of<UnregisterPlayer>(playerEntity))
				{
					DestroyDeposedPlayer(playerId, "exit_save_refused");
					return;
				}
				LOG_ERROR << "HandlePlayerSaveRejected: current-owner re-save refused for player " << playerId
						  << "; keeping the entity without finishing exit";
				return;
			}
			// 退出中的实体却不是:被拒的那笔若就是它的退出存盘,不写盘就没有落地回调,退出永远收不了尾
			// (UnregisterPlayer 一直挂着、IsPlayerExitPending 恒真、客户端消息一直被拒)。与 HandleExitGameNode
			// 快路径同一规则:还有未落地的存盘就等它落地走退出分支;没有就说明盘上已是当前内存,直接收尾。
			if ((saveResult == SaveResult::kAlreadyPersisted || saveResult == SaveResult::kHandoffAlreadyRequested) &&
				tlsEcs.actorRegistry.any_of<UnregisterPlayer>(playerEntity) && !HasUnsettledPlayerSave(playerId))
			{
				LOG_INFO << "Player marked for unregistration: " << playerId
						 << " (exit save re-issued after a stale-epoch rejection was already persisted)";
				FinishExitAfterPersist(playerId);
			}
			return;
		}
	}

	const auto rejectedEntity = tlsEcs.GetPlayer(playerId);
	const bool exiting = tlsEcs.actorRegistry.valid(rejectedEntity) &&
						 tlsEcs.actorRegistry.any_of<UnregisterPlayer>(rejectedEntity);
	owner_epoch_stats::IncStaleOwnerWriteRejected();
	// 退出中的实体被拒 = 这次退出的存盘从未落地,内存差额随实体一起丢弃:回档的直接证据,单独计数
	// (docs/design/location-release-binding.md §3.7)。典型成因是 location 在持有者落盘之前就被删、下一次进场铸了新 epoch。
	if (exiting)
	{
		owner_epoch_stats::IncStaleOwnerRejectedExiting();
	}
	// 这条日志是"曾经出现过双主"的直接证据(cross-zone-scene-travel.md §6.3 要求压测期恒 0):
	// 本节点还拿着旧 epoch 在写,而 scene_manager 已把玩家改派出去。数据没有被污染
	// (写权行拒绝),但本节点这份内存态从此作废。
	LOG_ERROR << "HandlePlayerSaveRejected: owner_epoch CAS rejected save for player " << playerId
			  << " key=" << redisKey << " epoch=" << rejectedEpoch << " exiting=" << exiting
			  << " — this node has been deposed; dropping local state, no retry, no relocate"
			  << " (metric=stale_owner_write_rejected" << (exiting ? " stale_owner_rejected_exiting" : "") << ")";

	DestroyDeposedPlayer(playerId, "stale_owner_write_rejected");
}

void PlayerLifecycleSystem::HandlePlayerSaveSchemaRejected(Guid playerId, const std::string &redisKey,
														   const std::string &guardExpected)
{
	persist_schema_stats::IncRegressionRejected();
	const auto playerEntity = tlsEcs.GetPlayer(playerId);
	const bool alive = tlsEcs.actorRegistry.valid(playerEntity);
	const bool exiting = alive && tlsEcs.actorRegistry.any_of<UnregisterPlayer>(playerEntity);
	const auto *travel = alive ? tlsEcs.actorRegistry.try_get<PlayerTravelHandoffComp>(playerEntity) : nullptr;
	LOG_ERROR << "[PersistSchema] save refused: the loaded data is older than the recorded schema generation"
			  << " for player " << playerId << " key=" << redisKey << " owner_epoch=" << guardExpected
			  << " alive=" << alive << " exiting=" << exiting << " handoff_pending=" << (travel != nullptr)
			  << " -- nothing written, this session's progress is not persisted"
			  << " (metric=persist_schema_regression where=player_store)";
	// 在线时之后每次存盘仍会被比较、仍会被拒(本实体从未写成屏障,令牌不会被记下)。
	DisposeRefusedSave(playerId, "exit_save_refused_persist_schema", "handoff save refused by persist schema regression check");
}

namespace
{
	// HandlePlayerSaveRefused 收到的结局 → 计数项(player_store_refused_stats,player_lifecycle.h)。
	player_store_refused_stats::Counter RefusedCounterOf(playerstore::SavePlayerResult result)
	{
		switch (result)
		{
		case playerstore::SAVE_PLAYER_TOO_LARGE:
			return player_store_refused_stats::Counter::kTooLarge;
		case playerstore::SAVE_PLAYER_INVALID:
			return player_store_refused_stats::Counter::kInvalid;
		default:
			return player_store_refused_stats::Counter::kOther;
		}
	}
} // namespace

void PlayerLifecycleSystem::HandlePlayerSaveRefused(Guid playerId, const PlayerStoreSaveResult &result)
{
	player_store_refused_stats::Inc(RefusedCounterOf(result.result));
	LOG_ERROR << "[PlayerStore] save refused for player " << playerId << ": "
			  << playerstore::SavePlayerResult_Name(result.result) << " owner_epoch=" << result.ownerEpoch
			  << " save_seq=" << result.saveSeq << " -- nothing written, the row keeps the last commit"
			  << " (metric=player_store_save_refused)";
	DisposeRefusedSave(playerId, "exit_save_refused_by_store", "handoff save refused by player store");
}

void PlayerLifecycleSystem::DisposeRefusedSave(Guid playerId, const char *exitReasonTag, const char *handoffAbortReason)
{
	const auto playerEntity = tlsEcs.GetPlayer(playerId);
	if (!tlsEcs.actorRegistry.valid(playerEntity))
	{
		return; // 实体已经没了(另一条收尾路径先到),无可分派
	}
	if (tlsEcs.actorRegistry.any_of<UnregisterPlayer>(playerEntity))
	{
		if (IsReuseClaimPending(playerId))
		{
			// 换了客户端的复用正在等认领,与 HandlePlayerSaveRejected、FinishExitAfterPersist 同一条规矩:留给认领的结论。认领成功
			// 入场会取消这次退出,内存还在,之后照常再存;入场作废的由 ResaveAfterAbandonedReuse 再存一笔,仍被拒就走下面的收尾。
			LOG_WARN << "[PlayerSave] refused exit save of player " << playerId << " (" << exitReasonTag
					 << ") while the claim before reusing the entity is pending; the claim decides";
			return;
		}
		// 排空 / 疏散发起的退出,客户端可能还连着:先回 tip 并踢线,否则它挂在一个已经没有实体的节点上。必须在销毁之前:
		// DestroyDeposedPlayer 会摘会话,之后两条都发不出去。客户端已断开(会话不再绑定)时不踢。
		if (const auto *session = tlsEcs.actorRegistry.try_get<PlayerSessionSnapshotComp>(playerEntity);
			session != nullptr && player_exit::IsBoundSession(session->gate_session_id()))
		{
			SendTipAndKickToClient(playerEntity, kEnterSceneFailed);
		}
		// 退出存盘被拒就不会有落地回调,退出永远收不了尾。与"持久组件缺失拒存"同一处置:不存盘丢弃。
		DestroyDeposedPlayer(playerId, exitReasonTag);
		return;
	}
	if (const auto *travel = tlsEcs.actorRegistry.try_get<PlayerTravelHandoffComp>(playerEntity);
		travel != nullptr && travel->requestedAtMs == 0)
	{
		// 交接在等这次存盘落地才写标记;标记还没写、SET 还没发,解冻是安全的(不变量 I0)。
		AbortTravelHandoff(playerId, handoffAbortReason);
		return;
	}
	// 在线:保留实体,本次不落盘。标记已发出的交接不会走到这里:那之后 SavePlayerImpl 一律跳过存盘。
}

void PlayerLifecycleSystem::DestroyDeposedPlayer(Guid playerId, const char *reasonTag, bool routine)
{
	const auto playerEntity = tlsEcs.GetPlayer(playerId);
	if (!tlsEcs.actorRegistry.valid(playerEntity))
	{
		// 回调到达前实体已没了(退出流程 / 另一条废黜路径先到),幂等。
		LOG_INFO << "[" << reasonTag << "] player " << playerId << " already gone; nothing to tear down";
		return;
	}

	// 疏散票据作废:改派也是 EnterScene,会拿着旧 epoch 去撞门;而且这个玩家已经有新主了。
	// 票据删掉后 IsEmergencyRelocateDrained 照常收敛。
	// 这是票据在 DispatchEmergencyRelocate 之外的第二个删除点:不发改派、不进待确认表,也就没有人替这条会话核实与
	// 踢线。多数入口下玩家已在别处或正被本节点重载,作废是对的;但排空 / 疏散发起的退出还没收敛就被"标记已发出"
	// 收口销毁时(那条路按"退出中 = 客户端已断开"不踢),客户端可能还连着。这里不踢(被废黜的玩家多半已在别处,
	// 按旧会话踢会误伤),只留计数与日志让它看得见。
	if (tlsEmergencyRelocateTickets.erase(playerId) != 0)
	{
		relocate_confirm_stats::Inc(relocate_confirm_stats::Get().ticketsDroppedDeposed);
		LOG_WARN << "[RelocateConfirm] ticket dropped player=" << playerId << " site=" << reasonTag
				 << ": entity destroyed as deposed before its exit converged; not relocating, not kicking"
				 << " (metric=ticket_dropped_deposed)";
	}

	// 交接标记与冻结成对摘除;实体随后销毁,离场链路不读这两个组件。
	tlsEcs.actorRegistry.remove<PlayerTravelHandoffComp>(playerEntity);
	if (!RoleAdmissionSystem::IsSealed(playerId)) tlsEcs.actorRegistry.remove<PlayerFrozenComp>(playerEntity);

	// 与 HandleExitGameNode 同款,只是**没有存盘**:摘场景(AOI 停止广播)→ 摘会话 → 销毁。
	PlayerSceneSystem::LeaveCurrentScene(playerEntity);
	RemovePlayerSession(playerId);
	DestroyPlayer(playerId);

	if (routine)
	{
		// 交接成功的正常收尾:生产配置下每次跨节点换图 / 跨 zone 传送都会走到,打 WARN 会刷屏。
		LOG_INFO << "[" << reasonTag << "] local entity for player " << playerId
				 << " destroyed without persisting (ownership handed over)";
	}
	else
	{
		LOG_WARN << "[" << reasonTag << "] local entity for player " << playerId
				 << " destroyed without persisting (local state abandoned)";
	}
}

// ─────────────────────────────────────────────────────────────────────
// 归属交接:源端释放链(cross-zone-scene-travel.md CZ-5 / §4)
//
// 两个入口,同一条链:
//   跨 zone 传送        客户端 TravelToZone ──▶ RequestZoneTravel(CZ-6 校验)──▶ StartTravelHandoff
//   同 zone 跨节点换图  普通 EnterScene(RequestSceneChange,带关联号)被 scene_manager 以 18 暂拒
//                       ──▶ DispatchEnterSceneReply(号匹配在途换图)──▶ HandleSceneChangeEnterSceneReply
//                       ──▶ StartTravelHandoff(目标 = 本 zone)
//
//   StartTravelHandoff:挂 PlayerTravelHandoffComp + PlayerFrozenComp ──▶ SavePlayer
	//   最终存盘提交 ──▶ BeginTravelHandoff:同 Lua 把原 H 换成 F 并 SET handoff "{epoch}:{now}" EX 300
//            ──▶ PublishAndEnterTravel:取号记到交接组件 → scene_manager.EnterScene(ZoneId=目标, SceneId, SceneConfId)
//            ──▶ DispatchEnterSceneReply(调用捕获的身份匹配本代交接;非 0 回显逐字段核对)
//            ──▶ HandleTravelEnterSceneReply:Redirect(跨 zone 放行)      → DestroyDeposedPlayer
//                                             成功无 Redirect(同 zone 放行) → ResolveTravelOutcome
//                                             错误 / 超时                   → ResolveTravelOutcome
//   ResolveTravelOutcome(GO-2 判定表,§12.8):一次 EVAL 原子地删掉本次交接这一族标记、再读 owner_epoch + location
//     (没有结果 = Redis 断连 / 命令没发出 / 空应答或 ERROR:保持冻结,由 1s 冻结扫描重做,到冻结上限为止),
//     然后只有两种正向证据能解冻,其余一律不存盘销毁:
//       epoch 没变                                   → 解冻(成功应答静默,其余回 tip)
//       回执 == 本次标记原文且 epoch 至少前进两格、location 指回本节点(scene_manager 推路由失败、单调回滚到本节点)
//                                                    → 采纳回滚后的 epoch、解冻回 tip、强制存盘一次
//       回执对上但交叉校验不成立                     → ConcludeHandoffAfterMarkSent(tip + 34 + 不存盘销毁)
//       其余(已放行 / 放行后又回来 / location 缺失)  → DestroyDeposedPlayer
//         (跨 zone 且 location 是本次交接的等待落点时,销毁之前先回失败 tip + 踢线 34:客户端没拿到重定向,让它重登)
//     应答回显的 owner_epoch_after_rollback 只进日志,绝不参与判定。
//   同 zone 重发后落回本节点时,进场路由可能先于应答到达(应答也可能丢):EnterScene 3.2 步不等应答,
//   直接走 ResolveTravelOutcome 静默解冻。
//   交接途中玩家退出:退出优先(FinishExitAfterPersist),撤销资格时一并删掉本次标记(按毫秒戳认,回滚转写的 "E+2:t" 也在内)。
//   冻结有硬上限(travel_freeze_cap.h,单调时钟):
//     冻结满 70s 仍无结论 ──▶ EnforceTravelFreezeCaps(1s 扫描),两支都不解冻:
//                              handoff 标记没发出 → 有未落定的存盘先等它落定,然后 tip + 踢线 34 + 不存盘销毁
//                                                 (交接资格的撤销没确认,不能解冻);
//                              已发出 → ConcludeHandoffAfterMarkSent(tip + 踢线 34 + 不存盘销毁)
//     35s 晚发闸:set_mark 阶段(BeginTravelHandoff,SET 未发)→ Abort;enter_scene 阶段(PublishAndEnterTravel,
//                SET 已 OK)→ Conclude。SET 已 OK 之后发现没有 gate 会话 / 没有 scene_manager 同样走 Conclude。
//
// 为什么同 zone 换图是"被拒之后才交接"而不是每次都先存盘:scene 节点事先不知道目标场景在不在
// 本节点(频道由 scene_manager 挑),同节点换图占绝大多数且不需要冻结 / 存盘 / 销毁。只在收到 18
// 时才进入这条链,平时的换图路径一行不变,单节点部署与 dev 旁路没有回归面;代价是跨节点换图
// 多一次注定被拒的 EnterScene 往返。没有服务端自动重试环:每次交接最多重发一次,再失败就解冻。
//
// 所有异步回调只捕获 playerId(+ 代际),回调里按 id 回查实体:回调到达时实体可能已被
// 退出流程销毁、也可能已换了一次交接(AGENTS §11.7 精神)。
// ─────────────────────────────────────────────────────────────────────

uint32_t PlayerLifecycleSystem::RequestZoneTravel(entt::entity player, uint32_t targetZoneId, uint32_t sceneConfigId)
{
	if (!tlsEcs.actorRegistry.valid(player))
	{
		return kZoneTravelTargetBusy;
	}
	const auto *guid = tlsEcs.actorRegistry.try_get<PlayerGuidComp>(player);
	const Guid playerId = guid != nullptr ? guid->value : kInvalidGuid;

	// 目标必须是"别的 zone"。等于本 zone 不是传送而是换图(走 EnterScene);放过去会让
	// StartTravelHandoff 把它当成同 zone 交接 —— 玩家没被 18 拒过就被冻结、存盘、可能被销毁。
	// 目标 zone 是否真的存在这里判不了(C++ 侧没有 zone 表):交给 scene_manager,不存在时它回错误,
	// 走 ResolveTravelOutcome 解冻并回 kZoneTravelTargetBusy。
	if (targetZoneId == 0 || targetZoneId == GetZoneId())
	{
		LOG_WARN << "[ZoneTravel] rejected: bad target zone, player_id=" << playerId
				 << " target_zone=" << targetZoneId << " self_zone=" << GetZoneId();
		return kZoneTravelTargetZoneNotFound;
	}

	// 目标地图:0 = 由目标 zone 的 scene_manager 挑默认大世界;非 0 必须是 World 表登记过的世界图
	// (World.scene_id 是 BaseScene id,与 scene_manager 的 worldConfIds / 世界频道同一口径)。
	// scene_config_id 是客户端可控字段,必须在冻结之前查:一旦放行,源实体随即销毁,目标 zone 才发现
	// 这张图落不进去(副本 / 镜像的 conf、乱填的 id)时玩家已经没有"原地"可回。后面还有两道:
	// scene_manager 第一条腿只读检查目标 zone 有没有这张图的频道(World 表全服一份,某个 zone 没开
	// 这张图只有它知道),第二条腿解析失败回落默认大世界。
	// World 表为空 = 没载表(单测宿主),判不了就不拦,交给后面两道。
	// 复用既有的 kEnterSceneSceneNotFound,不为它新开 tip 码。
	if (sceneConfigId != 0 && WorldTableManager::Instance().Count() != 0 &&
		WorldTableManager::Instance().CountBySceneIdIndex(sceneConfigId) == 0)
	{
		LOG_WARN << "[ZoneTravel] rejected: scene_config_id is not a world map, player_id=" << playerId
				 << " target_zone=" << targetZoneId << " scene_config_id=" << sceneConfigId;
		return kEnterSceneSceneNotFound;
	}

	// ── CZ-6:战斗在途 / 备战中不可传送 ──
	// InBattleComp 同时覆盖 PREPARING(备战)与 FIGHTING:结算落地摘除它之前,实体必须留在本节点
	// 接收结算事件。已下线的 player_migrate 搬数据链里也有这道拦截,随函数删除后由这里接住。
	if (PlayerBattleSystem::IsInBattle(player))
	{
		LOG_WARN << "[ZoneTravel] rejected: in battle, player_id=" << playerId << " target_zone=" << targetZoneId;
		return kZoneTravelInBattle;
	}

	// 已冻结 / 已有交接 / 普通换图的应答还没回来:幂等拒绝。scene 的客户端消息入口不拦冻结玩家,
	// 不在这里拒,重复请求会对已存在的组件 emplace(entt 断言)或重置交接代际。
	if (IsSceneChangeBusy(player))
	{
		const bool handoffInFlight =
			tlsEcs.actorRegistry.any_of<PlayerFrozenComp, PlayerTravelHandoffComp>(player);
		LOG_INFO << "[ZoneTravel] rejected: scene change busy, player_id=" << playerId
				 << " handoff_in_flight=" << handoffInFlight;
		// 两个码分属不同的 tip 枚举(cross_server_error / scene_error),三目两侧先转成同一类型。
		return handoffInFlight ? static_cast<uint32_t>(kSceneTransferInProgress)
							   : static_cast<uint32_t>(kEnterSceneChangingScene);
	}

	// ── CZ-6:组队在途不可传送 ──
	// 组队默认只许同区(team-system.md D.3),带着队伍去别的 zone,队伍跟随 / 整队匹配的语义全部失效。
	// 拒绝而不是自动离队:离队是玩家的决定。
	// 在不在队伍里只认为这条请求现读的组队权威(入口先读再派发,team_roster_for_request.h),不看本节点缓存的 TeamId:
	// 缓存过时的时候,刚入队的人拦不住,刚离队的人每次都被拒。读不到权威就不放行(fail-closed,与 Java 版同码)。
	// 排在上面几道本地检查之后:它们不依赖权威,组队服务不可用时玩家照样拿到确切的原因。
	const auto teamStanding = TeamRosterForRequest::StandingOf(player);
	if (teamStanding == TeamRosterForRequest::Standing::kUnknown)
	{
		LOG_WARN << "[ZoneTravel] rejected: team membership was not read from the authority for this request, player_id="
				 << playerId << " target_zone=" << targetZoneId;
		return kZoneTravelTargetBusy;
	}
	if (teamStanding == TeamRosterForRequest::Standing::kInTeam)
	{
		LOG_WARN << "[ZoneTravel] rejected: in team, player_id=" << playerId << " target_zone=" << targetZoneId;
		return kZoneTravelInTeam;
	}

	// 跨 zone 传送不指定场景实例(sceneId = 0):目标 zone 的实例由它自己的 scene_manager 挑。
	return StartTravelHandoff(player, targetZoneId, /*sceneId=*/0, sceneConfigId);
}

uint32_t PlayerLifecycleSystem::StartTravelHandoff(entt::entity player, uint32_t targetZoneId, uint64_t sceneId,
													uint32_t sceneConfigId, TravelInitiator initiator)
{
	// ── 校验段:任何一条不满足都直接返回 tip,此前不得改任何状态 ──
	if (targetZoneId == 0)
	{
		return kZoneTravelTargetZoneNotFound;
	}
	const bool crossZone = (targetZoneId != GetZoneId());
	// 没有更具体原因时的兜底码:跨 zone 传送与同 zone 换图各用各的,客户端文案不串。
	const uint32_t genericFailTip = crossZone ? static_cast<uint32_t>(kZoneTravelTargetBusy)
											  : static_cast<uint32_t>(kEnterSceneFailed);

	if (!tlsEcs.actorRegistry.valid(player))
	{
		return genericFailTip;
	}
	const auto *guid = tlsEcs.actorRegistry.try_get<PlayerGuidComp>(player);
	if (guid == nullptr || guid->value == kInvalidGuid)
	{
		return genericFailTip;
	}
	const Guid playerId = guid->value;

	// 正在退出:退出优先(与 HandlePlayerAsyncSaved / FinishExitAfterPersist 同一条纪律)。
	if (tlsEcs.actorRegistry.any_of<UnregisterPlayer>(player))
	{
		return genericFailTip;
	}
	// 换了客户端的复用正在等认领:实体手里已经是新登录的资格,此时起的交接与随后的入场是同一份资格,入场不会再把它作废,
	// 刚接回来的玩家就一直冻着。换客户端之前发出的换图请求,它的 18 应答正好会落在这里。
	if (IsReuseClaimPending(playerId))
	{
		return genericFailTip;
	}
	// 已有交接 / 已冻结:不重入。对已存在的组件 emplace 是 entt 断言;replace 则会重置 requestedAtMs
	// 代际,让在途的应答与看门狗全部对不上号。
	if (tlsEcs.actorRegistry.any_of<PlayerFrozenComp, PlayerTravelHandoffComp>(player))
	{
		return crossZone ? static_cast<uint32_t>(kSceneTransferInProgress)
						 : static_cast<uint32_t>(kEnterSceneChangingScene);
	}
	// 战斗在途必须在这里重查:同 zone 交接由 18 应答触发,离发请求已隔一个往返,玩家可能刚进备战。
	// 反方向已有保护:PrepareBattle 拒绝冻结中的玩家。
	if (tlsEcs.actorRegistry.any_of<InBattleComp>(player))
	{
		return crossZone ? static_cast<uint32_t>(kZoneTravelInBattle)
						 : static_cast<uint32_t>(kEnterSceneFailed);
	}
	// gate 会话必须活着:交接的 EnterScene 要用它路由 / 重定向;断线宽限期内的实体拿旧会话去请求,
	// 会改写离线玩家的 location(与 player_team.cpp HasLiveSession 同一判法)。
	// 例外是服务器发起的同 zone 交接(组队跟随)替离线托管中的角色发:重发改为托管落点(不带 gate、带断开那次登录的身份,
	// PublishAndEnterTravel),scene_manager 放行后直接通知目标节点载入(player-connection-lost-hold.md §4.2)。
	// 跨 zone 没有托管落点(没有 gate 可重定向),仍要活会话。
	const bool hostedTravel = initiator == TravelInitiator::kServer && !crossZone && OfflineHostedIdentity(player).has_value();
	if (!HasLiveGateSession(player, playerId) && !hostedTravel)
	{
		return genericFailTip;
	}
	// scene_manager 必须可达。handoff 标记的 SET 一旦发出就不许解冻(骨架),SET 之后才发现没有 SM 只能按
	// "标记已发出"销毁并踢线(ConcludeHandoffAfterMarkSent)。所以在改任何状态之前先挡住常见情形(请求时 SM
	// 就不在),仍然只回失败 tip;剩下的只有"SM 恰好在 SET 往返那几毫秒里消失"的极窄窗口。
	if (SelectSceneManagerEntity(playerId) == entt::null)
	{
		LOG_WARN << "[ZoneTravel] handoff not started for player " << playerId << ": no SceneManager node reachable";
		return genericFailTip;
	}

	// 先查持久状态是否完整,不让错误实体进入冻结/交接。保存提交点仍会重新检查,
	// 当前预检与提交点之间没有摘持久组件的路径,后面的 kRejected 分支只作提交点复核。
	PlayerAllData discardedProbe;
	if (!MarshalPlayerForSave(player, playerId, discardedProbe))
	{
		LOG_ERROR << "[ZoneTravel] handoff precheck refused for player " << playerId
				  << ": persisted component missing (see the [PlayerSave] line above)";
		return genericFailTip;
	}

    const auto* originalQualification = tlsEcs.actorRegistry.try_get<PlayerOwnerEpochComp>(player);
    const auto originalRecord = originalQualification ? handoff_sql_barrier::ParseFence(originalQualification->handoffFence) : std::nullopt;
    if (!originalRecord || originalRecord->state != handoff_sql_barrier::FenceState::kHeld
        || originalRecord->ownerEpoch != originalQualification->epoch) return genericFailTip;

	// ── 从这里开始改状态 ──
	// 普通换图的在途记录到此为止:它的使命(记住"要去哪")已经转交给交接组件。
	tlsEcs.actorRegistry.remove<PlayerSceneChangeInFlightComp>(player);
	// 交接已提交,永久撤销先前建镜像的自动进场资格;UTC 回拨恢复也不能让旧完成复活。
	tlsEcs.actorRegistry.remove<PlayerMirrorCreateInFlightComp>(player);

	// 逐字段赋值,不用聚合初始化(见 PlayerTravelHandoffComp 的说明)。
	auto &travel = tlsEcs.actorRegistry.emplace<PlayerTravelHandoffComp>(player);
	const auto* originalHolder = tlsEcs.actorRegistry.try_get<PlayerOwnerEpochComp>(player);
    travel.holderFence = originalHolder ? originalHolder->handoffFence : "";
    travel.targetZoneId = targetZoneId;
	travel.sceneId = sceneId;
	travel.sceneConfigId = sceneConfigId;
	travel.serverInitiated = initiator == TravelInitiator::kServer;
	travel.requestedAtMs = 0; // 0 = 等这次存盘落地;BeginTravelHandoff 写标记时才占代际
	// 冻结硬上限 / 晚发窗口从这一刻起算(单调时钟,与下面挂 PlayerFrozenComp 同一刻),之后不改。
	travel.frozenAtSteady = travel_freeze_cap::Clock::now();
	travel.destroyDeferralReported = false;

	// 冻结之前先停步:从冻结起 MovementSystem 不再积分他的位移,速度留着的话旁人按最后一条移动一直外推。
	// 速度不落盘,下面这次存盘的内容不受影响。
	MovementSystem::HaltMotion(player);

	// 先冻结再存盘:冻结之后状态不再变,这次存盘(或快路径判定的"盘上已是同一份")才代表
	// 玩家交接那一刻的最终态。同一玩家只发布最新快照的完成回调(PlayerStoreClient::Submit /
	// OnSaved),所以冻结前还在途的周期存盘不会抢先触发 BeginTravelHandoff。
	// frozenAtMs 另存一份局部值:下面存盘阶段看门狗要用它当代际,不隔着 SavePlayer 去读组件引用。
	const int64_t frozenAtMs = static_cast<int64_t>(TimeSystem::NowMillisecondsUTC());
	auto &frozen = tlsEcs.actorRegistry.emplace<PlayerFrozenComp>(player);
	frozen.frozenAtMs = frozenAtMs;
	frozen.toZoneId = targetZoneId;

	// 成败计数从这里起算(此前的校验拒绝没有改状态,不算一次交接)。各终态在
	// AbortTravelHandoff / 放行销毁 / "退出优先"分支里各记一次,见 travel_handoff_stats。
	travel_handoff_stats::Inc(travel_handoff_stats::Get().started);
	if (crossZone)
	{
		travel_handoff_stats::Inc(travel_handoff_stats::Get().startedCrossZone);
	}
	EnsureTravelHandoffStatsTimer();
	EnsureTravelFreezeCapTimer();

	LOG_INFO << "[ZoneTravel] handoff started for player " << playerId
			 << " target_zone=" << targetZoneId << (crossZone ? " (cross-zone)" : " (same-zone cross-node)")
			 << " scene_id=" << sceneId << " scene_conf_id=" << sceneConfigId
			 << " initiator=" << (initiator == TravelInitiator::kServer ? "server" : "player")
			 << " hosted=" << (hostedTravel && !HasLiveGateSession(player, playerId));

	// 已排队由落地回调接手;只有已确认落盘相等才直接交接。拒绝保存不能借无回调分支写标记。
	// BeginTravelHandoff 内部的失败分支(无 epoch / Redis 断连)走 AbortTravelHandoff:先撤销交接资格,Redis 回 1 才解冻并
	// 回 tip(断连时撤销发不出,保持冻结,由 1s 冻结扫描重放、冻结上限兜底)。这里仍返回"已受理":对调用方而言就是
	// "受理后未成",与异步失败同一种形态。
	auto saveResult = SavePlayerImpl(player, /*allowSkipWhenPersisted=*/true);
	if (saveResult == SaveResult::kRejected)
	{
		AbortTravelHandoff(playerId, "handoff save refused (persisted component missing)");
		return kSuccess;
	}
	// 快路径只比了"上次落地的快照",没看同 key 还有没有在途 / 排队中的存盘 —— 与退出链 M4(HandleExitGameNode)
	// 同一个问题、同一写法。例如一笔更早的、内容不同的周期存盘 X 正在退避重试(PlayerStoreClient 在存盘服务不可用时无限
	// 重试,从不放弃):这时直接写标记,X 之后仍可能以当前 epoch 落地 —— 放行前落地,目标节点读到的就是 X;交接未成
	// 而实体被不存盘销毁时,X 就成了永久状态。改走一次真实存盘:新值排在 X 之后(同 key 排队值永远比在途值新,完成回调
	// 只对最新值发布),只有它落地才回调 HandlePlayerAsyncSaved → BeginTravelHandoff。这保证了"SET 发出 ⇒ Redis ⊇
	// 冻结内存"(骨架 I1),放行路径也跟着受益。此刻 requestedAtMs 仍为 0,不会被 SavePlayerImpl 的
	// "交接已发起不得再写"跳过。
	if (saveResult == SaveResult::kAlreadyPersisted && HasUnsettledPlayerSave(playerId))
	{
		travel_handoff_stats::Inc(travel_handoff_stats::Get().handoffFastpathForced);
		LOG_INFO << "[ZoneTravel] handoff of player " << playerId
				 << " matches its last persisted snapshot but still has an unsettled save; forcing a real save"
				 << " before writing the handoff mark (metric=handoff_fastpath_forced)";
		saveResult = SavePlayerImpl(player, /*allowSkipWhenPersisted=*/false);
		if (saveResult != SaveResult::kQueued)
		{
			// 包括持久组件缺失的拒绝:有未落地的存盘就不许写标记;
			// SET 还没发,解冻是安全的(不变量 I0)。
			LOG_ERROR << "[ZoneTravel] handoff of player " << playerId
					  << " could not force a save while an older save is unsettled; not writing the handoff mark";
			AbortTravelHandoff(playerId, "could not force a save before writing the handoff mark");
			return kSuccess;
		}
	}
	if (saveResult == SaveResult::kQueued)
	{
		// 存盘在途。Redis 断连时这次写会留在重试队列里,落地回调可能很久都不来,而应答看门狗要到
		// EnterScene 发出之后才挂 —— 存盘看门狗是这一段的主兜底;它没能按时触发时(例如 loop 长时间阻塞推迟了 muduo
		// 定时器),存盘晚于 35s 才落地的由晚发闸(set_mark 阶段)拦下不写标记,一直不落地的由 70s 冻结上限的
		// "标记未发出"分支收口:不解冻,等存盘落定之后不存盘销毁(ExpireTravelFreeze,交接资格的撤销没确认不能解冻)。
		ArmTravelSaveWatchdog(playerId, frozenAtMs);
	}
	else if (saveResult == SaveResult::kAlreadyPersisted)
	{
		BeginTravelHandoff(playerId);
	}
	else
	{
		LOG_ERROR << "[ZoneTravel] handoff save did not establish persistence for player " << playerId;
		AbortTravelHandoff(playerId, "handoff save did not establish persistence");
	}
	return kSuccess;
}

void PlayerLifecycleSystem::ArmTravelSaveWatchdog(Guid playerId, int64_t frozenAtMs)
{
	// 只捕获 id + 代际(frozenAtMs:这一段 requestedAtMs 还是 0,分不出是哪一次交接)。不保存 TimerId、不取消。
	// 截止时刻按单调时钟定,muduo 提前唤醒(纵深防御,见 RunAtMonotonic)时由 RunAtMonotonic 按剩余时间重挂。
	// 单测 / 无 loop 的宿主挂不上(RunAtMonotonic 返回 false):同 ArmTravelReplyWatchdog,只靠落地回调与
	// "退出优先"收敛;生产节点另有冻结上限兜底。
	RunAtMonotonic(travel_freeze_cap::Clock::now() + travel_freeze_cap::kSaveBudget, [playerId, frozenAtMs]()
	{
		const auto entity = tlsEcs.GetPlayer(playerId);
		if (!tlsEcs.actorRegistry.valid(entity))
		{
			return;
		}
		const auto *travel = tlsEcs.actorRegistry.try_get<PlayerTravelHandoffComp>(entity);
		const auto *frozen = tlsEcs.actorRegistry.try_get<PlayerFrozenComp>(entity);
		if (travel == nullptr || frozen == nullptr || frozen->frozenAtMs != frozenAtMs || travel->requestedAtMs != 0)
		{
			return; // 已经发起(归应答看门狗管)/ 已结束 / 已是另一次交接
		}
		// requestedAtMs 仍为 0 = 标记没写、EnterScene 没发,不可能被放行,不需要 ResolveTravelOutcome 取证。
		// AbortTravelHandoff 先撤销这次交接的资格(kRevokeFenceLua),Redis 回 1 才解冻(契约见头文件)。那次存盘之后才落地
		// 也无妨:撤销确认之前落地的,BeginTravelHandoff 见交接已在中止就不再发布标记;确认之后实体上已没有交接意图,
		// HandlePlayerAsyncSaved 按普通存盘处理。
		travel_handoff_stats::Inc(travel_handoff_stats::Get().saveWatchdogFired);
		AbortTravelHandoff(playerId, "handoff save did not land in time");
	});
}

bool PlayerLifecycleSystem::IsSceneChangeRequestWithinTtl(uint64_t sentAtMs)
{
	// 与发送侧闸共用同一份 TTL;回拨视为失效,避免旧完成干扰已经放行的新换图。
	const uint64_t nowMs = TimeSystem::NowMillisecondsUTC();
	return nowMs >= sentAtMs && nowMs - sentAtMs < SceneChangeInFlightTtlMs();
}

bool PlayerLifecycleSystem::IsSceneChangeBusy(entt::entity player)
{
	if (!tlsEcs.actorRegistry.valid(player))
	{
		return false;
	}
	if (tlsEcs.actorRegistry.any_of<PlayerFrozenComp, PlayerTravelHandoffComp>(player))
	{
		return true;
	}
	const auto *guid = tlsEcs.actorRegistry.try_get<PlayerGuidComp>(player);
	// 换了客户端的复用正在等认领:认领一成就入场,要按这次路由重新落场景,此刻再换图、建镜像或备战都会与它抢。
	if (guid != nullptr && IsReuseClaimPending(guid->value))
	{
		return true;
	}
	// 该玩家上一次作废的交接还没确认撤销(Redis 不通 / 应答丢失,见 handoff_mark_withdraw.h)。他能回到本节点,说明
	// 入场登记已经原子删掉了那份旧标记(kRegisterFenceLua);这里是登记之上的第二道:撤销没确认之前本节点一律不替他发
	// EnterScene —— 旧标记万一还带着当前 owner_epoch 活着,跨节点落点会凭它免存盘过换手门(回档)。标记 TTL 到期
	// 不算确认,条目也不会因到期或表满被丢掉。
	// 表按 player_id 记,玩家退出后重连回本节点换了实体也照样拦得住。不是 per-tick 路径,平时表为空。
	if (guid != nullptr && tlsHandoffWithdrawQueue.HasPlayer(guid->value))
	{
		// INFO 而非 WARN:Redis 不通期间(撤回确认之前没有时间上限)客户端连点 / 队伍跟随会反复走到这里,而调用方各自
		// 还有一条拒绝日志;故障本身已由 WithdrawMark 的首发 ERROR 与每轮 WARN 汇总报出。
		LOG_INFO << "[ZoneTravel][WithdrawMark] scene change refused for player " << guid->value
				 << ": withdrawal of a stale handoff mark not yet confirmed";
		return true;
	}
	// 时钟回拨与 TTL 过期都放行;镜像完成也用同一判据,不得在放行后回头提示或自动进旧镜像。
	// 镜像 CreateScene 在途(自动进场的 EnterScene 还没发):与普通换图共用这道闸,
	// 见 PlayerMirrorCreateInFlightComp。两者都调 SceneManager,TTL 取同一个值。
	if (const auto *mirror = tlsEcs.actorRegistry.try_get<PlayerMirrorCreateInFlightComp>(player);
		mirror != nullptr && IsSceneChangeRequestWithinTtl(mirror->sentAtMs))
	{
		return true;
	}
	const auto *pending = tlsEcs.actorRegistry.try_get<PlayerSceneChangeInFlightComp>(player);
	return pending != nullptr && IsSceneChangeRequestWithinTtl(pending->sentAtMs);
}

uint64_t PlayerLifecycleSystem::RequestSceneChange(entt::entity player, entt::entity smEntity,
												   ::scene_manager::EnterSceneRequest &req, bool playerRequested)
{
	// 先取号、先登记,再发:应答是异步的,不会在发送返回之前回来,但"等待者记下的号"必须在发出之前就位。
	const uint64_t correlationId = NextEnterSceneCorrelationId();
	if (tlsEcs.actorRegistry.valid(player))
	{
		// 新换图已提交,永久取代旧镜像意图。只靠墙钟 TTL 不够:回拨放行后时钟可能又恢复。
		tlsEcs.actorRegistry.remove<PlayerMirrorCreateInFlightComp>(player);
		// 一次换图请求一次,不是 per-tick 路径,emplace_or_replace 合规(AGENTS §7.5)。
		// replace 语义是有意的:TTL 过期后放行的下一条请求要覆盖上一条的目标与号 —— 上一条的迟到应答因此
		// 对不上号而被丢弃,不会再摘掉这一条的记录。
		// 目标直接取自 req:18 起交接时用的就是真正发出去的那个目标,不会与记下的分叉。
		// scene_conf_id 窄化成 uint32,与 StartTravelHandoff / PlayerTravelHandoffComp.sceneConfigId 同一类型。
		auto &pending = tlsEcs.actorRegistry.emplace_or_replace<PlayerSceneChangeInFlightComp>(player);
		pending.sceneId = req.scene_id();
		pending.sceneConfigId = static_cast<uint32_t>(req.scene_conf_id());
		pending.sentAtMs = TimeSystem::NowMillisecondsUTC();
		pending.playerRequested = playerRequested;
		pending.correlationId = correlationId;
		// 统一盖章(scene-enter-chain-residuals.md §5.2 ④):客户端换图、镜像自动进场、队伍跟随三处调用点都经这里,
		// 它们本身不填代次。带上实体已放行的登录代次,scene_manager 据此做落点会话身份裁决、拒掉旧会话在途的换图(d2)。
		// 调用方已显式填了代次的不覆盖。请求会话与身份组件记的不符、或没有身份组件时为 0(scene_manager 按 legacy 放行,
		// 不降级它已记下的身份)。只读,不懒建组件。
		if (req.login_generation() == 0)
		{
			req.set_login_generation(enter_fence::ActingLoginGeneration(
				tlsEcs.actorRegistry.try_get<PlayerLoginIdentityComp>(player), req.session_id()));
		}
	}
	SendCorrelatedEnterScene(smEntity, req, correlationId);
	return correlationId;
}

void PlayerLifecycleSystem::DispatchEnterSceneReply(Guid playerId, uint64_t requestCorrelationId,
	const ::scene_manager::EnterSceneResponse &resp)
{
	using enter_scene_reply::Route;

	if (playerId == 0)
	{
		// 身份来自发送时捕获的请求。缺少身份是调用方 bug,与旧版 SM 是否回显无关。
		LOG_ERROR << "[EnterSceneReply] reply without captured player_id; ignoring"
				  << " corr=" << requestCorrelationId << " error_code=" << resp.error_code();
		return;
	}
	if ((resp.player_id() != 0 && resp.player_id() != playerId) ||
		(resp.correlation_id() != 0 && resp.correlation_id() != requestCorrelationId))
	{
		// 逐字段核对非 0 回显。身份冲突时不触碰任何等待者,由原有 TTL / 看门狗收敛。
		LOG_ERROR << "[EnterSceneReply] echo mismatch player=" << playerId << " corr=" << requestCorrelationId
				  << " echoed_player=" << resp.player_id() << " echoed_corr=" << resp.correlation_id()
				  << " error_code=" << resp.error_code();
		travel_handoff_stats::Inc(travel_handoff_stats::Get().replyUnmatched);
		EnsureTravelHandoffStatsTimer();
		return;
	}
	if (requestCorrelationId == 0)
	{
		// 兼容旧的直接调用:生产的关联号由闭包捕获、恒非 0,旧版 SM 不回显也走不到这里。
		// 只有单测或绕过统一出口的调用可能传 0,仍保留原来的按 player_id 退路与计数。
		travel_handoff_stats::Inc(travel_handoff_stats::Get().replyUncorrelated);
		EnsureTravelHandoffStatsTimer();
		if (!tlsWarnedUncorrelatedReply)
		{
			tlsWarnedUncorrelatedReply = true;
			LOG_WARN << "[EnterSceneReply] scene_manager did not echo correlation_id;falling back to matching replies by player_id(first seen player="
					 << playerId << ");subsequent replies of this kind only increment reply_uncorrelated without per-reply warnings";
		}
	}

	const auto playerEntity = tlsEcs.GetPlayer(playerId);
	if (!tlsEcs.actorRegistry.valid(playerEntity))
	{
		// 疏散 / 排空改派的应答只会落在这里(改派发出时实体随即销毁):先交待确认表按号认领,认领后只触发核实。
		// 挂在"实体已不在"之后而不是实体查找之前:待确认条目存在期间本节点要么没有该玩家实体,要么条目已在等载入
		// (那时应答本来就该忽略);实体有效时应答照旧进下面的 Classify,不会被按 player_id 吞掉。
		if (ClaimRelocateEnterSceneReply(playerId, requestCorrelationId, resp))
		{
			return;
		}
		// 不认领的:玩家在交接途中退出,或没被跟踪(表满)的改派。
		LOG_INFO << "[ZoneTravel] EnterScene reply for player " << playerId
				 << " but entity is gone (exited during travel); ignoring corr=" << requestCorrelationId
				 << " error_code=" << resp.error_code();
		return;
	}

	const auto *travel = tlsEcs.actorRegistry.try_get<PlayerTravelHandoffComp>(playerEntity);
	const auto *pending = tlsEcs.actorRegistry.try_get<PlayerSceneChangeInFlightComp>(playerEntity);
	const bool handoffInFlight = travel != nullptr;
	const uint64_t handoffTag = handoffInFlight ? travel->enterSceneCorrelationId : 0;
	const bool sceneChangeInFlight = pending != nullptr;
	const uint64_t sceneChangeTag = sceneChangeInFlight ? pending->correlationId : 0;
	const Route route =
		enter_scene_reply::Classify(requestCorrelationId, handoffInFlight, handoffTag, sceneChangeInFlight, sceneChangeTag);

	switch (route)
	{
	case Route::kTravelHandoff:
	case Route::kLegacyTravelHandoff:
		HandleTravelEnterSceneReply(playerEntity, playerId, resp, /*correlated=*/route == Route::kTravelHandoff);
		return;

	case Route::kSceneChange:
	case Route::kLegacySceneChange:
	{
		// 先抄后摘:按值交给处理函数。remove 之后 pending 指针即失效,StartTravelHandoff 也会摘这个组件。
		const PlayerSceneChangeInFlightComp target = *pending;
		tlsEcs.actorRegistry.remove<PlayerSceneChangeInFlightComp>(playerEntity);
		HandleSceneChangeEnterSceneReply(playerEntity, playerId, target, resp);
		return;
	}

	case Route::kSceneChangeDuringHandoff:
		// 按构造不可达:StartTravelHandoff 起交接时摘掉在途换图组件,交接期间 IsSceneChangeBusy 挡住新的普通换图。
		// 出现即说明有路径破坏了这条不变量。丢弃而不是走普通换图分支:那会在交接中给客户端补一条失败 tip,
		// 18 还会试图再起一次交接。
		travel_handoff_stats::Inc(travel_handoff_stats::Get().replyUnmatched);
		EnsureTravelHandoffStatsTimer();
		LOG_ERROR << "[EnterSceneReply] invariant broken: scene-change reply while a handoff is in flight, player="
				  << playerId << " corr=" << requestCorrelationId << " handoff_tag=" << handoffTag
				  << " scene_change_tag=" << sceneChangeTag << " error_code=" << resp.error_code()
				  << " has_redirect=" << resp.has_redirect() << "; dropping";
		return;

	case Route::kUnmatched:
		// 不是任何等待者的应答(上一代交接 / 被顶替的请求 / 过了 TTL 才到的,或交接的 EnterScene 还没发)。
		// 外来的 redirect 也只记录、不销毁:scene_manager 若真凭本代标记放行了它,本代自己的请求会被拒,
		// 由 ResolveTravelOutcome 按 epoch 收敛。
		if (enter_scene_reply::IsSuspiciousUnmatched(route, handoffInFlight, resp.error_code() != 0,
													 resp.has_redirect()))
		{
			travel_handoff_stats::Inc(travel_handoff_stats::Get().replyUnmatched);
			EnsureTravelHandoffStatsTimer();
			LOG_INFO << "[EnterSceneReply] dropped unmatched reply player=" << playerId << " corr=" << requestCorrelationId
					 << " route=" << enter_scene_reply::RouteName(route) << " handoff_tag=" << handoffTag
					 << " scene_change_tag=" << sceneChangeTag << " error_code=" << resp.error_code()
					 << " has_redirect=" << resp.has_redirect();
		}
		else
		{
			// 路由先到(EnterScene 3.1 已摘在途组件)之后才到、又撞上新一条换图的纯成功迟到应答:常态,不计数。
			LOG_DEBUG << "[EnterSceneReply] late success reply for an older request, player=" << playerId
					  << " corr=" << requestCorrelationId << " scene_change_tag=" << sceneChangeTag << "; ignoring";
		}
		return;

	case Route::kNoWaiter:
	case Route::kCount:
		break;
	}
	// kNoWaiter:未跟踪(表满)的改派、退出后重建的实体、路由已先落地(EnterScene 3.1 已摘)的成功应答,或看门狗已先
	// 核实过的迟到应答。没有事可做。(kCount 不会由 Classify 返回,一并落到这里。)
	LOG_DEBUG << "[ZoneTravel] EnterScene reply for player " << playerId
			  << " without an in-flight handoff or scene change; ignoring corr=" << requestCorrelationId
			  << " route=" << enter_scene_reply::RouteName(route) << " error_code=" << resp.error_code()
			  << " has_redirect=" << resp.has_redirect();
}

void PlayerLifecycleSystem::DispatchEnterSceneTransportFailure(Guid playerId, uint64_t requestCorrelationId,
															   const std::string &reason)
{
	using enter_scene_reply::Route;

	if (requestCorrelationId == 0)
	{
		// 本进程的 EnterScene 全经 SendCorrelatedEnterScene 发出、号恒非 0。号为 0 只能是有发送点绕过了统一出口:
		// 不退回按 player_id 对 —— 那会把"吃掉别的请求"的串号带回来。交给各等待者自己的兜底(TTL / 看门狗)。
		LOG_ERROR << "[EnterSceneReply] EnterScene transport failure without correlation_id for player " << playerId
				  << " (a send bypassed SendCorrelatedEnterScene); ignoring (" << reason << ")";
		return;
	}

	const auto playerEntity = tlsEcs.GetPlayer(playerId);
	if (!tlsEcs.actorRegistry.valid(playerEntity))
	{
		// 先交待确认表按号认领(疏散 / 排空发的 EnterScene,发完实体就销毁了):认领后当作结果未知,等到 settle 才核实。
		// 不认领的是途中退出的玩家,或没被跟踪(表满)的改派。
		if (ClaimRelocateTransportFailure(playerId, requestCorrelationId, reason))
		{
			return;
		}
		LOG_INFO << "[EnterSceneReply] EnterScene transport failure for player " << playerId
				 << " but entity is gone; ignoring corr=" << requestCorrelationId << " (" << reason << ")";
		return;
	}

	const auto *travel = tlsEcs.actorRegistry.try_get<PlayerTravelHandoffComp>(playerEntity);
	const auto *pending = tlsEcs.actorRegistry.try_get<PlayerSceneChangeInFlightComp>(playerEntity);
	const bool handoffInFlight = travel != nullptr;
	const uint64_t handoffTag = handoffInFlight ? travel->enterSceneCorrelationId : 0;
	const bool sceneChangeInFlight = pending != nullptr;
	const uint64_t sceneChangeTag = sceneChangeInFlight ? pending->correlationId : 0;
	const Route route =
		enter_scene_reply::Classify(requestCorrelationId, handoffInFlight, handoffTag, sceneChangeInFlight, sceneChangeTag);

	switch (route)
	{
	case Route::kTravelHandoff:
	case Route::kLegacyTravelHandoff:
		// 结果未知,不是"被拒":scene_manager 可能已铸造 epoch、正走 Kafka 路由 / 回滚窗口。不当失败证据去解冻
		// (已被放行时解冻并带新 epoch 存盘 = 回档),也不提前核实(读到窗口中间的 epoch,见 travel_freeze_cap.h
		// kReplyBudget 的下限约束)。去留照旧由应答看门狗 / 冻结上限按 owner_epoch 裁决。
		LOG_WARN << "[ZoneTravel] handoff EnterScene transport failure for player " << playerId
				 << " corr=" << requestCorrelationId << " (" << reason
				 << "); outcome unknown, leaving the verdict to the reply watchdog / freeze cap";
		return;

	case Route::kSceneChange:
	case Route::kLegacySceneChange:
	{
		// 先抄后摘:与 DispatchEnterSceneReply 同一纪律。槽位释放后玩家可以重试。
		const PlayerSceneChangeInFlightComp target = *pending;
		tlsEcs.actorRegistry.remove<PlayerSceneChangeInFlightComp>(playerEntity);
		if (!target.playerRequested)
		{
			// 队伍跟随:玩家没在等,只记日志(team-system.md DV-6;组队线约定)。
			LOG_INFO << "[ZoneTravel] team-follow EnterScene transport failure for player " << playerId
					 << " scene_id=" << target.sceneId << " corr=" << requestCorrelationId << " (" << reason
					 << "); player stays in the current scene";
			return;
		}
		// 回专用码 kEnterSceneServerBusy(「服务器繁忙,请稍后再试」)而不是 kEnterSceneFailed:传输失败时
		// scene_manager 可能已执行、路由事件随后到达,断言"换图失败"会出现先报失败后被搬走;不回任何提示则
		// 客户端一直等一个不会来的 EnterSceneS2C(EnterSceneC2S 的同步应答早已返回"已受理")。客户端收到任意
		// tip 即结束同区换图的等待并按码显示文案(mmorpg-client GameClient.DescribeTravelTip);本码**不**属于
		// 客户端 IsTravelFailureTip 认的"确定没成",所以不会被当成传送失败证据。取舍见设计文档 §5 #2。
		LOG_WARN << "[ZoneTravel] EnterScene transport failure for player " << playerId
				 << " scene_id=" << target.sceneId << " scene_conf_id=" << target.sceneConfigId
				 << " corr=" << requestCorrelationId << " (" << reason << "); notifying the client";
		PlayerTipSystem::SendToPlayer(playerEntity, kEnterSceneServerBusy, {});
		return;
	}

	case Route::kSceneChangeDuringHandoff:
		// 按构造不可达(见 DispatchEnterSceneReply 同一分支)。丢弃:走普通换图分支会在交接中给客户端补一条 tip。
		LOG_ERROR << "[EnterSceneReply] invariant broken: scene-change transport failure while a handoff is in flight,"
				  << " player=" << playerId << " corr=" << requestCorrelationId << " handoff_tag=" << handoffTag
				  << " scene_change_tag=" << sceneChangeTag << " (" << reason << "); dropping";
		return;

	case Route::kUnmatched:
		// 被顶替的请求(过了 TTL 又发了一条)或上一代交接的请求:不是当前等待者的,不动它。
		LOG_INFO << "[EnterSceneReply] transport failure of a superseded EnterScene for player " << playerId
				 << " corr=" << requestCorrelationId << " handoff_tag=" << handoffTag << " scene_change_tag=" << sceneChangeTag
				 << " (" << reason << "); ignoring";
		return;

	case Route::kNoWaiter:
	case Route::kCount:
		break;
	}
	// kNoWaiter:路由已先落地(EnterScene 3.1 已摘在途组件)之后才到的失败,或没有等待者的发送。
	LOG_INFO << "[EnterSceneReply] EnterScene transport failure for player " << playerId
			 << " without an in-flight handoff or scene change; ignoring corr=" << requestCorrelationId << " route="
			 << enter_scene_reply::RouteName(route) << " (" << reason << ")";
}

bool PlayerLifecycleSystem::IsHandoffRequested(entt::entity player)
{
	if (!tlsEcs.actorRegistry.valid(player))
	{
		return false;
	}
	const auto *travel = tlsEcs.actorRegistry.try_get<PlayerTravelHandoffComp>(player);
	return travel != nullptr && travel->requestedAtMs != 0;
}

void PlayerLifecycleSystem::HandleReleaseFromSceneManager(Guid playerId, uint64_t expectedOwnerEpoch, uint64_t targetSceneId,
														  const std::string &targetNodeId)
{
	// ReleasePlayer 归属栅栏(docs/design/scene-enter-chain-residuals.md §4)。从 scene_node_service.cpp 的 HandleReleasePlayer
	// 守护段搬进库里,判定抽成纯函数 release_fence::Decide。查到实体之后、任何副作用之前先判完;被忽略的请求不碰会话、
	// 待入场上下文、改派票据、待确认条目与退出意图,也不做 MergeExitCause 或超限重踢(所以忽略分支不能交给 HandleExitGameNode
	// 去"合并原因")。
	const auto playerIt = tlsEcs.playerList.find(playerId);
	if (playerIt == tlsEcs.playerList.end())
	{
		// 成功交接后源实体通常已销毁,释放到达时就落在这里:幂等返回。
		release_fence_stats::Inc(release_fence_stats::Get().notFound);
		LOG_DEBUG << "[ReleaseFence] ReleasePlayer: player " << playerId << " not on this node, idempotent OK"
				  << " (target scene " << targetSceneId << " on node " << targetNodeId << ")";
		return;
	}
	const entt::entity player = playerIt->second;
	if (!tlsEcs.actorRegistry.valid(player))
	{
		// playerList 里留着陈旧句柄(不该发生)。改动前这里会走进 HandleExitGameNode 打同样的 ERROR 后返回,结局不变。
		release_fence_stats::Inc(release_fence_stats::Get().notFound);
		LOG_ERROR << "[ReleaseFence] ReleasePlayer: player " << playerId
				  << " has a stale entity handle in playerList; nothing to release";
		return;
	}

	// 判定表第 1 行(现有守卫,语义不变):归属交接已发起(handoff 标记已写、EnterScene 已发)的实体不走退出。
	// 它的去留只由 EnterScene 应答与看门狗裁决(ResolveTravelOutcome):放行了会销毁实体,没放行(或被回滚到本节点)会解冻,
	// 两头都不需要这条通知。盘上已是最新状态,不存在"不退出就丢存盘"的问题。
	// **不要**在这里调 ResolveTravelOutcome:它的原子取证会删掉本次交接这一族 handoff 标记。新版 scene_manager 只在本次
	// EnterScene 提交(路由 broker ACK,或无 GateId 时落点成功)之后才派发释放,但滚动升级窗口里旧版 scene_manager 仍是
	// 先派发、后落点,释放可能早于铸造 Lua 到达 —— 在这里取证等于源端自己把即将发生的放行撤回。
	// 已知副作用(预期现象,压测时别当 bug 追):交接被放行到别的节点、而 EnterScene 应答又丢了(scene_manager 在路由 ACK
	// 之后重启 / 断连:传输失败对交接只记日志、不当证据)时,源实体要等 30s 应答看门狗才销毁(日志
	// "travel_granted_without_reply"),这段时间以冻结态留在源场景的 AOI 内。数据安全:交接发起后本实体不再存盘,
	// 玩家再被派回本节点时 DiscardStaleHandoffEntity 会先销毁它再重载。
	// **也不要**改成"收到 ReleasePlayer 后读一次 Redis 的 owner_epoch、变了就销毁"来缩短它:违反 CZ-3(节点不自己读 Redis
	// 取 epoch),而且旧版 scene_manager 先铸造、后推路由,路由失败会把 epoch 单调回滚到本节点(E+1 → E+2),探测落在这段
	// 窗口里会读到一个随后本该被回滚的新 epoch。应答路径没有这个竞态。
	const bool handoffRequested = IsHandoffRequested(player);

	// 判定表第 2–6 行:按期望 owner_epoch 比对。期望值是 scene_manager 本次落点 CAS 用过的观察值,源实体缓存必须恰好是
	// 那一代才允许退出这种破坏性动作。这一比对收掉了原先登记的残余"采纳后迟到的 ReleasePlayer":B5 采纳 E+2 解冻之后
	// 迟到的释放(期望 E)、回流后新载入实体(缓存 E+2)收到的旧释放,都判 skip_stale_release。前提是 B5(kRolledBackToSelf)
	// 采纳"先抬 epoch、后摘交接组件",两步在 ResumeTravelAfterRevocation 恢复脚本回 1 的同一次回调里同步完成(那里有注释钉住)。
	// 只读本地缓存(CZ-3,不读 Redis、不采纳 epoch);组件缺失按 0。try_get,不懒建。
	uint64_t cachedOwnerEpoch = 0;
	if (const auto *epochComp = tlsEcs.actorRegistry.try_get<PlayerOwnerEpochComp>(player))
	{
		cachedOwnerEpoch = epochComp->epoch;
	}
	const release_fence::Verdict verdict = release_fence::Decide(expectedOwnerEpoch, cachedOwnerEpoch, handoffRequested);
	release_fence_stats::IncVerdict(verdict);

	switch (verdict)
	{
	case release_fence::Verdict::kSkipHandoffInFlight:
		LOG_INFO << "[ReleaseFence] ReleasePlayer: player " << playerId
				 << " has an ownership handoff in flight; leaving the outcome to the EnterScene reply / watchdog"
				 << " (expected_owner_epoch=" << expectedOwnerEpoch << " cached_owner_epoch=" << cachedOwnerEpoch
				 << " target scene " << targetSceneId << " on node " << targetNodeId
				 << "; if the reply is lost the frozen source entity lingers until the reply watchdog fires)";
		return;
	case release_fence::Verdict::kSkipStaleRelease:
	case release_fence::Verdict::kSkipAheadOfHolder:
		LOG_WARN << "[ReleaseFence] ReleasePlayer ignored: player=" << playerId
				 << " verdict=" << release_fence::VerdictName(verdict) << " expected_owner_epoch=" << expectedOwnerEpoch
				 << " cached_owner_epoch=" << cachedOwnerEpoch << " target_scene=" << targetSceneId
				 << " target_node=" << targetNodeId << "; the entity keeps running on this node";
		return;
	case release_fence::Verdict::kReleaseCacheUnknown:
		LOG_WARN << "[ReleaseFence] ReleasePlayer: player=" << playerId
				 << " has no cached owner_epoch; releasing as before (verdict=" << release_fence::VerdictName(verdict)
				 << " expected_owner_epoch=" << expectedOwnerEpoch << " target_scene=" << targetSceneId
				 << " target_node=" << targetNodeId << ")";
		break;
	default:
		break;
	}
	if (!release_fence::Releases(verdict))
	{
		// 越界值(Decide 产不出;防御写法):退出是破坏性动作,按不释放处理。
		LOG_ERROR << "[ReleaseFence] ReleasePlayer: player=" << playerId << " unexpected verdict="
				  << static_cast<uint32_t>(verdict) << "; not releasing";
		return;
	}

	LOG_INFO << "[ReleaseFence] ReleasePlayer: releasing player " << playerId << " moving to scene " << targetSceneId
			 << " on node " << targetNodeId << " (verdict=" << release_fence::VerdictName(verdict)
			 << " expected_owner_epoch=" << expectedOwnerEpoch << " cached_owner_epoch=" << cachedOwnerEpoch << ")";
	HandleExitGameNode(player, ExitCause::kReleasedByTransfer);
}

void PlayerLifecycleSystem::HandleSessionEndedRelease(Guid playerId, uint64_t expectedOwnerEpoch, SessionId coveredSessionId,
													  uint64_t coveredLoginGeneration, bool keepHeld)
{
	// 会话结束释放(docs/design/location-release-binding.md §3.3)。scene_manager 的 LeaveScene 拿不到"持有者已释放"证据
	// (当前代 handoff 标记 / 持有节点已死)时才发:location 还指向本节点,玩家的登录会话却已结束(登出 / 断线租约到期 / gate 消失)。
	// 不释放的话 location 删不掉;以前是直接删,下一次进场按首次落点铸造新 epoch,本节点之后的存盘被拒、实体被当废黜销毁(回档)。
	release_fence_stats::Inc(release_fence_stats::Get().sessionEnded);

	const auto playerIt = tlsEcs.playerList.find(playerId);
	if (playerIt != tlsEcs.playerList.end() && tlsEcs.actorRegistry.valid(playerIt->second))
	{
		if (keepHeld)
		{
			// 托管归位撞门(player-connection-lost-hold.md §4.5):归位只把没有节点持有的托管角色放回世界。本节点有他的实体
			// (托管着、改派途中,或在场心跳只是没写上),原样留着;归位请求照回 18,下一次归位前心跳多半已恢复。零副作用。
			release_fence_stats::Inc(release_fence_stats::Get().sessionEndedKeptHeld);
			LOG_INFO << "[ReleaseFence] session-ended release with keep_held: player " << playerId
					 << " is held by this node; leaving the entity untouched (expected_owner_epoch=" << expectedOwnerEpoch
					 << " covered_login=" << coveredSessionId << "/" << coveredLoginGeneration << ")";
			return;
		}
		const entt::entity player = playerIt->second;
		// 本节点持有:与交接释放同一套判定(交接在途先于一切比较;缓存与期望严格相等才退出)。只读本地缓存,try_get,不懒建。
		const bool handoffRequested = IsHandoffRequested(player);
		uint64_t cachedOwnerEpoch = 0;
		if (const auto *epochComp = tlsEcs.actorRegistry.try_get<PlayerOwnerEpochComp>(player))
		{
			cachedOwnerEpoch = epochComp->epoch;
		}
		const release_fence::Verdict verdict = release_fence::Decide(expectedOwnerEpoch, cachedOwnerEpoch, handoffRequested);
		release_fence_stats::IncVerdict(verdict);
		if (!release_fence::Releases(verdict))
		{
			// 交接在途:去留由 EnterScene 应答与看门狗裁决,交接的 EnterScene 会改写 location。
			// 缓存与期望不等:实体已在更新的一代(location 随后会被那一代改写),或落后于 location(已被废黜的僵尸,写不进任何东西;
			// 拿不到证据时由 scene_manager 的等待上限兜底,设计 §6 残余 4)。都不动实体。
			LOG_WARN << "[ReleaseFence] session-ended release ignored: player=" << playerId
					 << " verdict=" << release_fence::VerdictName(verdict) << " expected_owner_epoch=" << expectedOwnerEpoch
					 << " cached_owner_epoch=" << cachedOwnerEpoch << "; the entity keeps running on this node";
			return;
		}
		// 归属代际放行之后再比登录身份(docs/design/location-release-binding.md §13):同物理节点重登不铸造 owner_epoch,
		// 同一个 E 下实体可能已被一次更新的登录复用。比的是实体已放行的最高登录身份(PlayerLoginIdentityComp,EnterScene
		// 第 1 步 / UpdateSessionDetail 写入,代次只升不降);组件缺失按代次 0(证明不了它更新,按现行为退出)。只读,try_get。
		SessionId entitySessionId = kInvalidSessionId;
		uint64_t entityLoginGeneration = 0;
		if (const auto *loginIdentity = tlsEcs.actorRegistry.try_get<PlayerLoginIdentityComp>(player))
		{
			entitySessionId = loginIdentity->sessionId;
			entityLoginGeneration = loginIdentity->loginGeneration;
		}
		const release_fence::SessionEndedBinding binding = release_fence::DecideSessionEndedBinding(
			entitySessionId, entityLoginGeneration, coveredSessionId, coveredLoginGeneration);
		release_fence_stats::IncBindingDecision(binding);
		if (!release_fence::BindingReleases(binding))
		{
			// 实体已绑上更新的登录:这是一条迟到的释放(登录撞门的同步请求超时后才执行 / LeaveScene 的后台派发晚于新登录),
			// 退出它就是把在线的新会话按断线踢下线。同代异会话违反 G2,分不清哪一份该退,同样不动。零副作用:不碰会话、
			// 退出意图与标记。那次更新的登录结束时,它自己的清理会再发一条覆盖它的释放(§13.4 (d));同代冲突拿不到证据时
			// 由 scene_manager 的等待上限兜底(§3.6)。
			LOG_WARN << "[ReleaseFence] session-ended release ignored: player=" << playerId
					 << " binding=" << release_fence::SessionEndedBindingName(binding)
					 << " entity_login=" << entitySessionId << "/" << entityLoginGeneration
					 << " covered_login=" << coveredSessionId << "/" << coveredLoginGeneration
					 << " expected_owner_epoch=" << expectedOwnerEpoch << " cached_owner_epoch=" << cachedOwnerEpoch
					 << "; the entity is bound to a newer (or conflicting) login and keeps running on this node";
			return;
		}
		// 会话已死,按客户端断线退出:kClientDisconnect 在 A1′ 的可写集合里(存盘落地后写断线释放标记),并作废疏散票据
		// (给死会话改派没有意义)。已在退出中时 HandleExitGameNode 只按 MergeExitCause 合并,原因保持第一次的。
		LOG_INFO << "[ReleaseFence] session-ended release: exiting player " << playerId
				 << " as client disconnect (verdict=" << release_fence::VerdictName(verdict)
				 << " binding=" << release_fence::SessionEndedBindingName(binding)
				 << " expected_owner_epoch=" << expectedOwnerEpoch << " cached_owner_epoch=" << cachedOwnerEpoch
				 << " entity_login=" << entitySessionId << "/" << entityLoginGeneration
				 << " covered_login=" << coveredSessionId << "/" << coveredLoginGeneration << ")";
		HandleExitGameNode(player, ExitCause::kClientDisconnect);
		return;
	}

	// 本节点没有可用实体:看是不是"完全不持有"。playerList 里留着无效句柄也算持有(表不一致,不发证);在途载入、改派待确认条目、
	// 在途的入场登记与未落地的存盘由各自的流程收尾(载入建出实体就是持有者;载入放弃不补写标记(M7 2026-12-07 退役),
	// scene_manager 下一次请释放时本节点已完全不持有,按下面的会话结束凭证收口;改派由待确认表兜底补写)。
	const auto decision =
		release_fence::DecideSessionEndedCredential(CollectSessionEndedFacts(playerId, expectedOwnerEpoch));
	release_fence_stats::IncCredentialDecision(decision);
	if (decision != release_fence::SessionEndedCredential::kWrite)
	{
		LOG_INFO << "[ReleaseFence] session-ended release: player " << playerId
				 << " is not held by this node; not writing a credential mark (reason="
				 << release_fence::SessionEndedCredentialName(decision) << " expected_owner_epoch=" << expectedOwnerEpoch
				 << ")";
		return;
	}
	// 标记写只能消费 handoff_fence 原件的 CAS(r2-lc#2,2026-10-23)。本节点完全不持有,手里没有缓存的原 H:
	// 先读现任原件,回调里确认它是本进程实例在期望 E 下的资格、且本节点仍完全不持有,才以它为原件写凭证
	// (SendSessionEndedCredential;不按读到的 owner_epoch 现造资格)。
	LOG_INFO << "[ReleaseFence] session-ended release: player " << playerId
			 << " is not held by this node; reading the holder qualification for a credential mark (expected_owner_epoch="
			 << expectedOwnerEpoch << ")";
	SendSessionEndedCredential(playerId, expectedOwnerEpoch);
}

bool PlayerLifecycleSystem::DiscardStaleHandoffEntity(entt::entity player, uint64_t incomingOwnerEpoch)
{
	// 0 = 上游没填 epoch(旧版 gate / scene_manager),无从比较,保持原有的"复用实体"行为。
	if (incomingOwnerEpoch == 0 || !IsHandoffRequested(player))
	{
		return false;
	}
	uint64_t cachedEpoch = 0;
	if (const auto *epochComp = tlsEcs.actorRegistry.try_get<PlayerOwnerEpochComp>(player))
	{
		cachedEpoch = epochComp->epoch;
	}
	if (incomingOwnerEpoch <= cachedEpoch)
	{
		// 相等 = 同 zone 重发后落回了本节点(同物理节点不铸造 epoch),本实体就是合法持有者,照常复用;
		//        EnterScene 3.2 步放进场景后立刻走 ResolveTravelOutcome 核实并静默解冻,不等应答
		//        (应答可能丢),随后到达的成功应答是 no-op;
		// 更小 = 乱序到达的旧路由,EnterScene 自己会按 max 忽略。
		return false;
	}
	const auto *guid = tlsEcs.actorRegistry.try_get<PlayerGuidComp>(player);
	if (guid == nullptr)
	{
		return false;
	}
	const Guid playerId = guid->value;
	// epoch 比缓存的新 = 我发起的那次交接其实已被放行(应答丢了、看门狗还没到期),玩家在别处
	// 玩过之后又被派回本节点。盘上是他在别处的最新状态,本实体是交接那一刻的旧状态。
	// 更新的一代也可能不是"别处玩过":scene_manager 推路由失败后把归属单调回滚到本节点(epoch E → E+2,
	// location 按原字节指回本节点、带本次回执),本节点还没取证采纳,同落点重连的路由就带着 E+2 先到了(判定表 B11)。
	// 这时同样销毁重载:交接发起后本实体不再写盘,Redis 包含冻结内存(骨架 I1),重载零损失;随后到达的取证回调
	// 按代际找不到这一次交接(重载出的新实体没有交接组件)而 no-op。
	LOG_WARN << "[ZoneTravel] re-entry with newer owner_epoch " << incomingOwnerEpoch << " (cached " << cachedEpoch
			 << ") hit a stale in-handoff entity for player " << playerId
			 << "; discarding it so the player is reloaded from storage";
	// 这也是一次"放行了但应答没到"的终态,只是先于看门狗由再入路由发现。
	travel_handoff_stats::Inc(travel_handoff_stats::Get().grantedWithoutReply);
	ObserveTravelHandoffEnded(player, travel_handoff_stats::Get().granted);
	DestroyDeposedPlayer(playerId, "handoff_superseded_by_reentry");
	return true;
}

bool PlayerLifecycleSystem::DiscardDeposedEntityOnReentry(entt::entity player, uint64_t incomingOwnerEpoch)
{
	// 不限定"退出中"(复审 ownership-minor):不带 UnregisterPlayer 的活僵尸同样会被复用成真身 —— 意图缺失分支
	// 摘掉 UnregisterPlayer 后保留的实体(M9),或 gate 崩溃没代发 ExitGame 的实体。它们内存不再变化,周期存盘
	// 一直走快路径不写盘,永远不会被 CAS 拒掉而自行销毁。交接已发起的实体由 DiscardStaleHandoffEntity 先处理。
	if (!tlsEcs.actorRegistry.valid(player))
	{
		return false;
	}
	uint64_t cachedEpoch = 0;
	if (const auto *epochComp = tlsEcs.actorRegistry.try_get<PlayerOwnerEpochComp>(player))
	{
		cachedEpoch = epochComp->epoch;
	}
	if (!player_exit::IsDeposedOnReentry(cachedEpoch, incomingOwnerEpoch))
	{
		// 恰好 +1(落回本节点这一次自己铸的)/ 不新 / 上游未填或缓存为 0(未知):照常复用,
		// 退出中的由 EnterScene 第 0 步取消退出(判据推导见 player_exit::IsDeposedOnReentry)。
		return false;
	}
	const auto *guid = tlsEcs.actorRegistry.try_get<PlayerGuidComp>(player);
	if (guid == nullptr)
	{
		return false;
	}
	const Guid playerId = guid->value;
	const bool exiting = tlsEcs.actorRegistry.any_of<UnregisterPlayer>(player);
	// 退出中:这个退出曾被保留到租约之后(重存超限 / 存盘失败重试中);活实体:本节点上留着没退出的僵尸。
	// 两者都是期间 location 被删、玩家在别的节点玩过又被派回本节点。盘上是别处的最新状态,本实体是旧状态:
	// 复用它 = 旧内存成真身,下一次带新 epoch 的存盘覆盖别处的进度(§12.6.1(d) 回档)。它自己带旧 epoch 的
	// 在途 / 之后的写本来就会被 CAS 拒,丢弃不会丢掉任何本可以落盘的改动。
	LOG_WARN << "HandleReentry: player " << playerId << " re-entered with owner_epoch " << incomingOwnerEpoch
			 << " while a stale " << (exiting ? "exiting" : "live") << " entity (cached " << cachedEpoch
			 << ") was still retained; discarding it so the player is reloaded from storage"
			 << " (metric=exit_deposed_on_reentry)";
	exit_persist_stats::Inc(exit_persist_stats::Get().deposedOnReentry);
	DestroyDeposedPlayer(playerId, exiting ? "exit_superseded_by_reentry" : "live_superseded_by_reentry");
	// 上面说的「带旧 epoch 会被拒」不包括压着等认领的那一笔(换了客户端的复用等认领期间又来了这条更新的路由):它要等认领成功才发,
	// 带的是认领的新代次,会把别处的进度盖掉。实体按旧状态丢弃,它跟着作废。
	PlayerStore().DropSaveHeldForClaim(playerId);
	return true;
}

struct PlayerLifecycleSystem::TravelMarkAttempt
{
	Guid playerId;
	entt::entity player;
	uint64_t ownerEpoch;
	uint64_t requestedAtMs;
	travel_freeze_cap::Clock::time_point frozenAt;
	std::string holderFence;
	std::string publishedFence;
};

void PlayerLifecycleSystem::BeginTravelHandoff(Guid playerId)
{
	const auto playerEntity = tlsEcs.GetPlayer(playerId);
	if (!tlsEcs.actorRegistry.valid(playerEntity))
	{
		return;
	}
	auto *travel = tlsEcs.actorRegistry.try_get<PlayerTravelHandoffComp>(playerEntity);
	if (travel == nullptr)
	{
		return;
	}
	if (travel->requestedAtMs != 0)
	{
		// 已发起(如周期存盘与退出存盘的两次回调都到了这里):不重复写标记、不重复请求。
		return;
	}
	if (!travel->cancelFence.empty())
	{
		// 已在中止(存盘看门狗、拒存等固定了撤销候选):只等撤销确认后解冻,迟到的存盘不再发布标记。撤销已落地而回包丢了时,
		// 发布的 CAS 撞上的是自己的撤销候选、回 -2,会把本可原地解冻的玩家当成被废黜销毁
		// (cross-zone-scene-travel.md「2026-12-22 已在中止的交接不再发布标记」)。
		return;
	}

	// 晚发闸(set_mark 阶段):冻结已超过 travel_freeze_cap::kDispatchWindow(35s)就不再写标记。此刻 SET 还没发出,
	// 不可能已被放行(不变量 I0),解冻安全。这一步保证之后发出的 SET / EnterScene 都来得及在冻结上限(70s)之前被
	// 应答看门狗 + 一次核实收敛。存盘看门狗(30s ≤ 35s)正常会先到并解冻,这里是纵深防御:只在它没能按时触发
	// (loop 长时间阻塞把 muduo 定时器推迟了等)时才会生效。排在 epoch 检查之前:窗口已关时不论别的条件如何都不写。
	{
		const auto now = travel_freeze_cap::Clock::now();
		const auto frozenFor = ElapsedSinceFreeze(*travel, playerId, now);
		if (!travel_freeze_cap::IsDispatchWindowOpen(frozenFor))
		{
			travel_handoff_stats::Inc(travel_handoff_stats::Get().dispatchWindowClosed);
			LOG_WARN << "[ZoneTravel][DispatchWindow] player=" << playerId << " stage=set_mark frozen_ms="
					 << std::chrono::duration_cast<std::chrono::milliseconds>(frozenFor).count()
					 << ": handoff save landed too late to verify ownership before the freeze cap; not writing the mark";
			AbortTravelHandoff(playerId, "handoff dispatch window closed before the mark was sent");
			return;
		}
	}

	uint64_t ownerEpoch = 0;
	if (const auto *epochComp = tlsEcs.actorRegistry.try_get<PlayerOwnerEpochComp>(playerEntity))
	{
		ownerEpoch = epochComp->epoch;
	}
	if (ownerEpoch == 0)
	{
		// 没有 epoch 就过不了 CZ-4 ② 那道门(scene_manager 要求 handoff.epoch == 当前 owner_epoch),请求出去也只会被拒。
		// 按构造不可达:角色登记拒掉 owner_epoch 为 0 的路由。
		AbortTravelHandoff(playerId, "owner_epoch unknown (0), which role admission should have refused");
		return;
	}

	if (!tlsPlayerRedis.connected())
	{
		// 标记写不进去就等于没落盘凭证,fail-closed:不发 EnterScene,让玩家留在本节点重试。
		AbortTravelHandoff(playerId, "zone redis not connected");
		return;
	}

	const uint64_t nowMs = TimeSystem::NowMillisecondsUTC();
	if (nowMs == 0)
	{
		AbortTravelHandoff(playerId, "handoff request timestamp is zero");
		return;
	}
	if (!SceneTaskScope::IsDurableAccepting())
	{
		LOG_WARN << "[ZoneTravel] handoff mark was not submitted for player " << playerId << ": durable tasks closed";
		return;
	}

	// 先占住代际再发命令:回调与看门狗都拿它判断"还是不是这一次传送"。
	if (travel->publishedFence.empty()) {
        const auto published = handoff_sql_barrier::RotateFence(travel->holderFence, handoff_sql_barrier::FenceState::kFrozen);
        if (!published) { AbortTravelHandoff(playerId, "handoff original holder missing"); return; }
        travel->publishedFence = *published;
    }
	if (!SceneTaskScope::TryStartDurable(PublishAndEnterTravel({
			playerId, playerEntity, ownerEpoch, nowMs, travel->frozenAtSteady, travel->holderFence, travel->publishedFence}), "TravelHandoff"))
	{
		LOG_WARN << "[ZoneTravel] handoff mark was not submitted for player " << playerId << ": durable tasks closed";
	}
}

loop_async::Task<void> PlayerLifecycleSystem::PublishAndEnterTravel(TravelMarkAttempt attempt)
{
	auto& loop = *muduo::net::EventLoop::getEventLoopOfCurrentThread();
	const auto playerId = attempt.playerId;
	const auto nowMs = attempt.requestedAtMs;
	const auto frozenAt = attempt.frozenAt;
	auto currentAttempt = [&]() -> PlayerTravelHandoffComp*
	{
		const auto entity = tlsEcs.GetPlayer(playerId);
		auto* current = entity == attempt.player ? tlsEcs.actorRegistry.try_get<PlayerTravelHandoffComp>(entity) : nullptr;
		if (current == nullptr || current->requestedAtMs != nowMs || current->frozenAtSteady != frozenAt ||
			current->holderFence != attempt.holderFence || current->cancellationPending)
			return nullptr;
		return current;
	};

	// 发出前占住本次代次。应答与冻结看门狗都靠它认领。
	tlsEcs.actorRegistry.get<PlayerTravelHandoffComp>(attempt.player).requestedAtMs = nowMs;
	struct MarkReply
	{
		bool accepted = false;
		exit_release_mark::ReplyShape shape = exit_release_mark::ReplyShape::kNone;
		int64_t integer = 0;
		std::string error;
	};
	const auto reply = co_await loop_async::AwaitCallback<MarkReply>(loop,
		[&](auto done)
		{
			const auto key = player_ownership::HandoffRedisKey(playerId);
			const auto value = player_ownership::HandoffRedisValue(attempt.ownerEpoch, nowMs);
			const auto ownerKey = player_ownership::OwnerEpochRedisKey(playerId);
			const auto handoffFenceKey = player_ownership::HandoffFenceRedisKey(playerId);
			const auto epochText = std::to_string(attempt.ownerEpoch);
			const int ret = tlsPlayerRedis.command(
				[done = std::move(done)](hiredis::Hiredis*, const redisReply* reply)
				{
					MarkReply result{true, ToReplyShape(reply), ReplyInteger(reply), {}};
					if (result.shape == exit_release_mark::ReplyShape::kError && reply->str != nullptr)
						result.error.assign(reply->str, reply->len);
					done(std::move(result));
				},
				"EVAL %s 3 %b %b %b %b %b %d %b %b", handoff_sql_barrier::kPublishMarkDirectLua.c_str(),
				ownerKey.data(), ownerKey.size(), handoffFenceKey.data(), handoffFenceKey.size(), key.data(), key.size(),
				epochText.data(), epochText.size(), value.data(), value.size(), player_ownership::kHandoffMarkTtlSec,
				attempt.holderFence.data(), attempt.holderFence.size(), attempt.publishedFence.data(), attempt.publishedFence.size());
			if (ret != REDIS_OK) return false;
			// Redis 接纳之后才记录标记代次。即使回包重入，业务也在提交返回后才恢复。
			// 这里与上面占住 requestedAtMs 同在协程首段的同步栈上，组件必然还在，直接写。取证靠
			// "{markEpoch}:{requestedAtMs}" 认本次标记的回滚回执(判定表 B5)，留 0 就认不出，会把可以采纳的回滚当成已放行销毁。
			tlsEcs.actorRegistry.get<PlayerTravelHandoffComp>(attempt.player).markEpoch = attempt.ownerEpoch;
			return true;
		}, {});
	if (!reply || (co_await boost::asio::this_coro::cancellation_state).cancelled() != boost::asio::cancellation_type::none)
		co_return;

	{
		auto* current = currentAttempt();
		if (current == nullptr) co_return;
		if (!reply->accepted)
		{
			AbortTravelHandoff(playerId, "redis command dispatch failed");
			co_return;
		}
		if (reply->shape == exit_release_mark::ReplyShape::kError)
		{
			HandleTravelMarkWriteRejected(playerId, nowMs, reply->error.c_str());
			co_return;
		}
		if (reply->shape == exit_release_mark::ReplyShape::kInteger && (reply->integer == -1 || reply->integer == -2))
		{
			// 本冻结代次已被 Redis 归属明确废黜。不能解冻或沿用读到的新 epoch 存盘。
			current->requestedAtMs = 0;
			current->markEpoch = 0;
			travel_handoff_stats::Inc(travel_handoff_stats::Get().sqlOwnerRejected);
			DestroyDeposedPlayer(playerId, "handoff_sql_owner_rejected");
			co_return;
		}
		if (reply->shape != exit_release_mark::ReplyShape::kInteger || reply->integer != 1)
		{
			// 未知结果保持冻结。取证时原子撤销本次资格，挡住可能晚于取证才执行的发布。
			LOG_ERROR << "[ZoneTravel] SET handoff mark result unknown for player " << playerId
					  << " (connection dropped before reply); keeping the player frozen until it is verified";
			ResolveTravelOutcome(playerId, nowMs, "handoff mark write result unknown",
								 travel_outcome::Evidence::kMarkWriteUnknown);
			co_return;
		}
	}

	// 发布标记明确成功。提交进场前重新取得实体、会话和 SceneManager。
	::scene_manager::EnterSceneRequest request;
	entt::entity smEntity = entt::null;
	uint64_t correlationId = 0;
	{
		auto* travel = currentAttempt();
		if (travel == nullptr) co_return;
		const auto now = travel_freeze_cap::Clock::now();
		if (const auto frozenFor = ElapsedSinceFreeze(*travel, playerId, now);
			!travel_freeze_cap::IsDispatchWindowOpen(frozenFor))
		{
			travel_handoff_stats::Inc(travel_handoff_stats::Get().dispatchWindowClosed);
			LOG_WARN << "[ZoneTravel][DispatchWindow] player=" << playerId << " stage=enter_scene frozen_ms="
					 << std::chrono::duration_cast<std::chrono::milliseconds>(frozenFor).count()
					 << ": handoff mark reply arrived too late to verify ownership before the freeze cap;"
					 << " not sending EnterScene";
			ConcludeHandoffAfterMarkSent(playerId, travel_freeze_cap::MarkSentSite::kDispatchWindow, now);
			co_return;
		}

		// 已写标记后不能解冻。会话已更换或解绑时不改绑旧会话，沿用销毁和现有踢线判据。
		// 服务器发起的同 zone 交接(组队跟随)替离线托管中的角色发托管落点:不带 gate,带断开那次登录的身份,scene_manager
		// 放行后直接通知目标节点载入(player-connection-lost-hold.md §4.2)。重新登录接回了(有活会话)就照常带 gate 发。
		const auto* session = tlsEcs.actorRegistry.try_get<PlayerSessionSnapshotComp>(attempt.player);
		const bool liveSession = session != nullptr && HasLiveGateSession(attempt.player, playerId);
		std::optional<HostedIdentity> hostedIdentity;
		if (!liveSession && travel->serverInitiated && travel->targetZoneId == GetZoneId())
		{
			hostedIdentity = OfflineHostedIdentity(attempt.player);
		}
		if (!liveSession && !hostedIdentity)
		{
			LOG_WARN << "[ZoneTravel] no live gate session for player " << playerId
					 << " after the handoff mark was written; not sending EnterScene";
			ConcludeHandoffAfterMarkSent(playerId, travel_freeze_cap::MarkSentSite::kNoGateSession, now);
			co_return;
		}
		smEntity = SelectSceneManagerEntity(playerId);
		if (smEntity == entt::null)
		{
			LOG_WARN << "[ZoneTravel] no SceneManager node reachable for player " << playerId
					 << " after the handoff mark was written; not sending EnterScene";
			ConcludeHandoffAfterMarkSent(playerId, travel_freeze_cap::MarkSentSite::kNoSceneManager, now);
			co_return;
		}

		request.set_player_id(playerId);
		// 跨 zone 由目标 SceneManager 选实例，同 zone 保留原镜像或副本场景 ID。
		request.set_scene_id(travel->sceneId);
		request.set_scene_conf_id(travel->sceneConfigId);
		request.set_gate_zone_id(GetZoneId());
		if (hostedIdentity)
		{
			request.set_session_id(hostedIdentity->sessionId);
			request.set_login_generation(hostedIdentity->loginGeneration);
			request.set_hosted_placement(true);
		}
		else
		{
			const SessionId sessionId = session->gate_session_id();
			request.set_session_id(sessionId);
			request.set_gate_id(std::to_string(GetGateNodeId(sessionId)));
			request.set_gate_instance_id(BoundGateInstanceId(attempt.player, sessionId));
			request.set_login_generation(enter_fence::ActingLoginGeneration(
				tlsEcs.actorRegistry.try_get<PlayerLoginIdentityComp>(attempt.player), sessionId));
		}
		request.set_zone_id(travel->targetZoneId);
		// 不填 request_id，避免短时间内后一次合法传送被 60s 去重吞掉。
		correlationId = NextEnterSceneCorrelationId();
		travel->enterSceneCorrelationId = correlationId;
	}

	const auto enter = co_await loop_async::AwaitCallback<EnterSceneCompletion>(loop,
		[&](auto done)
		{
			SendCorrelatedEnterScene(smEntity, request, correlationId, CopyEnterSceneCompletion(std::move(done)));
			ArmTravelReplyWatchdog(playerId, nowMs);
			LOG_INFO << "[ZoneTravel] requested EnterScene for player " << playerId << " target_zone=" << request.zone_id()
					 << " scene_id=" << request.scene_id() << " scene_conf_id=" << request.scene_conf_id()
					 << " session=" << request.session_id() << " hosted=" << request.hosted_placement()
					 << " corr=" << correlationId;
			return true;
		}, {});
	if (!enter || (co_await boost::asio::this_coro::cancellation_state).cancelled() != boost::asio::cancellation_type::none)
		co_return;
	// 看门狗、退出与晚路由仍可先收尾。统一分发按原关联号裁决本次应答。
	CompleteCorrelatedEnterScene(playerId, correlationId, enter->outcome, enter->reply ? &*enter->reply : nullptr);
}

void PlayerLifecycleSystem::HandleTravelMarkWriteRejected(Guid playerId, uint64_t requestedAtMs, const char *err)
{
	const char *errText = err != nullptr ? err : "";
	const auto playerEntity = tlsEcs.GetPlayer(playerId);
	auto *travel = tlsEcs.actorRegistry.valid(playerEntity)
					   ? tlsEcs.actorRegistry.try_get<PlayerTravelHandoffComp>(playerEntity)
					   : nullptr;
	if (travel == nullptr || travel->requestedAtMs != requestedAtMs)
	{
		// 不是这一代交接的应答:实体已不在 / 交接已收尾,或者已经是新一代交接(旧一代被冻结上限销毁后同节点重登、
		// 又发起了一次,新一代的 SET 可能已经发出)。什么都不动:Abort 会把新一代错误解冻(违反 I2 / I3),还会按新一代
		// 的 markEpoch 登记撤回、删掉它刚写下的标记。
		LOG_WARN << "[ZoneTravel] SET handoff mark failed for player " << playerId << " requested_at_ms=" << requestedAtMs
				 << " err=" << errText << ", but that handoff generation is no longer in flight (current="
				 << (travel != nullptr ? travel->requestedAtMs : uint64_t{0}) << "); ignoring the late reply";
		return;
	}
	LOG_ERROR << "[ZoneTravel] SET handoff mark failed for player " << playerId << " requested_at_ms=" << requestedAtMs
			  << " err=" << errText;
	// 服务端明确报错 = SET 确定没生效,盘上没有这份标记,就地解冻是安全的(不变量 I0)。
	// 标记确定不存在,就不该让 Abort 去登记撤回:SET 被拒的典型原因(READONLY / LOADING)下撤回的 EVAL 同样会被拒、
	// 销不了账,玩家会被一个不存在的标记挡在换图之外直到截止时刻。
	travel->markEpoch = 0;
	// travel 指针到此为止不再使用:Abort 会摘组件。
	AbortTravelHandoff(playerId, "handoff mark write failed");
}

void PlayerLifecycleSystem::ArmTravelReplyWatchdog(Guid playerId, uint64_t requestedAtMs)
{
	// 只按值捕获 id + 代际 + 原资格,不绑任何对象(§11.7)。不保存 TimerId、不取消:到期时代际
	// 不符即 no-op,比维护一张定时器表更简单。截止时刻按单调时钟定,muduo 提前唤醒(纵深防御)时由 RunAtMonotonic
	// 按剩余时间重挂。
    const auto originalEntity = tlsEcs.GetPlayer(playerId);
    const auto* originalTravel = tlsEcs.actorRegistry.valid(originalEntity)
        ? tlsEcs.actorRegistry.try_get<PlayerTravelHandoffComp>(originalEntity) : nullptr;
    if (!originalTravel || originalTravel->requestedAtMs != requestedAtMs) return;
    const auto originalHolder = originalTravel->holderFence;

	const bool armed = RunAtMonotonic(
		travel_freeze_cap::Clock::now() + travel_freeze_cap::kReplyBudget,
		[playerId, requestedAtMs, originalEntity, originalHolder]()
	{
		const auto entity = tlsEcs.GetPlayer(playerId);
		if (!tlsEcs.actorRegistry.valid(entity))
		{
			return;
		}
		const auto *travel = tlsEcs.actorRegistry.try_get<PlayerTravelHandoffComp>(entity);
		if (entity != originalEntity || travel == nullptr || travel->requestedAtMs != requestedAtMs || travel->holderFence != originalHolder)
		{
			return; // 已收到应答,或已是另一次传送
		}
		// 超时只说明应答没到,不说明没被放行:先核实,再决定解冻还是销毁。核实没有结果时由 1s 冻结扫描重做,不重挂本看门狗。
		// 应答已到而没能裁决时,ResolveTravelOutcome 会用组件上记下的应答证据覆盖这里的 kNoReply(travel_outcome::EffectiveEvidence)。
		travel_handoff_stats::Inc(travel_handoff_stats::Get().replyWatchdogFired);
		ResolveTravelOutcome(playerId, requestedAtMs, "EnterScene reply timed out", travel_outcome::Evidence::kNoReply);
	});
	if (!armed)
	{
		// 单测 / 无 loop 的宿主:没有看门狗(也没有 1s 上限扫描,单测直接调 EnforceTravelFreezeCaps),只靠应答与
		// "退出优先"收敛。生产节点必有 loop。
		LOG_WARN << "[ZoneTravel] no event loop on this thread; EnterScene reply watchdog not armed for player "
				 << playerId;
	}
}

void PlayerLifecycleSystem::ResolveTravelOutcome(Guid playerId, uint64_t requestedAtMs, const char *reason,
												 travel_outcome::Evidence incomingEvidence)
{
	const auto playerEntity = tlsEcs.GetPlayer(playerId);
	if (!tlsEcs.actorRegistry.valid(playerEntity))
	{
		return;
	}
	auto *travel = tlsEcs.actorRegistry.try_get<PlayerTravelHandoffComp>(playerEntity);
	if (travel == nullptr || travel->requestedAtMs != requestedAtMs)
	{
		return;
	}
	// 判定表第一刀(travel_freeze_cap::IsHandoffMarkSent):本函数只裁决"handoff 标记的 SET 已发出"的交接。调用方都在
	// SET 发出之后才进来(SET 回调 / 应答 / 应答看门狗 / EnterScene 3.2 都先判 requestedAtMs != 0),传进 0 是调用方的 bug。
	// 不走下面的取证:SET 没发出时读到别人推进的 epoch 会把一个本可原地恢复(冻结态那次存盘还可能没落地)的玩家销毁。
	// 也不在这里解冻:不动交接。存盘看门狗按判定表 A1 走 AbortTravelHandoff(交接资格的撤销确认之后才解冻);撤销一直
	// 确认不了的,由冻结上限的"标记未发出"分支不解冻、不存盘销毁。
	if (!travel_freeze_cap::IsHandoffMarkSent(requestedAtMs))
	{
		LOG_ERROR << "[ZoneTravel] ResolveTravelOutcome called for player " << playerId << " (" << reason
				  << ") before the handoff mark was sent (requested_at_ms=0); leaving the handoff to the save watchdog"
				  << " / freeze cap";
		return;
	}
	// 这一次就是还欠着的那次核实;仍然没有结果再记下。
	travel->verifyRetryReason.reset();
	// 应答 / 路由落点带来的证据记到组件上:这次若没能裁决,之后的重做(1s 冻结扫描)与不取消的应答看门狗带进来的是
	// kNoReply,那时要用这里记下的证据(见头文件 travel_outcome)。
	if (incomingEvidence != travel_outcome::Evidence::kNoReply)
	{
		travel->hasRecordedEvidence = true;
		travel->recordedEvidence = static_cast<uint8_t>(incomingEvidence);
	}
	const travel_outcome::Evidence evidence =
		travel_outcome::EffectiveEvidence(travel->hasRecordedEvidence, travel->recordedEvidence, incomingEvidence);
	if (!travel->resumeFence.empty()) {
        ResumeTravelAfterRevocation(playerId, requestedAtMs, travel->resumeOwnerEpoch,
            travel->resumeLocation, reason, evidence);
        return;
    }
	uint64_t cachedEpoch = 0;
	if (const auto *epochComp = tlsEcs.actorRegistry.try_get<PlayerOwnerEpochComp>(playerEntity))
	{
		cachedEpoch = epochComp->epoch;
	}

	if (!tlsPlayerRedis.connected())
	{
		// 判不清就不解冻。玩家保持冻结(他可以断线,退出优先),Redis 恢复后由 1s 冻结扫描再判。
		LOG_ERROR << "[ZoneTravel] cannot verify travel outcome for player " << playerId << " (" << reason
				  << "): zone redis unavailable; keeping the player frozen, the freeze sweep retries";
		DeferTravelVerify(*travel, reason);
		return;
	}

	const std::string handoffKey = player_ownership::HandoffRedisKey(playerId);
	const std::string epochKey = player_ownership::OwnerEpochRedisKey(playerId);
	const std::string locationKey = player_ownership::LocationRedisKey(playerId);
	const std::string requestedAtText = std::to_string(requestedAtMs);
	const std::string reasonText = reason;
	// 一次 EVAL 完成取证(handoff_sql_barrier::kJudgeOutcomeLua,契约与"为什么"见 player_lifecycle.h 的 travel_outcome 段):
	// 原件仍是本次的 H / F / R → 撤成 R、只删本次交接这一族标记、读 owner_epoch 与 location;原件已被别人取代 → 不写,只回读数。
	// 撤资格、删除与读取在同一段原子脚本里,取代了改动前"同一条不重放连接上先 DEL 后 MGET"的顺序保证(不变量 I0 机制 2);
	// 以后若拆回多条命令,必须同 slot 且不重放(tlsPlayerRedis 的路由层满足这两条)。
	// 回调只按值捕获 id + 代际 + 缓存 epoch + 原因文本 + 证据,回调里按 id 回查实体(§11.7,不绑对象)。
	// 脚本串作为一个 %s 参数传入是安全的:hiredis 只按**格式串**里的空格切参数(同 SendHandoffWithdraw);
	// 脚本里的 %d 是 Lua 的模式字符,不经 hiredis 格式化。
    if (travel->revokedFence.empty()) {
        const auto revoked = handoff_sql_barrier::RotateFence(travel->holderFence, handoff_sql_barrier::FenceState::kRevoked);
        if (!revoked) return;
        travel->revokedFence = *revoked;
    }
    const auto originalHolder = travel->holderFence;
    const auto published = travel->publishedFence.empty() ? originalHolder : travel->publishedFence;
    const std::string handoffFenceKey = player_ownership::HandoffFenceRedisKey(playerId);
    const int ret = tlsPlayerRedis.command(
        [playerId, requestedAtMs, cachedEpoch, reasonText, originalHolder, dispatchedEvidence = evidence](hiredis::Hiredis*, redisReply* reply) {
            const auto entity = tlsEcs.GetPlayer(playerId);
            const auto* pending = tlsEcs.actorRegistry.valid(entity) ? tlsEcs.actorRegistry.try_get<PlayerTravelHandoffComp>(entity) : nullptr;
            if (!pending || pending->holderFence != originalHolder) return;
            JudgeTravelOutcomeReply(playerId, requestedAtMs, cachedEpoch, reasonText, dispatchedEvidence, reply);
        }, "EVAL %s 4 %s %s %s %s %b %b %b %s", handoff_sql_barrier::kJudgeOutcomeLua.c_str(),
        epochKey.c_str(), handoffFenceKey.c_str(), handoffKey.c_str(), locationKey.c_str(),
        originalHolder.data(), originalHolder.size(), published.data(), published.size(),
        travel->revokedFence.data(), travel->revokedFence.size(), requestedAtText.c_str());
	if (ret != REDIS_OK)
	{
		LOG_ERROR << "[ZoneTravel] redis command dispatch failed while verifying travel outcome for player "
				  << playerId << "; keeping the player frozen, the freeze sweep retries";
		DeferTravelVerify(*travel, reasonText);
	}
}

void PlayerLifecycleSystem::JudgeTravelOutcomeReply(Guid playerId, uint64_t requestedAtMs, uint64_t cachedEpoch,
													const std::string &reasonText,
													travel_outcome::Evidence dispatchedEvidence, const redisReply *reply)
{
	using travel_outcome::Ownership;

	const auto entity = tlsEcs.GetPlayer(playerId);
	if (!tlsEcs.actorRegistry.valid(entity))
	{
		return;
	}
	auto *current = tlsEcs.actorRegistry.try_get<PlayerTravelHandoffComp>(entity);
	if (current == nullptr || current->requestedAtMs != requestedAtMs)
	{
		return;
	}
	// 按回调这一刻的组件再取一次:看门狗这次核实发出之后、回来之前到达的应答已把证据记到组件上,
	// 以应答证据为准。
	const travel_outcome::Evidence evidence =
		travel_outcome::EffectiveEvidence(current->hasRecordedEvidence, current->recordedEvidence, dispatchedEvidence);
	// 判定表 B2:脚本只有两种成功应答(撤资格成功 / 原件已被别人取代),都是两元素数组,owner_epoch 那一项是脚本核过的
	// 非 0 十进制字符串(缺键、为 0、类型不对在脚本里就回 ERROR)。空应答(连接断开)/ ERROR(键型或资格记录写坏;只读副本、
	// MISCONF、min-replicas、OOM 时撤资格那一处写被拒、脚本中止,什么也没写;ACL 拒 EVAL)/ 契约之外的形状(含 owner_epoch
	// 为 NIL)都判不清归属:保持冻结、由 1s 冻结扫描重做,不解冻,终局交给冻结硬上限。
	const bool replyShapeOk = reply != nullptr && reply->type == REDIS_REPLY_ARRAY && reply->elements == 2 &&
							  reply->element[0] != nullptr && reply->element[0]->type == REDIS_REPLY_STRING;
	if (!replyShapeOk)
	{
		LOG_ERROR << "[ZoneTravel] travel outcome judge script failed or returned a malformed reply for player "
				  << playerId << " (" << reasonText << ", evidence=" << travel_outcome::EvidenceName(evidence)
				  << (reply != nullptr && reply->type == REDIS_REPLY_ERROR && reply->str != nullptr
						  ? std::string(", err=") + reply->str
						  : std::string())
				  << "); keeping the player frozen, the freeze sweep retries";
		DeferTravelVerify(*current, reasonText);
		return;
	}
	// 上面已限定为字符串;脚本核过是非 0 十进制(INCR / 铸造写入)。
	const redisReply *epochElement = reply->element[0];
	uint64_t redisEpoch = 0;
	if (epochElement->str != nullptr)
	{
		redisEpoch = std::strtoull(epochElement->str, nullptr, 10);
	}

	// location 只解析这一次:判定(ClassifyOwnership)与下面"已放行"分支的踢线判据共用。
	storage::PlayerLocation location;
	const bool locationParsed = player_ownership::ParsePlayerLocationElement(reply->element[1], location);
	travel_outcome::OwnershipFacts facts;
	facts.cachedEpoch = cachedEpoch;
	facts.markEpoch = current->markEpoch;
	facts.redisEpoch = redisEpoch;
	facts.locationParsed = locationParsed;
	if (locationParsed)
	{
		// 与 player_team.cpp 队伍跟随同一判法:PlayerLocation.node_id 是十进制字符串(scene_manager FormatUint 写入)。
		// 本 zone 为 0(节点身份还没就位)时一律不算"指回本节点",落向不采纳的一侧。
		facts.locationOnSelf = GetZoneId() != 0 && location.zone_id() == GetZoneId() &&
							   location.node_id() == std::to_string(GetNodeInfo().node_id());
		facts.locationOwnerEpoch = location.owner_epoch();
		// 回执只认与本次标记原文逐字节相同的那一份:陈旧回执(更早的交接,requestedAtMs 不同)与回滚链留下的转写形态
		// ("E+2k:t" 被第三方凭它铸造后又回滚)都对不上,一律不采纳。
		facts.receiptIsMine = !location.rollback_receipt().empty() && current->markEpoch != 0 &&
							  location.rollback_receipt() ==
								  player_ownership::HandoffRedisValue(current->markEpoch, requestedAtMs);
		// 同一份回执的待确认形态(两段回执,zone-redis-regression-guard-20261022.md §4.3.4):这次回滚还没确认落盘,
		// 只用来判 B5′,绝不采纳。与 receiptIsMine 互斥(待确认形态带前缀,不可能等于标记原文)。
		facts.pendingReceiptIsMine = current->markEpoch != 0 &&
									 location.rollback_receipt() ==
										 player_ownership::PendingRollbackReceiptValue(current->markEpoch, requestedAtMs);
	}
	const Ownership ownership = travel_outcome::ClassifyOwnership(facts);

	switch (ownership)
	{
	case Ownership::kUnchanged:
		// B4 归属没动。失败应答 / 超时 / 写标记结果未知 / 协议异常 → 交接未成,解冻并回失败 tip;
		// 成功(同 zone)→ 重发后落回了本节点(同物理节点不铸造 epoch),换图由 PlayerEnterGameNode → EnterScene
		// 就地完成,静默解冻,不发失败 tip。
		// 取证脚本已在同一原子步骤里删掉本族标记、把原 H 换成 R;这里经 kResumeFenceLua 把 R 换回新 H(只认原 epoch
		// 与原 location 整字节),回 1 之后才清 markEpoch、解冻 —— 不再登记撤回,否则撤回的应答回来之前 Redis 一断,
		// 待撤回表会让 IsSceneChangeBusy 把这个玩家一直挡在换图之外。恢复结果未知时保持冻结,由 1s 冻结扫描重发。
        ResumeTravelAfterRevocation(playerId, requestedAtMs, cachedEpoch,
            reply->element[1] && reply->element[1]->type == REDIS_REPLY_STRING
                ? std::string(reply->element[1]->str, reply->element[1]->len) : "", reasonText, evidence);
		return;

	case Ownership::kRolledBackToSelf:
	{
		// B5 scene_manager 推路由失败,已把本次交接的铸造(E → E+1;墙钟地板之后是 E → M,M ≥ E+1)单调回滚到本节点:
		// location 按原字节指回本节点、owner_epoch 再前进一格(下文记作 E+2,实际 ≥ E+2),回执 = 本次标记原文
		// (与回滚的 INCR 同一段 Lua 原子写入)。本族标记(含转写出来的
		// "E+2:t")已被本次脚本原子删掉,此后再没有凭它的铸造;E+2 之后能换属主的只剩本节点自己以后写的标记,以及
		// 不凭标记的路径(location 为空 / 等待落点 / 死节点 / zone 下线 / dev 旁路),都不适用于指向活节点的 location。
		// 所以本节点仍是唯一属主,采纳 E+2 并解冻。这是"节点不得自己读 Redis 取 epoch"(CZ-3)的唯一例外,三条前提缺一
		// 不可:原子脚本先删本族标记;回执逐字节等于本次标记原文;location 指回本节点本 zone(ClassifyOwnership 已核)。
		auto *epochComp = tlsEcs.actorRegistry.try_get<PlayerOwnerEpochComp>(entity);
		if (epochComp == nullptr)
		{
			// 按构造不可能(cachedEpoch 与 markEpoch 都来自它,判得出 B5 就说明它在)。拿不到就无处采纳,
			// 按回执异常收口(B6),不解冻。
			LOG_ERROR << "[ZoneTravel][RollbackAdopt] player " << playerId << " was rolled back to this node (receipt="
					  << location.rollback_receipt() << ") but has no PlayerOwnerEpochComp to adopt owner_epoch "
					  << redisEpoch << " into; concluding as a receipt anomaly (metric=rollback_receipt_anomaly)";
			// 推迟销毁(有未落地存盘)时不计数,由看门狗 / 冻结上限重判(同冻结上限那一支的写法)。
			if (ConcludeHandoffAfterMarkSent(playerId, travel_freeze_cap::MarkSentSite::kReceiptAnomaly,
											 travel_freeze_cap::Clock::now()))
			{
				travel_handoff_stats::Inc(travel_handoff_stats::Get().rollbackReceiptAnomaly);
			}
			return;
		}
		// 采纳会解冻并强制保存。先确认能形成完整记录,否则保留冻结实体等待明确裁决,
		// 不能把拒绝保存当成"按构造不可达",更不能带着不完整状态恢复可写。
		PlayerAllData discardedProbe;
		if (!MarshalPlayerForSave(entity, playerId, discardedProbe))
		{
			LOG_ERROR << "[ZoneTravel][RollbackAdopt] persisted component missing for player " << playerId
					  << "; keeping the frozen entity without adopting or forcing a save";
			return;
		}
        ResumeTravelAfterRevocation(playerId, requestedAtMs, redisEpoch,
            std::string(reply->element[1]->str, reply->element[1]->len), reasonText, evidence);
		return;
	}

	case Ownership::kRollbackUnconfirmed:
		// B5′ 回执是本次标记原文的待确认形态:scene_manager 把交接回滚到本节点(推路由失败或铸造没确认落盘),回滚本身还没确认落盘
		// (两段回执,zone-redis-regression-guard-20261022.md §4.3.4)。采纳它 = 拿着一个可能随切主消失的值继续持有,再随
		// 强制存盘把写权行抬上去,Redis 一旦丢掉它,本节点就成了 Redis 不认识的持有者(之后写不出交接标记)。所以不采纳、
		// 不解冻,与 B6 同样按"标记已发出"收口(tip + 踢线 34 + 不存盘销毁;冻结那一刻的状态已经落盘,销毁不丢数据)。
		// 踢线的理由同 B6:回执是本次原文,回滚之后没有任何新落点。玩家重登落回本节点时,scene_manager 先确认那次回滚
		// 落盘、把回执改成正式回执,再下发 epoch;挑到别的节点会回 ErrHandoffPending,直到 location 被 LeaveScene 清掉。
		LOG_WARN << "[ZoneTravel][RollbackAdopt] player " << playerId << " was rolled back to this node with a pending receipt ("
				 << location.rollback_receipt() << "): the rollback is not confirmed durable yet; not adopting owner_epoch "
				 << redisEpoch << " (cached_epoch=" << cachedEpoch << ", " << reasonText
				 << ", evidence=" << travel_outcome::EvidenceName(evidence) << ", metric=rollback_unconfirmed)";
		// 推迟销毁(有未落地存盘)时不计数,由看门狗 / 冻结上限重判(同 B6 的写法)。
		if (ConcludeHandoffAfterMarkSent(playerId, travel_freeze_cap::MarkSentSite::kRollbackUnconfirmed,
										 travel_freeze_cap::Clock::now()))
		{
			travel_handoff_stats::Inc(travel_handoff_stats::Get().rollbackUnconfirmed);
		}
		return;

	case Ownership::kReceiptAnomaly:
		// B6 回执是本次标记原文,但"回滚之后再无新落点"的交叉校验不成立:owner_epoch 键被淘汰后补种、新旧 scene_manager
		// 混跑、数据写坏 …… 判不清,不采纳、不解冻,按"标记已发出"收口(tip + 踢线 34 + 不存盘销毁)。可以踢线:回执是本次
		// 原文说明回滚之后没有任何新落点,能用本会话发 EnterScene 的只有冻结中的本节点,会话不可能被合法地改绑到别处。
		LOG_ERROR << "[ZoneTravel][RollbackAdopt] player " << playerId << " rollback receipt matches this handoff ("
				  << location.rollback_receipt() << ") but the cross-check failed: cached_epoch=" << cachedEpoch
				  << " mark_epoch=" << facts.markEpoch << " redis_epoch=" << redisEpoch
				  << " location_epoch=" << facts.locationOwnerEpoch << " location_on_self=" << facts.locationOnSelf
				  << " (" << reasonText << ", evidence=" << travel_outcome::EvidenceName(evidence)
				  << "); not adopting (metric=rollback_receipt_anomaly)";
		// current 指针到此为止不再使用:Conclude 会销毁实体(有未落地存盘时推迟,由看门狗 / 冻结上限扫描重判)。
		// 推迟时不计数:看门狗重判会再次走到这里,只在真正收口的那一次计数(同冻结上限那一支的写法)。
		if (ConcludeHandoffAfterMarkSent(playerId, travel_freeze_cap::MarkSentSite::kReceiptAnomaly,
										 travel_freeze_cap::Clock::now()))
		{
			travel_handoff_stats::Inc(travel_handoff_stats::Get().rollbackReceiptAnomaly);
		}
		return;

	case Ownership::kReturnedToSelf:
		// B7 epoch 变了、没有本次回执,location 却指回本节点本 zone:已放行后又回到本节点(另一次交接把他派了回来)、
		// 或回滚链(回执是转写形态)。都不是"本次交接被回滚到我",不解冻 —— 沿用下面的
		// "已放行"分支不存盘销毁;路由若随后到达本节点,按"无实体"从盘上加载(零损失)。不踢:回到本节点的会话可能
		// 正合法地绑在本节点上(判据 c 对指向活节点的 location 必然不成立,下面自然不会踢)。
		LOG_WARN << "[ZoneTravel] player " << playerId << " location points back to this node but owner_epoch moved "
				 << cachedEpoch << " -> " << redisEpoch << " without this handoff's rollback receipt (receipt="
				 << location.rollback_receipt() << ", " << reasonText << ", evidence="
				 << travel_outcome::EvidenceName(evidence) << "); treating it as granted, not unfreezing"
				 << " (metric=returned_after_grant)";
		travel_handoff_stats::Inc(travel_handoff_stats::Get().returnedAfterGrant);
		break;

	case Ownership::kMovedElsewhere:
	case Ownership::kLocationUnknown:
	case Ownership::kCount:
		// B8 / B9:已放行(location 在别处,或已删 / 写坏)。kCount 不会由 ClassifyOwnership 返回,一并按已放行处理
		// (销毁一侧,fail-closed)。
		break;
	}

	// ── "已放行"分支(B7 / B8 / B9)──
	if (evidence == travel_outcome::Evidence::kSucceeded)
	{
		// 同 zone 放行的正常收尾:目标节点已拿到新 epoch,本节点不再持有该玩家。
		LOG_INFO << "[ZoneTravel] same-zone handoff granted for player " << playerId << ": owner_epoch " << cachedEpoch
				 << " -> " << redisEpoch << " (" << travel_outcome::OwnershipName(ownership)
				 << "); destroying source-side entity";
		ObserveTravelHandoffEnded(entity, travel_handoff_stats::Get().granted);
		DestroyDeposedPlayer(playerId, "scene_handoff_granted", /*routine=*/true);
		return;
	}
	LOG_WARN << "[ZoneTravel] travel for player " << playerId << " was granted although the reply was lost/failed ("
			 << reasonText << ", evidence=" << travel_outcome::EvidenceName(evidence) << "): owner_epoch "
			 << cachedEpoch << " -> " << redisEpoch << " (" << travel_outcome::OwnershipName(ownership)
			 << "); destroying source-side entity";
	travel_handoff_stats::Inc(travel_handoff_stats::Get().grantedWithoutReply);
	ObserveTravelHandoffEnded(entity, travel_handoff_stats::Get().granted);

	// 受理后未成且无法在原地恢复:玩家已不在本节点,客户端却没拿到任何结果(跨 zone 的会话仍绑在
	// 本节点)。满足全部条件才在销毁之前回失败 tip + 踢线 34,让它断线回选服重登;判据与理由见
	// 头文件 ResolveTravelOutcome / travel_outcome::ShouldResetClientOnGrant。
	const uint32_t targetZoneId = current->targetZoneId;
	const bool crossZone = targetZoneId != GetZoneId();
	if (travel_outcome::ShouldResetClientOnGrant(crossZone, evidence))
	{
		const char *skipReason = nullptr;
		if (tlsEcs.actorRegistry.any_of<UnregisterPlayer>(entity))
		{
			skipReason = "player is exiting (UnregisterPlayer); the exit flow owns the session";
		}
		else if (!locationParsed)
		{
			skipReason = "location missing or unparsable";
		}
		else if (!travel_outcome::IsAwaitingPlacementOfHandoff(location.node_id().empty(), location.zone_id(),
															   location.owner_epoch(), targetZoneId, redisEpoch))
		{
			skipReason = "location is not this handoff's awaiting placement (epoch advanced by another request)";
		}

		if (skipReason == nullptr)
		{
			LOG_WARN << "[ZoneTravel][ClientReset] player " << playerId << " (" << reasonText
					 << ", evidence=" << travel_outcome::EvidenceName(evidence) << "): owner_epoch "
					 << cachedEpoch << " -> " << redisEpoch << ", location awaits placement in zone "
					 << targetZoneId << "; sending tip " << static_cast<uint32_t>(kZoneTravelTargetBusy)
					 << " + KickPlayer so the client re-logs in";
			travel_handoff_stats::Inc(travel_handoff_stats::Get().grantedClientReset);
			SendTipAndKickToClient(entity, static_cast<uint32_t>(kZoneTravelTargetBusy));
		}
		else
		{
			LOG_WARN << "[ZoneTravel][ClientReset] not resetting client of player " << playerId << " ("
					 << reasonText << ", evidence=" << travel_outcome::EvidenceName(evidence)
					 << "): " << skipReason << "; target_zone=" << targetZoneId
					 << " owner_epoch=" << redisEpoch << "; destroying only";
		}
	}
	// current 指针到此为止不再使用:DestroyDeposedPlayer 会摘组件、销毁实体。
	DestroyDeposedPlayer(playerId, "travel_granted_without_reply");
}

void PlayerLifecycleSystem::HandleSceneChangeEnterSceneReply(entt::entity playerEntity, Guid playerId,
															 PlayerSceneChangeInFlightComp target,
															 const ::scene_manager::EnterSceneResponse &resp)
{
	if (!target.playerRequested)
	{
		// 服务器替他发的队伍跟随:玩家没在等结果,一律不回 tip。
		if (resp.error_code() == kSmErrHandoffPending)
		{
			// 队长在本 zone 的别的节点(team-follow-server-trail.md §3.7,2026-11-10 起取代 team-system.md DV-6):
			// 按同一个目标起服务器发起的同 zone 交接,与玩家自己换图到别的节点同一条链(冻结 → 存盘 → 写标记 → 重发)。
			// 在线的队员随 gate 路由过去;离线托管的队员重发托管落点,scene_manager 放行后直接通知目标节点载入。
			LOG_INFO << "[ZoneTravel] team-follow EnterScene for player " << playerId
					 << " needs a cross-node handoff (scene_manager code=" << resp.error_code()
					 << "); starting a server-initiated same-zone handoff scene_id=" << target.sceneId
					 << " corr=" << resp.correlation_id();
			if (const uint32_t tip = StartTravelHandoff(playerEntity, GetZoneId(), target.sceneId, target.sceneConfigId,
														TravelInitiator::kServer);
				tip != kSuccess)
			{
				// 起不了交接(刚进战斗 / 刚变成没有月卡的普通断线 / 没有 scene_manager …):留在原场景,下一次跟随检查再试。
				LOG_INFO << "[ZoneTravel] team-follow handoff not started for player " << playerId << " tip=" << tip
						 << "; player stays in the current scene";
			}
			return;
		}
		if (resp.error_code() != 0)
		{
			LOG_INFO << "[ZoneTravel] team-follow EnterScene for player " << playerId
					 << " was rejected by scene_manager code=" << resp.error_code()
					 << " scene_id=" << target.sceneId << " corr=" << resp.correlation_id()
					 << "; player stays in the current scene";
		}
		return;
	}

	if (resp.error_code() == kSmErrHandoffPending)
	{
		// 目标场景在别的节点。18 的语义是"请先存盘并出示标记":按同一个目标起同 zone 交接,
		// 落盘、写标记之后由 PublishAndEnterTravel 重发。scene_manager 被拒时未改任何状态。
		LOG_INFO << "[ZoneTravel] EnterScene for player " << playerId
				 << " needs a cross-node handoff (scene_manager code=" << resp.error_code()
				 << "); starting same-zone handoff scene_id=" << target.sceneId
				 << " scene_conf_id=" << target.sceneConfigId << " corr=" << resp.correlation_id();
		if (const uint32_t tip = StartTravelHandoff(playerEntity, GetZoneId(), target.sceneId, target.sceneConfigId);
			tip != kSuccess)
		{
			// 起不了交接(刚进备战 / 刚断线 …):玩家留在原场景,告诉客户端这次换图没成。
			LOG_WARN << "[ZoneTravel] same-zone handoff not started for player " << playerId << " tip=" << tip;
			PlayerTipSystem::SendToPlayer(playerEntity, tip, {});
		}
		return;
	}
	if (resp.error_code() != 0)
	{
		// 普通换图失败。EnterSceneC2S 的同步应答早已返回"已受理",不补这条 tip 客户端会一直等
		// 一个永远不来的 EnterSceneS2C。
		PlayerTipSystem::SendToPlayer(playerEntity, SceneChangeRejectionTip(resp.error_code()), {});
	}
}

uint32_t PlayerLifecycleSystem::SceneChangeRejectionTip(uint32_t smErrorCode)
{
	switch (smErrorCode)
	{
	case kSmErrChannelUnavailable:
		return kSceneChannelUnavailable;
	case kSmErrChannelFull:
		return kEnterSceneSceneFull;
	case kSmErrChannelSwitchCooldown:
		return kSceneChannelSwitchCooldown;
	default:
		return kEnterSceneFailed;
	}
}

void PlayerLifecycleSystem::HandleTravelEnterSceneReply(entt::entity playerEntity, Guid playerId,
														const ::scene_manager::EnterSceneResponse &resp, bool correlated)
{
	const auto *travel = tlsEcs.actorRegistry.try_get<PlayerTravelHandoffComp>(playerEntity);
	if (travel == nullptr || travel->requestedAtMs == 0)
	{
		// 防御性检查,不可达:Dispatch 只在交接在途、且交接的 EnterScene 已发(号已记,非 0)时才分到这里,
		// 而号只在 BeginTravelHandoff 的 SET 回调里(requestedAtMs 置位之后)才写。走到这里说明不变量被破坏:
		// 不拿这条应答当证据,不动交接,交给看门狗收敛。
		LOG_ERROR << "[ZoneTravel] invariant broken: travel reply routed without an issued handoff EnterScene, player="
				  << playerId << " has_travel=" << (travel != nullptr) << " corr=" << resp.correlation_id()
				  << " correlated=" << correlated << " error_code=" << resp.error_code() << "; ignoring";
		return;
	}
	const uint64_t requestedAtMs = travel->requestedAtMs;
	const bool sameZone = (travel->targetZoneId == GetZoneId());

	if (resp.error_code() != 0)
	{
		// owner_epoch_after_rollback 只进日志,**绝不**参与判定(GO-2 §12.8 候选判据 d):应答可能丢;回滚会同时把
		// 交接标记转写到新 epoch,第三方可凭它铸出更新的值,而号码匹配的这条应答照样带着旧回显。去留只由
		// ResolveTravelOutcome 的原子取证裁决 —— 它先删掉本族标记,再认 Redis 里的回滚回执。
		LOG_WARN << "[ZoneTravel] EnterScene rejected for player " << playerId
				 << " code=" << resp.error_code() << " msg=" << resp.error_message()
				 << " owner_epoch_after_rollback=" << resp.owner_epoch_after_rollback()
				 << " corr=" << resp.correlation_id() << " correlated=" << correlated;
		ResolveTravelOutcome(playerId, requestedAtMs, "scene_manager rejected", travel_outcome::Evidence::kFailed);
		return;
	}
	if (!resp.has_redirect())
	{
		if (sameZone)
		{
			// 同 zone 放行的正常形态:成功、没有票据。两种可能应答本身分不出来 ——
			//   a) 目标在别的节点:scene_manager 已铸造新 epoch、路由已发,本节点不再持有该玩家;
			//   b) 重发时 scene_manager 重新挑频道挑回了本节点:同物理节点不铸造,场景就地切换。
			// 交给 ResolveTravelOutcome 按 epoch 判。b) 也必须过它的原子取证删除(理由见头文件)。
			LOG_INFO << "[ZoneTravel] same-zone handoff reply for player " << playerId
					 << " corr=" << resp.correlation_id() << " correlated=" << correlated << "; verifying outcome";
			ResolveTravelOutcome(playerId, requestedAtMs, "same-zone placement", travel_outcome::Evidence::kSucceeded);
			return;
		}
		// 跨 zone 放行了却没有票据:协议异常。是否已推进 epoch 由 ResolveTravelOutcome 查清楚;
		// 证据 kAnomalous:已被放行时只销毁、不踢线(这条应答说明不了客户端没拿到结果)。
		LOG_ERROR << "[ZoneTravel] EnterScene reply for player " << playerId
				  << " has neither error nor redirect; verifying outcome corr=" << resp.correlation_id()
				  << " correlated=" << correlated;
		ResolveTravelOutcome(playerId, requestedAtMs, "reply without redirect", travel_outcome::Evidence::kAnomalous);
		return;
	}

	// 跨 zone 放行:scene_manager 已 INCR owner_epoch 并把 location 指向目标 zone,客户端会经
	// Kafka RedirectToGateEvent → gate msg 124 → RedirectFlow 连到目标 zone。
	// 本节点从这一刻起不再持有该玩家,且手里的 epoch 已旧 —— 不能再存盘,只能销毁。
	// 这条分支不经核实,所以只接受本代交接的应答(Dispatch 按号分发;旧版 SM 下退回按 player_id,同今天)。
	// GO-2 的回滚只发生在推重定向 / 路由失败的路径上(那时回的是 ErrKafkaRoute),成功且带 Redirect 的应答说明
	// 第一条腿确已放行(判定表 B10)。
	LOG_INFO << "[ZoneTravel] handoff granted for player " << playerId
			 << " -> gate " << resp.redirect().target_gate_ip() << ":" << resp.redirect().target_gate_port()
			 << "; destroying source-side entity"
			 << " corr=" << resp.correlation_id() << " correlated=" << correlated;
	ObserveTravelHandoffEnded(playerEntity, travel_handoff_stats::Get().granted);
	DestroyDeposedPlayer(playerId, "travel_redirect", /*routine=*/true);
}

void PlayerLifecycleSystem::WithdrawHandoffMark(Guid playerId, uint64_t markEpoch, uint64_t requestedAtMs,
												   const char *site, const std::string& holderFence, const std::string& publishedFence)
{
	// 发出之前就把本条的 R 定下来:重发带的是同一份,脚本才认得出"上一次其实已经写成"(资格已是这份 R 时幂等回 1)。
    const auto revoked = handoff_sql_barrier::RotateFence(holderFence, handoff_sql_barrier::FenceState::kRevoked);
    if (!revoked || !handoff_sql_barrier::ParseFence(publishedFence))
    {
        // 按构造不可达:原 H 只来自载入时校验过的登记原件,或本进程之后轮换出的 H;发布的 F 由原 H 轮换而来(调用方只在
        // 原 H 非空时才来)。到了就是内存里的资格原件被写坏,撤销脚本构造不出来。不登记:脚本会以 ERROR 拒掉写坏的原件,
        // 条目永远销不了账,只会白白把这名玩家挡在换图之外;旧资格与标记留给下一次入场登记原子清掉(kRegisterFenceLua)。
        // 这里大声报。登记只在这一处校验,表里的条目因此总是三份可解析的原件。player_id 只进日志、不做指标 label。
        LOG_ERROR << "[ZoneTravel][WithdrawMark] cannot withdraw: handoff fence is malformed player=" << playerId
                  << " mark=" << player_ownership::HandoffRedisValue(markEpoch, requestedAtMs) << " site=" << site
                  << " holder_ok=" << revoked.has_value();
        return;
    }
	// 先登记、后发命令:哪怕命令当场发不出去,IsSceneChangeBusy 这道闸也已经立起来了。表不设上限,Add 从不拒收
	// (返回 false 只说明同一条已在表里,它照样拦人、照样重试),所以不看返回值(handoff_mark_withdraw.h)。
	tlsHandoffWithdrawQueue.Add(playerId, player_ownership::HandoffRedisValue(markEpoch, requestedAtMs),
								handoff_mark_withdraw::Clock::now(), holderFence, publishedFence, *revoked);
	// 新条目登记时 nextAttemptAt = now,这里立刻把它(连同其它到期条目)发出去。
	FlushDueHandoffWithdrawals(site);
}

void PlayerLifecycleSystem::RetryPendingHandoffWithdrawals()
{
	FlushDueHandoffWithdrawals("retry");
}

void PlayerLifecycleSystem::BeginFenceConfirm(Guid playerId)
{
	auto pendingIt = tlsPendingEnterMap.find(playerId);
	if (pendingIt == tlsPendingEnterMap.end())
	{
		return;
	}
	EnsureExitStatsTimer();
	PlayerEnterContext &ctx = pendingIt->second;
	FenceConfirmState &state = ctx.fenceConfirm;
	if (state.lifecycle == 0)
	{
		state.lifecycle = ++tlsFenceConfirmLifecycleSeq;
	}
	// 上一任在本节点写下的 A1′ 标记不能在新持有期间一直有效(下一次跨节点落点会凭它免存盘过门,复审 ownership-major):
	// 它已由入场登记(kRegisterFenceLua)原子删掉,这里只核对本轮登记的资格仍是现任。
	if (state.targetEpoch == ctx.ownerEpoch && state.phase != exit_release_mark::FenceConfirmPhase::kNone)
	{
		return; // 本生命周期已针对这个 epoch 发过(在途 / 等重发 / 已确认),重连覆盖上下文时不重复发
	}
	// 新的 epoch(首次,或同一次载入期间重连带来了不同的路由):重新开始计次与截止时刻。旧 epoch 那次若还在途,
	// 它的应答只计数,不参与闸门判定。
	state.targetEpoch = ctx.ownerEpoch;
	state.phase = exit_release_mark::FenceConfirmPhase::kNone;
	state.attemptsSent = 0;
	state.firstSentAt = {};
	state.nextRetryAt = {};
	if (ctx.ownerEpoch == 0)
	{
		// 按构造不可达:角色登记(RoleAdmissionSystem::RequestEnter)拒掉 owner_epoch 为 0 的路由。真到了,
		// 确认脚本会以 ERROR 拒掉(资格原件的代次不是 0),有上限地重发之后拒建实体(fail-closed)。
		LOG_ERROR << "[ExitRelease][FenceConfirm] pending entry for player " << playerId
				  << " carries no owner_epoch, which role admission should have refused; the confirm will fail"
				  << " and the entry will be refused";
	}
	SendFenceConfirm(playerId);
}

void PlayerLifecycleSystem::RetryFenceConfirms(exit_release_mark::Clock::time_point now)
{
	if (tlsPendingEnterMap.empty())
	{
		return;
	}
	// 先收集、后处理:拒绝会擦待入场条目,重发失败也可能拒绝,遍历中不能改表。
	std::vector<Guid> toRefuse;
	std::vector<Guid> toResend;
	for (const auto &[playerId, ctx] : tlsPendingEnterMap)
	{
		if (RoleAdmissionSystem::IsSealed(playerId)) continue;
		const FenceConfirmState &state = ctx.fenceConfirm;
		const bool waiting = state.phase == exit_release_mark::FenceConfirmPhase::kRetryWait;
		const bool inFlight = state.phase == exit_release_mark::FenceConfirmPhase::kInFlight;
		if (!waiting && !inFlight)
		{
			continue;
		}
		// 截止时刻对在途同样生效:黑洞连接上的 EVAL 不会回空应答,不能让玩家无限停在载入界面。
		if (now - state.firstSentAt >= exit_release_mark::kFenceConfirmDeadline)
		{
			toRefuse.push_back(playerId);
			continue;
		}
		// 只看条目自己的重试时刻:Redis 重连成功时也不提前补发(R14,见头文件)。
		if (waiting && now >= state.nextRetryAt)
		{
			toResend.push_back(playerId);
		}
	}
	for (const Guid playerId : toRefuse)
	{
		RefuseEntryOnFenceConfirm(playerId, "fence confirm deadline passed");
	}
	for (const Guid playerId : toResend)
	{
		SendFenceConfirm(playerId);
	}
}

std::size_t PlayerLifecycleSystem::ExitReleaseMarksInFlight()
{
	return tlsExitReleaseMarksInFlight;
}

namespace
{
	// ── 身份不确认期间补存(2026-11-05,docs/design/data-consistency-guarantee-map-20261020.md §6)──────────
	//
	// 节点和 etcd 单边失联时,进程照常连着 gate、go/db,玩家照常在玩;scene_manager 却在租约到期、再过一个再入屏障之后
	// 把这里的玩家当成无主,下一次进场或换图就铸新代次派给别的节点。新持有者认领之后,本节点的存盘一律被 go/db 拒绝
	// (STALE_OWNER),内存里比上一次提交多出来的进度随实体销毁丢掉。写权行保证这里只丢不盖,但丢多少由存盘节奏决定:
	// 定时存盘 60 秒一轮,最多丢 60 秒。
	//
	// 所以本节点身份不再确认时(IsNodeIdentityConfirmed 为假:keepalive 应答超过半个租约没来、重注册中、紧急疏散中),
	// 每 kIdentityAtRiskSaveIntervalSec 秒给所有还能改的玩家存一次,身份恢复后再跑完恢复尾段(kIdentityRecoveryTailSec)
	// 才回到定时存盘的节奏。身份不确认比租约到期
	// 早半个租约,再加上 scene_manager 的再入屏障,接管之前通常已经补存过很多轮,丢失上限缩到这个间隔。
	// 补存只是缩短窗口,不是围栏:最后一次补存到接管之间的改动照样会丢。真正不让活着的持有者被接管的是下面的
	// 持有者存活租约(kHolderLeaseRenewIntervalSec);补存留作那一层失效时(玩家域 Redis 对本节点也不可达)的兜底上限。
	// 失租时不冻结、不疏散(node.h NodeIdConflictReason:2026-09-08 起失租只重注册):etcd 整体抖动或故障恢复时
	// 所有节点会同时停摆,代价远大于它换来的东西。
	//
	// 用 SavePlayer 不用 SavePlayerPeriodic:要把位置也写进去,接管的节点才从这里最后的位置接着走。
	// 只存可改的玩家(IsPlayerMutable):冻结、交接、退出中的实体已经在自己的存盘流程里,再插一笔只会打乱它们的收尾判定。
	//
	// 按玩家号分摊到每秒,和 RedisSystem 的定时存盘同一个做法:每秒只存「玩家号 % 槽数 == 当前槽」的那一批,
	// 每名玩家仍是 kIdentityAtRiskSaveIntervalSec 秒一次。一口气存全员的话,几千人在线时一个回调就要几百毫秒,
	// 正好在节点已经不太健康的时候卡住游戏循环。
	constexpr uint64_t kIdentityAtRiskSaveIntervalSec = 5;

	// ── 身份恢复后的补存尾段(2026-12-08,docs/design/player-save-direct-commit.md §9 第 13 条)──────────────
	//
	// 身份恢复的那一刻,恢复之前发出的判死释放还可能在路上:scene_manager LeaveScene 第 2 步向 etcd 复核时本节点不在册,
	// 第 3 步比较并写(go/db ReleaseDeadPlayerStoreHolderIfUnchanged)落地时本节点已经重新注册。写权行被围住(代次 +1、
	// 持有者清空),location 却可能已被同落点重连改写而没被删:玩家重连回本节点复用实体(复用不重新认领),在已被围住的实体上
	// 接着玩,直到下一笔存盘被拒才发现。立刻回到 60 秒一轮的定时存盘,这段最长 60 秒,超出补存给的上限。
	//
	// 所以身份恢复之后,补存按原节奏再跑 kIdentityRecoveryTailSec 秒:
	//  · 前面一段照旧只存有改动的玩家:在途的释放一落地,玩家的下一笔改动最晚一个补存间隔内被 go/db 拒绝,实体按被废黜销毁,
	//    丢失上限仍是这个间隔。
	//  · 最后一个补存间隔那一轮不跳过没有改动的玩家,每人强制写一笔(没有改动时是零行的空写,只过写权行的围栏):挂机不动的
	//    玩家也核对一次写权还在,被围住就在这里发现,不等他再动、再等一轮定时存盘。
	// 长度的依据:第 3 步用 LeaveScene 的请求 ctx,最晚在 scene_manager 的 zrpc Timeout(现 11.5 秒)到期时发出,go/db 的事务
	// 受同一截止时刻约束;第 2 步在那之前,本节点重新注册在第 2 步之后,身份确认又不早于重新注册。所以从本节点看到身份确认算起,
	// 在途的释放过了 Timeout 加上已发出的 COMMIT 落地的余量,要么已经落地,要么作废。最后一轮在身份确认 25 秒之后才开始,
	// 盖住它还有富余;go/scene_manager internal/logic/dead_holder_release_crosslang_test.go 守着
	// 「(本值 − 补存间隔) × 1000 ≥ Timeout + 2000」。
	// 按拍数计时:muduo runEvery 从这一拍的时刻起算下一拍,两拍至少隔 1 秒,拍数只会少于实际过去的秒数,尾段只长不短。
	// 尾段里不续持有者存活租约:身份确认时本节点在 etcd 在册,新的判死在第 2 步就停下,用不到租约。
	constexpr uint64_t kIdentityRecoveryTailSec = 30;

	// ── 身份不确认期间续持有者存活租约(2026-11-12,保障地图 §6.3 第 6 条)────────────────────────────────────
	//
	// 要让「只和 etcd 失联、进程还活着」的节点一点都不丢,得让 scene_manager 知道持有进程还活着、别去接管。
	// 身份不确认期间,给内存里的每名玩家在玩家域 Redis 续一个短租约(player_ownership::HolderLeaseRedisKey,
	// 值 = 本进程实例号,PX kHolderLeaseTtlMs,每 kHolderLeaseRenewIntervalSec 秒一次)。scene_manager 在判死接管与
	// 判死释放之前读它,键还在就不按判死处理(go/scene_manager internal/logic/holder_lease.go):玩家留在本节点接着玩,
	// 等他自己离开(退出存盘提交、实体销毁,租约不再续、自然过期)或本进程真的退出,才轮到别的节点认领。
	//
	// 续的是内存里有实体的全部玩家,不看可不可改:冻结、交接、退出中的实体同样握着还没落定的状态,
	// 在存盘落定、实体销毁之前被判死接管同样会丢。实体一销毁就不再续。
	// 身份确认时不写:节点在 etcd 在册时判死的前提不成立,用不到它,平时零开销。
	// 时序:身份不确认比 etcd 租约到期早半个租约,scene_manager 判死还要再等一个再入屏障(缺省 20 秒),
	// 而第一轮续期 kHolderLeaseRenewIntervalSec 秒内就覆盖全部玩家,一定先于最早可能的接管。
	//
	// 这一层只管不去抢活着的持有者,安全性不靠它:租约续不上时 scene_manager 照旧按判死接管,存档由 TiDB 写权行围住,
	// 只丢不盖,丢失上限回到上面的补存间隔。
	constexpr uint64_t kHolderLeaseRenewIntervalSec = 3;

	// 补存与续租的节奏:是否已进入补存(进出时各打一条日志,从补存回到确认时开始恢复尾段)、恢复尾段还剩几拍,
	// 以及补存与续租各自下一秒轮到的槽。只在 scene 逻辑线程上读写;
	// SetNodeIdentityProbe 每次调用都清零,新的探针从第 0 槽、未进入补存、不在尾段算起。
	struct IdentityAtRiskSaveState
	{
		bool atRisk = false;
		uint64_t recoveryTailTicksLeft = 0;
		uint64_t slot = 0;
		uint64_t leaseSlot = 0;
	};
	thread_local IdentityAtRiskSaveState tlsIdentityAtRiskSave;

	// 续租失败的累计条数(没发出去,或应答不是 OK)与上一次报告时的值。应答回调可能晚于探针重置才到,所以不放进上面的节奏状态。
	thread_local uint64_t tlsHolderLeaseRenewFailures = 0;
	thread_local uint64_t tlsHolderLeaseRenewFailuresReported = 0;
	// 单测注入的发送函数,生产恒为空。
	thread_local PlayerLifecycleSystem::HolderLeaseSender tlsHolderLeaseSenderForTest;

	// 发一条续期。返回 false = 没发出去(玩家域 Redis 未连接、该 slot 无主或排队已满)。
	bool SendHolderLease(Guid playerId, const std::string &instance)
	{
		if (tlsHolderLeaseSenderForTest)
		{
			return tlsHolderLeaseSenderForTest(playerId, instance);
		}
		const std::string key = player_ownership::HolderLeaseRedisKey(playerId);
		const std::string_view ttlMs = player_ownership::kHolderLeaseTtlMs;
		const int sent = tlsPlayerRedis.command(
			[](hiredis::Hiredis *, redisReply *reply)
			{
				// 空应答 = 结果未知,错误应答 = 被拒:都当没续上,下一轮照常再发。
				if (reply == nullptr || reply->type != REDIS_REPLY_STATUS)
				{
					++tlsHolderLeaseRenewFailures;
				}
			},
			"SET %b %b PX %b", key.data(), key.size(), instance.data(), instance.size(), ttlMs.data(), ttlMs.size());
		return sent == REDIS_OK;
	}

	// 写法同 EnsureTravelFreezeCapTimer:节点入口注入身份探针时在当前线程的 EventLoop 上挂一次,没有 loop(单测宿主)直接返回。
	// 每秒看一次身份,补存与续租的节奏由各自的函数控制;loop 析构时定时器随之销毁。
	// 先续租后补存:租约是不被接管的前提,不让它排在一批存盘后面。
	void EnsureIdentityAtRiskSaveTimer()
	{
		static thread_local bool armed = false;
		if (armed)
		{
			return;
		}
		auto *loop = muduo::net::EventLoop::getEventLoopOfCurrentThread();
		if (loop == nullptr)
		{
			return;
		}
		armed = true;
		loop->runEvery(1.0, []
					   {
						   PlayerLifecycleSystem::RenewHolderLeasesAtRisk();
						   PlayerLifecycleSystem::RunIdentityAtRiskSaves();
					   });
	}
} // namespace

void PlayerLifecycleSystem::SetHolderLeaseSenderForTest(HolderLeaseSender sender)
{
	tlsHolderLeaseSenderForTest = std::move(sender);
}

namespace
{
	// 托管在场心跳没发出去、或应答不是 OK 的累计条数与上一次报告时的值(本线程)。应答回调晚于报告才到时计入下一次。
	thread_local uint64_t tlsHostedPresenceFailures = 0;
	thread_local uint64_t tlsHostedPresenceFailuresReported = 0;
	// 单测注入的发送函数,生产恒为空。
	thread_local PlayerLifecycleSystem::HostedPresenceSender tlsHostedPresenceSenderForTest;

	// 发一条心跳(和可选的归位信息)。返回 false = 心跳没发出去(玩家域 Redis 未连接、该 slot 无主或排队已满)。
	// 两条 SET 各自独立:心跳与归位信息不需要原子,任一失败都由下一个周期重写。
	bool SendHostedPresence(const PlayerLifecycleSystem::HostedPresenceWrite &write, const std::string &instance)
	{
		if (tlsHostedPresenceSenderForTest)
		{
			return tlsHostedPresenceSenderForTest(write);
		}
		const auto countFailure = [](hiredis::Hiredis *, redisReply *reply)
		{
			// 空应答 = 结果未知,错误应答 = 被拒:都当没写上,下一个周期照常再写。
			if (reply == nullptr || reply->type != REDIS_REPLY_STATUS)
			{
				++tlsHostedPresenceFailures;
			}
		};
		const std::string presenceKey = player_ownership::HostedPresenceRedisKey(write.playerId);
		const std::string presenceTtlMs =
			std::to_string(std::chrono::duration_cast<std::chrono::milliseconds>(hosted_presence::kPresenceTtl).count());
		const int sent = tlsPlayerRedis.command(countFailure, "SET %b %b PX %b", presenceKey.data(), presenceKey.size(),
												instance.data(), instance.size(), presenceTtlMs.data(), presenceTtlMs.size());
		if (sent != REDIS_OK)
		{
			return false;
		}
		if (!write.returnRecord.empty() && write.returnTtlSec > 0)
		{
			const std::string returnKey = player_ownership::HostedReturnRedisKey(write.playerId);
			const std::string returnTtlSec = std::to_string(write.returnTtlSec);
			if (tlsPlayerRedis.command(countFailure, "SET %b %b EX %b", returnKey.data(), returnKey.size(),
									   write.returnRecord.data(), write.returnRecord.size(), returnTtlSec.data(),
									   returnTtlSec.size()) != REDIS_OK)
			{
				++tlsHostedPresenceFailures;
			}
		}
		return true;
	}
} // namespace

void PlayerLifecycleSystem::SetHostedPresenceSenderForTest(HostedPresenceSender sender)
{
	tlsHostedPresenceSenderForTest = std::move(sender);
}

void PlayerLifecycleSystem::RefreshHostedPresence(uint64_t nowUnixSec)
{
	// 本节点对其负责的托管角色(hosted_presence.h 文件头的四种),到了自己那一秒的各续一次。先收集后发:发送不改任何表。
	std::vector<HostedPresenceWrite> writes;
	std::unordered_set<Guid> covered;
	const auto due = [nowUnixSec, &covered](Guid playerId)
	{
		return hosted_presence::IsRefreshDue(playerId, nowUnixSec) && covered.insert(playerId).second;
	};

	// 1. 托管着的:心跳 + 归位信息。判据与组队跟随的托管判定同一个(IsHosting);普通 25 秒保留与快到期的不算。
	const uint32_t zoneId = GetZoneId();
	auto view = tlsEcs.actorRegistry.view<PlayerConnectionLostComp>();
	for (const auto entity : view)
	{
		const auto &held = view.get<PlayerConnectionLostComp>(entity);
		if (!connection_lost_hold::IsHosting(held.hostingStarted, held.afkPass, held.afkPassExpiresAtSec, nowUnixSec))
		{
			continue;
		}
		const auto *guid = tlsEcs.actorRegistry.try_get<PlayerGuidComp>(entity);
		if (guid == nullptr || !due(guid->value))
		{
			continue;
		}
		// 挂机月卡投影随心跳补写一次(只读组件、只发 SET):Redis 丢了键,player_locator 下一次续租前就补回来了
		// (docs/design/afk-monthly-card.md §5.2 第 3 条)。
		AfkPassSystem::RefreshProjection(entity, nowUnixSec);
		HostedPresenceWrite write;
		write.playerId = guid->value;
		// 归属修订取本节点入场登记的那一份(托管落点、改派请求填的也是它,SendCorrelatedEnterScene)。缺了只续心跳:
		// 没有修订就组不出合法的归位请求,宁可不写。
		const auto *admission = tlsEcs.actorRegistry.try_get<PlayerRoleAdmissionComp>(entity);
		const uint64_t ownerRevision = admission != nullptr ? admission->ownerRevision : 0;
		if (hosted_presence::ReturnRecordWritable(zoneId, ownerRevision, held.sessionId, held.loginGeneration))
		{
			write.returnRecord = hosted_presence::FormatReturnRecord(zoneId, ownerRevision, held.sessionId, held.loginGeneration);
			write.returnTtlSec = hosted_presence::ReturnRecordTtlSec(held.afkPassExpiresAtSec, nowUnixSec);
		}
		writes.push_back(std::move(write));
	}
	// 2. 带着托管改派票据退出中(保留组件已在退出入口摘掉,票据还没派发)。
	for (const auto &[playerId, ticket] : tlsEmergencyRelocateTickets)
	{
		if (ticket.hosted.has_value() && due(playerId))
		{
			writes.push_back(HostedPresenceWrite{playerId});
		}
	}
	// 3. 托管改派的待确认条目(源节点,派发之后到有结论之前,含有界重发的等待)。
	tlsRelocateConfirms.ForEachEntry([&](const relocate_confirm::Entry &entry)
	{
		if (entry.hosted && due(entry.playerId))
		{
			writes.push_back(HostedPresenceWrite{entry.playerId});
		}
	});
	// 4. 托管落点的看护(目标节点,事件到了、实体还没建出来)。
	for (const auto &[playerId, entry] : tlsHostedPlacementWatches)
	{
		if (due(playerId))
		{
			writes.push_back(HostedPresenceWrite{playerId});
		}
	}
	if (writes.empty())
	{
		return;
	}

	const std::string &instance = GetNodeInfo().node_uuid();
	uint64_t notSent = 0;
	for (const auto &write : writes)
	{
		if (!SendHostedPresence(write, instance))
		{
			++notSent;
		}
	}
	tlsHostedPresenceFailures += notSent;
	if (tlsHostedPresenceFailures != tlsHostedPresenceFailuresReported)
	{
		// 每秒至多一条:心跳一直写不上时,过期之后 player_locator 会把这些托管角色当成没人负责、发托管归位;
		// scene_manager 看到他还在本节点上会原样再投一次托管落点(同落点幂等),不会把人从这里带走。
		LOG_ERROR << "[HostedPresence] hosted presence writes failed (player-domain Redis unreachable or refusing writes): failed_since_last_report="
				  << (tlsHostedPresenceFailures - tlsHostedPresenceFailuresReported) << " not_sent_this_tick=" << notSent
				  << " attempted_this_tick=" << writes.size();
		tlsHostedPresenceFailuresReported = tlsHostedPresenceFailures;
	}
}

void PlayerLifecycleSystem::RenewHolderLeasesAtRisk()
{
	// 与 RunIdentityAtRiskSaves 同一个前提:注入了探针、身份不确认、有玩家。
	if (!tlsNodeIdentityProbe || IsNodeIdentityConfirmed() || tlsEcs.playerList.empty())
	{
		return;
	}
	auto &state = tlsIdentityAtRiskSave;
	const uint64_t currentSlot = state.leaseSlot;
	state.leaseSlot = (state.leaseSlot + 1) % kHolderLeaseRenewIntervalSec;
	const std::string &instance = GetNodeInfo().node_uuid();
	uint64_t notSent = 0;
	for (const auto &entry : tlsEcs.playerList)
	{
		if (entry.first % kHolderLeaseRenewIntervalSec != currentSlot || !tlsEcs.actorRegistry.valid(entry.second))
		{
			continue;
		}
		if (!SendHolderLease(entry.first, instance))
		{
			++notSent;
		}
	}
	tlsHolderLeaseRenewFailures += notSent;
	if (tlsHolderLeaseRenewFailures != tlsHolderLeaseRenewFailuresReported)
	{
		// 每秒至多一条:续不上时 scene_manager 会在租约过期后照旧按判死接管,这期间只剩补存兜底。
		LOG_ERROR << "[IdentityAtRisk] holder lease renewals failed (player-domain Redis unreachable or refusing writes): failed_since_last_report="
				  << (tlsHolderLeaseRenewFailures - tlsHolderLeaseRenewFailuresReported) << " not_sent_this_tick=" << notSent
				  << "; once the leases expire scene_manager may take these players over, losing up to "
				  << kIdentityAtRiskSaveIntervalSec << "s of progress (metric=holder_lease_renew_failed)";
		tlsHolderLeaseRenewFailuresReported = tlsHolderLeaseRenewFailures;
	}
}

void PlayerLifecycleSystem::RunIdentityAtRiskSaves()
{
	auto &state = tlsIdentityAtRiskSave;
	// 探针被清掉(停机时节点入口会清)说明不再由节点身份管着,不算身份不确认。
	if (!tlsNodeIdentityProbe)
	{
		return;
	}
	// 恢复尾段最后一轮(kIdentityRecoveryTailSec):没有改动也强制写一笔,由 go/db 核对写权还在。
	bool verifyClaim = false;
	if (IsNodeIdentityConfirmed())
	{
		if (state.atRisk)
		{
			state.atRisk = false;
			state.recoveryTailTicksLeft = kIdentityRecoveryTailSec;
			LOG_WARN << "[IdentityAtRisk] node identity confirmed again; keeping the " << kIdentityAtRiskSaveIntervalSec
					 << "s save cadence for another " << kIdentityRecoveryTailSec
					 << "s because a takeover decided while it was unconfirmed may still land (metric=identity_at_risk_saves)";
		}
		if (state.recoveryTailTicksLeft == 0)
		{
			return;
		}
		--state.recoveryTailTicksLeft;
		verifyClaim = state.recoveryTailTicksLeft < kIdentityAtRiskSaveIntervalSec;
		if (state.recoveryTailTicksLeft == 0)
		{
			LOG_WARN << "[IdentityAtRisk] recovery tail ends with this pass; back to the periodic save cadence";
		}
	}
	else if (tlsEcs.playerList.empty())
	{
		return; // 启动期(租约还没授予)也走到这里:没有玩家就没有要补的,也不打日志
	}
	else if (!state.atRisk)
	{
		state.atRisk = true;
		state.slot = 0;
		LOG_WARN << "[IdentityAtRisk] node identity is no longer confirmed (etcd keepalive late, re-registering or evacuating);"
				 << " saving every player every " << kIdentityAtRiskSaveIntervalSec << "s until it is, so a takeover loses at most that much"
				 << " (online=" << tlsEcs.playerList.size() << ", metric=identity_at_risk_saves)";
	}
	const uint64_t currentSlot = state.slot;
	state.slot = (state.slot + 1) % kIdentityAtRiskSaveIntervalSec;
	// 先收集后存:存盘的回调不会在这一轮同步回来,但不在遍历 playerList 时调可能改它的东西,和定时存盘一样稳妥。
	std::vector<entt::entity> players;
	for (const auto &entry : tlsEcs.playerList)
	{
		if (entry.first % kIdentityAtRiskSaveIntervalSec == currentSlot && IsPlayerMutable(entry.second))
		{
			players.push_back(entry.second);
		}
	}
	for (const auto player : players)
	{
		if (tlsEcs.actorRegistry.valid(player))
		{
			SavePlayerImpl(player, /*allowSkipWhenPersisted=*/!verifyClaim);
		}
	}
}

void PlayerLifecycleSystem::SetNodeIdentityProbe(std::function<bool()> probe)
{
	tlsNodeIdentityProbe = std::move(probe);
	tlsIdentityAtRiskSave = {};
	// 只有真的注入了探针才挂补存定时器:没有探针时 IsNodeIdentityConfirmed 恒为假(fail-closed),挂上会一直补存。
	if (tlsNodeIdentityProbe)
	{
		EnsureIdentityAtRiskSaveTimer();
	}
}

void PlayerLifecycleSystem::EnforceTravelFreezeCaps(travel_freeze_cap::Clock::time_point now)
{
	// 先收集、后处置:处置会摘组件 / 销毁实体,遍历 view 时改 registry 是未定义行为。
	// 不排除退出中的实体:骨架没有给退出开例外。原先想排除它的理由(退出链 M4 可能正在等一笔更早的未落地存盘)
	// 由 ConcludeHandoffAfterMarkSent 的"有未落地存盘就推迟销毁"覆盖。
	// 只读写已有组件的字段(ElapsedSinceFreeze 可能补记打点),不 emplace、不 get_or_emplace。
	std::vector<Guid> due;
	std::vector<Guid> revocationReplays;
	std::vector<Guid> verifyRetries;
	auto view = tlsEcs.actorRegistry.view<PlayerTravelHandoffComp>();
	for (const auto entity : view)
	{
		const auto *guid = tlsEcs.actorRegistry.try_get<PlayerGuidComp>(entity);
		if (guid == nullptr)
		{
			// 交接组件只由 StartTravelHandoff 挂,那里要求实体有 Guid;没有 Guid 的实体既回查不到也处置不了。
			continue;
		}
		auto &travel = view.get<PlayerTravelHandoffComp>(entity);
		if (ElapsedSinceFreeze(travel, guid->value, now) < travel_freeze_cap::kFreezeCap)
		{
			if (travel_freeze_cap::ShouldReplayRevocation(!travel.cancelFence.empty(), travel.cancellationPending,
					travel.cancellationRefused))
			{
				revocationReplays.push_back(guid->value);
			}
			if (travel.verifyRetryReason)
			{
				verifyRetries.push_back(guid->value);
			}
			continue;
		}
		due.push_back(guid->value);
	}
	for (const Guid playerId : due)
	{
		ExpireTravelFreeze(playerId, now);
	}
	// 撤销结果未知(Redis 未连接 / 命令没发出 / 空应答或 ERROR)的,按已固定的同一候选重放:AbortTravelHandoff 在 cancelFence
	// 已固定时只重放它,原因与 tip 口径沿用首次撤销时记在组件上的。只由这个 1s 扫描驱动,不在 Redis 重连成功时补发
	// (infra-reconnect-overview.md R14)。修前没人重发,一次丢包就让本可原地解冻的玩家冻满上限被销毁 + 踢线
	// (cross-zone-scene-travel.md「2026-12-07 撤销结果未知重放」)。
	for (const Guid playerId : revocationReplays)
	{
		// 按 id 重查:前面的处置可能已经改了 registry。原因先拷出来:确认解冻的分支会摘掉组件。
		const auto entity = tlsEcs.GetPlayer(playerId);
		const auto *travel = tlsEcs.actorRegistry.valid(entity) ? tlsEcs.actorRegistry.try_get<PlayerTravelHandoffComp>(entity)
															   : nullptr;
		if (travel == nullptr || !travel_freeze_cap::ShouldReplayRevocation(!travel->cancelFence.empty(),
									 travel->cancellationPending, travel->cancellationRefused))
		{
			continue;
		}
		const std::string reason = travel->cancellationReason;
		AbortTravelHandoff(playerId, reason.c_str(), travel->cancellationNotifyFailure);
	}
	// 核实或恢复没有结果的,再核实一次(候选都已固定,重放幂等;证据取组件上记下的)。撤销或恢复还在途的等它回来,下一拍再看。
	// Redis 断着时不试也不计,连上之后最迟一拍就补上。原先是重挂一个 30s 看门狗:首次核实晚于冻结 40s 时,它到期已经过了
	// 70s 上限,等于没有重试,一次丢包就把本可原地解冻的玩家销毁 + 踢线
	// (cross-zone-scene-travel.md「2026-12-22 核实没有结果改由冻结扫描重做」)。
	if (!tlsPlayerRedis.connected())
	{
		return;
	}
	for (const Guid playerId : verifyRetries)
	{
		const auto entity = tlsEcs.GetPlayer(playerId);
		const auto *travel = tlsEcs.actorRegistry.valid(entity) ? tlsEcs.actorRegistry.try_get<PlayerTravelHandoffComp>(entity)
															   : nullptr;
		if (travel == nullptr || !travel->verifyRetryReason || travel->cancellationPending)
		{
			continue;
		}
		const std::string reason = *travel->verifyRetryReason; // 核实一开始就清空组件上的这份,先拷出来
		ResolveTravelOutcome(playerId, travel->requestedAtMs, reason.c_str(), travel_outcome::Evidence::kNoReply);
	}
}

void PlayerLifecycleSystem::ExpireTravelFreeze(Guid playerId, travel_freeze_cap::Clock::time_point now)
{
	// 按 id 重查、重算、重判:收集之后前一个玩家的处置可能已经改了 registry,不信任收集阶段的结论。
	const auto playerEntity = tlsEcs.GetPlayer(playerId);
	if (!tlsEcs.actorRegistry.valid(playerEntity))
	{
		return;
	}
	auto *travel = tlsEcs.actorRegistry.try_get<PlayerTravelHandoffComp>(playerEntity);
	if (travel == nullptr)
	{
		return;
	}
	const auto frozenFor = ElapsedSinceFreeze(*travel, playerId, now);
	const auto action =
		travel_freeze_cap::DecideFreezeCap(frozenFor, travel_freeze_cap::IsHandoffMarkSent(travel->requestedAtMs));
	switch (action)
	{
	case travel_freeze_cap::FreezeCapAction::kNone:
		return;
	case travel_freeze_cap::FreezeCapAction::kDestroyMarkNeverSent:
		// 标记没发出也可能有迟到的发布方;交接资格的撤销没确认之前不能解冻,到上限只做不存盘销毁。
		// 有未落定的存盘先等它落定(推迟只计一次),下一拍再判。
		if (HasUnsettledPlayerSave(playerId))
		{
			if (!travel->destroyDeferralReported)
			{
				travel->destroyDeferralReported = true;
				travel_handoff_stats::Inc(travel_handoff_stats::Get().destroyDeferredUnsettledSave);
			}
			return;
		}
		travel_handoff_stats::Inc(travel_handoff_stats::Get().freezeCapReached);
		ObserveTravelHandoffEnded(playerEntity, travel_handoff_stats::Get().aborted);
		if (HasLiveGateSession(playerEntity, playerId))
		{
			SendTipAndKickToClient(playerEntity, static_cast<uint32_t>(kEnterSceneFailed));
		}
		DestroyDeposedPlayer(playerId, "handoff_revocation_unconfirmed_at_freeze_cap");
		return;
	case travel_freeze_cap::FreezeCapAction::kConcludeAfterMarkSent:
		// 标记已发出:归属在本节点核实不了,永不解冻。推迟销毁(有未落地存盘)时不计数,下一拍再判。
		if (ConcludeHandoffAfterMarkSent(playerId, travel_freeze_cap::MarkSentSite::kFreezeCap, now))
		{
			travel_handoff_stats::Inc(travel_handoff_stats::Get().freezeCapReached);
		}
		return;
	case travel_freeze_cap::FreezeCapAction::kCount:
		break;
	}
	LOG_ERROR << "[ZoneTravel][FreezeCap] player=" << playerId << " unexpected freeze cap action "
			  << static_cast<uint32_t>(action) << "; leaving the handoff to the next sweep";
}

bool PlayerLifecycleSystem::ConcludeHandoffAfterMarkSent(Guid playerId, travel_freeze_cap::MarkSentSite site,
														 travel_freeze_cap::Clock::time_point now)
{
	const auto playerEntity = tlsEcs.GetPlayer(playerId);
	if (!tlsEcs.actorRegistry.valid(playerEntity))
	{
		return true; // 已被别的路径收尾(退出 / 放行 / 废黜),幂等
	}
	auto *travel = tlsEcs.actorRegistry.try_get<PlayerTravelHandoffComp>(playerEntity);
	if (travel == nullptr)
	{
		return true;
	}
	const char *siteName = travel_freeze_cap::MarkSentSiteName(site);

	// 前置条件被破坏(调用方以为 SET 已发出,其实没有):SET 未发出一侧解冻是安全的(I0),不能反过来销毁一个
	// 本可以原地恢复的玩家。
	if (!travel_freeze_cap::IsHandoffMarkSent(travel->requestedAtMs))
	{
		LOG_ERROR << "[ZoneTravel][MarkSentDestroy] player=" << playerId << " site=" << siteName
				  << ": called although the handoff mark was never sent (requested_at_ms=0); unfreezing instead";
		AbortTravelHandoff(playerId, "mark-sent conclusion reached without a sent handoff mark");
		return true;
	}

	// 有未落地的存盘:此刻不存盘销毁,那笔在途 / 排队的写随后落地会把盘改回中间态,成为永久状态(与退出链 M4
	// 同一个顾虑)。数据一致性优先于活性:推迟,返回 false,由下一拍上限扫描重判。StartTravelHandoff 的快路径补写
	// 落地之后这里不可达(SET 发出后本节点不再产生新的存盘,发出前已确认没有未落地的存盘),它是冻结硬上限唯一允许的
	// 例外 —— PlayerStoreClient 在存盘服务不可用时无限重试,推迟可能没有上界,所以每次交接只告警一次。
	if (HasUnsettledPlayerSave(playerId))
	{
		if (!travel->destroyDeferralReported)
		{
			travel->destroyDeferralReported = true;
			travel_handoff_stats::Inc(travel_handoff_stats::Get().destroyDeferredUnsettledSave);
			LOG_ERROR << "[ZoneTravel][MarkSentDestroy] player=" << playerId << " site=" << siteName
					  << ": unsettled save still pending; deferring destroy until it lands"
					  << " (metric=destroy_deferred_unsettled_save)";
		}
		return false;
	}

	// 先抄后毁:DestroyDeposedPlayer 会摘组件、销毁实体。
	const uint32_t targetZoneId = travel->targetZoneId;
	const bool crossZone = targetZoneId != GetZoneId();
	const std::string markValue = player_ownership::HandoffRedisValue(travel->markEpoch, travel->requestedAtMs);
	const uint64_t enterSceneCorrelationId = travel->enterSceneCorrelationId;
	const char *evidenceName =
		travel->hasRecordedEvidence
			? travel_outcome::EvidenceName(static_cast<travel_outcome::Evidence>(travel->recordedEvidence))
			: "none";
	const auto frozenMs =
		std::chrono::duration_cast<std::chrono::milliseconds>(ElapsedSinceFreeze(*travel, playerId, now)).count();
	const bool exiting = tlsEcs.actorRegistry.any_of<UnregisterPlayer>(playerEntity);
	// 退出中的实体客户端已断开,会话由退出流程收尾;会话已被取代 / 解绑时发 34 可能踢掉别人。
	const bool kick = !exiting && HasLiveGateSession(playerEntity, playerId);

	// 上限这一支是"两道看门狗与晚发闸都没能收敛"的信号、回执异常这一支应恒不出现(键被淘汰 / 新旧 SM 混跑 / 数据写坏),
	// 两者打 ERROR;其余三支是已知的窄窗口,打 WARN。
	// "(ownership UNKNOWN, not confirmed moved)" 是给 runbook 判读的:随后 DestroyDeposedPlayer 那行打的是
	// "(local state abandoned)",只说明本地实体被丢弃,不表示归属已确认转移。字段顺序与原文是 runbook 的 grep 依据,改动要同步 runbook。
	const std::string detail =
		std::string("[ZoneTravel][MarkSentDestroy] player=") + std::to_string(playerId) + " site=" + siteName +
		" target_zone=" + std::to_string(targetZoneId) + (crossZone ? "(cross-zone)" : "(same-zone)") +
		" mark=" + markValue + " enter_scene_sent=" + (enterSceneCorrelationId != 0 ? "1" : "0") +
		" corr=" + std::to_string(enterSceneCorrelationId) + " evidence=" + evidenceName +
		" frozen_ms=" + std::to_string(frozenMs) + " exiting=" + (exiting ? "1" : "0") + " kick=" + (kick ? "1" : "0") +
		": handoff mark already sent and ownership cannot be verified here; destroying without persisting"
		" (ownership UNKNOWN, not confirmed moved)";
	if (site == travel_freeze_cap::MarkSentSite::kFreezeCap || site == travel_freeze_cap::MarkSentSite::kReceiptAnomaly)
	{
		LOG_ERROR << detail;
	}
	else
	{
		LOG_WARN << detail;
	}

	// 必须先踢再销毁:DestroyDeposedPlayer 会摘会话(RemovePlayerSession),之后 tip 与 34 都发不出去。
	// 34 的 reason.id 就是这个 tip 码,客户端用 DescribeKickReason 显示原因后回选服重登。
	if (kick)
	{
		travel_handoff_stats::Inc(travel_handoff_stats::Get().markSentClientReset);
		SendTipAndKickToClient(playerEntity, crossZone ? static_cast<uint32_t>(kZoneTravelTargetBusy)
													   : static_cast<uint32_t>(kEnterSceneFailed));
	}
	// 终态计数排在摘 PlayerFrozenComp 之前(要读冻结起点)。travel 指针到此为止不再使用。
	ObserveTravelHandoffEnded(playerEntity, travel_handoff_stats::Get().markSentDestroyed);
	// 不发任何 Redis 命令、不撤回标记:理由见头文件。销毁之后标记起断线释放标记(A1′)的作用。
	DestroyDeposedPlayer(playerId, siteName);
	return true;
}

void PlayerLifecycleSystem::ResumeTravelAfterRevocation(Guid playerId, uint64_t requestedAtMs, uint64_t targetEpoch,
    const std::string& originalLocation, const std::string& reason, travel_outcome::Evidence evidence)
{
    const auto entity = tlsEcs.GetPlayer(playerId);
    auto* travel = tlsEcs.actorRegistry.valid(entity) ? tlsEcs.actorRegistry.try_get<PlayerTravelHandoffComp>(entity) : nullptr;
    if (!travel || travel->requestedAtMs != requestedAtMs) return;
    if (travel->cancellationPending) {
        // 撤销或恢复还没回来:不并发,记下还欠一次核实,等它回来由 1s 冻结扫描重做。取证先把原件换成 R 之后,在途的撤销
        // 只会回 0、不再重放;不记下来就没有人再恢复,玩家冻满上限被销毁。
        travel->verifyRetryReason = reason;
        return;
    }
    auto record = handoff_sql_barrier::ParseFence(travel->revokedFence);
    if (!record || record->state != handoff_sql_barrier::FenceState::kRevoked) return;
    const auto oldEpoch = record->ownerEpoch;
    // 只认两种目标:原 epoch(B4 未变)或回滚之后的 epoch(B5)。墙钟地板之后铸造不再恰好 +1,回滚值只保证
    // ≥ 原 epoch + 2(ClassifyOwnership 已按回执与 location 交叉核过);kResumeFenceLua 按同一条规则再核一次。
    if (targetEpoch != oldEpoch && (oldEpoch > UINT64_MAX - 2 || targetEpoch < oldEpoch + 2)) return;
    if (travel->resumeFence.empty()) {
        record->ownerEpoch = targetEpoch; record->state = handoff_sql_barrier::FenceState::kHeld;
        record->token = handoff_sql_barrier::NewFenceToken();
        const auto candidate = handoff_sql_barrier::EncodeFence(*record);
        if (!candidate) return;
        travel->resumeFence = *candidate;
        travel->resumeOwnerEpoch = targetEpoch;
        travel->resumeLocation = originalLocation;
    }
    if (targetEpoch != travel->resumeOwnerEpoch || originalLocation != travel->resumeLocation) return;
    // 恢复结果未知(Redis 未连接 / 命令没发出 / 空应答或 ERROR)与取证同一口径(判定表 B2):保持冻结,由 1s 冻结扫描经
    // ResolveTravelOutcome 按已固定的同一候选重发(kResumeFenceLua 对已落地的同一候选幂等回 1),终局仍归冻结硬上限。
    // 整数 0 是明确拒绝(owner / location 已变、又有标记、原件被轮换),不重发。
    if (!tlsPlayerRedis.connected()) {
        LOG_ERROR << "[ZoneTravel] cannot resume player " << playerId << " after revocation (" << reason
                  << "): zone redis unavailable; keeping the player frozen, the freeze sweep retries";
        DeferTravelVerify(*travel, reason);
        return;
    }
    const std::string next = travel->resumeFence;
    const auto original = travel->holderFence;
    const auto revoked = travel->revokedFence;
    const auto frozenAt = travel->frozenAtSteady;
    travel->cancellationPending = true;
    const int sent = tlsPlayerRedis.command([playerId, requestedAtMs, entity, original, frozenAt, targetEpoch, oldEpoch, next, reason, evidence]
        (hiredis::Hiredis*, redisReply* reply) {
        if (tlsEcs.GetPlayer(playerId) != entity || !tlsEcs.actorRegistry.valid(entity)) return;
        auto* pending = tlsEcs.actorRegistry.try_get<PlayerTravelHandoffComp>(entity);
        auto* owner = tlsEcs.actorRegistry.try_get<PlayerOwnerEpochComp>(entity);
        if (!pending || !owner || pending->holderFence != original || pending->frozenAtSteady != frozenAt) return;
        pending->cancellationPending = false;
        if (!reply || reply->type != REDIS_REPLY_INTEGER) {
            LOG_ERROR << "[ZoneTravel] resume after revocation failed or returned a malformed reply for player " << playerId
                      << " (" << reason
                      << (reply != nullptr && reply->type == REDIS_REPLY_ERROR && reply->str != nullptr
                              ? std::string(", err=") + reply->str : std::string())
                      << "); keeping the player frozen, the freeze sweep retries";
            DeferTravelVerify(*pending, reason);
            return;
        }
        if (reply->integer != 1) {
            LOG_WARN << "[ZoneTravel] resume after revocation refused for player " << playerId << " (" << reason
                     << ", result=" << reply->integer << "); keeping the player frozen until the freeze cap";
            return;
        }
        // 先抬 epoch、后摘交接组件(AbortTravelHandoff),两步在这次回调里同步完成:HandleReleaseFromSceneManager 的
        // 期望 owner_epoch 比对与 release_fence 的「交接在途」守卫都依赖这个顺序,不得拆开或改成异步。
        owner->epoch = targetEpoch; owner->handoffFence = next;
        pending->revokedFence = next; pending->markEpoch = 0;
        if (targetEpoch != oldEpoch) travel_handoff_stats::Inc(travel_handoff_stats::Get().rolledBackAdopted);
        AbortTravelHandoff(playerId, reason.c_str(), evidence != travel_outcome::Evidence::kSucceeded);
        if (targetEpoch != oldEpoch) SavePlayerImpl(entity, false);
    }, "EVAL %s 4 %s %s %s %s %b %b %s %b", handoff_sql_barrier::kResumeFenceLua.c_str(),
        player_ownership::OwnerEpochRedisKey(playerId).c_str(), player_ownership::HandoffFenceRedisKey(playerId).c_str(),
        player_ownership::HandoffRedisKey(playerId).c_str(), player_ownership::LocationRedisKey(playerId).c_str(),
        revoked.data(), revoked.size(), next.data(), next.size(), std::to_string(targetEpoch).c_str(),
        originalLocation.data(), originalLocation.size());
    if (sent != REDIS_OK) {
        travel->cancellationPending = false;
        LOG_ERROR << "[ZoneTravel] redis command dispatch failed while resuming player " << playerId
                  << " after revocation; keeping the player frozen, the freeze sweep retries";
        DeferTravelVerify(*travel, reason);
    }
}

void PlayerLifecycleSystem::AbortTravelHandoff(Guid playerId, const char *reason, bool notifyFailure)
{
	const auto playerEntity = tlsEcs.GetPlayer(playerId);
	if (!tlsEcs.actorRegistry.valid(playerEntity))
	{
		return;
	}
	auto *travel = tlsEcs.actorRegistry.try_get<PlayerTravelHandoffComp>(playerEntity);
	if (travel == nullptr)
	{
		return; // 已经没有交接意图(应答与看门狗只有一个能赢),幂等
	}
    auto* mutableTravel = tlsEcs.actorRegistry.try_get<PlayerTravelHandoffComp>(playerEntity);
    const auto* holder = tlsEcs.actorRegistry.try_get<PlayerOwnerEpochComp>(playerEntity);
    const auto resumed = handoff_sql_barrier::ParseFence(travel->revokedFence);
    const bool confirmed = resumed && resumed->state == handoff_sql_barrier::FenceState::kHeld
        && holder && holder->handoffFence == travel->revokedFence;
    if (!confirmed) {
        if (travel->cancellationPending) return;
        if (mutableTravel->cancelFence.empty()) {
            const auto candidate = handoff_sql_barrier::RotateFence(travel->holderFence, handoff_sql_barrier::FenceState::kHeld);
            if (!candidate) return;
            mutableTravel->cancelFence = *candidate;
            mutableTravel->cancellationReason = reason;
            mutableTravel->cancellationNotifyFailure = notifyFailure;
        }
        const auto next = std::optional<std::string>(mutableTravel->cancelFence);
        if (!next || !tlsPlayerRedis.connected()) return; // 保持冻结，不以TTL推断撤销成功。
        mutableTravel->cancellationPending = true;
        const auto original = travel->holderFence;
        const auto published = travel->publishedFence.empty() ? original : travel->publishedFence;
        const auto stamp = travel->requestedAtMs;
        const auto frozenAt = travel->frozenAtSteady;
        const std::string reasonText = mutableTravel->cancellationReason;
        notifyFailure = mutableTravel->cancellationNotifyFailure;
        const int sent = tlsPlayerRedis.command([playerId, playerEntity, original, next = *next, frozenAt, reasonText, notifyFailure]
            (hiredis::Hiredis*, redisReply* reply) {
            if (tlsEcs.GetPlayer(playerId) != playerEntity || !tlsEcs.actorRegistry.valid(playerEntity)) return;
            auto* pending = tlsEcs.actorRegistry.try_get<PlayerTravelHandoffComp>(playerEntity);
            auto* owner = tlsEcs.actorRegistry.try_get<PlayerOwnerEpochComp>(playerEntity);
            if (!pending || !owner || pending->holderFence != original || pending->frozenAtSteady != frozenAt) return;
            pending->cancellationPending = false;
            if (!reply || reply->type != REDIS_REPLY_INTEGER) {
                LOG_WARN << "[ZoneTravel] handoff revocation outcome unknown for player " << playerId << " (" << reasonText
                         << (reply != nullptr && reply->type == REDIS_REPLY_ERROR && reply->str != nullptr
                                 ? std::string(", err=") + reply->str : std::string())
                         << "); keeping the player frozen, the freeze sweep replays the same candidate";
                return;
            }
            // 0只证明原资格已被取代，不能借此销毁可能即将被新入场复用的实体；仍冻结到新ctx或原硬上限，也不再重放。
            // 脚本契约之外的整数按结果未知，交给1s扫描重放(travel_freeze_cap::ShouldReplayRevocation)。
            if (reply->integer == 0) { pending->cancellationRefused = true; return; }
            if (reply->integer != 1) return;
            owner->handoffFence = next; pending->revokedFence = next; pending->markEpoch = 0;
            AbortTravelHandoff(playerId, reasonText.c_str(), notifyFailure);
        }, "EVAL %s 3 %s %s %s %b %b %b %s", handoff_sql_barrier::kRevokeFenceLua.c_str(),
            player_ownership::OwnerEpochRedisKey(playerId).c_str(),
            player_ownership::HandoffFenceRedisKey(playerId).c_str(), player_ownership::HandoffRedisKey(playerId).c_str(),
            original.data(), original.size(), published.data(), published.size(), next->data(), next->size(), std::to_string(stamp).c_str());
        if (sent != REDIS_OK) mutableTravel->cancellationPending = false;
        return;
    }

	// 先抄后摘:失败 tip 按"这是哪一种交接"选、标记原文靠 markEpoch + requestedAtMs 还原,
	// 摘掉组件就无从知道了。
	const bool crossZone = (travel->targetZoneId != GetZoneId());
	const uint64_t handoffRequestedAtMs = travel->requestedAtMs;
	// 服务器发起的交接(组队跟随):玩家没在等结果,未成只记日志、不回失败 tip(计数口径不变)。
	const bool serverInitiated = travel->serverInitiated;
	tlsEcs.actorRegistry.remove<PlayerTravelHandoffComp>(playerEntity);

	if (notifyFailure)
	{
		LOG_WARN << "[ZoneTravel] handoff aborted for player " << playerId << ": " << reason
				 << "; unfreezing and keeping player on this node";
	}
	else
	{
		LOG_INFO << "[ZoneTravel] handoff resolved in place for player " << playerId << ": " << reason
				 << "; ownership unchanged, unfreezing silently";
	}

	// 终态计数:回失败 tip 的是"未成",静默解冻的是"就地解决"。排在摘 Frozen 之前(要读冻结起点)。
	ObserveTravelHandoffEnded(playerEntity, notifyFailure ? travel_handoff_stats::Get().aborted
														  : travel_handoff_stats::Get().resolvedInPlace);

	// 解冻:StartTravelHandoff 用 PlayerFrozenComp 冻结输入,交接没发生就还给玩家。
	if (!RoleAdmissionSystem::IsSealed(playerId)) tlsEcs.actorRegistry.remove<PlayerFrozenComp>(playerEntity);
	// 冻结期间变了的行为状态没有推给主角(例如跟随,冻结后的下一步就被摘掉),原地解冻后补推一次;没变就不发。
	ActorActionStateSystem::SyncSelfStateFlagsIfChanged(playerEntity);

    // 上方已确认同一原资格的H/R转换和标记清理，这里不再发best-effort撤回。

	if (!notifyFailure || serverInitiated)
	{
		return;
	}
	// 让客户端收起"传送中 / 切换中"遮罩。跨 zone 传送未成一律归"目标区繁忙"(含目标区不存在、
	// 无可用 gate、scene_manager 拒绝、应答超时):这些在 scene 侧分不清,也都是"稍后再试"。
	// 同 zone 换图未成沿用通用的进场失败码。
	// 退出中的实体只可能经存盘看门狗(含 1s 冻结扫描对撤销的重放)走到这里(冻结上限的"标记未发出"分支不解冻、直接
	// 不存盘销毁,不经这里;其余情形由退出流程先作废交接并销毁实体):tip 发往已断开的会话,无害。
	PlayerTipSystem::SendToPlayer(playerEntity,
								  crossZone ? static_cast<uint32_t>(kZoneTravelTargetBusy)
											: static_cast<uint32_t>(kEnterSceneFailed),
								  {});
}

bool PlayerLifecycleSystem::IsPlayerExitPending(Guid playerId)
{
	// 这里只观察退出标记，不把普通存盘状态与退出流程混为一谈。
	// 实体销毁或重连接回摘掉标记后，退出不再处于待收尾状态。
	const auto playerEntity = tlsEcs.GetPlayer(playerId);
	if (!tlsEcs.actorRegistry.valid(playerEntity))
	{
		return false;
	}
	return tlsEcs.actorRegistry.any_of<UnregisterPlayer>(playerEntity);
}

// ─────────────────────────────────────────────────────────────────────
// 玩家冻结标记查询。
//
// PlayerFrozenComp 由归属交接和角色交易封存复用，具体挂载与清理由各自生命周期负责。
// 这里只查询该标记；完整可写性判定仍经 IsPlayerMutable 进入。
// ─────────────────────────────────────────────────────────────────────

bool PlayerLifecycleSystem::IsPlayerMutable(entt::entity player)
{
	return tlsEcs.actorRegistry.valid(player) && player_mutability::IsPlayerMutable(player);
}

bool PlayerLifecycleSystem::IsPlayerFrozen(entt::entity player)
{
	if (!tlsEcs.actorRegistry.valid(player))
	{
		return false;
	}
	return tlsEcs.actorRegistry.any_of<PlayerFrozenComp>(player);
}
