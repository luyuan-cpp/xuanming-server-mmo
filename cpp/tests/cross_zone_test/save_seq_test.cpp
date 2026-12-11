#include <gtest/gtest.h>

#include <cstdint>
#include <limits>
#include <optional>

#include "engine/core/type_define/player_guid_comp.h"
#include "engine/core/type_define/type_define.h"
#include "modules/bag/comp/player_bags_comp.h"
#include "modules/currency/comp/player_currency_comp.h"
#include "modules/mission/comp/mission_comp.h"
#include "player/comp/last_persisted_snapshot_comp.h"
#include "player/system/dirty_save_stats.h"
#include "player/system/player_data_loader.h"
#include "player/system/player_persist_marshal.h"
#include "player/comp/player_persist_carry_comp.h"
#include "player/system/player_lifecycle.h"
#include "player/system/save_seq.h"
#include "proto/common/component/actor_comp.pb.h"
#include "proto/common/component/asset_op_ledger_comp.pb.h"
#include "proto/common/component/currency_comp.pb.h"
#include "proto/common/component/player_attribute_comp.pb.h"
#include "proto/common/component/player_comp.pb.h"
#include "proto/common/component/player_inbox_ledger_comp.pb.h"
#include "proto/common/component/player_pet_comp.pb.h"
#include "proto/common/component/player_skill_comp.pb.h"
#include "proto/common/database/player_cache.pb.h"
#include "thread_context/ecs_context.h"
#include "type_alias/player_session_type_alias.h" // SessionMap

// ---------------------------------------------------------------------------
// save_seq_test —— 玩家存盘序号 save_seq 的发号与「序号不污染相等比较」(docs/design/db-write-fencing-mysql.md §7.5)。
//
// 两层:
//   SaveSeq.*(纯)   局部 save_seq::SaveSeqAllocator 实例与纯函数,时间显式传入,不碰 tlsIdGeneratorManager、不读墙钟;
// 没有变化的存盘不发请求由 cross_zone_test.cpp 的 PlayerStoreDirectEcs 覆盖。
// InitPlayerFromAllData 里的播种在宿主里跑不通(§7.2、§7.5),由代码评审与本地端到端覆盖。
// 用例名统一带 SaveSeq 前缀,§11 第 6 步按名逐条核对。
// ---------------------------------------------------------------------------

namespace
{
using save_seq::ApplyPersonalFloor;
using save_seq::kMaxSaveSeq;
using save_seq::kWallClockShift;
using save_seq::NextSaveSeq;
using save_seq::ObserveResult;
using save_seq::ObserveUpperBound;
using save_seq::SaveSeqAllocator;
using save_seq::WallClockFloor;

// 用例里的「现在」:固定的毫秒时间戳(2026-10-16 前后),不读墙钟。
constexpr uint64_t kNowMs = 1'792'000'000'000ULL;
} // namespace

// ============================================================================
// 1. 纯发号
// ============================================================================

TEST(SaveSeq, NextMonotonic)
{
    SaveSeqAllocator allocator;
    uint64_t previous = 0;
    for (uint64_t step = 0; step < 16; ++step)
    {
        const auto seq = allocator.Next(kNowMs + step * 7);
        ASSERT_TRUE(seq.has_value());
        EXPECT_GT(*seq, previous) << "step=" << step;
        EXPECT_EQ(allocator.Current(), *seq) << "Current 是最近一次发出的值";
        previous = *seq;
    }
}

TEST(SaveSeq, NextHonorsWallClockFloor)
{
    SaveSeqAllocator allocator;
    const auto first = allocator.Next(kNowMs);
    ASSERT_TRUE(first.has_value());
    EXPECT_EQ(*first, kNowMs << kWallClockShift) << "新进程的第一个号就是墙钟下限";

    // 种子远低于墙钟(进程重启后从落后的父键播种):下一个号仍不低于墙钟下限,越过旧进程可能已发出的序号(§7.4)。
    SaveSeqAllocator restarted;
    EXPECT_EQ(restarted.Observe(12345, kNowMs), ObserveResult::kAdopted);
    const auto afterSeed = restarted.Next(kNowMs + 1000);
    ASSERT_TRUE(afterSeed.has_value());
    EXPECT_EQ(*afterSeed, (kNowMs + 1000) << kWallClockShift);

    EXPECT_EQ(WallClockFloor(kNowMs), kNowMs << kWallClockShift);
    EXPECT_EQ(WallClockFloor(kMaxSaveSeq), kMaxSaveSeq) << "左移会溢出时饱和,不回绕";
}

TEST(SaveSeq, NextMonotonicUnderClockRollback)
{
    SaveSeqAllocator allocator;
    const auto beforeRollback = allocator.Next(kNowMs);
    ASSERT_TRUE(beforeRollback.has_value());
    // 墙钟回拨 10 分钟:last + 1 兜住,不退回更小的墙钟下限。
    const auto afterRollback = allocator.Next(kNowMs - 600'000);
    ASSERT_TRUE(afterRollback.has_value());
    EXPECT_EQ(*afterRollback, *beforeRollback + 1);
    const auto later = allocator.Next(kNowMs - 599'000);
    ASSERT_TRUE(later.has_value());
    EXPECT_EQ(*later, *afterRollback + 1);
}

TEST(SaveSeq, NextSameMillisecond)
{
    SaveSeqAllocator allocator;
    const uint64_t floor = kNowMs << kWallClockShift;
    for (uint64_t i = 0; i < 2048; ++i)
    {
        const auto seq = allocator.Next(kNowMs);
        ASSERT_TRUE(seq.has_value());
        EXPECT_EQ(*seq, floor + i) << "同一毫秒内逐个 +1,超过 1024 个也不撞号";
    }
    const auto nextMs = allocator.Next(kNowMs + 1);
    ASSERT_TRUE(nextMs.has_value());
    EXPECT_EQ(*nextMs, floor + 2048) << "上一毫秒借走的号超过了下一毫秒的墙钟下限:last + 1 优先";
}

TEST(SaveSeq, ObserveRaisesFloor)
{
    SaveSeqAllocator allocator;
    const uint64_t seed = (kNowMs + 30'000) << kWallClockShift; // 别的进程半分钟后发出的号,在容差之内
    EXPECT_EQ(allocator.Observe(seed, kNowMs), ObserveResult::kAdopted);
    EXPECT_EQ(allocator.Current(), seed);
    const auto next = allocator.Next(kNowMs);
    ASSERT_TRUE(next.has_value());
    EXPECT_EQ(*next, seed + 1);

    // 更小的种子不让水位倒退。
    EXPECT_EQ(allocator.Observe(seed - 100, kNowMs), ObserveResult::kAdopted);
    EXPECT_EQ(allocator.Current(), seed + 1);
}

TEST(SaveSeq, ObserveRejectsBeyondBound)
{
    const uint64_t bound = ObserveUpperBound(kNowMs);
    EXPECT_EQ(bound, (kNowMs + save_seq::kObserveToleranceMs) << kWallClockShift);

    SaveSeqAllocator allocator;
    const auto issued = allocator.Next(kNowMs);
    ASSERT_TRUE(issued.has_value());

    EXPECT_EQ(allocator.Observe(bound + 1, kNowMs), ObserveResult::kBeyondBound);
    EXPECT_EQ(allocator.Current(), *issued) << "超界的种子不抬进程水位";
    EXPECT_EQ(allocator.Observe(kMaxSaveSeq - 2, kNowMs), ObserveResult::kBeyondBound) << "近 2^64 的坏数据";
    EXPECT_EQ(allocator.Current(), *issued);

    EXPECT_EQ(allocator.Observe(bound, kNowMs), ObserveResult::kAdopted) << "恰好等于上界算不超界";
    EXPECT_EQ(allocator.Current(), bound);
}

TEST(SaveSeq, NextSaturatesWithoutWrap)
{
    EXPECT_FALSE(NextSaveSeq(kMaxSaveSeq, kNowMs).has_value());
    EXPECT_EQ(NextSaveSeq(kMaxSaveSeq - 1, 0).value_or(0), kMaxSaveSeq);

    // 只有墙钟坏到上界本身饱和时,Observe 才可能把水位抬到 UINT64_MAX;此后 Next 显式失败、水位不变。
    SaveSeqAllocator allocator;
    EXPECT_EQ(allocator.Observe(kMaxSaveSeq, kMaxSaveSeq), ObserveResult::kAdopted);
    EXPECT_FALSE(allocator.Next(kNowMs).has_value());
    EXPECT_EQ(allocator.Current(), kMaxSaveSeq) << "不回绕成 0";
    EXPECT_FALSE(allocator.Next(kNowMs).has_value());
}

TEST(SaveSeq, PersonalFloorBeyondBound)
{
    SaveSeqAllocator allocator;
    const auto before = allocator.Next(kNowMs);
    ASSERT_TRUE(before.has_value());

    // 一台时钟快 1 小时的主机写进父键的序号:超界,只作该玩家的个人下限。
    const uint64_t seed = (kNowMs + 3'600'000) << kWallClockShift;
    EXPECT_EQ(allocator.Observe(seed, kNowMs), ObserveResult::kBeyondBound);
    EXPECT_EQ(allocator.Current(), *before) << "进程水位不变,不污染其他玩家";

    uint64_t personalFloor = seed;
    uint64_t previous = 0;
    for (int i = 0; i < 4; ++i)
    {
        const auto processSeq = allocator.Next(kNowMs + i);
        ASSERT_TRUE(processSeq.has_value());
        const auto issued = ApplyPersonalFloor(*processSeq, personalFloor);
        ASSERT_TRUE(issued.has_value());
        EXPECT_GE(*issued, personalFloor + 1) << "不低于个人下限 + 1";
        EXPECT_GT(*issued, previous) << "同一玩家连续发号严格递增";
        EXPECT_GE(*issued, *processSeq);
        personalFloor = *issued; // 发出后把个人下限推进到发出的值
        previous = *issued;
    }
    EXPECT_LT(allocator.Current(), seed) << "按个人下限发出的号不回写进程水位";

    // 进程水位追上个人下限之后,发号回到进程水位。
    EXPECT_EQ(ApplyPersonalFloor(personalFloor + 50, personalFloor).value_or(0), personalFloor + 50);
}

TEST(SaveSeq, PersonalFloorSaturates)
{
    EXPECT_FALSE(ApplyPersonalFloor(kNowMs << kWallClockShift, kMaxSaveSeq).has_value()) << "显式失败,不回绕";
    EXPECT_EQ(ApplyPersonalFloor(0, kMaxSaveSeq - 1).value_or(0), kMaxSaveSeq);
    EXPECT_EQ(ApplyPersonalFloor(kMaxSaveSeq, 0).value_or(0), kMaxSaveSeq);
}

TEST(SaveSeq, PersistedPayloadCurrentIgnoresSeq)
{
    PlayerAllData current;
    current.mutable_player_database_data()->set_player_id(77);

    PlayerAllData landed = current;
    landed.set_last_save_seq(4242);
    EXPECT_TRUE(player_exit::IsPersistedPayloadCurrent(landed, current)) << "只差存盘元数据:判收敛";
    EXPECT_EQ(landed.last_save_seq(), 4242u) << "入参不改";

    PlayerAllData otherSeq = current;
    otherSeq.set_last_save_seq(4243);
    EXPECT_TRUE(player_exit::IsPersistedPayloadCurrent(landed, otherSeq)) << "两笔存盘在途、序号不同:仍判收敛";

    // 改等级而不是 player_id:收敛和存盘判脏是同一把尺子,只比进了行的字段,player_id 在 0 组,不进任何行。
    PlayerAllData changed = current;
    changed.mutable_player_database_data()->mutable_level_component()->set_level(2);
    EXPECT_FALSE(player_exit::IsPersistedPayloadCurrent(landed, changed)) << "业务字段不同照样判不收敛";
}

// 逐字段比较判 NaN 不等于自己,坐标里一旦有 NaN,退出就永远不收敛;按行比字节没有这个问题。
TEST(SaveSeq, PersistedPayloadCurrentWithNaNCoordinate)
{
    PlayerAllData current;
    current.mutable_player_database_data()->set_player_id(77);
    current.mutable_player_database_data()->mutable_transform()->mutable_location()->set_x(
        std::numeric_limits<double>::quiet_NaN());

    const PlayerAllData landed = current;
    EXPECT_TRUE(player_exit::IsPersistedPayloadCurrent(landed, current)) << "同一份数据,NaN 坐标也判收敛";

    PlayerAllData moved = current;
    moved.mutable_player_database_data()->mutable_transform()->mutable_location()->set_y(5.0);
    EXPECT_FALSE(player_exit::IsPersistedPayloadCurrent(landed, moved)) << "别的坐标变了照样判不收敛";
}

TEST(SaveSeq, SnapshotStripsLastSaveSeq)
{
    PlayerAllData landed;
    landed.set_last_save_seq(31337);
    landed.mutable_player_database_data()->set_player_id(77);

    PlayerLastPersistedSnapshotComp comp;
    comp.Replace(landed);
    ASSERT_TRUE(comp.HasSnapshot());
    EXPECT_EQ(comp.snapshot->last_save_seq(), 0u) << "快照不保留 last_save_seq";
    EXPECT_EQ(comp.snapshot->player_database_data().player_id(), 77u) << "业务字段原样保留";
    EXPECT_EQ(landed.last_save_seq(), 31337u) << "入参不改";

    // 已有快照时走赋值分支,同样剥离。
    landed.set_last_save_seq(31338);
    comp.Replace(landed);
    EXPECT_EQ(comp.snapshot->last_save_seq(), 0u);
}

// 快照只留读者当证据用的字段(last_persisted_snapshot_comp.h 的 CopyEvidence)。从快照读新字段时,先加进名单,再在这里补断言。
TEST(SaveSeq, SnapshotKeepsOnlyCommitEvidence)
{
    PlayerAllData landed;
    auto* db = landed.mutable_player_database_data();
    db->set_player_id(77);
    db->mutable_asset_op_ledger()->add_streams()->set_watermark(5);
    db->mutable_inbox_ledger();
    db->mutable_mail_outbox();
    db->mutable_mission_component()->add_scopes();
    db->mutable_festival_beast_component()->add_claim_receipts()->set_pet_id(9);
    auto* ledger = db->mutable_client_request_ledger();
    ledger->set_forge_revision(3);
    ledger->mutable_material_reward()->set_revision(4);
    ledger->add_records();
    ledger->set_next_seq(8);
    auto* pet = db->mutable_pet_component()->add_pets();
    pet->set_pet_id(9);
    pet->set_pet_table_id(1001);
    pet->set_name("not evidence");
    db->mutable_pet_component()->set_active_pet_id(9);
    // 没有读者的字段:不进快照。
    db->mutable_bag_component();
    db->mutable_season_component();
    db->mutable_currency();

    PlayerLastPersistedSnapshotComp comp;
    comp.Replace(landed);
    const auto& kept = comp.snapshot->player_database_data();
    EXPECT_EQ(kept.player_id(), 77u);
    ASSERT_EQ(kept.asset_op_ledger().streams_size(), 1);
    EXPECT_EQ(kept.asset_op_ledger().streams(0).watermark(), 5u);
    EXPECT_TRUE(kept.has_inbox_ledger());
    EXPECT_TRUE(kept.has_mail_outbox());
    EXPECT_EQ(kept.mission_component().scopes_size(), 1);
    ASSERT_EQ(kept.festival_beast_component().claim_receipts_size(), 1);
    EXPECT_EQ(kept.festival_beast_component().claim_receipts(0).pet_id(), 9u);
    EXPECT_EQ(kept.client_request_ledger().forge_revision(), 3u);
    EXPECT_EQ(kept.client_request_ledger().material_reward().revision(), 4u);
    EXPECT_EQ(kept.client_request_ledger().records_size(), 0) << "逐条请求记录不是证据";
    EXPECT_EQ(kept.client_request_ledger().next_seq(), 0u);
    ASSERT_EQ(kept.pet_component().pets_size(), 1);
    EXPECT_EQ(kept.pet_component().pets(0).pet_id(), 9u);
    EXPECT_EQ(kept.pet_component().pets(0).pet_table_id(), 1001u);
    EXPECT_TRUE(kept.pet_component().pets(0).name().empty()) << "宠物只留身份";
    EXPECT_EQ(kept.pet_component().active_pet_id(), 0u);
    EXPECT_FALSE(kept.has_bag_component());
    EXPECT_FALSE(kept.has_season_component());
    EXPECT_FALSE(kept.has_currency());

    // 再提交一次:上一份里有、这一份里没有的证据不能留下。
    PlayerAllData later;
    later.mutable_player_database_data()->set_player_id(77);
    comp.Replace(later);
    EXPECT_FALSE(comp.snapshot->player_database_data().has_asset_op_ledger());
    EXPECT_EQ(comp.snapshot->player_database_data().pet_component().pets_size(), 0);
}
