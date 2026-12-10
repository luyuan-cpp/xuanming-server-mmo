# Friend Service Persistence Architecture

> **当前口径（2026-10-20）**：生产好友权威表在全服共享的同一 TiDB 事务域，申请状态、双向边和容量同事务提交；好友与申请列表直接读 SQL。原 Go 设计的逐项移植与发布限制见 [friend-port-20260918.md §9.4–9.5](./friend-port-20260918.md)。下列 9 月验证仅绑定当时输入，不能代替当前双副本或真实双区验证。
>
> **2026-09-18/19 已随 friend 移植更新到新形态**(见 [friend-port-20260918.md](./friend-port-20260918.md))。
> 本次改动的段落:Data Characteristics(独占库 `mmorpg_friend` + 四张表 + 双 Redis 句柄)、
> 「实现: 显式容量锁行」、「锁序纪律」(新增)、「拉黑表 `friend_block`」(新增)、
> 「存量容量回填门禁」(标为已退役)、「错误处理」(改按 RPC 映射)、Online/Offline(改拉模型)、
> 「与 S2C 推送的分工」(新增)。其余段落(与玩家数据的对比、dirty-flag、上限方案对比、
> 未来分片)**未改动,仍是原文**。
> ⚠ 相关代码**未编译、未运行测试**,行为以验证结果为准。〔2026-09-28 更正:已过期 —— 09-21 首次编译通过,真 MySQL 26.7.0 上全部包 314 PASS / 0 FAIL / 0 SKIP(首跑抓到的锁序真死锁已修,见下文「锁序纪律」末条);09-25 空库迁移 + 常驻启动 + 两区 `friend-smoke` 通过。证据见 `friend-handoff-20260920.md` §9.4。〕

## Data Characteristics
- **Global cross-zone**: friend 全服一份、多副本、进程无状态;业务代码禁止读 `cfg.ZoneId` 做分支,ZoneId 只影响 etcd 注册路径
- **独占逻辑库 `mmorpg_friend`**(port-decisions D-14 第 1 条):生产各区所有副本连同一个 TiDB 事务域，不落 `zone_{N}_db`、不按区各建独立好友权威库。本地开发允许 MySQL；生产 `RequireTiDB` 门禁禁止退回 MySQL。表结构的唯一事实源是 `proto/friend/friend_table.proto`,建表 / 加列只经 `go/schemamigrate`(服务二进制 `-migrate`)
- **四张表**:`friend`(双向边,每对好友两行)/ `friend_request`(每对 (from,to) 一行)/ `friend_capacity`(显式计数锁行)/ `friend_block`(单向拉黑,本次新增)
- **两个 Redis 句柄**(契约 §4),`Redis DB 3` 的写法已作废:
  - `SharedRedis`:跨运行时契约 key(`player:session:{id}`)的**唯一句柄**,禁 Cluster 分片;
  - `FriendRedis`:friend 私有 key（频率配额、资料等派生数据），可 Cluster；历史好友/申请列表键只保留失效兼容，不参与权威列表读。未配置时回落共享库并打 WARN
- **Low-frequency writes**: add/remove friend = a few ops per player per day
- **Relationship data**: bidirectional (A<->B), needs transactional consistency
- **Hard upper limit**: MaxFriends=200, must never exceed (no soft tolerance)

## 持久化方式：直接 SQL（生产 TiDB）

好友关系低频写，直接在 SQL 事务里完成权威校验与双边提交。TiDB 的 MySQL 协议允许继续使用 `database/sql`、`BeginTx` 和行锁；方法名或驱动名中的 MySQL 不表示数据只在单机。

```
写路径: 业务操作 -> TiDB RC 悲观事务（容量守卫、申请代次、双向边、容量）-> 提交 -> 历史缓存失效与通知
读路径: 权威 SQL 列表 -> 补全资料及在线投影
```

缓存失效、通知和在线投影不属于 SQL 提交点；失败不能将已提交写改报失败，也不能成功返回旧关系缓存。生产每条物理连接固定 `pessimistic + READ-COMMITTED + strict + leader`，关闭历史快照、陈旧读与低精度 TSO，启动时复核。Go 的装配在 `internal/svc/servicecontext.go`；Java 在 `FriendConnectionPolicy` 与 `FriendConfiguration.verifyFriendDatabase`。

### 与玩家数据持久化的对比

以下为 9 月选型时的历史比较，玩家当前写回及 SQL 回执保证以 [db-write-fencing-mysql.md](./db-write-fencing-mysql.md) 为准，不能用表中“最终一致即可”放宽当前玩家资产门禁。

| 特征 | 玩家数据 | Friend / Guild |
|------|----------|----------------|
| 数据归属 | 单实体(一个玩家) | 共享/关系型(多对多) |
| 写入量 | 高频(背包/任务随时变) | 低频(加好友偶尔操作) |
| 一致性要求 | 最终一致即可 | 操作级一致(加好友立即可见) |
| 持久化方式 | Kafka write-behind | 直接写 MySQL |

### 为什么不用 dirty-flag + 定时 flush

dirty-flag 解决的是"写太频繁，需要攒批"的问题。Friend/Guild 每分钟只有几次写入，MySQL 轻松处理，攒批收益为零。反而引入：
- 加好友延迟可见（等 flush 周期）
- 宕机丢关系数据
- 双向写原子性难保证（flush A 成功 B 失败 → 单向好友）

**结论**: dirty-flag 是高频写入的优化手段，不是通用持久化模式。

## 好友上限强制保证 — 方案对比

### 三种方案

| | 容忍软上限 | 预占名额 | 同步硬检查(采用) |
|--|--|--|--|
| 是否超限 | 可能超1-2 | 不超 | **不超** |
| 名额被锁 | 不锁 | 锁(申请未回复=占名额) | **不锁** |
| 用户体验 | 好 | 差(发了申请加不了别人) | **好** |
| 单向好友风险 | 有短暂窗口 | 无 | **无(回滚兜底)** |
| 实现复杂度 | 最低 | 中 | 高 |

### 预占名额的问题
发申请时预占一个好友位 → 对方很久不回复 → 名额被锁 → 影响正常加好友。
设超时释放机制也不理想：发20个申请锁20个名额，体验很差。

### 选择: 同步硬检查
"同意"时用 FOR UPDATE 行锁原子检查 + 写入，代价是多一次事务（低频操作可接受）。

### 实现: 显式容量锁行(2026-09-18 起,就绪门禁已退役)

```sql
-- 事务外(自动提交):按 player_id 升序补齐双方容量行。
-- 必须在事务外:放进事务会让多个请求各持自己刚插入的新行、又都抢同一个接收者行,
-- 形成 insert-intention 死锁。缺行时按 friend 表的权威边数算初值,绝不猜 0。
-- (示意;实现是 COUNT 与 INSERT 两条语句,不是一条 INSERT…SELECT:后者在连接默认 RR 下会对 friend 表
--  加共享 next-key 锁,违反下一节的锁序。created_ms 自 2026-09-20 收尾批起写入,见「容量行回收」。)
-- 〔2026-09-28 更正:补行已由 INSERT IGNORE 改为 ODKU(2026-09-21 数据层死锁审计,正式提交 ff39a13f1),
--   主键重复时直接取 X、不走 S→X 升级;原写法是 INSERT IGNORE INTO friend_capacity …〕
-- 〔2026-09-29 更正:这处 ODKU 的代码先随 9cef7b2ec(09-21 08:52 自动保存)进库;ff39a13f1 对 friend_repo.go
--   只改了注释,它给 friend 补的是拉黑写入 ODKU(insertBlockRowSQL)与 DSN 层 RC。与 handoff §5.6 (b) 一致。〕
INSERT INTO friend_capacity (player_id, friend_count, created_ms)
  VALUES (?, <SELECT COUNT(*) FROM friend WHERE player_id = ?>, <now_ms>)
  ON DUPLICATE KEY UPDATE player_id = player_id;

BEGIN;  -- READ COMMITTED(2026-09-21 起连接池也在 DSN 层设 RC,见 svc/servicecontext.go 的 BuildDSN)
-- ① 容量守卫必须是事务里的第一把锁(见下一节的锁序纪律)
-- 〔2026-09-28 更正:原写法是一条 `WHERE player_id IN (A, B) ORDER BY player_id FOR UPDATE`,真库上被规划成
--   PRIMARY 全索引扫描;现为按 player_id 升序逐行主键点锁(lockCapacityRowSQL),点查顺序即取锁顺序〕
SELECT friend_count FROM friend_capacity WHERE player_id = <较小者> FOR UPDATE;
SELECT friend_count FROM friend_capacity WHERE player_id = <较大者> FOR UPDATE;
-- ② 守卫之后才做判定读,且一律是 FOR UPDATE 当前读:
--    双向拉黑(friend_block)、双向好友边(friend)、申请行(friend_request)、双方 friend_count
-- ③ 写入
UPDATE friend_request SET status=2, updated_ms=? WHERE ...;
INSERT IGNORE INTO friend ... (双向);
-- 每个实际新插入的方向只给该方向的 player_id 加 1;历史单向边不会重复计数
UPDATE friend_capacity SET friend_count=friend_count+1 WHERE player_id=<新边的 player_id>;
COMMIT;
-- 提交后:失效缓存 → S2C 推送(都在事务外;提交之后的失败不得改变方法返回值)
```

- `friend_capacity` 的固定主键行让共享任一玩家的写事务串行化,不依赖
  `COUNT ... FOR UPDATE` 在不同隔离级别下不稳定的 gap-lock 语义
- 应用提交一个 SQL 事务；生产由 TiDB 在底层跨 TiKV Region 保证该事务，不在应用层拆成多库 RPC 或补偿事务
- 低频操作(每天几次),行锁开销可忽略

### 锁序纪律(2026-09-18 新增,**改任何写路径之前必须读完**)

**任何写事务,在拿到容量守卫之前,不得做任何锁定读。** 这是 A 仓 2026-08-11 在真 MySQL 8.4
上压测出 1213 的根因结论:"我只锁了本对玩家的行"这个前提不成立 —— 未命中的锁定读在 RR 下锁的是
该键所在的**间隙**,而间隙是跨玩家对共享的。

- **`AcceptFriend` 的申请行 `FOR UPDATE` 已从守卫之前下移到守卫之后**。原因:新增的 `AddFriend`
  权威事务会先锁双方容量行再碰申请行,与旧顺序正好互为 ABBA —— 同一对玩家"一边接受、一边重发申请"
  就能撞上 1213。这不会把当初修掉的那个 1213 带回来:那次修的是"过早把 status 从 1 改成 2 会在
  `idx_to_player` 前缀上触发 1213",修法是把 **UPDATE** 延后,而 UPDATE 仍在守卫之后。
- **隔离级别固定 READ COMMITTED**。RR 的间隙锁会让"同一玩家并发拉黑 16 个不同目标"这类只碰不同行的
  事务互相挡并成环(A 仓实测必炸,且只在 MySQL 上炸 —— TiDB 没有间隙锁)。前提是
  `binlog_format=ROW`(`deploy/k8s/manifests/infra/mysql.yaml:60` 显式设置)。
- **代价:RC 下同一事务内两次普通 SELECT 可能读到不同结果**,所以"守卫之后的判定读用当前读"不是
  可选优化,是正确性要求。
- **容量守卫行同时是"这一对玩家"的串行化载体**:`AddFriend` / `AcceptFriend` / `RemoveFriend` /
  `Block` 都锁同一对容量行,于是两两互斥。RC 下的探针自己挡不住并发插入,挡住并发的是这把守卫;
  新增写路径时先拿守卫,否则所有"权威判定"会静默退化成 check-then-act。
- **守卫之后的锁定读 / 锁定写一律写成"完整主键的等值点查 / 点更新"**(2026-09-21 新增,真库实证)。
  守卫只串行化"这一对玩家",锁集必须恰好落在这一对的行上;而锁集由执行计划决定。首次真库回归里,
  `(a,b) OR (b,a) ... FOR UPDATE` 被规划成二级覆盖索引全扫描,锁到别的玩家对的二级索引项,与那一对
  "先主键后二级索引"的 `DELETE`(Unblock / 删边)反序,**真死锁 1213**;`IN (...) FOR UPDATE` 被规划成
  PRIMARY 全索引扫描;`OR` 形的取消 pending `UPDATE` 扫全服 pending 行。现已全部拆成主键点查 / 点更新,
  sweep 的批量 `DELETE ... LIMIT` 也改成"候选普通读 + 逐行按主键删"。确定性回归
  `TestLockingStatementsArePrimaryKeyPointLookups` 对生产 SQL 常量做 `EXPLAIN`,改回 OR / IN / 范围即红。
  细节见 `go/friend/internal/data/friend_repo.go` 顶部锁序说明 (6)。

回归证据在 `go/friend/internal/data/friend_guard_lock_order_mysql_test.go`(真 MySQL 门控,
`FRIEND_TEST_MYSQL_DSN`)。**全体 SKIP 时 `go test` 退出码仍是 0**,所以验收必须确认看到 PASS。

### 容量行回收(2026-09-20 收尾批新增,未编译未运行)

〔2026-09-28 更正:标题里的"未编译未运行"已过期 —— 本节代码随 09-21 首次编译与真库回归一并验证(`TestCapacityRowReclaimRacesWithGuardedWrites` 等 8 个并发锁序场景连跑 5 轮 40/40 PASS);09-28 在 5 万玩家的一次性库上 `EXPLAIN ANALYZE` 确认候选读走 `(friend_count, created_ms)` 覆盖索引 `range`、实际读 1000 行即止。〕

`AddFriend` 为了拿守卫会给**任意** target 建一行 `friend_capacity`(friend 没有玩家名册,验证不了 target
是否存在),`Block → Unblock` 反复换目标同理;这张表原先没有 TTL、不在 sweep 范围内,增长可由客户端驱动,
唯一的闸(每分钟配额)在 Redis 故障时按设计 fail-open。现在由 sweep 回收:

- **schema**:`friend_capacity` 加 `created_ms`(本行被(重新)建出、或最近一次 `friend_count` **减少**的
  时刻)与复合索引 `(friend_count, created_ms)`。只建 `created_ms` 单列索引不行 —— 老行绝大多数是有好友的
  真实玩家,`LIMIT` 永远取不满,每轮都会扫完全部老行。`created_ms = 0` 的存量行是**安全的**(与
  `friend_request.updated_ms` 相反):零好友行被回收后,ensure 按权威边数重建。
- **SQL 形状(防 ABBA 的关键,不许改成一条批量 DELETE)**:候选用普通读
  `SELECT player_id ... WHERE friend_count = 0 AND created_ms < ? LIMIT ?`,再**逐行、自动提交、按主键**
  `DELETE ... WHERE player_id = ? AND friend_count = 0 AND created_ms < ?`(重复的两个条件是提交点复核)。
  批量 `DELETE ... LIMIT` 会在一个语句事务里按二级索引序锁多行守卫行,与写事务"按 player_id 升序"的取锁
  顺序不同,可以成环;逐行删时回收任一时刻至多持一把守卫锁、且持锁时不再等别的锁,不可能处在等待环里。
- **与"缺行 fail-closed"的配合**:守卫缺行现在有一个预期内的来源(回收插在 ensure 与守卫之间,或在守卫
  `FOR UPDATE` 正等着这行时把它删掉)。写事务的外层骨架收成一份 `runGuardedWrite`:缺行(包内哨兵
  `errCapacityRowsMissing`)时回到事务外重新 ensure 再跑,上限 3 遍 —— 每行至多被回收一次(重建的行
  `created_ms` 是当前时刻,DELETE 在提交点复核它),一次写至多两行,所以第三遍必过;三遍仍缺行才是
  不变量破裂,照旧 fail-closed(`ErrStorage`)。缺行只可能出现在事务的第一条语句,重跑没有副作用。
- **回收带来的两条新约束**(评审轮推演出来的,前一条未在真库复现〔2026-09-28 更正:前一条已于 2026-09-21 在真库复现,见下〕):
  1. 事务外的 ensure 可能吃 1213 —— 一方对某条主键记录持 X(回收的 DELETE,或别的事务的守卫),至少两个
     `INSERT IGNORE` 同时排队等它的 S,X 释放后同时拿到 S 又都要升 X。ensure 因此对每个玩家的
     COUNT + INSERT 做有上限的 1213 重试(自动提交、幂等,重试安全)。事务 body 里的 1213 仍不重试。
     〔2026-09-28 更正:① 09-21 真库回归**复现**了这个环(WARN `ensure 容量行撞上 1213 … attempt=1/3`,被重试吸收,
     见 `docs/ops/incident-friend-lock-order-deadlock-2026-09-21.md` §6.3);② 补行随后已改为
     `INSERT … ON DUPLICATE KEY UPDATE player_id = player_id`(`ensureCapacityRowSQL`,数据层死锁审计,正式提交 `ff39a13f1`〔2026-09-29 更正:代码先随 `9cef7b2ec` 进库,`ff39a13f1` 对这处只补了注释;DSN 层 RC 与拉黑写入 ODKU 才是 `ff39a13f1` 新增的〕):
     主键重复时直接取 X,从根上消掉 S→X 升级;连接池同时在 DSN 层设 RC,自动提交语句不再拿 next-key 锁。
     上面的有限重试保留,作为 InnoDB 固有残余环的兜底。〕
  2. ensure 的 COUNT 与 INSERT 不原子:COUNT 读到 1 → `RemoveFriend` 提交(count→0)→ 回收删掉这行
     老行 → INSERT 用陈旧的 1 建行,`friend_count` 从此**永久偏大 1**且无自愈。所以
     `deleteFriendEdges` 减计数时一并刷新 `created_ms`,让刚减过计数的行在一个保留期内不可回收。
- **配置与观测**:复用 `Friend.Sweep` 的 Mode / RetentionDays / BatchLimit,没有新增配置键;新 Gauge
  `friend_sweep_idle_capacity_rows{mode}`。默认 `report_only` 同样只数不删。
- **多副本按片分工(2026-11-11,[消除单节点总纲](no-single-node-horizontal-scaling-20261001.md) §9)**:终态申请清理与
  容量行回收的候选读都只取本副本负责的片。片号 = 玩家 id % 64(`friend_request` 按发起方 `from_player_id`,
  `friend_capacity` 按 `player_id`),归属键前缀 `friend-sweep`,由 etcd 里本 zone 注册的 stable friend 副本按最高随机
  权重哈希分(`shared/workshard`,与 guild / trade 终态清理、player_inbox 对账同法)。片条件在 `LIMIT` 之前,每个副本
  一轮各删自己片里的一批,清理吞吐随副本数增长;以前每个副本读同一批候选、抢同一批行,加副本只多出重复读和空删。
  - 分工只省重复劳动,不承担正确性:逐行点锁加 `WHERE` 复核不变;成员表变化的几秒里同一片可能两个副本都删
    (后到的删到 0 行),或一片一轮没人删(终态行多留一轮)。
  - 「`updated_ms` 为 0 就拒删」的保险不分片:它判的是全表有没有写路径漏写,任一片出现这种行,所有副本都不删。
  - 两个行数 Gauge 因此是**本副本负责的片**的读数,看全服积压要对各副本求和。新 Gauge `friend_sweep_owned_shards`
    是本副本上一轮负责的片数,全部 stable 副本加起来应为 64;canary 不跑清理,不进成员表。
  - 成员表还没读到或连续 30 秒读不到时,本副本做全部片(宁可重复,不让片没人清);成员表里有别的副本、本副本还没
    注册完时,本副本一片都不做。
- **存量库注意**:`go/schemamigrate` 对已存在的表只 `ADD COLUMN`、不补建索引(只出 warning)。friend 库
  从未上线,全新空库随 `CREATE TABLE` 建出索引;真遇到存量表要手工 `ADD INDEX`,否则候选读是全表扫。

### 拉黑表 `friend_block`(2026-09-18 新增)

单向拉黑,主键 `(player_id, blocked_player_id)`,反向索引 `blocked_player_id`(判"对方是否拉黑了我")。
与 `friend` 分表而不是在边上加 flag:拉黑关系是单向的,且被拉黑的人**通常不是**好友,塞进好友边就
无处存放。`Block` 在同一把容量守卫内两个方向各删一次好友边,并**按 `RowsAffected` 给对应的
`friend_count` 减 1** —— 漏减就是计数上漂、玩家永远加不满好友且零报错。

### 存量容量回填门禁 —— **已退役(2026-09-18)**

> `friend_capacity_backfill_v1` 这道 durable readiness gate **已随 friend 移植退役**,
> 代码里的 `RequireFriendCapacityReady` 及其三个调用点、启动期拒启探测全部删除。
> 完整裁定、四条理由与代价见 **[D-10 修订(2026-09-18)](./xuanming-port-decisions-20260910.md)**。
> 一句话:它查的 `guild_schema_migration` 按 D-14 第 8 条留在旧共享库 `mmorpg`,而 friend 现在断言
> 自己只连 `mmorpg_friend` —— 这条查询在任何合法配置下都不可能命中,是可证明的死代码;
> 而它要挡的"半迁移"风险在由 `schemamigrate` 从基线建全、没有任何历史边的新库里结构性不存在。

下面这段是**退役前**的形态,保留以便理解当时为什么需要它:

> MySQL DDL 会隐式提交,因此 `friend_capacity` 表存在不代表历史 `friend` 已回填。
> 迁移先持久化 `friend_capacity_backfill_v1=pending`,再在一个事务里完成:① 现有容量归零;
> ② 按 `friend.player_id` 权威边数重算;③ gate 更新为 `ready`。任一步中止都会回滚容量 DML,
> gate 保持 pending;Friend 服务在对外注册前以及每个容量写事务内都检查 gate,缺失或 pending 直接拒绝。
> 部署顺序必须是:停止所有旧版 Friend 写实例 → 完整执行迁移脚本并确认 gate 为 `ready` → 启动新版 Friend。

**退役后仍然有效的 D-10 实质不变量(一条都没动)**:

1. `friend_capacity` 的显式计数行是好友数硬上限;所有写 friend 边的路径都在同一把容量锁里,
   按 `RowsAffected` 增减 `friend_count`。
2. **缺容量行时按 `friend` 表的权威边数建行,绝不猜 0** —— 猜 0 等于凭空发一整份好友名额。
3. 锁序纪律(见上一节;相对 D-10 原文的唯一变化是申请行锁下移到守卫之后,已在 D-10 修订里记录)。
4. versioned cache generation + Lua CAS,写路径提交后失效缓存。

**残留**:旧共享库 `mmorpg` 里的 friend 三张表不再有任何写者,成为孤儿;已初始化的存量卷 / PVC 里
它们仍然存在(initdb 只在空卷执行),清理需要人工 DDL。若将来真要把存量边导进 `mmorpg_friend`,
**必须先重新设计一次带 durable 标记的回填门禁**,不能直接跑导入。

### 错误处理

好友数上限全域只有 `ErrSenderFriendsFull` / `ErrAcceptorFriendsFull` **一对**哨兵
(Sender = 申请发起方,Acceptor = 接收方),但它们**按 RPC 分别映射**成相反的 tip 码 ——
`AddFriend` 的调用者是 Sender,`AcceptFriend` 的调用者是 Acceptor:

| 哨兵 | AddFriend(me=Sender) | AcceptFriend(me=Acceptor) |
|---|---|---|
| `ErrSenderFriendsFull` | 「你的好友已满」 | 「对方好友已满」 |
| `ErrAcceptorFriendsFull` | 「对方好友已满」 | 「你的好友已满」 |

把其中一条 switch 照抄到另一条路径上会得到**正好相反**的文案,而编译器与单测都看不出来。
映射表的唯一事实源在 `go/friend/internal/data/friend_repo.go:28-37`。

拉黑 `ErrBlocked` **刻意不区分方向**:告诉申请人"是对方拉黑了你"等于把别人的拉黑设置泄露给他。

## 全球同服与扩容边界

当前采用全服共享 TiDB 事务域，底层按 Region 分布。原文“按玩家独立分库，再用两次 RPC + Kafka 补偿建双边”已被确认的 TiDB 路线取代；该方案不能保持当前要求的双边原子性、双方硬上限和立即可见性，不再作为未来默认实现。

原 Go 仓（Pandora 仓 `luyuan-go/xuanming-server`）的对应实现是 `services/social/friend/internal/data/friend_repo.go:353` 的 `MySQLFriendRepo.AcceptRequest`。其 `friend-distributed-scaling.md` 前半为历史待决提案，后续 TiDB 决定、`deploy/tidb-init/01-social-tidb.sql` 与实际 `friend-dev-tidb.yaml` 配置才反映后来的路线。不能只读前半段就移植 Kafka 软上限方案。

| 不变量 | 原 Go 实现 | 当前 C++/Go 与 Java 实现 |
|---|---|---|
| 同对关系写互斥、同玩家容量不超限 | pair 守卫 → 升序 player 守卫 → 业务行 | 双方容量行升序守卫同时承担两项职责；不重复增加 pair 表 |
| 接收者授权与迟到请求隔离 | 按 request_id 定位、锁内复核目标和状态；重发轮换 ID | 同一契约；非唯一索引遇重复 ID 失败关闭，旧零 ID 在守卫内安全补号 |
| 接受的提交点 | 申请状态、双边、反向 pending 在同一 SQL 事务 | 同一 SQL 事务另同步双方显式容量；只按实际新增边计数 |
| 重复接受与删除/拉黑后迟到重放 | 终态不重复建边 | 同代次已接受返回成功且无变化，不能复活已删除的关系；重发后旧 ID 拒绝 |
| 跨副本可见性 | 共享 SQL 权威 | 两版关系与申请列表直接 SQL；另一副本或另一地区的缓存不参与决定 |

两版已实现上述事务边界，并具有生产 TiDB 后端/会话门禁；这不是当前真实双区域部署或故障验收的通过声明。Go 新增的 `TestTiDBFriendReplicas_*` 和 Java `FriendReplicasTiDBTest` 使用独立连接池核验共享 TiDB 双副本契约，当前未运行。它们也不代替真实跨区网络、法定多数、历史恢复和归属围栏演练；容量仍须用真实负载与拓扑另验。

## Online/Offline 状态

### 问题
好友上下线频繁，200好友 x 10K登录/秒 = 2M推送/秒，push 模式开销太大。

### 方案: 读契约 key `player:session:{id}` 的 Pull Model(2026-09-18 改)

> ⚠ **原方案里的 `friend:online:{playerID}` + 心跳续期那一套从未实现过**,已整套删除。
> 它的唯一写者是 `NotifyOnline` / `NotifyOffline` 两个 rpc,而这两个 rpc 在全仓非生成代码里
> **零调用方** —— 也就是说那个键从来没有人写过,`GetFriendList` 里的 `is_online` 恒为 false,
> 而且全程零报错。删掉它比留一个"看起来有、其实没有"的机制更安全。
> 顺带:这两个 rpc 是 gate→friend 的东西向调用,按 D-9 也**不能**跟着服务级的 `ClientProtocol`
> 开关对客户端开放(否则任何客户端可声明任意玩家在线),所以它们随协议一起删。

**存储(不是 friend 的,friend 只读)**:

```
Redis Key: player:session:{<playerID>} -> proto PlayerSession(含 State / GateId / SessionId / last_active_ts)
写者: login / player_locator / gate
```

这是**跨运行时契约 key**(契约 §4),只能经 `SharedRedis` 读,friend 不许给它加自己的 hash tag 或
版本前缀 —— 改了键名就读不到别人写的值,而且全程零报错(GET 未命中在业务上长得像"玩家离线")。

**查询 (Pull)**:

```
GetFriendList / RecommendFriends
  -> 取好友(候选)列表
  -> SharedRedis MGET player:session:{<id>} ...(按 ListReadHardLimit 分批)
  -> proto.Unmarshal(PlayerSession);只有 State == SESSION_STATE_ONLINE 算在线
  -> last_active_ts 填 last_active_ms
```

实现在 `go/friend/internal/data/session_reader.go`(`BatchOnlineStatus` :104 / `FillOnlineStatus` :152)。

**失败语义:降级为"全部离线",不让好友列表整个失败。** 在线状态是展示态,为它让整个面板打不开不划算;
代价是"好友其实在线却显示离线"。这不是静默降级 —— 每个受影响的玩家都会计
`friend_online_lookup_total{outcome="error"}` 并打限流日志(AGENTS §11.3)。
〔2026-09-28 更正(以代码为准,Codex 同日「四类组队邀请与在线目录」):这条降级现在**只对推荐**成立。
`GetFriendList` 的在线状态开始控制组队邀请按钮,改调带错误的 `BatchOnlineStatus`:Redis 读取 / 会话解码 /
身份不符 / 缺读取器等故障一律回既有 `ErrStorage`,不再成功返回"全部离线"(否则客户端会误把全员标离线并禁邀);
会话不存在或非 ONLINE 仍正常显示离线。`RecommendFriends` 的普通推荐继续用 `FillOnlineStatus` 按条目降级。
见 `go/friend/internal/data/session_reader.go` 与 `internal/logic/friend_logic.go` 的 `SessionStore` 注释。〕

⚠ 一条容易写错的:**MGET 的返回长度与入参长度不等时必须整批判离线**,不能按下标取值 ——
错位会把 A 的在线状态贴到 B 身上,那比"全部离线"严重得多。

**在线状态不进关系权威记录或列表缓存**：`is_online` / `last_active_ms` 每次请求现读。当前好友列表本身也已直接读 SQL，历史 `friend:{f:<pid>}:list:v3` 不能用于返回权限关系。

### 为什么不用 Push
| | Pull | Push |
|--|------|------|
| 登录开销 | 0(会话键本来就有人写) | 200次通知(每个好友) |
| 10K并发登录 | 10K ops(还是别人的) | 2M ops + 跨zone路由 |
| 实现复杂度 | 极低 | 需要知道每个好友的gate，跨zone推送 |
| 实时性 | 打开好友列表时刷新 | 实时 |

**结论**: 游戏好友不需要毫秒级实时，打开好友面板时刷新即可。"你的好友 XXX 上线了"这类登录提示属于
presence 订阅层,需要先有订阅关系与投递缓冲,是**独立立项**,不做在 friend 里(见
[friend-port-20260918.md](./friend-port-20260918.md) §5 不做项第 4 条)。

> 原文这里写"可以在 NotifyOnline 中额外查好友列表并通过 Kafka 推送" —— `NotifyOnline` 已随本次移植
> 删除,这条出路不再存在。

### 与 S2C 推送的分工(2026-09-18 新增)

friend 现在**有**一条 S2C 推送通道,但它与在线状态无关,只做两件事:
`AddFriend` 成功 → 推 `REQUEST_RECEIVED` 给 target;`AcceptFriend` 成功 → 推 `REQUEST_ACCEPTED`
给原申请人。Reject / Remove / Block / Unblock 都不推。

投递语义是 **at-most-once**(`kafkautil.PushToPlayer` → `gate-cmd_g<N>` → gate → TCP,无重试、
无回执、无离线补推),所以事件体只带 `reason + by_player_id + ts_ms`:**推送只是"去拉"的触发信号**,
客户端收到后必须去拉 `GetPendingRequests` / `GetFriendList`。推送只在 MySQL 提交之后、事务之外发,
失败只打日志 + 计指标,**绝不影响 RPC 结果**(`internal/logic/push.go` 里所有函数都不返回 error,
从签名上堵死"顺手 return err")。

## 2026-10-21 原会话归属与角色交易互锁（源码候选，未运行）

角色过户后，好友入口不能只保留会话 player_id。客户端会话先经原方法白名单，再用 `shared/roleidentity.CaptureSession` 取 gate 签名原件里的原账号（2026-11-05 起不再读 login Redis，见 [gate 在线身份](gate-online-identity.md)）；`SessionDetails.owner_revision=9` 是发出时原件，零值拒绝，禁止从当前 SQL 归属补造。捕获的原账号/角色/修订显式随 context 传到业务与 Repo；十个客户端业务入口缺捕获原件均拒绝。纯逻辑测试显式注入原件，不能作为真实身份校验证据。

`AccountRoleSchema` 显式声明与好友库同一 TiDB 集群的全局目录；启动时验证强读悲观会话与 account_role 接缝。好友服务不持有 login Redis 连接；SharedRedis 仅在线投影和摘要用途。

绑定 Repo 的容量补建、最终守卫写、Unblock 单写及全部客户端权威读，均在同一个 SQL 事务首锁 account_role（P）复核原账号原字节、原 owner_revision 与未冻结；涉及双方时先按 uint64 玩家号升序锁 P，再沿用原容量守卫与完整主键关系锁。存在的冻结目标也不能修改关系；目标缺行保留原好友语义。容量补建仍为独立短事务，随后最终写必须重新验证原件，预检成功不能替代提交授权。过户前已完成的合法容量补建可能保留，关系写拒绝后由既有 sweep 回收。账号过户、同账号 ABA、交易冻结和缺原件均 fail-closed。Go 仍保留完整 uint64 修订；Java native 明确只接受 1..Long.MAX_VALUE，高半区拒绝而不截断。

好友/申请/黑名单及推荐关系 SQL 的 P 锁保持到行读取结束，读事务以回滚释放锁；推荐随机范围读在下一条候选查询前释放，避免同请求跨连接等待自己的 P。只读 Redis 的在线目录受相同受理验证。后台 sweep 不带客户端身份，使用单独命名的系统事务入口，维持原清理语义；未配置目录的旧独立仓储构造器只接受无客户端原件的系统/夹具调用，捕获原件不能静默走该路径。

新增接口、miniredis 指定 DB、真实 TiDB 双池源码回归覆盖原 gate 修订/账号保留、缺原件/旧连接/旧登录态拒绝、所有读写在过户/ABA/冻结后的零关系与容量副作用、原会话正常关系操作、被冻结目标拒写和 uint64 最大值。真库复用 FRIEND_TEST_TIDB_DSN 与 FRIEND_REQUIRE_TIDB_TESTS 门控，只新增随机角色目录库并清理自己的目录输入，不改既有两份在途 TiDB 测试。本批没有运行 gofmt、Go build/test、真库或双区验收；静态检查不等同编译或运行证据。