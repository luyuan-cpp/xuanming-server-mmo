// 通用资产通道 scene 侧处理流程的 ECS 级用例(docs/design/guild-phase2/04-asset-channel.md §4.14.2、
// §4.30、§4.33)。纯函数层的窗口/纪元算法在 asset_op_ledger_test.cpp,签名在 asset_op_auth_test.cpp。
//
// 这里验的是"接口的可观察行为":给定一次 AssetOpRequest,响应的 outcome / reason / durable / partial
// 是什么、账本与资产被改成什么样。不碰私有步骤。
//
// 确定性(AGENTS §11.4):时间、存盘、发币、密钥全部经 PlayerAssetOpSystem 的注入点替换,
// 不依赖真实墙钟、不连 Redis、不连 DataService。

#include <gtest/gtest.h>
#include <google/protobuf/unknown_field_set.h>
#include "engine/core/metrics/prometheus_text.h"
#include "engine/core/type_define/player_guid_comp.h"

#include <cstdint>
#include <filesystem>
#include <limits>
#include <memory>
#include <string>
#include <string_view>
#include <system_error>
#include <vector>

#include "modules/bag/bag_service.h"
#include "modules/bag/comp/player_bags_comp.h"
#include "modules/currency/comp/player_currency_comp.h"
#include "modules/currency/constants/currency.h"
#include "modules/currency/system/currency_system.h"
#include "modules/gain_block/gain_block_service.h"
#include "modules/id_segment/guid_segment_registry.h"
#include "player/comp/last_persisted_snapshot_comp.h"
#include "player/comp/player_frozen_comp.h"
#include "table/code/equipslot_table.h"
#include "player/comp/player_ownership_comp.h"
#include "player/system/asset_op_auth.h"
#include "player/system/asset_op_ledger.h"
#include "player/system/asset_op_system.h"
#include "proto/common/component/battle_comp.pb.h"
#include "proto/common/component/player_comp.pb.h" // UnregisterPlayer
#include "proto/common/component/player_item_gain_block_comp.pb.h"
#include "security/token_security.h"
#include "table/code/item_table.h"
#include "table/proto/tip/asset_error_tip.pb.h"
#include "table/proto/tip/common_error_tip.pb.h"
#include "thread_context/ecs_context.h"

// 配表目录与格式。声明照 cpp/generated/table/code/item_table.cpp:7-8 的写法前置,
// 不为这两个函数去拉 engine/config 的整份头。
std::string GetConfigDir();
bool UseProtoBinaryTables();

namespace
{
// 夹具密钥:32 字节固定串(§4.32 要求 >= 32 字节,短于此视同未配)。只在测试进程内存在。
constexpr std::string_view kFixtureSecret = "asset-op-test-secret-0123456789ab";
constexpr uint64_t kTestPlayerId = 950100001;
constexpr uint64_t kTestEpoch = 100;

// 注入的假时钟。用例显式推进,重查限频与 300s 时钟偏差窗因此是确定性的。
int64_t g_fakeNowMs = 1700000000000;
int64_t FakeNowMs()
{
	return g_fakeNowMs;
}

// 模拟一次落盘回调到达:把当前账本原样拷进"最后一次提交成功的玩家存档"(生产里是 go/db Save 回 COMMITTED / EQUAL 之后换上的快照)。
void CaptureLedgerSnapshot(entt::entity player, uint64_t ownerEpoch = 0, uint64_t saveSeq = 1)
{
	auto persisted = std::make_shared<PlayerAllData>();
	persisted->set_last_save_seq(saveSeq);
	persisted->mutable_player_database_data()->mutable_asset_op_ledger()->CopyFrom(
		tlsEcs.actorRegistry.get<PlayerAssetOpLedgerComp>(player));
	const auto* owner = tlsEcs.actorRegistry.try_get<PlayerOwnerEpochComp>(player);
	const uint64_t effectiveEpoch = ownerEpoch != 0 ? ownerEpoch : (owner != nullptr ? owner->epoch : 0);
	auto& comp = tlsEcs.actorRegistry.get_or_emplace<PlayerLastPersistedSnapshotComp>(player);
	if (effectiveEpoch != 0 && saveSeq != 0)
	{
		comp.RememberCommit(persisted, effectiveEpoch, saveSeq);
	}
	comp.Replace(*persisted);
}

// 假存盘:只计数,回报"确实压了一次写",**不**更新快照
// (快照要由用例显式 CompleteFakeSave 模拟落盘回调)。
int g_persistCalls = 0;
bool FakePersist(entt::entity /*player*/)
{
	++g_persistCalls;
	return true;
}

// 另一种假存盘:模拟"脏比较判定与上次落盘逐字段相等,本次不写"——盘上**已经**是这份,
// 所以先把快照追平再返回 false。专门用来覆盖 PersistAndProbeDurable 的 !wrote 分支:
// 不写盘也必须回 durable=true,且不该打那条兜底 ERROR。
int g_persistSkippedCalls = 0;
bool FakePersistSkippedButOnDisk(entt::entity player)
{
	++g_persistSkippedCalls;
	CaptureLedgerSnapshot(player);
	return false;
}

// 假密钥查表:任何 caller 都用同一把夹具密钥;"流 ↔ caller" 白名单由 asset_op_auth 判。
std::string FakeSecretLookup(std::string_view /*caller*/)
{
	return std::string(kFixtureSecret);
}

// 假发币:前 g_addCurrencyFailAfter 次透传真实实现,之后一律回 g_addCurrencyFailCode。
int g_addCurrencyCalls = 0;
int g_addCurrencyFailAfter = -1; // -1 = 永不失败
uint32_t g_addCurrencyFailCode = kAssetBlocked;
uint32_t FakeAddCurrency(entt::entity player, CurrencyType type, int64_t amount, TransactionType txType,
						 uint64_t correlationId)
{
	++g_addCurrencyCalls;
	if (g_addCurrencyFailAfter >= 0 && g_addCurrencyCalls > g_addCurrencyFailAfter)
	{
		return g_addCurrencyFailCode;
	}
	return CurrencySystem::AddCurrency(player, type, amount, txType, correlationId);
}

// 假的「写权行可能是本实例写下的 released=1」查询:默认假,用例按需置真。夹具不碰本线程的存盘状态机。
bool g_mayBeMarkedReleased = false;
bool FakeMayBeMarkedReleased(Guid /*playerId*/)
{
	return g_mayBeMarkedReleased;
}

// Item 表随 currency_test 部署与否不确定(该工程原本不碰配表)。没有就跳过物品用例,
// 而不是让它们以"表为空"的假象通过。
//
// **必须先判文件存在再 Load()**:`ItemTableManager::Load` 无条件走 `File2String`,
// 而 `file2string.cpp:19` 在打不开文件时是 `LOG_FATAL` —— muduo 的 FATAL 直接
// `abort()`(`Logging.cc:205`),会把整个 currency_test 进程连同 CurrencyTest* /
// ClientGmGateTest* 一起打死,try/catch 也接不住。currency_test 的 main 不像
// bag_test 那样调 `test_config::FindAndLoadTestConfig`,`GetConfigDir()` 因此是空串,
// 路径退化成 CWD 下的 item.json,而产物目录是 build/cpp/tests/ —— 默认就是"打不开"。
bool ItemTableAvailable()
{
	static const bool available = []
	{
		const std::string path = GetConfigDir() + (UseProtoBinaryTables() ? "item.pb" : "item.json");
		std::error_code ec;
		if (!std::filesystem::exists(path, ec))
		{
			return false; // 配表没随本工程部署:跳过物品用例,不是崩
		}
		ItemTableManager::Instance().Load();
		return ItemTableManager::Instance().FindByIdSilent(10).first != nullptr;
	}();
	return available;
}

class AssetOpSystemTest : public ::testing::Test
{
protected:
	void SetUp() override
	{
		g_fakeNowMs = 1700000000000;
		g_persistCalls = 0;
		g_persistSkippedCalls = 0;
		g_addCurrencyCalls = 0;
		g_addCurrencyFailAfter = -1;
		g_addCurrencyFailCode = kAssetBlocked;
		g_mayBeMarkedReleased = false;

		PlayerAssetOpSystem::SetNowFnForTest(&FakeNowMs);
		PlayerAssetOpSystem::SetPersistFnForTest(&FakePersist);
		PlayerAssetOpSystem::SetSecretLookupForTest(&FakeSecretLookup);
		PlayerAssetOpSystem::SetMayBeMarkedReleasedFnForTest(&FakeMayBeMarkedReleased);

		player = tlsEcs.actorRegistry.create();
		tlsEcs.actorRegistry.emplace<PlayerGuidComp>(player, kTestPlayerId);
		tlsEcs.actorRegistry.emplace<CurrencyComp>(player);
		tlsEcs.actorRegistry.emplace<PlayerCurrencyComp>(player);
		tlsEcs.actorRegistry.emplace<PlayerAssetOpLedgerComp>(player);
		// 资产通道只在存盘带归属围栏的实体上记账(B4c,08-save-owner-fence.md §8.2.1):
		// 默认给一个已铸造的 epoch,epoch == 0 / 组件缺失的行为由 OwnerEpoch* 用例单独覆盖。
		tlsEcs.actorRegistry.emplace<PlayerOwnerEpochComp>(player).epoch = 1;
		tlsEcs.playerList[kTestPlayerId] = player;

		ArmItemSegment();
	}

	void TearDown() override
	{
		tlsEcs.playerList.erase(kTestPlayerId);
		if (tlsEcs.actorRegistry.valid(player))
		{
			tlsEcs.actorRegistry.destroy(player);
		}
		tlsGuidSegmentRegistry.Get(GuidKind::kItem).Reset();

		PlayerAssetOpSystem::SetNowFnForTest(nullptr);
		PlayerAssetOpSystem::SetPersistFnForTest(nullptr);
		PlayerAssetOpSystem::SetSecretLookupForTest(nullptr);
		PlayerAssetOpSystem::SetAddCurrencyFnForTest(nullptr);
		PlayerAssetOpSystem::SetMayBeMarkedReleasedFnForTest(nullptr);
	}

	// 给 item 号段塞一段够用的号:Credit 的 guid 余量预检要求 Available() >= BagService::MaxNewInstancesFor
	// (2026-11-06 起与战斗结算同口径,原为 Σcount;续段用例见 bag_test 的 AssetOpCreditGuidTopUpTest)。
	static void ArmItemSegment()
	{
		auto& segment = tlsGuidSegmentRegistry.Get(GuidKind::kItem);
		segment.Reset();
		GuidSegmentClient::Options options;
		options.mixIds = false;
		options.kindName = "item";
		options.initialStep = 100000;
		const bool enabled = segment.Enable(
			std::move(options), [](const std::string&, uint32_t) { return true; },
			[](GuidSegmentClient::TimerKind, double, std::function<void()>) {}, [] { return 0.0; });
		ASSERT_TRUE(enabled);
		segment.Warm();
		segment.OnResponse(0, 1, 100001);
	}

	void GiveBags()
	{
		tlsEcs.actorRegistry.emplace<PlayerBagsComp>(player);
	}

	// 模拟一次落盘回调到达:把当前账本原样拷进"最后一次提交成功的玩家存档"(生产里是 go/db Save 回 COMMITTED / EQUAL 之后换上的快照)。
	void CompleteFakeSave() { CaptureLedgerSnapshot(player); }

	const AssetOpStreamLedger* Ledger(AssetOpStream stream) const
	{
		return FindAssetOpStream(tlsEcs.actorRegistry.get<PlayerAssetOpLedgerComp>(player), stream);
	}

	uint64_t Gold() const
	{
		return CurrencySystem::GetBalance(player, kCurrencyGold);
	}

	// caller 留空 = 用夹具默认 "guild"。签名必须在所有参与 canonical 的字段填好之后算。
	static void SignForTest(std::string_view rpc, ::AssetOpRequest& request,
							std::string_view caller = "guild", std::string_view secret = kFixtureSecret)
	{
		auto* auth = request.mutable_auth();
		auth->set_caller(std::string(caller));
		auth->set_timestamp_ms(static_cast<uint64_t>(g_fakeNowMs));
		auth->set_signature_hex(token_security::HmacSha256Hex(secret, AssetOpCanonical(rpc, request)));
	}

	static ::AssetOpRequest MakeCurrencyRequest(AssetOpStream stream, uint64_t seq, uint64_t amount,
											   TransactionType txType, uint64_t correlationId = 77,
											   uint64_t epoch = kTestEpoch)
	{
		::AssetOpRequest request;
		request.set_player_id(kTestPlayerId);
		request.set_stream(stream);
		request.set_seq(seq);
		request.set_correlation_id(correlationId);
		request.set_tx_type(static_cast<uint32_t>(txType));
		request.set_stream_epoch(epoch);
		auto* currency = request.mutable_bundle()->add_currencies();
		currency->set_currency_type(kCurrencyGold);
		currency->set_amount(amount);
		return request;
	}

	static ::AssetOpRequest MakeAbortRequest(uint64_t seq, uint64_t epoch = kTestEpoch)
	{
		// 正式 outbox 中止重投保留原币包、业务号及 tx，仅改 RPC 与签名。
		return MakeCurrencyRequest(ASSET_OP_STREAM_GUILD_DEBIT, seq, 30, TX_GUILD_DONATE, 77, epoch);
	}

	// 一次完整的扣款调用(默认 GUILD_DEBIT / TX_GUILD_DONATE)。
	::AssetOpResponse CallDebit(uint64_t seq, uint64_t amount, uint64_t epoch = kTestEpoch)
	{
		auto request = MakeCurrencyRequest(ASSET_OP_STREAM_GUILD_DEBIT, seq, amount, TX_GUILD_DONATE, 77, epoch);
		SignForTest("debit", request);
		::AssetOpResponse response;
		PlayerAssetOpSystem::Debit(request, response);
		return response;
	}

	::AssetOpResponse CallAbort(uint64_t seq, uint64_t epoch = kTestEpoch)
	{
		auto request = MakeAbortRequest(seq, epoch);
		SignForTest("abort_debit", request);
		::AssetOpResponse response;
		PlayerAssetOpSystem::AbortDebit(request, response);
		return response;
	}

	::AssetOpResponse CallCredit(const ::AssetOpRequest& prepared)
	{
		::AssetOpRequest request = prepared;
		SignForTest("credit", request);
		::AssetOpResponse response;
		PlayerAssetOpSystem::Credit(request, response);
		return response;
	}

	entt::entity player{entt::null};
};

// ── 扣款:成功 / durable / 幂等 ─────────────────────────────────────────────

TEST_F(AssetOpSystemTest, DebitAppliedThenDurable)
{
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 100));

	const auto first = CallDebit(1, 30);
	EXPECT_EQ(ASSET_OP_OUTCOME_APPLIED, first.outcome());
	EXPECT_FALSE(first.durable()) << "落盘回调还没到,不许报 durable";
	EXPECT_FALSE(first.partial());
	EXPECT_EQ(70u, Gold());
	EXPECT_EQ(1, g_persistCalls);

	// 同 seq 重投:只读答复,绝不重扣。
	const auto again = CallDebit(1, 30);
	EXPECT_EQ(ASSET_OP_OUTCOME_APPLIED, again.outcome());
	EXPECT_EQ(70u, Gold());

	CompleteFakeSave();
	const auto afterSave = CallDebit(1, 30);
	EXPECT_EQ(ASSET_OP_OUTCOME_APPLIED, afterSave.outcome());
	EXPECT_TRUE(afterSave.durable());
	EXPECT_EQ(70u, Gold());
}

TEST_F(AssetOpSystemTest, DebitInsufficientRejectedFixed)
{
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 10));

	const auto rejected = CallDebit(1, 30);
	EXPECT_EQ(ASSET_OP_OUTCOME_REJECTED, rejected.outcome());
	EXPECT_EQ(static_cast<uint32_t>(kAssetCurrencyInsufficient), rejected.reason().id());
	EXPECT_EQ(10u, Gold());

	// 结局固定(I2):后来钱够了,同 seq 仍然是拒绝。
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 90));
	const auto still = CallDebit(1, 30);
	EXPECT_EQ(ASSET_OP_OUTCOME_REJECTED, still.outcome());
	EXPECT_EQ(static_cast<uint32_t>(kAssetCurrencyInsufficient), still.reason().id());
	EXPECT_EQ(100u, Gold());
}

// 真钱付款被渠道撤销后的扣回(TX_PAYMENT_REVERSAL,payment-recharge.md §22.6)走交易扣出流:
// 够扣就扣掉;不够是固定的拒绝(交易服务据此转人工),不透支。
TEST_F(AssetOpSystemTest, PaymentReversalDebitsOnTradeStreamAndNeverOverdraws)
{
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 100));

	::AssetOpRequest first = MakeCurrencyRequest(ASSET_OP_STREAM_TRADE_DEBIT, 1, 60, TX_PAYMENT_REVERSAL);
	SignForTest("debit", first, "trade");
	::AssetOpResponse applied;
	PlayerAssetOpSystem::Debit(first, applied);
	EXPECT_EQ(ASSET_OP_OUTCOME_APPLIED, applied.outcome());
	EXPECT_EQ(40u, Gold());
	CompleteFakeSave();

	::AssetOpRequest second = MakeCurrencyRequest(ASSET_OP_STREAM_TRADE_DEBIT, 2, 60, TX_PAYMENT_REVERSAL);
	SignForTest("debit", second, "trade");
	::AssetOpResponse rejected;
	PlayerAssetOpSystem::Debit(second, rejected);
	EXPECT_EQ(ASSET_OP_OUTCOME_REJECTED, rejected.outcome());
	EXPECT_EQ(static_cast<uint32_t>(kAssetCurrencyInsufficient), rejected.reason().id());
	EXPECT_EQ(40u, Gold());
}

TEST_F(AssetOpSystemTest, PaymentReversalDebitsStackableAcrossWarehouseAndNonStackableEquipment)
{
	ASSERT_TRUE(ItemTableAvailable()) << "真实物品配置是本用例的前置";
	GiveBags();
	auto& bags = tlsEcs.actorRegistry.get<PlayerBagsComp>(player);
	constexpr uint32_t kStackable = 10;
	constexpr uint32_t kInstanceConfig = 1;

	// 1. 堆叠物品分散在背包(1)与仓库(2),扣回 3 件须跨包扣净。
	ASSERT_EQ(kSuccess, BagService::AddItems(player, bags.bags[kInventory], ItemCountMap{{kStackable, 1}}, TX_GM_GRANT, 0, "seed-inv"));
	ASSERT_EQ(kSuccess, BagService::AddItems(player, bags.bags[kWarehouse], ItemCountMap{{kStackable, 2}}, TX_GM_GRANT, 0, "seed-wh"));
	::AssetOpRequest stackReq = MakeCurrencyRequest(ASSET_OP_STREAM_TRADE_DEBIT, 1, 0, TX_PAYMENT_REVERSAL);
	stackReq.mutable_bundle()->clear_currencies();
	auto* stackItem = stackReq.mutable_bundle()->add_items();
	stackItem->set_config_id(kStackable);
	stackItem->set_count(3);
	SignForTest("debit", stackReq, "trade");
	::AssetOpResponse stackResp;
	PlayerAssetOpSystem::Debit(stackReq, stackResp);
	EXPECT_EQ(ASSET_OP_OUTCOME_APPLIED, stackResp.outcome());
	EXPECT_EQ(0u, bags.bags[kInventory].GetTotalItemCount(kStackable));
	EXPECT_EQ(0u, bags.bags[kWarehouse].GetTotalItemCount(kStackable));
	CompleteFakeSave();

	// 2. 非堆叠/装备官方物品落在仓库时也可按 (config_id, count) 扣回,且不够时确定性拒绝不透支。
	ItemComp gear;
	gear.set_item_id(950199771);
	gear.set_config_id(kInstanceConfig);
	gear.set_size(1);
	ASSERT_EQ(kSuccess, bags.bags[kWarehouse].PutInstance(gear));
	::AssetOpRequest gearReq = MakeCurrencyRequest(ASSET_OP_STREAM_TRADE_DEBIT, 2, 0, TX_PAYMENT_REVERSAL);
	gearReq.mutable_bundle()->clear_currencies();
	auto* gearItem = gearReq.mutable_bundle()->add_items();
	gearItem->set_config_id(kInstanceConfig);
	gearItem->set_count(1);
	SignForTest("debit", gearReq, "trade");
	::AssetOpResponse gearResp;
	PlayerAssetOpSystem::Debit(gearReq, gearResp);
	EXPECT_EQ(ASSET_OP_OUTCOME_APPLIED, gearResp.outcome());
	EXPECT_FALSE(bags.bags[kWarehouse].ContainsGuid(950199771));
	CompleteFakeSave();

	::AssetOpRequest missingReq = MakeCurrencyRequest(ASSET_OP_STREAM_TRADE_DEBIT, 3, 0, TX_PAYMENT_REVERSAL);
	missingReq.mutable_bundle()->clear_currencies();
	auto* missingItem = missingReq.mutable_bundle()->add_items();
	missingItem->set_config_id(kInstanceConfig);
	missingItem->set_count(1);
	SignForTest("debit", missingReq, "trade");
	::AssetOpResponse missingResp;
	PlayerAssetOpSystem::Debit(missingReq, missingResp);
	EXPECT_EQ(ASSET_OP_OUTCOME_REJECTED, missingResp.outcome());
}

// ── 找人 / 闸门 ─────────────────────────────────────────────────────────────

TEST_F(AssetOpSystemTest, NotOnNode)
{
	tlsEcs.playerList.erase(kTestPlayerId);

	const auto response = CallDebit(1, 30);
	EXPECT_EQ(ASSET_OP_OUTCOME_NOT_HERE, response.outcome());
	EXPECT_EQ(static_cast<uint32_t>(kAssetPlayerNotHere), response.reason().id());
	EXPECT_EQ(nullptr, Ledger(ASSET_OP_STREAM_GUILD_DEBIT)) << "未记账";
}

TEST_F(AssetOpSystemTest, FrozenRetryNotRecorded)
{
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 100));
	tlsEcs.actorRegistry.emplace<PlayerFrozenComp>(player);

	const auto frozen = CallDebit(1, 30);
	EXPECT_EQ(ASSET_OP_OUTCOME_RETRY, frozen.outcome());
	EXPECT_EQ(static_cast<uint32_t>(kAssetFrozen), frozen.reason().id());
	EXPECT_EQ(100u, Gold());
	EXPECT_EQ(nullptr, Ledger(ASSET_OP_STREAM_GUILD_DEBIT)) << "RETRY 不记账";
	EXPECT_EQ(0, g_persistCalls);

	tlsEcs.actorRegistry.remove<PlayerFrozenComp>(player);
	EXPECT_EQ(ASSET_OP_OUTCOME_APPLIED, CallDebit(1, 30).outcome());
	EXPECT_EQ(70u, Gold());
}

// 传送/换节点交接在途:PlayerFrozenComp 与 PlayerTravelHandoffComp 成对挂,但只挂了 handoff
// (或先后顺序错开)时也必须拒。复用 IsPlayerFrozen 会漏掉这一格 —— 那时 SavePlayer
// 会跳过写盘并返回 false,结局会被误报成 durable。
TEST_F(AssetOpSystemTest, TravelHandoffRetryNotRecorded)
{
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 100));
	auto& travel = tlsEcs.actorRegistry.emplace<PlayerTravelHandoffComp>(player);
	travel.targetZoneId = 2;
	travel.requestedAtMs = 1;

	const auto response = CallDebit(1, 30);
	EXPECT_EQ(ASSET_OP_OUTCOME_RETRY, response.outcome());
	EXPECT_EQ(static_cast<uint32_t>(kAssetFrozen), response.reason().id());
	EXPECT_FALSE(response.durable());
	EXPECT_EQ(100u, Gold());
	EXPECT_EQ(nullptr, Ledger(ASSET_OP_STREAM_GUILD_DEBIT));
	EXPECT_EQ(0, g_persistCalls) << "交接在途绝不触发存盘";
}

TEST_F(AssetOpSystemTest, InBattleRetryAbortAllowed)
{
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 100));
	auto& inBattle = tlsEcs.actorRegistry.emplace<InBattleComp>(player);
	inBattle.set_battle_id(4242);

	const auto blocked = CallDebit(1, 30);
	EXPECT_EQ(ASSET_OP_OUTCOME_RETRY, blocked.outcome());
	EXPECT_EQ(static_cast<uint32_t>(kAssetInBattle), blocked.reason().id());
	EXPECT_EQ(100u, Gold());

	// 中止不改资产,战斗中也允许 —— 它只是把这条 seq 的门关上。
	const auto aborted = CallAbort(1);
	EXPECT_EQ(ASSET_OP_OUTCOME_REJECTED, aborted.outcome());
	EXPECT_EQ(0u, aborted.reason().id());

	tlsEcs.actorRegistry.remove<InBattleComp>(player);
	const auto afterBattle = CallDebit(1, 30);
	EXPECT_EQ(ASSET_OP_OUTCOME_REJECTED, afterBattle.outcome()) << "中止占位已固定结局";
	EXPECT_EQ(100u, Gold());
}

TEST_F(AssetOpSystemTest, AbortSeenAppliedReturnsApplied)
{
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 100));
	ASSERT_EQ(ASSET_OP_OUTCOME_APPLIED, CallDebit(1, 30).outcome());

	const auto aborted = CallAbort(1);
	EXPECT_EQ(ASSET_OP_OUTCOME_APPLIED, aborted.outcome()) << "已应用的 seq 中止不了";
	EXPECT_EQ(70u, Gold());
}

TEST_F(AssetOpSystemTest, UnregisterRetryButReadOnlyAnswers)
{
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 100));
	ASSERT_EQ(ASSET_OP_OUTCOME_APPLIED, CallDebit(1, 30).outcome());
	const int persistAfterApply = g_persistCalls;

	tlsEcs.actorRegistry.emplace<UnregisterPlayer>(player);

	const auto newSeq = CallDebit(2, 10);
	EXPECT_EQ(ASSET_OP_OUTCOME_RETRY, newSeq.outcome());
	EXPECT_EQ(static_cast<uint32_t>(kAssetPlayerNotHere), newSeq.reason().id());
	EXPECT_EQ(70u, Gold());

	g_fakeNowMs += kAssetOpResaveMinIntervalMs; // 限频窗口已过,仍不该触发存盘
	const auto seen = CallDebit(1, 30);
	EXPECT_EQ(ASSET_OP_OUTCOME_APPLIED, seen.outcome()) << "已见 seq 不经闸门";
	EXPECT_EQ(persistAfterApply, g_persistCalls) << "退出存盘在途,不再触发存盘";
}

// 写权行可能还是本实例写下的 released=1(断线重连取消了退出,清掉它的那一笔还没提交):新 seq 不记账、不改资产,
// 请求一笔存盘把它清掉,回 RETRY + kAssetPlayerNotHere;中止占位同样挡。已见 seq 照常只读答复。清掉之后按原 seq 重投照常应用
// (player-save-direct-commit.md §9 第 9 条第三款)。
TEST_F(AssetOpSystemTest, MaybeReleasedStoreRowRetriesAndRequestsAClearingSave)
{
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 100));
	ASSERT_EQ(ASSET_OP_OUTCOME_APPLIED, CallDebit(1, 30).outcome());
	const int persistAfterApply = g_persistCalls;

	g_mayBeMarkedReleased = true;
	const auto blocked = CallDebit(2, 10);
	EXPECT_EQ(ASSET_OP_OUTCOME_RETRY, blocked.outcome());
	EXPECT_EQ(static_cast<uint32_t>(kAssetPlayerNotHere), blocked.reason().id());
	EXPECT_FALSE(blocked.durable());
	EXPECT_EQ(70u, Gold());
	EXPECT_EQ(persistAfterApply + 1, g_persistCalls) << "请求一笔存盘把 released 清回 0";

	const auto abort = CallAbort(2);
	EXPECT_EQ(ASSET_OP_OUTCOME_RETRY, abort.outcome()) << "中止占位也是一笔账本改动";
	EXPECT_EQ(static_cast<uint32_t>(kAssetPlayerNotHere), abort.reason().id());

	EXPECT_EQ(ASSET_OP_OUTCOME_APPLIED, CallDebit(1, 30).outcome()) << "已见 seq 不经闸门";

	g_mayBeMarkedReleased = false;
	EXPECT_EQ(ASSET_OP_OUTCOME_APPLIED, CallDebit(2, 10).outcome()) << "清掉之后按原 seq 重投";
	EXPECT_EQ(60u, Gold());
}

TEST_F(AssetOpSystemTest, LedgerInvalidTagRetry)
{
	tlsEcs.actorRegistry.emplace<PlayerAssetOpLedgerInvalidComp>(player);

	const auto response = CallDebit(1, 30);
	EXPECT_EQ(ASSET_OP_OUTCOME_RETRY, response.outcome());
	EXPECT_EQ(static_cast<uint32_t>(kAssetBlocked), response.reason().id());
	EXPECT_EQ(nullptr, Ledger(ASSET_OP_STREAM_GUILD_DEBIT));
}

// ── 信封 / 验签 / seq 不可采信 ──────────────────────────────────────────────

TEST_F(AssetOpSystemTest, EnvelopeInvalid)
{
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 100));

	// 方向不符:GUILD_CREDIT 调 AssetDebit
	{
		auto request = MakeCurrencyRequest(ASSET_OP_STREAM_GUILD_CREDIT, 1, 30, TX_GUILD_SHOP);
		SignForTest("debit", request);
		::AssetOpResponse response;
		PlayerAssetOpSystem::Debit(request, response);
		EXPECT_EQ(ASSET_OP_OUTCOME_UNKNOWN, response.outcome());
		EXPECT_EQ(static_cast<uint32_t>(kAssetInvalidBundle), response.reason().id());
	}
	// tx 不在该流的白名单里
	{
		auto request = MakeCurrencyRequest(ASSET_OP_STREAM_GUILD_DEBIT, 1, 30, TX_GUILD_SHOP);
		SignForTest("debit", request);
		::AssetOpResponse response;
		PlayerAssetOpSystem::Debit(request, response);
		EXPECT_EQ(ASSET_OP_OUTCOME_UNKNOWN, response.outcome());
		EXPECT_EQ(static_cast<uint32_t>(kAssetInvalidBundle), response.reason().id());
	}
	// seq = 0
	{
		auto request = MakeCurrencyRequest(ASSET_OP_STREAM_GUILD_DEBIT, 0, 30, TX_GUILD_DONATE);
		SignForTest("debit", request);
		::AssetOpResponse response;
		PlayerAssetOpSystem::Debit(request, response);
		EXPECT_EQ(ASSET_OP_OUTCOME_UNKNOWN, response.outcome());
		EXPECT_EQ(static_cast<uint32_t>(kAssetInvalidBundle), response.reason().id());
	}
	// 纪元 = 0
	{
		auto request = MakeCurrencyRequest(ASSET_OP_STREAM_GUILD_DEBIT, 1, 30, TX_GUILD_DONATE, 77, 0);
		SignForTest("debit", request);
		::AssetOpResponse response;
		PlayerAssetOpSystem::Debit(request, response);
		EXPECT_EQ(ASSET_OP_OUTCOME_UNKNOWN, response.outcome());
		EXPECT_EQ(static_cast<uint32_t>(kAssetInvalidBundle), response.reason().id());
	}

	EXPECT_EQ(100u, Gold());
	EXPECT_EQ(nullptr, Ledger(ASSET_OP_STREAM_GUILD_DEBIT));
	EXPECT_EQ(nullptr, Ledger(ASSET_OP_STREAM_GUILD_CREDIT));
}

TEST_F(AssetOpSystemTest, AuthFailureUnknownNoRecord)
{
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 100));

	auto request = MakeCurrencyRequest(ASSET_OP_STREAM_GUILD_DEBIT, 1, 30, TX_GUILD_DONATE);
	// 另一把 32 字节密钥签名:信封合法,签名不符。
	SignForTest("debit", request, "guild", "another-32-byte-secret-000000000");
	::AssetOpResponse response;
	PlayerAssetOpSystem::Debit(request, response);

	EXPECT_EQ(ASSET_OP_OUTCOME_UNKNOWN, response.outcome());
	EXPECT_EQ(static_cast<uint32_t>(kAssetAuthFailed), response.reason().id());
	EXPECT_EQ(100u, Gold());
	EXPECT_EQ(nullptr, Ledger(ASSET_OP_STREAM_GUILD_DEBIT));
	EXPECT_EQ(0, g_persistCalls);
}

TEST_F(AssetOpSystemTest, BehindWindowUnknown)
{
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 1000));

	EXPECT_EQ(ASSET_OP_OUTCOME_APPLIED, CallDebit(1, 1).outcome());
	// 每步都在跳号上限(max_seq + W)之内,一步步把窗口推上去(W = kAssetOpWindowBits):
	// W 仍在窗内;2W 触发整窗右移,watermark 变成 W。
	EXPECT_EQ(ASSET_OP_OUTCOME_APPLIED, CallDebit(kAssetOpWindowBits, 1).outcome());
	EXPECT_EQ(ASSET_OP_OUTCOME_APPLIED, CallDebit(2 * kAssetOpWindowBits, 1).outcome());

	const auto slidOut = CallDebit(1, 1);
	EXPECT_EQ(ASSET_OP_OUTCOME_UNKNOWN, slidOut.outcome()) << "已滑出窗口,结局不可知";
	EXPECT_EQ(0u, slidOut.reason().id());
}

TEST_F(AssetOpSystemTest, JumpTooFarUnknown)
{
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 1000));
	ASSERT_EQ(ASSET_OP_OUTCOME_APPLIED, CallDebit(1, 30).outcome());

	const auto tooFar = CallDebit(2000, 30);
	EXPECT_EQ(ASSET_OP_OUTCOME_UNKNOWN, tooFar.outcome());
	EXPECT_EQ(0u, tooFar.reason().id());
	EXPECT_EQ(970u, Gold()) << "跳号不记账、不扣钱";
}

// ── 流纪元(§4.30)──────────────────────────────────────────────────────────

TEST_F(AssetOpSystemTest, EpochResetAppliesFresh)
{
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 100));

	EXPECT_EQ(ASSET_OP_OUTCOME_APPLIED, CallDebit(1, 30, 100).outcome());
	EXPECT_EQ(70u, Gold());

	// 新纪元 = 另一本流水簿,同号不是同一笔业务。
	EXPECT_EQ(ASSET_OP_OUTCOME_APPLIED, CallDebit(1, 30, 200).outcome());
	EXPECT_EQ(40u, Gold());

	const auto* ledger = Ledger(ASSET_OP_STREAM_GUILD_DEBIT);
	ASSERT_NE(nullptr, ledger);
	EXPECT_EQ(200u, ledger->stream_epoch());
}

TEST_F(AssetOpSystemTest, StaleEpochUnknownNoRecord)
{
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 100));
	ASSERT_EQ(ASSET_OP_OUTCOME_APPLIED, CallDebit(1, 30, 200).outcome());

	const auto stale = CallDebit(1, 30, 100);
	EXPECT_EQ(ASSET_OP_OUTCOME_UNKNOWN, stale.outcome());
	EXPECT_EQ(0u, stale.reason().id());
	EXPECT_EQ(70u, Gold());

	const auto* ledger = Ledger(ASSET_OP_STREAM_GUILD_DEBIT);
	ASSERT_NE(nullptr, ledger);
	EXPECT_EQ(200u, ledger->stream_epoch()) << "旧纪元的请求不得改动账本";
}

// 闸门回 RETRY 时**不得**重置纪元,否则已见结局会凭空消失(违反 I2)。
TEST_F(AssetOpSystemTest, RetryDoesNotResetEpoch)
{
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 100));
	ASSERT_EQ(ASSET_OP_OUTCOME_APPLIED, CallDebit(1, 30, 100).outcome());

	tlsEcs.actorRegistry.emplace<PlayerFrozenComp>(player);
	const auto frozen = CallDebit(1, 30, 200);
	EXPECT_EQ(ASSET_OP_OUTCOME_RETRY, frozen.outcome());
	EXPECT_EQ(static_cast<uint32_t>(kAssetFrozen), frozen.reason().id());

	const auto* ledger = Ledger(ASSET_OP_STREAM_GUILD_DEBIT);
	ASSERT_NE(nullptr, ledger);
	EXPECT_EQ(100u, ledger->stream_epoch());

	tlsEcs.actorRegistry.remove<PlayerFrozenComp>(player);
	EXPECT_EQ(ASSET_OP_OUTCOME_APPLIED, CallDebit(1, 30, 100).outcome()) << "旧纪元结局仍在";
	EXPECT_EQ(70u, Gold());
}

// ── 包内容 ──────────────────────────────────────────────────────────────────

TEST_F(AssetOpSystemTest, DebitBundleInvalidRecorded)
{
	// 本例验证背包已加载的玩家;缺背包的 Debit 与 Credit 行为由后续用例分别覆盖。
	GiveBags();
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 100));

	// Debit v1 只收恰好 1 条货币、0 件物品。
	auto withItem = MakeCurrencyRequest(ASSET_OP_STREAM_GUILD_DEBIT, 1, 30, TX_GUILD_DONATE);
	auto* item = withItem.mutable_bundle()->add_items();
	item->set_config_id(10);
	item->set_count(1);
	SignForTest("debit", withItem);
	::AssetOpResponse response;
	PlayerAssetOpSystem::Debit(withItem, response);

	EXPECT_EQ(ASSET_OP_OUTCOME_REJECTED, response.outcome());
	EXPECT_EQ(static_cast<uint32_t>(kAssetInvalidBundle), response.reason().id());
	EXPECT_EQ(100u, Gold());

	// 已记账的结局只证明原始请求;同 seq 改成另一份合法包不能借用其收据。
	::AssetOpResponse itemReplay;
	PlayerAssetOpSystem::Debit(withItem, itemReplay);
	EXPECT_EQ(ASSET_OP_OUTCOME_REJECTED, itemReplay.outcome());
	EXPECT_EQ(static_cast<uint32_t>(kAssetInvalidBundle), itemReplay.reason().id());
	EXPECT_EQ(100u, Gold());
	EXPECT_EQ(ASSET_OP_OUTCOME_UNKNOWN, CallDebit(1, 30).outcome());
	EXPECT_EQ(100u, Gold());

	// 2 条货币同样违反 Debit v1 的"恰好 1 条货币、0 件物品"(§4.14.2 点名的第二个子例);
	// 换 seq 2,免得撞上已记账的 seq 1。
	auto twoCurrencies = MakeCurrencyRequest(ASSET_OP_STREAM_GUILD_DEBIT, 2, 30, TX_GUILD_DONATE);
	auto* extra = twoCurrencies.mutable_bundle()->add_currencies();
	extra->set_currency_type(kCurrencyDiamond);
	extra->set_amount(5);
	SignForTest("debit", twoCurrencies);
	::AssetOpResponse twoResponse;
	PlayerAssetOpSystem::Debit(twoCurrencies, twoResponse);

	EXPECT_EQ(ASSET_OP_OUTCOME_REJECTED, twoResponse.outcome());
	EXPECT_EQ(static_cast<uint32_t>(kAssetInvalidBundle), twoResponse.reason().id());
	EXPECT_EQ(100u, Gold());
	::AssetOpResponse twoReplay;
	PlayerAssetOpSystem::Debit(twoCurrencies, twoReplay);
	EXPECT_EQ(ASSET_OP_OUTCOME_REJECTED, twoReplay.outcome()) << "原请求已记账";
	EXPECT_EQ(static_cast<uint32_t>(kAssetInvalidBundle), twoReplay.reason().id());
	EXPECT_EQ(100u, Gold());
	EXPECT_EQ(ASSET_OP_OUTCOME_UNKNOWN, CallDebit(2, 30).outcome()) << "变包不能借用原收据";
	EXPECT_EQ(100u, Gold());
}

TEST_F(AssetOpSystemTest, DebitWithItemWithoutBagsRejectedAndRecorded)
{
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 100));
	ASSERT_FALSE(tlsEcs.actorRegistry.any_of<PlayerBagsComp>(player));

	// Debit 不写物品,非法物品包应固定为拒绝,不能因缺背包先返回未记账的 RETRY。
	auto request = MakeCurrencyRequest(ASSET_OP_STREAM_GUILD_DEBIT, 1, 30, TX_GUILD_DONATE);
	auto* item = request.mutable_bundle()->add_items();
	item->set_config_id(10);
	item->set_count(1);
	SignForTest("debit", request);
	::AssetOpResponse response;
	PlayerAssetOpSystem::Debit(request, response);

	EXPECT_EQ(ASSET_OP_OUTCOME_REJECTED, response.outcome());
	EXPECT_EQ(static_cast<uint32_t>(kAssetInvalidBundle), response.reason().id());
	EXPECT_EQ(1, g_persistCalls);
	::AssetOpResponse replay;
	PlayerAssetOpSystem::Debit(request, replay);
	EXPECT_EQ(ASSET_OP_OUTCOME_REJECTED, replay.outcome()) << "原包重投应返回已记录的拒绝";
	EXPECT_EQ(static_cast<uint32_t>(kAssetInvalidBundle), replay.reason().id());
	const auto changedBundle = CallDebit(1, 30);
	EXPECT_EQ(ASSET_OP_OUTCOME_UNKNOWN, changedBundle.outcome()) << "同 seq 改包不能借用原收据";
	EXPECT_EQ(static_cast<uint32_t>(kAssetInvalidBundle), changedBundle.reason().id());
	EXPECT_EQ(100u, Gold());
	EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerBagsComp>(player));
}

// Credit 确实需要写物品,缺持久背包时仍须整体重试,不能为了修复 Debit 而放开这道门禁。
// 请求须先通过配表校验；用真实配表保证本用例的物品载荷合法。
// 背包未加载时仍应在分配物品号或修改资产之前整体返回 RETRY。
TEST_F(AssetOpSystemTest, CreditMissingBagsRetriesBeforeAnyMixedBundleMutation)
{
	ASSERT_TRUE(ItemTableAvailable()) << "真实物品配置是合法载荷的前置，不能以坏包替代背包未加载场景";
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 100));
	ASSERT_FALSE(tlsEcs.actorRegistry.any_of<PlayerBagsComp>(player));
	const auto ledgerBefore = tlsEcs.actorRegistry.get<PlayerAssetOpLedgerComp>(player).SerializeAsString();
	const auto issuedBefore = tlsGuidSegmentRegistry.Get(GuidKind::kItem).GetStats().issued;
	PlayerAssetOpSystem::SetAddCurrencyFnForTest(&FakeAddCurrency);

	auto request = MakeCurrencyRequest(ASSET_OP_STREAM_GUILD_CREDIT, 1, 30, TX_GUILD_SHOP);
	auto* item = request.mutable_bundle()->add_items();
	item->set_config_id(10);
	item->set_count(1);
	const auto response = CallCredit(request);

	EXPECT_EQ(ASSET_OP_OUTCOME_RETRY, response.outcome());
	EXPECT_EQ(static_cast<uint32_t>(kAssetPlayerNotHere), response.reason().id());
	EXPECT_FALSE(response.durable());
	EXPECT_FALSE(response.partial());
	EXPECT_EQ(100u, Gold());
	EXPECT_EQ(ledgerBefore, tlsEcs.actorRegistry.get<PlayerAssetOpLedgerComp>(player).SerializeAsString());
	EXPECT_EQ(issuedBefore, tlsGuidSegmentRegistry.Get(GuidKind::kItem).GetStats().issued);
	EXPECT_EQ(0, g_addCurrencyCalls);
	EXPECT_EQ(0, g_persistCalls);
	EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerBagsComp>(player));
}

// v1 不支持的 P2 字段(item_uuids / pet_id)现在是**记账式终局拒绝**(§4.9 第 8 步)。
//
// 2026-09-19 之前这里断言的是相反行为("忽略、不记账"),理由是这两个字段没进签名串,
// 攻击者能在一条合法签名的请求上追加 pet_id 重发、把该 seq 永久钉成 REJECTED。
// 现在 canonical 已扩成 `…;u=…;p=…`,改任一字段签名即失效(见
// AssetOpAuthTest.SignatureCoversGuidAndPetTamper),追加攻击不复存在,
// 于是按规格记账才是对的 —— Go 能当场终结并退回业务,不必让 outbox 行永远 PENDING。
TEST_F(AssetOpSystemTest, UnsupportedP2FieldsRejectedAndRecorded)
{
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 100));

	auto withPet = MakeCurrencyRequest(ASSET_OP_STREAM_GUILD_DEBIT, 1, 30, TX_GUILD_DONATE);
	withPet.mutable_bundle()->set_pet_id(1);
	SignForTest("debit", withPet);
	::AssetOpResponse petResponse;
	PlayerAssetOpSystem::Debit(withPet, petResponse);

	EXPECT_EQ(ASSET_OP_OUTCOME_REJECTED, petResponse.outcome());
	EXPECT_EQ(static_cast<uint32_t>(kAssetInvalidBundle), petResponse.reason().id());
	EXPECT_EQ(100u, Gold()) << "拒绝不改资产";
	EXPECT_NE(nullptr, Ledger(ASSET_OP_STREAM_GUILD_DEBIT)) << "已记账:结局固定";
	::AssetOpResponse petReplay;
	PlayerAssetOpSystem::Debit(withPet, petReplay);
	EXPECT_EQ(ASSET_OP_OUTCOME_REJECTED, petReplay.outcome()) << "原请求重查取回同一结局";
	EXPECT_EQ(static_cast<uint32_t>(kAssetInvalidBundle), petReplay.reason().id());
	EXPECT_EQ(100u, Gold());
	EXPECT_EQ(ASSET_OP_OUTCOME_UNKNOWN, CallDebit(1, 30).outcome()) << "同 seq 变包没有匹配身份的收据";
	EXPECT_EQ(100u, Gold());

	// item_uuids 同理,Credit 方向也一样。
	GiveBags();
	auto withUuids = MakeCurrencyRequest(ASSET_OP_STREAM_GUILD_CREDIT, 1, 30, TX_GUILD_SHOP);
	withUuids.mutable_bundle()->add_item_uuids(123456789);
	const auto uuidResponse = CallCredit(withUuids);
	EXPECT_EQ(ASSET_OP_OUTCOME_REJECTED, uuidResponse.outcome());
	EXPECT_EQ(static_cast<uint32_t>(kAssetInvalidBundle), uuidResponse.reason().id());
	EXPECT_NE(nullptr, Ledger(ASSET_OP_STREAM_GUILD_CREDIT)) << "已记账";
}

// 篡改仍然挡得住,只是改由**签名**来挡,而不是靠信封档忽略载荷。
TEST_F(AssetOpSystemTest, TamperedP2FieldsFailAuthNotRecorded)
{
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 100));

	// 攻击者拿到一条合法请求:先按真实载荷签名,再追加字段。
	auto tampered = MakeCurrencyRequest(ASSET_OP_STREAM_GUILD_DEBIT, 1, 30, TX_GUILD_DONATE);
	SignForTest("debit", tampered);
	tampered.mutable_bundle()->set_pet_id(1);
	::AssetOpResponse tamperedResponse;
	PlayerAssetOpSystem::Debit(tampered, tamperedResponse);

	EXPECT_EQ(ASSET_OP_OUTCOME_UNKNOWN, tamperedResponse.outcome()) << "签名已覆盖 pet_id,验签直接失败";
	EXPECT_EQ(static_cast<uint32_t>(kAssetAuthFailed), tamperedResponse.reason().id());
	EXPECT_EQ(100u, Gold());
	EXPECT_EQ(nullptr, Ledger(ASSET_OP_STREAM_GUILD_DEBIT)) << "验签失败不记账:篡改包不得钉死结局";
	EXPECT_EQ(0, g_persistCalls);

	// 真实的那笔仍然扣得成 —— 这正是"验签失败不记账"要保住的东西。
	EXPECT_EQ(ASSET_OP_OUTCOME_APPLIED, CallDebit(1, 30).outcome());
	EXPECT_EQ(70u, Gold());
}

uint64_t AssetOpMetricSample(const std::string& series);

// 本节点 Item 表里查不到的配置是版本错位,不是坏包(2026-11-11,混版本持久字段保护设计 §13 第 10 条):表行只增不删
// (cfg_ids_permanent,导表器守住),查不到只可能是更新版本或尚未热更到本节点的行。回 RETRY + kFeatureUnavailable,
// 不记账、不存盘;原先记终态拒绝会让对侧白白退款、交易转人工。配置号 0 在任何版本上都不合法,照旧记终态拒绝。
TEST_F(AssetOpSystemTest, CreditWithItemConfigUnknownToThisNodeRetriesWithoutRecording)
{
	GiveBags();
	auto request = MakeCurrencyRequest(ASSET_OP_STREAM_GUILD_CREDIT, 1, 30, TX_GUILD_SHOP);
	request.mutable_bundle()->clear_currencies();
	auto* item = request.mutable_bundle()->add_items();
	item->set_config_id(999999999); // 本节点 Item 表里没有
	item->set_count(1);
	// 2026-11-27 起同一处计 scene_asset_op_version_skew_total{where="asset_config"};其余 where 也都以当前值导出。
	for (const char* where : {"asset_debit", "asset_recall_debt", "asset_recall", "asset_request", "asset_currency", "asset_config"})
	{
		EXPECT_NE(AssetOpMetricSample(std::string("scene_asset_op_version_skew_total{where=\"") + where + "\"}"), UINT64_MAX) << where;
	}
	const std::string configSkew = "scene_asset_op_version_skew_total{where=\"asset_config\"}";
	const uint64_t configSkewBefore = AssetOpMetricSample(configSkew);

	const auto response = CallCredit(request);
	EXPECT_EQ(AssetOpMetricSample(configSkew), configSkewBefore + 1);
	EXPECT_EQ(ASSET_OP_OUTCOME_RETRY, response.outcome()) << "版本错位不得记终态";
	EXPECT_EQ(static_cast<uint32_t>(kFeatureUnavailable), response.reason().id());
	EXPECT_EQ(nullptr, Ledger(ASSET_OP_STREAM_GUILD_CREDIT)) << "RETRY 不记账";
	EXPECT_EQ(0, g_persistCalls) << "不存盘";

	item->set_config_id(0);
	const auto zero = CallCredit(request);
	EXPECT_EQ(ASSET_OP_OUTCOME_REJECTED, zero.outcome()) << "配置号 0 在任何版本上都不合法";
	EXPECT_EQ(static_cast<uint32_t>(kAssetInvalidBundle), zero.reason().id());
}

// 同一配置写了两行与版本无关:在任何版本上都是坏包,照旧记终态拒绝,不能因为配置查不到就无限重投(确定性校验排在 8b 之前)。
TEST_F(AssetOpSystemTest, DuplicateItemConfigUnknownToThisNodeIsStillRejected)
{
	GiveBags();
	auto request = MakeCurrencyRequest(ASSET_OP_STREAM_GUILD_CREDIT, 1, 30, TX_GUILD_SHOP);
	request.mutable_bundle()->clear_currencies();
	for (int i = 0; i < 2; ++i)
	{
		auto* item = request.mutable_bundle()->add_items();
		item->set_config_id(999999999);
		item->set_count(1);
	}
	const auto response = CallCredit(request);
	EXPECT_EQ(ASSET_OP_OUTCOME_REJECTED, response.outcome());
	EXPECT_EQ(static_cast<uint32_t>(kAssetInvalidBundle), response.reason().id());
}

// 按数量扣出的配置在本节点表里查不到:同样是版本错位,回 RETRY、不记账。
TEST_F(AssetOpSystemTest, QuantityDebitOfItemConfigUnknownToThisNodeRetriesWithoutRecording)
{
	GiveBags();
	::AssetOpRequest request = MakeCurrencyRequest(ASSET_OP_STREAM_TRADE_DEBIT, 1, 1, TX_TRADE);
	request.clear_bundle();
	auto* item = request.mutable_bundle()->add_items();
	item->set_config_id(999999999);
	item->set_count(1);
	SignForTest("debit", request, "trade");
	::AssetOpResponse response;
	PlayerAssetOpSystem::Debit(request, response);
	EXPECT_EQ(ASSET_OP_OUTCOME_RETRY, response.outcome());
	EXPECT_EQ(static_cast<uint32_t>(kFeatureUnavailable), response.reason().id());
	EXPECT_EQ(nullptr, Ledger(ASSET_OP_STREAM_TRADE_DEBIT)) << "RETRY 不记账";
}

// ── 发放 ────────────────────────────────────────────────────────────────────

TEST_F(AssetOpSystemTest, CreditWithDebtClawback)
{
	// 补缴:欠款先扣属于正常应用,记 APPLIED。
	ASSERT_EQ(static_cast<uint32_t>(kSuccess), CurrencySystem::AttachDebt(player, kCurrencyGold, 50, "test", "gm"));

	const auto request = MakeCurrencyRequest(ASSET_OP_STREAM_GUILD_CREDIT, 1, 30, TX_GUILD_SHOP);
	const auto response = CallCredit(request);

	EXPECT_EQ(ASSET_OP_OUTCOME_APPLIED, response.outcome());
	EXPECT_FALSE(response.partial());
	EXPECT_EQ(0u, Gold()) << "30 全额抵扣欠款,到手 0";
}

// 缺运行时货币状态也属于加载未完成:混合包必须在校验包内容、加物品或发币之前整体重试。
// 不依赖 Item 表、不跳过:有表时旧实现会先加物品再在发币处失败,无表时会误记成终局拒绝;
// 两种旧路径都不满足本例要求的 RETRY / kAssetPlayerNotHere 和账本原样。
TEST_F(AssetOpSystemTest, CreditMissingCurrencyRuntimeRetriesBeforeAnyMixedBundleMutation)
{
	GiveBags();
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 100));
	auto& inventory = tlsEcs.actorRegistry.get<PlayerBagsComp>(player).bags[kInventory];
	const auto occupiedBefore = inventory.OccupiedGridCount();
	const auto itemCountBefore = inventory.GetTotalItemCount(10);
	const auto currencyBefore = tlsEcs.actorRegistry.get<CurrencyComp>(player).SerializeAsString();
	const auto ledgerBefore = tlsEcs.actorRegistry.get<PlayerAssetOpLedgerComp>(player).SerializeAsString();
	const auto issuedBefore = tlsGuidSegmentRegistry.Get(GuidKind::kItem).GetStats().issued;
	tlsEcs.actorRegistry.remove<PlayerCurrencyComp>(player);
	PlayerAssetOpSystem::SetAddCurrencyFnForTest(&FakeAddCurrency);

	auto request = MakeCurrencyRequest(ASSET_OP_STREAM_GUILD_CREDIT, 1, 30, TX_GUILD_SHOP);
	auto* item = request.mutable_bundle()->add_items();
	item->set_config_id(10);
	item->set_count(1);
	const auto response = CallCredit(request);

	EXPECT_EQ(ASSET_OP_OUTCOME_RETRY, response.outcome());
	EXPECT_EQ(static_cast<uint32_t>(kAssetPlayerNotHere), response.reason().id());
	EXPECT_FALSE(response.durable());
	EXPECT_FALSE(response.partial());
	EXPECT_EQ(occupiedBefore, inventory.OccupiedGridCount());
	EXPECT_EQ(itemCountBefore, inventory.GetTotalItemCount(10));
	EXPECT_EQ(currencyBefore, tlsEcs.actorRegistry.get<CurrencyComp>(player).SerializeAsString());
	EXPECT_EQ(ledgerBefore, tlsEcs.actorRegistry.get<PlayerAssetOpLedgerComp>(player).SerializeAsString());
	EXPECT_EQ(nullptr, Ledger(ASSET_OP_STREAM_GUILD_CREDIT));
	EXPECT_EQ(issuedBefore, tlsGuidSegmentRegistry.Get(GuidKind::kItem).GetStats().issued);
	EXPECT_EQ(0, g_addCurrencyCalls);
	EXPECT_EQ(0, g_persistCalls);
	EXPECT_EQ(0, g_persistSkippedCalls);
	EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerCurrencyComp>(player));
}

TEST_F(AssetOpSystemTest, CreditBlockedRejected)
{
	ASSERT_EQ(kSuccess, CurrencySystem::BlockCurrency(player, kCurrencyGold));

	const auto request = MakeCurrencyRequest(ASSET_OP_STREAM_GUILD_CREDIT, 1, 30, TX_GUILD_SHOP);
	const auto response = CallCredit(request);

	EXPECT_EQ(ASSET_OP_OUTCOME_REJECTED, response.outcome());
	EXPECT_EQ(static_cast<uint32_t>(kAssetBlocked), response.reason().id());
	EXPECT_EQ(0u, Gold());

	// 已记账:解封后同 seq 仍然是拒绝。
	ASSERT_EQ(kSuccess, CurrencySystem::UnblockCurrency(player, kCurrencyGold));
	EXPECT_EQ(ASSET_OP_OUTCOME_REJECTED, CallCredit(request).outcome());
	EXPECT_EQ(0u, Gold());
}

// 追杀令本金退还发布人(TX_GUILD_BOUNTY_REFUND:到期原路退回、撕单退发布人的那一半)退的是他本人托管的银两,不是新增获得:
// 发布人被封禁获取金币,退款照常入账。同一流上的赏金(TX_GUILD_BOUNTY_PAYOUT)仍是新增获得,照常记终局拒绝。
// 2026-12-07 之前退款复用 TX_GUILD_BOUNTY_PAYOUT,被封禁的发布人这笔退款被判终局拒绝,本金就此消失。
TEST_F(AssetOpSystemTest, BountyRefundOfOwnEscrowIgnoresCurrencyGainBlock)
{
	EXPECT_FALSE(GainBlockService::CountsAsGain(TX_GUILD_BOUNTY_REFUND));
	EXPECT_TRUE(GainBlockService::CountsAsGain(TX_GUILD_BOUNTY_PAYOUT));
	ASSERT_EQ(kSuccess, CurrencySystem::BlockCurrency(player, kCurrencyGold));

	const auto payout = CallCredit(MakeCurrencyRequest(ASSET_OP_STREAM_GUILD_CREDIT, 1, 30, TX_GUILD_BOUNTY_PAYOUT));
	EXPECT_EQ(ASSET_OP_OUTCOME_REJECTED, payout.outcome()) << "赏金是新增获得,照常判封禁";
	EXPECT_EQ(static_cast<uint32_t>(kAssetBlocked), payout.reason().id());
	EXPECT_EQ(0u, Gold());

	const auto refund = CallCredit(MakeCurrencyRequest(ASSET_OP_STREAM_GUILD_CREDIT, 2, 30, TX_GUILD_BOUNTY_REFUND));
	EXPECT_EQ(ASSET_OP_OUTCOME_APPLIED, refund.outcome()) << "退回本人托管的本金不受封禁约束";
	EXPECT_FALSE(refund.partial());
	EXPECT_EQ(30u, Gold());
}

// 追杀令本金退还只许原托管的形状:恰好 1 条货币、不带物品(与帮徽退款同一道包校验)。它不判获取封禁,
// 夹带的物品会绕过封禁,所以整包记终局拒绝、一分不发(fair-monetization-v2-asset-seams.md §1.7)。
TEST_F(AssetOpSystemTest, BountyRefundCarryingAnItemIsRejectedAsAnInvalidBundle)
{
	auto withItem = MakeCurrencyRequest(ASSET_OP_STREAM_GUILD_CREDIT, 1, 30, TX_GUILD_BOUNTY_REFUND);
	auto* item = withItem.mutable_bundle()->add_items();
	item->set_config_id(10);
	item->set_count(1);
	const auto rejected = CallCredit(withItem);
	EXPECT_EQ(ASSET_OP_OUTCOME_REJECTED, rejected.outcome()) << "本金退还只退托管的那一种货币,夹带物品是坏包";
	EXPECT_EQ(static_cast<uint32_t>(kAssetInvalidBundle), rejected.reason().id());
	EXPECT_EQ(0u, Gold()) << "坏包整包拒绝,一分不发";
}

// 帮徽买断原额退回(TX_GUILD_EMBLEM_REFUND:扣款到账时帮会已解散 / 徽记编号无效)退的是下单人自己付出的灵石,不是新增获得:
// 被封禁获取该货币照常入账。退款只许原扣款包的形状 —— 恰好 1 条货币、不带物品;夹带物品整包记终局拒绝、一分不发
// (fair-monetization-v2-asset-seams.md §1.4)。
TEST_F(AssetOpSystemTest, EmblemRefundIgnoresGainBlockAndCarriesOnlyOneCurrency)
{
	EXPECT_FALSE(GainBlockService::CountsAsGain(TX_GUILD_EMBLEM_REFUND));
	ASSERT_EQ(kSuccess, CurrencySystem::BlockCurrency(player, kCurrencyGold));

	const auto refund = CallCredit(MakeCurrencyRequest(ASSET_OP_STREAM_GUILD_CREDIT, 1, 30, TX_GUILD_EMBLEM_REFUND));
	EXPECT_EQ(ASSET_OP_OUTCOME_APPLIED, refund.outcome()) << "退回本人付出的灵石不受封禁约束";
	EXPECT_FALSE(refund.partial());
	EXPECT_EQ(30u, Gold());

	auto withItem = MakeCurrencyRequest(ASSET_OP_STREAM_GUILD_CREDIT, 2, 30, TX_GUILD_EMBLEM_REFUND);
	auto* item = withItem.mutable_bundle()->add_items();
	item->set_config_id(10);
	item->set_count(1);
	const auto rejected = CallCredit(withItem);
	EXPECT_EQ(ASSET_OP_OUTCOME_REJECTED, rejected.outcome()) << "退款只退原扣款包,夹带物品是坏包";
	EXPECT_EQ(static_cast<uint32_t>(kAssetInvalidBundle), rejected.reason().id());
	EXPECT_EQ(30u, Gold()) << "坏包整包拒绝,一分不发";
}

// ── 单玩家物品获取封禁(收件箱设计 §2.2)──────────────────────────────────
// 资产转入与各入包入口共用 GainBlockService::IsItemGainBlocked;封禁是记账式终局拒绝(REJECTED kAssetBlocked),
// 判在号段余量与背包空间两道 RETRY 预检、以及任何改动之前。

// 混合包(货币 + 未封禁物品 + 本人被封禁的物品)整包拒绝:不发货币、不发另一件、不铸号,不留半笔。
// 解封后同 seq 仍是原拒绝(结局固定,I2)。
TEST_F(AssetOpSystemTest, CreditWithAPlayerBannedItemIsRejectedWholeBeforeAnyMutation)
{
	ASSERT_TRUE(ItemTableAvailable()) << "真实物品配置是合法载荷的前置";
	GiveBags();
	tlsEcs.actorRegistry.emplace<PlayerItemGainBlockComp>(player); // 生产里由加载创建
	constexpr uint32_t kBanned = 10;
	constexpr uint32_t kAllowed = 11;
	ASSERT_EQ(kSuccess, GainBlockService::BlockPlayerItemGain(player, kBanned));
	auto& inventory = tlsEcs.actorRegistry.get<PlayerBagsComp>(player).bags[kInventory];
	const auto issuedBefore = tlsGuidSegmentRegistry.Get(GuidKind::kItem).GetStats().issued;
	PlayerAssetOpSystem::SetAddCurrencyFnForTest(&FakeAddCurrency);

	auto request = MakeCurrencyRequest(ASSET_OP_STREAM_GUILD_CREDIT, 1, 30, TX_GUILD_SHOP);
	auto* allowed = request.mutable_bundle()->add_items();
	allowed->set_config_id(kAllowed);
	allowed->set_count(1);
	auto* banned = request.mutable_bundle()->add_items();
	banned->set_config_id(kBanned);
	banned->set_count(1);
	const auto response = CallCredit(request);

	EXPECT_EQ(ASSET_OP_OUTCOME_REJECTED, response.outcome());
	EXPECT_EQ(static_cast<uint32_t>(kAssetBlocked), response.reason().id());
	EXPECT_FALSE(response.partial());
	EXPECT_EQ(0u, Gold()) << "同包货币不发";
	EXPECT_EQ(0, g_addCurrencyCalls) << "拒绝发生在发币之前";
	EXPECT_EQ(0u, inventory.GetTotalItemCount(kAllowed)) << "同包未封禁的物品也不发";
	EXPECT_EQ(0u, inventory.GetTotalItemCount(kBanned));
	EXPECT_EQ(0u, inventory.OccupiedGridCount());
	EXPECT_EQ(issuedBefore, tlsGuidSegmentRegistry.Get(GuidKind::kItem).GetStats().issued) << "拒绝发生在铸号之前";
	EXPECT_NE(nullptr, Ledger(ASSET_OP_STREAM_GUILD_CREDIT)) << "记账式终局拒绝,不是 RETRY";

	ASSERT_EQ(kSuccess, GainBlockService::UnblockPlayerItemGain(player, kBanned));
	const auto replay = CallCredit(request);
	EXPECT_EQ(ASSET_OP_OUTCOME_REJECTED, replay.outcome()) << "结局固定:解封后同 seq 仍是拒绝";
	EXPECT_EQ(static_cast<uint32_t>(kAssetBlocked), replay.reason().id());
	EXPECT_EQ(0u, inventory.GetTotalItemCount(kAllowed));
}

// 背包满 + 物品被封禁:回 REJECTED kAssetBlocked,而不是「背包满、稍后重试」(封禁不是容量不足),也不改投临时格。
TEST_F(AssetOpSystemTest, CreditOfABannedItemIntoAFullBagIsRejectedNotRetried)
{
	ASSERT_TRUE(ItemTableAvailable()) << "真实物品配置是合法载荷的前置";
	GiveBags();
	tlsEcs.actorRegistry.emplace<PlayerItemGainBlockComp>(player);
	auto& bags = tlsEcs.actorRegistry.get<PlayerBagsComp>(player);
	bags.bags[kInventory].SetCapacityForRestore(0); // 塞满 = 一格都没有
	ASSERT_EQ(kSuccess, GainBlockService::BlockPlayerItemGain(player, 10));

	auto request = MakeCurrencyRequest(ASSET_OP_STREAM_GUILD_CREDIT, 1, 30, TX_GUILD_SHOP);
	request.mutable_bundle()->clear_currencies();
	auto* item = request.mutable_bundle()->add_items();
	item->set_config_id(10);
	item->set_count(1);
	const auto response = CallCredit(request);

	EXPECT_EQ(ASSET_OP_OUTCOME_REJECTED, response.outcome());
	EXPECT_EQ(static_cast<uint32_t>(kAssetBlocked), response.reason().id());
	EXPECT_EQ(0u, bags.bags[kTemporary].OccupiedGridCount()) << "不改投临时格";
	EXPECT_NE(nullptr, Ledger(ASSET_OP_STREAM_GUILD_CREDIT));
}

// 按预设完整实例转入(交易托管交付)同样过封禁判定:实例不进包,记账式终局拒绝。
TEST_F(AssetOpSystemTest, CreditOfAPlayerBannedCompleteInstanceIsRejected)
{
	ASSERT_TRUE(ItemTableAvailable()) << "真实物品配置是本用例的前置";
	ASSERT_NE(nullptr, ItemTableManager::Instance().FindByIdSilent(1).first);
	GiveBags();
	tlsEcs.actorRegistry.emplace<PlayerItemGainBlockComp>(player);
	ASSERT_EQ(kSuccess, GainBlockService::BlockPlayerItemGain(player, 1));
	auto& inventory = tlsEcs.actorRegistry.get<PlayerBagsComp>(player).bags[kInventory];
	ItemComp incoming;
	incoming.set_item_id(950199995);
	incoming.set_config_id(1);
	incoming.set_size(1);

	::AssetOpRequest credit = MakeCurrencyRequest(ASSET_OP_STREAM_TRADE_CREDIT, 1, 1, TX_TRADE);
	credit.clear_bundle();
	auto* transfer = credit.mutable_bundle()->add_item_instances();
	transfer->set_item_uuid(incoming.item_id());
	transfer->set_config_id(1);
	transfer->set_stack_size(1);
	transfer->set_instance_proto(incoming.SerializeAsString());
	SignForTest("credit", credit, "trade");
	::AssetOpResponse response;
	PlayerAssetOpSystem::Credit(credit, response);

	EXPECT_EQ(ASSET_OP_OUTCOME_REJECTED, response.outcome());
	EXPECT_EQ(static_cast<uint32_t>(kAssetBlocked), response.reason().id());
	EXPECT_EQ(nullptr, inventory.GetItemCompByGuid(incoming.item_id())) << "预设实例不进包";
	EXPECT_EQ(0u, inventory.OccupiedGridCount());
}

// 交易退回本人托管的资产(TX_AUCTION_RETURN)不是新增获得(数据覆写审计 r2-trade#1):本人被封禁获取金币、
// 这件物品与这种可叠加物品,退回照常入账、入包,不转人工。同一包按成交所得(TX_AUCTION_BUY)发,仍是记账式终局拒绝。
// 走的是真实的 CurrencySystem::AddCurrency 与 BagService::AddItems,两层封禁判断都按交易类型放行。
TEST_F(AssetOpSystemTest, TradeReturnOfOwnEscrowIgnoresGainBlocks)
{
	ASSERT_TRUE(ItemTableAvailable()) << "真实物品配置是本用例的前置";
	ASSERT_NE(nullptr, ItemTableManager::Instance().FindByIdSilent(1).first);
	GiveBags();
	tlsEcs.actorRegistry.emplace<PlayerItemGainBlockComp>(player);
	constexpr uint32_t kStackable = 10;
	ASSERT_EQ(kSuccess, CurrencySystem::BlockCurrency(player, kCurrencyGold));
	ASSERT_EQ(kSuccess, GainBlockService::BlockPlayerItemGain(player, 1));
	ASSERT_EQ(kSuccess, GainBlockService::BlockPlayerItemGain(player, kStackable));
	auto& inventory = tlsEcs.actorRegistry.get<PlayerBagsComp>(player).bags[kInventory];

	const auto credit = [&](uint64_t seq, TransactionType txType, uint64_t instanceGuid)
	{
		::AssetOpRequest request = MakeCurrencyRequest(ASSET_OP_STREAM_TRADE_CREDIT, seq, 30, txType);
		ItemComp escrowed;
		escrowed.set_item_id(instanceGuid);
		escrowed.set_config_id(1);
		escrowed.set_size(1);
		auto* transfer = request.mutable_bundle()->add_item_instances();
		transfer->set_item_uuid(escrowed.item_id());
		transfer->set_config_id(1);
		transfer->set_stack_size(1);
		transfer->set_instance_proto(escrowed.SerializeAsString());
		auto* stack = request.mutable_bundle()->add_items();
		stack->set_config_id(kStackable);
		stack->set_count(2);
		SignForTest("credit", request, "trade");
		::AssetOpResponse response;
		PlayerAssetOpSystem::Credit(request, response);
		return response;
	};

	const auto delivered = credit(1, TX_AUCTION_BUY, 950199996);
	EXPECT_EQ(ASSET_OP_OUTCOME_REJECTED, delivered.outcome()) << "成交所得照常判封禁";
	EXPECT_EQ(static_cast<uint32_t>(kAssetBlocked), delivered.reason().id());
	EXPECT_EQ(0u, Gold());
	EXPECT_EQ(nullptr, inventory.GetItemCompByGuid(950199996));

	const auto returned = credit(2, TX_AUCTION_RETURN, 950199997);
	EXPECT_EQ(ASSET_OP_OUTCOME_APPLIED, returned.outcome()) << "退回本人托管的资产不受封禁约束";
	EXPECT_FALSE(returned.partial());
	EXPECT_EQ(30u, Gold());
	EXPECT_NE(nullptr, inventory.GetItemCompByGuid(950199997));
	EXPECT_EQ(2u, inventory.GetTotalItemCount(kStackable));
	EXPECT_NE(nullptr, Ledger(ASSET_OP_STREAM_TRADE_CREDIT));
}

// 入账会让余额溢出 uint64 时,在一切改动之前记确定拒绝(数据覆写审计 r2-trade#1 一并修)。原先货币排在物品之后入账,
// 溢出要到 AddCurrency 才判:物品已经入包,成了部分到账;一点没改时又回 RETRY,永远重投。
// 判定按补缴扣还后的净额,与 AddCurrency 同一份扣还计划:欠款把这笔收入全抵掉时不溢出,照常应用。
TEST_F(AssetOpSystemTest, CreditThatWouldOverflowACurrencyIsRejectedBeforeAnyChange)
{
	ASSERT_TRUE(ItemTableAvailable()) << "真实物品配置是本用例的前置";
	GiveBags();
	constexpr uint32_t kStackable = 10;
	// 直接写余额(同 currency_add_guard_test 的 SetBalance):用 AddCurrency 堆到这么大,会顺带触发异常检测。
	constexpr uint64_t nearlyFull = std::numeric_limits<uint64_t>::max() - 5;
	auto& balances = tlsEcs.actorRegistry.get<CurrencyComp>(player);
	while (balances.values_size() <= static_cast<int>(kCurrencyGold)) balances.add_values(0);
	balances.set_values(static_cast<int>(kCurrencyGold), nearlyFull);
	ASSERT_EQ(nearlyFull, Gold());
	auto& inventory = tlsEcs.actorRegistry.get<PlayerBagsComp>(player).bags[kInventory];

	const auto credit = [&](uint64_t seq)
	{
		auto request = MakeCurrencyRequest(ASSET_OP_STREAM_GUILD_CREDIT, seq, 10, TX_GUILD_SHOP);
		auto* stack = request.mutable_bundle()->add_items();
		stack->set_config_id(kStackable);
		stack->set_count(2);
		return CallCredit(request);
	};

	EXPECT_TRUE(CurrencySystem::CreditOverflows(player, kCurrencyGold, 10));
	const auto rejected = credit(1);
	EXPECT_EQ(ASSET_OP_OUTCOME_REJECTED, rejected.outcome()) << "确定拒绝,不回 RETRY";
	EXPECT_EQ(static_cast<uint32_t>(kAssetInvalidBundle), rejected.reason().id());
	EXPECT_EQ(nearlyFull, Gold());
	EXPECT_EQ(0u, inventory.GetTotalItemCount(kStackable)) << "物品一件都不发";
	EXPECT_NE(nullptr, Ledger(ASSET_OP_STREAM_GUILD_CREDIT)) << "已记账:结局固定";
	EXPECT_EQ(ASSET_OP_OUTCOME_REJECTED, credit(1).outcome()) << "同一 seq 重投只读回放";
	EXPECT_EQ(0u, inventory.GetTotalItemCount(kStackable));

	// 欠款把这笔收入全抵掉:净入账 0,不溢出,照常应用。
	ASSERT_EQ(static_cast<uint32_t>(kSuccess), CurrencySystem::AttachDebt(player, kCurrencyGold, 50, "test", "gm"));
	EXPECT_FALSE(CurrencySystem::CreditOverflows(player, kCurrencyGold, 10));
	const auto applied = credit(2);
	EXPECT_EQ(ASSET_OP_OUTCOME_APPLIED, applied.outcome());
	EXPECT_FALSE(applied.partial());
	EXPECT_EQ(nearlyFull, Gold()) << "10 全额抵扣欠款,余额不变";
	EXPECT_EQ(2u, inventory.GetTotalItemCount(kStackable));
}

TEST_F(AssetOpSystemTest, CreditFirstCurrencyFailsRetry)
{
	// 只有 1 条货币且失败 → 一点没改,回 RETRY 且不记账(可安全重投)。
	g_addCurrencyFailAfter = 0;
	g_addCurrencyFailCode = kAssetFrozen;
	PlayerAssetOpSystem::SetAddCurrencyFnForTest(&FakeAddCurrency);

	const auto request = MakeCurrencyRequest(ASSET_OP_STREAM_GUILD_CREDIT, 1, 30, TX_GUILD_SHOP);
	const auto response = CallCredit(request);

	EXPECT_EQ(ASSET_OP_OUTCOME_RETRY, response.outcome());
	EXPECT_EQ(static_cast<uint32_t>(kAssetFrozen), response.reason().id());
	EXPECT_EQ(0u, Gold());
	EXPECT_EQ(nullptr, Ledger(ASSET_OP_STREAM_GUILD_CREDIT));
}

TEST_F(AssetOpSystemTest, CreditPartialFlagged)
{
	// 第 1 条货币到账、第 2 条失败:已有改动就不能回 RETRY(重投会重复发放),
	// 记 kAppliedPartial 并如实报 partial。
	g_addCurrencyFailAfter = 1;
	g_addCurrencyFailCode = kAssetBlocked;
	PlayerAssetOpSystem::SetAddCurrencyFnForTest(&FakeAddCurrency);

	auto request = MakeCurrencyRequest(ASSET_OP_STREAM_GUILD_CREDIT, 1, 30, TX_GUILD_SHOP);
	auto* second = request.mutable_bundle()->add_currencies();
	second->set_currency_type(kCurrencyDiamond);
	second->set_amount(5);

	const auto response = CallCredit(request);
	EXPECT_EQ(ASSET_OP_OUTCOME_APPLIED, response.outcome());
	EXPECT_TRUE(response.partial());
	EXPECT_EQ(static_cast<uint32_t>(kAssetPartialApplied), response.reason().id());
	EXPECT_EQ(30u, Gold());
	EXPECT_EQ(0u, CurrencySystem::GetBalance(player, kCurrencyDiamond));

	const auto* ledger = Ledger(ASSET_OP_STREAM_GUILD_CREDIT);
	ASSERT_NE(nullptr, ledger);
	EXPECT_TRUE(IsAssetOpPartial(*ledger, 1));

	// 重查仍然 partial(粘性),Go 据此转人工补偿而不是对侧入账。
	const auto again = CallCredit(request);
	EXPECT_EQ(ASSET_OP_OUTCOME_APPLIED, again.outcome());
	EXPECT_TRUE(again.partial());
	EXPECT_EQ(30u, Gold());
}

TEST_F(AssetOpSystemTest, CreditBagFullRetry)
{
	if (!ItemTableAvailable())
	{
		GTEST_SKIP() << "Item 表未随 currency_test 部署,跳过物品发放用例";
	}
	GiveBags();
	auto& bags = tlsEcs.actorRegistry.get<PlayerBagsComp>(player);
	bags.bags[kInventory].SetCapacityForRestore(0); // 塞满 = 一格都没有

	auto request = MakeCurrencyRequest(ASSET_OP_STREAM_GUILD_CREDIT, 1, 30, TX_GUILD_SHOP);
	request.mutable_bundle()->clear_currencies();
	auto* item = request.mutable_bundle()->add_items();
	item->set_config_id(10);
	item->set_count(1);

	const auto full = CallCredit(request);
	EXPECT_EQ(ASSET_OP_OUTCOME_RETRY, full.outcome());
	EXPECT_EQ(static_cast<uint32_t>(kAssetBagFull), full.reason().id());
	EXPECT_EQ(nullptr, Ledger(ASSET_OP_STREAM_GUILD_CREDIT)) << "背包满不记账";

	bags.bags[kInventory].SetCapacityForRestore(10);
	const auto afterSpace = CallCredit(request);
	EXPECT_EQ(ASSET_OP_OUTCOME_APPLIED, afterSpace.outcome());
	EXPECT_FALSE(afterSpace.partial());
}

// ── durable / 存盘限频 ──────────────────────────────────────────────────────

TEST_F(AssetOpSystemTest, ResaveThrottle)
{
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 100));
	ASSERT_EQ(ASSET_OP_OUTCOME_APPLIED, CallDebit(1, 30).outcome());
	ASSERT_EQ(1, g_persistCalls);

	// 时间不前进:连查 3 次也不再触发存盘。
	for (int i = 0; i < 3; ++i)
	{
		const auto response = CallDebit(1, 30);
		EXPECT_EQ(ASSET_OP_OUTCOME_APPLIED, response.outcome());
		EXPECT_FALSE(response.durable());
	}
	EXPECT_EQ(1, g_persistCalls);

	g_fakeNowMs += kAssetOpResaveMinIntervalMs;
	EXPECT_EQ(ASSET_OP_OUTCOME_APPLIED, CallDebit(1, 30).outcome());
	EXPECT_EQ(2, g_persistCalls) << "过了限频窗口才允许再请求一次存盘";
}

// Redis快照已含结局仍不能证明SQL提交；重查必须有机会补发强制保存来重建SQL证据。
TEST_F(AssetOpSystemTest, RedisDurableCanRebuildSQLCommitProof)
{
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 100));
	ASSERT_EQ(ASSET_OP_OUTCOME_APPLIED, CallDebit(1, 30).outcome());
	CompleteFakeSave();

	g_fakeNowMs += kAssetOpResaveMinIntervalMs;
	const int before = g_persistCalls;

	const auto response = CallDebit(1, 30);
	EXPECT_EQ(ASSET_OP_OUTCOME_APPLIED, response.outcome());
	EXPECT_TRUE(response.durable());
	EXPECT_EQ(before + 1, g_persistCalls) << "Redis durable不应阻止SQL证据修复";
}

// 脏比较判定"与上次落盘逐字段相等"→ SavePlayer 返回 false。
// 那不是"没落盘",而是"盘上已经是这份",durable 必须为真(§4.6)。
// 用 FakePersistSkippedButOnDisk 才能真正走到这条分支:快照若已含结局,
// PersistAndProbeDurable 根本不会被调用。
TEST_F(AssetOpSystemTest, SkippedSaveMeansDurable)
{
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 100));
	ASSERT_EQ(ASSET_OP_OUTCOME_APPLIED, CallDebit(1, 30).outcome());
	ASSERT_FALSE(CallDebit(1, 30).durable()) << "落盘回调还没到";

	// 换成"不写盘,但盘上已经是这份"的假存盘,并放开限频窗口。
	PlayerAssetOpSystem::SetPersistFnForTest(&FakePersistSkippedButOnDisk);
	g_fakeNowMs += kAssetOpResaveMinIntervalMs;

	const auto response = CallDebit(1, 30);
	EXPECT_EQ(ASSET_OP_OUTCOME_APPLIED, response.outcome());
	EXPECT_TRUE(response.durable()) << "不写盘 ≠ 没落盘";
	EXPECT_EQ(1, g_persistSkippedCalls) << "确实走到了 PersistAndProbeDurable";
}

TEST_F(AssetOpSystemTest, AbortDurableAfterSave)
{
	const auto aborted = CallAbort(5);
	EXPECT_EQ(ASSET_OP_OUTCOME_REJECTED, aborted.outcome());
	EXPECT_EQ(0u, aborted.reason().id());
	EXPECT_FALSE(aborted.durable());

	CompleteFakeSave();
	g_fakeNowMs += kAssetOpResaveMinIntervalMs;

	const auto again = CallAbort(5);
	EXPECT_EQ(ASSET_OP_OUTCOME_REJECTED, again.outcome());
	EXPECT_TRUE(again.durable()) << "REJECTED 也必须 durable 才允许 Go 终结(I4 / C9)";
}

// ── 归属围栏(B4c,08-save-owner-fence.md §8.2.1)──────────────────────────────
//
// owner_epoch == 0 按构造不可达(角色登记拒掉);真出现时这个实体的存盘一律被拒,记下的结局永远落不了盘。
// 所以改动类 RPC 在无围栏的实体上一律 RETRY、不记账、不触发存盘(2026-12-05 订正:原文说走无守卫的旧 Save,
// 那条路已随 Redis 存档路径删除)。

// PlayerAssetOpSystem::WriteMetrics 此刻输出里一条样本的值,没有这一条返回 UINT64_MAX。样本行在行首,
// # HELP 行里也出现无标签的族名,所以按 "\n族名 " 找。
uint64_t AssetOpMetricSample(const std::string& series)
{
	prometheus_text::Writer writer;
	PlayerAssetOpSystem::WriteMetrics(writer);
	EXPECT_EQ(writer.DroppedSamples(), 0u);
	const std::string& text = writer.Text();
	const auto at = text.find("\n" + series + " ");
	return at == std::string::npos ? UINT64_MAX : std::stoull(text.substr(at + series.size() + 2));
}

// E1:epoch == 0 时 Debit / Credit / AbortDebit 都不记账。
// 2026-11-27 起每一次这样被挡都计 scene_asset_op_owner_epoch_unknown_total(告警 SceneAssetOpOwnerEpochUnknown 读它)。
TEST_F(AssetOpSystemTest, OwnerEpochZeroRetryNotRecorded)
{
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 100));
	tlsEcs.actorRegistry.get<PlayerOwnerEpochComp>(player).epoch = 0;
	const uint64_t blockedBefore = AssetOpMetricSample("scene_asset_op_owner_epoch_unknown_total");
	ASSERT_NE(blockedBefore, UINT64_MAX);

	const auto debit = CallDebit(1, 30);
	EXPECT_EQ(AssetOpMetricSample("scene_asset_op_owner_epoch_unknown_total"), blockedBefore + 1);
	EXPECT_EQ(ASSET_OP_OUTCOME_RETRY, debit.outcome());
	EXPECT_EQ(static_cast<uint32_t>(kAssetFrozen), debit.reason().id())
		<< "对玩家是\"角色迁移中,稍后自动重试\";kAssetBlocked 是货币封禁的文案";
	EXPECT_FALSE(debit.durable());

	const auto credit = CallCredit(MakeCurrencyRequest(ASSET_OP_STREAM_GUILD_CREDIT, 1, 30, TX_GUILD_SHOP));
	EXPECT_EQ(ASSET_OP_OUTCOME_RETRY, credit.outcome());
	EXPECT_EQ(static_cast<uint32_t>(kAssetFrozen), credit.reason().id());

	const auto aborted = CallAbort(2);
	EXPECT_EQ(ASSET_OP_OUTCOME_RETRY, aborted.outcome()) << "中止占位也是一笔账本改动,同样会被抹掉";
	EXPECT_EQ(static_cast<uint32_t>(kAssetFrozen), aborted.reason().id());

	EXPECT_EQ(100u, Gold());
	EXPECT_EQ(nullptr, Ledger(ASSET_OP_STREAM_GUILD_DEBIT)) << "RETRY 不记账";
	EXPECT_EQ(nullptr, Ledger(ASSET_OP_STREAM_GUILD_CREDIT));
	EXPECT_EQ(0, g_persistCalls) << "资产通道不在无围栏的实体上引发存盘";
}

// E2:组件缺失与 epoch == 0 同样处理(fail-closed)。
TEST_F(AssetOpSystemTest, OwnerEpochMissingRetryNotRecorded)
{
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 100));
	tlsEcs.actorRegistry.remove<PlayerOwnerEpochComp>(player);

	const auto debit = CallDebit(1, 30);
	EXPECT_EQ(ASSET_OP_OUTCOME_RETRY, debit.outcome());
	EXPECT_EQ(static_cast<uint32_t>(kAssetFrozen), debit.reason().id());
	EXPECT_EQ(100u, Gold());
	EXPECT_EQ(nullptr, Ledger(ASSET_OP_STREAM_GUILD_DEBIT));
	EXPECT_EQ(0, g_persistCalls);
}

// E3:已见 seq 的只读答复不受闸影响,但 epoch == 0 时不补存 —— 这样的存盘反正会被拒,不该由资产通道引发。
TEST_F(AssetOpSystemTest, OwnerEpochZeroSeenSeqAnswersWithoutResave)
{
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 100));
	ASSERT_EQ(ASSET_OP_OUTCOME_APPLIED, CallDebit(1, 30).outcome()) << "epoch == 1 时照常记账";
	const int persistAfterApply = g_persistCalls;

	tlsEcs.actorRegistry.get<PlayerOwnerEpochComp>(player).epoch = 0;
	g_fakeNowMs += kAssetOpResaveMinIntervalMs; // 限频窗口已过,若不设闸本该补存

	const auto seen = CallDebit(1, 30);
	EXPECT_EQ(ASSET_OP_OUTCOME_APPLIED, seen.outcome()) << "已见 seq 回原结局,不经改动闸";
	EXPECT_FALSE(seen.durable()) << "快照里还没有这笔,如实报未落盘";
	EXPECT_EQ(persistAfterApply, g_persistCalls) << "无围栏时不补存";
	EXPECT_EQ(70u, Gold()) << "绝不重扣";

	CompleteFakeSave();
	const auto afterUnfencedSave = CallDebit(1, 30);
	EXPECT_FALSE(afterUnfencedSave.durable()) << "epoch == 0 时没有受围栏提交证据,绝不能报 durable";

	tlsEcs.actorRegistry.get<PlayerOwnerEpochComp>(player).epoch = 1;
	CompleteFakeSave();
	const auto afterFencedSave = CallDebit(1, 30);
	EXPECT_TRUE(afterFencedSave.durable()) << "当前所有权代次确认提交后才报 durable";
}

// E3b:未绑定提交证据(只调用 Replace 未经 RememberCommit)或代次失配的快照,Debit 与 AckReceipt 都不能报 durable。
TEST_F(AssetOpSystemTest, UncommittedOrStaleEpochSnapshotNeverReportsDurable)
{
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 100));
	auto tradeReq = MakeCurrencyRequest(ASSET_OP_STREAM_TRADE_DEBIT, 1, 30, TX_TRADE);
	SignForTest("debit", tradeReq, "trade");
	::AssetOpResponse debitResp;
	PlayerAssetOpSystem::Debit(tradeReq, debitResp);
	ASSERT_EQ(ASSET_OP_OUTCOME_APPLIED, debitResp.outcome());

	// 1) 未经 RememberCommit 的裸 Replace(committed_owner_epoch/committed_save_seq 为 0)
	CaptureLedgerSnapshot(player, /*ownerEpoch=*/0, /*saveSeq=*/0);
	debitResp.Clear();
	PlayerAssetOpSystem::Debit(tradeReq, debitResp);
	EXPECT_EQ(ASSET_OP_OUTCOME_APPLIED, debitResp.outcome());
	EXPECT_FALSE(debitResp.durable());

	// 2) 旧代次提交的快照(committed_owner_epoch != 当前 owner->epoch)
	CaptureLedgerSnapshot(player, /*ownerEpoch=*/99, /*saveSeq=*/1);
	debitResp.Clear();
	PlayerAssetOpSystem::Debit(tradeReq, debitResp);
	EXPECT_EQ(ASSET_OP_OUTCOME_APPLIED, debitResp.outcome());
	EXPECT_FALSE(debitResp.durable());

	// 3) 当前代次提交后 Debit 才报 durable
	CompleteFakeSave();
	debitResp.Clear();
	PlayerAssetOpSystem::Debit(tradeReq, debitResp);
	EXPECT_EQ(ASSET_OP_OUTCOME_APPLIED, debitResp.outcome());
	EXPECT_TRUE(debitResp.durable());

	// 4) AckReceipt 同样校验快照提交代次:先未绑定提交证据、再旧代次、最后当前代次提交。
	CaptureLedgerSnapshot(player, /*ownerEpoch=*/0, /*saveSeq=*/0);
	SignForTest("ack_receipt", tradeReq, "trade");
	::AssetOpResponse ackResp;
	PlayerAssetOpSystem::AckReceipt(tradeReq, ackResp);
	EXPECT_EQ(ASSET_OP_OUTCOME_APPLIED, ackResp.outcome());
	EXPECT_FALSE(ackResp.durable());

	CaptureLedgerSnapshot(player, /*ownerEpoch=*/99, /*saveSeq=*/2);
	ackResp.Clear();
	PlayerAssetOpSystem::AckReceipt(tradeReq, ackResp);
	EXPECT_EQ(ASSET_OP_OUTCOME_APPLIED, ackResp.outcome());
	EXPECT_FALSE(ackResp.durable());

	CompleteFakeSave();
	ackResp.Clear();
	PlayerAssetOpSystem::AckReceipt(tradeReq, ackResp);
	EXPECT_EQ(ASSET_OP_OUTCOME_APPLIED, ackResp.outcome());
	EXPECT_TRUE(ackResp.durable());
}

// E4:闸只看当前 epoch,不留粘性状态 —— 铸造之后同一 seq 重投照常应用。
TEST_F(AssetOpSystemTest, OwnerEpochMintedLaterAppliesSameSeq)
{
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 100));
	tlsEcs.actorRegistry.get<PlayerOwnerEpochComp>(player).epoch = 0;
	ASSERT_EQ(ASSET_OP_OUTCOME_RETRY, CallDebit(1, 30).outcome());

	tlsEcs.actorRegistry.get<PlayerOwnerEpochComp>(player).epoch = 7;
	const auto applied = CallDebit(1, 30);
	EXPECT_EQ(ASSET_OP_OUTCOME_APPLIED, applied.outcome());
	EXPECT_EQ(70u, Gold());
	EXPECT_EQ(1, g_persistCalls);
}
TEST_F(AssetOpSystemTest, ReceiptAckRequiresMatchingCorrelationAndKeepsOriginalOutcome)
{
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 100));
	auto ack = MakeCurrencyRequest(ASSET_OP_STREAM_TRADE_DEBIT, 1, 30, TX_TRADE);
	SignForTest("debit", ack, "trade");
	::AssetOpResponse response;
	PlayerAssetOpSystem::Debit(ack, response);
	ASSERT_EQ(ASSET_OP_OUTCOME_APPLIED, response.outcome());
	auto& comp = tlsEcs.actorRegistry.get<PlayerAssetOpLedgerComp>(player);
	auto& stream = MutableAssetOpStream(comp, ASSET_OP_STREAM_TRADE_DEBIT);
	ASSERT_EQ(1, stream.receipts_size());
	auto* receipt = stream.mutable_receipts(0);
	receipt->mutable_snapshot()->add_items()->set_item_uuid(123);
	const auto digest = receipt->request_digest();
	const int beforeAck = g_persistCalls;
	ack.set_correlation_id(78);
	SignForTest("ack_receipt", ack, "trade");
	PlayerAssetOpSystem::AckReceipt(ack, response);
	EXPECT_EQ(ASSET_OP_OUTCOME_UNKNOWN, response.outcome());
	EXPECT_EQ(1, stream.receipts_size());
	EXPECT_EQ(beforeAck, g_persistCalls);
	ack.set_correlation_id(77); ack.mutable_bundle()->mutable_currencies(0)->set_amount(31);
	SignForTest("ack_receipt", ack, "trade");
	PlayerAssetOpSystem::AckReceipt(ack, response);
	EXPECT_EQ(ASSET_OP_OUTCOME_UNKNOWN, response.outcome()) << "同业务号的异载荷也不能释放原件";
	EXPECT_TRUE(stream.receipts(0).has_snapshot());
	ack.mutable_bundle()->mutable_currencies(0)->set_amount(30);
	ack.set_correlation_id(77); SignForTest("ack_receipt", ack, "trade");
	PlayerAssetOpSystem::AckReceipt(ack, response);
	EXPECT_EQ(ASSET_OP_OUTCOME_APPLIED, response.outcome());
	ASSERT_EQ(1, stream.receipts_size());
	EXPECT_FALSE(stream.receipts(0).has_snapshot());
	EXPECT_EQ(digest, stream.receipts(0).request_digest());
	EXPECT_EQ(AssetOpSeqState::kApplied, ClassifyAssetOpSeq(&stream, kTestEpoch, 1));
	EXPECT_EQ(beforeAck + 1, g_persistCalls);
	EXPECT_FALSE(response.durable());
	CompleteFakeSave();
	PlayerAssetOpSystem::AckReceipt(ack, response);
	EXPECT_TRUE(response.durable());
	EXPECT_EQ(70u, Gold());
}

TEST_F(AssetOpSystemTest, CoinAndRejectedReplaysRequireOriginalIdentity)
{
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 100));
	ASSERT_EQ(ASSET_OP_OUTCOME_APPLIED, CallDebit(1, 30).outcome());
	CompleteFakeSave();
	EXPECT_EQ(ASSET_OP_OUTCOME_UNKNOWN, CallDebit(1, 31).outcome());
	EXPECT_EQ(70u, Gold());
	ASSERT_EQ(ASSET_OP_OUTCOME_REJECTED, CallDebit(2, 100).outcome());
	EXPECT_EQ(ASSET_OP_OUTCOME_UNKNOWN, CallDebit(2, 1).outcome());
	EXPECT_EQ(ASSET_OP_OUTCOME_REJECTED, CallDebit(2, 100).outcome());
	EXPECT_EQ(70u, Gold());
	ASSERT_EQ(2, Ledger(ASSET_OP_STREAM_GUILD_DEBIT)->receipts_size());
	EXPECT_TRUE(ValidateAssetOpLedger(tlsEcs.actorRegistry.get<PlayerAssetOpLedgerComp>(player)).empty());
}

TEST_F(AssetOpSystemTest, MailCreditReplayRequiresOriginalIdentity)
{
	auto request = MakeCurrencyRequest(ASSET_OP_STREAM_SYSTEM_CREDIT, 1, 17, TX_MAIL_ATTACHMENT);
	SignForTest("credit", request, "mail");
	::AssetOpResponse response;
	PlayerAssetOpSystem::Credit(request, response);
	ASSERT_EQ(ASSET_OP_OUTCOME_APPLIED, response.outcome());
	CompleteFakeSave();
	request.mutable_bundle()->mutable_currencies(0)->set_amount(18);
	SignForTest("credit", request, "mail");
	PlayerAssetOpSystem::Credit(request, response);
	EXPECT_EQ(ASSET_OP_OUTCOME_UNKNOWN, response.outcome());
	EXPECT_EQ(17u, Gold());
	EXPECT_FALSE(response.durable());
}

TEST_F(AssetOpSystemTest, LegacySeenBitmapWithoutIdentityNeverProvesNewRequest)
{
	auto& comp = tlsEcs.actorRegistry.get<PlayerAssetOpLedgerComp>(player);
	auto& stream = MutableAssetOpStream(comp, ASSET_OP_STREAM_GUILD_DEBIT);
	ASSERT_TRUE(RecordAssetOpOutcome(stream, kTestEpoch, 1, AssetOpRecordKind::kApplied, 0));
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 70));
	CompleteFakeSave();
	const auto response = CallDebit(1, 30);
	EXPECT_EQ(ASSET_OP_OUTCOME_UNKNOWN, response.outcome());
	EXPECT_FALSE(response.durable());
	EXPECT_EQ(70u, Gold());
	EXPECT_EQ(0, g_persistCalls);
	EXPECT_TRUE(ValidateAssetOpLedger(comp).empty()) << "兼容旧档，不清账本、不重复应用";
}

TEST_F(AssetOpSystemTest, FiveFullIdentityWindowsDoNotConsumeSnapshotBudgetOrBlockPruning)
{
	auto& comp = tlsEcs.actorRegistry.get<PlayerAssetOpLedgerComp>(player);
	const auto max = (std::numeric_limits<uint64_t>::max)();
	const auto watermark = max - 2048;
	for (const auto kind : {ASSET_OP_STREAM_GUILD_DEBIT, ASSET_OP_STREAM_GUILD_CREDIT,
		ASSET_OP_STREAM_TRADE_DEBIT, ASSET_OP_STREAM_TRADE_CREDIT, ASSET_OP_STREAM_SYSTEM_CREDIT})
	{
		auto& ledger = MutableAssetOpStream(comp, kind);
		ledger.set_stream_epoch(kTestEpoch);
		ledger.set_watermark(watermark);
		ledger.set_max_seq(watermark + kAssetOpWindowBits);
		for (int word = 0; word < kAssetOpWindowWords; ++word)
		{
			ledger.set_seen_bits(word, max);
			if (kind == ASSET_OP_STREAM_TRADE_DEBIT) ledger.set_applied_bits(word, max);
		}
		for (uint64_t offset = 1; offset <= kAssetOpWindowBits; ++offset)
		{
			auto* receipt = ledger.add_receipts();
			receipt->set_seq(watermark + offset);
			receipt->set_correlation_id(max);
			receipt->set_request_digest(std::string(32, 'd'));
			// 窗口缩到 256 位后 5 满窗身份摘要约 75KB;额外给 4 条托管快照各塞 ~56KB(总快照 ~224KB <= 256KB),
			// 使总账本 > kAssetOpMaxPlayerReceiptBytes,证明身份摘要不挤占快照预算也不阻挡淘汰。
			if (kind == ASSET_OP_STREAM_TRADE_DEBIT && offset <= 4)
			{
				for (int j = 0; j < 4; ++j)
				{
					auto* snapItem = receipt->mutable_snapshot()->add_items();
					snapItem->set_instance_proto(std::string(14 * 1024, 'x'));
				}
			}
		}
	}
	ASSERT_GT(comp.ByteSizeLong(), kAssetOpMaxPlayerReceiptBytes);
	ASSERT_TRUE(ValidateAssetOpLedger(comp).empty());
	const auto response = CallAbort(watermark + kAssetOpWindowBits + 1);
	ASSERT_EQ(ASSET_OP_OUTCOME_REJECTED, response.outcome());
	const auto* ledger = Ledger(ASSET_OP_STREAM_GUILD_DEBIT);
	ASSERT_NE(nullptr, ledger);
	EXPECT_EQ(watermark + 1, ledger->watermark());
	EXPECT_EQ(kAssetOpWindowBits, static_cast<uint32_t>(ledger->receipts_size()));
	EXPECT_TRUE(ValidateAssetOpLedger(comp).empty());
}

TEST_F(AssetOpSystemTest, CompleteItemEscrowReplayAndCreditKeepIdentityGrowthAndUnknownFields)
{
	ASSERT_TRUE(ItemTableAvailable()) << "真实物品配置是本用例的前置，不能跳过托管验证";
	ASSERT_NE(nullptr, ItemTableManager::Instance().FindByIdSilent(1).first);
	GiveBags();
	auto& inventory = tlsEcs.actorRegistry.get<PlayerBagsComp>(player).bags[kInventory];
	ItemComp original;
	original.set_item_id(950199999); original.set_config_id(1); original.set_size(1);
	original.mutable_equip()->set_enhance_level(7);
	auto* affix = original.mutable_equip()->add_affixes(); affix->set_attr_id(3); affix->set_value(123); affix->set_tier(2); affix->set_seq(1);
	original.GetReflection()->MutableUnknownFields(&original)->AddVarint(100, 456);
	ASSERT_EQ(kSuccess, inventory.PutInstance(original));
	::AssetOpRequest debit = MakeCurrencyRequest(ASSET_OP_STREAM_TRADE_DEBIT, 1, 1, TX_TRADE);
	debit.clear_bundle(); debit.mutable_bundle()->add_item_uuids(original.item_id()); SignForTest("debit", debit, "trade");
	::AssetOpResponse removed;
	PlayerAssetOpSystem::Debit(debit, removed);
	ASSERT_EQ(ASSET_OP_OUTCOME_APPLIED, removed.outcome());
	ASSERT_EQ(1, removed.snapshot().items_size());
	EXPECT_EQ(nullptr, inventory.GetItemCompByGuid(original.item_id()));
	::AssetOpResponse replay;
	PlayerAssetOpSystem::Debit(debit, replay);
	EXPECT_EQ(removed.snapshot().SerializeAsString(), replay.snapshot().SerializeAsString()) << "重查必须返回同一份托管原件";
	::AssetOpRequest credit = MakeCurrencyRequest(ASSET_OP_STREAM_TRADE_CREDIT, 1, 1, TX_TRADE);
	credit.clear_bundle(); credit.mutable_bundle()->add_item_instances()->CopyFrom(removed.snapshot().items(0)); SignForTest("credit", credit, "trade");
	::AssetOpResponse delivered;
	PlayerAssetOpSystem::Credit(credit, delivered);
	ASSERT_EQ(ASSET_OP_OUTCOME_APPLIED, delivered.outcome());
	const auto* restored = inventory.GetItemCompByGuid(original.item_id());
	ASSERT_NE(nullptr, restored);
	auto compared = *restored; compared.clear_acquire_seq();
	EXPECT_EQ(original.SerializeAsString(), compared.SerializeAsString());
	PlayerAssetOpSystem::Credit(credit, delivered);
	ASSERT_EQ(ASSET_OP_OUTCOME_APPLIED, delivered.outcome());
	const auto* replayed = inventory.GetItemCompByGuid(original.item_id());
	ASSERT_NE(nullptr, replayed);
	auto replayedOriginal = *replayed; replayedOriginal.clear_acquire_seq();
	EXPECT_EQ(original.SerializeAsString(), replayedOriginal.SerializeAsString());
	std::vector<uint64_t> replayedGuids;
	inventory.ForEachItem([&replayedGuids](uint64_t guid, const ItemComp&) { replayedGuids.push_back(guid); });
	EXPECT_EQ((std::vector<uint64_t>{original.item_id()}), replayedGuids) << "同一入账请求不能复制实例";
	EXPECT_EQ(1u, inventory.OccupiedGridCount()) << "实例层只保留原件";
	EXPECT_EQ(1u, inventory.GridSlotCount()) << "原件与布局保持一一对应";
	EXPECT_EQ(0u, inventory.GetTotalItemCount(1)) << "带未知字段的原件不能降成可按配置消耗的普通单位";
}

// 携带着的本版本不认识的包类型记录(PlayerBagsComp::unsupportedBagTypes,混版本设计 §12 第 5 批)同样参与入账的
// guid 唯一性检查。漏查会让同一实例在新包与背包里各落一份,存盘原样写回,升回新版本后两份都还原(物品复制)。
// 携带记录的身份只在整份实例里(ItemEntry 只有 instance 一处实例数据)。
TEST_F(AssetOpSystemTest, CreditRejectsAnInstanceAlreadyCarriedInAnUnsupportedBagType)
{
	ASSERT_TRUE(ItemTableAvailable()) << "真实物品配置是本用例的前置";
	ASSERT_NE(nullptr, ItemTableManager::Instance().FindByIdSilent(1).first);
	GiveBags();
	auto& bags = tlsEcs.actorRegistry.get<PlayerBagsComp>(player);
	ItemComp carried;
	carried.set_item_id(950199997); carried.set_config_id(1); carried.set_size(1);

	ItemEntry entry;
	entry.set_bag_type(static_cast<uint32_t>(kBagTypeCount));
	*entry.mutable_instance() = carried;
	bags.unsupportedBagTypes.items.push_back(entry);
	ASSERT_TRUE(bags.ContainsGuid(carried.item_id()));

	::AssetOpRequest credit = MakeCurrencyRequest(ASSET_OP_STREAM_TRADE_CREDIT, 1, 1, TX_TRADE);
	credit.clear_bundle();
	auto* transfer = credit.mutable_bundle()->add_item_instances();
	transfer->set_item_uuid(carried.item_id()); transfer->set_config_id(1); transfer->set_stack_size(1);
	transfer->set_instance_proto(carried.SerializeAsString());
	SignForTest("credit", credit, "trade");
	::AssetOpResponse response;
	PlayerAssetOpSystem::Credit(credit, response);
	EXPECT_EQ(ASSET_OP_OUTCOME_REJECTED, response.outcome());
	EXPECT_EQ(static_cast<uint32_t>(kAssetInvalidBundle), response.reason().id());
	EXPECT_EQ(nullptr, bags.bags[kInventory].GetItemCompByGuid(carried.item_id())) << "背包零改动";
	EXPECT_EQ(1u, bags.unsupportedBagTypes.items.size()) << "携带记录不动";
}

// 整件物品过户时配置在本节点表里查不到:版本错位(混版本设计 §13 第 10 条,2026-11-11),回 RETRY、不记账、不入包。
// 身份对不上这类与版本无关的坏包排在版本错位之前,照旧记终态拒绝。
TEST_F(AssetOpSystemTest, CompleteInstanceWithConfigUnknownToThisNodeRetriesWithoutRecording)
{
	constexpr uint32_t kConfigNotOnThisNode = 999999999;
	GiveBags();
	auto& inventory = tlsEcs.actorRegistry.get<PlayerBagsComp>(player).bags[kInventory];
	ItemComp newer;
	newer.set_item_id(950199051); newer.set_config_id(kConfigNotOnThisNode); newer.set_size(1);

	::AssetOpRequest credit = MakeCurrencyRequest(ASSET_OP_STREAM_TRADE_CREDIT, 1, 1, TX_TRADE);
	credit.clear_bundle();
	auto* transfer = credit.mutable_bundle()->add_item_instances();
	transfer->set_item_uuid(newer.item_id()); transfer->set_config_id(kConfigNotOnThisNode); transfer->set_stack_size(1);
	transfer->set_instance_proto(newer.SerializeAsString());
	SignForTest("credit", credit, "trade");
	::AssetOpResponse skewed;
	PlayerAssetOpSystem::Credit(credit, skewed);
	EXPECT_EQ(ASSET_OP_OUTCOME_RETRY, skewed.outcome()) << "版本错位不得记终态";
	EXPECT_EQ(static_cast<uint32_t>(kFeatureUnavailable), skewed.reason().id());
	EXPECT_EQ(nullptr, Ledger(ASSET_OP_STREAM_TRADE_CREDIT)) << "RETRY 不记账";
	EXPECT_EQ(nullptr, inventory.GetItemCompByGuid(newer.item_id())) << "不入包";

	transfer->set_item_uuid(newer.item_id() + 1); // 与实例里的身份对不上
	SignForTest("credit", credit, "trade");
	::AssetOpResponse mismatched;
	PlayerAssetOpSystem::Credit(credit, mismatched);
	EXPECT_EQ(ASSET_OP_OUTCOME_REJECTED, mismatched.outcome());
	EXPECT_EQ(static_cast<uint32_t>(kAssetInvalidBundle), mismatched.reason().id());
}

// 按数量扣出只认可互换的普通单位(混版本设计 §4.4 第 6 批)。只有算上带更新版本字段的单位才够 = 版本错位:
// 回 RETRY、不记账、背包不动(不能当普通单位交易出去,也不能记成终态让对侧白白退款);普通单位够时照常扣,
// 且只扣普通堆。确定不够(连算上都不够)照旧记终态拒绝。
TEST_F(AssetOpSystemTest, QuantityDebitOfStacksCarryingNewerVersionFieldsRetriesWithoutRecording)
{
	constexpr uint32_t kStackableConfig = 10;
	ASSERT_TRUE(ItemTableAvailable()) << "真实物品配置是本用例的前置";
	const auto* row = ItemTableManager::Instance().FindByIdSilent(kStackableConfig).first;
	ASSERT_NE(nullptr, row);
	ASSERT_GT(row->max_stack_size(), 7u) << "数量扣出只收可叠加配置";
	GiveBags();
	auto& inventory = tlsEcs.actorRegistry.get<PlayerBagsComp>(player).bags[kInventory];
	ItemComp plain;
	plain.set_item_id(950199991); plain.set_config_id(kStackableConfig); plain.set_size(2);
	ItemComp fromNewerVersion;
	fromNewerVersion.set_item_id(950199992); fromNewerVersion.set_config_id(kStackableConfig); fromNewerVersion.set_size(5);
	fromNewerVersion.mutable_unknown_fields()->AddVarint(412345, 1); // 新版本给物品加的属性(例如绑定)
	inventory.RestoreItems({{plain, 0}, {fromNewerVersion, 1}});
	const auto ledgerBefore = tlsEcs.actorRegistry.get<PlayerAssetOpLedgerComp>(player).SerializeAsString();

	const auto quantityDebit = [](uint64_t seq, uint32_t count)
	{
		::AssetOpRequest request = MakeCurrencyRequest(ASSET_OP_STREAM_TRADE_DEBIT, seq, 1, TX_TRADE);
		request.clear_bundle();
		auto* item = request.mutable_bundle()->add_items();
		item->set_config_id(kStackableConfig);
		item->set_count(count);
		SignForTest("debit", request, "trade");
		return request;
	};

	::AssetOpResponse skewed;
	PlayerAssetOpSystem::Debit(quantityDebit(1, 4), skewed);
	EXPECT_EQ(ASSET_OP_OUTCOME_RETRY, skewed.outcome()) << "版本错位不得记终态";
	EXPECT_EQ(static_cast<uint32_t>(kFeatureUnavailable), skewed.reason().id());
	EXPECT_EQ(ledgerBefore, tlsEcs.actorRegistry.get<PlayerAssetOpLedgerComp>(player).SerializeAsString()) << "不记账";
	EXPECT_EQ(2u, inventory.GetTotalItemCount(kStackableConfig));
	ASSERT_NE(nullptr, inventory.GetItemCompByGuid(fromNewerVersion.item_id()));
	EXPECT_EQ(5u, inventory.GetItemCompByGuid(fromNewerVersion.item_id())->size());

	// 同一 seq 没记过账:换成普通单位够的数量照常应用,只扣普通堆,带新字段的堆原样保留。
	::AssetOpResponse applied;
	PlayerAssetOpSystem::Debit(quantityDebit(1, 2), applied);
	EXPECT_EQ(ASSET_OP_OUTCOME_APPLIED, applied.outcome());
	EXPECT_EQ(nullptr, inventory.GetItemCompByGuid(plain.item_id()));
	ASSERT_NE(nullptr, inventory.GetItemCompByGuid(fromNewerVersion.item_id()));
	EXPECT_EQ(5u, inventory.GetItemCompByGuid(fromNewerVersion.item_id())->size());

	// 连算上带新字段的单位都不够:确定不足,照旧记终态拒绝。
	::AssetOpResponse insufficient;
	PlayerAssetOpSystem::Debit(quantityDebit(2, 6), insufficient);
	EXPECT_EQ(ASSET_OP_OUTCOME_REJECTED, insufficient.outcome());
	EXPECT_EQ(static_cast<uint32_t>(kAssetInvalidBundle), insufficient.reason().id());
}

// 装备行被误配成可叠加时,按数量扣出也要拒(2026-11-05,交接 §14.4 遗留):强化、镶嵌、随机属性都在实例上,
// 按数量扣出再按数量发给对侧会把它们无声丢掉。这是确定性失败:记终态拒绝,装备原样留在背包里。
TEST_F(AssetOpSystemTest, QuantityDebitRejectsEquipmentEvenWhenMisconfiguredAsStackable)
{
	constexpr uint32_t kEquipmentConfig = 1;
	ASSERT_TRUE(ItemTableAvailable()) << "真实物品配置是本用例的前置";
	auto* row = const_cast<ItemTable*>(ItemTableManager::Instance().FindByIdSilent(kEquipmentConfig).first);
	ASSERT_NE(nullptr, row);
	ASSERT_NE(0u, row->equip_kind()) << "配置 1 是装备,是本用例的前置";
	GiveBags();
	auto& inventory = tlsEcs.actorRegistry.get<PlayerBagsComp>(player).bags[kInventory];
	ItemComp gear;
	gear.set_item_id(950199041); gear.set_config_id(kEquipmentConfig); gear.set_size(1);
	inventory.RestoreItems({{gear, 0}});
	// 放进背包之后再改表:模拟误配,用例结束时还原,别把改动留给后面的用例。
	struct RestoreMaxStack { ItemTable& row; uint32_t old; ~RestoreMaxStack() { row.set_max_stack_size(old); } } restore{*row, row->max_stack_size()};
	row->set_max_stack_size(5);

	::AssetOpRequest request = MakeCurrencyRequest(ASSET_OP_STREAM_TRADE_DEBIT, 1, 1, TX_TRADE);
	request.clear_bundle();
	auto* item = request.mutable_bundle()->add_items();
	item->set_config_id(kEquipmentConfig);
	item->set_count(1);
	SignForTest("debit", request, "trade");
	::AssetOpResponse response;
	PlayerAssetOpSystem::Debit(request, response);
	EXPECT_EQ(ASSET_OP_OUTCOME_REJECTED, response.outcome()) << "确定性失败要记终态,不能让对侧无限重投";
	EXPECT_EQ(static_cast<uint32_t>(kAssetInvalidBundle), response.reason().id());
	ASSERT_NE(nullptr, inventory.GetItemCompByGuid(gear.item_id())) << "装备原样留在背包里";
	EXPECT_EQ(1u, inventory.GetItemCompByGuid(gear.item_id())->size());
}

// 同一个包里既有错位的数量项、又有与版本无关的坏项(托管一个不在背包里的 guid):坏项在任何版本上都不会成功,
// 必须当场记终态拒绝,不能因为数量项错位就回 RETRY、重投到截止时刻(混版本设计 §4.4 第 6 批)。
TEST_F(AssetOpSystemTest, QuantityDebitDeterministicRejectionsComeBeforeVersionSkewRetry)
{
	constexpr uint32_t kStackableConfig = 10;
	constexpr Guid kGuidNotInBag = 950199999;
	ASSERT_TRUE(ItemTableAvailable()) << "真实物品配置是本用例的前置";
	GiveBags();
	auto& inventory = tlsEcs.actorRegistry.get<PlayerBagsComp>(player).bags[kInventory];
	ItemComp plain;
	plain.set_item_id(950199991); plain.set_config_id(kStackableConfig); plain.set_size(2);
	ItemComp fromNewerVersion;
	fromNewerVersion.set_item_id(950199992); fromNewerVersion.set_config_id(kStackableConfig); fromNewerVersion.set_size(5);
	fromNewerVersion.mutable_unknown_fields()->AddVarint(412345, 1);
	inventory.RestoreItems({{plain, 0}, {fromNewerVersion, 1}});
	ASSERT_EQ(nullptr, inventory.GetItemCompByGuid(kGuidNotInBag));

	::AssetOpRequest request = MakeCurrencyRequest(ASSET_OP_STREAM_TRADE_DEBIT, 1, 1, TX_TRADE);
	request.clear_bundle();
	auto* item = request.mutable_bundle()->add_items();
	item->set_config_id(kStackableConfig);
	item->set_count(4); // 普通单位只有 2:只算普通单位不够、算上带新字段的才够 = 错位
	request.mutable_bundle()->add_item_uuids(kGuidNotInBag);
	SignForTest("debit", request, "trade");
	::AssetOpResponse response;
	PlayerAssetOpSystem::Debit(request, response);

	EXPECT_EQ(ASSET_OP_OUTCOME_REJECTED, response.outcome()) << "确定性坏项先记终态";
	EXPECT_EQ(static_cast<uint32_t>(kAssetInvalidBundle), response.reason().id());
	ASSERT_NE(nullptr, Ledger(ASSET_OP_STREAM_TRADE_DEBIT)) << "终态拒绝要记账";
	EXPECT_EQ(2u, inventory.GetTotalItemCount(kStackableConfig));
	ASSERT_NE(nullptr, inventory.GetItemCompByGuid(fromNewerVersion.item_id()));
	EXPECT_EQ(5u, inventory.GetItemCompByGuid(fromNewerVersion.item_id())->size()) << "背包一件不动";
}

// ── 本二进制不认识的币种(混版本设计 §12、04-asset-channel.md §4.9 第 8b 步)────────────
// Go 各入口已按同源取值表(proto/common/base/currency_type.proto)拒绝写错的值,scene 遇到不认识的币种
// 只可能是更新版本加的:回 RETRY + kFeatureUnavailable,不记账、不存盘、任何资产都不动,
// 等玩家落到认识它的节点再应用;与版本无关的坏包、中止与已见 seq 的回放仍按原口径。

constexpr uint32_t kCurrencyFromNewerVersion = static_cast<uint32_t>(kCurrencyMax);

// Credit 先发物品再加币:8b 必须在任何物品副作用之前判出,否则这笔入账会半应用。
TEST_F(AssetOpSystemTest, CreditWithCurrencyUnknownToThisVersionRetriesWithoutAnyMutation)
{
	ASSERT_TRUE(ItemTableAvailable()) << "真实物品配置是合法载荷的前置";
	ASSERT_FALSE(IsKnownCurrencyType(kCurrencyFromNewerVersion));
	GiveBags();
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 100));
	PlayerAssetOpSystem::SetAddCurrencyFnForTest(&FakeAddCurrency);
	const auto ledgerBefore = tlsEcs.actorRegistry.get<PlayerAssetOpLedgerComp>(player).SerializeAsString();
	const auto issuedBefore = tlsGuidSegmentRegistry.Get(GuidKind::kItem).GetStats().issued;

	auto request = MakeCurrencyRequest(ASSET_OP_STREAM_GUILD_CREDIT, 1, 30, TX_GUILD_SHOP);
	auto* newer = request.mutable_bundle()->add_currencies();
	newer->set_currency_type(kCurrencyFromNewerVersion);
	newer->set_amount(5);
	auto* item = request.mutable_bundle()->add_items();
	item->set_config_id(10);
	item->set_count(1);
	const auto response = CallCredit(request);

	EXPECT_EQ(ASSET_OP_OUTCOME_RETRY, response.outcome()) << "版本错位不得记终态";
	EXPECT_EQ(static_cast<uint32_t>(kFeatureUnavailable), response.reason().id());
	EXPECT_FALSE(response.durable());
	EXPECT_FALSE(response.partial());
	EXPECT_EQ(ledgerBefore, tlsEcs.actorRegistry.get<PlayerAssetOpLedgerComp>(player).SerializeAsString()) << "不记账";
	EXPECT_EQ(0, g_persistCalls) << "不存盘";
	EXPECT_EQ(0, g_addCurrencyCalls) << "已知币种也不先加";
	EXPECT_EQ(100u, Gold());
	EXPECT_EQ(issuedBefore, tlsGuidSegmentRegistry.Get(GuidKind::kItem).GetStats().issued) << "不分配物品号";
	EXPECT_EQ(0u, tlsEcs.actorRegistry.get<PlayerBagsComp>(player).bags[kInventory].GetTotalItemCount(10)) << "不发物品";
}

TEST_F(AssetOpSystemTest, DebitWithCurrencyUnknownToThisVersionRetriesWithoutRecording)
{
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 100));
	auto request = MakeCurrencyRequest(ASSET_OP_STREAM_GUILD_DEBIT, 1, 30, TX_GUILD_DONATE);
	request.mutable_bundle()->mutable_currencies(0)->set_currency_type(kCurrencyFromNewerVersion);
	SignForTest("debit", request);
	::AssetOpResponse response;
	PlayerAssetOpSystem::Debit(request, response);

	EXPECT_EQ(ASSET_OP_OUTCOME_RETRY, response.outcome()) << "帮会单币种形状合法,只差在币种不认识:版本错位";
	EXPECT_EQ(static_cast<uint32_t>(kFeatureUnavailable), response.reason().id());
	EXPECT_EQ(nullptr, Ledger(ASSET_OP_STREAM_GUILD_DEBIT)) << "RETRY 不记账";
	EXPECT_EQ(0, g_persistCalls);
	EXPECT_EQ(100u, Gold());
}

// 重复币种与版本无关:在任何版本上都是坏包,照旧记终态拒绝,不能因为币种是新的就无限重投。
TEST_F(AssetOpSystemTest, DuplicateUnknownCurrencyIsStillRejected)
{
	auto request = MakeCurrencyRequest(ASSET_OP_STREAM_GUILD_CREDIT, 1, 30, TX_GUILD_SHOP);
	request.mutable_bundle()->clear_currencies();
	for (uint64_t amount : {5u, 6u})
	{
		auto* newer = request.mutable_bundle()->add_currencies();
		newer->set_currency_type(kCurrencyFromNewerVersion);
		newer->set_amount(amount);
	}
	const auto response = CallCredit(request);

	EXPECT_EQ(ASSET_OP_OUTCOME_REJECTED, response.outcome());
	EXPECT_EQ(static_cast<uint32_t>(kAssetInvalidBundle), response.reason().id());
}

// 中止排在 8b 之前:旧节点仍能在截止时刻给带新币种的 seq 关门;此后同 seq 的扣款回放已定的拒绝。
TEST_F(AssetOpSystemTest, AbortStillClosesASeqWhoseBundleCarriesAnUnknownCurrency)
{
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 100));
	auto abortRequest = MakeAbortRequest(1);
	abortRequest.mutable_bundle()->mutable_currencies(0)->set_currency_type(kCurrencyFromNewerVersion);
	SignForTest("abort_debit", abortRequest);
	::AssetOpResponse aborted;
	PlayerAssetOpSystem::AbortDebit(abortRequest, aborted);
	EXPECT_EQ(ASSET_OP_OUTCOME_REJECTED, aborted.outcome());
	EXPECT_EQ(0u, aborted.reason().id());

	auto debit = MakeAbortRequest(1);
	debit.mutable_bundle()->mutable_currencies(0)->set_currency_type(kCurrencyFromNewerVersion);
	SignForTest("debit", debit);
	::AssetOpResponse replay;
	PlayerAssetOpSystem::Debit(debit, replay);
	EXPECT_EQ(ASSET_OP_OUTCOME_REJECTED, replay.outcome()) << "已见 seq 先回放原结局,不走到 8b";
	EXPECT_EQ(100u, Gold());
}

// 请求带本版本不认识的字段(更新版本的 Go 写的,混版本持久字段保护设计 §12「载荷新字段」,2026-11-11):照常应用会
// 丢掉新字段的语义。与不认识的币种同口径(第 8b 步):回 RETRY + kFeatureUnavailable,不记账、不存盘、资产不动;
// seq 没被占住,落到认识这些字段的节点照常应用(这里用不带新字段的同一条请求代表)。
TEST_F(AssetOpSystemTest, RequestCarryingFieldsFromNewerVersionRetriesWithoutRecording)
{
	auto newer = MakeCurrencyRequest(ASSET_OP_STREAM_GUILD_CREDIT, 1, 30, TX_GUILD_SHOP);
	newer.mutable_bundle()->mutable_currencies(0)->mutable_unknown_fields()->AddVarint(412345, 1); // 新版本给币种行加的字段
	const auto skewed = CallCredit(newer);
	EXPECT_EQ(ASSET_OP_OUTCOME_RETRY, skewed.outcome()) << "版本错位不得记终态";
	EXPECT_EQ(static_cast<uint32_t>(kFeatureUnavailable), skewed.reason().id());
	EXPECT_FALSE(skewed.durable());
	EXPECT_EQ(nullptr, Ledger(ASSET_OP_STREAM_GUILD_CREDIT)) << "RETRY 不记账";
	EXPECT_EQ(0, g_persistCalls) << "不存盘";
	EXPECT_EQ(0u, Gold());

	const auto applied = CallCredit(MakeCurrencyRequest(ASSET_OP_STREAM_GUILD_CREDIT, 1, 30, TX_GUILD_SHOP));
	EXPECT_EQ(ASSET_OP_OUTCOME_APPLIED, applied.outcome());
	EXPECT_EQ(30u, Gold());
}

// ── GM 回收(docs/design/exploit_loss_prevention_zh.md)──────────────────────

::AssetOpRequest SignedRecallRequest(::AssetOpRequest request)
{
	auto* auth = request.mutable_auth();
	auth->set_caller("data_service");
	auth->set_timestamp_ms(static_cast<uint64_t>(g_fakeNowMs));
	auth->set_signature_hex(token_security::HmacSha256Hex(kFixtureSecret, AssetOpCanonical("debit", request)));
	return request;
}

class AssetOpRecallTest : public AssetOpSystemTest
{
protected:
	static ::AssetOpRequest CurrencyRecall(uint64_t seq, uint64_t amount)
	{
		return SignedRecallRequest(MakeCurrencyRequest(ASSET_OP_STREAM_GM_RECALL, seq, amount, TX_BATCH_RECALL, 900 + seq));
	}

	static ::AssetOpRequest ItemRecall(uint64_t seq, uint32_t config, uint32_t count, const std::vector<uint64_t>& hints = {})
	{
		::AssetOpRequest request = MakeCurrencyRequest(ASSET_OP_STREAM_GM_RECALL, seq, 1, TX_BATCH_RECALL, 900 + seq);
		request.clear_bundle();
		auto* item = request.mutable_bundle()->add_items();
		item->set_config_id(config);
		item->set_count(count);
		for (const auto hint : hints) request.mutable_bundle()->add_item_uuids(hint);
		return SignedRecallRequest(std::move(request));
	}

	void ExpectLine(const ::AssetOpResponse& response, uint64_t requested, uint64_t taken, uint64_t debt, uint64_t shortfall)
	{
		ASSERT_EQ(ASSET_OP_OUTCOME_APPLIED, response.outcome());
		EXPECT_FALSE(response.partial());
		ASSERT_EQ(1, response.snapshot().recall_lines_size());
		const auto& line = response.snapshot().recall_lines(0);
		EXPECT_EQ(requested, line.requested());
		EXPECT_EQ(taken, line.taken());
		EXPECT_EQ(debt, line.debt());
		EXPECT_EQ(shortfall, line.shortfall());
		EXPECT_EQ(requested, line.taken() + line.debt() + line.shortfall()) << "明细要对得上请求金额";
	}
};

TEST_F(AssetOpRecallTest, CurrencyWithEnoughBalanceHasNoDebt)
{
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 100));
	::AssetOpResponse response;
	PlayerAssetOpSystem::Debit(CurrencyRecall(1, 30), response);
	ExpectLine(response, 30, 30, 0, 0);
	EXPECT_EQ(70u, Gold());
	EXPECT_TRUE(CurrencySystem::QueryDebts(player).empty());
}

TEST_F(AssetOpRecallTest, CurrencyShortfallBecomesDebtAndBalanceNeverGoesNegative)
{
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 20));
	::AssetOpResponse response;
	PlayerAssetOpSystem::Debit(CurrencyRecall(1, 50), response);
	ExpectLine(response, 50, 20, 30, 0);
	EXPECT_EQ(0u, Gold());

	const auto debts = CurrencySystem::QueryDebts(player);
	ASSERT_EQ(1u, debts.size());
	EXPECT_EQ(30u, debts[0].owed());
	EXPECT_EQ(0u, debts[0].expires_at()) << "回收的欠款不能到点自动免除";

	// 之后的收入先抵扣。
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 40));
	EXPECT_EQ(10u, Gold());
}

TEST_F(AssetOpRecallTest, CurrencyOverBalanceIsNotRejected)
{
	::AssetOpResponse response;
	PlayerAssetOpSystem::Debit(CurrencyRecall(1, 50), response);
	ExpectLine(response, 50, 0, 50, 0);
}

TEST_F(AssetOpRecallTest, ReplayAnswersOriginalReceiptWithoutSecondDeduction)
{
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 100));
	::AssetOpResponse first;
	PlayerAssetOpSystem::Debit(CurrencyRecall(1, 30), first);
	ExpectLine(first, 30, 30, 0, 0);
	CompleteFakeSave();

	::AssetOpResponse replay;
	PlayerAssetOpSystem::Debit(CurrencyRecall(1, 30), replay);
	ExpectLine(replay, 30, 30, 0, 0);
	EXPECT_TRUE(replay.durable());
	EXPECT_EQ(70u, Gold()) << "同 seq 只读答复,不再扣";
	EXPECT_TRUE(ValidateAssetOpLedger(tlsEcs.actorRegistry.get<PlayerAssetOpLedgerComp>(player)).empty())
		<< "只带明细的收据要过账本校验,否则下次加载整个资产通道关掉";
}

TEST_F(AssetOpRecallTest, ReplayWithChangedAmountIsUnknownNotApplied)
{
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 100));
	::AssetOpResponse first;
	PlayerAssetOpSystem::Debit(CurrencyRecall(1, 30), first);
	ASSERT_EQ(ASSET_OP_OUTCOME_APPLIED, first.outcome());

	::AssetOpResponse tampered;
	PlayerAssetOpSystem::Debit(CurrencyRecall(1, 31), tampered);
	EXPECT_EQ(ASSET_OP_OUTCOME_UNKNOWN, tampered.outcome());
	EXPECT_EQ(70u, Gold());
}

TEST_F(AssetOpRecallTest, AbortOfUnseenSeqNeverApplies)
{
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 100));
	::AssetOpRequest abort = MakeCurrencyRequest(ASSET_OP_STREAM_GM_RECALL, 1, 30, TX_BATCH_RECALL, 901);
	auto* auth = abort.mutable_auth();
	auth->set_caller("data_service");
	auth->set_timestamp_ms(static_cast<uint64_t>(g_fakeNowMs));
	auth->set_signature_hex(token_security::HmacSha256Hex(kFixtureSecret, AssetOpCanonical("abort_debit", abort)));
	::AssetOpResponse aborted;
	PlayerAssetOpSystem::AbortDebit(abort, aborted);
	EXPECT_EQ(ASSET_OP_OUTCOME_REJECTED, aborted.outcome());
	EXPECT_EQ(0u, aborted.reason().id());

	::AssetOpResponse late;
	PlayerAssetOpSystem::Debit(CurrencyRecall(1, 30), late);
	EXPECT_EQ(ASSET_OP_OUTCOME_REJECTED, late.outcome()) << "中止之后这个 seq 永远拒绝";
	EXPECT_EQ(100u, Gold());
}

TEST_F(AssetOpRecallTest, FrozenRetriesWithoutRecording)
{
	ASSERT_EQ(kSuccess, CurrencySystem::AddCurrency(player, kCurrencyGold, 100));
	tlsEcs.actorRegistry.emplace<PlayerFrozenComp>(player);
	::AssetOpResponse response;
	PlayerAssetOpSystem::Debit(CurrencyRecall(1, 30), response);
	EXPECT_EQ(ASSET_OP_OUTCOME_RETRY, response.outcome());
	EXPECT_EQ(100u, Gold());
	EXPECT_EQ(nullptr, Ledger(ASSET_OP_STREAM_GM_RECALL));
}

TEST_F(AssetOpRecallTest, OtherCallersCannotUseTheStream)
{
	for (const char* caller : {"guild", "trade", "mail", ""})
	{
		::AssetOpRequest request = MakeCurrencyRequest(ASSET_OP_STREAM_GM_RECALL, 1, 30, TX_BATCH_RECALL);
		SignForTest("debit", request, caller);
		::AssetOpResponse response;
		PlayerAssetOpSystem::Debit(request, response);
		EXPECT_EQ(ASSET_OP_OUTCOME_UNKNOWN, response.outcome()) << "caller=" << caller;
		EXPECT_EQ(static_cast<uint32_t>(kAssetAuthFailed), response.reason().id());
	}
}

TEST_F(AssetOpRecallTest, OtherTxTypesAreOutsideTheAllowlist)
{
	::AssetOpRequest request = MakeCurrencyRequest(ASSET_OP_STREAM_GM_RECALL, 1, 30, TX_GM_DEDUCT);
	::AssetOpResponse response;
	PlayerAssetOpSystem::Debit(SignedRecallRequest(request), response);
	EXPECT_EQ(ASSET_OP_OUTCOME_UNKNOWN, response.outcome());
	EXPECT_EQ(nullptr, Ledger(ASSET_OP_STREAM_GM_RECALL));
}

TEST_F(AssetOpRecallTest, InvalidBundlesAreRejectedAndRecorded)
{
	GiveBags();
	::AssetOpRequest twoKinds = MakeCurrencyRequest(ASSET_OP_STREAM_GM_RECALL, 1, 30, TX_BATCH_RECALL);
	auto* item = twoKinds.mutable_bundle()->add_items();
	item->set_config_id(10);
	item->set_count(1);
	::AssetOpResponse mixed;
	PlayerAssetOpSystem::Debit(SignedRecallRequest(twoKinds), mixed);
	EXPECT_EQ(ASSET_OP_OUTCOME_REJECTED, mixed.outcome());
	EXPECT_EQ(static_cast<uint32_t>(kAssetInvalidBundle), mixed.reason().id());

	// 本节点表里查不到的配置是版本错位(混版本设计 §13 第 10 条,2026-11-11):回 RETRY、不记账;配置号 0 才是坏包。
	::AssetOpResponse unknownConfig;
	PlayerAssetOpSystem::Debit(ItemRecall(2, 999999999, 1), unknownConfig);
	EXPECT_EQ(ASSET_OP_OUTCOME_RETRY, unknownConfig.outcome());
	EXPECT_EQ(static_cast<uint32_t>(kFeatureUnavailable), unknownConfig.reason().id());

	::AssetOpResponse zeroConfig;
	PlayerAssetOpSystem::Debit(ItemRecall(2, 0, 1), zeroConfig);
	EXPECT_EQ(ASSET_OP_OUTCOME_REJECTED, zeroConfig.outcome());
	EXPECT_EQ(static_cast<uint32_t>(kAssetInvalidBundle), zeroConfig.reason().id());

	::AssetOpResponse duplicateHints;
	PlayerAssetOpSystem::Debit(ItemRecall(3, 10, 1, {7, 7}), duplicateHints);
	EXPECT_EQ(ASSET_OP_OUTCOME_REJECTED, duplicateHints.outcome());
}

TEST_F(AssetOpRecallTest, StackableTakesWhatIsHeldAcrossBagsAndReportsShortfall)
{
	constexpr uint32_t kStackableConfig = 10;
	ASSERT_TRUE(ItemTableAvailable()) << "真实物品配置是本用例的前置";
	GiveBags();
	auto& bags = tlsEcs.actorRegistry.get<PlayerBagsComp>(player);
	ItemComp inInventory;
	inInventory.set_item_id(950199001); inInventory.set_config_id(kStackableConfig); inInventory.set_size(2);
	ItemComp inWarehouse;
	inWarehouse.set_item_id(950199002); inWarehouse.set_config_id(kStackableConfig); inWarehouse.set_size(3);
	bags.bags[kInventory].RestoreItems({{inInventory, 0}});
	bags.bags[kWarehouse].RestoreItems({{inWarehouse, 0}});

	::AssetOpResponse response;
	PlayerAssetOpSystem::Debit(ItemRecall(1, kStackableConfig, 7), response);
	ExpectLine(response, 7, 5, 0, 2);
	EXPECT_EQ(0u, bags.bags[kInventory].GetTotalItemCount(kStackableConfig));
	EXPECT_EQ(0u, bags.bags[kWarehouse].GetTotalItemCount(kStackableConfig));
}

TEST_F(AssetOpRecallTest, NothingHeldIsAppliedWithFullShortfallNotSuccess)
{
	ASSERT_TRUE(ItemTableAvailable()) << "真实物品配置是本用例的前置";
	GiveBags();
	::AssetOpResponse response;
	PlayerAssetOpSystem::Debit(ItemRecall(1, 10, 4), response);
	ExpectLine(response, 4, 0, 0, 4);
}

TEST_F(AssetOpRecallTest, UnitsCarryingNewerFieldsRetryInsteadOfReportingShortfall)
{
	constexpr uint32_t kStackableConfig = 10;
	ASSERT_TRUE(ItemTableAvailable()) << "真实物品配置是本用例的前置";
	GiveBags();
	auto& inventory = tlsEcs.actorRegistry.get<PlayerBagsComp>(player).bags[kInventory];
	ItemComp plain;
	plain.set_item_id(950199011); plain.set_config_id(kStackableConfig); plain.set_size(2);
	ItemComp fromNewerVersion;
	fromNewerVersion.set_item_id(950199012); fromNewerVersion.set_config_id(kStackableConfig); fromNewerVersion.set_size(5);
	fromNewerVersion.mutable_unknown_fields()->AddVarint(412345, 1);
	inventory.RestoreItems({{plain, 0}, {fromNewerVersion, 1}});

	::AssetOpResponse skewed;
	PlayerAssetOpSystem::Debit(ItemRecall(1, kStackableConfig, 4), skewed);
	EXPECT_EQ(ASSET_OP_OUTCOME_RETRY, skewed.outcome());
	EXPECT_EQ(static_cast<uint32_t>(kFeatureUnavailable), skewed.reason().id());
	EXPECT_EQ(2u, inventory.GetTotalItemCount(kStackableConfig)) << "版本错位不动资产";
	EXPECT_EQ(nullptr, Ledger(ASSET_OP_STREAM_GM_RECALL));

	// 普通单位够的时候不碰带新字段的那堆。
	::AssetOpResponse enough;
	PlayerAssetOpSystem::Debit(ItemRecall(1, kStackableConfig, 2), enough);
	ExpectLine(enough, 2, 2, 0, 0);
}

// 只销毁流水点名的实例:同配置的别的实例可能是玩家正当得来、强化过的,销毁了恢复不了。
TEST_F(AssetOpRecallTest, InstancesAreRecalledOnlyByName)
{
	constexpr uint32_t kInstanceConfig = 1;
	ASSERT_TRUE(ItemTableAvailable()) << "真实物品配置是本用例的前置";
	GiveBags();
	auto& inventory = tlsEcs.actorRegistry.get<PlayerBagsComp>(player).bags[kInventory];
	const auto put = [&inventory](uint64_t guid)
	{
		ItemComp item;
		item.set_item_id(guid); item.set_config_id(kInstanceConfig); item.set_size(1);
		ASSERT_EQ(kSuccess, inventory.PutInstance(item));
	};
	put(950199021);
	put(950199022);
	put(950199023);

	::AssetOpResponse hinted;
	PlayerAssetOpSystem::Debit(ItemRecall(1, kInstanceConfig, 1, {950199023}), hinted);
	ExpectLine(hinted, 1, 1, 0, 0);
	EXPECT_FALSE(inventory.ContainsGuid(950199023)) << "点名的实例要扣";
	EXPECT_TRUE(inventory.ContainsGuid(950199021));
	EXPECT_TRUE(inventory.ContainsGuid(950199022));

	// 点名的已经不在了:同配置的别的实例不动,数量进缺口。
	::AssetOpResponse gone;
	PlayerAssetOpSystem::Debit(ItemRecall(2, kInstanceConfig, 1, {950199023}), gone);
	ExpectLine(gone, 1, 0, 0, 1);
	EXPECT_TRUE(inventory.ContainsGuid(950199021)) << "不能拿别的实例顶";
	EXPECT_TRUE(inventory.ContainsGuid(950199022));

	// 没有线索(流水没记实例号):一件都不动。
	::AssetOpResponse unnamed;
	PlayerAssetOpSystem::Debit(ItemRecall(3, kInstanceConfig, 2), unnamed);
	ExpectLine(unnamed, 2, 0, 0, 2);

	// 数量比点名的多(同一件来回交易,流水两条):只扣点名的。
	::AssetOpResponse repeated;
	PlayerAssetOpSystem::Debit(ItemRecall(4, kInstanceConfig, 2, {950199021}), repeated);
	ExpectLine(repeated, 2, 1, 0, 1);
	EXPECT_FALSE(inventory.ContainsGuid(950199021));
	EXPECT_TRUE(inventory.ContainsGuid(950199022));
	EXPECT_TRUE(ValidateAssetOpLedger(tlsEcs.actorRegistry.get<PlayerAssetOpLedgerComp>(player)).empty());
}

// 点名的实例在哪个包里都能回收,穿在身上的也不例外。
TEST_F(AssetOpRecallTest, NamedInstanceIsRecalledFromAnyBagIncludingWornGear)
{
	constexpr uint32_t kInstanceConfig = 1;
	ASSERT_TRUE(ItemTableAvailable()) << "真实物品配置是本用例的前置";
	EquipSlotTableManager::Instance().Load(); // 装备栏的槽位来自这张表,没加载就放不进去
	GiveBags();
	auto& bags = tlsEcs.actorRegistry.get<PlayerBagsComp>(player);
	ItemComp worn;
	worn.set_item_id(950199031); worn.set_config_id(kInstanceConfig); worn.set_size(1);
	ItemComp spare;
	spare.set_item_id(950199032); spare.set_config_id(kInstanceConfig); spare.set_size(1);
	ASSERT_EQ(kSuccess, bags.bags[kEquipment].PutInstance(worn));
	ASSERT_EQ(kSuccess, bags.bags[kWarehouse].PutInstance(spare));

	::AssetOpResponse fromWarehouse;
	PlayerAssetOpSystem::Debit(ItemRecall(1, kInstanceConfig, 1, {950199032}), fromWarehouse);
	ExpectLine(fromWarehouse, 1, 1, 0, 0);
	EXPECT_FALSE(bags.bags[kWarehouse].ContainsGuid(950199032));
	EXPECT_TRUE(bags.bags[kEquipment].ContainsGuid(950199031)) << "没点名的不动";

	// 夹具没有属性组件,重算和推面板都按缺组件跳过:这里只钉资产。
	::AssetOpResponse fromWorn;
	PlayerAssetOpSystem::Debit(ItemRecall(2, kInstanceConfig, 1, {950199031}), fromWorn);
	ExpectLine(fromWorn, 1, 1, 0, 0);
	EXPECT_FALSE(bags.bags[kEquipment].ContainsGuid(950199031));
}
} // namespace
