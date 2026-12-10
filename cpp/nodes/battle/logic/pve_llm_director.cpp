#include "logic/pve_llm_director.h"

#define BOOST_COBALT_NO_LIB 1
#include <boost/cobalt/task.hpp>

#include <algorithm>
#include <array>
#include <cctype>
#include <cmath>
#include <cstdlib>
#include <limits>
#include <unordered_map>
#include <utility>

#include <openssl/bio.h>
#include <openssl/err.h>
#include <openssl/ssl.h>

#include "core/async/coroutine_callback.h"
#include "google/protobuf/struct.pb.h"
#include "google/protobuf/util/json_util.h"
#include "metrics/prometheus_text.h"
#include "muduo/base/Logging.h"
#include "muduo/net/Buffer.h"
#include "muduo/net/EventLoop.h"
#include "muduo/net/InetAddress.h"
#include "muduo/net/TcpClient.h"
#include "muduo/net/TimerId.h"
#include "muduo_grpc/address.h"

namespace battle_ai
{
namespace
{

constexpr std::size_t kMaxHttpResponseBytes = 256u * 1024u;
constexpr std::size_t kMaxHttpHeaderBytes = 16u * 1024u;
constexpr uint32_t kMinTimeoutMs = 300;
constexpr uint32_t kMaxTimeoutMs = 10000;
constexpr uint32_t kMinIntervalRounds = 1;
constexpr uint32_t kMaxIntervalRounds = 10;
constexpr uint32_t kMinMaxInflight = 1;
constexpr uint32_t kMaxMaxInflight = 64;
constexpr uint32_t kMinCircuitFailures = 1;
constexpr uint32_t kMaxCircuitFailures = 50;
constexpr uint32_t kMinCircuitCooldownMs = 1000;
constexpr uint32_t kMaxCircuitCooldownMs = 300000;

struct SslCtxDeleter
{
    void operator()(SSL_CTX* ctx) const noexcept
    {
        if (ctx != nullptr)
        {
            SSL_CTX_free(ctx);
        }
    }
};

struct SslDeleter
{
    void operator()(SSL* ssl) const noexcept
    {
        if (ssl != nullptr)
        {
            SSL_free(ssl);
        }
    }
};

char ToLowerAscii(char c) noexcept
{
    return (c >= 'A' && c <= 'Z') ? static_cast<char>(c - 'A' + 'a') : c;
}

bool EqualsIgnoreCase(std::string_view a, std::string_view b) noexcept
{
    if (a.size() != b.size())
    {
        return false;
    }
    for (std::size_t i = 0; i < a.size(); ++i)
    {
        if (ToLowerAscii(a[i]) != ToLowerAscii(b[i]))
        {
            return false;
        }
    }
    return true;
}

bool StartsWithIgnoreCase(std::string_view text, std::string_view prefix) noexcept
{
    return text.size() >= prefix.size() && EqualsIgnoreCase(text.substr(0, prefix.size()), prefix);
}

std::string_view TrimAscii(std::string_view text) noexcept
{
    while (!text.empty() && (text.front() == ' ' || text.front() == '\t' || text.front() == '\r' || text.front() == '\n'))
    {
        text.remove_prefix(1);
    }
    while (!text.empty() && (text.back() == ' ' || text.back() == '\t' || text.back() == '\r' || text.back() == '\n'))
    {
        text.remove_suffix(1);
    }
    return text;
}

bool IsHostChar(char c) noexcept
{
    return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '.';
}

std::optional<uint16_t> ParsePort(std::string_view digits) noexcept
{
    if (digits.empty() || digits.size() > 5 || digits.front() == '0')
    {
        return std::nullopt;
    }
    uint32_t value = 0;
    for (const char c : digits)
    {
        if (c < '0' || c > '9')
        {
            return std::nullopt;
        }
        value = value * 10u + static_cast<uint32_t>(c - '0');
    }
    if (value == 0u || value > 65535u)
    {
        return std::nullopt;
    }
    return static_cast<uint16_t>(value);
}

std::optional<uint32_t> ParseUnsignedEnv(std::string_view raw) noexcept
{
    raw = TrimAscii(raw);
    if (raw.empty() || raw.size() > 10)
    {
        return std::nullopt;
    }
    uint64_t value = 0;
    for (const char c : raw)
    {
        if (c < '0' || c > '9')
        {
            return std::nullopt;
        }
        value = value * 10ULL + static_cast<uint64_t>(c - '0');
        if (value > std::numeric_limits<uint32_t>::max())
        {
            return std::nullopt;
        }
    }
    return static_cast<uint32_t>(value);
}

bool ParseBoolEnv(std::string_view raw, bool defaultValue) noexcept
{
    raw = TrimAscii(raw);
    if (raw.empty())
    {
        return defaultValue;
    }
    if (raw == "1" || EqualsIgnoreCase(raw, "true") || EqualsIgnoreCase(raw, "yes") || EqualsIgnoreCase(raw, "on"))
    {
        return true;
    }
    if (raw == "0" || EqualsIgnoreCase(raw, "false") || EqualsIgnoreCase(raw, "no") || EqualsIgnoreCase(raw, "off"))
    {
        return false;
    }
    return defaultValue;
}

std::optional<std::size_t> ParseDecimalSize(std::string_view digits) noexcept
{
    digits = TrimAscii(digits);
    if (digits.empty())
    {
        return std::nullopt;
    }
    std::size_t value = 0;
    for (const char c : digits)
    {
        if (c < '0' || c > '9')
        {
            return std::nullopt;
        }
        const std::size_t digit = static_cast<std::size_t>(c - '0');
        if (value > (std::numeric_limits<std::size_t>::max() - digit) / 10u)
        {
            return std::nullopt;
        }
        value = value * 10u + digit;
    }
    return value;
}

int HexDigit(char c) noexcept
{
    if (c >= '0' && c <= '9') return c - '0';
    if (c >= 'a' && c <= 'f') return c - 'a' + 10;
    if (c >= 'A' && c <= 'F') return c - 'A' + 10;
    return -1;
}

bool LastTokenIsChunked(std::string_view value) noexcept
{
    const std::size_t comma = value.rfind(',');
    const std::string_view last = (comma == std::string_view::npos) ? value : value.substr(comma + 1);
    return EqualsIgnoreCase(TrimAscii(last), "chunked");
}

// 解码 chunked 响应正文;返回值区分未收完、收完与格式错误。
ParsedHttpResponse DecodeChunkedBody(std::string_view data, std::size_t start, long statusCode)
{
    ParsedHttpResponse out;
    out.statusCode = statusCode;
    std::size_t offset = start;
    std::string decoded;
    for (;;)
    {
        const std::size_t lineEnd = data.find("\r\n", offset);
        if (lineEnd == std::string_view::npos)
        {
            if (data.size() - offset > 1024u)
            {
                out.status = HttpParseStatus::kError;
            }
            return out;
        }
        std::string_view sizeLine = data.substr(offset, lineEnd - offset);
        if (const std::size_t semi = sizeLine.find(';'); semi != std::string_view::npos)
        {
            sizeLine = sizeLine.substr(0, semi);
        }
        sizeLine = TrimAscii(sizeLine);
        if (sizeLine.empty() || sizeLine.size() > 12u)
        {
            out.status = HttpParseStatus::kError;
            return out;
        }
        std::size_t chunkSize = 0;
        for (const char c : sizeLine)
        {
            const int d = HexDigit(c);
            if (d < 0)
            {
                out.status = HttpParseStatus::kError;
                return out;
            }
            chunkSize = chunkSize * 16u + static_cast<std::size_t>(d);
            if (chunkSize > kMaxHttpResponseBytes)
            {
                out.status = HttpParseStatus::kError;
                return out;
            }
        }
        offset = lineEnd + 2u;
        if (chunkSize == 0u)
        {
            // 读到空行终止 trailer 段。
            for (;;)
            {
                const std::size_t trailerEnd = data.find("\r\n", offset);
                if (trailerEnd == std::string_view::npos)
                {
                    return out;
                }
                const bool isEmpty = (trailerEnd == offset);
                offset = trailerEnd + 2u;
                if (isEmpty)
                {
                    out.status = HttpParseStatus::kComplete;
                    out.body = std::move(decoded);
                    return out;
                }
            }
        }
        if (data.size() - offset < chunkSize + 2u)
        {
            return out;
        }
        if (decoded.size() + chunkSize > kMaxHttpResponseBytes)
        {
            out.status = HttpParseStatus::kError;
            return out;
        }
        decoded.append(data.data() + offset, chunkSize);
        offset += chunkSize;
        if (data[offset] != '\r' || data[offset + 1u] != '\n')
        {
            out.status = HttpParseStatus::kError;
            return out;
        }
        offset += 2u;
    }
}

std::string BuildHttp1PostRequest(const SlowBrainHttpRequest& req)
{
    std::string raw;
    raw.reserve(256u + req.endpoint.host.size() + req.endpoint.path.size() + req.bodyJson.size());
    raw.append("POST ").append(req.endpoint.path).append(" HTTP/1.1\r\n");
    raw.append("Host: ").append(req.endpoint.host);
    const bool isDefaultPort = (!req.endpoint.useTls && req.endpoint.port == 80u) ||
                               (req.endpoint.useTls && req.endpoint.port == 443u);
    if (!isDefaultPort)
    {
        raw.append(":").append(std::to_string(req.endpoint.port));
    }
    raw.append("\r\n");
    raw.append("User-Agent: mmorpg-battle-slow-brain/1.0\r\n");
    raw.append("Content-Type: application/json\r\n");
    raw.append("Accept: application/json\r\n");
    raw.append("Connection: close\r\n");
    if (!req.authorizationBearer.empty())
    {
        raw.append("Authorization: Bearer ").append(req.authorizationBearer).append("\r\n");
    }
    raw.append("Content-Length: ").append(std::to_string(req.bodyJson.size())).append("\r\n");
    raw.append("\r\n");
    raw.append(req.bodyJson);
    return raw;
}

std::optional<muduo::net::InetAddress> ResolveEndpointAddress(const LlmHttpEndpoint& endpoint)
{
    if (muduo_grpc::IsCanonicalIpv4(endpoint.host))
    {
        return muduo::net::InetAddress(endpoint.host, endpoint.port);
    }
    muduo::net::InetAddress addr(endpoint.port);
    if (!muduo::net::InetAddress::resolve(endpoint.host, &addr))
    {
        return std::nullopt;
    }
    return addr;
}

// 从大模型返回的自由文本中剥离 ```json 围栏或前后闲聊,定位最外层 JSON 对象。
std::optional<std::string_view> ExtractJsonObjectSlice(std::string_view text) noexcept
{
    text = TrimAscii(text);
    if (text.empty())
    {
        return std::nullopt;
    }
    if (text.size() >= 3 && text.substr(0, 3) == "```")
    {
        const std::size_t nl = text.find('\n');
        if (nl != std::string_view::npos)
        {
            text = text.substr(nl + 1u);
            if (const std::size_t fenceEnd = text.rfind("```"); fenceEnd != std::string_view::npos)
            {
                text = text.substr(0, fenceEnd);
            }
            text = TrimAscii(text);
        }
    }
    const std::size_t firstBrace = text.find('{');
    const std::size_t lastBrace = text.rfind('}');
    if (firstBrace == std::string_view::npos || lastBrace == std::string_view::npos || lastBrace < firstBrace)
    {
        return std::nullopt;
    }
    return text.substr(firstBrace, lastBrace - firstBrace + 1u);
}

std::optional<std::reference_wrapper<const google::protobuf::Value>> FindJsonField(
    const google::protobuf::Struct& obj,
    const std::string& name)
{
    const auto it = obj.fields().find(name);
    if (it == obj.fields().end() || it->second.kind_case() == google::protobuf::Value::kNullValue)
    {
        return std::nullopt;
    }
    return std::cref(it->second);
}

std::optional<int32_t> ReadInt32Field(const google::protobuf::Struct& obj, const std::string& name)
{
    const auto valOpt = FindJsonField(obj, name);
    if (!valOpt.has_value())
    {
        return std::nullopt;
    }
    const auto& val = valOpt->get();
    if (val.kind_case() == google::protobuf::Value::kNumberValue)
    {
        const double num = val.number_value();
        if (!std::isfinite(num))
        {
            return std::nullopt;
        }
        const double clamped = std::clamp(std::round(num),
                                          static_cast<double>(std::numeric_limits<int32_t>::min()),
                                          static_cast<double>(std::numeric_limits<int32_t>::max()));
        return static_cast<int32_t>(clamped);
    }
    return std::nullopt;
}

std::optional<uint64_t> ReadUint64Field(const google::protobuf::Struct& obj, const std::string& name)
{
    const auto valOpt = FindJsonField(obj, name);
    if (!valOpt.has_value())
    {
        return std::nullopt;
    }
    const auto& val = valOpt->get();
    if (val.kind_case() == google::protobuf::Value::kNumberValue)
    {
        const double num = val.number_value();
        if (!std::isfinite(num) || num < 0.0)
        {
            return std::nullopt;
        }
        return static_cast<uint64_t>(std::round(num));
    }
    if (val.kind_case() == google::protobuf::Value::kStringValue)
    {
        const std::string_view text = TrimAscii(val.string_value());
        if (text.empty() || text.size() > 20u)
        {
            return std::nullopt;
        }
        uint64_t out = 0;
        for (const char c : text)
        {
            if (c < '0' || c > '9')
            {
                return std::nullopt;
            }
            const uint64_t digit = static_cast<uint64_t>(c - '0');
            if (out > (std::numeric_limits<uint64_t>::max() - digit) / 10ULL)
            {
                return std::nullopt;
            }
            out = out * 10ULL + digit;
        }
        return out;
    }
    return std::nullopt;
}

std::string ReadStringField(const google::protobuf::Struct& obj, const std::string& name)
{
    const auto valOpt = FindJsonField(obj, name);
    if (!valOpt.has_value() || valOpt->get().kind_case() != google::protobuf::Value::kStringValue)
    {
        return {};
    }
    return valOpt->get().string_value();
}

// 单次非阻塞 HTTP/HTTPS 请求(挂在主 muduo EventLoop,无裸指针成员,回调全绑 weak_ptr)。
class HttpAttempt final : public std::enable_shared_from_this<HttpAttempt>
{
    struct PrivateTag
    {
    };

public:
    using OnReleaseFn = std::function<void(uint64_t attemptId)>;

    HttpAttempt(PrivateTag,
                muduo::net::EventLoop& loop,
                const muduo::net::InetAddress& address,
                uint64_t id,
                SlowBrainHttpRequest request,
                std::shared_ptr<SSL_CTX> tlsCtx,
                bool verifyTlsPeer,
                std::function<void(SlowBrainHttpResponse)> onDone,
                OnReleaseFn onRelease)
        : loop(loop),
          client(&loop, address, "pve-llm#" + std::to_string(id)),
          id(id),
          request(std::move(request)),
          wireRequest(BuildHttp1PostRequest(this->request)),
          tlsCtx(std::move(tlsCtx)),
          verifyTlsPeer(verifyTlsPeer),
          onDone(std::move(onDone)),
          onRelease(std::move(onRelease))
    {
    }

    ~HttpAttempt()
    {
        CancelTimer();
        if (const auto conn = client.connection())
        {
            conn->forceClose();
        }
    }

    HttpAttempt(const HttpAttempt&) = delete;
    HttpAttempt& operator=(const HttpAttempt&) = delete;

    static std::shared_ptr<HttpAttempt> Create(muduo::net::EventLoop& loop,
                                               const muduo::net::InetAddress& address,
                                               uint64_t id,
                                               SlowBrainHttpRequest request,
                                               std::shared_ptr<SSL_CTX> tlsCtx,
                                               bool verifyTlsPeer,
                                               std::function<void(SlowBrainHttpResponse)> onDone,
                                               OnReleaseFn onRelease)
    {
        return std::make_shared<HttpAttempt>(PrivateTag{}, loop, address, id, std::move(request), std::move(tlsCtx),
                                             verifyTlsPeer, std::move(onDone), std::move(onRelease));
    }

    void Start()
    {
        loop.assertInLoopThread();
        if (weak_from_this().expired())
        {
            LOG_FATAL << "HttpAttempt::Start called without shared_ptr ownership";
        }
        std::weak_ptr<HttpAttempt> weakSelf = weak_from_this();
        client.setConnectionCallback([weakSelf](const muduo::net::TcpConnectionPtr& conn) {
            if (const auto self = weakSelf.lock())
            {
                self->OnConnection(conn);
            }
        });
        client.setMessageCallback(
            [weakSelf](const muduo::net::TcpConnectionPtr& conn, muduo::net::Buffer* buf, muduo::Timestamp) {
                if (const auto self = weakSelf.lock())
                {
                    self->OnMessage(conn, buf);
                    return;
                }
                buf->retrieveAll();
            });
        client.setConnectFailedCallback([weakSelf](int savedErrno) {
            const auto self = weakSelf.lock();
            if (!self)
            {
                return;
            }
            self->client.stop();
            self->loop.queueInLoop([weakSelf, savedErrno] {
                if (const auto again = weakSelf.lock())
                {
                    SlowBrainHttpResponse resp;
                    resp.error = "connect failed errno=" + std::to_string(savedErrno);
                    again->Finish(std::move(resp), true);
                }
            });
        });

        const double timeoutSec = std::max(0.05, static_cast<double>(request.timeout.count()) / 1000.0);
        timeoutTimer = loop.runAfter(timeoutSec, [weakSelf] {
            if (const auto self = weakSelf.lock())
            {
                SlowBrainHttpResponse resp;
                resp.timedOut = true;
                resp.error = "request timed out";
                self->Finish(std::move(resp), true);
            }
        });
        timeoutArmed = true;
        client.connect();
    }

    void Cancel()
    {
        loop.assertInLoopThread();
        SlowBrainHttpResponse resp;
        resp.error = "cancelled";
        Finish(std::move(resp), false);
    }

private:
    void CancelTimer()
    {
        if (timeoutArmed)
        {
            loop.cancel(timeoutTimer);
            timeoutArmed = false;
        }
    }

    void OnConnection(const muduo::net::TcpConnectionPtr& conn)
    {
        if (finished)
        {
            if (conn && conn->connected())
            {
                conn->forceClose();
            }
            return;
        }
        if (conn->connected())
        {
            if (!request.endpoint.useTls)
            {
                conn->send(wireRequest.data(), static_cast<int>(wireRequest.size()));
                requestSent = true;
                return;
            }
            if (!InitTlsForConnection(conn))
            {
                SlowBrainHttpResponse resp;
                resp.error = "tls init failed";
                Finish(std::move(resp), true);
                return;
            }
            DriveTls(conn);
            return;
        }

        // 对端关闭连接: 若已收完响应或属于 Connection: close 无 Content-Length,尝试按 EOF 解析。
        if (!plaintextBuffer.empty())
        {
            const auto parsed = TryParseHttp1Response(plaintextBuffer, /*eofReached=*/true);
            if (parsed.status == HttpParseStatus::kComplete)
            {
                SlowBrainHttpResponse resp;
                resp.transportOk = true;
                resp.statusCode = parsed.statusCode;
                resp.body = parsed.body;
                Finish(std::move(resp), true);
                return;
            }
        }
        SlowBrainHttpResponse resp;
        resp.error = "connection closed before complete response";
        Finish(std::move(resp), true);
    }

    void OnMessage(const muduo::net::TcpConnectionPtr& conn, muduo::net::Buffer* buf)
    {
        if (finished)
        {
            buf->retrieveAll();
            return;
        }
        if (!request.endpoint.useTls)
        {
            const std::size_t readable = buf->readableBytes();
            if (plaintextBuffer.size() + readable > kMaxHttpResponseBytes)
            {
                buf->retrieveAll();
                SlowBrainHttpResponse resp;
                resp.error = "response exceeded max size";
                Finish(std::move(resp), true);
                return;
            }
            plaintextBuffer.append(buf->peek(), readable);
            buf->retrieveAll();
            TryCompleteFromPlaintext();
            return;
        }

        if (!ssl)
        {
            buf->retrieveAll();
            return;
        }
        BIO* rbio = SSL_get_rbio(ssl.get());
        if (rbio == nullptr)
        {
            buf->retrieveAll();
            SlowBrainHttpResponse resp;
            resp.error = "tls rbio missing";
            Finish(std::move(resp), true);
            return;
        }
        while (buf->readableBytes() > 0)
        {
            const int written = BIO_write(rbio, buf->peek(), static_cast<int>(buf->readableBytes()));
            if (written <= 0)
            {
                SlowBrainHttpResponse resp;
                resp.error = "tls rbio write failed";
                Finish(std::move(resp), true);
                return;
            }
            buf->retrieve(static_cast<std::size_t>(written));
        }
        DriveTls(conn);
    }

    bool InitTlsForConnection(const muduo::net::TcpConnectionPtr&)
    {
        if (!tlsCtx)
        {
            return false;
        }
        ssl.reset(SSL_new(tlsCtx.get()));
        if (!ssl)
        {
            return false;
        }
        BIO* rbio = BIO_new(BIO_s_mem());
        BIO* wbio = BIO_new(BIO_s_mem());
        if (rbio == nullptr || wbio == nullptr)
        {
            if (rbio != nullptr) BIO_free(rbio);
            if (wbio != nullptr) BIO_free(wbio);
            ssl.reset();
            return false;
        }
        // SSL_set_bio 接管 rbio/wbio 所有权,后续仅通过 SSL_get_rbio/SSL_get_wbio 就地借用,不在类成员存裸指针。
        SSL_set_bio(ssl.get(), rbio, wbio);
        SSL_set_connect_state(ssl.get());
        if (!request.endpoint.host.empty() && !muduo_grpc::IsCanonicalIpv4(request.endpoint.host))
        {
            SSL_set_tlsext_host_name(ssl.get(), request.endpoint.host.c_str());
            if (verifyTlsPeer)
            {
                SSL_set1_host(ssl.get(), request.endpoint.host.c_str());
            }
        }
        return true;
    }

    void FlushTlsOutbound(const muduo::net::TcpConnectionPtr& conn)
    {
        if (!ssl || !conn || !conn->connected())
        {
            return;
        }
        BIO* wbio = SSL_get_wbio(ssl.get());
        if (wbio == nullptr)
        {
            return;
        }
        std::array<char, 4096> chunk{};
        for (;;)
        {
            const int pending = BIO_pending(wbio);
            if (pending <= 0)
            {
                break;
            }
            const int readLen = BIO_read(wbio, chunk.data(), static_cast<int>(chunk.size()));
            if (readLen <= 0)
            {
                break;
            }
            conn->send(chunk.data(), readLen);
        }
    }

    void DriveTls(const muduo::net::TcpConnectionPtr& conn)
    {
        if (!ssl || finished)
        {
            return;
        }
        if (!tlsHandshakeDone)
        {
            const int rc = SSL_do_handshake(ssl.get());
            FlushTlsOutbound(conn);
            if (rc == 1)
            {
                tlsHandshakeDone = true;
            }
            else
            {
                const int err = SSL_get_error(ssl.get(), rc);
                if (err != SSL_ERROR_WANT_READ && err != SSL_ERROR_WANT_WRITE)
                {
                    SlowBrainHttpResponse resp;
                    resp.error = "tls handshake failed code=" + std::to_string(err);
                    Finish(std::move(resp), true);
                    return;
                }
                return;
            }
        }

        if (!requestSent)
        {
            while (tlsWriteOffset < wireRequest.size())
            {
                const int written = SSL_write(
                    ssl.get(),
                    wireRequest.data() + tlsWriteOffset,
                    static_cast<int>(wireRequest.size() - tlsWriteOffset));
                FlushTlsOutbound(conn);
                if (written > 0)
                {
                    tlsWriteOffset += static_cast<std::size_t>(written);
                    continue;
                }
                const int err = SSL_get_error(ssl.get(), written);
                if (err == SSL_ERROR_WANT_READ || err == SSL_ERROR_WANT_WRITE)
                {
                    return;
                }
                SlowBrainHttpResponse resp;
                resp.error = "tls write failed code=" + std::to_string(err);
                Finish(std::move(resp), true);
                return;
            }
            requestSent = true;
        }

        std::array<char, 4096> plainChunk{};
        for (;;)
        {
            const int n = SSL_read(ssl.get(), plainChunk.data(), static_cast<int>(plainChunk.size()));
            FlushTlsOutbound(conn);
            if (n > 0)
            {
                if (plaintextBuffer.size() + static_cast<std::size_t>(n) > kMaxHttpResponseBytes)
                {
                    SlowBrainHttpResponse resp;
                    resp.error = "tls response exceeded max size";
                    Finish(std::move(resp), true);
                    return;
                }
                plaintextBuffer.append(plainChunk.data(), static_cast<std::size_t>(n));
                continue;
            }
            const int err = SSL_get_error(ssl.get(), n);
            if (err == SSL_ERROR_WANT_READ || err == SSL_ERROR_WANT_WRITE)
            {
                break;
            }
            if (err == SSL_ERROR_ZERO_RETURN)
            {
                const auto parsed = TryParseHttp1Response(plaintextBuffer, /*eofReached=*/true);
                if (parsed.status == HttpParseStatus::kComplete)
                {
                    SlowBrainHttpResponse resp;
                    resp.transportOk = true;
                    resp.statusCode = parsed.statusCode;
                    resp.body = parsed.body;
                    Finish(std::move(resp), true);
                    return;
                }
                SlowBrainHttpResponse resp;
                resp.error = "tls peer closed early";
                Finish(std::move(resp), true);
                return;
            }
            SlowBrainHttpResponse resp;
            resp.error = "tls read failed code=" + std::to_string(err);
            Finish(std::move(resp), true);
            return;
        }
        TryCompleteFromPlaintext();
    }

    void TryCompleteFromPlaintext()
    {
        const auto parsed = TryParseHttp1Response(plaintextBuffer, /*eofReached=*/false);
        if (parsed.status == HttpParseStatus::kIncomplete)
        {
            return;
        }
        if (parsed.status == HttpParseStatus::kError)
        {
            SlowBrainHttpResponse resp;
            resp.error = "malformed http response";
            Finish(std::move(resp), true);
            return;
        }
        SlowBrainHttpResponse resp;
        resp.transportOk = true;
        resp.statusCode = parsed.statusCode;
        resp.body = parsed.body;
        Finish(std::move(resp), true);
    }

    void Finish(SlowBrainHttpResponse response, bool notifyCaller)
    {
        if (finished)
        {
            return;
        }
        finished = true;
        CancelTimer();

        // 保活到本轮回调结束,把连接与 TcpClient 析构推迟到 queueInLoop(遵循 muduo 生命周期)。
        auto keepAlive = shared_from_this();
        if (const auto conn = client.connection())
        {
            conn->forceClose();
        }
        else
        {
            client.stop();
        }

        auto doneCb = std::move(onDone);
        auto releaseCb = std::move(onRelease);
        const uint64_t attemptId = id;
        if (releaseCb)
        {
            releaseCb(attemptId);
        }
        if (notifyCaller && doneCb)
        {
            doneCb(std::move(response));
        }
        // 两跳 queueInLoop 保活(AGENTS.md §11.7):第 1 跳跑完 forceCloseInLoop,第 2 跳跑完 connectDestroyed 再析构 TcpClient。
        loop.queueInLoop([keepAlive = std::move(keepAlive)]() mutable {
            auto& targetLoop = keepAlive->loop;
            targetLoop.queueInLoop([keepAlive2 = std::move(keepAlive)] {});
        });
    }

    muduo::net::EventLoop& loop;
    muduo::net::TcpClient client;
    uint64_t id{0};
    SlowBrainHttpRequest request{};
    std::string wireRequest{};
    std::shared_ptr<SSL_CTX> tlsCtx;
    bool verifyTlsPeer{true};
    std::unique_ptr<SSL, SslDeleter> ssl;
    bool tlsHandshakeDone{false};
    std::size_t tlsWriteOffset{0};
    bool requestSent{false};
    bool finished{false};
    bool timeoutArmed{false};
    muduo::net::TimerId timeoutTimer{};
    std::string plaintextBuffer{};
    std::function<void(SlowBrainHttpResponse)> onDone;
    OnReleaseFn onRelease;
};

class MuduoHttpSlowBrainTransport final
    : public SlowBrainTransport,
      public std::enable_shared_from_this<MuduoHttpSlowBrainTransport>
{
    struct PrivateTag
    {
    };

public:
    MuduoHttpSlowBrainTransport(PrivateTag, muduo::net::EventLoop& loop, bool verifyTlsPeer)
        : loop(loop), verifyTlsPeer(verifyTlsPeer)
    {
        std::unique_ptr<SSL_CTX, SslCtxDeleter> rawCtx(SSL_CTX_new(TLS_client_method()));
        if (rawCtx)
        {
            SSL_CTX_set_default_verify_paths(rawCtx.get());
            if (verifyTlsPeer)
            {
                SSL_CTX_set_verify(rawCtx.get(), SSL_VERIFY_PEER, nullptr);
            }
            else
            {
                SSL_CTX_set_verify(rawCtx.get(), SSL_VERIFY_NONE, nullptr);
            }
            tlsCtx = std::shared_ptr<SSL_CTX>(rawCtx.release(), SslCtxDeleter{});
        }
    }

    ~MuduoHttpSlowBrainTransport() override
    {
        CancelAll();
    }

    static std::shared_ptr<MuduoHttpSlowBrainTransport> Create(muduo::net::EventLoop& loop, bool verifyTlsPeer)
    {
        return std::make_shared<MuduoHttpSlowBrainTransport>(PrivateTag{}, loop, verifyTlsPeer);
    }

    bool SendAsync(const SlowBrainHttpRequest& request,
                   std::function<void(SlowBrainHttpResponse)> onDone) override
    {
        loop.assertInLoopThread();
        const auto addr = ResolveEndpointAddress(request.endpoint);
        if (!addr.has_value())
        {
            LOG_WARN << "pve_llm transport failed to resolve host=" << request.endpoint.host;
            return false;
        }
        if (request.endpoint.useTls && !tlsCtx)
        {
            LOG_WARN << "pve_llm transport TLS context unavailable";
            return false;
        }

        const uint64_t id = ++nextAttemptId;
        std::weak_ptr<MuduoHttpSlowBrainTransport> weakTransport = weak_from_this();
        auto attempt = HttpAttempt::Create(
            loop,
            *addr,
            id,
            request,
            tlsCtx,
            verifyTlsPeer,
            std::move(onDone),
            [weakTransport](const uint64_t finishedId) {
                if (const auto self = weakTransport.lock())
                {
                    self->activeAttempts.erase(finishedId);
                }
            });
        activeAttempts.emplace(id, attempt);
        attempt->Start();
        return true;
    }

    void CancelAll() override
    {
        if (activeAttempts.empty())
        {
            return;
        }
        auto pending = std::move(activeAttempts);
        activeAttempts.clear();
        for (auto& [id, attempt] : pending)
        {
            (void)id;
            if (attempt)
            {
                attempt->Cancel();
            }
        }
    }

private:
    muduo::net::EventLoop& loop;
    bool verifyTlsPeer{true};
    std::shared_ptr<SSL_CTX> tlsCtx;
    uint64_t nextAttemptId{0};
    std::unordered_map<uint64_t, std::shared_ptr<HttpAttempt>> activeAttempts;
};

// 协程退栈守卫:确保无论正常返回、异常还是 LoopTaskScope::Stop() 取消,inflight 计数都能归位。
struct InflightReleaseGuard
{
    std::function<void()> releaseFn;
    ~InflightReleaseGuard()
    {
        if (releaseFn)
        {
            releaseFn();
        }
    }
};

boost::cobalt::task<void> RunSlowBrainAdviceTask(
    muduo::net::EventLoop& loop,
    std::weak_ptr<PveLlmDirector> weakDirector,
    std::shared_ptr<SlowBrainTransport> transport,
    SlowBrainHttpRequest request,
    uint64_t battleId,
    uint32_t issuedRound,
    uint32_t expectedPhase,
    PveLlmDirector::ApplyDirectiveFn onApply,
    std::function<void()> onInflightExit,
    std::function<void(const SlowBrainHttpResponse&, const std::optional<turnbattle::MonsterAiDirectorDirective>&, bool)> onResult)
{
    InflightReleaseGuard guard{std::move(onInflightExit)};

    SlowBrainHttpResponse rejected;
    rejected.error = "transport rejected request";
    const auto responseOpt = co_await loop_async::AwaitCallback<SlowBrainHttpResponse>(
        loop,
        [transport = std::move(transport), request = std::move(request)](
            std::function<void(SlowBrainHttpResponse)> done) {
            return transport->SendAsync(request, std::move(done));
        },
        std::move(rejected));

    // 本地 Stop() 取消后立即退出,不再访问业务或回调。
    if (!responseOpt.has_value())
    {
        co_return;
    }
    const auto director = weakDirector.lock();
    if (!director)
    {
        co_return;
    }

    const SlowBrainHttpResponse& resp = *responseOpt;
    std::optional<turnbattle::MonsterAiDirectorDirective> parsed;
    bool applied = false;
    if (resp.Ok())
    {
        parsed = ParseOpenAiDirectorResponse(resp.body, issuedRound, expectedPhase);
        if (parsed.has_value() && onApply)
        {
            applied = onApply(battleId, *parsed);
        }
    }
    if (onResult)
    {
        onResult(resp, parsed, applied);
    }
    co_return;
}

} // namespace

std::optional<LlmHttpEndpoint> ParseOpenAiEndpointUrl(std::string_view url)
{
    url = TrimAscii(url);
    bool useTls = false;
    std::string_view rest;
    if (StartsWithIgnoreCase(url, "https://"))
    {
        useTls = true;
        rest = url.substr(8u);
    }
    else if (StartsWithIgnoreCase(url, "http://"))
    {
        useTls = false;
        rest = url.substr(7u);
    }
    else
    {
        return std::nullopt;
    }

    for (const char c : url)
    {
        if (static_cast<unsigned char>(c) <= 0x20 || static_cast<unsigned char>(c) >= 0x7F || c == '#')
        {
            return std::nullopt;
        }
    }

    const std::size_t pathStart = rest.find('/');
    const std::string_view authority = rest.substr(0, pathStart);
    if (authority.empty() || authority.find('@') != std::string_view::npos || authority.front() == '[')
    {
        return std::nullopt;
    }

    LlmHttpEndpoint out;
    out.useTls = useTls;
    out.port = useTls ? 443u : 80u;
    std::string_view host = authority;
    if (const std::size_t colon = authority.find(':'); colon != std::string_view::npos)
    {
        host = authority.substr(0, colon);
        const auto parsedPort = ParsePort(authority.substr(colon + 1u));
        if (!parsedPort.has_value())
        {
            return std::nullopt;
        }
        out.port = *parsedPort;
    }
    if (host.empty() || host.front() == '.' || host.front() == '-')
    {
        return std::nullopt;
    }
    for (const char c : host)
    {
        if (!IsHostChar(c))
        {
            return std::nullopt;
        }
    }
    out.host.assign(host.data(), host.size());
    if (pathStart != std::string_view::npos)
    {
        const std::string_view path = rest.substr(pathStart);
        out.path.assign(path.data(), path.size());
    }
    else
    {
        out.path = "/v1/chat/completions";
    }
    return out;
}

PveLlmConfig LoadPveLlmConfigFromEnv(const std::function<const char*(const char*)>& envLookup)
{
    const auto get = [&envLookup](const char* key) -> std::string_view {
        const char* val = envLookup ? envLookup(key) : std::getenv(key);
        return val != nullptr ? std::string_view(val) : std::string_view{};
    };

    PveLlmConfig cfg;
    cfg.enabled = ParseBoolEnv(get("MMORPG_PVE_LLM_ENABLED"), false);
    const std::string_view url = TrimAscii(get("MMORPG_PVE_LLM_BASE_URL"));
    cfg.baseUrl.assign(url.data(), url.size());
    const std::string_view key = TrimAscii(get("MMORPG_PVE_LLM_API_KEY"));
    cfg.apiKey.assign(key.data(), key.size());
    if (const std::string_view model = TrimAscii(get("MMORPG_PVE_LLM_MODEL")); !model.empty())
    {
        cfg.model.assign(model.data(), model.size());
    }
    if (const auto timeout = ParseUnsignedEnv(get("MMORPG_PVE_LLM_TIMEOUT_MS")); timeout.has_value())
    {
        cfg.timeoutMs = std::clamp(*timeout, kMinTimeoutMs, kMaxTimeoutMs);
    }
    if (const auto interval = ParseUnsignedEnv(get("MMORPG_PVE_LLM_INTERVAL_ROUNDS")); interval.has_value())
    {
        cfg.intervalRounds = std::clamp(*interval, kMinIntervalRounds, kMaxIntervalRounds);
    }
    if (const auto inflight = ParseUnsignedEnv(get("MMORPG_PVE_LLM_MAX_INFLIGHT")); inflight.has_value())
    {
        cfg.maxInflight = std::clamp(*inflight, kMinMaxInflight, kMaxMaxInflight);
    }
    if (const auto fails = ParseUnsignedEnv(get("MMORPG_PVE_LLM_CIRCUIT_FAILURES")); fails.has_value())
    {
        cfg.circuitFailureThreshold = std::clamp(*fails, kMinCircuitFailures, kMaxCircuitFailures);
    }
    if (const auto cooldown = ParseUnsignedEnv(get("MMORPG_PVE_LLM_CIRCUIT_COOLDOWN_MS")); cooldown.has_value())
    {
        cfg.circuitCooldownMs = std::clamp(*cooldown, kMinCircuitCooldownMs, kMaxCircuitCooldownMs);
    }
    cfg.verifyTlsPeer = ParseBoolEnv(get("MMORPG_PVE_LLM_VERIFY_TLS"), true);
    return cfg;
}

std::shared_ptr<SlowBrainTransport> CreateMuduoHttpSlowBrainTransport(muduo::net::EventLoop& loop, bool verifyTlsPeer)
{
    return MuduoHttpSlowBrainTransport::Create(loop, verifyTlsPeer);
}

ParsedHttpResponse TryParseHttp1Response(std::string_view raw, bool eofReached)
{
    ParsedHttpResponse out;
    const std::size_t headerEnd = raw.find("\r\n\r\n");
    if (headerEnd == std::string_view::npos)
    {
        if (raw.size() > kMaxHttpHeaderBytes || eofReached)
        {
            out.status = HttpParseStatus::kError;
        }
        return out;
    }

    const std::string_view head = raw.substr(0, headerEnd);
    const std::size_t statusLineEnd = head.find("\r\n");
    const std::string_view statusLine = head.substr(0, statusLineEnd);
    if (!StartsWithIgnoreCase(statusLine, "HTTP/1."))
    {
        out.status = HttpParseStatus::kError;
        return out;
    }
    const std::size_t firstSpace = statusLine.find(' ');
    if (firstSpace == std::string_view::npos || firstSpace + 4u > statusLine.size())
    {
        out.status = HttpParseStatus::kError;
        return out;
    }
    const std::string_view codeText = statusLine.substr(firstSpace + 1u, 3u);
    const auto parsedCode = ParseDecimalSize(codeText);
    if (!parsedCode.has_value() || *parsedCode < 100u || *parsedCode > 599u)
    {
        out.status = HttpParseStatus::kError;
        return out;
    }
    out.statusCode = static_cast<long>(*parsedCode);

    bool isChunked = false;
    std::optional<std::size_t> contentLength;
    if (statusLineEnd != std::string_view::npos)
    {
        std::size_t pos = statusLineEnd + 2u;
        while (pos < head.size())
        {
            const std::size_t lineEnd = head.find("\r\n", pos);
            const std::string_view line = head.substr(pos, lineEnd == std::string_view::npos ? std::string_view::npos : lineEnd - pos);
            if (const std::size_t colon = line.find(':'); colon != std::string_view::npos)
            {
                const std::string_view name = TrimAscii(line.substr(0, colon));
                const std::string_view value = TrimAscii(line.substr(colon + 1u));
                if (EqualsIgnoreCase(name, "Transfer-Encoding") && LastTokenIsChunked(value))
                {
                    isChunked = true;
                }
                else if (EqualsIgnoreCase(name, "Content-Length"))
                {
                    const auto len = ParseDecimalSize(value);
                    if (!len.has_value() || *len > kMaxHttpResponseBytes)
                    {
                        out.status = HttpParseStatus::kError;
                        return out;
                    }
                    contentLength = *len;
                }
            }
            if (lineEnd == std::string_view::npos)
            {
                break;
            }
            pos = lineEnd + 2u;
        }
    }

    const std::size_t bodyStart = headerEnd + 4u;
    if (isChunked)
    {
        return DecodeChunkedBody(raw, bodyStart, out.statusCode);
    }
    if (contentLength.has_value())
    {
        if (raw.size() - bodyStart < *contentLength)
        {
            if (eofReached)
            {
                out.status = HttpParseStatus::kError;
            }
            return out;
        }
        out.status = HttpParseStatus::kComplete;
        out.body.assign(raw.data() + bodyStart, *contentLength);
        return out;
    }
    if (eofReached)
    {
        out.status = HttpParseStatus::kComplete;
        out.body.assign(raw.data() + bodyStart, raw.size() - bodyStart);
    }
    return out;
}

std::string BuildOpenAiChatRequestJson(
    const turnbattle::MonsterAiTacticalSummary& summary,
    std::string_view model)
{
    google::protobuf::Struct root;
    (*root.mutable_fields())["model"].set_string_value(std::string(model));
    (*root.mutable_fields())["temperature"].set_number_value(0.35);
    (*root.mutable_fields())["max_tokens"].set_number_value(180);

    // 构造极简脱敏战局提示词,强制模型只输出严格 JSON(不含坐标或底层协议)。
    std::string userPrompt;
    userPrompt.reserve(512);
    userPrompt.append("Round=").append(std::to_string(summary.roundIndex))
        .append(" BossPhase=").append(turnbattle::BossPhaseName(summary.bossPhase))
        .append(" BossHpPct=").append(std::to_string(summary.bossHpPermyriad / 100u))
        .append(" Archetype=").append(turnbattle::MonsterAiArchetypeName(summary.bossArchetype))
        .append(" AliveAllies=").append(std::to_string(summary.aliveMonsterCount))
        .append(" CurrentStance=").append(turnbattle::MonsterAiStanceName(summary.activeStance))
        .append("\nEnemies:");
    for (const auto& enemy : summary.enemies)
    {
        userPrompt.append("\n- id=").append(std::to_string(enemy.actorId))
            .append(enemy.isPlayer ? " role=player" : " role=pet")
            .append(" hp_pct=").append(std::to_string(enemy.hpPermyriad / 100u))
            .append(enemy.controlled ? " controlled=1" : " controlled=0")
            .append(" defend_streak=").append(std::to_string(enemy.defendStreak))
            .append(" healer_score=").append(std::to_string(enemy.healerScore))
            .append(" dmg_score=").append(std::to_string(enemy.damageScore));
    }

    auto* messages = (*root.mutable_fields())["messages"].mutable_list_value();
    auto* sysMsg = messages->add_values()->mutable_struct_value();
    (*sysMsg->mutable_fields())["role"].set_string_value("system");
    (*sysMsg->mutable_fields())["content"].set_string_value(
        "You are a turn-based RPG boss tactical director. Reply with ONE strict JSON object only, no markdown:\n"
        "{\"stance\":\"hunt_healer|burst_low_hp|disrupt_carry|fortify|pressure_all|none\","
        "\"preferred_target_id\":0,\"ttl_rounds\":3,"
        "\"weight_patch\":{\"focus_low_hp\":0,\"focus_healer\":0,\"focus_threat\":0,\"skill_bias\":0,\"defend_bias\":0},"
        "\"callout\":\"short in-character Chinese taunt <=20 chars\"}. "
        "Keep every weight_patch integer within [-4000,4000].");

    auto* usrMsg = messages->add_values()->mutable_struct_value();
    (*usrMsg->mutable_fields())["role"].set_string_value("user");
    (*usrMsg->mutable_fields())["content"].set_string_value(userPrompt);

    std::string json;
    const auto status = google::protobuf::util::MessageToJsonString(root, &json);
    if (!status.ok())
    {
        return {};
    }
    return json;
}

std::optional<turnbattle::MonsterAiDirectorDirective> ParseOpenAiDirectorResponse(
    std::string_view responseBody,
    uint32_t issuedRound,
    uint32_t expectedPhase)
{
    google::protobuf::Struct outer;
    google::protobuf::util::JsonParseOptions parseOpts;
    parseOpts.ignore_unknown_fields = true;
    if (!google::protobuf::util::JsonStringToMessage(std::string(responseBody), &outer, parseOpts).ok())
    {
        return std::nullopt;
    }

    // 支持标准 OpenAI 格式 choices[0].message.content,也兼容直接返回策略 JSON 对象(便于本地轻量代理)。
    std::string contentText;
    const auto choicesOpt = FindJsonField(outer, "choices");
    if (choicesOpt.has_value() &&
        choicesOpt->get().kind_case() == google::protobuf::Value::kListValue &&
        choicesOpt->get().list_value().values_size() > 0)
    {
        const auto& firstChoice = choicesOpt->get().list_value().values(0);
        if (firstChoice.kind_case() == google::protobuf::Value::kStructValue)
        {
            const auto msgOpt = FindJsonField(firstChoice.struct_value(), "message");
            if (msgOpt.has_value() && msgOpt->get().kind_case() == google::protobuf::Value::kStructValue)
            {
                contentText = ReadStringField(msgOpt->get().struct_value(), "content");
            }
        }
    }

    google::protobuf::Struct payload;
    if (!contentText.empty())
    {
        const auto jsonSlice = ExtractJsonObjectSlice(contentText);
        if (!jsonSlice.has_value())
        {
            return std::nullopt;
        }
        if (!google::protobuf::util::JsonStringToMessage(std::string(*jsonSlice), &payload, parseOpts).ok())
        {
            return std::nullopt;
        }
    }
    else if (FindJsonField(outer, "stance").has_value() || FindJsonField(outer, "weight_patch").has_value())
    {
        payload = outer;
    }
    else
    {
        return std::nullopt;
    }

    turnbattle::MonsterAiDirectorDirective raw;
    raw.issuedRound = issuedRound;
    raw.expectedPhase = expectedPhase;
    bool hasAnySignal = false;

    if (const std::string stanceText = ReadStringField(payload, "stance"); !stanceText.empty())
    {
        if (const auto stance = turnbattle::ParseMonsterAiStance(stanceText); stance.has_value())
        {
            raw.stance = *stance;
            hasAnySignal = true;
        }
    }
    if (const auto target = ReadUint64Field(payload, "preferred_target_id"); target.has_value())
    {
        raw.preferredTargetId = *target;
        if (*target != 0u)
        {
            hasAnySignal = true;
        }
    }
    if (const auto ttl = ReadInt32Field(payload, "ttl_rounds"); ttl.has_value() && *ttl > 0)
    {
        raw.ttlRounds = static_cast<uint32_t>(*ttl);
    }

    const auto readPatch = [&](const google::protobuf::Struct& obj) {
        if (const auto v = ReadInt32Field(obj, "focus_low_hp"); v.has_value()) { raw.focusLowHpDelta = *v; hasAnySignal = true; }
        if (const auto v = ReadInt32Field(obj, "focus_healer"); v.has_value()) { raw.focusHealerDelta = *v; hasAnySignal = true; }
        if (const auto v = ReadInt32Field(obj, "focus_threat"); v.has_value()) { raw.focusThreatDelta = *v; hasAnySignal = true; }
        if (const auto v = ReadInt32Field(obj, "skill_bias"); v.has_value()) { raw.skillBiasDelta = *v; hasAnySignal = true; }
        if (const auto v = ReadInt32Field(obj, "defend_bias"); v.has_value()) { raw.defendBiasDelta = *v; hasAnySignal = true; }
    };
    if (const auto wpOpt = FindJsonField(payload, "weight_patch");
        wpOpt.has_value() && wpOpt->get().kind_case() == google::protobuf::Value::kStructValue)
    {
        readPatch(wpOpt->get().struct_value());
    }
    else
    {
        readPatch(payload);
    }

    raw.callout = ReadStringField(payload, "callout");
    if (!raw.callout.empty())
    {
        hasAnySignal = true;
    }
    if (!hasAnySignal)
    {
        return std::nullopt;
    }
    return turnbattle::SanitizeAndClampDirective(raw);
}

PveLlmDirector::PveLlmDirector(PrivateTag,
                               muduo::net::EventLoop& loop,
                               PveLlmConfig config,
                               std::shared_ptr<SlowBrainTransport> transport,
                               ClockFn clock)
    : loop(loop),
      config(std::move(config)),
      transport(std::move(transport)),
      clock(std::move(clock)),
      taskScope(loop)
{
    this->config.timeoutMs = std::clamp(this->config.timeoutMs, kMinTimeoutMs, kMaxTimeoutMs);
    this->config.intervalRounds = std::clamp(this->config.intervalRounds, kMinIntervalRounds, kMaxIntervalRounds);
    this->config.maxInflight = std::clamp(this->config.maxInflight, kMinMaxInflight, kMaxMaxInflight);
    this->config.circuitFailureThreshold =
        std::clamp(this->config.circuitFailureThreshold, kMinCircuitFailures, kMaxCircuitFailures);
    this->config.circuitCooldownMs =
        std::clamp(this->config.circuitCooldownMs, kMinCircuitCooldownMs, kMaxCircuitCooldownMs);

    if (this->config.enabled)
    {
        parsedEndpoint = ParseOpenAiEndpointUrl(this->config.baseUrl);
        if (!parsedEndpoint.has_value())
        {
            LOG_WARN << "pve_llm director disabled due to invalid MMORPG_PVE_LLM_BASE_URL";
        }
        else
        {
            if (!this->transport)
            {
                this->transport = CreateMuduoHttpSlowBrainTransport(this->loop, this->config.verifyTlsPeer);
            }
            activeEnabled = static_cast<bool>(this->transport);
            if (activeEnabled)
            {
                LOG_INFO << "pve_llm slow-brain director enabled: host=" << parsedEndpoint->host
                         << " port=" << parsedEndpoint->port
                         << " tls=" << (parsedEndpoint->useTls ? 1 : 0)
                         << " model=" << this->config.model
                         << " timeout_ms=" << this->config.timeoutMs
                         << " interval_rounds=" << this->config.intervalRounds
                         << " max_inflight=" << this->config.maxInflight;
            }
        }
    }
}

PveLlmDirector::~PveLlmDirector()
{
    Stop();
}

std::shared_ptr<PveLlmDirector> PveLlmDirector::Create(
    muduo::net::EventLoop& loop,
    PveLlmConfig config,
    std::shared_ptr<SlowBrainTransport> transport,
    ClockFn clock)
{
    return std::make_shared<PveLlmDirector>(PrivateTag{}, loop, std::move(config), std::move(transport),
                                            std::move(clock));
}

std::chrono::steady_clock::time_point PveLlmDirector::Now() const
{
    return clock ? clock() : std::chrono::steady_clock::now();
}

bool PveLlmDirector::ShouldTriggerForRound(uint32_t roundIndex,
                                           turnbattle::BossPhaseId phase,
                                           uint32_t lastTriggeredRound,
                                           std::optional<turnbattle::BossPhaseId> lastTriggeredPhase) const noexcept
{
    if (!activeEnabled || roundIndex == 0u)
    {
        return false;
    }
    if (lastTriggeredRound == 0u)
    {
        return true;
    }
    if (lastTriggeredPhase.has_value() && *lastTriggeredPhase != phase)
    {
        return true;
    }
    return roundIndex >= lastTriggeredRound + config.intervalRounds;
}

bool PveLlmDirector::IsCircuitOpenLocked(std::chrono::steady_clock::time_point now)
{
    if (!circuitOpen)
    {
        return false;
    }
    if (now < circuitOpenUntil)
    {
        return true;
    }
    // 冷却期届满: 放行唯一一次半开探测请求,其余并发请求仍挡在外面。
    if (halfOpenProbeInFlight)
    {
        return true;
    }
    halfOpenProbeInFlight = true;
    return false;
}

void PveLlmDirector::RecordSuccess()
{
    consecutiveFailures = 0;
    circuitOpen = false;
    halfOpenProbeInFlight = false;
    metrics.circuitOpen = false;
}

void PveLlmDirector::RecordFailure(std::chrono::steady_clock::time_point now)
{
    ++consecutiveFailures;
    if (halfOpenProbeInFlight || consecutiveFailures >= config.circuitFailureThreshold)
    {
        const bool newlyOpened = !circuitOpen;
        circuitOpen = true;
        halfOpenProbeInFlight = false;
        circuitOpenUntil = now + std::chrono::milliseconds(config.circuitCooldownMs);
        metrics.circuitOpen = true;
        if (newlyOpened)
        {
            LOG_WARN << "pve_llm circuit breaker opened: consecutive_failures=" << consecutiveFailures
                     << " cooldown_ms=" << config.circuitCooldownMs;
        }
    }
}

bool PveLlmDirector::RequestAdvice(const turnbattle::MonsterAiTacticalSummary& summary, ApplyDirectiveFn onApply)
{
    loop.assertInLoopThread();
    if (!activeEnabled || !parsedEndpoint.has_value() || !transport || !taskScope.IsAccepting())
    {
        return false;
    }
    if (weak_from_this().expired())
    {
        LOG_FATAL << "PveLlmDirector::RequestAdvice called without shared_ptr ownership";
    }

    const auto now = Now();
    if (IsCircuitOpenLocked(now))
    {
        ++metrics.circuitOpenRejected;
        return false;
    }
    if (metrics.inflight >= config.maxInflight)
    {
        if (halfOpenProbeInFlight)
        {
            halfOpenProbeInFlight = false;
        }
        ++metrics.concurrencyFullRejected;
        return false;
    }

    SlowBrainHttpRequest httpReq;
    httpReq.endpoint = *parsedEndpoint;
    httpReq.authorizationBearer = config.apiKey;
    httpReq.bodyJson = BuildOpenAiChatRequestJson(summary, config.model);
    httpReq.timeout = std::chrono::milliseconds(config.timeoutMs);
    if (httpReq.bodyJson.empty())
    {
        if (halfOpenProbeInFlight)
        {
            halfOpenProbeInFlight = false;
        }
        ++metrics.parseError;
        return false;
    }

    ++metrics.inflight;
    const bool isHalfOpenProbe = halfOpenProbeInFlight;
    std::weak_ptr<PveLlmDirector> weakSelf = weak_from_this();
    const uint64_t battleId = summary.battleId;
    const uint32_t issuedRound = summary.roundIndex;
    const uint32_t expectedPhase = static_cast<uint32_t>(summary.bossPhase);

    auto onExit = [weakSelf, isHalfOpenProbe] {
        if (const auto self = weakSelf.lock())
        {
            if (self->metrics.inflight > 0u)
            {
                --self->metrics.inflight;
            }
            if (isHalfOpenProbe && self->halfOpenProbeInFlight)
            {
                self->halfOpenProbeInFlight = false;
            }
        }
    };

    auto onResult = [weakSelf, battleId, issuedRound](
                        const SlowBrainHttpResponse& resp,
                        const std::optional<turnbattle::MonsterAiDirectorDirective>& parsed,
                        const bool applied) {
        const auto self = weakSelf.lock();
        if (!self)
        {
            return;
        }
        if (resp.timedOut)
        {
            ++self->metrics.timeout;
            self->RecordFailure(self->Now());
            LOG_DEBUG << "pve_llm advice timed out: battle_id=" << battleId << " issued_round=" << issuedRound;
            return;
        }
        if (resp.transportOk && resp.statusCode == 429)
        {
            ++self->metrics.rateLimited;
            self->RecordFailure(self->Now());
            LOG_WARN << "pve_llm advice rate-limited (429): battle_id=" << battleId
                     << " issued_round=" << issuedRound;
            return;
        }
        if (!resp.Ok())
        {
            ++self->metrics.transportError;
            self->RecordFailure(self->Now());
            LOG_DEBUG << "pve_llm advice transport/http failed: battle_id=" << battleId
                      << " status=" << resp.statusCode << " err=" << resp.error;
            return;
        }
        if (!parsed.has_value())
        {
            ++self->metrics.parseError;
            self->RecordFailure(self->Now());
            LOG_DEBUG << "pve_llm advice parse failed: battle_id=" << battleId
                      << " issued_round=" << issuedRound;
            return;
        }
        self->RecordSuccess();
        if (applied)
        {
            ++self->metrics.applied;
            LOG_INFO << "pve_llm advice applied: battle_id=" << battleId
                     << " issued_round=" << issuedRound
                     << " stance=" << std::string(turnbattle::MonsterAiStanceName(parsed->stance))
                     << " ttl_rounds=" << parsed->ttlRounds;
        }
        else
        {
            ++self->metrics.stale;
            LOG_DEBUG << "pve_llm advice dropped as stale: battle_id=" << battleId
                      << " issued_round=" << issuedRound;
        }
    };

    const bool started = taskScope.Start(
        RunSlowBrainAdviceTask(loop, weakSelf, transport, std::move(httpReq), battleId, issuedRound, expectedPhase,
                               std::move(onApply), std::move(onExit), std::move(onResult)),
        "pve_llm_advice");
    if (!started)
    {
        if (metrics.inflight > 0u)
        {
            --metrics.inflight;
        }
        if (isHalfOpenProbe)
        {
            halfOpenProbeInFlight = false;
        }
        return false;
    }
    return true;
}

void PveLlmDirector::Stop()
{
    taskScope.Stop();
    if (transport)
    {
        transport->CancelAll();
    }
}

PveLlmDirector::Metrics PveLlmDirector::SnapshotMetrics() const noexcept
{
    return metrics;
}

void PveLlmDirector::CollectMetrics(prometheus_text::Writer& writer) const
{
    using prometheus_text::MetricType;
    writer.BeginFamily(
        "battle_pve_llm_requests_total",
        "Async PvE LLM slow-brain tactical advice outcomes on this battle node.",
        MetricType::kCounter);
    writer.Sample({{"result", "applied"}}, metrics.applied);
    writer.Sample({{"result", "stale"}}, metrics.stale);
    writer.Sample({{"result", "timeout"}}, metrics.timeout);
    writer.Sample({{"result", "transport_error"}}, metrics.transportError);
    writer.Sample({{"result", "parse_error"}}, metrics.parseError);
    writer.Sample({{"result", "rate_limited"}}, metrics.rateLimited);
    writer.Sample({{"result", "circuit_open"}}, metrics.circuitOpenRejected);
    writer.Sample({{"result", "concurrency_full"}}, metrics.concurrencyFullRejected);

    writer.BeginFamily(
        "battle_pve_llm_inflight",
        "Number of currently in-flight async PvE LLM slow-brain requests on this battle node.",
        MetricType::kGauge);
    writer.Sample({}, metrics.inflight);

    writer.BeginFamily(
        "battle_pve_llm_circuit_open",
        "1 when the PvE LLM slow-brain circuit breaker is open and requests fall back locally.",
        MetricType::kGauge);
    writer.Sample({}, metrics.circuitOpen ? 1 : 0);
}

} // namespace battle_ai
