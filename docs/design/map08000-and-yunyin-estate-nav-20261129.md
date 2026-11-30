# 2026-11-29 地图 08000（太极平台）与云隐仙府（4x RGBA32）四仓全量接入与严格导航设计

> 日期：2026-11-29  
> 适用仓库：`xuanming-server-mmo`（C++/Go 权威仓）、`xuanming-server-mmo`（Java 平行仓）、`xuanming-server-mmo-python`（Python 平行仓）、`mmorpg-client`（Unity 客户端）

---

## 1. 需求分析

1. 接入 Azure 图仓 `main` 新交付的两张双节（春节 + 中秋）高清地图（同批次转发的荷风水榭 `8d56f444` 已在同日前一批次以场景 `12` 完成四仓全量接入并验绿，不重复处理）：
   - **云隐仙府（4x RGBA32 版）**：提交 `5e793de6d2fa893e28f059ab18659f702935d18b`，`designs/yunhidden-immortal-estate-hd4x-20261128-v001/`，52 份文件（23 份 LFS PNG），`3456×1944` RGBA 双节母图、每节 `4×2 = 8` 块 `1024×1024` **RGBA32** 透明切片（`4096×2048` 完整栅格，右 640 px / 底 104 px 透明补边），复用既有 `BaseScene` 槽位 `id = 15`（替换碧渊水宫临时占位，仅余槽位 16 待后续接入）。
   - **地图 08000（太极平台高清版）**：提交 `f57abaa10917edb395554aa6b04ba94df6d7b1ba`，`designs/pc08000-taiji-v001/`，母图 `22628×16971`，每节 `12×9 = 108` 块 `1024×1024` **RGB24** 切片（`12288×9216` 零补边）及随包 `4096×3072` 客户端总览，新增大世界场景 `id = 8000`（`BaseScene.xlsx` 与 `World.xlsx`）。同日交付的历史 5 选版提交 `362208418600`（`1448×1086` 低清归档候选 311/263/264/64/62）仅留存图仓归档，不污染正式 `catalog.json`。
2. 保持四仓严格导航一致：双节共享单连通保守通行掩码（严格排除双节道具并集、透明外缘/补边、水域、桥栏、崖壁与残垣），产出 C++ Recast MSET + FMASK + 双行 SHA-256、Java 矩形栅格、Python 导航包、Unity 离线走图场景与世界地图传送入口。

---

## 2. 设计分析

| 场景 ID | Key / 名称 / Revision | 图仓提交 | 切片与格式 | 世界范围 / 有效范围（Unity XZ） | 掩码与出生点（Unity / Server Z-up） | Recast 烘焙产物（`mismatches=0`） |
|---|---|---|---|---|---|---|
| `15` | `yunyin-estate` / 云隐仙府 / `yunyin-estate-20261128-v001` | `5e793de6` | **`4×2×2` RGBA32 (`hasAlpha=true`)**（`4096×2048` RGBA 总览） | `(0, 0, 256, 128)` / `(0, 6.5, 216, 121.5)`（`16 px/m`，精确二进制小数） | `512×256` (`0.5m`), `20,563` 格单连通；`(125.25, 65.25)` / `(65.25, 125.25, 0)` | `--cs 0.125`, `164,576 B`, 11 探针全通 |
| `8000` | `map08000` / 地图 08000 / `pc08000-taiji-20261129-v001` | `f57abaa1` | `12×9×2 = 216` RGB24（`4096×3072` 总览） | `(0, 0, 192, 144)` / `(0, 0, 192, 144)`（`64 px/m`，`16 m/片`） | `384×288` (`0.5m`), `41,904` 格单连通；`(134.25, 82.75)` / `(82.75, 134.25, 0)` | `--cs 0.125`, `253,944 B`, 12 探针全通 |

### 2.1 双节共享通行拓扑与阻挡设计

- **云隐仙府（15）**：贯通南山门外坪、门洞中道、中央太极院、正殿石阶与门台、西侧石拱桥桥面（居中于南北绿珠护栏之间）、溪亭石阶、西北院阶与北坡步道，以及经南园树荫步道连入的东侧回环石径；严格剔除山门双柱/屋檐/灯笼、双节门廊与正殿两翼道具（春节灯笼/年桔/礼盒与中秋玉兔/月饼/桂花灯并集）、溪流瀑布水潭、全部庭院灯柱/护栏、外围透明轮廓（内缩 2 格）及右/底透明补边。
- **地图 08000（8000）**：按交付清单 `192×144` 世界坐标贯通南侧沙地广场、西侧外环山道、西南云纹台与弧形坡道、中央太极平台、东侧折梯、东北石阶与东北云纹台、北出口山道、盘山中道、中段石阶与东侧短阶连出的上层山洞台及洞口前坪；严格剔除四处双节道具并集（西南礼桌/月饼茶桌、太极台红灯笼/玉兔月灯、东北挂幅/桂花盆景、东南福牌/双玉兔灯）、全部石柱/云纹护栏、悬崖岩壁、枯树、倾倒石碑与瓦顶残垣。

---

## 3. 思想分析

- **复用既有批处理与透明管线零新增样板**：沿用已落地的 `prepare_batch_20261129_maps.py`（仅追加两项 spec）与客户端 `hasAlpha` RGBA32 透明流式渲染、`MaximumTiles = 144` 合同，不新增一次性脚本或重复分支。
- **逐格真值原生溯源**：08000 每块运行片 `nativeSha256` / `nativePixels` 直接绑定 `tile-manifest.json` 的对应 `sourceCrop`（`1885..1886 px >= 1024`），云隐仙府透明总览直接采用 8 块实图复拼的 `4096×2048` 零误差 RGBA 画布。

---

## 4. 漏洞分析

1. **云隐仙府西石拱桥与南山门屋檐错位风险**：首版掩码桥面偏南压到南护栏、内院边压到山门两侧绿瓦檐，经双节叠加图目检后将桥面整体北移至两道护栏正中并把门洞通路收束在 `X ∈ [58.5, 70.5]`，复检零压栏压檐。
2. **云隐仙府透明外缘踩空风险**：对 `alpha >= 240` 有效区额外执行 2 格形态学腐蚀并硬裁切到 `effectiveWorldRect = (0, 6.5, 216, 121.5)`，确保四端永远无法贴边踩进透明区。
3. **双节异位道具穿模风险**：两图均在显式矩形/圆形排障之外叠加 `|spring - midautumn| > 15` 全像素自动检测 + 1 格膨胀守卫，确保任意外观切换零重叠。
4. **08000 西外环道穿西南云纹台外墙风险**：通过显式裁除云纹台西侧挡土墙与角柱并微调西外环中心线，使外环道与高台壁保持清晰阻挡隔离。

---

## 5. 步骤分析

1. 在不改动 `D:\work\image` 工作树前提下拉取并核验 `f57abaa1`（08000 高清包 245 文件 / 225 LFS，108×2 切片）与 `5e793de6`（云隐仙府 52 文件 / 23 LFS，8×2 RGBA 切片 `max_diff=0`、`alpha_diff=0`）。
2. 绘制两图双节共享掩码并经多轮双节叠加目检定稿。
3. 安装客户端资产、`.meta`、离线场景、`catalog.json`、预览菜单、世界地图文案、`.gitattributes` 与 EditMode 测试。
4. 扩展 `prepare_batch_20261129_maps.py` 烘焙两图 Recast 导航，更新 `BaseScene.xlsx`（替换 15 + 新增 8000）与 `World.xlsx`（新增 8000），以 `protoc 35.1` 导表（`version = 127`）并同步客户端表与 C++ 单测。
5. 同步 Java（`ContractSync --scope current-maps`）与 Python 配表/导航并补齐单测及台账文档。
6. 执行四仓编译、静态门禁、契约测试与单元测试验收。

---

## 6. 执行步骤

1. 提取并校验两笔提交（`5e793de6` / `f57abaa1`）全部运行切片、透明轮廓与总览哈希。
2. 安装 `mmorpg-client` 两图资产与 `Assets/Scenes/World/{YunyinEstate,Map08000}.unity`，更新 `catalog.json`、`FestivalMapPreviewMenu.cs`、`CityTravelUiRoot.cs`、`CityTravelWindow.WorldMapV2.cs`、`.gitattributes` 与 `CurrentMapTests`/`CityTravelWindowTests`/`FestivalRegionMapTests`。
3. 执行 `python tools/navmesh_baker/prepare_batch_20261129_maps.py --only yunyin-estate map08000` 烘焙权威导航。
4. 更新 `data/BaseScene.xlsx` 与 `data/World.xlsx`，带仓库 `protoc 35.1` 执行 `python tools/data_table_exporter/run.py`（`manifest.json` `version = 127`）并同步客户端 `basescene.pb`/`world.pb`。
5. 在 C++ `festival_navigation_test.cpp` 与 `scene_spawn_test.cpp` 补充场景 15 与 8000 用例并重编运行 `bag_test.exe`。
6. 在 Java 仓执行 `ContractSync --scope current-maps`（及 `--check`）、更新 `CurrentMapNavigation.java` / `ConfigSceneTablesTest.java` / `CurrentMapNavigationTest.java` / `PARITY.md` 并跑 Maven 单测；在 Python 仓同步配表与两图导航、更新 `tests/test_navigation.py` 并跑 `pytest`。
