# 06000 林地双节 4× 高清版（`pc06000-lindi-hd4x-20261202`）四仓全量接入与严格导航设计

> 日期：2026-12-03  
> 关联仓库：`mmorpg-client`、`xuanming-server-mmo-cpp`（权威源，配表 `v140`）、`xuanming-server-mmo`（Java 21）、`xuanming-server-mmo-python`（Python）  
> Azure 美术提交：`luyuacpp/image@86f776e62ca8bf9d981529bda798cbfcb9fe219d`（165 文件、136 个 LFS 路径 / 120 独立对象，已通过独立克隆远端读回校验）

## 1. 需求分析

- **接入范围**：将已发布至 Azure `main` 的 06000 林地春节（#240）+ 中秋（#237）4 倍像素高清版完整接入 Unity 客户端、C++ / Java / Python 三套服务端与严格导航网格，沿用正式场景 `sceneId = 6000`、地图键 `map06000`、默认外观 `spring` 与中秋外观 `mid-autumn`，并保留旧版 `pc06000-festivals-20261128` 供随时回退。
- **美术与切片契约**：母图与运行有效画面 `8968×5612` RGB（运行栅格 `10240×6144`，有效矩形 `[636, 266, 8968, 5612]`，`10×6 = 60` 张 `1024×1024` RGB24 无压缩切片 + 独立 `2560×1536` RGB24 总览）；世界范围 `[0, 0, 160, 96]`、有效世界范围 `[9.9375, 4.15625, 140.125, 87.6875]`、`64` 纹素/世界单位、每块 `16×16` 世界单位。
- **导航与兼容边界**：按 `8968×5612` 双节高清母图 1:1 复核苍石台、南北灯笼/结饰、中秋兔灯与茶点、四处石阶、西北石像水池与东南荷塘边界，确认零穿障与双节差分零重叠后，在三套服务端同步落地版本化严格 Recast 导航目录 `map06000/pc06000-lindi-hd4x-20261202/`。

## 2. 设计分析

- **版本独立落盘与回滚保留**：
  - 客户端落盘于 `Assets/Resources/World/QdaoMaps20261102/map06000/pc06000-lindi-hd4x-20261202/{spring,mid-autumn}/{layoutSha256}/`，保留旧版 `pc06000-festivals-20261128/`；补齐 `source.json` 正式 Azure `sourceImageCommit` 与 `navigationSha256`、`navigation.json`（像素坐标等比升级至 `10240×6144`）、`Docs/VerificationEvidence/pc06000-lindi-hd4x-20261202/{navigation-plan.json,client-install-verification.json}` 及 `.gitattributes` `-text` 规则。
  - 服务端权威导航独立落盘于 `data/scene_nav_bin/current_maps/map06000/pc06000-lindi-hd4x-20261202/`，保留旧版 `pc06000-festivals-20261128/` 供回退；`BaseScene.xlsx` 场景 `6000` 切换至新版 `scene.bin`，出生点维持服务端 `(56, 60, 0)` / Unity `(60, 0, 56)` 不变。
- **1:1 导航审计结论**：
  - 实测比对 `8968×5612` 春节 #240、中秋 #237 与共用底图 `06000-neutral.png`：现有 `320×192 @ 0.5m` 共享位图（`15,236` 可走格、`componentCount = 1`、文本 SHA-256 `d7927e26ab4249ea64f08b52fb13e7bc52438c80e0cf57de11aa4e5d5fdda612`、解码 SHA-256 `cec242b36a3f0454df691f4628986f4a9633bc1dd5871e281057ccd7bb3f265e`）在有效矩形外 `0` 格、与春节/中秋全部节庆饰件（苍石台灯笼、礼盒鞭炮、兔灯茶点与果篮、林间石墙灯笼福字）差分重叠 **`0` 格**；南北太极苍石台、西北石像水池、东南荷塘及全部石墙均被严格排除，10/10 地标 `ON MESH`、8/8 阻挡探针 `OFF MESH`。
  - 因此与 Azure 交付包 `client/walkmask.txt` 保持逐字节一致，同时用 `navmesh_baker --cs 0.125` 为新修订 `pc06000-lindi-hd4x-20261202` 生成完整绑定新 `source.json` / `navigation.json` 的权威 `scene.bin` 与校验回执。
- **贴图与导入契约**：`hasAlpha = false`，全部 122 张 PNG `.meta` 锁定 `RGB24`（`textureFormat = 3`、`alphaUsage = 0`、`alphaIsTransparency = 0`、`enableMipMap = 0`、无压缩、`Clamp`、`Bilinear`，总览 `maxTextureSize = 8192`，分片 `1024`，清除四端平台覆盖）。

## 3. 思想分析

- **单一权威链零漂移**：以 Azure 核验包（`86f776e6`）→ 客户端 `pc06000-lindi-hd4x-20261202` 资产与证据 → C++ `prepare_batch_20261129_maps.py` 烘焙与 `BaseScene.xlsx` 导表（`v140`）→ Java `ContractSync --scope current-maps` + Python 表/导航同步 + 客户端 `basescene.pb` 同步为唯一链路，保证四仓五份 `basescene.pb` 与导航版本严格一致。
- **最小充分改动与精确回链**：鉴于 `06000` 1:1 复核证实零穿障、零双节重叠且与 Azure 核验 `walkmask.txt` 一致，不人为扰动已验位图字节，专注补齐四仓版本化导航目录、正式提交溯源、证据落盘与测试断言。

## 4. 漏洞分析

- **工作树遗留缺项**：前序批处理在客户端虽已落盘 122 张 PNG 与 `tiles.json`，但 `source.json` 缺少 `sourceImageCommit`、`navigationSha256`、`navigationPlanPath`、`navigationPlanSha256` 与 `walkableCellCount`，且缺少 `Docs/VerificationEvidence/pc06000-lindi-hd4x-20261202/` 与服务端 `pc06000-lindi-hd4x-20261202/` 导航目录，导致 `prepare_batch_20261129_maps.py` 与服务端版本追踪不闭环。本次逐项补齐。
- **行尾漂移与并发改动隔离**：所有 JSON 与 `walkmask.txt` 统一 LF 写入并在 `.gitattributes` 登记 `-text`；严格保留工作区其他任务的并发未提交改动，绝不覆盖或回退他人文件。
- **双形态平台约束（小游戏 WebGL2 + App IL2CPP）**：不引入线程、阻塞 I/O、动态反射或商业化/广告项；6 块 RGB24 共享驻留净像素约 18 MiB（并发上限 2），远景由 `2560×1536` 总览兜底。

## 5. 步骤分析

1. 核验 `remote-independent-audit.json` 165 文件、客户端 122 张 PNG / `.meta` 与 `tiles.json`，并对 `8968×5612` 双节母图做 1:1 导航叠加与差分重叠审计。
2. 补齐客户端 `source.json`、`navigation.json`、`walkmask.txt`、`Docs/VerificationEvidence/pc06000-lindi-hd4x-20261202/*` 与 `.gitattributes`。
3. 更新 `prepare_batch_20261129_maps.py` 并烘焙 `data/scene_nav_bin/current_maps/map06000/pc06000-lindi-hd4x-20261202/`；切换 `BaseScene.xlsx`（`id = 6000`）并执行 `dev.bat export`（`v140`）；更新 C++ `festival_navigation_test.cpp`。
4. 同步 Java 21（`ContractSync --scope current-maps` + `CurrentMapNavigation.MAP06000_FOLDER` + `PARITY.md`）、Python（表与导航目录 + `tests/test_navigation.py`）与客户端 `StreamingAssets/Tables/basescene.pb`。
5. 执行四仓编译、静态守卫、表校验、导航单测与 Unity 7 真引擎 EditMode 全量验证。

## 6. 执行步骤与验收产物

- **客户端与导航核心摘要**：
  - `walkmask.txt` SHA-256：`d7927e26ab4249ea64f08b52fb13e7bc52438c80e0cf57de11aa4e5d5fdda612`
  - 解码位图（7,680 B）SHA-256：`cec242b36a3f0454df691f4628986f4a9633bc1dd5871e281057ccd7bb3f265e`
  - `navigation-plan.json` SHA-256：`fc3af9bc9f4ea1addac0de12752d0c31ad1842531f0596c5d77845d96aeaad81`
- **权威服烘焙结果（`cs = 0.125`）**：
  - `scene.bin`：`52,784 B`，SHA-256 `1e92c9910e591a6153cb5a339a59b459ef7697831797a97e89ad46af164f656c`
  - `scene.bin.mask`：`15,423 B`，SHA-256 `91641ac38dec23e255b0a92382e9234c85c563bd3de739e0b34ca35bddef79bd`
  - `mask cells checked = 61440, mismatches = 0`，`components = 1, reachable_cells = 15236, cross_component_bridges = 0`，10/10 探针 `ON MESH`。
