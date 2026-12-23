#include <chrono>
#include <cstdio>
#include <deque>
#include <functional>
#include <optional>
#include <string>
#include <vector>

#include <gtest/gtest.h>

#include "core/system/scene_task_scope.h"
#include "modules/audit/audit_outbox.h"
#include "modules/audit/audit_outbox_stats.h"
#include "muduo/base/Logging.h" // Logger::setOutput:数存盘重试那一行的级别(见 ScopedSaveRetryLogCapture)
#include "muduo/net/EventLoop.h"
#include "player/system/player_store_claim_stats.h"
#include "player/system/player_store_client.h"
#include "player/system/player_store_projection.h"

// 存盘状态机(docs/design/player-save-direct-commit.md §5.1)与片段投影。传输、定时器、发号都是假的。
namespace
{
    constexpr Guid kPlayer = 7;
    constexpr uint64_t kEpoch = 100;
    constexpr auto kCharacter = static_cast<std::size_t>(playerstore::PLAYER_STORE_KIND_CHARACTER);
    constexpr auto kWallet = static_cast<std::size_t>(playerstore::PLAYER_STORE_KIND_WALLET);
    constexpr auto kProfile = static_cast<std::size_t>(playerstore::PLAYER_STORE_KIND_PROFILE);

    PlayerStoreClient::SubmitOptions Released()
    {
        PlayerStoreClient::SubmitOptions options;
        options.release = true;
        return options;
    }

    PlayerStoreClient::SubmitOptions Forced()
    {
        PlayerStoreClient::SubmitOptions options;
        options.force = true;
        return options;
    }

    player_store_rows::KindBytes Rows(const std::string &hot, const std::string &asset = "a0")
    {
        player_store_rows::KindBytes rows;
        rows[kCharacter] = hot;
        rows[kWallet] = asset;
        return rows;
    }

    struct Fixture
    {
        muduo::net::EventLoop loop;
        SceneTaskScope tasks{loop};
        struct Sent
        {
            playerstore::SavePlayerRequest request;
            PlayerStoreClient::SendDone done;
        };
        std::deque<Sent> sent;
        struct SentClaim
        {
            playerstore::LoadAndClaimRequest request;
            PlayerStoreClient::ClaimDone done;
        };
        std::deque<SentClaim> sentClaims;
        // 认领结束的记录:没有结论时 second 为空。
        std::vector<std::pair<Guid, std::optional<playerstore::LoadAndClaimResult>>> claimed;
        bool loadAbandoned{false};
        uint64_t claimEpoch{kEpoch};
        PlayerStoreClient::Clock::time_point clock{};
        std::vector<std::function<void()>> timers;
        std::vector<double> delays;
        std::vector<Guid> settled;
        bool nodeAvailable{true};
        bool seqExhausted{false};
        uint64_t nextSeq{1000};
        PlayerStoreClient::Options options;

        Fixture()
        {
            options.send = [this](const playerstore::SavePlayerRequest &request, PlayerStoreClient::SendDone done)
            {
                if (!nodeAvailable)
                {
                    return false;
                }
                sent.push_back({request, std::move(done)});
                return true;
            };
            options.schedule = [this](double delay, std::function<void()> fn)
            {
                delays.push_back(delay);
                timers.push_back(std::move(fn));
            };
            options.nextSeq = [this](Guid) -> std::optional<uint64_t>
            {
                if (seqExhausted)
                {
                    return std::nullopt;
                }
                return ++nextSeq;
            };
            options.onSettled = [this](Guid player) { settled.push_back(player); };
            options.instanceId = [] { return std::string("instance-a"); };
            options.sendClaim = [this](const playerstore::LoadAndClaimRequest &request, PlayerStoreClient::ClaimDone done)
            {
                if (!nodeAvailable)
                {
                    return false;
                }
                sentClaims.push_back({request, std::move(done)});
                return true;
            };
            options.claimRequest = [this](Guid player) -> std::optional<playerstore::LoadAndClaimRequest>
            {
                if (loadAbandoned)
                {
                    return std::nullopt;
                }
                playerstore::LoadAndClaimRequest request;
                request.set_player_id(player);
                request.set_owner_epoch(claimEpoch);
                request.set_instance_id("instance-a");
                return request;
            };
            options.onClaimed = [this](Guid player, const playerstore::LoadAndClaimResponse *response)
            {
                std::optional<playerstore::LoadAndClaimResult> result;
                if (response != nullptr)
                {
                    result = response->result();
                }
                claimed.emplace_back(player, result);
            };
            options.now = [this] { return clock; };
        }

        void Reply(playerstore::SavePlayerResult result, uint64_t rowEpoch = 0, uint64_t rowSeq = 0)
        {
            ASSERT_FALSE(sent.empty());
            Sent front = std::move(sent.front());
            sent.pop_front();
            playerstore::SavePlayerResponse response;
            response.set_result(result);
            response.set_row_owner_epoch(rowEpoch);
            response.set_row_save_seq(rowSeq);
            front.done(true, &response);
        }

        void ReplyClaimWith(const playerstore::LoadAndClaimResponse &response)
        {
            ASSERT_FALSE(sentClaims.empty());
            SentClaim front = std::move(sentClaims.front());
            sentClaims.pop_front();
            front.done(true, &response);
        }

        void ReplyClaim(playerstore::LoadAndClaimResult result)
        {
            playerstore::LoadAndClaimResponse response;
            response.set_result(result);
            ReplyClaimWith(response);
        }

        void ReplyClaimed(uint32_t storageId, uint64_t ownerEpoch, uint64_t saveSeq, const player_store_rows::KindBytes &rows)
        {
            playerstore::LoadAndClaimResponse response;
            response.set_result(playerstore::LOAD_AND_CLAIM_CLAIMED);
            response.set_storage_id(storageId);
            response.set_owner_epoch(ownerEpoch);
            response.set_save_seq(saveSeq);
            for (std::size_t kind = 1; kind < player_store_rows::kKindCount; ++kind)
            {
                if (!rows[kind].empty())
                {
                    auto *row = response.add_rows();
                    row->set_kind(static_cast<playerstore::PlayerStoreKind>(kind));
                    row->set_payload(rows[kind]);
                }
            }
            ReplyClaimWith(response);
        }

        void ReplyClaimUnknown()
        {
            ASSERT_FALSE(sentClaims.empty());
            SentClaim front = std::move(sentClaims.front());
            sentClaims.pop_front();
            front.done(false, nullptr);
        }

        void ReplyUnknown()
        {
            ASSERT_FALSE(sent.empty());
            Sent front = std::move(sent.front());
            sent.pop_front();
            front.done(false, nullptr);
        }

        void FireTimers()
        {
            auto fired = std::move(timers);
            timers.clear();
            for (auto &timer : fired)
            {
                timer();
            }
        }
    };

    std::string PayloadOf(const playerstore::SavePlayerRequest &request, std::size_t kind)
    {
        for (const auto &row : request.rows())
        {
            if (static_cast<std::size_t>(row.kind()) == kind)
            {
                return row.payload();
            }
        }
        return "<absent>";
    }
}

TEST(PlayerStoreClientTest, NotSeededIsReported)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    EXPECT_EQ(PlayerStoreClient::SubmitResult::kNotSeeded, client.Submit(kPlayer, Rows("h"), {}, nullptr));
    EXPECT_TRUE(f.sent.empty());
}

TEST(PlayerStoreClientTest, OnlyDirtyKindsAreSent)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 42, kEpoch, 0, Rows("h0", "a0")));
    EXPECT_EQ(PlayerStoreClient::SubmitResult::kAlreadyPersisted, client.Submit(kPlayer, Rows("h0", "a0"), {}, nullptr));
    EXPECT_TRUE(f.sent.empty()) << "没有变化不发,也不取序号";
    EXPECT_EQ(1000u, f.nextSeq);

    PlayerStoreClient::SubmitOptions withGen;
    withGen.schemaGen = 3;
    EXPECT_EQ(PlayerStoreClient::SubmitResult::kAccepted, client.Submit(kPlayer, Rows("h1", "a0"), withGen, nullptr));
    ASSERT_EQ(1u, f.sent.size());
    const auto &request = f.sent.front().request;
    EXPECT_EQ(3u, request.schema_gen());
    EXPECT_EQ(kPlayer, request.player_id());
    EXPECT_EQ(42u, request.storage_id());
    EXPECT_EQ(kEpoch, request.owner_epoch());
    EXPECT_EQ(1001u, request.save_seq());
    EXPECT_EQ("instance-a", request.instance_id());
    ASSERT_EQ(1, request.rows_size());
    EXPECT_EQ("h1", PayloadOf(request, kCharacter));
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    EXPECT_FALSE(client.HasUnsettled(kPlayer));
    EXPECT_EQ(PlayerStoreClient::SubmitResult::kAlreadyPersisted, client.Submit(kPlayer, Rows("h1", "a0"), {}, nullptr))
        << "提交成功后比较基准更新";
}

// 单在途:在途期间的快照互相覆盖,只发最新的,回调全部保留。
TEST(PlayerStoreClientTest, SingleInflightCoalescesPendingSnapshots)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    std::vector<std::string> calls;
    auto record = [&calls](const char *name)
    {
        return [&calls, name](const PlayerStoreClient::SaveResult &result)
        {
            calls.push_back(std::string(name) + (result.status == PlayerStoreClient::SaveStatus::kCommitted ? ":ok" : ":other") +
                            (result.superseded ? ":superseded" : ""));
        };
    };
    client.Submit(kPlayer, Rows("h1"), {}, record("first"));
    client.Submit(kPlayer, Rows("h2"), {}, record("second"));
    client.Submit(kPlayer, Rows("h3"), {}, record("third"));
    ASSERT_EQ(1u, f.sent.size()) << "同时只有一个在途";
    EXPECT_TRUE(client.HasUnsettled(kPlayer));

    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    ASSERT_EQ(1u, calls.size());
    EXPECT_EQ("first:ok", calls[0]);
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_EQ("h3", PayloadOf(f.sent.front().request, kCharacter)) << "只发最新的快照";
    EXPECT_TRUE(f.settled.empty()) << "有 pending 时不算完成";

    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    ASSERT_EQ(3u, calls.size());
    EXPECT_EQ("second:ok:superseded", calls[1]) << "被取代的快照没有被写,回调要能分辨";
    EXPECT_EQ("third:ok", calls[2]);
    ASSERT_EQ(1u, f.settled.size());
    EXPECT_FALSE(client.HasUnsettled(kPlayer));
}

// 结果未知:同内容、同序号、同代次重试;退避翻倍封顶;拿到结果才发下一笔。
TEST(PlayerStoreClientTest, UnknownOutcomeRetriesSameRequest)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    client.Submit(kPlayer, Rows("h1"), {}, nullptr);
    const std::string original = f.sent.front().request.SerializeAsString();

    client.Submit(kPlayer, Rows("h2"), {}, nullptr);
    client.SetOwnerEpoch(kPlayer, kEpoch + 50);

    for (int i = 0; i < 6; ++i)
    {
        f.ReplyUnknown();
        EXPECT_TRUE(f.sent.empty()) << "退避期内不发";
        f.FireTimers();
        ASSERT_EQ(1u, f.sent.size());
        EXPECT_EQ(original, f.sent.front().request.SerializeAsString()) << "重试不换序号,也不跟着改代次";
    }
    EXPECT_EQ((std::vector<double>{0.5, 1.0, 2.0, 4.0, 5.0, 5.0}), f.delays);
    EXPECT_EQ(1001u, f.sent.front().request.save_seq());

    f.Reply(playerstore::SAVE_PLAYER_EQUAL);
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_EQ(1002u, f.sent.front().request.save_seq());
    EXPECT_EQ("h2", PayloadOf(f.sent.front().request, kCharacter));
    EXPECT_EQ(kEpoch + 50, f.sent.front().request.owner_epoch()) << "下一笔用新代次";
}

// 超过传输上限的请求发不出去:通道在本地就拒了,那是「结果未知」,会永远重试,退出也收不了尾。按 TOO_LARGE 处理。
TEST(PlayerStoreClientTest, OversizedRequestIsRefusedWithoutSending)
{
    Fixture f;
    f.options.maxRequestBytes = 128;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    std::vector<playerstore::SavePlayerResult> results;
    EXPECT_EQ(PlayerStoreClient::SubmitResult::kAccepted, client.Submit(kPlayer, Rows(std::string(256, 'x')), {},
        [&results](const PlayerStoreClient::SaveResult &result) { results.push_back(result.result); }));
    EXPECT_TRUE(results.empty()) << "调用方还在自己的栈上,不能同步回调";
    EXPECT_TRUE(client.HasUnsettled(kPlayer));

    ASSERT_EQ(1u, f.timers.size());
    f.FireTimers();
    ASSERT_EQ(1u, results.size());
    EXPECT_EQ(playerstore::SAVE_PLAYER_TOO_LARGE, results[0]);
    EXPECT_TRUE(f.sent.empty());
    EXPECT_FALSE(client.HasUnsettled(kPlayer));
    EXPECT_EQ(1u, f.settled.size());

    EXPECT_EQ(PlayerStoreClient::SubmitResult::kAccepted, client.Submit(kPlayer, Rows("h1"), {}, nullptr));
    ASSERT_EQ(1u, f.sent.size()) << "变小了照常发";
    EXPECT_EQ("h1", PayloadOf(f.sent.front().request, kCharacter));
}

// 无状态释放只要说明不用再试就能写标记,否则玩家锁死到节点重启;部署和代码问题不算。
TEST(PlayerStoreClientTest, DetachedReleaseSettledTable)
{
    for (const auto result : {playerstore::SAVE_PLAYER_COMMITTED, playerstore::SAVE_PLAYER_EQUAL, playerstore::SAVE_PLAYER_NO_OWNER,
                              playerstore::SAVE_PLAYER_UNCLAIMED, playerstore::SAVE_PLAYER_STALE_OWNER, playerstore::SAVE_PLAYER_NOT_HOLDER,
                              playerstore::SAVE_PLAYER_OLDER_SEQ})
    {
        EXPECT_TRUE(DetachedReleaseSettled(result)) << playerstore::SavePlayerResult_Name(result);
    }
    for (const auto result : {playerstore::SAVE_PLAYER_RESULT_UNSPECIFIED, playerstore::SAVE_PLAYER_INVALID, playerstore::SAVE_PLAYER_TOO_LARGE,
                              playerstore::SAVE_PLAYER_SCHEMA_REGRESSED, playerstore::SAVE_PLAYER_SCHEMA_TOO_NEW})
    {
        EXPECT_FALSE(DetachedReleaseSettled(result)) << playerstore::SavePlayerResult_Name(result);
    }
}

// 重试延迟经过抖动,基础延迟照常翻倍。认领走同一个抖动。
TEST(PlayerStoreClientTest, RetryDelayGoesThroughJitter)
{
    Fixture f;
    f.options.jitter = [](double delaySec) { return delaySec / 2.0; };
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    client.Submit(kPlayer, Rows("h1"), {}, nullptr);
    f.ReplyUnknown();
    f.FireTimers();
    f.ReplyUnknown();
    ASSERT_EQ(2u, f.delays.size());
    EXPECT_DOUBLE_EQ(0.25, f.delays[0]);
    EXPECT_DOUBLE_EQ(0.5, f.delays[1]);

    f.delays.clear();
    client.RequestClaim(kPlayer + 1);
    f.ReplyClaimUnknown();
    ASSERT_EQ(1u, f.delays.size());
    EXPECT_DOUBLE_EQ(0.25, f.delays[0]);
}

TEST(PlayerStoreClientTest, NoNodeRetriesWithoutConsumingTheRequest)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    f.nodeAvailable = false;
    EXPECT_EQ(PlayerStoreClient::SubmitResult::kAccepted, client.Submit(kPlayer, Rows("h1"), {}, nullptr));
    EXPECT_TRUE(f.sent.empty());
    f.FireTimers();
    EXPECT_TRUE(f.sent.empty());
    f.nodeAvailable = true;
    f.FireTimers();
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_EQ(1001u, f.sent.front().request.save_seq()) << "序号不因为发不出去而变化";
}

namespace
{
    std::vector<std::string> gSaveRetryLogLines;

    void CaptureSaveRetryLogLine(const char *msg, int len)
    {
        gSaveRetryLogLines.emplace_back(msg, static_cast<std::size_t>(len));
        std::fwrite(msg, 1, static_cast<std::size_t>(len), stdout);
    }

    void WriteSaveRetryLogToStdout(const char *msg, int len)
    {
        std::fwrite(msg, 1, static_cast<std::size_t>(len), stdout);
    }

    // 作用域内把 muduo 的输出接进 gSaveRetryLogLines(照抄到 stdout),级别至少放到 WARN;析构时还给 stdout、还原级别。
    // muduo 没有「取当前出口」的接口,它的默认出口同样是写 stdout,所以还成等价的这一个。
    class ScopedSaveRetryLogCapture
    {
    public:
        ScopedSaveRetryLogCapture() : previousLevel(muduo::Logger::logLevel())
        {
            gSaveRetryLogLines.clear();
            if (previousLevel > muduo::Logger::WARN)
            {
                muduo::Logger::setLogLevel(muduo::Logger::WARN);
            }
            muduo::Logger::setOutput(&CaptureSaveRetryLogLine);
        }
        ~ScopedSaveRetryLogCapture()
        {
            muduo::Logger::setOutput(&WriteSaveRetryLogToStdout);
            muduo::Logger::setLogLevel(previousLevel);
        }
        ScopedSaveRetryLogCapture(const ScopedSaveRetryLogCapture &) = delete;
        ScopedSaveRetryLogCapture &operator=(const ScopedSaveRetryLogCapture &) = delete;

    private:
        muduo::Logger::LogLevel previousLevel;
    };

    // 某个级别的存盘重试行数。级别字段定宽:"WARN  "、"ERROR "(muduo Logging.cc 的 LogLevelName)。
    std::size_t SaveRetryLines(const char *levelField)
    {
        std::size_t count = 0;
        for (const auto &line : gSaveRetryLogLines)
        {
            if (line.find(levelField) != std::string::npos && line.find("metric=player_store_save_retry") != std::string::npos)
            {
                ++count;
            }
        }
        return count;
    }
}

// 没发出去和发出去没结论分开记。go/db 按连接寿命换连接之后,下一笔存盘必然没发出去、退避后就发出去了,这是常态,
// 只记 WARN;持续发不出去(第 13 次)才记 ERROR。发出去而没有结论第一次就记 ERROR,不被前面没发出去的次数节流。
// 冒烟门禁按 ERROR 级别的这一行判红(docs/design/smoke-only-defect-gates.md 第 7 节 B 规则 cpp-player-store-save-retry)。
TEST(PlayerStoreClientTest, UnsentRetryWarnsFirstAndErrorsOnlyWhenItPersists)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    ScopedSaveRetryLogCapture capture;

    f.nodeAvailable = false;
    client.Submit(kPlayer, Rows("h1"), {}, nullptr);
    EXPECT_EQ(1u, SaveRetryLines("WARN  "));
    EXPECT_EQ(0u, SaveRetryLines("ERROR ")) << "换连接之后第一笔没发出去是常态";
    f.nodeAvailable = true;
    f.FireTimers();
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    ASSERT_FALSE(client.HasUnsettled(kPlayer));
    EXPECT_EQ(0u, SaveRetryLines("ERROR "));

    f.nodeAvailable = false;
    client.Submit(kPlayer, Rows("h2"), {}, nullptr);
    EXPECT_EQ(2u, SaveRetryLines("WARN  ")) << "下一笔从第一次重新数";
    for (int attempt = 2; attempt <= 13; ++attempt)
    {
        f.FireTimers();
    }
    EXPECT_TRUE(f.sent.empty());
    EXPECT_EQ(2u, SaveRetryLines("WARN  "));
    EXPECT_EQ(1u, SaveRetryLines("ERROR ")) << "第 13 次还发不出去";

    f.nodeAvailable = true;
    f.FireTimers();
    ASSERT_EQ(1u, f.sent.size());
    f.ReplyUnknown();
    EXPECT_EQ(2u, SaveRetryLines("ERROR ")) << "发出去而没有结论";
}

// 被拒绝之前结果未知的那次可能已经提交:这些行必须并入脏集,否则改回原值的行不写。
TEST(PlayerStoreClientTest, RejectedAfterUnknownKeepsRowsDirty)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    PlayerStoreClient::SaveResult seen;
    client.Submit(kPlayer, Rows("h1"), {}, [&seen](const PlayerStoreClient::SaveResult &result) { seen = result; });
    f.ReplyUnknown();
    f.FireTimers();
    f.Reply(playerstore::SAVE_PLAYER_STALE_OWNER, 200, 55);
    EXPECT_EQ(PlayerStoreClient::SaveStatus::kRejected, seen.status);
    EXPECT_EQ(playerstore::SAVE_PLAYER_STALE_OWNER, seen.result);
    EXPECT_EQ(200u, seen.rowOwnerEpoch);
    EXPECT_EQ(55u, seen.rowSaveSeq);
    EXPECT_FALSE(client.HasUnsettled(kPlayer));

    // 内存改回了原值:和 confirmed 相同,但库里可能是 h1,必须写。
    client.SetOwnerEpoch(kPlayer, 300);
    EXPECT_EQ(PlayerStoreClient::SubmitResult::kAccepted, client.Submit(kPlayer, Rows("h0"), {}, nullptr));
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_EQ("h0", PayloadOf(f.sent.front().request, kCharacter));
}

// 明确拒绝也不提交比较基准。
TEST(PlayerStoreClientTest, RejectionDoesNotAdvanceConfirmed)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    client.Submit(kPlayer, Rows("h1"), {}, nullptr);
    f.Reply(playerstore::SAVE_PLAYER_TOO_LARGE);
    EXPECT_EQ(PlayerStoreClient::SubmitResult::kAccepted, client.Submit(kPlayer, Rows("h1"), {}, nullptr));
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_EQ(1002u, f.sent.front().request.save_seq()) << "被拒绝的序号作废,用新序号";
}

// 写权行还没有、go/db 比 scene 旧:这笔没有提交,同一笔过一会儿再试。
TEST(PlayerStoreClientTest, TransientRejectionsRetrySameRequest)
{
    for (const auto result : {playerstore::SAVE_PLAYER_NO_OWNER, playerstore::SAVE_PLAYER_SCHEMA_TOO_NEW})
    {
        Fixture f;
        PlayerStoreClient client(f.options);
        ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
        bool called = false;
        client.Submit(kPlayer, Rows("h1"), {}, [&called](const PlayerStoreClient::SaveResult &) { called = true; });
        f.Reply(result);
        EXPECT_FALSE(called);
        EXPECT_TRUE(client.HasUnsettled(kPlayer));
        f.FireTimers();
        ASSERT_EQ(1u, f.sent.size());
        EXPECT_EQ(1001u, f.sent.front().request.save_seq());
    }
}

// 下线快路径:没有脏行也要发空行 release,否则写权永远不释放。
TEST(PlayerStoreClientTest, ReleaseWithoutChangesStillSends)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    EXPECT_EQ(PlayerStoreClient::SubmitResult::kAccepted, client.Submit(kPlayer, Rows("h0"), Released(), nullptr));
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_TRUE(f.sent.front().request.release());
    EXPECT_EQ(0, f.sent.front().request.rows_size());
}

// 最后一份快照决定 release:断线重连复用实体时,后来的存盘要把释放撤销。
TEST(PlayerStoreClientTest, LatestSnapshotDecidesRelease)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    client.Submit(kPlayer, Rows("h1"), {}, nullptr);
    client.Submit(kPlayer, Rows("h2"), Released(), nullptr);
    client.Submit(kPlayer, Rows("h3"), {}, nullptr);
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_FALSE(f.sent.front().request.release());
}

// 回调里再次 Submit:这份比 pending 新,不能抢到它前面发出去。
TEST(PlayerStoreClientTest, SubmitFromCallbackDoesNotOvertakePending)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    client.Submit(kPlayer, Rows("h1"), {}, [&client](const PlayerStoreClient::SaveResult &)
    {
        client.Submit(kPlayer, Rows("h3"), {}, nullptr);
    });
    client.Submit(kPlayer, Rows("h2"), {}, nullptr);
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_EQ("h3", PayloadOf(f.sent.front().request, kCharacter));
}

// 排队的快照和已提交的相同:回调照常调用,状态是不需要写。
TEST(PlayerStoreClientTest, PendingWithoutChangesCompletesImmediately)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    client.Submit(kPlayer, Rows("h1"), {}, nullptr);
    PlayerStoreClient::SaveStatus status = PlayerStoreClient::SaveStatus::kRejected;
    client.Submit(kPlayer, Rows("h1"), {}, [&status](const PlayerStoreClient::SaveResult &result) { status = result.status; });
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    EXPECT_EQ(PlayerStoreClient::SaveStatus::kAlreadyPersisted, status);
    EXPECT_TRUE(f.sent.empty());
    EXPECT_EQ(1u, f.settled.size());
}

// 存盘未落定时不能重新播种,所以迟到的回包不可能改到重新加载之后的状态。
TEST(PlayerStoreClientTest, CannotReseedOrForgetWhileUnsettled)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    client.Submit(kPlayer, Rows("h1"), {}, nullptr);
    EXPECT_FALSE(client.Seed(kPlayer, 1, kEpoch + 1, 0, Rows("h0")));
    EXPECT_FALSE(client.Forget(kPlayer));
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    EXPECT_TRUE(client.Seed(kPlayer, 1, kEpoch + 1, 0, Rows("h1")));
    EXPECT_TRUE(client.Forget(kPlayer));
    EXPECT_EQ(PlayerStoreClient::SubmitResult::kNotSeeded, client.Submit(kPlayer, Rows("h2"), {}, nullptr));
}

// 压测探针:比脏不看探针,否则恒脏;有脏行时才打戳,打戳后 kProfile 一起发。
TEST(PlayerStoreClientTest, ProbeStampDoesNotMakePlayerAlwaysDirty)
{
    Fixture f;
    f.options.stampProfile = [](Guid, uint64_t saveSeq, std::string &profile) { profile += "|probe" + std::to_string(saveSeq); };
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    EXPECT_EQ(PlayerStoreClient::SubmitResult::kAlreadyPersisted, client.Submit(kPlayer, Rows("h0"), {}, nullptr))
        << "没有脏行不打戳";
    client.Submit(kPlayer, Rows("h1"), {}, nullptr);
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_EQ("|probe1001", PayloadOf(f.sent.front().request, kProfile));
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    EXPECT_EQ(PlayerStoreClient::SubmitResult::kAlreadyPersisted, client.Submit(kPlayer, Rows("h1"), {}, nullptr))
        << "探针不进比较基准";
}

// 不同玩家互不影响。
TEST(PlayerStoreClientTest, PlayersAreIndependent)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(1, 1, kEpoch, 0, Rows("h0")));
    ASSERT_TRUE(client.Seed(2, 1, kEpoch, 0, Rows("h0")));
    client.Submit(1, Rows("h1"), {}, nullptr);
    client.Submit(2, Rows("h1"), {}, nullptr);
    EXPECT_EQ(2u, f.sent.size());
    EXPECT_NE(f.sent[0].request.save_seq(), f.sent[1].request.save_seq());
}

// ── 片段投影 ───────────────────────────────────────────────────────────────

namespace
{
    player_database SamplePlayer()
    {
        player_database db;
        db.set_player_id(7);
        db.mutable_level_component()->set_level(30);
        db.mutable_currency()->add_values(1000);
        db.mutable_profile_component()->set_name("alice");
        db.mutable_skill_list();
        return db;
    }

    google::protobuf::RepeatedPtrField<playerstore::PlayerStoreRow> ToRows(const player_store_rows::KindBytes &bytes)
    {
        google::protobuf::RepeatedPtrField<playerstore::PlayerStoreRow> rows;
        for (std::size_t kind = 1; kind < player_store_rows::kKindCount; ++kind)
        {
            // 退役号(1、2、5)的空位不是行:库里不会有,送进 AssemblePlayer 会按旧布局整份拒绝。
            if (!player_store_rows::IsDataKind(kind))
            {
                continue;
            }
            auto *row = rows.Add();
            row->set_kind(static_cast<playerstore::PlayerStoreKind>(kind));
            row->set_payload(bytes[kind]);
        }
        return rows;
    }
}

TEST(PlayerStoreProjectionTest, EveryFieldBelongsToExactlyOneGroup)
{
    std::string error;
    EXPECT_TRUE(player_store_rows::ValidatePersistGroups(error)) << error;
}

TEST(PlayerStoreProjectionTest, ProjectThenAssembleRestoresTheMessage)
{
    player_database db = SamplePlayer();
    const std::string before = db.SerializeAsString();
    player_store_rows::KindBytes bytes;
    std::string error;
    ASSERT_TRUE(player_store_rows::ProjectPlayer(db, bytes, error)) << error;
    EXPECT_EQ(before, db.SerializeAsString()) << "投影之后消息要恢复原样";

    player_database restored;
    ASSERT_TRUE(player_store_rows::AssemblePlayer(ToRows(bytes), restored, error)) << error;
    EXPECT_EQ(30u, restored.level_component().level());
    ASSERT_EQ(1, restored.currency().values_size());
    EXPECT_EQ(1000u, restored.currency().values(0));
    EXPECT_EQ("alice", restored.profile_component().name());
    EXPECT_EQ(0u, restored.player_id()) << "元数据不进片段,由调用方填回";
}

// 两次投影结果逐字节相同:比脏靠它。
TEST(PlayerStoreProjectionTest, ProjectionIsDeterministic)
{
    player_database db = SamplePlayer();
    player_store_rows::KindBytes first;
    player_store_rows::KindBytes second;
    std::string error;
    ASSERT_TRUE(player_store_rows::ProjectPlayer(db, first, error)) << error;
    ASSERT_TRUE(player_store_rows::ProjectPlayer(db, second, error)) << error;
    EXPECT_EQ(first, second);
}

// 字段换组之后库里两行各有一份:只认当前分组那一行,repeated 不能追加出双份。
TEST(PlayerStoreProjectionTest, FieldInTwoRowsIsNotMergedTwice)
{
    player_database inAsset;
    inAsset.mutable_currency()->add_values(1000);
    // 模拟换行之前的布局:货币曾经写在 kCharacter 行里,现在属于 kWallet。
    player_database inHot;
    inHot.mutable_currency()->add_values(1000);
    inHot.mutable_level_component()->set_level(30);

    google::protobuf::RepeatedPtrField<playerstore::PlayerStoreRow> rows;
    auto *hot = rows.Add();
    hot->set_kind(playerstore::PLAYER_STORE_KIND_CHARACTER);
    hot->set_payload(inHot.SerializeAsString());
    auto *asset = rows.Add();
    asset->set_kind(playerstore::PLAYER_STORE_KIND_WALLET);
    asset->set_payload(inAsset.SerializeAsString());

    player_database restored;
    std::string error;
    ASSERT_TRUE(player_store_rows::AssemblePlayer(rows, restored, error)) << error;
    EXPECT_EQ(1, restored.currency().values_size()) << "repeated 字段不能翻倍";
    EXPECT_EQ(30u, restored.level_component().level());
}

// 走到投影的消息顶层不该有未知字段:行里不认识的顶层字段不进内存,由存盘状态机按行保管。
// 有就说明这份消息不是从行里加载来的,投影不知道该把它们写回哪一行,拒绝比写丢强。
TEST(PlayerStoreProjectionTest, ProjectRefusesAMessageWithUnknownTopLevelFields)
{
    player_database db;
    db.GetReflection()->MutableUnknownFields(&db)->AddVarint(9999, 1);
    player_store_rows::KindBytes bytes;
    std::string error;
    EXPECT_FALSE(player_store_rows::ProjectPlayer(db, bytes, error));
    EXPECT_FALSE(error.empty());
}

// 新旧版本混跑:更新版本在等级那一行里写了本二进制不认识的顶层字段。拼装照常成功,这些字段不并进消息;
// CarriedTopLevelBytes 把它们原样取出来。本二进制改了这一行里自己认识的字段再存,投影结果接上取出来的字节,
// 更新版本读回来的还是全部字段。
TEST(PlayerStoreProjectionTest, UnknownTopLevelFieldsOfARowAreCarriedOutsideTheMessage)
{
    player_database newer;
    newer.mutable_level_component()->set_level(30);
    newer.GetReflection()->MutableUnknownFields(&newer)->AddVarint(9999, 100);
    newer.GetReflection()->MutableUnknownFields(&newer)->AddLengthDelimited(9998, "specialization");
    const std::string stored = newer.SerializeAsString();

    google::protobuf::RepeatedPtrField<playerstore::PlayerStoreRow> rows;
    auto *row = rows.Add();
    row->set_kind(playerstore::PLAYER_STORE_KIND_CHARACTER);
    row->set_payload(stored);

    player_database restored;
    std::string error;
    ASSERT_TRUE(player_store_rows::AssemblePlayer(rows, restored, error)) << error;
    EXPECT_EQ(30u, restored.level_component().level());
    EXPECT_TRUE(restored.GetReflection()->GetUnknownFields(restored).empty()) << "不认识的顶层字段不并进消息";

    std::string carried;
    ASSERT_TRUE(player_store_rows::CarriedTopLevelBytes(stored, carried));
    ASSERT_FALSE(carried.empty());

    restored.mutable_level_component()->set_level(31);
    player_store_rows::KindBytes bytes;
    ASSERT_TRUE(player_store_rows::ProjectPlayer(restored, bytes, error)) << error;
    player_database reread;
    ASSERT_TRUE(reread.ParseFromString(bytes[kCharacter] + carried));
    EXPECT_EQ(31u, reread.level_component().level());
    const auto &unknown = reread.GetReflection()->GetUnknownFields(reread);
    ASSERT_EQ(2, unknown.field_count());
    bool sawVarint = false;
    bool sawBytes = false;
    for (int i = 0; i < unknown.field_count(); ++i)
    {
        const auto &field = unknown.field(i);
        if (field.number() == 9999)
        {
            ASSERT_EQ(google::protobuf::UnknownField::TYPE_VARINT, field.type());
            EXPECT_EQ(100u, field.varint());
            sawVarint = true;
        }
        if (field.number() == 9998)
        {
            ASSERT_EQ(google::protobuf::UnknownField::TYPE_LENGTH_DELIMITED, field.type());
            EXPECT_EQ("specialization", std::string(field.length_delimited()));
            sawBytes = true;
        }
    }
    EXPECT_TRUE(sawVarint);
    EXPECT_TRUE(sawBytes);
}

// 行里没有不认识的顶层字段时什么都不带;子消息里不认识的字段跟着对象走,不算这一行的顶层内容;解析不了的行报失败。
TEST(PlayerStoreProjectionTest, CarriedTopLevelBytesCoverOnlyTheTopLevelOfARow)
{
    std::string carried = "stale";
    ASSERT_TRUE(player_store_rows::CarriedTopLevelBytes(SamplePlayer().SerializeAsString(), carried));
    EXPECT_TRUE(carried.empty());

    player_database nested = SamplePlayer();
    auto *level = nested.mutable_level_component();
    level->GetReflection()->MutableUnknownFields(level)->AddVarint(9999, 1);
    carried = "stale";
    ASSERT_TRUE(player_store_rows::CarriedTopLevelBytes(nested.SerializeAsString(), carried));
    EXPECT_TRUE(carried.empty());

    // 字段 1 按长度前缀类型开头,长度却没写完。
    EXPECT_FALSE(player_store_rows::CarriedTopLevelBytes("\x0a\xff", carried));
}

// 更新版本才有的行(号比本二进制认识的都大):不读也不拒绝,库里那一行原样留着。
TEST(PlayerStoreProjectionTest, RowOfANewerKindIsLeftAlone)
{
    EXPECT_TRUE(player_store_rows::IsNewerKind(player_store_rows::kKindCount));
    EXPECT_TRUE(player_store_rows::IsNewerKind(99));
    EXPECT_FALSE(player_store_rows::IsNewerKind(1)) << "退役号不是更新版本的行";
    EXPECT_FALSE(player_store_rows::IsNewerKind(kCharacter));

    google::protobuf::RepeatedPtrField<playerstore::PlayerStoreRow> rows;
    auto *newer = rows.Add();
    newer->set_kind(static_cast<playerstore::PlayerStoreKind>(99));
    newer->set_payload("bytes this build cannot read");
    player_database character;
    character.mutable_level_component()->set_level(30);
    auto *known = rows.Add();
    known->set_kind(playerstore::PLAYER_STORE_KIND_CHARACTER);
    known->set_payload(character.SerializeAsString());

    player_database restored;
    std::string error;
    ASSERT_TRUE(player_store_rows::AssemblePlayer(rows, restored, error)) << error;
    EXPECT_EQ(30u, restored.level_component().level());
}

// 提交结果带着这一笔的代次和序号,落盘快照要用它们判断能不能跳过存盘。
TEST(PlayerStoreClientTest, CommitReportsEpochAndSeq)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 55, Rows("h0")));
    PlayerStoreClient::SaveResult seen;
    client.Submit(kPlayer, Rows("h1"), {}, [&seen](const PlayerStoreClient::SaveResult &result) { seen = result; });
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED, kEpoch, 1001);
    EXPECT_EQ(PlayerStoreClient::SaveStatus::kCommitted, seen.status);
    EXPECT_EQ(kEpoch, seen.ownerEpoch);
    EXPECT_EQ(1001u, seen.saveSeq);
    EXPECT_FALSE(seen.superseded);
}

// 没变化的排队快照报告上一次提交的值,而不是 0:否则落盘快照以为这份从没提交过,下一次又要强制写。
TEST(PlayerStoreClientTest, UnchangedPendingReportsLastCommit)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 55, Rows("h0")));
    client.Submit(kPlayer, Rows("h1"), {}, nullptr);
    PlayerStoreClient::SaveResult seen;
    client.Submit(kPlayer, Rows("h1"), {}, [&seen](const PlayerStoreClient::SaveResult &result) { seen = result; });
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    EXPECT_EQ(PlayerStoreClient::SaveStatus::kAlreadyPersisted, seen.status);
    EXPECT_EQ(kEpoch, seen.ownerEpoch);
    EXPECT_EQ(1001u, seen.saveSeq);
}

// force:业务字节没变也要写一笔。
TEST(PlayerStoreClientTest, ForceWritesWithoutDirtyRows)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    EXPECT_EQ(PlayerStoreClient::SubmitResult::kAccepted, client.Submit(kPlayer, Rows("h0"), Forced(), nullptr));
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_EQ(0, f.sent.front().request.rows_size());
    EXPECT_EQ(kEpoch, f.sent.front().request.owner_epoch());
}

// 路由刷新之后业务字节没变也要写一笔把新代次写进库,写过就不再写。
TEST(PlayerStoreClientTest, RaisedEpochIsWrittenOnce)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    client.SetOwnerEpoch(kPlayer, kEpoch + 1);
    EXPECT_EQ(PlayerStoreClient::SubmitResult::kAccepted, client.Submit(kPlayer, Rows("h0"), {}, nullptr));
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_EQ(0, f.sent.front().request.rows_size());
    EXPECT_EQ(kEpoch + 1, f.sent.front().request.owner_epoch());
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    EXPECT_EQ(PlayerStoreClient::SubmitResult::kAlreadyPersisted, client.Submit(kPlayer, Rows("h0"), {}, nullptr));
}

// force 粘性:被覆盖的快照要求一定写一笔,这个要求不能跟着它一起丢。
TEST(PlayerStoreClientTest, ForceSurvivesBeingOverwritten)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    client.Submit(kPlayer, Rows("h1"), {}, nullptr);
    client.Submit(kPlayer, Rows("h1"), Forced(), nullptr);
    client.Submit(kPlayer, Rows("h1"), {}, nullptr);
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    ASSERT_EQ(1u, f.sent.size()) << "没有脏行,但有一份要求强制写";
    EXPECT_EQ(0, f.sent.front().request.rows_size());
}

// 释放提交之后复用实体:库里 released=1,没有脏行也要写一笔把它清掉,否则玩家在线却被当成离线。
TEST(PlayerStoreClientTest, CommittedReleaseIsClearedByNextSave)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    client.Submit(kPlayer, Rows("h0"), Released(), nullptr);
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    EXPECT_EQ(PlayerStoreClient::SubmitResult::kAccepted, client.Submit(kPlayer, Rows("h0"), {}, nullptr));
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_FALSE(f.sent.front().request.release());
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    EXPECT_EQ(PlayerStoreClient::SubmitResult::kAlreadyPersisted, client.Submit(kPlayer, Rows("h0"), {}, nullptr));
}

// 被接管时,排队的快照带着同一个代次,发出去也只会再被拒,一并丢弃。代次变了的照常发。
TEST(PlayerStoreClientTest, OwnerRejectionDropsPendingOfSameEpoch)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    client.Submit(kPlayer, Rows("h1"), {}, nullptr);
    bool droppedSuperseded = false;
    client.Submit(kPlayer, Rows("h2"), {}, [&droppedSuperseded](const PlayerStoreClient::SaveResult &result) { droppedSuperseded = result.superseded; });
    f.Reply(playerstore::SAVE_PLAYER_STALE_OWNER, 200, 1);
    EXPECT_TRUE(droppedSuperseded);
    EXPECT_TRUE(f.sent.empty());
    EXPECT_FALSE(client.HasUnsettled(kPlayer));
}

TEST(PlayerStoreClientTest, OwnerRejectionKeepsPendingOfNewerEpoch)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    client.Submit(kPlayer, Rows("h1"), {}, nullptr);
    client.SetOwnerEpoch(kPlayer, kEpoch + 50);
    client.Submit(kPlayer, Rows("h2"), {}, nullptr);
    f.Reply(playerstore::SAVE_PLAYER_STALE_OWNER, kEpoch + 10, 1);
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_EQ("h2", PayloadOf(f.sent.front().request, kCharacter));
    EXPECT_EQ(kEpoch + 50, f.sent.front().request.owner_epoch());
}

// 序号饱和:不回绕。调用方还在自己的栈上,所以同步告诉它,不走回调。
TEST(PlayerStoreClientTest, ExhaustedSeqIsReportedSynchronously)
{
    Fixture f;
    f.seqExhausted = true;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    bool called = false;
    EXPECT_EQ(PlayerStoreClient::SubmitResult::kSeqExhausted,
              client.Submit(kPlayer, Rows("h1"), {}, [&called](const PlayerStoreClient::SaveResult &) { called = true; }));
    EXPECT_FALSE(called);
    EXPECT_TRUE(f.sent.empty());
    EXPECT_FALSE(client.HasUnsettled(kPlayer));
}

// 排队的快照开始时序号才饱和:调用方早已离开,结局走回调。
TEST(PlayerStoreClientTest, ExhaustedSeqOnPendingRejectsThroughCallback)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    client.Submit(kPlayer, Rows("h1"), {}, nullptr);
    bool rejected = false;
    client.Submit(kPlayer, Rows("h2"), {}, [&rejected](const PlayerStoreClient::SaveResult &result) { rejected = result.status == PlayerStoreClient::SaveStatus::kRejected; });
    f.seqExhausted = true;
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    EXPECT_TRUE(rejected);
    EXPECT_TRUE(f.sent.empty());
    EXPECT_FALSE(client.HasUnsettled(kPlayer));
}

// 不带状态的空行释放:storage_id 是 0,由 go/db 查落点;发不出去就直接报失败,不重试。
TEST(PlayerStoreClientTest, DetachedReleaseSendsEmptyRequestWithoutState)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    bool ok = false;
    playerstore::SavePlayerResult seen = playerstore::SAVE_PLAYER_RESULT_UNSPECIFIED;
    client.ReleaseDetached(kPlayer, kEpoch, 3, [&](bool callOk, playerstore::SavePlayerResult result) { ok = callOk; seen = result; });
    ASSERT_EQ(1u, f.sent.size());
    const auto &request = f.sent.front().request;
    EXPECT_EQ(0u, request.storage_id());
    EXPECT_TRUE(request.release());
    EXPECT_EQ(0, request.rows_size());
    EXPECT_EQ(kEpoch, request.owner_epoch());
    EXPECT_TRUE(client.HasUnsettled(kPlayer)) << "在途期间不能重新认领:它提交时会把 released 置 1";
    EXPECT_FALSE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    EXPECT_EQ((std::vector<Guid>{kPlayer}), client.UnsettledPlayers());
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    EXPECT_TRUE(ok);
    EXPECT_EQ(playerstore::SAVE_PLAYER_COMMITTED, seen);
    EXPECT_FALSE(client.HasUnsettled(kPlayer));
    EXPECT_TRUE(f.timers.empty()) << "不重试";

    f.nodeAvailable = false;
    bool called = false;
    client.ReleaseDetached(kPlayer, kEpoch, 3, [&](bool callOk, playerstore::SavePlayerResult) { called = true; ok = callOk; });
    EXPECT_TRUE(called);
    EXPECT_FALSE(ok);
    EXPECT_FALSE(client.HasUnsettled(kPlayer));
}

// 停机留证据用:只列还有在途或排队的玩家。
TEST(PlayerStoreClientTest, UnsettledPlayersListsOnlyPlayersWithWork)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    ASSERT_TRUE(client.Seed(kPlayer + 1, 1, kEpoch, 0, Rows("h0")));
    client.Submit(kPlayer, Rows("h1"), {}, nullptr);
    EXPECT_EQ((std::vector<Guid>{kPlayer}), client.UnsettledPlayers());
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    EXPECT_TRUE(client.UnsettledPlayers().empty());
}

// ── 认领(规格 §3)────────────────────────────────────────────────────────

// 播种用库里的原字节:没变化的行不写,变了的行带着认领返回的落点、代次发出去。
TEST(PlayerStoreClientTest, FinalStopKeepsAcceptedSaveAndClaimUnsettled)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("old")));
    bool saved = false;
    EXPECT_EQ(PlayerStoreClient::SubmitResult::kAccepted,
        client.Submit(kPlayer, Rows("new"), {}, [&](const PlayerStoreClient::SaveResult&) { saved = true; }));
    client.RequestClaim(kPlayer + 1);
    ASSERT_EQ(1u, f.sent.size());
    ASSERT_EQ(1u, f.sentClaims.size());

    f.tasks.StopAll();
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED, kEpoch, f.sent.front().request.save_seq());
    f.ReplyClaimed(1, kEpoch, 1, Rows("claimed"));
    EXPECT_TRUE(client.HasUnsettled(kPlayer));
    EXPECT_TRUE(client.HasPendingClaim(kPlayer + 1));
    EXPECT_FALSE(saved);
    EXPECT_TRUE(f.claimed.empty());
    EXPECT_EQ(PlayerStoreClient::SubmitResult::kStopped, client.Submit(kPlayer, Rows("never queued"), {}, {}));
    client.RequestClaim(kPlayer + 2);
    EXPECT_FALSE(client.HasPendingClaim(kPlayer + 2));
    EXPECT_TRUE(f.sent.empty());
    EXPECT_TRUE(f.sentClaims.empty());
}

TEST(PlayerStoreClientTest, InlineReplyIsDeliveredAfterSendReturns)
{
    Fixture f;
    bool saved = false;
    f.options.send = [&](const playerstore::SavePlayerRequest& request, PlayerStoreClient::SendDone done) {
        playerstore::SavePlayerResponse reply;
        reply.set_result(playerstore::SAVE_PLAYER_COMMITTED);
        done(true, &reply);
        EXPECT_FALSE(saved);
        EXPECT_EQ(kPlayer, request.player_id());
        return true;
    };
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("old")));
    EXPECT_EQ(PlayerStoreClient::SubmitResult::kAccepted,
        client.Submit(kPlayer, Rows("new"), {}, [&](const PlayerStoreClient::SaveResult& result) {
            EXPECT_EQ(PlayerStoreClient::SaveStatus::kCommitted, result.status);
            saved = true;
        }));
    EXPECT_TRUE(saved);
    EXPECT_FALSE(client.HasUnsettled(kPlayer));
}

TEST(PlayerStoreClientTest, LateSaveReplyCannotCompleteTheNextAttempt)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("old")));
    unsigned completed = 0;
    ASSERT_EQ(PlayerStoreClient::SubmitResult::kAccepted,
        client.Submit(kPlayer, Rows("new"), {}, [&](const PlayerStoreClient::SaveResult&) { ++completed; }));
    ASSERT_EQ(1u, f.sent.size());
    const auto obsolete = f.sent.front().done;
    const auto seq = f.sent.front().request.save_seq();
    f.ReplyUnknown();
    f.FireTimers();
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_EQ(seq, f.sent.front().request.save_seq());

    playerstore::SavePlayerResponse late;
    late.set_result(playerstore::SAVE_PLAYER_COMMITTED);
    obsolete(true, &late);
    EXPECT_TRUE(client.HasUnsettled(kPlayer));
    EXPECT_EQ(0u, completed);
    f.Reply(playerstore::SAVE_PLAYER_EQUAL, kEpoch, seq);
    EXPECT_FALSE(client.HasUnsettled(kPlayer));
    EXPECT_EQ(1u, completed);
}

TEST(PlayerStoreClientTest, ClaimSeedsConfirmedWithRawBytes)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    client.RequestClaim(kPlayer);
    EXPECT_TRUE(client.HasPendingClaim(kPlayer));
    ASSERT_EQ(1u, f.sentClaims.size());
    EXPECT_EQ(kEpoch, f.sentClaims.front().request.owner_epoch());

    f.ReplyClaimed(9, kEpoch, 55, Rows("h0", "a0"));

    EXPECT_FALSE(client.HasPendingClaim(kPlayer));
    ASSERT_EQ(1u, f.claimed.size());
    EXPECT_EQ(playerstore::LOAD_AND_CLAIM_CLAIMED, f.claimed.front().second);
    EXPECT_EQ(PlayerStoreClient::SubmitResult::kAlreadyPersisted, client.Submit(kPlayer, Rows("h0", "a0"), {}, nullptr));
    EXPECT_EQ(PlayerStoreClient::SubmitResult::kAccepted, client.Submit(kPlayer, Rows("h1", "a0"), {}, nullptr));
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_EQ(9u, f.sent.front().request.storage_id());
    EXPECT_EQ(kEpoch, f.sent.front().request.owner_epoch());
    EXPECT_EQ("h1", PayloadOf(f.sent.front().request, kCharacter));
    EXPECT_EQ("<absent>", PayloadOf(f.sent.front().request, kWallet));
}

// 新号库里只有部分行:缺的 kind 按空比较,投影结果也是空就不写。
TEST(PlayerStoreClientTest, ClaimWithMissingRowsTreatsThemAsEmpty)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    client.RequestClaim(kPlayer);
    player_store_rows::KindBytes rows;
    rows[kProfile] = "p0";
    f.ReplyClaimed(1, kEpoch, 1, rows);
    EXPECT_EQ(PlayerStoreClient::SubmitResult::kAlreadyPersisted, client.Submit(kPlayer, rows, {}, nullptr));
}

// 在途的认领不重发。
TEST(PlayerStoreClientTest, ClaimIsNotResentWhileInFlight)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    client.RequestClaim(kPlayer);
    client.RequestClaim(kPlayer);
    EXPECT_EQ(1u, f.sentClaims.size());
}

// 存盘未落定就等:同代次销毁重载时,晚到的那一笔会让库和内存分叉。
TEST(PlayerStoreClientTest, ClaimWaitsForUnsettledSave)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    client.Submit(kPlayer, Rows("h1"), {}, nullptr);

    client.RequestClaim(kPlayer);
    EXPECT_TRUE(client.HasPendingClaim(kPlayer));
    EXPECT_TRUE(f.sentClaims.empty());

    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    EXPECT_EQ(1u, f.sentClaims.size());
}

// 无状态释放在途同样要等:它提交时会把 released 置 1。发不出去也算结束。
TEST(PlayerStoreClientTest, ClaimWaitsForDetachedRelease)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    client.ReleaseDetached(kPlayer, kEpoch, 3, [](bool, playerstore::SavePlayerResult) {});
    client.RequestClaim(kPlayer);
    EXPECT_TRUE(f.sentClaims.empty());
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    EXPECT_EQ(1u, f.sentClaims.size());
}

// 同一玩家至多一笔在途:已有没落定的释放或存盘时再发空行释放,不发请求、同步以结果未知回调。否则先回来的那笔
// 会清掉在途标记,认领不再等还在途的另一笔;释放抢在存盘前落库,还会让那笔存盘被拒、数据丢失。
TEST(PlayerStoreClientTest, DetachedReleaseIsRefusedWhileThePlayerHasUnsettledWork)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    client.ReleaseDetached(kPlayer, kEpoch, 3, [](bool, playerstore::SavePlayerResult) {});
    ASSERT_EQ(1u, f.sent.size());
    std::optional<bool> secondOk;
    client.ReleaseDetached(kPlayer, kEpoch, 3, [&secondOk](bool ok, playerstore::SavePlayerResult) { secondOk = ok; });
    ASSERT_TRUE(secondOk.has_value());
    EXPECT_FALSE(*secondOk);
    EXPECT_EQ(1u, f.sent.size()) << "第二笔不发";

    client.RequestClaim(kPlayer);
    EXPECT_TRUE(f.sentClaims.empty());
    f.ReplyUnknown();
    ASSERT_EQ(1u, f.sentClaims.size()) << "在途的那一笔落定之后才认领";
    EXPECT_EQ(1001u, f.sentClaims.front().request.save_seq_floor()) << "被拒的第二笔没占序号";

    // 有状态的存盘在途时同样不发。
    const Guid other = kPlayer + 1;
    ASSERT_TRUE(client.Seed(other, 1, kEpoch, 0, Rows("h0")));
    client.Submit(other, Rows("h1"), {}, nullptr);
    ASSERT_EQ(1u, f.sent.size());
    secondOk.reset();
    client.ReleaseDetached(other, kEpoch, 3, [&secondOk](bool ok, playerstore::SavePlayerResult) { secondOk = ok; });
    ASSERT_TRUE(secondOk.has_value());
    EXPECT_FALSE(*secondOk);
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_FALSE(f.sent.front().request.release()) << "在途的仍是那笔存盘";
}

// 结果未知就重试(认领幂等),每次重新组请求:路由可能已经带来新的代次。预算用完报告没有结论。
TEST(PlayerStoreClientTest, ClaimRetriesUnknownOutcomeUntilBudget)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    client.RequestClaim(kPlayer);
    f.ReplyClaimUnknown();
    EXPECT_TRUE(f.claimed.empty());
    ASSERT_EQ(1u, f.timers.size());

    f.claimEpoch = kEpoch + 2;
    f.FireTimers();
    ASSERT_EQ(1u, f.sentClaims.size());
    EXPECT_EQ(kEpoch + 2, f.sentClaims.front().request.owner_epoch());

    f.clock += std::chrono::seconds(31);
    f.ReplyClaimUnknown();
    EXPECT_TRUE(f.timers.empty());
    EXPECT_FALSE(client.HasPendingClaim(kPlayer));
    ASSERT_EQ(1u, f.claimed.size());
    EXPECT_FALSE(f.claimed.front().second.has_value());
}

// 发不出去(没有可用节点)同样按退避重试。
TEST(PlayerStoreClientTest, ClaimRetriesWhenNoNodeIsAvailable)
{
    Fixture f;
    f.nodeAvailable = false;
    PlayerStoreClient client(f.options);
    client.RequestClaim(kPlayer);
    EXPECT_TRUE(f.sentClaims.empty());
    ASSERT_EQ(1u, f.timers.size());
    f.nodeAvailable = true;
    f.FireTimers();
    EXPECT_EQ(1u, f.sentClaims.size());
}

// 载入已经放弃(待入场条目没了):不发,报告没有结论。
TEST(PlayerStoreClientTest, ClaimIsNotSentWhenTheLoadWasAbandoned)
{
    Fixture f;
    f.loadAbandoned = true;
    PlayerStoreClient client(f.options);
    client.RequestClaim(kPlayer);
    EXPECT_TRUE(f.sentClaims.empty());
    EXPECT_FALSE(client.HasPendingClaim(kPlayer));
    ASSERT_EQ(1u, f.claimed.size());
    EXPECT_FALSE(f.claimed.front().second.has_value());
}

// 明确拒绝不播种。
TEST(PlayerStoreClientTest, ClaimRefusalDoesNotSeed)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    client.RequestClaim(kPlayer);
    f.ReplyClaim(playerstore::LOAD_AND_CLAIM_NO_OWNER);
    ASSERT_EQ(1u, f.claimed.size());
    EXPECT_EQ(playerstore::LOAD_AND_CLAIM_NO_OWNER, f.claimed.front().second);
    EXPECT_EQ(PlayerStoreClient::SubmitResult::kNotSeeded, client.Submit(kPlayer, Rows("h"), {}, nullptr));
}

// 响应里出现非数据行(PLAYER_STORE_KIND_OWNER=0):不能播一份残缺的基准,否则后面的脏判断全错。
// (更高版本的未知 kind=99 归 IsNewerKind 跳过,由 ClaimLeavesRowsOfNewerKindsUntouched 覆盖。)
TEST(PlayerStoreClientTest, ClaimWithUnknownKindHasNoConclusion)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    client.RequestClaim(kPlayer);
    playerstore::LoadAndClaimResponse response;
    response.set_result(playerstore::LOAD_AND_CLAIM_CLAIMED);
    response.set_owner_epoch(kEpoch);
    response.add_rows()->set_kind(playerstore::PLAYER_STORE_KIND_OWNER);
    f.ReplyClaimWith(response);
    ASSERT_EQ(1u, f.claimed.size());
    EXPECT_FALSE(f.claimed.front().second.has_value());
    EXPECT_EQ(PlayerStoreClient::SubmitResult::kNotSeeded, client.Submit(kPlayer, Rows("h"), {}, nullptr));
}

// 超时之后才到的旧回包不算数:只认当次发送。
TEST(PlayerStoreClientTest, LateClaimReplyOfAnOldAttemptIsIgnored)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    client.RequestClaim(kPlayer);
    auto staleDone = f.sentClaims.front().done;
    f.ReplyClaimUnknown();
    f.FireTimers();
    ASSERT_EQ(1u, f.sentClaims.size());

    playerstore::LoadAndClaimResponse stale;
    stale.set_result(playerstore::LOAD_AND_CLAIM_NO_OWNER);
    staleDone(true, &stale);

    EXPECT_TRUE(f.claimed.empty());
    EXPECT_TRUE(client.HasPendingClaim(kPlayer));
}

// ── 认领时的存盘序号下限(规格 §3.1)──────────────────────────────────────────
// go/db 判存盘只看代次、持有者、序号。本实例同代次重新认领之后前两项不变,认领之前发出、当时没提交的请求晚到时
// 序号比库里大就会被判提交。所以没等到 COMMITTED / EQUAL 的最大序号要随认领带给 go/db,由它把写权行抬到不低于这个值。

// 每一笔都等到了 COMMITTED / EQUAL(结果未知或暂时被拒之后重试确认的也算):认领不带下限。
TEST(PlayerStoreClientTest, ClaimCarriesNoSaveSeqFloorWhenEverySaveWasConfirmed)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    client.Submit(kPlayer, Rows("h1"), {}, nullptr);
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);

    client.Submit(kPlayer, Rows("h2"), {}, nullptr);
    f.ReplyUnknown();
    f.FireTimers();
    f.Reply(playerstore::SAVE_PLAYER_EQUAL);

    client.Submit(kPlayer, Rows("h3"), {}, nullptr);
    f.Reply(playerstore::SAVE_PLAYER_NO_OWNER);
    f.FireTimers();
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    ASSERT_FALSE(client.HasUnsettled(kPlayer));
    ASSERT_TRUE(client.Forget(kPlayer));

    const uint64_t carriedBefore = player_store_claim_stats::ReadSaveSeqFloorCarried();
    client.RequestClaim(kPlayer);
    ASSERT_EQ(1u, f.sentClaims.size());
    EXPECT_EQ(0u, f.sentClaims.front().request.save_seq_floor());
    EXPECT_EQ(carriedBefore, player_store_claim_stats::ReadSaveSeqFloorCarried()) << "没带下限不计数";
}

// 结果未知之后重试被拒(被废黜):更早的那一次发送可能还卡在路上。实体销毁、状态回收、同代次重新认领时带上它的序号。
// 认领成功且响应里的序号盖住了它,记录才清掉。
TEST(PlayerStoreClientTest, ClaimCarriesTheSeqOfASaveThatWasNeverConfirmed)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    client.Submit(kPlayer, Rows("h1"), {}, nullptr);
    ASSERT_EQ(1u, f.sent.size());
    ASSERT_EQ(1001u, f.sent.front().request.save_seq());
    f.ReplyUnknown();
    f.FireTimers();
    f.Reply(playerstore::SAVE_PLAYER_NOT_HOLDER, kEpoch, 0);
    ASSERT_FALSE(client.HasUnsettled(kPlayer));
    ASSERT_TRUE(client.Forget(kPlayer)) << "状态回收不清这条记录:它管的正是回收之后才晚到的请求";

    const uint64_t carriedBefore = player_store_claim_stats::ReadSaveSeqFloorCarried();
    const uint64_t ignoredBefore = player_store_claim_stats::ReadSaveSeqFloorIgnored();
    client.RequestClaim(kPlayer);
    ASSERT_EQ(1u, f.sentClaims.size());
    EXPECT_EQ(1001u, f.sentClaims.front().request.save_seq_floor());
    EXPECT_EQ(carriedBefore + 1, player_store_claim_stats::ReadSaveSeqFloorCarried()) << "带了下限计一次(进程级计数,导出到 /metrics)";

    f.ReplyClaimed(1, kEpoch, 1001, Rows("h0"));
    ASSERT_EQ(1u, f.claimed.size());
    EXPECT_EQ(playerstore::LOAD_AND_CLAIM_CLAIMED, f.claimed.front().second);
    EXPECT_TRUE(f.timers.empty()) << "下限被盖住了,不用再认领";
    EXPECT_EQ(ignoredBefore, player_store_claim_stats::ReadSaveSeqFloorIgnored()) << "go/db 照办了下限";

    ASSERT_TRUE(client.Forget(kPlayer));
    client.RequestClaim(kPlayer);
    ASSERT_EQ(1u, f.sentClaims.size());
    EXPECT_EQ(0u, f.sentClaims.front().request.save_seq_floor()) << "写权行已经抬过,下一次认领不再带";
}

// 没有结果未知、直接被拒的也记:传输层替我们重发过的话,还在路上的也是这个序号。多带一次没有代价,新实体的序号本来就比它大。
TEST(PlayerStoreClientTest, ClaimCarriesTheSeqOfARejectedSave)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    client.Submit(kPlayer, Rows("h1"), {}, nullptr);
    f.Reply(playerstore::SAVE_PLAYER_STALE_OWNER, kEpoch + 1, 0);
    ASSERT_TRUE(client.Forget(kPlayer));

    client.RequestClaim(kPlayer);
    ASSERT_EQ(1u, f.sentClaims.size());
    EXPECT_EQ(1001u, f.sentClaims.front().request.save_seq_floor());
}

// 没成功的认领不动记录:写权行没有被抬过,下一次认领照样带。
TEST(PlayerStoreClientTest, RefusedClaimKeepsTheSaveSeqFloor)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    client.Submit(kPlayer, Rows("h1"), {}, nullptr);
    f.Reply(playerstore::SAVE_PLAYER_NOT_HOLDER, kEpoch, 0);
    ASSERT_TRUE(client.Forget(kPlayer));

    client.RequestClaim(kPlayer);
    f.ReplyClaim(playerstore::LOAD_AND_CLAIM_NOT_HOLDER);
    ASSERT_EQ(1u, f.claimed.size());
    EXPECT_EQ(playerstore::LOAD_AND_CLAIM_NOT_HOLDER, f.claimed.front().second);

    client.RequestClaim(kPlayer);
    ASSERT_EQ(1u, f.sentClaims.size());
    EXPECT_EQ(1001u, f.sentClaims.front().request.save_seq_floor());
}

// go/db 比 scene 旧、不认识 save_seq_floor:响应里的序号比带出去的下限小。认领照常算数(和没有这个字段时一样),
// 也不为它重新认领(旧 go/db 再认领一次也不会抬);记录留着,下一次认领再带,直到本实例有一笔不小于它的序号提交。
TEST(PlayerStoreClientTest, ClaimKeepsTheFloorWhenTheStoreDidNotRaiseTheSeq)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    client.Submit(kPlayer, Rows("h1"), {}, nullptr);
    f.Reply(playerstore::SAVE_PLAYER_NOT_HOLDER, kEpoch, 0);
    ASSERT_TRUE(client.Forget(kPlayer));

    client.RequestClaim(kPlayer);
    ASSERT_EQ(1u, f.sentClaims.size());
    ASSERT_EQ(1001u, f.sentClaims.front().request.save_seq_floor());
    const uint64_t ignoredBefore = player_store_claim_stats::ReadSaveSeqFloorIgnored();
    f.ReplyClaimed(1, kEpoch, 55, Rows("h0"));
    ASSERT_EQ(1u, f.claimed.size());
    EXPECT_EQ(playerstore::LOAD_AND_CLAIM_CLAIMED, f.claimed.front().second) << "旧 go/db 下照常进场";
    EXPECT_FALSE(client.HasPendingClaim(kPlayer));
    EXPECT_TRUE(f.timers.empty());
    EXPECT_EQ(ignoredBefore + 1, player_store_claim_stats::ReadSaveSeqFloorIgnored()) << "计数导出到 /metrics,告警 ScenePlayerStoreClaimFloorIgnored";

    ASSERT_TRUE(client.Forget(kPlayer));
    client.RequestClaim(kPlayer);
    ASSERT_EQ(1u, f.sentClaims.size());
    EXPECT_EQ(1001u, f.sentClaims.front().request.save_seq_floor()) << "没被盖住的记录下一次认领再带";
    f.ReplyClaimed(1, kEpoch, 55, Rows("h0"));
    ASSERT_EQ(2u, f.claimed.size());

    // 新实体的一笔提交了,序号比记录大:写权行已经越过它,晚到的副本只会是 OLDER_SEQ。
    client.Submit(kPlayer, Rows("h2"), {}, nullptr);
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_EQ(1002u, f.sent.front().request.save_seq());
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    ASSERT_TRUE(client.Forget(kPlayer));
    client.RequestClaim(kPlayer);
    ASSERT_EQ(1u, f.sentClaims.size());
    EXPECT_EQ(0u, f.sentClaims.front().request.save_seq_floor());
}

// 无状态释放不重试:发出去却没确认提交的那一笔之后还可能落库、把 released 置 1。它的序号同样带给下一次认领。
TEST(PlayerStoreClientTest, ClaimCarriesTheSeqOfADetachedReleaseThatWasNotConfirmed)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    std::optional<bool> releaseOk;
    client.ReleaseDetached(kPlayer, kEpoch, 3, [&releaseOk](bool ok, playerstore::SavePlayerResult) { releaseOk = ok; });
    ASSERT_EQ(1u, f.sent.size());
    ASSERT_EQ(1001u, f.sent.front().request.save_seq());
    f.ReplyUnknown();
    ASSERT_TRUE(releaseOk.has_value());
    EXPECT_FALSE(*releaseOk);

    client.RequestClaim(kPlayer);
    ASSERT_EQ(1u, f.sentClaims.size());
    EXPECT_EQ(1001u, f.sentClaims.front().request.save_seq_floor());

    // 回了话但没提交的同样记(和有状态的存盘一个规则)。
    const Guid other = kPlayer + 1;
    client.ReleaseDetached(other, kEpoch, 3, [](bool, playerstore::SavePlayerResult) {});
    ASSERT_EQ(1u, f.sent.size());
    ASSERT_EQ(1002u, f.sent.front().request.save_seq());
    f.Reply(playerstore::SAVE_PLAYER_NOT_HOLDER, kEpoch, 0);
    client.RequestClaim(other);
    ASSERT_EQ(2u, f.sentClaims.size());
    EXPECT_EQ(1002u, f.sentClaims.back().request.save_seq_floor());
}

// 没发出去(此刻没有可用节点)的释放 go/db 那边没有这一笔,不记;确认提交了的也不用记。
TEST(PlayerStoreClientTest, DetachedReleaseThatWasNotSentOrWasCommittedLeavesNoFloor)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    f.nodeAvailable = false;
    client.ReleaseDetached(kPlayer, kEpoch, 3, [](bool, playerstore::SavePlayerResult) {});
    ASSERT_TRUE(f.sent.empty());
    f.nodeAvailable = true;
    client.ReleaseDetached(kPlayer, kEpoch, 3, [](bool, playerstore::SavePlayerResult) {});
    ASSERT_EQ(1u, f.sent.size());
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);

    client.RequestClaim(kPlayer);
    ASSERT_EQ(1u, f.sentClaims.size());
    EXPECT_EQ(0u, f.sentClaims.front().request.save_seq_floor());
}

// 认领在途时又记下了没确认的序号:这次认领带的下限没盖住它。调用方今天不会这么做(载入期间不发存盘和空行释放),
// 状态机自己不把这条不变量押在调用方身上:不用这次的结果建实体,带着新的下限再认领一次。
TEST(PlayerStoreClientTest, ClaimIsRepeatedWhenAnUnconfirmedSaveWasRecordedWhileItWasInFlight)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    client.RequestClaim(kPlayer);
    ASSERT_EQ(1u, f.sentClaims.size());
    ASSERT_EQ(0u, f.sentClaims.front().request.save_seq_floor());

    client.ReleaseDetached(kPlayer, kEpoch, 3, [](bool, playerstore::SavePlayerResult) {});
    ASSERT_EQ(1u, f.sent.size());
    ASSERT_EQ(1001u, f.sent.front().request.save_seq());
    f.ReplyUnknown();
    ASSERT_TRUE(f.timers.empty());

    f.ReplyClaimed(1, kEpoch, 55, Rows("h0"));
    EXPECT_TRUE(f.claimed.empty()) << "这次的结果不用来建实体";
    EXPECT_TRUE(client.HasPendingClaim(kPlayer));
    EXPECT_EQ(PlayerStoreClient::SubmitResult::kNotSeeded, client.Submit(kPlayer, Rows("h0"), {}, nullptr)) << "也不播种";
    ASSERT_EQ(1u, f.timers.size());

    f.FireTimers();
    ASSERT_EQ(1u, f.sentClaims.size());
    EXPECT_EQ(1001u, f.sentClaims.front().request.save_seq_floor());
    f.ReplyClaimed(1, kEpoch, 1001, Rows("h0"));
    ASSERT_EQ(1u, f.claimed.size());
    EXPECT_EQ(playerstore::LOAD_AND_CLAIM_CLAIMED, f.claimed.front().second);
    EXPECT_FALSE(client.HasPendingClaim(kPlayer));
}

// 重试之前同样要等存盘落定,不只是第一次:认领带着序号下限,一笔还没落定的请求如果已经记了序号,认领把写权行抬到它,
// 那一笔晚一步的重试就会收到 EQUAL、被当成提交了而实际没写。落定之后才发,带着落定时记下的序号。
TEST(PlayerStoreClientTest, ClaimRetryWaitsForAnUnsettledSave)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    client.RequestClaim(kPlayer);
    f.ReplyClaimUnknown();
    ASSERT_EQ(1u, f.timers.size());

    client.ReleaseDetached(kPlayer, kEpoch, 3, [](bool, playerstore::SavePlayerResult) {});
    ASSERT_EQ(1u, f.sent.size());
    f.FireTimers();
    EXPECT_TRUE(f.sentClaims.empty()) << "空行释放还在途,这次重试不发";
    EXPECT_TRUE(client.HasPendingClaim(kPlayer));
    EXPECT_TRUE(f.claimed.empty());

    f.ReplyUnknown();
    ASSERT_EQ(1u, f.sentClaims.size()) << "落定之后接着认领";
    EXPECT_EQ(1001u, f.sentClaims.front().request.save_seq_floor());
}

// 拒绝应答带回了写权行当时的序号(go/db 锁着写权行读到的已提交值):写权行到过它,不大于它的请求再也提交不了,记录当场清掉;
// 比它大的照样留着。清的依据和提交确认、认领应答是同一条:写权行的序号只升不降。
TEST(PlayerStoreClientTest, SaveRejectionShowingTheRowPassedTheSeqLeavesNoFloor)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    client.Submit(kPlayer, Rows("h1"), {}, nullptr);
    ASSERT_EQ(1u, f.sent.size());
    ASSERT_EQ(1001u, f.sent.front().request.save_seq());
    // 第一次发送结果未知;重试被拒时写权行已经在 1001:那一次其实落了库,之后写权被代为释放。没有还能落地的请求了。
    f.ReplyUnknown();
    f.FireTimers();
    f.Reply(playerstore::SAVE_PLAYER_NOT_HOLDER, kEpoch, 1001);
    ASSERT_TRUE(client.Forget(kPlayer));
    client.RequestClaim(kPlayer);
    ASSERT_EQ(1u, f.sentClaims.size());
    EXPECT_EQ(0u, f.sentClaims.front().request.save_seq_floor()) << "写权行已经到过 1001";

    // 写权行还没到这一笔的序号:这一笔可能还有别的副本在路上,留着。
    const Guid other = kPlayer + 1;
    ASSERT_TRUE(client.Seed(other, 1, kEpoch, 0, Rows("h0")));
    client.Submit(other, Rows("h1"), {}, nullptr);
    ASSERT_EQ(1u, f.sent.size());
    ASSERT_EQ(1002u, f.sent.front().request.save_seq());
    f.Reply(playerstore::SAVE_PLAYER_NOT_HOLDER, kEpoch, 1001);
    ASSERT_TRUE(client.Forget(other));
    client.RequestClaim(other);
    ASSERT_EQ(2u, f.sentClaims.size());
    EXPECT_EQ(1002u, f.sentClaims.back().request.save_seq_floor());
}

// 被拒的认领应答同样带着写权行的序号(库里原来的值):它不小于记录时,记录同样清掉。
TEST(PlayerStoreClientTest, RefusedClaimShowingTheRowPassedTheFloorClearsIt)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    client.Submit(kPlayer, Rows("h1"), {}, nullptr);
    f.Reply(playerstore::SAVE_PLAYER_NOT_HOLDER, kEpoch, 0);
    ASSERT_TRUE(client.Forget(kPlayer));

    client.RequestClaim(kPlayer);
    ASSERT_EQ(1u, f.sentClaims.size());
    ASSERT_EQ(1001u, f.sentClaims.front().request.save_seq_floor());
    playerstore::LoadAndClaimResponse refused;
    refused.set_result(playerstore::LOAD_AND_CLAIM_NOT_HOLDER);
    refused.set_owner_epoch(kEpoch);
    refused.set_save_seq(1500);
    f.ReplyClaimWith(refused);
    ASSERT_EQ(1u, f.claimed.size());
    EXPECT_EQ(playerstore::LOAD_AND_CLAIM_NOT_HOLDER, f.claimed.front().second);

    client.RequestClaim(kPlayer);
    ASSERT_EQ(1u, f.sentClaims.size());
    EXPECT_EQ(0u, f.sentClaims.front().request.save_seq_floor()) << "写权行已经到过 1500";
}

// ── 落定通知 ──────────────────────────────────────────────────────────────

// 没有未落定的存盘就立刻调用;有就等到都落定,中间那一笔提交不算。
TEST(PlayerStoreClientTest, RunWhenSettledWaitsForEverySave)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    int calls = 0;
    client.RunWhenSettled(kPlayer, [&calls] { ++calls; });
    EXPECT_EQ(1, calls) << "此刻没有未落定的存盘";

    client.Submit(kPlayer, Rows("h1"), {}, nullptr);
    client.Submit(kPlayer, Rows("h2"), {}, nullptr);
    client.RunWhenSettled(kPlayer, [&calls] { ++calls; });
    EXPECT_EQ(1, calls);
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    EXPECT_EQ(1, calls) << "排队的那一笔还没落定";
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    EXPECT_EQ(2, calls);
}

// 被拒也算落定:调用方要的是「可以去看结果了」,不是「提交成功了」。
TEST(PlayerStoreClientTest, RunWhenSettledFiresOnRejection)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    client.Submit(kPlayer, Rows("h1"), {}, nullptr);
    int calls = 0;
    client.RunWhenSettled(kPlayer, [&calls] { ++calls; });
    f.Reply(playerstore::SAVE_PLAYER_TOO_LARGE);
    EXPECT_EQ(1, calls);
}

// 回调里又发了一笔:等着的认领接着等,不和它交错。
TEST(PlayerStoreClientTest, ClaimKeepsWaitingWhenASettledCallbackSavesAgain)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    client.Submit(kPlayer, Rows("h1"), {}, nullptr);
    client.RunWhenSettled(kPlayer, [&client] { client.Submit(kPlayer, Rows("h2"), {}, nullptr); });
    client.RequestClaim(kPlayer);
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    EXPECT_TRUE(f.sentClaims.empty());
    ASSERT_EQ(1u, f.sent.size());
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    EXPECT_EQ(1u, f.sentClaims.size());
}

// ── 复用实体之前的认领(docs/design/player-save-direct-commit.md §9 第 13 条):认领在途时提交的快照压着 ──────

// 压到认领结束,按认领播种的内容比脏、按认领的代次发出。压着的快照不挡认领自己的播种。
TEST(PlayerStoreClientTest, SnapshotSubmittedWhileAClaimIsInFlightWaitsForTheClaim)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 5, Rows("h0")));
    f.claimEpoch = kEpoch + 1;
    client.RequestClaim(kPlayer);
    ASSERT_EQ(1u, f.sentClaims.size());

    int calls = 0;
    EXPECT_EQ(PlayerStoreClient::SubmitResult::kAccepted,
              client.Submit(kPlayer, Rows("h1"), {}, [&calls](const PlayerStoreClient::SaveResult &) { ++calls; }));
    EXPECT_TRUE(f.sent.empty()) << "认领在途:压着不发";
    EXPECT_TRUE(client.HasUnsettled(kPlayer)) << "压着的快照照样算未落定";

    f.ReplyClaimed(1, kEpoch + 1, 5, Rows("h0"));
    ASSERT_EQ(1u, f.claimed.size());
    EXPECT_EQ(playerstore::LOAD_AND_CLAIM_CLAIMED, f.claimed.front().second) << "压着的快照不挡播种";
    ASSERT_EQ(1u, f.sent.size()) << "认领结束后放行";
    EXPECT_EQ(kEpoch + 1, f.sent.front().request.owner_epoch()) << "按认领的代次写";
    EXPECT_EQ("h1", PayloadOf(f.sent.front().request, kCharacter));
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    EXPECT_EQ(1, calls);
}

// 认领被拒:写权已不在本实例,压着的快照作废、不写,回调按「被取代」结清,落定照常通知(调用方据此回收状态)。
TEST(PlayerStoreClientTest, HeldSnapshotIsDroppedWhenTheClaimIsRefused)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 5, Rows("h0")));
    client.RequestClaim(kPlayer);
    std::optional<PlayerStoreClient::SaveResult> outcome;
    client.Submit(kPlayer, Rows("h1"), {}, [&outcome](const PlayerStoreClient::SaveResult &result) { outcome = result; });

    f.ReplyClaim(playerstore::LOAD_AND_CLAIM_STALE_OWNER);

    EXPECT_TRUE(f.sent.empty());
    ASSERT_TRUE(outcome.has_value());
    EXPECT_TRUE(outcome->superseded);
    EXPECT_FALSE(client.HasUnsettled(kPlayer));
    ASSERT_FALSE(f.settled.empty());
    EXPECT_EQ(kPlayer, f.settled.back());
}

// 等认领期间实体被丢弃(别处已有更新的状态):压着的快照作废,认领成功后一笔都不发。
// 留着的话它带的是认领的代次,写权行拦不住,会盖掉认领刚读出来的内容。
TEST(PlayerStoreClientTest, DroppedHeldSnapshotIsNotSentAfterTheClaim)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 5, Rows("h0")));
    f.claimEpoch = kEpoch + 2;
    client.RequestClaim(kPlayer);
    std::optional<PlayerStoreClient::SaveResult> outcome;
    client.Submit(kPlayer, Rows("h1"), {}, [&outcome](const PlayerStoreClient::SaveResult &result) { outcome = result; });

    client.DropSaveHeldForClaim(kPlayer);

    ASSERT_TRUE(outcome.has_value());
    EXPECT_TRUE(outcome->superseded);
    EXPECT_FALSE(client.HasUnsettled(kPlayer));
    EXPECT_TRUE(client.HasPendingClaim(kPlayer)) << "认领不受影响";
    f.ReplyClaimed(1, kEpoch + 2, 9, Rows("elsewhere"));
    ASSERT_EQ(1u, f.claimed.size());
    EXPECT_EQ(playerstore::LOAD_AND_CLAIM_CLAIMED, f.claimed.front().second);
    EXPECT_TRUE(f.sent.empty());
}

// 只管为认领压着的:没有认领在途时,排在在途后面的快照照常发。
TEST(PlayerStoreClientTest, DropSaveHeldForClaimLeavesAQueuedSnapshotAlone)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 5, Rows("h0")));
    client.Submit(kPlayer, Rows("h1"), {}, nullptr);
    client.Submit(kPlayer, Rows("h2"), {}, nullptr);

    client.DropSaveHeldForClaim(kPlayer);

    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_EQ("h2", PayloadOf(f.sent.front().request, kCharacter));
}

// 认领没有结论:压着的快照照常发,代次仍是播种时的,由它的结局核对写权。
TEST(PlayerStoreClientTest, HeldSnapshotIsSentWhenTheClaimEndsWithoutAConclusion)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 5, Rows("h0")));
    f.claimEpoch = kEpoch + 1;
    client.RequestClaim(kPlayer);
    client.Submit(kPlayer, Rows("h1"), {}, nullptr);

    f.clock += std::chrono::seconds(31);
    f.ReplyClaimUnknown();

    ASSERT_EQ(1u, f.claimed.size());
    EXPECT_FALSE(f.claimed.front().second.has_value());
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_EQ(kEpoch, f.sent.front().request.owner_epoch());
    EXPECT_EQ("h1", PayloadOf(f.sent.front().request, kCharacter));
}

// 结论有人等着用(复用实体,Options::claimOutcomeRequired):结果未知不按预算收尾,同一个代次按退避接着认领,
// 压着的快照一直等;有了结论再按认领的代次发。认领也许已经落地,按旧代次发出去会被拒,实体手里的进度就丢了。
TEST(PlayerStoreClientTest, ClaimWhoseOutcomeIsRequiredKeepsRetryingPastTheBudget)
{
    Fixture f;
    f.options.claimOutcomeRequired = [](Guid) { return true; };
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 5, Rows("h0")));
    f.claimEpoch = kEpoch + 1;
    client.RequestClaim(kPlayer);
    client.Submit(kPlayer, Rows("h1"), {}, nullptr);

    f.clock += std::chrono::seconds(31);
    f.ReplyClaimUnknown();

    EXPECT_TRUE(f.claimed.empty()) << "越过预算也不收尾";
    EXPECT_TRUE(client.HasPendingClaim(kPlayer));
    EXPECT_TRUE(f.sent.empty()) << "压着的快照接着等结论";
    ASSERT_EQ(1u, f.timers.size()) << "按退避再试";
    f.FireTimers();
    ASSERT_EQ(1u, f.sentClaims.size());
    EXPECT_EQ(kEpoch + 1, f.sentClaims.front().request.owner_epoch()) << "同一个代次再认领";

    f.ReplyClaimed(1, kEpoch + 1, 5, Rows("h0"));
    ASSERT_EQ(1u, f.claimed.size());
    EXPECT_EQ(playerstore::LOAD_AND_CLAIM_CLAIMED, f.claimed.front().second);
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_EQ(kEpoch + 1, f.sent.front().request.owner_epoch());
    EXPECT_EQ("h1", PayloadOf(f.sent.front().request, kCharacter));
}

// 认领回调里又发起了认领(复用时路由把代次推高了):压着的快照接着等那一次。
TEST(PlayerStoreClientTest, HeldSnapshotWaitsForAClaimStartedFromTheClaimCallback)
{
    Fixture f;
    std::optional<PlayerStoreClient> client;
    int claimCallbacks = 0;
    f.options.onClaimed = [&client, &claimCallbacks](Guid player, const playerstore::LoadAndClaimResponse *)
    {
        if (++claimCallbacks == 1)
        {
            client->RequestClaim(player);
        }
    };
    client.emplace(f.options);
    ASSERT_TRUE(client->Seed(kPlayer, 1, kEpoch, 5, Rows("h0")));
    client->RequestClaim(kPlayer);
    client->Submit(kPlayer, Rows("h1"), {}, nullptr);

    f.ReplyClaimed(1, kEpoch, 5, Rows("h0"));
    EXPECT_TRUE(f.sent.empty());
    ASSERT_EQ(1u, f.sentClaims.size());

    f.ReplyClaimed(1, kEpoch, 5, Rows("h0"));
    EXPECT_EQ(2, claimCallbacks);
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_EQ("h1", PayloadOf(f.sent.front().request, kCharacter));
}

// 回调里回收了状态(被废黜时销毁实体):等着落定的调用方照样要通知。
TEST(PlayerStoreClientTest, RunWhenSettledFiresEvenIfTheCallbackForgotThePlayer)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    client.Submit(kPlayer, Rows("h1"), {}, [&client](const PlayerStoreClient::SaveResult &) { client.Forget(kPlayer); });
    int calls = 0;
    client.RunWhenSettled(kPlayer, [&calls] { ++calls; });
    f.Reply(playerstore::SAVE_PLAYER_STALE_OWNER, kEpoch + 1, 1);
    EXPECT_EQ(1, calls);
    EXPECT_EQ(PlayerStoreClient::SubmitResult::kNotSeeded, client.Submit(kPlayer, Rows("h1"), {}, nullptr));
}

// ── 提交水位(资产流水跟着存盘提交走,TransactionLogSystem 类注释)──────────────────────
namespace
{
    struct WatermarkProbe
    {
        uint64_t mark{0};
        std::vector<std::pair<Guid, uint64_t>> reported;

        void Install(PlayerStoreClient::Options &options)
        {
            options.commitMark = [this] { return mark; };
            options.onCommittedThrough = [this](Guid player, uint64_t commitMark) { reported.emplace_back(player, commitMark); };
        }
    };
}

// 只有确定提交了才报告水位,而且先报告、后回调:回调里可能销毁实体,那之后没放行的流水会被丢掉。
TEST(PlayerStoreClientTest, CommitWatermarkIsReportedOnlyAfterTheCommitAndBeforeTheCallback)
{
    Fixture f;
    WatermarkProbe probe;
    probe.Install(f.options);
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    probe.mark = 5;
    std::size_t reportedAtCallback = 99;
    client.Submit(kPlayer, Rows("h1"), {}, [&](const PlayerStoreClient::SaveResult &) { reportedAtCallback = probe.reported.size(); });
    probe.mark = 6; // 取快照之后才记的流水,这份快照提交了也不能放
    EXPECT_TRUE(probe.reported.empty()) << "发出去不算提交";

    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);

    ASSERT_EQ(1u, probe.reported.size());
    EXPECT_EQ(kPlayer, probe.reported[0].first);
    EXPECT_EQ(5u, probe.reported[0].second);
    EXPECT_EQ(1u, reportedAtCallback);
}

// 被拒、结果未知都不报告:这份快照里的改动不一定在库里。
TEST(PlayerStoreClientTest, RejectedOrUnknownSavesDoNotReportTheWatermark)
{
    Fixture f;
    WatermarkProbe probe;
    probe.Install(f.options);
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    probe.mark = 5;
    client.Submit(kPlayer, Rows("h1"), {}, nullptr);

    f.ReplyUnknown();
    EXPECT_TRUE(probe.reported.empty());
    f.FireTimers();
    ASSERT_EQ(1u, f.sent.size()) << "结果未知按同内容重发";
    f.Reply(playerstore::SAVE_PLAYER_STALE_OWNER, kEpoch + 1, 1);

    EXPECT_TRUE(probe.reported.empty());
}

// 被更新的快照取代的那份不单独报告;取代它的那份提交时水位更大,一并放行。
TEST(PlayerStoreClientTest, SupersededSnapshotsAreReleasedByTheLaterCommit)
{
    Fixture f;
    WatermarkProbe probe;
    probe.Install(f.options);
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    probe.mark = 5;
    client.Submit(kPlayer, Rows("h1"), {}, nullptr);
    probe.mark = 8;
    client.Submit(kPlayer, Rows("h2"), {}, nullptr);
    probe.mark = 9;
    client.Submit(kPlayer, Rows("h3"), {}, nullptr);

    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    ASSERT_EQ(1u, probe.reported.size());
    EXPECT_EQ(5u, probe.reported[0].second);
    ASSERT_EQ(1u, f.sent.size()) << "只发最新的那份";
    EXPECT_EQ("h3", PayloadOf(f.sent.front().request, kCharacter));

    f.Reply(playerstore::SAVE_PLAYER_EQUAL);
    ASSERT_EQ(2u, probe.reported.size()) << "EQUAL 也是提交";
    EXPECT_EQ(9u, probe.reported[1].second);
}

// 和已确认的内容一样、不用写的快照,改动早已在库里:立刻报告,不管是新交的还是排队轮到的。
TEST(PlayerStoreClientTest, SnapshotsWithNothingToWriteReportTheWatermark)
{
    Fixture f;
    WatermarkProbe probe;
    probe.Install(f.options);
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    probe.mark = 3;
    EXPECT_EQ(PlayerStoreClient::SubmitResult::kAlreadyPersisted, client.Submit(kPlayer, Rows("h0"), {}, nullptr));
    ASSERT_EQ(1u, probe.reported.size());
    EXPECT_EQ(3u, probe.reported[0].second);

    probe.mark = 4;
    client.Submit(kPlayer, Rows("h1"), {}, nullptr);
    probe.mark = 7;
    client.Submit(kPlayer, Rows("h1"), {}, nullptr); // 排队,内容和在途那笔一样
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);

    EXPECT_TRUE(f.sent.empty()) << "排队的那份不用写";
    ASSERT_EQ(3u, probe.reported.size());
    EXPECT_EQ(4u, probe.reported[1].second);
    EXPECT_EQ(7u, probe.reported[2].second);
}

// ── 新分行与「只顺带」的行(docs/design/player-save-direct-commit.md §1.1)────────────────────

namespace
{
    constexpr auto kLocation = static_cast<std::size_t>(playerstore::PLAYER_STORE_KIND_LOCATION);

    player_store_rows::KindBytes WithLocation(player_store_rows::KindBytes rows, const std::string &location)
    {
        rows[kLocation] = location;
        return rows;
    }
}

// 写权行和退役号不是数据行;每行数据都声明了存盘方式,只有位置只顺带。
TEST(PlayerStoreProjectionTest, EveryDataKindDeclaresASavePolicy)
{
    EXPECT_FALSE(player_store_rows::IsDataKind(0)) << "写权行";
    EXPECT_FALSE(player_store_rows::IsDataKind(1)) << "退役的 HOT";
    EXPECT_FALSE(player_store_rows::IsDataKind(2)) << "退役的 ASSET";
    EXPECT_FALSE(player_store_rows::IsDataKind(5)) << "退役的 LEGACY1(player_database_1)";
    EXPECT_FALSE(player_store_rows::IsDataKind(player_store_rows::kKindCount));
    for (const auto kind : {playerstore::PLAYER_STORE_KIND_GROWTH, playerstore::PLAYER_STORE_KIND_PROFILE,
                            playerstore::PLAYER_STORE_KIND_CHARACTER,
                            playerstore::PLAYER_STORE_KIND_WALLET, playerstore::PLAYER_STORE_KIND_BAG})
    {
        const auto index = static_cast<std::size_t>(kind);
        EXPECT_TRUE(player_store_rows::IsDataKind(index)) << index;
        EXPECT_EQ(PERSIST_ROW_SAVE_PERIODIC, player_store_rows::RowSavePolicy(index)) << index;
    }
    EXPECT_TRUE(player_store_rows::IsDataKind(kLocation));
    EXPECT_EQ(PERSIST_ROW_SAVE_PIGGYBACK, player_store_rows::RowSavePolicy(kLocation));
}

// 只改位置时只有位置那一行有内容;位置那一行里只有 transform,资产、账本不会被推迟。
TEST(PlayerStoreProjectionTest, LocationRowHoldsOnlyTheTransform)
{
    player_database db;
    db.mutable_transform()->mutable_location()->set_x(1.5);
    player_store_rows::KindBytes bytes;
    std::string error;
    ASSERT_TRUE(player_store_rows::ProjectPlayer(db, bytes, error)) << error;
    for (std::size_t kind = 1; kind < player_store_rows::kKindCount; ++kind)
    {
        if (kind == kLocation)
        {
            continue;
        }
        EXPECT_TRUE(bytes[kind].empty()) << "kind " << kind << " 不该有内容";
    }
    player_database location;
    ASSERT_TRUE(location.ParseFromString(bytes[kLocation]));
    EXPECT_DOUBLE_EQ(1.5, location.transform().location().x());
    std::vector<const google::protobuf::FieldDescriptor *> present;
    location.GetReflection()->ListFields(location, &present);
    ASSERT_EQ(1u, present.size());
    EXPECT_EQ("transform", std::string(present.front()->name()));
}

// 旧布局写的行(HOT=1、ASSET=2、LEGACY1=5)按现在的分行解读会丢字段,整份拒绝。
TEST(PlayerStoreProjectionTest, RetiredKindIsRejected)
{
    for (const int retired : {1, 2, 5})
    {
        google::protobuf::RepeatedPtrField<playerstore::PlayerStoreRow> rows;
        auto *row = rows.Add();
        row->set_kind(static_cast<playerstore::PlayerStoreKind>(retired));
        row->set_payload(SamplePlayer().SerializeAsString());
        player_database restored;
        std::string error;
        EXPECT_FALSE(player_store_rows::AssemblePlayer(rows, restored, error)) << retired;
        EXPECT_FALSE(error.empty());
    }
}

TEST(PlayerStoreClientTest, ClaimWithRetiredKindHasNoConclusion)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    client.RequestClaim(kPlayer);
    playerstore::LoadAndClaimResponse response;
    response.set_result(playerstore::LOAD_AND_CLAIM_CLAIMED);
    response.set_storage_id(1);
    response.set_owner_epoch(kEpoch);
    response.add_rows()->set_kind(static_cast<playerstore::PlayerStoreKind>(1));
    f.ReplyClaimWith(response);
    ASSERT_EQ(1u, f.claimed.size());
    EXPECT_FALSE(f.claimed.front().second.has_value()) << "退役行不播种";
    EXPECT_EQ(PlayerStoreClient::SubmitResult::kNotSeeded, client.Submit(kPlayer, Rows("h0"), {}, nullptr));
}

// ── 新旧版本混跑:行里本二进制不认识的内容(混版本设计 §4.2)──────────────────────────────
namespace
{
    // 假的 Options::carriedBytes:'#' 起到行尾算本二进制不认识的内容。这里的行不是真的 protobuf,
    // 真实的取法(player_store_rows::CarriedTopLevelBytes)在上面的投影用例里测。
    bool FakeCarriedBytes(const std::string &payload, std::string &carried)
    {
        if (payload == "corrupt")
        {
            return false;
        }
        const auto mark = payload.find('#');
        carried = mark == std::string::npos ? std::string() : payload.substr(mark);
        return true;
    }
}

// 更新版本在 kCharacter 行里写了本二进制不认识的内容("#new")。投影结果只有认识的部分,状态机接上带回的内容
// 再比脏、再发送:没改就不写;改了认识的部分,写回去的行里它还在;提交之后照样如此。
TEST(PlayerStoreClientTest, CarriedBytesOfARowAreWrittenBackWithEveryWriteOfThatRow)
{
    Fixture f;
    f.options.carriedBytes = FakeCarriedBytes;
    PlayerStoreClient client(f.options);
    client.RequestClaim(kPlayer);
    f.ReplyClaimed(1, kEpoch, 55, Rows("h0#new", "a0"));
    ASSERT_EQ(1u, f.claimed.size());
    EXPECT_EQ(playerstore::LOAD_AND_CLAIM_CLAIMED, f.claimed.front().second);

    EXPECT_EQ(PlayerStoreClient::SubmitResult::kAlreadyPersisted, client.Submit(kPlayer, Rows("h0", "a0"), {}, nullptr));
    ASSERT_EQ(PlayerStoreClient::SubmitResult::kAccepted, client.Submit(kPlayer, Rows("h1", "a1"), {}, nullptr));
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_EQ("h1#new", PayloadOf(f.sent.front().request, kCharacter));
    EXPECT_EQ("a1", PayloadOf(f.sent.front().request, kWallet)) << "没有带回内容的行照旧";
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);

    EXPECT_EQ(PlayerStoreClient::SubmitResult::kAlreadyPersisted, client.Submit(kPlayer, Rows("h1", "a1"), {}, nullptr));
    ASSERT_EQ(PlayerStoreClient::SubmitResult::kAccepted, client.Submit(kPlayer, Rows("h2", "a1"), {}, nullptr));
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_EQ("h2#new", PayloadOf(f.sent.front().request, kCharacter));
    EXPECT_EQ("<absent>", PayloadOf(f.sent.front().request, kWallet));
}

// 在途时排队的快照也带着:排队的是接好之后的整行,轮到它时不会少掉带回的内容,也不会接两遍。
TEST(PlayerStoreClientTest, QueuedSnapshotKeepsItsCarriedBytes)
{
    Fixture f;
    f.options.carriedBytes = FakeCarriedBytes;
    PlayerStoreClient client(f.options);
    client.RequestClaim(kPlayer);
    f.ReplyClaimed(1, kEpoch, 55, Rows("h0#new", "a0"));

    ASSERT_EQ(PlayerStoreClient::SubmitResult::kAccepted, client.Submit(kPlayer, Rows("h1", "a0"), {}, nullptr));
    ASSERT_EQ(PlayerStoreClient::SubmitResult::kAccepted, client.Submit(kPlayer, Rows("h2", "a0"), {}, nullptr));
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_EQ("h1#new", PayloadOf(f.sent.front().request, kCharacter));
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_EQ("h2#new", PayloadOf(f.sent.front().request, kCharacter));
}

// 只顺带的行也一样:带回的内容不算变化,定时存盘照常推迟;真要写位置时带回的内容跟着写。
TEST(PlayerStoreClientTest, PeriodicDeferComparesRowsWithTheirCarriedBytes)
{
    Fixture f;
    f.options.carriedBytes = FakeCarriedBytes;
    PlayerStoreClient client(f.options);
    client.RequestClaim(kPlayer);
    f.ReplyClaimed(1, kEpoch, 55, WithLocation(Rows("h0#new"), "l0#loc"));

    EXPECT_FALSE(client.DeferPeriodicSave(kPlayer, WithLocation(Rows("h0"), "l0"))) << "没有任何变化,交给 Submit 判已落盘";
    EXPECT_EQ(PlayerStoreClient::SubmitResult::kAlreadyPersisted, client.Submit(kPlayer, WithLocation(Rows("h0"), "l0"), {}, nullptr));
    EXPECT_TRUE(client.DeferPeriodicSave(kPlayer, WithLocation(Rows("h0"), "l1"))) << "只有位置变了";

    const auto rows = WithLocation(Rows("h1"), "l1");
    EXPECT_FALSE(client.DeferPeriodicSave(kPlayer, rows)) << "别的行也变了";
    ASSERT_EQ(PlayerStoreClient::SubmitResult::kAccepted, client.Submit(kPlayer, rows, {}, nullptr));
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_EQ("h1#new", PayloadOf(f.sent.front().request, kCharacter));
    EXPECT_EQ("l1#loc", PayloadOf(f.sent.front().request, kLocation));
}

// 更新版本才有的行:不播种也不拒绝。本二进制不会写它,库里那一行原样留着。
TEST(PlayerStoreClientTest, ClaimLeavesRowsOfNewerKindsUntouched)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    client.RequestClaim(kPlayer);
    playerstore::LoadAndClaimResponse response;
    response.set_result(playerstore::LOAD_AND_CLAIM_CLAIMED);
    response.set_storage_id(1);
    response.set_owner_epoch(kEpoch);
    auto *known = response.add_rows();
    known->set_kind(playerstore::PLAYER_STORE_KIND_CHARACTER);
    known->set_payload("h0");
    auto *newer = response.add_rows();
    newer->set_kind(static_cast<playerstore::PlayerStoreKind>(99));
    newer->set_payload("from-a-newer-version");
    f.ReplyClaimWith(response);
    ASSERT_EQ(1u, f.claimed.size());
    EXPECT_EQ(playerstore::LOAD_AND_CLAIM_CLAIMED, f.claimed.front().second);

    player_store_rows::KindBytes rows;
    rows[kCharacter] = "h0";
    EXPECT_EQ(PlayerStoreClient::SubmitResult::kAlreadyPersisted, client.Submit(kPlayer, rows, {}, nullptr));
    rows[kCharacter] = "h1";
    ASSERT_EQ(PlayerStoreClient::SubmitResult::kAccepted, client.Submit(kPlayer, rows, {}, nullptr));
    ASSERT_EQ(1u, f.sent.size());
    ASSERT_EQ(1, f.sent.front().request.rows_size()) << "只写自己认识的行";
    EXPECT_EQ("h1", PayloadOf(f.sent.front().request, kCharacter));
}

// 行解析不了:取不出要带回的内容就不能播种,否则第一次重写这一行可能把它们抹掉。
TEST(PlayerStoreClientTest, ClaimWithAnUnreadableRowHasNoConclusion)
{
    Fixture f;
    f.options.carriedBytes = FakeCarriedBytes;
    PlayerStoreClient client(f.options);
    client.RequestClaim(kPlayer);
    f.ReplyClaimed(1, kEpoch, 55, Rows("corrupt"));
    ASSERT_EQ(1u, f.claimed.size());
    EXPECT_FALSE(f.claimed.front().second.has_value());
    EXPECT_EQ(PlayerStoreClient::SubmitResult::kNotSeeded, client.Submit(kPlayer, Rows("h0"), {}, nullptr));
}

// 重新认领以新回包为准:上一次带回的内容不留到这一次。
TEST(PlayerStoreClientTest, ReclaimReplacesCarriedBytes)
{
    Fixture f;
    f.options.carriedBytes = FakeCarriedBytes;
    PlayerStoreClient client(f.options);
    client.RequestClaim(kPlayer);
    f.ReplyClaimed(1, kEpoch, 55, Rows("h0#new", "a0"));
    client.RequestClaim(kPlayer);
    f.ReplyClaimed(1, kEpoch, 56, Rows("h0", "a0"));
    ASSERT_EQ(2u, f.claimed.size());

    EXPECT_EQ(PlayerStoreClient::SubmitResult::kAlreadyPersisted, client.Submit(kPlayer, Rows("h0", "a0"), {}, nullptr));
    ASSERT_EQ(PlayerStoreClient::SubmitResult::kAccepted, client.Submit(kPlayer, Rows("h1", "a0"), {}, nullptr));
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_EQ("h1", PayloadOf(f.sent.front().request, kCharacter));
}

// 定时存盘只遇到位置变化:不发、不取号、不进状态机。
TEST(PlayerStoreClientTest, PeriodicSaveDefersWhenOnlyLocationChanged)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, WithLocation(Rows("h0"), "l0")));
    EXPECT_TRUE(client.DeferPeriodicSave(kPlayer, WithLocation(Rows("h0"), "l1")));
    EXPECT_TRUE(f.sent.empty());
    EXPECT_EQ(1000u, f.nextSeq) << "推迟不取序号";
    EXPECT_FALSE(client.HasUnsettled(kPlayer)) << "推迟的快照不进状态机";
}

// 有别的行要写时位置顺带写出去。
TEST(PlayerStoreClientTest, LocationRidesAlongWithOtherRows)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, WithLocation(Rows("h0"), "l0")));
    const auto rows = WithLocation(Rows("h1"), "l1");
    EXPECT_FALSE(client.DeferPeriodicSave(kPlayer, rows));
    ASSERT_EQ(PlayerStoreClient::SubmitResult::kAccepted, client.Submit(kPlayer, rows, {}, nullptr));
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_EQ("h1", PayloadOf(f.sent.front().request, kCharacter));
    EXPECT_EQ("l1", PayloadOf(f.sent.front().request, kLocation));
}

// 没有任何变化不归推迟管,照旧由 Submit 判已落盘。
TEST(PlayerStoreClientTest, UnchangedSnapshotIsNotDeferred)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    const auto rows = WithLocation(Rows("h0"), "l0");
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, rows));
    EXPECT_FALSE(client.DeferPeriodicSave(kPlayer, rows));
    EXPECT_EQ(PlayerStoreClient::SubmitResult::kAlreadyPersisted, client.Submit(kPlayer, rows, {}, nullptr));
}

// 从第一次推迟算,到兜底间隔就照常写;写出去之后重新计时。
TEST(PlayerStoreClientTest, DeferredLocationIsWrittenAtTheFallback)
{
    Fixture f;
    f.options.piggybackFallbackSec = 300;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, WithLocation(Rows("h0"), "l0")));
    EXPECT_TRUE(client.DeferPeriodicSave(kPlayer, WithLocation(Rows("h0"), "l1")));
    f.clock += std::chrono::seconds(299);
    EXPECT_TRUE(client.DeferPeriodicSave(kPlayer, WithLocation(Rows("h0"), "l2")));
    f.clock += std::chrono::seconds(1);
    const auto rows = WithLocation(Rows("h0"), "l3");
    EXPECT_FALSE(client.DeferPeriodicSave(kPlayer, rows)) << "到兜底间隔";
    ASSERT_EQ(PlayerStoreClient::SubmitResult::kAccepted, client.Submit(kPlayer, rows, {}, nullptr));
    ASSERT_EQ(1u, f.sent.size());
    ASSERT_EQ(1, f.sent.front().request.rows_size());
    EXPECT_EQ("l3", PayloadOf(f.sent.front().request, kLocation));
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);

    f.clock += std::chrono::seconds(1);
    EXPECT_TRUE(client.DeferPeriodicSave(kPlayer, WithLocation(Rows("h0"), "l4"))) << "写出去之后重新计时";
}

// 别的入口(资产、关键进度)写出了位置:推迟从下一次重新计时,不按最早那次判超时。
TEST(PlayerStoreClientTest, DeferralRestartsWhenAnotherSaveWritesLocation)
{
    Fixture f;
    f.options.piggybackFallbackSec = 300;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, WithLocation(Rows("h0"), "l0")));
    EXPECT_TRUE(client.DeferPeriodicSave(kPlayer, WithLocation(Rows("h0"), "l1")));
    f.clock += std::chrono::seconds(200);
    ASSERT_EQ(PlayerStoreClient::SubmitResult::kAccepted, client.Submit(kPlayer, WithLocation(Rows("h1"), "l2"), {}, nullptr));
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    f.clock += std::chrono::seconds(200);
    EXPECT_TRUE(client.DeferPeriodicSave(kPlayer, WithLocation(Rows("h1"), "l3")));
}

// 有在途时不推迟,照常并进排队。
TEST(PlayerStoreClientTest, NoDeferralWhileASaveIsInFlight)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, WithLocation(Rows("h0"), "l0")));
    ASSERT_EQ(PlayerStoreClient::SubmitResult::kAccepted, client.Submit(kPlayer, WithLocation(Rows("h1"), "l0"), {}, nullptr));
    EXPECT_FALSE(client.DeferPeriodicSave(kPlayer, WithLocation(Rows("h1"), "l1")));
}

// 位置那一行结果未决(库里是哪一份不知道):不拖,照常写。
TEST(PlayerStoreClientTest, UncertainLocationIsNotDeferred)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, WithLocation(Rows("h0"), "l0")));
    client.Submit(kPlayer, WithLocation(Rows("h0"), "l1"), {}, nullptr);
    f.ReplyUnknown();
    f.FireTimers();
    f.Reply(playerstore::SAVE_PLAYER_STALE_OWNER, 200, 55);
    ASSERT_FALSE(client.HasUnsettled(kPlayer));
    EXPECT_FALSE(client.DeferPeriodicSave(kPlayer, WithLocation(Rows("h0"), "l2")));
}

// 兜底间隔配 0:不推迟,定时存盘遇到位置变化也写(压测对照)。
TEST(PlayerStoreClientTest, ZeroFallbackNeverDefers)
{
    Fixture f;
    f.options.piggybackFallbackSec = 0;
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, WithLocation(Rows("h0"), "l0")));
    EXPECT_FALSE(client.DeferPeriodicSave(kPlayer, WithLocation(Rows("h0"), "l1")));
}

// ── 审计发件箱(docs/design/player-audit-outbox.md §5.2)──────────────────────────────────
namespace
{
    // 假的审计队列,语义与 AuditOutbox 相同:按水位排队,按快照水位全部交出,放行时删掉水位不大于它的。
    struct AuditProbe
    {
        uint64_t mark{0};
        std::vector<std::pair<uint64_t, uint64_t>> queued; // (水位, tx_id)
        std::vector<uint64_t> acked;

        void Record(uint64_t txId) { queued.emplace_back(++mark, txId); }

        void Install(PlayerStoreClient::Options &options)
        {
            options.commitMark = [this] { return mark; };
            options.auditDue = [this](Guid, uint64_t commitMark) { return !queued.empty() && queued.front().first <= commitMark; };
            options.attachAudit = [this](Guid, uint64_t commitMark, playerstore::SavePlayerRequest &request)
            {
                for (const auto &[recordMark, txId] : queued)
                {
                    if (recordMark > commitMark)
                    {
                        break;
                    }
                    request.add_transaction_logs()->set_tx_id(txId);
                }
            };
            options.onCommittedThrough = [this](Guid, uint64_t commitMark)
            {
                acked.push_back(commitMark);
                while (!queued.empty() && queued.front().first <= commitMark)
                {
                    queued.erase(queued.begin());
                }
            };
        }
    };

    std::vector<uint64_t> TxIdsOf(const playerstore::SavePlayerRequest &request)
    {
        std::vector<uint64_t> ids;
        for (const auto &entry : request.transaction_logs())
        {
            ids.push_back(entry.tx_id());
        }
        return ids;
    }

    // 认识审计字段的 go/db 的回包:COMMITTED / EQUAL 时 audit_outbox_written 为真。传 false 模拟旧 go/db。
    void ReplyWithAudit(Fixture &f, playerstore::SavePlayerResult result, bool auditWritten)
    {
        ASSERT_FALSE(f.sent.empty());
        Fixture::Sent front = std::move(f.sent.front());
        f.sent.pop_front();
        playerstore::SavePlayerResponse response;
        response.set_result(result);
        response.set_audit_outbox_written(auditWritten);
        front.done(true, &response);
    }
}

// 有到期的审计记录:没有脏行也写一笔(净变化为零的改动同样有流水要交),提交并确认写了发件箱才放行。
TEST(PlayerStoreClientTest, DueAuditForcesAWriteAndIsReleasedAfterTheOutboxWrite)
{
    Fixture f;
    AuditProbe audit;
    audit.Install(f.options);
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    audit.Record(1);

    ASSERT_EQ(PlayerStoreClient::SubmitResult::kAccepted, client.Submit(kPlayer, Rows("h0"), {}, nullptr));
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_EQ(0, f.sent.front().request.rows_size()) << "行没变,只带审计记录";
    EXPECT_EQ(TxIdsOf(f.sent.front().request), (std::vector<uint64_t>{1}));
    EXPECT_TRUE(audit.acked.empty()) << "发出去不算提交";

    ReplyWithAudit(f, playerstore::SAVE_PLAYER_COMMITTED, true);
    EXPECT_EQ(audit.acked, (std::vector<uint64_t>{1}));
    EXPECT_TRUE(audit.queued.empty());
    EXPECT_EQ(PlayerStoreClient::SubmitResult::kAlreadyPersisted, client.Submit(kPlayer, Rows("h0"), {}, nullptr))
        << "交完了、行也没变,不再写";
}

// 取快照之后才记的不在这份快照里:留给下一笔。
TEST(PlayerStoreClientTest, AuditRecordedAfterTheSnapshotWaitsForTheNextSave)
{
    Fixture f;
    AuditProbe audit;
    audit.Install(f.options);
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    audit.Record(1);
    client.Submit(kPlayer, Rows("h1"), {}, nullptr);
    audit.Record(2);

    ASSERT_EQ(1u, f.sent.size());
    EXPECT_EQ(TxIdsOf(f.sent.front().request), (std::vector<uint64_t>{1}));
    ReplyWithAudit(f, playerstore::SAVE_PLAYER_COMMITTED, true);
    ASSERT_EQ(1u, audit.queued.size());
    EXPECT_EQ(2u, audit.queued.front().second);

    ASSERT_EQ(PlayerStoreClient::SubmitResult::kAccepted, client.Submit(kPlayer, Rows("h1"), {}, nullptr));
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_EQ(TxIdsOf(f.sent.front().request), (std::vector<uint64_t>{2}));
}

// 结果未知按同内容重发:审计记录和行一样,不重新组装;之后记的不混进来。
TEST(PlayerStoreClientTest, UnknownOutcomeResendsTheSameAuditRecords)
{
    Fixture f;
    AuditProbe audit;
    audit.Install(f.options);
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    audit.Record(1);
    client.Submit(kPlayer, Rows("h1"), {}, nullptr);
    const std::string original = f.sent.front().request.SerializeAsString();
    audit.Record(2);

    f.ReplyUnknown();
    f.FireTimers();
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_EQ(original, f.sent.front().request.SerializeAsString());

    // 之前那次其实提交了:EQUAL 也是提交,确认写了发件箱就放行这份快照的水位。
    ReplyWithAudit(f, playerstore::SAVE_PLAYER_EQUAL, true);
    EXPECT_EQ(audit.acked, (std::vector<uint64_t>{1}));
    ASSERT_EQ(1u, audit.queued.size());
    EXPECT_EQ(2u, audit.queued.front().second);
}

// 旧 go/db 不认识审计字段:存档提交了,审计没写。行照常确认,审计记录不放行,下一笔再交。
TEST(PlayerStoreClientTest, AuditIsKeptWhenTheStoreDidNotWriteTheOutbox)
{
    Fixture f;
    AuditProbe audit;
    audit.Install(f.options);
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    audit.Record(1);
    PlayerStoreClient::SaveStatus status{PlayerStoreClient::SaveStatus::kRejected};
    client.Submit(kPlayer, Rows("h1"), {}, [&status](const PlayerStoreClient::SaveResult &result) { status = result.status; });
    const uint64_t tooOldBefore = audit_outbox_stats::ReadStoreTooOld();

    ReplyWithAudit(f, playerstore::SAVE_PLAYER_COMMITTED, false);
    EXPECT_EQ(PlayerStoreClient::SaveStatus::kCommitted, status) << "存档本身提交了";
    EXPECT_TRUE(audit.acked.empty());
    EXPECT_EQ(1u, audit.queued.size());
    EXPECT_EQ(1u, audit_outbox_stats::ReadStoreTooOld() - tooOldBefore) << "每一笔都计数,告警 SceneAuditStoreTooOld 读它";

    ASSERT_EQ(PlayerStoreClient::SubmitResult::kAccepted, client.Submit(kPlayer, Rows("h1"), {}, nullptr)) << "行已确认,只为审计再写一笔";
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_EQ(0, f.sent.front().request.rows_size());
    EXPECT_EQ(TxIdsOf(f.sent.front().request), (std::vector<uint64_t>{1}));
}

// 没带审计记录的一笔不看 audit_outbox_written:旧回包照常放行水位(只有行,没有可丢的审计)。
TEST(PlayerStoreClientTest, SavesWithoutAuditIgnoreTheOutboxFlag)
{
    Fixture f;
    AuditProbe audit;
    audit.Install(f.options);
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    client.Submit(kPlayer, Rows("h1"), {}, nullptr);
    EXPECT_TRUE(TxIdsOf(f.sent.front().request).empty());

    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    EXPECT_EQ(1u, audit.acked.size());
}

// 被拒的那一笔不放行,审计记录随下一笔再交。
TEST(PlayerStoreClientTest, RejectedSaveKeepsAuditForTheNextSave)
{
    Fixture f;
    AuditProbe audit;
    audit.Install(f.options);
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    audit.Record(1);
    client.Submit(kPlayer, Rows("h1"), {}, nullptr);

    f.Reply(playerstore::SAVE_PLAYER_TOO_LARGE);
    EXPECT_TRUE(audit.acked.empty());
    ASSERT_FALSE(client.HasUnsettled(kPlayer));

    ASSERT_EQ(PlayerStoreClient::SubmitResult::kAccepted, client.Submit(kPlayer, Rows("h1"), {}, nullptr));
    EXPECT_EQ(TxIdsOf(f.sent.front().request), (std::vector<uint64_t>{1}));
}

// 有到期的审计记录时定时存盘不推迟,哪怕只有位置变了。
TEST(PlayerStoreClientTest, PeriodicSaveIsNotDeferredWhileAuditIsDue)
{
    Fixture f;
    AuditProbe audit;
    audit.Install(f.options);
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, WithLocation(Rows("h0"), "l0")));
    EXPECT_TRUE(client.DeferPeriodicSave(kPlayer, WithLocation(Rows("h0"), "l1"))) << "对照:没有审计记录时照常推迟";

    audit.Record(1);
    EXPECT_FALSE(client.DeferPeriodicSave(kPlayer, WithLocation(Rows("h0"), "l2")));
}


// 到期的审计记录一笔全部带上,和行、调用方要的 release 在同一笔里提交,回调只有一次(设计 §5.2)。
// 不分笔:分笔时前一笔的改动已经提交、剩下的记录还在内存里,这一两拍里 scene 崩溃,已提交改动的流水就丢了。
TEST(PlayerStoreClientTest, AllDueAuditGoesWithTheRowsAndReleaseInOneSave)
{
    Fixture f;
    AuditProbe audit;
    audit.Install(f.options);
    PlayerStoreClient client(f.options);
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    for (uint64_t txId = 1; txId <= 5; ++txId)
    {
        audit.Record(txId);
    }
    std::vector<PlayerStoreClient::SaveResult> results;
    ASSERT_EQ(PlayerStoreClient::SubmitResult::kAccepted,
              client.Submit(kPlayer, Rows("h1"), Released(), [&results](const PlayerStoreClient::SaveResult &result) { results.push_back(result); }));

    ASSERT_EQ(1u, f.sent.size());
    EXPECT_EQ("h1", PayloadOf(f.sent.front().request, kCharacter));
    EXPECT_EQ(TxIdsOf(f.sent.front().request), (std::vector<uint64_t>{1, 2, 3, 4, 5}));
    EXPECT_TRUE(f.sent.front().request.release());
    const uint64_t seq = f.sent.front().request.save_seq();
    ReplyWithAudit(f, playerstore::SAVE_PLAYER_COMMITTED, true);

    ASSERT_EQ(1u, results.size());
    EXPECT_EQ(PlayerStoreClient::SaveStatus::kCommitted, results[0].status);
    EXPECT_EQ(seq, results[0].saveSeq);
    EXPECT_EQ(audit.acked, (std::vector<uint64_t>{5})) << "按这份快照的水位放行";
    EXPECT_TRUE(audit.queued.empty());
    EXPECT_TRUE(f.sent.empty()) << "没有续笔";
    EXPECT_FALSE(client.HasUnsettled(kPlayer));
    ASSERT_EQ(1u, f.settled.size());
}

// 缺省的请求上限装得下一名玩家排满的审计记录:不然排满之后每一笔都按 TOO_LARGE 被本地拒掉,存档也跟着存不进去。
// 行预算由 go/db 启动时连同它一起核(playerstore.checkAuditBudget)。
TEST(PlayerStoreClientTest, DefaultRequestLimitHoldsAFullAuditQueue)
{
    const PlayerStoreClient::Options defaults{};
    EXPECT_GT(defaults.maxRequestBytes, AuditOutbox::kMaxBytesPerPlayer);
    EXPECT_LT(defaults.maxRequestBytes, player_store_path::kMaxSaveRequestBytes) << "要给签名留余量";
}

// ── 载入放弃后的释放(规格 §5.4、§9 第 8 条第一款)─────────────────────────────────

// 认领成功、这次载入却放弃了:发一笔只带 release 的请求,没有数据行,落点和代次用认领带回的。结果未知按同一个请求重试,
// 在途期间算未落定(新的认领等它),落定后通知 onSettled(生产接线由它回收状态)。确认提交之后不再发第二笔。
TEST(PlayerStoreClientTest, UnusedClaimIsReleasedWithoutDataRows)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    client.RequestClaim(kPlayer);
    f.ReplyClaimed(9, kEpoch, 55, Rows("h0", "a0"));
    ASSERT_EQ(1u, f.claimed.size());

    ASSERT_TRUE(client.ReleaseUnusedClaim(kPlayer, 3));
    ASSERT_EQ(1u, f.sent.size());
    const playerstore::SavePlayerRequest original = f.sent.front().request;
    EXPECT_TRUE(original.release());
    EXPECT_EQ(0, original.rows_size()) << "库里的行就是认领时读到的,不重写";
    EXPECT_EQ(9u, original.storage_id());
    EXPECT_EQ(kEpoch, original.owner_epoch());
    EXPECT_EQ(3u, original.schema_gen());
    EXPECT_EQ(1001u, original.save_seq());
    EXPECT_TRUE(client.HasUnsettled(kPlayer));
    EXPECT_TRUE(client.MayBeMarkedReleased(kPlayer));

    client.RequestClaim(kPlayer);
    EXPECT_TRUE(f.sentClaims.empty()) << "释放在途时新的认领要等:它提交时会把 released 置 1";

    f.ReplyUnknown();
    f.FireTimers();
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_EQ(original.SerializeAsString(), f.sent.front().request.SerializeAsString()) << "重试不换序号";
    EXPECT_TRUE(f.settled.empty());

    f.Reply(playerstore::SAVE_PLAYER_COMMITTED, kEpoch, 1001);
    EXPECT_FALSE(client.HasUnsettled(kPlayer));
    EXPECT_EQ((std::vector<Guid>{kPlayer}), f.settled);
    EXPECT_TRUE(client.MayBeMarkedReleased(kPlayer));
    EXPECT_FALSE(client.ReleaseUnusedClaim(kPlayer, 3)) << "上一笔确认提交的就是释放";
    EXPECT_TRUE(f.sent.empty());
    EXPECT_EQ(1u, f.sentClaims.size()) << "落定之后,等着的认领接着发";
}

// 不发的情况都返回 false,调用方照旧 Forget:没有状态(没认领成功过)、有未落定的存盘(落定后由 onSettled 回收)、
// 上一笔确认提交的就是释放、持久任务已停收。
TEST(PlayerStoreClientTest, UnusedClaimIsNotReleasedWhenThereIsNothingToRelease)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    EXPECT_FALSE(client.ReleaseUnusedClaim(kPlayer, 3)) << "没有状态";
    EXPECT_TRUE(f.sent.empty());

    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    client.Submit(kPlayer, Rows("h1"), {}, nullptr);
    EXPECT_FALSE(client.ReleaseUnusedClaim(kPlayer, 3)) << "有未落定的存盘";
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_FALSE(f.sent.front().request.release()) << "在途的仍是那笔存盘";
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);

    client.Submit(kPlayer, Rows("h1"), Released(), nullptr);
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    EXPECT_FALSE(client.ReleaseUnusedClaim(kPlayer, 3)) << "上一笔确认提交的就是释放";
    EXPECT_TRUE(f.sent.empty());

    const Guid other = kPlayer + 1;
    ASSERT_TRUE(client.Seed(other, 1, kEpoch, 0, Rows("h0")));
    f.tasks.StopAll();
    EXPECT_FALSE(client.ReleaseUnusedClaim(other, 3)) << "持久任务已停收";
    EXPECT_TRUE(f.sent.empty());
}

// 没有实体时进程发号器可能没见过认领带回的序号(别的节点墙钟快,或者那名玩家挂着超界的个人下限):序号不低于库里
// 已确认的序号 + 1。不然 go/db 判 OLDER_SEQ,恰好相等还会判 EQUAL、当成释放了而实际没写。有状态的存盘同一把尺子。
TEST(PlayerStoreClientTest, SaveSeqStaysAboveTheCommittedSeqWhenTheGeneratorLags)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    client.RequestClaim(kPlayer);
    f.ReplyClaimed(1, kEpoch, 5000, Rows("h0"));
    ASSERT_TRUE(client.ReleaseUnusedClaim(kPlayer, 3));
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_EQ(5001u, f.sent.front().request.save_seq()) << "发号器给的是 1001";
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED, kEpoch, 5001);

    const Guid other = kPlayer + 1;
    ASSERT_TRUE(client.Seed(other, 1, kEpoch, 7000, Rows("h0")));
    client.Submit(other, Rows("h1"), {}, nullptr);
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_EQ(7001u, f.sent.front().request.save_seq());
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED, kEpoch, 7001);
    client.Submit(other, Rows("h2"), {}, nullptr);
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_EQ(7002u, f.sent.front().request.save_seq()) << "下一笔接着往上";
}

// ── 认领带去的代次被拒、路由已经给了更新的代次(规格 §9 第 9 条第二款)────────────────────

// 认领在途时待入场条目被新路由覆盖:旧代次被拒(库里已越过它,或者同代次归了别人)不报结论,立刻用新代次再认领一次。
TEST(PlayerStoreClientTest, RefusedClaimIsRetriedAtOnceWithTheNewerRoutedEpoch)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    client.RequestClaim(kPlayer);
    ASSERT_EQ(1u, f.sentClaims.size());

    f.claimEpoch = kEpoch + 5;
    playerstore::LoadAndClaimResponse refused;
    refused.set_result(playerstore::LOAD_AND_CLAIM_STALE_OWNER);
    refused.set_owner_epoch(kEpoch + 3);
    refused.set_save_seq(40);
    f.ReplyClaimWith(refused);
    EXPECT_TRUE(f.claimed.empty()) << "不报结论";
    EXPECT_TRUE(client.HasPendingClaim(kPlayer));
    ASSERT_EQ(1u, f.sentClaims.size());
    EXPECT_EQ(kEpoch + 5, f.sentClaims.front().request.owner_epoch());
    EXPECT_TRUE(f.timers.empty()) << "不退避";

    f.claimEpoch = kEpoch + 6;
    f.ReplyClaim(playerstore::LOAD_AND_CLAIM_NOT_HOLDER);
    EXPECT_TRUE(f.claimed.empty());
    ASSERT_EQ(1u, f.sentClaims.size());
    EXPECT_EQ(kEpoch + 6, f.sentClaims.front().request.owner_epoch()) << "同代次归了别人,同样换新代次";

    f.ReplyClaimed(1, kEpoch + 6, 41, Rows("h0"));
    ASSERT_EQ(1u, f.claimed.size());
    EXPECT_EQ(playerstore::LOAD_AND_CLAIM_CLAIMED, f.claimed.front().second);
    EXPECT_FALSE(client.HasPendingClaim(kPlayer));
}

// 路由没给更新的代次(没变、载入已放弃),或者拒绝与代次无关:照常报被拒,不再认领。
TEST(PlayerStoreClientTest, RefusedClaimWithoutANewerRoutedEpochIsReported)
{
    {
        Fixture f;
        PlayerStoreClient client(f.options);
        client.RequestClaim(kPlayer);
        f.ReplyClaim(playerstore::LOAD_AND_CLAIM_STALE_OWNER);
        ASSERT_EQ(1u, f.claimed.size());
        EXPECT_EQ(playerstore::LOAD_AND_CLAIM_STALE_OWNER, f.claimed.front().second) << "代次没变";
        EXPECT_TRUE(f.sentClaims.empty());
    }
    {
        Fixture f;
        PlayerStoreClient client(f.options);
        client.RequestClaim(kPlayer);
        f.loadAbandoned = true;
        f.ReplyClaim(playerstore::LOAD_AND_CLAIM_NOT_HOLDER);
        ASSERT_EQ(1u, f.claimed.size());
        EXPECT_EQ(playerstore::LOAD_AND_CLAIM_NOT_HOLDER, f.claimed.front().second) << "载入已放弃";
        EXPECT_TRUE(f.sentClaims.empty());
    }
    {
        Fixture f;
        PlayerStoreClient client(f.options);
        client.RequestClaim(kPlayer);
        f.claimEpoch = kEpoch + 5;
        f.ReplyClaim(playerstore::LOAD_AND_CLAIM_NO_OWNER);
        ASSERT_EQ(1u, f.claimed.size());
        EXPECT_EQ(playerstore::LOAD_AND_CLAIM_NO_OWNER, f.claimed.front().second) << "写权行不存在,换代次也没用";
        EXPECT_TRUE(f.sentClaims.empty());
    }
}

// ── 写权行可能是本实例写下的 released=1(资产通道的闸门,规格 §9 第 9 条第三款)────────────────

// 释放在排队、在途、确认提交过都算;断线重连取消退出之后,清掉它的那一笔提交了才不算。
TEST(PlayerStoreClientTest, MayBeMarkedReleasedHoldsUntilALaterSaveCommits)
{
    Fixture f;
    PlayerStoreClient client(f.options);
    EXPECT_FALSE(client.MayBeMarkedReleased(kPlayer)) << "没有状态";
    ASSERT_TRUE(client.Seed(kPlayer, 1, kEpoch, 0, Rows("h0")));
    EXPECT_FALSE(client.MayBeMarkedReleased(kPlayer));

    client.Submit(kPlayer, Rows("h1"), {}, nullptr);
    EXPECT_FALSE(client.MayBeMarkedReleased(kPlayer)) << "在途的是普通存盘";
    client.Submit(kPlayer, Rows("h1"), Released(), nullptr);
    EXPECT_TRUE(client.MayBeMarkedReleased(kPlayer)) << "释放在排队";
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    ASSERT_EQ(1u, f.sent.size());
    ASSERT_TRUE(f.sent.front().request.release());
    EXPECT_TRUE(client.MayBeMarkedReleased(kPlayer)) << "释放在途";
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    EXPECT_TRUE(client.MayBeMarkedReleased(kPlayer)) << "确认提交的是释放";

    client.Submit(kPlayer, Rows("h2"), {}, nullptr);
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_FALSE(f.sent.front().request.release());
    EXPECT_TRUE(client.MayBeMarkedReleased(kPlayer)) << "清掉它的那一笔还没提交";
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    EXPECT_FALSE(client.MayBeMarkedReleased(kPlayer));
}
