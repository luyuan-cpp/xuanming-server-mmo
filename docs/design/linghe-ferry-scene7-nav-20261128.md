# 灵禾渡（`linghe-ferry` / 场景 7）双版服务端导航与联机配表接入设计方案

> 日期：2026-11-28  
> 适用仓库：`xuanming-server-mmo-cpp`（C++/Go 权威仓）、`xuanming-server-mmo`（Java 平行仓）、`xuanming-server-mmo-python`（Python 平行仓）、`mmorpg-client`（Unity 客户端）

---

## 1. 需求分析

1. 承接图仓提交 `bff6f3b8f0dc0476a425cbbdb4b1f1a343f83b45` 的灵禾渡（`original:linghe-ferry`）春节/中秋双节正式交付（`6000×7200` 连续合成图及各 48 张 `1024×1024` 运行切片），启用既有 `World` / `BaseScene` 预留槽位 `id = 7`（替代临时碧渊水宫占位）。
2. 离线烘焙 C++ 权威 `scene.bin`（MSET）+ `scene.bin.mask`（FMASK）+ `scene.bin.sha256` 双行校验和，与客户端双节 `233×310` 走图掩码逐格零失配。
3. 经官方导表器同步 `BaseScene.xlsx` 行 `7` 至 C++/Go、Python 与 Unity 客户端，并通过 `ContractSync --scope current-maps` 同步至 Java 独立服务端，完成多端联机进图闭环。

## 2. 设计分析

### 2.1 场景身份与坐标契约
- `World.xlsx` 已预分配 `id = 7, scene_id = 7`，`go/scene_manager` 与 Java `game-scene-manager` 自动按 `World` 表创建场景 7 世界分线并承接 `EnterSceneC2S(scene_config_id=7)`，无需修改 `World.xlsx`。
- 坐标换轴遵循 `nav.h` / `WorldCoordinateConverter` 唯一契约（服务端 Z-up `(x, y, z) = Unity (z, x, y)`）：
  - Unity 出生点：`(56.667327880859375, 0.0, 134.8682403564453)`
  - 服务端 `BaseScene.xlsx` 行 `7` 出生点：`spawn_x = 134.8682403564453, spawn_y = 56.667327880859375, spawn_z = 0`
- 世界与有效矩形（Float32/Float64 逐位精确对齐 `17/300` 参考比例，误差 ≤ `4.8 mm`）：
  - `worldRect = (0.0, -56.2139892578125, 348.1640625, 464.21875)`（单块 1024px 切片 = `58.02734375 × 58.02734375` 世界单位）
  - `effectiveWorldRect = (0.0, 0.0, 340.00396728515625, 408.0047607421875)`（裁除右侧 144px 与底部 992px 透明填充边）
  - 走图栅格：`233×310`（`cellSize = 1.5`，`4,580` 可走格，单连通分量，23 地标、16 连通路径、32 阻挡探针）

### 2.2 导航烘焙体素精度（`--cs 0.25`）
- `effectiveWorldRect` 边缘单元均宽于 `0.78m`（远大于 `0.25m` 体素），实测 `--cs 0.25` 一次烘焙产出 `124,904` 字节 `scene.bin` 与 `18,162` 字节 `scene.bin.mask`，全部 `72,230` 格 `mismatches=0`、单连通分量 `4,580` 格 `cross_component_bridges=0`、23 个地标探针全部落网。

### 2.3 双版服务端同步
- **Java 独立服**：`java tools/ContractSync.java --mmorpg ../xuanming-server-mmo-cpp --scope current-maps` 单域同步 `basescene.pb`、`manifest.json`、`config-data/navmesh/current_maps/linghe-ferry/linghe-ferry-20261128-v001/{source.json,walkmask.txt}` 与 `contract/SOURCE.properties`；`ConfigSceneTables.java` 自动按 `loadVersionedCurrentMap` 装载场景 7，补充 `CurrentMapNavigation.LINGHE_FOLDER` 与 `ConfigSceneTablesTest`/`CurrentMapNavigationTest` 回归用例。
- **Python 平行服**：同步 `basescene.{json,pb}`、`manifest.json` 及 `src/xuanming/data/nav/current_maps/linghe-ferry/linghe-ferry-20261128-v001/` 导航契约文件。

## 3. 思想分析

- **零核心逻辑侵入**：C++ 复用 `NavDataContract::VersionedMask`，Java 复用 `loadVersionedCurrentMap`，Go/Java `scene_manager` 复用既有 `World` 槽位 7。
- **四仓同源、失败关闭**：同一份 SHA-256 绑定的 `walkmask.txt` 与 `source.json` 贯穿客户端与三版服务端，校验和缺失或失配直接拒载阻断入场。

## 4. 漏洞分析

1. **原碧渊占位出生点 `(58.5, 222.5, 0)` 落在灵禾渡河岸不可走区**：在 `SceneSpawnTest` 与 Java `ConfigSceneTablesTest` 验证进图自动安全回落至灵禾渡出生点 `(134.8682403564453, 56.667327880859375, 0)`。
2. **本机 WinGet `protoc` 版本噪声**：仅改动 `BaseScene.xlsx` 数据行（零 schema 变更），导表后已校验并还原 `generated/code` 与 `cpp/generated` 版本噪声目录，仅保留表数据产物。
3. **并发会话隔离**：不干扰并行的 `summit-snow`（场景 18000）及其他专题未提交改动。

## 5. 步骤分析

1. 新增 `tools/navmesh_baker/prepare_linghe_ferry.py` 并运行 `navmesh_baker.exe` 烘焙场景 7 严格导航。
2. 更新 `data/BaseScene.xlsx` 行 `7` 并运行官方导表器同步 C++/客户端 `basescene.pb`。
3. 补齐 C++ `festival_navigation_test.cpp` / `scene_spawn_test.cpp`、设计文档、`docs/README.md` 与 `docs/PROGRESS.md`。
4. 同步 Java 仓与 Python 仓并执行全链路编译和测试验证。

## 6. 执行步骤

1. 运行 `prepare_linghe_ferry.py`，确认 `72,230` 格 `mismatches=0` 与 23 地标探针全通。
2. 更新 `data/BaseScene.xlsx` 行 7，运行 `tools/data_table_exporter/run.py`，还原 protoc 版本噪声并核对客户端 `basescene.pb`。
3. 补齐 C++ 单测、设计文档、索引与进度记录。
4. 同步 Java 仓与 Python 仓，依次跑通 C++、Go、Java、Python 与客户端编译/契约测试。
