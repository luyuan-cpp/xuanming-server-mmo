// MuduoEtcdTransport 换连接的回环用例(docs/design/grpc-muduo-transport.md §13.10)。
//
// 一个 muduo TcpServer 扮演 etcd 的 Service:第 n 条连接落到第 n 个「成员」,健康与否由用例给定。每条连接上是一个内存
// nghttp2 服务端会话(TestH2Peer):健康的成员逐条应答续约、Range 回空结果;坏掉的成员连接照常保持,只是不答续约,
// Range 回「没有 leader」。
//
// 全部在测试线程自己的 EventLoop 上,不起线程。等待以 kLiveness 作活性上限,判据只看连接数与回调次数。

#include <gtest/gtest.h>

#include <chrono>
#include <cstdint>
#include <functional>
#include <memory>
#include <string>
#include <string_view>
#include <utility>
#include <vector>

#include "../muduo_grpc_test/muduo_test_loop.h"
#include "../muduo_grpc_test/test_h2_peer.h"

// muduo 头放在标准库头之后(它的 Windows 适配头 #define 了 off_t / pid_t 等名字)。
#include "core/node/system/etcd/muduo_etcd_transport.h"
#include "muduo/net/Buffer.h"
#include "muduo/net/EventLoop.h"
#include "muduo/net/InetAddress.h"
#include "muduo/net/TcpConnection.h"
#include "muduo/net/TcpServer.h"
#include "proto/etcd/etcd.pb.h"

namespace
{
using namespace std::chrono_literals;
using muduo_grpc_test::RunLoopFor;
using muduo_grpc_test::RunLoopUntil;
using muduo_grpc_test::TestH2Peer;

constexpr auto kLimit = 500ms;  // 用例里「多久没有成功应答就换连接」
constexpr auto kPace = 50ms;    // 续约与读的间隔
constexpr auto kLiveness = 10s; // 只作活性上限,不作判据
constexpr uint32_t kUnavailable = 14;

etcdserverpb::LeaseKeepAliveRequest Renewal()
{
    etcdserverpb::LeaseKeepAliveRequest request;
    request.set_id(7);
    return request;
}

etcdserverpb::RangeRequest DiscoveryRange()
{
    etcdserverpb::RangeRequest request;
    request.set_key("SceneNodeService.rpc/");
    return request;
}

// 一条连接落到的 etcd 成员。
struct EtcdMember
{
    TestH2Peer peer;
    bool healthy{false};
    size_t renewalsAnswered{0};

    void Answer()
    {
        // 用例只发 Range 这一种 unary。
        for (const int32_t streamId : peer.TakeCompletedRequests())
        {
            const bool sent = healthy ? peer.SendUnaryOk(streamId, etcdserverpb::RangeResponse().SerializeAsString())
                                      : peer.SendTrailersOnly(streamId, kUnavailable, "etcdserver: no leader");
            EXPECT_TRUE(sent) << peer.LastError();
        }
        if (!healthy)
        {
            return;
        }
        for (const int32_t streamId : peer.StreamIds())
        {
            const auto *stream = peer.FindStream(streamId);
            const auto *path = stream->FindHeader(":path");
            if (path == nullptr || *path != "/etcdserverpb.Lease/LeaseKeepAlive")
            {
                continue;
            }
            // 每条续约请求的字节都相同,按长度就能数出收到几条;健康的成员上只有一条续约流。
            const size_t received = stream->body.size() / TestH2Peer::Frame(Renewal().SerializeAsString()).size();
            for (; renewalsAnswered < received; ++renewalsAnswered)
            {
                if (renewalsAnswered == 0)
                {
                    EXPECT_TRUE(peer.SendHeaders(streamId, {{":status", "200"}, {"content-type", "application/grpc"}}, false))
                        << peer.LastError();
                }
                etcdserverpb::LeaseKeepAliveResponse response;
                response.set_id(Renewal().id());
                response.set_ttl(60);
                EXPECT_TRUE(peer.SendData(streamId, TestH2Peer::Frame(response.SerializeAsString()), false))
                    << peer.LastError();
            }
        }
    }
};

class FakeEtcdService
{
public:
    FakeEtcdService(muduo::net::EventLoop &loop, uint16_t port, std::vector<bool> memberHealth)
        : server(&loop, muduo::net::InetAddress(port, true), "fake_etcd_service")
    {
        server.setConnectionCallback(
            [accepted = accepted, memberHealth = std::move(memberHealth)](const muduo::net::TcpConnectionPtr &conn)
            {
                if (!conn->connected())
                {
                    return;
                }
                const auto member = std::make_shared<EtcdMember>();
                member->healthy = *accepted < memberHealth.size() && memberHealth[*accepted];
                ++*accepted;
                conn->setTcpNoDelay(true);
                conn->setContext(member);
                Flush(conn, *member); // 服务端 SETTINGS
            });
        server.setMessageCallback(
            [](const muduo::net::TcpConnectionPtr &conn, muduo::net::Buffer *buffer, muduo::Timestamp)
            {
                const auto member = boost::any_cast<std::shared_ptr<EtcdMember>>(conn->getContext());
                EXPECT_TRUE(member->peer.Receive(std::string_view(buffer->peek(), buffer->readableBytes())))
                    << member->peer.LastError();
                buffer->retrieveAll();
                member->Answer();
                Flush(conn, *member);
            });
        server.start();
    }

    size_t AcceptedConnections() const { return *accepted; }

private:
    static void Flush(const muduo::net::TcpConnectionPtr &conn, EtcdMember &member)
    {
        const std::string out = member.peer.TakeOutput();
        if (!out.empty())
        {
            conn->send(out.data(), static_cast<int>(out.size()));
        }
    }

    // 回调与本对象共用计数,回调不绑本对象。
    std::shared_ptr<size_t> accepted{std::make_shared<size_t>(0)};
    muduo::net::TcpServer server;
};

struct CountingSink final : EtcdResponseSink
{
    int ranges{0};
    int renewalAnswers{0};
    int watchRestarts{0};
    int keepAliveRestarts{0};

    int Total() const { return ranges + renewalAnswers + watchRestarts + keepAliveRestarts; }

    void OnRange(const etcdserverpb::RangeRequest *, const etcdserverpb::RangeResponse &) override { ++ranges; }
    void OnPut(const etcdserverpb::PutResponse &) override {}
    void OnDeleteRange(const etcdserverpb::DeleteRangeResponse &) override {}
    void OnWatch(const etcdserverpb::WatchResponse &) override {}
    void OnKeepAlive(const etcdserverpb::LeaseKeepAliveResponse &) override { ++renewalAnswers; }
    void OnWatchStreamRestarted() override { ++watchRestarts; }
    void OnKeepAliveStreamRestarted() override { ++keepAliveRestarts; }
};

class EtcdTransportRedialTest : public ::testing::Test
{
protected:
    static void SetUpTestSuite() { muduo_grpc_test::EnsureSocketsInitialized(); }

    void Start(std::vector<bool> memberHealth)
    {
        const uint16_t port = muduo_grpc_test::FindFreeLoopbackPort();
        ASSERT_NE(port, 0) << "no free loopback port";
        etcd = std::make_unique<FakeEtcdService>(loop, port, std::move(memberHealth));
        transport = std::make_unique<MuduoEtcdTransport>(loop, "127.0.0.1:" + std::to_string(port), sink, kLimit);
    }

    void TearDown() override
    {
        transport.reset();
        RunLoopFor(loop, 200ms); // 让排队的连接释放、断开跑完,再拆服务端
        etcd.reset();
        RunLoopFor(loop, 50ms);
    }

    // 每隔 kPace 发一次,直到 done 成立或到活性上限。
    bool SendUntil(const std::function<void()> &send, const std::function<bool()> &done)
    {
        const auto deadline = std::chrono::steady_clock::now() + kLiveness;
        while (!done() && std::chrono::steady_clock::now() < deadline)
        {
            send();
            RunLoopFor(loop, kPace);
        }
        return done();
    }

    muduo::net::EventLoop loop; // 最先构造、最后析构
    CountingSink sink;          // 活过 transport
    std::unique_ptr<FakeEtcdService> etcd;
    std::unique_ptr<MuduoEtcdTransport> transport;
};

// 应答清零计时:两次续约隔得再久,只要都有应答就一直用同一条连接。
TEST_F(EtcdTransportRedialTest, AnsweredRenewalsKeepTheConnection)
{
    ASSERT_NO_FATAL_FAILURE(Start({true}));
    for (int renewal = 1; renewal <= 3; ++renewal)
    {
        transport->KeepAliveWrite(Renewal());
        ASSERT_TRUE(RunLoopUntil(loop, [this, renewal] { return sink.renewalAnswers == renewal; }, kLiveness));
        RunLoopFor(loop, kLimit + kPace);
    }
    EXPECT_EQ(etcd->AcceptedConnections(), 1u);
}

// 续约没有应答就换连接;第一次换到的可能还是没被 Service 摘掉的坏成员,要接着换,直到有应答。
TEST_F(EtcdTransportRedialTest, UnansweredRenewalsRedialUntilAMemberAnswers)
{
    ASSERT_NO_FATAL_FAILURE(Start({false, false, true}));
    ASSERT_TRUE(SendUntil([this] { transport->KeepAliveWrite(Renewal()); }, [this] { return sink.renewalAnswers > 0; }));
    EXPECT_EQ(etcd->AcceptedConnections(), 3u);
    EXPECT_EQ(sink.keepAliveRestarts, 2) << "every new connection must renew at once";
    EXPECT_EQ(sink.watchRestarts, 2) << "watches of the old connection are gone; discovery must reconcile";
}

// 热关停的连接只读不续约,靠 unary 一直失败来发现。
TEST_F(EtcdTransportRedialTest, FailingCallsRedial)
{
    ASSERT_NO_FATAL_FAILURE(Start({false, true}));
    ASSERT_TRUE(SendUntil([this] { transport->Range(DiscoveryRange()); }, [this] { return sink.ranges > 0; }));
    EXPECT_EQ(etcd->AcceptedConnections(), 2u);
}

// 先析构再触发回调:换连接之后立刻销毁,新旧连接上的在途调用与流都不再回调 sink。
TEST_F(EtcdTransportRedialTest, DestroyedAfterRedialNeverCallsTheSink)
{
    ASSERT_NO_FATAL_FAILURE(Start({false, true}));
    ASSERT_TRUE(SendUntil(
        [this]
        {
            transport->Range(DiscoveryRange());
            transport->KeepAliveWrite(Renewal());
        },
        [this] { return sink.keepAliveRestarts == 1; }));
    transport->Range(DiscoveryRange());
    transport->KeepAliveWrite(Renewal());
    transport.reset();
    const int before = sink.Total();
    RunLoopFor(loop, 300ms);
    EXPECT_EQ(sink.Total(), before);
}
} // namespace
