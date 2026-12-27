// 直接编译生产 AOI/Grid/Interest/View，只替换网络发送边界，观察实际接收者和消息体。
// 单向关注的验收场景见 docs/design/aoi-directed-interest.md「验收场景」。
#include <gtest/gtest.h>
#include "actor/actor_net_id.h"
#include "core/system/id_generator.h"
#include "engine/core/type_define/player_guid_comp.h"
#include "engine/core/type_define/type_define.h"  // kInvalidSessionId
#include "engine/core/utils/registry/actor_log.h"
#include "generated/attribute/actorbaseattributess2c_attribute_sync.h"
#include "rpc/service_metadata/player_state_attribute_sync_service_metadata.h"
#include <algorithm>
#include <chrono>
#include <cmath>
#include <limits>
#include <optional>
#include <vector>
#include "hexagons_grid.h"
#include "spatial/system/aoi.h"
#include "spatial/system/grid.h"
#include "spatial/system/interest.h"
#include "spatial/comp/scene_node_scene_comp.h"
#include "spatial/constants/view.h"
#include "combat/buff/comp/buff_comp.h"
#include "combat/engagement/comp/combat_engagement_comp.h"
#include "combat/engagement/system/combat_engagement.h"
#include "modules/scene/comp/scene_comp.h"
#include "player/comp/afk_comp.h"
#include "player/comp/player_frozen_comp.h"
#include "player/comp/team_follow_comp.h"
#include "proto/common/component/actor_comp.pb.h"
#include "proto/common/component/base_comp.pb.h"
#include "proto/common/component/battle_comp.pb.h"
#include "proto/common/component/npc_comp.pb.h"
#include "proto/common/component/player_comp.pb.h"
#include "proto/common/component/player_network_comp.pb.h"
#include "proto/scene/player_movement.pb.h"
#include "proto/scene/player_scene.pb.h"
#include "proto/scene/scene_info.pb.h"
#include "spatial/system/actor_motion.h"
#include "spatial/system/aoi_load.h"
#include "spatial/system/facing.h"
#include "spatial/system/movement.h"  // ActorMoveBatch
#include "spatial/system/view.h"
#include "rpc/service_metadata/player_movement_service_metadata.h"
#include "rpc/service_metadata/player_scene_service_metadata.h"
#include "thread_context/ecs_context.h"

namespace {
struct Delivery {
    uint32_t messageId;
    entt::entity receiver;
    std::string body;
};
std::vector<Delivery> deliveries;

struct BroadcastDelivery {
    uint32_t messageId;
    EntityUnorderedSet receivers;
    std::string body;
};
std::vector<BroadcastDelivery> broadcasts;

int CreatesFor(entt::entity receiver, entt::entity target) {
    int count = 0;
    for (const auto& sent : deliveries) {
        if (sent.receiver != receiver || sent.messageId != SceneSceneClientPlayerNotifyActorListCreateMessageId) continue;
        ActorListCreateS2C message;
        EXPECT_TRUE(message.ParseFromString(sent.body));
        for (const auto& actor : message.actor_list()) if (actor.entity() == actor_net_id::Of(tlsEcs.actorRegistry, target)) ++count;
    }
    return count;
}

int DestroysFor(entt::entity receiver, entt::entity target) {
    int count = 0;
    for (const auto& sent : deliveries) {
        if (sent.receiver != receiver || sent.messageId != SceneSceneClientPlayerNotifyActorListDestroyMessageId) continue;
        ActorListDestroyS2C message;
        EXPECT_TRUE(message.ParseFromString(sent.body));
        for (auto actor : message.entity()) if (actor == actor_net_id::Of(tlsEcs.actorRegistry, target)) ++count;
    }
    return count;
}

// 离场路径发的是单实体 ActorDestroyS2C。
int ActorDestroysFor(entt::entity receiver, entt::entity target) {
    int count = 0;
    for (const auto& sent : deliveries) {
        if (sent.receiver != receiver || sent.messageId != SceneSceneClientPlayerNotifyActorDestroyMessageId) continue;
        ActorDestroyS2C message;
        EXPECT_TRUE(message.ParseFromString(sent.body));
        if (message.entity() == actor_net_id::Of(tlsEcs.actorRegistry, target)) ++count;
    }
    return count;
}

// receiver 最近一次收到的 target 创建消息里的 x 坐标;没收到返回 NaN。
double CreatedX(entt::entity receiver, entt::entity target) {
    double x = std::numeric_limits<double>::quiet_NaN();
    for (const auto& sent : deliveries) {
        if (sent.receiver != receiver || sent.messageId != SceneSceneClientPlayerNotifyActorListCreateMessageId) continue;
        ActorListCreateS2C message;
        EXPECT_TRUE(message.ParseFromString(sent.body));
        for (const auto& actor : message.actor_list()) {
            if (actor.entity() == actor_net_id::Of(tlsEcs.actorRegistry, target)) x = actor.transform().location().x();
        }
    }
    return x;
}

// receiver 最近一次收到的 target 创建消息里的 Transform;没收到返回空。
std::optional<Transform> CreatedTransform(entt::entity receiver, entt::entity target) {
    std::optional<Transform> created;
    for (const auto& sent : deliveries) {
        if (sent.receiver != receiver || sent.messageId != SceneSceneClientPlayerNotifyActorListCreateMessageId) continue;
        ActorListCreateS2C message;
        EXPECT_TRUE(message.ParseFromString(sent.body));
        for (const auto& actor : message.actor_list()) {
            if (actor.entity() == actor_net_id::Of(tlsEcs.actorRegistry, target)) created = actor.transform();
        }
    }
    return created;
}

// receiver 收到的 target 的移动,按到达先后:ActorMoveS2C 整条,或 ActorMoveListS2C 里 target 的那一项。
std::vector<ActorMoveS2C> MovesFor(entt::entity receiver, entt::entity target) {
    std::vector<ActorMoveS2C> moves;
    const auto netId = actor_net_id::Of(tlsEcs.actorRegistry, target);
    for (const auto& sent : deliveries) {
        if (sent.receiver != receiver) continue;
        if (sent.messageId == SceneMovementClientPlayerNotifyActorMoveMessageId) {
            ActorMoveS2C move;
            EXPECT_TRUE(move.ParseFromString(sent.body));
            if (move.entity() == netId) moves.push_back(move);
        } else if (sent.messageId == SceneMovementClientPlayerNotifyActorMoveListMessageId) {
            ActorMoveListS2C list;
            EXPECT_TRUE(list.ParseFromString(sent.body));
            for (const auto& move : list.moves()) {
                if (move.entity() == netId) moves.push_back(move);
            }
        }
    }
    return moves;
}

// receiver 收到的消息号,按到达先后。
std::vector<uint32_t> MessageIdsFor(entt::entity receiver) {
    std::vector<uint32_t> ids;
    for (const auto& sent : deliveries) {
        if (sent.receiver == receiver) ids.push_back(sent.messageId);
    }
    return ids;
}

// 移动、属性、技能广播的接收者:反向索引里可见的观察者。
EntityUnorderedSet VisibleWatchersOf(entt::entity target) {
    EntityVector watchers;
    InterestSystem::GetVisibleWatchers(target, watchers);
    return {watchers.begin(), watchers.end()};
}

AoiFollowGrant SkillGrant(uint64_t id, bool revealsStealth = false) {
    return AoiFollowGrant{AoiFollowSource{AoiFollowKind::kSkill, id}, AoiPriority::kPinned, revealsStealth};
}

AoiFollowGrant TeamGrant(uint64_t teamId) {
    return AoiFollowGrant{AoiFollowSource{AoiFollowKind::kTeam, teamId}, AoiPriority::kTeammate, false};
}

// 任务玩法还没接入关注:用一个技能来源带任务 NPC 标签,模拟「玩家正关注着的任务 NPC」。
AoiFollowGrant QuestNpcGrant(uint64_t id) {
    return AoiFollowGrant{AoiFollowSource{AoiFollowKind::kSkill, id}, AoiPriority::kQuestNpc, false};
}

// 实体当前位置所在的六边形格。
Hex HexOf(entt::entity entity) {
    return GridSystem::CalculateHexPosition(tlsEcs.actorRegistry.get<Transform>(entity));
}

class AoiDeliveryTest : public ::testing::Test {
protected:
    SceneEntity scene = entt::null;
    void SetUp() override {
        tlsEcs.Clear();
        tlsIdGeneratorManager.SetNodeId(93);
        actor_net_id::Install(tlsEcs.actorRegistry);
        deliveries.clear();
        broadcasts.clear();
        scene = tlsEcs.sceneRegistry.create();
    }
    void TearDown() override { tlsEcs.Clear(); deliveries.clear(); broadcasts.clear(); }
    entt::entity Spawn(double x = 0, double y = 0) {
        auto entity = tlsEcs.actorRegistry.create();
        EXPECT_NE(0, actor_net_id::Assign(tlsEcs.actorRegistry, entity));
        auto& transform = tlsEcs.actorRegistry.emplace<Transform>(entity);
        transform.mutable_location()->set_x(x);
        transform.mutable_location()->set_y(y);
        tlsEcs.actorRegistry.emplace<SceneEntityComp>(entity, SceneEntityComp{scene});
        tlsEcs.actorRegistry.emplace<Player>(entity);
        tlsEcs.actorRegistry.emplace<PlayerGuidComp>(entity, 10000 + entt::to_integral(entity));
        return entity;
    }
    // 生产代码还不刷怪:按 NPC 的身份造一个(带 Npc 标记,不是玩家)。
    entt::entity SpawnNpc(double x, double y) {
        const auto npc = Spawn(x, y);
        tlsEcs.actorRegistry.remove<Player, PlayerGuidComp>(npc);
        tlsEcs.actorRegistry.emplace<Npc>(npc);
        return npc;
    }
    static void MoveTo(entt::entity entity, double x, double y) {
        auto& location = *tlsEcs.actorRegistry.get<Transform>(entity).mutable_location();
        location.set_x(x);
        location.set_y(y);
    }
    // 挂上客户端会话:移动(含进视野补发)只发给有客户端的观察者。Spawn 出来的实体默认没有。
    static void GiveClient(entt::entity entity) {
        tlsEcs.actorRegistry.emplace<PlayerSessionSnapshotComp>(entity);
    }
    // 给实体一个水平速度(只写组件,不推进位置)。
    static void Walk(entt::entity entity, double velocityX, double velocityY) {
        auto& velocity = tlsEcs.actorRegistry.get_or_emplace<Velocity>(entity);
        velocity.set_x(velocityX);
        velocity.set_y(velocityY);
    }
};
}

// 测试只截获既有发送函数；生产 AOI 和可见性/容量/隐身判定未替换。
void SendToPlayerClient(uint32_t id, const google::protobuf::Message& message, entt::entity receiver) {
    deliveries.push_back({id, receiver, message.SerializeAsString()});
}
void BroadcastToPlayerClients(uint32_t id, const google::protobuf::Message& message, const EntityUnorderedSet& receivers) {
    const auto body = message.SerializeAsString();
    broadcasts.push_back({id, receivers, body});
    for (auto receiver : receivers) deliveries.push_back({id, receiver, body});
}
void BroadcastToPlayerClients(uint32_t id, const google::protobuf::Message& message, const EntityVector& receivers) {
    const auto body = message.SerializeAsString();
    broadcasts.push_back({id, EntityUnorderedSet(receivers.begin(), receivers.end()), body});
    for (auto receiver : receivers) deliveries.push_back({id, receiver, body});
}

TEST_F(AoiDeliveryTest, EnterBroadcastSharesOneActorBodyAcrossAcceptedObservers) {
    const auto firstObserver = Spawn();
    const auto secondObserver = Spawn(1, 0);
    const auto fullObserver = Spawn(2, 0);
    AoiSystem::Update(0);
    tlsEcs.actorRegistry.emplace<AoiClientCapacityComp>(fullObserver, AoiClientCapacityComp{kAoiListCapacityMin});
    for (uint32_t i = 0; i < kAoiListCapacityMin; ++i) {
        const auto pinned = tlsEcs.actorRegistry.create();
        ASSERT_TRUE(InterestSystem::AddAoiEntity(fullObserver, pinned, AoiPriority::kPinned));
    }
    const auto entrant = Spawn();
    deliveries.clear();
    broadcasts.clear();

    AoiSystem::Update(0);

    ASSERT_EQ(1u, broadcasts.size());
    const auto& sent = broadcasts.front();
    EXPECT_EQ(SceneSceneClientPlayerNotifyActorListCreateMessageId, sent.messageId);
    EXPECT_EQ((EntityUnorderedSet{firstObserver, secondObserver}), sent.receivers);
    ActorListCreateS2C message;
    ASSERT_TRUE(message.ParseFromString(sent.body));
    ASSERT_EQ(1, message.actor_list_size());
    EXPECT_EQ(actor_net_id::Of(tlsEcs.actorRegistry, entrant), message.actor_list(0).entity());
    EXPECT_EQ(1, CreatesFor(firstObserver, entrant));
    EXPECT_EQ(1, CreatesFor(secondObserver, entrant));
    EXPECT_EQ(0, CreatesFor(fullObserver, entrant));
    EXPECT_EQ(1, CreatesFor(entrant, firstObserver));
    EXPECT_EQ(1, CreatesFor(entrant, secondObserver));
    EXPECT_EQ(1, CreatesFor(entrant, fullObserver));

    deliveries.clear();
    broadcasts.clear();
    AoiSystem::Update(0);
    EXPECT_TRUE(deliveries.empty());
    EXPECT_TRUE(broadcasts.empty());
}

TEST_F(AoiDeliveryTest, SpatialLeaveBroadcastExcludesFollowersAndUninterestedObservers) {
    const auto firstObserver = Spawn();
    const auto secondObserver = Spawn(1, 0);
    const auto pinnedObserver = Spawn(2, 0);
    const auto uninterestedObserver = Spawn(3, 0);
    const auto mover = Spawn();
    AoiSystem::Update(0);
    ASSERT_TRUE(AoiSystem::Follow(pinnedObserver, mover, SkillGrant(1)));
    InterestSystem::RemoveAoiEntity(uninterestedObserver, mover);
    deliveries.clear();
    broadcasts.clear();
    auto& transform = tlsEcs.actorRegistry.get<Transform>(mover);
    transform.mutable_location()->set_x(1000);
    transform.mutable_location()->set_y(1000);

    AoiSystem::Update(0);

    ASSERT_EQ(1u, broadcasts.size());
    const auto& sent = broadcasts.front();
    EXPECT_EQ(SceneSceneClientPlayerNotifyActorListDestroyMessageId, sent.messageId);
    EXPECT_EQ((EntityUnorderedSet{firstObserver, secondObserver}), sent.receivers);
    ActorListDestroyS2C message;
    ASSERT_TRUE(message.ParseFromString(sent.body));
    ASSERT_EQ(1, message.entity_size());
    EXPECT_EQ(actor_net_id::Of(tlsEcs.actorRegistry, mover), message.entity(0));
    EXPECT_EQ(1, DestroysFor(firstObserver, mover));
    EXPECT_EQ(1, DestroysFor(secondObserver, mover));
    EXPECT_EQ(0, DestroysFor(pinnedObserver, mover));
    EXPECT_EQ(0, DestroysFor(uninterestedObserver, mover));
    EXPECT_EQ(1, DestroysFor(mover, firstObserver));
    EXPECT_EQ(1, DestroysFor(mover, secondObserver));
    EXPECT_TRUE(tlsEcs.actorRegistry.get<AoiListComp>(pinnedObserver).IsVisible(mover));
}

TEST_F(AoiDeliveryTest, VisibilityResetBroadcastsRemovalAndNextUpdateRebuildsObservers) {
    const auto firstObserver = Spawn();
    const auto secondObserver = Spawn(1, 0);
    const auto pinnedObserver = Spawn(2, 0);
    const auto mover = Spawn();
    AoiSystem::Update(0);
    ASSERT_TRUE(AoiSystem::Follow(pinnedObserver, mover, SkillGrant(1)));
    deliveries.clear();
    broadcasts.clear();

    AoiSystem::ResetEntityVisibility(mover);

    ASSERT_EQ(1u, broadcasts.size());
    const auto& sent = broadcasts.front();
    EXPECT_EQ(SceneSceneClientPlayerNotifyActorListDestroyMessageId, sent.messageId);
    EXPECT_EQ((EntityUnorderedSet{firstObserver, secondObserver}), sent.receivers);
    EXPECT_EQ(1, DestroysFor(firstObserver, mover));
    EXPECT_EQ(1, DestroysFor(secondObserver, mover));
    EXPECT_EQ(0, DestroysFor(pinnedObserver, mover));
    EXPECT_EQ(1, DestroysFor(mover, firstObserver));
    EXPECT_EQ(1, DestroysFor(mover, secondObserver));
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<Hex>(mover));
    EXPECT_TRUE(tlsEcs.actorRegistry.get<AoiListComp>(pinnedObserver).IsVisible(mover));

    deliveries.clear();
    broadcasts.clear();
    AoiSystem::Update(0);

    ASSERT_EQ(1u, broadcasts.size());
    EXPECT_EQ(SceneSceneClientPlayerNotifyActorListCreateMessageId, broadcasts.front().messageId);
    EXPECT_EQ((EntityUnorderedSet{firstObserver, secondObserver}), broadcasts.front().receivers);
    EXPECT_EQ(1, CreatesFor(firstObserver, mover));
    EXPECT_EQ(1, CreatesFor(secondObserver, mover));
    EXPECT_EQ(0, CreatesFor(pinnedObserver, mover));
    EXPECT_EQ(1, CreatesFor(mover, firstObserver));
    EXPECT_EQ(1, CreatesFor(mover, secondObserver));
}

TEST_F(AoiDeliveryTest, EmptySceneAndLoneActorCreateOnlyOccupiedGridState) {
    AoiSystem::Update(0);
    EXPECT_FALSE(tlsEcs.sceneRegistry.any_of<SceneGridListComp>(scene));
    const auto loneActor = Spawn();
    AoiSystem::Update(0);
    EXPECT_TRUE(tlsEcs.sceneRegistry.any_of<SceneGridListComp>(scene));
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<AoiListComp>(loneActor));
    EXPECT_TRUE(deliveries.empty());
}

TEST_F(AoiDeliveryTest, DestroyedTargetDoesNotCreateWatchersInterestList) {
    const auto watcher = Spawn();
    const auto target = Spawn();
    tlsEcs.actorRegistry.destroy(target);
    EXPECT_FALSE(InterestSystem::AddAoiEntity(watcher, target));
    EXPECT_FALSE(InterestSystem::AddAoiEntity(watcher, target, AoiPriority::kPinned));
    EXPECT_FALSE(AoiSystem::Follow(watcher, target, SkillGrant(1)));
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<AoiListComp>(watcher));
    EXPECT_TRUE(deliveries.empty());
}

TEST_F(AoiDeliveryTest, StationaryObserverReceivesNewEntrantWithoutMoving) {
    auto stationary = Spawn();
    AoiSystem::Update(0);
    deliveries.clear();
    auto entrant = Spawn();
    AoiSystem::Update(0);
    EXPECT_EQ(CreatesFor(stationary, entrant), 1) << "既有静止玩家必须收到后来者的 ActorCreate";
    EXPECT_EQ(CreatesFor(entrant, stationary), 1);
    EXPECT_EQ(CreatesFor(stationary, stationary), 0);
    deliveries.clear();
    for (int frame = 0; frame < 10; ++frame) AoiSystem::Update(0.1);
    EXPECT_TRUE(deliveries.empty()) << "稳定视野不得每帧重复发送出生消息";
}

TEST_F(AoiDeliveryTest, MovingOutNotifiesBothObservers) {
    auto stationary = Spawn();
    AoiSystem::Update(0);
    auto mover = Spawn();
    AoiSystem::Update(0);
    deliveries.clear();
    auto* transform = tlsEcs.actorRegistry.try_get<Transform>(mover);
    ASSERT_NE(transform, nullptr);
    transform->mutable_location()->set_x(1000);
    transform->mutable_location()->set_y(1000);
    AoiSystem::Update(0);
    EXPECT_EQ(DestroysFor(stationary, mover), 1) << "静止观察者也必须清除移出视野的角色";
    EXPECT_EQ(DestroysFor(mover, stationary), 1);
}

TEST_F(AoiDeliveryTest, HiddenEntrantIsNotBroadcastToObserver) {
    auto stationary = Spawn();
    AoiSystem::Update(0);
    auto entrant = Spawn();
    tlsEcs.actorRegistry.emplace<StealthedTagComp>(entrant);
    deliveries.clear();
    AoiSystem::Update(0);
    EXPECT_EQ(CreatesFor(stationary, entrant), 0);
    EXPECT_EQ(CreatesFor(entrant, stationary), 1);
}

TEST_F(AoiDeliveryTest, FullObserverDoesNotReceiveRejectedNormalEntrant) {
    auto stationary = Spawn();
    AoiSystem::Update(0);
    tlsEcs.actorRegistry.emplace<AoiClientCapacityComp>(stationary, AoiClientCapacityComp{kAoiListCapacityMin});
    for (uint32_t i = 0; i < kAoiListCapacityMin; ++i) {
        auto pinned = tlsEcs.actorRegistry.create();
        ASSERT_TRUE(InterestSystem::AddAoiEntity(stationary, pinned, AoiPriority::kPinned));
    }
    auto entrant = Spawn();
    deliveries.clear();
    AoiSystem::Update(0);
    EXPECT_EQ(CreatesFor(stationary, entrant), 0);
    EXPECT_EQ(CreatesFor(entrant, stationary), 1);
}

TEST_F(AoiDeliveryTest, ExplicitFollowIsNotDestroyedOnSpatialLeave) {
    auto stationary = Spawn();
    AoiSystem::Update(0);
    auto mover = Spawn();
    AoiSystem::Update(0);
    ASSERT_TRUE(AoiSystem::Follow(stationary, mover, SkillGrant(1)));
    deliveries.clear();
    auto* transform = tlsEcs.actorRegistry.try_get<Transform>(mover);
    ASSERT_NE(transform, nullptr);
    transform->mutable_location()->set_x(1000);
    transform->mutable_location()->set_y(1000);
    AoiSystem::Update(0);
    EXPECT_EQ(DestroysFor(stationary, mover), 0);
    EXPECT_EQ(DestroysFor(mover, stationary), 1);
}

TEST_F(AoiDeliveryTest, VisibilityAndLeaveNotificationsCarryCorrectBodies) {
    auto stationary = Spawn();
    AoiSystem::Update(0);
    auto mover = Spawn();
    AoiSystem::Update(0); // ActorListCreate
    auto* transform = tlsEcs.actorRegistry.try_get<Transform>(mover);
    ASSERT_NE(transform, nullptr);
    transform->mutable_location()->set_x(1000);
    transform->mutable_location()->set_y(1000);
    AoiSystem::Update(0); // ActorListDestroy
    auto returner = Spawn();
    AoiSystem::Update(0);
    AoiSystem::OnLeaveScene(returner); // ActorDestroy(离场者的移除按单实体消息广播)

    // 前置条件:三条路径确实都发过消息,且消息体正确。
    ASSERT_EQ(CreatesFor(stationary, mover), 1);
    ASSERT_EQ(DestroysFor(stationary, mover), 1);
    int actorDestroyToStationary = 0;
    for (const auto& sent : deliveries) {
        if (sent.receiver != stationary || sent.messageId != SceneSceneClientPlayerNotifyActorDestroyMessageId) continue;
        ActorDestroyS2C message;
        ASSERT_TRUE(message.ParseFromString(sent.body));
        EXPECT_EQ(message.entity(), actor_net_id::Of(tlsEcs.actorRegistry, returner));
        ++actorDestroyToStationary;
    }
    ASSERT_EQ(actorDestroyToStationary, 1);
}

TEST_F(AoiDeliveryTest, LeaveCleansRelationsThroughIndexesOnly) {
    const auto target = Spawn(0, 0);
    const auto nearby = Spawn(1, 0);
    const auto bystander = Spawn(500, 500);
    AoiSystem::Update(0);
    ASSERT_FALSE(tlsEcs.actorRegistry.any_of<AoiListComp>(bystander));
    // 直接写正向表、绕过反向索引,代表一条与 target 没有索引关联的条目:
    // 离场若退化成扫描全节点的 AoiListComp,这条会被误删并发出移除。
    tlsEcs.actorRegistry.emplace<AoiListComp>(bystander).entries.emplace(target, AoiEntry{});
    deliveries.clear();

    AoiSystem::OnLeaveScene(target);

    EXPECT_EQ(1, ActorDestroysFor(nearby, target));
    EXPECT_FALSE(tlsEcs.actorRegistry.get<AoiListComp>(nearby).HasRelation(target));
    EXPECT_EQ(0, ActorDestroysFor(bystander, target));
    EXPECT_TRUE(tlsEcs.actorRegistry.get<AoiListComp>(bystander).HasRelation(target))
        << "离场只访问正反索引里与它直接关联的关系,不扫全节点";
}

// 验收:A 在邻格外关注 B,先收创建和当前位置,再收 B 的移动;B 不因此收到 A 的移动。
TEST_F(AoiDeliveryTest, ExplicitFollowBeyondGridSendsCreateAndDeliversOneWay) {
    const auto watcher = Spawn(0, 0);
    const auto target = Spawn(500, 500);
    AoiSystem::Update(0);
    ASSERT_FALSE(tlsEcs.actorRegistry.any_of<AoiListComp>(watcher)) << "前置条件:相距很远,没有空间关注";
    deliveries.clear();

    ASSERT_TRUE(AoiSystem::Follow(watcher, target, SkillGrant(1)));

    EXPECT_EQ(1, CreatesFor(watcher, target));
    EXPECT_DOUBLE_EQ(500.0, CreatedX(watcher, target)) << "创建消息带当前位置";
    EXPECT_EQ(0, CreatesFor(target, watcher)) << "单向关注:目标不因此看到观察者";
    EXPECT_EQ((EntityUnorderedSet{watcher}), VisibleWatchersOf(target)) << "目标的移动与属性发给关注者";
    EXPECT_TRUE(VisibleWatchersOf(watcher).empty()) << "观察者的移动不发给目标";
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<AoiListComp>(target));

    deliveries.clear();
    ASSERT_TRUE(AoiSystem::Follow(watcher, target, SkillGrant(1)));
    EXPECT_TRUE(deliveries.empty()) << "同一来源重复登记不重复创建";
    EXPECT_EQ(1u, tlsEcs.actorRegistry.get<AoiListComp>(watcher).entries.at(target).follows.size());
}

// 验收:B 进出 A 的邻格、显式来源不变时,A 的客户端持续显示 B,不重复创建或移除。
TEST_F(AoiDeliveryTest, ExplicitFollowKeepsTargetAcrossGridEntryAndExit) {
    const auto watcher = Spawn(0, 0);
    const auto target = Spawn(500, 500);
    AoiSystem::Update(0);
    ASSERT_TRUE(AoiSystem::Follow(watcher, target, SkillGrant(1)));
    deliveries.clear();

    MoveTo(target, 1, 0);
    AoiSystem::Update(0);
    EXPECT_EQ(0, CreatesFor(watcher, target)) << "已在显示,进入邻格不重复创建";
    EXPECT_EQ(1, CreatesFor(target, watcher)) << "目标一侧的空间关注照常建立";
    EXPECT_TRUE(tlsEcs.actorRegistry.get<AoiListComp>(watcher).entries.at(target).spatial);

    MoveTo(target, 500, 500);
    AoiSystem::Update(0);
    EXPECT_EQ(0, DestroysFor(watcher, target)) << "显式来源仍在,走出邻格不移除";
    EXPECT_EQ(1, DestroysFor(target, watcher));
    EXPECT_TRUE(tlsEcs.actorRegistry.get<AoiListComp>(watcher).IsVisible(target));
    EXPECT_FALSE(tlsEcs.actorRegistry.get<AoiListComp>(watcher).entries.at(target).spatial);
    EXPECT_EQ((EntityUnorderedSet{watcher}), VisibleWatchersOf(target)) << "范围外继续收移动";
}

// 验收:队伍与技能两个来源同时关注;结束技能不影响队伍来源,最后一个来源撤销时只发一次移除。
TEST_F(AoiDeliveryTest, MultipleSourcesShareOneVisibleStateAndRemoveOnce) {
    const auto watcher = Spawn(0, 0);
    const auto target = Spawn(500, 500);
    AoiSystem::Update(0);
    deliveries.clear();
    ASSERT_TRUE(AoiSystem::Follow(watcher, target, TeamGrant(42)));
    ASSERT_TRUE(AoiSystem::Follow(watcher, target, SkillGrant(7)));
    EXPECT_EQ(1, CreatesFor(watcher, target)) << "多个来源只有一份客户端可见状态";
    deliveries.clear();

    AoiSystem::Unfollow(watcher, target, AoiFollowSource{AoiFollowKind::kSkill, 7});
    EXPECT_TRUE(deliveries.empty()) << "结束技能不影响队伍来源";
    EXPECT_EQ((EntityUnorderedSet{watcher}), VisibleWatchersOf(target));

    AoiSystem::Unfollow(watcher, target, AoiFollowSource{AoiFollowKind::kSkill, 7});
    AoiSystem::Unfollow(watcher, target, AoiFollowSource{AoiFollowKind::kTeam, 99});
    EXPECT_TRUE(deliveries.empty()) << "撤销已撤或不存在的来源是无操作";

    AoiSystem::Unfollow(watcher, target, AoiFollowSource{AoiFollowKind::kTeam, 42});
    EXPECT_EQ(1, DestroysFor(watcher, target));
    EXPECT_FALSE(tlsEcs.actorRegistry.get<AoiListComp>(watcher).HasRelation(target));
    EXPECT_TRUE(tlsEcs.actorRegistry.get<AoiWatchersComp>(target).watchers.empty()) << "两张索引同步清掉";
}

// 验收:解除最后一个显式关注时,目标仍在附近且可见就继续显示,否则立即移除。
TEST_F(AoiDeliveryTest, UnfollowKeepsNearbyTargetAndRemovesDistantOne) {
    const auto watcher = Spawn(0, 0);
    const auto nearby = Spawn(1, 0);
    const auto distant = Spawn(500, 500);
    AoiSystem::Update(0);
    ASSERT_TRUE(AoiSystem::Follow(watcher, nearby, SkillGrant(1)));
    ASSERT_TRUE(AoiSystem::Follow(watcher, distant, SkillGrant(2)));
    deliveries.clear();

    AoiSystem::Unfollow(watcher, nearby, AoiFollowSource{AoiFollowKind::kSkill, 1});
    AoiSystem::Unfollow(watcher, distant, AoiFollowSource{AoiFollowKind::kSkill, 2});

    EXPECT_EQ(0, DestroysFor(watcher, nearby));
    EXPECT_TRUE(tlsEcs.actorRegistry.get<AoiListComp>(watcher).IsVisible(nearby));
    EXPECT_EQ(1, DestroysFor(watcher, distant));
    EXPECT_FALSE(tlsEcs.actorRegistry.get<AoiListComp>(watcher).HasRelation(distant));
}

// 验收:B 隐身时普通关注暂停投递并移除一次,侦测授权按玩法给出;恢复时用最新状态重新创建。
TEST_F(AoiDeliveryTest, StealthPausesFollowersAndRecreatesWithLatestStateOnReveal) {
    const auto follower = Spawn(0, 0);
    const auto detector = Spawn(-300, 0);
    const auto nearby = Spawn(501, 500);
    const auto target = Spawn(500, 500);
    AoiSystem::Update(0);
    ASSERT_TRUE(tlsEcs.actorRegistry.get<AoiListComp>(nearby).IsVisible(target));
    ASSERT_TRUE(AoiSystem::Follow(follower, target, SkillGrant(1)));
    ASSERT_TRUE(AoiSystem::Follow(detector, target, SkillGrant(2, /*revealsStealth=*/true)));
    deliveries.clear();

    tlsEcs.actorRegistry.emplace<StealthedTagComp>(target);
    AoiSystem::RefreshTargetVisibility(target);

    EXPECT_EQ(1, DestroysFor(follower, target));
    EXPECT_EQ(1, DestroysFor(nearby, target));
    EXPECT_EQ(0, DestroysFor(detector, target)) << "侦测授权由玩法明确给出";
    EXPECT_EQ((EntityUnorderedSet{detector}), VisibleWatchersOf(target)) << "隐身期间只投递给有侦测授权的关注者";
    EXPECT_TRUE(tlsEcs.actorRegistry.get<AoiListComp>(follower).HasRelation(target)) << "业务来源保留";
    EXPECT_FALSE(tlsEcs.actorRegistry.get<AoiListComp>(nearby).HasRelation(target)) << "空间关注随可见性撤掉";

    deliveries.clear();
    MoveTo(target, 505, 500);
    tlsEcs.actorRegistry.remove<StealthedTagComp>(target);
    AoiSystem::RefreshTargetVisibility(target);

    EXPECT_EQ(1, CreatesFor(follower, target));
    EXPECT_DOUBLE_EQ(505.0, CreatedX(follower, target)) << "恢复时用最新状态重新创建";
    EXPECT_EQ(1, CreatesFor(nearby, target)) << "附近实体立即重新建立空间关注,不等跨格";
    EXPECT_EQ(0, CreatesFor(detector, target));
    EXPECT_EQ((EntityUnorderedSet{follower, detector, nearby}), VisibleWatchersOf(target));
}

// 验收:B 在范围外离场且网格组件已清,A 只收到一次移除;双方索引清干净,其他关系不受影响。
TEST_F(AoiDeliveryTest, OutOfRangeLeaveWithoutGridStateNotifiesFollowerOnce) {
    const auto watcher = Spawn(0, 0);
    const auto target = Spawn(500, 500);
    const auto other = Spawn(-500, -500);
    AoiSystem::Update(0);
    ASSERT_TRUE(AoiSystem::Follow(watcher, target, SkillGrant(1)));
    ASSERT_TRUE(AoiSystem::Follow(watcher, other, SkillGrant(2)));
    ASSERT_TRUE(AoiSystem::Follow(target, other, SkillGrant(3)));
    // 模拟先被摘出格子的销毁路径:离场清理不能依赖 Hex 或格子成员。
    for (auto& [gridId, grid] : tlsEcs.sceneRegistry.get<SceneGridListComp>(scene)) grid.entities.erase(target);
    tlsEcs.actorRegistry.remove<Hex>(target);
    deliveries.clear();

    AoiSystem::OnLeaveScene(target);

    EXPECT_EQ(1, ActorDestroysFor(watcher, target));
    EXPECT_FALSE(tlsEcs.actorRegistry.get<AoiListComp>(watcher).HasRelation(target));
    EXPECT_TRUE(tlsEcs.actorRegistry.get<AoiListComp>(watcher).IsVisible(other)) << "与离场者无关的关系不受影响";
    EXPECT_TRUE(tlsEcs.actorRegistry.get<AoiListComp>(target).entries.empty());
    EXPECT_TRUE(tlsEcs.actorRegistry.get<AoiWatchersComp>(target).watchers.empty());
    const auto& otherWatchers = tlsEcs.actorRegistry.get<AoiWatchersComp>(other).watchers;
    EXPECT_FALSE(otherWatchers.contains(target)) << "离场者的出边也从目标的反向索引里摘掉";
    EXPECT_TRUE(otherWatchers.contains(watcher));

    deliveries.clear();
    AoiSystem::OnLeaveScene(target);
    EXPECT_TRUE(deliveries.empty()) << "重复调用安全";
}

// 容量:高权重的显式关注只淘汰本观察者表里的低权重条目并通知本人;低权重的显式关注登记后暂不显示,
// 名额空出后按权重补回。
TEST_F(AoiDeliveryTest, CapacityEvictionIsPerWatcherAndHiddenFollowIsPromotedLater) {
    const auto watcher = Spawn(0, 0);
    const auto neighbor = Spawn(1, 0);
    const auto target = Spawn(500, 500);
    const auto teammate = Spawn(-500, -500);
    AoiSystem::Update(0);
    tlsEcs.actorRegistry.emplace<AoiClientCapacityComp>(watcher, AoiClientCapacityComp{kAoiListCapacityMin});
    for (uint32_t i = 1; i < kAoiListCapacityMin; ++i) {
        ASSERT_TRUE(InterestSystem::AddAoiEntity(watcher, tlsEcs.actorRegistry.create(), AoiPriority::kPinned));
    }
    ASSERT_EQ(kAoiListCapacityMin, tlsEcs.actorRegistry.get<AoiListComp>(watcher).VisibleCount());
    deliveries.clear();

    ASSERT_TRUE(AoiSystem::Follow(watcher, target, SkillGrant(1)));
    EXPECT_EQ(1, DestroysFor(watcher, neighbor)) << "被淘汰者通知到观察者本人";
    EXPECT_EQ(1, CreatesFor(watcher, target));
    EXPECT_EQ(0, DestroysFor(neighbor, watcher)) << "淘汰按观察者独立判断,不要求互相占位";
    EXPECT_TRUE(tlsEcs.actorRegistry.get<AoiListComp>(neighbor).IsVisible(watcher));

    deliveries.clear();
    ASSERT_TRUE(AoiSystem::Follow(watcher, teammate, TeamGrant(42)));
    EXPECT_EQ(0, CreatesFor(watcher, teammate)) << "权重不够淘汰任何条目:登记但暂不显示";
    EXPECT_TRUE(tlsEcs.actorRegistry.get<AoiListComp>(watcher).HasRelation(teammate));
    EXPECT_TRUE(VisibleWatchersOf(teammate).empty());

    AoiSystem::Unfollow(watcher, target, AoiFollowSource{AoiFollowKind::kSkill, 1});
    EXPECT_EQ(1, DestroysFor(watcher, target));
    EXPECT_EQ(1, CreatesFor(watcher, teammate)) << "名额空出后补回暂隐的显式关注";
    EXPECT_EQ((EntityUnorderedSet{watcher}), VisibleWatchersOf(teammate));
}

// 跨场景或无效目标不能建立显式关注,也不得留下组件。
TEST_F(AoiDeliveryTest, FollowRejectsSelfAndOtherSceneTargets) {
    const auto watcher = Spawn(0, 0);
    const auto elsewhere = Spawn(500, 500);
    tlsEcs.actorRegistry.get<SceneEntityComp>(elsewhere).sceneEntity = tlsEcs.sceneRegistry.create();

    EXPECT_FALSE(AoiSystem::Follow(watcher, watcher, SkillGrant(1)));
    EXPECT_FALSE(AoiSystem::Follow(watcher, elsewhere, SkillGrant(1)));
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<AoiListComp>(watcher));
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<AoiWatchersComp>(elsewhere));
    EXPECT_TRUE(deliveries.empty());
}

// ---------------------------------------------------------------------------
// 空间关注按距离重判(2026-11-10 冒烟回归):进视野 ≤ 视野半径、出视野 > 离开半径,
// 任一方位置变化后重新评估,不再只在跨格那一刻判距离。口径见 spatial/constants/view.h。
// 下面的坐标都取在 x = 0 的竖线上并避开格边(格子尺寸 50:y = ±43.30、±129.90…),格子关系用前置断言写明。
// 视野半径(50)等于格子尺寸,从格心出发同格内够不到视野外,所以"同格却看不见"的两人分站格心两侧。
// ---------------------------------------------------------------------------

// 冒烟复现:两人同在一格、相距 60,之后走到 5 m。修复前同格内移动不再判距离,永远互相看不见。
TEST_F(AoiDeliveryTest, ApproachWithinSameGridEntersViewWithoutCrossing) {
    const auto stationary = Spawn(0, -30);
    const auto walker = Spawn(0, 30);
    AoiSystem::Update(0);
    ASSERT_EQ(0, hex_distance(HexOf(stationary), HexOf(walker))) << "前置条件:同一格";
    ASSERT_TRUE(VisibleWatchersOf(walker).empty()) << "前置条件:相距 60,超出视野半径";
    deliveries.clear();

    MoveTo(walker, 0, -25);
    AoiSystem::Update(0);

    EXPECT_EQ(1, CreatesFor(stationary, walker)) << "静止的一方也收到走近者的创建";
    EXPECT_EQ(1, CreatesFor(walker, stationary));
    EXPECT_EQ((EntityUnorderedSet{stationary}), VisibleWatchersOf(walker));
    EXPECT_EQ((EntityUnorderedSet{walker}), VisibleWatchersOf(stationary));

    deliveries.clear();
    AoiSystem::Update(0);
    EXPECT_TRUE(deliveries.empty()) << "位置没变不重新评估,不重复发送";
}

// 冒烟复现:跨进新的一组格子时对方还在视野外,之后在格子里走近。修复前对方所在格
// 早已是邻格、不在「新进入的格子」里,不会再判,走到跟前也看不见。
TEST_F(AoiDeliveryTest, CrossIntoGridsWithDistantNeighbourThenApproachEntersView) {
    const auto stationary = Spawn(0, 0);
    const auto walker = Spawn(0, 200);
    AoiSystem::Update(0);
    ASSERT_GT(hex_distance(HexOf(stationary), HexOf(walker)), 1) << "前置条件:起点不在邻格";

    MoveTo(walker, 0, 100);
    AoiSystem::Update(0);
    ASSERT_EQ(1, hex_distance(HexOf(stationary), HexOf(walker))) << "前置条件:跨进了以对方所在格为邻格的格子";
    ASSERT_TRUE(VisibleWatchersOf(walker).empty()) << "前置条件:相距 100,超出视野半径";
    deliveries.clear();

    MoveTo(walker, 0, 60);
    AoiSystem::Update(0);
    EXPECT_TRUE(deliveries.empty()) << "相距 60 仍在视野外";

    MoveTo(walker, 0, 48);
    ASSERT_EQ(1, hex_distance(HexOf(stationary), HexOf(walker))) << "前置条件:仍在同一个邻格里,没有再跨格";
    AoiSystem::Update(0);
    EXPECT_EQ(1, CreatesFor(stationary, walker));
    EXPECT_EQ(1, CreatesFor(walker, stationary));
}

// 出视野按距离:视野半径与离开半径之间是滞后区间;同一组格子里走远到离开半径外也会移除,
// 之后回到滞后区间不重新进视野,走到视野半径(含等号)才重新进。
TEST_F(AoiDeliveryTest, DistanceHysteresisKeepsViewUntilLeaveRadiusWithinSameGrids) {
    const double viewRadius = kMaxViewRadius;
    const double leaveRadius = kMaxViewRadius * kAoiLeaveRadiusFactor;
    const double bandMiddle = (viewRadius + leaveRadius) / 2;
    const auto stationary = Spawn(0, 0);
    const auto walker = Spawn(0, 5);
    AoiSystem::Update(0);
    ASSERT_EQ((EntityUnorderedSet{stationary}), VisibleWatchersOf(walker));
    deliveries.clear();

    MoveTo(walker, 0, bandMiddle);
    AoiSystem::Update(0);
    EXPECT_TRUE(deliveries.empty()) << "滞后区间内保持显示";

    MoveTo(walker, 0, leaveRadius + 1);
    ASSERT_LE(hex_distance(HexOf(stationary), HexOf(walker)), 1) << "前置条件:仍在邻格内,移除来自距离而不是格子";
    AoiSystem::Update(0);
    EXPECT_EQ(1, DestroysFor(stationary, walker));
    EXPECT_EQ(1, DestroysFor(walker, stationary));
    EXPECT_TRUE(VisibleWatchersOf(walker).empty());
    EXPECT_TRUE(VisibleWatchersOf(stationary).empty());

    deliveries.clear();
    MoveTo(walker, 0, bandMiddle);
    AoiSystem::Update(0);
    EXPECT_TRUE(deliveries.empty()) << "滞后区间内不重新进视野";

    MoveTo(walker, 0, viewRadius);
    AoiSystem::Update(0);
    EXPECT_EQ(1, CreatesFor(stationary, walker)) << "视野半径含等号";
    EXPECT_EQ(1, CreatesFor(walker, stationary));
}

// 移动中(速度非零)累计位移达到 kAoiReevaluateDistance 才重判;停下来(速度清零)时按精确位置立即重判。
TEST_F(AoiDeliveryTest, MovingEntityIsReevaluatedPerDistanceStepAndOnStop) {
    const double start = kMaxViewRadius + 0.5;
    const auto stationary = Spawn(0, 0);
    const auto walker = Spawn(0, start);
    tlsEcs.actorRegistry.emplace<Velocity>(walker).set_y(-1);
    AoiSystem::Update(0);
    ASSERT_TRUE(VisibleWatchersOf(walker).empty()) << "前置条件:起点在视野外";
    deliveries.clear();

    // 走了 0.8 步,已进视野半径:还在移动,先攒着。
    MoveTo(walker, 0, start - 0.8 * kAoiReevaluateDistance);
    ASSERT_LE(start - 0.8 * kAoiReevaluateDistance, kMaxViewRadius);
    AoiSystem::Update(0);
    EXPECT_TRUE(deliveries.empty()) << "移动中累计位移不足一步,先不评估";

    // 累计到 1.6 步:按当前位置评估。
    MoveTo(walker, 0, start - 1.6 * kAoiReevaluateDistance);
    AoiSystem::Update(0);
    EXPECT_EQ(1, CreatesFor(stationary, walker));
    EXPECT_EQ(1, CreatesFor(walker, stationary));

    // 停步:另一人从另一侧走进视野半径后速度清零,位移不足一步也立即按精确位置评估,不会停在视野内却看不见。
    const auto stopper = Spawn(0, -start);
    auto& stopperVelocity = tlsEcs.actorRegistry.emplace<Velocity>(stopper);
    stopperVelocity.set_y(1);
    AoiSystem::Update(0);
    ASSERT_EQ(0, CreatesFor(stationary, stopper)) << "前置条件:起点在视野外";
    MoveTo(stopper, 0, -(start - 0.8 * kAoiReevaluateDistance));
    AoiSystem::Update(0);
    EXPECT_EQ(0, CreatesFor(stationary, stopper)) << "移动中累计位移不足一步,先不评估";

    stopperVelocity.Clear();
    AoiSystem::Update(0);
    EXPECT_EQ(1, CreatesFor(stationary, stopper)) << "停下来的那一刻按精确位置判一次";
    EXPECT_EQ(1, CreatesFor(stopper, stationary));
}

// 满表被拒的附近候选不记关系,观察者打上补回标记;名额空出后下一帧就补上,不用等谁走动。
TEST_F(AoiDeliveryTest, CapacityRejectedNeighbourIsAdmittedWhenSlotFreesWithoutMovement) {
    const auto observer = Spawn(0, 0);
    tlsEcs.actorRegistry.emplace<AoiClientCapacityComp>(observer, AoiClientCapacityComp{kAoiListCapacityMin});
    std::vector<entt::entity> farFollows;
    for (uint32_t i = 0; i < kAoiListCapacityMin; ++i) {
        farFollows.push_back(Spawn(500.0 + 120.0 * i, 500));
    }
    AoiSystem::Update(0);
    for (uint32_t i = 0; i < kAoiListCapacityMin; ++i) {
        ASSERT_TRUE(AoiSystem::Follow(observer, farFollows[i], SkillGrant(i + 1)));
    }
    const auto entrant = Spawn(0, 3);
    AoiSystem::Update(0);
    ASSERT_EQ(0, CreatesFor(observer, entrant)) << "前置条件:满表拒收";
    ASSERT_EQ(1, CreatesFor(entrant, observer));
    ASSERT_TRUE(tlsEcs.actorRegistry.any_of<AoiNearbyRefillComp>(observer)) << "前置条件:被拒的观察者打上补回标记";

    AoiSystem::Unfollow(observer, farFollows.front(), AoiFollowSource{AoiFollowKind::kSkill, 1});
    deliveries.clear();
    AoiSystem::Update(0);

    EXPECT_EQ(1, CreatesFor(observer, entrant)) << "名额空出后下一帧补回附近的人";
    EXPECT_EQ(0, CreatesFor(entrant, observer)) << "反向关系早已建立,不重复创建";
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<AoiNearbyRefillComp>(observer)) << "补回后标记摘掉";

    deliveries.clear();
    AoiSystem::Update(0);
    EXPECT_TRUE(deliveries.empty()) << "没有待补回的候选时不再重扫";
}

// 有补回标记但名额仍满:不重扫(标记只在有空名额时消费,开销有界)。
TEST_F(AoiDeliveryTest, RefillMarkWithoutFreeSlotDoesNotRescan) {
    const auto observer = Spawn(0, 0);
    tlsEcs.actorRegistry.emplace<AoiClientCapacityComp>(observer, AoiClientCapacityComp{kAoiListCapacityMin});
    std::vector<entt::entity> farFollows;
    for (uint32_t i = 0; i < kAoiListCapacityMin; ++i) {
        farFollows.push_back(Spawn(500.0 + 120.0 * i, 500));
    }
    AoiSystem::Update(0);
    for (uint32_t i = 0; i < kAoiListCapacityMin; ++i) {
        ASSERT_TRUE(AoiSystem::Follow(observer, farFollows[i], SkillGrant(i + 1)));
    }
    Spawn(0, 3);
    AoiSystem::Update(0);
    ASSERT_TRUE(tlsEcs.actorRegistry.any_of<AoiNearbyRefillComp>(observer));
    deliveries.clear();

    AoiSystem::Update(0);

    EXPECT_TRUE(deliveries.empty());
    EXPECT_TRUE(tlsEcs.actorRegistry.any_of<AoiNearbyRefillComp>(observer)) << "名额没空,标记留着等下次";
}

// 按距离出视野只撤空间来源:显式关注照常显示,客户端不收移除。
TEST_F(AoiDeliveryTest, DistanceLeaveKeepsExplicitFollow) {
    const auto watcher = Spawn(0, 0);
    const auto target = Spawn(0, 5);
    AoiSystem::Update(0);
    ASSERT_TRUE(AoiSystem::Follow(watcher, target, SkillGrant(1)));
    deliveries.clear();

    MoveTo(target, 0, kMaxViewRadius * kAoiLeaveRadiusFactor + 1);
    AoiSystem::Update(0);

    EXPECT_EQ(0, DestroysFor(watcher, target)) << "显式来源仍在,不移除";
    EXPECT_TRUE(tlsEcs.actorRegistry.get<AoiListComp>(watcher).IsVisible(target));
    EXPECT_FALSE(tlsEcs.actorRegistry.get<AoiListComp>(watcher).entries.at(target).spatial);
    EXPECT_EQ(1, DestroysFor(target, watcher)) << "反方向只有空间来源,按距离移除";
}

// 重判不绕过隐身:走近的隐身目标不进普通观察者的视野。
TEST_F(AoiDeliveryTest, ReevaluationDoesNotRevealStealthedTarget) {
    const auto observer = Spawn(0, 0);
    const auto hidden = Spawn(0, kMaxViewRadius + 5); // 起点在视野外:隐身者"自己看见别人"要等走近才发生
    tlsEcs.actorRegistry.emplace<StealthedTagComp>(hidden);
    AoiSystem::Update(0);
    deliveries.clear();

    MoveTo(hidden, 0, 3);
    AoiSystem::Update(0);

    EXPECT_EQ(0, CreatesFor(observer, hidden));
    EXPECT_EQ(1, CreatesFor(hidden, observer)) << "隐身者自己照常看见别人";
}

// 双方都不动:B 隐身时附近的普通观察者收到一次移除,B 照样看得见别人;隐身标签还在(叠了多个隐身效果、
// 只结束了一个)时刷新不显形;最后一个隐身效果结束,不用谁走动就按附近候选重建,发创建与当前位置。
TEST_F(AoiDeliveryTest, StealthThenRevealWithoutAnyMovementRebuildsNearbyObservers) {
    const auto observer = Spawn(0, 0);
    const auto hider = Spawn(0, 5);
    AoiSystem::Update(0);
    deliveries.clear();

    tlsEcs.actorRegistry.emplace<StealthedTagComp>(hider);
    AoiSystem::RefreshTargetVisibility(hider);
    EXPECT_EQ(1, DestroysFor(observer, hider));
    EXPECT_EQ(0, DestroysFor(hider, observer)) << "隐身只影响别人看它";
    MoveTo(hider, 0, 4);
    AoiSystem::Update(0);
    EXPECT_EQ(0, CreatesFor(observer, hider)) << "隐身期间位移重判也不会把它加回来";
    MoveTo(hider, 0, 5);
    AoiSystem::Update(0);

    deliveries.clear();
    AoiSystem::RefreshTargetVisibility(hider);
    EXPECT_TRUE(deliveries.empty()) << "标签还在就不显形";

    tlsEcs.actorRegistry.remove<StealthedTagComp>(hider);
    AoiSystem::RefreshTargetVisibility(hider);
    EXPECT_EQ(1, CreatesFor(observer, hider)) << "最后一个隐身效果结束,立即重建附近的观察者";
    EXPECT_EQ((EntityUnorderedSet{observer}), VisibleWatchersOf(hider));
}

// 视野半径变了也要重判,不用等谁走动(以后的鹰眼、致盲之类会改 ViewRadius);只影响它自己看别人。
TEST_F(AoiDeliveryTest, ViewRadiusChangeTriggersReevaluationWithoutMovement) {
    // 默认视野已等于格子尺寸、不能再放大:两人先各给一个 20 m 的小视野,相距 30 互不可见。
    const auto observer = Spawn(0, 0);
    const auto target = Spawn(0, 30);
    tlsEcs.actorRegistry.emplace<ViewRadius>(observer).set_radius(20);
    tlsEcs.actorRegistry.emplace<ViewRadius>(target).set_radius(20);
    AoiSystem::Update(0);
    ASSERT_EQ(0, CreatesFor(observer, target)) << "前置条件:30 m 超出 20 m 视野";

    tlsEcs.actorRegistry.get<ViewRadius>(observer).set_radius(40);
    AoiSystem::Update(0);
    EXPECT_EQ(1, CreatesFor(observer, target)) << "视野放大到 40 m,下一帧就看见";
    EXPECT_EQ(0, CreatesFor(target, observer)) << "对方的视野没变,关注是单向的";

    tlsEcs.actorRegistry.get<ViewRadius>(observer).set_radius(10);
    AoiSystem::Update(0);
    EXPECT_EQ(1, DestroysFor(observer, target)) << "视野缩到 10 m,30 m 超出离开半径 20 m";
}

// 同一帧里两个人先后走近同一个观察者:变化帧末合成一批,观察者只收一条列表消息,里面两个人都在。
TEST_F(AoiDeliveryTest, SameFrameChangesForOneWatcherArriveAsOneListMessage) {
    const auto observer = Spawn(0, 0);
    const auto north = Spawn(0, 60);
    const auto south = Spawn(0, -60);
    AoiSystem::Update(0);
    deliveries.clear();

    MoveTo(north, 0, 30);
    MoveTo(south, 0, -30);
    AoiSystem::Update(0);

    int observerCreateMessages = 0;
    for (const auto& sent : deliveries) {
        if (sent.receiver == observer && sent.messageId == SceneSceneClientPlayerNotifyActorListCreateMessageId) {
            ++observerCreateMessages;
        }
    }
    EXPECT_EQ(1, observerCreateMessages) << "同一帧的变化合成一条";
    EXPECT_EQ(1, CreatesFor(observer, north));
    EXPECT_EQ(1, CreatesFor(observer, south));
    EXPECT_EQ(0, CreatesFor(north, south)) << "两人相距 60 m,彼此不在视野里";
}

// ---------------------------------------------------------------------------
// 战斗关注(交手关系,CombatEngagementSystem):一次伤害或一跳治疗让双方互相显式关注,
// 离得再远也看得见;kCombatDisengageSeconds 秒不再交手就脱战撤销,死亡立即撤销。
// 权重表是静态的,兴趣随时变靠交手来源有寿命。设计见 docs/design/aoi-directed-interest.md「战斗关注」。
// ---------------------------------------------------------------------------

// 远处交手:双方各收一次创建,互相收得到移动;同一对再交手只续期,不重复创建。
TEST_F(AoiDeliveryTest, CombatEngagementMakesFarCombatantsMutuallyVisible) {
    const auto archer = Spawn(0, 0);
    const auto target = Spawn(0, 120);
    AoiSystem::Update(0);
    ASSERT_TRUE(VisibleWatchersOf(target).empty()) << "前置条件:相距 120,没有空间关注";
    deliveries.clear();

    CombatEngagementSystem::RecordDamage(archer, target);

    EXPECT_EQ(1, CreatesFor(archer, target));
    EXPECT_EQ(1, CreatesFor(target, archer)) << "被打的一方也看见远处的攻击者";
    EXPECT_EQ((EntityUnorderedSet{archer}), VisibleWatchersOf(target));
    EXPECT_EQ((EntityUnorderedSet{target}), VisibleWatchersOf(archer));

    deliveries.clear();
    CombatEngagementSystem::RecordDamage(target, archer);
    EXPECT_TRUE(deliveries.empty()) << "再交手只续期";
}

// 脱战:最后一次交手后满 kCombatDisengageSeconds 秒撤销;期间再交手重新计时。
TEST_F(AoiDeliveryTest, CombatEngagementExpiresAfterDisengageTimeAndRenewsOnInteraction) {
    const auto lhs = Spawn(0, 0);
    const auto rhs = Spawn(0, 120);
    AoiSystem::Update(0);
    CombatEngagementSystem::RecordDamage(lhs, rhs);
    deliveries.clear();

    CombatEngagementSystem::Update(kCombatDisengageSeconds - 1);
    EXPECT_TRUE(deliveries.empty()) << "还没到脱战时间";

    CombatEngagementSystem::RecordDamage(lhs, rhs);
    CombatEngagementSystem::Update(kCombatDisengageSeconds - 1);
    EXPECT_TRUE(deliveries.empty()) << "再交手重新计时";

    CombatEngagementSystem::Update(1);
    EXPECT_EQ(1, DestroysFor(lhs, rhs));
    EXPECT_EQ(1, DestroysFor(rhs, lhs));
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<CombatEngagementComp>(lhs)) << "最后一份交手关系结束时摘掉组件";
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<CombatEngagementComp>(rhs));
    EXPECT_FALSE(tlsEcs.actorRegistry.get<AoiListComp>(lhs).HasRelation(rhs));
}

// 附近交手:脱战只撤交手来源,对方仍在视野里就照常显示,不发移除。
TEST_F(AoiDeliveryTest, DisengageKeepsNearbyCombatantVisible) {
    const auto lhs = Spawn(0, 0);
    const auto rhs = Spawn(0, 5);
    AoiSystem::Update(0);
    deliveries.clear();

    CombatEngagementSystem::RecordDamage(lhs, rhs);
    EXPECT_TRUE(deliveries.empty()) << "已在显示,交手不重复创建";
    CombatEngagementSystem::Update(kCombatDisengageSeconds);

    EXPECT_TRUE(deliveries.empty());
    EXPECT_TRUE(tlsEcs.actorRegistry.get<AoiListComp>(lhs).IsVisible(rhs));
    EXPECT_TRUE(tlsEcs.actorRegistry.get<AoiListComp>(lhs).entries.at(rhs).follows.empty()) << "交手来源已撤";
}

// 死亡:死者的交手关系立即结束,远处的交手对象收到一次移除。
TEST_F(AoiDeliveryTest, DeathEndsCombatEngagementImmediately) {
    const auto killer = Spawn(0, 0);
    const auto victim = Spawn(0, 120);
    const auto healer = Spawn(0, -120);
    AoiSystem::Update(0);
    CombatEngagementSystem::RecordDamage(killer, victim);
    CombatEngagementSystem::RecordHeal(healer, victim);
    deliveries.clear();

    CombatEngagementSystem::OnDeath(victim);

    EXPECT_EQ(1, DestroysFor(killer, victim));
    EXPECT_EQ(1, DestroysFor(healer, victim));
    EXPECT_EQ(1, DestroysFor(victim, killer));
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<CombatEngagementComp>(victim));
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<CombatEngagementComp>(killer));
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<CombatEngagementComp>(healer));
}

// 战斗时先看交手的人:满表全是任务 NPC 时,交手对象挤掉一个;脱战后被挤掉的任务 NPC 自然回来。
// 权重表全程没变,变的只是交手来源的有无。
TEST_F(AoiDeliveryTest, CombatOutranksQuestNpcAndQuestNpcReturnsAfterDisengage) {
    const auto player = Spawn(0, 0);
    tlsEcs.actorRegistry.emplace<AoiClientCapacityComp>(player, AoiClientCapacityComp{kAoiListCapacityMin});
    std::vector<entt::entity> questNpcs;
    for (uint32_t i = 0; i < kAoiListCapacityMin; ++i) {
        questNpcs.push_back(Spawn(500.0 + 120.0 * i, 500));
    }
    const auto enemy = Spawn(0, -120);
    AoiSystem::Update(0);
    for (uint32_t i = 0; i < kAoiListCapacityMin; ++i) {
        ASSERT_TRUE(AoiSystem::Follow(player, questNpcs[i], QuestNpcGrant(i + 1)));
    }
    ASSERT_EQ(kAoiListCapacityMin, tlsEcs.actorRegistry.get<AoiListComp>(player).VisibleCount());
    deliveries.clear();

    CombatEngagementSystem::RecordDamage(enemy, player);

    EXPECT_EQ(1, CreatesFor(player, enemy)) << "交手对象挤进满表";
    int questNpcRemovals = 0;
    for (const auto npc : questNpcs) questNpcRemovals += DestroysFor(player, npc);
    EXPECT_EQ(1, questNpcRemovals) << "只挤掉一个任务 NPC,它转为暂隐、关系保留";
    EXPECT_EQ(kAoiListCapacityMin, tlsEcs.actorRegistry.get<AoiListComp>(player).VisibleCount());
    deliveries.clear();

    CombatEngagementSystem::Update(kCombatDisengageSeconds);

    EXPECT_EQ(1, DestroysFor(player, enemy)) << "脱战撤销交手关注";
    int questNpcReturns = 0;
    for (const auto npc : questNpcs) questNpcReturns += CreatesFor(player, npc);
    EXPECT_EQ(1, questNpcReturns) << "空出的名额补回被挤掉的任务 NPC";
    EXPECT_EQ(kAoiListCapacityMin, tlsEcs.actorRegistry.get<AoiListComp>(player).VisibleCount());
}

// 冒烟场景:打架时附近的人被交手对象挤掉;脱战后站着不动,下一帧也把附近的人补回来。
TEST_F(AoiDeliveryTest, NearbyActorEvictedDuringCombatReturnsAfterDisengageWithoutMovement) {
    const auto player = Spawn(0, 0);
    tlsEcs.actorRegistry.emplace<AoiClientCapacityComp>(player, AoiClientCapacityComp{kAoiListCapacityMin});
    std::vector<entt::entity> farFollows;
    for (uint32_t i = 1; i < kAoiListCapacityMin; ++i) {
        farFollows.push_back(Spawn(500.0 + 120.0 * i, 500));
    }
    const auto nearbyNpc = Spawn(0, 3);
    const auto enemy = Spawn(0, -120);
    AoiSystem::Update(0);
    for (uint32_t i = 0; i < farFollows.size(); ++i) {
        ASSERT_TRUE(AoiSystem::Follow(player, farFollows[i], SkillGrant(i + 1)));
    }
    ASSERT_TRUE(tlsEcs.actorRegistry.get<AoiListComp>(player).IsVisible(nearbyNpc));
    ASSERT_EQ(kAoiListCapacityMin, tlsEcs.actorRegistry.get<AoiListComp>(player).VisibleCount());
    deliveries.clear();

    CombatEngagementSystem::RecordDamage(player, enemy);
    ASSERT_EQ(1, DestroysFor(player, nearbyNpc)) << "前置条件:附近的普通候选被交手对象挤掉";
    ASSERT_TRUE(tlsEcs.actorRegistry.any_of<AoiNearbyRefillComp>(player));

    CombatEngagementSystem::Update(kCombatDisengageSeconds);
    deliveries.clear();
    AoiSystem::Update(0);

    EXPECT_EQ(1, CreatesFor(player, nearbyNpc)) << "名额空出后,不用走动也补回附近的人";
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<AoiNearbyRefillComp>(player));
}

// 离场:对方离开场景后,交手记录在下一次脱战计时里清掉,只留离场那一次移除,不重复发。
TEST_F(AoiDeliveryTest, CounterpartLeavingSceneEndsEngagementWithoutExtraMessages) {
    const auto stayer = Spawn(0, 0);
    const auto leaver = Spawn(0, 120);
    AoiSystem::Update(0);
    CombatEngagementSystem::RecordDamage(stayer, leaver);
    deliveries.clear();

    AoiSystem::OnLeaveScene(leaver);
    tlsEcs.actorRegistry.remove<SceneEntityComp, Hex>(leaver);  // 与 PlayerSceneSystem::LeaveCurrentScene 一致
    ASSERT_EQ(1, ActorDestroysFor(stayer, leaver));
    deliveries.clear();

    CombatEngagementSystem::Update(0);

    EXPECT_TRUE(deliveries.empty()) << "离场已发过移除";
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<CombatEngagementComp>(stayer));
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<CombatEngagementComp>(leaver));
}

// 自己打自己、跨场景、已销毁的实体都不算交手,也不留组件。
TEST_F(AoiDeliveryTest, InvalidCombatInteractionsAreIgnored) {
    const auto actor = Spawn(0, 0);
    const auto elsewhere = Spawn(0, 120);
    tlsEcs.actorRegistry.get<SceneEntityComp>(elsewhere).sceneEntity = tlsEcs.sceneRegistry.create();
    const auto destroyed = Spawn(0, 5);
    tlsEcs.actorRegistry.destroy(destroyed);

    CombatEngagementSystem::RecordDamage(actor, actor);
    CombatEngagementSystem::RecordDamage(actor, elsewhere);
    CombatEngagementSystem::RecordDamage(destroyed, actor);
    CombatEngagementSystem::RecordHeal(actor, actor);
    CombatEngagementSystem::RecordHeal(elsewhere, actor);

    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<CombatEngagementComp>(actor));
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<CombatEngagementComp>(elsewhere));
    EXPECT_TRUE(deliveries.empty());
}

// ---------------------------------------------------------------------------
// 仇恨名单(CombatAllyRosterComp):一起打同一个 NPC 的人互相算友方交手,离得再远也互相看得见。
// ---------------------------------------------------------------------------

// 两个人一前一后打同一个怪:第二个人出手时,两人互相关注;怪的仇恨名单按加入先后记着他们。
TEST_F(AoiDeliveryTest, FightersOfTheSameNpcBecomeCombatAllies) {
    const auto boss = SpawnNpc(0, 0);
    const auto archer = Spawn(0, 120);
    const auto warrior = Spawn(0, -120);
    AoiSystem::Update(0);
    ASSERT_TRUE(VisibleWatchersOf(archer).empty()) << "前置条件:彼此相距 240,没有空间关注";
    deliveries.clear();

    CombatEngagementSystem::RecordDamage(archer, boss);
    EXPECT_EQ(0, CreatesFor(archer, warrior)) << "还没有共同的敌人";
    CombatEngagementSystem::RecordDamage(warrior, boss);

    EXPECT_EQ(1, CreatesFor(archer, warrior)) << "一起打同一个怪,远处的友方也看得见";
    EXPECT_EQ(1, CreatesFor(warrior, archer));
    EXPECT_EQ(1, CreatesFor(warrior, boss));
    EXPECT_EQ((std::vector<entt::entity>{archer, warrior}),
              tlsEcs.actorRegistry.get<CombatAllyRosterComp>(boss).members);
}

// 治疗仇恨:给正在打怪的人加血,治疗者也进怪的仇恨名单,和打这个怪的其他人互相算友方。
TEST_F(AoiDeliveryTest, HealAggroPutsHealerOnTheNpcRosterAndAmongItsFighters) {
    const auto boss = SpawnNpc(0, 0);
    const auto tank = Spawn(0, 120);
    const auto dps = Spawn(120, 0);
    const auto healer = Spawn(0, -120);
    AoiSystem::Update(0);
    CombatEngagementSystem::RecordDamage(tank, boss);
    CombatEngagementSystem::RecordDamage(dps, boss);
    deliveries.clear();

    CombatEngagementSystem::RecordHeal(healer, tank);

    EXPECT_EQ(1, CreatesFor(healer, tank)) << "治疗关系";
    EXPECT_EQ(1, CreatesFor(healer, boss)) << "治疗者和坦克正在打的怪也算交手";
    EXPECT_EQ(1, CreatesFor(healer, dps)) << "进了怪的仇恨名单,和打这个怪的其他人互相算友方";
    EXPECT_EQ(1, CreatesFor(dps, healer));
    const auto& roster = tlsEcs.actorRegistry.get<CombatAllyRosterComp>(boss).members;
    EXPECT_NE(roster.end(), std::ranges::find(roster, healer));
}

// 玩家之间的混战不推友方:打同一个人的两个人可能彼此也是敌人。
TEST_F(AoiDeliveryTest, PlayersHittingTheSamePlayerDoNotBecomeAllies) {
    const auto victim = Spawn(0, 0);
    const auto lhs = Spawn(0, 120);
    const auto rhs = Spawn(0, -120);
    AoiSystem::Update(0);
    deliveries.clear();

    CombatEngagementSystem::RecordDamage(lhs, victim);
    CombatEngagementSystem::RecordDamage(rhs, victim);

    EXPECT_EQ(0, CreatesFor(lhs, rhs));
    EXPECT_EQ(0, CreatesFor(rhs, lhs));
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<CombatAllyRosterComp>(victim)) << "仇恨名单只挂在 NPC 上";
}

// 怪死了:它的仇恨名单清空、交手双方各收一次移除;刚一起打完的两个人按脱战时间才互相移除。
TEST_F(AoiDeliveryTest, NpcDeathClearsRosterAndAlliesExpireByDisengageTime) {
    const auto boss = SpawnNpc(0, 0);
    const auto archer = Spawn(0, 120);
    const auto warrior = Spawn(0, -120);
    AoiSystem::Update(0);
    CombatEngagementSystem::RecordDamage(archer, boss);
    CombatEngagementSystem::RecordDamage(warrior, boss);
    deliveries.clear();

    CombatEngagementSystem::OnDeath(boss);

    EXPECT_EQ(1, DestroysFor(archer, boss));
    EXPECT_EQ(1, DestroysFor(warrior, boss));
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<CombatAllyRosterComp>(boss));
    EXPECT_EQ(0, DestroysFor(archer, warrior)) << "友方交手不随怪的死亡立即撤销";

    CombatEngagementSystem::Update(kCombatDisengageSeconds);
    EXPECT_EQ(1, DestroysFor(archer, warrior));
    EXPECT_EQ(1, DestroysFor(warrior, archer));
}

// 仇恨名单有上限:满了以后来的人照样看得见怪,但不和名单里的人互相关注;有人离开后,它下一次出手时补进来。
TEST_F(AoiDeliveryTest, RosterCapStopsAllyFanOutUntilASlotFrees) {
    const auto boss = SpawnNpc(0, 0);
    std::vector<entt::entity> fighters;
    for (std::size_t i = 0; i <= kMaxCombatAllyRoster; ++i) {
        fighters.push_back(Spawn(300.0 + 120.0 * static_cast<double>(i), 300)); // 间隔大于离开半径:彼此没有空间关注
    }
    AoiSystem::Update(0);
    for (const auto fighter : fighters) {
        CombatEngagementSystem::RecordDamage(fighter, boss);
    }
    const auto late = fighters.back();
    const auto& roster = tlsEcs.actorRegistry.get<CombatAllyRosterComp>(boss).members;
    ASSERT_EQ(kMaxCombatAllyRoster, roster.size());
    ASSERT_EQ(roster.end(), std::ranges::find(roster, late)) << "前置条件:名单满了,最后一个没进去";
    EXPECT_EQ(0, CreatesFor(late, fighters.front())) << "名单外的人不和名单里的人互相关注";
    EXPECT_EQ(1, CreatesFor(late, boss)) << "但照样看得见自己打的怪";

    CombatEngagementSystem::OnDeath(fighters.front());
    deliveries.clear();
    CombatEngagementSystem::RecordDamage(late, boss);

    const auto& refilled = tlsEcs.actorRegistry.get<CombatAllyRosterComp>(boss).members;
    EXPECT_NE(refilled.end(), std::ranges::find(refilled, late)) << "空出位置后,下一次出手补进名单";
    EXPECT_EQ(1, CreatesFor(late, fighters[1]));
    EXPECT_EQ(1, CreatesFor(fighters[1], late));
}

// ---------------------------------------------------------------------------
// 服务器压力(AoiLoadMonitor + AoiSystem::ApplyServerPressure):逻辑线程忙不过来就调小关注容量,
// 超出的按权重从低到高、同权重先远后近裁掉,压力回落后补回。
// ---------------------------------------------------------------------------

// 按给定的忙碌程度连续报模拟步。两路分开给:模拟步耗时占步长的比例、逻辑线程 CPU 时间占墙钟时间的比例。
struct AoiLoadFeed {
    static constexpr double kStep = 0.05;
    static constexpr int kStepsPerSecond = 20;
    AoiLoadMonitor monitor;
    double threadCpuSeconds = 0;
    double wallSeconds = 0;

    // 返回做了几次决定。
    int Run(int steps, double stepUtilization, double threadUtilization) {
        int decisions = 0;
        for (int i = 0; i < steps; ++i) {
            threadCpuSeconds += threadUtilization * kStep;
            wallSeconds += kStep;
            decisions += monitor.Observe({.stepSeconds = stepUtilization * kStep,
                                          .fixedDeltaSeconds = kStep,
                                          .threadCpuSeconds = threadCpuSeconds,
                                          .wallSeconds = wallSeconds})
                             ? 1
                             : 0;
        }
        return decisions;
    }
};

// 持续满负荷时压力升到顶;负载回落后每 5 秒松一档,不会一下子全放开。
TEST(AoiLoadMonitorTest, PressureRisesUnderSustainedOverloadAndReleasesStepByStep) {
    AoiLoadFeed feed;
    feed.Run(10 * AoiLoadFeed::kStepsPerSecond, 0.2, 0.2);
    EXPECT_DOUBLE_EQ(0.0, feed.monitor.PressureFactor()) << "利用率 20% 不受压";

    feed.Run(50 * AoiLoadFeed::kStepsPerSecond, 1.0, 1.0);
    EXPECT_DOUBLE_EQ(1.0, feed.monitor.PressureFactor()) << "满负荷持续一段时间,压力到顶";

    feed.Run(1 * AoiLoadFeed::kStepsPerSecond, 0.2, 0.2);
    EXPECT_DOUBLE_EQ(0.9, feed.monitor.PressureFactor()) << "离上次换档早就过了 5 秒,第一次决定就松一档";
    feed.Run(4 * AoiLoadFeed::kStepsPerSecond, 0.2, 0.2);
    EXPECT_DOUBLE_EQ(0.9, feed.monitor.PressureFactor()) << "不满 5 秒不再松";
    feed.Run(1 * AoiLoadFeed::kStepsPerSecond, 0.2, 0.2);
    EXPECT_DOUBLE_EQ(0.8, feed.monitor.PressureFactor());

    feed.Run(40 * AoiLoadFeed::kStepsPerSecond, 0.2, 0.2);
    EXPECT_DOUBLE_EQ(0.0, feed.monitor.PressureFactor()) << "每 5 秒一档,最后回到 0";
}

// 每秒只决定一次;档位边界附近的小幅波动不换档,偏离够一档才换。
TEST(AoiLoadMonitorTest, DecidesOncePerIntervalAndHoldsLevelWithinHysteresis) {
    AoiLoadFeed feed;
    EXPECT_EQ(5, feed.Run(100, 0.1, 0.1)) << "20 FPS 下 100 步 = 5 秒,每秒决定一次";

    const auto settle = [&feed](double utilization) { feed.Run(2000, utilization, utilization); };
    settle(0.7);
    EXPECT_DOUBLE_EQ(0.5, feed.monitor.PressureFactor()) << "利用率 0.7 对应第 5 档";
    settle(0.72);
    EXPECT_DOUBLE_EQ(0.5, feed.monitor.PressureFactor()) << "只偏离半档,不换";
    settle(0.74);
    EXPECT_DOUBLE_EQ(0.6, feed.monitor.PressureFactor()) << "偏离一档,换到第 6 档";
}

// 移动广播在收到移动 RPC 时当场扇出,不在模拟步里:步耗时很低、线程却满了,照样要加压。
TEST(AoiLoadMonitorTest, RequestHandlingOutsideTheStepRaisesPressure) {
    AoiLoadFeed feed;
    feed.Run(5 * AoiLoadFeed::kStepsPerSecond, 0.1, 1.0);
    EXPECT_DOUBLE_EQ(1.0, feed.monitor.PressureFactor());
}

// 反过来,线程抢不到 CPU(容器限额、邻居抢占)时 CPU 时间上不去,模拟步却跑不完一个步长:靠步耗时加压。
TEST(AoiLoadMonitorTest, ThrottledThreadRaisesPressureThroughStepTime) {
    AoiLoadFeed feed;
    feed.Run(10 * AoiLoadFeed::kStepsPerSecond, 1.0, 0.3);
    EXPECT_DOUBLE_EQ(1.0, feed.monitor.PressureFactor());
}

// 处理请求忙了 450 毫秒,再一口气补 5 个很短的模拟步:按时间算线程几乎没歇过。
// 若按每步的比例平均,一个忙的间隔会被四个很短的间隔冲淡。
TEST(AoiLoadMonitorTest, StallFollowedByCatchUpStepsIsWeightedByTime) {
    AoiLoadFeed feed;
    constexpr double kCatchUpStepSeconds = 0.005;
    for (int stall = 0; stall < 80; ++stall) {
        feed.threadCpuSeconds += 0.45;
        feed.wallSeconds += 0.45;
        for (int i = 0; i < 5; ++i) {
            // 补的步在墙钟上只占 5 毫秒,线程全程在跑。
            feed.threadCpuSeconds += kCatchUpStepSeconds;
            feed.wallSeconds += kCatchUpStepSeconds;
            feed.monitor.Observe({.stepSeconds = kCatchUpStepSeconds,
                                  .fixedDeltaSeconds = AoiLoadFeed::kStep,
                                  .threadCpuSeconds = feed.threadCpuSeconds,
                                  .wallSeconds = feed.wallSeconds});
        }
        feed.wallSeconds += 0.025;
    }
    EXPECT_DOUBLE_EQ(1.0, feed.monitor.PressureFactor());
}

// 读不到线程 CPU 时间(NaN)时只看步耗时,不会卡在某个档位上。
TEST(AoiLoadMonitorTest, MissingThreadClockFallsBackToStepTime) {
    AoiLoadFeed feed;
    feed.threadCpuSeconds = std::numeric_limits<double>::quiet_NaN();
    feed.Run(10 * AoiLoadFeed::kStepsPerSecond, 1.0, 0.0);
    EXPECT_DOUBLE_EQ(1.0, feed.monitor.PressureFactor());
    feed.Run(50 * AoiLoadFeed::kStepsPerSecond, 0.2, 0.0);
    EXPECT_DOUBLE_EQ(0.0, feed.monitor.PressureFactor());
}

// 名额一收负载就跟着降,这是个闭环。全放开就会超载的场景里,松压要慢慢试探,不能在「收到底」和「全放开」之间来回跳:
// 每跳一次,每个观察者就有几十个人消失又出现。
TEST(AoiLoadMonitorTest, CapacityFeedbackDoesNotSwingBetweenTheLimits) {
    AoiLoadFeed feed;
    constexpr double kIdleUtilization = 0.2;
    constexpr double kUtilizationAtDefaultCapacity = 1.2;  // 全放开时超载
    double level = 0;
    int changes = 0;
    std::size_t highestCapacity = 0;
    for (int second = 0; second < 300; ++second) {
        const ScenePressureComp pressure{static_cast<float>(feed.monitor.PressureFactor())};
        const auto capacity = std::min(kAoiListCapacityDefault, pressure.GetServerCapacity());
        const double utilization =
            kIdleUtilization + (kUtilizationAtDefaultCapacity - kIdleUtilization) * static_cast<double>(capacity) /
                                   static_cast<double>(kAoiListCapacityDefault);
        // 一半在模拟步里,一半在处理请求;线程最多用满一个核。
        feed.Run(AoiLoadFeed::kStepsPerSecond, utilization / 2, std::min(1.0, utilization));
        if (second >= 60) {
            highestCapacity = std::max(highestCapacity, capacity);
            changes += feed.monitor.PressureFactor() != level ? 1 : 0;
        }
        level = feed.monitor.PressureFactor();
    }
    EXPECT_LT(highestCapacity, kAoiListCapacityDefault) << "稳定后不再冲回会超载的默认名额";
    EXPECT_LE(changes, 4 * 20) << "稳定后每分钟换档不超过 20 次";
}

// 真实时钟:线程在干活,读数就往前走。
TEST(AoiLoadMonitorTest, ThreadCpuSecondsAdvancesWhileTheThreadWorks) {
    const double before = ThreadCpuSeconds();
    ASSERT_TRUE(std::isfinite(before));
    const auto deadline = std::chrono::steady_clock::now() + std::chrono::seconds(10);
    while (ThreadCpuSeconds() <= before && std::chrono::steady_clock::now() < deadline) {
    }
    EXPECT_GT(ThreadCpuSeconds(), before);
}

// 压力把容量降到下限:权重高的留下,同权重离得近的留下,其余裁掉并通知观察者;压力回落后下一帧补回。
TEST_F(AoiDeliveryTest, ServerPressureTrimsLowestWeightFarthestFirstAndRestoresWhenItDrops) {
    tlsEcs.sceneRegistry.emplace<SceneInfoComp>(scene);
    const auto observer = Spawn(0, 0);
    std::vector<entt::entity> nearby;
    for (int i = 0; i < 25; ++i) {
        nearby.push_back(Spawn(0, 1.0 + 0.3 * i));
    }
    const auto questNpc = Spawn(0, -120);
    AoiSystem::Update(0);
    ASSERT_TRUE(AoiSystem::Follow(observer, questNpc, QuestNpcGrant(1)));
    const auto& list = tlsEcs.actorRegistry.get<AoiListComp>(observer);
    ASSERT_EQ(26u, list.VisibleCount()) << "前置条件:25 个附近的人加一个任务 NPC";
    deliveries.clear();

    AoiSystem::ApplyServerPressure(1.0);

    EXPECT_EQ(kAoiListCapacityMin, list.VisibleCount()) << "满压力时容量降到下限";
    EXPECT_TRUE(list.IsVisible(questNpc)) << "权重高的留下";
    for (int i = 0; i < 19; ++i) {
        EXPECT_TRUE(list.IsVisible(nearby[i])) << "同权重离得近的留下,i=" << i;
    }
    for (int i = 19; i < 25; ++i) {
        EXPECT_FALSE(list.HasRelation(nearby[i])) << "离得最远的先裁,i=" << i;
        EXPECT_EQ(1, DestroysFor(observer, nearby[i]));
    }
    EXPECT_TRUE(tlsEcs.actorRegistry.any_of<AoiNearbyRefillComp>(observer)) << "被裁的附近的人等容量回升时补回";
    EXPECT_FLOAT_EQ(1.0f, tlsEcs.sceneRegistry.get<ScenePressureComp>(scene).pressureFactor);
    deliveries.clear();

    AoiSystem::ApplyServerPressure(0.0);
    AoiSystem::Update(0);

    for (int i = 19; i < 25; ++i) {
        EXPECT_EQ(1, CreatesFor(observer, nearby[i])) << "压力回落后补回,i=" << i;
    }
    EXPECT_EQ(26u, list.VisibleCount());
}

// 压力每次都写进本线程的全部场景:之后新建的场景下一次就拿到当前压力;值没变的场景不再校正。
TEST_F(AoiDeliveryTest, ServerPressureReachesScenesCreatedLater) {
    tlsEcs.sceneRegistry.emplace<SceneInfoComp>(scene);
    AoiSystem::ApplyServerPressure(0.5);
    const auto later = tlsEcs.sceneRegistry.create();
    tlsEcs.sceneRegistry.emplace<SceneInfoComp>(later);
    EXPECT_FALSE(tlsEcs.sceneRegistry.any_of<ScenePressureComp>(later));

    AoiSystem::ApplyServerPressure(0.5);

    EXPECT_FLOAT_EQ(0.5f, tlsEcs.sceneRegistry.get<ScenePressureComp>(later).pressureFactor);
    EXPECT_FLOAT_EQ(0.5f, tlsEcs.sceneRegistry.get<ScenePressureComp>(scene).pressureFactor);
}





TEST_F(AoiDeliveryTest, BaseAttributeSyncCarriesPlayerGuidAndClearsMask) {
    const auto actor = Spawn(17, 23);
    const auto receiver = Spawn(1000, 1000);
    const auto* playerGuid = tlsEcs.actorRegistry.try_get<PlayerGuidComp>(actor);
    ASSERT_NE(nullptr, playerGuid);
    const Guid expectedPlayerId = playerGuid->value;
    SetActorBaseAttributesS2CAttrDirtyBit(actor, ActorBaseAttributesS2C::kEntityIdFieldNumber);
    SetActorBaseAttributesS2CAttrDirtyBit(actor, ActorBaseAttributesS2C::kTransformFieldNumber);
    ActorBaseAttributesS2CSyncAttributes(actor, ScenePlayerSyncSyncBaseAttributeMessageId, EntityUnorderedSet{receiver});
    ASSERT_EQ(1u, deliveries.size());
    EXPECT_EQ(receiver, deliveries[0].receiver);
    EXPECT_EQ(ScenePlayerSyncSyncBaseAttributeMessageId, deliveries[0].messageId);
    ActorBaseAttributesS2C message;
    ASSERT_TRUE(message.ParseFromString(deliveries[0].body));
    EXPECT_EQ(expectedPlayerId, message.entity_id());
    EXPECT_EQ(17, message.transform().location().x());
    EXPECT_EQ(23, message.transform().location().y());
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<ActorBaseAttributesS2CDirtyMaskComp>(actor));
}

TEST_F(AoiDeliveryTest, BaseAttributeSyncCarriesPlayerGuidWhenOnlyTransformIsDirty) {
    const auto actor = Spawn(17, 23);
    const auto receiver = Spawn(1000, 1000);
    const auto* playerGuid = tlsEcs.actorRegistry.try_get<PlayerGuidComp>(actor);
    ASSERT_NE(nullptr, playerGuid);
    const Guid expectedPlayerId = playerGuid->value;
    SetActorBaseAttributesS2CAttrDirtyBit(actor, ActorBaseAttributesS2C::kTransformFieldNumber);

    ActorBaseAttributesS2CSyncAttributes(actor, ScenePlayerSyncSyncBaseAttributeMessageId, EntityUnorderedSet{receiver});

    ASSERT_EQ(1u, deliveries.size());
    EXPECT_EQ(receiver, deliveries[0].receiver);
    EXPECT_EQ(ScenePlayerSyncSyncBaseAttributeMessageId, deliveries[0].messageId);
    ActorBaseAttributesS2C message;
    ASSERT_TRUE(message.ParseFromString(deliveries[0].body));
    EXPECT_EQ(expectedPlayerId, message.entity_id());
    EXPECT_TRUE(message.has_transform());
    EXPECT_EQ(17, message.transform().location().x());
    EXPECT_EQ(23, message.transform().location().y());
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<ActorBaseAttributesS2CDirtyMaskComp>(actor));
}

TEST_F(AoiDeliveryTest, AttributeSyncKeepsDirtyStateWithoutRecipientsThenConsumesMissingFields) {
    const auto actor = tlsEcs.actorRegistry.create();
    const auto receiver = Spawn();
    SetActorBaseAttributesS2CAttrDirtyBit(actor, ActorBaseAttributesS2C::kEntityIdFieldNumber);
    ActorBaseAttributesS2CSyncAttributes(actor, ScenePlayerSyncSyncBaseAttributeMessageId, EntityVector{});
    EXPECT_TRUE(tlsEcs.actorRegistry.any_of<ActorBaseAttributesS2CDirtyMaskComp>(actor));
    ActorBaseAttributesS2CSyncAttributes(actor, ScenePlayerSyncSyncBaseAttributeMessageId, EntityVector{receiver});
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<ActorBaseAttributesS2CDirtyMaskComp>(actor));
    EXPECT_TRUE(deliveries.empty()) << "缺少本轮标脏字段时不发空包,仍须消费脏标记";
}

TEST_F(AoiDeliveryTest, AttributeSyncConsumesAnEmptyDirtyMarker) {
    const auto actor = Spawn();
    const auto receiver = Spawn();
    tlsEcs.actorRegistry.emplace<ActorBaseAttributesS2CDirtyMaskComp>(actor);
    ActorBaseAttributesS2CSyncAttributes(actor, ScenePlayerSyncSyncBaseAttributeMessageId, EntityVector{receiver});
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<ActorBaseAttributesS2CDirtyMaskComp>(actor));
    EXPECT_TRUE(deliveries.empty());
}

TEST_F(AoiDeliveryTest, DirtyBitOnDestroyedEntityCreatesNothing) {
    const auto actor = tlsEcs.actorRegistry.create();
    tlsEcs.actorRegistry.destroy(actor);
    SetActorBaseAttributesS2CAttrDirtyBit(actor, ActorBaseAttributesS2C::kEntityIdFieldNumber);
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<ActorBaseAttributesS2CDirtyMaskComp>(actor));
    const auto liveActor = tlsEcs.actorRegistry.create();
    SetActorBaseAttributesS2CAttrDirtyBit(liveActor, std::numeric_limits<std::size_t>::max());
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<ActorBaseAttributesS2CDirtyMaskComp>(liveActor));
}

TEST_F(AoiDeliveryTest, ActorLogKeepsPlayerIdentityAndFullEntitySeparate) {
    const auto actor = Spawn();
    auto* guid = tlsEcs.actorRegistry.try_get<PlayerGuidComp>(actor);
    ASSERT_NE(nullptr, guid);
    guid->value = (uint64_t{1} << 63) + 123;
    const Guid playerId = guid->value;
    muduo::LogStream live;
    live << ActorLog(actor);
    EXPECT_EQ("player_id=" + std::to_string(playerId) + " entity=" + std::to_string(entt::to_integral(actor)),
              live.buffer().toString());
    tlsEcs.actorRegistry.destroy(actor);
    muduo::LogStream destroyed;
    destroyed << ActorLog(actor);
    EXPECT_EQ("player_id=0 entity=" + std::to_string(entt::to_integral(actor)), destroyed.buffer().toString());
}

// 朝向口径(spatial/system/facing.h,与客户端 WorldCoordinateConverter 同一份契约):
// Rotation.z 是偏航角,单位度,朝向 = (cos z, sin z);x、y 恒 0。
TEST(FacingTest, YawIsTheGroundAzimuthInDegrees) {
    EXPECT_NEAR(0.0, facing::YawDegreesToward(2.0, 0.0).value(), 1e-9) << "+x(前)";
    EXPECT_NEAR(90.0, facing::YawDegreesToward(0.0, 3.0).value(), 1e-9) << "+y(右):90 度,不是弧度 π/2";
    EXPECT_NEAR(180.0, std::abs(facing::YawDegreesToward(-1.0, 0.0).value()), 1e-9);
    EXPECT_NEAR(-90.0, facing::YawDegreesToward(0.0, -0.5).value(), 1e-9);
    EXPECT_NEAR(45.0, facing::YawDegreesToward(1.0, 1.0).value(), 1e-9);
    EXPECT_FALSE(facing::YawDegreesToward(0.0, 0.0).has_value()) << "原地没有方向";
    EXPECT_FALSE(facing::YawDegreesToward(1e-7, -1e-7).has_value());

    Rotation rotation;
    rotation.set_x(0.3);
    rotation.set_y(-0.2);
    facing::SetYaw(rotation, 30.0);
    EXPECT_EQ(0.0, rotation.x()) << "不翻滚";
    EXPECT_EQ(0.0, rotation.y()) << "不俯仰";
    EXPECT_EQ(30.0, rotation.z());
}

// 技能面向目标:只转偏航(度),目标在高处也不俯仰;Transform 标脏,由属性同步发给正在显示他的观察者。
TEST_F(AoiDeliveryTest, LookAtPositionTurnsTheYawInDegreesAndMarksTheTransformDirty) {
    const auto caster = Spawn(10, 10);
    tlsEcs.actorRegistry.remove<ActorBaseAttributesS2CDirtyMaskComp>(caster);
    Vector3 target;
    target.set_x(10);
    target.set_y(20);
    target.set_z(5);

    ViewSystem::LookAtPosition(caster, target);

    const auto& rotation = tlsEcs.actorRegistry.get<Transform>(caster).rotation();
    EXPECT_NEAR(90.0, rotation.z(), 1e-9);
    EXPECT_EQ(0.0, rotation.x());
    EXPECT_EQ(0.0, rotation.y());
    const auto* dirty = tlsEcs.actorRegistry.try_get<ActorBaseAttributesS2CDirtyMaskComp>(caster);
    ASSERT_NE(nullptr, dirty);
    EXPECT_TRUE(dirty->dirtyMask.test(ActorBaseAttributesS2C::kTransformFieldNumber));
}

TEST_F(AoiDeliveryTest, LookAtPositionStraightAboveKeepsTheFacing) {
    const auto caster = Spawn(10, 10);
    tlsEcs.actorRegistry.get<Transform>(caster).mutable_rotation()->set_z(135.0);
    tlsEcs.actorRegistry.remove<ActorBaseAttributesS2CDirtyMaskComp>(caster);
    Vector3 overhead;
    overhead.set_x(10);
    overhead.set_y(10);
    overhead.set_z(8);

    ViewSystem::LookAtPosition(caster, overhead);

    EXPECT_EQ(135.0, tlsEcs.actorRegistry.get<Transform>(caster).rotation().z()) << "没有水平方向:保留原朝向";
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<ActorBaseAttributesS2CDirtyMaskComp>(caster)) << "没改就不标脏";
}

// 创建消息的 Transform 口径(21 / 47 同一份,与 Java 版一致):位置恒带、朝向写过才带、缩放不发。
// 站着不动的人不会再发任何带朝向的消息,后进视野的人只能从创建消息知道他朝哪边站。
TEST_F(AoiDeliveryTest, CreateCarriesTheStandingActorsFacingToANewObserver) {
    const auto standing = Spawn(2, 1);
    auto& standingTransform = tlsEcs.actorRegistry.get<Transform>(standing);
    facing::SetYaw(*standingTransform.mutable_rotation(), 135.0);
    standingTransform.mutable_scale()->set_x(2.0);
    AoiSystem::Update(0);
    deliveries.clear();

    const auto newcomer = Spawn(2, 4);
    AoiSystem::Update(0);

    const auto created = CreatedTransform(newcomer, standing);
    ASSERT_TRUE(created.has_value()) << "后来者收到站着的人的创建";
    EXPECT_EQ(2.0, created->location().x());
    EXPECT_EQ(1.0, created->location().y());
    ASSERT_TRUE(created->has_rotation()) << "站着不动也带朝向,不用等他下一次移动";
    EXPECT_EQ(135.0, created->rotation().z());
    EXPECT_EQ(0.0, created->rotation().x());
    EXPECT_EQ(0.0, created->rotation().y());
    EXPECT_FALSE(created->has_scale()) << "缩放不发";
}

// 朝向没写过(Transform 里没有 rotation)就不带:创建消息不凭空造一个全零朝向。
TEST_F(AoiDeliveryTest, CreateOmitsFacingThatWasNeverWritten) {
    const auto standing = Spawn(2, 1);
    ASSERT_FALSE(tlsEcs.actorRegistry.get<Transform>(standing).has_rotation()) << "前置条件:没写过朝向";
    AoiSystem::Update(0);
    deliveries.clear();

    const auto newcomer = Spawn(2, 4);
    AoiSystem::Update(0);

    const auto created = CreatedTransform(newcomer, standing);
    ASSERT_TRUE(created.has_value());
    EXPECT_TRUE(created->has_location());
    EXPECT_FALSE(created->has_rotation());
}

// ---------------------------------------------------------------------------
// 进视野补发移动(2026-11-12):创建之后,新看见的目标正在走就补它此刻的移动状态。
// 移动广播只发给当时已经在看的人,后来的观察者靠这一条才立刻看到它在走,不用等它的下一次广播。
// 一个目标发 ActorMoveS2C(133),几个目标合成一条 ActorMoveListS2C(135)。
// ---------------------------------------------------------------------------

TEST_F(AoiDeliveryTest, NewObserverGetsAWalkingActorsMoveRightAfterItsCreate) {
    const auto observer = Spawn(0, 0);
    GiveClient(observer);
    const auto clientless = Spawn(1, 0); // 没有客户端的观察者(NPC 之类):照常建关系,不发移动
    const auto walker = Spawn(0, kMaxViewRadius + 4);
    GiveClient(walker);
    Walk(walker, 0, -2);
    AoiSystem::Update(0);
    ASSERT_TRUE(VisibleWatchersOf(walker).empty()) << "前置条件:起点在视野外";
    deliveries.clear();
    broadcasts.clear();

    MoveTo(walker, 0, 5);
    AoiSystem::Update(0);

    EXPECT_EQ((std::vector<uint32_t>{SceneSceneClientPlayerNotifyActorListCreateMessageId,
                                     SceneMovementClientPlayerNotifyActorMoveMessageId}),
              MessageIdsFor(observer))
        << "先创建、后移动:客户端丢弃未知实体的移动";
    const auto moves = MovesFor(observer, walker);
    ASSERT_EQ(1u, moves.size());
    EXPECT_EQ(5.0, moves[0].transform().location().y()) << "此刻的权威位置";
    EXPECT_EQ(-2.0, moves[0].velocity().y());
    EXPECT_EQ(actor_motion::kMoveStateWalking, moves[0].move_state());
    EXPECT_NE(0u, moves[0].server_time_ms());

    EXPECT_EQ(1, CreatesFor(clientless, walker));
    EXPECT_TRUE(MovesFor(clientless, walker).empty()) << "没有客户端的观察者不发移动";

    EXPECT_EQ((std::vector<uint32_t>{SceneSceneClientPlayerNotifyActorListCreateMessageId}), MessageIdsFor(walker))
        << "他看见的两个人都站着:只有创建,不补移动";
}

TEST_F(AoiDeliveryTest, NewObserverGetsOneListForSeveralWalkingActors) {
    const auto walkerA = Spawn(0, 0);
    Walk(walkerA, 1, 0);
    const auto walkerB = Spawn(1, 0);
    Walk(walkerB, 0, 1);
    const auto standing = Spawn(2, 0);
    AoiSystem::Update(0);
    deliveries.clear();
    broadcasts.clear();

    const auto newcomer = Spawn(0, 3);
    GiveClient(newcomer);
    AoiSystem::Update(0);

    EXPECT_EQ((std::vector<uint32_t>{SceneSceneClientPlayerNotifyActorListCreateMessageId,
                                     SceneMovementClientPlayerNotifyActorMoveListMessageId}),
              MessageIdsFor(newcomer))
        << "三个创建合成一条列表,两个在走的合成一条移动列表";
    const auto movesOfA = MovesFor(newcomer, walkerA);
    ASSERT_EQ(1u, movesOfA.size());
    EXPECT_EQ(1.0, movesOfA[0].velocity().x());
    const auto movesOfB = MovesFor(newcomer, walkerB);
    ASSERT_EQ(1u, movesOfB.size());
    EXPECT_EQ(1.0, movesOfB[0].velocity().y());
    EXPECT_TRUE(MovesFor(newcomer, standing).empty()) << "站着的目标不补:创建消息已带位置和朝向";
}

// 停着的人速度可能只是残留(服务器停止积分时不清速度,等客户端的 MoveStop):
// 不能当成在走发给新观察者,否则对方会从当前位置凭空外推出一段。
TEST_F(AoiDeliveryTest, ResidualVelocityOfAHeldActorIsNotSentToANewObserver) {
    const auto afk = Spawn(0, 0);
    Walk(afk, 1, 0);
    tlsEcs.actorRegistry.emplace<AfkComp>(afk);
    const auto frozen = Spawn(1, 0);
    Walk(frozen, 1, 0);
    tlsEcs.actorRegistry.emplace<PlayerFrozenComp>(frozen);
    const auto fighting = Spawn(2, 0);
    Walk(fighting, 1, 0);
    tlsEcs.actorRegistry.emplace<InBattleComp>(fighting);
    AoiSystem::Update(0);
    deliveries.clear();
    broadcasts.clear();

    const auto newcomer = Spawn(0, 3);
    GiveClient(newcomer);
    AoiSystem::Update(0);

    EXPECT_EQ(1, CreatesFor(newcomer, afk));
    EXPECT_EQ(1, CreatesFor(newcomer, frozen));
    EXPECT_EQ(1, CreatesFor(newcomer, fighting));
    EXPECT_EQ((std::vector<uint32_t>{SceneSceneClientPlayerNotifyActorListCreateMessageId}), MessageIdsFor(newcomer))
        << "挂机、冻结、战斗在途:只有创建";
}

// 组队随从的位置由 TeamFollowSystem 每 tick 写:他在走,带着挂机标记(离线托管)也一样。
TEST_F(AoiDeliveryTest, ServerDrivenFollowerCountsAsWalkingEvenWithTheAfkMark) {
    const auto follower = Spawn(0, 0);
    Walk(follower, 1.5, 0);
    tlsEcs.actorRegistry.emplace<TeamFollowerComp>(follower);
    tlsEcs.actorRegistry.emplace<AfkComp>(follower);
    AoiSystem::Update(0);
    deliveries.clear();
    broadcasts.clear();

    const auto newcomer = Spawn(0, 3);
    GiveClient(newcomer);
    AoiSystem::Update(0);

    const auto moves = MovesFor(newcomer, follower);
    ASSERT_EQ(1u, moves.size());
    EXPECT_EQ(1.5, moves[0].velocity().x());
    EXPECT_EQ(actor_motion::kMoveStateWalking, moves[0].move_state());
}

// 移动消息的内容口径(spatial/system/actor_motion.h):移动广播与进视野补发发的是同一份。
TEST(ActorMotionTest, FillWritesTheWholeTransformVelocityTimeAndState) {
    Transform transform;
    transform.mutable_location()->set_x(3);
    facing::SetYaw(*transform.mutable_rotation(), 90.0);
    Velocity walking;
    walking.set_y(2);

    ActorMoveS2C move;
    actor_motion::FillActorMove(77, transform, &walking, 123456, move);
    EXPECT_EQ(77u, move.entity());
    EXPECT_EQ(3.0, move.transform().location().x());
    EXPECT_EQ(90.0, move.transform().rotation().z());
    EXPECT_EQ(2.0, move.velocity().y());
    EXPECT_EQ(123456u, move.server_time_ms());
    EXPECT_EQ(actor_motion::kMoveStateWalking, move.move_state());

    // 复用同一个消息对象:先清空再写,不带上一次的速度。
    actor_motion::FillActorMove(78, transform, nullptr, 123457, move);
    EXPECT_EQ(78u, move.entity());
    EXPECT_FALSE(move.has_velocity()) << "没有 Velocity 组件:不带速度";
    EXPECT_EQ(actor_motion::kMoveStateStopped, move.move_state());

    Velocity stopped;
    actor_motion::FillActorMove(79, transform, &stopped, 123458, move);
    EXPECT_TRUE(move.has_velocity()) << "有组件就带,零速就是停下的通知";
    EXPECT_EQ(actor_motion::kMoveStateStopped, move.move_state());
}

// ---------------------------------------------------------------------------
// 观察者换了客户端(2026-11-12,AoiSystem::ResendVisibleTargets):断线保留内重连、顶号、gate 排空迁移之后,
// 角色还在场景里,新客户端里一个 actor 都没有。只把它当前显示中的目标重发给它;别的观察者什么都收不到,
// 所以邻居看不到它先消失再出现。调用方是 PlayerSceneSystem::HandleEnterScene 的「已在目标场景、换了客户端」。
// ---------------------------------------------------------------------------

TEST_F(AoiDeliveryTest, ResendVisibleTargetsReplaysTheWatchersViewAndTouchesNobodyElse) {
    const auto watcher = Spawn(0, 0);
    const auto nearby = Spawn(1, 0);
    const auto followed = Spawn(500, 500);   // 网格之外,靠显式关注显示
    const auto hidden = Spawn(-500, -500);   // 显式关注着,但目标隐身:关系在,暂不显示
    AoiSystem::Update(0);
    ASSERT_TRUE(AoiSystem::Follow(watcher, followed, SkillGrant(1)));
    ASSERT_TRUE(AoiSystem::Follow(watcher, hidden, SkillGrant(2)));
    tlsEcs.actorRegistry.emplace<StealthedTagComp>(hidden);
    AoiSystem::RefreshTargetVisibility(hidden);
    const auto& view = tlsEcs.actorRegistry.get<AoiListComp>(watcher);
    ASSERT_TRUE(view.IsVisible(nearby));
    ASSERT_TRUE(view.IsVisible(followed));
    ASSERT_TRUE(view.HasRelation(hidden));
    ASSERT_FALSE(view.IsVisible(hidden));
    MoveTo(followed, 505, 500); // 重发带此刻的位置,不是首次创建时的
    const auto entriesBefore = view.entries.size();
    const auto visibleBefore = view.VisibleCount();
    const auto watchersBefore = VisibleWatchersOf(watcher);
    ASSERT_EQ((EntityUnorderedSet{nearby}), watchersBefore);
    deliveries.clear();
    broadcasts.clear();

    AoiSystem::ResendVisibleTargets(watcher);

    EXPECT_EQ(1, CreatesFor(watcher, nearby));
    EXPECT_EQ(1, CreatesFor(watcher, followed));
    EXPECT_DOUBLE_EQ(505.0, CreatedX(watcher, followed)) << "按最新状态重发";
    EXPECT_EQ(0, CreatesFor(watcher, hidden)) << "暂时不可见的显式关注不发,目标现身时由原有入口创建";
    EXPECT_EQ((std::vector<uint32_t>{SceneSceneClientPlayerNotifyActorListCreateMessageId}), MessageIdsFor(watcher))
        << "显示中的目标合成一条列表";
    EXPECT_TRUE(MessageIdsFor(nearby).empty()) << "邻居什么都收不到:看不到他先消失再出现";
    EXPECT_TRUE(MessageIdsFor(followed).empty());
    EXPECT_TRUE(MessageIdsFor(hidden).empty());

    EXPECT_EQ(entriesBefore, view.entries.size()) << "只发消息,不改关系";
    EXPECT_EQ(visibleBefore, view.VisibleCount()) << "不占新名额";
    EXPECT_EQ(watchersBefore, VisibleWatchersOf(watcher)) << "别人对他的关注原样留着";
    EXPECT_TRUE(tlsEcs.actorRegistry.all_of<Hex>(watcher)) << "格子不动";

    // 之后的可见性变化照常:隐身的目标现身,由原有入口创建一次。
    deliveries.clear();
    tlsEcs.actorRegistry.remove<StealthedTagComp>(hidden);
    AoiSystem::RefreshTargetVisibility(hidden);
    EXPECT_EQ(1, CreatesFor(watcher, hidden));
}

TEST_F(AoiDeliveryTest, ResendVisibleTargetsAddsTheMoveOfWalkingTargetsAndSkipsEmptyViews) {
    const auto watcher = Spawn(0, 0);
    GiveClient(watcher);
    const auto walker = Spawn(1, 0);
    Walk(walker, 0, 2);
    AoiSystem::Update(0);
    const auto loner = Spawn(500, 500); // 视野里没有任何人,连关注表都没有
    AoiSystem::Update(0);
    ASSERT_FALSE(tlsEcs.actorRegistry.any_of<AoiListComp>(loner));
    deliveries.clear();
    broadcasts.clear();

    AoiSystem::ResendVisibleTargets(watcher);

    EXPECT_EQ((std::vector<uint32_t>{SceneSceneClientPlayerNotifyActorListCreateMessageId,
                                     SceneMovementClientPlayerNotifyActorMoveMessageId}),
              MessageIdsFor(watcher))
        << "与首次进视野同一个出口:先创建,正在走的目标再补一条移动";
    const auto moves = MovesFor(watcher, walker);
    ASSERT_EQ(1u, moves.size());
    EXPECT_EQ(2.0, moves[0].velocity().y());
    EXPECT_TRUE(MessageIdsFor(walker).empty());

    deliveries.clear();
    AoiSystem::ResendVisibleTargets(loner);
    AoiSystem::ResendVisibleTargets(entt::null);
    EXPECT_TRUE(deliveries.empty()) << "没有显示中的目标就没有可发的";
    EXPECT_FALSE(tlsEcs.actorRegistry.any_of<AoiListComp>(loner)) << "读路径不补建关注表";
}

// ---------------------------------------------------------------------------
// 同一 tick 的移动合批(ActorMoveBatch,team-follow-server-trail.md §4):每个接收者每批只收一条,
// 要收同一组人的接收者共用一条消息(序列化一次、每个 gate 一个请求)。
// ---------------------------------------------------------------------------

TEST_F(AoiDeliveryTest, MoveBatchSendsOneMessagePerReceiverAndSharesItAcrossTheGroup) {
    const auto drivenMember = Spawn(0, 0);  // 被驱动的队员:本人也收
    const auto otherMember = Spawn(3, 0);   // 这次不带本人
    const auto bystander = Spawn(0, 5);
    for (const auto entity : {drivenMember, otherMember, bystander}) GiveClient(entity);
    tlsEcs.actorRegistry.get<PlayerSessionSnapshotComp>(drivenMember).set_gate_session_id(71);
    AoiSystem::Update(0);
    Walk(drivenMember, 9, 0);
    Walk(otherMember, 9, 0);
    deliveries.clear();
    broadcasts.clear();

    ActorMoveBatch batch;
    batch.Add(drivenMember, /*includeSelf=*/true);
    batch.Add(otherMember, /*includeSelf=*/false);
    batch.Add(drivenMember, /*includeSelf=*/false);  // 重复登记:只发一条,带不带本人取或
    batch.Flush();

    EXPECT_TRUE(batch.Empty());
    const std::vector<uint32_t> oneList{SceneMovementClientPlayerNotifyActorMoveListMessageId};
    EXPECT_EQ(oneList, MessageIdsFor(bystander)) << "看得见两人:一条列表";
    EXPECT_EQ(oneList, MessageIdsFor(drivenMember)) << "本人那条与对方那条在同一条列表里";
    EXPECT_EQ((std::vector<uint32_t>{SceneMovementClientPlayerNotifyActorMoveMessageId}), MessageIdsFor(otherMember))
        << "只收一个人的移动:仍是单条";
    for (const auto receiver : {bystander, drivenMember}) {
        EXPECT_EQ(1u, MovesFor(receiver, drivenMember).size());
        EXPECT_EQ(1u, MovesFor(receiver, otherMember).size());
    }
    EXPECT_EQ(1u, MovesFor(otherMember, drivenMember).size());
    EXPECT_TRUE(MovesFor(otherMember, otherMember).empty()) << "没带本人";
    EXPECT_EQ(2u, broadcasts.size()) << "两组各发一次:收列表的两个接收者共用一条";

    for (const auto& sent : broadcasts) {
        if (sent.messageId != SceneMovementClientPlayerNotifyActorMoveListMessageId) continue;
        ActorMoveListS2C list;
        ASSERT_TRUE(list.ParseFromString(sent.body));
        ASSERT_EQ(2, list.moves_size());
        EXPECT_EQ(actor_net_id::Of(tlsEcs.actorRegistry, drivenMember), list.moves(0).entity()) << "按登记先后";
        EXPECT_EQ(actor_net_id::Of(tlsEcs.actorRegistry, otherMember), list.moves(1).entity());
        EXPECT_EQ(actor_motion::kMoveStateWalking, list.moves(0).move_state());
    }
}

TEST_F(AoiDeliveryTest, MoveBatchOfOneIsAPlainMoveBroadcast) {
    const auto walker = Spawn(0, 0);
    const auto observer = Spawn(2, 0);
    GiveClient(observer);
    AoiSystem::Update(0);
    Walk(walker, 0, 9);
    deliveries.clear();
    broadcasts.clear();

    ActorMoveBatch batch;
    batch.Add(walker, /*includeSelf=*/false);
    batch.Flush();
    batch.Flush();  // 空批什么都不发

    EXPECT_EQ((std::vector<uint32_t>{SceneMovementClientPlayerNotifyActorMoveMessageId}), MessageIdsFor(observer));
    EXPECT_EQ(1u, broadcasts.size());
}

TEST_F(AoiDeliveryTest, BroadcastsSkipObserversWhoseSessionWasInvalidated) {
    const auto walkerA = Spawn(0, 0);
    const auto walkerB = Spawn(3, 0);
    const auto liveObserver = Spawn(0, 5);
    const auto hostedObserver = Spawn(3, 5);
    for (const auto entity : {liveObserver, hostedObserver}) GiveClient(entity);
    tlsEcs.actorRegistry.get<PlayerSessionSnapshotComp>(liveObserver).set_gate_session_id(81);
    tlsEcs.actorRegistry.get<PlayerSessionSnapshotComp>(hostedObserver).set_gate_session_id(kInvalidSessionId);
    AoiSystem::Update(0);
    Walk(walkerA, 9, 0);
    Walk(walkerB, 9, 0);
    deliveries.clear();
    broadcasts.clear();

    ActorMoveBatch batch;
    batch.Add(walkerA, /*includeSelf=*/false);
    batch.Add(walkerB, /*includeSelf=*/false);
    batch.Flush();

    EXPECT_EQ((std::vector<uint32_t>{SceneMovementClientPlayerNotifyActorMoveListMessageId}), MessageIdsFor(liveObserver));
    EXPECT_TRUE(MessageIdsFor(hostedObserver).empty()) << "断线保留 / 离线托管中的角色没有客户端,不进移动广播也不多拆组";
    EXPECT_EQ(1u, broadcasts.size());

    deliveries.clear();
    broadcasts.clear();
    ActorMoveS2C visibleMsg;
    ViewSystem::BroadcastMessageToVisiblePlayers(walkerA, SceneMovementClientPlayerNotifyActorMoveMessageId, visibleMsg);
    EXPECT_EQ((std::vector<uint32_t>{SceneMovementClientPlayerNotifyActorMoveMessageId}), MessageIdsFor(liveObserver));
    EXPECT_TRUE(MessageIdsFor(hostedObserver).empty()) << "可见广播同样跳过已置无效的会话";

    // 新步行目标进入 50m 视野时,离线托管观察者(kInvalidSessionId)既不收 ActorListCreateS2C 也不收补发移动。
    deliveries.clear();
    broadcasts.clear();
    const auto newcomer = Spawn(1, 4);
    Walk(newcomer, 5, 0);
    AoiSystem::Update(0);
    EXPECT_EQ(1, CreatesFor(liveObserver, newcomer));
    EXPECT_EQ(1u, MovesFor(liveObserver, newcomer).size());
    EXPECT_EQ(0, CreatesFor(hostedObserver, newcomer)) << "离线托管观察者不收进视野创建包";
    EXPECT_TRUE(MovesFor(hostedObserver, newcomer).empty()) << "离线托管观察者不收进视野补发移动";
}
