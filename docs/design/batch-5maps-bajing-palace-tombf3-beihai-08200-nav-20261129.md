# 五张双节高清地图（2 八景岛 / 16 宫观阶台 / 22 轩辕坟三层 / 23 北海沙滩 / 8200 地图 08200）四仓全量接入与严格导航设计

> 关联交付批次：Azure `image` 仓 `main`（`33e9fa78` 八景岛、`3ca184bd` 宫观阶台、`120b6f1b` 轩辕坟三层、`8baabcc8` 北海沙滩、`3002cd3b` 地图 08200）
> 涉及四仓：`mmorpg-client`、`xuanming-server-mmo-cpp`、`xuanming-server-mmo`、`xuanming-server-mmo-python`

## 1. 背景与目标

五张春节 + 中秋双节正式高清地图已完成美术验收并推送至 Azure `image` 仓 `main`。本批任务在保持既有地图身份（尤其 `sceneId = 20000` 水车庭院、`17..21` 副本与镜像场景）零破坏的前提下，完成五张地图的客户端资产导入、双节共享保守可行走位图与权威服 Recast 严格导航烘焙（`MSET + FMASK + SHA256`）、`BaseScene`/`World` 正式配表更新与四仓同步校验。

## 2. 非目标与合规边界

- 不修改 `D:\work\image` 本地工作树（所有交付通过 `git cat-file` 与本地 Git LFS 缓存只读提取并逐文件校验 SHA-256 与切片逐像素无损拼回）。
- 不删除旧版 `island/bajingbody20261114/` 目录，保留历史验收证据与 `NavigationAuthoringVerification.cs` 兼容性。
- 不改动任何网络协议（`.proto`）与付费/广告/商业化配置；不执行 `git commit` / `git push` / `git tag`。
- Windows / WebGL / Android 实机帧率与近景实测仍需 Unity 编辑器及目标设备后续实机验收，本批仅完成静态导入契约、三程序集编译、跨仓导航与表一致性验收。

## 3. 核心设计（身份、几何与双节导航契约）

### 3.1 场景身份与槽位分配

| 场景 ID | 客户端 `key` | 地图名 | 资源修订 `revision` | Azure 提交 | 切片网格与格式 | 世界范围 / 有效范围（Unity） | 栅格 / 可走格 | 服务端出生 `(x=Unity Z, y=Unity X, z=0)` |
|---:|---|---|---|---|---|---|---|---|
| `2` | `island` | 八景岛 | `bajing-continuous-20261127-v001` | `33e9fa78` | `11×8=88` RGB24；总览 `8184×5952`（`maxTextureSize=8192`） | `(-83.333,-3.333,586.667,426.667)` / `(0,0,420,420)` | `587×427 @ 1.0m` / `24,016` | `(70.00000000000001, 205.0, 0)` |
| `16` | `palace-gallery` | 宫观阶台 | `palace-gallery-20261129-v001` | `3ca184bd` | `5×3=15` RGB24；总览 `2560×1536` | `(0,0,200,120)` / `(0,8.28125,171.875,111.71875)` | `400×240 @ 0.5m` / `42,365` | `(58.25, 100.25, 0)` |
| `22` | `xuanyuan-tomb-f3` | 轩辕坟三层 | `xuanyuan-tomb-f3-20261128-v003` | `120b6f1b` | `5×3=15` **RGBA32**（`hasAlpha=true`）；总览 `2560×1536` RGBA32 | `(0,0,200,120)` / `(0,8.3984375,172.1484375,111.6015625)` | `400×240 @ 0.5m` / `19,269` | `(58.25, 74.25, 0)` |
| `23` | `beihai-beach` | 北海沙滩 | `beihai-beach-20261128-v001` | `8baabcc8` | `4×4=16` RGB24；总览 `1024×1024` | `(0,0,160,160)` / `(0,19.375,156.25,140.625)` | `320×320 @ 0.5m` / `24,925` | `(78.25, 58.25, 0)` |
| `8200` | `map08200` | 地图 08200 | `pc08200-hd8-20261128` | `3002cd3b` | `5×3=15` RGB24（`runtime-rgb` 预合成 `#16181D`）；总览 `1600×960` | `(0,0,200,120)` / `(0,11.484375,176.9140625,108.515625)` | `400×240 @ 0.5m` / `13,520` | `(62.25, 56.25, 0)` |

- **槽位裁决**：`sceneId = 20000` 保持既有「水车庭院」不动；「宫观阶台」复用最后一个碧渊占位槽位 `sceneId = 16`（用户确认）；`17..21` 保持既有副本与镜像场景不动，「轩辕坟三层」与「北海沙滩」顺序登记为大世界槽位 `22` 与 `23`；`08200` 按原号登记为 `8200`（`BaseScene.xlsx` 与 `World.xlsx` 同步登记，导表至 `manifest.json` `version = 128`）。
- **八景岛升级策略**：经将既有 `bajingbody20261114` `587×427` 保守位图叠加至新版春节/中秋 11264×8192 母图逐项视觉审计，四桥、码头、太极广场、大殿前阶与八亭屿零位移且与双节新增装饰零重叠；复用完全一致的位图（`walkmaskPackedSha256 = 72a15d67...`）与 18 个地标，仅升级双节 176 块运行切片、8184×5952 总览与 `clientOnly=false` 正式状态，确保既有坐标与任务点位零漂移。
- **双节共享保守位图**：`palace-gallery`、`xuanyuan-tomb-f3`、`beihai-beach`、`map08200` 均对春节/中秋两版做人工目视叠图审计，统一排除建筑、栏杆、坑洞、悬崖、水域、礁石、有效区外填充边及双节新增道具并集（其中 `palace-gallery` 保留前景方台平地太极毯/明月地雕可走并精准扣除中秋双角玉兔与灯笼，`xuanyuan-tomb-f3` 严格裁切至腐蚀 2 格的 `alpha >= 240` 不透明区域内），全部通过单连通分量（`components = 1`）与零重叠验证。

### 3.2 权威服 Recast 严格烘焙与四仓一致路径

- 扩展 `tools/navmesh_baker/prepare_batch_20261129_maps.py`，新增上述五图配置：
  - `island`（`--cs 0.25`）：`scene.bin` `238,144 B`、`scene.bin.mask` `62,825 B`、`250,649` 格 `mismatches = 0`、18/18 探针 `ON MESH`。
  - `palace-gallery`（`--cs 0.125`）：`scene.bin` `237,688 B`、`scene.bin.mask` `24,061 B`、`96,000` 格 `mismatches = 0`、13/13 探针 `ON MESH`。
  - `xuanyuan-tomb-f3`（`--cs 0.125`）：`scene.bin` `198,816 B`、`scene.bin.mask` `24,069 B`、`96,000` 格 `mismatches = 0`、13/13 探针 `ON MESH`。
  - `beihai-beach`（`--cs 0.125`）：`scene.bin` `179,264 B`、`scene.bin.mask` `25,657 B`、`102,400` 格 `mismatches = 0`、11/11 探针 `ON MESH`。
  - `map08200`（`--cs 0.0625`，消除 0.125m 体素下底坑西北角 `(col=123, row=161)` 单格凹角斜切）：`scene.bin` `155,704 B`、`scene.bin.mask` `24,068 B`、`96,000` 格 `mismatches = 0`、12/12 探针 `ON MESH`。
- **Java 同步**：通过 `ContractSync --scope current-maps` 同步 `config-data/tables` 与五图 `config-data/navmesh/current_maps/`，更新 `CurrentMapNavigation.{BAJING,PALACE_GALLERY,XUANYUAN_TOMB_F3,BEIHAI_BEACH,MAP08200}_FOLDER` 及 `ConfigSceneTablesTest` / `CurrentMapNavigationTest`。
- **Python 同步**：同步 `basescene`/`world`/`manifest` 与五图 `src/xuanming/data/nav/current_maps/`，更新 `tests/test_navigation.py`（场景 16 脱离碧渊占位后改验 `meshes[1] is meshes[5]` 并覆盖五图参数化严格导航及贴近寻路）。

## 4. 关键数据结构与模块划分

- **Unity 客户端（`mmorpg-client`）**：
  - 资产目录：`Assets/Resources/World/QdaoMaps20261102/{island/bajing-continuous-20261127-v001, palace-gallery/palace-gallery-20261129-v001, xuanyuan-tomb-f3/xuanyuan-tomb-f3-20261128-v003, beihai-beach/beihai-beach-20261128-v001, map08200/pc08200-hd8-20261128}/` 与 `catalog.json`；
  - 离线走图场景：`Assets/Scenes/World/{PalaceGallery,XuanyuanTombF3,BeihaiBeach,Map08200}.unity`（八景岛沿用 `BajingBody.unity` `deliveredMapId = 2`）；
  - 验收证据与 `.gitattributes`：`Docs/VerificationEvidence/<revision>/{navigation-plan.json,client-install-verification.json}`（5 条 `-text` 规则防 CRLF 破坏 SHA-256）；
  - 代码更新：`FestivalMapPreviewMenu.cs`、`CityTravelUiRoot.cs`、`CityTravelWindow.WorldMapV2.cs`、`CurrentMapTests.cs`、`CityTravelWindowTests.cs`、`FestivalRegionMapTests.cs`。
- **C++ 权威服（`xuanming-server-mmo-cpp`）**：`prepare_batch_20261129_maps.py`、`data/scene_nav_bin/current_maps/<key>/<rev>/`、`data/{BaseScene,World}.xlsx`、`generated/tables/`（`v128`）、`cpp/tests/bag_test/{festival_navigation_test,scene_spawn_test}.cpp`。
- **Java / Python 服务端**：`xuanming-server-mmo`（`CurrentMapNavigation.java`、`ConfigSceneTablesTest.java`、`CurrentMapNavigationTest.java`、`config-data/`、`contract/SOURCE.properties`、`PARITY.md`）；`xuanming-server-mmo-python`（`src/xuanming/data/{tables,nav/current_maps}/`、`tests/test_navigation.py`）。

## 5. 并发、状态机与容错考虑

- 导航加载沿用既有 fail-closed 契约：`scene.bin` 与 `scene.bin.mask` 的双行 SHA-256 校验失败、文件缺失或位图长度/填充位异常时直接拒绝注册并阻断入图，绝不回落至旧地图。
- 所有五图单连通分量（`components = 1`），`FindApproachPath` 在目标落于阻挡/填充边时可稳定贴近至起点连通域最近合法点，严格 `ValidateMove` / `FindPath` 始终拦截穿障。
- 八景岛总览 `8184×5952` 已在 `layout.png.meta` 全部平台项设为 `maxTextureSize: 8192`，避免 Unity 导入器默认 4096 缩图导致 `CurrentMapCatalog` 尺寸断言失败。

## 6. 测试与验证计划

1. **C++ 权威服**：`gen_docs_index.py --check`、`test_cpp_no_raw_pointer_member.py`、`test_cpp_async_callback_capture.py`、编译 `bag_test.exe` 并运行 `*Batch20261129*` 与 `*Navigation*:SceneSpawnTest.*`。
2. **Java 服务端**：`ContractSync --scope current-maps --check` 与 `mvnw.cmd -B -pl game-scene test -Dtest=ConfigSceneTablesTest,CurrentMapNavigationTest`。
3. **Python 服务端**：`pytest tests/test_navigation.py` 覆盖 `original_maps` 与本次五图严格导航及贴近寻路用例。
4. **Unity 客户端与配表一致性**：`pwsh -NoProfile -File tools/client_compile_check.ps1`、三程序集（主程序集 / Editor / EditMode Tests）Roslyn 0 错误编译、`MapDeliveryContract` 测试套件、5 份新证据 `.gitattributes` `text: unset` 核查，以及 `basescene.pb` / `world.pb` 跨四仓五份副本 SHA-256 一致性校验。
