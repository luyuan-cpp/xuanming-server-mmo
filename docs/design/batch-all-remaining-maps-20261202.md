# 全量剩余地图收口与 18 张高清升级全仓接入设计（`v138`，共 54 张在线大世界地图）

> 日期：2026-12-02  
> 关联仓库：`mmorpg-client`、`xuanming-server-mmo-cpp`（权威源，配表 `v138`）、`xuanming-server-mmo`（Java 21）、`xuanming-server-mmo-python`（Python）  
> 美术来源：`F:\work\image\designs\`（其中 `2026-11-23/24` 5 张新图来自已提交仓库目录；`2026-12-02` 18 张高清升级包与 `pc08000-map14-courtyard-hd-v001` 为本机图仓待推送目录，已完整生成 `.generation` / `source.json` / `tiles.json` 溯源回执）

## 1. 交付范围总览

本次一次性收口图仓中全部剩余未接入的 24 个地图资源包，使线上在册大世界场景从 `48` 张（`v137`）扩展至 `54` 张（`v138`，`BaseScene` 59 行、`World` 54 行）：

### A. 18 张既有在线地图高清升级（客户端纯美术版本升级，服务端导航零重烘）

在 `mmorpg-client/Assets/Resources/World/QdaoMaps20261102/` 下按新 `revision` 独立落盘并完整保留旧版本目录供随时回滚；有效玩法区域（`effectiveWorldRect`）、出生点与可走坐标严格保持与现有服务端 Recast 导航一致，服务端无需重烘 `scene.bin`：

| 场景 ID | 目录 Key | 新客户端 Revision | 切片规格 | 关键工程处理 |
|---|---|---|---|---|
| `15000` | `map15000` | `pc15000-spring-393-7680x9192-20261202` | `8×10 @ 1024` RGBA32 | 单春节外观 |
| `4000` | `map04000` | `pc04000-hd4x-20261202-v001` | `7×8 @ 2048` RGB24 | 启用 `renderFullCanvas = true` 铺满全画布 |
| `8100` | `map08100` | `pc08100-hd4x-20261202` | `10×6 @ 1024` RGBA32 | 透明底升级为 RGBA32 |
| `19000` | `map19000` | `pc19000-hd4x-20261202-v001` | `7×7 @ 1024` RGB24 | `324×324` 掩码保持精确 `22503` 可走格 |
| `23000` | `map23000` | `pc23000-hd-20261202-v003` | `12×14=168 @ 2048` RGB24 | 扩展客户端切片上限 `144 → 288` |
| `23007` | `map23007` | `pc23007-hd4x-v003-495-492` | `8×10 @ 2048` RGB24 | 衍生 `2048²` 画布兼容 `>= 1024px` 原生局部回执 |
| `6000` | `map06000` | `pc06000-lindi-hd4x-20261202` | `10×6 @ 1024` RGB24 | 双节共享导航 |
| `60000` | `map60000` | `pc60000-double-halls-hd4x-20261202` | `8×6 @ 1024` RGB24 | 双节共享导航 |
| `8200` | `map08200` | `pc08200-hd4x-20261202` | `10×6 @ 1024` RGBA32 | 透明底升级为 RGBA32 |
| `23` | `beihai-beach` | `beihai-beach-hd4x-20261202-v001` | `8×8 @ 1024` RGB24 | 双节共享导航 |
| `28` | `wulong-cavern` | `map20-wulong-hd-20261202-v003` | `10×6 @ 1024` RGB24 | 春节 89 + 中秋 86 高清双节 |
| `16` | `palace-gallery` | `palace-gallery-hd4-20261202-v001` | `10×6 @ 1024` RGB24 | `artImageRect` 区分外观像素框与共享玩法框 |
| `22` | `xuanyuan-tomb-f3` | `xuanyuan-tomb-f3-hd4x-20261202-v004` | `10×6 @ 1024` RGBA32 | 透明底双节共享导航 |
| `25` | `taoliu-forest` | `taoliu-forest-hd4x-20261202` | `9×6 @ 1024` RGB24 | 东侧裁齐 `288×192` 掩码与有效区一致 |
| `11` | `xuanyuan-tomb-f2` | `xuanyuan-tomb-f2-hd4x-20261202-v002` | `9×6 @ 1024` RGB24 | 东侧裁齐 `360×240` 掩码与有效区一致 |
| `8000` | `map08000` | `pc08000-taiji-hd4x-20261202` | `8×6 @ 1024` RGB24 | 5 块新局部重绘使高频细节 RMS 提升约 2.5 倍 |
| `1007` | `map01007` | `pc01007-hd8x-2048-20261202` | `14×9=126 @ 2048` RGB24 | `455×292` 重采样掩码保持有效区与出生点 |
| `1000` | `map01000` | `pc01000-lowland-hd16x-20261202` | `20×13=260 @ 2048` RGB24 | 由 `70×4096²` 无损重切至 260 张 `2048²` |

### B. 6 张全新地图全仓接入（`v138`）

全部 6 张新图均为 `spring` + `mid-autumn` 双节共享保守单连通导航（`componentCount = 1`、双节差异区与透明虚空零重叠），经 C++ `navmesh_baker`（`cs = 0.125`）全部以 `mismatches = 0`、`cross_component_bridges = 0` 烘焙通过：

| 场景 ID | 目录 Key | 显示名称 | Revision | 切片规格 | 外观格式 | 可走格数 | 出生点 Unity `(x,z)` / 服务端 `(x,y)` |
|---|---|---|---|---|---|---|---|
| `30` | `map14-courtyard` | 古庙庭院 | `pc08000-map14-courtyard-hd-v001` | `8×6 @ 1024` | RGB24 | `56814` | `(116, 52)` / `(52, 116)` |
| `3000` | `map03000` | 地图 03000 | `pc03000-festivals-20261123-v001` | `5×5 @ 1024` | RGB24 | `25307` | `(74, 134)` / `(134, 74)` |
| `7001` | `map07001` | 地图 07001 | `pc07001-festivals-20261123-v001` | `6×5 @ 1024` | RGB24 | `49580` | `(72, 100)` / `(100, 72)` |
| `8001` | `map08001` | 地图 08001 | `pc08001-hd4x-20261124-v001` | `7×5 @ 1024` | RGBA32 | `17569` | `(134, 50)` / `(50, 134)` |
| `33009` | `map33009` | 地图 33009 | `pc33009-festivals-20261123-v001` | `5×4 @ 1024` | RGBA32 | `15770` | `(78, 81)` / `(81, 78)` |
| `41081` | `map41081` | 地图 41081 | `pc41081-festivals-20261123-v001` | `4×3 @ 1024` | RGB24 | `17895` | `(66, 52)` / `(52, 66)` |

## 2. 客户端交付契约扩展

- `MapDeliveryContract.MaximumTiles`：`144 → 288`，单 manifest 原生承载 `map23000`（168 张 `2048²`）与 `map01000`（260 张 `2048²`）。
- `MapDeliveryContract.ValidateGeometry`：容差取 `max(max(world.width, world.height) * 1e-5, scale)`，允许不足 1 个源像素的亚像素取整偏差并继续阻断真实裁切错位。
- `CurrentMapTilesManifest`：新增可选 `artImageRect` 与 `renderFullCanvas`（互斥校验）及 `RenderWorldRect`，同步由 `CurrentMapTileStreaming` 用于按渲染区剔除零重叠补边切片。

## 3. 四仓联动范围

- **`mmorpg-client`**：扩展交付契约与 61 项单元测试；落盘 18 张高清升级与 6 张新图（总计 54 张图、106 份 manifest、6090 张切片）、6 个离线预览场景、菜单/UI/EditMode 测试与 `StreamingAssets/Tables/{basescene,world}.pb`。
- **`xuanming-server-mmo-cpp`**：`prepare_batch_20261129_maps.py` 烘焙 6 份 Recast 导航；`BaseScene.xlsx` / `World.xlsx` 导出 `v138`（59 / 54 行）；补齐 `festival_navigation_test.cpp` 与 `scene_spawn_test.cpp`。
- **`xuanming-server-mmo`（Java 21）**：执行 `ContractSync --scope current-maps` 零漂移同步，更新 `CurrentMapNavigation.java`、单测与 `PARITY.md`。
- **`xuanming-server-mmo-python`（Python）**：同步 `v138` 表产物与 6 份导航目录，更新 `tests/test_navigation.py` 覆盖全部 59 个配置场景。
