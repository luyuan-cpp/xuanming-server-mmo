#include "player/system/content_guard_client.h"

#include <cstddef>
#include <utility>
#include <vector>

#include "muduo/base/Logging.h"
#include "muduo/net/EventLoop.h"

#include "core/network/grpc_client_call.h"
#include "grpc_client/content_guard/content_guard_grpc_client.h"
#include "network/node_utils.h"		  // SendableGrpcNodes
#include "proto/common/base/node.pb.h"	 // ContentGuardNodeService
#include "thread_context/node_context_manager.h"
#include "utils/random/random.h"
#include <node_config_manager.h>

namespace
{
	// 能发的内容安全节点里随机挑一个(SendableGrpcNodes:有 READY 只挑 READY,没有再挑 IDLE / CONNECTING)。
	// 不只认 READY:content_guard 换连接(MaxConnectionAge 约 15 分钟)后通道回 IDLE,只认 READY 会让那一刻的改名
	// 白白回「服务不可用」;IDLE / CONNECTING 上的调用排在通道上连上即发。TRANSIENT_FAILURE 的通道仍不挑:发出去也是立即失败。
	// 内容安全是全服一份、多副本,任一副本都行,不比对 zone。
	entt::entity PickContentGuardNode()
	{
		const auto sendable = SendableGrpcNodes(tlsNodeContextManager.GetRegistry(common::base::ContentGuardNodeService));
		if (sendable.empty())
		{
			return entt::null;
		}
		return sendable[tlsRandom.Rand<std::size_t>(0, sendable.size() - 1)];
	}

	bool DefaultSend(const content_guard::CheckTextRequest &request, ContentGuardClient::Done done)
	{
		// 只有本机配置才为真;K8s 的 node-config 不写这一键。
		const bool optional = tlsNodeConfigManager.GetBaseDeployConfig().content_guard_optional();
		const entt::entity node = PickContentGuardNode();
		if (node == entt::null)
		{
			auto *loop = muduo::net::EventLoop::getEventLoopOfCurrentThread();
			if (!optional || loop == nullptr)
			{
				return false;
			}
			// 本机没起内容安全:不送检,按通过处理。回调排到本轮之后,保持「不在 Check 的调用栈里同步调用」。
			LOG_ERROR << "[ContentGuard] no sendable content guard node and ContentGuard.Optional is true: passing the text UNCHECKED"
					  << " (local development only): scene=" << static_cast<int>(request.scene());
			loop->queueInLoop([done = std::move(done)]()
			{
				ContentGuardClient::Result passed;
				passed.verdict = ContentGuardClient::Verdict::kPass;
				done(passed);
			});
			return true;
		}
		content_guard::SendContentGuardCheckText(
			tlsNodeContextManager.GetRegistry(common::base::ContentGuardNodeService), node, request,
			[scene = static_cast<int>(request.scene()), optional, done = std::move(done)](
				const GrpcCallOutcome &outcome, const content_guard::CheckTextResponse *reply)
			{
				if (!outcome.ok())
				{
					// 只记场景与状态码,不记被检文字。
					LOG_ERROR << "[ContentGuard] check failed, "
							  << (optional ? "passing the text UNCHECKED because ContentGuard.Optional is true" : "treating the text as unusable")
							  << ": scene=" << scene << " grpc_code=" << outcome.code << " message=" << outcome.message;
				}
				done(ContentGuardClient::ApplyOptional(ContentGuardClient::FromReply(outcome.ok(), reply), optional));
			});
		return true;
	}

	ContentGuardClient::SendFn gSendFn = &DefaultSend;
} // namespace

bool ContentGuardClient::Check(content_guard::TextScene scene, uint64_t playerId, const std::string &text, Done done)
{
	content_guard::CheckTextRequest request;
	request.set_scene(scene);
	request.set_text(text);
	request.set_player_id(playerId);
	return gSendFn(request, std::move(done));
}

ContentGuardClient::Result ContentGuardClient::FromReply(bool callOk, const content_guard::CheckTextResponse *reply)
{
	Result result;
	if (!callOk || reply == nullptr)
	{
		result.verdict = Verdict::kUnavailable;
		return result;
	}
	result.category = static_cast<uint32_t>(reply->category());
	switch (reply->verdict())
	{
	case content_guard::TEXT_VERDICT_PASS:
		result.verdict = Verdict::kPass;
		return result;
	case content_guard::TEXT_VERDICT_MASKED:
		if (!reply->masked_text().empty())
		{
			result.verdict = Verdict::kMasked;
			result.maskedText = reply->masked_text();
			return result;
		}
		break;
	default:
		break;
	}
	result.verdict = Verdict::kReject;
	return result;
}

ContentGuardClient::Result ContentGuardClient::ApplyOptional(Result result, bool optional)
{
	if (optional && result.verdict == Verdict::kUnavailable)
	{
		result.verdict = Verdict::kPass;
	}
	return result;
}

void ContentGuardClient::SetTransportForTest(SendFn send)
{
	gSendFn = (send == nullptr) ? &DefaultSend : send;
}
