// 收件箱 SCENE_GM_SANCTION 域执行器与类型注册表的用例(docs/design/player-inbox-service.md §2.2、§3.2、§7.6)。
//
// 执行器只依赖 CurrencySystem 与两份货币组件:这里手搭一个"加载已完成"的实体,喂序列化好的载荷,
// 验结局(APPLIED / REJECTED / DEFER / VERSION_SKEW)与货币状态。注册表用例扫描 proto 描述符,保证每个类型都有执行器、
// 规格与执行器表不脱节。不连 Redis、不发 gRPC、不读真实墙钟。

#include <gtest/gtest.h>

#include <cstdint>
#include <limits>
#include <string>
#include <vector>

#include <google/protobuf/descriptor.h>
#include <google/protobuf/unknown_field_set.h>

#include "engine/core/type_define/player_guid_comp.h"
#include "modules/currency/comp/player_currency_comp.h"
#include "modules/currency/constants/currency.h"
#include "modules/currency/system/currency_system.h"
#include "modules/gain_block/gain_block_service.h"
#include "player/system/gm_sanction_inbox_executor.h"
#include "player/system/player_inbox_registry.h"
#include "proto/common/component/currency_comp.pb.h"
#include "proto/common/component/player_item_gain_block_comp.pb.h"
#include "proto/player_inbox/player_inbox.pb.h"
#include "table/proto/tip/common_error_tip.pb.h"
#include "table/proto/tip/player_inbox_error_tip.pb.h"
#include "thread_context/ecs_context.h"

namespace
{
	constexpr uint64_t kTestPlayerId = 950200001;
	constexpr uint32_t kGmDomain = player_inbox::PLAYER_INBOX_DOMAIN_SCENE_GM_SANCTION;
	constexpr uint32_t kGold = static_cast<uint32_t>(kCurrencyGold);

	std::string GainPayload(uint32_t currencyType)
	{
		player_inbox::GmCurrencyGainPayload payload;
		payload.set_currency_type(currencyType);
		return payload.SerializeAsString();
	}

	std::string DebtPayload(uint32_t currencyType, uint64_t oweAmount, const std::string &reason = "dup-grant",
							const std::string &gmOperator = "ops-1", uint64_t expiresAt = 0)
	{
		player_inbox::GmCurrencyDebtPayload payload;
		payload.set_currency_type(currencyType);
		payload.set_owe_amount(oweAmount);
		payload.set_reason(reason);
		payload.set_gm_operator(gmOperator);
		payload.set_expires_at(expiresAt);
		return payload.SerializeAsString();
	}

	// 字段 1 的 varint 标签后面没有值:任何消息都解不出来。
	const std::string kTruncatedPayload("\x08", 1);

	std::string ItemGainPayload(uint32_t itemConfigId)
	{
		player_inbox::GmItemGainPayload payload;
		payload.set_item_config_id(itemConfigId);
		return payload.SerializeAsString();
	}

	// 物品配置号只当数值用:执行器不要求本节点的物品表认识它(currency_test 也不一定部署了物品表)。
	constexpr uint32_t kBannedItem = 10;
	constexpr uint32_t kOtherItem = 11;

	class GmSanctionInboxExecutorTest : public ::testing::Test
	{
	protected:
		void SetUp() override
		{
			player = tlsEcs.actorRegistry.create();
			tlsEcs.actorRegistry.emplace<PlayerGuidComp>(player, kTestPlayerId);
			// 两份货币组件都只由加载创建(PlayerDatabaseMessageFieldsUnmarshal);这里在测试创建点显式挂上。
			tlsEcs.actorRegistry.emplace<CurrencyComp>(player);
			tlsEcs.actorRegistry.emplace<PlayerCurrencyComp>(player);
			// 单玩家物品获取封禁表同样是只由加载创建的持久组件。
			tlsEcs.actorRegistry.emplace<PlayerItemGainBlockComp>(player);
		}

		void TearDown() override
		{
			if (tlsEcs.actorRegistry.valid(player))
			{
				tlsEcs.actorRegistry.destroy(player);
			}
		}

		const CurrencyDebt *GoldDebt() const
		{
			const auto &debts = tlsEcs.actorRegistry.get<PlayerCurrencyComp>(player).debts;
			const auto it = debts.find(kGold);
			return it == debts.end() ? nullptr : &it->second;
		}

		std::vector<uint32_t> BannedItems() const
		{
			const auto &ids = tlsEcs.actorRegistry.get<PlayerItemGainBlockComp>(player).item_config_ids();
			return {ids.begin(), ids.end()};
		}

		entt::entity player{entt::null};
	};
} // namespace

// ── 封锁 / 解封 ─────────────────────────────────────────────────────────────

TEST_F(GmSanctionInboxExecutorTest, BlockCurrencyGainAppliesAndIsIdempotent)
{
	const auto first = GmSanctionInboxExecutor::BlockCurrencyGain(player, GainPayload(kGold));
	EXPECT_EQ(PlayerInboxExecKind::kApplied, first.kind);
	EXPECT_EQ(0u, first.reason);
	EXPECT_TRUE(CurrencySystem::IsCurrencyBlocked(player, kCurrencyGold));

	const auto again = GmSanctionInboxExecutor::BlockCurrencyGain(player, GainPayload(kGold));
	EXPECT_EQ(PlayerInboxExecKind::kApplied, again.kind) << "已封锁时直接成功(天然幂等)";
	EXPECT_EQ(1, tlsEcs.actorRegistry.get<CurrencyComp>(player).blocked_types_size()) << "不重复登记";
}

TEST_F(GmSanctionInboxExecutorTest, UnblockCurrencyGainAppliesWhetherOrNotBlocked)
{
	EXPECT_EQ(PlayerInboxExecKind::kApplied,
			  GmSanctionInboxExecutor::UnblockCurrencyGain(player, GainPayload(kGold)).kind)
		<< "本来就没封锁:天然幂等,照样 APPLIED";

	ASSERT_EQ(PlayerInboxExecKind::kApplied, GmSanctionInboxExecutor::BlockCurrencyGain(player, GainPayload(kGold)).kind);
	EXPECT_EQ(PlayerInboxExecKind::kApplied,
			  GmSanctionInboxExecutor::UnblockCurrencyGain(player, GainPayload(kGold)).kind);
	EXPECT_FALSE(CurrencySystem::IsCurrencyBlocked(player, kCurrencyGold));
}

TEST_F(GmSanctionInboxExecutorTest, GainPayloadWithGarbageIsRejected)
{
	for (const auto &result : {GmSanctionInboxExecutor::BlockCurrencyGain(player, kTruncatedPayload),
							   GmSanctionInboxExecutor::UnblockCurrencyGain(player, kTruncatedPayload)})
	{
		EXPECT_EQ(PlayerInboxExecKind::kRejected, result.kind) << "认识的类型、载荷解不出来:确定性拒绝,记账";
		EXPECT_EQ(static_cast<uint32_t>(kPlayerInboxPayloadInvalid), result.reason);
	}
	EXPECT_EQ(0, tlsEcs.actorRegistry.get<CurrencyComp>(player).blocked_types_size()) << "拒绝路径不改状态";
}

// 载荷币种不在本二进制取值表内:Go 入箱已按同源取值表拒绝写错的值,这里只可能是更新版本加的币种。
// 是版本错位,不是确定性拒绝 —— 记成 REJECTED 这条处置就永远不会执行(混版本设计 §12、player-inbox-service.md §7.6)。
TEST_F(GmSanctionInboxExecutorTest, GainPayloadWithCurrencyUnknownToThisVersionReportsVersionSkew)
{
	const uint32_t newer = static_cast<uint32_t>(kCurrencyMax);
	ASSERT_FALSE(IsKnownCurrencyType(newer));

	const auto block = GmSanctionInboxExecutor::BlockCurrencyGain(player, GainPayload(newer));
	EXPECT_EQ(PlayerInboxExecKind::kVersionSkew, block.kind) << "不用 DEFER:本二进制在会话内永远不会认识它";
	EXPECT_EQ(0u, block.reason);

	const auto unblock = GmSanctionInboxExecutor::UnblockCurrencyGain(player, GainPayload(newer));
	EXPECT_EQ(PlayerInboxExecKind::kVersionSkew, unblock.kind);
	EXPECT_EQ(0u, unblock.reason);

	EXPECT_EQ(0, tlsEcs.actorRegistry.get<CurrencyComp>(player).blocked_types_size()) << "版本错位路径不改状态";
}

// ── 挂欠款 ──────────────────────────────────────────────────────────────────

TEST_F(GmSanctionInboxExecutorTest, AttachCurrencyDebtAppliesWithPayloadMetadata)
{
	const auto result =
		GmSanctionInboxExecutor::AttachCurrencyDebt(player, DebtPayload(kGold, 100, "dup-grant", "ops-1", 1893456000));
	EXPECT_EQ(PlayerInboxExecKind::kApplied, result.kind);

	const auto *debt = GoldDebt();
	ASSERT_NE(nullptr, debt);
	EXPECT_EQ(100u, debt->owed);
	EXPECT_EQ("dup-grant", debt->reason);
	EXPECT_EQ("ops-1", debt->gmOperator);
	EXPECT_EQ(1893456000u, debt->expiresAt);
}

TEST_F(GmSanctionInboxExecutorTest, AttachCurrencyDebtIsNotIdempotentByItself)
{
	// 这正是收件箱必须靠账本去重的原因(设计 §2.2):同一条载荷执行两次就挂两次。
	ASSERT_EQ(PlayerInboxExecKind::kApplied,
			  GmSanctionInboxExecutor::AttachCurrencyDebt(player, DebtPayload(kGold, 100)).kind);
	ASSERT_EQ(PlayerInboxExecKind::kApplied,
			  GmSanctionInboxExecutor::AttachCurrencyDebt(player, DebtPayload(kGold, 100)).kind);
	ASSERT_NE(nullptr, GoldDebt());
	EXPECT_EQ(200u, GoldDebt()->owed);
}

TEST_F(GmSanctionInboxExecutorTest, AttachCurrencyDebtRejectsAmountOutsideInt64Range)
{
	const auto zero = GmSanctionInboxExecutor::AttachCurrencyDebt(player, DebtPayload(kGold, 0));
	EXPECT_EQ(PlayerInboxExecKind::kRejected, zero.kind);
	EXPECT_EQ(static_cast<uint32_t>(kPlayerInboxPayloadInvalid), zero.reason);

	const uint64_t beyondInt64 = static_cast<uint64_t>(std::numeric_limits<int64_t>::max()) + 1;
	const auto tooLarge = GmSanctionInboxExecutor::AttachCurrencyDebt(player, DebtPayload(kGold, beyondInt64));
	EXPECT_EQ(PlayerInboxExecKind::kRejected, tooLarge.kind) << "不能靠窄化变成负数";
	EXPECT_EQ(static_cast<uint32_t>(kPlayerInboxPayloadInvalid), tooLarge.reason);

	const auto garbage = GmSanctionInboxExecutor::AttachCurrencyDebt(player, kTruncatedPayload);
	EXPECT_EQ(PlayerInboxExecKind::kRejected, garbage.kind);

	EXPECT_TRUE(tlsEcs.actorRegistry.get<PlayerCurrencyComp>(player).debts.empty()) << "拒绝路径不落欠款";
}

TEST_F(GmSanctionInboxExecutorTest, AttachCurrencyDebtWithCurrencyUnknownToThisVersionReportsVersionSkew)
{
	const auto result =
		GmSanctionInboxExecutor::AttachCurrencyDebt(player, DebtPayload(static_cast<uint32_t>(kCurrencyMax), 10));
	EXPECT_EQ(PlayerInboxExecKind::kVersionSkew, result.kind);
	EXPECT_EQ(0u, result.reason);
	EXPECT_TRUE(tlsEcs.actorRegistry.get<PlayerCurrencyComp>(player).debts.empty()) << "版本错位路径不落欠款";
}

// 与版本无关的确定性校验排在版本错位之前:金额写错的载荷在任何版本上都不会成功,
// 不能因为币种是新的就停用本域,等一个注定的拒绝。
TEST_F(GmSanctionInboxExecutorTest, AttachCurrencyDebtRejectsBadAmountBeforeCheckingCurrency)
{
	const auto result =
		GmSanctionInboxExecutor::AttachCurrencyDebt(player, DebtPayload(static_cast<uint32_t>(kCurrencyMax), 0));
	EXPECT_EQ(PlayerInboxExecKind::kRejected, result.kind);
	EXPECT_EQ(static_cast<uint32_t>(kPlayerInboxPayloadInvalid), result.reason);
	EXPECT_TRUE(tlsEcs.actorRegistry.get<PlayerCurrencyComp>(player).debts.empty());
}

TEST_F(GmSanctionInboxExecutorTest, AttachCurrencyDebtOverflowIsRejectedWithPrimitiveCode)
{
	auto &debt = tlsEcs.actorRegistry.get<PlayerCurrencyComp>(player).debts[kGold];
	debt.owed = std::numeric_limits<uint64_t>::max() - 5;

	const auto result = GmSanctionInboxExecutor::AttachCurrencyDebt(player, DebtPayload(kGold, 10));
	EXPECT_EQ(PlayerInboxExecKind::kRejected, result.kind) << "AttachDebt 回的非成功码原样成为拒绝原因";
	EXPECT_EQ(static_cast<uint32_t>(kInvalidParameter), result.reason);
	EXPECT_EQ(std::numeric_limits<uint64_t>::max() - 5, debt.owed);
}

// ── 版本错位(混版本保护)────────────────────────────────────────────────────

// 同币种的既有欠款带着本版本不认识的字段(新版本写下的):AttachDebt 不会合并,执行器报版本错位,
// 不能记成终态 REJECTED —— 那样这笔 GM 欠款以后再也不会挂上(docs/design/mixed-version-persist-field-protection.md §4.4,
// player-inbox-service.md §7.6)。也不是 DEFER:错位会在会话内消失,本地续做会越过服务端之后挂的 VOID(评审 L1);
// 收件箱据 kVersionSkew 停用本域、实体重建后重拉(见 PlayerInboxSystemTest 的同名场景)。别的币种不受影响。
TEST_F(GmSanctionInboxExecutorTest, AttachCurrencyDebtReportsVersionSkewWhenExistingDebtCarriesUnknownFields)
{
	constexpr int kFutureField = 9999; // 本版本不认识的字段号
	CurrencyComp persisted;
	auto *entry = persisted.add_debts();
	entry->set_currency_type(kGold);
	entry->set_owed(500);
	entry->mutable_unknown_fields()->AddVarint(kFutureField, 7);
	auto &runtime = tlsEcs.actorRegistry.get<PlayerCurrencyComp>(player);
	runtime.LoadFromProto(persisted);
	ASSERT_TRUE(CurrencySystem::DebtCarriesUnknownFields(player, kCurrencyGold));

	const auto skewed = GmSanctionInboxExecutor::AttachCurrencyDebt(player, DebtPayload(kGold, 100));
	EXPECT_EQ(PlayerInboxExecKind::kVersionSkew, skewed.kind) << "版本错位绝不能当成终态的 REJECTED,也不走 DEFER 的本地续做";
	ASSERT_NE(nullptr, GoldDebt());
	EXPECT_EQ(500u, GoldDebt()->owed) << "版本错位路径不改欠款";

	CurrencyComp saved;
	ASSERT_TRUE(runtime.SaveToProto(saved));
	ASSERT_EQ(1, saved.debts_size());
	ASSERT_EQ(1, saved.debts(0).unknown_fields().field_count()) << "未知字段原样保留";
	EXPECT_EQ(kFutureField, saved.debts(0).unknown_fields().field(0).number());
	EXPECT_EQ(7u, saved.debts(0).unknown_fields().field(0).varint());

	const uint32_t diamond = static_cast<uint32_t>(kCurrencyDiamond);
	EXPECT_FALSE(CurrencySystem::DebtCarriesUnknownFields(player, kCurrencyDiamond));
	EXPECT_EQ(PlayerInboxExecKind::kApplied,
			  GmSanctionInboxExecutor::AttachCurrencyDebt(player, DebtPayload(diamond, 100)).kind)
		<< "另一币种的欠款没有携带未知字段,照常挂";
	EXPECT_EQ(100u, runtime.debts.at(diamond).owed);
}

// ── 加载不变量被破坏 ────────────────────────────────────────────────────────

TEST_F(GmSanctionInboxExecutorTest, MissingCurrencyComponentsDeferWithoutSideEffects)
{
	tlsEcs.actorRegistry.remove<PlayerCurrencyComp>(player);

	EXPECT_EQ(PlayerInboxExecKind::kDefer, GmSanctionInboxExecutor::BlockCurrencyGain(player, GainPayload(kGold)).kind)
		<< "不能把一条 GM 处置因本地缺陷钉成终态 REJECTED";
	EXPECT_EQ(PlayerInboxExecKind::kDefer,
			  GmSanctionInboxExecutor::UnblockCurrencyGain(player, GainPayload(kGold)).kind);
	EXPECT_EQ(PlayerInboxExecKind::kDefer,
			  GmSanctionInboxExecutor::AttachCurrencyDebt(player, DebtPayload(kGold, 100)).kind);

	EXPECT_EQ(0, tlsEcs.actorRegistry.get<CurrencyComp>(player).blocked_types_size());
	EXPECT_FALSE(CurrencySystem::DebtCarriesUnknownFields(player, kCurrencyGold)) << "缺组件时只读谓词返回 false";
	EXPECT_FALSE(tlsEcs.actorRegistry.all_of<PlayerCurrencyComp>(player)) << "执行器只取不建";

	// 载荷本身坏掉时,确定性拒绝优先于"缺组件"(纯校验先跑)。
	EXPECT_EQ(PlayerInboxExecKind::kRejected, GmSanctionInboxExecutor::AttachCurrencyDebt(player, kTruncatedPayload).kind);
}

// ── 单玩家物品获取封禁(设计 §2.2)─────────────────────────────────────────
// 执行器只改本玩家的 PlayerItemGainBlockComp;入包入口怎么被拦见 bag_test 的 PlayerItemGainBlockTest。

TEST_F(GmSanctionInboxExecutorTest, BlockItemGainAppliesOnlyToThisConfigAndIsIdempotent)
{
	const auto first = GmSanctionInboxExecutor::BlockItemGain(player, ItemGainPayload(kBannedItem));
	EXPECT_EQ(PlayerInboxExecKind::kApplied, first.kind);
	EXPECT_EQ(0u, first.reason);
	EXPECT_TRUE(GainBlockService::IsPlayerItemGainBlocked(player, kBannedItem));
	EXPECT_TRUE(GainBlockService::IsItemGainBlocked(player, kBannedItem)) << "统一判定看得到单人封禁";
	EXPECT_FALSE(GainBlockService::IsItemGainBlocked(player, kOtherItem)) << "只封这一个配置";
	EXPECT_FALSE(GainBlockService::IsGloballyBlocked(GainBlockService::GainType::kItem, kBannedItem))
		<< "单人封禁不写全服集合";

	const auto again = GmSanctionInboxExecutor::BlockItemGain(player, ItemGainPayload(kBannedItem));
	EXPECT_EQ(PlayerInboxExecKind::kApplied, again.kind) << "已封禁时直接成功(天然幂等)";
	EXPECT_EQ((std::vector<uint32_t>{kBannedItem}), BannedItems()) << "不重复登记";
}

TEST_F(GmSanctionInboxExecutorTest, UnblockItemGainAppliesWhetherOrNotBlocked)
{
	EXPECT_EQ(PlayerInboxExecKind::kApplied,
			  GmSanctionInboxExecutor::UnblockItemGain(player, ItemGainPayload(kBannedItem)).kind)
		<< "本来就没封禁:天然幂等,照样 APPLIED";

	ASSERT_EQ(PlayerInboxExecKind::kApplied, GmSanctionInboxExecutor::BlockItemGain(player, ItemGainPayload(kBannedItem)).kind);
	EXPECT_EQ(PlayerInboxExecKind::kApplied, GmSanctionInboxExecutor::UnblockItemGain(player, ItemGainPayload(kBannedItem)).kind);
	EXPECT_FALSE(GainBlockService::IsItemGainBlocked(player, kBannedItem));
	EXPECT_EQ(PlayerInboxExecKind::kApplied, GmSanctionInboxExecutor::UnblockItemGain(player, ItemGainPayload(kBannedItem)).kind)
		<< "重复解封同样 APPLIED";
	EXPECT_TRUE(BannedItems().empty());
}

// 封禁表按升序存、无重复:同一组封禁在任何节点上序列化出同一份字节,解封只删目标、不打乱其余顺序。
TEST_F(GmSanctionInboxExecutorTest, ItemGainBlockListStaysAscendingAndUnique)
{
	for (const uint32_t config : {30u, 10u, 20u, 10u, 30u})
	{
		ASSERT_EQ(PlayerInboxExecKind::kApplied, GmSanctionInboxExecutor::BlockItemGain(player, ItemGainPayload(config)).kind);
	}
	EXPECT_EQ((std::vector<uint32_t>{10u, 20u, 30u}), BannedItems());

	ASSERT_EQ(PlayerInboxExecKind::kApplied, GmSanctionInboxExecutor::UnblockItemGain(player, ItemGainPayload(20)).kind);
	EXPECT_EQ((std::vector<uint32_t>{10u, 30u}), BannedItems());
}

TEST_F(GmSanctionInboxExecutorTest, ItemGainPayloadWithGarbageOrZeroConfigIsRejectedWithoutChangingState)
{
	for (const auto &payload : {kTruncatedPayload, ItemGainPayload(0), std::string{}})
	{
		for (const auto &result : {GmSanctionInboxExecutor::BlockItemGain(player, payload),
								   GmSanctionInboxExecutor::UnblockItemGain(player, payload)})
		{
			EXPECT_EQ(PlayerInboxExecKind::kRejected, result.kind) << "解不出来或配置号为 0:确定性拒绝,记账";
			EXPECT_EQ(static_cast<uint32_t>(kPlayerInboxPayloadInvalid), result.reason);
		}
	}
	EXPECT_TRUE(BannedItems().empty()) << "拒绝路径不改状态";
}

// 本节点物品表不认识的配置号照样记下:它在这里本来发不出来,封禁对认识它的版本 / 节点提前生效。
// 不是版本错位(不停用本域),也不是确定性拒绝(否则这条处置在认识它的节点上永远不会执行)。
TEST_F(GmSanctionInboxExecutorTest, ItemGainBanForAConfigUnknownToThisTableIsStillRecorded)
{
	constexpr uint32_t kUnknownToAnyTable = 999999999;
	const auto result = GmSanctionInboxExecutor::BlockItemGain(player, ItemGainPayload(kUnknownToAnyTable));
	EXPECT_EQ(PlayerInboxExecKind::kApplied, result.kind);
	EXPECT_TRUE(GainBlockService::IsItemGainBlocked(player, kUnknownToAnyTable));
}

// 封禁只属于这一名玩家:另一名玩家(自己的封禁表为空)与无效句柄(没有玩家,只判全服)都不受影响。
TEST_F(GmSanctionInboxExecutorTest, ItemGainBanIsPerPlayer)
{
	ASSERT_EQ(PlayerInboxExecKind::kApplied, GmSanctionInboxExecutor::BlockItemGain(player, ItemGainPayload(kBannedItem)).kind);

	const auto other = tlsEcs.actorRegistry.create();
	tlsEcs.actorRegistry.emplace<PlayerGuidComp>(other, kTestPlayerId + 1);
	tlsEcs.actorRegistry.emplace<PlayerItemGainBlockComp>(other);
	EXPECT_FALSE(GainBlockService::IsItemGainBlocked(other, kBannedItem)) << "另一名玩家照常可得";
	EXPECT_FALSE(GainBlockService::IsItemGainBlocked(entt::null, kBannedItem)) << "无效句柄只判全服";
	tlsEcs.actorRegistry.destroy(other);
	EXPECT_TRUE(GainBlockService::IsItemGainBlocked(player, kBannedItem));
}

// 封禁表是持久组件,缺了是加载不变量被破坏:回 kDefer、不改状态、不补建(与货币组件缺失同口径);
// 载荷本身坏掉时确定性拒绝优先(纯校验先跑)。
TEST_F(GmSanctionInboxExecutorTest, MissingItemGainBlockComponentDefersWithoutCreatingIt)
{
	tlsEcs.actorRegistry.remove<PlayerItemGainBlockComp>(player);

	EXPECT_EQ(PlayerInboxExecKind::kDefer, GmSanctionInboxExecutor::BlockItemGain(player, ItemGainPayload(kBannedItem)).kind)
		<< "不能把一条 GM 处置因本地缺陷钉成终态 REJECTED";
	EXPECT_EQ(PlayerInboxExecKind::kDefer, GmSanctionInboxExecutor::UnblockItemGain(player, ItemGainPayload(kBannedItem)).kind);
	EXPECT_FALSE(tlsEcs.actorRegistry.all_of<PlayerItemGainBlockComp>(player)) << "执行器只取不建";
	EXPECT_EQ(PlayerInboxExecKind::kRejected, GmSanctionInboxExecutor::BlockItemGain(player, kTruncatedPayload).kind);
	EXPECT_EQ(static_cast<uint32_t>(kInvalidParameter), GainBlockService::BlockPlayerItemGain(player, kBannedItem))
		<< "原语同样只取不建";
	EXPECT_FALSE(tlsEcs.actorRegistry.all_of<PlayerItemGainBlockComp>(player));
}

// ── 类型注册表(设计 §3.2)──────────────────────────────────────────────────

TEST(PlayerInboxRegistry, SelfCheckPasses)
{
	EXPECT_EQ(std::string{}, player_inbox_registry::SelfCheck());
}

// 扫描描述符:每个非 0 类型都写了规格,并且在它所属的域上有执行器;换一个域就没有。
TEST(PlayerInboxRegistry, EveryMessageTypeHasExecutorInItsOwnDomainOnly)
{
	const auto *descriptor = player_inbox::PlayerInboxMessageType_descriptor();
	ASSERT_NE(nullptr, descriptor);
	int checked = 0;
	for (int i = 0; i < descriptor->value_count(); ++i)
	{
		const auto *value = descriptor->value(i);
		if (value->number() == 0)
		{
			continue;
		}
		const std::string name(value->name());
		const auto &options = value->options();
		ASSERT_TRUE(options.HasExtension(player_inbox::OptionPlayerInboxType)) << name << " 缺 OptionPlayerInboxType";
		const auto &spec = options.GetExtension(player_inbox::OptionPlayerInboxType);
		const auto msgType = static_cast<uint32_t>(value->number());
		const auto domain = static_cast<uint32_t>(spec.domain());
		EXPECT_NE(nullptr, player_inbox_registry::FindExecutor(msgType, domain))
			<< name << " 在 player_inbox_registry.cpp 的执行器表里没有执行器";
		EXPECT_EQ(nullptr, player_inbox_registry::FindExecutor(msgType, domain + 1000))
			<< name << " 不属于别的域";
		EXPECT_EQ(name, player_inbox_registry::TypeName(msgType));
		++checked;
	}
	EXPECT_EQ(9, checked) << "逐枚举核验五种GM处置(货币三种、物品获取两种)、Battle结算和好友赠礼三种(到账、退款、撤回)，新增类型不得漏执行器";
}

TEST(PlayerInboxRegistry, UnknownTypeOrDomainHasNoExecutor)
{
	const auto block = static_cast<uint32_t>(player_inbox::PLAYER_INBOX_MSG_GM_BLOCK_CURRENCY_GAIN);
	EXPECT_EQ(nullptr, player_inbox_registry::FindExecutor(0, kGmDomain)) << "UNSPECIFIED";
	EXPECT_EQ(nullptr, player_inbox_registry::FindExecutor(999, kGmDomain)) << "本二进制不认识的新类型:不能当 REJECTED";
	EXPECT_EQ(nullptr, player_inbox_registry::FindExecutor(block, 0));
	EXPECT_EQ(nullptr, player_inbox_registry::FindExecutor(block, 999));
	EXPECT_EQ("unknown", player_inbox_registry::TypeName(999));
}

TEST(PlayerInboxRegistry, GmSanctionDomainSpecIsReadFromDescriptor)
{
	const auto rule = player_inbox_registry::DomainRule(kGmDomain);
	EXPECT_TRUE(rule.known);
	EXPECT_TRUE(rule.requiresOutOfBattle) << "GM 处置要求不在战斗中(设计 §7.5)";
	EXPECT_EQ(64u, rule.maxPending);

	const auto unknown = player_inbox_registry::DomainRule(999);
	EXPECT_FALSE(unknown.known);
	EXPECT_TRUE(unknown.requiresOutOfBattle) << "未知域按要求非战斗处理(fail-closed)";
	EXPECT_FALSE(player_inbox_registry::DomainRule(0).known);
}

TEST(PlayerInboxRegistry, ConsumerDomainsAreTheDomainsWithExecutors)
{
	// 好友赠礼的到账、退款、撤回都在赠礼域(撤回 2026-12-21 从 GM 处置域移来,fair-monetization-v2-asset-seams.md §7.6)。
	const std::vector<uint32_t> expected{kGmDomain, player_inbox::PLAYER_INBOX_DOMAIN_SCENE_BATTLE_SETTLEMENT,
		player_inbox::PLAYER_INBOX_DOMAIN_SCENE_COSMETIC_GIFT};
	EXPECT_EQ(expected, player_inbox_registry::ConsumerDomains());
}

// C-3(2026-10-30):载荷上限的唯一事实源是 proto 的 max_payload_bytes,执行器经注册表读它(战斗结算原先手写 16384)。
// 改 proto 的上限时这里跟着改;不认识的类型返回 0,调用方按上限未知拒执行。
TEST(PlayerInboxRegistry, MaxPayloadBytesIsReadFromTypeSpec)
{
	EXPECT_EQ(16384u, player_inbox_registry::MaxPayloadBytes(player_inbox::PLAYER_INBOX_MSG_BATTLE_SETTLEMENT));
	EXPECT_EQ(64u, player_inbox_registry::MaxPayloadBytes(player_inbox::PLAYER_INBOX_MSG_GM_BLOCK_CURRENCY_GAIN));
	EXPECT_EQ(1024u, player_inbox_registry::MaxPayloadBytes(player_inbox::PLAYER_INBOX_MSG_GM_ATTACH_CURRENCY_DEBT));
	EXPECT_EQ(64u, player_inbox_registry::MaxPayloadBytes(player_inbox::PLAYER_INBOX_MSG_GM_BLOCK_ITEM_GAIN));
	EXPECT_EQ(64u, player_inbox_registry::MaxPayloadBytes(player_inbox::PLAYER_INBOX_MSG_GM_UNBLOCK_ITEM_GAIN));
	EXPECT_EQ(0u, player_inbox_registry::MaxPayloadBytes(player_inbox::PLAYER_INBOX_MSG_UNSPECIFIED));
	EXPECT_EQ(0u, player_inbox_registry::MaxPayloadBytes(999)) << "本二进制不认识的类型";
}

TEST(PlayerInboxRegistry, BattleSettlementDomainRetainsOnePendingAndAllowsInBattleExecution)
{
    const auto domain = static_cast<uint32_t>(player_inbox::PLAYER_INBOX_DOMAIN_SCENE_BATTLE_SETTLEMENT);
    const auto rule = player_inbox_registry::DomainRule(domain);
    EXPECT_TRUE(rule.known); EXPECT_EQ(1u, rule.maxPending); EXPECT_FALSE(rule.requiresOutOfBattle);
    EXPECT_NE(nullptr, player_inbox_registry::FindExecutor(player_inbox::PLAYER_INBOX_MSG_BATTLE_SETTLEMENT, domain));
    EXPECT_EQ(nullptr, player_inbox_registry::FindExecutor(player_inbox::PLAYER_INBOX_MSG_BATTLE_SETTLEMENT, kGmDomain));
}
