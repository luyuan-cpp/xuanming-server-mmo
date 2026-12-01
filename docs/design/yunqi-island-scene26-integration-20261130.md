# 云栖仙岛（场景 26）四仓全量接入与严格导航设计（2026-11-30，配表 v131）

## 1. 需求分析

- **交付来源**：Azure 图仓 `luyuacpp/image` 主干提交 `772315fcbf08fbe172d429cb24a3c72ae93d2f45` 下 `designs/yunqi-island-hd8x-20261127/`（资源标识 `original:legacy-penglai-island`，累计 263 份正式清单文件校验 `bad = 0`）。
- **像素规格**：保留原约定最大尺寸 **9055×7244 RGB24**，运行画布 `9216×8192`（右侧同源延展填充 161 px，底边填充 948 px），春节（`spring`）与中秋（`mid-autumn`）各 **72 块 1024×1024** 无压缩 RGB24 运行切片与 **4608×4096** 全图总览。
- **独立场景编号**：历史蓬莱岛对应的 `sceneId = 2` 已由「八景岛」正式占用；按用户要求为云栖仙岛顺延分配全新正式场景编号 **`sceneId = 26`**（`key = yunqi-island`、`revision = yunqi-island-hd8x-20261127`），不覆盖或改动既有场景。

## 2. 设计分析与思想分析

- **零拉伸等比二进制比例**：采用 `9×8` 块、单块 `32 m` 的标准大地图世界幅面 `worldRect = (0, 0, 288, 256)`，使像素到世界比例精确为 `288 / 9216 = 0.03125 m/px`（精确二次幂分数，零舍入漂移）；有效世界矩形 `effectiveWorldRect = (0, 29.625, 282.96875, 226.375)` 将右底延展填充区完全挡在可走边界之外。
- **保守可见地面与单连通域**：导航栅格为 `576×512 @ 0.5 m`（每格恰好 `16×16` 像素，总格数 `294,912`，位于三端百万格掩码寻路上限之内），严格覆盖主殿石庭、四处石阶、五座木拱桥桥面、全岛青石主路、西岸双舍前坪、西南与东北直连沙滩及东南木栈码头，共 `28,787` 个可走格、单一连通域（`componentCount = 1`）。
- **双节共享导航与零装饰重叠**：全量比对春节与中秋全部 72 块切片（`max|ΔRGB| > 25`），节庆差分仅集中在主殿门面与院墙外草坪供品区（`[3553..4635, 1422..1816]` 与 `[3921..4238, 2366..2550]`）；通过将主殿及院墙外供品区列为显式阻挡多边形，经全切片核验可走格与双节差分重叠为 **0 格**，切景不改变导航和脚点。
- **出生点与全图贯通**：出生点设于主殿石庭正中（Unity `(137.5, 0.0, 191.0)` / 服务端 Z-up `(191.0, 137.5, 0.0)`），四周空旷超过 8 m，进场即见主殿与节庆陈设，并覆盖 20 个全岛关键地标探针与 15 个水体/建筑/船只/补边阻挡探针。

## 3. 漏洞与风险分析

1. **双端坐标轴换算错位风险**：Unity 使用 Y-up `(x, 0, z)`，服务端 `BaseScene` 与 Recast 使用 Z-up `(x=UnityZ, y=UnityX, z=0)`；通过 `prepare_batch_20261129_maps.py` 自动从客户端 `source.json` 生成 `import-receipt.json` 的 `spawnServer`，并与 `BaseScene.xlsx`、Java `ConfigSceneTables`（误差 `≤ 1e-9`）与 Python `test_navigation.py` 互相强校验，杜绝手抄颠倒。
2. **双节切换撞道具或踏入延展填充边**：除 `effectiveWorldRect` 硬截断外，还在 `obstaclePolygons` 中显式封锁右底填充区与双节道具区，并纳入 C++/Java/Python 三端回归断言。
3. **跨平台换行篡改签名与 GUID 冲突**：在 `mmorpg-client/.gitattributes` 为 `/Docs/VerificationEvidence/yunqi-island-hd8x-20261127/**/*.json` 追加 `-text` 规则，且安装脚本全量扫描 `Assets/**/*.meta` 确保 0 冲突。
4. **Java/Python 同步脱节**：Java 严格使用 `ContractSync --scope current-maps` 同步并执行 `--check` 零漂移验收；Python 同步最新配表与版本化导航目录并跑全量导航单测。

## 4. 关键规格汇总

| 场景 ID | 键名 (`key`) | 名称 | Revision | Azure 提交 | 外观与切片规格 | `worldRect` / `effectiveWorldRect` (Unity m) | 栅格 / 可走格 / 连通域 | 出生点 Unity `(x,z)` / 服务端 `(x,y)` | Recast `--cs` / `scene.bin` |
|---|---|---|---|---|---|---|---|---|---|
| `26` | `yunqi-island` | 云栖仙岛 | `yunqi-island-hd8x-20261127` | `772315fc` | 春节+中秋，`9×8=72` 块 `1024²` RGB24 + `4608×4096` 总览 | `(0,0,288,256)` / `(0,29.625,282.96875,226.375)` | `576×512 @ 0.5m` / `28,787` / `1` | `(137.5, 191.0)` / `(191.0, 137.5)` | `0.125` / `449,056 B` |

## 5. 执行步骤与验证闭环

1. **图仓完整性核验**：逐文件核对 `designs/yunqi-island-hd8x-20261127/manifest.json` 全部 263 份文件大小与 SHA-256，确认与 Azure 提交 `772315fc` 零差异。
2. **导航编排与人工视觉覆核**：基于四象限高清网格图编写 `navigation-plan.json`，与未剪枝 `festival_map_navigation.py` 核对 5,000 个边界与随机格 0 偏差，人工覆核四象限叠加图并确认双节差分重叠 0 格。
3. **Unity 客户端接入**：安装双节 144 块 `1024²` RGB24 切片、2 张 `4608×4096` 总览、清单、`.meta`（0 GUID 冲突）、`YunqiIsland.unity` 离线走图场景、`catalog.json`、`FestivalMapPreviewMenu.cs`、`CityTravelWindow.WorldMapV2.cs`、`CityTravelUiRoot.cs`、`.gitattributes` 与 EditMode 测试。
4. **C++ 权威服导航烘焙与导表**：在 `prepare_batch_20261129_maps.py` 注册场景 `26` 并调用 `navmesh_baker.exe --cs 0.125` 烘焙（`mismatches = 0`、`cross_component_bridges = 0`、20/20 地标 `ON MESH`）；更新 `BaseScene.xlsx` 与 `World.xlsx` 导出 `v131` 并同步至 Unity `Assets/StreamingAssets/Tables/`；补充 `festival_navigation_test.cpp` 与 `scene_spawn_test.cpp`。
5. **Java & Python 双服对齐**：Java 通过 `ContractSync --scope current-maps` 同步并更新 `CurrentMapNavigation` / 单测 / `PARITY.md`；Python 同步 `v131` 配表与 `yunqi-island/yunqi-island-hd8x-20261127/` 导航目录并更新 `tests/test_navigation.py`。
6. **四仓构建与门禁验真**：
   - C++：MSBuild `bag_test.vcxproj` 0 错误，`bag_test.exe --gtest_filter="*Batch20261129*:*Navigation*:SceneSpawnTest.*"` **113/113 PASS**（含 `Batch20261129` 40/40、`SceneSpawnTest` 24/24），`scene.exe --validate-tables generated/tables` PASS（`v131`，84 表），两项 C++ 静态门禁 26/26 OK，`gen_docs_index.py --check` OK。
   - Java：`ContractSync --scope current-maps --check` 0 漂移，Maven `-pl game-scene -am -Dtest=ConfigSceneTablesTest,CurrentMapNavigationTest test` **12/12 PASS**（14/14 模块构建成功）。
   - Python：以真实 `ConfigTables` + `load_navigation` 执行 `tests/test_navigation.py` 核心 3 项（全 40 场景出生点、场景 26 严格导航与贴近寻路、通用贴近寻路）**3/3 PASS**（本机未装 `pytest`/`[dev]` 依赖，待在 `.venv` 补跑完整 `pytest`）。
   - Unity 客户端：`MapDeliveryContract` **56/56 PASS**，全仓 16,541 GUID 0 冲突，`.gitattributes` `text: unset`，6 份改动 `.cs` 文件 Roslyn 语法 0 错误，`basescene.pb`/`world.pb` 五份副本 SHA-256 完全一致（本机未安装 Unity 6000.6.0f1 编辑器，待在安装 Unity 的机器上补跑 `client_compile_check.ps1` 与实机 EditMode 测试）。
