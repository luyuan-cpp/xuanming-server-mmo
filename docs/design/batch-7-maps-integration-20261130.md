# 七张高清地图四仓全量接入与严格导航设计（2026-11-30，配表 v130）

## 1. 背景与范围

对 Azure 图仓 `luyuacpp/image`（`main` 分支）累计交付并完成独立下载校验的 32 张地图逐项对账：其中 25 张（含 `20000` 宫观与水车两套资产，计 26 个 `catalog.json` 正式条目）此前已完成四仓全量接入；本批次收口剩余 **7 张**（1 张原图高清升级 + 6 张新增正式联机场景），并在 Unity 客户端补齐 `2048×2048` 切片导入与几何契约支持，在 C++ / Java / Python 三端服务端与客户端全量对齐 `v130` 配表与严格导航网格。

| 场景 ID | 键名 (`key`) | 名称 | Revision | Azure 提交 | 外观与切片规格 | `worldRect` / `effectiveWorldRect` (Unity m) | 栅格 / 可走格 / 连通域 | 出生点 Unity `(x,z)` / 服务端 `(x,y)` | Recast `--cs` / `scene.bin` |
|---|---|---|---|---|---|---|---|---|---|
| `3`（升级） | `village` | 月汐湾 | `yuexi-hd8x-20261128-v001` | `2ebd734d` | 春节+中秋，`9×8=72` 块 `2048²` RGB24 + `4608×4096` 总览 | `(0,0,288,256)` / `(0,29.671875,271.59375,226.328125)` | `576×512 @ 0.5m` / `21,368` / `1` | `(67.0, 152.0)` / `(152.0, 67.0)` | `0.125` / `190,616 B` |
| `25` | `taoliu-forest` | 桃柳林 | `taoliu-forest-20261128-hd8` | `c6a726df` | 春节+中秋，`5×3=15` 块 `1024²` RGB24 + `2560×1536` 总览 | `(0,0,160,96)` / `(0,8.3125,140.125,87.6875)` | `320×192 @ 0.5m` / `5,775` / `1` | `(67.5, 57.875)` / `(57.875, 67.5)` | `0.125` / `100,288 B` |
| `1007` | `map01007` | 地图 01007 | `pc01007-hd8-20261128` | `2abea724` | 春节+中秋，`14×9=126` 块 `1024²` RGB24 + `3584×2304` 总览 | `(0,0,224,144)` / `(0,5.953125,224,138.046875)` | `448×288 @ 0.5m` / `12,998` / `1` | `(112.1875, 64.0)` / `(64.0, 112.1875)` | `0.125` / `226,480 B` |
| `5000` | `map5000` | 天墉城街区 | `streetplazav002` | `47e0306a` | 春节+中秋，`10×7=70` 块 `1024²` RGB24 + `5120×3584` 总览 | `(0,0,409.6,286.72)` / `(0,15.76,400,270.96)` | `410×287 @ 1.0m` / `17,882` / `1` | `(43.04462, 24.949536)` / `(24.949536, 43.04462)` | `0.25` / `251,432 B` |
| `9000` | `map09000` | 地图 09000 | `historical-shoreline-v006` | `58e300cf` | 春节+中秋，`12×10=120` 块 `1024²` RGB24 + `3072×2560` 总览 | `(0,0,434.204947,361.837456)` / `(0,0,400,360)` | `218×181 @ 2.0m` / `12,601` / `1` | `(172.0, 85.0)` / `(85.0, 172.0)` | `0.5` / `154,808 B` |
| `15000` | `map15000` | 地图 15000 | `pc15000-hd4x-20261128` | `7ff71fe3` | 春节单外观，`4×5=20` 块 `1024²` RGBA32 (`hasAlpha=true`) + `2048×2560` 总览 | `(0,0,128,160)` / `(0,16.375,120,143.625)` | `256×320 @ 0.5m` / `4,878` / `1` | `(32.0, 42.5)` / `(42.5, 32.0)` | `0.125` / `98,752 B` |
| `23007` | `map23007` | 地图 23007 | `pc23007-hd8-20261128-v002` | `8c014ad3` | 春节+中秋，`8×10=80` 块 `1024²` RGB24 + `1024×1280` 总览 | `(0,0,256,320)` / `(0,7.5,250,312.5)` | `512×640 @ 0.5m` / `44,545` / `1` | `(108.75, 75.625)` / `(75.625, 108.75)` | `0.0625` / `442,472 B` |

## 2. 关键工程决策与不变量

1. **客户端 `2048×2048` 切片契约扩容（支持月汐湾 8x）**：
   - `MapDeliveryContract` 新增 `RuntimeTilePixels2048 = 2048` 与 `IsSupportedRuntimeTilePixels(int)`，仅放行 `1024` 与 `2048`，继续拒绝 `512/1254/4096` 等旧或非标准规格。
   - `CurrentMapTileImporter` 新增 `ResolveTilePixels(assetPath)` 从同目录 `tiles.json` 读取 `tilePixels`（缺省回退 `1024`），自动为月汐湾 8x 切片保留 `2048` 原尺寸无压缩 RGB24 导入。
   - 场景 `3`（`village`）由 `yuexi-bay-20261115` 升级至 `yuexi-hd8x-20261128-v001`，保留不占用场景 `1`（临时碧渊主城）约定。
2. **双节零差分与透明底图安全审计**：
   - `taoliu-forest`、`map01007`、`map23007`、`village` 四张自编双节导航地图经全切片逐像素比对（`max|ΔRGB| > 25`），可走格重叠节庆道具为 **0 格**，并全部经叠加验证图人工视觉覆核。
   - `map15000` 为单外观（`spring`）透明边缘图（`hasAlpha=true`），经全切片逐像素 Alpha 校验，可走格最小 Alpha 为 **255**（`alpha < 245` 越界为 **0 格**）；`prepare_batch_20261129_maps.py` 扩展可选 `appearances` 字段以校验单外观正式包。
   - `map5000` 与 `map09000` 直接复用图仓交付并通过字节级校验的 `navigation-plan.json` 与 `walkmask.txt`，并将 `map09000` 的 `preview_*` 字段升级为正式联机交付契约（`formal_art_delivery` / `formal_tiles_overview` / `formal_runtime_tiles`，`clientOnly: false`，`authoritativeServerRegistered: true`）。
3. **四仓严格对齐与零协议变更**：
   - C++ `navmesh_baker` 烘焙全部 7 张地图均满足 `mismatches = 0`、`cross_component_bridges = 0`、全部地标探针 `ON MESH`；其中 `map23007` 采用 `--cs 0.0625` 消除单格凹角简化漂移。
   - `BaseScene.xlsx`（更新 `3`，新增 `25/1007/5000/9000/15000/23007`）与 `World.xlsx`（新增 `25/1007/5000/9000/15000/23007`）导出为 `v130`（`schema_digest = 0fbe086829d8fe21`），`basescene.pb` 与 `world.pb` 在服务端 `generated/tables`、`generated/client_tables`、Unity `Assets/StreamingAssets/Tables`、Java `config-data/tables`、Python `src/xuanming/data/tables` 五处保持 SHA-256 完全一致。
   - Java `CurrentMapNavigation.loadYuexi` 切换至 `village/yuexi-hd8x-20261128-v001` 并复用通用 `loadVersionedCurrentMap` 校验路径与单连通域不变量；Python 同步最新配表与 7 份版本化导航目录。
4. **高清大图版本化掩码回退寻路容量扩容（对齐百万格上限）**：
   - 8x 高清地图月汐湾（`576×512 = 294,912` 格）与地图 23007（`512×640 = 327,680` 格）已超过旧 `262,144`（`512×512`）掩码回退 BFS 上限；同步将 C++ `nav_query.cpp`（`FindVersionedMaskPath` 的 `kMaxSearchCells`）与 Python `navigation.py`（`_versioned_mask_path` 上限）由 `262144` 扩容至 `1048576`（`1024×1024`），与 Java `CurrentMapNavigation` 的 `1,000,000` 格上限保持对齐。

## 3. 验收要点

- **Unity 客户端**：`MapDeliveryContract`（含 `2048²` 几何用例）、`client_compile_check.ps1`、三程序集（Runtime / Editor / EditMode）Roslyn 0 错误编译。
- **C++ 服务端**：`gen_docs_index.py --check`、`bag_test`（`*Batch20261129*`、`*Navigation*`、`SceneSpawnTest.*`）全绿，且 `scene.exe` 实机启动加载全量场景 0 报错。
- **Java 服务端**：`ContractSync --scope current-maps --check` 与 `game-scene` `ConfigSceneTablesTest`、`CurrentMapNavigationTest` 全绿。
- **Python 服务端**：`pytest tests/test_navigation.py -v` 全绿。
