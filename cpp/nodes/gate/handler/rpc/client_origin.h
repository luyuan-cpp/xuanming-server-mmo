#pragma once

// 一条客户端连接的来源环境:公网来源地址与设备摘要(纯函数)。gate 在验签通过时各算一次存进会话,随 SessionDetails 交给业务服务
// 做风控比对(docs/design/jubaozhai-market.md §15.13:卖家异地换陌生新设备清零、买卖同网络或同设备互评不计分),自己不据此做判断。
//
// 单独成文件是为了在 routing_identity_test 里直接测(与 session_details_builder.h 同一做法)。

#include <cstring>
#include <string>

#include "muduo/net/InetAddress.h"
#include "network/accept_admission.h"
#include "utils/encode/sha256.h"

// inet_pton。放在 muduo 头之后:Windows 上 muduo 头已按正确顺序引入过 WinSock。
#ifdef _WIN32
#include <winsock2.h>
#include <ws2tcpip.h>
#else
#include <arpa/inet.h>
#endif

namespace gate_client_origin
{

// 地址写成可以直接比相等的文本:IPv4 是完整地址;IPv6 只留前 64 位、后 64 位清零(同一个家里每台设备的 IPv6 都不同,逐字比永远不等);
// IPv4 映射地址按 IPv4 算。不是公网地址返回空:那是代理、负载均衡或集群内的地址,后面可能有成千上万的人,不能当成玩家的网络。
inline std::string PublicAddressText(const muduo::net::InetAddress &address)
{
	const auto prefix = accept_admission::SourcePrefixOf(address);
	if (!prefix || !accept_admission::IsPublicSourcePrefix(*prefix))
	{
		return {};
	}
	if (!prefix->ipv6)
	{
		const std::string text = address.toIp(); // "203.0.113.9",或双栈套接字看到的 "::ffff:203.0.113.9"
		return text.substr(text.rfind(':') + 1); // 没有冒号时 npos + 1 = 0,取整串
	}
	struct sockaddr_in6 network = *reinterpret_cast<const struct sockaddr_in6 *>(address.getSockAddr());
	std::memset(network.sin6_addr.s6_addr + 8, 0, 8);
	return muduo::net::InetAddress(network).toIp();
}

// 玩家的公网来源地址,看不到时返回空。
// peer 是 TCP 对端。它自己就是公网地址时,客户端是直接连过来的,forwardedFor 是他自己写的,不看;
// 它是内网地址时隔着代理(小游戏的边缘 nginx),取代理写下的来源地址 forwardedFor(websocket::ForwardedFor,没校验过的文本)。
inline std::string PublicSourceAddress(const muduo::net::InetAddress &peer, const std::string &forwardedFor)
{
	if (const std::string direct = PublicAddressText(peer); !direct.empty())
	{
		return direct;
	}
	struct sockaddr_in v4{};
	v4.sin_family = AF_INET;
	if (::inet_pton(AF_INET, forwardedFor.c_str(), &v4.sin_addr) == 1)
	{
		return PublicAddressText(muduo::net::InetAddress(v4));
	}
	struct sockaddr_in6 v6{};
	v6.sin6_family = AF_INET6;
	if (::inet_pton(AF_INET6, forwardedFor.c_str(), &v6.sin6_addr) == 1)
	{
		return PublicAddressText(muduo::net::InetAddress(v6));
	}
	return {};
}

// 客户端自报的设备标识的摘要:SHA-256 前 16 字节的十六进制。没报返回空。业务只需要知道是不是同一台设备,用不着原文。
inline std::string DeviceDigest(const std::string &deviceId)
{
	return deviceId.empty() ? std::string{} : Sha256::HashToHex(deviceId).substr(0, 32);
}

} // namespace gate_client_origin
