#pragma once

#include <array>
#include <memory>
#include <muduo/base/AsyncLogging.h>
#include <muduo/net/TcpServer.h>
#include "network/rpc_client.h"
#include "network/rpc_server.h"
#include "node/system/node/node_util.h"
#include "time/comp/timer_task_comp.h"
#include "type_define/type_define.h"
#include <boost/uuid/uuid.hpp>
#include <boost/uuid/uuid_generators.hpp>
#include <atomic>
#include <chrono>
#include <condition_variable>
#include <functional>
#include <mutex>
#include <optional>
#include <network/node_utils.h>
#include "infra/messaging/kafka/kafka_manager.h"
#include "node/system/etcd/etcd_service.h"
#include "node/system/etcd/etcd_manager.h"
#include "node/system/registration/registration_manager.h"
#include "node/system/discovery/service_discovery_manager.h"

// 只前向声明:本头经大量翻译单元包含,gRPC 服务端(muduo_grpc,docs/design/grpc-muduo-transport.md §15)
// 的完整定义只在 node.cpp 里需要。
namespace muduo_grpc
{
class Server;
class Service;
struct ServerStatsSnapshot;
} // namespace muduo_grpc

// Prometheus /metrics 出口(core/metrics/metrics_http_exporter.h),完整定义只在 node.cpp 里需要。
class MetricsHttpExporter;
namespace table_bundle
{
class TableBundleManager;
}
// span 导出线程(core/tracing/otlp_span_exporter.h,docs/design/distributed-tracing.md §10.3),完整定义只在 node.cpp 里需要。
namespace tracing
{
class OtlpSpanExporter;
} // namespace tracing
// 热关停的 etcd 同步(node/system/etcd/kill_switch_etcd_sync.h),完整定义只在 node.cpp 里需要。
class KillSwitchEtcdSync;
struct NodeMaintenanceControl;

// Tracks a pending node removal that can be cancelled if the node re-registers.
struct PendingNodeRemoval
{
    TimerTaskComp timer;
    NodeInfo nodeInfo;
};

enum class NodeIdConflictReason
{
    // 2026-09-08 起前两个不再触发冲突关停:失租只是拿新 lease 重注册(EtcdService::
    // RequestReRegistration),身份由分配键的 CAS 决定。枚举值保留给日志 / 外部 hook 的
    // 签名兼容,当前唯一的触发源是 kReRegistrationFailed。
    kLeaseExpiredByEtcd,    // keepalive returned TTL=0(已不再触发)
    kLeaseDeadlineExceeded, // local health monitor: no ACK within TTL(已不再触发)
    kReRegistrationFailed,  // re-register CAS failed / Watch 发现 node_id 被别的 uuid 持有
};

class Node : muduo::noncopyable
{
public:
    using RpcServerPtr = std::unique_ptr<muduo::net::RpcServer>;
    using ServiceList = std::vector<::google::protobuf::Service *>;
    using CanConnectNodeTypeList = std::set<uint32_t>;
    // 本节点从 etcd 发现(Range / watch)哪些节点类型(docs/design/connection-fanout-subsetting-20261106.md §3.4)。
    // 必须包含建连白名单;自身类型不在里面时只看本节点自己那一条发现键。
    using DiscoveryNodeTypeList = std::set<uint32_t>;

    using PartitionClassIds = std::vector<int32_t>;

    using AfterStartFn = std::function<void(Node &)>;
    using KafkaHandlersFn = std::function<bool(Node &)>;
    using BeforeShutdownFn = std::function<void(Node &)>;
    // 返回 true 表示普通停机前的业务收尾已经落地,可以开始拆网络和运行时。
    // 不设置时视为 before-shutdown hook 是同步的。
    using ShutdownDrainCompleteFn = std::function<bool(Node &)>;
    // 拆除前的最后一个业务时刻,见 SetBeforeTeardown。
    using BeforeTeardownFn = std::function<void(Node &)>;
    using OnConflictShutdownFn = std::function<void(Node &, NodeIdConflictReason)>;
    // 返回 true 表示"身份冲突后的收尾(存盘 / 迁移玩家)已经全部落地,可以退出了"。
    // 不设置时视为收尾是同步的,hook 返回即退出(gate 就是这种)。
    using ConflictDrainCompleteFn = std::function<bool(Node &)>;

    explicit Node(muduo::net::EventLoop *loop, const std::string &logFilePath);

    // Full construction: derives log dir from nodeType (e.g. GateNodeService -> "logs/gate").
    // Calls Initialize() and registers thread observability.
    // discover 必须包含 connectTo,否则拒启(连不上没发现的类型)。
    Node(muduo::net::EventLoop *loop,
         uint32_t nodeType,
         CanConnectNodeTypeList connectTo,
         DiscoveryNodeTypeList discover,
         ::google::protobuf::Service *rpcService = nullptr);

    virtual ~Node();

    // Basic information accessors
    int64_t GetLeaseId() const;
    muduo::net::EventLoop *GetLoop() { return &eventLoop; }
    NodeId GetNodeId() const { return GetNodeInfo().node_id(); }
    uint32_t GetNodeType() const { return GetNodeInfo().node_type(); }
    // 身份由本节点独占持有;读写均限所属 loop 线程,不能跨线程借用引用。
    const NodeInfo &GetNodeInfo() const { return localNodeInfo; }
    // 仅供启动、注册链路与 gate 人数上报写入;不会向 ECS 补默认组件。
    NodeInfo &MutableNodeInfo();
    KafkaManager &GetKafkaManager() { return kafkaManager; }
    virtual google::protobuf::Service *GetNodeRpcService() { return rpcService ? &rpcService->get() : nullptr; }
    muduo::AsyncLogging &Log() { return logSystem; }
    CanConnectNodeTypeList &GetTargetNodeTypeWhitelist() { return targetNodeTypeWhitelist; }
    const DiscoveryNodeTypeList &GetDiscoveryNodeTypes() const { return discoveryNodeTypes; }
    bool DiscoversNodeType(uint32_t nodeType) const { return discoveryNodeTypes.contains(nodeType); }

    // 连接与发现的三处接缝(docs/design/connection-fanout-subsetting-20261106.md §3.2),都只在 loop 线程用。
    //
    // 建连准入:白名单类型 nodeType 的节点在建连前再过这一道判定(例如 gate 只连本 zone 子集里的路由服)。
    // 不设 = 白名单里的节点一律建连(原行为)。判定同步调用,只读状态,不得在里面建连或拆连;
    // 在首次 ConnectAllNodes(StartRpcServer)之前设好。
    using ConnectionAdmissionFn = std::function<bool(const NodeInfo &)>;
    // 发现快照里 nodeType 的成员变了(加入、更新、摘除)之后同步调用,调用时快照已是新状态。
    // 回调里可以建连(NodeConnector::ConnectToNode,先判 IsServiceStarted)或排延后拆连(DropUnadmittedConnection)。
    using DiscoveryObserverFn = std::function<void()>;
    Node &SetConnectionAdmission(uint32_t nodeType, ConnectionAdmissionFn fn);
    Node &SetDiscoveryObserver(uint32_t nodeType, DiscoveryObserverFn fn);
    // 该不该连这个节点:类型在白名单里,且没装准入或准入通过。AddServiceNode 与 ConnectAllNodes 都经这里。
    bool AdmitsConnection(const NodeInfo &node) const;
    // 发现层在快照变了之后调用(ServiceDiscoveryManager::AddServiceNode、ExecuteNodeRemoval)。
    void NotifyDiscoveryChanged(uint32_t nodeType);
    // 拆掉本节点到 nodeUuid 的一条已不被准入的连接:先摘 gRPC 通道(在途调用以 UNAVAILABLE 完成),再发 OnNodeRemoveEvent、
    // 销毁实体,与节点摘除共用一段代码;不动发现快照,之后它又被准入时按普通发现路径重新建连。
    // 排到下一轮执行,执行时再判一次准入:那时又被准入就保留连接。停机开始后不做,连接由停机流程统一关。
    void DropUnadmittedConnection(uint32_t nodeType, const std::string &nodeUuid);
    NodeHandshakeManager &GetNodeHandshakeManager() { return nodeHandshakeManager; }
    ServiceDiscoveryManager &GetServiceDiscoveryManager() { return serviceDiscoveryManager; }
    EtcdManager &GetEtcdManager() { return etcdManager; }

    // Only valid after StartRpcServer().
    muduo::net::TcpServer &GetTcpServer() { return rpcServer->GetTcpServer(); }

    // Go-style: register hooks before start instead of subclassing.
    Node &SetAfterStart(AfterStartFn fn)
    {
        afterStartFn = std::move(fn);
        return *this;
    }
    Node &SetKafkaHandlers(KafkaHandlersFn fn)
    {
        kafkaHandlersFn = std::move(fn);
        return *this;
    }
    Node &SetBeforeShutdown(BeforeShutdownFn fn)
    {
        beforeShutdownFn = std::move(fn);
        return *this;
    }
    Node &SetShutdownDrainComplete(ShutdownDrainCompleteFn fn)
    {
        shutdownDrainCompleteFn = std::move(fn);
        return *this;
    }
    // 拆除前钩子:普通停机与身份冲突停机(含 loop 异常退出后 ~Node 的兜底排空)都会经 FinalizeTeardownInLoop 调用它,
    // 每个 Node **至多一次**(走到拆除才调),在 loop 线程上。
    // 时刻:Kafka producer 的最后一次有界 flush(kafkaManager.Shutdown)刚做完、它派发的投递回执已进调用方的账本;
    // Redis(scene 的 tlsControlRedis / tlsPlayerRedis)、ECS、节点注册表都还没拆,异步日志也还在写文件。适合「停掉还会推进业务的定时器 + 把停机时
    // 仍未落定的事打进日志」这类收账动作:Node 析构之后 AsyncOutput 在 Linux 上什么都不写,那时打的日志会静默丢失。
    // 钩子里不得再发起需要等待的异步工作(之后只剩拆除),也不得同步阻塞。
    Node &SetBeforeTeardown(BeforeTeardownFn fn)
    {
        beforeTeardownFn = std::move(fn);
        return *this;
    }
    Node &SetOnConflictShutdown(OnConflictShutdownFn fn)
    {
        onConflictShutdownFn = std::move(fn);
        return *this;
    }
    Node &SetConflictDrainComplete(ConflictDrainCompleteFn fn)
    {
        conflictDrainCompleteFn = std::move(fn);
        return *this;
    }

    // ── 计划排空(docs/design/scene-node-planned-drain.md §4.1)──────────────────────────────────────────────
    // 计划下线(SIGTERM、Agones 排空标签)先进计划排空阶段:进程照常服务(Kafka、RPC、gRPC 都不停),begin 让业务开始
    // 把工作交给别的节点;之后每 200ms 问一次 isComplete,完成或到预算才进普通停机(ShutdownInLoop,剩下的工作走
    // beforeShutdown 钩子)。没登记的节点 SIGTERM 行为不变(直接停机)。
    // defaultBudget:环境变量 MMORPG_PLANNED_DRAIN_BUDGET_SECONDS 没设时的预算;环境变量为 0 时关闭计划排空,非法时拒启
    // (node_planned_drain.h)。在 StartRpcServer() 之前、loop 线程上登记。begin / isComplete 都在 loop 线程上调用。
    using PlannedDrainBeginFn = std::function<void(Node &)>;
    using PlannedDrainCompleteFn = std::function<bool(Node &)>;
    Node &SetPlannedDrain(PlannedDrainBeginFn begin, PlannedDrainCompleteFn isComplete, std::chrono::seconds defaultBudget);
    // 进入计划排空。任意线程可调(投递到 loop)。没登记、预算为 0、已在停机、维护流程已关源时退回普通停机;重复调用幂等。
    void RequestPlannedStop();
    // 计划排空是否已开始。只在 loop 线程读。
    bool PlannedDrainStarted() const { return plannedDrainStarted; }
    // 生效的计划排空预算(SetPlannedDrain 之后才有意义;0 = 关闭)。业务据此安排排空内部的时刻(scene 的自疏散时刻)。
    std::chrono::seconds PlannedDrainBudget() const { return plannedDrainBudget; }

    bool HasDiscoveredServiceNode(uint32_t nodeType) const
    {
        return serviceDiscoveryManager.ServiceNodes().HasNodesOfType(nodeType);
    }

    std::vector<uint32_t> CollectMissingDiscoveredServiceNodes(const std::vector<uint32_t> &requiredNodeTypes) const
    {
        std::vector<uint32_t> missingNodeTypes;
        missingNodeTypes.reserve(requiredNodeTypes.size());

        for (uint32_t nodeType : requiredNodeTypes)
        {
            if (!HasDiscoveredServiceNode(nodeType))
            {
                missingNodeTypes.push_back(nodeType);
            }
        }

        return missingNodeTypes;
    }

    static std::string FormatNodeTypeNames(const std::vector<uint32_t> &nodeTypes)
    {
        std::string output;
        for (size_t i = 0; i < nodeTypes.size(); ++i)
        {
            if (i > 0)
                output += ",";
            output += eNodeType_Name(static_cast<eNodeType>(nodeTypes[i]));
        }
        return output;
    }

    // Node registration and service handling
    void HandleServiceNodeStop(const std::string &key, const std::string &nodeJson);
    void CancelPendingNodeRemoval(const std::string &nodeUuid);

    virtual void StartRpcServer();
    using KafkaMessageHandler = std::function<void(const std::string &, const std::string &)>;
    bool RegisterKafkaMessageHandler(const std::vector<std::string> &topics,
                                     const std::string &groupId,
                                     KafkaMessageHandler handler,
                                     const std::vector<int32_t> &partitions = {},
                                     const KafkaPartitionAssignPolicy &assignPolicy = {});

    // gRPC 服务端:在 StartRpcServer() 之前注册(etcd 端口分配看 HasGrpcServices() 决定是否派生 gRPC 端口)。
    // 服务由调用者拥有,必须活过 Node:生成的方法表闭包捕获服务的 this,muduo_grpc::Server 在 Node 析构前
    // (OnGrpcServerDrained / 收尾的防御销毁)已经销毁。服务端整个跑在本节点 EventLoop 上,不创建线程。
    void RegisterGrpcService(muduo_grpc::Service &service);
    bool HasGrpcServices() const { return !grpcServices.empty(); }

    // 本节点的 etcd 身份(node_id 租约)已经失效时调用。
    //
    // 关键约束:调用点**不得**紧接着 LOG_FATAL / abort。玩家存盘是异步的
    // (提交请求还在发往 go/db 的路上),abort 会把它们全部丢掉。
    // 这里的顺序是:停掉注册重试与健康检查 -> 跑业务收尾 hook -> 有界等待收尾完成 -> 正常退出。
    // 不用 fence 发号:永久 guid 走号段,与路由 node_id 无关(node.cpp 同函数第 1 步)。
    virtual void OnNodeIdConflictShutdown(NodeIdConflictReason reason);

    // 非阻塞地把停机请求投递到 EventLoop。适合 RPC handler / 信号转发器:
    // handler 跑在 loop 线程上,不能同步等待整个 drain —— gRPC 排空与收尾都要靠 loop 推进,
    // 在 loop 上等就永远等不到。
    void RequestShutdown();

    // 优雅停机。EventLoop 外调用会等待有界时间;异步入口优先用
    // RequestShutdown()。
    void Shutdown();

    // 仅报告已观察到的失败；false 不代表完整 P1/P3 资格，不能代替各传输 owner 的正式收据。
    bool HasKnownShutdownFailure() const { return shutdownFailure.load(std::memory_order_acquire); }

    // P1 仅封根；P3 才停止中继。装配方复用真实业务钩子，不能用进程存活或 pid 代替排空。
    // 由真实启动owner声明整个内部RPC/gRPC为relay；不按method名称推断。
    Node& SetMaintenanceInboundRelay() { maintenanceInboundRelay=true; return *this; }
    bool RequiresMaintenanceTargetIdentity() const { return maintenancePrepareBoot; }
    Node& SetMaintenanceSourceClose(BeforeShutdownFn fn) { maintenanceSourceClose = std::move(fn); return *this; }
    Node& SetMaintenanceRelayStop(BeforeTeardownFn fn) { maintenanceRelayStop = std::move(fn); return *this; }

    // Utility and state queries
    bool IsCurrentNode(const NodeInfo &candidateNode) const;
    bool IsServiceStarted() { return rpcServer != nullptr; }

    // CLIENT_ENDPOINT_REQUIRED(D79)在启动时解析后的缓存值,构造完成后不再变化。
    // 只给"把本节点地址下发给客户端"的出口做纵深防御:为 true 时经
    // client_endpoint::ClientFacing(GetNodeInfo(), true) 拿不到地址就必须拒签,不许回落 endpoint。
    // 线程:本函数读的是普通成员(构造期写一次、之后只读),任何线程都可调用。
    // 配套的 NodeInfo 由 Node 持有,只在 loop 线程写;跨线程读取不会与写入同步。
    // 所以 ClientFacing 的 node 实参必须取自 loop 线程上的
    // gNode->GetNodeInfo()(例如 battle 在 loop 线程上执行的 BuildAssignment / 预签)。
    bool ClientEndpointRequired() const { return clientEndpointRequired; }

protected:
    // Initialization
    void InitRpcServer();
    // 解析并写入 NodeInfo.client_endpoint(D76/D79)。只在 InitRpcServer 设完 endpoint 之后、
    // etcd 分配与发布之前调用一次;配置非法或地址来源失败直接 LOG_FATAL,绝不带病发布。
    void InitClientEndpoint();
    void Initialize();
    void InitLogSystem();
    void LoadConfigs();
    void LoadAllConfigData();
    void SetupTimeZone();
    void InitKafka();
    void StartKafkaPolling();
    virtual bool RegisterKafkaHandlers() { return kafkaHandlersFn ? kafkaHandlersFn(*this) : true; }
    void InitEtcdService();
    // 热关停(docs/design/rpc-kill-switch.md):登记本进程身份(节点类型、uuid),开独立的 etcd 同步。
    // 只在 Initialize 里、InitRpcServer 定下身份之后调一次。
    void InitKillSwitch();
    // 按 MMORPG_METRICS_PORT 开 Prometheus 出口(未设 = 不开;非法值拒启)。只在 Initialize 里调一次。
    void StartMetricsExporter();
    // 出口每次抓取时调用(loop 线程):本节点 gRPC 服务端的统计写成 cpp_node_grpc_server_*(core/network/grpc_server_metrics.h)。
    // 没注册 gRPC 服务的节点(gate)返回空串;服务端还没起时按全 0 导出,排空销毁之后导出排空那一刻的最终计数,计数不回落。
    std::string RenderGrpcServerMetrics() const;
    // 在本 loop 上起 span 导出器并装上进程的 span 去处;没配地址(或被 OTEL_* 关掉、主机名解析不了)时什么都不起。
    // 要在 InitRpcServer 之后:资源属性用节点类型、uuid 与 zone。
    void StartSpanExporter();
    // 拆除时调用:第一次摘掉进程的 span 去处、开始有界冲刷;冲完(或没有导出器)返回 true 并释放导出器,否则返回 false,
    // 调用方让一轮再来。不阻塞:冲刷要靠本 loop 推进。
    bool FinishSpanExportInLoop();

    // gRPC server lifecycle (called automatically if services registered).
    void StartGrpcServer();
    // 停机第 4 步(docs/design/grpc-muduo-transport.md §15.10):BeginShutdown 进入 loop 内排空
    // (停听、两段 GOAWAY、已收完的调用照常派发,约 3s 硬上限);没有服务端时直接记为已排空。
    void ShutdownGrpcServer();
    // 排空完成回调。由 Server 经 queueInLoop 投递(不在 Server 自己的栈上,也不在 I/O 事件处理期间),
    // 所以可以在这里同步销毁 Server。幂等。
    void OnGrpcServerDrained();
    // 关机收尾分两段(docs/design/muduo-rpc-channel.md §6.5):阶段 0 关闭全部 RPC 通道、让在途调用以失败完成,
    // 再把拆除(FinalizeTeardownInLoop)排到这些失败回调之后。
    void FinalizeShutdownInLoop();
    void FinalizeTeardownInLoop();

    void ReleaseNodeId();
    void RegisterHandlers();
    void StopWatchingServiceNodes();
    static void AsyncOutput(const char *msg, int len);
    void StartNodeRegistrationHealthMonitor();
    void ExecuteNodeRemoval(const NodeInfo &stoppedNode);
    void StartConflictDrainWatchdog();
    void StartShutdownDrainWatchdog();
    void MaybeFinalizeShutdownInLoop();

    void ShutdownInLoop();
    // 计划排空(SetPlannedDrain):进入阶段与每拍检查,都在 loop 线程。
    void BeginPlannedDrainInLoop();
    void PollPlannedDrainInLoop();
    void InitMaintenanceControl();
    void PollMaintenanceControl();
    void CloseMaintenanceSource();
    void CloseTransportOwnersInLoop();
    void ReleaseLocalOwnersInLoop();

    // Member variables
    // 本节点身份的唯一所有者,最先构造、最后析构;ECS Clear 不影响身份。
    NodeInfo localNodeInfo;
    // 入口拥有 EventLoop，必须活过 Node 析构中的全部排空与网络资源释放。
    muduo::net::EventLoop &eventLoop;
    muduo::AsyncLogging logSystem;
    RpcServerPtr rpcServer;
    // /metrics 出口:在 loop 线程创建,FinalizeTeardownInLoop 里随出站连接一起释放(TcpServer 必须在 loop 活着时析构)。
    std::unique_ptr<MetricsHttpExporter> metricsExporter;
    std::unique_ptr<tracing::OtlpSpanExporter> spanExporter;
    // 热关停的独立 etcd 连接:InitKillSwitch 创建,CloseTransportOwnersInLoop 里与注册那条传输一起 Shutdown(loop 仍在运行)。
    std::unique_ptr<KillSwitchEtcdSync> killSwitchSync;
    // 配置表表包加载与运行期热更管理器(docs/design/config-table-hot-reload.md §8.2):
    // 随 Node 存活,FinalizeShutdownInLoop 时 Stop(),FinalizeTeardownInLoop 时释放。
    std::shared_ptr<table_bundle::TableBundleManager> tableBundleManager;
    TimerTaskComp serviceHealthMonitorTimer;
    // 定时撤销本机上已经不在的 C++ 进程留下的登记(NodeAllocator::ReclaimDeadRegistrationsOnThisHost)。
    TimerTaskComp deadRegistrationSweepTimer;
    // 注意:node_id / 端口的重试定时器住在 EtcdService(它才是驱动注册流的那个类)。
    // Node 这里曾经有一份同名成员,但从来没被 RunAfter 过,只在 Shutdown 里被 Cancel ——
    // 纯粹是影子成员,读代码的人会以为取消它就停住了重试,其实什么也没停。已删除。
    TimerTaskComp conflictDrainTimer;
    TimerTaskComp shutdownDrainTimer;
    // 计划排空(SetPlannedDrain):登记的业务钩子、生效的预算、阶段是否已开始与截止时刻、每拍检查的定时器。
    PlannedDrainBeginFn plannedDrainBeginFn;
    PlannedDrainCompleteFn plannedDrainCompleteFn;
    std::chrono::seconds plannedDrainBudget{0};
    bool plannedDrainStarted{false};
    std::chrono::steady_clock::time_point plannedDrainDeadline{};
    TimerTaskComp plannedDrainTimer;
    TimerTaskComp maintenanceControlTimer;
    std::unique_ptr<NodeMaintenanceControl> maintenanceControl;
    BeforeShutdownFn maintenanceSourceClose;
    BeforeTeardownFn maintenanceRelayStop;
    // Kafka consumption is driven by KafkaConsumer::startBackgroundPolling
    // (a dedicated thread that queueInLoop's callbacks back into eventLoop).
    // The producer is non-blocking and flushes via KafkaManager::Shutdown.
    // No EventLoop timer is required for either path.
    CanConnectNodeTypeList targetNodeTypeWhitelist;
    // 构造时给定,之后不变(构造里 InitEtcdService 就按它 Range)。
    DiscoveryNodeTypeList discoveryNodeTypes;
    // 按节点类型的建连准入与发现观察者(SetConnectionAdmission / SetDiscoveryObserver),空 = 没装。
    std::array<ConnectionAdmissionFn, eNodeType_ARRAYSIZE> connectionAdmission;
    std::array<DiscoveryObserverFn, eNodeType_ARRAYSIZE> discoveryObservers;
    std::unordered_map<std::string, int64_t> revision;
    bool hasSentRange{false};
    bool hasSentWatch{false};
    boost::uuids::random_generator uuidGenerator;
    KafkaManager kafkaManager;
    EtcdManager etcdManager;
    NodeHandshakeManager nodeHandshakeManager;
    ServiceDiscoveryManager serviceDiscoveryManager;
    std::atomic<bool> shutdownStarted{false};
    std::mutex shutdownCompletionMutex;
    std::condition_variable shutdownCompletionCv;
    bool shutdownComplete{false};
    bool shutdownGrpcDrainComplete{false};
    std::atomic<bool> shutdownFailure{false};
    bool shutdownFinalizationStarted{false};
    bool kafkaPollingStarted{false};
    // 见 ClientEndpointRequired();由 InitClientEndpoint 在构造期写一次。
    bool clientEndpointRequired{false};

    // Grace-period pending removals: node_uuid -> pending removal state.
    // When etcd fires DELETE, removal is deferred; a subsequent PUT cancels it.
    std::unordered_map<std::string, std::unique_ptr<PendingNodeRemoval>> pendingNodeRemovals;

    // 调用者拥有服务，必须活过 Node 及其注册通道；空值表示不额外注册该服务。
    std::optional<std::reference_wrapper<::google::protobuf::Service>> rpcService;
    AfterStartFn afterStartFn;
    KafkaHandlersFn kafkaHandlersFn;
    BeforeShutdownFn beforeShutdownFn;
    ShutdownDrainCompleteFn shutdownDrainCompleteFn;
    BeforeTeardownFn beforeTeardownFn;
    // FinalizeTeardownInLoop 会因 gRPC 本地延后完成未排空而重入;钩子只在第一次进入时调用。
    bool beforeTeardownRan{false};
    bool sourceBusinessClosed{false};
    bool maintenanceInboundRelay{false};
    bool maintenancePrepareBoot{false}, maintenancePreparedStart{false}, maintenanceSourceOpened{false};
    void StartPreparedSourceInLoop();
    bool transportCloseStarted{false};
    bool rpcNativeJoined{false};
    bool localOwnerReleaseStarted{false};
    OnConflictShutdownFn onConflictShutdownFn;
    ConflictDrainCompleteFn conflictDrainCompleteFn;
    bool conflictShutdownStarted{false};
    std::chrono::steady_clock::time_point conflictDrainDeadline{};
    std::chrono::steady_clock::time_point shutdownDrainDeadline{};

    // gRPC server (optional, started only when services are registered via RegisterGrpcService).
    // 服务由调用者拥有(见 RegisterGrpcService),这里只存引用。
    std::vector<std::reference_wrapper<muduo_grpc::Service>> grpcServices;
    // muduo_grpc::Server 是连接的唯一强持有者(TcpServer 的等价物,AGENTS §11.7),自己的定时器 / 闭包只绑 weak;
    // Node 是它唯一的所有者。全部在本节点 EventLoop 上运行,不创建线程(第 4 批起没有 poller / 关机线程)。
    // 只在排队任务里或 loop 外销毁:OnGrpcServerDrained 里 reset;收尾时若仍在,经 queueInLoop 防御销毁。
    std::shared_ptr<muduo_grpc::Server> grpcServer;
    // OnGrpcServerDrained 销毁服务端之前留下的最终统计,之后的 /metrics 抓取读它(RenderGrpcServerMetrics),
    // 不让 cpp_node_grpc_server_* 在停机余下的排空期间回落成 0。只在 loop 线程读写;unique_ptr 只是为了在本头里只前向声明。
    std::unique_ptr<muduo_grpc::ServerStatsSnapshot> drainedGrpcServerStats;
    // 排空起点(BeginShutdown 时刻),只用于 "gRPC server drained. drain_ms=" 日志。
    std::chrono::steady_clock::time_point grpcDrainStart{};
};

// DependencyGate — polls for required service-discovery dependencies before
// firing a one-shot "ready" callback.  Eliminates boilerplate in node main files.
//
// Usage (inside SetAfterStart):
//   DependencyGate gate;
//   gate.WaitAndRun(n, { SceneManagerNodeService }, [&](auto&) {
//       worldTimer.RunEvery(dt, World::Update);
//   });
//
struct DependencyGate
{
    // 探测回调捕获 this;定时器可转移不代表宿主地址可以改变。
    DependencyGate() = default;
    DependencyGate(const DependencyGate&) = delete;
    DependencyGate& operator=(const DependencyGate&) = delete;
    DependencyGate(DependencyGate&&) = delete;
    DependencyGate& operator=(DependencyGate&&) = delete;

    struct ExtraCondition
    {
        std::string name;
        std::function<bool()> ready;
    };

    TimerTaskComp probeTimer;
    bool ready{false};
    uint32_t waitLogTick{0};
    // 除服务发现之外的就绪条件(例如 scene 的 "id segments ready"),WaitAndRun 之前 AddCondition。
    std::vector<ExtraCondition> extraConditions;

    void AddCondition(std::string name, std::function<bool()> readyFn)
    {
        extraConditions.push_back(ExtraCondition{std::move(name), std::move(readyFn)});
    }

    // nodeName: e.g. "Scene", "Gate" — used only in log messages.
    // requiredNodeTypes: service types to wait for.
    // onReady: invoked exactly once when all dependencies are discovered.
    template <typename TNode, typename ReadyFn>
    void WaitAndRun(TNode &node,
                    const std::vector<uint32_t> &requiredNodeTypes,
                    ReadyFn onReady,
                    const std::string &nodeName = "",
                    double probeIntervalSec = 1.0,
                    uint32_t logEveryNTicks = 5)
    {
        // 要等的类型必须在本节点的发现集合里,否则永远等不到(docs/design/connection-fanout-subsetting-20261106.md §3.4)。
        for (const uint32_t nodeType : requiredNodeTypes)
        {
            if (!node.DiscoversNodeType(nodeType))
            {
                LOG_FATAL << nodeName << " waits for " << eNodeType_Name(static_cast<eNodeType>(nodeType))
                          << ", which is not in this node's discovery set";
            }
        }
        probeTimer.RunEvery(probeIntervalSec,
                            [this, &node, requiredNodeTypes, onReady = std::move(onReady), nodeName, logEveryNTicks]
                            {
                                if (ready)
                                    return;

                                auto missing = node.CollectMissingDiscoveredServiceNodes(requiredNodeTypes);
                                std::string missingConditions;
                                for (const auto &condition : extraConditions)
                                {
                                    if (!condition.ready())
                                    {
                                        if (!missingConditions.empty())
                                            missingConditions += ",";
                                        missingConditions += condition.name;
                                    }
                                }
                                if (!missing.empty() || !missingConditions.empty())
                                {
                                    if (++waitLogTick % logEveryNTicks == 0)
                                    {
                                        LOG_INFO << nodeName << " startup waiting dependencies: missing="
                                                 << Node::FormatNodeTypeNames(missing)
                                                 << " conditions=" << (missingConditions.empty() ? "(none)" : missingConditions);
                                    }
                                    return;
                                }

                                ready = true;
                                probeTimer.Cancel();
                                LOG_INFO << nodeName << " dependency ready: all required nodes discovered. "
                                         << "required=" << Node::FormatNodeTypeNames(requiredNodeTypes)
                                         << " conditions=" << extraConditions.size();
                                onReady(node);
                            });
    }
};

extern Node *gNode;
