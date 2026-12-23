#pragma once

#include <chrono>
#include <cstddef>
#include <cstdint>
#include <functional>
#include <memory>
#include <optional>
#include <string>
#include <string_view>

#include "core/async/loop_task_scope.h"
#include "system/dungeon_monster_ai.h"

namespace muduo::net
{
class EventLoop;
}

namespace prometheus_text
{
class Writer;
}

// 战斗节点 PvE 异步 LLM 慢脑导演(零新线程、零阻塞 EventLoop、无裸指针成员、默认关闭)。
//
// 架构定位:
// 1. 仅面向 OpenAI 兼容 Chat Completions 接口(本地免费 Ollama http://127.0.0.1:11434/v1/chat/completions
//    或云端免费额度 https://.../v1/chat/completions)。
// 2. 借助 LoopTaskScope + loop_async::AwaitCallback(C++20 Boost.Asio awaitable 协程)在主 muduo EventLoop 异步发起
//    非阻塞 HTTP/HTTPS 请求,不新建任何工作线程。
// 3. 绝不做微操:只把脱敏战术摘要发给慢脑,只接收限幅权重补丁 + 宏观姿态 + 战术喊话;
//    回调恢复时由调用方核对房间存活、回合/阶段 epoch,超时/429/解析失败/熔断全部无感降级到本地快脑。
namespace battle_ai
{

struct LlmHttpEndpoint
{
    bool useTls{false};
    std::string host{};
    uint16_t port{80};
    std::string path{"/v1/chat/completions"};
};

// 解析 OpenAI 兼容端点 URL(支持 http:// 与 https://,拒绝空白、控制字符与内嵌凭据)。
[[nodiscard]] std::optional<LlmHttpEndpoint> ParseOpenAiEndpointUrl(std::string_view url);

struct PveLlmConfig
{
    bool enabled{false};
    std::string baseUrl{};
    std::string apiKey{}; // 仅放 Authorization 头,严禁写入日志或指标
    std::string model{"qwen2.5:3b"};
    uint32_t timeoutMs{2500};
    uint32_t intervalRounds{3};
    uint32_t maxInflight{8};
    uint32_t circuitFailureThreshold{5};
    uint32_t circuitCooldownMs{30000};
    bool verifyTlsPeer{true};
};

// 从环境变量加载慢脑配置(缺省关闭;超范围参数自动夹紧到安全区间)。
[[nodiscard]] PveLlmConfig LoadPveLlmConfigFromEnv(
    const std::function<const char*(const char*)>& envLookup = nullptr);

struct SlowBrainHttpRequest
{
    LlmHttpEndpoint endpoint{};
    std::string authorizationBearer{};
    std::string bodyJson{};
    std::chrono::milliseconds timeout{2500};
};

struct SlowBrainHttpResponse
{
    bool transportOk{false};
    bool timedOut{false};
    long statusCode{0};
    std::string body{};
    std::string error{};

    [[nodiscard]] bool Ok() const noexcept
    {
        return transportOk && !timedOut && statusCode >= 200 && statusCode < 300;
    }
};

// 策略/适配器接缝:隔离慢脑业务编排与底层非阻塞网络传输,单测可零网络注入假传输。
class SlowBrainTransport
{
public:
    virtual ~SlowBrainTransport() = default;

    // 只在 EventLoop 线程调用;返回 true 承诺 onDone 在 EventLoop 线程被调用恰好一次(除非被 CancelAll 中止)。
    virtual bool SendAsync(const SlowBrainHttpRequest& request,
                           std::function<void(SlowBrainHttpResponse)> onDone) = 0;

    // 取消全部在途请求并释放连接(用于停机排空与对象析构)。
    virtual void CancelAll() = 0;
};

// 生产默认非阻塞传输:基于 muduo TcpClient + BoringSSL 内存 BIO(零新线程,支持 http:// 与 https://)。
[[nodiscard]] std::shared_ptr<SlowBrainTransport> CreateMuduoHttpSlowBrainTransport(
    muduo::net::EventLoop& loop,
    bool verifyTlsPeer = true);

// 将脱敏局势摘要编码为 OpenAI Chat Completions JSON 请求体(走 Protobuf Struct 序列化,防 JSON 注入)。
[[nodiscard]] std::string BuildOpenAiChatRequestJson(
    const turnbattle::MonsterAiTacticalSummary& summary,
    std::string_view model);

// 解析 OpenAI Chat Completions 响应正文(自动剥离免费模型常见的 ```json 代码块围栏)并硬限幅。
[[nodiscard]] std::optional<turnbattle::MonsterAiDirectorDirective> ParseOpenAiDirectorResponse(
    std::string_view responseBody,
    uint32_t issuedRound,
    uint32_t expectedPhase);

// 解析单个 HTTP/1.1 响应帧(含 Content-Length 与 chunked 解码;用于传输层与单元测试)。
enum class HttpParseStatus : uint8_t
{
    kIncomplete = 0,
    kComplete = 1,
    kError = 2,
};

struct ParsedHttpResponse
{
    HttpParseStatus status{HttpParseStatus::kIncomplete};
    long statusCode{0};
    std::string body{};
};

[[nodiscard]] ParsedHttpResponse TryParseHttp1Response(std::string_view raw, bool eofReached);

// 节点级异步 LLM 慢脑导演:通过 Create() 工厂构造以保证 enable_shared_from_this 生命周期安全。
class PveLlmDirector final : public std::enable_shared_from_this<PveLlmDirector>
{
    struct PrivateTag
    {
    };

public:
    using ClockFn = std::function<std::chrono::steady_clock::time_point()>;
    using ApplyDirectiveFn = std::function<bool(uint64_t battleId, const turnbattle::MonsterAiDirectorDirective&)>;

    struct Metrics
    {
        uint64_t applied{0};
        uint64_t stale{0};
        uint64_t timeout{0};
        uint64_t transportError{0};
        uint64_t parseError{0};
        uint64_t rateLimited{0};
        uint64_t circuitOpenRejected{0};
        uint64_t concurrencyFullRejected{0};
        uint64_t inflight{0};
        bool circuitOpen{false};
    };

    PveLlmDirector(PrivateTag,
                   muduo::net::EventLoop& loop,
                   PveLlmConfig config,
                   std::shared_ptr<SlowBrainTransport> transport,
                   ClockFn clock);
    ~PveLlmDirector();

    PveLlmDirector(const PveLlmDirector&) = delete;
    PveLlmDirector& operator=(const PveLlmDirector&) = delete;

    static std::shared_ptr<PveLlmDirector> Create(
        muduo::net::EventLoop& loop,
        PveLlmConfig config,
        std::shared_ptr<SlowBrainTransport> transport = nullptr,
        ClockFn clock = nullptr);

    [[nodiscard]] bool IsEnabled() const noexcept { return activeEnabled; }
    [[nodiscard]] const PveLlmConfig& Config() const noexcept { return config; }

    // 频控判定:首回合、Boss 阶段切换、或距上次触发满 intervalRounds 回合时允许发起异步慢脑建议。
    [[nodiscard]] bool ShouldTriggerForRound(uint32_t roundIndex,
                                             turnbattle::BossPhaseId phase,
                                             uint32_t lastTriggeredRound,
                                             std::optional<turnbattle::BossPhaseId> lastTriggeredPhase) const noexcept;

    // 异步发起一次慢脑推理协程(绝不阻塞调用方)。返回 false 表示未启用、熔断打开或并发已满(本地快脑照常兜底)。
    bool RequestAdvice(const turnbattle::MonsterAiTacticalSummary& summary, ApplyDirectiveFn onApply);

    // 取消全部在途协程与网络连接(停机排空与析构前调用)。
    void Stop();

    [[nodiscard]] Metrics SnapshotMetrics() const noexcept;
    void CollectMetrics(prometheus_text::Writer& writer) const;

private:
    [[nodiscard]] std::chrono::steady_clock::time_point Now() const;
    [[nodiscard]] bool IsCircuitOpenLocked(std::chrono::steady_clock::time_point now);
    void RecordSuccess();
    void RecordFailure(std::chrono::steady_clock::time_point now);

    muduo::net::EventLoop& loop;
    PveLlmConfig config{};
    std::optional<LlmHttpEndpoint> parsedEndpoint{};
    bool activeEnabled{false};
    std::shared_ptr<SlowBrainTransport> transport;
    ClockFn clock;
    LoopTaskScope taskScope;

    uint32_t consecutiveFailures{0};
    bool circuitOpen{false};
    bool halfOpenProbeInFlight{false};
    std::chrono::steady_clock::time_point circuitOpenUntil{};
    Metrics metrics{};
};

} // namespace battle_ai
