# zone Redis 回退防护：「Redis 回退一族」6 条 low 的合并设计

> **部分过期(2026-10-30)**:玩家存档不再进 Redis,本文里关于存档副本、身份戳、`owner_counter_behind` 的部分已删除。协调键(`owner_epoch`、`location`、`handoff`、`handoff_fence`)的回退风险仍然按本文判断。

> **2026-10-23 初始持久基底后继（待正式生成与运行验证）**：正式 Create 目录与双 SQL 初始行同一 TiDB 事务严格 INSERT，持久 marker 只在首次成功写入；保留无 actor 初始提交 `(1,1)`，首任 actor 由 SceneManager 在采纳地板后铸到 2。完整合同与免冷读种子的提交后顺序见[建角初始持久提交](new-player-first-enter-no-cold-read.md#建角初始持久提交)。空 SQL 或零序号旧缓存不能证明新号，任一真实玩家行缺失均拒绝。

- **2026-10-24 方向变更（先读）**：用户 10-24 明确「玩家数据不要 redis 存储，其他改用的地方还是要用」，见 [TiDB 决策 §9](global-data-layer-tidb-decision.md)。本稿里只服务于 Redis 父快照与资产证据的部分（父快照回退检测、`verified_identity` 实例身份核验、资产放弃的 G5 闸读 Redis 副本）随新存盘路径重写，在途落码开工前先向用户确认是否还做；owner_epoch 铸造等协调键的防回退不受影响。只定了方向，未设计、未落码。
- 日期：2026-10-22
- 状态：**2026-10-23 起落码中，未编译、未测试**。负责人 2026-10-22 授权「按最标准的方式做完」，§13 各项按推荐取；项目未上线、玩家数据可以完全清空，§6 的混版与回退兼容不再实现。编译、测试、压测按 AGENTS §10.1 交 Gemini。落码相对本稿的取舍见 §14。
- 来源：[数据一致性等级核对](data-consistency-guarantee-map-20261020.md) §2.2 的 6 条 low（player-save#1、identity-routing-redis-v#2、cross-service-assets-v#1、player-save#2 / identity-routing-redis-v#1、identity-routing-redis#1）。
- 关联：[存盘围栏](db-write-fencing-mysql.md) §9.1（B1）与 §14 第 7、15 条；[再入屏障与 owner_epoch](scene-owner-reentry-barrier.md)；[共享 Redis 按用途拆分](shared-redis-split-by-purpose.md)；`deploy/k8s/manifests/infra/redis-ha.yaml`；路由就绪标记的身份判据 `go/shared/placement/route_ready.go`。
- 取证方式：只读源码，未运行任何命令。行号以 2026-10-22 工作区为准。

## 0. 结论速览

**根因一句话**：zone 核心 Redis 同时是玩家存档的**加载真源**和 owner_epoch 的**唯一存放处**，但系统既没有给铸造设持久下限，也没有任何判据回答「这份 Redis 副本有没有回退过」。

**三处需要先更正的判断：**

1. **铸造地板堵不住「新 epoch 越过 SQL 新行」。** 不论地板取 SQL `fence_owner_epoch` 还是墙钟，新铸的 epoch 都大于 SQL 里的旧 epoch。新持有者本来就有权越过 SQL 行，错在它载入的是回退后的旧内容。这一条只能在**加载侧**堵（§4.1）。核对稿 §2.2「合并修复方向」第 1 条说它「能堵住新 epoch 越过 SQL 新行」，这个说法不成立；它只能堵住重铸同值。
2. **C++ 存盘 Lua 不能加 WAITAOF。** C++ 玩家存盘走 hiredis 单连接异步管线（`redis_client.h`）。appendfsync everysec 下，WAITAOF 要等下一次刷盘，按源码推断最长约 1 秒。这段时间整条连接都被阻塞，全节点的存盘吞吐会塌掉。WAITAOF 只适合加在有专用连接、频率低的 Go 侧铸造上（§4.3）。
3. **全仓用 WAITAOF 的不止路由发布。** go/db 的重试、死信入队（`durable_enqueue.go`，`go/db/internal/config/config.go:318-342`）也用了。核对稿 §0 那句「全仓只有路由发布用了 WAITAOF」应改为「玩家存档链路上只有 go/db 的重试入队用了」。2026-11 的现状：这两处都已随映射直读 TiDB、存档迁 TiDB 删除，全仓只剩 scene_manager 的铸造通道（§4.3.3）发 WAITAOF。

**方案：五件**

| 件 | 做什么 | 堵哪几条 | 改哪里 |
|---|---|---|---|
| G1 | 登录加载带 **Redis 实例身份戳**。身份变了，先去冷路径和 SQL 行围栏交叉校验；SQL 严格更新时**自动采纳 SQL** | player-save#1（两种结局）、identity-routing-redis-v#2、cross-service-assets-v#1 | go/login、go/shared/savebarrier |
| G2 | **ACK > pending** 当作回退证据：go/db 发布 ACK 时计数、告警，login 遇到就走 G1 的采纳路径 | 第 4 问；player-save#1 主结局的检测 | go/db、go/login |
| G3a | 落实已定的**墙钟地板**（§14 第 7 条）：新 epoch = `max(当前 + 1, 调用方毫秒)` | identity-routing-redis#1（重铸同值） | go/scene_manager |
| G3b | 铸造后先等 **WAITAOF** 确认，再发路由事件；回滚一律走两段回执（§4.3.4） | player-save#2 / identity-routing-redis-v#1（铸造丢失，持有者拿着 Redis 不认识的代次） | go/scene_manager、C++ 源端取证、部署 |
| G4 | C++ 存盘被拒时细分出「计数器比缓存小」，**只检测、不修复** | 让上一条残余时可观测 | C++ |
| G5 | 资产**自动放弃**判「确定未见」之前，要求 Redis 副本已经过当前实例身份核验 | cross-service-assets-v#1 的同族（放弃会造成复制或丢失） | go/shared/assetop |

**建议分批**（§11）：
- P1 = G1 + G2 + G5，纯 Go，不改协议。
- P2 = G3a + G4 检测码，没有性能代价。
- P3 = G3b，有延迟代价，必须先拿到压测证据（AGENTS §6）。

P1 + P2 做完之后，回退**不再造成覆盖或永久拒登**，残余只剩「铸造丢失时丢 ≤300s 进度」。P3 把这条残余也消掉。

**Java 版不同构**（§12）：归属 epoch 和存档加载真源都在 MySQL，Redis 只存位置投影。

## 1. 范围与前提

### 1.1 回退从哪来

| 来源 | 丢多少 | 实例身份会不会变 |
|---|---|---|
| 进程崩溃 / OOM / 节点失联，AOF everysec | 约 1s（最坏约 2s） | 会（run_id 每次启动都换） |
| 哨兵切主（异步复制） | 通常毫秒级。`min-replicas-max-lag 10` 允许从库落后 ≤10s 时仍接受写入，理论上限是 10s | 会（被提升的从库换 master_replid） |
| 从旧备份恢复 | 任意长 | 会 |
| 正常 SHUTDOWN 重启 | 0（关闭时会 fsync AOF） | **会**：G1 会保守地多做一次冷读，见 §4.1.6 |
| `FLUSHALL` / 手工删键 | 整键消失 | **不会**：键没了会走现有缺键路径，见 §4.1.4 V6/V7 |
| `DEBUG RELOAD` 原地换数据 | 任意 | 不会。两份清单都已用 `--enable-debug-command no` 堵住（`redis-ha.yaml:282`、`redis.yaml:137-139`），沿用路由就绪标记的同一前提 |

「zone Redis」指核心 `redis` StatefulSet：dev 是单实例，其他档位是 1 主 2 从加哨兵（`redis-ha.yaml:1-5`）。玩家父键、owner、屏障、location、handoff 都在这一个实例上。这是 `redis_client.h:66` 与 `parent_commit_barrier.go` 头注释写明的部署前提。另一份 Redis 水平扩展需求交接（原 `docs/handoff/redis-horizontal-scaling-requirements-20261022.md`，已清理，见 `ccf2840b2`）正在评估分片；本稿**不新增**跨键原子约束（§4.1.5）。

### 1.2 不在范围

- MySQL/TiDB 回档（PITR）：见 §9.2 的 runbook。G1 遇到「SQL 比 Redis 旧」时 fail-closed（V5），不处置。
- Kafka 丢消息、补投耗尽：见 L-04。
- node_id 复用和 etcd 单边分区下的双写者：核对稿 §2.3。
- 帮会通道、收件箱、本地战斗结算把「写进 Redis」当作落盘证据（已登记的 low）。G1 会收窄这条（§3 最后一段），但不根治。

### 1.3 上线状态

负责人 2026-10-18 确认项目**尚未上线**。没有存量数据要迁移；混版只需要保证滚动发布期间不出错（§6）。

## 2. 现状机制（取证）

| 环节 | 现状 | 位置 |
|---|---|---|
| 铸造 | 等值 CAS 之后普通 `INCR`，没有下限。重放识别依赖「恰好 +1」 | `go/scene_manager/internal/logic/owner_epoch.go:133-155`（INCR 在 :150） |
| login 快路径 | `inspect()` 只比对 Redis 内部的 pending 和两张表的 ACK（要求相等）。父键在就返回，不读 SQL | `go/login/internal/logic/pkg/dataloader/parent_commit_barrier.go` 的 `inspect`；`ensure_player_all_data_async.go:84-87` |
| login 冷路径 | 父键缺失时读两张 SQL 行，要求行内围栏 == pending。pending 为空、SQL 有历史时报「需要停写恢复」 | `parent_commit_barrier.go` 的 `validateSQLSub` |
| go/db 行围栏 | `epoch > 库内` 走 default 分支整行写，只拦「比库里旧」的版本 | `go/db/internal/kafka/player_row_fence.go:166-189` |
| ACK 发布 | `writeBarrier = not old or version_gt(新, 旧ACK)`，不和 pending 比 | `go/db/internal/kafka/player_cache_publish.go:41-47` |
| 补投 | 两表 ACK 都等于 pending 才清意图并 ZREM；意图缺失返回 -1，按 RecheckAfter 复查 | `go/db/internal/saveoutbox/scripts.go` 的 `claimScript` |
| C++ 存盘 CAS | `owner ~= ARGV[2]` 一律返回 0，不区分大小 | `cpp/libs/engine/infra/storage/redis_client/redis_client.h:182` |
| C++ 被拒处置 | 被拒值等于实体当前缓存时，按废黜处理：`DestroyDeposedPlayer`，不存盘 | `cpp/libs/services/scene/player/system/player_lifecycle.cpp:4644-4708` |
| go/db 计数器倒退探测 | 只判「计数器 < 已落库 epoch」 | `player_row_fence.go:215-243` |
| 资产自动放弃 | 条件 5「确定未见」读 Redis 父键 blob；开关打开时再加 Redis 里的 SQL 证据键。两份都是 Redis 副本 | `go/shared/assetop/abandon.go:352`（`judgePlayerBlob`）、`:388`（`judgeWithSQLCommit`） |
| 身份判据先例 | 同一段 Lua 里取 `INFO server` 的 run_id 和 `INFO replication` 的 role / master_replid，与标记里记下的身份比较 | `go/shared/placement/route_ready.go:186-200` |

## 3. 逐条时序与归属

记号：版本 `V = (E, s)`，按 41 字节定长串比较（`savebarrier.Version`）。

| 编号 | 时序要点 | 现状结局 | 谁来堵 | 堵住后的结局 |
|---|---|---|---|---|
| player-save#1 主结局 | 存盘 V_new 写进 Redis，DBTask 发出 → Redis 丢尾，pending 回到 V_old → go/db 落 SQL，把 ACK 推到 V_new | ACK > pending，login 永久报 `not committed`。意图早已清掉，补投与告警都不触发 | G2 检测，G1 采纳 | go/db 计数告警；下次登录采纳 SQL 的 V_new，正常进场 |
| player-save#1 次结局 | 同上，但 ACK 也一起丢了 → 快路径载入 V_old → 铸出 E+1 → 第一次存盘越过 SQL 里的 V_new | 静默回档 | G1 | 身份变了，走交叉校验；SQL 两行都是 V_new，严格新于 pending → 采纳 |
| identity-routing-redis-v#2 | 丢尾窗口里退出的玩家：实体已销毁，ACK 领先 pending；意图若还在，补投重放 V_old，被判 writeOlder 后转终态 | 永久锁登录，要人工跑 `save_barrier_restore` | G1 + G2 | 同上，登录时自动采纳 |
| cross-service-assets-v#1 | 邮件、交易、商城以 SQL 证据终结；次结局的覆盖把玩家侧退回 V_old | 外部已终结、玩家侧回退（丢失或复制） | G1；G5 堵放弃路径 | 不再覆盖。放弃路径对未核验副本 fail-closed |
| player-save#2 / identity-routing-redis-v#1 | 丢的是铸造：B 缓存 E+1，Redis 回到 E。存盘改落 TiDB 之后（Redis 存档路径的 owner CAS 与 G4 已随之删除），B 照常存盘，但它的跨节点交接写不出标记（C++ `kPublishMarkDirectLua` 要求 owner_epoch 等于缓存值）；从 Redis 推进的下一次铸造会造出另一个持有者，B 在新持有者认领之后的第一笔存盘被写权行拒为 `STALE_OWNER` | B 交接一直失败；顶号后丢上次存盘以来的进度 | G3b 消除（含 §4.3.4 两段回执） | 铸造先落盘再发路由事件；回滚写下的值也要确认落盘才许源端采纳、才许下发，持有者不会拿到会丢的 epoch |
| identity-routing-redis#1 | 铸造丢失后，源 A 遗留的交接标记仍在 TTL 内；B 的第一跳被放行，重铸出同值 N+1 给 C，同 epoch 双持有者 | 可能旧盖新，零告警 | G3a | 重铸取墙钟，值必然不同。B 的存盘被判废黜，只丢不盖 |

**三点补充推导：**

- **交接路径不需要 G1。** 源端冻结存盘、写标记、SM 铸造，这三步在 AOF 里有先后。铸造留下来，就说明它之前的存盘和标记也留下来了。铸造丢了，目标节点的存盘过不了 CAS，只丢不盖。所以交接路径的「载入旧内容」只会表现为铸造丢失（G3b）。登录路径不一样：载入和铸造之间隔着整段回退前的历史，必须 G1 来堵。
- **G3b 的确认覆盖它之前的所有写。** WAITAOF 确认的是一个全局偏移：AOF 和复制流都是单一有序日志，偏移 X 已刷盘，意味着 X 之前所有连接的写都已刷盘。所以铸造确认落盘时，源端的冻结存盘、G1 采纳写入的父键也一起落盘了。
- **把「写进 Redis」当作落盘证据的通道（已登记 low）。** 只要那次存盘的 DBTask 已经发出、最终落进 SQL，G1 采纳 SQL 后玩家侧就能追回。只有「Redis 丢尾，同时 DBTask 发送也失败」才会真正丢。

## 4. 设计

### 4.1 G1：加载侧身份戳 + 交叉校验 + 自动采纳

#### 4.1.1 身份与戳

- **实例身份** = `INFO server` 的 `run_id` + `INFO replication` 的 `master_replid`，且 `role` 必须是 `master`。口径与 `placement.ParseRedisInstanceIdentity` 相同。
  - 两段 INFO 在 Lua 里用 `string.match` 取字段（同 `RouteReadyReadScript`）。抽成共用片段放进 go/shared，**不复制第二份**。
  - 未核实：Redis 7.2 / 8.x 是否允许脚本调 INFO。`route_ready.go:184` 记了同一个未核实项。若不允许，退回「脚本前后各读一次 INFO、两次相同才认」的做法，即路由对账的 `identity_stable` 口径。
- **戳**：在 `player:{id}:save_barrier` hash 里新增字段 `verified_identity`，值为 `<run_id>:<master_replid>`（81 字节）。
- **只有两个写入方**：
  - login 的核验发布脚本；
  - `save_barrier_restore`（人工恢复完成时）。
- **C++ 存盘、go/db ACK 发布、补投脚本都不写戳。**
  - go/db 若写戳，会把一份回退过、尚未核验的副本误盖成可信。主结局里 go/db 正是在回退后的副本上推 ACK。
  - C++ 写戳要改热路径 Lua，还要每次存盘调 INFO；收益只是「身份变化后少做一次冷读」。不值得（§10）。
- 其他读者都按字段名 HGET / HMGET，不受新字段影响：
  - C++ 严格屏障 Lua；
  - `claimScript`；
  - 合服核对 `tools/merge_zone/save_barrier_verify.go`（:18 写明只按 pending 和两表 ACK 判，不按字段集合判）；
  - 恢复工具。

**为什么「戳 == 当前身份」就能信快路径**：Redis 只会在崩溃、切主、恢复时丢已确认的写，而这些事件都会换身份。戳是在身份 X 下核验后写的；之后只要身份一直是 X，就没有任何已确认的写丢失过。核验时 SQL ≤ Redis 成立，之后的每一步写入都还在，所以这个关系继续成立。

- 戳本身也可能随回退丢掉或回到旧值，但那时身份已经变了，比较必然不等，走核验路径。
- 身份值是随机 40 位十六进制，不同实例之间不会撞。
- 把 hash 拷到别的实例（未来拆分、合服）时，戳会对不上，同样走核验。这正是我们要的行为。

#### 4.1.2 快路径条件

现有 `beginParentLoad` 的全部校验都通过，**并且**戳 == 本次 Lua 读到的身份，**并且** role == master，才走快路径。三条缺任何一条都转核验路径（§4.1.3）。

`beginParentLoadScript` 多返回三个值：本实例身份、role、戳原文。

#### 4.1.3 核验路径

1. 发两张 SQL 行的读任务。复用冷路径机制，**不采信子表缓存**（`validateSQLSub` 的现有口径）。
2. ~~同时取资产 SQL 证据的版本作为第三个证人~~（落码时取消，见 §14：证据与 player_database 的 ACK 在 go/db 同一段 Lua、同一版本原子写入，不提供额外信息）。
3. 按 §4.1.4 判定。
4. 判为一致或采纳时，执行**核验发布脚本**（新）：
   - 原子复核：owner、pending、两表 ACK 的原文与第 1 步读到的一致；INFO 身份仍是本次读到的身份；role 是 master。
   - 任何一项变了，返回冲突，按可重试失败处理（与现有 `publishParentLoadScript` 的复核同一模式）。
5. 采纳成功后，本次登录按快路径继续：父键已经是 SQL 的内容。

判定逻辑写成**纯函数**，放进 `go/shared/savebarrier`：输入 pending、两表 ACK、两张 SQL 行围栏、证据版本，输出判定。login 调用它；合服核对和恢复工具以后可以复用。业务知识只留一份（DRY）。

#### 4.1.4 判定表

记 `P` = pending，`A1` / `A2` = 两表 ACK，`S1` / `S2` = 两张 SQL 行的行内围栏 `(fence_owner_epoch, fence_save_seq)`，`C` = 证据版本（缺省按最小值）。

| 判定 | 条件 | 动作 | 返回 |
|---|---|---|---|
| V1 一致 | `S1 == S2 == P == A1 == A2`，且 `C ≤ P` | 只写戳，不动父键 | 成功，载入 Redis 父键 |
| V2 Redis 落后（回退证据） | `S1 == S2 == Vs`，`Vs > P`（P 缺失也算），`Vs ≥ A1、A2`，且 `C ≤ Vs` | **采纳**（§4.1.5） | 成功，载入采纳后的父键 |
| V3 在途 | `P > min(S1, S2)`，且 `A1、A2 ≤ P` | 不写戳 | 现有「not committed」可重试失败，补投会追平 |
| V4 两行不一致 | `S1 ≠ S2`，且 `max(S1, S2) > P` | 不写 | 新的可重试失败 `barrier_reconciling`：另一张表的任务多半还在 Kafka 积压或重试队列里 |
| V5 SQL 落后于证据 | `max(A1, A2, C) > max(S1, S2)`，或 Redis 有历史而 SQL 行缺失 | 不写，critical | fail-closed：SQL 侧回档或损坏，走 §9.2 |
| V6 无历史 | P 空、owner 为 0、父键是建角种子，两张 SQL 行为空 | 只写戳 | 成功 |
| V6′ 首存候选形状（r2-login#1，2026-10-23 安全裁决） | P 空、owner 已铸、父键是建角种子或缺失，两张 SQL 行为空或缺失 | 拒绝 historyGap，不补空父键、不写身份戳、不降低 owner | 空 SQL 不能证明从未存盘。新的建角链必须先完成真实初始 SQL 提交，按下述初始持久基底与既有 Reconcile 恢复；历史缺行不能借新号旁路放行 |
| V7 P 空，SQL 有历史 | P 空，`S1 == S2` 非零 | 按 V2 采纳 | 成功。今天这种情形报「需要停写恢复」；它正是回退越过首次存盘、或整键丢失的样子 |

V2 / V7 自动采纳的依据：
- 采纳的内容来自**已提交**的 SQL 两行，且两行同版本，严格新于 Redis 记录的一切版本。
- 这就是 §9.1 第 a 步「定真源」在这种无歧义情形下的机械化。

有歧义的情形（V4、V5）一律不自动处理。

> **2026-10-22 修复（r2-mz#1 评审跟进，未编译、未测试，待 Gemini 验证）**：合服工具 `tools/merge_zone` 的 `-verify-merged` 有一行 `verify:save_barrier`，在合服 Step 5 按本表预判每名玩家开服后的第一次冷加载（独立 go.mod，镜像 `savebarrier.Reconcile` 而不引用它）。两份判定共用样例表 `go/shared/savebarrier/testdata/merge_copy_cold_load_cases.json`，login 一侧由 `merge_copy_cold_load_test.go` 走真实冷加载入口对表。**改本表或 `Reconcile` 时同步改样例表**，否则 merge_zone 或 login 的单测会变红。细节见 [db-write-fencing-mysql.md](db-write-fencing-mysql.md)「2026-10-22 修复（r2-mz#1 评审跟进）」。

#### 4.1.5 采纳脚本

KEYS 与 `parentBarrierKeys` 相同：父键、owner、屏障，**不新增**跨键原子范围。在复核通过之后：

1. `SET` 父键 = SQL 两行组装出的 PlayerAllData，`LastSaveSeq = Vs.s`，TTL 同现有发布。
   - 发布前先跑一遍 C4（`checkParentSchemaRegression`），按现有 warn / enforce 模式处理。
2. `HSET pending = A1 = A2 = Vs`，`verified_identity = 本次身份`。
   - `schema_gen` 只升不降。
   - `schema_writer` 不动：旧令牌永远不等于新实体，C3 会照常比较。
3. `HDEL` outbox 意图字段。判 V2 时 `outbox_version` 只可能 ≤ P < Vs；如果脚本发现 `outbox_version > Vs`，说明判定前提已被推翻，返回冲突。
   - 索引 ZSET 成员不动：下一次 `claimScript` 见到 complete，会自己 HDEL + ZREM。
4. owner 只升不降：`owner < Vs.E` 时 `SET owner = Vs.E`。这是 `beginParentLoad` 要求的「owner ≥ pending 的代次」。
   - **只抬到 Vs.E，不加余量**。仍持有更高缓存值的节点（铸造丢失的那种）状态不变，不会被这次采纳额外废黜。
   - 下一次铸造由 G3a 取墙钟，自然越过一切在途 epoch（§9.1 的 K 不再需要）。
5. 脚本之外尽力而为：DEL 两个子表缓存 `{MsgType}:{id}`。它们不是权威，失败只计数。放在脚本外，是为了不扩大原子键集合。

#### 4.1.6 代价与残余

**代价：**
- 每次 Redis 身份变化之后，每名玩家的下一次登录多一次冷读（两个 Kafka 读任务）。规模等于父键 TTL 过期后本来就要走的冷读，但会**集中**在切主或重启之后。必须压测（§8.3 R-a）。
- 快路径每次多两次 INFO 调用：输出几 KB，在 `cache_check` 阶段。压测时看这一阶段有没有变化。
- 正常 SHUTDOWN 也会换 run_id，也会触发一轮冷读。这是保守代价，换来的是不需要区分「干净重启」和「崩溃」。后者在 Redis 外部无法可靠判断。

**残余：**
- **R-G1-1**：采纳之后，Kafka 积压里如果还有一笔比 Vs 更新的任务 Vk，它晚到时会照常写进 SQL（Vk > Vs），并把 ACK 推高于 P。这笔 ACK 只会触发 G2 告警，不会让刚核验过的戳失效（戳 == 当前身份时快路径不看 SQL 版本）。
  - 新持有者如果在此之前已经进场，它的存盘按 `(E_new, s)` 覆盖 Vk 的增量。
  - 这和冷登录今天就有的残余同源（§6.2 残余窗口 3），由 §14 第 15 条已定、**尚未落码**的「go/db 待落写标记 + 读任务快速失败」关闭。
  - 触发条件：回退恰好丢了 `P = Vk`，同时 Vk 的任务还在积压里，且玩家在积压消化之前重新登录。
  - 上线前门禁：第 15 条落码，或负责人接受这条残余。
- **R-G1-2**：身份读不到（INFO 被禁止或格式异常）时一律走核验路径。核验路径本身失败就 fail-closed，登录失败、可重试，不会退回旧的快路径。

### 4.2 G2：ACK > pending

**不变量 I-ACK**：同一屏障 hash 里，每张表的 ACK ≤ pending。

go/db 只在 SQL 提交了版本 V 之后才发布 `ACK = V`，而 V 来自 C++ 屏障 Lua 先写下的 `P = V`，P 又只增不减（`redis_client.h:183-184` 拒绝倒退）。所以 `ACK > P` 只可能来自 Redis 回退、手工改写，或合服把屏障拷错。

- **go/db 发布脚本**（`player_cache_publish.go`）：
  - 在 `writeBarrier` 判定之后加一条：pending 存在且新版本 > pending，或 pending 不存在，仍然写 ACK。它是真实的 SQL 事实，也是 G1 需要的证据。
  - 同时在回复里带回 `ack_ahead` 标志，计 `db_save_barrier_ack_ahead_total`（不带 player_id），日志 `SAVE-BARRIER-ACK-AHEAD playerID=… ack=… pending=…`。
  - 回复形状变化随同一个二进制一起发布（脚本按 SHA 加载），项目未上线，不另做兼容。
- **login `inspect`**：
  - `ACK > P` 从「not committed」里拆出来，新报错 `parent SQL barrier ahead of pending`；
  - 「P 缺失但 ACK 存在」（现报 `parent pending barrier missing`）同样处理；
  - 两者都**无视戳、直接转核验路径**。它们本身就是回退证据。
- **离线不再登录的玩家**不需要后台修复：除资产放弃（G5 拦住）外，没有人读他们的父键；人工路径 `save_barrier_restore` 保留。
  - 后台全量对账扫描列为后续项，只在 G5 的跳过计数持续增长时再做（YAGNI）。

### 4.3 G3：铸造持久化

#### 4.3.1 G3a：墙钟地板（落实 §14 第 7 条）

> **2026-10-30 落码定形（未编译、未测试，待 Gemini 验证）**：目标值在 **Go 里一次算好**，不在 Lua 里算。location 字节在 EVAL 之前就要带上新 epoch，两处必须同值；铸造通道重发时带的是同一份 ARGV，重放识别才比得上。
> - `mintTargetEpoch(observed, nowMs)` = max(observed + 1, nowMs)，nowMs 只经 `svc.OwnerEpochMinter.NowMs()` 取（生产 `WallClockMs`，单测注入），每次落点只取一次。目标值超过 2^53 − 2（`maxMintedOwnerEpoch`，回滚再 +1 仍在 Lua double 精确范围内）时 fail-closed，一个字节都不写、回 3。
> - 目标值作为 `ARGV[9]` 必传。Lua 只校验并 SET：`ARGV[1]` 规范十进制、`ARGV[9]` 无前导零、严格大于 `ARGV[1]`、不超过上限，否则 `error_reply`。比较一律按十进制串逐字节比，不用 Lua double，也不用 Lua 的串 `<`（Lua 5.1 走 strcoll，Redis 按环境设了 LC_COLLATE）。
> - 重放识别改成 `cur == ARGV[9]`。回滚仍是 `INCR`。`clock_behind` 只对真的写进 Redis 的铸造计。
> - 同批放宽三处「回滚后恰好 +2」：C++ `ClassifyOwnership`、`ResumeTravelAfterRevocation`、`kResumeFenceLua`（及其 Go 金样副本），改为「≥ 标记 epoch + 2」并防溢出。安全性推导见 `player_lifecycle.h` `ClassifyOwnership` 注释第 3 条。
>
> **2026-12-09 补「前提不成立时」（未编译、未测试）**：下面「保证」一条要求 SM 副本间的时钟偏差小于两次铸造的间隔。偏差更大（或时钟反向跳变）时，回退之后铸出的值可能不大于已被认领进 TiDB 写权行的代次 Er，新持有者的认领被拒（`STALE_OWNER`；同值时 `NOT_HOLDER`）。原先要等墙钟追上 Er 才能进场。现在按 Lamport / HLC 的接收规则收口：
> - scene 认领被拒时，把写权行的代次只升不降地写进 `player:{id}:owner_epoch_store_observed`（C++ `player_ownership::kRecordStoreObservedOwnerEpochLua`）；
> - 铸造多读这把键，`mintTargetEpoch(observed, storeObserved, nowMs)` = max(observed + 1, storeObserved + 1, nowMs)。被挡住的玩家重登一次就恢复。
> - 这把键只管活性，不参与围栏：写权的围栏仍是 TiDB 写权行。铸造 Lua 不改，单调与不重铸仍由它保证。
> - 计数 `scene_manager_owner_epoch_mint_store_ahead_total`，告警 `SceneManagerOwnerEpochMintStoreAhead`。
> 分析与不采纳的方案见[存盘直接提交](player-save-direct-commit.md) §9 第 8 条第三款。时钟偏差监控和 `SceneManagerOwnerEpochMintClockBehind` 照旧。
>
> 下面是设计时的原稿，与上面不一致处以上面为准。

- `luaMintEpochAndSetLocation` 加 `ARGV` 地板毫秒，由 SM 传入 `time.Now().UnixMilli()`。`minted = max(cur + 1, floor)` 写成十进制串比较，**不经 Lua double**。
- **重放识别**：把「`cur == ARGV[1] + 1`」改成「`cur == expected`」，其中 `expected = max(ARGV[1] + 1, floor)`，在 Lua 里用同一组 ARGV 算出。重发的 EVAL 参数完全相同，算出的值也相同，所以幂等识别不变。
  - 本请求的落点已被 bump 回滚后（`cur == expected + 1`），原样重发仍回 0。这条性质不变。
- 回滚 bump 仍是 `INCR`，「after == ARGV[3] + 1」的交叉校验不变。
- 取值范围：当前毫秒约 1.8e12，远低于 2^53。`decodeMintReply` 负值区间不变（新值 ≥ 2）。
- C++ `PlayerOwnerEpochComp.epoch` 是 `uint64_t`（`player_ownership_comp.h:103`）；`DBTask.owner_epoch` 是 uint64（`db_task.proto:26`）；屏障版本是 20 位定长，都放得下。
- 落码前要 grep 一遍对 epoch 数值大小的隐含假设：格式化宽度、uint32 截断、`epoch==0` 特判。
- **保证**：回退之后的第一次铸造大于回退前的一切铸造，前提是 SM 各副本之间的时钟偏差小于「回退前最后一次铸造」到「回退后第一次铸造」的间隔。切主恢复至少要秒级，实际总能满足。
  - 时钟反向跳变超过这段间隔时，`max` 退化为 `cur + 1`，不比今天差。
  - SM 主机纳入 §14 第 13 条已定的「主机间时钟偏差监控」。
- **不保证**：铸造丢失后现任持有者被废黜（G3b）；载入旧内容（G1）。
- `go/shared/ownerepoch/ownerepoch.go` 包注释和本节关联文档里「只经 INCR 前进」的表述，落码时同步改为「只升不降：铸造取 max(当前+1, 墙钟)，回滚 INCR」。

#### 4.3.2 G3b：铸造后 WAITAOF

- SM 新建一个**专用** go-redis 客户端（`go/scene_manager/internal/svc/owner_epoch_mint.go`）。当初参照的两份 WAITAOF 实现（data_service 路由发布、go/db 重试入队）已随映射直读 TiDB、存档迁 TiDB 删除，全仓现在只有这一处发 WAITAOF。
  - 同一条连接、同一个 pipeline 里：铸造 `EVAL` 之后紧跟 `WAITAOF numlocal numreplicas timeout`。
  - 副本数按拓扑渲染：单实例 `1 0`，HA `1 1`，由 `k8s_deploy.ps1` 的 `Get-OwnerEpochMintWaitAOFNumReplicas` 写进 scene_manager 的 ConfigMap；建了玩家域 Redis Cluster 时固定取 1。
- **顺序**：铸造 → 确认落盘 → 推路由 / 重定向。
- **确认不足或超时**：按「推送失败」处理。走现有单调回滚（bump），给客户端回可重试错误。
  - 理由：这个 epoch 在 Redis 内存里已经可见，但还没落盘，不能交给目标节点去缓存。
  - 回滚本身也没有确认落盘。如果回滚丢了而铸造留下，终态等于今天的「推送失败 + 回滚失败」，沿用现有处置。AOF 是单一有序日志，回滚留下则铸造必然留下，不存在「回滚在、铸造不在」的组合。
- **覆盖哪些调用**：`luaMintEpochAndSetLocation` 的全部调用点（首次落点、跨节点交接、跨 zone、等待落点的第二条腿）。不铸造的 `luaSetLocationIfEpoch` 和回滚不加。
- **加了之后还会丢吗**：
  - 单实例 `numlocal=1`：扛得住进程崩溃，扛不住磁盘损坏。
  - HA `numreplicas=1`：扛得住主节点 Pod 丢失。哨兵在可达的从库里选复制偏移最大的提升；确认过的那个从库若也同时丢了，三个哨兵和 Redis 同 Pod，只剩一个，凑不够 2/3 多数，**不会自动切主**（不可用，但不回退）。
  - 残余：`redis-start.sh` 在「没有哨兵能指认主」时按约定让 redis-0 当主（`redis-ha.yaml:233`），这可能把落后的节点拉起来当主。此时身份已变，G1 兜加载、G3a 兜重铸、G4 让持有者被拒可观测。
- **代价**（未实测，不得据此宣称结论）：everysec 下 WAITAOF 要等下一次后台刷盘，按源码阅读推断平均约 0.5s、最坏约 1s；HA 还要加从库刷盘。超时的代码缺省是 1500ms，`scene_manager_service.yaml` 与 K8s 渲染取 2000（理由见 §4.3.3「时间预算」）。
  - 只在持有者变化时付出：首次登录、跨节点交接、跨 zone。同节点换图、同落点重连不铸造，不受影响。
  - 池大小与时间预算 2026-11-12 已按推算定案（§4.3.3「时间预算」「吞吐与连接」），§8.3 R-b 压测只用来核对推算。
- **配置**：`OwnerEpochMint.WaitAOFNumLocal` / `WaitAOFNumReplicas` / `WaitAOFTimeoutMs`（`go/scene_manager/internal/config/config.go` 的 `OwnerEpochMintConfig`）：两项都写 0 等于不发 WAITAOF，启动时打一行 ERROR；开启时启动先探一次，失败拒启。探针在每个主节点的同一条连接上先写一个探针键（`scene_manager:owner_epoch_mint_probe:{n}`，Cluster 下挑落在该节点 slot 上的 tag，TTL 60s），再发 WAITAOF，等待取 max(配置值, 5s)。2026-11-10 起这样做：新连接没写过东西时偏移为 0，副本记的刷盘偏移初值也是 0，没开 AOF 的副本从不上报，0 ≥ 0 照样计数，不先写的探针查不出「副本没开 AOF」（Claude 审核第 3 条，第二轮审核会话同意）。
- **连接总账**：在 `k8s_deploy.ps1` 的池表里给 scene_manager 加 Fixed 连接，写法同 db 行的 `Fixed 2`。

#### 4.3.3 G3b 落码定稿（2026-10-24，未编译、未测试，待 Gemini 验证）

本节补齐 §4.3.2 落码时定下的细节，同时答复[玩家态 Redis 集群化](redis-player-store-cluster.md) §7 与 §16 第 1 条「铸造后同一节点连接上发 WAITAOF」。G3a 墙钟地板**不在本次**，见本节末。

**落码前的现状**：10-23 的快照提交 `9d2784fbf` 已带上 svc 层（`go/scene_manager/internal/svc/owner_epoch_mint.go`：专用 go-redis 客户端、EVAL 与 WAITAOF 同一 pipeline、启动探针）、配置 `OwnerEpochMint`、指标与告警（`deploy/k8s/owner-epoch-alerts.yaml`），但 logic 没接线：铸造仍走 go-zero 的 `svcCtx.Redis.Eval`，WAITAOF 一次都没发；K8s ConfigMap 不渲染 `OwnerEpochMint`，Redis 连接总账 scene-manager 行 `Fixed = 0`；`owner_epoch.go` 头注释写着 G3a 已生效，与代码不符。本次补齐，改动见 PROGRESS 同日条目。

**同一节点、同一连接**

- 铸造 EVAL 与 `WAITAOF <numlocal> <numreplicas> <timeout>` 放在专用客户端的同一个 pipeline 里（go-redis 一条 pipeline 只占一条连接）。WAITAOF 等的是本连接的 `woff`：Redis `call()` 只在命令产生传播时把它更新为当时的 `master_repl_offset`（`third_party/redis/src/server.c` call 末尾）。换一条连接，或本连接没写过东西，WAITAOF 会立即回满份数，确认不到这次铸造。
- 不用 go-zero 客户端的理由见 `owner_epoch_mint.go` 头注释：按地址共享一个底层客户端、不暴露 Pipelined；WAITAOF 平均占住连接约 0.5s，会饿死共享池；熔断器把确定性的脚本错误也计成失败。
- `MaxRetries=-1`：go-redis 在 WAITAOF 读失败时会把整条 pipeline 连同已生效的 EVAL 重发一遍。重发只由 `EvalAndConfirm` 在**EVAL 结果未知**（传输错误）时做，最多 3 次，10–50ms 抖动退避。EVAL 有回复之后不再重发，WAITAOF 的结论如实上报。
- **连连接都没拿到**（2026-11-10 第二轮审核修正）：池等待超时、拨号失败、新连接握手失败时，go-redis 9.17 不给 pipeline 里的命令设错误或值，错误只从 `Pipelined` 返回。以前通道把它当成「EVAL 回了 nil」，铸造报「CAS 返回值非法」。现在 `sendPipeline` 认出这种情形；此前没有结果未知的发送时回 `ErrOwnerEpochMintNotSent`（包装原因），并且不在通道内重试——池满时再排一次队只会把调用方的预算耗在等连接上。
- **重放识别分支写回原值**：重发走新连接。凭标记的铸造被脚本认出「本请求已生效」（返回 `-epoch`）时，若只读不写，新连接的 `woff` 是 0，WAITAOF 立即满足，首发那次铸造的落盘其实没确认。所以脚本在识别分支里 `SET owner_epoch <原值>`：该键没有 TTL，值不变，本连接的偏移越过首发的写，WAITAOF 的确认才覆盖它。CAS 不过（回 0 / -1）的分支不写，此时 WAITAOF 的结论也不使用。

**失败语义**（只针对铸造；不铸造的 CAS 与回滚 Lua 不发 WAITAOF）

| WAITAOF 结论 | Redis 状态 | 处置 | 应答 |
|---|---|---|---|
| `confirmed`：份数满足 | 已推进，已落盘 | 照常推路由 / 重定向 | 0 |
| `not_durable`：份数不足，含服务端等满超时 | 内存里已推进，落盘未知 | **不推**路由 / 重定向；用这次落点单调回滚（bump；同节点 epoch 0 的铸造走 keep）。凭标记的 bump 走两段回执（§4.3.4，推路由失败的回滚同样）：回滚先经共享连接池生效、写待确认回执，再在铸造通道上用确认脚本写回原值并等 WAITAOF，确认落盘才把回执改成正式回执，否则留在待确认形态、源端不采纳；人数随回滚结果退回 | 7 `ErrKafkaRoute`，回显同推路由失败 |
| `error`：WAITAOF 被拒、回复形状不对、回复读失败 | 同上 | 同上 | 7 |
| 没发送：剩余预算不足 1ms，或连连接都没拿到（池等待超时、拨号失败、握手失败；2026-11-10 起认得出，见下） | 一个字节都没写 | 不推路由，退回预占 | 3 `ErrUpdateLocation` |
| EVAL 结果未知：重发耗尽、之后的重发被拒 / 没发出去，或重发回 0 / -1（2026-11-12 起） | 首发可能已生效，也可能还没到 Redis | **不推**路由 / 重定向；同一段回滚脚本原子地二选一（§4.3.5）：首发生效了就按原字节回滚（同 `not_durable` 一行），值作废、一次都没下发；首发还没生效就把它作废，之后再到也写不进去；状态已被并发改写则什么都不改。之后再按当时的 location 退人数 | 7 |
| 关闭：两项份数都写 0 | — | 不确认，照常推路由，启动时打 ERROR | 0 |

- **复用 7，不新增码**：C++ 对 7 的处置沿用推路由失败那一套（源端原子取证；`SmRejectedBeforeAnyPlacementWrite` 不收 7）。取证读到正式回执照旧采纳（B5）；读到待确认回执走 2026-11-10 新增的 B5′，不采纳（§4.3.4）。3 同样不在「一定没写」名单里，「没发送」回 3 只会少踢、不会误踢。
- **没确认之后的回滚也要确认**：原稿认为回滚不必等 WAITAOF（AOF 与复制流是单一有序日志，回滚留下则铸造必然留下），把「确认不足之后又切主，铸造与回滚一起丢失，而源端已凭回执采纳」列为偶发残余。这条判断不成立：确认不足多半正是刷盘或副本落后，紧接着的切主正是落后副本被提升，两者正相关；源端采纳之后还会随强制存盘把写权行抬上去，成了 Redis 不认识的持有者（后果见 §3 表）。2026-11-10 起改为两段回执（§4.3.4）。推路由失败的回滚同样两段：铸造确认过，回滚写下的却是另一个值，它的落盘要单独确认。
- **结果未知也回滚**（2026-11-12）：以前不凭标记的铸造（首次落点、等待落点的第二条腿、同节点 epoch 0）遇到「首发结果未知、重发回 0」时回 19，重发耗尽回 3，都不回滚。首发其实生效了的话，Redis 里留下没确认落盘、指向从未载入玩家的目标的落点，之后的同落点重连会原样下发它。现在 svc 在此前有过结果未知的发送时，把之后的任何终止都标成 `ErrOwnerEpochMintResultUnknown`；logic 把重发回 0 / -1 也算作结果未知（凭标记时源端可能在两次发送之间删掉了标记，重放识别认不出）。`placePlayerLocation` 交回计划写下的落点，调用方回滚或作废，再按之后的 location 退人数（`enterscenelogic.go` 的 `rollbackUnknownMintResult`，跨 zone 第一条腿同法）。首发还没到 Redis 的情形由作废收住，见 §4.3.5。
- 同落点重连、同节点换图下发的是观察值，不铸造。这个值必须确认过落盘：已确认位点等于它才直接下发，否则当场确认（§4.3.5）；location 带待确认回执时先确认落盘并改写回执再下发（§4.3.4）。location 记 0 时：同节点换图一律再铸一次，同落点重连下发 location 记的 0（§4.3.4，同节点 epoch 0 一条）。可能未落盘就被下发的只剩 G3b 关闭期间铸出的值。

**时间预算**

- 铸造截止 = 请求截止 −（`KafkaWriteTimeoutSeconds` + 300ms），见 `owner_epoch.go` 的 `ownerEpochMintContext`。WAITAOF 实际等待 = min(`WaitAOFTimeoutMs`, 铸造截止前剩余 − 100ms)，先截断成整毫秒，不足 1ms 不发（WAITAOF 的 timeout 0 是无限阻塞）。这样铸造之后的同步推路由（writer 自己的 5s）与回滚 Lua 一定还在 zrpc `Timeout` 之内，失败应答回得到 C++ 源端，不会退化成 30s 看门狗。
- **zrpc `Timeout` 取成功路径上逐段串行的预算之和**（2026-11-12 定，原 8000）：角色目录强读 1500（`svc/role_directory.go` 的 `roleDirectoryLookupTimeout`）+ 归属查询 `HomeZoneLookupTimeoutMs` 1500 + `WaitAOFTimeoutMs` 2000 + `KafkaWriteTimeoutSeconds` 5000 + Redis 往返余量 1500 = **11500**。
  - 为什么改：原不等式 `Timeout ≥ 归属查询 + Kafka + 1500` 漏了角色目录强读与 WAITAOF 两段。成功路径最坏要 11500，`Timeout` 却只有 8000：前置两个 RPC 在各自上限之内、只是慢一点，铸造的 WAITAOF 就被截短（两者都用满时铸造预算 2700 − 3000 < 0，一条都不发、回 3），首登与换节点白白失败。这是可用性缺陷，不是性能偏好：各段都没超时，整体却失败。
  - 按新值：前置 RPC 在各自上限之内时，WAITAOF 总能等满 `WaitAOFTimeoutMs`，推路由总能用满 Kafka 写超时。契约测试 `Get-SceneManagerTimeoutBudgetViolations` 按新不等式核服务 yaml 与 ConfigMap，角色目录强读的数从 Go 源码读。
  - 上游同批放宽，守住「上游比下游宽 2000」：C++ `GrpcClient.CallDeadlineMs.SceneManagerNodeService` 13500，login `SceneManagerRpc.Timeout` 13500；C++ 疏散 / 排空改派的 settle 窗口从 deadline 派生为 18.5s，下限 `relocate_confirm::kSmSettleWindow` 由 15s 调到 19s（Go 跨语言测试 `TestRelocateSettleFloorCoversSceneManagerTimeout` 守）。源端 30s 应答看门狗、70s 冻结上限不变，仍远大于 13.5s。客户端的换图请求先应答、结果另推，等入场的预算 60s，不受影响。
  - 代价：只在下游慢时拉长最坏耗时（失败应答最晚 11.5s 回到源端，原 8s），正常路径不变。
- 专用客户端 `ReadTimeout = max(WaitAOFTimeoutMs, 启动探针的 WAITAOF 等待 5s) + 1s`，服务端超时先到。go-redis 读 pipeline 回复时只按客户端的 ReadTimeout 设读截止；只按铸造算的话，启动探针会先在客户端读超时，把「副本份数不足」报成连接问题（2026-11-11 第二轮审核修正）。运行期的铸造与确认都带请求截止，截止更早，放宽它不影响运行期；取连接的排队同样受铸造截止约束。
- **`WaitAOFTimeoutMs` 取 2000（配置上限），不取 go/db 的 1500**。`numreplicas=1` 时，要等副本自己按 everysec 刷盘，还要等副本上报：副本只在每秒一次的 `replicationCron` 里、或收到主节点 GETACK 时上报已刷盘偏移，而 GETACK 只在有 WAIT / WAITAOF 进来时发一次（`replication.c` `replicationRequestAckFromSlaves`、`replconfCommand` getack 分支）。低负载时，副本刷盘时刻 F 与上报相位 P 近似独立均匀分布于 [0, 1s)：等待 = P（P ≥ F）或 P + 1s（P < F），平均约 1s、最坏近 2s。1500 会让约 1/8 的铸造回 7 [I]。高负载时别的 WAITAOF 带来的 GETACK 会让上报提前。单实例只等本地刷盘（≤ 约 1s），上限调高对它没有影响。

**对进场延迟与吞吐的影响 [I，未实测]**

- 只在持有者变化时付出：首次登录、跨节点交接、跨 zone 第一条腿、等待落点的第二条腿、同节点 epoch 0。同节点换图、同落点重连不铸造，不受影响。
- 单实例：本地确认要等下一次后台 fsync，平均约 0.5s、最坏约 1s。高可用：平均约 1s、最坏近 2s（上一条）。`EnterSceneStageUpdateLoc` 子阶段的耗时含这段等待；`scene_manager_owner_epoch_mint_durable_seconds` 单独给出整条 pipeline 的往返。
  - **本机观测（2026-12-09～12-10，单实例、单人、4 次铸造，不是压测）**：铸造到组出第一条路由命令之间隔了 97 / 403 / 592 / 951ms，同期 72 次不铸造的进场都在 21～45ms，与上面的推断相符。样本太少，不替代 R-b 压测，也不据此对延迟下结论。等落盘期间不打日志，紧跟其后的第一行日志是推路由那一侧的，这段等待曾被误记成「启动后第一次 Kafka 命令慢」。数据与认法见[进场事故复盘 §7.6](../ops/incident-local-restart-enter-scene-reentry-barrier-2026-12-09.md)。2026-12-11 起确认落盘成功后记一行 INFO `[OwnerEpochMint] player=… epoch=… zone=… durable confirm round trip …ms (mint EVAL + WAITAOF)`（`changesceneutil.go` 的 `placePlayerLocationCtx`），进程退出后指标没了，也能从日志归因。
- **吞吐与连接（2026-11-12 定，不等压测）**：每条连接在 WAITAOF 期间被占住，并发铸造数 ≈ 铸造速率 × 占用时长（Little 定律），池按它定。
  - `ownerEpochMintPoolSize` = ⌈每个 SM 的铸造速率 × 占用上限 ÷ 最少主节点数⌉ = ⌈194/s × 2s ÷ 3⌉ = **130**（每节点，原 32）。194/s 是[容量模型](capacity-model-hok-scale.md)里每个 SM 实例 EnterScene 的上限，全部按铸造算（偏保守：同节点换图、同落点重连不铸造）；2s 是 `MaxOwnerEpochMintWaitAOFTimeoutMs`；3 是玩家域集群主节点数的下限（`-PlayerRedisMasters ≥ 3`），铸造的键按 slot 均摊。单测 `TestOwnerEpochMintPoolSizeFollowsLittlesLaw` 钉住算式，连接总账 scene-manager 行的 `PlayerFixed` 同步为 130。
  - 池是懒建的，平时连接数随负载走，130 是上限，也是总账按满额记的数。按规划档（4 个 zone，每 zone 2 个 SM 副本加滚动多出的 1 个）每节点多记约 1200 条，离 maxclients 40000 的 80% 水位还很远。
  - 只有一个主节点的拓扑（本机单实例、共享 Redis 高可用）下，单个 SM 的上限约为 130 ÷ 占用：单实例约 130 次/s，高可用约 65 次/s。超出时排队等连接，等待受铸造截止约束，等不到回 not_sent（一个字节都没写，回 3 可重试）。这两种拓扑只用于本机与小规模部署，生产建玩家域集群。
  - 容量靠水平扩展：加 SM 副本摊薄每个副本的速率，加主节点摊薄每个节点的连接，入口还有排队与限流（[登录排队](login-queue-2026-05.md)）把进场速率压在容量之内。
- **不上组提交**（2026-11-12 定，原稿把它列为升级路线）：组提交指一批铸造共用一条连接、一次 WAITAOF 覆盖整批。everysec 下 WAITAOF 本身不触发 fsync，各连接上并发的 WAITAOF 本来就在等同一次后台刷盘；有一个 WAITAOF 阻塞时发出的 GETACK 也让所有等待者一起受益。所以组提交省不下刷盘，也省不下副本上报，只省连接数。代价是凑批：一轮在等的时候到达的铸造要排到下一轮，最坏多等一个刷盘周期，高可用下 `numreplicas=1` 本来最坏就近 2s，再多等就超出 2000ms、回滚变多。连接数按上一条定、靠水平扩展解决，比引入凑批更简单，延迟也更好（owner_epoch 独立审核会话 2026-11-12 的分析）。
- R-b 压测（§8.3）不再是定池子的前提，只用来核对上面的推算：铸造耗时分布、`not_durable` 比例与连接峰值。拿到对比表之前，不对延迟下结论。
- **不改 `appendfsync always`（2026-12-11 定，不等压测；负责人要求「先按最标准的定」）**：这段等待不靠改刷盘策略去掉。理由都出自 vendored Redis 8.10.2 源码：
  - 生产拓扑（redis-ha、玩家域 Cluster）是 `numreplicas=1`，等的是副本上报，不是刷盘本身。副本只在三处上报已刷盘偏移：每秒一次的 `replicationCron`、收到主节点的 GETACK、全量同步完成（`replication.c` 三处 `replicationSendAck()`）。刷盘完成不触发上报：`server.c` `beforeSleep` 里已刷盘偏移变了只唤醒本机的 WAITAOF 客户端。GETACK 与铸造的写入同批到达副本，副本处理 GETACK 时还没走到 `beforeSleep` 的刷盘，答的是刷盘前的偏移。所以主从都开 `always`，低负载下高可用照样要等下一次每秒上报（最坏约 1s），省不掉；只有单实例（本机、dev）能省。
  - `always` 把 fsync 放进主线程：每轮事件循环对本实例的全部写刷一次盘（`aof.c` `flushAppendOnlyFile`），C++ 存盘 Lua、持有者租约续期这些高频写全部跟着磁盘延迟走；写盘或刷盘失败时 Redis 直接退出（`aof.c` 两处 `exit(1)`，`everysec` 下只是暂停接写），一次磁盘抖动就把整台实例打掉。影响面是整台实例，不只是铸造。
  - 这段等待只在持有者变化时付，有上限（`WaitAOFTimeoutMs`），连接池按 Little 定律定好（上面两条）。为了让 dev 单实例少等一秒，把本机配置改得和生产不同，也不值得。
  - 让这段等待退休的路线是可线性化的 SQL 归属权威（[linearizable-owner-authority.md](linearizable-owner-authority.md)，目前 shadow），不是改刷盘策略。结论：单实例保持 `everysec` + WAITAOF `1 0`，高可用与 Cluster 保持 `everysec` + `1 1`。§10 的同名一行按本条改。

**三种拓扑下的取值**

| 拓扑 | numlocal | numreplicas | 保证什么 | 代价 / 残余 |
|---|---|---|---|---|
| 单实例（本机 compose；K8s dev 的 `redis.yaml`） | 1 | 0 | 进程崩溃、OOM、重启之后铸造仍在 | 扛不住磁盘损坏；要求 `appendonly yes`（两处都开着），否则启动探针拒启 |
| redis-ha（1 主 2 从 + 哨兵，`redis-ha.yaml`） | 1 | 1 | 主 Pod 丢失：哨兵在可达的副本里选复制偏移最大的提升，确认过的那个副本只要可达就必然当选 | 一个副本宕机仍可铸造（2 选 1）；两个副本都不可达时铸造全部回 7（不可用，但不回退；交接路径上的「不回退」靠 §4.3.4 两段回执，源端不采纳没确认的回滚值）；`redis-start.sh` 兜底拉 redis-0 当主的残余见 §4.3.2 |
| 未来玩家域 Redis Cluster（[集群化设计](redis-player-store-cluster.md) §7：缺省每主 1 副本，可选 2 副本） | 1 | 1 | 每主 1 副本时它是唯一的提升候选，确认过就必然留在新主上 | 该主的副本宕机或全量同步期间，这 1/M 玩家的首登、换节点全部回 7，直到副本追上（分钟级），在线玩家不受影响。每主 2 副本时 `1 1` 只是「大概率」：集群选举按复制偏移排名错开发起时间，不是硬保证。要硬保证得用 `1 2`，代价是任一副本宕机就拒绝铸造。缺省取 `1 1`，与 §7 的 2 副本选项一起评估 |

K8s 上 numreplicas 由 `tools/scripts/k8s_deploy.ps1` 的 `Get-OwnerEpochMintWaitAOFNumReplicas` 按共享 Redis 的形态渲染（单实例 0、高可用 1）；建了玩家域 Redis Cluster 时固定取 1（键在玩家域，每主至少 1 副本）。numlocal 与 timeout 原样镜像 `scene_manager_service.yaml`，yaml 里 numreplicas 保持 0 给本机。ConfigMap 改了不会自动滚动：单实例切高可用之后必须 `rollout restart deploy/scene-manager`。

**Cluster 落地时（集群化第 6 批）必须改的三处**。2026-10-31 第 6 批已按这三处落码（未编译，`owner_epoch_mint.go`）：连接身份取玩家域配置 `PlayerRedis`，不再有 `Redis.Type=cluster` 拒启；重定向类重发上限 16 次，不计入「结果未知」的 3 次；启动探针逐主节点发。`ownerEpochMintPoolSize` 在 Cluster 下按节点计，连接总账要乘主节点数。

1. **不能用 `ClusterClient.Pipelined`**：它按键分组发送，无键的 WAITAOF 会被发到任意节点，确认的是另一台机器的偏移。要先用 `MasterForKey(ctx, keys[0])` 取到持有该 slot 的主节点 `*Client`，再在它上面发 pipeline。
2. 对 EVAL 而言，MOVED / ASK / TRYAGAIN / CLUSTERDOWN / LOADING 都表示「没执行」：刷新拓扑后到新节点重发（ASK 要在同一 pipeline 里前置 `ASKING`）。这一类重发不计入「结果未知」的 3 次。
3. EVAL 之后、WAITAOF 之前发生切主：WAITAOF 落到已降级的旧主上，回 `cannot be used with replica instances` → `error` → 回滚。回滚 Lua 在新主上做 CAS：铸造随切主丢了就回 superseded、什么都不改（状态已是铸造之前）；没丢就正常回滚。两种终态都自洽。

**G3a（2026-10-30 补落，见 §4.3.1 开头）**：10-24 时 G3a 没做，因为它让铸造不再恰好 +1，而有三处判据依赖「回滚后恰好 +2」，不止当时列出的 `ClassifyOwnership` 一处：C++ `travel_outcome::ClassifyOwnership`、`ResumeTravelAfterRevocation`（`player_lifecycle.cpp`）、`handoff_sql_barrier.h` 的 `kResumeFenceLua`（Go 金样副本逐字节比对）；外加铸造 Lua 的重放识别 `cur == ARGV[1] + 1`。四处已同批改。数值假设排查结论：proto 与 C++ 全是 uint64，屏障版本 `%020d`、交接围栏数值 ≤ 20 位都放得下；go/db 行围栏、游标与 login 采纳都按 uint64 或十进制串比较；没有 uint32 截断，也没有把 epoch 当指标 label；初始提交 (1,1) 之后，首任 actor 从 2 变成当前毫秒，没有生产代码依赖「恰好是 2」。离线恢复工具 `save_barrier_restore` 与 data_service `debug_import` 的目标 owner 仍是 max + 1：它们在停写时运行，不受影响；Redis 回退之后，`AuditedOwnerUpperBound` 要按毫秒量级填，下一次 SM 铸造也会越过当前毫秒。

**测试（本次新增，未运行）**

- logic `owner_epoch_mint_test.go`：确认先于推路由；`not_durable` / `error` 在同 zone 交接、跨 zone 第一条腿、首次落点、同节点 epoch 0 四条路径上的回滚终态与人数；关闭时照常放行；没发送时零写入、回 3；缺铸造通道时 fail-closed；不铸造的 CAS 不经铸造通道；截止预算；识别分支写回原值。
- svc `owner_epoch_mint_test.go`：EVAL 与 WAITAOF 在同一 pipeline；关闭时只发 EVAL；脚本错误不重发；结果未知时整条重发及次数上限；预算不足不发；启动探针；WAITAOF 回复判定、预算、客户端参数三个纯函数。2026-11-10 补：连接都没拿到时回 `ErrOwnerEpochMintNotSent`、不重发（替身与真实拨号失败各一条），先结果未知再没发出去仍报结果未知。
- svc `owner_epoch_mint_realredis_test.go`（2026-11-10 第二轮审核补）：单实例真 Redis 上 6 条，设 `MMORPG_TEST_REDIS_ADDR` 才跑——确认落盘、`1 1` 份数不足、探针、写回原值推进复制偏移（只读分支不推进）、CAS 不过不写、池耗尽回 not_sent。
- svc `TestProbe`（2026-11-10 改）：探针是一条 pipeline（先写探针键、再 WAITAOF），不单发；探针键带 TTL。
- logic `owner_epoch_realredis_test.go`（2026-11-10 Claude 补）：同一环境变量，测 logic 自己的脚本与调用链——铸造脚本重放识别写回原值会推进复制偏移、CAS 落败不推进、确认脚本原样时推进而变了不推进；两段回执全链（共享连接回滚 → 铸造通道确认 + WAITAOF → 正式回执；`1 1` 时停在待确认回执）。
- `k8s_deploy_contract.tests.ps1` 两条：总账 Fixed 与源码常量一致；ConfigMap 镜像 yaml 并按拓扑渲染 numreplicas。
- 真 Redis 上的 AOF 与切主演练仍按 §8.1 G3b、§8.2 D2。§9 提到的 `k8s_deploy.ps1` 重启提示原文是「在存盘关键写补上 WAITAOF 之前」，C++ 存盘 Lua 至今没加，提示仍然成立，不改。

#### 4.3.4 两段回执（2026-11-10 落码，未编译、未测试，待 Gemini 验证）

来源：2026-11-10 Claude Code 独立审核第 1 条（交接（原 `docs/handoff/owner-epoch-claude-review-20261106.md`，已清理，见 `ccf2840b2`）「Claude Code 审核结论」），负责人选方案 A；同日又定推路由失败的回滚同样两段，不留一段式的例外。

**问题**：§4.3.3 的 not_durable / error 分支用这次落点单调回滚，回滚写下的 epoch（铸出值 + 1）同样只在内存里。确认不足多半正是刷盘或副本落后；随后主节点宕机、落后的副本被提升，铸造与回滚一起丢。原做法里源端取证读到回执就采纳回滚值（判定表 B5），并随强制存盘把 TiDB 写权行抬上去。Redis 回到旧值之后，源端就成了 Redis 不认识的持有者，后果见 §3 表 player-save#2 一行。这正是 G3b 要防的状态，只是受害者从目标节点换成了源端；而且它与「确认不足」正相关，不是独立的偶发残余。

**做法**：

1. **回执分两种形态**。契约在 `go/shared/ownerepoch` 包注释，C++ 镜像在 `player_ownership_comp.h`，前缀由 `owner_epoch_crosslang_test.go` 逐字核对：
   - 正式回执 = 被回滚那次铸造所凭的标记原文；
   - 待确认回执 = `pending:` + 标记原文。标记原文只由数字与一个冒号组成，带前缀的串不可能等于它。
2. **凭标记的 bump 回滚一律两段**（`rollbackPlacementAfterPushFailure`，四个调用点：同 zone 第 6c 步「铸造没确认落盘」、第 7 步「推路由失败」，跨 zone 第一条腿的同样两处）。推路由失败时铸造本身确认过，但回滚写下的是另一个值，它的落盘要单独确认；负责人 2026-11-10 定为同样两段，不留一段式的例外：
   - 回滚照旧走共享连接池，恢复出的 location 写待确认回执，立即生效。不排在铸造通道后面：副本落后时，铸造通道的连接正被等满的 WAITAOF 占着，而 not_durable 恰好在这时成批出现（第二轮审核会话的建议）；
   - 回滚生效之后，经铸造通道发 `luaConfirmPendingRollback`（原样复核三把键，把 owner_epoch 原值写回一次），同一条连接紧跟 WAITAOF。写回的偏移排在回滚之后，AOF 与复制流都是单一有序日志，它落盘就说明回滚也落盘了，回滚走哪条连接无所谓；
   - 确认落盘之后按 CAS 把回执改成正式回执（`luaUpgradeRollbackReceipt`）。location 原文与修订侧车（原文摘要）一起换，否则之后读 location 会判投影损坏；
   - 没确认、预算不够、取不到连接、出错、改写落败，都留在待确认形态。回滚脚本本身不改，重放分支照旧一个字节都不写。
3. **C++ 源端**：
   - 正式回执照旧走 B5；
   - 待确认回执走新增的 B5′（`travel_outcome::Ownership::kRollbackUnconfirmed`）：不采纳、不解冻，按「标记已发出」收口（`site=travel_rollback_unconfirmed`，tip + 踢线 34 + 不存盘销毁；冻结时的状态已落盘，不丢数据），计 `rollback_unconfirmed`。踢线的理由同 B6。
4. **location 带待确认回执时，它记的 epoch 不得交给任何节点**：
   - EnterScene 在不铸造就下发这个值的落点（同落点重连、同物理节点换图、dev 旁路）之前，先经铸造通道确认（`confirmPendingRollbackLocation`）：`luaConfirmPendingRollback` 原样复核三把键并把 owner_epoch 原值写回一次，紧跟 WAITAOF；确认之后把回执改成正式回执，再以改写后的 location 作为本次观察继续；
   - 确认不了就不下发：没确认回 7，状态被并发推进回 19，预算不够回 3。这些拒绝都在任何人数扣减与落点写之前；
   - 不加这一道，B5′ 踢线之后玩家重登落回原场景，同落点重连会原样下发那个没确认的值；
   - 铸造的落点不需要这一道：新铸的值比它大，确认的是新值。
5. **不凭标记的 bump 与 keep 照旧一段式**：
   - 首次落点、第二条腿恢复出的 location 没有回执，下一次落点一定铸造；
   - 同节点 epoch 0 只有存量数据才有。

**保证**：凭标记的交接里，源端只会采纳已确认落盘的回滚值；带待确认回执的 location 记的 epoch，只在确认落盘之后才会被下发。§4.3.3 拓扑表 HA 一行的「两个副本都不可达时铸造全部回 7（不可用，但不回退）」由此在交接路径上成立。

**代价**（未实测，不得据此宣称结论）：

- 每次凭标记的回滚之后多一次落盘确认（单实例平均约 0.5s、HA 约 1s）。确认的截止是请求截止前 300ms（留给改写回执与回包），能用的预算按分支不同：
  - 铸造没确认落盘：不再推路由，约剩 Kafka 同步写超时那么多（5s），确认来得及；
  - 推路由失败、Kafka 很快报错（broker 不可达）：同样约剩 5s；
  - 推路由失败、Kafka 写满超时：剩 `6.2s −（前置 RPC + 铸造等待）`（按现值：zrpc 11.5s − Kafka 写超时 5s − 留给回包的 300ms；2026-11-12 以前 zrpc 是 8s，只剩 2.7s 减前两段）。前置 RPC 与铸造都快时约 5s，来得及；前面各段都用满上限（角色目录 1.5s + 归属查询 1.5s + 铸造 2s）时约 1.2s，单实例一般来得及，高可用下可能确认不到，回执留在待确认形态。
- 回滚确认不了时，源端多踢一次线。之后挑到别的节点会回 18：取证脚本已删掉本族标记，LeaveScene 拿不到释放证据，要等无资格撤销的宽限（`UnqualifiedHolderRevokeGraceSeconds`，缺省 120s，可配 (85, 600]）过去才清掉 location（同 B6）。落回原节点时多一次确认，不用等。
- 只在 Redis 刷盘或副本落后、或 Kafka 故障期间出现，平时零代价。`owner_epoch_rollback_receipt_total{site="rollback",result="not_sent"}` 能看到预算不够的那一类。

**残余（不在本次范围）**：

- **C++ 自己的写不等落盘**（取证删本族标记、`kResumeFenceLua` 恢复资格原件）：切主丢掉它们时，源端内存里的资格原件与 Redis 对不上，之后的交接被拒。这沿用 §0 第 2 条「C++ 写不加 WAITAOF」的口径，本次不变。

**同节点 epoch 0 铸造的 keep 回滚（2026-11-12 修正，第二轮审核会话指出并落码）**：

- 问题：`sameNodeZeroMint` 没确认落盘（或推路由失败）之后走 keep 回滚，location 退回、记的是 0，owner_epoch 键停在铸出值 M，没有回执。以前同节点的下一次落点按「键非 0 就不铸造」走不铸造的 CAS，同落点重连在第 4 步直接下发观察值，两条都会把可能没确认落盘的 M 原样下发。
- 做法：
  - 同节点换图的判据改成只看 location 记的 epoch：location 记 0 就铸造，不要求键也读到 0。新值 max(M+1, 墙钟) 经 WAITAOF 确认之后才下发。推路由失败而路由其实已投递时，持有节点缓存着 M，新值更大，它按 max 采纳；
  - 同落点重连在 location 记 0 时下发 location 记的 0，不下发键里的 M。持有节点按 max 采纳，0 不覆盖它手里的任何值。实体若要据此重建，得到的是 0，按从未铸造的口径受限，下一次换图再铸新值。
- 只有从未铸造过的存量玩家（epoch 0）才走得到这条路，项目未上线、数据清空之后走不到。修它是为了不留一条「下发没确认落盘的值」的路径。
- dev 旁路（`AllowUnsafeCrossNodeHandoff`）的跨节点不铸造落点下发的也是观察值，由 §4.3.5 的已确认位点那道闸一并管住：键里留着没确认的铸出值时，先确认落盘再下发。

**指标**：`scene_manager_owner_epoch_rollback_receipt_total{site, result}`：

- `site`：`rollback` 是 not_durable 之后的回滚，`enter` 是 EnterScene 下发带待确认回执的 location 之前的确认，`handout` 是已确认位点对不上时的确认（§4.3.5，没有回执要改）；
- `result`：`confirmed` / `pending` / `not_sent` / `superseded` / `error`；
- 健康时只有 `rollback/confirmed` 随 not_durable 增长；`pending` 持续增长 = 刷盘或副本持续落后；`handout` 健康时应近 0，它增长说明有铸造没走完，或位点写丢了、过期了；
- C++ 汇总行新增 `rollback_unconfirmed`，见跨区故障注入手册；
- 告警 `SceneManagerOwnerEpochRollbackReceiptPending`（`deploy/k8s/owner-epoch-alerts.yaml`，`result!="confirmed"` 的 10 分钟增量 > 0，warning）。

**测试（未运行）**：

- Go `logic/owner_epoch_mint_test.go`：
  - 回滚没确认 → 待确认回执；回滚确认 → 正式回执；跨 zone 第一条腿同样处理；推路由失败之后的回滚确认不到 → 待确认回执；
  - 回滚脚本的重放分支与回 0 分支一个字节都不写；确认脚本只在三把键原样时写回，铸造通道依次只收到铸造与确认两段脚本；
  - 改写回执连同修订侧车，复核不过不写，重复改写认成已改写；
  - 同落点遇到待确认回执：确认后下发；确认不了回 7、不下发、原样保留；
  - 铸造的落点不触发确认；
  - 2026-11-12 补：
    - 铸造结果未知时回滚：首次落点、不凭标记的重发回 0、凭标记交接（之后确认成正式回执）、跨 zone 第一条腿；
    - 同节点 epoch 0 的 keep 残留：换图时再铸，同落点重连下发 0。
    - svc 层：此前有过结果未知的发送时，之后的终止都包上 `ErrOwnerEpochMintResultUnknown`。
- `shared/ownerepoch`：两种形态的往返。
- 跨语言：前缀逐字核对 C++。
- C++ `cross_zone_test`：B5′ 纯判定（交叉校验全成立也不采纳、epoch 未变仍最先判、location 解析不了不看回执）；真实取证入口的 B5′ 收口；名字表与汇总行字段。

#### 4.3.5 结果未知的作废与已确认位点（2026-11-12 落码，未编译、未测试，待 Gemini 验证）

来源：第二轮独立审核登记的两条残余（「首发晚于回滚才执行」「dev 旁路下发观察值」），负责人要求现在修。修的时候顺着同一类问题又查出两条没登记的，一并收口。

**G3b 要守的只有一句话**：一个 owner_epoch 值，确认落盘之后才许交给节点。§4.3.2～§4.3.4 是在请求流程里守它：铸造的请求自己确认，回滚出来的值靠回执的两种形态。请求没走完时，这两处都守不住：

| 情形 | 留下的状态 | 以前的结果 |
|---|---|---|
| 铸造结果未知，首发晚于收尾的回滚才执行 | 回滚 CAS 不过，首发随后生效：location 指向从未载入玩家的目标，epoch 没确认 | 之后的同落点重连原样下发；换到别的节点要等无资格撤销的宽限 |
| 铸造写进了 Redis、落盘没确认，回滚又没做成（Redis 出错，或所凭标记已被源端取走） | 同上 | 同落点重连原样下发 |
| 铸造写进了 Redis，scene_manager 在确认之前退出 | 同上 | 同上 |
| dev 旁路的跨节点不铸造落点，键里留着没确认的铸出值 | — | 原样下发 |

第一条里的两件事不是独立的。让首发结果未知的原因多半是 Redis 停顿；停顿期间首发与收尾的回滚各自排在自己的连接上，恢复之后谁先执行不一定。

**做法一：作废（收住第一条）**

- 铸造结果未知时，收尾不再只按「已生效」回滚。同一段回滚脚本（`luaRollbackPlayerPlacement`）原子地二选一：
  - 状态已是本次落点：首发生效了，照常回滚；
  - 状态还是本次铸造观察到的那一份（epoch、location 原文、修订侧车都没变）：首发还没生效，把它作废；
  - 两者都不是：被别的请求改过，什么都不改。
- 作废的写法按有没有持有者分：
  - **不凭标记**（首次落点、第二条腿、死节点接管）：直接写成回滚之后的状态，epoch 越过本该铸出的值。首发比的是「epoch 等于观察值」，从此不成立。终态与「生效了再回滚」完全相同，没有新状态；这几种落点没有持有者，抬 epoch 不伤任何人。
  - **凭标记**（跨节点、跨 zone 交接）：只删掉所凭的标记。首发要求标记原样还在，删掉之后它回 -1。epoch 与 location 不动，源端仍持有玩家，收到 7 之后取证读到「epoch 没变」照常解冻。不抬 epoch 的原因：抬了源端就得凭回执采纳，回执又要等落盘确认，而铸造通道刚出过错，多半确认不了，白踢一次线。
  - **同节点 epoch 0 的铸造**不作废：持有节点可能已经缓存了铸出值，抬 epoch 会废黜它。这类玩家只有存量数据才有，留给做法二。
- 效果：收尾的脚本与迟到的首发谁先在 Redis 上执行都收得住。首发在先，回滚分支撤掉它；脚本在先，作废，首发写不进去。
- 入口是 `rollbackOrVoidUnknownMint`，同 zone 第 6 步与跨 zone 第一条腿的结果未知分支调用。推路由失败、铸造没确认落盘的回滚不带作废参数，行为不变：那两种情形铸造确定已经生效。
- 计数：`scene_manager_enter_scene_rollback_total{outcome="voided"}`（不凭标记）与 `{outcome="marker_voided"}`（凭标记）。
- 残余：收尾的这条 EVAL 自己一个字节都没到 Redis（连接都拿不到）时，首发之后仍可能生效。它留下的值由做法二管住。

**做法二：已确认位点（收住其余三条，以及做法一的残余）**

- 新键 `player:{id}:owner_epoch_confirmed`（`ownerepoch.ConfirmedKey`，EX 7 天）：已确认落盘的那个 epoch 值。只有 scene_manager 读写，C++ 不碰。
- **写**：拿到 WAITAOF 确认的地方写它，共三处：
  - 铸造之后（`placePlayerLocationCtx`）；
  - 回滚之后的落盘确认之后（两段回执的第二段）；
  - 下面这道闸自己确认之后；
  - 落盘确认整个关闭时照样写，不比铸造更严。
- **读**：EnterScene 第 3e 步。不铸造就要把观察到的 epoch 交给节点时（同落点重连、同物理节点换图、dev 旁路）：
  - 位点恰好等于要下发的值：直接下发；
  - 否则先经铸造通道确认落盘（`luaConfirmPendingRollback` 写回原值，紧跟 WAITAOF，与 3d 同一段脚本），确认了记下位点再继续；
  - 确认不了就不下发（7 / 19 / 3 / ErrRedis），这些拒绝都在任何人数扣减与落点写之前。
- **缺省是「没确认」**：键缺失、过期、读失败、值对不上都走确认。所以位点丢了、切主时没跟上、或以后新增的写者忘了写它，都只是多确认一次，不会把没确认的值放出去。写位点因此不用等落盘，也不用 CAS。
- 为什么不靠时间（「写下超过若干秒就算落盘」）：副本宕机或全量同步期间，WAITAOF 会一直不满足，等多久都不算确认；那正是铸造回 7、最需要这道闸的时候。
- 不发路由的请求（没有 GateId，也不是托管落点）不下发任何值，不查位点。同落点重连在 location 记 0 时下发的是 0，没有值要确认。
- 代价（未实测，不得据此宣称结论）：
  - 每次确认过的铸造多一条 SETEX，每次带路由的不铸造落点多一次 GET，都不等落盘；
  - 位点对不上时多一次落盘确认（单实例平均约 0.5s、HA 约 1s）。健康时几乎不发生，`scene_manager_owner_epoch_rollback_receipt_total{site="handout"}` 能看到；
  - 每名近 7 天活跃过的玩家多一把键。TTL 到期只会让下一次不铸造的下发多确认一次。

**保证**：路由事件、托管落点事件里带的非 0 epoch，都是确认过落盘的值，不论它是本请求铸的、回滚写下的，还是以前某次没走完的铸造留下的。例外只剩 G3b 整个关闭。

**测试（未运行）**：

- Go `logic/owner_epoch_mint_test.go`，替身新增「首发被扣住、稍后才到」模式（`setWithholdEval` / `deliverWithheld`）：
  - 作废：首次落点（epoch 越过铸出值，迟到的首发回 0）；同 zone 交接与跨 zone 第一条腿（只删标记，迟到的首发回 -1，location 与 epoch 原样）；同节点 epoch 0 不作废；
  - 回滚脚本直测：不带作废参数时行为不变；带参数时没生效就作废、已生效照常回滚、被别人改过回 0；凭标记时只删自己那一份标记；
  - 位点：确认过的铸造记位点，没确认的不记；同落点重连与同节点换图在位点齐全时铸造通道一条都不收，位点缺失时先确认再下发，确认不了回 7；
  - 叠加：结果未知、回滚的 EVAL 出错、首发迟到生效之后，重试落回同一落点时先确认再下发。
- `logic/owner_epoch_test.go`：`TestClassifyRollbackReply` 补 6 / 7 两个返回值。
- `logic/owner_epoch_crosslang_test.go`：用 C++ 的取证脚本核对，标记被作废删掉之后源端读到 epoch 没变、location 原样（按「归属没变」解冻）。
- `logic/owner_epoch_realredis_test.go`：作废分支在真实 Redis 上的两种写法（设 `MMORPG_TEST_REDIS_ADDR` 才跑）。
- `shared/ownerepoch`、`shared/redisslot`：新键的形状、同槽与保留后缀登记。
- 直接摆 location 的测试助手 `identSeedLocation` 同时摆位点，代表一条正常铸造并确认过的落点。

### 4.4 G4：C++ 存盘被拒细分（只检测）

> **现状（2026-11-27 按现状改正）**：本节描述的是 Redis 存档路径上的检测。2026-10-30 起玩家存档改成 scene 直接提交 player_store（TiDB，[player-save-direct-commit.md](player-save-direct-commit.md)），严格屏障 Lua、`HandlePlayerSaveRejected` 的新码与 `owner_counter_behind` 计数随 Redis 存档路径一起删除，G4 已不存在；下面两条只作历史保留。原文「C++ 节点没有 Prometheus 出口」也不成立：C++ 节点设了 `MMORPG_METRICS_PORT` 就有 /metrics 出口，`[OwnerEpoch]` 现在只剩 `stale_owner_write_rejected`、`stale_owner_rejected_exiting` 两项，导出为 `scene_owner_epoch_events_total{event}`（`player_ownership_metrics.cpp`）。

- 严格屏障 Lua 在 `if owner ~= ARGV[2] then return 0 end`（`redis_client.h:182`）之前，加十进制比较：存储值 < 缓存值时返回新码（例如 4），**仍然不写**。存储值 > 缓存值维持返回 0。owner 缺失维持 error_reply（现有「禁止自动补种」的口径）。
- `HandlePlayerSaveRejected` 收到新码：照旧 `DestroyDeposedPlayer`，原因记 `owner_counter_behind`；`[OwnerEpoch]` 统计行加计数；ERROR 日志带上存储值与缓存值。当时按 LogQL 口径（`metric=`）观测。
- **为什么不做「前推到缓存值后照写」**（§10 详述）：回退丢掉源端冻结存盘、却留下了铸造时，目标节点载入的是更旧的父键。前推会让这份旧内容以更高的 epoch 写穿 SQL 行围栏，正是要防的旧盖新。持有者在本地分不清自己载入的是新内容还是旧内容，只能 fail-closed。
- 旧二进制自带旧脚本（ScriptSlot 按脚本文本算 SHA），混跑时互不影响。

### 4.5 G5：资产自动放弃闸

- `abandon.go` 的条件 5「已落盘账本确定未见」：开关关闭时只读 Redis 父键 blob（`judgePlayerBlob`）；开关打开时再读 Redis 里的 SQL 证据键（`judgeWithSQLCommit`）。回退之后两份都可能「确定未见」，而 SQL 里其实已经应用。放弃会给对侧退账：道具复制，或者扣款白扣。
- **闸**：在判条件 5 之前，读该玩家屏障的 `verified_identity` 和本实例身份（同一段 Lua 或同一个 pipeline）。不相等就跳过，计 `reason="redis_unverified"`，还租约。fail-closed，符合 AGENTS §11.3。
- 「已见」走正常 Finalize 不受影响：回退只会删掉后来的写，不会凭空造出「已见」。
- **活性代价**：离线超过 180 天、期间又经历过 Redis 身份变化的玩家，放弃会一直跳过，直到他登录（G1 写戳）。这是活性损失，不是正确性问题。若跳过计数持续增长，再做后台对账扫描（§4.2 后续项）。
- 开关：`LoopConfig.RequireVerifiedRedisCopy`，缺省 true。**G1 关闭时戳不会再刷新，G5 会挡住全部放弃**，运维关 G1 时要同时知情。写进两边配置注释和 runbook。

## 5. 失败语义汇总

| 环节 | Redis 出错 / 身份读不到 | SQL 读超时 | 原子复核冲突 | 判定有歧义 |
|---|---|---|---|---|
| G1 login | 登录失败，可重试（现有 EnterGame 失败路径，不新增 tip） | 同左 | 同左 | V3 / V4 可重试；V5 fail-closed + critical |
| G2 go/db | 发布失败按现有 `errFenceRedis` 处理（延后重试） | — | — | 只计数，不拒写 |
| G3a SM | 铸造失败按现有 19 / 重试路径 | — | 同现有 epoch 冲突 | — |
| G3b SM | WAITAOF 出错或确认不足 → 回滚 + 可重试 | — | — | — |
| G4 C++ | 不变 | — | — | 新码只用于计数和日志 |
| G5 assetop | 跳过并还租约 | — | — | 跳过 |

所有新路径都不把错误伪装成成功，不静默降级（AGENTS §11.3）。

## 6. 兼容、混版与回退

- **滚动发布混跑：**
  - 旧 login 忽略戳，行为同今天；新 login 更严格。两者共存不出错，只是旧实例仍有原缺陷。
  - 旧 go/db 不带 `ack_ahead` 标志，只是少一个计数。
  - 旧 SM 铸 `+1`，新 SM 铸墙钟，两种值都单调。新值铸出之后，旧实例从高位 `+1`，同样单调。
  - 旧 C++ 对新码无感，因为脚本随二进制一起走。
- **回退（降级）：**
  - G1 有开关 `ParentLoad.VerifyOnRedisIdentityChange`，缺省 true；false 等于今天的行为。用于冷读风暴时止血。
  - G3b 把两项副本数都写 0 即关闭。
  - G3a 无开关：纯单调；回退旧二进制后，旧二进制从高位 `INCR`，安全。
  - G4 无开关。
  - G5 有开关，关 G1 时的注意事项见 §4.5。
- **上线前门禁**（负责人确认后写进开服清单）：
  - P1、P2 落码，Gemini 验证通过；
  - §8.3 R-a 冷读突发压测有对比表；
  - R-G1-1 的处置（§14 第 15 条落码，或接受）有结论；
  - P3 是否上线以 R-b 压测结论为准。

## 7. 监控

指标都不带 player_id。

| 指标 | 来源 | label |
|---|---|---|
| `login_parent_load_verify_total` | login | `verdict` ∈ fast_verified / consistent / adopted / inflight / reconciling / sql_behind / no_history / identity_unavailable / conflict / error |
| `login_redis_identity_change_total` | login | 无。每个进程首次见到新身份时 +1，并打 INFO 日志 |
| `db_save_barrier_ack_ahead_total` | go/db | `kind` ∈ above_pending / pending_missing |
| `scene_manager_owner_epoch_mint_clock_behind_total` | SM | 无。存储值 ≥ 墙钟、地板没起作用（时钟偏差信号） |
| `scene_manager_owner_epoch_mint_store_ahead_total` | SM | 无。认领被拒时报回的写权行代次大于 Redis 计数，铸造越过了它（Redis 回退信号；2026-12-09，[存盘直接提交](player-save-direct-commit.md) §9 第 8 条第三款） |
| `scene_manager_owner_epoch_mint_durable_total` / `_seconds` | SM | `result` ∈ confirmed / not_durable / error |
| `asset_abandon_skipped_total`（沿用现有跳过计数） | assetop | 新增 `reason="redis_unverified"` |
| ~~C++ `[OwnerEpoch]` 统计行 `owner_counter_behind=`~~ | scene | 已随 Redis 存档路径删除（§4.4 现状注） |

告警追加到 `deploy/k8s/owner-epoch-alerts.yaml` 和相应服务的告警文件。关键告警按该文件已有经验用绝对值。

| 告警 | 条件 | 级别 |
|---|---|---|
| `DbSaveBarrierAckAhead` | 绝对值 > 0 | warning。描述写明：多半由 Redis 回退引起，玩家登录时自动采纳；同时看 `login_redis_identity_change_total` |
| `LoginParentLoadSqlBehind` | `verdict="sql_behind"` 绝对值 > 0 | critical：SQL 侧回档或损坏 |
| `LoginParentLoadReconcilingPersistent` | `verdict="reconciling"` 在 30 分钟内持续增长 | critical：转人工 `save_barrier_restore` |
| `SceneManagerOwnerEpochMintNotDurable` | 10 分钟内出现 `result!="confirmed"`（not_durable / error）即报：健康的 AOF everysec + 同步副本上它应为 0，不用比例阈值（2026-11-12 定，见 `deploy/k8s/owner-epoch-alerts.yaml`） | warning |
| ~~`SceneOwnerCounterBehind`~~ | 已随 `owner_counter_behind` 计数删除，`deploy/k8s` 里没有这条（2026-11-27 核对） | — |

## 8. 回归测试清单（交 Gemini）

### 8.1 单元与真库

INFO 相关的 Lua 只能在真 Redis 上测（miniredis 不支持 `INFO server` / `INFO replication`，`route_ready.go:185`），**7.2 与 8.x 各跑一轮**。

- **G1**：
  1. 戳 == 身份，走快路径，行为与今天一致；
  2. 戳缺失，判 V1，只写戳；
  3. V2：Redis 是 V_old 的父键和屏障，SQL 两行都是 V_new → 采纳后父键等于 SQL，`P = A1 = A2 = V_new`，owner 只在更低时抬到 E_new，意图字段清空，子表缓存删除；
  4. ACK > P（主结局）→ 无视戳转核验 → 采纳；
  5. V4 两行版本不同 → `reconciling`，不写任何键；
  6. V5：证据或 ACK 高于 SQL → fail-closed；
  7. V6 新号种子 → 只写戳；
  8. V7：P 空而 SQL 有历史 → 采纳（今天报「需要停写恢复」）；
  9. 读到采纳之间，并发存盘改了 pending → 冲突、可重试、零写入；
  10. 读到采纳之间实例身份变化（真库重启容器）→ 冲突；
  11. role 不是 master → 拒绝；
  12. 判定纯函数的表驱动用例：20 位定长版本串、uint64 最大值、2^53 相邻值。
- **G2**：新版本 > pending、pending 缺失两种情形都写 ACK 并带回标志，计数正确；正常情形不带标志。
- **G3a**：
  1. 地板 > 当前 + 1，铸出地板值；
  2. 地板 ≤ 当前，铸出当前 + 1；
  3. 首发成功、应答丢失后原样重发 → 回负值、识别命中；
  4. bump 回滚之后原样重发 → 回 0；
  5. 回滚仍是 +1；
  6. 存储值 > 墙钟时计 clock_behind；
  7. 十进制比较不经 double。
- **G3b**：
  1. 确认之后才推路由（注入一个推送桩，断言调用顺序）；
  2. 确认不足 → 回滚 + 可重试；
  3. 启动探针失败拒启；
  4. 两项都为 0 时不发 WAITAOF；
  5. 铸造和 WAITAOF 走同一条连接。
- **G4**：存储值 < 缓存值回新码且零写入；存储值 > 缓存值回 0；owner 缺失仍是 error_reply；C++ 处置计 `owner_counter_behind`。
- **G5**：戳不等，跳过并还租约；戳相等，照旧判定；「已见」的 Finalize 不受影响。

### 8.2 故障演练（真实环境，按[跨区故障注入手册](../ops/cross-zone-failure-test-runbook.md)的形式补章节）

- **D1**：单实例。玩家存一次盘后立即 `kill -9` Redis，玩家离线后再登录 → `adopted`，背包和货币等于 SQL。
- **D2**：HA。用 `tc` 给复制链路加延迟后切主。不开 G3b 时复现铸造丢失（`owner_counter_behind`）；开 G3b 后同一时序不再出现。
- **D3**：恢复一份旧的 RDB / AOF → 登录全部走核验；下一次铸造取墙钟值。

### 8.3 压测（AGENTS §6，先存 prev-summary）

- **R-a**：Redis 重启后集中重新登录，对比基线的 entergame_total、dataloader 阶段、DB 读任务 QPS 和 Kafka lag。
- **R-b**：开、关 G3b 各跑一轮登录 ramp + 跨节点换图，对比 SM EnterScene 子阶段。子阶段要新增 `mint_durable`，`stress_summarize.ps1` 对应段要同批改。2026-11-12 起它不再是定池子、定超时的前提（负责人定「先按标准做法定，不等压测」，见 §4.3.3），只核对推算：铸造耗时分布、`not_durable` 比例、铸造通道的连接峰值。

没有对比表之前，不对 R-a、R-b 下任何性能结论。

## 9. 落码时要同步的文档与配置

- 本次已在 `db-write-fencing-mysql.md` §9.1 B1 表下加 2026-10-22 更正注，在核对稿 §2.2 加指向注（两处原文都保留）。
- G3a 落码时：
  - 改 `go/shared/ownerepoch/ownerepoch.go` 包注释和 `owner_epoch.go` 头注释里「只经 INCR 前进」的表述；
  - 改 `scene-owner-reentry-barrier.md` §3.3；
  - 把 §9.1 第 c 步的 K 改为「当前毫秒」（该处已预告）。
- G1 落码时：`save_barrier_restore` 恢复成功后写戳；§9.1 第 d 步「真源是 MySQL 时删父键」可改为「交给 G1 在登录时采纳」，runbook 同步。
- G1 依赖「原地换数据必换身份」，前提是 `--enable-debug-command no`：两份清单都已显式写出（`redis-ha.yaml:277-282`、`redis.yaml:118-139`），落码时在 G1 的启动自检里沿用路由对账的 `CONFIG GET enable-debug-command` 检查。
- `k8s_deploy.ps1:3028` 的「补上 WAITAOF 之前，重启前先停写」提示：G3b 落地后改写为只针对存盘 Lua。存盘 Lua 仍不加 WAITAOF，干净 SHUTDOWN 本身不丢数据。

## 10. 考虑过而不采用

| 方案 | 不采用的理由 |
|---|---|
| 每次登录都和 SQL 交叉校验 | 快路径失去意义：每次登录多两个 Kafka 往返读任务。身份戳只在可能回退之后才付这份代价 |
| C++ 存盘 Lua 加 WAITAOF | hiredis 单连接异步管线，WAITAOF 会把整条连接阻塞到下一次刷盘（§0 第 2 条） |
| 核心实例改 `appendfsync always` | **2026-12-11 定论，理由见 §4.3.3「不改 `appendfsync always`」**：高可用与 Cluster 下省不掉等副本上报的那段；fsync 进主线程拖慢全实例的写，写盘失败直接退出。原稿写的「代价未测……可作为 G4a 拆分后、存盘控制面小实例的候选」不再成立：小实例同样是 `numreplicas=1`，一样省不掉 |
| 以 SQL `fence_owner_epoch` 作铸造地板 | SM 不直连 zone 玩家库。EnterScene 已有的 DS `LookupAccountRole` 强读（`location-release-binding.md` §16）读的是全局账号目录，不含 zone 库行围栏，加 SQL 往返代价更高。而且它和墙钟地板一样堵不住旧内容覆盖 |
| C++ 存盘被拒时前推计数器到缓存值再写 | 回退丢掉源端冻结存盘、却留下铸造时，目标节点载入的是旧父键；前推让旧内容以更高 epoch 写穿 SQL 行围栏（§4.4） |
| 被拒持有者把内存态直接发一笔「救援 DBTask」进 SQL | 同上：持有者无法自证载入的内容不旧，救援会把旧内容写穿行围栏 |
| C++ 存盘或 go/db 发布时也写身份戳 | go/db 写戳会把回退后、尚未核验的副本误判为可信（主结局正是 go/db 在回退副本上推 ACK）；C++ 写戳要改热路径 Lua，并且每次存盘调 INFO |
| 实例级「回退嫌疑」全局标志 | 区分不了哪些玩家已经核验过，只能整批放行或整批冷读 |
| 身份变化后立即后台全量对账 | 一次切主要扫全 zone 玩家，没有调用方需要它马上完成，懒核验已足够（YAGNI）。只在 G5 跳过计数增长时再做 |
| ACK > pending 时 go/db 拒写 ACK | ACK 是真实的 SQL 事实，拒写会丢掉 G1 需要的证据，并且让补投永远等不到 complete |

## 11. 分批与改动面估计

| 批 | 内容 | 改动面（估） | 依赖 / 证据 |
|---|---|---|---|
| P1 | G1 + G2 + G5 | `go/shared/savebarrier`（判定纯函数、身份 Lua 片段，2 个文件加测试）；go/login dataloader（屏障脚本、加载流程、指标、配置加测试，约 6 个）；go/db 发布脚本、指标加测试（约 3 个）；`go/shared/assetop/abandon.go` 加测试（约 2 个）；告警 yaml 1-2 个；文档。合计约 16 个文件 | R-a 压测；R-G1-1 结论 |
| P2 | G3a + G4 检测码 | `owner_epoch.go` 及其测试（约 3 个）；C++ `redis_client.h` Lua、`player_lifecycle.cpp` 处置、统计（约 3 个）；ownerepoch 包注释；文档。约 8 个 | 无性能代价；C++ 串行编译 |
| P3 | G3b | SM 配置、专用客户端、铸造路径、指标、`k8s_deploy.ps1` 渲染与总账、`scene_manager.yaml`，加测试，约 8 个 | R-b 压测；D2 演练 |

每批都在 AGENTS §10.2 的 30 文件阈值以内。

## 12. Java 版（AGENTS §12）

只读核对 `D:\luyuan\xuanming-server-mmo`〔2026-12-08 更正：指 Java 仓 `luyuan-java/xuanming-server-mmo`（AGENTS §9 按 GitHub 地址定位，不写死盘符）〕，结论是**不同构**：

- owner_epoch 存在 MySQL `player` 行里，夺权、交出、存盘都是 SQL 事务内的 epoch 围栏：`game-player-store/.../PlayerMapper.java:78` 的 `owner_epoch = owner_epoch + 1`；`PlayerStore.java` 类注释的归属协议。
- scene 按 epoch 从 MySQL 加载：`PlayerStore.loadForScene(playerId, expectedEpoch, …)`。
- Redis `game:location:{player_id}` 只是持有者按 `(epoch, 序号)` 写的位置投影（`game-discovery/.../PlayerLocationDirectory.java:26-44`）。它回退只影响路由可用性，不造成存档回档，也不会重铸同值的 epoch。

按负责人约定（不适用的项不往 Java `PARITY.md` 加行），本稿不登记 PARITY。G5 的同类问题（Java 资产放弃是否读 Redis 副本）本次未核，留给 Java 线的数据一致性审计。

## 13. 待负责人拍板

1. **分批顺序**：建议 P1 → P2 → P3，P3 以压测为准。
2. **G1 判 V2 / V7 时自动采纳 SQL**，还是只告警，由人工跑 `save_barrier_restore`？建议自动采纳：条件限定在「SQL 两行同版本、严格新于 Redis 记录的一切版本、证据不高于 SQL」，内容全部来自已提交 SQL，是 §9.1「定真源」在无歧义情形下的机械化；有歧义的 V4 / V5 仍然转人工。
3. **G3b 做不做**：取决于 R-b 压测的 EnterScene 延迟，延迟预算由负责人给。不做时，残余「铸造丢失丢 ≤300s」由 G4 检测码可观测。
4. **R-G1-1**：上线前把 §14 第 15 条「go/db 待落写标记」落码，还是接受这条残余。
5. **G5 的活性代价**（跨 Redis 身份变化、离线 ≥180 天的玩家放弃会推迟到他下次登录）是否可接受。

## 14. 落码记录与取舍（2026-10-22 起，未编译、未测试）

负责人 2026-10-22 指示「项目没上线，玩家数据可以完全清空，按最标准的方式做完」，§13 各项按推荐取：
- 第 1 条：P1–P3 全做；
- 第 2 条：V2 / V7 自动采纳；
- 第 3 条：G3b 做，R-b 压测之后再定池大小与告警阈值；2026-11-12 负责人改为不等压测：池按 Little 定律定为每节点 130、不上组提交、zrpc Timeout 按逐段预算之和定为 11500（§4.3.3），告警阈值见 §7 与 `deploy/k8s/owner-epoch-alerts.yaml`；
- 第 4、5 条：接受，理由见本节「与 TiDB 方向的关系」。

全部改动都没有编译、没有测试，验证清单见 `docs/PROGRESS.md` 的「2026-10-30 zone Redis 回退防护落码收尾」条目，交 Gemini 执行。

### 14.1 各件落点

| 件 | 状态 | 主要文件 |
|---|---|---|
| G1 加载侧身份戳、核验、自动采纳 | 已落码 | `go/shared/savebarrier/{reconcile,instance_identity}.go`（判定纯函数、身份 Lua 片段）；`go/login/internal/logic/pkg/dataloader/{parent_commit_barrier,ensure_player_all_data_async,new_player_seed,metrics}.go`；`go/login/internal/config`（`ParentLoad.VerifyOnRedisIdentityChange`，缺省开）；`go/login/login.go`（指标预置） |
| G2 ACK 高于 pending | 已落码 | `go/db/internal/kafka/player_cache_publish.go`、`go/db/internal/metrics/pipeline.go` |
| G3a 铸造墙钟地板 | 已落码（2026-10-30，「owner_epoch 铸造后同节点 WAITAOF 防代次回退」会话；验证清单见 PROGRESS「2026-10-30 Claude：owner_epoch 铸造墙钟地板 G3a 落码」） | `go/scene_manager/internal/logic/{owner_epoch,changesceneutil}.go`；C++ `player_lifecycle.h` 的 `travel_outcome::ClassifyOwnership`、`player_lifecycle.cpp` 的 `ResumeTravelAfterRevocation`、`handoff_sql_barrier.h` 的 `kResumeFenceLua`；跨语言金样副本 `owner_epoch_crosslang_test.go` |
| G3b 铸造后 WAITAOF | 已落码；两段回执（§4.3.4）2026-11-10 落码、未编译 | `go/scene_manager/internal/svc/owner_epoch_mint.go`（专用连接、同一 pipeline、自管重发）、`internal/config`（`OwnerEpochMint`）、`internal/logic/enterscenelogic.go`（没确认就单调回滚、回 7；下发待确认回执的 epoch 之前先确认）、`internal/logic/owner_epoch.go`（两段回执）、`internal/metrics`、`go/shared/ownerepoch`（回执两种形态）、C++ `player_ownership_comp.h`、`player_lifecycle.{h,cpp}`、`travel_freeze_cap.h`（判定表 B5′）、`tools/scripts/k8s_deploy.ps1`（连接总账） |
| G4 C++ 计数器落后检测 | 曾落码；2026-10-30 随 Redis 存档路径删除（§4.4 现状注） | 原在 `redis_client.h`（严格屏障 Lua 回 `{4, 存储值}`、回包解析、被拒原因）、`player_lifecycle.{h,cpp}`（`owner_counter_behind` 计数与处置）、`core/system/redis.cpp`（统计行）；这些代码现在都没有了，`redis_client.h` 整个删除 |
| G5 资产放弃闸 | 已落码 | `go/shared/assetop/{abandon,reconcile,ledger_dataservice,metrics}.go`；`go/data_service/internal/logic/asset_op_ledger_verified.go`、`internal/server/dataserviceserver.go`；`proto/data_service/data_service.proto`（`verify_redis_copy` / `redis_copy_verified`，**需要 Gemini 重新生成协议**） |
| 告警 | 已落码 | `deploy/k8s/owner-epoch-alerts.yaml` 的 `owner-epoch.redis-regression` 组（指标名已与实现核对） |

### 14.2 相对设计稿的取舍

1. **资产证据不作第三证人**（§4.1.3 第 2 条取消）：证据与 player_database 的 ACK 在 go/db 同一段 Lua、同一版本原子写入，不提供额外信息。login 引入证据键还要依赖 `shared/assetop`，会把它的全局指标注册带进 login。
2. **r2-login#1 一并修掉**（§4.1.4 新增 V6′）：owner 已铸、父键是建角种子或缺失、两张 SQL 行也为空时放行。这是新号进场铸了 owner、首次存盘之前出故障的样子。父键不是种子（有资产却没屏障）时仍然拒绝；SQL 有历史时照常按 Reconcile 采纳。
3. **建角种子写身份戳**：保住「新号首次进游戏不冷读」（new-player-first-enter-no-cold-read.md）。实例没换时首次登录走快路径；屏障 hash 已存在、身份未知或不是主时不写戳。
4. **核验结论计数只按 verdict 分 label**：触发原因（冷加载 / 身份变化 / ACK 高于 pending / 历史缺口）写进采纳日志，不再单独开 label。
5. **G2 回包是「结局 + 领先码」的整数叠加**（10 = above_pending，20 = pending_missing），不是数组。令牌脚本链路（`locker.RunTokenScript`）只认整数，改数组要动锁与租约接口。代价是 `SAVE-BARRIER-ACK-AHEAD` 日志带不回 pending 原值，排查时按日志里的 barrierKey 去读。
6. **G3a 的目标值 ARGV 必传**：铸造脚本缺目标值直接报错，测试统一经补位辅助函数传参。依赖「铸造恰好 +1」「回滚后恰好 +2」的判据同批放宽为「严格大于标记 epoch + 1」，安全性仍由「回执逐字节匹配本次原标记 + location 整字节 CAS」保证（见上表 G3a 一行）。
7. **混版兼容一律不做**（§6）：项目未上线，玩家数据可以清空。

### 14.3 与 2026-10-24「玩家存档只存 TiDB」方向的关系

[TiDB 决策](global-data-layer-tidb-decision.md) §9 定了方向：玩家数据只存 TiDB，Redis 只留协调用途（该方向未设计、未落码）。按它的判据：

- **G3（墙钟地板 + 铸造持久化）不受影响。** owner_epoch 的铸造按 §9.3 C 继续留在 Redis；§9.4 第 3 条还指出，存盘改落 TiDB 后 C++ Lua 那层 owner 比对会消失，铸造本身的正确性只会更重要。
- **G1、G2、G4、G5 只服务于 Redis 父快照、ACK 镜像与资产证据**（`verified_identity` 在 §9.3 B 被点名随载荷去留），新存盘路径落地时随载荷一起删除。它们在 10-24 之前已经开工、现已落码。保留到新路径落地，还是现在回退，按 §9.5 由负责人定；建议保留：它们修的是现行代码里真实存在的永久拒登（含 r2-login#1）与静默回档，而现行代码要一直跑到新路径落地。
- R-G1-1（采纳之后积压里更新的任务晚到）随父快照一起消失。新路径里同类问题由 §9.4 第 3 条「单写围栏怎么闭合」回答，不再单独实现 go/db 待落写标记。
