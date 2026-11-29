# 云霄天宫（`yunxiao-palace` / 场景 8）双版服务端导航与联机配表接入设计方案

> 日期：2026-11-28  
> 适用仓库：`xuanming-server-mmo`（C++/Go 权威仓）、`xuanming-server-mmo`（Java 平行仓）、`xuanming-server-mmo-python`（Python 平行仓）、`mmorpg-client`（Unity 客户端）

---

## 1. 需求分析

1. 承接图仓提交 `0186eff1fdc20ffa4f9986865bb6e0b52b2bc8b3` 的云霄天宫（`original:yunxiao-palace`，`designs/yunxiao-palace-festivals-20261127-v001/`）春节/中秋双节正式交付（`6144×6144` 不透明 RGB 整图 + 双节共 72 张 `1024×1024` 切片，159 个清单文件全部通过 SHA-256 核验），将世界槽位 `sceneId = 8` 从碧渊水宫临时占位升级为云霄天宫正式联机场景。
2. 人工视觉审图绘制保守通行掩码（`384×384`、`cellSize = 0.5`、`13,964` 单连通可走格），完整贯通西南山门、中央太极坪、练功场及后露台环路、荷池拱桥与荷亭露台、上下两座跨崖桥、主殿广场、钟亭平台与东南工坊折返阶，同时严格阻挡云海悬崖、瀑布、荷池水面、石护栏、灯柱、战鼓、三座木人桩、木箱、主殿铜香炉、双节主殿侧边装饰（春节元宝 / 中秋玉兔月饼案台）、大钟亭内及工坊桌箱。
3. 离线烘焙 C++ 权威 Recast `scene.bin`（MSET）+ `scene.bin.mask`（FMASK）+ `scene.bin.sha256` 双行校验和，更新 `BaseScene.xlsx` 第 8 行（`World.xlsx` 已有 `id = 8, scene_id = 8`），同步客户端表数据、Java 服务端（`ContractSync --scope current-maps`）与 Python 服务端，形成四仓联机闭环。

---

## 2. 设计分析

### 2.1 场景身份与坐标契约

- 场景编号：`sceneId = 8`（`key = "yunxiao-palace"`，`name = "云霄天宫"`，`revision = "yunxiao-palace-20261128-v001"`），接管 `BaseScene.xlsx` 槽位 `8` 与 `World.xlsx` 既有行 `(8, 8)`，与 `1..7`、`18000`、`20000` 零冲突。
- 世界与有效矩形（全无填充不透明画布，`32 px/u` 精确二进制浮点）：
  - `worldRect = (0, 0, 192, 192)`，`effectiveWorldRect = (0, 0, 192, 192)`，`imageRect = (0, 0, 6144, 6144)`（`6×6` 块 `1024×1024` RGB 切片，每块 `32×32` 世界单位）。
  - 走图栅格：`384×384`（`cellSize = 0.5`，`16 px/cell`，`13,964` 可走格，单连通分量，`maskBytes = 18,432`，`walkmaskPackedSha256 = 95d028637cccbc730186f3bbee400a4d1d8b2e32a3356750c7ce0c117d0d0a47`，28 地标、17 连通路径、30 阻挡探针）。
- 坐标换轴遵循 `nav.h` / `WorldCoordinateConverter` 唯一契约（服务端 Z-up `(x, y, z) = Unity (z, x, y)`）：
  - 出生点（中央太极坪正中，像素 `[2560, 3808]`）：
    - Unity：`(80.0, 0.0, 73.0)`
    - 服务端 `BaseScene.xlsx` 行 `8`：`spawn_x = 73, spawn_y = 80, spawn_z = 0`（精确整数，零往返浮点误差）。

### 2.2 导航烘焙体素精度（`--cs 0.125`）

- 实测 `--cs 0.25` 在 `0.5m` 栅格斜向台阶凹角处产生 `78` 格 Recast 轮廓外溢并被烘焙器安全拒写；切至 `--cs 0.125`（每导航格 `4×4` 体素）后，Recast 生成 `scene.bin`（`199,168` 字节）与 `scene.bin.mask`（`36,909` 字节），全部 `147,456` 格 `mismatches = 0`、单连通分量 `13,964` 格 `cross_component_bridges = 0`、全部 `28` 个地标探针准确落网。

### 2.3 四仓协同边界

- **Unity 客户端（`mmorpg-client`）**：经 `tools/import_festival_maps.py import` 登记 `catalog.json`（`clientOnly: false`、`defaultAppearance: spring` + `mid-autumn`），补齐 `YunxiaoPalace.unity` 离线走图场景、`FestivalMapPreviewMenu` 菜单项、`CityTravelUiRoot` / `CityTravelWindow.WorldMapV2` 地点名称与文案、`.gitattributes` `-text` 规则、`CurrentMapTests` / `FestivalRegionMapTests` 单测及 `Assets/StreamingAssets/Tables/basescene.pb`。
- **C++/Go 权威服务端（`xuanming-server-mmo-cpp`）**：新增 `tools/navmesh_baker/prepare_yunxiao_palace.py`，落盘 `data/scene_nav_bin/current_maps/yunxiao-palace/yunxiao-palace-20261128-v001/`，更新 `BaseScene.xlsx` 行 `8` 并由导表器生成双端 `basescene` 产物，补齐 `FestivalNavigationTest` 与 `SceneSpawnTest` 场景 8 用例。
- **Java 独立服务端（`xuanming-server-mmo`）**：执行 `ContractSync --scope current-maps` 与 `--check` 同步 `basescene.pb`、`manifest.json`、`config-data/navmesh/current_maps/yunxiao-palace/yunxiao-palace-20261128-v001/` 与 `contract/SOURCE.properties`，在 `CurrentMapNavigation.java` 补充 `YUNXIAO_PALACE_FOLDER` 常量并在 `ConfigSceneTablesTest` / `CurrentMapNavigationTest` 补齐场景 8 回归断言，登记 `PARITY.md`。
- **Python 独立服务端（`xuanming-server-mmo-python`）**：同步 `basescene.{json,pb}`、`manifest.json` 及 `src/xuanming/data/nav/current_maps/yunxiao-palace/yunxiao-palace-20261128-v001/` 导航资产，补充 `tests/test_navigation.py` 场景 8 寻路与阻挡用例。

---

## 3. 思想分析

- **零核心逻辑侵入**：C++/Go/Java/Python 四端完全复用 `VersionedMask`（MSET + FMASK + 双行 SHA-256）与 `BaseScene`/`World` 数据驱动链路，不引入硬编码场景分支。
- **双节同源与失败关闭**：春节与中秋共用经视觉叠图复核且 SHA-256 绑定的同一份 `walkmask.txt`，主殿与山门双节装饰差集全部位于阻挡区外或显式阻挡盒内，四仓任一摘要/掩码失配即启动拒载。
- **最小完整改动**：仅替换世界槽位 `8`，保留灵潮 1+3 默认池及各仓并行未提交工作区（含场景 7 灵禾渡在途产物）零干扰。

---

## 4. 漏洞分析

1. **Windows Git `core.autocrlf` 导致 `tiles.json` 换行符漂移**：检出图仓时 `appearance/*/tiles.json` 被转成 CRLF 导致与 `delivery.json` 字节数差 484 字节；已在准备导入清单时直接取图仓提交 `0186eff1fdc` 原始 LF blob 并通过 159/159 逐文件 SHA-256 校验，同时在客户端 `.gitattributes` 登记 `-text` 防止后续检出篡改。
2. **练功场大鼓西侧死角孤岛与后露台屋脊走廊**：初版多边形在战鼓西侧与木箱间形成 29 格不可达死角，且右灯柱阻挡盒过深挤压后露台走廊；经高倍叠图审查已将练功场西界收敛至大鼓东缘、将灯柱阻挡盒对齐底座真实地脚，确保全图严格单连通（`componentCount = 1`）。
3. **双节装饰安全隔离**：对比 `neutral.png` 与 `spring/whole.png`、`mid-autumn/whole.png` 逐像素差集，确认所有装饰位于主殿屋檐/墙柱/东侧案台及山门墙柱；主殿东侧春节元宝与中秋玉兔月饼案台统一由 `main-hall-festival-props` 阻挡盒覆盖，避免节庆切换产生穿模。
4. **本地 `protoc` 版本噪声隔离**：`BaseScene.xlsx` 仅改数据行零 schema 变更，运行导表器后核对并清理非数据表噪声改动，严禁污染 C++ 生成头版本宏。

---

## 5. 步骤分析

1. 通过独立只读 worktree 检出图仓 `0186eff1fdc` 并执行 Git LFS 拉取，核验 159/159 文件 SHA-256。
2. 生成高分辨率坐标网格图与双节差集图，人工绘制保守通行与阻挡多边形，经绿膜叠图多轮审查确认单连通与零越界。
3. 运行 `mmorpg-client/tools/import_festival_maps.py import` 正式导入双节资源，补齐场景文件、菜单、世界地图文案、`.gitattributes` 与客户端单测。
4. 新增并运行 `tools/navmesh_baker/prepare_yunxiao_palace.py`（`--cs 0.125`），更新 `BaseScene.xlsx` 第 8 行并运行官方导表器，同步客户端 `basescene.pb`。
5. 补齐 C++ 单测、设计文档、`docs/PROGRESS.md` 与 `docs/README.md`，同步 Java 与 Python 服务端契约与单测。
6. 在四仓执行实际编译与自动化测试验证并汇报真实验证证据。

---

## 6. 执行步骤

1. 核验图仓 `0186eff1fdc` 并生成 `Docs/VerificationEvidence/yunxiao-palace-20261128-v001/{batch,selection,navigation-plan}.json`，执行 `import_festival_maps.py import` 与 `verify`。
2. 补齐客户端 `YunxiaoPalace.unity`、`FestivalMapPreviewMenu.cs`、`CityTravelUiRoot.cs`、`CityTravelWindow.WorldMapV2.cs`、`.gitattributes`、`CurrentMapTests.cs` 与 `FestivalRegionMapTests.cs`。
3. 编写并运行 `tools/navmesh_baker/prepare_yunxiao_palace.py` 烘焙场景 8 严格导航。
4. 更新 `data/BaseScene.xlsx` 第 8 行并执行 `python tools/data_table_exporter/run.py`，同步客户端 `tools/sync_tables.ps1`。
5. 补齐 C++ `festival_navigation_test.cpp` / `scene_spawn_test.cpp`、本设计文档、`docs/PROGRESS.md` 与 `docs/README.md`。
6. 同步 Java（`ContractSync --scope current-maps` + `--check`、`CurrentMapNavigation.java`、单测、`PARITY.md`）与 Python（表数据、导航包、`tests/test_navigation.py`）。
7. 运行四仓编译与测试门禁并记录结果。
