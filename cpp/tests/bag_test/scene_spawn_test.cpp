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
    ASSERT_NE(nullptr, nav.Get(2));
    ASSERT_NE(nullptr, nav.Get(3));
    ASSERT_NE(nullptr, nav.Get(4));
    EXPECT_NE(nav.Get(2), nav.Get(3));
    EXPECT_NE(nav.Get(2), nav.Get(4));
    EXPECT_NE(nav.Get(3), nav.Get(4));
}

TEST_F(SceneSpawnTest, UnsetAndInvalidSavedLocationsUseEachDestinationSpawn) {
    for (const uint32_t id : {2u, 3u, 4u}) {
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
    for (const uint32_t id : {2u, 3u, 4u}) {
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

TEST_F(SceneSpawnTest, BiyuanWaterPalaceLoadedMapRoutesReachAllKeyAreasAndBlockWater) {
    SelectScene(5);
    auto* nav = SceneNavManager::Instance().Get(5);
    ASSERT_NE(nullptr, nav);
    ASSERT_TRUE(nav->versionedMask);
    ASSERT_TRUE(NavQuerySystem::RequiresNavigation(5));
    const auto spawn = SceneSpawnSystem::DefaultSpawnFor(5);
    EXPECT_NEAR(58.5, spawn.x(), 1e-9);
    EXPECT_NEAR(222.5, spawn.y(), 1e-9);
    EXPECT_DOUBLE_EQ(0, spawn.z());
    // 碧渊水宫双节共享导航关键地标（主殿门、鼓亭、茶亭、东南观景台、东拱桥），服务端 Z-up 坐标。
    for (const auto& [x, y] : {std::pair{186.0, 116.25}, std::pair{185.375, 261.25},
                               std::pair{53.5, 80.0}, std::pair{83.5, 277.5},
                               std::pair{124.125, 220.0}}) {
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
    // 旧占位主城出生点在碧渊水宫内不可走，进图应回落到新出生点。
    SetPosition(133, 199, 0);
    EXPECT_TRUE(SceneSpawnSystem::EnsureValidEnterLocation(player, scene));
    ExpectPosition(spawn);
    // 上下 128px 留白、外湖水域、东廊边荷花池、茶亭屋檐、大殿屋顶与南桥分叉水岸必须全部阻挡。
    for (const auto& [x, y] : {std::pair{252.0, 160.0}, std::pair{4.0, 160.0},
                               std::pair{131.0, 25.0}, std::pair{144.75, 245.625},
                               std::pair{74.75, 80.0}, std::pair{216.0, 112.5},
                               std::pair{16.0, 242.5}}) {
        Location blocked, accepted;
        blocked.set_x(x); blocked.set_y(y);
        EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, blocked, accepted)) << x << ',' << y;
        EXPECT_FALSE(NavQuerySystem::ValidateMove(*nav, spawn, blocked, accepted)) << x << ',' << y;
    }
}

TEST_F(SceneSpawnTest, BajingIslandLoadedMapRoutesReachAllKeyAreasAndBlockSea) {
    SelectScene(2);
    auto* nav = SceneNavManager::Instance().Get(2);
    ASSERT_NE(nullptr, nav);
    ASSERT_TRUE(nav->versionedMask);
    ASSERT_TRUE(NavQuerySystem::RequiresNavigation(2));
    const auto spawn = SceneSpawnSystem::DefaultSpawnFor(2);
    EXPECT_NEAR(70.0, spawn.x(), 1e-9);
    EXPECT_NEAR(205.0, spawn.y(), 1e-9);
    EXPECT_DOUBLE_EQ(0, spawn.z());
    // 八景岛双节共享导航关键地标（中央太极广场、中央主殿前、西北桥、东南书亭前），服务端 Z-up 坐标。
    for (const auto& [x, y] : {std::pair{200.41666666666666, 166.66666666666669},
                               std::pair{240.0, 209.58333333333331},
                               std::pair{272.5, 104.16666666666667},
                               std::pair{141.66666666666666, 341.25}}) {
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
    // 外海区域必须阻挡。
    Location sea, accepted;
    sea.set_x(198.33333333333334); sea.set_y(-12.5);
    EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, sea, accepted));
    EXPECT_FALSE(NavQuerySystem::ValidateMove(*nav, spawn, sea, accepted));
}

TEST_F(SceneSpawnTest, QinglanTownLoadedMapRoutesReachAllKeyAreasAndBlockRiver) {
    SelectScene(4);
    auto* nav = SceneNavManager::Instance().Get(4);
    ASSERT_NE(nullptr, nav);
    ASSERT_TRUE(nav->versionedMask);
    ASSERT_TRUE(NavQuerySystem::RequiresNavigation(4));
    const auto spawn = SceneSpawnSystem::DefaultSpawnFor(4);
    EXPECT_NEAR(-65.1943359375, spawn.x(), 1e-9);
    EXPECT_NEAR(-83.6923828125, spawn.y(), 1e-9);
    EXPECT_DOUBLE_EQ(0, spawn.z());
    // 青岚镇双节共享导航关键地标（中央石桥、东北主院、西北木桥、东南木桥、北圃西台），服务端 Z-up 坐标。
    for (const auto& [x, y] : {std::pair{-14.0615234375, -22.7841796875},
                               std::pair{40.455078125, 82.865234375},
                               std::pair{40.0791015625, -81.4365234375},
                               std::pair{-62.9384765625, 64.4423828125},
                               std::pair{53.990234375, -45.71875}}) {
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
    // 旧 lanxian_scene.bin 出生点 (180, 200) 在青岚镇有效范围外，进图应回落到新出生点。
    SetPosition(180, 200, 0);
    EXPECT_TRUE(SceneSpawnSystem::EnsureValidEnterLocation(player, scene));
    ExpectPosition(spawn);
    // 上下透明留白、溪流、西南牌坊屋顶、西市桌摊、北圃菜地、东北主殿屋顶必须全部阻挡。
    for (const auto& [x, y] : {std::pair{123.921875, 0.0}, std::pair{-124.22265625, 0.0},
                               std::pair{-27.97265625, -17.14453125}, std::pair{-57.298828125, -108.8828125},
                               std::pair{-11.8056640625, -63.765625}, std::pair{56.998046875, -23.912109375},
                               std::pair{68.27734375, 97.15234375}}) {
        Location blocked, accepted;
        blocked.set_x(x); blocked.set_y(y);
        EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, blocked, accepted)) << x << ',' << y;
        EXPECT_FALSE(NavQuerySystem::ValidateMove(*nav, spawn, blocked, accepted)) << x << ',' << y;
    }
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

TEST_F(SceneSpawnTest, YunxiaoPalaceLoadedMapRoutesReachAllTerracesBridgesAndBlockObstacles) {
    SelectScene(8);
    auto* nav = SceneNavManager::Instance().Get(8);
    ASSERT_NE(nullptr, nav);
    ASSERT_TRUE(nav->versionedMask);
    ASSERT_TRUE(NavQuerySystem::RequiresNavigation(8));
    const auto spawn = SceneSpawnSystem::DefaultSpawnFor(8);
    EXPECT_NEAR(73.0, spawn.x(), 1e-9);
    EXPECT_NEAR(80.0, spawn.y(), 1e-9);
    EXPECT_DOUBLE_EQ(0, spawn.z());
    // 云霄天宫双节共享导航关键地标（西南石道、山门门洞、练功场、荷池拱桥、荷亭前、上跨崖桥、主殿东前场、钟亭前、下跨崖桥、东南工坊），服务端 Z-up 坐标。
    for (const auto& [x, y] : {std::pair{6.0, 20.0},
                               std::pair{24.0, 33.25},
                               std::pair{93.5, 57.5},
                               std::pair{149.75, 51.0},
                               std::pair{147.75, 33.0},
                               std::pair{152.25, 96.0},
                               std::pair{151.0, 159.0},
                               std::pair{109.75, 158.25},
                               std::pair{77.75, 108.0},
                               std::pair{54.0, 145.0}}) {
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
    // 旧占位碧渊水宫出生点 (58.5, 222.5, 0) 超出云霄天宫 [0, 192)，进图应回落到新出生点 (73, 80, 0)。
    SetPosition(58.5, 222.5, 0);
    EXPECT_TRUE(SceneSpawnSystem::EnsureValidEnterLocation(player, scene));
    ExpectPosition(spawn);
    // 战鼓、木人桩、荷池水面、云海断崖、主殿铜香炉、双节主殿侧边装饰、大钟亭内与工坊木箱必须全部阻挡。
    for (const auto& [x, y] : {std::pair{94.5, 42.0}, std::pair{99.0, 63.0},
                               std::pair{150.0, 62.0}, std::pair{104.5, 100.0},
                               std::pair{153.0, 147.5}, std::pair{156.0, 169.0},
                               std::pair{113.0, 168.5}, std::pair{51.0, 169.5}}) {
        Location blocked, accepted;
        blocked.set_x(x); blocked.set_y(y);
        EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, blocked, accepted)) << x << ',' << y;
        EXPECT_FALSE(NavQuerySystem::ValidateMove(*nav, spawn, blocked, accepted)) << x << ',' << y;
    }
}

TEST_F(SceneSpawnTest, LingheFerryLoadedMapRoutesReachBridgeFerryHallAndBlockWaterAndPadding) {
    SelectScene(7);
    auto* nav = SceneNavManager::Instance().Get(7);
    ASSERT_NE(nullptr, nav);
    ASSERT_TRUE(nav->versionedMask);
    ASSERT_TRUE(NavQuerySystem::RequiresNavigation(7));
    const auto spawn = SceneSpawnSystem::DefaultSpawnFor(7);
    EXPECT_NEAR(134.8682403564453, spawn.x(), 1e-9);
    EXPECT_NEAR(56.667327880859375, spawn.y(), 1e-9);
    EXPECT_DOUBLE_EQ(0, spawn.z());
    // 灵禾渡双节共享导航关键地标（太极牌坊、西渡口栈桥、双粮仓西前场、西北农舍石阶、主木桥桥面、东主屋月台、东北水车坊门前、东渡口栈桥），服务端 Z-up 坐标。
    for (const auto& [x, y] : {std::pair{92.93441772460938, 41.08381271362305},
                               std::pair{155.2684783935547, 129.20150756835938},
                               std::pair{268.03646087646484, 55.53398132324219},
                               std::pair{307.1369171142578, 138.26828002929688},
                               std::pair{240.26947021484375, 170.00198364257812},
                               std::pair{270.8698272705078, 279.9365997314453},
                               std::pair{336.3205909729004, 250.46958923339844},
                               std::pair{173.68535995483398, 248.20289611816406}}) {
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
    // 原碧渊占位出生点 (58.5, 222.5, 0) 与河道水域在灵禾渡均不可走，进图应回落到新出生点。
    SetPosition(58.5, 222.5, 0);
    EXPECT_TRUE(SceneSpawnSystem::EnsureValidEnterLocation(player, scene));
    ExpectPosition(spawn);
    // 河道、乌篷船、粮仓木车、主桥南北护栏、东渡口凉亭及右/底/右下透明填充边必须全部阻挡。
    for (const auto& [x, y] : {std::pair{323.00376892089844, 164.3352508544922},
                               std::pair{156.40182495117188, 173.4020233154297},
                               std::pair{264.0697479248047, 70.83415985107422},
                               std::pair{248.76956939697266, 170.00198364257812},
                               std::pair{232.33604431152344, 170.00198364257812},
                               std::pair{184.16881561279297, 249.33624267578125},
                               std::pair{204.00238037109375, 344.0840148925781},
                               std::pair{-28.333663940429688, 170.00198364257812},
                               std::pair{-28.333663940429688, 344.0840148925781}}) {
        Location blocked, accepted;
        blocked.set_x(x); blocked.set_y(y);
        EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, blocked, accepted)) << x << ',' << y;
        EXPECT_FALSE(NavQuerySystem::ValidateMove(*nav, spawn, blocked, accepted)) << x << ',' << y;
    }
}

TEST_F(SceneSpawnTest, GuidengMarketLoadedMapRoutesReachBridgeAlleyArchwayAndBlockObstacles) {
    SelectScene(9);
    auto* nav = SceneNavManager::Instance().Get(9);
    ASSERT_NE(nullptr, nav);
    ASSERT_TRUE(nav->versionedMask);
    ASSERT_TRUE(NavQuerySystem::RequiresNavigation(9));
    const auto spawn = SceneSpawnSystem::DefaultSpawnFor(9);
    EXPECT_NEAR(62.96875, spawn.x(), 1e-9);
    EXPECT_NEAR(85.15625, spawn.y(), 1e-9);
    EXPECT_DOUBLE_EQ(0, spawn.z());
    for (const auto& [x, y] : {std::pair{24.8828125, 10.3515625},
                               std::pair{54.9609375, 57.03125},
                               std::pair{98.90625, 84.765625},
                               std::pair{73.7109375, 115.625},
                               std::pair{102.03125, 150.0},
                               std::pair{18.828125, 71.09375},
                               std::pair{32.890625, 127.34375}}) {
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
    SetPosition(58.5, 222.5, 0);
    EXPECT_TRUE(SceneSpawnSystem::EnsureValidEnterLocation(player, scene));
    ExpectPosition(spawn);
    for (const auto& [x, y] : {std::pair{41.484375, 111.71875},
                               std::pair{86.40625, 111.71875},
                               std::pair{46.5625, 125.0},
                               std::pair{26.25, 17.96875},
                               std::pair{6.71875, 80.0}}) {
        Location blocked, accepted;
        blocked.set_x(x); blocked.set_y(y);
        EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, blocked, accepted)) << x << ',' << y;
        EXPECT_FALSE(NavQuerySystem::ValidateMove(*nav, spawn, blocked, accepted)) << x << ',' << y;
    }
}

TEST_F(SceneSpawnTest, XuanyuanTombF1LoadedMapRoutesReachStairsTerracesAndBlockPitsAndProps) {
    SelectScene(10);
    auto* nav = SceneNavManager::Instance().Get(10);
    ASSERT_NE(nullptr, nav);
    ASSERT_TRUE(nav->versionedMask);
    ASSERT_TRUE(NavQuerySystem::RequiresNavigation(10));
    const auto spawn = SceneSpawnSystem::DefaultSpawnFor(10);
    EXPECT_NEAR(55.0, spawn.x(), 1e-9);
    EXPECT_NEAR(90.0, spawn.y(), 1e-9);
    EXPECT_DOUBLE_EQ(0, spawn.z());
    for (const auto& [x, y] : {std::pair{101.25, 71.6796875},
                               std::pair{92.265625, 107.421875},
                               std::pair{71.953125, 51.5625},
                               std::pair{76.0546875, 130.859375},
                               std::pair{68.828125, 137.5},
                               std::pair{56.71875, 21.875},
                               std::pair{37.578125, 56.640625},
                               std::pair{32.890625, 143.75}}) {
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
    // 旧占位碧渊水宫出生点 (58.5, 222.5, 0) 越界，进图应回落到新出生点 (55, 90, 0)。
    SetPosition(58.5, 222.5, 0);
    EXPECT_TRUE(SceneSpawnSystem::EnsureValidEnterLocation(player, scene));
    ExpectPosition(spawn);
    for (const auto& [x, y] : {std::pair{91.484375, 51.5625},
                               std::pair{66.875, 22.4609375},
                               std::pair{67.65625, 96.875},
                               std::pair{50.078125, 54.6875},
                               std::pair{47.734375, 119.53125},
                               std::pair{45.78125, 150.0},
                               std::pair{39.53125, 146.875},
                               std::pair{61.40625, 183.59375},
                               std::pair{4.375, 78.125}}) {
        Location blocked, accepted;
        blocked.set_x(x); blocked.set_y(y);
        EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, blocked, accepted)) << x << ',' << y;
        EXPECT_FALSE(NavQuerySystem::ValidateMove(*nav, spawn, blocked, accepted)) << x << ',' << y;
    }
}

TEST_F(SceneSpawnTest, Map19002LoadedMapRoutesReachObservatoryBridgesMarketWorkshopAndBlockWater) {
    SelectScene(19002);
    auto* nav = SceneNavManager::Instance().Get(19002);
    ASSERT_NE(nullptr, nav);
    ASSERT_TRUE(nav->versionedMask);
    ASSERT_TRUE(NavQuerySystem::RequiresNavigation(19002));
    const auto spawn = SceneSpawnSystem::DefaultSpawnFor(19002);
    EXPECT_NEAR(117.5, spawn.x(), 1e-9);
    EXPECT_NEAR(177.5, spawn.y(), 1e-9);
    EXPECT_DOUBLE_EQ(0, spawn.z());
    for (const auto& [x, y] : {std::pair{150.0, 175.78125},
                               std::pair{150.78125, 201.5625},
                               std::pair{123.4375, 259.375},
                               std::pair{116.015625, 129.6875},
                               std::pair{176.171875, 75.78125},
                               std::pair{120.3125, 40.625},
                               std::pair{95.3125, 46.09375},
                               std::pair{61.71875, 60.15625},
                               std::pair{21.875, 134.375},
                               std::pair{67.96875, 209.375}}) {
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
    SetPosition(5.46875, 132.8125, 0);
    EXPECT_TRUE(SceneSpawnSystem::EnsureValidEnterLocation(player, scene));
    ExpectPosition(spawn);
    for (const auto& [x, y] : {std::pair{170.3125, 210.9375},
                               std::pair{134.375, 219.53125},
                               std::pair{78.90625, 117.1875},
                               std::pair{37.890625, 37.5},
                               std::pair{57.8125, 232.421875},
                               std::pair{106.25, 273.4375},
                               std::pair{5.46875, 132.8125}}) {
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

TEST_F(SceneSpawnTest, Map10100LoadedMapRoutesReachStairsTaijiSwitchbackGatewayAndBlockChasmsAndProps) {
    SelectScene(10100);
    auto* nav = SceneNavManager::Instance().Get(10100);
    ASSERT_NE(nullptr, nav);
    ASSERT_TRUE(nav->versionedMask);
    ASSERT_TRUE(NavQuerySystem::RequiresNavigation(10100));
    const auto spawn = SceneSpawnSystem::DefaultSpawnFor(10100);
    EXPECT_NEAR(83.75, spawn.x(), 1e-9);
    EXPECT_NEAR(113.75, spawn.y(), 1e-9);
    EXPECT_DOUBLE_EQ(0, spawn.z());
    for (const auto& [x, y] : {std::pair{36.25, 34.25},
                               std::pair{30.25, 33.25},
                               std::pair{52.25, 7.25},
                               std::pair{45.25, 43.25},
                               std::pair{64.25, 56.25},
                               std::pair{106.25, 97.75},
                               std::pair{69.25, 146.75},
                               std::pair{58.75, 148.75},
                               std::pair{26.75, 82.25},
                               std::pair{80.25, 175.25}}) {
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
    SetPosition(7.75, 90.25, 0);
    EXPECT_TRUE(SceneSpawnSystem::EnsureValidEnterLocation(player, scene));
    ExpectPosition(spawn);
    for (const auto& [x, y] : {std::pair{33.25, 34.25},
                               std::pair{64.25, 44.25},
                               std::pair{83.75, 80.25},
                               std::pair{38.75, 78.25},
                               std::pair{32.75, 46.25},
                               std::pair{47.25, 42.75},
                               std::pair{68.75, 44.25},
                               std::pair{80.25, 96.25},
                               std::pair{50.75, 116.75},
                               std::pair{82.75, 171.25},
                               std::pair{80.25, 179.75},
                               std::pair{74.75, 191.25},
                               std::pair{7.75, 90.25}}) {
        Location blocked, accepted;
        blocked.set_x(x); blocked.set_y(y);
        EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, blocked, accepted)) << x << ',' << y;
        EXPECT_FALSE(NavQuerySystem::ValidateMove(*nav, spawn, blocked, accepted)) << x << ',' << y;
    }
    Location chasmGoal;
    chasmGoal.set_x(83.75); chasmGoal.set_y(80.25); chasmGoal.set_z(0.0);
    std::vector<Location> approach;
    ASSERT_TRUE(NavQuerySystem::FindApproachPath(*nav, spawn, chasmGoal, approach));
    ASSERT_GE(approach.size(), 2U);
    Location snappedEnd;
    EXPECT_TRUE(NavQuerySystem::SnapToMesh(*nav, approach.back(), snappedEnd));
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
        {11, 77.75, 93.75,
         {{95.75, 96.25}, {59.25, 21.25}, {54.25, 75.25}, {23.75, 73.25}, {56.75, 154.25}},
         {{102.75, 96.25}, {99.75, 115.75}, {68.25, 96.25}, {34.75, 70.25}, {61.25, 187.75}},
         {68.25, 96.25}},
        {12, 70.25, 80.25,
         {{197.75, 131.25}, {157.75, 66.25}, {123.75, 74.25}, {122.25, 109.25}, {61.25, 145.25}, {53.75, 133.75}, {10.75, 8.75}, {70.25, 227.25}},
         {{175.75, 33.75}, {117.75, 36.75}, {174.25, 146.75}, {114.25, 179.75}, {78.75, 158.25}, {35.75, 132.75}, {102.25, 237.75}},
         {114.25, 179.75}},
        {13, 174.5, 199.5,
         {{9.5, 20.5}, {127.5, 86.5}, {154.5, 172.5}, {184.5, 235.5}, {239.5, 86.5}, {261.5, 186.5}, {234.5, 209.5}},
         {{264.5, 64.5}, {238.5, 162.5}, {146.5, 70.5}, {127.5, 108.5}, {201.5, 267.5}, {94.5, 227.5}},
         {182.5, 102.5}},
        {14, 49.147705078125, 78.75,
         {{5.147705078125, 77.25}, {21.647705078125, 77.25}, {38.147705078125, 56.25}, {109.147705078125, 75.75}, {114.647705078125, 127.75}, {130.147705078125, 137.75}, {56.147705078125, 106.25}, {39.647705078125, 141.25}},
         {{129.147705078125, 78.75}, {82.647705078125, 124.25}, {17.647705078125, 66.25}, {100.647705078125, 132.25}, {72.147705078125, 154.25}},
         {100.647705078125, 132.25}},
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
        {16, 58.25, 100.25,
         {{36.25, 20.25}, {31.25, 58.25}, {76.25, 62.25}, {90.25, 37.25}, {111.25, 74.25}, {102.25, 93.25}, {104.25, 126.25}, {76.25, 138.25}, {28.25, 134.25}},
         {{16.25, 36.25}, {19.25, 124.25}, {35.25, 38.25}, {35.25, 77.25}, {112.25, 93.25}, {76.25, 156.25}, {60.25, 186.25}, {4.25, 100.25}},
         {112.25, 93.25}},
        {22, 58.25, 74.25,
         {{22.25, 88.25}, {43.25, 50.25}, {56.25, 16.25}, {64.25, 54.25}, {81.25, 88.25}, {102.25, 98.25}, {65.25, 108.25}, {82.25, 144.25}, {64.25, 160.25}, {42.25, 124.25}},
         {{80.25, 44.25}, {22.25, 68.25}, {88.25, 80.25}, {74.25, 94.25}, {56.25, 56.25}, {40.25, 76.25}, {64.25, 136.25}, {78.25, 136.25}, {60.25, 186.25}},
         {64.25, 136.25}},
        {23, 78.25, 58.25,
         {{122.25, 78.25}, {36.25, 88.25}, {48.25, 14.25}, {132.25, 108.25}, {136.25, 144.25}, {106.25, 118.25}, {76.25, 128.25}, {53.25, 102.25}, {67.25, 139.25}, {94.25, 148.25}},
         {{124.25, 28.25}, {82.25, 24.25}, {58.25, 16.25}, {54.25, 44.25}, {96.25, 62.25}, {28.25, 68.25}, {102.25, 132.25}, {80.25, 158.25}, {10.25, 80.25}},
         {96.25, 62.25}},
        {24, 86.25, 108.25,
         {{55.25, 55.25}, {45.25, 32.25}, {42.25, 62.25}, {48.25, 124.25}, {30.25, 174.25}, {150.25, 166.25}, {166.25, 184.25}, {138.25, 105.25}, {204.25, 134.25}, {232.25, 124.25}, {198.25, 56.25}},
         {{222.25, 54.25}, {204.25, 84.25}, {196.25, 136.25}, {160.25, 150.25}, {136.25, 34.25}, {90.25, 142.25}, {48.25, 148.25}, {24.25, 24.25}, {120.25, 196.25}, {0.25, 100.25}},
         {136.25, 34.25}},
        {8200, 62.25, 56.25,
         {{58.25, 19.25}, {98.25, 96.25}, {56.25, 86.25}, {60.25, 118.25}, {36.25, 48.25}, {22.25, 72.25}, {48.25, 140.25}, {55.25, 158.25}},
         {{60.25, 10.25}, {62.25, 27.25}, {86.25, 98.25}, {66.25, 90.25}, {70.25, 134.25}, {56.25, 134.25}, {62.25, 156.25}, {33.25, 70.25}, {60.25, 188.25}, {71.75, 65.25}, {32.75, 93.25}, {69.25, 115.75}, {54.75, 156.25}},
         {66.25, 90.25}},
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
        {26, 191.0, 137.5,
         {{177.25, 148.125}, {206.3125, 63.75}, {229.125, 52.5}, {56.625, 70.0}, {229.4375, 202.65625}, {246.0, 244.0625}, {204.4375, 254.6875}, {150.375, 234.0625}, {97.09375, 200.3125}, {70.6875, 241.875}},
         {{171.625, 65.625}, {179.125, 127.5}, {193.65625, 253.4375}, {67.875, 262.5}, {143.5, 285.625}, {15.375, 140.625}},
         {193.65625, 253.4375}},
        {1, 64.0, 150.0,
         {{132.5, 35.0}, {103.75, 40.0}, {96.0, 208.0}, {140.625, 273.75}, {70.625, 65.0}, {28.0, 240.0}, {21.0, 266.0}, {11.0, 131.0}, {20.0, 29.0}},
         {{96.0, 56.0}, {48.0, 32.0}, {103.75, 140.0}, {122.5, 208.0}, {120.0, 240.0}, {35.0, 144.0}, {72.0, 240.0}, {24.0, 53.125}},
         {72.0, 240.0}},
        {2000, 240.0, 248.0,
         {{356.0, 225.0}, {256.0, 80.0}, {224.0, 80.0}, {168.0, 164.0}, {126.0, 84.0}, {134.0, 50.0}, {84.0, 104.0}, {56.0, 256.0}},
         {{336.0, 64.0}, {272.0, 184.0}, {216.0, 168.0}, {96.0, 168.0}, {224.0, 32.0}, {184.0, 200.0}, {72.0, 56.0}, {72.0, 208.0}, {16.0, 160.0}},
         {216.0, 168.0}},
        {4000, 160.0, 112.0,
         {{246.0, 170.0}, {192.0, 72.0}, {192.0, 104.0}, {118.0, 168.0}, {80.0, 192.0}, {88.0, 104.0}, {80.0, 48.0}, {8.0, 114.0}, {24.0, 168.0}},
         {{240.0, 64.0}, {208.0, 160.0}, {160.0, 176.0}, {124.0, 104.0}, {200.0, 122.0}, {64.0, 88.0}, {24.0, 32.0}, {60.0, 208.0}},
         {124.0, 104.0}},
        {6000, 56.0, 60.0,
         {{86.0, 80.0}, {74.0, 40.0}, {72.0, 127.0}, {50.0, 80.0}, {40.0, 112.0}, {26.0, 80.0}, {19.0, 64.0}, {8.0, 18.0}},
         {{84.0, 20.0}, {64.0, 80.0}, {60.0, 104.0}, {40.0, 80.0}, {38.0, 96.0}, {10.0, 128.0}, {48.0, 4.0}, {48.0, 156.0}},
         {64.0, 80.0}},
        {11005, 80.0, 23.5,
         {{80.9815, 39.9547}, {133.9815, 80.4547}, {148.4815, 167.4547}, {80.9815, 163.4547}, {35.9815, 150.4547}, {151.9815, 271.9547}, {55.9815, 258.4547}, {42.9815, 258.9547}},
         {{189.9815, 146.4547}, {23.4815, 169.9547}, {119.9815, 166.4547}, {119.9815, 316.4547}},
         {119.9815, 166.4547}},
        {24000, -16.5, 5.5,
         {{60.5, -63.25}, {37.125, -38.5}, {11.0, 12.375}, {-19.25, 4.125}, {-50.875, 22.0}, {-64.625, 0.0}},
         {{55.0, -16.5}, {11.0, 33.0}, {22.0, -44.0}, {-33.0, -38.5}, {35.75, 33.0}, {-22.0, 44.0}, {-44.0, -60.5}, {72.875, 0.0}, {-72.875, 0.0}},
         {11.0, 33.0}},
        {27, 76.25, 82.5,
         {{15.0, 22.5}, {27.5, 45.0}, {32.5, 80.0}, {50.0, 77.5}, {117.5, 47.5}, {72.5, 117.5}, {92.5, 115.0}, {116.25, 116.25}},
         {{50.0, 55.0}, {50.0, 105.0}, {46.25, 62.5}, {46.25, 93.75}, {45.0, 32.5}, {100.0, 87.5}, {125.0, 121.25}, {80.0, 3.90625}},
         {100.0, 87.5}},
        {60000, 40.0, 70.0,
         {{42.5, 112.5}, {50.0, 130.0}, {35.0, 30.0}, {52.5, 68.75}, {62.5, 75.0}, {61.25, 100.0}, {77.5, 47.5}, {76.25, 106.25}, {97.5, 80.0}},
         {{75.0, 90.0}, {47.5, 87.5}, {80.0, 32.5}, {90.0, 52.5}, {80.0, 135.0}, {55.0, 25.0}, {77.5, 70.0}, {10.0, 70.0}, {25.0, 130.0}},
         {75.0, 90.0}},
        {23000, 66.0, 106.0,
         {{30.5, 64.5}, {61.5, 30.0}, {18.0, 144.0}, {68.0, 74.0}, {106.0, 35.5}, {212.0, 18.5}, {46.0, 125.0}, {77.0, 135.0}, {132.0, 88.0}, {118.5, 124.0}, {144.0, 112.5}, {152.0, 133.0}, {182.5, 72.0}, {184.0, 140.0}},
         {{6.0, 96.0}, {22.0, 93.5}, {110.0, 22.0}, {146.5, 62.0}, {96.0, 108.0}, {86.0, 155.0}, {200.0, 136.0}, {112.0, 184.0}, {1.0, 96.0}},
         {146.5, 62.0}},
        {11000, 76.0, 78.0,
         {{145.0, 16.0}, {135.0, 144.0}, {92.0, 42.0}, {93.0, 142.0}, {50.0, 174.0}, {27.0, 168.0}, {24.0, 24.0}, {38.0, 92.0}},
         {{156.0, 110.0}, {70.0, 200.0}, {128.0, 78.0}, {90.0, 108.0}, {104.0, 156.0}, {20.0, 72.0}, {80.0, 216.0}, {4.0, 110.0}},
         {90.0, 108.0}},
        {28, 56.0, 78.0,
         {{43.0, 12.0}, {22.5, 68.0}, {46.0, 114.0}, {72.0, 53.0}, {81.5, 68.0}, {62.0, 138.0}},
         {{44.0, 32.0}, {44.0, 66.0}, {82.0, 88.0}, {68.0, 88.0}, {32.0, 136.0}, {48.0, 152.0}, {6.0, 80.0}, {52.0, 56.0}, {84.0, 68.0}, {72.0, 70.0}, {48.0, 102.0}},
         {44.0, 66.0}},
        {1000, 13.000001953125008, -10.00000976562498,
         {{-33.0, -2.0}, {4.0, 118.0}, {2.0, 146.0}, {23.0, 102.0}, {82.0, -22.0}, {-58.0, -126.0}, {-86.0, -114.0}, {-18.0, -144.0}, {-30.0, 82.0}},
         {{-8.0, 0.0}, {0.0, -80.0}, {8.0, 60.0}, {52.0, -64.0}, {68.0, 36.0}, {-64.0, 4.0}, {-78.0, -72.0}, {97.0, 0.0}, {-97.0, 0.0}},
         {-8.0, 0.0}},
        {50001, 44.0, 68.0,
         {{12.0, 10.0}, {24.0, 26.0}, {72.5, 20.5}, {20.5, 113.0}, {70.0, 110.0}, {96.0, 102.0}, {74.0, 142.0}},
         {{100.0, 40.0}, {40.0, 146.0}, {8.0, 68.0}, {94.0, 122.0}, {64.0, 176.0}, {2.0, 80.0}},
         {94.0, 122.0}},
        {29, 88.0, 120.0,
         {{20.0, 104.0}, {36.0, 34.0}, {66.0, 92.0}, {138.0, 56.0}, {130.0, 156.0}, {154.0, 110.0}, {199.0, 110.0}, {214.0, 202.0}, {224.5, 242.0}},
         {{174.0, 102.0}, {120.0, 110.0}, {80.0, 88.0}, {224.5, 233.5}, {78.0, 168.0}, {212.0, 62.0}, {220.0, 24.0}, {128.0, 253.0}, {2.0, 128.0}},
         {174.0, 102.0}},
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
        {7001, 100.0, 72.0,
         {{148.75, 79.25}, {12.75, 15.25}, {42.75, 183.25}, {54.75, 95.25}, {128.75, 165.25}, {92.75, 27.25}},
         {{158.75, 1.25}, {2.75, 189.25}, {158.75, 161.25}, {2.75, 29.25}, {68.75, 109.25}, {150.75, 81.25}},
         {68.75, 109.25}},
        {8001, 50.0, 134.0,
         {{104.75, 105.25}, {60.75, 177.25}, {22.75, 105.25}, {60.75, 39.25}, {64.75, 129.25}, {58.75, 81.25}},
         {{158.75, 1.25}, {2.75, 221.25}, {158.75, 167.25}, {2.75, 55.25}, {98.75, 85.25}, {90.75, 221.25}},
         {98.75, 85.25}},
        {33009, 81.0, 78.0,
         {{120.75, 71.25}, {40.75, 133.25}, {46.75, 19.25}, {106.75, 135.25}, {60.75, 77.25}, {104.75, 25.25}},
         {{126.75, 1.25}, {2.75, 157.25}, {126.75, 129.25}, {2.75, 29.25}, {52.75, 93.25}, {112.75, 65.25}},
         {52.75, 93.25}},
        {41081, 52.0, 66.0,
         {{88.75, 81.25}, {34.75, 3.25}, {18.75, 69.25}, {52.75, 119.25}, {78.75, 31.25}, {56.75, 61.25}},
         {{94.75, 1.25}, {2.75, 125.25}, {94.75, 97.25}, {2.75, 29.25}, {38.75, 79.25}, {80.75, 49.25}},
         {38.75, 79.25}},
        {31, 13.578734, 65.489711,
         {{37.13579, 91.192109}, {48.760011, 114.838313}, {53.080512, 85.743206}, {58.944064, 56.236843}, {71.802709, 44.824989}, {85.690057, 73.406048}, {94.228201, 74.022903}},
         {{110.0, 4.0}, {110.0, 140.0}, {106.0, 72.0}, {58.0, 34.0}, {30.0, 24.0}, {26.0, 118.0}, {58.0, 118.0}, {-6.0, 72.0}},
         {106.0, 72.0}},
        {7000, 123.75, 110.25,
         {{45.75, 62.25}, {85.75, 85.25}, {148.75, 38.25}, {144.75, 72.25}, {199.75, 118.25}, {190.75, 173.25}, {166.75, 187.25}, {125.75, 208.25}, {105.75, 251.25}, {51.75, 185.25}, {47.75, 233.25}, {31.75, 136.25}},
         {{201.75, 45.25}, {211.75, 140.25}, {123.75, 36.25}, {80.75, 120.25}, {118.75, 192.25}, {165.75, 66.25}, {205.75, 175.25}, {78.75, 195.25}, {118.75, 145.25}, {123.75, 276.25}, {1.75, 130.25}},
         {118.75, 145.25}},
        {32, 16.5625, 7.875,
         {{45.6875, 12.375}, {26.625, 21.75}, {32.625, 32.375}, {38.875, 44.125}, {46.8125, 53.25}, {53.25, 67.5}, {56.375, 80.3125}, {57.125, 83.125}, {63.9375, 84.375}, {50.4375, 110.0}, {74.0, 115.3125}, {60.2875, 50.5}, {58.66625, 60.375}},
         {{37.9375, 59.9375}, {61.25, 33.8125}, {30.9375, 82.25}, {23.6875, 103.75}, {31.625, 19.5625}, {67.25, 87.625}, {59.8125, 82.6875}, {54.5725, 55.0625}, {45.0, 124.0}, {6.0, 60.0}},
         {37.9375, 59.9375}},
        {33, 27.421875, 16.25,
         {{50.828125, 23.3125}, {79.71875, 30.65625}, {98.578125, 36.46875}, {107.171875, 73.546875}, {98.265625, 92.203125}, {87.1875, 128.875}, {54.140625, 130.3125}, {57.765625, 114.15625}, {61.90625, 76.140625}, {28.140625, 72.203125}},
         {{74.125, 75.625}, {106.03125, 39.578125}, {108.734375, 104.0}, {69.46875, 111.984375}, {86.046875, 122.65625}, {69.265625, 11.078125}, {51.03125, 142.125}, {64.0, 155.0}, {7.5, 75.0}},
         {74.125, 75.625}},
        {34, 111.0, 167.5,
         {{220.0, 176.0}, {171.0, 181.0}, {168.0, 92.0}, {203.0, 62.0}, {134.0, 179.0}, {154.0, 244.0}, {195.0, 250.0}, {173.0, 280.0}, {104.0, 284.0}, {69.0, 286.0}, {56.0, 236.0}, {126.0, 132.0}, {88.0, 50.0}, {47.0, 58.0}, {137.0, 26.0}},
         {{186.5, 25.0}, {127.125, 200.0}, {80.25, 260.0}, {184.0, 105.0}, {166.0, 210.0}, {76.0, 170.0}, {92.0, 188.0}, {84.0, 300.0}, {130.0, 316.0}, {16.0, 156.5}},
         {127.125, 200.0}},
        {35, 101.75, 130.25,
         {{147.75, 130.25}, {126.75, 87.75}, {123.75, 164.75}, {46.25, 63.75}, {85.75, 87.25}, {150.75, 29.25}, {164.75, 25.75}, {170.25, 138.75}, {201.75, 116.75}, {192.75, 178.75}, {164.25, 188.25}, {126.75, 215.75}, {88.25, 257.75}, {54.75, 192.25}, {45.25, 227.25}, {28.25, 177.75}},
         {{200.25, 41.25}, {121.75, 36.75}, {186.25, 152.75}, {142.75, 247.25}, {80.75, 124.25}, {41.75, 247.25}, {130.25, 129.25}, {144.25, 100.25}, {143.75, 159.75}, {110.75, 159.75}, {160.25, 65.75}, {70.25, 42.75}, {216.25, 120.75}, {32.75, 170.75}, {123.75, 276.25}, {1.75, 130.25}},
         {130.25, 129.25}},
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

TEST_F(SceneSpawnTest, DedicatedMainCityGuiyuanNavigationIsIndependentOfBiyuan) {
    SelectScene(1);
    auto* nav1 = SceneNavManager::Instance().Get(1);
    auto* nav5 = SceneNavManager::Instance().Get(5);
    ASSERT_NE(nullptr, nav1);
    ASSERT_NE(nullptr, nav5);
    ASSERT_NE(nav5, nav1);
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
    SelectScene(4);
    const auto spawn = SceneSpawnSystem::DefaultSpawnFor(4);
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
    SelectScene(2);
    ASSERT_FALSE(tlsEcs.actorRegistry.any_of<Transform>(player));

    EXPECT_FALSE(SceneSpawnSystem::EnsureValidEnterLocation(player, scene));
    EXPECT_EQ(nullptr, tlsEcs.actorRegistry.try_get<Transform>(player));
}

} // namespace
