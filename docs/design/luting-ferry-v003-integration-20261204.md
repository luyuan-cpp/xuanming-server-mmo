# 鹭汀渡 V3（场景 32）四仓全链路接入与 map17 轩辕坟三层（场景 22）远端溯源复核设计

- 日期：2026-12-04
- 范围：`mmorpg-client`、`xuanming-server-mmo-cpp`、`xuanming-server-mmo`、`xuanming-server-mmo-python`
- 配表版本：`v147`（`BaseScene` 60→61 行，`World` 55→56 行，活跃在线大世界地图 55→56 张）

## 1. 鹭汀渡 V3（`sceneId = 32` / `luting-ferry`）交付核验与几何契约

- **图仓权威入口**：`designs/original-luting-ferry-20261203/v003-20261204/README.md`
- **Azure 正式提交**：`89a04c62e4a82bcb4afb48ae0b2d1fcb9615b7c1`（冻结清单 SHA-256 `f20571121c921bf78494ee31542b85903f3ba8ef535e217eff0833eaf5c6c7d2`）
- **独立回读逐文件复核**：146 项 / `268,026,026` 字节 SHA-256 全部匹配（`missing = 0, mismatches = 0`）。
- **画幅与比例（精确二进制浮点 `64 px/m`）**：
  - 母图：`7680×4320` RGB24（`hasAlpha = false`，双节共用底图；春节 `5a452c8e...`、中秋 `321e1cea...`），`referenceWidth/Height = 1920×1080`
  - 运行切片：`8×5 = 40` 张 `1024×1024` RGB24（客户端统一 1-based 命名 `r01_c01`..`r05_c08`，字节与 Azure 实拉回执 100% 一致）
  - 填充后栅格：`8192×5120` → `worldRect = (0, 0, 128, 80)`，`effectiveWorldRect = (0, 12.5, 120, 67.5)`
  - 总览 `layout.png`：由 40 张运行切片无拉伸拼接至 `2048×1280` RGB24（`8:5` 比例匹配完整 `worldRect`，宽/高均 `>= 1024`）
- **双节共享严格导航（`256×160 @ 0.5m`）**：
  - 按每格 `32×32` 母图像素全可走保守降采样（`conservative-all-32x32-pixels-walkable`），产出 `13,598` 可走格（`packedSha256 = 53d7cac0...`，`5,120 B`），单连通（`components = 1`），双节装饰差分重叠 `0` 格，右/下填充边 100% 阻挡。
  - 全部 17 处地标（含 V3 新增东北岸台 5 处干地点）可走，全部 14 处阻挡探针（含水域、亭屋占脚、5 处岸台外缘水点及右/下填充边）不可走。
  - 出生点：Unity `(7.875, 0, 16.5625)` ↔ 服务端 `(16.5625, 7.875, 0)`。
  - C++ Recast 烘焙（`cs = 0.125`）：`scene.bin` `129,072 B` / `scene.bin.mask` `10,288 B`，`mismatches = 0 / cross_component_bridges = 0`，17 地标探针全过。

## 2. `map17` 轩辕坟三层（`sceneId = 22` / `xuanyuan-tomb-f3-hd4x-20261202-v004`）远端溯源复核

- 逐文件核对客户端现网 `xuanyuan-tomb-f3-hd4x-20261202-v004`（春节 + 中秋）与 Azure 独立实拉副本（提交 `68a761a7fde8113fdde5cac75c6f946ab3ccb721`）：
  - 春节/中秋 `layout.png`（`b40093c2a6e9...` / `d8c896205f0e...`）与全部 `60×2 = 120` 张切片 SHA-256 **100% 逐字节一致（`diff = 0`）**，母图 SHA-256（`91b7b5c7...` / `d5d1fe4d...`）一致。
  - 本次仅在客户端 `source.json` 补全 `sourceImageCommit = 68a761a7fde8113fdde5cac75c6f946ab3ccb721` 与 `remoteLfsReadbackVerified = true`，并同步刷新 C++/Java/Python 导航目录中的 `source.json` 与 `import-receipt.json`。

## 3. 合规与防上班红线核查

- 纯原创新场景地图接入与溯源登记，不引入任何签到/打卡/逼肝/外链支付或广告入口，零过审风险。
