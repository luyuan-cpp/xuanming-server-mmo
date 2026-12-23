#include "player_tip.h"

#include <map>
#include <mutex>
#include <string>
#include <utility>

#include "muduo/base/Logging.h"

#include "engine/core/metrics/metrics_registry.h"
#include "google/protobuf/descriptor.h"
#include "google/protobuf/message.h"
#include "proto/common/base/tip.pb.h"
#include "rpc/service_metadata/client_player_common_service_metadata.h"
#include "network/client_message_sender.h"
#include "table/code/tip/tip_faults.h"
#include "thread_context/ecs_context.h"

// Windows SDK 的同名宏会改写 protobuf 反射方法名,此处隔离宏污染。
#ifdef GetMessage
#undef GetMessage
#endif

namespace
{
	// (方法, 故障码) -> 次数。取值有界:方法是登记过的客户端方法,码是 Tip.xlsx 标了 fault 的码。
	// 只在回了故障码时写、抓取时读;加锁是为了不对调用线程做假设。
	std::mutex gFaultTipCountsMutex;
	std::map<std::pair<std::string, uint32_t>, uint64_t> gFaultTipCounts;

	void ObserveTip(const google::protobuf::MethodDescriptor &method, const uint32_t tipId)
	{
		if (!IsFaultTip(tipId))
		{
			return;
		}
		// 与热关停的 method 标签、Go 的 grpcstats.ShortMethod 同一个写法:服务短名/方法。只在故障时拼。
		const std::string methodLabel = std::string(method.service()->name()) + "/" + std::string(method.name());
		// 事件名与 Go 的 serverbase.EventInbandFault 相同:日志检索与告警认这个字符串,改它等于改对外契约。
		LOG_ERROR << "rpc_inband_fault method=" << methodLabel << " code=" << tipId;
		std::lock_guard lock(gFaultTipCountsMutex);
		++gFaultTipCounts[{methodLabel, tipId}];
	}

	// 应答的 error_message.id,字段契约与 scene_handler.cpp 的 WriteRejectTip 相同(player_service_interface.h)。
	// 没有这个字段(Empty)或没填时是 0。
	uint32_t ReplyTipId(const google::protobuf::Message &response)
	{
		const auto *tipField = response.GetDescriptor()->FindFieldByName("error_message");
		if (tipField == nullptr || tipField->is_repeated() || tipField->message_type() != TipInfoMessage::descriptor())
		{
			return 0;
		}
		const auto *tip = google::protobuf::DynamicCastMessage<TipInfoMessage>(
			&response.GetReflection()->GetMessage(response, tipField));
		return tip == nullptr ? 0 : tip->id();
	}
} // namespace

void PlayerTipSystem::SendToPlayer(entt::entity player, uint32_t tipId, const StringVector &strParam)
{
	ObserveTip(*SceneClientPlayerCommonSendTipToClientMethod, tipId);

	TipInfoMessage message;
	message.set_id(tipId);
	for (const auto &param : strParam)
	{
		*message.mutable_parameters()->Add() = param;
	}

	SendToPlayerClient(SceneClientPlayerCommonSendTipToClientMessageId, message, player);
}

void PlayerTipSystem::SendToPlayer(const Guid playerId, const uint32_t tipId, const StringVector &strParam)
{
	auto playerIt = tlsEcs.playerList.find(playerId);
	if (playerIt == tlsEcs.playerList.end())
	{
		return;
	}

	SendToPlayer(playerIt->second, tipId, strParam);
}

void PlayerTipSystem::ObserveReplyTip(const google::protobuf::MethodDescriptor &method, const google::protobuf::Message &response)
{
	ObserveTip(method, ReplyTipId(response));
}

void PlayerTipSystem::WriteMetrics(prometheus_text::Writer &writer)
{
	// 与 Go 的 serverbase 同名同义(rpc_inband_fault_total),一条查询同时覆盖两边;这里的码只有 tip 一套,不带 source 标签。
	writer.BeginFamily("rpc_inband_fault_total",
					   "Tip codes this scene node sent to players that Tip.xlsx marks as internal server faults, by client method "
					   "(replies under the requested method, pushes under SceneClientPlayerCommon/SendTipToClient) and code; "
					   "same events as the rpc_inband_fault log lines.",
					   prometheus_text::MetricType::kCounter);
	std::lock_guard lock(gFaultTipCountsMutex);
	for (const auto &[methodAndCode, count] : gFaultTipCounts)
	{
		const std::string code = std::to_string(methodAndCode.second);
		writer.Sample({{"method", methodAndCode.first}, {"code", code}}, count);
	}
}

void PlayerTipSystem::RegisterMetrics()
{
	if (!GlobalMetricsRegistry().Register("rpc_inband_fault", &PlayerTipSystem::WriteMetrics))
	{
		LOG_ERROR << "[Metrics] collector rpc_inband_fault is already registered";
	}
}
