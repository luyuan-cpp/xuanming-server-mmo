#include "id_segment_bootstrap.h"
#include "id_segment_transport.h"

#include <array>
#include <chrono>
#include <cstddef>
#include <functional>
#include <optional>
#include <string>
#include <vector>

#include "muduo/base/Logging.h"

#include "grpc_client/data_service/data_service_grpc_client.h"
#include "modules/id_segment/guid_segment_registry.h"
#include "network/node_utils.h"
#include "node/system/grpc_call_deadline.h"
#include "node/system/node/node.h"
#include "node_config_manager.h"
#include "proto/common/base/node.pb.h"
#include "proto/data_service/data_service.pb.h"
#include "thread_context/node_context_manager.h"
#include "utils/random/random.h"

namespace
{
    // "没有能发的 DataService 节点"日志节流:退避封顶 5s 时每次都记就是 12 行/分钟。
    constexpr uint32_t kNoNodeLogEveryN = 12;

    double MonotonicNowSec()
    {
        return std::chrono::duration<double>(std::chrono::steady_clock::now().time_since_epoch()).count();
    }

    // 所有种类共用的领段传输(每种一个在途槽)。在途槽、迟到窗口、Close / Stop 的语义在 id_segment_transport.h,
    // 这里只装配生产的选路(能发的 DataService 节点 + 生成的 gRPC 客户端)与单调时钟。
    thread_local id_segment_detail::Transport tlsIdSegmentTransport;
    // 连续挑不到能发节点的次数,只用于日志节流。
    thread_local uint32_t tlsNoNodeFailures = 0;

    // 经 SendableGrpcNodes 挑能发的 DataService 节点(有 READY 只挑 READY,没有再挑 IDLE / CONNECTING,TRANSIENT_FAILURE
    // 不挑),多实例随机分摊领段压力。DataService 是全局池(node_util.h IsZoneScopedNodeType 注释:所有 zone 共享一个
    // 逻辑池),所以不比对 zone_id。
    //
    // 不只认 READY:data_service 换连接(MaxConnectionAge 约 15 分钟)后通道回 IDLE,刚发现的实例收到对端 SETTINGS 之前
    // 是 CONNECTING;只认 READY 时这两种时刻的领段白白失败一次、多等一轮 500ms→5s 退避。IDLE / CONNECTING 上的调用排在
    // 通道上连上即发。代价:对端整机消失(没有 RST)而又没有别的 READY 实例时,这次领段占着这一种的在途槽直到 deadline
    // 才失败,与发出后丢包同一收尾(别的种类不受影响);拒连的实例很快进 TRANSIENT_FAILURE,不会被挑。
    // GetState(true) 顺手把 IDLE 的通道踢去重连(docs/design/grpc-muduo-transport.md §5、§19)。
    entt::entity PickDataServiceNode()
    {
        const auto sendable = SendableGrpcNodes(tlsNodeContextManager.GetRegistry(DataServiceNodeService));
        if (sendable.empty())
        {
            return entt::null;
        }
        return sendable[tlsRandom.Rand<std::size_t>(0, sendable.size() - 1)];
    }

    // 生产的发送路径:挑一个能发的 DataService 节点,走生成的 gRPC 客户端(它连本地拒绝也延后交付完成)。
    // 挑不到返回空,传输当场回 false,客户端按退避重试。闭包只捕获节点实体值,不捕获组件指针。
    id_segment_detail::Transport::Fetcher PickDataServiceFetcher()
    {
        const entt::entity target = PickDataServiceNode();
        if (target == entt::null)
        {
            ++tlsNoNodeFailures;
            if (tlsNoNodeFailures == 1 || tlsNoNodeFailures % kNoNodeLogEveryN == 0)
            {
                // 客户端自己按退避重试并节流记 ERROR;这里只补一句"缺什么",方便对着启动日志排障。
                LOG_WARN << "[idsegment] no sendable DataServiceNodeService channel yet (attempt " << tlsNoNodeFailures
                         << "): is DataServiceNodeService.rpc in service_discovery_prefixes, does data_service "
                         << "register a NodeInfo under it, and is its gRPC port reachable?";
            }
            return {};
        }
        tlsNoNodeFailures = 0;
        return [target](const id_segment_detail::Transport::Request& request,
            std::function<void(id_segment_detail::Transport::FetchResult)> done) {
            data_service::SendDataServiceAllocateIdSegment(tlsNodeContextManager.GetRegistry(DataServiceNodeService),
                target, request, [done = std::move(done)](const GrpcCallOutcome& outcome, const auto* reply) {
                    done({outcome, reply ? std::optional{*reply} : std::nullopt});
                });
        };
    }

    // DataService 节点连上(NodeInfo 是 ConnectToGrpcNode 最后 emplace 的组件)就催一次首段。
    // 此刻通道多半还是 CONNECTING:各种类的首段请求都排在通道上,连上即一起发出(每种一个在途槽,互不排队、不记失败)。
    void OnDataServiceNodeConnected(entt::registry & /*registry*/, entt::entity /*entity*/)
    {
        tlsGuidSegmentRegistry.WarmAll();
    }
} // namespace

void CloseGuidSegmentTransport() { tlsIdSegmentTransport.Close(); }

void StopGuidSegmentTransport() { tlsIdSegmentTransport.Stop(); }

std::size_t ConfigureGuidSegmentClients(Node &node)
{
    tlsIdSegmentTransport.Init(*node.GetLoop(), &PickDataServiceFetcher, &MonotonicNowSec);
    const IdSegmentConfig &config = gNodeConfigManager.GetBaseDeployConfig().id_segment();
    // 单次领段的兜底期限从 DataService 的 gRPC deadline 派生、比它宽 1s(上游比下游宽,
    // docs/design/grpc-muduo-transport.md §16.3):失败通知必须先于它到,
    // 否则持有者先放弃、这一种的在途槽进迟到窗口,随后到的失败 / 响应只能靠 abandoned_ 归属。
    // Node 构造时已 Apply,这里读到的就是生效值。
    const double fetchTimeoutSec =
        std::chrono::duration<double>(grpc_call_deadline::Get(DataServiceNodeService)).count() + 1.0;
    std::array<bool, kGuidKindCount> configured{};
    std::size_t enabled = 0;

    for (const auto &kindConfig : config.kinds())
    {
        GuidKind kind{};
        if (!ParseGuidKind(kindConfig.kind(), kind))
        {
            // 不 FATAL:滚动升级期间 yaml 可能已经写了新版本才认识的种类,旧二进制忽略即可。
            LOG_ERROR << "[idsegment] IdSegments entry with unknown Kind '" << kindConfig.kind()
                      << "' ignored (known: item / txlog / snapshot; add new kinds to GuidKind + kGuidKindNames)";
            continue;
        }
        const auto index = static_cast<std::size_t>(kind);
        if (configured[index])
        {
            LOG_FATAL << "[idsegment] IdSegments configures Kind '" << kindConfig.kind()
                      << "' twice; fix bin/etc/base_deploy_config.yaml";
        }
        configured[index] = true;

        if (!kindConfig.enabled())
        {
            LOG_WARN << "[idsegment] kind=" << GuidKindName(kind)
                     << " Enabled=false: this guid kind has NO id source on this node (no snowflake fallback by "
                        "design, §7.5); every mint of it fails closed";
            continue;
        }

        GuidSegmentClient::Options options;
        options.kindName = GuidKindName(kind);
        options.bizTag = GuidKindName(kind);
        options.initialStep = kindConfig.initial_step();
        options.minStep = kindConfig.min_step();
        options.maxStep = kindConfig.max_step();
        options.fetchTimeoutSec = fetchTimeoutSec;
        // 传输 = 共享的 DataService 路径(按种类闭包);定时器 / 时钟留空 = 内置 TimerTaskComp / steady_clock。
        auto send = [kind](const std::string & /*bizTag*/, uint32_t step) { return tlsIdSegmentTransport.Send(kind, step); };
        if (!tlsGuidSegmentRegistry.Get(kind).Enable(std::move(options), std::move(send)))
        {
            // Enable 已经记了具体原因(典型:Enabled=true 但 InitialStep=0 / min>initial>max)。
            // 发号源配错不能带病启动:玩家进来后每次拾取都 fail-closed,比启动失败更难排查。
            LOG_FATAL << "[idsegment] IdSegments config for kind=" << GuidKindName(kind)
                      << " is invalid (see the error above); fix bin/etc/base_deploy_config.yaml";
        }
        ++enabled;
    }

    for (std::size_t i = 0; i < kGuidKindCount; ++i)
    {
        if (!configured[i])
        {
            LOG_WARN << "[idsegment] no IdSegments block for kind=" << GuidKindName(static_cast<GuidKind>(i))
                     << ": treated as disabled, every mint of it fails closed";
        }
    }

    // DataService 节点一连上就 Warm(WarmAll 幂等;SetAfterStart 里还会再催一次)。
    tlsNodeContextManager.GetRegistry(DataServiceNodeService)
        .on_construct<NodeInfo>()
        .connect<&OnDataServiceNodeConnected>();

    LOG_INFO << "[idsegment] " << enabled << " guid kind(s) enabled out of " << kGuidKindCount;
    return enabled;
}
