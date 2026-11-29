# 18000 山顶雪区（`summit-snow` / 场景 18000）双版服务端导航与联机配表接入设计方案

> 日期：2026-11-28  
> 适用仓库：`xuanming-server-mmo`（C++/Go 权威仓）、`xuanming-server-mmo`（Java 平行仓）、`xuanming-server-mmo-python`（Python 平行仓）、`mmorpg-client`（Unity 客户端）

---

## 1. 需求分析

1. 承接图仓提交 `69b44b971160d97a1b4f6fddb6e42a127fcbdefa` 的 `pc:18000` 山顶雪区（`designs/client18000-summit-hd8x-20261127-v001/`）春节/中秋双节正式交付（`7240×9050` 高清母图，覆盖原 `6400×7200` 端游底图半开区域 `[3072, 0, 5632, 3200)`），完成客户端与全栈服务端正式联机接入（`sceneId = 18000`）。
2. 离线烘焙 C++ 权威 `scene.bin`（MSET）+ `scene.bin.mask`（FMASK）+ `scene.bin.sha256` 双行校验和，与客户端双节共用 `320×360` 走图掩码逐格零失配。
3. 在 `BaseScene.xlsx` 与 `World.xlsx` 同步登记行 `id = 18000`，经官方导表器生成双端 `basescene` / `world` 产物，并通过 Java `ContractSync --scope current-maps` 与 Python 服务端同步表与导航数据，同步客户端 `Assets/StreamingAssets/Tables/{basescene,world}.pb`，形成跨端联机进图闭环。

---

## 2. 设计分析

### 2.1 场景身份与坐标契约

- 场景编号采用 `sceneId = 18000`（`key = "summit-snow"`，`name = "山顶雪区"`，`revision = "pc18000-summit-hd8-20261128"`），与现有 `BaseScene` 1–21、`20000` 及 `festival_maps_20261109.json`、`authored_maps_20261112.json` 零冲突。
- `BaseScene.xlsx` 追加行 `id = 18000`（绑定 `data/scene_nav_bin/current_maps/summit-snow/pc18000-summit-hd8-20261128/scene.bin`），`World.xlsx` 同步追加行 `id = 18000, scene_id = 18000`，使 C++ `RequestZoneTravel`、Go `scene_manager`、Java `game-scene`/`game-scene-manager` 与 Python 场景服自动放行并建立场景 18000 世界分线。
- 坐标换轴遵循 `nav.h` / `WorldCoordinateConverter` 唯一契约（服务端 Z-up `(x, y, z) = Unity (z, x, y)`）：
  - Unity 出生点：`(148.4375, 0.0, 249.84375)`（像素 `[3800, 2820]`，圆台西南雪道正中）
  - 服务端 `BaseScene.xlsx` 行 `18000` 出生点：`spawn_x = 249.84375, spawn_y = 148.4375, spawn_z = 0.0`
- 世界与有效矩形（全二进制精确浮点）：
  - `worldRect = (0, 0, 320, 360)`（`8×9` 块 1024px 切片 = 每块 `40×40` 世界单位，`25.6 px/u`）
  - `effectiveWorldRect = (0, 6.484375, 282.8125, 353.515625)`（对应 `7240×9050` 有效画幅，裁除右侧 `952 px` 与底部 `166 px` edge-clamp 填充边）
  - 走图栅格：`320×360`（`cellSize = 1.0`，`12,464` 可走格，单连通分量，24 地标探针、23 连通路径、16 阻挡探针）

### 2.2 导航烘焙体素精度（`--cs 0.125`）

- 沿用青岚镇与水车庭院验证的 `--cs 0.125` 精细体素，准确覆盖 `effectiveWorldRect` 右/底亚格边条（`0.8125u` / `0.515625u`）。
- 实测 Recast 生成 `scene.bin`（`222,320` 字节）与 `scene.bin.mask`（`28,862` 字节），全部 `115,200` 格 `mismatches=0`、单连通分量 `12,464` 格 `cross_component_bridges=0`、全部 `24` 个地标探针准确落网。

### 2.3 多版服务端同步

- **Java 独立服务端（`xuanming-server-mmo`）**：运行 `ContractSync --scope current-maps` 与 `--check` 同步 `basescene.pb`、`world.pb`、`manifest.json`、`config-data/navmesh/current_maps/summit-snow/pc18000-summit-hd8-20261128/` 与 `SOURCE.properties`，在 `CurrentMapNavigation.java` 补充 `SUMMIT_SNOW_FOLDER` 常量并在 `ConfigSceneTablesTest` / `CurrentMapNavigationTest` 补齐场景 18000 回归用例，同步记录 `PARITY.md`。
- **Python 独立服务端（`xuanming-server-mmo-python`）**：同步 `basescene.{json,pb}`、`world.{json,pb}`、`manifest.json` 及 `src/xuanming/data/nav/current_maps/summit-snow/pc18000-summit-hd8-20261128/` 导航资产并验证场景 18000 装载与寻路/阻挡。

---

## 3. 思想分析

- **零核心逻辑侵入**：C++/Go/Java/Python 四端完全复用 `VersionedMask`（MSET + FMASK + 双行 SHA-256）与 `World` / `BaseScene` 数据驱动链路，无需新增场景硬编码分支。
- **双端同源、失败关闭**：同一份 SHA-256 绑定的 `walkmask.txt` 与 `source.json` 贯穿客户端、C++、Java、Python，任何哈希或边界失配均在启动/装载阶段拒启。
- **最小完整改动**：仅纳入 `18000` 山顶雪区正式产物，不触碰独立暂停的西北云山秋区域，亦不干扰仓库内其他并行未提交改动。

---

## 4. 漏洞分析

1. **`BaseScene.xlsx` 与 `World.xlsx` 必须双表同步**：缺 `World` 表登记会导致 C++ `RequestZoneTravel`、Go `scene_manager` 与 Java `ConfigSceneTables` 拦截联机进图；已双表登记 `id = 18000`。
2. **本机 WinGet `protoc 35.0` 版本头污染风险**：仅修改数据行、零 schema 变更；导表后已校验并还原仅因 `7.35.1 -> 7.35.0` 变动的生成代码目录，只保留 `basescene.{json,pb}`、`world.{json,pb}`、`client_tables/{basescene,world}.pb` 与 `manifest.json`。
3. **有效画幅外填充区与中秋圆台玉兔案台越界**：右侧 `x >= 282.8125`、底部 `z < 6.484375` 以及圆台东北角中秋玉兔月饼案台（服务端 `(268.59375, 182.8125)`）、雪池水面与双石像均在 C++ / Java / Python / 客户端四端严格阻挡并写入自动化断言。
4. **并发未提交工作区隔离**：四个仓均存在其他专题并行未提交改动，每次写回前后均经 `git status` 核对，严禁回退或覆盖无关文件。

---

## 5. 步骤分析

1. 新增 `tools/navmesh_baker/prepare_summit_snow.py`（默认 `--cs 0.125`），核验客户端双节产物并烘焙场景 18000 `scene.bin` / `.mask` / `.sha256` / `import-receipt.json`。
2. 更新 `data/BaseScene.xlsx` 与 `data/World.xlsx` 追加行 `18000`，运行 `tools/data_table_exporter/run.py` 导出并清理 `protoc` 版本头噪声，同步客户端 `Assets/StreamingAssets/Tables/{basescene,world}.pb`。
3. 补充 C++ `festival_navigation_test.cpp` 与 `scene_spawn_test.cpp` 场景 18000 用例、落盘本设计文档、追加 `docs/PROGRESS.md` 并更新 `docs/README.md`。
4. 在 Java 仓执行 `ContractSync --scope current-maps` 与 `--check`，补充 `CurrentMapNavigation.SUMMIT_SNOW_FOLDER`、单测与 `PARITY.md`。
5. 在 Python 仓同步 `basescene` / `world` / `manifest.json` 与 `summit-snow` 导航包并跑测。
6. 串行重编并实跑 C++ `bag_test.exe`（`SceneSpawnTest.*:FestivalNavigationTest.*`）与 `scene.exe --validate-tables`、Go `scene_manager` 测试、Java `game-scene` / `game-scene-manager` 测试、Python 导航测试及客户端编译与单测。

---

## 6. 执行步骤

1. 编写并执行 `python tools/navmesh_baker/prepare_summit_snow.py`，核验 `115,200` 格零失配、`12,464` 单连通格与 24 地标探针全通。
2. 更新 `data/BaseScene.xlsx` 与 `data/World.xlsx` 并执行 `python tools/data_table_exporter/run.py`，仅保留数据表产物，同时在客户端运行 `tools/sync_tables.ps1`。
3. 补齐 C++ 单测、设计文档、`docs/PROGRESS.md` 与 `docs/README.md`（`gen_docs_index.py`）。
4. 同步 Java 与 Python 服务端契约、常量与单测。
5. 运行四仓编译与测试验证并记录真实结果。
