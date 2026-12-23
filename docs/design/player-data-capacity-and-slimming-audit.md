# 玩家满数据容量核算、全库存储审计与瘦身设计清单

> **状态**：2026-12-08 只读审计与设计提案；**2026-12-09 第一批已落代码**（负责人定：未上线、数据可全清、全部在 main 上改、按最标准做法定、不等压测），2026-12-10 补上成局表建房原件（§7.6）、请求收据的保留期清理（服务端加客户端，§9.1），并给剩余各表定了结论（§9.2、§9.3）。2026-12-11：已提交快照只留证据（§9.4），删掉 10 个没人读的存档字段（§9.5），灵市与游历手记的表行数加了启动校验，P1 清单逐项定了结论（§9.3），并给运营列了每个玩家的内存和存档花在哪（§9.6）。执行记录、设计理由与没做的部分见文末 §7–§9。代码**未编译、未跑测、未压测**，编译 / 跑测 / 清档交 Gemini（[交接单](../handoff/player-data-slimming-handoff-20261209.md)）。
> **上线状态前提**（`AGENTS.md` 门禁）：项目**尚未上线**，无线上存量存档包袱，凡需调整 `OptionPersistGroup` / 删除兼容投影 / 重排表结构或上限的条目，**必须在开服前收口**；上线后均只能走 expand/contract 灰度迁移。
> **双版本状态**（`AGENTS.md §12`）：本清单以权威契约源 C++/Go 版（`xuanming-server-mmo-cpp`）代码与配置表为准；Java 版（`xuanming-server-mmo`）与 Python 版（`xuanming-server-mmo-python`）共享同一套客户端可见 proto 与部分业务上限（如 `BattleReportsKeptPerPlayer=100`），进入实施批时须同步登记 `PARITY.md` 并对账。
> **关联文档**：[player-save-direct-commit.md](./player-save-direct-commit.md)、[player-data-tidb-scaling-plan.md](./player-data-tidb-scaling-plan.md)、[capacity-model-hok-scale.md](./capacity-model-hok-scale.md)、[mixed-version-persist-field-protection.md](./mixed-version-persist-field-protection.md)、[docs/rules/bit-storage-and-table-ids.md](../rules/bit-storage-and-table-ids.md)。

---

## 1. 需求分析与容量核算基线

### 1.1 需求目标

1. **运营容量核算**：精确摸清当前代码在「普通活跃 / 资深满养成 / 代码硬上限」三档下，单名玩家占用的 **C++ 进程内存、Redis 内存、核心主档 `player_store` 盘量、外围业务库与审计库盘量**，纠偏旧设计稿中“满数据 ≈ 15 KiB”的失真口径。
2. **全库 181 张表盘点**：将全仓 167 张 proto 声明表 + 14 张手写 DDL 表按业务域完整列出，明确每张表的**主键/二级索引数、单玩家增长模型、当前清理/TTL 机制**，暴露“永久不删、随时间无限膨胀”的隐形硬盘黑洞。
3. **可落地瘦身方案**：给出按收益/风险排序的 **P0 / P1 瘦身项**、每项必须遵守的**系统不变量与硬限制**、潜在**漏洞与边界风险**及分阶段执行步骤，供负责人逐项勾选决策。

### 1.2 单玩家资源占用总览（Proto3 真实线格式 + 高熵 SHA-256/MixGuid 压缩测算）

| 维度（单名玩家） | 普通活跃（1~3 月） | **资深满养成（1~2 年，运营核算基准）** | 代码硬上限理论打满 |
|---|---:|---:|---:|
| 核心主档 `player_store` 逻辑字节（6 数据行+写权行） | 51.5 KiB | **333.9 KiB** | 1,404.2 KiB（1.37 MiB） |
| 核心主档 TiDB 物理盘（RF=3 + RocksDB LZ4/Zstd） | ~100 KiB | **~781 KiB** | ~2.15 MiB |
| 核心主档 MySQL InnoDB 单副本（无压缩 + 页开销） | ~61 KiB | **~394 KiB** | ~1.66 MiB |
| C++ Scene 常驻内存（ECS + 快照 + `confirmed` 三份） | ~467 KiB | **~2.59 MiB**（存盘瞬间峰值 ~4.4 MiB） | ~9.01 MiB（峰值 ~15.7 MiB） |
| C++ Gate + Redis 在线内存（存档已迁出 Redis） | Gate ~12 KiB + Redis ~1.5 KiB | **Gate ~12 KiB + Redis ~1.5 KiB** | Gate ~12 KiB + Redis ~1.5 KiB |
| 全库业务数据（主档+收件箱+战报+好友+邮箱等，不含审计） | ~1.10 MiB 逻辑 | **~8.50 MiB 逻辑（TiDB 3 副本 ~15.6 MiB）** | ~60 MiB 逻辑 |
| 全库含审计（+30 天快照 +180 天流水） | ~7.1 MiB（TiDB RF3 ~12.5 MiB） | **~46.2 MiB（TiDB RF3 ~79.7 MiB）** | ~284 MiB 逻辑 |

> **跨语言内存倍率参考**：Java 版因 JVM 对象头 + Protobuf/POJO 堆开销约 **C++ 的 1.8~2.5×**；Python 版约 **3~5×**。上表 C++ 内存不含 OS TCP 内核缓冲（每连接约 16~64 KiB）与分配器 10~20% 碎片。
> **若按本清单完成 P0+P1 瘦身**：资深满养成主档 `player_store` 由 **333.2 KiB → ~96.0 KiB（-71.2%）**，高频 `WALLET` 行由 **207.4 KiB → ~14.3 KiB（-93.1%）**，Scene 常驻内存由 **2.59 MiB → ~0.97 MiB（-62.5%）**，全库（含审计+收件箱+回放）由 **~79.7 MiB → ~8~12 MiB（-85%~90%）**。

### 1.3 运营规模速查表（按当前未瘦身代码推算）

| 运营规模（在线 PCU / 累计注册） | Scene 内存（全满上限 / 混合活跃均值） | TiDB 盘 · 仅主档（RF3 满 / 常规） | TiDB 盘 · 全库含审计（RF3 满 / 常规） |
|---|---:|---:|---:|
| 小服 / 压测（1 万在线 / 10 万注册） | 25.3 GiB / **9.0 GiB** | 76 GiB / **10 GiB** | 7.6 TiB / **1.2 TiB** |
| 中型区服（10 万在线 / 100 万注册） | 253 GiB / **90 GiB** | 762 GiB / **98 GiB** | 76 TiB / **11.9 TiB** |
| 大服 S1（100 万在线 / 1000 万注册） | 2.53 TiB / **903 GiB** | 7.6 TiB / **977 GiB** | 760 TiB / **119 TiB** |
| 头部 S3（1000 万在线 / 1 亿注册） | 25.3 TiB / **9.0 TiB** | 76.2 TiB / **9.8 TiB** | 7,601 TiB / **1,187 TiB** |

---

## 2. 设计分析与思想分析

1. **核心矛盾一：把「历史/幂等大表」塞进了高频热行 `WALLET(7)`**。
   - TiDB 一行是一个 KV，改 1 字节也要整行重写并 Raft 3 副本复制（`player-save-direct-commit.md §1.1`）。
   - 现有架构把 `asset_op_ledger`（4~6 流 × 1024 条 32B 高熵 SHA-256 摘要，不可压缩，~202~569 KiB）和 `travel_pass`（至多 64 期字符串数组，硬顶 271 KiB；2026-12-11 核实这是保险丝上限，真实占用不到 1 KiB，见 §9.3 末尾）与高频变动的 `currency` 放进同一行 `WALLET(7)`；结果每次战斗加银两/商店消费都要写 200+ KiB 不可压缩数据，既吃满写带宽又在硬上限下达到 84.5%（866 KiB），逼近 `playerstore.DefaultLimits().MaxRowBytes = 1 MiB` 拒存红线。
   - **设计思想**：I3 原子性靠的是「同一笔 TiDB 事务同时提交多行脏行」，**不要求放进同一行**。热行只放高频小状态；低频大账本独立裁剪或拆行；幂等窗口宽度必须与上游真实并发未决上限（`MaxPending = 16`）成正比，绝不无依据拍 `1024`。
2. **核心矛盾二：在线实体内存 3 份冗余放大**。
   - 在线玩家在 Scene 同时持：① ECS 实时组件、② `PlayerLastPersistedSnapshotComp`（整份 `PlayerAllData` Protobuf 树，用于证明“某账本/结算已落库”）、③ `PlayerStoreClient::State::confirmed`（6 行序列化字节用于按字节判脏）。因此主档每膨胀 100 KiB，Scene 常驻内存至少放大 **~750 KiB~900 KiB**（Protobuf 堆结构体 + Map 节点 + 双份对象树 + 序列化字节）。压小主档是降内存杠杆最高的一步。
3. **核心矛盾三：全库「只增不删的永久收据」与「热库承载长周期审计」**。
   - 多个 Go 权威服务为满足强幂等防重放，把**完整业务大载荷（16 KiB 结算、960 KiB 战报原件、整份玩家快照）**和**轻量化幂等键（120B 摘要）**耦合在同一行且永不清理（`player_inbox_item`、`match_battle_completion`、`match_battle_settlement_source`、`match_formation`、`mail_request_receipt`、`mail_asset_op`、`trade_commerce`）。
   - **设计思想（收据与载荷分离 + 热冷分层）**：幂等防重只需要 `(主键, request_id, content_sha256, 终态)` 约 100~150 B，终态超过 7~30 天后应**剥离/置空大 `payload` 列**或迁入冷存/对象存储；审计类（`player_snapshot`、`transaction_log`）绝不以 7 条二级索引 + 180 天 + 100% 进退场全量形态长期堆在在线交易 TiDB 里。

---

## 3. 硬限制与系统不变量清单（实施瘦身前必守红线）

任何瘦身改动若触碰以下任一条限制，PR Review 直接拒收：

| 编号 | 硬限制 / 不变量 | 代码依据 / 门禁 | 对瘦身方案的约束 |
|---|---|---|---|
| **C1** | **单行/单笔/认领字节上限** | `go/db/internal/playerstore/store.go:45-64` | 单行 `MaxRowBytes = 1 MiB`，单笔 `MaxRequestBytes = 3 MiB`，认领全行 `MaxClaimResponseBytes = 8 MiB`（`6 × 1 MiB + 64 KiB ≤ 8 MiB`）。若新增 `PlayerStoreKind` 拆出第 7 个数据行，须核验 `7 × 1 MiB + 64 KiB ≤ 8 MiB`（仍合法，第 8 行起超限）。 |
| **C2** | **字段号永不复用、退役写 `reserved`** | `AGENTS.md §4`、`proto/persist_schema_gen.txt` | 删除或停用任何 proto 字段（如 `ItemEntry` 旧投影、`PetInstance.entry_last_target`）必须保留字段号写 `reserved`，严禁复用编号。 |
| **C3** | **已登记 `OptionPersistGroup` 不可直接换组（R4）** | `player-save-direct-commit.md §1.1`、`persistschema/apply.go` | 生成器拒绝直接修改已有字段的 `OptionPersistGroup`（上线后会丢数据）。**上线前清库窗口**可同步重建台账；上线后换组必须走 expand/contract（新组加新字段双写一周期再切读退役旧字段）。 |
| **C4** | **I3 / IB-3 原子落盘不变量** | `mysql_database_table.proto:161-249` | 资产（货币/背包）与对应幂等账本（`asset_op_ledger`、`inbox_ledger`、`client_request_ledger`、`mystery_merchant`、`item_holds`、`mail_outbox`）必须同一次 TiDB 事务、同一 `save_seq` 提交；但**不要求在同一行**。 |
| **C5** | **资产通道三参数数学不等式** | `asset_op_ledger.h:26-56`、`go/shared/assetop/seq.go:219` | 必须严格保持 `MaxPending < MaxSpan < WindowBits`（且 C++ `kAssetOpWindowBits` 与 Go `assetop.WindowBits` **完全同值**），否则未决 seq 会滑出窗口变成 `kBehindWindow` 无法裁决。推荐安全比：`WindowBits ≥ 2 × MaxSpan ≥ 8 × MaxPending`（如 `16 / 64 / 256`）。 |
| **C6** | **收件箱 IB-2 / IB-9 永久防重放与删角去标识** | `player_inbox_table.proto:58`、`store_enqueue.go:303-347` | `(shard, player_id, producer_kind, request_id)` 唯一收据防重发，重投需核 `content_sha256`；且删角收尾（`RolePurge`）仅清空 `owner_account` 不删收据。**瘦身只能置空终态过期行的 `payload` 列，不得删除收据行本身或清除 `content_sha256`**。 |
| **C7** | **位图存储与删表 ID 红线** | `docs/rules/bit-storage-and-table-ids.md` | 改位图（`TravelPass`、`Craft.book_unlocked_skill_ids` 等）严禁用配置表 ID 直接当下标，必须走导表器 `(cfg_bit_index) = true` 映射；严禁手改 `*_mapping.json`；禁止直接拿原始位图 popcount 当有效总数；旧版本读到未知高位 bit 必须原样透传回写；高频周期重置活动不得塞进永久单调位图。 |
| **C8** | **加载容忍宽于写入上限（防老档拒载）** | `client_request_ledger.h:219-221`、`item_hold.h` | 下调任何列表容量上限（如 `item_holds`、`PlayerActivityLedger`、`spirit_shop`）时，若上线后变更，加载校验阈值必须 `≥ 旧上限`，只在下次写入时自然淘汰；上线前清库可直接统一下调。 |
| **C9** | **TiDB TTL 搬库/备份开关守卫** | `go/chat/internal/authority/schema.go:26-28` | 所有使用 TiDB `/*T![ttl] ... */` 的表：MySQL 开发库会忽略该注释（不自动删）；使用 `tools/dbmove` / BR 搬库或恢复期间必须关 TTL，核对一致后再打开并靠启动校验兜底。 |
| **C10** | **双版本同步与客户端契约门禁** | `AGENTS.md §4 / §12` | 凡改动客户端可见 `.proto` 或配置表，须同步 `mmorpg-client` 执行 `gen_proto.ps1`、`gen_messageids.ps1`、`client_compile_check.ps1`；服务端协议/存储上限变更须同步 Java 版并在 `PARITY.md` 留痕。 |

---

## 4. 全库 5 大类存储详单（181 张表全覆盖 · 负责人逐项审核表）

> 状态图例：✅ 有自动清理/TTL ｜ ⚠️ 有业务上限或事件淘汰（无时间 TTL） ｜ 🟠 有清理代码但**默认开关关闭/`report_only`** ｜ 🔴 **无清理逻辑、随时间/对局永久增长** ｜ 🟢 固定小行/常量配置表。

### 4.1 审计快照 `player_snapshot`（单人满养成 ~20.6 MiB 逻辑 / ~37.7 MiB TiDB RF3）

| 审核维度 | 现状事实（代码出处） |
|---|---|
| 所属库 & 定义 | 全局审计库 `<base>_ledger`，[rollback_database_table.proto:64-111](../../proto/common/database/rollback_database_table.proto) |
| 主键 & 索引（4 条） | `PK(id)`（审计时是 NONCLUSTERED + 16 预切；2026-12-11 起改为聚簇主键，见[逻辑库水平扩展](./horizontal-scale-logical-db.md) §8.6）；索引：`player_id`、`snapshot_guid`（另加生成列唯一键 `uk_snapshot_guid_nz`）、`(zone_id, shard, created_at)`、`(shard, created_at)` |
| 单行大小 | 元数据+4 索引 ~450 B + `data MEDIUMBLOB`（= 整份 `PlayerSnapshotEntry` 原字节，含完整 `player_database`：普通活跃 ~51 KiB，满养成 ~333 KiB，硬顶 ~1.4 MiB） |
| 触发频率 | `bin/etc/game_config.yaml:55-58` 默认 **`login_enabled: true` + `logout_enabled: true` + `sample_per_mille: 1000`（100% 全量）**；且每次**跨 scene 节点切图**也触发进/离场快照（`player_lifecycle.cpp`） |
| 保留与清理 | ✅ 有清理：`go/data_service/internal/store/snapshot_store.go:1021`，默认保留 **`SnapshotDays = 30` 天**（`go/data_service/internal/config/config.go:901`），每小时按 `BatchSize = 2000` 清理 |
| 容量账 | 活跃玩家按日均 2 进 2 出 = 4 份/天 × 30 天 = 120 份（保守 60 份）：满养成 60 份 × 333 KiB = **~20.0 MiB**（120 份达 40 MiB），叠加 4 索引与 RF=3 约 **~37.7 MiB/人** |
| **审核决策项** | `[ ]` 关闭 `login_enabled`（仅保留离场/每日首登 1 份，且跨节点切图不打快照） `[ ]` 保留期从 30 天降为 7~14 天或冷归档 OSS `[ ]` `data` 列入库前 Zstd/Gzip 压缩 |

### 4.2 审计流水 `transaction_log`（单人满养成 ~18.0 MiB 逻辑 / ~26.4 MiB TiDB RF3）

| 审核维度 | 现状事实（代码出处） |
|---|---|
| 所属库 & 定义 | 全局审计库 `<base>_ledger`，[rollback_database_table.proto:12-56](../../proto/common/database/rollback_database_table.proto) |
| 主键 & 索引（**7 条**！） | `PK(tx_id)`（审计时是 NONCLUSTERED + 16 预切；2026-12-11 起改为聚簇主键，见[逻辑库水平扩展](./horizontal-scale-logical-db.md) §8.6）；7 条二级索引：① `(from_player, timestamp_sec)` ② `(to_player, timestamp_sec)` ③ `(item_config_id, shard, timestamp_sec)` ④ `(tx_type, shard, timestamp_sec)` ⑤ `(shard, timestamp_sec)` ⑥ `(item_uuid)` ⑦ `(to_player, correlation_id)` |
| 单行大小 | 16 列行体 ~150 B + **7 条二级索引 KV 约 200~240 B** ≈ **~350~400 B/行**（若 `extra` 写长 JSON 则更大） |
| 产生频率 | 战斗掉落/消耗、货币增减、道具整理销毁、强化、交易、帮会、邮件均落流水；活跃玩家日均约 100~300 条 |
| 保留与清理 | ✅ 有清理：`go/data_service/internal/store/transaction_log_store.go:101`，默认保留 **`TransactionLogDays = 180` 天**（`go/data_service/internal/config/config.go:902`） |
| 容量账 | 满养成重度玩家按 300 条/天 × 180 天 = 54,000 行 × 350 B ≈ **~18.0 MiB 逻辑 / ~26.4 MiB TiDB RF3**（普通活跃 100 条/天 × 90 天活 ≈ 3.0 MiB） |
| **审核决策项** | `[ ]` TiDB 仅保留 **30 天**热查询，30~180 天由 Kafka 旁路直写 ClickHouse/OSS `[ ]` 审计 7 条索引中哪些仅离线排查用（如 `item_config_id`/`tx_type` 移出 TiDB 索引） |

### 4.3 战报回放 `match_battle_report` & `match_player_battle_report`（单人满养成 ~3.0 MiB / 硬顶 ~37 MiB）

| 审核维度 | 现状事实（代码出处） |
|---|---|
| 所属库 & 定义 | 匹配权威库 `mmorpg_match`，[match_authority.proto:412-439](../../proto/match/match_authority.proto) |
| 表结构与索引 | `match_battle_report`：`PK(battle_id)`，含 `envelope MEDIUMBLOB`（已 Gzip 压缩，单局原始上限 1 MiB、压缩后上限 **512 KiB**，`battle_report.go:35-36`）+ `ref_count` 引用计数；`match_player_battle_report`：`PK(player_id, created_ms, battle_id)`，含 `summary MEDIUMBLOB`（约 1~2 KiB） |
| 保留与清理 | ⚠️ **无时间 TTL，仅按条数+引用计数淘汰**：每名玩家留最近 **`BattleReportsKeptPerPlayer = 100` 局**（`battle_report.go:30`）；另受 `PlayerSeasonComp.saved_builds`（最多 **48 条**，`player_season.h:125`）的 `pin_replay=true` 护航，**被 pin 的局 `ref_count` 永不归零、永不淘汰**（除非删除收藏或删角）。 |
| 容量账 | 按单局压缩回放 25~60 KiB（1v1 两人分摊 ~20 KiB/人，5v5 十人分摊 ~5 KiB/人）+ 1.5 KiB summary：100 局 + 48 pin ≈ **~3.0 MiB 逻辑**；因内容已 Gzip，RocksDB 二次压缩比 ≈ 1.05×，TiDB RF3 约 **~8.4 MiB/人**；若 512 KiB 顶格则可达 **~37 MiB/人** |
| **审核决策项** | `[ ]` `BattleReportsKeptPerPlayer` 从 **100 → 20** `[ ]` 为非 pin 战报增加 **30 天过期清理** `[ ]` 限制同时 `pin_replay` 数量为 **10~12 局**（不必与 48 条纯文字配装收藏耦合） |

### 4.4 玩家收件箱 `mmorpg_player_inbox` 全 4 表（单人满养成 ~4.5 MiB/年 · **永久无限涨**）

| 表名（`player_inbox_table.proto`） | 主键 & 索引 | 关键大列 | 清理机制 | 增长风险与审核意见 |
|---|---|---|---|---|
| **`player_inbox_item`**（`:55`） | `PK(shard,player_id,domain,seq)` + `UK(shard,player_id,producer_kind,request_id)` + 2 索引（共 3 索引） | `payload MEDIUMBLOB`（战斗结算上限 **16 KiB**，实测 1.5~3 KiB）、`content_sha256`、`owner_account`、`note` | 🔴 **永久不清理**（`go/player_inbox/etc/player_inbox.yaml:134`、`loops.go:21` 明文删除了清理循环；删角也只去标识不删行） | **全库头号长期黑洞**：每局战斗写 1 行，重度玩家 3,000 局/年 ≈ **4.5~9 MiB/年**且永不回收。**建议**：终态超 7~30 天后台 `UPDATE SET payload = ''`，仅留 ~120 B 幂等收据头（省 90%+） |
| **`player_inbox_audit`**（`:118`） | `PK(shard,player_id,domain,seq,action)` | `payload MEDIUMBLOB`（GM 载荷 ≤1 KiB）、`reason`、`peer_addr` | 🔴 永久保留（仅 GM 处置/作废触发，低频） | 低频合规审计表，可保留或按年冷归档 |
| `player_inbox_stream`（`:34`） | `PK(shard,player_id,domain)` + 1 索引 | 无大列（9 个标量列） | 🟢 每玩家最多 3 行（3 个域），删角时 `RolePurge` 删 | 固定 ~300 B/人，无膨胀风险 |
| `player_inbox_gift_refund`（`:96`） | `PK(shard,sender_player_id,gift_id)` + 1 索引 | `reason` | ✅ 事务发件箱，投递成功即删（`gift_refund.go:263`） | 正常为 0 行，无膨胀风险 |
| `player_inbox_gift_ledger`（`:112`，2026-12-21） | `PK(shard,sender_player_id,gift_id)` + 1 索引 | 无大列（`revoke_reason` ≤ 256 B） | 永久保留（付费记录，渠道拒付撤回要按送礼方查） | 每名送礼方每周至多 5 行，暂不处理 |

### 4.5 其他全部业务库与基础表完整清单（175 张表全量逐域审核）

#### 4.5.1 核心存档主档库 `player_store_{N}_db` 与用户登录表（9 表，[mysql_database_table.proto](../../proto/common/database/mysql_database_table.proto)）

| 表名 | 索引数 | 关键大列 / 行数 | 清理机制 | 单满养成玩家占用 & 审核要点 |
|---|---:|---|---|---|
| **`player_store`**（`:257`） | 0（聚簇 PK） | `payload MEDIUMBLOB` × 6 数据行 + 1 写权行 | 🟢 删角时 `player_purge.go:61` 删除 | **333.9 KiB 逻辑 / 781 KiB TiDB RF3**（32 字段逐项见下方 4.5.1-B） |
| `player_audit_outbox`（`:276`） | 0 | `payload MEDIUMBLOB`（待投 Kafka 的流水/快照） | ✅ 投递 Kafka 确认后即删（`auditoutbox/sql.go:36`） | 稳态 ~0 行；注意 TiDB 墓碑积压需保持转发延迟低 |
| `user` / `user_oauth` / `user_phone` / `user_password` / `user_accounts` / `account_share_database` / `player_centre_database` | 0~1 | 昵称、密码哈希、OAuth ID、场景上下文 | 🟢 账号/角色固定 1 行 | 合计 < 1.5 KiB/人，无膨胀风险 |

**4.5.1-B `player_store` 6 数据行内全部 32 个 `player_database` 字段明细（资深满养成 = 333.2 KiB，硬顶 = 1,403.5 KiB）**：

| 所属行 | 字段名（字段号） | 满养成大小 | 代码硬顶大小 | 当前上限 / 增长规律 | 审核状态 |
|---|---|---:|---:|---|---|
| **WALLET(7)** | **`asset_op_ledger`(#16)** | **201.66 KiB** | **568.57 KiB** | 6 流 × 1024 窗（全存 32B SHA-256）+ 256 KiB 快照 | 🔴 **P0-1 必改** |
| WALLET(7) | **`travel_pass`(#35)** | 1.04 KiB | **271.06 KiB** | 64 期 × 64 个 64B 字符串 key + 64 bonus key（保险丝上限；真实每期 3 个键，领奖记录本来就是位图） | ✅ 2026-12-11 核实后不改（原判 P1-3 改位图，见 §9.3 末尾） |
| WALLET(7) | `mail_outbox`(#27) | 0 B（正常空） | 11.50 KiB | 最多 32 封 × 16 物品 + 4 货币 + 标题正文 | ⚠️ 瞬态队列，上限 32 可压至 16 |
| WALLET(7) | `spirit_shop`(#34) | 0.50 KiB | 10.11 KiB | 512 商品 + 128 组限购；周限购永不清理 | ✅ 2026-12-11 核实后不剔除记录，加了表行数启动校验（原判 P1-6 过期周记录自动清，见 §9.3） |
| WALLET(7) | `inbox_ledger`(#20) | 2.39 KiB | 2.39 KiB | 3 域 × 32 条近期结局 | ✅ 有界合理 |
| WALLET(7) | `client_request_ledger`(#25) | 1.86 KiB | 1.86 KiB | 32 条（57 字段稀疏，但 C++ 内存占 ~13 KiB）+ 3 个周账本 | ✅ 线体积小，注意 C++ `oneof` 瘦身 |
| WALLET(7) | `currency`(#8) / `mystery_merchant`(#22) | 0.08 KiB | 0.35 KiB | 4 币种 + 欠款 / 6 格限购（换轮覆盖） | ✅ 极小 |
| **BAG(8)** | **`bag_component`(#13)** | **73.37 KiB** | **155.39 KiB** | 100 背包 + 300 仓库 + 11 装备 + **200 临时格**；**每件写 2 遍** | 🔴 **P0-2 去双写 + P1-6 缩临时格** |
| **GROWTH(3)** | **`mission_component`(#14)** | 4.33 KiB | **304.20 KiB** | 3 scope；已完成用位图（优），但 **`PlayerActivityLedger` 上限 4096** | ✅ 2026-12-11 核实后不改（原判 P1-4 上限压到 128~256，见 §9.3） |
| GROWTH(3) | **`pet_component`(#12)** | **22.18 KiB** | 22.18 KiB | 22 只宝宝，每只含 8 个 Map（`entry_last_target` 与 `entry_allocated` 重复） | ✅ 2026-12-11 核实后不改（原判 P1-7 去冗余字段，两者不是副本，见 §9.3） |
| GROWTH(3) | `trial_journal_component`(#31) | 6.65 KiB | 13.26 KiB+ | 42 格 × 多规则版本（含 4 队友名）；**`season_records` 无上限** | ✅ 2026-12-11 核实后不改（原判 P1-8 季档封顶/位图，见 §9.3） |
| GROWTH(3) | `season_component`(#30) | 8.29 KiB | 8.43 KiB+ | 48 条战报配装收藏；**`records` 历史赛季永不删** | ✅ 2026-12-11 核实后不改（原判 P1-8 历史赛季封顶/归档，见 §9.3） |
| GROWTH(3) | `craft_component`(#32) | 3.79 KiB | 3.99 KiB | 100 本未学技能书（含署名）；`book_unlocked_skill_ids` 用 `repeated uint32` | ✅ 2026-12-11 核实后不改（原判 P1-8 已解锁改位图，见 §9.3） |
| GROWTH(3) | `festival_beast_component`(#33) | 0.75 KiB | 3.72 KiB+ | **`period_progress` / `eligibilities` / `claim_receipts` 均无上限** | ✅ 2026-12-11 核实后不改（原判 P1-8 过期进度清理+回执封顶，见 §9.3） |
| GROWTH(3) | `skill_list`(#4) / `equip_loadout`(#36) / `attribute`(#11) | 2.85 KiB | 5.05 KiB | 192 技能 + 7 技能方案 + 7 装备方案 + 3 属性方案 | ✅ 有界可控 |
| **PROFILE(4)** | **`item_holds`(#26)** | 0.12 KiB | **16.23 KiB** | **上限 8 份 × 256 种物品**（实际最多 1 战 + 1 改名） | ✅ 2026-12-11 核实后不改（原判 P1-5 压至 2 份 × 32 种，见 §9.3） |
| PROFILE(4) | `battle_results`(#23) | 3.00 KiB | 4.36 KiB | 最近 10 局 × 32 物品行（54 字段） | ✅ 可压至最近 5 局 |
| PROFILE(4) | `profile`(#15) / `uint64`(#3) / `uint32`(#5) / `jianghu`(#37) / `item_gain_block`(#24) | 0.65 KiB | 1.15 KiB | 外观全部已用位图（规范典范），仅少量标量与待送赠礼 | ✅ 紧凑 |
| **CHARACTER(6)** | `vitals`(#6) / `level`(#7) / `skill_cooldowns`(#28) / `saved_buffs`(#29) | 0.18 KiB | 0.29 KiB | 仅血蓝、等级、9 冷却组、下线保留 Buff | ✅ 极小 |
| **LOCATION(9)** | `transform`(#2) | 0.07 KiB | 0.07 KiB | 位置/旋转/缩放，仅顺带写（兜底 300s） | ✅ 极小 |

#### 4.5.2 全局目录、账号治理与 GM 回收表（32 表，[rollback_database_table.proto](../../proto/common/database/rollback_database_table.proto)，不含已单列之快照/流水）

| 分组 | 表清单（共 32 表） | 清理机制 | 单人容量与审核要点 |
|---|---|---|---|
| 账号与角色目录（11 表） | `account_directory`、`account_role`、`account_role_ref`、`account_role_tradable_quota`、`account_channel_identity`、`player_route`、`player_name`、`player_name_owner`、`account_role_rename`、`account_role_removal`、`account_deletion_receipt` | 🟢 固定 1~2 行/角色；`ref/removal/rename/name_owner` 有业务删除，`deletion_receipt` 永久去标识留痕 | 合计 ~1.5 KiB/人，安全 |
| 角色交易与准入（4 表） | `account_role_trade`（交易完删）、`account_role_trade_holder`、`account_role_admission`、`account_role_transfer_receipt` | ⚠️ `admission` / `trade_holder` / `transfer_receipt` 无定时清理（仅按角色交易低频增长） | 建议对已结束 `admission` / `trade_holder` 增加终态清理 |
| GM 回收与回档审计（7 表） | `gm_recall_batch`、`gm_recall_op`（5 索引）、`gm_recall_seq`、`gm_recall_source`（按批次删）、`player_debt`、`rollback_audit`、`rollback_audit_log` | 🔴 除 `gm_recall_source` 外均永久保留（仅发生 GM 事故处置时写入） | 低频运维表，合规留痕可接受 |
| 基础设施与写者栅栏（10 表） | `directory_shard`、`zone_merged_into`、`zone_merge_history`、`route_meta`、`writer_registry`、`writer_slot`、`writer_lifecycle_receipt`、`sql_writer_drain_run`、`sql_writer_freeze_ticket`、`sql_writer_maintenance_receipt` | 🟢 运维/合服/发布低频元数据表（不随玩家数增长） | 全服总量极小（MB 级） |

#### 4.5.3 邮箱服务 `mmorpg_mail`（9 表，[mail_table.proto](../../proto/mail/mail_table.proto)）

| 表名 | 索引数 | 清理机制（出处） | 单人满数据 & 审核要点 |
|---|---:|---|---|
| `mail_message`（`:7`） | 4 | 🟠 有 30 天过期清理（`go/mail/internal/data/sweep.go:119`），但 **`Sweep.Mode` 默认 `report_only`**（`policy.go:5`）！个人信上限 200 封 | 上线必须配 `Sweep.Mode = delete`；单人 200 封约 ~150~200 KiB |
| `mail_state`（`:111`） | 2 | 🟠 随 `mail_message` 过期同步清理（`sweep.go:106`），同样受 `Sweep.Mode` 控制 | 200~300 行 ≈ 30 KiB |
| **`mail_request_receipt`**（`:39`） | 0 | 🔴 **永久不清理**（`mail_table.proto:37` 明写“过期清理不删它”） | 每封个人信/榜奖/退货永留 1 行（~180 B），1 年 500 封 ≈ 90 KiB/人；建议加 **90~180 天清理** |
| **`mail_asset_op`**（`:142`） | **5** | 🔴 **无终态清理循环！**（与 `guild_asset_op`/`trade_asset_op` 不同，遗漏了 30 天终态清理） | 每次领邮件附件写 1 行 + 5 索引（~600 B/次），**永久无限涨**！**建议补齐 30 天 `CleanupTerminalOps`** |
| `mail_campaign` / `mail_campaign_shard` / `mail_campaign_recipient` | 0~2 | 🔴 活动邮件不随过期清理删除（`mail_table.proto:31`）；仅删角清 `recipient` | 每次全服活动每受众 1 行（~60 B），运营 100 次活动 ≈ 6 KiB/人；建议超 180 天归档 |
| `mail_box` / `mail_player_op_seq` | 0 | 🟢 每人固定 1~2 行（删角清） | < 200 B/人 |

#### 4.5.4 好友服务 `mmorpg_friend`（4 表，[friend_table.proto](../../proto/friend/friend_table.proto)）

| 表名 | 索引数 | 清理机制 & 上限 | 单人满数据 & 审核要点 |
|---|---:|---|---|
| `friend`（`:34`） | 1 | ⚠️ 业务硬上限默认 **200**（硬天花板 300，`config.go:217,508`）；双向 2 行/对 | 满 200 好友 ≈ 20 KiB（含反向索引） |
| `friend_block`（`:137`） | 1 | ⚠️ 硬上限 **200**（`config.go:229`） | 满 200 拉黑 ≈ 12 KiB |
| `friend_request`（`:51`） | 3 | 🟠 终态 7 天清理（`sweep_repo.go:364`），但 **`Sweep.Mode` 默认 `report_only`**（`config.go:276`）！待处理出站 50 + 入站 200 | **上线必须配 `Sweep.Mode = delete`**，否则终态申请永久累积 |
| `friend_capacity`（`:96`） | 1 | 🟠 零好友闲置行按 `RetentionDays` 清理（`sweep_repo.go:68`），受 `Sweep.Mode` 控制 | 1 行/人，~100 B |

#### 4.5.5 匹配与组队服务 `mmorpg_match`（48 表 [match_authority.proto](../../proto/match/match_authority.proto) + 7 表 [team_authority.proto](../../proto/team/team_authority.proto)）

> **⚠️ 本次全表深度审计的重大新发现**：除战报回放外，`mmorpg_match` 内有 **9 张高频按局/按操作写入的表完全没有清理循环（`NO_DELETE_ANYWHERE`）**，长期运营下会成为仅次于 `player_snapshot`/`transaction_log` 的第三大硬盘吞噬者！

| 风险级别 | 表名清单 | 索引数 | 单行大列与增长模型 | 当前清理状态 | 审核建议 |
|---|---|---:|---|---|---|
| 🔴 **高危无限涨（每局/每操作写大载荷）** | **`match_battle_settlement_source`**（`:366`） | 2 | `settlement_proto MEDIUMBLOB`（**与 `player_inbox_item` 存同一份 1.5~16 KiB 战斗结算！**每局每人 1 行） | 🔴 **永不清理** | 投递并终结超 7~30 天后删行或置空 `settlement_proto`（否则每局结算在 `match` 和 `inbox` 两库各存 1 份永久副本！） |
| 🔴 **高危无限涨** | **`match_battle_completion`**（`:343`） | 1 | `raw_payload MEDIUMBLOB`（**整局终局原件，上限 960 KiB**，每局 1 行） | 🔴 **永不清理** | 终局完成并结算确认超 30 天后置空 `raw_payload` 或冷归档（预计每活跃玩家 1 年 5~15 MiB） |
| 🔴 **高危无限涨** | **`match_formation`**（`:210`） | 2 | `create_request`、`members`、`ranked/tournament/duel_context` 等 14 个 BLOB/string 列，每局 1 行 | 🔴 **永不清理** | 终局超 30 天清理或归档 |
| 🔴 **高危无限涨** | **`match_ranked_battle`**（`:562`）、`match_rating_applied`（`:273`）、`match_grudge_applied`（`:929`） | 0~1 | 每场排位/江湖局 1~2 行（`match_ranked_battle` 含 `summary` BLOB） | 🔴 仅删角清 `ranked_battle`，其余永不清（2026-12-22 修订：`ranked_battle` 已补清理，本人打新的一局时删他 30 天前的；另两张逐张判过不清，见 §9.2） | 排位对局历史保留近 1~2 赛季；去重标记按 `battle_id` 30~90 天清理 |
| 🔴 **中危无限涨（请求/意图收据）** | `match_join_intent`（`:130`）、`match_direct_intent`（`:149`）、`match_challenge_invitation`（`:172`）、`match_jianghu_duel_invitation`（`:836`）、`team_action_receipt`（`team:85`）、`team_launch`（`team:129`，4 索引）、`team_launch_role`（`team:160`） | 0~4 | 每次匹配、组队操作、发战书、发起副本各写 1 行（含 `payload`/`result` BLOB） | 🔴 **全部无过期清理**（`join_intent`/`team_action_receipt` 仅删角才清） | **强烈建议**：全族加 7~30 天终态清理（或 TiDB TTL） |
| 🔴 **中危无限涨（排位/锦标赛按赛季累积）** | `match_ranked_season`、`match_ranked_player_season`、`match_ranked_reward`、`match_ranked_rivalry`、`match_ranked_featured_build`、`match_tournament_*`（9 表） | 0~3 | 每赛季每人/每战队若干行，按赛季线性累加 | 🔴 无跨赛季归档清理 | 每年 4~6 赛季体量可控（约 20~50 KiB/人/年），建议按赛季冷归档 |
| ⚠️ 有上限/有清理（安全可控） | `match_battle_report` / `match_player_battle_report`（100 局上限）；`match_battle_script`（10 份/人，`battlescriptlogic.go:23`）& `match_battle_script_review`（✅ **180 天清理**，`battle_script.go:447`）；`match_grudge_relation`（50 仇人）& `match_grudge_log`（20 条/仇人 = 1000 行上限，`jianghu_grudge.go:16-17`）；`match_tactical_puzzle` / `clear`；`match_trial_challenge_card`（✅ 过期删）；`match_spectator_intent`（✅ 删）；`team_invite_index` / `team_application_index`（✅ 清理）；`match_role_occupancy`（✅ 离局删） | 0~3 | 剧本+恩怨合计满数据约 ~220 KiB/人 | ✅/⚠️ 有界 | 审核：恩怨日志 `50 × 20 = 1000` 行可按需缩至 `30 × 10 = 300` 行 |
| 🟢 固定单行/低频小表 | `match_authority_ticket`、`match_network_profile`、`match_rating`、`match_ranked_player_prefs`、`match_spectator`、`match_spectator_head`、`match_battle_script_loadout`、`match_jianghu_duel_cooldown`、`match_global_policy`、`match_manual_resolution`、`match_rank_source`/`outbox`/`removal`、`team_authority`、`team_membership` | 0~3 | 每人 0~数行 | 🟢/⚠️ 低容量 | 注意 `match_rank_outbox` 投递完后应确认按 cursor 回收 |

#### 4.5.6 交易服务 `mmorpg_trade`（10 表，[trade_table.proto](../../proto/trade/trade_table.proto)）

| 表名 | 索引数 | 清理机制（出处） | 增长风险与审核建议 |
|---|---:|---|---|
| **`trade_commerce`**（`:168`） | **8** | 🔴 **无清理！** 承载全部集市上架、面对面交易、拍卖、求购单及 `workflow_proto` BLOB | **8 条二级索引**放大单行写与盘占用 ~4×，活跃商人 1 年成交 500~2000 单即 1~4 MiB 且永不删；**建议**：已结案/撤单超 90 天归档冷表 |
| `trade_listing`（`:30`） | 3 | 🔴 无清理（聚宝斋寄售，低频但永久留存） | 终态超 90~180 天归档 |
| `trade_asset_op`（`:108`） | 4 | 🟠 有 30 天终态清理（`asset_op_repo.go:1318`），但 **`AssetOp.CleanupEnabled` 默认 `false`**（`trade/config.go:293`）！ | **上线必须显式打开 `CleanupEnabled: true`** |
| `trade_favorite`（`:61`） | 1 | ⚠️ 每人上限 **100 条**（`trade/config.go:513`），取消/删角即删 | ~10 KiB/人，安全 |
| `trade_seller_review` / `violation` | 2 | 🔴 永久保留（信誉与纠纷追溯）；角色过户、删除时抹掉评价里买家的账号、IP、设备、评语 | 每单 ~200~400 B，按需按年冷归档。2026-12-22：`trade_seller_completed_order` 删了（成交数随合同结案同笔提交，不用去重表） |
| `trade_seller_credit` / `trade_player_op_seq` / `trade_commerce_guard` | 0 | 🟢 固定 1 行/人（或单笔守卫）；2026-12-22 起信用一名角色一行、删角时删，最多记 8 台常用设备与 32 个常用网段 | 约 1 KiB/人（`guard` 建议随结案清理） |

#### 4.5.7 帮会服务 `mmorpg_guild`（29 表，[guild_db.proto](../../proto/guild/guild_db.proto)）

| 风险级别 | 表名清单 | 索引数 | 清理机制（出处） | 审核建议 |
|---|---|---:|---|---|
| 🟠 默认关闭清理 | `guild_asset_op`（4 索引）、`guild_daily_counter`（1 索引）、`guild_client_request`（1 索引） | 1~4 | 🟠 均已实现 30 天清理（`asset_store.go:355,383,1501`），但 **`AssetOp.CleanupEnabled` 默认 `false`**（`guild/config.go:325`）！ | **上线必须打开 `CleanupEnabled: true`** |
| ✅ 已有清理/有上限 | `guild`、`guild_member`、`guild_application`（72h 过期清）、`guild_activity_progress`（写出新一期时清 8 天没人写过的旧期，`activity_repo.go` 的 `deleteExpiredActivityProgress`；2026-12-22 才有，原先这里写的「清旧期」不对）、历练的 `guild_trial_lobby` / `guild_trial_launch` / `guild_trial_launch_role` / `guild_trial_battle`（打完 101 天后以大厅为单位整组清，`trial_lobby_sql.go` 的 `PurgeEndedTrials`；2026-12-22 才有）、`guild_war_battle` 与 `guild_jianghu_grudge_applied`（同样 101 天，`settled_retention.go`；2026-12-22 才有）、`guild_war_weekly_progress`（开新一周时删本帮往周的；2026-12-22 才有）、`guild_war_rivalry`（一对帮会一行，换周重置；2026-12-22 前是一周一行）、`guild_trial_reward_owed`、`guild_war_credit_owed`、`guild_emblem_refund_owed`（发完就删）、`guild_name_hold`（7 天）、`guild_war_bounty`（`PurgeTerminalBounties`）、`guild_jianghu_grudge_record`（20 条/帮上限） | 0~5 | ✅/⚠️ 已有清理或严格上限 | 正常 |
| ⚪ 不清（2026-12-22 逐张判过） | `guild_war_feud`、`guild_jianghu_rival_summary` | 0~2 | 没有清理 | 前者一帮一天至多发一封，一行几百字节；后者是两帮历来的胜负，恩怨墙要显示，按对手数有界。读都不随历史涨。原来这一行列着 12 张「全部无清理」，其余 10 张已补上保留期，或者本来就清（移到上一行），或者每人固定一行（移到下一行）。为什么是 101 天、为什么历练要整组清，见[横向扩展设计](horizontal-scale-logical-db.md) §8.7「只增不减的表要有保留期」 |
| 🟢 固定小表 | `guild_player_state`、`guild_player_op_seq`、`guild_trial_lobby_slot`、`guild_war_leyline`、`guild_war_garrison`（含驻防快照）、`guild_war_player_state` | 0~1 | 🟢 每人/每帮固定 0~1 行 | 安全 |

#### 4.5.8 聊天服务 `mmorpg_chat`（9 表，[schema.go](../../go/chat/internal/authority/schema.go)）

| 表名清单 | 清理机制 | 单人容量 & 审核要点 |
|---|---|---|
| `chat_send_authority`、`chat_world_retraction`、`chat_report`、`chat_repeat_event`、`chat_private_daily_target`、`chat_platform_recheck`、`chat_platform_recheck_claim`、`chat_platform_recheck_done`（共 8 表） | ✅ **全仓最规范**：全部自带 TiDB 表级 **`TTL = accepted_at + INTERVAL 30 DAY`**（`constants.OriginalRetentionDays = 30`） | 活跃玩家 30 天约 ~200 KiB 逻辑 / ~290 KiB RF3；注意搬库/BR 恢复后必须确认 `TTL_ENABLE='ON'`（红线 C9） |
| `chat_policy`（1 表） | 🟢 全服 1 行策略表 | < 100 B |

#### 4.5.9 排行榜 `mmorpg_rank`（9 表，[rank_table.proto](../../proto/rank/rank_table.proto)）、支付 `mmorpg_payment`（4 表，[payment_table.proto](../../proto/payment/payment_table.proto)）与共享治理表（5 表）

| 域 | 表名清单 | 清理机制 | 审核建议 |
|---|---|---|---|
| **排行榜（9 表）** | `rank_board`、`rank_board_shard`、`rank_score`（仅删角清）、`rank_input_receipt`、`rank_settlement`、`rank_snapshot`、`rank_mail_reward`、`rank_mutation`、`rank_removed_entry` | 🔴 **跨期无清理**（每次开新榜/新周期都会新增整批 `rank_score`/`rank_input_receipt`/`rank_mutation`/`rank_snapshot`） | `rank_input_receipt` 与 `rank_mutation` 随每次刷分持续增长；建议对已结算超过 90 天的旧期次整批归档/清理 |
| **支付（4 表）** | `payment_intent`、`payment_spend`、`payment_txn`、`payment_channel_cursor` | 🔴 永久保留（金融/税务/对账合规必需，单人行数极少） | 合规要求保留，无需删除，按年冷归档即可 |
| **共享治理（5 表）** | `db_move_sentinel`、`owner_record`、`owner_instance_lease`、`owner_transition_log`、`role_fence` | 🟢 运维/角色级低频元数据（`owner_transition_log` 每次归属切换写一行，不是低频；2026-12-22 起 TiDB 上由 TTL 保留 90 天） | 全服总量极小 |

---

## 5. P0 / P1 瘦身方案详单与漏洞分析（供逐项勾选拍板）

### 5.1 P0 必改项（开服前必须落地：主档 -71%，Scene 内存 -62.5%，TiDB 盘量与写 IO 降一个数量级）

| 编号 | 瘦身项 & 现状痛点（代码出处） | 具体改造方案 | 预期收益 | 漏洞分析 / 避坑点 | 审核 |
|---|---|---|---|---|---|
| **P0-1** | **`asset_op_ledger.receipts` 膨胀且绑在高频 `WALLET` 行**<br>`asset_op_system.cpp:406` 所有 6 流每条指令无条件存 32B 高熵 SHA-256 摘要，保留 `1024` 步窗口（`asset_op_ledger.h:26`）；但 Go 侧 `MaxPending = 16`。满养成仅此字段占 **201.7 KiB**（主档 60.5%、Scene 内存 52%），每次加银两重写 207 KiB 不可压缩 `WALLET` 行。 | ① 缩窗：`WindowBits 1024→256`、`MaxSpan 512→128`（仍为 `MaxPending=16` 的 8 倍），C++ 与 Go 同步改；<br>② **按需存摘要**：无实例托管流（`GUILD_*`/`SYSTEM_CREDIT`/`GM_RECALL`）或已收到 Go `ack_watermark` 推进的已终结 seq 立即删 `receipt`（仅保留 256 位 `seen/applied` 位图 = 64 B/流）；<br>③（可选，上线前清库窗口）把 `asset_op_ledger` 迁到独立低频行，不拖累 `currency` 写盘。 | 满养成 `WALLET` **207 KiB → ~14 KiB（-93%）**；Scene 内存 **-1.33 MiB/人**；TiDB 写流量 **-90%+** | **漏洞 1**：若 Go/C++ `WindowBits` 不一致会触发 `ValidateAssetOpLedger` 永久 fail-closed → 必须双端同批改并补 golden 测试（红线 C5）；<br>**漏洞 2**：删 `receipt` 不能早于 Go 终结确认，否则丢失的首次 `TRADE_DEBIT` 重查拿不到原件或无法防篡改重放 → 仅裁剪 `seq <= go_acked_seq` 或仅删已 ACK 的 `snapshot`+非托管流旧摘要。 | `[ ]` |
| **P0-2** | **`BagAllData.ItemEntry` 装备双重序列化**<br>`bag_marshal.cpp:72-94` 写完 `entry.instance(15)` 后又把 `item_uuid/config_id/stack_size/acquire_seq/equip` 重复写进外层字段，白废 **47% 背包体积**。 | 删除 `ItemToEntry` 对字段 `1/2/3/13/14` 的冗余写入（只写 `pos=4`、`bag_type=5`、`instance=15`）；`ItemFromEntry` 保留旧分支或上线前直接要求 `has_instance()`；同步核查 Go 导出/校验工具是否还有读外层投影的读者。 | 满背包 **73.4 KiB → ~38.6 KiB（-47%）**；硬顶 **155 KiB → ~81 KiB**；`PlayerLastPersistedSnapshotComp` 内存立减 ~115 KiB | **漏洞**：若有 Go 侧工具（如 `debug_fetch`、GM 导包、交易检查）仍在读 `ItemEntry.config_id/equip` 而不读 `entry.instance`，删除外层会导致它们读出 0 → 改前必须全局 grep `\.GetItemUuid\|\.GetConfigId\|\.GetEquip\|\.item_uuid\|\.config_id` 清查全部读者！ | `[ ]` |
| **P0-3** | **`player_inbox_item` 终态永久留 16 KiB 载荷**<br>`player_inbox.yaml:134` 明文不清理，每局战斗结算永存 1.5~16 KiB，1 年 3,000 局即 4.5~10 MiB/人无限涨。 | 保留收据行与 `(shard,player_id,producer_kind,request_id)` 唯一键及 `content_sha256`（守住 IB-2/IB-9），新增后台分片任务：对 `state ∈ {APPLIED, REJECTED, VOIDED}` 且 `updated_ms < now - 14d` 的行执行 **`UPDATE SET payload = ''`**（置空大载荷，保留 ~120 B 永久幂等收据）。 | 收件箱长期盘量 **直降 90%+**（从 4.5~10 MiB/年降至 ~350 KiB/年） | **漏洞**：若对账/人工排查需要核验 `sha256(msg_type‖issued_at_ms‖payload) == content_sha256`，置空 `payload` 后重投仍可按 `content_sha256` 比对（IB-2/IB-9 完好），但无法从 `inbox` 反查原始掉落明细 → 保留期设 **14~30 天**（覆盖客服客诉窗口），历史明细走 `transaction_log` 冷存。 | `[ ]` |
| **P0-4** | **`player_snapshot` 进退场 100% 抽样 × 30 天**<br>`game_config.yaml:55-58` `login_enabled=true` + `logout_enabled=true` + `sample_per_mille=1000`，且跨 scene 切图也触发，占全库盘量近一半（~37.7 MiB RF3/人）。 | ① 先完成 P0-1/P0-2 使单份快照从 333 KiB 降到 ~96 KiB；<br>② 默认关闭 `login_enabled: false`，且跨节点切图不打 `SNAPSHOT_LOGOUT`（只在真正断线/下线或每 24 小时首登打 1 份）；<br>③ `data` 列入库前 Zstd 压缩 + 保留期按规模缩至 **7~14 天**（超期转 OSS）。 | 快照盘量与 Kafka 带宽 **直降 85%~95%**（从 37.7 MiB → ~2~4 MiB RF3/人） | **漏洞**：关闭 `login_enabled` 后，若玩家在单次长会话中崩溃且尚未下线，当天缺少会话起点快照 → 保留「每日首次进场 1 份」或「离场 1 份 + 交易/GM 前按需快照」，仍满足单人回档需求。 | `[ ]` |
| **P0-5** | **【本次全表盘点新挖出】外围永久累积黑洞 + 清理开关默认关闭**<br>① `match_battle_settlement_source`（每局又存一遍 1.5~16 KiB 结算！）/`match_battle_completion`（960 KiB 原件）/`match_formation`/`mail_asset_op`/`trade_commerce`（8 索引）/`match_*_intent`/`team_*`/`guild_trial_*`/`guild_war_battle` 均无清理（2026-12-22：`guild_*` 的已补上，见 §4.5.7）；<br>② `friend`/`mail` 清理默认 `report_only`，`guild`/`trade` 清理默认 `CleanupEnabled=false`。 | ① 生产 K8s/Helm 模板强制开启 `friend/mail` `Sweep.Mode=delete` 及 `guild/trade` `CleanupEnabled=true`（并在开服门禁脚本断言）；<br>② `match_battle_settlement_source`（已确认投递入箱超 14 天）、`match_battle_completion`（超 30 天置空 `raw_payload`）、`match_formation`、`match_*_intent`、`team_action_receipt`/`team_launch` 补齐终态清理或 TiDB TTL；<br>③ `mail_asset_op` 对齐 `guild`/`trade` 补齐 30 天 `CleanupTerminalOps`；`trade_commerce` 终态超 90 天归档冷表。 | 堵住 **5~20 MiB/人/年** 的跨库隐形暴涨漏洞，避免上线半年后 `mmorpg_match` / `mmorpg_mail` / `mmorpg_trade` 依次爆盘 | **漏洞**：清理 `match_battle_settlement_source` 必须限定 `dispatch_state = 已确认入箱/终结` 且超过安全期（14~30 天），严禁误删在途补投行；`mail_asset_op` 绝不删 `PENDING` / `MANUAL` 行。 | `[ ]` |

### 5.2 P1 上限收紧与结构优化项（消除理论打爆单行/单库风险）

| 编号 | 优化项 & 当前超配值（出处） | 建议目标值 / 改造方式 | 收益 & 漏洞/限制说明 | 审核 |
|---|---|---|---|---|
| **P1-1** | **`match_battle_report` 留 100 局 + 48 永久 pin**（`battle_report.go:30`、`player_season.h:125`） | 改为最近 **20 局** + 非 pin **30 天过期**；`pin_replay` 上限独立收口为 **10~12 局**（48 收藏仍可留纯配装摘要，不必全锁 512 KiB 录像） | 回放盘量 **-75%~80%**（8.4 MiB → ~1.5 MiB RF3/人）。注意：需与 Java 版同步 `BattleReportsKeptPerPlayer` 常量（红线 C10）。 | `[ ]` |
| **P1-2** | **`transaction_log` 180 天 + 7 条二级索引**（`rollback_database_table.proto:25`、`config.go:902`） | TiDB 热保留 **30 天**，30~180 天走 Kafka 旁路落 ClickHouse/OSS；评估移除 TiDB 上仅离线统计用的索引 | 审计流水 TiDB 盘量与写 IO **-80%**（26.4 MiB → ~4.5 MiB RF3/人）。注意：GM 批量回收 `gm_recall` 默认查近 30 天内流水，若需查超 30 天须从冷库导出。 | `[ ]` |
| **P1-3** | **`PlayerTravelPassComp` 64 期 × 64 个 64B 字符串 key 挂在 `WALLET` 行**（`travel_pass_rules.h:15-20`，硬顶 **271 KiB**） | 纪念头像框/称谓改按 `PlayerProfileComp` 规范走导表 `cfg_bit_index` 位图 `bytes`；已完成且全领的旧期次压缩为期次位图或迁出高频 `WALLET` 行 | 硬顶 **271 KiB → < 2 KiB（-99%）**，彻底消除 `WALLET` 行被运营期次顶爆的风险。遵守红线 C3（上线前调整组）与 C7（位图映射）。**2026-12-11 核实后不做**：271 KiB 是保险丝常数相乘，现有 6 期全领完只有 0.70 KiB，见 §9.3 末尾。 | `[ ]` |
| **P1-4** | **`PlayerActivityLedger` 上限 `kMaxLedgerRecords = 4096`**（`player_activity.cpp:31`，硬顶 **304 KiB**） | 当前 `mission.json` 仅 17 行、阈值上限 64；将 `kMaxLedgerRecords` 下调至 **256**，`kKeptPastClaims` 从 64 下调至 **16~32** | `GROWTH` 行理论硬顶从 **361 KiB → ~70 KiB**。遵守红线 C8（若上线后改，加载校验须容忍旧上限）。 | `[ ]` |
| **P1-5** | **`PlayerItemHoldComp` 允许 8 份 × 256 种物品**（`item_hold.h:48-50`，硬顶 **16.2 KiB**） | 下调为 **`kMaxHolds = 3`（1 战 + 1 改名 + 1 余量）× `kMaxLinesPerHold = 64`** | 消除 `PROFILE` 行理论膨胀，减少战斗备战扫描。 | `[ ]` |
| **P1-6** | **临时格 200 格 + `PlayerSpiritShopComp` 512 条永不清理**（`bag_system.h:52`、`spirit_shop_rules.h:27`） | 临时格 `kTempBagMaxCapacity` 从 **200 → 40~50**（已有溢出转邮件兜底）；`spirit_shop` 写入时自动剔除已过期且仅周限购（`lifetime_bought` 不受限）的历史行 | 背包理论上限 611→451 格（-26%）；消除 `spirit_shop` `ValidateComp` 的 `O(N^2)` 扫描与 `WALLET` 行垃圾残留。 | `[ ]` |
| **P1-7** | **`PetInstance` 冗余字段**（`player_pet_comp.proto:36-50`，22 只占 22.2 KiB / 内存 166 KiB） | 去掉与 `entry_allocated` 重复的 `entry_last_target`、去掉单宠私有 `entry_last_request_id`（统一收进 `client_request_ledger`）、`skill_table_ids` 与 `skill_ranks` 合一 | 宠物存档与 Scene 内存 **-30%~35%**（-6.5 KiB 线 / -55 KiB 内存）。遵守红线 C2（旧字段号 `reserved`）。 | `[ ]` |
| **P1-8** | **无上界历史数组与 `mail_request_receipt`**（`festival_beast`/`season.records`/`trial_journal.season_records`/`craft.book_unlocked_skill_ids`/`mail_request_receipt`） | ① `craft.book_unlocked_skill_ids` 改位图；<br>② `festival_beast` 清理已结束未达标的 `period_progress`，回执与 `season.records`/`trial_journal.season_records` 加合理上界或位图化；<br>③ `mail_request_receipt` 加 **90~180 天清理**（大于邮件最大重投窗口即可） | 消除运营 2~5 年后老玩家 `GROWTH` 行和邮箱库缓慢无界膨胀。遵守红线 C2/C7。 | `[ ]` |

---

## 6. 步骤分析与分阶段执行步骤

1. **阶段 0 · 负责人审核拍板（当前阶段）**：负责人审阅 §4 与 §5 勾选确认各条 P0/P1 取舍（重点拍板：`asset_op_ledger` 窗口与拆行、`player_inbox_item` 置空载荷天数、`player_snapshot` 触发策略与保留天数、`match_battle_report` 保留局数、`transaction_log` 热冷分层天数）。
2. **阶段 1 · 零协议改动的配置与清理开关收口（立即可做，风险最低）**：
   - 修改 `game_config.yaml` 与 K8s 模板：关闭 `audit_snapshot.login_enabled`、核定抽样率与 `SnapshotDays`/`TransactionLogDays`；
   - 生产部署清单强制开启 `friend`/`mail` `Sweep.Mode=delete`、`guild`/`trade` `AssetOp.CleanupEnabled=true`，并补 `k8s_deploy_contract.tests.ps1` 门禁断言。
3. **阶段 2 · 核心主档 P0 瘦身（开服前清库窗口内完成，同步 Java 版）**：
   - 落地 **P0-1**（`asset_op_ledger` 缩窗 + 裁剪已终结回执 + 可选独立行）与 **P0-2**（`bag_marshal` 去除 `ItemEntry` 外层重复投影，先清查所有读方）；
   - 扩充 `player_save_cost_test.cpp` 增加「资深满养成」夹具，实测并记录瘦身前后各行字节数、序列化耗时与进程 RSS 对比表（遵守 `AGENTS.md §6` 无对比表不宣称提升）。
4. **阶段 3 · 外围永久增长表治理（P0-3 / P0-5）**：
   - 依次补齐 `player_inbox_item` 终态超期置空 `payload`、`match_battle_settlement_source` / `match_battle_completion` / `match_formation` / `match_*_intent` / `team_*` 终态清理、`mail_asset_op` / `mail_request_receipt` 清理、`trade_commerce` 冷归档；每项均配主键点删单测与分片并发测试。
5. **阶段 4 · P1 上限收紧与位图化**：
   - 按负责人勾选清单收紧 `match_battle_report`（20 局+30 天）、`PlayerActivityLedger`、`item_holds`、临时格、`spirit_shop`，并对 `TravelPass` / `Craft` / `Pet` 做字段瘦身与位图化；同步跑 `dev_tools.ps1 -Command proto-gen-run`、客户端同步脚本与 Java `PARITY.md` 对账。

---

## 7. 执行记录（2026-12-09 第一批）

负责人口径：个人游戏、项目未上线、玩家数据可以全部清空；所有改动在 main 上、不开分支、不提交；按最标准的做法定，不等压测；Java 版只登记待做。
小节名是代码注释引用的锚点，改名要同步改注释。

### 7.0 个人游戏规模下的结论

- 单玩家存档的大头是三样**按窗口 / 上限预留、不是按玩法真实需要**的结构：资产账本窗口、背包条目的兼容投影、进退场 100% 审计快照。三样都在本批收掉（§7.1–§7.3）。
- 库里真正「永久只增」的是外围表：收件箱终态载荷、邮件资产指令、匹配结算原件与整局原件。本批把它们改成**行留作收据、大块载荷按保留期清空或删除**（§7.5–§7.6）。
- 审计流水 `transaction_log` 不缩（§7.4）：它是虚拟货币的消费与产出记录，保留期由追责与合规定，不由容量定。

### 7.1 资产账本窗口（B1）

- **改了什么**：每条资产流的账本窗口 W 从 1024 位缩到 256 位（4 个 fixed64）。C++ `kAssetOpWindowBits`（`cpp/libs/services/scene/player/system/asset_op_ledger.h`）与 Go `WindowBits`（`go/shared/assetop/classify.go`）同值；Go 侧 `MaxSpan` 按 W/2 = 128 卡死、`MaxPending` = 16、同纪元跳号上限 `MaxSeqJump` = W。
- **为什么能缩**：窗口内每个已记账 seq 留一条回执（32 字节请求摘要 + 关联号），W 直接决定账本在存档里的体积上限。单玩家最坏约 310 KB → 约 78 KB。正确性只要求「同一时刻还没定论的 seq 跨度」落在窗口里：MaxSpan 128 + MaxPending 16 远小于 256，余量是 127 次看不见的终结（W − MaxSpan − 1）。
- **代价**：GM 回收能拿到的到账证据上限变成每名玩家 768 条指令（3 条入账流 × 256），更早的指令走 needs_review 人工核。
- **旧数据**：旧 1024 位的账本按新上限 fail-closed 拒收，所以要全量清档（§7.8）。
- **为什么停在 256、不再缩到 128**（2026-12-18 定）：回执是现在存档和在线内存里最大的一块，实时数据、已提交快照、已确认字节三处各有一份；按 §9.6 的估算，重度玩家的在线内存约一半是它。再缩一半，重度玩家每人大约再省 25 KiB 存档、175 KiB 在线内存（估算）。不缩，理由按分量排：
  - **容错余量减半**。窗口的一半留给「scene 从没见过就被终结的号」（人工终结、180 天自动放弃），累计不超过这一半时新号才不会撞跳号上限（`go/shared/assetop/types.go` `DefaultLimits` 的注释）。256 时能容 127 个，128 时只剩 63 个；超了这条流要换纪元才能继续用。
  - **取证深度减半**。GM 回收能自动取证的入账指令从每人 768 条降到 384 条，更早的只能人工核。
  - **未决跨度减半**。一笔指令卡住没定论时，同一玩家同一条流上还能继续发的新指令从 128 笔降到 64 笔（`MaxSpan` 取窗口的一半）。
  - **省下的量和在线人数成正比**。个人游戏的规模下，1000 个重度玩家同时在线也只省约 175 MiB。
  - 以后要缩：C++ `kAssetOpWindowBits` 与 Go `WindowBits` 同改（`MaxSpan`、`MaxSeqJump` 由它算出），[资产通道设计](./guild-phase2/04-asset-channel.md) §4.4 / §4.29 的窗口证明按新值重核，旧账本按新上限拒收所以要再清一次档，Java 版同步。
- **比缩窗口更彻底、这次没做的办法**：让发指令的一方按流报「这个号以下都已定论」，scene 据此丢掉已定论的回执，只留位图（每条流 64 字节）。现在的协议里没有这样的水位，只有逐笔的托管回执确认（`RPCAckReceipt`）；§5.1 P0-1 ② 写的 `ack_watermark` 并不存在。加它要改资产通道的跨服务协议和窗口证明，还要保住 GM 回收的取证，是单独的一项设计，不是改常数。

### 7.2 背包条目去投影（B2）

- **改了什么**：存档里的 `ItemEntry`（`proto/common/database/bag_quest_mail_data.proto`）只留 `pos = 4`、`bag_type = 5`、`instance = 15`，1–3、6–14 全部 `reserved`。物品的身份与数值只在 `instance`（`ItemComp`）里存一份，不再有平铺的兼容投影。
- **读档**：没有 `instance` 的条目打 ERROR 并丢弃（`bag_marshal.cpp`），不按投影字段猜着还原。单测见 `cpp/tests/bag_test/bag_instance_data_test.cpp` 的 `ItemEntryWithoutInstanceIsDroppedNotRestored`。
- **不受影响**：客户端协议、资产指令里的 `AssetItemInstance`。持久化字段台账 `proto/persist_schema_gen.txt` 由生成器重出，不手改。

### 7.3 审计快照只在会话边界拍（B3）

- **改了什么**：LOGIN 快照只在真正进入会话时拍（`enter_gs_type != LOGIN_NONE`，即首登、顶号、重连进场）；LOGOUT 快照在会话换个地方继续时不拍（`player_exit::ContinuesSessionElsewhere`：换图换线改派、场景排空、身份冲突疏散）。断线、下线、停机、交易封存离场、准入被顶替、未知原因照拍——宁多拍不漏拍。
- **代码**：`player_exit_intent.h`、`player_lifecycle.cpp`；配置说明在 `bin/etc/game_config.yaml`；设计口径同步在 [player-audit-outbox.md](./player-audit-outbox.md) §5.5。单测 `cross_zone_test.cpp` 的 `ExitPersistCause.OnlyExitsThatEndTheSessionTakeTheLogoutSnapshot`。

### 7.4 审计保留期

- 审计快照 `player_snapshot` 保留期 30 → **14 天**（`go/data_service/internal/config/config.go` `defaultAuditSnapshotDays`）。快照只用于客诉回看与回档比对，两周够用。
- 审计流水 `transaction_log` **保持 180 天，不采纳 P1-2 的 30 天建议**：它是虚拟货币消费与产出的记录，追责、退款争议与合规检查要按月往回查。容量靠快照与外围表瘦身解决，不靠缩流水。
- `transaction_log` 的 7 条二级索引**一条都不删**（2026-12-10 逐条对了查询）：按玩家的两条、`(item_config_id, shard, timestamp_sec)`、`(tx_type, shard, timestamp_sec)` 对应 GM 回收的按玩家 / 按物品 / 按流水类型查询（`go/data_service/internal/store/transaction_log_store.go` 的 `TransactionLogQuery`，调用方 `recall_logic.go`）；`(shard, timestamp_sec)` 给保留期按段清理；`item_uuid` 追单件物品流向；`(to_player, correlation_id)` 给回收按指令补查。删任何一条，对应的查询就退回全表扫。

### 7.5 收件箱终态载荷（P0-3）

- 终态（APPLIED / REJECTED / VOIDED）且终结满 `TerminalPayloadRetentionDays`（默认 14，0 = 关）的条目，`payload` 置空；行、唯一键、seq、`content_sha256`、终态、原归属都留，仍是永久收据。
- 重投判重与 Battle 收据查询只核摘要（摘要是原文的 SHA-256，核摘要与核原文等价）。
- 做法与理由见 [player-inbox-service.md](./player-inbox-service.md) §9.1「终态行过了保留期只把载荷置空」。代码在 `go/player_inbox/internal/inbox/loops.go` 的 `payloadClearRound`、`store_maintenance.go` 的 `ClearTerminalPayloads`。

### 7.6 外围表清理（P0-5 第一批）

| 表 | 处置 | 保留期 | 代码 / 文档 |
|---|---|---|---|
| friend / mail 过期清理 | 出厂配置写 `Mode: delete`；代码默认仍是 `report_only`，只在漏配时兜底 | 原值 | `go/friend/etc/friend.yaml`、`go/mail/etc/mail.yaml`、`deploy/gm-admin/mail-config.yaml` |
| `mail_asset_op` | 终态（APPLIED / REJECTED / ABANDONED）删行；PENDING、MANUAL 永不删 | 30 天（`Sweep.AssetOpRetentionDays`） | `go/mail/internal/data/sweep.go` `SweepTerminalAssetOps`；[mail-system.md](./mail-system.md) §4.6 |
| `match_battle_settlement_source` | 落到终态（2 已入账 / 3 随角色作废）的**同一条语句**清空 `settlement_proto`，留摘要与收据列 | 无（终态即清） | `outcome_outbox.go`、`completion.go` |
| `match_battle_completion` | 已发布的 COMPLETE 原件过期清空；可签发试炼约战帖的局保留原件 | 30 天 | `go/match/internal/authority/completion_payload_purge.go`、`logic/completion_payload_purge.go` |
| `match_formation` | 终局落定的局过期清空建房原件 `create_request`（全员战斗快照，成局行里最大的一列），成局行留作收据；与终局原件同一步、同一个判定；COMPLETE 与 ABORT 都清（2026-12-10） | 30 天 | 同上 |

要点：
- **个人结算原件终态即清**：读 `settlement_proto` 的路径都限 `dispatch_state = 1`，终态行再没有人读它；收件箱那份载荷与整局原件各有保留期。不需要后台循环、不需要索引，强一致（与状态迁移同一条语句）。
- **整局原件按局处置**：终局落定之后还读两份原件的只有三处。
  - 终局 RPC 重放：改为只核摘要，不读成局。
  - 试炼约战帖签发核验：两份原件都读，而且玩家的最佳誓约纪录可以是很久以前的一局。所以可签发约战帖的局（PVE 胜局里有带试炼志条目的胜者，判定与签发共用 `trialCardEligibleFor`）两份原件都留着，其余清空。
  - guild 历练巡检的兜底结算（`MatchInternal.GetBattleCompletion`）：只在 guild 没消费到 Kafka 结果时读终局原件。保留期 30 天，长于 `match-results` 的 Kafka 保留期（7 天）。一局过了 30 天还没结算，guild 把它记成 POISON，原因写明「原件已过保留期」，不会按空结果结算（`go/guild/internal/logic/trial_background.go` `recoverTrialResult`）。
- **建房原件跟着终局原件一起清（2026-12-10）**：
  - 判定必须在同一步做：能不能签发约战帖要读终局原件，终局原件一清就再也判不了。所以同一页里先清 `match_formation.create_request`，再处置终局行。终局行一处置就离开扫描区间，反过来写、中途失败会把建房原件永远留下；按这个顺序，中途失败的局下一轮整页重来，两条写都幂等，不需要事务。
  - ABORT 的局没有终局原件、没有要发的结果，以前终局行的 `next_retry_ms` 恒为 0，扫不到。现在 `commitAbortTx` 把落库时刻写进这一列，ABORT 局和 COMPLETE 局走同一个清理：一轮里先扫 COMPLETE，再扫 ABORT。
  - ABORT 的建房原件**不在作废的那一刻清**：作废的局正是要排查的局（建房失败、执行进程失效），原件要留给排查，同样留 30 天。
  - 只清终局已落定的成局（state 5，或 state 4 且排期已退休，与 `FormationOutcomeDecided` 同一个条件）。到保留期还没落定的只会是等人工处置的异常局，原件留着。排位换季检查要数「本季还没落定的成局」，条件里带 `LENGTH(create_request) > 0`，所以没落定的成局绝不能清。
  - 清空之后各读者的表现：观战列表、观战准入先判终局（已落定直接回「不可观战」），不读原件；观战聊天室遇到空原件回「没有这个房间」；活动取消先读终局行，不走到原件。
- **guild / trade 的终态清理**早已出厂开启（见 §8 勘误），本批不动。

### 7.7 可水平扩展的清理范式（本批反复用到的做法）

1. **每个副本各跑一份幂等的分批清理，按片分工**：片号 = 业务实体 id 对 64 取模（id 由发号器打散，取模均匀），片按 HRW 分给各副本（Go 共享包 `workshard` / `shardowner`、match 的 `WorkShardScan`，2026-12-13 前叫 `WorkShardFilter`）。加副本就分走片，总吞吐随副本数增长；成员表短暂不一致时两个副本清同一片，只是各改各的行。
2. **片条件放在 `LIMIT` 之前，尽量落在扫描索引的列上**：别的副本的行在索引上就被筛掉、不回表。例如邮件资产指令按 `player_id` 分片（候选读的索引带着它），而不是按 `mail_id`。
3. **每条写都带原条件复核**：按主键改 / 删时重复候选条件，两个副本撞上同一行，后到的改 0 行。不加行锁读候选。
4. **翻页用游标，不每轮从头取前 N 条**：TiDB 删掉或改走的索引项在 GC 之前仍留在区间前端，从头读要先跨过它们。
5. **处置过的行移出扫描区间**：整局原件处置时把已无读者的排期列 `next_retry_ms` 归零，处置过的行落在 `next_retry_ms > 0` 之外，重启从头扫也不重翻；收件箱按片记内存游标，重启从最早的终态行起，只读不改地追上。
6. **载荷与收据分开**：行留着当幂等收据，摘要留着当比对依据，大块载荷按保留期清空；所有读者改成只核摘要。能在状态迁移时清的，就在同一条语句里清，不留给后台循环。
7. **长期读者决定保留期**：清之前把每一个读者找全；有合法的长期读者（如试炼约战帖）就把「它需要的那些行」排除在外，判定函数与读者共用一份，防止两处条件漂移。
8. **结局未知按各服务既有口径**：收件箱、邮件的写失败打排空 HOLD（写者冻结除外）；match 的保留期清理只做幂等写、失败下一轮重试，由 `MatchRetentionPurgeFailing` / `MatchRetentionBehind` 告警。

### 7.8 全量清档（上线前一次性）

B1、B2 让旧存档按新格式 fail-closed，所以要全清：MySQL 全部逻辑库（含 Go 各服务的 seq 表）、Redis、Kafka；etcd 只保留发号器的 `/id_issuer/` 与 `/id_registry/` 两组键（`AGENTS.md §6`）。步骤见交接单。

## 8. 勘误（对照代码核实，2026-12-09）

- 背包上限：仓库是 200 格，所以存档里背包条目的上限是 511 条，不是正文估的数；P1-6 的「511 → 361」按这个口径理解。
- P0-5 ② 说 guild / trade 清理默认 `CleanupEnabled = false`：不对。`go/guild/etc/guild.yaml` 与 `go/trade/etc/trade.yaml` 已写 `CleanupEnabled: true`；K8s 的 trade ConfigMap 不镜像 `Cleanup*` 是有意的：K8s 上交易资产通道 `AssetOp.Enabled` 固定 false、没有行可清，打开通道时要把这些键连同 `Enabled: true` 一起补进 ConfigMap（`go/trade/etc/trade.yaml` 第 156–158 行的说明）。
- 邮件过期清理配置在 `go/mail/etc/mail.yaml` 的 `Sweep` 段（第 60 行起）。
- （2026-12-18 补）§5.1 P0-1 ② 假定 Go 侧有按流推进的 `ack_watermark`：协议里没有这个字段（`proto/common/asset/asset_op.proto`、`go/shared/assetop` 都搜不到），所以「已终结的回执立即删」这一条没有可依据的信号，没有做。取舍见 §7.1 末两条。
- （2026-12-11 补）P1-3 把行旅通行证写成「64 期 × 64 个 64B 字符串 key」：这是 `travel_pass_rules.h` 的保险丝常数相乘，不是实际存的量；领奖记录本来就是位图。核实记录在 §9.3 末尾。
- （2026-12-11 补）§4.5.1-B 里 P1-4 到 P1-8 各行的判断（上限要压、字段重复、数组无上限）是按常数和字段名判的。逐项读代码之后的结论见 §9.3：都不改存储结构，灵市加了启动校验。

## 9. 请求收据的保留期、在线内存与没人读的字段，以及没做的部分（2026-12-10～12-11）

大块载荷（收件箱终态载荷、个人结算原件、整局终局原件、建房原件、邮件资产指令）已经清完，见 §7.5–§7.6。请求收据类表在 2026-12-10 连客户端一起做了（§9.1）。剩下的表按 §9.2、§9.3 定了结论。2026-12-11 又做了三件：已提交快照只留证据（§9.4）、删掉没人读的存档字段（§9.5）、给运营列了每个玩家的内存和存档花在哪（§9.6）。

### 9.1 请求收据类表：两端各守一半的保留期（2026-12-10 已实现，未编译、未运行）

涉及的表：`match_join_intent`、`match_direct_intent`、`team_action_receipt`、`team_launch` / `team_launch_role`。

**问题**
- 这些行是「持久原件」协议的服务端半边。客户端把入队、整队开战、组队动作的原件写在本机文件里，结果不明就带着原 `request_id` 回来问；服务端靠收据行认出「这是同一个请求」，回同一个结论。
- 以前两边都没有期限：服务端每个请求永久留一行（整队和点名成局意图还带整份原件），客户端的原件也一直留到服务端给出确定答复。
- 只在服务端按时间删是把容量问题换成正确性问题：离线很久的客户端带着旧原件回来，服务端查不到收据，就把它当新请求再办一遍。

**约定：两边各守一半**

| 一方 | 守什么 | 数值 |
|---|---|---|
| 客户端 | 原件从第一次落盘起只留这么久，过期不再重放（本机文件和进程里还挂着的那份都算） | 7 天（`DurableRequestFileStore.MatchRequestMaxAge`） |
| 服务端 | 终态收据从请求第一次落库起留够这么久再删 | 30 天（`requestReceiptRetention`） |

- 余量：客户端按「现在与落盘时刻的距离」判过期，往前往后都算。本机时钟被拨回时原件看起来来自未来，距离不超过 7 天的仍有效，所以真实寿命最多 14 天，比服务端短至少 16 天。时钟整体不准没有影响，只有原件存活期间改时钟才有影响。
- 过了保留期的 `request_id` 再来，服务端按一个新请求办，照常过全部准入校验（与观战意图的保留期同口径）。
- 这条约定防的是老实的客户端隔了很久把旧请求再办一次，不是防攻击：想多办一次的人随时可以发新请求，走的是同一套准入。所以不需要服务端去验客户端的时钟。

**客户端做法**（`mmorpg-client`）
- `Assets/Scripts/Net/DurableRequestFileStore.cs` 加了可选的保留期。给了保留期的存储把「第一次落盘的时刻」记在文件首部（`@first-saved-utc-ms:` 一行，排在归属修订号那一行之后），超过保留期的记录和「角色换主人之前留下的记录」走同一条作废路径：读不到、不占槽位、不参与比对、持锁读到就地删。
- 时刻记在文件内容里，不用文件修改时间：换设备、备份恢复、复制都会刷新修改时间；撤销入队这类状态转换是整文件替换，也会刷新，等于每转换一次续一次期。
- 保留期从这笔请求第一次落盘算起：重发前再存一次同一份不改时刻，状态转换沿用原时刻。
- 只有三处存储开了保留期：入队（`match-intents`，在 `FileMatchJoinRecovery` 里设）、整队开战（`team-match-intents`）、组队动作（`team-action-intents`）。聚宝斋、打造、活动领奖、瑞兽、帮会经济等其余存储不变，文件格式也不变：它们对应的服务端收据这次没有清，帮会经济另有自己的 6 天重放窗口。
- 进程里还挂着的原件同样受限（进程不退出、电脑休眠很久再回来的情况）。存储提供 `Retired(player, value)`，`TeamClient` 在两个重放点先问它：
  - 整队开战：玩家再点开战时，作废的原件放下，这一次按新请求发。恢复查询没有答复、原件又已过期时也放下，不再每 3 秒查一次（`TeamClient.ObserveStartIntent`，2026-12-11 补）。
  - 组队动作：自动重放前放下。这里有个容易写错的地方：重放走的是和新操作同一个 `Send`，原件一旦在 `Send` 里才被放下，就会被当成一笔新操作、配上新 `request_id` 发出去，正好是要防的事。所以放下之后当场判断「这一发重放的是不是它」，是就到此为止；玩家新点的别的操作照常继续。
- 入队请求从不重放，客户端只带着 `request_id` 查排队状态、发撤销。但结果不明的入队原来要等服务端回「已撤销」才离开排队：服务端的收据一旦清掉，就再也不会这么回，客户端会一直停在「排队中」。所以原件过期之后，「不在排」就是最终结论，直接离开排队（`BattleClient.JoinIntentExpired`，2026-12-11 补；客户端不重发入队，过了保留期的请求也不可能还在路上）。万象残局每次点击都是新 `request_id`，不落盘。
- 没记时刻的记录（内容损坏的，或者不限期的存储写的）不按时间作废，保住原有的「损坏记录挡住新操作、等玩家处理」。游戏没上线，玩家设备上没有旧格式记录。

**服务端做法**（`go/match`）

一个循环 `match.request_receipt.purge`，五类收据共用一个游标和一轮的时间上限：一类扫到末尾接着清下一类，上限先到就停在当前这一类，下一轮接着清。片按发起请求的玩家 id 分给各副本（§7.7 的范式）。

| 收据 | 能删的行 | 时间列 | 为什么删了没事 |
|---|---|---|---|
| `team_action_receipt` | 全部（写入即终态） | `created_ms` | 读者只有同请求重放 |
| `match_join_intent` | `state IN (2, 3)`；`state = 1` 还在恢复游标里，不删 | 新加 `created_ms` | 入队先按主键查意图，查不到就走新入队，票据占用照常校验；撤销墓碑删掉后，还握着原件的客户端再问会重发撤销、重新立墓碑 |
| `match_direct_intent` kind 1 | 已成局或已关闭 | 新加 `created_ms` | 五行幻境、试炼誓约的单人开局走入队请求进来；读者都是同请求按主键重放。恢复扫描只扫没成局也没关闭的行 |
| `match_direct_intent` kind 8 | 同上 | 同上 | 万象残局，`request_id` 由客户端每次新发 |
| `team_launch` state 5 | 已关单 | `enqueued_ms`（创建时写，之后不变） | 后台扫描只看没关单的（state 1–3）；state 5 的行只按主键读（同请求重放、回队伍的原请求结果）。2026-12-13 起建房成功就直接关成 5，关单时那一局可能还在打；清理按创建时刻满 30 天才删，远长于一局，删的时候战斗早已结束（2026-12-18 复核） |

- **整队关单要连着两样东西一起删，放在一个事务里**：
  - 成员占用行 `team_launch_role`：它只能顺着整队行的主键找到，留下它就再也没有人删。（2026-12-22 修订：原来写的理由是「成员行在、整队行不在，会当成还占着」。占用判定改成只看成员行自己的状态，关了单的不再算占用，这条理由不成立了，要一起删的结论不变。）
  - 同主键的 kind 1 点名成局意图：只删整队行、留下意图，同一请求再来会走到意图那一步，按字节比对原件，对不上就永远报冲突。
  - 加锁顺序与开局写入一致：整队行 → 意图 → 成员行。
- **只删终态的行**。还在恢复游标里的多久都不删；时间列是 0 的行年龄未知，也不删。漏改一个写入点只会多留，不会早删。
- **不清的意图类型**：kind 2、4、5、6、7（帮会活动、赛事、瑞兽、帮战、生死状）的原件由发起它的业务持有，可能很久之后重放；kind 3（切磋）跟着邀请表走，拒战墓碑也没有终态标记。
- **翻页与删除**：按 `(时间列, 玩家 id, request_high, request_low)` 的游标翻页，不每轮从头取前 N 条；删除按主键列表，并复核终态条件和时间条件。
- **不报「最老一行」**：收据积压只多占存储，没有对玩家的保留期承诺。清理坏了由失败轮数（`MatchRetentionPurgeFailing`，`purge="request_receipt"`）和循环停摆告警报。
- **表结构变化**：`match_join_intent`、`match_direct_intent` 各加一列 `created_ms`；这两张表和 `team_action_receipt` 各加一条给清理翻页用的索引（`match_direct_intent` 的以 `kind` 开头，另两条以时间列开头）。`CheckCandidateIndexes` 启动时核这三条索引在，缺了拒绝启动：没有索引每一页都是全表扫描，清理永远不前进。迁移器不给已有的表补普通索引，所以要清掉 match 库重建（见交接单）。

**顺带的好处**：`team_launch_role` 不再无限增长。（2026-12-22 修订：入队和开局的占用判定也不再翻保留期里关了单的开局，只读没关单的那几行，见[横向扩展设计](horizontal-scale-logical-db.md) §8.7「按人读历史表,只读没终结的」。）

**同一类里不清的表**

| 表 | 结论 | 原因 |
|---|---|---|
| `match_challenge_invitation`、`match_jianghu_duel_invitation` | 不清 | 每次邀约一行，量小；切磋邀请的表定义写明原件不删除，重放按它回原结论 |
| `mail_request_receipt` | 不清 | 它是服务端各发件方（scene 待寄邮件、rank、trade、match）寄信的判重收据，不是客户端请求。邮件行清掉之后同一请求再来，仍靠它回原 `mail_id`、不建第二封（[mail-system.md](./mail-system.md) §2.4.1，表定义写明过期清理不删它）。发件方会一直重试到成功，没有重放期限；删了收据，迟到的重寄会多发一封信。一行不到 200 字节，按 2000 日活、每人每天几封估，每年不到 1 GiB（估算，没有实测） |

### 9.2 明确不清的表

| 表 | 结论 | 原因 |
|---|---|---|
| `match_rating_applied` | 不清 | 它是评分入账「一局只算一次」的闸门：结果重放时靠它认出这一局已经算过，删掉就会重复加分。每行约 60 字节。（2026-12-22 修订：原来写的理由是换季要数它；换季改查待了结表 `match_ranked_unsettled`，不再读它，结论不变） |
| `match_grudge_applied` | 不清 | 每局一行、约 20 字节，是结果重放时「这一局只入账一次」的闸门。为它加索引和清理循环，比它占的盘还贵 |
| `match_ranked_battle` | 写新行时清（2026-12-22 改判，未编译） | 原来判「不清」，理由是「按 `battle_id` 查询时缺行回『尚未落账』的占位，删了旧行，旧局会显示成没结算」。查过客户端，它只查刚打完的那一局（结算页、重登补查），旧行没有读者。而这张表每局每人一行、约 250 字节：S1 每秒约 75 局、一局按 6 人估，一年约 3.5 TB（一份副本，没有实测）。现在评分入账写新行的那笔事务，顺手删他 30 天前的，一次至多 20 行（`ranked.go` 的 `trimRankedBattlesTx`），走现成的 `(player_id, settled_at_ms)` 索引。为什么不另起后台循环：按时间找旧行要加一条时间打头的索引，那正是写入热点；本人的评分行这时已经锁着，顺手删不会和别人互等。很久没打的人，最后那一局一直留着，重登补查不受影响 |
| `match_formation`（成局行本身） | 留作收据 | 建房原件清空后一行约几百字节。重放、取消、整队关单都按 `battle_id` 读它 |
| `trade_commerce`、`trade_listing` | 留着 | 是成交记录：成交双方共有，纠纷、防欺诈和买卖记录的保存期限都要它。按玩家的读不随历史涨（[横向扩展设计](horizontal-scale-logical-db.md) §8.7「读量要有上界」第 7 处）。（2026-12-22 修订：这一行原来还列着 `guild_trial_*`、`guild_war_battle`，写的是「没有逐个核读者，本批不动」。读者已经逐个核过，补上了保留期清理，见 §4.5.7） |

### 9.3 §5.2 的 P1 上限收紧

2026-12-11 逐项读了代码和策划表，每一项都有了结论。两处玩家看得见的上限按现值不动：P1-1 战报 100 条是负责人 2026-11-06 定的；P1-6 临时格 200 只是保险丝（理由见表），要改再由负责人定。

| 编号 | 结论 | 理由 |
|---|---|---|
| P1-1 战报条数 | 不动 | 玩家看得见，100 条是负责人定的 |
| P1-2 流水保留与索引 | 已定 | 保留 180 天、7 条索引都留（§7.4） |
| P1-3 行旅通行证 | 不做（2026-12-11 读代码和策划表后改判；12-10 写的「值得做，单独立项」是按 §5.2 的描述判的） | 领奖记录本来就是每期两个 64 位位图。字符串键存的是纪念头像框 / 称谓，每期 3 个。现有 6 期全领完 0.70 KiB，配满 64 期也只有 6.4 KiB，是 §5.2 所写硬顶 271 KiB 的 2.4%。核实记录在本节末尾 |
| P1-4 活跃账本上限 | 不改 | 上限只是保险丝，实际占用由任务表决定：已结束周期的来源全删，过去周期的领取记录只留 64 条（`player_activity.cpp`）。改小不省空间，反而有拒收的风险 |
| P1-5 道具预留上限 | 不改 | 平时只有 0 或 1 份预留（`item_hold.h`），上限不决定占用 |
| P1-6 临时格、灵市限购记录 | 临时格不改；灵市不剔除记录，加了启动校验 | 临时格：存档只写有物品的格（`bag_marshal.cpp`），空格不占存档也不占内存，200 是装不下时转邮件之前的缓冲上限，改小省不了空间。灵市：每个限购商品、每个共享组一人一条记录，换周时就地清零周计数，不按周累积；条数由表里的行数决定（现在 2 个限购商品、1 个共享组）。真正的风险是表行数超过上限 512 / 128 之后，买全的玩家再也买不了新的限购商品。所以 2026-12-11 起 `PlayerSpiritShopSystem::ValidateTables` 在表超限时让 scene 拒绝启动（用例 `PlayerSpiritShopTest.MoreLimitedGoodsRowsThanThePlayerCapFailValidation`） |
| P1-7 宠物字段 | 不改 | 见下 |
| P1-8 无上界数组 | 不改 | 见下 |

P1-7 宠物字段，§5.2 的三条建议逐条核过：
- `entry_last_target` 不是 `entry_allocated` 的副本。它是上一次「保存条目」请求带来的目标分配，用来认出同一请求的重发（请求号相同、内容也相同才按重发处理）；`entry_allocated` 是保存之后的结果，还带着本版本不认识的条目，切方案之后也会变。可以改成存请求内容的摘要（32 字节），但条目总点数是 20、一只宠物最多 20 项，每只最多省约 100 字节，22 只合计约 2 KiB，不值得为它改协议和判重逻辑。
- `entry_last_request_id` 不并进通用的请求账本：通用账本只有 32 格，别的请求会把它挤掉，挤掉之后同一请求的重发就认不出来了。它每只宠物一条，有上界。
- `skill_table_ids` 与 `skill_ranks` 不合并：前者是这只宠物拥有的技能，后者是公共技能原型学到的等级，是两件事。

P1-8 无上界数组，逐个核过，都按内容的数量增长，不按游玩次数增长：
- 瑞兽（`festival_beast_component`）：每期活动一条进度、每个奖励一条资格、每个奖励一条终身领取回执，每条 20–60 字节。按一年十来期活动算，一年在 1 KiB 以内。回执是防止重复领取的依据，不能删。
- 赛季（`season_component.records`）、试炼手记的季档（`trial_journal_component.season_records`）：每个赛季一条，每条几十字节。
- 研习解锁的技能（`craft_component.book_unlocked_skill_ids`）：每个已解锁的技能一个号，上界是能用技能书解锁的技能数。改成位图最多省约 0.25 KiB，代价是给技能表加位序列；位图规范写的是「优先」，不是必须，所以不改。
- `mail_request_receipt` 不在玩家存档里，结论见 §9.1 末尾。

**P1-3 行旅通行证：核实记录（2026-12-11）**

读了存档协议 `proto/common/component/player_travel_pass_comp.proto`、规则 `travel_pass_rules.h`、scene 逻辑 `player_travel_pass.cpp`、三张策划表（`TravelPassSeason`、`TravelPassTier`、`AfkPassRule`）和客户端的展示代码。结论是存储结构不改（不改位图、不压缩、不迁行）。

存的是什么：
- **领奖记录本来就是位图**。每期一条 `TravelPassSeasonProgress`，里面两个 `uint64`（`free_claimed_mask`、`premium_claimed_mask`），第 `tier_index − 1` 位表示这一档领过。这正是位图规范 §1 给按期轮换活动的做法：按期次独立存档，期内用小位图。
- **字符串键是纪念头像框 / 称谓的解锁记录，不是领奖记录**：每期的 `unlocked_cosmetic_keys`、轻享卡和季享卡附赠的 `bonus_cosmetic_keys`，加上当前佩戴的两个键。键只来自策划表（`TravelPassTier` 的档位奖励、`AfkPassRule` 的开卡附赠），玩家造不出来。
- **参加过的期次一直留着**，C++ scene 里没有删除期次的路径。

271 KiB 是怎么来的：`travel_pass_rules.h` 里几个保险丝常数相乘，64 期 × 每期 64 个键 × 每键 64 字节，再加 64 个附赠键。要到这个数，策划表得配出 4096 个不同的纪念头像框 / 称谓。

真实占用（按 2026-12-11 的 `data/TravelPassSeason.xlsx` 6 期、`data/TravelPassTier.xlsx` 60 行，照协议编码算出，不是实测）：

| 情形 | 大小 |
|---|---:|
| 一期满点、两条轨全领 | 97–107 B（其中 3 个键共 68–78 B） |
| 现有 6 期全领完，带两个附赠头像框、佩戴两件 | 712 B（0.70 KiB） |
| 假设配满 64 期，每期同样 3 个键 | 6.4 KiB（硬顶的 2.4%） |
| 同上，键改成位图 | 约 1.8 KiB |

它确实随期次增长：每参加一期多约 100 字节，不回收。按一个月出一期算，一年 1.2 KiB。

为什么不做：
- **键改位图不值**。每期能省的只有那 3 个键，约 70 字节，现有 6 期合计 430 字节。代价是新开一张带位序的纪念外观表，改 `TravelPassTier`、`AfkPassRule` 两张策划表的列，改存档协议、scene 逻辑和单测，Java 版跟做。
- **已领完的期次不压缩**。手记是书架制，期次不下架，每期的点数、典藏态、两个位图一直在用。渠道退款会把已解锁的典藏翻回未解锁（`RevokePremiumFromChargeback`），这时领过哪些典藏档必须还在，再买一次才不会重领。压成「这一期已完成」一位之后，退款要把它展开回去，等于在退款路径上多一套状态转换，换来的是每期不到 100 字节。
- **不迁出 `WALLET` 行**。0.70 KiB 不值得换 `OptionPersistGroup`。手记的每次变化（战斗积点、解锁扣灵石、领奖进银两）本来就和货币同一笔存盘。
- 和 P1-4、P1-5 同一个道理：上限是保险丝，占用由策划表决定。

**顺带修掉的一处**（不是容量问题）：`kMaxSeasons = 64` 到顶是拒收。期次表超过 64 行之后，参加满 64 期的玩家进不了新的一期：战斗积点不加也不报错（`PrepareBattleCredit`），解锁典藏在扣灵石之前回 `kTravelPassUnavailable`，好友赠礼被拒收并退款。以前 `ValidateTables` 不查期次行数；2026-12-11 起表超过 `kMaxSeasons` 行时 scene 拒绝启动，日志写明要调大哪个常数（用例 `PlayerTravelPassTest.MoreSeasonRowsThanThePlayerCapFailValidation`）。现在 6 期。

期次进度里的 `last_updated_at_ms` 只写不读，同日作为没人读的字段删掉（§9.5）。

**同一次核实又修了三处**（2026-12-11，P1-3 子会话补；同日第二轮把前两处从「在表上数格子」「购买时兜住、逼近上限再调大常数」改成按构造封顶；未编译、未运行）。三处都只看 scene 本地的表和单个玩家的组件，不引入跨实例状态：
- **每期纪念键数按构造封顶**。一期领到的纪念键都记在这一期的 `unlocked_cosmetic_keys` 里，满 `kMaxCosmeticsPerSeason`（64）个之后再领带键的档位一律失败（`AddCosmeticKey`）：那几档永远领不到，「一键全领」碰上它也整单失败。
  - 键只随某个「档位 × 轨道」领取位的首次置位而记，一位最多记一个；领取位不会被清掉（渠道退款只把典藏翻回未解锁）。所以一期的键数不超过领取位的个数。
  - 档位序号上限从 64 改成 32（`kMaxTiersPerSeason`，`ResolveTierRow` 在启动与热更时拦），`kMaxCosmeticsPerSeason` 直接定义成 2 × 32 = 64：领奖不会因为键满而失败，和表怎么改无关。现在每期 10 档。领取掩码仍是 `uint64`，只用低 32 位，存档大小不变。
  - 第一轮是在表上数带键的格子、超过 64 拒绝启动，已删。它会少算：策划把已发布格子的键去掉、再给新格子加键，领过旧格的玩家就比表上多一个键，而改已发布档位的奖励是允许的操作。
  - 用例 `PlayerTravelPassTest.TierIndexBeyondThePerSeasonCapFailsValidation`：第一期最后一档挪到序号 32 通过，挪到 33 不通过。
- **开卡附赠的头像框，每个套餐只送一次**。轻享卡、季享卡开卡送的头像框记在 `bonus_cosmetic_keys`（上限 `kMaxBonusCosmetics` 64）。原来扣款之后才记、记不进去也不管（`(void)GrantBonusCosmetic`）：附赠键已满 64 个又没有这个框的玩家，灵石扣了、天数加了，框静默丢了。第一轮加了扣款前预检；但按键去重的话，策划每期给套餐换一个框，老玩家每次开卡就多一个键，几年后满 64 个，之后的卡一张也买不了，当时只能写「逼近之前调大常数」。
  - 现在每个挂机卡套餐对一个玩家只结算一次附赠框，记在新字段 `PlayerTravelPassComp.bonus_frame_granted_plan_mask = 7` 的第 `AfkPassRule.id − 1` 位：送了、或者玩家本来就有这个键，就置位，之后再开这个套餐不再送。附赠键只随某一位的首次置位而多一个，所以键数 ≤ 置位数 ≤ 64，连买多少年都不会因为框记不下而买不了卡。`ValidateComp` 核「键数 ≤ 置位数」，不符就是坏存档。
  - 套餐 id 因此限 1..64，`AfkPassRule` 加表级 `(cfg_ids_permanent)`（台账 `afkpassrule_ids.txt`，现在 1、2）：复用旧 id，新套餐的框会被当成已送过。表里有越界的套餐 id 时，开通一律回 `kAfkPassUnavailable`。
  - 策划规则：**想让老玩家也拿到新框，就开新的套餐 id，别在已发布的套餐上换 `bonus_frame_key`**；换了的话，只有没从这个套餐拿过框的人拿到新框。客户端套餐卡的附赠文案不变。
  - 预检保留：`CanGrantBonusCosmetic` 在组件副本上跑同一个 `AddBonusCosmeticKey`，两边判定不会分叉。正常存档走不到拒绝；拒了就是存档坏了，整单拒绝、零扣费。扣款后记框的结果也检查，失败打 ERROR。
  - 存档每人最多多 11 字节。
  - 用例：`TravelPassRulesTest.BonusFrameIsRecordedOncePerPlan`；`AfkPassSystemTest.BonusFrameThatCannotBeRecordedRefusesThePurchaseBeforeCharging`（坏存档：键满而一位没置，零扣费拒绝；已有这个框时照常开卡并置位）。
- **期次 id 与档位 id 钉死**。存档按期次 id 记进度、按档位序号记领取位（第 `tier_index − 1` 位）。策划给已发布档位换了序号，或者把退役期次的 id 给了新的一期，玩家身上的领取位、典藏态、纪念键就对到别的内容上：该领的领不到，领过的能再领。两道防线：
  - 两张表加表级 `(cfg_ids_permanent)`：导表器把出现过的 id 记进台账，删掉发布过的行或复用退役 id 整批不产出，`table-bundle rollback` 也拒绝丢行的回滚。台账 `tools/data_table_exporter/state/permanent_ids/travelpassseason_ids.txt`、`travelpasstier_ids.txt`（6 行、60 行）和导出产物一起提交。
  - 档位 id 固定为「期次 id × 100 + 序号」（现有 60 行全部符合），`ResolveTierRow` 校验，启动与热更都过。想改序号只能换 id，旧 id 一消失导表就失败。用例 `PlayerTravelPassTest.TierIndexChangedUnderTheSameIdFailsValidation`；期次数上限的用例同步改成按这条规则生成档位 id。
  - 改已发布档位的奖励内容（同 id、同序号）不拦：那是策划的内容决定，不会让存档错位。
- 上面那条期次行数校验不用改：发布过的期次行删不掉（台账的 `retired=` 只给从未发布过的行），表上的行数不会少于玩家可能有进度的期次。
- Java 版、Python 版照做，登记在 Java 仓 `PARITY.md`。

### 9.4 已提交快照只留证据（2026-12-11，在线内存）

**问题**：每个在线玩家在 scene 里有三份整份存档：ECS 里的实时数据、`PlayerStoreClient` 的已确认字节（`confirmed`）、`PlayerLastPersistedSnapshotComp` 里的已提交快照。第三份每次确认提交都整份深拷贝一次，占在线内存的三分之一以上（§1.2 的估算）。

**读者到底读什么**（2026-12-11 逐个核了全部生产代码，只有下面这些）：

| 读者 | 读的字段 | 用途 |
|---|---|---|
| 资产通道 `asset_op_system.cpp` | `asset_op_ledger` | 一笔资产指令的结局是否已落盘 |
| 收件箱（含战斗结算）`player_inbox_system.cpp` | `inbox_ledger` | 回收件箱确认之前核「已落盘」 |
| 待寄邮件 `player_mail_outbox.cpp` | `mail_outbox` | 寄出之前核「这一条已落盘」 |
| 活跃领奖 `player_activity.cpp` | `mission_component`（里面的活跃账本） | 领取结果是否已落盘 |
| 装备打造 `player_equipment_v1.cpp`、材料领取 `player_equipment_material_reward.cpp` | `client_request_ledger` 的 `forge_revision`、`material_reward` | 提交水位是否已落盘 |
| 瑞兽领取 `player_festival_beast.cpp` | `festival_beast_component` 的领取回执，宠物的 `pet_id`、`pet_table_id` | 领到的宠物是否已落盘 |
| 以上全部，加角色准入 `role_admission_system.cpp` | `player_id` | 核这份快照是这名玩家的 |

背包、技能、赛季、手记、外观、货币等其余字段没有读者。存盘判脏不读快照（逐行比 `confirmed` 字节），退出收敛也不读。

**改法**：`PlayerLastPersistedSnapshotComp::Replace` 只拷上表这些字段，名单只在 `CopyEvidence` 一处。请求账本只留两个提交水位，逐条请求记录不拷；宠物只留身份。代次与提交序号（`committed_owner_epoch` / `committed_save_seq`）照旧。

**为什么安全**：
- 读者读的字段一个不少，判定结果和改动前一样。
- 没拷的字段在快照里读出来是空的。以后谁要从快照读新字段，得先加进 `CopyEvidence`；忘了加的话读到空值、判成「还没落盘」，后果是迟迟不确认，不会错误确认。
- 用例 `SaveSeq.SnapshotKeepsOnlyCommitEvidence`（`cpp/tests/cross_zone_test/save_seq_test.cpp`）钉住名单：保留的字段逐个断言；背包、赛季、货币、宠物名字等断言为空；再提交一份更小的存档时，上一份的证据不残留。

**省多少**（估算，没有实测）：满养成玩家第一批瘦身后的存档约 147 KiB，其中证据字段约 58 KiB（资产账本约 50 KiB 是大头）。快照从一整份降到这几样，在线内存每人约省 0.2–0.27 MiB。

**另外两份不能这样砍**：
- `confirmed` 字节不能换成摘要：结果不明的行要拿它原样重写，只带释放的那一笔也拿它当行内容（`player_store_client.cpp`）。
- 资产账本里每条回执的 32 字节请求摘要是 Go 侧核到账、GM 回收取证的依据，不能再裁。

### 9.5 删掉没人读的存档字段（2026-12-11）

**怎么找的**：从 `player_database` 出发，把存档里能到达的 100 个消息、686 个字段列全，再在 C++（`cpp/libs`、`cpp/nodes`）、Go（`go/`）、客户端（`mmorpg-client/Assets/Scripts`）里找每个字段的读取写法（C++ 的取值、`_size`、`has_`、`mutable_`，Go 与 C# 的属性名），生成物不算。口径偏保守：同名字段的误命中只会让结果漏报，不会把有读者的字段报成没人读。F: 盘掉线之后，用「读失败就退出」的版本重跑了一遍，读了 2921 个文件，结果不变。

**删了的 10 个**（字段号和名字都写进 `reserved`，以后不复用）：

| 消息.字段（字段号） | 原来谁写 | 为什么能删 |
|---|---|---|
| `PlayerProfileComp.celebration_week_start_ms`（20）、`celebration_bind_gold_claimed`（21） | 没有写入方 | 全城同乐早已改成不发银两，这本周账本没有用处 |
| `PlayerRenameOp.started_ms`（6） | 改名发起时 | 改名的期限记在物品预留上（`kHoldReviewAfterMs`），不读这个时刻 |
| `PlayerBattleResult.battle_silver_weekly_used`（44）、`battle_silver_weekly_soft_cap`（45） | 战斗结算 | 客户端不显示；本周银两的权威值在 `client_request_ledger.battle_economy` |
| `FestivalBeastPeriodProgress.last_win_at_ms`（4） | 瑞兽胜场 | 没有读者 |
| `FestivalBeastPermanentEligibility.earned_battle_id`（6） | 瑞兽达标 | 没有读者 |
| `TrialJournalSoloRecord.achieved_at_ms`（2）、`TrialJournalCoopRecord.achieved_at_ms`（3） | 试炼手记刷新纪录 | 客户端不显示纪录时刻 |
| `TravelPassSeasonProgress.last_updated_at_ms`（8） | 游历手记五处 | 没有读者；`RevokePremiumFromChargeback` 因此不再需要时刻参数 |

一起删掉的：C++ 里的写入、只为这些写入存在的 `BattleProgressionDelta::weeklySilverUsedAfter`、单测里给这些字段赋值和断言的行。

**扫到但留着的 3 个**：
- `BaseAttributesComp.stamina`：C++ 不写也不读，存盘前已清掉（`player_database_loader.cpp`），存档里本来就是 0 字节。但它在客户端可见的公共属性组件里，Java 版的战斗引擎里有它，删了要两版一起改，换来的只是每个实体 8 字节。
- `PlayerStressTestProbe.test_seq` / `test_sig`：压测探针，只在开了 `STRESS_TEST_PROBE` 的构建里写，比较存盘内容之前剔掉，属于压测设施。

**旧存档**：被删字段在旧存档里会当未知字段原样带着走；上线前本来就要全量清档（§7.8），不用为它们单独清。持久字段台账 `proto/persist_schema_gen.txt` 由生成器补 `retired=` 行，不手改。

**省多少**：都是几字节的时间戳或计数，合起来每个满养成玩家几百字节。删它们是为了不留没人用的数据，不是为了省空间。

### 9.6 每个玩家的内存和存档花在哪（2026-12-11，给运营）

下面的数都是估算，没有实测：存档按 §4.5.1-B 的满养成玩家，在线内存按「protobuf 对象约是序列化大小的 2.5–3 倍」折算。实测办法：Gemini 跑 `cpp/tests/bag_test/player_save_cost_test.cpp` 的 `PlayerSaveCostTest.ReportsStageCostsForThreeTiers`，它按三档玩家打印每一行的字节数（`[SaveCost] ... row_bytes`），结果回填本节。

**存档（每个满养成玩家）**

| 内容 | 第一批之前 | 现在 | 要不要存 |
|---|---:|---:|---|
| 资产到账回执（`asset_op_ledger`） | 202 KiB | 约 50 KiB | 要。跨服务核到账、GM 回收取证靠它；窗口 1024 → 256（§7.1） |
| 背包、仓库、装备（`bag_component`） | 73 KiB | 约 39 KiB | 要。每件物品原来存两遍，重复的那份删了（§7.2） |
| 宠物（22 只） | 22 KiB | 22 KiB | 要（§9.3 P1-7） |
| 赛季、试炼手记、任务、技能书、战斗结果等 | 约 37 KiB | 约 37 KiB | 要。每项几 KiB，按内容的数量增长（§9.3 P1-8） |
| 合计 | 334 KiB | 约 147 KiB | |

**在线内存（每个在线的满养成玩家，scene 进程）**

| 阶段 | 每人 | 说明 |
|---|---:|---|
| 第一批之前 | 约 2.6 MiB | §1.2，三份整份存档 |
| 第一批之后（12-09） | 约 1 MiB | 存档从 334 KiB 降到约 147 KiB，三份跟着变小 |
| 现在（12-11） | 约 0.7 MiB | 已提交快照只留约 58 KiB 的证据（§9.4） |

按满养成算，1 万人在线的 scene 合计约 7 GiB（第一批之前约 25 GiB，§1.3）。这是上界，普通活跃玩家的存档小得多。

**别的进程**：每个在线玩家在 gate 约 12 KiB、Redis 约 1.5 KiB（§1.2），存档不在 Redis 里。

**库里的外围数据**（不在玩家存档行里，按保留期清）：收件箱终态载荷 14 天（§7.5）、审计快照 14 天、流水 180 天（§7.4）、成局原件 30 天（§7.6）、匹配的请求收据 30 天（§9.1）。

**还能再省、这次不做的**：
- 资产账本窗口从 256 再缩到 128：重度玩家每人约省 25 KiB 存档、175 KiB 在线内存，是剩下最大的一块。不做的理由（容错余量、GM 回收取证深度都减半）和以后要做时的改法见 §7.1。
- 宠物条目的上一次请求改存摘要，每人约 2 KiB（§9.3 P1-7）；研习解锁的技能改位图，每人约 0.25 KiB（§9.3 P1-8）。两项都要改协议，省下的不到现在存档的 2%。
