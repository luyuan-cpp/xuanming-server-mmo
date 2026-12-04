# 高清双节地图批次收口（28/16/8100/30/1007/15000/23/23007/4000）与四仓旧小尺寸像素地图清理设计

## 1. 背景与目标

继 `08200`（`v139`）与 `06000`（`v140`）高清双节新版四仓接入后，美术图仓陆续在 Azure `main` 及本机发布 9 张高清地图交付包：

1. **场景 `28` 五龙窟**（`wulong-cavern` / `map20-wulong-hd-20261202-v003`，Azure `1bd7e992cebd962d8208806c7cee8e455923c071`，`9394×5368` RGB24，春节 #89 + 中秋 #86，1:1 精修三版零重叠单连通 `9,446` 格导航）；
2. **场景 `16` 宫观阶台**（`palace-gallery` / `palace-gallery-hd4-20261202-v001`，Azure `25f75604623cbdb5903354c6a21752477961d8a8`，`8798×5720` / `8804×5720` RGB24，`42,365` 格单连通导航）；
3. **场景 `8100` 洞口 08100**（`map08100` / `pc08100-hd4x-20261202`，Azure `f247d1205c3c8b331b420940a4db129e20d01562`，`8866×5690` RGBA32，`16,892` 格导航 + 场景 `8100` 深岩清屏色 `sRGB [14, 12, 16]` 绑定）；
4. **场景 `30` 古庙庭院**（`map14-courtyard` / `pc08000-map14-courtyard-hd-v001`，Azure `fafbd08d2affae0f68e494ba45cd1559ccb86bfb`，`8192×6144` RGB24，`56,814` 格导航）；
5. **场景 `1007` 地图 01007**（`map01007` / `pc01007-hd8x-2048-20261202`，Azure `b6ef27f1bc1464ec3c1845f32deb02d1a0084874`，`28288×17434` RGB24，`14×9` `2048²` 切片，`455×292` / `12,998` 格导航）；
6. **场景 `15000` 地图 15000**（`map15000` / `pc15000-spring-393-7680x9192-20261202`，Azure `7aa0aec99d1a0314bb78b045c80eeb540094e9a2`，`7680×9192` RGBA32，单春节 #393，`4,878` 格导航）；
7. **场景 `23` 北海沙滩**（`beihai-beach` / `beihai-beach-hd4x-20261202-v001`，Azure `19de5dbefe191d23980c4a03ac5d6ddbaaa2812d`，`8000×7200` RGB24，`24,925` 格导航）；
8. **场景 `23007` 地图 23007**（`map23007` / `pc23007-hd4x-v003-495-492`，本机 331 项验收通过，远端 LFS 读回待复核，`16000×20000` RGB24，`8×10` `2048²` 切片，`44,545` 格导航）；
9. **场景 `4000` 地图 04000**（`map04000` / `pc04000-hd4x-20261202-v001`，Azure `79d60b2a2eb294026e46ae2b2fa4d4d70e590629`，`14336×16384` RGB24，`7×8` `2048²` 切片，`63,857` 格导航）；
10. **场景 `19000` 雪景宫门**（`map19000` / `pc19000-hd4x-20261202-v001`，Azure `9df0595e2cfe519d544f5dd6a61846db0b30b0a8`，`7094×7094` RGB24，春节 #442 + 中秋 #440，`7×7` `1024²` 切片，`324×324` / `22,503` 格单连通导航）。

同时按负责人要求，全量删除四仓中已被高清新版取代的旧小尺寸像素地图资产与非激活旧导航目录，释放客户端 `Assets/Resources/` 约 `2.73 GB` 冗余包体，并确保零断链、零测试破坏。

## 2. 非目标

- 不改动任何场景的 `sceneId`、`World.xlsx` 拓扑、传送点或既有出生点坐标；
- 不修改在线流送预算上限（常驻/在途 6 槽、并发 2 槽）与纹理无压缩导入策略；
- 不删除外部独立图仓 `F:\work\image\designs\` 中的历史美术原图归档；
- 不在当前批次伪造 Windows Player / WebGL 浏览器 / Android 真机运行时实测报告。

## 3. 边界与假设

- 地面坐标映射保持 Unity `(x, 0, z)` ↔ 服务端 `(z, x, 0)`；
- `map23007` (`pc23007-hd4x-v003-495-492`) 遵循交付说明，在证据清单中明确标记 `remoteLfsReadbackVerified: false`；
- 删除旧小尺寸像素资产目录时，严格保留所有仍被活跃 `source.json` 引用的 `Docs/VerificationEvidence/` 证据目录与被 `BaseScene.xlsx` 引用的活跃服务端导航目录，绝不破坏任何在线地图加载或测试。

## 4. 核心方案

1. **五龙窟（场景 `28`）1:1 导航精修**：针对旧 `v002` 宽矩形掩码在 `9394×5368` 高清母图上存在的 347 格水体/悬崖越界与 95 格紫岩壁越界，基于 `neutral-hd` 与春节 #89 / 中秋 #86 / 中秋 #87 三版母图重新提取 1:1 赭黄土路可走掩码（`320×192 @ 0.5m`，`9,446` 格单连通，`alpha == 255`，三版节庆摆件零重叠，水体与岩壁越界清零），以 `cs = 0.0625` 零误差重烘 Recast 导航。
2. **场景 `8100` 深岩清屏底色**：在 `TianyongCameraController` 新增 `Map08100DeepRockClearColor = new Color32(14, 12, 16, 255)` 与 `ResolveSceneBackgroundColorOverride(uint)` / `SetSceneBackgroundColorOverride(Color?)`，同时接入 `TianyongMapRuntime.PrepareActiveMap`（在线联机）与 `TianyongSandboxBootstrap.LoadDeliveredMap`（离线走图与双节预览），仅对 `8100` 生效并在切出后自动恢复主题清屏色。
3. **九图统一正式溯源、权威重烘与导表**：补齐全部 9 张图客户端 `source.json` 的正式 `sourceImageCommit`（移除工作树临时标志与过时 `serverNavigationRevision`）、新建独立 `Docs/VerificationEvidence/<hd-rev>/` 与 `.gitattributes` `-text` 规则；通过 `prepare_map08100.py` 与 `prepare_batch_20261129_maps.py` 全量零误差烘焙对应高清修订导航目录，统一切换 `BaseScene.xlsx` 并导出最新 `manifest.json` / `basescene.pb`。
4. **四仓旧小尺寸像素地图全量清理**：
   - 客户端删除 `Assets/Resources/World/QdaoMaps20261102/` 下全部 **21 个**非激活旧小尺寸修订目录及其 `.meta`（释放约 `2.73 GB`），同步清理已被高清新证据取代、零引用的 10 个旧 `Docs/VerificationEvidence/` 目录及 `.gitattributes` 陈旧规则，并将 `NavigationAuthoringVerification.cs` 离线样例更新至活跃版本；
   - 三端服务端（C++ / Java / Python）删除全部 **13 个**已被高清版取代、不再被 `BaseScene.xlsx` 引用的旧导航目录（Java 端通过 `ContractSync --scope current-maps` 自动同步删除并更新 `SOURCE.properties`，清理 `ContractSync.java` 中已无引用的 `YUEXI_NAVIGATION` 常量）。

## 5. 失败处理与兜底

- 所有导航烘焙均强制执行全格校验（`mismatches == 0`、`components == 1`、`cross_component_bridges == 0`、全部地标 `ON MESH`），任一失败则中止写入；
- 若需回滚任一旧小尺寸版本，均可从 Git 历史或图仓 Azure 提交完整恢复，不留滞客户端 `Assets/Resources/` 污染包体；
- 场景 `8100` 清屏色已由 `TianyongCameraController.CaptureMapBinding` 纳入切图失败事务回滚快照。

## 6. 测试与验收计划

1. **C++ 权威服**：`gen_docs_index.py --check`、两项 C++ 静态门禁（26/26）、`scene.exe --validate-tables generated/tables`、MSBuild `bag_test.vcxproj` 及 `bag_test --gtest_filter="*Navigation*:*SceneSpawn*"`（151/151）；
2. **Java 服务端**：`ContractSync --scope current-maps --check`（0 漂移）、14 模块 `clean test-compile`、`ConfigSceneTablesTest + CurrentMapNavigationTest + SceneWorldNavigationTest`（18/18）；
3. **Python 服务端**：`.venv\Scripts\pytest.exe tests/test_navigation.py`（55/55）；
4. **Unity 客户端**：`MapDeliveryContract`（61/61）、`client_compile_check.ps1`（0 错）、Unity 7 (`7000.0.0a22`) EditMode `CurrentMapTests|FestivalRegionMapTests|CityTravelWindowTests`（含新增 `Scene8100AppliesDeepRockClearColorAndResetsWhenSwitchingAway`）；
5. **跨仓对账**：四仓五份 `basescene.pb` SHA-256 全一致、零残留非激活旧小尺寸目录、`xuanming-server-mmo/PARITY.md` 同步登记。
