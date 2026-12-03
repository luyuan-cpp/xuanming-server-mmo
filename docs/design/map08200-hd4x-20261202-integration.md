# 08200 岩洞双节高清新版（`pc08200-hd4x-20261202`）四仓全量接入与严格导航精修设计

> 日期：2026-12-03  
> 关联仓库：`mmorpg-client`、`xuanming-server-mmo-cpp`（权威源）、`xuanming-server-mmo`（Java 21）、`xuanming-server-mmo-python`（Python）  
> Azure 美术提交：`luyuacpp/image@8161289072dc521cfc3e536ad879bd8add8f9ca5`（166 文件、134 个 Git LFS 对象，已通过远端读回与有效区四通道逐像素重组校验）

## 1. 需求分析

- **接入范围**：将已推送至 Azure `main` 的 08200 岩洞春节（332 v001）+ 中秋（331 v002）高清 4× 版本完整接入客户端、权威服务端（C++ / Java / Python）与导航网格，保持场景身份 `sceneId = 8200`、地图键 `map08200`、默认外观 `spring` 与中秋外观 `mid-autumn`，并保留旧版 `pc08200-hd8-20261128` 目录支持随时回滚。
- **美术与切片契约**：母图与有效区 `9058×5556` RGBA（运行栅格 `10240×6144`，`10×6 = 60` 张 `1024×1024` RGBA32 无压缩切片 + 独立 `2560×1536` RGBA32 总览，第 10 列为纯边缘延展填充区）；世界范围 `[0, 0, 200, 120]`、有效世界范围 `[0, 11.484375, 176.9140625, 108.515625]`、每块 `20×20` 世界单位（`51.2` 纹素/世界单位）。
- **导航网格要求**：按 9058×5556 双节高清母图同坐标 1:1 复核两侧洞门、四段台阶、中央坑沿、南侧连续岩壁、12 个地标与双节饰件通行边界；修复核查发现的旧多边形越界缺陷，并在三套服务端同步落地严格 Recast 导航（`MSET + FMASK + SHA256`）。

## 2. 设计分析

- **版本独立落盘与回滚保留**：
  - 客户端落盘于 `Assets/Resources/World/QdaoMaps20261102/map08200/pc08200-hd4x-20261202/{spring,mid-autumn}/{layoutSha256}/`，保留旧版 `pc08200-hd8-20261128/`；同步补齐 `Docs/VerificationEvidence/pc08200-hd4x-20261202/{navigation-plan.json,client-install-verification.json}` 及 `.gitattributes` `-text` 规则。
  - 服务端权威导航独立落盘于 `data/scene_nav_bin/current_maps/map08200/pc08200-hd4x-20261202/`（含 `scene.bin`、`scene.bin.mask`、`scene.bin.sha256`、`source.json`、`walkmask.txt`、`navigation.json`、`import-receipt.json`），保留旧版 `pc08200-hd8-20261128/` 供回退。
  - `BaseScene.xlsx` 场景 `8200` 的 `nav_bin_file` 切换至 `data/scene_nav_bin/current_maps/map08200/pc08200-hd4x-20261202/scene.bin`，出生点保持服务端 `(62.25, 56.25, 0)` / Unity `(56.25, 0, 62.25)` 不变。
- **1:1 高清导航网格审计与精修**：
  - 叠加旧版 `400×240 @ 0.5m`（`13,520` 格）至新版 `9058×5556` 春节/中秋母图逐区放大核查，发现旧版粗粒度多边形存在 5 处视觉穿崖/穿障缺陷：
    1. **西北暗渊裂口**（`col 120..148, row 86..101`）：多边形直切跨过深黑断崖；
    2. **南环坑东南峭壁**（`col 180..196, row 166..186`）：边界溢出至垂直岩面；
    3. **东厅下沿裂谷崖唇与南→东走廊**（`col 227..248, row 141..146` 与 `col 196..226, row 140..155`）：原边缘压在崖石唇边，精修裁净崖唇并沿西北平地补齐平滑走廊（无 1 格针孔）；
    4. **四段石阶侧崖与西北挑檐**（东阶左侧 `col 226..234, row 97..105`、西南阶两侧挡墙 `col 134..146 / 157..163`、东北阶东侧崖面 `col 240..247, row 59..65`、西北台檐 `col 129..139, row 63..67`）；
    5. **东口崖石与西洞门东火盆底座**（东口凸出崖石 `col 309..319, row 127..134` 及北侧平地绕行通道、西口东火盆基座 `col 46..59, row 124..126` 与北壁岩脚）。
  - 精修后最终位图：**`12,884` 可走格**、`componentCount = 1`（4 连通单连通域）、所有可走格内春节/中秋 `alpha == 255`、春节 vs 中秋与中性底图饰件差分重叠 **0 格**、12/12 既有地标全部 `ON MESH`、10 既有阻挡探针 + 4 新增精修阻挡探针（`nw-dark-chasm-indent`、`se-bottom-cliff-wall`、`east-stairs-left-cliff`、`east-portal-cliff-boulder`）全部 `OFF MESH`。
- **透明通道与多来源派生契约**：
  - `hasAlpha = true`，全部 122 张 PNG `.meta` 锁定 `RGBA32`、`alphaUsage = 1`、`alphaIsTransparency = 1`、`enableMipMap = 0`、无压缩、`Clamp`、`Bilinear`（总览 `maxTextureSize = 8192`，切片 `1024`）。
  - `tiles.json` 采用 `sourceKind = "multi_source_derived_canvas"` 与 6 份真实局部生成回执，第 10 列全填充片由 `CurrentMapTileStreaming` 通过 `tile.Rect.Overlaps(Manifest.RenderWorldRect)` 在候选阶段直接剔除。

## 3. 思想分析

- **单一权威事实源与四仓零漂移**：所有配置表与导航网格均由客户端精修位图 → C++ `navmesh_baker`（`cs = 0.0625` 消除斜角裁切）→ `BaseScene.xlsx` 导表 → Java `ContractSync --scope current-maps` + Python 表/导航同步 + 客户端 `sync_tables.ps1` 逐级派生，杜绝手改生成物与多端错位。
- **问题当场闭环**：虽新旧母图构图零偏移，但既已开展高清版 1:1 复核并发现旧多边形穿崖缺陷，即按未上线期标准当场收口至精修导航网格，同时保留旧版本目录保证可逆回退。
- **Fail-closed 安全门禁**：客户端 `source.json` 绑定正式 Azure 提交 SHA、有效图与 `navigation.json` / `walkmask.txt` / `navigation-plan.json` 完整摘要链；服务端启动强制校验 `scene.bin` 与 `scene.bin.mask` 双行 SHA-256 及单连通性，不合法直接拒绝入图。

## 4. 漏洞分析

- **历史工作树半成品漂移风险**：前序批量接入工作树中 `pc08200-hd4x-20261202` 虽已拷贝 122 张 PNG，但 `source.json` 仍标 `sourceImageWorkingTreeDelivery = true` 且缺 `navigationSha256`、`navigation.json` 仍指旧版 `pc08200-hd8-20261128`、缺 `Docs/VerificationEvidence/pc08200-hd4x-20261202/`，直接跑 `prepare_batch_20261129_maps.py` 会校验失败。本次全部补齐并绑定正式 Azure 提交 `8161289072dc521cfc3e536ad879bd8add8f9ca5`。
- **行尾转换破坏 SHA-256 风险**：Windows `git` 自动 CRLF 转换会导致 `navigation-plan.json`、`source.json`、`walkmask.txt` 摘要漂移；已为 `/Docs/VerificationEvidence/pc08200-hd4x-20261202/**/*.json` 配置 `-text` 并在脚本内统一写 LF。
- **客户端既有未提交改动隔离**：`mmorpg-client` 工作区存在其他任务未提交改动，操作严格限定在 `map08200/pc08200-hd4x-20261202`、`Docs/VerificationEvidence/pc08200-hd4x-20261202`、`.gitattributes`、`CurrentMapTests.cs` 与 `StreamingAssets/Tables/basescene.pb`，严禁覆盖或回退他人改动。
- **双形态兼容（小游戏 WebGL2 + App IL2CPP）**：零新增托管线程、零阻塞 I/O、零动态反射；RGBA32 无压缩分片流送遵守 6 片共享预算与 2 并发上限，且未新增任何商业化/广告/付费入口。

## 5. 步骤分析

1. 校验本地图包与 Azure 远端回执（166/166 文件 0 差异）及客户端 122 张 PNG 与 `.meta`。
2. 对 `9058×5556` 双节母图开展 1:1 导航审计并精修位图，验证 12,884 格单连通、`alpha == 255`、双节差分 0 重叠及 12 地标 / 14 阻挡探针。
3. 写入客户端双节 `walkmask.txt`、`navigation.json`、`source.json`、`Docs/VerificationEvidence/pc08200-hd4x-20261202/*`、`.gitattributes` 与 `CurrentMapTests.cs` 阻挡断言。
4. 更新 `prepare_batch_20261129_maps.py` 并烘焙 `data/scene_nav_bin/current_maps/map08200/pc08200-hd4x-20261202/`（`cs = 0.0625`，`mismatches = 0`）；更新 `BaseScene.xlsx` 并执行 `dev.bat export`；更新 C++ 导航与出生点单测。
5. 同步 Java 21（`ContractSync --scope current-maps` + `CurrentMapNavigation.MAP08200_FOLDER` + 单测 + `PARITY.md`）、Python（`tables` + `nav/current_maps/map08200/pc08200-hd4x-20261202` + `tests/test_navigation.py`）与客户端 `StreamingAssets/Tables/basescene.pb`。
6. 全量运行四仓编译、契约、单测与 Unity 7 真引擎 EditMode 验收。

## 6. 执行步骤与验收产物

- **客户端关键摘要**：
  - `walkmask.txt` SHA-256：`bdf775f8ee109a216095bad5b9efe2afd50ccc7a292d0c27cdd9633cedec47fc`
  - `walkmask` 解码（12,000 B）SHA-256：`ae3db56340ced23f3f249e44b388473a509803e09e607178f185008d12f1f1bd`
  - `navigation-plan.json` SHA-256：`1e0ddbb5b6dbb47855ae714da690007dd2058f789b84a9650d33e63c33bd67c0`
- **权威服烘焙结果（`cs = 0.0625`）**：
  - `scene.bin`：`152,184 B`，SHA-256 `0f345c1e1b665b57c753d845c7fc83ee90ac10e6c59040161df8ad6d09190e8e`
  - `scene.bin.mask`：`24,068 B`，SHA-256 `1e25662abed7b3297127d8cb05caf1e112aa8d24f0c7b3e2b6985e62ec16536e`
  - `mask cells checked = 96000, mismatches = 0`，`components = 1, reachable_cells = 12884, cross_component_bridges = 0`，12/12 探针 `ON MESH`。
- **跨仓验证命令**：
  - C++：`gen_docs_index.py`、`test_cpp_no_raw_pointer_member.py`、`test_cpp_async_callback_capture.py`、MSBuild `bag_test.vcxproj`、`bag_test.exe --gtest_filter="*Navigation*:*SceneSpawn*"`、`scene.exe --validate-tables generated/tables`。
  - Java：`java tools/ContractSync.java --mmorpg ../xuanming-server-mmo-cpp --scope current-maps` + `--check`、`mvnw.cmd -B -pl game-scene -am test -Dtest=ConfigSceneTablesTest,CurrentMapNavigationTest,SceneWorldNavigationTest`。
  - Python：`.venv/Scripts/pytest.exe tests/test_navigation.py`。
  - Unity 客户端：`tools/sync_tables.ps1`、`dotnet run --project tools/tests/map_delivery_contract`、`tools/client_compile_check.ps1`、Unity 7 (`7000.0.0a22`) EditMode `CurrentMapTests|FestivalRegionMapTests|CityTravelWindowTests`。
