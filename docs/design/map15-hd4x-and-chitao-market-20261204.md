# 轩辕坟一层 HD4x（场景 10）升级与赤陶集（场景 33）全仓接入记录

- **日期**：2026-12-04
- **配置表版本**：`v148`（在用在线双节地图 56 → **57** 张；`BaseScene` 62 行、`World` 57 行）
- **覆盖仓库**：`mmorpg-client`、`xuanming-server-mmo-cpp`、`xuanming-server-mmo`（Java 21）、`xuanming-server-mmo-python`

## 1. 轩辕坟一层 HD4x 升级（`sceneId = 10` / `xuanyuan-tomb-f1`）

| 字段 | 旧版（已全仓删除） | 新版（正式上线） |
| --- | --- | --- |
| 版次 | `xuanyuan-tomb-f1-20261128-v001` | `xuanyuan-tomb-f1-hd4x-20261202-v001` |
| 图仓正式提交 | `9a65bd284524ed732f20b99f4d1a65de7a2e05ee` | `3acc56a6d3095fd0611396d463a2420a91fece48`（188 项、330,898,412 B Azure 独立回读 100% 匹配，`remoteLfsReadbackVerified: true`；三份补充交付与验收回执 96,901 B 已于 `fc7f221ee7dc5a87c049845e58a98f2c8b032440` 补齐至 `azure-migration-20261203/AZURE-PUBLISHED.md`） |
| 有效像素 | `4427 × 2843`（12.6 MP） | `8854 × 5686` RGBA（50.3 MP，两轴 2× / 像素 4×） |
| 运行分片 | `5 × 3 @ 1024`（每节 15 张） | `10 × 6 @ 1024` RGBA（每节 60 张，`hasAlpha = true`，`10240 × 6144` 画布） |
| 总览底图 | `2560 × 1536` RGB | `3840 × 2304` RGB（春节 `a8aa4187cd0a...` / 中秋 `d654cdc38569...`） |
| 世界范围 / 有效范围 | `(0, 0, 200, 120)` / `(0, 8.9453125, 172.9296875, 111.0546875)` | 保持一致（`51.2 px/u`） |
| 共享导航与出生点 | `400 × 240 @ 0.5m`、15,139 格单连通、Unity `(90, 0, 55)` / Server `(55, 90, 0)` | 保持同一掩码（实测与新 8854×5686 双节 RGBA 母图透明/补边/节庆差分重叠全部为 `0`），按新版本重烘 `MSET + FMASK + SHA256`（`navBytes=131880`、`maskBytes=24069`、17 地标 0 误差） |
| 清理旧版 | — | 已删除 4 仓全部 `xuanyuan-tomb-f1-20261128-v001` 资源/导航/证据目录并更新 `.gitattributes` |

## 2. 赤陶集新增接入（`sceneId = 33` / `chitao-market`）

| 字段 | 规格 |
| --- | --- |
| 地图身份与版次 | `chitao-market` / `sceneId = 33` / `赤陶集` / `chitao-market-hd4x-20261204` |
| 来源与回读状态 | `designs/original-chitao-market-20261203/production-20261204`（E 盘冻结成品 162 项 2 母图 + 160 运行分片 SHA-256 100% 通过；正式批次仍在 E 盘共享发布锁队列排队，`sourceImageCommit: "working-tree-queued-for-azure"`，`remoteLfsReadbackVerified: false`） |
| 有效像素与分片 | `9600 × 7200` RGBA（69.1 MP，对标 `pc:29003` 4×）；`10 × 8 @ 1024` RGBA（每节 80 张、`hasAlpha = true`，画布 `10240 × 8192`，东南最近邻补边不入导航） |
| 总览底图 | `2560 × 2048` RGBA（10×8 正式分片 Lanczos 1/4 派生，春节 `6194cf77fef2...` / 中秋 `0fca252f48b4...`） |
| 几何坐标与比例 | `64 px/m` 精确二进制浮点：`worldRect = (0, 0, 160, 128)`，`effectiveWorldRect = (0, 15.5, 150, 112.5)` |
| 共享导航 | 基于作者 22.8 HD px 净空腐蚀 `spawn-reachable-9600x7200.png`（`2d67c03f47aa...`）按 0.5m（`32×32` px）中心采样 + 4 邻域泛洪生成 `320 × 256` 严格单连通掩码：**26,804 格**（`maskSha256 = c9e5364ab4eb...`），透明中心重叠 `0`，17/17 地标可达、11/11 实体障碍 + 2 补边阻挡、5/5 路线全通 |
| 出生点 | 像素 `[1040, 6437]` → Unity `(16.25, 0, 27.421875)` / 服务端 `(27.421875, 16.25, 0)` |
| 服务端烘焙 | `navmesh_baker --cs 0.125`：`navBytes = 219,256`、`maskBytes = 20,530`、81,920 格 0 误差、1 连通分量、0 跨分量桥接、18/18 地标探针通过 |
| 客户端预览入口 | `Assets/Scenes/World/ChitaoMarket.unity` + `MMORPG/Maps/赤陶集双节走图` |

## 3. 未达接入条件的大像素在制地图（明确留待后续）

- `pc:03000`（卧龙坡 `12445×12445`）：已完成 111/144 区块，双节正式母图 `UNFINISHED`；
- `original:current-main-city`（归元城 `40960×20480`）：仍在制作中，春/中秋验收数均为 0。
