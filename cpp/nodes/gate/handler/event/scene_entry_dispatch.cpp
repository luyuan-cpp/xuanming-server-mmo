#include "scene_entry_dispatch.h"

#include <chrono>
#include <cstddef>
#include <cstdint>
#include <optional>
#include <sstream>
#include <string_view>
#include <type_traits>
#include <unordered_set>
#include <utility>
#include <vector>

#include "muduo/base/Logging.h"
#include "metrics/metrics_registry.h"
#include "session/manager/session_manager.h"
#include "scene_node_loss.h"
#include "scene_route_helper.h"
#include "handler/rpc/client_session_handler.h"
#include "gate_codec.h"
#include "spectate/gate_spectate_client.h"
#include "proto/scene/scene.pb.h"
#include "proto/scene/client_player_common.pb.h"
#include "proto/common/base/message.pb.h"
#include "proto/common/base/common.pb.h"
#include "rpc/service_metadata/scene_service_metadata.h"
#include "rpc/service_metadata/client_player_common_service_metadata.h"
#include "table/proto/tip/common_error_tip.pb.h"
#include "table/proto/tip/scene_error_tip.pb.h"
#include "thread_context/node_context_manager.h"
#include "network/rpc_client.h"
#include "node/system/node/node_util.h"

static_assert(std::is_same_v<gate_scene_entry::Clock, SceneEntryClock>,
              "scene_entry_dispatch.h 的 Clock 必须与欠账记录用的 SceneEntryClock 是同一个单调时钟");

namespace
{
using gate_scene_entry::Clock;

// 有欠账的会话索引。扫描只遍历它而不是整张会话表:正常情况下它是空的,定时器每 250ms 只做一次 empty()。
// 它只是索引,真相在 SessionInfo::pendingSceneEntry:会话 erase(断线)或 session_id 被复用时,
// 扫描 find 不到欠账就把索引项删掉,不需要断线回调来配合。thread_local:只由 gate 主 EventLoop 线程读写。
thread_local std::unordered_set<SessionId> tlsSessionsWithPendingEntry;

// 场景服没了、正在等改派路由的会话(scene_node_loss.h),由同一个 250ms 扫描收尾。
thread_local gate_scene_node_loss::StrandedSessionQueue tlsStrandedSessions;

// 进程累计值,不以 player_id 做任何维度。两个读者读同一份:30s 一行的 [SceneEntry] 汇总,与 /metrics 的
// gate_scene_entry_*(gate_scene_entry::CollectMetrics,2026-11-27 起;key 都取 VisitSceneEntryCounters)。
struct SceneEntryCounters
{
    uint64_t deferred{0};      // 首次尝试没发出去、进入补发的路由决策数
    uint64_t recovered{0};     // 补发后成功交付
    uint64_t gaveUp{0};        // 超限放弃(已推 3023 + 34 并关连接)
    uint64_t superseded{0};    // 欠账未结清时被新路由决策整体替换
    uint64_t sessionClosed{0}; // 客户端连接已不可用或会话已消失,欠账随之撤销
    uint64_t playerChanged{0}; // 欠账属于另一名角色,撤销(不踢线)
    uint64_t sceneLostClosed{0}; // 场景服没了、宽限内没等到新路由,推 1003 并关了连接(不踢线)

    bool operator==(const SceneEntryCounters &) const = default;
};

thread_local SceneEntryCounters tlsCounters;
thread_local SceneEntryCounters tlsLastSummaryCounters;

// [SceneEntry] 汇总行的计数 key 与顺序(pending 另写,它是此刻的欠账数,不是累计值)。
template <typename Emit>
void VisitSceneEntryCounters(const SceneEntryCounters &c, Emit &&emit)
{
    emit("deferred", c.deferred);
    emit("recovered", c.recovered);
    emit("gave_up", c.gaveUp);
    emit("superseded", c.superseded);
    emit("session_closed", c.sessionClosed);
    emit("player_changed", c.playerChanged);
    emit("scene_lost_closed", c.sceneLostClosed);
}
thread_local std::size_t tlsLastSummaryPending{0};
thread_local Clock::time_point tlsNextSummaryAt{};

// 30s 汇总:故障期间排障以汇总行里的 pending / gave_up 为准,逐条的延后 / 恢复日志只采样。
constexpr std::chrono::seconds kSummaryInterval{30};

// 1/64 采样,第一条必打。延后与恢复的量级等于故障期间的进场数,不能逐条写。
constexpr uint64_t kSampleMask = 0x3F;
thread_local uint64_t tlsDeferredLogSeq{0};
thread_local uint64_t tlsRecoveredLogSeq{0};
thread_local uint64_t tlsPlayerChangedLogSeq{0};
// 链路判定通过、SendRequest 却在本地拒绝(竞态或编程错误),同样 1/64 采样。
thread_local uint64_t tlsSendRejectedLogSeq{0};

bool ShouldLogSampled(uint64_t &seq)
{
    return (seq++ & kSampleMask) == 0;
}

int64_t ElapsedMs(const Clock::time_point from, const Clock::time_point to)
{
    return std::chrono::duration_cast<std::chrono::milliseconds>(to - from).count();
}

// 向 scene 转发 PlayerEnterGameNode,如实返回"有没有真的交出去"。
// 通信层确认链路已可双向使用后才交付进场;建立步骤与当前连接的核验都由 RpcClient 隐藏。
// 未就绪都是"本地确定没发出去",调用方可以安全地补发(I1);一旦返回 kSent 就不再重发。
//
// playerId / homeZoneId / ownerEpoch / loginGeneration 一律从会话取:路由到达时已把最新决策写进会话,BindSession
// 晚到的补发读不到路由事件,只能从会话取。sceneId 显式传入:会话的 sceneId 只在转发成功后才提交,调用时还是旧图。
SceneForwardResult ForwardPlayerToScene(const SessionId sessionId, const uint32_t enterGsType,
                                        const entt::entity sceneNode, const SessionInfo &session,
                                        const uint64_t sceneId)
{
    // LOGIN_NONE(0) 用于已登录角色换图;要不要转发、以什么类型转发由 ApplyRoute 决定。
    auto &sceneNodeRegistry = tlsNodeContextManager.GetRegistry(SceneNodeService);
    if (!sceneNodeRegistry.valid(sceneNode))
    {
        return SceneForwardResult::kNodeNotFound;
    }

    const auto *rpcClient = sceneNodeRegistry.try_get<RpcClientPtr>(sceneNode);
    if (!rpcClient || !*rpcClient)
    {
        return SceneForwardResult::kNoRpcClient;
    }

    if (!(*rpcClient)->IsReady())
    {
        return SceneForwardResult::kNotConnected;
    }

    const auto* info = sceneNodeRegistry.try_get<NodeInfo>(sceneNode);
    const auto nodeId = info != nullptr ? info->node_id() : 0;
    const auto playerId = session.playerId;

    PlayerEnterGameNodeRequest req;
    req.set_player_id(playerId);
    req.set_session_id(sessionId);
    req.set_enter_gs_type(enterGsType);
    req.set_scene_id(sceneId);
    // 归属 zone 与 epoch 原样透传(cross-zone-scene-travel.md CZ-3 / CZ-4):gate 不做任何校验或补默认值,
    // 0 也照发——它是 scene 侧"兼容窗口/未知"的信号,gate 擅自填进程 zone 会把 fail-closed 变成静默落错库。
    req.set_home_zone_id(session.homeZoneId);
    req.set_owner_epoch(session.ownerEpoch);
    req.set_owner_revision(session.ownerRevision);
    // 登录代次盖章(scene-enter-session-fence.md §4):会话上记的是本会话、本角色见过的最高值,scene 自发的
    // 换图路由(0)也由它盖章。0 同样照发 —— 上游未带代次,由 scene 栅栏按版本 0 规则处理,gate 不补值。
    req.set_login_generation(session.loginGeneration);

    // 单向发送(id = 0,不要应答):PlayerEnterGameNode 返回 Empty,线上与旧的 CallRemoteMethod 逐字节相同。
    // 走方法 tag(ScenePlayerEnterGameNodeRpc):消息号与请求类型同出一处,请求类型在编译期钉住;消息号与帧不变。
    // 返回 false = 本地确定没交给连接(链路刚断 / 请求与注册表不符 / 序列化失败;RpcClient / RpcChannel 内部已计数并采样告警),
    // 与上面的链路判定同属"确定没发出去",按 kNotConnected 交给欠账补发(I1),不新增结果类型、不改补发规则。
    // 以前这里拿不到失败,只能当作 kSent 清掉欠账。
    if (!(*rpcClient)->SendRequest<ScenePlayerEnterGameNodeRpc>(req))
    {
        if (ShouldLogSampled(tlsSendRejectedLogSeq))
        {
            LOG_WARN << "ForwardPlayerToScene: SendRequest rejected locally, treating as link not ready. scene_node_id="
                     << nodeId << " player=" << playerId << " session=" << sessionId
                     << " scene_id=" << sceneId << " rejected_seq=" << tlsSendRejectedLogSeq;
        }
        return SceneForwardResult::kNotConnected;
    }

    LOG_DEBUG << "ForwardPlayerToScene: sent PlayerEnterGameNode to scene_node_id=" << nodeId
              << " player=" << playerId << " session=" << sessionId
              << " scene_id=" << sceneId << " enter_gs_type=" << enterGsType
              << " home_zone_id=" << session.homeZoneId << " owner_epoch=" << session.ownerEpoch
              << " login_generation=" << session.loginGeneration;
    return SceneForwardResult::kSent;
}

// 按业务 node_id 解析 gate 上的 scene 节点实体号;每次尝试都重新解析,不缓存实体号(I3)。
std::optional<entt::entity> ResolveSceneNodeEntity(const uint32_t nodeId)
{
    return NodeUtils::FindNodeEntityByNodeId(SceneNodeService, nodeId);
}

// 放弃收口:只做三件事 —— 推 tip、踢线、关连接(I6)。
// ExitGame 与 login 断线租约仍走断线回调:会话的指向在失败窗口里没被改写(I5),ExitGame 落到上一次成功
// 提交的节点,与"路由从未到达 gate 时断线"是同一条既有路径;那边怎么处置由它自己的退出 / 冻结逻辑决定,
// gate 不做任何假设,本函数也不引入新的解冻或销毁入口。
void GiveUpSceneEntry(const SessionId sessionId, SessionInfo &session, const Clock::time_point now)
{
    if (!session.pendingSceneEntry.has_value())
    {
        return;
    }
    const PendingSceneEntry entry = *session.pendingSceneEntry;
    session.pendingSceneEntry.reset();
    ++tlsCounters.gaveUp;

    // 每个会话一条、不采样:这是玩家被踢的唯一服务端证据。量级等于故障期间的进场数。
    LOG_ERROR << "[SceneEntry] giving up session_id=" << sessionId
              << " player_id=" << session.playerId
              << " entry_player_id=" << entry.target.playerId
              << " target_node_id=" << entry.target.nodeId
              << " scene_id=" << entry.target.sceneId
              << " attempts=" << entry.attempts
              << " first_failure=" << SceneForwardResultName(entry.firstFailure)
              << " last_failure=" << SceneForwardResultName(entry.lastFailure)
              << " elapsed_ms=" << ElapsedMs(entry.routedAt, now)
              << ",push kEnterSceneFailed and disconnect;close session";

    const auto conn = session.conn.lock();
    if (!conn || !conn->connected())
    {
        return;
    }

    // 与"进场没成 = 3023"契约一致(login 显式拒绝、scene 转发后拒绝都用同一个码),客户端走同一条收口路径:
    // 等进场期间 IsEnterFailureTip 命中提前收口,34 的 reason 由 DescribeKickReason 判为传送失败码。
    // 三条消息走同一条 TCP、同一线程,天然有序:tip → 34 → 关写端。
    GateClientSessionHandler::SendTipToClient(conn, kEnterSceneFailed);

    GameKickPlayerRequest kickMsg;
    kickMsg.mutable_reason()->set_id(kEnterSceneFailed);
    MessageContent mc;
    mc.set_message_id(SceneClientPlayerCommonKickPlayerMessageId);
    mc.set_serialized_message(kickMsg.SerializeAsString());
    GetGateCodec().send(conn, mc);

    // shutdown 只关写端,等发送缓冲排空后才真正 shutdownWrite,不走 handleClose,所以不会在本调用栈里
    // erase 会话;forceCloseWithDelay 是 muduo 的弱回调,兜住不配合挥手的客户端。
    conn->shutdown();
    conn->forceCloseWithDelay(gate_scene_entry::kGiveUpForceCloseDelaySeconds);
}

// 场景服没了、宽限内没等到新路由的会话:推 1003、关连接。不发踢线(34):客户端收到踢线不自动重连,只断线才会自己重连
// 回来。1003 就是这几秒里它每个操作收到的那个码(「服务不可用」)。不会 erase 会话,理由同 GiveUpSceneEntry。
void CloseStrandedSession(const SessionId sessionId, SessionInfo &session)
{
    const auto conn = session.conn.lock();
    if (!conn || !conn->connected())
    {
        return;
    }
    ++tlsCounters.sceneLostClosed;
    // 每个会话一条、不采样:这是玩家被断开的唯一服务端证据。量级等于那台场景服上的在线人数。
    LOG_WARN << "[SceneEntry] scene node is gone and no new route arrived, closing the connection so the client reconnects:"
             << " session_id=" << sessionId << " player_id=" << session.playerId
             << " scene_node_id=" << session.lastSceneRoute.nodeId << " scene_id=" << session.sceneId;
    GateClientSessionHandler::SendTipToClient(conn, kServiceUnavailable);
    conn->shutdown();
    conn->forceCloseWithDelay(gate_scene_entry::kGiveUpForceCloseDelaySeconds);
}

// 对会话上的欠账做一次尝试并按结果收口。不会 erase 会话(见 GiveUpSceneEntry 的说明),
// 所以调用方手里的会话引用在返回后仍然有效。
void AttemptAndSettle(const SessionId sessionId, SessionInfo &session, const Clock::time_point now)
{
    if (!session.pendingSceneEntry.has_value())
    {
        tlsSessionsWithPendingEntry.erase(sessionId);
        return;
    }

    // 客户端连接不可用(断开中、被顶号 kick 的 shutdown、LeaseExpired 的 forceClose、我们自己放弃之后):
    // 撤销欠账,不转发、不提交。对每一次尝试都生效,包括路由刚到时那一次 —— 给一条正在关闭的连接转发进场
    // 只会制造一个马上要退出的实体。跨会话抢绑定现在由 scene 的登录代次栅栏拦在入口(代次更旧、同代异会话、
    // 对方有代次而本请求没有都拒,scene-enter-session-fence.md §5),但当前身份没有代次(经旧版上游登录)时
    // scene 仍放行,所以这里照旧不发,作为第一道防线。
    const auto clientConn = session.conn.lock();
    if (!clientConn || !clientConn->connected())
    {
        session.pendingSceneEntry.reset();
        tlsSessionsWithPendingEntry.erase(sessionId);
        ++tlsCounters.sessionClosed;
        return;
    }

    // 尝试成功后欠账会被清掉,日志要用的字段先拷一份。
    const PendingSceneEntry before = *session.pendingSceneEntry;

    const auto outcome = gate_scene_route::AttemptPendingSceneEntry(
        session, now, ResolveSceneNodeEntity,
        [&](const uint32_t enterType, const entt::entity nodeEntityId, const uint64_t sceneId)
        {
            return ForwardPlayerToScene(sessionId, enterType, nodeEntityId, session, sceneId);
        });

    switch (outcome)
    {
    case gate_scene_route::SceneEntryAttempt::kApplied:
        tlsSessionsWithPendingEntry.erase(sessionId);
        if (before.attempts > 0)
        {
            ++tlsCounters.recovered;
            if (ShouldLogSampled(tlsRecoveredLogSeq))
            {
                LOG_INFO << "[SceneEntry] forward recovered session_id=" << sessionId
                         << " player_id=" << session.playerId
                         << " target_node_id=" << before.target.nodeId
                         << " scene_id=" << before.target.sceneId
                         << " attempts=" << (before.attempts + 1)
                         << " last_failure=" << SceneForwardResultName(before.lastFailure)
                         << " elapsed_ms=" << ElapsedMs(before.routedAt, now)
                         << " recovered_total=" << tlsCounters.recovered << " (sampled 1/64)";
            }
        }
        return;

    case gate_scene_route::SceneEntryAttempt::kRetryLater:
        tlsSessionsWithPendingEntry.insert(sessionId);
        if (before.attempts == 0)
        {
            ++tlsCounters.deferred;
            if (ShouldLogSampled(tlsDeferredLogSeq))
            {
                const auto &entry = *session.pendingSceneEntry;
                LOG_WARN << "[SceneEntry] forward deferred session_id=" << sessionId
                         << " player_id=" << session.playerId
                         << " target_node_id=" << entry.target.nodeId
                         << " scene_id=" << entry.target.sceneId
                         << " failure=" << SceneForwardResultName(entry.lastFailure)
                         << " retry_in_ms=" << ElapsedMs(now, entry.nextAttemptAt)
                         << " deferred_total=" << tlsCounters.deferred << " (sampled 1/64)";
            }
        }
        return;

    case gate_scene_route::SceneEntryAttempt::kGiveUp:
        tlsSessionsWithPendingEntry.erase(sessionId);
        GiveUpSceneEntry(sessionId, session, now);
        return;

    case gate_scene_route::SceneEntryAttempt::kPlayerMismatch:
        // 欠账属于另一名角色(同一条连接上换过角色):撤销欠账、不踢线,连接属于当前角色。若这条连接之后
        // 真的换回路由所属的角色,它的 BindSession 会凭 lastSceneRoute 重建欠账;当前角色则等它自己的路由。
        tlsSessionsWithPendingEntry.erase(sessionId);
        session.pendingSceneEntry.reset();
        ++tlsCounters.playerChanged;
        if (ShouldLogSampled(tlsPlayerChangedLogSeq))
        {
            LOG_WARN << "[SceneEntry] route belongs to another player, entry cancelled session_id=" << sessionId
                     << " session_player_id=" << session.playerId
                     << " entry_player_id=" << before.target.playerId
                     << " target_node_id=" << before.target.nodeId
                     << " scene_id=" << before.target.sceneId
                     << " player_changed_total=" << tlsCounters.playerChanged << " (sampled 1/64)";
        }
        return;
    }
}

// 计数或积压有变化才打:空闲的 gate 不刷日志。
void MaybeLogSummary(const Clock::time_point now)
{
    if (now < tlsNextSummaryAt)
    {
        return;
    }
    tlsNextSummaryAt = now + kSummaryInterval;

    const auto pending = tlsSessionsWithPendingEntry.size();
    if (tlsCounters == tlsLastSummaryCounters && pending == tlsLastSummaryPending)
    {
        return;
    }
    tlsLastSummaryCounters = tlsCounters;
    tlsLastSummaryPending = pending;

    std::ostringstream line;
    line << "[SceneEntry]";
    VisitSceneEntryCounters(tlsCounters, [&line](std::string_view key, uint64_t value) { line << ' ' << key << '=' << value; });
    line << " pending=" << pending;
    LOG_INFO << line.str();
}
} // namespace

namespace gate_scene_entry
{
void OnRouteDecision(const SessionId sessionId, SessionInfo &session, const SceneRouteTarget &target,
                     const Clock::time_point now)
{
    session.lastSceneRoute = target;
    if (session.pendingSceneEntry.has_value())
    {
        ++tlsCounters.superseded;
    }
    // 以最近一次路由决策为准,整体替换并重新计时。
    session.pendingSceneEntry = gate_scene_route::BeginPendingSceneEntry(target, now);
    AttemptAndSettle(sessionId, session, now);
}

void OnLoginTypeBound(const SessionId sessionId, SessionInfo &session, const Clock::time_point now)
{
    if (session.pendingEnterGsType == 0)
    {
        return;
    }
    if (!session.pendingSceneEntry.has_value())
    {
        auto entry = gate_scene_route::EntryForLateLoginBinding(session, now);
        if (!entry.has_value())
        {
            // 还没收到本角色的路由:登录类型留在会话里,等路由到达时由 OnRouteDecision 一并转发。
            return;
        }
        session.pendingSceneEntry = std::move(*entry);
    }
    AttemptAndSettle(sessionId, session, now);
}

void OnClientLeaveGame(const SessionId sessionId, SessionInfo &session)
{
    // 先通知、后遗忘(R5):清掉指向之后,这条会话再断线也不会替它给原节点发 ExitGame 了。
    uint32_t sceneNodeId = 0;
    const bool hadSceneBinding = session.HasNodeEntity(SceneNodeService);
    // 主动登出:scene 立即退出,不按断线保留(docs/design/player-connection-lost-hold.md §3)。
    const bool exitSent =
        GateClientSessionHandler::NotifySceneExitGame(sessionId, session, EXIT_GAME_REASON_LOGOUT, sceneNodeId);
    const uint64_t previousSceneId = session.sceneId;
    const uint64_t previousOwnerEpoch = session.ownerEpoch;
    const bool hadPendingEntry = session.pendingSceneEntry.has_value();

    gate_scene_route::ResetSceneRoute(session);
    tlsSessionsWithPendingEntry.erase(sessionId);
    // TCP 不断、之后可能换角色,而观战凭证绑的是离开的这个角色。只摘订阅表,不发帧、不碰连接,之后可以重新订阅。
    gate_spectate::OnSessionClosed(sessionId);

    if (hadSceneBinding || previousSceneId != 0 || hadPendingEntry)
    {
        // 每次 LeaveGame 一条:量级等于"回选角"次数,不是逐帧路径。没绑过 scene 的(选角界面重复点)不打。
        LOG_INFO << "[SceneEntry] client LeaveGame: scene route reset session_id=" << sessionId
                 << " player_id=" << session.playerId
                 << " scene_node_id=" << sceneNodeId
                 << " scene_id=" << previousSceneId
                 << " owner_epoch=" << previousOwnerEpoch
                 << " exit_game_sent=" << exitSent
                 << " pending_entry_cancelled=" << hadPendingEntry;
    }
}

void OnClientEnterGame(const SessionId sessionId, SessionInfo &session)
{
    if (session.sceneRouteResetPending && !session.enterGameSentAfterLeave)
    {
        // 每次"回选角之后再进"一条,量级同 OnClientLeaveGame 的日志。
        LOG_INFO << "[SceneEntry] client EnterGame after LeaveGame: accepting routes of the new login from now on, session_id="
                 << sessionId << " player_id=" << session.playerId
                 << " login_generation_at_leave=" << session.loginGenerationAtReset;
    }
    gate_scene_route::NoteEnterGameRequested(session);
}

void OnSceneNodeLost(const SessionId sessionId, const SessionInfo &session, const Clock::time_point now)
{
    tlsStrandedSessions.Note(sessionId, session, now);
}

void RetryDueSceneEntries(const Clock::time_point now)
{
    MaybeLogSummary(now);
    tlsStrandedSessions.CloseDue(tlsSessionManager.sessions(), now, &CloseStrandedSession);
    if (tlsSessionsWithPendingEntry.empty())
    {
        return;
    }

    // 拷快照再逐个重新 find:AttemptAndSettle 会增删索引项。
    const std::vector<SessionId> snapshot(tlsSessionsWithPendingEntry.begin(), tlsSessionsWithPendingEntry.end());
    auto &sessions = tlsSessionManager.sessions();
    for (const auto sessionId : snapshot)
    {
        const auto it = sessions.find(sessionId);
        if (it == sessions.end() || !it->second.pendingSceneEntry.has_value())
        {
            // 会话已 erase(断线)或 session_id 已被新会话复用:欠账随旧会话一起没了,这里只清索引并计入
            // session_closed,让汇总行的 pending 与计数对得上。
            tlsSessionsWithPendingEntry.erase(sessionId);
            ++tlsCounters.sessionClosed;
            continue;
        }
        if (it->second.pendingSceneEntry->nextAttemptAt > now)
        {
            continue;
        }
        AttemptAndSettle(sessionId, it->second, now);
    }
}

void CollectMetrics(prometheus_text::Writer &writer)
{
    writer.BeginFamily("gate_scene_entry_events_total",
                       "Scene entry forwarding retries on this gate since process start, by event (same keys as the "
                       "[SceneEntry] summary log line): deferred (first attempt not sent), recovered, gave_up (pushed 3023 "
                       "and kicked), superseded, session_closed, player_changed, scene_lost_closed (its scene node "
                       "disappeared and no new route arrived: pushed 1003 and closed, the client reconnects).",
                       prometheus_text::MetricType::kCounter);
    VisitSceneEntryCounters(tlsCounters, [&writer](std::string_view key, uint64_t value) { writer.Sample({{"event", key}}, value); });
    writer.BeginFamily("gate_scene_entry_pending_sessions",
                       "Sessions on this gate with a scene entry still waiting to be forwarded (pending in the summary line).",
                       prometheus_text::MetricType::kGauge);
    writer.Sample({}, tlsSessionsWithPendingEntry.size());
}

void RegisterMetrics()
{
    if (!GlobalMetricsRegistry().Register("gate_scene_entry", &CollectMetrics))
    {
        LOG_ERROR << "[Metrics] collector gate_scene_entry is already registered";
    }
}
} // namespace gate_scene_entry
