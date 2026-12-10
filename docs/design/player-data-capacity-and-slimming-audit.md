# 玩家满数据容量核算、全库存储审计与瘦身设计清单

> **状态**：2026-12-08 只读审计与设计提案；**2026-12-09 第一批已落代码**（负责人定：未上线、数据可全清、全部在 main 上改、按最标准做法定、不等压测），执行记录、设计理由与剩余项见文末 §7–§9。代码**未编译、未跑测、未压测**，编译 / 跑测 / 清档交 Gemini（[交接单](../handoff/player-data-slimming-handoff-20261209.md)）。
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
   - 现有架构把 `asset_op_ledger`（4~6 流 × 1024 条 32B 高熵 SHA-256 摘要，不可压缩，~202~569 KiB）和 `travel_pass`（至多 64 期字符串数组，硬顶 271 KiB）与高频变动的 `currency` 放进同一行 `WALLET(7)`；结果每次战斗加银两/商店消费都要写 200+ KiB 不可压缩数据，既吃满写带宽又在硬上限下达到 84.5%（866 KiB），逼近 `playerstore.DefaultLimits().MaxRowBytes = 1 MiB` 拒存红线。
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
| 主键 & 索引（4 条） | `PK(id)`（NONCLUSTERED + 16 预切）；索引：`player_id`、`snapshot_guid`（另加生成列唯一键 `uk_snapshot_guid_nz`）、`(zone_id, shard, created_at)`、`(shard, created_at)` |
| 单行大小 | 元数据+4 索引 ~450 B + `data MEDIUMBLOB`（= 整份 `PlayerSnapshotEntry` 原字节，含完整 `player_database`：普通活跃 ~51 KiB，满养成 ~333 KiB，硬顶 ~1.4 MiB） |
| 触发频率 | `bin/etc/game_config.yaml:55-58` 默认 **`login_enabled: true` + `logout_enabled: true` + `sample_per_mille: 1000`（100% 全量）**；且每次**跨 scene 节点切图**也触发进/离场快照（`player_lifecycle.cpp`） |
| 保留与清理 | ✅ 有清理：`go/data_service/internal/store/snapshot_store.go:1021`，默认保留 **`SnapshotDays = 30` 天**（`go/data_service/internal/config/config.go:901`），每小时按 `BatchSize = 2000` 清理 |
| 容量账 | 活跃玩家按日均 2 进 2 出 = 4 份/天 × 30 天 = 120 份（保守 60 份）：满养成 60 份 × 333 KiB = **~20.0 MiB**（120 份达 40 MiB），叠加 4 索引与 RF=3 约 **~37.7 MiB/人** |
| **审核决策项** | `[ ]` 关闭 `login_enabled`（仅保留离场/每日首登 1 份，且跨节点切图不打快照） `[ ]` 保留期从 30 天降为 7~14 天或冷归档 OSS `[ ]` `data` 列入库前 Zstd/Gzip 压缩 |

### 4.2 审计流水 `transaction_log`（单人满养成 ~18.0 MiB 逻辑 / ~26.4 MiB TiDB RF3）

| 审核维度 | 现状事实（代码出处） |
|---|---|
| 所属库 & 定义 | 全局审计库 `<base>_ledger`，[rollback_database_table.proto:12-56](../../proto/common/database/rollback_database_table.proto) |
| 主键 & 索引（**7 条**！） | `PK(tx_id)`（NONCLUSTERED + 16 预切）；7 条二级索引：① `(from_player, timestamp_sec)` ② `(to_player, timestamp_sec)` ③ `(item_config_id, shard, timestamp_sec)` ④ `(tx_type, shard, timestamp_sec)` ⑤ `(shard, timestamp_sec)` ⑥ `(item_uuid)` ⑦ `(to_player, correlation_id)` |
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
| WALLET(7) | **`travel_pass`(#35)** | 1.04 KiB | **271.06 KiB** | 64 期 × 64 个 64B 字符串 key + 64 bonus key | 🟠 **P1-3 改位图** |
| WALLET(7) | `mail_outbox`(#27) | 0 B（正常空） | 11.50 KiB | 最多 32 封 × 16 物品 + 4 货币 + 标题正文 | ⚠️ 瞬态队列，上限 32 可压至 16 |
| WALLET(7) | `spirit_shop`(#34) | 0.50 KiB | 10.11 KiB | 512 商品 + 128 组限购；周限购永不清理 | 🟠 **P1-6 过期周记录自动清** |
| WALLET(7) | `inbox_ledger`(#20) | 2.39 KiB | 2.39 KiB | 3 域 × 32 条近期结局 | ✅ 有界合理 |
| WALLET(7) | `client_request_ledger`(#25) | 1.86 KiB | 1.86 KiB | 32 条（57 字段稀疏，但 C++ 内存占 ~13 KiB）+ 3 个周账本 | ✅ 线体积小，注意 C++ `oneof` 瘦身 |
| WALLET(7) | `currency`(#8) / `mystery_merchant`(#22) | 0.08 KiB | 0.35 KiB | 4 币种 + 欠款 / 6 格限购（换轮覆盖） | ✅ 极小 |
| **BAG(8)** | **`bag_component`(#13)** | **73.37 KiB** | **155.39 KiB** | 100 背包 + 300 仓库 + 11 装备 + **200 临时格**；**每件写 2 遍** | 🔴 **P0-2 去双写 + P1-6 缩临时格** |
| **GROWTH(3)** | **`mission_component`(#14)** | 4.33 KiB | **304.20 KiB** | 3 scope；已完成用位图（优），但 **`PlayerActivityLedger` 上限 4096** | 🟠 **P1-4 上限压到 128~256** |
| GROWTH(3) | **`pet_component`(#12)** | **22.18 KiB** | 22.18 KiB | 22 只宝宝，每只含 8 个 Map（`entry_last_target` 与 `entry_allocated` 重复） | 🟠 **P1-7 去冗余字段** |
| GROWTH(3) | `trial_journal_component`(#31) | 6.65 KiB | 13.26 KiB+ | 42 格 × 多规则版本（含 4 队友名）；**`season_records` 无上限** | 🟠 **P1-8 季档封顶/位图** |
| GROWTH(3) | `season_component`(#30) | 8.29 KiB | 8.43 KiB+ | 48 条战报配装收藏；**`records` 历史赛季永不删** | 🟠 **P1-8 历史赛季封顶/归档** |
| GROWTH(3) | `craft_component`(#32) | 3.79 KiB | 3.99 KiB | 100 本未学技能书（含署名）；`book_unlocked_skill_ids` 用 `repeated uint32` | 🟠 **P1-8 已解锁改位图** |
| GROWTH(3) | `festival_beast_component`(#33) | 0.75 KiB | 3.72 KiB+ | **`period_progress` / `eligibilities` / `claim_receipts` 均无上限** | 🟠 **P1-8 过期进度清理+回执封顶** |
| GROWTH(3) | `skill_list`(#4) / `equip_loadout`(#36) / `attribute`(#11) | 2.85 KiB | 5.05 KiB | 192 技能 + 7 技能方案 + 7 装备方案 + 3 属性方案 | ✅ 有界可控 |
| **PROFILE(4)** | **`item_holds`(#26)** | 0.12 KiB | **16.23 KiB** | **上限 8 份 × 256 种物品**（实际最多 1 战 + 1 改名） | 🟠 **P1-5 压至 2 份 × 32 种** |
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
| 🔴 **高危无限涨** | **`match_ranked_battle`**（`:562`）、`match_rating_applied`（`:273`）、`match_grudge_applied`（`:929`） | 0~1 | 每场排位/江湖局 1~2 行（`match_ranked_battle` 含 `summary` BLOB） | 🔴 仅删角清 `ranked_battle`，其余永不清 | 排位对局历史保留近 1~2 赛季；去重标记按 `battle_id` 30~90 天清理 |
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
| `trade_seller_completed_order` / `review` / `violation` | 2 | 🔴 永久保留（信誉与纠纷追溯） | 每单 ~200~400 B，按需按年冷归档 |
| `trade_seller_credit` / `trade_player_op_seq` / `trade_commerce_guard` | 0 | 🟢 固定 1~2 行/人（或单笔守卫） | < 1 KiB/人（`guard` 建议随结案清理） |

#### 4.5.7 帮会服务 `mmorpg_guild`（29 表，[guild_db.proto](../../proto/guild/guild_db.proto)）

| 风险级别 | 表名清单 | 索引数 | 清理机制（出处） | 审核建议 |
|---|---|---:|---|---|
| 🟠 默认关闭清理 | `guild_asset_op`（4 索引）、`guild_daily_counter`（1 索引）、`guild_client_request`（1 索引） | 1~4 | 🟠 均已实现 30 天清理（`asset_store.go:355,383,1501`），但 **`AssetOp.CleanupEnabled` 默认 `false`**（`guild/config.go:325`）！ | **上线必须打开 `CleanupEnabled: true`** |
| ✅ 已有清理/有上限 | `guild`、`guild_member`、`guild_application`（72h 过期清）、`guild_activity_progress`（清旧期）、`guild_trial_battle`、`guild_trial_reward_owed`、`guild_name_hold`（7 天）、`guild_war_bounty`（`PurgeTerminalBounties`）、`guild_jianghu_grudge_record`（20 条/帮上限） | 0~5 | ✅/⚠️ 已有清理或严格上限 | 正常 |
| 🔴 无清理（随开局/周次增长） | **`guild_trial_lobby`**（含 `view/original/consent_proto` 3 个 BLOB）、`guild_trial_lobby_slot`、`guild_trial_launch`（含 4 个 BLOB）、`guild_trial_launch_role`、**`guild_war_battle`**（含 `summary_payload` BLOB + 3 索引）、`guild_war_feud`、`guild_war_weekly_progress`、`guild_war_rivalry`、`guild_war_credit_owed`、`guild_emblem_refund_owed`、`guild_jianghu_grudge_applied`、`guild_jianghu_rival_summary` | 0~3 | 🔴 全部 `NO_DELETE_ANYWHERE` | `trial_lobby/launch` 与 `war_battle/feud` 为按场次增长表，**建议补 30~90 天终态清理** |
| 🟢 固定小表 | `guild_player_state`、`guild_player_op_seq`、`guild_war_leyline`、`guild_war_garrison`（含驻防快照）、`guild_war_player_state` | 0~1 | 🟢 每人/每帮固定 0~1 行 | 安全 |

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
| **共享治理（5 表）** | `db_move_sentinel`、`owner_record`、`owner_instance_lease`、`owner_transition_log`、`role_fence` | 🟢 运维/角色级低频元数据（`owner_transition_log` 可按 90 天清理） | 全服总量极小 |

---

## 5. P0 / P1 瘦身方案详单与漏洞分析（供逐项勾选拍板）

### 5.1 P0 必改项（开服前必须落地：主档 -71%，Scene 内存 -62.5%，TiDB 盘量与写 IO 降一个数量级）

| 编号 | 瘦身项 & 现状痛点（代码出处） | 具体改造方案 | 预期收益 | 漏洞分析 / 避坑点 | 审核 |
|---|---|---|---|---|---|
| **P0-1** | **`asset_op_ledger.receipts` 膨胀且绑在高频 `WALLET` 行**<br>`asset_op_system.cpp:406` 所有 6 流每条指令无条件存 32B 高熵 SHA-256 摘要，保留 `1024` 步窗口（`asset_op_ledger.h:26`）；但 Go 侧 `MaxPending = 16`。满养成仅此字段占 **201.7 KiB**（主档 60.5%、Scene 内存 52%），每次加银两重写 207 KiB 不可压缩 `WALLET` 行。 | ① 缩窗：`WindowBits 1024→256`、`MaxSpan 512→128`（仍为 `MaxPending=16` 的 8 倍），C++ 与 Go 同步改；<br>② **按需存摘要**：无实例托管流（`GUILD_*`/`SYSTEM_CREDIT`/`GM_RECALL`）或已收到 Go `ack_watermark` 推进的已终结 seq 立即删 `receipt`（仅保留 256 位 `seen/applied` 位图 = 64 B/流）；<br>③（可选，上线前清库窗口）把 `asset_op_ledger` 迁到独立低频行，不拖累 `currency` 写盘。 | 满养成 `WALLET` **207 KiB → ~14 KiB（-93%）**；Scene 内存 **-1.33 MiB/人**；TiDB 写流量 **-90%+** | **漏洞 1**：若 Go/C++ `WindowBits` 不一致会触发 `ValidateAssetOpLedger` 永久 fail-closed → 必须双端同批改并补 golden 测试（红线 C5）；<br>**漏洞 2**：删 `receipt` 不能早于 Go 终结确认，否则丢失的首次 `TRADE_DEBIT` 重查拿不到原件或无法防篡改重放 → 仅裁剪 `seq <= go_acked_seq` 或仅删已 ACK 的 `snapshot`+非托管流旧摘要。 | `[ ]` |
| **P0-2** | **`BagAllData.ItemEntry` 装备双重序列化**<br>`bag_marshal.cpp:72-94` 写完 `entry.instance(15)` 后又把 `item_uuid/config_id/stack_size/acquire_seq/equip` 重复写进外层字段，白废 **47% 背包体积**。 | 删除 `ItemToEntry` 对字段 `1/2/3/13/14` 的冗余写入（只写 `pos=4`、`bag_type=5`、`instance=15`）；`ItemFromEntry` 保留旧分支或上线前直接要求 `has_instance()`；同步核查 Go 导出/校验工具是否还有读外层投影的读者。 | 满背包 **73.4 KiB → ~38.6 KiB（-47%）**；硬顶 **155 KiB → ~81 KiB**；`PlayerLastPersistedSnapshotComp` 内存立减 ~115 KiB | **漏洞**：若有 Go 侧工具（如 `debug_fetch`、GM 导包、交易检查）仍在读 `ItemEntry.config_id/equip` 而不读 `entry.instance`，删除外层会导致它们读出 0 → 改前必须全局 grep `\.GetItemUuid\|\.GetConfigId\|\.GetEquip\|\.item_uuid\|\.config_id` 清查全部读者！ | `[ ]` |
| **P0-3** | **`player_inbox_item` 终态永久留 16 KiB 载荷**<br>`player_inbox.yaml:134` 明文不清理，每局战斗结算永存 1.5~16 KiB，1 年 3,000 局即 4.5~10 MiB/人无限涨。 | 保留收据行与 `(shard,player_id,producer_kind,request_id)` 唯一键及 `content_sha256`（守住 IB-2/IB-9），新增后台分片任务：对 `state ∈ {APPLIED, REJECTED, VOIDED}` 且 `updated_ms < now - 14d` 的行执行 **`UPDATE SET payload = ''`**（置空大载荷，保留 ~120 B 永久幂等收据）。 | 收件箱长期盘量 **直降 90%+**（从 4.5~10 MiB/年降至 ~350 KiB/年） | **漏洞**：若对账/人工排查需要核验 `sha256(msg_type‖issued_at_ms‖payload) == content_sha256`，置空 `payload` 后重投仍可按 `content_sha256` 比对（IB-2/IB-9 完好），但无法从 `inbox` 反查原始掉落明细 → 保留期设 **14~30 天**（覆盖客服客诉窗口），历史明细走 `transaction_log` 冷存。 | `[ ]` |
| **P0-4** | **`player_snapshot` 进退场 100% 抽样 × 30 天**<br>`game_config.yaml:55-58` `login_enabled=true` + `logout_enabled=true` + `sample_per_mille=1000`，且跨 scene 切图也触发，占全库盘量近一半（~37.7 MiB RF3/人）。 | ① 先完成 P0-1/P0-2 使单份快照从 333 KiB 降到 ~96 KiB；<br>② 默认关闭 `login_enabled: false`，且跨节点切图不打 `SNAPSHOT_LOGOUT`（只在真正断线/下线或每 24 小时首登打 1 份）；<br>③ `data` 列入库前 Zstd 压缩 + 保留期按规模缩至 **7~14 天**（超期转 OSS）。 | 快照盘量与 Kafka 带宽 **直降 85%~95%**（从 37.7 MiB → ~2~4 MiB RF3/人） | **漏洞**：关闭 `login_enabled` 后，若玩家在单次长会话中崩溃且尚未下线，当天缺少会话起点快照 → 保留「每日首次进场 1 份」或「离场 1 份 + 交易/GM 前按需快照」，仍满足单人回档需求。 | `[ ]` |
| **P0-5** | **【本次全表盘点新挖出】外围永久累积黑洞 + 清理开关默认关闭**<br>① `match_battle_settlement_source`（每局又存一遍 1.5~16 KiB 结算！）/`match_battle_completion`（960 KiB 原件）/`match_formation`/`mail_asset_op`/`trade_commerce`（8 索引）/`match_*_intent`/`team_*`/`guild_trial_*`/`guild_war_battle` 均无清理；<br>② `friend`/`mail` 清理默认 `report_only`，`guild`/`trade` 清理默认 `CleanupEnabled=false`。 | ① 生产 K8s/Helm 模板强制开启 `friend/mail` `Sweep.Mode=delete` 及 `guild/trade` `CleanupEnabled=true`（并在开服门禁脚本断言）；<br>② `match_battle_settlement_source`（已确认投递入箱超 14 天）、`match_battle_completion`（超 30 天置空 `raw_payload`）、`match_formation`、`match_*_intent`、`team_action_receipt`/`team_launch` 补齐终态清理或 TiDB TTL；<br>③ `mail_asset_op` 对齐 `guild`/`trade` 补齐 30 天 `CleanupTerminalOps`；`trade_commerce` 终态超 90 天归档冷表。 | 堵住 **5~20 MiB/人/年** 的跨库隐形暴涨漏洞，避免上线半年后 `mmorpg_match` / `mmorpg_mail` / `mmorpg_trade` 依次爆盘 | **漏洞**：清理 `match_battle_settlement_source` 必须限定 `dispatch_state = 已确认入箱/终结` 且超过安全期（14~30 天），严禁误删在途补投行；`mail_asset_op` 绝不删 `PENDING` / `MANUAL` 行。 | `[ ]` |

### 5.2 P1 上限收紧与结构优化项（消除理论打爆单行/单库风险）

| 编号 | 优化项 & 当前超配值（出处） | 建议目标值 / 改造方式 | 收益 & 漏洞/限制说明 | 审核 |
|---|---|---|---|---|
| **P1-1** | **`match_battle_report` 留 100 局 + 48 永久 pin**（`battle_report.go:30`、`player_season.h:125`） | 改为最近 **20 局** + 非 pin **30 天过期**；`pin_replay` 上限独立收口为 **10~12 局**（48 收藏仍可留纯配装摘要，不必全锁 512 KiB 录像） | 回放盘量 **-75%~80%**（8.4 MiB → ~1.5 MiB RF3/人）。注意：需与 Java 版同步 `BattleReportsKeptPerPlayer` 常量（红线 C10）。 | `[ ]` |
| **P1-2** | **`transaction_log` 180 天 + 7 条二级索引**（`rollback_database_table.proto:25`、`config.go:902`） | TiDB 热保留 **30 天**，30~180 天走 Kafka 旁路落 ClickHouse/OSS；评估移除 TiDB 上仅离线统计用的索引 | 审计流水 TiDB 盘量与写 IO **-80%**（26.4 MiB → ~4.5 MiB RF3/人）。注意：GM 批量回收 `gm_recall` 默认查近 30 天内流水，若需查超 30 天须从冷库导出。 | `[ ]` |
| **P1-3** | **`PlayerTravelPassComp` 64 期 × 64 个 64B 字符串 key 挂在 `WALLET` 行**（`travel_pass_rules.h:15-20`，硬顶 **271 KiB**） | 纪念头像框/称谓改按 `PlayerProfileComp` 规范走导表 `cfg_bit_index` 位图 `bytes`；已完成且全领的旧期次压缩为期次位图或迁出高频 `WALLET` 行 | 硬顶 **271 KiB → < 2 KiB（-99%）**，彻底消除 `WALLET` 行被运营期次顶爆的风险。遵守红线 C3（上线前调整组）与 C7（位图映射）。 | `[ ]` |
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

要点：
- **个人结算原件终态即清**：读 `settlement_proto` 的路径都限 `dispatch_state = 1`，终态行再没有人读它；收件箱那份载荷与整局原件各有保留期。不需要后台循环、不需要索引，强一致（与状态迁移同一条语句）。
- **整局原件按局处置**：读者只剩终局 RPC 重放（改为只核摘要）与试炼约战帖签发核验。玩家的最佳誓约纪录可以是很久以前的一局，所以可签发约战帖的局（PVE 胜局里有带试炼志条目的胜者，判定与签发共用 `trialCardEligibleFor`）原件留着，其余清空。约战帖签发还读 `match_formation.create_request`，以后清成局表时同样要留这些局。
- **guild / trade 的终态清理**早已出厂开启（见 §8 勘误），本批不动。

### 7.7 可水平扩展的清理范式（本批反复用到的做法）

1. **每个副本各跑一份幂等的分批清理，按片分工**：片号 = 业务实体 id 对 64 取模（id 由发号器打散，取模均匀），片按 HRW 分给各副本（Go 共享包 `workshard` / `shardowner`、match 的 `WorkShardFilter`）。加副本就分走片，总吞吐随副本数增长；成员表短暂不一致时两个副本清同一片，只是各改各的行。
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

## 9. 剩余项（交 Gemini，按 §7.7 的范式做）

逐表的读者清单、约束与验收写在[交接单](../handoff/player-data-slimming-handoff-20261209.md)：`match_formation`、`match_*_intent` 与各类邀约 / 收据表、`team_action_receipt` / `team_launch*`、`match_ranked_battle` / `match_rating_applied` / `match_grudge_applied`、`trade_commerce`、`mail_request_receipt`、`guild_trial_*` / `guild_war_battle`、`transaction_log` 索引复核，以及 §5.2 的 P1 上限收紧。
