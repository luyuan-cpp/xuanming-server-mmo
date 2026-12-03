# 六张新交付节庆地图全仓接入设计（11000 / 五龙窟 28 / 01000 / 50001 / 凤凰山 29 / 40140）

> 日期：2026-12-02  
> 关联仓库：`mmorpg-client`、`xuanming-server-mmo-cpp`（权威源，配表 `v137`）、`xuanming-server-mmo`（Java 21）、`xuanming-server-mmo-python`（Python）  
> 美术交付源：`luyuacpp/image`（Azure `main` 提交 `15b3c1954b76ca7e2f8679d3a2499488009c3b63`）

## 1. 背景与本次交付边界

本次将 2026-11-28 批次交付到 Azure `main` 的 6 张高清节庆地图一次性完成四仓联调接入（同批消息中重复提及的 `02000` 与 `06000` 已于 `v134` 完成接入并验收通过，无需重复改动；前序 `23000` 高清 `2048×2048` 方案已于 `v135` 完成构建，随本批一并做全仓终验）。

| 场景 ID | 目录 Key | 显示名称 | Revision | 母图最大规格 | 切片与总览规格 | 外观列表 | 出生点 Unity `(x,z)` / 服务端 `(x,y)` |
|---|---|---|---|---|---|---|---|
| `11000` | `map11000` | 地图 11000 | `map03-festivals-v001` | `6700×4800` | `7×5=35` 张 `1024²` RGB24；总览 `1792×1280` | `spring`, `mid-autumn` | `(78, 76)` / `(76, 78)` |
| `28` | `wulong-cavern` | 五龙窟 | `map20-wulong-hd-20261128-v002` | `4697×2684` | `5×3=15` 张 `1024²` RGB24；衍生总览 `2560×1536` | `spring`, `mid-autumn` | `(78, 56)` / `(56, 78)` |
| `1000` | `map01000` | 地图 01000 | `pc01000-168-166-20261128` | `10000×6163`（栅格 `14336×9216`） | `14×9=126` 张 `1024²` RGB24；总览 `7168×4608` | `spring`, `mid-autumn` | `(-10, 13)` / `(13, -10)` |
| `50001` | `map50001` | 地图 50001 | `pc50001-spring-hd-20261128-v002` | `5200×3888` | `6×4=24` 张 `1024²`（RGB24 生产导入）；总览 `1536×1024` | `spring`（单春节） | `(68, 44)` / `(44, 68)` |
| `29` | `fenghuang-mountain` | 凤凰山 | `map04-fenghuang-hd8000-20261128` | `8000×8000` | `8×8=64` 张 `1024²` RGB24；总览 `2048×2048` | `spring`, `mid-autumn` | `(120, 88)` / `(88, 120)` |
| `40140` | `map40140` | 地图 40140 | `pc40140-hd-20261128` | `4311×2919` | `5×3=15` 张 `1024²` RGB24；衍生总览 `2560×1536` | `spring`, `mid-autumn` | `(64, 48)` / `(48, 64)` |

## 2. 关键工程决策

1. **命名合规与零覆盖现有地图**：
   - `11000` 与 `01000` 严禁暴露旧版权地名，保留原有场景 `3`（月汐湾）与 `4`（青岚镇）不动，分别以新权威场景 ID `11000`（`地图 11000`）与 `1000`（`地图 01000`）独立登记。
   - `五龙窟` 与 `凤凰山` 在不覆盖既有场景 `20`、`10100`、`15000` 的前提下，分别顺延分配权威大世界场景 ID `28` 与 `29`。
2. **总览尺寸与 1024 门槛**：
   - `wulong-cavern` 与 `map40140` 原包未附带 `>= 1024×1024` 运行总览（`40140` 预览为 `1280×768`，高度低于 `FestivalRegionMapTests` 的 `>= 1024` 约束），统一由原交付 `5×3` 运行切片做 Lanczos 1/2 下采样生成 `2560×1536` RGB24 `layout.png`，保持与运行切片像素坐标严格对齐。
   - `map01000` 采用原包 `7168×4608` RGB24 总览，对应 `.meta` 将 `maxTextureSize` 设为 `8192`。
   - `map50001` 仅交付春节外观，严格按 `map15000` 单外观契约注册 `appearances: [spring]`，沿用原包 `RUNTIME.md` 经 Windows Unity 验证的 `hasAlpha: false`（RGB24）生产导入配置并原样保留 24 张交付切片（SHA-256 逐张一致）。
3. **保守单连通导航与 Recast 烘焙**：
   - 全部 6 张图基于母图坐标网格与多版本像素差异并集人工勾画并视觉复核保守可走多边形：双节摆件差异区（含 `wulong-cavern` 三版差异 + 外部黑底虚空、`40140` 四版差异并集）零重叠，`expectedConnectedComponents = 1`。
   - C++ `navmesh_baker` 对 6 张图全部输出 `mismatches = 0`、`cross_component_bridges = 0`、全部地标 `ON MESH`（`wulong-cavern` 与 `map01000` 采用 `cs = 0.0625`，其余 4 张采用 `cs = 0.125`）。

## 3. 四仓同步与测试范围

- **客户端 `mmorpg-client`**：写入 6 张图资产与 `.meta`、`catalog.json`（总计 48 张图）、6 个离线走图场景、`Docs/VerificationEvidence/`、`.gitattributes`，更新 `FestivalMapPreviewMenu.cs`、`CityTravelUiRoot.cs`、`CityTravelWindow.WorldMapV2.cs`、`FestivalRegionMapTests.cs`、`CityTravelWindowTests.cs`、`CurrentMapTests.cs`，同步 `StreamingAssets/Tables/{basescene,world}.pb`。
- **C++ 权威源 `xuanming-server-mmo-cpp`**：`prepare_batch_20261129_maps.py` 烘焙 6 份 `scene.bin` + `scene.navmask.bin` + `.sha256`；`BaseScene.xlsx` / `World.xlsx` 导出 `v137`；更新 `festival_navigation_test.cpp` 与 `scene_spawn_test.cpp`。
- **Java 21 `xuanming-server-mmo`**：执行 `ContractSync --scope current-maps` 同步配表与导航包，更新 `CurrentMapNavigation.java`、`ConfigSceneTablesTest.java`、`CurrentMapNavigationTest.java` 与 `PARITY.md`。
- **Python `xuanming-server-mmo-python`**：同步 `basescene`/`world` 表及 6 份导航目录，更新 `tests/test_navigation.py`。
