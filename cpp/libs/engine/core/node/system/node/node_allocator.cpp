#include "node_allocator.h"
#include "node/system/node/client_endpoint.h"
#include "node_id_selection.h"
#include <muduo/base/Logging.h>
#include <muduo/net/InetAddress.h>
#include "node.h"
#include "node/system/etcd/etcd_manager.h"
#include "node/system/etcd/etcd_helper.h"
#include "muduo_grpc/address.h"
#include <network/node_utils.h>
#include <node_config_manager.h>
#include <thread_context/redis_manager.h>
#include <core/utils/id/snow_flake.h>

#include <cstdlib>
#include <string>

#ifdef _WIN32
#include <WinSock2.h>
#pragma comment(lib, "ws2_32.lib")
#else
#include <sys/socket.h>
#include <netinet/in.h>
#include <arpa/inet.h>
#include <unistd.h>
#endif

uint32_t tryPortId{0};

std::unordered_set<uint32_t>& NodeAllocator::lostIds()
{
	static std::unordered_set<uint32_t> ids;
	return ids;
}

void NodeAllocator::RecordLostId(uint32_t id)
{
	lostIds().insert(id);
}

std::unordered_set<uint32_t>& NodeAllocator::allocatedIds()
{
	static std::unordered_set<uint32_t> ids;
	return ids;
}

void NodeAllocator::RecordAllocatedIds(std::string_view allocationPrefix, const std::vector<std::string_view> &allocatedKeys)
{
	static constexpr uint32_t kMaxNodeId = static_cast<uint32_t>(kNodeMask);
	std::unordered_set<uint32_t> ids;
	for (const auto key : allocatedKeys)
	{
		if (const auto id = node_id_selection::ParseAllocatedId(allocationPrefix, key, kMaxNodeId))
		{
			ids.insert(*id);
		}
	}
	LOG_INFO << "Node-id allocation conflict: " << ids.size() << " ids of this node type are allocated cluster-wide;"
			 << " the next attempt skips them";
	allocatedIds() = std::move(ids);
}

void NodeAllocator::SelectNodeId()
{
	const uint32_t nodeType = gNode->GetNodeType();
	LOG_INFO << "Acquiring node ID for node type: " << nodeType;

	// 选最小空闲号,再由分配键的 PutIfAbsent CAS 保证同类型全服唯一。已占的号有三个来源:
	//   * 发现快照里的同类节点:只是本节点看得到的那部分(zone-scoped 类型只看本 zone,battle 只看自己的键),
	//     第一次选号时也只有它;
	//   * 本次启动输掉 CAS 的号:冷启动时快照可能落后 watch 数百毫秒,不合入会反复撞同一个号;
	//   * CAS 失败时读回的全服分配清单(RecordAllocatedIds):多 zone 部署里第一次多半撞上别的 zone 的号,
	//     有了清单下一次就直接跳过,不再逐个去撞(docs/design/connection-fanout-subsetting-20261106.md §3.4)。
	// 号空出来之后照样能被重新用上:快照与清单都会更新,lostIds 只在本次启动内有效。
	std::unordered_set<uint32_t> usedIds;
	for (const auto &node : gNode->GetServiceDiscoveryManager().ServiceNodes().NodesOfType(nodeType))
	{
		usedIds.insert(node.node_id());
	}
	usedIds.insert(lostIds().begin(), lostIds().end());
	usedIds.insert(allocatedIds().begin(), allocatedIds().end());

	static constexpr uint32_t kMaxNodeId = static_cast<uint32_t>(kNodeMask);
	const auto nextNodeId = node_id_selection::SmallestFreeId(usedIds, kMaxNodeId);
	if (!nextNodeId)
	{
		LOG_FATAL << "No available node ID (max " << kMaxNodeId << ")";
		throw std::runtime_error("Node ID space exhausted");
	}

	gNode->MutableNodeInfo().set_node_id(*nextNodeId);
}

bool IsGateNodeType(uint32_t type)
{
	return type == eNodeType::GateNodeService;
}

namespace
{
// 把 address 绑给一个临时套接字,试完就关。绑得上说明它是本机的地址,而且没有套接字在监听这个端口。
bool CanBind(const muduo::net::InetAddress &address)
{
#ifdef _WIN32
	SOCKET sock = ::socket(AF_INET, SOCK_STREAM, IPPROTO_TCP);
	if (sock == INVALID_SOCKET)
	{
		return false;
	}
	// Windows 的 SO_REUSEADDR 允许绑上同一账号别的进程正在监听的端口,绑得上说明不了什么。独占绑定只要有套接字占着就失败,
	// 绑在单个地址上的监听也认得出;进程死后留下的 TIME_WAIT 不算占着(两条都在 Windows 11 上用真实套接字试过)。
	constexpr int kProbeOption = SO_EXCLUSIVEADDRUSE;
#else
	int sock = ::socket(AF_INET, SOCK_STREAM, IPPROTO_TCP);
	if (sock < 0)
	{
		return false;
	}
	// Linux 的 SO_REUSEADDR 只放过 TIME_WAIT,有套接字在监听照样绑不上。
	constexpr int kProbeOption = SO_REUSEADDR;
#endif

	int optval = 1;
	::setsockopt(sock, SOL_SOCKET, kProbeOption,
				 reinterpret_cast<const char *>(&optval), sizeof(optval));

	const bool bound = (::bind(sock, address.getSockAddr(), sizeof(sockaddr_in)) == 0);
#ifdef _WIN32
	::closesocket(sock);
#else
	::close(sock);
#endif
	return bound;
}
} // namespace

bool NodeAllocator::IsLocalPortAvailable(uint16_t port)
{
	return CanBind(muduo::net::InetAddress(port)); // 通配地址
}

bool NodeAllocator::IsLocalAddress(const std::string &ip)
{
	// 先校验:muduo 的 InetAddress 遇到非法 IP(如主机名)会落成 0.0.0.0,那样总是绑得上。端口 0 由系统挑一个空闲的。
	return muduo_grpc::IsCanonicalIpv4(ip) && CanBind(muduo::net::InetAddress(ip, 0));
}

bool NodeAllocator::RenewalsStopped(const etcdserverpb::LeaseTimeToLiveResponse &lease, uint32_t keepAliveIntervalSeconds)
{
	constexpr int64_t kToleratedMissedRenewals = 3;
	// ttl 不大于 0:租约已经不在,或者马上到期,没有可撤的。
	return lease.ttl() > 0 && lease.grantedttl() - lease.ttl() > kToleratedMissedRenewals * keepAliveIntervalSeconds;
}

void NodeAllocator::ReclaimDeadRegistrationsOnThisHost()
{
	if (!IsLocalAddress(GetNodeInfo().endpoint().ip()))
	{
		return; // 在这里看端口,说明不了共用这个 IP 的别的容器
	}
	const std::string portPrefix = gNode->GetEtcdManager().MakeNodePortEtcdPrefix(GetNodeInfo());
	EtcdHelper::ReadPrefix(portPrefix, [portPrefix](std::optional<etcdserverpb::TxnResponse> reply)
	{
		if (!reply || reply->responses_size() != 1)
		{
			return; // 读不到就不撤,下一次再读
		}
		for (const auto &claim : reply->responses(0).response_range().kvs())
		{
			constexpr uint32_t kMaxPort = 65535;
			// 与分配键同一种键形:前缀之后是一个十进制数。
			const auto port = node_id_selection::ParseAllocatedId(portPrefix, claim.key(), kMaxPort);
			if (!port || claim.lease() <= 0 || claim.lease() == gNode->GetLeaseId())
			{
				continue;
			}
			// 先查租约、后试端口:还在续约的进程可能正要监听,试绑占住端口的那一瞬间会让它绑定失败、直接退出。
			EtcdHelper::QueryLease(claim.lease(), [port = static_cast<uint16_t>(*port)](std::optional<etcdserverpb::LeaseTimeToLiveResponse> lease)
			{
				if (!lease || !RenewalsStopped(*lease, tlsNodeConfigManager.GetBaseDeployConfig().keep_alive_interval()) ||
					!IsLocalPortAvailable(port))
				{
					return;
				}
				std::string keys;
				for (const auto &key : lease->keys())
				{
					keys += " " + key;
				}
				LOG_WARN << "Revoking lease " << lease->id() << ", left behind by a process that is gone: it was last renewed "
						 << lease->grantedttl() - lease->ttl() << "s ago and nothing on this host listens on its port " << port
						 << ". Keys on the lease:" << keys;
				EtcdHelper::RevokeLeaseAndCleanup(lease->id());
			});
		}
	});
}

uint32_t AllocatePortInRange(const std::unordered_set<uint32_t> &usedPorts,
							 uint32_t minPort, uint32_t maxPort, uint32_t tryPortId)
{
	// Scan from tryPortId to maxPort first
	for (uint32_t port = tryPortId; port <= maxPort; ++port)
	{
		if (usedPorts.find(port) == usedPorts.end() && NodeAllocator::IsLocalPortAvailable(static_cast<uint16_t>(port)))
		{
			return port;
		}
	}

	// Wrap around from minPort to tryPortId - 1
	for (uint32_t port = minPort; port < tryPortId; ++port)
	{
		if (usedPorts.find(port) == usedPorts.end() && NodeAllocator::IsLocalPortAvailable(static_cast<uint16_t>(port)))
		{
			return port;
		}
	}

	return 0; // No available port
}

bool NodeAllocator::AcquireNodePort()
{
	ReclaimDeadRegistrationsOnThisHost();

	const auto &existingNodes = gNode->GetServiceDiscoveryManager().ServiceNodes().NodesOfType(gNode->GetNodeType());

	// Port layout (TCP + 30000 = gRPC, non-overlapping):
	//
	//   Gate   TCP: 10000-19999   gRPC: 40000-49999
	//   Other  TCP: 20000-35535   gRPC: 50000-65535
	//
	// Protocol isolation: TCP and gRPC ranges never intersect.
	// IP isolation:       only same-IP ports are excluded.
	// Range convention:   see port → know node role + firewall rules.
	constexpr uint32_t kGrpcPortOffset = 30000;

	// Only exclude ports from nodes on the SAME IP — nodes on different
	// machines can safely reuse the same port numbers.
	//
	// 还要排除自己:端口注册成功后 etcd watch 会把本节点自己 fan 回这份快照,而
	// EtcdService::AcquirePortWithRetry() 在"等待到期后重查权威"的分支里会再跑一次。
	// 不排除自己的话,重跑时会把自己刚注册的端口当成别人占用的 —— 扫描路径会莫名
	// 其妙换一个端口(etcd 里的端口从此和第一次注册的劈叉),预设端口路径则会永远
	// 失败重试。
	const auto &localIp = GetNodeInfo().endpoint().ip();
	const auto &selfUuid = GetNodeInfo().node_uuid();
	std::unordered_set<uint32_t> usedPorts;
	for (const auto &node : existingNodes)
	{
		if (node.endpoint().ip() != localIp)
		{
			continue;
		}

		if (!selfUuid.empty() && node.node_uuid() == selfUuid)
		{
			continue;
		}

		usedPorts.insert(node.endpoint().port());
	}

	uint32_t assignedPort = 0;

	// 显式配置优先于自动扫描:InitRpcServer() 若从 RPC_PORT / NODE_PORT 读到了端口,
	// 这里就以它为准,只做可用性校验,不再扫区间。
	//
	// 这条分支是必需的而不是锦上添花:K8s 的 Deployment / Fleet 用同一个值同时声明
	// containerPort 和 Service 的 targetPort,进程要是自作主张换一个端口,Service 就会
	// 把流量转发到一个没人监听的端口上;而日志里偏偏还留着一行
	// "Node port from environment: <预设值>",排查时极具误导性。
	//
	// 刻意 fail-closed:预设端口拿不到就返回 false 让调用方退避重试,绝不静默回落到
	// 扫描区间 —— 回落等于把"我按你指定的端口起"悄悄变成"我随便挑了一个",
	// 正是这次要修的病。
	const uint32_t presetPort = GetNodeInfo().endpoint().port();
	if (presetPort != 0)
	{
		if (usedPorts.find(presetPort) != usedPorts.end())
		{
			// 登记它的进程要是已经不在了,开头的 ReclaimDeadRegistrationsOnThisHost 会撤销它的租约,下一轮重试时它就不在快照里了。
			LOG_ERROR << "Preset RPC port " << presetPort
					  << " is already registered in etcd for ip=" << localIp
					  << "; nothing published to etcd, caller must retry";
			return false;
		}

		if (!IsLocalPortAvailable(static_cast<uint16_t>(presetPort)))
		{
			LOG_ERROR << "Preset RPC port " << presetPort
					  << " is not bindable on this host"
					  << "; nothing published to etcd, caller must retry";
			return false;
		}

		assignedPort = presetPort;
		LOG_INFO << "Using preset RPC port from environment: " << assignedPort;
	}
	// Ops convention: Gate and non-Gate nodes use separate TCP ranges so
	// that port numbers alone reveal the node role.  Firewall / LB rules
	// can target each range independently.
	//
	//   Gate   TCP: 10000-19999   gRPC: 40000-49999
	//   Other  TCP: 20000-35535   gRPC: 50000-65535
	//
	// Protocol isolation comes from the +30000 offset, not the ranges;
	// the ranges are purely an operational convenience.
	else if (IsGateNodeType(GetNodeInfo().node_type()))
	{
		constexpr uint32_t GATE_MIN = 10000;
		constexpr uint32_t GATE_MAX = 19999;
		if (tryPortId < GATE_MIN || tryPortId > GATE_MAX)
		{
			tryPortId = GATE_MIN;
		}
		assignedPort = AllocatePortInRange(usedPorts, GATE_MIN, GATE_MAX, tryPortId);
		LOG_INFO << "Assigned Gate TCP port: " << assignedPort;
	}
	else
	{
		constexpr uint32_t OTHER_MIN = 20000;
		constexpr uint32_t OTHER_MAX = 65535 - kGrpcPortOffset; // 35535
		if (tryPortId < OTHER_MIN || tryPortId > OTHER_MAX)
		{
			tryPortId = OTHER_MIN;
		}
		assignedPort = AllocatePortInRange(usedPorts, OTHER_MIN, OTHER_MAX, tryPortId);
		LOG_INFO << "Assigned TCP port: " << assignedPort;
	}

	if (assignedPort == 0)
	{
		// fail-closed:绝不把 port=0 写进 NodeInfo 再注册到 etcd。
		// 旧实现照样 set_port(0) + RegisterNodePort(),于是这个节点会以
		// "endpoint=ip:0" 出现在服务发现里,别的节点拿着 0 端口去连,只会得到
		// 一串无法解释的连接失败,而且该节点仍然占着一个 node_id。
		LOG_ERROR << "No available RPC port found (TryPortId was " << tryPortId
				  << "); nothing published to etcd, caller must retry";
		tryPortId = 0; // 下轮从区间头重扫
		return false;
	}

	// 扫描游标只在真的扫过区间时才推进。预设端口路径没参与扫描,推进它只会让同机
	// 下一个节点无缘无故跳过一段区间。
	if (presetPort == 0)
	{
		tryPortId = assignedPort + 1;
	}

	gNode->MutableNodeInfo().mutable_endpoint()->set_port(assignedPort);

	// gRPC port = TCP port + 30000 (deterministic, separate range).
	//
	// 注册了 gRPC 服务的节点(battle / match 这类只靠 gRPC 被调用的节点),gRPC 端口拿不到
	// 必须与预设 TCP 端口同样 fail-closed:以前这里只打一条 ERROR 就带着空 grpc_endpoint
	// 发布到 etcd,节点"活着"却没人连得上 —— gate 循环报 "grpc_endpoint is empty",
	// match 因 battle 池为空永远不凑单(2026-09-04 实测:杀掉 battle 后立刻重拉,旧进程的
	// 50100 还没释放,新进程就这样带病注册了)。改为不发布、让调用方退避重试:预设端口
	// 会等到端口释放,扫描路径则因游标已推进而换下一个 TCP/gRPC 端口对。
	if (gNode->HasGrpcServices())
	{
		const uint32_t grpcPort = assignedPort + kGrpcPortOffset;
		if (!IsLocalPortAvailable(static_cast<uint16_t>(grpcPort)))
		{
			LOG_ERROR << "gRPC port " << grpcPort << " (TCP " << assignedPort
					  << " + " << kGrpcPortOffset << ") not available"
					  << "; nothing published to etcd, caller must retry";
			// 把 TCP 端口退回本轮之前的值:扫描路径要保持 0(下轮继续扫),
			// 否则重试时会把刚挑到的端口误当成"预设端口"死等。
			gNode->MutableNodeInfo().mutable_endpoint()->set_port(presetPort);
			return false;
		}
		gNode->MutableNodeInfo().mutable_grpc_endpoint()->set_ip(GetNodeInfo().endpoint().ip());
		gNode->MutableNodeInfo().mutable_grpc_endpoint()->set_port(grpcPort);
		LOG_INFO << "Assigned gRPC port: " << grpcPort
				 << " (TCP " << assignedPort << " + " << kGrpcPortOffset << ")";
	}

	// 小游戏客户端的 WebSocket 地址(docs/design/minigame-websocket-gate.md W7):端口到这里才是终值。
	// 基地址已在 Node::InitClientEndpoint 校验过;没注入 CLIENT_WS_BASE_URL(不接小游戏,或不是 gate / battle)时写空串。
	{
		std::string wsBaseUrl;
		std::string wsError;
		const client_endpoint::EnvLookup env = [](const char *name) -> const char *
		{ return std::getenv(name); };
		(void)client_endpoint::ParseWsBaseUrl(env, wsBaseUrl, wsError);
		const std::string wsUrl = client_endpoint::BuildWsUrl(wsBaseUrl, GetNodeInfo().endpoint());
		gNode->MutableNodeInfo().set_client_ws_url(wsUrl);
		if (!wsUrl.empty())
		{
			LOG_INFO << "Client WebSocket URL: " << wsUrl;
		}
	}

	LOG_INFO << "NodeType: " << gNode->GetNodeType()
			 << " IP: " << GetNodeInfo().endpoint().ip()
			 << " Port: " << assignedPort;

	return true;
}
