# 桂灯集（`guideng-market` / 场景 9）、地图 19003（`map19003` / 场景 19003）与碧渊水宫 `v2` 四仓导航接入设计方案

> 日期：2026-11-28  
> 适用仓库：`xuanming-server-mmo`（C++/Go 权威仓）、`xuanming-server-mmo`（Java 平行仓）、`xuanming-server-mmo-python`（Python 平行仓）、`mmorpg-client`（Unity 客户端）

---

## 1. 需求分析

1. 补齐 2026-11-28 当日客户端已接入但服务端尚未闭环的全部地图导航与配表：
   - **桂灯集（`guideng-market`，`sceneId = 9`，`guideng-market-20261128-v001`）**：基于 `OriginalMapPreview20261124/guideng-market/festivals-20261127-v001/` 春节/中秋双节底图（`4096×2731`），构建正式 `QdaoMaps20261102` 切片包与共享保守走图掩码，接管 `BaseScene`/`World` 槽位 `id = 9`（场景 `8` 已分配给云霄天宫），且完整保留原预览目录不动。
   - **地图 19003（`map19003`，`sceneId = 19003`，`pc19003-hd8-20261128`）**：将客户端既有的 `QdaoMaps20261102/map19003/pc19003-hd8-20261128` 双节包从 `clientOnly: true` 升级为正式联机地图，烘焙 C++ 权威导航并在 `BaseScene.xlsx` / `World.xlsx` 新增行 `19003`。
   - **碧渊水宫 `biyuan-body-20261127-v2`（场景 `1, 5, 10..16`）**：客户端 `catalog.json` 与 C++ `data/scene_nav_bin/` 已升级至 `v2`，而 `BaseScene.xlsx`、Java 与 Python 仍停留在 `20261123`；将配表与三端服务端统一收口到 `v2`。
   - **云霄天宫（`yunxiao-palace`，`sceneId = 8`）**：同步纳入 Python 平行仓并保持四仓表数据字节一致。
2. 烘焙 C++ Recast `scene.bin`（MSET）+ `scene.bin.mask`（FMASK）+ `scene.bin.sha256` 双行校验和，同步 Java / Python / Unity 四仓表产物并编译重启运行中的 Docker 调试服务端，确保线上实跑容器立即加载全部今日新图。

---

## 2. 设计分析

### 2.1 桂灯集（场景 9，`guideng-market-20261128-v001`）

- **画布与有效区域**：原双节底图 `4096×2731`，按 `4×3` 块 `1024×1024` 切片生成 `4096×3072` 运行画布（底部 `341px` 沿 `y = 2730` 边缘延展，零黑边），比例 `25.6 px/u`：
  - `worldRect = (0, 0, 160, 120)`
  - `effectiveWorldRect = (0, 13.3203125, 160, 106.6796875)`（精确二进制浮点）
  - 走图栅格：`160×120`（`cellSize = 1.0`，`2,104` 可走格，单连通分量 `componentCount = 1`）
- **通行拓扑与双节隔离**：完整贯通西南石桥桥面、西南官道、绸缎庄前、中心广场、北石巷与民居小院、东茶馆门前、东北牌坊官道、南侧陶铺与糕点铺环街；严格避开河道水面、桥护栏、木手推车、店铺台阶与柜台、广场中心树、南侧礁石及春节/中秋东侧店铺差异修改区（`bbox = (2461, 584, 3974, 2097)`），确保双节共用同一掩码零穿模。
- **出生点（中心广场中段）**：
  - Unity：`(85.15625, 0.0, 62.96875)`
  - 服务端 `BaseScene.xlsx` 行 `9`：`spawn_x = 62.96875, spawn_y = 85.15625, spawn_z = 0`。
- **导航烘焙**：`tools/navmesh_baker/prepare_guideng_market.py`（`--cs 0.125`）烘焙 `data/scene_nav_bin/current_maps/guideng-market/guideng-market-20261128-v001/scene.bin`（`63,408` 字节，`19,200` 格 `mismatches = 0`，`cross_component_bridges = 0`，13 地标探针全通）。

### 2.2 地图 19003（场景 19003，`pc19003-hd8-20261128`）

- **既有客户端掩码升格**：复用客户端 `QdaoMaps20261102/map19003/pc19003-hd8-20261128` 双节共享 `240×120` 严格掩码（`cellSize = 1.0`，`6,136` 可走格，单连通分量），将 `catalog.json`、双节 `source.json` / `navigation.json` 与验收清单升格为 `clientOnly: false, authoritativeServerRegistered: true, serverNavigationPublished: true` 并重算 SHA-256 摘要。
- **出生点**：
  - Unity：`(125.0, 0.0, 51.25)`
  - 服务端 `BaseScene.xlsx` 行 `19003`：`spawn_x = 51.25, spawn_y = 125.0, spawn_z = 0`；并在 `World.xlsx` 追加 `(id = 19003, scene_id = 19003)`。
- **导航烘焙**：`tools/navmesh_baker/prepare_map19003.py`（`--cs 0.125`）烘焙 `data/scene_nav_bin/current_maps/map19003/pc19003-hd8-20261128/scene.bin`（`117,688` 字节，`28,800` 格 `mismatches = 0`，`cross_component_bridges = 0`，19 地标探针全通）。

### 2.3 碧渊水宫 `v2` 与四仓对齐

- `BaseScene.xlsx` 行 `1, 5, 10..16` 的 `nav_bin_file` 统一更新为 `data/scene_nav_bin/current_maps/biyuan-water-palace/biyuan-body-20261127-v2/scene.bin`（出生点仍为 `(58.5, 222.5, 0)`）。
- 导表时将 `third_party/protobuf/install_vs2026_dbg/bin`（`libprotoc 35.1`）置于 `PATH` 首位，消除 WinGet `protoc 35.0` 生成头版本宏噪声；导表产物 `basescene.pb` / `world.pb` 同步到 C++ server、C++ `client_tables`、Unity `StreamingAssets/Tables`、Java（`ContractSync --scope current-maps`）与 Python（`src/xuanming/data/`）五处并校验 SHA-256 字节一致。

---

## 3. 思想分析

- **零新分支、纯数据驱动**：四端继续复用既有 `VersionedMask`（MSET + FMASK + 双行 SHA-256）与 `BaseScene`/`World` 驱动链路；客户端新增的桂灯集仅补充目录条目、场景与文案，不改运行时架构。
- **向后兼容旧预览测试**：完整保留 `OriginalMapPreview20261124/guideng-market/`，确保现有预览契约测试零回归。
- **可复现烘焙与失败关闭**：每个新地图配备独立 `prepare_*.py` 脚本校验双节摘要一致与单连通，四仓任一掩码或摘要不一致即拒载。

---

## 4. 漏洞分析

1. **并发会话场景号冲突**：场景槽位 `8` 已被同期云霄天宫占用；动手前核对各仓 `catalog.json` 与 `BaseScene.xlsx`，为桂灯集分配下一空槽 `9`，避免覆盖。
2. **桂灯集西南桥栏与南街窄口断连**：初版阻挡多边形曾分别裁到桥面与南街陶铺北侧，导致多连通分量或探针断路；经高倍绿膜叠图多轮修正并实测全部 13 地标与 14 条跨区路线，确保严格 `componentCount = 1` 且贴齐真实墙脚与桥栏。
3. **`protoc 35.0` vs `35.1` 宏污染**：本机默认 `PATH` 上 WinGet `protoc 35.0` 会改写数百个 `.pb.{cc,h}` 的 `PROTOBUF_VERSION` 宏；固定以仓库 `third_party/protobuf/install_vs2026_dbg/bin/protoc.exe` 导表后彻底清零噪声。
4. **运行中 Docker 容器镜像陈旧**：本机 `xuanming-debug-*` 容器构建于当日早间（全部新图合入前），且 `Dockerfile.cpp` / `Dockerfile.go` 将 `data/scene_nav_bin/` 与 `generated/tables/` 直接打包进镜像，必须通过 `tools/scripts/rebuild_docker_debug.py` 重建镜像并重启容器，单靠宿主机改文件不会生效。

---

## 5. 步骤分析

1. 制作并视觉复核桂灯集 `160×120` 保守通行掩码，安装 `QdaoMaps20261102/guideng-market/guideng-market-20261128-v001/`、`GuidengMarket.unity` 与验收证据；将 `map19003` 客户端条目升格为 `clientOnly: false`，更新客户端 UI 与 EditMode 单测。
2. 编写并运行 `prepare_guideng_market.py` 与 `prepare_map19003.py` 烘焙 C++ 权威 `scene.bin` + `.mask` + `.sha256`。
3. 更新 `BaseScene.xlsx`（场景 `1, 5, 9, 10..16, 19003`）与 `World.xlsx`（新增 `19003`），使用 `protoc 35.1` 运行官方导表器并同步 Java、Python 与 Unity 四仓，核验五处 `.pb` 字节一致。
4. 补齐 C++、Java、Python 导航与进图单测、设计文档、`docs/PROGRESS.md`、`docs/README.md` 与 Java `PARITY.md`。
5. 四仓执行静态检查、编译与自动化测试。
6. 通过 `tools/scripts/rebuild_docker_debug.py` 重建并重启 Docker 调试服务端，校验容器健康状态与场景加载日志。

---

## 6. 执行步骤

1. 安装桂灯集客户端双节资源、升级 `map19003` 为联机地图，并更新 `FestivalMapPreviewMenu.cs`、`CityTravelUiRoot.cs`、`CityTravelWindow.WorldMapV2.cs`、`.gitattributes` 及 `CurrentMapTests` / `CityTravelWindowTests` / `FestivalRegionMapTests`。
2. 运行 `prepare_guideng_market.py` 与 `prepare_map19003.py`（`--cs 0.125`）生成权威导航二进制与掩码。
3. 更新 `data/BaseScene.xlsx` 与 `data/World.xlsx`，带 `protoc 35.1` 运行 `python tools/data_table_exporter/run.py`，同步 Java（`ContractSync --scope current-maps` + `--check`）与 Python。
4. 补齐 C++ `festival_navigation_test.cpp` / `scene_spawn_test.cpp`、Java `CurrentMapNavigation.java` / `ConfigSceneTablesTest.java` / `CurrentMapNavigationTest.java` / `PARITY.md`、Python `tests/test_navigation.py` 及本设计文档与 `docs/PROGRESS.md` / `docs/README.md`。
5. 运行四仓编译与测试验证。
6. 执行 `tools/scripts/rebuild_docker_debug.py` 重建并重启 C++ 节点与依赖配表的 Go 服务，检查日志与 `rebuild_docker_debug.py check`。
