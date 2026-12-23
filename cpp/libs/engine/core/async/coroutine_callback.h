#pragma once

#include <boost/asio/associated_cancellation_slot.hpp>
#include <boost/asio/async_result.hpp>
#include <boost/asio/awaitable.hpp>
#include <boost/asio/cancellation_signal.hpp>
#include <boost/asio/deferred.hpp>
#include <boost/asio/this_coro.hpp>

#include <functional>
#include <memory>
#include <optional>
#include <utility>

#include "muduo/net/EventLoop.h"
#include "thread_context/trace_context_tls.h"

namespace loop_async
{
// 把已有单次异步接口接入 Boost.Asio awaitable 协程，不添加超时或重试。
// 后续切到 C++26 std::execution::task 时，仅需把本函数的返回值改为对应 Sender，业务 co_await 调用点不变。
// submit 和回调都属于 loop；true 承诺回调，false 表示未接纳且不会再回调。
// T 必须拥有结果，不能携带借用的回复指针。nullopt 专指本地停止。
// nullopt 只交付给停止那一刻正在等待的这一次。停止之后同一任务再 co_await(包括再调本函数)会在挂起前抛
// boost::system::system_error(operation_aborted)，那是 Asio awaitable 的 throw_if_cancelled，抛点之后的代码不再执行。
// 所以拿到 nullopt 就直接 co_return；拿到真实结果后若同步代码可能重入停止，下一次等待前先查
// (co_await boost::asio::this_coro::cancellation_state).cancelled()。
// 协程挂起时记下当前 trace，完成时装回(docs/design/distributed-tracing.md §5.6)：协程从完成回调里继续，
// 不论就地恢复还是经执行器投递，日志都挂在发起它的请求上；完成回调自己的上下文(Redis、etcd 回包一般没有)不影响协程。
template<class T, class Submit>
class CallbackInitiation final
{
public:
    CallbackInitiation(muduo::net::EventLoop& loop, Submit submit, T rejected)
        : loop(loop), submit(std::move(submit)), rejected(std::move(rejected)) {}

    template<class Handler>
    void operator()(Handler handler)
    {
        loop.get().assertInLoopThread();
        struct Completion
        {
            muduo::net::EventLoop& loop;
            std::optional<Handler> handler;
            tracing::TraceContext trace;   // 协程挂起那一刻的 trace；无效表示协程本来就不在任何 trace 里
            bool submitting = true;
            bool finished = false;
            std::optional<std::optional<T>> pending;

            Completion(muduo::net::EventLoop& loop, Handler handler, const tracing::TraceContext& trace)
                : loop(loop), handler(std::move(handler)), trace(trace) {}

            void Deliver(std::optional<T> result)
            {
                if (!handler) return;
                auto complete = std::move(*handler);
                handler.reset();
                auto slot = boost::asio::get_associated_cancellation_slot(complete);
                if (slot.is_connected()) slot.clear();
                // 停止(nullopt)也走这里：取消路径上协程的收尾日志同样挂回原请求，不挂到发起停止的那一方。
                tracing::ScopedSpan restore(trace);
                complete(std::move(result));
            }

            void Finish(std::optional<T> result)
            {
                loop.assertInLoopThread();
                if (finished) return;
                finished = true;
                if (submitting)
                {
                    // 提交返回前不重入业务；由 FlushAfterSubmit 在 submit 返回后立刻同栈交付。
                    if (handler)
                    {
                        auto slot = boost::asio::get_associated_cancellation_slot(*handler);
                        if (slot.is_connected()) slot.clear();
                    }
                    pending.emplace(std::move(result));
                    return;
                }
                Deliver(std::move(result));
            }

            void FlushAfterSubmit()
            {
                submitting = false;
                if (!pending) return;
                auto result = std::move(*pending);
                pending.reset();
                Deliver(std::move(result));
            }
        };

        const auto state = std::make_shared<Completion>(loop.get(), std::move(handler), tracing::Current());
        completion = state; // 发命令之前准备完整状态，容许拒绝、完成和停止重入。
        const std::weak_ptr<Completion> weak = state;
        auto slot = boost::asio::get_associated_cancellation_slot(*state->handler);
        if (slot.is_connected())
        {
            slot.assign([weak](boost::asio::cancellation_type) {
                if (const auto locked = weak.lock()) locked->Finish(std::nullopt);
            });
        }
        const bool accepted = submit(std::function<void(T)>([weak](T result) {
            if (const auto locked = weak.lock()) locked->Finish(std::move(result));
        }));
        if (!accepted) state->Finish(std::move(rejected));
        state->FlushAfterSubmit();
    }

private:
    std::reference_wrapper<muduo::net::EventLoop> loop;
    Submit submit;
    T rejected;
    std::shared_ptr<void> completion;
};

template<class T, class Submit>
auto AwaitCallback(muduo::net::EventLoop& loop, Submit submit, T rejected)
{
    return boost::asio::async_initiate<void(std::optional<T>)>(
        CallbackInitiation<T, Submit>(loop, std::move(submit), std::move(rejected)),
        boost::asio::deferred);
}
}
