#include <gtest/gtest.h>

#include <chrono>
#include <cstdint>
#include <deque>
#include <functional>
#include <memory>
#include <string>
#include <utility>
#include <vector>

#include "logic/pve_llm_director.h"
#include "metrics/prometheus_text.h"
#include "muduo/net/EventLoop.h"
#include "muduo/net/InetAddress.h"
#include "muduo/net/TcpServer.h"

#ifdef _WIN32
#include <winsock2.h>
#else
#include <arpa/inet.h>
#include <netinet/in.h>
#include <sys/socket.h>
#include <unistd.h>
#endif

namespace
{

using battle_ai::HttpParseStatus;
using battle_ai::PveLlmConfig;
using battle_ai::PveLlmDirector;
using battle_ai::SlowBrainHttpRequest;
using battle_ai::SlowBrainHttpResponse;
using battle_ai::SlowBrainTransport;

class FakeSlowBrainTransport final : public SlowBrainTransport
{
public:
    struct PendingCall
    {
        SlowBrainHttpRequest request{};
        std::function<void(SlowBrainHttpResponse)> onDone;
    };

    bool SendAsync(const SlowBrainHttpRequest& request,
                   std::function<void(SlowBrainHttpResponse)> onDone) override
    {
        ++sendCount;
        pending.push_back(PendingCall{request, std::move(onDone)});
        return true;
    }

    void CancelAll() override
    {
        ++cancelAllCount;
        pending.clear();
    }

    bool CompleteNext(SlowBrainHttpResponse resp)
    {
        if (pending.empty())
        {
            return false;
        }
        auto call = std::move(pending.front());
        pending.pop_front();
        if (call.onDone)
        {
            call.onDone(std::move(resp));
        }
        return true;
    }

    std::size_t sendCount{0};
    std::size_t cancelAllCount{0};
    std::deque<PendingCall> pending;
};

turnbattle::MonsterAiTacticalSummary MakeSampleSummary(uint64_t battleId = 9001, uint32_t round = 1)
{
    turnbattle::MonsterAiTacticalSummary summary;
    summary.battleId = battleId;
    summary.roundIndex = round;
    summary.bossActorId = 0x8000000000000001ULL;
    summary.bossTableId = 201;
    summary.bossPhase = turnbattle::BossPhaseId::kPhaseOpening;
    summary.bossHpPermyriad = 8500;
    summary.bossArchetype = turnbattle::MonsterAiArchetype::kTactician;
    summary.aliveMonsterCount = 2;
    summary.aliveEnemyCount = 2;

    turnbattle::EnemyTargetTacticalDigest healer;
    healer.actorId = 9102;
    healer.isPlayer = true;
    healer.hpPermyriad = 7500;
    healer.healerScore = 10000;
    summary.enemies.push_back(healer);
    return summary;
}

PveLlmConfig MakeEnabledTestConfig()
{
    PveLlmConfig cfg;
    cfg.enabled = true;
    cfg.baseUrl = "http://127.0.0.1:11434/v1/chat/completions";
    cfg.model = "qwen2.5:3b";
    cfg.timeoutMs = 1500;
    cfg.intervalRounds = 3;
    cfg.maxInflight = 4;
    cfg.circuitFailureThreshold = 2;
    cfg.circuitCooldownMs = 5000;
    return cfg;
}

SlowBrainHttpResponse MakeOkOpenAiResponse(const std::string& contentJson)
{
    SlowBrainHttpResponse resp;
    resp.transportOk = true;
    resp.statusCode = 200;
    // 转义内容嵌入 OpenAI choices[0].message.content
    std::string escaped;
    escaped.reserve(contentJson.size() + 32);
    for (const char ch : contentJson)
    {
        if (ch == '\\' || ch == '"')
        {
            escaped.push_back('\\');
            escaped.push_back(ch);
        }
        else if (ch == '\n')
        {
            escaped.append("\\n");
        }
        else
        {
            escaped.push_back(ch);
        }
    }
    resp.body = "{\"choices\":[{\"message\":{\"role\":\"assistant\",\"content\":\"" + escaped + "\"}}]}";
    return resp;
}

TEST(PveLlmDirectorTest, ParseOpenAiEndpointUrlValidAndInvalid)
{
    const auto ollama = battle_ai::ParseOpenAiEndpointUrl("http://127.0.0.1:11434/v1/chat/completions");
    ASSERT_TRUE(ollama.has_value());
    EXPECT_FALSE(ollama->useTls);
    EXPECT_EQ("127.0.0.1", ollama->host);
    EXPECT_EQ(11434u, ollama->port);
    EXPECT_EQ("/v1/chat/completions", ollama->path);

    const auto groq = battle_ai::ParseOpenAiEndpointUrl("https://api.groq.com/openai/v1/chat/completions");
    ASSERT_TRUE(groq.has_value());
    EXPECT_TRUE(groq->useTls);
    EXPECT_EQ("api.groq.com", groq->host);
    EXPECT_EQ(443u, groq->port);
    EXPECT_EQ("/openai/v1/chat/completions", groq->path);

    EXPECT_FALSE(battle_ai::ParseOpenAiEndpointUrl("ftp://example.com/v1").has_value());
    EXPECT_FALSE(battle_ai::ParseOpenAiEndpointUrl("https://user:pass@api.groq.com/v1").has_value());
    EXPECT_FALSE(battle_ai::ParseOpenAiEndpointUrl("http://127.0.0.1:99999/v1").has_value());
    EXPECT_FALSE(battle_ai::ParseOpenAiEndpointUrl("http://bad host/v1").has_value());
}

TEST(PveLlmDirectorTest, ParseOpenAiDirectorResponseStripsMarkdownFenceAndClamps)
{
    const std::string fenced =
        "```json\n"
        "{\"stance\":\"hunt_healer\",\"preferred_target_id\":\"9102\",\"ttl_rounds\":9,"
        "\"weight_patch\":{\"focus_healer\":99999,\"focus_low_hp\":-88888,\"skill_bias\":1200},"
        "\"callout\":\"别躲后面偷奶！\"}\n"
        "```";
    const auto resp = MakeOkOpenAiResponse(fenced);
    const auto parsed = battle_ai::ParseOpenAiDirectorResponse(resp.body, /*issuedRound=*/3, /*expectedPhase=*/2);
    ASSERT_TRUE(parsed.has_value());
    EXPECT_EQ(3u, parsed->issuedRound);
    EXPECT_EQ(2u, parsed->expectedPhase);
    EXPECT_EQ(turnbattle::MonsterAiStance::kHuntHealer, parsed->stance);
    EXPECT_EQ(9102u, parsed->preferredTargetId);
    EXPECT_EQ(turnbattle::kMaxDirectorTtlRounds, parsed->ttlRounds);
    EXPECT_EQ(turnbattle::kMaxDirectorWeightDelta, parsed->focusHealerDelta);
    EXPECT_EQ(-turnbattle::kMaxDirectorWeightDelta, parsed->focusLowHpDelta);
    EXPECT_EQ(1200, parsed->skillBiasDelta);
    EXPECT_EQ("别躲后面偷奶！", parsed->callout);

    EXPECT_FALSE(battle_ai::ParseOpenAiDirectorResponse("not json", 1, 2).has_value());
    EXPECT_FALSE(battle_ai::ParseOpenAiDirectorResponse("{\"choices\":[{\"message\":{\"content\":\"hello\"}}]}", 1, 2)
                     .has_value());
}

TEST(PveLlmDirectorTest, TryParseHttp1ResponseHandlesContentLengthChunkedAndErrors)
{
    const std::string clResp =
        "HTTP/1.1 200 OK\r\n"
        "Content-Type: application/json\r\n"
        "Content-Length: 11\r\n"
        "\r\n"
        "{\"ok\":true}";
    const auto clIncomplete = battle_ai::TryParseHttp1Response(std::string_view(clResp).substr(0, clResp.size() - 2), false);
    EXPECT_EQ(HttpParseStatus::kIncomplete, clIncomplete.status);
    const auto clDone = battle_ai::TryParseHttp1Response(clResp, false);
    EXPECT_EQ(HttpParseStatus::kComplete, clDone.status);
    EXPECT_EQ(200, clDone.statusCode);
    EXPECT_EQ("{\"ok\":true}", clDone.body);

    const std::string chunkedResp =
        "HTTP/1.1 200 OK\r\n"
        "Transfer-Encoding: chunked\r\n"
        "\r\n"
        "5\r\nhello\r\n"
        "6\r\n world\r\n"
        "0\r\n\r\n";
    const auto chunkDone = battle_ai::TryParseHttp1Response(chunkedResp, false);
    EXPECT_EQ(HttpParseStatus::kComplete, chunkDone.status);
    EXPECT_EQ("hello world", chunkDone.body);

    const auto bad = battle_ai::TryParseHttp1Response("GARBAGE\r\n\r\n", false);
    EXPECT_EQ(HttpParseStatus::kError, bad.status);
}

TEST(PveLlmDirectorTest, CoroutineAdviceAppliesDirectiveAndDropsStaleEpoch)
{
    muduo::net::EventLoop loop;
    auto fakeTransport = std::make_shared<FakeSlowBrainTransport>();
    auto director = PveLlmDirector::Create(loop, MakeEnabledTestConfig(), fakeTransport);
    ASSERT_TRUE(director->IsEnabled());

    // 1. 新鲜回复: 成功回调应用。
    bool appliedCalled = false;
    turnbattle::MonsterAiDirectorDirective appliedDirective{};
    ASSERT_TRUE(director->RequestAdvice(
        MakeSampleSummary(1001, 2),
        [&](uint64_t bid, const turnbattle::MonsterAiDirectorDirective& dir) {
            EXPECT_EQ(1001u, bid);
            appliedCalled = true;
            appliedDirective = dir;
            return true;
        }));
    EXPECT_EQ(1u, fakeTransport->sendCount);
    EXPECT_EQ(1u, director->SnapshotMetrics().inflight);

    loop.runInLoop([&] {
        ASSERT_TRUE(fakeTransport->CompleteNext(
            MakeOkOpenAiResponse("{\"stance\":\"burst_low_hp\",\"weight_patch\":{\"focus_low_hp\":1500},\"callout\":\"收割残血\"}")));
        loop.queueInLoop([&] { loop.quit(); });
    });
    loop.loop();

    EXPECT_TRUE(appliedCalled);
    EXPECT_EQ(turnbattle::MonsterAiStance::kBurstLowHp, appliedDirective.stance);
    EXPECT_EQ(1500, appliedDirective.focusLowHpDelta);
    EXPECT_EQ(1u, director->SnapshotMetrics().applied);
    EXPECT_EQ(0u, director->SnapshotMetrics().inflight);

    // 2. 过期战场(onApply 返回 false): 记 stale 指标,不触发失败熔断。
    ASSERT_TRUE(director->RequestAdvice(
        MakeSampleSummary(1002, 1),
        [](uint64_t, const turnbattle::MonsterAiDirectorDirective&) { return false; }));
    loop.runInLoop([&] {
        ASSERT_TRUE(fakeTransport->CompleteNext(MakeOkOpenAiResponse("{\"stance\":\"fortify\"}")));
        loop.queueInLoop([&] { loop.quit(); });
    });
    loop.loop();

    const auto m = director->SnapshotMetrics();
    EXPECT_EQ(1u, m.applied);
    EXPECT_EQ(1u, m.stale);
    EXPECT_FALSE(m.circuitOpen);
}

TEST(PveLlmDirectorTest, CircuitBreakerOpensOnConsecutive429AndRecoversHalfOpen)
{
    muduo::net::EventLoop loop;
    auto fakeTransport = std::make_shared<FakeSlowBrainTransport>();
    auto now = std::chrono::steady_clock::time_point{std::chrono::seconds(100)};
    auto cfg = MakeEnabledTestConfig();
    cfg.circuitFailureThreshold = 2;
    cfg.circuitCooldownMs = 5000;

    auto director = PveLlmDirector::Create(loop, cfg, fakeTransport, [&now] { return now; });

    auto fail429 = [&] {
        ASSERT_TRUE(director->RequestAdvice(MakeSampleSummary(), [](uint64_t, const auto&) { return true; }));
        loop.runInLoop([&] {
            SlowBrainHttpResponse resp;
            resp.transportOk = true;
            resp.statusCode = 429;
            ASSERT_TRUE(fakeTransport->CompleteNext(std::move(resp)));
            loop.queueInLoop([&] { loop.quit(); });
        });
        loop.loop();
    };

    fail429();
    EXPECT_FALSE(director->SnapshotMetrics().circuitOpen);
    fail429();
    EXPECT_TRUE(director->SnapshotMetrics().circuitOpen);
    EXPECT_EQ(2u, director->SnapshotMetrics().rateLimited);

    // 冷却期内直接拒绝,不发网络请求。
    EXPECT_FALSE(director->RequestAdvice(MakeSampleSummary(), [](uint64_t, const auto&) { return true; }));
    EXPECT_EQ(1u, director->SnapshotMetrics().circuitOpenRejected);
    EXPECT_EQ(2u, fakeTransport->sendCount);

    // 冷却到期后允许唯一一次半开探测,成功后熔断关闭。
    now += std::chrono::seconds(6);
    ASSERT_TRUE(director->RequestAdvice(MakeSampleSummary(), [](uint64_t, const auto&) { return true; }));
    // 半开探测在途时拒绝并发第二条。
    EXPECT_FALSE(director->RequestAdvice(MakeSampleSummary(), [](uint64_t, const auto&) { return true; }));
    EXPECT_EQ(2u, director->SnapshotMetrics().circuitOpenRejected);

    loop.runInLoop([&] {
        ASSERT_TRUE(fakeTransport->CompleteNext(MakeOkOpenAiResponse("{\"stance\":\"pressure_all\"}")));
        loop.queueInLoop([&] { loop.quit(); });
    });
    loop.loop();

    const auto m = director->SnapshotMetrics();
    EXPECT_FALSE(m.circuitOpen);
    EXPECT_EQ(1u, m.applied);
    EXPECT_EQ(0u, m.inflight);
}

TEST(PveLlmDirectorTest, ConcurrencySemaphoreRejectsExcessInflight)
{
    muduo::net::EventLoop loop;
    auto fakeTransport = std::make_shared<FakeSlowBrainTransport>();
    auto cfg = MakeEnabledTestConfig();
    cfg.maxInflight = 1;
    auto director = PveLlmDirector::Create(loop, cfg, fakeTransport);

    ASSERT_TRUE(director->RequestAdvice(MakeSampleSummary(1, 1), [](uint64_t, const auto&) { return true; }));
    EXPECT_FALSE(director->RequestAdvice(MakeSampleSummary(2, 1), [](uint64_t, const auto&) { return true; }));
    EXPECT_EQ(1u, director->SnapshotMetrics().concurrencyFullRejected);

    loop.runInLoop([&] {
        ASSERT_TRUE(fakeTransport->CompleteNext(MakeOkOpenAiResponse("{\"stance\":\"fortify\"}")));
        loop.queueInLoop([&] { loop.quit(); });
    });
    loop.loop();

    EXPECT_EQ(0u, director->SnapshotMetrics().inflight);
    EXPECT_EQ(1u, director->SnapshotMetrics().applied);
}

// 必测生命周期回归(AGENTS.md §11.7):先销毁 PveLlmDirector,再让滞后的传输回调在 EventLoop 触发,
// 断言零崩溃、零业务副作用。
TEST(PveLlmDirectorTest, DestroyBeforeCallbackDoesNotCrashOrMutateState)
{
    muduo::net::EventLoop loop;
    auto fakeTransport = std::make_shared<FakeSlowBrainTransport>();
    bool applyCalled = false;

    std::function<void(SlowBrainHttpResponse)> stolenCallback;
    {
        auto director = PveLlmDirector::Create(loop, MakeEnabledTestConfig(), fakeTransport);
        ASSERT_TRUE(director->RequestAdvice(
            MakeSampleSummary(777, 1),
            [&applyCalled](uint64_t, const turnbattle::MonsterAiDirectorDirective&) {
                applyCalled = true;
                return true;
            }));
        ASSERT_EQ(1u, fakeTransport->pending.size());
        // 模拟底层连接尚未感知 CancelAll 时,滞后回调仍已被排队。
        stolenCallback = fakeTransport->pending.front().onDone;
        // 离开作用域销毁 director(析构触发 Stop() 取消协程与连接)。
    }

    loop.runInLoop([&] {
        if (stolenCallback)
        {
            stolenCallback(MakeOkOpenAiResponse("{\"stance\":\"hunt_healer\"}"));
        }
        loop.queueInLoop([&] { loop.quit(); });
    });
    loop.loop();

    EXPECT_FALSE(applyCalled);
    EXPECT_GE(fakeTransport->cancelAllCount, 1u);
}

uint16_t FindFreeLoopbackPort()
{
#ifdef _WIN32
    static const bool initialized = [] {
        WSADATA data{};
        return WSAStartup(MAKEWORD(2, 2), &data) == 0;
    }();
    (void)initialized;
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
    if (::bind(s, reinterpret_cast<sockaddr*>(&addr), sizeof(addr)) == 0 &&
        ::getsockname(s, reinterpret_cast<sockaddr*>(&addr), &len) == 0)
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

// 真实 muduo 非阻塞 HTTP 回环端到端测试(零额外线程,在同一 EventLoop 跑模拟 OpenAI 服务与慢脑协程)。
TEST(PveLlmDirectorTest, LoopbackMuduoHttpTransportEndToEnd)
{
    muduo::net::EventLoop loop;
    const uint16_t port = FindFreeLoopbackPort();
    ASSERT_NE(0u, port);
    auto mockOpenAi = std::make_unique<muduo::net::TcpServer>(
        &loop, muduo::net::InetAddress("127.0.0.1", port), "mock-openai");
    std::string receivedReq;
    mockOpenAi->setMessageCallback(
        [&receivedReq](const muduo::net::TcpConnectionPtr& conn, muduo::net::Buffer* buf, muduo::Timestamp) {
            receivedReq.append(buf->retrieveAllAsString());
            if (receivedReq.find("\r\n\r\n") != std::string::npos)
            {
                const std::string body =
                    "{\"choices\":[{\"message\":{\"content\":\"{\\\"stance\\\":\\\"disrupt_carry\\\","
                    "\\\"weight_patch\\\":{\\\"focus_threat\\\":2200},\\\"callout\\\":\\\"封住主力！\\\"}\"}}]}";
                const std::string http =
                    "HTTP/1.1 200 OK\r\n"
                    "Content-Type: application/json\r\n"
                    "Content-Length: " +
                    std::to_string(body.size()) +
                    "\r\n"
                    "Connection: close\r\n\r\n" +
                    body;
                conn->send(http);
            }
        });
    mockOpenAi->start();

    PveLlmConfig cfg = MakeEnabledTestConfig();
    cfg.baseUrl = "http://127.0.0.1:" + std::to_string(port) + "/v1/chat/completions";
    cfg.apiKey = "test-secret-token";
    cfg.timeoutMs = 2000;

    auto director = PveLlmDirector::Create(loop, cfg);
    bool applied = false;
    turnbattle::MonsterAiDirectorDirective got{};
    auto shutdownLoop = [&loop, &mockOpenAi, &director]() {
        director->Stop();
        mockOpenAi.reset();
        // 两跳 queueInLoop 再 quit(AGENTS.md §11.7):让 TcpServer/TcpClient 的 forceCloseInLoop 与 connectDestroyed 全部排空。
        loop.queueInLoop([&loop] {
            loop.queueInLoop([&loop] {
                loop.queueInLoop([&loop] { loop.quit(); });
            });
        });
    };
    ASSERT_TRUE(director->RequestAdvice(
        MakeSampleSummary(5555, 1),
        [&](uint64_t bid, const turnbattle::MonsterAiDirectorDirective& dir) {
            EXPECT_EQ(5555u, bid);
            applied = true;
            got = dir;
            loop.queueInLoop(shutdownLoop);
            return true;
        }));

    const auto guardTimer = loop.runAfter(2.0, shutdownLoop);
    loop.loop();
    loop.cancel(guardTimer);

    EXPECT_TRUE(applied);
    EXPECT_EQ(turnbattle::MonsterAiStance::kDisruptCarry, got.stance);
    EXPECT_EQ(2200, got.focusThreatDelta);
    EXPECT_EQ("封住主力！", got.callout);
    EXPECT_NE(std::string::npos, receivedReq.find("Authorization: Bearer test-secret-token"));
    EXPECT_EQ(1u, director->SnapshotMetrics().applied);

    prometheus_text::Writer writer;
    director->CollectMetrics(writer);
    const std::string& prom = writer.Text();
    EXPECT_NE(std::string::npos, prom.find("battle_pve_llm_requests_total{result=\"applied\"} 1"));
    EXPECT_NE(std::string::npos, prom.find("battle_pve_llm_inflight 0"));
}

} // namespace
