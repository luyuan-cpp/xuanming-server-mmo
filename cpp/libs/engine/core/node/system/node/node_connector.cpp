#include "node_connector.h"
#include "engine/config/player_store_path.h"
#include "proto/common/base/common.pb.h"
#include "proto/common/base/node.pb.h"
#include "node_util.h"
#include <muduo/base/Logging.h>
#include <network/rpc_client.h>
#include <network/node_utils.h>
#include <thread_context/redis_manager.h>
#include "node.h"
#include "network/network_utils.h"
#include "network/grpc_trace_hooks.h"
#include "network/grpc_link_metrics.h"
#include "thread_context/node_context_manager.h"
#include "muduo_grpc/channel.h"
#include "node/system/node/muduo_grpc_channel_slot.h"
#include "time/comp/timer_task_comp.h"

namespace
{
	// 还有在途调用的通道多久看一次是否空了。
	constexpr double kDrainingChannelCheckSeconds = 1.0;
}

void NodeConnector::ConnectToNode(const NodeInfo &nodeInfo)
{
	if (gNode->IsCurrentNode(nodeInfo))
	{
		LOG_TRACE << "Skipping connection to self node, uuid=" << nodeInfo.node_uuid();
		return;
	}
	switch (nodeInfo.protocol_type())
	{
	case PROTOCOL_GRPC:
		ConnectToGrpcNode(nodeInfo);
		break;
	case PROTOCOL_TCP:
		ConnectToTcpNode(nodeInfo);
		break;
	case PROTOCOL_HTTP:
		ConnectToHttpNode(nodeInfo);
		break;
	default:
		LOG_ERROR << "Unsupported protocol: " << nodeInfo.protocol_type()
				  << " node: " << nodeInfo.DebugString();
		break;
	}
}

void NodeConnector::ConnectToGrpcNode(const NodeInfo &nodeInfo)
{
	auto &targetRegistry = NodeUtils::GetRegistryForNodeType(nodeInfo.node_type());

	// node_id 是业务寻址编号,不是带版本位的 EnTT 实体句柄。
	// 实体由 registry.create() 自动分配,按 uuid 判断是否为同一进程;
	// 查找实体应使用 uuid 或 FindNodeEntityByZoneAndNodeId。
	for (const auto &[entity, existing] : targetRegistry.view<NodeInfo>().each())
	{
		if (NodeUtils::IsSameNode(nodeInfo.node_uuid(), existing.node_uuid()))
		{
			LOG_INFO << "GRPC node already registered, IP: " << nodeInfo.grpc_endpoint().ip()
					 << ", Port: " << nodeInfo.grpc_endpoint().port();
			return;
		}
	}

	auto createdId = targetRegistry.create();

	// gRPC connections MUST use grpc_endpoint. Falling back to endpoint (raw TCP)
	// would send HTTP/2 preface to a protobuf codec, causing InvalidLength errors.
	const auto &ep = nodeInfo.grpc_endpoint();
	if (ep.ip().empty() || ep.port() == 0)
	{
		LOG_ERROR << "Cannot connect to GRPC node: grpc_endpoint is empty, ID: " << nodeInfo.node_id()
				  << ", NodeType: " << nodeInfo.node_type()
				  << ". The target node may not have registered a gRPC server.";
		targetRegistry.destroy(createdId);
		return;
	}
	// 所有出站 gRPC 走 muduo 驱动的传输(docs/design/grpc-muduo-transport.md §14):一个节点一条 muduo_grpc::Channel,
	// 挂成 MuduoGrpcChannelPtr 组件,生成的 Send<Svc><Method> 从这里取。通道只接受 IPv4 字面量(§8);
	// 业务服务通道不开周期 keepalive(对端是 grpc-go 默认强制策略,§4.4),连接参数取 ChannelOptions 默认值。
	// 只有玩家存盘例外:认领响应是一个玩家的全部行,存盘请求带着这名玩家排着的全部审计记录,都可以超过默认的上限。
	muduo_grpc::ChannelOptions channelOptions;
	// 业务调用带上当前 trace,完成回调回到发起时的 trace(docs/design/distributed-tracing.md §5.3)。
	channelOptions.unaryInterceptor = grpc_tracing::InjectTraceIntoUnaryCall;
	// 连接状态记在调 Go 服务的 gRPC 这一类依赖上(断线重连 R17)。
	channelOptions.linkObserver = ObserveGrpcLink(dependency_link_metrics::Dependency::kGrpc);
	if (nodeInfo.node_type() == common::base::PlayerStoreNodeService)
	{
		channelOptions.maxReceiveMessageBytes = player_store_path::kMaxClaimResponseBytes;
		channelOptions.maxSendMessageBytes = player_store_path::kMaxSaveRequestBytes;
	}
	auto channel = ep.port() <= 0xFFFF
					   ? muduo_grpc::Channel::Create(*gNode->GetLoop(), ep.ip(), static_cast<uint16_t>(ep.port()), std::move(channelOptions))
					   : nullptr;
	if (!channel)
	{
		LOG_ERROR << "Cannot create gRPC channel to node, ID: " << nodeInfo.node_id()
				  << ", NodeType: " << nodeInfo.node_type()
				  << ", IP: " << ep.ip() << ", Port: " << ep.port()
				  << " (the grpc_endpoint must be an IPv4 literal with a valid port)";
		targetRegistry.destroy(createdId);
		return;
	}
	// 发现即预连:第一次调用不必再等一次建连握手(与旧官方通道的 GetState(true) 选点行为一致)。
	channel->GetState(true);
	targetRegistry.emplace<MuduoGrpcChannelPtr>(createdId, std::move(channel));
	targetRegistry.emplace<NodeInfo>(createdId, nodeInfo);

	LOG_INFO << "Connecting to GRPC node, ID: " << nodeInfo.node_id()
			 << ", IP: " << ep.ip()
			 << ", Port: " << ep.port()
			 << ", NodeType: " << nodeInfo.node_type()
			 << ", Entity: " << entt::to_integral(createdId);
}

void NodeConnector::ReleaseGrpcChannel(const uint32_t nodeType, const entt::entity nodeEntity)
{
	auto &registry = tlsNodeContextManager.GetRegistry(nodeType);
	const auto *slot = registry.try_get<MuduoGrpcChannelPtr>(nodeEntity);
	if (slot == nullptr)
	{
		return;
	}
	MuduoGrpcChannelPtr channel = *slot;
	registry.remove<MuduoGrpcChannelPtr>(nodeEntity);
	if (!channel || channel->outstandingCalls() == 0)
	{
		return;
	}
	// Go 服务停机时先从注册里消失,再把手上的请求做完(go/shared/noderegistry「使用顺序」)。这里若当场析构通道,快要回来的应答
	// 就成了 UNAVAILABLE,每次滚动重启都丢一批请求。所以把通道挪到一个没有 NodeInfo 的实体上,等它空下来再关:
	//   - 选点只看带 NodeInfo 的实体,不会再挑中它;
	//   - 停机清通道、判断「通道是否都空闲」都按通道组件遍历,仍然管得到它;
	//   - 每个调用都有截止时间,所以它一定会空下来。对端其实是崩溃时,在途调用随连接断开或到截止时间失败,不会挂住。
	LOG_INFO << "Keeping the gRPC channel of a removed node until its in-flight calls finish, node_type=" << nodeType
			 << ", in_flight=" << channel->outstandingCalls();
	const auto drainingEntity = registry.create();
	registry.emplace<MuduoGrpcChannelPtr>(drainingEntity, std::move(channel));
	registry.emplace<TimerTaskComp>(drainingEntity).RunEvery(kDrainingChannelCheckSeconds, [nodeType, drainingEntity]
	{
		auto &nodes = tlsNodeContextManager.GetRegistry(nodeType);
		const auto *draining = nodes.try_get<MuduoGrpcChannelPtr>(drainingEntity);
		if (draining == nullptr || !*draining || (*draining)->outstandingCalls() == 0)
		{
			nodes.destroy(drainingEntity);
		}
	});
}

void NodeConnector::ConnectToTcpNode(const NodeInfo &nodeInfo)
{
    auto &targetRegistry = tlsNodeContextManager.GetRegistry(nodeInfo.node_type());
    entt::entity createdId = entt::null;
    for (const auto &[entity, existing] : targetRegistry.view<NodeInfo>().each())
    {
        if (!NodeUtils::IsSameNode(existing.node_uuid(), nodeInfo.node_uuid())) continue;
        // 同实例的实体和 client 是稳定句柄，通信断开由原 TcpClient 重连，不重建业务引用。
        if (existing.node_id() != nodeInfo.node_id() || existing.zone_id() != nodeInfo.zone_id() ||
            existing.endpoint().ip() != nodeInfo.endpoint().ip() || existing.endpoint().port() != nodeInfo.endpoint().port())
        {
            LOG_ERROR << "Reject changed TCP identity or endpoint for existing uuid=" << nodeInfo.node_uuid();
            return;
        }
        if (const auto* existingClient = targetRegistry.try_get<RpcClientPtr>(entity); existingClient && *existingClient)
        {
            return;
        }
        // 同 UUID 已有入站目录实体时，只补出站通信能力，保留原实体和其他状态。
        targetRegistry.remove<RpcClientPtr>(entity);
        createdId = entity;
        break;
    }
    if (createdId == entt::null)
    {
        createdId = targetRegistry.create();
        targetRegistry.emplace<NodeInfo>(createdId, nodeInfo);
    }

	muduo::net::InetAddress remoteEndpoint(nodeInfo.endpoint().ip(), nodeInfo.endpoint().port());
	auto &client = targetRegistry.emplace<RpcClientPtr>(
		createdId,
		std::make_shared<RpcClient>(gNode->GetLoop(), remoteEndpoint, RpcClient::Readiness::kAfterHandshake));

	auto *rpcService = gNode->GetNodeRpcService();
	if (rpcService != nullptr)
	{
		client->registerService(rpcService);
	}
	else
	{
		LOG_WARN << "Node reply service is null, skip client registerService. node_type=" << gNode->GetNodeType();
	}
	client->setConnectionObserver([weakClient = std::weak_ptr<RpcClient>(client),
                                   selfNode = gNode->GetNodeInfo(), expectedPeer = nodeInfo](const muduo::net::TcpConnectionPtr& conn)
    {
        if (conn->connected())
        {
            NodeHandshakeManager::BeginHandshake(weakClient.lock(), selfNode, expectedPeer, conn);
        }
    });
	// 节点链路心跳(docs/design/muduo-rpc-channel.md §21):检测半开连接,读空闲满超时就关闭,交给 enableRetry 重连、再握手。
	// 对端的入站 RpcServer 由 Node::StartRpcServer 同样开启;两端必须都开。
	client->setLinkHeartbeat(kNodeLinkHeartbeat);
	client->connect();

	LOG_INFO << "Connecting to TCP node, Uuid: " << nodeInfo.node_uuid()
			 << ", IP: " << nodeInfo.endpoint().ip()
			 << ", Port: " << nodeInfo.endpoint().port()
			 << ", Entity: " << entt::to_integral(createdId);
}

void NodeConnector::ConnectToHttpNode(const NodeInfo &)
{
	// HTTP connection — extensible
}

void NodeConnector::ConnectAllNodes()
{
	const auto &serviceNodes = gNode->GetServiceDiscoveryManager().ServiceNodes();

	const auto &whitelist = gNode->GetTargetNodeTypeWhitelist();
	for (uint32_t nodeType = 0; nodeType < eNodeType_ARRAYSIZE; ++nodeType)
	{
		if (!whitelist.contains(nodeType))
			continue;

		for (const auto &serviceNode : serviceNodes.NodesOfType(nodeType))
		{
			// 按类型的建连准入(例如 gate 只连本 zone 子集里的路由服);没装准入的类型只看白名单。
			if (!gNode->AdmitsConnection(serviceNode))
				continue;
			if (NodeUtils::IsNodeTracked(nodeType, serviceNode))
				continue;

			ConnectToNode(serviceNode);
			LOG_TRACE << "Connected to node from ConnectAllNodes, type: " << nodeType
					  << ", node_id: " << serviceNode.node_id()
					  << ", uuid: " << serviceNode.node_uuid();
		}
	}
}
