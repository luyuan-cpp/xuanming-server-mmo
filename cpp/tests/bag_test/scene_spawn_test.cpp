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
    ASSERT_NE(nullptr, nav.Get(3));
    ASSERT_NE(nullptr, nav.Get(34));
    EXPECT_NE(nav.Get(1), nav.Get(3));
    EXPECT_NE(nav.Get(1), nav.Get(34));
    EXPECT_NE(nav.Get(3), nav.Get(34));
}

TEST_F(SceneSpawnTest, UnsetAndInvalidSavedLocationsUseEachDestinationSpawn) {
    for (const uint32_t id : {1u, 3u, 34u}) {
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
    for (const uint32_t id : {1u, 3u, 34u}) {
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

TEST_F(SceneSpawnTest, YuexiBayLoadedMapRoutesReachBothDocksAndRelocateOldInvalidPosition) {
    SelectScene(3);
    auto* nav = SceneNavManager::Instance().Get(3);
    ASSERT_NE(nullptr, nav);
    ASSERT_TRUE(nav->versionedMask);
    ASSERT_TRUE(NavQuerySystem::RequiresNavigation(3));
    const auto spawn = SceneSpawnSystem::DefaultSpawnFor(3);
    EXPECT_NEAR(152.0, spawn.x(), 1e-9);
    EXPECT_NEAR(67.0, spawn.y(), 1e-9);
    EXPECT_DOUBLE_EQ(0, spawn.z());
    // 月汐湾 8x 双节导航计划的南北码头接近点，按服务端 Z-up 坐标写入。
    for (const auto& [x,y] : {std::pair{169.75, 181.25}, std::pair{99.125, 148.4375}}) {
        Location dock;
        dock.set_x(x); dock.set_y(y);
        std::vector<Location> route;
        ASSERT_TRUE(NavQuerySystem::FindPath(*nav, spawn, dock, route)) << x << ',' << y;
        ASSERT_GE(route.size(), 2U);
        EXPECT_NEAR(spawn.x(), route.front().x(), .02);
        EXPECT_NEAR(spawn.y(), route.front().y(), .02);
        EXPECT_NEAR(dock.x(), route.back().x(), .02);
        EXPECT_NEAR(dock.y(), route.back().y(), .02);
        for (size_t i = 1; i < route.size(); ++i) {
            Location accepted;
            ASSERT_TRUE(NavQuerySystem::ValidateMove(*nav, route[i-1], route[i], accepted)) << i;
        }
        SetPosition(dock.x(), dock.y(), 0);
        EXPECT_FALSE(SceneSpawnSystem::EnsureValidEnterLocation(player, scene));
        ExpectPosition(dock);
    }
    SetPosition(147, 201, 0);
    EXPECT_TRUE(SceneSpawnSystem::EnsureValidEnterLocation(player, scene));
    ExpectPosition(spawn);
    Location sea, accepted;
    sea.set_x(138.8125); sea.set_y(226.5625);
    EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, sea, accepted));
    EXPECT_FALSE(NavQuerySystem::ValidateMove(*nav, spawn, sea, accepted));
}

TEST_F(SceneSpawnTest, WaterwheelCourtyardLoadedMapRoutesReachBridgeStairsAndBlockWater) {
    SelectScene(20000);
    auto* nav = SceneNavManager::Instance().Get(20000);
    ASSERT_NE(nullptr, nav);
    ASSERT_TRUE(nav->versionedMask);
    ASSERT_TRUE(NavQuerySystem::RequiresNavigation(20000));
    const auto spawn = SceneSpawnSystem::DefaultSpawnFor(20000);
    EXPECT_NEAR(140.0, spawn.x(), 1e-9);
    EXPECT_NEAR(160.0, spawn.y(), 1e-9);
    EXPECT_DOUBLE_EQ(0, spawn.z());
    // 水车庭院双节共享导航关键地标（主殿台阶顶、北上石阶顶、西铺台阶、东南小殿台阶顶、石拱桥顶、西侧临水观景台），服务端 Z-up 坐标。
    for (const auto& [x, y] : {std::pair{237.1875, 196.09375},
                               std::pair{314.53125, 126.5625},
                               std::pair{176.25, 79.6875},
                               std::pair{87.96875, 236.71875},
                               std::pair{87.1875, 148.4375},
                               std::pair{80.15625, 42.1875}}) {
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
    // 越界填充边位置进图应回落到出生点 (140, 160, 0)。
    SetPosition(16.0, 160.0, 0);
    EXPECT_TRUE(SceneSpawnSystem::EnsureValidEnterLocation(player, scene));
    ExpectPosition(spawn);
    // 瀑布、水车、南荷塘、桥北护栏、右侧与底部填充边必须全部阻挡。
    for (const auto& [x, y] : {std::pair{273.125, 22.65625}, std::pair{261.40625, 52.34375},
                               std::pair{54.375, 146.484375}, std::pair{94.21875, 148.4375},
                               std::pair{160.0, 308.0}, std::pair{16.0, 160.0}}) {
        Location blocked, accepted;
        blocked.set_x(x); blocked.set_y(y);
        EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, blocked, accepted)) << x << ',' << y;
        EXPECT_FALSE(NavQuerySystem::ValidateMove(*nav, spawn, blocked, accepted)) << x << ',' << y;
    }
}

TEST_F(SceneSpawnTest, CanglanHarborLoadedMapRoutesReachPiersMarketAndBlockWater) {
    SelectScene(6);
    auto* nav = SceneNavManager::Instance().Get(6);
    ASSERT_NE(nullptr, nav);
    ASSERT_TRUE(nav->versionedMask);
    ASSERT_TRUE(NavQuerySystem::RequiresNavigation(6));
    const auto spawn = SceneSpawnSystem::DefaultSpawnFor(6);
    EXPECT_NEAR(129.4218017965555, spawn.x(), 1e-9);
    EXPECT_NEAR(23.110906512290242, spawn.y(), 1e-9);
    EXPECT_DOUBLE_EQ(0, spawn.z());
    // 沧澜港双节共享导航关键地标（中央石阶、中央码头、北鱼市、北码头、船厂前场），服务端 Z-up 坐标。
    for (const auto& [x, y] : {std::pair{126.221802367, 120.889067839},
                               std::pair{120.533616179, 148.266339535},
                               std::pair{242.844505022, 239.644502001},
                               std::pair{247.466325457, 288.710859205},
                               std::pair{44.4445403606, 196.266330985}}) {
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
    // 不可走水域位置进图应回落到出生点。
    SetPosition(159.99997509270906, 270.22177312672136, 0);
    EXPECT_TRUE(SceneSpawnSystem::EnsureValidEnterLocation(player, scene));
    ExpectPosition(spawn);
    // 水域、官署室内、右侧与底部填充边必须全部阻挡。
    for (const auto& [x, y] : {std::pair{159.99997509270906, 270.22177312672136},
                               std::pair{230.75541780441995, 195.55542048290374},
                               std::pair{99.19998592212798, 142.22179592549801},
                               std::pair{190.2217909671366, 145.0663401044905},
                               std::pair{256.84799844026566, 331.99881315231323},
                               std::pair{-15.60754930973053, 72.17365503311157}}) {
        Location blocked, accepted;
        blocked.set_x(x); blocked.set_y(y);
        EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, blocked, accepted)) << x << ',' << y;
        EXPECT_FALSE(NavQuerySystem::ValidateMove(*nav, spawn, blocked, accepted)) << x << ',' << y;
    }
}

TEST_F(SceneSpawnTest, SummitSnowLoadedMapRoutesReachShrineTerraceLowerPoolAndBlockObstacles) {
    SelectScene(18000);
    auto* nav = SceneNavManager::Instance().Get(18000);
    ASSERT_NE(nullptr, nav);
    ASSERT_TRUE(nav->versionedMask);
    ASSERT_TRUE(NavQuerySystem::RequiresNavigation(18000));
    const auto spawn = SceneSpawnSystem::DefaultSpawnFor(18000);
    EXPECT_NEAR(249.84375, spawn.x(), 1e-9);
    EXPECT_NEAR(148.4375, spawn.y(), 1e-9);
    EXPECT_DOUBLE_EQ(0, spawn.z());
    // 山顶雪区双节共享导航关键地标（西北浮空石阶顶、山顶雪祠东/西前院、圆台中心、中层雪台、下层双石像雪台南/东侧），服务端 Z-up 坐标。
    for (const auto& [x, y] : {std::pair{352.96875, 9.375},
                               std::pair{323.28125, 121.09375},
                               std::pair{335.0, 153.125},
                               std::pair{259.21875, 169.53125},
                               std::pair{189.6875, 127.34375},
                               std::pair{35.78125, 197.65625},
                               std::pair{61.5625, 254.6875}}) {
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
    // 右侧与底部填充边、道祠屋顶、中秋圆台玉兔案台、冰瀑、双石像与雪池水面、左下未连通秋径必须全部阻挡。
    for (const auto& [x, y] : {std::pair{184.21875, 300.78125}, std::pair{3.359375, 140.625},
                               std::pair{346.71875, 121.09375}, std::pair{268.59375, 182.8125},
                               std::pair{203.75, 203.125}, std::pair{70.9375, 184.375},
                               std::pair{84.21875, 219.53125}, std::pair{58.4375, 203.125},
                               std::pair{43.59375, 31.25}}) {
        Location blocked, accepted;
        blocked.set_x(x); blocked.set_y(y);
        EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, blocked, accepted)) << x << ',' << y;
        EXPECT_FALSE(NavQuerySystem::ValidateMove(*nav, spawn, blocked, accepted)) << x << ',' << y;
    }
}

TEST_F(SceneSpawnTest, Map08100LoadedMapRoutesReachStairsChambersPortalsAndBlockTrenchesAndProps) {
    SelectScene(8100);
    auto* nav = SceneNavManager::Instance().Get(8100);
    ASSERT_NE(nullptr, nav);
    ASSERT_TRUE(nav->versionedMask);
    ASSERT_TRUE(NavQuerySystem::RequiresNavigation(8100));
    const auto spawn = SceneSpawnSystem::DefaultSpawnFor(8100);
    EXPECT_NEAR(47.5, spawn.x(), 1e-9);
    EXPECT_NEAR(102.5, spawn.y(), 1e-9);
    EXPECT_DOUBLE_EQ(0, spawn.z());
    for (const auto& [x, y] : {std::pair{98.125, 85.0},
                               std::pair{85.625, 65.0},
                               std::pair{87.5, 120.0},
                               std::pair{67.5, 65.0},
                               std::pair{72.5, 145.0},
                               std::pair{52.5, 35.0},
                               std::pair{33.125, 72.5},
                               std::pair{20.0, 110.0},
                               std::pair{32.5, 145.0},
                               std::pair{33.75, 170.0}}) {
        Location goal;
        goal.set_x(x); goal.set_y(y);
        std::vector<Location> route;
        ASSERT_TRUE(NavQuerySystem::FindPath(*nav, spawn, goal, route)) << x << ',' << y;
        ASSERT_GE(route.size(), 2U);
        for (size_t i = 1; i < route.size(); ++i) {
            Location accepted;
            ASSERT_TRUE(NavQuerySystem::ValidateMove(*nav, route[i - 1], route[i], accepted)) << i;
        }
    }
    SetPosition(1.875, 100.0, 0);
    EXPECT_TRUE(SceneSpawnSystem::EnsureValidEnterLocation(player, scene));
    ExpectPosition(spawn);
    for (const auto& [x, y] : {std::pair{93.125, 78.75},
                               std::pair{97.5, 93.125},
                               std::pair{95.0, 118.75},
                               std::pair{96.25, 116.25},
                               std::pair{92.5, 130.625},
                               std::pair{63.125, 110.0},
                               std::pair{61.875, 37.5},
                               std::pair{42.5, 80.0},
                               std::pair{45.0, 135.0},
                               std::pair{30.625, 172.5},
                               std::pair{60.0, 7.5},
                               std::pair{60.0, 192.5},
                               std::pair{118.125, 100.0},
                               std::pair{1.875, 100.0}}) {
        Location blocked, accepted;
        blocked.set_x(x); blocked.set_y(y);
        EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, blocked, accepted)) << x << ',' << y;
        EXPECT_FALSE(NavQuerySystem::ValidateMove(*nav, spawn, blocked, accepted)) << x << ',' << y;
    }
}

TEST_F(SceneSpawnTest, Batch20261129LoadedMapsRouteAllLandmarksBlockObstaclesAndSupportApproach) {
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
         {{18.25, 64.25}, {32.25, 64.75}, {76.75, 53.25}, {89.25, 69.75}, {86.25, 110.25}, {98.25, 118.25}, {91.25, 156.25}, {28.25, 150.25}, {50.25, 180.25}, {82.25, 196.25}},
         {{58.25, 54.25}, {82.25, 53.25}, {96.25, 68.25}, {32.25, 74.25}, {100.25, 156.25}, {92.25, 184.25}, {64.25, 232.25}, {2.25, 120.25}},
         {58.25, 54.25}},
        {8000, 82.75, 134.25,
         {{28.25, 96.25}, {96.25, 13.25}, {52.25, 52.25}, {72.25, 65.25}, {62.25, 166.25}, {115.25, 176.25}, {138.25, 166.25}, {96.25, 33.25}, {119.25, 63.25}, {133.25, 70.75}, {22.25, 132.25}},
         {{55.25, 32.25}, {82.25, 98.25}, {95.25, 132.25}, {123.25, 167.25}, {28.25, 159.25}, {28.25, 176.25}, {64.25, 112.25}, {139.25, 70.25}},
         {64.25, 112.25}},
        {19000, 87.75, 75.25,
         {{117.75, 46.25}, {84.75, 32.25}, {96.75, 126.75}, {45.25, 133.75}},
         {{135.75, 39.25}, {122.25, 76.75}, {127.75, 99.25}, {115.25, 124.25}, {109.75, 134.75}, {34.75, 78.25}},
         {34.75, 78.25}},
        {25, 57.875, 67.5,
         {{85.21875, 19.375}, {81.0, 28.75}, {92.875, 68.125}, {90.53125, 130.0}, {79.125, 112.5}, {70.375, 52.5}},
         {{83.5, 6.875}, {12.25, 121.25}, {70.375, 71.25}, {44.75, 71.25}, {92.5625, 97.5}},
         {70.375, 71.25}},
        {1007, 64.0, 112.1875,
         {{79.625, 120.0}, {112.125, 118.125}, {107.28125, 83.75}, {120.25, 43.125}, {116.8125, 160.3125}, {74.625, 35.15625}},
         {{115.875, 14.0625}, {75.25, 92.1875}, {50.25, 32.0}, {106.5, 193.75}, {54.9375, 140.625}},
         {75.25, 92.1875}},
        {9000, 85.0, 172.00000000000003,
         {{100.0, 12.000000000000002}, {16.500000000000025, 168.50000000000003}, {7.999999999999988, 393.0}, {273.0, 253.5}, {288.0, 269.0}, {303.0, 275.0}},
         {{272.0, 83.00000000000001}, {233.5, 108.0}, {143.0, 81.5}, {207.0, 219.0}, {190.0, 150.0}},
         {190.0, 150.0}},
        {15000, 42.5, 32.0,
         {{24.375, 22.5}, {36.5625, 57.5}, {60.0, 13.75}, {57.1875, 41.875}, {79.375, 47.5}, {87.5, 55.0}},
         {{153.75, 10.0}, {91.25, 3.125}, {128.75, 75.0}, {103.75, 88.75}, {48.75, 62.5}},
         {48.75, 62.5}},
        {23007, 75.625, 108.75,
         {{88.125, 58.125}, {51.875, 90.0}, {38.125, 200.0}, {116.875, 72.5}, {198.125, 43.75}, {264.375, 81.25}},
         {{20.0, 37.5}, {20.0, 218.75}, {44.375, 130.625}, {119.375, 106.25}, {210.0, 87.5}},
         {44.375, 130.625}},
        {1, 64.0, 150.0,
         {{132.5, 35.0}, {103.75, 40.0}, {96.0, 208.0}, {140.625, 273.75}, {70.625, 65.0}, {28.0, 240.0}, {21.0, 266.0}, {11.0, 131.0}, {20.0, 29.0}},
         {{96.0, 56.0}, {48.0, 32.0}, {103.75, 140.0}, {122.5, 208.0}, {120.0, 240.0}, {35.0, 144.0}, {72.0, 240.0}, {24.0, 53.125}},
         {72.0, 240.0}},
        {50001, 44.0, 68.0,
         {{12.0, 10.0}, {24.0, 26.0}, {72.5, 20.5}, {20.5, 113.0}, {70.0, 110.0}, {96.0, 102.0}, {74.0, 142.0}},
         {{100.0, 40.0}, {40.0, 146.0}, {8.0, 68.0}, {94.0, 122.0}, {64.0, 176.0}, {2.0, 80.0}},
         {94.0, 122.0}},
        {40140, 48.0, 64.0,
         {{63.5, 14.0}, {73.5, 37.5}, {87.5, 68.5}, {44.0, 118.0}, {80.5, 83.0}, {17.5, 58.0}, {10.5, 46.0}, {30.0, 90.0}},
         {{66.0, 24.0}, {36.0, 14.0}, {60.0, 42.0}, {34.0, 110.0}, {74.0, 116.0}, {48.0, 148.0}, {2.0, 80.0}},
         {34.0, 110.0}},
        {30, 52.0, 116.0,
         {{136.75, 5.25}, {6.75, 185.25}, {6.75, 47.25}, {132.75, 139.25}, {56.75, 111.25}, {64.75, 5.25}},
         {{142.75, 1.25}, {2.75, 189.25}, {142.75, 147.25}, {2.75, 43.25}, {88.75, 73.25}, {78.75, 189.25}},
         {88.75, 73.25}},
        {3000, 134.0, 74.0,
         {{150.75, 89.25}, {32.75, 5.25}, {54.75, 133.25}, {112.75, 17.25}, {64.75, 65.25}, {112.75, 133.25}},
         {{158.75, 1.25}, {2.75, 157.25}, {158.75, 157.25}, {2.75, 1.25}, {80.75, 79.25}, {158.75, 79.25}},
         {80.75, 79.25}},
        {7000, 123.75, 110.25,
         {{45.75, 62.25}, {85.75, 85.25}, {148.75, 38.25}, {144.75, 72.25}, {199.75, 118.25}, {190.75, 173.25}, {166.75, 187.25}, {125.75, 208.25}, {105.75, 251.25}, {51.75, 185.25}, {47.75, 233.25}, {31.75, 136.25}},
         {{201.75, 45.25}, {211.75, 140.25}, {123.75, 36.25}, {80.75, 120.25}, {118.75, 192.25}, {165.75, 66.25}, {205.75, 175.25}, {78.75, 195.25}, {118.75, 145.25}, {123.75, 276.25}, {1.75, 130.25}},
         {118.75, 145.25}},
        {34, 111.0, 167.5,
         {{220.0, 176.0}, {171.0, 181.0}, {168.0, 92.0}, {203.0, 62.0}, {134.0, 179.0}, {154.0, 244.0}, {195.0, 250.0}, {173.0, 280.0}, {104.0, 284.0}, {69.0, 286.0}, {56.0, 236.0}, {126.0, 132.0}, {88.0, 50.0}, {47.0, 58.0}, {137.0, 26.0}},
         {{186.5, 25.0}, {127.125, 200.0}, {80.25, 260.0}, {184.0, 105.0}, {166.0, 210.0}, {76.0, 170.0}, {92.0, 188.0}, {84.0, 300.0}, {130.0, 316.0}, {16.0, 156.5}},
         {127.125, 200.0}},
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
    // 归元城大比武擂台中心 (72, 240) 不可走，进图应回落到新主城出生点 (64, 150)。
    SetPosition(72, 240, 0);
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
