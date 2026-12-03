#include <gtest/gtest.h>

#include <chrono>
#include <filesystem>
#include <fstream>
#include <iomanip>
#include <sstream>
#include <string>

#include "config/node_config_manager.h"
#include "core/utils/encode/sha256.h"
#include "modules/scene/comp/scene_comp.h"
#include "player/system/player_scene.h"
#include "proto/scene/scene_info.pb.h"
#include "spatial/manager/scene_nav.h"
#include "spatial/system/navigation.h"
#include "spatial/system/nav_query.h"
#include "spatial/system/movement.h"
#include <limits>
#include "table/code/basescene_table.h"
#include "table/proto/tip/common_error_tip.pb.h"
#include "thread_context/ecs_context.h"

namespace {
namespace fs = std::filesystem;

class FestivalNavigationTest : public testing::Test {
protected:
    virtual uint32_t SceneId() const { return 3; }
    virtual std::string MapPath() const {
        return "data/scene_nav_bin/current_maps/village/yuexi-hd8x-20261128-v001";
    }
    virtual fs::path SourceFolder() const {
        return fs::path(GetDataRootDir()) / MapPath();
    }
    void SetUp() override {
        oldConfig = tlsNodeConfigManager.GetBaseDeployConfig();
        oldNav = std::move(SceneNavManager::Instance().sceneNav);
        // 从运行配置取真实已交付导航；每个失败用例只破坏自己的临时副本。
        const std::string mapPath = MapPath();
        source = SourceFolder();
        ASSERT_TRUE(fs::exists(source / "scene.bin")) << source.string();
        temporary = fs::temp_directory_path() / ("festival-nav-" + std::to_string(
            std::chrono::steady_clock::now().time_since_epoch().count()));
        folder = temporary / mapPath;
        fs::create_directories(folder);
        for (const char* name : {"scene.bin", "scene.bin.mask", "scene.bin.sha256"})
            fs::copy_file(source / name, folder / name);
        NavMask mask;
        ASSERT_TRUE(mask.Load((folder / "scene.bin.mask").string()));
        // 取实际安全格中心作为测试配置出生点，避免硬编码客户端像素坐标。
        bool found = false;
        for (int row=0;row<mask.rows && !found;++row) for(int col=0;col<mask.columns && !found;++col) {
            if (!mask.Cell(col,row)) continue;
            double x0,x1,z0,z1;
            ASSERT_TRUE(mask.CellBounds(col,row,x0,x1,z0,z1));
            spawn.set_x((z0+z1)/2); spawn.set_y((x0+x1)/2); spawn.set_z(0); found=true;
        }
        ASSERT_TRUE(found);
        BaseSceneTableData data;
        auto* row = data.add_data(); row->set_id(SceneId());
        row->set_nav_bin_file(mapPath + "/scene.bin");
        row->set_spawn_x(spawn.x()); row->set_spawn_y(spawn.y()); row->set_spawn_z(0);
        std::ofstream out(temporary / "basescene.pb", std::ios::binary);
        ASSERT_TRUE(data.SerializeToOstream(&out)); out.close();
        auto& config = tlsNodeConfigManager.GetBaseDeployConfig();
        config.set_data_root_directory(temporary.generic_string() + "/");
        config.set_table_data_directory(temporary.generic_string() + "/");
        config.set_table_data_format("binary");
        BaseSceneTableManager::Instance().Load();
    }
    void TearDown() override {
        SceneNavManager::Instance().sceneNav = std::move(oldNav);
        tlsNodeConfigManager.GetBaseDeployConfig() = oldConfig;
        BaseSceneTableManager::Instance().Load();
        if (!temporary.empty()) fs::remove_all(temporary);
    }
    void LoadAndExpectRejected() {
        NavigationSystem::LoadNavBins();
        EXPECT_EQ(nullptr, SceneNavManager::Instance().Get(SceneId()));
        EXPECT_TRUE(NavQuerySystem::RequiresNavigation(SceneId()));
        const auto scene = tlsEcs.sceneRegistry.create();
        tlsEcs.sceneRegistry.emplace<SceneInfoComp>(scene).set_scene_config_id(SceneId());
        EXPECT_EQ(kServiceUnavailable, PlayerSceneSystem::CheckEnterScene(Guid{42}, scene));
        const auto actor = tlsEcs.actorRegistry.create();
        tlsEcs.actorRegistry.emplace<SceneEntityComp>(actor).sceneEntity = scene;
        EXPECT_TRUE(NavQuerySystem::MissingRequiredNavigation(actor));
        auto* position = tlsEcs.actorRegistry.emplace<Transform>(actor).mutable_location();
        position->set_x(spawn.x()); position->set_y(spawn.y());
        const Vector3 target = *position;
        EXPECT_FALSE(MovementSystem::TeleportWithinScene(actor,target,Rotation(),kTeleportReasonTeamRegroup));
        tlsEcs.actorRegistry.destroy(actor);
        tlsEcs.sceneRegistry.destroy(scene);
    }
    BaseDeployConfig oldConfig;
    SceneNavMapComp oldNav;
    fs::path source, temporary, folder;
    Location spawn;
};

TEST_F(FestivalNavigationTest, MissingNavBinRejectsRegistrationAndEntry) {
    fs::remove(folder / "scene.bin"); LoadAndExpectRejected();
}
TEST_F(FestivalNavigationTest, FeetHeightToleranceNormalizesGroundButRejectsAirborneAndNaN) {
    NavigationSystem::LoadNavBins();
    auto* nav=SceneNavManager::Instance().Get(SceneId());
    ASSERT_NE(nullptr,nav);
    for(double feet : {-0.05,0.007,0.15}) {
        Location target=spawn,accepted; target.set_z(feet);
        EXPECT_TRUE(NavQuerySystem::ValidateMove(*nav,spawn,target,accepted));
        EXPECT_DOUBLE_EQ(0,accepted.z());
    }
    for(double height : {-0.201,0.201,std::numeric_limits<double>::quiet_NaN()}) {
        Location target=spawn,accepted; target.set_z(height);
        EXPECT_FALSE(NavQuerySystem::ValidateMove(*nav,spawn,target,accepted));
        EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav,target,accepted));
    }
}
TEST_F(FestivalNavigationTest, MissingExactMaskRejectsRegistrationAndEntry) {
    fs::remove(folder / "scene.bin.mask"); LoadAndExpectRejected();
}

class CurrentVillageNavigationTest : public FestivalNavigationTest {
protected:
    uint32_t SceneId() const override { return 3; }
    std::string MapPath() const override {
        return "data/scene_nav_bin/current_maps/village/yuexi-hd8x-20261128-v001";
    }
};

TEST_F(CurrentVillageNavigationTest, VersionedMapRegistersItsVerifiedExactMask) {
    NavigationSystem::LoadNavBins();
    ASSERT_TRUE(NavQuerySystem::RequiresNavigation(SceneId()));
    auto* nav = SceneNavManager::Instance().Get(SceneId());
    ASSERT_NE(nullptr, nav);
    EXPECT_TRUE(nav->strictMask);
    Location accepted;
    EXPECT_TRUE(NavQuerySystem::SnapToMesh(*nav, spawn, accepted));
}

TEST_F(CurrentVillageNavigationTest, MissingChecksumRejectsVersionedSceneBeforeEntry) {
    fs::remove(folder / "scene.bin.sha256");
    LoadAndExpectRejected();
}

class CurrentBiyuanNavigationTest : public FestivalNavigationTest {
protected:
    uint32_t SceneId() const override { return 5; }
    std::string MapPath() const override {
        return "data/scene_nav_bin/current_maps/biyuan-water-palace/biyuan-body-20261127-v2";
    }
    fs::path SourceFolder() const override {
        return fs::path(GetDataRootDir()) / MapPath();
    }
};

TEST_F(CurrentBiyuanNavigationTest, VersionedBiyuanBodyRegistersExactMaskAndRejectsPadding) {
    NavigationSystem::LoadNavBins();
    ASSERT_TRUE(NavQuerySystem::RequiresNavigation(SceneId()));
    auto* nav = SceneNavManager::Instance().Get(SceneId());
    ASSERT_NE(nullptr, nav);
    EXPECT_TRUE(nav->strictMask);
    EXPECT_TRUE(nav->versionedMask);
    EXPECT_EQ(320, nav->mask.columns);
    EXPECT_EQ(256, nav->mask.rows);
    EXPECT_DOUBLE_EQ(8.0, nav->mask.effectiveZ);
    EXPECT_DOUBLE_EQ(240.0, nav->mask.effectiveHeight);
    int count = 0;
    for (int row = 0; row < nav->mask.rows; ++row) {
        for (int col = 0; col < nav->mask.columns; ++col) {
            count += nav->mask.Cell(col, row) ? 1 : 0;
        }
    }
    EXPECT_EQ(9093, count);
    Location accepted;
    EXPECT_TRUE(NavQuerySystem::SnapToMesh(*nav, spawn, accepted));
    Location topPadding;
    topPadding.set_x(252.0); topPadding.set_y(160.0); topPadding.set_z(0.0);
    EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, topPadding, accepted));
    Location bottomPadding;
    bottomPadding.set_x(4.0); bottomPadding.set_y(160.0); bottomPadding.set_z(0.0);
    EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, bottomPadding, accepted));
}

TEST_F(CurrentBiyuanNavigationTest, MissingChecksumRejectsBiyuanBeforeEntry) {
    fs::remove(folder / "scene.bin.sha256");
    LoadAndExpectRejected();
}

class CurrentBajingNavigationTest : public FestivalNavigationTest {
protected:
    uint32_t SceneId() const override { return 2; }
    std::string MapPath() const override {
        return "data/scene_nav_bin/current_maps/island/bajing-continuous-20261127-v001";
    }
    fs::path SourceFolder() const override {
        return fs::path(GetDataRootDir()) / MapPath();
    }
};

TEST_F(CurrentBajingNavigationTest, VersionedBajingBodyRegistersExactMaskAndBlocksSea) {
    NavigationSystem::LoadNavBins();
    ASSERT_TRUE(NavQuerySystem::RequiresNavigation(SceneId()));
    auto* nav = SceneNavManager::Instance().Get(SceneId());
    ASSERT_NE(nullptr, nav);
    EXPECT_TRUE(nav->strictMask);
    EXPECT_TRUE(nav->versionedMask);
    EXPECT_EQ(587, nav->mask.columns);
    EXPECT_EQ(427, nav->mask.rows);
    int count = 0;
    for (int row = 0; row < nav->mask.rows; ++row) {
        for (int col = 0; col < nav->mask.columns; ++col) {
            count += nav->mask.Cell(col, row) ? 1 : 0;
        }
    }
    EXPECT_EQ(24016, count);
    Location accepted;
    EXPECT_TRUE(NavQuerySystem::SnapToMesh(*nav, spawn, accepted));
    Location westSea;
    westSea.set_x(198.33333333333334); westSea.set_y(-12.5); westSea.set_z(0.0);
    EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, westSea, accepted));
}

TEST_F(CurrentBajingNavigationTest, MissingChecksumRejectsBajingBeforeEntry) {
    fs::remove(folder / "scene.bin.sha256");
    LoadAndExpectRejected();
}

class CurrentQinglanNavigationTest : public FestivalNavigationTest {
protected:
    uint32_t SceneId() const override { return 4; }
    std::string MapPath() const override {
        return "data/scene_nav_bin/current_maps/qinglan-town/qinglan-20261127-v002";
    }
    fs::path SourceFolder() const override {
        return fs::path(GetDataRootDir()) / MapPath();
    }
};

TEST_F(CurrentQinglanNavigationTest, VersionedQinglanTownRegistersExactMaskAndBlocksPaddingAndRiver) {
    NavigationSystem::LoadNavBins();
    ASSERT_TRUE(NavQuerySystem::RequiresNavigation(SceneId()));
    auto* nav = SceneNavManager::Instance().Get(SceneId());
    ASSERT_NE(nullptr, nav);
    EXPECT_TRUE(nav->strictMask);
    EXPECT_TRUE(nav->versionedMask);
    EXPECT_EQ(308, nav->mask.columns);
    EXPECT_EQ(308, nav->mask.rows);
    EXPECT_DOUBLE_EQ(-95.197265625, nav->mask.effectiveZ);
    EXPECT_DOUBLE_EQ(190.39453125, nav->mask.effectiveHeight);
    int count = 0;
    for (int row = 0; row < nav->mask.rows; ++row) {
        for (int col = 0; col < nav->mask.columns; ++col) {
            count += nav->mask.Cell(col, row) ? 1 : 0;
        }
    }
    EXPECT_EQ(6389, count);
    Location accepted;
    EXPECT_TRUE(NavQuerySystem::SnapToMesh(*nav, spawn, accepted));
    Location topPadding;
    topPadding.set_x(123.921875); topPadding.set_y(0.0); topPadding.set_z(0.0);
    EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, topPadding, accepted));
    Location bottomPadding;
    bottomPadding.set_x(-124.22265625); bottomPadding.set_y(0.0); bottomPadding.set_z(0.0);
    EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, bottomPadding, accepted));
    Location river;
    river.set_x(-27.97265625); river.set_y(-17.14453125); river.set_z(0.0);
    EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, river, accepted));
}

TEST_F(CurrentQinglanNavigationTest, MissingChecksumRejectsQinglanBeforeEntry) {
    fs::remove(folder / "scene.bin.sha256");
    LoadAndExpectRejected();
}

class CurrentWaterwheelNavigationTest : public FestivalNavigationTest {
protected:
    uint32_t SceneId() const override { return 20000; }
    std::string MapPath() const override {
        return "data/scene_nav_bin/current_maps/waterwheel-courtyard/waterwheel-hd8-20261128";
    }
    fs::path SourceFolder() const override {
        return fs::path(GetDataRootDir()) / MapPath();
    }
};

TEST_F(CurrentWaterwheelNavigationTest, VersionedWaterwheelCourtyardRegistersExactMaskAndBlocksPaddingAndWaterfall) {
    NavigationSystem::LoadNavBins();
    ASSERT_TRUE(NavQuerySystem::RequiresNavigation(SceneId()));
    auto* nav = SceneNavManager::Instance().Get(SceneId());
    ASSERT_NE(nullptr, nav);
    EXPECT_TRUE(nav->strictMask);
    EXPECT_TRUE(nav->versionedMask);
    EXPECT_EQ(320, nav->mask.columns);
    EXPECT_EQ(320, nav->mask.rows);
    EXPECT_DOUBLE_EQ(0.0, nav->mask.effectiveX);
    EXPECT_DOUBLE_EQ(32.578125, nav->mask.effectiveZ);
    EXPECT_DOUBLE_EQ(297.1484375, nav->mask.effectiveWidth);
    EXPECT_DOUBLE_EQ(287.421875, nav->mask.effectiveHeight);
    int count = 0;
    for (int row = 0; row < nav->mask.rows; ++row) {
        for (int col = 0; col < nav->mask.columns; ++col) {
            count += nav->mask.Cell(col, row) ? 1 : 0;
        }
    }
    EXPECT_EQ(15357, count);
    Location accepted;
    EXPECT_TRUE(NavQuerySystem::SnapToMesh(*nav, spawn, accepted));
    Location rightPadding;
    rightPadding.set_x(160.0); rightPadding.set_y(308.0); rightPadding.set_z(0.0);
    EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, rightPadding, accepted));
    Location bottomPadding;
    bottomPadding.set_x(16.0); bottomPadding.set_y(160.0); bottomPadding.set_z(0.0);
    EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, bottomPadding, accepted));
    Location waterfall;
    waterfall.set_x(273.125); waterfall.set_y(22.65625); waterfall.set_z(0.0);
    EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, waterfall, accepted));
}

TEST_F(CurrentWaterwheelNavigationTest, MissingChecksumRejectsWaterwheelBeforeEntry) {
    fs::remove(folder / "scene.bin.sha256");
    LoadAndExpectRejected();
}

class CurrentCanglanHarborNavigationTest : public FestivalNavigationTest {
protected:
    uint32_t SceneId() const override { return 6; }
    std::string MapPath() const override {
        return "data/scene_nav_bin/current_maps/canglan-harbor/canglan-harbor-20261128-v001";
    }
    fs::path SourceFolder() const override {
        return fs::path(GetDataRootDir()) / MapPath();
    }
};

TEST_F(CurrentCanglanHarborNavigationTest, VersionedCanglanHarborRegistersExactMaskAndBlocksPaddingAndWater) {
    NavigationSystem::LoadNavBins();
    ASSERT_TRUE(NavQuerySystem::RequiresNavigation(SceneId()));
    auto* nav = SceneNavManager::Instance().Get(SceneId());
    ASSERT_NE(nullptr, nav);
    EXPECT_TRUE(nav->strictMask);
    EXPECT_TRUE(nav->versionedMask);
    EXPECT_EQ(247, nav->mask.columns);
    EXPECT_EQ(247, nav->mask.rows);
    EXPECT_DOUBLE_EQ(0.0, nav->mask.effectiveX);
    EXPECT_GE(nav->mask.effectiveZ, 0.0);
    EXPECT_LE(nav->mask.effectiveWidth, 320.0);
    EXPECT_LE(nav->mask.effectiveHeight, 320.0);
    int count = 0;
    for (int row = 0; row < nav->mask.rows; ++row) {
        for (int col = 0; col < nav->mask.columns; ++col) {
            count += nav->mask.Cell(col, row) ? 1 : 0;
        }
    }
    EXPECT_EQ(2429, count);
    Location accepted;
    EXPECT_TRUE(NavQuerySystem::SnapToMesh(*nav, spawn, accepted));
    Location rightPadding;
    rightPadding.set_x(256.84799844026566); rightPadding.set_y(331.99881315231323); rightPadding.set_z(0.0);
    EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, rightPadding, accepted));
    Location bottomPadding;
    bottomPadding.set_x(-15.60754930973053); bottomPadding.set_y(72.17365503311157); bottomPadding.set_z(0.0);
    EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, bottomPadding, accepted));
    Location lagoonWater;
    lagoonWater.set_x(159.99997509270906); lagoonWater.set_y(270.22177312672136); lagoonWater.set_z(0.0);
    EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, lagoonWater, accepted));
}

TEST_F(CurrentCanglanHarborNavigationTest, MissingChecksumRejectsCanglanHarborBeforeEntry) {
    fs::remove(folder / "scene.bin.sha256");
    LoadAndExpectRejected();
}

class CurrentSummitSnowNavigationTest : public FestivalNavigationTest {
protected:
    uint32_t SceneId() const override { return 18000; }
    std::string MapPath() const override {
        return "data/scene_nav_bin/current_maps/summit-snow/pc18000-summit-hd8-20261128";
    }
    fs::path SourceFolder() const override {
        return fs::path(GetDataRootDir()) / MapPath();
    }
};

TEST_F(CurrentSummitSnowNavigationTest, VersionedSummitSnowRegistersExactMaskAndBlocksPaddingWaterfallAndTable) {
    NavigationSystem::LoadNavBins();
    ASSERT_TRUE(NavQuerySystem::RequiresNavigation(SceneId()));
    auto* nav = SceneNavManager::Instance().Get(SceneId());
    ASSERT_NE(nullptr, nav);
    EXPECT_TRUE(nav->strictMask);
    EXPECT_TRUE(nav->versionedMask);
    EXPECT_EQ(320, nav->mask.columns);
    EXPECT_EQ(360, nav->mask.rows);
    EXPECT_DOUBLE_EQ(0.0, nav->mask.effectiveX);
    EXPECT_DOUBLE_EQ(6.484375, nav->mask.effectiveZ);
    EXPECT_DOUBLE_EQ(282.8125, nav->mask.effectiveWidth);
    EXPECT_DOUBLE_EQ(353.515625, nav->mask.effectiveHeight);
    int count = 0;
    for (int row = 0; row < nav->mask.rows; ++row) {
        for (int col = 0; col < nav->mask.columns; ++col) {
            count += nav->mask.Cell(col, row) ? 1 : 0;
        }
    }
    EXPECT_EQ(12464, count);
    Location accepted;
    EXPECT_TRUE(NavQuerySystem::SnapToMesh(*nav, spawn, accepted));
    Location rightPadding;
    rightPadding.set_x(184.21875); rightPadding.set_y(300.78125); rightPadding.set_z(0.0);
    EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, rightPadding, accepted));
    Location bottomPadding;
    bottomPadding.set_x(3.359375); bottomPadding.set_y(140.625); bottomPadding.set_z(0.0);
    EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, bottomPadding, accepted));
    Location midAutumnTable;
    midAutumnTable.set_x(268.59375); midAutumnTable.set_y(182.8125); midAutumnTable.set_z(0.0);
    EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, midAutumnTable, accepted));
    Location guardianPool;
    guardianPool.set_x(58.4375); guardianPool.set_y(203.125); guardianPool.set_z(0.0);
    EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, guardianPool, accepted));
    // 起点落在 Recast 45° 内部共边上的格心时，向西北两侧单格移动不得被 Detour 首步 t=0 误挡。
    Location onSharedEdge, stepWest, stepNorth;
    onSharedEdge.set_x(275.5); onSharedEdge.set_y(125.5); onSharedEdge.set_z(0.0);
    stepWest.set_x(275.5); stepWest.set_y(124.5); stepWest.set_z(0.0);
    stepNorth.set_x(276.5); stepNorth.set_y(125.5); stepNorth.set_z(0.0);
    EXPECT_TRUE(NavQuerySystem::ValidateMove(*nav, onSharedEdge, stepWest, accepted));
    EXPECT_TRUE(NavQuerySystem::ValidateMove(*nav, onSharedEdge, stepNorth, accepted));
}

TEST_F(CurrentSummitSnowNavigationTest, MissingChecksumRejectsSummitSnowBeforeEntry) {
    fs::remove(folder / "scene.bin.sha256");
    LoadAndExpectRejected();
}

class CurrentYunxiaoPalaceNavigationTest : public FestivalNavigationTest {
protected:
    uint32_t SceneId() const override { return 8; }
    std::string MapPath() const override {
        return "data/scene_nav_bin/current_maps/yunxiao-palace/yunxiao-palace-20261128-v001";
    }
    fs::path SourceFolder() const override {
        return fs::path(GetDataRootDir()) / MapPath();
    }
};

TEST_F(CurrentYunxiaoPalaceNavigationTest, VersionedYunxiaoPalaceRegistersExactMaskAndBlocksChasmWaterAndProps) {
    NavigationSystem::LoadNavBins();
    ASSERT_TRUE(NavQuerySystem::RequiresNavigation(SceneId()));
    auto* nav = SceneNavManager::Instance().Get(SceneId());
    ASSERT_NE(nullptr, nav);
    EXPECT_TRUE(nav->strictMask);
    EXPECT_TRUE(nav->versionedMask);
    EXPECT_EQ(384, nav->mask.columns);
    EXPECT_EQ(384, nav->mask.rows);
    EXPECT_DOUBLE_EQ(0.0, nav->mask.effectiveX);
    EXPECT_DOUBLE_EQ(0.0, nav->mask.effectiveZ);
    EXPECT_DOUBLE_EQ(192.0, nav->mask.effectiveWidth);
    EXPECT_DOUBLE_EQ(192.0, nav->mask.effectiveHeight);
    int count = 0;
    for (int row = 0; row < nav->mask.rows; ++row) {
        for (int col = 0; col < nav->mask.columns; ++col) {
            count += nav->mask.Cell(col, row) ? 1 : 0;
        }
    }
    EXPECT_EQ(13964, count);
    Location accepted;
    EXPECT_TRUE(NavQuerySystem::SnapToMesh(*nav, spawn, accepted));
    Location chasmMid;
    chasmMid.set_x(104.5); chasmMid.set_y(100.0); chasmMid.set_z(0.0);
    EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, chasmMid, accepted));
    Location lotusWater;
    lotusWater.set_x(150.0); lotusWater.set_y(62.0); lotusWater.set_z(0.0);
    EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, lotusWater, accepted));
    Location incenseBurner;
    incenseBurner.set_x(153.0); incenseBurner.set_y(147.5); incenseBurner.set_z(0.0);
    EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, incenseBurner, accepted));
    Location festivalProps;
    festivalProps.set_x(156.0); festivalProps.set_y(169.0); festivalProps.set_z(0.0);
    EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, festivalProps, accepted));
}

TEST_F(CurrentYunxiaoPalaceNavigationTest, MissingChecksumRejectsYunxiaoPalaceBeforeEntry) {
    fs::remove(folder / "scene.bin.sha256");
    LoadAndExpectRejected();
}

class CurrentLingheFerryNavigationTest : public FestivalNavigationTest {
protected:
    uint32_t SceneId() const override { return 7; }
    std::string MapPath() const override {
        return "data/scene_nav_bin/current_maps/linghe-ferry/linghe-ferry-20261128-v001";
    }
    fs::path SourceFolder() const override {
        return fs::path(GetDataRootDir()) / MapPath();
    }
};

TEST_F(CurrentLingheFerryNavigationTest, VersionedLingheFerryRegistersExactMaskAndBlocksPaddingWaterAndBoat) {
    NavigationSystem::LoadNavBins();
    ASSERT_TRUE(NavQuerySystem::RequiresNavigation(SceneId()));
    auto* nav = SceneNavManager::Instance().Get(SceneId());
    ASSERT_NE(nullptr, nav);
    EXPECT_TRUE(nav->strictMask);
    EXPECT_TRUE(nav->versionedMask);
    EXPECT_EQ(233, nav->mask.columns);
    EXPECT_EQ(310, nav->mask.rows);
    EXPECT_DOUBLE_EQ(0.0, nav->mask.effectiveX);
    EXPECT_DOUBLE_EQ(0.0, nav->mask.effectiveZ);
    EXPECT_DOUBLE_EQ(340.00396728515625, nav->mask.effectiveWidth);
    EXPECT_DOUBLE_EQ(408.0047607421875, nav->mask.effectiveHeight);
    int count = 0;
    for (int row = 0; row < nav->mask.rows; ++row) {
        for (int col = 0; col < nav->mask.columns; ++col) {
            count += nav->mask.Cell(col, row) ? 1 : 0;
        }
    }
    EXPECT_EQ(4580, count);
    Location accepted;
    EXPECT_TRUE(NavQuerySystem::SnapToMesh(*nav, spawn, accepted));
    Location rightPadding;
    rightPadding.set_x(204.00238037109375); rightPadding.set_y(344.0840148925781); rightPadding.set_z(0.0);
    EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, rightPadding, accepted));
    Location bottomPadding;
    bottomPadding.set_x(-28.333663940429688); bottomPadding.set_y(170.00198364257812); bottomPadding.set_z(0.0);
    EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, bottomPadding, accepted));
    Location cornerPadding;
    cornerPadding.set_x(-28.333663940429688); cornerPadding.set_y(344.0840148925781); cornerPadding.set_z(0.0);
    EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, cornerPadding, accepted));
    Location riverWater;
    riverWater.set_x(323.00376892089844); riverWater.set_y(164.3352508544922); riverWater.set_z(0.0);
    EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, riverWater, accepted));
    Location mooredBoat;
    mooredBoat.set_x(156.40182495117188); mooredBoat.set_y(173.4020233154297); mooredBoat.set_z(0.0);
    EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, mooredBoat, accepted));
}

TEST_F(CurrentLingheFerryNavigationTest, MissingChecksumRejectsLingheFerryBeforeEntry) {
    fs::remove(folder / "scene.bin.sha256");
    LoadAndExpectRejected();
}

class CurrentGuidengMarketNavigationTest : public FestivalNavigationTest {
protected:
    uint32_t SceneId() const override { return 9; }
    std::string MapPath() const override {
        return "data/scene_nav_bin/current_maps/guideng-market/guideng-market-20261128-v001";
    }
    fs::path SourceFolder() const override {
        return fs::path(GetDataRootDir()) / MapPath();
    }
};

TEST_F(CurrentGuidengMarketNavigationTest, VersionedGuidengMarketRegistersExactMaskAndBlocksHandcartPaddingAndShops) {
    NavigationSystem::LoadNavBins();
    ASSERT_TRUE(NavQuerySystem::RequiresNavigation(SceneId()));
    auto* nav = SceneNavManager::Instance().Get(SceneId());
    ASSERT_NE(nullptr, nav);
    EXPECT_TRUE(nav->strictMask);
    EXPECT_TRUE(nav->versionedMask);
    EXPECT_EQ(160, nav->mask.columns);
    EXPECT_EQ(120, nav->mask.rows);
    EXPECT_DOUBLE_EQ(0.0, nav->mask.effectiveX);
    EXPECT_DOUBLE_EQ(13.3203125, nav->mask.effectiveZ);
    EXPECT_DOUBLE_EQ(160.0, nav->mask.effectiveWidth);
    EXPECT_DOUBLE_EQ(106.6796875, nav->mask.effectiveHeight);
    int count = 0;
    for (int row = 0; row < nav->mask.rows; ++row) {
        for (int col = 0; col < nav->mask.columns; ++col) {
            count += nav->mask.Cell(col, row) ? 1 : 0;
        }
    }
    EXPECT_EQ(2104, count);
    Location accepted;
    EXPECT_TRUE(NavQuerySystem::SnapToMesh(*nav, spawn, accepted));
    Location handcart;
    handcart.set_x(41.484375); handcart.set_y(111.71875); handcart.set_z(0.0);
    EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, handcart, accepted));
    Location teaHouseEdit;
    teaHouseEdit.set_x(86.40625); teaHouseEdit.set_y(111.71875); teaHouseEdit.set_z(0.0);
    EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, teaHouseEdit, accepted));
    Location bottomPadding;
    bottomPadding.set_x(6.71875); bottomPadding.set_y(80.0); bottomPadding.set_z(0.0);
    EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, bottomPadding, accepted));
}

TEST_F(CurrentGuidengMarketNavigationTest, MissingChecksumRejectsGuidengMarketBeforeEntry) {
    fs::remove(folder / "scene.bin.sha256");
    LoadAndExpectRejected();
}

class CurrentMap19003NavigationTest : public FestivalNavigationTest {
protected:
    uint32_t SceneId() const override { return 19003; }
    std::string MapPath() const override {
        return "data/scene_nav_bin/current_maps/map19003/pc19003-hd8-20261128";
    }
    fs::path SourceFolder() const override {
        return fs::path(GetDataRootDir()) / MapPath();
    }
};

TEST_F(CurrentMap19003NavigationTest, VersionedMap19003RegistersExactMaskAndBlocksPaddingCanalAndSeasonalProps) {
    NavigationSystem::LoadNavBins();
    ASSERT_TRUE(NavQuerySystem::RequiresNavigation(SceneId()));
    auto* nav = SceneNavManager::Instance().Get(SceneId());
    ASSERT_NE(nullptr, nav);
    EXPECT_TRUE(nav->strictMask);
    EXPECT_TRUE(nav->versionedMask);
    EXPECT_EQ(240, nav->mask.columns);
    EXPECT_EQ(120, nav->mask.rows);
    EXPECT_DOUBLE_EQ(0.0, nav->mask.effectiveX);
    EXPECT_DOUBLE_EQ(0.46875, nav->mask.effectiveZ);
    EXPECT_DOUBLE_EQ(212.5, nav->mask.effectiveWidth);
    EXPECT_DOUBLE_EQ(119.53125, nav->mask.effectiveHeight);
    int count = 0;
    for (int row = 0; row < nav->mask.rows; ++row) {
        for (int col = 0; col < nav->mask.columns; ++col) {
            count += nav->mask.Cell(col, row) ? 1 : 0;
        }
    }
    EXPECT_EQ(6136, count);
    Location accepted;
    EXPECT_TRUE(NavQuerySystem::SnapToMesh(*nav, spawn, accepted));
    Location rightPadding;
    rightPadding.set_x(61.40625); rightPadding.set_y(226.5625); rightPadding.set_z(0.0);
    EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, rightPadding, accepted));
    Location bottomPadding;
    bottomPadding.set_x(0.234375); bottomPadding.set_y(105.46875); bottomPadding.set_z(0.0);
    EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, bottomPadding, accepted));
    Location canalWater;
    canalWater.set_x(91.09375); canalWater.set_y(100.0); canalWater.set_z(0.0);
    EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, canalWater, accepted));
    Location seasonalTable;
    seasonalTable.set_x(65.3125); seasonalTable.set_y(157.03125); seasonalTable.set_z(0.0);
    EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, seasonalTable, accepted));
}

TEST_F(CurrentMap19003NavigationTest, MissingChecksumRejectsMap19003BeforeEntry) {
    fs::remove(folder / "scene.bin.sha256");
    LoadAndExpectRejected();
}

class CurrentXuanyuanTombF1NavigationTest : public FestivalNavigationTest {
protected:
    uint32_t SceneId() const override { return 10; }
    std::string MapPath() const override {
        return "data/scene_nav_bin/current_maps/xuanyuan-tomb-f1/xuanyuan-tomb-f1-20261128-v001";
    }
    fs::path SourceFolder() const override {
        return fs::path(GetDataRootDir()) / MapPath();
    }
};

TEST_F(CurrentXuanyuanTombF1NavigationTest, VersionedXuanyuanTombF1RegistersExactMaskAndBlocksPitsFossilPropsAndPadding) {
    NavigationSystem::LoadNavBins();
    ASSERT_TRUE(NavQuerySystem::RequiresNavigation(SceneId()));
    auto* nav = SceneNavManager::Instance().Get(SceneId());
    ASSERT_NE(nullptr, nav);
    EXPECT_TRUE(nav->strictMask);
    EXPECT_TRUE(nav->versionedMask);
    EXPECT_EQ(400, nav->mask.columns);
    EXPECT_EQ(240, nav->mask.rows);
    EXPECT_DOUBLE_EQ(0.0, nav->mask.effectiveX);
    EXPECT_DOUBLE_EQ(8.9453125, nav->mask.effectiveZ);
    EXPECT_DOUBLE_EQ(172.9296875, nav->mask.effectiveWidth);
    EXPECT_DOUBLE_EQ(111.0546875, nav->mask.effectiveHeight);
    int count = 0;
    for (int row = 0; row < nav->mask.rows; ++row) {
        for (int col = 0; col < nav->mask.columns; ++col) {
            count += nav->mask.Cell(col, row) ? 1 : 0;
        }
    }
    EXPECT_EQ(15139, count);
    Location accepted;
    EXPECT_TRUE(NavQuerySystem::SnapToMesh(*nav, spawn, accepted));
    for (const auto& [x, y] : {std::pair{91.484375, 51.5625},
                               std::pair{66.875, 22.4609375},
                               std::pair{67.65625, 96.875},
                               std::pair{50.078125, 54.6875},
                               std::pair{47.734375, 119.53125},
                               std::pair{45.78125, 150.0},
                               std::pair{39.53125, 146.875},
                               std::pair{61.40625, 183.59375},
                               std::pair{4.375, 78.125}}) {
        Location blocked;
        blocked.set_x(x); blocked.set_y(y); blocked.set_z(0.0);
        EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, blocked, accepted)) << x << ',' << y;
    }
}

TEST_F(CurrentXuanyuanTombF1NavigationTest, MissingChecksumRejectsXuanyuanTombF1BeforeEntry) {
    fs::remove(folder / "scene.bin.sha256");
    LoadAndExpectRejected();
}

class CurrentMap19002NavigationTest : public FestivalNavigationTest {
protected:
    uint32_t SceneId() const override { return 19002; }
    std::string MapPath() const override {
        return "data/scene_nav_bin/current_maps/map19002/pc19002-hd8-20261128";
    }
    fs::path SourceFolder() const override {
        return fs::path(GetDataRootDir()) / MapPath();
    }
};

TEST_F(CurrentMap19002NavigationTest, VersionedMap19002RegistersExactMaskAndBlocksWaterBuildingsWellAndPadding) {
    NavigationSystem::LoadNavBins();
    ASSERT_TRUE(NavQuerySystem::RequiresNavigation(SceneId()));
    auto* nav = SceneNavManager::Instance().Get(SceneId());
    ASSERT_NE(nullptr, nav);
    EXPECT_TRUE(nav->strictMask);
    EXPECT_TRUE(nav->versionedMask);
    EXPECT_EQ(280, nav->mask.columns);
    EXPECT_EQ(200, nav->mask.rows);
    EXPECT_DOUBLE_EQ(0.0, nav->mask.effectiveX);
    EXPECT_DOUBLE_EQ(12.5, nav->mask.effectiveZ);
    EXPECT_DOUBLE_EQ(265.625, nav->mask.effectiveWidth);
    EXPECT_DOUBLE_EQ(187.5, nav->mask.effectiveHeight);
    int count = 0;
    for (int row = 0; row < nav->mask.rows; ++row) {
        for (int col = 0; col < nav->mask.columns; ++col) {
            count += nav->mask.Cell(col, row) ? 1 : 0;
        }
    }
    EXPECT_EQ(6337, count);
    Location accepted;
    EXPECT_TRUE(NavQuerySystem::SnapToMesh(*nav, spawn, accepted));
    for (const auto& [x, y] : {std::pair{170.3125, 210.9375},
                               std::pair{134.375, 219.53125},
                               std::pair{78.90625, 117.1875},
                               std::pair{37.890625, 37.5},
                               std::pair{57.8125, 232.421875},
                               std::pair{106.25, 273.4375},
                               std::pair{5.46875, 132.8125}}) {
        Location blocked;
        blocked.set_x(x); blocked.set_y(y); blocked.set_z(0.0);
        EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, blocked, accepted)) << x << ',' << y;
    }
}

TEST_F(CurrentMap19002NavigationTest, MissingChecksumRejectsMap19002BeforeEntry) {
    fs::remove(folder / "scene.bin.sha256");
    LoadAndExpectRejected();
}

class CurrentMap08100NavigationTest : public FestivalNavigationTest {
protected:
    uint32_t SceneId() const override { return 8100; }
    std::string MapPath() const override {
        return "data/scene_nav_bin/current_maps/map08100/pc08100-hd8-20261128";
    }
    fs::path SourceFolder() const override {
        return fs::path(GetDataRootDir()) / MapPath();
    }
};

TEST_F(CurrentMap08100NavigationTest, VersionedMap08100RegistersExactMaskAndBlocksPlinthsAltarTrenchesAndPadding) {
    NavigationSystem::LoadNavBins();
    ASSERT_TRUE(NavQuerySystem::RequiresNavigation(SceneId()));
    auto* nav = SceneNavManager::Instance().Get(SceneId());
    ASSERT_NE(nullptr, nav);
    EXPECT_TRUE(nav->strictMask);
    EXPECT_TRUE(nav->versionedMask);
    EXPECT_EQ(400, nav->mask.columns);
    EXPECT_EQ(240, nav->mask.rows);
    EXPECT_DOUBLE_EQ(13.3984375, nav->mask.effectiveX);
    EXPECT_DOUBLE_EQ(4.453125, nav->mask.effectiveZ);
    EXPECT_DOUBLE_EQ(173.1640625, nav->mask.effectiveWidth);
    EXPECT_DOUBLE_EQ(111.1328125, nav->mask.effectiveHeight);
    int count = 0;
    for (int row = 0; row < nav->mask.rows; ++row) {
        for (int col = 0; col < nav->mask.columns; ++col) {
            count += nav->mask.Cell(col, row) ? 1 : 0;
        }
    }
    EXPECT_EQ(16892, count);
    Location accepted;
    EXPECT_TRUE(NavQuerySystem::SnapToMesh(*nav, spawn, accepted));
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
        Location blocked;
        blocked.set_x(x); blocked.set_y(y); blocked.set_z(0.0);
        EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, blocked, accepted)) << x << ',' << y;
    }
}

TEST_F(CurrentMap08100NavigationTest, MissingChecksumRejectsMap08100BeforeEntry) {
    fs::remove(folder / "scene.bin.sha256");
    LoadAndExpectRejected();
}

class CurrentMap10100NavigationTest : public FestivalNavigationTest {
protected:
    uint32_t SceneId() const override { return 10100; }
    std::string MapPath() const override {
        return "data/scene_nav_bin/current_maps/map10100/pc10100-hd8-20261128";
    }
    fs::path SourceFolder() const override {
        return fs::path(GetDataRootDir()) / MapPath();
    }
};

TEST_F(CurrentMap10100NavigationTest, VersionedMap10100RegistersExactMaskAndBlocksStairsChasmsPropsAndPadding) {
    NavigationSystem::LoadNavBins();
    ASSERT_TRUE(NavQuerySystem::RequiresNavigation(SceneId()));
    auto* nav = SceneNavManager::Instance().Get(SceneId());
    ASSERT_NE(nullptr, nav);
    EXPECT_TRUE(nav->strictMask);
    EXPECT_TRUE(nav->versionedMask);
    EXPECT_EQ(400, nav->mask.columns);
    EXPECT_EQ(240, nav->mask.rows);
    EXPECT_DOUBLE_EQ(0.0, nav->mask.effectiveX);
    EXPECT_DOUBLE_EQ(15.234375, nav->mask.effectiveZ);
    EXPECT_DOUBLE_EQ(183.3203125, nav->mask.effectiveWidth);
    EXPECT_DOUBLE_EQ(104.765625, nav->mask.effectiveHeight);
    int count = 0;
    for (int row = 0; row < nav->mask.rows; ++row) {
        for (int col = 0; col < nav->mask.columns; ++col) {
            count += nav->mask.Cell(col, row) ? 1 : 0;
        }
    }
    EXPECT_EQ(7531, count);
    Location accepted;
    EXPECT_TRUE(NavQuerySystem::SnapToMesh(*nav, spawn, accepted));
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
        Location blocked;
        blocked.set_x(x); blocked.set_y(y); blocked.set_z(0.0);
        EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, blocked, accepted)) << x << ',' << y;
    }
}

TEST_F(CurrentMap10100NavigationTest, MissingChecksumRejectsMap10100BeforeEntry) {
    fs::remove(folder / "scene.bin.sha256");
    LoadAndExpectRejected();
}

struct Batch20261129NavSpec {
    uint32_t sceneId;
    std::string_view mapPath;
    int columns;
    int rows;
    int walkableCells;
    double effX;
    double effZ;
    double effW;
    double effH;
    double blockedX;
    double blockedY;
};

class Batch20261129CurrentMapNavigationTest
    : public FestivalNavigationTest,
      public ::testing::WithParamInterface<Batch20261129NavSpec> {
protected:
    uint32_t SceneId() const override { return GetParam().sceneId; }
    std::string MapPath() const override { return std::string(GetParam().mapPath); }
    fs::path SourceFolder() const override { return fs::path(GetDataRootDir()) / MapPath(); }
};

TEST_P(Batch20261129CurrentMapNavigationTest, RegistersExactMaskAndRejectsBlockedPoint) {
    const auto& spec = GetParam();
    NavigationSystem::LoadNavBins();
    ASSERT_TRUE(NavQuerySystem::RequiresNavigation(SceneId()));
    auto* nav = SceneNavManager::Instance().Get(SceneId());
    ASSERT_NE(nullptr, nav);
    EXPECT_TRUE(nav->strictMask);
    EXPECT_TRUE(nav->versionedMask);
    EXPECT_EQ(spec.columns, nav->mask.columns);
    EXPECT_EQ(spec.rows, nav->mask.rows);
    EXPECT_NEAR(spec.effX, nav->mask.effectiveX, 1e-6);
    EXPECT_NEAR(spec.effZ, nav->mask.effectiveZ, 1e-6);
    EXPECT_NEAR(spec.effW, nav->mask.effectiveWidth, 1e-6);
    EXPECT_NEAR(spec.effH, nav->mask.effectiveHeight, 1e-6);
    int count = 0;
    for (int row = 0; row < nav->mask.rows; ++row) {
        for (int col = 0; col < nav->mask.columns; ++col) {
            count += nav->mask.Cell(col, row) ? 1 : 0;
        }
    }
    EXPECT_EQ(spec.walkableCells, count);
    Location accepted, blocked;
    EXPECT_TRUE(NavQuerySystem::SnapToMesh(*nav, spawn, accepted));
    blocked.set_x(spec.blockedX); blocked.set_y(spec.blockedY); blocked.set_z(0.0);
    EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, blocked, accepted));
}

TEST_P(Batch20261129CurrentMapNavigationTest, MissingChecksumRejectsBeforeEntry) {
    fs::remove(folder / "scene.bin.sha256");
    LoadAndExpectRejected();
}

INSTANTIATE_TEST_SUITE_P(
    Batch20261129Maps,
    Batch20261129CurrentMapNavigationTest,
    ::testing::Values(
        Batch20261129NavSpec{11, "data/scene_nav_bin/current_maps/xuanyuan-tomb-f2/xuanyuan-tomb-f2-20261128-v001", 400, 240, 14389, 0.0, 11.484375, 177.03125, 108.515625, 61.25, 187.75},
        Batch20261129NavSpec{12, "data/scene_nav_bin/current_maps/hefeng-water-pavilion/hefeng-water-pavilion-20261128-v002", 480, 400, 17135, 0.0, 5.625, 234.375, 194.375, 102.25, 237.75},
        Batch20261129NavSpec{13, "data/scene_nav_bin/current_maps/xuanchao-marsh/xuanchao-marsh-20261128-v001", 300, 300, 9241, 0.0, 0.0, 300.0, 300.0, 94.5, 227.5},
        Batch20261129NavSpec{14, "data/scene_nav_bin/current_maps/tingzhu-village/tingzhu-village-20261128-v001", 319, 319, 13600, 0.0, 0.0, 150.0, 150.0, 72.147705078125, 154.25},
        Batch20261129NavSpec{15, "data/scene_nav_bin/current_maps/yunyin-estate/yunyin-estate-20261128-v001", 512, 256, 20563, 0.0, 6.5, 216.0, 121.5, 64.25, 232.25},
        Batch20261129NavSpec{16, "data/scene_nav_bin/current_maps/palace-gallery/palace-gallery-20261129-v001", 400, 240, 42365, 0.0, 8.28125, 171.875, 111.71875, 60.25, 186.25},
        Batch20261129NavSpec{22, "data/scene_nav_bin/current_maps/xuanyuan-tomb-f3/xuanyuan-tomb-f3-20261128-v003", 400, 240, 19269, 0.0, 8.3984375, 172.1484375, 111.6015625, 60.25, 186.25},
        Batch20261129NavSpec{23, "data/scene_nav_bin/current_maps/beihai-beach/beihai-beach-20261128-v001", 320, 320, 24925, 0.0, 19.375, 156.25, 140.625, 80.25, 158.25},
        Batch20261129NavSpec{24, "data/scene_nav_bin/current_maps/wuming-town/wuming-town-20261128-hd8", 400, 480, 28140, 0.0, 0.05859375, 191.953125, 239.94140625, 120.25, 196.25},
        Batch20261129NavSpec{8000, "data/scene_nav_bin/current_maps/map08000/pc08000-taiji-20261129-v001", 384, 288, 41904, 0.0, 0.0, 192.0, 144.0, 95.25, 132.25},
        Batch20261129NavSpec{8200, "data/scene_nav_bin/current_maps/map08200/pc08200-hd4x-20261202", 400, 240, 12884, 0.0, 11.484375, 176.9140625, 108.515625, 60.25, 188.25},
        Batch20261129NavSpec{19000, "data/scene_nav_bin/current_maps/map19000/pc19000-hd8-20261128", 320, 320, 22503, 0.0, 0.0, 160.0, 160.0, 122.25, 76.75},
        Batch20261129NavSpec{3, "data/scene_nav_bin/current_maps/village/yuexi-hd8x-20261128-v001", 576, 512, 21368, 0.0, 29.671875, 271.59375, 226.328125, 138.8125, 226.5625},
        Batch20261129NavSpec{25, "data/scene_nav_bin/current_maps/taoliu-forest/taoliu-forest-20261128-hd8", 320, 192, 5775, 0.0, 8.3125, 140.125, 87.6875, 70.375, 71.25},
        Batch20261129NavSpec{1007, "data/scene_nav_bin/current_maps/map01007/pc01007-hd8-20261128", 448, 288, 12998, 0.0, 5.953125, 224.0, 138.046875, 75.25, 92.1875},
        Batch20261129NavSpec{9000, "data/scene_nav_bin/current_maps/map09000/historical-shoreline-v006", 218, 181, 12601, 0.0, 0.0, 400.0, 360.0, 272.0, 83.00000000000001},
        Batch20261129NavSpec{15000, "data/scene_nav_bin/current_maps/map15000/pc15000-hd4x-20261128", 256, 320, 4878, 0.0, 16.375, 120.0, 143.625, 128.75, 75.0},
        Batch20261129NavSpec{23007, "data/scene_nav_bin/current_maps/map23007/pc23007-hd8-20261128-v002", 512, 640, 44545, 0.0, 7.5, 250.0, 312.5, 44.375, 130.625},
        Batch20261129NavSpec{26, "data/scene_nav_bin/current_maps/yunqi-island/yunqi-island-hd8x-20261127", 576, 512, 28787, 0.0, 29.625, 282.96875, 226.375, 179.125, 127.5},
        Batch20261129NavSpec{1, "data/scene_nav_bin/current_maps/main/guiyuan-rebuild-20261127", 640, 320, 72659, 0.0, 0.0, 320.0, 160.0, 72.0, 240.0},
        Batch20261129NavSpec{2000, "data/scene_nav_bin/current_maps/map02000/map09-02000-hd8x-20261128-v001", 640, 768, 102084, 0.0, 31.875, 319.90625, 352.125, 216.0, 168.0},
        Batch20261129NavSpec{4000, "data/scene_nav_bin/current_maps/map04000/pc04000-hd-20261128-v001", 448, 512, 63857, 0.09375, 0.0, 223.8125, 256.0, 124.0, 104.0},
        Batch20261129NavSpec{6000, "data/scene_nav_bin/current_maps/map06000/pc06000-lindi-hd4x-20261202", 320, 192, 15236, 9.9375, 4.15625, 140.125, 87.6875, 64.0, 80.0},
        Batch20261129NavSpec{11005, "data/scene_nav_bin/current_maps/map11005/original20261127", 688, 482, 34024, 0.0, 0.0, 335.0, 240.0, 119.9815, 166.4547},
        Batch20261129NavSpec{24000, "data/scene_nav_bin/current_maps/map24000/festival24000s499m496", 308, 308, 9520, -77.0, -68.3203125, 154.0, 136.640625, 11.0, 33.0},
        Batch20261129NavSpec{27, "data/scene_nav_bin/current_maps/taixuan-temple/taixuan-temple-dual-20261127-v001", 320, 320, 17055, 8.75, 8.75, 142.5, 142.5, 100.0, 87.5},
        Batch20261129NavSpec{60000, "data/scene_nav_bin/current_maps/map60000/pc60000-hd8x-20261124", 320, 240, 14542, 0.0, 0.0, 160.0, 120.0, 75.0, 90.0},
        Batch20261129NavSpec{23000, "data/scene_nav_bin/current_maps/map23000/pc23000-hd-20261129-v002", 384, 448, 22985, 0.0, 2.90625, 176.875, 221.09375, 146.5, 62.0},
        Batch20261129NavSpec{11000, "data/scene_nav_bin/current_maps/map11000/map03-festivals-v001", 448, 320, 17218, 0.0, 10.0, 209.375, 150.0, 90.0, 108.0},
        Batch20261129NavSpec{28, "data/scene_nav_bin/current_maps/wulong-cavern/map20-wulong-hd-20261128-v002", 320, 192, 7405, 0.0, 12.125, 146.78125, 83.875, 44.0, 66.0},
        Batch20261129NavSpec{1000, "data/scene_nav_bin/current_maps/map01000/pc01000-168-166-20261128", 616, 396, 21848, -154.0, -94.896484375, 308.0, 189.814453125, -8.0, 0.0},
        Batch20261129NavSpec{50001, "data/scene_nav_bin/current_maps/map50001/pc50001-spring-hd-20261128-v002", 384, 256, 24622, 0.0, 6.5, 162.5, 121.5, 94.0, 122.0},
        Batch20261129NavSpec{29, "data/scene_nav_bin/current_maps/fenghuang-mountain/map04-fenghuang-hd8000-20261128", 512, 512, 21311, 0.0, 6.0, 250.0, 250.0, 174.0, 102.0},
        Batch20261129NavSpec{40140, "data/scene_nav_bin/current_maps/map40140/pc40140-hd-20261128", 320, 192, 9913, 0.0, 4.78125, 134.71875, 91.21875, 34.0, 110.0},
        Batch20261129NavSpec{30, "data/scene_nav_bin/current_maps/map14-courtyard/pc08000-map14-courtyard-hd-v001", 384, 288, 56814, 0.0, 0.0, 192.0, 144.0, 88.75, 73.25},
        Batch20261129NavSpec{3000, "data/scene_nav_bin/current_maps/map03000/pc03000-festivals-20261123-v001", 320, 320, 25307, 0.0, 22.5, 137.5, 137.5, 80.75, 79.25},
        Batch20261129NavSpec{7001, "data/scene_nav_bin/current_maps/map07001/pc07001-festivals-20261123-v001", 384, 320, 49580, 0.0, 4.6875, 187.5, 155.3125, 68.75, 109.25},
        Batch20261129NavSpec{8001, "data/scene_nav_bin/current_maps/map08001/pc08001-hd4x-20261124-v001", 448, 320, 17569, 0.0, 10.0, 200.0, 150.0, 98.75, 85.25},
        Batch20261129NavSpec{33009, "data/scene_nav_bin/current_maps/map33009/pc33009-festivals-20261123-v001", 320, 256, 15770, 0.0, 15.5, 150.0, 112.5, 52.75, 93.25},
        Batch20261129NavSpec{41081, "data/scene_nav_bin/current_maps/map41081/pc41081-festivals-20261123-v001", 256, 192, 17895, 0.0, 14.75, 125.0, 81.25, 38.75, 79.25}
    ));
TEST_F(FestivalNavigationTest, MissingChecksumsRejectsRegistrationAndEntry) {
    fs::remove(folder / "scene.bin.sha256"); LoadAndExpectRejected();
}
TEST_F(FestivalNavigationTest, CorruptNavBinIsRejectedBeforeDetourParse) {
    std::ofstream out(folder / "scene.bin",std::ios::binary | std::ios::trunc); out << "MSET"; out.close();
    LoadAndExpectRejected();
}
TEST_F(FestivalNavigationTest, CorruptExactMaskRejectsRegistrationAndEntry) {
    std::ofstream out(folder / "scene.bin.mask",std::ios::app); out << "unexpected"; out.close();
    LoadAndExpectRejected();
}

class AuthoredNavigationTest : public FestivalNavigationTest {
protected:
    uint32_t SceneId() const override { return 26000; }
    std::string MapPath() const override { return "data/scene_nav_bin/authored_maps/26000"; }
    fs::path SourceFolder() const override {
        return fs::path(GetDataRootDir()) / "data/scene_nav_bin/current_maps/village/yuexi-hd8x-20261128-v001";
    }
    void SetUp() override {
        FestivalNavigationTest::SetUp();
        ASSERT_FALSE(HasFatalFailure());
        NavMask originalBounds;
        ASSERT_TRUE(originalBounds.Load((folder / "scene.bin.mask").string()));
        fs::remove(folder / "scene.bin.mask");
        std::ostringstream text;
        text << std::setprecision(17) << "ANAV 1\n" << originalBounds.effectiveX << ' '
             << originalBounds.effectiveZ << ' ' << originalBounds.effectiveWidth << ' '
             << originalBounds.effectiveHeight << " 0\n";
        WriteContract(text.str());
    }
    void WriteContract(const std::string& text) {
        std::ofstream contract(folder / "scene.bin.authored", std::ios::binary | std::ios::trunc);
        contract << text; contract.close();
        Resign();
    }
    void Resign() {
        auto hash = [](const fs::path& path) {
            std::ifstream in(path, std::ios::binary); std::ostringstream data; data << in.rdbuf();
            return Sha256::HashToHex(data.str());
        };
        std::ofstream checksums(folder / "scene.bin.sha256", std::ios::trunc);
        checksums << hash(folder / "scene.bin") << '\n' << hash(folder / "scene.bin.authored") << '\n';
    }
};

TEST_F(AuthoredNavigationTest, RealLoaderRegistersRequiredNavWithoutLegacyMask) {
    NavigationSystem::LoadNavBins();
    auto* nav = SceneNavManager::Instance().Get(SceneId());
    ASSERT_NE(nullptr, nav);
    EXPECT_FALSE(nav->strictMask);
    EXPECT_TRUE(NavQuerySystem::RequiresNavigation(SceneId()));
    Location accepted;
    EXPECT_TRUE(NavQuerySystem::ValidateMove(*nav, spawn, spawn, accepted));
    EXPECT_DOUBLE_EQ(0, accepted.z());
}
TEST_F(AuthoredNavigationTest, MissingContractRejectsRegistrationAndEntry) {
    fs::remove(folder / "scene.bin.authored"); LoadAndExpectRejected();
}
TEST_F(AuthoredNavigationTest, MissingChecksumsRejectsRegistrationAndEntry) {
    fs::remove(folder / "scene.bin.sha256"); LoadAndExpectRejected();
}
TEST_F(AuthoredNavigationTest, CorruptNavIsRejectedBeforeDetourParse) {
    std::ofstream out(folder / "scene.bin", std::ios::binary | std::ios::trunc); out << "bad"; out.close();
    LoadAndExpectRejected();
}
TEST_F(AuthoredNavigationTest, CorruptContractChecksumIsRejected) {
    std::ofstream out(folder / "scene.bin.authored", std::ios::app); out << "unexpected"; out.close();
    LoadAndExpectRejected();
}
TEST_F(AuthoredNavigationTest, ResidualLegacyMaskIsRejected) {
    fs::copy_file(source / "scene.bin.mask", folder / "scene.bin.mask"); LoadAndExpectRejected();
}
TEST_F(AuthoredNavigationTest, InvalidSignedContractCannotChangeGroundOrIgnoreTrailingGarbage) {
    for (const char* text : {"ANAV 2\n0 0 300 240 0\n", "ANAV 1\n0 0 0 240 0\n",
                             "ANAV 1\n0 0 300 240 0.2\n", "ANAV 1\n0 0 300 240\n",
                             "ANAV 1\n0 0 300 240 0 trailing\n", "ANAV 1\nnan 0 300 240 0\n"}) {
        WriteContract(text); LoadAndExpectRejected();
    }
}
TEST_F(AuthoredNavigationTest, OriginalGroundToleranceRejectsThreeCentimeterOrRaisedFootPoint) {
    NavigationSystem::LoadNavBins();
    auto* nav = SceneNavManager::Instance().Get(SceneId());
    ASSERT_NE(nullptr, nav);
    for (double height : {-0.03, 0.03, 0.2, std::numeric_limits<double>::quiet_NaN()}) {
        Location target = spawn, accepted; target.set_z(height);
        EXPECT_FALSE(NavQuerySystem::SnapToMesh(*nav, target, accepted));
        EXPECT_FALSE(NavQuerySystem::ValidateMove(*nav, spawn, target, accepted));
    }
}
TEST_F(AuthoredNavigationTest, HalfOpenBoundsRejectExactEastEdgeAndOutside) {
    // 把有效东边界放在原出生点上；即使附近有同一多边形，也必须拒绝吸附和注册。
    std::ostringstream text;
    text << std::setprecision(17) << "ANAV 1\n0 0 " << spawn.y() << " 300 0\n";
    WriteContract(text.str()); LoadAndExpectRejected();
}

TEST_F(FestivalNavigationTest, ApproachPathToDisconnectedIslandStopsAtOwnNearestShore) {
    NavigationSystem::LoadNavBins();
    auto* nav = SceneNavManager::Instance().Get(SceneId());
    ASSERT_NE(nullptr, nav);
    ASSERT_FALSE(nav->maskDomainIds.empty());

    const int startCol = static_cast<int>(std::floor((spawn.y() - nav->mask.minX) / nav->mask.cellSize));
    const int startRow = nav->mask.rows - 1 - static_cast<int>(std::floor((spawn.x() - nav->mask.minZ) / nav->mask.cellSize));

    // 现役交付地图均为单连通；在已加载的运行掩码副本上切出一条两行宽的不可走隔离带并重算连通域，
    // 构造真实的多孤岛掩码场景以回归测试严格寻路、跨孤岛贴近寻路与组队集合传送拒绝。
    int maxWalkableRow = startRow;
    for (int row = nav->mask.rows - 1; row > startRow + 2 && maxWalkableRow == startRow; --row)
    {
        for (int col = 0; col < nav->mask.columns; ++col)
        {
            if (nav->mask.Cell(col, row))
            {
                maxWalkableRow = row;
                break;
            }
        }
    }
    ASSERT_GT(maxWalkableRow, startRow + 2);
    const int cutRow = (startRow + maxWalkableRow) / 2;
    for (int row = cutRow; row <= cutRow + 1; ++row)
    {
        for (int col = 0; col < nav->mask.columns; ++col)
        {
            const size_t idx = static_cast<size_t>(row) * nav->mask.columns + col;
            nav->mask.packed[idx / 8] &= static_cast<uint8_t>(~(0x80 >> (idx % 8)));
        }
    }
    NavQuerySystem::PrecomputeDomains(*nav);

    const int startDomain = nav->maskDomainIds[static_cast<size_t>(startRow) * nav->mask.columns + startCol];
    ASSERT_GT(startDomain, 0);

    Location island;
    bool foundIsland = false;
    for (int row = 0; row < nav->mask.rows && !foundIsland; ++row)
    {
        for (int col = 0; col < nav->mask.columns && !foundIsland; ++col)
        {
            const int dom = nav->maskDomainIds[static_cast<size_t>(row) * nav->mask.columns + col];
            if (dom == 0 || dom == startDomain) continue;
            double x0, x1, z0, z1;
            if (!nav->mask.CellBounds(col, row, x0, x1, z0, z1)) continue;
            island.set_x((z0 + z1) * 0.5);
            island.set_y((x0 + x1) * 0.5);
            island.set_z(0);
            foundIsland = true;
        }
    }
    ASSERT_TRUE(foundIsland);

    // 严格 FindPath 与组队集合传送均拒绝跨孤岛；FindApproachPath 在起点连通域内找到欧氏最近合法落点且每段通过 ValidateMove。
    std::vector<Location> strictPath;
    EXPECT_FALSE(NavQuerySystem::FindPath(*nav, spawn, island, strictPath));

    {
        const auto scene = tlsEcs.sceneRegistry.create();
        const auto actor = tlsEcs.actorRegistry.create();
        tlsEcs.sceneRegistry.emplace<SceneInfoComp>(scene).set_scene_config_id(SceneId());
        tlsEcs.actorRegistry.emplace<SceneEntityComp>(actor).sceneEntity = scene;
        auto* p = tlsEcs.actorRegistry.emplace<Transform>(actor).mutable_location();
        p->set_x(spawn.x());
        p->set_y(spawn.y());
        p->set_z(0);
        Vector3 target;
        target.set_x(island.x());
        target.set_y(island.y());
        EXPECT_FALSE(MovementSystem::TeleportWithinScene(actor, target, Rotation(), kTeleportReasonTeamRegroup));
        EXPECT_DOUBLE_EQ(spawn.x(), p->x());
        EXPECT_DOUBLE_EQ(spawn.y(), p->y());
        tlsEcs.actorRegistry.destroy(actor);
        tlsEcs.sceneRegistry.destroy(scene);
    }

    std::vector<Location> approachPath;
    ASSERT_TRUE(NavQuerySystem::FindApproachPath(*nav, spawn, island, approachPath));
    ASSERT_FALSE(approachPath.empty());
    const int endCol = static_cast<int>(std::floor((approachPath.back().y() - nav->mask.minX) / nav->mask.cellSize));
    const int endRow = nav->mask.rows - 1 - static_cast<int>(std::floor((approachPath.back().x() - nav->mask.minZ) / nav->mask.cellSize));
    ASSERT_GE(endCol, 0);
    ASSERT_LT(endCol, nav->mask.columns);
    ASSERT_GE(endRow, 0);
    ASSERT_LT(endRow, nav->mask.rows);
    EXPECT_EQ(startDomain, nav->maskDomainIds[static_cast<size_t>(endRow) * nav->mask.columns + endCol])
        << "approach endpoint must remain in start connected domain";
    Location accepted;
    EXPECT_TRUE(NavQuerySystem::SnapToMesh(*nav, approachPath.back(), accepted));
    for (size_t i = 1; i < approachPath.size(); ++i)
    {
        EXPECT_TRUE(NavQuerySystem::ValidateMove(*nav, approachPath[i - 1], approachPath[i], accepted))
            << "approach segment " << i << " must pass strict ValidateMove";
    }

    // 越界目标同样能找到起点连通域内最近合法点；NaN 仍拒绝。
    Location farOutside = spawn;
    farOutside.set_x(nav->mask.effectiveZ + nav->mask.effectiveHeight + 500.0);
    farOutside.set_y(nav->mask.effectiveX + nav->mask.effectiveWidth + 500.0);
    ASSERT_TRUE(NavQuerySystem::FindApproachPath(*nav, spawn, farOutside, approachPath));
    ASSERT_FALSE(approachPath.empty());
    EXPECT_TRUE(NavQuerySystem::SnapToMesh(*nav, approachPath.back(), accepted));

    Location invalid;
    invalid.set_x(std::numeric_limits<double>::quiet_NaN());
    EXPECT_FALSE(NavQuerySystem::FindApproachPath(*nav, spawn, invalid, approachPath));
}

TEST_F(AuthoredNavigationTest, ApproachPathToOutOfBoundsResolvesNearestReachablePointOnMesh) {
    NavigationSystem::LoadNavBins();
    auto* nav = SceneNavManager::Instance().Get(SceneId());
    ASSERT_NE(nullptr, nav);
    ASSERT_FALSE(nav->polyDomainIds.empty());

    Location farOutside = spawn;
    farOutside.set_y(nav->authoredBounds.minX + nav->authoredBounds.width + 120.0);
    farOutside.set_x(nav->authoredBounds.minZ + nav->authoredBounds.height + 120.0);
    farOutside.set_z(0);

    std::vector<Location> strictPath;
    EXPECT_FALSE(NavQuerySystem::FindPath(*nav, spawn, farOutside, strictPath));

    std::vector<Location> approachPath;
    ASSERT_TRUE(NavQuerySystem::FindApproachPath(*nav, spawn, farOutside, approachPath));
    ASSERT_FALSE(approachPath.empty());
    Location accepted;
    EXPECT_TRUE(NavQuerySystem::SnapToMesh(*nav, approachPath.back(), accepted));
    for (size_t i = 1; i < approachPath.size(); ++i)
    {
        EXPECT_TRUE(NavQuerySystem::ValidateMove(*nav, approachPath[i - 1], approachPath[i], accepted))
            << "authored approach segment " << i << " must pass strict ValidateMove";
    }
}
} // namespace
