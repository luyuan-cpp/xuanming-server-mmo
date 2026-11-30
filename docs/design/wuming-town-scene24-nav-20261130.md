# 无名小镇（场景 24，`wuming-town`）双节高清地图四仓全量接入与严格导航设计

> 关联交付批次：Azure `image` 仓 `main` 提交 `c6cb94c298fd555e83b0e3c93f680a7d67fb733b`（`designs/map41-wuming-town-festivals-20261128-hd8/`，春节 #161 / 中秋 #158）
> 涉及四仓：`mmorpg-client`、`xuanming-server-mmo-cpp`、`xuanming-server-mmo`、`xuanming-server-mmo-python`

## 1. 背景与目标

无名小镇（`map41`）春节 #161 与中秋 #158 两版高清母图（`11320×14150` RGB PNG）及客户端运行资产（每节 `10×12 = 120` 块 `1024×1024` RGB24 切片与 `2560×3072` RGB24 总览）已完成美术验收并推送至 Azure `image` 仓 `main`。本任务在零破坏既有地图与史料离线分支（`23000`）的前提下，将无名小镇正式登记为大世界场景 `24`，完成四仓资产导入、双节共享保守可行走位图、权威服 Recast 严格导航烘焙（`MSET + FMASK + SHA256`）、`BaseScene`/`World` 配表导出（`v129`）与全仓对齐验证。

## 2. 非目标与合规边界

- 不修改 `D:\work\image` 本地工作树：由于本机为 `blob:none` partial clone，仅通过单包 `git fetch origin <oids>` 拉取目标 249 个指针/清单对象，并以并发 `git lfs smudge` 独立取回全部 244 个实图（240 块运行切片 + 2 张总览 + 2 张预览），逐文件核对字节数、SHA-256 及右/下边缘像素复制（diff = 0）。
- 不占用历史离线选图分支编号 `23000`，按大世界顺序号分配 `sceneId = 24`（紧接 `22` 轩辕坟三层、`23` 北海沙滩；`17..21` 保持副本与镜像场景不动）。
- 不改动任何 `.proto` 协议与商业化/广告/支付配置；不执行 `git commit` / `git push` / `git tag`。
- Windows / WebGL / Android 三端实机渲染帧率与近景镜头测量仍需 Unity 编辑器与实机后续验收，本批完成静态导入契约、三程序集编译、跨仓严格导航与五份配表哈希一致性验收。

## 3. 核心设计（身份、几何与双节导航契约）

### 3.1 场景身份与精确几何契约

| 字段 | 权威值 | 说明 |
|---|---|---|
| `sceneId` / `key` / `name` | `24` / `wuming-town` / `无名小镇` | 正式大世界场景，`clientOnly = false`，`defaultAppearance = "spring"` |
| `revision` | `wuming-town-20261128-hd8` | 对应 Azure `image` 提交 `c6cb94c2` |
| 切片网格与格式 | `10×12 = 120` 块 `1024×1024` RGB24（`hasAlpha = false`） | 完整画布 `10240×12288`，总览 `2560×3072` RGB24（`maxTextureSize = 4096`） |
| 有效像素与母图参考 | `imageRect = (0, 0, 9828, 12285)`，`reference = 11320×14150` | 右侧 412px、底边 3px 边缘复制填充，严格保持不可行走 |
| 世界矩形与有效世界矩形（Unity） | `worldRect = (0, 0, 200, 240)`，`effectiveWorldRect = (0, 0.05859375, 191.953125, 239.94140625)` | 比例精确为 `5/256 = 0.01953125 m/px`（精确 IEEE-754 float32），南边上移 `3 × 5/256 = 0.05859375 m` |
| 导航栅格与可走格 | `400×480 @ 0.5m`（`192,000` 格），`28,140` 可走格（`14.66%`） | 单连通分量（`components = 1`），`walkmaskPackedSha256 = 9ed6efd5...` |
| 出生点（Unity / 服务端） | Unity `(108.25, 0, 86.25)` / 服务端 `(86.25, 108.25, 0)` | 位于临海青石集市广场开阔中心，距建筑、摊位、双节摆设与灯柱均有充足余量 |

### 3.2 双节共享保守位图与权威服 Recast 严格烘焙

- **目视叠图三轮审计**：经 `2560×3072` 原分辨率四区局部放大图与春节/中秋双版叠图核验：
  - 贯通区域：临海青石集市广场、丁字木栈码头（含西南长臂、东南支臂与靠船短栈）、滨海宽石阶与南部/东部干沙滩、东侧上下两段石阶及中层平台、中央双檐屋北/西/南三向环形石道、东北菜园东侧石阶通道与东北农舍院坪、北侧上山土路、东侧山道出口、西北主宅 grand 石阶与前庭石台。
  - 严格排除区域：临海悬崖凉亭（全周木栏 + 灌木峭壁与主环道石墙无直连通道，防止穿墙飞跃）、所有房屋与菜园棚架、圆形山泉池与落水溪道、渔网工坊与晾网架/鱼篓、集市帆布摊位、8 处石座木灯柱、海水浪花与沙滩礁石、右/下边缘复制补边，以及春节/中秋像素差（`max|ΔRGB| > 15` 膨胀 2 格 = 1.0 m）与 `asset-geometry.json` 全部 `ground` 摆件包围盒并集（双节差分重叠 `0` 格）。
- **权威服烘焙**：`tools/navmesh_baker/prepare_batch_20261129_maps.py` 以 `--cs 0.125` 烘焙产出 `scene.bin`（`265,368 B`，SHA-256 `ef22a762d7d1...`）与 `scene.bin.mask`（`48,070 B`，SHA-256 `43d931c64f82...`），`192,000` 格 `mismatches = 0`、`components = 1`、`cross_component_bridges = 0`，16/16 地标探针全部 `ON MESH`。

## 4. 关键数据结构与模块划分

- **Unity 客户端（`mmorpg-client`）**：
  - 资产目录：`Assets/Resources/World/QdaoMaps20261102/wuming-town/wuming-town-20261128-hd8/{spring,mid-autumn}/<layoutSha256>/` 与 `catalog.json`；
  - 离线走图场景：`Assets/Scenes/World/WumingTown.unity`（`[WumingTownWalk]`，`deliveredMapId = 24`）；
  - 验收证据与 `.gitattributes`：`Docs/VerificationEvidence/wuming-town-20261128-hd8/{navigation-plan.json,client-install-verification.json}`（追加 `-text` 规则）；
  - 代码与测试：`FestivalMapPreviewMenu.cs`、`CityTravelUiRoot.cs`、`CityTravelWindow.WorldMapV2.cs`、`CurrentMapTests.cs`、`CityTravelWindowTests.cs`、`FestivalRegionMapTests.cs`、`Assets/StreamingAssets/Tables/{basescene,world}.pb`。
- **C++ 权威服（`xuanming-server-mmo-cpp`）**：`prepare_batch_20261129_maps.py`、`data/scene_nav_bin/current_maps/wuming-town/wuming-town-20261128-hd8/`、`data/{BaseScene,World}.xlsx`、`generated/tables/`（`v129`）、`cpp/tests/bag_test/{festival_navigation_test,scene_spawn_test}.cpp`。
- **Java / Python 服务端**：`xuanming-server-mmo`（`ContractSync --scope current-maps`、`CurrentMapNavigation.WUMING_TOWN_FOLDER`、`ConfigSceneTablesTest`、`CurrentMapNavigationTest`、`PARITY.md`）；`xuanming-server-mmo-python`（`src/xuanming/data/{tables,nav/current_maps}/`、`tests/test_navigation.py`）。

## 5. 并发、状态机与容错考虑

- 导航加载严格遵循 fail-closed 契约：缺失或篡改 `scene.bin`、`scene.bin.mask`、`scene.bin.sha256`、`source.json` 或 `walkmask.txt` 均在加载期拒绝注册并阻断入图。
- 栅格总格数 `192,000` 远低于 Java `CurrentMapNavigation` 的 `1,000,000` 格上限，所有浮点坐标均精确落于 IEEE-754 float32，避免客户端与服务端边界判定漂移。
- 临海悬崖凉亭、双节地上摆设与右侧/底侧填充边作为阻挡目标时，`FindPath` / `ValidateMove` 严格拦截，`FindApproachPath` 稳定返回起点连通域内最近可达岸边。

## 6. 测试与验证计划

1. **C++ 权威服**：`gen_docs_index.py --check`、`test_cpp_no_raw_pointer_member.py`、`test_cpp_async_callback_capture.py`、编译 `bag_test.exe` 并运行 `*Batch20261129*` 与 `*Navigation*:SceneSpawnTest.*`。
2. **Java 服务端**：`ContractSync --scope current-maps --check` 与 `mvnw.cmd -B -pl game-scene test -Dtest=ConfigSceneTablesTest,CurrentMapNavigationTest`。
3. **Python 服务端**：`pytest tests/test_navigation.py -k "original_maps or wuming-town" -v`。
4. **Unity 客户端与配表一致性**：`pwsh -NoProfile -File tools/client_compile_check.ps1`、三程序集（主程序集 / Editor / EditMode Tests）Roslyn 0 错误编译、`MapDeliveryContract` 测试套件、`.gitattributes` `text: unset` 核查，以及 `basescene.pb` / `world.pb` 跨四仓五份副本 SHA-256 一致性校验。
