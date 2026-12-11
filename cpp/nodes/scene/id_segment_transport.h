#pragma once

#include <array>
#include <cstddef>
#include <cstdint>
#include <functional>
#include <optional>
#include <sstream>
#include <string>
#include <utility>

#include "core/async/coroutine_callback.h"
#include "core/async/loop_task_scope.h"
#include "core/network/grpc_client_call.h"
#include "id_segment_request_table.h"
#include "modules/id_segment/guid_segment_registry.h"
#include "muduo/base/Logging.h"
#include "proto/data_service/data_service.pb.h"
#include <boost/cobalt/task.hpp>

namespace id_segment_detail
{
// 所有种类共用的 DataService 领段传输(docs/design/node-id-overhaul-plan-20260908.md §6 / §7.5)。
//
// 每种一个在途槽(每种各持一张 RequestTable):同一种同一时刻最多一个在途请求,不同种类互不排队,
// 在同一条 gRPC 通道上并发(HTTP/2 多路复用)。完成回调按闭包捕获的(种类, 请求编号)精确认领,不依赖响应字段或
// metadata 回显。某一种的持有者按 fetchTimeout 判失败之后,这一种的槽再守 RequestTable::kLateWindowSeconds 的
// 迟到窗口,迟到的结果仍交给它;窗口过期之后才到的结果计为孤儿丢弃,不会落到这一种的下一次请求上。
// 2026-12-11 之前所有种类共用一个槽:冷启动时各种类一起 Warm,第一种在途,其余种类各回一次「发不出去」、
// 按失败记 ERROR 再退避(docs/design/grpc-muduo-transport.md §19.1)。
// Close 只封新请求,已发出的结果照常交付(退出存盘期间仍可能用到已领的号);Stop 结束本地等待并清表,之后到的结果丢弃。
//
// 只在所属 loop 线程使用。选路与发送由装配层注入(PickFetcher):生产经 SendableGrpcNodes 挑一个能发的 DataService 节点走 gRPC
// (id_segment_bootstrap.cpp),单测注入假实现,测的就是这份生产代码。
class Transport final
{
public:
    using Request = ::data_service::AllocateIdSegmentRequest;
    struct FetchResult
    {
        GrpcCallOutcome outcome;
        std::optional<::data_service::AllocateIdSegmentResponse> reply;
    };
    // 发出一次请求,之后恰好回调 done 一次(生成的 gRPC 客户端连本地拒绝也延后交付)。
    using Fetcher = std::function<void(const Request& request, std::function<void(FetchResult)> done)>;
    // 此刻可用的发送路径。返回空表示没有可用节点:Send 返回 false,客户端按退避重试,不占请求编号。
    using PickFetcher = std::function<Fetcher()>;
    // 单调时钟,秒。
    using Clock = std::function<double()>;

    Transport() = default;
    // 挂起的领段任务持有 this:析构前先结束本地等待,晚到的结果只能碰到已失效的弱状态。
    ~Transport() { Stop(); }
    Transport(const Transport&) = delete;
    Transport& operator=(const Transport&) = delete;

    void Init(muduo::net::EventLoop& loop, PickFetcher pick, Clock now)
    {
        this->loop = std::ref(loop);
        this->pick = std::move(pick);
        this->now = std::move(now);
        stopped = false;
        tasks.emplace(loop);
    }

    void Close()
    {
        if (tasks) tasks->Close();
    }

    void Stop()
    {
        if (!tasks) return;
        stopped = true;
        tasks->Stop();
        tasks.reset();
        for (auto& table : requests) table.Clear();
    }

    // GuidSegmentClient 的 SendFn:true = 已发出,结果经 OnResponse / OnTransportFailure 回到发出它的那一种;
    // false = 此刻发不出去(已关闭、这一种的上一次请求还在途或在迟到窗口内、没有能发的节点),客户端按退避重试。
    // 别的种类在途不影响这一种。
    bool Send(GuidKind kind, uint32_t step)
    {
        if (!tasks || !tasks->IsAccepting()) return false;
        const double now = this->now();
        using Admission = RequestTable::Admission;
        auto& table = TableOf(kind);
        const auto timeout = tlsGuidSegmentRegistry.Get(kind).GetOptions().fetchTimeoutSec;
        const auto gate = table.BeforeSend(now, timeout);
        if (gate.admission == Admission::kBusy) return false;
        if (gate.admission == Admission::kOpenedLateWindow)
        {
            LOG_WARN << "[idsegment] request seq=" << gate.affected->sequence << " kind=" << GuidKindName(kind)
                     << " unanswered for " << timeout << "s; holding this kind's request slot for "
                     << RequestTable::kLateWindowSeconds << "s so a late reply is still attributable";
            return false;
        }
        if (gate.admission == Admission::kExpiredLateWindow)
        {
            LOG_WARN << "[idsegment] giving up on a late reply for seq=" << gate.affected->sequence
                     << " kind=" << GuidKindName(kind) << " (window elapsed); resuming sends for this kind";
        }

        Fetcher fetcher = pick();
        if (!fetcher) return false;

        Request request;
        request.set_biz_tag(tlsGuidSegmentRegistry.Get(kind).GetOptions().bizTag);
        request.set_step(step);
        const uint64_t requestSequence = table.Reserve(kind, now);
        if (tasks->Start(FetchAsync(std::move(fetcher), std::move(request), kind, requestSequence),
            "[idsegment] AllocateIdSegment")) return true;
        table.Take(requestSequence);
        return false;
    }

    // 完成时已认领不到请求(迟到窗口过期之后才到)而丢弃的结果数,只用于日志与单测。
    [[nodiscard]] uint64_t OrphanResponses() const { return orphanResponses; }

private:
    RequestTable& TableOf(GuidKind kind) { return requests[static_cast<std::size_t>(kind)]; }

    boost::cobalt::task<void> FetchAsync(Fetcher fetcher, Request request, GuidKind kind, uint64_t requestSequence)
    {
        auto result = co_await loop_async::AwaitCallback<FetchResult>(loop->get(), [&fetcher, &request](auto done) {
            fetcher(request, std::move(done));
            return true; // 发送路径承诺恰好回调一次,本地拒绝也延后交付。
        }, FetchResult{GrpcCallOutcome{kGrpcStatusUnavailable, "idsegment fetch rejected"}, std::nullopt});
        // 结果可能已由适配器认领，之后同一栈才停止传输并清表。
        if (result && !stopped) OnCompleted(kind, requestSequence, std::move(*result));
    }

    void OnCompleted(GuidKind kind, uint64_t requestSequence, FetchResult result)
    {
        const auto completed = TableOf(kind).Take(requestSequence);
        if (!completed)
        {
            ++orphanResponses;
            LOG_WARN << "[idsegment] completion for unknown request seq=" << requestSequence
                     << " kind=" << GuidKindName(kind) << " dropped; orphans=" << orphanResponses;
            return;
        }

        if (result.outcome.ok() && result.reply)
        {
            tlsGuidSegmentRegistry.Get(kind).OnResponse(result.reply->error_code(), result.reply->lo(), result.reply->hi());
            return;
        }

        std::ostringstream why;
        why << "gRPC DataService.AllocateIdSegment code=" << result.outcome.code << " msg=" << result.outcome.message;
        if (completed->late)
        {
            // 持有者早已按 fetchTimeout 判过失败;这次调用到此确定不会再有响应,这一种的槽不必再为它守迟到窗口。
            LOG_WARN << "[idsegment] abandoned request seq=" << requestSequence << " kind=" << GuidKindName(kind)
                     << " finally failed (" << why.str() << "); releasing this kind's request slot";
            return;
        }
        // 客户端自己按连续失败次数节流记 ERROR,这里不再另记。
        tlsGuidSegmentRegistry.Get(kind).OnTransportFailure(why.str());
    }

    std::optional<std::reference_wrapper<muduo::net::EventLoop>> loop;
    PickFetcher pick;
    Clock now;
    std::optional<LoopTaskScope> tasks;
    std::array<RequestTable, kGuidKindCount> requests; // 下标 = GuidKind
    bool stopped = false;
    uint64_t orphanResponses{0};
};
}
