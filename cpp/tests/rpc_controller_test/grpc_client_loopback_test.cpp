// grpc_client_loopback_test — 生成的 gRPC 客户端经真实 muduo_grpc 通道打到同进程 muduo_grpc::Server 的回环用例
// (docs/design/grpc-muduo-transport.md §14、§15)。
//
// 服务端:muduo_grpc::Server 在 127.0.0.1 上提供 /data_service.DataService/GetPlayerHomeZone,方法体走
// core 的 GrpcUnaryCall 胶水(与生成的 scene / battle 骨架同一条路径:Create → ParseRequest → Proceed)。
// 客户端:节点实体上挂真实的 MuduoGrpcChannelPtr,经生成的 SendDataServiceGetPlayerHomeZone(带每次调用 done)发出。
// 锁定的契约:
//   * 成功:done 恰好一次、不在 Send 栈内同步执行,应答字段正确;
//   * 服务端把调用留着不进业务(守护段式延后)而客户端 deadline 到期:DEADLINE_EXCEEDED 恰好一次;服务端随后
//     把这次调用收口(截止定时器或对端 RST),迟到的 Proceed 不再进业务;
//   * 业务已开始、延后完成的调用遇到服务端关机:排空到期回 UNAVAILABLE "server shutting down",onDrained 恰好一次,
//     迟到的 FinishOk 被吞掉,done 不会第二次执行。
//
// 全部在测试线程自己的 EventLoop 上:Server、通道、连接都不起线程。等待一律以 5s 作活性上限,判据只看事件与计数。
// 销毁顺序:通道先于 Server(先转 loop 让连接断开、排队的完成回调跑完),Server 在 loop 外析构(server.h 的前置条件),
// 之后再转 loop 让它排进的 forceClose / connectDestroyed 跑完;EventLoop 最先构造、最后析构。
//
// 与 rpc_controller_test.cpp 同一工程、同一个 main。

#include <gtest/gtest.h>

#ifdef _WIN32
#include <winsock2.h>
#include <ws2tcpip.h>
#else
#include <arpa/inet.h>
#include <netinet/in.h>
#include <sys/socket.h>
#include <unistd.h>
#endif

#include <algorithm>
#include <chrono>
#include <cstdint>
#include <functional>
#include <memory>
#include <optional>
#include <string>
#include <string_view>
#include <utility>
#include <vector>

// muduo 头放在标准库 / 系统头之后(它的 Windows 适配头 #define 了 off_t / pid_t 等名字)。
#include "core/network/grpc_client_runtime.h"
#include "core/network/grpc_trace_hooks.h"
#include "core/network/grpc_unary_call.h"
#include "grpc_client/data_service/data_service_grpc_client.h"
#include "muduo/net/EventLoop.h"
#include "muduo/net/TimerId.h"
#include "network/node_utils.h"
#include "node/system/node/node_connector.h"
#include "thread_context/node_context_manager.h"
#include "muduo_grpc/channel.h"
#include "muduo_grpc/method_table.h"
#include "muduo_grpc/server.h"
#include "muduo_grpc/server_call.h"
#include "span_test_support.h"
#include "thread_context/trace_context_tls.h"

using namespace std::chrono_literals;

namespace
{

using data_service::GetPlayerHomeZoneRequest;
using data_service::GetPlayerHomeZoneResponse;
using GetPlayerHomeZoneCall = GrpcUnaryCall<GetPlayerHomeZoneRequest, GetPlayerHomeZoneResponse>;

constexpr auto kLiveness = 5s;   // 只作活性上限,不作判据

// 向 OS 借一个空闲回环端口(Server::Create 不接受 0 端口)。失败返回 0。
uint16_t FindFreeLoopbackPort()
{
#ifdef _WIN32
    const SOCKET s = ::socket(AF_INET, SOCK_STREAM, IPPROTO_TCP);
    if (s == INVALID_SOCKET)
    {
        return 0;
    }
    int len = sizeof(sockaddr_in);
#else
    const int s = ::socket(AF_INET, SOCK_STREAM, IPPROTO_TCP);
    if (s < 0)
    {
        return 0;
    }
    socklen_t len = sizeof(sockaddr_in);
#endif
    sockaddr_in addr{};
    addr.sin_family = AF_INET;
    addr.sin_addr.s_addr = htonl(INADDR_LOOPBACK);
    addr.sin_port = 0;
    uint16_t port = 0;
    if (::bind(s, reinterpret_cast<sockaddr *>(&addr), sizeof(addr)) == 0 &&
        ::getsockname(s, reinterpret_cast<sockaddr *>(&addr), &len) == 0)
    {
        port = ntohs(addr.sin_port);
    }
#ifdef _WIN32
    ::closesocket(s);
#else
    ::close(s);
#endif
    return port;
}

// 测试服务:按 mode 决定方法体怎么完成调用。只在 loop 线程上使用,不需要原子量。
// 必须活过注册它的 Server(方法表闭包捕获 this),所以在夹具里先于 server_ 声明。
class LoopbackDataService final : public muduo_grpc::Service
{
public:
    enum class Mode : uint8_t
    {
        kReply,                    // 同步:Proceed → 业务 → FinishOk
        kHoldBeforeBusiness,       // 守护段式延后:不 Proceed,留着句柄
        kHoldAfterBusinessStarted, // 业务已开始、延后完成(§15.3 Q6):TryStartBusiness 后留着 ServerCall
        kReject,                   // 守护段同步拒绝:Reject(rejectStatus),不进业务
    };

    void RegisterMethods(muduo_grpc::MethodTable &table) override
    {
        table.AddUnary(std::string(data_service::kDataServiceGetPlayerHomeZoneGrpcPath),
                       [this](muduo_grpc::ServerCall serverCall, std::string_view requestBytes)
                       { Dispatch(std::move(serverCall), requestBytes); });
    }

    Mode mode{Mode::kReply};
    muduo_grpc::Status rejectStatus{muduo_grpc::StatusCode::kInvalidArgument, "rejected by test"};
    int dispatched{0};
    int businessRuns{0};
    muduo_grpc::Metadata receivedMetadata;
    tracing::TraceContext dispatchTrace;   // 方法体执行时的当前 trace(链路追踪用例读)
    uint64_t businessPlayerId{0};          // 业务执行时日志上下文里的玩家(链路追踪用例读)
    std::vector<std::shared_ptr<GetPlayerHomeZoneCall>> heldBeforeBusiness;
    std::vector<muduo_grpc::ServerCall> heldAfterBusinessStarted;

private:
    void Dispatch(muduo_grpc::ServerCall serverCall, std::string_view requestBytes)
    {
        ++dispatched;
        receivedMetadata = serverCall.metadata();
        dispatchTrace = tracing::Current();
        const auto call = GetPlayerHomeZoneCall::Create(
            std::move(serverCall),
            [this](const GetPlayerHomeZoneRequest *request, GetPlayerHomeZoneResponse *response)
            {
                ++businessRuns;
                businessPlayerId = tracing::CurrentPlayerId();
                response->set_home_zone_id(static_cast<uint32_t>(request->player_id() + 1));
            });
        if (!call->ParseRequest(requestBytes))
        {
            return;
        }
        switch (mode)
        {
        case Mode::kReply:
            call->Proceed();
            return;
        case Mode::kHoldBeforeBusiness:
            heldBeforeBusiness.push_back(call);
            return;
        case Mode::kHoldAfterBusinessStarted:
            if (call->server_call().TryStartBusiness())
            {
                ++businessRuns;
                heldAfterBusinessStarted.push_back(call->server_call());
            }
            return;
        case Mode::kReject:
            call->Reject(rejectStatus);
            return;
        }
    }
};

// 一次客户端调用的观察结果。回调只在 loop 线程执行。
struct Observed
{
    bool sendReturned{false};
    int calls{0};
    uint32_t code{kGrpcStatusOk};
    std::string message;
    bool hadReply{false};
    uint32_t homeZoneId{0};
    bool sendHadReturnedAtDone{false};
    tracing::TraceContext sentTrace;   // 发起时的当前 trace
    tracing::TraceContext doneTrace;   // 完成回调执行时的当前 trace
};

class GrpcClientLoopbackTest : public ::testing::Test
{
protected:
    void SetUp() override
    {
        port = FindFreeLoopbackPort();
        ASSERT_NE(port, 0) << "no free loopback port";

        muduo_grpc::ServerOptions options;
        options.name = "grpc_client_loopback";
        options.statsLogInterval = std::chrono::seconds(0);
        muduo_grpc::ChannelOptions channelOptions;
        if (installTraceHooks)
        {
            // 与节点装配一致(node.cpp、node_connector.cpp):服务端装派发钩子,业务通道装出站钩子。
            options.dispatchInterceptor = grpc_tracing::DispatchUnderIncomingTrace;
            channelOptions.unaryInterceptor = grpc_tracing::InjectTraceIntoUnaryCall;
        }
        server = muduo_grpc::Server::Create(loop, "127.0.0.1", port, options);
        ASSERT_NE(server, nullptr);
        ASSERT_TRUE(server->RegisterService(service));
        server->Start();

        channel = muduo_grpc::Channel::Create(loop, "127.0.0.1", port, std::move(channelOptions));
        ASSERT_NE(channel, nullptr);
        nodeEntity = registry.create();
        registry.emplace<MuduoGrpcChannelPtr>(nodeEntity, channel);
    }

    void TearDown() override
    {
        // 留着的服务端句柄先放掉(记录已不在时什么都不发;还在时按「句柄全部丢弃」收口),此时 Server 仍活着。
        service.heldBeforeBusiness.clear();
        service.heldAfterBusinessStarted.clear();
        // 通道先走:~Channel 把在途调用以 UNAVAILABLE 排进队列,连接断开后服务端摘表。
        registry.clear();
        // 有的用例把通道挂在线程的节点表上;断言失败提前返回时也要在 loop 析构之前放掉。
        tlsNodeContextManager.Clear();
        channel.reset();
        RunLoopFor(300ms);
        // loop 外析构 Server(server.h 的前置条件),再转 loop 让它排进的 forceClose / connectDestroyed 跑完。
        server.reset();
        RunLoopFor(200ms);
    }

    // 在 loop 上转到 done() 为真或超时;返回 done() 的最终结果。不能在 loop 自己的回调里调用。
    bool RunLoopUntil(const std::function<bool()> &done, std::chrono::milliseconds timeout)
    {
        if (done())
        {
            return true;
        }
        const auto deadline = std::chrono::steady_clock::now() + timeout;
        const muduo::net::TimerId check = loop.runEvery(0.005, [this, &done, deadline]
                                                         {
            if (done() || std::chrono::steady_clock::now() >= deadline)
            {
                loop.quit();
            } });
        loop.loop();
        loop.cancel(check);
        return done();
    }

    void RunLoopFor(std::chrono::milliseconds duration)
    {
        RunLoopUntil([] { return false; }, duration);
    }

    // 在 loop 任务里发起一次带 done 的调用(Send 只在 loop 线程上调用);done 只捕获 observed。
    // underTrace 为真时在一条新根里发起,发起时的 trace 记进 observed->sentTrace。
    void SendInLoop(const std::shared_ptr<Observed> &observed, uint64_t playerId, std::chrono::milliseconds deadline,
                    GrpcSentMetadata metadata = {}, bool underTrace = false)
    {
        loop.queueInLoop([this, observed, playerId, deadline, metadata = std::move(metadata), underTrace]
        {
            std::optional<tracing::ScopedRoot> requestTrace;
            if (underTrace)
            {
                requestTrace.emplace();
            }
            observed->sentTrace = tracing::Current();
            GetPlayerHomeZoneRequest request;
            request.set_player_id(playerId);
            GrpcCallOptions options;
            options.deadline = deadline;
            options.metadata = metadata;
            data_service::SendDataServiceGetPlayerHomeZone(
                registry, nodeEntity, request,
                [observed](const GrpcCallOutcome &outcome, const GetPlayerHomeZoneResponse *reply)
                {
                    ++observed->calls;
                    observed->code = outcome.code;
                    observed->message = outcome.message;
                    observed->hadReply = reply != nullptr;
                    observed->homeZoneId = reply != nullptr ? reply->home_zone_id() : 0;
                    observed->sendHadReturnedAtDone = observed->sendReturned;
                    observed->doneTrace = tracing::Current();
                },
                options);
            observed->sendReturned = true;
            EXPECT_EQ(observed->calls, 0) << "done 不得在 Send 栈内同步调用";
        });
    }

    // 声明顺序 = 析构逆序:EventLoop 最先构造、最后析构;service_ 活过 server_。
    muduo::net::EventLoop loop;
    LoopbackDataService service;
    std::shared_ptr<muduo_grpc::Server> server;
    entt::registry registry;
    MuduoGrpcChannelPtr channel;
    entt::entity nodeEntity{entt::null};
    uint16_t port{0};
    bool installTraceHooks{false};   // 派生夹具在构造时置位,SetUp 据此装两个链路追踪钩子
};

// 两个链路追踪钩子都装上的夹具(docs/design/distributed-tracing.md §5.3)。
class GrpcTraceLoopbackTest : public GrpcClientLoopbackTest
{
public:
    GrpcTraceLoopbackTest() { installTraceHooks = true; }
};

// ASCII 认证头必须逐字节保留;仅历史 SessionMD 额外应用编码,其他二进制头只走传输编码。
TEST_F(GrpcClientLoopbackTest, AuthenticationMetadataPreservesWireContract)
{
    const auto observed = std::make_shared<Observed>();
    SendInLoop(observed, 42, kLiveness,
               {{"x-caller-service", "gate"},
                {"x-caller-signature", "0123456789abcdef"},
                {"x-session-detail-bin", "session"},
                {"x-test-bin", std::string("\0\xff", 2)}});
    ASSERT_TRUE(RunLoopUntil([&] { return observed->calls > 0; }, kLiveness));
    ASSERT_EQ(observed->code, kGrpcStatusOk) << observed->message;
    for (const auto& expected : GrpcMetadata{
             {"x-caller-service", "gate"},
             {"x-caller-signature", "0123456789abcdef"},
             {"x-session-detail-bin", "c2Vzc2lvbg=="},
             {"x-test-bin", std::string("\0\xff", 2)}})
    {
        const auto* actual = FindGrpcMetadata(service.receivedMetadata, expected.first);
        ASSERT_NE(actual, nullptr) << expected.first;
        EXPECT_EQ(*actual, expected.second) << expected.first;
    }
}

// 同步方法体:done 以 OK 恰好一次,应答字段来自业务;服务端在途计数归零。
TEST_F(GrpcClientLoopbackTest, PerCallDoneSucceedsExactlyOnce)
{
    const auto observed = std::make_shared<Observed>();
    SendInLoop(observed, 42, kLiveness);
    ASSERT_TRUE(RunLoopUntil([&] { return observed->calls > 0; }, kLiveness));
    // 再空转一段:「恰好一次」不是刚好赶上 quit 得出的。
    RunLoopFor(200ms);

    EXPECT_EQ(observed->calls, 1) << "恰好一次";
    EXPECT_EQ(observed->code, kGrpcStatusOk) << observed->message;
    EXPECT_TRUE(observed->hadReply);
    EXPECT_EQ(observed->homeZoneId, 43u) << "应答来自服务端业务";
    EXPECT_TRUE(observed->sendHadReturnedAtDone);
    EXPECT_EQ(service.dispatched, 1);
    EXPECT_EQ(service.businessRuns, 1);
    EXPECT_EQ(server->inFlightCalls(), 0u);
}

// 服务端留着调用不进业务,客户端 deadline 到期:DEADLINE_EXCEEDED 恰好一次;服务端随后把调用收口,
// 迟到的 Proceed 不进业务(§15.7「已派发、等许可」一行)。
TEST_F(GrpcClientLoopbackTest, ServerDeferringTheCallYieldsDeadlineExceededExactlyOnce)
{
    service.mode = LoopbackDataService::Mode::kHoldBeforeBusiness;
    const auto observed = std::make_shared<Observed>();
    // 500ms 足够回环建连 + 派发到方法体;判据是 DEADLINE_EXCEEDED 本身,不是时长。
    SendInLoop(observed, 7, 500ms);
    ASSERT_TRUE(RunLoopUntil([&] { return observed->calls > 0; }, kLiveness));
    ASSERT_EQ(service.heldBeforeBusiness.size(), 1u) << "请求必须已经派发到方法体";
    const auto held = service.heldBeforeBusiness.front();
    // 服务端的截止定时器(grpc-timeout)或客户端到期发出的 RST 会让这次调用失效。
    ASSERT_TRUE(RunLoopUntil([&] { return !held->IsActive(); }, kLiveness));
    held->Proceed();
    RunLoopFor(200ms);

    EXPECT_EQ(observed->calls, 1) << "恰好一次";
    EXPECT_EQ(observed->code, kGrpcStatusDeadlineExceeded) << observed->message;
    EXPECT_FALSE(observed->hadReply);
    EXPECT_EQ(service.businessRuns, 0) << "调用失效后 Proceed 不得进业务";
    EXPECT_EQ(server->inFlightCalls(), 0u);
}

// 业务已开始、延后完成的调用遇到服务端关机:排空到期回 UNAVAILABLE "server shutting down"(§15.7「业务已开始」一行),
// onDrained 恰好一次且不在 BeginShutdown 栈内;迟到的 FinishOk 被吞掉,done 不会再来一次。
TEST_F(GrpcClientLoopbackTest, ServerShutdownCompletesStartedCallWithUnavailable)
{
    service.mode = LoopbackDataService::Mode::kHoldAfterBusinessStarted;
    const auto observed = std::make_shared<Observed>();
    SendInLoop(observed, 9, kLiveness);
    ASSERT_TRUE(RunLoopUntil([&] { return service.heldAfterBusinessStarted.size() == 1; }, kLiveness));
    EXPECT_EQ(observed->calls, 0);

    const auto drainedCalls = std::make_shared<int>(0);
    muduo_grpc::ServerShutdownOptions shutdownOptions;
    shutdownOptions.drainTimeout = 200ms;
    shutdownOptions.goawayPingTimeout = 100ms;
    shutdownOptions.closeGrace = 100ms;
    server->BeginShutdown(shutdownOptions, [drainedCalls] { ++*drainedCalls; });
    EXPECT_EQ(*drainedCalls, 0) << "onDrained 永不在 BeginShutdown 栈内执行";
    EXPECT_TRUE(server->draining());
    EXPECT_TRUE(service.heldAfterBusinessStarted.front().ServerDraining());

    ASSERT_TRUE(RunLoopUntil([&] { return observed->calls > 0 && *drainedCalls > 0; }, kLiveness));
    // 迟到的完成:记录已被排空到期收口,这里必须被吞掉。
    service.heldAfterBusinessStarted.front().FinishOk(std::string());
    RunLoopFor(200ms);

    EXPECT_EQ(observed->calls, 1) << "恰好一次";
    EXPECT_EQ(observed->code, kGrpcStatusUnavailable) << observed->message;
    EXPECT_EQ(observed->message, "server shutting down");
    EXPECT_FALSE(observed->hadReply);
    EXPECT_EQ(*drainedCalls, 1) << "onDrained 恰好一次";
    EXPECT_EQ(server->inFlightCalls(), 0u);
    EXPECT_EQ(server->connectionCount(), 0u);
}


// 合并保留:节点摘通道时,生成客户端的在途调用与随后本地拒绝都异步失败一次;
// 夹具原本另存一份通道,先放掉它,让实体组件成为唯一所有者,才能验证真实析构路径。
TEST_F(GrpcClientLoopbackTest, ChannelRemovalFailsOutstandingCallAndRejectsLaterCallThroughPerCallDone)
{
    const std::weak_ptr<muduo_grpc::Channel> weakChannel = channel;
    channel.reset();
    const auto failedPlayers = std::make_shared<std::vector<uint64_t>>();
    const auto successfulCalls = std::make_shared<int>(0);
    const auto failedCalls = std::make_shared<int>(0);
    const auto onDone = [failedPlayers, weakChannel, successfulCalls, failedCalls](
                            uint64_t playerId, const GrpcCallOutcome &outcome,
                            const GetPlayerHomeZoneResponse *reply)
    {
        if (outcome.ok())
        {
            ++*successfulCalls;
        }
        else
        {
            ++*failedCalls;
            failedPlayers->push_back(playerId);
        }
        EXPECT_EQ(outcome.code, kGrpcStatusUnavailable);
        EXPECT_EQ(reply, nullptr);
        EXPECT_TRUE(weakChannel.expired()) << "失败回调在通道析构之后才执行,不得借用通道";
    };
    GetPlayerHomeZoneRequest request;
    request.set_player_id(43);
    data_service::SendDataServiceGetPlayerHomeZone(
        registry, nodeEntity, request,
        [onDone, playerId = request.player_id()](const GrpcCallOutcome &outcome,
                                               const GetPlayerHomeZoneResponse *reply)
        {
            onDone(playerId, outcome, reply);
        });
    ASSERT_FALSE(weakChannel.expired());
    EXPECT_EQ(weakChannel.lock()->outstandingCalls(), 1u);
    registry.remove<MuduoGrpcChannelPtr>(nodeEntity);
    EXPECT_TRUE(weakChannel.expired()) << "生成层与调用状态都不得持有通道的强引用";
    EXPECT_FALSE(HasUsableGrpcClient(registry, nodeEntity));
    request.set_player_id(44);
    data_service::SendDataServiceGetPlayerHomeZone(
        registry, nodeEntity, request,
        [onDone, playerId = request.player_id()](const GrpcCallOutcome &outcome,
                                               const GetPlayerHomeZoneResponse *reply)
        {
            onDone(playerId, outcome, reply);
        });
    EXPECT_TRUE(failedPlayers->empty()) << "摘通道与之后的本地拒绝都不得在当前栈内回调";
    EXPECT_FALSE(GrpcClientLocalCompletionsDrained()) << "摘通道后的调用走本地拒绝,不再发往网络";
    ASSERT_TRUE(RunLoopUntil([&] {
        return failedPlayers->size() == 2 && GrpcClientLocalCompletionsDrained();
    }, kLiveness));
    RunLoopFor(50ms);
    ASSERT_EQ(failedPlayers->size(), 2u) << "每个调用恰好一次";
    EXPECT_EQ((*failedPlayers)[0], 43u) << "~Channel 先排队,在途调用先完成";
    EXPECT_EQ((*failedPlayers)[1], 44u);
    EXPECT_EQ(*failedCalls, 2);
    EXPECT_EQ(*successfulCalls, 0);
}

// 合并保留:带 done 的在途调用在通道析构后以 UNAVAILABLE 完成一次;
// 摘通道后的新调用同样异步拒绝一次,各自计数并区分本次调用的成功与失败。
TEST_F(GrpcClientLoopbackTest, PerCallDoneCompletesUnavailableAfterChannelIsRemoved)
{
    const std::weak_ptr<muduo_grpc::Channel> weakChannel = channel;
    channel.reset();
    const auto outstanding = std::make_shared<Observed>();
    const auto rejected = std::make_shared<Observed>();
    const auto successfulCalls = std::make_shared<int>(0);
    const auto failedCalls = std::make_shared<int>(0);
    GetPlayerHomeZoneRequest request;
    request.set_player_id(45);
    data_service::SendDataServiceGetPlayerHomeZone(
        registry, nodeEntity, request,
        [outstanding, weakChannel, successfulCalls, failedCalls](const GrpcCallOutcome &outcome,
                                                              const GetPlayerHomeZoneResponse *reply)
        {
            if (outcome.ok())
            {
                ++*successfulCalls;
            }
            else
            {
                ++*failedCalls;
            }
            ++outstanding->calls;
            outstanding->code = outcome.code;
            outstanding->hadReply = reply != nullptr;
            EXPECT_TRUE(weakChannel.expired()) << "done 在通道析构之后才执行,不得捕获通道或实体组件";
        });
    ASSERT_FALSE(weakChannel.expired());
    EXPECT_EQ(weakChannel.lock()->outstandingCalls(), 1u);
    registry.remove<MuduoGrpcChannelPtr>(nodeEntity);
    EXPECT_TRUE(weakChannel.expired());
    data_service::SendDataServiceGetPlayerHomeZone(
        registry, nodeEntity, request,
        [rejected, successfulCalls, failedCalls](const GrpcCallOutcome &outcome,
                                                const GetPlayerHomeZoneResponse *reply)
        {
            if (outcome.ok())
            {
                ++*successfulCalls;
            }
            else
            {
                ++*failedCalls;
            }
            ++rejected->calls;
            rejected->code = outcome.code;
            rejected->hadReply = reply != nullptr;
        });
    EXPECT_EQ(outstanding->calls, 0) << "摘通道不得在当前栈内执行 done";
    EXPECT_EQ(rejected->calls, 0) << "本地拒绝也不得在 Send 栈内同步回调";
    EXPECT_FALSE(GrpcClientLocalCompletionsDrained()) << "摘通道后的调用走本地拒绝,不再发往网络";
    ASSERT_TRUE(RunLoopUntil([&] {
        return outstanding->calls == 1 && rejected->calls == 1 && GrpcClientLocalCompletionsDrained();
    }, kLiveness));
    RunLoopFor(50ms);
    EXPECT_EQ(outstanding->calls, 1) << "恰好一次";
    EXPECT_EQ(outstanding->code, kGrpcStatusUnavailable);
    EXPECT_FALSE(outstanding->hadReply);
    EXPECT_EQ(rejected->calls, 1);
    EXPECT_EQ(rejected->code, kGrpcStatusUnavailable);
    EXPECT_FALSE(rejected->hadReply);
    EXPECT_EQ(*successfulCalls, 0);
    EXPECT_EQ(*failedCalls, 2);
}

// 对端停机是先从注册里消失、再把手上的请求做完:摘下节点的通道之后,在途调用要拿到真实应答,不能当场失败;
// 应答都到了,通道才自己关掉。
TEST_F(GrpcClientLoopbackTest, ReleasedChannelDeliversInFlightRepliesThenCloses)
{
    const auto type = common::base::SceneManagerNodeService;
    auto &nodes = tlsNodeContextManager.GetRegistry(type);
    const auto node = nodes.create();
    nodes.emplace<NodeInfo>(node).set_node_type(type);
    const std::weak_ptr<muduo_grpc::Channel> weakChannel = channel;
    registry.remove<MuduoGrpcChannelPtr>(nodeEntity);
    nodes.emplace<MuduoGrpcChannelPtr>(node, std::move(channel));

    service.mode = LoopbackDataService::Mode::kHoldBeforeBusiness;
    const auto observed = std::make_shared<Observed>();
    GetPlayerHomeZoneRequest request;
    request.set_player_id(46);
    data_service::SendDataServiceGetPlayerHomeZone(
        nodes, node, request,
        [observed](const GrpcCallOutcome &outcome, const GetPlayerHomeZoneResponse *reply)
        {
            ++observed->calls;
            observed->code = outcome.code;
            observed->message = outcome.message;
            observed->homeZoneId = reply != nullptr ? reply->home_zone_id() : 0;
        });
    ASSERT_TRUE(RunLoopUntil([&] { return service.heldBeforeBusiness.size() == 1; }, kLiveness));

    NodeConnector::ReleaseGrpcChannel(type, node);
    EXPECT_FALSE(HasUsableGrpcClient(nodes, node)) << "摘下之后不能再被选中";
    RunLoopFor(50ms);
    EXPECT_EQ(observed->calls, 0) << "对端从注册里消失,不等于在途调用失败";
    EXPECT_FALSE(weakChannel.expired());

    service.heldBeforeBusiness.front()->Proceed();
    ASSERT_TRUE(RunLoopUntil([&] { return observed->calls > 0 && weakChannel.expired(); }, kLiveness))
        << "应答到了之后通道要自己关掉";
    EXPECT_EQ(observed->calls, 1);
    EXPECT_EQ(observed->code, kGrpcStatusOk) << observed->message;
    EXPECT_EQ(observed->homeZoneId, 47u);
}

// 没有在途调用时当场关,不留一条没人用的连接。
TEST_F(GrpcClientLoopbackTest, ReleasedIdleChannelClosesImmediately)
{
    const auto type = common::base::SceneManagerNodeService;
    auto &nodes = tlsNodeContextManager.GetRegistry(type);
    const auto node = nodes.create();
    const std::weak_ptr<muduo_grpc::Channel> weakChannel = channel;
    registry.remove<MuduoGrpcChannelPtr>(nodeEntity);
    nodes.emplace<MuduoGrpcChannelPtr>(node, std::move(channel));
    NodeConnector::ReleaseGrpcChannel(type, node);
    EXPECT_TRUE(weakChannel.expired());
}

// 合并保留:直接调用生产适配层,而非只给纯 Pick 喂候选。
// 当前通道没有公开 Close API;节点摘除 / 关机阶段 0 的关闭动作是先摘组件,原测试也按此契约验证。
TEST_F(GrpcClientLoopbackTest, SceneManagerSelectionRejectsSnapshotOnlyAndClosingEntities)
{
    const auto type = common::base::SceneManagerNodeService;
    auto &registry = tlsNodeContextManager.GetRegistry(type);
    ASSERT_EQ(registry.view<NodeInfo>().size(), 0u) << "本例不覆盖其他测试遗留的节点";
    const auto snapshotOnly = registry.create();
    registry.emplace<NodeInfo>(snapshotOnly).set_node_type(type);
    EXPECT_EQ(SelectSceneManagerEntity(77), static_cast<entt::entity>(entt::null));
    const auto connected = registry.create();
    registry.emplace<NodeInfo>(connected).set_node_type(type);
    registry.emplace<MuduoGrpcChannelPtr>(connected, channel);
    EXPECT_EQ(SelectSceneManagerEntity(77), connected);
    registry.remove<MuduoGrpcChannelPtr>(connected);
    EXPECT_EQ(SelectSceneManagerEntity(77), static_cast<entt::entity>(entt::null));
    // 本例创建后不用 ASSERT,三个生产查询无论成功与否都只清理本例两实体。
    registry.destroy(connected);
    registry.destroy(snapshotOnly);
}

// ── 链路追踪(docs/design/distributed-tracing.md §5.3)──────────────────────

// 发起方在 trace 里:traceparent 带它的 trace_id;服务端方法体接上同一条 trace(子 span);完成回调回到发起方的 trace。
TEST_F(GrpcTraceLoopbackTest, TraceparentIsSentContinuedAndRestoredOnCompletion)
{
    const auto observed = std::make_shared<Observed>();
    SendInLoop(observed, 42, kLiveness, {}, /*underTrace=*/true);
    ASSERT_TRUE(RunLoopUntil([&] { return observed->calls > 0; }, kLiveness));
    ASSERT_EQ(observed->code, kGrpcStatusOk) << observed->message;
    ASSERT_TRUE(observed->sentTrace.IsValid());

    const auto *header = FindGrpcMetadata(service.receivedMetadata, "traceparent");
    ASSERT_NE(header, nullptr);
    tracing::TraceContext onWire;
    ASSERT_TRUE(tracing::ParseTraceparent(*header, onWire)) << *header;
    EXPECT_EQ(onWire.trace_id.bytes, observed->sentTrace.trace_id.bytes);
    EXPECT_EQ(service.dispatchTrace.trace_id.bytes, observed->sentTrace.trace_id.bytes);
    EXPECT_NE(service.dispatchTrace.span_id.bytes, onWire.span_id.bytes) << "服务端应在收到的 span 下面建子 span";
    EXPECT_EQ(observed->doneTrace.trace_id.bytes, observed->sentTrace.trace_id.bytes);
    EXPECT_FALSE(tracing::Current().IsValid()) << "作用域都已退出,测试线程上不应残留 trace";
}

// 发起方不在 trace 里:不写 traceparent;服务端开新根;完成回调里也没有 trace。
TEST_F(GrpcTraceLoopbackTest, UntracedCallSendsNoTraceparentAndTheServerStartsARoot)
{
    const auto observed = std::make_shared<Observed>();
    SendInLoop(observed, 42, kLiveness);
    ASSERT_TRUE(RunLoopUntil([&] { return observed->calls > 0; }, kLiveness));
    ASSERT_EQ(observed->code, kGrpcStatusOk) << observed->message;
    EXPECT_EQ(FindGrpcMetadata(service.receivedMetadata, "traceparent"), nullptr);
    EXPECT_TRUE(service.dispatchTrace.IsValid());
    EXPECT_FALSE(observed->doneTrace.IsValid());
}

// 调用方已经写了 traceparent(例如转发):出站钩子不重复写,服务端接上调用方写的那一条。
TEST_F(GrpcTraceLoopbackTest, ExistingTraceparentIsNotDuplicated)
{
    const tracing::TraceContext forwarded = tracing::NewRoot();
    const auto observed = std::make_shared<Observed>();
    SendInLoop(observed, 42, kLiveness, {{"traceparent", forwarded.ToTraceparent()}}, /*underTrace=*/true);
    ASSERT_TRUE(RunLoopUntil([&] { return observed->calls > 0; }, kLiveness));
    ASSERT_EQ(observed->code, kGrpcStatusOk) << observed->message;
    size_t headers = 0;
    for (const auto &[key, value] : service.receivedMetadata)
    {
        headers += key == "traceparent" ? 1 : 0;
    }
    EXPECT_EQ(headers, 1u);
    EXPECT_EQ(service.dispatchTrace.trace_id.bytes, forwarded.trace_id.bytes);
}

// 阶段三(§10.3):两端各记一个 span 并连成一棵树。client span 的父是发起方的 span,它的上下文就是线上的 traceparent,
// 记 rpc.grpc.status_code;服务端 server span 的父是 client span;两边名字都是 "pkg.Svc/Method"。完成回调原样回到发起方的 span。
TEST_F(GrpcTraceLoopbackTest, ClientAndServerSpansAreRecordedAndLinked)
{
    span_test::RecordingSink sink;
    const span_test::ScopedSinkInstall install(&sink);
    const auto observed = std::make_shared<Observed>();
    SendInLoop(observed, 42, kLiveness, {}, /*underTrace=*/true);
    ASSERT_TRUE(RunLoopUntil([&] { return observed->calls > 0; }, kLiveness));
    ASSERT_EQ(observed->code, kGrpcStatusOk) << observed->message;
    const auto *header = FindGrpcMetadata(service.receivedMetadata, "traceparent");
    ASSERT_NE(header, nullptr);
    tracing::TraceContext onWire;
    ASSERT_TRUE(tracing::ParseTraceparent(*header, onWire)) << *header;
    EXPECT_EQ(observed->doneTrace.span_id.bytes, observed->sentTrace.span_id.bytes) << "完成回调原样回到发起方的 span";

    const auto spans = sink.Spans();
    const auto client = std::find_if(spans.begin(), spans.end(),
                                     [](const tracing::SpanRecord &span) { return span.kind == tracing::SpanKind::kClient; });
    const auto server = std::find_if(spans.begin(), spans.end(),
                                     [](const tracing::SpanRecord &span) { return span.kind == tracing::SpanKind::kServer; });
    ASSERT_NE(client, spans.end());
    ASSERT_NE(server, spans.end());
    EXPECT_EQ(client->system, tracing::SpanSystem::kGrpc);
    EXPECT_EQ(client->span_id.bytes, onWire.span_id.bytes);
    EXPECT_EQ(client->parent_span_id.bytes, observed->sentTrace.span_id.bytes);
    ASSERT_TRUE(client->has_grpc_status);
    EXPECT_EQ(client->grpc_status_code, kGrpcStatusOk);
    EXPECT_EQ(client->status, tracing::SpanStatus::kUnset);
    EXPECT_EQ(server->trace_id.bytes, onWire.trace_id.bytes);
    EXPECT_EQ(server->parent_span_id.bytes, client->span_id.bytes);
    EXPECT_TRUE(server->parent_is_remote);
    EXPECT_EQ(client->Name(), server->Name());
    ASSERT_FALSE(client->Name().empty());
    EXPECT_NE(client->Name().front(), '/') << "span 名去掉 :path 开头的 /";
}

// 调用失败(这里是截止到期):client span 标成错误,说明是 gRPC 状态码名,rpc.grpc.status_code 记真实的码。
TEST_F(GrpcTraceLoopbackTest, FailedCallMarksTheClientSpanWithTheGrpcStatus)
{
    span_test::RecordingSink sink;
    const span_test::ScopedSinkInstall install(&sink);
    service.mode = LoopbackDataService::Mode::kHoldBeforeBusiness;
    const auto observed = std::make_shared<Observed>();
    SendInLoop(observed, 7, 500ms, {}, /*underTrace=*/true);
    ASSERT_TRUE(RunLoopUntil([&] { return observed->calls > 0; }, kLiveness));
    EXPECT_EQ(observed->code, kGrpcStatusDeadlineExceeded) << observed->message;
    ASSERT_EQ(service.heldBeforeBusiness.size(), 1u);
    const auto held = service.heldBeforeBusiness.front();
    ASSERT_TRUE(RunLoopUntil([&] { return !held->IsActive(); }, kLiveness));
    held->Proceed();
    RunLoopFor(100ms);

    const auto spans = sink.Spans();
    const auto client = std::find_if(spans.begin(), spans.end(),
                                     [](const tracing::SpanRecord &span) { return span.kind == tracing::SpanKind::kClient; });
    ASSERT_NE(client, spans.end());
    EXPECT_EQ(client->status, tracing::SpanStatus::kError);
    EXPECT_EQ(client->StatusMessage(), "DEADLINE_EXCEEDED");
    ASSERT_TRUE(client->has_grpc_status);
    EXPECT_EQ(client->grpc_status_code, kGrpcStatusDeadlineExceeded);
    // 服务端:调用已由截止收口,之后的 Proceed 不再执行业务;server span 在这里结束并标错,最终状态码不经 GrpcUnaryCall,不记码。
    const auto server = std::find_if(spans.begin(), spans.end(),
                                     [](const tracing::SpanRecord &span) { return span.kind == tracing::SpanKind::kServer; });
    ASSERT_NE(server, spans.end());
    EXPECT_EQ(server->status, tracing::SpanStatus::kError);
    EXPECT_EQ(server->StatusMessage(), "call completed before the handler ran");
    EXPECT_FALSE(server->has_grpc_status);
}

// 守护段异步之后才 Proceed(§10.3):server span 由 GrpcUnaryCall 接过去,量到回复发出为止,派发返回时不交出。
TEST_F(GrpcTraceLoopbackTest, DeferredProceedEndsTheServerSpanWhenTheReplyIsSent)
{
    span_test::RecordingSink sink;
    const span_test::ScopedSinkInstall install(&sink);
    service.mode = LoopbackDataService::Mode::kHoldBeforeBusiness;
    const auto observed = std::make_shared<Observed>();
    SendInLoop(observed, 42, kLiveness, {}, /*underTrace=*/true);
    ASSERT_TRUE(RunLoopUntil([&] { return service.heldBeforeBusiness.size() == 1; }, kLiveness));
    RunLoopFor(50ms);
    const auto serverSpanCount = [&] {
        const auto spans = sink.Spans();
        return std::count_if(spans.begin(), spans.end(),
                             [](const tracing::SpanRecord &span) { return span.kind == tracing::SpanKind::kServer; });
    };
    EXPECT_EQ(serverSpanCount(), 0) << "回复还没发,server span 不该结束";

    service.heldBeforeBusiness.front()->Proceed();
    ASSERT_TRUE(RunLoopUntil([&] { return observed->calls > 0; }, kLiveness));
    ASSERT_EQ(observed->code, kGrpcStatusOk) << observed->message;
    const auto spans = sink.Spans();
    const auto server = std::find_if(spans.begin(), spans.end(),
                                     [](const tracing::SpanRecord &span) { return span.kind == tracing::SpanKind::kServer; });
    ASSERT_NE(server, spans.end());
    EXPECT_EQ(serverSpanCount(), 1);
    ASSERT_TRUE(server->has_grpc_status);
    EXPECT_EQ(server->grpc_status_code, kGrpcStatusOk);
    EXPECT_EQ(server->status, tracing::SpanStatus::kUnset);
    EXPECT_TRUE(server->parent_is_remote);
    EXPECT_GE(server->end_unix_nano - server->start_unix_nano, 50'000'000u) << "量到 Proceed 发出回复,含上面等的 50ms";
}

// 服务端 span 只把服务端的故障码标成错误(OTel gRPC 约定):INVALID_ARGUMENT 是调用方的问题,只记码;
// UNAVAILABLE 是服务端的问题,标错。client span 不论哪种非 OK 都标错。
TEST_F(GrpcTraceLoopbackTest, ServerSpanMarksOnlyServerFaultCodesAsErrors)
{
    span_test::RecordingSink sink;
    const span_test::ScopedSinkInstall install(&sink);
    service.mode = LoopbackDataService::Mode::kReject;
    const auto findServer = [&](uint32_t code) -> std::optional<tracing::SpanRecord> {
        for (const auto &span : sink.Spans())
        {
            if (span.kind == tracing::SpanKind::kServer && span.has_grpc_status && span.grpc_status_code == code)
            {
                return span;
            }
        }
        return std::nullopt;
    };

    constexpr auto kInvalidArgument = static_cast<uint32_t>(muduo_grpc::StatusCode::kInvalidArgument);
    constexpr auto kUnavailable = static_cast<uint32_t>(muduo_grpc::StatusCode::kUnavailable);
    service.rejectStatus = muduo_grpc::Status(muduo_grpc::StatusCode::kInvalidArgument, "bad request");
    const auto invalid = std::make_shared<Observed>();
    SendInLoop(invalid, 1, kLiveness, {}, /*underTrace=*/true);
    ASSERT_TRUE(RunLoopUntil([&] { return invalid->calls > 0; }, kLiveness));
    EXPECT_EQ(invalid->code, kInvalidArgument);

    service.rejectStatus = muduo_grpc::Status(muduo_grpc::StatusCode::kUnavailable, "shutting down");
    const auto unavailable = std::make_shared<Observed>();
    SendInLoop(unavailable, 2, kLiveness, {}, /*underTrace=*/true);
    ASSERT_TRUE(RunLoopUntil([&] { return unavailable->calls > 0; }, kLiveness));
    EXPECT_EQ(unavailable->code, kUnavailable);

    const auto invalidServer = findServer(kInvalidArgument);
    ASSERT_TRUE(invalidServer.has_value());
    EXPECT_EQ(invalidServer->status, tracing::SpanStatus::kUnset);
    const auto unavailableServer = findServer(kUnavailable);
    ASSERT_TRUE(unavailableServer.has_value());
    EXPECT_EQ(unavailableServer->status, tracing::SpanStatus::kError);
    EXPECT_EQ(unavailableServer->StatusMessage(), "shutting down");
    for (const auto &span : sink.Spans())
    {
        if (span.kind == tracing::SpanKind::kClient)
        {
            EXPECT_EQ(span.status, tracing::SpanStatus::kError) << "client span 的非 OK 一律标错";
        }
    }
}

// 实体上没有通道,生成的客户端在本地以失败完成:回调同样回到发起方的 trace(QueueGrpcLocalCompletion 的包装)。
TEST_F(GrpcTraceLoopbackTest, LocalFailureCompletesUnderTheCallerTrace)
{
    registry.remove<MuduoGrpcChannelPtr>(nodeEntity);
    const auto observed = std::make_shared<Observed>();
    SendInLoop(observed, 42, kLiveness, {}, /*underTrace=*/true);
    ASSERT_TRUE(RunLoopUntil([&] { return observed->calls > 0; }, kLiveness));
    EXPECT_NE(observed->code, kGrpcStatusOk);
    ASSERT_TRUE(observed->sentTrace.IsValid());
    EXPECT_EQ(observed->doneTrace.trace_id.bytes, observed->sentTrace.trace_id.bytes);
}

// 本地就失败的调用也记 client span(§10.3):生成的客户端在排本地完成之前调 RecordGrpcLocalFailureSpan。
// 生成代码要 Codex 按新模板重新生成后才带这一行,所以这里直接核对接缝本身:名字去掉开头的 /、记码、标错、父是发起方。
TEST_F(GrpcTraceLoopbackTest, LocalFailureSpanCarriesTheMethodCodeAndReason)
{
    span_test::RecordingSink sink;
    const span_test::ScopedSinkInstall install(&sink);
    tracing::TraceContext caller;
    {
        tracing::ScopedSpan span;
        caller = tracing::Current();
        RecordGrpcLocalFailureSpan(data_service::kDataServiceGetPlayerHomeZoneGrpcPath, kGrpcStatusUnavailable,
                                   "node transport missing or closing");
    }
    RecordGrpcLocalFailureSpan(data_service::kDataServiceGetPlayerHomeZoneGrpcPath, kGrpcStatusUnavailable,
                               "not in a trace");   // 不在 trace 里:什么都不记
    const auto spans = sink.Spans();
    ASSERT_EQ(spans.size(), 1u);
    EXPECT_EQ(spans[0].kind, tracing::SpanKind::kClient);
    EXPECT_EQ(spans[0].system, tracing::SpanSystem::kGrpc);
    EXPECT_EQ(spans[0].parent_span_id.bytes, caller.span_id.bytes);
    EXPECT_EQ(spans[0].status, tracing::SpanStatus::kError);
    EXPECT_EQ(spans[0].StatusMessage(), "node transport missing or closing");
    ASSERT_TRUE(spans[0].has_grpc_status);
    EXPECT_EQ(spans[0].grpc_status_code, kGrpcStatusUnavailable);
    ASSERT_FALSE(spans[0].Name().empty());
    EXPECT_NE(spans[0].Name().front(), '/');
}

// 业务方法体在请求顶层 player_id 的日志上下文里执行,执行完恢复(GrpcUnaryCall::Proceed,§5.5)。
// 不依赖链路追踪钩子:玩家来自请求本身,所以用不装钩子的夹具。用 2^62+1 钉住 64 位原值。
TEST_F(GrpcClientLoopbackTest, BusinessRunsUnderTheRequestPlayerId)
{
    const auto observed = std::make_shared<Observed>();
    SendInLoop(observed, 4611686018427387905ULL, kLiveness);
    ASSERT_TRUE(RunLoopUntil([&] { return observed->calls > 0; }, kLiveness));
    ASSERT_EQ(observed->code, kGrpcStatusOk) << observed->message;
    EXPECT_EQ(service.businessPlayerId, 4611686018427387905ULL);
    EXPECT_EQ(tracing::CurrentPlayerId(), 0u) << "方法体结束后应恢复,loop 线程上不应残留玩家";
}

} // namespace
