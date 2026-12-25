#pragma once

#include "node/system/node/node_util.h"

class NodeConnector {
public:
	static void ConnectToNode(const NodeInfo& nodeInfo);
	static void ConnectToGrpcNode(const NodeInfo& nodeInfo);
	static void ConnectToTcpNode(const NodeInfo& nodeInfo);
	static void ConnectToHttpNode(const NodeInfo& nodeInfo);
	static void ConnectAllNodes();
	// 摘下节点实体上的 gRPC 通道,之后的选点不会再挑中它;还有在途调用时等它们都有结果再关(理由见实现处)。
	static void ReleaseGrpcChannel(uint32_t nodeType, entt::entity nodeEntity);
};