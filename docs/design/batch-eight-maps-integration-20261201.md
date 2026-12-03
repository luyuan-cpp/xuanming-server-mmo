# 2026-12-01 九图核验与八张双节地图全链路接入设计（归元城/02000/04000/06000/11005/24000/太玄道观/60000）

> 关联范围：`mmorpg-client`、`xuanming-server-mmo-cpp`、`xuanming-server-mmo`（Java 21 对账服）、`xuanming-server-mmo-python`（Python 对账服）
> 图仓源：`Azure luyuacpp/image`（`main` 分支，全部 10 个交付目录经 LFS 实图与 SHA-256 核验 `bad=0`、`lfs_pointers=0`）

## 1. 需求分析

本次交付清单包含 9 张地图（共 10 个图仓目录），目标是完成客户端渲染切片与导航掩码安装、服务端 Recast 严格导航网格（`scene.bin` + `scene.bin.mask` + `scene.bin.sha256`）烘焙、权威配表导出，以及 C++/Java/Python 三端服务端与客户端的同步对账与回归验证：

| 地图 | 图仓提交与目录 | 规格与切片 | 接入结论 |
|---|---|---|---|
| 云栖仙岛 | `772315fc` `designs/yunqi-island-hd8x-20261127/` | 9055×7244，每节 72 片 | 已作为 `sceneId=26`（`yunqi-island`）接入四仓，本次全量复核 144/144 切片 SHA-256 与 `layoutSha256` 字节一致，无需重复改动 |
| 归元城 | `091091f4` `designs/map-production-delivery-20261108/current-main-city/rebuild-20261127/` | 10240×5120，每节 50 片（10×5） | 正式替换 `sceneId=1`（`key=main`）的临时碧渊水宫占位，保留碧渊水宫于 `sceneId=5`；同步迁移主城 6 处神秘商人点与 8 位原创核心 NPC 站位 |
| 地图 02000 | `3c376044` `designs/map09-02000-festivals-hd8x-20261128-v001/` | 母图 10279×11314，有效 10237×11268，每节 120 片（10×12） | 新建 `sceneId=2000`（`key=map02000`，去版权化命名「地图 02000」）；原附 `layout.png` 为 850×1020，按同比例由切片派生 2560×3072 RGB24 总览 |
| 地图 04000 | `ff1346c4` `designs/pc-04000-festivals-selected-20261128-v001/` | 最高规格 7168×8192，有效 `(3,0,7162,8192)`，每节 56 片（7×8） | 新建 `sceneId=4000`（`key=map04000`）；由运行切片派生 3584×4096 RGB24 总览 |
| 地图 06000 | `d02e44ea` `designs/pc06000-selected-festivals-20261128/` | 有效 4484×2806（画布 5120×3072），每节 15 片（5×3） | 新建 `sceneId=6000`（`key=map06000`）；由运行切片派生 2560×1536 RGB24 总览，切片引用 `provenance/sources.json` 实际 1254px 原生回执 |
| 回潮埠（11005） | 美术包 `77abac4f` + Unity 接入包 `a44c4722` | 母图 18961×13584，有效 9983×7152，每节 70 片（10×7） | 按 `INTEGRATION.md` 沿用 20:1 坐标换算与预构建单连通 688×482 `walkmask.txt`（34,024 格），由 `clientOnly` 正式升级为权威在线场景 `sceneId=11005` |
| 地图 24000 | `bd287a9c` `designs/pc-24000-festivals-selected-20261128-v001/` | 三版母图 4950×4392，最大运行导出 7168×6360（画布 7168×7168），每版 49 片（7×7） | 按 `CLIENT-INTEGRATION.md` 落地 Pairing A（`spring-499` + `midautumn-496`，`revision=festival24000s499m496`），导航阻挡三版节庆差集并集，并扩展客户端支持 `multi_source_derived_canvas` 派生切片校验 |
| 太玄道观 | `15b3c195` `designs/taixuan-temple-dual-20261127-v001/` | 有效 3648×3648（画布 4096×4096，透明外边 RGBA），每节 16 片（4×4） | 新建 `sceneId=27`（`key=taixuan-temple`），启用 `hasAlpha=true` 与 RGBA32 纹理导入配置 |
| 地图 60000 | `15b3c195` `designs/pc-gallery-hd8x-20261124/60000/` | 4096×3072（不透明 `#363A43` RGB24），每节 12 片（4×3） | 新建 `sceneId=60000`（`key=map60000`），总览 2048×1536 RGB24 |

## 2. 设计分析

1. **多来源派生切片校验合同（`24000`）**：
   - 在 `MapDeliveryContract.cs` 与 `CurrentMapTilesManifest.cs` 新增 `sourceKind = "multi_source_derived_canvas"` 分支，完全向后兼容既有缺省或 `"single_native_source"` 清单。
   - `ValidateDerivedCanvasSource` 校验母图与等比放大底图的相对证据路径、SHA-256、像素尺寸与 `imageRect` 整数对齐，并强制至少 1 条真实生成回执（`max(nativeWidth, nativeHeight) >= tilePixels`，禁止放大母图 SHA 冒充原生回执）。
   - `ValidateDerivedTileSource` 逐片校验 `derivedFrom.masterSha256`、`sourcePixelRect` 与 `imageRect` 精确交集、`effectivePixels + paddingPixels == tilePixels²`，且严禁在多来源派生切片上伪填 `nativeSha256` / `nativePixels`。
2. **双节共享导航与零差集重合**：
   - 7 张新建导航地图通过人工审图多边形计划（`Docs/VerificationEvidence/<revision>/navigation-plan.json`）生成 `cellSize=0.5` MSB-first 紧凑位图，并与全分辨率节庆像素差集逐格比对确保 `diffOverlap=0`、`componentCount=1`；其中 `24000` 同时叠加 `spring-499`、`midautumn-496`、`midautumn-497` 三版差集。
   - `11005` 完整保留交付包中经验证的单连通 `688×482` `walkmask.txt`，提取 8 处内点地标与 4 处阻挡探针写入 `navigation.json` 与 `navigation-plan.json`，无缝接入 Recast 烘焙与全仓测试。
3. **主城 `sceneId=1` 从临时碧渊水宫切换至正式归元城**：
   - 客户端 `catalog.json` 移除 `assetKey`/`assetSceneId` 重定向；服务端 `BaseScene.xlsx` 更新 `id=1` 导航路径与出生点 `(64.0, 150.0, 0.0)`；`MysteryMerchantSpot.xlsx` 第 1–6 行与客户端 `CityNpcModels.cs` 8 名原创 NPC 同步迁入归元城经检验的纯可走内点（`interior3=True`、NPC 间距 ≥ 32.5m、与神秘商人间距 ≥ 18.44m，零第三方版权旧名）。
   - 碧渊水宫 `sceneId=5` 保持原样独立可用；Java `ConfigSceneTables.java` 的旧 `sceneId=1 -> 5` 临时映射路径不再触发。

## 3. 思想分析

- **单一事实源与跨仓强校验**：导航掩码以客户端审图后的 `navigation-plan.json` + `walkmask.txt` 为唯一源头，C++ `prepare_batch_20261129_maps.py` 校验全部 SHA-256 后经 `navmesh_baker.exe` 烘焙出 `scene.bin` + `scene.bin.mask` + `scene.bin.sha256`（强门禁 `mismatches=0`、`cross_component_bridges=0`）；配表以 C++ `data/*.xlsx` 经 `dev.bat export` 生成的 `.pb`/`.json` 为唯一源头，再同步到客户端、Java 与 Python 服务端。
- **宁缺毋滥与契约显式化**：对 `24000` 多来源拼图不伪造假单一 `nativeSha256`，而是以显式 `multi_source_derived_canvas` 类型在解析器与单元测试中长期守护；对不足 1024px 的 `02000` 概览图从正式运行切片等比派生总览，确保不触发客户端纹理尺寸门禁。

## 4. 漏洞分析与规避

| 风险点 | 规避措施 |
|---|---|
| `02000` 原附 `layout.png` 为 850×1020，低于客户端 `>= 1024` 断言 | 由 10×12 正式切片 Lanczos 等比派生 2560×3072 RGB24 `layout.png`；`04000`/`06000` 同理分别派生 3584×4096、2560×1536 |
| `02000`（原备注含旧 IP 镇名）触发客户端去版权化红线 | 玩家可见名称统一为「地图 02000」，描述文案零涉旧 IP 词 |
| `24000` 中 `mid497-table.generation.json` 高为 955（宽 1647） | 生成回执维度门禁检查 `Math.Max(nativeWidth, nativeHeight) >= tilePixels` |
| 大地图或窄门洞在 Recast 体素化下出现边界 1 格误差 | `navmesh_baker.exe` 强制全格校验 `mismatches=0`；`map02000` 采用 `cs=0.125`，`map24000`/`map60000` 采用 `cs=0.0625`，全 8 图 0 误差通过 |
| 切换 `sceneId=1` 导致神秘商人/NPC 落到不可走区域或与测试断言冲突 | 全部 6 商人点与 8 NPC 点做 3 格内缩可走性校验并同步更新 `MysteryMerchantSpot.xlsx`、`CityNpcModels.cs`、`CityNpcPlayTests.cs` 及四仓 scene 1 回归测试 |
| 本机多仓存在其他在途未提交改动 | 严格按文件边界增量修改，禁止 `git checkout`/`reset` 或擅自 `git push` |

## 5. 步骤分析

1. **图仓审计与视觉坐标勘测**：核验 10 目录 LFS 实图与 SHA-256，生成带网格与节庆差集高亮的审图底图。
2. **客户端多来源切片契约升级**：扩展 `MapDeliveryContract.cs`、`CurrentMapTilesManifest.cs` 与 `MapDeliveryContract` 独立测试工程。
3. **导航规划与可视化 QA**：为 7 张地图编写多边形导航计划并通过全分辨率差集检验与叠加图肉眼复核；为 `11005` 封装预构建单连通掩码地标；核验归元城 6 商人点与 8 NPC 点。
4. **客户端 8 图落盘与 UI/测试适配**：安装双节切片、总览、清单、`.meta`、离线场景、验证证据，更新 `catalog.json`、`.gitattributes`、预览菜单、世界地图 UI、NPC 模型及 5 个 EditMode 测试文件。
5. **C++ 服务端烘焙、导表与回归**：注册并执行 `prepare_batch_20261129_maps.py` 烘焙 8 图，更新 `BaseScene`/`World`/`MysteryMerchantSpot` 表并执行 `dev.bat export`，回同步客户端 `.pb` 表并补齐 C++ GTest。
6. **Java / Python 对账服同步**：通过 `ContractSync.java --scope current-maps` 与 Python 同步更新两套服务端配表、导航网格与回归测试。
7. **四仓全量编译与自动化核验**：依次跑通客户端契约测试与 Roslyn/GUID/完整性检查、C++ `bag_test` 与静态护栏、Java `ContractSync --check` 与 Maven `game-scene` 测试、Python 导航测试。

## 6. 执行步骤与产物清单

- **客户端（`mmorpg-client`）**：
  - 契约升级：`Assets/Scripts/World/CurrentMaps/MapDeliveryContract.cs`、`CurrentMapTilesManifest.cs`、`tools/tests/map_delivery_contract/Program.cs`
  - 资产目录：`Assets/Resources/World/QdaoMaps20261102/{main,map02000,map04000,map06000,map11005,map24000,taixuan-temple,map60000}/` 与 `catalog.json`
  - 离线走图场景：`Assets/Scenes/World/{GuiyuanCity,Map02000,Map04000,Map06000,Map11005,Map24000,TaixuanTemple,Map60000}.unity`
  - 验证证据：`Docs/VerificationEvidence/{guiyuan-rebuild-20261127,map09-02000-hd8x-20261128-v001,pc04000-hd-20261128-v001,pc06000-festivals-20261128,original20261127,festival24000s499m496,taixuan-temple-dual-20261127-v001,pc60000-hd8x-20261124}/`
  - UI/NPC/表与测试：`Assets/Editor/FestivalMapPreviewMenu.cs`、`CityTravelUiRoot.cs`、`CityTravelWindow.WorldMapV2.cs`、`CityNpcModels.cs`、`Assets/StreamingAssets/Tables/{basescene,world,mysterymerchantspot}.pb` 及 5 份 EditMode 测试
- **C++ 权威服（`xuanming-server-mmo-cpp`）**：
  - 烘焙目录：`data/scene_nav_bin/current_maps/{main,map02000,map04000,map06000,map11005,map24000,taixuan-temple,map60000}/<revision>/`
  - 配表与导出：`data/{BaseScene,World,MysteryMerchantSpot}.xlsx` -> `generated/tables/`（`manifest.json` 升至 v134）
  - 脚本与测试：`tools/navmesh_baker/prepare_batch_20261129_maps.py`、`cpp/tests/bag_test/{festival_navigation_test,scene_spawn_test}.cpp`
- **Java 对账服（`xuanming-server-mmo`）**：`ContractSync.java --scope current-maps`、`CurrentMapNavigation.java`、`ConfigSceneTables.java`、`ConfigSceneTablesTest.java`、`CurrentMapNavigationTest.java`、`PARITY.md`
- **Python 对账服（`xuanming-server-mmo-python`）**：`src/xuanming/data/tables/`、`src/xuanming/data/nav/current_maps/`、`tests/test_navigation.py`
