// 真实Manager接口回归：仅basic Node本机身份和EventLoop，不启动服务/注册/Redis/Kafka。
// 通过既有MutableNodeInfo临时撤下可达地址，确定性复现幂等补签失败；不加生产故障hook。
// 断线重连宽限用例另在夹具的 loop_ 上起一对回环 TcpServer / TcpClient,只为拿真实的服务端侧连接
// (见 LoopbackDirectConnection);仍不启动 BattleClientEdge,直连断开由用例直接调 DetachDirectConnection 模拟。
// 观众帧编码一次的用例把一个不 Install 的 BattleClientEdge 借给管理器,只用它的出站分帧,在回环客户端侧收字节比对。
// 观战中继 / 广播的用例把出口换成捕获函数(SetSpectateFrameSink),逐条核对 Kafka 记录;结算回合由用例直接触发(DriveOneRound),不等定时器。
#include <gtest/gtest.h>

#include <atomic>
#include <chrono>
#include <cstdio>
#include <cstdlib>
#include <filesystem>
#include <functional>
#include <map>
#include <memory>
#include <optional>
#include <set>
#include <string>
#include <utility>
#include <vector>

#include "battle_minor_play_deadline.h"
#include "client/battle_client_edge.h"
#include "core/security/service_call_auth.h"
#include "data/table_battle_data_provider.h"
#include "logic/battle_room_manager.h"
#include "logic/battle_spectate_relay.h"
#include "system/battle_replay_recorder.h"
#include "muduo/net/Buffer.h"
#include "muduo/net/EventLoop.h"
#include "muduo/net/InetAddress.h"
#include "muduo/net/TcpClient.h"
#include "muduo/net/TcpConnection.h"
#include "muduo/net/TcpServer.h"
#include "metrics/prometheus_text.h"
#include "network/codec/codec.h"
#include "node/system/node/node.h"
#include "node/system/node/node_command_topic.h"
#include "node_config_manager.h"
#include "proto/common/base/message.pb.h"
#include "proto/common/base/node.pb.h"
#include "proto/contracts/kafka/gate_event.pb.h"
#include "proto/match/match_internal.pb.h"
#include "proto/match/match_service.pb.h"
#include "rpc/service_metadata/player_battle_service_metadata.h"
#include "table/proto/tip/common_error_tip.pb.h"
#include "table/proto/tip/match_error_tip.pb.h"
#include "time/system/time.h"

// 借空闲回环端口用(FindFreeLoopbackPort)。放在项目头之后:Windows 上 muduo 头已按正确顺序引入过 WinSock。
#ifdef _WIN32
#include <winsock2.h>
#include <ws2tcpip.h>
#else
#include <arpa/inet.h>
#include <netinet/in.h>
#include <sys/socket.h>
#include <unistd.h>
#endif

// 房间按生产合同只由 Match 的持久决定收尾(DestroyBattle 删不掉),这里直接走决定之后的收尾入口,不启动 match。
class BattleRoomManagerTestAccess {
public:
    static void RedactSupport(BattleStateS2C& state, uint64_t viewer) {
        BattleRoomManager::Instance().RedactStateForViewer(state, viewer);
    }
    // Match 回了 COMPLETE。房间不存在返回 false。调用之后房间已删(来源校验不过时保留)。
    static bool Complete(const uint64_t battleId) {
        auto& manager = BattleRoomManager::Instance();
        auto* room = manager.FindRoom(battleId);
        if (room == nullptr) return false;
        manager.OnSqlOutcomeComplete(*room);
        return true;
    }
    // Match 回了 ABORT。房间不存在时什么都不做。
    static void Abort(const uint64_t battleId) {
        auto& manager = BattleRoomManager::Instance();
        if (auto* room = manager.FindRoom(battleId); room != nullptr) manager.OnSqlOutcomeAbort(*room);
    }
    // 清掉全部房间与节点级定时器:管理器是进程级单例,房间(连同观众)不能漏到后面的用例,定时器不能挂在已析构的 loop 上。
    // 停机关掉的观战准入也复位(BeginRoomShutdown 只升不降,生产上进程随后退出)。只能在 loop 线程、loop 析构之前调用。
    static void EraseAllRooms() {
        auto& manager = BattleRoomManager::Instance();
        for (const auto battleId : manager.rooms.Ids()) manager.EraseRoom(battleId);
        manager.sqlOutcomeRooms.clear();
        manager.sqlOutcomeTimer.Cancel();
        manager.stuckRoomReportTimer.Cancel();
        manager.spectateChannelFrameAt.clear();
        manager.spectateKeepaliveTimer.Cancel();
        manager.spectateAdmissionClosed = false;
        manager.outcomeShutdownFlush = false;
        manager.sqlOutcomeRoute = nullptr;
        manager.sqlOutcomeSendsPerPump = BattleRoomManager::kSqlOutcomeSendsPerPump;
        manager.creationClock = nullptr;
        manager.providerClock = nullptr;
    }
    // 观战通道心跳的一拍,时刻由用例给(生产由每秒一拍的定时器传真实时刻)。
    static void PumpSpectateKeepalive(const std::chrono::steady_clock::time_point now, const uint64_t nowMs) {
        BattleRoomManager::Instance().PumpSpectateKeepalive(now, nowMs);
    }

    // ---- 终局提交(停机补提交用例)----
    using SqlOutcomeSend = BattleRoomManager::SqlOutcomeSend;
    // 换掉终局发送口(PickSqlOutcomeSend):route 返回空函数 = 此刻没有能发的 match 通道。nullptr = 复位成生产实现。
    static void RouteSqlOutcomes(std::function<SqlOutcomeSend()> route) {
        BattleRoomManager::Instance().sqlOutcomeRoute = std::move(route);
    }
    // 终局重放泵的一拍(生产由 sqlOutcomeTimer_ 每秒一拍)。
    static void PumpSqlOutcomes() { BattleRoomManager::Instance().PumpSqlOutcomes(); }
    // 跳过重放退避等待,让房间立即可在下一拍重发。
    static void MakeOutcomeDue(const uint64_t battleId) {
        if (auto* room = BattleRoomManager::Instance().FindRoom(battleId); room != nullptr) {
            room->nextOutcomeAttempt = {};
        }
    }
    // 一回合的三个时刻(BeginNextRound 定死);房间不存在全是 0。
    struct RoundTimes {
        uint64_t roundEndStartMs = 0;
        uint64_t actionWindowStartMs = 0;
        uint64_t actionDeadlineMs = 0;
        bool operator==(const RoundTimes&) const = default;
    };
    static RoundTimes RoundTimesOf(const uint64_t battleId) {
        const auto* room = BattleRoomManager::Instance().FindRoom(battleId);
        if (room == nullptr) return {};
        return {room->roundEndStartMs, room->actionWindowStartMs, room->actionDeadlineMs};
    }
    // 把三个时刻整体拨早,不等真实的 6 秒 / 25 秒;之后任何一次 ScheduleNextRound 按拨过的时刻安排。
    static void RewindRoundTimes(const uint64_t battleId, const uint64_t byMs) {
        if (auto* room = BattleRoomManager::Instance().FindRoom(battleId); room != nullptr) {
            room->roundEndStartMs -= byMs;
            room->actionWindowStartMs -= byMs;
            room->actionDeadlineMs -= byMs;
        }
    }
    // 结算一回合(生产由 roundTimer 触发)。
    static void ResolveRound(const uint64_t battleId) { BattleRoomManager::Instance().ResolveRound(battleId); }
    // 当前逻辑回合号;房间不存在返回 0。
    static uint32_t CurrentRoundOf(const uint64_t battleId) {
        const auto* room = BattleRoomManager::Instance().FindRoom(battleId);
        return room == nullptr ? 0 : room->engine.CurrentRoundIndex();
    }
    // 参战者直连断开的托管入口(生产由 DetachDirectConnection 调,用例不建真连接)。
    static void HostDisconnected(const uint64_t battleId, const uint64_t playerId) {
        auto& manager = BattleRoomManager::Instance();
        if (auto* room = manager.FindRoom(battleId); room != nullptr) manager.HostDisconnectedPlayer(*room, playerId);
    }
    // 引擎里这名参战者此刻是否托管;房间或人不存在返回 false。
    static bool IsAuto(const uint64_t battleId, const uint64_t playerId) {
        const auto* room = BattleRoomManager::Instance().FindRoom(battleId);
        if (room == nullptr) return false;
        const auto snapshot = room->engine.BuildStateSnapshot();
        for (const auto& actor : snapshot.actors()) {
            if (actor.actor_id() == playerId) return actor.is_auto();
        }
        return false;
    }
    // 整场期限到期(生产由 battleTimer 触发):强制判平,开始提交终局。
    static void ForceDeadline(const uint64_t battleId) { BattleRoomManager::Instance().OnBattleDeadline(battleId); }
    // 把每拍上限改小(生产恒为 kSqlOutcomeSendsPerPump),不用造几十间房就能测上限;EraseAllRooms 复位。
    static void LimitSqlOutcomeSendsPerPump(const std::size_t sends) {
        BattleRoomManager::Instance().sqlOutcomeSendsPerPump = sends;
    }
    struct OutcomeRetry {
        uint64_t attempts = 0;  // 已真正发出的次数
        bool inFlight = false;
        std::chrono::steady_clock::time_point nextAttempt{};
    };
    // 房间的终局重放状态;房间不存在返回空。
    static std::optional<OutcomeRetry> OutcomeRetryOf(const uint64_t battleId) {
        const auto* room = BattleRoomManager::Instance().FindRoom(battleId);
        if (room == nullptr) return std::nullopt;
        return OutcomeRetry{room->outcomeAttempt, room->outcomeInFlight, room->nextOutcomeAttempt};
    }

    // ---- 建房准入与操作墓碑(match 提前 ABORT 依赖的 battle 不变量)----
    // 换掉建房时钟(CreationNowMs:HandleCreateBattle 入口与插房前各读一次,HandleDestroyBattle 写墓碑期限读一次)。
    // nullptr = 复位成生产实现;EraseAllRooms 复位。
    static void SetCreationClock(std::function<uint64_t()> clock) {
        BattleRoomManager::Instance().creationClock = std::move(clock);
    }

    // ---- 按战斗表指纹选 provider(docs/design/config-table-hot-reload.md §8.4)----
    static constexpr std::chrono::minutes kTableProviderRetention = BattleRoomManager::kTableProviderRetention;
    // 建房时走的那一步:按请求带的指纹在现役与保留的 provider 里选,matched 是选中那一套的指纹。顺带回收过期的保留项。
    static std::shared_ptr<turnbattle::BattleDataProvider> ResolveProvider(const CreateBattleRequest& request, std::string& matched) {
        return BattleRoomManager::Instance().ResolveProviderForRequest(request, matched);
    }
    // 换掉保留期用的单调时钟,不等真实的 10 分钟。nullptr = 复位成 steady_clock;EraseAllRooms 复位。
    static void SetProviderClock(std::function<std::chrono::steady_clock::time_point()> clock) {
        BattleRoomManager::Instance().providerClock = std::move(clock);
    }
    // 管理器手上(现役或保留)还有没有这个指纹的 provider。房间自己拿着的不算。
    static bool HoldsProvider(const std::string& fingerprint) {
        return BattleRoomManager::Instance().providersByFingerprint.contains(fingerprint);
    }
    // 观战操作表回归辅助:驱动一次清理并观察操作表与截止索引规模。
    static void PruneSpectatorOperations(const uint64_t nowMs) {
        BattleRoomManager::Instance().PruneSpectatorOperations(nowMs);
    }
    static void EraseRoom(const uint64_t battleId) { BattleRoomManager::Instance().EraseRoom(battleId); }
    static bool HasSpectatorOperation(const uint64_t battleId, const uint64_t observerId, const std::string& opId) {
        return BattleRoomManager::Instance().spectatorOperations.contains(std::make_tuple(battleId, observerId, opId));
    }
    static void ClearSpectatorOperations() {
        auto& manager = BattleRoomManager::Instance();
        manager.spectatorOperations.clear();
        manager.spectatorDeadlines.clear();
    }

    // 把登记过的 provider 全部放掉(现役与保留的)。管理器是进程级单例,夹具 TearDown 调它,不把本用例的 provider 带给后面的用例;
    // 已建好的房间各自拿着自己的那一套,不受影响。
    static void ResetTableProviders() {
        auto& manager = BattleRoomManager::Instance();
        manager.providersByFingerprint.clear();
        manager.activeTableFingerprint.clear();
        manager.dataProvider.reset();
    }
};

namespace {
constexpr uint64_t kFirstPlayer = 59001;
constexpr uint64_t kSecondPlayer = 59002;
constexpr uint64_t kObserver = 59003;
// 填满观众席用的观众号段(与参战者 / kObserver 不重叠)。
constexpr uint64_t kFillerObserverBase = 59100;
// 观众席上限只认 BattleRoomManager 的公开常量,这里只收窄成循环与造号用的类型。
constexpr uint32_t kRoomObserverCap = static_cast<uint32_t>(BattleRoomManager::kMaxObserversPerRoom);
// 夹具默认的节点观众席配额:与 dev/test(battle_max_connections=0)装配后的值相同,远大于任何用例的观众数。
// 管理器是进程级单例,每个用例前后都复位到它,注入小配额的用例不会漏到后面的用例里。
constexpr size_t kFixtureObserverSeatQuota =
    BattleRoomManager::ObserverSeatQuotaFor(BattleClientEdge::kHardMaxConnections);
constexpr char kInstance[] = "a1094888-4208-482e-b187-a28a98ca2b54";
constexpr char kFirstOperation[] = "aa094888-4208-482e-b187-a28a98ca2b54";
constexpr char kSecondOperation[] = "bb094888-4208-482e-b187-a28a98ca2b54";
constexpr char kPlacement[] = "cc094888-4208-482e-b187-a28a98ca2b54";
// 中继 gate:两台的 node_id 对默认的 256 分区取模后落在不同分区。
constexpr uint32_t kRelayGate = 12;
constexpr uint32_t kOtherRelayGate = 300;
constexpr char kGateInstance[] = "relay-gate-instance";
constexpr char kOtherGateInstance[] = "other-relay-gate-instance";
constexpr char kDefaultRelayTopic[] = "gate-spectate_g1";
constexpr char kDefaultBroadcastTopic[] = "spectate-bcast_g1";
std::atomic<uint64_t> nextBattleId{590000};
// 夹具注入的终局签名密钥(MMORPG_MATCH_OUTCOME_SECRET_BATTLE):battle 用它签提交、验 match 的回复,用例用它签 match 的回复。
constexpr char kOutcomeSecret[] = "12345678901234567890123456789012";

// 终局发送口的替身(BattleRoomManagerTestAccess::RouteSqlOutcomes):sendable=false 模拟没有能发的 match 通道
// (PumpSqlOutcomes 挑不到通道),sendable=true 时收下请求与 done,由用例决定何时、以什么回复完成。
// picks 记 PumpSqlOutcomes 来挑通道的次数(有到期的局时每拍一次),sent 记真正发出的请求。
struct FakeMatchOutcomeRoute {
    struct Sent {
        match::CommitBattleOutcomeRequest request;
        GrpcDone<match::CommitBattleOutcomeResponse> done;
    };
    bool sendable = false;
    int picks = 0;
    std::vector<Sent> sent;
};

// 观战帧的 Kafka 消息体就是 SpectateFrameEvent(不套信封)。
contracts::kafka::SpectateFrameEvent ParseFrame(const battle_spectate_relay::FrameRecord& record) {
    contracts::kafka::SpectateFrameEvent frame;
    EXPECT_TRUE(frame.ParseFromString(record.payload));
    return frame;
}

// client_frame 必须能还原成客户端信封,信封里是 messageId 对应的 S2C。
template <typename S2C>
S2C ParseClientFrame(const contracts::kafka::SpectateFrameEvent& frame, const uint32_t messageId) {
    ::MessageContent envelope;
    EXPECT_TRUE(envelope.ParseFromString(frame.client_frame()));
    EXPECT_EQ(messageId, envelope.message_id());
    S2C message;
    EXPECT_TRUE(message.ParseFromString(envelope.serialized_message()));
    return message;
}

// 发给单台 gate 的中继帧:默认配置下的 topic / 分区 / key 与事件目标字段。
void ExpectRelayRecord(const battle_spectate_relay::FrameRecord& record, const uint64_t battleId,
                       const uint32_t gateNodeId, const std::string& gateInstanceId) {
    EXPECT_EQ(kDefaultRelayTopic, record.topic);
    EXPECT_EQ(static_cast<int32_t>(gateNodeId % 256), record.partition);
    EXPECT_EQ(std::to_string(battleId), record.key);
    const auto frame = ParseFrame(record);
    EXPECT_EQ(battleId, frame.battle_id());
    EXPECT_EQ(kInstance, frame.battle_instance_id());
    EXPECT_EQ(gateNodeId, frame.target_gate_id());
    EXPECT_EQ(gateInstanceId, frame.target_instance_id());
}

// 全服广播帧:默认配置下的 topic、按 battle_id 定的分区,两个目标字段留空。
void ExpectBroadcastRecord(const battle_spectate_relay::FrameRecord& record, const uint64_t battleId) {
    EXPECT_EQ(kDefaultBroadcastTopic, record.topic);
    EXPECT_EQ(static_cast<int32_t>(battleId % 16), record.partition);
    EXPECT_EQ(std::to_string(battleId), record.key);
    const auto frame = ParseFrame(record);
    EXPECT_EQ(battleId, frame.battle_id());
    EXPECT_EQ(kInstance, frame.battle_instance_id());
    EXPECT_EQ(0u, frame.target_gate_id());
    EXPECT_TRUE(frame.target_instance_id().empty());
}

// 第 index 个填充观众的观战操作号:合法 UUID 形状(小写十六进制、非全零),彼此不同,
// 也不与上面几个固定操作号相撞。
std::string FillerOperation(uint32_t index) {
    char buffer[40];
    std::snprintf(buffer, sizeof(buffer), "%08x-4208-482e-b187-a28a98ca2b54", 0x10000000u + index);
    return buffer;
}

// ---- 回环直连(断线重连宽限 / 观众帧编码一次用例)----
// 夹具的 loop_ 就在测试线程上、平时不跑。Attach / Detach 只要一条真实的服务端侧连接,
// 这里在 loop_ 上起一对回环 TcpServer / TcpClient,只在建连、收帧与拆除时限时驱动 loop()。

// 只作活性上限,不作判据(同 rpc_channel_loopback_test 的 kLiveness)。
constexpr double kLoopLivenessSec = 5.0;
// 驱动期间检查完成条件的间隔。Linux 版由 timerfd 按此间隔唤醒 poll;Windows 版 poll 固定 100ms 超时、
// 返回后才扫定时器(EventLoop.cc kPollTimeMs),空闲时实际检查粒度约 100ms,只影响用例耗时、不影响判据。
constexpr double kLoopPollIntervalSec = 0.005;

// 向 OS 借一个空闲回环端口(muduo 的 TcpServer 不暴露实际绑定端口,同 rpc_channel_loopback_test)。失败返回 0。
uint16_t FindFreeLoopbackPort() {
#ifdef _WIN32
    const SOCKET s = ::socket(AF_INET, SOCK_STREAM, IPPROTO_TCP);
    if (s == INVALID_SOCKET) return 0;
    int len = sizeof(sockaddr_in);
#else
    const int s = ::socket(AF_INET, SOCK_STREAM, IPPROTO_TCP);
    if (s < 0) return 0;
    socklen_t len = sizeof(sockaddr_in);
#endif
    sockaddr_in addr{};
    addr.sin_family = AF_INET;
    addr.sin_addr.s_addr = htonl(INADDR_LOOPBACK);
    addr.sin_port = 0;
    uint16_t port = 0;
    if (::bind(s, reinterpret_cast<sockaddr*>(&addr), sizeof(addr)) == 0
        && ::getsockname(s, reinterpret_cast<sockaddr*>(&addr), &len) == 0) {
        port = ntohs(addr.sin_port);
    }
#ifdef _WIN32
    ::closesocket(s);
#else
    ::close(s);
#endif
    return port;
}

// 在测试线程上驱动 loop,直到 done() 为真或活性上限到期,返回 done() 是否成立。条件满足后经两跳
// queueInLoop 再 quit(同 Node 关机,AGENTS.md §11.7):此前排进队列的 connectDestroyed 等按 FIFO 先跑完。
// 定时器回调与排队的两跳 functor 只捕获 loop 自身与 weak_ptr<状态>,返回前两只定时器都已取消;
// 活性上限与第一跳同轮触发时第二跳会留在队列里,本次驱动返回后状态已析构,它在下次驱动里 lock 失败即不 quit。
bool DriveLoopUntil(muduo::net::EventLoop& loop, std::function<bool()> done) {
    struct DriveState {
        std::function<bool()> done;
        bool quitting = false;
    };
    const auto state = std::make_shared<DriveState>();
    state->done = std::move(done);
    auto* const loopPtr = &loop;
    const auto checkTimer = loop.runEvery(kLoopPollIntervalSec, [loopPtr, weak = std::weak_ptr<DriveState>(state)] {
        const auto current = weak.lock();
        if (!current || current->quitting || !current->done()) return;
        current->quitting = true;
        loopPtr->queueInLoop([loopPtr, weak] {
            loopPtr->queueInLoop([loopPtr, weak] {
                if (weak.lock()) loopPtr->quit();
            });
        });
    });
    const auto livenessTimer = loop.runAfter(kLoopLivenessSec, [loopPtr] { loopPtr->quit(); });
    loop.loop();
    loop.cancel(checkTimer);
    loop.cancel(livenessTimer);
    return state->done();
}

// 一条真实的回环 TCP 连接,只为拿服务端侧连接喂给 AttachDirectConnection / DetachDirectConnection
// (二者只比对连接身份,Detach 不要求连接真的断开)。连接回调只捕获 weak_ptr<Probe>,本类只存服务端连接的
// weak(AGENTS.md §11.7)。ServerSide() 每次 lock() 出一个临时强引用,调用方不要长期持有:强引用会让
// 服务端 fd 不关,拆除时客户端等不到 EOF。
// 拆除:客户端 disconnect(半关写端)→ 服务端读到 EOF 关闭 → 客户端读到 EOF 关闭;两端都 DOWN 且
// connectDestroyed 排空后才析构 TcpClient / TcpServer —— 二者把裸 this 绑进连接的 close 回调,必须活到
// 连接关完;连接析构时也必须已是 kDisconnected(TcpConnection.cc:71)。
class LoopbackDirectConnection {
public:
    explicit LoopbackDirectConnection(muduo::net::EventLoop& loop) : loop(loop) {}
    ~LoopbackDirectConnection() { Close(); }
    LoopbackDirectConnection(const LoopbackDirectConnection&) = delete;
    LoopbackDirectConnection& operator=(const LoopbackDirectConnection&) = delete;

    // 建连并等两端都 UP;借不到端口或活性上限内没连上返回 false。
    bool Open(const std::string& name) {
        const uint16_t port = FindFreeLoopbackPort();
        if (port == 0) return false;
        server = std::make_unique<muduo::net::TcpServer>(
            &loop, muduo::net::InetAddress(port, /*loopbackOnly=*/true), name + "_server");
        server->setConnectionCallback([weak = std::weak_ptr<Probe>(this->probe)](const muduo::net::TcpConnectionPtr& conn) {
            const auto probe = weak.lock();
            if (!probe) return;
            if (conn->connected()) {
                probe->serverSide = conn;
                probe->serverUp = true;
            } else {
                probe->serverDown = true;
            }
        });
        server->start();
        client = std::make_unique<muduo::net::TcpClient>(
            &loop, muduo::net::InetAddress("127.0.0.1", port), name + "_client");
        client->setConnectionCallback([weak = std::weak_ptr<Probe>(this->probe)](const muduo::net::TcpConnectionPtr& conn) {
            const auto probe = weak.lock();
            if (!probe) return;
            if (conn->connected()) probe->clientUp = true;
            else probe->clientDown = true;
        });
        // 客户端侧按到达顺序收下全部字节,供用例比对服务端经直连写出的帧
        client->setMessageCallback([weak = std::weak_ptr<Probe>(this->probe)](const muduo::net::TcpConnectionPtr&,
                                                                          muduo::net::Buffer* buffer, muduo::Timestamp) {
            const auto probe = weak.lock();
            if (!probe) {
                buffer->retrieveAll();
                return;
            }
            probe->clientReceived.append(buffer->retrieveAllAsString());
        });
        client->connect();
        return DriveLoopUntil(loop, [probe = this->probe] { return probe->serverUp && probe->clientUp; });
    }

    muduo::net::TcpConnectionPtr ServerSide() const { return probe->serverSide.lock(); }
    // 客户端侧至今收到的全部字节。只在测试线程(即 loop_ 线程)读。
    const std::string& ClientReceived() const { return probe->clientReceived; }

private:
    struct Probe {
        std::weak_ptr<muduo::net::TcpConnection> serverSide;
        bool serverUp = false;
        bool serverDown = false;
        bool clientUp = false;
        bool clientDown = false;
        std::string clientReceived;
    };

    void Close() {
        if (!client && !server) return;
        if (client) client->disconnect();
        const bool closed = DriveLoopUntil(loop, [probe = this->probe] {
            return (!probe->serverUp || probe->serverDown) && (!probe->clientUp || probe->clientDown);
        });
        if (!closed) {
            // 活性上限内没关完:此时析构会让连接带着非 kDisconnected 状态析构(TcpConnection.cc:71),
            // 或让连接的 close 回调打到已析构的 TcpServer / TcpClient。宁可泄漏这对测试端点并报失败。
            ADD_FAILURE() << "loopback direct connection did not close within liveness bound";
            (void)client.release();
            (void)server.release();
            return;
        }
        client.reset();
        server.reset();
        // 再转一圈:TcpClient 析构排队的 Connector 收尾等 functor 在本用例内跑完
        (void)DriveLoopUntil(loop, [] { return true; });
    }

    muduo::net::EventLoop& loop;
    const std::shared_ptr<Probe> probe = std::make_shared<Probe>();
    std::unique_ptr<muduo::net::TcpServer> server;
    std::unique_ptr<muduo::net::TcpClient> client;
};

// 用例作用域内把直连面借给管理器,出作用域即收回。声明在直连面之后 = 先于它析构:用例中途失败提前返回时,
// TearDown 再销毁房间也不会经已析构的直连面写帧。
class ClientEdgeBinding {
public:
    explicit ClientEdgeBinding(BattleClientEdge& edge) { BattleRoomManager::Instance().SetClientEdge(&edge); }
    ~ClientEdgeBinding() { BattleRoomManager::Instance().SetClientEdge(nullptr); }
    ClientEdgeBinding(const ClientEdgeBinding&) = delete;
    ClientEdgeBinding& operator=(const ClientEdgeBinding&) = delete;
};

class ObserverFixtureEnvironment {
public:
    ObserverFixtureEnvironment(const char* name, const char* value) : name(name) {
        if (const auto* previous = std::getenv(name)) this->previous = previous;
        Put(value);
    }
    ~ObserverFixtureEnvironment() { Put(previous ? previous->c_str() : nullptr); }
private:
    void Put(const char* value) const {
#ifdef _WIN32
        (void)_putenv_s(name.c_str(), value ? value : "");
#else
        if (value) (void)setenv(name.c_str(), value, 1);
        else (void)unsetenv(name.c_str());
#endif
    }
    std::string name;
    std::optional<std::string> previous;
};

// 改动进程环境与密钥门的接口回归在独立子进程中建房，父进程不留下房间或定时器。
// threadsafe模式重新执行测试进程；退出码携带全部断言结果，OS退出负责回收该受控子进程资源。
void AssertInFreshOutcomeProcess(const std::function<void()>& check) {
    struct RestoreDeathStyle {
        std::string previous;
        ~RestoreDeathStyle() { GTEST_FLAG_SET(death_test_style, previous); }
    } restore{GTEST_FLAG_GET(death_test_style)};
    GTEST_FLAG_SET(death_test_style, "threadsafe");
    ASSERT_EXIT({ check(); std::_Exit(::testing::Test::HasFailure() ? 1 : 0); },
                ::testing::ExitedWithCode(0), "");
}

class BattleObserverContract : public testing::Test {
protected:
    void SetUp() override {
        savedGlobal = gNodeConfigManager;
        savedThread = tlsNodeConfigManager;
        ASSERT_EQ(nullptr, gNode);
        loop = std::make_unique<muduo::net::EventLoop>();
        const auto nonce = std::chrono::steady_clock::now().time_since_epoch().count();
        logDirectory = std::filesystem::temp_directory_path() / ("battle-observer-interface-" + std::to_string(nonce));
        ASSERT_TRUE(std::filesystem::create_directory(logDirectory));
        RecordProperty("log_directory", logDirectory.string());
        // 此构造器不执行Initialize，不加载网络客户端或生成的业务注册表。
        node = std::make_unique<Node>(loop.get(), (logDirectory / "node").string());
        auto& self = node->MutableNodeInfo();
        self.set_node_id(87);
        self.set_node_type(common::base::BattleNodeService);
        self.set_node_uuid(kInstance);
        self.mutable_endpoint()->set_ip("127.0.0.1");
        self.mutable_endpoint()->set_port(18087);
        originalNode = self;
        gNodeConfigManager.GetBaseDeployConfig().set_battle_token_secret("unit-observer-only-ticket-key-0123456789abcdef");
        gNodeConfigManager.GetBaseDeployConfig().clear_gate_token_secret();
        gNodeConfigManager.GetBaseDeployConfig().mutable_kafka()->clear_brokers();
        tlsNodeConfigManager = gNodeConfigManager;
        // 房间身份只依赖测试序列；日志目录nonce不参与任何业务断言或授权。
        battleId = nextBattleId.fetch_add(1, std::memory_order_relaxed);
        // TimeSystem没有可注入时钟。本接口测试不推进/等待时间，只在同一原件中
        // 固定一次真实准入时刻，验证失败补签、幂等与操作隔离；不声称覆盖时钟边界。
        // 例外只有建房准入与操作墓碑:那几条用例经 ReplayCreationClock 注入建房时钟(以本时刻为基准),钉住准入期限与墓碑保留期的边界。
        originalNowMs = TimeSystem::NowMillisecondsUTC();
        manager().SetRoomLifecycleHooks({});
        manager().SetClientEdge(nullptr);
        // 房间引擎的数据源由管理器注入(生产在 main.cpp 表加载后装),不注入则 Create() 一律 kInvalidTableData。
        // 用读全局表的生产实现:表没加载,空表足够开 PVP 1v1(没有技能 / 宠物 / 副本行要查)。
        manager().SetDataProvider(std::make_shared<turnbattle::TableBattleDataProvider>());
        manager().SetObserverSeatQuota(kFixtureObserverSeatQuota);
        manager().SetSpectateFrameSink([this](const battle_spectate_relay::FrameRecord& record) {
            spectateFrames.push_back(record);
            return spectateSinkAccepts;
        });
    }

    void TearDown() override {
        if (node) {
            // 夹具房间连同用例另建的房间一起清掉:管理器是进程级单例,漏掉的房间(连同观众)会带进后续用例,
            // 还会占用节点观众席配额
            BattleRoomManagerTestAccess::EraseAllRooms();
            manager().SetClientEdge(nullptr);
            node.reset(); // 既有Node两跳排空完成后才销毁EventLoop。
        }
        manager().SetObserverSeatQuota(kFixtureObserverSeatQuota);
        manager().SetSpectateFrameSink(nullptr);
        // SetDataProvider(nullptr) 不做任何事(空 provider 直接返回),放不掉已登记的那一套,这里直接清。
        BattleRoomManagerTestAccess::ResetTableProviders();
        loop.reset();
        gNodeConfigManager = savedGlobal;
        tlsNodeConfigManager = savedThread;
    }

    static BattleRoomManager& manager() { return BattleRoomManager::Instance(); }

    // 按夹具原件的放置操作发 DestroyBattle:房间还在时什么都不做,不存在时幂等并立操作墓碑。
    static void Destroy(const uint64_t battleId) {
        DestroyBattleRequest request;
        request.set_battle_id(battleId);
        request.set_placement_operation_id(kPlacement);
        request.set_target_instance_id(kInstance);
        manager().HandleDestroyBattle(request);
    }

    CreateBattleRequest OriginalCreation() const {
        CreateBattleRequest request;
        request.set_battle_id(battleId);
        request.set_outcome_protocol_version(1);
        request.set_match_mode(::match::MATCH_MODE_1V1);
        request.set_seed(1);
        request.set_created_at_ms(originalNowMs);
        request.set_deadline_ms(originalNowMs + 180000);
        request.set_placement_operation_id(kPlacement);
        request.set_target_instance_id(kInstance);
        request.set_required_physical_region(1);
        request.set_admit_before_ms(originalNowMs + 30000);
        // 夹具建的都是公开局:私密 / 未填可见性的房间会被 AddObserver 的第二道闸拒掉全部观众。
        // 要私密局的用例经 CreateExtraRoom 指定。
        request.set_spectate_visibility(::SPECTATE_VISIBILITY_PUBLIC);
        for (uint32_t side = 0; side < 2; ++side) {
            auto* player = request.add_players();
            player->set_player_id(side == 0 ? kFirstPlayer : kSecondPlayer);
            player->set_player_name("observer-interface-participant");
            player->set_team_index(side);
            player->set_level(1);
            player->set_max_health(1000);
            player->set_max_mana(100);
            player->mutable_base_attributes()->set_health(1000);
            player->mutable_base_attributes()->set_mana(100);
            player->mutable_base_attributes()->set_speed(12);
            auto* route = player->mutable_routing();
            route->set_session_id(side + 1);
            route->set_gate_node_id(1);
            route->set_gate_instance_id("interface-no-live-gate");
            route->set_scene_node_id(1);
            route->set_scene_instance_id("interface-no-live-scene");
            route->set_zone_id(1);
        }
        return request;
    }

    QueryBattleCreationResponse CreationState() const { return CreationStateOf(battleId); }

    // 按夹具原件的放置操作查任一 battle_id 的建房状态;instance 换成别的 UUID 模拟 match 问的是已被替换的旧实例。
    QueryBattleCreationResponse CreationStateOf(const uint64_t battleId, const std::string& instance = kInstance) const {
        QueryBattleCreationRequest query;
        query.set_battle_id(battleId);
        query.set_placement_operation_id(kPlacement);
        query.set_target_instance_id(instance);
        QueryBattleCreationResponse state;
        manager().HandleQueryBattleCreation(query, state);
        return state;
    }

    // 建房时钟改成按读取次序回放 readings(Unix 毫秒;读完之后一直回最后一个值),不等真实时间。
    // 读取次序跟着 manager 的实现走(见 BattleRoomManager::creationClock_ 的注释):HandleCreateBattle 入口一次、
    // 插房前复核一次,DestroyBattle 立墓碑一次;那几处之间多读一次建房时钟,按次序回放的用例要跟着改。
    // 只给一个值就是固定时钟;再调一次即换一段新的回放。
    // TearDown 经 EraseAllRooms 复位成生产时钟。
    static void ReplayCreationClock(std::vector<uint64_t> readings) {
        ASSERT_FALSE(readings.empty());
        BattleRoomManagerTestAccess::SetCreationClock(
            [readings = std::move(readings), next = std::make_shared<size_t>(0)] {
                const size_t index = *next < readings.size() ? *next : readings.size() - 1;
                ++*next;
                return readings[index];
            });
    }

    // 夹具房间按 1 点气血建:第一回合(DriveOneRound)就分出胜负,终局冻结、开始提交 match。
    void CreateDecidedOnFirstRound() { ASSERT_NO_FATAL_FAILURE(CreateDecidedOnFirstRound(battleId)); }
    // 同上,另建一间(battle_id 由用例给),TearDown 统一清掉。
    void CreateDecidedOnFirstRound(const uint64_t battleId) {
        auto creation = OriginalCreation();
        creation.set_battle_id(battleId);
        for (auto& player : *creation.mutable_players()) {
            player.set_max_health(1);
            player.mutable_base_attributes()->set_health(1);
        }
        CreateBattleResponse created;
        manager().HandleCreateBattle(creation, created);
        ASSERT_EQ(0u, created.error_message().id());
    }

    // 终局发送口换成 outcomeRoute_(TearDown 经 EraseAllRooms 复位成生产实现)。
    void RouteOutcomesToFake() {
        BattleRoomManagerTestAccess::RouteSqlOutcomes([this]() -> BattleRoomManagerTestAccess::SqlOutcomeSend {
            ++outcomeRoute.picks;
            if (!outcomeRoute.sendable) return {};
            return [this](const match::CommitBattleOutcomeRequest& request,
                          GrpcDone<match::CommitBattleOutcomeResponse> done) {
                outcomeRoute.sent.push_back({request, std::move(done)});
            };
        });
    }

    // 以 match 的签名回复完成第 index 次捕获的提交:与生产同一方法名、调用方与密钥,request_digest 绑定那次请求。
    void ReplyToOutcome(const size_t index, const match::BattleOutcomeDecision decision) {
        ASSERT_LT(index, outcomeRoute.sent.size());
        const auto request = outcomeRoute.sent[index].request;
        const auto done = outcomeRoute.sent[index].done;
        match::CommitBattleOutcomeResponse reply;
        reply.set_decision(decision);
        reply.set_request_digest(service_call_auth::Digest(request));
        ASSERT_TRUE(service_call_auth::Sign("/match.MatchInternal/CommitBattleOutcome/reply", reply, *reply.mutable_auth(),
                                            "match", kOutcomeSecret, TimeSystem::NowMillisecondsUTC()));
        done(GrpcCallOutcome{}, &reply);
    }

    // 第 index 次捕获的提交以传输失败收尾(match 副本滚动重启回 UNAVAILABLE),没有回复体。
    void FailOutcome(const size_t index) {
        ASSERT_LT(index, outcomeRoute.sent.size());
        const auto done = outcomeRoute.sent[index].done;
        GrpcCallOutcome unavailable;
        unavailable.code = kGrpcStatusUnavailable;
        unavailable.message = "unit: match replica restarting";
        done(unavailable, nullptr);
    }

    // 某局最近一次捕获的提交在 sent 里的下标;没有返回 sent.size()。
    size_t LatestOutcomeOf(const uint64_t battleId) const {
        for (size_t index = outcomeRoute.sent.size(); index > 0; --index) {
            if (outcomeRoute.sent[index - 1].request.battle_id() == battleId) return index - 1;
        }
        return outcomeRoute.sent.size();
    }

    void Create() {
        const auto request = OriginalCreation();
        CreateBattleResponse reply;
        manager().HandleCreateBattle(request, reply);
        ASSERT_EQ(0u, reply.error_message().id());
        QueryBattleCreationRequest query;
        query.set_battle_id(battleId);
        query.set_placement_operation_id(kPlacement);
        query.set_target_instance_id(kInstance);
        QueryBattleCreationResponse state;
        manager().HandleQueryBattleCreation(query, state);
        ASSERT_EQ(BATTLE_CREATION_PRESENT, state.state());
    }

    // 夹具房间之外另建一间(可见性由用例指定),TearDown 统一清掉。
    void CreateExtraRoom(const uint64_t battleId, const ::eSpectateVisibility visibility) {
        auto request = OriginalCreation();
        request.set_battle_id(battleId);
        request.set_spectate_visibility(visibility);
        CreateBattleResponse reply;
        manager().HandleCreateBattle(request, reply);
        ASSERT_EQ(0u, reply.error_message().id());
    }

    AddObserverRequest Original(const std::string& operation) const {
        AddObserverRequest request;
        request.set_battle_id(battleId);
        request.set_observer_player_id(kObserver);
        request.set_observer_name("公开观众名");
        request.set_spectator_operation_id(operation);
        request.set_target_instance_id(kInstance);
        request.set_admit_before_ms(originalNowMs + 30000);
        request.mutable_routing()->set_session_id(3);
        request.mutable_routing()->set_gate_node_id(1);
        request.mutable_routing()->set_gate_instance_id("interface-no-live-gate");
        request.mutable_routing()->set_zone_id(1);
        return request;
    }

    ObserverAdmissionState Query(const AddObserverRequest& original) {
        QueryObserverRequest query;
        query.set_battle_id(original.battle_id());
        query.set_observer_player_id(original.observer_player_id());
        query.set_spectator_operation_id(original.spectator_operation_id());
        query.set_target_instance_id(original.target_instance_id());
        QueryObserverResponse reply;
        manager().HandleQueryObserver(query, reply);
        return reply.state();
    }

    RemoveObserverResponse Remove(const AddObserverRequest& original) {
        RemoveObserverRequest request;
        request.set_battle_id(original.battle_id());
        request.set_observer_player_id(original.observer_player_id());
        request.set_spectator_operation_id(original.spectator_operation_id());
        request.set_target_instance_id(original.target_instance_id());
        request.set_admit_before_ms(original.admit_before_ms());
        RemoveObserverResponse reply;
        manager().HandleRemoveObserver(request, reply);
        return reply;
    }

    void AssertTicket(const AddObserverRequest& original) {
        IssueBattleTicketRequest request;
        request.set_battle_id(battleId);
        request.set_player_id(kObserver);
        request.set_target_instance_id(kInstance);
        request.set_spectator_operation_id(original.spectator_operation_id());
        IssueBattleTicketResponse reply;
        manager().HandleIssueBattleTicket(request, reply);
        ASSERT_EQ(0u, reply.error_message().id());
        BattleTicketPayload payload;
        ASSERT_TRUE(payload.ParseFromString(reply.assignment().token_payload()));
        EXPECT_EQ(original.spectator_operation_id(), payload.spectator_operation_id());
        EXPECT_EQ(kInstance, payload.battle_instance_id());
        EXPECT_FALSE(reply.assignment().token_signature().empty());
    }

    // 与 Original 相同,只换观众号;用于填满观众席。
    AddObserverRequest OriginalFor(uint64_t observerId, const std::string& operation) const {
        auto request = Original(operation);
        request.set_observer_player_id(observerId);
        return request;
    }

    // 与 OriginalFor 相同,再换房间;用于在 CreateExtraRoom 建的房间里登记。
    AddObserverRequest OriginalIn(uint64_t battleId, uint64_t observerId, const std::string& operation) const {
        auto request = OriginalFor(observerId, operation);
        request.set_battle_id(battleId);
        return request;
    }

    uint32_t AddError(const AddObserverRequest& original) {
        AddObserverResponse reply;
        manager().HandleAddObserver(original, reply);
        return reply.error_message().id();
    }

    uint32_t TicketError(const AddObserverRequest& original) {
        IssueBattleTicketRequest request;
        request.set_battle_id(original.battle_id());
        request.set_player_id(original.observer_player_id());
        request.set_target_instance_id(original.target_instance_id());
        request.set_spectator_operation_id(original.spectator_operation_id());
        IssueBattleTicketResponse reply;
        manager().HandleIssueBattleTicket(request, reply);
        return reply.error_message().id();
    }

    // 把观众席填满:第 index 名用 kFillerObserverBase + index 与 FillerOperation(index)。
    void FillRoom(std::vector<AddObserverRequest>& seated) {
        for (uint32_t index = 0; index < kRoomObserverCap; ++index) {
            seated.push_back(OriginalFor(kFillerObserverBase + index, FillerOperation(index)));
            ASSERT_EQ(0u, AddError(seated.back())) << "filler index=" << index;
        }
    }

    AttachRelayGateResponse Attach(const uint64_t battleId, const uint32_t gateNodeId, const std::string& gateInstanceId,
                                   const std::string& targetInstanceId = kInstance) {
        AttachRelayGateRequest request;
        request.set_battle_id(battleId);
        request.set_gate_node_id(gateNodeId);
        request.set_gate_instance_id(gateInstanceId);
        request.set_target_instance_id(targetInstanceId);
        AttachRelayGateResponse reply;
        manager().HandleAttachRelayGate(request, reply);
        return reply;
    }

    PromoteSpectateBroadcastResponse Promote(const uint64_t battleId, const std::string& targetInstanceId = kInstance) {
        PromoteSpectateBroadcastRequest request;
        request.set_battle_id(battleId);
        request.set_target_instance_id(targetInstanceId);
        PromoteSpectateBroadcastResponse reply;
        manager().HandlePromoteSpectateBroadcast(request, reply);
        return reply;
    }

    SetAutoBattleResponse SetAutoWithReply(const uint64_t battleId, const uint64_t playerId, const bool enabled) {
        SessionDetails session;
        session.set_player_id(playerId);
        SetAutoBattleRequest request;
        request.set_battle_id(battleId);
        request.set_enabled(enabled);
        SetAutoBattleResponse reply;
        manager().HandleSetAutoBattle(session, request, reply);
        return reply;
    }

    void SetAuto(const uint64_t battleId, const uint64_t playerId, const bool enabled) {
        const auto reply = SetAutoWithReply(battleId, playerId, enabled);
        ASSERT_EQ(0u, reply.error_message().id());
    }

    // 两人都开自动,直接结算一回合,不等定时器。
    // 夹具的 1000 气血几回合内打不死人(普攻基础伤害 10),房间保持 ONGOING。
    void DriveOneRound(const uint64_t battleId) {
        ASSERT_NO_FATAL_FAILURE(SetAuto(battleId, kSecondPlayer, true));
        ASSERT_NO_FATAL_FAILURE(SetAuto(battleId, kFirstPlayer, true));
        BattleRoomManagerTestAccess::ResolveRound(battleId);
    }

    uint32_t SubmitDefend(const uint64_t battleId, const uint64_t playerId) {
        SessionDetails session;
        session.set_player_id(playerId);
        SubmitBattleActionRequest request;
        request.set_battle_id(battleId);
        request.set_round_index(BattleRoomManagerTestAccess::CurrentRoundOf(battleId));
        request.mutable_action()->set_action_type(::BATTLE_ACTION_DEFEND);
        SubmitBattleActionResponse reply;
        manager().HandleSubmitBattleAction(session, request, reply);
        return reply.error_message().id();
    }

    BattleStateS2C StateSeenBy(const uint64_t battleId, const uint64_t playerId) {
        SessionDetails session;
        session.set_player_id(playerId);
        GetBattleStateRequest request;
        request.set_battle_id(battleId);
        BattleStateS2C state;
        manager().HandleGetBattleState(session, request, state);
        return state;
    }

    // 驱动 loop 直到打到第 roundIndex 回合,活性上限内没到返回 false。
    bool LoopUntilRound(const uint32_t roundIndex) {
        return DriveLoopUntil(*loop, [this, roundIndex] {
            return BattleRoomManagerTestAccess::CurrentRoundOf(battleId) == roundIndex;
        });
    }

    // 取走至今捕获的观战帧。
    std::vector<battle_spectate_relay::FrameRecord> TakeFrames() { return std::exchange(spectateFrames, {}); }

    ObserverFixtureEnvironment global{"GLOBAL_MATCH_ENABLED", "true"};
    ObserverFixtureEnvironment region{"PHYSICAL_REGION", "1"};
    // 建房要求终局签名密钥就绪;测密钥门的用例在自己的作用域里换值。
    ObserverFixtureEnvironment outcomeKey{"MMORPG_MATCH_OUTCOME_SECRET_BATTLE", kOutcomeSecret};
    NodeConfigManager savedGlobal;
    NodeConfigManager savedThread;
    std::unique_ptr<muduo::net::EventLoop> loop;
    std::unique_ptr<Node> node;
    NodeInfo originalNode;
    std::filesystem::path logDirectory;
    uint64_t battleId{0};
    uint64_t originalNowMs{0};
    // 观战帧出口捕获到的记录,以及出口对它们的回答(false = 模拟没进生产者队列)。
    std::vector<battle_spectate_relay::FrameRecord> spectateFrames;
    bool spectateSinkAccepts = true;
    // 停机补提交用例的终局发送口替身(RouteOutcomesToFake 装上才生效)。
    FakeMatchOutcomeRoute outcomeRoute;
};

TEST_F(BattleObserverContract, AssignmentFailureRemovesOriginalOperationAndNewOperationRecovers) {
    ASSERT_NO_FATAL_FAILURE(Create());
    const auto first = Original(kFirstOperation);
    AddObserverResponse added;
    manager().HandleAddObserver(first, added);
    ASSERT_EQ(0u, added.error_message().id());
    ASSERT_EQ(OBSERVER_ADMISSION_ACTIVE, Query(first));

    // 保持真实房间/实例/原Add不变，只让既有签票地址判定失败。
    node->MutableNodeInfo().clear_endpoint();
    node->MutableNodeInfo().clear_client_endpoint();
    AddObserverResponse failed;
    manager().HandleAddObserver(first, failed);
    node->MutableNodeInfo() = originalNode;
    ASSERT_EQ(static_cast<uint32_t>(::kServiceUnavailable), failed.error_message().id());
    EXPECT_EQ(OBSERVER_ADMISSION_ABSENT, Query(first));
    // 同 op、同请求的重放回首次拒绝码:签票地址已恢复也不重新判定(墓碑已封闭),match 拿到的结论与第一次相同。
    EXPECT_EQ(static_cast<uint32_t>(::kServiceUnavailable), AddError(first));
    EXPECT_EQ(OBSERVER_ADMISSION_ABSENT, Query(first));

    // 不靠Remove补偿掩盖Add失败分支；新op必须已经可以接管空槽并补签。
    const auto next = Original(kSecondOperation);
    AddObserverResponse recovered;
    manager().HandleAddObserver(next, recovered);
    ASSERT_EQ(0u, recovered.error_message().id());
    ASSERT_EQ(OBSERVER_ADMISSION_ACTIVE, Query(next));
    ASSERT_NO_FATAL_FAILURE(AssertTicket(next));
    EXPECT_TRUE(Remove(first).cancelled());
    EXPECT_EQ(OBSERVER_ADMISSION_ACTIVE, Query(next));
}

TEST_F(BattleObserverContract, CancelBeforeRoomAddAndLateOldRemoveCannotRemoveNewOperation) {
    const auto cancelled = Original(kFirstOperation);
    const auto proof = Remove(cancelled);
    ASSERT_TRUE(proof.cancelled());
    EXPECT_EQ(kFirstOperation, proof.spectator_operation_id());
    EXPECT_EQ(kInstance, proof.target_instance_id());
    ASSERT_NO_FATAL_FAILURE(Create());
    AddObserverResponse late;
    manager().HandleAddObserver(cancelled, late);
    EXPECT_EQ(static_cast<uint32_t>(::kInvalidParameter), late.error_message().id());
    EXPECT_EQ(OBSERVER_ADMISSION_ABSENT, Query(cancelled));

    const auto next = Original(kSecondOperation);
    AddObserverResponse added;
    manager().HandleAddObserver(next, added);
    ASSERT_EQ(0u, added.error_message().id());
    AddObserverResponse replay;
    manager().HandleAddObserver(next, replay);
    ASSERT_EQ(0u, replay.error_message().id());
    auto changed = next;
    changed.set_observer_name("改过的原件必须拒绝");
    AddObserverResponse rejected;
    manager().HandleAddObserver(changed, rejected);
    EXPECT_EQ(static_cast<uint32_t>(::kInvalidParameter), rejected.error_message().id());
    EXPECT_TRUE(Remove(cancelled).cancelled());
    EXPECT_EQ(OBSERVER_ADMISSION_ACTIVE, Query(next));
    ASSERT_NO_FATAL_FAILURE(AssertTicket(next));
}

// 观众席满回 match 段的专用码(battle→match 与 match→客户端共用),不再借用限流码;
// 已登记观众的同 op 原件重放先于满员判定,满员后照样成功;被拒的 op 是终态。
TEST_F(BattleObserverContract, FullRoomRejectsWithSpectateFullWhileSeatedReplaySucceeds) {
    ASSERT_NO_FATAL_FAILURE(Create());
    std::vector<AddObserverRequest> seated;
    ASSERT_NO_FATAL_FAILURE(FillRoom(seated));

    const auto overflow = OriginalFor(kFillerObserverBase + kRoomObserverCap, FillerOperation(kRoomObserverCap));
    const auto rejected = AddError(overflow);
    EXPECT_EQ(static_cast<uint32_t>(::kMatchSpectateFull), rejected);
    EXPECT_NE(static_cast<uint32_t>(::kRateLimitExceeded), rejected);
    EXPECT_EQ(OBSERVER_ADMISSION_ABSENT, Query(overflow));

    EXPECT_EQ(0u, AddError(seated.front()));
    EXPECT_EQ(OBSERVER_ADMISSION_ACTIVE, Query(seated.front()));
    EXPECT_EQ(0u, AddError(seated.back()));
    EXPECT_EQ(OBSERVER_ADMISSION_ACTIVE, Query(seated.back()));

    // 拒绝即终态:同 op 重放不会重新判定成准入,回首次拒绝码(前台与后台恢复并发发同一个 op 时结论一致),
    // Remove 拿得到 cancelled 证明
    EXPECT_EQ(static_cast<uint32_t>(::kMatchSpectateFull), AddError(overflow));
    EXPECT_TRUE(Remove(overflow).cancelled());
    EXPECT_EQ(OBSERVER_ADMISSION_ABSENT, Query(overflow));
}

namespace {
// BattleRoomManager::CollectMetrics 此刻输出里一条样本的值,没有这一条返回 UINT64_MAX。样本行在行首,
// # HELP 行里也出现无标签的族名,所以按 "\n族名 " 找。
uint64_t BattleMetricSample(const std::string& series) {
    prometheus_text::Writer writer;
    BattleRoomManager::Instance().CollectMetrics(writer);
    EXPECT_EQ(writer.DroppedSamples(), 0u);
    const std::string& text = writer.Text();
    const auto at = text.find("\n" + series + " ");
    return at == std::string::npos ? UINT64_MAX : std::stoull(text.substr(at + series.size() + 2));
}
} // namespace

// 房间与事件计数的导出(2026-11-27 起,原来只有日志):每一族、每个标签取值都以当前值导出,没发生过的为 0;
// 房间数与滞留房间数在抓取时从房间表现数。告警读 battle_sql_outcome_stuck_rooms(deploy/k8s/battle-settlement-alerts.yaml)。
TEST_F(BattleObserverContract, RoomAndEventCountersAreExportedAsMetrics) {
    ASSERT_NO_FATAL_FAILURE(Create());
    EXPECT_EQ(BattleMetricSample("battle_rooms"), BattleRoomManager::Instance().RoomCount());
    EXPECT_EQ(BattleMetricSample("battle_sql_outcome_stuck_rooms"), 0u) << "刚建的房间没有滞留的终局";
    for (const std::string series : {
             std::string("battle_frames_dropped_no_direct_total"),
             std::string("battle_table_fingerprint_mismatches_total{result=\"rejected\"}"),
             std::string("battle_table_fingerprint_mismatches_total{result=\"continued\"}"),
             std::string("battle_observer_seats_reclaimed_total{cause=\"connect_timeout\"}"),
             std::string("battle_observer_seats_reclaimed_total{cause=\"reconnect_timeout\"}"),
             std::string("battle_spectate_frames_not_sent_total"),
             std::string("battle_settlement_source_failures_total{kind=\"invalid\"}"),
             std::string("battle_settlement_source_failures_total{kind=\"missing\"}"),
             std::string("battle_settlement_source_failures_total{kind=\"member_mismatch\"}"),
         }) {
        EXPECT_NE(BattleMetricSample(series), UINT64_MAX) << series;
    }
    // 密钥就绪与否由环境变量现判:只取 0 / 1,用例环境里配没配都合法。
    const uint64_t keyReady = BattleMetricSample("battle_sql_outcome_signing_key_ready");
    EXPECT_TRUE(keyReady == 0 || keyReady == 1) << keyReady;
}

// 一回合三段(docs/planning/battle-round-flow-and-auto-command-v1.md):战斗 = 真正出手次数 × 1.5 秒,回合结束 3 秒,收集指令 25 秒。
// 三个时刻在结算时定死,开关自动不改它们。
TEST_F(BattleObserverContract, RoundTimesAreFixedWhenTheRoundResolves) {
    ASSERT_NO_FATAL_FAILURE(Create());
    const auto opening = BattleRoomManagerTestAccess::RoundTimesOf(battleId);
    EXPECT_EQ(opening.actionWindowStartMs, opening.roundEndStartMs) << "第 1 回合前没有战斗,直接收集指令";
    EXPECT_EQ(opening.actionDeadlineMs - opening.actionWindowStartMs, turnbattle::kActionTimeoutMs);

    const uint64_t beforeMs = TimeSystem::NowMillisecondsUTC();
    ASSERT_NO_FATAL_FAILURE(DriveOneRound(battleId));
    const uint64_t afterMs = TimeSystem::NowMillisecondsUTC();
    const auto times = BattleRoomManagerTestAccess::RoundTimesOf(battleId);
    EXPECT_GE(times.roundEndStartMs, beforeMs + 2 * turnbattle::kFightMsPerAct) << "两人各出手一次";
    EXPECT_LE(times.roundEndStartMs, afterMs + 2 * turnbattle::kFightMsPerAct);
    EXPECT_EQ(times.actionWindowStartMs - times.roundEndStartMs, turnbattle::kRoundEndMs);
    EXPECT_EQ(times.actionDeadlineMs - times.actionWindowStartMs, turnbattle::kActionTimeoutMs);

    for (const bool enabled : {false, true, false}) {
        const auto reply = SetAutoWithReply(battleId, kFirstPlayer, enabled);
        ASSERT_EQ(0u, reply.error_message().id());
        EXPECT_EQ(times, BattleRoomManagerTestAccess::RoundTimesOf(battleId));
        EXPECT_EQ(reply.action_window_start_ms(), times.actionWindowStartMs);
        EXPECT_EQ(reply.action_deadline_ms(), times.actionDeadlineMs);
    }
    const auto state = StateSeenBy(battleId, kFirstPlayer);
    EXPECT_EQ(state.round_end_start_ms(), times.roundEndStartMs);
    EXPECT_EQ(state.action_window_start_ms(), times.actionWindowStartMs);
    EXPECT_EQ(state.action_deadline_ms(), times.actionDeadlineMs);
    EXPECT_GE(state.server_time_ms(), afterMs);
}

// 定时只有一条规则:指令齐了就开打,但不早于收集阶段开始;没齐就等到截止。
TEST_F(BattleObserverContract, FightStartsOnceAllCommandsAreInButNeverBeforeCollecting) {
    ASSERT_NO_FATAL_FAILURE(Create());
    ASSERT_EQ(0u, SubmitDefend(battleId, kFirstPlayer));
    ASSERT_EQ(0u, SubmitDefend(battleId, kSecondPlayer));
    EXPECT_EQ(1u, BattleRoomManagerTestAccess::CurrentRoundOf(battleId)) << "经定时器开打,不在请求里结算";
    ASSERT_TRUE(LoopUntilRound(2)) << "收集阶段里指令齐了,不等 25 秒";

    // 第 1 回合还在演(两次防御共 3 秒)就交第 2 回合的指令:照收,但不提前开打
    ASSERT_EQ(0u, SubmitDefend(battleId, kFirstPlayer));
    ASSERT_EQ(0u, SubmitDefend(battleId, kSecondPlayer));
    const auto checkAt = std::chrono::steady_clock::now() + std::chrono::milliseconds(300);
    ASSERT_TRUE(DriveLoopUntil(*loop, [checkAt] { return std::chrono::steady_clock::now() >= checkAt; }));
    EXPECT_EQ(2u, BattleRoomManagerTestAccess::CurrentRoundOf(battleId));

    BattleRoomManagerTestAccess::RewindRoundTimes(battleId, 2 * turnbattle::kFightMsPerAct + turnbattle::kRoundEndMs);
    ASSERT_NO_FATAL_FAILURE(SetAuto(battleId, kFirstPlayer, true));
    ASSERT_TRUE(LoopUntilRound(3)) << "到了收集阶段,早交的指令生效";

    // 第二人一直不交:等到截止,按超时出手
    BattleRoomManagerTestAccess::RewindRoundTimes(
        battleId, 2 * turnbattle::kFightMsPerAct + turnbattle::kRoundEndMs + turnbattle::kActionTimeoutMs);
    ASSERT_NO_FATAL_FAILURE(SetAuto(battleId, kFirstPlayer, true));
    ASSERT_TRUE(LoopUntilRound(4));
}

// 一开局就没人要下指令(全是离线托管):先停 3 秒,免得刚建好房就打完。
TEST_F(BattleObserverContract, AllHostedRoomPausesBeforeTheFirstFight) {
    auto creation = OriginalCreation();
    for (auto& player : *creation.mutable_players()) player.set_offline_hosted(true);
    CreateBattleResponse created;
    manager().HandleCreateBattle(creation, created);
    ASSERT_EQ(0u, created.error_message().id());
    const auto times = BattleRoomManagerTestAccess::RoundTimesOf(battleId);
    EXPECT_EQ(times.actionWindowStartMs - times.roundEndStartMs, turnbattle::kRoundEndMs);
}

// 点自动把当前指令存在服务器上,只告诉本人:对手与观众看到的状态里都没有(看得到就等于知道他下一手)。取消即删。
TEST_F(BattleObserverContract, SavedAutoCommandIsVisibleToItsOwnerOnly) {
    ASSERT_NO_FATAL_FAILURE(Create());
    const auto observer = Original(kFirstOperation);
    ASSERT_EQ(0u, AddError(observer));
    ASSERT_EQ(0u, SubmitDefend(battleId, kFirstPlayer));
    const auto enabled = SetAutoWithReply(battleId, kFirstPlayer, true);
    ASSERT_EQ(1, enabled.auto_commands_size());
    EXPECT_EQ(::BATTLE_ACTION_DEFEND, enabled.auto_commands(0).action().action_type());

    EXPECT_EQ(1, StateSeenBy(battleId, kFirstPlayer).self_auto_commands_size()) << "断线重连补拉也带";
    EXPECT_EQ(0, StateSeenBy(battleId, kSecondPlayer).self_auto_commands_size());
    EXPECT_EQ(0, StateSeenBy(battleId, kObserver).self_auto_commands_size());

    EXPECT_EQ(0, SetAutoWithReply(battleId, kFirstPlayer, false).auto_commands_size());
    EXPECT_EQ(0, StateSeenBy(battleId, kFirstPlayer).self_auto_commands_size());
}

// 开战时离线托管的人没有大厅连接,gate 路由为空照样建房、开局即自动;别人缺 gate 路由、谁缺 scene 路由都整局拒绝。
TEST_F(BattleObserverContract, OnlyAnOfflineHostedPlayerMayLackAGateRoute) {
    auto creation = OriginalCreation();
    auto* routing = creation.mutable_players(0)->mutable_routing();
    routing->clear_session_id();
    routing->clear_gate_node_id();
    routing->clear_gate_instance_id();
    const auto create = [&] {
        CreateBattleResponse response;
        manager().HandleCreateBattle(creation, response);
        return response.error_message().id();
    };
    EXPECT_EQ(static_cast<uint32_t>(::kInvalidParameter), create()) << "不是托管的人必须有 gate 路由";

    creation.mutable_players(0)->set_offline_hosted(true);
    const std::string sceneInstance = routing->scene_instance_id();
    routing->clear_scene_instance_id();
    EXPECT_EQ(static_cast<uint32_t>(::kInvalidParameter), create()) << "托管的人也要靠 scene 路由收确认与解冻";

    routing->set_scene_instance_id(sceneInstance);
    ASSERT_EQ(0u, create());
    EXPECT_TRUE(BattleRoomManagerTestAccess::IsAuto(battleId, kFirstPlayer));
    EXPECT_FALSE(BattleRoomManagerTestAccess::IsAuto(battleId, kSecondPlayer));
}

// 中途断线转托管:本场放行托管(match 盖了月卡到期时刻)且未到期,直连断开就替他开自动;
// 由此指令齐了就开打,不再等 25 秒。到期 / 没盖章的人不托管。
TEST_F(BattleObserverContract, DisconnectedPlayerWithAfkPassSwitchesToAuto) {
    const uint64_t nowMs = static_cast<uint64_t>(std::chrono::duration_cast<std::chrono::milliseconds>(
        std::chrono::system_clock::now().time_since_epoch()).count());
    auto creation = OriginalCreation();
    creation.mutable_players(0)->set_afk_hosting_until_ms(nowMs + 3600000);
    creation.mutable_players(1)->set_afk_hosting_until_ms(nowMs - 1000);
    CreateBattleResponse created;
    manager().HandleCreateBattle(creation, created);
    ASSERT_EQ(0u, created.error_message().id());

    BattleRoomManagerTestAccess::HostDisconnected(battleId, kSecondPlayer);
    EXPECT_FALSE(BattleRoomManagerTestAccess::IsAuto(battleId, kSecondPlayer)) << "月卡已到期:不托管";

    ASSERT_NO_FATAL_FAILURE(SetAuto(battleId, kSecondPlayer, true)); // 另一人自己开了自动,房间只差断线的这位
    ASSERT_EQ(0u, SubmitDefend(battleId, kFirstPlayer)); // 他手动打了一回合,没点自动
    ASSERT_TRUE(LoopUntilRound(2));
    BattleRoomManagerTestAccess::RewindRoundTimes(battleId, 2 * turnbattle::kFightMsPerAct + turnbattle::kRoundEndMs);

    BattleRoomManagerTestAccess::HostDisconnected(battleId, kFirstPlayer);
    EXPECT_TRUE(BattleRoomManagerTestAccess::IsAuto(battleId, kFirstPlayer)) << "月卡有效:断线即托管";
    EXPECT_EQ(0, StateSeenBy(battleId, kFirstPlayer).self_auto_commands_size()) << "掉线托管不替他保存指令";
    EXPECT_EQ(2u, BattleRoomManagerTestAccess::CurrentRoundOf(battleId)) << "不在断连回调里结算";
    EXPECT_TRUE(LoopUntilRound(3)) << "指令齐了就开打";
}

// 登记后一直没建直连的席位:连接宽限内保持 ACTIVE(补签不延长宽限),宽限后被回收为 ABSENT;
// 回收封闭原 op(同 op 不复活),新 op 可以重新准入。时刻由回收入口显式传入,不等真实 30s。
TEST_F(BattleObserverContract, NeverConnectedSeatReclaimedAfterConnectGraceWithoutRevival) {
    ASSERT_NO_FATAL_FAILURE(Create());
    const std::string reclaimedSeries = "battle_observer_seats_reclaimed_total{cause=\"connect_timeout\"}";
    const uint64_t reclaimedBefore = BattleMetricSample(reclaimedSeries);
    ASSERT_NE(reclaimedBefore, UINT64_MAX);
    const auto first = Original(kFirstOperation);
    const auto before = std::chrono::steady_clock::now();
    ASSERT_EQ(0u, AddError(first));
    const auto after = std::chrono::steady_clock::now();
    ASSERT_EQ(OBSERVER_ADMISSION_ACTIVE, Query(first));

    // 期限落在 [before, after] + 宽限 之内:早于 before + 宽限 的时刻一律不回收
    manager().ReclaimExpiredObserverSeats(
        battleId, before + BattleRoomManager::kObserverConnectGrace - std::chrono::milliseconds(1));
    EXPECT_EQ(OBSERVER_ADMISSION_ACTIVE, Query(first));
    // 补签成功但不续期:下面仍按登记时的期限回收
    ASSERT_NO_FATAL_FAILURE(AssertTicket(first));

    manager().ReclaimExpiredObserverSeats(battleId, after + BattleRoomManager::kObserverConnectGrace);
    EXPECT_EQ(OBSERVER_ADMISSION_ABSENT, Query(first));
    EXPECT_EQ(static_cast<uint32_t>(::kInvalidParameter), TicketError(first));
    EXPECT_EQ(BattleMetricSample(reclaimedSeries), reclaimedBefore + 1) << "回收按 cause 计数并导出";

    // 墓碑已封闭(原准入截止未过)或已删(截止已过,由时间校验挡住),同 op 都回 kInvalidParameter
    EXPECT_EQ(static_cast<uint32_t>(::kInvalidParameter), AddError(first));
    EXPECT_EQ(OBSERVER_ADMISSION_ABSENT, Query(first));
    EXPECT_TRUE(Remove(first).cancelled());

    const auto next = Original(kSecondOperation);
    ASSERT_EQ(0u, AddError(next));
    EXPECT_EQ(OBSERVER_ADMISSION_ACTIVE, Query(next));
    ASSERT_NO_FATAL_FAILURE(AssertTicket(next));
}

// 满员时被拒的第 21 名,在占座者到期回收后换新 op 即可进入;它原来被拒的 op 仍是终态。
TEST_F(BattleObserverContract, ReclaimedSeatsAdmitTheTwentyFirstObserver) {
    ASSERT_NO_FATAL_FAILURE(Create());
    std::vector<AddObserverRequest> seated;
    ASSERT_NO_FATAL_FAILURE(FillRoom(seated));
    const auto filled = std::chrono::steady_clock::now();

    const auto waiting = OriginalFor(kFillerObserverBase + kRoomObserverCap, FillerOperation(kRoomObserverCap));
    ASSERT_EQ(static_cast<uint32_t>(::kMatchSpectateFull), AddError(waiting));

    manager().ReclaimExpiredObserverSeats(battleId, filled + BattleRoomManager::kObserverConnectGrace);
    for (const auto& request : seated) {
        EXPECT_EQ(OBSERVER_ADMISSION_ABSENT, Query(request)) << "observer=" << request.observer_player_id();
    }

    // 腾出席位后,原 op 仍回首次拒绝码(拒绝即终态),换新 op 才能进
    EXPECT_EQ(static_cast<uint32_t>(::kMatchSpectateFull), AddError(waiting));
    const auto retry = OriginalFor(kFillerObserverBase + kRoomObserverCap, FillerOperation(kRoomObserverCap + 1));
    ASSERT_EQ(0u, AddError(retry));
    EXPECT_EQ(OBSERVER_ADMISSION_ACTIVE, Query(retry));
}

// 挂上直连即停止连接宽限;直连断开后开始重连宽限,期内保持 ACTIVE(补签不续期),期满被回收,
// 回收后旧票重连握手、补签、同 op Add 都不能复活。断开用 DetachDirectConnection 模拟直连面的
// 断开回调(它只比对连接身份),回收时刻由回收入口显式传入。
TEST_F(BattleObserverContract, DirectConnectionStopsSeatClockAndDetachStartsReconnectGrace) {
    ASSERT_NO_FATAL_FAILURE(Create());
    const auto first = Original(kFirstOperation);
    ASSERT_EQ(0u, AddError(first));
    const auto admitted = std::chrono::steady_clock::now();

    LoopbackDirectConnection direct(*loop);
    ASSERT_TRUE(direct.Open("observer_direct"));
    uint32_t gateSessionId = 0;
    ASSERT_TRUE(manager().AttachDirectConnection(battleId, kObserver, ::BATTLE_TICKET_ROLE_OBSERVER,
                                                 direct.ServerSide(), &gateSessionId, kFirstOperation));
    EXPECT_EQ(first.routing().session_id(), gateSessionId);

    // 挂上直连即停表:远超连接宽限也不回收
    manager().ReclaimExpiredObserverSeats(
        battleId, admitted + BattleRoomManager::kObserverConnectGrace + std::chrono::hours(1));
    EXPECT_EQ(OBSERVER_ADMISSION_ACTIVE, Query(first));

    const auto beforeDetach = std::chrono::steady_clock::now();
    manager().DetachDirectConnection(battleId, kObserver, direct.ServerSide());
    const auto afterDetach = std::chrono::steady_clock::now();

    // 期限落在 [beforeDetach, afterDetach] + 重连宽限之内:早于 beforeDetach + 宽限 的时刻一律不回收
    manager().ReclaimExpiredObserverSeats(
        battleId, beforeDetach + BattleRoomManager::kObserverReconnectGrace - std::chrono::milliseconds(1));
    EXPECT_EQ(OBSERVER_ADMISSION_ACTIVE, Query(first));
    ASSERT_NO_FATAL_FAILURE(AssertTicket(first));

    manager().ReclaimExpiredObserverSeats(battleId, afterDetach + BattleRoomManager::kObserverReconnectGrace);
    EXPECT_EQ(OBSERVER_ADMISSION_ABSENT, Query(first));
    EXPECT_FALSE(manager().AttachDirectConnection(battleId, kObserver, ::BATTLE_TICKET_ROLE_OBSERVER,
                                                  direct.ServerSide(), nullptr, kFirstOperation));
    EXPECT_EQ(static_cast<uint32_t>(::kInvalidParameter), TicketError(first));
    EXPECT_EQ(static_cast<uint32_t>(::kInvalidParameter), AddError(first));
    EXPECT_EQ(OBSERVER_ADMISSION_ABSENT, Query(first));
}

// 断线后在重连宽限内换一条新直连挂上即停表;旧连接晚到的断开回调按身份比对什么都不摘,
// 也不会重新开始计时。远超两段宽限的时刻回收,席位仍在。
TEST_F(BattleObserverContract, ReconnectWithinGraceKeepsSeatAndStaleDetachIsIgnored) {
    ASSERT_NO_FATAL_FAILURE(Create());
    const auto first = Original(kFirstOperation);
    ASSERT_EQ(0u, AddError(first));

    LoopbackDirectConnection previous(*loop);
    LoopbackDirectConnection current(*loop);
    ASSERT_TRUE(previous.Open("observer_previous"));
    ASSERT_TRUE(current.Open("observer_current"));

    ASSERT_TRUE(manager().AttachDirectConnection(battleId, kObserver, ::BATTLE_TICKET_ROLE_OBSERVER,
                                                 previous.ServerSide(), nullptr, kFirstOperation));
    manager().DetachDirectConnection(battleId, kObserver, previous.ServerSide());
    ASSERT_TRUE(manager().AttachDirectConnection(battleId, kObserver, ::BATTLE_TICKET_ROLE_OBSERVER,
                                                 current.ServerSide(), nullptr, kFirstOperation));
    manager().DetachDirectConnection(battleId, kObserver, previous.ServerSide());
    EXPECT_TRUE(manager().OwnsDirectConnection(battleId, kObserver, ::BATTLE_TICKET_ROLE_OBSERVER,
                                               current.ServerSide(), kFirstOperation));

    const auto reattached = std::chrono::steady_clock::now();
    manager().ReclaimExpiredObserverSeats(
        battleId, reattached + BattleRoomManager::kObserverConnectGrace + BattleRoomManager::kObserverReconnectGrace);
    EXPECT_EQ(OBSERVER_ADMISSION_ACTIVE, Query(first));
    ASSERT_NO_FATAL_FAILURE(AssertTicket(first));
}

// 可见性第二道闸(battle-spectate-tiered-fanout.md §10 第 6 条):私密局与未填可见性的局(默认拒绝)一律回
// kInvalidParameter —— 房间还在,不能回 kEntityIsNull(match 会懒剔除观战索引),也不是满员。拒绝封闭原 op:
// 名单里没有这名观众、补签被拒,同 op 迟到的 Add 不会翻成准入,Remove 拿得到取消证明。
TEST_F(BattleObserverContract, NonPublicBattleRejectsObserverAsTerminalInvalidParameter) {
    const std::vector<std::pair<::eSpectateVisibility, const char*>> cases{
        {::SPECTATE_VISIBILITY_PRIVATE, kFirstOperation},
        {::SPECTATE_VISIBILITY_UNSPECIFIED, kSecondOperation}};
    for (const auto& [visibility, operation] : cases) {
        SCOPED_TRACE(::eSpectateVisibility_Name(visibility));
        const auto battleId = nextBattleId.fetch_add(1, std::memory_order_relaxed);
        ASSERT_NO_FATAL_FAILURE(CreateExtraRoom(battleId, visibility));
        const auto original = OriginalIn(battleId, kObserver, operation);

        const auto rejected = AddError(original);
        EXPECT_EQ(static_cast<uint32_t>(::kInvalidParameter), rejected);
        EXPECT_NE(static_cast<uint32_t>(::kEntityIsNull), rejected);
        EXPECT_EQ(OBSERVER_ADMISSION_ABSENT, Query(original));
        EXPECT_EQ(static_cast<uint32_t>(::kInvalidParameter), TicketError(original));

        EXPECT_EQ(static_cast<uint32_t>(::kInvalidParameter), AddError(original));
        EXPECT_EQ(OBSERVER_ADMISSION_ABSENT, Query(original));
        EXPECT_TRUE(Remove(original).cancelled());
        EXPECT_EQ(OBSERVER_ADMISSION_ABSENT, Query(original));
    }
}

// 节点观众席配额按全部房间的名单人数之和计(含还没建直连的观众):两个房间都远没满(单房间上限 20),
// 跨房间凑满注入的配额后,下一名回与单房间满员同一个码;已登记观众的同 op 重放先于配额判定,照常成功。
// 任一房间回收一席后换新 op 即可进入,被拒的 op 仍是终态。配额由用例直接注入,不依赖装配时的连接上限。
TEST_F(BattleObserverContract, NodeObserverQuotaSpansRoomsAndReopensAfterReclaim) {
    constexpr size_t kInjectedQuota = 3;
    ASSERT_NO_FATAL_FAILURE(Create());
    const auto otherBattle = nextBattleId.fetch_add(1, std::memory_order_relaxed);
    ASSERT_NO_FATAL_FAILURE(CreateExtraRoom(otherBattle, ::SPECTATE_VISIBILITY_PUBLIC));
    manager().SetObserverSeatQuota(kInjectedQuota);

    const auto first = OriginalFor(kFillerObserverBase, FillerOperation(0));
    const auto second = OriginalFor(kFillerObserverBase + 1, FillerOperation(1));
    ASSERT_EQ(0u, AddError(first));
    ASSERT_EQ(0u, AddError(second));
    const auto elsewhere = OriginalIn(otherBattle, kFillerObserverBase + 2, FillerOperation(2));
    ASSERT_EQ(0u, AddError(elsewhere));
    const auto elsewhereAdmitted = std::chrono::steady_clock::now();

    const auto fourth = OriginalFor(kFillerObserverBase + 3, FillerOperation(3));
    const auto rejected = AddError(fourth);
    EXPECT_EQ(static_cast<uint32_t>(::kMatchSpectateFull), rejected);
    EXPECT_NE(static_cast<uint32_t>(::kRateLimitExceeded), rejected);
    EXPECT_EQ(OBSERVER_ADMISSION_ABSENT, Query(fourth));
    EXPECT_EQ(0u, AddError(first));
    EXPECT_EQ(OBSERVER_ADMISSION_ACTIVE, Query(first));

    // 另一房间那一席过了连接宽限被回收,节点腾出一席
    manager().ReclaimExpiredObserverSeats(otherBattle, elsewhereAdmitted + BattleRoomManager::kObserverConnectGrace);
    EXPECT_EQ(OBSERVER_ADMISSION_ABSENT, Query(elsewhere));

    EXPECT_EQ(static_cast<uint32_t>(::kMatchSpectateFull), AddError(fourth));
    const auto retry = OriginalFor(kFillerObserverBase + 3, FillerOperation(4));
    ASSERT_EQ(0u, AddError(retry));
    EXPECT_EQ(OBSERVER_ADMISSION_ACTIVE, Query(retry));
    // 再次凑满配额:下一名照样被拒,换到另一房间也一样
    const auto fifth = OriginalIn(otherBattle, kFillerObserverBase + 4, FillerOperation(5));
    EXPECT_EQ(static_cast<uint32_t>(::kMatchSpectateFull), AddError(fifth));
}

// 配额公式钉在编译期:观众最多占有效连接上限的四分之一,连接上限再小也坐得下一个满员房间。
static_assert(BattleRoomManager::ObserverSeatQuotaFor(4096) == 1024);
static_assert(BattleRoomManager::ObserverSeatQuotaFor(0) == BattleRoomManager::kMaxObserversPerRoom);
static_assert(BattleRoomManager::ObserverSeatQuotaFor(4 * BattleRoomManager::kMaxObserversPerRoom + 3) ==
              BattleRoomManager::kMaxObserversPerRoom);

// 生产的注入路径:借用直连面时按 battle_max_connections 算出节点配额(装配时一次,之后准入不读配置)。
// 84 条连接 → 21 席:一个满员房间之外只剩一席,另一房间第二名观众即被拒。
TEST_F(BattleObserverContract, ClientEdgeBindingDerivesObserverQuotaFromConnectionCap) {
    constexpr uint32_t kMaxConnections = 84;
    static_assert(BattleRoomManager::ObserverSeatQuotaFor(kMaxConnections) == BattleRoomManager::kMaxObserversPerRoom + 1);
    gNodeConfigManager.GetBaseDeployConfig().set_battle_max_connections(kMaxConnections);
    const auto edge = std::make_shared<BattleClientEdge>();
    const ClientEdgeBinding binding(*edge);
    ASSERT_NO_FATAL_FAILURE(Create());
    const auto otherBattle = nextBattleId.fetch_add(1, std::memory_order_relaxed);
    ASSERT_NO_FATAL_FAILURE(CreateExtraRoom(otherBattle, ::SPECTATE_VISIBILITY_PUBLIC));
    std::vector<AddObserverRequest> seated;
    ASSERT_NO_FATAL_FAILURE(FillRoom(seated));

    const auto lastSeat = OriginalIn(otherBattle, kFillerObserverBase + kRoomObserverCap, FillerOperation(kRoomObserverCap));
    ASSERT_EQ(0u, AddError(lastSeat));
    const auto overQuota =
        OriginalIn(otherBattle, kFillerObserverBase + kRoomObserverCap + 1, FillerOperation(kRoomObserverCap + 1));
    EXPECT_EQ(static_cast<uint32_t>(::kMatchSpectateFull), AddError(overQuota));
    EXPECT_EQ(OBSERVER_ADMISSION_ABSENT, Query(overQuota));
}

// 观众帧编码一次(battle-spectate-tiered-fanout.md §10 第 3 条):同一帧只编码一份,逐条直连写出。共享的那份字节
// 不能被第一条连接的发送清空(对共享 Buffer 调 send(Buffer*) 会 retrieveAll),所以每名有直连的观众都必须收到
// 与单发分帧逐字节相同的完整帧;夹在中间、没有直连的观众只是被跳过,不打断后面的观众。
// Match 判 ABORT 时推 SpectateEnd(ABORTED) 是不依赖引擎出招的确定路径;回合结果的观众帧走同一个出口(PushSpectatorFrame)。
TEST_F(BattleObserverContract, SpectatorFrameEncodedOnceReachesEveryDirectObserverIntact) {
    // 回环连接先于建房打开:建房之后到销毁之前不驱动 loop,房间的回合 / 确认定时器没有机会触发,
    // 两条直连上只会出现这一帧
    LoopbackDirectConnection firstDirect(*loop);
    LoopbackDirectConnection lastDirect(*loop);
    ASSERT_TRUE(firstDirect.Open("spectator_first"));
    ASSERT_TRUE(lastDirect.Open("spectator_last"));
    const auto edge = std::make_shared<BattleClientEdge>();
    const ClientEdgeBinding binding(*edge);
    ASSERT_NO_FATAL_FAILURE(Create());

    // 名单按观众号有序遍历:没有直连的那名排在两名有直连的观众中间
    const auto first = OriginalFor(kFillerObserverBase, FillerOperation(0));
    const auto withoutDirect = OriginalFor(kFillerObserverBase + 1, FillerOperation(1));
    const auto last = OriginalFor(kFillerObserverBase + 2, FillerOperation(2));
    ASSERT_EQ(0u, AddError(first));
    ASSERT_EQ(0u, AddError(withoutDirect));
    ASSERT_EQ(0u, AddError(last));
    ASSERT_TRUE(manager().AttachDirectConnection(battleId, first.observer_player_id(), ::BATTLE_TICKET_ROLE_OBSERVER,
                                                 firstDirect.ServerSide(), nullptr, first.spectator_operation_id()));
    ASSERT_TRUE(manager().AttachDirectConnection(battleId, last.observer_player_id(), ::BATTLE_TICKET_ROLE_OBSERVER,
                                                 lastDirect.ServerSide(), nullptr, last.spectator_operation_id()));

    BattleRoomManagerTestAccess::Abort(battleId);

    // 期望字节按单发 Send 的分帧(ProtobufCodec::fillEmptyBuffer)独立算一遍,不经被测的编码出口
    ::SpectateEndS2C end;
    end.set_battle_id(battleId);
    end.set_outcome(::BATTLE_OUTCOME_ONGOING);
    end.set_reason(::SPECTATE_END_BATTLE_ABORTED);
    ::MessageContent content;
    content.set_message_id(BattleClientPlayerNotifySpectateEndMessageId);
    content.set_serialized_message(end.SerializeAsString());
    muduo::net::Buffer framed;
    ProtobufCodec::fillEmptyBuffer(&framed, content);
    const std::string expected = framed.retrieveAllAsString();

    ASSERT_TRUE(DriveLoopUntil(*loop, [&] {
        return firstDirect.ClientReceived().size() >= expected.size()
            && lastDirect.ClientReceived().size() >= expected.size();
    }));
    EXPECT_EQ(expected, firstDirect.ClientReceived());
    EXPECT_EQ(expected, lastDirect.ClientReceived());
}

// 只有终局协议 v1:其它版本、缺放置操作或目标实例的创建请求一律拒绝,不留房间,也不回采用值。
TEST_F(BattleObserverContract, CreateRejectsAnythingOtherThanOutcomeProtocolV1) {
    const auto expectRefused = [this](const CreateBattleRequest& request) {
        CreateBattleResponse reply;
        manager().HandleCreateBattle(request, reply);
        EXPECT_EQ(static_cast<uint32_t>(::kInvalidParameter), reply.error_message().id());
        EXPECT_EQ(0u, reply.adopted_outcome_protocol_version());
        EXPECT_EQ(BATTLE_CREATION_ABSENT, CreationState().state());
    };
    for (const uint32_t version : {0u, 2u}) {
        SCOPED_TRACE(version);
        auto request = OriginalCreation();
        request.set_outcome_protocol_version(version);
        expectRefused(request);
    }
    auto noPlacement = OriginalCreation();
    noPlacement.clear_placement_operation_id();
    expectRefused(noPlacement);
    auto noTarget = OriginalCreation();
    noTarget.clear_target_instance_id();
    expectRefused(noTarget);

    CreateBattleResponse created;
    manager().HandleCreateBattle(OriginalCreation(), created);
    EXPECT_EQ(0u, created.error_message().id());
    EXPECT_EQ(1u, created.adopted_outcome_protocol_version());
    EXPECT_EQ(BATTLE_CREATION_PRESENT, CreationState().state());
}

// 房间只由 Match 的持久决定收尾:房间还在时 DestroyBattle 什么都不做(不发 END、不删房);
// 从未建成的原操作立墓碑,同 battle_id 迟到的 CreateBattle 被拒(准入期限还没过也拒),查询回 ABORTED;
// 问的若是别的实例 UUID(进程已重启 / 实例被替换)回空包 = UNKNOWN。match 的「可证明不会建房提前 ABORT」
// (cross-zone-matchmaking.md §13.3「2026-11-05 修复」第 7 条)依赖这三条,2026-11-05 补断言。
TEST_F(BattleObserverContract, DestroyNeverEndsALiveRoomAndTombstonesAnAbsentOne) {
    ASSERT_NO_FATAL_FAILURE(Create());
    ASSERT_EQ(0u, Attach(battleId, kRelayGate, kGateInstance).error_message().id());
    (void)TakeFrames();
    Destroy(battleId);
    EXPECT_TRUE(TakeFrames().empty());
    EXPECT_EQ(BATTLE_CREATION_PRESENT, CreationState().state());
    EXPECT_EQ(0u, Attach(battleId, kOtherRelayGate, kOtherGateInstance).error_message().id()) << "房间还在";

    const auto absentBattle = nextBattleId.fetch_add(1, std::memory_order_relaxed);
    Destroy(absentBattle);
    EXPECT_EQ(BATTLE_CREATION_ABORTED, CreationStateOf(absentBattle).state()) << "无房间的原操作立拒收墓碑";
    auto late = OriginalCreation();
    late.set_battle_id(absentBattle);
    late.set_admit_before_ms(originalNowMs + 24ull * 3600 * 1000);  // 准入期限远未到:拒收只能来自墓碑
    CreateBattleResponse refused;
    manager().HandleCreateBattle(late, refused);
    EXPECT_EQ(static_cast<uint32_t>(::kInvalidParameter), refused.error_message().id());
    EXPECT_EQ(static_cast<uint32_t>(::kEntityIsNull), Attach(absentBattle, kRelayGate, kGateInstance).error_message().id());
    EXPECT_EQ(BATTLE_CREATION_ABORTED, CreationStateOf(absentBattle).state()) << "被拒的 Create 不改墓碑";
    EXPECT_EQ(BATTLE_CREATION_UNKNOWN, CreationStateOf(absentBattle, "ffffffff-4208-482e-b187-a28a98ca2b54").state())
        << "实例不符回空包";
}

// ---- match「可证明不会建房提前 ABORT」依赖的 battle 不变量(cross-zone-matchmaking.md §13.3「2026-11-05 修复」第 7 条,
// 2026-11-06 补回归)。建房时钟经 ReplayCreationClock 注入,准入与墓碑的判定都不看真实时钟的走动。 ----

// 准入期限按处理那一刻的本机时钟判,入口与插房前各判一次;过了 admit_before_ms 才处理到的 Create(排队、等分配许可或网络迟到)
// 一律拒收、不建房、不留创建记录。本条钉入口那次:入口读到的时刻恰好等于期限(期限是开区间,admit_before_ms > now 才准入),
// 插房前读到的又回到期限前 1 毫秒,只有入口判定能拒;删掉入口判定,插房前复核会放行、这里建出房间。
// 分配许可回来之后才调本入口的接线在 handler/grpc/battle_node.cpp(CreateBattleWithPermit → Proceed),不在本工程的编译范围。
TEST_F(BattleObserverContract, CreateProcessedAfterAdmissionDeadlineIsRefusedWithoutRoom) {
    const auto late = OriginalCreation();
    const auto admitBefore = late.admit_before_ms();
    ASSERT_NO_FATAL_FAILURE(ReplayCreationClock({admitBefore, admitBefore - 1}));
    const auto roomsBefore = manager().RoomCount();
    CreateBattleResponse refused;
    manager().HandleCreateBattle(late, refused);
    EXPECT_EQ(static_cast<uint32_t>(::kInvalidParameter), refused.error_message().id());
    EXPECT_EQ(0u, refused.adopted_outcome_protocol_version());
    EXPECT_TRUE(refused.target_instance_id().empty());
    EXPECT_EQ(roomsBefore, manager().RoomCount()) << "没有建房";
    EXPECT_EQ(BATTLE_CREATION_ABSENT, CreationState().state());
    EXPECT_EQ(static_cast<uint32_t>(::kEntityIsNull), Attach(battleId, kRelayGate, kGateInstance).error_message().id())
        << "没有建房";
    EXPECT_TRUE(manager().AcceptsPlacementOperation(battleId, kSecondOperation, kInstance))
        << "没有留下创建记录:别的放置操作照样过得了 DestroyBattle 的守卫";
}

// 插房前那次复核:入口读到期限前 1 毫秒(放行),构建与签票耗尽了准入预算,插房前读到的恰好是期限,同一个 loop 任务里拒收,
// 房间对象随局部变量销毁:不插表、不留创建记录。删掉插房前复核,这里会建出房间。
TEST_F(BattleObserverContract, CreateRefusedBeforeInsertWhenAdmissionDeadlinePassesDuringBuild) {
    const auto late = OriginalCreation();
    const auto admitBefore = late.admit_before_ms();
    ASSERT_NO_FATAL_FAILURE(ReplayCreationClock({admitBefore - 1, admitBefore}));
    const auto roomsBefore = manager().RoomCount();
    CreateBattleResponse refused;
    manager().HandleCreateBattle(late, refused);
    EXPECT_EQ(static_cast<uint32_t>(::kInvalidParameter), refused.error_message().id());
    EXPECT_EQ(0u, refused.adopted_outcome_protocol_version());
    EXPECT_TRUE(refused.target_instance_id().empty());
    EXPECT_EQ(roomsBefore, manager().RoomCount()) << "没有建房";
    EXPECT_EQ(BATTLE_CREATION_ABSENT, CreationState().state());
    EXPECT_EQ(static_cast<uint32_t>(::kEntityIsNull), Attach(battleId, kRelayGate, kGateInstance).error_message().id())
        << "没有建房";
    EXPECT_TRUE(manager().AcceptsPlacementOperation(battleId, kSecondOperation, kInstance))
        << "没有留下创建记录:别的放置操作照样过得了 DestroyBattle 的守卫";
}

// 对照:两次读到的都是期限前 1 毫秒,同一份请求正常建房。上面两条的拒收因此只来自准入期限,不是请求别处不合法。
TEST_F(BattleObserverContract, CreateOneMillisecondBeforeAdmissionDeadlineIsAdmitted) {
    const auto original = OriginalCreation();
    ASSERT_NO_FATAL_FAILURE(ReplayCreationClock({original.admit_before_ms() - 1}));
    const auto roomsBefore = manager().RoomCount();
    CreateBattleResponse created;
    manager().HandleCreateBattle(original, created);
    EXPECT_EQ(0u, created.error_message().id());
    EXPECT_EQ(1u, created.adopted_outcome_protocol_version());
    EXPECT_EQ(kInstance, created.target_instance_id());
    EXPECT_EQ(roomsBefore + 1, manager().RoomCount());
    EXPECT_EQ(BATTLE_CREATION_PRESENT, CreationState().state());
}

// DestroyBattle 对尚无房间的原操作立的墓碑一律拒收同一放置操作的 Create,且至少保留 360 秒(更大的时钟回拨靠它兜着):
// 原样重放、同 op 改了正文、恰在保留期末尾(墓碑时刻 + 360000 毫秒;过期判定 CreationReceiptExpired 是严格大于,这一刻仍在期内)
// 才到的请求都被拒,不回采用值、不建房,查询一直回 ABORTED;别的放置操作过不了 DestroyBattle 的守卫,换不掉墓碑。
// 准入期限放在 24 小时之后,拒收只能来自墓碑。不写墓碑、Create 不认墓碑、或保留期哪怕缩短 1 毫秒,最后一次 Create 都会建出房间。
TEST_F(BattleObserverContract, TombstoneRefusesEveryLaterCreateOfTheOperationForItsWholeRetention) {
    const auto tombstonedAt = originalNowMs;
    ASSERT_NO_FATAL_FAILURE(ReplayCreationClock({tombstonedAt}));
    ASSERT_EQ(BATTLE_CREATION_ABSENT, CreationState().state());
    Destroy(battleId);
    ASSERT_EQ(BATTLE_CREATION_ABORTED, CreationState().state());

    auto original = OriginalCreation();
    original.set_admit_before_ms(tombstonedAt + 24ull * 3600 * 1000);
    auto changed = original;
    changed.set_seed(original.seed() + 1);
    const auto roomsBefore = manager().RoomCount();
    const auto expectRefused = [&](const CreateBattleRequest& request, const uint64_t processedAtMs, const char* stage) {
        SCOPED_TRACE(stage);
        ASSERT_NO_FATAL_FAILURE(ReplayCreationClock({processedAtMs}));
        CreateBattleResponse refused;
        manager().HandleCreateBattle(request, refused);
        EXPECT_EQ(static_cast<uint32_t>(::kInvalidParameter), refused.error_message().id());
        EXPECT_EQ(0u, refused.adopted_outcome_protocol_version());
        EXPECT_TRUE(refused.target_instance_id().empty());
        EXPECT_EQ(roomsBefore, manager().RoomCount());
        EXPECT_EQ(BATTLE_CREATION_ABORTED, CreationState().state());
    };
    expectRefused(original, tombstonedAt, "same request right after the tombstone");
    expectRefused(changed, tombstonedAt + 1, "same operation with a changed body");
    EXPECT_FALSE(manager().AcceptsPlacementOperation(battleId, kSecondOperation, kInstance))
        << "别的放置操作过不了 DestroyBattle 的守卫";
    EXPECT_TRUE(manager().AcceptsPlacementOperation(battleId, kPlacement, kInstance)) << "原操作重发 DestroyBattle 照常幂等";
    expectRefused(original, tombstonedAt + 360000, "end of the 360 s retention");
}

// 等分配许可期间立的墓碑,许可回来之后照样拒收。CreateBattle 的守卫先等分配许可,许可回来才 Proceed 进 HandleCreateBattle,
// 所以等许可期间 manager 里没有这一局的任何记录:match 这时查询回 ABSENT,DestroyBattle 的守卫放行原操作,墓碑是从零立的。
// 许可回来时时钟仍在准入期限之前(同一份原件,admit_before = 准入时刻 + 30s),拒收只能来自墓碑;match 补偿重试同一份 Create 同样被拒。
TEST_F(BattleObserverContract, TombstoneLaidWhileCreateAwaitsPermitStillRefusesItAfterPermit) {
    const auto original = OriginalCreation();
    ASSERT_LT(originalNowMs, original.admit_before_ms());
    ASSERT_NO_FATAL_FAILURE(ReplayCreationClock({originalNowMs}));
    // 等许可:Create 还没进 manager
    EXPECT_EQ(BATTLE_CREATION_ABSENT, CreationState().state());
    ASSERT_TRUE(manager().AcceptsPlacementOperation(battleId, kPlacement, kInstance)) << "DestroyBattle 守卫放行原操作";
    Destroy(battleId);
    ASSERT_EQ(BATTLE_CREATION_ABORTED, CreationState().state());

    // 许可回来:同一份原件进 HandleCreateBattle,随后 match 补偿又重试一次
    const auto roomsBefore = manager().RoomCount();
    for (const char* attempt : {"after permit", "compensation retry"}) {
        SCOPED_TRACE(attempt);
        CreateBattleResponse refused;
        manager().HandleCreateBattle(original, refused);
        EXPECT_EQ(static_cast<uint32_t>(::kInvalidParameter), refused.error_message().id());
        EXPECT_EQ(0u, refused.adopted_outcome_protocol_version());
        EXPECT_EQ(roomsBefore, manager().RoomCount()) << "没有建房";
        EXPECT_EQ(BATTLE_CREATION_ABORTED, CreationState().state());
    }
    EXPECT_EQ(static_cast<uint32_t>(::kEntityIsNull), Attach(battleId, kRelayGate, kGateInstance).error_message().id());
}

// Match 持久 COMPLETE:此刻才公布最后一回合与终局,观众收 BATTLE_FINISHED + 真实胜负,房间随即删除。
TEST_F(BattleObserverContract, CompleteDecisionPublishesFinalTurnThenEndAndErasesRoom) {
    auto creation = OriginalCreation();
    for (auto& player : *creation.mutable_players()) {
        player.set_max_health(1);
        player.mutable_base_attributes()->set_health(1);
    }
    CreateBattleResponse created;
    manager().HandleCreateBattle(creation, created);
    ASSERT_EQ(0u, created.error_message().id());
    ASSERT_EQ(0u, Attach(battleId, kRelayGate, kGateInstance).error_message().id());
    (void)TakeFrames();

    ASSERT_NO_FATAL_FAILURE(DriveOneRound(battleId));
    EXPECT_TRUE(TakeFrames().empty()) << "拿到决定之前不公布终局";
    Destroy(battleId);
    EXPECT_TRUE(TakeFrames().empty()) << "等决定期间 DestroyBattle 不能宣布作废";

    ASSERT_TRUE(BattleRoomManagerTestAccess::Complete(battleId));
    const auto frames = TakeFrames();
    ASSERT_EQ(2u, frames.size());
    ExpectRelayRecord(frames[0], battleId, kRelayGate, kGateInstance);
    EXPECT_EQ(contracts::kafka::SPECTATE_FRAME_TURN, ParseFrame(frames[0]).kind());
    ExpectRelayRecord(frames[1], battleId, kRelayGate, kGateInstance);
    const auto endFrame = ParseFrame(frames[1]);
    EXPECT_EQ(contracts::kafka::SPECTATE_FRAME_END, endFrame.kind());
    const auto end = ParseClientFrame<SpectateEndS2C>(endFrame, BattleClientPlayerNotifySpectateEndMessageId);
    EXPECT_EQ(::SPECTATE_END_BATTLE_FINISHED, end.reason());
    EXPECT_NE(::BATTLE_OUTCOME_ONGOING, end.outcome());
    EXPECT_EQ(static_cast<uint32_t>(::kEntityIsNull), Attach(battleId, kRelayGate, kGateInstance).error_message().id())
        << "房间已删";
    EXPECT_FALSE(BattleRoomManagerTestAccess::Complete(battleId));
}

// ---- 终局提交的重放节奏与停机补提交(cross-zone-matchmaking.md §13.6「2026-10-23 修复」,2026-11-05 补行为回归)----
// 终局发送口换成 outcomeRoute_,match 的回复由用例以同一密钥签出后回放;时刻断言只比先后,不等真实时间。

// 只有真正发出 CommitBattleOutcome 才推后下次尝试(2026-11-05 修复,r2-battle#2 评审):还没有能发的 match 通道不算一次尝试,
// 下一拍照常再挑通道,一能发就发出;发出之后才推后 SqlOutcomeRetryInterval,在途期间不重发,也不挑通道。
// 停机排空窗口外,失败回调只清在途,不提前重发(不会每拍重复发送)。
// 修复前没发出去也推后 5s:停机补提交时通道恰好在 CONNECTING,就要白等 5s。
TEST_F(BattleObserverContract, OutcomeRetryIsNotDeferredWhileNoMatchChannelIsSendable) {
    RouteOutcomesToFake();
    ASSERT_NO_FATAL_FAILURE(CreateDecidedOnFirstRound());
    ASSERT_NO_FATAL_FAILURE(DriveOneRound(battleId));
    ASSERT_EQ(1, outcomeRoute.picks) << "打完立即尝试一次";
    ASSERT_TRUE(outcomeRoute.sent.empty());
    auto retry = BattleRoomManagerTestAccess::OutcomeRetryOf(battleId);
    ASSERT_TRUE(retry.has_value());
    EXPECT_EQ(0u, retry->attempts);
    EXPECT_FALSE(retry->inFlight);
    EXPECT_EQ(std::chrono::steady_clock::time_point{}, retry->nextAttempt) << "没发出去,不推后";

    BattleRoomManagerTestAccess::PumpSqlOutcomes();
    EXPECT_EQ(2, outcomeRoute.picks) << "下一拍照常再挑通道";
    EXPECT_TRUE(outcomeRoute.sent.empty());

    outcomeRoute.sendable = true;
    const auto beforeSend = std::chrono::steady_clock::now();
    BattleRoomManagerTestAccess::PumpSqlOutcomes();
    ASSERT_EQ(1u, outcomeRoute.sent.size()) << "通道一能发就发出";
    EXPECT_EQ(battleId, outcomeRoute.sent[0].request.battle_id());
    EXPECT_EQ(kPlacement, outcomeRoute.sent[0].request.placement_operation_id());
    EXPECT_EQ(kInstance, outcomeRoute.sent[0].request.target_instance_id());
    retry = BattleRoomManagerTestAccess::OutcomeRetryOf(battleId);
    ASSERT_TRUE(retry.has_value());
    EXPECT_EQ(1u, retry->attempts);
    EXPECT_TRUE(retry->inFlight);
    EXPECT_GE(retry->nextAttempt, beforeSend + turnbattle::kSqlOutcomeRetryInterval) << "发出之后才推后";

    const auto picksWhileInFlight = outcomeRoute.picks;
    BattleRoomManagerTestAccess::PumpSqlOutcomes();
    EXPECT_EQ(1u, outcomeRoute.sent.size()) << "在途期间不重发";
    EXPECT_EQ(picksWhileInFlight, outcomeRoute.picks) << "没有到期的局就不挑通道(不扫 match 注册表)";

    ASSERT_NO_FATAL_FAILURE(FailOutcome(0));
    retry = BattleRoomManagerTestAccess::OutcomeRetryOf(battleId);
    ASSERT_TRUE(retry.has_value());
    EXPECT_FALSE(retry->inFlight) << "失败回调清掉在途";
    EXPECT_EQ(1u, retry->attempts);
    BattleRoomManagerTestAccess::PumpSqlOutcomes();
    EXPECT_EQ(1u, outcomeRoute.sent.size()) << "排空窗口外失败之后仍按发送时记下的 5s 推后,不每拍重发";
}

// 停机时已分出胜负、终局在等 Match 决定的房间:停机那一刻还没有能发的 match 通道(刚滚动重启,连接被拒、在
// TRANSIENT_FAILURE;CONNECTING 的通道 2026-12-11 起算能发,调用排在通道上),通道一能发,下一拍就补发,不等 5s;排空谓词(CanFinishShutdownOutcomeFlush)在拿到决定之前为假、房间留在表里;Match 回 COMPLETE
// 后照常收尾删房,房间移除回调(main.cpp 接到 Agones OnUnitDestroyed)恰好一次,排空谓词转真。同节点还在打的房间不阻塞
// 排空、不发提交,留到进程退出(查询仍回 PRESENT)。修复前 BeginRoomShutdown 那一拍没发出去也推后 5s,能发之后的下一拍发不出。
// 生命周期回调捕获本用例的局部计数,放在独立子进程里。
TEST_F(BattleObserverContract, ShutdownFlushHoldsDrainUntilFrozenOutcomeIsDecided) {
    // 回调在宏外定义，避免 MSVC 将内层断言的 __LINE__ 折叠成相同跳转标签。
    const auto checkShutdown = [&] {
        std::map<uint64_t, int> removed;
        manager().SetRoomLifecycleHooks({nullptr, [&removed](const uint64_t battleId) { ++removed[battleId]; }});
        RouteOutcomesToFake();  // 打完那一刻还没有能发的 match 通道,终局没发出去
        ASSERT_NO_FATAL_FAILURE(CreateDecidedOnFirstRound());
        const auto ongoing = nextBattleId.fetch_add(1, std::memory_order_relaxed);
        ASSERT_NO_FATAL_FAILURE(CreateExtraRoom(ongoing, ::SPECTATE_VISIBILITY_PUBLIC));
        ASSERT_NO_FATAL_FAILURE(DriveOneRound(this->battleId));
        ASSERT_TRUE(outcomeRoute.sent.empty());
        EXPECT_FALSE(manager().CanFinishShutdownOutcomeFlush()) << "终局已冻结、还没拿到决定";

        manager().BeginRoomShutdown("unit_shutdown");
        EXPECT_TRUE(outcomeRoute.sent.empty()) << "停机那一刻还没有能发的通道";
        EXPECT_FALSE(manager().CanFinishShutdownOutcomeFlush());

        outcomeRoute.sendable = true;
        BattleRoomManagerTestAccess::PumpSqlOutcomes();
        ASSERT_EQ(1u, outcomeRoute.sent.size()) << "通道一能发,下一拍就补发(不等 5s),只发已冻结终局的那一局";
        EXPECT_EQ(this->battleId, outcomeRoute.sent[0].request.battle_id());
        EXPECT_FALSE(manager().CanFinishShutdownOutcomeFlush());
        EXPECT_EQ(BATTLE_CREATION_PRESENT, CreationState().state()) << "拿到决定之前房间留在表里";
        EXPECT_TRUE(removed.empty());

        ASSERT_NO_FATAL_FAILURE(ReplyToOutcome(0, match::BATTLE_OUTCOME_DECISION_COMPLETE));
        EXPECT_TRUE(manager().CanFinishShutdownOutcomeFlush());
        EXPECT_EQ(BATTLE_CREATION_ABSENT, CreationState().state()) << "COMPLETE 收尾删房";
        EXPECT_EQ(1, removed[this->battleId]);
        EXPECT_EQ(0u, removed.count(ongoing)) << "还在打的房间不删";
        EXPECT_EQ(BATTLE_CREATION_PRESENT, CreationStateOf(ongoing).state());
        EXPECT_EQ(1u, outcomeRoute.sent.size());
    };
    ASSERT_NO_FATAL_FAILURE(AssertInFreshOutcomeProcess(checkShutdown));
}

// 停机时没有已冻结的终局(房间都还在打):排空谓词立即为真,不为补提交多等,也不挑通道、不发提交;
// 房间留在表里(查询仍回 PRESENT),由 Match 在权威截止后判 ABORT。
// 守的是排空谓词只看已冻结的终局:要是改成按房间表判(例如「房间都拿到决定才算排空」),这里会变红。
// 不挑通道、不发提交两条只是记录现状(还在打的房间本来就不进待提交集合)。
TEST_F(BattleObserverContract, ShutdownWithOnlyOngoingRoomsIsDrainedImmediately) {
    ASSERT_NO_FATAL_FAILURE(Create());
    RouteOutcomesToFake();
    outcomeRoute.sendable = true;
    manager().BeginRoomShutdown("unit_shutdown");
    EXPECT_TRUE(manager().CanFinishShutdownOutcomeFlush());
    EXPECT_EQ(0, outcomeRoute.picks);
    EXPECT_TRUE(outcomeRoute.sent.empty());
    EXPECT_EQ(BATTLE_CREATION_PRESENT, CreationState().state());
}

// 停机(BeginRoomShutdown)之后房间留在表里,直到拿到 Match 的决定或 manager 销毁(2026-11-06 补,match 提前 ABORT 依赖的
// battle 不变量,见 §13.3「2026-11-05 修复」第 7 条):还在打的房间与终局在等决定的房间,经过排空窗口的重放、match 提前作废
// 发来的 DestroyBattle(房间在就忽略,立不起墓碑)、拆除前钩子(StopSqlOutcomes),都不删房、不触发移除回调,查询始终回 PRESENT。
// 进程还在应答查询时,ABSENT / ABORTED 因此不会出现在「房间打完、终局还在路上」的局上。
// 2026-10-23 之前 BeginRoomShutdown 逐个 EraseRoom,第一处断言就会变红。停止闸只升不降、移除回调捕获局部计数,放独立子进程。
TEST_F(BattleObserverContract, ShutdownKeepsEveryRoomPresentUntilManagerTeardown) {
    const auto checkShutdown = [&] {
        std::map<uint64_t, int> removed;
        manager().SetRoomLifecycleHooks({nullptr, [&removed](const uint64_t battleId) { ++removed[battleId]; }});
        RouteOutcomesToFake();  // 一直没有能发的 match 通道:冻结的终局始终拿不到决定
        ASSERT_NO_FATAL_FAILURE(CreateDecidedOnFirstRound());
        ASSERT_NO_FATAL_FAILURE(DriveOneRound(this->battleId));
        ASSERT_FALSE(manager().CanFinishShutdownOutcomeFlush()) << "夹具前提:终局已冻结、还没拿到决定";
        const auto ongoing = nextBattleId.fetch_add(1, std::memory_order_relaxed);
        ASSERT_NO_FATAL_FAILURE(CreateExtraRoom(ongoing, ::SPECTATE_VISIBILITY_PUBLIC));
        const auto roomsBefore = manager().RoomCount();
        const auto expectKept = [&](const char* stage) {
            SCOPED_TRACE(stage);
            EXPECT_EQ(roomsBefore, manager().RoomCount());
            EXPECT_TRUE(removed.empty());
            EXPECT_EQ(BATTLE_CREATION_PRESENT, CreationState().state()) << "终局在等决定的房间";
            EXPECT_EQ(BATTLE_CREATION_PRESENT, CreationStateOf(ongoing).state()) << "还在打的房间";
        };

        manager().BeginRoomShutdown("unit_shutdown");
        expectKept("after BeginRoomShutdown");
        Destroy(this->battleId);
        Destroy(ongoing);
        expectKept("after DestroyBattle during the drain window");
        for (int pump = 0; pump < 3; ++pump) BattleRoomManagerTestAccess::PumpSqlOutcomes();
        expectKept("after drain-window pumps");
        manager().StopSqlOutcomes();
        BattleRoomManagerTestAccess::PumpSqlOutcomes();
        Destroy(this->battleId);
        Destroy(ongoing);
        expectKept("after StopSqlOutcomes");
        EXPECT_TRUE(outcomeRoute.sent.empty());
    };
    ASSERT_NO_FATAL_FAILURE(AssertInFreshOutcomeProcess(checkShutdown));
}

// 拆除前钩子(StopSqlOutcomes)之后:泵不再挑通道、不再发请求;停止闸之前发出、之后才回来的回复只打日志,
// 不删房、不发终局帧、不触发移除回调(停止闸之后仍可能有在途调用的回调到达,由 outcomeStopping_ 吞掉)。
// 最后一段在停止闸之后再冻结一局,把「泵的停止闸」与「待提交集合已被清空」分开:那一局进了待提交集合,泵仍不发。
// 停止闸只升不降,放在独立子进程里。
TEST_F(BattleObserverContract, StoppedOutcomesSendNothingAndLateRepliesHaveNoEffect) {
    const auto checkShutdown = [&] {
        std::map<uint64_t, int> removed;
        manager().SetRoomLifecycleHooks({nullptr, [&removed](const uint64_t battleId) { ++removed[battleId]; }});
        RouteOutcomesToFake();
        outcomeRoute.sendable = true;
        ASSERT_NO_FATAL_FAILURE(CreateDecidedOnFirstRound());
        ASSERT_EQ(0u, Attach(this->battleId, kRelayGate, kGateInstance).error_message().id());
        ASSERT_NO_FATAL_FAILURE(DriveOneRound(this->battleId));
        ASSERT_EQ(1u, outcomeRoute.sent.size()) << "打完立即提交一次";
        manager().BeginRoomShutdown("unit_shutdown");
        EXPECT_EQ(1u, outcomeRoute.sent.size()) << "在途的那次不打断、不重发";
        (void)TakeFrames();

        manager().StopSqlOutcomes();
        const auto picksAtStop = outcomeRoute.picks;
        BattleRoomManagerTestAccess::PumpSqlOutcomes();
        EXPECT_EQ(picksAtStop, outcomeRoute.picks) << "停止闸之后不再挑通道";
        EXPECT_EQ(1u, outcomeRoute.sent.size()) << "也不再发请求";
        EXPECT_TRUE(manager().CanFinishShutdownOutcomeFlush()) << "待提交集合已清空";

        ASSERT_NO_FATAL_FAILURE(ReplyToOutcome(0, match::BATTLE_OUTCOME_DECISION_COMPLETE));
        EXPECT_EQ(BATTLE_CREATION_PRESENT, CreationState().state()) << "停止闸之后到达的 COMPLETE 不收尾";
        EXPECT_TRUE(removed.empty());
        EXPECT_TRUE(TakeFrames().empty()) << "也不发终局帧";

        // 生产上停止闸之后房间定时器都已停,不会再冻结终局;这里直接驱动一局,只为让待提交集合非空。
        const auto decidedAfterStop = nextBattleId.fetch_add(1, std::memory_order_relaxed);
        ASSERT_NO_FATAL_FAILURE(CreateDecidedOnFirstRound(decidedAfterStop));
        ASSERT_NO_FATAL_FAILURE(DriveOneRound(decidedAfterStop));
        BattleRoomManagerTestAccess::PumpSqlOutcomes();
        EXPECT_EQ(picksAtStop, outcomeRoute.picks) << "待提交集合不空,停止闸照样拦住泵";
        EXPECT_EQ(1u, outcomeRoute.sent.size());
    };
    ASSERT_NO_FATAL_FAILURE(AssertInFreshOutcomeProcess(checkShutdown));
}

// 恢复时的积压按每拍上限摊开(2026-11-05 第二轮评审补):match 全部不可达期间积下的终局,通道恢复后每拍至多发
// sqlOutcomeSendsPerPump_ 局(这里改成 1),其余留到下一拍,每一局都轮得到;全部在途之后不再挑通道。
// 修复前恢复后的第一拍把积压一起发出,多个 battle 副本同时打向刚恢复的 match。
TEST_F(BattleObserverContract, OutcomeBacklogAfterRecoveryIsSpreadAcrossPumps) {
    BattleRoomManagerTestAccess::LimitSqlOutcomeSendsPerPump(1);
    RouteOutcomesToFake();  // match 不可达:打完的局都发不出去
    const std::vector<uint64_t> decided{this->battleId, nextBattleId.fetch_add(1, std::memory_order_relaxed),
                                        nextBattleId.fetch_add(1, std::memory_order_relaxed)};
    for (const auto battleId : decided) {
        ASSERT_NO_FATAL_FAILURE(CreateDecidedOnFirstRound(battleId));
        ASSERT_NO_FATAL_FAILURE(DriveOneRound(battleId));
    }
    ASSERT_TRUE(outcomeRoute.sent.empty());

    outcomeRoute.sendable = true;
    std::set<uint64_t> sentBattles;
    for (size_t pump = 1; pump <= decided.size(); ++pump) {
        BattleRoomManagerTestAccess::PumpSqlOutcomes();
        ASSERT_EQ(pump, outcomeRoute.sent.size()) << "每拍只发一局,pump=" << pump;
        sentBattles.insert(outcomeRoute.sent.back().request.battle_id());
    }
    EXPECT_EQ(std::set<uint64_t>(decided.begin(), decided.end()), sentBattles) << "积压的每一局都轮到了";

    const auto picksWhenAllInFlight = outcomeRoute.picks;
    BattleRoomManagerTestAccess::PumpSqlOutcomes();
    EXPECT_EQ(decided.size(), outcomeRoute.sent.size());
    EXPECT_EQ(picksWhenAllInFlight, outcomeRoute.picks) << "没有到期的局就不挑通道";
}

// 停机排空窗口内(2026-11-05 第二轮评审补):补提交不受每拍上限约束,一拍发完;窗口之前按 5s 推后发出的在途那次,
// 很快失败(match 副本滚动重启回 UNAVAILABLE)之后下一拍就重发,不等满 5s;窗口内每次失败都是下一拍重发,
// 在途期间不重发。修复前在途那次失败后要等到发送时记下的 5s 之后,15s 排空预算里白等。
TEST_F(BattleObserverContract, ShutdownFlushIsUncappedAndResendsAFailedAttemptOnTheNextPump) {
    BattleRoomManagerTestAccess::LimitSqlOutcomeSendsPerPump(1);
    RouteOutcomesToFake();
    outcomeRoute.sendable = true;
    ASSERT_NO_FATAL_FAILURE(CreateDecidedOnFirstRound());
    ASSERT_NO_FATAL_FAILURE(DriveOneRound(this->battleId));
    ASSERT_EQ(1u, outcomeRoute.sent.size()) << "停机之前发出、在途";

    outcomeRoute.sendable = false;  // 另两局打完时 match 不可达
    const std::vector<uint64_t> unsent{nextBattleId.fetch_add(1, std::memory_order_relaxed),
                                       nextBattleId.fetch_add(1, std::memory_order_relaxed)};
    for (const auto battleId : unsent) {
        ASSERT_NO_FATAL_FAILURE(CreateDecidedOnFirstRound(battleId));
        ASSERT_NO_FATAL_FAILURE(DriveOneRound(battleId));
    }
    ASSERT_EQ(1u, outcomeRoute.sent.size());

    outcomeRoute.sendable = true;
    manager().BeginRoomShutdown("unit_shutdown");
    ASSERT_EQ(3u, outcomeRoute.sent.size()) << "排空窗口内不设每拍上限,没发出去的两局一拍发完";
    EXPECT_EQ(std::set<uint64_t>(unsent.begin(), unsent.end()),
              (std::set<uint64_t>{outcomeRoute.sent[1].request.battle_id(), outcomeRoute.sent[2].request.battle_id()}));

    ASSERT_NO_FATAL_FAILURE(FailOutcome(0));  // 窗口之前发出的那次很快失败
    BattleRoomManagerTestAccess::PumpSqlOutcomes();
    ASSERT_EQ(4u, outcomeRoute.sent.size()) << "下一拍就重发,不等发送时记下的 5s";
    EXPECT_EQ(this->battleId, outcomeRoute.sent[3].request.battle_id());

    ASSERT_NO_FATAL_FAILURE(FailOutcome(3));
    BattleRoomManagerTestAccess::PumpSqlOutcomes();
    ASSERT_EQ(5u, outcomeRoute.sent.size()) << "窗口内每次失败都是下一拍重发";
    EXPECT_EQ(this->battleId, outcomeRoute.sent[4].request.battle_id());
    BattleRoomManagerTestAccess::PumpSqlOutcomes();
    EXPECT_EQ(5u, outcomeRoute.sent.size()) << "在途期间不重发";

    for (const auto battleId : {this->battleId, unsent[0], unsent[1]}) {
        ASSERT_NO_FATAL_FAILURE(ReplyToOutcome(LatestOutcomeOf(battleId), match::BATTLE_OUTCOME_DECISION_COMPLETE));
    }
    EXPECT_TRUE(manager().CanFinishShutdownOutcomeFlush()) << "三局都拿到决定";
    EXPECT_EQ(BATTLE_CREATION_ABSENT, CreationState().state());
}

// 查询能力来自本节点此刻可签名状态；空/短/仅空白密钥均不能宣告v1。
TEST_F(BattleObserverContract, OutcomeCapabilityRequiresTrimmedSigningKey) {
    const std::vector<std::pair<const char*, uint32_t>> cases{
        {nullptr, 0}, {"", 0}, {" \t\r\n", 0},
        {" 1234567890123456789012345678901 ", 0},
        {" \t12345678901234567890123456789012\r\n", 1}};
    for (const auto& [secret, expected] : cases) {
        ObserverFixtureEnvironment environment("MMORPG_MATCH_OUTCOME_SECRET_BATTLE", secret);
        const auto state = CreationState();
        EXPECT_EQ(BATTLE_CREATION_ABSENT, state.state());
        EXPECT_EQ(kInstance, state.target_instance_id());
        EXPECT_EQ(expected, state.supported_outcome_protocol_version());
        EXPECT_EQ(0u, state.adopted_outcome_protocol_version());
    }
}

// 真正Create入口拒绝缺密钥的新v1操作，且不遗留房间或采用回执；合法密钥才准创建。
TEST_F(BattleObserverContract, NewOutcomeV1CreationFailsClosedUntilSigningKeyReady) {
    ASSERT_NO_FATAL_FAILURE(AssertInFreshOutcomeProcess([&] {
        const auto original = OriginalCreation();
        for (const char* secret : {"", "1234567890123456789012345678901", " \t\r\n"}) {
            ObserverFixtureEnvironment environment("MMORPG_MATCH_OUTCOME_SECRET_BATTLE", secret);
            CreateBattleResponse refused;
            manager().HandleCreateBattle(original, refused);
            EXPECT_EQ(static_cast<uint32_t>(::kFeatureUnavailable), refused.error_message().id());
            EXPECT_EQ(0u, refused.adopted_outcome_protocol_version());
            const auto state = CreationState();
            EXPECT_EQ(BATTLE_CREATION_ABSENT, state.state());
            EXPECT_EQ(0u, state.supported_outcome_protocol_version());
            EXPECT_EQ(0u, state.adopted_outcome_protocol_version());
        }
        ObserverFixtureEnvironment environment("MMORPG_MATCH_OUTCOME_SECRET_BATTLE", "12345678901234567890123456789012");
        CreateBattleResponse created;
        manager().HandleCreateBattle(original, created);
        EXPECT_EQ(0u, created.error_message().id());
        EXPECT_EQ(1u, created.adopted_outcome_protocol_version());
        EXPECT_EQ(kInstance, created.target_instance_id());
        EXPECT_EQ(BATTLE_CREATION_PRESENT, CreationState().state());
    }));
}

// 已采用的原操作不随运行时缺密钥改变；同原件幂等仍回原adopted，新操作继续拒绝。
TEST_F(BattleObserverContract, ExistingOutcomeV1AdoptionSurvivesSigningKeyLossWithoutFallback) {
    ASSERT_NO_FATAL_FAILURE(AssertInFreshOutcomeProcess([&] {
        const auto original = OriginalCreation();
        {
            ObserverFixtureEnvironment environment("MMORPG_MATCH_OUTCOME_SECRET_BATTLE", "12345678901234567890123456789012");
            CreateBattleResponse created;
            manager().HandleCreateBattle(original, created);
            EXPECT_EQ(0u, created.error_message().id());
            EXPECT_EQ(1u, created.adopted_outcome_protocol_version());
        }
        ObserverFixtureEnvironment missing("MMORPG_MATCH_OUTCOME_SECRET_BATTLE", "");
        const auto state = CreationState();
        EXPECT_EQ(BATTLE_CREATION_PRESENT, state.state());
        EXPECT_EQ(0u, state.supported_outcome_protocol_version());
        EXPECT_EQ(1u, state.adopted_outcome_protocol_version());
        CreateBattleResponse replayed;
        manager().HandleCreateBattle(original, replayed);
        EXPECT_EQ(0u, replayed.error_message().id());
        EXPECT_EQ(1u, replayed.adopted_outcome_protocol_version());
        EXPECT_EQ(kInstance, replayed.target_instance_id());
        auto changed = original;
        changed.set_seed(original.seed() + 1);
        CreateBattleResponse invalid;
        manager().HandleCreateBattle(changed, invalid);
        EXPECT_EQ(static_cast<uint32_t>(::kInvalidParameter), invalid.error_message().id());
        auto next = original;
        next.set_battle_id(original.battle_id() + 1);
        CreateBattleResponse refused;
        manager().HandleCreateBattle(next, refused);
        EXPECT_EQ(static_cast<uint32_t>(::kFeatureUnavailable), refused.error_message().id());
        EXPECT_EQ(0u, refused.adopted_outcome_protocol_version());
        EXPECT_EQ(1u, CreationState().adopted_outcome_protocol_version());
    }));
}

// ---- 观战中继(L1)/ 全服广播(L2)(battle-spectate-tiered-fanout.md §15.4)----

// 校验顺序是契约:实例 → 房间 → 公开。实例不对时即使房间不存在也回 kInvalidParameter,不能触发 match 懒剔除观战索引。
// 任何一项不过都不挂 gate、不发帧,回包也不带实例与期限。
TEST_F(BattleObserverContract, AttachRelayGateRejectionsFollowContractOrderWithoutSideEffects) {
    ASSERT_NO_FATAL_FAILURE(Create());
    const auto privateBattle = nextBattleId.fetch_add(1, std::memory_order_relaxed);
    const auto unsetBattle = nextBattleId.fetch_add(1, std::memory_order_relaxed);
    const auto missingBattle = nextBattleId.fetch_add(1, std::memory_order_relaxed);
    ASSERT_NO_FATAL_FAILURE(CreateExtraRoom(privateBattle, ::SPECTATE_VISIBILITY_PRIVATE));
    ASSERT_NO_FATAL_FAILURE(CreateExtraRoom(unsetBattle, ::SPECTATE_VISIBILITY_UNSPECIFIED));

    const auto expectRejected = [](const AttachRelayGateResponse& reply, const uint32_t tip) {
        EXPECT_EQ(tip, reply.error_message().id());
        EXPECT_TRUE(reply.battle_instance_id().empty());
        EXPECT_EQ(0u, reply.deadline_ms());
        EXPECT_FALSE(reply.broadcast());
    };
    const auto invalid = static_cast<uint32_t>(::kInvalidParameter);
    expectRejected(Attach(battleId, kRelayGate, kGateInstance, "another-battle-instance"), invalid);
    expectRejected(Attach(missingBattle, kRelayGate, kGateInstance, "another-battle-instance"), invalid);
    expectRejected(Attach(missingBattle, kRelayGate, kGateInstance), static_cast<uint32_t>(::kEntityIsNull));
    expectRejected(Attach(privateBattle, kRelayGate, kGateInstance), invalid);
    expectRejected(Attach(unsetBattle, kRelayGate, kGateInstance), invalid);
    // 空目标会关掉 gate 侧的目标过滤(AGENTS.md §7.2)
    expectRejected(Attach(battleId, 0, kGateInstance), invalid);
    expectRejected(Attach(battleId, kRelayGate, ""), invalid);
    EXPECT_TRUE(TakeFrames().empty());

    // 被拒的 gate 没进中继表:结算一回合没有任何帧
    ASSERT_NO_FATAL_FAILURE(DriveOneRound(battleId));
    EXPECT_TRUE(TakeFrames().empty());
}

// 校验口径同 Attach;被拒不升档:之后 Attach 仍然能挂上,不回 broadcast。
TEST_F(BattleObserverContract, PromoteRejectionsFollowContractOrderAndDoNotPromote) {
    ASSERT_NO_FATAL_FAILURE(Create());
    const auto privateBattle = nextBattleId.fetch_add(1, std::memory_order_relaxed);
    const auto unsetBattle = nextBattleId.fetch_add(1, std::memory_order_relaxed);
    const auto missingBattle = nextBattleId.fetch_add(1, std::memory_order_relaxed);
    ASSERT_NO_FATAL_FAILURE(CreateExtraRoom(privateBattle, ::SPECTATE_VISIBILITY_PRIVATE));
    ASSERT_NO_FATAL_FAILURE(CreateExtraRoom(unsetBattle, ::SPECTATE_VISIBILITY_UNSPECIFIED));

    const auto expectRejected = [](const PromoteSpectateBroadcastResponse& reply, const uint32_t tip) {
        EXPECT_EQ(tip, reply.error_message().id());
        EXPECT_TRUE(reply.battle_instance_id().empty());
        EXPECT_EQ(0u, reply.deadline_ms());
    };
    const auto invalid = static_cast<uint32_t>(::kInvalidParameter);
    expectRejected(Promote(battleId, "another-battle-instance"), invalid);
    expectRejected(Promote(missingBattle, "another-battle-instance"), invalid);
    expectRejected(Promote(missingBattle), static_cast<uint32_t>(::kEntityIsNull));
    expectRejected(Promote(privateBattle), invalid);
    expectRejected(Promote(unsetBattle), invalid);
    EXPECT_TRUE(TakeFrames().empty());

    const auto attached = Attach(battleId, kRelayGate, kGateInstance);
    EXPECT_EQ(0u, attached.error_message().id());
    EXPECT_FALSE(attached.broadcast());
}

// 新挂接只给这台 gate 补发一帧 STATE(161,observer_count = 0);同实例重复挂接只回包;同 node_id 新实例覆盖旧实例,
// 只给新实例发一帧。此后每回合的帧只到最新实例。
TEST_F(BattleObserverContract, AttachRelayGateIsIdempotentAndNewInstanceReplacesOldWithOneStateFrame) {
    ASSERT_NO_FATAL_FAILURE(Create());

    const auto first = Attach(battleId, kRelayGate, kGateInstance);
    ASSERT_EQ(0u, first.error_message().id());
    EXPECT_EQ(kInstance, first.battle_instance_id());
    EXPECT_EQ(originalNowMs + 180000, first.deadline_ms());
    EXPECT_FALSE(first.broadcast());
    auto frames = TakeFrames();
    ASSERT_EQ(1u, frames.size());
    ExpectRelayRecord(frames[0], battleId, kRelayGate, kGateInstance);
    const auto stateFrame = ParseFrame(frames[0]);
    EXPECT_EQ(contracts::kafka::SPECTATE_FRAME_STATE, stateFrame.kind());
    EXPECT_EQ(originalNowMs + 180000, stateFrame.deadline_ms());
    const auto state = ParseClientFrame<SpectateStateS2C>(stateFrame, BattleClientPlayerNotifySpectateStateMessageId);
    EXPECT_EQ(0u, state.observer_count());
    EXPECT_EQ(battleId, state.state().battle_id());
    EXPECT_EQ(state.state().round_index(), stateFrame.round_index());
    EXPECT_EQ(2, state.state().actors_size());
    EXPECT_NE(0u, state.state().action_deadline_ms());

    const auto repeated = Attach(battleId, kRelayGate, kGateInstance);
    EXPECT_EQ(0u, repeated.error_message().id());
    EXPECT_EQ(kInstance, repeated.battle_instance_id());
    EXPECT_EQ(first.deadline_ms(), repeated.deadline_ms());
    EXPECT_TRUE(TakeFrames().empty());

    ASSERT_EQ(0u, Attach(battleId, kRelayGate, kOtherGateInstance).error_message().id());
    frames = TakeFrames();
    ASSERT_EQ(1u, frames.size());
    ExpectRelayRecord(frames[0], battleId, kRelayGate, kOtherGateInstance);
    EXPECT_EQ(contracts::kafka::SPECTATE_FRAME_STATE, ParseFrame(frames[0]).kind());

    ASSERT_NO_FATAL_FAILURE(DriveOneRound(battleId));
    frames = TakeFrames();
    ASSERT_EQ(1u, frames.size());
    ExpectRelayRecord(frames[0], battleId, kRelayGate, kOtherGateInstance);
    EXPECT_EQ(contracts::kafka::SPECTATE_FRAME_TURN, ParseFrame(frames[0]).kind());
}

// 每回合的中继条数 = 挂接 gate 数;topic 名与分区走部署配置(代号、命令 topic 分区数);事件字段齐全,
// client_frame 能还原成 158 的 MessageContent,里面是观众视角的回合结果。
TEST_F(BattleObserverContract, EveryRoundSendsOneRelayFramePerAttachedGateOverConfiguredRoute) {
    auto& kafka = *tlsNodeConfigManager.GetBaseDeployConfig().mutable_kafka();
    kafka.set_command_topic_generation(3);
    kafka.set_command_topic_partitions(8);
    // 带上装备战斗属性:观众帧必须把它裁掉(RedactStateForViewer)
    auto creation = OriginalCreation();
    for (auto& player : *creation.mutable_players()) player.mutable_combat()->Clear();
    CreateBattleResponse created;
    manager().HandleCreateBattle(creation, created);
    ASSERT_EQ(0u, created.error_message().id());

    std::map<uint32_t, std::string> gates{{9, "gate-nine"}, {16, "gate-sixteen"}};
    for (const auto& [gateNodeId, gateInstanceId] : gates) {
        ASSERT_EQ(0u, Attach(battleId, gateNodeId, gateInstanceId).error_message().id());
    }
    const auto attachFrames = TakeFrames();
    ASSERT_EQ(gates.size(), attachFrames.size());
    const uint32_t firstRound = ParseFrame(attachFrames[0]).round_index();

    for (uint32_t round = 0; round < 2; ++round) {
        SCOPED_TRACE(round);
        ASSERT_NO_FATAL_FAILURE(DriveOneRound(battleId));
        const auto frames = TakeFrames();
        ASSERT_EQ(gates.size(), frames.size());
        size_t index = 0;
        for (const auto& [gateNodeId, gateInstanceId] : gates) {
            const auto& record = frames[index++];
            EXPECT_EQ("gate-spectate_g3", record.topic);
            EXPECT_EQ(static_cast<int32_t>(gateNodeId % 8), record.partition);
            EXPECT_EQ(std::to_string(battleId), record.key);
            const auto frame = ParseFrame(record);
            EXPECT_EQ(battleId, frame.battle_id());
            EXPECT_EQ(kInstance, frame.battle_instance_id());
            EXPECT_EQ(contracts::kafka::SPECTATE_FRAME_TURN, frame.kind());
            EXPECT_EQ(firstRound + round, frame.round_index());
            EXPECT_EQ(originalNowMs + 180000, frame.deadline_ms());
            EXPECT_EQ(gateNodeId, frame.target_gate_id());
            EXPECT_EQ(gateInstanceId, frame.target_instance_id());
            const auto turn = ParseClientFrame<TurnResultS2C>(frame, BattleClientPlayerNotifySpectateTurnResultMessageId);
            EXPECT_EQ(battleId, turn.battle_id());
            EXPECT_EQ(frame.round_index(), turn.round_index());
            EXPECT_EQ(0, turn.state().self_items_size());
            EXPECT_EQ(2, turn.state().actors_size());
            for (const auto& actor : turn.state().actors()) {
                EXPECT_FALSE(actor.has_combat());
                EXPECT_FALSE(actor.has_support_effects());
                EXPECT_EQ(0, actor.skill_cooldown_rounds_size());
            }
        }
        // 下一回合多挂一台,条数跟着变
        gates.emplace(23, "gate-twenty-three");
        ASSERT_EQ(0u, Attach(battleId, 23, "gate-twenty-three").error_message().id());
        (void)TakeFrames();
    }
}

// 升档单向幂等:首次往广播 topic 发一帧 STATE,此后每回合与终局帧都只发广播 1 条、不再发中继;之后的 Attach 回 broadcast = true,
// 不挂 gate。
TEST_F(BattleObserverContract, PromoteIsIdempotentAndLaterRoundsOnlyBroadcast) {
    ASSERT_NO_FATAL_FAILURE(Create());
    ASSERT_EQ(0u, Attach(battleId, kRelayGate, kGateInstance).error_message().id());
    ASSERT_EQ(0u, Attach(battleId, kOtherRelayGate, kOtherGateInstance).error_message().id());
    (void)TakeFrames();

    const auto promoted = Promote(battleId);
    ASSERT_EQ(0u, promoted.error_message().id());
    EXPECT_EQ(kInstance, promoted.battle_instance_id());
    EXPECT_EQ(originalNowMs + 180000, promoted.deadline_ms());
    auto frames = TakeFrames();
    ASSERT_EQ(1u, frames.size());
    ExpectBroadcastRecord(frames[0], battleId);
    const auto stateFrame = ParseFrame(frames[0]);
    EXPECT_EQ(contracts::kafka::SPECTATE_FRAME_STATE, stateFrame.kind());
    EXPECT_EQ(0u, ParseClientFrame<SpectateStateS2C>(stateFrame, BattleClientPlayerNotifySpectateStateMessageId)
                      .observer_count());

    const auto repeated = Promote(battleId);
    EXPECT_EQ(0u, repeated.error_message().id());
    EXPECT_EQ(kInstance, repeated.battle_instance_id());
    EXPECT_TRUE(TakeFrames().empty());

    for (int round = 0; round < 2; ++round) {
        ASSERT_NO_FATAL_FAILURE(DriveOneRound(battleId));
        frames = TakeFrames();
        ASSERT_EQ(1u, frames.size());
        ExpectBroadcastRecord(frames[0], battleId);
        const auto turnFrame = ParseFrame(frames[0]);
        EXPECT_EQ(contracts::kafka::SPECTATE_FRAME_TURN, turnFrame.kind());
        (void)ParseClientFrame<TurnResultS2C>(turnFrame, BattleClientPlayerNotifySpectateTurnResultMessageId);
    }

    const auto late = Attach(battleId, 77, "late-gate-instance");
    EXPECT_EQ(0u, late.error_message().id());
    EXPECT_TRUE(late.broadcast());
    EXPECT_EQ(kInstance, late.battle_instance_id());
    EXPECT_EQ(originalNowMs + 180000, late.deadline_ms());
    EXPECT_TRUE(TakeFrames().empty());

    // END 也只发广播,升档前挂的两台 gate 不再单发:与最后一回合的 TURN 同分区保序。中继 END 可能越过广播上的 TURN,
    // gate 收尾后把那一帧丢掉,观众就看不到最后一回合(§15.4)。
    BattleRoomManagerTestAccess::Abort(battleId);
    frames = TakeFrames();
    ASSERT_EQ(1u, frames.size());
    ExpectBroadcastRecord(frames[0], battleId);
    EXPECT_EQ(contracts::kafka::SPECTATE_FRAME_END, ParseFrame(frames[0]).kind());
}

// Match 判 ABORT:没升档时每台中继 gate 各一帧 END,升过档只发广播一帧(编好的 166,reason 与 L0 同值),不要求房间有直连观众;
// 房间没了就没有第二帧;从没开过通道的房间不发。
TEST_F(BattleObserverContract, EndFrameReachesEveryChannelOnceWithDirectObserverReason) {
    ASSERT_NO_FATAL_FAILURE(Create());
    ASSERT_EQ(0u, Attach(battleId, kRelayGate, kGateInstance).error_message().id());
    ASSERT_EQ(0u, Attach(battleId, kOtherRelayGate, kOtherGateInstance).error_message().id());
    ASSERT_NO_FATAL_FAILURE(DriveOneRound(battleId));
    const auto turnFrames = TakeFrames();
    ASSERT_EQ(4u, turnFrames.size()); // 两帧 STATE + 两帧 TURN
    const auto lastTurnRound = ParseFrame(turnFrames.back()).round_index();

    BattleRoomManagerTestAccess::Abort(battleId);
    auto frames = TakeFrames();
    ASSERT_EQ(2u, frames.size());
    ExpectRelayRecord(frames[0], battleId, kRelayGate, kGateInstance);
    ExpectRelayRecord(frames[1], battleId, kOtherRelayGate, kOtherGateInstance);
    for (const auto& record : frames) {
        const auto frame = ParseFrame(record);
        EXPECT_EQ(contracts::kafka::SPECTATE_FRAME_END, frame.kind());
        EXPECT_GE(frame.round_index(), lastTurnRound);
        const auto end = ParseClientFrame<SpectateEndS2C>(frame, BattleClientPlayerNotifySpectateEndMessageId);
        EXPECT_EQ(battleId, end.battle_id());
        EXPECT_EQ(::SPECTATE_END_BATTLE_ABORTED, end.reason());
        EXPECT_EQ(::BATTLE_OUTCOME_ONGOING, end.outcome());
    }
    BattleRoomManagerTestAccess::Abort(battleId);
    EXPECT_TRUE(TakeFrames().empty());

    const auto promotedBattle = nextBattleId.fetch_add(1, std::memory_order_relaxed);
    ASSERT_NO_FATAL_FAILURE(CreateExtraRoom(promotedBattle, ::SPECTATE_VISIBILITY_PUBLIC));
    ASSERT_EQ(0u, Promote(promotedBattle).error_message().id());
    (void)TakeFrames();
    BattleRoomManagerTestAccess::Abort(promotedBattle);
    frames = TakeFrames();
    ASSERT_EQ(1u, frames.size());
    ExpectBroadcastRecord(frames[0], promotedBattle);
    EXPECT_EQ(contracts::kafka::SPECTATE_FRAME_END, ParseFrame(frames[0]).kind());

    const auto quietBattle = nextBattleId.fetch_add(1, std::memory_order_relaxed);
    ASSERT_NO_FATAL_FAILURE(CreateExtraRoom(quietBattle, ::SPECTATE_VISIBILITY_PUBLIC));
    BattleRoomManagerTestAccess::Abort(quietBattle);
    EXPECT_TRUE(TakeFrames().empty());
}

// L0 直连与中继共用同一份观众帧:中继帧里的客户端信封加上直连分帧,必须与直连观众收到的字节逐字节相同。
TEST_F(BattleObserverContract, DirectObserverAndRelayGateShareTheSameSpectatorEnvelope) {
    // 回环连接先于建房打开,理由同 SpectatorFrameEncodedOnceReachesEveryDirectObserverIntact
    LoopbackDirectConnection direct(*loop);
    ASSERT_TRUE(direct.Open("spectator_shared"));
    const auto edge = std::make_shared<BattleClientEdge>();
    const ClientEdgeBinding binding(*edge);
    ASSERT_NO_FATAL_FAILURE(Create());
    const auto observer = OriginalFor(kFillerObserverBase, FillerOperation(0));
    ASSERT_EQ(0u, AddError(observer));
    ASSERT_TRUE(manager().AttachDirectConnection(battleId, observer.observer_player_id(), ::BATTLE_TICKET_ROLE_OBSERVER,
                                                 direct.ServerSide(), nullptr, observer.spectator_operation_id()));
    ASSERT_EQ(0u, Attach(battleId, kRelayGate, kGateInstance).error_message().id());
    (void)TakeFrames();

    ASSERT_NO_FATAL_FAILURE(DriveOneRound(battleId));
    const auto frames = TakeFrames();
    ASSERT_EQ(1u, frames.size());
    ::MessageContent envelope;
    ASSERT_TRUE(envelope.ParseFromString(ParseFrame(frames[0]).client_frame()));
    EXPECT_EQ(BattleClientPlayerNotifySpectateTurnResultMessageId, envelope.message_id());
    muduo::net::Buffer framed;
    ProtobufCodec::fillEmptyBuffer(&framed, envelope);
    const std::string expected = framed.retrieveAllAsString();

    ASSERT_TRUE(DriveLoopUntil(*loop, [&] { return direct.ClientReceived().size() >= expected.size(); }));
    EXPECT_EQ(expected, direct.ClientReceived());
    BattleRoomManagerTestAccess::Abort(battleId);
}

// 帧没发出去只计数:挂接照常成功,回合照常推进,不重试;下一帧带全量状态,自愈。
TEST_F(BattleObserverContract, RefusedSpectateFramesNeitherFailAttachNorBlockRounds) {
    ASSERT_NO_FATAL_FAILURE(Create());
    spectateSinkAccepts = false;
    const auto attached = Attach(battleId, kRelayGate, kGateInstance);
    EXPECT_EQ(0u, attached.error_message().id());
    EXPECT_EQ(kInstance, attached.battle_instance_id());
    EXPECT_EQ(1u, TakeFrames().size());

    ASSERT_NO_FATAL_FAILURE(DriveOneRound(battleId));
    const auto refused = TakeFrames();
    ASSERT_EQ(1u, refused.size());

    spectateSinkAccepts = true;
    ASSERT_NO_FATAL_FAILURE(DriveOneRound(battleId));
    const auto healed = TakeFrames();
    ASSERT_EQ(1u, healed.size());
    EXPECT_EQ(ParseFrame(refused[0]).round_index() + 1, ParseFrame(healed[0]).round_index());
}

// 停机时还在打的房间此后不会再有任何一帧:每条通道各收一帧 166 SOURCE_LOST(升过档的只走广播),outcome 未知,
// L0 观众随之清退(取消证明照常给)。不发 ABORTED:作废只能由 Match 的持久 ABORT 宣布。房间留在表里等 Match 判决,
// 心跳随 END 停掉(2026-11-05 第二轮评审定,两版同口径)。
TEST_F(BattleObserverContract, ShutdownTellsEveryChannelTheSourceIsLostForRoomsStillInProgress) {
    ASSERT_NO_FATAL_FAILURE(Create());
    const auto observer = Original(kFirstOperation);
    ASSERT_EQ(0u, AddError(observer));
    ASSERT_EQ(0u, Attach(battleId, kRelayGate, kGateInstance).error_message().id());
    const auto promotedBattle = nextBattleId.fetch_add(1, std::memory_order_relaxed);
    ASSERT_NO_FATAL_FAILURE(CreateExtraRoom(promotedBattle, ::SPECTATE_VISIBILITY_PUBLIC));
    ASSERT_EQ(0u, Promote(promotedBattle).error_message().id());
    (void)TakeFrames();

    manager().BeginRoomShutdown("unit_shutdown");

    const auto frames = TakeFrames();
    ASSERT_EQ(2u, frames.size());
    std::map<uint64_t, battle_spectate_relay::FrameRecord> byBattle;
    for (const auto& record : frames) {
        const auto frame = ParseFrame(record);
        byBattle.emplace(frame.battle_id(), record);
        EXPECT_EQ(contracts::kafka::SPECTATE_FRAME_END, frame.kind());
        const auto end = ParseClientFrame<SpectateEndS2C>(frame, BattleClientPlayerNotifySpectateEndMessageId);
        EXPECT_EQ(::SPECTATE_END_SOURCE_LOST, end.reason());
        EXPECT_EQ(::BATTLE_OUTCOME_ONGOING, end.outcome());
    }
    ASSERT_EQ(1u, byBattle.count(battleId));
    ASSERT_EQ(1u, byBattle.count(promotedBattle));
    ExpectRelayRecord(byBattle.at(battleId), battleId, kRelayGate, kGateInstance);
    ExpectBroadcastRecord(byBattle.at(promotedBattle), promotedBattle);
    EXPECT_EQ(OBSERVER_ADMISSION_ABSENT, Query(observer)) << "L0 观众随 END 清退";
    EXPECT_TRUE(Remove(observer).cancelled());
    EXPECT_EQ(BATTLE_CREATION_PRESENT, CreationState().state()) << "房间留在表里等 Match 判决";
    BattleRoomManagerTestAccess::PumpSpectateKeepalive(std::chrono::steady_clock::now() + std::chrono::hours(1),
                                                       TimeSystem::NowMillisecondsUTC());
    EXPECT_TRUE(TakeFrames().empty()) << "END 之后不再出心跳";
}

// 停机排空之后房间已冻结:新观众、新挂的 gate 与升档一律回 kServiceUnavailable,不登记、不发帧;同 op 重放回首次拒绝码;
// 取消证明照常给(match 关原件要它);房间不存在仍回 kEntityIsNull,match 据此懒剔除索引(R2-BATTLE 一般-2)。
TEST_F(BattleObserverContract, ShutdownClosesSpectateAdmission) {
    ASSERT_NO_FATAL_FAILURE(Create());
    ASSERT_EQ(0u, Attach(battleId, kRelayGate, kGateInstance).error_message().id());
    manager().BeginRoomShutdown("unit_shutdown");
    (void)TakeFrames();

    const auto late = Original(kFirstOperation);
    EXPECT_EQ(static_cast<uint32_t>(::kServiceUnavailable), AddError(late));
    EXPECT_EQ(static_cast<uint32_t>(::kServiceUnavailable), AddError(late)) << "同 op 重放回首次拒绝码";
    EXPECT_EQ(OBSERVER_ADMISSION_ABSENT, Query(late));
    EXPECT_TRUE(Remove(late).cancelled());
    EXPECT_EQ(static_cast<uint32_t>(::kServiceUnavailable),
              Attach(battleId, kOtherRelayGate, kOtherGateInstance).error_message().id());
    EXPECT_EQ(static_cast<uint32_t>(::kServiceUnavailable), Promote(battleId).error_message().id());
    EXPECT_TRUE(TakeFrames().empty());
    const auto absent = nextBattleId.fetch_add(1, std::memory_order_relaxed);
    EXPECT_EQ(static_cast<uint32_t>(::kEntityIsNull), Attach(absent, kRelayGate, kGateInstance).error_message().id());
}

// 停机时已算出终局、还在等 Match 决定的房间不发 END:排空窗口内拿到决定就照常发真结局,所以心跳继续;
// 拆除前(StopSqlOutcomes)之后再也拿不到决定,心跳停掉,gate 按空闲超时收尾。StopSqlOutcomes 留下的停止闸
// 只升不降,放在独立子进程里,不影响后面的用例。
TEST_F(BattleObserverContract, ShutdownKeepsUndecidedOutcomeRoomsOnKeepaliveUntilTeardown) {
    ASSERT_NO_FATAL_FAILURE(AssertInFreshOutcomeProcess([&] {
        auto creation = OriginalCreation();
        for (auto& player : *creation.mutable_players()) {
            player.set_max_health(1);
            player.mutable_base_attributes()->set_health(1);
        }
        CreateBattleResponse created;
        manager().HandleCreateBattle(creation, created);
        ASSERT_EQ(0u, created.error_message().id());
        ASSERT_EQ(0u, Attach(battleId, kRelayGate, kGateInstance).error_message().id());
        ASSERT_NO_FATAL_FAILURE(DriveOneRound(battleId));
        (void)TakeFrames();

        manager().BeginRoomShutdown("unit_shutdown");
        EXPECT_TRUE(TakeFrames().empty()) << "终局还在等决定,不能抢先收尾";
        const auto later = std::chrono::steady_clock::now() + node::kafka::kSpectateChannelKeepalive;
        BattleRoomManagerTestAccess::PumpSpectateKeepalive(later, TimeSystem::NowMillisecondsUTC());
        const auto frames = TakeFrames();
        ASSERT_EQ(1u, frames.size());
        EXPECT_EQ(contracts::kafka::SPECTATE_FRAME_STATE, ParseFrame(frames[0]).kind());

        manager().StopSqlOutcomes();
        BattleRoomManagerTestAccess::PumpSpectateKeepalive(later + node::kafka::kSpectateChannelKeepalive,
                                                           TimeSystem::NowMillisecondsUTC());
        EXPECT_TRUE(TakeFrames().empty()) << "拆除之后不再续命";
    }));
}

// 开了通道的房间距上一次全通道发帧满心跳间隔就补一帧 STATE:手动回合等满 25 s、或在等结果回执时,gate 都不会误判源站失联。
// 回合帧刷新心跳起点;过了作废期限 + gate 的期限宽限就不再发(gate 已按期限收尾),本场移出名单(R2-BATTLE 一般-1)。
TEST_F(BattleObserverContract, ChannelKeepaliveRepublishesStateAfterTheKeepaliveInterval) {
    ASSERT_NO_FATAL_FAILURE(Create());
    const auto beforeAttach = std::chrono::steady_clock::now();
    ASSERT_EQ(0u, Attach(battleId, kRelayGate, kGateInstance).error_message().id());
    const auto afterAttach = std::chrono::steady_clock::now();
    (void)TakeFrames();
    const auto keepalive = node::kafka::kSpectateChannelKeepalive;
    const auto nowMs = TimeSystem::NowMillisecondsUTC();

    BattleRoomManagerTestAccess::PumpSpectateKeepalive(beforeAttach + keepalive - std::chrono::milliseconds(1), nowMs);
    EXPECT_TRUE(TakeFrames().empty()) << "间隔还没到";
    BattleRoomManagerTestAccess::PumpSpectateKeepalive(afterAttach + keepalive, nowMs);
    auto frames = TakeFrames();
    ASSERT_EQ(1u, frames.size());
    ExpectRelayRecord(frames[0], battleId, kRelayGate, kGateInstance);
    EXPECT_EQ(contracts::kafka::SPECTATE_FRAME_STATE, ParseFrame(frames[0]).kind());
    BattleRoomManagerTestAccess::PumpSpectateKeepalive(afterAttach + keepalive, nowMs);
    EXPECT_TRUE(TakeFrames().empty()) << "刚发过心跳";

    const auto beforeTurn = std::chrono::steady_clock::now();
    ASSERT_NO_FATAL_FAILURE(DriveOneRound(battleId));
    const auto afterTurn = std::chrono::steady_clock::now();
    ASSERT_EQ(1u, TakeFrames().size());
    BattleRoomManagerTestAccess::PumpSpectateKeepalive(beforeTurn + keepalive - std::chrono::milliseconds(1), nowMs);
    EXPECT_TRUE(TakeFrames().empty()) << "回合帧刷新了心跳起点";
    BattleRoomManagerTestAccess::PumpSpectateKeepalive(afterTurn + keepalive, nowMs);
    EXPECT_EQ(1u, TakeFrames().size());

    const auto pastDeadline = originalNowMs + 180000 + node::kafka::kSpectateDeadlineGraceMs;
    BattleRoomManagerTestAccess::PumpSpectateKeepalive(afterTurn + 10 * keepalive, pastDeadline);
    EXPECT_TRUE(TakeFrames().empty()) << "过了期限宽限,gate 已按期限收尾";
    BattleRoomManagerTestAccess::PumpSpectateKeepalive(afterTurn + 20 * keepalive, nowMs);
    EXPECT_TRUE(TakeFrames().empty()) << "移出名单后不会再发";
}

// 等结果回执期间(最后一回合已结算,TURN 与 END 等 Match 决定)心跳照常:帧是冻结的可见状态,不泄露终局;升档之后只走广播;
// 拿到 COMPLETE 时最后一回合的 TURN 先于 END,且都只走广播;房间删掉之后不再出心跳(R2-BATTLE 一般-1 与测试缺口)。
TEST_F(BattleObserverContract, OutcomeWaitKeepaliveCarriesFrozenStateAndPromotedCompleteOnlyBroadcasts) {
    auto creation = OriginalCreation();
    for (auto& player : *creation.mutable_players()) {
        player.set_max_health(1);
        player.mutable_base_attributes()->set_health(1);
    }
    CreateBattleResponse created;
    manager().HandleCreateBattle(creation, created);
    ASSERT_EQ(0u, created.error_message().id());
    ASSERT_EQ(0u, Attach(battleId, kRelayGate, kGateInstance).error_message().id());
    const auto afterAttach = std::chrono::steady_clock::now();
    (void)TakeFrames();
    ASSERT_NO_FATAL_FAILURE(DriveOneRound(battleId));
    ASSERT_TRUE(TakeFrames().empty()) << "拿到决定之前不公布最后一回合";
    const auto keepalive = node::kafka::kSpectateChannelKeepalive;
    const auto nowMs = TimeSystem::NowMillisecondsUTC();

    BattleRoomManagerTestAccess::PumpSpectateKeepalive(afterAttach + keepalive, nowMs);
    auto frames = TakeFrames();
    ASSERT_EQ(1u, frames.size());
    ExpectRelayRecord(frames[0], battleId, kRelayGate, kGateInstance);
    const auto heartbeat = ParseFrame(frames[0]);
    ASSERT_EQ(contracts::kafka::SPECTATE_FRAME_STATE, heartbeat.kind());
    const auto frozen = ParseClientFrame<SpectateStateS2C>(heartbeat, BattleClientPlayerNotifySpectateStateMessageId);
    EXPECT_EQ(::BATTLE_OUTCOME_ONGOING, frozen.state().outcome());
    EXPECT_EQ(2, frozen.state().actors_size());
    for (const auto& actor : frozen.state().actors()) EXPECT_FALSE(actor.is_dead());

    ASSERT_EQ(0u, Promote(battleId).error_message().id());
    const auto afterPromote = std::chrono::steady_clock::now();
    frames = TakeFrames();
    ASSERT_EQ(1u, frames.size());
    ExpectBroadcastRecord(frames[0], battleId);
    BattleRoomManagerTestAccess::PumpSpectateKeepalive(afterPromote + keepalive, nowMs);
    frames = TakeFrames();
    ASSERT_EQ(1u, frames.size()) << "升档之后心跳只走广播";
    ExpectBroadcastRecord(frames[0], battleId);

    ASSERT_TRUE(BattleRoomManagerTestAccess::Complete(battleId));
    frames = TakeFrames();
    ASSERT_EQ(2u, frames.size());
    ExpectBroadcastRecord(frames[0], battleId);
    EXPECT_EQ(contracts::kafka::SPECTATE_FRAME_TURN, ParseFrame(frames[0]).kind());
    ExpectBroadcastRecord(frames[1], battleId);
    EXPECT_EQ(contracts::kafka::SPECTATE_FRAME_END, ParseFrame(frames[1]).kind());
    BattleRoomManagerTestAccess::PumpSpectateKeepalive(afterPromote + 10 * keepalive, nowMs);
    EXPECT_TRUE(TakeFrames().empty()) << "房间已删,不再出心跳";
}

// 等结果回执期间,终局已算出但还没拿到决定:最后一回合的 TURN 不提前发,新挂的 gate 收到的 STATE 是冻结的可见状态,
// 不提前泄露结果(与 L0 首帧同口径)。1 点气血一回合分出胜负;测试里没有 match 可连,房间一直等着,所以放在独立子进程里。
TEST_F(BattleObserverContract, RelayStateFrameDuringOutcomeWaitDoesNotLeakTerminalResult) {
    ASSERT_NO_FATAL_FAILURE(AssertInFreshOutcomeProcess([&] {
        ObserverFixtureEnvironment environment("MMORPG_MATCH_OUTCOME_SECRET_BATTLE", "12345678901234567890123456789012");
        auto creation = OriginalCreation();
        for (auto& player : *creation.mutable_players()) {
            player.set_max_health(1);
            player.mutable_base_attributes()->set_health(1);
        }
        CreateBattleResponse created;
        manager().HandleCreateBattle(creation, created);
        ASSERT_EQ(0u, created.error_message().id());
        ASSERT_EQ(0u, Attach(battleId, kRelayGate, kGateInstance).error_message().id());
        (void)TakeFrames();

        ASSERT_NO_FATAL_FAILURE(DriveOneRound(battleId));
        EXPECT_TRUE(TakeFrames().empty());

        ASSERT_EQ(0u, Attach(battleId, kOtherRelayGate, kOtherGateInstance).error_message().id());
        const auto frames = TakeFrames();
        ASSERT_EQ(1u, frames.size());
        ExpectRelayRecord(frames[0], battleId, kOtherRelayGate, kOtherGateInstance);
        const auto frame = ParseFrame(frames[0]);
        EXPECT_EQ(contracts::kafka::SPECTATE_FRAME_STATE, frame.kind());
        const auto state = ParseClientFrame<SpectateStateS2C>(frame, BattleClientPlayerNotifySpectateStateMessageId);
        EXPECT_EQ(::BATTLE_OUTCOME_ONGOING, state.state().outcome());
        EXPECT_EQ(2, state.state().actors_size());
        for (const auto& actor : state.state().actors()) EXPECT_FALSE(actor.is_dead());
    }));
}

// 「0 = 硬上限」的规则只在直连面:节点观众席配额经 SetClientEdge 取同一个值。
TEST_F(BattleObserverContract, ClientEdgeEffectiveMaxConnectionsFallsBackToHardCap) {
    const auto edge = std::make_shared<BattleClientEdge>();
    gNodeConfigManager.GetBaseDeployConfig().set_battle_max_connections(0);
    EXPECT_EQ(BattleClientEdge::kHardMaxConnections, edge->EffectiveMaxConnections());
    gNodeConfigManager.GetBaseDeployConfig().set_battle_max_connections(84);
    EXPECT_EQ(84u, edge->EffectiveMaxConnections());
}

// 解出终局请求里的回放正文(gzip → BattleReplay)。
::BattleReplay DecodeSentReplay(const match::CommitBattleOutcomeRequest& request) {
    ::BattleReplay replay;
    EXPECT_TRUE(request.has_replay());
    EXPECT_EQ(::BATTLE_REPLAY_CODEC_GZIP, request.replay().codec());
    const auto raw = turnbattle::GzipDecompress(request.replay().payload(), turnbattle::kMaxBattleReplayRawBytes);
    EXPECT_TRUE(raw.has_value());
    if (raw) {
        EXPECT_EQ(request.replay().raw_bytes(), raw->size());
        EXPECT_TRUE(replay.ParseFromString(*raw));
    }
    return replay;
}

// 战报回放(docs/design/battle-report-replay.md §6.2):原件让录才录,分出胜负的最后一回合也录进去,录的是观众版帧。
// 终局请求能发出去,就说明它与冻结时算的摘要一致:SendSqlOutcome 先比摘要再发,首次与重放都经 BuildOutcomeRequest 拼。
TEST_F(BattleObserverContract, ReplayRecordedOnlyWhenRequestedAndSentWithOutcome) {
    RouteOutcomesToFake();
    outcomeRoute.sendable = true;
    ASSERT_NO_FATAL_FAILURE(CreateDecidedOnFirstRound());
    ASSERT_NO_FATAL_FAILURE(DriveOneRound(battleId));
    ASSERT_EQ(1u, outcomeRoute.sent.size());
    EXPECT_FALSE(outcomeRoute.sent[0].request.has_replay()) << "原件没让录,终局请求不带回放";

    const auto recorded = nextBattleId.fetch_add(1, std::memory_order_relaxed);
    auto creation = OriginalCreation();
    creation.set_battle_id(recorded);
    creation.set_record_replay(true);
    for (auto& player : *creation.mutable_players()) {
        player.set_max_health(1);
        player.mutable_base_attributes()->set_health(1);
    }
    CreateBattleResponse created;
    manager().HandleCreateBattle(creation, created);
    ASSERT_EQ(0u, created.error_message().id());
    ASSERT_NO_FATAL_FAILURE(DriveOneRound(recorded));
    ASSERT_EQ(2u, outcomeRoute.sent.size());
    const auto& request = outcomeRoute.sent[1].request;
    EXPECT_EQ(recorded, request.battle_id());
    const auto replay = DecodeSentReplay(request);
    EXPECT_EQ(recorded, replay.battle_id());
    EXPECT_EQ(static_cast<uint32_t>(::match::MATCH_MODE_1V1), replay.match_mode());
    EXPECT_EQ(2, replay.start_state().actors_size());
    EXPECT_EQ(0u, replay.start_state().action_deadline_ms());
    ASSERT_EQ(1, replay.rounds_size()) << "分出胜负的最后一回合也录";
    EXPECT_EQ(::BATTLE_REPLAY_END_FINISHED, replay.end_reason());
    EXPECT_NE(::BATTLE_OUTCOME_ONGOING, replay.outcome());
    EXPECT_FALSE(replay.truncated());
    const auto& state = replay.rounds(0).state();
    EXPECT_EQ(0, state.self_items_size()) << "观众版:不带道具余量";
    for (const auto& actor : state.actors()) {
        EXPECT_EQ(0, actor.skill_cooldown_rounds_size()) << "观众版:不带冷却";
        EXPECT_FALSE(actor.has_combat()) << "观众版:不带装备概率";
        EXPECT_FALSE(actor.has_support_effects()) << "录像观众版:不带人物私有来源";
    }
}

// 整场期限到、强制判平:没有最后一回合帧,战报记 DEADLINE_DRAW 与强制结束那一刻的状态。
TEST_F(BattleObserverContract, ReplayDeadlineDrawRecordsFinalState) {
    RouteOutcomesToFake();
    outcomeRoute.sendable = true;
    auto creation = OriginalCreation();
    creation.set_record_replay(true);
    CreateBattleResponse created;
    manager().HandleCreateBattle(creation, created);
    ASSERT_EQ(0u, created.error_message().id());
    BattleRoomManagerTestAccess::ForceDeadline(battleId);
    ASSERT_EQ(1u, outcomeRoute.sent.size());
    const auto replay = DecodeSentReplay(outcomeRoute.sent[0].request);
    EXPECT_EQ(::BATTLE_REPLAY_END_DEADLINE_DRAW, replay.end_reason());
    EXPECT_EQ(::BATTLE_OUTCOME_DRAW, replay.outcome());
    EXPECT_EQ(0, replay.rounds_size());
    ASSERT_TRUE(replay.has_final_state());
    EXPECT_EQ(2, replay.final_state().actors_size());
    EXPECT_EQ(0u, replay.final_state().action_deadline_ms());
    for (const auto& actor : replay.final_state().actors()) EXPECT_FALSE(actor.has_support_effects());
}

// 终局原件(含战报回放)只冻结一次:失败重放按冻结摘要重签,正文与回放逐字节一致且两次签名都通过验签(§6.3)。
TEST_F(BattleObserverContract, ReplayOutcomeRetriesReuseFrozenBodyAndPassVerify) {
    RouteOutcomesToFake();
    outcomeRoute.sendable = true;
    auto creation = OriginalCreation();
    creation.set_record_replay(true);
    for (auto& player : *creation.mutable_players()) {
        player.set_max_health(1);
        player.mutable_base_attributes()->set_health(1);
    }
    CreateBattleResponse created;
    manager().HandleCreateBattle(creation, created);
    ASSERT_EQ(0u, created.error_message().id());
    ASSERT_NO_FATAL_FAILURE(DriveOneRound(battleId));
    ASSERT_EQ(1u, outcomeRoute.sent.size());

    ASSERT_NO_FATAL_FAILURE(FailOutcome(0));
    BattleRoomManagerTestAccess::MakeOutcomeDue(battleId);
    BattleRoomManagerTestAccess::PumpSqlOutcomes();
    ASSERT_EQ(2u, outcomeRoute.sent.size());

    const auto& first = outcomeRoute.sent[0].request;
    const auto& second = outcomeRoute.sent[1].request;
    EXPECT_EQ(first.raw_result_payload(), second.raw_result_payload());
    EXPECT_EQ(first.replay().SerializeAsString(), second.replay().SerializeAsString());
    EXPECT_EQ(service_call_auth::Digest(first), service_call_auth::Digest(second));
    const uint64_t nowMs = TimeSystem::NowMillisecondsUTC();
    EXPECT_TRUE(service_call_auth::Verify("/match.MatchInternal/CommitBattleOutcome", first, first.auth(), "battle", kOutcomeSecret, nowMs));
    EXPECT_TRUE(service_call_auth::Verify("/match.MatchInternal/CommitBattleOutcome", second, second.auth(), "battle", kOutcomeSecret, nowMs));
}

TEST_F(BattleObserverContract, SqlOutcomeSendsPerPumpResolvesDefaultValidAndInvalidEnvValues) {
    bool valid = false;
    EXPECT_EQ(BattleRoomManager::kDefaultSqlOutcomeSendsPerPump,
              BattleRoomManager::ResolveSqlOutcomeSendsPerPump("", &valid));
    EXPECT_TRUE(valid);

    EXPECT_EQ(1u, BattleRoomManager::ResolveSqlOutcomeSendsPerPump("1", &valid));
    EXPECT_TRUE(valid);
    EXPECT_EQ(128u, BattleRoomManager::ResolveSqlOutcomeSendsPerPump("128", &valid));
    EXPECT_TRUE(valid);
    EXPECT_EQ(BattleRoomManager::kMaxSqlOutcomeSendsPerPump,
              BattleRoomManager::ResolveSqlOutcomeSendsPerPump("1024", &valid));
    EXPECT_TRUE(valid);

    for (const std::string_view bad : {"0", "1025", "-5", "abc", "64x", " 64"}) {
        valid = true;
        EXPECT_EQ(BattleRoomManager::kDefaultSqlOutcomeSendsPerPump,
                  BattleRoomManager::ResolveSqlOutcomeSendsPerPump(bad, &valid)) << bad;
        EXPECT_FALSE(valid) << bad;
    }
}
} // namespace

TEST_F(BattleObserverContract, SupportSourcesArePrivateForOwnerAndRemovedFromObserverReplayProjection) {
    BattleStateS2C original;
    for (const uint64_t id : {101u, 102u}) {
        auto* actor = original.add_actors(); actor->set_actor_id(id);
        actor->mutable_support_effects()->mutable_healing()->set_complete(true);
        actor->mutable_support_effects()->mutable_healing()->add_sources()->set_item_id(900 + id);
    }
    auto* pet = original.add_actors(); pet->set_actor_id(1001); pet->set_owner_player_id(101);
    pet->mutable_support_effects()->mutable_healing()->set_complete(true);
    auto self = original; BattleRoomManagerTestAccess::RedactSupport(self, 101);
    EXPECT_TRUE(self.actors(0).has_support_effects());
    EXPECT_FALSE(self.actors(1).has_support_effects()); EXPECT_FALSE(self.actors(2).has_support_effects());
    auto observer = original; BattleRoomManagerTestAccess::RedactSupport(observer, 0);
    for (const auto& actor : observer.actors()) EXPECT_FALSE(actor.has_support_effects());
}

// 被动 / 追击 / 开场技能清单与技能等级只留给本人与本人宝宝;逐技能禁用原因脱敏时一律清掉,
// 再由 FillSelfItems 只给本人回填(docs/design/battle-skill-cast-verdict.md)。
TEST_F(BattleObserverContract, RuntimeSkillsAndRanksStayWithOwnUnitsAndBlockReasonsAreAlwaysRedacted) {
    BattleStateS2C original;
    for (const uint64_t id : {101u, 102u}) {
        auto* actor = original.add_actors(); actor->set_actor_id(id);
        actor->add_skill_table_ids(10002);
        actor->add_runtime_skills(13005);
        (*actor->mutable_skill_ranks())[10002] = 3;
        (*actor->mutable_skill_block_reasons())[10002] = BATTLE_SKILL_BLOCK_MANA;
    }
    auto* pet = original.add_actors(); pet->set_actor_id(1001); pet->set_owner_player_id(101);
    pet->add_runtime_skills(13006);
    (*pet->mutable_skill_ranks())[13006] = 2;
    (*pet->mutable_skill_block_reasons())[13001] = BATTLE_SKILL_BLOCK_SEALED_MAGIC;

    auto self = original; BattleRoomManagerTestAccess::RedactSupport(self, 101);
    EXPECT_EQ(self.actors(0).runtime_skills_size(), 1);
    EXPECT_EQ(self.actors(1).runtime_skills_size(), 0);
    EXPECT_EQ(self.actors(2).runtime_skills_size(), 1);
    EXPECT_EQ(self.actors(0).skill_ranks_size(), 1);
    EXPECT_EQ(self.actors(1).skill_ranks_size(), 0);
    EXPECT_EQ(self.actors(2).skill_ranks_size(), 1);
    // 技能清单本身是公开信息(战报公开配装摘要同样列出),不随脱敏清掉
    EXPECT_EQ(self.actors(1).skill_table_ids_size(), 1);
    for (const auto& actor : self.actors()) EXPECT_EQ(actor.skill_block_reasons_size(), 0) << actor.actor_id();

    auto observer = original; BattleRoomManagerTestAccess::RedactSupport(observer, 0);
    for (const auto& actor : observer.actors()) {
        EXPECT_EQ(actor.runtime_skills_size(), 0) << actor.actor_id();
        EXPECT_EQ(actor.skill_ranks_size(), 0) << actor.actor_id();
        EXPECT_EQ(actor.skill_block_reasons_size(), 0) << actor.actor_id();
    }
}

// ---- 按战斗表指纹选 provider(docs/design/config-table-hot-reload.md §8.4)----
// 指纹用自造的字符串:这里只验「按指纹找哪一套」和保留期,不关心表里有什么。
// warn / enforce 的判定模式每个进程只读一次配置,单测里切不了,不在这里覆盖。

TEST_F(BattleObserverContract, TableProviderIsChosenByTheFingerprintTheRequestCarries) {
    const std::shared_ptr<turnbattle::BattleDataProvider> older = std::make_shared<turnbattle::TableBattleDataProvider>();
    const std::shared_ptr<turnbattle::BattleDataProvider> newer = std::make_shared<turnbattle::TableBattleDataProvider>();
    manager().RegisterTableProvider("fp-older", older);
    manager().RegisterTableProvider("fp-newer", newer); // 相当于热更提交:fp-older 退下来,进保留表

    CreateBattleRequest request;
    std::string matched;

    request.set_table_fingerprint("fp-older"); // 还没切过来的 scene 带的是旧指纹
    EXPECT_EQ(older, BattleRoomManagerTestAccess::ResolveProvider(request, matched));
    EXPECT_EQ("fp-older", matched);

    request.set_table_fingerprint("fp-newer");
    EXPECT_EQ(newer, BattleRoomManagerTestAccess::ResolveProvider(request, matched));
    EXPECT_EQ("fp-newer", matched);

    // 请求本身没带:取第一个带了指纹的玩家快照
    request.clear_table_fingerprint();
    request.add_players();
    request.add_players()->set_table_fingerprint("fp-older");
    EXPECT_EQ(older, BattleRoomManagerTestAccess::ResolveProvider(request, matched));
    EXPECT_EQ("fp-older", matched);

    // 谁都没带:用现役的
    request.clear_players();
    EXPECT_EQ(newer, BattleRoomManagerTestAccess::ResolveProvider(request, matched));
    EXPECT_EQ("fp-newer", matched);

    // 带了一个本节点没有的指纹:退回现役的,matched 报现役指纹,不一致留给后面的 warn / enforce 判定
    request.set_table_fingerprint("fp-unknown");
    EXPECT_EQ(newer, BattleRoomManagerTestAccess::ResolveProvider(request, matched));
    EXPECT_EQ("fp-newer", matched);
}

TEST_F(BattleObserverContract, RetiredTableProviderLeavesThePoolAfterRetentionButItsRoomKeepsIt) {
    const auto now = std::make_shared<std::chrono::steady_clock::time_point>();
    BattleRoomManagerTestAccess::SetProviderClock([now] { return *now; });

    std::shared_ptr<turnbattle::BattleDataProvider> older = std::make_shared<turnbattle::TableBattleDataProvider>();
    const std::weak_ptr<turnbattle::BattleDataProvider> olderAlive = older;
    manager().RegisterTableProvider("fp-older", older);
    manager().RegisterTableProvider("fp-newer", std::make_shared<turnbattle::TableBattleDataProvider>());
    older.reset(); // 之后只有管理器的保留表和下面那间房拿着它

    // 切换窗口里,还没切过来的 scene 带着旧指纹开了一局
    auto creation = OriginalCreation();
    creation.set_table_fingerprint("fp-older");
    CreateBattleResponse created;
    manager().HandleCreateBattle(creation, created);
    ASSERT_EQ(0u, created.error_message().id());

    CreateBattleRequest probe;
    probe.set_table_fingerprint("fp-older");
    std::string matched;

    *now += BattleRoomManagerTestAccess::kTableProviderRetention - std::chrono::milliseconds(1);
    BattleRoomManagerTestAccess::ResolveProvider(probe, matched);
    EXPECT_EQ("fp-older", matched) << "差 1 毫秒不到期,保留表里还找得到";
    EXPECT_TRUE(BattleRoomManagerTestAccess::HoldsProvider("fp-older"));

    // 到期:保留表放手,之后带旧指纹的请求只能退回现役那一套
    *now += std::chrono::milliseconds(1);
    BattleRoomManagerTestAccess::ResolveProvider(probe, matched);
    EXPECT_EQ("fp-newer", matched);
    EXPECT_FALSE(BattleRoomManagerTestAccess::HoldsProvider("fp-older"));
    EXPECT_TRUE(BattleRoomManagerTestAccess::HoldsProvider("fp-newer")) << "现役的不受保留期限制";

    // 那一局还在打:房间自己拿着开局时的那一套,清房才放
    EXPECT_FALSE(olderAlive.expired());
    BattleRoomManagerTestAccess::EraseAllRooms();
    EXPECT_TRUE(olderAlive.expired());
}

// ---- 未成年人到点断开战斗直连(docs/design/real-name-anti-addiction.md §5.4)----
// 截止时刻由 match 随 CreateBattle(参战者快照)与 AddObserver 带来,房间按人记下:票据按它封顶,到点关他的直连,
// 之后本场不再接受他握手;战斗照常进行。夹具没有可注入的墙钟:到点由 EnforceMinorPlayDeadlines 的显式时刻驱动
// (生产由房间定时器以墙钟调用);握手一侧的墙钟判定只用「离现在还远」与「已经过去」两种截止时刻,不卡边界
// (边界在 battle_minor_play_deadline_test.cpp)。用例里没有直连面,断开回调由用例直接调 DetachDirectConnection 模拟。

namespace {
using battle_minor_deadline::kCloseLeadMs;

// 经补签入口取一张票:票据载荷里的期限与落点分配包里的期限。签不出时记失败,两个都留 0。
struct IssuedTicketExpiry {
    uint64_t payloadMs = 0;
    uint64_t assignmentMs = 0;
};

IssuedTicketExpiry IssueTicketExpiry(const uint64_t battleId, const uint64_t playerId, const std::string& operation = {}) {
    IssueBattleTicketRequest request;
    request.set_battle_id(battleId);
    request.set_player_id(playerId);
    request.set_target_instance_id(kInstance);
    request.set_spectator_operation_id(operation);
    IssueBattleTicketResponse reply;
    BattleRoomManager::Instance().HandleIssueBattleTicket(request, reply);
    EXPECT_EQ(0u, reply.error_message().id()) << "player=" << playerId;
    BattleTicketPayload payload;
    EXPECT_TRUE(payload.ParseFromString(reply.assignment().token_payload()));
    return {payload.expire_at_ms(), reply.assignment().expire_at_ms()};
}

// 这条服务端侧连接已经被关(置成关闭中,或已销毁)。
bool DirectClosed(const LoopbackDirectConnection& direct) {
    const auto conn = direct.ServerSide();
    return !conn || !conn->connected();
}
}  // namespace

// 票据期限取房间作废期限与持票人直连服务截止时刻(截止时刻前 5 秒)里较早的一个;没有截止时刻的人不变。
// 参战者、观众、补签同一条规则(都走 BuildAssignment),落点分配包里的期限与票据载荷同值。
TEST_F(BattleObserverContract, MinorPlayDeadlineCapsEveryTicketAtTheEarlierOfRoomAndPlayDeadline) {
    auto creation = OriginalCreation();
    const uint64_t roomDeadlineMs = creation.deadline_ms();
    const uint64_t playDeadlineMs = originalNowMs + 60000;
    ASSERT_LT(playDeadlineMs, roomDeadlineMs);
    creation.mutable_players(0)->set_minor_play_deadline_ms(playDeadlineMs);
    CreateBattleResponse created;
    manager().HandleCreateBattle(creation, created);
    ASSERT_EQ(0u, created.error_message().id());

    const auto minor = IssueTicketExpiry(battleId, kFirstPlayer);
    EXPECT_EQ(playDeadlineMs - kCloseLeadMs, minor.payloadMs);
    EXPECT_EQ(minor.payloadMs, minor.assignmentMs);
    const auto adult = IssueTicketExpiry(battleId, kSecondPlayer);
    EXPECT_EQ(roomDeadlineMs, adult.payloadMs) << "没有截止时刻的人仍是房间作废期限";
    EXPECT_EQ(adult.payloadMs, adult.assignmentMs);

    auto minorObserver = Original(kFirstOperation);
    minorObserver.set_minor_play_deadline_ms(playDeadlineMs);
    ASSERT_EQ(0u, AddError(minorObserver));
    const auto adultObserver = OriginalFor(kFillerObserverBase, FillerOperation(0));
    ASSERT_EQ(0u, AddError(adultObserver));
    const auto watchingMinor = IssueTicketExpiry(battleId, kObserver, kFirstOperation);
    EXPECT_EQ(playDeadlineMs - kCloseLeadMs, watchingMinor.payloadMs);
    EXPECT_EQ(watchingMinor.payloadMs, watchingMinor.assignmentMs);
    EXPECT_EQ(roomDeadlineMs, IssueTicketExpiry(battleId, kFillerObserverBase, FillerOperation(0)).payloadMs);

    // 截止时刻晚于房间作废期限:票据不因它变长
    const auto laterBattle = nextBattleId.fetch_add(1, std::memory_order_relaxed);
    auto later = OriginalCreation();
    later.set_battle_id(laterBattle);
    later.mutable_players(0)->set_minor_play_deadline_ms(roomDeadlineMs + 3600000);
    CreateBattleResponse laterCreated;
    manager().HandleCreateBattle(later, laterCreated);
    ASSERT_EQ(0u, laterCreated.error_message().id());
    EXPECT_EQ(roomDeadlineMs, IssueTicketExpiry(laterBattle, kFirstPlayer).payloadMs);
}

// 到点只关未成年人那一条直连;之后他换新连接来握手被拒(同一张票、同一名玩家),对手的直连与重连都不受影响,
// 房间还在、回合照常结算。到点判定重复触发无害。
TEST_F(BattleObserverContract, MinorPlayDeadlineClosesOnlyThatPlayersDirectConnectionAndRefusesHisLaterHandshakes) {
    auto creation = OriginalCreation();
    const uint64_t playDeadlineMs = originalNowMs + 60000;
    const uint64_t closeAtMs = playDeadlineMs - kCloseLeadMs;
    creation.mutable_players(0)->set_minor_play_deadline_ms(playDeadlineMs);
    CreateBattleResponse created;
    manager().HandleCreateBattle(creation, created);
    ASSERT_EQ(0u, created.error_message().id());

    LoopbackDirectConnection minorDirect(*loop);
    LoopbackDirectConnection adultDirect(*loop);
    ASSERT_TRUE(minorDirect.Open("minor_direct"));
    ASSERT_TRUE(adultDirect.Open("adult_direct"));
    ASSERT_TRUE(manager().AttachDirectConnection(battleId, kFirstPlayer, ::BATTLE_TICKET_ROLE_PARTICIPANT,
                                                 minorDirect.ServerSide(), nullptr));
    ASSERT_TRUE(manager().AttachDirectConnection(battleId, kSecondPlayer, ::BATTLE_TICKET_ROLE_PARTICIPANT,
                                                 adultDirect.ServerSide(), nullptr));

    // 到点前一毫秒:谁都不关
    manager().EnforceMinorPlayDeadlines(battleId, closeAtMs - 1);
    EXPECT_FALSE(DirectClosed(minorDirect));
    EXPECT_FALSE(DirectClosed(adultDirect));

    // 到点:只关未成年人那一条
    manager().EnforceMinorPlayDeadlines(battleId, closeAtMs);
    EXPECT_TRUE(DirectClosed(minorDirect));
    EXPECT_FALSE(DirectClosed(adultDirect));
    EXPECT_TRUE(manager().OwnsDirectConnection(battleId, kSecondPlayer, ::BATTLE_TICKET_ROLE_PARTICIPANT,
                                               adultDirect.ServerSide(), {}));
    // 直连面的断开回调:照常解绑,与掉线同一处置
    manager().DetachDirectConnection(battleId, kFirstPlayer, minorDirect.ServerSide());

    // 之后握手被拒。墙钟此刻离他的截止时刻还有近一分钟:拒绝靠的是已截止标记,不随墙钟放开
    LoopbackDirectConnection minorRetry(*loop);
    ASSERT_TRUE(minorRetry.Open("minor_retry"));
    EXPECT_FALSE(manager().AttachDirectConnection(battleId, kFirstPlayer, ::BATTLE_TICKET_ROLE_PARTICIPANT,
                                                  minorRetry.ServerSide(), nullptr));
    EXPECT_FALSE(manager().OwnsDirectConnection(battleId, kFirstPlayer, ::BATTLE_TICKET_ROLE_PARTICIPANT,
                                                minorRetry.ServerSide(), {}));

    // 定时器早到 / 重复触发:无害,没有截止时刻的人永远不关
    manager().EnforceMinorPlayDeadlines(battleId, playDeadlineMs + 3600000);
    EXPECT_FALSE(DirectClosed(adultDirect));
    LoopbackDirectConnection adultRetry(*loop);
    ASSERT_TRUE(adultRetry.Open("adult_retry"));
    EXPECT_TRUE(manager().AttachDirectConnection(battleId, kSecondPlayer, ::BATTLE_TICKET_ROLE_PARTICIPANT,
                                                 adultRetry.ServerSide(), nullptr));

    // 战斗照常进行:房间还在,对手照常出手;他仍在参战名单上(胜负与结算不变),补签只拿得到到点就过期的票。
    // 他的角色此后按回合超时自动出手(现有掉线规则),这里不等回合定时器,也不替他发任何客户端请求。
    ASSERT_NO_FATAL_FAILURE(SetAuto(battleId, kSecondPlayer, true));
    EXPECT_EQ(closeAtMs, IssueTicketExpiry(battleId, kFirstPlayer).payloadMs);
    EXPECT_EQ(BATTLE_CREATION_PRESENT, CreationState().state());
}

// 建房时就已到点(开战恰好撞上截止前 5 秒):房间照建、对手照打,他从一开始就握不上手,拿到的票生来过期。
TEST_F(BattleObserverContract, MinorPlayDeadlineAlreadyReachedRefusesTheHandshakeFromTheStart) {
    LoopbackDirectConnection minorDirect(*loop);
    LoopbackDirectConnection adultDirect(*loop);
    ASSERT_TRUE(minorDirect.Open("minor_direct"));
    ASSERT_TRUE(adultDirect.Open("adult_direct"));

    auto creation = OriginalCreation();
    creation.mutable_players(0)->set_minor_play_deadline_ms(originalNowMs + 1000);
    ASSERT_LT(creation.players(0).minor_play_deadline_ms(), originalNowMs + kCloseLeadMs);
    CreateBattleResponse created;
    manager().HandleCreateBattle(creation, created);
    ASSERT_EQ(0u, created.error_message().id()) << "到点不影响建房:战斗照常进行";

    EXPECT_FALSE(manager().AttachDirectConnection(battleId, kFirstPlayer, ::BATTLE_TICKET_ROLE_PARTICIPANT,
                                                  minorDirect.ServerSide(), nullptr));
    const auto ticket = IssueTicketExpiry(battleId, kFirstPlayer);
    EXPECT_EQ(originalNowMs + 1000 - kCloseLeadMs, ticket.payloadMs);
    EXPECT_LT(ticket.payloadMs, originalNowMs) << "票据期限已在过去,直连面按过期拒绝";

    EXPECT_TRUE(manager().AttachDirectConnection(battleId, kSecondPlayer, ::BATTLE_TICKET_ROLE_PARTICIPANT,
                                                 adultDirect.ServerSide(), nullptr));
}

// 观众同样生效:到点只关未成年观众的直连,之后握手被拒;席位按掉线处置,重连宽限期满回收,别的观众不受影响。
TEST_F(BattleObserverContract, MinorPlayDeadlineAppliesToObserversAndTheSeatFollowsTheReconnectGrace) {
    ASSERT_NO_FATAL_FAILURE(Create());
    const uint64_t playDeadlineMs = originalNowMs + 60000;
    const uint64_t closeAtMs = playDeadlineMs - kCloseLeadMs;
    auto minor = Original(kFirstOperation);
    minor.set_minor_play_deadline_ms(playDeadlineMs);
    ASSERT_EQ(0u, AddError(minor));
    const auto adult = OriginalFor(kFillerObserverBase, FillerOperation(0));
    ASSERT_EQ(0u, AddError(adult));

    LoopbackDirectConnection minorDirect(*loop);
    LoopbackDirectConnection adultDirect(*loop);
    ASSERT_TRUE(minorDirect.Open("minor_observer_direct"));
    ASSERT_TRUE(adultDirect.Open("adult_observer_direct"));
    ASSERT_TRUE(manager().AttachDirectConnection(battleId, kObserver, ::BATTLE_TICKET_ROLE_OBSERVER,
                                                 minorDirect.ServerSide(), nullptr, kFirstOperation));
    ASSERT_TRUE(manager().AttachDirectConnection(battleId, adult.observer_player_id(), ::BATTLE_TICKET_ROLE_OBSERVER,
                                                 adultDirect.ServerSide(), nullptr, adult.spectator_operation_id()));

    manager().EnforceMinorPlayDeadlines(battleId, closeAtMs - 1);
    EXPECT_FALSE(DirectClosed(minorDirect));

    manager().EnforceMinorPlayDeadlines(battleId, closeAtMs);
    EXPECT_TRUE(DirectClosed(minorDirect));
    EXPECT_FALSE(DirectClosed(adultDirect));
    // 与掉线同一处置:此刻仍在名单上,断开回调开始重连宽限
    EXPECT_EQ(OBSERVER_ADMISSION_ACTIVE, Query(minor));
    manager().DetachDirectConnection(battleId, kObserver, minorDirect.ServerSide());
    const auto afterDetach = std::chrono::steady_clock::now();

    // 宽限期内换新连接握手:拒绝(普通掉线的观众此时可以重连)
    LoopbackDirectConnection minorRetry(*loop);
    ASSERT_TRUE(minorRetry.Open("minor_observer_retry"));
    EXPECT_FALSE(manager().AttachDirectConnection(battleId, kObserver, ::BATTLE_TICKET_ROLE_OBSERVER,
                                                  minorRetry.ServerSide(), nullptr, kFirstOperation));

    // 期满回收席位;别的观众还在、直连还在
    manager().ReclaimExpiredObserverSeats(battleId, afterDetach + BattleRoomManager::kObserverReconnectGrace);
    EXPECT_EQ(OBSERVER_ADMISSION_ABSENT, Query(minor));
    EXPECT_EQ(OBSERVER_ADMISSION_ACTIVE, Query(adult));
    manager().EnforceMinorPlayDeadlines(battleId, playDeadlineMs + 3600000);
    EXPECT_FALSE(DirectClosed(adultDirect));
}

// 没有任何截止时刻的房间:到点判定什么都不做,哪怕时刻给到最大。
TEST_F(BattleObserverContract, RoomWithoutMinorPlayDeadlinesIsUntouchedByEnforcement) {
    ASSERT_NO_FATAL_FAILURE(Create());
    LoopbackDirectConnection firstDirect(*loop);
    LoopbackDirectConnection secondDirect(*loop);
    ASSERT_TRUE(firstDirect.Open("first_direct"));
    ASSERT_TRUE(secondDirect.Open("second_direct"));
    ASSERT_TRUE(manager().AttachDirectConnection(battleId, kFirstPlayer, ::BATTLE_TICKET_ROLE_PARTICIPANT,
                                                 firstDirect.ServerSide(), nullptr));
    ASSERT_TRUE(manager().AttachDirectConnection(battleId, kSecondPlayer, ::BATTLE_TICKET_ROLE_PARTICIPANT,
                                                 secondDirect.ServerSide(), nullptr));

    manager().EnforceMinorPlayDeadlines(battleId, UINT64_MAX);
    EXPECT_FALSE(DirectClosed(firstDirect));
    EXPECT_FALSE(DirectClosed(secondDirect));
    EXPECT_TRUE(manager().OwnsDirectConnection(battleId, kFirstPlayer, ::BATTLE_TICKET_ROLE_PARTICIPANT,
                                               firstDirect.ServerSide(), {}));
    // 房间不存在:no-op
    manager().EnforceMinorPlayDeadlines(battleId + 100000, UINT64_MAX);
}

// 观众的截止时刻只跟着这一次登记走:签票失败没登记上的那次不留痕迹,同一名观众换新 op、不带截止时刻再来,
// 票据就是房间作废期限。
TEST_F(BattleObserverContract, MinorPlayDeadlineOfARefusedObserverDoesNotStickToHisNextAdmission) {
    ASSERT_NO_FATAL_FAILURE(Create());
    auto refused = Original(kFirstOperation);
    refused.set_minor_play_deadline_ms(originalNowMs + 60000);
    // 只让签票地址判定失败(同 AssignmentFailureRemovesOriginalOperationAndNewOperationRecovers)
    node->MutableNodeInfo().clear_endpoint();
    node->MutableNodeInfo().clear_client_endpoint();
    const auto failed = AddError(refused);
    node->MutableNodeInfo() = originalNode;
    ASSERT_EQ(static_cast<uint32_t>(::kServiceUnavailable), failed);
    ASSERT_EQ(OBSERVER_ADMISSION_ABSENT, Query(refused));

    const auto next = Original(kSecondOperation);
    ASSERT_EQ(0u, AddError(next));
    EXPECT_EQ(OriginalCreation().deadline_ms(), IssueTicketExpiry(battleId, kObserver, kSecondOperation).payloadMs);
    LoopbackDirectConnection direct(*loop);
    ASSERT_TRUE(direct.Open("next_observer_direct"));
    ASSERT_TRUE(manager().AttachDirectConnection(battleId, kObserver, ::BATTLE_TICKET_ROLE_OBSERVER,
                                                 direct.ServerSide(), nullptr, kSecondOperation));
    manager().EnforceMinorPlayDeadlines(battleId, UINT64_MAX);
    EXPECT_FALSE(DirectClosed(direct));
}

// 回归(2026-11-26):停机 BeginRoomShutdown 紧接着 main.cpp 的 DisconnectAll();
// BeginRoomShutdown 必须同步对直连观众调 shutdown()(使 connected()==false),避免 DisconnectAll 误调 forceClose()
// 吞掉尚未排空的 166 SOURCE_LOST。
TEST_F(BattleObserverContract, ShutdownSynchronouslyDrainsDirectObserverBeforeDisconnectAll) {
    LoopbackDirectConnection direct(*loop);
    ASSERT_TRUE(direct.Open("shutdown_direct_observer"));
    const auto edge = std::make_shared<BattleClientEdge>();
    const ClientEdgeBinding binding(*edge);
    ASSERT_NO_FATAL_FAILURE(Create());
    const auto observer = Original(kFirstOperation);
    ASSERT_EQ(0u, AddError(observer));
    ASSERT_TRUE(manager().AttachDirectConnection(battleId, observer.observer_player_id(), ::BATTLE_TICKET_ROLE_OBSERVER,
                                                 direct.ServerSide(), nullptr, observer.spectator_operation_id()));
    ASSERT_TRUE(direct.ServerSide()->connected());

    manager().BeginRoomShutdown("unit_shutdown");
    // 紧接 DisconnectAll 之前,连接必须已同步切到 kDisconnecting(connected()==false),确保不会被 forceClose 抢断
    EXPECT_FALSE(direct.ServerSide()->connected());
    edge->DisconnectAll("unit_shutdown");

    ::SpectateEndS2C expectedEnd;
    expectedEnd.set_battle_id(battleId);
    expectedEnd.set_outcome(::BATTLE_OUTCOME_ONGOING);
    expectedEnd.set_reason(::SPECTATE_END_SOURCE_LOST);
    ::MessageContent expectedEnvelope;
    expectedEnvelope.set_message_id(BattleClientPlayerNotifySpectateEndMessageId);
    expectedEnvelope.set_serialized_message(expectedEnd.SerializeAsString());
    muduo::net::Buffer framed;
    ProtobufCodec::fillEmptyBuffer(&framed, expectedEnvelope);
    const std::string expected = framed.retrieveAllAsString();

    ASSERT_TRUE(DriveLoopUntil(*loop, [&] { return direct.ClientReceived().size() >= expected.size(); }));
    EXPECT_EQ(expected, direct.ClientReceived());
}

// 回归(2026-11-26):PruneSpectatorOperations 必须同步擦除已过期的 !cancelled 操作表项,避免仅删 deadline 索引导致永久泄漏;
// 不经 RetireObserver 的 EraseRoom(如 SQL 终局放弃)也兜底关闭遗留观战操作。
TEST_F(BattleObserverContract, PruneSpectatorOperationsReclaimsExpiredActiveEntriesAndEraseRoomClosesUnexpired) {
    BattleRoomManagerTestAccess::ClearSpectatorOperations();
    ASSERT_NO_FATAL_FAILURE(Create());
    const auto first = Original(kFirstOperation);
    ASSERT_EQ(0u, AddError(first));
    ASSERT_TRUE(BattleRoomManagerTestAccess::HasSpectatorOperation(battleId, first.observer_player_id(), kFirstOperation));

    // 到 admit_before_ms 触发清理:即使观众仍在房内(!cancelled),过期操作也应被回收,同时 Query 仍以 room->observerOperations 为准
    BattleRoomManagerTestAccess::PruneSpectatorOperations(first.admit_before_ms());
    EXPECT_FALSE(BattleRoomManagerTestAccess::HasSpectatorOperation(battleId, first.observer_player_id(), kFirstOperation));
    EXPECT_EQ(OBSERVER_ADMISSION_ACTIVE, Query(first));

    // 未过期但在 EraseRoom(不经 RetireObserver)删房后,表项应被兜底关闭并在到期后可回收
    const auto second = OriginalFor(kFillerObserverBase, kSecondOperation);
    ASSERT_EQ(0u, AddError(second));
    ASSERT_TRUE(BattleRoomManagerTestAccess::HasSpectatorOperation(battleId, second.observer_player_id(), kSecondOperation));
    BattleRoomManagerTestAccess::EraseRoom(battleId);
    BattleRoomManagerTestAccess::PruneSpectatorOperations(second.admit_before_ms());
    EXPECT_FALSE(BattleRoomManagerTestAccess::HasSpectatorOperation(battleId, second.observer_player_id(), kSecondOperation));
}

// 局外人观战交流开关：spectate_chat_enabled 随公开状态帧透传给观众，但所有私有字段仍严格脱敏（防双开偷底牌）。
TEST_F(BattleObserverContract, RedactStatePreservesSpectateChatEnabledWhileStrippingPrivateFields) {
    ::BattleStateS2C state;
    state.set_battle_id(battleId);
    state.set_spectate_chat_enabled(true);
    state.add_self_items()->set_item_table_id(101);
    state.add_team_pings()->set_sender_player_id(1001);
    auto* actor = state.add_actors();
    actor->set_actor_id(1001);
    (*actor->mutable_skill_cooldown_rounds())[10002] = 2;

    BattleRoomManagerTestAccess::RedactSupport(state, 0);
    EXPECT_TRUE(state.spectate_chat_enabled());
    EXPECT_EQ(0, state.self_items_size());
    EXPECT_EQ(0, state.team_pings_size());
    ASSERT_EQ(1, state.actors_size());
    EXPECT_TRUE(state.actors(0).skill_cooldown_rounds().empty());
}
