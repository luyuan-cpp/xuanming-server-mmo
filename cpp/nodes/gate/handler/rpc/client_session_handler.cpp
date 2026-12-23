#include "client_session_handler.h"
#include "client_heartbeat.h"
#include "client_origin.h"
#include "client_request_lane.h"
#include "client_scene_lane.h"
#include "connection_admission.h"
#include "drain_migration.h"
#include "client_entry_admission.h"
#include "login_admission.h"
#include "login_session_renewal.h"
#include "minor_play_deadline.h"
#include "rpc_reply_bridge.h"
#include "scene_client_call_reply.h"
#include "session_details_builder.h"
#include "core/security/caller_auth.h"
#include "kill_switch/kill_switch.h"
#include "thread_context/trace_context_tls.h"

#include <algorithm>
#include <cassert>
#include <chrono>
#include <functional>
#include <memory>
#include <unordered_map>
#include <optional>
#include <sstream>
#include <string_view>

#include "gate_codec.h"
#include "gate_gm_client_messages.h"
#include "gate_router_mode.h"
#include "gate_security.h"
#include "message_limiter/illegal_packet_counter.h"
#include "error_reporter/error_reporter.h"
#include "node/system/node/node.h"
#include "grpc_client/login/login_grpc_client.h"
#include "handler/gate_redirect_delivery.h"
#include "handler/rpc/router_muduo_forward.h"
#include "handler/rpc/router_subset.h"
#include "handler/event/scene_entry_dispatch.h"
#include "spectate/gate_spectate_client.h"
#include "node/system/node/muduo_grpc_channel_slot.h"
#include "proto/client_rpc_router/client_rpc_router.pb.h"
#include "table/proto/tip/common_error_tip.pb.h"
#include "table/proto/tip/login_error_tip.pb.h"
#include "rpc/service_metadata/rpc_event_registry.h"
#include "rpc/service_metadata/scene_service_metadata.h"
#include "proto/common/base/empty.pb.h"
#include "proto/scene/scene.pb.h"
#include "proto/scene/client_player_common.pb.h"
#include "rpc/service_metadata/player_lifecycle_service_metadata.h"
#include "rpc/service_metadata/login_service_metadata.h"
#include "rpc/service_metadata/client_player_common_service_metadata.h"
#include "proto/common/base/node.pb.h"
#include "node/system/node/node_util.h"
#include "node/system/node/node_events.h"
#include "utils/random/random.h"
#include "node/system/node/release_track.h"
#include "thread_context/ecs_context.h"
#include "thread_context/node_context_manager.h"
#include <session/manager/session_manager.h>
#include <network/node_utils.h>
#include "network/codec/websocket.h"
#include "core/network/grpc_client_runtime.h"
#include <node_config_manager.h>

// BytesToHex / HmacSha256Hex 原来是本文件匿名 namespace 里的两个静态函数,
// 已经提到 gate_security.h —— GM 面鉴权(gate_service_handler.cpp)要复用同一份
// 实现,两份 HMAC 拼装代码迟早会漂移。

static void LogClientSecurityRejectionSampled(const char *reason, SessionId sessionId)
{
	// reason 来自进程内常量,不包含攻击者输入。所有计数都在 gate 单 EventLoop
	// 线程更新;每 1024 次留一条趋势证据,不能按公网帧量逐条写盘。
	static uint64_t rejectedCount = 0;
	if ((rejectedCount++ & 0x3FF) == 0)
	{
		LOG_WARN << "Unauthenticated client traffic rejected (sampled), reason=" << reason
				 << ", latest_session_id=" << sessionId
				 << ", rejected_total=" << rejectedCount;
	}
}

// 客户端消息根 span 的名字(docs/design/distributed-tracing.md §10.3):"<服务>/<方法>",取自生成的方法表(静态字符串)。
// 消息号来自公网,不在表里或不是客户端能发的一律记成同一个名字:span 名不能被客户端塞进任意值(高基数)。
static tracing::SpanName ClientRequestSpanName(uint32_t messageId)
{
	if (messageId >= gRpcMethodRegistry.size() || !IsClientMessageId(messageId))
	{
		return tracing::SpanName{"gate.client/<unknown_method>"};
	}
	const auto &meta = gRpcMethodRegistry[messageId];
	if (meta.serviceName == nullptr || meta.methodName == nullptr)
	{
		return tracing::SpanName{"gate.client/<unknown_method>"};
	}
	return tracing::SpanName{meta.serviceName, meta.methodName};
}

// gate → scene 转发客户端请求类消息(内层非 Empty)的超时。不变式 I5(与 client-request-ordering.md §5 的 I4 同一条预算链):
//   scene 侧下游最大 deadline(当前只有 SceneManager gRPC,10000;scene 不调 login)+ 1000 ≤ 本值 ≤ 客户端请求超时(15000)− 1000。
// 今天 scene 的玩家 handler 都是同步完成的,超时只兜「scene 卡住 / 回包丢失」;取上限附近是为了以后玩家 handler
// 延后完成(等下游)时不必再改。超时 = 结果未知:回带请求 id 的 1003,不重发。
constexpr std::chrono::milliseconds kGateToSceneClientCallTimeout{12000};

// 不变式 I6(docs/design/client-scene-request-handoff-hold.md §5):本超时 + 场景 lane 的等待上限 + 1000 ≤ 客户端请求超时(15000)。
// 一条请求在 gate 最多先等 kMaxSceneLaneWait(排在别的请求后面,或玩家换场景节点时等重投),发出后最多再等本超时;
// 两者相加必须早于客户端自己超时,否则客户端先放弃、gate 之后才把它交给 scene 执行。改其中任何一个值都要重算这条链。
static_assert(kGateToSceneClientCallTimeout + gate_scene_lane::kMaxSceneLaneWait + std::chrono::milliseconds{1000} <=
				  std::chrono::milliseconds{15000},
			  "gate->scene call timeout + scene lane wait + 1000ms must not exceed the client request timeout");

// scene 对一条客户端消息的回包 / 失败怎么落到客户端,由场景 lane 处置(client_scene_lane.cpp 的 OnSceneCallDone;
// docs/design/muduo-rpc-channel.md §8.1、client-scene-request-handoff-hold.md §4.5):原样下发 / 1003 信封 / 不下发 /
// 放回队头等重投,判定见 scene_client_call_reply.h。发送出口是 SendClientMessageToScene:定义在后面(紧挨
// SendRequestErrorEnvelope 一组),构造函数注入时要先看到声明。
static gate_scene_lane::SceneSendResult SendClientMessageToScene(SessionId sessionId, const SessionInfo &session,
	const ClientRequest &request, const gate_scene_lane::SceneSendArgs &args);

// 直连调用按发出时的会话交桥,不依赖服务端是否回显会话 metadata。
static void ForwardDirectGrpcCallResult(SessionId sessionId, uint64_t incarnation,
                                 const gate_rpc_reply_bridge::DirectClientCall &clientCall,
                                 const std::string &serializedSessionDetails, const GrpcCallOutcome &outcome,
                                 const google::protobuf::Message *reply)
{
	// session_id 复用后旧完成不得进入新连接;成功和失败都按发出时的代次认领。
	if (gate_lane::FindLiveSession(sessionId, incarnation) == nullptr)
	{
		return;
	}
	if (!outcome.ok() || reply == nullptr)
	{
		const auto &rpcMethodMetadata = gRpcMethodRegistry[clientCall.messageId];
		const std::string rpcMethodName = std::string(rpcMethodMetadata.serviceName) + "." + rpcMethodMetadata.methodName;
		gate_rpc_reply_bridge::NotifyCallFailure(rpcMethodName.c_str(), static_cast<int>(outcome.code), outcome.message,
		                                        serializedSessionDetails.empty() ? nullptr : &serializedSessionDetails,
		                                        &clientCall);
		return;
	}
	SessionDetails requestSessionDetails;
	if (!requestSessionDetails.ParseFromString(serializedSessionDetails))
	{
		// 解析失败不能把默认的会话身份交给回包桥。
		LOG_ERROR << "Invalid direct gRPC reply session metadata: message_id=" << clientCall.messageId;
		return;
	}
	gate_rpc_reply_bridge::DeliverReply(requestSessionDetails, *reply, &clientCall);
}

static std::optional<entt::entity> PickRandomNode(uint32_t nodeType)
{
	std::vector<entt::entity> candidates;
	auto &registry = tlsNodeContextManager.GetRegistry(nodeType);
	auto view = registry.view<NodeInfo>();
	// 全局池类型(如 match)不比对 zone:任一 zone 的实例都能服务本 zone 玩家,
	// 某 zone 的实例全挂时自动落到其他 zone(设计文档 cross-zone-matchmaking.md D11)。
	const bool globalPool = NodeUtils::IsGlobalPoolNodeType(nodeType);
	// 发布轨道(docs/design/release-track-gray-canary.md §2.4):不分 zone 的类型是全局服务,按本 gate 的轨道
	// 选,也就是连在本 gate 上的会话的轨道,stable 会话永远不进 canary 实例;zone-scoped 类型按 zone 选、不看轨道,
	// 一个 zone 只有一条轨道(§2.2)。这里选的都是客户端请求的去向(路由服,以及直连模式下的业务服务)。
	const bool byReleaseTrack = !NodeUtils::IsZoneScopedNodeType(nodeType);
	const auto selfZoneId = GetNodeInfo().zone_id();
	for (auto entity : view)
	{
		if (!HasUsableGrpcClient(registry, entity))
		{
			continue;
		}
		const auto &node = view.get<NodeInfo>(entity);
		if (byReleaseTrack && !release_track::Parse(node.release_track()))
		{
			// 认不出的轨道既不能当 stable(stable 会话会被送进它),也不能当 canary;发现时已记过错误日志。
			continue;
		}
		if (globalPool || node.zone_id() == selfZoneId)
		{
			candidates.push_back(entity);
		}
	}
	if (byReleaseTrack)
	{
		// 自身轨道在 Node::InitRpcServer 校验过,非法值已拒启,这里必定解析成功。
		const auto selfTrack = release_track::Parse(GetNodeInfo().release_track()).value_or(release_track::Track::kStable);
		candidates = release_track::Select(selfTrack, candidates, [&view](entt::entity entity)
		{
			return release_track::Parse(view.get<NodeInfo>(entity).release_track()).value_or(release_track::Track::kStable);
		});
	}

	if (candidates.empty())
	{
		return std::nullopt;
	}

	// Pick a random candidate using thread-local RNG (avoid per-call random_device syscall + 2.5KB mt19937).
	return candidates[tlsRandom.Rand<std::size_t>(0, candidates.size() - 1)];
}

// SessionDetails 是 gate 递给 Go 服务的会话身份(gRPC metadata x-session-detail-bin,
// Go 侧 SessionInterceptor 据此识别玩家,并在响应头回写供 gate 找回会话)。
// 直连模式、路由模式的请求转发与断线通知都用这一份,规则在纯函数 gate_session_details::Build
// (session_details_builder.h),这里只补上 gNode 的节点号与实例 uuid。playerId 直接传 SessionInfo.playerId:
// 未绑定角色的 kInvalidGuid 在构造点归一成 0(client-access-band-routing.md D60)。
// session 非空时带上重定向票据的绑定信息(CZ-8)、会话代次与原归属修订。两种转发模式**必须**走同一个构造点:
// 曾经直连模式是内联手写的一份,只改其中一个 = 一种模式下 login 永远读到 0、访客被弹回家;
// 会话代次原先也只有路由 lane 写,直连模式的 Login / CreatePlayer / EnterGame 带 0,落进 login 的旧版兼容路径(审计 §2.3);
// player_id 原先也只有路由 lane 归一,直连模式原样带出 UINT64_MAX。
static SessionDetails BuildSessionDetails(const SessionId sessionId, const Guid playerId,
										  const SessionInfo *session = nullptr)
{
	return gate_session_details::Build(sessionId, playerId, gNode->GetNodeId(), gNode->GetNodeInfo().node_uuid(),
									   session);
}

// 选一个路由服实例,取它的 muduo_grpc 通道。没有实例或缺通道返回 nullptr(各自采样 WARN);
// 指针只在本次调用里用,不保存(通道归节点实体所有)。messageIdForLog 只进日志。
static muduo_grpc::Channel *PickRouterChannel(const uint32_t messageIdForLog)
{
	// 只在本 zone 的路由服子集里挑,READY 优先(router_subset.h,docs/design/connection-fanout-subsetting-20261106.md §3.2)。
	const auto routerNode = gate_router_subset::PickRouter();
	if (!routerNode)
	{
		// 路由服全部下线时这里的频率 = 全部在线玩家的 gRPC 类消息频率,必须采样;
		// 每 1024 条留一行趋势证据,配合客户端收到的 kServiceUnavailable 定性。
		static uint64_t unavailableCount = 0;
		if ((unavailableCount++ & 0x3FF) == 0)
		{
			LOG_WARN << "No available router instance;message not forwarded(sampled), latest_message_id=" << messageIdForLog
					 << ", unavailable_total=" << unavailableCount;
		}
		return nullptr;
	}

	// 传输只有一种:路由服节点实体上的 muduo_grpc 通道(NodeConnector::ConnectToGrpcNode 建,
	// docs/design/grpc-muduo-transport.md §14)。一次调用只发一次,失败不重发。
	// 缺通道按「没有路由服」处理(fail-closed),绝不对缺失的组件解引用。关机阶段 0(FinalizeShutdownInLoop)清掉
	// MuduoGrpcChannelPtr、NodeInfo 要到拆除才清,这段窗口(排空预算到期后强行 Finalize、Finalize 之后才断开的会话)
	// 靠 PickRouter 的候选条件(HasUsableGrpcClient)挡住,正常关机另有排空门(main.cpp 的 SetShutdownDrainComplete:
	// beforeShutdown 记下的会话都走完断线处理、通道都空闲才 Finalize)。这里再挡一层,防选点条件日后改松时落成空指针解引用。
	// 返回 nullptr 后 lane 回带 id 的 1003;gate 合成的 login 请求按没发出处理,断线通知留在待送达表里,退避之后再试。
	auto &routerRegistry = tlsNodeContextManager.GetRegistry(eNodeType::ClientRpcRouterNodeService);
	const auto *routerChannel = routerRegistry.try_get<MuduoGrpcChannelPtr>(*routerNode);
	if (routerChannel == nullptr || !*routerChannel)
	{
		static uint64_t noTransportCount = 0;
		if ((noTransportCount++ & 0x3FF) == 0)
		{
			LOG_WARN << "Router instance has no gRPC channel;message not forwarded(sampled)"
					 << ", router_entity=" << entt::to_integral(*routerNode)
					 << ", latest_message_id=" << messageIdForLog << ", no_transport_total=" << noTransportCount;
		}
		return nullptr;
	}
	return routerChannel->get();
}

// 路由服收的信封:原包,加本 gate 的 zone 与发布轨道。
static client_rpc_router::ForwardRequest MakeForwardRequest(const ClientRequest &request)
{
	client_rpc_router::ForwardRequest forwardRequest;
	forwardRequest.mutable_request()->CopyFrom(request);
	// zone-scoped 目标(login)由路由服按这个 zone 挑同 zone 实例,与直连模式下
	// PickRandomNode 的 zone 过滤语义一致(D33)。
	forwardRequest.set_zone_id(gNode->GetNodeInfo().zone_id());
	// 会话的发布轨道就是本 gate 的轨道(发布轨道设计 §2.3):路由服按它给全局类型选实例,
	// 与 PickRouter 按轨道选路由服是同一条规则。
	forwardRequest.set_release_track(gNode->GetNodeInfo().release_track());
	return forwardRequest;
}

// 路由模式专用:把一条 ClientRequest **原包**交给路由服(client-rpc-router.md D30
// 不透明转发)。不解析 body、不挑业务实例 —— 目标由路由服按生成的路由表和
// zone_id 选;会话身份仍走同一段 metadata,Go 侧拦截器看到的与 gate 直连时完全相同。
//
// sessionDetailsBin 是序列化好的 SessionDetails,原样作为 x-session-detail-bin。
// 返回 kSent = 已交给路由服通道,之后恰好一次完成;两种「没发出」都不会有任何回调(client_request_lane.h 的契约):
//   kNoRouter     本地尚未发现任何可用的路由服实例(启动窗口 / 路由服全部下线 / 缺通道),PickRouterChannel 已采样留痕;
//   kCallNotBuilt 调用没构造出来(签名失败、消息号越界、没有 gRPC 方法名),SendForward 已采样留痕。
// 调用方决定后果:路由 lane 回客户端带请求 id 的 kServiceUnavailable。
// 路由 lane 经 gate_lane::SetRouterSender 注入本函数(client_request_lane.h)。
static gate_lane::RouterSendResult SendRawViaRouter(const ClientRequest &request, const std::string &sessionDetailsBin)
{
	muduo_grpc::Channel *routerChannel = PickRouterChannel(request.message_id());
	if (routerChannel == nullptr)
	{
		return gate_lane::RouterSendResult::kNoRouter;
	}
	return gate_router_muduo::SendForward(*routerChannel, MakeForwardRequest(request), sessionDetailsBin)
			   ? gate_lane::RouterSendResult::kSent
			   : gate_lane::RouterSendResult::kCallNotBuilt;
}

// gate 合成、应答只给 gate 自己用的 login 请求的统一出口(排空迁移要票、登录态续租、断线通知)。身份全在 SessionDetails 里:
// 会话身份走同一个 BuildSessionDetails、带会话代次(login 按 gate_instance_id + 会话代次认这条连接),gate_call_seq 留 0 ——
// 不进路由 lane,不占客户端请求的单飞槽,也不排在客户端请求后面。应答只交给 done,不进回包桥、不推给客户端。
//   sessionDetailsBin 序列化好的 SessionDetails。断线通知用断线当下的那一份,连接没了之后重发也原样带它;
//   request    请求体。排空迁移与续租为空;断线通知带 session_id(login 只做一致性核对);
//   Reply      { bool delivered; Response response; } 形状的结构。delivered = false:调用失败、login 回了错误或应答不可解析;
//   sendDirect 直连模式下生成的 loginpb::SendClientPlayerLogin<方法>;
//   what       日志里对这类请求的称呼(英文);sessionId 只进日志。
// 返回 false = 没发出(没有路由服 / login 实例、缺通道、直连模式签名失败),done 不会被调用;
// 路由模式的签名失败由 SendForwardForInternalReply 同步回调 done(按调用失败处理),这里仍返回 true。
template <typename Request, typename Response, typename Reply>
static bool SendGateSynthesizedLoginRequestWithDetails(const char *what, const uint32_t messageId, const SessionId sessionId,
	const std::string &sessionDetailsBin, const Request &request,
	std::function<void(const Reply &, std::chrono::steady_clock::time_point)> done,
	void (*sendDirect)(entt::registry &, entt::entity, const Request &, GrpcDone<Response>, const GrpcCallOptions &))
{
	if (gate_router_mode::IsRouterModeEnabled())
	{
		// 路由模式:gate 对 login 零 stub,合成一条 ClientRequest 经路由服转给同 zone 的 login。
		muduo_grpc::Channel *routerChannel = PickRouterChannel(messageId);
		if (routerChannel == nullptr)
		{
			return false;
		}
		ClientRequest synthesized;
		synthesized.set_id(0);
		synthesized.set_message_id(messageId);
		synthesized.set_body(request.SerializeAsString());
		gate_router_muduo::SendForwardForInternalReply(*routerChannel, MakeForwardRequest(synthesized), sessionDetailsBin,
			[done = std::move(done)](const MessageContent *reply)
			{
				// 路由服把 login 的应答原样装进 MessageContent;信封带 tip(路由服或下游拒绝)或 body 解不出都按调用失败。
				Reply result;
				result.delivered = reply != nullptr &&
					!(reply->has_error_message() && reply->error_message().id() != 0) &&
					result.response.ParseFromString(reply->serialized_message());
				done(result, std::chrono::steady_clock::now());
			});
		return true;
	}

	// 直连模式:login 无状态,任选一个同 zone 实例。metadata 与客户端请求的直连转发相同(会话、轨道、调用方签名)。
	const auto loginNode = PickRandomNode(eNodeType::LoginNodeService);
	if (!loginNode)
	{
		return false;
	}
	GrpcCallOptions options;
	options.metadata.emplace_back(kSessionBinMetaKey, sessionDetailsBin);
	options.metadata.emplace_back(release_track::kMetadataKey, GetNodeInfo().release_track());
	if (!caller_auth::Append(options.metadata, gRpcMethodRegistry[messageId].grpcFullMethod, sessionDetailsBin))
	{
		LOG_ERROR << what << " not sent: caller signature failed, session_id=" << sessionId;
		return false;
	}
	sendDirect(tlsNodeContextManager.GetRegistry(eNodeType::LoginNodeService), *loginNode, request,
		[done = std::move(done)](const GrpcCallOutcome &outcome, const Response *response)
		{
			Reply result;
			result.delivered = outcome.ok() && response != nullptr;
			if (result.delivered)
			{
				result.response = *response;
			}
			done(result, std::chrono::steady_clock::now());
		},
		options);
	return true;
}

// 连接还在时的 gate 合成请求(排空迁移要票、续租):按会话此刻的状态构造 SessionDetails,请求体为空。
// 返回值与 done 的契约同 SendGateSynthesizedLoginRequestWithDetails;会话序列化失败也算没发出。
template <typename Request, typename Response, typename Reply>
static bool SendGateSynthesizedLoginRequest(const char *what, const uint32_t messageId, const SessionId sessionId,
	const SessionInfo &session, std::function<void(const Reply &, std::chrono::steady_clock::time_point)> done,
	void (*sendDirect)(entt::registry &, entt::entity, const Request &, GrpcDone<Response>, const GrpcCallOptions &))
{
	SessionDetails sessionDetails = BuildSessionDetails(sessionId, session.playerId, &session);
	sessionDetails.set_session_incarnation(session.incarnation);
	std::string sessionDetailsBin;
	if (!sessionDetails.SerializeToString(&sessionDetailsBin))
	{
		LOG_ERROR << what << " not sent: session details serialization failed, session_id=" << sessionId;
		return false;
	}
	return SendGateSynthesizedLoginRequestWithDetails<Request, Response, Reply>(what, messageId, sessionId, sessionDetailsBin,
		Request{}, std::move(done), sendDirect);
}

// 排空迁移向 login 要一张换 gate 的票(ClientPlayerLogin.RequestGateMigration,docs/design/gate-drain-session-migration.md §4.3),
// 经 gate_drain_migration::SetRequestSender 注入。票据是否送出由 drain_migration 复核会话后决定。
static bool SendGateMigrationRequest(const SessionId sessionId, const SessionInfo &session,
	gate_drain_migration::ReplyCallback done)
{
	return SendGateSynthesizedLoginRequest<loginpb::GateMigrationRequest, loginpb::GateMigrationResponse,
		gate_drain_migration::RequestReply>("Gate migration request", ClientPlayerLoginRequestGateMigrationMessageId,
		sessionId, session, std::move(done), &loginpb::SendClientPlayerLoginRequestGateMigration);
}

// 未成年人到点(minor_play_deadline.h,docs/design/real-name-anti-addiction.md §5.4):推一条带原因的踢线,关连接。
// 经 gate_minor_deadline::SetCloser 注入。断线通知、离场、login 那边的收尾都由断开回调照常做,这里不加业务逻辑。
static void CloseMinorAtPlayDeadline(SessionInfo &session)
{
	const auto conn = session.conn.lock();
	if (!conn || !conn->connected())
	{
		return;
	}
	// 到点下线要真的下线:断开回调通知 scene 时要求立即存盘退出,不走断线保留。保留会让角色在世界里再留 25 秒,
	// 有挂机月卡的还会进离线托管。scene 只分「保留」与「立即退出」,这个标志对应后者(player-connection-lost-hold.md §3)。
	session.exitSceneImmediatelyOnClose = true;
	GameKickPlayerRequest kickMsg;
	kickMsg.mutable_reason()->set_id(kLoginMinorPlayTimeOver);
	MessageContent mc;
	mc.set_message_id(SceneClientPlayerCommonKickPlayerMessageId);
	mc.set_serialized_message(kickMsg.SerializeAsString());
	GetGateCodec().send(conn, mc);
	// shutdown 只关写端,让踢线先发出去,不在本调用栈里 erase 会话;不配合挥手的客户端由 forceCloseWithDelay 兜住
	// (同 scene_entry_dispatch.cpp 的放弃进场)。
	conn->shutdown();
	conn->forceCloseWithDelay(gate_minor_deadline::kForceCloseDelaySeconds);
}

// 为仍然连着的连接向 login 续租登录态(ClientPlayerLogin.RenewSession,docs/design/gate-online-identity.md §10.4),
// 经 gate_login_renewal::SetRequestSender 注入。什么时候发、应答怎么处置都在 login_session_renewal.cpp。
static bool SendLoginSessionRenewRequest(const SessionId sessionId, const SessionInfo &session,
	gate_login_renewal::ReplyCallback done)
{
	return SendGateSynthesizedLoginRequest<loginpb::RenewSessionRequest, loginpb::RenewSessionResponse,
		gate_login_renewal::RequestReply>("Login session renewal", ClientPlayerLoginRenewSessionMessageId,
		sessionId, session, std::move(done), &loginpb::SendClientPlayerLoginRenewSession);
}

// 已关闭连接的断线通知(ClientPlayerLogin.Disconnect),经 gate_login_renewal::SetDisconnectSender 注入。连接与会话都已不在,
// 身份用断线当下序列化好的那份 SessionDetails;什么时候发、没成怎么重发都在 login_session_renewal.cpp。
static bool SendLoginDisconnectNotice(const gate_login_renewal::DisconnectNotice &notice,
	gate_login_renewal::DisconnectReplyCallback done)
{
	loginpb::LoginNodeDisconnectRequest request;
	request.set_session_id(notice.sessionId);
	return SendGateSynthesizedLoginRequestWithDetails<loginpb::LoginNodeDisconnectRequest, loginpb::LoginEmptyResponse,
		gate_login_renewal::DisconnectReply>("Login disconnect notice", ClientPlayerLoginDisconnectMessageId,
		notice.sessionId, notice.sessionDetailsBin, request, std::move(done), &loginpb::SendClientPlayerLoginDisconnect);
}

// ---- 客户端 LeaveGame / EnterGame 的会话状态变化(client-request-ordering.md §4.4、§4.6;location-release-binding.md §3.5)----
//
// 两者都在请求**真正发出**的那一刻生效:直连模式收包即发出,由 DispatchClientRpcMessage 在收包点调用;路由模式经路由 lane,
// 由 lane 的发出钩子在轮到这条请求时按收包顺序调用(gate_lane::SetSendHooks)。路由模式以前也在收包时做,有两个问题(2026-11-10 改):
//   - 回执与状态不一致:lane 拒绝 LeaveGame(满 32 回 1008;已重定向、排队超过 5 s、没发出回 1003)时回执说「没执行、可重试」,
//     scene 实体却已退出、gate 的路由与原账号已清;排空迁移推 124 时丢掉排在慢请求后面的 LeaveGame,login 从没收到,旧角色长期 ONLINE。
//   - 越过排在前面、还没发出的请求:它们按入队快照带着原账号,发出前身份复核必然失配、被回「未登录」。现在它们先按收包顺序执行。
// 原先收包时做要保护的性质 —— 客户端发出 LeaveGame 之后,gate 不再替旧角色受理新请求 —— 由收包时的两处保住,都只拒绝、不提前退出实体:
// 不经 lane 的请求在 LeaveGame 还排着时回 1003(RejectedBehindQueuedLeaveGame);经 lane 的请求入队快照不带原账号(gate_lane::Admit)。

// 发出前的拒绝判定(gate_client_entry::LoginTransitionRejectTip,client_entry_admission.h;2026-11-12 从本文件抽出,
// 好在 routing_identity_test 里连同 lane 一起测):返回 kSuccess = 放行;其余 = 不转发,回带请求 id 的该码信封(确定未执行)。只读会话。
// 现在只有 EnterGame 的换角闸(login_admission.h EnterGameRoleSwitchRejectTip,纵深防御):会话已绑定角色、没 LeaveGame 就要进另一个
// 角色时不转发,回与 login 拒绝换角同码的信封,不计非法包、不断连。路由模式在发出时判,排在前面的 LeaveGame 已经生效,
// 「LeaveGame → Login → EnterGame(另一个角色)」不等回包连发也不会被误拒。

// 随请求发出生效的会话状态变化。
//   LeaveGame(世界 → 选角,TCP 不断):先替这条会话通知绑定的 scene 退出,再清掉会话的 scene 路由状态与原账号
//     (gate_scene_entry::OnClientLeaveGame)。以前 gate 不处理 LeaveGame,ExitGame 只在 TCP 断开时代发:持有节点的实体不退出也不存盘,
//     login 侧却随即删会话、删 location,下一次进场按首次落点铸新 epoch,持有节点之后的存盘被拒、实体被当废黜销毁(回档,审计 §2.1)。
//     发出之后 login 侧失败(回 1003,结果未知)时实体退出、location 保留,下一次 EnterGame 走同落点重连或换手门,都不回档。
//   EnterGame:记下「LeaveGame 之后已再次请求进场」(gate_scene_entry::OnClientEnterGame)。在这之前到达 gate 的 Bind / 路由只可能属于
//     LeaveGame 之前那条登录链(login 只在处理 EnterGame 时发 Bind),一律丢弃。按发出顺序记:lane 里排在 LeaveGame 之前的 EnterGame
//     先发出、先置位,随后被 LeaveGame 的重置清掉,不会被误当成新的一次(第二轮审计 r2-gate#1)。同时给排空迁移记下转发时刻,
//     避开「EnterGame 已发出、绑定还没回来」的窗口(drain_migration.h kEnterGameSettle);还排在 lane 里的 EnterGame 由
//     drain_migration.cpp Classify 的「lane 不空就跳过」挡住。
static void ApplyLoginTransition(const SessionId sessionId, SessionInfo &session, const ClientRequest &request)
{
	if (request.message_id() == ClientPlayerLoginLeaveGameMessageId)
	{
		gate_scene_entry::OnClientLeaveGame(sessionId, session);
	}
	else if (request.message_id() == ClientPlayerLoginEnterGameMessageId)
	{
		gate_scene_entry::OnClientEnterGame(sessionId, session);
		gate_drain_migration::NoteEnterGameForwarded(session, std::chrono::steady_clock::now());
	}
}

// LeaveGame 屏障:路由模式下 ApplyLoginTransition 要等 LeaveGame 在 lane 里真正发出才执行。它还排着时,不经 lane 的请求
// (scene 的 TCP 消息、gate 本地的观战订阅)排不到它后面,照常处理就是在登出之前执行了客户端在登出之后才发的请求。所以不处理,
// 回带请求 id 的 1003(确定未执行,重试安全;与 LeaveGame 生效后 scene 路由已清时客户端看到的同码,应答为 Empty 的移动号同样回)。
// 直连模式 lane 恒空,这里恒不成立。返回 true = 已回执,调用方不再处理。
//
// 同一处还拦重定向之后的请求(2026-11-11,O4 / O9):推 124 之后,经 lane 的请求由 gate_lane::Admit 回 1003,
// 不经 lane 的(scene TCP、gate 本地观战)原先照常处理、没有统一回执。会话已重定向就不再执行任何请求,回带 id 的 1003
// (确定未执行,到新 gate 重试安全),与 Java 版「124 之后新到的请求回 1003」对齐。OnSessionRedirected 两种模式都会调,
// 所以直连模式的 TCP / 观战请求也覆盖;直连模式的 gRPC 请求(HandleGrpcNodeMessage)仍按 O7 维持现状。
static bool RejectedBehindQueuedLeaveGame(const SessionId sessionId, SessionInfo &session, const ClientRequest &request)
{
	if (session.routerLane.Redirected())
	{
		static uint64_t redirectedCount = 0;
		if ((redirectedCount++ & 0x3FF) == 0)
		{
			LOG_INFO << "Request arrived after the session was redirected; rejected with 1003 (sampled)"
					 << " latest_session_id=" << sessionId << " latest_message_id=" << request.message_id()
					 << " rejected_total=" << redirectedCount;
		}
		gate_lane::SendEnvelope(session, request.id(), request.message_id(), kServiceUnavailable);
		return true;
	}
	if (!gate_lane::HasQueuedRequest(session, ClientPlayerLoginLeaveGameMessageId))
	{
		return false;
	}
	static uint64_t rejectedCount = 0;
	if ((rejectedCount++ & 0x3FF) == 0)
	{
		LOG_INFO << "Request arrived while the session's LeaveGame is still queued in the router lane; rejected with 1003 (sampled)"
				 << " latest_session_id=" << sessionId << " latest_message_id=" << request.message_id()
				 << " rejected_total=" << rejectedCount;
	}
	gate_lane::SendEnvelope(session, request.id(), request.message_id(), kServiceUnavailable);
	return true;
}

GateClientSessionHandler::GateClientSessionHandler(ProtobufCodec &codec,
												 ProtobufDispatcher &dispatcherParam)
	: protobufCodec(codec),
	  messageDispatcher(dispatcherParam)
{
	messageDispatcher.registerMessageCallback<ClientRequest>(
		std::bind(&GateClientSessionHandler::DispatchClientRpcMessage, this, std::placeholders::_1, std::placeholders::_2, std::placeholders::_3));

	// 路由 lane 的发送出口与发出钩子(client_request_lane.h)。函数指针,不捕获任何对象(AGENTS.md §11.7)。
	gate_lane::SetRouterSender(&SendRawViaRouter);
	gate_lane::SetSendHooks(&gate_client_entry::LoginTransitionRejectTip, &ApplyLoginTransition);
	// 排空迁移的两个出口(drain_migration.h):向 login 要票、推 msg 124。同样是函数指针,不捕获对象。
	gate_drain_migration::SetRequestSender(&SendGateMigrationRequest);
	gate_drain_migration::SetRedirectPusher(&gate_redirect::PushRedirect);
	// 登录态续租与断线通知的两个出口(login_session_renewal.h):为仍然连着的连接向 login 发 RenewSession;为已关闭的连接发
	// Disconnect,login 确认之前由该模块退避重发。同样是函数指针,不捕获对象。
	gate_login_renewal::SetRequestSender(&SendLoginSessionRenewRequest);
	gate_login_renewal::SetDisconnectSender(&SendLoginDisconnectNotice);
	// 未成年人到点关连接的出口(minor_play_deadline.h)。同样是函数指针,不捕获对象。
	gate_minor_deadline::SetCloser(&CloseMinorAtPlayDeadline);
	// 场景 lane 的发送出口(client_scene_lane.h):把客户端消息交给会话当前绑定的 scene 节点。同样是函数指针,不捕获对象。
	gate_scene_lane::SetSceneSender(&SendClientMessageToScene, kGateToSceneClientCallTimeout);

	messageDispatcher.registerMessageCallback<ClientTokenVerifyRequest>(
		std::bind(&GateClientSessionHandler::DispatchTokenVerify, this, std::placeholders::_1, std::placeholders::_2, std::placeholders::_3));

	// 应用层心跳(docs/design/gate-client-heartbeat.md):与验签同层,按类型名派发,gate 本地应答,不经 ClientRequest。
	// 自由函数,不绑 this;状态在 client_heartbeat.cpp 的 thread_local 里。
	messageDispatcher.registerMessageCallback<ClientHeartbeatRequest>(&gate_client_heartbeat::OnHeartbeatRequest);

	nodeRemovedSubscription = tlsEcs.dispatcher.sink<OnNodeRemoveEvent>().connect<&GateClientSessionHandler::OnNodeRemoveEventHandler>(*this);
}

// Scene node binding must be set explicitly by scene manager (e.g. EnterScene).
// Do NOT pick randomly -- a random scene node has no player entity.
std::optional<entt::entity> ResolveSessionTargetNode(SessionId sessionId, uint32_t nodeType)
{
	const auto sessionIt = tlsSessionManager.sessions().find(sessionId);
	if (sessionIt == tlsSessionManager.sessions().end())
	{
		LOG_ERROR << "Session not found for session id: " << sessionId;
		return std::nullopt;
	}

	auto &session = sessionIt->second;

	if (!session.HasNodeEntity(nodeType))
	{
		LOG_ERROR << "No node bound for nodeType: " << nodeType << ", session id: " << sessionId;
		return std::nullopt;
	}

	// 已销毁的节点必须等注册事件重新绑定，不能用旧 index 猜测继任节点。
	const auto &registry = tlsNodeContextManager.GetRegistry(nodeType);
	const auto node = session.GetNodeEntity(nodeType);
	if (!registry.valid(node))
	{
		LOG_ERROR << "Bound node is invalid. nodeType: " << nodeType
				  << ", session id: " << sessionId << ", stored_entity=" << entt::to_integral(node);
		session.SetNodeEntity(nodeType, entt::null);
		return std::nullopt;
	}
	return node;
}

void GateClientSessionHandler::OnConnection(const muduo::net::TcpConnectionPtr &conn)
{
	// Token verification is handled by DispatchTokenVerify (ClientTokenVerifyRequest).
	// Until verified, DispatchClientRpcMessage rejects all ClientRequest messages.
	if (conn->connected())
	{
		HandleConnectionEstablished(conn);
	}
	else
	{
		HandleConnectionDisconnection(conn);
	}
}

void GateClientSessionHandler::SendMessageToClient(const muduo::net::TcpConnectionPtr &conn, const ::google::protobuf::Message &message) const
{
	protobufCodec.send(conn, message);
}

SessionId GateClientSessionHandler::GetSessionId(const muduo::net::TcpConnectionPtr &conn)
{
	// 还没验签的连接上下文是未验签记录的键(pre_auth_connection.h),没有会话号:不打日志,它们的数量由公网流量决定。
	if (PreAuthIncarnationOf(conn))
	{
		return kInvalidSessionId;
	}
	try
	{
		return boost::any_cast<SessionId>(conn->getContext());
	}
	catch (const boost::bad_any_cast &e)
	{
		LOG_ERROR << "Failed to cast session ID from connection context: " << e.what();
		return kInvalidSessionId;
	}
}

void GateClientSessionHandler::SendTipToClient(const muduo::net::TcpConnectionPtr &conn, uint32_t tipId)
{
	TipInfoMessage tipMessage;
	tipMessage.set_id(tipId);
	MessageContent message;
	message.set_serialized_message(tipMessage.SerializeAsString());
	message.set_message_id(SceneClientPlayerCommonSendTipToClientMessageId);
	GetGateCodec().send(conn, message);

	LOG_TRACE << "Sent tip message to session id: " << GetSessionId(conn) << ", tip id: " << tipId;
}

bool GateClientSessionHandler::CheckMessageSize(SessionInfo &session, const RpcClientMessagePtr &request, const muduo::net::TcpConnectionPtr &conn) const
{
	constexpr size_t kMaxClientMessageSize = 1024;
	if (request->ByteSizeLong() > kMaxClientMessageSize)
	{
		LOG_WARN << "Message size exceeds 1KB. Message ID: " << request->message_id()
				 << ", player_id: " << session.playerId;
		MessageContent errResponse;
		errResponse.set_id(request->id());
		errResponse.set_message_id(request->message_id());
		errResponse.mutable_error_message()->set_id(kMessageSizeExceeded);
		// 必须走 codec(长度头+类型名+校验和)。裸 conn->send 序列化字节会以
		// 无帧形式插进客户端的解析流:客户端把 protobuf 字段字节当长度头读,
		// 之后整条连接的分帧全部错位 —— 一次限流/超限应答就毁掉整条连接。
		protobufCodec.send(conn, errResponse);

		// 超限包同样计入非法包闸门。旧写法只回错误不计数,而且这一检查排在
		// CheckMessageLimit 之前 —— 于是超长包既不占限流额度、也永远触发不了
		// 踢人阈值:客户端可以无限发 1KB+ 的包,gate 每包都要序列化一次应答、
		// 打一条 ERROR 级日志,CPU 与磁盘被白白吃掉,连接永不关闭。
		if (IllegalPacketCounter::RegisterAndShouldKill(session.illegalPacketCount))
		{
			LOG_WARN << "Session illegal-packet threshold exceeded (oversized) — forceClose."
					 << " count=" << session.illegalPacketCount
					 << " message_id=" << request->message_id();
			conn->forceClose();
		}
		return false;
	}
	return true;
}

bool GateClientSessionHandler::CheckMessageLimit(SessionInfo &session, const RpcClientMessagePtr &request, const muduo::net::TcpConnectionPtr &conn) const
{
	if (const auto err = session.messageLimiter.TryConsumeRequestQuota(request->message_id()); err != kSuccess)
	{
		// 客户端发得太快,不是服务端出错:用 WARN,和上面的超长包一样。
		LOG_WARN << "Client request rate limited. Message ID: " << request->message_id()
				 << ", player_id: " << session.playerId;
		MessageContent errResponse;
		errResponse.set_id(request->id());
		errResponse.set_message_id(request->message_id());
		errResponse.mutable_error_message()->set_id(err);
		// 同 CheckMessageSize:必须带帧,裸 send 会让客户端流错位。
		protobufCodec.send(conn, errResponse);

		// todo.md #236: count this rejection toward the per-session illegal-
		// packet kill switch. A misbehaving / hostile client that keeps
		// hammering past the rate limit gets dropped at the threshold
		// (GATE_ILLEGAL_PACKET_THRESHOLD env, default 50) so we stop
		// burning CPU sending error replies it ignores.
		const bool shouldKill = IllegalPacketCounter::RegisterAndShouldKill(session.illegalPacketCount);

		// todo.md #250 slice A — record into process-wide buffer. Carries
		// the running illegal-packet count so an attack pattern shows up
		// as a step function in the buffer dump, not just per-event noise.
		{
			std::ostringstream m;
			m << "message_id=" << request->message_id()
			  << " illegal_count=" << session.illegalPacketCount
			  << " player_id=" << session.playerId;
			error_reporter::Record(err, "illegal_packet", m.str());
		}

		if (shouldKill)
		{
			LOG_WARN << "Session illegal-packet threshold exceeded — forceClose."
					 << " count=" << session.illegalPacketCount
					 << " message_id=" << request->message_id();
			conn->forceClose();
		}
		return false;
	}
	return true;
}

// 返回 false 表示本次请求体不可用,调用方**必须**放弃转发。
//
// message 是 gRpcMethodRegistry 里按 message_id 共享的**进程级单例原型**,
// 上一次任何玩家的同类请求解析结果都还留在里面。因此:
//   - 必须先 Clear() 再解析 —— 旧实现空包直接 return,共享原型里残留的
//     上一个玩家的参数会被原样转发到后端(挂着当前会话的 player_id)。
//     攻击者故意发空 body 就能重放别人的请求参数;
//   - 解析失败必须让调用方知道 —— 旧实现返回 void,调用方拿着
//     Clear 后部分填充(攻击者可控前缀)的消息照样转发。
template <typename Message, typename Request>
bool ParseMessageFromRequestBody(Message &message, const Request &request, const SessionId sessionId)
{
	message.Clear();

	const std::string &requestBody = request->body();
	if (requestBody.empty())
	{
		// 空体是合法的(无参 RPC),Clear 之后就是干净的默认消息。
		return true;
	}

	if (!message.ParseFromString(requestBody))
	{
		LOG_ERROR << "Failed to parse client message body for session id: " << sessionId;
		message.Clear();
		return false;
	}
	return true;
}

bool GateClientSessionHandler::NotifySceneExitGame(const SessionId sessionId, const SessionInfo &session,
												  const ExitGameReason reason, uint32_t &sceneNodeId)
{
	sceneNodeId = 0;
	if (!session.HasNodeEntity(SceneNodeService))
	{
		return false;
	}
	const auto sceneNode = session.GetNodeEntity(SceneNodeService);
	auto &sceneNodeRegistry = tlsNodeContextManager.GetRegistry(SceneNodeService);
	if (!sceneNodeRegistry.valid(sceneNode))
	{
		return false;
	}
	if (const auto *info = sceneNodeRegistry.try_get<NodeInfo>(sceneNode)) sceneNodeId = info->node_id();
	const auto *rpcClient = sceneNodeRegistry.try_get<RpcClientPtr>(sceneNode);
	if (!rpcClient || !*rpcClient)
	{
		return false;
	}
	ProcessClientPlayerMessageRequest exitMsg;
	exitMsg.set_session_id(sessionId);
	// 反向身份栅栏(routing-identity-audit-20260908.md R13 的反向面):
	// scene 的 SessionMap 里可能还留着"旧 gate 的同号 session -> 别的玩家"
	// 的映射,不带玩家身份的话这条 ExitGame 会把**别人**踢下线。
	// 未绑定玩家(kInvalidGuid)时留 0 走兼容位。
	if (session.playerId != 0 && session.playerId != kInvalidGuid)
	{
		exitMsg.set_player_id(session.playerId);
	}
	exitMsg.mutable_message_content()->set_message_id(ScenePlayerExitGameMessageId);
	// 原因写进请求体:scene 据此决定立即退出还是断线保留(docs/design/player-connection-lost-hold.md §3)。
	// 旧版 scene 不认这个字段,按空请求立即退出,与加字段之前相同。
	GameNodeExitGameRequest exitRequest;
	exitRequest.set_reason(reason);
	exitMsg.mutable_message_content()->set_serialized_message(exitRequest.SerializeAsString());
	// 单向:断线时会话随后就 erase,LeaveGame 时会话随后清掉 scene 指向,回包都无处可去。返回值只用于日志(未连接时为 false)。
	return (*rpcClient)->SendRequest<SceneProcessClientPlayerMessageRpc>(exitMsg);
}

// 日志上下文里的玩家:会话绑定了角色就给它,没绑(0 或 kInvalidGuid)给 0,0 在日志上下文里表示没有玩家
// (docs/design/distributed-tracing.md §4.1)。直接传 kInvalidGuid 会在日志里打出一个假的 player_id。
static Guid PlayerForLogContext(const Guid playerId)
{
	return playerId != 0 && playerId != kInvalidGuid ? playerId : 0;
}

void GateClientSessionHandler::HandleConnectionDisconnection(const muduo::net::TcpConnectionPtr &conn)
{
	// 还没验签就断开(票据先行,docs/design/gate-connection-admission-control.md P2-4):这条连接只有一条未验签记录,
	// 摘掉就完了 —— 没有会话、没有角色、没向 login 发过登录,不通知 login / scene,也不开 trace 根(数量由公网流量决定)。
	// 被承压淘汰、握手超时关掉的连接,记录在关之前已经摘过。
	if (gate_connection_admission::ForgetPreAuthConnection(conn))
	{
		return;
	}
	// 断线事件是一条链路的起点:开新根(docs/design/distributed-tracing.md §3.3)。通知 scene 的 RPC0 请求经信封带上它;
	// 通知 login 走 gRPC,在该设计 §10.1 第 4 批接上。这个根也是一个 server span(§10.3)。
	tracing::ScopedRoot disconnectTrace(tracing::SpanSystem::kGateClient, tracing::SpanName{"gate.disconnect"});
	const auto sessionId = GetSessionId(conn);

	// 从未建立过会话的连接(HandleConnectionEstablished 里三条 fail-closed 拒连:
	// 容量超限 / node 段未就绪 / prod 空密钥)在这里必须直接返回。
	//
	// 它们没有 session、没有 player,下面每一步都是无意义的:
	//   * sessions.find 必然落空;
	//   * **而 Login 断线通知并没有被 sessionFound 守住** —— 会带着
	//     session_id=kInvalidSessionId 向 login 发一次 gRPC。于是"连接洪峰"
	//     被原样放大成"对 login 的 RPC 洪峰",限流闸门反倒成了新的放大器;
	//   * 每条还要再打一行 LOG_INFO。
	// 拒连路径已经 setContext(kInvalidSessionId),所以这里判得到,
	// 且 GetSessionId 不会再抛 bad_any_cast(那条 catch 每次都要打 ERROR,
	// 同样是按攻击流量放大的日志写入)。
	if (sessionId == kInvalidSessionId)
	{
		return;
	}
	const std::string peer = conn ? conn->peerAddress().toIpPort() : std::string{"<null>"};

	// Retrieve session info before erasing so we can notify both Login and Scene.
	auto &sessions = tlsSessionManager.sessions();
	auto sessionIt = sessions.find(sessionId);

	const bool sessionFound = (sessionIt != sessions.end());
	const bool sessionVerified = sessionFound && sessionIt->second.verified;
	const bool loginStarted = sessionFound && sessionIt->second.loginStarted;
	const Guid playerId = sessionFound ? sessionIt->second.playerId : kInvalidGuid;
	const bool hasBoundPlayer = playerId != 0 && playerId != kInvalidGuid;
	tracing::ScopedPlayerId playerContext(PlayerForLogContext(playerId));
	const bool shouldNotifyLogin = loginStarted || hasBoundPlayer;
	bool sceneNotified = false;
	uint32_t sceneNodeId = 0;

	ExitGameReason exitReason = EXIT_GAME_REASON_DISCONNECTED;
	if (sessionFound)
	{
		// 告诉 scene 连接断了。连接意外断开(断网、gate 停机、顶号踢旧连接、高水位)填 DISCONNECTED:scene 把角色
		// 停在原地、留到重连窗口结束,窗口内新会话接回同一个实体;只有关连接前已置位 exitSceneImmediatelyOnClose
		// (断线租约到期后关残留假死连接)才要求立即退出。主动登出在 LeaveGame 发出时(直连收包即发出;路由模式在 lane
		// 发出的那一刻)已经代发过 LOGOUT,并清掉了 scene 指向,这里不会再发。还排在路由 lane 里、没发出的 LeaveGame 随断线丢弃,
		// 从没执行过,按断线处理(DISCONNECTED),与 login 那边收到的 Disconnect 一致。docs/design/player-connection-lost-hold.md §3。
		if (sessionIt->second.exitSceneImmediatelyOnClose)
		{
			exitReason = EXIT_GAME_REASON_LEASE_EXPIRED;
		}
		sceneNotified = NotifySceneExitGame(sessionId, sessionIt->second, exitReason, sceneNodeId);
	}

	// Disconnect notification goes to Login; its session manager owns the disconnect lease.
	// Login nodes are stateless -- pick any available node, no session affinity needed.
	//
	// 只有真正向 Login 发起过登录、或已经绑定玩家的会话才需要通知。未认证裸连、
	// 以及只做完 token verify 的空闲连接若也逐条通知,攻击者只需反复
	// connect-close(或重放短期 gate token)就能把 TCP 洪峰放大成 Gate->Login RPC
	// 洪峰;默认的 kInvalidGuid 还会让 Login/PlayerLocator 做无意义查询和重试。
	//
	// 已 dispatch Login.Login 但尚未 BindSession 的窗口仍要通知:Login 可能已经按
	// session_id 写了临时状态。此时 player_id 保持 proto 默认 0,Login 会清 session
	// 状态后在 markPlayerSessionDisconnecting 的 playerID==0 门禁早退。真正绑定
	// 玩家后才携带 SessionInfo.playerId,否则 TCP close 会把 player_locator 会话
	// 永久留在 ONLINE。
	if (shouldNotifyLogin)
	{
		// 通知交给登录态续租模块送达(login_session_renewal.h):本拍预算有余量就当场发出;login 确认(它自己的清理与
		// SetDisconnecting 都成了)之前,失败、没发出、结果未知都按退避原样重发。两种出站模式同一个出口(SendLoginDisconnectNotice:
		// 路由模式合成 58 号经路由服 Forward,直连模式直发 login),应答都要检查。不能在这里发完就忘:会话随后就删,
		// 一次丢失(挑不到 login 或路由服、调用失败、login 的下游失败)就再没有人能补,player_locator 的会话没有 TTL、停在 ONLINE。
		// 未绑定玩家时 player_id 为 0(kInvalidGuid 由 BuildSessionDetails 归一;见上面的注释:Login 会在 playerID==0 门禁早退)。
		SessionDetails sessionDetails = BuildSessionDetails(sessionId, playerId, &sessionIt->second);
		// 必须带会话代次:login 会话栅栏按 (gate_instance_id, session_incarnation) 记闭合标记,
		// 代次为 0 时 Close 整段跳过,经 lane 发出的 Login / EnterGame 建起的栅栏就永远关不上
		// (client-request-ordering.md §6.2)。shouldNotifyLogin 蕴含 sessionFound,且此处在
		// 下面的 OnSessionClosing / erase 之前,sessionIt 有效。gate_call_seq 留 0:回包不归 lane。
		sessionDetails.set_session_incarnation(sessionIt->second.incarnation);
		gate_login_renewal::DisconnectNotice notice;
		notice.sessionId = sessionId;
		notice.incarnation = sessionIt->second.incarnation;
		notice.playerId = PlayerForLogContext(playerId);
		if (sessionDetails.SerializeToString(&notice.sessionDetailsBin))
		{
			gate_login_renewal::NoteConnectionClosed(std::move(notice), std::chrono::steady_clock::now());
		}
		else
		{
			LOG_ERROR << "Disconnect notice not queued: session details serialization failed, session_id=" << sessionId
					  << ", player_id=" << notice.playerId;
		}
	}

	// 路由 lane:注销在途调用(晚到的回包一律丢弃)、丢弃没发出的排队项;不等在途调用(O8)。
	// gate 合成的 Disconnect 不进 lane(上面已交给续租模块送达,gate_call_seq = 0),由 login 会话栅栏兜底。
	if (sessionFound)
	{
		gate_lane::OnSessionClosing(sessionIt->second);
		// 观战订阅只存 session_id:不摘除的话 session_id 复用后新连接会收到旧订阅的帧。
		gate_spectate::OnSessionClosed(sessionId);
		// 这条连接占着的票据随会话一起摘掉(一张票同一时刻只开一条连接,SessionManager::ClaimTicket)。
		tlsSessionManager.ReleaseTicket(sessionIt->second.ticketKey, sessionId, sessionIt->second.incarnation);
	}
	sessions.erase(sessionId);

	if (hasBoundPlayer)
	{
		LOG_INFO << "Client disconnected, session_id=" << sessionId
				 << ", player_id=" << playerId
				 << ", peer=" << peer
				 << ", session_found=" << sessionFound
				 << ", scene_node_id=" << sceneNodeId
				 << ", scene_notified=" << sceneNotified
				 << ", exit_reason=" << ExitGameReason_Name(exitReason)
				 << ", remaining_sessions=" << sessions.size();
	}
	else
	{
		// 未绑定连接的建立/断开次数完全由公网流量决定,不能逐连接写日志。
		static uint64_t unboundDisconnectCount = 0;
		if ((unboundDisconnectCount++ & 0x3FF) == 0)
		{
			LOG_INFO << "Unbound client disconnects sampled, latest_session_id=" << sessionId
					 << ", latest_peer=" << peer
					 << ", latest_verified=" << sessionVerified
					 << ", latest_login_started=" << loginStarted
					 << ", disconnect_total=" << unboundDisconnectCount
					 << ", remaining_sessions=" << sessions.size();
		}
	}
}

// High-water-mark: output buffer exceeded threshold — client not consuming (disconnect/cheat/slow), force close.
static constexpr size_t kClientHighWaterMark = 2 * 1024 * 1024; // 2MB

static void OnClientHighWaterMark(const muduo::net::TcpConnectionPtr &conn, size_t oldLen)
{
	const auto sessionId = GateClientSessionHandler::GetSessionId(conn);
	LOG_WARN << "Client high water mark triggered, session_id=" << sessionId
			 << ", buffered=" << oldLen
			 << " bytes, threshold=" << kClientHighWaterMark
			 << " bytes, forcing close";
	conn->forceClose();
}

void GateClientSessionHandler::HandleConnectionEstablished(const muduo::net::TcpConnectionPtr &conn)
{
	// 建连事件是一条链路的起点:开新根(docs/design/distributed-tracing.md §3.3)。只动线程局部变量,不分配,
	// 不影响下面「第一道闸」的口径。这个根也是一个 server span(§10.3;没配导出时不读时钟)。
	tracing::ScopedRoot connectTrace(tracing::SpanSystem::kGateClient, tracing::SpanName{"gate.connect"});
	// 并发连接上限的第二道(纵深防御)。第一道在 muduo Acceptor 的准入回调里(connection_admission.h,
	// main.cpp 经 TcpServer::setAdmissionCallback 装上):关源、总量、未验签预算、新建速率都在 accept 之后、TcpConnection 建出来
	// 之前判,被拒的连接当场以 RST 关闭,走不到这里(docs/design/gate-connection-admission-control.md P0-2、P1-1 ~ P1-3)。
	// 这里留着同一条总量判据,是为了准入回调没装上时(单测直接调本函数,或以后有人改了装配顺序)上限仍然成立:
	// 在登记未验签记录之前拒掉。未验签预算不在这里重判:它要淘汰别的连接,只在准入回调里做一处。
	//
	// gate 是唯一对公网开放的端口,而 muduo 的 TcpServer 无条件 accept:没有这两道闸,不需要任何凭证,
	// 只要一直建连就能把 gate 的 fd、未验签表和每连接读写缓冲吃光;token 校验发生在这之后,
	// IllegalPacketCounter 只按**已建立的会话**计数,都拦不住。
	//
	// 用 会话数 + 未验签连接数(ClientConnectionCount)而不是另立计数器:两张表合起来与连接一一对应
	// (本函数插进未验签表或会话表,验签成功时从前者挪到后者,HandleConnectionDisconnection 删),不会漂移。
	// 被淘汰、握手超时的连接在关闭前就摘了记录,只差同一轮 loop 里还没关完的那几条。
	// 拒绝时直接 forceClose,不回任何应答 —— 已经在容量边界上了,
	// 再为每条被拒连接序列化一条 tip 正好是攻击者想要的放大。
	//
	// ⚠️ 两道闸的口径都依赖 gate 是**单 IO 线程**:tlsSessionManager 与准入状态都是
	// thread_local,下面的静态计数器也没有同步。全仓没有任何 setThreadNum,
	// muduo 默认 0 个 IO 线程(全部回调都在主 loop),所以现在成立。
	// 将来谁给 TcpServer 开了线程池,这个上限会退化成"每线程一份",
	// 且 SessionMap 本身就会先分裂 —— 那时必须先解决会话表的线程模型。
	const auto configuredMaxConnections =
		gNodeConfigManager.GetBaseDeployConfig().gate_max_connections();
	// dev/test 的 0 只关闭“运维配置阈值”,不能关闭 session-id 空间的硬上限。
	// 否则 131071 个安全 ID 全占满后,下面的碰撞循环会永远找不到空号。
	const auto effectiveMaxConnections = gate_connection_admission::EffectiveMaxConnections(configuredMaxConnections);
	if (tlsSessionManager.ClientConnectionCount() >= effectiveMaxConnections)
	{
		gate_connection_admission::NoteRejectedAfterAccept(gate_connection_admission::RejectReason::kCapacity);
		// 打日志必须限流:被拒的连接量正是攻击流量的量级,每条一行 ERROR
		// (同步磁盘 I/O)就是把 DoS 从连接层转成日志层,这个坑本轮审计
		// 在 CheckMessageSize 那里刚踩过。每 1024 条汇总一行。
		static uint64_t rejectedCount = 0;
		if ((rejectedCount++ & 0x3FF) == 0)
		{
			LOG_ERROR << "Gate at connection capacity, rejecting an already built connection"
					  << " (the acceptor admission gate did not stop it)."
					  << " configured_limit=" << configuredMaxConnections
					  << " effective_limit=" << effectiveMaxConnections
					  << " current=" << tlsSessionManager.ClientConnectionCount()
					  << " rejected_total=" << rejectedCount
					  << " peer=" << conn->peerAddress().toIpPort();
		}
		// 必须显式置成 kInvalidSessionId:否则断开回调里 GetSessionId 会对空
		// context 抛 bad_any_cast,那条 catch 每次都打一行 ERROR —— 按被拒流量
		// 放大的同步磁盘写入。见 HandleConnectionDisconnection 顶部的早退。
		conn->setContext(kInvalidSessionId);
		conn->forceClose();
		return;
	}

	// fail-closed:node 段没种好就绝不发号。带 node 段 0 的 session_id 是"坏号" ——
	// scene 侧 GetGateNodeId() 得到 0、永远解析不出归属 gate,玩家整局静默不可用,
	// 且无任何自愈路径。宁可当场拒连让客户端重连,也不要放一个坏号进系统。
	// 号在验签成功时才发(OpenVerifiedSession),但 node 段只在启动时种一次,在这里拒掉就不会有连接走到发号那一步。
	// 正常路径下 main.cpp 已在装 connection 回调之前 set_node_id,这里是纵深防御。
	if (tlsSessionManager.session_id_gen().node_id_prefix() == 0)
	{
		gate_connection_admission::NoteRejectedAfterAccept(gate_connection_admission::RejectReason::kNotReady);
		LOG_ERROR << "Rejecting connection: session id generator has no node id yet, peer="
				  << conn->peerAddress().toIpPort();
		conn->setContext(kInvalidSessionId); // 同上:让断开回调走早退,不惊动 login
		conn->forceClose();
		return;
	}

	// fail-closed(其二):空 gate_token_secret 不再等于"放行"。
	//
	// 旧写法唯一的判据是"密钥是不是空字符串",注释写着 Dev mode,可代码里根本
	// 没有任何 dev/prod 判别。于是生产上只要 GateTokenSecret 忘配、或 ConfigMap
	// 挂载失败读成空,gate 就把**每一条**连接直接标成 verified —— 整条令牌校验
	// 链路静默失效,任何人裸连这个端口就能当作已登录玩家发消息,而日志里连一
	// 条异常都没有。这类"降级成不设防"必须由显式运行模式授权,不能由一个配置
	// 项恰好为空来隐式触发。
	//
	// 现在的判据是 GATE_RUN_MODE(见 gate_security.h,默认 prod):
	//   * 配了密钥          -> 正常校验;
	//   * 空密钥 + dev/test -> 放行,但打醒目 WARN 留痕;
	//   * 空密钥 + prod     -> 当场拒连。
	// main.cpp 的启动门禁已经会在这种配置下直接 LOG_FATAL 拒绝启动,这里是
	// 纵深防御(比如有人把启动门禁改掉了,连接层仍然不会放行)。
	const auto runMode = gate_security::CurrentRunMode();
	const auto &tokenSecret = gNodeConfigManager.GetBaseDeployConfig().gate_token_secret();
	const auto secretVerdict = gate_security::ClassifyTokenSecret(tokenSecret, runMode);
	if (secretVerdict == gate_security::TokenSecretVerdict::kRefuse)
	{
		gate_connection_admission::NoteRejectedAfterAccept(gate_connection_admission::RejectReason::kNoTokenSecret);
		LOG_ERROR << "Rejecting connection: gate_token_secret is empty while run_mode="
				  << gate_security::RunModeName(runMode)
				  << " (fail-closed), peer=" << conn->peerAddress().toIpPort();
		conn->setContext(kInvalidSessionId); // 同上:让断开回调走早退,不惊动 login
		conn->forceClose();
		return;
	}

	conn->setHighWaterMarkCallback(OnClientHighWaterMark, kClientHighWaterMark);
	const auto establishedAt = std::chrono::steady_clock::now();

	if (secretVerdict == gate_security::TokenSecretVerdict::kDevBypass)
	{
		// 明确授权的降级路径:非生产环境且没配密钥,建连即建会话并标成已验证(发号、建会话与验签成功同一个入口)。
		// WARN 只打一次 —— 每条连接都打会在压测/开服洪峰里把日志刷爆,
		// 而这条信息是进程级常量,一次就够定性。
		static bool sBypassWarned = false;
		if (!sBypassWarned)
		{
			sBypassWarned = true;
			LOG_WARN << "SECURITY WARNING: gate_token_secret is EMPTY and " << gate_security::kRunModeEnv
					 << "=" << gate_security::RunModeName(runMode)
					 << " — every client connection is auto-verified without a token."
					 << " NEVER run this configuration in production.";
		}
		gate_connection_admission::OpenVerifiedSession(conn, std::string{}, establishedAt);
	}
	else
	{
		// 票据先行(docs/design/gate-connection-admission-control.md P2-4):验签之前只登记一条未验签记录(连接 weak、建连时刻、
		// 代次),连接上下文换成它的键;不发 session_id、不建 SessionInfo,验签成功时才发号建会话(DispatchTokenVerify)。
		// 未验签预算按这张表的大小判,承压时淘汰表头(最老)的那条;握手期限(建连 10s 内必须验签,判据是距建连的时长)
		// 由存活扫描从表头扫(docs/design/gate-client-heartbeat.md §5.1)。
		gate_connection_admission::OpenPreAuthConnection(conn, establishedAt);
	}

	// 所有新连接此刻都还没绑定玩家,数量完全由公网流量决定;逐连接 INFO 会让
	// connect-close 攻击在不触碰并发上限的情况下无限放大日志。每 1024 条采样。
	static uint64_t acceptedConnectionCount = 0;
	if ((acceptedConnectionCount++ & 0x3FF) == 0)
	{
		const std::string peer = conn ? conn->peerAddress().toIpPort() : std::string{"<null>"};
		LOG_INFO << "Client connections accepted (sampled), latest_peer=" << peer
				 << ", accepted_total=" << acceptedConnectionCount
				 << ", current_sessions=" << tlsSessionManager.sessions().size()
				 << ", unauthenticated=" << tlsSessionManager.preAuthConnections().size();
	}
}

// gate 级失败回执:带请求 id 与原 message_id 的错误信封(client-request-ordering.md O6、§4.7),
// 形状与 CheckMessageLimit / gate_lane::SendEnvelope 相同。不用 SendEnvelope 是因为它要 SessionInfo&
// 去 lock 会话里的弱连接,而调用方 HandleGrpcNodeMessage(直连模式)手里没有 SessionInfo&;这里的 conn 是本次收包回调
// 上的连接,调用期间必然有效,直接用它,不为一次 lock 去 const_cast。
// 不带 id 的 23 号 tip 会被客户端当成别的请求的失败(同一会话可能还有其他请求在等回包),所以请求回执一律走信封;
// 推送类的 23(进场失败、被踢等)不是请求回执,不走这里。
static void SendRequestErrorEnvelope(const muduo::net::TcpConnectionPtr &conn, const ClientRequest &request, uint32_t tipId)
{
	MessageContent envelope;
	envelope.set_id(request.id());
	envelope.set_message_id(request.message_id());
	envelope.mutable_error_message()->set_id(tipId);
	GetGateCodec().send(conn, envelope);
}

// 找会话当前绑定的 scene 节点的 RPC 通道。没有可用通道返回空:没进游戏、路由已清,或节点还没连上。
// 换场景节点时会话仍指向上一个节点(pending_scene_entry_comp.h 不变量 I5),消息照旧发过去,由那个节点答复要不要稍后重投;
// gate 在这里不决定暂存谁。
// 跨实体查询用 try_get 不用 get(AGENTS.md §7 不变量 5)。registry.valid() 只保证实体活着,不保证 RpcClientPtr 已经挂上去:
// 节点实体在握手/发现阶段就被 create() 出来,RpcClientPtr 是随后才 emplace 的,而且组件在但 shared_ptr 为空同样可能
// (连接已断开正在重连)。这两种情况下旧写法分别是 get 抛异常和空指针解引用 —— 都是把 gate 打崩,
// 而 gate 崩 = 该节点上所有在线玩家一起掉线。
// 本文件的 NotifySceneExitGame、gate_service_handler.cpp 的 BoundSceneInstance 已经是 try_get + 判空的写法。
static const RpcClientPtr *FindSceneChannelForSession(const SessionId sessionId, const SessionInfo &session,
	const ClientRequest &request)
{
	assert(request.message_id() < gRpcMethodRegistry.size());
	auto &handlerMeta = gRpcMethodRegistry[request.message_id()];

	const auto targetNodeEntity = session.GetNodeEntity(handlerMeta.targetNodeType);
	auto &registry = tlsNodeContextManager.GetRegistry(handlerMeta.targetNodeType);
	const auto *tcpNode = registry.valid(targetNodeEntity) ? registry.try_get<RpcClientPtr>(targetNodeEntity) : nullptr;
	if (tcpNode == nullptr || !*tcpNode)
	{
		LOG_WARN << "[TCP Node] Scene not ready for message_id: " << request.message_id()
				 << ", session_id: " << sessionId
				 << ", node_type: " << handlerMeta.targetNodeType
				 << ", scene_entry_owed: " << session.pendingSceneEntry.has_value();
		return nullptr;
	}
	return tcpNode;
}

// 把客户端原包装成发给 scene 的转发信封。receivedOnPreviousRoute 见 scene.proto 同名字段(设计 S13)。
static ProcessClientPlayerMessageRequest MakeSceneForwardMessage(const SessionId sessionId, const SessionInfo &session,
	const ClientRequest &request, const bool receivedOnPreviousRoute)
{
	ProcessClientPlayerMessageRequest message;
	message.mutable_message_content()->set_serialized_message(request.body());
	message.set_session_id(sessionId);
	// 反向身份栅栏(R13):gate 的 routing node_id 被复用后,scene 侧同号 session 可能
	// 仍映射着前任 gate 上的另一个玩家 —— 不带玩家身份的话,本客户端的每一条业务消息
	// 都会被派发到**那个玩家**的实体上执行。未绑定玩家(kInvalidGuid)时留 0 走兼容位。
	if (session.playerId != kInvalidGuid && session.playerId != 0)
	{
		message.set_player_id(session.playerId);
	}
	message.mutable_message_content()->set_id(request.id());
	message.mutable_message_content()->set_message_id(request.message_id());
	message.set_received_on_previous_route(receivedOnPreviousRoute);
	return message;
}

// 场景 lane 的发送出口(client_scene_lane.h,docs/design/client-scene-request-handoff-hold.md §4.4):把一条客户端消息交给
// 会话当前绑定的 scene 节点。经 gate_scene_lane::SetSceneSender 注入;函数指针,不捕获对象(AGENTS.md §11.7)。
// 发出顺序由 lane 决定,这里只管怎么发:
//   - 单向消息(oneWay:内层方法的响应是 Empty,MoveStart / MoveStop / MoveSync 等):SendRequest 发出,scene 不回包 ——
//     线上与改造前逐字节相同,不登记在途;
//   - 请求-响应消息:CallMethod 发出,完成(回包或失败)恰好一次,转给 gate_scene_lane::OnSceneCallDone,由 lane 决定
//     原样下发、回 1003,还是放回队头等重投(docs/design/muduo-rpc-channel.md §8.1)。回调只捕获会话号、会话代次与调用序号
//     (rpc_channel.h ClientDoneCallback 契约 (b)),不靠 scene 回显 session_id 去查全局回包表;完成一律异步投递,
//     不会在本函数返回前回调。
// 没有可用通道时回 kNoScene:确定没发出,lane 当场回带请求 id 的 1003,与改造前的「Scene not ready」相同。
static gate_scene_lane::SceneSendResult SendClientMessageToScene(const SessionId sessionId, const SessionInfo &session,
	const ClientRequest &request, const gate_scene_lane::SceneSendArgs &args)
{
	const auto *tcpNode = FindSceneChannelForSession(sessionId, session, request);
	if (tcpNode == nullptr)
	{
		return gate_scene_lane::SceneSendResult::kNoScene;
	}
	if (args.oneWay)
	{
		// SendRequest 返回 false = 本地确定没交给连接(通道未就绪或已关闭,rpc_client.h):与找不到通道同样处置。
		if (!(*tcpNode)->SendRequest<SceneProcessClientPlayerMessageRpc>(
				MakeSceneForwardMessage(sessionId, session, request, args.receivedOnPreviousRoute)))
		{
			return gate_scene_lane::SceneSendResult::kNoScene;
		}
		LOG_TRACE << "Sent one-way message to game node, session id: " << sessionId << ", message id: " << request.message_id();
		return gate_scene_lane::SceneSendResult::kSent;
	}
	(*tcpNode)->CallMethod<SceneProcessClientPlayerMessageRpc>(
		MakeSceneForwardMessage(sessionId, session, request, args.receivedOnPreviousRoute),
		[sessionId, incarnation = session.incarnation, callSeq = args.callSeq](
			const RpcStatus &status, const std::shared_ptr<ProcessClientPlayerMessageResponse> &response)
		{
			gate_scene_lane::OnSceneCallDone(sessionId, incarnation, callSeq, status, response.get(),
											 std::chrono::steady_clock::now());
		},
		RpcCallOptions{kGateToSceneClientCallTimeout});

	LOG_TRACE << "Sent message to game node, session id: " << sessionId << ", message id: " << request.message_id();
	return gate_scene_lane::SceneSendResult::kSent;
}

void HandleGrpcNodeMessage(SessionId sessionId, const RpcClientMessagePtr &request, const muduo::net::TcpConnectionPtr &conn)
{
	assert(request->message_id() < gRpcMethodRegistry.size());
	auto &rpcHandlerMeta = gRpcMethodRegistry[request->message_id()];
	if (!ParseMessageFromRequestBody(*rpcHandlerMeta.requestProto, request, sessionId))
	{
		// 坏包不转发。共享原型已被清空,不会把残留数据递给后端。
		// 回带请求 id 的信封(client-request-ordering.md O6,2026-10-15 起;原为 23 号 tip)。不计非法包、不断连,与改前一致。
		SendRequestErrorEnvelope(conn, *request, kRequestMessageParseError);
		return;
	}

	const auto sessionIt = tlsSessionManager.sessions().find(sessionId);
	if (sessionIt == tlsSessionManager.sessions().end())
	{
		LOG_ERROR << "Session not found for session id: " << sessionId;
		return;
	}

	// 本连接没有成功 Login 就不发 CreatePlayer / EnterGame / LeaveGame(login_admission.h)。直连没有 lane,
	// 收包即发出,所以在这里判;成功标记由 rpc_reply_bridge 的直连回包分支写。确定未执行,回与 login 同一个「未登录」码。
	if (gate_login_admission::RequiresSuccessfulLogin(request->message_id()) && !sessionIt->second.loginSucceeded)
	{
		static uint64_t rejectedCount = 0;
		if ((rejectedCount++ & 0x3FF) == 0)
		{
			LOG_WARN << "Login-required request before a successful Login on this connection; rejected (sampled)"
					 << " latest_session_id=" << sessionId << " latest_message_id=" << request->message_id()
					 << " rejected_total=" << rejectedCount;
		}
		SendRequestErrorEnvelope(conn, *request, kLoginSessionNotFound);
		return;
	}

	const SessionDetails sessionDetails =
		BuildSessionDetails(sessionId, sessionIt->second.playerId, &sessionIt->second);

	if (rpcHandlerMeta.sender)
	{
		// 路由规则(保持向后兼容):
		//   1. 会话对目标 nodeType 已有绑定(SessionInfo.SetNodeEntity 过)→ 一律走绑定实体;
		//   2. 无绑定时,有状态节点(Scene)不能随机路由 —— 玩家实体只在特定 scene 节点上,
		//      随机挑一个只会得到"玩家不存在";ResolveSessionTargetNode 对无绑定会话返回 nullopt,
		//      统一落到下面的错误应答;
		//   3. 其余 nodeType(login/guild/friend/chat 等无状态 Go 服务)维持 PickRandomNode 现状。
		// 战斗消息(BattleNodeService)到不了这里:DispatchClientRpcMessage 在分派之前已统一拒绝
		// (turn-based §22 D66),gate 也不再连 battle。
		std::optional<entt::entity> node;
		const bool requiresSessionBinding =
			rpcHandlerMeta.targetNodeType == eNodeType::SceneNodeService;
		if (requiresSessionBinding || sessionIt->second.HasNodeEntity(rpcHandlerMeta.targetNodeType))
		{
			node = ResolveSessionTargetNode(sessionId, rpcHandlerMeta.targetNodeType);
		}
		else
		{
			node = PickRandomNode(rpcHandlerMeta.targetNodeType);
		}
		if (!node)
		{
			LOG_ERROR << "Node not found for session id: " << sessionId << ", message id: " << request->message_id();
			// 确定未发出:回带请求 id 的 1003(原为 23 号 tip)。
			SendRequestErrorEnvelope(conn, *request, kServiceUnavailable);
			return;
		}

		// 断开时只有确实走到过 Login.Login 的会话才需要清理 Login 的
		// session-id 状态。标记必须放在选到节点之后、实际 dispatch 之前。
		if (request->message_id() == ClientPlayerLoginLoginMessageId)
		{
			sessionIt->second.loginStarted = true;
		}

		std::string serializedSessionDetails;
		GrpcCallOptions options;
		if (sessionDetails.SerializeToString(&serializedSessionDetails))
		{
			options.metadata.emplace_back(kSessionBinMetaKey, serializedSessionDetails);
		}
		// 会话轨道交给目标服务(发布轨道设计 §2.6,match 据此决定战斗放在哪条轨道的 battle 上)。直连时会话就挂在本 gate 上,
		// 会话轨道等于本 gate 的轨道;路由模式由路由服按 ForwardRequest.release_track 写同一个键(见 SendRawViaRouter)。
		options.metadata.emplace_back(release_track::kMetadataKey, GetNodeInfo().release_track());
		if (!caller_auth::Append(options.metadata, rpcHandlerMeta.grpcFullMethod, serializedSessionDetails))
		{
			SendRequestErrorEnvelope(conn, *request, kServiceUnavailable);
			return;
		}
		// 直连模式也在所有前置校验/选节点/签名全部通过、真正发出前一刻才执行会话状态转换，
		// 与路由 lane 发出钩子口径一致，避免 Login 瞬断或坏包时提前踢掉 Scene 角色。
		if (gate_client_entry::RejectLoginTransitionBeforeDirectSend(sessionId, sessionIt->second, *request))
		{
			return;
		}
		ApplyLoginTransition(sessionId, sessionIt->second, *request);
		rpcHandlerMeta.sender(
			tlsNodeContextManager.GetRegistry(rpcHandlerMeta.targetNodeType), *node, *rpcHandlerMeta.requestProto,
			// 捕获客户端信封的请求号:回包与失败回执都回显它,客户端按 id 认领(client-rpc-callback.md §3)。
			[sessionId, incarnation = sessionIt->second.incarnation,
			 clientCall = gate_rpc_reply_bridge::DirectClientCall{request->id(), request->message_id()},
			 serializedSessionDetails](const GrpcCallOutcome &outcome, const google::protobuf::Message *reply)
			{ ForwardDirectGrpcCallResult(sessionId, incarnation, clientCall, serializedSessionDetails, outcome, reply); },
			options);
	}
}

// 路由模式下 PROTOCOL_GRPC 消息的唯一出口(HandleGrpcNodeMessage 的替身,
// client-rpc-router.md §3)。与直连路径的差别只有两处:
//   * 不解析 body —— gRpcMethodRegistry 里的共享原型 requestProto 完全不被触碰,
//     原包字节交给路由服,由目标 Go 服务自己解;
//   * 不挑业务实例 —— 只挑路由服实例。
// 三道闸(IsClientMessageId / 体积 / 限速)、GM 闸与战斗消息拒绝仍在调用方
// DispatchClientRpcMessage 里,顺序与直连模式完全相同;本函数只在闸门全部通过后被调用。
//
// 发出走会话路由 lane(docs/design/client-request-ordering.md §4):同一会话的请求按收包顺序单飞,
// 上一条观察到完成才发下一条;没有路由服、lane 满、排队超时等拒绝都由 lane 回带请求 id 的信封。
// Login.Login 的 loginStarted 置位也随 lane 移到真正发出的那一刻(client_request_lane.cpp Pump);LeaveGame / EnterGame 的
// 会话状态变化同样在发出时由 lane 的发出钩子执行(ApplyLoginTransition 一节)。
static void HandleRouterForward(SessionId sessionId, const RpcClientMessagePtr &request)
{
	assert(request->message_id() < gRpcMethodRegistry.size());

	const auto sessionIt = tlsSessionManager.sessions().find(sessionId);
	if (sessionIt == tlsSessionManager.sessions().end())
	{
		LOG_ERROR << "Session not found for session id: " << sessionId;
		return;
	}

	gate_lane::Admit(sessionId, sessionIt->second, request,
					 BuildSessionDetails(sessionId, sessionIt->second.playerId, &sessionIt->second));
}

bool GateClientSessionHandler::ValidateClientMessage(SessionInfo &session, const RpcClientMessagePtr &request, const muduo::net::TcpConnectionPtr &conn) const
{
	if (!CheckMessageSize(session, request, conn))
		return false;
	if (!CheckMessageLimit(session, request, conn))
		return false;
	return true;
}

// Main request handler, forwards the request to the appropriate service
void GateClientSessionHandler::DispatchClientRpcMessage(const muduo::net::TcpConnectionPtr &conn,
													   const RpcClientMessagePtr &request,
													   muduo::Timestamp)
{
	// 客户端的每条消息都是一条请求的起点:开新根(docs/design/distributed-tracing.md §3.3)。转给 scene 的 RPC0 请求经信封带上它;
	// 走 gRPC 的转发在该设计 §10.1 第 4 批接上。客户端帧里没有 trace 字段,客户端指定不了 trace_id。
	// 这个根也是一个 server span(§10.3),按客户端调的方法命名。
	tracing::ScopedRoot requestTrace(tracing::SpanSystem::kGateClient, ClientRequestSpanName(request->message_id()));
	// Reject all game messages until the client passes token verification.
	// 还没验签的连接只有一条未验签记录、没有会话(票据先行,准入设计 P2-4):除了验签请求什么都不收,不回包,直接断开。
	// 唯一会跳过令牌校验的情形:gate_token_secret 为空**且** GATE_RUN_MODE 是
	// dev/test —— 那种情况下 HandleConnectionEstablished 会在建连时就建好已验证的会话
	// 并打一条 SECURITY WARNING。生产模式下空密钥根本连不进来。
	if (PreAuthIncarnationOf(conn))
	{
		LogClientSecurityRejectionSampled("client_request_before_token_verify", kInvalidSessionId);
		conn->forceClose();
		return;
	}
	auto sessionId = GetSessionId(conn);
	const auto sessionIt = tlsSessionManager.sessions().find(sessionId);
	if (sessionIt == tlsSessionManager.sessions().end())
	{
		LogClientSecurityRejectionSampled("client_request_missing_session", sessionId);
		conn->forceClose();
		return;
	}

	auto &session = sessionIt->second;
	tracing::ScopedPlayerId playerContext(PlayerForLogContext(session.playerId));
	// 任何一帧都说明客户端还活着,随后被拒的也算(docs/design/gate-client-heartbeat.md §5.3)。尚未开始跟踪的连接不读时钟。
	gate_client_heartbeat::NoteInboundFrame(session);

	// 会话只在验签成功之后才建,这里恒为已验签;留作纵深防御,处置与上面还没验签的连接相同。
	if (!session.verified)
	{
		LogClientSecurityRejectionSampled("client_request_before_token_verify", sessionId);
		conn->forceClose();
		return;
	}

	// 白名单校验必须排在鉴权闸门之后,并且要计入非法包闸门。
	//
	// 旧写法把这一段放在 `!session.verified` 之前,而且只 LOG_ERROR + 裸 return:
	// 既不计数、也不关连接。于是一个**未认证**的客户端可以无限发不存在的
	// message_id —— 每一个包都让 gate 写一条 ERROR 级日志(同步磁盘 I/O),
	// 却永远碰不到 GATE_ILLEGAL_PACKET_THRESHOLD 的踢人阈值,连接也永不断开。
	// 这是一条不需要任何凭证就能打的日志放大 DoS。
	// SessionInfo::illegalPacketCount 的注释本来就把 "unknown messageId" 和
	// "unauthenticated send" 列为应当计数的情形,这里只是把它真正接上。
	// 只能由 gate 合成的号(Disconnect,login_admission.h IsGateSynthesizedOnly)在这里单独拒绝,处置与未授权号相同,
	// 不依赖生成的白名单是否已经把它摘掉。判定与处置(计非法包、不回包、到阈值断连)在 client_entry_admission.h,
	// 回归用例 GateClientEntryWiring.*(cpp/nodes/gate/tests/client_entry_admission_test.cpp)。
	if (gate_client_entry::RejectUnauthorizedMessageId(sessionId, session, conn, request->message_id()))
	{
		return;
	}

	if (!ValidateClientMessage(session, request, conn))
		return;

	// GM 客户端消息闸(P0-a,gate_security.h「GM 客户端消息闸」一节)。
	//
	// GmAddCurrency(37)/ GmDeductCurrency(49)/ GmBlockCurrency(94)/
	// GmUnblockCurrency(95)/ GmSetPlayerLevel(175)/ GmGrantPet(187) 挂在标了
	// OptionIsClientProtocolService 的 player 服务上,因此一直与 GetBag / MoveStart
	// 走同一条路径进 scene,零鉴权 —— 任何已登录客户端发一个包就能给自己加钱、
	// 升满级、发宝宝。聚宝斋要用人民币寄售(jubaozhai-market.md §12 P0-a),这条
	// 口子等于印钞机接到交易所上。
	//
	// 放在 ValidateClientMessage **之后**:GM 包同样要先过体积与限流两道闸,
	// 否则"被拒绝的消息不占限流额度"会让攻击者用 GM 号无成本刷日志和 CPU
	// (与本函数上面那段"白名单校验必须计入非法包闸门"同一条教训)。
	//
	// 判据是 GATE_RUN_MODE:未设置 = prod = 拒绝(部署链从不设它)。本地联调由
	// tools/scripts/start_game.ps1 显式设 dev。scene 侧另有第二道锁
	// (SCENE_RUN_MODE,player_gm_guard.h),防的是绕开 gate 直连 scene RPC 端口。
	//
	// 拒绝要计非法包:正常客户端根本不知道这些号,连发只可能是在试探。
	if (gate_gm_client_messages::IsGmClientMessage(request->message_id()) &&
		!gate_security::GmClientMessagesAllowed())
	{
		// 趋势证据走采样 WARN(每 1024 次一条);逐条明细只打 DEBUG ——
		// 与上面「坏 message_id」那一支同一口径。每条被拒的包都写一行 WARN
		// 等于把这条闸本身变成日志放大面(拒绝发生在踢线阈值之前)。
		LogClientSecurityRejectionSampled("gm_client_message_refused_in_prod", sessionId);
		LOG_DEBUG << "GM client message refused: GATE_RUN_MODE="
				  << gate_security::RunModeName(gate_security::CurrentRunMode())
				  << " message_id=" << request->message_id()
				  << " session_id=" << sessionId
				  << " player_id=" << session.playerId;
		// 回执而不是静默丢:本地把 GATE_RUN_MODE 忘了设时,robot 冒烟要能立刻
		// 看出"是被闸拦了",而不是超时到一半去猜。kFeatureUnavailable 是既有码,
		// 新增 tip 要改 data/tip/Tip.xlsx(二进制文件,多个并行会话在排队改它)。
		// 回执带请求 id 与原消息号(client-request-ordering.md O6,2026-10-15 起;原为 23 号 tip),理由同下方 battle 拒绝。
		gate_lane::SendEnvelope(session, request->id(), request->message_id(), kFeatureUnavailable);
		if (IllegalPacketCounter::RegisterAndShouldKill(session.illegalPacketCount))
		{
			LOG_WARN << "Session illegal-packet threshold exceeded (GM message in prod) — forceClose."
					 << " count=" << session.illegalPacketCount
					 << " message_id=" << request->message_id();
			conn->forceClose();
		}
		return;
	}

	// 热关停(docs/design/rpc-kill-switch.md §7):gate 是客户端入口,被关停的方法在这里回带请求 id 的信封 1003,
	// 不转发、不进路由 lane。合法协议号,所以不计非法包、不断线;限流额度上面已经扣过(与 Java 版 gate 同口径)。
	// 排在 GM 闸之后(生产环境的 GM 号仍按 GM 闸处置),排在 gate 本地服务与按协议分派之前:观战订阅同样关得掉,
	// 直连与路由两种模式都覆盖。规则按 gate 自己的节点类型 / uuid 与全部范围判;下游节点范围的规则由下游自己判。
	if (kill_switch::CheckMessageId(request->message_id()))
	{
		LOG_DEBUG << "Client request refused by kill switch, session_id=" << sessionId
				  << ", message_id=" << request->message_id();
		gate_lane::SendEnvelope(session, request->id(), request->message_id(), kServiceUnavailable);
		return;
	}

	auto &messageInfo = gRpcMethodRegistry[request->message_id()];

	// gate 本地服务(目前只有观战订阅 GateClientSpectate,battle-spectate-tiered-fanout.md §15.2):不转发、不进路由 lane,
	// 同时覆盖直连与路由两种模式。排在体积 / 限流 / GM 几道闸之后,订阅消息与其它消息占同一份额度。
	if (messageInfo.targetNodeType == eNodeType::GateNodeService)
	{
		// 不经路由 lane:LeaveGame 还排在 lane 里时不受理(LeaveGame 屏障,RejectedBehindQueuedLeaveGame)。
		if (RejectedBehindQueuedLeaveGame(sessionId, session, *request))
		{
			return;
		}
		gate_spectate::HandleClientRequest(sessionId, session, *request);
		return;
	}

	// 战斗消息 gate 两种模式都不中继(turn-based §22 D66):BattleClientPlayer 的上行只走客户端
	// 直连 battle;gate 出站白名单里没有 BattleNodeService,也不维护会话到 battle 的绑定。
	// 这组请求号仍在 IsClientMessageId 里(服务标了 OptionIsClientProtocolService,直连面要用,不能摘掉;
	// 白名单只收 REQUEST / ONE_WAY,Notify* 推送号不在其中,上面已按非法包丢弃,client-rpc-callback.md §7 R4),
	// 所以放在上面几道闸之后、按协议分派之前一处拦下,
	// 同时覆盖直连模式与路由模式,HandleGrpcNodeMessage / HandleRouterForward 都见不到它们。
	// 回 kServiceUnavailable、不计非法包、不断连:这是合法协议号(旧客户端或误走大厅),
	// 踢线会把大厅连接一起拆掉。逐条只打 DEBUG,与上面几道闸的明细日志同一口径。
	// 回执是带请求 id 与原消息号的信封(client-request-ordering.md O6、band-routing 阶段 0d):它排在 lane 之前、
	// 可能先于更早排队请求的回包到达,不带 id 的 23 号 tip 会被客户端当成别的请求的失败。2026-10-15 两版同批改
	// (原为 23 {1003},Java scene-battle-spec D12 同步修订)。
	if (messageInfo.targetNodeType == eNodeType::BattleNodeService)
	{
		LOG_DEBUG << "Battle message through gate rejected(battle uses client direct connections only), session_id=" << sessionId
				  << ", message_id=" << request->message_id();
		gate_lane::SendEnvelope(session, request->id(), request->message_id(), kServiceUnavailable);
		return;
	}

	// 客户端 LeaveGame / EnterGame 均为 PROTOCOL_GRPC：路由模式由 lane 发出钩子执行，
	// 直连模式在 HandleGrpcNodeMessage 全部校验通过并真正发送前一刻执行。
	if (messageInfo.protocol != PROTOCOL_GRPC)
	{
		if (gate_client_entry::RejectLoginTransitionBeforeDirectSend(sessionId, session, *request))
		{
			return;
		}
		ApplyLoginTransition(sessionId, session, *request);
	}

	if (messageInfo.protocol == PROTOCOL_TCP)
	{
		// 不经路由 lane:LeaveGame 还排在 lane 里时不交给 scene(LeaveGame 屏障,RejectedBehindQueuedLeaveGame)。
		if (RejectedBehindQueuedLeaveGame(sessionId, session, *request))
		{
			return;
		}
		// 进会话的场景 lane(client_scene_lane.h,docs/design/client-scene-request-handoff-hold.md §4):按收包顺序发出;
		// 请求-响应消息单飞,玩家换场景节点的窗口里 scene 答复「确定未执行、稍后重投」的请求留在 gate 按序重投,不丢、不乱序。
		// 内层方法的响应是 Empty 的是单向消息(MoveStart / MoveStop / MoveSync 等),scene 不回包,前面的请求都发出了就发。
		const auto *innerResponse = messageInfo.responseProto.get();
		const bool oneWay = innerResponse == nullptr || innerResponse->GetDescriptor() == ::Empty::GetDescriptor();
		gate_scene_lane::Admit(sessionId, session, request, oneWay, std::chrono::steady_clock::now());
	}
	else if (messageInfo.protocol == PROTOCOL_GRPC)
	{
		// 路由模式(GATE_CLIENT_RPC_ROUTER=1):原包交给路由服,不解析、不挑业务实例;
		// 直连模式:typed sender 直发业务服务,除战斗(上面已拒)外与引入路由服之前一致(D34)。
		if (gate_router_mode::IsRouterModeEnabled())
		{
			HandleRouterForward(sessionId, request);
		}
		else
		{
			HandleGrpcNodeMessage(sessionId, request, conn);
		}
	}
}

void GateClientSessionHandler::DispatchTokenVerify(const muduo::net::TcpConnectionPtr &conn,
												  const ClientTokenVerifyRequestPtr &message,
												  muduo::Timestamp)
{
	// 验签消息同样是请求的起点:开新根(docs/design/distributed-tracing.md §3.3),也是一个 server span(§10.3)。
	tracing::ScopedRoot requestTrace(tracing::SpanSystem::kGateClient, tracing::SpanName{"gate.token_verify"});

	// 与 HandleConnectionEstablished 同一条判据:空密钥的处置由显式运行模式
	// 决定,不能只看"密钥是不是空字符串"。这条路径尤其致命 —— 旧写法下客户端
	// 只要发一条 ClientTokenVerifyRequest,不带任何签名,就能拿到 success=true
	// 并被标成已验证。
	const auto runMode = gate_security::CurrentRunMode();
	const auto &secret = gNodeConfigManager.GetBaseDeployConfig().gate_token_secret();
	const auto secretVerdict = gate_security::ClassifyTokenSecret(secret, runMode);

	// 验签成功的应答:记下这条连接的来源环境(client_origin.h),回包通告心跳参数,并从这一刻起按空闲超时判死这条连接、
	// 登记登录期限(含 dev 免验签:那里每条验签请求都答,重复调用不重复登记)。docs/design/gate-client-heartbeat.md §5.1。
	auto sendSuccess = [&](const SessionId sessionId, SessionInfo &session, const client_liveness::SteadyTime verifiedAt)
	{
		session.clientIp = gate_client_origin::PublicSourceAddress(conn->peerAddress(), websocket::ForwardedFor(conn));
		session.clientDeviceDigest = gate_client_origin::DeviceDigest(message->device_id());
		ClientTokenVerifyResponse resp;
		resp.set_success(true);
		gate_client_heartbeat::OnTokenVerified(sessionId, session, resp, verifiedAt);
		protobufCodec.send(conn, resp);
	};

	// 已经有会话的连接:验签成功过,或 dev 免验签建连即建了会话。
	const std::optional<uint64_t> preAuthKey = PreAuthIncarnationOf(conn);
	if (!preAuthKey)
	{
		const SessionId sessionId = GetSessionId(conn);
		const auto sessionIt = tlsSessionManager.sessions().find(sessionId);
		if (sessionIt == tlsSessionManager.sessions().end())
		{
			LogClientSecurityRejectionSampled("token_verify_missing_session", sessionId);
			conn->forceClose();
			return;
		}
		SessionInfo &session = sessionIt->second;
		tracing::ScopedPlayerId playerContext(PlayerForLogContext(session.playerId));
		gate_client_heartbeat::NoteInboundFrame(session);
		if (secretVerdict == gate_security::TokenSecretVerdict::kDevBypass)
		{
			// 明确授权的免验签(dev / test 且没配密钥):会话建连时已建好、已标成已验证,每条验签请求都答成功、不看票据。
			sendSuccess(sessionId, session, std::chrono::steady_clock::now());
			return;
		}
		// 已经验过签的连接又发验签请求。客户端每条连接只发一次(mmorpg-client 的 GameClient.ConnectAndEnter),重发是协议违例:
		// 不回包(回包等于白送一次序列化与下行),计一次非法包,到阈值断开(docs/design/gate-connection-admission-control.md §5 第 5 条)。
		LogClientSecurityRejectionSampled("token_verify_repeated", sessionId);
		if (IllegalPacketCounter::RegisterAndShouldKill(session.illegalPacketCount))
		{
			LOG_WARN << "Session illegal-packet threshold exceeded (repeated token verify) -- forceClose."
					 << " count=" << session.illegalPacketCount << " session_id=" << sessionId;
			conn->forceClose();
		}
		return;
	}

	// 还没验签的连接(票据先行,准入设计 P2-4):它只有一条未验签记录,没有会话,下面校验票据时一个业务对象都不建。
	// 记录已被承压淘汰、握手超时摘掉的连接正在关,codec 不再分发它的帧;万一走到这里也只关、不答。
	if (!tlsSessionManager.preAuthConnections().contains(*preAuthKey))
	{
		LogClientSecurityRejectionSampled("token_verify_missing_preauth", kInvalidSessionId);
		conn->forceClose();
		return;
	}
	auto rejectAndClose = [&](const char *reason, const std::string &clientError)
	{
		LogClientSecurityRejectionSampled(reason, kInvalidSessionId);
		ClientTokenVerifyResponse resp;
		resp.set_success(false);
		resp.set_error(clientError);
		protobufCodec.send(conn, resp);
		// shutdown 立刻把状态切到 kDisconnecting,codec 会停止分发 pipeline;
		// 短延迟给错误应答一个 flush 窗口,随后强关,不让恶意端长期占槽。未验签记录由断开回调摘。
		conn->shutdown();
		conn->forceCloseWithDelay(0.1);
	};

	if (secretVerdict == gate_security::TokenSecretVerdict::kDevBypass)
	{
		// dev 免验签的连接建连时就建了会话,走不到这里;万一走到,照免验签处理:建会话、答成功、不看票据。
		const auto verifiedAt = std::chrono::steady_clock::now();
		const std::optional<SessionId> sessionId =
			gate_connection_admission::OpenVerifiedSession(conn, std::string{}, verifiedAt);
		sendSuccess(*sessionId, tlsSessionManager.sessions().at(*sessionId), verifiedAt);
		return;
	}

	if (secretVerdict == gate_security::TokenSecretVerdict::kRefuse)
	{
		rejectAndClose("token_secret_not_configured", "gate token secret not configured");
		return;
	}

	// Recompute HMAC-SHA256(secret, payload) and compare with client-provided signature (hex)
	const auto &payloadBytes = message->payload();
	const auto &clientSig = message->signature();

	auto expectedHex = gate_security::HmacSha256Hex(secret, payloadBytes);
	std::string clientSigStr(clientSig.begin(), clientSig.end());

	// 常数时间比较。std::string 的 != 在首个不匹配字节处提前返回,
	// 攻击者可用计时差逐字节猜签名。长度不等可以直接拒(长度不是秘密)。
	if (!gate_security::ConstantTimeEquals(expectedHex, clientSigStr))
	{
		rejectAndClose("token_hmac_mismatch", "invalid token signature");
		return;
	}

	// Deserialize payload and validate fields
	GateTokenPayload payload;
	if (!payload.ParseFromString(payloadBytes))
	{
		rejectAndClose("token_payload_parse_failed", "malformed token payload");
		return;
	}

	// Check gate_node_id matches this gate
	if (payload.gate_node_id() != gNode->GetNodeId())
	{
		rejectAndClose("token_gate_node_mismatch", "token not for this gate");
		return;
	}

	// gate_node_id 只在 zone 内唯一：普通 AssignGate 票据带 zone_id（target_zone_id=0），
	// 重定向票据同时带 target_zone_id。两者非 0 时均须匹配本区，防止别区同号 gate 票据穿透本区排队/白名单。
	const uint32_t localZoneId = gNode->GetNodeInfo().zone_id();
	if (payload.zone_id() != 0 && payload.zone_id() != localZoneId)
	{
		rejectAndClose("token_zone_mismatch", "token not for this zone");
		return;
	}
	if (payload.target_zone_id() != 0 && payload.target_zone_id() != localZoneId)
	{
		rejectAndClose("token_target_zone_mismatch", "token not for this zone");
		return;
	}

	// Check expiry
	auto now = static_cast<int64_t>(std::time(nullptr));
	if (payload.expire_timestamp() <= now)
	{
		rejectAndClose("token_expired", "token expired");
		return;
	}

	// 票据全部验过,这时才发 session_id、建会话(票据先行,准入设计 P2-4:会话表与发号器都挡在票据之后),
	// 未验签记录随之摘掉,握手耗时进直方图。
	// 一张票同一时刻只开一条连接:这张票已有一条活着的连接就拒绝这一条(docs/design/login-queue-2026-05.md §5),这时不建会话。
	// 合法客户端每次连接都现领一张新票(重连、重定向失败都不复用旧票),碰不到这一条。
	const auto verifiedAt = std::chrono::steady_clock::now();
	const std::optional<SessionId> sessionId =
		gate_connection_admission::OpenVerifiedSession(conn, clientSigStr, verifiedAt);
	if (!sessionId)
	{
		rejectAndClose("token_in_use", "token already in use");
		return;
	}
	SessionInfo &session = tlsSessionManager.sessions().at(*sessionId);

	// todo.md #76 slice A — install the per-session HMAC key carried in
	// the verified token payload. Empty bytes mean "client/server pair
	// hasn't rolled out the signed-message path yet" — we accept the
	// verification anyway and fall back to the adler32-only path in
	// codec.cpp. Once the wire-format slot for `hmac_tag` lands
	// (slice B), absent key here flags the connection as "unsigned-
	// allowed" so the gate's per-message verifier knows whether to
	// require a tag.
	// 非法包计数随新会话从 0 开始:验签之前没有会话,违规的包直接断开,不计数。
	session.hmacSessionKey.assign(payload.hmac_session_key());

	// 重定向票据的绑定信息(CZ-8):只存不判,随 SessionDetails 交给 login EnterGame 校验。
	session.ticketPlayerId = payload.player_id();
	session.ticketTargetZoneId = payload.target_zone_id();
	// 票据绑定的账号摘要:同样只存不判,随 SessionDetails 交给 login 的 Login 比对(借来的票登不上别的账号)。
	session.ticketAccountDigest.assign(payload.account_digest());

	sendSuccess(*sessionId, session, verifiedAt);
	LOG_DEBUG << "[Token] Session verified, session_id: " << *sessionId
			  << " hmac_key_len=" << session.hmacSessionKey.size();
}

void GateClientSessionHandler::OnNodeRemoveEventHandler(const OnNodeRemoveEvent &pb)
{
	// 路由服节点摘除不需要在这里处理路由 lane:Node 先摘掉实体上的 MuduoGrpcChannelPtr,~Channel 把其上的在途调用
	// 以 UNAVAILABLE 经 queueInLoop 排进下一轮,再触发本事件、DestroyEntity。那些失败回调经 rpc_reply_bridge 交给
	// gate_lane::OnRouterCallFailed 认领(恰好一次)、回 1003、放行同一会话的下一条;放行时 PickRouter 要求实体
	// 挂着通道,不会再选中被摘节点。这里清会话上记着的目标节点;场景服没了的会话另外登记,等不到改派就关连接让客户端重连。
	const auto now = gate_scene_entry::Clock::now();
	std::size_t sessionsWithoutScene = 0;
	for (auto &[sessionId, session] : tlsSessionManager.sessions())
	{
		if (session.GetNodeEntity(pb.nodeType) != pb.node)
			continue;
		session.SetNodeEntity(pb.nodeType, entt::null);
		if (pb.nodeType == SceneNodeService)
		{
			gate_scene_entry::OnSceneNodeLost(sessionId, session, now);
			++sessionsWithoutScene;
		}
	}
	if (sessionsWithoutScene > 0)
	{
		LOG_WARN << "[SceneEntry] scene node removed while players were still bound to it: sessions=" << sessionsWithoutScene;
	}
}
