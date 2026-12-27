#include <gtest/gtest.h>
#include <google/protobuf/util/message_differencer.h>
#include <chrono>
#include <cstring>
#include <deque>
#include <optional>
#include <utility>
#include <vector>
#include <node_config_manager.h>
#include "hexagons_grid.h"
#include "infra/agones/agones_gameserver_lifecycle.h"
#include "core/node/system/node/muduo_grpc_channel_slot.h"
#include "muduo/net/EventLoop.h"
#include "muduo_grpc/channel.h"
#include "actor/action_state/constants/actor_state.h"
#include "actor/action_state/system/actor_action_state.h"
#include "actor/actor_net_id.h"
#include "core/system/id_generator.h"
#include "core/system/scene_task_scope.h"
#include "engine/core/type_define/player_guid_comp.h"

#include "engine/core/type_define/type_define.h"
#include "modules/bag/bag_system.h"
#include "modules/bag/comp/player_bags_comp.h"
#include "player/comp/player_frozen_comp.h"
#include "player/system/bag_marshal.h"
#include "player/comp/player_key_progress_save_comp.h"
#include "player/comp/player_save_seq_floor_comp.h"
#include "player/system/player_mail_outbox.h"
#include "player/system/player_store_client.h"
#include "player/system/role_admission_system.h"
#include "proto/common/database/bag_quest_mail_data.pb.h"
#include "thread_context/ecs_context.h"
#include "network/node_utils.h"
#include "node/system/discovery/service_node_snapshot.h"
#include "spatial/system/aoi.h"
#include "spatial/comp/grid_comp.h"
#include "player/system/player_scene.h"
#include "player/system/afk_pass.h"
#include "player/system/player_team.h"
#include "proto/scene/scene.pb.h"
#include "world/scene_lifecycle.h"
#include "table/proto/tip/common_error_tip.pb.h"
#include "table/proto/tip/scene_error_tip.pb.h"
#include "spatial/comp/scene_node_scene_comp.h"
#include "entt/src/entt/signal/sigh.hpp"

// 测试宿主不构造 Node,由同一个只读门面安装身份;每例清零,不依赖执行顺序。
NodeInfo &TestLocalNodeInfo()
{
    static NodeInfo info;
    return info;
}

namespace
{
constexpr uint64_t kFixtureAdmissionGeneration = 1;
constexpr uint64_t kFixtureOwnerRevision = 7;
void SetFixtureAdmission(PlayerEnterContext& context);
class LocalNodeInfoResetListener : public ::testing::EmptyTestEventListener
{
    void OnTestStart(const ::testing::TestInfo &) override
    {
        TestLocalNodeInfo().Clear();
        tlsIdGeneratorManager.SetNodeId(94);
        actor_net_id::Install(tlsEcs.actorRegistry);
        RoleAdmissionSystem::Dependencies dependencies;
        for (const Guid player : {Guid{950200001}, Guid{950200002}})
        {
            auto& identity = dependencies.confirmedAdmissions.emplace_back();
            identity.set_player_id(player);
            identity.set_generation(kFixtureAdmissionGeneration);
            identity.set_owner_revision(kFixtureOwnerRevision);
            identity.set_scene_instance_id("explicit-test-scene");
        }
        admission = std::make_unique<RoleAdmissionSystem::ScopedDependencies>(std::move(dependencies));
    }
    void OnTestEnd(const ::testing::TestInfo &) override { admission.reset(); }
    std::unique_ptr<RoleAdmissionSystem::ScopedDependencies> admission;
};
}

// ---------------------------------------------------------------------------
// cross_zone_test — single-process unit tests for the pieces the ownership
// handoff (cross-zone travel / same-zone cross-node scene change,
// docs/design/cross-zone-scene-travel.md) relies on: bag marshal round-trip,
// PlayerFrozenComp semantics, and the handoff-mark withdrawal queue.
// (The "cross-zone repair triad" this file was originally written for — the
// player_migrate data-moving chain — is gone, see History below.)
// Multi-node failure drills live in docs/ops/cross-zone-failure-test-runbook.md
// and need a real two-zone cluster.
//
// STATUS: the 2026-05-19 note that used to sit here ("binary exits with no
// stdout before main()") is obsolete. Commit 01e23eb05 (2026-09-05) fixed the
// vcxproj (hiredisd.lib / absl lib dir / battle.lib), registered the project in
// game.sln with Build.0, added it to tools/scripts/run_cpp_tests.ps1 (which
// also syncs the zlibd / rdkafka DLLs — a missing DLL makes a test exe exit
// silently with 0xC0000135, the likely cause of the old symptom) and recorded
// the project green. It has NOT been re-run since the
// cross-zone travel code (phase 1/2/3) landed — that is pending Codex.
//
// What this file covers (all single-process, gtest-runnable):
//   1. BagMarshalRoundTrip      — Marshal → Unmarshal preserves all items
//                                 + capacities across all 4 bag_type slots.
//   2. BagMarshalEmptyBag       — empty bags round-trip cleanly (zero items,
//                                 zero capacities, no spurious entries).
//   3. BagMarshalNoBagsComp     — Marshal on a player without
//                                 PlayerBagsComp emits empty BagAllData
//                                 without crashing.
//   4. BagUnmarshalCreatesComp  — Unmarshal on a fresh player entity uses
//                                 get_or_emplace to create PlayerBagsComp,
//                                 so whoever rebuilds the player from a
//                                 PlayerAllData snapshot (the node taking
//                                 over after an ownership handoff) doesn't
//                                 have to pre-emplace.
//   5. BagUnmarshalCarriesBadType — bag_type >= kBagTypeCount in incoming
//                                 BagAllData stays out of the runtime bags
//                                 and is carried verbatim back to the
//                                 snapshot (mixed-version §12, batch 5),
//                                 not dropped, not crashed.
//   6. FrozenCompMarker         — PlayerFrozenComp emplace/remove +
//                                 IsPlayerFrozen() semantics.
//   7. HandoffMarkWithdrawQueue — the pending-withdrawal table for handoff
//                                 marks (handoff_mark_withdraw.h): dedup,
//                                 retry pacing, no expiry by mark TTL, exact-value
//                                 confirm, no capacity cap (never drops), and that the Lua
//                                 stays a *conditional* delete. Pure container,
//                                 time is injected; the Redis glue around it
//                                 (WithdrawHandoffMark) is not covered here.
//   8. TravelOutcomeReset       — travel_outcome (player_lifecycle.h): when a
//                                 granted-without-reply handoff must tip + kick
//                                 the client (cross-zone + failed/no-reply only)
//                                 and the "location is this handoff's awaiting
//                                 placement" predicate. Pure functions; the MGET
//                                 glue in ResolveTravelOutcome is not covered.
//   9. ExitPersist              — Z1 exit-save convergence (§12.6.3 step 1): the
//                                 exit-intent predicates plus ECS-level regressions
//                                 that drive HandlePlayerAsyncSaved /
//                                 HandleExitGameNode in a host without Redis.
//   10. ExitRelease             — A1′ release mark / A2′ fence confirm
//                                 (§12.6.3 steps 2/3): pure decisions, the Lua
//                                 fragments that matter, and the no-Redis ECS seams.
//   11. EnterSceneReplyRoute    — EnterScene replies are routed by the echoed
//                                 correlation_id (enter_scene_reply::Classify /
//                                 IsSuspiciousUnmatched), plus ECS-level cases that
//                                 drive PlayerLifecycleSystem::DispatchEnterSceneReply:
//                                 a foreign reply never becomes handoff evidence,
//                                 the §11.2 "18 starts a same-zone handoff" chain
//                                 still works, and an old scene_manager (no echo,
//                                 corr 0) falls back to today's player_id matching.
//   12. TravelFreezeCap         — handoff freeze hard cap + dispatch window
//                                 (travel_freeze_cap.h): the budget relations the
//                                 static_asserts guard, DecideFreezeCap / dispatch
//                                 window / monotonic re-check pure functions, plus
//                                 ECS-level seams in a host without Redis that drive
//                                 EnforceTravelFreezeCaps (unfreeze only when the
//                                 handoff mark was never sent, otherwise tip + kick +
//                                 destroy without persisting) and the set_mark-stage
//                                 gate in BeginTravelHandoff; plus the handoff-mark SET
//                                 ERROR reply only aborting its own generation
//                                 (HandleTravelMarkWriteRejected).
//   13. TravelOwnership         — GO-2 source-side verdict (§12.8 decision table
//                                 B4–B9): travel_outcome::ClassifyOwnership (unchanged
//                                 epoch wins, only this handoff's rollback receipt with a
//                                 full cross-check is adopted, the returned-after-grant
//                                 counterexample is never adopted) and the shape of
//                                 handoff_sql_barrier::kJudgeOutcomeLua (revokes to R,
//                                 deletes only its own lineage, leaves a superseded
//                                 qualification untouched). The script's Redis behaviour is
//                                 covered by the Go cross-language golden test
//                                 go/scene_manager/internal/logic/owner_epoch_crosslang_test.go.
//   14. RelocateConfirm         — CPP-3 pending-confirmation table for drain /
//                                 evacuation relocates (relocate_confirm.h): ticket
//                                 voiding, claiming replies / transport failures by
//                                 correlation_id, placement verdicts (zone / node / scene
//                                 only), the settle rule, the six-way credential decision,
//                                 "kick blind only when none of our requests can have
//                                 written a placement", and the Table's phase transitions /
//                                 due classification with injected time; plus ECS-level
//                                 seams in a host without scene_manager / gate / Redis
//                                 (not sent → verify → kick, reentry reconcile, ticket
//                                 voiding, the local re-check before a kick).

//   15. BagEquipInstanceData    — the equipment instance data (ItemEntry.equip,
//                                 docs/design/equipment-attributes.md §3.1) rides the
//                                 saved PlayerAllData across a hop: attribute rows and
//                                 the has_equip() presence both survive, in the
//                                 player_database record and in the legacy top-level
//                                 mirror alike.
//   16. EnterFence              — scene enter session fence (login_generation,
//                                 docs/design/scene-enter-session-fence.md §5):
//                                 the enter_fence::Decide table cell by cell and
//                                 DecideAll's merge rule, plus ECS-level seams that
//                                 drive PlayerLifecycleSystem::HandleEnterGameNode in a
//                                 host without Redis (stale cross-session enters are
//                                 rejected on the entity / pending / relocate-entry
//                                 paths, same-session merges, owned-only SessionMap
//                                 erasure, the bind-time re-check in EnterScene).
//
// History: these cases were written for the player_migrate data-moving chain
// (Kafka PlayerMigrationEvent + ACK + CrossZoneReaper). That chain was
// decommissioned on 2026-09-18 (cross-zone-scene-travel.md §11.3): players no
// longer move between zones by shipping PlayerAllData, the target zone loads
// them from the shared Redis after an owner_epoch handoff. The marshal
// round-trip and PlayerFrozenComp semantics tested here are still what that
// handoff relies on, so the cases stay.
//
// What this file does NOT cover (intentionally):
//   - The handoff chain end-to-end (StartTravelHandoff → save → handoff mark →
//     scene_manager.EnterScene → reply / watchdog) — needs scene-node bootstrap
//     (tlsRedisSystem, world tick, a scene_manager). See robot travel-smoke.
//   - Freeze cap (section 12) pieces the no-Redis / no-EventLoop host cannot reach
//     (code review + runbook scenario H only):
//       * the enter_scene-stage dispatch-window gate in PublishAndEnterTravel
//         (only reachable from the handoff SET's OK callback);
//       * the StartTravelHandoff fast-path forced save (HasUnsettledPlayerSave needs
//         a real player-data Redis client, it is always false here);
//       * the "unsettled save → defer destroy" branch of
//         ConcludeHandoffAfterMarkSent (same reason);
//       * RunAtMonotonic re-arming on an early muduo wake-up (needs an EventLoop).
//   - GO-2 (section 13) pieces that need a Redis reply: the judge-script callback
//     (JudgeTravelOutcomeReply: adopt → unfreeze → forced save, receipt anomaly →
//     ConcludeHandoffAfterMarkSent) and the conditional evacuation mark write in
//     DispatchEmergencyRelocate — runbook B4a / B4b / B5 and the evacuation drill only.
//   - Relocate confirmation (section 14) pieces the host cannot reach — the send
//     needs a running EventLoop with a live scene_manager behind the muduo_grpc
//     channel, and the verify needs a zone Redis, so these are
//     covered by the pure-function / Table cases and runbook scenario V only:
//       * anything past kAwaitingReply at the ECS level;
//       * the kVerify branches of the correlated reply claim and the transport-failure
//         claim (only the reply claim calls Table::MarkCompletion; a transport failure
//         is "outcome unknown" and deliberately leaves completionSeen false);
//       * the "previous relocate's own request is still unsettled" source of
//         earlierEnterSceneMayReply for an entry that was actually sent (the host only
//         reaches it through an earlier-flagged, never-sent previous entry), and that
//         source's settleAt bound (registration reads the real monotonic clock, there is
//         no injection point to get past the previous entry's settleAt);
//       * the glue that keeps the ticket on a same-session reentry while the whole node is
//         evacuating (tlsEmergencyRelocating has no reset hook; the decision itself is the
//         pure CancelsTicketOnReentry, covered by RelocateConfirmTicket.*);
//       * HandleRelocateVerifyReply, including the glue that drops stale verify replies;
//       * the conditional credential write;
//       * the kSent path of PushToSessionViaGate.
//   - Enter fence (section 16) pieces outside the scene library: the node-level
//     handlers (SceneHandler::PlayerEnterGameNode's AsyncLoad, UpdateSessionDetail's
//     fence call) and the [EnterFence] 30s summary line in RedisSystem.
// ---------------------------------------------------------------------------

namespace
{

// One-shot helper: emplace 4 bags with a few items spread across kInventory /
// kWarehouse / kEquipment, return the player entity. Capacities deliberately
// non-default to verify capacities[] round-trip carries unlock state.
entt::entity CreatePlayerWithStockedBags(uint32_t playerSeed)
{
    auto& reg = tlsEcs.actorRegistry;
    const auto player = reg.create();

    auto& bags = reg.emplace<PlayerBagsComp>(player);

    // kInventory (0): 3 items at pos 0/1/2.
    bags.bags[kInventory].SetCapacityForRestore(50);
    bags.bags[kInventory].InsertItemForRestore(
        /*guid=*/100ULL + playerSeed, /*configId=*/1001, /*stackSize=*/5, /*pos=*/0);
    bags.bags[kInventory].InsertItemForRestore(101ULL + playerSeed, 1002, 1, 1);
    bags.bags[kInventory].InsertItemForRestore(102ULL + playerSeed, 1003, 99, 2);

    // kWarehouse (1): 1 item.
    bags.bags[kWarehouse].SetCapacityForRestore(100);
    bags.bags[kWarehouse].InsertItemForRestore(200ULL + playerSeed, 2001, 50, 0);

    // kEquipment (2): 2 items in different slots. Capacity must be >= MinimumEquipmentCapacity()
    // (11) so Unmarshal does not clamp it upward as a legacy save.
    bags.bags[kEquipment].SetCapacityForRestore(16);
    bags.bags[kEquipment].InsertItemForRestore(300ULL + playerSeed, 3001, 1, 0);
    bags.bags[kEquipment].InsertItemForRestore(301ULL + playerSeed, 3002, 1, 5);

    // kTemporary (3): empty + custom capacity.
    bags.bags[kTemporary].SetCapacityForRestore(200);

    return player;
}

// Collect items across all four bags into a flat (bagType, guid, configId,
// stackSize, pos) tuple list. Order-insensitive comparison is the caller's
// responsibility (Marshal walks an unordered_map internally).
struct ItemSnapshot
{
    uint32_t bagType;
    Guid guid;
    uint32_t configId;
    uint32_t stackSize;
    uint32_t pos;

    bool operator<(const ItemSnapshot& o) const
    {
        if (guid != o.guid) return guid < o.guid;
        return bagType < o.bagType;
    }
    bool operator==(const ItemSnapshot& o) const
    {
        return bagType == o.bagType && guid == o.guid && configId == o.configId
            && stackSize == o.stackSize && pos == o.pos;
    }
};

std::vector<ItemSnapshot> SnapshotPlayerBags(entt::entity player)
{
    std::vector<ItemSnapshot> out;
    const auto& bags = tlsEcs.actorRegistry.get<PlayerBagsComp>(player);
    for (uint32_t bagType = 0; bagType < static_cast<uint32_t>(kBagTypeCount); ++bagType)
    {
        const auto& bag = bags.bags[bagType];
        bag.ForEachItem([&](Guid guid, const ItemComp& item) {
            out.push_back({bagType, guid, item.config_id(), item.size(),
                           bag.GetItemPosByGuid(guid)});
        });
    }
    std::sort(out.begin(), out.end());
    return out;
}

// Capacity vector helper.
std::array<std::size_t, kBagTypeCount> SnapshotCapacities(entt::entity player)
{
    std::array<std::size_t, kBagTypeCount> caps{};
    const auto& bags = tlsEcs.actorRegistry.get<PlayerBagsComp>(player);
    for (uint32_t i = 0; i < kBagTypeCount; ++i)
    {
        caps[i] = bags.bags[i].Capacity();
    }
    return caps;
}

}  // namespace

// ============================================================================
// Bag Marshal/Unmarshal — round-trip preserves data
// ============================================================================
TEST(CrossZoneBagMarshal, RoundTripPreservesAllItemsAndCapacities)
{
    tlsEcs.actorRegistry.clear();

    const auto sourcePlayer = CreatePlayerWithStockedBags(/*seed=*/0);
    const auto sourceItems = SnapshotPlayerBags(sourcePlayer);
    const auto sourceCaps  = SnapshotCapacities(sourcePlayer);

    // Marshal source → proto → wire-equivalent serialize/parse → Unmarshal
    // into a fresh entity (simulates the cross-zone hop into a new node).
    BagAllData wire;
    bag_marshal::Marshal(sourcePlayer, wire);

    // Verify Marshal output sizes — sanity check before round-trip.
    EXPECT_EQ(wire.items_size(), 6) << "expected 3+1+2+0 items across 4 bags";
    EXPECT_EQ(wire.capacities_size(), static_cast<int>(kBagTypeCount));

    // Actually serialize/parse to catch proto schema bugs (any missing
    // field in the .proto would silently drop here).
    std::string bytes;
    ASSERT_TRUE(wire.SerializeToString(&bytes));
    BagAllData wireOnDest;
    ASSERT_TRUE(wireOnDest.ParseFromString(bytes));

    // Destination side: fresh entity, Unmarshal should rebuild
    // PlayerBagsComp via get_or_emplace.
    const auto destPlayer = tlsEcs.actorRegistry.create();
    bag_marshal::Unmarshal(destPlayer, wireOnDest);

    const auto destItems = SnapshotPlayerBags(destPlayer);
    const auto destCaps  = SnapshotCapacities(destPlayer);

    EXPECT_EQ(sourceItems, destItems)
        << "round-trip should preserve every item's (bagType, guid, configId, "
        << "stackSize, pos). If this fails, check bag_marshal.cpp Marshal "
        << "Bag::ForEachItem / Unmarshal Bag::InsertItemForRestore.";
    EXPECT_EQ(sourceCaps, destCaps)
        << "per-bag capacities (unlock state) must round-trip via "
        << "BagAllData.capacities[]";
}

TEST(CrossZoneBagMarshal, EmptyBagRoundTrip)
{
    tlsEcs.actorRegistry.clear();

    const auto source = tlsEcs.actorRegistry.create();
    tlsEcs.actorRegistry.emplace<PlayerBagsComp>(source);  // all 4 bags empty + default capacities

    BagAllData wire;
    bag_marshal::Marshal(source, wire);
    EXPECT_EQ(wire.items_size(), 0);
    EXPECT_EQ(wire.capacities_size(), static_cast<int>(kBagTypeCount))
        << "Marshal must always emit kBagTypeCount capacities even for empty bags, "
        << "so destination can index bag_type → capacity directly.";

    const auto dest = tlsEcs.actorRegistry.create();
    bag_marshal::Unmarshal(dest, wire);
    EXPECT_EQ(SnapshotPlayerBags(dest).size(), 0u);
}

TEST(CrossZoneBagMarshal, MarshalWithoutBagsCompYieldsEmpty)
{
    tlsEcs.actorRegistry.clear();

    // Player without PlayerBagsComp — Marshal should NOT crash, just emit
    // empty BagAllData (matches the comment in bag_marshal.cpp Marshal()).
    const auto player = tlsEcs.actorRegistry.create();
    BagAllData wire;
    ASSERT_NO_THROW(bag_marshal::Marshal(player, wire));
    EXPECT_EQ(wire.items_size(), 0);
    EXPECT_EQ(wire.capacities_size(), 0)
        << "no PlayerBagsComp → no capacities emitted (Marshal early-returns)";
}

TEST(CrossZoneBagMarshal, UnmarshalCreatesPlayerBagsComp)
{
    tlsEcs.actorRegistry.clear();

    // Fresh player entity, no bags. Unmarshal should get_or_emplace.
    const auto player = tlsEcs.actorRegistry.create();
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerBagsComp>(player));

    BagAllData wire;
    wire.add_capacities(64);
    wire.add_capacities(128);
    wire.add_capacities(20);
    wire.add_capacities(256);
    auto* item = wire.add_items();
    item->mutable_instance()->set_item_id(999);
    item->mutable_instance()->set_config_id(1234);
    item->mutable_instance()->set_size(7);
    item->set_pos(3);
    item->set_bag_type(static_cast<uint32_t>(kInventory));

    bag_marshal::Unmarshal(player, wire);
    ASSERT_TRUE(tlsEcs.actorRegistry.any_of<PlayerBagsComp>(player))
        << "Unmarshal must emplace PlayerBagsComp so the node rebuilding the player "
        << "from a snapshot doesn't have to pre-emplace it";

    const auto items = SnapshotPlayerBags(player);
    ASSERT_EQ(items.size(), 1u);
    EXPECT_EQ(items[0].guid, 999u);
    EXPECT_EQ(items[0].configId, 1234u);
    EXPECT_EQ(items[0].stackSize, 7u);
    EXPECT_EQ(items[0].pos, 3u);
    EXPECT_EQ(items[0].bagType, static_cast<uint32_t>(kInventory));
}

// 本版本不认识的包类型(新版本加的包)的条目与容量:不进任何运行时包、不崩,整份原样携带,存盘原样写回
// (docs/design/mixed-version-persist-field-protection.md §12,第 5 批)。以前这里直接丢弃 —— 新版本加了包类型后
// 回滚 scene,旧版本一存盘,新包里的物品就全没了。
TEST(CrossZoneBagMarshal, UnmarshalCarriesOutOfRangeBagTypeVerbatim)
{
    tlsEcs.actorRegistry.clear();

    const auto player = tlsEcs.actorRegistry.create();
    BagAllData wire;
    for (uint32_t bagType = 0; bagType < static_cast<uint32_t>(kBagTypeCount); ++bagType)
    {
        wire.add_capacities(20 + bagType);
    }
    wire.add_capacities(77); // 下标 kBagTypeCount:新版本加的第一个包
    wire.add_capacities(88);
    // Two items: one valid (kInventory), one bag_type out of range.
    auto* good = wire.add_items();
    good->mutable_instance()->set_item_id(1);
    good->mutable_instance()->set_config_id(100);
    good->mutable_instance()->set_size(1);
    good->set_pos(0);
    good->set_bag_type(static_cast<uint32_t>(kInventory));

    auto* bad = wire.add_items();
    bad->set_pos(5);
    bad->set_bag_type(static_cast<uint32_t>(kBagTypeCount) + 5);  // future / corrupt
    bad->mutable_instance()->set_item_id(2);
    bad->mutable_instance()->set_config_id(200);
    bad->mutable_instance()->set_size(3);
    bad->mutable_instance()->mutable_unknown_fields()->AddVarint(412345, 9); // 新版本的物品属性
    const ItemEntry badCopy = *bad;

    bag_marshal::Unmarshal(player, wire);
    const auto items = SnapshotPlayerBags(player);
    ASSERT_EQ(items.size(), 1u) << "out-of-range bag_type must not enter any runtime bag, and must not crash";
    EXPECT_EQ(items[0].guid, 1u);
    const auto& bags = tlsEcs.actorRegistry.get<PlayerBagsComp>(player);
    ASSERT_EQ(1u, bags.unsupportedBagTypes.items.size());
    EXPECT_EQ(std::vector<uint32_t>({77u, 88u}), bags.unsupportedBagTypes.capacities);

    BagAllData saved;
    bag_marshal::Marshal(player, saved);
    ASSERT_EQ(static_cast<int>(kBagTypeCount) + 2, saved.capacities_size());
    EXPECT_EQ(77u, saved.capacities(static_cast<int>(kBagTypeCount)));
    EXPECT_EQ(88u, saved.capacities(static_cast<int>(kBagTypeCount) + 1));
    ASSERT_EQ(2, saved.items_size());
    EXPECT_EQ(1u, saved.items(0).instance().item_id());
    EXPECT_TRUE(google::protobuf::util::MessageDifferencer::Equals(badCopy, saved.items(1)))
        << "the unknown bag type's entry must be written back verbatim, unknown fields included";
    EXPECT_EQ(saved.items(1).SerializeAsString(), badCopy.SerializeAsString());

    // 重新还原(回档到已有实体):载荷里没有越界记录时,上一次携带的不得残留。
    BagAllData withoutUnsupported;
    *withoutUnsupported.add_items() = wire.items(0);
    bag_marshal::Unmarshal(player, withoutUnsupported);
    EXPECT_TRUE(bags.unsupportedBagTypes.items.empty());
    EXPECT_TRUE(bags.unsupportedBagTypes.capacities.empty());
    BagAllData resaved;
    bag_marshal::Marshal(player, resaved);
    EXPECT_EQ(static_cast<int>(kBagTypeCount), resaved.capacities_size());
    EXPECT_EQ(1, resaved.items_size());
}

// ============================================================================
// PlayerFrozenComp invariants
// ============================================================================
#include "player/system/player_lifecycle.h"

TEST(CrossZoneFrozen, IsPlayerFrozenReflectsComponent)
{
    tlsEcs.actorRegistry.clear();

    const auto player = tlsEcs.actorRegistry.create();
    EXPECT_FALSE(PlayerLifecycleSystem::IsPlayerFrozen(player))
        << "fresh entity is not frozen";

    auto& frozen = tlsEcs.actorRegistry.emplace<PlayerFrozenComp>(player);
    frozen.frozenAtMs = 12345;
    frozen.toZoneId = 42;
    frozen.migrateAttempts = 1;
    EXPECT_TRUE(PlayerLifecycleSystem::IsPlayerFrozen(player));

    tlsEcs.actorRegistry.remove<PlayerFrozenComp>(player);
    EXPECT_FALSE(PlayerLifecycleSystem::IsPlayerFrozen(player))
        << "removing the component must clear Frozen state immediately so "
        << "business systems unblock writes on the same tick.";
}

TEST(CrossZoneFrozen, InvalidEntityIsNotFrozen)
{
    tlsEcs.actorRegistry.clear();

    EXPECT_FALSE(PlayerLifecycleSystem::IsPlayerFrozen(entt::null))
        << "entt::null must return false, not crash. Defensive contract "
        << "matches the implementation in player_lifecycle.cpp.";
}

// ============================================================================
// 7. HandoffMarkWithdrawQueue —— handoff 标记待撤回表(纯容器,时间由用例注入)
// ============================================================================
#include <chrono>
#include <optional>
#include <string>

#include "player/system/handoff_mark_withdraw.h"

namespace
{
    namespace hmw = handoff_mark_withdraw;

    constexpr uint64_t kWithdrawPlayerA = 100000000000001ull;
    constexpr uint64_t kWithdrawPlayerB = 100000000000002ull;
    // 标记 TTL 300s + 原先的 5s 余量 = 2026-10-23 之前的放弃时刻。用例拿它把时间推过标记 TTL,证明条目不因此到期。
    constexpr std::chrono::seconds kWithdrawTtl{305};

    // 任意固定起点:用例只关心相对时间,不读真实时钟。
    hmw::Clock::time_point WithdrawT0()
    {
        return hmw::Clock::time_point{} + std::chrono::hours(1);
    }
} // namespace

TEST(HandoffMarkWithdrawQueue, AddThenHasPlayer)
{
    hmw::Queue queue;
    EXPECT_TRUE(queue.Add(kWithdrawPlayerA, "7:100", WithdrawT0()));
    EXPECT_EQ(queue.size(), 1u);
    EXPECT_TRUE(queue.HasPlayer(kWithdrawPlayerA));
    EXPECT_FALSE(queue.HasPlayer(kWithdrawPlayerB)) << "闸口按 player_id 判,不能误伤别的玩家";
}

TEST(HandoffMarkWithdrawQueue, DuplicateAddKeepsOriginalEntry)
{
    hmw::Queue queue;
    ASSERT_TRUE(queue.Add(kWithdrawPlayerA, "7:100", WithdrawT0()));
    EXPECT_FALSE(queue.Add(kWithdrawPlayerA, "7:100", WithdrawT0() + std::chrono::seconds(100)))
        << "同 (player, mark, holder) 幂等:返回 false,不另起一条";
    EXPECT_EQ(1u, queue.size());
    const auto due = queue.CollectDue(WithdrawT0());
    ASSERT_EQ(1u, due.size()) << "重复登记不得把原条目的重试时刻往后推";
    EXPECT_EQ(1u, due[0].attempts);
}

TEST(HandoffMarkWithdrawQueue, CollectDueRespectsNextAttempt)
{
    hmw::Queue queue;
    ASSERT_TRUE(queue.Add(kWithdrawPlayerA, "7:100", WithdrawT0()));

    auto due = queue.CollectDue(WithdrawT0());
    ASSERT_EQ(due.size(), 1u) << "新登记的条目立刻到期,第一次撤回由它发出";
    EXPECT_EQ(due[0].playerId, kWithdrawPlayerA);
    EXPECT_EQ(due[0].markValue, "7:100");
    EXPECT_EQ(due[0].attempts, 1u) << "首发 = 1:调用方只在首发失败时打 ERROR";

    due = queue.CollectDue(WithdrawT0() + hmw::kRetryInterval - std::chrono::seconds(1));
    EXPECT_TRUE(due.empty()) << "重试间隔之内不重发";

    // 原来这里用重连的 force 越过重试间隔;重连补发已删(R14),改为把时刻推进到条目的重试时刻。
    due = queue.CollectDue(WithdrawT0() + hmw::kRetryInterval);
    ASSERT_EQ(due.size(), 1u) << "到了重试间隔才重发";
    EXPECT_EQ(due[0].attempts, 2u) << "间隔内被跳过的那一轮不计次,真正取走才加一";

    EXPECT_EQ(queue.size(), 1u) << "CollectDue 只取副本,销账只能靠 Confirm";
    EXPECT_TRUE(queue.HasPlayer(kWithdrawPlayerA));
}

TEST(HandoffMarkWithdrawQueue, UnconfirmedRevocationNeverExpiresByMarkTTL)
{
    hmw::Queue queue;
    ASSERT_TRUE(queue.Add(kWithdrawPlayerA, "7:100", WithdrawT0()));
    // 标记 TTL(连同原先的余量)已过、撤回仍没确认:条目照样被取走重发,不放弃。
    const auto due = queue.CollectDue(WithdrawT0() + kWithdrawTtl + std::chrono::seconds(1));
    ASSERT_EQ(1u, due.size());
    EXPECT_EQ(1u, queue.size()); EXPECT_TRUE(queue.HasPlayer(kWithdrawPlayerA));
    // Redis 停一整天也一样:没有截止,只有 Confirm 能销账。
    const auto later = queue.CollectDue(WithdrawT0() + std::chrono::hours(24));
    ASSERT_EQ(1u, later.size());
    EXPECT_EQ(1u, queue.size()); EXPECT_TRUE(queue.HasPlayer(kWithdrawPlayerA));
}

TEST(HandoffMarkWithdrawQueue, ConfirmRemovesOnlyExactValue)
{
    hmw::Queue queue;
    ASSERT_TRUE(queue.Add(kWithdrawPlayerA, "7:100", WithdrawT0()));
    ASSERT_TRUE(queue.Add(kWithdrawPlayerA, "7:200", WithdrawT0()));

    EXPECT_FALSE(queue.Confirm(kWithdrawPlayerA, "7:300")) << "不在表里的标记销不了账";
    EXPECT_FALSE(queue.Confirm(kWithdrawPlayerB, "7:100")) << "别的玩家的同值标记也不行";
    EXPECT_TRUE(queue.Confirm(kWithdrawPlayerA, "7:100"));
    EXPECT_EQ(queue.size(), 1u);
    EXPECT_TRUE(queue.HasPlayer(kWithdrawPlayerA)) << "\"7:200\" 还没确认,闸口不能放开";
    EXPECT_FALSE(queue.Confirm(kWithdrawPlayerA, "7:100")) << "重复应答的第二次销账是 no-op";

    EXPECT_TRUE(queue.Confirm(kWithdrawPlayerA, "7:200"));
    EXPECT_FALSE(queue.HasPlayer(kWithdrawPlayerA));
}

// 回归(2026-11-11):原实现满 4096 条就拒收,而 WithdrawHandoffMark 不看返回值 —— 第 4097 条撤回既不登记也不发送、
// 没有日志也没有计数:旧资格与标记一直有效到 TTL 或下一次入场登记,IsSceneChangeBusy 这第二道闸也不拦那名玩家
// (后果见 handoff_mark_withdraw.h 文件头)。
// 现在表不设上限:超过旧上限的那一条照样登记、照样拦人、照样被取走发出,前面的条目一条不丢。
TEST(HandoffMarkWithdrawQueue, KeepsEveryUnconfirmedRevocationBeyondFormerCap)
{
    constexpr std::size_t kFormerCap = 4096;
    constexpr std::size_t kCount = kFormerCap + 1;
    hmw::Queue queue;
    for (std::size_t i = 0; i < kCount; ++i)
    {
        ASSERT_TRUE(queue.Add(i + 1, "7:100", WithdrawT0())) << "第 " << i + 1 << " 条不得被拒收";
    }
    EXPECT_EQ(kCount, queue.size());
    EXPECT_TRUE(queue.HasPlayer(1)) << "最早的条目不得被淘汰";
    EXPECT_TRUE(queue.HasPlayer(kCount)) << "超过旧上限的那一条必须拦得住这名玩家";

    const auto due = queue.CollectDue(WithdrawT0());
    ASSERT_EQ(kCount, due.size()) << "每一条都要真的发出去";
    std::size_t beyondCapSent = 0;
    for (const auto &entry : due)
    {
        if (entry.playerId == kCount)
        {
            ++beyondCapSent;
        }
    }
    EXPECT_EQ(1u, beyondCapSent);
}

TEST(HandoffMarkWithdrawQueue, LuaIsConditionalDelete)
{
    const std::string lua = handoff_sql_barrier::kRevokeFenceLua;
    EXPECT_NE(lua.find("raw~=ARGV[1] and raw~=ARGV[2] and raw~=ARGV[3]"), std::string::npos);
    EXPECT_LT(lua.find("redis.call('HSET'"), lua.find("redis.call('DEL'")) << "mark缺席也先撤资格";
    EXPECT_NE(lua.find("sameholder(held,next)"), std::string::npos);
    EXPECT_EQ(lua.find("tonumber"), std::string::npos);
}

// ============================================================================
// TravelOutcomeReset — 交接已被放行却没收到放行应答时,要不要在销毁实体之前给客户端
// 发失败 tip + 踢线 34(player_lifecycle.h travel_outcome)。纯函数,不需要 Redis / 场景宿主;
// 运行期那道"实体没在退出"的条件和 MGET 胶水不在这里覆盖,要靠真实环境故障注入验证
// (docs/design/cross-zone-scene-travel.md §12)。
// ============================================================================
namespace
{
namespace to = travel_outcome;

constexpr to::Evidence kAllEvidence[] = {
    to::Evidence::kSucceeded,
    to::Evidence::kFailed,
    to::Evidence::kNoReply,
    to::Evidence::kMarkWriteUnknown,
    to::Evidence::kAnomalous,
};
static_assert(std::size(kAllEvidence) == to::kEvidenceCount, "新增证据种类时补进这张表,并补判据用例");

constexpr uint32_t kTargetZone = 2;
constexpr uint64_t kGrantedEpoch = 8;
} // namespace

TEST(TravelOutcomeReset, CrossZoneFailedOrNoReplyResetsClient)
{
    EXPECT_TRUE(to::ShouldResetClientOnGrant(/*crossZone=*/true, to::Evidence::kFailed))
        << "显式失败应答但 epoch 已变:客户端没拿到重定向,不踢就挂在哑连接上";
    EXPECT_TRUE(to::ShouldResetClientOnGrant(/*crossZone=*/true, to::Evidence::kNoReply))
        << "看门狗到期(含 zrpc 超时)是 S3L1-1 的主触发形态";
}

TEST(TravelOutcomeReset, CrossZoneOtherEvidenceDoesNotReset)
{
    EXPECT_FALSE(to::ShouldResetClientOnGrant(/*crossZone=*/true, to::Evidence::kSucceeded));
    EXPECT_FALSE(to::ShouldResetClientOnGrant(/*crossZone=*/true, to::Evidence::kMarkWriteUnknown))
        << "EnterScene 根本没发出去,epoch 的推进不是本次交接造成的";
    EXPECT_FALSE(to::ShouldResetClientOnGrant(/*crossZone=*/true, to::Evidence::kAnomalous))
        << "协议异常应答说明不了客户端没拿到结果";
}

TEST(TravelOutcomeReset, SameZoneNeverResets)
{
    // 同 zone 放行靠 RoutePlayerEvent 改绑同一个会话,"没收到应答"时路由往往已经到了,踢线会断掉合法会话。
    for (const auto evidence : kAllEvidence)
    {
        EXPECT_FALSE(to::ShouldResetClientOnGrant(/*crossZone=*/false, evidence))
            << "evidence=" << to::EvidenceName(evidence);
    }
}

TEST(TravelOutcomeReset, EvidenceNamesCoverEveryValue)
{
    for (const auto evidence : kAllEvidence)
    {
        EXPECT_STRNE(to::EvidenceName(evidence), "?");
    }
    EXPECT_STREQ(to::EvidenceName(to::Evidence::kCount), "?") << "越界不能读出数组外";
}

TEST(TravelOutcomeReset, AwaitingPlacementOfThisHandoff)
{
    EXPECT_TRUE(to::IsAwaitingPlacementOfHandoff(/*locationNodeEmpty=*/true, kTargetZone, kGrantedEpoch,
                                                 kTargetZone, kGrantedEpoch))
        << "第一条腿写下的等待落点:无节点、目标 zone、location 里的 epoch 就是当前 owner_epoch";
}

TEST(TravelOutcomeReset, NotAwaitingPlacementOfThisHandoff)
{
    EXPECT_FALSE(to::IsAwaitingPlacementOfHandoff(/*locationNodeEmpty=*/false, kTargetZone, kGrantedEpoch,
                                                  kTargetZone, kGrantedEpoch))
        << "已落到某个节点上(第二条腿已落地,或同会话被别的请求改绑):不踢";
    EXPECT_FALSE(to::IsAwaitingPlacementOfHandoff(/*locationNodeEmpty=*/true, /*locationZoneId=*/1, kGrantedEpoch,
                                                  kTargetZone, kGrantedEpoch))
        << "等待落点在别的 zone:不是本次交接写的";
    EXPECT_FALSE(to::IsAwaitingPlacementOfHandoff(/*locationNodeEmpty=*/true, kTargetZone, kGrantedEpoch - 1,
                                                  kTargetZone, kGrantedEpoch))
        << "location 的 epoch 与同一时刻读到的 owner_epoch 不一致:epoch 是被别的请求推进的";
    EXPECT_FALSE(to::IsAwaitingPlacementOfHandoff(/*locationNodeEmpty=*/true, kTargetZone, /*locationOwnerEpoch=*/0,
                                                  kTargetZone, /*redisOwnerEpoch=*/0))
        << "epoch 为 0(从未铸造)不可能是放行后的等待落点,fail-closed";
    EXPECT_FALSE(to::IsAwaitingPlacementOfHandoff(/*locationNodeEmpty=*/true, /*locationZoneId=*/0, kGrantedEpoch,
                                                  /*targetZoneId=*/0, kGrantedEpoch))
        << "目标 zone 为 0 是非法交接,不据此踢线";
}

TEST(TravelOutcomeReset, RecordedEvidenceOverridesWatchdogNoReply)
{
    // 应答已到、因 Redis 不可用没能裁决,首次挂的 kNoReply 看门狗(不取消)先到期:
    // 裁决必须用组件上记下的应答证据,不能被盖成超时。
    for (const auto recorded : kAllEvidence)
    {
        EXPECT_EQ(to::EffectiveEvidence(/*hasRecorded=*/true, static_cast<uint8_t>(recorded), to::Evidence::kNoReply),
                  recorded)
            << "recorded=" << to::EvidenceName(recorded);
    }
    // 同 zone 成功被盖成 kNoReply 会补假失败 tip;跨 zone 协议异常被盖成 kNoReply 会被踢线。
    EXPECT_FALSE(to::ShouldResetClientOnGrant(
        /*crossZone=*/true,
        to::EffectiveEvidence(true, static_cast<uint8_t>(to::Evidence::kAnomalous), to::Evidence::kNoReply)));
}

TEST(TravelOutcomeReset, NoRecordedEvidenceKeepsIncoming)
{
    for (const auto incoming : kAllEvidence)
    {
        EXPECT_EQ(to::EffectiveEvidence(/*hasRecorded=*/false, /*recorded=*/0, incoming), incoming)
            << "incoming=" << to::EvidenceName(incoming);
    }
    EXPECT_EQ(to::EffectiveEvidence(/*hasRecorded=*/true, static_cast<uint8_t>(to::kEvidenceCount),
                                    to::Evidence::kNoReply),
              to::Evidence::kNoReply)
        << "记下的底层值越界视同没记,不得转换成非法枚举";
}

// ============================================================================
// 9. ExitPersist —— Z1 修复(cross-zone-scene-travel.md §12.6.3 第一步):
//    退出意图组件的纯判据 + HandlePlayerAsyncSaved 退出分支的 ECS 级回归(M15)
// ============================================================================
#include "services/scene/player/system/player_exit_intent.h" // 与 player_lifecycle.h 同一写法
#include "player/comp/player_ownership_comp.h"                  // PlayerOwnerEpochComp
#include "proto/common/component/actor_comp.pb.h"            // Velocity
#include <limits>
#include "player/comp/last_persisted_snapshot_comp.h"
#include "player/system/player_data_loader.h"
#include "player/system/player_persist_marshal.h"
#include "player/comp/player_persist_carry_comp.h"
#include "modules/currency/comp/player_currency_comp.h"
#include "modules/mission/comp/mission_comp.h"
#include "proto/common/component/asset_op_ledger_comp.pb.h"
#include "proto/common/component/player_inbox_ledger_comp.pb.h"
#include "proto/common/component/player_item_gain_block_comp.pb.h"
#include "proto/common/component/player_item_hold_comp.pb.h"
#include "proto/common/component/player_mail_outbox_comp.pb.h"
#include "proto/common/component/player_mystery_merchant_comp.pb.h"
#include "proto/common/component/player_battle_result_comp.pb.h"
#include "proto/common/component/client_request_ledger_comp.pb.h"
#include "proto/common/component/player_comp.pb.h"         // UnregisterPlayer
#include "proto/common/component/player_network_comp.pb.h" // PlayerSessionSnapshotComp
#include "type_alias/player_session_type_alias.h"          // SessionMap
#include "muduo/base/Logging.h"                            // Logger::setOutput:数 WARN 条数
#include <cstdio>
#include <string_view>

namespace
{
constexpr SessionId kSessionAtExit = 131073; // 取自 Z1 实跑日志里被误判的退出会话号
constexpr SessionId kNewerSession = 131074;

constexpr ExitCause kAllExitCauses[] = {
    ExitCause::kUnspecified,
    ExitCause::kClientDisconnect,
    ExitCause::kNodeShutdown,
    ExitCause::kSceneDrain,
    ExitCause::kIdentityConflict,
    ExitCause::kReleasedByTransfer,
    ExitCause::kRoleTradeFrozen,
    ExitCause::kAdmissionSuperseded,
};
static_assert(std::size(kAllExitCauses) == player_exit::kExitCauseCount, "新增退出原因时补进这张表,并补 Merge 用例");
} // namespace

TEST(ExitPersistSession, SameSessionIsNotSuperseding)
{
    // Z1 的回归用例:HandleExitGameNode 不解绑会话,退出会话本身一直留在 SessionMap 里、映射到本玩家。
    // 旧判据把它当成"重连已取代退出",实体成了僵尸。
    EXPECT_FALSE(player_exit::IsSupersedingSession(kSessionAtExit, kSessionAtExit, /*currentMappedToPlayer=*/true));
}

TEST(ExitPersistSession, NewerMappedSessionIsSuperseding)
{
    EXPECT_TRUE(player_exit::IsSupersedingSession(kNewerSession, kSessionAtExit, /*currentMappedToPlayer=*/true));
    EXPECT_TRUE(player_exit::IsSupersedingSession(kNewerSession, kInvalidSessionId, true))
        << "退出时没有会话、之后绑上了一个映射到本玩家的会话:算取代";
}

TEST(ExitPersistSession, UnmappedOrUnboundIsNotSuperseding)
{
    EXPECT_FALSE(player_exit::IsSupersedingSession(kNewerSession, kSessionAtExit, /*currentMappedToPlayer=*/false))
        << "SessionMap 里没有 / 映射到别的玩家:不是本玩家的活会话";
    EXPECT_FALSE(player_exit::IsSupersedingSession(kInvalidSessionId, kSessionAtExit, true));
    EXPECT_FALSE(player_exit::IsSupersedingSession(0, kSessionAtExit, true)) << "0 同样表示没有会话";
}

TEST(ExitPersistCause, NamesCoverEveryValue)
{
    for (const auto cause : kAllExitCauses)
    {
        EXPECT_STRNE(player_exit::ExitCauseName(cause), "?");
    }
    EXPECT_STREQ(player_exit::ExitCauseName(ExitCause::kCount), "?") << "越界不能读出数组外";
}

TEST(ExitPersistCause, MergeSuppressesOnlyForIdentityConflictUnspecifiedOrRoleTradeFrozen)
{
    for (const auto first : kAllExitCauses)
    {
        for (const auto incoming : kAllExitCauses)
        {
            PlayerExitIntentComp intent;
            intent.cause = first;
            player_exit::MergeExitCause(intent, incoming, /*devBypassSuppressesTransfer=*/false);
            const bool expectSuppressed =
                incoming == ExitCause::kIdentityConflict || incoming == ExitCause::kUnspecified ||
                incoming == ExitCause::kRoleTradeFrozen;
            EXPECT_EQ(intent.releaseMarkSuppressed, expectSuppressed)
                << "first=" << player_exit::ExitCauseName(first) << " incoming=" << player_exit::ExitCauseName(incoming);
            EXPECT_EQ(intent.cause, first) << "合并不改第一次的原因";
        }
    }
}

TEST(ExitPersistCause, ReleasedByTransferSuppressesOnlyUnderDevBypass)
{
    PlayerExitIntentComp production;
    production.cause = ExitCause::kClientDisconnect;
    player_exit::MergeExitCause(production, ExitCause::kReleasedByTransfer, /*devBypassSuppressesTransfer=*/false);
    EXPECT_FALSE(production.releaseMarkSuppressed) << "生产口径不压制,由 A1′ 的 owner_epoch 条件把关(M6)";

    PlayerExitIntentComp devBypass;
    devBypass.cause = ExitCause::kClientDisconnect;
    player_exit::MergeExitCause(devBypass, ExitCause::kReleasedByTransfer, /*devBypassSuppressesTransfer=*/true);
    EXPECT_TRUE(devBypass.releaseMarkSuppressed);
}

TEST(ExitPersistCause, RoleTradeFrozenSuppressesReleaseAndPreservesFirstCause)
{
    for (const bool devBypass : {false, true})
    {
        for (const auto first : kAllExitCauses)
        {
            PlayerExitIntentComp intent;
            intent.cause = first;
            player_exit::MergeExitCause(intent, ExitCause::kRoleTradeFrozen, devBypass);
            ASSERT_TRUE(intent.releaseMarkSuppressed);
            EXPECT_EQ(intent.suppressedBy, ExitCause::kRoleTradeFrozen);
            EXPECT_EQ(intent.cause, first) << "交易冻结不能改写第一次退出的原因";
            EXPECT_FALSE(intent.clientDisconnected) << "交易冻结不是客户端断线";

            player_exit::MergeExitCause(intent, ExitCause::kIdentityConflict, devBypass);
            player_exit::MergeExitCause(intent, ExitCause::kClientDisconnect, devBypass);
            EXPECT_TRUE(intent.releaseMarkSuppressed) << "后续退出不能恢复冻结角色的释放标记";
            EXPECT_EQ(intent.suppressedBy, ExitCause::kRoleTradeFrozen) << "保留第一次压制来源";
            EXPECT_EQ(intent.cause, first);
            EXPECT_TRUE(intent.clientDisconnected) << "后续真实断线仍须记录";
        }
    }

    PlayerExitIntentComp alreadySuppressed;
    alreadySuppressed.cause = ExitCause::kClientDisconnect;
    player_exit::MergeExitCause(alreadySuppressed, ExitCause::kIdentityConflict, false);
    player_exit::MergeExitCause(alreadySuppressed, ExitCause::kRoleTradeFrozen, false);
    EXPECT_TRUE(alreadySuppressed.releaseMarkSuppressed);
    EXPECT_EQ(alreadySuppressed.suppressedBy, ExitCause::kIdentityConflict);
    EXPECT_EQ(alreadySuppressed.cause, ExitCause::kClientDisconnect);
}

// 资格被取代合并进已在进行的退出:不压制释放标记(标记只消费实体缓存的原 H,原 H 被轮换就写不成),也不改第一次的原因
// (scene-enter-chain-residuals.md §16)。
TEST(ExitPersistCause, AdmissionSupersededMergeKeepsReleaseMarkEligible)
{
    PlayerExitIntentComp intent;
    intent.cause = ExitCause::kClientDisconnect;
    player_exit::MergeExitCause(intent, ExitCause::kAdmissionSuperseded, /*devBypassSuppressesTransfer=*/true);
    EXPECT_FALSE(intent.releaseMarkSuppressed);
    EXPECT_EQ(intent.suppressedBy, ExitCause::kCount);
    EXPECT_EQ(intent.cause, ExitCause::kClientDisconnect);
    EXPECT_FALSE(intent.clientDisconnected) << "资格被取代不是客户端断线";
    EXPECT_STREQ(player_exit::ExitCauseName(ExitCause::kAdmissionSuperseded), "admission_superseded");
}

TEST(ExitPersistCause, SuppressionIsSticky)
{
    PlayerExitIntentComp intent;
    intent.cause = ExitCause::kClientDisconnect;
    player_exit::MergeExitCause(intent, ExitCause::kIdentityConflict, false);
    ASSERT_TRUE(intent.releaseMarkSuppressed);
    player_exit::MergeExitCause(intent, ExitCause::kNodeShutdown, false);
    EXPECT_TRUE(intent.releaseMarkSuppressed) << "置位后不再清";
    EXPECT_TRUE(player_exit::ShouldSuppressReleaseMarkOnMerge(ExitCause::kCount, false)) << "越界按来源不明处理";
}

// 离场审计快照只在会话真正结束时拍:换节点、排空、疏散之后玩家接着玩,不拍;其余一律拍(拿不准按结束算)。
TEST(ExitPersistCause, OnlyExitsThatEndTheSessionTakeTheLogoutSnapshot)
{
    for (std::size_t i = 0; i < player_exit::kExitCauseCount; ++i)
    {
        const auto cause = static_cast<ExitCause>(i);
        const bool elsewhere = cause == ExitCause::kReleasedByTransfer || cause == ExitCause::kSceneDrain ||
                               cause == ExitCause::kIdentityConflict;
        EXPECT_EQ(elsewhere, player_exit::ContinuesSessionElsewhere(cause)) << player_exit::ExitCauseName(cause);
    }
    EXPECT_FALSE(player_exit::ContinuesSessionElsewhere(ExitCause::kCount)) << "越界按会话结束处理,宁多拍不漏拍";
}

TEST(ExitPersistDecision, FinishOnlyWhenCurrentAndSettled)
{
    using D = player_exit::AfterPersistDecision;
    constexpr uint8_t kMax = player_exit::kMaxExitResaveRounds;
    EXPECT_EQ(player_exit::DecideAfterPersist(true, false, 0, kMax), D::kFinish);
    EXPECT_EQ(player_exit::DecideAfterPersist(true, false, kMax, kMax), D::kFinish)
        << "超限之后的落地只要收敛了照样收尾";
    EXPECT_EQ(player_exit::DecideAfterPersist(false, false, 0, kMax), D::kResave);
    EXPECT_EQ(player_exit::DecideAfterPersist(true, true, 0, kMax), D::kResave) << "还有未落地的存盘不能销毁(M4)";
    EXPECT_EQ(player_exit::DecideAfterPersist(false, false, static_cast<uint8_t>(kMax - 1), kMax), D::kResave);
    EXPECT_EQ(player_exit::DecideAfterPersist(false, false, kMax, kMax), D::kRetainExhausted);
    EXPECT_EQ(player_exit::DecideAfterPersist(true, true, kMax, kMax), D::kRetainExhausted);
}

TEST(ExitPersistDecision, RekickOnlyWhenExhaustedAndSettled)
{
    constexpr uint8_t kMax = player_exit::kMaxExitResaveRounds;
    EXPECT_TRUE(player_exit::ShouldRekickExhaustedExit(kMax, kMax, /*hasUnsettledSave=*/false));
    EXPECT_FALSE(player_exit::ShouldRekickExhaustedExit(kMax, kMax, true)) << "有在途存盘就等它落地";
    EXPECT_FALSE(player_exit::ShouldRekickExhaustedExit(0, kMax, false)) << "没到上限 = 退出分支自己的重存还在途";
    EXPECT_FALSE(player_exit::ShouldRekickExhaustedExit(static_cast<uint8_t>(kMax - 1), kMax, false));
}

TEST(ExitPersistReentry, DeposedOnlyWhenEpochJumpsByAtLeastTwo)
{
    EXPECT_FALSE(player_exit::IsDeposedOnReentry(5, 0)) << "上游未填,无从判断";
    EXPECT_FALSE(player_exit::IsDeposedOnReentry(5, 4)) << "乱序的旧路由";
    EXPECT_FALSE(player_exit::IsDeposedOnReentry(5, 5)) << "同节点重连不铸造";
    EXPECT_FALSE(player_exit::IsDeposedOnReentry(5, 6)) << "落回本节点这一次自己铸的,内存仍是真身";
    EXPECT_TRUE(player_exit::IsDeposedOnReentry(5, 7)) << "别处落点铸一次 + 回到本节点再铸一次";
    EXPECT_FALSE(player_exit::IsDeposedOnReentry(0, 1)) << "缓存 0 = 未知,无从判断";
    EXPECT_FALSE(player_exit::IsDeposedOnReentry(0, 5))
        << "缓存 0 = 未知(按构造不可达:角色登记拒掉 epoch 0 的路由),无从判断:不能拿 0 当基数判被废黜";
    EXPECT_FALSE(player_exit::IsDeposedOnReentry((std::numeric_limits<uint64_t>::max)(), 1))
        << "不新就不废黜,减法不得回绕";
}

TEST(ExitPersistPayload, ProbeFieldsAreIgnoredBusinessFieldsAreNot)
{
    PlayerAllData current;
    current.mutable_player_database_data()->set_player_id(7);
    current.mutable_player_database_data()->mutable_level_component()->set_level(10);

    PlayerAllData landed = current;
    auto* probe = landed.mutable_player_database_data()->mutable_stress_test_probe();
    probe->set_test_seq(42);
    probe->set_test_sig(std::string(16, '\x5a'));
    EXPECT_TRUE(player_exit::IsPersistedPayloadCurrent(landed, current))
        << "压测探针只打在写盘的那份上,不剔除的话 STRESS_TEST_PROBE 构建退出永不收敛";

    current.mutable_player_database_data()->mutable_level_component()->set_level(11);
    EXPECT_FALSE(player_exit::IsPersistedPayloadCurrent(landed, current)) << "业务字段不同必须判不一致";
}

// ── ECS 级回归(M15):直接驱动 PlayerLifecycleSystem::HandlePlayerAsyncSaved ──
// 宿主里没有认领过(PlayerStoreClient 未 Seed):"未落地存盘"查询如实返回 false,
// 且下面的用例都不会走到重存(存盘回 kNotSeeded)。
namespace
{
constexpr Guid kExitPlayerId = 950200001;

struct ScopedPersistedPlayerCleanup
{
    ~ScopedPersistedPlayerCleanup()
    {
        tlsEcs.Clear();
        SessionMap().clear();
    }
};

// 本宿主不加载配表,在测试创建点显式构造"加载已完成"的持久组件集合。
// 不让只读 marshal 为夹具补组件,同时避免把属性/任务加载副作用引入退出接缝测试。
void CreatePersistedPlayerComps(entt::entity player)
{
    auto& registry = tlsEcs.actorRegistry;
    registry.emplace<Transform>(player);
    registry.emplace<PlayerUint64Comp>(player);
    registry.emplace<PlayerSkillListComp>(player);
    registry.emplace<PlayerUint32Comp>(player);
    registry.emplace<BaseAttributesComp>(player);
    registry.emplace<LevelComp>(player);
    registry.emplace<PlayerAttributeComp>(player);
    registry.emplace<PlayerPetComp>(player);
    registry.emplace<PlayerProfileComp>(player);
    registry.emplace<PlayerBagsComp>(player);
    registry.emplace<MissionsContainerComp>(player);
    registry.emplace<PlayerAssetOpLedgerComp>(player);
    registry.emplace<PlayerInboxLedgerComp>(player);
    registry.emplace<PlayerItemGainBlockComp>(player); // 单玩家物品获取封禁(player-inbox-service.md §2.2)
    registry.emplace<PlayerMysteryMerchantComp>(player);
    registry.emplace<PlayerBattleResultComp>(player); // 近期战斗结果(battle-result-recovery.md)
    registry.emplace<ClientRequestLedgerComp>(player); // 客户端请求幂等键账本(client-request-idempotency.md §5.3)
    registry.emplace<PlayerItemHoldComp>(player); // 物品数量预留(battle-item-reservation.md)
    registry.emplace<PlayerMailOutboxComp>(player); // 待寄邮件(battle-overflow-mail.md)
    registry.emplace<PlayerSeasonComp>(player); // 赛季印持久状态(season-skills-and-seal-design.md)
    registry.emplace<PlayerTrialJournalComp>(player); // 五行试炼志持久状态(long-term-progression-v2.md)
    registry.emplace<PlayerCraftComp>(player); // 装备品相/技能制书与代打持久状态(equipment-quality-and-skill-crafting-v1.md)
    registry.emplace<PlayerFestivalBeastComp>(player); // 瑞兽迎春限时活动持久状态
    registry.emplace<PlayerSpiritShopComp>(player); // 官方灵石百宝阁限购状态
    registry.emplace<PlayerTravelPassComp>(player); // 游历手记持久状态
    registry.emplace<PlayerEquipLoadoutComp>(player); // 装备流派方案预设
    registry.emplace<PlayerJianghuComp>(player); // 江湖恩怨与天墉生死状
    registry.emplace<CurrencyComp>(player);
    registry.emplace<PlayerCurrencyComp>(player);
    // 顶层未知字段的载体(混版本持久字段保护 §4.2 L1),生产里由 player_database 的 Unmarshal 创建。
    registry.emplace<PlayerDatabaseCarryComp>(player);
}

// 构造一个"退出存盘在途"的玩家:当前绑定 currentSession(已写进 SessionMap、映射到本玩家)、
// 挂 UnregisterPlayer + 退出意图(sessionAtExit)。logout_initiated_ms 留 0 = 跳过租约告警。
entt::entity MakeExitingPlayer(SessionId sessionAtExit, SessionId currentSession, bool withIntent = true)
{
    tlsEcs.Clear();
    SessionMap().clear(); // 随 tlsEcs.Clear() 一起清理;此处显式强调测试的空会话前置条件。
    const auto player = tlsEcs.actorRegistry.create();
    CreatePersistedPlayerComps(player);
    tlsEcs.playerList.emplace(kExitPlayerId, player);
    tlsEcs.actorRegistry.emplace<PlayerGuidComp>(player, kExitPlayerId);
    auto& session = tlsEcs.actorRegistry.emplace<PlayerSessionSnapshotComp>(player);
    session.set_gate_session_id(currentSession);
    session.set_player_id(kExitPlayerId);
    SessionMap().insert_or_assign(currentSession, kExitPlayerId);
    tlsEcs.actorRegistry.emplace<UnregisterPlayer>(player);
    if (withIntent)
    {
        PlayerExitIntentComp intent;
        intent.sessionAtExit = sessionAtExit;
        intent.cause = ExitCause::kClientDisconnect;
        tlsEcs.actorRegistry.emplace<PlayerExitIntentComp>(player, intent);
    }
    return player;
}

// 合法的新号父快照与login种子一致；让生命周期测试到达各自的继承/会话围栏。
PlayerAllData IdentifiedPlayerLoadData(Guid playerId)
{
    PlayerAllData data;
    data.mutable_player_database_data()->set_player_id(playerId);
    return data;
}

// 与 SavePlayer 写盘时同一个形状:走同一个统一入口(拼装 + 两张子表的 player_id + 持久 schema 世代)。
bool MarshalAsSaved(entt::entity player, PlayerAllData& data)
{
    return player_persist::MarshalPlayerForPersist(player, kExitPlayerId, data);
}
} // namespace

TEST(ExitPersistEcs, ExitSessionStillMappedIsDestroyed)
{
    // Z1:退出会话仍在 SessionMap 里、映射到本玩家(HandleExitGameNode 不解绑会话),落地内容就是当前内存。
    // 修复前这里判"被取代"、摘标记后 return,实体成僵尸。
    const auto player = MakeExitingPlayer(kSessionAtExit, kSessionAtExit);
    PlayerAllData landed;
    ASSERT_TRUE(MarshalAsSaved(player, landed));

    PlayerLifecycleSystem::HandlePlayerAsyncSaved(kExitPlayerId, landed);

    EXPECT_FALSE(tlsEcs.actorRegistry.valid(player)) << "真写盘的正常断线退出必须销毁实体";
    EXPECT_EQ(tlsEcs.playerList.count(kExitPlayerId), 0u);
    EXPECT_EQ(SessionMap().count(kSessionAtExit), 0u) << "退出会话的映射随收尾一起摘掉";
}

TEST(ExitPersistEcs, LandedPayloadWithProbeStillConverges)
{
    const auto player = MakeExitingPlayer(kSessionAtExit, kSessionAtExit);
    PlayerAllData landed;
    ASSERT_TRUE(MarshalAsSaved(player, landed));
    landed.mutable_player_database_data()->mutable_stress_test_probe()->set_test_seq(1);

    PlayerLifecycleSystem::HandlePlayerAsyncSaved(kExitPlayerId, landed);

    EXPECT_FALSE(tlsEcs.actorRegistry.valid(player));
}

TEST(ExitPersistEcs, NewerSessionKeepsEntityAndClearsExitMarkers)
{
    const auto player = MakeExitingPlayer(kSessionAtExit, kNewerSession);
    PlayerAllData landed;
    ASSERT_TRUE(MarshalAsSaved(player, landed));

    PlayerLifecycleSystem::HandlePlayerAsyncSaved(kExitPlayerId, landed);

    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player)) << "被更新的会话取代:保留实体";
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<UnregisterPlayer>(player));
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerExitIntentComp>(player)) << "与 UnregisterPlayer 成对摘";
    const auto* snapshot = tlsEcs.actorRegistry.try_get<PlayerLastPersistedSnapshotComp>(player);
    ASSERT_NE(snapshot, nullptr) << "这份字节确实落了盘,快照照常更新";
    EXPECT_TRUE(snapshot->HasSnapshot());
}

namespace
{
// 数 muduo 日志里 "save outran reconnect lease" 出现的条数(帮会值班 LogQL 按这段原文计事件数,§12.6.9)。
int g_leaseOverrunWarnLines = 0;
int g_handoffPrecheckRefusedLines = 0;
int g_handoffMarkComponentRefusedLines = 0;
int g_handoffMarkRedisDisconnectedLines = 0;

void CountHandoffPrecheckLines(const char* msg, int len)
{
    const std::string_view line(msg, static_cast<std::size_t>(len));
    if (line.find("handoff precheck refused") != std::string_view::npos)
    {
        ++g_handoffPrecheckRefusedLines;
    }
    if (line.find(
            "persisted component missing before writing the handoff mark") != std::string_view::npos)
    {
        ++g_handoffMarkComponentRefusedLines;
    }
    if (line.find("zone redis not connected") != std::string_view::npos)
    {
        ++g_handoffMarkRedisDisconnectedLines;
    }
    std::fwrite(msg, 1, static_cast<std::size_t>(len), stdout);
}

void CountLeaseOverrunWarn(const char* msg, int len)
{
    if (std::string_view(msg, static_cast<std::size_t>(len)).find("save outran reconnect lease") !=
        std::string_view::npos)
    {
        ++g_leaseOverrunWarnLines;
    }
    std::fwrite(msg, 1, static_cast<std::size_t>(len), stdout);
}

void WriteLogToStdout(const char* msg, int len)
{
    std::fwrite(msg, 1, static_cast<std::size_t>(len), stdout);
}
} // namespace

TEST(ExitPersistEcs, LeaseOverrunWarnIsLoggedOncePerExit)
{
    // 复审 liveness-minor:一次退出可能落地多次,"save outran reconnect lease" 只许每次退出打一条(§12.6.9)。
    // 走"超限保留"分支:不碰 Redis、实体与意图组件都留着,同一次退出可以连续落地两次。
    const auto player = MakeExitingPlayer(kSessionAtExit, kSessionAtExit);
    tlsEcs.actorRegistry.get<UnregisterPlayer>(player).set_logout_initiated_ms(1); // 远早于租约
    tlsEcs.actorRegistry.get<PlayerExitIntentComp>(player).resaveRounds = player_exit::kMaxExitResaveRounds;
    PlayerAllData landed;
    ASSERT_TRUE(MarshalAsSaved(player, landed));
    landed.mutable_player_database_data()->mutable_level_component()->set_level(999); // 不收敛

    g_leaseOverrunWarnLines = 0;
    muduo::Logger::setOutput(CountLeaseOverrunWarn);
    PlayerLifecycleSystem::HandlePlayerAsyncSaved(kExitPlayerId, landed);
    const int afterFirst = g_leaseOverrunWarnLines;
    PlayerLifecycleSystem::HandlePlayerAsyncSaved(kExitPlayerId, landed); // 同一次退出的第二次落地
    const int afterSecond = g_leaseOverrunWarnLines;
    muduo::Logger::setOutput(WriteLogToStdout);

    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player)) << "不收敛且已到上限:保留实体";
    const auto* intent = tlsEcs.actorRegistry.try_get<PlayerExitIntentComp>(player);
    ASSERT_NE(intent, nullptr);
    EXPECT_TRUE(intent->leaseOverrunWarned);
    EXPECT_EQ(afterFirst, 1) << "第一次超租约落地打一条,原文不变";
    EXPECT_EQ(afterSecond, 1) << "同一次退出的后续落地不再打";
}

TEST(ExitPersistEcs, MissingIntentFailsClosed)
{
    const auto player = MakeExitingPlayer(kSessionAtExit, kSessionAtExit, /*withIntent=*/false);
    PlayerAllData landed;
    ASSERT_TRUE(MarshalAsSaved(player, landed));

    PlayerLifecycleSystem::HandlePlayerAsyncSaved(kExitPlayerId, landed);

    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player)) << "意图缺失不销毁(M9 fail-closed)";
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<UnregisterPlayer>(player));
}

// ── 退出入口(HandleExitGameNode)与重连取消(CancelExitOnReconnect)的接缝 ──
// 宿主里没有 Redis:只能走不写盘的路径,所以用"快照 = 当前 marshal"让 SavePlayer 走快路径(返回 false)。
namespace
{
// 一个在线(未退出)的玩家:绑定 session、写进 SessionMap。
entt::entity MakeOnlinePlayer(SessionId session)
{
    tlsEcs.Clear();
    SessionMap().clear();
    const auto player = tlsEcs.actorRegistry.create();
    CreatePersistedPlayerComps(player);
    tlsEcs.playerList.emplace(kExitPlayerId, player);
    tlsEcs.actorRegistry.emplace<PlayerGuidComp>(player, kExitPlayerId);
    auto& snapshot = tlsEcs.actorRegistry.emplace<PlayerSessionSnapshotComp>(player);
    snapshot.set_gate_session_id(session);
    snapshot.set_player_id(kExitPlayerId);
    SessionMap().insert_or_assign(session, kExitPlayerId);
    return player;
}

// 让下一次 SavePlayer 判"盘上已是同一份"(快路径,不碰 Redis)。
bool MarkPersisted(entt::entity player)
{
    PlayerAllData saved;
    if (!MarshalAsSaved(player, saved))
    {
        return false;
    }
    auto& snapshot = tlsEcs.actorRegistry.emplace_or_replace<PlayerLastPersistedSnapshotComp>(player);
    const auto* owner = tlsEcs.actorRegistry.try_get<PlayerOwnerEpochComp>(player);
    if (owner == nullptr || owner->epoch == 0)
    {
        snapshot.Replace(saved); // 旧无围栏宿主保留原兼容合同。
        return true;
    }
    // 严格宿主显式模拟原不可变Redis提交：不能用仅Replace的业务字节冒同E/q资格，更不伪SQL ACK。
    const auto identity = RoleAdmissionSystem::ConfirmedIdentity(kExitPlayerId);
    if (!identity || identity->scene_instance_id().empty()) return false;
    auto& admission = tlsEcs.actorRegistry.get_or_emplace<PlayerRoleAdmissionComp>(player,
        identity->generation(), identity->owner_revision());
    if (admission.generation != identity->generation() || admission.ownerRevision != identity->owner_revision()) return false;
    saved.set_last_save_seq(1);
    const auto source = std::make_shared<const PlayerAllData>(saved);
    const auto committed = RoleAdmissionSystem::CaptureSnapshotCommit(player, source, owner->epoch, 1);
    if (!committed) return false;
    committed(); // 与正式Redis成功hook相同，先钩子，再同一个payload的saved回调。
    snapshot.Replace(*source);
    return snapshot.committed_owner_epoch == owner->epoch && snapshot.committed_save_seq == 1;
}
} // namespace

TEST(ExitPersistEcs, StopMotionForExitZeroesKinematics)
{
    tlsEcs.Clear();
    const auto player = tlsEcs.actorRegistry.create();
    auto& velocity = tlsEcs.actorRegistry.emplace<Velocity>(player);
    velocity.set_x(3.0);
    velocity.set_y(-1.5);
    velocity.set_z(0.25);
    PlayerLifecycleSystem::StopMotionForExit(player);

    const auto& v = tlsEcs.actorRegistry.get<Velocity>(player);
    EXPECT_EQ(v.x(), 0.0);
    EXPECT_EQ(v.y(), 0.0);
    EXPECT_EQ(v.z(), 0.0);
    const auto bare = tlsEcs.actorRegistry.create();
    PlayerLifecycleSystem::StopMotionForExit(bare);
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<Velocity>(bare)) << "只改已有组件,不 emplace";
}

// ── 服务器停步(MovementSystem::HaltMotion,2026-11-12)──
// 进入 MovementSystem 不再积分位移的状态(挂机、备战与战斗冻结、交接冻结)时清速度、置速度脏位、给旁人补一条停步。
// 本宿主没有观察者,停步广播发给谁测不到(能截获消息的 aoi_delivery_test 不编 movement.cpp),这里只验状态。
#include "frame/manager/frame_time.h"
#include "generated/attribute/actorbaseattributess2c_attribute_sync.h"
#include "player/comp/afk_comp.h"
#include "player/comp/team_follow_comp.h"
#include "player/system/afk.h"
#include "proto/scene/player_state_attribute_sync.pb.h"
#include "spatial/system/movement.h"

namespace {
bool VelocityDirty(entt::entity entity)
{
    const auto* dirty = tlsEcs.actorRegistry.try_get<ActorBaseAttributesS2CDirtyMaskComp>(entity);
    return dirty != nullptr && dirty->dirtyMask.test(ActorBaseAttributesS2C::kVelocityFieldNumber);
}

// 把模拟帧号临时拨到 frame,析构时还原(帧号是线程局部的全局状态)。
class ScopedSimulationFrame
{
public:
    explicit ScopedSimulationFrame(uint32_t frame) : saved(tlsFrameTimeManager.frameTime.current_frame())
    {
        tlsFrameTimeManager.frameTime.set_current_frame(frame);
    }
    ~ScopedSimulationFrame() { tlsFrameTimeManager.frameTime.set_current_frame(saved); }
    ScopedSimulationFrame(const ScopedSimulationFrame&) = delete;
    ScopedSimulationFrame& operator=(const ScopedSimulationFrame&) = delete;

private:
    decltype(tlsFrameTimeManager.frameTime.current_frame()) saved;
};
} // namespace

TEST(MovementHaltEcs, HaltClearsVelocityOnlyWhenTheActorIsMoving)
{
    tlsEcs.Clear();
    const auto walker = tlsEcs.actorRegistry.create();
    auto& walking = tlsEcs.actorRegistry.emplace<Velocity>(walker);
    walking.set_x(1.0);
    walking.set_z(-0.5);

    MovementSystem::HaltMotion(walker);

    EXPECT_EQ(0.0, tlsEcs.actorRegistry.get<Velocity>(walker).x());
    EXPECT_EQ(0.0, tlsEcs.actorRegistry.get<Velocity>(walker).z());
    EXPECT_TRUE(VelocityDirty(walker)) << "属性同步与重连后拿到的都是 0 速度";

    const auto standing = tlsEcs.actorRegistry.create();
    tlsEcs.actorRegistry.emplace<Velocity>(standing);
    MovementSystem::HaltMotion(standing);
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<ActorBaseAttributesS2CDirtyMaskComp>(standing)) << "站着的什么都不改";

    const auto bare = tlsEcs.actorRegistry.create();
    MovementSystem::HaltMotion(bare);
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<Velocity>(bare)) << "只改已有组件,不补建";
    tlsEcs.Clear();
}

// 挂机即停步:走着的人 30 秒没有任何客户端消息被标挂机时清速度。以前速度留着,旁人按最后一条移动外推,
// 摘掉挂机后服务器也会从原地按旧速度接着积分。组队随从挂机照样被队形驱动(TeamFollowSystem 不看挂机标记),不停。
TEST(MovementHaltEcs, AfkMarkStopsAWalkingPlayerButNotADrivenFollower)
{
    tlsEcs.Clear();
    const ScopedSimulationFrame frame(100000); // 远超挂机阈值(30 秒 × 20 帧)
    const auto spawnIdleWalker = [] {
        const auto entity = tlsEcs.actorRegistry.create();
        tlsEcs.actorRegistry.emplace<Player>(entity);
        tlsEcs.actorRegistry.emplace<LastActiveFrameComp>(entity, LastActiveFrameComp{0});
        tlsEcs.actorRegistry.emplace<Velocity>(entity).set_x(2.0);
        return entity;
    };
    const auto walker = spawnIdleWalker();
    const auto follower = spawnIdleWalker();
    tlsEcs.actorRegistry.emplace<TeamFollowerComp>(follower);

    AfkSystem::Update(0.05);

    ASSERT_TRUE(tlsEcs.actorRegistry.all_of<AfkComp>(walker));
    EXPECT_EQ(0.0, tlsEcs.actorRegistry.get<Velocity>(walker).x()) << "挂机即停步";
    EXPECT_TRUE(VelocityDirty(walker));
    ASSERT_TRUE(tlsEcs.actorRegistry.all_of<AfkComp>(follower));
    EXPECT_EQ(2.0, tlsEcs.actorRegistry.get<Velocity>(follower).x()) << "随从仍由队形驱动,不在这里停";
    tlsEcs.Clear();
}

TEST(ExitPersistEcs, FirstExitOnFastPathFinishesInline)
{
    const auto player = MakeOnlinePlayer(kSessionAtExit);
    ASSERT_TRUE(MarkPersisted(player));

    PlayerLifecycleSystem::HandleExitGameNode(player, ExitCause::kClientDisconnect);

    EXPECT_FALSE(tlsEcs.actorRegistry.valid(player)) << "盘上已是当前内存、没有未落地存盘:同步收尾";
    EXPECT_EQ(tlsEcs.playerList.count(kExitPlayerId), 0u);
    EXPECT_EQ(SessionMap().count(kSessionAtExit), 0u);
}

TEST(ExitPersistEcs, ReexitMergesCauseWithoutFinishing)
{
    const auto player = MakeExitingPlayer(kSessionAtExit, kSessionAtExit);
    ASSERT_TRUE(MarkPersisted(player));

    PlayerLifecycleSystem::HandleExitGameNode(player, ExitCause::kIdentityConflict);

    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player)) << "轮次没到上限 = 退出存盘仍在途,再来一次退出不插手";
    const auto& intent = tlsEcs.actorRegistry.get<PlayerExitIntentComp>(player);
    EXPECT_EQ(intent.cause, ExitCause::kClientDisconnect) << "原因保持第一次的";
    EXPECT_TRUE(intent.releaseMarkSuppressed);
    EXPECT_EQ(intent.sessionAtExit, kSessionAtExit) << "不重挂,不改退出那一刻的会话";
}

TEST(ExitPersistEcs, ReexitAfterExhaustedRekicksAndConverges)
{
    const auto player = MakeExitingPlayer(kSessionAtExit, kSessionAtExit);
    tlsEcs.actorRegistry.get<PlayerExitIntentComp>(player).resaveRounds = player_exit::kMaxExitResaveRounds;
    ASSERT_TRUE(MarkPersisted(player));

    PlayerLifecycleSystem::HandleExitGameNode(player, ExitCause::kNodeShutdown);

    EXPECT_FALSE(tlsEcs.actorRegistry.valid(player))
        << "超限保留的实体再收到退出请求:补发的存盘判盘上已是同一份、且没有未落地存盘 → 收尾(停机时的最后出口)";
    EXPECT_EQ(SessionMap().count(kSessionAtExit), 0u);
}

// 永久拒存不能收敛:按负责人决定不存盘丢弃,不让重连复用无法再保存的实体。
TEST(ExitPersistEcs, RejectedExitIsDiscardedNotReused)
{
    ScopedPersistedPlayerCleanup cleanup;
    const auto player = MakeOnlinePlayer(kSessionAtExit);
    ASSERT_TRUE(MarkPersisted(player));
    const auto before = exit_release_stats::Read();
    const auto marksBefore = PlayerLifecycleSystem::ExitReleaseMarksInFlight();
    tlsEcs.actorRegistry.remove<PlayerAssetOpLedgerComp>(player);

    PlayerLifecycleSystem::HandleExitGameNode(player, ExitCause::kClientDisconnect);

    EXPECT_FALSE(tlsEcs.actorRegistry.valid(player));
    EXPECT_EQ(tlsEcs.GetPlayer(kExitPlayerId), entt::entity{entt::null});
    EXPECT_EQ(SessionMap().count(kSessionAtExit), 0u);
    EXPECT_EQ(exit_release_stats::Read().decisions, before.decisions) << "不进入 A1′ 释放标记判定";
    EXPECT_EQ(PlayerLifecycleSystem::ExitReleaseMarksInFlight(), marksBefore);
}

TEST(ExitPersistEcs, MissingPersistedComponentDiscardsWithoutReleaseMark)
{
    ScopedPersistedPlayerCleanup cleanup;
    const auto player = MakeOnlinePlayer(kSessionAtExit);
    ASSERT_TRUE(MarkPersisted(player));
    const auto before = exit_release_stats::Read();
    tlsEcs.actorRegistry.remove<PlayerAssetOpLedgerComp>(player);

    PlayerLifecycleSystem::HandleExitGameNode(player, ExitCause::kClientDisconnect);

    EXPECT_FALSE(tlsEcs.actorRegistry.valid(player));
    EXPECT_EQ(tlsEcs.GetPlayer(kExitPlayerId), entt::entity{entt::null});
    EXPECT_EQ(SessionMap().count(kSessionAtExit), 0u);
    EXPECT_EQ(exit_release_stats::Read().decisions, before.decisions);
}

TEST(ExitPersistEcs, ExhaustedRekickWithMissingComponentDiscardsWithoutReleaseMark)
{
    ScopedPersistedPlayerCleanup cleanup;
    const auto player = MakeExitingPlayer(kSessionAtExit, kSessionAtExit);
    ASSERT_TRUE(MarkPersisted(player));
    const auto before = exit_release_stats::Read();
    tlsEcs.actorRegistry.get<PlayerExitIntentComp>(player).resaveRounds = player_exit::kMaxExitResaveRounds;
    tlsEcs.actorRegistry.remove<PlayerCurrencyComp>(player);

    PlayerLifecycleSystem::HandleExitGameNode(player, ExitCause::kIdentityConflict);

    EXPECT_FALSE(tlsEcs.actorRegistry.valid(player));
    EXPECT_EQ(tlsEcs.GetPlayer(kExitPlayerId), entt::entity{entt::null});
    EXPECT_EQ(SessionMap().count(kSessionAtExit), 0u);
    EXPECT_EQ(exit_release_stats::Read().decisions, before.decisions);
}

TEST(ExitPersistEcs, LandedCallbackWithMissingComponentDiscardsWithoutReleaseMark)
{
    ScopedPersistedPlayerCleanup cleanup;
    const auto player = MakeExitingPlayer(kSessionAtExit, kSessionAtExit);
    PlayerAllData landed;
    ASSERT_TRUE(MarshalAsSaved(player, landed));
    const auto before = exit_release_stats::Read();
    tlsEcs.actorRegistry.remove<PlayerMysteryMerchantComp>(player);

    PlayerLifecycleSystem::HandlePlayerAsyncSaved(kExitPlayerId, landed);

    EXPECT_FALSE(tlsEcs.actorRegistry.valid(player));
    EXPECT_EQ(tlsEcs.GetPlayer(kExitPlayerId), entt::entity{entt::null});
    EXPECT_EQ(SessionMap().count(kSessionAtExit), 0u);
    EXPECT_EQ(exit_release_stats::Read().decisions, before.decisions);
}

TEST(ExitPersistEcs, StaleEpochResaveRejectedDiscardsWithoutReleaseMark)
{
    ScopedPersistedPlayerCleanup cleanup;
    const auto player = MakeExitingPlayer(kSessionAtExit, kSessionAtExit);
    ASSERT_TRUE(MarkPersisted(player));
    const auto before = exit_release_stats::Read();
    tlsEcs.actorRegistry.emplace<PlayerOwnerEpochComp>(player).epoch = 7;
    tlsEcs.actorRegistry.remove<PlayerAssetOpLedgerComp>(player);

    PlayerLifecycleSystem::HandlePlayerSaveRejected(kExitPlayerId, "player-save-test", "6");

    EXPECT_FALSE(tlsEcs.actorRegistry.valid(player));
    EXPECT_EQ(tlsEcs.GetPlayer(kExitPlayerId), entt::entity{entt::null});
    EXPECT_EQ(SessionMap().count(kSessionAtExit), 0u);
    EXPECT_EQ(exit_release_stats::Read().decisions, before.decisions);
}

TEST(ExitPersistEcs, IssuedHandoffWithMissingPersistedComponentDiscardsWithoutReleaseMark)
{
    ScopedPersistedPlayerCleanup cleanup;
    const auto player = MakeOnlinePlayer(kSessionAtExit);
    ASSERT_TRUE(MarkPersisted(player));
    const auto before = exit_release_stats::Read();
    const auto travelBefore = travel_handoff_stats::Read();
    auto& travel = tlsEcs.actorRegistry.emplace<PlayerTravelHandoffComp>(player);
    travel.requestedAtMs = 123;
    travel.targetZoneId = 8;
    tlsEcs.actorRegistry.emplace<PlayerFrozenComp>(player);
    tlsEcs.actorRegistry.remove<PlayerAssetOpLedgerComp>(player);

    PlayerLifecycleSystem::HandleExitGameNode(player, ExitCause::kClientDisconnect);

    EXPECT_FALSE(tlsEcs.actorRegistry.valid(player));
    EXPECT_EQ(tlsEcs.GetPlayer(kExitPlayerId), entt::entity{entt::null});
    EXPECT_EQ(SessionMap().count(kSessionAtExit), 0u);
    EXPECT_EQ(exit_release_stats::Read().decisions, before.decisions);
    EXPECT_EQ(travel_handoff_stats::Read().exitWins, travelBefore.exitWins)
        << "不走退出优先撤标记或改派链";
}

TEST(ExitPersistEcs, StaleEpochRejectOnOnlinePlayerKeepsEntity)
{
    ScopedPersistedPlayerCleanup cleanup;
    const auto player = MakeOnlinePlayer(kSessionAtExit);
    ASSERT_TRUE(MarkPersisted(player));
    tlsEcs.actorRegistry.emplace<PlayerOwnerEpochComp>(player).epoch = 7;
    tlsEcs.actorRegistry.remove<PlayerAssetOpLedgerComp>(player);

    PlayerLifecycleSystem::HandlePlayerSaveRejected(kExitPlayerId, "player-save-test", "6");

    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player));
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<UnregisterPlayer>(player));
    EXPECT_EQ(tlsEcs.GetPlayer(kExitPlayerId), player);
    EXPECT_EQ(SessionMap().count(kSessionAtExit), 1u);
}

// ── 断线保留(docs/design/player-connection-lost-hold.md;常量与判定见 connection_lost_hold.h)──────────────────
// 纯判定 + ECS 级接缝。宿主里没有 EventLoop:关键进度存盘与到期扫描定时器都不挂(RequestKeyProgressSave /
// EnsureConnectionLostHoldTimer 没有 loop 时直接返回),到期由用例直接调 ExpireConnectionLostHolds 并注入时间。
// 会走到真实退出的用例先 MarkPersisted,让退出存盘走快路径(宿主里没有 Redis,真写盘会解引用空指针)。
// 已在目标场景的再入场(同一次登录的重复路由幂等、新会话接回只重发入场画面)要场景 + 邻居 AOI 夹具,
// 用例 ConnectionLostHoldReentry.* 放在 SceneEntryPermissionTest 之后。

namespace clh = connection_lost_hold;

TEST(ConnectionLostHold, WindowEndsBeforeLoginLeaseWithMargin)
{
    static_assert(clh::kHoldWindow + clh::kSweepInterval + clh::kReleaseMargin <= clh::kLoginReconnectLease,
                  "保留必须在 login 断线租约到期之前结束");
    EXPECT_FALSE(clh::IsExpired(clh::kHoldWindow - std::chrono::milliseconds(1)));
    EXPECT_TRUE(clh::IsExpired(clh::kHoldWindow)) << "恰好等于窗口即到期";
    EXPECT_TRUE(clh::IsExpired(clh::kHoldWindow + std::chrono::seconds(1)));
    EXPECT_FALSE(clh::IsExpired(clh::Clock::duration::zero()));
}

TEST(ConnectionLostHold, DecideHoldsOnlyAPlainOnlinePlayer)
{
    clh::Facts online;
    online.sessionBound = true;
    EXPECT_EQ(clh::Decide(online), clh::Decision::kHold);
    EXPECT_EQ(clh::ExitNowReasonOf(online), clh::ExitNowReason::kNone);

    auto exiting = online;
    exiting.exiting = true;
    EXPECT_EQ(clh::Decide(exiting), clh::Decision::kExitNow);
    EXPECT_EQ(clh::ExitNowReasonOf(exiting), clh::ExitNowReason::kAlreadyExiting);

    auto handoff = online;
    handoff.handoffInFlight = true;
    EXPECT_EQ(clh::Decide(handoff), clh::Decision::kExitNow);
    EXPECT_EQ(clh::ExitNowReasonOf(handoff), clh::ExitNowReason::kHandoffInFlight);

    auto evacuating = online;
    evacuating.nodeEvacuating = true;
    EXPECT_EQ(clh::Decide(evacuating), clh::Decision::kExitNow);
    EXPECT_EQ(clh::ExitNowReasonOf(evacuating), clh::ExitNowReason::kNodeEvacuating);

    auto sessionless = online;
    sessionless.sessionBound = false;
    EXPECT_EQ(clh::Decide(sessionless), clh::Decision::kExitNow);
    EXPECT_EQ(clh::ExitNowReasonOf(sessionless), clh::ExitNowReason::kNoBoundSession);
}

TEST(ConnectionLostHold, RepeatedNoticeKeepsHoldingAlthoughTheSessionWasDropped)
{
    clh::Facts held;
    held.alreadyHeld = true;
    held.sessionBound = false; // 进入保留时会话已摘掉
    EXPECT_EQ(clh::Decide(held), clh::Decision::kKeepHolding) << "不能因为会话已摘掉就当成没有会话退出";
    held.exiting = true;
    EXPECT_EQ(clh::Decide(held), clh::Decision::kExitNow) << "已在退出中优先:交给退出流程合并原因";
}

TEST(ConnectionLostHold, OnlyANewBoundSessionResumes)
{
    // 两边都不带登录代次(0):只按会话号判。
    EXPECT_TRUE(clh::IsResumedBy(kNewerSession, 0, kSessionAtExit, 0));
    EXPECT_FALSE(clh::IsResumedBy(kSessionAtExit, 0, kSessionAtExit, 0)) << "断开的那条会话不算接回";
    EXPECT_FALSE(clh::IsResumedBy(0, 0, kSessionAtExit, 0)) << "没有会话的进场不算接回";
    EXPECT_FALSE(clh::IsResumedBy(kInvalidSessionId, 0, kSessionAtExit, 0));
}

// gate 以同一 node_id 重启后会话序号从头发:同号的进场要按登录代次分辨是不是新的一次登录。
TEST(ConnectionLostHold, SameSessionNumberResumesOnlyWithNewerLogin)
{
    constexpr uint64_t kLost = 1760400000100; // 断开的那次登录的代次(毫秒时间量级,只比大小)
    EXPECT_TRUE(clh::IsResumedBy(kSessionAtExit, kLost + 1, kSessionAtExit, kLost)) << "同号的新登录(代次更大)算接回";
    EXPECT_FALSE(clh::IsResumedBy(kSessionAtExit, kLost, kSessionAtExit, kLost)) << "断开的那次登录迟到的进场不算";
    EXPECT_FALSE(clh::IsResumedBy(kSessionAtExit, kLost - 1, kSessionAtExit, kLost));
    EXPECT_FALSE(clh::IsResumedBy(kSessionAtExit, 0, kSessionAtExit, kLost)) << "请求没带代次,比不出新旧,同号不算";
    EXPECT_TRUE(clh::IsResumedBy(kSessionAtExit, kLost, kSessionAtExit, 0)) << "断开时没有登录代次:带代次的同号进场是更新的登录";
    EXPECT_TRUE(clh::IsResumedBy(kNewerSession, 0, kSessionAtExit, kLost)) << "换了号一律算接回,不看代次";
    EXPECT_FALSE(clh::IsResumedBy(kInvalidSessionId, kLost + 1, kSessionAtExit, kLost)) << "没有会话的进场不算接回";
    EXPECT_FALSE(clh::IsResumedBy(0, kLost + 1, 0, kLost)) << "会话 0 不是会话";
}

TEST(ConnectionLostHold, NamesMatchEnums)
{
    EXPECT_STREQ(clh::DecisionName(clh::Decision::kHold), "hold");
    EXPECT_STREQ(clh::DecisionName(clh::Decision::kKeepHolding), "keep_holding");
    EXPECT_STREQ(clh::DecisionName(clh::Decision::kExitNow), "exit_now");
    EXPECT_STREQ(clh::ExitNowReasonName(clh::ExitNowReason::kNone), "none");
    EXPECT_STREQ(clh::ExitNowReasonName(clh::ExitNowReason::kNoBoundSession), "no_bound_session");
    EXPECT_STREQ(clh::ExitNowReasonName(static_cast<clh::ExitNowReason>(200)), "?");
}

TEST(ConnectionLostHoldEcs, DisconnectHoldsInPlaceAndDropsTheDeadSession)
{
    ScopedPersistedPlayerCleanup cleanup;
    const auto player = MakeOnlinePlayer(kSessionAtExit);
    tlsEcs.actorRegistry.emplace<Velocity>(player).set_x(2.0);
    const auto before = clh::Clock::now();

    PlayerLifecycleSystem::HandleClientConnectionLost(player);

    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player)) << "不退出、不销毁";
    EXPECT_EQ(tlsEcs.GetPlayer(kExitPlayerId), player);
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<UnregisterPlayer>(player));
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerExitIntentComp>(player));
    const auto* held = tlsEcs.actorRegistry.try_get<PlayerConnectionLostComp>(player);
    ASSERT_NE(held, nullptr);
    EXPECT_EQ(held->sessionId, kSessionAtExit) << "记下断开的那条会话";
    EXPECT_TRUE(held->lostAt >= before);
    EXPECT_EQ(tlsEcs.actorRegistry.get<PlayerSessionSnapshotComp>(player).gate_session_id(), kInvalidSessionId)
        << "此刻起实体没有活会话:交接、跟随、改派都按断线处理";
    EXPECT_EQ(SessionMap().count(kSessionAtExit), 0u);
    EXPECT_EQ(tlsEcs.actorRegistry.get<Velocity>(player).x(), 0.0) << "停在原地";
}

TEST(ConnectionLostHoldEcs, RepeatedNoticeDoesNotRestartTheWindow)
{
    ScopedPersistedPlayerCleanup cleanup;
    const auto player = MakeOnlinePlayer(kSessionAtExit);
    PlayerLifecycleSystem::HandleClientConnectionLost(player);
    const auto pinned = clh::Clock::now() - std::chrono::seconds(5);
    tlsEcs.actorRegistry.get<PlayerConnectionLostComp>(player).lostAt = pinned;

    PlayerLifecycleSystem::HandleClientConnectionLost(player);

    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player));
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<UnregisterPlayer>(player)) << "重复通知不退出";
    ASSERT_TRUE(tlsEcs.actorRegistry.any_of<PlayerConnectionLostComp>(player));
    EXPECT_TRUE(tlsEcs.actorRegistry.get<PlayerConnectionLostComp>(player).lostAt == pinned) << "窗口不延长";
}

TEST(ConnectionLostHoldEcs, OnlyANewSessionResumesTheHold)
{
    ScopedPersistedPlayerCleanup cleanup;
    const auto player = MakeOnlinePlayer(kSessionAtExit);
    PlayerLifecycleSystem::HandleClientConnectionLost(player);
    ASSERT_TRUE(tlsEcs.actorRegistry.any_of<PlayerConnectionLostComp>(player));

    // MakeOnlinePlayer 不挂登录身份,断开时记下的代次是 0;这里的进场也都不带代次,只按会话号判。
    PlayerLifecycleSystem::ResumeConnectionLostHold(player, kSessionAtExit, /*incomingLoginGeneration=*/0);
    EXPECT_TRUE(tlsEcs.actorRegistry.any_of<PlayerConnectionLostComp>(player)) << "断开的那条会话不算接回";
    PlayerLifecycleSystem::ResumeConnectionLostHold(player, kInvalidSessionId, /*incomingLoginGeneration=*/0);
    EXPECT_TRUE(tlsEcs.actorRegistry.any_of<PlayerConnectionLostComp>(player)) << "没有会话的进场不算接回";

    PlayerLifecycleSystem::ResumeConnectionLostHold(player, kNewerSession, /*incomingLoginGeneration=*/0);
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerConnectionLostComp>(player));

    PlayerLifecycleSystem::ExpireConnectionLostHolds(clh::Clock::now() + clh::kHoldWindow);
    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player)) << "接回之后不再到期退出";
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<UnregisterPlayer>(player));
}

TEST(ConnectionLostHoldEcs, HoldNotYetDueIsLeftAlone)
{
    ScopedPersistedPlayerCleanup cleanup;
    const auto player = MakeOnlinePlayer(kSessionAtExit);
    PlayerLifecycleSystem::HandleClientConnectionLost(player);
    const auto lostAt = tlsEcs.actorRegistry.get<PlayerConnectionLostComp>(player).lostAt;

    PlayerLifecycleSystem::ExpireConnectionLostHolds(lostAt + clh::kHoldWindow - std::chrono::milliseconds(1));

    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player));
    EXPECT_TRUE(tlsEcs.actorRegistry.any_of<PlayerConnectionLostComp>(player));
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<UnregisterPlayer>(player));
}

TEST(ConnectionLostHoldEcs, ExpiredHoldExitsAsClientDisconnect)
{
    ScopedPersistedPlayerCleanup cleanup;
    const auto player = MakeOnlinePlayer(kSessionAtExit);
    PlayerLifecycleSystem::HandleClientConnectionLost(player);
    ASSERT_TRUE(MarkPersisted(player));
    const auto lostAt = tlsEcs.actorRegistry.get<PlayerConnectionLostComp>(player).lostAt;

    PlayerLifecycleSystem::ExpireConnectionLostHolds(lostAt + clh::kHoldWindow);

    EXPECT_FALSE(tlsEcs.actorRegistry.valid(player)) << "到期按客户端断线退出;盘上已是当前内存,同步收尾";
    EXPECT_EQ(tlsEcs.GetPlayer(kExitPlayerId), entt::entity{entt::null});
}

TEST(ConnectionLostHoldEcs, OtherExitSupersedesTheHold)
{
    ScopedPersistedPlayerCleanup cleanup;
    const auto player = MakeOnlinePlayer(kSessionAtExit);
    PlayerLifecycleSystem::HandleClientConnectionLost(player);
    ASSERT_TRUE(MarkPersisted(player));

    PlayerLifecycleSystem::HandleExitGameNode(player, ExitCause::kSceneDrain);

    EXPECT_FALSE(tlsEcs.actorRegistry.valid(player)) << "排空的退出取代保留,照常收尾";
    EXPECT_EQ(tlsEcs.GetPlayer(kExitPlayerId), entt::entity{entt::null});
}

TEST(ConnectionLostHoldEcs, ExitingPlayerIsNotHeld)
{
    ScopedPersistedPlayerCleanup cleanup;
    const auto player = MakeExitingPlayer(kSessionAtExit, kSessionAtExit);
    tlsEcs.actorRegistry.get<PlayerExitIntentComp>(player).cause = ExitCause::kSceneDrain;
    ASSERT_TRUE(MarkPersisted(player));

    PlayerLifecycleSystem::HandleClientConnectionLost(player);

    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player)) << "已在退出中:只合并原因,退出存盘仍在途";
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerConnectionLostComp>(player));
    const auto& intent = tlsEcs.actorRegistry.get<PlayerExitIntentComp>(player);
    EXPECT_EQ(intent.cause, ExitCause::kSceneDrain) << "原因保持第一次的";
    EXPECT_TRUE(intent.clientDisconnected) << "会话已死:改派票据作废";
}

// ── 挂机月卡离线托管(docs/design/player-connection-lost-hold.md §4.1):开通挂机的玩家离线后角色常驻、照常跟随 ──
// 本段在全局作用域(上面的 ConnectionLostHold* 同样不在匿名命名空间里),头文件就近包含,与本文件其它段的写法一致。
#include "engine/core/metrics/prometheus_text.h" // 断线保留与离线托管计数的 /metrics 导出
#include "player/system/afk_hosting.h"
#include "player/system/team_follow_system.h"
#include "proto/common/component/team_comp.pb.h"
#include "time/system/time.h"

TEST(ConnectionLostHoldAfkPass, ParseAcceptsOnlyAPassWithTimeLeft)
{
    constexpr uint64_t kNow = 1'800'000'000;
    const auto lead = static_cast<uint64_t>(clh::kHostingExitLead.count());
    uint64_t expires = 7;
    EXPECT_EQ(clh::ParseAfkPass(false, {}, kNow, expires), clh::AfkPass::kInactive) << "键不存在";
    EXPECT_EQ(expires, 0u);
    EXPECT_EQ(clh::ParseAfkPass(true, "1800003600", kNow, expires), clh::AfkPass::kActive);
    EXPECT_EQ(expires, 1'800'003'600u);
    EXPECT_EQ(clh::ParseAfkPass(true, std::to_string(kNow + lead), kNow, expires), clh::AfkPass::kInactive)
        << "剩下不到提前退出的余量:马上就该退了,不开始托管";
    EXPECT_EQ(clh::ParseAfkPass(true, std::to_string(kNow + lead + 1), kNow, expires), clh::AfkPass::kActive);
    EXPECT_EQ(clh::ParseAfkPass(true, "1700000000", kNow, expires), clh::AfkPass::kInactive) << "已到期";
    for (const char* bad : {"", "abc", "-5", "12x", " 1800003600"})
    {
        EXPECT_EQ(clh::ParseAfkPass(true, bad, kNow, expires), clh::AfkPass::kInactive) << "值坏了按没有月卡:" << bad;
        EXPECT_EQ(expires, 0u);
    }
}

TEST(ConnectionLostHoldAfkPass, ActivePassKeepsTheHoldPastTheWindow)
{
    constexpr uint64_t kNow = 1'800'000'000;
    const auto lead = static_cast<uint64_t>(clh::kHostingExitLead.count());
    const auto grace = static_cast<uint64_t>(clh::kHostingUnconfirmedGrace.count());
    const auto longHeld = std::chrono::hours(6);
    EXPECT_EQ(clh::JudgeHold(longHeld, clh::AfkPass::kActive, kNow + 3600, kNow, false), clh::HoldVerdict::kKeep)
        << "托管中:窗口早过了也不退出";
    EXPECT_EQ(clh::JudgeHold(longHeld, clh::AfkPass::kActive, kNow + lead, kNow, false), clh::HoldVerdict::kProbe)
        << "快到期:先查是不是续了";
    EXPECT_EQ(clh::JudgeHold(longHeld, clh::AfkPass::kActive, kNow + lead, kNow, true), clh::HoldVerdict::kKeep)
        << "已有查询在途就等它";
    EXPECT_EQ(clh::JudgeHold(longHeld, clh::AfkPass::kActive, kNow - grace + 1, kNow, false), clh::HoldVerdict::kProbe)
        << "到期后查不出来:宽限之内继续托管、继续查";
    EXPECT_EQ(clh::JudgeHold(longHeld, clh::AfkPass::kActive, kNow - grace, kNow, false), clh::HoldVerdict::kExit)
        << "宽限过了仍确认不了续费:按到期退出";
}

TEST(ConnectionLostHoldAfkPass, WithoutAConfirmedPassTheNormalWindowApplies)
{
    constexpr uint64_t kNow = 1'800'000'000;
    const auto early = std::chrono::seconds(3);
    EXPECT_EQ(clh::JudgeHold(early, clh::AfkPass::kUnknown, 0, kNow, false), clh::HoldVerdict::kProbe) << "还不知道:窗口内再查";
    EXPECT_EQ(clh::JudgeHold(early, clh::AfkPass::kUnknown, 0, kNow, true), clh::HoldVerdict::kKeep);
    EXPECT_EQ(clh::JudgeHold(early, clh::AfkPass::kInactive, 0, kNow, false), clh::HoldVerdict::kKeep);
    EXPECT_EQ(clh::JudgeHold(clh::kHoldWindow, clh::AfkPass::kUnknown, 0, kNow, false), clh::HoldVerdict::kExit)
        << "窗口到了仍查不出来:照原来退出,不丢数据";
    EXPECT_EQ(clh::JudgeHold(clh::kHoldWindow, clh::AfkPass::kInactive, 0, kNow, false), clh::HoldVerdict::kExit);
}

TEST(ConnectionLostHoldAfkPassEcs, ConfirmedPassHostsTheCharacterPastTheWindow)
{
    ScopedPersistedPlayerCleanup cleanup;
    const auto player = MakeOnlinePlayer(kSessionAtExit);
    PlayerLifecycleSystem::HandleClientConnectionLost(player);
    const auto lostAt = tlsEcs.actorRegistry.get<PlayerConnectionLostComp>(player).lostAt;
    const uint64_t now = TimeSystem::NowSecondsUTC();

    AfkHostingSystem::ApplyProbeResult(kExitPlayerId, lostAt, /*failed=*/false, /*found=*/true, std::to_string(now + 3600), now);
    const auto& held = tlsEcs.actorRegistry.get<PlayerConnectionLostComp>(player);
    EXPECT_EQ(held.afkPass, clh::AfkPass::kActive);
    EXPECT_EQ(held.afkPassExpiresAtSec, now + 3600);
    EXPECT_TRUE(held.hostingStarted);

    PlayerLifecycleSystem::ExpireConnectionLostHolds(lostAt + std::chrono::minutes(10));
    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player)) << "开通挂机:过了 25 秒也不退出";
    EXPECT_TRUE(tlsEcs.actorRegistry.any_of<PlayerConnectionLostComp>(player));
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<UnregisterPlayer>(player));
}

TEST(ConnectionLostHoldAfkPassEcs, HostingEndsWhenThePassIsNoLongerThere)
{
    ScopedPersistedPlayerCleanup cleanup;
    const auto player = MakeOnlinePlayer(kSessionAtExit);
    PlayerLifecycleSystem::HandleClientConnectionLost(player);
    ASSERT_TRUE(MarkPersisted(player));
    const auto lostAt = tlsEcs.actorRegistry.get<PlayerConnectionLostComp>(player).lostAt;
    const uint64_t now = TimeSystem::NowSecondsUTC();
    AfkHostingSystem::ApplyProbeResult(kExitPlayerId, lostAt, false, true, std::to_string(now + 3600), now);

    // 托管中再查一次,键已经没了(到期被清、退款):下一次扫描按客户端断线退出,与原来同一条收尾。
    AfkHostingSystem::ApplyProbeResult(kExitPlayerId, lostAt, false, /*found=*/false, {}, now);
    PlayerLifecycleSystem::ExpireConnectionLostHolds(lostAt + std::chrono::minutes(10));
    EXPECT_FALSE(tlsEcs.actorRegistry.valid(player)) << "托管结束:存盘、写断线释放标记、销毁";
    EXPECT_EQ(tlsEcs.GetPlayer(kExitPlayerId), entt::entity{entt::null});
}

TEST(ConnectionLostHoldAfkPassEcs, LateFailedOrForeignResultsChangeNothing)
{
    ScopedPersistedPlayerCleanup cleanup;
    const auto player = MakeOnlinePlayer(kSessionAtExit);
    PlayerLifecycleSystem::HandleClientConnectionLost(player);
    const auto lostAt = tlsEcs.actorRegistry.get<PlayerConnectionLostComp>(player).lostAt;
    const uint64_t now = TimeSystem::NowSecondsUTC();
    const auto pass = std::to_string(now + 3600);

    AfkHostingSystem::ApplyProbeResult(kExitPlayerId, lostAt - std::chrono::seconds(1), false, true, pass, now);
    EXPECT_EQ(tlsEcs.actorRegistry.get<PlayerConnectionLostComp>(player).afkPass, clh::AfkPass::kUnknown)
        << "另一次保留的迟到结果不算数";
    AfkHostingSystem::ApplyProbeResult(kExitPlayerId, lostAt, /*failed=*/true, false, {}, now);
    EXPECT_EQ(tlsEcs.actorRegistry.get<PlayerConnectionLostComp>(player).afkPass, clh::AfkPass::kUnknown)
        << "查询失败:状态不变,窗口照常计";

    PlayerLifecycleSystem::ResumeConnectionLostHold(player, kNewerSession, /*incomingLoginGeneration=*/0);
    ASSERT_FALSE(tlsEcs.actorRegistry.any_of<PlayerConnectionLostComp>(player));
    AfkHostingSystem::ApplyProbeResult(kExitPlayerId, lostAt, false, true, pass, now);
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerConnectionLostComp>(player)) << "接回之后到的结果直接丢弃";
}

// 断线保留与离线托管的本线程计数经 /metrics 导出(2026-11-27 起;WritePlayerExitMetrics / AfkHostingSystem::WriteMetrics),
// 与日志里的 held_total / hosted_total 是同一份:进入保留计 held,确认月卡、开始托管计 hosted。月卡投影没失败过也以 0 导出。
TEST(ConnectionLostHoldAfkPassEcs, HoldAndHostingCountersAreExportedAsMetrics)
{
    const auto sample = [](const std::string& series) -> uint64_t
    {
        prometheus_text::Writer writer;
        WritePlayerExitMetrics(writer);
        AfkHostingSystem::WriteMetrics(writer);
        EXPECT_EQ(writer.DroppedSamples(), 0u);
        // 样本行在行首;# HELP 行里也出现无标签的族名,按 "\n族名 " 找才不会落到 HELP 上。
        const std::string& text = writer.Text();
        const auto at = text.find("\n" + series + " ");
        return at == std::string::npos ? UINT64_MAX : std::stoull(text.substr(at + series.size() + 2));
    };
    const std::string held = "scene_connection_lost_hold_events_total{event=\"held\"}";
    const std::string hosted = "scene_afk_hosting_events_total{event=\"hosted\"}";
    const uint64_t heldBefore = sample(held);
    const uint64_t hostedBefore = sample(hosted);
    ASSERT_NE(heldBefore, UINT64_MAX);
    ASSERT_NE(hostedBefore, UINT64_MAX);
    EXPECT_EQ(sample("scene_afk_pass_projection_failures_total"), AfkPassSystem::ProjectionFailures());

    ScopedPersistedPlayerCleanup cleanup;
    const auto player = MakeOnlinePlayer(kSessionAtExit);
    PlayerLifecycleSystem::HandleClientConnectionLost(player);
    const auto lostAt = tlsEcs.actorRegistry.get<PlayerConnectionLostComp>(player).lostAt;
    const uint64_t now = TimeSystem::NowSecondsUTC();
    AfkHostingSystem::ApplyProbeResult(kExitPlayerId, lostAt, /*failed=*/false, /*found=*/true, std::to_string(now + 3600), now);

    EXPECT_EQ(sample(held), heldBefore + 1);
    EXPECT_EQ(sample(hosted), hostedBefore + 1);
}

// 2026-11-19 起 Probe 不读 Redis,读本实体存档里的到期时刻(docs/design/afk-monthly-card.md §5.3),
// 但判定排到本轮之后执行:断线处理(以及托管落点入场的 EnterScene 中途)不当场开启跟随,时序与原来等 Redis 回包相同。
TEST(ConnectionLostHoldAfkPassEcs, ProbeReadsThePassFromTheCharactersOwnSaveData)
{
    muduo::net::EventLoop loop; // 先于 cleanup 构造、后析构:实体上的定时器在 loop 还在时清掉
    ScopedPersistedPlayerCleanup cleanup;
    const auto player = MakeOnlinePlayer(kSessionAtExit);
    const uint64_t now = TimeSystem::NowSecondsUTC();
    tlsEcs.actorRegistry.get<PlayerUint64Comp>(player).set_afk_pass_expires_at(now + 3600);
    // 先写月卡再标"已落盘":断线时请求的关键进度存盘在 loop 里到点,走快路径,不碰 Redis 与存档库。
    ASSERT_TRUE(MarkPersisted(player));

    PlayerLifecycleSystem::HandleClientConnectionLost(player);
    {
        const auto& held = tlsEcs.actorRegistry.get<PlayerConnectionLostComp>(player);
        EXPECT_EQ(held.afkPass, clh::AfkPass::kUnknown) << "判定排在本轮之后,断线处理当中还没判";
        EXPECT_TRUE(held.afkProbeInFlight);
        EXPECT_FALSE(held.hostingStarted);
    }

    loop.runAfter(0.05, [&loop] { loop.quit(); });
    loop.loop();

    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player));
    const auto& held = tlsEcs.actorRegistry.get<PlayerConnectionLostComp>(player);
    EXPECT_EQ(held.afkPass, clh::AfkPass::kActive) << "月卡来自角色自己的存档字段,不是 Redis";
    EXPECT_EQ(held.afkPassExpiresAtSec, now + 3600);
    EXPECT_FALSE(held.afkProbeInFlight);
    EXPECT_TRUE(held.hostingStarted);
}

// 没开通(到期时刻 0)的角色:查询有了结论(不能托管),普通 25 秒窗口照常计,不再每次扫描重查。
TEST(ConnectionLostHoldAfkPassEcs, ProbeWithoutAPassSettlesOnTheNormalWindow)
{
    muduo::net::EventLoop loop;
    ScopedPersistedPlayerCleanup cleanup;
    const auto player = MakeOnlinePlayer(kSessionAtExit);
    ASSERT_TRUE(MarkPersisted(player));

    PlayerLifecycleSystem::HandleClientConnectionLost(player);
    loop.runAfter(0.05, [&loop] { loop.quit(); });
    loop.loop();

    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player));
    const auto& held = tlsEcs.actorRegistry.get<PlayerConnectionLostComp>(player);
    EXPECT_EQ(held.afkPass, clh::AfkPass::kInactive);
    EXPECT_FALSE(held.afkProbeInFlight);
    EXPECT_FALSE(held.hostingStarted);
}

TEST(ConnectionLostHoldAfkPassEcs, HostingStartTurnsOnTeamFollowWithoutTheClient)
{
    ScopedPersistedPlayerCleanup cleanup;
    const auto player = MakeOnlinePlayer(kSessionAtExit);
    auto& team = tlsEcs.actorRegistry.emplace<TeamId>(player);
    team.set_team_id(950300001);
    team.set_membership_epoch(1);
    PlayerLifecycleSystem::HandleClientConnectionLost(player);
    const auto lostAt = tlsEcs.actorRegistry.get<PlayerConnectionLostComp>(player).lostAt;
    ASSERT_FALSE(TeamFollowSystem::WantsFollow(player));

    const uint64_t now = TimeSystem::NowSecondsUTC();
    AfkHostingSystem::ApplyProbeResult(kExitPlayerId, lostAt, false, true, std::to_string(now + 3600), now);
    EXPECT_TRUE(TeamFollowSystem::WantsFollow(player)) << "托管开始:服务器替他开启跟随,不等客户端声明";
}

// 跨节点托管落点建出新实体时,EnterHostedHold 触发的 Probe 排在 queueInLoop 里,先于 EnterScene 发起的异步 ReadMembership
// 完成 —— 此时实体还没有 TeamId 组件。托管开始必须先挂上跟随意图,同时立即补写一次已提交的月卡投影。
TEST(ConnectionLostHoldAfkPassEcs, HostingStartOnFreshCrossNodeEntityWithoutTeamIdTurnsOnFollowAndRefreshesProjection)
{
    ScopedPersistedPlayerCleanup cleanup;
    const auto player = MakeOnlinePlayer(kSessionAtExit);
    ASSERT_FALSE(tlsEcs.actorRegistry.any_of<TeamId>(player)) << "前置:模拟跨节点新建实体尚未同步到组队权威";
    const uint64_t now = TimeSystem::NowSecondsUTC();
    tlsEcs.actorRegistry.get<PlayerUint64Comp>(player).set_afk_pass_expires_at(now + 3600);

    int projectionSets = 0;
    struct ResetProjectionSender
    {
        ~ResetProjectionSender() { AfkPassSystem::SetProjectionSenderForTest(nullptr); }
    } resetProjectionSender;
    AfkPassSystem::SetProjectionSenderForTest([&projectionSets](Guid, uint64_t, bool set) {
        if (set) ++projectionSets;
    });
    AfkPassSystem::OnPlayerLoaded(player, now);
    ASSERT_EQ(projectionSets, 1);

    PlayerLifecycleSystem::HandleClientConnectionLost(player);
    const auto lostAt = tlsEcs.actorRegistry.get<PlayerConnectionLostComp>(player).lostAt;
    AfkHostingSystem::ApplyProbeResult(kExitPlayerId, lostAt, false, true, std::to_string(now + 3600), now + 1);

    EXPECT_TRUE(TeamFollowSystem::WantsFollow(player)) << "跨节点新实体缺 TeamId 时也必须挂跟随意图,等待 ReadMembership 回包即刻接上";
    EXPECT_TRUE(PlayerTeamSystem::NeedsFollowRecheck(player)) << "ReadMembership 若首跳失败,15s 兜底心跳仍会补查";
    EXPECT_EQ(projectionSets, 2) << "托管开始立即补写一次已提交投影,不等最多 20s 错峰心跳";
}

TEST(ConnectionLostHoldAfkPassEcs, HostingStartDoesNotTurnOnFollowForConfirmedSoloPlayer)
{
    ScopedPersistedPlayerCleanup cleanup;
    const auto player = MakeOnlinePlayer(kSessionAtExit);
    auto& team = tlsEcs.actorRegistry.emplace<TeamId>(player);
    team.set_team_id(0); // 已有组队权威墓碑:确认无队
    team.set_membership_epoch(1);
    PlayerLifecycleSystem::HandleClientConnectionLost(player);
    const auto lostAt = tlsEcs.actorRegistry.get<PlayerConnectionLostComp>(player).lostAt;

    const uint64_t now = TimeSystem::NowSecondsUTC();
    AfkHostingSystem::ApplyProbeResult(kExitPlayerId, lostAt, false, true, std::to_string(now + 3600), now);
    EXPECT_FALSE(TeamFollowSystem::WantsFollow(player)) << "已确认无队的单人托管角色不挂跟随意图,不浪费心跳读";
    EXPECT_FALSE(PlayerTeamSystem::NeedsFollowRecheck(player));
}

// ── 严格屏障覆盖世代校验 C3 的结局分派(docs/design/mixed-version-persist-field-protection.md §5.2、§10)──────────

// enforce 拒写发生在退出存盘上:不会再有落地回调,必须不存盘收尾,否则退出永远收不了尾。
TEST(ExitPersistEcs, SchemaRejectOnExitingPlayerDiscardsWithoutReleaseMark)
{
    ScopedPersistedPlayerCleanup cleanup;
    const auto player = MakeExitingPlayer(kSessionAtExit, kSessionAtExit);
    ASSERT_TRUE(MarkPersisted(player));
    const auto before = exit_release_stats::Read();
    const auto schemaBefore = persist_schema_stats::Read();

    PlayerLifecycleSystem::HandlePlayerSaveSchemaRejected(kExitPlayerId, "player-save-test", "6");

    EXPECT_FALSE(tlsEcs.actorRegistry.valid(player));
    EXPECT_EQ(tlsEcs.GetPlayer(kExitPlayerId), entt::entity{entt::null});
    EXPECT_EQ(SessionMap().count(kSessionAtExit), 0u);
    EXPECT_EQ(exit_release_stats::Read().decisions, before.decisions) << "不写释放标记、不发改派";
    EXPECT_EQ(persist_schema_stats::Read().regressionRejected, schemaBefore.regressionRejected + 1);
}

// 即使标记未发，旧登记/SET也可能仍在网络中；必须确认撤销原资格才解冻，断连不能猜已取消。
TEST(ExitPersistEcs, SchemaRejectBeforeMarkWaitsForOriginalQualificationRevocation)
{
    ScopedPersistedPlayerCleanup cleanup;
    const auto player = MakeOnlinePlayer(kSessionAtExit);
    auto& holder = tlsEcs.actorRegistry.emplace<PlayerOwnerEpochComp>(player);
    holder.epoch = 7;
    holder.handoffFence = "7|explicit-test-scene|1|" + std::string(32, 'a') + "|H|" + std::string(32, 'b');
    ASSERT_TRUE(MarkPersisted(player));
    const auto travelBefore = travel_handoff_stats::Read();
    auto& travel = tlsEcs.actorRegistry.emplace<PlayerTravelHandoffComp>(player);
    travel.holderFence = holder.handoffFence; // 本次冻结时缓存的原资格，不从回调fresh补取。
    travel.requestedAtMs = 0;
    travel.targetZoneId = 8;
    tlsEcs.actorRegistry.emplace<PlayerFrozenComp>(player);

    PlayerLifecycleSystem::HandlePlayerSaveSchemaRejected(kExitPlayerId, "player-save-test", "6");

    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player));
    ASSERT_TRUE(tlsEcs.actorRegistry.any_of<PlayerTravelHandoffComp>(player));
    EXPECT_TRUE(tlsEcs.actorRegistry.any_of<PlayerFrozenComp>(player)) << "原资格撤销未知，不能因SET尚未发送解冻";
    EXPECT_EQ(tlsEcs.GetPlayer(kExitPlayerId), player);
    EXPECT_EQ(SessionMap().count(kSessionAtExit), 1u);
    EXPECT_EQ(travel_handoff_stats::Read().aborted, travelBefore.aborted);
    const auto& pending = tlsEcs.actorRegistry.get<PlayerTravelHandoffComp>(player);
    ASSERT_FALSE(pending.cancelFence.empty());
    const auto originalCancel = pending.cancelFence;
    const auto candidate = handoff_sql_barrier::ParseFence(originalCancel);
    ASSERT_TRUE(candidate.has_value());
    EXPECT_EQ(candidate->state, handoff_sql_barrier::FenceState::kHeld);
    EXPECT_EQ(pending.holderFence, holder.handoffFence);
    EXPECT_NE(originalCancel, holder.handoffFence);
    PlayerLifecycleSystem::HandlePlayerSaveSchemaRejected(kExitPlayerId, "player-save-test", "6");
    EXPECT_EQ(tlsEcs.actorRegistry.get<PlayerTravelHandoffComp>(player).cancelFence, originalCancel)
        << "撤销未知重试固定原候选，不换nonce、不借新资格";
    EXPECT_TRUE(tlsEcs.actorRegistry.any_of<PlayerFrozenComp>(player));
}

// 在线:保留实体与会话,本次不落盘;不能按"已废黜"销毁(那是 owner CAS 拒绝的语义)。
TEST(ExitPersistEcs, SchemaRejectOnOnlinePlayerKeepsEntity)
{
    ScopedPersistedPlayerCleanup cleanup;
    const auto player = MakeOnlinePlayer(kSessionAtExit);
    ASSERT_TRUE(MarkPersisted(player));
    const auto ownerBefore = owner_epoch_stats::Read();

    PlayerLifecycleSystem::HandlePlayerSaveSchemaRejected(kExitPlayerId, "player-save-test", "6");

    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player));
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<UnregisterPlayer>(player));
    EXPECT_EQ(tlsEcs.GetPlayer(kExitPlayerId), player);
    EXPECT_EQ(SessionMap().count(kSessionAtExit), 1u);
    EXPECT_EQ(owner_epoch_stats::Read().staleOwnerWriteRejected, ownerBefore.staleOwnerWriteRejected)
        << "C3 拒写不计入双主证据";
}

// ── 存盘直接提交 TiDB:主流程接线(docs/design/player-save-direct-commit.md §5.1、§6)───────────────────────

class PlayerStoreDirectTestAccess
{
public:
    static void InstallTransport(const PlayerStoreTransport& transport)
    {
        PlayerLifecycleSystem::InstallPlayerStoreTransport(transport);
    }
    static void Reset() { PlayerLifecycleSystem::PlayerStoreSlot().reset(); }
};

namespace
{
constexpr uint64_t kDirectEpoch = 7;
constexpr uint64_t kClaimedSeq = 5;

// 把本线程切到新路径,传输和定时器换成假的。发号、探针、落定回收都是生产接线。
struct PlayerStoreDirectFixture
{
    struct Sent
    {
        playerstore::SavePlayerRequest request;
        PlayerStoreClient::SendDone done;
    };
    struct SentClaim
    {
        playerstore::LoadAndClaimRequest request;
        PlayerStoreClient::ClaimDone done;
    };
    ScopedPersistedPlayerCleanup cleanup;
    std::deque<Sent> sent;
    std::deque<SentClaim> sentClaims;
    std::vector<std::function<void()>> timers;
    PlayerStoreClient::Clock::duration clockOffset{}; // 存盘状态机的时钟往前拨多少

    std::optional<muduo::net::EventLoop> ownedLoop;
    std::optional<SceneTaskScope> ownedTasks;

    PlayerStoreDirectFixture()
    {
        auto* loop = muduo::net::EventLoop::getEventLoopOfCurrentThread();
        if (loop == nullptr) loop = &ownedLoop.emplace();
        if (!SceneTaskScope::IsDurableAccepting()) ownedTasks.emplace(*loop);
        PlayerStoreTransport transport;
        transport.send = [this](const playerstore::SavePlayerRequest& request, PlayerStoreClient::SendDone done)
        {
            sent.push_back({request, std::move(done)});
            return true;
        };
        transport.schedule = [this](double, std::function<void()> fn) { timers.push_back(std::move(fn)); };
        transport.sendClaim = [this](const playerstore::LoadAndClaimRequest& request, PlayerStoreClient::ClaimDone done)
        {
            sentClaims.push_back({request, std::move(done)});
            return true;
        };
        transport.now = [this] { return PlayerStoreClient::Clock::now() + clockOffset; };
        PlayerStoreDirectTestAccess::InstallTransport(transport);
    }

    muduo::net::EventLoop& Loop() { return *muduo::net::EventLoop::getEventLoopOfCurrentThread(); }

    ~PlayerStoreDirectFixture()
    {
        if (ownedTasks) ownedTasks->StopAll();
        PlayerStoreDirectTestAccess::Reset();
        PlayerLifecycleSystem::GetPendingEnterMap().clear();
    }

    void ReplyClaim(const playerstore::LoadAndClaimResponse& response)
    {
        ASSERT_FALSE(sentClaims.empty());
        SentClaim front = std::move(sentClaims.front());
        sentClaims.pop_front();
        front.done(true, &response);
    }

    void Reply(playerstore::SavePlayerResult result, uint64_t rowEpoch = 0, uint64_t rowSeq = 0)
    {
        ASSERT_FALSE(sent.empty());
        Sent front = std::move(sent.front());
        sent.pop_front();
        playerstore::SavePlayerResponse response;
        response.set_result(result);
        response.set_row_owner_epoch(rowEpoch);
        response.set_row_save_seq(rowSeq);
        front.done(true, &response);
    }
};

// 模拟LoadAndClaim已成功：SQL中的完整投影与当前实体一致，写权和已提交序号均明确。
// 旧PlayerLastPersistedSnapshotComp只证明业务快照，不能代替PlayerStore的认领状态。
bool SeedCurrentPlayerStore(entt::entity player)
{
    const auto* owner = tlsEcs.actorRegistry.try_get<PlayerOwnerEpochComp>(player);
    if (owner == nullptr || owner->epoch == 0) return false;
    PlayerAllData data;
    if (!MarshalAsSaved(player, data)) return false;
    player_store_rows::KindBytes rows;
    std::string error;
    if (!player_store_rows::ProjectPlayer(*data.mutable_player_database_data(), rows, error)) return false;
    return PlayerLifecycleSystem::PlayerStore().Seed(kExitPlayerId, 1, owner->epoch, 1, std::move(rows));
}

// 退出没有脏行也必须提交release；明确回COMMITTED之后才允许销毁实体、核实改派或写退出标记。
void CommitPendingExit(PlayerStoreDirectFixture& store, entt::entity player)
{
    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player)) << "SQL回包前实体必须保留";
    ASSERT_TRUE(PlayerLifecycleSystem::PlayerStore().HasUnsettled(kExitPlayerId));
    ASSERT_EQ(store.sent.size(), 1u);
    const auto request = store.sent.front().request;
    ASSERT_TRUE(request.release());
    ASSERT_NE(request.owner_epoch(), 0u);
    ASSERT_NE(request.save_seq(), 0u);
    store.Reply(playerstore::SAVE_PLAYER_COMMITTED, request.owner_epoch(), request.save_seq());
}

// 加载完成时的状态:库里的行就是当前内存,写权代次是 kDirectEpoch。
entt::entity MakeClaimedPlayer()
{
    const auto player = MakeOnlinePlayer(kSessionAtExit);
    tlsEcs.actorRegistry.emplace<PlayerOwnerEpochComp>(player).epoch = kDirectEpoch;
    PlayerAllData data;
    EXPECT_TRUE(MarshalAsSaved(player, data));
    player_store_rows::KindBytes rows;
    std::string error;
    EXPECT_TRUE(player_store_rows::ProjectPlayer(*data.mutable_player_database_data(), rows, error)) << error;
    EXPECT_TRUE(PlayerLifecycleSystem::PlayerStore().Seed(kExitPlayerId, 1, kDirectEpoch, kClaimedSeq, std::move(rows)));
    return player;
}

// 改一个 kCharacter 里的字段(等级),让下一笔有脏行;不改位置,定时存盘不会把它推迟。
void TouchHotRow(entt::entity player)
{
    auto& level = tlsEcs.actorRegistry.get<LevelComp>(player);
    level.set_level(level.level() + 1);
}
} // namespace

#include "proto/common/component/battle_comp.pb.h" // InBattleComp

namespace
{
constexpr char kTradeSealInstance[] = "01234567-89ab-cdef-0123-456789abcdef";

// 交易封存:本实例持有 kExitPlayerId 的登记,时钟和 AckDrain 换成假的。其余(冻结、存盘落定)走生产接线。
struct TradeSealFixture
{
    RoleAdmissionSystem::Clock::time_point now{};
    std::vector<data_service::AckRoleTradeDrainRequest> acks;
    std::unique_ptr<RoleAdmissionSystem::ScopedDependencies> scoped;

    TradeSealFixture()
    {
        RoleAdmissionSystem::Dependencies dependencies;
        dependencies.now = [this] { return now; };
        dependencies.localNode = [] { return RoleAdmissionSystem::LocalNode{kTradeSealInstance, "91", 3}; };
        dependencies.ackDrain = [this](data_service::AckRoleTradeDrainRequest request, std::function<void(bool)> reply)
        {
            acks.push_back(std::move(request));
            reply(true);
            return true;
        };
        auto& identity = dependencies.confirmedAdmissions.emplace_back();
        identity.set_player_id(kExitPlayerId);
        identity.set_generation(kFixtureAdmissionGeneration);
        identity.set_owner_revision(kFixtureOwnerRevision);
        identity.set_owner_epoch(kDirectEpoch);
        identity.set_scene_instance_id(kTradeSealInstance);
        scoped = std::make_unique<RoleAdmissionSystem::ScopedDependencies>(std::move(dependencies));
    }

    static common::base::RoleTradeSeal Seal()
    {
        common::base::RoleTradeSeal seal;
        seal.set_listing_id(71);
        seal.set_player_id(kExitPlayerId);
        seal.set_owner_revision(kFixtureOwnerRevision);
        seal.set_scene_instance_id(kTradeSealInstance);
        seal.set_through_generation(kFixtureAdmissionGeneration);
        seal.set_scene_node_id("91");
        seal.set_zone_id(3);
        return seal;
    }

    // Tick 对同一个玩家一秒只处理一次。
    void TickAfterRetry()
    {
        now += std::chrono::seconds(2);
        RoleAdmissionSystem::Tick();
    }
};
} // namespace

// 冻结之后提交的快照才是排空证据,下限是最后一笔的序号。
TEST(PlayerStoreDirectEcs, CommitSubmittedAfterTradeFreezeIsDrainEvidence)
{
    PlayerStoreDirectFixture f;
    TradeSealFixture trade;
    const auto player = MakeClaimedPlayer();
    ASSERT_TRUE(RoleAdmissionSystem::Seal(TradeSealFixture::Seal()));
    ASSERT_FALSE(f.sent.empty());
    while (!f.sent.empty())
    {
        f.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    }
    EXPECT_FALSE(tlsEcs.actorRegistry.valid(player));
    trade.TickAfterRetry();
    ASSERT_EQ(1u, trade.acks.size());
    EXPECT_EQ(kDirectEpoch, trade.acks[0].required_owner_epoch());
    EXPECT_GT(trade.acks[0].required_save_seq(), kClaimedSeq);
}

// 封存时已经在途的那笔不是排空证据:它不含冻结之后的状态。冻结存盘被拒时不能发 AckDrain,否则交易带着更旧的存档继续。
TEST(PlayerStoreDirectEcs, CommitSubmittedBeforeTradeFreezeIsNotDrainEvidence)
{
    PlayerStoreDirectFixture f;
    TradeSealFixture trade;
    const auto player = MakeClaimedPlayer();
    TouchHotRow(player);
    ASSERT_TRUE(PlayerLifecycleSystem::SavePlayer(player));
    ASSERT_EQ(1u, f.sent.size());
    TouchHotRow(player);
    ASSERT_TRUE(RoleAdmissionSystem::Seal(TradeSealFixture::Seal()));

    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    while (!f.sent.empty())
    {
        f.Reply(playerstore::SAVE_PLAYER_TOO_LARGE);
    }
    EXPECT_FALSE(tlsEcs.actorRegistry.valid(player)) << "冻结存盘被拒,实体按拒存丢弃";
    trade.TickAfterRetry();
    EXPECT_TRUE(trade.acks.empty()) << "拒存不能转为排空证明";
}

// 局中封存:结算自己的存盘不能顶替冻结,否则重放封存不再冻结,交易一直停在 FREEZING。
TEST(PlayerStoreDirectEcs, SaveDuringBattleDoesNotReplaceTradeFreeze)
{
    PlayerStoreDirectFixture f;
    TradeSealFixture trade;
    const auto player = MakeClaimedPlayer();
    tlsEcs.actorRegistry.emplace<InBattleComp>(player).set_battle_id(4242);
    ASSERT_TRUE(RoleAdmissionSystem::Seal(TradeSealFixture::Seal()));
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerFrozenComp>(player));
    EXPECT_FALSE(RoleAdmissionSystem::IsTradeFreezeSaving(kExitPlayerId));

    TouchHotRow(player);
    ASSERT_TRUE(PlayerLifecycleSystem::SavePlayer(player));
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);

    tlsEcs.actorRegistry.remove<InBattleComp>(player);
    ASSERT_TRUE(RoleAdmissionSystem::Seal(TradeSealFixture::Seal()));
    EXPECT_TRUE(tlsEcs.actorRegistry.any_of<PlayerFrozenComp>(player)) << "战斗结束后重放封存要真的冻结";
    EXPECT_TRUE(RoleAdmissionSystem::IsTradeFreezeSaving(kExitPlayerId));
}

// 挂机下线没有脏行也要发释放,并且等到提交才销毁。
TEST(PlayerStoreDirectEcs, ExitWithoutChangesStillReleasesAndFinishesOnCommit)
{
    PlayerStoreDirectFixture f;
    const auto player = MakeClaimedPlayer();

    PlayerLifecycleSystem::HandleExitGameNode(player, ExitCause::kClientDisconnect);

    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player)) << "释放提交之前实体不能走";
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_TRUE(f.sent.front().request.release());
    EXPECT_EQ(kDirectEpoch, f.sent.front().request.owner_epoch());

    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);

    EXPECT_FALSE(tlsEcs.actorRegistry.valid(player));
    EXPECT_EQ(tlsEcs.GetPlayer(kExitPlayerId), entt::entity{entt::null});
    EXPECT_EQ(SessionMap().count(kSessionAtExit), 0u);
}

// 找人代打、马上下线:欠宗师的那封信随退出存盘才落库。收尾之前快照要先换成刚提交的这一份,否则这封信会被当成没落盘,
// 宗师的分成要压到买家下次上线。「是否已落盘」走生产实现,只换掉发件。
TEST(PlayerStoreDirectEcs, ExitSendsTheMailWrittenJustBeforeLeavingOnceItIsCommitted)
{
    PlayerStoreDirectFixture f;
    const auto player = MakeClaimedPlayer();
    auto& registry = tlsEcs.actorRegistry;
    registry.emplace<PlayerRoleAdmissionComp>(player, kFixtureAdmissionGeneration, kFixtureOwnerRevision);
    std::vector<uint64_t> mailed;
    PlayerMailOutboxSystem::Dependencies dependencies;
    dependencies.send = [&mailed](uint64_t, const MailOutboxEntry& entry, PlayerMailOutboxSystem::SendDone)
    {
        mailed.push_back(entry.request_id());
        return PlayerMailOutboxSystem::SendStart::kSent;
    };
    PlayerMailOutboxSystem::SetDependenciesForTest(std::move(dependencies));
    mail_outbox_rules::AppendCurrency(registry.get<PlayerMailOutboxComp>(player), 501,
        mail_outbox_rules::MailOutboxSource::kCraftProxyFee, 9001, 88888, "t", "b", {{0u, 95u}}, 1);

    PlayerLifecycleSystem::HandleExitGameNode(player, ExitCause::kClientDisconnect);
    EXPECT_TRUE(mailed.empty()) << "扣款还没落库,不能先寄";
    CommitPendingExit(f, player);
    PlayerMailOutboxSystem::SetDependenciesForTest({});

    EXPECT_FALSE(registry.valid(player));
    EXPECT_EQ(mailed, (std::vector<uint64_t>{501}));
}

// 有排队的最终存盘时,前一笔提交不能触发退出收尾,否则内存里最新的那份就丢了。
TEST(PlayerStoreDirectEcs, PendingSnapshotHoldsBackExitUntilItCommits)
{
    PlayerStoreDirectFixture f;
    const auto player = MakeClaimedPlayer();
    TouchHotRow(player);
    ASSERT_TRUE(PlayerLifecycleSystem::SavePlayer(player));
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_FALSE(f.sent.front().request.release());

    PlayerLifecycleSystem::HandleExitGameNode(player, ExitCause::kClientDisconnect);
    EXPECT_EQ(1u, f.sent.size()) << "每个玩家只有一个在途存盘";

    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player));
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_TRUE(f.sent.front().request.release());

    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    EXPECT_FALSE(tlsEcs.actorRegistry.valid(player));
}

// 退出被更新的会话取代:释放已经提交了,玩家却还在这里。马上写一笔清掉 released,否则库里显示他已下线。
TEST(PlayerStoreDirectEcs, SupersededExitClearsTheCommittedRelease)
{
    PlayerStoreDirectFixture f;
    const auto player = MakeClaimedPlayer();
    PlayerLifecycleSystem::HandleExitGameNode(player, ExitCause::kClientDisconnect);
    ASSERT_EQ(1u, f.sent.size());
    ASSERT_TRUE(f.sent.front().request.release());
    tlsEcs.actorRegistry.get<PlayerSessionSnapshotComp>(player).set_gate_session_id(kNewerSession);
    SessionMap().insert_or_assign(kNewerSession, kExitPlayerId);

    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);

    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player));
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<UnregisterPlayer>(player));
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_FALSE(f.sent.front().request.release());
    EXPECT_EQ(0, f.sent.front().request.rows_size());
}

// 提交之后快照跟上,没有变化的定时存盘不发请求;调用方要确定的提交时(资产重查)照样写一笔。
TEST(PlayerStoreDirectEcs, CommitReplacesSnapshotAndUnchangedSaveSkips)
{
    PlayerStoreDirectFixture f;
    const auto player = MakeClaimedPlayer();
    TouchHotRow(player);
    ASSERT_TRUE(PlayerLifecycleSystem::SavePlayer(player));
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);

    auto* snapshot = tlsEcs.actorRegistry.try_get<PlayerLastPersistedSnapshotComp>(player);
    ASSERT_NE(snapshot, nullptr);
    EXPECT_TRUE(snapshot->HasSnapshot());

    // 这个宿主没有登记入场身份,提交证据记不上(CaptureSnapshotCommit 回空),这里按身份已确认时的结果补上。
    snapshot->committed_owner_epoch = kDirectEpoch;
    snapshot->committed_save_seq = 1;
    EXPECT_FALSE(PlayerLifecycleSystem::SavePlayer(player)) << "没有变化不算排入写入";
    EXPECT_TRUE(f.sent.empty());

    EXPECT_TRUE(PlayerLifecycleSystem::SavePlayerForAssetCommit(player));
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_EQ(0, f.sent.front().request.rows_size());
}

// 加载之后第一笔哪怕没有脏行也要写:资产、结算、收件箱拿快照当「已提交」的证据,没有这一笔它们等不到快照。
TEST(PlayerStoreDirectEcs, FirstSaveAfterLoadWritesEvenWithoutChanges)
{
    PlayerStoreDirectFixture f;
    const auto player = MakeClaimedPlayer();

    EXPECT_TRUE(PlayerLifecycleSystem::SavePlayer(player));
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_EQ(0, f.sent.front().request.rows_size());

    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    const auto* snapshot = tlsEcs.actorRegistry.try_get<PlayerLastPersistedSnapshotComp>(player);
    ASSERT_NE(snapshot, nullptr);
    EXPECT_TRUE(snapshot->HasSnapshot());
}

// 被拒的就是实体当前的代次:本节点已被废黜,销毁,不重试。
TEST(PlayerStoreDirectEcs, StaleOwnerOnCurrentEpochDestroysTheEntity)
{
    for (const auto rejected : {playerstore::SAVE_PLAYER_STALE_OWNER, playerstore::SAVE_PLAYER_NOT_HOLDER, playerstore::SAVE_PLAYER_UNCLAIMED})
    {
        PlayerStoreDirectFixture f;
        const auto player = MakeClaimedPlayer();
        TouchHotRow(player);
        ASSERT_TRUE(PlayerLifecycleSystem::SavePlayer(player));
        f.Reply(rejected, kDirectEpoch + 1, 1);
        EXPECT_FALSE(tlsEcs.actorRegistry.valid(player)) << playerstore::SavePlayerResult_Name(rejected);
        EXPECT_TRUE(f.sent.empty());
    }
}

// 在途期间采纳了新代次:被拒的只是那笔旧写,本节点仍是持有者,用新代次重存。
TEST(PlayerStoreDirectEcs, StaleOwnerAfterEpochAdvanceSavesAgainWithTheNewEpoch)
{
    PlayerStoreDirectFixture f;
    const auto player = MakeClaimedPlayer();
    TouchHotRow(player);
    ASSERT_TRUE(PlayerLifecycleSystem::SavePlayer(player));
    tlsEcs.actorRegistry.get<PlayerOwnerEpochComp>(player).epoch = kDirectEpoch + 2;

    f.Reply(playerstore::SAVE_PLAYER_STALE_OWNER, kDirectEpoch + 1, 1);

    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player));
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_EQ(kDirectEpoch + 2, f.sent.front().request.owner_epoch());
    EXPECT_GT(f.sent.front().request.rows_size(), 0) << "被拒那笔的行可能已经提交过,必须重写";
}

// 确定性拒绝不会再有落地回调:退出中不能无限等。
TEST(PlayerStoreDirectEcs, RefusedSaveOnExitDiscardsTheEntity)
{
    for (const auto refused : {playerstore::SAVE_PLAYER_TOO_LARGE, playerstore::SAVE_PLAYER_INVALID, playerstore::SAVE_PLAYER_SCHEMA_REGRESSED})
    {
        PlayerStoreDirectFixture f;
        const auto player = MakeClaimedPlayer();
        PlayerLifecycleSystem::HandleExitGameNode(player, ExitCause::kClientDisconnect);
        ASSERT_EQ(1u, f.sent.size());
        f.Reply(refused);
        EXPECT_FALSE(tlsEcs.actorRegistry.valid(player)) << playerstore::SavePlayerResult_Name(refused);
    }
}

// 在途那笔被确定性拒绝时,排队的最终存盘还没有结论:不能按「退出存盘被拒」销毁,由最后一笔决定。
TEST(PlayerStoreDirectEcs, RefusedSaveWithQueuedExitSaveWaitsForTheLastResult)
{
    PlayerStoreDirectFixture f;
    const auto player = MakeClaimedPlayer();
    TouchHotRow(player);
    ASSERT_TRUE(PlayerLifecycleSystem::SavePlayer(player));
    PlayerLifecycleSystem::HandleExitGameNode(player, ExitCause::kClientDisconnect);
    ASSERT_EQ(1u, f.sent.size());

    f.Reply(playerstore::SAVE_PLAYER_TOO_LARGE);
    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player));
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_TRUE(f.sent.front().request.release());

    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    EXPECT_FALSE(tlsEcs.actorRegistry.valid(player));
}

// 最后一笔也被拒才是结论:退出不能无限等。
TEST(PlayerStoreDirectEcs, RefusedLastExitSaveDiscardsTheEntity)
{
    PlayerStoreDirectFixture f;
    const auto player = MakeClaimedPlayer();
    TouchHotRow(player);
    ASSERT_TRUE(PlayerLifecycleSystem::SavePlayer(player));
    PlayerLifecycleSystem::HandleExitGameNode(player, ExitCause::kClientDisconnect);

    f.Reply(playerstore::SAVE_PLAYER_TOO_LARGE);
    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player));
    f.Reply(playerstore::SAVE_PLAYER_TOO_LARGE);
    EXPECT_FALSE(tlsEcs.actorRegistry.valid(player));
}

// 排队那笔之前的提交也要换快照:排队那笔要是被拒,结算、收件箱的确认不能卡在更旧的快照上。
TEST(PlayerStoreDirectEcs, CommitWithQueuedSnapshotStillReplacesTheSnapshot)
{
    PlayerStoreDirectFixture f;
    const auto player = MakeClaimedPlayer();
    TouchHotRow(player);
    ASSERT_TRUE(PlayerLifecycleSystem::SavePlayer(player));
    TouchHotRow(player);
    ASSERT_TRUE(PlayerLifecycleSystem::SavePlayer(player));
    ASSERT_EQ(1u, f.sent.size());

    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);

    const auto* snapshot = tlsEcs.actorRegistry.try_get<PlayerLastPersistedSnapshotComp>(player);
    ASSERT_NE(snapshot, nullptr);
    EXPECT_TRUE(snapshot->HasSnapshot());
    EXPECT_EQ(1u, f.sent.size()) << "排队那笔接着发";
}

// 在线时只是这一笔作废:保留实体,下一次存盘把这些行再写一遍。
TEST(PlayerStoreDirectEcs, RefusedSaveOnOnlinePlayerKeepsTheEntityAndWritesAgainNextTime)
{
    PlayerStoreDirectFixture f;
    const auto player = MakeClaimedPlayer();
    TouchHotRow(player);
    ASSERT_TRUE(PlayerLifecycleSystem::SavePlayer(player));

    f.Reply(playerstore::SAVE_PLAYER_TOO_LARGE);

    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player));
    EXPECT_TRUE(f.sent.empty());
    EXPECT_TRUE(PlayerLifecycleSystem::SavePlayer(player));
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_GT(f.sent.front().request.rows_size(), 0);
}

// 最终被拒的存盘按结局计数(player_store_refused_stats,player_lifecycle.h;第一轮数据审计 §4 第 2 条:超限之后这名玩家
// 每次存盘都被拒、退出回到上一次提交,要看得见)。排队里还有更新的快照时,那一笔不是结论,不计;最后一笔被拒才计,且只计它的结局。
TEST(PlayerStoreDirectEcs, FinalRefusalIsCountedByResultButARefusalWithQueuedSnapshotIsNot)
{
    PlayerStoreDirectFixture f;
    const auto player = MakeClaimedPlayer();
    const auto count = [](player_store_refused_stats::Counter counter) {
        return player_store_refused_stats::Read().values[static_cast<std::size_t>(counter)];
    };
    const uint64_t tooLargeBefore = count(player_store_refused_stats::Counter::kTooLarge);
    const uint64_t invalidBefore = count(player_store_refused_stats::Counter::kInvalid);

    TouchHotRow(player);
    ASSERT_TRUE(PlayerLifecycleSystem::SavePlayer(player));
    TouchHotRow(player);
    ASSERT_TRUE(PlayerLifecycleSystem::SavePlayer(player));
    ASSERT_EQ(1u, f.sent.size()) << "第二份快照排队";

    f.Reply(playerstore::SAVE_PLAYER_TOO_LARGE);
    EXPECT_EQ(count(player_store_refused_stats::Counter::kTooLarge), tooLargeBefore) << "还有排队的快照,这一笔不是结论";
    ASSERT_EQ(1u, f.sent.size()) << "排队那笔接着发";

    f.Reply(playerstore::SAVE_PLAYER_TOO_LARGE);
    EXPECT_EQ(count(player_store_refused_stats::Counter::kTooLarge), tooLargeBefore + 1);
    EXPECT_EQ(count(player_store_refused_stats::Counter::kInvalid), invalidBefore);
    EXPECT_TRUE(tlsEcs.actorRegistry.valid(player)) << "在线玩家只是这一笔作废";
}

// NO_OWNER 这一笔没有提交:保留实体,同序号重试,不当成拒绝。
TEST(PlayerStoreDirectEcs, NoOwnerKeepsTheEntityAndRetriesTheSameSave)
{
    PlayerStoreDirectFixture f;
    const auto player = MakeClaimedPlayer();
    TouchHotRow(player);
    ASSERT_TRUE(PlayerLifecycleSystem::SavePlayer(player));
    const uint64_t firstSeq = f.sent.front().request.save_seq();

    f.Reply(playerstore::SAVE_PLAYER_NO_OWNER);

    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player));
    ASSERT_EQ(1u, f.timers.size());
    auto fired = std::move(f.timers);
    f.timers.clear();
    fired.front()();
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_EQ(firstSeq, f.sent.front().request.save_seq());
}

// 库里的序号比发号器高:抬过去再存一次,新序号必须越过库里的值。
TEST(PlayerStoreDirectEcs, OlderSeqRaisesTheAllocatorAndSavesAgain)
{
    PlayerStoreDirectFixture f;
    const auto player = MakeClaimedPlayer();
    TouchHotRow(player);
    ASSERT_TRUE(PlayerLifecycleSystem::SavePlayer(player));
    const uint64_t rowSeq = f.sent.front().request.save_seq() + 1000;

    f.Reply(playerstore::SAVE_PLAYER_OLDER_SEQ, kDirectEpoch, rowSeq);

    ASSERT_EQ(1u, f.sent.size());
    EXPECT_GT(f.sent.front().request.save_seq(), rowSeq);
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerSaveSeqFloorComp>(player)) << "界内的值抬进程水位就够了";
}

// 超界的值不抬进程水位(否则一条坏数据把全进程的序号带飞),只挂这名玩家的个人下限。
TEST(PlayerStoreDirectEcs, OlderSeqBeyondBoundBecomesThePersonalFloor)
{
    PlayerStoreDirectFixture f;
    const auto player = MakeClaimedPlayer();
    TouchHotRow(player);
    ASSERT_TRUE(PlayerLifecycleSystem::SavePlayer(player));
    constexpr uint64_t kBeyondBound = UINT64_MAX / 2;

    f.Reply(playerstore::SAVE_PLAYER_OLDER_SEQ, kDirectEpoch, kBeyondBound);

    ASSERT_TRUE(tlsEcs.actorRegistry.any_of<PlayerSaveSeqFloorComp>(player));
    ASSERT_EQ(1u, f.sent.size());
    EXPECT_GT(f.sent.front().request.save_seq(), kBeyondBound);
}

// 实体销毁时存盘还在途(被废黜):状态留到落定,落定时回收。
TEST(PlayerStoreDirectEcs, EntityDestroyedWhileInFlightIsForgottenOnSettle)
{
    PlayerStoreDirectFixture f;
    const auto player = MakeClaimedPlayer();
    TouchHotRow(player);
    ASSERT_TRUE(PlayerLifecycleSystem::SavePlayer(player));
    PlayerLifecycleSystem::HandlePlayerSaveRejected(kExitPlayerId, "player-save-test", std::to_string(kDirectEpoch));
    ASSERT_FALSE(tlsEcs.actorRegistry.valid(player));

    auto& client = PlayerLifecycleSystem::PlayerStore();
    EXPECT_TRUE(client.HasUnsettled(kExitPlayerId)) << "这时重新加载要等它落定";

    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);

    EXPECT_FALSE(client.HasUnsettled(kExitPlayerId));
    EXPECT_EQ(PlayerStoreClient::SubmitResult::kNotSeeded, client.Submit(kExitPlayerId, {}, {}, nullptr));
}

// 存盘已落定时销毁,状态立刻回收。
TEST(PlayerStoreDirectEcs, EntityDestroyedAfterSettleIsForgottenImmediately)
{
    PlayerStoreDirectFixture f;
    const auto player = MakeClaimedPlayer();
    PlayerLifecycleSystem::HandlePlayerSaveRejected(kExitPlayerId, "player-save-test", std::to_string(kDirectEpoch));
    ASSERT_FALSE(tlsEcs.actorRegistry.valid(player));
    EXPECT_EQ(PlayerStoreClient::SubmitResult::kNotSeeded,
              PlayerLifecycleSystem::PlayerStore().Submit(kExitPlayerId, {}, {}, nullptr));
}

// 节流的全部规则:没存过不等,窗口内等剩余时间,过了窗口不等。
TEST(PlayerStoreDirectEcs, KeyProgressDelayRule)
{
    using Clock = PlayerKeyProgressSaveComp::Clock;
    using namespace std::chrono_literals;
    const auto t0 = Clock::time_point{} + 1h;
    EXPECT_EQ(Clock::duration::zero(), key_progress_save::DelayUntilNextSave(Clock::time_point{}, t0));
    EXPECT_EQ(std::chrono::duration_cast<Clock::duration>(600ms), key_progress_save::DelayUntilNextSave(t0, t0 + 400ms));
    EXPECT_EQ(Clock::duration::zero(), key_progress_save::DelayUntilNextSave(t0, t0 + key_progress_save::kWindow));
}

// 不在调用方的栈上存盘;一个窗口内的多次请求合并成一次。
TEST(PlayerStoreDirectEcs, KeyProgressSaveRunsAfterTheCallerAndCoalesces)
{
    PlayerStoreDirectFixture f;
    const auto player = MakeClaimedPlayer();
    TouchHotRow(player);
    auto& loop = f.Loop();

    PlayerLifecycleSystem::RequestKeyProgressSave(player, "test");
    PlayerLifecycleSystem::RequestKeyProgressSave(player, "test");
    EXPECT_TRUE(f.sent.empty());

    loop.runAfter(0.05, [&loop] { loop.quit(); });
    loop.loop();

    EXPECT_EQ(1u, f.sent.size());
    EXPECT_FALSE(tlsEcs.actorRegistry.get<PlayerKeyProgressSaveComp>(player).armed);
}

// 旧路径上是空操作:每次存盘都要过 Kafka,不加这部分写量。
TEST(PlayerStoreDirectEcs, KeyProgressIsANoOpOnTheOldPath)
{
    ScopedPersistedPlayerCleanup cleanup;
    const auto player = MakeOnlinePlayer(kSessionAtExit);
    PlayerLifecycleSystem::RequestKeyProgressSave(player, "test");
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerKeyProgressSaveComp>(player));
}

// ── 身份不确认期间补存(PlayerLifecycleSystem::RunIdentityAtRiskSaves)──────────────────────────────────────
// 节点和 etcd 单边失联时,丢失上限由补存节奏决定:每秒一槽,玩家号 % 5 落在本秒的槽才存,每名玩家 5 秒一次。

namespace
{
constexpr uint64_t kIdentityAtRiskSlots = 5;
// 同 player_lifecycle.cpp 的 kIdentityRecoveryTailSec:身份恢复之后补存再跑的秒数。
constexpr uint64_t kIdentityRecoveryTailSeconds = 30;

// 注入探针会把补存节奏清零(从第 0 槽、未进入补存、不在恢复尾段算起);析构时清掉探针,未注入 = 不补存,不影响后面的用例。
struct ScopedNodeIdentityProbe
{
    explicit ScopedNodeIdentityProbe(std::function<bool()> probe)
    {
        PlayerLifecycleSystem::SetNodeIdentityProbe(std::move(probe));
    }
    ~ScopedNodeIdentityProbe() { PlayerLifecycleSystem::SetNodeIdentityProbe({}); }
};

// 代替 1 秒定时器走 seconds 秒。
void RunIdentityAtRiskSeconds(uint64_t seconds)
{
    for (uint64_t second = 0; second < seconds; ++second)
    {
        PlayerLifecycleSystem::RunIdentityAtRiskSaves();
    }
}

// 这个宿主没有登记入场身份,提交证据记不上(同 CommitReplacesSnapshotAndUnchangedSaveSkips),按身份已确认时的结果补上:
// 补上之后,没有改动的补存不发请求。
void MarkSnapshotCommitted(entt::entity player)
{
    auto& snapshot = tlsEcs.actorRegistry.get<PlayerLastPersistedSnapshotComp>(player);
    snapshot.committed_owner_epoch = kDirectEpoch;
    snapshot.committed_save_seq = 1;
}
} // namespace

TEST(PlayerStoreDirectEcs, UnconfirmedIdentitySavesEachPlayerOnceEveryFiveSeconds)
{
    PlayerStoreDirectFixture f;
    const auto player = MakeClaimedPlayer();
    ScopedNodeIdentityProbe identity([] { return false; });
    constexpr uint64_t ownSlot = kExitPlayerId % kIdentityAtRiskSlots;

    RunIdentityAtRiskSeconds(ownSlot);
    EXPECT_TRUE(f.sent.empty()) << "还没轮到这名玩家的槽";
    PlayerLifecycleSystem::RunIdentityAtRiskSaves();
    ASSERT_EQ(1u, f.sent.size()) << "轮到它的槽:存一次";
    EXPECT_FALSE(f.sent.front().request.release()) << "补存是在线存盘,不是退出释放";
    EXPECT_EQ(kDirectEpoch, f.sent.front().request.owner_epoch()) << "带实体当前的写权代次,由 go/db 的写权行围栏";
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);

    TouchHotRow(player); // 下一轮有脏行,存盘才真的发出去
    RunIdentityAtRiskSeconds(kIdentityAtRiskSlots - 1);
    EXPECT_TRUE(f.sent.empty()) << "同一名玩家 5 秒才轮到一次";
    PlayerLifecycleSystem::RunIdentityAtRiskSaves();
    EXPECT_EQ(1u, f.sent.size()) << "下一轮又存一次";
}

TEST(PlayerStoreDirectEcs, ConfirmedOrRemovedIdentityProbeAddsNoSaves)
{
    PlayerStoreDirectFixture f;
    MakeClaimedPlayer();
    {
        ScopedNodeIdentityProbe identity([] { return true; });
        RunIdentityAtRiskSeconds(2 * kIdentityAtRiskSlots);
        EXPECT_TRUE(f.sent.empty()) << "身份确认:只按定时存盘的节奏,不补存";
    }
    // 探针已清掉(停机时节点入口也这样做):IsNodeIdentityConfirmed 为假,但不再由节点身份管着,不能每 5 秒存全员。
    RunIdentityAtRiskSeconds(2 * kIdentityAtRiskSlots);
    EXPECT_TRUE(f.sent.empty());
}

TEST(PlayerStoreDirectEcs, IdentityAtRiskSavesSkipFrozenPlayers)
{
    PlayerStoreDirectFixture f;
    const auto player = MakeClaimedPlayer();
    ScopedNodeIdentityProbe identity([] { return false; });

    tlsEcs.actorRegistry.emplace<PlayerFrozenComp>(player);
    RunIdentityAtRiskSeconds(kIdentityAtRiskSlots);
    EXPECT_TRUE(f.sent.empty()) << "冻结中的实体在自己的交接流程里,补存不插一笔";
}

// 身份恢复之前发出的判死释放可能在恢复之后才落到写权行上(player-save-direct-commit.md §9 第 13 条):
// 补存按原节奏再跑 kIdentityRecoveryTailSeconds 秒,前一段只存有改动的,最后一轮没有改动也写一笔空行,由 go/db 核对写权还在。
TEST(PlayerStoreDirectEcs, RecoveredIdentityKeepsSavingForATailThenVerifiesTheClaim)
{
    PlayerStoreDirectFixture f;
    const auto player = MakeClaimedPlayer();
    bool confirmed = false;
    ScopedNodeIdentityProbe identity([&confirmed] { return confirmed; });
    constexpr uint64_t ownSlot = kExitPlayerId % kIdentityAtRiskSlots;

    RunIdentityAtRiskSeconds(ownSlot + 1);
    ASSERT_EQ(1u, f.sent.size()) << "身份不确认:轮到这名玩家的槽存一次";
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    MarkSnapshotCommitted(player);

    // 恢复后的前 5 秒、第 6 到 10 秒各轮到这名玩家一次。
    confirmed = true;
    RunIdentityAtRiskSeconds(kIdentityAtRiskSlots);
    EXPECT_TRUE(f.sent.empty()) << "尾段前一段只存有改动的";
    TouchHotRow(player);
    RunIdentityAtRiskSeconds(kIdentityAtRiskSlots);
    ASSERT_EQ(1u, f.sent.size()) << "尾段里有改动仍按补存节奏存:在途的释放落地后,下一笔改动一个补存间隔内被拒";
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    MarkSnapshotCommitted(player);

    RunIdentityAtRiskSeconds(kIdentityRecoveryTailSeconds - 3 * kIdentityAtRiskSlots);
    EXPECT_TRUE(f.sent.empty()) << "最后一轮之前没有改动不写";
    RunIdentityAtRiskSeconds(kIdentityAtRiskSlots);
    ASSERT_EQ(1u, f.sent.size()) << "尾段最后一轮:没有改动也写一笔,go/db 接受 = 写权还在,拒绝 = 已被围住";
    EXPECT_EQ(0, f.sent.front().request.rows_size()) << "没有改动时是零行的空写,只过写权行的围栏";
    EXPECT_FALSE(f.sent.front().request.release());
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);

    TouchHotRow(player);
    RunIdentityAtRiskSeconds(2 * kIdentityAtRiskSlots);
    EXPECT_TRUE(f.sent.empty()) << "尾段结束:回到定时存盘的节奏";
}

// 尾段最后一轮那一笔被拒(写权行已被恢复前在途的判死释放围住):实体按被废黜销毁,不在旧实体上接着玩。
TEST(PlayerStoreDirectEcs, RecoveryTailClaimCheckRejectedDestroysTheEntity)
{
    PlayerStoreDirectFixture f;
    const auto player = MakeClaimedPlayer();
    bool confirmed = false;
    ScopedNodeIdentityProbe identity([&confirmed] { return confirmed; });
    constexpr uint64_t ownSlot = kExitPlayerId % kIdentityAtRiskSlots;

    RunIdentityAtRiskSeconds(ownSlot + 1);
    ASSERT_EQ(1u, f.sent.size());
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    MarkSnapshotCommitted(player);

    confirmed = true;
    RunIdentityAtRiskSeconds(kIdentityRecoveryTailSeconds);
    ASSERT_EQ(1u, f.sent.size()) << "只有最后一轮那一笔";
    f.Reply(playerstore::SAVE_PLAYER_STALE_OWNER, kDirectEpoch + 1, 1);
    EXPECT_FALSE(tlsEcs.actorRegistry.valid(player));
    EXPECT_TRUE(f.sent.empty());
}

// ── 身份不确认期间续持有者存活租约(PlayerLifecycleSystem::RenewHolderLeasesAtRisk)────────────────────────────
// scene_manager 判死接管之前读 player:{id}:holder_lease。持有进程活着就每 3 秒续一次,键还在就不会被接管。

namespace
{
constexpr uint64_t kHolderLeaseSlots = 3;

// 把续租命令接到内存里(单测宿主没有玩家域 Redis);析构时恢复生产路径。
struct HolderLeaseCapture
{
    struct Renewal
    {
        Guid playerId;
        std::string instance;
    };
    std::vector<Renewal> renewals;
    bool sendSucceeds{true};

    HolderLeaseCapture()
    {
        PlayerLifecycleSystem::SetHolderLeaseSenderForTest([this](Guid playerId, const std::string& instance)
        {
            renewals.push_back({playerId, instance});
            return sendSucceeds;
        });
    }
    ~HolderLeaseCapture() { PlayerLifecycleSystem::SetHolderLeaseSenderForTest({}); }
};

// 代替 1 秒定时器走 seconds 秒。
void RenewHolderLeaseSeconds(uint64_t seconds)
{
    for (uint64_t second = 0; second < seconds; ++second)
    {
        PlayerLifecycleSystem::RenewHolderLeasesAtRisk();
    }
}
} // namespace

TEST(PlayerStoreDirectEcs, UnconfirmedIdentityRenewsTheHolderLeaseEveryThreeSeconds)
{
    PlayerStoreDirectFixture f;
    MakeClaimedPlayer();
    HolderLeaseCapture leases;
    ScopedNodeIdentityProbe identity([] { return false; });
    constexpr uint64_t ownSlot = kExitPlayerId % kHolderLeaseSlots;

    RenewHolderLeaseSeconds(ownSlot);
    EXPECT_TRUE(leases.renewals.empty()) << "还没轮到这名玩家的槽";
    PlayerLifecycleSystem::RenewHolderLeasesAtRisk();
    ASSERT_EQ(1u, leases.renewals.size()) << "轮到它的槽:续一次";
    EXPECT_EQ(kExitPlayerId, leases.renewals.front().playerId);
    EXPECT_EQ(GetNodeInfo().node_uuid(), leases.renewals.front().instance) << "值是本进程的实例号";

    RenewHolderLeaseSeconds(kHolderLeaseSlots - 1);
    EXPECT_EQ(1u, leases.renewals.size()) << "同一名玩家 3 秒才轮到一次";
    PlayerLifecycleSystem::RenewHolderLeasesAtRisk();
    EXPECT_EQ(2u, leases.renewals.size());
    EXPECT_TRUE(f.sent.empty()) << "续租不发存盘";
}

TEST(PlayerStoreDirectEcs, HolderLeaseCoversFrozenPlayersButNotAConfirmedOrUnprobedNode)
{
    PlayerStoreDirectFixture f;
    const auto player = MakeClaimedPlayer();
    HolderLeaseCapture leases;
    {
        bool confirmed = false;
        ScopedNodeIdentityProbe identity([&confirmed] { return confirmed; });
        // 冻结中的实体握着还没落定的状态,在它落定之前被判死接管同样会丢:续租不看可不可改。
        tlsEcs.actorRegistry.emplace<PlayerFrozenComp>(player);
        RenewHolderLeaseSeconds(kHolderLeaseSlots);
        EXPECT_EQ(1u, leases.renewals.size());

        confirmed = true;
        RenewHolderLeaseSeconds(2 * kHolderLeaseSlots);
        EXPECT_EQ(1u, leases.renewals.size()) << "身份确认:节点在 etcd 在册,判死的前提不成立,不写租约";
    }
    // 探针已清掉(停机时节点入口也这样做):不再由节点身份管着,不续。
    RenewHolderLeaseSeconds(2 * kHolderLeaseSlots);
    EXPECT_EQ(1u, leases.renewals.size());
}

TEST(PlayerStoreDirectEcs, HolderLeaseKeepsRetryingWhenRedisRefusesAndStopsOnceTheEntityIsGone)
{
    PlayerStoreDirectFixture f;
    MakeClaimedPlayer();
    HolderLeaseCapture leases;
    ScopedNodeIdentityProbe identity([] { return false; });

    leases.sendSucceeds = false; // 玩家域 Redis 没连上:每一轮照常再试,不因为失败停掉
    RenewHolderLeaseSeconds(2 * kHolderLeaseSlots);
    EXPECT_EQ(2u, leases.renewals.size());

    // 实体没了(退出存盘已提交、实体销毁)之后不再续:租约自然过期,别的节点才能认领。
    // 这里只把玩家表里的句柄换成无效句柄,不直接销毁实体:夹具析构时统一清场。
    tlsEcs.playerList[kExitPlayerId] = entt::null;
    RenewHolderLeaseSeconds(2 * kHolderLeaseSlots);
    EXPECT_EQ(2u, leases.renewals.size());
}

TEST(ExitPersistEcs, CancelExitOnReconnectRemovesBothMarkers)
{
    const auto player = MakeExitingPlayer(kSessionAtExit, kSessionAtExit);

    PlayerLifecycleSystem::CancelExitOnReconnect(player);

    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<UnregisterPlayer>(player));
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerExitIntentComp>(player)) << "与 UnregisterPlayer 成对摘";

    // 成对约定被破坏、只剩意图组件时同样收干净。
    tlsEcs.actorRegistry.emplace<PlayerExitIntentComp>(player);
    PlayerLifecycleSystem::CancelExitOnReconnect(player);
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerExitIntentComp>(player));
}

TEST(ExitPersistEcs, ReentryDiscardsExitingEntityOnlyWhenDeposed)
{
    {
        const auto player = MakeExitingPlayer(kSessionAtExit, kSessionAtExit);
        tlsEcs.actorRegistry.emplace<PlayerOwnerEpochComp>(player).epoch = 5;
        EXPECT_FALSE(PlayerLifecycleSystem::DiscardDeposedEntityOnReentry(player, 6))
            << "恰好 +1:落回本节点这一次自己铸的,照常复用";
        EXPECT_TRUE(tlsEcs.actorRegistry.valid(player));
        EXPECT_TRUE(PlayerLifecycleSystem::DiscardDeposedEntityOnReentry(player, 7));
        EXPECT_FALSE(tlsEcs.actorRegistry.valid(player)) << "中间有别的持有者:不存盘销毁,调用方重载";
        EXPECT_EQ(tlsEcs.playerList.count(kExitPlayerId), 0u);
    }
    {
        // 复审 ownership-minor:不带 UnregisterPlayer 的活僵尸(意图缺失分支保留的 / gate 崩溃没代发 ExitGame)
        // 同样不得在中间有别的持有者时被复用。
        const auto player = MakeOnlinePlayer(kNewerSession);
        tlsEcs.actorRegistry.emplace<PlayerOwnerEpochComp>(player).epoch = 5;
        EXPECT_FALSE(PlayerLifecycleSystem::DiscardDeposedEntityOnReentry(player, 6))
            << "活实体恰好 +1:落回本节点这一次自己铸的,照常复用";
        EXPECT_FALSE(PlayerLifecycleSystem::DiscardDeposedEntityOnReentry(player, 5)) << "同节点重连不铸造";
        EXPECT_TRUE(tlsEcs.actorRegistry.valid(player));
        EXPECT_TRUE(PlayerLifecycleSystem::DiscardDeposedEntityOnReentry(player, 7))
            << "活僵尸遇到 ≥2 跳:中间有别的持有者,不存盘销毁";
        EXPECT_FALSE(tlsEcs.actorRegistry.valid(player));
        EXPECT_EQ(tlsEcs.playerList.count(kExitPlayerId), 0u);
    }
    {
        const auto player = MakeOnlinePlayer(kNewerSession);
        EXPECT_FALSE(PlayerLifecycleSystem::DiscardDeposedEntityOnReentry(player, 9))
            << "缓存 epoch 缺失(按 0 = 未知):无从判断,照常复用";
        EXPECT_TRUE(tlsEcs.actorRegistry.valid(player));
    }
}

// ============================================================================
// 10. ExitRelease —— 断线释放标记 A1′ 与载入时核对交接资格 A2′(cross-zone-scene-travel.md §12.6.3 第二步 / 第三步):
//     exit_release_mark.h 的纯判定 + 两段 Lua 的关键片段 + 无 Redis 宿主里的 ECS 级接缝(M15)
// ============================================================================
#include "services/scene/player/system/exit_release_mark.h"

namespace erm = exit_release_mark;

namespace
{
// 一份"全部条件满足"的输入:原因 kClientDisconnect、未压制、没消费票据、没有在途交接、epoch 非 0、身份有效、开关开。
erm::ExitReleaseFacts WritableFacts()
{
    erm::ExitReleaseFacts facts;
    facts.featureEnabled = true;
    facts.entityValid = true;
    facts.hasIntent = true;
    facts.cause = ExitCause::kClientDisconnect;
    facts.ownerEpoch = 7;
    facts.identityValid = true;
    return facts;
}
} // namespace

// kAdmissionSuperseded 也写:标记只消费实体缓存的原 H,新世代的 CAS 已落地或撤销脚本已轮换时 CAS 回 -2(scene-enter-chain-residuals.md §16)。
TEST(ExitReleaseDecision, WritesForEveryReleaseCause)
{
    for (const auto cause : {ExitCause::kClientDisconnect, ExitCause::kNodeShutdown, ExitCause::kSceneDrain,
                             ExitCause::kAdmissionSuperseded})
    {
        auto facts = WritableFacts();
        facts.cause = cause;
        EXPECT_EQ(erm::DecideExitReleaseMark(facts), erm::ExitReleaseDecision::kWrite)
            << "cause=" << player_exit::ExitCauseName(cause);
    }
}

TEST(ExitReleaseDecision, ReleaseIdentityUnspecifiedCausesDoNotWrite)
{
    for (const auto cause : {ExitCause::kReleasedByTransfer, ExitCause::kIdentityConflict, ExitCause::kUnspecified,
                             ExitCause::kRoleTradeFrozen, ExitCause::kCount})
    {
        auto facts = WritableFacts();
        facts.cause = cause;
        EXPECT_EQ(erm::DecideExitReleaseMark(facts), erm::ExitReleaseDecision::kSkipCause)
            << "cause=" << player_exit::ExitCauseName(cause);
    }
}

TEST(ExitReleaseDecision, SuppressionIsCountedByItsFirstReason)
{
    auto facts = WritableFacts();
    facts.releaseMarkSuppressed = true;
    facts.suppressedBy = ExitCause::kReleasedByTransfer;
    EXPECT_EQ(erm::DecideExitReleaseMark(facts), erm::ExitReleaseDecision::kSkipSuppressedRelease);
    facts.suppressedBy = ExitCause::kIdentityConflict;
    EXPECT_EQ(erm::DecideExitReleaseMark(facts), erm::ExitReleaseDecision::kSkipSuppressedIdentity);
    facts.suppressedBy = ExitCause::kUnspecified;
    EXPECT_EQ(erm::DecideExitReleaseMark(facts), erm::ExitReleaseDecision::kSkipSuppressedUnspecified);
    facts.suppressedBy = ExitCause::kCount;
    EXPECT_EQ(erm::DecideExitReleaseMark(facts), erm::ExitReleaseDecision::kSkipSuppressedUnspecified)
        << "压制位置了却没记原因:按来源不明,仍然不写";
}

TEST(ExitReleaseDecision, MergeRecordsTheFirstSuppressor)
{
    PlayerExitIntentComp intent;
    intent.cause = ExitCause::kClientDisconnect;
    player_exit::MergeExitCause(intent, ExitCause::kNodeShutdown, false);
    EXPECT_EQ(intent.suppressedBy, ExitCause::kCount) << "不压制的合并不记原因";
    player_exit::MergeExitCause(intent, ExitCause::kReleasedByTransfer, /*devBypassSuppressesTransfer=*/true);
    player_exit::MergeExitCause(intent, ExitCause::kIdentityConflict, false);
    EXPECT_TRUE(intent.releaseMarkSuppressed);
    EXPECT_EQ(intent.suppressedBy, ExitCause::kReleasedByTransfer) << "记第一次触发压制的原因";
}

TEST(ExitReleaseDecision, ConsumedRelocateTicketDoesNotWrite)
{
    auto facts = WritableFacts();
    facts.cause = ExitCause::kSceneDrain;
    facts.relocateTicketConsumed = true;
    EXPECT_EQ(erm::DecideExitReleaseMark(facts), erm::ExitReleaseDecision::kSkipRelocate)
        << "票据被消费:这次的标记归改派负责(条件写,可能没写成;没生效要踢线时由待确认表兜底补写),A1′ 不得覆盖";
}

TEST(ExitReleaseDecision, EpochZeroOrInvalidEntityOrMissingIntentDoesNotWrite)
{
    auto facts = WritableFacts();
    facts.ownerEpoch = 0;
    EXPECT_EQ(erm::DecideExitReleaseMark(facts), erm::ExitReleaseDecision::kSkipEpochUnknown);

    facts = WritableFacts();
    facts.entityValid = false;
    EXPECT_EQ(erm::DecideExitReleaseMark(facts), erm::ExitReleaseDecision::kSkipEntityInvalid);

    facts = WritableFacts();
    facts.hasIntent = false;
    EXPECT_EQ(erm::DecideExitReleaseMark(facts), erm::ExitReleaseDecision::kSkipIntentMissing);
}

TEST(ExitReleaseDecision, ExitWinsOverIssuedHandoffDoesNotWrite)
{
    auto facts = WritableFacts();
    facts.handoffMarkInflight = true;
    EXPECT_EQ(erm::DecideExitReleaseMark(facts), erm::ExitReleaseDecision::kSkipHandoffInflight)
        << "M11:新标记会被在途的交接 EnterScene 用掉";
}

TEST(ExitReleaseDecision, UnconfirmedIdentityDoesNotWrite)
{
    auto facts = WritableFacts();
    facts.identityValid = false;
    EXPECT_EQ(erm::DecideExitReleaseMark(facts), erm::ExitReleaseDecision::kSkipIdentityConflict) << "M3";
}

TEST(ExitReleaseDecision, DisabledSwitchDoesNotWrite)
{
    auto facts = WritableFacts();
    facts.featureEnabled = false;
    EXPECT_EQ(erm::DecideExitReleaseMark(facts), erm::ExitReleaseDecision::kSkipDisabled) << "M14 回滚开关";
}

TEST(ExitReleaseDecision, SwitchParsing)
{
    EXPECT_TRUE(erm::ParseSwitch(nullptr, true)) << "未设置取默认值";
    EXPECT_FALSE(erm::ParseSwitch("", false));
    EXPECT_FALSE(erm::ParseSwitch("0", true));
    EXPECT_FALSE(erm::ParseSwitch("off", true));
    EXPECT_FALSE(erm::ParseSwitch("false", true));
    EXPECT_TRUE(erm::ParseSwitch("1", false));
    EXPECT_TRUE(erm::ParseSwitch("on", false));
    EXPECT_TRUE(erm::ParseSwitch("true", false));
    EXPECT_TRUE(erm::ParseSwitch("garbage", true)) << "不认识的值取默认值";
}

TEST(ExitReleaseDecision, NamesCoverEveryValue)
{
    for (std::size_t i = 0; i < erm::kExitReleaseDecisionCount; ++i)
    {
        EXPECT_STRNE(erm::ExitReleaseDecisionName(static_cast<erm::ExitReleaseDecision>(i)), "?");
    }
    EXPECT_STREQ(erm::ExitReleaseDecisionName(erm::ExitReleaseDecision::kCount), "?");
    for (std::size_t i = 0; i < erm::kFenceConfirmResultCount; ++i)
    {
        EXPECT_STRNE(erm::FenceConfirmResultName(static_cast<erm::FenceConfirmResult>(i)), "?");
    }
    EXPECT_STREQ(erm::FenceConfirmResultName(erm::FenceConfirmResult::kCount), "?");
}

TEST(ExitReleaseMarkWrite, ReplyClassification)
{
    using R = erm::MarkWriteResult;
    EXPECT_EQ(erm::ClassifyMarkWriteReply(erm::ReplyShape::kInteger, 1), R::kWritten);
    EXPECT_EQ(erm::ClassifyMarkWriteReply(erm::ReplyShape::kInteger, 0), R::kEpochMoved);
    EXPECT_EQ(erm::ClassifyMarkWriteReply(erm::ReplyShape::kInteger, -2), R::kSuperseded)
        << "原资格已被轮换(handoff_fence),与 owner_epoch 已推进分开计";
    EXPECT_EQ(erm::ClassifyMarkWriteReply(erm::ReplyShape::kInteger, -1), R::kFailed);
    EXPECT_EQ(erm::ClassifyMarkWriteReply(erm::ReplyShape::kInteger, 2), R::kFailed);
    EXPECT_EQ(erm::ClassifyMarkWriteReply(erm::ReplyShape::kNone, 1), R::kFailed) << "空应答:结果未知,计失败";
    EXPECT_EQ(erm::ClassifyMarkWriteReply(erm::ReplyShape::kError, 0), R::kFailed);
    EXPECT_EQ(erm::ClassifyMarkWriteReply(erm::ReplyShape::kOther, 1), R::kFailed);
}

TEST(ExitReleaseMarkWrite, LuaChecksOwnerEpochBeforeSet)
{
    const std::string lua = handoff_sql_barrier::kReleaseMarkLua;
    EXPECT_LT(lua.find("redis.call('GET',KEYS[1])~=ARGV[1]"), lua.find("redis.call('HSET'"));
    EXPECT_LT(lua.find("if raw~=ARGV[4] then return -2 end"), lua.find("redis.call('SET'"));
    EXPECT_NE(lua.find("sameholder(held,next)"), std::string::npos);
    EXPECT_NE(lua.find("held.k~='H'"), std::string::npos) << "A1′ / A2′ / 改派只消费缓存的原 H";
    EXPECT_NE(lua.find("'EX',ARGV[3]"), std::string::npos);
    EXPECT_EQ(lua.find("tonumber"), std::string::npos);
}

// 会话结束凭证的 CAS(location-release-binding.md §3.3,2026-10-23):原件来自 HGET 观察,H / F / R 都认,但同样先比 owner、
// 再比原件整字节,原件被轮换时 -2、一个字节都不写。行为(含迟到帧)在 CurrencyTest 真 Redis 与 Go 金样里验。
TEST(ExitReleaseMarkWrite, CredentialLuaCasOnObservedOriginalBeforeSet)
{
    const std::string lua = handoff_sql_barrier::kCredentialMarkLua;
    EXPECT_LT(lua.find("redis.call('GET',KEYS[1])~=ARGV[1]"), lua.find("redis.call('HSET'"));
    EXPECT_LT(lua.find("if raw~=ARGV[4] then return -2 end"), lua.find("redis.call('HSET'"));
    EXPECT_LT(lua.find("if raw~=ARGV[4] then return -2 end"), lua.find("redis.call('SET'"));
    EXPECT_NE(lua.find("sameholder(observed,next)"), std::string::npos) << "只能把观察到的那份资格转成 F,不得换持有者";
    EXPECT_NE(lua.find("next.k~='F'"), std::string::npos);
    EXPECT_EQ(lua.find("observed.k"), std::string::npos) << "原件状态 H / F / R 都认";
    EXPECT_EQ(lua.find("tonumber"), std::string::npos);
}

TEST(ExitReleaseFenceConfirm, DelayedConfirmOnlyPassesForOriginalRegisteredHolder)
{
    const std::string lua = handoff_sql_barrier::kConfirmFenceLua;
    EXPECT_NE(lua.find("redis.call('GET',KEYS[1])~=ARGV[1] or raw~=ARGV[2]"), std::string::npos);
    EXPECT_EQ(lua.find("redis.call('DEL'"), std::string::npos) << "登记已清mark，迟到A2仅核原H";
    EXPECT_NE(handoff_sql_barrier::kRegisterFenceLua.find("cmp(candidate.n,old.n)<=0"), std::string::npos);
    EXPECT_EQ(lua.find("tonumber"), std::string::npos);
}

// owner_epoch 为 0 的路由在角色登记就被拒(RoleAdmissionSystem::RequestEnter),走不到 A2′;万一走到,确认脚本也不认:
// 资格原件的 epoch 必须是非 0 整数(fence() 里 uint(e) 不带 zero),且必须等于 ARGV[1],否则 ERROR,
// 不会借 Redis 里当前持有者的身份。原来的 kLuaInheritClearUnknownEpoch("return -1")没有任何调用方,2026-12-05 删除。
TEST(ExitReleaseFenceConfirm, UnknownEpochCannotBorrowCurrentHolder)
{
    const std::string lua = handoff_sql_barrier::kConfirmFenceLua;
    EXPECT_NE(lua.find("expected.e~=ARGV[1]"), std::string::npos) << "只核对本轮登记那一代的资格原件";
    EXPECT_NE(lua.find("if not uint(e) or not uint(n,true)"), std::string::npos) << "资格原件的 epoch 不能是 0";
}

TEST(ExitReleaseFenceConfirm, ReplyClassification)
{
    using R = erm::FenceConfirmResult;
    EXPECT_EQ(erm::ClassifyFenceConfirmReply(erm::ReplyShape::kInteger, 0), R::kConfirmed);
    EXPECT_EQ(erm::ClassifyFenceConfirmReply(erm::ReplyShape::kInteger, -1), R::kStale);
    EXPECT_EQ(erm::ClassifyFenceConfirmReply(erm::ReplyShape::kError, 0), R::kReplyError);
    EXPECT_EQ(erm::ClassifyFenceConfirmReply(erm::ReplyShape::kOther, 0), R::kReplyError);
    EXPECT_EQ(erm::ClassifyFenceConfirmReply(erm::ReplyShape::kNone, 0), R::kReplyLost);

    EXPECT_TRUE(erm::IsFenceConfirmed(R::kConfirmed));
    EXPECT_FALSE(erm::IsFenceConfirmFailure(R::kConfirmed));
    EXPECT_FALSE(erm::IsFenceConfirmed(R::kStale)) << "-1 不是确认";
    EXPECT_FALSE(erm::IsFenceConfirmFailure(R::kStale)) << "-1 也不是失败:拒建实体、不重发";
    for (const auto unconfirmed : {R::kReplyError, R::kReplyLost})
    {
        EXPECT_FALSE(erm::IsFenceConfirmed(unconfirmed)) << erm::FenceConfirmResultName(unconfirmed);
        EXPECT_TRUE(erm::IsFenceConfirmFailure(unconfirmed)) << erm::FenceConfirmResultName(unconfirmed);
    }
}

// 确认脚本回不出 0 / -1 以外的整数。改版前"删了 / 留了"那套 1..4 曾被直接判成核对通过(cross-zone-scene-travel.md
// 「2026-12-07 A2′ 结果码收口与 M7 退役」);契约之外的整数一律未确认,按 ERROR 有上限重发,闸门不放行。
TEST(ExitReleaseFenceConfirm, IntegersOutsideTheConfirmContractAreNeverConfirmed)
{
    for (const int64_t value : {1, 2, 3, 4, 5, -2})
    {
        const auto result = erm::ClassifyFenceConfirmReply(erm::ReplyShape::kInteger, value);
        EXPECT_EQ(result, erm::FenceConfirmResult::kReplyError) << value;
        EXPECT_FALSE(erm::IsFenceConfirmed(result)) << value;
        EXPECT_TRUE(erm::IsFenceConfirmFailure(result)) << value;
    }
}

// 分类只认确认脚本实际会回的整数:脚本正文(去掉公共函数)里除 ERROR 外只有 return -1 与 return 0。
// 脚本加了新返回码这条先红,逼着同步改 ClassifyFenceConfirmReply 与闸门。
TEST(ExitReleaseFenceConfirm, ConfirmLuaReturnsOnlyZeroOrMinusOne)
{
    const std::string body =
        handoff_sql_barrier::kConfirmFenceLua.substr(std::strlen(handoff_sql_barrier::kFenceLuaHelpers));
    std::vector<std::string> integerReturns;
    for (auto pos = body.find("return "); pos != std::string::npos; pos = body.find("return ", pos + 1))
    {
        const auto begin = pos + std::strlen("return ");
        const auto value = body.substr(begin, body.find_first_of(" \n", begin) - begin);
        if (value.rfind("redis.error_reply(", 0) != 0)
        {
            integerReturns.push_back(value);
        }
    }
    EXPECT_EQ(integerReturns, (std::vector<std::string>{"-1", "0"}));
}

TEST(ExitReleaseFenceConfirm, GateHasThreeStates)
{
    using P = erm::FenceConfirmPhase;
    using G = erm::FenceConfirmGateDecision;
    // ctxEpoch 0 按构造到不了闸门(角色登记拒掉 owner_epoch 为 0 的路由);纯函数照旧 fail-closed(复审 ownership-major):
    // 没有针对 0 的确认就拒(确认脚本对 0 只回 ERROR,实际确认不了)。
    EXPECT_EQ(erm::DecideFenceConfirmGate(0, 0, P::kNone), G::kRefuse) << "旧版路由也没发过清理:fail-closed";
    EXPECT_EQ(erm::DecideFenceConfirmGate(0, 0, P::kConfirmed), G::kProceed);
    EXPECT_EQ(erm::DecideFenceConfirmGate(0, 0, P::kInFlight), G::kWait);
    EXPECT_EQ(erm::DecideFenceConfirmGate(0, 5, P::kConfirmed), G::kRefuse) << "针对 5 的确认不能冒充针对 0 的";
    EXPECT_EQ(erm::DecideFenceConfirmGate(5, 0, P::kConfirmed), G::kRefuse) << "针对 0 的确认不能冒充针对 5 的";
    EXPECT_EQ(erm::DecideFenceConfirmGate(5, 5, P::kConfirmed), G::kProceed);
    EXPECT_EQ(erm::DecideFenceConfirmGate(5, 5, P::kInFlight), G::kWait) << "EVAL 在途:暂存载入结果";
    EXPECT_EQ(erm::DecideFenceConfirmGate(5, 5, P::kRetryWait), G::kWait) << "失败待重发:暂存载入结果";
    EXPECT_EQ(erm::DecideFenceConfirmGate(5, 5, P::kNone), G::kRefuse) << "没发过:fail-closed";
    EXPECT_EQ(erm::DecideFenceConfirmGate(6, 5, P::kConfirmed), G::kRefuse)
        << "只认本 ctx.ownerEpoch 的那一次,别的 epoch 的确认不能冒充(M2)";
}

TEST(ExitReleaseFenceConfirm, RetryIsBoundedByAttemptsAndDeadline)
{
    using namespace std::chrono_literals;
    EXPECT_FALSE(erm::IsFenceConfirmExhausted(1, 0ms));
    EXPECT_FALSE(erm::IsFenceConfirmExhausted(erm::kFenceConfirmMaxAttempts - 1, 4999ms));
    EXPECT_TRUE(erm::IsFenceConfirmExhausted(erm::kFenceConfirmMaxAttempts, 0ms)) << "次数上限";
    EXPECT_TRUE(erm::IsFenceConfirmExhausted(1, erm::kFenceConfirmDeadline)) << "截止时刻";
    EXPECT_EQ(erm::FenceConfirmRetryDelay(1), 250ms);
    EXPECT_EQ(erm::FenceConfirmRetryDelay(2), 500ms);
    EXPECT_EQ(erm::FenceConfirmRetryDelay(3), 1000ms);
    EXPECT_EQ(erm::FenceConfirmRetryDelay(9), 1000ms) << "退避封顶";
}

// ── ECS 级接缝(M15):宿主里没有玩家域 Redis(tlsPlayerRedis 未连接)──
namespace
{
constexpr Guid kReleasePlayerId = 950200002;

// 在待入场表里放一条"新载入"上下文(session 0:不预登记会话、不回 tip,只看闸门)。
void RegisterPendingEnter(uint64_t ownerEpoch)
{
    tlsEcs.Clear();
    SessionMap().clear();
    auto& pending = PlayerLifecycleSystem::GetPendingEnterMap();
    pending.clear();
    PlayerEnterContext ctx;
    ctx.ownerEpoch = ownerEpoch;
    SetFixtureAdmission(ctx);
    pending[kReleasePlayerId] = ctx;
}
} // namespace

TEST(ExitReleaseEcs, ConvergedExitWithoutRedisCountsFailedAndLeavesNothingInFlight)
{
    // M15:无 Redis 宿主里 A1′ 判定为写后必须走"写不成"分支、不增加在途计数;实体照常销毁。
    PlayerLifecycleSystem::SetNodeIdentityProbe([] { return true; });
    const auto player = MakeExitingPlayer(kSessionAtExit, kSessionAtExit);
    tlsEcs.actorRegistry.emplace<PlayerOwnerEpochComp>(player).epoch = 5;
    PlayerAllData landed;
    ASSERT_TRUE(MarshalAsSaved(player, landed));
    const auto before = exit_release_stats::Read();

    PlayerLifecycleSystem::HandlePlayerAsyncSaved(kExitPlayerId, landed);

    const auto after = exit_release_stats::Read();
    PlayerLifecycleSystem::SetNodeIdentityProbe({});
    EXPECT_FALSE(tlsEcs.actorRegistry.valid(player));
    const auto attempted = static_cast<std::size_t>(erm::ExitReleaseDecision::kWrite);
    EXPECT_EQ(after.decisions[attempted], before.decisions[attempted] + 1) << "条件都满足,判定为写";
    EXPECT_EQ(after.failed, before.failed + 1) << "zone Redis 不可用:计 failed,不重试";
    EXPECT_EQ(PlayerLifecycleSystem::ExitReleaseMarksInFlight(), 0u);
}

TEST(ExitReleaseEcs, UnconfirmedIdentityOnExitSkipsTheMark)
{
    PlayerLifecycleSystem::SetNodeIdentityProbe({}); // 未注入 = 身份不确认
    const auto player = MakeExitingPlayer(kSessionAtExit, kSessionAtExit);
    tlsEcs.actorRegistry.emplace<PlayerOwnerEpochComp>(player).epoch = 5;
    PlayerAllData landed;
    ASSERT_TRUE(MarshalAsSaved(player, landed));
    const auto before = exit_release_stats::Read();

    PlayerLifecycleSystem::HandlePlayerAsyncSaved(kExitPlayerId, landed);

    const auto after = exit_release_stats::Read();
    EXPECT_FALSE(tlsEcs.actorRegistry.valid(player));
    const auto skip = static_cast<std::size_t>(erm::ExitReleaseDecision::kSkipIdentityConflict);
    EXPECT_EQ(after.decisions[skip], before.decisions[skip] + 1);
    EXPECT_EQ(after.failed, before.failed) << "不写就不会有失败";
}

// ── 存盘直接提交 TiDB:载入。认领结果接进和 Redis 载入同一个入口,闸门照旧 ──────────────────────────────

// 认领带的是待入场上下文里的代次和本进程的世代。
TEST(PlayerStoreDirectEcs, RequestLoadClaimsWithThePendingEpoch)
{
    PlayerStoreDirectFixture f;
    RegisterPendingEnter(/*ownerEpoch=*/5);

    PlayerLifecycleSystem::RequestPlayerLoad(kReleasePlayerId);

    EXPECT_TRUE(PlayerLifecycleSystem::HasPendingPlayerLoad(kReleasePlayerId));
    ASSERT_EQ(1u, f.sentClaims.size());
    EXPECT_EQ(kReleasePlayerId, f.sentClaims.front().request.player_id());
    EXPECT_EQ(5u, f.sentClaims.front().request.owner_epoch());
    EXPECT_EQ(persist_schema::kPersistSchemaGen, f.sentClaims.front().request.binary_schema_gen());
}

// 写权行不存在:不造空档,这次入场失败。
TEST(PlayerStoreDirectEcs, ClaimRefusalFailsTheEntry)
{
    PlayerStoreDirectFixture f;
    RegisterPendingEnter(/*ownerEpoch=*/5);
    PlayerLifecycleSystem::RequestPlayerLoad(kReleasePlayerId);

    playerstore::LoadAndClaimResponse refused;
    refused.set_result(playerstore::LOAD_AND_CLAIM_NO_OWNER);
    f.ReplyClaim(refused);

    EXPECT_FALSE(PlayerLifecycleSystem::HasPendingPlayerLoad(kReleasePlayerId));
    EXPECT_EQ(PlayerLifecycleSystem::GetPendingEnterMap().count(kReleasePlayerId), 0u);
    EXPECT_EQ(tlsEcs.playerList.count(kReleasePlayerId), 0u);
}

// 把认领被拒时的上报接到内存里(单测宿主没有玩家域 Redis);析构时恢复生产路径。
struct StoreObservedReportCapture
{
    std::vector<std::pair<Guid, uint64_t>> reports;

    StoreObservedReportCapture()
    {
        PlayerLifecycleSystem::SetStoreObservedOwnerEpochSenderForTest([this](Guid playerId, uint64_t rowOwnerEpoch)
        {
            reports.emplace_back(playerId, rowOwnerEpoch);
        });
    }
    ~StoreObservedReportCapture() { PlayerLifecycleSystem::SetStoreObservedOwnerEpochSenderForTest({}); }
};

// 认领被拒时把写权行的代次报给 scene_manager,它下一次铸造越过这个值(player-save-direct-commit.md §9 第 8 条第三款:
// 玩家域 Redis 回退、铸造的墙钟又落后时,不报就会一直铸出被拒的代次)。STALE_OWNER 报库里更大的代次,NOT_HOLDER 报同一代次;
// 没有写权行、世代太新、请求不合法,以及不带写权行代次的拒绝都不报。报不报,这次入场都照旧失败,不再认领。
TEST(PlayerStoreDirectEcs, RefusedClaimReportsTheRowOwnerEpochToSceneManager)
{
    StoreObservedReportCapture capture;
    const auto refuseClaim = [](playerstore::LoadAndClaimResult result, uint64_t rowOwnerEpoch)
    {
        PlayerStoreDirectFixture f;
        RegisterPendingEnter(/*ownerEpoch=*/5);
        PlayerLifecycleSystem::RequestPlayerLoad(kReleasePlayerId);
        playerstore::LoadAndClaimResponse refused;
        refused.set_result(result);
        refused.set_owner_epoch(rowOwnerEpoch);
        f.ReplyClaim(refused);
        const std::string& name = playerstore::LoadAndClaimResult_Name(result);
        EXPECT_EQ(PlayerLifecycleSystem::GetPendingEnterMap().count(kReleasePlayerId), 0u) << name << ": 这次入场失败";
        EXPECT_TRUE(f.sentClaims.empty()) << name << ": 路由没给更大的代次,不再认领";
    };

    refuseClaim(playerstore::LOAD_AND_CLAIM_STALE_OWNER, 9);
    ASSERT_EQ(1u, capture.reports.size());
    EXPECT_EQ(kReleasePlayerId, capture.reports.back().first);
    EXPECT_EQ(9u, capture.reports.back().second) << "报写权行的代次,不是路由给的 5";

    refuseClaim(playerstore::LOAD_AND_CLAIM_NOT_HOLDER, 5);
    ASSERT_EQ(2u, capture.reports.size());
    EXPECT_EQ(5u, capture.reports.back().second) << "同代次归了别的实例:下一次铸造也要越过它";

    refuseClaim(playerstore::LOAD_AND_CLAIM_NO_OWNER, 0);
    refuseClaim(playerstore::LOAD_AND_CLAIM_SCHEMA_TOO_NEW, 9);
    refuseClaim(playerstore::LOAD_AND_CLAIM_INVALID, 9);
    refuseClaim(playerstore::LOAD_AND_CLAIM_STALE_OWNER, 0);
    EXPECT_EQ(2u, capture.reports.size()) << "其余拒绝不报,不带写权行代次的也不报";
}

// 拼回来的消息带上元数据:身份校验靠 player_id,序号播种靠 last_save_seq,加载世代靠 persist_schema_gen。
// 闸门还在等 A2′ 时暂存,正好看得到交给载入入口的那份。播种的状态这时不能回收。
TEST(PlayerStoreDirectEcs, ClaimFillsTheMetadataBackIntoTheLoad)
{
    PlayerStoreDirectFixture f;
    RegisterPendingEnter(/*ownerEpoch=*/5);
    PlayerLifecycleSystem::BeginFenceConfirm(kReleasePlayerId);
    PlayerLifecycleSystem::RequestPlayerLoad(kReleasePlayerId);

    player_database hot;
    hot.mutable_level_component()->set_level(9);
    playerstore::LoadAndClaimResponse claimed;
    claimed.set_result(playerstore::LOAD_AND_CLAIM_CLAIMED);
    claimed.set_storage_id(3);
    claimed.set_owner_epoch(5);
    claimed.set_save_seq(77);
    claimed.set_schema_gen(persist_schema::kPersistSchemaGen);
    auto* row = claimed.add_rows();
    row->set_kind(playerstore::PLAYER_STORE_KIND_CHARACTER);  // 等级所在的行(player-save-direct-commit.md §1.1)
    row->set_payload(hot.SerializeAsString());
    f.ReplyClaim(claimed);

    auto& pending = PlayerLifecycleSystem::GetPendingEnterMap();
    ASSERT_EQ(pending.count(kReleasePlayerId), 1u);
    ASSERT_NE(pending.at(kReleasePlayerId).fenceConfirm.stashedLoad, nullptr);
    const auto& load = *pending.at(kReleasePlayerId).fenceConfirm.stashedLoad;
    EXPECT_EQ(kReleasePlayerId, load.player_database_data().player_id());
    EXPECT_EQ(77u, load.last_save_seq());
    EXPECT_EQ(persist_schema::kPersistSchemaGen, load.player_database_data().persist_schema_gen());
    EXPECT_EQ(9u, load.player_database_data().level_component().level());

    EXPECT_NE(PlayerStoreClient::SubmitResult::kNotSeeded,
              PlayerLifecycleSystem::PlayerStore().Submit(kReleasePlayerId, {}, {}, nullptr));
}

// 认领成功,这次载入却拒建实体:本节点不再持有这名玩家。写权行还停在「本次代次、本实例、released=0」,
// 先发一笔不带数据行的释放(player-save-direct-commit.md §5.4、§9 第 8 条第一款),落定后播种的状态回收。
TEST(PlayerStoreDirectEcs, ClaimedButRefusedEntryReleasesThenForgetsTheSeed)
{
    PlayerStoreDirectFixture f;
    RegisterPendingEnter(/*ownerEpoch=*/5);
    PlayerLifecycleSystem::RequestPlayerLoad(kReleasePlayerId);

    playerstore::LoadAndClaimResponse claimed;
    claimed.set_result(playerstore::LOAD_AND_CLAIM_CLAIMED);
    claimed.set_storage_id(3);
    claimed.set_owner_epoch(5);
    claimed.set_save_seq(1);
    f.ReplyClaim(claimed);

    EXPECT_EQ(PlayerLifecycleSystem::GetPendingEnterMap().count(kReleasePlayerId), 0u) << "没有针对这一代的 A2′:拒建实体";
    EXPECT_EQ(tlsEcs.playerList.count(kReleasePlayerId), 0u);
    ASSERT_EQ(1u, f.sent.size());
    const playerstore::SavePlayerRequest release = f.sent.front().request;
    EXPECT_TRUE(release.release());
    EXPECT_EQ(0, release.rows_size()) << "不带数据行";
    EXPECT_EQ(3u, release.storage_id());
    EXPECT_EQ(5u, release.owner_epoch());
    EXPECT_GT(release.save_seq(), 1u);
    EXPECT_TRUE(PlayerLifecycleSystem::PlayerStore().HasUnsettled(kReleasePlayerId)) << "在途期间认领、停机排空都等它";

    f.Reply(playerstore::SAVE_PLAYER_COMMITTED, 5, release.save_seq());
    EXPECT_FALSE(PlayerLifecycleSystem::PlayerStore().HasUnsettled(kReleasePlayerId));
    EXPECT_EQ(PlayerStoreClient::SubmitResult::kNotSeeded,
              PlayerLifecycleSystem::PlayerStore().Submit(kReleasePlayerId, {}, {}, nullptr)) << "落定后状态回收";
    EXPECT_TRUE(f.sent.empty()) << "只发这一笔";
}

// 新旧版本混跑,走生产接线(MakePlayerStoreOptions 的 carriedBytes):更新版本在等级那一行里写了本二进制不认识的
// 顶层字段,还多写了一种本二进制不认识的行。认领照常成功;不认识的字段不进内存,本二进制改了等级再存,
// 写回去的那一行里它还在;不认识的那种行不读也不写。接线漏了的话,这里写回去的行就只剩等级。
TEST(PlayerStoreDirectEcs, ClaimCarriesWhatThisBuildDoesNotKnowBackIntoItsRow)
{
    PlayerStoreDirectFixture f;
    RegisterPendingEnter(/*ownerEpoch=*/5);
    PlayerLifecycleSystem::BeginFenceConfirm(kReleasePlayerId);
    PlayerLifecycleSystem::RequestPlayerLoad(kReleasePlayerId);

    player_database newer;
    newer.mutable_level_component()->set_level(9);
    newer.GetReflection()->MutableUnknownFields(&newer)->AddVarint(9999, 100);
    playerstore::LoadAndClaimResponse claimed;
    claimed.set_result(playerstore::LOAD_AND_CLAIM_CLAIMED);
    claimed.set_storage_id(3);
    claimed.set_owner_epoch(5);
    claimed.set_save_seq(77);
    claimed.set_schema_gen(persist_schema::kPersistSchemaGen + 1);
    auto* row = claimed.add_rows();
    row->set_kind(playerstore::PLAYER_STORE_KIND_CHARACTER);
    row->set_payload(newer.SerializeAsString());
    auto* newerKind = claimed.add_rows();
    newerKind->set_kind(static_cast<playerstore::PlayerStoreKind>(player_store_rows::kKindCount + 3));
    newerKind->set_payload("a row only a newer build can read");
    f.ReplyClaim(claimed);

    auto& pending = PlayerLifecycleSystem::GetPendingEnterMap();
    ASSERT_EQ(pending.count(kReleasePlayerId), 1u);
    ASSERT_NE(pending.at(kReleasePlayerId).fenceConfirm.stashedLoad, nullptr);
    const auto& loaded = pending.at(kReleasePlayerId).fenceConfirm.stashedLoad->player_database_data();
    EXPECT_EQ(9u, loaded.level_component().level());
    EXPECT_EQ(persist_schema::kPersistSchemaGen + 1, loaded.persist_schema_gen()) << "加载世代取库里的,存盘世代不低于它";
    EXPECT_TRUE(loaded.GetReflection()->GetUnknownFields(loaded).empty()) << "行里不认识的顶层字段不进内存";

    player_database changed;
    changed.mutable_level_component()->set_level(10);
    player_store_rows::KindBytes rows;
    std::string error;
    ASSERT_TRUE(player_store_rows::ProjectPlayer(changed, rows, error)) << error;
    ASSERT_EQ(PlayerStoreClient::SubmitResult::kAccepted,
              PlayerLifecycleSystem::PlayerStore().Submit(kReleasePlayerId, rows, {}, nullptr));
    ASSERT_EQ(1u, f.sent.size());
    const auto& request = f.sent.front().request;
    bool sawCharacter = false;
    for (const auto& written : request.rows())
    {
        EXPECT_TRUE(player_store_rows::IsDataKind(static_cast<std::size_t>(written.kind()))) << "不认识的那种行不写";
        if (written.kind() != playerstore::PLAYER_STORE_KIND_CHARACTER)
        {
            continue;
        }
        sawCharacter = true;
        player_database reread;
        ASSERT_TRUE(reread.ParseFromString(written.payload()));
        EXPECT_EQ(10u, reread.level_component().level());
        const auto& unknown = reread.GetReflection()->GetUnknownFields(reread);
        ASSERT_EQ(1, unknown.field_count()) << "更新版本写在这一行里的字段要原样带回";
        EXPECT_EQ(9999, unknown.field(0).number());
        EXPECT_EQ(100u, unknown.field(0).varint());
    }
    EXPECT_TRUE(sawCharacter);
}

TEST(ExitReleaseEcs, LoadWithoutConfirmForItsEpochIsRefused)
{
    // 闸门 fail-closed:ctx.ownerEpoch 非 0 却没有针对它的 A2′(没调 BeginFenceConfirm)→ 拒建实体。
    RegisterPendingEnter(/*ownerEpoch=*/5);
    const auto before = exit_release_stats::Read();

    PlayerLifecycleSystem::HandlePlayerAsyncLoaded(kReleasePlayerId, IdentifiedPlayerLoadData(kReleasePlayerId));

    EXPECT_EQ(PlayerLifecycleSystem::GetPendingEnterMap().count(kReleasePlayerId), 0u) << "待入场条目已擦掉";
    EXPECT_EQ(tlsEcs.playerList.count(kReleasePlayerId), 0u) << "没有建实体";
    EXPECT_EQ(exit_release_stats::Read().fenceConfirmRefused, before.fenceConfirmRefused + 1);
}

TEST(ExitReleaseEcs, RouteWithoutOwnerEpochStillWaitsForTheConfirm)
{
    // owner_epoch 为 0 的待入场条目按构造不会出现(角色登记拒掉,RoleAdmissionSystem::RequestEnter);这里绕过登记
    // 直接放一条,守住纵深防御:没有针对 0 的确认就拒建实体,发出去的确认脚本对 0 只回 ERROR、确认不了。
    // (复审 ownership-major:旧版路由以前跳过 A2′、闸门直接放行,上一任的 A1′ 标记因此存活。)
    RegisterPendingEnter(/*ownerEpoch=*/0);
    const auto before = exit_release_stats::Read();
    PlayerLifecycleSystem::HandlePlayerAsyncLoaded(kReleasePlayerId, IdentifiedPlayerLoadData(kReleasePlayerId));
    EXPECT_EQ(PlayerLifecycleSystem::GetPendingEnterMap().count(kReleasePlayerId), 0u) << "没发过清理:拒建实体";
    EXPECT_EQ(tlsEcs.playerList.count(kReleasePlayerId), 0u);
    EXPECT_EQ(exit_release_stats::Read().fenceConfirmRefused, before.fenceConfirmRefused + 1);

    RegisterPendingEnter(/*ownerEpoch=*/0);
    PlayerLifecycleSystem::BeginFenceConfirm(kReleasePlayerId);
    auto& pending = PlayerLifecycleSystem::GetPendingEnterMap();
    ASSERT_EQ(pending.count(kReleasePlayerId), 1u);
    const auto& state = pending.at(kReleasePlayerId).fenceConfirm;
    EXPECT_EQ(state.targetEpoch, 0u) << "针对 owner_epoch 0 的那一次确认(实际确认不了,见 UnknownEpochCannotBorrowCurrentHolder)";
    EXPECT_EQ(state.phase, erm::FenceConfirmPhase::kRetryWait) << "照样发了(zone Redis 不可用 = 失败,等重发)";
    EXPECT_EQ(state.attemptsSent, 1u);
    PlayerLifecycleSystem::HandlePlayerAsyncLoaded(kReleasePlayerId, IdentifiedPlayerLoadData(kReleasePlayerId));
    ASSERT_EQ(pending.count(kReleasePlayerId), 1u) << "等清理期间保留载入结果,不建实体";
    EXPECT_NE(pending.at(kReleasePlayerId).fenceConfirm.stashedLoad, nullptr);
    EXPECT_EQ(tlsEcs.playerList.count(kReleasePlayerId), 0u);
}

TEST(ExitReleaseEcs, FailingConfirmKeepsTheLoadThenRefusesWhenExhausted)
{
    RegisterPendingEnter(/*ownerEpoch=*/5);
    PlayerLifecycleSystem::BeginFenceConfirm(kReleasePlayerId);
    {
        auto& pending = PlayerLifecycleSystem::GetPendingEnterMap();
        ASSERT_EQ(pending.count(kReleasePlayerId), 1u) << "首发失败不拒绝";
        const auto& state = pending.at(kReleasePlayerId).fenceConfirm;
        EXPECT_NE(state.lifecycle, 0u);
        EXPECT_EQ(state.targetEpoch, 5u);
        EXPECT_EQ(state.phase, erm::FenceConfirmPhase::kRetryWait) << "zone Redis 不可用 = 失败,等重发";
        EXPECT_EQ(state.attemptsSent, 1u);
    }

    PlayerLifecycleSystem::HandlePlayerAsyncLoaded(kReleasePlayerId, IdentifiedPlayerLoadData(kReleasePlayerId));
    {
        auto& pending = PlayerLifecycleSystem::GetPendingEnterMap();
        ASSERT_EQ(pending.count(kReleasePlayerId), 1u) << "等重发期间保留载入结果(M10)";
        EXPECT_NE(pending.at(kReleasePlayerId).fenceConfirm.stashedLoad, nullptr);
        EXPECT_EQ(tlsEcs.playerList.count(kReleasePlayerId), 0u);
    }

    const auto before = exit_release_stats::Read();
    // 每次重发都失败,第 kFenceConfirmMaxAttempts 次失败后拒绝。原来靠重连补发忽略退避来连发;重连补发已删(R14),
    // 重发只在条目自己的重试时刻之后发生,所以注入合成时刻:第 i 次失败后的退避是 FenceConfirmRetryDelay(i),
    // 取「现在 + 这段退避」。条目的 nextRetryAt = 失败当刻 + 同一段退避,失败当刻不晚于这里的现在,必然已到;
    // 离首发最多约 1s,碰不到 5s 的截止,耗尽来自次数上限。
    for (uint32_t i = 1; i < erm::kFenceConfirmMaxAttempts; ++i)
    {
        PlayerLifecycleSystem::RetryFenceConfirms(erm::Clock::now() + erm::FenceConfirmRetryDelay(i));
    }
    EXPECT_EQ(PlayerLifecycleSystem::GetPendingEnterMap().count(kReleasePlayerId), 0u) << "重发耗尽:拒建实体";
    EXPECT_EQ(tlsEcs.playerList.count(kReleasePlayerId), 0u);
    EXPECT_EQ(exit_release_stats::Read().fenceConfirmRefused, before.fenceConfirmRefused + 1);
}

// ============================================================================
// 11. EnterSceneReply —— EnterScene 应答按 correlation_id 分发(player_lifecycle.h 的 enter_scene_reply、
//     PlayerLifecycleSystem::DispatchEnterSceneReply):纯函数 Classify / IsSuspiciousUnmatched,
//     加无 Redis 宿主里的 ECS 级接缝 —— 外来应答不得变成交接证据、§11.2 的 18 链不断、
//     旧版 scene_manager(不回显,号为 0)退回今天按 player_id 的行为。
// ============================================================================
#include "proto/scene_manager/scene_manager_service.pb.h"
#include "network/node_utils.h" // 节点身份由测试宿主安装,不属于线程 ECS 上下文
#include "time/system/time.h"   // TimeSystem::NowMillisecondsUTC:在途换图组件的 sentAtMs
#include "thread_context/node_context_manager.h" // 假 scene_manager 节点(StartTravelHandoff 的 SM 预检)
#include "core/network/grpc_client_runtime.h"       // 假 scene_manager 节点的通道:MuduoGrpcChannelPtr / muduo_grpc::Channel / EventLoop

namespace esr = enter_scene_reply;

TEST(EnterSceneReplyRoute, HandoffTagMatch)
{
    EXPECT_EQ(esr::Classify(42, true, 42, false, 0), esr::Route::kTravelHandoff);
}

TEST(EnterSceneReplyRoute, ForeignTagDuringHandoffIsUnmatched)
{
    EXPECT_EQ(esr::Classify(41, true, 42, false, 0), esr::Route::kUnmatched) << "上一代 / 别的请求的号";
    EXPECT_EQ(esr::Classify(7, true, 0, false, 0), esr::Route::kUnmatched)
        << "交接的 EnterScene 还没发(号 0):任何应答都不可能是它的";
}

TEST(EnterSceneReplyRoute, SceneChangeTagDuringHandoffIsDropped)
{
    EXPECT_EQ(esr::Classify(9, true, 42, true, 9), esr::Route::kSceneChangeDuringHandoff)
        << "按构造不可达的共存:丢弃,不走普通换图分支(否则交接中会补一条失败 tip)";
}

TEST(EnterSceneReplyRoute, UncorrelatedDuringHandoffFallsBackOnlyAfterSend)
{
    EXPECT_EQ(esr::Classify(0, true, 42, false, 0), esr::Route::kLegacyTravelHandoff) << "旧版 SM:退回按 player_id";
    EXPECT_EQ(esr::Classify(0, true, 42, true, 9), esr::Route::kLegacyTravelHandoff);
    EXPECT_EQ(esr::Classify(0, true, 0, false, 0), esr::Route::kUnmatched)
        << "旧版 SM 下也要求交接的 EnterScene 已经发出:SET 在途窗口里的应答不是它的";
}

TEST(EnterSceneReplyRoute, SceneChangeTagMatch)
{
    EXPECT_EQ(esr::Classify(9, false, 0, true, 9), esr::Route::kSceneChange);
    EXPECT_EQ(esr::Classify(8, false, 0, true, 9), esr::Route::kUnmatched) << "上一条换图的迟到应答";
    EXPECT_EQ(esr::Classify(5, false, 0, true, 0), esr::Route::kUnmatched);
}

TEST(EnterSceneReplyRoute, UncorrelatedSceneChangeFallsBack)
{
    EXPECT_EQ(esr::Classify(0, false, 0, true, 9), esr::Route::kLegacySceneChange) << "旧版 SM:§11.2 的 18 链不断";
}

TEST(EnterSceneReplyRoute, NoWaiter)
{
    EXPECT_EQ(esr::Classify(0, false, 0, false, 0), esr::Route::kNoWaiter);
    EXPECT_EQ(esr::Classify(5, false, 0, false, 0), esr::Route::kNoWaiter);
}

TEST(EnterSceneReplyRoute, SuspiciousUnmatched)
{
    EXPECT_FALSE(esr::IsSuspiciousUnmatched(esr::Route::kUnmatched, false, false, false))
        << "路由先到之后才到的纯成功迟到应答是常态,不计数";
    EXPECT_TRUE(esr::IsSuspiciousUnmatched(esr::Route::kUnmatched, false, true, false)) << "拒绝";
    EXPECT_TRUE(esr::IsSuspiciousUnmatched(esr::Route::kUnmatched, false, false, true)) << "重定向";
    EXPECT_TRUE(esr::IsSuspiciousUnmatched(esr::Route::kUnmatched, true, false, false)) << "发生在交接期间";
    EXPECT_TRUE(esr::IsSuspiciousUnmatched(esr::Route::kSceneChangeDuringHandoff, false, false, false));
    EXPECT_FALSE(esr::IsSuspiciousUnmatched(esr::Route::kNoWaiter, true, true, true));
    EXPECT_FALSE(esr::IsSuspiciousUnmatched(esr::Route::kTravelHandoff, true, true, true));
}

TEST(EnterSceneReplyRoute, RouteNamesCoverEveryValue)
{
    for (std::size_t i = 0; i < esr::kRouteCount; ++i)
    {
        EXPECT_STRNE(esr::RouteName(static_cast<esr::Route>(i)), "?") << "route=" << i;
    }
    EXPECT_STREQ(esr::RouteName(esr::Route::kCount), "?") << "越界不能读出数组外";
}

// ── ECS 级接缝:直接驱动 PlayerLifecycleSystem::DispatchEnterSceneReply ──
// 宿主里没有玩家域 Redis(tlsPlayerRedis 未连接),除 ScopedFakeSceneManagerNode 存活期间(夹具自带 EventLoop)外也没有 EventLoop:ResolveTravelOutcome 判不清就保持冻结、
// 计 verify_deferred,欠下的核实由 1s 冻结扫描重做。所以"应答进了交接裁决"的可观察结果是证据被记下 + verify_deferred +1。
// 例外:用了 ScopedFakeSceneManagerNode 的用例,夹具在测试线程自建 EventLoop,期间统计 / 冻结上限定时器会挂到它上面;
// 控制它们的 static thread_local armed 置位后不复位,之后的用例即使有 loop 也不会再挂。现有用例都不依赖这些定时器。
namespace
{
constexpr uint32_t kReplyTestZone = 7;
constexpr uint32_t kReplyTargetZone = 8;
constexpr uint32_t kSmErrSomeRejection = 5; // 任意非 18 的 scene_manager 错误码

// 在线玩家 + 本节点 zone + "盘上已是同一份"(SavePlayer 走快路径,不碰 Redis)。
// zone 由每例开始前的监听器清零,与 tlsEcs.Clear() 无关;这里显式设置本用例身份。
// StartTravelHandoff 对 targetZoneId == 0 直接拒绝。
bool MakeReplyTestPlayer(entt::entity& player)
{
    player = MakeOnlinePlayer(kSessionAtExit);
    auto& original = tlsEcs.actorRegistry.emplace_or_replace<PlayerOwnerEpochComp>(player);
    original.epoch = 7;
    original.handoffFence = "7|explicit-test-scene|1|"+std::string(32,'a')+"|H|"+std::string(32,'b');
    TestLocalNodeInfo().set_zone_id(kReplyTestZone);
    return MarkPersisted(player);
}

// 交接在途:handoff 标记的 SET 已发(requestedAtMs 非 0)。correlationId 0 = 交接的 EnterScene 还没发。
// markEpoch 0:本用例不关心撤回,AbortTravelHandoff 也就不登记待撤回表。
void AttachHandoff(entt::entity player, uint64_t correlationId)
{
    auto& travel = tlsEcs.actorRegistry.emplace<PlayerTravelHandoffComp>(player);
    travel.targetZoneId = kReplyTargetZone;
    travel.requestedAtMs = 1000;
    travel.markEpoch = 0;
    travel.enterSceneCorrelationId = correlationId;
    auto& frozen = tlsEcs.actorRegistry.emplace<PlayerFrozenComp>(player);
    frozen.frozenAtMs = 1000;
    frozen.toZoneId = kReplyTargetZone;
}

void AttachSceneChange(entt::entity player, uint64_t sceneId, bool playerRequested, uint64_t correlationId)
{
    auto& pending = tlsEcs.actorRegistry.emplace<PlayerSceneChangeInFlightComp>(player);
    pending.sceneId = sceneId;
    pending.sceneConfigId = 0;
    pending.sentAtMs = TimeSystem::NowMillisecondsUTC();
    pending.playerRequested = playerRequested;
    pending.correlationId = correlationId;
}

// StartTravelHandoff 在冻结之前预检 scene_manager 是否可达(冻结上限:SET 之后才发现没有 SM 只能销毁 + 踢线,
// 所以要在改状态之前挡住)。夹具给 SM 实体挂一条真实的 muduo_grpc 通道(目标端口不监听),满足生产筛选契约
// (HasUsableGrpcClient);这些用例在 epoch / Redis 检查处终止,不发真实 RPC。
// 通道只能在其 EventLoop 线程上使用,本宿主又没有 EventLoop,所以夹具在测试线程上自带一个(一个线程同时只能有一个
// 夹具),平时不转,只在析构时转到拆除排完:选点的 GetState(true) 已经发起过一次连接,~Channel 把连接拆除排进队列,
// muduo Connector 拆除途中还会再排一跳(resetChannel)。两跳 queueInLoop 后再 quit(AGENTS.md §11.7),
// 保证它们都在 loop 析构前跑完。夹具存活期间当前线程「有 EventLoop」,交接统计 / 冻结上限扫描会挂到它上面,随它销毁。
class ScopedFakeSceneManagerNode
{
public:
    ScopedFakeSceneManagerNode()
    {
        auto& registry = tlsNodeContextManager.GetRegistry(eNodeType::SceneManagerNodeService);
        entity = registry.create();
        auto channel = muduo_grpc::Channel::Create(loop, "127.0.0.1", 1);
        EXPECT_NE(channel, nullptr);
        registry.emplace<MuduoGrpcChannelPtr>(entity, std::move(channel));
        registry.emplace<NodeInfo>(entity);
    }
    ~ScopedFakeSceneManagerNode()
    {
        if (entity != entt::null)
        {
            auto& registry = tlsNodeContextManager.GetRegistry(eNodeType::SceneManagerNodeService);
            const auto* channel = registry.try_get<MuduoGrpcChannelPtr>(entity);
            EXPECT_TRUE(channel != nullptr && *channel != nullptr && (*channel)->outstandingCalls() == 0)
                << "夹具不得发起真实 RPC";
            registry.destroy(entity);
        }
        this->loop.queueInLoop([&loop = this->loop] { loop.queueInLoop([&loop] { loop.quit(); }); });
        this->loop.wakeup();
        this->loop.loop();
    }
    ScopedFakeSceneManagerNode(const ScopedFakeSceneManagerNode&) = delete;
    ScopedFakeSceneManagerNode& operator=(const ScopedFakeSceneManagerNode&) = delete;

    muduo::net::EventLoop& Loop() { return loop; }

    void Disconnect()
    {
        if (entity != entt::null)
        {
            auto& registry = tlsNodeContextManager.GetRegistry(eNodeType::SceneManagerNodeService);
            registry.destroy(std::exchange(entity, entt::null));
        }
    }

private:
    // 先于实体构造、最后析构:通道与它排进队列的拆除都要在 loop 还在时处理掉。
    muduo::net::EventLoop loop;
    entt::entity entity{entt::null};
};

::scene_manager::EnterSceneResponse MakeReply(Guid playerId, uint32_t errorCode, uint64_t correlationId,
                                              bool withRedirect = false)
{
    ::scene_manager::EnterSceneResponse resp;
    resp.set_player_id(playerId);
    resp.set_error_code(errorCode);
    resp.set_correlation_id(correlationId);
    if (withRedirect)
    {
        resp.mutable_redirect()->set_target_gate_ip("10.2.0.8");
        resp.mutable_redirect()->set_target_gate_port(7001);
    }
    return resp;
}

// 既有用例显式模拟旧的直接分发入口;新的捕获身份用例直接传入 playerId / requestTag。
void DeliverEnterSceneReply(const ::scene_manager::EnterSceneResponse &response)
{
    PlayerLifecycleSystem::DispatchEnterSceneReply(response.player_id(), response.correlation_id(), response);
}
} // namespace

TEST(TravelPersistEcs, IncompletePlayerNeverStartsHandoff)
{
    ScopedPersistedPlayerCleanup cleanup;
    entt::entity player{entt::null};
    ASSERT_TRUE(MakeReplyTestPlayer(player));
    ScopedFakeSceneManagerNode sceneManager;
    const auto saved = tlsEcs.actorRegistry.get<PlayerLastPersistedSnapshotComp>(player).snapshot->SerializeAsString();
    tlsEcs.actorRegistry.remove<PlayerAssetOpLedgerComp>(player);
    tlsEcs.actorRegistry.emplace<PlayerMirrorCreateInFlightComp>(player).token = 103;
    const auto before = travel_handoff_stats::Read();

    g_handoffPrecheckRefusedLines = 0;
    muduo::Logger::setOutput(CountHandoffPrecheckLines);
    const auto result = PlayerLifecycleSystem::StartTravelHandoff(player, kReplyTargetZone, 0, 0);
    muduo::Logger::setOutput(WriteLogToStdout);

    EXPECT_EQ(g_handoffPrecheckRefusedLines, 1);
    EXPECT_NE(result, static_cast<uint32_t>(kSuccess));
    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player));
    EXPECT_FALSE((tlsEcs.actorRegistry.any_of<PlayerTravelHandoffComp, PlayerFrozenComp>(player)));
    EXPECT_EQ(travel_handoff_stats::Read().started, before.started);
    EXPECT_EQ(travel_handoff_stats::Read().aborted, before.aborted);
    EXPECT_EQ(tlsEcs.actorRegistry.get<PlayerMirrorCreateInFlightComp>(player).token, 103u)
        << "交接尚未提交,预检失败不得取消旧镜像";
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerAssetOpLedgerComp>(player));
    EXPECT_EQ(tlsEcs.actorRegistry.get<PlayerLastPersistedSnapshotComp>(player).snapshot->SerializeAsString(), saved);
}

// 交接冻结之前先停步(2026-11-12):走着被冻结的人,旁人当场收到停步,不按最后一条移动一直外推。
// 速度不落盘,冻结那一次存盘的内容不受影响。
TEST(TravelPersistEcs, HandoffStopsAWalkingPlayerBeforeFreezing)
{
    ScopedPersistedPlayerCleanup cleanup;
    entt::entity player{entt::null};
    ASSERT_TRUE(MakeReplyTestPlayer(player));
    ScopedFakeSceneManagerNode sceneManager;
    tlsEcs.actorRegistry.get_or_emplace<Velocity>(player).set_x(2.0);
    tlsEcs.actorRegistry.remove<ActorBaseAttributesS2CDirtyMaskComp>(player);

    ASSERT_EQ(PlayerLifecycleSystem::StartTravelHandoff(player, kReplyTargetZone, 0, 0),
              static_cast<uint32_t>(kSuccess));

    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player));
    EXPECT_EQ(0.0, tlsEcs.actorRegistry.get<Velocity>(player).x());
    EXPECT_TRUE(VelocityDirty(player));
}

// 刚落地的原件不重marshal已缺组件；Redis断连使撤销资格未知，必须保留冻结及原稳定撤销候选。
TEST(TravelPersistEcs, LandedCallbackWithMissingComponentWaitsForQualificationRevocation)
{
    ScopedPersistedPlayerCleanup cleanup;
    entt::entity player{entt::null};
    ASSERT_TRUE(MakeReplyTestPlayer(player));
    ASSERT_EQ(tlsEcs.actorRegistry.get<PlayerOwnerEpochComp>(player).epoch, 7u); // 保留MakeReplyTestPlayer捕获的原H资格。
    PlayerAllData landed;
    ASSERT_TRUE(MarshalAsSaved(player, landed));
    auto& travel = tlsEcs.actorRegistry.emplace<PlayerTravelHandoffComp>(player);
    travel.targetZoneId = kReplyTargetZone;
    travel.holderFence = tlsEcs.actorRegistry.get<PlayerOwnerEpochComp>(player).handoffFence;
    travel.frozenAtSteady = std::chrono::steady_clock::now();
    tlsEcs.actorRegistry.emplace<PlayerFrozenComp>(player);
    tlsEcs.actorRegistry.remove<PlayerMysteryMerchantComp>(player);
    const auto before = travel_handoff_stats::Read();

    g_handoffMarkComponentRefusedLines = 0;
    g_handoffMarkRedisDisconnectedLines = 0;
    muduo::Logger::setOutput(CountHandoffPrecheckLines);
    PlayerLifecycleSystem::HandlePlayerAsyncSaved(kExitPlayerId, landed);
    muduo::Logger::setOutput(WriteLogToStdout);

    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player));
    EXPECT_TRUE((tlsEcs.actorRegistry.all_of<PlayerTravelHandoffComp, PlayerFrozenComp>(player)));
    EXPECT_EQ(travel_handoff_stats::Read().aborted, before.aborted);
    EXPECT_EQ(g_handoffMarkComponentRefusedLines, 0);
    EXPECT_EQ(g_handoffMarkRedisDisconnectedLines, 0); // 尚未确认撤销，不可打印“已中止/解冻”。
    const auto& pending = tlsEcs.actorRegistry.get<PlayerTravelHandoffComp>(player);
    EXPECT_EQ(pending.holderFence, tlsEcs.actorRegistry.get<PlayerOwnerEpochComp>(player).handoffFence);
    EXPECT_FALSE(pending.cancelFence.empty());
    EXPECT_FALSE(pending.cancellationPending); // 未连接，没有接管任何Redis回调。
    EXPECT_EQ(travel_handoff_stats::Read().handoffFastpathForced, before.handoffFastpathForced);
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerMysteryMerchantComp>(player));
    EXPECT_EQ(tlsEcs.GetPlayer(kExitPlayerId), player);
}

TEST(EnterSceneReplyEcs, ForeignTaggedReplyDuringHandoffLeavesEvidenceUntouched)
{
    // 今天的缺陷:交接在途时任何一条 EnterScene 应答都照单全收 —— 污染证据、DEL 撤回标记、跨 zone 还可能踢线。
    entt::entity player{entt::null};
    ASSERT_TRUE(MakeReplyTestPlayer(player));
    AttachHandoff(player, /*correlationId=*/42);
    const auto before = travel_handoff_stats::Read();

    DeliverEnterSceneReply(MakeReply(kExitPlayerId, kSmErrSomeRejection, 41));
    DeliverEnterSceneReply(MakeReply(kExitPlayerId, 0, 41));
    DeliverEnterSceneReply(MakeReply(kExitPlayerId, 0, 41, /*withRedirect=*/true));

    const auto after = travel_handoff_stats::Read();
    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player)) << "外来 redirect 只记录、不销毁";
    const auto* travel = tlsEcs.actorRegistry.try_get<PlayerTravelHandoffComp>(player);
    ASSERT_NE(travel, nullptr);
    EXPECT_TRUE(tlsEcs.actorRegistry.any_of<PlayerFrozenComp>(player));
    EXPECT_FALSE(travel->hasRecordedEvidence) << "外来应答不得记成交接证据";
    EXPECT_EQ(after.aborted, before.aborted);
    EXPECT_EQ(after.verifyDeferred, before.verifyDeferred) << "没有进 ResolveTravelOutcome";
    EXPECT_EQ(after.granted, before.granted);
    EXPECT_EQ(after.replyUnmatched, before.replyUnmatched + 3) << "交接期间的外来应答全算可疑";
    EXPECT_EQ(after.replyUncorrelated, before.replyUncorrelated);
}

TEST(EnterSceneReplyEcs, ReplyBeforeHandoffSendIsIgnoredEvenWhenUncorrelated)
{
    // requestedAtMs 在 SET 发出前就已置位:今天 SET 在途期间到达的外来应答会被吃成交接证据。改后丢弃。
    entt::entity player{entt::null};
    ASSERT_TRUE(MakeReplyTestPlayer(player));
    AttachHandoff(player, /*correlationId=*/0);
    const auto before = travel_handoff_stats::Read();

    DeliverEnterSceneReply(MakeReply(kExitPlayerId, kSmErrSomeRejection, 0));

    const auto after = travel_handoff_stats::Read();
    const auto* travel = tlsEcs.actorRegistry.try_get<PlayerTravelHandoffComp>(player);
    ASSERT_NE(travel, nullptr);
    EXPECT_FALSE(travel->hasRecordedEvidence);
    EXPECT_TRUE(tlsEcs.actorRegistry.any_of<PlayerFrozenComp>(player));
    EXPECT_EQ(after.replyUncorrelated, before.replyUncorrelated + 1);
    EXPECT_EQ(after.replyUnmatched, before.replyUnmatched + 1);
}

TEST(EnterSceneReplyEcs, OwnReplyReachesTravelOutcome)
{
    entt::entity player{entt::null};
    ASSERT_TRUE(MakeReplyTestPlayer(player));
    AttachHandoff(player, /*correlationId=*/42);
    const auto before = travel_handoff_stats::Read();

    DeliverEnterSceneReply(MakeReply(kExitPlayerId, kSmErrSomeRejection, 42));

    const auto after = travel_handoff_stats::Read();
    const auto* travel = tlsEcs.actorRegistry.try_get<PlayerTravelHandoffComp>(player);
    ASSERT_NE(travel, nullptr) << "Redis 不可用判不清:保持交接,不解冻";
    EXPECT_TRUE(travel->hasRecordedEvidence);
    EXPECT_EQ(travel->recordedEvidence, static_cast<uint8_t>(travel_outcome::Evidence::kFailed));
    EXPECT_TRUE(tlsEcs.actorRegistry.any_of<PlayerFrozenComp>(player));
    EXPECT_EQ(after.verifyDeferred, before.verifyDeferred + 1);
    EXPECT_EQ(after.replyUnmatched, before.replyUnmatched);
}

TEST(EnterSceneReplyEcs, UncorrelatedReplyAfterSendFallsBackToLegacy)
{
    // 旧版 SM 不回显:交接的 EnterScene 已发,就按 player_id 退回今天的行为(不 fail-closed)。
    entt::entity player{entt::null};
    ASSERT_TRUE(MakeReplyTestPlayer(player));
    AttachHandoff(player, /*correlationId=*/42);
    const auto before = travel_handoff_stats::Read();

    DeliverEnterSceneReply(MakeReply(kExitPlayerId, kSmErrSomeRejection, 0));

    const auto after = travel_handoff_stats::Read();
    const auto* travel = tlsEcs.actorRegistry.try_get<PlayerTravelHandoffComp>(player);
    ASSERT_NE(travel, nullptr);
    EXPECT_TRUE(travel->hasRecordedEvidence);
    EXPECT_EQ(travel->recordedEvidence, static_cast<uint8_t>(travel_outcome::Evidence::kFailed));
    EXPECT_EQ(after.replyUncorrelated, before.replyUncorrelated + 1);
    EXPECT_EQ(after.verifyDeferred, before.verifyDeferred + 1);
}

TEST(EnterSceneReplyEcs, SceneChange18StillStartsSameZoneHandoff)
{
    // §11.2 回归:普通换图被 18 暂拒 → 用记下的目标起同 zone 交接。对号的依据从 player_id 换成了关联号。
    const ScopedFakeSceneManagerNode sceneManager; // StartTravelHandoff 的 SM 预检
    entt::entity player{entt::null};
    ASSERT_TRUE(MakeReplyTestPlayer(player));
    AttachSceneChange(player, /*sceneId=*/777, /*playerRequested=*/true, /*correlationId=*/9);
    const auto before = travel_handoff_stats::Read();

    DeliverEnterSceneReply(
        MakeReply(kExitPlayerId, PlayerLifecycleSystem::kSmErrHandoffPending, 10));
    const auto afterForeign = travel_handoff_stats::Read();
    EXPECT_EQ(afterForeign.started, before.started) << "别的请求的 18 不起交接";
    const auto* pending = tlsEcs.actorRegistry.try_get<PlayerSceneChangeInFlightComp>(player);
    ASSERT_NE(pending, nullptr) << "对不上号的应答不得摘掉在途记录";
    EXPECT_EQ(pending->correlationId, 9u);
    EXPECT_EQ(afterForeign.replyUnmatched, before.replyUnmatched + 1);

    DeliverEnterSceneReply(
        MakeReply(kExitPlayerId, PlayerLifecycleSystem::kSmErrHandoffPending, 9));
    const auto after = travel_handoff_stats::Read();
    EXPECT_EQ(after.started, before.started + 1) << "号匹配的 18 起同 zone 交接";
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerSceneChangeInFlightComp>(player));
    // 宿主里没有 owner_epoch(按 0):BeginTravelHandoff 就地 Abort,交接与冻结成对摘掉。
    EXPECT_EQ(after.aborted, before.aborted);
    EXPECT_TRUE(tlsEcs.actorRegistry.any_of<PlayerTravelHandoffComp>(player));
    EXPECT_TRUE(tlsEcs.actorRegistry.any_of<PlayerFrozenComp>(player));
}

TEST(EnterSceneReplyEcs, LegacySceneChange18StillStartsHandoff)
{
    // 旧版 SM 不回显号:§11.2 的 18 链照样接得上(按 player_id 退回)。
    const ScopedFakeSceneManagerNode sceneManager; // StartTravelHandoff 的 SM 预检
    entt::entity player{entt::null};
    ASSERT_TRUE(MakeReplyTestPlayer(player));
    AttachSceneChange(player, /*sceneId=*/777, /*playerRequested=*/true, /*correlationId=*/9);
    const auto before = travel_handoff_stats::Read();

    DeliverEnterSceneReply(
        MakeReply(kExitPlayerId, PlayerLifecycleSystem::kSmErrHandoffPending, 0));

    const auto after = travel_handoff_stats::Read();
    EXPECT_EQ(after.started, before.started + 1);
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerSceneChangeInFlightComp>(player));
    EXPECT_EQ(after.replyUncorrelated, before.replyUncorrelated + 1);
}

TEST(EnterSceneReplyEcs, StaleFollowReplyDoesNotConsumeNewerRequest)
{
    // 过了 TTL 才到的上一条请求的应答,今天会摘掉新请求的在途记录。
    entt::entity player{entt::null};
    ASSERT_TRUE(MakeReplyTestPlayer(player));
    AttachSceneChange(player, /*sceneId=*/2, /*playerRequested=*/false, /*correlationId=*/20);
    const auto before = travel_handoff_stats::Read();

    DeliverEnterSceneReply(MakeReply(kExitPlayerId, kSmErrSomeRejection, 19));
    {
        const auto* pending = tlsEcs.actorRegistry.try_get<PlayerSceneChangeInFlightComp>(player);
        ASSERT_NE(pending, nullptr);
        EXPECT_EQ(pending->sceneId, 2u);
        EXPECT_EQ(pending->correlationId, 20u);
    }
    const auto afterRejected = travel_handoff_stats::Read();
    EXPECT_EQ(afterRejected.replyUnmatched, before.replyUnmatched + 1) << "对不上号的拒绝算可疑";

    DeliverEnterSceneReply(MakeReply(kExitPlayerId, 0, 19));
    EXPECT_TRUE(tlsEcs.actorRegistry.any_of<PlayerSceneChangeInFlightComp>(player));
    EXPECT_EQ(travel_handoff_stats::Read().replyUnmatched, afterRejected.replyUnmatched)
        << "路由先到之后的纯成功迟到应答是常态,不计数";

    DeliverEnterSceneReply(MakeReply(kExitPlayerId, kSmErrSomeRejection, 20));
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerSceneChangeInFlightComp>(player)) << "自己的应答摘组件";
    EXPECT_EQ(travel_handoff_stats::Read().started, before.started) << "跟随被拒只记日志,不起交接";
}

TEST(EnterSceneReplyEcs, MismatchedCorrelationEchoDoesNotClaimCapturedRequest)
{
    entt::entity player{entt::null};
    ASSERT_TRUE(MakeReplyTestPlayer(player));
    constexpr uint64_t requestTag = 91;
    AttachSceneChange(player, /*sceneId=*/777, /*playerRequested=*/false, requestTag);
    const auto before = travel_handoff_stats::Read();
    const auto response = MakeReply(kExitPlayerId, kSmErrSomeRejection, requestTag + 1);

    PlayerLifecycleSystem::DispatchEnterSceneReply(kExitPlayerId, requestTag, response);

    const auto* pending = tlsEcs.actorRegistry.try_get<PlayerSceneChangeInFlightComp>(player);
    ASSERT_NE(pending, nullptr) << "回显冲突不得摘掉捕获请求的等待者";
    EXPECT_EQ(pending->correlationId, requestTag);
    const auto after = travel_handoff_stats::Read();
    EXPECT_EQ(after.replyUnmatched, before.replyUnmatched + 1);
    EXPECT_EQ(after.replyUncorrelated, before.replyUncorrelated);
}

TEST(EnterSceneReplyEcs, MismatchedPlayerEchoIsRejectedEvenWithoutCorrelationEcho)
{
    entt::entity player{entt::null};
    ASSERT_TRUE(MakeReplyTestPlayer(player));
    constexpr uint64_t requestTag = 91;
    AttachSceneChange(player, /*sceneId=*/777, /*playerRequested=*/false, requestTag);
    const auto before = travel_handoff_stats::Read();
    const auto response = MakeReply(kExitPlayerId + 1, kSmErrSomeRejection, /*correlationId=*/0);

    PlayerLifecycleSystem::DispatchEnterSceneReply(kExitPlayerId, requestTag, response);

    const auto* pending = tlsEcs.actorRegistry.try_get<PlayerSceneChangeInFlightComp>(player);
    ASSERT_NE(pending, nullptr) << "回显冲突不得摘掉捕获请求的等待者";
    EXPECT_EQ(pending->correlationId, requestTag);
    const auto after = travel_handoff_stats::Read();
    EXPECT_EQ(after.replyUnmatched, before.replyUnmatched + 1);
    EXPECT_EQ(after.replyUncorrelated, before.replyUncorrelated);
}

TEST(EnterSceneReplyEcs, CapturedIdentityClaimsReplyWithoutEcho)
{
    entt::entity player{entt::null};
    ASSERT_TRUE(MakeReplyTestPlayer(player));
    constexpr uint64_t requestTag = 93;
    AttachSceneChange(player, /*sceneId=*/777, /*playerRequested=*/false, requestTag);
    const auto before = travel_handoff_stats::Read();
    const auto response = MakeReply(/*playerId=*/0, kSmErrSomeRejection, /*correlationId=*/0);

    PlayerLifecycleSystem::DispatchEnterSceneReply(kExitPlayerId, requestTag, response);

    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerSceneChangeInFlightComp>(player))
        << "旧版 SM 不回显时仍按捕获的身份与号收尾";
    const auto after = travel_handoff_stats::Read();
    EXPECT_EQ(after.replyUnmatched, before.replyUnmatched);
    EXPECT_EQ(after.replyUncorrelated, before.replyUncorrelated) << "捕获号非 0,不走兼容退路";
}

TEST(EnterSceneReplyEcs, NoWaiterAndGonePlayerAreSilent)
{
    entt::entity player{entt::null};
    ASSERT_TRUE(MakeReplyTestPlayer(player));
    const auto before = travel_handoff_stats::Read();

    DeliverEnterSceneReply(MakeReply(kExitPlayerId, 0, 5));
    DeliverEnterSceneReply(MakeReply(kExitPlayerId, kSmErrSomeRejection, 5));
    // 不在本节点的玩家。
    DeliverEnterSceneReply(MakeReply(kExitPlayerId + 1, kSmErrSomeRejection, 6));
    // 调用方没有带上捕获的 playerId:属于调用方 bug,在计数之前直接返回。
    DeliverEnterSceneReply(MakeReply(0, kSmErrSomeRejection, 0));

    const auto after = travel_handoff_stats::Read();
    EXPECT_TRUE(tlsEcs.actorRegistry.valid(player));
    EXPECT_EQ(after.replyUnmatched, before.replyUnmatched);
    EXPECT_EQ(after.replyUncorrelated, before.replyUncorrelated)
        << "捕获的 playerId 为 0 时在计 reply_uncorrelated 之前就返回";
}

// ----------------------------------------------------------------------------
// EnterScene 传输失败(PlayerLifecycleSystem::DispatchEnterSceneTransportFailure,
// docs/design/grpc-muduo-transport.md §16.5)。修复前生成的 gRPC 客户端对非 OK 只打日志,
// 这些路径根本走不到:普通换图的槽位只能等 TTL 过期,客户端收不到任何提示。
// ----------------------------------------------------------------------------
#include "node/system/grpc_call_deadline.h" // 在途换图 TTL 从 SceneManager 的 deadline 派生

namespace
{
void DeliverEnterSceneTransportFailure(Guid playerId, uint64_t correlationId, const std::string &reason)
{
    PlayerLifecycleSystem::DispatchEnterSceneTransportFailure(playerId, correlationId, reason);
}

constexpr char kTransportFailureReason[] = "SceneManager.EnterScene code=4 msg=Deadline Exceeded";
} // namespace

TEST(EnterSceneTransportFailureEcs, HandoffFailureIsNotEvidence)
{
    // 结果未知:scene_manager 可能已放行。不解冻、不记证据、不提前核实,留给应答看门狗 / 冻结上限。
    entt::entity player{entt::null};
    ASSERT_TRUE(MakeReplyTestPlayer(player));
    AttachHandoff(player, /*correlationId=*/42);
    const auto before = travel_handoff_stats::Read();

    DeliverEnterSceneTransportFailure(kExitPlayerId, 42, kTransportFailureReason);

    const auto after = travel_handoff_stats::Read();
    const auto* travel = tlsEcs.actorRegistry.try_get<PlayerTravelHandoffComp>(player);
    ASSERT_NE(travel, nullptr);
    EXPECT_TRUE(tlsEcs.actorRegistry.any_of<PlayerFrozenComp>(player));
    EXPECT_FALSE(travel->hasRecordedEvidence) << "传输失败不是 scene_manager 的拒绝";
    EXPECT_EQ(after.aborted, before.aborted);
    EXPECT_EQ(after.verifyDeferred, before.verifyDeferred) << "不提前进 ResolveTravelOutcome";
    EXPECT_EQ(after.granted, before.granted);
}

TEST(EnterSceneTransportFailureEcs, OwnSceneChangeFailureReleasesTheSlot)
{
    entt::entity player{entt::null};
    ASSERT_TRUE(MakeReplyTestPlayer(player));
    AttachSceneChange(player, /*sceneId=*/777, /*playerRequested=*/true, /*correlationId=*/9);
    const auto before = travel_handoff_stats::Read();

    // 别的请求(被顶替的)的失败不动当前等待者。
    DeliverEnterSceneTransportFailure(kExitPlayerId, 8, kTransportFailureReason);
    {
        const auto* pending = tlsEcs.actorRegistry.try_get<PlayerSceneChangeInFlightComp>(player);
        ASSERT_NE(pending, nullptr);
        EXPECT_EQ(pending->correlationId, 9u);
    }

    DeliverEnterSceneTransportFailure(kExitPlayerId, 9, kTransportFailureReason);
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerSceneChangeInFlightComp>(player)) << "自己的失败摘槽位";
    EXPECT_FALSE(PlayerLifecycleSystem::IsSceneChangeBusy(player)) << "玩家可以立刻重试";
    const auto after = travel_handoff_stats::Read();
    EXPECT_EQ(after.started, before.started) << "传输失败不是 18,不起交接";
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerTravelHandoffComp>(player));
}

TEST(EnterSceneTransportFailureEcs, FollowFailureReleasesTheSlotToo)
{
    entt::entity player{entt::null};
    ASSERT_TRUE(MakeReplyTestPlayer(player));
    AttachSceneChange(player, /*sceneId=*/2, /*playerRequested=*/false, /*correlationId=*/20);

    DeliverEnterSceneTransportFailure(kExitPlayerId, 20, kTransportFailureReason);

    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerSceneChangeInFlightComp>(player));
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerTravelHandoffComp>(player));
}

TEST(EnterSceneTransportFailureEcs, UncorrelatedFailureNeverFallsBackToPlayerId)
{
    // 应答号为 0 会退回按 player_id(旧版 SM);失败号为 0 只能是绕过统一出口的发送,不能照搬那条退路。
    entt::entity player{entt::null};
    ASSERT_TRUE(MakeReplyTestPlayer(player));
    AttachSceneChange(player, /*sceneId=*/2, /*playerRequested=*/true, /*correlationId=*/20);

    DeliverEnterSceneTransportFailure(kExitPlayerId, 0, kTransportFailureReason);
    // 不在本节点的玩家:静默。
    DeliverEnterSceneTransportFailure(kExitPlayerId + 1, 21, kTransportFailureReason);

    const auto* pending = tlsEcs.actorRegistry.try_get<PlayerSceneChangeInFlightComp>(player);
    ASSERT_NE(pending, nullptr);
    EXPECT_EQ(pending->correlationId, 20u);
}

TEST(EnterSceneTransportFailureEcs, InFlightTtlCoversTheSceneManagerDeadline)
{
    // 上游比下游宽:deadline 到期时失败通知才到,槽位必须还在;TTL 只兜"完成通知永远不来"。
    entt::entity player{entt::null};
    ASSERT_TRUE(MakeReplyTestPlayer(player));
    const uint64_t deadlineMs =
        static_cast<uint64_t>(grpc_call_deadline::Get(eNodeType::SceneManagerNodeService).count());
    AttachSceneChange(player, /*sceneId=*/2, /*playerRequested=*/true, /*correlationId=*/30);
    auto& pending = tlsEcs.actorRegistry.get<PlayerSceneChangeInFlightComp>(player);
    const uint64_t nowMs = TimeSystem::NowMillisecondsUTC();

    pending.sentAtMs = nowMs - deadlineMs;
    EXPECT_TRUE(PlayerLifecycleSystem::IsSceneChangeBusy(player)) << "deadline 刚到时槽位不得已过期";

    pending.sentAtMs = nowMs - deadlineMs - 2000;
    EXPECT_FALSE(PlayerLifecycleSystem::IsSceneChangeBusy(player)) << "deadline + 余量之后放下一条请求";
}

// ============================================================================
// 12. TravelFreezeCap —— 交接冻结硬上限 + 晚发闸 +「标记已发出」统一收口(travel_freeze_cap.h、
//     PlayerLifecycleSystem::EnforceTravelFreezeCaps / BeginTravelHandoff):纯常量关系与纯判定,
//     加无 Redis、无 EventLoop 宿主里的 ECS 级接缝。时间一律注入(单调时钟的相对偏移),不读真实墙钟。
// ============================================================================
#include "services/scene/player/system/travel_freeze_cap.h"

namespace
{
namespace tfc = travel_freeze_cap;
using namespace std::chrono_literals;

constexpr Guid kCapPlayerId = 950300001;
constexpr SessionId kCapSession = 131301;
constexpr uint32_t kCapSelfZone = 1;
// 注入的"冻结起点":离时钟纪元 1 小时,保证与"未打点"(纪元)区分开,且减去任何用例里的偏移都不为负。
const tfc::Clock::time_point kT0 = tfc::Clock::time_point{} + std::chrono::hours(1);

// 一个交接在途的在线玩家:本节点 zone = kCapSelfZone,会话活着(SessionMap 映射到本玩家),交接组件与冻结组件
// 成对挂。requestedAtMs 0 = handoff 标记的 SET 还没发出;非 0 = 已发出。frozenAt = 单调冻结起点(纪元 = 未打点)。
entt::entity MakeFrozenHandoffPlayer(uint32_t targetZoneId, uint64_t requestedAtMs, uint64_t markEpoch,
                                     tfc::Clock::time_point frozenAt)
{
    tlsEcs.Clear();
    SessionMap().clear();
    TestLocalNodeInfo().set_zone_id(kCapSelfZone); // 身份由本例安装的对象持有,与 ECS Clear 无关。
    const auto player = tlsEcs.actorRegistry.create();
    CreatePersistedPlayerComps(player);
    tlsEcs.playerList.emplace(kCapPlayerId, player);
    tlsEcs.actorRegistry.emplace<PlayerGuidComp>(player, kCapPlayerId);
    auto& session = tlsEcs.actorRegistry.emplace<PlayerSessionSnapshotComp>(player);
    session.set_gate_session_id(kCapSession);
    session.set_player_id(kCapPlayerId);
    SessionMap().insert_or_assign(kCapSession, kCapPlayerId);
    // 逐字段赋值(PlayerTravelHandoffComp 的约定)。
    auto& travel = tlsEcs.actorRegistry.emplace<PlayerTravelHandoffComp>(player);
    travel.targetZoneId = targetZoneId;
    travel.requestedAtMs = requestedAtMs;
    travel.markEpoch = markEpoch;
    travel.frozenAtSteady = frozenAt;
    auto& frozen = tlsEcs.actorRegistry.emplace<PlayerFrozenComp>(player);
    frozen.frozenAtMs = 1000; // 固定值,不读墙钟(AGENTS §11.4);只影响 frozen_ms 统计
    frozen.toZoneId = targetZoneId;
    return player;
}

travel_handoff_stats::Snapshot Stats()
{
    return travel_handoff_stats::Read();
}

// 本项新增的 8 个计数都没动。
void ExpectNoFreezeCapCounterMoved(const travel_handoff_stats::Snapshot& before,
                                   const travel_handoff_stats::Snapshot& after)
{
    EXPECT_EQ(after.freezeCapReached, before.freezeCapReached);
    EXPECT_EQ(after.dispatchWindowClosed, before.dispatchWindowClosed);
    EXPECT_EQ(after.markSentDestroyed, before.markSentDestroyed);
    EXPECT_EQ(after.markSentClientReset, before.markSentClientReset);
    EXPECT_EQ(after.destroyDeferredUnsettledSave, before.destroyDeferredUnsettledSave);
    EXPECT_EQ(after.freezeUnstamped, before.freezeUnstamped);
    EXPECT_EQ(after.watchdogEarlyFire, before.watchdogEarlyFire);
    EXPECT_EQ(after.handoffFastpathForced, before.handoffFastpathForced);
}
} // namespace

TEST(TravelFreezeCap, BudgetsKeepVerifiedPathInsideCap)
{
    // 与头文件的 static_assert 重复:把设计意图留在测试里,改常量时这里先红。
    EXPECT_TRUE(tfc::kSaveBudget <= tfc::kDispatchWindow) << "存盘看门狗先于晚发窗口关闭到期";
    EXPECT_TRUE(tfc::kDispatchWindow + tfc::kReplyBudget + tfc::kVerifyMargin <= tfc::kFreezeCap)
        << "窗口内发出的 EnterScene,其应答看门狗 + 一次核实在上限前做完";
    EXPECT_TRUE(tfc::kEarlyFireTolerance <= tfc::kVerifyMargin);
    EXPECT_TRUE(tfc::kFreezeCap + tfc::kSweepInterval < tfc::kClientAcceptedHandoffBudget)
        << "服务端最迟出结论早于客户端遮罩超时";
    EXPECT_TRUE(tfc::kDispatchWindow == 35s);
    EXPECT_TRUE(tfc::kFreezeCap == 70s);
}

TEST(TravelFreezeCap, NotDueBeforeCap)
{
    EXPECT_EQ(tfc::DecideFreezeCap(tfc::kFreezeCap - 1ms, true), tfc::FreezeCapAction::kNone);
    EXPECT_EQ(tfc::DecideFreezeCap(tfc::kFreezeCap - 1ms, false), tfc::FreezeCapAction::kNone);
}

TEST(TravelFreezeCap, DestroyWithoutSaveWhenMarkNeverSent)
{
    EXPECT_FALSE(tfc::IsHandoffMarkSent(0));
    EXPECT_TRUE(tfc::IsHandoffMarkSent(123)) << "只看 requestedAtMs(在 SET 的 command() 之前写)";
    EXPECT_EQ(tfc::DecideFreezeCap(tfc::kFreezeCap, false), tfc::FreezeCapAction::kDestroyMarkNeverSent)
        << "恰好等于上限即到期;标记没发出也不解冻(资格撤销没确认)";
}

TEST(TravelFreezeCap, ConcludeOnceMarkSent)
{
    EXPECT_EQ(tfc::DecideFreezeCap(tfc::kFreezeCap, true), tfc::FreezeCapAction::kConcludeAfterMarkSent);
    EXPECT_EQ(tfc::DecideFreezeCap(tfc::kFreezeCap + 1h, true), tfc::FreezeCapAction::kConcludeAfterMarkSent)
        << "标记已发出后永不解冻";
}

// 撤销结果未知时 1s 扫描的重放判定(cross-zone-scene-travel.md「2026-12-07 撤销结果未知重放」):
// 起过撤销(候选已固定)、眼下没有在途的撤销或恢复、没被脚本明确拒绝(回 0),三者同时成立才重放。
TEST(TravelFreezeCap, ReplayRevocationOnlyWhenStartedIdleAndNotRefused)
{
    EXPECT_TRUE(tfc::ShouldReplayRevocation(true, false, false)) << "结果未知:按已固定的同一候选重放";
    EXPECT_FALSE(tfc::ShouldReplayRevocation(false, false, false)) << "没起过撤销(候选没固定)不重放";
    EXPECT_FALSE(tfc::ShouldReplayRevocation(true, true, false)) << "撤销或恢复在途时不重放";
    EXPECT_FALSE(tfc::ShouldReplayRevocation(true, false, true)) << "脚本明确回 0 之后不再重放";
}

TEST(TravelFreezeCap, DispatchWindowClosesBeforeReplyBudgetRunsOut)
{
    EXPECT_TRUE(tfc::IsDispatchWindowOpen(tfc::Clock::duration::zero()));
    EXPECT_TRUE(tfc::IsDispatchWindowOpen(tfc::kDispatchWindow - 1ms));
    EXPECT_FALSE(tfc::IsDispatchWindowOpen(tfc::kDispatchWindow));
    EXPECT_FALSE(tfc::IsDispatchWindowOpen(tfc::kFreezeCap));
    EXPECT_TRUE(tfc::kDispatchWindow + tfc::kReplyBudget < tfc::kFreezeCap);
}

TEST(TravelFreezeCap, NamesCoverEveryValue)
{
    for (const auto action : {tfc::FreezeCapAction::kNone, tfc::FreezeCapAction::kDestroyMarkNeverSent,
                              tfc::FreezeCapAction::kConcludeAfterMarkSent})
    {
        EXPECT_STRNE(tfc::FreezeCapActionName(action), "?") << "action=" << static_cast<uint32_t>(action);
    }
    for (const auto site : {tfc::MarkSentSite::kFreezeCap, tfc::MarkSentSite::kDispatchWindow,
                            tfc::MarkSentSite::kNoGateSession, tfc::MarkSentSite::kNoSceneManager,
                            tfc::MarkSentSite::kReceiptAnomaly, tfc::MarkSentSite::kRollbackUnconfirmed})
    {
        EXPECT_STRNE(tfc::MarkSentSiteName(site), "?") << "site=" << static_cast<uint32_t>(site);
    }
    EXPECT_STREQ(tfc::FreezeCapActionName(tfc::FreezeCapAction::kCount), "?") << "越界不能读出数组外";
    EXPECT_STREQ(tfc::MarkSentSiteName(tfc::MarkSentSite::kCount), "?");
    EXPECT_STREQ(tfc::MarkSentSiteName(tfc::MarkSentSite::kFreezeCap), "travel_freeze_cap")
        << "runbook 按这段原文 grep(也是 DestroyDeposedPlayer 的 reasonTag)";
    EXPECT_STREQ(tfc::MarkSentSiteName(tfc::MarkSentSite::kReceiptAnomaly), "travel_receipt_anomaly")
        << "GO-2 判定表 B6 的收口点,runbook 同样按原文 grep";
    EXPECT_STREQ(tfc::MarkSentSiteName(tfc::MarkSentSite::kRollbackUnconfirmed), "travel_rollback_unconfirmed")
        << "判定表 B5′(两段回执的待确认回执)的收口点,runbook 同样按原文 grep";
}

TEST(TravelFreezeCap, RemainingUntilNeverNegative)
{
    const tfc::Clock::time_point due = tfc::Clock::time_point{} + 1h;
    EXPECT_TRUE(tfc::RemainingUntil(due, due - 3s) == 3s);
    EXPECT_TRUE(tfc::RemainingUntil(due, due) == tfc::Clock::duration::zero());
    EXPECT_TRUE(tfc::RemainingUntil(due, due + 1s) == tfc::Clock::duration::zero()) << "已过期按 0,不返回负值";
}

TEST(TravelFreezeCap, EarlyFireWithinToleranceRunsInsteadOfRearming)
{
    const tfc::Clock::time_point due = tfc::Clock::time_point{} + 1h;
    EXPECT_FALSE(tfc::ShouldRearmEarlyFire(due, due - 999ms)) << "亚秒级的时钟差不计数、直接执行";
    EXPECT_FALSE(tfc::ShouldRearmEarlyFire(due, due - 1s)) << "恰好等于容差不重挂";
    EXPECT_TRUE(tfc::ShouldRearmEarlyFire(due, due - 1001ms)) << "墙钟前跳 ≥1s:按剩余时间重挂";
    EXPECT_FALSE(tfc::ShouldRearmEarlyFire(due, due));
    EXPECT_FALSE(tfc::ShouldRearmEarlyFire(due, due + 1s));
}

// ── ECS 级接缝:直接驱动 PlayerLifecycleSystem::EnforceTravelFreezeCaps / BeginTravelHandoff ──
// 宿主里没有 zone Redis、没有玩家数据 Redis 客户端(HasUnsettledPlayerSave 恒为 false、真写盘会解引用空指针)、
// 没有 EventLoop、gate 注册表为空(发 tip / 34 只打 ERROR 就返回)。"会话活着 → 决定踢线"的可观察结果是
// mark_sent_client_reset 计数。

TEST(TravelFreezeCapEcs, NotYetDueLeavesHandoffAlone)
{
    const auto player = MakeFrozenHandoffPlayer(kCapSelfZone + 1, /*requestedAtMs=*/123, /*markEpoch=*/7, kT0);
    const auto before = Stats();

    PlayerLifecycleSystem::EnforceTravelFreezeCaps(kT0 + tfc::kFreezeCap - 1ms);

    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player));
    EXPECT_TRUE(tlsEcs.actorRegistry.any_of<PlayerTravelHandoffComp>(player));
    EXPECT_TRUE(tlsEcs.actorRegistry.any_of<PlayerFrozenComp>(player));
    ExpectNoFreezeCapCounterMoved(before, Stats());
}

TEST(TravelFreezeCapEcs, UnstampedFreezeIsStampedNotExpired)
{
    // 漏打点(frozenAtSteady 为纪元)只会晚处置,不会下一拍就被销毁:第一次扫描就地补记为当前时刻。
    const auto player =
        MakeFrozenHandoffPlayer(kCapSelfZone + 1, /*requestedAtMs=*/123, /*markEpoch=*/7, tfc::Clock::time_point{});
    const auto before = Stats();

    PlayerLifecycleSystem::EnforceTravelFreezeCaps(kT0);
    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player));
    EXPECT_TRUE(tlsEcs.actorRegistry.any_of<PlayerFrozenComp>(player));
    const auto* travel = tlsEcs.actorRegistry.try_get<PlayerTravelHandoffComp>(player);
    ASSERT_NE(travel, nullptr);
    EXPECT_TRUE(travel->frozenAtSteady == kT0) << "补记为扫描时刻";
    EXPECT_EQ(Stats().freezeUnstamped, before.freezeUnstamped + 1);

    PlayerLifecycleSystem::EnforceTravelFreezeCaps(kT0 + tfc::kFreezeCap - 1ms);
    EXPECT_TRUE(tlsEcs.actorRegistry.valid(player)) << "从补记时刻起算,还没到上限";

    PlayerLifecycleSystem::EnforceTravelFreezeCaps(kT0 + tfc::kFreezeCap);
    EXPECT_FALSE(tlsEcs.actorRegistry.valid(player));
    EXPECT_EQ(Stats().markSentDestroyed, before.markSentDestroyed + 1);
    EXPECT_EQ(Stats().freezeUnstamped, before.freezeUnstamped + 1) << "只补记一次";
}

TEST(TravelFreezeCapEcs, UnconfirmedRevocationAtCapDestroysWithoutPersisting)
{
    const auto player = MakeFrozenHandoffPlayer(kCapSelfZone + 1, /*requestedAtMs=*/0, /*markEpoch=*/0, kT0);
    const auto before = Stats();

    PlayerLifecycleSystem::EnforceTravelFreezeCaps(kT0 + tfc::kFreezeCap);

    const auto after = Stats();
    EXPECT_FALSE(tlsEcs.actorRegistry.valid(player)) << "撤资格未确认，硬上限不存盘销毁而不解冻";
    EXPECT_EQ(after.freezeCapReached, before.freezeCapReached + 1);
    EXPECT_EQ(after.aborted, before.aborted + 1);
    EXPECT_EQ(after.markSentDestroyed, before.markSentDestroyed);
}

TEST(TravelFreezeCapEcs, MarkSentDestroysWithoutPersistingAndResetsClient)
{
    const auto player = MakeFrozenHandoffPlayer(kCapSelfZone + 1, /*requestedAtMs=*/123, /*markEpoch=*/7, kT0);
    tlsEcs.actorRegistry.emplace<PlayerOwnerEpochComp>(player).epoch = 7;
    const auto before = Stats();

    PlayerLifecycleSystem::EnforceTravelFreezeCaps(kT0 + tfc::kFreezeCap);

    const auto after = Stats();
    // 宿主里真写盘会解引用空的玩家数据 Redis 客户端:走到这里没崩,本身就证明没有存盘。
    EXPECT_FALSE(tlsEcs.actorRegistry.valid(player)) << "标记已发出:永不解冻,不存盘销毁";
    EXPECT_EQ(tlsEcs.playerList.count(kCapPlayerId), 0u);
    EXPECT_EQ(SessionMap().count(kCapSession), 0u);
    EXPECT_EQ(after.freezeCapReached, before.freezeCapReached + 1);
    EXPECT_EQ(after.markSentDestroyed, before.markSentDestroyed + 1);
    EXPECT_EQ(after.markSentClientReset, before.markSentClientReset + 1) << "会话活着:销毁前发 tip + 踢线 34";
    EXPECT_EQ(after.granted, before.granted);
    EXPECT_EQ(after.aborted, before.aborted);
    EXPECT_EQ(after.destroyDeferredUnsettledSave, before.destroyDeferredUnsettledSave);

    // 上限处置不往待撤回表里加条目:标记留作释放标记(A1′ 同义),同一玩家立刻可以再发起。
    const auto reentered = tlsEcs.actorRegistry.create();
    tlsEcs.actorRegistry.emplace<PlayerGuidComp>(reentered, kCapPlayerId);
    EXPECT_FALSE(PlayerLifecycleSystem::IsSceneChangeBusy(reentered));
}

TEST(TravelFreezeCapEcs, SameZoneMarkSentAlsoResetsClient)
{
    // 有意为之:到上限时 epoch 状态未知,宁可多重登一次,也不留哑连接。
    const auto player = MakeFrozenHandoffPlayer(kCapSelfZone, /*requestedAtMs=*/123, /*markEpoch=*/7, kT0);
    const auto before = Stats();

    PlayerLifecycleSystem::EnforceTravelFreezeCaps(kT0 + tfc::kFreezeCap);

    EXPECT_FALSE(tlsEcs.actorRegistry.valid(player));
    EXPECT_EQ(Stats().markSentClientReset, before.markSentClientReset + 1);
}

TEST(TravelFreezeCapEcs, ExitingEntityPastCapIsDestroyedWithoutKick)
{
    // 退出中的实体不再被排除(骨架没有例外);客户端已断开,不踢线。
    const auto player = MakeFrozenHandoffPlayer(kCapSelfZone + 1, /*requestedAtMs=*/123, /*markEpoch=*/7, kT0);
    tlsEcs.actorRegistry.emplace<UnregisterPlayer>(player);
    PlayerExitIntentComp intent;
    intent.sessionAtExit = kCapSession;
    tlsEcs.actorRegistry.emplace<PlayerExitIntentComp>(player, intent);
    const auto before = Stats();

    PlayerLifecycleSystem::EnforceTravelFreezeCaps(kT0 + tfc::kFreezeCap);

    const auto after = Stats();
    EXPECT_FALSE(tlsEcs.actorRegistry.valid(player));
    EXPECT_EQ(after.markSentDestroyed, before.markSentDestroyed + 1);
    EXPECT_EQ(after.markSentClientReset, before.markSentClientReset) << "退出中不踢";
}

TEST(TravelFreezeCapEcs, PastDispatchWindowRequiresRevocationBeforeUnfreeze)
{
    // 关键证据是 dispatch_window_closed:没有这道闸时代码会走到"zone redis 未连接"分支,那条分支同样让 aborted +1,
    // 但不会动 dispatch_window_closed。时间只用 steady 时钟的相对偏移,余量 1s,结果确定。
    const auto player = MakeFrozenHandoffPlayer(kCapSelfZone + 1, /*requestedAtMs=*/0, /*markEpoch=*/0,
                                                tfc::Clock::now() - (tfc::kDispatchWindow + 1s));
    tlsEcs.actorRegistry.emplace<PlayerOwnerEpochComp>(player).epoch = 7;
    const auto before = Stats();

    PlayerLifecycleSystem::BeginTravelHandoff(kCapPlayerId);

    const auto after = Stats();
    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player));
    EXPECT_TRUE(tlsEcs.actorRegistry.any_of<PlayerTravelHandoffComp>(player));
    EXPECT_TRUE(tlsEcs.actorRegistry.any_of<PlayerFrozenComp>(player));
    EXPECT_EQ(after.dispatchWindowClosed, before.dispatchWindowClosed + 1);
    EXPECT_EQ(after.aborted, before.aborted);
    EXPECT_TRUE(PlayerLifecycleSystem::IsSceneChangeBusy(player)) << "原资格未确认撤销，不解冻";
}

TEST(TravelFreezeCapEcs, BeginTravelHandoffInsideWindowIsNotRefusedByTheGate)
{
    // 对照组:窗口内这道闸不生效,且排在 epoch 检查之前 —— 没有 owner_epoch 时走原有的"epoch unknown"分支 Abort。
    const auto player =
        MakeFrozenHandoffPlayer(kCapSelfZone + 1, /*requestedAtMs=*/0, /*markEpoch=*/0, tfc::Clock::now());
    const auto before = Stats();

    PlayerLifecycleSystem::BeginTravelHandoff(kCapPlayerId);

    const auto after = Stats();
    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player));
    EXPECT_TRUE(tlsEcs.actorRegistry.any_of<PlayerTravelHandoffComp>(player));
    EXPECT_EQ(after.aborted, before.aborted);
    EXPECT_EQ(after.dispatchWindowClosed, before.dispatchWindowClosed);
}

TEST(TravelFreezeCapEcs, LateMarkSetErrorOfOlderGenerationLeavesNewHandoffFrozen)
{
    // 冻结上限审查留下的问题:SET 回调的 ERROR 分支只在代际匹配时清 markEpoch,随后的 Abort 却不看代际。
    // 旧一代被上限销毁后同节点重登、又发起了新一代(SET 已发出:requestedAtMs = 456,markEpoch = 7),旧一代(123)
    // 的 ERROR 应答迟到时不得动新一代:不解冻(骨架 I2 / I3),也不按新一代的 markEpoch 登记撤回。
    const auto player = MakeFrozenHandoffPlayer(kCapSelfZone + 1, /*requestedAtMs=*/456, /*markEpoch=*/7, kT0);
    const auto before = Stats();

    PlayerLifecycleSystem::HandleTravelMarkWriteRejected(kCapPlayerId, /*requestedAtMs=*/123, "READONLY");

    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player));
    const auto* travel = tlsEcs.actorRegistry.try_get<PlayerTravelHandoffComp>(player);
    ASSERT_NE(travel, nullptr) << "旧一代的 ERROR 应答不得解冻新一代";
    EXPECT_EQ(travel->requestedAtMs, uint64_t{456});
    EXPECT_EQ(travel->markEpoch, uint64_t{7}) << "也不得清新一代的 markEpoch";
    EXPECT_TRUE(tlsEcs.actorRegistry.any_of<PlayerFrozenComp>(player));
    EXPECT_EQ(Stats().aborted, before.aborted);
    EXPECT_EQ(Stats().resolvedInPlace, before.resolvedInPlace);

    // 对照:本代的 ERROR 应答照旧解冻 + 回 tip;标记确定不存在,不登记撤回。
    PlayerLifecycleSystem::HandleTravelMarkWriteRejected(kCapPlayerId, /*requestedAtMs=*/456, "READONLY");

    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player));
    EXPECT_TRUE(tlsEcs.actorRegistry.any_of<PlayerTravelHandoffComp>(player));
    EXPECT_TRUE(tlsEcs.actorRegistry.any_of<PlayerFrozenComp>(player));
    EXPECT_EQ(Stats().aborted, before.aborted);
    EXPECT_TRUE(PlayerLifecycleSystem::IsSceneChangeBusy(player)) << "mark缺席也必须先撤资格";

    // 实体已不在时同样 no-op(不崩、不计数)。
    tlsEcs.Clear();
    PlayerLifecycleSystem::HandleTravelMarkWriteRejected(kCapPlayerId, /*requestedAtMs=*/456, "READONLY");
    EXPECT_EQ(Stats().aborted, before.aborted);
}

// ============================================================================
// 13. TravelOwnership —— GO-2 根治的源端判定(player_lifecycle.h 的 travel_outcome::ClassifyOwnership 与
// handoff_sql_barrier::kJudgeOutcomeLua;cross-zone-scene-travel.md §12.8 判定表 B4–B9)。纯函数,不需要 Redis / 场景宿主。
// 取证脚本在 Redis 上的行为(只删本族标记、读到回执、与 A2′ / 回滚 Lua 的互斥)由 Go 侧跨语言金样
// go/scene_manager/internal/logic/owner_epoch_crosslang_test.go 在 miniredis 上覆盖;下面用栈构造的正常 Redis
// 应答补测 B5 缺组件时的拒绝采纳。成功采纳后的真实落盘仍靠 runbook B4a / B4b 实跑。
// ============================================================================
#include "proto/scene_manager/storage.pb.h"
#include "player/system/dirty_save_stats.h"

// 严格限定为取证应答入口:借用调用期间有效的 reply,不暴露保存/销毁等私有操作。
class PlayerTravelOutcomeTestAccess
{
public:
    static void JudgeReply(Guid playerId, uint64_t requestedAtMs, uint64_t cachedEpoch,
                           const redisReply& reply)
    {
        PlayerLifecycleSystem::JudgeTravelOutcomeReply(playerId, requestedAtMs, cachedEpoch,
            "B5 missing persisted component regression", travel_outcome::Evidence::kNoReply, &reply);
    }

    // ResolveTravelOutcome 是私有的:应答 / 进场路由 / 看门狗 / 冻结扫描的重做都经它核实归属,这里直接驱动这个共同入口。
    static void Resolve(Guid playerId, uint64_t requestedAtMs, const char* reason, travel_outcome::Evidence evidence)
    {
        PlayerLifecycleSystem::ResolveTravelOutcome(playerId, requestedAtMs, reason, evidence);
    }

    // AbortTravelHandoff 是私有的:存盘看门狗 / 晚发闸 / 冻结上限都经它收口,这里直接驱动这个共同出口。
    static void Abort(Guid playerId, const char* reason)
    {
        PlayerLifecycleSystem::AbortTravelHandoff(playerId, reason);
    }
};


namespace
{
constexpr to::Ownership kAllOwnership[] = {
    to::Ownership::kUnchanged,       to::Ownership::kRolledBackToSelf, to::Ownership::kReceiptAnomaly,
    to::Ownership::kRollbackUnconfirmed,
    to::Ownership::kReturnedToSelf,  to::Ownership::kMovedElsewhere,   to::Ownership::kLocationUnknown,
};
static_assert(std::size(kAllOwnership) == to::kOwnershipCount, "新增结论时补进这张表,并补判定用例");

// B5 的标准形态:缓存 5、标记 "5:t"、回滚之后 7,location 指回本节点本 zone 且记 7,回执是本次标记原文。
constexpr to::OwnershipFacts RolledBackToSelfFacts()
{
    to::OwnershipFacts facts;
    facts.cachedEpoch = 5;
    facts.markEpoch = 5;
    facts.redisEpoch = 7;
    facts.locationParsed = true;
    facts.locationOnSelf = true;
    facts.locationOwnerEpoch = 7;
    facts.receiptIsMine = true;
    return facts;
}

int g_rollbackMissingPersistedLines = 0;

void CountRollbackMissingPersisted(const char* message, int length)
{
    if (std::string_view(message, static_cast<std::size_t>(length)).find(
            "[ZoneTravel][RollbackAdopt] persisted component missing for player ") != std::string_view::npos)
    {
        ++g_rollbackMissingPersistedLines;
    }
    std::fwrite(message, 1, static_cast<std::size_t>(length), stdout);
}
} // namespace

TEST(TravelOwnership, UnchangedEpochWinsRegardlessOfLocation)
{
    // B4:epoch 未变最先判。取证脚本已原子删掉本族标记,"未变"= 此前没放行、此后放不出去 —— location 与回执怎样都不影响。
    for (const bool parsed : {false, true})
    {
        for (const bool onSelf : {false, true})
        {
            for (const bool receipt : {false, true})
            {
                to::OwnershipFacts facts;
                facts.cachedEpoch = 5;
                facts.markEpoch = 5;
                facts.redisEpoch = 5;
                facts.locationParsed = parsed;
                facts.locationOnSelf = parsed && onSelf;
                facts.locationOwnerEpoch = 7;
                facts.receiptIsMine = parsed && receipt;
                EXPECT_EQ(to::ClassifyOwnership(facts), to::Ownership::kUnchanged)
                    << "parsed=" << parsed << " onSelf=" << onSelf << " receipt=" << receipt;
            }
        }
    }
}

TEST(TravelOwnership, ReceiptOfThisHandoffIsAdopted)
{
    static_assert(to::ClassifyOwnership(RolledBackToSelfFacts()) == to::Ownership::kRolledBackToSelf,
                  "判定必须能在编译期求值(纯函数)");
    EXPECT_EQ(to::ClassifyOwnership(RolledBackToSelfFacts()), to::Ownership::kRolledBackToSelf)
        << "回执是本次原文,epoch 至少前进两格且与 location 一致,location 指回本节点:采纳";
}

// 墙钟地板(zone-redis-regression-guard-20261022.md §4.3.1):scene_manager 铸造取 max(观察值 + 1, 当前毫秒),
// 回滚再 +1,所以回滚之后的 epoch 是「毫秒值 + 1」,远大于 markEpoch + 2。交叉校验照旧成立,必须采纳 ——
// 否则每一次推路由失败(以及铸造没确认落盘)的回滚,源端都会判成回执异常、不存盘销毁。
TEST(TravelOwnership, WallClockFloorRollbackIsAdopted)
{
    constexpr uint64_t kRolledBackEpoch = 1'760'000'000'001ULL;
    auto facts = RolledBackToSelfFacts();
    facts.redisEpoch = kRolledBackEpoch;
    facts.locationOwnerEpoch = kRolledBackEpoch;
    EXPECT_EQ(to::ClassifyOwnership(facts), to::Ownership::kRolledBackToSelf);

    facts.locationOwnerEpoch = kRolledBackEpoch - 1; // 键与 location 不一致仍是异常
    EXPECT_EQ(to::ClassifyOwnership(facts), to::Ownership::kReceiptAnomaly);
}

// 两段回执(zone-redis-regression-guard-20261022.md §4.3.4):回执是本次标记原文的待确认形态 = 那次回滚还没确认落盘。
// 交叉校验全部成立也不采纳(B5′);待确认形态带前缀,不可能等于标记原文,B5 认不出它。
TEST(TravelOwnership, PendingRollbackReceiptIsNeverAdopted)
{
    const auto pending = player_ownership::PendingRollbackReceiptValue(5, 456);
    EXPECT_EQ(pending, "pending:5:456") << "与 Go shared/ownerepoch.PendingRollbackReceipt 同一格式";
    EXPECT_NE(pending, player_ownership::HandoffRedisValue(5, 456));
    EXPECT_TRUE(pending.starts_with(player_ownership::kPendingRollbackReceiptPrefix));

    auto facts = RolledBackToSelfFacts();
    facts.receiptIsMine = false;
    facts.pendingReceiptIsMine = true;
    EXPECT_EQ(to::ClassifyOwnership(facts), to::Ownership::kRollbackUnconfirmed) << "交叉校验全部成立也不采纳";

    facts.locationOnSelf = false;
    facts.locationOwnerEpoch = facts.redisEpoch - 1;
    EXPECT_EQ(to::ClassifyOwnership(facts), to::Ownership::kRollbackUnconfirmed) << "不看其余交叉校验";

    facts.redisEpoch = facts.cachedEpoch;
    EXPECT_EQ(to::ClassifyOwnership(facts), to::Ownership::kUnchanged) << "epoch 未变仍最先判";

    facts = RolledBackToSelfFacts();
    facts.receiptIsMine = false;
    facts.pendingReceiptIsMine = true;
    facts.locationParsed = false;
    EXPECT_EQ(to::ClassifyOwnership(facts), to::Ownership::kLocationUnknown) << "location 解析不了就不看回执";
}

// B5′ 走真实取证应答入口:location 带本次标记原文的待确认回执、其余条件都满足 B5。不采纳,epoch 停在缓存值;按"标记已发出"
// 收口:实体不存盘销毁,rollback_unconfirmed 与 mark_sent_destroyed 各 +1,rolled_back_adopted 与 B6 计数不动。
TEST(TravelOwnershipEcs, PendingRollbackReceiptConcludesWithoutAdopting)
{
    ScopedPersistedPlayerCleanup cleanup;
    constexpr uint64_t kCachedEpoch = 5;
    constexpr uint64_t kRollbackEpoch = 7;
    constexpr uint64_t kRequestedAtMs = 457;
    constexpr uint32_t kSelfNodeId = 31;
    const auto player = MakeFrozenHandoffPlayer(kCapSelfZone + 1, kRequestedAtMs, kCachedEpoch, kT0);
    TestLocalNodeInfo().set_node_id(kSelfNodeId);
    tlsEcs.actorRegistry.emplace<PlayerOwnerEpochComp>(player).epoch = kCachedEpoch;

    storage::PlayerLocation location;
    location.set_zone_id(kCapSelfZone);
    location.set_node_id(std::to_string(kSelfNodeId));
    location.set_owner_epoch(kRollbackEpoch);
    location.set_rollback_receipt(player_ownership::PendingRollbackReceiptValue(kCachedEpoch, kRequestedAtMs));
    std::string locationBytes;
    ASSERT_TRUE(location.SerializeToString(&locationBytes));

    // hiredis 回复只在本次同步调用中借用这些栈对象和字符串,不经过连接、不交给 freeReplyObject。
    char epochText[] = "7";
    redisReply epochReply{};
    epochReply.type = REDIS_REPLY_STRING;
    epochReply.str = epochText;
    epochReply.len = sizeof(epochText) - 1;
    redisReply locationReply{};
    locationReply.type = REDIS_REPLY_STRING;
    locationReply.str = locationBytes.data();
    locationReply.len = locationBytes.size();
    redisReply* elements[] = {&epochReply, &locationReply};
    redisReply reply{};
    reply.type = REDIS_REPLY_ARRAY;
    reply.elements = std::size(elements);
    reply.element = elements;

    const auto before = travel_handoff_stats::Read();
    const auto savesBefore = dirty_save_stats::Read();
    PlayerTravelOutcomeTestAccess::JudgeReply(kCapPlayerId, kRequestedAtMs, kCachedEpoch, reply);

    const auto after = travel_handoff_stats::Read();
    EXPECT_EQ(after.rolledBackAdopted, before.rolledBackAdopted) << "待确认回执绝不采纳";
    EXPECT_EQ(after.rollbackUnconfirmed, before.rollbackUnconfirmed + 1);
    EXPECT_EQ(after.markSentDestroyed, before.markSentDestroyed + 1) << "按标记已发出收口";
    EXPECT_EQ(after.rollbackReceiptAnomaly, before.rollbackReceiptAnomaly) << "不混进 B6 的计数";
    EXPECT_EQ(dirty_save_stats::Read().total, savesBefore.total) << "不存盘";
    EXPECT_FALSE(tlsEcs.actorRegistry.valid(player)) << "不存盘销毁";
}

// 回执、回复形状、玩家与交接代际都有效,必须进入真实 B5。缺组件应在采纳 epoch / 解冻之前拒绝。
// 去掉生产 B5 的完整性检查后,epoch 会变成 7、交接和冻结会被摘掉,下面的断言即失败;
// 强制保存仍会被保存提交点的缺组件检查拒绝,所以修前红不依赖空 Redis 客户端崩溃。
TEST(TravelOwnershipEcs, RollbackWithMissingPersistedComponentKeepsFrozenState)
{
    ScopedPersistedPlayerCleanup cleanup;
    constexpr uint64_t kCachedEpoch = 5;
    constexpr uint64_t kRollbackEpoch = 7;
    constexpr uint64_t kRequestedAtMs = 456;
    constexpr uint32_t kSelfNodeId = 31;
    const auto player = MakeFrozenHandoffPlayer(kCapSelfZone + 1, kRequestedAtMs, kCachedEpoch, kT0);
    TestLocalNodeInfo().set_node_id(kSelfNodeId);
    tlsEcs.actorRegistry.emplace<PlayerOwnerEpochComp>(player).epoch = kCachedEpoch;

    PlayerAllData persisted;
    // 与写盘同一个形状(统一入口,带持久 schema 世代),落盘快照才与生产的 marshal 结果可比。
    ASSERT_TRUE(player_persist::MarshalPlayerForPersist(player, kCapPlayerId, persisted));
    auto& persistedSnapshot = tlsEcs.actorRegistry.emplace<PlayerLastPersistedSnapshotComp>(player);
    persistedSnapshot.Replace(persisted);
    // 快照只留证据字段,所以基准取快照自己的字节,不取整份 persisted 的。
    const auto persistedBytes = persistedSnapshot.snapshot->SerializeAsString();
    tlsEcs.actorRegistry.remove<PlayerAssetOpLedgerComp>(player);

    storage::PlayerLocation location;
    location.set_zone_id(kCapSelfZone);
    location.set_node_id(std::to_string(kSelfNodeId));
    location.set_owner_epoch(kRollbackEpoch);
    location.set_rollback_receipt(player_ownership::HandoffRedisValue(kCachedEpoch, kRequestedAtMs));
    std::string locationBytes;
    ASSERT_TRUE(location.SerializeToString(&locationBytes));

    // hiredis 回复只在本次同步调用中借用这些栈对象和字符串,不经过连接、不交给 freeReplyObject。
    char epochText[] = "7";
    redisReply epochReply{};
    epochReply.type = REDIS_REPLY_STRING;
    epochReply.str = epochText;
    epochReply.len = sizeof(epochText) - 1;
    redisReply locationReply{};
    locationReply.type = REDIS_REPLY_STRING;
    locationReply.str = locationBytes.data();
    locationReply.len = locationBytes.size();
    redisReply* elements[] = {&epochReply, &locationReply};
    redisReply reply{};
    reply.type = REDIS_REPLY_ARRAY;
    reply.elements = std::size(elements);
    reply.element = elements;

    storage::PlayerLocation parsedLocation;
    ASSERT_TRUE(player_ownership::ParsePlayerLocationElement(&locationReply, parsedLocation));
    auto facts = RolledBackToSelfFacts();
    facts.locationParsed = true;
    facts.locationOnSelf = parsedLocation.zone_id() == GetZoneId() &&
        parsedLocation.node_id() == std::to_string(GetNodeInfo().node_id());
    facts.locationOwnerEpoch = parsedLocation.owner_epoch();
    facts.receiptIsMine = parsedLocation.rollback_receipt() ==
        player_ownership::HandoffRedisValue(kCachedEpoch, kRequestedAtMs);
    ASSERT_EQ(to::ClassifyOwnership(facts), to::Ownership::kRolledBackToSelf);
    ASSERT_EQ(tlsEcs.actorRegistry.get<PlayerTravelHandoffComp>(player).requestedAtMs, kRequestedAtMs);
    const auto before = travel_handoff_stats::Read();
    const auto savesBefore = dirty_save_stats::Read();
    g_rollbackMissingPersistedLines = 0;
    muduo::Logger::setOutput(CountRollbackMissingPersisted);
    PlayerTravelOutcomeTestAccess::JudgeReply(kCapPlayerId, kRequestedAtMs, kCachedEpoch, reply);
    muduo::Logger::setOutput(WriteLogToStdout);

    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player));
    ASSERT_TRUE((tlsEcs.actorRegistry.all_of<PlayerTravelHandoffComp, PlayerFrozenComp, PlayerOwnerEpochComp>(player)));
    EXPECT_EQ(tlsEcs.actorRegistry.get<PlayerOwnerEpochComp>(player).epoch, kCachedEpoch);
    const auto& travel = tlsEcs.actorRegistry.get<PlayerTravelHandoffComp>(player);
    EXPECT_EQ(travel.requestedAtMs, kRequestedAtMs);
    EXPECT_EQ(travel.markEpoch, kCachedEpoch);
    EXPECT_EQ(travel_handoff_stats::Read().rolledBackAdopted, before.rolledBackAdopted);
    EXPECT_EQ(travel_handoff_stats::Read().aborted, before.aborted);
    EXPECT_EQ(travel_handoff_stats::Read().verifyDeferred, before.verifyDeferred);
    EXPECT_EQ(dirty_save_stats::Read().total, savesBefore.total);
    EXPECT_EQ(g_rollbackMissingPersistedLines, 1) << "必须命中 B5 缺组件拒绝,不能因坏回复或代际不符伪绿";
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerAssetOpLedgerComp>(player));
    EXPECT_EQ(tlsEcs.actorRegistry.get<PlayerLastPersistedSnapshotComp>(player).snapshot->SerializeAsString(), persistedBytes);
}

// B4 走真实取证应答入口,本宿主没有玩家域 Redis:恢复脚本(kResumeFenceLua)发不出去,结果未知。保持冻结、固定恢复候选、
// 计 verify_deferred 并记下还欠一次核实(由 1s 冻结扫描按同一候选重发),不解冻、不销毁、不清 markEpoch。
// Redis 断着时扫描不重做也不重复计数(cross-zone-scene-travel.md「2026-12-22 核实没有结果改由冻结扫描重做」)。
TEST(TravelOwnershipEcs, UnchangedOwnershipWithResumeOutcomeUnknownKeepsFrozenUntilTheSweepRetries)
{
    ScopedPersistedPlayerCleanup cleanup;
    constexpr uint64_t kCachedEpoch = 5;
    constexpr uint64_t kRequestedAtMs = 458;
    const auto player = MakeFrozenHandoffPlayer(kCapSelfZone + 1, kRequestedAtMs, kCachedEpoch, kT0);
    const std::string holder = "5|explicit-test-scene|1|" + std::string(32, 'a') + "|H|" + std::string(32, 'b');
    auto& owner = tlsEcs.actorRegistry.emplace<PlayerOwnerEpochComp>(player);
    owner.epoch = kCachedEpoch;
    owner.handoffFence = holder;
    const auto revoked = handoff_sql_barrier::RotateFence(holder, handoff_sql_barrier::FenceState::kRevoked);
    ASSERT_TRUE(revoked);
    {
        auto& travel = tlsEcs.actorRegistry.get<PlayerTravelHandoffComp>(player);
        travel.holderFence = holder;
        travel.revokedFence = *revoked; // ResolveTravelOutcome 发取证脚本之前固定的撤销候选
    }

    // epoch 未变(5)→ B4;location 为 NIL 不影响 B4。栈上的回复只在本次同步调用中借用。
    char epochText[] = "5";
    redisReply epochReply{};
    epochReply.type = REDIS_REPLY_STRING;
    epochReply.str = epochText;
    epochReply.len = sizeof(epochText) - 1;
    redisReply locationReply{};
    locationReply.type = REDIS_REPLY_NIL;
    redisReply* elements[] = {&epochReply, &locationReply};
    redisReply reply{};
    reply.type = REDIS_REPLY_ARRAY;
    reply.elements = std::size(elements);
    reply.element = elements;

    const auto before = travel_handoff_stats::Read();
    PlayerTravelOutcomeTestAccess::JudgeReply(kCapPlayerId, kRequestedAtMs, kCachedEpoch, reply);

    const auto after = travel_handoff_stats::Read();
    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player)) << "恢复结果未知:不销毁";
    ASSERT_TRUE((tlsEcs.actorRegistry.all_of<PlayerTravelHandoffComp, PlayerFrozenComp>(player))) << "恢复没确认:不解冻";
    const auto& pending = tlsEcs.actorRegistry.get<PlayerTravelHandoffComp>(player);
    EXPECT_FALSE(pending.resumeFence.empty()) << "恢复候选已固定,重发只重放同一候选";
    EXPECT_EQ(pending.resumeOwnerEpoch, kCachedEpoch);
    EXPECT_FALSE(pending.cancellationPending) << "没发出去,没有在途的恢复";
    EXPECT_EQ(pending.revokedFence, *revoked);
    EXPECT_EQ(pending.markEpoch, kCachedEpoch) << "恢复确认之前不清 markEpoch";
    EXPECT_EQ(tlsEcs.actorRegistry.get<PlayerOwnerEpochComp>(player).handoffFence, holder);
    EXPECT_TRUE(pending.verifyRetryReason.has_value()) << "an unknown resume outcome still owes one verification";
    EXPECT_EQ(after.verifyDeferred, before.verifyDeferred + 1);
    EXPECT_EQ(after.aborted, before.aborted);
    EXPECT_EQ(after.resolvedInPlace, before.resolvedInPlace);
    EXPECT_EQ(after.markSentDestroyed, before.markSentDestroyed);

    PlayerLifecycleSystem::EnforceTravelFreezeCaps(kT0 + 1s);
    ASSERT_TRUE(tlsEcs.actorRegistry.all_of<PlayerTravelHandoffComp>(player));
    EXPECT_TRUE(tlsEcs.actorRegistry.get<PlayerTravelHandoffComp>(player).verifyRetryReason.has_value())
        << "the sweep must keep the owed verification while redis is down";
    EXPECT_EQ(travel_handoff_stats::Read().verifyDeferred, before.verifyDeferred + 1)
        << "a sweep without redis neither retries nor counts";
}

TEST(TravelOwnership, ReturnedAfterGrantIsNotMistakenForRollback)
{
    // 反例原样(§12.8 第五节):先放行给 B(6),A 的应答丢失;B 又以 "6:u" 交接回 A(7,location 写回 A 的新字节,
    // 没有回执)。与上一条数值完全相同,只差回执:永远不采纳,销毁(不回档、不双持有)。
    auto facts = RolledBackToSelfFacts();
    facts.receiptIsMine = false;
    EXPECT_EQ(to::ClassifyOwnership(facts), to::Ownership::kReturnedToSelf);
    EXPECT_NE(to::ClassifyOwnership(facts), to::Ownership::kRolledBackToSelf);
}

TEST(TravelOwnership, ReceiptWithFailedCrossCheckIsAnomaly)
{
    struct Case
    {
        std::string_view name;
        to::OwnershipFacts facts;
    };
    std::vector<Case> cases;
    {
        auto facts = RolledBackToSelfFacts();
        facts.redisEpoch = 6; // 只前进一格(不是 bump 回滚的形态)
        facts.locationOwnerEpoch = 6;
        cases.push_back({"redis=6", facts});
    }
    {
        auto facts = RolledBackToSelfFacts();
        facts.redisEpoch = 9; // 回滚之后键又前进过,location 还记着回滚值(回滚之后的任何落点都会整条重写 location)
        facts.locationOwnerEpoch = 7;
        cases.push_back({"redis=9,locEpoch=7", facts});
    }
    {
        auto facts = RolledBackToSelfFacts();
        facts.markEpoch = UINT64_MAX - 1; // markEpoch + 2 会溢出:不可能是真实的回滚
        facts.cachedEpoch = UINT64_MAX - 1;
        facts.redisEpoch = UINT64_MAX;
        facts.locationOwnerEpoch = UINT64_MAX;
        cases.push_back({"markEpoch=max-1", facts});
    }
    {
        auto facts = RolledBackToSelfFacts();
        facts.locationOwnerEpoch = 6; // location 记的 epoch 与键不一致(键被淘汰后补种 / 写坏)
        cases.push_back({"locEpoch=6", facts});
    }
    {
        auto facts = RolledBackToSelfFacts();
        facts.locationOnSelf = false; // location 不指回本节点本 zone
        cases.push_back({"onSelf=false", facts});
    }
    {
        auto facts = RolledBackToSelfFacts();
        facts.markEpoch = 4; // 写标记用的 epoch 不是缓存值
        cases.push_back({"markEpoch=4", facts});
    }
    {
        auto facts = RolledBackToSelfFacts();
        facts.markEpoch = 0; // SET 没发出去过,不可能有本次回执
        cases.push_back({"markEpoch=0", facts});
    }
    for (const auto &c : cases)
    {
        EXPECT_EQ(to::ClassifyOwnership(c.facts), to::Ownership::kReceiptAnomaly) << c.name;
    }
}

TEST(TravelOwnership, MovedElsewhereUnknownAndEvictedKey)
{
    to::OwnershipFacts moved;
    moved.cachedEpoch = 5;
    moved.markEpoch = 5;
    moved.redisEpoch = 6;
    moved.locationParsed = true;
    moved.locationOnSelf = false;
    moved.locationOwnerEpoch = 6;
    EXPECT_EQ(to::ClassifyOwnership(moved), to::Ownership::kMovedElsewhere) << "B8:已放行到别处";

    auto unknown = moved;
    unknown.locationParsed = false;
    unknown.locationOnSelf = false;
    EXPECT_EQ(to::ClassifyOwnership(unknown), to::Ownership::kLocationUnknown) << "B9:location 缺失 / 写坏";

    auto evicted = moved;
    evicted.redisEpoch = 0; // 纯判定的防御性质:脚本对缺键 / 0 回 ERROR(走 B2),读数到不了这里,万一到了也不采纳
    evicted.locationOnSelf = true;
    evicted.locationOwnerEpoch = 5;
    EXPECT_EQ(to::ClassifyOwnership(evicted), to::Ownership::kReturnedToSelf) << "B7:键被淘汰,不采纳";

    auto evictedWithReceipt = evicted;
    evictedWithReceipt.receiptIsMine = true;
    EXPECT_EQ(to::ClassifyOwnership(evictedWithReceipt), to::Ownership::kReceiptAnomaly)
        << "B6:回执对上但 epoch 读成 0,交叉校验不成立";

    for (const auto &facts : {moved, unknown, evicted, evictedWithReceipt})
    {
        EXPECT_NE(to::ClassifyOwnership(facts), to::Ownership::kRolledBackToSelf);
    }
}

TEST(TravelOwnership, NameTableCoversEveryVerdict)
{
    for (const auto ownership : kAllOwnership)
    {
        const std::string name = to::OwnershipName(ownership);
        EXPECT_FALSE(name.empty()) << "ownership=" << static_cast<uint32_t>(ownership);
        EXPECT_NE(name, "?") << "ownership=" << static_cast<uint32_t>(ownership);
    }
    EXPECT_STREQ(to::OwnershipName(to::Ownership::kCount), "?") << "越界不能读出数组外";
}

TEST(TravelOwnership, JudgeRevokesOriginalHolderBeforeReadingOwnership)
{
    const std::string lua = handoff_sql_barrier::kJudgeOutcomeLua;
    const auto hset = lua.find("redis.call('HSET'");
    const auto del = lua.find("redis.call('DEL'");
    ASSERT_NE(hset, std::string::npos);
    ASSERT_NE(del, std::string::npos);
    EXPECT_LT(lua.find("if not types3()"), hset);
    EXPECT_LT(lua.find("raw~=ARGV[1] and raw~=ARGV[2] and raw~=ARGV[3]"), hset);
    EXPECT_LT(hset, del);
    EXPECT_LT(del, lua.rfind("return {owner,")) << "撤资格那一支:先写 R、再删本族标记、最后才回读数";
    // 整段只有这两处写,各一次:撤资格那一支的 HSET 无条件执行,只读副本 / MISCONF / OOM 时它被拒、脚本中止回 ERROR,
    // 不会"写失败、读成功"(脚本不带 #!lua,靠的就是这一条)。
    EXPECT_EQ(lua.find("redis.call('HSET'", hset + 1), std::string::npos);
    EXPECT_EQ(lua.find("redis.call('DEL'", del + 1), std::string::npos);
    EXPECT_EQ(lua.find("redis.call('SET'"), std::string::npos);
    EXPECT_EQ(lua.find("DEL',KEYS[1]"), std::string::npos) << "不删owner";
    EXPECT_EQ(lua.find("DEL',location"), std::string::npos) << "不删location";
}

// 原件已被别人取代(目标节点已登记 / 别的会话已接任,源端漏收了应答)是正常结局,不是 ERROR:脚本在任何写之前返回同形读数,
// 交给 ClassifyOwnership 按 owner_epoch 判(cross-zone-scene-travel.md「2026-12-08 取证脚本:原件已被取代只回读数」)。
// Redis 上的行为(一个字节不写)由 Go 侧 TestSourceJudgeScriptDeletesOnlyItsOwnLineageAndSeesReceipt 的
// superseded_holder_returns_readings_without_any_write 在 miniredis 上覆盖。
TEST(TravelOwnership, JudgeLeavesASupersededQualificationUntouched)
{
    const std::string lua = handoff_sql_barrier::kJudgeOutcomeLua;
    const auto superseded =
        lua.find("if raw~=ARGV[1] and raw~=ARGV[2] and raw~=ARGV[3] then return {owner,redis.call('GET',location)} end");
    ASSERT_NE(superseded, std::string::npos) << "被取代那一支必须回读数,不能回 ERROR";
    EXPECT_EQ(lua.find("outcome superseded"), std::string::npos);
    EXPECT_LT(lua.find("if not uint(owner)"), superseded) << "回出去的 owner_epoch 也要先校验";
    EXPECT_LT(superseded, lua.find("redis.call('HSET'")) << "在任何写之前返回";
    EXPECT_LT(superseded, lua.find("redis.call('DEL'")) << "在任何写之前返回";
}

// ============================================================================
// 14. RelocateConfirm —— 疏散 / 排空改派的待确认表(relocate_confirm.h;cross-zone-scene-travel.md
//     「CPP-3 疏散 / 排空改派的待确认表」):票据作废、应答 / 传输失败按关联号认领、核实读数的裁决、settle 规则、
//     凭证补写的六值判定、无法核实时的盲踢规则,以及 Table 的阶段迁移与到期归类。纯函数与纯容器的用例时间一律注入
//     (单调时钟的相对偏移,复用第 12 节的 kT0),不读任何时钟。节尾是无 scene_manager / gate / Redis 宿主里的
//     ECS 级接缝(RelocateConfirmEcs.*):登记与进场 Reconcile 走真实的单调时钟,扫描时刻以它为基准加偏移注入。
// ============================================================================
#include "services/scene/player/system/relocate_confirm.h"
#include "services/scene/player/system/hosted_presence.h" // 托管归位的心跳与归位信息(文件末尾一节)
#include "modules/scene/comp/scene_comp.h"      // SceneEntityComp:ECS 用例把玩家放进源场景
#include <proto/scene/scene_info.pb.h>          // SceneInfoComp
#include <algorithm>                            // std::max(本节直接用到,不靠 relocate_confirm.h 传递包含)
#include <ostream>                              // 下面给枚举写的 PrintTo
#include <utility>                              // std::pair

// 让 gtest 在断言失败时打出枚举的名字,而不是「1-byte object <02>」。relocate_confirm.h 刻意不含 <ostream>,
// 所以写在测试里;放进枚举所在的命名空间,gtest 靠 ADL 找到它。只影响失败时的输出,不影响任何断言的真假。
namespace relocate_confirm
{
inline void PrintTo(Phase value, std::ostream *os) { *os << PhaseName(value); }
inline void PrintTo(Evidence value, std::ostream *os) { *os << EvidenceName(value); }
inline void PrintTo(Expectation value, std::ostream *os) { *os << ExpectationName(value); }
inline void PrintTo(Verdict value, std::ostream *os) { *os << VerdictName(value); }
inline void PrintTo(VerifyAction value, std::ostream *os) { *os << VerifyActionName(value); }
inline void PrintTo(LandingAction value, std::ostream *os) { *os << LandingActionName(value); }
inline void PrintTo(TicketDecision value, std::ostream *os) { *os << TicketDecisionName(value); }
inline void PrintTo(Outcome value, std::ostream *os) { *os << OutcomeName(value); }
inline void PrintTo(GatePushResult value, std::ostream *os) { *os << GatePushResultName(value); }
inline void PrintTo(MarkWrite value, std::ostream *os) { *os << MarkWriteName(value); }
inline void PrintTo(ClaimAction value, std::ostream *os) { *os << ClaimActionName(value); }
inline void PrintTo(CredentialAction value, std::ostream *os) { *os << CredentialActionName(value); }
} // namespace relocate_confirm

namespace
{
namespace rc = relocate_confirm;

constexpr uint64_t kRelocatePlayerA = 950400001;
constexpr uint64_t kRelocatePlayerB = 950400002;
constexpr uint64_t kRelocatePlayerC = 950400003;
constexpr uint32_t kRelocateSelfZone = 3;
constexpr uint64_t kRelocateSourceScene = 77;

constexpr rc::Phase kAllRelocatePhases[] = {
    rc::Phase::kMarkWriting,
    rc::Phase::kAwaitingReply,
    rc::Phase::kVerifying,
    rc::Phase::kLanding,
};
static_assert(std::size(kAllRelocatePhases) == rc::kPhaseCount, "新增阶段时补进这张表,并补认领 / 受理判据的用例");

constexpr rc::Evidence kAllRelocateEvidence[] = {
    rc::Evidence::kNotSent,          rc::Evidence::kReplyRejected,    rc::Evidence::kReplySucceeded,
    rc::Evidence::kNoReply,          rc::Evidence::kTransportFailed,  rc::Evidence::kLandingAbandoned,
    rc::Evidence::kLandingTimeout,
};
static_assert(std::size(kAllRelocateEvidence) == rc::kEvidenceCount, "新增证据时补进这张表,并补三个踢线 / 读时机判定的用例");

constexpr rc::Verdict kAllRelocateVerdicts[] = {
    rc::Verdict::kAbsent,          rc::Verdict::kUnchanged,     rc::Verdict::kMovedHere,
    rc::Verdict::kMovedElsewhere,  rc::Verdict::kIndeterminate,
};
static_assert(std::size(kAllRelocateVerdicts) == rc::kVerdictCount, "新增读数结论时补进这张表,并补裁决 / 凭证用例");

// (playerId, seq):CollectDue 三个列表里的元素。
using RelocateKey = std::pair<uint64_t, uint64_t>;

// 表机制用例用的固定预算:settle 15s、等完成通知 30s。表只按调用方给的预算排时刻,这些用例验的是相对时刻,
// 与当前配置无关,所以不从 BudgetsFor 派生(2026-11-12 settle 下限由 15s 调到 19s 时,这里的相对时刻断言不必跟着重算)。
// 当前配置派生出的预算由 RelocateConfirmBudgets 两条用例单独钉;接真实粘合层的用例按 kSmSettleWindow 写。
constexpr rc::Budgets RelocateBudgets()
{
    return rc::Budgets{15s, 30s};
}

rc::Registration MakeRelocateRegistration(uint64_t playerId, bool earlierEnterSceneMayReply = false)
{
    rc::Registration registration;
    registration.playerId = playerId;
    registration.sessionId = kSessionAtExit;
    registration.gateNodeId = 1;
    registration.gateInstanceId = "gate-uuid";
    registration.ownerEpoch = 5;
    registration.sourceSceneId = kRelocateSourceScene;
    registration.earlierEnterSceneMayReply = earlierEnterSceneMayReply;
    return registration;
}

// 登记一条并返回表内指针。Table 用例里没有结清动作,指针在用例内一直有效(节点式容器,再登记别人也不失效)。
rc::Entry *AddRelocateEntry(rc::Table &table, uint64_t playerId, rc::Clock::time_point now,
                            bool earlierEnterSceneMayReply = false)
{
    std::optional<rc::Entry> superseded;
    const uint64_t seq =
        table.Add(MakeRelocateRegistration(playerId, earlierEnterSceneMayReply), now, RelocateBudgets(), superseded);
    EXPECT_NE(seq, 0u);
    EXPECT_FALSE(superseded.has_value());
    return table.Find(playerId, seq);
}

bool RelocateDueIsEmpty(const rc::Table::Due &due)
{
    return due.toVerify.empty() && due.verifyExpired.empty() && due.landingToCheck.empty() &&
           due.markWriteTimedOut == 0 && due.replyTimedOut == 0;
}

// 一份「没变」的标准读数:location 在、解析成功、指向本节点本 zone 的源场景,不在疏散。用例各改一项。
constexpr rc::PlacementFacts RelocatePlacementFacts(rc::Expectation expectation)
{
    rc::PlacementFacts facts;
    facts.expectation = expectation;
    facts.present = true;
    facts.parsed = true;
    facts.locationZoneId = kRelocateSelfZone;
    facts.selfZoneId = kRelocateSelfZone;
    facts.nodeIsSelf = true;
    facts.locationSceneId = kRelocateSourceScene;
    facts.sourceSceneId = kRelocateSourceScene;
    facts.evacuating = false;
    return facts;
}

// 记法:(读数结论, 读到的 owner_epoch, 已有同代标记, 本节点可能持有, 身份已确认, dev 旁路)。
constexpr rc::CredentialAction DecideRelocateCredential(rc::Verdict verdict, uint64_t redisOwnerEpoch,
                                                        bool markCarriesEpoch, bool localHolderPossible,
                                                        bool identityConfirmed, bool devUnsafeCrossNode)
{
    rc::CredentialFacts facts;
    facts.verdict = verdict;
    facts.redisOwnerEpoch = redisOwnerEpoch;
    facts.markCarriesEpoch = markCarriesEpoch;
    facts.localHolderPossible = localHolderPossible;
    facts.identityConfirmed = identityConfirmed;
    facts.devUnsafeCrossNode = devUnsafeCrossNode;
    return rc::DecideCredential(facts);
}

template <typename Enum>
void ExpectRelocateNamesCoverEveryValue(const char *enumName, std::size_t count, const char *(*nameOf)(Enum))
{
    for (std::size_t i = 0; i < count; ++i)
    {
        const std::string name = nameOf(static_cast<Enum>(i));
        EXPECT_FALSE(name.empty()) << enumName << "=" << i;
        EXPECT_NE(name, "?") << enumName << "=" << i;
    }
    EXPECT_STREQ(nameOf(static_cast<Enum>(count)), "?") << enumName << ":越界不能读出数组外";
}
} // namespace

// ── 票据作废、更早请求、认领 ──

TEST(RelocateConfirmTicket, ClientGoneOrReplacedSessionVoidsTheTicket)
{
    // 记法:(clientDisconnected, currentSessionBound, currentIsTicketSession)。
    static_assert(rc::DecideTicket(false, true, true) == rc::TicketDecision::kDispatch,
                  "判定必须能在编译期求值(纯函数)");
    EXPECT_EQ(rc::DecideTicket(true, true, true), rc::TicketDecision::kVoidClientGone);
    EXPECT_EQ(rc::DecideTicket(true, false, false), rc::TicketDecision::kVoidClientGone)
        << "clientDisconnected 优先:会话已死,给它改派只会把 location 留在一个从未载入该玩家的节点上";
    EXPECT_EQ(rc::DecideTicket(false, true, false), rc::TicketDecision::kVoidSessionReplaced);
    EXPECT_EQ(rc::DecideTicket(false, true, true), rc::TicketDecision::kDispatch);
    EXPECT_EQ(rc::DecideTicket(false, false, false), rc::TicketDecision::kDispatch)
        << "快照已无会话不是「换了一条会话」的证据:仍按票据派发";
}

TEST(RelocateConfirmTicket, ReentryCancelsTheTicketExceptForTheSameSessionWhileEvacuating)
{
    // 记法:(evacuating, reentrySessionBound, reentryIsTicketSession, exitSawClientDisconnect)。进场路由把玩家带回
    // 本节点时,还没派发的票据作废不作废。
    static_assert(rc::CancelsTicketOnReentry(false, true, true, false), "判定必须能在编译期求值(纯函数)");
    // 平时一律作废:那次退出不会再正常收尾,留着票据只会在下一次、会话已换的退出里被误消费。
    for (const bool bound : {false, true})
    {
        for (const bool sameSession : {false, true})
        {
            for (const bool clientGone : {false, true})
            {
                EXPECT_TRUE(rc::CancelsTicketOnReentry(false, bound, sameSession, clientGone))
                    << "bound=" << bound << " same_session=" << sameSession << " client_gone=" << clientGone;
            }
        }
    }
    // 整节点疏散中,只有「票据那同一条有效会话、且被打断的那次退出没记过客户端断线」的进场留着票据:进场若取消了
    // 他的退出,他留在将死的节点上,而疏散只发一轮票,删掉的话既不改派也不踢。
    EXPECT_FALSE(rc::CancelsTicketOnReentry(true, true, true, false));
    EXPECT_TRUE(rc::CancelsTicketOnReentry(true, true, false, false)) << "另一条有效会话:票据里的旧会话已死";
    // 会话 0 / 无效会话必须在这里作废:进场会把实体的会话快照清成无效,而 DecideTicket 把「没有会话」当成
    // 「不是换了会话的证据」照发 —— 留着就会按票据里的旧会话改派。
    EXPECT_TRUE(rc::CancelsTicketOnReentry(true, false, false, false));
    EXPECT_TRUE(rc::CancelsTicketOnReentry(true, false, true, false)) << "会话无效时「相等」没有意义,同样作废";
    EXPECT_EQ(rc::DecideTicket(false, false, false), rc::TicketDecision::kDispatch) << "上一条注释依赖的前提";
    // 那次退出已经记过客户端断线:取消退出会把意图组件上的断线位一起摘掉,下一次退出就不知道这条会话死过了,
    // 留着票据等于给一条判过「已断线」的会话改派 —— 作废。
    EXPECT_TRUE(rc::CancelsTicketOnReentry(true, true, true, true));
    EXPECT_EQ(rc::DecideTicket(true, true, true), rc::TicketDecision::kVoidClientGone)
        << "断线位若还在,票据判定自己就会作废;这里兜的是它被摘掉之后";
}

// 托管票据(离线托管的角色,player-connection-lost-hold.md §4.3):断线是它的前提,不按 clientDisconnected 作废;只看实体有没有
// 又绑上活会话、登录身份还是不是票据那一次。
TEST(RelocateConfirmTicket, HostedTicketFollowsTheLoginIdentityNotTheDisconnect)
{
    // 记法:(currentSessionBound, identityIsTicketIdentity)。
    static_assert(rc::DecideHostedTicket(false, true) == rc::TicketDecision::kDispatch, "判定必须能在编译期求值(纯函数)");
    EXPECT_EQ(rc::DecideHostedTicket(false, true), rc::TicketDecision::kDispatch)
        << "保留中的角色退出时意图已记 clientDisconnected,托管票据照样派发";
    EXPECT_EQ(rc::DecideHostedTicket(true, true), rc::TicketDecision::kVoidSessionReplaced)
        << "实体又绑上了活会话:新登录接回过,已不是离线托管";
    EXPECT_EQ(rc::DecideHostedTicket(false, false), rc::TicketDecision::kVoidSessionReplaced) << "登录身份已不是票据那一次";
    EXPECT_EQ(rc::DecideHostedTicket(true, false), rc::TicketDecision::kVoidSessionReplaced);
    EXPECT_EQ(rc::DecideTicket(true, false, false), rc::TicketDecision::kVoidClientGone)
        << "对照:同样的退出意图按在线票据判会作废,这正是托管票据不能走 DecideTicket 的原因";
}

// 托管条目的有界重发(relocate_confirm::ShouldResendHosted):只在仍在源场景、且能证明 scene_manager 没有放行本次改派时重发。
TEST(RelocateConfirmHosted, ResendOnlyWhenSceneManagerCannotHaveGrantedTheRelocate)
{
    using rc::Evidence;
    using rc::Verdict;
    static_assert(rc::ShouldResendHosted(true, Evidence::kNotSent, Verdict::kUnchanged, false, 0), "判定必须能在编译期求值");
    for (const Evidence evidence : {Evidence::kNotSent, Evidence::kNoReply, Evidence::kTransportFailed})
    {
        EXPECT_TRUE(rc::ShouldResendHosted(true, evidence, Verdict::kUnchanged, false, 0)) << rc::EvidenceName(evidence);
        EXPECT_TRUE(rc::ShouldResendHosted(true, evidence, Verdict::kUnchanged, false, rc::kMaxHostedResends - 1))
            << rc::EvidenceName(evidence);
        EXPECT_FALSE(rc::ShouldResendHosted(true, evidence, Verdict::kUnchanged, false, rc::kMaxHostedResends))
            << "次数用尽:" << rc::EvidenceName(evidence);
        EXPECT_FALSE(rc::ShouldResendHosted(false, evidence, Verdict::kUnchanged, true, 0))
            << "在线条目不重发:被踢的客户端自己重登就是重试";
    }
    EXPECT_TRUE(rc::ShouldResendHosted(true, Evidence::kReplyRejected, Verdict::kUnchanged, true, 0));
    EXPECT_FALSE(rc::ShouldResendHosted(true, Evidence::kReplyRejected, Verdict::kUnchanged, false, 0))
        << "拒绝码不可重试(形状不对 / 换手门不认标记 / 会话已被取代):重发也一样";
    EXPECT_FALSE(rc::ShouldResendHosted(true, Evidence::kReplySucceeded, Verdict::kUnchanged, true, 0))
        << "放行过的不重发:读到没变只可能是原样放回源场景,托管落点会送回本节点";
    EXPECT_FALSE(rc::ShouldResendHosted(true, Evidence::kLandingAbandoned, Verdict::kUnchanged, true, 0))
        << "落点已提交到本节点:补救归目标节点的看护,不是重新问 scene_manager";
    EXPECT_FALSE(rc::ShouldResendHosted(true, Evidence::kLandingTimeout, Verdict::kUnchanged, true, 0));
    for (const Verdict verdict : {Verdict::kAbsent, Verdict::kMovedHere, Verdict::kMovedElsewhere, Verdict::kIndeterminate})
    {
        EXPECT_FALSE(rc::ShouldResendHosted(true, Evidence::kNotSent, verdict, true, 0))
            << "只在仍在源场景时重发:" << rc::VerdictName(verdict);
    }

    ASSERT_EQ(rc::kMaxHostedResends, 2u);
    EXPECT_TRUE(rc::HostedResendDelay(0) == std::optional<rc::Clock::duration>(5s));
    EXPECT_TRUE(rc::HostedResendDelay(1) == std::optional<rc::Clock::duration>(20s));
    EXPECT_FALSE(rc::HostedResendDelay(rc::kMaxHostedResends).has_value());
    // 最坏情形下全部发送(首发 + 重发)各等满一个完成通知预算,再加上两次重发前的等待,仍在派发时所写标记的 TTL 之内:
    // 重发沿用那份标记,不新写任何键。
    const auto budgets = rc::BudgetsFor(grpc_call_deadline::Get(eNodeType::SceneManagerNodeService));
    rc::Clock::duration worst = budgets.replyWait;
    for (uint32_t i = 0; i < rc::kMaxHostedResends; ++i)
    {
        worst += *rc::HostedResendDelay(i) + budgets.replyWait;
    }
    EXPECT_TRUE(worst < std::chrono::seconds(player_ownership::kHandoffMarkTtlSec))
        << "worst_ms=" << std::chrono::duration_cast<std::chrono::milliseconds>(worst).count();
}

// 托管改派被拒之后可重试的码:必须是应答证明的落点写之前的拒绝,且拒因会自己消失。
TEST(RelocateConfirmHosted, OnlyTransientRejectionsBeforeAnyWriteAreRetryable)
{
    using Lifecycle = PlayerLifecycleSystem;
    static_assert(Lifecycle::SmRejectionRetryableForHostedRelocate(Lifecycle::kSmErrNoAvailableNode, true), "编译期可求值");
    for (const uint32_t code : {Lifecycle::kSmErrNoAvailableNode, Lifecycle::kSmErrInvalidNodeID, Lifecycle::kSmErrRedis,
                                Lifecycle::kSmErrSceneReentryBarrier, Lifecycle::kSmErrHomeZoneUnavailable})
    {
        EXPECT_TRUE(Lifecycle::SmRejectionRetryableForHostedRelocate(code, true)) << "code=" << code;
        EXPECT_TRUE(Lifecycle::SmRejectedBeforeAnyPlacementWrite(code)) << "可重试的码必须早于任何落点写:code=" << code;
        // 应答没明说(旧版 scene_manager,或本次执行写过落点 / 推过路由):不重发,只会早一点结清(scene-enter-chain-residuals.md §15)。
        EXPECT_FALSE(Lifecycle::SmRejectionRetryableForHostedRelocate(code, false)) << "code=" << code;
    }
    for (const uint32_t code : {0u, 3u, 7u, 19u, Lifecycle::kSmErrInvalidGateID, Lifecycle::kSmErrHandoffPending,
                                Lifecycle::kSmErrPlacementSessionSuperseded})
    {
        EXPECT_FALSE(Lifecycle::SmRejectionRetryableForHostedRelocate(code, true)) << "code=" << code;
    }
}

// 主动选线被拒时玩家要看得到真实原因(world-channel-switch.md §3.3):三个业务拒绝各有自己的 tip,其余一律是通用的换图失败。
// 换图 / 交接失败的其它码(18 走交接、不会到这里)也不许冒充选线原因,否则客户端会显示错的原因。
TEST(SceneChangeRejectionTip, ChannelPickReasonsAreDistinctAndEverythingElseIsGeneric)
{
    using Lifecycle = PlayerLifecycleSystem;
    // 数值手抄自 go/scene_manager/internal/constants/errors.go;Go 那一侧由 channel_pick_test.go 的 TestChannelErrorCodes 钉住。
    EXPECT_EQ(Lifecycle::kSmErrChannelUnavailable, 22u);
    EXPECT_EQ(Lifecycle::kSmErrChannelFull, 23u);
    EXPECT_EQ(Lifecycle::kSmErrChannelSwitchCooldown, 24u);

    EXPECT_EQ(Lifecycle::SceneChangeRejectionTip(Lifecycle::kSmErrChannelUnavailable),
              static_cast<uint32_t>(kSceneChannelUnavailable));
    EXPECT_EQ(Lifecycle::SceneChangeRejectionTip(Lifecycle::kSmErrChannelFull), static_cast<uint32_t>(kEnterSceneSceneFull));
    EXPECT_EQ(Lifecycle::SceneChangeRejectionTip(Lifecycle::kSmErrChannelSwitchCooldown),
              static_cast<uint32_t>(kSceneChannelSwitchCooldown));
    for (const uint32_t code : {1u, 2u, 7u, 19u, Lifecycle::kSmErrRedis, Lifecycle::kSmErrSceneReentryBarrier,
                                Lifecycle::kSmErrHomeZoneUnavailable, Lifecycle::kSmErrPlacementSessionSuperseded, 999u})
    {
        EXPECT_EQ(Lifecycle::SceneChangeRejectionTip(code), static_cast<uint32_t>(kEnterSceneFailed)) << "code=" << code;
    }
}

// 托管条目重发的两步:先定下、等一段(留在 kVerifying,截止顺延),到点那次核实仍没变才回到 kMarkWriting 走派发路径。
TEST(RelocateConfirmTable, HostedResendWaitsThenReturnsToMarkWriting)
{
    rc::Table table;
    const auto t0 = rc::Clock::time_point{} + std::chrono::hours(1);
    const auto budgets = rc::BudgetsFor(std::chrono::milliseconds(10000));
    rc::Registration registration;
    registration.playerId = 42;
    registration.sessionId = 7;
    registration.loginGeneration = 9;
    registration.earlierEnterSceneMayReply = false;
    registration.hosted = true;
    registration.target = relocate_target::Target{77, 1001};
    registration.ownerRevision = 3;
    std::optional<rc::Entry> superseded;
    const uint64_t seq = table.Add(registration, t0, budgets, superseded);
    rc::Entry *entry = table.Find(42, seq);
    ASSERT_NE(entry, nullptr);
    EXPECT_TRUE(entry->hosted);
    EXPECT_EQ(entry->target.sceneId, 77u);
    EXPECT_EQ(entry->target.sceneConfId, 1001u);
    EXPECT_EQ(entry->ownerRevision, 3u);
    EXPECT_EQ(entry->hostedResends, 0u);

    rc::Table::MarkSent(*entry, t0, /*correlationId=*/11, budgets);
    rc::Table::MarkCompletion(*entry, PlayerLifecycleSystem::kSmErrNoAvailableNode, /*rejectedBeforePlacementOrRoute=*/true);
    EXPECT_TRUE(entry->replyRejectedBeforePlacementOrRoute);
    rc::Table::BeginVerify(*entry, t0 + 1s, rc::Evidence::kReplyRejected, rc::Expectation::kAtSource);
    rc::Table::ArmHostedResend(*entry, t0 + 1s, 5s);
    EXPECT_TRUE(entry->hostedResendArmed);
    EXPECT_EQ(entry->phase, rc::Phase::kVerifying);
    EXPECT_TRUE(entry->nextVerifyAt == t0 + 6s);
    EXPECT_TRUE(entry->deadline >= entry->nextVerifyAt + rc::kVerifyBudget) << "截止顺延:到点那次核实之后还有一整轮";
    EXPECT_TRUE(table.CollectDue(t0 + 5s).toVerify.empty()) << "没到点不重读";
    EXPECT_EQ(table.CollectDue(t0 + 6s).toVerify.size(), 1u) << "到点进 1s 节拍的核实";

    rc::Table::BeginHostedResend(*entry, t0 + 6s);
    EXPECT_EQ(entry->phase, rc::Phase::kMarkWriting) << "回到派发路径认的阶段";
    EXPECT_EQ(entry->hostedResends, 1u);
    EXPECT_FALSE(entry->hostedResendArmed);
    EXPECT_FALSE(entry->completionSeen) << "上一条的完成状态清掉";
    EXPECT_EQ(entry->replyErrorCode, 0u);
    EXPECT_FALSE(entry->replyRejectedBeforePlacementOrRoute) << "上一条应答的声明不能借给下一条请求";
    EXPECT_EQ(entry->correlationId, 0u);
    EXPECT_EQ(entry->evidence, rc::Evidence::kNotSent) << "证据回到初值,新的证据由新请求的结局给";
    EXPECT_FALSE(rc::RequestOutcomeUnsettled(*entry)) << "上一条已有结论;新的一条发出之后才重新算结局未定";
    rc::Table::MarkSent(*entry, t0 + 6s, /*correlationId=*/12, budgets);
    EXPECT_EQ(entry->phase, rc::Phase::kAwaitingReply);
    EXPECT_TRUE(rc::RequestOutcomeUnsettled(*entry));
    EXPECT_EQ(rc::DecideReplyClaim(true, entry->correlationId, entry->phase, /*replyTag=*/11), rc::ClaimAction::kNotMine)
        << "上一条迟到的应答不再归这条条目";
}

TEST(RelocateConfirmEarlier, InFlightSceneChangeCountsOnlyInsideSettleWindow)
{
    constexpr uint64_t kSettleWindowMs = 15000;
    EXPECT_FALSE(rc::SceneChangeReplyMayArrive(false, 1000, 0, kSettleWindowMs)) << "没有在途换图";
    EXPECT_TRUE(rc::SceneChangeReplyMayArrive(true, 20000, 5001, kSettleWindowMs)) << "发出 14999ms";
    EXPECT_FALSE(rc::SceneChangeReplyMayArrive(true, 20000, 5000, kSettleWindowMs))
        << "发出 15000ms,恰好等于窗口:scene_manager 不会再处理它";
    EXPECT_TRUE(rc::SceneChangeReplyMayArrive(true, 100, 200, kSettleWindowMs)) << "墙钟回拨按「可能」处理(只会多等)";
    EXPECT_TRUE(rc::SceneChangeReplyMayArrive(true, 20000, 1, 25000)) << "deadline 调大、窗口变宽后仍算在途";
}

TEST(RelocateConfirmReply, OnlyAwaitingReplyTriggersVerification)
{
    for (const auto phase : kAllRelocatePhases)
    {
        EXPECT_EQ(rc::VerifiesOnReply(phase), phase == rc::Phase::kAwaitingReply) << rc::PhaseName(phase);
    }
    EXPECT_EQ(rc::EvidenceForReply(0), rc::Evidence::kReplySucceeded);
    // 非 0 一律只是「被拒」,不区分码:推路由失败(7,没有具名常量,字面量抄自
    // go/scene_manager/internal/constants/errors.go 的 ErrKafkaRoute)、缺 gate 实例号(前置拒绝)、归属查不到。
    for (const uint32_t code : {7u, PlayerLifecycleSystem::kSmErrInvalidGateID,
                                PlayerLifecycleSystem::kSmErrHomeZoneUnavailable})
    {
        EXPECT_EQ(rc::EvidenceForReply(code), rc::Evidence::kReplyRejected) << "code=" << code;
    }
    EXPECT_EQ(rc::EvidenceForReply(PlayerLifecycleSystem::kSmErrHandoffPending), rc::Evidence::kReplyRejected);
}

TEST(RelocateConfirmClaim, ReplyIsClaimedOnlyByItsOwnCorrelationId)
{
    // 记法:(有条目, 条目记下的号, 条目阶段, 应答回显的号)。
    using rc::ClaimAction;
    using rc::Phase;
    EXPECT_EQ(rc::DecideReplyClaim(false, 41, Phase::kAwaitingReply, 41), ClaimAction::kNotMine) << "没有条目";
    EXPECT_EQ(rc::DecideReplyClaim(false, 0, Phase::kAwaitingReply, 0), ClaimAction::kNotMine);
    EXPECT_EQ(rc::DecideReplyClaim(true, 41, Phase::kAwaitingReply, 41), ClaimAction::kVerify);
    EXPECT_EQ(rc::DecideReplyClaim(true, 41, Phase::kAwaitingReply, 42), ClaimAction::kNotMine)
        << "别的请求(更早的换图 / 交接)的应答";
    EXPECT_EQ(rc::DecideReplyClaim(true, 0, Phase::kMarkWriting, 42), ClaimAction::kNotMine)
        << "自己的请求还没发:任何带号应答都不是它的";
    EXPECT_EQ(rc::DecideReplyClaim(true, 0, Phase::kVerifying, 42), ClaimAction::kNotMine) << "没发出去(kNotSent)的条目同理";
    EXPECT_EQ(rc::DecideReplyClaim(true, 41, Phase::kVerifying, 41), ClaimAction::kIgnore)
        << "是自己的,但已有证据在核实(例如传输失败先到)";
    EXPECT_EQ(rc::DecideReplyClaim(true, 41, Phase::kLanding, 41), ClaimAction::kIgnore) << "路由已先到,由落地路径定案";
    // 旧版 scene_manager 不回显(号为 0):退回按 player_id。
    EXPECT_EQ(rc::DecideReplyClaim(true, 41, Phase::kAwaitingReply, 0), ClaimAction::kVerify);
    EXPECT_EQ(rc::DecideReplyClaim(true, 0, Phase::kMarkWriting, 0), ClaimAction::kIgnore);
}

TEST(RelocateConfirmClaim, TransportFailureIsClaimedOnlyByExactCorrelationId)
{
    using rc::ClaimAction;
    using rc::Phase;
    EXPECT_EQ(rc::DecideTransportFailureClaim(true, 41, Phase::kAwaitingReply, 41), ClaimAction::kVerify);
    EXPECT_EQ(rc::DecideTransportFailureClaim(true, 41, Phase::kAwaitingReply, 0), ClaimAction::kNotMine)
        << "失败号为 0 只能来自绕过统一出口的发送:不退回 player_id";
    EXPECT_EQ(rc::DecideTransportFailureClaim(true, 41, Phase::kAwaitingReply, 42), ClaimAction::kNotMine);
    EXPECT_EQ(rc::DecideTransportFailureClaim(true, 0, Phase::kMarkWriting, 0), ClaimAction::kNotMine)
        << "两边都是 0 也不算对上号";
    EXPECT_EQ(rc::DecideTransportFailureClaim(true, 41, Phase::kLanding, 41), ClaimAction::kIgnore);
    EXPECT_EQ(rc::DecideTransportFailureClaim(true, 41, Phase::kVerifying, 41), ClaimAction::kIgnore);
    EXPECT_EQ(rc::DecideTransportFailureClaim(false, 41, Phase::kAwaitingReply, 41), ClaimAction::kNotMine);
}

// ── 核实读数的裁决 ──

TEST(RelocateConfirmPlacement, AtSourceVerdicts)
{
    static_assert(rc::ClassifyPlacement(RelocatePlacementFacts(rc::Expectation::kAtSource)) == rc::Verdict::kUnchanged,
                  "判定必须能在编译期求值(纯函数)");
    const auto base = RelocatePlacementFacts(rc::Expectation::kAtSource);
    EXPECT_EQ(rc::ClassifyPlacement(base), rc::Verdict::kUnchanged) << "仍指向本节点上的源场景:改派没生效";

    auto absent = base;
    absent.present = false;
    absent.parsed = false;
    EXPECT_EQ(rc::ClassifyPlacement(absent), rc::Verdict::kAbsent);

    auto garbled = base;
    garbled.parsed = false;
    EXPECT_EQ(rc::ClassifyPlacement(garbled), rc::Verdict::kIndeterminate)
        << "location 在但解析失败:不能当成不存在(那一侧可踢)";

    auto otherZone = base;
    otherZone.locationZoneId = kRelocateSelfZone + 1;
    EXPECT_EQ(rc::ClassifyPlacement(otherZone), rc::Verdict::kMovedElsewhere) << "别的 zone 里的同号节点";

    auto otherNode = base;
    otherNode.nodeIsSelf = false;
    EXPECT_EQ(rc::ClassifyPlacement(otherNode), rc::Verdict::kMovedElsewhere);

    auto otherScene = base;
    otherScene.locationSceneId = kRelocateSourceScene + 1;
    EXPECT_EQ(rc::ClassifyPlacement(otherScene), rc::Verdict::kMovedHere) << "落在本节点的另一个场景:等进场路由";
    otherScene.evacuating = true;
    EXPECT_EQ(rc::ClassifyPlacement(otherScene), rc::Verdict::kMovedElsewhere) << "将死节点不等路由";

    auto evacuatingUnchanged = base;
    evacuatingUnchanged.evacuating = true;
    EXPECT_EQ(rc::ClassifyPlacement(evacuatingUnchanged), rc::Verdict::kUnchanged) << "场景相同时与疏散无关";

    auto unknownSource = base;
    unknownSource.sourceSceneId = 0;
    EXPECT_EQ(rc::ClassifyPlacement(unknownSource), rc::Verdict::kIndeterminate) << "源场景未知:不踢";
    unknownSource.locationSceneId = 0;
    EXPECT_EQ(rc::ClassifyPlacement(unknownSource), rc::Verdict::kIndeterminate) << "两个 0 相等也不算「没变」";

    EXPECT_EQ(rc::ClassifyPlacement(rc::PlacementFacts{}), rc::Verdict::kIndeterminate)
        << "漏填的输入落在不踢的一侧(不是可踢的 absent)";
}

TEST(RelocateConfirmPlacement, AtThisNodeVerdicts)
{
    auto facts = RelocatePlacementFacts(rc::Expectation::kAtThisNode);
    for (const uint64_t scene : {kRelocateSourceScene, kRelocateSourceScene + 1, uint64_t{0}})
    {
        facts.locationSceneId = scene;
        EXPECT_EQ(rc::ClassifyPlacement(facts), rc::Verdict::kUnchanged) << "落地核实不比场景 scene=" << scene;
    }
    facts.sourceSceneId = 0;
    EXPECT_EQ(rc::ClassifyPlacement(facts), rc::Verdict::kUnchanged) << "也不需要知道源场景";

    auto evacuating = facts;
    evacuating.evacuating = true;
    EXPECT_EQ(rc::ClassifyPlacement(evacuating), rc::Verdict::kIndeterminate)
        << "疏散中本节点号可能已被新进程复用:指向这个号什么也证明不了";

    auto otherNode = facts;
    otherNode.nodeIsSelf = false;
    EXPECT_EQ(rc::ClassifyPlacement(otherNode), rc::Verdict::kMovedElsewhere);

    auto absent = facts;
    absent.present = false;
    absent.parsed = false;
    EXPECT_EQ(rc::ClassifyPlacement(absent), rc::Verdict::kAbsent);
}

TEST(RelocateConfirmPlacement, UnknownZoneIsIndeterminateNotSelf)
{
    // zone 0 证明不了物理节点身份:当成本 zone 会把别的 zone 的同号节点读成本节点,随后的条件补写等于给那边的活持有者
    // 发放行证。与归属取证(JudgeTravelOutcomeReply)、scene_manager 的 samePhysicalNode 同向。
    for (const auto expectation : {rc::Expectation::kAtSource, rc::Expectation::kAtThisNode})
    {
        auto legacyLocation = RelocatePlacementFacts(expectation);
        legacyLocation.locationZoneId = 0;
        EXPECT_EQ(rc::ClassifyPlacement(legacyLocation), rc::Verdict::kIndeterminate)
            << rc::ExpectationName(expectation);

        auto selfUnknown = RelocatePlacementFacts(expectation);
        selfUnknown.selfZoneId = 0;
        EXPECT_EQ(rc::ClassifyPlacement(selfUnknown), rc::Verdict::kIndeterminate) << rc::ExpectationName(expectation);

        auto bothUnknown = legacyLocation;
        bothUnknown.selfZoneId = 0;
        EXPECT_EQ(rc::ClassifyPlacement(bothUnknown), rc::Verdict::kIndeterminate)
            << "两边都是 0 也不算同一个 zone " << rc::ExpectationName(expectation);

        auto otherNode = legacyLocation;
        otherNode.nodeIsSelf = false;
        EXPECT_EQ(rc::ClassifyPlacement(otherNode), rc::Verdict::kMovedElsewhere)
            << "节点号都不是本节点时用不着 zone " << rc::ExpectationName(expectation);
    }
}

TEST(RelocateConfirmPlacement, CredentialFollowsTheEpochReadAndNeverWritesForALocalHolderOrDevBypass)
{
    using rc::CredentialAction;
    using rc::Verdict;
    // 记法:(读数结论, 读到的 owner_epoch, 已有同代标记, 本节点可能持有, 身份已确认, dev 旁路)。
    // 读到的 7 可以不是派发时缓存的 5:回滚把 epoch 推到了 E+2,补写按读到的值。
    static_assert(DecideRelocateCredential(Verdict::kUnchanged, 7, false, false, true, false) ==
                      CredentialAction::kAttempt,
                  "判定必须能在编译期求值(纯函数)");
    EXPECT_EQ(DecideRelocateCredential(Verdict::kUnchanged, 7, false, false, true, false), CredentialAction::kAttempt);
    EXPECT_EQ(DecideRelocateCredential(Verdict::kUnchanged, 7, true, false, true, false),
              CredentialAction::kKeepExisting)
        << "已有 scene_manager 认得的同代标记:不重复写";
    EXPECT_EQ(DecideRelocateCredential(Verdict::kUnchanged, 7, true, true, false, true),
              CredentialAction::kKeepExisting)
        << "不需要写的时候不看后面的闸";
    EXPECT_EQ(DecideRelocateCredential(Verdict::kUnchanged, 7, false, true, true, false),
              CredentialAction::kSkipLocalHolder)
        << "本节点有实体或载入在途:绝不写(补写会排在那次载入的标记清理之后)";
    EXPECT_EQ(DecideRelocateCredential(Verdict::kUnchanged, 7, false, false, false, false),
              CredentialAction::kSkipIdentity);
    EXPECT_EQ(DecideRelocateCredential(Verdict::kUnchanged, 7, false, false, true, true),
              CredentialAction::kSkipDevBypass);
    // 顺序:本地持有 → 身份 → dev 旁路。
    EXPECT_EQ(DecideRelocateCredential(Verdict::kUnchanged, 7, false, true, false, true),
              CredentialAction::kSkipLocalHolder);
    EXPECT_EQ(DecideRelocateCredential(Verdict::kUnchanged, 7, false, false, false, true),
              CredentialAction::kSkipIdentity);

    // owner_epoch 键丢失 / 写坏读成 0:写 "0:now" 没有意义。
    EXPECT_EQ(DecideRelocateCredential(Verdict::kUnchanged, 0, false, false, true, false), CredentialAction::kNone);
    EXPECT_EQ(DecideRelocateCredential(Verdict::kUnchanged, 0, true, false, true, false), CredentialAction::kNone);
    // 只有「没变」才有凭证可言。
    for (const auto verdict : kAllRelocateVerdicts)
    {
        if (verdict == Verdict::kUnchanged)
        {
            continue;
        }
        EXPECT_EQ(DecideRelocateCredential(verdict, 7, false, false, true, false), CredentialAction::kNone)
            << rc::VerdictName(verdict);
        EXPECT_EQ(DecideRelocateCredential(verdict, 7, true, false, true, false), CredentialAction::kNone)
            << rc::VerdictName(verdict);
    }
    EXPECT_EQ(rc::DecideCredential(rc::CredentialFacts{}), CredentialAction::kNone) << "漏填的输入落在不写的一侧";
}

TEST(RelocateConfirmPlacement, MarkMustBeDigitsColonDigitsLikeTheSceneManagerParser)
{
    static_assert(rc::MarkCarriesEpoch("7:1700000000000", 7), "判定必须能在编译期求值(纯函数)");
    static_assert(rc::ParseOwnerEpoch("007") == 7, "解析必须能在编译期求值(纯函数)");

    // scene_manager 认得的标记:整串「数字:数字」(ownerepoch.ParseHandoff / 换手门 Lua 的 '^(%d+):%d+$')。
    EXPECT_TRUE(rc::MarkCarriesEpoch("7:1700000000000", 7));
    EXPECT_TRUE(rc::MarkCarriesEpoch("7:0", 7));
    EXPECT_TRUE(rc::MarkCarriesEpoch("007:1", 7)) << "前导零:按数值比代际";
    EXPECT_TRUE(rc::MarkCarriesEpoch("7:9223372036854775807", 7)) << "后缀恰为 int64 上限(Go 侧用 ParseInt 解析它)";
    EXPECT_TRUE(rc::MarkCarriesEpoch("18446744073709551615:1", (std::numeric_limits<uint64_t>::max)()));

    // 后缀写坏:换手门会按「未落盘」回 18,所以按没有标记处理,让条件补写覆盖它。
    for (const char *mark : {"7:x", "7:", "7:1:2", "7:-1", "7: 1", "7:99999999999999999999", "7:9223372036854775808"})
    {
        EXPECT_FALSE(rc::MarkCarriesEpoch(mark, 7)) << "mark=[" << mark << "]";
    }
    // 前缀不对 / 不是数字 / 溢出(21 位)/ 没有冒号。
    for (const char *mark : {"5:1", "", "7", "7a:1", " 7:1", "123456789012345678901:1"})
    {
        EXPECT_FALSE(rc::MarkCarriesEpoch(mark, 7)) << "mark=[" << mark << "]";
    }
    EXPECT_FALSE(rc::MarkCarriesEpoch(":1", 0)) << "前缀为空不等于 0";

    EXPECT_EQ(rc::ParseOwnerEpoch("7"), 7u);
    EXPECT_EQ(rc::ParseOwnerEpoch("007"), 7u);
    EXPECT_EQ(rc::ParseOwnerEpoch("18446744073709551615"), (std::numeric_limits<uint64_t>::max)());
    // 不是完整的十进制串一律按 0(凭证判定里 0 = 不写),不能把 "7a" 截成 7。
    for (const char *text : {"", "7a", "-1", " 7", "18446744073709551616"})
    {
        EXPECT_EQ(rc::ParseOwnerEpoch(text), 0u) << "text=[" << text << "]";
    }
}

TEST(RelocateConfirmScript, ReadPlacementIsAShebangScriptThatOnlyReads)
{
    const std::string lua = rc::kLuaReadPlacement;
    EXPECT_EQ(lua.rfind("#!lua\n", 0), 0u)
        << "必须以 #!lua 开头:只读副本 / MISCONF / OOM 下整体被拒,不会从切主后的旧主读到滞后的「没变」而误踢";
    EXPECT_EQ(lua.find("no-writes"), std::string::npos) << "不得声明 no-writes:那会让只读副本上照样读成功";
    EXPECT_NE(lua.find("redis.call('MGET', KEYS[1], KEYS[2], KEYS[3])"), std::string::npos)
        << "一次读回 owner_epoch、location、handoff 三个键";
    EXPECT_EQ(lua.find("'GET'"), std::string::npos) << "只用 MGET:GET 遇到类型不对的键会抛 WRONGTYPE";
    EXPECT_EQ(lua.find("DEL"), std::string::npos) << "只读:删标记会毁掉被踢玩家重登要出示的凭证";
    EXPECT_EQ(lua.find("SET"), std::string::npos) << "只读:补写走另一条按 owner_epoch 的条件写";
}

// ── settle 规则、踢线时机、无法核实时的处置 ──

TEST(RelocateConfirmKick, EarlyKickOnlyForProvablyOwnRejectionOrNotSent)
{
    // 记法:(证据, 还有请求结局未定)。
    EXPECT_TRUE(rc::MayKickBeforeSettle(rc::Evidence::kReplyRejected, false)) << "自己的拒绝:亚秒级踢";
    EXPECT_FALSE(rc::MayKickBeforeSettle(rc::Evidence::kReplyRejected, true))
        << "更早的请求可能凭改派刚写的标记被放行:等到 settle 再读一次";
    EXPECT_FALSE(rc::MayKickBeforeSettle(rc::Evidence::kReplySucceeded, false))
        << "成功却读到没变:可能是放回了同一个场景、路由还在路上";
    EXPECT_TRUE(rc::MayKickBeforeSettle(rc::Evidence::kNotSent, false));
    EXPECT_FALSE(rc::MayKickBeforeSettle(rc::Evidence::kNotSent, true));
    EXPECT_TRUE(rc::MayKickBeforeSettle(rc::Evidence::kLandingAbandoned, false));
    EXPECT_TRUE(rc::MayKickBeforeSettle(rc::Evidence::kLandingTimeout, false));
    EXPECT_FALSE(rc::MayKickBeforeSettle(rc::Evidence::kLandingTimeout, true));
    EXPECT_FALSE(rc::MayKickBeforeSettle(rc::Evidence::kTransportFailed, false)) << "结果未知";
    EXPECT_FALSE(rc::MayKickBeforeSettle(rc::Evidence::kTransportFailed, true));
    for (const auto evidence : kAllRelocateEvidence)
    {
        EXPECT_FALSE(rc::MayKickBeforeSettle(evidence, true)) << rc::EvidenceName(evidence);
    }
}

TEST(RelocateConfirmKick, DecideAfterVerifyTable)
{
    for (const bool kickAllowedNow : {false, true})
    {
        EXPECT_EQ(rc::DecideAfterVerify(rc::Verdict::kMovedElsewhere, kickAllowedNow), rc::VerifyAction::kResolveMoved)
            << "allowed=" << kickAllowedNow;
        EXPECT_EQ(rc::DecideAfterVerify(rc::Verdict::kMovedHere, kickAllowedNow), rc::VerifyAction::kAwaitLanding)
            << "allowed=" << kickAllowedNow;
        EXPECT_EQ(rc::DecideAfterVerify(rc::Verdict::kIndeterminate, kickAllowedNow),
                  rc::VerifyAction::kResolveIndeterminate)
            << "allowed=" << kickAllowedNow;
        EXPECT_EQ(rc::DecideAfterVerify(rc::Verdict::kCount, kickAllowedNow), rc::VerifyAction::kResolveIndeterminate)
            << "越界的结论按判不清处理,不踢 allowed=" << kickAllowedNow;
    }
    for (const auto verdict : {rc::Verdict::kUnchanged, rc::Verdict::kAbsent})
    {
        EXPECT_EQ(rc::DecideAfterVerify(verdict, true), rc::VerifyAction::kKick) << rc::VerdictName(verdict);
        EXPECT_EQ(rc::DecideAfterVerify(verdict, false), rc::VerifyAction::kWaitSettle) << rc::VerdictName(verdict);
    }
}

TEST(RelocateConfirmKick, UnknownOutcomeAndEarlierRequestsAreReadOnlyAfterSettle)
{
    // 记法:(证据, 还有请求结局未定)。settle 之前 scene_manager 可能正处在「铸造 → 推路由 / 失败回滚」窗口里,
    // 此刻读到「在别处」会被结清为不踢,随后的回滚把 location 写回源场景。
    EXPECT_TRUE(rc::MustReadAfterSettle(rc::Evidence::kTransportFailed, false)) << "结果未知:窗口属于本次改派";
    EXPECT_TRUE(rc::MustReadAfterSettle(rc::Evidence::kTransportFailed, true));
    for (const auto evidence : kAllRelocateEvidence)
    {
        if (evidence == rc::Evidence::kTransportFailed)
        {
            continue;
        }
        EXPECT_FALSE(rc::MustReadAfterSettle(evidence, false)) << rc::EvidenceName(evidence) << ":没有请求结局未定时立即读";
        EXPECT_TRUE(rc::MustReadAfterSettle(evidence, true)) << rc::EvidenceName(evidence) << ":窗口属于那条结局未定的请求";
    }
}

TEST(RelocateConfirmKick, UnverifiableKickOnlyWhenSceneManagerCannotHaveGrantedOurs)
{
    // 记法:(证据, 还有请求结局未定, 拒绝发生在任何落点写之前)。本节点读不到 ≠ scene_manager 写不了。
    // ① 没发出去 / 落地两类:本节点替他发的请求里没有一条可能写过落点。
    EXPECT_TRUE(rc::ShouldKickUnverified(rc::Evidence::kNotSent, false, false));
    EXPECT_TRUE(rc::ShouldKickUnverified(rc::Evidence::kLandingAbandoned, false, false));
    EXPECT_TRUE(rc::ShouldKickUnverified(rc::Evidence::kLandingTimeout, false, false));
    // ② 被拒:只有拒绝码证明拒绝发生在落点写之前才踢。
    EXPECT_TRUE(rc::ShouldKickUnverified(rc::Evidence::kReplyRejected, false, true));
    EXPECT_FALSE(rc::ShouldKickUnverified(rc::Evidence::kReplyRejected, false, false))
        << "推路由失败那一类:回滚没成时等于已放行到别处,盲踢会打到合法会话";
    // ③ 成功 / 等不到完成通知 / 结果未知:可能已放行并把同一条会话改绑到别处;第三个入参对它们不起作用。
    EXPECT_FALSE(rc::ShouldKickUnverified(rc::Evidence::kReplySucceeded, false, true));
    EXPECT_FALSE(rc::ShouldKickUnverified(rc::Evidence::kNoReply, false, true));
    EXPECT_FALSE(rc::ShouldKickUnverified(rc::Evidence::kTransportFailed, false, true));
    // ④ 还有请求结局未定时一律不盲踢(含没发出去的)。
    for (const auto evidence : kAllRelocateEvidence)
    {
        EXPECT_FALSE(rc::ShouldKickUnverified(evidence, true, true)) << rc::EvidenceName(evidence);
        EXPECT_FALSE(rc::ShouldKickUnverified(evidence, true, false)) << rc::EvidenceName(evidence);
    }

    // ⑤ 第三个入参的来源之一(另一条是应答的声明,见 ⑦):PlayerLifecycleSystem::SmRejectedBeforeAnyPlacementWrite 的白名单 —— 这九个码在 scene_manager 里的
    //    每一个出处都早于本请求的落点写。数值手抄自 go/scene_manager/internal/constants/errors.go(两边没有共享的生成物),
    //    钉在这里:那边改号而 player_lifecycle.h 没跟,盲踢就会打到已放行的会话。18 引用既有常量,不再写字面量。
    struct PinnedSmCode
    {
        uint32_t value;
        uint32_t expected;
        std::string_view goName;
    };
    const PinnedSmCode pinnedCodes[] = {
        {PlayerLifecycleSystem::kSmErrNoAvailableNode, 1, "ErrNoAvailableNode"},
        {PlayerLifecycleSystem::kSmErrInvalidNodeID, 4, "ErrInvalidNodeID"},
        {PlayerLifecycleSystem::kSmErrInvalidGateID, 5, "ErrInvalidGateID"},
        {PlayerLifecycleSystem::kSmErrRedis, 8, "ErrRedis"},
        {PlayerLifecycleSystem::kSmErrSceneReentryBarrier, 17, "ErrSceneReentryBarrier"},
        {PlayerLifecycleSystem::kSmErrHomeZoneUnavailable, 20, "ErrHomeZoneUnavailable"},
        // 25 的唯一出处是落点会话身份判定 decidePlacementIdentity,早于一切预占与写(scene-enter-chain-residuals.md §5.2 ⑤)。
        {PlayerLifecycleSystem::kSmErrPlacementSessionSuperseded, 25, "ErrPlacementSessionSuperseded"},
    };
    for (const auto &pinned : pinnedCodes)
    {
        EXPECT_EQ(pinned.value, pinned.expected) << pinned.goName;
        EXPECT_TRUE(PlayerLifecycleSystem::SmRejectedBeforeAnyPlacementWrite(pinned.value)) << pinned.goName;
    }
    EXPECT_TRUE(PlayerLifecycleSystem::SmRejectedBeforeAnyPlacementWrite(PlayerLifecycleSystem::kSmErrHandoffPending))
        << "18 的两个出处都没写落点:换手门只读;落点 Lua 发现标记已不是预检那一份时什么都不改";
    // 不在白名单里的码(没有具名常量,字面量同样抄自 errors.go):0 不是拒绝;3 ErrUpdateLocation(也可能是落点写入报错而
    // 结果未知)、7 ErrKafkaRoute(也可能出在落点已写之后,回滚成没成都回 7)、19 ErrOwnerEpochConflict(也可能是不凭标记的
    // 铸造被重发、首发其实已写)各有一个「落点可能已写」的出处;2 ErrSceneLookupFailed、6 ErrEncodeEvent 没逐个核过出处;
    // 99 是未知码。拿不准的一律不算 —— 漏判只会少踢。
    for (const uint32_t code : {0u, 3u, 7u, 19u, 2u, 6u, 99u})
    {
        EXPECT_FALSE(PlayerLifecycleSystem::SmRejectedBeforeAnyPlacementWrite(code)) << "code=" << code;
    }
    static_assert(PlayerLifecycleSystem::SmRejectedBeforeAnyPlacementWrite(PlayerLifecycleSystem::kSmErrHomeZoneUnavailable) &&
                      !PlayerLifecycleSystem::SmRejectedBeforeAnyPlacementWrite(0),
                  "白名单判定必须能在编译期求值(纯函数)");

    // ⑥ 组合反例:被 7 / 19 拒掉之后又读不到 Redis,不踢(结清为 gave_up_unverified)—— 应答哪怕声明"本次没写过"也不踢。
    EXPECT_FALSE(rc::ShouldKickUnverified(rc::Evidence::kReplyRejected, false,
                                          PlayerLifecycleSystem::SmReplyProvesNoPlacementWrite(7, true)))
        << "推路由失败:回滚没成(所凭标记已被目标节点删掉)时玩家其实已在别处";
    EXPECT_FALSE(rc::ShouldKickUnverified(rc::Evidence::kReplyRejected, false,
                                          PlayerLifecycleSystem::SmReplyProvesNoPlacementWrite(19, true)));
    EXPECT_TRUE(rc::ShouldKickUnverified(
        rc::Evidence::kReplyRejected, false,
        PlayerLifecycleSystem::SmReplyProvesNoPlacementWrite(PlayerLifecycleSystem::kSmErrHomeZoneUnavailable, true)))
        << "归属查不到的拒绝发生在任何落点写之前,应答也明说了";

    // ⑦ 应答的声明(EnterSceneResponse.rejected_before_placement_or_route,scene-enter-chain-residuals.md §15):白名单里的码,
    //    应答没明说"本次没写过落点、没推过路由"(旧版 scene_manager 不填;以后在落点写之后也回这个码)就不盲踢。
    //    变异:SmReplyProvesNoPlacementWrite 不看声明 → 这里红。
    for (const auto &pinned : pinnedCodes)
    {
        EXPECT_TRUE(PlayerLifecycleSystem::SmReplyProvesNoPlacementWrite(pinned.value, true)) << pinned.goName;
        EXPECT_FALSE(PlayerLifecycleSystem::SmReplyProvesNoPlacementWrite(pinned.value, false)) << pinned.goName;
    }
    EXPECT_FALSE(rc::ShouldKickUnverified(
        rc::Evidence::kReplyRejected, false,
        PlayerLifecycleSystem::SmReplyProvesNoPlacementWrite(PlayerLifecycleSystem::kSmErrRedis, false)))
        << "Redis 拒绝但应答没明说没写过:可能是落点写之后的读失败,读不到时不踢";
    static_assert(PlayerLifecycleSystem::SmReplyProvesNoPlacementWrite(PlayerLifecycleSystem::kSmErrRedis, true) &&
                      !PlayerLifecycleSystem::SmReplyProvesNoPlacementWrite(PlayerLifecycleSystem::kSmErrRedis, false) &&
                      !PlayerLifecycleSystem::SmReplyProvesNoPlacementWrite(0, true),
                  "纯函数,编译期可求值");
}

TEST(RelocateConfirmKick, UnsettledRequestDefersTheReadAndForbidsEarlyOrBlindKicks)
{
    // ① 记法:(更早请求可能还会回应答, 本次改派的关联号, 完成通知已认领)。
    EXPECT_FALSE(rc::RequestOutcomeUnsettled(false, 0, false)) << "没发出去,也没有更早请求";
    EXPECT_TRUE(rc::RequestOutcomeUnsettled(true, 0, false));
    EXPECT_TRUE(rc::RequestOutcomeUnsettled(false, 41, false)) << "已发出、完成通知未到:自己的请求可能还在排队";
    EXPECT_FALSE(rc::RequestOutcomeUnsettled(false, 41, true));
    EXPECT_TRUE(rc::RequestOutcomeUnsettled(true, 41, true)) << "更早请求的窗口不因本次完成而关上";

    // ② 条目上的同一个量:发出后为真,完成通知被认领后为假;MarkCompletion 不动阶段与时间点。
    rc::Table table;
    rc::Entry *entry = AddRelocateEntry(table, kRelocatePlayerA, kT0);
    ASSERT_NE(entry, nullptr);
    EXPECT_FALSE(rc::RequestOutcomeUnsettled(*entry));
    rc::Table::MarkSent(*entry, kT0 + 1s, 41, RelocateBudgets());
    EXPECT_TRUE(rc::RequestOutcomeUnsettled(*entry));
    const rc::Entry beforeCompletion = *entry;
    rc::Table::MarkCompletion(*entry, 21, /*rejectedBeforePlacementOrRoute=*/true);
    EXPECT_FALSE(rc::RequestOutcomeUnsettled(*entry));
    EXPECT_TRUE(entry->completionSeen);
    EXPECT_EQ(entry->replyErrorCode, 21u);
    EXPECT_TRUE(entry->replyRejectedBeforePlacementOrRoute);
    EXPECT_EQ(entry->phase, beforeCompletion.phase);
    EXPECT_TRUE(entry->sentAt == beforeCompletion.sentAt);
    EXPECT_TRUE(entry->deadline == beforeCompletion.deadline);
    EXPECT_TRUE(entry->settleAt == beforeCompletion.settleAt);
    EXPECT_TRUE(entry->nextVerifyAt == beforeCompletion.nextVerifyAt);
    // 只认第一次:一次调用只完成一次,第二次按构造不可达;真到了也不改写已记下的拒绝码与声明(盲踢、托管重发与日志都看它们)。
    rc::Table::MarkCompletion(*entry, 0, false);
    EXPECT_TRUE(entry->completionSeen);
    EXPECT_EQ(entry->replyErrorCode, 21u);
    EXPECT_TRUE(entry->replyRejectedBeforePlacementOrRoute);

    rc::Entry *withEarlier = AddRelocateEntry(table, kRelocatePlayerC, kT0, /*earlierEnterSceneMayReply=*/true);
    ASSERT_NE(withEarlier, nullptr);
    EXPECT_TRUE(rc::RequestOutcomeUnsettled(*withEarlier));
    rc::Table::MarkSent(*withEarlier, kT0 + 1s, 43, RelocateBudgets());
    rc::Table::MarkCompletion(*withEarlier, 0, false);
    EXPECT_TRUE(rc::RequestOutcomeUnsettled(*withEarlier)) << "登记时就在途的更早请求一直算到 settle";

    // ③ 完成通知未到时条目已被别的路由提前转进落地,随后载入被放弃:落地核实也得等 settle、不许提前踢、读不到不盲踢。
    rc::Entry *landed = AddRelocateEntry(table, kRelocatePlayerB, kT0);
    ASSERT_NE(landed, nullptr);
    rc::Table::MarkSent(*landed, kT0 + 1s, 42, RelocateBudgets());
    rc::Table::BeginLanding(*landed, kT0 + 2s, /*reentered=*/true, /*loadPending=*/false);
    rc::Table::BeginVerify(*landed, kT0 + 3s, rc::Evidence::kLandingAbandoned, rc::Expectation::kAtThisNode);
    EXPECT_TRUE(rc::MustReadAfterSettle(rc::Evidence::kLandingAbandoned, rc::RequestOutcomeUnsettled(*landed)));
    EXPECT_FALSE(rc::MayKickBeforeSettle(rc::Evidence::kLandingAbandoned, rc::RequestOutcomeUnsettled(*landed)));
    EXPECT_FALSE(rc::ShouldKickUnverified(rc::Evidence::kLandingAbandoned, rc::RequestOutcomeUnsettled(*landed), false));
    rc::Table::WaitForSettle(*landed);
    EXPECT_TRUE(landed->nextVerifyAt == kT0 + 16s) << "settleAt 从发送时刻起算";

    rc::Table::MarkCompletion(*landed, 0, false);
    EXPECT_FALSE(rc::MustReadAfterSettle(rc::Evidence::kLandingAbandoned, rc::RequestOutcomeUnsettled(*landed)));
    EXPECT_TRUE(rc::MayKickBeforeSettle(rc::Evidence::kLandingAbandoned, rc::RequestOutcomeUnsettled(*landed)));
    EXPECT_TRUE(rc::ShouldKickUnverified(rc::Evidence::kLandingAbandoned, rc::RequestOutcomeUnsettled(*landed), false));
}

TEST(RelocateConfirmLanding, DecideLandingTable)
{
    // 记法:(实体有效, 实体会话 == 票据会话, 进场路由到过, 载入在途, 已过截止)。
    using rc::LandingAction;
    for (const bool reentered : {false, true})
    {
        for (const bool loadPending : {false, true})
        {
            for (const bool pastDeadline : {false, true})
            {
                EXPECT_EQ(rc::DecideLanding(true, true, reentered, loadPending, pastDeadline),
                          LandingAction::kResolveLanded)
                    << "实体已建出时其余入参不起作用";
                EXPECT_EQ(rc::DecideLanding(true, false, reentered, loadPending, pastDeadline),
                          LandingAction::kResolveSuperseded)
                    << "会话换了 = 玩家已重登,不踢";
            }
        }
    }
    EXPECT_EQ(rc::DecideLanding(false, false, true, false, false), LandingAction::kVerifyAbandoned)
        << "路由到过、载入却已不在途:被放弃了";
    EXPECT_EQ(rc::DecideLanding(false, false, false, false, true), LandingAction::kVerifyTimeout);
    EXPECT_EQ(rc::DecideLanding(false, false, false, true, true), LandingAction::kVerifyTimeout);
    EXPECT_EQ(rc::DecideLanding(false, false, true, true, true), LandingAction::kVerifyTimeout) << "载入卡过了截止";
    EXPECT_EQ(rc::DecideLanding(false, false, true, true, false), LandingAction::kWait);
    EXPECT_EQ(rc::DecideLanding(false, false, false, false, false), LandingAction::kWait)
        << "路由还没到时不能把「没有载入在途」当成载入被放弃";
}

// ── Table:阶段迁移与到期归类 ──

TEST(RelocateConfirmTable, AddStartsInMarkWritingWithBudgets)
{
    rc::Table table;
    std::optional<rc::Entry> superseded = rc::Entry{}; // 预置非空:没有替换时 Add 必须把它清掉
    const uint64_t seqA = table.Add(MakeRelocateRegistration(kRelocatePlayerA), kT0, RelocateBudgets(), superseded);
    ASSERT_GE(seqA, 1u) << "seq 从 1 起,0 留给「没被跟踪」";
    EXPECT_FALSE(superseded.has_value());

    const rc::Entry *entry = table.FindPlayer(kRelocatePlayerA);
    ASSERT_NE(entry, nullptr);
    EXPECT_EQ(entry->seq, seqA);
    EXPECT_EQ(entry->phase, rc::Phase::kMarkWriting);
    EXPECT_TRUE(entry->createdAt == kT0);
    EXPECT_TRUE(entry->deadline == kT0 + 30s) << "写标记回调的预算";
    EXPECT_TRUE(entry->settleAt == kT0 + 15s);
    EXPECT_EQ(entry->correlationId, 0u) << "0 = 改派还没发出";
    EXPECT_EQ(entry->markWrite, rc::MarkWrite::kNotAttempted);
    EXPECT_FALSE(entry->completionSeen);
    EXPECT_EQ(entry->replyErrorCode, 0u);
    EXPECT_FALSE(entry->reentered);
    EXPECT_FALSE(entry->verifyInFlight);
    EXPECT_FALSE(entry->retryPending);
    EXPECT_EQ(entry->verifyGen, 0u);
    // 登记的事实原样带进条目。
    EXPECT_EQ(entry->playerId, kRelocatePlayerA);
    EXPECT_EQ(entry->sessionId, kSessionAtExit);
    EXPECT_EQ(entry->gateNodeId, 1u);
    EXPECT_EQ(entry->gateInstanceId, "gate-uuid");
    EXPECT_EQ(entry->ownerEpoch, 5u);
    EXPECT_EQ(entry->sourceSceneId, kRelocateSourceScene);
    EXPECT_TRUE(entry->markValue.empty());
    EXPECT_FALSE(entry->earlierEnterSceneMayReply);

    const uint64_t seqB =
        table.Add(MakeRelocateRegistration(kRelocatePlayerB), kT0 + 1s, rc::BudgetsFor(20000ms), superseded);
    EXPECT_GT(seqB, seqA) << "seq 表内单调";
    const rc::Entry *wider = table.Find(kRelocatePlayerB, seqB);
    ASSERT_NE(wider, nullptr);
    EXPECT_TRUE(wider->settleAt == kT0 + 1s + 25s) << "settle 窗口跟着调用方给的预算走(deadline 20s + 5s)";
    EXPECT_TRUE(wider->deadline == kT0 + 1s + 30s) << "写标记的预算与 gRPC deadline 无关";

    EXPECT_EQ(table.size(), 2u);
    EXPECT_EQ(table.Find(kRelocatePlayerA, seqB), nullptr) << "seq 对不上就找不到:过期回调不会作用到别的条目";
    EXPECT_EQ(table.Find(kRelocatePlayerA, 0), nullptr);
    EXPECT_EQ(table.FindPlayer(kRelocatePlayerC), nullptr);
    const auto counts = table.CountByPhase();
    EXPECT_EQ(counts[static_cast<std::size_t>(rc::Phase::kMarkWriting)], 2u);
    EXPECT_EQ(counts[static_cast<std::size_t>(rc::Phase::kVerifying)], 0u);
    const auto snapshot = table.Snapshot();
    ASSERT_EQ(snapshot.size(), 2u);
    EXPECT_EQ(snapshot[0].playerId, kRelocatePlayerA) << "副本按登记顺序(seq)排好";
    EXPECT_EQ(snapshot[1].playerId, kRelocatePlayerB);
}

TEST(RelocateConfirmTable, FullTableRefusesInsteadOfEvicting)
{
    rc::Table table(2);
    std::optional<rc::Entry> superseded;
    ASSERT_NE(table.Add(MakeRelocateRegistration(kRelocatePlayerA), kT0, RelocateBudgets(), superseded), 0u);
    ASSERT_NE(table.Add(MakeRelocateRegistration(kRelocatePlayerB), kT0, RelocateBudgets(), superseded), 0u);

    EXPECT_EQ(table.Add(MakeRelocateRegistration(kRelocatePlayerC), kT0 + 1s, RelocateBudgets(), superseded), 0u)
        << "表满返回 0:调用方计数后按旧行为发出、不跟踪";
    EXPECT_FALSE(superseded.has_value());
    EXPECT_EQ(table.size(), 2u);
    EXPECT_NE(table.FindPlayer(kRelocatePlayerA), nullptr) << "容量满时不淘汰在途改派(淘汰 = 放弃对他的确认)";
    EXPECT_NE(table.FindPlayer(kRelocatePlayerB), nullptr);
    EXPECT_EQ(table.FindPlayer(kRelocatePlayerC), nullptr);

    EXPECT_NE(table.Add(MakeRelocateRegistration(kRelocatePlayerA), kT0 + 2s, RelocateBudgets(), superseded), 0u)
        << "同玩家的再次登记是替换,不占新位置";
    EXPECT_TRUE(superseded.has_value());
    EXPECT_EQ(table.size(), 2u);
}

TEST(RelocateConfirmTable, SecondAddForSamePlayerSupersedesTheOldEntry)
{
    rc::Table table;
    std::optional<rc::Entry> superseded;
    const uint64_t oldSeq = table.Add(MakeRelocateRegistration(kRelocatePlayerA), kT0, RelocateBudgets(), superseded);
    ASSERT_NE(oldSeq, 0u);
    ASSERT_FALSE(superseded.has_value());

    const uint64_t newSeq =
        table.Add(MakeRelocateRegistration(kRelocatePlayerA), kT0 + 5s, RelocateBudgets(), superseded);
    ASSERT_NE(newSeq, 0u);
    ASSERT_TRUE(superseded.has_value()) << "旧条目要带出来:调用方按 superseded 结清并记日志";
    EXPECT_EQ(superseded->seq, oldSeq);
    EXPECT_EQ(superseded->playerId, kRelocatePlayerA);
    EXPECT_NE(newSeq, oldSeq);
    EXPECT_EQ(table.Find(kRelocatePlayerA, oldSeq), nullptr) << "旧 seq 的回调从此对不上号";
    const rc::Entry *current = table.Find(kRelocatePlayerA, newSeq);
    ASSERT_NE(current, nullptr);
    EXPECT_TRUE(current->createdAt == kT0 + 5s);
    EXPECT_EQ(table.size(), 1u);

    const auto taken = table.Take(kRelocatePlayerA);
    ASSERT_TRUE(taken.has_value());
    EXPECT_EQ(taken->seq, newSeq);
    EXPECT_EQ(table.size(), 0u);
    EXPECT_FALSE(table.Take(kRelocatePlayerA).has_value()) << "取走之后拿不到第二次:结清 / 踢线不会重入";
}

TEST(RelocateConfirmTable, MarkWritingPastDeadlineVerifiesAsNotSent)
{
    rc::Table table;
    rc::Entry *entry = AddRelocateEntry(table, kRelocatePlayerA, kT0);
    ASSERT_NE(entry, nullptr);
    const uint64_t seq = entry->seq;

    EXPECT_TRUE(RelocateDueIsEmpty(table.CollectDue(kT0 + 30s - 1ms)));
    EXPECT_EQ(entry->phase, rc::Phase::kMarkWriting);

    const auto due = table.CollectDue(kT0 + 30s);
    ASSERT_EQ(due.toVerify.size(), 1u) << "写标记的回调一直不来(半开连接):按没发出去转核实";
    EXPECT_EQ(due.toVerify[0], RelocateKey(kRelocatePlayerA, seq));
    EXPECT_EQ(due.markWriteTimedOut, 1u);
    EXPECT_EQ(due.replyTimedOut, 0u);
    EXPECT_TRUE(due.verifyExpired.empty());
    EXPECT_TRUE(due.landingToCheck.empty());
    EXPECT_EQ(entry->phase, rc::Phase::kVerifying);
    EXPECT_EQ(entry->evidence, rc::Evidence::kNotSent);
    EXPECT_EQ(entry->expectation, rc::Expectation::kAtSource);
    EXPECT_TRUE(entry->deadline == kT0 + 30s + 10s);
    EXPECT_FALSE(entry->verifyInFlight);
}

TEST(RelocateConfirmTable, SendRestartsReplyAndSettleClocks)
{
    rc::Table table;
    rc::Entry *entry = AddRelocateEntry(table, kRelocatePlayerA, kT0);
    ASSERT_NE(entry, nullptr);
    const uint64_t seq = entry->seq;

    rc::Table::MarkSent(*entry, kT0 + 3s, 41, RelocateBudgets());
    EXPECT_EQ(entry->phase, rc::Phase::kAwaitingReply);
    EXPECT_EQ(entry->correlationId, 41u);
    EXPECT_TRUE(entry->sentAt == kT0 + 3s);
    EXPECT_TRUE(entry->deadline == kT0 + 33s);
    EXPECT_TRUE(entry->settleAt == kT0 + 18s) << "settle 从发送时刻重新起算";
    EXPECT_FALSE(entry->completionSeen);

    EXPECT_TRUE(RelocateDueIsEmpty(table.CollectDue(kT0 + 30s))) << "写标记的截止不再生效";

    const auto due = table.CollectDue(kT0 + 33s);
    ASSERT_EQ(due.toVerify.size(), 1u) << "完成通知永远不来:按 no_reply 转核实";
    EXPECT_EQ(due.toVerify[0], RelocateKey(kRelocatePlayerA, seq));
    EXPECT_EQ(due.replyTimedOut, 1u);
    EXPECT_EQ(due.markWriteTimedOut, 0u);
    EXPECT_EQ(entry->phase, rc::Phase::kVerifying);
    EXPECT_EQ(entry->evidence, rc::Evidence::kNoReply);
    EXPECT_EQ(entry->expectation, rc::Expectation::kAtSource);
    EXPECT_TRUE(entry->deadline == kT0 + 33s + 10s);

    // deadline 调大时两只钟一起变宽。
    rc::Entry *wider = AddRelocateEntry(table, kRelocatePlayerB, kT0);
    ASSERT_NE(wider, nullptr);
    rc::Table::MarkSent(*wider, kT0 + 3s, 42, rc::BudgetsFor(40000ms));
    EXPECT_TRUE(wider->settleAt == kT0 + 3s + 45s);
    EXPECT_TRUE(wider->deadline == kT0 + 3s + 50s);
}

TEST(RelocateConfirmTable, VerifyPacingSettleAndDeadlineAreMutuallyExclusive)
{
    rc::Table table;
    rc::Entry *entry = AddRelocateEntry(table, kRelocatePlayerA, kT0); // settleAt = kT0 + 15s
    ASSERT_NE(entry, nullptr);
    const uint64_t seq = entry->seq;
    const auto t = kT0 + 1s;

    // 1. 核实在途:到了重试时刻(BeginVerify 把 nextVerifyAt 置为 t)也不重发。
    rc::Table::BeginVerify(*entry, t, rc::Evidence::kNotSent, rc::Expectation::kAtSource);
    EXPECT_TRUE(entry->deadline == t + 10s);
    EXPECT_EQ(rc::Table::MarkVerifySent(*entry), 1u);
    EXPECT_TRUE(entry->verifyInFlight);
    EXPECT_TRUE(RelocateDueIsEmpty(table.CollectDue(t + 2s)));

    // 2. 这次没读到:1s 后重试,不提前。原来 Redis 重连时可以提前重发;重连补发已删(R14),
    //    改为把时刻推进到条目的重试时刻,验证到点就重发。
    rc::Table::MarkVerifyDeferred(*entry, t + 2s);
    EXPECT_TRUE(entry->nextVerifyAt == t + 3s);
    EXPECT_TRUE(entry->retryPending);
    EXPECT_FALSE(entry->verifyInFlight);
    EXPECT_TRUE(RelocateDueIsEmpty(table.CollectDue(t + 2500ms)));
    {
        const auto due = table.CollectDue(t + 3s);
        ASSERT_EQ(due.toVerify.size(), 1u) << "到了重试时刻:上次没读到的条目重发";
        EXPECT_EQ(due.toVerify[0], RelocateKey(kRelocatePlayerA, seq));
        EXPECT_TRUE(due.verifyExpired.empty());
    }

    // 3. 读到没变但还不许踢:等到 settleAt 再读。
    EXPECT_EQ(rc::Table::MarkVerifySent(*entry), 2u);
    EXPECT_FALSE(entry->retryPending);
    const auto deadlineBeforeWait = entry->deadline;
    rc::Table::WaitForSettle(*entry);
    EXPECT_TRUE(entry->nextVerifyAt == entry->settleAt);
    EXPECT_TRUE(entry->deadline == (std::max)(deadlineBeforeWait, entry->settleAt + rc::kVerifyBudget));
    EXPECT_TRUE(entry->deadline == kT0 + 25s) << "本轮核实的截止顺延到 settle 之后一整轮";
    EXPECT_FALSE(entry->verifyInFlight);
    EXPECT_FALSE(entry->retryPending);
    EXPECT_TRUE(RelocateDueIsEmpty(table.CollectDue(entry->settleAt - 1ms))) << "settle 之前不读";
    {
        const auto due = table.CollectDue(entry->settleAt);
        ASSERT_EQ(due.toVerify.size(), 1u) << "到 settleAt 再读一次";
        EXPECT_TRUE(due.verifyExpired.empty());
    }

    // 4. 到期只进 verifyExpired,不同时进 toVerify;在途也照样到期(黑洞连接不会回空应答)。
    {
        const auto due = table.CollectDue(entry->deadline);
        ASSERT_EQ(due.verifyExpired.size(), 1u);
        EXPECT_EQ(due.verifyExpired[0], RelocateKey(kRelocatePlayerA, seq));
        EXPECT_TRUE(due.toVerify.empty());
        EXPECT_TRUE(due.landingToCheck.empty());
    }
    rc::Table::MarkVerifySent(*entry);
    {
        const auto due = table.CollectDue(entry->deadline);
        EXPECT_EQ(due.verifyExpired.size(), 1u);
        EXPECT_TRUE(due.toVerify.empty());
    }
    EXPECT_EQ(table.size(), 1u) << "CollectDue 不结清条目:由调用方踢线 / 放弃时取走";
}

TEST(RelocateConfirmTable, TransportFailureWaitsForSettleBeforeTheFirstRead)
{
    rc::Table table;
    rc::Entry *entry = AddRelocateEntry(table, kRelocatePlayerA, kT0);
    ASSERT_NE(entry, nullptr);
    const uint64_t seq = entry->seq;

    rc::Table::MarkSent(*entry, kT0 + 1s, 41, RelocateBudgets());
    // 传输失败被认领:粘合层**不**调 MarkCompletion(结果未知不是结局),只换证据转核实。
    rc::Table::BeginVerify(*entry, kT0 + 2s, rc::Evidence::kTransportFailed, rc::Expectation::kAtSource);
    EXPECT_FALSE(entry->completionSeen);
    EXPECT_TRUE(rc::RequestOutcomeUnsettled(*entry)) << "没拿到带应答体的完成通知:本次请求的结局一直算未定";
    ASSERT_TRUE(rc::MustReadAfterSettle(entry->evidence, rc::RequestOutcomeUnsettled(*entry))) << "结果未知:等 settle";
    // 证据本身就够:即使把「结局未定」这一项拿掉,传输失败照样等 settle、不提前踢、读不到不盲踢。
    EXPECT_TRUE(rc::MustReadAfterSettle(rc::Evidence::kTransportFailed, /*requestUnsettled=*/false));
    EXPECT_FALSE(rc::MayKickBeforeSettle(rc::Evidence::kTransportFailed, /*requestUnsettled=*/false));
    EXPECT_FALSE(rc::ShouldKickUnverified(rc::Evidence::kTransportFailed, /*requestUnsettled=*/false, true));
    rc::Table::WaitForSettle(*entry); // 还没读过就可以等
    EXPECT_TRUE(entry->nextVerifyAt == kT0 + 16s) << "settleAt = 发送时刻 + 15s";
    EXPECT_TRUE(entry->deadline == kT0 + 26s);
    EXPECT_FALSE(entry->retryPending);
    EXPECT_FALSE(entry->verifyInFlight);
    EXPECT_EQ(entry->verifyGen, 0u) << "一次都没读过";

    EXPECT_TRUE(RelocateDueIsEmpty(table.CollectDue(kT0 + 16s - 1ms))) << "settle 之前不提前读";
    const auto due = table.CollectDue(kT0 + 16s);
    ASSERT_EQ(due.toVerify.size(), 1u);
    EXPECT_EQ(due.toVerify[0], RelocateKey(kRelocatePlayerA, seq));
    EXPECT_TRUE(due.verifyExpired.empty());
}

TEST(RelocateConfirmTable, LandingEntriesAreReportedAndVerifyGenerationAdvances)
{
    rc::Table table;
    rc::Entry *entry = AddRelocateEntry(table, kRelocatePlayerA, kT0);
    ASSERT_NE(entry, nullptr);
    const uint64_t seq = entry->seq;
    rc::Table::MarkSent(*entry, kT0 + 1s, 41, RelocateBudgets());
    const auto t = kT0 + 2s;

    // ① 受理判据:核实在途时进场路由回到本节点,条目转去落地。
    rc::Table::BeginVerify(*entry, t, rc::Evidence::kReplySucceeded, rc::Expectation::kAtSource);
    const uint32_t gen = rc::Table::MarkVerifySent(*entry);
    EXPECT_TRUE(rc::AcceptsVerifyReply(*entry, gen));
    EXPECT_FALSE(rc::AcceptsVerifyReply(*entry, gen + 1));
    rc::Table::BeginLanding(*entry, t, /*reentered=*/true, /*loadPending=*/false);
    EXPECT_EQ(entry->phase, rc::Phase::kLanding);
    EXPECT_FALSE(entry->verifyInFlight);
    EXPECT_FALSE(entry->retryPending);
    EXPECT_TRUE(entry->reentered);
    EXPECT_TRUE(entry->deadline == t + 60s);
    EXPECT_EQ(entry->verifyGen, gen) << "转去落地不动代际";
    EXPECT_FALSE(rc::AcceptsVerifyReply(*entry, gen)) << "在途的旧核实应答从此作废";

    {
        const auto due = table.CollectDue(t + 1s);
        ASSERT_EQ(due.landingToCheck.size(), 1u) << "落地条目每拍都报:实体建出来没有由调用方看";
        EXPECT_EQ(due.landingToCheck[0], RelocateKey(kRelocatePlayerA, seq));
        EXPECT_TRUE(due.toVerify.empty());
        EXPECT_TRUE(due.verifyExpired.empty());
    }
    {
        const auto due = table.CollectDue(t + 60s + 1h);
        EXPECT_EQ(due.landingToCheck.size(), 1u) << "过了截止也只是报出来:超时由 DecideLanding 判";
        EXPECT_TRUE(due.toVerify.empty());
        EXPECT_TRUE(due.verifyExpired.empty());
    }

    // ② 幂等:同一条路由可能到两次(gate 侧补发)。
    rc::Table::BeginLanding(*entry, t + 5s, /*reentered=*/true, /*loadPending=*/true);
    EXPECT_TRUE(entry->deadline == t + 60s) << "同一次载入的重复路由:截止不动";
    rc::Table::BeginLanding(*entry, t + 5s, /*reentered=*/true, /*loadPending=*/false);
    EXPECT_TRUE(entry->deadline == t + 65s)
        << "上一次载入已结束 = 真正的第二次进场:截止重新起算,否则新载入会撞上第一次的截止被判超时";
    EXPECT_TRUE(entry->reentered);

    // ① 续:落地被放弃后新一轮核实,代际前进,旧应答可以被识别。
    rc::Table::BeginVerify(*entry, t + 70s, rc::Evidence::kLandingAbandoned, rc::Expectation::kAtThisNode);
    const uint32_t gen2 = rc::Table::MarkVerifySent(*entry);
    EXPECT_EQ(gen2, gen + 1);
    EXPECT_FALSE(rc::AcceptsVerifyReply(*entry, gen));
    EXPECT_TRUE(rc::AcceptsVerifyReply(*entry, gen2));

    // ③ 核实读到「落在本节点的另一个场景」:路由还没到(reentered 为假)。
    rc::Entry *waiting = AddRelocateEntry(table, kRelocatePlayerB, kT0);
    ASSERT_NE(waiting, nullptr);
    rc::Table::BeginVerify(*waiting, t, rc::Evidence::kReplySucceeded, rc::Expectation::kAtSource);
    rc::Table::BeginLanding(*waiting, t, /*reentered=*/false, /*loadPending=*/false);
    EXPECT_EQ(waiting->phase, rc::Phase::kLanding);
    EXPECT_FALSE(waiting->reentered);
    EXPECT_TRUE(waiting->deadline == t + 60s);
    rc::Table::BeginLanding(*waiting, t + 5s, /*reentered=*/true, /*loadPending=*/true);
    EXPECT_TRUE(waiting->reentered) << "路由到了";
    EXPECT_TRUE(waiting->deadline == t + 65s) << "从路由到达起重新给足载入时间";
    rc::Table::BeginLanding(*waiting, t + 9s, /*reentered=*/false, /*loadPending=*/false);
    EXPECT_TRUE(waiting->reentered) << "reentered 只增不减";
    EXPECT_TRUE(waiting->deadline == t + 65s) << "已在落地、入参 reentered 为假:什么都不改";
}

TEST(RelocateConfirmTable, StaleVerifyReplyIsRejectedAfterTheEntryMovedOn)
{
    rc::Table table;
    rc::Entry *entry = AddRelocateEntry(table, kRelocatePlayerA, kT0);
    ASSERT_NE(entry, nullptr);
    rc::Table::MarkSent(*entry, kT0 + 1s, 41, RelocateBudgets());

    // 时序一:核实在途时同会话的进场路由到达,载入在途。旧应答读到的「仍指向源场景」不得踢掉正在本节点载入的合法会话。
    rc::Table::BeginVerify(*entry, kT0 + 2s, rc::Evidence::kReplyRejected, rc::Expectation::kAtSource);
    const uint32_t gen = rc::Table::MarkVerifySent(*entry);
    ASSERT_TRUE(rc::AcceptsVerifyReply(*entry, gen));
    rc::Table::BeginLanding(*entry, kT0 + 3s, /*reentered=*/true, /*loadPending=*/true);
    EXPECT_FALSE(rc::AcceptsVerifyReply(*entry, gen));

    // 时序二:落地被放弃、新一轮核实已开始,但新命令还没发(等 settle / Redis 推迟)。旧应答的代际仍对得上,
    // 却是按上一轮的期望(kAtSource)读的,不能当成这一轮(kAtThisNode)的读数。
    rc::Table::BeginVerify(*entry, kT0 + 4s, rc::Evidence::kLandingAbandoned, rc::Expectation::kAtThisNode);
    EXPECT_EQ(entry->verifyGen, gen) << "只有 MarkVerifySent 自增代际";
    EXPECT_FALSE(entry->verifyInFlight);
    EXPECT_FALSE(rc::AcceptsVerifyReply(*entry, gen));
    rc::Table::WaitForSettle(*entry);
    EXPECT_FALSE(rc::AcceptsVerifyReply(*entry, gen));
    rc::Table::MarkVerifyDeferred(*entry, kT0 + 5s);
    EXPECT_FALSE(rc::AcceptsVerifyReply(*entry, gen)) << "过期的空应答同样不得再去推迟这一轮";
    const uint32_t gen2 = rc::Table::MarkVerifySent(*entry);
    EXPECT_EQ(gen2, gen + 1);
    EXPECT_FALSE(rc::AcceptsVerifyReply(*entry, gen));
    EXPECT_TRUE(rc::AcceptsVerifyReply(*entry, gen2));

    // 不在核实阶段的条目一律不受理,哪怕在途位与代际都对得上。
    for (const auto phase : kAllRelocatePhases)
    {
        rc::Entry probe;
        probe.phase = phase;
        probe.verifyInFlight = true;
        probe.verifyGen = 3;
        EXPECT_EQ(rc::AcceptsVerifyReply(probe, 3), phase == rc::Phase::kVerifying) << rc::PhaseName(phase);
    }
}

// ── 预算与名表 ──

TEST(RelocateConfirmBudgets, Derivations)
{
    static_assert(rc::BudgetsFor(13500ms).settleWindow == 19s, "预算派生必须能在编译期求值(纯函数)");
    const rc::Budgets atCurrentConfig{19s, 30s};
    EXPECT_TRUE(rc::BudgetsFor(13500ms) == atCurrentConfig)
        << "base_deploy_config.yaml 的 13.5s + Kafka 写 5s = 18.5s,低于下限取 19s;兜底 30s";
    EXPECT_TRUE(rc::BudgetsFor(10000ms) == atCurrentConfig) << "宿主没 Apply 配置时的内置缺省 10s:下限兜住,不缩到 15s";
    EXPECT_TRUE(rc::BudgetsFor(0ms) == atCurrentConfig) << "deadline 被配小时两个下限不跟着缩";
    const rc::Budgets atTwentySeconds{25s, 30s};
    EXPECT_TRUE(rc::BudgetsFor(20000ms) == atTwentySeconds);
    const rc::Budgets atFortySeconds{45s, 50s};
    EXPECT_TRUE(rc::BudgetsFor(40000ms) == atFortySeconds) << "settle 越过兜底下限后,等完成通知的预算跟着抬";
    EXPECT_TRUE(rc::Budgets{} == atCurrentConfig) << "默认预算 = 两个下限";

    for (const auto deadline : {0ms, 10000ms, 13500ms, 20000ms, 40000ms})
    {
        const auto budgets = rc::BudgetsFor(deadline);
        EXPECT_TRUE(budgets.replyWait > budgets.settleWindow)
            << "no_reply 出现时一定已过 settleAt deadline_ms=" << deadline.count();
        EXPECT_TRUE(budgets.settleWindow > deadline) << "deadline_ms=" << deadline.count();
    }

    EXPECT_TRUE(rc::kLandingBudget > 31500ms + 5000ms) << "AsyncLoad 6 次退避约 31.5s + 载入前资格核对(A2′)5s";
    EXPECT_TRUE(rc::kVerifyRetryInterval < rc::kVerifyBudget);
    EXPECT_TRUE(rc::kReplyWaitBudget == 30s);
    EXPECT_TRUE(rc::kMarkWriteBudget == 30s);
    EXPECT_TRUE(rc::kSmSettleWindow == 19s)
        << "= scene_manager zrpc Timeout 11.5s + 2s + Kafka 写 5s = 18.5s 取整(Go relocate_settle_crosslang_test.go 按 yaml 核对)";
    EXPECT_TRUE(rc::kSettleAfterCallDeadline == 5s)
        << "= scene_manager_service.yaml 的 KafkaWriteTimeoutSeconds:调大那边必须同步这里";
    EXPECT_TRUE(rc::kSmSettleWindow < rc::kReplyWaitBudget);
}

TEST(RelocateConfirmBudgets, SettleWindowCoversTheSceneManagerCallDeadline)
{
    // 上游比下游宽:deadline 到期之后 scene_manager 的 handler 最多再跑一个 Kafka 写超时,settle 窗口必须盖住它。
    // 宿主里没有 Apply 过配置,取到的是内置默认 10000ms。
    const auto deadline = grpc_call_deadline::Get(eNodeType::SceneManagerNodeService);
    const auto budgets = rc::BudgetsFor(deadline);
    EXPECT_TRUE(budgets.settleWindow >= deadline + rc::kSettleAfterCallDeadline) << "deadline_ms=" << deadline.count();
    EXPECT_TRUE(budgets.replyWait > budgets.settleWindow);
    // 上面两条对任何 deadline 都由 BudgetsFor 的定义保证;下面两条不经 BudgetsFor,钉的是「当前配置」本身:
    // 宿主没 Apply 过配置,取到的是内置默认 10000ms(给宿主 Apply 过别的配置时改这里)。部署配置
    // base_deploy_config.yaml 给 SceneManagerNodeService 配的是 13500(scene_manager Timeout 11500 + 2000),比内置默认宽;
    // settle 的下限常量对两者都够用 —— 它按 scene_manager 允许的最小 deadline 取,由 Go 的
    // relocate_settle_crosslang_test.go 按 yaml 的 Timeout 与 Kafka 写超时核对。
    EXPECT_EQ(deadline.count(), 10000);
    EXPECT_TRUE(rc::kSmSettleWindow >= deadline + rc::kSettleAfterCallDeadline);
}

TEST(RelocateConfirmNames, CoverEveryValue)
{
    ExpectRelocateNamesCoverEveryValue<rc::Phase>("Phase", rc::kPhaseCount, rc::PhaseName);
    ExpectRelocateNamesCoverEveryValue<rc::Evidence>("Evidence", rc::kEvidenceCount, rc::EvidenceName);
    ExpectRelocateNamesCoverEveryValue<rc::Expectation>("Expectation", rc::kExpectationCount, rc::ExpectationName);
    ExpectRelocateNamesCoverEveryValue<rc::Verdict>("Verdict", rc::kVerdictCount, rc::VerdictName);
    ExpectRelocateNamesCoverEveryValue<rc::VerifyAction>("VerifyAction", rc::kVerifyActionCount, rc::VerifyActionName);
    ExpectRelocateNamesCoverEveryValue<rc::LandingAction>("LandingAction", rc::kLandingActionCount,
                                                         rc::LandingActionName);
    ExpectRelocateNamesCoverEveryValue<rc::TicketDecision>("TicketDecision", rc::kTicketDecisionCount,
                                                          rc::TicketDecisionName);
    ExpectRelocateNamesCoverEveryValue<rc::Outcome>("Outcome", rc::kOutcomeCount, rc::OutcomeName);
    ExpectRelocateNamesCoverEveryValue<rc::GatePushResult>("GatePushResult", rc::kGatePushResultCount,
                                                          rc::GatePushResultName);
    ExpectRelocateNamesCoverEveryValue<rc::MarkWrite>("MarkWrite", rc::kMarkWriteCount, rc::MarkWriteName);
    ExpectRelocateNamesCoverEveryValue<rc::ClaimAction>("ClaimAction", rc::kClaimActionCount, rc::ClaimActionName);
    ExpectRelocateNamesCoverEveryValue<rc::CredentialAction>("CredentialAction", rc::kCredentialActionCount,
                                                            rc::CredentialActionName);

    // [RelocateConfirm] 汇总行的 key 与逐条日志的取值:runbook 按原文 grep,改名要同步 runbook。
    const char *const outcomeNames[] = {
        "granted",       "moved_elsewhere", "landed_here",     "superseded",
        "indeterminate", "kick_verified",   "kick_unverified", "gave_up_unverified",
    };
    ASSERT_EQ(std::size(outcomeNames), rc::kOutcomeCount);
    for (std::size_t i = 0; i < rc::kOutcomeCount; ++i)
    {
        EXPECT_STREQ(rc::OutcomeName(static_cast<rc::Outcome>(i)), outcomeNames[i]) << "outcome=" << i;
    }
    const char *const credentialNames[] = {
        "none", "keep_existing", "skip_local_holder", "skip_identity", "skip_dev_bypass", "attempted",
    };
    ASSERT_EQ(std::size(credentialNames), rc::kCredentialActionCount);
    for (std::size_t i = 0; i < rc::kCredentialActionCount; ++i)
    {
        EXPECT_STREQ(rc::CredentialActionName(static_cast<rc::CredentialAction>(i)), credentialNames[i])
            << "credential=" << i;
    }
    const char *const pushNames[] = {"sent", "gate_gone", "gate_replaced", "no_client"};
    ASSERT_EQ(std::size(pushNames), rc::kGatePushResultCount);
    for (std::size_t i = 0; i < rc::kGatePushResultCount; ++i)
    {
        EXPECT_STREQ(rc::GatePushResultName(static_cast<rc::GatePushResult>(i)), pushNames[i]) << "push=" << i;
    }
    EXPECT_STREQ(rc::EvidenceName(rc::Evidence::kTransportFailed), "transport_failed");
    EXPECT_STREQ(rc::TicketDecisionName(rc::TicketDecision::kVoidClientGone), "void_client_gone");
    EXPECT_STREQ(rc::kVerdictUnread, "unread") << "没有读数的结清 / 踢线在日志里的 verdict= 取值";
}

// ── 退出意图组件上给改派用的两个事实(player_exit_intent.h)──

TEST(RelocateConfirmIntent, ClientDisconnectIsStickyOnMerge)
{
    PlayerExitIntentComp intent;
    intent.cause = ExitCause::kSceneDrain;
    EXPECT_FALSE(intent.clientDisconnected) << "默认 = 会话还活着";
    EXPECT_EQ(intent.sceneIdAtExit, 0u) << "默认 = 源场景未知(核实一律判不清、不踢)";

    player_exit::MergeExitCause(intent, ExitCause::kClientDisconnect, /*devBypassSuppressesTransfer=*/false);
    EXPECT_TRUE(intent.clientDisconnected) << "排空发起的退出之后客户端才断线:会话已死,改派票据要作废";
    EXPECT_FALSE(intent.releaseMarkSuppressed) << "客户端断线不参与压制规则";
    EXPECT_EQ(intent.cause, ExitCause::kSceneDrain) << "原因保持第一次的";

    player_exit::MergeExitCause(intent, ExitCause::kNodeShutdown, false);
    EXPECT_TRUE(intent.clientDisconnected) << "置位后不再清";

    for (const auto incoming : kAllExitCauses)
    {
        if (incoming == ExitCause::kClientDisconnect)
        {
            continue;
        }
        PlayerExitIntentComp fresh;
        fresh.cause = ExitCause::kSceneDrain;
        player_exit::MergeExitCause(fresh, incoming, false);
        EXPECT_FALSE(fresh.clientDisconnected) << "incoming=" << player_exit::ExitCauseName(incoming);
    }
}

TEST(RelocateConfirmIntent, HandoffEnterSceneMayBeInFlightCoversBothExitWinsBranches)
{
    // A1′(M11)与改派的「更早请求可能还会被放行」共用这一个判据,两处「退出优先」分支都要覆盖到。
    PlayerExitIntentComp issued;
    issued.travelHandoffMarkIssued = true;
    const PlayerExitIntentComp plain{};
    EXPECT_TRUE(player_exit::HandoffEnterSceneMayBeInFlight(true, nullptr))
        << "FinishExitAfterPersist 自己的「退出优先」分支:组件已摘,只剩局部变量";
    EXPECT_TRUE(player_exit::HandoffEnterSceneMayBeInFlight(false, &issued))
        << "HandlePlayerAsyncSaved 的「退出优先」分支把它记在意图组件上";
    EXPECT_TRUE(player_exit::HandoffEnterSceneMayBeInFlight(true, &plain));
    EXPECT_FALSE(player_exit::HandoffEnterSceneMayBeInFlight(false, &plain));
    EXPECT_FALSE(player_exit::HandoffEnterSceneMayBeInFlight(false, nullptr));
}

// ── ECS 级接缝:直接驱动排空(BeginSceneDrain)、退出收尾、进场 Reconcile、定时扫描与两个 Dispatch ──
// 宿主里没有 scene_manager(SelectSceneManagerEntity 返回 null:改派没发出去)、没有 gate(按会话推送 = push_gate_gone)、
// 没有 zone Redis(改派标记不写;核实读发不出去 = verify_deferred)。所以这里走得到的是:登记 → 没发出去 → 核实推迟 →
// 读不到时的处置,以及落回本节点的各条路径;kAwaitingReply 之后的路径只有上面的纯函数 / Table 用例(见文件头)。
// 本节不构造 ScopedFakeSceneManagerNode:需要明确走"没有可派发节点"的分支,不能意外发起真实 RPC。
// 时间:登记与 Reconcile 走真实的单调时钟,所以 SweepRelocateConfirms 的时刻以「现在」为基准加偏移注入;断言只依赖
// 偏移量之间的关系(各预算都是秒级以上),不依赖用例本身跑了多久。
namespace
{
template <typename Enum>
constexpr std::size_t RelocateIndex(Enum value)
{
    return static_cast<std::size_t>(value);
}

relocate_confirm_stats::Snapshot RelocateStats()
{
    return relocate_confirm_stats::Read();
}

// 逐项比对两份计数快照,失败时指出是哪一项。用法:expected = 基线,只改预期会动的项 —— 其余项不动也一并断言了。
void ExpectRelocateStats(const relocate_confirm_stats::Snapshot &actual,
                         const relocate_confirm_stats::Snapshot &expected)
{
    for (std::size_t i = 0; i < rc::kTicketDecisionCount; ++i)
    {
        EXPECT_EQ(actual.ticketDecisions[i], expected.ticketDecisions[i]) << rc::kTicketDecisionNames[i];
    }
    EXPECT_EQ(actual.untrackedOverflow, expected.untrackedOverflow) << "untracked_overflow";
    EXPECT_EQ(actual.cancelledOnReentry, expected.cancelledOnReentry) << "cancelled_on_reentry";
    EXPECT_EQ(actual.ticketsDroppedDeposed, expected.ticketsDroppedDeposed) << "ticket_dropped_deposed";
    EXPECT_EQ(actual.replyVerified, expected.replyVerified) << "reply_verified";
    EXPECT_EQ(actual.replyIgnored, expected.replyIgnored) << "reply_ignored";
    EXPECT_EQ(actual.transportFailed, expected.transportFailed) << "transport_failed";
    EXPECT_EQ(actual.notSent, expected.notSent) << "not_sent";
    EXPECT_EQ(actual.markWriteTimeout, expected.markWriteTimeout) << "mark_write_timeout";
    EXPECT_EQ(actual.replyTimeout, expected.replyTimeout) << "reply_timeout";
    EXPECT_EQ(actual.verifyDeferred, expected.verifyDeferred) << "verify_deferred";
    EXPECT_EQ(actual.settleWaits, expected.settleWaits) << "settle_waits";
    for (std::size_t i = 0; i < rc::kOutcomeCount; ++i)
    {
        EXPECT_EQ(actual.outcomes[i], expected.outcomes[i]) << rc::kOutcomeNames[i];
    }
    for (std::size_t i = 0; i < rc::kGatePushResultCount; ++i)
    {
        EXPECT_EQ(actual.push[i], expected.push[i]) << "push_" << rc::kGatePushResultNames[i];
    }
    for (std::size_t i = 0; i < rc::kCredentialActionCount; ++i)
    {
        EXPECT_EQ(actual.credentialActions[i], expected.credentialActions[i])
            << "credential_" << rc::kCredentialActionNames[i];
    }
    EXPECT_EQ(actual.credentialWritten, expected.credentialWritten) << "credential_written";
    EXPECT_EQ(actual.credentialEpochMoved, expected.credentialEpochMoved) << "credential_epoch_moved";
    EXPECT_EQ(actual.credentialFailed, expected.credentialFailed) << "credential_failed";
    EXPECT_EQ(actual.credentialSuperseded, expected.credentialSuperseded) << "credential_superseded";
    EXPECT_EQ(actual.hostedResent, expected.hostedResent) << "hosted_resent";
    // 兜底:以后给 Snapshot 加了字段而上面没跟着逐项列出时,这一条会红(上面各项都绿、只有它红 = 漏列了新字段)。
    EXPECT_TRUE(actual == expected) << "relocate_confirm_stats::Snapshot 有 ExpectRelocateStats 没逐项列出的字段";
}

// 作用域内把节点身份探针置为「确认有效」;离开作用域(含 ASSERT 失败提前返回)一律复位成「未注入 = 不确认」。
// 探针是 thread_local 的,而 gtest 的用例都跑在同一条线程上:不复位会改变后面所有走 A1′ 的用例的判定
// (--gtest_shuffle 下尤其难查)。
struct ScopedConfirmedNodeIdentity
{
    ScopedConfirmedNodeIdentity() { PlayerLifecycleSystem::SetNodeIdentityProbe([] { return true; }); }
    ~ScopedConfirmedNodeIdentity() { PlayerLifecycleSystem::SetNodeIdentityProbe({}); }
    ScopedConfirmedNodeIdentity(const ScopedConfirmedNodeIdentity &) = delete;
    ScopedConfirmedNodeIdentity &operator=(const ScopedConfirmedNodeIdentity &) = delete;
};

// 待确认表、改派票据表、待入场表都是 thread_local,不随 tlsEcs.Clear() 清。每条 ECS 用例开头和结尾各调一次:本节的
// 用例都用 kExitPlayerId,前一条留下的条目会让下一条的登记把它计成 superseded;前一条在发票之后失败(ASSERT 提前
// 返回)会把票据留给下一条。计数基线一律在开头这一次**之后**取(第 ① 步会动 cancelled_on_reentry 与 superseded)。
void DrainRelocateConfirms()
{
    // 本节会往待入场表里放 kExitPlayerId 的条目(模拟载入在途),别留给下一条。
    PlayerLifecycleSystem::GetPendingEnterMap().erase(kExitPlayerId);
    // ① 会话 0 的进场:删掉残留票据,并把残留条目按 superseded 结清。票据表没有公开访问器,这是唯一能清它的入口。
    //    前提:进程不在整节点疏散中。本文件没有用例调 BeginEmergencyRelocateAll(那个标志没有复位入口);
    //    会话 0 的进场在疏散中也照样作废票据,但疏散态本身清不掉 —— 以后要加这类用例,得先给它配一个单测复位口。
    PlayerLifecycleSystem::ReconcileRelocateOnReentry(kExitPlayerId, 0);
    // ② 别的玩家的残留条目(本节不产生,防御):第一拍把各阶段都推到「核实读不到」,第二拍让那一轮核实到期。
    const auto farFuture = rc::Clock::now() + std::chrono::hours(1);
    PlayerLifecycleSystem::SweepRelocateConfirms(farFuture);
    PlayerLifecycleSystem::SweepRelocateConfirms(farFuture + rc::kVerifyBudget + 1s);
    // ③
    ASSERT_EQ(PlayerLifecycleSystem::RelocateConfirmsPending(), 0u);
}

// 把玩家放进一个场景:场景挂 SceneInfoComp,玩家挂唯一的成员事实 SceneEntityComp。
// BeginSceneDrain 查询玩家绑定,HandleExitGameNode 从场景抄 sceneIdAtExit。返回场景实体。
// 必须在 MakeOnlinePlayer / MakeExitingPlayer 之后调:它们里面的 tlsEcs.Clear() 会清 sceneRegistry。
SceneEntity PlaceInScene(entt::entity player, uint64_t sceneId)
{
    const auto scene = tlsEcs.sceneRegistry.create();
    tlsEcs.sceneRegistry.emplace<SceneInfoComp>(scene).set_scene_id(sceneId);
    tlsEcs.actorRegistry.emplace<SceneEntityComp>(player).sceneEntity = scene;
    return scene;
}

// 登记一条「没发出去」的改派:在线玩家(会话 kSessionAtExit、缓存 owner_epoch 5)站在 kRelocateSourceScene 里,盘上已是
// 当前内存。排空仍提交SQL release，明确回COMMITTED后才收尾。返回后实体已销毁、会话映射已摘,待确认表里有他的
// 一条 kVerifying / kNotSent 条目:没有 scene_manager → 没发出去 → 立即核实;没有 Redis → 核实推迟。
// 计数只动三项:dispatch、not_sent、verify_deferred 各 +1。
// 以上是「表里没有他的旧条目」时的结果。表里已有他的一条旧条目时再调:旧条目被顶掉,多计一项 superseded;
// 旧条目名下若还有结局未定的请求,新条目带上「更早请求可能被放行」,首次核实改为等 settle
// (settle_waits +1 而不是 verify_deferred +1)。
void RegisterNotSentRelocate()
{
    PlayerStoreDirectFixture store;
    const auto player = MakeOnlinePlayer(kSessionAtExit);
    tlsEcs.actorRegistry.emplace<PlayerOwnerEpochComp>(player).epoch = 5;
    const auto scene = PlaceInScene(player, kRelocateSourceScene);
    ASSERT_TRUE(MarkPersisted(player)); // 最后做:快照要与退出时再 marshal 出来的那一份逐字节相同
    ASSERT_TRUE(SeedCurrentPlayerStore(player));
    ASSERT_EQ(PlayerLifecycleSystem::BeginSceneDrain(scene), 1u);
    ASSERT_NO_FATAL_FAILURE(CommitPendingExit(store, player));
    ASSERT_FALSE(tlsEcs.actorRegistry.valid(player)) << "SQL释放已提交，退出实体已销毁";
    ASSERT_EQ(PlayerLifecycleSystem::RelocateConfirmsPending(), 1u);
}

// 一个「退出存盘在途」的玩家,站在源场景里:第一次退出原因 = 单场景排空,会话 kSessionAtExit 仍映射到本玩家,
// 缓存 owner_epoch 5。对返回的场景做 BeginSceneDrain 会给他发一张改派票据(已在退出中:只合并原因,实体与票据都留着),
// 之后用 HandlePlayerAsyncSaved(MarshalAsSaved) 让退出收敛。
struct RelocateExitingPlayer
{
    entt::entity player{entt::null};
    SceneEntity scene{entt::null};
};

RelocateExitingPlayer MakeRelocateExitingPlayer(bool travelHandoffMarkIssued = false)
{
    RelocateExitingPlayer made;
    made.player = MakeExitingPlayer(kSessionAtExit, kSessionAtExit);
    auto &intent = tlsEcs.actorRegistry.get<PlayerExitIntentComp>(made.player);
    intent.cause = ExitCause::kSceneDrain;
    intent.travelHandoffMarkIssued = travelHandoffMarkIssued;
    tlsEcs.actorRegistry.emplace<PlayerOwnerEpochComp>(made.player).epoch = 5;
    made.scene = PlaceInScene(made.player, kRelocateSourceScene);
    return made;
}
} // namespace

// 不建立场景成员反向索引。旧排空实现只查那份索引,此夹具会返回 0;修复后只查玩家绑定。
TEST(RelocateConfirmEcs, BeginSceneDrainOnlyCountsResidentsOfThatScene)
{
    ScopedPersistedPlayerCleanup cleanup;
    tlsEcs.Clear();
    SessionMap().clear();
    constexpr Guid targetId = kExitPlayerId + 71;
    constexpr Guid otherId = kExitPlayerId + 72;
    struct TicketCleanup
    {
        Guid targetId;
        Guid otherId;
        ~TicketCleanup()
        {
            PlayerLifecycleSystem::ReconcileRelocateOnReentry(targetId, 0);
            PlayerLifecycleSystem::ReconcileRelocateOnReentry(otherId, 0);
        }
    } ticketCleanup{targetId, otherId};
    PlayerLifecycleSystem::ReconcileRelocateOnReentry(targetId, 0);
    PlayerLifecycleSystem::ReconcileRelocateOnReentry(otherId, 0);

    // 已退出中且未耗尽重存次数:真实排空只登记票据、合并原因,不触碰 Redis 或网络。
    const auto makeResident = [](Guid id, SessionId session)
    {
        const auto player = tlsEcs.actorRegistry.create();
        tlsEcs.actorRegistry.emplace<Player>(player);
        tlsEcs.actorRegistry.emplace<PlayerGuidComp>(player, id);
        auto& snapshot = tlsEcs.actorRegistry.emplace<PlayerSessionSnapshotComp>(player);
        snapshot.set_player_id(id);
        snapshot.set_gate_session_id(session);
        tlsEcs.actorRegistry.emplace<UnregisterPlayer>(player);
        auto& intent = tlsEcs.actorRegistry.emplace<PlayerExitIntentComp>(player);
        intent.sessionAtExit = session;
        intent.cause = ExitCause::kSceneDrain;
        tlsEcs.playerList.emplace(id, player);
        SessionMap().insert_or_assign(session, id);
        return player;
    };
    const auto target = makeResident(targetId, kSessionAtExit);
    const auto other = makeResident(otherId, kNewerSession);
    const auto targetScene = PlaceInScene(target, kRelocateSourceScene);
    const auto otherScene = PlaceInScene(other, kRelocateSourceScene + 1);
    const auto cancelledBefore = RelocateStats().cancelledOnReentry;

    EXPECT_EQ(PlayerLifecycleSystem::BeginSceneDrain(targetScene), 1u);

    ASSERT_TRUE(tlsEcs.actorRegistry.valid(target));
    ASSERT_TRUE(tlsEcs.actorRegistry.valid(other));
    EXPECT_EQ(tlsEcs.actorRegistry.get<SceneEntityComp>(target).sceneEntity, targetScene);
    EXPECT_EQ(tlsEcs.actorRegistry.get<SceneEntityComp>(other).sceneEntity, otherScene);
    PlayerLifecycleSystem::ReconcileRelocateOnReentry(otherId, 0);
    EXPECT_EQ(RelocateStats().cancelledOnReentry, cancelledBefore) << "另一场景不能获得排空票据";
    PlayerLifecycleSystem::ReconcileRelocateOnReentry(targetId, 0);
    EXPECT_EQ(RelocateStats().cancelledOnReentry, cancelledBefore + 1) << "只撤销目标场景玩家的票据";
}

// 必需清理走真实销毁入口,宿主没有注册 任何 AOI 离场 sink。
// 修复前只触发通知事件,玩家虽被销毁,格子和观察者仍保留陈旧句柄。
TEST(PlayerLifecycleEcs, DestroyPlayerWithoutDetachLeavesNoAoiResidue)
{
    ScopedPersistedPlayerCleanup cleanup;
    tlsEcs.Clear();
    const auto target = tlsEcs.actorRegistry.create();
    tlsEcs.actorRegistry.emplace<Player>(target);
    tlsEcs.actorRegistry.emplace<PlayerGuidComp>(target, kExitPlayerId);
    tlsEcs.actorRegistry.emplace<Transform>(target);
    tlsEcs.playerList.emplace(kExitPlayerId, target);
    const auto scene = PlaceInScene(target, kRelocateSourceScene);
    const auto watcher = tlsEcs.actorRegistry.create();
    tlsEcs.actorRegistry.emplace<Player>(watcher);
    tlsEcs.actorRegistry.emplace<PlayerGuidComp>(watcher, kExitPlayerId + 1);
    tlsEcs.actorRegistry.emplace<Transform>(watcher);
    tlsEcs.actorRegistry.emplace<SceneEntityComp>(watcher, SceneEntityComp{scene});

    AoiSystem::Update(0); // 首次真实入格创建格子表和双方兴趣表,不预挂空表。
    const auto* beforeGrids = tlsEcs.sceneRegistry.try_get<SceneGridListComp>(scene);
    ASSERT_NE(beforeGrids, nullptr);
    ASSERT_TRUE(std::any_of(beforeGrids->begin(), beforeGrids->end(), [target](const auto& entry)
        { return entry.second.entities.contains(target); }));
    const auto* beforeAoi = tlsEcs.actorRegistry.try_get<AoiListComp>(watcher);
    ASSERT_NE(beforeAoi, nullptr);
    ASSERT_TRUE(beforeAoi->IsVisible(target));

    PlayerLifecycleSystem::DestroyPlayer(kExitPlayerId);

    EXPECT_FALSE(tlsEcs.actorRegistry.valid(target));
    EXPECT_EQ(tlsEcs.GetPlayer(kExitPlayerId), entt::entity{entt::null});
    ASSERT_TRUE(tlsEcs.actorRegistry.valid(watcher));
    const auto* afterAoi = tlsEcs.actorRegistry.try_get<AoiListComp>(watcher);
    ASSERT_NE(afterAoi, nullptr);
    EXPECT_FALSE(afterAoi->IsVisible(target));
    const auto* afterGrids = tlsEcs.sceneRegistry.try_get<SceneGridListComp>(scene);
    ASSERT_NE(afterGrids, nullptr);
    for (const auto& [gridId, grid] : *afterGrids)
    {
        EXPECT_FALSE(grid.entities.contains(target));
    }
}




TEST(RelocateConfirmEcs, DrainWithoutSceneManagerIsVerifiedThenKicked)
{
    // 今天的缺陷:排空 / 疏散的改派发完即忘 —— 没发出去或被拒时实体已销毁、location 仍指向源场景,客户端的会话却还
    // 挂着。现在这次改派被登记下来,核实读不到(宿主没有 Redis)、而本节点替他发的请求确定没写过落点,到期后踢线。
    ASSERT_NO_FATAL_FAILURE(DrainRelocateConfirms());
    const auto before = RelocateStats();
    const auto releaseBefore = exit_release_stats::Read();

    ASSERT_NO_FATAL_FAILURE(RegisterNotSentRelocate());

    EXPECT_EQ(tlsEcs.playerList.count(kExitPlayerId), 0u);
    EXPECT_EQ(SessionMap().count(kSessionAtExit), 0u) << "会话映射随退出收尾摘掉;按会话踢线靠的是条目里抄下的会话号";
    const auto entry = PlayerLifecycleSystem::PeekRelocateConfirm(kExitPlayerId);
    ASSERT_TRUE(entry.has_value());
    EXPECT_NE(entry->seq, 0u);
    EXPECT_EQ(entry->phase, rc::Phase::kVerifying);
    EXPECT_EQ(entry->evidence, rc::Evidence::kNotSent);
    EXPECT_EQ(entry->expectation, rc::Expectation::kAtSource);
    EXPECT_EQ(entry->sessionId, kSessionAtExit);
    EXPECT_EQ(entry->ownerEpoch, 5u);
    EXPECT_EQ(entry->sourceSceneId, kRelocateSourceScene) << "源场景在 LeaveCurrentScene 之前抄进意图组件";
    EXPECT_TRUE(entry->markValue.empty()) << "宿主没有 Redis:改派标记没尝试写";
    EXPECT_EQ(entry->markWrite, rc::MarkWrite::kNotAttempted);
    EXPECT_FALSE(entry->earlierEnterSceneMayReply) << "逐字段显式登记:没有更早的请求在途(缺省值是保守的 true)";
    EXPECT_EQ(entry->correlationId, 0u) << "没发出去";
    EXPECT_FALSE(entry->completionSeen);
    EXPECT_FALSE(entry->verifyInFlight);
    EXPECT_TRUE(entry->retryPending) << "核实读发不出去,等 1s 节拍重试";

    auto expected = before;
    ++expected.ticketDecisions[RelocateIndex(rc::TicketDecision::kDispatch)];
    ++expected.notSent;
    ++expected.verifyDeferred;
    ExpectRelocateStats(RelocateStats(), expected);
    const auto releaseAfter = exit_release_stats::Read();
    const auto skipRelocate = static_cast<std::size_t>(erm::ExitReleaseDecision::kSkipRelocate);
    EXPECT_EQ(releaseAfter.decisions[skipRelocate], releaseBefore.decisions[skipRelocate] + 1)
        << "票据被消费:这次的标记归改派负责,A1′ 不写";

    // 一轮核实到期仍读不到:没发出去 + 没有请求结局未定 → 踢(读不到,所以不补写凭证);宿主没有 gate,推不出去。
    PlayerLifecycleSystem::SweepRelocateConfirms(rc::Clock::now() + rc::kVerifyBudget + 1s);

    EXPECT_EQ(PlayerLifecycleSystem::RelocateConfirmsPending(), 0u);
    ++expected.outcomes[RelocateIndex(rc::Outcome::kKickUnverified)];
    ++expected.push[RelocateIndex(rc::GatePushResult::kGateGone)];
    ++expected.credentialActions[RelocateIndex(rc::CredentialAction::kNone)];
    ExpectRelocateStats(RelocateStats(), expected);
    EXPECT_EQ(PlayerLifecycleSystem::ExitReleaseMarksInFlight(), 0u) << "没有读数就没有凭证补写";

    DrainRelocateConfirms();
}

TEST(RelocateConfirmEcs, OnlyUncorrelatedRepliesAreSwallowedWhileVerifyingANotSentRelocate)
{
    // 认领按关联号:条目没发出去(号为 0)时,任何带号的应答都不是它的 —— 那是更早请求(换图 / 交接)的应答,
    // 不能吞。只有旧版 scene_manager 不回显号(0)时才退回按 player_id 认领,而且认领了也只是忽略,不改条目。
    ASSERT_NO_FATAL_FAILURE(DrainRelocateConfirms());
    ASSERT_NO_FATAL_FAILURE(RegisterNotSentRelocate());
    const auto before = RelocateStats();
    const auto travelBefore = travel_handoff_stats::Read();

    // ① 带非 0 号:不被认领(落回原来的 "entity is gone" 日志),不计任何 relocate_confirm_stats。7 = ErrKafkaRoute。
    DeliverEnterSceneReply(MakeReply(kExitPlayerId, 0, 77));
    DeliverEnterSceneReply(MakeReply(kExitPlayerId, 7, 77));
    ExpectRelocateStats(RelocateStats(), before);

    // ② 号为 0(旧版 scene_manager):按 player_id 认领后忽略 —— 条目已在核实,结论由核实给。
    DeliverEnterSceneReply(MakeReply(kExitPlayerId, 0, 0));
    DeliverEnterSceneReply(MakeReply(kExitPlayerId, 7, 0));
    auto expected = before;
    expected.replyIgnored += 2;
    ExpectRelocateStats(RelocateStats(), expected); // ③ reply_verified、outcomes、push 全程不变
    EXPECT_EQ(travel_handoff_stats::Read().replyUncorrelated, travelBefore.replyUncorrelated + 2)
        << "号为 0 的应答在更前面由既有代码计 reply_uncorrelated";

    const auto entry = PlayerLifecycleSystem::PeekRelocateConfirm(kExitPlayerId);
    ASSERT_TRUE(entry.has_value()) << "应答从不直接定案:成功不结清,拒绝不踢";
    EXPECT_EQ(entry->phase, rc::Phase::kVerifying);
    EXPECT_EQ(entry->evidence, rc::Evidence::kNotSent);
    EXPECT_FALSE(entry->completionSeen) << "退路认领归属不精确,不记「完成通知已到」";
    EXPECT_EQ(entry->replyErrorCode, 0u);

    DrainRelocateConfirms();
}

TEST(RelocateConfirmEcs, TransportFailureForANotSentRelocateIsNotClaimed)
{
    // 传输失败只按号精确认领,没有 player_id 退路:条目没发出去(号为 0)时什么失败都不是它的。
    ASSERT_NO_FATAL_FAILURE(DrainRelocateConfirms());
    ASSERT_NO_FATAL_FAILURE(RegisterNotSentRelocate());
    const auto before = RelocateStats();

    DeliverEnterSceneTransportFailure(kExitPlayerId, 77, kTransportFailureReason);
    // 号为 0 的失败在分发入口就被丢弃(只能来自绕过统一出口的发送)。
    DeliverEnterSceneTransportFailure(kExitPlayerId, 0, kTransportFailureReason);

    ExpectRelocateStats(RelocateStats(), before); // transport_failed、reply_ignored 都不动
    const auto entry = PlayerLifecycleSystem::PeekRelocateConfirm(kExitPlayerId);
    ASSERT_TRUE(entry.has_value());
    EXPECT_EQ(entry->phase, rc::Phase::kVerifying);
    EXPECT_EQ(entry->evidence, rc::Evidence::kNotSent) << "证据没被换成「结果未知」";
    EXPECT_FALSE(entry->completionSeen);

    DrainRelocateConfirms();
}

TEST(RelocateConfirmEcs, ReentryOnSameSessionWaitsForTheLoadThenResolves)
{
    // scene_manager 把他放回了本节点(更早的请求、或放回正在排空的同一个场景):进场路由带着同一条会话到达,
    // 条目转入「落地等载入」,实体建出来就按 landed_here 结清,不踢。
    ASSERT_NO_FATAL_FAILURE(DrainRelocateConfirms());
    ASSERT_NO_FATAL_FAILURE(RegisterNotSentRelocate());
    const auto before = RelocateStats();
    auto &pendingEnter = PlayerLifecycleSystem::GetPendingEnterMap();

    // 1. 进场 Reconcile(PlayerEnterGameNode 守护段最前面,此时还没登记待入场条目)。
    PlayerLifecycleSystem::ReconcileRelocateOnReentry(kExitPlayerId, kSessionAtExit);
    {
        const auto entry = PlayerLifecycleSystem::PeekRelocateConfirm(kExitPlayerId);
        ASSERT_TRUE(entry.has_value());
        EXPECT_EQ(entry->phase, rc::Phase::kLanding);
        EXPECT_TRUE(entry->reentered);
        EXPECT_FALSE(entry->retryPending) << "转入落地时作废还在排队的核实重试";
    }

    // 2. 载入在途(待入场表里有他):每拍只是等。
    pendingEnter[kExitPlayerId] = PlayerEnterContext{};
    PlayerLifecycleSystem::SweepRelocateConfirms(rc::Clock::now() + 1s);
    {
        const auto entry = PlayerLifecycleSystem::PeekRelocateConfirm(kExitPlayerId);
        ASSERT_TRUE(entry.has_value());
        EXPECT_EQ(entry->phase, rc::Phase::kLanding);
    }

    // 3. 实体建出来了(会话就是票据那一条)。此刻到达的应答 —— 哪怕号为 0 —— 不得被待确认表按 player_id 吞掉:
    //    认领挂在「实体已不在」分支里,实体有效时应答照旧走普通分发(落到 kNoWaiter)。号为 0 是最强的反例。
    const auto player = MakeOnlinePlayer(kSessionAtExit);
    DeliverEnterSceneReply(MakeReply(kExitPlayerId, 0, 0));
    ExpectRelocateStats(RelocateStats(), before); // reply_ignored / reply_verified 都不动
    {
        const auto entry = PlayerLifecycleSystem::PeekRelocateConfirm(kExitPlayerId);
        ASSERT_TRUE(entry.has_value());
        EXPECT_EQ(entry->phase, rc::Phase::kLanding);
    }

    // 4. 载入结束,下一拍看到实体:结清,不踢、不推 gate。
    pendingEnter.erase(kExitPlayerId);
    PlayerLifecycleSystem::SweepRelocateConfirms(rc::Clock::now() + 2s);
    EXPECT_EQ(PlayerLifecycleSystem::RelocateConfirmsPending(), 0u);
    auto expected = before;
    ++expected.outcomes[RelocateIndex(rc::Outcome::kLandedHere)];
    ExpectRelocateStats(RelocateStats(), expected);
    EXPECT_TRUE(tlsEcs.actorRegistry.valid(player)) << "结清不碰实体";

    // 5. 清理。
    tlsEcs.Clear();
    SessionMap().clear();
    DrainRelocateConfirms();
}

TEST(RelocateConfirmEcs, AbandonedLandingIsVerifiedThenKicked)
{
    // 进场路由到过本节点,载入却被放弃(继承标记核对不过 / 载入失败 / 会话在载入中取消):那几条出口只回 tip、不踢线。
    // 待确认表看到「路由到过、载入已不在途、实体没建出来」→ 核实 → 读不到而本节点替他发的请求都没写过落点 → 踢。
    ASSERT_NO_FATAL_FAILURE(DrainRelocateConfirms());
    ASSERT_NO_FATAL_FAILURE(RegisterNotSentRelocate());
    PlayerLifecycleSystem::ReconcileRelocateOnReentry(kExitPlayerId, kSessionAtExit);
    const auto before = RelocateStats();

    // 待入场表里没有他 = 载入已被放弃。
    const auto t1 = rc::Clock::now() + 1s;
    PlayerLifecycleSystem::SweepRelocateConfirms(t1);
    {
        const auto entry = PlayerLifecycleSystem::PeekRelocateConfirm(kExitPlayerId);
        ASSERT_TRUE(entry.has_value());
        EXPECT_EQ(entry->phase, rc::Phase::kVerifying);
        EXPECT_EQ(entry->evidence, rc::Evidence::kLandingAbandoned);
        EXPECT_EQ(entry->expectation, rc::Expectation::kAtThisNode) << "落地核实不比场景:仍指向本节点就算没变";
        EXPECT_TRUE(entry->deadline == t1 + rc::kVerifyBudget) << "这一轮核实从注入的时刻起算";
    }
    auto expected = before;
    ++expected.verifyDeferred; // 宿主没有 Redis
    ExpectRelocateStats(RelocateStats(), expected);

    PlayerLifecycleSystem::SweepRelocateConfirms(t1 + rc::kVerifyBudget + 1s);
    EXPECT_EQ(PlayerLifecycleSystem::RelocateConfirmsPending(), 0u);
    ++expected.outcomes[RelocateIndex(rc::Outcome::kKickUnverified)];
    ++expected.push[RelocateIndex(rc::GatePushResult::kGateGone)];
    ++expected.credentialActions[RelocateIndex(rc::CredentialAction::kNone)];
    ExpectRelocateStats(RelocateStats(), expected);

    DrainRelocateConfirms();
}

TEST(RelocateConfirmEcs, KickIsWithheldWhenTheEntityIsBackOnThisNode)
{
    // 踢线前的本地复核:走到「该踢了」的那一刻,本节点上却有他的有效实体(载入卡过落地预算才建出来、或又一条
    // 路由把他带了回来)—— 踢下去打掉的是一条正在本节点上的合法会话。不踢、不推 gate、不计凭证判定。
    ASSERT_NO_FATAL_FAILURE(DrainRelocateConfirms());
    ASSERT_NO_FATAL_FAILURE(RegisterNotSentRelocate());
    PlayerLifecycleSystem::ReconcileRelocateOnReentry(kExitPlayerId, kSessionAtExit);
    const auto t1 = rc::Clock::now() + 1s;
    PlayerLifecycleSystem::SweepRelocateConfirms(t1);
    {
        const auto entry = PlayerLifecycleSystem::PeekRelocateConfirm(kExitPlayerId);
        ASSERT_TRUE(entry.has_value());
        ASSERT_EQ(entry->phase, rc::Phase::kVerifying);
        ASSERT_EQ(entry->evidence, rc::Evidence::kLandingAbandoned);
    }
    const auto before = RelocateStats();

    // 手工建出实体(会话就是票据那一条),不经 Reconcile:条目仍在核实阶段。
    const auto player = MakeOnlinePlayer(kSessionAtExit);

    PlayerLifecycleSystem::SweepRelocateConfirms(t1 + rc::kVerifyBudget + 1s);

    EXPECT_EQ(PlayerLifecycleSystem::RelocateConfirmsPending(), 0u);
    auto expected = before;
    ++expected.outcomes[RelocateIndex(rc::Outcome::kLandedHere)];
    ExpectRelocateStats(RelocateStats(), expected); // kick_unverified、push、credential_* 都不动
    EXPECT_TRUE(tlsEcs.actorRegistry.valid(player));

    tlsEcs.Clear();
    SessionMap().clear();
    DrainRelocateConfirms();
}

TEST(RelocateConfirmEcs, ReentryOnAnotherSessionSupersedesWithoutKick)
{
    // 进场带来的是另一条会话:玩家已经重登,票据里的旧会话已死。按 superseded 结清,不踢新会话。
    ASSERT_NO_FATAL_FAILURE(DrainRelocateConfirms());
    ASSERT_NO_FATAL_FAILURE(RegisterNotSentRelocate());
    const auto before = RelocateStats();

    PlayerLifecycleSystem::ReconcileRelocateOnReentry(kExitPlayerId, kNewerSession);

    EXPECT_EQ(PlayerLifecycleSystem::RelocateConfirmsPending(), 0u);
    auto expected = before;
    ++expected.outcomes[RelocateIndex(rc::Outcome::kSuperseded)];
    ExpectRelocateStats(RelocateStats(), expected); // push 不动

    DrainRelocateConfirms();
}

TEST(RelocateConfirmEcs, ClientDisconnectDuringDrainVoidsTheTicket)
{
    // 排空发了票、退出还没收敛时客户端断线了:会话已死,给它改派只会让 location 停在一个从未载入该玩家的节点上。
    // 票据作废、不登记、不发改派;A1′ 按第一次退出原因(单场景排空)接手写断线释放标记。
    ASSERT_NO_FATAL_FAILURE(DrainRelocateConfirms());
    const ScopedConfirmedNodeIdentity identityConfirmed; // 下面有 ASSERT:用守卫保证探针一定被复位
    const auto made = MakeRelocateExitingPlayer();
    const auto before = RelocateStats();
    const auto releaseBefore = exit_release_stats::Read();

    // 1. 发票:已在退出中,只合并原因;实体与票据都留着。
    EXPECT_EQ(PlayerLifecycleSystem::BeginSceneDrain(made.scene), 1u);
    ASSERT_TRUE(tlsEcs.actorRegistry.valid(made.player));
    // 2. 走真实的合并路径:客户端断线粘性置位,第一次的原因不变。
    PlayerLifecycleSystem::HandleExitGameNode(made.player, ExitCause::kClientDisconnect);
    ASSERT_TRUE(tlsEcs.actorRegistry.valid(made.player));
    {
        const auto &intent = tlsEcs.actorRegistry.get<PlayerExitIntentComp>(made.player);
        EXPECT_TRUE(intent.clientDisconnected);
        EXPECT_EQ(intent.cause, ExitCause::kSceneDrain);
    }
    // 3. 退出存盘落地、收敛收尾。
    PlayerAllData landed;
    ASSERT_TRUE(MarshalAsSaved(made.player, landed));
    PlayerLifecycleSystem::HandlePlayerAsyncSaved(kExitPlayerId, landed);

    const auto releaseAfter = exit_release_stats::Read();
    // 需要「身份确认」的那一步(A1′ 的判定)已经跑完,这里就复位,让后面的收尾在默认的「未确认」下跑;
    // 守卫的析构会再复位一次(ASSERT 提前返回时只有它),重复无害。
    PlayerLifecycleSystem::SetNodeIdentityProbe({});
    EXPECT_FALSE(tlsEcs.actorRegistry.valid(made.player));
    EXPECT_EQ(PlayerLifecycleSystem::RelocateConfirmsPending(), 0u);
    auto expected = before;
    ++expected.ticketDecisions[RelocateIndex(rc::TicketDecision::kVoidClientGone)];
    ExpectRelocateStats(RelocateStats(), expected); // dispatch 不动
    const auto skipRelocate = static_cast<std::size_t>(erm::ExitReleaseDecision::kSkipRelocate);
    const auto attempted = static_cast<std::size_t>(erm::ExitReleaseDecision::kWrite);
    EXPECT_EQ(releaseAfter.decisions[skipRelocate], releaseBefore.decisions[skipRelocate]) << "票据没被消费";
    EXPECT_EQ(releaseAfter.decisions[attempted], releaseBefore.decisions[attempted] + 1) << "A1′ 接手";
    EXPECT_EQ(releaseAfter.failed, releaseBefore.failed + 1) << "宿主没有 Redis:判定为写、写不成";

    DrainRelocateConfirms();
}

TEST(RelocateConfirmEcs, ReentryCancelsAPendingTicket)
{
    // 票据还没派发,进场路由就把他带回了本节点(这次进场要么取消退出、要么废黜实体后重载):票据作废。
    // 不作废的话,它会一直留到下一次、会话已换的退出里被误消费。
    ASSERT_NO_FATAL_FAILURE(DrainRelocateConfirms());
    const auto made = MakeRelocateExitingPlayer();
    const auto before = RelocateStats();

    EXPECT_EQ(PlayerLifecycleSystem::BeginSceneDrain(made.scene), 1u);
    ASSERT_TRUE(tlsEcs.actorRegistry.valid(made.player));

    PlayerLifecycleSystem::ReconcileRelocateOnReentry(kExitPlayerId, kSessionAtExit);
    auto expected = before;
    ++expected.cancelledOnReentry;
    ExpectRelocateStats(RelocateStats(), expected);

    // 这里不模拟「重连取消退出」,直接让那次退出收敛:已经没有票据可消费,不发改派、不登记。
    PlayerAllData landed;
    ASSERT_TRUE(MarshalAsSaved(made.player, landed));
    PlayerLifecycleSystem::HandlePlayerAsyncSaved(kExitPlayerId, landed);

    EXPECT_FALSE(tlsEcs.actorRegistry.valid(made.player));
    EXPECT_EQ(PlayerLifecycleSystem::RelocateConfirmsPending(), 0u);
    ExpectRelocateStats(RelocateStats(), expected); // ticketDecisions 各项都不动

    DrainRelocateConfirms();
}

TEST(RelocateConfirmEcs, DeposedEntityDropsItsTicketWithoutRelocating)
{
    // 票据的第二个删除点:实体带着没派发的票据被按「已废黜」销毁(这里是进场时发现中间有过别的持有者)。
    // 不发改派、不登记、不踢,只留计数 —— 这条路不经 DispatchEmergencyRelocate。
    ASSERT_NO_FATAL_FAILURE(DrainRelocateConfirms());
    const auto made = MakeRelocateExitingPlayer(); // 缓存 owner_epoch 5
    const auto before = RelocateStats();
    EXPECT_EQ(PlayerLifecycleSystem::BeginSceneDrain(made.scene), 1u);
    ASSERT_TRUE(tlsEcs.actorRegistry.valid(made.player));

    EXPECT_TRUE(PlayerLifecycleSystem::DiscardDeposedEntityOnReentry(made.player, 7)) << "epoch 跳了 2:中间有别的持有者";

    EXPECT_FALSE(tlsEcs.actorRegistry.valid(made.player));
    EXPECT_EQ(PlayerLifecycleSystem::RelocateConfirmsPending(), 0u);
    auto expected = before;
    ++expected.ticketsDroppedDeposed;
    ExpectRelocateStats(RelocateStats(), expected); // ticketDecisions、push 都不动

    // 票据确实已删:再来一次进场 Reconcile 没有票据可作废。
    PlayerLifecycleSystem::ReconcileRelocateOnReentry(kExitPlayerId, kSessionAtExit);
    ExpectRelocateStats(RelocateStats(), expected);

    DrainRelocateConfirms();
}

TEST(RelocateConfirmEcs, EarlierHandoffEnterSceneIsRecordedOnTheEntry)
{
    // 退出优先作废过一次已写标记的交接:那条交接 EnterScene 可能还在 scene_manager 排队,而且可以凭改派刚写的同代标记
    // 过门。登记时把它记在条目上 —— 此后 settle 之前不读、不提前踢(读到的可能是那条请求「铸造 → 回滚」窗口的中间态)。
    ASSERT_NO_FATAL_FAILURE(DrainRelocateConfirms());
    const auto made = MakeRelocateExitingPlayer(/*travelHandoffMarkIssued=*/true);
    const auto before = RelocateStats();

    EXPECT_EQ(PlayerLifecycleSystem::BeginSceneDrain(made.scene), 1u);
    PlayerAllData landed;
    ASSERT_TRUE(MarshalAsSaved(made.player, landed));
    PlayerLifecycleSystem::HandlePlayerAsyncSaved(kExitPlayerId, landed);

    EXPECT_FALSE(tlsEcs.actorRegistry.valid(made.player));
    const auto entry = PlayerLifecycleSystem::PeekRelocateConfirm(kExitPlayerId);
    ASSERT_TRUE(entry.has_value());
    EXPECT_TRUE(entry->earlierEnterSceneMayReply);
    EXPECT_TRUE(rc::RequestOutcomeUnsettled(*entry));
    EXPECT_EQ(entry->phase, rc::Phase::kVerifying);
    EXPECT_EQ(entry->evidence, rc::Evidence::kNotSent) << "宿主没有 scene_manager";
    // settle 窗口从 scene_manager 的调用 deadline 派生;宿主里没有 Apply 过配置,deadline 是内置默认 10000ms → 派生 15s,
    // 低于下限,取 kSmSettleWindow(19s)。
    const auto budgets = rc::BudgetsFor(grpc_call_deadline::Get(eNodeType::SceneManagerNodeService));
    EXPECT_TRUE(budgets.settleWindow == rc::kSmSettleWindow);
    EXPECT_TRUE(entry->settleAt - entry->createdAt == budgets.settleWindow) << "没发出去:settle 仍从登记时刻起算";
    EXPECT_TRUE(entry->nextVerifyAt == entry->settleAt) << "首次核实排到 settleAt";
    EXPECT_TRUE(entry->deadline == entry->settleAt + rc::kVerifyBudget) << "settle 之后还有一整轮核实";
    EXPECT_FALSE(entry->retryPending) << "不是「没读到等重试」:还没读过,是在等 settle";

    auto expected = before;
    ++expected.ticketDecisions[RelocateIndex(rc::TicketDecision::kDispatch)];
    ++expected.notSent;
    ++expected.settleWaits; // 没有发核实:verify_deferred 不动
    ExpectRelocateStats(RelocateStats(), expected);

    EXPECT_FALSE(rc::MayKickBeforeSettle(rc::Evidence::kNotSent, rc::RequestOutcomeUnsettled(*entry)));
    // 原来这一拍按「Redis 重连」扫,验证重连也不绕过 settle;重连补发已删(R14),这里验证 settle 之前的定时一拍。
    PlayerLifecycleSystem::SweepRelocateConfirms(rc::Clock::now() + 1s);
    EXPECT_EQ(PlayerLifecycleSystem::RelocateConfirmsPending(), 1u) << "settle 之前一拍什么都不做";
    ExpectRelocateStats(RelocateStats(), expected);

    DrainRelocateConfirms();
}

TEST(RelocateConfirmEcs, InFlightSceneChangeIsRecordedAsAnEarlierRequest)
{
    // 「更早请求」的第二个来源:退出时实体上还挂着一条在途的普通换图。它发出不满一个 settle 窗口时,scene_manager
    // 可能还会处理它(而且可以凭改派刚写的同代标记过门),登记时要记在条目上;超过一个 settle 窗口的不算。
    // 这条用例钉的是 FinishExitAfterPersist 里传给 SceneChangeReplyMayArrive 的实参接线(现在时刻 / 发出时刻 / 窗口,
    // 都是毫秒):写反或单位取错,纯函数用例发现不了。三段都读真实墙钟,余量是秒级(19s 窗口对 0s / 20s / 5s,
    // 窗口 = kSmSettleWindow:宿主没 Apply 配置,派生值低于下限):
    // ① ② 抓得住实参写反、窗口偏大(例如取成纳秒);③ 的 5s 落在 19s 之内、19ms 之外,抓得住窗口按秒传成 19。
    ASSERT_NO_FATAL_FAILURE(DrainRelocateConfirms());

    // ① 刚发出的换图(AttachSceneChange 把发出时刻记成现在):在窗口内 → 记为「更早请求可能被放行」,首次核实排到 settle。
    {
        PlayerStoreDirectFixture store;
        const auto player = MakeOnlinePlayer(kSessionAtExit);
        tlsEcs.actorRegistry.emplace<PlayerOwnerEpochComp>(player).epoch = 5;
        AttachSceneChange(player, 777, /*playerRequested=*/true, 9);
        const auto scene = PlaceInScene(player, kRelocateSourceScene);
        ASSERT_TRUE(MarkPersisted(player));
        ASSERT_TRUE(SeedCurrentPlayerStore(player));
        const auto before = RelocateStats();

        ASSERT_EQ(PlayerLifecycleSystem::BeginSceneDrain(scene), 1u);
        ASSERT_NO_FATAL_FAILURE(CommitPendingExit(store, player));
        ASSERT_FALSE(tlsEcs.actorRegistry.valid(player));
        const auto entry = PlayerLifecycleSystem::PeekRelocateConfirm(kExitPlayerId);
        ASSERT_TRUE(entry.has_value());
        EXPECT_TRUE(entry->earlierEnterSceneMayReply);
        EXPECT_TRUE(entry->nextVerifyAt == entry->settleAt) << "首次核实排到 settleAt";
        auto expected = before;
        ++expected.ticketDecisions[RelocateIndex(rc::TicketDecision::kDispatch)];
        ++expected.notSent;
        ++expected.settleWaits; // 没有发核实:verify_deferred 不动
        ExpectRelocateStats(RelocateStats(), expected);
    }
    ASSERT_NO_FATAL_FAILURE(DrainRelocateConfirms());

    // ② 对照:同一条换图发出已有 20s(超过 19s 的 settle 窗口)→ 不算,核实立即发(宿主没有 Redis,记推迟)。
    {
        PlayerStoreDirectFixture store;
        const auto player = MakeOnlinePlayer(kSessionAtExit);
        tlsEcs.actorRegistry.emplace<PlayerOwnerEpochComp>(player).epoch = 5;
        AttachSceneChange(player, 777, /*playerRequested=*/true, 9);
        tlsEcs.actorRegistry.get<PlayerSceneChangeInFlightComp>(player).sentAtMs = TimeSystem::NowMillisecondsUTC() - 20000;
        const auto scene = PlaceInScene(player, kRelocateSourceScene);
        ASSERT_TRUE(MarkPersisted(player));
        ASSERT_TRUE(SeedCurrentPlayerStore(player));
        const auto before = RelocateStats();

        ASSERT_EQ(PlayerLifecycleSystem::BeginSceneDrain(scene), 1u);
        ASSERT_NO_FATAL_FAILURE(CommitPendingExit(store, player));
        ASSERT_FALSE(tlsEcs.actorRegistry.valid(player));
        const auto entry = PlayerLifecycleSystem::PeekRelocateConfirm(kExitPlayerId);
        ASSERT_TRUE(entry.has_value());
        EXPECT_FALSE(entry->earlierEnterSceneMayReply);
        EXPECT_TRUE(entry->retryPending) << "核实读发不出去,等 1s 节拍重试";
        auto expected = before;
        ++expected.ticketDecisions[RelocateIndex(rc::TicketDecision::kDispatch)];
        ++expected.notSent;
        ++expected.verifyDeferred;
        ExpectRelocateStats(RelocateStats(), expected);
    }
    ASSERT_NO_FATAL_FAILURE(DrainRelocateConfirms());

    // ③ 发出已有 5s:仍在 19s 的窗口内 → 算。窗口若被按秒传进去(19 而不是 19000),5000ms 就会被判成「已过窗口」。
    {
        PlayerStoreDirectFixture store;
        const auto player = MakeOnlinePlayer(kSessionAtExit);
        tlsEcs.actorRegistry.emplace<PlayerOwnerEpochComp>(player).epoch = 5;
        AttachSceneChange(player, 777, /*playerRequested=*/true, 9);
        tlsEcs.actorRegistry.get<PlayerSceneChangeInFlightComp>(player).sentAtMs = TimeSystem::NowMillisecondsUTC() - 5000;
        const auto scene = PlaceInScene(player, kRelocateSourceScene);
        ASSERT_TRUE(MarkPersisted(player));
        ASSERT_TRUE(SeedCurrentPlayerStore(player));
        const auto before = RelocateStats();

        ASSERT_EQ(PlayerLifecycleSystem::BeginSceneDrain(scene), 1u);
        ASSERT_NO_FATAL_FAILURE(CommitPendingExit(store, player));
        ASSERT_FALSE(tlsEcs.actorRegistry.valid(player));
        const auto entry = PlayerLifecycleSystem::PeekRelocateConfirm(kExitPlayerId);
        ASSERT_TRUE(entry.has_value());
        EXPECT_TRUE(entry->earlierEnterSceneMayReply);
        auto expected = before;
        ++expected.ticketDecisions[RelocateIndex(rc::TicketDecision::kDispatch)];
        ++expected.notSent;
        ++expected.settleWaits;
        ExpectRelocateStats(RelocateStats(), expected);
    }

    DrainRelocateConfirms();
}

TEST(RelocateConfirmEcs, ReplacedSessionVoidsTheTicket)
{
    // 排空发了票、退出还没收敛时,实体上的会话快照已经换成另一条:票据里抄的旧会话不是他当前的会话了,给旧会话
    // 改派没有意义。票据作废、不登记、不发改派。钉的是 DispatchEmergencyRelocate 里「当前会话有效」与「当前会话就是
    // 票据那一条」两个实参的接线(此前粘合层只走过 dispatch 与 void_client_gone 两个取值)。
    ASSERT_NO_FATAL_FAILURE(DrainRelocateConfirms());
    const auto made = MakeRelocateExitingPlayer();
    const auto before = RelocateStats();

    EXPECT_EQ(PlayerLifecycleSystem::BeginSceneDrain(made.scene), 1u);
    ASSERT_TRUE(tlsEcs.actorRegistry.valid(made.player));
    // 只改实体上的会话快照、不写 SessionMap:退出分支的「被取代」判定要求新会话已映射到本玩家,这里不成立,
    // 退出照常收敛;走到票据判定时就是「当前会话有效,但不是票据那一条」。
    tlsEcs.actorRegistry.get<PlayerSessionSnapshotComp>(made.player).set_gate_session_id(kNewerSession);

    PlayerAllData landed;
    ASSERT_TRUE(MarshalAsSaved(made.player, landed));
    PlayerLifecycleSystem::HandlePlayerAsyncSaved(kExitPlayerId, landed);

    EXPECT_FALSE(tlsEcs.actorRegistry.valid(made.player));
    EXPECT_EQ(PlayerLifecycleSystem::RelocateConfirmsPending(), 0u);
    auto expected = before;
    ++expected.ticketDecisions[RelocateIndex(rc::TicketDecision::kVoidSessionReplaced)];
    ExpectRelocateStats(RelocateStats(), expected); // dispatch、not_sent 都不动

    SessionMap().clear(); // 旧会话的映射没有随「已换过的快照」摘掉,别留给下一条
    DrainRelocateConfirms();
}

TEST(RelocateConfirmEcs, NextRelocateSupersedesALandingEntryWithoutKick)
{
    // 同一玩家上一次改派的条目还在等载入(他刚被路由带回本节点、1s 节拍还没来得及结清)就又被排空:旧条目按
    // superseded 结清(不踢:玩家本人就在本节点上,正要被再次改派),新条目照常登记。上一条没有结局未定的请求
    // (它根本没发出去),所以不往新条目上带「更早请求」。
    ASSERT_NO_FATAL_FAILURE(DrainRelocateConfirms());
    ASSERT_NO_FATAL_FAILURE(RegisterNotSentRelocate());
    PlayerLifecycleSystem::ReconcileRelocateOnReentry(kExitPlayerId, kSessionAtExit);
    const auto first = PlayerLifecycleSystem::PeekRelocateConfirm(kExitPlayerId);
    ASSERT_TRUE(first.has_value());
    ASSERT_EQ(first->phase, rc::Phase::kLanding);
    ASSERT_FALSE(rc::RequestOutcomeUnsettled(*first));
    const auto before = RelocateStats();

    ASSERT_NO_FATAL_FAILURE(RegisterNotSentRelocate()); // 第二次排空;它内部断言待确认表里仍只有一条

    const auto second = PlayerLifecycleSystem::PeekRelocateConfirm(kExitPlayerId);
    ASSERT_TRUE(second.has_value());
    EXPECT_NE(second->seq, first->seq) << "是新登记的一条";
    EXPECT_EQ(second->phase, rc::Phase::kVerifying);
    EXPECT_EQ(second->evidence, rc::Evidence::kNotSent);
    EXPECT_FALSE(second->reentered);
    EXPECT_FALSE(second->earlierEnterSceneMayReply);
    auto expected = before;
    ++expected.ticketDecisions[RelocateIndex(rc::TicketDecision::kDispatch)];
    ++expected.notSent;
    ++expected.verifyDeferred;
    ++expected.outcomes[RelocateIndex(rc::Outcome::kSuperseded)];
    ExpectRelocateStats(RelocateStats(), expected); // 不踢:kick_*、push 都不动

    DrainRelocateConfirms();
}

TEST(RelocateConfirmEcs, UnsettledPreviousRelocateIsCarriedIntoTheNextOne)
{
    // 「更早请求」的第三个来源:同一玩家上一次改派的条目还没收口、它名下还有结局未定的请求、又没过它的 settle ——
    // 那条请求仍可能被 scene_manager 处理,而且可以凭这次改派刚写的同代标记过门。新条目要把它记下来:
    // 被瞬时拒绝时不立即踢,首次核实排到 settle。
    // 宿主里发不出 EnterScene,造不出「上一条自己的请求在途」;这里用「上一条登记时就带着更早请求」来走同一行判据
    // (RequestOutcomeUnsettled(上一条) 且还没过它的 settleAt)。两次登记之间只隔毫秒,settle 窗口是 19s。
    ASSERT_NO_FATAL_FAILURE(DrainRelocateConfirms());

    // 第一次改派:退出优先作废过一次已写标记的交接 → 条目带「更早请求可能被放行」。
    const auto made = MakeRelocateExitingPlayer(/*travelHandoffMarkIssued=*/true);
    EXPECT_EQ(PlayerLifecycleSystem::BeginSceneDrain(made.scene), 1u);
    PlayerAllData landed;
    ASSERT_TRUE(MarshalAsSaved(made.player, landed));
    PlayerLifecycleSystem::HandlePlayerAsyncSaved(kExitPlayerId, landed);
    ASSERT_FALSE(tlsEcs.actorRegistry.valid(made.player));
    // 同一条会话被路由带回本节点:条目转入等载入,还没被 1s 节拍结清。
    PlayerLifecycleSystem::ReconcileRelocateOnReentry(kExitPlayerId, kSessionAtExit);
    const auto first = PlayerLifecycleSystem::PeekRelocateConfirm(kExitPlayerId);
    ASSERT_TRUE(first.has_value());
    ASSERT_EQ(first->phase, rc::Phase::kLanding);
    ASSERT_TRUE(rc::RequestOutcomeUnsettled(*first));
    const auto before = RelocateStats();

    // 第二次排空:这一次退出本身没有任何更早的请求(没有交接、没有在途换图)。
    ASSERT_NO_FATAL_FAILURE(RegisterNotSentRelocate());

    const auto second = PlayerLifecycleSystem::PeekRelocateConfirm(kExitPlayerId);
    ASSERT_TRUE(second.has_value());
    EXPECT_NE(second->seq, first->seq);
    EXPECT_TRUE(second->earlierEnterSceneMayReply) << "上一条名下结局未定的请求带进了新条目";
    EXPECT_EQ(second->phase, rc::Phase::kVerifying);
    EXPECT_EQ(second->evidence, rc::Evidence::kNotSent);
    EXPECT_TRUE(second->nextVerifyAt == second->settleAt) << "首次核实排到 settleAt,不立即读";
    EXPECT_FALSE(second->retryPending);
    auto expected = before;
    ++expected.ticketDecisions[RelocateIndex(rc::TicketDecision::kDispatch)];
    ++expected.notSent;
    ++expected.settleWaits; // 没有发核实:verify_deferred 不动
    ++expected.outcomes[RelocateIndex(rc::Outcome::kSuperseded)];
    ExpectRelocateStats(RelocateStats(), expected);

    DrainRelocateConfirms();
}

// 15. BagEquipInstanceData —— 装备实例数据(ItemEntry.equip,docs/design/equipment-attributes.md §3.1)
// 随存盘的 PlayerAllData 过一跳不丢。目标节点是从共享 Redis 里的 PlayerAllData 载入玩家的,所以这里
// 走的是「marshal 成 PlayerAllData → 整条序列化 / 解析 → 从记录里的 bag_component 还原」。
//
// 还原这一步用 bag_marshal::Unmarshal 而不是 PlayerAllDataMessageFieldsUnmarshal:本测试宿主不加载
// 任何配置表,整条 unmarshal 会连带跑属性 / 宝宝的载入初始化,那不是这条用例要钉的东西
// (整条入口的往返在 bag_test 的 PlayerFeaturePersistenceTest 里,那边加载了表)。
// 配置号沿用本文件上方的 3001 —— 表里查不到,装备栏按「还原宽容」退回快照里的槽位。
// ============================================================================
TEST(CrossZoneBagMarshal, EquipInstanceDataSurvivesThePlayerAllDataHop)
{
    tlsEcs.actorRegistry.clear();

    constexpr Guid kWornGuid = 9300001;
    constexpr Guid kSpareGuid = 9300002;
    constexpr Guid kPotionGuid = 9300003;

    const auto source = tlsEcs.actorRegistry.create();
    CreatePersistedPlayerComps(source);
    {
        auto& bags = tlsEcs.actorRegistry.get<PlayerBagsComp>(source);

        // 穿在身上的一件:两条属性,四个字段各取不同的值。
        ItemComp worn;
        worn.set_item_id(kWornGuid);
        worn.set_config_id(3001);
        worn.set_size(1);
        auto* blue = worn.mutable_equip()->add_affixes();
        blue->set_attr_id(8);
        blue->set_tier(1);
        blue->set_value(77);
        blue->set_seq(0);
        auto* pink = worn.mutable_equip()->add_affixes();
        pink->set_attr_id(16);
        pink->set_tier(2);
        pink->set_value(6);
        pink->set_seq(1);
        // 二期(强化 + 镶嵌):强化等级与两颗宝石。孔位号故意不等于下标 —— 位置是字段,不是 repeated 的顺序。
        worn.mutable_equip()->set_enhance_level(7);
        auto* gemInSocket1 = worn.mutable_equip()->add_gems();
        gemInSocket1->set_socket(1);
        gemInSocket1->set_gem_config_id(2101);
        auto* gemInSocket0 = worn.mutable_equip()->add_gems();
        gemInSocket0->set_socket(0);
        gemInSocket0->set_gem_config_id(2302);
        bags.bags[kEquipment].RestoreItems({{worn, 5}});

        // 背包里的一件:已初始化但一条都没掷出,只有 presence。
        ItemComp spare;
        spare.set_item_id(kSpareGuid);
        spare.set_config_id(3002);
        spare.set_size(1);
        spare.mutable_equip();
        bags.bags[kInventory].RestoreItems({{spare, 2}});

        // 普通物品:没有 equip 段。
        ItemComp potion;
        potion.set_item_id(kPotionGuid);
        potion.set_config_id(1001);
        potion.set_size(7);
        bags.bags[kInventory].RestoreItems({{potion, 3}});
    }

    PlayerAllData saved;
    ASSERT_TRUE(PlayerAllDataMessageFieldsMarshal(source, saved));
    std::string bytes;
    ASSERT_TRUE(saved.SerializeToString(&bytes));
    PlayerAllData landed;
    ASSERT_TRUE(landed.ParseFromString(bytes));

    // 数据库记录与顶层兼容镜像是两份拷贝,哪一份丢了 equip 都会在某条读路径上重掷。
    const auto expectCopyCarriesEquip = [&](const BagAllData& copy, const char* which) {
        ASSERT_EQ(copy.items_size(), 3) << which;
        int withEquip = 0;
        for (const auto& entry : copy.items())
        {
            if (entry.instance().item_id() == kWornGuid)
            {
                ASSERT_TRUE(entry.instance().has_equip()) << which;
                ASSERT_EQ(entry.instance().equip().affixes_size(), 2) << which;
                EXPECT_EQ(entry.instance().equip().affixes(0).attr_id(), 8u) << which;
                EXPECT_EQ(entry.instance().equip().affixes(0).tier(), 1u) << which;
                EXPECT_EQ(entry.instance().equip().affixes(0).value(), 77u) << which;
                EXPECT_EQ(entry.instance().equip().affixes(0).seq(), 0u) << which;
                EXPECT_EQ(entry.instance().equip().affixes(1).attr_id(), 16u) << which;
                EXPECT_EQ(entry.instance().equip().affixes(1).tier(), 2u) << which;
                EXPECT_EQ(entry.instance().equip().affixes(1).value(), 6u) << which;
                EXPECT_EQ(entry.instance().equip().affixes(1).seq(), 1u) << which;
                EXPECT_EQ(entry.instance().equip().enhance_level(), 7u) << which;
                ASSERT_EQ(entry.instance().equip().gems_size(), 2) << which;
                EXPECT_EQ(entry.instance().equip().gems(0).socket(), 1u) << which;
                EXPECT_EQ(entry.instance().equip().gems(0).gem_config_id(), 2101u) << which;
                EXPECT_EQ(entry.instance().equip().gems(1).socket(), 0u) << which;
                EXPECT_EQ(entry.instance().equip().gems(1).gem_config_id(), 2302u) << which;
            }
            else if (entry.instance().item_id() == kSpareGuid)
            {
                EXPECT_TRUE(entry.instance().has_equip()) << which << ": zero rows is still 'already rolled'";
                EXPECT_EQ(entry.instance().equip().affixes_size(), 0) << which;
                EXPECT_EQ(entry.instance().equip().enhance_level(), 0u) << which;
                EXPECT_EQ(entry.instance().equip().gems_size(), 0) << which;
            }
            else
            {
                EXPECT_FALSE(entry.instance().has_equip()) << which << ": a plain item must not grow an equip section";
            }
            withEquip += entry.instance().has_equip() ? 1 : 0;
        }
        EXPECT_EQ(withEquip, 2) << which;
    };
    ASSERT_TRUE(landed.player_database_data().has_bag_component());
    ASSERT_NO_FATAL_FAILURE(
        expectCopyCarriesEquip(landed.player_database_data().bag_component(), "player_database.bag_component"));

    const auto dest = tlsEcs.actorRegistry.create();
    bag_marshal::Unmarshal(dest, landed.player_database_data().bag_component());
    auto* bags = tlsEcs.actorRegistry.try_get<PlayerBagsComp>(dest);
    ASSERT_NE(bags, nullptr);

    const ItemComp* worn = bags->bags[kEquipment].GetItemCompByGuid(kWornGuid);
    const ItemComp* spare = bags->bags[kInventory].GetItemCompByGuid(kSpareGuid);
    const ItemComp* potion = bags->bags[kInventory].GetItemCompByGuid(kPotionGuid);
    ASSERT_NE(worn, nullptr);
    ASSERT_NE(spare, nullptr);
    ASSERT_NE(potion, nullptr);

    ASSERT_TRUE(worn->has_equip());
    ASSERT_EQ(worn->equip().affixes_size(), 2);
    EXPECT_EQ(worn->equip().affixes(0).attr_id(), 8u);
    EXPECT_EQ(worn->equip().affixes(0).tier(), 1u);
    EXPECT_EQ(worn->equip().affixes(0).value(), 77u);
    EXPECT_EQ(worn->equip().affixes(0).seq(), 0u);
    EXPECT_EQ(worn->equip().affixes(1).attr_id(), 16u);
    EXPECT_EQ(worn->equip().affixes(1).tier(), 2u);
    EXPECT_EQ(worn->equip().affixes(1).value(), 6u);
    EXPECT_EQ(worn->equip().affixes(1).seq(), 1u);
    EXPECT_EQ(worn->equip().enhance_level(), 7u) << "enhance level must survive the hop";
    ASSERT_EQ(worn->equip().gems_size(), 2) << "inlaid gems must survive the hop";
    EXPECT_EQ(worn->equip().gems(0).socket(), 1u);
    EXPECT_EQ(worn->equip().gems(0).gem_config_id(), 2101u);
    EXPECT_EQ(worn->equip().gems(1).socket(), 0u);
    EXPECT_EQ(worn->equip().gems(1).gem_config_id(), 2302u);
    EXPECT_EQ(bags->bags[kEquipment].GetItemPosByGuid(kWornGuid), 5u) << "worn gear keeps its slot";

    EXPECT_TRUE(spare->has_equip());
    EXPECT_EQ(spare->equip().affixes_size(), 0);
    EXPECT_FALSE(potion->has_equip());
    EXPECT_EQ(potion->size(), 7u);

    for (const auto& bag : bags->bags)
    {
        EXPECT_TRUE(bag.IsLayerConsistent());
    }
}

// ============================================================================
// 16. EnterFence —— 入场会话栅栏:登录代次(docs/design/scene-enter-session-fence.md §5、§10)。
//     EnterFence.*    enter_fence.h 的纯判定:Decide 判定表逐格、DecideAll 的合并规则、名表与放行集合。
//     EnterFenceEcs.* 无 Redis 宿主里直接驱动 PlayerLifecycleSystem::HandleEnterGameNode(AsyncLoad 留在节点层,
//                     这里不发):陈旧的跨会话入场在实体 / 待入场 / 改派待确认条目三条路径上都被拒、且不碰任何状态;
//                     同一会话合并;SessionMap 只擦属于自己的映射;EnterScene 的绑定时复核。
//     缺陷复现形状(§1):同一角色两台设备落在同一个 scene 节点,同节点顶号两次路由的 owner_epoch 相同(都取 5),
//     先登录那一方(A)的入场晚于顶号方(B)到达。修复前 A 的入场会擦掉 B 的会话、把会话绑回 sA。
// ============================================================================
#include "services/scene/player/system/enter_fence.h"
#include "proto/common/component/player_login_comp.pb.h" // PlayerEnterGameStateComp、LOGIN_*

// 让 gtest 在断言失败时打出结论名,而不是「1-byte object <04>」。只影响失败输出。
namespace enter_fence
{
inline void PrintTo(Verdict value, std::ostream *os) { *os << VerdictName(value); }
} // namespace enter_fence

namespace
{
namespace ef = enter_fence;

constexpr SessionId kFenceSessionOld = 262144; // 更早的一次登录(A 的入场从没被处理过,本节点上留着的是它)
constexpr SessionId kFenceSessionA = 262145;   // 先登录、已被踢的设备
constexpr SessionId kFenceSessionB = 262146;   // 顶号的设备
// login 铸的代次带毫秒时间下限(设计 §3.2),取一个毫秒时间戳量级的值;只比大小。
constexpr uint64_t kGenOld = 1760400000000;
constexpr uint64_t kGenA = kGenOld + 1;
constexpr uint64_t kGenB = kGenOld + 2;
constexpr uint64_t kFenceOwnerEpoch = 5;       // 同节点顶号不铸造 epoch:各次路由都带同一个值
constexpr uint64_t kFenceScene = 88;
constexpr Guid kFenceOtherPlayerId = 950500001; // 与本玩家先后占同一会话号的另一名玩家

constexpr ef::Verdict kAllEnterVerdicts[] = {
    ef::Verdict::kAdmitFresh,  ef::Verdict::kAdmitSameSession, ef::Verdict::kAdmitNewer,
    ef::Verdict::kAdmitLegacy, ef::Verdict::kRejectStale,      ef::Verdict::kRejectConflict,
    ef::Verdict::kRejectUnversioned,
};
static_assert(std::size(kAllEnterVerdicts) == ef::kVerdictCount, "新增结论时补进这张表,并补判定表用例");

constexpr ef::Identity FenceIdentity(SessionId session, uint64_t generation)
{
    return ef::Identity{true, session, generation};
}

constexpr ef::Identity kNoIdentity{};

uint64_t FenceCount(ef::Verdict verdict)
{
    return enter_fence_stats::Read().verdicts[static_cast<std::size_t>(verdict)];
}
} // namespace

TEST(EnterFence, DecideTableEveryCell)
{
    struct Row
    {
        ef::Identity current;
        SessionId requestSession;
        uint64_t requestGeneration;
        ef::Verdict expected;
        std::string_view why;
    };
    const Row rows[] = {
        // 不存在:任意请求放行。
        {kNoIdentity, kFenceSessionA, 0, ef::Verdict::kAdmitFresh, "no identity, unversioned request"},
        {kNoIdentity, kFenceSessionA, kGenA, ef::Verdict::kAdmitFresh, "no identity, versioned request"},
        // 同一会话(有效):任意代次放行。
        {FenceIdentity(kFenceSessionB, kGenB), kFenceSessionB, kGenB, ef::Verdict::kAdmitSameSession, "same session, equal"},
        {FenceIdentity(kFenceSessionB, kGenB), kFenceSessionB, kGenA, ef::Verdict::kAdmitSameSession, "same session, lower"},
        {FenceIdentity(kFenceSessionB, kGenB), kFenceSessionB, 0, ef::Verdict::kAdmitSameSession, "same session, unversioned"},
        {FenceIdentity(kFenceSessionB, 0), kFenceSessionB, kGenA, ef::Verdict::kAdmitSameSession, "same session, current 0"},
        // 当前代次 0。
        {FenceIdentity(kFenceSessionA, 0), kFenceSessionB, 0, ef::Verdict::kAdmitLegacy, "both unversioned"},
        {FenceIdentity(kFenceSessionA, 0), kFenceSessionB, kGenB, ef::Verdict::kAdmitNewer, "current unversioned"},
        // 当前代次非 0。
        {FenceIdentity(kFenceSessionB, kGenB), kFenceSessionA, 0, ef::Verdict::kRejectUnversioned, "request unversioned"},
        {FenceIdentity(kFenceSessionA, kGenA), kFenceSessionB, kGenB, ef::Verdict::kAdmitNewer, "request newer"},
        {FenceIdentity(kFenceSessionB, kGenB), kFenceSessionA, kGenA, ef::Verdict::kRejectStale, "request older"},
        {FenceIdentity(kFenceSessionB, kGenB), kFenceSessionA, kGenB, ef::Verdict::kRejectConflict, "equal, other session"},
        {FenceIdentity(kInvalidSessionId, kGenB), kFenceSessionA, kGenB, ef::Verdict::kAdmitSameSession,
         "equal, current has no session (invalid)"},
        {FenceIdentity(0, kGenB), kFenceSessionA, kGenB, ef::Verdict::kAdmitSameSession, "equal, current has no session (0)"},
        // 会话 0 / kInvalidSessionId 不是会话:两边都没有会话时按代次裁决,不走"同一会话"。
        {FenceIdentity(0, kGenB), 0, kGenA, ef::Verdict::kRejectStale, "session 0 is not a session"},
        {FenceIdentity(kInvalidSessionId, 0), kInvalidSessionId, 0, ef::Verdict::kAdmitLegacy, "invalid is not a session"},
    };
    for (const Row &row : rows)
    {
        EXPECT_EQ(ef::Decide(row.current, row.requestSession, row.requestGeneration), row.expected) << row.why;
    }
}

TEST(EnterFence, AdmitsOnlyTheFourAdmitVerdicts)
{
    for (const auto verdict : kAllEnterVerdicts)
    {
        const bool admit = verdict == ef::Verdict::kAdmitFresh || verdict == ef::Verdict::kAdmitSameSession ||
                           verdict == ef::Verdict::kAdmitNewer || verdict == ef::Verdict::kAdmitLegacy;
        EXPECT_EQ(ef::Admits(verdict), admit) << ef::VerdictName(verdict);
    }
    EXPECT_FALSE(ef::Admits(ef::Verdict::kCount)) << "越界按拒绝处理(fail-closed)";
}

TEST(EnterFence, NamesCoverEveryValue)
{
    for (const auto verdict : kAllEnterVerdicts)
    {
        EXPECT_STRNE(ef::VerdictName(verdict), "?");
    }
    EXPECT_STREQ(ef::VerdictName(ef::Verdict::kCount), "?") << "越界不能读出数组外";
    EXPECT_STREQ(ef::IdentitySourceName(ef::IdentitySource::kEntity), "entity");
    EXPECT_STREQ(ef::IdentitySourceName(ef::IdentitySource::kRelocateEntry), "relocate_entry");
    EXPECT_STREQ(ef::IdentitySourceName(ef::IdentitySource::kCount), "?");
}

TEST(EnterFence, DecideAllStopsAtTheFirstRejection)
{
    // 实体放行(更新)、待入场拒(陈旧)、条目拒(冲突):返回第一处拒绝的结论。
    const ef::Identity mixed[] = {FenceIdentity(kFenceSessionOld, kGenOld), FenceIdentity(kFenceSessionB, kGenB),
                                  FenceIdentity(kFenceSessionOld, kGenA)};
    EXPECT_EQ(ef::DecideAll(mixed, kFenceSessionA, kGenA), ef::Verdict::kRejectStale);

    // 改派待确认条目那一格(§5.1 第 3 处):实体与待入场都不在,只有条目记着他 —— 照样挡下陈旧的异会话入场。
    const ef::Identity onlyEntry[] = {kNoIdentity, kNoIdentity, FenceIdentity(kFenceSessionB, kGenB)};
    EXPECT_EQ(ef::DecideAll(onlyEntry, kFenceSessionA, kGenA), ef::Verdict::kRejectStale);
    EXPECT_EQ(ef::DecideAll(onlyEntry, kFenceSessionA, kGenB + 1), ef::Verdict::kAdmitNewer);
}

TEST(EnterFence, DecideAllReturnsTheFirstPresentVerdictWhenAllAdmit)
{
    const ef::Identity none[] = {kNoIdentity, kNoIdentity, kNoIdentity};
    EXPECT_EQ(ef::DecideAll(none, kFenceSessionA, kGenA), ef::Verdict::kAdmitFresh) << "一处都没有";
    EXPECT_EQ(ef::DecideAll(std::span<const ef::Identity>{}, kFenceSessionA, kGenA), ef::Verdict::kAdmitFresh);

    // 实体不在:不存在的那一处不得盖掉真正比过的结论。
    const ef::Identity pendingFirst[] = {kNoIdentity, FenceIdentity(kFenceSessionA, 0), FenceIdentity(kFenceSessionB, kGenOld)};
    EXPECT_EQ(ef::DecideAll(pendingFirst, kFenceSessionB, kGenB), ef::Verdict::kAdmitNewer)
        << "待入场那一处(当前代次 0、请求带代次)先比";

    const ef::Identity entityFirst[] = {FenceIdentity(kFenceSessionA, 0), FenceIdentity(kFenceSessionB, kGenA), kNoIdentity};
    EXPECT_EQ(ef::DecideAll(entityFirst, kFenceSessionB, kGenB), ef::Verdict::kAdmitNewer)
        << "两处都放行(更新 / 同一会话):返回第一处的结论";
    EXPECT_EQ(ef::DecideAll(entityFirst, kFenceSessionB, 0), ef::Verdict::kAdmitLegacy)
        << "实体放行(双方无代次)、待入场同一会话放行:第一处是 legacy,计数靠它";
}

// ── ECS 级接缝:无 Redis 宿主里驱动 HandleEnterGameNode ──
// 本节都用 kExitPlayerId(MakeOnlinePlayer / MakeExitingPlayer 写死的那一名)。待入场表、改派待确认表、SessionMap 都是
// thread_local,不随用例复位:每条用例开头与结尾各调一次 ResetFenceHost。
// 新载入分支在宿主里:A2′ 发不出去(zone Redis 为空)→ 记失败、等重发,待入场条目保留;AsyncLoad 在节点层,不发。
// 被拒时给请求会话推的 tip 在宿主里推不出去(没有 gate),只留 WARN。
namespace
{
void ResetFenceHost()
{
    tlsEcs.Clear();
    SessionMap().clear();
    DrainRelocateConfirms(); // 同时擦掉 kExitPlayerId 的待入场条目
}

// 本文件直接测旧生命周期接口；授权由每例 scope 的明确 SQL 确认原件提供。
// 只补独立的 admission 世代与归属修订，不改变原 login_generation=0 等回归含义。
void SetFixtureAdmission(PlayerEnterContext& context)
{
    context.roleAdmissionGeneration = kFixtureAdmissionGeneration;
    context.ownerRevision = kFixtureOwnerRevision;
}

// 一次真实可入场请求。旧夹具用不存在的 scene_id=0 验会话绑定,掩盖了拒入发生在副作用之后的问题。
PlayerEnterContext FenceEnter(SessionId session, uint64_t generation, uint32_t enterGsType = LOGIN_REPLACE,
                              uint64_t sceneId = kFenceScene)
{
    if (PlayerSceneSystem::FindSceneById(sceneId) == entt::null)
    {
        const auto scene = tlsEcs.sceneRegistry.create();
        tlsEcs.sceneRegistry.emplace<SceneInfoComp>(scene).set_scene_id(sceneId);
    }
    PlayerEnterContext ctx;
    ctx.enterInfo.set_session_id(session);
    ctx.enterInfo.set_enter_gs_type(enterGsType);
    ctx.enterInfo.set_scene_id(sceneId);
    ctx.ownerEpoch = kFenceOwnerEpoch;
    ctx.loginGeneration = generation;
    SetFixtureAdmission(ctx);
    return ctx;
}

PlayerLifecycleSystem::EnterGameNodeOutcome EnterGameNode(const PlayerEnterContext &ctx)
{
    return PlayerLifecycleSystem::HandleEnterGameNode(kExitPlayerId, ctx);
}

// 本节点上一个在线实体:session 已绑定、映射到本玩家,缓存 owner_epoch 与路由相同。generation 非 0 时挂登录身份
// (session, generation);0 = 不挂(旧版实体,栅栏退回快照会话、代次 0)。
entt::entity MakeFencedPlayer(SessionId session, uint64_t generation)
{
    const auto player = MakeOnlinePlayer(session);
    tlsEcs.actorRegistry.emplace<PlayerOwnerEpochComp>(player).epoch = kFenceOwnerEpoch;
    if (generation != 0)
    {
        auto &identity = tlsEcs.actorRegistry.emplace<PlayerLoginIdentityComp>(player);
        identity.sessionId = session;
        identity.loginGeneration = generation;
    }
    return player;
}

// 断言实体的当前绑定:SessionMap、会话快照、登录身份三处一致地指向 (session, generation)。
void ExpectBoundTo(entt::entity player, SessionId session, uint64_t generation)
{
    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player));
    ASSERT_EQ(SessionMap().count(session), 1u) << "session " << session;
    EXPECT_EQ(SessionMap().at(session), kExitPlayerId);
    EXPECT_EQ(tlsEcs.actorRegistry.get<PlayerSessionSnapshotComp>(player).gate_session_id(), session);
    const auto *identity = tlsEcs.actorRegistry.try_get<PlayerLoginIdentityComp>(player);
    ASSERT_NE(identity, nullptr);
    EXPECT_EQ(identity->sessionId, session);
    EXPECT_EQ(identity->loginGeneration, generation);
}

const PlayerEnterContext *PendingEnter()
{
    const auto &pending = PlayerLifecycleSystem::GetPendingEnterMap();
    const auto it = pending.find(kExitPlayerId);
    return it == pending.end() ? nullptr : &it->second;
}

// 换了客户端来复用本节点上的实体:复用之前先认领(HandleEnterGameNode 第 4 步,player-save-direct-commit.md §9 第 13 条)。
// 单测宿主不发认领,这里直接递认领成功的应答(代次取待入场上下文,即这次认领带的),入场由 HandlePlayerStoreClaimed 完成。
void CompleteReuseClaim()
{
    const PlayerEnterContext *pending = PendingEnter();
    ASSERT_NE(pending, nullptr);
    ASSERT_TRUE(PlayerLifecycleSystem::IsReuseEntryPendingForSession(kExitPlayerId, pending->enterInfo.session_id()));
    playerstore::LoadAndClaimResponse claimed;
    claimed.set_result(playerstore::LOAD_AND_CLAIM_CLAIMED);
    claimed.set_owner_epoch(pending->ownerEpoch);
    PlayerLifecycleSystem::HandlePlayerStoreClaimed(kExitPlayerId, &claimed);
}



} // namespace

namespace
{
class SceneEntryPermissionTest : public testing::Test
{
protected:
    void SetUp() override
    {
        player = MakeOnlinePlayer(kSessionAtExit);
        auto& registry = tlsEcs.actorRegistry;
        registry.emplace<Player>(player);
        ASSERT_NE(0, actor_net_id::Assign(registry, player));
        source = PlaceInScene(player, kRelocateSourceScene);
        target = tlsEcs.sceneRegistry.create();
        auto& info = tlsEcs.sceneRegistry.emplace<SceneInfoComp>(target);
        info.set_scene_id(kRelocateSourceScene + 1);
        watcher = registry.create();
        registry.emplace<Player>(watcher);
        registry.emplace<PlayerGuidComp>(watcher, kExitPlayerId + 1);
        registry.emplace<Transform>(watcher);
        registry.emplace<SceneEntityComp>(watcher, SceneEntityComp{source});
        ASSERT_NE(0, actor_net_id::Assign(registry, watcher));
        AoiSystem::Update(0);
        ASSERT_TRUE(registry.all_of<Hex>(player));
        const auto* interests = registry.try_get<AoiListComp>(watcher);
        ASSERT_NE(nullptr, interests);
        ASSERT_TRUE(interests->IsVisible(player));
    }
    void ExpectStillInSource()
    {
        ASSERT_TRUE(tlsEcs.actorRegistry.valid(player));
        ASSERT_TRUE((tlsEcs.actorRegistry.all_of<SceneEntityComp, Hex>(player)));
        EXPECT_EQ(source, tlsEcs.actorRegistry.get<SceneEntityComp>(player).sceneEntity);
        const auto* interests = tlsEcs.actorRegistry.try_get<AoiListComp>(watcher);
        ASSERT_NE(nullptr, interests);
        EXPECT_TRUE(interests->IsVisible(player));
        const auto* grids = tlsEcs.sceneRegistry.try_get<SceneGridListComp>(source);
        ASSERT_NE(nullptr, grids);
        EXPECT_TRUE(std::any_of(grids->begin(), grids->end(), [this](const auto& entry)
            { return entry.second.entities.contains(player); }));
    }
    ScopedPersistedPlayerCleanup cleanup;
    entt::entity player{entt::null};
    entt::entity watcher{entt::null};
    SceneEntity source{entt::null};
    SceneEntity target{entt::null};
};


} // namespace

// 没有注册 AOI 离场业务 sink,仍必须清理旧格子和观察关系,只保留新场景的唯一绑定。
TEST_F(SceneEntryPermissionTest, PublicSceneSwitchesWithoutBusinessSinkAndCleansOldAoi)
{
    EXPECT_EQ(kSuccess, PlayerSceneSystem::CheckEnterScene(player, target));
    ASSERT_TRUE(PlayerSceneSystem::HandleEnterScene(player, target));
    EXPECT_EQ(target, tlsEcs.actorRegistry.get<SceneEntityComp>(player).sceneEntity);
    EXPECT_FALSE(tlsEcs.actorRegistry.all_of<Hex>(player));
    const auto* interests = tlsEcs.actorRegistry.try_get<AoiListComp>(watcher);
    ASSERT_NE(nullptr, interests);
    EXPECT_FALSE(interests->IsVisible(player));
    const auto* grids = tlsEcs.sceneRegistry.try_get<SceneGridListComp>(source);
    ASSERT_NE(nullptr, grids);
    for (const auto& [id, grid] : *grids) EXPECT_FALSE(grid.entities.contains(player));
    EXPECT_EQ(kExitPlayerId, SessionMap().at(kSessionAtExit));
}

TEST_F(SceneEntryPermissionTest, LeaveCurrentSceneClearsBindingHexAndWatchers)
{
    const auto sessionsBefore = SessionMap();
    const auto expectLeft = [this]
    {
        EXPECT_FALSE((tlsEcs.actorRegistry.any_of<SceneEntityComp, Hex>(player)));
        const auto* interests = tlsEcs.actorRegistry.try_get<AoiListComp>(watcher);
        ASSERT_NE(nullptr, interests);
        EXPECT_FALSE(interests->IsVisible(player));
        const auto* grids = tlsEcs.sceneRegistry.try_get<SceneGridListComp>(source);
        ASSERT_NE(nullptr, grids);
        for (const auto& [id, grid] : *grids) EXPECT_FALSE(grid.entities.contains(player));
    };

    PlayerSceneSystem::LeaveCurrentScene(player);
    ASSERT_NO_FATAL_FAILURE(expectLeft());
    const auto watcherCount = tlsEcs.actorRegistry.get<AoiListComp>(watcher).entries.size();
    const auto gridCount = tlsEcs.sceneRegistry.get<SceneGridListComp>(source).size();

    PlayerSceneSystem::LeaveCurrentScene(player);
    ASSERT_NO_FATAL_FAILURE(expectLeft());
    EXPECT_EQ(watcherCount, tlsEcs.actorRegistry.get<AoiListComp>(watcher).entries.size());
    EXPECT_EQ(gridCount, tlsEcs.sceneRegistry.get<SceneGridListComp>(source).size());
    EXPECT_TRUE(SessionMap() == sessionsBefore);
    EXPECT_EQ(player, tlsEcs.GetPlayer(kExitPlayerId));
}

// 换了客户端(断线保留内重连、顶号、gate 排空迁移)、角色已在目标场景:只把入场画面重发给新客户端。场景绑定、Hex、格子、
// 他看别人与别人看他的关系都原样留着,所以邻居看不到他先消失再出现。重发的内容(当前显示中的目标)由 aoi_delivery_test 的
// ResendVisibleTargets* 核对;这里的宿主没有 gate,只能看重发计数。
TEST_F(SceneEntryPermissionTest, NewClientInTheSameSceneGetsTheSnapshotWithoutLeaving)
{
    const auto* ownView = tlsEcs.actorRegistry.try_get<AoiListComp>(player);
    ASSERT_NE(nullptr, ownView);
    ASSERT_TRUE(ownView->IsVisible(watcher)) << "前置条件:他也看得见邻居";
    const auto ownViewBefore = ownView->entries.size();
    const uint64_t resendsBefore = PlayerSceneSystem::EntrySnapshotResendCount();

    ASSERT_TRUE(PlayerSceneSystem::HandleEnterScene(player, source, PlayerSceneSystem::EntryClient::kNew));

    EXPECT_EQ(resendsBefore + 1, PlayerSceneSystem::EntrySnapshotResendCount());
    ASSERT_NO_FATAL_FAILURE(ExpectStillInSource());
    ownView = tlsEcs.actorRegistry.try_get<AoiListComp>(player);
    ASSERT_NE(nullptr, ownView);
    EXPECT_EQ(ownViewBefore, ownView->entries.size()) << "重发不改他自己的关注表";
    EXPECT_TRUE(ownView->IsVisible(watcher));
}

// 同一个客户端对已在的场景再进一次:幂等,不重发入场画面(重发会让客户端清掉已建好的画面)。
TEST_F(SceneEntryPermissionTest, SameClientInTheSameSceneGetsNothingResent)
{
    const uint64_t resendsBefore = PlayerSceneSystem::EntrySnapshotResendCount();

    ASSERT_TRUE(PlayerSceneSystem::HandleEnterScene(player, source));
    ASSERT_TRUE(PlayerSceneSystem::HandleEnterScene(player, source, PlayerSceneSystem::EntryClient::kSame));

    EXPECT_EQ(resendsBefore, PlayerSceneSystem::EntrySnapshotResendCount());
    ASSERT_NO_FATAL_FAILURE(ExpectStillInSource());
}

// 换了客户端、但目标是另一个场景:客户端这个参数不起作用,照常完整入场(离开旧场景的格子与邻居视野,绑到新场景)。
TEST_F(SceneEntryPermissionTest, NewClientEnteringAnotherSceneStillGetsTheFullEntry)
{
    const uint64_t resendsBefore = PlayerSceneSystem::EntrySnapshotResendCount();

    ASSERT_TRUE(PlayerSceneSystem::HandleEnterScene(player, target, PlayerSceneSystem::EntryClient::kNew));

    EXPECT_EQ(resendsBefore, PlayerSceneSystem::EntrySnapshotResendCount()) << "完整入场不算原地重发";
    EXPECT_EQ(target, tlsEcs.actorRegistry.get<SceneEntityComp>(player).sceneEntity);
    EXPECT_FALSE(tlsEcs.actorRegistry.all_of<Hex>(player)) << "旧场景的格子已离开,新场景的格子由下一拍 AOI 建";
    const auto* interests = tlsEcs.actorRegistry.try_get<AoiListComp>(watcher);
    ASSERT_NE(nullptr, interests);
    EXPECT_FALSE(interests->IsVisible(player)) << "旧场景的邻居看到他离开";
}

TEST_F(SceneEntryPermissionTest, NonCreatorJoinsMirrorById)
{
    auto& info = tlsEcs.sceneRegistry.get<SceneInfoComp>(target);
    info.set_mirror_config_id(1);
    (*info.mutable_creators())[kExitPlayerId + 99] = true;
    EXPECT_EQ(kSuccess, PlayerSceneSystem::CheckEnterScene(player, target));
    ASSERT_TRUE(PlayerSceneSystem::HandleEnterScene(player, target));
    EXPECT_EQ(target, tlsEcs.actorRegistry.get<SceneEntityComp>(player).sceneEntity);
}

TEST_F(SceneEntryPermissionTest, EnterGameNodeAdmitsTeammateIntoLeaderMirror)
{
    auto& info = tlsEcs.sceneRegistry.get<SceneInfoComp>(target);
    info.set_mirror_config_id(1);
    (*info.mutable_creators())[kExitPlayerId + 99] = true;
    PlayerEnterContext context;
    context.enterInfo.set_scene_id(kRelocateSourceScene + 1);
    context.enterInfo.set_session_id(kSessionAtExit);
    context.enterInfo.set_enter_gs_type(LOGIN_RECONNECT);
    SetFixtureAdmission(context);
    tlsEcs.actorRegistry.emplace<PlayerMirrorCreateInFlightComp>(player).token = 101;

    EXPECT_EQ(PlayerLifecycleSystem::EnterGameNodeOutcome::kEnteredExisting,
              PlayerLifecycleSystem::HandleEnterGameNode(kExitPlayerId, context));
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerMirrorCreateInFlightComp>(player))
        << "权威落点成功永久取代旧镜像意图";

    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player));
    ASSERT_TRUE(tlsEcs.actorRegistry.all_of<SceneEntityComp>(player));
    EXPECT_EQ(target, tlsEcs.actorRegistry.get<SceneEntityComp>(player).sceneEntity);
    ASSERT_TRUE(SessionMap().contains(kSessionAtExit));
    EXPECT_EQ(kExitPlayerId, SessionMap().at(kSessionAtExit));
}

TEST_F(SceneEntryPermissionTest, MissingAndZeroGuidRejectedWithoutMutation)
{
    const auto sessionsBefore = SessionMap();
    const auto snapshotBefore = tlsEcs.actorRegistry.get<PlayerSessionSnapshotComp>(player).SerializeAsString();
    for (const bool hasZeroGuid : {false, true})
    {
        SCOPED_TRACE(hasZeroGuid);
        tlsEcs.actorRegistry.remove<PlayerGuidComp>(player);
        if (hasZeroGuid)
            tlsEcs.actorRegistry.emplace<PlayerGuidComp>(player, Guid{0});
        EXPECT_EQ(kInvalidParameter, PlayerSceneSystem::CheckEnterScene(player, target));
        EXPECT_FALSE(PlayerSceneSystem::HandleEnterScene(player, target));
        ASSERT_NO_FATAL_FAILURE(ExpectStillInSource());
        EXPECT_TRUE(SessionMap() == sessionsBefore);
        EXPECT_EQ(snapshotBefore, tlsEcs.actorRegistry.get<PlayerSessionSnapshotComp>(player).SerializeAsString());
    }
}

TEST_F(SceneEntryPermissionTest, LifecycleRejectsBeforeSessionOwnershipAndExitSideEffects)
{
    tlsEcs.actorRegistry.emplace<PlayerHomeZoneComp>(player).homeZoneId = 3;
    tlsEcs.actorRegistry.emplace<PlayerOwnerEpochComp>(player).epoch = 5;
    tlsEcs.actorRegistry.emplace<UnregisterPlayer>(player);
    tlsEcs.actorRegistry.emplace<PlayerExitIntentComp>(player).sessionAtExit = kSessionAtExit;
    tlsEcs.actorRegistry.emplace<PlayerMirrorCreateInFlightComp>(player).token = 102;
    PlayerEnterContext context;
    context.enterInfo.set_scene_id(kRelocateSourceScene + 2);
    context.enterInfo.set_session_id(kNewerSession);
    context.enterInfo.set_enter_gs_type(LOGIN_RECONNECT);
    context.loginGeneration = 10;
    SetFixtureAdmission(context);
    context.homeZoneId = 4;
    context.ownerEpoch = 6;
    const auto sessionsBefore = SessionMap();
    const auto snapshotBefore = tlsEcs.actorRegistry.get<PlayerSessionSnapshotComp>(player).SerializeAsString();

    EXPECT_EQ(kEnterSceneNotFound, PlayerSceneSystem::CheckEnterScene(
                  player, PlayerSceneSystem::FindSceneById(context.enterInfo.scene_id())));
    EXPECT_FALSE(PlayerLifecycleSystem::EnterScene(player, context));
    EXPECT_EQ(PlayerLifecycleSystem::EnterGameNodeOutcome::kRejected,
              PlayerLifecycleSystem::HandleEnterGameNode(kExitPlayerId, context));

    ASSERT_NO_FATAL_FAILURE(ExpectStillInSource());
    EXPECT_TRUE(SessionMap() == sessionsBefore);
    EXPECT_EQ(snapshotBefore, tlsEcs.actorRegistry.get<PlayerSessionSnapshotComp>(player).SerializeAsString());
    EXPECT_EQ(3u, tlsEcs.actorRegistry.get<PlayerHomeZoneComp>(player).homeZoneId);
    EXPECT_EQ(5u, tlsEcs.actorRegistry.get<PlayerOwnerEpochComp>(player).epoch);
    EXPECT_TRUE((tlsEcs.actorRegistry.all_of<UnregisterPlayer, PlayerExitIntentComp>(player)));
    EXPECT_FALSE((tlsEcs.actorRegistry.any_of<PlayerLoginIdentityComp, PlayerEnterGameStateComp>(player)));
    EXPECT_EQ(tlsEcs.actorRegistry.get<PlayerMirrorCreateInFlightComp>(player).token, 102u)
        << "权威落点预检被拒,不能提前取消旧镜像";
}

// ── 断线保留 × 已在目标场景的再入场(docs/design/player-connection-lost-hold.md §5)──────────────────────────────────
// EnterScene 第 3 步要分清「同一次登录的重复路由」(幂等)与「换了客户端」(把入场画面重发给新客户端)。判据比的是实体此前
// 放行过的登录身份(见 EnterScene 第 1 步的注释):入口第 2 步与断线保留都会先把快照会话置无效,2026-11-06 之前拿快照比,
// 同一会话的重复路由也恒判「换了」,同一个客户端重收入场通知、清掉已建好的画面。断线保留的纯判定与其余 ECS 用例在
// ConnectionLostHold* 一节。
// 复用 SceneEntryPermissionTest 的夹具:玩家站在源场景里、挂着 Hex,邻居 watcher 的 AoiList 看得见他。两种情况下角色都不离场:
// 场景绑定、Hex、格子与邻居的观察关系原样留着(2026-11-12 之前换了客户端是先离场再完整入场,邻居会看到他先销毁再创建)。
// 宿主里没有 gate,发出的消息看不到;「有没有给新客户端重发入场画面」看 PlayerSceneSystem::EntrySnapshotResendCount。
// 重发的内容由 SceneEntryPermissionTest.NewClientInTheSameScene* 与 aoi_delivery_test 的 ResendVisibleTargets* 覆盖。
namespace
{
constexpr uint64_t kReentryLoginGeneration = 1760400000100; // 实体当前这次登录的代次(毫秒时间量级,只比大小)

class ConnectionLostHoldReentry : public SceneEntryPermissionTest
{
protected:
    void SetUp() override
    {
        // 待入场表与改派待确认表是 thread_local,不随 tlsEcs 清:先排空,入口栅栏只看得到实体这一处身份。
        ASSERT_NO_FATAL_FAILURE(DrainRelocateConfirms());
        ASSERT_NO_FATAL_FAILURE(SceneEntryPermissionTest::SetUp());
        // 生产里走过 EnterScene 第 1 步的实体都带登录身份;夹具的 MakeOnlinePlayer 不挂,这里补上。
        auto& identity = tlsEcs.actorRegistry.emplace<PlayerLoginIdentityComp>(player);
        identity.sessionId = kSessionAtExit;
        identity.loginGeneration = kReentryLoginGeneration;
    }

    // 一条派回源场景的进场路由,走复用实体那条路(HandleEnterGameNode 第 4 步)。owner_epoch 不填:本节不测归属。
    static PlayerLifecycleSystem::EnterGameNodeOutcome EnterSource(SessionId session, uint64_t generation,
                                                                   uint32_t enterGsType)
    {
        PlayerEnterContext context;
        context.enterInfo.set_scene_id(kRelocateSourceScene);
        context.enterInfo.set_session_id(session);
        context.enterInfo.set_enter_gs_type(enterGsType);
        context.loginGeneration = generation;
        SetFixtureAdmission(context);
        return PlayerLifecycleSystem::HandleEnterGameNode(kExitPlayerId, context);
    }

    // 换了客户端之后:入场画面给新客户端重发了恰好一次;角色没有离场,邻居照常看得见他(看不到他先消失再出现)。
    void ExpectEntrySnapshotResentInPlace(uint64_t resendsBefore)
    {
        EXPECT_EQ(resendsBefore + 1, PlayerSceneSystem::EntrySnapshotResendCount()) << "新客户端没有入场画面,要重发一次";
        ASSERT_NO_FATAL_FAILURE(ExpectStillInSource());
    }
};
} // namespace

TEST_F(ConnectionLostHoldReentry, SameLoginRepeatRouteStaysInScene)
{
    // gate 对同一会话再转发一次进场,落点就是玩家所在的场景:进场欠账的补发、BindSession 晚到按最近一次路由的补发、
    // owner_epoch / 归属修订变了的 0 型转发。代次 0 = 上游没带代次。入口第 2 步照旧先把快照会话置无效,但这仍是同一次
    // 登录:不离场,也不重发入场画面(同一个客户端重收入场通知会清掉已建好的画面,disconnect-reconnect-audit-20261020.md §9.1)。
    struct Route
    {
        uint64_t generation;
        uint32_t enterGsType;
    };
    const Route routes[] = {
        {kReentryLoginGeneration, static_cast<uint32_t>(LOGIN_NONE)},
        {kReentryLoginGeneration, static_cast<uint32_t>(LOGIN_RECONNECT)},
        {0, static_cast<uint32_t>(LOGIN_NONE)},
    };
    const uint64_t resendsBefore = PlayerSceneSystem::EntrySnapshotResendCount();
    for (const Route& route : routes)
    {
        SCOPED_TRACE(testing::Message() << "generation=" << route.generation << " enter_gs_type=" << route.enterGsType);
        EXPECT_EQ(PlayerLifecycleSystem::EnterGameNodeOutcome::kEnteredExisting,
                  EnterSource(kSessionAtExit, route.generation, route.enterGsType));
        ASSERT_NO_FATAL_FAILURE(ExpectStillInSource());
        ASSERT_NO_FATAL_FAILURE(ExpectBoundTo(player, kSessionAtExit, kReentryLoginGeneration));
        EXPECT_EQ(resendsBefore, PlayerSceneSystem::EntrySnapshotResendCount()) << "同一个客户端已有入场画面,不重发";
    }
}

TEST_F(ConnectionLostHoldReentry, NewSessionResumesHeldPlayerWithFullEntry)
{
    // 断线保留:角色留在原地,仍在场景与邻居视野里;快照会话已摘掉,登录身份不动。
    PlayerLifecycleSystem::HandleClientConnectionLost(player);
    ASSERT_TRUE(tlsEcs.actorRegistry.any_of<PlayerConnectionLostComp>(player));
    ASSERT_NO_FATAL_FAILURE(ExpectStillInSource());
    ASSERT_EQ(kInvalidSessionId, tlsEcs.actorRegistry.get<PlayerSessionSnapshotComp>(player).gate_session_id());

    // 租约内重连(gate 排空迁移到另一台 gate 也是这条路):login 判 ShortReconnect,scene_manager 派回原场景(同落点)。
    // 新会话接回同一个实体:新客户端拿到入场通知、自身创建与当前邻居;角色不离场,邻居看不到他先消失再出现。
    constexpr uint64_t kReconnectGeneration = kReentryLoginGeneration + 1;
    const uint64_t resendsBefore = PlayerSceneSystem::EntrySnapshotResendCount();
    EXPECT_EQ(PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired,
              EnterSource(kNewerSession, kReconnectGeneration, LOGIN_RECONNECT)) << "换了客户端:复用之前先认领";
    ASSERT_NO_FATAL_FAILURE(CompleteReuseClaim());

    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerConnectionLostComp>(player)) << "新会话接回,保留结束";
    ASSERT_NO_FATAL_FAILURE(ExpectEntrySnapshotResentInPlace(resendsBefore));
    ASSERT_NO_FATAL_FAILURE(ExpectBoundTo(player, kNewerSession, kReconnectGeneration));
    EXPECT_EQ(0u, SessionMap().count(kSessionAtExit));
}

TEST_F(ConnectionLostHoldReentry, ReusedSessionNumberWithNewerLoginGetsFullEntry)
{
    // gate 以同一 node_id 重启后会话序号从头发,新登录恰好拿回实体手里的旧号。栅栏按「同一会话一律放行」放它进来
    // (scene-enter-session-fence.md §5.2),但它的代次更大,是一个没有入场基线的新客户端:照样把入场画面重发给它。
    constexpr uint64_t kNewLoginGeneration = kReentryLoginGeneration + 1;
    const uint64_t resendsBefore = PlayerSceneSystem::EntrySnapshotResendCount();
    EXPECT_EQ(PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired,
              EnterSource(kSessionAtExit, kNewLoginGeneration, LOGIN_REPLACE)) << "代次更新也是换了客户端:复用之前先认领";
    ASSERT_NO_FATAL_FAILURE(CompleteReuseClaim());

    ASSERT_NO_FATAL_FAILURE(ExpectEntrySnapshotResentInPlace(resendsBefore));
    ASSERT_NO_FATAL_FAILURE(ExpectBoundTo(player, kSessionAtExit, kNewLoginGeneration));
}

TEST_F(ConnectionLostHoldReentry, ReusedSessionNumberWithNewerLoginResumesHold)
{
    // gate 停机先让角色进保留,随后以同一 node_id 起来、会话序号从头发,新登录恰好拿回断开的那个号。号相同、代次更大:
    // 是新的一次登录,摘掉保留,把入场画面重发给它;保留窗口过后也不会再把正在玩的玩家按断线退出。
    PlayerLifecycleSystem::HandleClientConnectionLost(player);
    {
        const auto* held = tlsEcs.actorRegistry.try_get<PlayerConnectionLostComp>(player);
        ASSERT_NE(nullptr, held);
        EXPECT_EQ(kSessionAtExit, held->sessionId);
        EXPECT_EQ(kReentryLoginGeneration, held->loginGeneration) << "记下断开的那次登录的代次(取登录身份)";
    }

    constexpr uint64_t kNewLoginGeneration = kReentryLoginGeneration + 1;
    const uint64_t resendsBefore = PlayerSceneSystem::EntrySnapshotResendCount();
    EXPECT_EQ(PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired,
              EnterSource(kSessionAtExit, kNewLoginGeneration, LOGIN_RECONNECT)) << "换了客户端:复用之前先认领";
    ASSERT_NO_FATAL_FAILURE(CompleteReuseClaim());

    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerConnectionLostComp>(player)) << "同号的新登录也算接回,保留结束";
    ASSERT_NO_FATAL_FAILURE(ExpectEntrySnapshotResentInPlace(resendsBefore));
    ASSERT_NO_FATAL_FAILURE(ExpectBoundTo(player, kSessionAtExit, kNewLoginGeneration));

    PlayerLifecycleSystem::ExpireConnectionLostHolds(clh::Clock::now() + clh::kHoldWindow);
    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player)) << "接回之后不再到期退出";
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<UnregisterPlayer>(player));
}

namespace
{
class SceneLifecycleTest : public testing::Test
{
protected:
    struct OwnedSceneCleanup
    {
        std::vector<SceneEntity> scenes;
        ~OwnedSceneCleanup()
        {
            // StartDisabled 不清单元集合;只归还本例创建过的 key,断言提前返回也不会污染后例。
            for (const auto scene : scenes)
            {
                agones::GameServerLifecycle::Instance().OnUnitDestroyed(entt::to_integral(scene));
                if (tlsEcs.sceneRegistry.valid(scene)) tlsEcs.sceneRegistry.destroy(scene);
            }
        }
    };

    void SetUp() override
    {
        tlsEcs.Clear();
        PlayerLifecycleSystem::ReconcileRelocateOnReentry(kExitPlayerId, 0);
        auto& lifecycle = agones::GameServerLifecycle::Instance();
        lifecycle.StartDisabled();
        unitsBefore = lifecycle.UnitCount();
    }
    void TearDown() override
    {
        PlayerLifecycleSystem::ReconcileRelocateOnReentry(kExitPlayerId, 0);
    }
    CreateSceneRequest Request() const
    {
        CreateSceneRequest request;
        request.set_config_id(1);
        request.set_scene_id(4242);
        request.set_mirror_config_id(2);
        request.set_dungeon_config_id(3);
        request.add_creator_ids(kExitPlayerId);
        request.add_creator_ids(kExitPlayerId + 1);
        return request;
    }
    void CreateAtEntry(const CreateSceneRequest& request, CreateSceneResponse& response)
    {
        // 组合正式入口的按号幂等契约,场景域只负责未命中后的真实创建。
        if (const auto existing = PlayerSceneSystem::FindSceneById(request.scene_id()); existing != entt::null)
        {
            response.mutable_scene_info()->CopyFrom(tlsEcs.sceneRegistry.get<SceneInfoComp>(existing));
            return;
        }
        response.mutable_scene_info()->CopyFrom(SceneLifecycle::CreateScene(request));
        ownedScenes.scenes.push_back(PlayerSceneSystem::FindSceneById(request.scene_id()));
    }

    ScopedPersistedPlayerCleanup ecsCleanup;
    OwnedSceneCleanup ownedScenes;
    int unitsBefore{0};
};
} // namespace

TEST_F(SceneLifecycleTest, RepeatedSceneIdReturnsSameInfoAndCountsOneUnitWithoutEventSinks)
{
    auto request = Request();
    CreateSceneResponse first;
    CreateAtEntry(request, first);
    ASSERT_TRUE(first.has_scene_info());
    EXPECT_EQ(4242u, first.scene_info().scene_id());
    EXPECT_EQ(1u, first.scene_info().scene_config_id());
    EXPECT_EQ(2u, first.scene_info().mirror_config_id());
    EXPECT_EQ(3u, first.scene_info().dungeon_config_id());
    EXPECT_EQ(2, first.scene_info().creators_size());
    EXPECT_TRUE(first.scene_info().creators().contains(kExitPlayerId));
    EXPECT_TRUE(first.scene_info().creators().contains(kExitPlayerId + 1));

    request.set_config_id(9);
    request.clear_creator_ids();
    CreateSceneResponse second;
    CreateAtEntry(request, second);

    EXPECT_TRUE(google::protobuf::util::MessageDifferencer::Equals(first, second));
    EXPECT_EQ(1u, tlsEcs.sceneRegistry.view<SceneInfoComp>().size());
    EXPECT_EQ(unitsBefore + 1, agones::GameServerLifecycle::Instance().UnitCount());
}

// 副本场景用副本权重表(先队友,后任务 NPC);开放世界场景不挂组件,用默认表。
TEST_F(SceneLifecycleTest, OnlyDungeonScenesCarryTheDungeonPriorityPolicy)
{
    auto request = Request();
    CreateSceneResponse response;
    CreateAtEntry(request, response);
    request.set_scene_id(4243);
    request.clear_dungeon_config_id();
    CreateAtEntry(request, response);

    const auto* policy =
        tlsEcs.sceneRegistry.try_get<ScenePriorityPolicyComp>(PlayerSceneSystem::FindSceneById(4242));
    ASSERT_NE(nullptr, policy);
    EXPECT_EQ(AoiPolicyKind::kDungeon, policy->policy);
    EXPECT_FALSE(tlsEcs.sceneRegistry.any_of<ScenePriorityPolicyComp>(PlayerSceneSystem::FindSceneById(4243)));
}

TEST_F(SceneLifecycleTest, ResidentDrainKeepsSceneAndUnitUntilResidentLeaves)
{
    const auto player = MakeExitingPlayer(kSessionAtExit, kSessionAtExit);
    tlsEcs.actorRegistry.get<PlayerExitIntentComp>(player).cause = ExitCause::kSceneDrain;
    CreateSceneResponse response;
    CreateAtEntry(Request(), response);
    const auto scene = PlayerSceneSystem::FindSceneById(4242);
    ASSERT_NE(SceneEntity{entt::null}, scene);
    tlsEcs.actorRegistry.emplace<SceneEntityComp>(player).sceneEntity = scene;

    EXPECT_EQ(1u, SceneLifecycle::DestroyScene(scene));

    EXPECT_TRUE(tlsEcs.sceneRegistry.valid(scene));
    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player));
    EXPECT_EQ(scene, tlsEcs.actorRegistry.get<SceneEntityComp>(player).sceneEntity);
    EXPECT_EQ(scene, PlayerSceneSystem::FindSceneById(4242));
    EXPECT_EQ(unitsBefore + 1, agones::GameServerLifecycle::Instance().UnitCount());
}

TEST_F(SceneLifecycleTest, DisconnectedExitingResidentKeepsSceneUntilBindingIsRemoved)
{
    // 已断线的退出中玩家不会登记改派票据,但残留绑定仍须阻止场景销毁。
    const auto player = MakeExitingPlayer(kSessionAtExit, kInvalidSessionId);
    SessionMap().clear();
    CreateSceneResponse response;
    CreateAtEntry(Request(), response);
    const auto scene = PlayerSceneSystem::FindSceneById(4242);
    ASSERT_NE(SceneEntity{entt::null}, scene);
    tlsEcs.actorRegistry.emplace<SceneEntityComp>(player).sceneEntity = scene;

    EXPECT_EQ(1u, SceneLifecycle::DestroyScene(scene));

    ASSERT_TRUE(tlsEcs.sceneRegistry.valid(scene));
    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player));
    EXPECT_EQ(scene, tlsEcs.actorRegistry.get<SceneEntityComp>(player).sceneEntity);
    EXPECT_EQ(scene, PlayerSceneSystem::FindSceneById(4242));
    EXPECT_EQ(unitsBefore + 1, agones::GameServerLifecycle::Instance().UnitCount());

    PlayerSceneSystem::LeaveCurrentScene(player);
    EXPECT_EQ(0u, SceneLifecycle::DestroyScene(scene));
    EXPECT_FALSE(tlsEcs.sceneRegistry.valid(scene));
    EXPECT_EQ(SceneEntity{entt::null}, PlayerSceneSystem::FindSceneById(4242));
    EXPECT_EQ(unitsBefore, agones::GameServerLifecycle::Instance().UnitCount());
}

TEST_F(SceneLifecycleTest, MissingAndInvalidGuidBindingsKeepSceneUntilBothAreRemoved)
{
    CreateSceneResponse response;
    CreateAtEntry(Request(), response);
    const auto scene = PlayerSceneSystem::FindSceneById(4242);
    ASSERT_NE(SceneEntity{entt::null}, scene);
    auto& registry = tlsEcs.actorRegistry;
    const auto missingGuid = registry.create();
    registry.emplace<Player>(missingGuid);
    registry.emplace<SceneEntityComp>(missingGuid, SceneEntityComp{scene});
    const auto invalidGuid = registry.create();
    registry.emplace<Player>(invalidGuid);
    registry.emplace<PlayerGuidComp>(invalidGuid, kInvalidGuid);
    registry.emplace<SceneEntityComp>(invalidGuid, SceneEntityComp{scene});

    // 身份不完整会阻止改派,不能据此推断场景已经没有绑定者。
    EXPECT_EQ(2u, SceneLifecycle::DestroyScene(scene));
    ASSERT_TRUE(tlsEcs.sceneRegistry.valid(scene));
    ASSERT_TRUE(registry.all_of<SceneEntityComp>(missingGuid));
    ASSERT_TRUE(registry.all_of<SceneEntityComp>(invalidGuid));
    EXPECT_EQ(scene, registry.get<SceneEntityComp>(missingGuid).sceneEntity);
    EXPECT_EQ(scene, registry.get<SceneEntityComp>(invalidGuid).sceneEntity);
    EXPECT_EQ(unitsBefore + 1, agones::GameServerLifecycle::Instance().UnitCount());

    PlayerSceneSystem::LeaveCurrentScene(missingGuid);
    EXPECT_EQ(1u, SceneLifecycle::DestroyScene(scene));
    ASSERT_TRUE(tlsEcs.sceneRegistry.valid(scene));
    EXPECT_EQ(scene, PlayerSceneSystem::FindSceneById(4242));
    EXPECT_EQ(unitsBefore + 1, agones::GameServerLifecycle::Instance().UnitCount());

    PlayerSceneSystem::LeaveCurrentScene(invalidGuid);
    EXPECT_EQ(0u, SceneLifecycle::DestroyScene(scene));
    EXPECT_FALSE(tlsEcs.sceneRegistry.valid(scene));
    EXPECT_EQ(SceneEntity{entt::null}, PlayerSceneSystem::FindSceneById(4242));
    EXPECT_EQ(unitsBefore, agones::GameServerLifecycle::Instance().UnitCount());
}

TEST_F(SceneLifecycleTest, DestroyedSceneHandleCannotDestroyReusedSlotOrChangeUnitCount)
{
    CreateSceneResponse first;
    CreateAtEntry(Request(), first);
    const auto destroyed = PlayerSceneSystem::FindSceneById(4242);
    ASSERT_NE(SceneEntity{entt::null}, destroyed);
    ASSERT_EQ(0u, SceneLifecycle::DestroyScene(destroyed));
    ASSERT_FALSE(tlsEcs.sceneRegistry.valid(destroyed));
    EXPECT_EQ(unitsBefore, agones::GameServerLifecycle::Instance().UnitCount());

    auto request = Request();
    request.set_scene_id(4243);
    CreateSceneResponse second;
    CreateAtEntry(request, second);
    const auto replacement = PlayerSceneSystem::FindSceneById(4243);
    ASSERT_NE(SceneEntity{entt::null}, replacement);
    // 复用实体槽位但版本不同:旧句柄不能越过版本围栏删除新场景。
    ASSERT_EQ(entt::to_entity(destroyed), entt::to_entity(replacement));
    ASSERT_NE(destroyed, replacement);

    EXPECT_EQ(0u, SceneLifecycle::DestroyScene(destroyed));
    EXPECT_FALSE(tlsEcs.sceneRegistry.valid(destroyed));
    ASSERT_TRUE(tlsEcs.sceneRegistry.valid(replacement));
    EXPECT_EQ(replacement, PlayerSceneSystem::FindSceneById(4243));
    EXPECT_EQ(4243u, tlsEcs.sceneRegistry.get<SceneInfoComp>(replacement).scene_id());
    EXPECT_EQ(unitsBefore + 1, agones::GameServerLifecycle::Instance().UnitCount());

    EXPECT_EQ(0u, SceneLifecycle::DestroyScene(replacement));
    EXPECT_FALSE(tlsEcs.sceneRegistry.valid(replacement));
    EXPECT_EQ(unitsBefore, agones::GameServerLifecycle::Instance().UnitCount());
}

TEST_F(SceneLifecycleTest, EmptySceneDestroyRemovesLookupAndRestoresUnitCount)
{
    CreateSceneResponse response;
    CreateAtEntry(Request(), response);
    const auto scene = PlayerSceneSystem::FindSceneById(4242);
    ASSERT_NE(SceneEntity{entt::null}, scene);
    EXPECT_EQ(unitsBefore + 1, agones::GameServerLifecycle::Instance().UnitCount());

    EXPECT_EQ(0u, SceneLifecycle::DestroyScene(scene));

    EXPECT_FALSE(tlsEcs.sceneRegistry.valid(scene));
    EXPECT_EQ(SceneEntity{entt::null}, PlayerSceneSystem::FindSceneById(4242));
    EXPECT_EQ(unitsBefore, agones::GameServerLifecycle::Instance().UnitCount());
}







TEST(EnterFenceEcs, StaleEnterAfterTakeoverIsRejected)
{
    // §1 的实体路径:本节点上是更早一次登录的实体;B 顶号的入场先到并绑定,A(已被踢)的入场后到。
    // 两次路由的 owner_epoch 都是 5 —— 只靠 epoch 区分不了。
    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
    const auto player = MakeFencedPlayer(kFenceSessionOld, kGenOld);

    const uint64_t newerBefore = FenceCount(ef::Verdict::kAdmitNewer);
    ASSERT_EQ(EnterGameNode(FenceEnter(kFenceSessionB, kGenB)), PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired);
    EXPECT_EQ(FenceCount(ef::Verdict::kAdmitNewer), newerBefore + 1);
    ASSERT_NO_FATAL_FAILURE(CompleteReuseClaim());
    ASSERT_NO_FATAL_FAILURE(ExpectBoundTo(player, kFenceSessionB, kGenB));
    EXPECT_EQ(SessionMap().count(kFenceSessionOld), 0u) << "顶号擦掉了上一次登录的映射(属于本玩家)";

    const uint64_t staleBefore = FenceCount(ef::Verdict::kRejectStale);
    EXPECT_EQ(EnterGameNode(FenceEnter(kFenceSessionA, kGenA)), PlayerLifecycleSystem::EnterGameNodeOutcome::kRejected);

    EXPECT_EQ(FenceCount(ef::Verdict::kRejectStale), staleBefore + 1);
    // 映射、快照、身份仍指向 B。
    ASSERT_NO_FATAL_FAILURE(ExpectBoundTo(player, kFenceSessionB, kGenB));
    EXPECT_EQ(SessionMap().count(kFenceSessionA), 0u)
        << "没有 sA 映射:gateA 紧随其后代发的 ExitGame(sA) 在 \"session id not found\" 就结束,碰不到 B 的实体";
    EXPECT_EQ(PendingEnter(), nullptr) << "被拒的请求不登记待入场上下文";
    EXPECT_EQ(PlayerLifecycleSystem::GetPendingEnterMap().count(kExitPlayerId), 0u);

    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
}

TEST(EnterFenceEcs, StaleEnterDuringLoadKeepsPending)
{
    // §1 的载入中变体:更早一次登录的载入在途,B 覆盖了待入场上下文,A 的旧入场才到。
    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
    ASSERT_EQ(EnterGameNode(FenceEnter(kFenceSessionOld, kGenOld, LOGIN_FIRST)),
              PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired);
    ASSERT_EQ(EnterGameNode(FenceEnter(kFenceSessionB, kGenB, LOGIN_REPLACE)),
              PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired);
    const PlayerEnterContext *pending = PendingEnter();
    ASSERT_NE(pending, nullptr);
    const uint64_t lifecycle = pending->fenceConfirm.lifecycle;
    EXPECT_NE(lifecycle, 0u);
    EXPECT_EQ(SessionMap().count(kFenceSessionOld), 0u) << "覆盖时擦掉上一次载入的预登记(属于本玩家)";

    const uint64_t staleBefore = FenceCount(ef::Verdict::kRejectStale);
    EXPECT_EQ(EnterGameNode(FenceEnter(kFenceSessionA, kGenA, LOGIN_REPLACE)),
              PlayerLifecycleSystem::EnterGameNodeOutcome::kRejected);

    EXPECT_EQ(FenceCount(ef::Verdict::kRejectStale), staleBefore + 1);
    pending = PendingEnter();
    ASSERT_NE(pending, nullptr) << "待入场上下文仍在";
    EXPECT_EQ(pending->enterInfo.session_id(), kFenceSessionB);
    EXPECT_EQ(pending->loginGeneration, kGenB);
    EXPECT_EQ(pending->enterInfo.enter_gs_type(), static_cast<uint32_t>(LOGIN_REPLACE));
    EXPECT_EQ(pending->fenceConfirm.lifecycle, lifecycle) << "仍是同一次载入";
    ASSERT_EQ(SessionMap().count(kFenceSessionB), 1u) << "B 的预登记还在";
    EXPECT_EQ(SessionMap().at(kFenceSessionB), kExitPlayerId);
    EXPECT_EQ(SessionMap().count(kFenceSessionA), 0u);
    EXPECT_EQ(tlsEcs.playerList.count(kExitPlayerId), 0u);

    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
}

TEST(EnterFenceEcs, LoadCallbackBindsNewestAdmitted)
{
    // A 的载入在途时 B 覆盖了待入场上下文;载入回调(A 那一次发起的同一个载入)建出的实体绑的是 B。
    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
    ASSERT_EQ(EnterGameNode(FenceEnter(kFenceSessionA, kGenA, LOGIN_FIRST)),
              PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired);
    ASSERT_EQ(EnterGameNode(FenceEnter(kFenceSessionB, kGenB, LOGIN_REPLACE)),
              PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired);
    EXPECT_EQ(SessionMap().count(kFenceSessionA), 0u);
    {
        // 宿主里 A2′ 发不出去;手工把"针对本 owner_epoch 的清理已确认"写进去,让闸门放行(kProceed)。
        auto &pending = PlayerLifecycleSystem::GetPendingEnterMap();
        ASSERT_EQ(pending.count(kExitPlayerId), 1u);
        auto &fenceConfirm = pending.at(kExitPlayerId).fenceConfirm;
        ASSERT_EQ(fenceConfirm.targetEpoch, kFenceOwnerEpoch);
        fenceConfirm.phase = erm::FenceConfirmPhase::kConfirmed;
    }

    PlayerLifecycleSystem::HandlePlayerAsyncLoaded(kExitPlayerId, IdentifiedPlayerLoadData(kExitPlayerId));

    EXPECT_EQ(PendingEnter(), nullptr) << "待入场上下文已消费";
    ASSERT_EQ(tlsEcs.playerList.count(kExitPlayerId), 1u) << "建出了实体";
    const auto player = tlsEcs.playerList.at(kExitPlayerId);
    ASSERT_NO_FATAL_FAILURE(ExpectBoundTo(player, kFenceSessionB, kGenB));
    EXPECT_EQ(SessionMap().count(kFenceSessionA), 0u);

    // 实体建出来之后,A 的旧入场再到:走实体路径同样被拒。
    EXPECT_EQ(EnterGameNode(FenceEnter(kFenceSessionA, kGenA)), PlayerLifecycleSystem::EnterGameNodeOutcome::kRejected);
    ASSERT_NO_FATAL_FAILURE(ExpectBoundTo(player, kFenceSessionB, kGenB));

    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
}

TEST(EnterFenceEcs, StaleEnterDoesNotCancelExit)
{
    // §1 的退出存盘在途变体:B 正在退出(UnregisterPlayer + 退出意图),A 的旧入场到达 —— 不得取消 B 的退出。
    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
    const auto player = MakeExitingPlayer(kFenceSessionB, kFenceSessionB);
    auto &identity = tlsEcs.actorRegistry.emplace<PlayerLoginIdentityComp>(player);
    identity.sessionId = kFenceSessionB;
    identity.loginGeneration = kGenB;

    EXPECT_EQ(EnterGameNode(FenceEnter(kFenceSessionA, kGenA)), PlayerLifecycleSystem::EnterGameNodeOutcome::kRejected);

    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player));
    EXPECT_TRUE(tlsEcs.actorRegistry.any_of<UnregisterPlayer>(player)) << "退出没有被取消";
    const auto *intent = tlsEcs.actorRegistry.try_get<PlayerExitIntentComp>(player);
    ASSERT_NE(intent, nullptr) << "与 UnregisterPlayer 成对留着";
    EXPECT_EQ(intent->sessionAtExit, kFenceSessionB);
    ASSERT_NO_FATAL_FAILURE(ExpectBoundTo(player, kFenceSessionB, kGenB));
    EXPECT_EQ(SessionMap().count(kFenceSessionA), 0u);

    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
}

TEST(EnterFenceEcs, NewerSessionTakesOver)
{
    // 正常顶号:代次更大的异会话入场接管实体,旧会话的映射被擦掉。
    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
    const auto player = MakeFencedPlayer(kFenceSessionA, kGenA);
    const uint64_t newerBefore = FenceCount(ef::Verdict::kAdmitNewer);

    EXPECT_EQ(EnterGameNode(FenceEnter(kFenceSessionB, kGenB)), PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired);
    ASSERT_NO_FATAL_FAILURE(CompleteReuseClaim());

    EXPECT_EQ(FenceCount(ef::Verdict::kAdmitNewer), newerBefore + 1);
    ASSERT_NO_FATAL_FAILURE(ExpectBoundTo(player, kFenceSessionB, kGenB));
    EXPECT_EQ(SessionMap().count(kFenceSessionA), 0u);

    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
}

TEST(EnterFenceEcs, NewSessionInSameSceneRebuildsBaseline)
{
    // 断线宽限内重连、顶号先于旧会话退出:实体还在目标场景,不离场(保留格子与 AOI 关系),直接向新客户端重发入场基线。
    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
    const auto player = MakeFencedPlayer(kFenceSessionA, kGenA);
    const auto scene = PlaceInScene(player, kFenceScene);
    tlsEcs.actorRegistry.remove<Hex>(player);
    tlsEcs.actorRegistry.emplace<Hex>(player, 0, 0, 0);
    const uint64_t resendsBefore = PlayerSceneSystem::EntrySnapshotResendCount();

    EXPECT_EQ(EnterGameNode(FenceEnter(kFenceSessionB, kGenB, LOGIN_REPLACE, kFenceScene)),
              PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired);
    EXPECT_EQ(PlayerSceneSystem::EntrySnapshotResendCount(), resendsBefore) << "认领有结论之前不碰场景";
    ASSERT_NO_FATAL_FAILURE(CompleteReuseClaim());

    ASSERT_NO_FATAL_FAILURE(ExpectBoundTo(player, kFenceSessionB, kGenB));
    const auto *sceneComp = tlsEcs.actorRegistry.try_get<SceneEntityComp>(player);
    ASSERT_NE(sceneComp, nullptr);
    EXPECT_EQ(sceneComp->sceneEntity, scene);
    EXPECT_EQ(PlayerSceneSystem::EntrySnapshotResendCount(), resendsBefore + 1) << "换新客户端必须重发入场快照";
    EXPECT_TRUE(tlsEcs.actorRegistry.all_of<Hex>(player)) << "原地重发不离场,格子与邻居关注关系原样保留";

    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
}

TEST(EnterFenceEcs, DuplicateEnterIsIdempotent)
{
    // gate 补发同一条路由(同一会话、同一代次):两次都放行,登录态与绑定不变。
    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
    const auto player = MakeFencedPlayer(kFenceSessionB, kGenB);
    const auto scene = PlaceInScene(player, kFenceScene);
    const uint64_t sameBefore = FenceCount(ef::Verdict::kAdmitSameSession);

    EXPECT_EQ(EnterGameNode(FenceEnter(kFenceSessionB, kGenB, LOGIN_REPLACE, kFenceScene)),
              PlayerLifecycleSystem::EnterGameNodeOutcome::kEnteredExisting);
    EXPECT_EQ(EnterGameNode(FenceEnter(kFenceSessionB, kGenB, LOGIN_REPLACE, kFenceScene)),
              PlayerLifecycleSystem::EnterGameNodeOutcome::kEnteredExisting);

    EXPECT_EQ(FenceCount(ef::Verdict::kAdmitSameSession), sameBefore + 2);
    ASSERT_NO_FATAL_FAILURE(ExpectBoundTo(player, kFenceSessionB, kGenB));
    const auto *enterState = tlsEcs.actorRegistry.try_get<PlayerEnterGameStateComp>(player);
    ASSERT_NE(enterState, nullptr);
    EXPECT_EQ(enterState->enter_gs_type(), static_cast<uint32_t>(LOGIN_REPLACE));
    const auto *sceneComp = tlsEcs.actorRegistry.try_get<SceneEntityComp>(player);
    ASSERT_NE(sceneComp, nullptr);
    EXPECT_EQ(sceneComp->sceneEntity, scene) << "已在目标场景:HandleEnterScene 幂等早退";

    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
}

TEST(EnterFenceEcs, PendingSameSessionKeepsLoginType)
{
    // 同一会话在载入完成前先后到达"登录类型"与"0 型换图路由":合并而不是整体替换(§5.5)。
    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
    PlayerEnterContext login = FenceEnter(kFenceSessionA, kGenA, LOGIN_FIRST);
    login.homeZoneId = 1;
    ASSERT_EQ(EnterGameNode(login), PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired);
    ASSERT_NE(PendingEnter(), nullptr);
    const uint64_t lifecycle = PendingEnter()->fenceConfirm.lifecycle;

    PlayerEnterContext sceneChange = FenceEnter(kFenceSessionA, kGenA, LOGIN_NONE, kFenceScene);
    sceneChange.homeZoneId = 2;
    sceneChange.ownerEpoch = kFenceOwnerEpoch + 1;
    EXPECT_EQ(EnterGameNode(sceneChange), PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired);

    const PlayerEnterContext *pending = PendingEnter();
    ASSERT_NE(pending, nullptr);
    EXPECT_EQ(pending->enterInfo.enter_gs_type(), static_cast<uint32_t>(LOGIN_FIRST))
        << "新值为 0 时保留旧的登录类型,否则载入后不置登录态";
    EXPECT_EQ(pending->enterInfo.session_id(), kFenceSessionA);
    EXPECT_EQ(pending->enterInfo.scene_id(), kFenceScene) << "scene_id 取新值";
    EXPECT_EQ(pending->homeZoneId, 2u) << "home_zone 取新值";
    EXPECT_EQ(pending->ownerEpoch, kFenceOwnerEpoch + 1) << "owner_epoch 取新值";
    EXPECT_EQ(pending->loginGeneration, kGenA);
    EXPECT_EQ(pending->fenceConfirm.lifecycle, lifecycle) << "A2′ 状态原样沿用,载入仍是同一个";
    ASSERT_EQ(SessionMap().count(kFenceSessionA), 1u) << "同一会话不擦自己的预登记";
    EXPECT_EQ(SessionMap().at(kFenceSessionA), kExitPlayerId);

    // 新值非 0 时取新值。
    EXPECT_EQ(EnterGameNode(FenceEnter(kFenceSessionA, kGenA, LOGIN_RECONNECT)),
              PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired);
    ASSERT_NE(PendingEnter(), nullptr);
    EXPECT_EQ(PendingEnter()->enterInfo.enter_gs_type(), static_cast<uint32_t>(LOGIN_RECONNECT));

    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
}

TEST(EnterFenceEcs, EqualGenerationDifferentSessionRejected)
{
    // 代次相等、会话不同:违反"一登一号",只可能是并发冲突 —— 安全失败,两边都不动。
    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
    const auto player = MakeFencedPlayer(kFenceSessionB, kGenB);
    const uint64_t conflictBefore = FenceCount(ef::Verdict::kRejectConflict);

    EXPECT_EQ(EnterGameNode(FenceEnter(kFenceSessionA, kGenB)), PlayerLifecycleSystem::EnterGameNodeOutcome::kRejected);

    EXPECT_EQ(FenceCount(ef::Verdict::kRejectConflict), conflictBefore + 1);
    ASSERT_NO_FATAL_FAILURE(ExpectBoundTo(player, kFenceSessionB, kGenB));
    EXPECT_EQ(SessionMap().count(kFenceSessionA), 0u);

    // 载入中同样:待入场上下文这一处一样拦。
    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
    ASSERT_EQ(EnterGameNode(FenceEnter(kFenceSessionB, kGenB)), PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired);
    EXPECT_EQ(EnterGameNode(FenceEnter(kFenceSessionA, kGenB)), PlayerLifecycleSystem::EnterGameNodeOutcome::kRejected);
    ASSERT_NE(PendingEnter(), nullptr);
    EXPECT_EQ(PendingEnter()->enterInfo.session_id(), kFenceSessionB);
    EXPECT_EQ(SessionMap().count(kFenceSessionA), 0u);
    EXPECT_EQ(SessionMap().count(kFenceSessionB), 1u);

    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
}

TEST(EnterFenceEcs, UnversionedCannotDisplaceVersioned)
{
    // 当前有代次、请求没有(旧版 login 顶号 / 混版窗口)、会话不同:拒,不留默认放行的窗口(§6)。
    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
    const auto player = MakeFencedPlayer(kFenceSessionB, kGenB);
    const uint64_t unversionedBefore = FenceCount(ef::Verdict::kRejectUnversioned);

    EXPECT_EQ(EnterGameNode(FenceEnter(kFenceSessionA, 0)), PlayerLifecycleSystem::EnterGameNodeOutcome::kRejected);

    EXPECT_EQ(FenceCount(ef::Verdict::kRejectUnversioned), unversionedBefore + 1);
    ASSERT_NO_FATAL_FAILURE(ExpectBoundTo(player, kFenceSessionB, kGenB));
    EXPECT_EQ(SessionMap().count(kFenceSessionA), 0u);

    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
}

TEST(EnterFenceEcs, LegacyBothUnversionedKeepsOldBehavior)
{
    // 双方都没有代次(上游还没铸造):沿用旧行为 —— 后到者胜,并计 admit_legacy。
    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
    const auto player = MakeFencedPlayer(kFenceSessionA, 0); // 旧版实体:没有身份组件
    const uint64_t legacyBefore = FenceCount(ef::Verdict::kAdmitLegacy);

    EXPECT_EQ(EnterGameNode(FenceEnter(kFenceSessionB, 0)), PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired);
    ASSERT_NO_FATAL_FAILURE(CompleteReuseClaim());
    ASSERT_NO_FATAL_FAILURE(ExpectBoundTo(player, kFenceSessionB, 0));
    EXPECT_EQ(SessionMap().count(kFenceSessionA), 0u);

    EXPECT_EQ(EnterGameNode(FenceEnter(kFenceSessionA, 0)), PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired)
        << "旧行为:晚到的那一条照样接管";
    ASSERT_NO_FATAL_FAILURE(CompleteReuseClaim());
    ASSERT_NO_FATAL_FAILURE(ExpectBoundTo(player, kFenceSessionA, 0));
    EXPECT_EQ(SessionMap().count(kFenceSessionB), 0u);
    EXPECT_EQ(FenceCount(ef::Verdict::kAdmitLegacy), legacyBefore + 2);

    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
}

TEST(EnterFenceEcs, SameSessionLowerGenerationDoesNotLower)
{
    // 同一会话一律放行,但已放行的最高代次不得被拉低(实体与待入场两处)。
    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
    const auto player = MakeFencedPlayer(kFenceSessionB, kGenB);

    EXPECT_EQ(EnterGameNode(FenceEnter(kFenceSessionB, kGenA)), PlayerLifecycleSystem::EnterGameNodeOutcome::kEnteredExisting);
    ASSERT_NO_FATAL_FAILURE(ExpectBoundTo(player, kFenceSessionB, kGenB));
    EXPECT_EQ(EnterGameNode(FenceEnter(kFenceSessionB, 0)), PlayerLifecycleSystem::EnterGameNodeOutcome::kEnteredExisting);
    ASSERT_NO_FATAL_FAILURE(ExpectBoundTo(player, kFenceSessionB, kGenB));
    EXPECT_EQ(EnterGameNode(FenceEnter(kFenceSessionA, kGenA)), PlayerLifecycleSystem::EnterGameNodeOutcome::kRejected)
        << "代次没被拉低:更早的异会话入场仍被拒";

    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
    ASSERT_EQ(EnterGameNode(FenceEnter(kFenceSessionA, kGenA, LOGIN_FIRST)),
              PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired);
    EXPECT_EQ(EnterGameNode(FenceEnter(kFenceSessionA, 0, LOGIN_NONE)), PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired);
    ASSERT_NE(PendingEnter(), nullptr);
    EXPECT_EQ(PendingEnter()->loginGeneration, kGenA) << "待入场同一会话合并:代次取 max";
    EXPECT_EQ(EnterGameNode(FenceEnter(kFenceSessionOld, kGenOld)), PlayerLifecycleSystem::EnterGameNodeOutcome::kRejected);

    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
}

TEST(EnterFenceEcs, RemovePlayerSessionOnlyErasesOwnMapping)
{
    // gate 以同一 node_id 重启后会话序号从头发:玩家 Q 拿到了本玩家 P 旧会话的同号会话、映射已改成 Q。
    // P 的任何擦除都不得擦掉 Q 的在线映射(§5.6)。
    constexpr SessionId kShared = kFenceSessionA;

    // ① RemovePlayerSession(实体):快照里的旧号已属于 Q。
    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
    auto player = MakeFencedPlayer(kShared, kGenA);
    SessionMap()[kShared] = kFenceOtherPlayerId;
    PlayerLifecycleSystem::RemovePlayerSession(player);
    EXPECT_EQ(tlsEcs.actorRegistry.get<PlayerSessionSnapshotComp>(player).gate_session_id(), kInvalidSessionId)
        << "自己的快照照样摘";
    ASSERT_EQ(SessionMap().count(kShared), 1u);
    EXPECT_EQ(SessionMap().at(kShared), kFenceOtherPlayerId) << "Q 的映射还在";

    // ② 判据本身。
    EXPECT_FALSE(PlayerLifecycleSystem::EraseSessionMappingIfOwned(kShared, kExitPlayerId));
    EXPECT_FALSE(PlayerLifecycleSystem::EraseSessionMappingIfOwned(kFenceSessionB, kExitPlayerId)) << "没有映射";
    EXPECT_TRUE(PlayerLifecycleSystem::EraseSessionMappingIfOwned(kShared, kFenceOtherPlayerId));
    EXPECT_EQ(SessionMap().count(kShared), 0u);

    // ③ P 经新会话重登通过栅栏:入口第 2 步摘旧会话时不擦 Q。
    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
    player = MakeFencedPlayer(kShared, kGenA);
    SessionMap()[kShared] = kFenceOtherPlayerId;
    EXPECT_EQ(EnterGameNode(FenceEnter(kFenceSessionB, kGenB)), PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired);
    ASSERT_NO_FATAL_FAILURE(CompleteReuseClaim());
    ASSERT_NO_FATAL_FAILURE(ExpectBoundTo(player, kFenceSessionB, kGenB));
    ASSERT_EQ(SessionMap().count(kShared), 1u);
    EXPECT_EQ(SessionMap().at(kShared), kFenceOtherPlayerId);

    // ④ EnterScene 第 1 步换会话时(快照里还挂着旧号)同样只擦自己的。
    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
    player = MakeFencedPlayer(kShared, kGenA);
    SessionMap()[kShared] = kFenceOtherPlayerId;
    EXPECT_TRUE(PlayerLifecycleSystem::EnterScene(player, FenceEnter(kFenceSessionB, kGenB)));
    ASSERT_NO_FATAL_FAILURE(ExpectBoundTo(player, kFenceSessionB, kGenB));
    EXPECT_EQ(SessionMap().at(kShared), kFenceOtherPlayerId);

    // ⑤ 载入在途时覆盖待入场上下文:上一次的预登记号已属于 Q,不擦。
    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
    ASSERT_EQ(EnterGameNode(FenceEnter(kShared, kGenA)), PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired);
    SessionMap()[kShared] = kFenceOtherPlayerId;
    ASSERT_EQ(EnterGameNode(FenceEnter(kFenceSessionB, kGenB)), PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired);
    EXPECT_EQ(SessionMap().at(kShared), kFenceOtherPlayerId);
    EXPECT_EQ(SessionMap().at(kFenceSessionB), kExitPlayerId);

    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
}

TEST(EnterFenceEcs, AbandonedLoadOnlyErasesOwnMapping)
{
    // 载入放弃的路径(RedisError、A2′ 重发耗尽 → 拒建实体)与载入回调的"会话已取消"判据,同样只认属于自己的映射。
    constexpr SessionId kShared = kFenceSessionA;

    // ① 存储错误。
    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
    ASSERT_EQ(EnterGameNode(FenceEnter(kShared, kGenA)), PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired);
    SessionMap()[kShared] = kFenceOtherPlayerId;
    PlayerLifecycleSystem::HandlePlayerAsyncLoadFailed(kExitPlayerId, PlayerLoadFailureReason::kStoreError);
    EXPECT_EQ(PendingEnter(), nullptr);
    EXPECT_EQ(SessionMap().at(kShared), kFenceOtherPlayerId);

    // ② A2′ 重发耗尽(RefuseEntryOnFenceConfirm;截止拒绝走的是同一个函数)。
    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
    ASSERT_EQ(EnterGameNode(FenceEnter(kShared, kGenA)), PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired);
    SessionMap()[kShared] = kFenceOtherPlayerId;
    // 入口已发过首发(宿主没有 Redis,失败等重发)。重发只在条目自己的重试时刻之后发生(重连补发已删,R14),
    // 合成时刻的取法同 ExitReleaseEcs.FailingClearKeepsTheLoadThenRefusesWhenExhausted。
    for (uint32_t i = 1; i < erm::kFenceConfirmMaxAttempts; ++i)
    {
        PlayerLifecycleSystem::RetryFenceConfirms(erm::Clock::now() + erm::FenceConfirmRetryDelay(i));
    }
    EXPECT_EQ(PendingEnter(), nullptr) << "重发耗尽:拒建实体";
    EXPECT_EQ(SessionMap().at(kShared), kFenceOtherPlayerId);

    // ③ 载入回调:预登记号已被 Q 占用 = 这次载入作废(§5.4),不建实体、不碰 Q 的映射。
    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
    ASSERT_EQ(EnterGameNode(FenceEnter(kShared, kGenA)), PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired);
    PlayerLifecycleSystem::GetPendingEnterMap().at(kExitPlayerId).fenceConfirm.phase = erm::FenceConfirmPhase::kConfirmed;
    SessionMap()[kShared] = kFenceOtherPlayerId;
    PlayerLifecycleSystem::HandlePlayerAsyncLoaded(kExitPlayerId, PlayerAllData{});
    EXPECT_EQ(PendingEnter(), nullptr);
    EXPECT_EQ(tlsEcs.playerList.count(kExitPlayerId), 0u) << "不建实体";
    EXPECT_EQ(SessionMap().at(kShared), kFenceOtherPlayerId);

    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
}

TEST(EnterFenceEcs, BindRecheckRejectsStaleContext)
{
    // EnterScene 的绑定时复核(§5.4):绕过入口直接拿陈旧上下文调 EnterScene,同样什么都不碰 —— 排在取消退出之前。
    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
    const auto player = MakeExitingPlayer(kFenceSessionB, kFenceSessionB);
    auto &identity = tlsEcs.actorRegistry.emplace<PlayerLoginIdentityComp>(player);
    identity.sessionId = kFenceSessionB;
    identity.loginGeneration = kGenB;
    const auto before = enter_fence_stats::Read();

    EXPECT_FALSE(PlayerLifecycleSystem::EnterScene(player, FenceEnter(kFenceSessionA, kGenA)));

    const auto after = enter_fence_stats::Read();
    EXPECT_EQ(after.bindRejected, before.bindRejected + 1);
    EXPECT_TRUE(after.verdicts == before.verdicts) << "入口计数只由 HandleEnterGameNode 记";
    EXPECT_TRUE(tlsEcs.actorRegistry.any_of<UnregisterPlayer>(player)) << "没有取消退出";
    EXPECT_TRUE(tlsEcs.actorRegistry.any_of<PlayerExitIntentComp>(player));
    ASSERT_NO_FATAL_FAILURE(ExpectBoundTo(player, kFenceSessionB, kGenB));
    EXPECT_EQ(SessionMap().count(kFenceSessionA), 0u);

    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
}

TEST(EnterFenceEcs, StaleEnterDoesNotSupersedeRelocateEntry)
{
    // §5.1 第 3 处:排空把他改派出去、实体已销毁,本节点上只剩改派待确认条目记着他。陈旧的异会话入场不得把条目
    // 误结成 superseded(那会让本该核实后踢线的玩家不被踢);更新的入场照常接管并结清条目。
    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
    PlayerStoreDirectFixture store;
    const auto player = MakeOnlinePlayer(kSessionAtExit);
    tlsEcs.actorRegistry.emplace<PlayerOwnerEpochComp>(player).epoch = kFenceOwnerEpoch;
    auto &identity = tlsEcs.actorRegistry.emplace<PlayerLoginIdentityComp>(player);
    identity.sessionId = kSessionAtExit;
    identity.loginGeneration = kGenA;
    const auto scene = PlaceInScene(player, kRelocateSourceScene);
    ASSERT_TRUE(MarkPersisted(player)); // 最后做:快照要与退出时再 marshal 出来的那一份逐字节相同
    ASSERT_TRUE(SeedCurrentPlayerStore(player));
    ASSERT_EQ(PlayerLifecycleSystem::BeginSceneDrain(scene), 1u);
    ASSERT_NO_FATAL_FAILURE(CommitPendingExit(store, player));
    ASSERT_FALSE(tlsEcs.actorRegistry.valid(player)) << "SQL释放已提交，退出实体已销毁";
    const auto entry = PlayerLifecycleSystem::PeekRelocateConfirm(kExitPlayerId);
    ASSERT_TRUE(entry.has_value());
    EXPECT_EQ(entry->sessionId, kSessionAtExit);
    EXPECT_EQ(entry->loginGeneration, kGenA) << "登记时从实体的登录身份抄下代次";

    // 只读判定不改任何状态、不计数。
    const auto before = enter_fence_stats::Read();
    EXPECT_EQ(PlayerLifecycleSystem::JudgeEnter(kExitPlayerId, kNewerSession, kGenOld, /*gateInstanceId=*/{}),
              ef::Verdict::kRejectStale);
    EXPECT_TRUE(enter_fence_stats::Read() == before);

    EXPECT_EQ(EnterGameNode(FenceEnter(kNewerSession, kGenOld)), PlayerLifecycleSystem::EnterGameNodeOutcome::kRejected);
    const auto kept = PlayerLifecycleSystem::PeekRelocateConfirm(kExitPlayerId);
    ASSERT_TRUE(kept.has_value()) << "条目没有被误结清";
    EXPECT_EQ(kept->seq, entry->seq);
    EXPECT_EQ(kept->phase, entry->phase);
    EXPECT_EQ(PendingEnter(), nullptr);
    EXPECT_EQ(SessionMap().count(kNewerSession), 0u);
    EXPECT_EQ(enter_fence_stats::Read().verdicts[static_cast<std::size_t>(ef::Verdict::kRejectStale)],
              before.verdicts[static_cast<std::size_t>(ef::Verdict::kRejectStale)] + 1);

    EXPECT_EQ(EnterGameNode(FenceEnter(kNewerSession, kGenB)), PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired);
    EXPECT_FALSE(PlayerLifecycleSystem::PeekRelocateConfirm(kExitPlayerId).has_value())
        << "更新的异会话入场:玩家已重登,条目按 superseded 结清";
    ASSERT_NE(PendingEnter(), nullptr);
    EXPECT_EQ(PendingEnter()->enterInfo.session_id(), kNewerSession);
    EXPECT_EQ(PendingEnter()->loginGeneration, kGenB);

    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
}

// ============================================================================
// 复用实体之前先认领(docs/design/player-save-direct-commit.md §9 第 13 条、location-release-binding.md §17.9 第 7 条)。
// 换了客户端来复用本节点上的实体时,以新登录的代次 E 认领一次(claim_seq 加 1):在途的判死释放比较并写落空,
// 无资格撤销的围写只动比 E−1 旧的行。认领在途时的存盘压着,认领被拒当场不存盘销毁,玩家重登从库里载入。
// ============================================================================
namespace
{
constexpr uint64_t kReuseEpoch = kDirectEpoch + 1; // 新登录的路由代次:铸造越过实体手里的

// 已认领、在线的实体(MakeClaimedPlayer),登录身份是 (kSessionAtExit, kGenA);新客户端走 kFenceSessionB、代次 kGenB。
entt::entity MakeReusablePlayer()
{
    const auto player = MakeClaimedPlayer();
    auto &identity = tlsEcs.actorRegistry.emplace<PlayerLoginIdentityComp>(player);
    identity.sessionId = kSessionAtExit;
    identity.loginGeneration = kGenA;
    return player;
}

PlayerEnterContext ReuseEnter()
{
    PlayerEnterContext ctx = FenceEnter(kFenceSessionB, kGenB);
    ctx.ownerEpoch = kReuseEpoch;
    return ctx;
}

playerstore::LoadAndClaimResponse ClaimResponse(playerstore::LoadAndClaimResult result, uint64_t rowOwnerEpoch)
{
    playerstore::LoadAndClaimResponse response;
    response.set_result(result);
    response.set_storage_id(1);
    response.set_owner_epoch(rowOwnerEpoch);
    response.set_save_seq(kClaimedSeq);
    response.set_schema_gen(persist_schema::kPersistSchemaGen);
    return response;
}

// 入场登记铸的交接资格原文(handoff_sql_barrier::ParseFence 的格式,持有中);nonce 不同就是不同的一份。
std::string HeldFence(uint64_t ownerEpoch, char nonce)
{
    return std::to_string(ownerEpoch) + "|explicit-test-scene|" + std::to_string(kFixtureAdmissionGeneration) + "|" +
        std::string(32, 'a') + "|H|" + std::string(32, nonce);
}
} // namespace

TEST(ReuseClaimEcs, NewClientReusesTheEntityOnlyAfterTheClaim)
{
    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
    PlayerStoreDirectFixture f;
    const auto player = MakeReusablePlayer();

    ASSERT_EQ(EnterGameNode(ReuseEnter()), PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired);
    EXPECT_TRUE(PlayerLifecycleSystem::IsReuseEntryPendingForSession(kExitPlayerId, kFenceSessionB));
    EXPECT_FALSE(PlayerLifecycleSystem::IsReuseEntryPendingForSession(kExitPlayerId, kSessionAtExit));
    ASSERT_EQ(SessionMap().count(kFenceSessionB), 1u) << "与载入同一形态:预登记会话";
    EXPECT_EQ(tlsEcs.actorRegistry.get<PlayerOwnerEpochComp>(player).epoch, kDirectEpoch) << "认领有结论之前不采纳新代次";

    PlayerLifecycleSystem::RequestPlayerLoad(kExitPlayerId);
    ASSERT_EQ(1u, f.sentClaims.size());
    EXPECT_EQ(kReuseEpoch, f.sentClaims.front().request.owner_epoch()) << "以新登录的代次认领";

    // 认领在途时的存盘压着:按旧代次发出去会被刚认领的写权行拒掉。
    TouchHotRow(player);
    ASSERT_TRUE(PlayerLifecycleSystem::SavePlayer(player));
    EXPECT_TRUE(f.sent.empty());

    f.ReplyClaim(ClaimResponse(playerstore::LOAD_AND_CLAIM_CLAIMED, kReuseEpoch));

    ASSERT_NO_FATAL_FAILURE(ExpectBoundTo(player, kFenceSessionB, kGenB));
    EXPECT_EQ(tlsEcs.actorRegistry.get<PlayerOwnerEpochComp>(player).epoch, kReuseEpoch);
    EXPECT_EQ(PendingEnter(), nullptr);
    EXPECT_FALSE(PlayerLifecycleSystem::IsReuseEntryPendingForSession(kExitPlayerId, kFenceSessionB));
    ASSERT_FALSE(f.sent.empty()) << "压着的存盘放行";
    EXPECT_EQ(kReuseEpoch, f.sent.front().request.owner_epoch());
}

// 玩家域 Redis 回退过(存盘直连规格 §9 第 8 条第三款同一类故障),同落点重连不铸造,路由带来的代次低于实体已采纳的:
// 按实体的代次认领。按路由的低代次认领会被实体自己的写权行回 STALE_OWNER,合法的持有者反被当成被废黜的不存盘销毁。
TEST(ReuseClaimEcs, RouteEpochBelowTheEntityClaimsAtTheEntityEpoch)
{
    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
    PlayerStoreDirectFixture f;
    const auto player = MakeReusablePlayer();
    PlayerEnterContext ctx = ReuseEnter();
    ctx.ownerEpoch = kDirectEpoch - 1;

    ASSERT_EQ(EnterGameNode(ctx), PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired);
    PlayerLifecycleSystem::RequestPlayerLoad(kExitPlayerId);
    ASSERT_EQ(1u, f.sentClaims.size());
    EXPECT_EQ(kDirectEpoch, f.sentClaims.front().request.owner_epoch()) << "不低于实体已采纳的代次";

    f.ReplyClaim(ClaimResponse(playerstore::LOAD_AND_CLAIM_CLAIMED, kDirectEpoch));

    ASSERT_NO_FATAL_FAILURE(ExpectBoundTo(player, kFenceSessionB, kGenB));
    EXPECT_EQ(tlsEcs.actorRegistry.get<PlayerOwnerEpochComp>(player).epoch, kDirectEpoch) << "低的路由代次不采纳";
}

TEST(ReuseClaimEcs, RefusedClaimDestroysTheReusedEntityWithoutSaving)
{
    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
    PlayerStoreDirectFixture f;
    StoreObservedReportCapture capture;
    const auto player = MakeReusablePlayer();
    ASSERT_EQ(EnterGameNode(ReuseEnter()), PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired);
    PlayerLifecycleSystem::RequestPlayerLoad(kExitPlayerId);
    TouchHotRow(player);
    ASSERT_TRUE(PlayerLifecycleSystem::SavePlayer(player));

    // 判死释放先落地:写权行已是 (E+1, 无人持有),这个实体被废黜了。
    f.ReplyClaim(ClaimResponse(playerstore::LOAD_AND_CLAIM_STALE_OWNER, kReuseEpoch + 1));

    EXPECT_FALSE(tlsEcs.actorRegistry.valid(player)) << "被废黜:不存盘销毁";
    EXPECT_EQ(tlsEcs.playerList.count(kExitPlayerId), 0u);
    EXPECT_TRUE(f.sent.empty()) << "压着的存盘作废";
    EXPECT_EQ(PendingEnter(), nullptr) << "这次入场失败";
    EXPECT_EQ(SessionMap().count(kFenceSessionB), 0u);
    ASSERT_EQ(1u, capture.reports.size());
    EXPECT_EQ(kReuseEpoch + 1, capture.reports.back().second) << "报给 scene_manager,玩家重登时铸造越过它";
}

// 等认领期间又来一条代次高出 2 以上的路由:他在别处玩过又被派回来,旧实体按旧状态丢弃、从库里重载。它压着等认领的那份存盘必须
// 跟着作废:认领成功之后才发,带的是认领的新代次,写权行不会拒,别处的进度就被这份旧快照盖掉(回档)。
TEST(ReuseClaimEcs, HeldSaveOfAnEntityDiscardedByANewerRouteIsNeverSent)
{
    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
    PlayerStoreDirectFixture f;
    const auto player = MakeReusablePlayer();
    ASSERT_EQ(EnterGameNode(ReuseEnter()), PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired);
    PlayerLifecycleSystem::RequestPlayerLoad(kExitPlayerId);
    TouchHotRow(player);
    ASSERT_TRUE(PlayerLifecycleSystem::SavePlayer(player));
    ASSERT_TRUE(f.sent.empty()) << "认领在途:压着";

    PlayerEnterContext newer = FenceEnter(kNewerSession, kGenB + 1);
    newer.ownerEpoch = kReuseEpoch + 2;
    ASSERT_EQ(EnterGameNode(newer), PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired);
    EXPECT_FALSE(tlsEcs.actorRegistry.valid(player)) << "旧状态:丢弃重载";
    EXPECT_FALSE(PlayerLifecycleSystem::PlayerStore().HasUnsettled(kExitPlayerId)) << "压着的存盘跟着作废";
    PlayerLifecycleSystem::RequestPlayerLoad(kExitPlayerId);

    // 别处认领过:上一条路由的代次被拒,立刻换新路由的代次再认领。
    f.ReplyClaim(ClaimResponse(playerstore::LOAD_AND_CLAIM_STALE_OWNER, kReuseEpoch + 1));
    ASSERT_EQ(1u, f.sentClaims.size());
    EXPECT_EQ(newer.ownerEpoch, f.sentClaims.front().request.owner_epoch());
    f.ReplyClaim(ClaimResponse(playerstore::LOAD_AND_CLAIM_CLAIMED, newer.ownerEpoch));
    EXPECT_TRUE(f.sent.empty()) << "旧实体的快照不能带着新代次写进库";
}

TEST(ReuseClaimEcs, ClaimWithoutAUsableResultKeepsTheEntityAndResaves)
{
    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
    PlayerStoreDirectFixture f;
    const auto player = MakeReusablePlayer();
    ASSERT_EQ(EnterGameNode(ReuseEnter()), PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired);

    // 认领没有可用的结果(行坏了、组不出请求):也许已经落地,也许没有。结果未知的走不到这里,
    // 实体在时存盘状态机一直重试到有结论(PlayerStoreClientTest.ClaimWhoseOutcomeIsRequiredKeepsRetryingPastTheBudget)。
    PlayerLifecycleSystem::HandlePlayerStoreClaimed(kExitPlayerId, nullptr);

    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player)) << "实体保持复用之前的样子";
    EXPECT_EQ(tlsEcs.actorRegistry.get<PlayerOwnerEpochComp>(player).epoch, kDirectEpoch) << "不采纳没有结论的代次";
    EXPECT_EQ(PendingEnter(), nullptr) << "这次入场失败";
    EXPECT_EQ(SessionMap().count(kFenceSessionB), 0u);
    ASSERT_EQ(1u, f.sent.size()) << "补存一笔核对写权";
    EXPECT_EQ(kDirectEpoch, f.sent.front().request.owner_epoch());
    EXPECT_FALSE(f.sent.front().request.release());

    // 认领其实落地了:旧代次的这一笔被拒,按被废黜处置。
    f.Reply(playerstore::SAVE_PLAYER_STALE_OWNER, kReuseEpoch, kClaimedSeq);
    EXPECT_FALSE(tlsEcs.actorRegistry.valid(player));
}

TEST(ReuseClaimEcs, ExitCommittedDuringTheClaimLeavesTheEntityToTheClaim)
{
    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
    PlayerStoreDirectFixture f;
    const auto player = MakeReusablePlayer();
    PlayerLifecycleSystem::HandleExitGameNode(player, ExitCause::kClientDisconnect);
    ASSERT_EQ(1u, f.sent.size());
    ASSERT_TRUE(f.sent.front().request.release());
    const uint64_t exitSeq = f.sent.front().request.save_seq();

    // 断线重连在退出存盘在途时到达:复用之前先认领,认领等退出存盘落定。
    ASSERT_EQ(EnterGameNode(ReuseEnter()), PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired);
    PlayerLifecycleSystem::RequestPlayerLoad(kExitPlayerId);
    EXPECT_TRUE(f.sentClaims.empty());

    f.Reply(playerstore::SAVE_PLAYER_COMMITTED, kDirectEpoch, exitSeq);
    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player)) << "退出存盘落地了,但复用在等认领:实体留给认领的结论";
    EXPECT_TRUE(tlsEcs.actorRegistry.any_of<UnregisterPlayer>(player));
    ASSERT_EQ(1u, f.sentClaims.size()) << "存盘落定之后才认领";

    f.ReplyClaim(ClaimResponse(playerstore::LOAD_AND_CLAIM_CLAIMED, kReuseEpoch));

    ASSERT_NO_FATAL_FAILURE(ExpectBoundTo(player, kFenceSessionB, kGenB));
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<UnregisterPlayer>(player)) << "复用取消了退出";
    for (const auto &sent : f.sent)
    {
        EXPECT_EQ(kReuseEpoch, sent.request.owner_epoch());
        EXPECT_FALSE(sent.request.release());
    }
}

TEST(ReuseClaimEcs, SaveRejectedDuringTheClaimLeavesTheEntityToTheClaim)
{
    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
    PlayerStoreDirectFixture f;
    const auto player = MakeReusablePlayer();
    TouchHotRow(player);
    ASSERT_TRUE(PlayerLifecycleSystem::SavePlayer(player));
    ASSERT_EQ(1u, f.sent.size());

    ASSERT_EQ(EnterGameNode(ReuseEnter()), PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired);
    PlayerLifecycleSystem::RequestPlayerLoad(kExitPlayerId);
    EXPECT_TRUE(f.sentClaims.empty()) << "认领等在途存盘落定";

    // 在途那笔撞上了无资格撤销的围写(写权行已是 (E, 无人持有)):被拒。以 E 认领照样成功。
    f.Reply(playerstore::SAVE_PLAYER_STALE_OWNER, kReuseEpoch, kClaimedSeq);
    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player)) << "被拒的存盘留给认领定夺,不当场按被废黜销毁";

    ASSERT_EQ(1u, f.sentClaims.size());
    f.ReplyClaim(ClaimResponse(playerstore::LOAD_AND_CLAIM_CLAIMED, kReuseEpoch));
    ASSERT_NO_FATAL_FAILURE(ExpectBoundTo(player, kFenceSessionB, kGenB));
    EXPECT_EQ(tlsEcs.actorRegistry.get<PlayerOwnerEpochComp>(player).epoch, kReuseEpoch);

    // 内存里的进度还在,下一笔按新代次写进去。
    ASSERT_TRUE(PlayerLifecycleSystem::SavePlayer(player));
    ASSERT_FALSE(f.sent.empty());
    EXPECT_EQ(kReuseEpoch, f.sent.back().request.owner_epoch());
}

// 同上,拒的原因换成内容(超预算):退出中的实体平时当场不存盘丢弃,等认领期间也留给认领。
TEST(ReuseClaimEcs, ExitSaveRefusedForItsContentDuringTheClaimLeavesTheEntityToTheClaim)
{
    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
    PlayerStoreDirectFixture f;
    const auto player = MakeReusablePlayer();
    PlayerLifecycleSystem::HandleExitGameNode(player, ExitCause::kClientDisconnect);
    ASSERT_EQ(1u, f.sent.size());

    ASSERT_EQ(EnterGameNode(ReuseEnter()), PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired);
    PlayerLifecycleSystem::RequestPlayerLoad(kExitPlayerId);
    f.Reply(playerstore::SAVE_PLAYER_TOO_LARGE);
    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player)) << "不当场丢弃";

    ASSERT_EQ(1u, f.sentClaims.size());
    f.ReplyClaim(ClaimResponse(playerstore::LOAD_AND_CLAIM_CLAIMED, kReuseEpoch));
    ASSERT_NO_FATAL_FAILURE(ExpectBoundTo(player, kFenceSessionB, kGenB));
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<UnregisterPlayer>(player)) << "复用取消了退出,之后照常再存";
}

// 旧登录的跨节点传送还没有结果(冻结着,标记已发出)时新客户端来复用:入场登记已经作废了旧的交接资格,旧传送在发起认领时就结束。
// 实体拿着旧资格等认领的话,这次传送注定没有结果,冻满上限就把实体不存盘销毁,认领成功也没有实体可复用。
TEST(ReuseClaimEcs, PendingTravelOfTheOldLoginEndsWhenTheClaimStarts)
{
    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
    PlayerStoreDirectFixture f;
    const auto player = MakeReusablePlayer();
    auto &registry = tlsEcs.actorRegistry;
    registry.get<PlayerOwnerEpochComp>(player).handoffFence = HeldFence(kDirectEpoch, 'b');
    AttachHandoff(player, /*correlationId=*/0);
    const auto frozenAt = tfc::Clock::now();
    registry.get<PlayerTravelHandoffComp>(player).holderFence = HeldFence(kDirectEpoch, 'b');
    registry.get<PlayerTravelHandoffComp>(player).frozenAtSteady = frozenAt;

    PlayerEnterContext ctx = ReuseEnter();
    ctx.ownerEpoch = kDirectEpoch; // 同落点重连不铸造,代次不变;更大的代次会在第 3 步把交接中的实体销毁重载
    ctx.handoffFence = HeldFence(kDirectEpoch, 'c');
    ASSERT_EQ(EnterGameNode(ctx), PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired);
    EXPECT_FALSE((registry.any_of<PlayerTravelHandoffComp, PlayerFrozenComp>(player)));
    EXPECT_EQ(registry.get<PlayerOwnerEpochComp>(player).handoffFence, ctx.handoffFence);

    PlayerLifecycleSystem::EnforceTravelFreezeCaps(frozenAt + tfc::kFreezeCap);
    ASSERT_TRUE(registry.valid(player)) << "认领等多久,旧传送的冻结上限都不再碰它";

    PlayerLifecycleSystem::RequestPlayerLoad(kExitPlayerId);
    f.ReplyClaim(ClaimResponse(playerstore::LOAD_AND_CLAIM_CLAIMED, kDirectEpoch));
    ASSERT_NO_FATAL_FAILURE(ExpectBoundTo(player, kFenceSessionB, kGenB));
}

// 入场在等认领期间被取消(客户端又断了),认领成功:实体留下,登记是这一次的,代次是认领的。登记要是还停在上一次登录,补存提交了
// 也记不上提交证据,资产、结算、收件箱的确认就一直等不到。
TEST(ReuseClaimEcs, CancelledEntryKeepsTheNewRegistrationAndRecordsCommitEvidence)
{
    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
    PlayerStoreDirectFixture f;
    const auto player = MakeReusablePlayer();
    auto &registry = tlsEcs.actorRegistry;
    registry.emplace<PlayerRoleAdmissionComp>(player, kFixtureAdmissionGeneration, kFixtureOwnerRevision - 1);

    PlayerEnterContext ctx = ReuseEnter();
    ctx.handoffFence = HeldFence(kReuseEpoch, 'c');
    ASSERT_EQ(EnterGameNode(ctx), PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired);
    PlayerLifecycleSystem::RequestPlayerLoad(kExitPlayerId);
    SessionMap().erase(kFenceSessionB); // ExitGame 在载入期间到达时只擦预登记
    f.ReplyClaim(ClaimResponse(playerstore::LOAD_AND_CLAIM_CLAIMED, kReuseEpoch));

    ASSERT_TRUE(registry.valid(player));
    EXPECT_EQ(PendingEnter(), nullptr) << "这次入场作废";
    EXPECT_EQ(registry.get<PlayerOwnerEpochComp>(player).epoch, kReuseEpoch);
    EXPECT_EQ(registry.get<PlayerOwnerEpochComp>(player).handoffFence, ctx.handoffFence);

    ASSERT_EQ(1u, f.sent.size()) << "补存一笔核对写权";
    f.Reply(playerstore::SAVE_PLAYER_COMMITTED, kReuseEpoch, f.sent.front().request.save_seq());
    const auto *snapshot = registry.try_get<PlayerLastPersistedSnapshotComp>(player);
    ASSERT_NE(snapshot, nullptr);
    EXPECT_TRUE(snapshot->IsCommittedForOwner(kReuseEpoch));
}

// 等认领期间,这次登录的世代被取代了(同节点又来一次入场,SQL 已确认,栅栏登记没做成;scene-enter-chain-residuals.md §16.5)。
// 退出先只挂上,存盘压着;认领成功后放弃这次入场,补存一笔带释放的,退出借它的落地收尾。
TEST(ReuseClaimEcs, SupersededDuringTheClaimAbandonsTheEntryAndExits)
{
    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
    PlayerStoreDirectFixture f;
    const auto player = MakeReusablePlayer();
    ASSERT_EQ(EnterGameNode(ReuseEnter()), PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired);
    PlayerLifecycleSystem::RequestPlayerLoad(kExitPlayerId);
    ASSERT_EQ(1u, f.sentClaims.size());

    constexpr uint64_t kSupersedingGeneration = kFixtureAdmissionGeneration + 1;
    RoleAdmissionSystem::Dependencies dependencies;
    auto &identity = dependencies.confirmedAdmissions.emplace_back();
    identity.set_player_id(kExitPlayerId);
    identity.set_generation(kSupersedingGeneration);
    identity.set_owner_revision(kFixtureOwnerRevision);
    identity.set_scene_instance_id("explicit-test-scene");
    const RoleAdmissionSystem::ScopedDependencies superseded(std::move(dependencies));
    PlayerLifecycleSystem::RetireSupersededHolder(kExitPlayerId, kSupersedingGeneration);
    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player)) << "实体留给认领的结论";
    EXPECT_TRUE(tlsEcs.actorRegistry.any_of<UnregisterPlayer>(player));
    EXPECT_TRUE(f.sent.empty()) << "退出存盘压着等认领";

    f.ReplyClaim(ClaimResponse(playerstore::LOAD_AND_CLAIM_CLAIMED, kReuseEpoch));
    EXPECT_EQ(PendingEnter(), nullptr) << "世代已不可激活:这次入场作废";
    EXPECT_EQ(SessionMap().count(kFenceSessionB), 0u);
    ASSERT_NO_FATAL_FAILURE(CommitPendingExit(f, player));
    EXPECT_FALSE(tlsEcs.actorRegistry.valid(player)) << "退出借补存的落地收尾,不留僵尸";
    EXPECT_EQ(tlsEcs.playerList.count(kExitPlayerId), 0u);
}

// 等认领期间不换图。服务器替离线托管的角色换图时不看有没有活会话:他刚登录回来,登录之前替他发的组队跟随请求得到「目标在别的节点」
// 的应答,就会在这里起交接。实体手里已经是新登录的资格,入场不会把它当旧传送作废,玩家进来就一直冻着。
TEST(ReuseClaimEcs, SceneChangesAreRefusedUntilTheEntry)
{
    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
    ScopedFakeSceneManagerNode sceneManager; // 自带 EventLoop,要先于存盘夹具构造
    PlayerStoreDirectFixture f;
    TestLocalNodeInfo().set_zone_id(kReplyTestZone);
    const auto player = MakeReusablePlayer();
    PlayerLifecycleSystem::HandleClientConnectionLost(player);
    ASSERT_TRUE(tlsEcs.actorRegistry.any_of<PlayerConnectionLostComp>(player));
    const auto lostAt = tlsEcs.actorRegistry.get<PlayerConnectionLostComp>(player).lostAt;
    const uint64_t now = TimeSystem::NowSecondsUTC();
    AfkHostingSystem::ApplyProbeResult(kExitPlayerId, lostAt, false, true, std::to_string(now + 3600), now);

    PlayerEnterContext ctx = ReuseEnter();
    ctx.ownerEpoch = kDirectEpoch;
    ctx.handoffFence = HeldFence(kDirectEpoch, 'c');
    ASSERT_EQ(EnterGameNode(ctx), PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired);
    ASSERT_TRUE(PlayerLifecycleSystem::OfflineHostedIdentity(player)) << "前提:入场之前仍是离线托管";

    EXPECT_TRUE(PlayerLifecycleSystem::IsSceneChangeBusy(player));
    EXPECT_NE(PlayerLifecycleSystem::StartTravelHandoff(player, kReplyTestZone, /*sceneId=*/4321, /*sceneConfigId=*/0,
                                                        PlayerLifecycleSystem::TravelInitiator::kServer),
              static_cast<uint32_t>(kSuccess));
    EXPECT_FALSE((tlsEcs.actorRegistry.any_of<PlayerTravelHandoffComp, PlayerFrozenComp>(player)));

    sceneManager.Disconnect(); // 入场之后的组队检查不得发出真实请求
    PlayerLifecycleSystem::RequestPlayerLoad(kExitPlayerId);
    f.ReplyClaim(ClaimResponse(playerstore::LOAD_AND_CLAIM_CLAIMED, kDirectEpoch));
    ASSERT_NO_FATAL_FAILURE(ExpectBoundTo(player, kFenceSessionB, kGenB));
    EXPECT_FALSE(PlayerLifecycleSystem::IsSceneChangeBusy(player));
}

// 存盘服务停着,认领一直没有结论:过了载入的 30 秒预算也不放弃(生产接线的 claimOutcomeRequired),服务恢复后照常入场。
TEST(ReuseClaimEcs, UnknownOutcomePastTheLoadBudgetKeepsTheEntryWaiting)
{
    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
    PlayerStoreDirectFixture f;
    const auto player = MakeReusablePlayer();
    ASSERT_EQ(EnterGameNode(ReuseEnter()), PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired);
    PlayerLifecycleSystem::RequestPlayerLoad(kExitPlayerId);
    ASSERT_EQ(1u, f.sentClaims.size());

    f.clockOffset = std::chrono::minutes(5);
    auto lost = std::move(f.sentClaims.front());
    f.sentClaims.pop_front();
    lost.done(false, nullptr); // 回包丢了
    ASSERT_NE(PendingEnter(), nullptr) << "入场还在等";
    EXPECT_TRUE(f.sent.empty()) << "没有按放弃处置";

    ASSERT_EQ(1u, f.timers.size());
    const auto retry = std::move(f.timers.front());
    f.timers.clear();
    retry();
    ASSERT_EQ(1u, f.sentClaims.size());
    EXPECT_EQ(kReuseEpoch, f.sentClaims.front().request.owner_epoch()) << "同一个代次";

    f.ReplyClaim(ClaimResponse(playerstore::LOAD_AND_CLAIM_CLAIMED, kReuseEpoch));
    ASSERT_NO_FATAL_FAILURE(ExpectBoundTo(player, kFenceSessionB, kGenB));
}

// ============================================================================
// 17. MirrorCreateInFlight —— 镜像 CreateScene 在途标记(PlayerMirrorCreateInFlightComp,
//     docs/design/client-request-ordering.md §7.2 第 7 条)。
//     缺陷形状:EnterSceneC2S 的镜像分支发出 CreateScene 后不登记任何在途记录,IsSceneChangeBusy 看不见它,
//     建镜像这一个往返里客户端换图 / 跨 zone 传送 / 队伍跟随都被放行,随后镜像的自动进场再把玩家搬一次。
//     另一半:CreateScene 的业务失败应答不回显 creator_ids,旧的全局处理器找不到创建者,客户端收不到任何提示。
//     用 RequestEnterMirrorScene 发起真实任务，通过可控的 CreateScene 回包推进业务。
// ============================================================================
#include "core/network/grpc_client_call.h"                    // GrpcCallOutcome
#include "core/system/scene_task_scope.h"
#include "player/system/player_tip.h"                     // 校准迟到完成不得推提示的日志观察器
#include "proto/common/component/battle_comp.pb.h"       // InBattleComp

namespace
{
// 与 RequestEnterMirrorScene 登记的形状一致:令牌非 0,发送时刻 = 现在。
void AttachMirrorCreate(entt::entity player, uint64_t token)
{
    auto& inFlight = tlsEcs.actorRegistry.emplace<PlayerMirrorCreateInFlightComp>(player);
    inFlight.token = token;
    inFlight.sentAtMs = TimeSystem::NowMillisecondsUTC();
    inFlight.mirrorConfigId = 3;
    inFlight.sourceSceneId = 1001;
}

GrpcCallOutcome OkOutcome()
{
    return GrpcCallOutcome{};
}

GrpcCallOutcome DeadlineExceededOutcome()
{
    GrpcCallOutcome outcome;
    outcome.code = kGrpcStatusDeadlineExceeded;
    outcome.message = "Deadline Exceeded";
    return outcome;
}

::scene_manager::CreateSceneResponse MakeCreateReply(uint32_t errorCode, uint64_t sceneId)
{
    ::scene_manager::CreateSceneResponse reply;
    reply.set_error_code(errorCode);
    reply.set_scene_id(sceneId);
    return reply;
}

bool HasMirrorCreate(entt::entity player)
{
    return tlsEcs.actorRegistry.any_of<PlayerMirrorCreateInFlightComp>(player);
}

class MirrorCreateFixture
{
    std::deque<GrpcDone<::scene_manager::CreateSceneResponse>> pending;

public:
    static constexpr uint64_t kSourceScene = 1001;
    static constexpr uint32_t kSourceConfig = 17;
    static constexpr uint32_t kMirrorConfig = 3;

    static void PlaceAtSource(entt::entity player)
    {
        const auto scene = PlaceInScene(player, kSourceScene);
        tlsEcs.sceneRegistry.get<SceneInfoComp>(scene).set_scene_config_id(kSourceConfig);
    }

    bool Start(entt::entity player)
    {
        return PlayerSceneSystem::RequestEnterMirrorScene(player, kMirrorConfig,
            [player = player, &pending = this->pending](entt::entity sceneManager,
                const ::scene_manager::CreateSceneRequest& request,
                GrpcDone<::scene_manager::CreateSceneResponse> done)
            {
                EXPECT_TRUE(HasMirrorCreate(player)) << "RPC 提交前必须登记镜像槽";
                EXPECT_EQ(sceneManager, SelectSceneManagerEntity(kExitPlayerId));
                EXPECT_EQ(request.scene_conf_id(), kSourceConfig);
                EXPECT_EQ(request.scene_type(), ::scene_manager::SCENE_TYPE_INSTANCE);
                EXPECT_EQ(request.zone_id(), GetZoneId());
                EXPECT_EQ(request.source_scene_id(), kSourceScene);
                EXPECT_EQ(request.mirror_config_id(), kMirrorConfig);
                ASSERT_EQ(request.creator_ids_size(), 1);
                EXPECT_EQ(request.creator_ids(0), kExitPlayerId);
                pending.push_back(std::move(done));
            });
    }

    void Reply(const GrpcCallOutcome& outcome, const ::scene_manager::CreateSceneResponse* reply)
    {
        ASSERT_FALSE(pending.empty());
        auto done = std::move(pending.front());
        pending.pop_front();
        done(outcome, reply);
    }

    std::size_t PendingCount() const { return pending.size(); }

    ScopedFakeSceneManagerNode sceneManager;
    std::optional<SceneTaskScope> tasks{std::in_place, sceneManager.Loop()};
};

// 此宿主没有 gate:推一次 tip 会在发送边界留下 Gate session not found 的 ERROR。
// 沿用 bag_test 的 PanelPushProbe 做法,每次先校准再清零,避免把没推与观察器失效混淆。
int gMirrorTipPushTraces = 0;

void CountMirrorTipPushTrace(const char* msg, int len)
{
    if (std::string_view(msg, static_cast<std::size_t>(len)).find("Gate session not found for player with session ID") !=
        std::string_view::npos)
    {
        ++gMirrorTipPushTraces;
    }
    WriteLogToStdout(msg, len);
}

class MirrorTipPushProbe
{
public:
    MirrorTipPushProbe()
    {
        gMirrorTipPushTraces = 0;
        muduo::Logger::setOutput(CountMirrorTipPushTrace);
    }
    ~MirrorTipPushProbe() { muduo::Logger::setOutput(WriteLogToStdout); }
    MirrorTipPushProbe(const MirrorTipPushProbe&) = delete;
    MirrorTipPushProbe& operator=(const MirrorTipPushProbe&) = delete;

    int Count() const { return gMirrorTipPushTraces; }
    void Reset() { gMirrorTipPushTraces = 0; }
};

void CheckLateMirrorCompletion(const GrpcCallOutcome& outcome, const ::scene_manager::CreateSceneResponse* reply)
{
    // 两种失效时钟 × 后来的普通换图仍在途/已经结束,分别校验同一过期完成。
    for (const bool clockWentBack : {false, true})
    {
        for (const bool newerChangeInFlight : {false, true})
        {
            SCOPED_TRACE(::testing::Message() << "clock_went_back=" << clockWentBack
                                             << " newer_change_in_flight=" << newerChangeInFlight);
            MirrorCreateFixture mirror;
            const auto player = MakeOnlinePlayer(kSessionAtExit);
            mirror.PlaceAtSource(player);
            ASSERT_TRUE(mirror.Start(player));
            const uint64_t nowMs = TimeSystem::NowMillisecondsUTC();
            const uint64_t deadlineMs =
                static_cast<uint64_t>(grpc_call_deadline::Get(eNodeType::SceneManagerNodeService).count());
            tlsEcs.actorRegistry.get<PlayerMirrorCreateInFlightComp>(player).sentAtMs =
                clockWentBack ? nowMs + 60000 : nowMs - deadlineMs - 2000;
            ASSERT_FALSE(PlayerLifecycleSystem::IsSceneChangeBusy(player)) << "失效镜像不得挡下一次普通换图";

            constexpr uint64_t newerCorrelationId = 92;
            constexpr uint64_t newerSceneId = 9002;
            AttachSceneChange(player, newerSceneId, /*playerRequested=*/true, newerCorrelationId);
            const auto newerChange = tlsEcs.actorRegistry.get<PlayerSceneChangeInFlightComp>(player);
            if (!newerChangeInFlight)
            {
                tlsEcs.actorRegistry.remove<PlayerSceneChangeInFlightComp>(player);
            }

            MirrorTipPushProbe tipPush;
            PlayerTipSystem::SendToPlayer(player, kEnterSceneFailed, {});
            ASSERT_EQ(tipPush.Count(), 1) << "校准:宿主能观察到一次提示的发送尝试";
            tipPush.Reset();

            mirror.Reply(outcome, reply);

            EXPECT_FALSE(HasMirrorCreate(player)) << "匹配的旧令牌即使失效也须摘掉";
            EXPECT_EQ(tipPush.Count(), 0) << "旧成功/失败均不得给后来的换图补推提示";
            const auto* pending = tlsEcs.actorRegistry.try_get<PlayerSceneChangeInFlightComp>(player);
            if (newerChangeInFlight)
            {
                ASSERT_NE(pending, nullptr);
                EXPECT_EQ(pending->correlationId, newerChange.correlationId);
                EXPECT_EQ(pending->sceneId, newerChange.sceneId);
                EXPECT_EQ(pending->sentAtMs, newerChange.sentAtMs);
                EXPECT_EQ(pending->playerRequested, newerChange.playerRequested);
            }
            else
            {
                EXPECT_EQ(pending, nullptr) << "后来的换图已结束,旧镜像成功也不得新建自动进场槽";
            }
        }
    }
}

void CheckMirrorCompletionAfterClockRecovery(const GrpcCallOutcome& outcome,
                                             const ::scene_manager::CreateSceneResponse* reply)
{
    for (const bool newerChangeInFlight : {false, true})
    {
        SCOPED_TRACE(newerChangeInFlight);
        MirrorCreateFixture mirror;
        const auto player = MakeOnlinePlayer(kSessionAtExit);
        mirror.PlaceAtSource(player);
        ASSERT_TRUE(mirror.Start(player));
        auto oldMirror = tlsEcs.actorRegistry.get<PlayerMirrorCreateInFlightComp>(player);
        tlsEcs.actorRegistry.get<PlayerMirrorCreateInFlightComp>(player).sentAtMs =
            TimeSystem::NowMillisecondsUTC() + 60000;
        ASSERT_FALSE(PlayerLifecycleSystem::IsSceneChangeBusy(player)) << "回拨放行下一次普通换图";

        // 真实发送入口,但不给目标实体挂通道:只排队一个异步本地失败,不会发真实 RPC。
        auto& smRegistry = tlsNodeContextManager.GetRegistry(eNodeType::SceneManagerNodeService);
        const auto emptySceneManager = smRegistry.create();
        ::scene_manager::EnterSceneRequest request;
        request.set_player_id(kExitPlayerId);
        request.set_session_id(kSessionAtExit);
        request.set_scene_id(9002);
        const uint64_t correlationId =
            PlayerLifecycleSystem::RequestSceneChange(player, emptySceneManager, request);
        smRegistry.destroy(emptySceneManager); // 回调只捕获身份值,不借用此实体。
        ASSERT_FALSE(HasMirrorCreate(player)) << "普通换图提交必须永久撤销旧镜像资格";
        const auto newerChange = tlsEcs.actorRegistry.get<PlayerSceneChangeInFlightComp>(player);
        ASSERT_EQ(newerChange.correlationId, correlationId);
        ASSERT_NE(correlationId, 0u);
        if (!newerChangeInFlight)
        {
            tlsEcs.actorRegistry.remove<PlayerSceneChangeInFlightComp>(player);
        }

        // 只恢复局部旧请求的时间,不把被取消的组件重新挂回实体。
        oldMirror.sentAtMs = TimeSystem::NowMillisecondsUTC();
        ASSERT_TRUE(PlayerLifecycleSystem::IsSceneChangeRequestWithinTtl(oldMirror.sentAtMs))
            << "墙钟恢复后旧时间又落在 TTL 内,资格仍必须已经永久取消";
        MirrorTipPushProbe tipPush;
        PlayerTipSystem::SendToPlayer(player, kEnterSceneFailed, {});
        ASSERT_EQ(tipPush.Count(), 1);
        tipPush.Reset();

        mirror.Reply(outcome, reply);

        EXPECT_FALSE(HasMirrorCreate(player));
        EXPECT_EQ(tipPush.Count(), 0);
        const auto* pending = tlsEcs.actorRegistry.try_get<PlayerSceneChangeInFlightComp>(player);
        if (newerChangeInFlight)
        {
            ASSERT_NE(pending, nullptr);
            EXPECT_EQ(pending->correlationId, correlationId);
            EXPECT_EQ(pending->sceneId, newerChange.sceneId);
            EXPECT_EQ(pending->sentAtMs, newerChange.sentAtMs);
        }
        else
        {
            EXPECT_EQ(pending, nullptr) << "新换图结束后旧镜像也不得重新自动进场";
        }
    }
}
} // namespace

TEST(MirrorCreateInFlightEcs, BlocksSceneChangesUntilTtl)
{
    const auto player = MakeOnlinePlayer(kSessionAtExit);
    EXPECT_FALSE(PlayerLifecycleSystem::IsSceneChangeBusy(player));

    AttachMirrorCreate(player, /*token=*/7);
    EXPECT_TRUE(PlayerLifecycleSystem::IsSceneChangeBusy(player)) << "建镜像在途:别的换图 / 传送 / 跟随都要被挡";

    // TTL 与普通换图同一取值:deadline 刚到时完成回调可能还没到,槽位必须还在;TTL 只兜"完成通知永远不来"。
    const uint64_t deadlineMs =
        static_cast<uint64_t>(grpc_call_deadline::Get(eNodeType::SceneManagerNodeService).count());
    auto& inFlight = tlsEcs.actorRegistry.get<PlayerMirrorCreateInFlightComp>(player);
    const uint64_t nowMs = TimeSystem::NowMillisecondsUTC();
    inFlight.sentAtMs = nowMs - deadlineMs;
    EXPECT_TRUE(PlayerLifecycleSystem::IsSceneChangeBusy(player));
    inFlight.sentAtMs = nowMs - deadlineMs - 2000;
    EXPECT_FALSE(PlayerLifecycleSystem::IsSceneChangeBusy(player)) << "过了 deadline + 余量放下一条请求";
}

TEST(MirrorCreateInFlightEcs, ZoneTravelIsRefusedWhileMirrorCreateIsInFlight)
{
    // 修复前这里会越过闸进 StartTravelHandoff(宿主没有 scene_manager,回 kZoneTravelTargetBusy)。
    entt::entity player{entt::null};
    ASSERT_TRUE(MakeReplyTestPlayer(player));
    AttachMirrorCreate(player, /*token=*/51);

    EXPECT_EQ(PlayerLifecycleSystem::RequestZoneTravel(player, kReplyTargetZone, /*sceneConfigId=*/0),
              static_cast<uint32_t>(kEnterSceneChangingScene));
    EXPECT_FALSE((tlsEcs.actorRegistry.any_of<PlayerTravelHandoffComp, PlayerFrozenComp>(player)));
    EXPECT_EQ(tlsEcs.actorRegistry.get<PlayerMirrorCreateInFlightComp>(player).token, 51u);
}

TEST(MirrorCreateInFlightEcs, RequestRefusedWhileAnotherSceneChangeIsInFlight)
{
    entt::entity player{entt::null};
    ASSERT_TRUE(MakeReplyTestPlayer(player));

    // 普通换图在途:不发 CreateScene,也不登记建镜像。
    AttachSceneChange(player, /*sceneId=*/777, /*playerRequested=*/true, /*correlationId=*/9);
    EXPECT_FALSE(PlayerSceneSystem::RequestEnterMirrorScene(player, /*mirrorConfigId=*/3));
    EXPECT_FALSE(HasMirrorCreate(player));

    // 另一件建镜像在途:不顶掉它的令牌(顶掉了,它的完成回调就认领不到,玩家既进不去也收不到提示)。
    tlsEcs.actorRegistry.remove<PlayerSceneChangeInFlightComp>(player);
    AttachMirrorCreate(player, /*token=*/7);
    EXPECT_FALSE(PlayerSceneSystem::RequestEnterMirrorScene(player, /*mirrorConfigId=*/3));
    EXPECT_EQ(tlsEcs.actorRegistry.get<PlayerMirrorCreateInFlightComp>(player).token, 7u);
}

TEST(MirrorCreateInFlightEcs, DoneClaimsOnlyItsOwnToken)
{
    MirrorCreateFixture mirror;
    const auto departed = MakeOnlinePlayer(kSessionAtExit);
    mirror.PlaceAtSource(departed);
    ASSERT_TRUE(mirror.Start(departed));
    tlsEcs.actorRegistry.destroy(departed);
    tlsEcs.playerList.erase(kExitPlayerId);
    mirror.Reply(DeadlineExceededOutcome(), nullptr);

    const auto player = MakeOnlinePlayer(kSessionAtExit);
    mirror.PlaceAtSource(player);
    ASSERT_TRUE(mirror.Start(player));
    const auto oldToken = tlsEcs.actorRegistry.get<PlayerMirrorCreateInFlightComp>(player).token;
    tlsEcs.actorRegistry.get<PlayerMirrorCreateInFlightComp>(player).sentAtMs =
        TimeSystem::NowMillisecondsUTC() + 60000;
    ASSERT_TRUE(mirror.Start(player));
    const auto newToken = tlsEcs.actorRegistry.get<PlayerMirrorCreateInFlightComp>(player).token;
    ASSERT_NE(newToken, oldToken);

    // 被新请求替换的旧令牌不得摘掉新槽。
    mirror.Reply(DeadlineExceededOutcome(), nullptr);
    ASSERT_TRUE(HasMirrorCreate(player));
    EXPECT_EQ(tlsEcs.actorRegistry.get<PlayerMirrorCreateInFlightComp>(player).token, newToken);
    EXPECT_TRUE(PlayerLifecycleSystem::IsSceneChangeBusy(player));

    // 自己的传输失败(结果未知):摘槽位,玩家可以立刻重试;不发自动进场。
    mirror.Reply(DeadlineExceededOutcome(), nullptr);
    EXPECT_FALSE(HasMirrorCreate(player));
    EXPECT_FALSE(PlayerLifecycleSystem::IsSceneChangeBusy(player));
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerSceneChangeInFlightComp>(player));
}

TEST(MirrorCreateInFlightEcs, RejectedCreateReleasesTheSlot)
{
    // 业务失败应答不回显 creator_ids:旧的全局处理器找不到创建者,槽位(若有)只能等 TTL。每次调用回调按令牌认领。
    MirrorCreateFixture mirror;
    const auto player = MakeOnlinePlayer(kSessionAtExit);
    mirror.PlaceAtSource(player);
    ASSERT_TRUE(mirror.Start(player));
    const auto rejected = MakeCreateReply(/*errorCode=*/5, /*sceneId=*/0);
    mirror.Reply(OkOutcome(), &rejected);
    EXPECT_FALSE(HasMirrorCreate(player));
    EXPECT_FALSE(PlayerLifecycleSystem::IsSceneChangeBusy(player));
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerSceneChangeInFlightComp>(player));

    // 成功却没给 scene_id:同样按失败收尾,不拿 0 去进场。
    ASSERT_TRUE(mirror.Start(player));
    const auto noScene = MakeCreateReply(/*errorCode=*/0, /*sceneId=*/0);
    mirror.Reply(OkOutcome(), &noScene);
    EXPECT_FALSE(HasMirrorCreate(player));
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerSceneChangeInFlightComp>(player));
}

TEST(MirrorCreateInFlightEcs, CreatedWhileInBattleDoesNotAutoEnter)
{
    // 提交点复核:建镜像这一个往返里玩家可能刚进备战,战斗在途不换场景。
    MirrorCreateFixture mirror;
    const auto player = MakeOnlinePlayer(kSessionAtExit);
    mirror.PlaceAtSource(player);
    ASSERT_TRUE(mirror.Start(player));
    tlsEcs.actorRegistry.emplace<InBattleComp>(player).set_battle_id(4242);
    const auto created = MakeCreateReply(/*errorCode=*/0, /*sceneId=*/9001);

    mirror.Reply(OkOutcome(), &created);

    EXPECT_FALSE(HasMirrorCreate(player));
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerSceneChangeInFlightComp>(player)) << "不发自动进场的 EnterScene";
}

TEST(MirrorCreateInFlightEcs, CreatedWithoutSceneManagerReleasesTheSlot)
{
    MirrorCreateFixture mirror;
    const auto player = MakeOnlinePlayer(kSessionAtExit);
    mirror.PlaceAtSource(player);
    ASSERT_TRUE(mirror.Start(player));
    mirror.sceneManager.Disconnect();
    ASSERT_EQ(SelectSceneManagerEntity(kExitPlayerId), entt::entity{entt::null}) << "前置:宿主没有 scene_manager 节点,不会发真实 RPC";
    const auto created = MakeCreateReply(/*errorCode=*/0, /*sceneId=*/9001);

    mirror.Reply(OkOutcome(), &created);

    EXPECT_FALSE(HasMirrorCreate(player));
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerSceneChangeInFlightComp>(player));
    EXPECT_FALSE(PlayerLifecycleSystem::IsSceneChangeBusy(player));
}

TEST(MirrorCreateInFlightEcs, HeldReplyLetsLoopRunAndSuccessRegistersCorrelatedEnter)
{
    MirrorCreateFixture mirror;
    const auto player = MakeOnlinePlayer(kSessionAtExit);
    mirror.PlaceAtSource(player);
    ASSERT_TRUE(mirror.Start(player));
    ASSERT_EQ(mirror.PendingCount(), 1u);

    auto& loop = mirror.sceneManager.Loop();
    auto ran = std::make_shared<bool>(false);
    const auto watchdog = loop.runAfter(1.0, [&loop] { loop.quit(); });
    loop.queueInLoop([&loop, ran] {
        *ran = true;
        loop.quit();
    });
    loop.wakeup();
    loop.loop();
    loop.cancel(watchdog);
    ASSERT_TRUE(*ran) << "建镜像回包还未交付，loop 的其它任务仍可推进";
    EXPECT_TRUE(HasMirrorCreate(player));
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerSceneChangeInFlightComp>(player));

    constexpr uint64_t mirrorSceneId = 9001;
    const auto created = MakeCreateReply(/*errorCode=*/0, mirrorSceneId);
    mirror.Reply(OkOutcome(), &created);

    EXPECT_FALSE(HasMirrorCreate(player));
    const auto* enter = tlsEcs.actorRegistry.try_get<PlayerSceneChangeInFlightComp>(player);
    ASSERT_NE(enter, nullptr) << "回包在同一轮提交普通换图，无须再排队续跑";
    EXPECT_EQ(enter->sceneId, mirrorSceneId);
    EXPECT_NE(enter->correlationId, 0u);
    EXPECT_TRUE(enter->playerRequested);
    // 本测试只观察普通换图的登记。后续 RPC 可仍在排队，也可因假节点不可达而已排队完成。
    mirror.sceneManager.Disconnect();
}

TEST(MirrorCreateInFlightEcs, StopReleasesLocalSlotAndLateReplyCannotEnter)
{
    MirrorCreateFixture mirror;
    const auto player = MakeOnlinePlayer(kSessionAtExit);
    mirror.PlaceAtSource(player);
    ASSERT_TRUE(mirror.Start(player));
    ASSERT_TRUE(HasMirrorCreate(player));
    ASSERT_EQ(mirror.PendingCount(), 1u);

    MirrorTipPushProbe tipPush;
    PlayerTipSystem::SendToPlayer(player, kEnterSceneFailed, {});
    ASSERT_EQ(tipPush.Count(), 1);
    tipPush.Reset();

    mirror.tasks->Stop();
    EXPECT_FALSE(HasMirrorCreate(player));
    EXPECT_FALSE(mirror.Start(player)) << "已停的作用域拒绝新的镜像任务";
    EXPECT_FALSE(HasMirrorCreate(player));
    EXPECT_EQ(mirror.PendingCount(), 1u);
    mirror.tasks.reset();

    const auto created = MakeCreateReply(/*errorCode=*/0, /*sceneId=*/9001);
    mirror.Reply(OkOutcome(), &created);
    EXPECT_EQ(tipPush.Count(), 0);
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerSceneChangeInFlightComp>(player));
}

TEST(MirrorCreateInFlightEcs, UncorrelatedEnterSceneReplyLeavesMirrorCreateAlone)
{
    // 不复用 PlayerSceneChangeInFlightComp 的理由:旧版 scene_manager 不回显号的 EnterScene 应答按 player_id
    // 对普通换图槽。建镜像单独一个组件,这类应答找不到等待者,18 也不会拿建镜像的槽起交接。
    entt::entity player{entt::null};
    ASSERT_TRUE(MakeReplyTestPlayer(player));
    AttachMirrorCreate(player, /*token=*/41);

    DeliverEnterSceneReply(MakeReply(kExitPlayerId, kSmErrSomeRejection, /*correlationId=*/0));
    DeliverEnterSceneReply(
        MakeReply(kExitPlayerId, PlayerLifecycleSystem::kSmErrHandoffPending, /*correlationId=*/0));

    ASSERT_TRUE(HasMirrorCreate(player));
    EXPECT_EQ(tlsEcs.actorRegistry.get<PlayerMirrorCreateInFlightComp>(player).token, 41u);
    EXPECT_FALSE((tlsEcs.actorRegistry.any_of<PlayerTravelHandoffComp, PlayerFrozenComp>(player)));
}

TEST(MirrorCreateInFlightEcs, ExpiredSuccessDoesNotDisturbNewerSceneChange)
{
    const auto created = MakeCreateReply(/*errorCode=*/0, /*sceneId=*/9001);
    CheckLateMirrorCompletion(OkOutcome(), &created);
}

TEST(MirrorCreateInFlightEcs, ExpiredBusinessFailureDoesNotDisturbNewerSceneChange)
{
    const auto rejected = MakeCreateReply(/*errorCode=*/5, /*sceneId=*/0);
    CheckLateMirrorCompletion(OkOutcome(), &rejected);
}

TEST(MirrorCreateInFlightEcs, ExpiredTransportFailureDoesNotDisturbNewerSceneChange)
{
    CheckLateMirrorCompletion(DeadlineExceededOutcome(), nullptr);
}

TEST(MirrorCreateInFlightEcs, ClockRecoveryAfterCommittedChangeCannotReviveOldSuccess)
{
    const auto created = MakeCreateReply(/*errorCode=*/0, /*sceneId=*/9001);
    CheckMirrorCompletionAfterClockRecovery(OkOutcome(), &created);
}

TEST(MirrorCreateInFlightEcs, ClockRecoveryAfterCommittedChangeCannotReviveOldBusinessFailure)
{
    const auto rejected = MakeCreateReply(/*errorCode=*/5, /*sceneId=*/0);
    CheckMirrorCompletionAfterClockRecovery(OkOutcome(), &rejected);
}

TEST(MirrorCreateInFlightEcs, ClockRecoveryAfterCommittedChangeCannotReviveOldTransportFailure)
{
    CheckMirrorCompletionAfterClockRecovery(DeadlineExceededOutcome(), nullptr);
}

TEST(MirrorCreateInFlightEcs, CommittedHandoffPermanentlyCancelsOldMirror)
{
    MirrorCreateFixture mirror;
    entt::entity player{entt::null};
    ASSERT_TRUE(MakeReplyTestPlayer(player));
    mirror.PlaceAtSource(player);
    ASSERT_TRUE(mirror.Start(player));
    tlsEcs.actorRegistry.get<PlayerMirrorCreateInFlightComp>(player).sentAtMs =
        TimeSystem::NowMillisecondsUTC() + 60000;
    ASSERT_FALSE(PlayerLifecycleSystem::IsSceneChangeBusy(player));
    const auto before = travel_handoff_stats::Read();

    EXPECT_EQ(PlayerLifecycleSystem::StartTravelHandoff(player, kReplyTargetZone, 0, 0),
              static_cast<uint32_t>(kSuccess));

    EXPECT_EQ(travel_handoff_stats::Read().started, before.started + 1);
    EXPECT_EQ(travel_handoff_stats::Read().aborted, before.aborted)
        << "沿用无 owner_epoch 宿主的就地 Abort,旧镜像资格仍不得恢复";
    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player));
    EXPECT_FALSE(HasMirrorCreate(player));
    MirrorTipPushProbe tipPush;
    PlayerTipSystem::SendToPlayer(player, kEnterSceneFailed, {});
    ASSERT_EQ(tipPush.Count(), 1);
    tipPush.Reset();
    const auto created = MakeCreateReply(/*errorCode=*/0, /*sceneId=*/9001);
    mirror.Reply(OkOutcome(), &created);
    EXPECT_EQ(tipPush.Count(), 0);
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerSceneChangeInFlightComp>(player));
}

TEST(MirrorCreateInFlightEcs, CommittedExitCancelsMirrorWhileWaitingForSaveCommit)
{
    MirrorCreateFixture mirror;
    PlayerStoreDirectFixture f;
    const auto player = MakeClaimedPlayer();
    mirror.PlaceAtSource(player);
    ASSERT_TRUE(mirror.Start(player));

    PlayerLifecycleSystem::HandleExitGameNode(player, ExitCause::kNodeShutdown);

    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player)) << "实体还在等释放提交,旧完成确实仍可能找到它";
    ASSERT_TRUE(tlsEcs.actorRegistry.any_of<UnregisterPlayer>(player));
    ASSERT_FALSE(HasMirrorCreate(player));
    MirrorTipPushProbe tipPush;
    PlayerTipSystem::SendToPlayer(player, kEnterSceneFailed, {});
    ASSERT_EQ(tipPush.Count(), 1);
    tipPush.Reset();
    const auto created = MakeCreateReply(/*errorCode=*/0, /*sceneId=*/9001);
    mirror.Reply(OkOutcome(), &created);
    EXPECT_EQ(tipPush.Count(), 0);
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerSceneChangeInFlightComp>(player));
}

// 夹具控制回包时机，Redis 路由与 gRPC 传输都由同一个真实 loop 驱动。
#include "grpc_client/scene_manager/scene_manager_service_grpc_client.h"
#include "infra/storage/redis_cluster/redis_cluster_client.h"
#include "muduo/net/Buffer.h"
#include "muduo/net/TcpServer.h"
#include "muduo_grpc/server.h"
#include "player/system/handoff_sql_barrier.h"
#include "../muduo_grpc_test/muduo_test_loop.h"

namespace
{
class HeldPlayerRedis final : public std::enable_shared_from_this<HeldPlayerRedis>
{
public:
    HeldPlayerRedis(muduo::net::EventLoop& loop, uint16_t port)
        : server(&loop, muduo::net::InetAddress("127.0.0.1", port), "lifecycle-redis-test") {}

    void Start()
    {
        server.setConnectionCallback([weak = weak_from_this()](const muduo::net::TcpConnectionPtr& conn)
        {
            if (const auto self = weak.lock(); self && conn->connected()) self->connection = conn;
        });
        server.setMessageCallback([weak = weak_from_this()](const muduo::net::TcpConnectionPtr&,
            muduo::net::Buffer* bytes, muduo::Timestamp)
        {
            if (const auto self = weak.lock()) self->Read(*bytes);
        });
        server.start();
    }

    void Reply(const std::string& wire)
    {
        const auto connection = this->connection.lock();
        ASSERT_NE(connection, nullptr);
        connection->send(wire);
    }

    void Disconnect()
    {
        const auto connection = this->connection.lock();
        ASSERT_NE(connection, nullptr);
        connection->forceClose();
    }

    std::vector<std::vector<std::string>> commands;

private:
    void Read(muduo::net::Buffer& bytes)
    {
        ASSERT_NE(reader, nullptr);
        ASSERT_EQ(redisReaderFeed(reader.get(), bytes.peek(), bytes.readableBytes()), REDIS_OK);
        bytes.retrieveAll();
        for (;;)
        {
            void* decoded = nullptr;
            ASSERT_EQ(redisReaderGetReply(reader.get(), &decoded), REDIS_OK);
            if (decoded == nullptr) return;
            const std::unique_ptr<redisReply, decltype(&freeReplyObject)> command(static_cast<redisReply*>(decoded), freeReplyObject);
            ASSERT_EQ(command->type, REDIS_REPLY_ARRAY);
            auto& args = commands.emplace_back();
            for (std::size_t i = 0; i < command->elements; ++i)
            {
                const auto* item = command->element[i];
                ASSERT_EQ(item->type, REDIS_REPLY_STRING);
                args.emplace_back(item->str, item->len);
            }
        }
    }

    muduo::net::TcpServer server;
    std::weak_ptr<muduo::net::TcpConnection> connection;
    std::unique_ptr<redisReader, decltype(&redisReaderFree)> reader{redisReaderCreate(), redisReaderFree};
};

class HeldLifecycleSceneManager final : public muduo_grpc::Service
{
public:
    struct Pending
    {
        ::scene_manager::EnterSceneRequest request;
        muduo_grpc::ServerCall call;
    };

    void RegisterMethods(muduo_grpc::MethodTable& methods) override
    {
        methods.AddUnary(std::string(scene_manager::kSceneManagerEnterSceneGrpcPath),
            [weak = std::weak_ptr(pending)](muduo_grpc::ServerCall call, std::string_view bytes)
            {
                const auto queue = weak.lock();
                if (!queue || !call.TryStartBusiness()) return;
                ::scene_manager::EnterSceneRequest request;
                if (!request.ParseFromArray(bytes.data(), static_cast<int>(bytes.size())))
                {
                    call.FinishError({muduo_grpc::StatusCode::kInvalidArgument, "invalid fixture request"});
                    return;
                }
                queue->push_back({std::move(request), std::move(call)});
            });
    }

    void Complete(bool withRedirect)
    {
        ASSERT_EQ(pending->size(), 1u);
        auto accepted = std::move(pending->front());
        pending->pop_front();
        const auto reply = MakeReply(accepted.request.player_id(), 0, accepted.request.correlation_id(), withRedirect);
        accepted.call.FinishOk(reply.SerializeAsString());
    }

    std::shared_ptr<std::deque<Pending>> pending = std::make_shared<std::deque<Pending>>();
};

class LifecycleCoroutineTest : public ::testing::Test
{
protected:
    static constexpr char kSceneInstance[] = "explicit-test-scene";
    static constexpr char kFence[] = "7|explicit-test-scene|1|aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa|H|bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb";

    void SetUp() override
    {
        tlsEcs.Clear();
        TestLocalNodeInfo().set_zone_id(kReplyTestZone);
        TestLocalNodeInfo().set_node_id(11);
        TestLocalNodeInfo().set_node_uuid(kSceneInstance);

        const auto redisPort = muduo_grpc_test::FindFreeLoopbackPort();
        ASSERT_NE(redisPort, 0u);
        redis = std::make_shared<HeldPlayerRedis>(loop, redisPort);
        redis->Start();
        RedisClusterOptions options;
        options.seeds.push_back({"127.0.0.1", redisPort});
        options.connect.reconnectJitterSec = 0;
        tlsPlayerRedis.Connect(&loop, std::move(options));
        ASSERT_NO_FATAL_FAILURE(RunUntil([] { return tlsPlayerRedis.connected(); }));

        const auto managerPort = muduo_grpc_test::FindFreeLoopbackPort();
        ASSERT_NE(managerPort, 0u);
        server = muduo_grpc::Server::Create(loop, "127.0.0.1", managerPort);
        ASSERT_NE(server, nullptr);
        ASSERT_TRUE(server->RegisterService(sceneManager));
        server->Start();
        muduo_grpc::ChannelOptions channelOptions;
        channelOptions.maintenance = std::make_shared<muduo_grpc::MaintenanceState>();
        auto channel = muduo_grpc::Channel::Create(loop, "127.0.0.1", managerPort, std::move(channelOptions));
        ASSERT_NE(channel, nullptr);
        sceneChannel = channel;
        auto& registry = tlsNodeContextManager.GetRegistry(eNodeType::SceneManagerNodeService);
        const auto entity = registry.create();
        registry.emplace<NodeInfo>(entity);
        registry.emplace<MuduoGrpcChannelPtr>(entity, std::move(channel));
    }

    void TearDown() override
    {
        tasks.StopAll();
        tlsPlayerRedis.Shutdown();
        tlsNodeContextManager.GetRegistry(eNodeType::SceneManagerNodeService).clear();
        server.reset();
        redis.reset();
        RunPending();
        PlayerLifecycleSystem::ReconcileRelocateOnReentry(kExitPlayerId, kInvalidSessionId);
        tlsEcs.Clear();
    }

    template<class Done>
    void RunUntil(Done done)
    {
        if (done()) return;
        const auto timer = loop.runEvery(0.001, [&] { if (done()) loop.quit(); });
        const auto watchdog = loop.runAfter(2.0, [&] { loop.quit(); });
        loop.loop();
        loop.cancel(timer);
        loop.cancel(watchdog);
        ASSERT_TRUE(done()) << "未收到预期的异步请求或完成";
    }

    void RunPending()
    {
        const auto drained = std::make_shared<bool>(false);
        const auto watchdog = loop.runAfter(2.0, [&loop = loop] { loop.quit(); });
        loop.queueInLoop([&loop = loop, drained]
        {
            loop.queueInLoop([&loop, drained] { *drained = true; loop.quit(); });
        });
        loop.wakeup();
        loop.loop();
        loop.cancel(watchdog);
        EXPECT_TRUE(*drained) << "测试 loop 未完成两轮清理";
    }

    void ReplyFence()
    {
        const std::string value{kFence};
        redis->Reply("$" + std::to_string(value.size()) + "\r\n" + value + "\r\n");
    }

    static void EndSession()
    {
        PlayerLifecycleSystem::HandleSessionEndedRelease(kExitPlayerId, kDirectEpoch, kSessionAtExit, 9);
    }

    entt::entity FrozenPlayer()
    {
        const auto player = MakeOnlinePlayer(kSessionAtExit);
        auto& owner = tlsEcs.actorRegistry.emplace<PlayerOwnerEpochComp>(player);
        owner.epoch = kDirectEpoch;
        owner.handoffFence = kFence;
        auto& travel = tlsEcs.actorRegistry.emplace<PlayerTravelHandoffComp>(player);
        travel.targetZoneId = kReplyTargetZone;
        travel.sceneConfigId = 12;
        travel.frozenAtSteady = travel_freeze_cap::Clock::now();
        travel.holderFence = kFence;
        tlsEcs.actorRegistry.emplace<PlayerFrozenComp>(player).toZoneId = kReplyTargetZone;
        auto& login = tlsEcs.actorRegistry.emplace<PlayerLoginIdentityComp>(player);
        login.sessionId = kSessionAtExit;
        login.loginGeneration = 9;
        return player;
    }

    static constexpr uint64_t kPublishedAtMs = 456;

    // 标记已写、EnterScene 已发的交接:归属要核实过才能解冻。
    entt::entity PublishedPlayer()
    {
        const auto player = FrozenPlayer();
        auto& travel = tlsEcs.actorRegistry.get<PlayerTravelHandoffComp>(player);
        travel.requestedAtMs = kPublishedAtMs;
        travel.markEpoch = kDirectEpoch;
        return player;
    }

    // 取证脚本的应答:owner_epoch 没变、没有 location(判定表 B4)。
    static std::string UnchangedOwnershipReply()
    {
        const auto epoch = std::to_string(kDirectEpoch);
        return "*2\r\n$" + std::to_string(epoch.size()) + "\r\n" + epoch + "\r\n$-1\r\n";
    }

    static bool OwesVerification(entt::entity player)
    {
        const auto* travel = tlsEcs.actorRegistry.try_get<PlayerTravelHandoffComp>(player);
        return travel != nullptr && travel->verifyRetryReason.has_value();
    }

    static void SweepFrozenHandoffs()
    {
        PlayerLifecycleSystem::EnforceTravelFreezeCaps(travel_freeze_cap::Clock::now());
    }

    void BeginRelocate()
    {
        const auto player = MakeClaimedPlayer();
        tlsEcs.actorRegistry.get<PlayerOwnerEpochComp>(player).handoffFence = kFence;
        const auto scene = PlaceInScene(player, kRelocateSourceScene);
        ASSERT_EQ(PlayerLifecycleSystem::BeginSceneDrain(scene), 1u);
        ASSERT_NO_FATAL_FAILURE(CommitPendingExit(store, player));
        ASSERT_FALSE(tlsEcs.actorRegistry.valid(player));
        ASSERT_NO_FATAL_FAILURE(RunUntil([&] { return redis->commands.size() == 1; }));
        ASSERT_EQ(redis->commands.front().at(1), handoff_sql_barrier::kReleaseMarkLua);
        const auto tracked = PlayerLifecycleSystem::PeekRelocateConfirm(kExitPlayerId);
        ASSERT_TRUE(tracked);
        EXPECT_EQ(tracked->phase, relocate_confirm::Phase::kMarkWriting);
        EXPECT_TRUE(sceneManager.pending->empty());
    }

    muduo::net::EventLoop loop;
    SceneTaskScope tasks{loop};
    PlayerStoreDirectFixture store;
    ScopedConfirmedNodeIdentity identity;
    std::shared_ptr<HeldPlayerRedis> redis;
    HeldLifecycleSceneManager sceneManager;
    std::shared_ptr<muduo_grpc::Server> server;
    std::weak_ptr<muduo_grpc::Channel> sceneChannel;
};
} // namespace

TEST_F(LifecycleCoroutineTest, TravelPublishesBeforeEnterAndLateReplyCannotMovePlayer)
{
    const auto player = FrozenPlayer();
    PlayerLifecycleSystem::BeginTravelHandoff(kExitPlayerId);
    ASSERT_NO_FATAL_FAILURE(RunUntil([&] { return redis->commands.size() == 1; }));
    EXPECT_EQ(redis->commands.front().at(1), handoff_sql_barrier::kPublishMarkDirectLua);
    EXPECT_TRUE(sceneManager.pending->empty());
    EXPECT_EQ(tlsEcs.actorRegistry.get<PlayerTravelHandoffComp>(player).markEpoch, kDirectEpoch);
    redis->Reply(":1\r\n");
    ASSERT_NO_FATAL_FAILURE(RunUntil([&] { return sceneManager.pending->size() == 1; }));
    const auto& request = sceneManager.pending->front().request;
    EXPECT_EQ(request.zone_id(), kReplyTargetZone);
    EXPECT_EQ(request.session_id(), kSessionAtExit);
    EXPECT_EQ(request.login_generation(), 9u);
    EXPECT_NE(request.correlation_id(), 0u);
    EXPECT_EQ(request.correlation_id(), tlsEcs.actorRegistry.get<PlayerTravelHandoffComp>(player).enterSceneCorrelationId);
    tasks.StopAll();
    sceneManager.Complete(/*withRedirect=*/true);
    ASSERT_NO_FATAL_FAILURE(RunUntil([&] {
        const auto channel = sceneChannel.lock();
        return channel && channel->outstandingCalls() == 0;
    }));
    RunPending();
    EXPECT_TRUE(tlsEcs.actorRegistry.valid(player));
    EXPECT_TRUE(tlsEcs.actorRegistry.any_of<PlayerFrozenComp>(player));
}

// 存盘看门狗先到、已固定撤销候选时,迟到的存盘不再发布标记(cross-zone-scene-travel.md「2026-12-22 已在中止的交接不再发布
// 标记」)。修前照常发布:撤销已落地而回包丢了时,发布的 CAS 撞上自己的撤销候选回 -2,本可原地解冻的玩家被当成废黜销毁。
TEST_F(LifecycleCoroutineTest, TravelLateSaveDoesNotPublishOnceTheHandoffIsAborting)
{
    const auto player = FrozenPlayer();
    PlayerTravelOutcomeTestAccess::Abort(kExitPlayerId, "late save regression");
    ASSERT_NO_FATAL_FAILURE(RunUntil([&] { return redis->commands.size() == 1; }));
    const auto revocation = redis->commands.front();
    ASSERT_EQ(revocation.at(1), handoff_sql_barrier::kRevokeFenceLua);

    PlayerLifecycleSystem::BeginTravelHandoff(kExitPlayerId);
    EXPECT_EQ(tlsEcs.actorRegistry.get<PlayerTravelHandoffComp>(player).requestedAtMs, 0u)
        << "a save landing while the revocation is in flight must not start publishing";

    redis->Reply("-ERR injected revocation failure\r\n");
    ASSERT_NO_FATAL_FAILURE(RunUntil([&] {
        const auto* travel = tlsEcs.actorRegistry.try_get<PlayerTravelHandoffComp>(player);
        return travel != nullptr && !travel->cancellationPending;
    }));
    PlayerLifecycleSystem::BeginTravelHandoff(kExitPlayerId);
    RunPending();
    EXPECT_EQ(tlsEcs.actorRegistry.get<PlayerTravelHandoffComp>(player).requestedAtMs, 0u)
        << "a save landing while the revocation outcome is unknown must not start publishing either";
    EXPECT_EQ(redis->commands.size(), 1u) << "no mark reaches Redis";

    SweepFrozenHandoffs();
    ASSERT_NO_FATAL_FAILURE(RunUntil([&] { return redis->commands.size() == 2; }));
    EXPECT_EQ(redis->commands.back(), revocation);
    redis->Reply(":1\r\n");
    ASSERT_NO_FATAL_FAILURE(RunUntil([&] { return !tlsEcs.actorRegistry.any_of<PlayerTravelHandoffComp>(player); }));
    EXPECT_TRUE(tlsEcs.actorRegistry.valid(player));
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerFrozenComp>(player)) << "the player is unfrozen in place";
    EXPECT_TRUE(sceneManager.pending->empty());
}

TEST_F(LifecycleCoroutineTest, TravelUnknownMarkDoesNotSendEnterScene)
{
    const auto player = FrozenPlayer();
    const auto before = tlsPlayerRedis.stats().nullReplies;
    PlayerLifecycleSystem::BeginTravelHandoff(kExitPlayerId);
    ASSERT_NO_FATAL_FAILURE(RunUntil([&] { return redis->commands.size() == 1; }));
    redis->Disconnect();
    ASSERT_NO_FATAL_FAILURE(RunUntil([&] { return tlsPlayerRedis.stats().nullReplies > before; }));
    RunPending();
    ASSERT_TRUE((tlsEcs.actorRegistry.all_of<PlayerTravelHandoffComp, PlayerFrozenComp>(player)));
    EXPECT_EQ(tlsEcs.actorRegistry.get<PlayerTravelHandoffComp>(player).enterSceneCorrelationId, 0u);
    EXPECT_TRUE(sceneManager.pending->empty());
}

TEST_F(LifecycleCoroutineTest, TravelSupersededMarkDestroysOnlyTheOldOwner)
{
    const auto player = FrozenPlayer();
    PlayerLifecycleSystem::BeginTravelHandoff(kExitPlayerId);
    ASSERT_NO_FATAL_FAILURE(RunUntil([&] { return redis->commands.size() == 1; }));
    redis->Reply(":-2\r\n");
    ASSERT_NO_FATAL_FAILURE(RunUntil([&] { return !tlsEcs.actorRegistry.valid(player); }));
    EXPECT_TRUE(sceneManager.pending->empty());
}

// 交接中止的资格撤销结果未知(cross-zone-scene-travel.md「2026-12-07 撤销结果未知重放」):回调只放下在途标记、不重发,
// 1s 冻结扫描按组件上固定的同一候选重放,重放回 1 才解冻。修前没人重放,玩家冻满上限被不存盘销毁并踢线。
// ERROR 应答不在路由层的重试名单里,原样交给回调,按结果未知处理;空应答走同一分支。
TEST_F(LifecycleCoroutineTest, TravelAbortReplaysAnUnknownRevocationFromTheFreezeSweep)
{
    const auto player = FrozenPlayer();
    PlayerTravelOutcomeTestAccess::Abort(kExitPlayerId, "revocation replay regression");
    ASSERT_NO_FATAL_FAILURE(RunUntil([&] { return redis->commands.size() == 1; }));
    const auto firstRevocation = redis->commands.front();
    ASSERT_EQ(firstRevocation.at(1), handoff_sql_barrier::kRevokeFenceLua);
    const auto candidate = tlsEcs.actorRegistry.get<PlayerTravelHandoffComp>(player).cancelFence;
    ASSERT_FALSE(candidate.empty());

    redis->Reply("-ERR injected revocation failure\r\n");
    ASSERT_NO_FATAL_FAILURE(RunUntil([&] {
        const auto* travel = tlsEcs.actorRegistry.try_get<PlayerTravelHandoffComp>(player);
        return travel != nullptr && !travel->cancellationPending;
    }));
    {
        const auto& travel = tlsEcs.actorRegistry.get<PlayerTravelHandoffComp>(player);
        EXPECT_FALSE(travel.cancellationRefused) << "an unknown outcome is not a refusal";
        EXPECT_EQ(travel.cancelFence, candidate) << "the revocation candidate stays fixed across unknown outcomes";
    }
    EXPECT_TRUE(tlsEcs.actorRegistry.all_of<PlayerFrozenComp>(player)) << "stays frozen until the revocation is confirmed";
    EXPECT_EQ(redis->commands.size(), 1u) << "the reply callback must not resend; only the freeze sweep replays";

    PlayerLifecycleSystem::EnforceTravelFreezeCaps(travel_freeze_cap::Clock::now());
    EXPECT_TRUE(tlsEcs.actorRegistry.get<PlayerTravelHandoffComp>(player).cancellationPending)
        << "the sweep must dispatch the replay synchronously while under the freeze cap";
    ASSERT_NO_FATAL_FAILURE(RunUntil([&] { return redis->commands.size() == 2; }));
    EXPECT_EQ(redis->commands.back(), firstRevocation)
        << "the replay must be byte-identical: same original, published fence, candidate and stamp";

    redis->Reply(":1\r\n");
    ASSERT_NO_FATAL_FAILURE(RunUntil([&] { return !tlsEcs.actorRegistry.any_of<PlayerTravelHandoffComp>(player); }));
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerFrozenComp>(player)) << "a confirmed revocation unfreezes in place";
    EXPECT_EQ(tlsEcs.actorRegistry.get<PlayerOwnerEpochComp>(player).handoffFence, candidate)
        << "the holder adopts the new H written by the revocation";
}

// 撤销脚本回 0 是明确拒绝(原资格已被别人轮换 / owner_epoch 已推进),重放只会再回 0:记 cancellationRefused,
// 冻结扫描不再重放,冻结到新 ctx 或硬上限。
TEST_F(LifecycleCoroutineTest, TravelAbortStopsReplayingOnceTheRevocationIsRefused)
{
    const auto player = FrozenPlayer();
    PlayerTravelOutcomeTestAccess::Abort(kExitPlayerId, "revocation refused regression");
    ASSERT_NO_FATAL_FAILURE(RunUntil([&] { return redis->commands.size() == 1; }));
    redis->Reply(":0\r\n");
    ASSERT_NO_FATAL_FAILURE(RunUntil([&] {
        const auto* travel = tlsEcs.actorRegistry.try_get<PlayerTravelHandoffComp>(player);
        return travel != nullptr && travel->cancellationRefused;
    }));

    PlayerLifecycleSystem::EnforceTravelFreezeCaps(travel_freeze_cap::Clock::now());
    EXPECT_FALSE(tlsEcs.actorRegistry.get<PlayerTravelHandoffComp>(player).cancellationPending)
        << "a refused revocation must not be replayed";
    RunPending();
    EXPECT_EQ(redis->commands.size(), 1u) << "no second revocation reaches Redis";
    EXPECT_TRUE((tlsEcs.actorRegistry.all_of<PlayerTravelHandoffComp, PlayerFrozenComp>(player)))
        << "stays frozen until a new context or the freeze cap";
}

// 核实归属与随后的恢复都没有结果时(cross-zone-scene-travel.md「2026-12-22 核实没有结果改由冻结扫描重做」):回调只记下还欠
// 一次核实、不重发,1s 冻结扫描按已固定的同一候选重做,恢复回 1 才解冻。修前重挂 30s 看门狗,首次核实晚于冻结 40s 时它到期
// 已过 70s 上限,一次丢包就把本可原地解冻的玩家销毁并踢线。
TEST_F(LifecycleCoroutineTest, TravelVerifyAndResumeAreRetriedByTheFreezeSweep)
{
    const auto player = PublishedPlayer();
    const auto before = travel_handoff_stats::Read();
    PlayerTravelOutcomeTestAccess::Resolve(kExitPlayerId, kPublishedAtMs, "verify retry regression",
                                           travel_outcome::Evidence::kFailed);
    ASSERT_NO_FATAL_FAILURE(RunUntil([&] { return redis->commands.size() == 1; }));
    const auto judge = redis->commands.front();
    ASSERT_EQ(judge.at(1), handoff_sql_barrier::kJudgeOutcomeLua);

    redis->Reply("-ERR injected judge failure\r\n");
    ASSERT_NO_FATAL_FAILURE(RunUntil([&] { return OwesVerification(player); }));
    EXPECT_EQ(redis->commands.size(), 1u) << "the reply callback must not resend; only the freeze sweep retries";
    SweepFrozenHandoffs();
    EXPECT_FALSE(OwesVerification(player)) << "the retry in flight is the owed one";
    ASSERT_NO_FATAL_FAILURE(RunUntil([&] { return redis->commands.size() == 2; }));
    EXPECT_EQ(redis->commands.back(), judge) << "the retry must be byte-identical: same fences, candidate and stamp";

    redis->Reply(UnchangedOwnershipReply());
    ASSERT_NO_FATAL_FAILURE(RunUntil([&] { return redis->commands.size() == 3; }));
    const auto resume = redis->commands.back();
    ASSERT_EQ(resume.at(1), handoff_sql_barrier::kResumeFenceLua);
    const auto candidate = tlsEcs.actorRegistry.get<PlayerTravelHandoffComp>(player).resumeFence;
    ASSERT_FALSE(candidate.empty());

    redis->Reply("-ERR injected resume failure\r\n");
    ASSERT_NO_FATAL_FAILURE(RunUntil([&] { return OwesVerification(player); }));
    EXPECT_TRUE(tlsEcs.actorRegistry.any_of<PlayerFrozenComp>(player)) << "stays frozen until the resume is confirmed";
    EXPECT_EQ(redis->commands.size(), 3u);
    SweepFrozenHandoffs();
    ASSERT_NO_FATAL_FAILURE(RunUntil([&] { return redis->commands.size() == 4; }));
    EXPECT_EQ(redis->commands.back(), resume);

    redis->Reply(":1\r\n");
    ASSERT_NO_FATAL_FAILURE(RunUntil([&] { return !tlsEcs.actorRegistry.any_of<PlayerTravelHandoffComp>(player); }));
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerFrozenComp>(player));
    EXPECT_EQ(tlsEcs.actorRegistry.get<PlayerOwnerEpochComp>(player).handoffFence, candidate);
    const auto after = travel_handoff_stats::Read();
    EXPECT_EQ(after.verifyDeferred, before.verifyDeferred + 2);
    EXPECT_EQ(after.aborted, before.aborted + 1);
}

// 写标记的命令还没回来时路由把玩家放回了本节点(先核实),随后写标记被拒、转中止(再撤销):两条命令排队,取证先把原件换成 R,
// 后到的撤销因此回 0、不再重放。取证的结论在撤销在途时回来,不能并发恢复,记下还欠一次核实,撤销回来后由冻结扫描重做。
// 修前这里直接返回:EnterScene 没发、没有应答看门狗,再没有人恢复,玩家冻满上限被销毁。
TEST_F(LifecycleCoroutineTest, TravelVerifyIsRetriedAfterAConcurrentRevocationIsRefused)
{
    const auto player = PublishedPlayer();
    const auto before = travel_handoff_stats::Read();
    PlayerTravelOutcomeTestAccess::Resolve(kExitPlayerId, kPublishedAtMs, "placed back while aborting",
                                           travel_outcome::Evidence::kSucceeded);
    PlayerTravelOutcomeTestAccess::Abort(kExitPlayerId, "mark write rejected");
    ASSERT_TRUE(tlsEcs.actorRegistry.get<PlayerTravelHandoffComp>(player).cancellationPending);
    ASSERT_NO_FATAL_FAILURE(RunUntil([&] { return redis->commands.size() == 1; }));
    const auto judge = redis->commands.front();
    ASSERT_EQ(judge.at(1), handoff_sql_barrier::kJudgeOutcomeLua);

    redis->Reply(UnchangedOwnershipReply());
    ASSERT_NO_FATAL_FAILURE(RunUntil([&] { return redis->commands.size() == 2; }));
    ASSERT_EQ(redis->commands.back().at(1), handoff_sql_barrier::kRevokeFenceLua);
    EXPECT_TRUE(OwesVerification(player));
    EXPECT_TRUE(tlsEcs.actorRegistry.get<PlayerTravelHandoffComp>(player).resumeFence.empty())
        << "must not resume while the revocation is in flight";

    redis->Reply(":0\r\n");
    ASSERT_NO_FATAL_FAILURE(RunUntil([&] {
        const auto* travel = tlsEcs.actorRegistry.try_get<PlayerTravelHandoffComp>(player);
        return travel != nullptr && travel->cancellationRefused;
    }));
    SweepFrozenHandoffs();
    ASSERT_NO_FATAL_FAILURE(RunUntil([&] { return redis->commands.size() == 3; }));
    EXPECT_EQ(redis->commands.back(), judge);

    redis->Reply(UnchangedOwnershipReply());
    ASSERT_NO_FATAL_FAILURE(RunUntil([&] { return redis->commands.size() == 4; }));
    ASSERT_EQ(redis->commands.back().at(1), handoff_sql_barrier::kResumeFenceLua);
    redis->Reply(":1\r\n");
    ASSERT_NO_FATAL_FAILURE(RunUntil([&] { return !tlsEcs.actorRegistry.any_of<PlayerTravelHandoffComp>(player); }));
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerFrozenComp>(player));
    const auto after = travel_handoff_stats::Read();
    EXPECT_EQ(after.resolvedInPlace, before.resolvedInPlace + 1) << "the recorded success evidence must survive the retry";
    EXPECT_EQ(after.aborted, before.aborted);
}

TEST_F(LifecycleCoroutineTest, SessionCredentialWaitsForSqlBeforeFencedWrite)
{
    const auto baseline = PlayerLifecycleSystem::ExitReleaseMarksInFlight();
    EndSession();
    ASSERT_NO_FATAL_FAILURE(RunUntil([&] { return redis->commands.size() == 1; }));
    EXPECT_EQ(redis->commands.front().front(), "HGET");
    EXPECT_EQ(PlayerLifecycleSystem::ExitReleaseMarksInFlight(), baseline + 1);
    ReplyFence();
    ASSERT_NO_FATAL_FAILURE(RunUntil([&] { return store.sent.size() == 1; }));
    EXPECT_TRUE(store.sent.front().request.release());
    EXPECT_EQ(store.sent.front().request.owner_epoch(), kDirectEpoch);
    EXPECT_EQ(redis->commands.size(), 1u);
    EXPECT_EQ(PlayerLifecycleSystem::ExitReleaseMarksInFlight(), baseline + 1);
    store.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    ASSERT_NO_FATAL_FAILURE(RunUntil([&] { return redis->commands.size() == 2; }));
    const auto& args = redis->commands.back();
    EXPECT_EQ(args.at(1), handoff_sql_barrier::kCredentialMarkLua);
    EXPECT_NE(std::find(args.begin(), args.end(), kFence), args.end());
    EXPECT_EQ(PlayerLifecycleSystem::ExitReleaseMarksInFlight(), baseline + 1);
    redis->Reply(":1\r\n");
    ASSERT_NO_FATAL_FAILURE(RunUntil([&] { return PlayerLifecycleSystem::ExitReleaseMarksInFlight() == baseline; }));
}

TEST_F(LifecycleCoroutineTest, SessionCredentialRechecksNewLocalHolder)
{
    const auto baseline = PlayerLifecycleSystem::ExitReleaseMarksInFlight();
    EndSession();
    ASSERT_NO_FATAL_FAILURE(RunUntil([&] { return redis->commands.size() == 1; }));
    const auto player = MakeOnlinePlayer(kNewerSession);
    ReplyFence();
    ASSERT_NO_FATAL_FAILURE(RunUntil([&] { return PlayerLifecycleSystem::ExitReleaseMarksInFlight() == baseline; }));
    EXPECT_TRUE(tlsEcs.actorRegistry.valid(player));
    EXPECT_TRUE(store.sent.empty());
    EXPECT_EQ(redis->commands.size(), 1u);
}

TEST_F(LifecycleCoroutineTest, SessionCredentialStopKeepsSqlInFlightUntilItsReply)
{
    const auto baseline = PlayerLifecycleSystem::ExitReleaseMarksInFlight();
    EndSession();
    ASSERT_NO_FATAL_FAILURE(RunUntil([&] { return redis->commands.size() == 1; }));
    ReplyFence();
    ASSERT_NO_FATAL_FAILURE(RunUntil([&] { return store.sent.size() == 1; }));
    tasks.StopAll();
    EXPECT_EQ(PlayerLifecycleSystem::ExitReleaseMarksInFlight(), baseline + 1);
    store.Reply(playerstore::SAVE_PLAYER_COMMITTED);
    EXPECT_EQ(PlayerLifecycleSystem::ExitReleaseMarksInFlight(), baseline);
    RunPending();
    EXPECT_EQ(redis->commands.size(), 1u);
}

TEST_F(LifecycleCoroutineTest, RelocateSupersededMarkStillAsksSceneManagerAndTracksItsReply)
{
    ASSERT_NO_FATAL_FAILURE(BeginRelocate());
    redis->Reply(":-2\r\n");
    ASSERT_NO_FATAL_FAILURE(RunUntil([&] { return sceneManager.pending->size() == 1; }));
    const auto awaiting = PlayerLifecycleSystem::PeekRelocateConfirm(kExitPlayerId);
    ASSERT_TRUE(awaiting);
    EXPECT_EQ(awaiting->markWrite, relocate_confirm::MarkWrite::kSuperseded);
    EXPECT_EQ(awaiting->phase, relocate_confirm::Phase::kAwaitingReply);
    EXPECT_EQ(awaiting->correlationId, sceneManager.pending->front().request.correlation_id());
    EXPECT_NE(awaiting->correlationId, 0u);
    sceneManager.Complete(/*withRedirect=*/false);
    ASSERT_NO_FATAL_FAILURE(RunUntil([] {
        const auto entry = PlayerLifecycleSystem::PeekRelocateConfirm(kExitPlayerId);
        return entry && entry->completionSeen;
    }));
    const auto verifying = PlayerLifecycleSystem::PeekRelocateConfirm(kExitPlayerId);
    ASSERT_TRUE(verifying);
    EXPECT_EQ(verifying->phase, relocate_confirm::Phase::kVerifying);
}

TEST_F(LifecycleCoroutineTest, RelocateStopLeavesConfirmationAndLateMarkCannotDispatch)
{
    ASSERT_NO_FATAL_FAILURE(BeginRelocate());
    const auto before = tlsPlayerRedis.stats().nullReplies;
    tasks.StopAll();
    redis->Disconnect();
    ASSERT_NO_FATAL_FAILURE(RunUntil([&] { return tlsPlayerRedis.stats().nullReplies > before; }));
    RunPending();
    EXPECT_TRUE(sceneManager.pending->empty());
    const auto tracked = PlayerLifecycleSystem::PeekRelocateConfirm(kExitPlayerId);
    ASSERT_TRUE(tracked);
    EXPECT_EQ(tracked->phase, relocate_confirm::Phase::kMarkWriting);
    EXPECT_EQ(tracked->correlationId, 0u);
}

// ============================================================================
// Test bootstrap
// ============================================================================
TEST(LocalNodeInfoTest, SurvivesEcsClear)
{
    TestLocalNodeInfo().set_zone_id(9);
    TestLocalNodeInfo().set_node_id(31);
    tlsEcs.Clear();
    EXPECT_EQ(&GetNodeInfo(), &TestLocalNodeInfo());
    EXPECT_EQ(GetZoneId(), 9u);
    EXPECT_EQ(GetNodeInfo().node_id(), 31u);
}


TEST(LocalNodeInfoTest, UninstalledIsReadOnlyDefault)
{
    InstallLocalNodeInfo(nullptr);
    EXPECT_EQ(&GetNodeInfo(), &NodeInfo::default_instance());
    EXPECT_EQ(GetZoneId(), 0u);
    InstallLocalNodeInfo(&TestLocalNodeInfo());
    EXPECT_EQ(&GetNodeInfo(), &TestLocalNodeInfo());
}


TEST(ServiceNodeSnapshotTest, UpsertKeepsOneSnapshotPerUuid)
{
    ServiceNodeSnapshot snapshot;
    NodeInfo first;
    first.set_node_uuid("first");
    first.mutable_endpoint()->set_port(10001);
    EXPECT_FALSE(snapshot.HasNodesOfType(SceneNodeService));
    EXPECT_EQ(snapshot.Upsert(SceneNodeService, first), ServiceNodeSnapshot::UpsertResult::kAdded);
    first.mutable_endpoint()->set_port(10002);
    EXPECT_EQ(snapshot.Upsert(SceneNodeService, first), ServiceNodeSnapshot::UpsertResult::kUpdated);
    ASSERT_EQ(snapshot.NodesOfType(SceneNodeService).size(), 1);
    EXPECT_EQ(snapshot.NodesOfType(SceneNodeService).Get(0).endpoint().port(), 10002u);

    NodeInfo second;
    second.set_node_uuid("second");
    EXPECT_EQ(snapshot.Upsert(SceneNodeService, second), ServiceNodeSnapshot::UpsertResult::kAdded);
    EXPECT_EQ(snapshot.NodesOfType(SceneNodeService).size(), 2);
    EXPECT_TRUE(snapshot.HasNodesOfType(SceneNodeService));
    EXPECT_FALSE(snapshot.HasNodesOfType(GateNodeService));
}

TEST(ServiceNodeSnapshotTest, RemovePreservesOtherNodesAndTypes)
{
    ServiceNodeSnapshot snapshot;
    NodeInfo first;
    first.set_node_uuid("first");
    NodeInfo second;
    second.set_node_uuid("second");
    snapshot.Upsert(SceneNodeService, first);
    snapshot.Upsert(SceneNodeService, second);
    snapshot.Upsert(GateNodeService, first);

    EXPECT_EQ(snapshot.Remove(SceneNodeService, "first"), 1);
    EXPECT_EQ(snapshot.Remove(SceneNodeService, "first"), 0);
    ASSERT_EQ(snapshot.NodesOfType(SceneNodeService).size(), 1);
    EXPECT_EQ(snapshot.NodesOfType(SceneNodeService).Get(0).node_uuid(), "second");
    EXPECT_EQ(snapshot.NodesOfType(GateNodeService).size(), 1);
    EXPECT_EQ(snapshot.Remove(SceneNodeService, "second"), 1);
    EXPECT_FALSE(snapshot.HasNodesOfType(SceneNodeService));
}

TEST(ServiceNodeSnapshotTest, InvalidNodeTypesAreEmptyAndRejectWrites)
{
    ServiceNodeSnapshot snapshot;
    NodeInfo node;
    node.set_node_uuid("valid");
    snapshot.Upsert(SceneNodeService, node);
    for (uint32_t invalid : {static_cast<uint32_t>(eNodeType_ARRAYSIZE), UINT32_MAX})
    {
        EXPECT_TRUE(snapshot.NodesOfType(invalid).empty());
        EXPECT_FALSE(snapshot.HasNodesOfType(invalid));
        EXPECT_EQ(snapshot.Upsert(invalid, node), ServiceNodeSnapshot::UpsertResult::kRejected);
        EXPECT_EQ(snapshot.Remove(invalid, node.node_uuid()), 0);
    }
    EXPECT_EQ(snapshot.NodesOfType(SceneNodeService).size(), 1);
}

int main(int argc, char** argv)
{
    ::testing::InitGoogleTest(&argc, argv);
    InstallLocalNodeInfo(&TestLocalNodeInfo());
    ::testing::UnitTest::GetInstance()->listeners().Append(new LocalNodeInfoResetListener);
    const int result = RUN_ALL_TESTS();
    InstallLocalNodeInfo(nullptr);
    return result;
}

// ============================================================================
// 进场链余项 c / d 的 C++ 部分(docs/design/scene-enter-chain-residuals.md §4.7 / §5.7)。
// 本文件有别的会话的大量在途改动,本节只在文件末尾追加:ReleasePlayer 归属栅栏(纯判定 + 库函数接缝)、
// 发往 scene_manager 的请求盖章(enter_fence::ActingLoginGeneration)、scene_manager 私有码 25。
// 宿主里没有 Redis:会走到退出的释放类用例先 MarkPersisted,让退出走快路径同步收尾(不碰 Redis 客户端)。
// 这样不带栅栏的旧逻辑在这些用例上只会断言失败(实体被销毁),不会因空 Redis 客户端崩溃。
// ============================================================================
#include "services/scene/player/system/release_fence.h"

namespace
{
namespace rf = release_fence;

constexpr rf::Verdict kAllReleaseVerdicts[] = {
    rf::Verdict::kRelease,
    rf::Verdict::kReleaseUnversioned,
    rf::Verdict::kReleaseCacheUnknown,
    rf::Verdict::kSkipHandoffInFlight,
    rf::Verdict::kSkipStaleRelease,
    rf::Verdict::kSkipAheadOfHolder,
};
static_assert(std::size(kAllReleaseVerdicts) == rf::kVerdictCount, "新增结论时补进这张表,并补判定用例");

constexpr uint64_t kReleaseExpectedEpoch = 5; // E:scene_manager 本次落点 CAS 用过的观察值

uint64_t ReleaseVerdictCount(const release_fence_stats::Snapshot &snapshot, rf::Verdict verdict)
{
    return snapshot.verdicts[static_cast<std::size_t>(verdict)];
}

// 在线实体(kExitPlayerId,绑定 session)+ 缓存 owner_epoch(0 = 不挂组件)+ "盘上已是同一份"。
bool MakeReleaseTarget(uint64_t cachedOwnerEpoch, entt::entity &player, SessionId session = kSessionAtExit)
{
    player = MakeOnlinePlayer(session);
    if (cachedOwnerEpoch != 0)
    {
        tlsEcs.actorRegistry.emplace<PlayerOwnerEpochComp>(player).epoch = cachedOwnerEpoch;
    }
    return MarkPersisted(player);
}

void ReleaseFromSceneManager(uint64_t expectedOwnerEpoch)
{
    PlayerLifecycleSystem::HandleReleaseFromSceneManager(kExitPlayerId, expectedOwnerEpoch, /*targetSceneId=*/42,
                                                         /*targetNodeId=*/"node-target");
}

// 被忽略的释放零副作用:实体与会话映射都还在,没有挂上退出标记。调用方先 ASSERT 实体有效。
void ExpectEntityUntouched(entt::entity player, SessionId session)
{
    EXPECT_EQ(tlsEcs.GetPlayer(kExitPlayerId), player);
    EXPECT_EQ(SessionMap().count(session), 1u);
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<UnregisterPlayer>(player));
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerExitIntentComp>(player));
}

// 被执行的释放走了 kReleasedByTransfer 退出:宿主里快路径同步收尾、实体销毁;A1′ 按"原因不在可写集合"跳过
// (released_by_transfer 不写断线释放标记),据此确认退出原因。
void ExpectReleasedByTransfer(entt::entity player, SessionId session, const exit_release_stats::Snapshot &before)
{
    EXPECT_FALSE(tlsEcs.actorRegistry.valid(player));
    EXPECT_EQ(tlsEcs.playerList.count(kExitPlayerId), 0u);
    EXPECT_EQ(SessionMap().count(session), 0u);
    const auto skipCause = static_cast<std::size_t>(erm::ExitReleaseDecision::kSkipCause);
    EXPECT_EQ(exit_release_stats::Read().decisions[skipCause], before.decisions[skipCause] + 1)
        << "退出原因必须是 released_by_transfer(A1′ 按原因跳过)";
}
} // namespace

TEST(ReleaseFence, DecideTableEveryCell)
{
    constexpr uint64_t E = kReleaseExpectedEpoch;
    for (const uint64_t cached : {uint64_t{0}, E - 1, E, E + 2})
    {
        // 第 1 行:交接在途先于一切比较。
        for (const uint64_t expected : {uint64_t{0}, E})
        {
            EXPECT_EQ(rf::Decide(expected, cached, /*handoffRequested=*/true), rf::Verdict::kSkipHandoffInFlight)
                << "expected=" << expected << " cached=" << cached;
        }
        // 第 2 行:期望 0(旧版 scene_manager)按旧行为释放,先于缓存判断。
        EXPECT_EQ(rf::Decide(0, cached, false), rf::Verdict::kReleaseUnversioned) << "cached=" << cached;
    }
    EXPECT_EQ(rf::Decide(E, 0, false), rf::Verdict::kReleaseCacheUnknown) << "第 3 行:缓存 0(含组件缺失)按旧行为释放";
    EXPECT_EQ(rf::Decide(E, E, false), rf::Verdict::kRelease) << "第 4 行:缓存恰好是那一代";
    EXPECT_EQ(rf::Decide(E, E + 2, false), rf::Verdict::kSkipStaleRelease) << "第 5 行:已采纳回滚 / 回流重载,迟到的旧释放";
    EXPECT_EQ(rf::Decide(E, E - 1, false), rf::Verdict::kSkipAheadOfHolder) << "第 6 行:期望超前于缓存,生产构造不出";
    static_assert(rf::Decide(5, 5, false) == rf::Verdict::kRelease &&
                      rf::Decide(5, 7, false) == rf::Verdict::kSkipStaleRelease &&
                      rf::Decide(5, 7, true) == rf::Verdict::kSkipHandoffInFlight,
                  "判定必须能在编译期求值(纯函数)");

    // 只有前三种结论执行退出;越界按不释放(fail-closed:退出是破坏性动作)。
    for (const auto verdict : kAllReleaseVerdicts)
    {
        const bool expectRelease = verdict == rf::Verdict::kRelease || verdict == rf::Verdict::kReleaseUnversioned ||
                                   verdict == rf::Verdict::kReleaseCacheUnknown;
        EXPECT_EQ(rf::Releases(verdict), expectRelease) << rf::VerdictName(verdict);
    }
    EXPECT_FALSE(rf::Releases(rf::Verdict::kCount));
}

TEST(ReleaseFence, NamesCoverEveryValue)
{
    for (std::size_t i = 0; i < rf::kVerdictCount; ++i)
    {
        const auto verdict = kAllReleaseVerdicts[i];
        EXPECT_EQ(static_cast<std::size_t>(verdict), i) << "表按枚举序排列";
        EXPECT_STRNE(rf::VerdictName(verdict), "?");
        for (std::size_t j = 0; j < i; ++j)
        {
            EXPECT_STRNE(rf::VerdictName(kAllReleaseVerdicts[j]), rf::VerdictName(verdict)) << "汇总行 key 不得重名";
        }
    }
    EXPECT_STREQ(rf::VerdictName(rf::Verdict::kCount), "?") << "越界不能读出数组外";
    // 名字是 [ReleaseFence] 汇总行的 key(运维检索),钉住三个告警项的原文。
    EXPECT_STREQ(rf::VerdictName(rf::Verdict::kSkipStaleRelease), "skip_stale_release");
    EXPECT_STREQ(rf::VerdictName(rf::Verdict::kSkipAheadOfHolder), "skip_ahead_of_holder");
    EXPECT_STREQ(rf::VerdictName(rf::Verdict::kReleaseCacheUnknown), "release_cache_unknown");
}

TEST(ReleaseFence, SummaryEscalatesOnlyOnAnomalies)
{
    for (const auto verdict : kAllReleaseVerdicts)
    {
        const bool expectAlarming = verdict == rf::Verdict::kReleaseCacheUnknown ||
                                    verdict == rf::Verdict::kSkipStaleRelease ||
                                    verdict == rf::Verdict::kSkipAheadOfHolder;
        EXPECT_EQ(rf::Alarming(verdict), expectAlarming) << rf::VerdictName(verdict);
    }
    release_fence_stats::Snapshot previous;
    release_fence_stats::Snapshot next = previous;
    next.verdicts[static_cast<std::size_t>(rf::Verdict::kRelease)] += 3;
    next.verdicts[static_cast<std::size_t>(rf::Verdict::kReleaseUnversioned)] += 1;
    next.verdicts[static_cast<std::size_t>(rf::Verdict::kSkipHandoffInFlight)] += 2;
    next.notFound += 4;
    EXPECT_FALSE(next.AlarmingIncreaseSince(previous)) << "常态计数增长打 INFO";
    next.verdicts[static_cast<std::size_t>(rf::Verdict::kSkipStaleRelease)] += 1;
    EXPECT_TRUE(next.AlarmingIncreaseSince(previous)) << "迟到的旧释放被挡下:升 WARN";
}

TEST(ReleaseFenceEcs, LateReleaseAfterRollbackAdoptKeepsEntity)
{
    // 主时序(设计 §4.1):B5 采纳之后 —— 缓存已抬到 E+2、交接组件已摘(IsHandoffRequested 为假),迟到的释放带 E。
    // 宿主里真实 B5 成功采纳会强制写 Redis(没有客户端),所以直接构造采纳之后的实体;"先抬 epoch、后摘交接组件"
    // 的顺序由 ResolveTravelOutcome 那里的注释钉住。
    ScopedPersistedPlayerCleanup cleanup;
    entt::entity player{entt::null};
    ASSERT_TRUE(MakeReleaseTarget(kReleaseExpectedEpoch + 2, player));
    ASSERT_FALSE(PlayerLifecycleSystem::IsHandoffRequested(player));
    const auto before = release_fence_stats::Read();

    ReleaseFromSceneManager(kReleaseExpectedEpoch);

    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player)) << "采纳回滚后仍持有归属的实体不得被迟到的旧释放退掉";
    ExpectEntityUntouched(player, kSessionAtExit);
    EXPECT_EQ(tlsEcs.actorRegistry.get<PlayerOwnerEpochComp>(player).epoch, kReleaseExpectedEpoch + 2)
        << "只读缓存,不采纳、不改写";
    const auto after = release_fence_stats::Read();
    EXPECT_EQ(ReleaseVerdictCount(after, rf::Verdict::kSkipStaleRelease),
              ReleaseVerdictCount(before, rf::Verdict::kSkipStaleRelease) + 1);
}

TEST(ReleaseFenceEcs, LateReleaseOnReturnedEntityIgnored)
{
    // 变体 C(回流):换到别处成功(E+1)后约 6s 内又换回本节点(铸 E+2),本节点新载入的实体带着新会话与 E+2;
    // 还在重试的旧释放(期望 E)此时才到。
    ScopedPersistedPlayerCleanup cleanup;
    entt::entity player{entt::null};
    ASSERT_TRUE(MakeReleaseTarget(kReleaseExpectedEpoch + 2, player, kNewerSession));
    auto &identity = tlsEcs.actorRegistry.emplace<PlayerLoginIdentityComp>(player);
    identity.sessionId = kNewerSession;
    identity.loginGeneration = 9;
    const auto before = release_fence_stats::Read();

    ReleaseFromSceneManager(kReleaseExpectedEpoch);

    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player)) << "回流后新载入的实体不得被旧释放退掉";
    ExpectEntityUntouched(player, kNewerSession);
    const auto &identityAfter = tlsEcs.actorRegistry.get<PlayerLoginIdentityComp>(player);
    EXPECT_EQ(identityAfter.sessionId, kNewerSession);
    EXPECT_EQ(identityAfter.loginGeneration, 9u);
    EXPECT_EQ(ReleaseVerdictCount(release_fence_stats::Read(), rf::Verdict::kSkipStaleRelease),
              ReleaseVerdictCount(before, rf::Verdict::kSkipStaleRelease) + 1);
}

TEST(ReleaseFenceEcs, EqualEpochReleases)
{
    ScopedPersistedPlayerCleanup cleanup;
    PlayerStoreDirectFixture store;
    entt::entity player{entt::null};
    ASSERT_TRUE(MakeReleaseTarget(kReleaseExpectedEpoch, player));
    ASSERT_TRUE(SeedCurrentPlayerStore(player));
    const auto exitBefore = exit_release_stats::Read();
    const auto before = release_fence_stats::Read();

    ReleaseFromSceneManager(kReleaseExpectedEpoch);
    ASSERT_NO_FATAL_FAILURE(CommitPendingExit(store, player));

    ExpectReleasedByTransfer(player, kSessionAtExit, exitBefore);
    EXPECT_EQ(ReleaseVerdictCount(release_fence_stats::Read(), rf::Verdict::kRelease),
              ReleaseVerdictCount(before, rf::Verdict::kRelease) + 1);
}

TEST(ReleaseFenceEcs, UnversionedReleaseKeepsLegacy)
{
    // 旧版 scene_manager 不带期望值(0):按旧行为释放并计数。
    ScopedPersistedPlayerCleanup cleanup;
    PlayerStoreDirectFixture store;
    entt::entity player{entt::null};
    ASSERT_TRUE(MakeReleaseTarget(kReleaseExpectedEpoch, player));
    ASSERT_TRUE(SeedCurrentPlayerStore(player));
    const auto exitBefore = exit_release_stats::Read();
    const auto before = release_fence_stats::Read();

    ReleaseFromSceneManager(/*expectedOwnerEpoch=*/0);
    ASSERT_NO_FATAL_FAILURE(CommitPendingExit(store, player));

    ExpectReleasedByTransfer(player, kSessionAtExit, exitBefore);
    EXPECT_EQ(ReleaseVerdictCount(release_fence_stats::Read(), rf::Verdict::kReleaseUnversioned),
              ReleaseVerdictCount(before, rf::Verdict::kReleaseUnversioned) + 1);
}

TEST(ReleaseFenceEcs, CacheUnknownDiscardsWithoutSavingOrWritingExitMark)
{
    // 新存盘规格player-save-direct-commit.md §4：E为空是INVALID，不碰库，退出放弃本笔。
    // 释放栅栏仍记录cache_unknown，但不能据旧快照伪造SQL写权或已提交退出证据。
    ScopedPersistedPlayerCleanup cleanup;
    PlayerStoreDirectFixture store;
    entt::entity player{entt::null};
    ASSERT_TRUE(MakeReleaseTarget(/*cachedOwnerEpoch=*/0, player));
    ASSERT_FALSE(tlsEcs.actorRegistry.any_of<PlayerOwnerEpochComp>(player));
    const auto exitBefore = exit_release_stats::Read();
    const auto before = release_fence_stats::Read();

    ReleaseFromSceneManager(kReleaseExpectedEpoch);

    EXPECT_FALSE(tlsEcs.actorRegistry.valid(player));
    EXPECT_EQ(tlsEcs.playerList.count(kExitPlayerId), 0u);
    EXPECT_EQ(SessionMap().count(kSessionAtExit), 0u);
    EXPECT_TRUE(store.sent.empty()) << "未知epoch不能发出SQL存盘或release";
    EXPECT_FALSE(PlayerLifecycleSystem::PlayerStore().HasUnsettled(kExitPlayerId));
    EXPECT_EQ(exit_release_stats::Read().decisions, exitBefore.decisions)
        << "废黜丢弃不是已提交退出，不写A1′标记";
    EXPECT_EQ(ReleaseVerdictCount(release_fence_stats::Read(), rf::Verdict::kReleaseCacheUnknown),
              ReleaseVerdictCount(before, rf::Verdict::kReleaseCacheUnknown) + 1);
}

TEST(ReleaseFenceEcs, AheadOfHolderIgnored)
{
    ScopedPersistedPlayerCleanup cleanup;
    entt::entity player{entt::null};
    ASSERT_TRUE(MakeReleaseTarget(kReleaseExpectedEpoch, player));
    const auto before = release_fence_stats::Read();

    ReleaseFromSceneManager(kReleaseExpectedEpoch + 1);

    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player)) << "期望超前于缓存:退出要求严格相等,忽略";
    ExpectEntityUntouched(player, kSessionAtExit);
    EXPECT_EQ(tlsEcs.actorRegistry.get<PlayerOwnerEpochComp>(player).epoch, kReleaseExpectedEpoch);
    EXPECT_EQ(ReleaseVerdictCount(release_fence_stats::Read(), rf::Verdict::kSkipAheadOfHolder),
              ReleaseVerdictCount(before, rf::Verdict::kSkipAheadOfHolder) + 1);
}

TEST(ReleaseFenceEcs, HandoffInFlightStillIgnored)
{
    // 现有守卫,语义不变:交接已发起的实体不论期望值多少都不走退出。
    ScopedPersistedPlayerCleanup cleanup;
    entt::entity player{entt::null};
    ASSERT_TRUE(MakeReleaseTarget(kReleaseExpectedEpoch, player));
    AttachHandoff(player, /*correlationId=*/0);
    ASSERT_TRUE(PlayerLifecycleSystem::IsHandoffRequested(player));
    const auto before = release_fence_stats::Read();

    for (const uint64_t expected : {uint64_t{0}, kReleaseExpectedEpoch, kReleaseExpectedEpoch + 2})
    {
        ReleaseFromSceneManager(expected);
        ASSERT_TRUE(tlsEcs.actorRegistry.valid(player)) << "expected=" << expected;
    }

    ExpectEntityUntouched(player, kSessionAtExit);
    ASSERT_TRUE((tlsEcs.actorRegistry.all_of<PlayerTravelHandoffComp, PlayerFrozenComp>(player)))
        << "交接与冻结组件原样保留,去留只由 EnterScene 应答与看门狗裁决";
    EXPECT_EQ(tlsEcs.actorRegistry.get<PlayerTravelHandoffComp>(player).requestedAtMs, 1000u);
    EXPECT_EQ(ReleaseVerdictCount(release_fence_stats::Read(), rf::Verdict::kSkipHandoffInFlight),
              ReleaseVerdictCount(before, rf::Verdict::kSkipHandoffInFlight) + 3);
}

TEST(ReleaseFenceEcs, StaleReleaseOnExitingEntityDoesNotMerge)
{
    // 退出中(重存到上限、被保留)的实体缓存 E+2,迟到的旧释放带 E:不得进 HandleExitGameNode。
    // 不带栅栏时会合并原因并触发超限重踢,快路径收尾后实体被销毁。
    ScopedPersistedPlayerCleanup cleanup;
    const auto player = MakeExitingPlayer(kSessionAtExit, kSessionAtExit);
    tlsEcs.actorRegistry.emplace<PlayerOwnerEpochComp>(player).epoch = kReleaseExpectedEpoch + 2;
    tlsEcs.actorRegistry.get<PlayerExitIntentComp>(player).resaveRounds = player_exit::kMaxExitResaveRounds;
    ASSERT_TRUE(MarkPersisted(player));
    const PlayerExitIntentComp intentBefore = tlsEcs.actorRegistry.get<PlayerExitIntentComp>(player);
    const auto persistBefore = exit_persist_stats::Read();
    const auto before = release_fence_stats::Read();

    ReleaseFromSceneManager(kReleaseExpectedEpoch);

    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player)) << "被忽略的释放不得推动退出收尾";
    EXPECT_TRUE(tlsEcs.actorRegistry.any_of<UnregisterPlayer>(player)) << "原有退出照常在途,不被摘也不被重挂";
    const auto *intent = tlsEcs.actorRegistry.try_get<PlayerExitIntentComp>(player);
    ASSERT_NE(intent, nullptr);
    EXPECT_EQ(intent->cause, intentBefore.cause);
    EXPECT_EQ(intent->releaseMarkSuppressed, intentBefore.releaseMarkSuppressed);
    EXPECT_EQ(intent->suppressedBy, intentBefore.suppressedBy);
    EXPECT_EQ(intent->resaveRounds, intentBefore.resaveRounds) << "不触发超限重踢(轮次不清零)";
    EXPECT_EQ(exit_persist_stats::Read().exhaustedRekick, persistBefore.exhaustedRekick);
    EXPECT_EQ(ReleaseVerdictCount(release_fence_stats::Read(), rf::Verdict::kSkipStaleRelease),
              ReleaseVerdictCount(before, rf::Verdict::kSkipStaleRelease) + 1);
}

TEST(ReleaseFenceEcs, PlayerNotOnThisNodeIsIdempotent)
{
    ScopedPersistedPlayerCleanup cleanup;
    tlsEcs.Clear();
    SessionMap().clear();
    const auto before = release_fence_stats::Read();

    ReleaseFromSceneManager(kReleaseExpectedEpoch);

    const auto after = release_fence_stats::Read();
    EXPECT_EQ(after.notFound, before.notFound + 1);
    EXPECT_EQ(after.verdicts, before.verdicts) << "找不到实体时不做判定";
}

TEST(ActingLoginGeneration, NoIdentityComponentYieldsZero)
{
    EXPECT_EQ(ef::ActingLoginGeneration(nullptr, kSessionAtExit), 0u);
    static_assert(ef::ActingLoginGeneration(nullptr, kSessionAtExit) == 0, "纯函数,可在编译期求值");
}

TEST(ActingLoginGeneration, SessionMismatchYieldsZero)
{
    PlayerLoginIdentityComp identity;
    identity.sessionId = kSessionAtExit;
    identity.loginGeneration = 9;
    EXPECT_EQ(ef::ActingLoginGeneration(&identity, kNewerSession), 0u) << "请求会话不是实体已放行的那一条:不冒用它的代次";
    EXPECT_EQ(ef::ActingLoginGeneration(&identity, 0), 0u);
    EXPECT_EQ(ef::ActingLoginGeneration(&identity, kInvalidSessionId), 0u);

    // 两边都"没有会话"不算同一会话(与 player_exit::IsBoundSession 同一口径)。
    PlayerLoginIdentityComp unbound;
    unbound.sessionId = kInvalidSessionId;
    unbound.loginGeneration = 9;
    EXPECT_EQ(ef::ActingLoginGeneration(&unbound, kInvalidSessionId), 0u);
    unbound.sessionId = 0;
    EXPECT_EQ(ef::ActingLoginGeneration(&unbound, 0), 0u);
}

TEST(ActingLoginGeneration, MatchingSessionYieldsGeneration)
{
    PlayerLoginIdentityComp identity;
    identity.sessionId = kSessionAtExit;
    identity.loginGeneration = 9;
    EXPECT_EQ(ef::ActingLoginGeneration(&identity, kSessionAtExit), 9u);
    identity.loginGeneration = 0;
    EXPECT_EQ(ef::ActingLoginGeneration(&identity, kSessionAtExit), 0u) << "身份没有代次(旧版 login 放行的)就如实给 0";
    // 编译期可求值由 NoIdentityComponentYieldsZero 里 nullptr 那条 static_assert 守着:身份组件 2026-11-20 起带 gate 实例
    // (std::string),不再能做 constexpr 变量取地址(scene-enter-chain-residuals.md §14)。
}

// ===========================================================================
// 会话结束释放(ReleasePlayerRequest.session_ended)与回档证据计数
// (docs/design/location-release-binding.md §3.3、§3.7;审计 data-overwrite-rollback-audit-20261018.md §2.1)。
//
// scene_manager 的 LeaveScene 拿不到"持有者已释放"证据时请持有节点释放:持有 → 按客户端断线退出(存盘后 A1′ 写标记);
// 完全不持有 → 按 owner_epoch 条件补写凭证标记;交接在途 / 代际不等 → 不动。宿主没有 Redis:标记写一律走"写不成"
// 分支,用例只看判定与计数。
// ===========================================================================

namespace
{
constexpr rf::SessionEndedCredential kAllSessionEndedCredentials[] = {
    rf::SessionEndedCredential::kWrite,
    rf::SessionEndedCredential::kSkipUnversioned,
    rf::SessionEndedCredential::kSkipLocalHolder,
    rf::SessionEndedCredential::kSkipMarkDisabled,
    rf::SessionEndedCredential::kSkipDevBypass,
    rf::SessionEndedCredential::kSkipIdentity,
};
static_assert(std::size(kAllSessionEndedCredentials) == rf::kSessionEndedCredentialCount,
              "新增凭证结论时补进这张表,并补判定用例");

uint64_t CredentialCount(const release_fence_stats::Snapshot &snapshot, rf::SessionEndedCredential decision)
{
    return snapshot.credentialDecisions[static_cast<std::size_t>(decision)];
}

uint64_t CredentialWriteOutcomes(const release_fence_stats::Snapshot &snapshot)
{
    return snapshot.credentialWritten + snapshot.credentialEpochMoved + snapshot.credentialSuperseded +
           snapshot.credentialFailed;
}

constexpr rf::CredentialQualification kAllCredentialQualifications[] = {
    rf::CredentialQualification::kQualified,
    rf::CredentialQualification::kReadFailed,
    rf::CredentialQualification::kHolderAppeared,
    rf::CredentialQualification::kNoQualification,
    rf::CredentialQualification::kMalformed,
};
static_assert(std::size(kAllCredentialQualifications) == rf::kCredentialQualificationCount,
              "新增资格核对结论时补进这张表,并补判定用例");

uint64_t QualificationCount(const release_fence_stats::Snapshot &snapshot, rf::CredentialQualification qualification)
{
    return snapshot.credentialQualifications[static_cast<std::size_t>(qualification)];
}

// 全部条件都满足"以读到的原件写凭证"的输入,各用例只改一项。
rf::CredentialQualificationFacts QualifiedCredentialFacts()
{
    rf::CredentialQualificationFacts facts;
    facts.replyUsable = true;
    facts.stillWritable = true;
    facts.fencePresent = true;
    facts.fenceParsed = true;
    facts.fenceMatchesExpectedEpoch = true;
    facts.fenceOwnedByThisInstance = true;
    return facts;
}

// 全部条件都满足"写"的输入,各用例只改一项。
rf::SessionEndedFacts WritableSessionEndedFacts()
{
    rf::SessionEndedFacts facts;
    facts.expectedOwnerEpoch = kReleaseExpectedEpoch;
    facts.localHolderPossible = false;
    facts.markFeatureEnabled = true;
    facts.devUnsafeCrossNode = false;
    facts.identityConfirmed = true;
    return facts;
}

// 本节点完全不持有 kExitPlayerId:没有实体、没有会话映射、没有待入场条目、没有改派待确认条目。
void ClearLocalHolderOfExitPlayer()
{
    tlsEcs.Clear();
    SessionMap().clear();
    DrainRelocateConfirms();
}

// 覆盖身份(ReleasePlayerRequest.covered_*,location-release-binding.md §13)用例里的被覆盖那次登录:会话 kSessionAtExit、
// 代次 kCoveredGeneration。实体的 PlayerLoginIdentityComp 由各用例按需摆;不摆 = 实体没有登录代次。
constexpr uint64_t kCoveredGeneration = 20;

constexpr rf::SessionEndedBinding kAllSessionEndedBindings[] = {
    rf::SessionEndedBinding::kCovered,
    rf::SessionEndedBinding::kUnversionedRequest,
    rf::SessionEndedBinding::kUnversionedEntity,
    rf::SessionEndedBinding::kSkipNewerLogin,
    rf::SessionEndedBinding::kSkipConflict,
};
static_assert(std::size(kAllSessionEndedBindings) == rf::kSessionEndedBindingCount,
              "新增登录身份结论时补进这张表,并补判定用例");

uint64_t BindingCount(const release_fence_stats::Snapshot &snapshot, rf::SessionEndedBinding binding)
{
    return snapshot.bindingDecisions[static_cast<std::size_t>(binding)];
}

// 会话结束释放,覆盖身份默认是新版 scene_manager 对"离场的就是实体当前那次登录"的正常载荷。
void ReleaseEndedSession(uint64_t expectedOwnerEpoch, SessionId coveredSession = kSessionAtExit,
                         uint64_t coveredGeneration = kCoveredGeneration)
{
    PlayerLifecycleSystem::HandleSessionEndedRelease(kExitPlayerId, expectedOwnerEpoch, coveredSession, coveredGeneration);
}

// 给实体摆上"已放行的最高登录身份"(EnterScene 第 1 步 RecordLoginIdentity 写的那个组件)。
void BindLoginIdentity(entt::entity player, SessionId session, uint64_t generation)
{
    auto &identity = tlsEcs.actorRegistry.emplace_or_replace<PlayerLoginIdentityComp>(player);
    identity.sessionId = session;
    identity.loginGeneration = generation;
}

// 会话结束释放的退出走了 kClientDisconnect:SQL释放提交后收尾、实体销毁;A1′ 判定为"写"(原因在可写集合里)。
void ExpectExitedAsClientDisconnect(entt::entity player, SessionId session, const exit_release_stats::Snapshot &before)
{
    EXPECT_FALSE(tlsEcs.actorRegistry.valid(player));
    EXPECT_EQ(tlsEcs.playerList.count(kExitPlayerId), 0u);
    EXPECT_EQ(SessionMap().count(session), 0u);
    const auto write = static_cast<std::size_t>(erm::ExitReleaseDecision::kWrite);
    EXPECT_EQ(exit_release_stats::Read().decisions[write], before.decisions[write] + 1) << "按客户端断线退出:A1′ 判定写标记";
}
} // namespace

TEST(ReleaseFence, SessionEndedCredentialDecideTable)
{
    EXPECT_EQ(rf::DecideSessionEndedCredential(WritableSessionEndedFacts()), rf::SessionEndedCredential::kWrite);

    auto facts = WritableSessionEndedFacts();
    facts.expectedOwnerEpoch = 0;
    EXPECT_EQ(rf::DecideSessionEndedCredential(facts), rf::SessionEndedCredential::kSkipUnversioned);

    facts = WritableSessionEndedFacts();
    facts.localHolderPossible = true;
    EXPECT_EQ(rf::DecideSessionEndedCredential(facts), rf::SessionEndedCredential::kSkipLocalHolder);

    facts = WritableSessionEndedFacts();
    facts.markFeatureEnabled = false;
    EXPECT_EQ(rf::DecideSessionEndedCredential(facts), rf::SessionEndedCredential::kSkipMarkDisabled);

    facts = WritableSessionEndedFacts();
    facts.devUnsafeCrossNode = true;
    EXPECT_EQ(rf::DecideSessionEndedCredential(facts), rf::SessionEndedCredential::kSkipDevBypass);

    facts = WritableSessionEndedFacts();
    facts.identityConfirmed = false;
    EXPECT_EQ(rf::DecideSessionEndedCredential(facts), rf::SessionEndedCredential::kSkipIdentity);

    // 默认值全部取"不写"的一侧:漏填任何一项都只会少写。
    EXPECT_NE(rf::DecideSessionEndedCredential(rf::SessionEndedFacts{}), rf::SessionEndedCredential::kWrite);
    static_assert(rf::DecideSessionEndedCredential(rf::SessionEndedFacts{}) == rf::SessionEndedCredential::kSkipUnversioned,
                  "判定必须能在编译期求值(纯函数)");
}

TEST(ReleaseFence, SessionEndedCredentialNamesCoverEveryValue)
{
    for (std::size_t i = 0; i < rf::kSessionEndedCredentialCount; ++i)
    {
        const auto decision = kAllSessionEndedCredentials[i];
        EXPECT_EQ(static_cast<std::size_t>(decision), i) << "表按枚举序排列";
        EXPECT_STRNE(rf::SessionEndedCredentialName(decision), "?");
        for (std::size_t j = 0; j < i; ++j)
        {
            EXPECT_STRNE(rf::SessionEndedCredentialName(kAllSessionEndedCredentials[j]),
                         rf::SessionEndedCredentialName(decision))
                << "汇总行 key 不得重名";
        }
    }
    EXPECT_STREQ(rf::SessionEndedCredentialName(rf::SessionEndedCredential::kCount), "?");
}

// 会话结束凭证的资格核对(2026-10-23,r2-lc#2 之后;location-release-binding.md §3.3):只有"读回时仍完全不持有、原件是
// 本进程实例在期望 E 下的资格"才以读到的原件做 CAS;其余每一种都不写,且各自计数,排障分得清"设计性不写"与"写失败"。
TEST(ReleaseFence, CredentialQualificationDecideTable)
{
    using Q = rf::CredentialQualification;
    EXPECT_EQ(rf::DecideCredentialQualification(QualifiedCredentialFacts()), Q::kQualified);

    auto facts = QualifiedCredentialFacts();
    facts.replyUsable = false;
    EXPECT_EQ(rf::DecideCredentialQualification(facts), Q::kReadFailed) << "读不到原件:结果未知,不写";

    facts = QualifiedCredentialFacts();
    facts.stillWritable = false;
    EXPECT_EQ(rf::DecideCredentialQualification(facts), Q::kHolderAppeared)
        << "读回时本节点又有了该玩家的内存态:原件可能就是这条新持有刚写的 H,不得消费";

    facts = QualifiedCredentialFacts();
    facts.fencePresent = false;
    facts.fenceParsed = false;
    EXPECT_EQ(rf::DecideCredentialQualification(facts), Q::kNoQualification) << "从未登记:没有可消费的资格";

    facts = QualifiedCredentialFacts();
    facts.fenceParsed = false;
    EXPECT_EQ(rf::DecideCredentialQualification(facts), Q::kMalformed);

    facts = QualifiedCredentialFacts();
    facts.fenceMatchesExpectedEpoch = false;
    EXPECT_EQ(rf::DecideCredentialQualification(facts), Q::kNoQualification) << "别的 E 的资格不归这次释放处置";

    facts = QualifiedCredentialFacts();
    facts.fenceOwnedByThisInstance = false;
    EXPECT_EQ(rf::DecideCredentialQualification(facts), Q::kNoQualification)
        << "别的节点 / 别的进程实例登记的资格不得由本节点替它释放";

    // 读失败与持有再现先于原件内容判:内存态才是"能不能消费"的前提。
    facts = QualifiedCredentialFacts();
    facts.stillWritable = false;
    facts.fenceOwnedByThisInstance = false;
    EXPECT_EQ(rf::DecideCredentialQualification(facts), Q::kHolderAppeared);

    // 默认值全部取"不写"的一侧:漏填任何一项都只会少写。
    EXPECT_NE(rf::DecideCredentialQualification(rf::CredentialQualificationFacts{}), Q::kQualified);
    static_assert(rf::DecideCredentialQualification(rf::CredentialQualificationFacts{}) == Q::kReadFailed,
                  "判定必须能在编译期求值(纯函数)");
}

TEST(ReleaseFence, CredentialQualificationNamesCoverEveryValue)
{
    for (std::size_t i = 0; i < rf::kCredentialQualificationCount; ++i)
    {
        const auto qualification = kAllCredentialQualifications[i];
        EXPECT_EQ(static_cast<std::size_t>(qualification), i) << "表按枚举序排列";
        EXPECT_STRNE(rf::CredentialQualificationName(qualification), "?");
        for (std::size_t j = 0; j < i; ++j)
        {
            EXPECT_STRNE(rf::CredentialQualificationName(kAllCredentialQualifications[j]),
                         rf::CredentialQualificationName(qualification))
                << "汇总行 key 不得重名";
        }
    }
    EXPECT_STREQ(rf::CredentialQualificationName(rf::CredentialQualification::kCount), "?");
    EXPECT_TRUE(rf::QualificationAlarming(rf::CredentialQualification::kNoQualification));
    EXPECT_TRUE(rf::QualificationAlarming(rf::CredentialQualification::kMalformed));
    EXPECT_FALSE(rf::QualificationAlarming(rf::CredentialQualification::kQualified));
    EXPECT_FALSE(rf::QualificationAlarming(rf::CredentialQualification::kHolderAppeared));
}

TEST(ReleaseFence, SummaryEscalatesOnCredentialWithoutQualification)
{
    release_fence_stats::Snapshot previous;
    release_fence_stats::Snapshot next = previous;
    ++next.credentialQualifications[static_cast<std::size_t>(rf::CredentialQualification::kQualified)];
    ++next.credentialQualifications[static_cast<std::size_t>(rf::CredentialQualification::kHolderAppeared)];
    ++next.credentialSuperseded;
    EXPECT_FALSE(next.AlarmingIncreaseSince(previous)) << "常态计数增长打 INFO";
    ++next.credentialQualifications[static_cast<std::size_t>(rf::CredentialQualification::kNoQualification)];
    EXPECT_TRUE(next.AlarmingIncreaseSince(previous)) << "活着的持有节点拿不出资格:location 可能删不掉,升 WARN";
}

TEST(ReleaseFenceEcs, SessionEndedReleaseExitsHolderAsClientDisconnect)
{
    // 持有者缓存恰好是那一代:按客户端断线退出。SQL释放提交后收尾、实体销毁;A1′ 判定为"写"(原因在可写集合里),
    // 而不是交接释放那样按原因跳过 —— 这正是 scene_manager 下一次重试要看的那枚标记。
    ScopedPersistedPlayerCleanup cleanup;
    PlayerStoreDirectFixture store;
    ScopedConfirmedNodeIdentity identity;
    DrainRelocateConfirms();
    entt::entity player{entt::null};
    ASSERT_TRUE(MakeReleaseTarget(kReleaseExpectedEpoch, player));
    ASSERT_TRUE(SeedCurrentPlayerStore(player));
    const auto exitBefore = exit_release_stats::Read();
    const auto before = release_fence_stats::Read();

    ReleaseEndedSession(kReleaseExpectedEpoch);
    ASSERT_NO_FATAL_FAILURE(CommitPendingExit(store, player));

    EXPECT_FALSE(tlsEcs.actorRegistry.valid(player));
    EXPECT_EQ(tlsEcs.playerList.count(kExitPlayerId), 0u);
    EXPECT_EQ(SessionMap().count(kSessionAtExit), 0u);
    const auto exitAfter = exit_release_stats::Read();
    const auto write = static_cast<std::size_t>(erm::ExitReleaseDecision::kWrite);
    const auto skipCause = static_cast<std::size_t>(erm::ExitReleaseDecision::kSkipCause);
    EXPECT_EQ(exitAfter.decisions[write], exitBefore.decisions[write] + 1) << "按客户端断线退出:A1′ 判定写标记";
    EXPECT_EQ(exitAfter.decisions[skipCause], exitBefore.decisions[skipCause]) << "不得按交接释放的原因跳过 A1′";
    const auto after = release_fence_stats::Read();
    EXPECT_EQ(after.sessionEnded, before.sessionEnded + 1);
    EXPECT_EQ(ReleaseVerdictCount(after, rf::Verdict::kRelease), ReleaseVerdictCount(before, rf::Verdict::kRelease) + 1);
    EXPECT_EQ(after.credentialDecisions, before.credentialDecisions) << "持有时不走凭证";
    EXPECT_EQ(BindingCount(after, rf::SessionEndedBinding::kUnversionedEntity),
              BindingCount(before, rf::SessionEndedBinding::kUnversionedEntity) + 1)
        << "夹具实体没有登录身份组件:证明不了它更新,按现行为退出";
    DrainRelocateConfirms();
}

TEST(ReleaseFenceEcs, SessionEndedReleaseOnStaleEntityIgnored)
{
    // 实体已在更新的一代(E+2):这条释放属于更早的 location,不动实体。
    ScopedPersistedPlayerCleanup cleanup;
    entt::entity player{entt::null};
    ASSERT_TRUE(MakeReleaseTarget(kReleaseExpectedEpoch + 2, player));
    const auto before = release_fence_stats::Read();

    ReleaseEndedSession(kReleaseExpectedEpoch);

    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player));
    ExpectEntityUntouched(player, kSessionAtExit);
    const auto after = release_fence_stats::Read();
    EXPECT_EQ(ReleaseVerdictCount(after, rf::Verdict::kSkipStaleRelease),
              ReleaseVerdictCount(before, rf::Verdict::kSkipStaleRelease) + 1);
    EXPECT_EQ(CredentialWriteOutcomes(after), CredentialWriteOutcomes(before)) << "有实体时绝不写凭证";
}

TEST(ReleaseFenceEcs, SessionEndedReleaseDuringHandoffIgnored)
{
    // 交接在途:去留只由 EnterScene 应答与看门狗裁决,交接的 EnterScene 会改写 location。
    ScopedPersistedPlayerCleanup cleanup;
    entt::entity player{entt::null};
    ASSERT_TRUE(MakeReleaseTarget(kReleaseExpectedEpoch, player));
    AttachHandoff(player, /*correlationId=*/0);
    const auto before = release_fence_stats::Read();

    ReleaseEndedSession(kReleaseExpectedEpoch);

    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player));
    ExpectEntityUntouched(player, kSessionAtExit);
    EXPECT_EQ(ReleaseVerdictCount(release_fence_stats::Read(), rf::Verdict::kSkipHandoffInFlight),
              ReleaseVerdictCount(before, rf::Verdict::kSkipHandoffInFlight) + 1);
}

TEST(ReleaseFenceEcs, SessionEndedReleaseWithoutHolderReadsQualificationBeforeCredential)
{
    // 本节点完全不持有(实体已存盘销毁、A1′ 没写成或已过 TTL):判定表判 write 之后,凭证**先读** handoff_fence
    // 的资格原件、核对之后才以它做 CAS(2026-10-23,r2-lc#2 之后;location-release-binding.md §3.3)。宿主里没有 zone Redis:
    // 读这一步就失败,记 credential_qualification_read_failed,不发任何标记命令、不按读到的 owner_epoch 现造资格去写
    // (那样会走到条件写、记成 credential_failed),也不是一律拒发(那样资格核对计数不会动)。
    ScopedPersistedPlayerCleanup cleanup;
    ScopedConfirmedNodeIdentity identity;
    ClearLocalHolderOfExitPlayer();
    const auto before = release_fence_stats::Read();
    const std::size_t marksInFlightBefore = PlayerLifecycleSystem::ExitReleaseMarksInFlight();

    ReleaseEndedSession(kReleaseExpectedEpoch);

    const auto after = release_fence_stats::Read();
    EXPECT_EQ(after.sessionEnded, before.sessionEnded + 1);
    EXPECT_EQ(CredentialCount(after, rf::SessionEndedCredential::kWrite),
              CredentialCount(before, rf::SessionEndedCredential::kWrite) + 1);
    EXPECT_EQ(QualificationCount(after, rf::CredentialQualification::kReadFailed),
              QualificationCount(before, rf::CredentialQualification::kReadFailed) + 1)
        << "判 write 之后必须先读资格原件";
    for (const auto qualification : kAllCredentialQualifications)
    {
        if (qualification != rf::CredentialQualification::kReadFailed)
        {
            EXPECT_EQ(QualificationCount(after, qualification), QualificationCount(before, qualification))
                << rf::CredentialQualificationName(qualification);
        }
    }
    EXPECT_EQ(CredentialWriteOutcomes(after), CredentialWriteOutcomes(before))
        << "读不到原件就没有 CAS:written / epoch_moved / superseded / failed 都不动";
    EXPECT_EQ(PlayerLifecycleSystem::ExitReleaseMarksInFlight(), marksInFlightBefore) << "不发任何标记命令";
    EXPECT_EQ(after.verdicts, before.verdicts) << "没有实体时不做实体判定";
    EXPECT_EQ(tlsEcs.playerList.count(kExitPlayerId), 0u) << "凭证不建实体";
}

TEST(ReleaseFenceEcs, SessionEndedReleaseWithPendingLoadSkipsCredential)
{
    // 载入在途:载入建出实体就是持有者;这里发凭证等于给即将上线的持有者发放行证。载入放弃不补写(M7 2026-12-07 退役),
    // 下一次释放请求到来时本节点已完全不持有,由会话结束凭证收口。
    ScopedPersistedPlayerCleanup cleanup;
    ScopedConfirmedNodeIdentity identity;
    ClearLocalHolderOfExitPlayer();
    PlayerEnterContext ctx;
    ctx.ownerEpoch = kReleaseExpectedEpoch;
    PlayerLifecycleSystem::GetPendingEnterMap()[kExitPlayerId] = ctx;
    const auto before = release_fence_stats::Read();

    ReleaseEndedSession(kReleaseExpectedEpoch);

    const auto after = release_fence_stats::Read();
    EXPECT_EQ(CredentialCount(after, rf::SessionEndedCredential::kSkipLocalHolder),
              CredentialCount(before, rf::SessionEndedCredential::kSkipLocalHolder) + 1);
    EXPECT_EQ(CredentialWriteOutcomes(after), CredentialWriteOutcomes(before));
    EXPECT_EQ(PlayerLifecycleSystem::GetPendingEnterMap().count(kExitPlayerId), 1u) << "不碰待入场条目";
    DrainRelocateConfirms();
}

TEST(ReleaseFenceEcs, SessionEndedReleaseWithoutConfirmedIdentitySkipsCredential)
{
    // 本节点身份不确认(没注入探针 = 不确认,M3):写标记可能给接手的新进程开放行口,不写。
    ScopedPersistedPlayerCleanup cleanup;
    PlayerLifecycleSystem::SetNodeIdentityProbe({});
    ClearLocalHolderOfExitPlayer();
    const auto before = release_fence_stats::Read();

    ReleaseEndedSession(kReleaseExpectedEpoch);

    const auto after = release_fence_stats::Read();
    EXPECT_EQ(CredentialCount(after, rf::SessionEndedCredential::kSkipIdentity),
              CredentialCount(before, rf::SessionEndedCredential::kSkipIdentity) + 1);
    EXPECT_EQ(CredentialWriteOutcomes(after), CredentialWriteOutcomes(before));
}

// ── 覆盖身份:会话结束释放在归属代际放行之后再比登录身份(ReleasePlayerRequest.covered_*,location-release-binding.md §13)──

TEST(ReleaseFence, SessionEndedBindingDecideTable)
{
    constexpr uint64_t g = kCoveredGeneration;
    // 覆盖代次 0(旧版 scene_manager):按现行为,哪怕实体明显更新。
    EXPECT_EQ(rf::DecideSessionEndedBinding(kNewerSession, g + 5, 0, 0), rf::SessionEndedBinding::kUnversionedRequest);
    EXPECT_EQ(rf::DecideSessionEndedBinding(kNewerSession, g + 5, kSessionAtExit, 0),
              rf::SessionEndedBinding::kUnversionedRequest);
    // 两边都没有代次时第 1 行先于第 2 行:旧版 scene_manager 必须记到 unversioned_request(运维靠它恒 0 判断升级完成),
    // 不能因为目标实体也是旧登录就被记成 unversioned_entity 藏起来。
    EXPECT_EQ(rf::DecideSessionEndedBinding(kSessionAtExit, 0, 0, 0), rf::SessionEndedBinding::kUnversionedRequest);
    EXPECT_EQ(rf::DecideSessionEndedBinding(kInvalidSessionId, 0, kSessionAtExit, 0),
              rf::SessionEndedBinding::kUnversionedRequest);
    // 实体没有登录代次:证明不了它更新。
    EXPECT_EQ(rf::DecideSessionEndedBinding(kNewerSession, 0, kSessionAtExit, g), rf::SessionEndedBinding::kUnversionedEntity);
    EXPECT_EQ(rf::DecideSessionEndedBinding(kInvalidSessionId, 0, kSessionAtExit, g),
              rf::SessionEndedBinding::kUnversionedEntity);
    // 实体代次更大:不论会话号同不同。
    EXPECT_EQ(rf::DecideSessionEndedBinding(kNewerSession, g + 1, kSessionAtExit, g), rf::SessionEndedBinding::kSkipNewerLogin);
    EXPECT_EQ(rf::DecideSessionEndedBinding(kSessionAtExit, g + 1, kSessionAtExit, g), rf::SessionEndedBinding::kSkipNewerLogin)
        << "同会话号、更大代次 = 同一连接 LeaveGame 后的另一次登录;不沿用入场栅栏「同会话一律放行」的口径";
    EXPECT_EQ(rf::DecideSessionEndedBinding(kInvalidSessionId, g + 1, 0, g), rf::SessionEndedBinding::kSkipNewerLogin);
    // 同代:两边会话都有效且不同 → 冲突;相同,或任一侧没有会话(没得比,不当作不同)→ 覆盖。
    EXPECT_EQ(rf::DecideSessionEndedBinding(kNewerSession, g, kSessionAtExit, g), rf::SessionEndedBinding::kSkipConflict);
    EXPECT_EQ(rf::DecideSessionEndedBinding(kSessionAtExit, g, kSessionAtExit, g), rf::SessionEndedBinding::kCovered);
    EXPECT_EQ(rf::DecideSessionEndedBinding(kInvalidSessionId, g, kSessionAtExit, g), rf::SessionEndedBinding::kCovered);
    EXPECT_EQ(rf::DecideSessionEndedBinding(0, g, kSessionAtExit, g), rf::SessionEndedBinding::kCovered);
    EXPECT_EQ(rf::DecideSessionEndedBinding(kNewerSession, g, 0, g), rf::SessionEndedBinding::kCovered);
    EXPECT_EQ(rf::DecideSessionEndedBinding(kNewerSession, g, kInvalidSessionId, g), rf::SessionEndedBinding::kCovered);
    // 实体代次更小:实体服务的登录比被覆盖的还早(登录撞门时覆盖到这次登录,实体还绑着 location 上的旧会话),退出。
    EXPECT_EQ(rf::DecideSessionEndedBinding(kSessionAtExit, g - 1, kNewerSession, g), rf::SessionEndedBinding::kCovered);
    EXPECT_EQ(rf::DecideSessionEndedBinding(kSessionAtExit, g - 1, kSessionAtExit, g), rf::SessionEndedBinding::kCovered);
    static_assert(rf::DecideSessionEndedBinding(kSessionAtExit, kCoveredGeneration + 1, kSessionAtExit, kCoveredGeneration) ==
                      rf::SessionEndedBinding::kSkipNewerLogin,
                  "纯函数,可在编译期求值");
}

TEST(ReleaseFence, SessionEndedBindingNamesCoverEveryValue)
{
    for (std::size_t i = 0; i < rf::kSessionEndedBindingCount; ++i)
    {
        const auto binding = kAllSessionEndedBindings[i];
        EXPECT_EQ(static_cast<std::size_t>(binding), i) << "表按枚举序排列";
        EXPECT_STRNE(rf::SessionEndedBindingName(binding), "?");
        for (std::size_t j = 0; j < i; ++j)
        {
            EXPECT_STRNE(rf::SessionEndedBindingName(kAllSessionEndedBindings[j]), rf::SessionEndedBindingName(binding))
                << "汇总行 key 不得重名";
        }
        // 只有两项 skip 不退出,也只有它们升 WARN。
        EXPECT_EQ(rf::BindingAlarming(binding), !rf::BindingReleases(binding)) << rf::SessionEndedBindingName(binding);
    }
    EXPECT_STREQ(rf::SessionEndedBindingName(rf::SessionEndedBinding::kCount), "?") << "越界不能读出数组外";
    EXPECT_FALSE(rf::BindingReleases(rf::SessionEndedBinding::kCount)) << "越界值按不退出(fail-closed)";
    EXPECT_TRUE(rf::BindingReleases(rf::SessionEndedBinding::kCovered));
    EXPECT_TRUE(rf::BindingReleases(rf::SessionEndedBinding::kUnversionedRequest));
    EXPECT_TRUE(rf::BindingReleases(rf::SessionEndedBinding::kUnversionedEntity));
    EXPECT_FALSE(rf::BindingReleases(rf::SessionEndedBinding::kSkipNewerLogin));
    EXPECT_FALSE(rf::BindingReleases(rf::SessionEndedBinding::kSkipConflict));
    // 名字是 [ReleaseFence] 汇总行 binding_ 后缀的 key(运维检索),钉住两个告警项的原文。
    EXPECT_STREQ(rf::SessionEndedBindingName(rf::SessionEndedBinding::kSkipNewerLogin), "skip_newer_login");
    EXPECT_STREQ(rf::SessionEndedBindingName(rf::SessionEndedBinding::kSkipConflict), "skip_conflict");
}

TEST(ReleaseFence, SummaryEscalatesOnBindingSkip)
{
    release_fence_stats::Snapshot previous;
    release_fence_stats::Snapshot next = previous;
    next.bindingDecisions[static_cast<std::size_t>(rf::SessionEndedBinding::kCovered)] += 3;
    next.bindingDecisions[static_cast<std::size_t>(rf::SessionEndedBinding::kUnversionedRequest)] += 1;
    next.bindingDecisions[static_cast<std::size_t>(rf::SessionEndedBinding::kUnversionedEntity)] += 1;
    EXPECT_FALSE(next == previous) << "binding 计数有变化就要打行";
    EXPECT_FALSE(next.AlarmingIncreaseSince(previous)) << "常态计数增长打 INFO";
    next.bindingDecisions[static_cast<std::size_t>(rf::SessionEndedBinding::kSkipNewerLogin)] += 1;
    EXPECT_TRUE(next.AlarmingIncreaseSince(previous)) << "挡下迟到的会话结束释放:升 WARN";
    release_fence_stats::Snapshot conflict = previous;
    conflict.bindingDecisions[static_cast<std::size_t>(rf::SessionEndedBinding::kSkipConflict)] += 1;
    EXPECT_TRUE(conflict.AlarmingIncreaseSince(previous));
}

TEST(ReleaseFenceEcs, SessionEndedReleaseAfterSameNodeReloginKeepsNewerLogin)
{
    // §12.5 残余 1 的主时序:登录撞门的同步释放请求超时(failed)。客户端随即重登(会话 kNewerSession、更大代次),落回本节点
    // (同物理节点不铸造,仍是 E),复用实体并在 EnterScene 第 1 步记下新身份;覆盖到 (kSessionAtExit, g) 的那条释放这时才
    // 在本节点执行。代际相等照旧放行,登录身份判定挡下:实体与新会话原样保留。
    ScopedPersistedPlayerCleanup cleanup;
    DrainRelocateConfirms();
    entt::entity player{entt::null};
    ASSERT_TRUE(MakeReleaseTarget(kReleaseExpectedEpoch, player, kNewerSession));
    BindLoginIdentity(player, kNewerSession, kCoveredGeneration + 1);
    const auto before = release_fence_stats::Read();

    ReleaseEndedSession(kReleaseExpectedEpoch);

    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player)) << "迟到的会话结束释放不得退掉已绑上更新登录的实体";
    ExpectEntityUntouched(player, kNewerSession);
    const auto &identity = tlsEcs.actorRegistry.get<PlayerLoginIdentityComp>(player);
    EXPECT_EQ(identity.sessionId, kNewerSession);
    EXPECT_EQ(identity.loginGeneration, kCoveredGeneration + 1) << "只读,不改写身份";
    const auto after = release_fence_stats::Read();
    EXPECT_EQ(after.sessionEnded, before.sessionEnded + 1);
    EXPECT_EQ(ReleaseVerdictCount(after, rf::Verdict::kRelease), ReleaseVerdictCount(before, rf::Verdict::kRelease) + 1)
        << "归属代际照旧判 release:挡下它的是第二道判定";
    EXPECT_EQ(BindingCount(after, rf::SessionEndedBinding::kSkipNewerLogin),
              BindingCount(before, rf::SessionEndedBinding::kSkipNewerLogin) + 1);
    EXPECT_TRUE(after.AlarmingIncreaseSince(before)) << "30s 汇总行升 WARN";
    EXPECT_EQ(CredentialWriteOutcomes(after), CredentialWriteOutcomes(before)) << "有实体时绝不写凭证";
    DrainRelocateConfirms();
}

TEST(ReleaseFenceEcs, SessionEndedReleaseKeepsSameConnectionRelogin)
{
    // LeaveScene 的后台派发晚到:LeaveGame 之后同一连接再登录,会话号不变、代次变大,落回本节点复用实体;覆盖到离场那次
    // 登录 (kSessionAtExit, g) 的释放这时才到。只比会话号会把这次新登录当成离场会话退掉。
    ScopedPersistedPlayerCleanup cleanup;
    DrainRelocateConfirms();
    entt::entity player{entt::null};
    ASSERT_TRUE(MakeReleaseTarget(kReleaseExpectedEpoch, player));
    BindLoginIdentity(player, kSessionAtExit, kCoveredGeneration + 1);
    const auto before = release_fence_stats::Read();

    ReleaseEndedSession(kReleaseExpectedEpoch);

    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player));
    ExpectEntityUntouched(player, kSessionAtExit);
    EXPECT_EQ(BindingCount(release_fence_stats::Read(), rf::SessionEndedBinding::kSkipNewerLogin),
              BindingCount(before, rf::SessionEndedBinding::kSkipNewerLogin) + 1);
    DrainRelocateConfirms();
}

TEST(ReleaseFenceEcs, SessionEndedReleaseExitsCoveredLogin)
{
    // 实体绑着的就是被覆盖的那次登录(登出 / 断线后 LeaveScene 的正常时序):照常按客户端断线退出。
    ScopedPersistedPlayerCleanup cleanup;
    PlayerStoreDirectFixture store;
    ScopedConfirmedNodeIdentity identity;
    DrainRelocateConfirms();
    entt::entity player{entt::null};
    ASSERT_TRUE(MakeReleaseTarget(kReleaseExpectedEpoch, player));
    ASSERT_TRUE(SeedCurrentPlayerStore(player));
    BindLoginIdentity(player, kSessionAtExit, kCoveredGeneration);
    const auto exitBefore = exit_release_stats::Read();
    const auto before = release_fence_stats::Read();

    ReleaseEndedSession(kReleaseExpectedEpoch);
    ASSERT_NO_FATAL_FAILURE(CommitPendingExit(store, player));

    ExpectExitedAsClientDisconnect(player, kSessionAtExit, exitBefore);
    EXPECT_EQ(BindingCount(release_fence_stats::Read(), rf::SessionEndedBinding::kCovered),
              BindingCount(before, rf::SessionEndedBinding::kCovered) + 1);
    DrainRelocateConfirms();
}

TEST(ReleaseFenceEcs, SessionEndedReleaseExitsOlderLoginOnLoginCollision)
{
    // 登录撞上未释放的持有者(§12):请求覆盖到发起这次登录的会话 (kNewerSession, g),实体还绑着 location 上更早的那次
    // 登录 (kSessionAtExit, g-1)。它已被这次登录取代,照常按客户端断线退出。
    ScopedPersistedPlayerCleanup cleanup;
    PlayerStoreDirectFixture store;
    ScopedConfirmedNodeIdentity identity;
    DrainRelocateConfirms();
    entt::entity player{entt::null};
    ASSERT_TRUE(MakeReleaseTarget(kReleaseExpectedEpoch, player));
    ASSERT_TRUE(SeedCurrentPlayerStore(player));
    BindLoginIdentity(player, kSessionAtExit, kCoveredGeneration - 1);
    const auto exitBefore = exit_release_stats::Read();
    const auto before = release_fence_stats::Read();

    ReleaseEndedSession(kReleaseExpectedEpoch, kNewerSession, kCoveredGeneration);
    ASSERT_NO_FATAL_FAILURE(CommitPendingExit(store, player));

    ExpectExitedAsClientDisconnect(player, kSessionAtExit, exitBefore);
    EXPECT_EQ(BindingCount(release_fence_stats::Read(), rf::SessionEndedBinding::kCovered),
              BindingCount(before, rf::SessionEndedBinding::kCovered) + 1);
    DrainRelocateConfirms();
}

TEST(ReleaseFenceEcs, SessionEndedReleaseSameGenerationOtherSessionIgnored)
{
    // 同代异会话违反 G2(一个代次只属于一条会话):分不清哪一份该退,退出是破坏性动作,不动。
    ScopedPersistedPlayerCleanup cleanup;
    DrainRelocateConfirms();
    entt::entity player{entt::null};
    ASSERT_TRUE(MakeReleaseTarget(kReleaseExpectedEpoch, player, kNewerSession));
    BindLoginIdentity(player, kNewerSession, kCoveredGeneration);
    const auto before = release_fence_stats::Read();

    ReleaseEndedSession(kReleaseExpectedEpoch);

    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player));
    ExpectEntityUntouched(player, kNewerSession);
    EXPECT_EQ(BindingCount(release_fence_stats::Read(), rf::SessionEndedBinding::kSkipConflict),
              BindingCount(before, rf::SessionEndedBinding::kSkipConflict) + 1);
    DrainRelocateConfirms();
}

TEST(ReleaseFenceEcs, SessionEndedReleaseWithoutCoveredIdentityKeepsLegacyBehavior)
{
    // 旧版 scene_manager 不带覆盖身份(0 / 0):只比 owner_epoch,与本节之前一致 —— 实体绑着更新的登录也照常退出。
    // 这是滚动窗口里的已知行为(scene 先于 scene_manager 发布,§13.6),全量升级后 binding_unversioned_request 应恒为 0。
    ScopedPersistedPlayerCleanup cleanup;
    PlayerStoreDirectFixture store;
    ScopedConfirmedNodeIdentity identity;
    DrainRelocateConfirms();
    entt::entity player{entt::null};
    ASSERT_TRUE(MakeReleaseTarget(kReleaseExpectedEpoch, player, kNewerSession));
    ASSERT_TRUE(SeedCurrentPlayerStore(player));
    BindLoginIdentity(player, kNewerSession, kCoveredGeneration + 1);
    const auto exitBefore = exit_release_stats::Read();
    const auto before = release_fence_stats::Read();

    ReleaseEndedSession(kReleaseExpectedEpoch, /*coveredSession=*/0, /*coveredGeneration=*/0);
    ASSERT_NO_FATAL_FAILURE(CommitPendingExit(store, player));

    ExpectExitedAsClientDisconnect(player, kNewerSession, exitBefore);
    EXPECT_EQ(BindingCount(release_fence_stats::Read(), rf::SessionEndedBinding::kUnversionedRequest),
              BindingCount(before, rf::SessionEndedBinding::kUnversionedRequest) + 1);
    DrainRelocateConfirms();
}

TEST(ReleaseFenceEcs, SessionEndedBindingJudgedOnlyAfterEpochReleases)
{
    // 两道判定的顺序:代际不等(或交接在途)先挡下的释放不再比登录身份,binding_* 不计 —— 汇总行里的 binding_*
    // 因此读作「归属代际已放行之后」的分布。
    ScopedPersistedPlayerCleanup cleanup;
    entt::entity player{entt::null};
    ASSERT_TRUE(MakeReleaseTarget(kReleaseExpectedEpoch + 2, player));
    BindLoginIdentity(player, kSessionAtExit, kCoveredGeneration + 1);
    const auto before = release_fence_stats::Read();

    ReleaseEndedSession(kReleaseExpectedEpoch);

    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player));
    ExpectEntityUntouched(player, kSessionAtExit);
    const auto after = release_fence_stats::Read();
    EXPECT_EQ(ReleaseVerdictCount(after, rf::Verdict::kSkipStaleRelease),
              ReleaseVerdictCount(before, rf::Verdict::kSkipStaleRelease) + 1);
    EXPECT_EQ(after.bindingDecisions, before.bindingDecisions) << "代际先挡下:不做登录身份判定";
}

TEST(OwnerEpochStats, RejectedExitingSaveCountsAsRollbackEvidence)
{
    // 退出中的实体存盘被 owner CAS 拒(被拒的就是它当前缓存的那一代 = 已被废黜):退出存盘从未落地,差额随实体丢弃。
    // 这是回档的直接证据,单独计 stale_owner_rejected_exiting(总数 stale_owner_write_rejected 照旧 +1)。
    ScopedPersistedPlayerCleanup cleanup;
    const auto player = MakeExitingPlayer(kSessionAtExit, kSessionAtExit);
    ASSERT_TRUE(MarkPersisted(player));
    tlsEcs.actorRegistry.emplace<PlayerOwnerEpochComp>(player).epoch = 6;
    tlsEcs.actorRegistry.remove<PlayerAssetOpLedgerComp>(player);
    const auto before = owner_epoch_stats::Read();

    PlayerLifecycleSystem::HandlePlayerSaveRejected(kExitPlayerId, "player-save-test", "6");

    EXPECT_FALSE(tlsEcs.actorRegistry.valid(player)) << "已被废黜:不存盘销毁";
    const auto after = owner_epoch_stats::Read();
    EXPECT_EQ(after.staleOwnerWriteRejected, before.staleOwnerWriteRejected + 1);
    EXPECT_EQ(after.staleOwnerRejectedExiting, before.staleOwnerRejectedExiting + 1);
    EXPECT_TRUE(after.Any());
}

TEST(OwnerEpochStats, RejectedLiveSaveIsNotCountedAsExiting)
{
    // 在线(没在退出)的实体被拒:只计总数,不计"退出中从未落地"。
    ScopedPersistedPlayerCleanup cleanup;
    const auto player = MakeOnlinePlayer(kSessionAtExit);
    ASSERT_TRUE(MarkPersisted(player));
    tlsEcs.actorRegistry.emplace<PlayerOwnerEpochComp>(player).epoch = 6;
    tlsEcs.actorRegistry.remove<PlayerAssetOpLedgerComp>(player);
    const auto before = owner_epoch_stats::Read();

    PlayerLifecycleSystem::HandlePlayerSaveRejected(kExitPlayerId, "player-save-test", "6");

    EXPECT_FALSE(tlsEcs.actorRegistry.valid(player));
    const auto after = owner_epoch_stats::Read();
    EXPECT_EQ(after.staleOwnerWriteRejected, before.staleOwnerWriteRejected + 1);
    EXPECT_EQ(after.staleOwnerRejectedExiting, before.staleOwnerRejectedExiting);
}

TEST(HandoffFenceCodec, PreservesUint64AndRejectsUnknownHolderMasqueradingAsAdmission)
{
    using namespace handoff_sql_barrier;
    const std::string a(32,'a'), b(32,'b');
    const auto raw=EncodeFence({UINT64_MAX,"scene",UINT64_MAX,a,FenceState::kHeld,b});
    ASSERT_TRUE(raw);const auto parsed=ParseFence(*raw);ASSERT_TRUE(parsed);
    EXPECT_EQ(UINT64_MAX,parsed->ownerEpoch);EXPECT_EQ(UINT64_MAX,parsed->generation);
    EXPECT_FALSE(ParseFence("18446744073709551616|scene|1|"+a+"|H|"+b));
    EXPECT_FALSE(ParseFence("7|scene|0|"+a+"|H|"+b));
    EXPECT_FALSE(ParseFence("7||0|"+std::string(32,'0')+"|H|"+b));
    EXPECT_TRUE(ParseFence("7||0|"+std::string(32,'0')+"|R|"+b));
    EXPECT_FALSE(ParseFence("7|scene|1|"+a+"|H|"+std::string(32,'0')));
    const auto changed=RotateFence(*raw,FenceState::kRevoked);ASSERT_TRUE(changed);EXPECT_NE(*raw,*changed);
    EXPECT_EQ(parsed->generation,ParseFence(*changed)->generation);
}

TEST(HandoffMarkWithdrawQueue, OldConfirmationCannotConsumeNewHolderEvenWithSameTimestamp)
{
    hmw::Queue queue;
    ASSERT_TRUE(queue.Add(7,"7:100",WithdrawT0(),"old","oldF","oldR"));
    ASSERT_TRUE(queue.Add(7,"7:100",WithdrawT0(),"new","newF","newR"));
    EXPECT_TRUE(queue.Confirm(7,"7:100","old"));EXPECT_EQ(1u,queue.size());
    EXPECT_FALSE(queue.Confirm(7,"7:100","old"));EXPECT_TRUE(queue.HasPlayer(7));
    EXPECT_TRUE(queue.Confirm(7,"7:100","new"));EXPECT_EQ(0u,queue.size());
}

// ── 离线托管的角色换场景:托管落点(docs/design/player-connection-lost-hold.md §4.2、team-follow-server-trail.md §3.7)──
// 纯判定 + ECS 级接缝。托管落点在节点上的入口是 HandleHostedPlacement → RoleAdmissionSystem::RequestEnter(SQL 登记、交接栅栏),
// 再进 HandleEnterGameNode;本文件直接测后者(与上面的断线保留接回同一写法,授权由测试监听器装的 SQL 确认原件提供)。

TEST(ConnectionLostHoldAfkPass, HostingNeedsAConfirmedPassWithTimeLeft)
{
    constexpr uint64_t kNow = 1'800'000'000;
    const auto lead = static_cast<uint64_t>(clh::kHostingExitLead.count());
    EXPECT_TRUE(clh::IsHosting(true, clh::AfkPass::kActive, kNow + 3600, kNow));
    EXPECT_FALSE(clh::IsHosting(false, clh::AfkPass::kActive, kNow + 3600, kNow)) << "还没按托管开始处理过:普通保留";
    EXPECT_FALSE(clh::IsHosting(true, clh::AfkPass::kUnknown, kNow + 3600, kNow));
    EXPECT_FALSE(clh::IsHosting(true, clh::AfkPass::kInactive, kNow + 3600, kNow));
    EXPECT_FALSE(clh::IsHosting(true, clh::AfkPass::kActive, kNow + lead, kNow)) << "快到期:马上就该退了,不搬";
    EXPECT_TRUE(clh::IsHosting(true, clh::AfkPass::kActive, kNow + lead + 1, kNow));
    // 与 JudgeHold 判"托管继续"是同一个条件。
    EXPECT_EQ(clh::JudgeHold(std::chrono::hours(1), clh::AfkPass::kActive, kNow + lead + 1, kNow, false), clh::HoldVerdict::kKeep);
    EXPECT_NE(clh::JudgeHold(std::chrono::hours(1), clh::AfkPass::kActive, kNow + lead, kNow, false), clh::HoldVerdict::kKeep);
}

// 托管中的兜底重试(team-follow-server-trail.md §3.7):每名玩家每个周期恰好一秒到期,同一秒的到期按玩家号错开。
TEST(ConnectionLostHoldAfkPass, HostedFollowRecheckIsSpreadOverThePeriod)
{
    const auto period = static_cast<uint64_t>(clh::kHostedFollowRecheckPeriod.count());
    constexpr uint64_t kNow = 1'800'000'000;
    for (const uint64_t player : {uint64_t{950200001}, uint64_t{7}, uint64_t{1} << 62})
    {
        int dueSeconds = 0;
        for (uint64_t second = kNow; second < kNow + period; ++second)
        {
            dueSeconds += clh::IsHostedFollowRecheckDue(player, second) ? 1 : 0;
        }
        EXPECT_EQ(dueSeconds, 1) << "每个周期恰好一秒到期:player=" << player;
    }
    int duePlayers = 0;
    for (uint64_t player = 950200001; player < 950200001 + period; ++player)
    {
        duePlayers += clh::IsHostedFollowRecheckDue(player, kNow) ? 1 : 0;
    }
    EXPECT_EQ(duePlayers, 1) << "同一秒里,一个周期长度的连续玩家号只有一个到期:同节点的托管角色不在同一秒集中发读";
}

TEST(HostedPlacementEcs, OfflineHostedIdentityOnlyWhileHosting)
{
    ScopedPersistedPlayerCleanup cleanup;
    const auto player = MakeOnlinePlayer(kSessionAtExit);
    constexpr uint64_t kLostGeneration = 1760400000200;
    auto& identity = tlsEcs.actorRegistry.emplace<PlayerLoginIdentityComp>(player);
    identity.sessionId = kSessionAtExit;
    identity.loginGeneration = kLostGeneration;
    EXPECT_FALSE(PlayerLifecycleSystem::OfflineHostedIdentity(player)) << "在线:不是离线托管";

    PlayerLifecycleSystem::HandleClientConnectionLost(player);
    EXPECT_FALSE(PlayerLifecycleSystem::OfflineHostedIdentity(player)) << "普通保留(还不知道月卡):不搬";

    const auto lostAt = tlsEcs.actorRegistry.get<PlayerConnectionLostComp>(player).lostAt;
    const uint64_t now = TimeSystem::NowSecondsUTC();
    AfkHostingSystem::ApplyProbeResult(kExitPlayerId, lostAt, false, true, std::to_string(now + 3600), now);
    const auto hosted = PlayerLifecycleSystem::OfflineHostedIdentity(player);
    ASSERT_TRUE(hosted) << "托管中:可以替他换场景";
    EXPECT_EQ(hosted->sessionId, kSessionAtExit) << "断开的那次登录";
    EXPECT_EQ(hosted->loginGeneration, kLostGeneration);

    tlsEcs.actorRegistry.emplace<UnregisterPlayer>(player);
    EXPECT_FALSE(PlayerLifecycleSystem::OfflineHostedIdentity(player)) << "退出中:不再替他做任何事";
    tlsEcs.actorRegistry.remove<UnregisterPlayer>(player);

    tlsEcs.actorRegistry.get<PlayerConnectionLostComp>(player).loginGeneration = 0;
    EXPECT_FALSE(PlayerLifecycleSystem::OfflineHostedIdentity(player)) << "没有登录代次给不出完整身份(角色登记要求非 0)";
}

TEST(HostedPlacementEcs, ContextCarriesTheLostLoginAndNoNotifiableSession)
{
    PlayerLifecycleSystem::HostedPlacement placement;
    placement.playerId = kExitPlayerId;
    placement.sceneId = 78;
    placement.homeZoneId = 3;
    placement.ownerEpoch = 9;
    placement.sessionId = kSessionAtExit;
    placement.loginGeneration = 1760400000300;
    placement.ownerRevision = 7;
    placement.gateInstanceId = "gate-of-the-lost-login";
    const auto ctx = PlayerLifecycleSystem::HostedPlacementContext(placement);
    ASSERT_TRUE(ctx);
    EXPECT_TRUE(ctx->hostedPlacement);
    EXPECT_EQ(ctx->gateInstanceId, "gate-of-the-lost-login")
        << "变异红:断开那次登录所在的 gate 进程随上下文进入场栅栏与登录身份(scene-enter-chain-residuals.md §14.8)";
    EXPECT_EQ(ctx->enterInfo.session_id(), kSessionAtExit) << "会话号照常当登录身份用";
    EXPECT_EQ(ctx->NotifiableSessionId(), 0u) << "没有在场的客户端:任何提示都不推";
    EXPECT_EQ(ctx->enterInfo.enter_gs_type(), 0u) << "不是一次登录";
    EXPECT_EQ(ctx->enterInfo.scene_id(), 78u);
    EXPECT_EQ(ctx->homeZoneId, 3u);
    EXPECT_EQ(ctx->ownerEpoch, 9u);
    EXPECT_EQ(ctx->loginGeneration, 1760400000300u);
    EXPECT_EQ(ctx->ownerRevision, 7u);

    PlayerEnterContext gateRoute;
    gateRoute.enterInfo.set_session_id(kSessionAtExit);
    EXPECT_EQ(gateRoute.NotifiableSessionId(), kSessionAtExit) << "gate 路由照旧推给自己的会话";

    using Mutate = void (*)(PlayerLifecycleSystem::HostedPlacement&);
    const Mutate broken[] = {
        [](PlayerLifecycleSystem::HostedPlacement& p) { p.playerId = kInvalidGuid; },
        [](PlayerLifecycleSystem::HostedPlacement& p) { p.sceneId = 0; },
        [](PlayerLifecycleSystem::HostedPlacement& p) { p.ownerEpoch = 0; },
        [](PlayerLifecycleSystem::HostedPlacement& p) { p.sessionId = kInvalidSessionId; },
        [](PlayerLifecycleSystem::HostedPlacement& p) { p.sessionId = 0; },
        [](PlayerLifecycleSystem::HostedPlacement& p) { p.loginGeneration = 0; },
        [](PlayerLifecycleSystem::HostedPlacement& p) { p.ownerRevision = 0; },
    };
    for (std::size_t i = 0; i < std::size(broken); ++i)
    {
        SCOPED_TRACE(i);
        auto copy = placement;
        broken[i](copy);
        EXPECT_FALSE(PlayerLifecycleSystem::HostedPlacementContext(copy)) << "字段不全的整条丢弃";
    }
    auto withoutInstance = placement;
    withoutInstance.gateInstanceId.clear();
    const auto unknownInstance = PlayerLifecycleSystem::HostedPlacementContext(withoutInstance);
    ASSERT_TRUE(unknownInstance) << "实例未知不算字段不全";
    EXPECT_TRUE(unknownInstance->gateInstanceId.empty());
}

namespace
{
// 断线保留中的角色被托管落点从源场景换到 target(同一节点)。夹具与 ConnectionLostHoldReentry 相同:
// 场景 + 邻居 AOI,实体带登录身份 (kSessionAtExit, kReentryLoginGeneration)。
class HostedPlacementReentry : public SceneEntryPermissionTest
{
protected:
    void SetUp() override
    {
        ASSERT_NO_FATAL_FAILURE(DrainRelocateConfirms());
        ASSERT_NO_FATAL_FAILURE(SceneEntryPermissionTest::SetUp());
        auto& identity = tlsEcs.actorRegistry.emplace<PlayerLoginIdentityComp>(player);
        identity.sessionId = kSessionAtExit;
        identity.loginGeneration = kReentryLoginGeneration;
    }

    // 托管落点的上下文(HostedPlacementContext 的形状),目标是 target。owner_epoch 不填:本节不测归属。
    static PlayerLifecycleSystem::EnterGameNodeOutcome EnterTargetHosted(SessionId session, uint64_t generation)
    {
        PlayerEnterContext context;
        context.enterInfo.set_scene_id(kRelocateSourceScene + 1);
        context.enterInfo.set_session_id(session);
        context.loginGeneration = generation;
        context.hostedPlacement = true;
        SetFixtureAdmission(context);
        return PlayerLifecycleSystem::HandleEnterGameNode(kExitPlayerId, context);
    }

    // 一条普通 gate 路由(新的一次登录接回),回到源场景。
    static PlayerLifecycleSystem::EnterGameNodeOutcome EnterSourceRoute(SessionId session, uint64_t generation)
    {
        PlayerEnterContext context;
        context.enterInfo.set_scene_id(kRelocateSourceScene);
        context.enterInfo.set_session_id(session);
        context.enterInfo.set_enter_gs_type(LOGIN_RECONNECT);
        context.loginGeneration = generation;
        SetFixtureAdmission(context);
        return PlayerLifecycleSystem::HandleEnterGameNode(kExitPlayerId, context);
    }

    SceneEntity CurrentScene() const
    {
        const auto* scene = tlsEcs.actorRegistry.try_get<SceneEntityComp>(player);
        return scene != nullptr ? scene->sceneEntity : SceneEntity{entt::null};
    }

    void ExpectNoBoundSession() const
    {
        EXPECT_EQ(tlsEcs.actorRegistry.get<PlayerSessionSnapshotComp>(player).gate_session_id(), kInvalidSessionId)
            << "托管落点不绑会话";
        EXPECT_EQ(SessionMap().count(kSessionAtExit), 0u) << "死会话号不映射到这名玩家";
        const auto* identity = tlsEcs.actorRegistry.try_get<PlayerLoginIdentityComp>(player);
        ASSERT_NE(identity, nullptr);
        EXPECT_EQ(identity->sessionId, kSessionAtExit) << "登录身份照常是断开的那次登录";
        EXPECT_EQ(identity->loginGeneration, kReentryLoginGeneration);
    }
};
} // namespace

TEST_F(HostedPlacementReentry, SameNodeHostedMoveKeepsTheHoldAndBindsNoSession)
{
    PlayerLifecycleSystem::HandleClientConnectionLost(player);
    ASSERT_TRUE(tlsEcs.actorRegistry.any_of<PlayerConnectionLostComp>(player));
    const auto lostAt = tlsEcs.actorRegistry.get<PlayerConnectionLostComp>(player).lostAt;

    EXPECT_EQ(PlayerLifecycleSystem::EnterGameNodeOutcome::kEnteredExisting,
              EnterTargetHosted(kSessionAtExit, kReentryLoginGeneration));

    EXPECT_EQ(CurrentScene(), target) << "就地换到队长的场景";
    const auto* held = tlsEcs.actorRegistry.try_get<PlayerConnectionLostComp>(player);
    ASSERT_NE(held, nullptr) << "同一次登录不算接回:保留随实体留着";
    EXPECT_TRUE(held->lostAt == lostAt) << "计时不重来";
    ASSERT_NO_FATAL_FAILURE(ExpectNoBoundSession());
}

TEST_F(HostedPlacementReentry, ArrivalWithoutAHoldRebuildsTheOfflineHold)
{
    // 从别的节点搬来的实体在本节点从没有过活会话、也没有保留:摘掉会话来模拟这个入场形态。
    PlayerLifecycleSystem::RemovePlayerSession(player);
    ASSERT_FALSE(tlsEcs.actorRegistry.any_of<PlayerConnectionLostComp>(player));
    const auto before = clh::Clock::now();

    EXPECT_EQ(PlayerLifecycleSystem::EnterGameNodeOutcome::kEnteredExisting,
              EnterTargetHosted(kSessionAtExit, kReentryLoginGeneration));

    EXPECT_EQ(CurrentScene(), target);
    const auto* held = tlsEcs.actorRegistry.try_get<PlayerConnectionLostComp>(player);
    ASSERT_NE(held, nullptr) << "按断线托管重建保留";
    EXPECT_EQ(held->sessionId, kSessionAtExit);
    EXPECT_EQ(held->loginGeneration, kReentryLoginGeneration);
    EXPECT_TRUE(held->lostAt >= before);
    EXPECT_EQ(held->afkPass, clh::AfkPass::kUnknown) << "月卡要在本节点重新确认(宿主没有 EventLoop,查询没排上)";
    EXPECT_FALSE(held->hostingStarted);
    ASSERT_NO_FATAL_FAILURE(ExpectNoBoundSession());

    // 月卡确认有效:托管开始,之后服务器可以替他继续跟着队长换场景。
    const uint64_t now = TimeSystem::NowSecondsUTC();
    AfkHostingSystem::ApplyProbeResult(kExitPlayerId, held->lostAt, false, true, std::to_string(now + 3600), now);
    const auto hosted = PlayerLifecycleSystem::OfflineHostedIdentity(player);
    ASSERT_TRUE(hosted);
    EXPECT_EQ(hosted->sessionId, kSessionAtExit);
    EXPECT_EQ(hosted->loginGeneration, kReentryLoginGeneration);
}

TEST_F(HostedPlacementReentry, StaleHostedPlacementAfterANewLoginIsRejected)
{
    PlayerLifecycleSystem::HandleClientConnectionLost(player);
    constexpr uint64_t kNewLoginGeneration = kReentryLoginGeneration + 1;
    // 玩家重新登录接回(gate 路由),之后才到达的是断开那次登录的托管落点:入场栅栏按登录代次拒掉。
    ASSERT_EQ(PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired,
              EnterSourceRoute(kNewerSession, kNewLoginGeneration));
    ASSERT_NO_FATAL_FAILURE(CompleteReuseClaim());
    ASSERT_FALSE(tlsEcs.actorRegistry.any_of<PlayerConnectionLostComp>(player));

    EXPECT_EQ(PlayerLifecycleSystem::EnterGameNodeOutcome::kRejected,
              EnterTargetHosted(kSessionAtExit, kReentryLoginGeneration));

    EXPECT_EQ(CurrentScene(), source) << "不被旧的托管落点搬走";
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerConnectionLostComp>(player)) << "也不被重新放进保留";
    ASSERT_NO_FATAL_FAILURE(ExpectBoundTo(player, kNewerSession, kNewLoginGeneration));
}

TEST_F(HostedPlacementReentry, ExitingCharacterIsNotPulledBack)
{
    PlayerLifecycleSystem::HandleClientConnectionLost(player);
    // 托管到期(或被别的退出取代)正在退出:退出存盘在途,保留已摘。
    tlsEcs.actorRegistry.remove<PlayerConnectionLostComp>(player);
    tlsEcs.actorRegistry.emplace<UnregisterPlayer>(player);
    tlsEcs.actorRegistry.emplace<PlayerExitIntentComp>(player);

    EXPECT_EQ(PlayerLifecycleSystem::EnterGameNodeOutcome::kRejected,
              EnterTargetHosted(kSessionAtExit, kReentryLoginGeneration));

    EXPECT_TRUE(tlsEcs.actorRegistry.any_of<UnregisterPlayer>(player)) << "来晚的托管落点不取消退出";
    EXPECT_TRUE(tlsEcs.actorRegistry.any_of<PlayerExitIntentComp>(player));
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerConnectionLostComp>(player));
    EXPECT_EQ(CurrentScene(), source);
}

TEST_F(HostedPlacementReentry, LiveSessionEntityIsNotTurnedIntoAnOfflineHold)
{
    // 纵深防御(按构造走不到):同一次登录的托管落点撞上仍绑着活会话的实体。会话不能被摘、实体不动。
    ASSERT_NO_FATAL_FAILURE(ExpectBoundTo(player, kSessionAtExit, kReentryLoginGeneration));
    EXPECT_EQ(PlayerLifecycleSystem::EnterGameNodeOutcome::kRejected,
              EnterTargetHosted(kSessionAtExit, kReentryLoginGeneration));
    ASSERT_NO_FATAL_FAILURE(ExpectBoundTo(player, kSessionAtExit, kReentryLoginGeneration));
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerConnectionLostComp>(player));
    EXPECT_EQ(CurrentScene(), source);
}

// 托管收获简报在客户端登录进来时封存,不看有没有保留可接:保留可能已被排空的退出摘掉,或者节点停过、玩家是从库里载入的。
// 托管落点换场景、断开那次登录迟到的路由都不封 —— 托管还没结束。
TEST_F(HostedPlacementReentry, RecapIsSealedWhenAClientLogsInEvenWithoutAHold)
{
    PlayerLifecycleSystem::HandleClientConnectionLost(player);
    AfkPassSystem::OnHostingStarted(player, TimeSystem::NowSecondsUTC());
    const auto recap = [this] { return tlsEcs.actorRegistry.get<PlayerUint64Comp>(player); };
    ASSERT_NE(recap().hosted_recap_started_at(), 0u);

    ASSERT_EQ(PlayerLifecycleSystem::EnterGameNodeOutcome::kEnteredExisting,
              EnterTargetHosted(kSessionAtExit, kReentryLoginGeneration));
    EXPECT_FALSE(recap().hosted_recap_pending_ack()) << "托管落点";
    ASSERT_EQ(PlayerLifecycleSystem::EnterGameNodeOutcome::kEnteredExisting,
              EnterSourceRoute(kSessionAtExit, kReentryLoginGeneration));
    ASSERT_TRUE(tlsEcs.actorRegistry.any_of<PlayerConnectionLostComp>(player));
    EXPECT_FALSE(recap().hosted_recap_pending_ack()) << "断开那次登录迟到的路由,保留还在";

    tlsEcs.actorRegistry.remove<PlayerConnectionLostComp>(player);
    ASSERT_EQ(PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired,
              EnterSourceRoute(kNewerSession, kReentryLoginGeneration + 1));
    ASSERT_NO_FATAL_FAILURE(CompleteReuseClaim());
    EXPECT_TRUE(recap().hosted_recap_pending_ack());
    EXPECT_NE(recap().hosted_recap_ended_at(), 0u);
}

// 从库里载入的实体进场之前代次是 0(加载链先挂零值),不可改:封存排在采纳代次之前的话,它请求的那一笔存盘会被静默丢掉。
TEST_F(HostedPlacementReentry, RecapSealedForALoadedCharacterRequestsItsSave)
{
    PlayerStoreDirectFixture store; // 带事件循环:没有循环时关键进度存盘不排
    auto& registry = tlsEcs.actorRegistry;
    registry.emplace<PlayerOwnerEpochComp>(player);
    registry.get<PlayerPetComp>(player).set_starter_pet_granted(true); // 首宠发放也会请求存盘,别让它替封存答了
    AfkPassSystem::OnHostingStarted(player, TimeSystem::NowSecondsUTC());
    ASSERT_FALSE(registry.any_of<PlayerKeyProgressSaveComp>(player));

    PlayerEnterContext context;
    context.enterInfo.set_scene_id(kRelocateSourceScene);
    context.enterInfo.set_session_id(kNewerSession);
    context.enterInfo.set_enter_gs_type(LOGIN_FIRST);
    context.loginGeneration = kReentryLoginGeneration + 1;
    context.ownerEpoch = kDirectEpoch;
    SetFixtureAdmission(context);
    ASSERT_TRUE(PlayerLifecycleSystem::EnterScene(player, context));

    EXPECT_TRUE(registry.get<PlayerUint64Comp>(player).hosted_recap_pending_ack());
    const auto* keySave = registry.try_get<PlayerKeyProgressSaveComp>(player);
    ASSERT_NE(keySave, nullptr);
    EXPECT_TRUE(keySave->armed);
}

TEST_F(HostedPlacementReentry, HostedPlacementRecordsTheGateInstanceSoALateEnterFromAnotherProcessIsRejected)
{
    // scene-enter-chain-residuals.md §14.6「托管落点不带实例」的端到端口径:托管落点不经 gate 连接,旧代码的上下文不带实例,托管实体的
    // 登录身份一直不知道断开那次登录在哪个 gate 进程上,同一 node_id 上另一个进程同号、更早的一次登录迟到的入场在这里按会话号认、
    // 被放行。现在托管落点事件带上 location 为那次登录记下的实例(§14.8),入场后记进登录身份。事件 → 上下文那一段由
    // HostedPlacementEcs.ContextCarriesTheLostLoginAndNoNotifiableSession 守着,这里直接组上下文。
    constexpr std::string_view kLostLoginGate = "gate-process-of-the-lost-login";
    constexpr std::string_view kOtherGate = "gate-process-reusing-the-session-id";
    PlayerLifecycleSystem::HandleClientConnectionLost(player);
    PlayerEnterContext hosted;
    hosted.enterInfo.set_scene_id(kRelocateSourceScene + 1);
    hosted.enterInfo.set_session_id(kSessionAtExit);
    hosted.loginGeneration = kReentryLoginGeneration;
    hosted.hostedPlacement = true;
    hosted.gateInstanceId = std::string(kLostLoginGate);
    SetFixtureAdmission(hosted);
    ASSERT_EQ(PlayerLifecycleSystem::EnterGameNodeOutcome::kEnteredExisting,
              PlayerLifecycleSystem::HandleEnterGameNode(kExitPlayerId, hosted));
    EXPECT_EQ(tlsEcs.actorRegistry.get<PlayerLoginIdentityComp>(player).gateInstanceId, kLostLoginGate)
        << "托管落点带来的实例记进登录身份(原来实例未知)";

    PlayerEnterContext late;
    late.enterInfo.set_scene_id(kRelocateSourceScene);
    late.enterInfo.set_session_id(kSessionAtExit);
    late.enterInfo.set_enter_gs_type(LOGIN_RECONNECT);
    late.loginGeneration = kReentryLoginGeneration - 1;
    late.gateInstanceId = std::string(kOtherGate);
    SetFixtureAdmission(late);
    EXPECT_EQ(PlayerLifecycleSystem::EnterGameNodeOutcome::kRejected,
              PlayerLifecycleSystem::HandleEnterGameNode(kExitPlayerId, late))
        << "变异红:另一个 gate 进程上同号、更早的登录不是托管的那一次";
    EXPECT_EQ(CurrentScene(), target) << "被拒的入场不动实体";
    EXPECT_EQ(tlsEcs.actorRegistry.get<PlayerLoginIdentityComp>(player).gateInstanceId, kLostLoginGate);
}

// ── 服务器发起的同 zone 交接(组队跟随换到本 zone 别的节点,team-follow-server-trail.md §3.7)──

TEST(TravelHandoffInitiatorEcs, OnlyAServerInitiatedHandoffAcceptsAnOfflineHostedCharacter)
{
    ScopedPersistedPlayerCleanup cleanup;
    entt::entity player{entt::null};
    ASSERT_TRUE(MakeReplyTestPlayer(player)); // 本 zone = kReplyTestZone,持有 epoch 7 的资格
    auto& identity = tlsEcs.actorRegistry.emplace<PlayerLoginIdentityComp>(player);
    identity.sessionId = kSessionAtExit;
    identity.loginGeneration = 1760400000400;
    PlayerLifecycleSystem::HandleClientConnectionLost(player);
    const auto lostAt = tlsEcs.actorRegistry.get<PlayerConnectionLostComp>(player).lostAt;
    const uint64_t now = TimeSystem::NowSecondsUTC();
    AfkHostingSystem::ApplyProbeResult(kExitPlayerId, lostAt, false, true, std::to_string(now + 3600), now);
    ASSERT_TRUE(PlayerLifecycleSystem::OfflineHostedIdentity(player));
    // 进保留改过会话快照:重新按当前内存标一次"盘上已是同一份",交接的存盘走快路径,宿主里不发真实存盘。
    ASSERT_TRUE(MarkPersisted(player));
    ScopedFakeSceneManagerNode sceneManager;
    constexpr uint64_t kLeaderScene = 4321;

    EXPECT_NE(PlayerLifecycleSystem::StartTravelHandoff(player, kReplyTestZone, kLeaderScene, 0,
                                                        PlayerLifecycleSystem::TravelInitiator::kPlayer),
              static_cast<uint32_t>(kSuccess))
        << "玩家自己发起的交接要活会话";
    EXPECT_FALSE((tlsEcs.actorRegistry.any_of<PlayerTravelHandoffComp, PlayerFrozenComp>(player)));

    EXPECT_NE(PlayerLifecycleSystem::StartTravelHandoff(player, kReplyTestZone + 1, 0, 0,
                                                        PlayerLifecycleSystem::TravelInitiator::kServer),
              static_cast<uint32_t>(kSuccess))
        << "跨 zone 没有托管落点(没有 gate 可重定向)";
    EXPECT_FALSE((tlsEcs.actorRegistry.any_of<PlayerTravelHandoffComp, PlayerFrozenComp>(player)));

    EXPECT_EQ(PlayerLifecycleSystem::StartTravelHandoff(player, kReplyTestZone, kLeaderScene, 0,
                                                        PlayerLifecycleSystem::TravelInitiator::kServer),
              static_cast<uint32_t>(kSuccess))
        << "组队跟随替离线托管的角色发起:同 zone 交接照常冻结、存盘、写标记";
    const auto* travel = tlsEcs.actorRegistry.try_get<PlayerTravelHandoffComp>(player);
    ASSERT_NE(travel, nullptr) << "宿主没有 Redis:写标记前就地撤销要等资格撤回确认,保持冻结";
    EXPECT_TRUE(travel->serverInitiated);
    EXPECT_EQ(travel->sceneId, kLeaderScene);
    EXPECT_TRUE(tlsEcs.actorRegistry.any_of<PlayerFrozenComp>(player));
}

TEST(TravelHandoffInitiatorEcs, ServerInitiatedAbortUnfreezesWithoutTip)
{
    for (const bool serverInitiated : {false, true})
    {
        SCOPED_TRACE(testing::Message() << "server_initiated=" << serverInitiated);
        ScopedPersistedPlayerCleanup cleanup;
        entt::entity player{entt::null};
        ASSERT_TRUE(MakeReplyTestPlayer(player));
        AttachHandoff(player, /*correlationId=*/0);
        auto& travel = tlsEcs.actorRegistry.get<PlayerTravelHandoffComp>(player);
        travel.targetZoneId = kReplyTestZone; // 同 zone:玩家发起的未成回 kEnterSceneFailed
        travel.serverInitiated = serverInitiated;
        // 资格已原地撤回确认(ResumeTravelAfterRevocation / 撤销脚本回 1 之后的形态):直接走解冻收尾。
        travel.revokedFence = tlsEcs.actorRegistry.get<PlayerOwnerEpochComp>(player).handoffFence;

        MirrorTipPushProbe tipPush;
        PlayerTipSystem::SendToPlayer(player, kEnterSceneFailed, {});
        ASSERT_EQ(tipPush.Count(), 1) << "观察器校准:宿主没有 gate,推一次 tip 留一行 ERROR";
        tipPush.Reset();

        PlayerTravelOutcomeTestAccess::Abort(kExitPlayerId, "server-initiated abort regression");

        EXPECT_FALSE((tlsEcs.actorRegistry.any_of<PlayerTravelHandoffComp, PlayerFrozenComp>(player))) << "解冻";
        EXPECT_EQ(tipPush.Count(), serverInitiated ? 0 : 1) << "服务器发起的交接未成不回失败 tip";
    }
}

// 跟随中的玩家起了交接:冻结后的下一步就被摘出队形,「跟随」状态随之清掉,但冻结期间不推送。
// 交接未成、原地解冻时要补推,否则客户端一直显示「跟随中」。
TEST(TravelHandoffInitiatorEcs, UnfreezeInPlacePushesStatesChangedWhileFrozen)
{
    ScopedPersistedPlayerCleanup cleanup;
    entt::entity player{entt::null};
    ASSERT_TRUE(MakeReplyTestPlayer(player));
    std::vector<uint64_t> pushedMasks;
    ActorActionStateSystem::SetSelfStateSyncTestHook(
        [&pushedMasks](entt::entity, uint64_t actionMask, uint64_t, uint64_t) { pushedMasks.push_back(actionMask); });

    EXPECT_EQ(ActorActionStateSystem::AddState(player, kActorStateTeamFollow), static_cast<uint32_t>(kSuccess));
    AttachHandoff(player, /*correlationId=*/0);
    auto& travel = tlsEcs.actorRegistry.get<PlayerTravelHandoffComp>(player);
    travel.serverInitiated = true; // 不回失败 tip,与本用例无关
    travel.revokedFence = tlsEcs.actorRegistry.get<PlayerOwnerEpochComp>(player).handoffFence; // 资格已撤回确认,同上一条
    EXPECT_EQ(ActorActionStateSystem::RemoveState(player, kActorStateTeamFollow), static_cast<uint32_t>(kSuccess));
    EXPECT_EQ(pushedMasks.size(), 1u) << "冻结期间不推送";

    PlayerTravelOutcomeTestAccess::Abort(kExitPlayerId, "state push after unfreeze");

    const std::vector<uint64_t> expected{uint64_t{1} << kActorStateTeamFollow, 0};
    EXPECT_EQ(pushedMasks, expected) << "解冻后补推一次";
    ActorActionStateSystem::SetSelfStateSyncTestHook({});
}

// ── 离线托管角色的排空 / 疏散改派(player-connection-lost-hold.md §4.3)与托管落点的看护(同文 §4.4)──
// 纯判定 + ECS 级接缝。宿主没有 scene_manager、gate、玩家域 Redis:改派没发出去、核实读不到、看护的权威读推迟;
// 托管落点在宿主里的入场链(角色登记)因为目标场景不存在而当场拒绝,正好是"这一次没建出实体"。

namespace hpr = hosted_placement_retry;

TEST(HostedPlacementRetry, BudgetsCoverEveryAttemptAndNamesMatchEnums)
{
    EXPECT_EQ(hpr::kMaxRetries, 3u);
    EXPECT_TRUE(hpr::kWatchBudget >= hpr::kAttemptBudget * (hpr::kMaxRetries + 1) + hpr::TotalRetryDelay())
        << "总预算要盖住首次与每次重试的入场链,再加上全部退避";
    for (const auto delay : hpr::kRetryDelays)
    {
        EXPECT_TRUE(delay > hpr::kReadRetryInterval) << "退避要比重读间隔长";
    }
    ExpectRelocateNamesCoverEveryValue<hpr::Phase>("Phase", hpr::kPhaseCount, hpr::PhaseName);
    ExpectRelocateNamesCoverEveryValue<hpr::TickAction>("TickAction", hpr::kTickActionCount, hpr::TickActionName);
    ExpectRelocateNamesCoverEveryValue<hpr::ReadVerdict>("ReadVerdict", hpr::kReadVerdictCount, hpr::ReadVerdictName);
}

TEST(HostedPlacementRetry, TickWaitsForTheAttemptBacksOffAndGivesUpWhenExhausted)
{
    const auto t0 = hpr::Clock::time_point{} + std::chrono::hours(1);
    hpr::Watch watch = hpr::Begin(t0);
    EXPECT_EQ(watch.phase, hpr::Phase::kAttempting);
    EXPECT_TRUE(watch.deadline == t0 + hpr::kWatchBudget);
    static_assert(hpr::DecideTick(hpr::Watch{}, hpr::TickFacts{}) == hpr::TickAction::kWait, "默认值取不动的一侧");

    hpr::TickFacts facts;
    facts.attemptInFlight = true;
    EXPECT_EQ(hpr::DecideTick(watch, facts), hpr::TickAction::kWait) << "入场链在途:不动";
    facts.entityPresent = true;
    EXPECT_EQ(hpr::DecideTick(watch, facts), hpr::TickAction::kResolveLanded) << "本节点有他的实体就结清,不管是谁建的";
    facts.entityPresent = false;
    facts.attemptInFlight = false;
    facts.pastWatchDeadline = true;
    EXPECT_EQ(hpr::DecideTick(watch, facts), hpr::TickAction::kGiveUpTimeout);
    facts.pastWatchDeadline = false;
    EXPECT_EQ(hpr::DecideTick(watch, facts), hpr::TickAction::kStartBackoff) << "这一次入场链结束而没建出实体";

    hpr::StartBackoff(watch, t0);
    EXPECT_EQ(watch.phase, hpr::Phase::kBackoff);
    EXPECT_TRUE(watch.nextAt == t0 + hpr::kRetryDelays[0]);
    facts.pastNextAt = false;
    EXPECT_EQ(hpr::DecideTick(watch, facts), hpr::TickAction::kWait);
    facts.pastNextAt = true;
    EXPECT_EQ(hpr::DecideTick(watch, facts), hpr::TickAction::kRead);
    facts.attemptInFlight = true;
    EXPECT_EQ(hpr::DecideTick(watch, facts), hpr::TickAction::kWait) << "退避期间别的入场链在建他:等它的结果";
    facts.attemptInFlight = false;

    const uint32_t gen = hpr::MarkReadSent(watch);
    EXPECT_EQ(watch.phase, hpr::Phase::kReading);
    EXPECT_EQ(hpr::DecideTick(watch, facts), hpr::TickAction::kWait) << "读在途";
    EXPECT_TRUE(hpr::AcceptsReadReply(watch, gen));
    EXPECT_FALSE(hpr::AcceptsReadReply(watch, gen + 1));
    hpr::DeferRead(watch, t0 + 5s);
    EXPECT_FALSE(hpr::AcceptsReadReply(watch, gen)) << "推迟之后在途的旧应答作废";
    EXPECT_TRUE(watch.nextAt == t0 + 5s + hpr::kReadRetryInterval);

    // 每次重试结束而没建出实体进下一档退避,次数用尽就放弃。
    for (uint32_t retry = 1; retry <= hpr::kMaxRetries; ++retry)
    {
        hpr::MarkRetryStarted(watch);
        EXPECT_EQ(watch.retriesDone, retry);
        EXPECT_EQ(watch.phase, hpr::Phase::kAttempting);
        const auto expected = retry < hpr::kMaxRetries ? hpr::TickAction::kStartBackoff : hpr::TickAction::kGiveUpExhausted;
        EXPECT_EQ(hpr::DecideTick(watch, facts), expected) << "retry=" << retry;
        if (retry < hpr::kMaxRetries)
        {
            hpr::StartBackoff(watch, t0);
            EXPECT_TRUE(watch.nextAt == t0 + hpr::kRetryDelays[retry]) << "retry=" << retry;
        }
    }
}

TEST(HostedPlacementRetry, OnlyAPlacementStillPointingHereIsRetried)
{
    const hpr::ExpectedPlacement expected{78, 9, 131073, 1760400000300};
    hpr::ReadFacts facts;
    facts.present = true;
    facts.parsed = true;
    facts.locationZoneId = 3;
    facts.selfZoneId = 3;
    facts.nodeIsSelf = true;
    facts.locationSceneId = 78;
    facts.locationSessionId = 131073;
    facts.locationLoginGeneration = 1760400000300;
    facts.ownerEpoch = 9;
    facts.sceneOnThisNode = true;
    static_assert(hpr::DecideAfterRead(hpr::ReadFacts{}, hpr::ExpectedPlacement{}) == hpr::ReadVerdict::kGiveUpIndeterminate,
                  "默认值取不重试的一侧");
    EXPECT_EQ(hpr::DecideAfterRead(facts, expected), hpr::ReadVerdict::kRetry);

    const auto with = [&](auto mutate)
    {
        hpr::ReadFacts copy = facts;
        mutate(copy);
        return hpr::DecideAfterRead(copy, expected);
    };
    EXPECT_EQ(with([](hpr::ReadFacts &f) { f.present = false; }), hpr::ReadVerdict::kResolveAbsent) << "登出 / 租约清理";
    EXPECT_EQ(with([](hpr::ReadFacts &f) { f.parsed = false; }), hpr::ReadVerdict::kGiveUpIndeterminate);
    EXPECT_EQ(with([](hpr::ReadFacts &f) { f.nodeIsSelf = false; }), hpr::ReadVerdict::kResolveMoved);
    EXPECT_EQ(with([](hpr::ReadFacts &f) { f.locationZoneId = 0; }), hpr::ReadVerdict::kGiveUpIndeterminate)
        << "zone 0 证明不了是本节点";
    EXPECT_EQ(with([](hpr::ReadFacts &f) { f.selfZoneId = 0; }), hpr::ReadVerdict::kGiveUpIndeterminate);
    EXPECT_EQ(with([](hpr::ReadFacts &f) { f.locationZoneId = 4; }), hpr::ReadVerdict::kResolveMoved);
    EXPECT_EQ(with([](hpr::ReadFacts &f) { f.locationSceneId = 79; }), hpr::ReadVerdict::kResolveMoved)
        << "别的落点已提交";
    EXPECT_EQ(with([](hpr::ReadFacts &f) { f.locationSessionId = 131074; }), hpr::ReadVerdict::kResolveNewLogin);
    EXPECT_EQ(with([](hpr::ReadFacts &f) { f.locationLoginGeneration += 1; }), hpr::ReadVerdict::kResolveNewLogin);
    EXPECT_EQ(with([](hpr::ReadFacts &f) { f.ownerEpoch = 10; }), hpr::ReadVerdict::kResolveEpochMoved);
    EXPECT_EQ(with([](hpr::ReadFacts &f) { f.ownerEpoch = 0; }), hpr::ReadVerdict::kResolveEpochMoved) << "键不在 / 写坏";
    EXPECT_EQ(with([](hpr::ReadFacts &f) { f.sceneOnThisNode = false; }), hpr::ReadVerdict::kGiveUpSceneGone)
        << "仍指着这条落点,但场景已不在本节点上:重试也进不去";
}

namespace
{
constexpr uint64_t kHostedLostGeneration = 1760400000500;
constexpr std::string_view kHostedLostGate = "gate-process-of-the-hosted-login";

// 一名离线托管中的角色(断线保留 + 挂机月卡已确认),站在 kRelocateSourceScene 里,缓存 owner_epoch 5,登录身份是
// (kSessionAtExit, kHostedLostGeneration, kHostedLostGate)。调用方先构造 PlayerStoreDirectFixture(退出要提交 SQL release),
// 本函数之后再 MarkPersisted / SeedCurrentPlayerStore(进保留改过会话快照)。
void MakeHostedResident(entt::entity &player, SceneEntity &scene)
{
    player = MakeOnlinePlayer(kSessionAtExit);
    auto &identity = tlsEcs.actorRegistry.emplace<PlayerLoginIdentityComp>(player);
    identity.sessionId = kSessionAtExit;
    identity.loginGeneration = kHostedLostGeneration;
    identity.gateInstanceId = std::string(kHostedLostGate);
    tlsEcs.actorRegistry.emplace<PlayerOwnerEpochComp>(player).epoch = 5;
    tlsEcs.actorRegistry.emplace<PlayerRoleAdmissionComp>(player, kFixtureAdmissionGeneration, kFixtureOwnerRevision);
    scene = PlaceInScene(player, kRelocateSourceScene);
    PlayerLifecycleSystem::HandleClientConnectionLost(player);
    ASSERT_TRUE(tlsEcs.actorRegistry.any_of<PlayerConnectionLostComp>(player));
    const auto lostAt = tlsEcs.actorRegistry.get<PlayerConnectionLostComp>(player).lostAt;
    const uint64_t now = TimeSystem::NowSecondsUTC();
    AfkHostingSystem::ApplyProbeResult(kExitPlayerId, lostAt, false, true, std::to_string(now + 3600), now);
    ASSERT_TRUE(PlayerLifecycleSystem::OfflineHostedIdentity(player)) << "前提:离线托管中";
}

// 登记一条托管条目:托管中的角色被单场景排空、退出存盘提交,宿主没有 scene_manager → 没发出去 → 立即核实 → 读不到推迟。
void RegisterNotSentHostedRelocate()
{
    PlayerStoreDirectFixture store;
    entt::entity player{entt::null};
    SceneEntity scene{entt::null};
    ASSERT_NO_FATAL_FAILURE(MakeHostedResident(player, scene));
    ASSERT_TRUE(MarkPersisted(player));
    ASSERT_TRUE(SeedCurrentPlayerStore(player));
    ASSERT_EQ(PlayerLifecycleSystem::BeginSceneDrain(scene), 1u) << "离线托管中的角色也领改派票据";
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<PlayerConnectionLostComp>(player)) << "进退出摘掉保留,到目标节点重建";
    ASSERT_NO_FATAL_FAILURE(CommitPendingExit(store, player));
    ASSERT_FALSE(tlsEcs.actorRegistry.valid(player)) << "SQL 释放已提交,退出实体已销毁";
}

PlayerLifecycleSystem::HostedPlacement HostedPlacementForTest()
{
    PlayerLifecycleSystem::HostedPlacement placement;
    placement.playerId = kExitPlayerId;
    placement.sceneId = kRelocateSourceScene + 1;
    placement.homeZoneId = 3;
    placement.ownerEpoch = 9;
    placement.sessionId = kSessionAtExit;
    placement.loginGeneration = kHostedLostGeneration;
    placement.ownerRevision = kFixtureOwnerRevision;
    return placement;
}

// 看护表是 thread_local、不随 tlsEcs.Clear() 清:每条用例前后各推到总预算之外一次,残留的全部放弃。
void DrainHostedPlacementRetries()
{
    PlayerLifecycleSystem::SweepHostedPlacementRetries(hpr::Clock::now() + hpr::kWatchBudget + 1s);
    ASSERT_EQ(PlayerLifecycleSystem::HostedPlacementRetriesPending(), 0u);
}
} // namespace

TEST(RelocateConfirmEcs, HostedCharacterIsRelocatedThroughTheConfirmTableAndNeverPushed)
{
    // 11-11 之前:托管票据派发时去读已被退出入口摘掉的保留组件,一律作废,托管中的角色从来没被搬走过;票据也不进表。
    ASSERT_NO_FATAL_FAILURE(DrainRelocateConfirms());
    const auto before = RelocateStats();
    const auto releaseBefore = exit_release_stats::Read();

    ASSERT_NO_FATAL_FAILURE(RegisterNotSentHostedRelocate());

    const auto entry = PlayerLifecycleSystem::PeekRelocateConfirm(kExitPlayerId);
    ASSERT_TRUE(entry.has_value()) << "托管票据与在线票据一样进待确认表";
    EXPECT_TRUE(entry->hosted);
    EXPECT_EQ(entry->sessionId, kSessionAtExit) << "断开那次登录的会话号,只作身份";
    EXPECT_EQ(entry->loginGeneration, kHostedLostGeneration);
    EXPECT_EQ(entry->gateNodeId, 0u) << "没有 gate";
    EXPECT_EQ(entry->gateInstanceId, kHostedLostGate)
        << "变异红:断开那次登录所在的 gate 进程记进条目,只作入场栅栏的身份(scene-enter-chain-residuals.md §14.8)";
    EXPECT_EQ(entry->target.sceneId, kRelocateSourceScene) << "去向提示:原频道";
    EXPECT_EQ(entry->ownerRevision, kFixtureOwnerRevision) << "重发要带回的归属修订";
    EXPECT_EQ(entry->sourceSceneId, kRelocateSourceScene);
    EXPECT_EQ(entry->phase, rc::Phase::kVerifying);
    EXPECT_EQ(entry->evidence, rc::Evidence::kNotSent) << "宿主没有 scene_manager:没发出去";
    EXPECT_EQ(entry->hostedResends, 0u);

    auto expected = before;
    ++expected.ticketDecisions[RelocateIndex(rc::TicketDecision::kDispatch)];
    ++expected.notSent;
    ++expected.verifyDeferred;
    ExpectRelocateStats(RelocateStats(), expected);
    const auto skipRelocate = static_cast<std::size_t>(erm::ExitReleaseDecision::kSkipRelocate);
    EXPECT_EQ(exit_release_stats::Read().decisions[skipRelocate], releaseBefore.decisions[skipRelocate] + 1)
        << "票据被消费:标记归改派负责,A1′ 不写(与在线票据同一条互斥)";

    // 一轮核实到期仍读不到:没发出去、没有请求结局未定 → 结清;托管条目不推送(push_no_client),没有读数也就不补写凭证。
    // 读不到时不重发:重发前必须先有一次读到"仍在源场景"的权威读数。
    PlayerLifecycleSystem::SweepRelocateConfirms(rc::Clock::now() + rc::kVerifyBudget + 1s);
    EXPECT_EQ(PlayerLifecycleSystem::RelocateConfirmsPending(), 0u);
    ++expected.outcomes[RelocateIndex(rc::Outcome::kKickUnverified)];
    ++expected.push[RelocateIndex(rc::GatePushResult::kNoClient)];
    ++expected.credentialActions[RelocateIndex(rc::CredentialAction::kNone)];
    ExpectRelocateStats(RelocateStats(), expected);

    DrainRelocateConfirms();
}

TEST(RelocateConfirmEcs, HostedEntryRejectsALateEnterFromAnotherGateProcessWithTheSameSessionId)
{
    // scene-enter-chain-residuals.md §14.8:托管角色的实体销毁之后,本节点只剩托管条目记着他。条目原来不带实例,同一 node_id 上
    // 另一个 gate 进程同号、更早的一次登录迟到的入场(gate 补发不经 scene_manager)按会话号判成同一会话、被放行并结清条目。
    ASSERT_NO_FATAL_FAILURE(DrainRelocateConfirms());
    ASSERT_NO_FATAL_FAILURE(RegisterNotSentHostedRelocate());
    const auto entry = PlayerLifecycleSystem::PeekRelocateConfirm(kExitPlayerId);
    ASSERT_TRUE(entry.has_value());

    PlayerEnterContext late = FenceEnter(kSessionAtExit, kHostedLostGeneration - 1, LOGIN_RECONNECT);
    late.gateInstanceId = "gate-process-reusing-the-session-id";
    EXPECT_EQ(EnterGameNode(late), PlayerLifecycleSystem::EnterGameNodeOutcome::kRejected)
        << "变异红:另一个 gate 进程上同号、更早的登录不是托管的那一次";
    const auto kept = PlayerLifecycleSystem::PeekRelocateConfirm(kExitPlayerId);
    ASSERT_TRUE(kept.has_value()) << "条目没有被误结清";
    EXPECT_EQ(kept->seq, entry->seq);
    EXPECT_EQ(PendingEnter(), nullptr) << "被拒的入场不登记待入场上下文";

    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
}

TEST(RelocateConfirmEcs, HostedTicketIsVoidedWhenTheLoginIdentityChanged)
{
    ASSERT_NO_FATAL_FAILURE(DrainRelocateConfirms());
    PlayerStoreDirectFixture store;
    entt::entity player{entt::null};
    SceneEntity scene{entt::null};
    ASSERT_NO_FATAL_FAILURE(MakeHostedResident(player, scene));
    ASSERT_TRUE(MarkPersisted(player));
    ASSERT_TRUE(SeedCurrentPlayerStore(player));
    const auto before = RelocateStats();
    ASSERT_EQ(PlayerLifecycleSystem::BeginSceneDrain(scene), 1u);
    // 退出存盘在途期间登录身份变了(按构造只有新的一次登录会改它):票据代表的那次登录已不是实体的身份。
    tlsEcs.actorRegistry.get<PlayerLoginIdentityComp>(player).loginGeneration = kHostedLostGeneration + 1;
    ASSERT_NO_FATAL_FAILURE(CommitPendingExit(store, player));

    EXPECT_FALSE(PlayerLifecycleSystem::PeekRelocateConfirm(kExitPlayerId).has_value()) << "作废:不发改派、不登记";
    auto expected = before;
    ++expected.ticketDecisions[RelocateIndex(rc::TicketDecision::kVoidSessionReplaced)];
    ExpectRelocateStats(RelocateStats(), expected);
    DrainRelocateConfirms();
}

TEST(RelocateConfirmEcs, HostedPlacementDuringTheDrainExitKeepsTheHostedTicket)
{
    // 组队跟随的同节点托管落点恰好撞上排空退出:托管落点从不取消退出,退出照常收尾,所以票据要留着,他照样被改派;
    // 作废的话他会存盘下线。对照:普通进场(会取消退出)照旧作废票据。
    for (const bool hostedPlacement : {true, false})
    {
        SCOPED_TRACE(testing::Message() << "hosted_placement=" << hostedPlacement);
        ASSERT_NO_FATAL_FAILURE(DrainRelocateConfirms());
        PlayerStoreDirectFixture store;
        entt::entity player{entt::null};
        SceneEntity scene{entt::null};
        ASSERT_NO_FATAL_FAILURE(MakeHostedResident(player, scene));
        ASSERT_TRUE(MarkPersisted(player));
        ASSERT_TRUE(SeedCurrentPlayerStore(player));
        ASSERT_EQ(PlayerLifecycleSystem::BeginSceneDrain(scene), 1u);
        const auto before = RelocateStats();

        PlayerLifecycleSystem::ReconcileRelocateOnReentry(kExitPlayerId, kSessionAtExit, hostedPlacement);
        ASSERT_NO_FATAL_FAILURE(CommitPendingExit(store, player));

        auto expected = before;
        if (hostedPlacement)
        {
            ASSERT_TRUE(PlayerLifecycleSystem::PeekRelocateConfirm(kExitPlayerId).has_value()) << "票据留着,退出收敛时照常派发";
            EXPECT_TRUE(PlayerLifecycleSystem::PeekRelocateConfirm(kExitPlayerId)->hosted);
            ++expected.ticketDecisions[RelocateIndex(rc::TicketDecision::kDispatch)];
            ++expected.notSent;
            ++expected.verifyDeferred;
        }
        else
        {
            EXPECT_FALSE(PlayerLifecycleSystem::PeekRelocateConfirm(kExitPlayerId).has_value());
            ++expected.cancelledOnReentry;
        }
        ExpectRelocateStats(RelocateStats(), expected);
    }
    DrainRelocateConfirms();
}

// 离线托管的角色被他的玩家登录接回、复用还在等认领时,场景开始排空:排空按离线托管给他签票据、发起退出。认领成功后的入场取消了那次
// 退出,票据也要作废 —— 留着的话计划排空当他已经有票,不再给他排队(QueuePlannedEvacuation),他就留在要关掉的节点上。
TEST(ReuseClaimEcs, HostedTicketIssuedDuringTheClaimIsCancelledByTheEntry)
{
    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
    PlayerStoreDirectFixture f;
    entt::entity player{entt::null};
    SceneEntity scene{entt::null};
    ASSERT_NO_FATAL_FAILURE(MakeHostedResident(player, scene));
    ASSERT_TRUE(MarkPersisted(player));
    ASSERT_TRUE(SeedCurrentPlayerStore(player));
    constexpr uint64_t kNewLoginGeneration = kHostedLostGeneration + 1;

    ASSERT_EQ(EnterGameNode(FenceEnter(kFenceSessionB, kNewLoginGeneration)),
              PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired);
    PlayerLifecycleSystem::RequestPlayerLoad(kExitPlayerId);
    ASSERT_EQ(1u, f.sentClaims.size());
    const auto cancelledBefore = RelocateStats().cancelledOnReentry;
    ASSERT_EQ(PlayerLifecycleSystem::BeginSceneDrain(scene), 1u) << "前提:按离线托管签了票据";
    ASSERT_TRUE(tlsEcs.actorRegistry.any_of<UnregisterPlayer>(player));

    f.ReplyClaim(ClaimResponse(playerstore::LOAD_AND_CLAIM_CLAIMED, kFenceOwnerEpoch));
    ASSERT_NO_FATAL_FAILURE(ExpectBoundTo(player, kFenceSessionB, kNewLoginGeneration));
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<UnregisterPlayer>(player));
    EXPECT_EQ(RelocateStats().cancelledOnReentry, cancelledBefore + 1);
}

TEST(RelocateConfirmEcs, HostedPlacementBackOnThisNodeLandsTheHostedEntry)
{
    // 托管落点把他带回本节点(同节点的另一个频道):按断开那次登录对账 → 落地等载入;建出的实体没有会话,按登录身份
    // 认出就是他(结 landed_here)。新登录建出的实体(绑着活会话)不是那一次 → superseded,同样不踢。
    for (const bool sameLogin : {true, false})
    {
        SCOPED_TRACE(testing::Message() << "same_login=" << sameLogin);
        ASSERT_NO_FATAL_FAILURE(DrainRelocateConfirms());
        ASSERT_NO_FATAL_FAILURE(RegisterNotSentHostedRelocate());
        PlayerLifecycleSystem::ReconcileRelocateOnReentry(kExitPlayerId, kSessionAtExit);
        const auto landing = PlayerLifecycleSystem::PeekRelocateConfirm(kExitPlayerId);
        ASSERT_TRUE(landing.has_value());
        EXPECT_EQ(landing->phase, rc::Phase::kLanding) << "同一次登录的托管落点:落地等载入,不是已被取代";
        EXPECT_TRUE(landing->reentered);

        ScopedPersistedPlayerCleanup cleanup;
        const auto player = MakeOnlinePlayer(sameLogin ? kSessionAtExit : kNewerSession);
        if (sameLogin)
        {
            PlayerLifecycleSystem::RemovePlayerSession(player); // 托管落点不绑会话
        }
        auto &identity = tlsEcs.actorRegistry.emplace<PlayerLoginIdentityComp>(player);
        identity.sessionId = sameLogin ? kSessionAtExit : kNewerSession;
        identity.loginGeneration = sameLogin ? kHostedLostGeneration : kHostedLostGeneration + 1;
        const auto before = RelocateStats();
        PlayerLifecycleSystem::SweepRelocateConfirms(rc::Clock::now() + 1s);

        EXPECT_EQ(PlayerLifecycleSystem::RelocateConfirmsPending(), 0u);
        auto expected = before;
        ++expected.outcomes[RelocateIndex(sameLogin ? rc::Outcome::kLandedHere : rc::Outcome::kSuperseded)];
        ExpectRelocateStats(RelocateStats(), expected);
    }
    DrainRelocateConfirms();
}

TEST(HostedPlacementRetryEcs, ArrivalWithoutAnEntityIsWatchedBackedOffAndGivenUpWithoutAReading)
{
    ASSERT_NO_FATAL_FAILURE(DrainHostedPlacementRetries());
    PlayerStoreDirectFixture store; // 持久任务在收:允许读与重试
    tlsEcs.Clear();
    const auto t0 = hpr::Clock::now();
    PlayerLifecycleSystem::HandleHostedPlacement(HostedPlacementForTest());
    auto watch = PlayerLifecycleSystem::PeekHostedPlacementRetry(kExitPlayerId);
    ASSERT_TRUE(watch.has_value()) << "本节点没有他的实体(跨节点搬来):登记看护";
    EXPECT_EQ(watch->phase, hpr::Phase::kAttempting);
    EXPECT_EQ(watch->retriesDone, 0u);
    const auto firstDeadline = watch->deadline;
    // 宿主里目标场景不存在:角色登记当场拒绝,这一次入场链结束而没建出实体。
    ASSERT_FALSE(RoleAdmissionSystem::HasAdmissionInFlight(kExitPlayerId));

    PlayerLifecycleSystem::SweepHostedPlacementRetries(t0 + 1s);
    watch = PlayerLifecycleSystem::PeekHostedPlacementRetry(kExitPlayerId);
    ASSERT_TRUE(watch.has_value());
    EXPECT_EQ(watch->phase, hpr::Phase::kBackoff) << "没建出实体:进退避";
    const auto readAt = watch->nextAt;
    EXPECT_TRUE(readAt >= t0 + 1s + hpr::kRetryDelays[0]);

    PlayerLifecycleSystem::SweepHostedPlacementRetries(readAt - 1s);
    EXPECT_EQ(PlayerLifecycleSystem::PeekHostedPlacementRetry(kExitPlayerId)->phase, hpr::Phase::kBackoff) << "没到点";

    // 到点先读权威落点。宿主没有玩家域 Redis:读不到就推迟重读,不盲试。
    PlayerLifecycleSystem::SweepHostedPlacementRetries(readAt);
    watch = PlayerLifecycleSystem::PeekHostedPlacementRetry(kExitPlayerId);
    ASSERT_TRUE(watch.has_value());
    EXPECT_EQ(watch->phase, hpr::Phase::kBackoff);
    EXPECT_EQ(watch->retriesDone, 0u) << "没有读数不重试";
    EXPECT_TRUE(watch->nextAt == readAt + hpr::kReadRetryInterval);

    // 同一玩家又来一条落点:整条替换(后到的是更新的提交),次数与总预算重新起算。
    PlayerLifecycleSystem::HandleHostedPlacement(HostedPlacementForTest());
    watch = PlayerLifecycleSystem::PeekHostedPlacementRetry(kExitPlayerId);
    ASSERT_TRUE(watch.has_value());
    EXPECT_EQ(watch->phase, hpr::Phase::kAttempting);
    EXPECT_EQ(watch->retriesDone, 0u);
    EXPECT_TRUE(watch->deadline >= firstDeadline) << "按替换那一刻重新起算(单调时钟)";

    // 超出总预算:放弃(角色不在世界里,数据在盘上,下次登录照常载入)。
    PlayerLifecycleSystem::SweepHostedPlacementRetries(watch->deadline);
    EXPECT_FALSE(PlayerLifecycleSystem::PeekHostedPlacementRetry(kExitPlayerId).has_value());
}

TEST(HostedPlacementRetryEcs, SameNodeMoveIsNotWatchedAndAnEntityOnThisNodeResolvesTheWatch)
{
    ASSERT_NO_FATAL_FAILURE(DrainHostedPlacementRetries());
    ScopedPersistedPlayerCleanup cleanup;
    // 本节点已有他的实体(同节点换图):不登记 —— 失败了他还在原场景里、照常托管。
    MakeOnlinePlayer(kSessionAtExit);
    PlayerLifecycleSystem::HandleHostedPlacement(HostedPlacementForTest());
    EXPECT_FALSE(PlayerLifecycleSystem::PeekHostedPlacementRetry(kExitPlayerId).has_value());

    // 跨节点搬来的:登记;之后本节点有了他的实体(别的入场链建的,例如新登录),下一拍结清、不再重试。
    tlsEcs.Clear();
    SessionMap().clear();
    PlayerLifecycleSystem::HandleHostedPlacement(HostedPlacementForTest());
    ASSERT_TRUE(PlayerLifecycleSystem::PeekHostedPlacementRetry(kExitPlayerId).has_value());
    MakeOnlinePlayer(kNewerSession);
    PlayerLifecycleSystem::SweepHostedPlacementRetries(hpr::Clock::now() + 1s);
    EXPECT_FALSE(PlayerLifecycleSystem::PeekHostedPlacementRetry(kExitPlayerId).has_value());
    EXPECT_EQ(PlayerLifecycleSystem::HostedPlacementRetriesPending(), 0u);
}

// ── 托管归位:在场心跳与托管归位信息(player-connection-lost-hold.md §4.5,hosted_presence.h)──────────────
// 宿主没有玩家域 Redis:心跳经注入的发送函数接到内存里。读者是 player_locator(Go),值格式两侧钉同一条金样。

namespace
{
namespace hp = hosted_presence;

// 把心跳写接到内存里;析构时恢复生产路径。
struct HostedPresenceCapture
{
    std::vector<PlayerLifecycleSystem::HostedPresenceWrite> writes;

    HostedPresenceCapture()
    {
        PlayerLifecycleSystem::SetHostedPresenceSenderForTest([this](const PlayerLifecycleSystem::HostedPresenceWrite &write)
        {
            writes.push_back(write);
            return true;
        });
    }
    ~HostedPresenceCapture() { PlayerLifecycleSystem::SetHostedPresenceSenderForTest({}); }
};

// 代替 1 秒节拍走满一个心跳周期:每名负责中的玩家恰好轮到一次。
void RefreshHostedPresenceForOnePeriod(uint64_t fromUnixSec)
{
    for (uint64_t second = 0; second < static_cast<uint64_t>(hp::kRefreshPeriod.count()); ++second)
    {
        PlayerLifecycleSystem::RefreshHostedPresence(fromUnixSec + second);
    }
}
} // namespace

TEST(HostedPresence, ReturnRecordFormatMatchesTheGoReader)
{
    EXPECT_EQ(hp::FormatReturnRecord(3, 77, 12345, 1700000000123ull), "v1:3:77:12345:1700000000123")
        << "与 go/player_locator hosted_resume_test.go 的 hostedResumeGoldenRecord 逐字相同";
    EXPECT_TRUE(hp::ReturnRecordWritable(3, 77, 12345, 1700000000123ull));
    EXPECT_FALSE(hp::ReturnRecordWritable(0, 77, 12345, 1)) << "zone 定发给哪个 scene_manager";
    EXPECT_FALSE(hp::ReturnRecordWritable(3, 0, 12345, 1)) << "没有归属修订组不出合法请求";
    EXPECT_FALSE(hp::ReturnRecordWritable(3, 77, 0, 1));
    EXPECT_FALSE(hp::ReturnRecordWritable(3, 77, kInvalidSessionId, 1));
    EXPECT_FALSE(hp::ReturnRecordWritable(3, 77, 12345, 0));
    static_assert(hp::ReturnRecordTtlSec(1000, 400) == 600, "存活 = 月卡剩余秒数");
    static_assert(hp::ReturnRecordTtlSec(1000, 1000) == 0 && hp::ReturnRecordTtlSec(1000, 1001) == 0, "到期了不写");
    for (const Guid playerId : {Guid{1}, Guid{42}, Guid{1000003}, kExitPlayerId})
    {
        int due = 0;
        for (uint64_t second = 1'700'000'000; second < 1'700'000'000 + static_cast<uint64_t>(hp::kRefreshPeriod.count()); ++second)
        {
            due += hp::IsRefreshDue(playerId, second) ? 1 : 0;
        }
        EXPECT_EQ(due, 1) << "每名玩家每个周期恰好一秒到期: player=" << playerId;
    }
}

TEST(HostedPresenceEcs, HostingCharacterRefreshesPresenceAndReturnRecordOncePerPeriod)
{
    // 两张表都是 thread_local、不随 tlsEcs.Clear() 清:先清掉别的用例可能残留的托管条目与看护,写数才只算本例的。
    ASSERT_NO_FATAL_FAILURE(DrainRelocateConfirms());
    ASSERT_NO_FATAL_FAILURE(DrainHostedPlacementRetries());
    ScopedPersistedPlayerCleanup cleanup;
    PlayerStoreDirectFixture store;
    TestLocalNodeInfo().set_zone_id(3);
    HostedPresenceCapture capture;
    entt::entity player{entt::null};
    SceneEntity scene{entt::null};
    ASSERT_NO_FATAL_FAILURE(MakeHostedResident(player, scene));
    const uint64_t now = TimeSystem::NowSecondsUTC();

    RefreshHostedPresenceForOnePeriod(now);

    ASSERT_EQ(capture.writes.size(), 1u) << "一个周期一次,按玩家号错开";
    const auto &write = capture.writes.front();
    EXPECT_EQ(write.playerId, kExitPlayerId);
    EXPECT_EQ(write.returnRecord, hp::FormatReturnRecord(3, kFixtureOwnerRevision, kSessionAtExit, kHostedLostGeneration))
        << "托管着他的节点写归位信息:本 zone、入场登记的归属修订、断开那次登录";
    EXPECT_GT(write.returnTtlSec, 3500u) << "存活 = 月卡剩余(夹具给了一小时)";
    EXPECT_LE(write.returnTtlSec, 3600u);
}

TEST(HostedPresenceEcs, PlainHoldWithoutAConfirmedPassIsNotHosted)
{
    // 普通 25 秒保留(月卡还没确认)不算托管:不续心跳、不写归位信息 —— player_locator 也就不会替他归位。
    ASSERT_NO_FATAL_FAILURE(DrainRelocateConfirms());
    ASSERT_NO_FATAL_FAILURE(DrainHostedPlacementRetries());
    ScopedPersistedPlayerCleanup cleanup;
    TestLocalNodeInfo().set_zone_id(3);
    HostedPresenceCapture capture;
    const auto player = MakeOnlinePlayer(kSessionAtExit);
    PlayerLifecycleSystem::HandleClientConnectionLost(player);
    ASSERT_TRUE(tlsEcs.actorRegistry.any_of<PlayerConnectionLostComp>(player));

    RefreshHostedPresenceForOnePeriod(TimeSystem::NowSecondsUTC());

    EXPECT_TRUE(capture.writes.empty());
}

TEST(HostedPresenceEcs, RelocateConfirmEntryKeepsThePresenceWithoutRewritingTheReturnRecord)
{
    // 排空改派途中(实体已存盘销毁,托管条目在待确认表里):源节点仍对他负责,只续心跳;归位信息是托管时写的那份,不重写。
    ASSERT_NO_FATAL_FAILURE(DrainRelocateConfirms());
    TestLocalNodeInfo().set_zone_id(3);
    ASSERT_NO_FATAL_FAILURE(RegisterNotSentHostedRelocate());
    ASSERT_TRUE(PlayerLifecycleSystem::PeekRelocateConfirm(kExitPlayerId).has_value());
    HostedPresenceCapture capture;

    RefreshHostedPresenceForOnePeriod(TimeSystem::NowSecondsUTC());

    ASSERT_EQ(capture.writes.size(), 1u);
    EXPECT_EQ(capture.writes.front().playerId, kExitPlayerId);
    EXPECT_TRUE(capture.writes.front().returnRecord.empty());

    // 结清之后不再负责:心跳停,过期之后 player_locator 才会替他归位。
    DrainRelocateConfirms();
    capture.writes.clear();
    RefreshHostedPresenceForOnePeriod(TimeSystem::NowSecondsUTC());
    EXPECT_TRUE(capture.writes.empty());
}

TEST(HostedPresenceEcs, PlacementWatchKeepsThePresenceUntilItEnds)
{
    // 目标节点的看护(事件到了、实体还没建出来)同样算负责;看护放弃之后心跳停。
    ASSERT_NO_FATAL_FAILURE(DrainHostedPlacementRetries());
    PlayerStoreDirectFixture store;
    tlsEcs.Clear();
    PlayerLifecycleSystem::HandleHostedPlacement(HostedPlacementForTest());
    ASSERT_TRUE(PlayerLifecycleSystem::PeekHostedPlacementRetry(kExitPlayerId).has_value());
    HostedPresenceCapture capture;

    RefreshHostedPresenceForOnePeriod(TimeSystem::NowSecondsUTC());

    ASSERT_EQ(capture.writes.size(), 1u);
    EXPECT_EQ(capture.writes.front().playerId, kExitPlayerId);
    EXPECT_TRUE(capture.writes.front().returnRecord.empty());

    ASSERT_NO_FATAL_FAILURE(DrainHostedPlacementRetries());
    capture.writes.clear();
    RefreshHostedPresenceForOnePeriod(TimeSystem::NowSecondsUTC());
    EXPECT_TRUE(capture.writes.empty());
}

TEST(ReleaseFenceEcs, KeepHeldSessionEndedReleaseLeavesTheHeldEntityUntouched)
{
    // 托管归位撞门时 scene_manager 带 keep_held:本节点有他的实体(托管着、改派途中,或心跳只是没写上)就原样留着,
    // 不做代际 / 身份判定、不退出、不写凭证。同样的释放不带 keep_held 会按断线退出它(对照 SessionEndedReleaseExitsCoveredLogin)。
    ScopedPersistedPlayerCleanup cleanup;
    entt::entity player{entt::null};
    ASSERT_TRUE(MakeReleaseTarget(kReleaseExpectedEpoch, player));
    BindLoginIdentity(player, kSessionAtExit, kCoveredGeneration);
    const auto before = release_fence_stats::Read();

    PlayerLifecycleSystem::HandleSessionEndedRelease(kExitPlayerId, kReleaseExpectedEpoch, kSessionAtExit, kCoveredGeneration,
                                                     /*keepHeld=*/true);

    ASSERT_TRUE(tlsEcs.actorRegistry.valid(player));
    ExpectEntityUntouched(player, kSessionAtExit);
    const auto after = release_fence_stats::Read();
    EXPECT_EQ(after.sessionEnded, before.sessionEnded + 1);
    EXPECT_EQ(after.sessionEndedKeptHeld, before.sessionEndedKeptHeld + 1);
    EXPECT_EQ(after.verdicts, before.verdicts) << "不做归属代际判定";
    EXPECT_EQ(after.bindingDecisions, before.bindingDecisions) << "不做登录身份判定";
    EXPECT_EQ(after.credentialDecisions, before.credentialDecisions) << "持有时不走凭证";
}

TEST(ReleaseFenceEcs, KeepHeldSessionEndedReleaseWithoutHolderStillGoesForTheCredential)
{
    // 完全不持有时 keep_held 不改任何东西:照常判凭证、先读资格原件(宿主里读失败,计 read_failed)。
    ScopedPersistedPlayerCleanup cleanup;
    ScopedConfirmedNodeIdentity identity;
    ClearLocalHolderOfExitPlayer();
    const auto before = release_fence_stats::Read();

    PlayerLifecycleSystem::HandleSessionEndedRelease(kExitPlayerId, kReleaseExpectedEpoch, kSessionAtExit, kCoveredGeneration,
                                                     /*keepHeld=*/true);

    const auto after = release_fence_stats::Read();
    EXPECT_EQ(after.sessionEndedKeptHeld, before.sessionEndedKeptHeld);
    EXPECT_EQ(CredentialCount(after, rf::SessionEndedCredential::kWrite),
              CredentialCount(before, rf::SessionEndedCredential::kWrite) + 1);
    EXPECT_EQ(QualificationCount(after, rf::CredentialQualification::kReadFailed),
              QualificationCount(before, rf::CredentialQualification::kReadFailed) + 1);
}

// ============================================================================
// 同号跨实例:scene 按 (gate 实例, session_id) 认会话(docs/design/scene-enter-chain-residuals.md §10 第 1 条「e 方案 C」、§14)。
//
// gate 会话号 = node_id<<17 | 序号。同一个 node_id 短暂有两个 gate 进程(老进程还没关停、新进程已接走号)时,同一名玩家
// 可能在两边拿到同一个会话号。旧代码「同号即同会话」:老进程迟到的入场被判同一会话放行;老进程关闭旧连接时代发的
// ExitGame、旧客户端照发的消息都被当成当前会话的 —— 新会话进入断线保留,25s 后退出、存盘,玩家要重登。
// 生产里 gate 实例取自请求所走入站连接的握手身份(RpcController::HandshakePeerUuid,rpc_channel_loopback_test 的
// HandshakePeerRecordedOnTheInboundChannelReachesEveryLaterDispatch 守着那一段);这里直接填进入场上下文 / 传给判定。
// 复现残余的是 GateInstanceFenceEcs.LateEnterFromOldGateProcessIsRejected 与 ExitGameFromOldGateProcessIsStale:
// 变异核对时把 enter_fence::SameGateInstance 改成恒 true(= 旧口径「同号即同会话」),本节注明「变异红」的断言全部失败。
// ============================================================================
namespace
{
constexpr std::string_view kGateOld = "gate-node3-old-process"; // 老进程:还没关停,迟到的消息从它的连接上来
constexpr std::string_view kGateNew = "gate-node3-new-process"; // 新进程:接走了同一个 node_id,会话序号从头发
constexpr SessionId kReusedSession = kFenceSessionB;             // 两个进程上同一个会话号

PlayerEnterContext FenceEnterVia(std::string_view gateInstance, SessionId session, uint64_t generation,
                                 uint32_t enterGsType = LOGIN_REPLACE)
{
    auto ctx = FenceEnter(session, generation, enterGsType);
    ctx.gateInstanceId = std::string(gateInstance);
    return ctx;
}

// 本玩家在线、会话绑在老进程上(登录代次 A):新进程起来之前的状态。
entt::entity MakePlayerOnOldGateProcess()
{
    const auto player = MakeFencedPlayer(kReusedSession, kGenA);
    tlsEcs.actorRegistry.get<PlayerLoginIdentityComp>(player).gateInstanceId = std::string(kGateOld);
    return player;
}

// ExpectBoundTo 之外再核对身份组件记下的 gate 实例。
void ExpectBoundVia(entt::entity player, std::string_view gateInstance, SessionId session, uint64_t generation)
{
    ASSERT_NO_FATAL_FAILURE(ExpectBoundTo(player, session, generation));
    EXPECT_EQ(tlsEcs.actorRegistry.get<PlayerLoginIdentityComp>(player).gateInstanceId, gateInstance);
}

constexpr ef::Identity FenceIdentityVia(std::string_view gateInstance, SessionId session, uint64_t generation)
{
    return ef::Identity{true, session, generation, gateInstance};
}
} // namespace

TEST(GateInstanceFence, SameGateInstanceComparesOnlyWhenBothAreKnown)
{
    // 只有这一条写成编译期断言(变异 M1 下它仍成立);其余用运行期断言,变异时整个工程照常编得过、红在这里。
    static_assert(ef::SameGateInstance(kGateNew, kGateNew), "纯函数,可在编译期求值");
    EXPECT_FALSE(ef::SameGateInstance(kGateNew, kGateOld)) << "变异红:两边都已知且不同 = 另一个进程上的另一条会话";
    EXPECT_TRUE(ef::SameGateInstance({}, kGateOld)) << "当前实例未知(旧实体、托管落点建出的实体):按会话号认";
    EXPECT_TRUE(ef::SameGateInstance(kGateNew, {})) << "请求实例未知(连接没有握手身份):按会话号认";
    EXPECT_TRUE(ef::SameGateInstance({}, {}));
}

TEST(GateInstanceFence, ReusedSessionIdOnAnotherGateProcessIsNotTheSameSession)
{
    // 实体绑在新进程的同号会话上(代次 B);老进程迟到的入场带更早的代次 A。
    const ef::Identity onNew = FenceIdentityVia(kGateNew, kReusedSession, kGenB);
    EXPECT_EQ(ef::Decide(onNew, kReusedSession, kGenA, kGateOld), ef::Verdict::kRejectStale)
        << "变异红:另一个进程上的同号会话按代次裁决,老进程更早的入场拒";
    EXPECT_EQ(ef::Decide(onNew, kReusedSession, kGenB, kGateOld), ef::Verdict::kRejectConflict)
        << "变异红:代次相等而会话不同(G2 冲突)";
    EXPECT_EQ(ef::Decide(onNew, kReusedSession, 0, kGateOld), ef::Verdict::kRejectUnversioned) << "变异红";
    EXPECT_EQ(ef::Decide(onNew, kReusedSession, kGenB + 1, kGateOld), ef::Verdict::kAdmitNewer)
        << "另一个进程上更新的登录照常接管";

    // 同一进程上的同一会话:任意代次放行(同一会话一律放行不变)。
    EXPECT_EQ(ef::Decide(onNew, kReusedSession, kGenA, kGateNew), ef::Verdict::kAdmitSameSession);
    EXPECT_EQ(ef::Decide(onNew, kReusedSession, 0, kGateNew), ef::Verdict::kAdmitSameSession);
    // 任一边实例未知:按会话号认,与改动前相同。
    EXPECT_EQ(ef::Decide(onNew, kReusedSession, kGenA), ef::Verdict::kAdmitSameSession) << "请求实例未知(纯函数缺省)";
    EXPECT_EQ(ef::Decide(FenceIdentity(kReusedSession, kGenB), kReusedSession, kGenA, kGateOld),
              ef::Verdict::kAdmitSameSession)
        << "当前实例未知";

    // 改派待确认条目那一处(实体已销毁、只剩条目记着他)同样按实例认。
    const ef::Identity onlyEntry[] = {kNoIdentity, kNoIdentity, onNew};
    EXPECT_EQ(ef::DecideAll(onlyEntry, kReusedSession, kGenA, kGateOld), ef::Verdict::kRejectStale) << "变异红";
    EXPECT_EQ(ef::DecideAll(onlyEntry, kReusedSession, kGenA, kGateNew), ef::Verdict::kAdmitSameSession);
}

TEST(GateInstanceFenceEcs, LateEnterFromOldGateProcessIsRejected)
{
    // 迟到的入场(复现残余):玩家原在老进程的会话 3:k 上;新进程以同一 node_id 起来,玩家重连又拿到 3:k,新登录(代次 B)
    // 先到并接管实体;老进程的进场待办随后补发它那次入场(代次 A)。旧代码判同一会话,第二次入场照样放行、把实体按过期路由
    // 重新处置(改场景、改登录态)。
    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
    const auto player = MakePlayerOnOldGateProcess();

    const uint64_t newerBefore = FenceCount(ef::Verdict::kAdmitNewer);
    ASSERT_EQ(EnterGameNode(FenceEnterVia(kGateNew, kReusedSession, kGenB)),
              PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired)
        << "换了客户端:复用之前先认领";
    EXPECT_EQ(FenceCount(ef::Verdict::kAdmitNewer), newerBefore + 1)
        << "变异红:另一个进程上的同号会话是另一条会话,按更新的代次接管(而不是同一会话放行)";
    ASSERT_NO_FATAL_FAILURE(CompleteReuseClaim());
    ASSERT_NO_FATAL_FAILURE(ExpectBoundVia(player, kGateNew, kReusedSession, kGenB));

    const uint64_t staleBefore = FenceCount(ef::Verdict::kRejectStale);
    EXPECT_EQ(EnterGameNode(FenceEnterVia(kGateOld, kReusedSession, kGenA)),
              PlayerLifecycleSystem::EnterGameNodeOutcome::kRejected)
        << "变异红:老进程迟到的同号入场不是当前会话";
    EXPECT_EQ(FenceCount(ef::Verdict::kRejectStale), staleBefore + 1);
    ASSERT_NO_FATAL_FAILURE(ExpectBoundVia(player, kGateNew, kReusedSession, kGenB));
    EXPECT_EQ(PendingEnter(), nullptr) << "被拒的请求不登记待入场上下文";

    // 新进程上同一会话的重复路由(gate 补发、0 型换图)照旧按同一会话放行,代次不被拉低。
    const uint64_t sameBefore = FenceCount(ef::Verdict::kAdmitSameSession);
    EXPECT_EQ(EnterGameNode(FenceEnterVia(kGateNew, kReusedSession, kGenA, LOGIN_NONE)),
              PlayerLifecycleSystem::EnterGameNodeOutcome::kEnteredExisting);
    EXPECT_EQ(FenceCount(ef::Verdict::kAdmitSameSession), sameBefore + 1);
    ASSERT_NO_FATAL_FAILURE(ExpectBoundVia(player, kGateNew, kReusedSession, kGenB));

    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
}

TEST(GateInstanceFenceEcs, LateEnterFromOldGateProcessDuringLoadKeepsThePendingLoad)
{
    // 迟到入场的载入中变体:老进程那次登录的载入还在途,新进程的同号新登录覆盖了待入场上下文;老进程再补发它的入场。
    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
    ASSERT_EQ(EnterGameNode(FenceEnterVia(kGateOld, kReusedSession, kGenA, LOGIN_FIRST)),
              PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired);
    ASSERT_EQ(EnterGameNode(FenceEnterVia(kGateNew, kReusedSession, kGenB, LOGIN_REPLACE)),
              PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired);
    const PlayerEnterContext *pending = PendingEnter();
    ASSERT_NE(pending, nullptr);
    EXPECT_EQ(pending->gateInstanceId, kGateNew);
    EXPECT_EQ(pending->loginGeneration, kGenB);
    const uint64_t lifecycle = pending->fenceConfirm.lifecycle;
    ASSERT_EQ(SessionMap().count(kReusedSession), 1u)
        << "同号:映射刚被新进程这次的预登记覆盖,覆盖待入场上下文时不得当成上一条会话的映射擦掉";
    EXPECT_EQ(SessionMap().at(kReusedSession), kExitPlayerId);

    const uint64_t staleBefore = FenceCount(ef::Verdict::kRejectStale);
    EXPECT_EQ(EnterGameNode(FenceEnterVia(kGateOld, kReusedSession, kGenA, LOGIN_FIRST)),
              PlayerLifecycleSystem::EnterGameNodeOutcome::kRejected)
        << "变异红";
    EXPECT_EQ(FenceCount(ef::Verdict::kRejectStale), staleBefore + 1);
    pending = PendingEnter();
    ASSERT_NE(pending, nullptr) << "待入场上下文仍在";
    EXPECT_EQ(pending->gateInstanceId, kGateNew);
    EXPECT_EQ(pending->loginGeneration, kGenB);
    EXPECT_EQ(pending->enterInfo.enter_gs_type(), static_cast<uint32_t>(LOGIN_REPLACE));
    EXPECT_EQ(pending->fenceConfirm.lifecycle, lifecycle) << "仍是同一次载入";
    EXPECT_EQ(SessionMap().count(kReusedSession), 1u);
    EXPECT_EQ(tlsEcs.playerList.count(kExitPlayerId), 0u);

    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
}

TEST(GateInstanceFenceEcs, ExitGameFromOldGateProcessIsStale)
{
    // ExitGame 面(复现残余):老进程关闭旧连接(被踢、冲突收尾、进程退出)时代发 ExitGame(3:k, 本玩家)。会话号与玩家都对得上,
    // 旧代码照常派发,新会话进入断线保留、25s 后退出。ProcessClientPlayerMessage 在派发与一切擦除之前先问 IsStaleGateInstance,
    // 是就不派发(ExitGame 是单向消息,不回包)。宿主不跑节点层的 handler,这里核对的是那道判定与它的只读性。
    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
    const auto player = MakePlayerOnOldGateProcess();
    EXPECT_FALSE(PlayerLifecycleSystem::IsStaleGateInstance(kExitPlayerId, kReusedSession, kGateOld))
        << "新进程起来之前,老进程上的会话就是当前会话,它的 ExitGame 照常派发";
    ASSERT_EQ(EnterGameNode(FenceEnterVia(kGateNew, kReusedSession, kGenB)),
              PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired);
    // 复用之前的认领在途:实体身份还是老进程上的那次登录,新登录只在待入场上下文里。同号会话要按新登录认。
    EXPECT_TRUE(PlayerLifecycleSystem::IsStaleGateInstance(kExitPlayerId, kReusedSession, kGateOld))
        << "认领在途时老进程的 ExitGame 也不派发,取消不了新客户端的入场";
    EXPECT_FALSE(PlayerLifecycleSystem::IsStaleGateInstance(kExitPlayerId, kReusedSession, kGateNew))
        << "新客户端的消息不是陈旧的(按实体上的旧登录认会反过来)";
    EXPECT_TRUE(PlayerLifecycleSystem::IsReuseEntryPendingForSession(kExitPlayerId, kReusedSession));
    ASSERT_NO_FATAL_FAILURE(CompleteReuseClaim());
    EXPECT_FALSE(PlayerLifecycleSystem::IsReuseEntryPendingForSession(kExitPlayerId, kReusedSession));

    const uint64_t rejectedBefore = enter_fence_stats::Read().staleGateInstanceRejected;
    EXPECT_TRUE(PlayerLifecycleSystem::IsStaleGateInstance(kExitPlayerId, kReusedSession, kGateOld))
        << "变异红:老进程上的同号会话不是当前会话,它的 ExitGame 不派发";
    EXPECT_FALSE(PlayerLifecycleSystem::IsStaleGateInstance(kExitPlayerId, kReusedSession, kGateNew))
        << "当前会话自己的 ExitGame 照常派发";
    EXPECT_FALSE(PlayerLifecycleSystem::IsStaleGateInstance(kExitPlayerId, kReusedSession, {}))
        << "连接没有握手身份:不比较";
    EXPECT_FALSE(PlayerLifecycleSystem::IsStaleGateInstance(kExitPlayerId, kFenceSessionA, kGateOld))
        << "会话号不同:留给既有的陈旧会话守卫";
    EXPECT_FALSE(PlayerLifecycleSystem::IsStaleGateInstance(kFenceOtherPlayerId, kReusedSession, kGateOld))
        << "本节点上没有这名玩家";

    // 判定只读:实体照旧绑在新进程的会话上,没有进入退出,映射还在。
    ASSERT_NO_FATAL_FAILURE(ExpectBoundVia(player, kGateNew, kReusedSession, kGenB));
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<UnregisterPlayer>(player));
    EXPECT_EQ(enter_fence_stats::Read().staleGateInstanceRejected, rejectedBefore) << "判定本身不计数,节点层拒绝派发时才加";

    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
}

TEST(GateInstanceFenceEcs, OldClientMessagesDuringLoadAreStaleAndCannotCancelTheLoad)
{
    // 旧客户端消息面:新进程上的同号新登录正在载入,老进程上还连着的旧客户端照发消息(断开时还会代发 ExitGame)。
    // 旧代码把载入中的 ExitGame 当成"载入被取消",擦掉预登记映射,新登录的载入白做,玩家停在没有实体的状态。
    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
    ASSERT_EQ(EnterGameNode(FenceEnterVia(kGateNew, kReusedSession, kGenB, LOGIN_REPLACE)),
              PlayerLifecycleSystem::EnterGameNodeOutcome::kLoadRequired);

    EXPECT_TRUE(PlayerLifecycleSystem::IsStaleGateInstance(kExitPlayerId, kReusedSession, kGateOld))
        << "变异红:载入在途时按待入场上下文记下的实例认";
    EXPECT_FALSE(PlayerLifecycleSystem::IsStaleGateInstance(kExitPlayerId, kReusedSession, kGateNew));
    ASSERT_NE(PendingEnter(), nullptr);
    ASSERT_EQ(SessionMap().count(kReusedSession), 1u) << "预登记还在";
    EXPECT_EQ(SessionMap().at(kReusedSession), kExitPlayerId);

    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
}

TEST(GateInstanceFenceEcs, EnterWithoutGateInstanceKeepsTheKnownInstanceOfTheSameSession)
{
    // 托管落点等不经 gate 连接的入场不带实例:同一会话不能把已知实例抹成未知(否则老进程同号的迟到入场又按会话号放行);
    // 换了会话就照写(旧会话的实例对新会话不成立)。
    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
    const auto player = MakeFencedPlayer(kReusedSession, kGenB);
    tlsEcs.actorRegistry.get<PlayerLoginIdentityComp>(player).gateInstanceId = std::string(kGateNew);

    PlayerLifecycleSystem::RecordLoginIdentity(player, kReusedSession, kGenB, {});
    EXPECT_EQ(tlsEcs.actorRegistry.get<PlayerLoginIdentityComp>(player).gateInstanceId, kGateNew);
    EXPECT_EQ(EnterGameNode(FenceEnterVia(kGateOld, kReusedSession, kGenA)),
              PlayerLifecycleSystem::EnterGameNodeOutcome::kRejected)
        << "实例还在:老进程的迟到入场照样被拒";

    PlayerLifecycleSystem::RecordLoginIdentity(player, kFenceSessionA, kGenB + 1, {});
    const auto &identity = tlsEcs.actorRegistry.get<PlayerLoginIdentityComp>(player);
    EXPECT_EQ(identity.sessionId, kFenceSessionA);
    EXPECT_EQ(identity.loginGeneration, kGenB + 1);
    EXPECT_TRUE(identity.gateInstanceId.empty()) << "换了会话:新会话的实例未知,不沿用旧会话的";

    PlayerLifecycleSystem::RecordLoginIdentity(player, kInvalidSessionId, 0, kGateOld);
    EXPECT_EQ(tlsEcs.actorRegistry.get<PlayerLoginIdentityComp>(player).sessionId, kFenceSessionA);
    EXPECT_TRUE(tlsEcs.actorRegistry.get<PlayerLoginIdentityComp>(player).gateInstanceId.empty())
        << "没有会话的绑定不改会话,也不改实例";

    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
}

TEST(GateInstanceFenceEcs, RelocateEntryRemembersTheGateProcessOfTheSession)
{
    // 迟到入场的改派条目变体:排空把他改派出去、实体已销毁,本节点上只剩改派待确认条目记着他。条目的 gate 实例取自会话
    // 绑定时记下的实例(宿主里没有 gate,按 node_id 查只会得到空串)。老进程同号的迟到入场照样被拒,条目不被误结清。
    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
    PlayerStoreDirectFixture store;
    const auto player = MakeOnlinePlayer(kSessionAtExit);
    tlsEcs.actorRegistry.emplace<PlayerOwnerEpochComp>(player).epoch = kFenceOwnerEpoch;
    auto &identity = tlsEcs.actorRegistry.emplace<PlayerLoginIdentityComp>(player);
    identity.sessionId = kSessionAtExit;
    identity.loginGeneration = kGenB;
    identity.gateInstanceId = std::string(kGateNew);
    const auto scene = PlaceInScene(player, kRelocateSourceScene);
    ASSERT_TRUE(MarkPersisted(player)); // 最后做:快照要与退出时再 marshal 出来的那一份逐字节相同
    ASSERT_TRUE(SeedCurrentPlayerStore(player));
    ASSERT_EQ(PlayerLifecycleSystem::BeginSceneDrain(scene), 1u);
    ASSERT_NO_FATAL_FAILURE(CommitPendingExit(store, player));
    ASSERT_FALSE(tlsEcs.actorRegistry.valid(player)) << "SQL释放已提交，退出实体已销毁";
    const auto entry = PlayerLifecycleSystem::PeekRelocateConfirm(kExitPlayerId);
    ASSERT_TRUE(entry.has_value());
    EXPECT_EQ(entry->sessionId, kSessionAtExit);
    EXPECT_EQ(entry->gateInstanceId, kGateNew) << "票据与条目记的是会话所在的 gate 进程,不是按 node_id 查到的那个";

    const uint64_t staleBefore = FenceCount(ef::Verdict::kRejectStale);
    EXPECT_EQ(EnterGameNode(FenceEnterVia(kGateOld, kSessionAtExit, kGenA)),
              PlayerLifecycleSystem::EnterGameNodeOutcome::kRejected)
        << "变异红:老进程上的同号会话不是条目那条会话";
    EXPECT_EQ(FenceCount(ef::Verdict::kRejectStale), staleBefore + 1);
    const auto kept = PlayerLifecycleSystem::PeekRelocateConfirm(kExitPlayerId);
    ASSERT_TRUE(kept.has_value()) << "条目没有被误结清";
    EXPECT_EQ(kept->seq, entry->seq);
    EXPECT_EQ(kept->phase, entry->phase);
    EXPECT_EQ(PendingEnter(), nullptr);

    ASSERT_NO_FATAL_FAILURE(ResetFenceHost());
}

// ============================================================================
// scene → gate 按会话所在的 gate 进程找 gate(docs/design/scene-enter-chain-residuals.md §14.6 第二条)。
//
// 同一 node_id 短暂有两个 gate 进程、两者在 scene 上都有节点实体(老进程断线重连后重新握手登记,或开了摘除宽限期)时,
// 按会话号里的 node_id 只能取到第一个匹配的实体,绑在另一个进程上的会话的回推会投错进程(那里的同号会话是旧连接或已关闭)。
// 会话绑定时记下了实例(PlayerLoginIdentityComp::gateInstanceId)就只按实例找,找不到不退回按 node_id;没记下才按 node_id。
// 推送(SendToPlayerClient、按玩家 / 按场景广播、按会话直推)经 ResolvePlayerGateEntity / ResolveSessionGateEntity;
// scene 自发的 EnterScene(换图、建镜像后跟进、组队跟随、跨 zone 传送、改派票据)与战斗路由的实例经 BoundGateInstanceId。
// 变异核对:ResolveSessionGateEntity 改成恒 `return ResolveLocalZoneGateEntity(sessionId);`(= 旧口径),或 BoundGateInstanceId
// 删掉取身份组件实例那一支,本节与 PlayerTeamFollowTest.DifferentSceneRequestNamesTheGateProcessThatHoldsTheSession
// 注明「变异红」的断言失败。
// ============================================================================
#include "network/network_utils.h" // ResolvePlayerGateEntity / ResolveSessionGateEntity / BoundGateInstanceId / GetGateNodeId

namespace
{
constexpr std::string_view kRouteGateOld = "gate-route-old-process";
constexpr std::string_view kRouteGateNew = "gate-route-new-process";
constexpr uint32_t kRouteZone = 3;

// 本 zone 里、会话号所在 node_id 上的一个 gate 进程。
entt::entity AddSessionGate(std::string_view instance, SessionId session)
{
    auto &gates = tlsNodeContextManager.GetRegistry(eNodeType::GateNodeService);
    const auto gate = gates.create();
    auto &info = gates.emplace<NodeInfo>(gate);
    info.set_zone_id(kRouteZone);
    info.set_node_id(GetGateNodeId(session));
    info.set_node_uuid(std::string(instance));
    return gate;
}

// gate 节点表在 tlsNodeContextManager 里,不随 tlsEcs.Clear() 复位。
void ResetRouteHost()
{
    tlsNodeContextManager.GetRegistry(eNodeType::GateNodeService).clear();
    ResetFenceHost();
    TestLocalNodeInfo().set_zone_id(kRouteZone);
}
} // namespace

TEST(GateInstanceRouteEcs, PushGoesOnlyToTheGateProcessThatHoldsTheSession)
{
    // 两个进程都在:旧代码两种绑定得到同一个实体(按 node_id 的第一个匹配),不论实体遍历顺序,两条里总有一条红。
    ASSERT_NO_FATAL_FAILURE(ResetRouteHost());
    const auto oldGate = AddSessionGate(kRouteGateOld, kReusedSession);
    const auto newGate = AddSessionGate(kRouteGateNew, kReusedSession);
    const auto player = MakeFencedPlayer(kReusedSession, kGenB);
    auto &identity = tlsEcs.actorRegistry.get<PlayerLoginIdentityComp>(player);

    identity.gateInstanceId = std::string(kRouteGateNew);
    EXPECT_EQ(ResolvePlayerGateEntity(player, kReusedSession), std::optional{newGate}) << "变异红";
    EXPECT_EQ(BoundGateInstanceId(player, kReusedSession), kRouteGateNew);
    identity.gateInstanceId = std::string(kRouteGateOld);
    EXPECT_EQ(ResolvePlayerGateEntity(player, kReusedSession), std::optional{oldGate}) << "变异红";
    EXPECT_EQ(BoundGateInstanceId(player, kReusedSession), kRouteGateOld);

    // 会话所在的进程已不在本节点上(实体随 etcd 摘除销毁):找不到,不退回按 node_id 推给另一个进程。
    tlsNodeContextManager.GetRegistry(eNodeType::GateNodeService).destroy(oldGate);
    EXPECT_FALSE(ResolvePlayerGateEntity(player, kReusedSession).has_value())
        << "变异红:另一个进程上没有这条会话,推过去要么推不到、要么推给同号的另一名玩家";
    EXPECT_FALSE(ResolveSessionGateEntity(kReusedSession, std::string(kRouteGateOld)).has_value()) << "变异红";
    EXPECT_EQ(ResolveSessionGateEntity(kReusedSession, std::string(kRouteGateNew)), std::optional{newGate});
    EXPECT_EQ(BoundGateInstanceId(player, kReusedSession), kRouteGateOld)
        << "自发的 EnterScene 照带会话所在的进程,不换成按 node_id 查到的那个";

    ASSERT_NO_FATAL_FAILURE(ResetRouteHost());
}

TEST(GateInstanceRouteEcs, UnknownInstanceFallsBackToTheNodeIdOfTheSession)
{
    // 实例未知时与改动前相同:按会话号里的 node_id 找。
    ASSERT_NO_FATAL_FAILURE(ResetRouteHost());
    const auto gate = AddSessionGate(kRouteGateNew, kReusedSession);
    const auto player = MakeFencedPlayer(kReusedSession, 0);
    EXPECT_EQ(ResolvePlayerGateEntity(player, kReusedSession), std::optional{gate}) << "没有身份组件(旧实体)";
    EXPECT_EQ(BoundGateInstanceId(player, kReusedSession), kRouteGateNew);
    EXPECT_EQ(ResolveSessionGateEntity(kReusedSession, {}), std::optional{gate}) << "按会话直推不带实例(载入在途的提示)";

    auto &identity = tlsEcs.actorRegistry.emplace<PlayerLoginIdentityComp>(player);
    identity.sessionId = kReusedSession;
    identity.loginGeneration = kGenB;
    EXPECT_EQ(ResolvePlayerGateEntity(player, kReusedSession), std::optional{gate}) << "实例未知(托管落点建出的实体)";

    identity.sessionId = kFenceSessionA;
    identity.gateInstanceId = std::string(kRouteGateOld);
    EXPECT_EQ(ResolvePlayerGateEntity(player, kReusedSession), std::optional{gate})
        << "记下的实例属于另一条会话,对这一条不成立";
    EXPECT_EQ(BoundGateInstanceId(player, kReusedSession), kRouteGateNew);

    // 本 zone 没有这个 node_id 上的 gate:找不到,请求带空实例(与改动前相同)。
    tlsNodeContextManager.GetRegistry(eNodeType::GateNodeService).clear();
    EXPECT_FALSE(ResolvePlayerGateEntity(player, kReusedSession).has_value());
    EXPECT_TRUE(BoundGateInstanceId(player, kReusedSession).empty());

    ASSERT_NO_FATAL_FAILURE(ResetRouteHost());
}
