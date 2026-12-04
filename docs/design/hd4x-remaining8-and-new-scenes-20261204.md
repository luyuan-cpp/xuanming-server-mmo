# 剩余 8 张高清地图收口、新场景 `31`/`7000` 登记与全仓旧版清理设计（`v146`，共 55 张在线大世界地图）

> 日期：2026-12-04  
> 关联仓库：`mmorpg-client`、`xuanming-server-mmo-cpp`（权威源，配表 `v146`）、`xuanming-server-mmo`（Java 21）、`xuanming-server-mmo-python`（Python）  
> 美术来源：`F:\work\image\designs\`（8 个已验收成品包；在制中的 `original-luting-ferry-20261203` 鹭汀渡与 `original-chitao-market-20261203` 赤涛集继续保留待验收后接入）

## 1. 交付范围总览

本次一次性收口图仓全部 8 个已验收成品包，并同步将此前 7 张客户端已升高清的地图服务端导航修订号全部对齐，同时全四仓彻底删除被替换的旧小像素资源、旧导航目录与无引用证据目录，使在线大世界场景由 `53` 张扩展至 `55` 张（`BaseScene` 60 行、`World` 55 行），四仓零旧版残留：

### A. 6 张既有场景高清升级（旧版小像素目录四仓全量删除）

| 场景 ID | 目录 Key | 新 Revision | 切片规格 | 格式 | 导航栅格 / 可走格数 | 已清理旧版 Revision |
|---|---|---|---|---|---|---|
| `24000` | `map24000` | `festival24000hd4xs499m496` | `7×7 @ 2048` | RGB24 | `308×308` / `9,520` | `festival24000s499m496` |
| `40140` | `map40140` | `pc40140-hd4x-20261202` | `9×6 @ 1024` | RGB24 | `288×192` / `9,913` | `pc40140-hd-20261128` |
| `50001` | `map50001` | `pc50001-spring-hd4x-20261202-v003` | `12×8 @ 1024` | RGB24 | `384×256` / `24,622` | `pc50001-spring-hd-20261128-v002` |
| `11005` | `map11005` | `pc11005-full-density-20261204-v001` | `10×7 @ 2048` | RGB24 | `724×507` / `33,996` | `original20261127` |
| `2000` | `map02000` | `map09-02000-1to1-20261204` | `11×12 @ 1024` | RGB24 | `702×765` / `102,084` | `map09-02000-hd8x-20261128-v001` |
| `24` | `wuming-town` | `wuming-town-1to1-20261204` | `12×14 @ 1024` | RGB24 | `417×487` / `28,140` | `wuming-town-20261128-hd8` |

### B. 2 张全新双节场景全仓登记

| 场景 ID | 目录 Key | 显示名称 | Revision | 切片规格 | 格式 | 导航栅格 / 可走格数 | 出生点 Unity `(x,z)` / 服务端 `(x,y)` |
|---|---|---|---|---|---|---|---|
| `31` | `dieyun-pass` | 叠云关 | `dieyun-pass-hd4x-20261203` | `9×8 @ 1024` | RGBA32 | `288×256` / `24,302` | `(65.489711, 13.578734)` / `(13.578734, 65.489711)` |
| `7000` | `map07000` | 地图 07000 | `pc07000-hd4x-20261202` | `9×7 @ 2048` | RGB24 | `576×448` / `84,403` | `(110.25, 123.75)` / `(123.75, 110.25)` |

- `dieyun-pass`（`31`）：直接采用美术包原位验证通过的 `288×256` 共享掩码与 8 个关隘地标，透明崖边按 RGBA32 导入，并在 `source.json` 诚实标注 `remoteLfsReadbackVerified: false`（图仓 Azure 发布仍排队等待鹭汀渡发布锁释放）。
- `map07000`（`7000`）：按 `64 px/m` 精确二进制浮点比例（`worldRect = [0, 0, 288, 224]`、`effectiveWorldRect = [0, 4.234375, 265.3125, 219.765625]`）在 `common/neutral-245-241.png` 与春/秋双节母图上人工精修 `576×448` 单连通掩码，7 座木拱桥桥面贯通、双节差异区重叠格 `0`、命名保持合规中性名 `地图 07000`。

### C. 7 张前序客户端高清图服务端导航修订对齐

同步为场景 `11`（`xuanyuan-tomb-f2-hd4x-20261202-v002`）、`22`（`xuanyuan-tomb-f3-hd4x-20261202-v004`）、`25`（`taoliu-forest-hd4x-20261202`）、`1000`（`pc01000-lowland-hd16x-20261202`）、`8000`（`pc08000-taiji-hd4x-20261202`）、`23000`（`pc23000-hd-20261202-v003`）、`60000`（`pc60000-double-halls-hd4x-20261202`）重烘对齐 Recast 导航，删除对应 7 个旧服务端导航目录与 7 个客户端旧证据目录，实现 55 张在线场景客户端与三端服务端修订号 100% 一一对应。

## 2. 四仓验证

- `xuanming-server-mmo-cpp`：15 份 Recast 导航全部以 `mismatches=0`、`cross_component_bridges=0` 烘焙通过；`dev.bat export` 导出 `v146`（84 表、`BaseScene` 60 行、`World` 55 行）；静态门禁、`gen_docs_index --check`、`scene.exe --validate-tables` 与 `bag_test` 导航/出生测试全绿。
- `xuanming-server-mmo`（Java 21）：`ContractSync --scope current-maps` 零漂移同步，更新 `CurrentMapNavigation.java` 与单测并全模块构建通过。
- `xuanming-server-mmo-python`（Python）：同步 `v146` 表产物与 55 份导航目录，清理 13 个旧导航目录，`tests/test_navigation.py` 全绿。
- `mmorpg-client`（Unity）：同步 `basescene.pb` / `world.pb`（五份 `basescene.pb` SHA-256 完全一致），补齐 `DieyunPass.unity`、`Map07000.unity` 与预览菜单/EditMode 用例，`MapDeliveryContract`、`client_compile_check.ps1` 与 Unity 7 EditMode 全量通过。
