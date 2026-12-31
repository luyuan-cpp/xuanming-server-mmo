#include <gtest/gtest.h>

#include <cmath>
#include <utility>
#include <vector>

#include "engine/core/type_define/type_define.h"
#include "config/config.h"
#include "modules/scene/comp/scene_comp.h"
#include "proto/scene/scene_info.pb.h"
#include "spatial/constants/nav.h"
#include "spatial/manager/scene_nav.h"
#include "spatial/system/navigation.h"
#include "spatial/system/nav_query.h"
#include "spatial/system/scene_spawn.h"
#include "table/code/basescene_table.h"
#include "thread_context/ecs_context.h"

namespace {

class SceneSpawnTest : public testing::Test {
protected:
    void SetUp() override {
        BaseSceneTableManager::Instance().Load();
        previousNav = std::move(SceneNavManager::Instance().sceneNav);
        NavigationSystem::LoadNavBins();
        player = tlsEcs.actorRegistry.create();
        scene = tlsEcs.sceneRegistry.create();
    }
    void TearDown() override {
        tlsEcs.actorRegistry.destroy(player);
        tlsEcs.sceneRegistry.destroy(scene);
        SceneNavManager::Instance().sceneNav = std::move(previousNav);
    }
    void SelectScene(uint32_t id) {
        tlsEcs.sceneRegistry.get_or_emplace<SceneInfoComp>(scene).set_scene_config_id(id);
    }
    void SetPosition(double x, double y, double z) {
        auto* location = tlsEcs.actorRegistry.get_or_emplace<Transform>(player).mutable_location();
        location->set_x(x); location->set_y(y); location->set_z(z);
    }
    void ExpectPosition(const Location& expected) {
        const auto& actual = tlsEcs.actorRegistry.get<Transform>(player).location();
        EXPECT_NEAR(expected.x(), actual.x(), 0.02);
        EXPECT_NEAR(expected.y(), actual.y(), 0.02);
        EXPECT_NEAR(expected.z(), actual.z(), 0.02);
    }
    entt::entity player{entt::null};
    SceneEntity scene{entt::null};
    SceneNavMapComp previousNav;
};

TEST_F(SceneSpawnTest, EveryConfiguredSceneHasNavigationAndAnExactSpawn) {
    const auto& rows = BaseSceneTableManager::Instance().FindAll().data();
    ASSERT_GE(rows.size(), 4);
    for (const auto& row : rows) {
        SCOPED_TRACE(row.id());
        auto* nav = SceneNavManager::Instance().Get(row.id());
        ASSERT_NE(nullptr, nav);
        const Location expected = SceneSpawnSystem::DefaultSpawnFor(row.id());
        Location actual;
        ASSERT_TRUE(NavQuerySystem::SnapToMesh(*nav, expected, actual));
        EXPECT_NEAR(expected.x(), actual.x(), 0.02);
        EXPECT_NEAR(expected.y(), actual.y(), 0.02);
        EXPECT_NEAR(expected.z(), actual.z(), 0.02);
    }
}

TEST_F(SceneSpawnTest, ThreeDestinationsUseDistinctGeometry) {
    auto& nav = SceneNavManager::Instance();
    ASSERT_NE(nullptr, nav.Get(1));
    ASSERT_NE(nullptr, nav.Get(30));
    ASSERT_NE(nullptr, nav.Get(34));
    EXPECT_NE(nav.Get(1), nav.Get(30));
    EXPECT_NE(nav.Get(1), nav.Get(34));
    EXPECT_NE(nav.Get(30), nav.Get(34));
}

TEST_F(SceneSpawnTest, UnsetAndInvalidSavedLocationsUseEachDestinationSpawn) {
    for (const uint32_t id : {1u, 30u, 34u}) {
        SCOPED_TRACE(id);
        SelectScene(id);
        const auto expected = SceneSpawnSystem::DefaultSpawnFor(id);
        SetPosition(0, 0, 0);
        EXPECT_TRUE(SceneSpawnSystem::EnsureValidEnterLocation(player, scene));
        ExpectPosition(expected);
        SetPosition(9999, 9999, 9999);
        EXPECT_TRUE(SceneSpawnSystem::EnsureValidEnterLocation(player, scene));
        ExpectPosition(expected);
    }
}

TEST_F(SceneSpawnTest, ReentryPreservesLegalPositionWhileMapTravelUsesDestinationSpawn) {
    for (const uint32_t id : {1u, 30u, 34u}) {
        SCOPED_TRACE(id);
        SelectScene(id);
        const auto spawn = SceneSpawnSystem::DefaultSpawnFor(id);
        Location nearby;
        bool snapped = false;
        for (const auto& [dx, dy] : {std::pair{2.0, 0.0}, std::pair{-2.0, 0.0},
                                     std::pair{0.0, 2.0}, std::pair{0.0, -2.0}}) {
            auto candidate = spawn;
            candidate.set_x(candidate.x() + dx);
            candidate.set_y(candidate.y() + dy);
            if (NavQuerySystem::SnapToMesh(*SceneNavManager::Instance().Get(id), candidate, nearby)) {
                snapped = true;
                break;
            }
        }
        ASSERT_TRUE(snapped);
        ASSERT_GT(std::abs(nearby.x() - spawn.x()) + std::abs(nearby.y() - spawn.y()), 0.5);
        SetPosition(nearby.x(), nearby.y(), nearby.z());
        EXPECT_FALSE(SceneSpawnSystem::EnsureValidEnterLocation(player, scene));
        ExpectPosition(nearby);
        EXPECT_TRUE(SceneSpawnSystem::EnsureValidEnterLocation(player, scene, true));
        ExpectPosition(spawn);
    }
}

TEST_F(SceneSpawnTest, SummitSnowLoadedMapRoutesReachBridgesPavilionAndPoolAndBlockObstacles) {
    SelectScene(18000);
    auto* nav = SceneNavManager::Instance().Get(18000);
    ASSERT_NE(nullptr, nav);
    ASSERT_TRUE(nav->versionedMask);
    ASSERT_TRUE(NavQuerySystem::RequiresNavigation(18000));
    const auto spawn = SceneSpawnSystem::DefaultSpawnFor(18000);
    EXPECT_NEAR(249.84375, spawn.x(), 1e-9);
    EXPECT_NEAR(148.4375, spawn.y(), 1e-9);
    EXPECT_DOUBLE_EQ(0, spawn.z());
    // 琼华雪台现役图的北口、西桥、东桥、亭台、水池岸、冰瀑下沿和南口，取服务端格心。
    for (const auto& [x, y] : {std::pair{341.5, 150.5}, std::pair{232.5, 175.5},
                               std::pair{227.5, 214.5}, std::pair{216.5, 153.5},
                               std::pair{223.5, 44.5}, std::pair{188.5, 198.5},
                               std::pair{32.5, 181.5}}) {
        Location goal;
        goal.set_x(x); goal.set_y(y);
        std::vector<Location> route;
        ASSERT_TRUE(NavQuerySystem::FindPath(*nav, spawn, goal, route)) << x << ',' << y;
        ASSERT_GE(route.size(), 2U);
        EXPECT_NEAR(spawn.x(), route.front().x(), .02);
        EXPECT_NEAR(spawn.y(), route.front().y(), .02);
        EXPECT_NEAR(goal.x(), route.back().x(), .02);
        EXPECT_NEAR(goal.y(), route.back().y(), .02);
        for (size_t i = 1; i < route.size(); ++i) {
            Location accepted;
            ASSERT_TRUE(NavQuerySystem::ValidateMove(*nav, route[i - 1], route[i], accepted)) << i;
        }
        SetPosition(goal.x(), goal.y(), 0);
        EXPECT_FALSE(SceneSpawnSystem::EnsureValidEnterLocation(player, scene));
        ExpectPosition(goal);
    }
    // 越界填充边位置进图应回落到出生点 (249.84375, 148.4375, 0)。
    SetPosition(3.359375, 140.625, 0);
    EXPECT_TRUE(SceneSpawnSystem::EnsureValidEnterLocation(player, scene));
    ExpectPosition(spawn);
    // 右侧与底部填充边、屋舍、冰瀑、双石狮、水池和南侧山石均阻挡。
    for (const auto& [x, y] : {std::pair{184.21875, 300.78125}, std::pair{3.359375, 140.625},
                               std::pair{284.5, 120.5}, std::pair{199.5, 209.5},
                               std::pair{237.5, 26.5}, std::pair{240.5, 62.5},
                               std::pair{233.5, 42.5}, std::pair{64.5, 137.5}}) {
        Location blocked, accepted;
        blocked.set_x(x); blocked.set_y(y);
        EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, blocked, accepted)) << x << ',' << y;
        EXPECT_FALSE(NavQuerySystem::ValidateMove(*nav, spawn, blocked, accepted)) << x << ',' << y;
    }
}

TEST_F(SceneSpawnTest, CurrentMapsRouteAllLandmarksBlockObstaclesAndSupportApproach) {
    struct MapCase {
        uint32_t sceneId;
        double spawnX;
        double spawnY;
        std::vector<std::pair<double, double>> walk;
        std::vector<std::pair<double, double>> block;
        std::pair<double, double> approachGoal;
    };
    const std::vector<MapCase> cases = {
        {15, 65.25, 125.25,
         {{18.25, 64.25}, {32.25, 64.75}, {72.0, 53.25}, {89.25, 69.75}, {86.25, 110.25}, {98.25, 118.25}, {91.25, 156.25}, {28.25, 150.25}, {50.25, 180.25}, {82.25, 196.25}},
         {{58.25, 54.25}, {82.25, 53.25}, {96.25, 68.25}, {32.25, 79.0}, {100.25, 156.25}, {92.25, 184.25}, {64.25, 232.25}, {2.25, 120.25}},
         {58.25, 54.25}},
        {9000, 85.0, 172.0,
         {{85, 3}, {13, 173}, {49, 361}, {193, 305}, {283, 181}, {315, 319}},
         {{237, 325}, {191, 289}, {179, 93}, {121, 205}, {51, 199}},
         {191, 289}},
        {1, 64.0, 150.0,
         {{132.5, 35.0}, {103.75, 40.0}, {96.0, 208.0}, {140.625, 273.75}, {70.625, 65.0}, {28.0, 240.0}, {21.0, 266.0}, {11.0, 131.0}, {20.0, 29.0}, {70.0, 252.0}},
         {{96.0, 56.0}, {48.0, 32.0}, {103.75, 140.0}, {122.5, 208.0}, {120.0, 240.0}, {76.0, 95.0}, {99.0, 252.0}, {24.0, 53.125}},
         {99.0, 252.0}},
        {40140, 48.0, 64.0,
         {{63.5, 14.0}, {73.5, 37.5}, {87.5, 68.5}, {44.0, 118.0}, {80.5, 83.0}, {17.5, 58.0}, {10.5, 46.0}, {30.0, 90.0}},
         {{66.0, 24.0}, {36.0, 14.0}, {44.0, 36.0}, {46.0, 92.0}, {48.0, 148.0}, {2.0, 80.0}},
         {46.0, 92.0}},
        {30, 52.0, 116.0,
         {{135.75, 116.25}, {49.25, 186.75}, {135.75, 104.25}, {51.75, 5.25}, {5.25, 116.25},
          {71.25, 43.75}, {68.25, 144.75}, {109.75, 48.75}, {113.25, 126.25}, {97.75, 135.75}, {81.25, 165.25},
          {41.0, 124.0}, {73.0, 85.0}, {116.0, 152.0}},
         {{114.75, 40.25}, {95.75, 44.25}, {90.25, 150.75}, {106.25, 145.75}, {82.25, 133.25}, {69.25, 139.25}},
         {69.25, 139.25}},
        // 清溪飞瀑镇从门下石路出生，检查六个入口、桥头、纸坊和三处商人落点。
        {34, 108.25, 167.75,
         {{220.75, 175.75}, {220.75, 163.75}, {59.75, 306.25}, {58.75, 292.25}, {138.25, 21.25}, {137.25, 36.75},
          {140.25, 256.25}, {140.25, 282.75}, {53.75, 156.25}, {34.75, 155.75}, {171.75, 126.75}, {77.75, 221.25},
          {98.25, 53.75}, {111.75, 173.25}, {148.25, 247.25}},
         {{118.75, 271.25}, {158.25, 160.25}, {193.75, 271.75}, {181.75, 102.25},
          {103.25, 164.75}, {87.25, 51.75}, {130.0, 316.0}, {16.0, 156.5}},
         {103.25, 164.75}},
    };
    for (const auto& c : cases) {
        SelectScene(c.sceneId);
        auto* nav = SceneNavManager::Instance().Get(c.sceneId);
        ASSERT_NE(nullptr, nav) << "scene " << c.sceneId;
        ASSERT_TRUE(nav->versionedMask) << "scene " << c.sceneId;
        ASSERT_TRUE(nav->strictMask) << "scene " << c.sceneId;
        ASSERT_TRUE(NavQuerySystem::RequiresNavigation(c.sceneId));
        const auto spawn = SceneSpawnSystem::DefaultSpawnFor(c.sceneId);
        EXPECT_NEAR(c.spawnX, spawn.x(), 1e-6) << "scene " << c.sceneId;
        EXPECT_NEAR(c.spawnY, spawn.y(), 1e-6) << "scene " << c.sceneId;
        EXPECT_DOUBLE_EQ(0.0, spawn.z());
        for (const auto& [x, y] : c.walk) {
            Location goal;
            goal.set_x(x); goal.set_y(y); goal.set_z(0.0);
            std::vector<Location> route;
            ASSERT_TRUE(NavQuerySystem::FindPath(*nav, spawn, goal, route)) << c.sceneId << ":" << x << ',' << y;
            ASSERT_GE(route.size(), 2U);
            for (size_t i = 1; i < route.size(); ++i) {
                Location accepted;
                ASSERT_TRUE(NavQuerySystem::ValidateMove(*nav, route[i - 1], route[i], accepted)) << c.sceneId << ":" << i;
            }
        }
        SetPosition(c.block.front().first, c.block.front().second, 0.0);
        EXPECT_TRUE(SceneSpawnSystem::EnsureValidEnterLocation(player, scene)) << "scene " << c.sceneId;
        ExpectPosition(spawn);
        for (const auto& [x, y] : c.block) {
            Location blocked, accepted;
            blocked.set_x(x); blocked.set_y(y); blocked.set_z(0.0);
            EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, blocked, accepted)) << c.sceneId << ":" << x << ',' << y;
            EXPECT_FALSE(NavQuerySystem::ValidateMove(*nav, spawn, blocked, accepted)) << c.sceneId << ":" << x << ',' << y;
        }
        Location approachTarget;
        approachTarget.set_x(c.approachGoal.first); approachTarget.set_y(c.approachGoal.second); approachTarget.set_z(0.0);
        std::vector<Location> approach;
        ASSERT_TRUE(NavQuerySystem::FindApproachPath(*nav, spawn, approachTarget, approach)) << "scene " << c.sceneId;
        ASSERT_GE(approach.size(), 2U);
        Location snappedEnd;
        EXPECT_TRUE(NavQuerySystem::SnapToMesh(*nav, approach.back(), snappedEnd)) << "scene " << c.sceneId;
    }
}

TEST_F(SceneSpawnTest, DedicatedMainCityGuiyuanNavigationIsIndependentOfWaterfallTown) {
    SelectScene(1);
    auto* nav1 = SceneNavManager::Instance().Get(1);
    auto* nav34 = SceneNavManager::Instance().Get(34);
    ASSERT_NE(nullptr, nav1);
    ASSERT_NE(nullptr, nav34);
    ASSERT_NE(nav34, nav1);
    ASSERT_TRUE(nav1->versionedMask);
    const auto spawn = SceneSpawnSystem::DefaultSpawnFor(1);
    EXPECT_NEAR(64.0, spawn.x(), 1e-9);
    EXPECT_NEAR(150.0, spawn.y(), 1e-9);
    // 归元城大比武擂台围栏角柱 (99, 252) 不可走，进图应回落到新主城出生点 (64, 150)。
    SetPosition(99, 252, 0);
    EXPECT_TRUE(SceneSpawnSystem::EnsureValidEnterLocation(player, scene));
    ExpectPosition(spawn);
}

TEST_F(SceneSpawnTest, NoNavigationStillHonorsDestinationSpawnAndPreservesReentry) {
    SceneNavManager::Instance().sceneNav.clear();
    SelectScene(34);
    const auto spawn = SceneSpawnSystem::DefaultSpawnFor(34);
    SetPosition(10, 20, 0);
    EXPECT_FALSE(SceneSpawnSystem::EnsureValidEnterLocation(player, scene));
    EXPECT_EQ(10, tlsEcs.actorRegistry.get<Transform>(player).location().x());
    EXPECT_TRUE(SceneSpawnSystem::EnsureValidEnterLocation(player, scene, true));
    ExpectPosition(spawn);
}

TEST_F(SceneSpawnTest, MissingSceneDoesNotCreateTransformAndUnknownIdKeepsLegacyFallback) {
    EXPECT_FALSE(SceneSpawnSystem::EnsureValidEnterLocation(player, scene));
    EXPECT_EQ(nullptr, tlsEcs.actorRegistry.try_get<Transform>(player));
    const auto fallback = SceneSpawnSystem::DefaultSpawnFor(0);
    EXPECT_EQ(kTianyongSpawnX, fallback.x());
    EXPECT_EQ(kTianyongSpawnY, fallback.y());
    EXPECT_EQ(kTianyongSpawnZ, fallback.z());
}

TEST_F(SceneSpawnTest, MissingTransformIsNotCreatedOnEntry) {
    SelectScene(6);
    ASSERT_FALSE(tlsEcs.actorRegistry.any_of<Transform>(player));

    EXPECT_FALSE(SceneSpawnSystem::EnsureValidEnterLocation(player, scene));
    EXPECT_EQ(nullptr, tlsEcs.actorRegistry.try_get<Transform>(player));
}

} // namespace
