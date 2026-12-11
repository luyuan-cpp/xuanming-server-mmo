#include <gtest/gtest.h>

#include <cstddef>
#include <cstdint>
#include <optional>
#include <set>
#include <vector>

#include "muduo_grpc/channel.h"  // ConnectivityState 的枚举项;node_utils.h 只前向声明了枚举
#include "network/node_utils.h"

// ---------------------------------------------------------------------------
// scene_manager_selector_test —— SceneManager 实例选择(node_utils.h 的 scene_manager_selector::Pick)。
//
// 旧 GetSceneManagerEntity 是 playerId % 已注册实例数,不看通道状态:
//   1) 某个实例崩溃后,它的 etcd 租约 60s 内仍在注册表里,约 1/N 的换图请求打到死实例;
//   2) 当时的 PlayerId(bwmarrin 布局,2026-11-12 已删)低 9 位是毫秒内序号、大多为 0,实例数为 2 / 4 时
//      几乎所有玩家都落在第 0 个实例。
// 新规则只在"有更好的选择"时避开坏通道,底线不变:候选非空就一定挑出一个,null 只留给空表
// (调用方拿到 null 走的立即失败分支比"挑一个坏实例、让那次调用失败"更伤,见 node_utils.cpp)。
// 选择规则拆成纯函数,这里直接喂 (实体, 通道状态) 表,不起 gRPC;通道状态为 std::nullopt 表示实体没挂通道。
// SelectSceneManagerEntity 本身只是"从注册表拼候选表 + GetState(true) + 兜底告警节流"的薄适配,不在本文件覆盖。
// ---------------------------------------------------------------------------

namespace
{
	using muduo_grpc::ConnectivityState;
	using scene_manager_selector::Candidate;
	using scene_manager_selector::Pick;

	const entt::entity kNullEntity = entt::null;
	const uint64_t kNone = entt::to_integral(kNullEntity);

	entt::entity Instance(uint64_t id)
	{
		return static_cast<entt::entity>(id);
	}

	// 比整数而不是比 entt::entity:失败时 gtest 能打印出实例号。
	uint64_t Picked(const std::vector<Candidate> &candidates, Guid playerId)
	{
		return entt::to_integral(Pick(candidates, playerId));
	}

	// 按旧 PlayerId 的 bwmarrin 布局(41 位毫秒 | 13 位 node | 9 位 step)拼号。这种布局 2026-11-12 已删,
	// 现在的 player_id 由发号器发、没有位布局(AGENTS.md §7 第 1 条);这里留着它当最坏输入:低 9 位全是 0,
	// 直接取模会全压到第 0 个实例。
	Guid MakePlayerId(uint64_t millis, uint64_t node, uint64_t step)
	{
		return (millis << 22) | (node << 9) | step;
	}

	// 一批"低频建角"的玩家号:各在不同毫秒、step 都是 0 —— 旧实现取模会全压到第 0 个实例的那种形状。
	std::vector<Guid> LowRatePlayerIds(std::size_t count)
	{
		std::vector<Guid> ids;
		ids.reserve(count);
		for (std::size_t i = 0; i < count; ++i)
		{
			ids.push_back(MakePlayerId(/*millis=*/2'592'000'000ull + i * 7919ull, /*node=*/5, /*step=*/0));
		}
		return ids;
	}

	constexpr std::size_t kPlayerCount = 300;
} // namespace

TEST(SceneManagerSelector, EmptyCandidateListPicksNothing)
{
	// 空表是唯一返回 null 的情形(注册表里一个 SceneManager 都没有),与旧实现相同。
	EXPECT_EQ(Picked({}, MakePlayerId(1000, 1, 0)), kNone);
	for (const Guid playerId : LowRatePlayerIds(kPlayerCount))
	{
		EXPECT_EQ(Picked({}, playerId), kNone);
	}
}

TEST(SceneManagerSelector, AllReadySpreadsPlayersOverEveryInstanceAndIsDeterministic)
{
	const std::vector<Candidate> candidates{
		{Instance(1), ConnectivityState::kReady},
		{Instance(2), ConnectivityState::kReady},
		{Instance(3), ConnectivityState::kReady},
	};
	std::size_t hits[4]{};
	for (const Guid playerId : LowRatePlayerIds(kPlayerCount))
	{
		const uint64_t first = Picked(candidates, playerId);
		ASSERT_GE(first, 1u);
		ASSERT_LE(first, 3u);
		EXPECT_EQ(Picked(candidates, playerId), first) << "同一输入必须得到同一实例";
		++hits[first];
	}
	// 期望各 100 个;60 是均匀分布下约 5 个标准差之外,只有打散失效才会跌破。
	EXPECT_GE(hits[1], 60u);
	EXPECT_GE(hits[2], 60u);
	EXPECT_GE(hits[3], 60u);
}

TEST(SceneManagerSelector, TwoInstancesShareSnowflakeShapedPlayersEvenly)
{
	const std::vector<Candidate> candidates{
		{Instance(1), ConnectivityState::kReady},
		{Instance(2), ConnectivityState::kReady},
	};
	std::size_t hits[3]{};
	for (const Guid playerId : LowRatePlayerIds(kPlayerCount))
	{
		// 前提:这批号全是偶数,旧实现 playerId % 2 会把它们全部交给第 0 个实例。
		ASSERT_EQ(playerId % 2, 0u);
		const uint64_t picked = Picked(candidates, playerId);
		ASSERT_TRUE(picked == 1u || picked == 2u) << "picked=" << picked;
		++hits[picked];
	}
	EXPECT_GE(hits[1], 100u) << "期望约 150;全压一边说明取模前没有打散";
	EXPECT_GE(hits[2], 100u) << "期望约 150;全压一边说明取模前没有打散";
}

TEST(SceneManagerSelector, PrefersReadyOverIdleAndConnecting)
{
	const std::vector<Candidate> candidates{
		{Instance(1), ConnectivityState::kIdle},
		{Instance(2), ConnectivityState::kReady},
		{Instance(3), ConnectivityState::kConnecting},
	};
	for (const Guid playerId : LowRatePlayerIds(kPlayerCount))
	{
		EXPECT_EQ(Picked(candidates, playerId), 2u);
	}
}

TEST(SceneManagerSelector, NeverPicksTransientFailureOrShutdownWhileUsableInstanceExists)
{
	// 崩溃的实例:通道被踢去重连后停在 TRANSIENT_FAILURE,etcd 租约到期前仍在注册表里。
	// 只要还有 READY / IDLE / CONNECTING 的实例,就绝不挑它。
	const std::vector<Candidate> besideReady{
		{Instance(1), ConnectivityState::kTransientFailure},
		{Instance(2), ConnectivityState::kReady},
		{Instance(3), ConnectivityState::kShutdown},
		{Instance(4), ConnectivityState::kReady},
		{Instance(5), ConnectivityState::kTransientFailure},
	};
	std::set<uint64_t> used;
	for (const Guid playerId : LowRatePlayerIds(kPlayerCount))
	{
		const uint64_t picked = Picked(besideReady, playerId);
		EXPECT_TRUE(picked == 2u || picked == 4u) << "picked=" << picked;
		used.insert(picked);
	}
	EXPECT_EQ(used, (std::set<uint64_t>{2u, 4u})) << "两个活实例都应分到玩家";

	// 只剩一个 CONNECTING(比如对端主机刚被替换、还在连)时也一样。
	const std::vector<Candidate> besideConnecting{
		{Instance(1), ConnectivityState::kShutdown},
		{Instance(2), ConnectivityState::kTransientFailure},
		{Instance(3), ConnectivityState::kConnecting},
	};
	for (const Guid playerId : LowRatePlayerIds(kPlayerCount))
	{
		EXPECT_EQ(Picked(besideConnecting, playerId), 3u);
	}
}

TEST(SceneManagerSelector, NoReadyFallsBackToIdleAndConnectingInsteadOfFailing)
{
	// 刚发现的实例在收到对端 SETTINGS 前是 CONNECTING;连接断开(含 go-zero 空闲 5 分钟发 GOAWAY)后通道回 IDLE、
	// 下次调用才重连。两者都不能判"没有 SceneManager"。
	const std::vector<Candidate> allIdle{
		{Instance(1), ConnectivityState::kIdle},
		{Instance(2), ConnectivityState::kIdle},
		{Instance(3), ConnectivityState::kConnecting},
	};
	std::set<uint64_t> used;
	for (const Guid playerId : LowRatePlayerIds(kPlayerCount))
	{
		const uint64_t picked = Picked(allIdle, playerId);
		ASSERT_NE(picked, kNone);
		used.insert(picked);
	}
	EXPECT_EQ(used, (std::set<uint64_t>{1u, 2u, 3u}));

	// 退到 IDLE / CONNECTING 这一级时同样跳过坏实例。
	const std::vector<Candidate> idleBesideBroken{
		{Instance(1), ConnectivityState::kTransientFailure},
		{Instance(2), ConnectivityState::kIdle},
		{Instance(3), ConnectivityState::kShutdown},
	};
	for (const Guid playerId : LowRatePlayerIds(kPlayerCount))
	{
		EXPECT_EQ(Picked(idleBesideBroken, playerId), 2u);
	}
}

TEST(SceneManagerSelector, AllChannelsFailedStillPicksOneDeterministically)
{
	// 全部实例都在 TRANSIENT_FAILURE / SHUTDOWN:不返回 null,落到兜底级照样挑一个(与旧实现"总能挑到"一致)。
	// 那次调用以 UNAVAILABLE 完成每次调用回调 / 由看门狗收尾;返回 null 反而会让跨 zone 交接在 SET 之后销毁 + 踢线。
	const std::vector<Candidate> candidates{
		{Instance(1), ConnectivityState::kTransientFailure},
		{Instance(2), ConnectivityState::kShutdown},
		{Instance(3), ConnectivityState::kTransientFailure},
	};
	std::set<uint64_t> used;
	for (const Guid playerId : LowRatePlayerIds(kPlayerCount))
	{
		const uint64_t picked = Picked(candidates, playerId);
		ASSERT_NE(picked, kNone);
		ASSERT_GE(picked, 1u);
		ASSERT_LE(picked, 3u);
		EXPECT_EQ(Picked(candidates, playerId), picked) << "同一输入必须得到同一实例";
		used.insert(picked);
	}
	// 兜底级内同样按打散后的 playerId 取模,不是固定压在第一个实例上。
	EXPECT_EQ(used, (std::set<uint64_t>{1u, 2u, 3u}));
}

TEST(SceneManagerSelector, ChannellessEntityIsPickedOnlyWhenNothingElseIsRegistered)
{
	// 没挂通道的实体(单测只挂 NodeInfo 的假节点;生产适配层不把它放进候选)挑中后,发送在生成层本地以 UNAVAILABLE
	// 失败且永远不会恢复,所以只要有任何挂了通道的实例 —— 不论状态 —— 都轮不到它。
	const std::vector<Candidate> besideReady{
		{Instance(1), std::nullopt},
		{Instance(2), ConnectivityState::kReady},
	};
	const std::vector<Candidate> besideIdle{
		{Instance(1), std::nullopt},
		{Instance(2), ConnectivityState::kIdle},
	};
	for (const Guid playerId : LowRatePlayerIds(kPlayerCount))
	{
		EXPECT_EQ(Picked(besideReady, playerId), 2u);
		EXPECT_EQ(Picked(besideIdle, playerId), 2u);
	}

	// 候选表里只有它:纯选择器照样挑中,不返回 null(生产适配层不把无通道实体放进候选,那时
	// SelectSceneManagerEntity 拿到空表、返回 null)。
	const std::vector<Candidate> onlyChannelless{
		{Instance(1), std::nullopt},
	};
	for (const Guid playerId : LowRatePlayerIds(kPlayerCount))
	{
		EXPECT_EQ(Picked(onlyChannelless, playerId), 1u);
	}

	// 都没通道时同样确定性地取模分散。
	const std::vector<Candidate> allChannelless{
		{Instance(1), std::nullopt},
		{Instance(2), std::nullopt},
	};
	std::set<uint64_t> used;
	for (const Guid playerId : LowRatePlayerIds(kPlayerCount))
	{
		const uint64_t picked = Picked(allChannelless, playerId);
		ASSERT_TRUE(picked == 1u || picked == 2u) << "picked=" << picked;
		EXPECT_EQ(Picked(allChannelless, playerId), picked) << "同一输入必须得到同一实例";
		used.insert(picked);
	}
	EXPECT_EQ(used, (std::set<uint64_t>{1u, 2u}));
}

TEST(SceneManagerSelector, FailedChannelIsPreferredOverChannellessEntity)
{
	// 兜底级内再分两级:挂了通道的坏实例(那次调用以 UNAVAILABLE 完成每次调用回调,通道在后台按退避重连,对端
	// 回来就能用)排在没挂通道的实体(发送本地失败、永不恢复)之前。若把"没通道"记成 SHUTDOWN 与坏实例同级取模,
	// 这里会有约一半玩家挑到 1 / 4。
	const std::vector<Candidate> candidates{
		{Instance(1), std::nullopt},
		{Instance(2), ConnectivityState::kTransientFailure},
		{Instance(3), ConnectivityState::kShutdown},
		{Instance(4), std::nullopt},
	};
	std::set<uint64_t> used;
	for (const Guid playerId : LowRatePlayerIds(kPlayerCount))
	{
		const uint64_t picked = Picked(candidates, playerId);
		EXPECT_TRUE(picked == 2u || picked == 3u) << "picked=" << picked;
		used.insert(picked);
	}
	EXPECT_EQ(used, (std::set<uint64_t>{2u, 3u}));

	// 只有一个 TRANSIENT_FAILURE 实例与无通道实体并存时,永远选那个 TRANSIENT_FAILURE 实例。
	const std::vector<Candidate> oneFailedBesideChannelless{
		{Instance(1), std::nullopt},
		{Instance(2), ConnectivityState::kTransientFailure},
	};
	for (const Guid playerId : LowRatePlayerIds(kPlayerCount))
	{
		EXPECT_EQ(Picked(oneFailedBesideChannelless, playerId), 2u);
	}
}

TEST(SceneManagerSelector, PlayerLeavesAnInstanceThatDiesAndReturnsWhenItRecovers)
{
	const std::vector<Candidate> healthy{
		{Instance(1), ConnectivityState::kReady},
		{Instance(2), ConnectivityState::kReady},
		{Instance(3), ConnectivityState::kReady},
	};
	for (const Guid playerId : LowRatePlayerIds(kPlayerCount))
	{
		const uint64_t before = Picked(healthy, playerId);

		// 玩家所在的那个实例坏了:必须换到别的活实例上。
		std::vector<Candidate> oneDown = healthy;
		for (auto &candidate : oneDown)
		{
			if (entt::to_integral(candidate.entity) == before)
			{
				candidate.channelState = ConnectivityState::kTransientFailure;
			}
		}
		const uint64_t during = Picked(oneDown, playerId);
		EXPECT_NE(during, before);
		EXPECT_NE(during, kNone);

		// 恢复之后候选集与原来一致,落点也回到原来的实例(选择只取决于候选集与 playerId)。
		EXPECT_EQ(Picked(healthy, playerId), before);
	}
	// 注意:这里不断言"只有落在坏实例上的玩家才换人"。选择按同档实例数取模,候选集一变多数玩家都会
	// 换实例;scene_manager 没有按玩家驻留在单个实例内存里的状态,所以这不影响正确性(见 node_utils.cpp)。
}

TEST(SceneManagerSelector, NonReadyInstancesDoNotReshuffleReadyPicks)
{
	// 新发现或连接被回收的实例(CONNECTING / IDLE)、正在死去的实例(TRANSIENT_FAILURE)或没挂通道的实体进出候选表,不应打乱 READY 级
	// 里已有的分配:取模只数同一级,别级的成员插在哪里都不影响序号。
	const std::vector<Candidate> readyOnly{
		{Instance(1), ConnectivityState::kReady},
		{Instance(2), ConnectivityState::kReady},
	};
	const std::vector<Candidate> withOthers{
		{Instance(7), ConnectivityState::kIdle},
		{Instance(1), ConnectivityState::kReady},
		{Instance(3), ConnectivityState::kTransientFailure},
		{Instance(9), std::nullopt},
		{Instance(2), ConnectivityState::kReady},
		{Instance(4), ConnectivityState::kConnecting},
	};
	for (const Guid playerId : LowRatePlayerIds(kPlayerCount))
	{
		EXPECT_EQ(Picked(withOthers, playerId), Picked(readyOnly, playerId));
	}
}

// ---------------------------------------------------------------------------
// grpc_node_selector::BestSendableTier —— 直连 Go 服务的选点(SendableGrpcNodes)的分级规则(grpc-muduo-transport.md §19)。
// Go 服务端按连接寿命换连接(MaxConnectionAge 约 15 分钟,GOAWAY max_age)后通道回 IDLE、没有排队调用就不重连;
// 只认 READY 的选点那一刻一个都挑不到,换连接后的第一次调用就没发出去(2026-12-11 在 player_store 上查实)。
// 源码里新写只认 READY 的比较由 tools/scripts/tests/test_cpp_grpc_ready_only_pick.py 拦。
// ---------------------------------------------------------------------------

TEST(GrpcNodeSelector, IdleOrConnectingIsSendableWhenNothingIsReady)
{
	using grpc_node_selector::BestSendableTier;
	// 换连接之后唯一的实例是 IDLE:只认 READY 时这里是空表,调用没发出去。
	EXPECT_EQ(BestSendableTier({ConnectivityState::kIdle}), (std::vector<std::size_t>{0}));
	// GetState(true) 把 IDLE 踢起来之后是 CONNECTING:调用排在通道上,连上即发。
	EXPECT_EQ(BestSendableTier({ConnectivityState::kConnecting}), (std::vector<std::size_t>{0}));
	EXPECT_EQ(BestSendableTier({ConnectivityState::kTransientFailure, ConnectivityState::kIdle,
								ConnectivityState::kConnecting}),
			  (std::vector<std::size_t>{1, 2}));
}

TEST(GrpcNodeSelector, ReadyInstancesWinOverIdleAndConnecting)
{
	using grpc_node_selector::BestSendableTier;
	// 有 READY 只回 READY(保持原顺序),IDLE / CONNECTING 只在没有 READY 时才用。
	EXPECT_EQ(BestSendableTier({ConnectivityState::kIdle, ConnectivityState::kReady, ConnectivityState::kConnecting,
								ConnectivityState::kReady}),
			  (std::vector<std::size_t>{1, 3}));
}

TEST(GrpcNodeSelector, FailedChannelsAreNeverSendable)
{
	using grpc_node_selector::BestSendableTier;
	// TRANSIENT_FAILURE / SHUTDOWN 发出去也是立即 UNAVAILABLE:没有别的就回空,调用方按「没发出去」处理,不兜底。
	EXPECT_TRUE(BestSendableTier({ConnectivityState::kTransientFailure, ConnectivityState::kShutdown}).empty());
	EXPECT_TRUE(BestSendableTier({}).empty());
}
