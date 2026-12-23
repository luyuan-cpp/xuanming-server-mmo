// 回给玩家的 tip 码的故障定性(PlayerTipSystem,docs/design/tip-code-axis.md §2.13)。
//
// 分类只来自 Tip.xlsx 的 fault 列(生成的 table/code/tip/tip_faults.h):故障码计数,业务拒绝和码 0 不计。
// 应答走 ObserveReplyTip(scene_handler.cpp 的派发入口在序列化之前调它),推送走 SendToPlayer;
// 两条路都看 rpc_inband_fault_total 的读数。计数是进程级的,别的用例也可能加过,所以只比前后差值。

#include <gtest/gtest.h>

#include <algorithm>
#include <cstdint>
#include <functional>
#include <sstream>
#include <string>
#include <string_view>

#include "engine/core/metrics/prometheus_text.h"
#include "player/system/player_tip.h"
#include "proto/common/base/empty.pb.h"
#include "proto/scene/player_bag.pb.h"
#include "rpc/service_metadata/client_player_common_service_metadata.h"
#include "table/code/tip/tip_faults.h"
#include "table/proto/tip/common_error_tip.pb.h"
#include "thread_context/ecs_context.h"

namespace
{
	// 回应答用 GetBag:它的应答带 TipInfoMessage error_message,与所有非 Empty 应答一样。
	constexpr std::string_view kGetBagLabel = "SceneBagClientPlayer/GetBag";
	constexpr std::string_view kPushLabel = "SceneClientPlayerCommon/SendTipToClient";

	std::string Labels(std::string_view method, uint32_t code)
	{
		return "{method=\"" + std::string(method) + "\",code=\"" + std::to_string(code) + "\"}";
	}

	// rpc_inband_fault_total 的读数:labels 是完整标签串时只取这一条序列(还没有这条序列时是 0),为空时取全部序列之和。
	uint64_t FaultCount(const std::string &labels = "")
	{
		prometheus_text::Writer writer;
		PlayerTipSystem::WriteMetrics(writer);
		const std::string prefix = "rpc_inband_fault_total" + (labels.empty() ? std::string("{") : labels + " ");
		std::istringstream lines(writer.Text());
		uint64_t total = 0;
		for (std::string line; std::getline(lines, line);)
		{
			if (line.starts_with(prefix))
			{
				total += std::stoull(line.substr(line.rfind(' ') + 1));
			}
		}
		return total;
	}

	GetBagResponse ReplyWithTip(uint32_t tipId)
	{
		GetBagResponse response;
		response.mutable_error_message()->set_id(tipId);
		return response;
	}

	// 用完即销毁的玩家实体。没有会话快照,SendToPlayer 推不出去(静默跳过),但定性在推送之前已经做完。
	struct ScopedPlayer
	{
		entt::entity entity{tlsEcs.actorRegistry.create()};
		~ScopedPlayer() { tlsEcs.actorRegistry.destroy(entity); }
	};
} // namespace

// 下面几条用例拿 1003 当故障码、1006 当业务拒绝。有人翻转这两个码的 fault 列时先在这里失败,
// 而不是让下面的用例看起来像计数坏了。表要二分查找,必须严格升序。
TEST(PlayerTipFault, FaultTableComesFromTipXlsx)
{
	EXPECT_TRUE(std::ranges::adjacent_find(kFaultTipIds, std::ranges::greater_equal{}) == kFaultTipIds.end())
		<< "kFaultTipIds 必须严格升序";
	EXPECT_TRUE(IsFaultTip(kServiceUnavailable));
	EXPECT_FALSE(IsFaultTip(kFeatureUnavailable));
	EXPECT_FALSE(IsFaultTip(kSuccess));
	EXPECT_FALSE(IsFaultTip(0));
}

TEST(PlayerTipFault, ReplyWithFaultTipIsCounted)
{
	const auto *getBag = SceneBagClientPlayer::descriptor()->FindMethodByName("GetBag");
	ASSERT_NE(nullptr, getBag);
	const std::string labels = Labels(kGetBagLabel, kServiceUnavailable);
	const uint64_t before = FaultCount(labels);

	PlayerTipSystem::ObserveReplyTip(*getBag, ReplyWithTip(kServiceUnavailable));

	EXPECT_EQ(before + 1, FaultCount(labels));
}

TEST(PlayerTipFault, ReplyWithBusinessRejectionIsNotCounted)
{
	const auto *getBag = SceneBagClientPlayer::descriptor()->FindMethodByName("GetBag");
	ASSERT_NE(nullptr, getBag);
	const uint64_t before = FaultCount();

	PlayerTipSystem::ObserveReplyTip(*getBag, ReplyWithTip(kFeatureUnavailable));

	EXPECT_EQ(before, FaultCount());
	EXPECT_EQ(0u, FaultCount(Labels(kGetBagLabel, kFeatureUnavailable)));
}

// 码 0:成功不创建 error_message、显式写 0,以及根本没有这个字段的 Empty 应答。
TEST(PlayerTipFault, ReplyWithTipZeroIsNotCounted)
{
	const auto *getBag = SceneBagClientPlayer::descriptor()->FindMethodByName("GetBag");
	ASSERT_NE(nullptr, getBag);
	const uint64_t before = FaultCount();

	PlayerTipSystem::ObserveReplyTip(*getBag, GetBagResponse{});
	PlayerTipSystem::ObserveReplyTip(*getBag, ReplyWithTip(0));
	PlayerTipSystem::ObserveReplyTip(*getBag, Empty{});

	EXPECT_EQ(before, FaultCount());
}

// 推送与应答同一个口径,方法记推送方法本身。
TEST(PlayerTipFault, PushedTipsAreClassifiedLikeReplies)
{
	ASSERT_EQ(std::string(kPushLabel), std::string(SceneClientPlayerCommonSendTipToClientMethod->service()->name()) + "/" +
											std::string(SceneClientPlayerCommonSendTipToClientMethod->name()));
	const ScopedPlayer player;
	const std::string faultLabels = Labels(kPushLabel, kServiceUnavailable);
	const uint64_t faultBefore = FaultCount(faultLabels);

	PlayerTipSystem::SendToPlayer(player.entity, kServiceUnavailable, {});
	EXPECT_EQ(faultBefore + 1, FaultCount(faultLabels));

	const uint64_t before = FaultCount();
	PlayerTipSystem::SendToPlayer(player.entity, kFeatureUnavailable, {});
	PlayerTipSystem::SendToPlayer(player.entity, 0, {});
	EXPECT_EQ(before, FaultCount());
}
