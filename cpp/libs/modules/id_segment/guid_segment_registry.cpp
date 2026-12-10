#include "guid_segment_registry.h"

#include "muduo/base/Logging.h"

thread_local GuidSegmentRegistry tlsGuidSegmentRegistry;

namespace
{
    // 顺序必须与 GuidKind 的枚举项**逐项对应**(下面的 static_assert 只拦数量不一致,
    // 拦不住顺序写反 —— 加种类时照着枚举的顺序往后追加即可)。
    // 这些字符串同时是发号请求的 biz_tag,要登记在 data_service 的 IdSegment.Tags 里。所有种类共用一个计数器,
    // 改名不会重号,但新名字没登记就领不到段(scene 的号段就绪门一直不过),指标也换了 label,不要随手改。
    constexpr const char *kGuidKindNames[] = {
        "item",     // GuidKind::kItem
        "txlog",    // GuidKind::kTxLog
        "snapshot", // GuidKind::kSnapshot
    };
    static_assert(sizeof(kGuidKindNames) / sizeof(kGuidKindNames[0]) == kGuidKindCount,
                  "kGuidKindNames 必须与 GuidKind 一一对应:加了枚举项就得加名字");

    std::size_t IndexOf(GuidKind kind)
    {
        const auto index = static_cast<std::size_t>(kind);
        if (index >= kGuidKindCount)
        {
            // 只可能来自把整数硬转成 GuidKind 的代码错误;越界访问数组比崩溃更难查。
            LOG_FATAL << "[idsegment] GuidKind out of range: " << index;
        }
        return index;
    }
} // namespace

const char *GuidKindName(GuidKind kind)
{
    const auto index = static_cast<std::size_t>(kind);
    return index < kGuidKindCount ? kGuidKindNames[index] : "?";
}

bool ParseGuidKind(std::string_view name, GuidKind &out)
{
    for (std::size_t i = 0; i < kGuidKindCount; ++i)
    {
        if (name == kGuidKindNames[i])
        {
            out = static_cast<GuidKind>(i);
            return true;
        }
    }
    return false;
}

GuidSegmentClient &GuidSegmentRegistry::Get(GuidKind kind)
{
    return clients[IndexOf(kind)];
}

const GuidSegmentClient &GuidSegmentRegistry::Get(GuidKind kind) const
{
    return clients[IndexOf(kind)];
}

std::size_t GuidSegmentRegistry::EnabledCount() const
{
    std::size_t count = 0;
    for (const auto &client : clients)
    {
        count += client.IsEnabled() ? 1 : 0;
    }
    return count;
}

bool GuidSegmentRegistry::AllEnabledReady() const
{
    for (const auto &client : clients)
    {
        if (client.IsEnabled() && !client.IsReady())
        {
            return false;
        }
    }
    return true;
}

std::string GuidSegmentRegistry::DescribeNotReady() const
{
    std::string out;
    for (std::size_t i = 0; i < kGuidKindCount; ++i)
    {
        const auto &client = clients[i];
        if (client.IsEnabled() && !client.IsReady())
        {
            if (!out.empty())
            {
                out += ",";
            }
            out += kGuidKindNames[i];
        }
    }
    return out;
}

void GuidSegmentRegistry::WarmAll()
{
    for (auto &client : clients)
    {
        client.Warm();
    }
}

void GuidSegmentRegistry::ShutdownAll()
{
    for (auto &client : clients)
    {
        client.Shutdown();
    }
}

void GuidSegmentRegistry::ResetAll()
{
    for (auto &client : clients)
    {
        client.Reset();
    }
}
