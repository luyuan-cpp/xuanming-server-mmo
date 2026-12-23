# 跨 Zone 传送 / 归属交接 失败场景测试 Runbook

> **2026-10-30**:玩家存盘改成 scene 直接提交 `player_store`([player-save-direct-commit.md](../design/player-save-direct-commit.md))。文中这些内容不再适用:`[SavePlayer] … topic=db_task_zone_*` 的日志与 topic 核对、`sql_barrier_waited/expired`、`Kafka 暂停` 类注入、`home_zone_unknown` / `owner_epoch_unknown` / `owner_counter_behind` 计数、`handoff` hash 里 `handoff_fence` 之外的字段。交接、废黜、改派的判定表和场景仍然有效,观测点换成 go/db 的 `player_store_*` 指标和 scene 的 `[PlayerStore]` 日志。

> **状态**: v2 — 2026-09-20(整篇重写,v1 的四个场景全部作废,见 §0);v2.2 — 2026-09-21 补 S3L1-1 第二层出口的观测点与场景 B3(见 Changelog);v2.4 — 2026-09-21 补 Z1 修复 / 断线释放标记 A′ / GO-5 的观测点与场景 Z、R,并按 A′ 改写 §3.3 / §3.4 / B2 / C1 / C2 / D2 / F3 的期望(代码已落码,C++ 未重新编译、Go 未编译,均未测试;设计文档 §12.6.10 / §12.7);**v2.5 — 2026-09-29 补冻结硬上限 + 晚发闸 +「标记已发出」统一收口(D-2 的修复)、EnterScene 应答关联号、gRPC 失败回调、CPP-2 gate 侧进场转发补发、GO-6 推迟摘除的观测点与场景 H / SE / E2,并改写 §2.3 / §2.4 / §3.2 K-SM / §3.3 / B1 / F3 / §5 / §6 / §7(代码 2026-09-28 已进 main,**全部未编译、未测试;本版同样是静态编写、未实跑**,见 Changelog)**;v2.5 修订 — 2026-09-29 按 HEAD `a812187e8` 复核:GO-2 已进 main(未编译),取证改为单条原子 EVAL、新增第 5 个收口点与 3 个计数,B3 在 HEAD 上记 SKIP;CPP-2 之后 G7 的第二种形态在场景 A / E / E2 同步改写;v2.5 表格去掉行号(见 Changelog);**v2.6 — 2026-10-08(2026-10-01 起稿,当次撰写中途中断;10-08 按合并远端之后的 HEAD 复核补完)GO-2 根治(owner_epoch 严格单调:回滚再 INCR + 回滚回执 + 转写标记 + 源端原子取证)落码完成后的复核与 B3 重写:按 HEAD 逐条核对 GO-2 相关的日志原文 / 计数名 / outcome / site,场景 B3 重写为 B3a(回滚执行了 → 源端凭回执采纳解冻)/ B3b(回滚没执行 → 已放行销毁 + 踢线)/ B3c(unpause 后的迟到投递)/ B3d(凭标记的迟到回滚:所凭标记已不在 → `marker_gone`,一个字节不动),新增 H1c(取证脚本被 Redis 整体拒绝 → 不解冻),补 GO-2 专属验收点与已登记的偏离 / 残余 GR-1–GR-11,§7 结果表同步(GO-2 代码已全部在 main:c6ba557e4 / a812187e8 / 11973ad27 / e43074ae4 / b307403dd / 1d831acb5;其后 d970a050f 与 2026-10-08 的远端合并 4433668d52 / b0f0760ac0 碰到的落点已一并按当前代码核对,**均未编译、未测试;本版同样是静态编写、未实跑**,见 Changelog)**;**v2.7 — 2026-10-09 补 CPP-3 疏散 / 排空改派待确认表的观测点、场景 V 与缺口 RC-1 – RC-16(代码已进 main,未编译、未测试;设计文档「CPP-3 疏散 / 排空改派的待确认表」一节)**;**v2.8 — 2026-10-13 按日志英文化(`946ffd216d`)同步文中引用的 scene_manager / gate / login / robot 日志原文(只改引用,不改场景与判据)**;**v2.9 — 2026-10-20 补记 10-18 两次未登记的正文改动,回填验证状态,并给场景 Z 补一条新出口的观测点(见 Changelog)。故障场景至今仍一个都没实跑过**;**v3.0 — 2026-10-23 补交接 SQL 屏障三个计数与日志、GO-3 同号重启接管、gate 34 来源栅栏、CL-C1 入场拒绝码与交接放行分母计数的观测点,新增场景 G3(代码未编译;本版同样静态编写、未实跑,见 Changelog)**;**v3.1 — 2026-10-24 按 GO-3 复核订正判定与屏障起点、场景 G3 改名 RS,补 C++ Prometheus 出口与 `owner_replaced_recheck_total`,观测缺口 G1 / G2 / G3 / G6 关闭(代码未编译;本版同样静态编写、未实跑)**;**v3.2 — 2026-10-30 补无资格持有者带围栏撤销(`location-release-binding.md` §17)的指标、日志与场景 UQ(代码未编译;本版同样静态编写、未实跑)**;**v3.3 — 2026-11-05 补死节点收尾任务落 Redis(R1)后的两个指标、两条告警与 `[ReentryBarrier] Dead node cleanup …` 日志(代码与规则均未编译、未校验;本版同样静态编写、未实跑)**;**v3.5 — 2026-11-10 死节点收尾观测点按 zone 任务表与 R1-I5 订正(未编译、未校验;静态编写、未实跑)**
> **⚠ 静态编写声明**: 本文依据 2026-09-20 的 `main`(`21474af9b`)**只读代码**写成。它描述的链路(跨 zone 场景传送阶段 1/2/3 + 同 zone 跨节点换图 + 单节点硬崩接管)**尚未编译、尚未实跑**(`docs/design/cross-zone-scene-travel.md` §11 / §11.4)。文中每条日志原文、键名、指标名、错误码都逐字 grep 核对过,但**注入手法的时序、期望现象的先后**是从代码推出来的,没有一条被执行验证过。**首次执行的人发现与实际不符处,应回改本文**(并在 Changelog 记一笔),不要照着错的文档去"修"代码。凡标了「拿不准」的地方,就是首跑时最该记录实际现象的地方。
> **范围**: 归属交接链(`StartTravelHandoff → 冻结 → 存盘 → BeginTravelHandoff 写 handoff 标记 → scene_manager.EnterScene → 放行销毁 / 未成解冻`)与属主接管(`playerLocationOwnerDead`)的失败场景 SOP。设计参考 `docs/design/cross-zone-scene-travel.md` §4 / §6 / §7 / §10.3 / §11,以及 `docs/design/scene-owner-reentry-barrier.md`。
> **执行环境**: 本地双 zone(`dev_tools.ps1 -Command dev-start-zones -Zones 1,2`,共享同一个 docker `redis` / `kafka`)。K8s 双 zone 的对应手法见 §3.5,**未逐条核对**。
> **执行频率**: 归属交接链 / scene_manager 换手门 / owner_epoch 相关代码改动后 + 每个版本上线前。首次执行是**校准轮**:目的是把本文改对,不是给版本放行。
> **执行者**: 按 `AGENTS.md` §10.1,构建与运行由 Gemini / 人执行;Claude 只维护本文。
> **目标**: 场景 A–F 的「通过标准」全部满足;§6 列出的「当前预期失败 / 待修」项**不计入通过**,但每次都要如实记录现象。

---

## 0. 历史:v1 测的东西已经不存在,不要把它补回来

v1(2026-05-19)测的是「跨 zone 三件套」:`PlayerFrozenComp` + Kafka `player_migrate` / `player_migrate_ack` 事件 + `[CrossZoneReaper]` 超时重发,现场靠 `metric=migration_start / migration_done / reaper_failed` 日志与 Redis 键 `player_migration:{P}` 判断。

**这条搬数据链已在阶段 3 整条删除**(设计文档 §11.3,决策 CZ-1):`HandleCrossZoneTransfer / HandlePlayerMigration / HandlePlayerMigrationAck`、`cross_zone_reaper.{h,cpp}`、`kafka/system/kafka.{h,cpp}`、`main.cpp` 的两个 topic 订阅与 reaper 启停全部删掉了。源码里现在只剩注释提到它们(`cpp/nodes/scene/main.cpp:258-265`、`player_frozen_comp.h:25`;*2026-10-20:行号已漂到 `main.cpp:342` 一带与 `player_frozen_comp.h:30`,按注释里的 `player_migrate` grep 即可*)。照 v1 跑,四个场景必然全失败——**那不是回归,是被测对象没了**。

- ❌ **不要恢复 reaper / `player_migrate` 订阅 / `player_migration:*` 键**。它被删的原因:摸底证实是运行期死代码(全仓无人触发),且与「数据不搬家、按 home_zone 落库」(CZ-1 / CZ-2)冲突。
- 现在「冻结了谁来解」的答案:EnterScene 应答 + 两道 30s 看门狗(存盘看门狗 / 应答看门狗)+ 按 `owner_epoch` 核实去留(`ResolveTravelOutcome`)+「退出优先」+(v2.5)70s 冻结硬上限(`EnforceTravelFreezeCaps`)。不需要 reaper。
- 唯一留下来的是 `PlayerFrozenComp` 本身与约 20 处业务拦写闸(`IsCrossZoneFrozen()`),传送链复用同一道闸。
- broker 上残留的 consumer group `scene-cross-zone-{nodeId}`、topic `player_migrate(_ack)`、Redis 的 `player_migration:*`(TTL 120s)无害,不用清。

v1 原文在 git 历史里(`git log -- docs/ops/cross-zone-failure-test-runbook.md`),需要对照时去那里看,不要贴回本文。

---

## 1. 机制速记(只列和"怎么看现象"有关的)

```
客户端 TravelToZone{B} ─▶ scene(A) RequestZoneTravel(CZ-6 校验,拒绝 = 同步回 tip,不改状态)
  StartTravelHandoff:挂 PlayerTravelHandoffComp + PlayerFrozenComp ─▶ SavePlayer
     └ 存盘看门狗 30s:存盘一直不落地 → AbortTravelHandoff("handoff save did not land in time")
  存盘落地 ─▶ BeginTravelHandoff ─▶ PublishAndEnterTravel:SET player:{<P>}:handoff "{epoch}:{ms}" EX 300,成功才发 EnterScene
     └ 应答看门狗 30s:应答没到 → ResolveTravelOutcome(一条原子取证 EVAL:先删本族标记,再读 owner_epoch + location)
     └ 核实没有结果(Redis 断着 / 报错 / 应答丢了)→ 保持冻结,1s 冻结扫描重做,到 70s 冻结上限为止(2026-12-22 起)
  scene_manager.EnterScene(ZoneId=B):换手门(标记.epoch == 当前 owner_epoch)→ Lua 原子「CAS + INCR epoch + 写 location(等待落点)」
     → Kafka RedirectToGateEvent → gate(A) → 客户端 msg 124
  应答带 Redirect ─▶ scene(A) 不存盘销毁实体("travel_redirect")
  应答是错误 / 超时 ─▶ ResolveTravelOutcome(同上,一条原子取证 EVAL):epoch 没变 → 解冻 + tip;
       epoch 变了 → 已被放行 → 销毁;其中跨 zone、证据是失败应答 / 无应答、玩家不在退出中、location 恰是本次交接的
       等待落点时,销毁之前先发 tip 3027 + 踢线 34([ZoneTravel][ClientReset],设计文档 §12.5.6)
       (GO-2)epoch 变了但 location 带着本次标记原文的回滚回执、指回本节点 = 路由失败后被单调回滚回来
       → 采纳回滚后的 epoch(E+2)、解冻、强制存盘一次([ZoneTravel][RollbackAdopt]);回执对上而交叉校验不过 → 按「标记已发出」收口
       epoch 变了、没有本次回执、location 却指回本节点 → 不解冻,仍按「已被放行」销毁(returned_after_grant)
  (GO-2)scene_manager 推重定向 / 路由(Kafka)失败 → 单调回滚:location 退回本次之前的值,铸造过的 epoch 再 INCR 一格
       (E+1 → E+2,不退回 E);凭标记铸造的回滚要求所凭标记原样还在(不在就一个字节不动,outcome=marker_gone),
       并在同一段 Lua 里把回滚回执写进 location、把标记转写成 "E+2:<同一 ms>"
  (v2.5)冻结硬上限,按单调时钟从冻结那一刻起算:冻结满 70s 仍无结论(1s 扫描,最迟约 71s)
       → SET 没发出:同样不解冻(交接资格的撤销没确认);有未落定的存盘先等它落定,然后 tip + 踢线 34 + 不存盘销毁
         ([handoff_revocation_unconfirmed_at_freeze_cap] … destroyed without persisting,应恒不出现;2026-12-05 起这样写,
         原来的 [ZoneTravel][FreezeCap] action=unfreeze 现行代码不再打)
       → SET 已发出:tip + 踢线 34 + 不存盘销毁([ZoneTravel][MarkSentDestroy] site=travel_freeze_cap)
     35s 晚发闸:存盘晚于 35s 才落地 → 不写标记、解冻;SET 的 OK 晚于 35s 才到 → 不发 EnterScene、按「标记已发出」收口
     SET 已 OK 之后发现没有 gate 会话 / 没有 scene_manager → 同样按「标记已发出」收口(不再解冻)
客户端跟随 124 → gate(B) → login(B) → scene_manager(第二条腿,再铸造一次)→ scene(B) 从共享 Redis 载入
```

三个事实决定了本文的观测方式:

1. **去留只由 `owner_epoch` 变没变裁决**。应答丢了、超时了、失败了,都不能证明"没被放行"。*(GO-2 起的唯一补充:epoch 变了、但 location 带着本次标记原文的回滚回执并指回本节点,判为"被回滚回本节点",采纳新 epoch 并解冻;判定表在设计文档 §13.7 —— 代码 / proto / yaml 注释里写的"§12.8"指的就是这一节,设计文档的 §12.8 只是指向 §13.7 的编号占位。下文凡写"判定表 Bn",都是指这张表的行号,与本文的场景编号 B1 / B2 / B3 无关)*
2. **标记由 scene 写、由 scene 撤**;scene_manager 只比对、从不删除。放行之后标记原样留到 TTL(此时它的 epoch 已落后于当前值,无害)。*GO-2 起 scene_manager 多了**唯一一处写**:推路由 / 重定向失败、回滚一次凭标记的铸造时,在回滚 Lua 里把原标记 `"E:<ms>"` 转写成 `"E+2:<同一 ms>"`(EX 300,只在原标记原样还在时写;`go/shared/ownerepoch/ownerepoch.go` 包注释)。所以"handoff 键的 epoch 比写它的源 scene 缓存的 epoch 大 2、毫秒后缀没变"是回滚之后、源端取证之前的**正常中间态**;源端取证脚本按毫秒后缀把它连同原标记一起删掉。* *v2.4 起(设计文档 §12.6)还有两个 scene 侧读写方*:干净退出收敛后源 scene 写一份**断线释放标记** `"E:<ms>"`(A1′,E == 当前 owner_epoch,EX 300);任何节点**新载入**玩家之前先核 owner_epoch 再删 ≤ 本次路由 epoch 的标记(A2′)。所以"玩家退出后 handoff 键仍在、且 epoch 等于当前 owner_epoch"是 v2.4 起的**正常现象**,下一次载入会把它清掉。
3. **交接发起(标记已写,`requestedAtMs != 0`)之后,源节点不再存盘**(`[SavePlayer] skip: …`)。所以交接链上不应该出现 `stale_owner_write_rejected`。

---

## 2. 可观测点总表

行号是 2026-09-20 `main` 的位置,会漂;字符串本身是逐字核对过的,改了日志文案的人请同步改这里。

### 2.1 Redis 键

| 键 | 值 | 谁写 | 出处 |
|---|---|---|---|
| `player:{P}:owner_epoch` | 十进制整数;只经 scene_manager 的 `INCR` 前进,**只升不降**:铸造 +1;GO-2 起路由 / 重定向失败的回滚也是 `INCR`(再 +1,不退回旧值)。键缺失时只按已记录的值补种(scene_manager 按 location 记录值 `SETNX`,C++ guard 存盘按缓存值)| scene_manager | `go/shared/ownerepoch/ownerepoch.go` `OwnerEpochKey` 与包注释、`player_ownership_comp.h` `OwnerEpochRedisKey`(v2.6 起按名字引用,行号会漂)|
| `player:{<P>}:handoff` | `"{epoch}:{saved_at_ms}"`,`EX 300` | 写:源 scene(C++)的交接 / 疏散改派(GO-2 起改为 owner_epoch 条件写,epoch 已变就不写)/ **A1′ 断线释放标记**(v2.4)/ ~~A2′ 放弃载入时的补写(`site=inherit_rewrite`)~~(2026-12-07 退役)/ **改派踢线前的凭证兜底补写**(v2.7,`site=relocate_refresh`;已有同代标记、本节点有该玩家实体或载入在途、身份未确认、dev 旁路开着时都不写);**GO-2 起 scene_manager 的回滚 Lua 转写**(`"E:<ms>"` → `"E+2:<同一 ms>"`,只在原标记原样还在时写)。删:撤回(按标记原文条件删)、`ResolveTravelOutcome` 的取证脚本(GO-2:只删毫秒后缀等于本次交接 `requestedAtMs` 的那一族,原标记与转写标记都算;别人的标记不删)、**新载入节点的入场登记**(v2.4 起是 A2′;2026-10-23 起改由 `kRegisterFenceLua` 登记时原子删,A2′ 只读确认)。scene_manager 从不删 | `ownerepoch.go` `HandoffKey` / `HandoffTTL`、`player_ownership_comp.h` `HandoffRedisKey` / `kHandoffMarkTtlSec`、`handoff_sql_barrier.h`(`kReleaseMarkLua` / `kCredentialMarkLua` / `kPublishMarkDirectLua` / `kRegisterFenceLua` / `kConfirmFenceLua`;*2026-12-07 删掉 `exit_release_mark.h` 的别名 `kLuaWriteIfOwnerEpoch`*)、`owner_epoch.go` `luaRollbackPlayerPlacement`、`handoff_sql_barrier.h` `kJudgeOutcomeLua`(*2026-12-08 删掉 `player_lifecycle.h` 的别名 `travel_outcome::kLuaJudgeTravelOutcome`*) |
| `player:{P}:location` | `PlayerLocation` **proto 二进制**(`redis-cli` 直接读不出字段)。GO-2 起多一个字段 `rollback_receipt = 7`(string):只由回滚 Lua 写,值 = 被回滚那次铸造所凭的 handoff 标记原文,与恢复出来的 location、`INCR` 之后的 owner_epoch 同一段 Lua 原子落地;任何新落点整条重写 location 时它随之消失。回执是 ASCII,`redis-cli --no-raw GET` 的输出里能直接看到 `<E>:<ms>` 这串字符(从 proto 线格式推的,首跑核对)| scene_manager | `changesceneutil.go` `getPlayerLocationKey`、`proto/scene_manager/storage.proto` |
| `node:{ctl:<z>}:{n}:death_at` | Unix 毫秒,节点判死时刻,TTL 10 分钟 | scene_manager(leader)| `reentry_barrier.go:37`、`constants/reentry_barrier.go:80` |
| `scene_nodes:{ctl:<z>}:load` | ZSET,活节点负载集 | scene_manager | `load_reporter.go:23` |
| `world_channels:{ctl:<z>}:{conf}` | SET,某张世界图在该 zone 的频道 | scene_manager | `world_init.go:25` |
| `consumer:applied_epoch:{topic}:{key}:{msgType}` | db 已落库的最大 epoch(只升不降)| db | `go/db/internal/kafka/key_ordered_consumer.go` `appliedEpochKey` |

查键统一用(本地 redis 容器名 `redis`,`deploy/docker-compose.yml:218`):

```powershell
$P = <player_id>   # robot 日志 "[travel-smoke] at home" 那行的 player_id
# owner_epoch 键带 {player_id} hash tag(玩家态 Redis 集群化第 2a 批,docs/design/redis-player-store-cluster.md);handoff / location 第 3 批才加
docker exec redis redis-cli GET "player:{${P}}:owner_epoch"
docker exec redis redis-cli GET "player:{${P}}:handoff_fence"
docker exec redis redis-cli TTL "player:{${P}}:handoff_fence"
docker exec redis redis-cli --no-raw GET "player:{${P}}:location"   # 二进制,只能看字节;字段靠 scene_manager 日志反推(缺口 G5)。GO-2 的回滚回执是 ASCII,带回执时能在输出里直接看到 "<E>:<ms>"
```

### 2.2 scene_manager 错误码(`go/scene_manager/internal/constants/errors.go`)

| 码 | 常量 | 含义 | 行 |
|---|---|---|---|
| 1 | `ErrNoAvailableNode` | 目标 zone 无可用 gate / 目标图没开 / 无节点 | :5 |
| 7 | `ErrKafkaRoute` | 路由 / 重定向的 Kafka 发送失败。**本请求写过落点时**,随后做了一次回滚**尝试**(结果看 `scene_manager_enter_scene_rollback_total{outcome}` 与 `[RouteRollback]` 日志,§2.3 / §2.4);**没写过落点的三种 7**(带 GateId 的请求进来时 Kafka 写入端未配置 / 同落点重连推路由失败 / 只送连接的跨 zone 重定向推送失败)不回滚、没有 `[RouteRollback]` 行、不计 `rollback_total`,owner_epoch 与 location 本来就没动,分辨方法见 §5 第 6 条。GO-2 起回滚成功 = location 退回本次之前的值、铸造过的 owner_epoch **再前进一格**(不退回旧值);应答里的 `owner_epoch_after_rollback`(字段 5)只在这种应答上、且只在 bump 回滚确认生效时非 0,**只供日志,不是采纳凭证** | :11 |
| 8 | `ErrRedis` | 读位置 / epoch / 标记失败,fail-closed 拒绝 | :12 |
| 17 | `ErrSceneReentryBarrier` | 场景属主刚判死、再入屏障未到(可重试)| :44 |
| **18** | `ErrHandoffPending` | 要换节点 / 换 zone,但源 scene 还没为**当前** epoch 写出标记(可重试,未改任何状态)| :50 |
| **19** | `ErrOwnerEpochConflict` | 并发 EnterScene 抢先推进了 epoch,本次 CAS 失败(可重试)| :54 |
| **20** | `ErrHomeZoneUnavailable` | `data_service.GetPlayerHomeZone` 不可用,归属未知不得落库(可重试)| :61 |
| 21 | `ErrHomeZoneMerging` | 玩家的归属 zone 正处于合服围栏内(data_service 报告 `home_zone_merging`),拒绝进场景(可重试,未改任何状态;`[home-zone] Home zone inside merge fence; rejecting EnterScene…`,Infof)。2026-10-08 合并远端带入;跨 zone 第一条腿上它排在换手门与铸造**之前**,同 zone 落点上排在同节点补种之前。只应在合服窗口里出现,**本文各场景不应遇到** | :69 |
| 14 | `ErrUnsafeCrossNodeHandoff` | **历史码,EnterScene 不再发出**;日志里再见到它 = 跑的是旧二进制 | :32 |

18 在 C++ 的唯一定义是 `PlayerLifecycleSystem::kSmErrHandoffPending`(设计文档 §11.2),Go 侧改编号必须同步它。

### 2.3 指标

**scene_manager**(zone1 `:9150`,zone2 `:10150`——`go_services.ps1:351-368` 的规则是 `基准 + (Zone-1)*1000`;实际端口以 `run\etc\go_services\z<N>_scene_manager.yaml` 为准):

| 指标 | label | 期望 | 出处 |
|---|---|---|---|
| `scene_manager_enter_scene_rejected_total` | `zone_id`(**目标** zone)、`reason` ∈ `handoff_pending_no_marker` / `handoff_pending_stale_marker` / `handoff_pending_withdrawn` / `epoch_conflict` / `home_zone_unavailable` / `travel_map_unavailable` / `pending_map_fallback` / `home_zone_unmapped_travel`(2026-09-20 新增:未映射玩家的跨 zone 传送被拒,`zone_id` 是 **gate** zone)/ `home_zone_merging`(2026-10-08 合并远端带入:归属 zone 在合服围栏内,回 21,`zone_id` 同样是 gate zone;只应在合服窗口里非 0)/ `scene_gone`(2026-09-20 恢复:指定 scene_id 进入途中场景被销毁)。以 `metrics.go` 的 Help 为准 | `no_marker` 是跨节点换图的常规第一跳,有基线;`stale_marker` / `withdrawn` 稳态应≈0;`home_zone_merging` 在本文各场景里恒 0 | `metrics/metrics.go` `enterSceneRejectedTotal`、`enterscenelogic.go` / `home_zone.go` 的 `rejectReason*` 常量(v2.6 起按名字引用)。旧名 `scene_gone / unsafe_handoff / handoff_pending` **已无调用点** |
| `scene_manager_enter_scene_owner_dead_takeover_total` | `zone_id` | 稳态恒 0;节点崩溃后 ≈ 当时挂在死节点上、随后回来的玩家数(每人只记一次)| `metrics.go` `enterSceneOwnerDeadTakeoverTotal` / `ObserveEnterSceneOwnerDeadTakeover`;发射点在 `enterscenelogic.go` `EnterScene` 末尾(落点已提交、路由已发出之后才记;v2.6 起按名字引用)|
| `scene_manager_enter_scene_owner_replaced_takeover_total`(v3.0,GO-3)| `zone_id` | 稳态恒 0;scene 进程崩溃后以原节点号重启时 ≈ 当时挂在它上面、随后回来的玩家数(每人只记一次)。与上一行分开计:那一行是节点号从注册表消失,这一行是节点号还在、持有玩家的进程实例已换 | `metrics.go` `enterSceneOwnerReplacedTakeoverTotal`;发射点同上一行(`EnterScene` 末尾,落点已提交之后)。场景 RS(v3.0 时叫 G3)|
| `scene_manager_enter_scene_handoff_admitted_total`(v3.0)| `zone_id`(**目标** zone)| 凭源 scene 落盘标记放行且落点已提交的交接(同 zone 跨节点落点 + 跨 zone 第一条腿)。是 `enter_scene_rejected_total{reason="handoff_pending_no_marker"}` 比值的分母:健康时两者速率相近(每次放行前约一次第一跳 18),只拒不放才是异常。阈值等压测基线,本文不判 | `metrics.go` `enterSceneHandoffAdmittedTotal`;`enterscenelogic.go` 两个发射点 |
| `scene_manager_reentry_barrier_blocked_total` | `zone_id`、`site` ∈ … `stale_location` / `dead_owner_takeover` / `replaced_owner_takeover`(v3.0,GO-3)/ `replaced_owner_leave_release`(v3.1,GO-3 在 LeaveScene 释放路径上的同一判定) | 只在节点刚死(或刚被同号新进程顶替)后的一个屏障窗口内非 0 | `metrics.go` `reentryBarrierBlockedTotal`;site 常量是 `reentry_barrier.go` 的 `barrierSite*`,发射点 `reentryBarrierBlocks` |
| `scene_manager_owner_replaced_recheck_total`(v3.1,GO-3)| `zone_id`、`result` ∈ `absent`(持有实例确实已从 etcd 消失)/ `present`(本副本镜像滞后,其实在册,不接管)/ `error`(etcd 读失败或超 500ms,回 17、不写任何东西)| 稳态恒 0(只有「资格原件的实例号不是该节点号的在册实例、且本副本镜像里也没有它」时才去 etcd 复核);同号重启后短时非 0。`error` 持续增长 = etcd 不可用,玩家会一直收 17 | `metrics.go` `ownerReplacedRecheckTotal` / `ObserveOwnerReplacedRecheck`;发射点 `owner_replaced.go` `playerLocationOwnerReplaced`。同一时刻多个请求的复核会合并成一次 etcd 读,所以计数按请求、不按 etcd 读次数 |
| `scene_manager_leave_holder_release_total{verdict="revoked_unqualified"}` / `scene_manager_enter_holder_release_total{verdict="revoked_unqualified"}`(v3.2,`location-release-binding.md` §17)| `verdict` | 稳态应接近 0。非 0 = 某个持有节点在 location 记的 owner_epoch 下从未登记成功(入场登记在写资格之前被拒等)、location 卡过了宽限,scene_manager 已带围栏撤销:先请 data_service 按 E−1 围存档写权行(`player_store` kind 0 行代次 ≤ E−1 时抬到 E、清持有者、released=1;11-05 起),再 owner_epoch +1、location 与等待计时删除、旧场景与节点人数扣回。前者来自 LeaveScene 清理重试(判 pending 时),后者来自登录撞门(与同一次请求的 `delivered` / `failed` 各计一次)。只在撤销 Lua 真正生效时计。逐条对 ERROR `[UnqualifiedRevoke] holder never qualified …`(§2.4),再按 scene 侧同一玩家的 `[ReleaseFence] … qualification=no_qualification` 与入场拒绝日志查登记为什么没做成 | `metrics.go` `leaveHolderReleaseTotal` / `enterHolderReleaseTotal`;发射点 `unqualified_holder_revoke.go` `revokeUnqualifiedHolderOnLeave` / `revokeUnqualifiedHolderOnLogin`。场景 UQ |
| `scene_manager_home_zone_lookup_total` | `outcome` ∈ `mapped/unmapped/unconfigured/error` | 双 zone 下 `mapped` 在涨、`error` 恒 0、`unconfigured` 恒 0 | `metrics.go` `homeZoneLookupTotal` |
| `scene_manager_kafka_delivery_total` | `outcome` ∈ `acked/failed` | 注入 Kafka 故障时 `failed` 会涨 | `metrics.go` `kafkaDeliveryTotal` |
| `scene_manager_enter_scene_rollback_total`(2026-09-21 新增;GO-2 改语义,c6ba557e4 进 main,未编译)| `outcome` 共 10 个,以 `metrics.go` 的 Help 为准(2026-11-12 新增 `voided` / `marker_voided`:铸造结果未知而首发还没生效时把它作废,见 [Redis 回退防护](../design/zone-redis-regression-guard-20261022.md) §4.3.5,只在铸造结果未知的回滚里出现):`rolled_back`(本次回滚成功:location 已恢复;铸造过的 epoch 再前进一格 E+1 → E+2 —— 回滚模式 `bump`,凭标记时同时写回执、转写标记;没铸造的落点与同节点 epoch 0 的铸造不动 epoch —— 模式 `keep`)/ `already_rolled_back`(go-redis 重发 EVAL 时首发已回滚,只对 `bump` 识别)/ `marker_gone`(凭标记铸造的回滚发现所凭标记已不是那一份,**一个字节没动,本次落点保留**)/ `target_registered`(2026-11-06 新增:不凭标记铸造的回滚发现交接资格原件已属于 E+1 —— 目标节点已登记,**一个字节没动,本次落点保留**)/ `fence_not_proof`(2026-11-06 新增:不凭标记铸造的回滚读到比 E+1 新、或写坏了的资格原件,不当证据,一个字节没动)/ `superseded`(位置或 epoch 已被并发请求推进,什么都没改)/ `redis_error`(go-redis 重试耗尽仍出错,或回滚 Lua 的返回值无法解读;**回滚执行了没有未知**)/ `plan_error`(回滚计划构造失败,按构造不可达,没有回滚)。**不带 zone_id** | 分母 = **写过落点之后**推路由 / 重定向失败的次数(没写过落点的三种 7 不进这个指标,见 §5 第 6 条),本身就该很少;`redis_error`、`plan_error` 与 `fence_not_proof` 恒 0,非 0 触发告警 `SceneManagerEnterSceneRollbackRedisError`(表达式 `outcome=~"redis_error\|plan_error\|fence_not_proof"`;`plan_error` 是 2026-10-01、1d831acb5 并进去的,`fence_not_proof` 是 2026-11-06 并进去的,见下)。`marker_gone` 与 `target_registered` 偶发属正常竞态,不告警 | `metrics.go` `enterSceneRollbackTotal` / `ObserveEnterSceneRollback`;发射点 `owner_epoch.go` `rollbackPlayerPlacement`,`plan_error` 在 `rollbackPlacementAfterPushFailure` |
| `scene_manager_holder_lease_blocked_total`(2026-11-12 新增,未编译)| `zone_id`、`site` ∈ `dead_owner_takeover` / `stale_location` / `replaced_owner_takeover` / `leave_release`、`state` ∈ `held`(持有进程还在续 `player:{id}:holder_lease`:节点不在 etcd 在册但进程活着)/ `unknown`(租约读失败,按在处理) | 稳态恒 0。`held` 非 0 = 有 scene 节点和 etcd 失联但进程活着,它名下的玩家不被接管、换节点的进场被 18 / 17 暂拒,触发 `SceneManagerHolderAliveButUnregistered`;`unknown` 非 0 查玩家域 Redis,触发 `SceneManagerHolderLeaseUnreadable`。判死接管与判死释放在这两种情形下都不执行,位置记录与 owner_epoch 一个字节不动 | `metrics.go` `holderLeaseBlockedTotal`;发射点 `holder_lease.go` `reportHolderLeaseBlocked` |
| `scene_manager_node_detach_deferred_total`(v2.5,GO-6)| `zone_id`、`outcome` ∈ `deferred`(已判死但 death_at 写不进 / 摘负载集失败,节点**留在负载集**进推迟队列;每个节点每次死亡只记一次)/ `recovered`(补写 death_at 成功后摘除,正常自愈)/ `expired`(自首次尝试起满一个再入屏障仍写不进 death_at,**不带标记**摘除)/ `abandoned`(自首次尝试起满 10 分钟仍摘不出负载集,放弃,死节点留在负载集按存活处理,等下一次 fullSync 重扫)/ `dropped`(推迟期间节点重新注册,或本副本失去领导权)| 健康时**所有 outcome 恒 0**;进入 `deferred` 时同 zone 的 `expired` / `abandoned` 会预建值为 0 的序列(给告警的 `increase()` 用),看到 0 值序列不代表出过事。`expired` / `abandoned` 非 0 触发告警 `SceneManagerNodeDetachWithoutDeathMark`(见下)| `internal/metrics/metrics.go` `nodeDetachDeferredTotal` / `ObserveNodeDetachDeferred`;发射点 `reentry_barrier.go` `deferNodeDetach` / `retryDeferredNodeDetaches` / `cancelDeferredNodeDetachOnReregister`、`load_reporter.go` `removeNodeFromRedis` |
| `scene_manager_dead_node_reconcile_total`(v3.3,R1)| `zone_id`、`outcome` ∈ `completed`(收尾范围已空:死节点的 `scene_count` / `members` 删掉、任务出队,正常)/ `retry`(这一轮有实例没结论 —— Redis 出错 —— 任务留着,下一拍只重试剩下的;每条任务每拍记一次)/ `instance_back`(2026-11-05:判死的那一代 —— 同一个 `node_uuid` —— 失租后又注册上来,任务撤掉,实例与计数原样)/ `abandoned`(本进程从第一次没做完起满 10 分钟仍做不完,放弃:计数、收尾范围与任务删掉,没结论的实例留在反向索引里)| `completed` ≈ 判死并摘出负载集的节点数(名下没有场景的节点同样记一次;同一 node_id 在上一条做完前再次判死时两次合成一条任务);`retry` / `abandoned` 健康时**恒 0**。第一次 `retry` 时同 zone 的 `abandoned` 会预建值为 0 的序列(给告警的 `increase()` 用),看到 0 值序列不代表出过事。`abandoned` 非 0 触发告警 `SceneManagerDeadNodeReconcileAbandoned`(见下)。`instance_back` 只在节点失租又回来时出现,不告警。只有本 zone 的领导者发出 | `metrics.go` `deadNodeReconcileTotal` / `ObserveDeadNodeReconcile`;发射点 `reentry_barrier.go` `reconcileDeadNodeTask`(`completed`)/ `cancelDeadNodeReconcileIfInstanceBack`(`instance_back`)/ `retryOrAbandonDeadNodeReconcile`(`retry` / `abandoned`)|
| `scene_manager_dead_node_reconcile_pending`(gauge;10-30 起按 Redis 任务表发布)| `zone_id` | 本 zone 任务表 `scene_manager:dead_node_reconcile:{ctl:<z>}`(11-05 起每个 zone 一张)里还没收完的任务数,含屏障未过的,与有实例没结论、等下一拍重试的。本 zone 的领导者每拍按 Redis 重新发布,降级的副本把自己发过的 zone 写回 0。节点判死后应在一个屏障(默认 20s)加一拍(5s)内回到 0;**连续 15 分钟**非 0 触发告警 `SceneManagerDeadNodeReconcileStuck`(见下)| `metrics.go` `deadNodeReconcilePending` / `SetDeadNodeReconcilePending`;发射点 `reentry_barrier.go` `publishDeadNodeReconcilePending` / `resetDeadNodeReconcileLocalState` |

**告警 `SceneManagerNodeDetachWithoutDeathMark`(v2.5,`deploy/k8s/scene-manager-alerts.yaml`,warning,不设 `for`,`runbook_url` 指向本文)**:`sum by (zone_id) (increase(scene_manager_node_detach_deferred_total{outcome=~"expired|abandoned"}[10m])) > 0`。判读:

- 背景(GO-6):节点判死时 death_at 必须**先于**把节点摘出负载集落地;以前 death_at 写失败照样摘,读者会看到「不在负载集 + 没有 death_at(= 屏障已过)」,在老节点 15s emergency drain 还在存盘时就改派 / 接管(双写回档)。现在写不进就不摘:节点留在负载集里(`IsNodeAlive` 为真,所有改派 / 接管点都拒),由领导者每 5s 节拍 + 每次 fullSync 重试。
- `expired` = 推迟满一个再入屏障(默认 20s)仍写不进 death_at,不带标记摘除。**这一步本身安全**(推迟期间屏障已由「留在负载集」兜满),但说明 Redis 在拒 SET(内存写满且 noeviction / 只读 / 熔断)。
- `abandoned` = 推迟满 10 分钟仍摘不出负载集。死节点按存活处理,CreateScene / EnterScene 可能被派到它上面(RPC 失败回滚 / 玩家挂在哑连接上),直到下一次 fullSync(watch 重连 / 领导权变化 / 进程重启)重扫。
- 处置:查 Redis(`used_memory` 与 `maxmemory`、慢日志、连接数、go-zero 熔断日志);scene_manager 日志搜 `[ReentryBarrier][DeferDetach]`(各行含义见 §2.4 scene_manager 表)看是哪个节点、卡在哪一步;遇到 `abandoned` 且 Redis 已恢复,可以重启 scene_manager 领导者触发 fullSync 重扫。
- 本地复现手法见场景 **E2**。注意本地 docker redis 是 `allkeys-lfu`(`deploy/docker-compose.yml`),death_at 写成后仍可能被淘汰,效果等同 GO-6 修之前,这个残余本修复不覆盖(K8s 的 `deploy/k8s/manifests/infra/redis.yaml` 不设 maxmemory,Redis 缺省即 noeviction,不受影响)。

**告警 `SceneManagerDeadNodeReconcileAbandoned`(v3.3,`deploy/k8s/scene-manager-alerts.yaml`,warning,不设 `for`,`runbook_url` 指向本文)**:`sum by (zone_id) (increase(scene_manager_dead_node_reconcile_total{outcome="abandoned"}[10m])) > 0`。判读:

- 背景(R1,2026-10-30 起;11-05 改为按 zone):收尾任务在控制域 Redis 里,不在领导者进程内存里。节点判死时,摘出负载集与写收尾任务在同一次 Lua(`luaEnqueueDeadNodeReconcile`)里完成。一条任务三个键:
  - 任务表 `scene_manager:dead_node_reconcile:{ctl:<z>}`:ZSET,每个 zone 一张,成员 `{zone}/{node}`,分数 = 首次入队的 Unix 毫秒,只用于排序与日志;
  - 收尾范围 `node:{ctl:<z>}:{n}:reconcile_scenes`:SET,判死时刻从反向索引 `node:{ctl:<z>}:{n}:scenes` 抄下的快照;
  - `node:{ctl:<z>}:{n}:reconcile_instance`:判死的那一代进程的 `node_uuid`,不知道时没有这个键。

  选主按 zone,本 zone 的领导者每 5s 一拍,另在每次 fullSync 时,对本 zone 的任务做一轮。先看判死的那一代是不是又注册回来了(R1-I5):是就撤任务,实例与计数原样,记 `instance_back`。否则等屏障过后逐个强制销毁孤儿实例(世界频道交给 rebalance,不在这里),有结论的摘出收尾范围。收尾范围空了,才在同一次 Lua 里删死节点的 `scene_count` / `members` 并出队。换领导者或进程重启后,新领导者照 Redis 里剩下的接着做。
- `abandoned` = 本进程从第一次没做完起满 10 分钟(`deadNodeReconcileGiveUpAfter`)仍有实例没结论,放弃:计数、收尾范围与任务删掉。没结论的实例留在反向索引里,`scene:{ctl:<z>}:<id>:node` 多半仍指向死节点,之后只有同一 node_id 再次判死或空闲回收才会处理。这些实例由空闲回收销毁时不会把计数扣成负数:认领脚本只在 `scene_count` > 0 时才减(2026-11-05 起),计数键已被删掉也不会重建,见 `finishDeadNodeReconcile` 的注释。
- 处置:
  1. 查控制域 Redis(连接数、慢日志、主从切换、`used_memory` 与 `maxmemory`、go-zero 熔断日志)。收尾的每一步都是 Redis 读写,多半是它。
  2. scene_manager 领导者日志搜 `[ReentryBarrier] Dead node cleanup still incomplete after`,拿到 zone / node 与最后一次失败的 `err`。往前搜同一 node 的 `Dead node cleanup incomplete; retrying`,看失败从什么时候开始、卡在哪一步(`smembers …` / `srem …` / `<k> of <m> scenes without a verdict` / 结束脚本出错)。各行含义见 §2.4 scene_manager 表。
  3. Redis 恢复后核对剩下的实例:`SMEMBERS node:{ctl:<z>}:{n}:scenes` 列出反向索引;逐个 `GET scene:{ctl:<z>}:<id>:node`,仍是死节点就是没处理;`ZSCORE instances:{ctl:<z>}:active {id}` 有值,说明实例还挂着。代码没有手工重放入口,剩下的实例由空闲回收处理,或在同一 node_id 再次判死时随新任务一起收尾。数量多、空闲回收迟迟不处理时,保留现场交开发。
- `retry` 不单独告警:Redis 故障期间每条任务每拍 +1,恢复后自愈,满 10 分钟就转成 `abandoned`。

**告警 `SceneManagerDeadNodeReconcileStuck`(v3.3,同一文件,warning,`for: 15m`,`runbook_url` 指向本文)**:`max by (zone_id) (scene_manager_dead_node_reconcile_pending) > 0`。判读:

- 健康时一条任务只活一个屏障加一拍;Redis 出错时最多重试 10 分钟就走到 `abandoned`,由上一条告警覆盖。15 分钟 = 屏障 20s + 放弃期限 10 分钟 + 约 4.5 分钟余量。调高 `SceneReentryBarrierSeconds` 时,规则的 `for` 要同步调高。连续 15 分钟非 0,说明有任务既没收完、也没走到放弃。
- 用 `max` 不用 `sum`:同一 zone 的领导者短暂重叠时,两个副本发布的是同一份 Redis 计数。
- 先在本 zone 的控制域 Redis 上看实际剩下什么(分数与 `death_at` 都是 Unix 毫秒):

  ```
  redis-cli ZRANGE scene_manager:dead_node_reconcile:{ctl:<z>} 0 -1 WITHSCORES
  redis-cli SMEMBERS node:{ctl:<z>}:<n>:reconcile_scenes
  redis-cli GET node:{ctl:<z>}:<n>:death_at
  redis-cli GET node:{ctl:<z>}:<n>:reconcile_instance
  ```

- 再按现象分原因:

  | 现象 | 原因 | 处置 |
  |---|---|---|
  | `scene_manager_reentry_barrier_blocked_total{site="dead_node_cleanup"}` 每拍在涨,日志 `[ReentryBarrier] dead_node_cleanup: previous owner just declared dead, reentry barrier needs …` 持续出现 | 屏障一直挡着。读 `death_at` 失败时按屏障未到处理(fail-closed,另有 `Failed to read death_at; treating barrier as not elapsed`),这一支既不记 `retry`,也不计放弃期限;`death_at` 写坏了(`Invalid death_at value`)要等标记 TTL 10 分钟过期;同一 node_id 反复判死时 `death_at` 被覆盖写,屏障一再顺延 | 查 Redis;节点在抖就先查那个 scene Pod(CrashLoopBackOff / OOMKilled)|
  | 每拍都有 `[ReentryBarrier] Dead node cleanup paused this tick: the node_id is registered again but checking whether it is the same process failed …` | 同一 node_id 又注册上来了,但比对是不是判死那一代的撤销脚本一直报错。不知道拆下去的是不是活实例,这一拍不收,同样不记 `retry`、不计放弃期限 | 查 Redis;看 `err` 里是不是 `reconcile_instance` / 任务表键类型错(数据写坏)|
  | 本 zone 的 `sum by (namespace) (scene_manager_is_leader)` 或领导者 Pod 频繁变化 | 放弃期限只在进程内计时,新领导者从头计时;换得比 10 分钟还勤时,永远走不到放弃 | 先查选主为什么不稳(Redis 选主锁、Pod 重启)|
  | `SceneManagerLoadRefreshStalled` 同时在响 | 收尾没在跑:没有领导者,或领导者卡在 fullSync 重试循环;gauge 停在最后一次发布的值 | 按 `SceneManagerLoadRefreshStalled` 处置(`docs/ops/scene-node-role-split.md` §7)|
  | 日志 `[ReentryBarrier] Failed to abandon dead node cleanup; retrying next tick` | 已满放弃期限,但放弃那一步的 Lua 也失败了,Redis 持续拒写 | 查 Redis |

- 已知误报:
  - 节点连环崩溃、间隔短于一个屏障且持续 15 分钟时,pending 也会一直非 0。这时 `SceneManagerSceneOrphanReconcileSpike` 多半同时在响,先按节点崩溃处理。
  - 某个旧领导者卡在 fullSync 重试循环、没走到降级清零那一步时,它最后发布的非 0 值会一直留着,即使新领导者已经收完。这时该副本本身就要排查。

**告警 `SceneManagerEnterSceneRollbackRedisError`(`deploy/k8s/scene-manager-alerts.yaml`,warning,不设 `for`,`runbook_url` 指向本文)**:`sum(increase(scene_manager_enter_scene_rollback_total{outcome=~"redis_error|plan_error"}[10m])) > 0`。2026-10-01(1d831acb5)起把 `plan_error` 并入同一条规则:它的终态与"`redis_error` 且回滚没执行"相同,此前没有任何规则覆盖(规格原定"本批不加规则",三视角审查后改)。判读(GO-2 之后,v2.6):

- `redis_error` = Kafka 推送与 Redis 回滚在同一次 EnterScene 里先后失败。**回滚执行了没有未知**,不要只看这个 outcome 下结论,以 Redis 终态和源 scene 的裁决日志为准,两种都自洽:
  - **没执行** → 本次落点留在 Redis(owner_epoch = E+1,location 指向新落点 / 等待落点,原标记 `"E:<ms>"` 还在)。源端取证时删掉本族标记、读到 epoch 已变且 location 不指回自己,判"已被放行":跨 zone 第一条腿上先发 `[ZoneTravel][ClientReset]`(tip 3027 + 踢线 34)再销毁,玩家重登即落地;同 zone 上只销毁、不踢,玩家挂在哑连接上(已知限制,设计文档 §12.5.6 残余 1)。场景 **B3b**。
  - **其实执行了**(读超时一类:脚本跑完、应答丢了)→ 凭标记的那一支在 location 里留下了回滚回执,源端 `[ZoneTravel][RollbackAdopt] … adopting and unfreezing`,玩家留在原地继续玩,不丢数据(与场景 **B3a** 的源端现象相同,只是 scene_manager 这边记的是 `redis_error`)。
- `plan_error` = 回滚计划构造失败(`owner_epoch.go` `planRouteRollback`,按构造不可达)。**没有回滚**、不退人数,本次落点留在 Redis,源端走上面"没执行"那一支。出现即代码缺陷:日志搜 `[RouteRollback] outcome=plan_error`,保留现场交开发。
- `marker_gone` **不触发告警**(没有基线,待有基线后再加比例告警)。它 = 凭标记铸造的回滚发现所凭标记已不是那一份,一个字节没动、本次落点保留。两种来源,分辨方法:
  - **目标节点已消费令牌**(Kafka"报错但其实已投递",目标节点的 A2′ 抢在回滚之前执行):目标 scene 日志里有这名玩家的 `[ExitRelease][FenceConfirm] player=<P> epoch=<E+1> result=inherit_deleted_older`(A2′ 核对过 owner_epoch == E+1,并删掉了这份标记),时间早于 scene_manager 的 `marker_gone` 行。玩家在目标节点正常游戏;源端取证读到(E+1,指向目标)后销毁自己。
  - **源端已先取证或撤回**(回滚晚于源端取证 / 退出优先 / 疏散撤回):目标 scene **没有** `inherit_deleted_older`(要么没有这名玩家的 FenceConfirm 行,要么是 `result=inherit_absent` —— 迟到的路由在标记被源端删掉之后才到);源 scene 有更早的裁决行(`… was granted although the reply was lost/failed … (moved_elsewhere)`,或 `FinishExitAfterPersist: … (exit wins)` + `[ZoneTravel][WithdrawMark] withdrawn …`)。location 停在从未载入的目标上:跨 zone 时那是等待落点,重登直接落地;同 zone 时重登若被挑到别的节点会回 18,直到断线租约到期、location 被 LeaveScene 清掉,或被挑回那个目标节点(只伤活性)。退出优先这一支的可稳定注入版本是场景 **B3d**。
  - *2026-12-07 更正(上两条的判读):删标记的是目标节点的**入场登记**(`kRegisterFenceLua`,没有日志),A2′ 只读确认,两种形态下目标节点都只会打 `result=fence_confirmed`(旧名 `inherit_absent` / `inherit_deleted_older` 已删),不能再用 A2′ 的结果分辨谁先消费了令牌。改看:scene_manager 回滚行是 `marker_gone`(令牌已被消费:目标登记或源端取证在先)还是成功回滚;源 scene 有没有更早的裁决 / 撤回行;目标节点有没有建出实体。*
- `target_registered` **不触发告警**,与 `marker_gone` 的第一种来源是同一种竞态,只是发生在不凭标记的铸造上(首次落点、第二条腿、死节点接管)。它 = Kafka"报错但其实已投递",目标节点在回滚之前跑完了入场登记(`kRegisterFenceLua` 核对 owner_epoch == E+1 后写出 E+1 代的持有资格,登记成功之后才认领存档),回滚一个字节没动:owner_epoch 停在 E+1,location 指向目标节点,目标场景人数不退。核对:`docker exec redis redis-cli HGET "player:{${P}}:handoff_fence" handoff_fence` 以 `<E+1>|` 开头;玩家在目标节点正常游戏,之后的换图 / 重登按它是持有者走既有路径。2026-11-06 以前这里会照样回滚,目标节点成了"没有 location 的现任"(设计文档 §13.7「设计残余」第一条,已收口)。
- `fence_not_proof` = 不凭标记铸造的回滚读到比 E+1 新、或写坏了的资格原件,**没有回滚**,location 停在本次落点。协议写者写不出这种原件(登记只认等于 owner_epoch 的代次,其余写者不改代次),说明玩家域 Redis 被回退或手工改过。触发告警 `SceneManagerEnterSceneRollbackRedisError`:日志搜 `[RouteRollback] outcome=fence_not_proof` 拿到 player,对照 `GET "player:{${P}}:owner_epoch"` 与上面那条 `HGET` 人工核对,保留现场交开发。
- **线上注意(v2.6 核对代码时发现,未修,登记待确认)**:`increase()` 看不到一条序列从"不存在"直接出现为 1 的那一次跳变。`node_detach_deferred_total` 为此在进入 `deferred` 时预建了值为 0 的序列(`metrics.go` `ObserveNodeDetachDeferred` 的注释),而 `enter_scene_rollback_total` 没有预建(`ObserveEnterSceneRollback` 只在事件发生时 `WithLabelValues(outcome).Inc()`)—— scene_manager 进程启动后的**第一次** `redis_error` / `plan_error` 可能不触发本告警。本地验收拿注入前后两次 `curl …/metrics` 快照做差,不受影响。

**db**(zone1 `:9160`,zone2 `:10160`):

| 指标 | 期望 | 出处 |
|---|---|---|
| `db_stale_owner_write_rejected_total`(无 label)| **所有场景恒 0**(不变量 §6.3)| `go/db/internal/metrics/metrics.go:93-97` |
| `db_owner_epoch_guard_total{outcome}`,`outcome` ∈ `match / legacy_zero / first / advance / stale / read_error` | 每次真实换主后新主第一笔写记一次 `advance`;`stale` 恒 0;全链升级后 `legacy_zero` 归零 | `metrics.go:84-88`、`:121-128` |

**C++ 节点的 Prometheus 出口(v3.1,补缺口 G1 / G2;代码未编译、本节未实跑)**:gate / scene / battle 进程设了环境变量 `MMORPG_METRICS_PORT` 才在该端口开 `GET /metrics`(text 0.0.4,`cpp/libs/engine/core/metrics/metrics_http_exporter.h`;用 muduo 自带的 HttpServer,跑在节点主 loop 线程上,其余路径一律 404)。不设 = 不开,值不是 1..65535 的十进制端口则启动失败(`FatalStartupConfig`);端口被占时 muduo 绑定失败、进程直接退出,所以**同机多个节点必须各用一个端口**。K8s 由 `k8s_deploy.ps1 -CppMetricsPort`(缺省 9400,0 = 不开)给三种 C++ 工作负载渲染 env、名为 `metrics` 的容器端口与 `prometheus.io/scrape|port|path` 抓取注解,scene 开 NetworkPolicy 时一并放行该端口;本机 `cpp-node-start` 不设这个变量,要看就在启动该节点的 shell 里先 `$env:MMORPG_METRICS_PORT=<端口>`。

| 指标 | 进程 | label | 期望 / 读法 |
|---|---|---|---|
| `cpp_node_info` | 全部 C++ 节点 | `node_type`、`zone_id`、`node_id`(etcd 分号前为 0)、`scene_node_type`、`release_track`(`stable` / `canary`,启动解析前为空,见 `docs/design/release-track-gray-canary.md`) | 恒 1,只用来按节点身份 join 其它指标 |
| `cpp_node_start_time_seconds` | 全部 C++ 节点 | 无 | 进程启动的 Unix 秒;同号重启(场景 RS)时跳变 |
| `scene_travel_handoff_events_total` | scene | `event` = `[TravelHandoff]` 行除 `frozen_ms_*` 外的每个 key(取值表 `player_lifecycle.h` `travel_handoff_stats::kFields`,与日志行共用一张表,不会漂移)| 各 key 的期望同下面的 `[TravelHandoff]` 表;进程启动起累计,重启归零 |
| `scene_travel_handoff_frozen_ms_total` / `scene_travel_handoff_frozen_ms_max` | scene | 无 | 同日志行的 `frozen_ms_total` / `frozen_ms_max` |
| `scene_travel_handoff_frozen_players`(G2)| scene | 无 | **此刻**仍冻结着的玩家数(`PlayerFrozenComp` 实体数)。稳态 0,交接在途时短暂非 0;长时间不回 0 = 有交接卡住 |
| `scene_travel_handoff_oldest_frozen_ms`(G2)| scene | 无 | 冻结最久的那名玩家已冻结的毫秒数(没有冻结中玩家时为 0;没盖冻结起点的不参与)。应始终低于 70000(冻结硬上限;`destroy_deferred_unsettled_save` 那种推迟销毁是唯一允许的例外);无此例外却超过 = 上限扫描没生效 |
| `scene_owner_epoch_events_total` | scene | `event` ∈ `stale_owner_write_rejected` / `stale_owner_rejected_exiting`(`owner_epoch_stats::kFields`;玩家数据只存 TiDB 之后,`home_zone_unknown` / `owner_epoch_unknown` / `owner_counter_behind` 三项随 Redis 存档路径删除)| **全部恒 0**;日志那一行只在非 0 时才打,这里 0 也会导出,"恒 0"可以直接看指标 |
| `scene_player_store_save_refused_total` | scene | `result` ∈ `too_large` / `invalid` / `other`(`player_lifecycle.h` `player_store_refused_stats::kCounterNames`,与 `[PlayerStoreRefused]` 汇总行共用)| **全部恒 0**。存盘最终被确定性拒绝:这名玩家之后每次存盘都再被拒,退出回到上一次提交。`too_large` 含 scene 发送前按传输上限拒掉、go/db 收不到的那一笔;逐次日志 `metric=player_store_save_refused` 带玩家号。告警 `ScenePlayerStoreSaveRefused`(`deploy/k8s/player-store-alerts.yaml`)|
| `scene_exit_persist_events_total` / `scene_exit_release_events_total` / `scene_relocate_confirm_events_total`(2026-11-27)| scene | `event` = `[ExitPersist]` / `[ExitRelease]` / `[RelocateConfirm]` 行的每个 key(`player_lifecycle.cpp` 的 `Visit…Stats`,与日志行共用,不会漂移)| 各 key 的期望同下面三行日志 |
| `scene_enter_fence_events_total` / `scene_release_fence_events_total` / `scene_save_seq_events_total`(2026-11-27)| scene | `event` = `[EnterFence]` / `[ReleaseFence]` / `[SaveSeq]` 行的每个 key(`enter_fence_stats::Visit` / `release_fence_stats::Visit` / `save_seq_stats::kCounterNames`)| 同日志行;`[SaveSeq]` 三项恒 0 |
| `scene_connection_lost_hold_events_total` / `scene_hosted_placement_watch_events_total`(2026-11-27)| scene | `event` = `[ConnectionLostHold]` / `[HostedPlacementRetry]` 逐条日志里 `*_total` 的名字(去掉 `_total`)| 本线程累计值,对账式同日志 |
| `gate_scene_entry_events_total` + `gate_scene_entry_pending_sessions`(2026-11-27)| gate | `event` = `[SceneEntry]` 行除 `pending` 外的 key;`pending` 单独是 gauge | 同下面的 `[SceneEntry]` 行 |

指标里没有 `player_id`。2026-11-27 起 gate 的 `[SceneEntry]`、scene 的 `[ExitPersist]` / `[ExitRelease]` / `[RelocateConfirm]` / `[EnterFence]` / `[ReleaseFence]` / `[SaveSeq]` 计数也经 `/metrics` 导出(上表末四行),key 与日志行逐字相同。30s 汇总日志保留不变(字节级与改动前相同),Loki 侧的查询不受影响:

- `[TravelHandoff] started=… started_cross_zone=… granted=… granted_without_reply=… resolved_in_place=… aborted=… exit_wins=… save_watchdog_fired=… reply_watchdog_fired=… verify_deferred=… frozen_ms_total=… frozen_ms_max=… withdraw_deferred=… withdraw_expired=… granted_client_reset=… reply_uncorrelated=… reply_unmatched=… freeze_cap_reached=… dispatch_window_closed=… mark_sent_destroyed=… mark_sent_client_reset=… destroy_deferred_unsettled_save=… freeze_unstamped=… watchdog_early_fire=… handoff_fastpath_forced=… rolled_back_adopted=… returned_after_grant=… rollback_receipt_anomaly=…` —— INFO,**累计值**,**有变化才打**。进程内第一次发起交接后开始打;v2.5 起第一次给 `reply_uncorrelated` / `reply_unmatched` 计数时也会挂上(从没交接过的节点也能看到这两项)。**字段顺序以 `player_lifecycle.cpp` `EnsureTravelHandoffStatsTimer` 的实际输出为准**(新 key 一律只追加在末尾,按位置解析的脚本不受影响;*2026-12-22 `verify_rearmed` 改名 `verify_deferred`,位置不变*),各字段含义见 `player_lifecycle.h` 的 `travel_handoff_stats` 注释。`granted_client_reset` 是 `granted_without_reply` 的子集:源端销毁实体之前给客户端发了 tip 3027 + 踢线 34 的次数,应接近 0(gate-cmd 消费滞后 >30s 时,迟到但成功的传送也会被计入并踢回选服)。v2.5 新增的 10 个 key,以及 GO-2(a812187e8 进 main,未编译)在末尾追加的 3 个 key(表末三行):

  | key | 含义 | 期望 |
  |---|---|---|
  | `reply_uncorrelated` | EnterScene 应答没带 `correlation_id`(号为 0),退回按 `player_id` 对应答的次数(设计文档「EnterScene 应答关联号」一节)。首次出现时每线程打一次 WARN(§2.4)| **scene_manager 全部升级到本批二进制后恒 0**。非 0 = 有 scene_manager 是旧二进制(不回显号),或有发送点绕过了统一出口 `SendCorrelatedEnterScene`。滚动升级窗口里持续增长属正常,升级完仍非 0 要查 |
  | `reply_unmatched` | 被丢弃的**可疑**外来应答:有等待者、号对不上,且是拒绝 / 重定向 / 发生在交接期间(`enter_scene_reply::IsSuspiciousUnmatched`)——正是过去会被错吃成交接证据的那一类。路由先到之后才到的纯成功迟到应答是常态,只打 DEBUG、不计 | 基线接近 0,与"换图后立刻再换图 / 交接作废后立刻换图"的频率相关,**只看突增**。本文单机器人 / 单客户端的场景里应为 0;非 0 时保留对应的 `[EnterSceneReply] dropped unmatched reply` 行 |
  | `freeze_cap_reached` | 冻结满 70s(`travel_freeze_cap::kFreezeCap`,单调时钟)仍无结论而被处置的次数。SET 没发出的那一支同时计入 `aborted`,已发出的那一支同时计入 `mark_sent_destroyed` | **恒 0**(两道 30s 看门狗与 35s 晚发闸都先于它收敛)。非 0 = 有归属核实不了(zone Redis 不可用 / 半开),场景 H1 故意制造 |
  | `dispatch_window_closed` | 冻结超过 35s(`kDispatchWindow`)才走到发送点、被晚发闸拦下的次数。`set_mark` 阶段(SET 还没发)同时计入 `aborted`,`enter_scene` 阶段(SET 已 OK)同时计入 `mark_sent_destroyed` | 接近 0;场景 H2 故意制造 |
  | `mark_sent_destroyed` | **新终态**:handoff 标记的 SET 已发出、归属在本节点核实不了 → tip(会话活着时)+ 踢线 34 + 不存盘销毁(`ConcludeHandoffAfterMarkSent`)。五个收口点:冻结上限 / `enter_scene` 晚发闸 / SET 之后发现没有 gate 会话 / SET 之后发现没有 scene_manager /(GO-2)取证读到本次标记原文的回滚回执、交叉校验却不过(`site=travel_receipt_anomaly`,见 `rollback_receipt_anomaly`)| 接近 0 |
  | `mark_sent_client_reset` | `mark_sent_destroyed` 的子集:销毁前给客户端发了 tip + 踢线 34(会话活着、实体不在退出中)| — |
  | `destroy_deferred_unsettled_save` | 标记已发出、该销毁了,但该玩家还有未落地的存盘而推迟销毁的次数(每次交接最多计一次)| **恒 0**。非 0 = 冻结越过了 70s 上限(唯一允许的例外),保留证据 |
  | `freeze_unstamped` | 交接组件上的单调冻结起点(`frozenAtSteady`)没打点、被上限扫描就地补记的次数 | **恒 0**。非 0 = 有一条挂交接组件的路径漏写了它(只会晚处置,不会提前销毁)|
  | `watchdog_early_fire` | 存盘 / 应答看门狗比单调截止时刻早 1s 以上被 muduo 唤醒、按剩余时间重挂的次数 | muduo 定时器已按单调时钟到期(2026-10-16),应恒为 0;非 0 = 链进来的 muduo 没带单调时钟改动(如 Linux 未应用 overlay)且墙钟向前跳过 ≥1s;本文不做改系统时间的注入 |
  | `handoff_fastpath_forced` | 交接快路径判"盘上已是同一份"、但该 key 还有在途 / 排队中的存盘,改走一次真实存盘再写标记的次数(与退出链 `exit_fastpath_deferred` 同一写法)| 趋势值,如实记录 |
  | `rolled_back_adopted`(GO-2)| 判定表 B5:取证读到本次标记原文的回滚回执(scene_manager 推路由失败、单调回滚到本节点),采纳回滚后的 epoch(E+2)、解冻并强制存盘一次。同时计入 `aborted`(证据是 `succeeded` 时计入 `resolved_in_place`)。日志 WARN `[ZoneTravel][RollbackAdopt] player <P> handoff was rolled back to this node (receipt=<E>:<ms>, …): owner_epoch <E> -> <E+2>; adopting and unfreezing (metric=rolled_back_adopted)`,随后是 `handoff aborted …` / `handoff resolved in place …`,再后是强制存盘那一行 `[SavePlayer] Player <P> saved to Redis, DB write tasks enqueued (topic=…, owner_epoch=<E+2>)`(完整验收点见场景 B3a)| 基线 0;非 0 = 出现过 Kafka 路由失败,对照 scene_manager 的 `[RouteRollback] outcome=rolled_back mode=bump … receipt="<E>:<ms>"` 日志(SM 报 `redis_error`、回滚其实已执行时也会走到这里)|
  | `returned_after_grant`(GO-2)| 判定表 B7:epoch 变了、没有本次回执,location 却指回本节点本 zone(已放行后又被派回本节点 / 回滚链 / owner_epoch 键被淘汰读成 0)。不解冻,沿用"已放行"分支不存盘销毁、**不踢线**,同时计入 `granted`(证据不是 `succeeded` 时另计 `granted_without_reply`)。日志 WARN `[ZoneTravel] player <P> location points back to this node but owner_epoch moved <E> -> <E'> without this handoff's rollback receipt (receipt=<回执原文,可为空>, <reason>, evidence=<e>); treating it as granted, not unfreezing (metric=returned_after_grant)`,随后是 `… was granted although … (returned_to_self)` 或 `same-zone handoff granted … (returned_to_self)`。三种来源怎么分见场景 B3 末尾"GO-2 专属验收点"第 3 条 | 基线 0;本文单玩家场景里**应为 0**,非 0 照录这一行的 `<E'>` 与 `receipt=` |
  | `rollback_receipt_anomaly`(GO-2)| 判定表 B6:回执是本次标记原文,其余交叉校验却不成立(键被淘汰后补种 / 新旧 scene_manager 混跑 / 数据写坏)。按"标记已发出"收口(`[ZoneTravel][MarkSentDestroy] … site=travel_receipt_anomaly`,同时计入 `mark_sent_destroyed`)。日志 ERROR `[ZoneTravel][RollbackAdopt] player <P> rollback receipt matches this handoff (…) but the cross-check failed: … not adopting (metric=rollback_receipt_anomaly)`。**只在真正收口(实体被销毁)的那一次计数**:该玩家还有未落地存盘、销毁被推迟时(`… deferring destroy until it lands`)不计;之后看门狗重判再次走到 B6 并真正销毁时才 +1,若先被冻结上限收口,则记在 `site=travel_freeze_cap` / `freeze_cap_reached` 上、本计数不动(b307403dd 的修正;此前推迟的那次也计,会重复)—— 所以这条 ERROR 的条数可以多于计数 | **恒 0** |
  | `sql_barrier_waited`(v3.0)| 写交接标记前,标记脚本因冻结快照的两张子表 SQL ACK 还没追平 pending 而回 0、开始每 250ms 重试的交接次数(每次交接只计一次)。日志 INFO `[ZoneTravel][SqlBarrier] player=<P> waiting for the frozen snapshot's two SQL ACKs to catch up with the pending save before writing the handoff mark; retrying every 250ms … (metric=sql_barrier_waited)` | go/db 正常时偶发(交接紧跟一次真实存盘时);持续升高 = go/db 消费慢 |
  | `sql_barrier_expired`(v3.0)| `sql_barrier_waited` 的子集:等过 SQL ACK 的交接最终在写成标记之前被收口(30s 存盘看门狗 / 35s 晚发闸 / 冻结上限),或标记写成时已晚于晚发闸。日志 WARN `[ZoneTravel][SqlBarrier] player=<P> sql_barrier_waits=<n> ended_by="<收口原因>": the frozen snapshot's two SQL ACKs did not catch up with the pending save in time (go/db slow or stalled) (metric=sql_barrier_expired)`,同一交接同时计入 `aborted` 或 `mark_sent_destroyed` | **恒 0**;非 0 = go/db 停滞,对照 go/db 的 DBTask 积压 |
  | `sql_owner_rejected`(v3.0)| **独立终态**:标记脚本回 -1 / -2(Redis 归属已明确废黜本冻结代次),不解冻、不存盘,按废黜销毁(`DestroyDeposedPlayer(…, "handoff_sql_owner_rejected")`)。不累计冻结时长 | **恒 0**;非 0 = 交接期间归属被别人推进(并发接管 / 回档工具),逐条查 |
  | `rollback_unconfirmed`(两段回执,2026-11-10)| 判定表 **B5′**:取证读到的回执是本次标记原文的**待确认形态**(`pending:<E>:<ms>`)—— scene_manager 把交接回滚到本节点(推路由失败或铸造没确认落盘),回滚本身还没确认落盘(`zone-redis-regression-guard-20261022.md` §4.3.4)。**不采纳**,按"标记已发出"收口(`[ZoneTravel][MarkSentDestroy] … site=travel_rollback_unconfirmed`,tip + 踢线 34 + 不存盘销毁,同时计入 `mark_sent_destroyed`)。日志 WARN `[ZoneTravel][RollbackAdopt] player <P> was rolled back to this node with a pending receipt (pending:<E>:<ms>): the rollback is not confirmed durable yet; not adopting owner_epoch <E'> (…, metric=rollback_unconfirmed)`。计数口径同 B6(销毁被推迟时不计) | 基线 0;非 0 = Redis 刷盘或副本落后、或 Kafka 写满超时期间发生过交接,对照 scene_manager 的 `owner_epoch_rollback_receipt_total{site="rollback"}`(`pending` = 没确认到份数,`not_sent` = 预算不够没发) |

  平均冻结时长 v2.5 起 = `frozen_ms_total / (granted + resolved_in_place + aborted + mark_sent_destroyed)`(`mark_sent_destroyed` 也累计冻结时长)。
- `[OwnerEpoch] stale_owner_write_rejected=… home_zone_unknown=… owner_epoch_unknown=…` —— WARN,**任一非 0 才打**(`cpp/libs/services/scene/core/system/redis.cpp:75-81`)。所以"恒 0"的证据是**这行日志从头到尾没出现**。
- **(v2.4)`[ExitPersist] exit_superseded=… exit_intent_missing=… exit_resave=… exit_resave_capped=… exit_exhausted_rekick=… exit_fastpath_deferred=… exit_client_msg_rejected=… exit_deposed_on_reentry=…`** —— INFO,累计值,30s、有变化才打,进程内第一次有玩家退出后开始(`player_lifecycle.cpp:333-340`,定时器由 `EnsureExitStatsTimer` 自挂,**不在** `redis.cpp`)。期望:`exit_superseded` / `exit_intent_missing` / `exit_resave_capped` 恒 0;`exit_resave` 偶发(退出存盘在途时实体又变了);`exit_client_msg_rejected` 在断线瞬间客户端在途包多时会涨,正常;`exit_deposed_on_reentry` 非 0 = 有旧实体被判废黜后丢弃重载(退出被保留到租约之后 / 活僵尸),记录 player_id。
- **(v2.4)`[ExitRelease] attempted=… skip_disabled=… skip_entity_invalid=… skip_intent_missing=… skip_cause=… skip_suppressed_release=… skip_suppressed_identity=… skip_suppressed_unspecified=… skip_relocate=… skip_handoff_inflight=… skip_epoch_unknown=… skip_identity_conflict=… written=… epoch_moved=… failed=… inherit_absent=… inherit_deleted_older=… inherit_deleted_exact=… inherit_kept_newer=… inherit_deleted_malformed=… inherit_epoch_mismatch=… inherit_reply_error=… inherit_reply_lost=… inherit_failed=… inherit_refused=… inherit_rewritten=… inherit_rewrite_skipped=… inherit_rewrite_failed=… inherit_rewrite_dropped_node_holds=… inherit_rewrite_dropped_newer_load=… superseded=… inherit_rewrite_superseded=…`** —— INFO,同上(`player_lifecycle.cpp:274-303`)。*2026-12-05:`inherit_rewrite_handed_over` 改名 `inherit_rewrite_dropped_newer_load`(位置不变)= 被放弃那一轮的确认应答晚到、本节点有更新一轮载入在途时丢弃补写(不转交),从这天起才真正计数,原名恒为 0。A2′ 2026-10-23 起只读核对、不删键,`inherit_deleted_older` / `inherit_deleted_exact` / `inherit_kept_newer` / `inherit_deleted_malformed` 恒为 0,`inherit_absent` 就是核对通过的次数。**2026-10-23 行尾追加 `superseded` / `inherit_rewrite_superseded`:A1′ / A2′ 放弃补写返回 -2,本次消费的原 H 已被更新的登记 / 撤销 / 发布轮换(`handoff_fence`),不写是对的;此前这类情形混在 `epoch_moved` / `inherit_rewrite_skipped` 里。*`attempted` = 判定为"写"的次数,写成功看 `written`。期望:干净断线 `attempted`≈`written`,`failed` / `inherit_epoch_mismatch` / `inherit_refused` 稳态恒 0;ReleasePlayer 引起的退出计 `skip_cause`(正常);`skip_epoch_unknown` 非 0 = 还有 owner_epoch 为 0 的存量玩家。**M12 口径**:v2.4 起 `enter_scene_rejected_total{reason="handoff_pending_stale_marker"}` 会混入"上一任的释放标记还在、而新铸落点没载入"的登录重试,排查先对照本行的 `written` / `inherit_*` 与 CPP-2 症状,压测复盘把两类分开统计。*2026-12-07:A2′ 结果名表改为 `inherit_confirmed=… inherit_stale=… inherit_reply_error=… inherit_reply_lost=…`(确认脚本只回 0 / -1;契约之外的整数计 `inherit_reply_error`、按未确认重发),`inherit_rewrite*` 六项随载入放弃补写(M7)退役删除,行尾是 `inherit_failed=… inherit_refused=… superseded=…`。上文期望里的 `inherit_epoch_mismatch` 读作 `inherit_stale`。见设计文档「2026-12-07 A2′ 结果码收口与 M7 退役」节。* *2026-12-07 改名(见设计文档「2026-12-07 A2′ 改名」):上面这几种结果名与行尾计数现为 `fence_confirmed=… fence_confirm_stale=… fence_confirm_reply_error=… fence_confirm_reply_lost=…`,行尾 `fence_confirm_failed=… fence_confirm_refused=… superseded=…`;`fence_confirm_refused` 只计 A2′ 闸门的拒绝(建实体阶段的预检拒绝不再混进来)。本行期望里的 `inherit_refused` / `inherit_epoch_mismatch` 分别读作 `fence_confirm_refused` / `fence_confirm_stale`。*
- **(v2.7,CPP-3)`[RelocateConfirm] dispatch=… void_client_gone=… void_session_replaced=… untracked_overflow=… cancelled_on_reentry=… ticket_dropped_deposed=… reply_verified=… reply_ignored=… transport_failed=… not_sent=… mark_write_timeout=… reply_timeout=… verify_deferred=… settle_waits=… granted=… moved_elsewhere=… landed_here=… superseded=… indeterminate=… kick_verified=… kick_unverified=… gave_up_unverified=… push_sent=… push_gate_gone=… push_gate_replaced=… push_no_client=… credential_none=… credential_keep_existing=… credential_skip_local_holder=… credential_skip_identity=… credential_skip_dev_bypass=… credential_attempted=… credential_written=… credential_epoch_moved=… credential_failed=… credential_superseded=… hosted_resent=…`** —— INFO,累计值,30s、有变化才打(`player_lifecycle.cpp` `EnsureExitStatsTimer` / `FormatRelocateConfirmStats`;计数定义在 `player_lifecycle.h` 的 `relocate_confirm_stats`)。疏散 / 排空改派的待确认表(场景 V)。读法:
  - `dispatch` = 票据没作废、进入派发的次数(含表满未跟踪与没发出去的);`void_*` = 票据作废、没发改派。
  - 每条被跟踪的改派最终恰好落进八个结局之一:`granted` / `moved_elsewhere` / `landed_here` / `superseded` / `indeterminate`(都不踢)、`kick_verified` / `kick_unverified`(踢)、`gave_up_unverified`(读不到又不敢踢)。
  - `kick_verified + kick_unverified` = 六个 `credential_<动作>` 之和(因踢线前本地复核改判为 `landed_here` / `superseded` 的不计);`credential_attempted` = `credential_written + credential_epoch_moved + credential_failed + credential_superseded + 在途`(`credential_superseded` 2026-10-23 追加在行尾:补写返回 -2,条目缓存的原 H 已被轮换,典型是改派自己已写成 F)。
  - ~~`credential_attempted` 与 `[ExitRelease]` 行的 `inherit_rewritten` **可以同时 +1**(载入被放弃时 A2′ 的补写排在本项核实之后,两边各写一次同代标记,无害),不要判成异常。~~ *2026-12-07:A2′ 放弃补写已退役,`inherit_rewritten` 已删,本条作废。*
  - `landed_here` 只表示实体已在本节点建出且会话一致,不保证进了场景(缺口 RC-8)。
  - **健康期望**:`untracked_overflow`、`kick_unverified`、`gave_up_unverified`、`ticket_dropped_deposed` 恒 0;`kick_verified` 只在场景 V2 / V3 这类注入下非 0;`push_gate_gone` / `push_gate_replaced` 只在 gate 重启或整节点疏散时非 0。
  - **托管条目**(2026-11-12,离线托管的角色被排空 / 疏散,`docs/design/player-connection-lost-hold.md` §4.3):`push_no_client` 计的是托管条目的"踢线" —— 没有在场的客户端,只结清、不推送(`push_no_client` 只增不会伴随 tip / 34);它与 `push_sent` / `push_gate_*` 之和 = `kick_verified + kick_unverified`。`hosted_resent`(追加在行尾)= 托管条目读到仍在源场景、又能证明 scene_manager 没放行时重发的次数,每条至多 2 次;健康期望是只在排空期间偶发、且随后跟着 `granted`。`push_no_client` 持续增长说明托管角色被排空后搬不走(重发用尽或拒绝码不可重试),查同一 `seq` 的 `[RelocateConfirm] reply … error_code=` 行;这些角色不必等下次登录,源节点不再续在场心跳之后,player_locator 下一次续租时替他托管归位(2026-11-12,同文 §4.5,日志见下表 `LeaseMonitor: hosted character …` 一行)。
- **(2026-10-23,r2-lc#2 评审修一轮)`[ReleaseFence]` 行里会话结束凭证的几项** —— 这一行整体的口径见 `docs/design/location-release-binding.md` §3.7,本文只列与交接资格围栏相关的 key(`redis.cpp` 的 `[ReleaseFence]` 汇总,30s、有变化才打):
  - `credential_write` = 本节点完全不持有、判定可以写凭证的次数;之后先 `HGET handoff_fence` 读资格原件,核对结果计到 `credential_qualification_<qualified|read_failed|holder_appeared|no_qualification|malformed>`。`credential_write` = 五项之和 + 在途读。
  - 只有 `qualified` 才以读到的原件做 CAS(`kCredentialMarkLua`),结果计到 `credential_written` / `credential_epoch_moved` / `credential_superseded`(-2,读到的原件在 CAS 之前已被新的登记 / 撤销 / 发布轮换)/ `credential_failed`。`qualified` = 这四项之和 + 在途 CAS。
  - 逐条日志:`[ReleaseFence] session-ended credential: player=<P> owner_epoch=<E> fence_epoch=<e> fence_state=<H|F|R|none> fence_this_instance=<0|1> qualification=<结论>; …`。`no_qualification` 打 WARN(`metric=credential_qualification_no_qualification`),`malformed` 打 ERROR,`read_failed` 打 WARN,其余 INFO;CAS 的结果沿用 `[ExitRelease] mark written / mark not written / mark write failed … site=session_ended_credential`。
  - **健康期望**:`no_qualification` / `malformed` 恒 0,有增长时整行升 WARN。`no_qualification` 非 0 = location 指着一个活着却拿不出该代资格的节点,这条 location 要等玩家下次登录落回该节点重新登记,或持有节点死亡(设计文档 §3.3 残余 1;同号重启顶替的 GO-3 只认资格原件 E 等于 location E,救不了这一类,收口设计见 `location-release-binding.md` §17);**(v3.2)§17 已落码(未编译、未测试)**:scene_manager 请过释放、过了宽限(缺省 120s)之后,原子复核资格原件缺失或属于更早的代次(之前先按 E−1 围存档写权行),推进 owner_epoch 并删 location,计 `revoked_unqualified`(§2.3),之后这名玩家的 `no_qualification` 不再增长,演练见场景 **UQ**;`read_failed` 只在 zone Redis 不可用时出现;`superseded` 偶发(凭证读与 CAS 之间玩家恰好重登回本节点)。
- **(v2.5,C++ gate,CPP-2)`[SceneEntry] deferred=… recovered=… gave_up=… superseded=… session_closed=… player_changed=… pending=…`** —— INFO,gate 进程(`z<N>_gate*` 的日志),30s 一次、**计数或积压有变化才打**(`cpp/nodes/gate/handler/event/scene_entry_dispatch.cpp` `MaybeLogSummary`;前 6 项是累计值,`pending` 是当前还在补发的会话数)。含义:`deferred` = 进场转发第一次没交出去、转入补发(链路未就绪:没连上或握手未完成 / 节点找不到);`recovered` = 补发成功;`gave_up` = 超限放弃(推 3023 + 踢线 34 + 关连接);`superseded` = 补发期间来了新路由、整体替换;`session_closed` = 补发期间客户端连接已关、撤销;`player_changed` = 路由属于另一名角色、撤销。期望:健康栈基线 `gave_up=0`、`pending` 回到 0。2026-11-05 起链路就绪由通信层判定,汇总行不再有 `links_ready`,改看 §2.4 的 `Node link ready` 行。gate 的 `/metrics`(v3.1)目前只导出进程身份两项,这些计数没进 Prometheus,故障期间排障以这一行的 `pending` / `gave_up` 为准(原先逐条的 `RoutePlayer: scene node not found in registry` ERROR 已删)。

### 2.4 日志原文(grep 用)

**C++ scene**(`cpp/libs/services/scene/player/system/player_lifecycle.cpp`;日志文件见 §3.1):

| 片段 | 含义 | 行 |
|---|---|---|
| `[ZoneTravel] rejected: bad target zone` / `… scene_config_id is not a world map` / `… in battle` / `… in team` / `… scene change busy` | 同步拒绝,未改状态 | :1459 / :1475 / :1485 / :1495 / :1506 |
| `[ZoneTravel] handoff started for player <P> target_zone=<Z> (cross-zone)`(同 zone 为 `(same-zone cross-node)`)| 已冻结、已发起存盘 | :1602 |
| `[SavePlayer] Player <P> saved to Redis, DB write tasks enqueued (topic=db_task_zone_<home>, home_zone=<home>, owner_epoch=<E>, save_seq=<S>)` | 存盘已发;**topic 必须是 home_zone 的**,访客区也一样(CZ-2)。(2026-10-17,R7;已落码,未编译、未测试,待 Gemini 验证)只在两条 DBTask 都同步入队时才打,且只说明进了 librdkafka 本地队列、不等于 acks=all。**发送失败时这一行不出现**,改为依次出现 ERROR `[SavePlayer] Kafka send failed: player=<P> topic=… err=…`、汇总 ERROR `[SavePlayer] player <P>: not every DB write task was queued to Kafka (topic=…); … (metric=db_task_produce_rejected)`,再加 INFO `[SavePlayer] Player <P> saved to Redis, DB write tasks NOT all queued (see the ERROR above) (topic=…, owner_epoch=<E>, save_seq=<S>)`;看到这几行就按"发送失败"记录,不要拿 `NOT all queued` 那行当作存盘已发。核对 home_zone 的 topic 时 `NOT all queued` 那行同样带 `topic=`。**(2026-10-20 更正,已落码,未编译、未测试)**:成功这行降为 DEBUG,本地默认 INFO 看不到,取证见 §3.1 第 7 条;`NOT all queued` 那行 INFO 已删,发送失败只剩上面两种 ERROR,汇总 ERROR 现在带 `topic=` / `home_zone=` / `owner_epoch=` / `save_seq=`,核对 topic 改看它 | `SavePlayerImpl` 末尾(`publishDbTasks`)、`constants/player.h` 的 `GetDbTaskTopic` |
| `HandlePlayerAsyncSaved: Saving complete for player: <P>` | 存盘落地。**(2026-10-20)降为 DEBUG**,本地默认 INFO 看不到,调级方法与替代证据见 §3.1 第 7 条 | :339(行号已漂,在 `HandlePlayerAsyncSaved` 开头) |
| `[ZoneTravel] requested EnterScene for player <P> target_zone=…` | 标记已写、EnterScene 已发 | :1884 |
| `[ZoneTravel] handoff granted for player <P> -> gate <ip>:<port>; destroying source-side entity` + `[travel_redirect] local entity for player <P> destroyed without persisting (ownership handed over)` | 跨 zone 放行,源实体销毁 | :2126、:1405 |
| `[ZoneTravel] same-zone handoff granted for player <P>: owner_epoch <E> -> <E'> (<ownership>); destroying source-side entity` + `[scene_handoff_granted] …` | 同 zone 跨节点放行。GO-2 起 `<E'>` 后多了 `(<ownership>)`(`travel_outcome::OwnershipName`,放行一支取 `moved_elsewhere` / `returned_to_self` / `location_unknown`),整行比对要带上 | `JudgeTravelOutcomeReply` |
| `[ZoneTravel] EnterScene rejected for player <P> code=<N> msg=…` | scene_manager 回了错误码。GO-2 起整行是 `… code=<N> msg=<…> owner_epoch_after_rollback=<n> corr=<N> correlated=0\|1`:`<n>` 只在 code=7 且 bump 回滚确认生效时非 0(= E+2),其余为 0。**它只进日志,不参与任何判定**(应答可能丢;回滚后第三方可凭转写标记铸出更新的值),去留仍由随后的取证裁决 | `HandleTravelEnterSceneReply` |
| `[ZoneTravel] handoff aborted for player <P>: <reason>; unfreezing and keeping player on this node` | 交接未成,解冻 + 回失败 tip。`<reason>` 取值(v2.5):`handoff save did not land in time` / `handoff dispatch window closed before the mark was sent`(v2.5 晚发闸 `set_mark` 阶段,前一行是 `[ZoneTravel][DispatchWindow] … stage=set_mark`)/ `handoff freeze cap reached before the handoff mark was sent`(v2.5 冻结上限的「SET 没发出」一支,前一行是 `[ZoneTravel][FreezeCap] … action=unfreeze`,**应恒不出现**;*2026-12-05:现行代码这一支已不走 Abort、不打这两行,改为不存盘销毁,见日志表的 `[handoff_revocation_unconfirmed_at_freeze_cap]` 行*)/ `owner_epoch unknown (0), which role admission should have refused`(按构造不可达;2026-12-05 之前的二进制原文是 `owner_epoch unknown (0); route chain not upgraded`)/ `zone redis not connected` / `handoff mark write failed` / `redis command dispatch failed` / `scene_manager rejected` / `EnterScene reply timed out` / `reply without redirect` / `handoff mark write result unknown`(SET 应答为空、核实后 epoch 未变)。**不该出现**的两条防御分支:`could not force a save before writing the handoff mark`、`mark-sent conclusion reached without a sent handoff mark`。**v2.5 删去** `no live gate session` / `no SceneManager node reachable`:SET 已 OK 之后这两种情形不再解冻,改走 `[ZoneTravel][MarkSentDestroy]`(见下方 v2.5 表);SM 不可达改在冻结之前同步拒绝(`handoff not started … no SceneManager node reachable`)。v2.5 之后的二进制里再见到这两条旧 reason = 跑的是旧二进制。(GO-2)被单调回滚回本节点并采纳时,前一行是 `[ZoneTravel][RollbackAdopt] … adopting and unfreezing (metric=rolled_back_adopted)`,reason 仍是上面透传来的那几种 | `AbortTravelHandoff`;reason 出处以 `grep -n 'AbortTravelHandoff(' player_lifecycle.cpp` 为准,本文不再抄行号(GO-2 之后漂了一轮)。`handoff mark write failed` 在 `HandleTravelMarkWriteRejected`(前一行是 ERROR `[ZoneTravel] SET handoff mark failed for player <P> requested_at_ms=<ms> err=<Redis 错误>`:SET 被 Redis 明确回 ERROR = 没执行,按"SET 未发出"解冻,见下方 GO-2 表);`scene_manager rejected` / `EnterScene reply timed out` / `reply without redirect` / `handoff mark write result unknown` 由调用方传给 `ResolveTravelOutcome`,再由 `JudgeTravelOutcomeReply` 的两处透传(B4 归属未变 / B5 采纳回滚)|
| `[ZoneTravel] handoff resolved in place for player <P>: …; ownership unchanged, unfreezing silently` | 同 zone 重发后落回本节点,不算失败 | :2156 |
| `[ZoneTravel] cannot verify travel outcome for player <P> (<reason>): zone redis unavailable; keeping the player frozen, the freeze sweep retries` | Redis 不通,判不清去留 → **保持冻结**,由 1s 冻结扫描重做,最多到 70s 冻结上限,之后按「标记已发出」收口(*2026-12-22 起;此前是重挂 30s 看门狗,文案结尾为 `and re-arming the watchdog`*)。Redis 断着时扫描不重做、不打日志,所以这一行每次交接通常只出一次,连上之后最迟 1s 再判。同一处置的另一行:取证 EVAL 当场发不出去时是 ERROR `[ZoneTravel] redis command dispatch failed while verifying travel outcome for player <P>; keeping the player frozen, the freeze sweep retries`。三种"判不清"(Redis 未连接 / 命令发不出去 / 下面的脚本失败)都各计一次 `verify_deferred`,对应判定表 B2 | `ResolveTravelOutcome` |
| `[ZoneTravel] cannot resume player <P> after revocation (<reason>): zone redis unavailable; keeping the player frozen, the freeze sweep retries` / `[ZoneTravel] redis command dispatch failed while resuming player <P> after revocation; …` / `[ZoneTravel] resume after revocation failed or returned a malformed reply for player <P> (<reason>[, err=<Redis 错误>]); …` | ERROR(2026-12-07 新增)。判定表 B4 / B5 已判出、恢复脚本 `kResumeFenceLua`(R→新 H)结果未知 → **保持冻结**、各计一次 `verify_deferred`,由 1s 冻结扫描按同一候选重发(对已落地的同一候选幂等;*2026-12-22 之前是重挂 30s 看门狗*);终局仍归 70s 冻结上限。此前这一步不重发,一次丢包就冻满上限被销毁 + 踢线 | `ResumeTravelAfterRevocation` |
| `[ZoneTravel] resume after revocation refused for player <P> (<reason>, result=0); keeping the player frozen until the freeze cap` | WARN(2026-12-07 新增)。恢复脚本明确拒绝(owner_epoch / location 已变、又有新标记、原件已被轮换):不重发,冻结到上限按「标记已发出」收口 | `ResumeTravelAfterRevocation` |
| `[ZoneTravel] handoff revocation outcome unknown for player <P> (<reason>[, err=<Redis 错误>]); keeping the player frozen, the freeze sweep replays the same candidate` | WARN(2026-12-07 新增)。交接放弃时的撤销(`kRevokeFenceLua`,原 H / 发布的 F → 新 H)空应答或 ERROR:保持冻结,1s 冻结扫描按已固定的同一候选重放(对已落地的同一候选幂等回 1),回 1 后打上面的 `handoff aborted …` 并解冻。Redis 未连接 / 命令没发出时不打这一行,同样由扫描重放。回 0(原资格已被轮换 / owner_epoch 已推进)不打这一行、不再重放,冻结到上限。修前这一步没人重放,一次丢包就冻满 70s 被销毁 + 踢线 | `AbortTravelHandoff` / `EnforceTravelFreezeCaps`(cross-zone-scene-travel.md「2026-12-07 撤销结果未知重放」) |
| `[ZoneTravel] travel outcome judge script failed or returned a malformed reply for player <P> (<reason>, evidence=<e>[, err=<Redis 错误>]); keeping the player frozen, the freeze sweep retries` | ERROR,同上;Redis 一直报错时每秒一行(取证失败 / 应答形状不对)。GO-2(a812187e8)起取证是**一条**原子 EVAL,现为 `handoff_sql_barrier::kJudgeOutcomeLua`(不带 `#!lua`):原件仍是本次的 H / F / R 时先撤成 R、删本族标记,再读 owner_epoch + location;原件已被别人取代时一个字节不写、只回读数(2026-12-08 起,之前回 `err=HANDOFF outcome superseded`)。Redis 回 ERROR(键型或资格记录写坏 `HANDOFF outcome …`;只读副本 / MISCONF / OOM 时撤资格那一处写被拒、脚本中止,什么也没写;ACL 拒 EVAL)时带 `err=`。旧文案 `MGET owner_epoch/location failed or malformed …`(2026-09-21 起)与更早的 `GET owner_epoch failed …` 都已不存在,再见到 = 跑的是旧二进制;重做时沿用首次记下的应答证据 | `JudgeTravelOutcomeReply` |
| `[ZoneTravel] SET handoff mark result unknown for player <P> (connection dropped before reply); keeping the player frozen until it is verified` | SET 回调拿到空 reply(连接断了,**可能已写入**)| :1807 |
| `[ZoneTravel] travel for player <P> was granted although the reply was lost/failed (<reason>, evidence=<e>): owner_epoch <E> -> <E'> (<ownership>); destroying source-side entity` + `[travel_granted_without_reply] … (local state abandoned)` | 应答丢了 / 失败但其实已放行。`evidence` ∈ `failed` / `no_reply` / `mark_write_unknown` / `anomalous`(`succeeded` 走同 zone 放行那一行,GO-2 起那一行同样多了 `(<ownership>)`)。`(<ownership>)` 是 GO-2(a812187e8)加的判定表结论:`moved_elsewhere`(B8,location 在别处或是等待落点)/ `location_unknown`(B9)/ `returned_to_self`(B7,前面另有一行 `… (metric=returned_after_grant)`)。**排障以 `evidence=` 为准**:看门狗核实时 `<reason>` 仍写 `EnterScene reply timed out`,但若应答其实已到,`evidence` 打印的是应答带来的证据 | `JudgeTravelOutcomeReply` |
| `[ZoneTravel][ClientReset] player <P> (<reason>, evidence=<e>): owner_epoch <E> -> <E'>, location awaits placement in zone <Z>; sending tip 3027 + KickPlayer so the client re-logs in` | 紧跟上一行之后、`[travel_granted_without_reply]` 之前:跨 zone、证据 `failed` / `no_reply`、实体没在退出、location 是本次交接的等待落点 → 给客户端发 tip 3027 + 踢线 34,`granted_client_reset` +1(设计文档 §12.5.6)| `JudgeTravelOutcomeReply` |
| `[ZoneTravel][ClientReset] not resetting client of player <P> (<reason>, evidence=<e>): <why>; target_zone=<Z> owner_epoch=<E'>; destroying only` | 跨 zone 且证据符合、但运行期条件不满足,只销毁不踢。`<why>` ∈ `player is exiting (UnregisterPlayer) …` / `location missing or unparsable` / `location is not this handoff's awaiting placement (epoch advanced by another request)`。**后者出现时要记录**:说明 epoch 是被别的请求推进的(同一会话迟到的同 zone 换图 / 顶号)| `JudgeTravelOutcomeReply` |
| `[ZoneTravel] re-entry with newer owner_epoch … hit a stale in-handoff entity …` + `[handoff_superseded_by_reentry] …` | 应答丢失后玩家又被派回本节点,旧实体先销毁再重载 | :1727 |
| `[ZoneTravel] EnterScene reply for player <P> but entity is gone (exited during travel); ignoring` | 退出优先之后才到的应答 | :2023 |
| `[ZoneTravel] handoff mark landed but travel intent is gone/replaced for player <P>; not requesting EnterScene` | 标记落地时交接已作废 | :1819 |
| `HandlePlayerAsyncSaved: player <P> is exiting; dropping in-flight zone travel intent (exit wins)` | **退出优先**(标记还没写的那一支)| :359 |
| `[SavePlayer] skip: zone travel handoff already requested for player <P>` → `HandleExitGameNode: player <P> already persisted (dirty-save fast path); finishing exit inline` → `FinishExitAfterPersist: player <P> exited during ownership handoff; dropping handoff intent (exit wins) handoff_mark_written=<0\|1>` | **退出优先**(标记已写的那一支,随后 `DEL` 标记)| :1184、:800、:850 |
| `FinishExitAfterPersist: orphan PlayerFrozenComp without handoff intent` | **不该出现**:有路径漏摘 Frozen | :884 |
| `HandlePlayerSaveRejected: owner_epoch CAS rejected save for player <P> … (metric=stale_owner_write_rejected)` | **不该出现**:曾经双主 | :1369 |
| `[gRPC] ReleasePlayer: player <P> has an ownership handoff in flight; leaving the outcome to the EnterScene reply / watchdog` | 交接中收到 ReleasePlayer,不处理 | `cpp/nodes/scene/handler/grpc/scene_node_service.cpp` `SceneNodeGrpcImpl::HandleReleasePlayer` |
| `[EmergencyRelocate] node identity lost; persisting and relocating <N> online player(s) to the main world` / `[EmergencyRelocate] requested main-world re-home for player <P>` / `[EmergencyRelocate] zone redis unavailable; handoff mark not written …` / `[SceneDrain] draining scene entity …` | 整节点疏散 / 单场景排空(也写 handoff 标记;GO-2 起是 owner_epoch **条件写**:Redis 里的 owner_epoch 仍等于本实体缓存值才写,不再无条件 `SET`,见下方 GO-2 表)| :959 / :1098 / :1038 / :980 |
| `HandlePlayerAsyncLoaded: Loading player <P>` / `Destroying player: <P>` | 哪个进程载入 / 销毁了该玩家(判"同一时刻只有一个持有者"用)| :1088 / :1621(v2.4 行号)|

**C++ scene —— v2.4 新增(Z1 修复 / 断线释放标记 A′,设计文档 §12.6.10;行号为 2026-09-21 工作树)**:

| 片段 | 含义 | 行 |
|---|---|---|
| `HandleExitGameNode: Player <P> is exiting the scene node (cause=<c>)` | 退出发起。`<c>` ∈ `client_disconnect` / `node_shutdown` / `scene_drain` / `identity_conflict` / `released_by_transfer` / `unspecified` | `player_lifecycle.cpp:1743` |
| `Player marked for unregistration: <P> (cause=<c>, resave_rounds=<n>)` | **v2.4 起这行只在退出收敛、即将销毁时打**(以前在退出发起时打);其后紧跟 `Player session removed` → `Destroying player: <P>`。另两种形态 `(converged on re-save, …)` / `(converged on exhausted re-kick)` | :1312、:1342、:1778 |
| `HandlePlayerAsyncSaved: exiting player <P> changed while its exit save was in flight (…); re-saving before destroying, round <k>/5 (metric=exit_resave)` | 落地内容 ≠ 当前内存,更新快照后重存(M1) | :1323 |
| `HandlePlayerAsyncSaved: exiting player <P> did not converge after <n> re-save round(s) …; keeping the entity … (metric=exit_resave_capped)` | ERROR。**不该出现**:还有未识别的逐帧改动源,实体 fail-closed 保留 | :1355 |
| `HandlePlayerAsyncSaved: exit of player <P> superseded by a newer session <S> (…); keeping the entity (metric=exit_superseded)` | WARN。**不该出现**(正常重连在 EnterScene 第 0 步就摘了退出标记)。修复前二进制对应的旧文案是 `ignoring stale UnregisterPlayer … live session …` —— **v2.4 之后的二进制里再见到它 = 跑的是旧二进制** | :1274 |
| `HandlePlayerAsyncSaved: exiting player <P> has UnregisterPlayer but no PlayerExitIntentComp; … (fail-closed, metric=exit_intent_missing)` | ERROR。**不该出现** | :1289 |
| `HandleExitGameNode: player <P> matches its last persisted snapshot but still has an unsettled save; forcing a real save … (metric=exit_fastpath_deferred)` | 快路径被 M4 拦下,改走真实存盘 | :1830 |
| `HandleReentry: player <P> re-entered with owner_epoch <N> while a stale exiting\|live entity (cached <E>) was still retained; discarding it … (metric=exit_deposed_on_reentry)` | 旧实体被判废黜(N ≥ E+2),丢弃后从 Redis 重载 | :2868 |
| `[ExitRelease] mark written player=<P> mark=<E>:<ms> site=exit_release` | A1′ 写成功。**是 Redis 异步应答,出现在 `Destroying player` 之后** | :683 |
| `[ExitRelease] mark not written player=<P> … : owner_epoch moved on` / `[ExitRelease] mark write failed player=<P> … reason=<r> (not retried)` | epoch 已前移(不写是对的)/ 失败(WARN,不重试)。~~`site=inherit_rewrite` 的同款行是 A2′ 放弃补写~~(2026-12-07 退役,不再出现) | :687 / :661、:691、:706 |
| `[ExitRelease] not writing release mark player=<P> reason=<skip_*> cause=<c> owner_epoch=<E>` | INFO:压制 / 改派 / 交接在途 / 身份不确认 / 意图缺失;`skip_cause` / `skip_disabled` / `skip_epoch_unknown` / `skip_entity_invalid` 只打 DEBUG,看汇总行 | :762 / :757 |
| `[ExitRelease] SCENE_EXIT_RELEASE_MARK=<raw> -> on\|off` | 进程内第一次用到开关时打一次(`SCENE_DEV_UNSAFE_CROSS_NODE_HANDOFF` 同款) | :537 |
| `[ExitRelease][FenceConfirm] player=<P> epoch=<N> result=fence_confirmed` | A2′ 核对通过(INFO):owner_epoch 仍是路由的 E、资格仍是本轮登记的原 H。继承标记已由入场登记删掉,同节点 / 跨节点重登都是这一个结果。*2026-12-07 之前的 `inherit_absent` / `inherit_deleted_older` / `inherit_deleted_exact` / `inherit_kept_newer` / `inherit_deleted_malformed` 都读作它* | `HandleFenceConfirmReply` |
| `[ExitRelease][FenceConfirm] player=<P> epoch=<N> result=fence_confirm_stale\|fence_confirm_reply_error\|fence_confirm_reply_lost …` / `… confirm failed … will retry` | `fence_confirm_stale` = 确认脚本回 -1(登记之后资格又被取代),随后 `refusing entry … reason=holder qualification is stale (confirm returned -1)`;`fence_confirm_reply_error`(ERROR / 非整数 / 契约之外的整数)与 `fence_confirm_reply_lost`(空应答)= 未确认,有上限重发(WARN)。*旧名 `inherit_epoch_mismatch` 读作 `fence_confirm_stale`* | `HandleFenceConfirmReply` / `ScheduleFenceConfirmRetry` |
| `[PendingEnter] refusing entry player=<P> owner_epoch=<N> session=<S> reason=<r> fence_confirm_attempts=<n> hosted=<0\|1>` | ERROR,拒建实体、客户端收 3023。A2′ 的拒绝(reason 为 `holder qualification is stale (confirm returned -1)` / `fence confirm kept failing` / `fence confirm deadline passed` / `no fence confirm for this owner_epoch`)计 `fence_confirm_refused`;建实体阶段的拒绝(`target scene missing or entry not permitted` / `actor network id unavailable` / `new player entry did not complete`)不计。*2026-12-07 改名之前的二进制打 `[ExitRelease][FenceConfirm] refusing entry … (metric=fence_confirm_refused)`,建实体阶段的拒绝也混在 `fence_confirm_refused` 里* | `RefusePendingEntry` / `RefuseEntryOnFenceConfirm` |
| `[ExitRelease][FenceConfirm] pending entry for player <P> carries no owner_epoch, which role admission should have refused; the confirm will fail and the entry will be refused` | ERROR,按构造不可达(owner_epoch 为 0 的路由在角色登记就被拒);出现即有 bug。*2026-12-05 前的旧文案 `route … carries no owner_epoch; clearing marks up to the current owner_epoch instead` 不再出现* | `BeginFenceConfirm` |
| `HandlePlayerAsyncLoaded: player <P> loaded; waiting for the fence confirm (A2') of owner_epoch <N> before creating the entity` | 闸门等 A2′ 应答。*2026-12-07 改名之前的二进制打 `waiting for the inherited-mark clear of …`* | :1125 |
| `Shutdown drain progress: redis_player_saves=… kafka_messages=… remaining_players=… exit_release_marks=…` | 停机 drain 进度,多了 A1′ 在途数 | `cpp/nodes/scene/main.cpp:218-221` |

**C++ scene —— v2.5 新增(冻结硬上限 / 晚发闸 /「标记已发出」统一收口 / 快路径补写,设计文档「交接冻结硬上限 + 晚发闸 +『标记已发出』统一收口」一节;出处只写 `player_lifecycle.cpp` 里的函数名,不写行号——v2.5 初稿抄的行号在 GO-2 进 main(a812187e8)后已整体漂移,要定位就 grep 片段原文)**:

| 片段 | 含义 | 出处 |
|---|---|---|
| `[ZoneTravel] handoff not started for player <P>: no SceneManager node reachable` | WARN。冻结**之前**的 SM 预检:同步拒绝,**没有** `handoff started`、不冻结、不计 `started`,客户端立刻收到失败 tip(跨 zone `kZoneTravelTargetBusy`,同 zone `kEnterSceneFailed`)。K-SM 杀得太早(SM 已从注册表摘掉)时就是这一行 | `StartTravelHandoff` |
| `[ZoneTravel] handoff of player <P> matches its last persisted snapshot but still has an unsettled save; forcing a real save before writing the handoff mark (metric=handoff_fastpath_forced)` | INFO。快路径补写:同 key 还有更早的存盘在途 / 排队,改走一次真实存盘,落地(`Saving complete`)后才写标记。保证"SET 发出 ⇒ Redis 里已是冻结那一刻的状态"。`handoff_fastpath_forced` +1。同函数里的 ERROR `… could not force a save while an older save is unsettled; not writing the handoff mark` **不该出现** | `StartTravelHandoff` |
| `[ZoneTravel][DispatchWindow] player=<P> stage=set_mark frozen_ms=<ms>: handoff save landed too late to verify ownership before the freeze cap; not writing the mark` | WARN。交接存盘晚于 35s 才落地:不写标记,随后 `handoff aborted … handoff dispatch window closed before the mark was sent`(解冻 + tip)。`dispatch_window_closed`+1、`aborted`+1。30s 存盘看门狗正常先到,出现 = 它没按时触发(loop 长时间阻塞把 muduo 定时器推迟了等)| `BeginTravelHandoff` |
| `[ZoneTravel][SqlBarrier] player=<P> waiting for the frozen snapshot's two SQL ACKs to catch up …` / `[ZoneTravel][SqlBarrier] player=<P> sql_barrier_waits=<n> ended_by="<r>": … did not catch up with the pending save in time …` | (v3.0)INFO 开始等 / WARN 等到收口仍没追平。前者每次交接最多一行,后者每次交接最多一行;后者紧跟或紧邻 `handoff aborted` / `[ZoneTravel][MarkSentDestroy]`。计数见 `[TravelHandoff]` 的 `sql_barrier_waited` / `sql_barrier_expired` | `BeginTravelHandoff` / `ReportSqlBarrierExpiry` |
| `[EnterGameNode] target scene check refused entry player=<P> session=<S> scene_id=<id> code=<N>; pushing kEnterSceneFailed to the client` / `[InitPlayerFromAllData] target scene check refused entry …` / `[EnterScene] target scene check refused entry …` | (v3.0,CL-C1)WARN。入场预检失败:原码只进日志,客户端一律收 3023(`kEnterSceneFailed`,login 契约),不再收到 3000 / 1005 而干等 60s | `HandleEnterGameNode` / `InitPlayerFromAllData` / `EnterScene` |
| `[ZoneTravel][DispatchWindow] player=<P> stage=enter_scene frozen_ms=<ms>: handoff mark reply arrived too late to verify ownership before the freeze cap; not sending EnterScene` | WARN。SET 的 OK 晚于 35s 才到:标记已写,**不许解冻**,不发 EnterScene,紧跟 `[ZoneTravel][MarkSentDestroy] … site=travel_dispatch_window`。`dispatch_window_closed`+1、`mark_sent_destroyed`+1。场景 H2 | `PublishAndEnterTravel` |
| `[ZoneTravel] no live gate session for player <P> after the handoff mark was written; not sending EnterScene` / `[ZoneTravel] no SceneManager node reachable for player <P> after the handoff mark was written; not sending EnterScene` | WARN。SET 已 OK 之后才发现没有 gate 会话 / 没有 SM(后者只剩"SM 恰好在 SET 往返那几毫秒里消失"的窄窗口),紧跟 `[MarkSentDestroy] … site=travel_no_gate_session`(只销毁不踢)/ `site=travel_no_scene_manager`。v2.4 及以前这两种是 `handoff aborted … no live gate session / no SceneManager node reachable`(解冻)| `PublishAndEnterTravel` |
| `[handoff_revocation_unconfirmed_at_freeze_cap] local entity for player <P> destroyed without persisting (local state abandoned)` | WARN。冻结满 70s、SET 从没发出,而交接资格的撤销(`AbortTravelHandoff` 先发的 `kRevokeFenceLua`)一直没确认:不解冻。有未落定的存盘先等它落定(`destroy_deferred_unsettled_save`+1,每次交接只计一次),然后会话还在就 tip(`kEnterSceneFailed`)+ 踢线 34,不存盘销毁。`freeze_cap_reached`+1、`aborted`+1。30s 存盘看门狗正常先到,**应恒不出现**;*2026-12-07 起撤销结果未知由 1s 扫描重放,这一行只剩"zone Redis 连续不可用到上限"或"撤销回 0"两种来源*。*2026-12-05 改写:原来这里写的 `[ZoneTravel][FreezeCap] … action=unfreeze … unfreezing with a failure tip` 现行代码已不打* | `ExpireTravelFreeze`(`kDestroyMarkNeverSent`) |
| `[ZoneTravel][MarkSentDestroy] player=<P> site=<site> target_zone=<Z>(cross-zone\|same-zone) mark=<E>:<ms> enter_scene_sent=0\|1 corr=<N> evidence=<e> frozen_ms=<ms> exiting=0\|1 kick=0\|1: handoff mark already sent and ownership cannot be verified here; destroying without persisting (ownership UNKNOWN, not confirmed moved)` | **新终态**:SET 已发出、归属在本节点核实不了 →(`kick=1` 时)tip + 踢线 34 → 不存盘销毁。`site` ∈ `travel_freeze_cap`(**ERROR**:两道看门狗与晚发闸都没能收敛)/ `travel_dispatch_window` / `travel_no_gate_session` / `travel_no_scene_manager`(WARN)/ `travel_receipt_anomaly`(**ERROR**,GO-2 判定表 B6,a812187e8 起:取证读到本次标记原文的回滚回执、交叉校验却不过,前一行是 `[ZoneTravel][RollbackAdopt] … not adopting (metric=rollback_receipt_anomaly)`,**应恒不出现**)。注意 `target_zone=<Z>` 与括号之间**没有空格**。`enter_scene_sent` 按关联号是否非 0 判出;`corr` 是交接那条 EnterScene 的关联号(没发出为 0);`evidence` 是应答 / 核实记到组件上的证据(`succeeded` / `failed` / `mark_write_unknown` / `anomalous`),**从没收到任何应答时是 `none`**(`no_reply` 不会出现在这里);`kick` = 实体不在退出中且 gate 会话仍活着,tip 与 34 的 `reason.id` 相同:跨 zone `kZoneTravelTargetBusy`(3027),同 zone `kEnterSceneFailed`(3023)。计数:`mark_sent_destroyed`+1;`kick=1` 时 `mark_sent_client_reset`+1;`site=travel_freeze_cap` 时 `freeze_cap_reached`+1;`site=travel_receipt_anomaly` 时 `rollback_receipt_anomaly`+1。**不发任何 Redis 命令、不撤回标记**:留下的标记起断线释放标记(A1′)的作用。**例外 `site=travel_receipt_anomaly`**:取证脚本在同一原子步骤里已删掉本族标记(原标记 `E:t` 与转写出来的 `E+2:t`),Redis 里没有可当 A1′ 用的标记;踢线后重登若被挑到别的节点,会一直回 `ErrHandoffPending`,直到 location 被 LeaveScene 清掉或挑回本节点。只伤活性,且 B6 按设计应恒为 0 | `ConcludeHandoffAfterMarkSent` |
| `[travel_freeze_cap] local entity for player <P> destroyed without persisting (local state abandoned)`(方括号里是 site 名,另四种为 `[travel_dispatch_window]` / `[travel_no_gate_session]` / `[travel_no_scene_manager]` / `[travel_receipt_anomaly]`)| WARN,出现在上一行之后,中间隔着 `Removing player session: sessionId = …`(site=travel_no_gate_session 时可能是 ERROR `RemovePlayerSession: PlayerSessionSnapshotComp not found …`)和 `Destroying player: <P>`(`DestroyDeposedPlayer` 的顺序是摘场景 → `RemovePlayerSession` → `DestroyPlayer` → 打这行)。**这是沿用下来的原文**(`DestroyDeposedPlayer` 在 routine=false 时的固定文案),在这里的实际含义是「**归属未知**」,不是"已确认交出去";判读以上一行的 `(ownership UNKNOWN, not confirmed moved)` 为准 | `DestroyDeposedPlayer` |
| `[ZoneTravel][MarkSentDestroy] player=<P> site=<site>: unsettled save still pending; deferring destroy until it lands (metric=destroy_deferred_unsettled_save)` | ERROR,每次交接最多一条。该玩家还有未落地的存盘 → 推迟销毁(此刻销毁,那笔写随后落地会把盘改回中间态)。这是冻结越过 70s 的**唯一允许的例外**;快路径补写之后按代码推理不可达,**出现即保留证据** | `ConcludeHandoffAfterMarkSent` |
| `[ZoneTravel][MarkSentDestroy] player=<P> site=<site>: called although the handoff mark was never sent (requested_at_ms=0); unfreezing instead` | ERROR,**不该出现**(前置条件被破坏,按 SET 未发出一侧解冻)| `ConcludeHandoffAfterMarkSent` |
| `[ZoneTravel][FreezeCap] handoff of player <P> has no monotonic freeze stamp; stamping it now (metric=freeze_unstamped)` | ERROR,**不该出现**:某条挂交接组件的路径漏写了单调冻结起点;就地补记,只会晚处置、不会提前销毁 | `ElapsedSinceFreeze` |
| `[ZoneTravel] handoff watchdog fired <N>ms before its monotonic deadline (wall clock stepped forward?); re-arming (metric=watchdog_early_fire)` | WARN。存盘 / 应答看门狗被 muduo 提前 >1s 唤醒,按剩余时间重挂。muduo 定时器已按单调时钟到期(2026-10-16),正常不出现;出现 = 链进来的 muduo 没带单调时钟改动且墙钟前跳过,见 §6 FC-1 | `RunAtMonotonic` |

**C++ scene —— GO-2 根治(owner_epoch 严格单调)的取证、采纳与条件写(v2.6 汇总;设计文档 §13.7,代码注释里写作 §12.8;出处只写函数名,除注明外都在 `player_lifecycle.cpp`;全部未编译)**:

handoff 标记的 SET 发出之后,"保留实体又解冻"的出口**只有三条**:判定表 B4(取证读到 owner_epoch 没变 → `handoff aborted …` / `handoff resolved in place …`)、判定表 B5(读到本次标记原文的回滚回执并通过交叉校验 → 下表第一行),以及同一代 SET 被 Redis 明确回 ERROR(SET 没执行,按"未发出"处理 → 下表 `SET handoff mark failed`)。其余一律不解冻:要么保持冻结(取证没有结果,1s 冻结扫描重做),要么不存盘销毁。"放行后又回到本节点"(判定表 B7)**不会**被判成回滚。

| 片段 | 含义 | 出处 |
|---|---|---|
| `[ZoneTravel][RollbackAdopt] player <P> handoff was rolled back to this node (receipt=<E>:<ms>, <reason>, evidence=<e>): owner_epoch <E> -> <E+2>; adopting and unfreezing (metric=rolled_back_adopted)` | WARN,判定表 **B5**。取证脚本删掉本族标记后读到:location 里的回滚回执逐字节等于本次标记原文、owner_epoch == 标记 epoch + 2 == location 记的 epoch、location 指回本节点本 zone。采纳 E+2(写进实体缓存)→ 解冻 → 强制存盘一次。`receipt=` 必须等于 scene_manager 那行 `[RouteRollback] … receipt="…"` 的值;`<reason>` 是 `scene_manager rejected`(7 号应答到了,`evidence=failed`)或 `EnterScene reply timed out`(应答丢了,看门狗取证,`evidence=no_reply`)。随后依次是 `[ZoneTravel] handoff aborted for player <P>: <reason>; unfreezing and keeping player on this node`(`evidence=succeeded` 时是 `handoff resolved in place …`)与 `[SavePlayer] Player <P> saved to Redis, DB write tasks enqueued (topic=…, owner_epoch=<E+2>)`。`rolled_back_adopted`+1 | `JudgeTravelOutcomeReply` |
| `[ZoneTravel][RollbackAdopt] player <P> rollback receipt matches this handoff (<E>:<ms>) but the cross-check failed: cached_epoch=<a> mark_epoch=<b> redis_epoch=<c> location_epoch=<d> location_on_self=0\|1 (<reason>, evidence=<e>); not adopting (metric=rollback_receipt_anomaly)` | ERROR,判定表 **B6**,**应恒不出现**。回执是本次标记原文,但 `b == a`、`c == b + 2 == d`、`location_on_self=1` 三项里有不成立的(哪一项从这一行直接读出;`c=0` = owner_epoch 键被淘汰)。不采纳、不解冻,紧跟 `[ZoneTravel][MarkSentDestroy] … site=travel_receipt_anomaly … kick=0\|1`(tip + 踢线 34 + 不存盘销毁;该玩家还有未落地存盘时是 `… deferring destroy until it lands`,这一次不计数)| `JudgeTravelOutcomeReply` |
| `[ZoneTravel][RollbackAdopt] player <P> was rolled back to this node with a pending receipt (pending:<E>:<ms>): the rollback is not confirmed durable yet; not adopting owner_epoch <E'> (cached_epoch=<a>, <reason>, evidence=<e>, metric=rollback_unconfirmed)` | WARN,判定表 **B5′**(两段回执,2026-11-10)。scene_manager 回滚了这次交接(推路由失败或铸造没确认落盘),回滚还没确认落盘:**不采纳、不解冻**,随后是 `[MarkSentDestroy] … site=travel_rollback_unconfirmed`(tip + 34 + 不存盘销毁,冻结时的状态已落盘)。对照 scene_manager 同一玩家的 `[RollbackReceipt] rollback not confirmed durable; leaving the receipt pending`。玩家重登落回本节点时 scene_manager 先确认落盘再下发 epoch(`[RollbackReceipt] site=enter …`);持续出现 = Redis 刷盘或副本落后 |
| `[ZoneTravel][RollbackAdopt] player <P> was rolled back to this node (receipt=…) but has no PlayerOwnerEpochComp to adopt owner_epoch <E+2> into; concluding as a receipt anomaly (metric=rollback_receipt_anomaly)` / `[ZoneTravel][RollbackAdopt] player <P> adopted owner_epoch <E+2> but the forced save was not issued` | ERROR,两条按构造不可达的防御分支,**不该出现**。前者按 B6 收口(同上一行);后者只是少了采纳后的那次强制存盘,下一次周期存盘会补上,不丢数据 | `JudgeTravelOutcomeReply` |
| `[ZoneTravel] player <P> location points back to this node but owner_epoch moved <E> -> <E'> without this handoff's rollback receipt (receipt=<回执原文,可为空>, <reason>, evidence=<e>); treating it as granted, not unfreezing (metric=returned_after_grant)` | WARN,判定表 **B7**。epoch 变了、location 指回本节点本 zone,但回执为空或不是本次标记原文:**不解冻**,沿用"已放行"分支不存盘销毁、不踢线;路由若随后到达本节点,按"无实体"从盘上重新加载(零损失)。随后是 `… was granted although the reply was lost/failed … (returned_to_self)`(同 zone 且 `evidence=succeeded` 时是 `same-zone handoff granted … (returned_to_self)`);跨 zone 且证据为 `failed` / `no_reply` 时还有一行 `[ZoneTravel][ClientReset] not resetting client … location is not this handoff's awaiting placement (epoch advanced by another request) …`(location 指向活节点,不是等待落点,所以不踢)。`returned_after_grant`+1 | `JudgeTravelOutcomeReply` |
| `[ZoneTravel] SET handoff mark failed for player <P> requested_at_ms=<ms> err=<Redis 错误>` | ERROR。写标记的 SET 被 Redis 明确回 ERROR(READONLY / LOADING / ACL 拒绝等)= SET 没执行、盘上没有这份标记:随后 `handoff aborted … handoff mark write failed`(解冻 + tip,不登记撤回)。只处置**同一代**交接;应答属于上一代交接时是 WARN `[ZoneTravel] SET handoff mark failed for player <P> requested_at_ms=<ms> err=<…>, but that handoff generation is no longer in flight (current=<ms'>); ignoring the late reply`,什么都不动 | `HandleTravelMarkWriteRejected`(头文件写明:公开只为单测能直接验证代际判断,业务代码不要调)|
| `[ZoneTravel] ResolveTravelOutcome called for player <P> (<reason>) before the handoff mark was sent (requested_at_ms=0); leaving the handoff to the save watchdog / freeze cap` | ERROR,按构造不可达,**不该出现**(调用方都在 SET 发出之后才进来)。**已登记的偏离**:判定表 A1 对"SET 未发出"写的是解冻,这里只打 ERROR 就返回、不调 `AbortTravelHandoff`,玩家保持冻结,由 30s 存盘看门狗兜底:它先撤销交接资格,Redis 回 1 才解冻;撤销一直确认不了的,到 70s 冻结上限的"标记未发出"一支不解冻,等存盘落定之后不存盘销毁并踢线 34(2026-12-05 起) —— 安全方向,代价是晚解冻,或被踢线后重登 | `ResolveTravelOutcome` |
| `[EmergencyRelocate] handoff mark not written for player <P> mark=<E>:<ms>: owner_epoch moved on (e.g. rolled back past this node's cached epoch); keeping the existing mark, requesting re-home anyway (scene_manager decides)` | INFO。疏散 / 排空改派的标记是条件写(`handoff_sql_barrier::kReleaseMarkLua`,同时 CAS 实体缓存的原 H;*2026-12-07 之前经别名 `kLuaWriteIfOwnerEpoch` 引用*),Redis 里的 owner_epoch 已不等于本实体缓存的 E(典型:归属刚被单调回滚成 E+2、本节点还没取证)→ 不写,保留已有的转写标记 `"E+2:<ms>"`,改派照发,由 scene_manager 的换手门凭转写标记裁决。写失败是 ERROR `[EmergencyRelocate] conditional handoff mark write failed for player <P> mark=<E>:<ms>…; requesting re-home anyway (scene_manager decides)`。*(v2.7:CPP-3 已落码(设计文档「CPP-3 疏散 / 排空改派的待确认表」一节),这两行原文未变。写的结局同时记在下方 v2.7 表的 `[RelocateConfirm] sent … mark_write=epoch_moved\|failed`;"requesting re-home anyway" 现在有一个例外 —— 写标记的回调到达时这次改派已有去向,则打 `[RelocateConfirm] not sending … entry already moved on`、不再发 EnterScene。改派之后的确认与收口见下方 v2.7 表)* | `DispatchEmergencyRelocate` |

**C++ scene —— v2.5 新增(EnterScene 应答关联号 + gRPC 失败回调;设计文档「EnterScene 应答关联号」一节、`docs/design/grpc-muduo-transport.md`)**:

v2.5 起 scene 发出的每条 EnterScene 都带 `correlation_id`(scene_manager 回显),应答按号分发(`player_id` 只用来找实体)。交接相关的行都多了号:`[ZoneTravel] requested EnterScene for player <P> … session=<S> corr=<N>`、`[ZoneTravel] handoff granted for player <P> -> gate …; destroying source-side entity corr=<N> correlated=1`、`[ZoneTravel] EnterScene rejected for player <P> code=<c> msg=… owner_epoch_after_rollback=<n> corr=<N> correlated=0|1`(`owner_epoch_after_rollback=` 是 GO-2 加的,只进日志)、`[ZoneTravel] same-zone handoff reply for player <P> corr=<N> correlated=0|1; verifying outcome`。**判读**:`requested EnterScene` 的 `corr` 必须等于随后那条应答行的 `corr`,且 `correlated=1`;`correlated=0` = 旧版 scene_manager(退回按 `player_id`,同时 `reply_uncorrelated` 在涨)。上表各行的前缀不变,旧的 grep 口径仍可用。

| 片段 | 含义 | 出处 |
|---|---|---|
| `[EnterSceneReply] scene_manager did not echo correlation_id;falling back to matching replies by player_id(first seen player=<P>);subsequent replies of this kind only increment reply_uncorrelated without per-reply warnings` | WARN,每线程只打一次。= 有 scene_manager 是旧二进制,或有发送点绕过了统一出口。本批全栈二进制下**不该出现**。原文两个分号之后、`player_id` 与括号之间都**没有空格**,grep 时照抄 | `DispatchEnterSceneReply` |
| `[EnterSceneReply] dropped unmatched reply player=<P> corr=<N> route=unmatched handoff_tag=<T> scene_change_tag=<S> error_code=<c> has_redirect=0\|1` | INFO,`reply_unmatched`+1。有等待者但号对不上、且是拒绝 / 重定向 / 发生在交接期间的应答被丢弃(上一代交接 / 被顶替的请求 / 超过在途 TTL 才到的)。外来的 redirect 只记录、不销毁 | `DispatchEnterSceneReply` |
| `[EnterSceneReply] invariant broken: scene-change reply while a handoff is in flight, player=<P> … ; dropping` / `[ZoneTravel] invariant broken: travel reply routed without an issued handoff EnterScene, player=<P> …` | ERROR,**不该出现**(前者同时 `reply_unmatched`+1)| `DispatchEnterSceneReply`、`HandleTravelEnterSceneReply` |
| `[ZoneTravel] handoff EnterScene transport failure for player <P> corr=<N> (<method> code=<grpc code> msg=<…>); outcome unknown, leaving the verdict to the reply watchdog / freeze cap` | WARN。**2026-09-28 起生成的 gRPC 客户端对非 OK 状态也通知调用方；2026-10-17 删除全局处理器后，统一以非 OK 完成每次调用回调**(deadline:`bin/etc/base_deploy_config.yaml` `GrpcClient.CallDeadlineMs.SceneManagerNodeService` = 10000ms = 服务端 `Timeout` 8000 + 2000)。交接路径上传输失败 = **结果未知**:只记这一行,不当失败证据、不提前核实、不计任何数,去留仍由 30s 应答看门狗 / 70s 上限按 `owner_epoch` 裁决。K-SM 下常见 `code=14`(UNAVAILABLE)或 `code=4`(DEADLINE_EXCEEDED)| `DispatchEnterSceneTransportFailure` |
| `[ZoneTravel] EnterScene transport failure for player <P> scene_id=… scene_conf_id=… corr=<N> (…); notifying the client` / `[ZoneTravel] team-follow EnterScene transport failure for player <P> …; player stays in the current scene` | 普通换图(不是交接)的传输失败:释放在途槽;玩家发起的回专用码 `kEnterSceneServerBusy`(3028,"服务器繁忙,请稍后再试";d970a050f 起,此前是 `kServiceUnavailable`)—— 不断言失败(scene_manager 可能已执行、路由随后到达),只让客户端结束等待;队伍跟随只记日志。在途槽 TTL v2.5 起 = SceneManager deadline + 1000ms(旧的 5s 小于服务端 8s、同一玩家可能两条 EnterScene 并行的窗口已随之消除)| `DispatchEnterSceneTransportFailure` |

**C++ scene —— v2.7 新增(CPP-3 疏散 / 排空改派的待确认表;设计文档「CPP-3 疏散 / 排空改派的待确认表」一节;出处一律写函数名,都在 `player_lifecycle.cpp`,判定在 `relocate_confirm.h`;代码未编译、以下均未实跑)**:

取值名表(同时是日志取值与 `[RelocateConfirm]` 汇总行的 key,`relocate_confirm.h`):阶段 `mark_writing` / `awaiting_reply` / `verifying` / `landing`;证据 `not_sent` / `reply_rejected` / `reply_succeeded` / `no_reply` / `transport_failed` / `landing_abandoned` / `landing_timeout`(`resolved` 与 `backlog entry` 两行另有一个只在日志里出现的取值 `none`,见下表 `resolved` 行);期望 `at_source` / `at_this_node`;读数 `absent` / `unchanged` / `moved_here` / `moved_elsewhere` / `indeterminate`(没有读数时日志里是 `unread`);结局 `granted` / `moved_elsewhere` / `landed_here` / `superseded` / `indeterminate` / `kick_verified` / `kick_unverified` / `gave_up_unverified`;推送 `sent` / `gate_gone` / `gate_replaced`;写标记 `not_attempted` / `pending` / `written` / `epoch_moved` / `failed`;凭证 `none` / `keep_existing` / `skip_local_holder` / `skip_identity` / `skip_dev_bypass` / `attempted`。

| 片段 | 含义 | 出处 |
|---|---|---|
| `[RelocateConfirm] tracking player=<P> seq=<n> session=<s> gate=<g> owner_epoch=<E> source_scene=<id> mark=<E>:<ms> earlier_reply_possible=0\|1`(没尝试写标记时 `mark=none`)| INFO。票据被消费,登记进待确认表。`earlier_reply_possible=1` = 本节点替他发的更早 EnterScene 还可能被 scene_manager 处理(三个来源:退出优先作废的交接;在途的普通换图;同一玩家上一次改派的条目还没收口、名下请求结局未定),这条改派的核实要等到 settle | `DispatchEmergencyRelocate` |
| `[RelocateConfirm] untracked player=<P> reason=table_full pending=<n> (metric=untracked_overflow)` | ERROR。表满(8192),这次改派按旧行为发出、不跟踪。**应恒不出现** | `DispatchEmergencyRelocate` |
| `[RelocateConfirm] ticket voided player=<P> decision=void_client_gone\|void_session_replaced ticket_session=<s> current_session=<s>` | INFO。票据作废(本次退出期间客户端已断线 / 实体当前会话已不是发票时那一条),不发改派,由 A1′ 接手 | `DispatchEmergencyRelocate` |
| `[RelocateConfirm] cancelled on reentry player=<P> session=<s> (metric=cancelled_on_reentry)` | INFO。进场路由回到本节点,还没派发的票据作废。例外:整节点疏散中、带着票据那同一条有效会话、且被打断的那次退出没有记过客户端断线的进场**不**作废(票据留给他下一次退出去消费,通常是节点最后的退出收尾),这时打的是下一行 | `ReconcileRelocateOnReentry` |
| `[RelocateConfirm] ticket kept on reentry player=<P> session=<s> (node is evacuating; left for the next exit to consume)` | INFO。上一行的例外:票据保留,不计任何计数。之后它要么被消费(`tracking …` / `ticket voided …`),要么随"废黜实体后重载"删掉(`ticket dropped …`)| `ReconcileRelocateOnReentry` |
| `[RelocateConfirm] ticket dropped player=<P> site=<reasonTag>: entity destroyed as deposed before its exit converged; not relocating, not kicking (metric=ticket_dropped_deposed)` | WARN。带票据的退出实体被按"废黜"销毁:不改派、不踢(缺口 RC-6)| `DestroyDeposedPlayer` |
| `[RelocateConfirm] not sending player=<P> seq=<n> phase=<阶段 或 gone>: entry already moved on` | INFO。写标记的回调到达时这次改派已有去向(已结清 / 已落回本节点 / 已超时转核实),不再发 EnterScene | `TrackRelocateDispatch` |
| `[RelocateConfirm] sent player=<P> seq=<n> corr=<c> mark_write=<写标记> settle_ms=<ms> reply_wait_ms=<ms>` | INFO。EnterScene 已交给 gRPC。当前配置下 `settle_ms=15000 reply_wait_ms=30000`。同一次改派还有一行既有的 `[EmergencyRelocate] requested main-world re-home for player <P> (session=…, gate=…, corr=<c>)` | `TrackRelocateDispatch` |
| `[EmergencyRelocate] no SceneManager node reachable; player <P> was not re-homed, will verify and kick` | ERROR。scene_manager 注册表为空,改派没发出去,随后按 `not_sent` 核实并踢。未被跟踪(表满)的改派仍是旧原文 `…; player <P> keeps its gate session and has to re-enter through the normal login flow` | `SendEmergencyRelocateEnterScene` |
| `[RelocateConfirm] reply player=<P> seq=<n> corr=<c> error_code=<code> epoch_after_rollback=<n> evidence=reply_succeeded\|reply_rejected` | INFO。认领到本次改派的应答,转核实。**应答从不直接定案**。被拒时紧跟一条既有的 ERROR `SceneManager.EnterScene error: player=<P> corr=<c> code=<code> msg=…`(code=18 时是 INFO `SceneManager.EnterScene deferred (handoff pending): …`),是预期日志 | `ClaimRelocateEnterSceneReply` |
| `[RelocateConfirm] reply ignored player=<P> seq=<n> corr=<c> phase=<阶段> error_code=<code>` | INFO。认领了但条目已不在等应答(已有证据在核实 / 已落回本节点),只记一笔。`reply_ignored` +1 | `ClaimRelocateEnterSceneReply` |
| `[RelocateConfirm] reply for player=<P> seq=<n> corr=<c> carries a cross-zone redirect, which a same-zone relocate should never get; verifying anyway` | WARN。**不该出现**(改派的目标就是本 zone)| `ClaimRelocateEnterSceneReply` |
| `[RelocateConfirm] transport failure player=<P> seq=<n> corr=<c> (<reason>); outcome unknown, verifying after settle` | WARN。改派的 EnterScene 传输失败(deadline 到期 / 连接被重置)= 结果未知,等到 settle 才读。`transport_failed` +1 | `ClaimRelocateTransportFailure` |
| `[RelocateConfirm] transport failure ignored player=<P> seq=<n> corr=<c> phase=<阶段> (<reason>)` | INFO。条目已不在等完成通知(例如进场路由已先把他带回本节点)。同样计 `transport_failed` +1 | `ClaimRelocateTransportFailure` |
| `[RelocateConfirm] verify player=<P> seq=<n> gen=<g> evidence=<证据> expectation=<期望>` | 本轮第一次是 INFO,之后的重试是 DEBUG(Redis 连得上但脚本被拒时每条条目每秒重发一次,不逐次打 INFO)。发出一次核实读(只读脚本,一次读回 owner_epoch / location / handoff)| `SendRelocateVerify` |
| `[RelocateConfirm] verify deferred player=<P> seq=<n> reason=redis_unavailable\|dispatch_failed\|reply_lost\|reply_error\|malformed`(`reply_error` 时末尾另带 ` err=<Redis 原文>`)| 本轮第一次没读到是 WARN,之后的重试失败是 DEBUG。核实推迟 1s 重试;连续 10s 读不到按"无法核实"处置。`verify_deferred` +1 | `DeferRelocateVerify` |
| `[RelocateConfirm] waiting for settle player=<P> seq=<n> evidence=<证据> verdict=<读数 或 unread> settle_in_ms=<ms>` | INFO。等到 settle 再读 / 再踢:`verdict=unread` = 结果未知或还有请求结局未定,settle 之前不读;带读数 = 读到"没变"但现在还不许踢。`settle_waits` +1 | `SendRelocateVerify` / `HandleRelocateVerifyReply` |
| `[RelocateConfirm] landing player=<P> seq=<n> reentered=0\|1` | INFO。转入"落地等载入":`reentered=1` = 进场路由带着票据那条会话回到了本节点;`reentered=0` = 核实读到落在本节点的另一个场景,路由还没到。同一次载入的重复路由只打 DEBUG `[RelocateConfirm] duplicate route for a landing entry, player=<P> seq=<n>; deadline unchanged` | `ReconcileRelocateOnReentry` / `HandleRelocateVerifyReply` |
| `[RelocateConfirm] resolved player=<P> seq=<n> outcome=<结局> evidence=<证据> verdict=<读数 或 unread> reply_code=<code> unsettled=0\|1 age_ms=<ms>` | 结清、**不踢**。`granted` / `moved_elsewhere` / `landed_here` 是 INFO;`superseded` / `indeterminate` 是 WARN;`gave_up_unverified` 是 **ERROR**(读不到、又不能排除已被放行:这条会话可能还挂着,本节点不敢踢)。`reply_code` 与 `unsettled` 用来给 `gave_up_unverified` 排障:分得出是"还有请求结局未定"还是"拒绝码不在可以盲踢的白名单里"。**已发出**(关联号非 0)但从没进过核实就结清的条目(例如等应答时被进场路由直接带进落地,随后 `landed_here`)打 `evidence=none`;还没发出的(仍在 `mark_writing`,或写标记途中就被带进落地的)仍打 `not_sent`(`resolved` 行没有 `phase` 字段,看同一 `seq` 之前有没有 `sent` 行来区分;`backlog entry` 行自带 `phase=`,打法相同) | `ConcludeRelocateWithoutKick` |
| `[RelocateConfirm] kick player=<P> seq=<n> outcome=kick_verified\|kick_unverified push=<推送> credential=<凭证> credential_epoch=<X> session=<s> evidence=<证据> verdict=<读数 或 unread> reply_code=<code> hosted=0\|1 hosted_resends=<n> age_ms=<ms>` | tip 3023(`kEnterSceneFailed`)+ 踢线 34。`kick_verified` 且 `push=sent` 是 WARN,其余 **ERROR**(没核实就踢,或踢线没推出去、客户端仍卡着)。`kick_unverified` 恒为 `verdict=unread credential=none credential_epoch=0`。`hosted=1`(离线托管的角色,2026-11-12)时 `push=no_client`:不推 tip / 34,只结清;`kick_verified` 是 WARN,`kick_unverified` 是 ERROR;`hosted_resends` = 结清前已重发的次数 | `KickRelocatedSession` |
| `[RelocateConfirm] hosted relocate not placed player=<P> seq=<n> evidence=<证据> verdict=unchanged reply_code=<code> resends=<i>/2; re-reading in <ms>ms and re-sending if still unplaced` / `[RelocateConfirm] re-sending hosted relocate player=<P> seq=<n> resend=<i>/2 scene_hint=<s> conf_hint=<c> (metric=hosted_resent)` | INFO / WARN。托管条目的有界重发(`relocate_confirm::ShouldResendHosted`):第一行是读到仍在源场景、定下重发并等 5 秒 / 20 秒;到点的那次核实仍没变才打第二行、真发。之后同一 `seq` 照常有 `sent` / `reply` / `verify` 行 | `HandleRelocateVerifyReply` / `ResendHostedRelocate` |
| `[HostedPlacementRetry] watching player=<P> scene=<s> owner_epoch=<E> …` → `attempt ended without an entity …; re-checking the placement in <ms>ms` → `retrying player=<P> … retry=<i>/3` → `landed` / `resolved reason=<读数结论>` / `gave up reason=<原因>` | 目标节点上托管落点的看护(`docs/design/player-connection-lost-hold.md` §4.4,2026-11-12):入场链没建出实体时按 5 / 20 / 60 秒退避,先读权威落点,仍指着本节点才重试。`gave up` 是 **ERROR**:这一刻角色不在世界里,数据在盘上;看护一结束本节点就不再续他的在场心跳,player_locator 下一次续租时替他托管归位(同文 §4.5),`reason=give_up_scene_gone`(提交之后目标场景被销毁)也由归位放回默认大世界。每行带 `watched_total` 等本线程累计数 | `SweepHostedPlacementRetries` / `HandleHostedPlacementReadReply`(`player_lifecycle.cpp`) |
| `[HostedPresence] hosted presence writes failed (player-domain Redis unreachable or refusing writes): failed_since_last_report=<n> not_sent_this_tick=<n> attempted_this_tick=<n>` | **ERROR**,每秒至多一条。离线托管角色的在场心跳(`player:{id}:hosted_presence`,同文 §4.5)写不上;写不上超过 60 秒,player_locator 会把这些角色当成没人负责、发托管归位 —— 同落点只是再投一次(幂等),撞换手门时释放带 `keep_held`、本节点的实体不动。持续出现先查本节点到玩家域 Redis 的连通 | `RefreshHostedPresence`(`player_lifecycle.cpp`,RedisSystem 1 秒节拍) |
| `LeaseMonitor: hosted character of player <P> has no responsible scene node; requesting hosted resume in zone <z> (session=<s> login_generation=<g> owner_revision=<r>)` → `hosted resume of player <P> placed in zone <z>` / `not placed yet: error_code=<code> …` / `refused by scene_manager (ownership revision no longer valid); return record dropped=…` / `failed (next lease renewal retries)` | player_locator 的托管归位(同文 §4.5):托管角色续租时在场心跳不在。`error_code=18` 时 scene_manager 同时有 `[EnterHolderRelease] session-ended release delivered … hosted_resume=true`,下一次续租多半放行;`17` = 死节点的再入屏障未到;`refused` = 角色被交易 / 封存 / 换号,不再归位。`cannot be resumed: verdict=record_malformed\|other_login\|no_zone` 是 **ERROR**(数据不一致) | `resumeHostedIfLost`(`go/player_locator/internal/logic/hosted_resume.go`) |
| `[ReleaseFence] session-ended release with keep_held: player <P> is held by this node; leaving the entity untouched …`;`[ReleaseFence]` 汇总行行尾 `session_ended_kept_held=<n>` | INFO。托管归位撞门时 scene_manager 请持有节点"不持有才补凭证",而本节点其实持有他(心跳没写上):按约定不动。偶发正常;持续增长看同节点的 `[HostedPresence]` | `HandleSessionEndedRelease`(`player_lifecycle.cpp`) |
| `[RelocateConfirm] kick withheld player=<P> seq=<n>: entity is back on this node, outcome=landed_here\|superseded` | 踢线前的本地复核:本节点此刻有他的有效实体就不踢、也不补写凭证。`landed_here` 是 INFO,`superseded` 是 WARN | `KickRelocatedSession` |
| `[RelocateConfirm] push: gate not found for session <s>` / `… RpcSession missing for session <s>` / `… gate not connected for session <s>` / `… gate instance replaced for session <s>` / `[RelocateConfirm] push: ticket has no bound session for player <P> (session=<s>)` | WARN。按会话推 tip / 踢线失败的具体原因;前三种与最后一种计 `push_gate_gone`,第四种计 `push_gate_replaced` | `PushToSessionViaGate` / `SendTipAndKickToSession` |
| `[ExitRelease] mark written player=<P> mark=<X>:<ms> site=relocate_refresh`(及同 site 的 `mark not written … owner_epoch moved on`、`mark not written … holder qualification superseded`、`mark write failed …`)| 踢线前的凭证兜底补写的结果(只在核实读到"没变"、Redis 里没有同代有效标记、本节点没有该玩家实体 / 载入、身份确认、dev 旁路关着时才写)。计到 `credential_written` / `credential_epoch_moved` / `credential_superseded` / `credential_failed` | `SendConditionalMarkWrite` |
| `[RelocateConfirm] backlog site=shutdown_drain total=<n> mark_writing=<n> awaiting_reply=<n> verifying=<n> landing=<n>` + 每条一行 `[RelocateConfirm] backlog entry player=<P> seq=<n> phase=<阶段> evidence=<证据> session=<s> hosted=0\|1 hosted_resends=<n> age_ms=<ms>` | WARN + INFO。停机 drain 第一次只剩待确认表时打一次;看门狗到期后这些条目被放弃、不踢 | `LogRelocateConfirmBacklog`(`cpp/nodes/scene/main.cpp` 调)|
| `Shutdown drain progress: … exit_release_marks=<n> relocate_confirms=<n>` | INFO。既有进度行末尾追加了 `relocate_confirms` | `cpp/nodes/scene/main.cpp` |
| `[RelocateConfirm] stale verify reply dropped player=<P> seq=<n> gen=<g> phase=<阶段 或 gone> in_flight=0\|1 entry_gen=<g>` | DEBUG。核实应答到达时条目已不在 / 已不在核实阶段 / 不在途 / 代际对不上,丢弃、不计数 | `HandleRelocateVerifyReply` |
| `[RelocateConfirm] entry of player <P> seq=<n> was replaced while in phase <阶段> (expected landing): …` / `[RelocateConfirm] verify reply for player <P> seq=<n> produced no action (verdict=…); leaving the entry to its verify deadline` / `[ExitRelease] CountMarkWrite called with an unknown site <n>; result not counted` | ERROR,**都不该出现**(契约被破坏 / 按构造不可达的防御分支),出现即保留证据 | `DispatchEmergencyRelocate` / `HandleRelocateVerifyReply` / `CountMarkWrite` |

**CPP-3 之后语义有变的既有日志**:`[ZoneTravel] EnterScene reply for player <P> but entity is gone (exited during travel); ignoring corr=…` 与 `[EnterSceneReply] EnterScene transport failure for player <P> but entity is gone; ignoring corr=…` 原文不变,但改派的应答 / 传输失败不再走到这里(被待确认表认领),只剩途中退出的玩家与没被跟踪(表满)的改派。`SendTipToPendingSession: gate not found for session <s>` / `… RpcSession missing for session <s>` 原文不变,新增第三条 `SendTipToPendingSession: gate not connected for session <s>`(此前这种情形只有 RpcSession 自己的 ERROR)。踢线后 gate 回发 ExitGame 时会出现一条既有的 ERROR `ProcessClientPlayerMessage: session id not found <s>, message id <id>`,是预期日志。

**scene_manager**(`go/scene_manager/internal/logic/`;末列自 2026-10-08 起一律写函数名、不再抄行号 —— `enterscenelogic.go` 此后(GO-2、10-08 合并远端等)整体后移,旧行号全部失效,要定位就按片段原文 grep):

| 片段 | 含义 | 出处 |
|---|---|---|
| `[Handoff] <site> temporarily rejected: source scene has not persisted marker for current ownership generation (retryable): player=… owner_epoch=… handoff="…"`(`<site>` = `scene handoff` / `cross-zone redirect`;这两个取值是调用方传进来的参数,2026-10-13 的日志英文化当时没改,之后已改成英文,2026-12-08 对着代码核对过;更早的二进制打中文 `场景交接` / `跨区重定向`)| 回 18。**Infof 不是 Errorf**:它是跨节点换图的常规第一跳 | `enterscenelogic.go` `requireHandoffCommitted` |
| `[Handoff] Source scene withdrew handoff marker during arrival…` / `[Handoff] Source scene withdrew handoff marker during cross-zone admission…` | 预检后、铸造前标记被撤回(回 18,reason=`handoff_pending_withdrawn`)| `EnterScene` 第 6 步 / `handleCrossZoneRedirect` |
| `[Handoff] Dev bypass AllowUnsafeCrossNodeHandoff=true; allowing without persisted marker or minting epoch` | **本 runbook 跑的时候不该出现**(出现 = 没切到生产口径)| `requireHandoffCommitted` |
| `Cross-zone detected: player <P> gate_zone=… target_zone=… place=<bool> mint=<bool>, redirecting` | 第一条腿开始(`handleCrossZoneRedirect` 的第一行)。离区放行(`place=true`)走到这一行之前,已经依次过了地图只读预检(`rejectTravelToUnopenedMap`)、归属查询(`resolveHomeZone`)与换手门(等待落点的再次重定向不过换手门)—— 任何一道拒了都**没有**这一行 | `handleCrossZoneRedirect` |
| `Cross-zone redirect failed for player <P>: no gate nodes available for zone <Z>` | 目标 zone 无 gate,回 1(msg `no gate available in target zone`),未改状态。挑 gate 排在 `Cross-zone detected` 之后:离区放行要先过上一行所列的三道检查,所以它只在"目标 zone **有**这张图的世界频道、etcd 里却没有任何 gate"时出现;目标 zone 根本不存在时停在地图预检上,走不到这里(场景 D1)| `enterscenelogic.go` `handleCrossZoneRedirect`;错误文案出自 `gate_redirect.go` `signRedirectToGate`(由 `AssignGateForZone` 调用;按文案 grep)|
| `Cross-zone handoff released: player=<P> target_zone=<Z> owner_epoch=<E'> minted=true (awaiting placement)` | 第一条腿放行,location 变成「等待落点」| `handleCrossZoneRedirect` |
| `Cross-zone redirect only (ownership unchanged): player=<P> target_zone=<Z>` | 只送连接,不动归属(R7)。v2.4 起(GO-5)访客在重连窗口内从归属区入口重登、location 落在别 zone 的具体节点上时走这里;**等待落点不再走这里**(R8 已被设计文档 §12.7 取代)| `handleCrossZoneRedirect` |
| `Failed to push redirect to gate (placed=true), rolling back location/epoch: …`(跨 zone 第一条腿)/ `Failed to route player <P> to gate, rolling back location/epoch/counts: …`(同 zone 落点第 7 步)| Kafka 发送失败(同步写、`MaxAttempts=1`、`WriteTimeout` 5s),随后回滚,回 7。应答上的 `owner_epoch_after_rollback` 只在 bump 回滚确认生效时非 0 | `enterscenelogic.go` `handleCrossZoneRedirect` / `EnterScene` 第 7 步(`rollbackEnterSceneAfterRouteFailure`)|
| `Failed to route reconnecting player <P> to gate: …`(第 4 步同落点重连)/ `Failed to push redirect to gate (placed=false), rolling back location/epoch: …`(只送连接的跨 zone 重定向)| Kafka 发送失败,同样回 7,但**本请求没写过落点,不回滚**:没有 `[RouteRollback]` 行、`enter_scene_rollback_total` 不动、应答的 `owner_epoch_after_rollback` 为 0,owner_epoch 与 location 前后一致。后一行的文案照写着 "rolling back",实际回滚调用在 `if placement.place` 里、**不执行** —— 以 `placed=false` 为准。第三种没写过落点的 7 是带 GateId 的请求进来时 Kafka 写入端未配置(`svcCtx.Kafka == nil`):scene_manager 不打日志,只在应答 msg 里写 `Kafka route writer is unavailable`(源 scene 的 `EnterScene rejected … code=7 msg=…` 行里能看到)。Kafka 暂停期间让玩家同落点重登就会撞到前一行。判据见 §5 第 6 条 | `EnterScene` 第 4 步 / `handleCrossZoneRedirect` / `EnterScene` 开头 |
| `[RouteRollback] outcome=rolled_back mode=bump player=<P> epoch=<E+1>-><E+2> receipt="<E>:<ms>" forwarded="<E+2>:<ms>"` | INFO(GO-2 新增)。铸造过的落点回滚成功:owner_epoch 再 `INCR` 一格、location 退回本次之前的值(记录里的 epoch 写成 E+2)。`receipt` = 本次铸造所凭的 handoff 标记原文,已写进恢复出的 location;`forwarded` = 转写后的标记(毫秒后缀与原标记逐字节相同)。两者都是空串 = 这次铸造不凭标记(首次落点 / 第二条腿 / 死节点接管),只前进 epoch、退(或删)location。**keep 回滚(没铸造的落点、同节点 epoch 0 的铸造)成功时只计数、不打日志** —— v2.5 及以前写的"`rolled_back` 只计数不打日志"现在只对 keep 成立 | `owner_epoch.go` `rollbackPlayerPlacement` |
| `[RouteRollback] outcome=already_rolled_back first rollback already applied (go-redis resent); treating as rolled back: player=<P> mode=bump epoch=<E+1>-><E+2>` / `[RouteRollback] outcome=superseded concurrent request advanced player location or epoch; skipping stale-state overwrite and player-count rollback: …` | 前者 INFO:同一条回滚 EVAL 被 go-redis 原样重发、首发其实已执行(只对 bump 识别;重放分支一个字节都不写,不会把源端已删的转写标记重新写活)。后者 Error:被并发请求推进,什么都没改 | `rollbackPlayerPlacement` |
| `[RouteRollback] outcome=marker_gone required handoff marker gone (target consumed token, or source scene confirmed / withdrew it); retaining arrival without player-count decrement: player=<P> epoch=<E+1> required_marker="<E>:<ms>"` | Error 级(go-zero logx 没有 WARN;GO-2 新增)。凭标记铸造的回滚发现标记已不是所凭那一份:**一个字节不动**,owner_epoch 停在 E+1、location 留在本次落点。偶发属正常竞态;两种来源的分辨方法见 §2.3 告警判读 | `rollbackPlayerPlacement` |
| `[RouteRollback] outcome=target_registered target scene already registered under the minted epoch (route was delivered despite the Kafka error); retaining arrival without player-count decrement: player=<P> epoch=<E+1>` | Error 级(2026-11-06 新增)。不凭标记铸造的回滚发现目标节点已在 E+1 下登记:**一个字节不动**,owner_epoch 停在 E+1、location 指向目标节点。偶发属正常竞态,判读见 §2.3 | `rollbackPlayerPlacement` |
| `[RouteRollback] outcome=fence_not_proof handoff_fence is ahead of the minted epoch or malformed (data inconsistency); not rolling back, arrival remains in Redis: player=<P> epoch=<E+1>` | Error,**不该出现**(玩家域 Redis 被回退 / 手工改过)。没有回滚,触发告警 `SceneManagerEnterSceneRollbackRedisError`,判读见 §2.3 | `rollbackPlayerPlacement` |
| `[HolderLease] location owner is gone from etcd but its process still renews the holder lease; not treating it as dead: player=<P> zone=<Z> site=<site> holder_instance=<UUID>` | Info(2026-11-12 新增)。持有节点从 etcd 消失、屏障已过,但持有进程还在续存活租约:不接管、不释放它的写权。同一名玩家每次重试一行;`holder_instance` 就是那台节点的进程实例号,按它找节点、查它到 etcd 的网络 | `holder_lease.go` `reportHolderLeaseBlocked` |
| `[HolderLease] cannot read the holder lease; not treating the location owner as dead: player=<P> zone=<Z> site=<site> err=…` | Error(2026-11-12 新增)。玩家域 Redis 读租约失败,按「持有进程还活着」处理,请求被可重试地拒绝 | 同上 |
| scene 侧:`[IdentityAtRisk] holder lease renewals failed (player-domain Redis unreachable or refusing writes): failed_since_last_report=<N> not_sent_this_tick=<M>; …` | Error(2026-11-12 新增),每秒至多一条。节点身份不确认期间续租没续上:租约过期之后 scene_manager 会照旧按判死接管,只剩每 5 秒的补存兜底 | `player_lifecycle.cpp` `RenewHolderLeasesAtRisk` |
| scene 侧:`[IdentityAtRisk] node identity confirmed again; keeping the 5s save cadence for another 30s because a takeover decided while it was unconfirmed may still land (metric=identity_at_risk_saves)`,30 秒后 `[IdentityAtRisk] recovery tail ends with this pass; back to the periodic save cadence` | Warn(2026-12-08 改)。节点身份恢复:补存再跑 30 秒恢复尾段,最后 5 秒那一轮每名玩家强制写一笔、核对写权还在。尾段里有玩家存盘被拒(`STALE_OWNER` / `NOT_HOLDER`)、实体按被废黜销毁属预期:恢复之前在途的判死释放落地了,丢失上限 5 秒(`player-save-direct-commit.md` §9 第 13 条)。以前恢复时打的是 `node identity confirmed again; back to the periodic save cadence`,按旧文案 grep 会漏 | `player_lifecycle.cpp` `RunIdentityAtRiskSaves` |
| `[RouteRollback] outcome=redis_error Redis error rolling back player location/epoch; execution uncertain, arrival may remain: player=<P> mode=… epoch=… epoch_after=… required_marker=… err=…`(另两种 `redis_error`:`… rollback Lua result not an integer; treating outcome as unknown: …` / `… rollback Lua returned value outside contract; treating outcome as unknown: …`)/ `[RouteRollback] outcome=plan_error rollback plan construction failed (unreachable by construction); no rollback or player-count decrement, arrival remains in Redis: player=<P> epoch=… minted=… required_marker=… err=…` | Error。回滚结果未知(`redis_error`)/ 根本没回滚(`plan_error`),都触发告警 `SceneManagerEnterSceneRollbackRedisError`,判读见 §2.3。没执行时:跨 zone 源 scene 会发 `[ZoneTravel][ClientReset]`,同 zone 玩家挂在哑连接上(已知限制);其实执行了时:源 scene `[ZoneTravel][RollbackAdopt] … adopting and unfreezing` | `rollbackPlayerPlacement` / `rollbackPlacementAfterPushFailure` |
| `[RouteRollback] Rollback Lua result differs from plan (Lua and Go contract diverged); treating as rolled back without returning epoch: player=<P> mode=… epoch=… epoch_after=… reply=…` | Error,**不该出现**(代码缺陷)。注意这一行**没有** `outcome=`,计数记在 `rolled_back`,应答的 `owner_epoch_after_rollback` 为 0 | `rollbackPlayerPlacement` |
| (上面各行的 grep 口径)| 回滚日志自 2026-09-21 起统一前缀 `[RouteRollback]`,**旧原文 `route 回滚玩家位置/epoch CAS 失败` / `route 回滚检测到…` 已不存在,按旧文案 grep 会漏**。口径:`"[RouteRollback] outcome="`(漏掉上一行那条没有 `outcome=` 的,另搜 `"[RouteRollback] Rollback Lua result differs from plan"`)。2026-10-13(`946ffd216d`)起 `outcome=<x>` 之后的说明文字已全部英文化,按此前的中文片段 grep 同样会漏 | — |
| `[Travel] Cross-zone travel rejected: target zone has no world channel for this map; no state changed: player=<P> gate_zone=<g> target_zone=<Z> map=requested map\|default world scene_conf_id=<c>`(`map=` 的两个取值是代码里的参数,2026-10-13 的日志英文化当时没改,之后已改成英文,2026-12-08 对着代码核对过;更早的二进制打中文 `指定地图` / `默认大世界`)| Error。第一条腿地图只读预检拒绝(`SCARD world_channels:{ctl:<Z>}:<c>` 为 0),回 1,msg 是 `no world channel for conf <c> in target zone <Z>; player state untouched`;`enter_scene_rejected_total{reason="travel_map_unavailable",zone_id="<Z>"}` +1。排在归属查询、换手门与 `Cross-zone detected` **之前**,一个字节都没改。请求没指定地图(conf = 0)时查的是默认大世界那一张。目标 zone 根本不存在时也停在这里(场景 D1)| `enterscenelogic.go` `rejectTravelToUnopenedMap`(调用点:`EnterScene` 第 2 步,`leavingZone` 时)|
| `[Travel] Pending destination map unavailable; falling back to default world` | 第二条腿地图回落(人必须能落地)| `EnterScene` 第 3 步 |
| `Location owner node confirmed dead and reentry barrier elapsed; treating as unowned: player=… dead_zone=… dead_node=…` | **属主接管**(§11.5)| `EnterScene` 第 1 步之后(`playerLocationOwnerDead` 为真)|
| `[OwnerReplaced] holder instance is gone from etcd while node <N> is now registered by instance <uuid>; reentry barrier <d> starts now: player=<P> zone=<Z> holder_instance=<uuid> owner_epoch=<E> suppressed=<n>` | (v3.0,GO-3)INFO。location 指向的节点号仍在册,但交接资格里盖章的持有实例已不在 etcd:本副本从此刻起算屏障,本次 EnterScene 回 17、一个字节不改(资格是 F 时例外:不拦,交给换手门凭标记判断)。本副本 watch 亲眼看到过它消失时没有这一行(直接按那一刻算)。同一实例 30s 内只打一行 | `playerLocationOwnerReplaced` |
| `[OwnerReplaced] Location owner process was replaced by a new process reusing its node id and the reentry barrier elapsed; treating as unowned: player=<P> zone=<Z> node=<N> scene=<id> owner_epoch=<E> …` | (v3.0)INFO。屏障已过,按无持有者落点,紧跟 `Player <P> entered scene … (… owner_epoch <E+1>)`;`enter_scene_owner_replaced_takeover_total` +1 | `EnterScene` |
| `[OwnerReplaced] cannot read the holder's handoff fence; keeping the location …` | (v3.0)ERROR。读资格原件失败,按"未被顶替"处理(不接管),走原有判定 | `playerLocationOwnerReplaced` |
| `[OwnerReplaced] etcd re-check failed; rejecting retryably without any write: player=<P> zone=<Z> node=<N> holder_instance=<uuid> suppressed=<n> err=…` | (v3.1 改)ERROR。etcd 复核读失败或超 500ms:本次 EnterScene 回 17、一个字节不改(不再沿用"未被顶替"去走同落点重连);LeaveScene 不算持有者已被顶替,location 保留到下次重试;`owner_replaced_recheck_total{result="error"}` +1。同一实例 30s 内只打一行,`suppressed=` 是期间压掉的条数 | `playerLocationOwnerReplaced` |
| `[OwnerReplaced] holder instance is still registered in etcd although this replica's mirror misses it; keeping the location …` | (v3.0)INFO。本副本镜像滞后,etcd 复核发现持有实例其实在册,不接管 | `playerLocationOwnerReplaced` |
| `[UnqualifiedRevoke] holder never qualified for the current owner_epoch; fenced it off (owner_epoch +1) and deleted the location: player=<P> site=<leave\|enter> holder_zone=<Z> holder_node=<N> scene=<id> owner_epoch=<E> location_epoch=<E> fence_epoch=<e\|none> fence_state=<H\|F\|R\|none> waited=<d> grace=<g> verdict=eligible outcome=revoked` | (v3.2,`location-release-binding.md` §17)ERROR(go-zero 没有 WARN 级)。资格原件缺失或属于更早的代次(`fence_epoch` < `owner_epoch`)、没有 E 代标记,已过宽限:存档写权行已先按 E−1 围好(11-05 起),owner_epoch 推进到 E+1、location 删除;`revoked_unqualified` +1。`site=leave` 时这次 LeaveScene 回成功(清理完成),`site=enter` 时照回 18、下一次重登按无持有者落点铸造 | `revokeUnqualifiedHolderOnLeave` / `revokeUnqualifiedHolderOnLogin` |
| `[UnqualifiedRevoke] not revoking: … verdict=<epoch_unproven\|qualified\|eligible> outcome=<空\|already_gone\|superseded\|epoch_moved\|fence_changed\|fence_not_proof\|marker_present>` | (v3.2)INFO。已过宽限但没有撤销:`qualified` = 资格原件属于 E(有进程在 E 下登记过,交给会话结束凭证 / GO-3);`epoch_unproven` = location 记的 E 与 owner_epoch 键不一致、键为 0 或缺键(11-05 起缺键不拿 location 记的值补,也不碰存档写权行);`eligible` 带 outcome = 撤销 Lua 复核不过、一个字节没写(`fence_changed` 多半是在途登记 / 采纳先落地)。宽限未过不打 | 同上 |
| `[UnqualifiedRevoke] handoff fence is malformed; not revoking: …` / `[UnqualifiedRevoke] handoff fence is ahead of owner_epoch, which no protocol writer produces; not revoking: … verdict=fence_ahead …` | (v3.2;第二行 11-05)ERROR,不撤销、location 保留。资格原件写坏,或原件代次比 owner_epoch 新:协议写者写出的代次都 ≤ owner_epoch,后者说明这名玩家的键被手工改过或局部恢复过,按离线维护处理(`location-release-binding.md` §17.9 残余 3),不要等它自愈 | 同上 |
| `[UnqualifiedRevoke] check failed; treating as not revoked: … err=…` | (v3.2,11-05 改措辞)ERROR。读资格失败、围存档写权行失败(`err` 以 `fence the player_store write row before revoking` 开头,先查 data_service 与存档库;2026-12-07 之前的二进制是中文「撤销前围存档写权行失败」)或撤销 EVAL 失败:按没撤销处理,下一次重试再看。前两种 location 一个字节没动;EVAL 失败也可能是脚本已执行、只是应答丢了,这时 location 其实已经没了,之后的清理直接收工、旧场景成员由成员集合对账摘,`revoked_unqualified` 少计一次 | 同上 |
| `[UnqualifiedRevoke] location is gone but removing the scene member failed; the member reconciler removes it: … err=…` | (11-05)ERROR。撤销已生效(或 location 已被删),但摘场景成员失败(控制域出错)。`site=leave` 时这次 LeaveScene 回错误,`site=enter` 时照回 18。请求路径上没人会再摘(player_locator 重试时看到没有 location 直接收工),残留成员由成员集合对账(`[SceneMemberReconcile]`,领导者周期跑,连续 2 分钟不指向这里就摘)摘掉。持续出现先查控制域 Redis | `removeRevokedSceneMember` |
| `Ignoring stale player location in offline zone: player=…` | 整 zone 下线的陈旧位置(`playerLocationOwnerGone`)| `EnterScene` 第 1 步之后(`playerLocationOwnerGone` 为真)|
| `Player <P> entered scene <S> on node <N> (zone <Z>, home_zone <H>, owner_epoch <E>)` | 落点成功;看 node / home_zone / epoch | `EnterScene` 末尾 |
| `[ReentryBarrier] Recording node death time: zone=… node=… barrier=…` / `[ReentryBarrier] <site>: previous owner just declared dead, reentry barrier needs …` | 判死打点(death_at **写成功**才打)/ 屏障内拒绝 | `reentry_barrier.go` `markNodeDeath` / `reentryBarrierBlocks`(v2.5 起按函数名引用,行号会漂)|
| `[ReentryBarrier][DeferDetach] Node declared dead but death_at not persisted or load-set removal failed; retaining in load set (treated as alive), retrying each tick: zone=… node=… scenes=… captured=… pending=… err=…` | (v2.5,GO-6)ERROR。判死时 death_at 写不进(或写成了但 ZREM 失败):**不摘**,节点留在负载集进推迟队列;`node_detach_deferred_total{outcome="deferred"}`+1。同一节点再次失败时是 `… Still not removed from load set; retaining initial deferral time and snapshot (waited …)`;抄场景快照失败另有 `… Failed to capture dead node scene snapshot; will reread at removal` | `reentry_barrier.go` `deferNodeDetach`(调用方 `load_reporter.go` `removeNodeFromRedis`、fullSync 的 `sweepStaleLoadSetMembers`)|
| `[ReentryBarrier][DeferDetach] Still unable to write death_at, waited <d> / barrier <b>; retrying next tick: …` / `[ReentryBarrier][DeferDetach] Failed to remove from load set; retrying next tick (waited <d> / abandonment deadline 10m0s): …` | ERROR,每拍(5s ticker + 每次 fullSync)一条,推迟期间持续出现 | `retryDeferredNodeDetaches` |
| `[ReentryBarrier][DeferDetach] death_at backfill succeeded; removed from load set (waited <d>): zone=… node=…` | INFO,`outcome="recovered"`+1。正常自愈;这一拍之前会先打一行 `Recording node death time` | `retryDeferredNodeDetaches` |
| `[ReentryBarrier][DeferDetach] Still unable to write death_at after <d> since first attempt >= barrier <b>; removing without marker (…): zone=… node=… err=…` | ERROR,`outcome="expired"`+1,**触发告警** `SceneManagerNodeDetachWithoutDeathMark`。安全(屏障已由推迟态兜满),但说明 Redis 在拒 SET | `retryDeferredNodeDetaches` |
| `[ReentryBarrier][DeferDetach] Still unable to remove from load set after <d> since first attempt; abandoning, node retained as alive for next fullSync rescan: …` | ERROR,`outcome="abandoned"`+1,**触发告警**。死节点留在负载集,可能被派到 | `retryDeferredNodeDetaches` |
| `[ReentryBarrier][DeferDetach] Node registered again during deferred removal; abandoning removal, …` / `[ReentryBarrier][DeferDetach] Replica no longer leader; abandoning deferred removal (…)` | INFO(快照没抄到的那种是 ERROR),`outcome="dropped"`+1。前者不给活节点打死亡标记;后者由新领导者 fullSync 重扫 | `cancelDeferredNodeDetachOnReregister` / `retryDeferredNodeDetaches` |
| `[ReentryBarrier] Dead node cleanup queued in Redis (awaiting barrier): zone=… node=… instance="…" scenes=… captured=… detached=…` | (v3.3,R1)INFO。判死的节点写进本 zone 的收尾任务表 `scene_manager:dead_node_reconcile:{ctl:<z>}`。`instance` = 判死的那一代进程的 `node_uuid`(2026-11-05 起,记进 `node:{ctl:<z>}:{n}:reconcile_instance`;空串 = 不知道是哪一代,那一代回来也认不出,照旧收尾)。`scenes` = 收尾范围 `node:{ctl:<z>}:{n}:reconcile_scenes` 的成员数;`captured=true` 表示用推迟摘除(GO-6)交出的首次推迟快照,`false` 表示脚本里从反向索引现抄;`detached=true` 表示同一次 Lua 里已把节点摘出负载集,`false` 表示节点已重新注册、只交出快照。之后至少过一个屏障(默认 20s)才开始收尾,屏障内每拍一行 `[ReentryBarrier] dead_node_cleanup: previous owner just declared dead, reentry barrier needs …`(见上面 `Recording node death time` 那一行),正常 | `reentry_barrier.go` `enqueueDeadNodeReconcile`(调用方 `load_reporter.go` `detachDeadNode`、`reentry_barrier.go` `cancelDeferredNodeDetachOnReregister`)|
| `[ReentryBarrier] Dead node cleanup incomplete; retrying the rest of node:{ctl:<z>}:<n>:reconcile_scenes next tick (waited <d> / give-up 10m0s): zone=… node=… err=…` | (v3.3)ERROR,`outcome="retry"`+1。每条任务每拍一行,直到收完或放弃。`err` 是 `smembers …` / `srem …` / `<k> of <m> scenes without a verdict (index unlink failed: <bool>)`,或结束脚本出错 `finish dead node cleanup task: zone=… node=…: …`。`waited` 从本进程第一次没做完起算,换领导者后从头计 | `reentry_barrier.go` `retryOrAbandonDeadNodeReconcile` |
| `[ReentryBarrier] Dead node cleanup still incomplete after <d>; abandoned: counters deleted, task removed, unresolved scenes stay in node:{ctl:<z>}:<n>:scenes (handled only if this node_id is declared dead again, or by idle reclaim): zone=… node=… err=…` | (v3.3)ERROR,`outcome="abandoned"`+1,**触发告警** `SceneManagerDeadNodeReconcileAbandoned`。计数、收尾范围与任务已删,没结论的实例留在反向索引里,处置见 §2.3 | `retryOrAbandonDeadNodeReconcile` |
| `[ReentryBarrier] Failed to abandon dead node cleanup; retrying next tick: zone=… node=… cause=… err=…` | (v3.3)ERROR。已满放弃期限,但放弃那一步的 Lua 也失败了,任务留着,下一拍再放弃。持续出现会让 pending 不回 0,触发 `SceneManagerDeadNodeReconcileStuck` | `retryOrAbandonDeadNodeReconcile` |
| `[ReentryBarrier] Dead node cleanup finished; counters deleted, task removed: zone=… node=… scenes=… queued_at=…` | (v3.3)INFO,`outcome="completed"`+1。正常结局。`scenes` = 这一轮读到的收尾范围成员数,前几轮已有结论的不计;`queued_at` = 首次入队时刻(RFC3339,墙钟)。逐个实例的处理另见 `[Reconcile] Force-destroying orphan instance …` | `reentry_barrier.go` `reconcileDeadNodeTask` |
| `[ReentryBarrier] Dead node cleanup scope grew during this pass; continuing next tick: zone=… node=…` | (v3.3)INFO。读完收尾范围之后,同一 node_id 又被判死、补进了新成员,下一拍接着收,不算失败 | `reconcileDeadNodeTask` |
| `[ReentryBarrier] Dead node cleanup cancelled: the same process re-registered after losing its lease, its instances are alive; task removed, scenes and counters kept: zone=… node=… instance=… queued_at=…` | (2026-11-05,缺口清单第 32 条)INFO,`outcome="instance_back"`+1。判死的那一代(同一个 `node_uuid`)失租后又按原 node_id 注册上来,它名下的实例都还活着:任务、收尾范围与实例号记录删掉,场景、反向索引与计数原样,不发 DestroyScene。偶发正常(etcd 抖动、网络闪断让单个节点失租超过 TTL);成片出现说明 etcd 侧出过事,对照同一时刻的 `full sync failed: scene node view held by the liveness gate` | `reentry_barrier.go` `cancelDeadNodeReconcileIfInstanceBack` |
| `[ReentryBarrier] Dead node cleanup paused this tick: the node_id is registered again but checking whether it is the same process failed, nothing destroyed: zone=… node=… instance=… err=…` | (2026-11-05)ERROR。node_id 又注册上来了,比对是不是原来那一代的脚本报错(多半是控制域 Redis 出错),这一拍不收、不计 retry,下一拍再判。一直出现会让 pending 不回 0,触发 `SceneManagerDeadNodeReconcileStuck` | `cancelDeadNodeReconcileIfInstanceBack` |
| `[ReentryBarrier] Failed to list dead node cleanup tasks; retrying next tick: …` / `[ReentryBarrier] Dropping malformed dead node cleanup task "<member>" from scene_manager:dead_node_reconcile:{ctl:<z>}` | (v3.3)ERROR。前者是读本 zone 任务表失败,本拍什么都不做;后者是任务表里有解析不了的成员(不是本代码写的),或成员的 zone 段不是本 zone(11-05 起每个 zone 一张表,只由本 zone 的领导者推进),摘掉,免得每拍报一次 | `reentry_barrier.go` `drainPendingDeadNodeReconciles` |

**C++ gate —— v3.0 新增(34 来源栅栏;设计文档 §13.10 第 3 条;`cpp/nodes/gate/handler/rpc/gate_service_handler.cpp`)**:

| 片段 | 含义 | 出处 |
|---|---|---|
| `SendMessageToPlayer: dropping KickPlayer from a scene process the session is no longer bound to (…). session_id=<S> player_id=<P> sender_scene=<uuid> bound_scene=<uuid>` | WARN。scene 推来的 34 不是会话当前绑定的 scene 进程发的(同 zone 交接其实已放行、会话已改绑,源端收口才推 34),丢弃,不断连接;前面那条 tip 照常送到。任一侧认不出时照发,不打这一行 | `GateHandler::SendMessageToPlayer` / `ClassifySceneKickSource` |

**C++ gate —— v2.5 新增(CPP-2 gate 侧进场转发补发;设计文档「CPP-2 gate 侧进场转发补发」一节;`cpp/nodes/gate/handler/event/scene_entry_dispatch.cpp`,日志在 `run\logs\cpp_nodes\z<N>_gate*.stdout.log` / `bin\logs\cpp_nodes\`)**:

gate 收到 RoutePlayerEvent 后,先判断"这条 scene 链路是否已连上**并且**在当前连接上握过手"(scene 在握手时才为本 gate 挂 RpcSession,TCP 连上约 0.5s 后才握手,之前发出的进场通知会被 scene 丢掉)。交不出去就在会话上记欠账,250ms 扫描、单调时钟截止、退避 250ms→2s 补发;节点找不到给 3s 发现预算,其余 20s,最多 16 次。会话的 scene 指向**只在转发成功后才提交**(补发期间的客户端消息与断线 ExitGame 仍去旧节点)。超限:推 `kEnterSceneFailed`(3023)+ 踢线 34(`reason.id`=3023)+ 关连接。

| 片段 | 含义 | 出处 |
|---|---|---|
| `Node link ready: type=<t> uuid=<u> node_id=<n> zone=<z>, peer=<ip:port>` | INFO(2026-11-05 起由通信层打,取代 `[SceneEntry] scene link ready`)。gate 到某个 scene 节点的链路在**当前连接**上握手成功、已 Ready(每条链路每次建连一行,重连后再打一行;`type` 是 scene 的节点类型号)。**联调基线:gate 启动后每个 scene 节点各一行**;缺了 = 链路没就绪,进场以 `not_connected` 补发,20s 后放弃踢线 | `registration_manager.cpp` `BeginHandshake` |
| `Node handshake failed: <原因>, peer=<ip:port>, consecutive_failures=<k>, close_in_seconds=<s>`(gate)/ `Reject node handshake addressed to another instance: … expected_peer_uuid=<旧> self_uuid=<新> …`(scene)| WARN。握手失败,`s` 秒后关闭这条连接重连(0.5s 起翻倍、8s 封顶,握手成功清零)。新 scene 进程复用了旧实例地址时(预设端口、K8s 容器原地重启),旧实例租约到期前 gate 指向旧实例的链路会周期出现这两行,属预期,同期新实例必须有自己的 `Node link ready`;其余情况持续出现要查。原因字段的取值见 `docs/design/muduo-rpc-channel.md` §8.3 | `registration_manager.cpp` `CloseFailedHandshake` / `OnNodeHandshake` |
| `[SceneEntry] forward deferred session_id=<S> player_id=<P> target_node_id=<n> scene_id=<s> failure=<f> retry_in_ms=<ms> deferred_total=<k> (sampled 1/64)` | WARN,**1/64 采样**(每线程第一条必打)。进场转发第一次没交出去,转入补发。`failure` ∈ `node_not_found` / `no_rpc_client` / `not_connected`(没连上与握手未完成都归 `not_connected`;`invalid_route` 不重试、直接放弃)| `AttemptAndSettle` |
| `[SceneEntry] forward recovered session_id=<S> player_id=<P> target_node_id=<n> scene_id=<s> attempts=<k> last_failure=<f> elapsed_ms=<ms> recovered_total=<k> (sampled 1/64)` | INFO,1/64 采样。补发成功,会话此刻才提交到新节点 | `AttemptAndSettle` |
| `[SceneEntry] giving up session_id=<S> player_id=<P> entry_player_id=<P'> target_node_id=<n> scene_id=<s> attempts=<k> first_failure=<f> last_failure=<f> elapsed_ms=<ms>,push kEnterSceneFailed and disconnect;close session` | ERROR,**不采样**,每个会话一条(玩家被踢的唯一服务端证据)。随后客户端收 3023 + 34,约 1s 后 gate 强关连接(`forceCloseWithDelay`),断线回调照常发 ExitGame 到**旧**节点、打 `Client disconnected, session_id=<S>`。**健康栈基线必须为 0**,尤其不得出现 `last_failure=not_connected`(链路一直没就绪)| `GiveUpSceneEntry` |
| `[SceneEntry] route belongs to another player, entry cancelled session_id=<S> session_player_id=<P> entry_player_id=<P'> …` | WARN,1/64 采样。同一连接上换过角色,欠账撤销、不踢线 | `AttemptAndSettle` |
| `[SceneEntry] deferred=… recovered=… gave_up=… superseded=… session_closed=… player_changed=… pending=…` | 30s 汇总,见 §2.3 | `MaybeLogSummary` |

**db**:`STALE-OWNER-WRITE rejected: key=<P> … taskEpoch=… appliedEpoch=…`(**不该出现**);`owner-epoch advance: key=<P> … taskEpoch=<E'> appliedEpoch=<E>`(每次真实换主一条,正常)。两行都出自 `go/db/internal/kafka/key_ordered_consumer.go` `guardOwnerEpoch`(v2.6 起按函数名引用)。

**login**:EnterScene 被拒时返回错误 `scene_manager rejected EnterScene for player <P>: code=<N> msg=…`(`go/login/internal/logic/clientplayerlogin/entergamelogic.go:577`;它具体落在哪一行日志**未核对**)。**(v2.4,GO-5)**重连 / 顶号不指定去向:`[travel] EnterGame player=<P> decision=<d> does not specify destination (ZoneId=0); scene_manager decides from location gate_zone=<z>`(`entergamelogic.go:665`);持票据的第二条腿:`[travel] EnterGame player=<P> arrived in zone=<z> with redirect ticket; skipping home_zone redirect`(`:660`)。

**robot**(`robot/travel_smoke_scenario.go`):`[travel-smoke] at home`(:382,带 `player_id`)→ `[travel-smoke] travel out`(:415,紧接着发 TravelToZone)→ `[travel-smoke] arrived at visit zone`(:425)→ `[travel-smoke] travel home`(:479)→ `TRAVEL_SMOKE_OK player_id=…`(:512)或 `TRAVEL_SMOKE_FAIL step=<step> reason=<…>`(:338)。受理后失败的 reason 形如 `failed after acceptance: SendTipToClient tip=<N>`(:931);跟随 124 失败另有一行 `follow gate redirect failed`(`robot/logic/handler/scene_client_player_common_redirect_to_gate.go:65`)。收到踢线 34 时 robot 打一行 Warn `kicked by server`,`reason` 字段是 `TipInfoMessage` 的文本形式(含 `3027` 即命中,`robot/logic/handler/handlers.go:43-47`),robot 自己不断线;传送窗口内若 34 先于 tip 被扫到,失败文案是 `received KickPlayer during travel (logged in elsewhere on the target zone / old-session cleanup kicked the new session?)`(:936)。**注意**::931 的文案写着"scene has unfrozen the player",对 §12.5.6 的踢线路径不成立(那里实体已销毁)。

**tip 码**(只按名字引用;数字取自生成物 `generated/code/proto/tip/scene_error_tip.proto`,仅供对照 robot 打印的运行时值):`kEnterSceneSceneNotFound=3007`、`kEnterSceneChangingScene=3014`、`kEnterSceneFailed=3023`、`kZoneTravelTargetZoneNotFound=3024`、`kZoneTravelInBattle=3025`、`kZoneTravelInTeam=3026`、`kZoneTravelTargetBusy=3027`、`kEnterSceneServerBusy=3028`(d970a050f 新增:普通换图的传输失败专用,不出现在交接路径上);`kSceneTransferInProgress=13000`(`cross_server_error_tip.proto`)。跨 zone 传送受理后未成**一律**回 `kZoneTravelTargetBusy`(`AbortTravelHandoff`);受理后未成且无法原地恢复时同一个码既作 tip、也作踢线 34 的 `reason.id`(`SendTipAndKickToClient`,2026-09-29 在 `player_lifecycle.cpp:222`)。v2.5 起还有两处发 tip + 34:`[ZoneTravel][MarkSentDestroy] … kick=1`(跨 zone 用 `kZoneTravelTargetBusy`,**同 zone 用 `kEnterSceneFailed`**);gate 的 `[SceneEntry] giving up`(一律 `kEnterSceneFailed`,由 gate 直接推送,并强关连接)。

---

## 3. 前置准备

### 3.1 环境

1. **二进制必须是当前 main 编出来的**:gate / scene / login / scene_manager / db / robot。编译与 regen 清单见设计文档 §9 / §11.4,不在本文范围。`robot.exe` 需先在 `robot/` 下编出。
2. **切到生产口径**:`go/scene_manager/etc/scene_manager_service.yaml` 的 `AllowUnsafeCrossNodeHandoff`(2026-09-29 在 :61,行号会漂,按键名找)本地默认是 `AllowUnsafeCrossNodeHandoff: true`(dev 旁路)。跑本 runbook 前**临时**改成 `false` 再启动服务(派生 yaml 是启动时从它拷出来的);测完还原,**不要提交**。旁路开着时场景 A / E 完全失去意义(无标记也放行)。核对方法:scene_manager 日志里**不出现** `[Handoff] Dev bypass`。
3. 起双 zone(zone 1 先保持**单 scene 节点**,场景 A / E 依赖"玩家一定在 `z1_scene` 这个进程上"):

   ```powershell
   pwsh -File tools/scripts/dev_tools.ps1 -Command dev-start-zones -Zones 1,2
   pwsh -File tools/scripts/dev_tools.ps1 -Command dev-status
   ```

4. 两个 zone 的 login / scene / scene_manager / db 必须指向**同一个 Redis**(CZ-2 契约;`robot/etc/travel_smoke.yaml` 文件头前置 1)。其余前置(`GateTokenSecret` 非空、GM 指令放行、`robot_9601` 首次在 home_zone 建角等)以该 yaml 文件头为准,共 8 条,逐条过。
5. **日志位置**(`docs/ops/log-management.md`):
   - C++:`run\logs\cpp_nodes\<instanceKey>.stdout.log`(`cpp_nodes.ps1:351`)。**stdout 重定向有缓冲,末尾常停在半行,进程被硬杀后不补写**;完整内容在 muduo 文件 `bin\logs\cpp_nodes\`(`cpp_nodes.ps1:318`;`docs/PROGRESS.md` 2026-09 日志采集条目)。被杀节点取证以 muduo 文件为准。
   - Go:`run\logs\go_services\<instanceKey>.stdout.log` / `.stderr.log`(`go_services.ps1:574-575`)。
   - instanceKey:`z1_scene`(单实例)/ `z1_scene_1`、`z1_scene_2`(多实例),`z1_scene_manager`、`z2_db` …;PID 在 `run\pids\cpp_nodes.pid.json`、`run\pids\go_services.pid.json`。
6. **第一条腿打在哪个 scene_manager 上拿不准**:scene 选 scene_manager 是 `player_id % 已发现的 SM 数`(`cpp/libs/engine/core/network/node_utils.cpp:15-35`),没有按 zone 过滤;scene 是否只发现本 zone 的 SM **未核对**。所以找第一条腿的日志 / 指标时,**两个 zone 的 scene_manager 都要看**。
7. **(2026-10-20)存盘的两行日志已降为 DEBUG**(已落码,未编译、未测试,待 Gemini 验证):`[SavePlayer] Player <P> saved to Redis, DB write tasks enqueued (…)` 与 `HandlePlayerAsyncSaved: Saving complete for player: <P>` 从 INFO 降为 DEBUG(每次真写盘都打两条,会把 INFO 刷满)。没全入队时,原先跟在汇总 ERROR 后面的 INFO `… DB write tasks NOT all queued (see the ERROR above) …` 已删,只剩逐条 ERROR `[SavePlayer] Kafka send failed: …` 与汇总 ERROR `… not every DB write task was queued to Kafka (topic=…, home_zone=…, owner_epoch=…, save_seq=…); …`。本地 `bin/etc/base_deploy_config.yaml` 默认 `LogLevel: 2` 是 INFO,看不到这两行。本文凡是拿它们取证的期望(§2.4 两行、场景 A / B / C / E / F / Z 等处的 `Saving complete` 与 `DB write tasks enqueued`),二选一:
   - **调级(推荐;B3a 的 GO-2 验收点第 6 条要看强制存盘那行的 `owner_epoch=<E+2>`)**:跑本 runbook 前**临时**把 `LogLevel` 改成 `1` 再启动 C++ 节点;测完还原,**不要提交**。这个数直接按 muduo 的 `Logger::LogLevel` 枚举解释(`0=TRACE 1=DEBUG 2=INFO 3=WARN 4=ERROR 5=FATAL`,`node.cpp` 的 `InitLogSystem` 直接强转),同文件注释里「0=DEBUG,1=INFO,2=WARN…」的对照是错的。只在启动时读一次,改完要重启节点;本机所有 C++ 节点共用这一份文件,gate / battle 也会一起变成 DEBUG,日志量明显变大,只在演练时开。
   - **不调级时的替代证据**:
     - **存盘已发、topic 是 home_zone 的**:存盘前后各读一次两个 zone 的 `db_task_zone_<N>` 的 broker end offset(`kafka-get-offsets.sh --time -1`,做法同 [分区契约文档](../design/db-task-kafka-partition-contract.md)冷读冒烟第 2 步),只有 home_zone 那个增长;Kafka 被 pause 的场景等 unpause 之后再读。发送失败看上面两种 ERROR,以及 30s 一次、有变化才打的 `[DbTaskDispatch] produce_rejected=…` 是否增长。落库以 db 侧日志为准(如 B3a 第 6 条的 `owner-epoch advance … taskEpoch=<E+2>`)。
     - **存盘落地**:交接链上 `[ZoneTravel] requested EnterScene` 只在存盘落地回调之后才发,可代替它前面的 `Saving complete`;退出链上 `Player marked for unregistration`(同样在落地回调里打)同理。「之后还会被周期存盘」这类期望改看 30s 一次的 `[DirtySave] total=… skipped=…`:两次之间 `total − skipped` 的增量就是真写盘次数(进程级,不分玩家)。
   - **(2026-10-22 更正)**:`bin/etc/base_deploy_config.yaml` 的 `LogLevel` 注释已按上面的 muduo 枚举改正,「同文件注释里…的对照是错的」只对此前的文件成立。K8s(§3.5)的 `node-config` / `battle-node-config` 原先由 `k8s_deploy.ps1` 写死 `LogLevel: 1`(DEBUG),所以这两行在 K8s 上一直看得见;现在改为从这份文件镜像,K8s 默认同样是 INFO(2),要看这两行同样得调级:改仓库这一份再重新生成 ConfigMap,或 `kubectl edit configmap` 临时改(下次部署会被覆盖)。C++ 只在启动时读一次,而 `node-config` 没有配置指纹注解,只改 ConfigMap 不会自动滚动,改完要手动重启对应 Pod。staging / prod 部署入口的发布预检(`debug.cpp.loglevel`,下界 2)会拒绝 1。已落码,未执行,待 Gemini 验证。
   - **(2026-10-30 更正上一条)**:
     - **会拒绝 1 的不只 staging / prod**:`debug.cpp.loglevel` 在所有档位都判 FAIL(不像密钥类在 dev 降成 WARN)。dev 档的 `dev_tools.ps1 -Command k8s-release-zone` / `k8s-release-all` 走 `k8s_image.ps1` 的 `Invoke-ReleaseGate`,不分档位跑预检,同样会拦。dev 演练要用 1:走 `k8s-zone-up` / `k8s-all-up`(`k8s_deploy.ps1` 在 dev 档跳过预检),或 `kubectl edit configmap`;发布路径只能显式加 `-SkipPreflight`。
     - **什么时候要手动重启**:「只改 ConfigMap」时才需要,即 Pod 模板没变:`kubectl edit`、显式传同一个 `-NodeImage`、同一提交重跑。默认镜像 tag 取 git 短 sha,从新提交部署时 Pod 模板随镜像变化,Deployment 会自动滚动,新级别随之生效。Agones 编排的 scene / battle 例外:已分配的 GameServer 在释放前仍是旧级别,`rollout restart` 对它们无效。

### 3.2 注入工具箱

| 代号 | 手法 | 效果 | 把握度 |
|---|---|---|---|
| **K-SM** | `pwsh -File tools/scripts/go_services.ps1 -Command stop -Services scene_manager -ForceStop` | **硬杀所有 zone 的** scene_manager(`-ForceStop` 跳过 Ctrl+C,强杀进程树,`go_services.ps1` 的 `Invoke-Stop`;按名字过滤,不分 zone)。*2026-12-18 改:原写的 `dev_tools.ps1 -Command go-svc-stop -GoServices scene_manager` 自 2026-12-11 起先发 Ctrl+C 让服务正常退出、注销自己,也不转交 `-ForceStop`,撑不开下面的窗口。*其 etcd 租约 60s(`scene_manager_service.yaml` 的 `LeaseTTL: 60`)内,scene 仍会把 EnterScene 发给它 → 撑开一个 **30s 的"标记已写、没有应答"窗口**。*原先的论据是"生成的 gRPC 客户端 status 非 OK 时只打日志、不回调应答处理器"（历史说法；2026-10-17 起统一完成每次调用回调）;**2026-09-28 起有失败回调**(见 `docs/design/grpc-muduo-transport.md`,SceneManager deadline 10000ms),但交接路径上传输失败仍**不作为证据**:只打一行 `[ZoneTravel] handoff EnterScene transport failure … outcome unknown, leaving the verdict to the reply watchdog / freeze cap`,不解冻、不提前核实,所以窗口照样撑开(§2.4 v2.5 表)* | 中。SM 已从 scene 的注册表摘掉时窗口打不开,v2.5 起分两种:**(a) 发起前就摘了** → `StartTravelHandoff` 预检同步拒绝,`[ZoneTravel] handoff not started for player <P>: no SceneManager node reachable`,不冻结、没有 `handoff started`,客户端立刻收到失败 tip;**(b) SET 之后、发 EnterScene 之前才摘**(几毫秒的窄窗口)→ `[ZoneTravel] no SceneManager node reachable for player <P> after the handoff mark was written …` + `[ZoneTravel][MarkSentDestroy] … site=travel_no_scene_manager … kick=1`,客户端被踢回选服。两种都说明 K-SM 没撑开窗口:B1 按其"若现象是 v2.5 的同步拒绝…"那一条处理,**H1 记为 SKIP、调整 K-SM 的时机后重做**。v2.4 的 `handoff aborted … no SceneManager node reachable`(立即解冻)已不存在 |
| **K-SCENE** | `Stop-Process -Id <pid> -Force`,pid 取自 `run\pids\cpp_nodes.pid.json` 的 `z1_scene` | 硬杀**一个**指定 scene 进程。不要用 `cpp-node-stop -CppNodes scene`:它按名字选中**所有 zone 的所有** scene;而且 2026-12-11 起它先发 Ctrl+C 让节点正常退出(逐个玩家存盘、撤销自己的租约),不再是硬杀(`cpp_nodes.ps1` 的 `Invoke-Stop`;硬杀要加 `-ForceStop`)| 高 |
| **HOLD-PORT**(2026-12-22 加)| 杀掉节点之后立刻占住它的端口,脚本见表后 | 死节点的登记照旧留满一个租约(`NodeTTLSeconds`,60 秒;2026-12-22 前 180 秒)。2026-12-22 起,同一台机器上还活着的 C++ 节点 3～9 秒内就会撤掉死进程的登记([cross-zone-scene-travel.md](../design/cross-zone-scene-travel.md) §11.9);端口被占着它们就不撤,而连这个端口照样被拒绝,与死节点一样 | 高(占端口、拒连、放开都在本机试过;整个场景没跑过)|
| **K-ROBOT** | `Get-Process robot \| Stop-Process -Force` | 客户端断线。gate 发现 TCP 断开后**立即**通知 scene `ExitGame`(`cpp/nodes/gate/handler/rpc/client_message_processor.cpp:409-436`),不等 login 的 30s 断线租约 | 高 |
| **R-PAUSE** | `docker exec redis redis-cli CLIENT PAUSE 20000` | Redis 20s 内不处理任何命令,TCP 不断(hiredis `connected()` 仍为真)→ 撑开"存盘已发、未落地"窗口。会同时卡住 login / scene_manager 等所有 Redis 客户端,它们的日志里会有超时噪声 | 中 |
| **R-STOP** | `docker stop redis` / `docker start redis` | 真断连。本地 redis 开了 AOF + 数据卷(`docker-compose.yml:226-234`),重启后键还在 | 高(hiredis 多久重连上**拿不准**)|
| **KF-PAUSE** | `docker pause kafka` / `docker unpause kafka` | scene_manager 的路由 / 重定向发送是**同步、`MaxAttempts=1`、`WriteTimeout=5s`**(`svc/servicecontext.go:110-142`)→ 铸造之后卡在 Kafka 上,随后失败并回滚(GO-2 起回滚 = location 退回 + 铸造过的 epoch 再前进一格,场景 B3a;B3b / B3d 用同一个约 5s 的"已铸造、还没回滚"窗口分别去拒掉回滚 EVAL、撤回所凭标记)。**用 pause 不用 stop/restart**:本机 Kafka 数据不持久,重启即清空日志。**unpause 之后 broker 可能把那条已被判超时的消息补投出去**("报错但其实已投递":pause 冻住的是 broker 进程,请求字节可能已进它的 socket 缓冲),这是场景 B3c 要看的东西,不是故障 | 低。实际卡多久拿不准(`ReadTimeout` 走 kafka-go 缺省),首跑记录;unpause 后会不会补投同样拿不准 |

**HOLD-PORT 怎么用**。凡是要用「节点死了、登记还在册」那段时间的场景(D2、E2、SE,以及 E 里「等满租约」的老路径),都把 K-SCENE 和占端口写在同一段脚本里,杀掉后 3 秒内要占上:

```powershell
$hold = [Net.Sockets.Socket]::new('InterNetwork', 'Stream', 'Tcp')
Stop-Process -Id $nodePid -Force
while (-not $hold.IsBound) { try { $hold.Bind([Net.IPEndPoint]::new([Net.IPAddress]::Any, $nodePort)) } catch { Start-Sleep -Milliseconds 50 } }
# 场景做完再放开:$hold.Dispose()
```

`$nodePort` 取节点登记里的端口(etcd 里那条 JSON 的 `endpoint.port`)。只绑定、不监听。只在 Windows 上有效:Linux 认不出只绑不听的套接字,在那边要监听。

恢复:`go-svc-start-exe -GoServices scene_manager -Zone 1`(再 `-Zone 2`);`cpp-node-start -CppNodes scene -Zone 1`(`dev_tools.ps1:972 / :981`;已在跑的实例会被跳过,`cpp_nodes.ps1:337-347`)。

**按 robot 输出卡时序的辅助脚本**(示意,**未执行过**;在 `robot/` 目录下跑。travel-smoke 是一次跑到底的冒烟,自己不会停在交接窗口里——缺口 G8):

```powershell
function Invoke-TravelSmokeWithHooks {
    param([string]$Config = 'etc/travel_smoke.yaml',
          [System.Collections.Specialized.OrderedDictionary]$Hooks)   # 键 = 正则,值 = 命中时只执行一次的脚本块
    $fired = @{}
    & .\robot.exe -c $Config 2>&1 | ForEach-Object {
        $line = "$_"; $line
        foreach ($pattern in @($Hooks.Keys)) {
            if (-not $fired[$pattern] -and $line -match $pattern) { $fired[$pattern] = $true; & $Hooks[$pattern] }
        }
    }
    "robot exit code = $LASTEXITCODE"
}
# 两个锚点:
#   '\[travel-smoke\] at home'     T1 结束。此后到发 TravelToZone 之间还有 3 个间隔 1.1s 的请求(T2 / T2b / 读金币),约 3~5s,
#                                   且这几步只走 gate→scene 内存态,不需要 scene_manager / Redis / Kafka —— 适合在这里"预埋"故障。
#   '\[travel-smoke\] travel out'  紧接着发 TravelToZone{visit_zone}。此后 2~3s 内交接已在途。
```

§4 各场景的「注入」里,钩子写成 `'at home' = { K-SM }` 这种形式时,`'at home'` / `'travel out'` 是上面两个锚点正则的简写,`K-SM` / `K-ROBOT` / `R-PAUSE` 等是本节表格里对应命令的简写——执行时换成真实命令。

### 3.3 基线(不通就别往下跑)

```powershell
cd robot
.\robot.exe -c etc/travel_smoke.yaml      # 期望退出码 0,日志有一行 TRAVEL_SMOKE_OK
```

同时核对去程的日志序列(回程镜像):

- scene(z1):`[ZoneTravel] handoff started … (cross-zone)` → `[SavePlayer] … (topic=db_task_zone_1, owner_epoch=E)` → `HandlePlayerAsyncSaved: Saving complete` → `[ZoneTravel] requested EnterScene` → `[ZoneTravel] handoff granted … -> gate …` → `[travel_redirect] … destroyed without persisting (ownership handed over)`。
- scene_manager(第一条腿):`Cross-zone detected: … place=true mint=true` → `Cross-zone handoff released: … owner_epoch=E+1 minted=true (awaiting placement)`。**不应**出现 `[Handoff] cross-zone redirect temporarily rejected`(跨 zone 传送是先写标记后请求)。
- scene_manager(第二条腿):`Player <P> entered scene … on node … (zone 2, home_zone 1, owner_epoch …)`。第二条腿也铸造(`owner_epoch.go` 文件头"不变量"一段:首次落点、过了换手门的跨节点交接、放行跨 zone 交接、等待落点的第二条腿),所以 epoch 预期是 E+2——**从注释推的,首跑核对**。
- scene(z2)此后每次存盘:`topic=db_task_zone_1`(**不是** `db_task_zone_2`)。出现 `db_task_zone_2` = 访客数据落错库(不变量 §6.2),立即停。
- db(z1):`owner-epoch advance: key=<P>`;`db_stale_owner_write_rejected_total == 0`。
- 放行后、第二条腿落点之前 `GET player:{<P>}:handoff` 仍能读到旧标记,但其 epoch **小于** `GET player:{P}:owner_epoch`——正常(scene_manager 只比对不删)。**v2.4 起**第二条腿在 scene(z2) 载入前会跑 A2′:`[ExitRelease][FenceConfirm] player=<P> epoch=<E+2> result=inherit_deleted_older`,之后该键为 nil(此前靠 TTL 回收)。*2026-12-07:键由 z2 的入场登记删掉,A2′ 行读作 `result=fence_confirmed`。*
- **v2.4 起** robot 结束(LeaveGame / 断线)后,最后持有它的 scene 会写一份断线释放标记:`[ExitRelease] mark written player=<P> mark=<E'>:<ms> site=exit_release`,`GET player:{<P>}:handoff` = `"E':<ms>"` 且 E' == 当前 owner_epoch —— 正常,下一次载入由 A2′ 清掉。
- **(v2.5,关联号)** scene(z1) `[ZoneTravel] requested EnterScene … corr=<N>` 的 `<N>` 与随后 `[ZoneTravel] handoff granted … corr=<N> correlated=1` 一致。
- **(v2.5)** 基线跑完后各 scene 的 `[TravelHandoff]`:`reply_uncorrelated=0`、`reply_unmatched=0`、`freeze_cap_reached=0`、`dispatch_window_closed=0`、`mark_sent_destroyed=0`、`mark_sent_client_reset=0`、`destroy_deferred_unsettled_save=0`、`freeze_unstamped=0`、`watchdog_early_fire=0`;`handoff_fastpath_forced` 如实记录;全程没有 `[ZoneTravel][MarkSentDestroy]` / `[ZoneTravel][FreezeCap]` / `[ZoneTravel][DispatchWindow]` 行,robot 不出现 `kicked by server`。`reply_uncorrelated` 非 0 = 有 scene_manager 不是本批二进制,先换齐再跑。
- **(v2.6,GO-2)** 基线跑完后各 scene 的 `[TravelHandoff]`:`rolled_back_adopted=0`、`returned_after_grant=0`、`rollback_receipt_anomaly=0`;全程没有 `[ZoneTravel][RollbackAdopt]` 行、没有 `(metric=returned_after_grant)` 行。两个 zone 的 scene_manager 日志里没有任何 `[RouteRollback]` 行,`scene_manager_enter_scene_rollback_total` 各 outcome 增量为 0(基线不该有 Kafka 推送失败)。基线全程 owner_epoch 每次只走 +1(去程第一条腿 +1、第二条腿 +1,回程同理);看到一次 +2 = 途中发生过一次 bump 回滚,去 scene_manager 日志里找 `[RouteRollback]`。**GO-2 的保证以全栈同一批二进制为前提**:新旧 scene_manager 混跑(旧副本回滚时把 epoch `SET` 回旧值、不查令牌)或目标 scene 是没有 A2′ 的旧版时,下面 B3 的期望不成立(设计文档 §13.7 兼容与升级顺序),先换齐再跑。
- **(v2.5,CPP-2;2026-11-05 改为通信层日志)** gate:启动后每个 scene 节点各有一行 `Node link ready: type=<t> uuid=<u> node_id=<n> zone=<z>, peer=…`(两个 zone 各看自己的 gate),且没有持续出现的 `Node handshake failed`;基线期间**零** `[SceneEntry] giving up`,稳态下也不应有 `failure=not_connected` 的 `forward deferred`;`[SceneEntry]` 汇总行要么不出现,要么 `gave_up=0`、`pending=0`。再跑一次 robot `login-test` 模式(`robot/etc/robot.yaml` 的 `mode`),通过数与改动前基准一致(本机记录 23/23),期间同样不得出现 `[SceneEntry] giving up`,尤其不得出现 `last_failure=not_connected`(= 链路没就绪,全员 20s 后被踢)。

### 3.4 每个场景前后

- **前**:记下 `$P`;确认 `EXISTS player:{<P>}:handoff` 为 0、或其 epoch 已落后于当前 `owner_epoch`、或它是上一轮退出写下的断线释放标记(epoch == 当前值,且上一轮日志里有对应的 `[ExitRelease] mark written … mark=<同一原文>`;v2.4 起这是常态,本轮登录的 A2′ 会清掉它)。**判"标记已撤回"的步骤都在玩家仍在线时做**;玩家退出之后键重新出现是 A1′,不是撤回失败;拉一次指标快照(`curl -s http://127.0.0.1:9150/metrics`、`:10150`、`:9160`、`:10160` 存成文件);记下各 scene 进程最后一行 `[TravelHandoff]`(没有就当全 0),以及(v2.5)各 gate 进程最后一行 `[SceneEntry] deferred=…` 汇总(同样没有就当全 0)。
- **后**:恢复被注入的组件 → 重跑 §3.3 基线必须仍是 `TRAVEL_SMOKE_OK`(证明没留残局)→ 再拉一次指标快照做差。
- **残留等待**:上一轮死在半路时会留下 login 断线租约(30s)与「等待落点」(随票据 300s 过期,`enterscenelogic.go` `awaitingPlacementExpired`;300 = `gate_redirect.go` 的 `redirectTokenTTLSeconds`)。T1 报 `step=login-redirected` = 位置记录还指着访客区,**等满 300s** 再跑(`travel_smoke.yaml:41-43`)。*v2.4(GO-5)起:等待落点不再牵引,只有"上一轮停在访客区某个节点上、且在 30s 重连窗口内重登"才会被送回访客区(这正是 GO-5 的期望);等满 30s 断线租约(挂机月卡为 300s)即可,不必等 300s。*不建议手工 `DEL player:{P}:location` 来"加速":那会绕过本文要测的东西。

### 3.5 K8s 双 zone(未逐条核对)

`dev_tools.ps1 -Command k8s-zone-up -ZoneName <name> -ZoneId <id>` 仍然存在(`dev_tools.ps1:3 / :957`)。注入手法的对应物是 `kubectl delete pod … --grace-period=0 --force`(K-SCENE / K-SM)、`kubectl scale … --replicas=0`(R-STOP / Kafka)。namespace / label / Deployment 名字**本文未核对**,首次在 K8s 上执行的人补。v1 引用的 `robot/clients/cmd/multi_zone_seeder`、`single_player` **已不存在**(`robot/` 下没有 `clients/` 目录),不要再找。

---

## 4. 失败场景

每个场景的通过标准之外,**§5 的全局不变量都要同时成立**。

### 场景 A:源节点在「存盘后、写标记前」崩溃

**先说清楚能测到什么**:"存盘落地回调 → 写标记"是同一个回调栈里连着执行的(`HandlePlayerAsyncSaved` `:375` → `BeginTravelHandoff` `:1783` 的 `SET`),外部没有任何手段恰好卡进这条缝(缺口 G4)。本场景验证的是它的**可观测等价类**:「源节点死亡时,当前 epoch 没有有效的 handoff 标记」——不管存盘落没落地,scene_manager 看到的状态是一样的。

- **前置**:zone 1 只有一个 scene 进程 `z1_scene`(§3.1 第 3 步),事先读出它的 PID;生产口径(§3.1 第 2 步)。
- **注入**:

  ```powershell
  $scenePid = (Get-Content ..\run\pids\cpp_nodes.pid.json | ConvertFrom-Json).z1_scene
  $hooks = [ordered]@{
      '\[travel-smoke\] at home'    = { docker exec redis redis-cli CLIENT PAUSE 20000 }        # R-PAUSE:存盘发得出去、落不了地
      '\[travel-smoke\] travel out' = { Start-Sleep 3; Stop-Process -Id $scenePid -Force }      # K-SCENE:交接在途时杀源节点
  }
  Invoke-TravelSmokeWithHooks -Hooks $hooks
  # 随后补一个备用 scene 节点(它的 node_id 与死掉的那个不同,接管才有地方落):
  pwsh -File ..\tools\scripts\dev_tools.ps1 -Command cpp-node-start -CppNodes scene -SceneCount 2 -Zone 1
  ```

  `-SceneCount 2` 会新起 `z1_scene_1`、`z1_scene_2` 两个实例(instanceKey 与已死的 `z1_scene` 不同,`cpp_nodes.ps1:331-333`)——**从脚本静态读出来的,首跑核对**。
- **期望**:
  - robot:`TRAVEL_SMOKE_FAIL step=travel-out`(124 等不到,60s 超时;gate 发现 scene 死后若主动断开客户端,失败形态会不同,首跑记录)。
  - Redis(PAUSE 结束后):`player:{<P>}:handoff` **不存在**;`owner_epoch` 仍是 E。被杀进程那笔在途存盘有没有落地**拿不准**(Redis 对已断开客户端的挂起命令多半直接丢弃),两种都可接受。
  - 之后重跑 travel-smoke 充当"玩家重登"探针,T1 会卡在 `step=login`,直到属主接管放行。时间线同场景 E:C++ 节点 etcd 租约 `NodeTTLSeconds: 180`(`bin/etc/base_deploy_config.yaml:6`)+ 再入屏障 20s(`constants/reentry_barrier.go:65-69`)≈ **200s 以上**。
  - 这段时间内 scene_manager:`[Handoff] scene handoff temporarily rejected … handoff=""` + `enter_scene_rejected_total{reason="handoff_pending_no_marker"}` 上涨;**或者**请求被解析回死节点、scene_manager 回 0 并把路由发给一个已死的进程(缺口 G7,**拿不准会是哪一种**,首跑记录)。*v2.5(CPP-2)起后一种不再是客户端静默超时*:gate 转发不出去,转入补发,约 20s 后 ERROR `[SceneEntry] giving up … last_failure=not_connected …`,推 3023 + 踢线 34(`reason.id`=3023)并关连接,见场景 SE;死节点已从 etcd 注销(租约到期)之后 gate 报 `node_not_found`,约 3s 就放弃。robot 此时看到的是 `kicked by server`(reason 含 3023),不是 60s 超时。
  - 放行时:`Location owner node confirmed dead and reentry barrier elapsed; treating as unowned: player=<P>` → `Player <P> entered scene … on node <新节点> (… owner_epoch E+1)`;`enter_scene_owner_dead_takeover_total{zone_id="1"}` +1。
- **通过标准**:
  - ✅ 全程**没有**任何一次"凭标记放行"(scene_manager 日志无 `Cross-zone handoff released`,`owner_epoch` 在接管前一直是 E);
  - ✅ 玩家在 ≈ 租约 + 屏障 + 一次重试间隔内重新进得去,**不需要**运维手工清 `location`;
  - ✅ 重登后金币 ∈ {本轮登录余额, 本轮登录余额 + 11}(取决于那笔存盘落没落地;崩溃固有的进度丢失),**绝不是 0**,也不小于本轮登录余额;
  - ✅ `takeover_total` 对这名玩家**只 +1**(重试多次不重复计:`enterscenelogic.go` `EnterScene` 末尾,落点已提交、路由已发出之后才调 `ObserveEnterSceneOwnerDeadTakeover`)。
- **失败时保留**:robot 全量输出;`bin\logs\cpp_nodes\` 下被杀进程的 muduo 日志;两个 zone 的 scene_manager / login 日志;§2.1 四条 redis 查询的输出 + `GET node:{ctl:1}:<死节点>:death_at` + `ZRANGE scene_nodes:{ctl:1}:load 0 -1 WITHSCORES`;注入前后指标快照。

> 变体(可选,不单独计分):用 K-SM 代替 R-PAUSE,在 `travel out` +3s 先确认 `GET player:{<P>}:handoff` 有值再杀 scene —— 这是「标记已写、EnterScene 没被处理、源节点崩溃」。此时盘上是交接那一刻的最终态、标记对当前 epoch 有效,恢复 SM 后玩家的下一次跨节点落点可以**凭这份标记立即放行**(不必等 200s),这是安全的(标记只在存盘落地后才写)。

### 场景 B:标记已写、EnterScene 应答丢失

**B1 —— 应答丢失,且没有被放行**(可稳定注入)

- **注入**:`'\[travel-smoke\] at home' = { K-SM }`(杀掉所有 scene_manager;T1 登录已经完成,不受影响)。
- **期望**(scene z1):`handoff started` → `Saving complete` → `requested EnterScene … corr=<N>` →(v2.5,数秒内、最迟 gRPC deadline 10s)`[ZoneTravel] handoff EnterScene transport failure for player <P> corr=<N> (…); outcome unknown, leaving the verdict to the reply watchdog / freeze cap`(只记日志,**不解冻**)→ **约 30s 无任何应答,玩家处于冻结态** → `[ZoneTravel] handoff aborted for player <P>: EnterScene reply timed out; unfreezing and keeping player on this node`。`[TravelHandoff]` 增量:`started+1 started_cross_zone+1 reply_watchdog_fired+1 aborted+1`,`frozen_ms_max` ≈ 30000。客户端收到 `kZoneTravelTargetBusy`;robot:`TRAVEL_SMOKE_FAIL step=travel-out reason=…failed after acceptance: SendTipToClient tip=3027…`。
- **Redis**:看门狗到期前 `GET player:{<P>}:handoff` = `"E:<ms>"`;到期后**不存在**(`ResolveTravelOutcome` 的取证是一段原子脚本,先删本族标记、再 MGET owner_epoch + location;判定为归属未变时不再另发撤回);`owner_epoch` 仍是 E。
- **通过标准**:✅ 冻结时长 ≤ 30s + 一个调度抖动;✅ 解冻后标记已撤回;✅ epoch 未变;✅ 恢复 SM 后基线重跑 OK,金币 = 上一轮出发值(没回档,也没重复加)。
- 若现象是 v2.5 的同步拒绝 `[ZoneTravel] handoff not started for player <P>: no SceneManager node reachable`(没有 `handoff started`),或极少见的 `[ZoneTravel][MarkSentDestroy] … site=travel_no_scene_manager`(踢回选服):同样是 fail-closed 的正确行为(通过),但**没测到"应答丢失"**,记为 K-SM 对本环境无效,改用 KF-PAUSE 撑窗口再试(见 §3.2 K-SM 的把握度一栏)。v2.4 写的"立刻 `handoff aborted … no SceneManager node reachable`"已不存在。
- `[TravelHandoff]` 的 v2.5 计数在本场景应全部不动(尤其 `freeze_cap_reached` / `mark_sent_destroyed`):B1 在 30s 看门狗处就收敛了,远没到 35s / 70s。

**B2 —— 应答丢失,但其实已经放行**(仓库内**没有可靠的注入手段**,缺口 G4)

需要让 scene_manager 走完铸造 Lua 之后、回应答之前死掉。唯一能手工碰的办法:KF-PAUSE 让它卡在 Kafka 发送上(已铸造、已写「等待落点」),这几秒内 K-SM,再 `docker unpause kafka`。成功率低,**首跑能做就做,做不出来记 SKIP**,不要为它改代码加后门。

- **期望**(scene z1,2026-09-21 起二选一,取决于 124 有没有真的发出去):
  - **124 没发出去**(SM 在写 Kafka 之前死掉——这是本手法的常见结果):30s 后 `[ZoneTravel] travel for player <P> was granted although the reply was lost/failed (EnterScene reply timed out, evidence=no_reply): owner_epoch E -> E+1 (moved_elsewhere); destroying source-side entity`(`(moved_elsewhere)` 是 GO-2 二进制才有的) → `[ZoneTravel][ClientReset] player <P> … location awaits placement in zone 2; sending tip 3027 + KickPlayer …` → `[travel_granted_without_reply] … destroyed without persisting (local state abandoned)`;`[TravelHandoff]`:`granted+1 granted_without_reply+1 reply_watchdog_fired+1 granted_client_reset+1`。robot 日志有 `kicked by server`(reason 含 3027),FAIL 文案是 B3b 所列两种之一。
  - **124 其实已送达**:客户端跟随 124 离开,旧连接一断 gate(A) 立即发 ExitGame,实体走"退出优先"销毁(`exit_wins+1`),看门狗随后 no-op,**不应**出现 `[ClientReset]`。
  - 出现 `[ZoneTravel][ClientReset] not resetting client …` 时照录 `<why>`;`location is not this handoff's awaiting placement` 在本场景不应出现。
- **已知现象(不是 bug)**:这 30s 里源实体以冻结态留在源场景的 AOI 内,周围玩家看到一个不动的分身(`scene_node_service.cpp:151-160`,设计文档 §11.2 复审 P2)。
- **通过标准**:✅ 源实体**不存盘**销毁(此后无 `[SavePlayer] Player <P> saved` 出自源节点);✅ 无 `stale_owner_write_rejected`;✅ 玩家从 zone 1 重登后**落在 zone 1**(等待落点不牵引,设计文档 §12.7;owner_epoch 预期 E+2,`[ExitRelease][FenceConfirm] … result=inherit_absent`(*2026-12-07 起读作 `fence_confirmed`*)—— 两种形态下重登时 handoff 键都已不在:"124 没发出去"那一支,源端看门狗的取证脚本在同一原子步骤里删掉了本次标记 `"E:<ms>"`,随后是不存盘销毁、不走退出链,不写 A1′;"124 其实已送达"那一支,退出优先按原文撤回了标记,A1′ 走 `skip_handoff_inflight` 也不写。**从代码推的,首跑核对**;`inherit_deleted_older` 只在标记还留着的正常放行之后出现,如 §3.3 基线的第二条腿、R3),金币 = 出发值。*v2.6 更正:此前这里写的是 `inherit_deleted_older`,与 B3d「重登」对同一种 Redis 终态(owner_epoch = E+1、等待落点、没有 handoff 键)写的 `inherit_absent` 自相矛盾,是 v2.4 留下的。**v2.4 改期望:此前写的是"按等待落点被送到目标 zone(`Cross-zone redirect only`)",那依赖 R8,已被 GO-5 取代;出现 `Cross-zone redirect only` = scene_manager 或 login 还是旧二进制。*

**B3 —— Kafka 推重定向 / 路由失败之后的回滚(GO-2 单调回滚)**(2026-09-21 新增时是"推重定向失败 + 回滚也失败",对应设计文档 §12.5.6;**v2.6 按 GO-2 落码后的 HEAD 整体重写**,对应设计文档 §13.7;**代码未编译,本场景未实跑**)

**要验证的规则**:scene_manager 铸造之后推 Kafka 失败,要撤掉本次落点。GO-2 起回滚**只进不退**:location 退回本次之前的值,铸造过的 owner_epoch 再 `INCR` 一格(E+1 → E+2,回滚模式 `bump`)。跨 zone 传送的第一条腿是**凭 handoff 标记**铸造的,所以这次回滚另有三件事,与 `INCR` 在同一段 Lua 里原子完成(`owner_epoch.go` `luaRollbackPlayerPlacement`):以"所凭标记原样还在"为前提(不在就一个字节不动,`marker_gone`);把所凭标记原文作为**回滚回执**写进恢复出的 location;把标记**转写**成 `"E+2:<同一 ms>"`。源 scene 的取证(一段原子脚本:先删本族标记,再读 owner_epoch 与 location)因此只有三种结局 —— 回滚与源端取证都是同一个 Redis 上的原子脚本,只能一先一后,谁先谁后、回滚执行没执行,决定落在哪一列:

| | 回滚实际执行了(先于源端取证)| 回滚没执行(被 Redis 拒掉 / 出错)| 回滚迟到:所凭标记已不在 |
|---|---|---|---|
| scene_manager | `[RouteRollback] outcome=rolled_back mode=bump … receipt="E:<ms>" forwarded="E+2:<ms>"`;应答 7 带 `owner_epoch_after_rollback=E+2` | `[RouteRollback] outcome=redis_error …`(触发告警);应答 7 带 `owner_epoch_after_rollback=0` | `[RouteRollback] outcome=marker_gone … required_marker="E:<ms>"`(不告警);**一个字节不动**,应答 7 带 `owner_epoch_after_rollback=0` |
| Redis | owner_epoch = E+2;location 指回源节点、带回执 `"E:<ms>"`;handoff 在源端取证之前 = `"E+2:<同一 ms>"`(转写标记),取证之后为 nil | owner_epoch = E+1;location = 目标 zone 的等待落点;handoff 在源端取证之前 = `"E:<ms>"`(原标记),取证之后为 nil | owner_epoch = E+1;location 留在本次落点(跨 zone = 目标 zone 的等待落点);handoff 已不是所凭那一份(被源端取证删掉 / 被退出优先撤回 / 被目标节点的 A2′ 消费)|
| 源 scene 的结论 | 判定表 **B5**:采纳 E+2 → 解冻 → 强制存盘一次(`[ZoneTravel][RollbackAdopt] … adopting and unfreezing`)| 判定表 **B8**"已被放行":tip 3027 + 踢线 34 + 不存盘销毁(`[ZoneTravel][ClientReset]`,S3L1-1 第二层出口)| 源端**先**有了结论,回滚才因此不动:看门狗取证 → 判定表 B8(同左一列);或玩家已退出 → "退出优先"撤回标记、实体按普通退出销毁 |
| 客户端 | 留在原场景,收到 `kZoneTravelTargetBusy`,**不被踢**,能继续操作 | 收到 3027 后被踢回选服,重登即落地 | 被踢回选服(取证那一支)/ 本来就已断线(退出优先那一支);重登即落地 |
| 子场景 | **B3a** | **B3b** | **B3d**(退出优先那一支,可稳定注入);取证那一支见 B3a / B3b 的"判读";目标节点先消费令牌的那一支见 B3c 结局 3 |

`redis_error` 而回滚**其实执行了**(读超时一类,脚本跑完、应答丢了)时,Redis 与源端的现象同第一列(源端照样采纳),只有 scene_manager 这一行记的是 `redis_error` —— ACL 注入造不出这种形态,见 B3b 的"判读"。

与设计文档 §13.7「给 Gemini 的验证清单」第 8 步(GO-2 专项故障注入)的对应:B3a = 那里的"跨 zone 第一条腿回滚后采纳",B3a 的同 zone 变体 = "同 zone 回滚后采纳",B3c = "迟到投递",场景 **H1c** = "取证被拒",本节末尾"GO-2 专属验收点"第 6 条 = "疏散";B3b 是 §12.5.6 第二层出口的那一支,B3d 是"迟到投递"里"源端先退出"那一种结局的可稳定注入版本,第 8 步都没有单列。*(定稿规格里这几项叫 B4a / B4b / B5,设计文档与本文都不沿用,免得和判定表的行号 B4 / B5 撞名。)* keep 回滚(没铸造的落点、同节点 epoch 0 的铸造:只退 location,不动 epoch、不写回执)不在本场景里:那时源端手里的 epoch 没变,走的是判定表 B4"归属未变 → 解冻",源端现象同 B1。

- **共同前置**:
  - 生产口径(§3.1 第 2 步);基线 travel-smoke 能 OK 且 GO-2 三个计数为 0(§3.3);记下 `$P` 与当前 epoch `$E`(`GET player:{${P}}:owner_epoch`)。
  - **全栈同一批二进制**(§3.3 的 GO-2 一条)。scene 侧看 `[TravelHandoff]` 行末尾有没有 `rolled_back_adopted=`;scene_manager 侧事前没有现成判据,B3a 跑完才看得出 —— GO-2 之前的二进制回滚成功时不打 `[RouteRollback] outcome=rolled_back mode=bump …`,且 owner_epoch 回到 `$E` 而不是 `$E+2`。
  - **单测先于本场景**(给 Gemini 的顺序,前一步不过就不要往下跑):命令、环境与失败时保留什么以设计文档 §13.7「给 Gemini 的验证清单」第 1–6 步为准,这里只列顺序与看点:① 仓库根下 `gofmt -l go/scene_manager/internal/logic go/scene_manager/internal/metrics go/shared/ownerepoch` 应无输出 —— `owner_epoch.go` 的顶层 doc comment 里有大量列表 / 代码块,落码时没跑过 gofmt,Go 1.19 起 gofmt 会重排这类注释,有输出就先 `gofmt -w`、确认只动了注释排版再继续;② 在 `go/scene_manager` 下 `go build ./...`、`go vet ./internal/logic/... ./internal/metrics/...`、`go test ./... -count=1`,其中 `owner_epoch_crosslang_test.go` 的 `TestHandoffFenceScriptCopiesMatchCpp` 读 C++ 头文件里的两段 Lua 字面量与 Go 副本逐字节比(**必须是 PASS,不能是 SKIP** —— SKIP = 它没找到 C++ 头文件,跨语言守卫没生效),`TestMarkedRollbackAndRegistrationAreMutuallyExclusive` 锁凭标记回滚与入场登记(删标记)的互斥,`TestSourceJudgeScriptDeletesOnlyItsOwnLineageAndSeesReceipt` 锁取证脚本只删本族,`TestEnterScene_CrossZoneRedirectKafkaFailureBumpsEpochAndLeavesReceipt` / `TestEnterScene_RouteFailureAfterHandoffBumpsEpochAndLeavesReceipt` 是 B3a 两种形态的单测版,`TestEnterScene_CrossZoneRedirectFailureAfterMarkerWithdrawnKeepsAwaitingPlacement` 是 B3d 的单测版;③ C++ 编 scene 库与 `cross_zone_test`(`TravelOwnership.*` 七个用例,以及 `TravelFreezeCapEcs.LateMarkSetErrorOfOlderGenerationLeavesNewHandoffFrozen`);④ 本文场景 B1 / B2 / B3 与 §5 不变量。Go 单测跑在 miniredis 上,有三个行为与真 Redis 是否一致**要靠这一轮实跑确认**:Lua 表里的 `false` 转 nil、`SET … EX "300"` 用字符串参数、负数整数应答(回滚 Lua 的 `-after`);取证脚本的 `#!lua` 首行 miniredis 不认,单测里的副本去掉了它,那一条性质只能靠场景 H1c 实跑。
  - **旁路采样**:robot 失败后会立刻 cleanup(LeaveGame → 源 scene 退出存盘后写 A1′ 标记,location 也可能随 LeaveScene 被删),Redis 的中间态转瞬即逝。另开一个窗口,发起传送之前启动下面的循环,结束后按时间读它的输出(示意,**未执行过**;每轮三次 `docker exec`,实际周期约 0.5s,最短的那一格可能采不到,所以 Redis 直查只作旁证,**主证据是两边的日志**)。用 Unity 客户端做时玩家不会自动退出,可以直接查键。

    ```powershell
    while ($true) {
        $t = Get-Date -Format 'HH:mm:ss.fff'
        $e = docker exec redis redis-cli GET "player:{${P}}:owner_epoch"
        $h = docker exec redis redis-cli GET "player:{${P}}:handoff_fence"
        $l = docker exec redis redis-cli --no-raw GET "player:{${P}}:location"
        "$t epoch=$e handoff=$h location=$l"
        Start-Sleep -Milliseconds 200
    }
    ```

**B3a —— 回滚执行了:源端凭回执采纳解冻(GO-2 的核心验收点)**

- **注入**:`'\[travel-smoke\] at home' = { docker pause kafka }`(KF-PAUSE),不动 Redis。**保持 pause 到 robot 退出之后**(robot 打出 `TRAVEL_SMOKE_FAIL` 时源端必已取证完),先按下面核对,再 `docker unpause kafka`;提前 unpause 就滑进 B3c。
- **期望(scene_manager,第一条腿;落在哪个 SM 上不确定,G9,两个 zone 的都要看)**:`Cross-zone detected: … place=true mint=true` →(约 5s,Kafka 写超时)`Failed to push redirect to gate (placed=true), rolling back location/epoch: …` → `[RouteRollback] outcome=rolled_back mode=bump player=<P> epoch=<E+1>-><E+2> receipt="<E>:<t>" forwarded="<E+2>:<t>"`。**没有** `Cross-zone handoff released`。指标:`scene_manager_enter_scene_rollback_total{outcome="rolled_back"}` +1,其余 outcome 不动。
- **期望(scene z1,按序)**:`handoff started … (cross-zone)` → `Saving complete` → `requested EnterScene … corr=<N>` →(约 5–8s 后)`[ZoneTravel] EnterScene rejected for player <P> code=7 msg=redirect to gate failed: … owner_epoch_after_rollback=<E+2> corr=<N> correlated=1` → WARN `[ZoneTravel][RollbackAdopt] player <P> handoff was rolled back to this node (receipt=<E>:<t>, scene_manager rejected, evidence=failed): owner_epoch <E> -> <E+2>; adopting and unfreezing (metric=rolled_back_adopted)` → `[ZoneTravel] handoff aborted for player <P>: scene_manager rejected; unfreezing and keeping player on this node` → `[SavePlayer] Player <P> saved to Redis, DB write tasks enqueued (topic=db_task_zone_1, owner_epoch=<E+2>)` → `HandlePlayerAsyncSaved: Saving complete for player: <P>`。
  - **(2026-10-20 更正)**:序列里的两个 `Saving complete` 与 `DB write tasks enqueued` 已降为 DEBUG,本场景请按 §3.1 第 7 条把 `LogLevel` 调到 `1` 再跑。不调级时:第一个 `Saving complete` 以紧随其后的 `requested EnterScene … corr=<N>` 为凭;采纳之后的强制存盘以下面第 6 条的 db 侧 `owner-epoch advance … taskEpoch=<E+2>`(unpause 之后)和 `db_task_zone_1` 的 end offset 在 unpause 后增长为凭,`owner_epoch=<E+2>` 本身以采纳行的 `-> <E+2>` 与第 3 条的 `GET player:{${P}}:owner_epoch` 为凭。
  - **应答丢失的形态**(docker pause 下 kafka-go 的元数据查询不受 5s 写超时约束,可能拖过 zrpc 的 8s 服务端超时;同样算对):没有 `EnterScene rejected` 行,先是 `[ZoneTravel] handoff EnterScene transport failure … outcome unknown …`(gRPC deadline 10s,只记日志),`requested EnterScene` 之后约 30s 才出现 `[RollbackAdopt] … (receipt=<E>:<t>, EnterScene reply timed out, evidence=no_reply): …`,随后的 abort reason 是 `EnterScene reply timed out`。回滚已执行、源端还没取证的这段时间里,`GET player:{${P}}:handoff_fence` 读到的是转写标记 `"<E+2>:<t>"`。
  - `[TravelHandoff]` 增量:`started+1 started_cross_zone+1 rolled_back_adopted+1 aborted+1`(应答丢失的形态另有 `reply_watchdog_fired+1`);`granted` / `granted_without_reply` / `granted_client_reset` / `mark_sent_destroyed` / `returned_after_grant` / `rollback_receipt_anomaly` **不变**;`frozen_ms_max` ≈ 5000–8000(应答丢失时 ≈ 30000)。
- **期望(robot)**:`TRAVEL_SMOKE_FAIL step=travel-out reason=…failed after acceptance: SendTipToClient tip=3027…`(这条路径上文案里的"scene has unfrozen the player"是对的);**不出现** `kicked by server`。Kafka 仍暂停时 robot cleanup 的 LeaveGame 可能超时,属预期噪声。
- **GO-2 验收点(逐条核对,缺一条都不算 PASS)**:
  1. **采纳日志**:源 scene 有且只有一行 `[ZoneTravel][RollbackAdopt] … adopting and unfreezing (metric=rolled_back_adopted)`,其中 `receipt=` 的值 == scene_manager 那行的 `receipt="…"` == 本次交接写出的标记原文(可与旁路采样里铸造之前读到的 handoff 值对上)。
  2. **计数**:`rolled_back_adopted` +1,且与 `aborted` +1 成对。
  3. **epoch 多 2**:采纳行里是 `owner_epoch <E> -> <E+2>`;`GET player:{${P}}:owner_epoch` = `$E+2`(铸造 +1、回滚再 +1)。读到 `$E` = scene_manager 是 GO-2 之前的二进制;读到 `$E+1` = 回滚没执行,按 B3b 判。
  4. **location 带回执**:旁路采样(或 Unity 下直查)里,回滚之后的 `--no-raw GET player:{${P}}:location` 输出含本次标记原文 `<E>:<t>` 这串字符。采不到时以第 1 条的日志为准(采纳行只有在取证脚本读到这份回执时才会打)。
  5. **转写标记已被取证脚本删掉**:采纳之后、玩家退出之前,`GET player:{${P}}:handoff_fence` 为 nil —— 既不是原标记 `"<E>:<t>"`,也不是转写标记 `"<E+2>:<t>"`。robot 退出后键重新出现为 `"<E+2>:<t'>"`(`<t'>` ≠ `<t>`,对应源 scene 的 `[ExitRelease] mark written player=<P> mark=<E+2>:<t'> site=exit_release`)是 A1′,不是没删掉;这行 `mark written` 本身也是旁证 —— A1′ 是按 owner_epoch 条件写的,写成功说明实体缓存的 epoch 已是 E+2。**读到的恰是 `"<E+2>:<t>"`(毫秒与原标记相同)才是转写标记残留**,保留证据。
  6. **强制存盘与落库**:采纳之后有 `[SavePlayer] … owner_epoch=<E+2>`(2026-10-20 起是 DEBUG,看不到时按上面「2026-10-20 更正」取证);全程无 `HandlePlayerSaveRejected`、无 `[OwnerEpoch]` 行。unpause 之后 db(z1)出现 `owner-epoch advance: key=<P> … taskEpoch=<E+2> appliedEpoch=<E>`,`db_owner_epoch_guard_total{outcome="advance"}` 有增量(每个 msgType 各记一次,**首跑核对**),`{outcome="stale"}` 与 `db_stale_owner_write_rejected_total` 不动。
  7. **玩家还在原地、能动**:Unity 客户端下收到失败提示后仍能移动 / 操作(不是哑连接);robot 下以 cleanup 之后源 scene 走完正常退出链(`HandleExitGameNode: Player <P> is exiting the scene node (cause=…)` → `Destroying player: <P>`)为旁证。恢复后基线重跑 OK,金币 = 本轮出发值(没回档,也没重复加)。
- **判读(出现下面的形态时)**:
  - scene_manager 是 `outcome=marker_gone`、scene 是 `… was granted although … (moved_elsewhere)` + `[ZoneTravel][ClientReset]`:回滚晚于源端取证(Kafka 写卡过了 30s 看门狗)。结局自洽(不解冻、踢回重登),记为"未命中 B3a",如实记录回滚与取证的先后。
  - scene 出现 `[RollbackAdopt] … not adopting (metric=rollback_receipt_anomaly)` + `[MarkSentDestroy] … site=travel_receipt_anomaly`:判定表 B6,**不符合预期**,见下面"GO-2 专属验收点"第 2 条,保留全部证据。
  - scene 是 `handoff aborted … scene_manager rejected`,但**前面没有** `[RollbackAdopt]` 行、owner_epoch 仍是 `$E`:scene_manager 是 GO-2 之前的二进制(回滚把 epoch `SET` 回了旧值,源端按"归属未变"解冻)。换齐二进制重做。
  - 采纳之后出现 `HandleExitGameNode: … (cause=released_by_transfer)`:迟到的 ReleasePlayer(同 zone 变体才有,已登记残余,§6 GR-3),记录,不算本场景失败。
- **同 zone 变体(= 设计文档 §13.7 验证清单第 8 步的"同 zone 回滚后采纳")**:那份清单的验收口径要求同 zone 与跨 zone 两种采纳**都**通过;做不了(手头没有能发起同 zone 跨节点换图的客户端)就在 §7 里写"未验证",不要拿跨 zone 的 PASS 顶替。
  - **前置**:zone 1 起两个 scene 节点(`cpp-node-start -CppNodes scene -SceneCount 2 -Zone 1`);用 Unity 客户端(robot travel-smoke 只发跨 zone 传送;别的能发同 zone 跨节点换图的手段也行),玩家在其中一个节点上。
  - **注入**:先 `docker pause kafka`(换图请求走 gate → scene → scene_manager,这一段不经 Kafka),再让玩家换到**另一个节点**上的场景;保持 pause 到源 scene 打出采纳行并核对完,再 unpause。
  - **与跨 zone 的差别**:
    - 源 scene 先是普通换图被 18 拒,再起交接:`[ZoneTravel] EnterScene for player <P> needs a cross-node handoff (scene_manager code=18); starting same-zone handoff scene_id=… scene_conf_id=… corr=…` → `[ZoneTravel] handoff started for player <P> target_zone=1 (same-zone cross-node) …` → `Saving complete` → `requested EnterScene … corr=<N>`。
    - scene_manager:第一跳 `[Handoff] scene handoff temporarily rejected: …`(回 18,常规),第二跳铸造之后 `Failed to route player <P> to gate, rolling back location/epoch/counts: …` → `[RouteRollback] outcome=rolled_back mode=bump player=<P> epoch=<E+1>-><E+2> receipt="<E>:<t>" forwarded="<E+2>:<t>"`;没有 `Player <P> entered scene …`。
    - 源 scene 收到的拒绝行是 `[ZoneTravel] EnterScene rejected for player <P> code=7 msg=route player to gate failed: … owner_epoch_after_rollback=<E+2> corr=<N> correlated=1`,随后同样是 `[RollbackAdopt] … adopting and unfreezing` → `handoff aborted … scene_manager rejected` → `[SavePlayer] … owner_epoch=<E+2>`。
    - 落点之前 scene_manager 会给源节点发一次 ReleasePlayer,源 scene 打 `[gRPC] ReleasePlayer: player <P> has an ownership handoff in flight; leaving the outcome to the EnterScene reply / watchdog`(交接在途,不处理;正常)。**迟到**的那种(采纳之后才到,实体按 `released_by_transfer` 退出)见上面"判读"最后一条。
    - 失败 tip 是 `kEnterSceneFailed`(3023)而不是 3027;`[TravelHandoff]` 增量里没有 `started_cross_zone+1`。
    - 七条验收点照旧逐条核对(epoch 多 2、回执、转写标记被删、强制存盘都一样);第 7 条"能动"是同 zone 的重点 —— 采纳之后玩家仍在源节点的原场景里。

**B3b —— 回滚没执行(Redis 拒掉了回滚 EVAL):已放行销毁 + 踢线(S3L1-1 第二层出口)**

需要让第一条腿已铸造、Kafka 推送失败,而随后的回滚 EVAL 拿到 Redis 错误。手法:Kafka pause 撑住推送,epoch 一变(铸造完成)就用 ACL 拒掉 EVAL。go-redis 对 `NOPERM` 不重试,回滚一次即判 `redis_error`;而且 `NOPERM` 是执行之前被拒 —— 回滚**确定没执行**。GO-2 起源端的取证也是 EVAL(现为 `handoff_sql_barrier.h` `kJudgeOutcomeLua`),ACL 生效期间它同样被拒、源端只会保持冻结;所以 **ACL 必须在回滚失败之后尽快恢复**,让源端下一次取证能执行。*v2.5 及以前写的"源端的 `DEL` / `MGET` 不是 EVAL、不受影响"已作废;照旧步骤把 ACL 一直留到 `[ClientReset]` 出现,在 HEAD 二进制上是等不到的 —— scene 每次取证都打 `… judge script failed … err=NOPERM …`,拖到 robot 60s 预算断线(退出优先)或 70s 冻结上限(`site=travel_freeze_cap`),那是场景 H1c 的现象。*

- **前置**:同上面的"共同前置";本地 Redis 若不是 `default` 用户,下面的 ACL 命令换成实际用户名。
- **注入**:
  1. `'\[travel-smoke\] at home' = { docker pause kafka }`(KF-PAUSE)。
  2. 每 100ms 查一次 `GET player:{${P}}:owner_epoch`,一旦变成 `$E+1`(铸造完成),立即 `docker exec redis redis-cli ACL SETUSER default -eval -evalsha`。可用的窗口就是 Kafka 写超时那约 5s。
  3. 盯两个 zone 的 scene_manager 日志,一出现 `[RouteRollback] outcome=redis_error` 就**立即** `docker exec redis redis-cli ACL SETUSER default +eval +evalsha`。**最迟不晚于 scene 打出 `requested EnterScene` 之后 25s**:第一道 30s 应答看门狗的那次取证必须落在 ACL 恢复之后,否则它也被拒、要再等 30s,robot 的 60s 预算会先到(滑成"退出优先",记 SKIP 重做)。*2026-12-22 更正:取证被拒之后由 1s 冻结扫描每秒重做,ACL 一恢复最迟 1s 就判得出来,不再卡 30s 的节拍;25s 留作建议值,给 robot 的 60s 预算留余量。*到 25s 还没看到 `redis_error` 也要恢复(Kafka 写卡得比预期久:zrpc 服务端超时 8s ≥ 归属查询 1.5s + Kafka 写超时 5s + 1.5s 余量,但 docker pause 下 kafka-go 的元数据查询不受写超时约束),此后回滚会正常执行,结局落到 B3a 或其"判读"里的 `marker_gone` 一支,记为"未命中 B3b"。
  4. 等 robot 退出(被踢),按下面核对,再 `docker unpause kafka`。
  - 已知副作用:`-eval` 期间全服 EVAL 都失败(含 scene 的存盘 Lua、scene_manager 的其它落点、撤回标记的条件删),属预期噪声,窗口尽量短;恢复后 scene_manager 的 Redis 熔断器可能还开几秒。
- **通过口径(三者都要有)**:
  - scene(z1),按序:`requested EnterScene … corr=<N>` →(约 5–8s)`[ZoneTravel] EnterScene rejected for player <P> code=7 … owner_epoch_after_rollback=0 corr=<N> correlated=1` → ERROR `[ZoneTravel] travel outcome judge script failed or returned a malformed reply for player <P> (scene_manager rejected, evidence=failed, err=NOPERM …); keeping the player frozen, the freeze sweep retries`(ACL 还没恢复,取证被拒,**没有解冻**;冻结扫描每秒重做一次,恢复之前每秒一行)→(ACL 恢复之后 1s 内)WARN `[ZoneTravel] travel for player <P> was granted although the reply was lost/failed (scene_manager rejected, evidence=failed): owner_epoch <E> -> <E+1> (moved_elsewhere); destroying source-side entity` → `[ZoneTravel][ClientReset] player <P> (scene_manager rejected, evidence=failed): owner_epoch <E> -> <E+1>, location awaits placement in zone 2; sending tip 3027 + KickPlayer so the client re-logs in` → … → `[travel_granted_without_reply] local entity for player <P> destroyed without persisting (local state abandoned)`。
    - `<reason>` 是最近一次核实的来由,扫描重做时沿用上一次的。ACL 拖过 30s 才恢复时应答看门狗会插进来,之后变成 `EnterScene reply timed out`,证据仍是应答带来的 `failed`(排障以 `evidence=` 为准)。
    - 两种同样算对的变体:7 号应答丢了(同 B3a 的"应答丢失的形态")→ 没有 `EnterScene rejected` 与 `judge script failed` 两行,证据是 `no_reply`;ACL 恢复得比 7 号应答触发的那次取证还早(脚本化注入时可能)→ 没有 `judge script failed`,`was granted although …` 与 `[ClientReset]` 紧跟在 `EnterScene rejected` 之后、`<reason>` 是 `scene_manager rejected`。
    - `[TravelHandoff]` 增量:`started+1 started_cross_zone+1 verify_deferred+<取证被拒的次数> granted+1 granted_without_reply+1 granted_client_reset+1`(ACL 拖过 30s 才恢复时另有 `reply_watchdog_fired+1`;上面两种变体 `verify_deferred` 都不动,前一种有 `reply_watchdog_fired+1`);`rolled_back_adopted` / `aborted` **不变**,全程**没有**任何 `[RollbackAdopt]` 行。
  - scene_manager:`Failed to push redirect to gate (placed=true), rolling back location/epoch: …` → `[RouteRollback] outcome=redis_error Redis error rolling back player location/epoch; execution uncertain, arrival may remain: player=<P> mode=bump epoch=<E+1> epoch_after=<E+2> required_marker="<E>:<t>" err=NOPERM …`;`scene_manager_enter_scene_rollback_total{outcome="redis_error"}` +1(拿注入前后两次 `curl …/metrics` 快照做差 —— 这就是告警 `SceneManagerEnterSceneRollbackRedisError` 的表达式盯的那条序列;`plan_error` 序列应不出现或不变)。第一条腿落在哪个 SM 上不确定(G9),**两个 zone 的 SM 都要看**。
  - robot:日志有 `kicked by server` 且 `reason` 含 `3027`。scene 先发 tip 后发 34,但 scene→玩家推送不保证顺序(`player_message_utils.h:7-9`),所以 robot 的 FAIL 文案两种都算命中:`TRAVEL_SMOKE_FAIL … failed after acceptance: SendTipToClient tip=3027…`(tip 先到;文案里的"scene has unfrozen the player"对本路径不成立,忽略)或 `TRAVEL_SMOKE_FAIL … received KickPlayer during travel…`(34 先到)。
- **状态核对**:`owner_epoch` = `$E+1`(**不是** `$E+2`:回滚没执行);`EXISTS player:{${P}}:handoff_fence` = 0(源端取证时删掉了原标记;源实体是不存盘销毁的,不走退出链,所以这里不会有 A1′);`stale_owner_write_rejected` 为 0;无 `[OwnerEpoch]` 行。
- **重登**:恢复后重跑基线,能落地(从 zone 1 进:等待落点无持有者、直接铸造;epoch 预期 `$E+2`,**从代码推的,首跑核对**),金币 = 本轮出发值(冻结时那次存盘就是最终态)。
- **未命中 / 异常的判读**:
  - SM 是 `outcome=rolled_back mode=bump …`、scene 是 `[ZoneTravel][RollbackAdopt] … adopting and unfreezing` 再 `handoff aborted …`、`owner_epoch` = `$E+2` = ACL 翻晚了,回滚在 EVAL 被拒之前已成功 —— 这就是 B3a,把结果记到 B3a 那一栏;B3b 最多重试一次,仍不中如实记录。
  - SM 是 `redis_error` 但 err 不是 `NOPERM`(读超时 / EOF 一类),scene 却是 `[RollbackAdopt] … adopting and unfreezing`、`owner_epoch` = `$E+2`:回滚其实执行了、只是应答丢了,源端凭回执采纳 —— **合法结局**(§2.3 告警判读),如实记录;ACL 注入造不出这种形态。
  - SM 是 `outcome=marker_gone`:回滚在源端取证之后才执行(ACL 恢复后 Kafka 写才超时),源端已按"已被放行"销毁,结局与本场景相同,记录先后。
  - SM 是 `superseded` = 有并发请求,记录现象。
  - scene 出现 `[ClientReset] not resetting client … location is not this handoff's awaiting placement` = 不符合预期,保留全部证据。
- **Unity 客户端**(可选,需服务端就位):同一注入下,客户端日志先 `[tip] id=3027` 再 `[gate] kicked by server reason=3027`,选服界面显示"目标区暂时繁忙…请重新登录。",而不是通用的"连接已断开"。
- **同 zone 变体(可选)**:同 zone 跨节点换图加同样的注入,确认**不踢线**(源实体被销毁而 gate 会话仍绑在源节点上,哑连接是已知限制,设计文档 §12.5.6 残余 1),记录现象。

**B3c —— unpause 之后的迟到投递("kafka-go 报错但 broker 其实已投递";尽力而为,= 设计文档 §13.7 验证清单第 8 步的"迟到投递")**

Kafka 暂停期间那条被判超时的 RedirectToGateEvent / RoutePlayerEvent,可能在 unpause 之后被 broker 补投出去。GO-2 用"令牌互斥"保证这不会造成双持有:目标节点载入前的 A2′(先核对 owner_epoch == 路由带来的 E+1,再删标记)与凭标记的回滚(先要求所凭标记原样还在,再 `INCR` 到 E+2)是同一个 Redis 上的两段原子 Lua,只能一先一后。

- **注入**:做完 B3a(或它的同 zone 变体)后 `docker unpause kafka`,**让客户端保持在线**观察 1–2 分钟(Unity 客户端;robot 此时已退出,gate 上没有会话,迟到的消息会被丢弃 —— robot 下本场景多半观察不到任何现象,记"未命中")。想撞"目标先载入"那一支(结局 3),要在 scene_manager 打出 `Failed to push redirect …` / `Failed to route player …` 的**那一刻前后**(铸造后约 5s)unpause —— unpause 得早,Kafka 写直接成功,根本没有失败与回滚(就是一次正常的传送 / 换图,记"未命中");unpause 得晚,回滚早已执行完(结局 1 / 2)。回滚紧跟在写超时之后(毫秒级),这个窗口**手工几乎撞不到**;这条互斥本身由 Go 单测 `TestMarkedRollbackAndRegistrationAreMutuallyExclusive`(两种先后)与 `TestEnterScene_RouteFailureKeepsPlacementWhenMarkerAlreadyConsumed` 覆盖,实跑撞不到不算缺口。
- **可接受的结局**(命中任一种都算对):
  1. **回滚先执行、迟到的路由后到(同 zone 变体)**:目标 scene 打 WARN `[ExitRelease][FenceConfirm] player=<P> epoch=<E+1> result=inherit_epoch_mismatch …`,随后 ERROR `[PendingEnter] refusing entry player=<P> owner_epoch=<E+1> … reason=holder qualification is stale (confirm returned -1) …`(计 `fence_confirm_refused`),不建实体(目标 scene 可能仍有一行 `HandlePlayerAsyncLoaded: Loading player <P>` —— 那只是异步读盘回来了,以有没有 `refusing entry` 为准);*2026-12-07 更正:owner_epoch 在目标节点入场登记之前就已是 E+2,是**登记**回 -1、每秒重试到 15s 截止后拒绝(客户端收进场失败 tip),不载入、走不到 A2′,目标 scene 没有任何 FenceConfirm 行与 `inherit_*` 增量;以"目标节点没有建出实体、15s 后客户端收到失败"为准;*源节点仍按 B3a 采纳了 E+2。gate 可能已按这条迟到的路由把会话改绑到目标节点:客户端收到 3023、"能看不能动",要重登;重登后 location 指回源节点(epoch E+2),数据无损。这是已登记的残余(gate 没有 epoch 栅栏,§6 GR-3)。
  2. **回滚先执行、迟到的 124 后到(跨 zone)**:客户端在收到失败 tip 之后又收到 124 并跟随去目标 zone;源 scene 走正常断线退出(存盘 + A1′ `"<E+2>:<t'>"`),目标 zone 的第二条腿凭这份标记过换手门、再铸一次(epoch E+3;A1′ 写出之前可能先回一次 18,重试即过),玩家落在目标 zone,金币 = 出发值 —— 相当于一次迟到但成功的传送。
  3. **目标先落地、回滚后到**:
     - 同 zone 变体:迟到的 RoutePlayerEvent 先到目标节点,它的 A2′ 删掉原标记(`result=inherit_deleted_older`;*2026-12-07:删标记的是入场登记,A2′ 行读作 `fence_confirmed`*)并建实体,随后 scene_manager 的回滚回 `[RouteRollback] outcome=marker_gone …`(§2.3 `marker_gone` 的第一种来源)。源 scene 取证读到(E+1,指向目标)→ `… was granted although … (moved_elsewhere)`,销毁自己、不踢线;玩家在目标节点正常游戏,owner_epoch 停在 E+1。
     - 跨 zone:第一条腿的落点是等待落点,没有节点会去跑 A2′ 消费令牌;抢在回滚之前的只能是**第二条腿的落点**(客户端跟随迟到的 124,目标 zone 不凭标记再铸一次 → E+2)。此时回滚发现 location 与 epoch 已被推进,回的是 `[RouteRollback] outcome=superseded …`(**不是** `marker_gone`)。源 scene 取证读到 epoch = E+2、location 在目标 zone 的节点上、没有回执 → `(moved_elsewhere)`;证据为 `failed` / `no_reply` 时另有一行 `[ZoneTravel][ClientReset] not resetting client … location is not this handoff's awaiting placement (epoch advanced by another request) …`(只销毁不踢 —— 客户端本来就已经跟着 124 走了;这一行在 B3b 里是异常,在这里是预期)。
  4. **源端先退出**(客户端在回滚之前断线,退出优先撤回了原标记):scene_manager 是 `marker_gone`,location 停在目标上;跨 zone 时重登直接落地,同 zone 见 §2.3 `marker_gone` 的第二种来源。这一种结局不必碰运气,**B3d** 是它的可稳定注入版本。
- **不可接受**(任何一条出现都保留全部证据):同一名玩家在两个 scene 进程上各有一行 `[SavePlayer] … owner_epoch=<同一个值>`;`HandlePlayerSaveRejected`;db 的 `STALE-OWNER-WRITE rejected`;源节点已打 `[RollbackAdopt] … adopting and unfreezing`,目标节点却对同一个 E+1 的路由建出了实体(有 `result=inherit_deleted_*` / `inherit_absent` 而没有 `refusing entry`;*2026-12-07 起看 `result=fence_confirmed`*)。
- 没命中任何一种(什么都没发生)不算失败,如实记录。本子场景的现象全部是**从设计与代码推出来的**,首跑以实际为准并回改本节。

**B3d —— 迟到的回滚:所凭标记已不在 → `marker_gone`,一个字节不动(退出优先那一支;可稳定注入)**

要验证:凭 handoff 标记铸造的落点,回滚以"所凭标记原样还在"为前提(`owner_epoch.go` `luaRollbackPlayerPlacement` 返回 3)。源端已经对这次交接下了结论之后(这里用"退出优先"撤回标记来造),迟到的回滚**既不 `INCR`、也不动 location、也不写回执 / 转写标记** —— 否则 location 会被指回一个已经没有实体的源节点。对应的 Go 单测是 `TestEnterScene_CrossZoneRedirectFailureAfterMarkerWithdrawnKeepsAwaitingPlacement`。注入手法就是场景 R5 加上 Kafka 暂停。

- **前置**:同"共同前置";旁路采样照开。
- **注入**:`'at home' = { docker pause kafka }`;`'travel out' = { Start-Sleep 2; K-ROBOT }`。Kafka 保持暂停到 scene_manager 打出 `[RouteRollback]` 行之后再 `docker unpause kafka`。时序的意思:`travel out` 之后 1s 内 scene_manager 已铸造完、卡在 Kafka 写上(约 5s);+2s 杀 robot,源 scene 的"退出优先"在这 5s 里把原标记撤回;写超时之后回滚才执行。
- **期望(scene z1,按序;后半同 C2)**:`handoff started … (cross-zone)` → `Saving complete` → `requested EnterScene … corr=<N>` →(K-ROBOT)`HandleExitGameNode: Player <P> is exiting the scene node (cause=client_disconnect)` → `[SavePlayer] skip: zone travel handoff already requested for player <P>` → `HandleExitGameNode: player <P> already persisted (dirty-save fast path); finishing exit inline` → `FinishExitAfterPersist: player <P> exited during ownership handoff; dropping handoff intent (exit wins) handoff_mark_written=1` → `[ExitRelease] not writing release mark player=<P> reason=skip_handoff_inflight …` → `Destroying player: <P>` → `[ZoneTravel][WithdrawMark] withdrawn player=<P> mark=<E>:<t>` →(约 5s 后,7 号应答到达时实体已不在)`[ZoneTravel] EnterScene reply for player <P> but entity is gone (exited during travel); ignoring corr=<N> error_code=7`。
  - 全程**没有** `[RollbackAdopt]`、`handoff aborted`、`was granted although`、`[ClientReset]`;30s 看门狗到期时实体已不在,不打任何行。
  - `[TravelHandoff]` 增量:`started+1 started_cross_zone+1 exit_wins+1`,其余不动;`[ExitRelease]`:`skip_handoff_inflight+1`,`written` 不变。
- **期望(scene_manager,两个 zone 的都要看,G9)**:`Cross-zone detected: … place=true mint=true` →(约 5s)`Failed to push redirect to gate (placed=true), rolling back location/epoch: …` → `[RouteRollback] outcome=marker_gone required handoff marker gone (target consumed token, or source scene confirmed / withdrew it); retaining arrival without player-count decrement: player=<P> epoch=<E+1> required_marker="<E>:<t>"`。**没有** `outcome=rolled_back`,没有 `Cross-zone handoff released`。指标:`scene_manager_enter_scene_rollback_total{outcome="marker_gone"}` +1,其余 outcome 不动(`marker_gone` 不触发告警)。
- **状态核对(unpause 之前就可以查)**:`GET player:{${P}}:owner_epoch` = `$E+1` —— **不是** `$E+2`(回滚没有 `INCR`),也不是 `$E`;`EXISTS player:{${P}}:handoff_fence` = 0(原标记被撤回,没有转写标记;本形态也不写 A1′);`--no-raw GET player:{${P}}:location` 的输出里**没有** `<E>:<t>` 这串回执(location 仍是目标 zone 的等待落点,一个字节没动)。
- **重登**:unpause 后重跑基线。T1 从 zone 1 登录:等待落点不牵引(设计文档 §12.7,同场景 R5),无持有者、直接铸造 —— scene_manager `Player <P> entered scene … (zone 1, home_zone 1, owner_epoch <E+2>)`,scene `[ExitRelease][FenceConfirm] player=<P> epoch=<E+2> result=inherit_absent`(*2026-12-07 起读作 `fence_confirmed`*);金币 = 本轮出发值(冻结时那次存盘就是最终态)。epoch 与 `inherit_*` 的具体取值**从代码推的,首跑核对**。
- **通过标准**:✅ scene_manager 记 `marker_gone`,且 owner_epoch 停在 `$E+1`、location 没有回执、handoff 键不存在(三样合起来 = 回滚一个字节没动);✅ 源端走退出优先,零解冻、零采纳;✅ 重登落地、金币不回档;✅ 无 `stale_owner_write_rejected`、无 `[OwnerEpoch]` 行。
- **未命中的判读**:
  - scene_manager 没有任何 `[RouteRollback]` 行,而是 `[Handoff] Source scene withdrew handoff marker during cross-zone admission; no redirect sent for this request: …`(回 18,`reason="handoff_pending_withdrawn"`)或 `[Handoff] cross-zone redirect temporarily rejected: …`:K-ROBOT 早于铸造,撤回先到 —— 铸造 Lua 自己就拒了,什么都没改(正确行为,但没测到回滚)。把 `Start-Sleep` 加到 3 重做。
  - scene_manager 是 `outcome=rolled_back mode=bump …`:K-ROBOT 晚于回滚(Kafka 写失败得比预期快)。源端多半已收到 7 号应答并采纳,之后才是普通退出 —— 那是 B3a 的现象,记到 B3a,把 `Start-Sleep` 减到 1 重做。回滚与应答之间只有毫秒;退出恰好卡进去时,退出优先的撤回会把转写标记 `"<E+2>:<t>"` 一并删掉:撤回脚本先核资格仍是本次交接的,再按毫秒戳删标记(2026-10-23 起),日志是 INFO `[ZoneTravel][WithdrawMark] withdrawn player=<P> mark=<E>:<t>`,此后 `EXISTS player:{<P>}:handoff` = 0 —— 设计内的合法结局(标记只会让换手门放行,删掉它不回档;重登落回源节点不过门,被挑到别的节点会回 18,直到断线租约到期清掉 location),照录即可。*此前这里写的「按原文撤回、删不到转写标记、只有 DEBUG `nothing to withdraw`」是 10-23 之前的行为,2026-11-12 订正。*
  - "取证那一支"的 `marker_gone`(回滚晚于 30s 看门狗取证)不在这里造:它要 Kafka 写卡过 30s,见 B3a"判读"第一条。
- 本子场景的时序同样是**从代码推出来的**,首跑以实际为准并回改本节。

**GO-2 专属验收点(汇总;B3 各子场景与其它场景共用)**

1. **采纳只认回执(判定表 B5)**:即 B3a 的七条 —— `[ZoneTravel][RollbackAdopt] … adopting and unfreezing` 一行、`rolled_back_adopted` +1、采纳后 owner_epoch 比请求前多 2、location 带 `rollback_receipt`(= 本次标记原文)、Redis 里的转写标记已被取证脚本删掉、强制存盘的 `owner_epoch=<E+2>`、db 记 `advance` 不记 `stale`。应答回显 `owner_epoch_after_rollback` **不是**验收点:它只进日志,为 0 或应答丢失都不影响结论。
2. **回执异常恒 0(判定表 B6)**:任何场景下 `rollback_receipt_anomaly` 增量为 0,没有 `[RollbackAdopt] … not adopting`,没有 `[MarkSentDestroy] … site=travel_receipt_anomaly`。非 0 时先查三件事:ERROR 行里 `cached_epoch / mark_epoch / redis_epoch / location_epoch / location_on_self` 哪一项对不上;owner_epoch 键是否被淘汰过(`redis_epoch=0`;本地 docker redis 是 `allkeys-lfu`,理论上淘汰得到它);是否新旧 scene_manager 混跑。**已登记的残余**:B6 收口之后 Redis 里没有可当断线释放标记(A1′)用的 handoff 标记 —— 取证脚本已在同一原子步骤里删掉本族标记(原标记 `E:t` 与转写出来的 `E+2:t`),收口既不撤回也不补写;被踢的玩家重登时若被挑到别的节点,会一直回 18(`ErrHandoffPending`),直到 location 被 LeaveScene 清掉或被挑回本节点。只伤活性,不伤数据(§6 GR-1)。
3. **"放行后又回来"不当成回滚(判定表 B7,`returned_after_grant`)**:本文的单玩家场景里应为 0。出现时源端的动作是固定的:不解冻、不存盘销毁、不踢线,随后若有路由到达本节点则从盘上重新加载。三种来源按 WARN 行里的 `owner_epoch moved <E> -> <E'>` 与 `receipt=` 区分:`<E'>` 为 0 → owner_epoch 键被淘汰、读成了 0;`receipt=` 非空且不等于本次标记原文 → 回滚链(第三方凭转写标记铸造后又被回滚,回执是 `E+2:t` 这类转写形态)或更早一次交接留下的陈旧回执;`receipt=` 为空且 `<E'>` 大于 `<E>`(正常是 ≥ E+2:放行出去 +1,派回来再 +1)→ 确实被放行过、之后又被派回本节点。三种都**不得**伴随 `[RollbackAdopt] … adopting`:把"放行后又回来"误判成回滚,等于用冻结时的旧内存覆盖别人的进度,这正是 B7 要挡的(单测 `TravelOwnership.ReturnedAfterGrantIsNotMistakenForRollback`)。
4. **告警表达式已并入 `plan_error`**:`deploy/k8s/scene-manager-alerts.yaml` 里 `SceneManagerEnterSceneRollbackRedisError` 的表达式是 `outcome=~"redis_error|plan_error"`(1d831acb5)。B3b 之后 `redis_error` 那条序列 +1 即命中;`plan_error` 按构造不可达,本文没有注入手法,只核对"规则文件里的表达式确实带它,且全程该序列不出现或不变"。"第一次出现可能漏报"的盲区见 §2.3。
5. **取证被拒时不解冻(判定表 B2)**:见场景 **H1c**(ACL 拒 EVAL / OOM 下取证脚本整体被拒,源端一直冻结到上限,标记不被删)。
6. **疏散改派不覆盖转写标记**(可选,尽力而为;= 设计文档 §13.7 验证清单第 8 步的"疏散",时序很窄,造不出记 SKIP):B3a 的"应答丢失的形态"下,在回滚已执行(SM 已打 `rolled_back mode=bump`)、源端尚未取证的那约 25s 里让源节点对这名玩家做排空 / 疏散改派。期望源 scene 打 INFO `[EmergencyRelocate] handoff mark not written for player <P> … owner_epoch moved on …`(条件写不覆盖转写标记)—— 这一行与节点数无关,是本条的核心。改派的 EnterScene 之后怎样,**取决于它落到哪个节点**(改派不指定场景:`SendEmergencyRelocateEnterScene` 的 scene_id / scene_conf_id 都留 0,由 scene_manager 在本 zone 挑大世界频道):
   - **落到另一个 scene 节点**(前置:zone 1 **至少两个** scene 节点 —— §3.1 第 3 步的单节点环境不满足,要先 `cpp-node-start -CppNodes scene -SceneCount 2 -Zone 1`,并且这次确实被挑到了另一个节点):这才是跨节点交接,凭转写标记 `"<E+2>:<t>"` 过换手门(不回 18)并铸造,owner_epoch 变为 **E+3**。
   - **落回源节点**(单 scene 节点时排空改派只能如此;多节点时也可能被挑回来):scene_manager 按同落点重连或同物理节点换图处理,**不过换手门、也不铸造**(`enterscenelogic.go` `EnterScene`:换手门只在 `crossNodeHandoff` 时过,它要求 `!samePlacement && !samePhysicalNode`;铸造条件是 `!samePhysicalNode`,同节点 epoch 0 的铸造除外),owner_epoch **仍是 E+2**,同样不回 18。这种结局不要按"没到 E+3"判失败,照录落点节点与 epoch。
   - 整节点疏散(节点已丢身份)在单节点环境下没有别的活节点可落,改派多半被拒(回 1,从代码推的),测不到本条。

   *v2.6 更正:此前这里无条件写"凭转写标记过换手门,owner_epoch 变为 E+3",漏了"至少两个 scene 节点、且落到另一个节点"的前提;设计文档 §13.7 验证清单第 8 步"疏散"是同一句,以本条为准。*排空的触发手法见场景 V「共用前置」(`DestroyScene`,记得带 `zone_id`;静态编写、未实跑);整节点疏散仍没有注入手法。CPP-3(设计文档 §13.8)已落码(v2.7,未编译):本条的条件写与 `handoff mark not written … owner_epoch moved on` 原文未变,改派另有 `[RelocateConfirm]` 各行(§2.4 v2.7 表)。本条情形下按代码推应是 `tracking … earlier_reply_possible=1`(被退出优先作废的那次交接标记已写)、`sent … mark_write=epoch_moved`,不要按 V1 的 `earlier_reply_possible=0` 判:应答到达时不立即核实,而是打 `waiting for settle … evidence=reply_succeeded verdict=unread`。之后看落点,两种都不踢线 —— **落到另一节点**:发送后约 15s 才 `verify` → `resolved … outcome=granted`;**落回源节点**:不等 settle,进场路由一到就转 `landing … reentered=1`(路由先于应答到达时连 `waiting for settle` 也没有,同 V1 的"另一种次序"),1–2s 内(取决于异步载入)`resolved … outcome=landed_here … verdict=unread`,全程没有 `verify` 行。
7. **标记不在时回滚一个字节不动(`marker_gone`)**:见 **B3d**。任何场景里只要 scene_manager 记了 `marker_gone`,就核三样 —— owner_epoch 停在本次铸出的 E+1(不是 E+2)、location 里没有本次标记原文的回执、handoff 键里没有 `"<E+2>:<同一 ms>"` 形态的转写标记。`marker_gone` 与 `[RollbackAdopt] … adopting and unfreezing` **不得**对同一次交接同时出现:前者说回滚没动,后者说源端读到了回执,两者同时成立 = 回滚 Lua 的"先查令牌、后写"被改坏了,保留全部证据。

验收口径:设计文档 §13.7 验证清单第 9 步对故障注入的要求是 —— B3a 的跨 zone 与同 zone 两种采纳都通过(第 1 条),B3c 至少命中一种结局且没有"不可接受"项。本文另加自己的恒 0 项:第 2、3 条在所有场景里成立,第 4 条核过规则文件。H1c、B3b、B3d 与第 6 条做了就如实记结果,做不出来记 SKIP / 未命中。缺哪一条就在 §7 里写"未验证",不要写成通过。

**B3 失败时保留**:两个 zone 的 scene_manager 日志里全部 `[RouteRollback]`、`Failed to push redirect` / `Failed to route player`、`Cross-zone` 行;scene 日志里全部 `[ZoneTravel]`、`[TravelHandoff]`、`[ExitRelease]`、`[SavePlayer]` 行;旁路采样的输出;注入前后四个指标端口的快照;robot 全量输出。

**B3 回归**:基线 travel-smoke 通过后 `granted_client_reset` / `rolled_back_adopted` 不变、robot 不出现 `kicked by server`、scene_manager 没有新的 `[RouteRollback]` 行;B1 仍是"解冻 + tip,不踢线"。

### 场景 C:玩家在交接窗口内退出("退出优先",标记须被撤回)

**C1 —— 标记还没写就退出**

- **注入**:`'at home' = { R-PAUSE 20000 }`;`'travel out' = { Start-Sleep 3; K-ROBOT }`。
- **期望**(PAUSE 结束后,scene z1)二选一,都算对:
  - 常见:`HandlePlayerAsyncSaved: player <P> is exiting; dropping in-flight zone travel intent (exit wins) handoff_mark_written=0` → `Player marked for unregistration: <P> (cause=client_disconnect, resave_rounds=…)` → `Destroying player: <P>` →(异步)`[ExitRelease] mark written player=<P> mark=<E>:<ms> site=exit_release`;
  - 若交接那次存盘走了 dirty-save 快路径(标记的 `SET` 已经排进被暂停的连接):`FinishExitAfterPersist: … (exit wins) handoff_mark_written=1`,随后 `[ZoneTravel] handoff mark landed but travel intent is gone/replaced …; not requesting EnterScene`,`DEL` 排在 `SET` 后面按序执行;这一形态**不写** A1′:`[ExitRelease] not writing release mark player=<P> reason=skip_handoff_inflight …`。
  - `[TravelHandoff]`:`started+1 exit_wins+1`,`granted / aborted` 不变。
- **通过标准**:✅ 实体正常销毁,**没有**以冻结态悬挂(无 `orphan PlayerFrozenComp` ERROR);✅ `player:{<P>}:handoff`:常见形态下 = `"E:<ms>"`(A1′ 断线释放标记,E == 当前 owner_epoch,`<ms>` 晚于交接开始,TTL ≤ 300),快路径形态下不存在;✅ `owner_epoch` 未变;✅ 基线重跑 OK(v2.4 起不必等 30s 断线租约),金币 = 本轮出发值(退出那次存盘落地了)。*v2.4 改期望:此前常见形态也要求键不存在;A1′ 落地后退出收敛时会写一份释放标记(设计文档 §12.6.3 第二步)。标记已写的那次交接被退出抢先时不写(M11),所以两种形态的期望不同。*

**C2 —— 标记已写、应答未回时退出(本场景的核心)**

- **注入**:`'at home' = { K-SM }`;`'travel out' = { Start-Sleep 3; docker exec redis redis-cli GET "player:{<P>}:handoff"; K-ROBOT }`(`<P>` 要从上一轮已知;`robot_9601` 的 player_id 跨轮不变)。
- **期望**(scene z1,按序):`[SavePlayer] skip: zone travel handoff already requested for player <P>` → `HandleExitGameNode: player <P> already persisted (dirty-save fast path); finishing exit inline` → `FinishExitAfterPersist: player <P> exited during ownership handoff; dropping handoff intent (exit wins) handoff_mark_written=1` → `[ExitRelease] not writing release mark player=<P> reason=skip_handoff_inflight …`(v2.4,M11:交接 EnterScene 可能在途,不写新标记)→ `Destroying player: <P>`。`[TravelHandoff]`:`exit_wins+1`;`[ExitRelease]`:`skip_handoff_inflight+1`,`written` 不变。30s 后应答看门狗到期时实体已不在,**不应**再有 `handoff aborted`。
- **Redis**:K-ROBOT 之前 `GET` 返回 `"E:<ms>"`;之后 1s 内 `EXISTS player:{<P>}:handoff` = **0**;`owner_epoch` = E。(v2.4 期望不变:本场景 A1′ 走 `skip_handoff_inflight`,键之后**不应**重新出现;若出现 `"E:<新 ms>"` = M11 没生效,保留证据。)
- **通过标准**:✅ 标记被撤回(这是 09-18 复审 P1 修的点:不撤回的话,玩家 30s 内重连回本节点继续玩,之后任意一次跨节点 EnterScene 都能凭这份旧标记免存盘过门 → 回档,`player_lifecycle.cpp:857-867`);✅ 恢复 SM 后基线重跑 OK。
- **与场景 F 的交叉处(缺陷 D-1,修复已于 2026-09-20 落码、未编译未验证)**:旧实现撤回用的 `DEL` 被 `redis && redis->connected()` 守着,Redis 断开时静默跳过、连日志都没有,标记残活到 300s TTL。现在两个撤回点统一走 `WithdrawHandoffMark`(待撤回表 + 按标记原文的条件删除 + 重连 / 1s 定时器重试,见 `handoff_mark_withdraw.h` 与设计文档 §12.1-A)。Redis 不通时的期望见 **F3**;不要把 C2 的通过外推到 Redis 不通的情形。
- 撤回现在有日志与计数(原缺口 G3 已补):成功 `[ZoneTravel][WithdrawMark] withdrawn player=<P> mark=<E>:<ms>`(INFO);当场发不出去 / 应答丢失 `[ZoneTravel][WithdrawMark] deferred … reason=redis_unavailable|dispatch_failed|reply_lost|reply_error`(首发 ERROR,后续重试 DEBUG + 每轮一条 WARN 汇总);`[TravelHandoff]` 行末尾 `withdraw_deferred=` / `withdraw_expired=`。C2(Redis 正常)下应只看到一条 `withdrawn`,两个计数增量为 0。

### 场景 D:目标 zone / 目标地图不可用

**D1 —— 目标 zone 不存在(第一条腿的地图只读预检拒绝;"没有可用 gate"那一支见本节末尾)**

- **注入**:拷一份配置改目标(`run/` 在 `.gitignore:68`,不会脏工作树):把 `robot/etc/travel_smoke.yaml` 拷到 `run\etc\robot\travel_smoke_d1.yaml`,`visit_zone` 改成一个**不存在**的 zone(如 `9`;robot 只校验非 0 且 ≠ home_zone,`robot/config` `TravelSmokeConfig.validate`)。仍在 `robot/` 目录下跑 `.\robot.exe -c ..\run\etc\robot\travel_smoke_d1.yaml`。
- **期望**:
  - scene_manager(第一条腿落在哪个 SM 上不确定,G9,两个 zone 的都要看):Error `[Travel] Cross-zone travel rejected: target zone has no world channel for this map; no state changed: player=<P> gate_zone=1 target_zone=9 map=default world scene_conf_id=<c>` → 回 1;`scene_manager_enter_scene_rejected_total{zone_id="9",reason="travel_map_unavailable"}` +1。`map=default world` 对应 `travel_smoke.yaml` 缺省的 `scene_config_id: 0`(查的是 World 表第一行那张图),配了非 0 值时是 `map=requested map`(这两个取值 2026-10-13 的日志英文化当时没改,之后已改成英文;更早的二进制打中文 `默认大世界` / `指定地图`)。**不出现** `Cross-zone detected`、`Cross-zone redirect failed … no gate nodes available for zone 9`、`[Handoff] cross-zone redirect temporarily rejected` —— 请求停在 `EnterScene` 第 2 步的只读预检(`rejectTravelToUnopenedMap`:`SCARD world_channels:{ctl:9}:<c>` 为 0)上,它排在归属查询、换手门与 `handleCrossZoneRedirect`(挑 gate 在这里面)之前。
  - scene(z1):`[ZoneTravel] EnterScene rejected for player <P> code=1 msg=no world channel for conf <c> in target zone 9; player state untouched owner_epoch_after_rollback=0 corr=<N> correlated=1` → `[ZoneTravel] handoff aborted for player <P>: scene_manager rejected; unfreezing and keeping player on this node`。
  - robot:`TRAVEL_SMOKE_FAIL step=travel-out reason=…failed after acceptance: SendTipToClient tip=3027…`。
  - *v2.6 更正:此前这里写的是 `Cross-zone detected: … target_zone=9 place=true …` → `Cross-zone redirect failed for player <P>: no gate nodes available for zone 9`,scene 侧 `msg=no gate available in target zone`。按当前的 `enterscenelogic.go`,离区放行在挑 gate 之前先过地图只读预检,不存在的 zone 9 没有任何世界频道,那两行日志与那条 msg 都出不来;通过标准不受影响。*
- **通过标准**:✅ scene_manager **一个字节没改**(`owner_epoch` 仍是 E;无 `Cross-zone handoff released`);✅ 标记已撤回;✅ 冻结时长是亚秒级(`frozen_ms_max` 不被这一轮刷新到秒级);✅ 玩家留在原场景可继续操作(robot 失败后的 cleanup 能正常 LeaveGame,下一轮基线 OK)。
- 注意:C++ 侧判不了目标 zone 存不存在(没有 zone 表,`player_lifecycle.cpp:1455-1456`),所以这是**受理后失败**,不是同步拒绝;`kZoneTravelTargetZoneNotFound` 只在目标为 0 或本 zone 时同步返回。
- **"目标 zone 没有可用 gate"那一支**(scene_manager `Cross-zone detected: … place=true …` → `Cross-zone redirect failed for player <P>: no gate nodes available for zone <Z>` → 回 1;scene 侧 `EnterScene rejected … code=1 msg=no gate available in target zone …`)要"目标 zone **有**这张图的世界频道、etcd 里却没有任何 gate"才走得到。本地**没有现成的注入手法**:不存在的 zone 停在上面的地图预检上;D2 硬杀 zone 2 的全部 gate 之后,gate 的 etcd 租约 60s 内 scene_manager 仍把票据签给死 gate(那是 D2 的现象)。按代码推,用 D2 的手法、等死 gate 的登记消失之后(2026-12-22 起不占端口的话只要几秒)再发起传送应能走到(**未核对**;做了就照录,不做记 SKIP)。状态上的期望与本场景相同:一个字节不改,源端解冻 + tip。

**D2 —— 放行之后目标 zone 才不可达(票据过期未落地)**

- **注入**:`'at home'` 钩子里硬杀 zone 2 的全部 gate 进程(PID 取自 `cpp_nodes.pid.json` 的 `z2_gate*`)。gate 的 etcd 租约 60s 内 scene_manager 仍会把票据签给这个死 gate。*2026-12-22 起每个被杀的 gate 都要接着用 HOLD-PORT(§3.2)占住端口才是这样。*
- **期望**:第一条腿**照常放行**(`Cross-zone handoff released … (awaiting placement)`,源实体 `[travel_redirect] … destroyed`);robot 在跟随 124 时失败:`follow gate redirect failed` → `TRAVEL_SMOKE_FAIL step=travel-out`。此刻**没有任何节点持有该玩家**,location 是 `{zone=2, node_id="", owner_epoch=E+1}`。
- 重登(从 zone 1 进):**v2.4 起不论 300s 内外**,等待落点都不牵引(设计文档 §12.7,R8 已被取代),scene_manager 按 gate zone(zone 1)落点并铸造新 epoch(E+2),不出现 `Cross-zone redirect only`;第 3b 步仍对这条传送残留查归属(未映射回 20)。*v2.4 改期望:此前写的是"300s 内再次把连接送往 zone 2、过 300s 才回家"。*
- **通过标准**:✅ 下一次重试即能在 home zone 进游戏(不再需要等 300s);✅ 金币 = 出发值(交接前那次存盘就是最终态,没回档);✅ 全程无双持有(两个 zone 的 scene 日志里 `HandlePlayerAsyncLoaded: Loading player <P>` 不重叠)。
- 恢复 zone 2:`cpp-node-start -CppNodes gate -Zone 2`。

**D3 —— 目标地图不可用**(可选)

- 同步拒绝那一半 travel-smoke 的 T2b 已经覆盖(`[ZoneTravel] rejected: scene_config_id is not a world map`,`reject_map_tip` 非 0)。
- scene_manager 第一条腿的只读预检(`[Travel] Cross-zone travel rejected: target zone has no world channel for this map`,`reason="travel_map_unavailable"`,回 1 → 源端解冻):**场景 D1 就是它**。目标 zone 不存在 = 该 zone 下任何一张图的频道集合都是空的,D1 的手法正好造出"目标 zone 没开这张图"的条件,这一半按 D1 的结果填,不必(也不要)手工 `DEL world_channels:{ctl:2}:<conf>` —— 那会破坏 zone 2 的频道登记,world_init 是否自动重建**未核对**。D1 没覆盖的只剩"zone 存在、World 表里有、偏偏这张图没开频道"这一种:本地两个 zone 用同一份表、开同样的频道,造不出来;它与 D1 走的是同一段代码(`rejectTravelToUnopenedMap`),不单独要求。*v2.6 更正:此前这里写"造不出这个条件、首跑可 SKIP",与 D1 的实际走向矛盾。*
- 第二条腿回落(`[Travel] Pending destination map unavailable; falling back to default world`,`reason="pending_map_fallback"`)同理无现成注入手段。

**D4 —— 目标 zone 有 gate 在排空或卡住:挑 gate 分档(v3.4 新增;`gate-load-balancing-design.md`「满载与停写的 gate」,代码未编译、本场景未实跑)**

第一条腿在 `handleCrossZoneRedirect` 里挑目标 zone 的 gate 签票。挑之前按 `gatepick.Eligible` 分档:完全合格的(没排空、没停写、没到自报 `max_connections` 的 90%)优先;没有时退到连得上的(排空中或到水位,但没停写);全部停写才退到全部。票签出去之后源实体就销毁,连不上只能断线重登,所以这里看的是「票有没有签给最可能连得上的那台」。

- **前置**:zone 2 至少两台 gate(下称 G_a、G_b,node_id 从 etcd `GateNodeService.rpc/zone/2/node_type/4/` 或 `run\pids\cpp_nodes.pid.json` 对上进程)。本地一个 zone 起两台 gate 的起法**未核对**,起不了就整段记 SKIP。每一步都核 robot 跟随的 124 里目标地址是哪台 gate 的客户端地址,以及 scene_manager 两个指标的增量(§3.1 第 6 条:两个 zone 的 scene_manager 都要看)。
- **D4a 排空中的 gate 不被选**:`docker exec redis redis-cli -c SET 'gate:{gm:2}:<G_a>:draining' <当前 Unix 秒> EX 600`(键与值的格式同 `k8s_gate_drain.ps1` 写的标记;2026-11-12 起键带目标 zone 的 tag),跑 §3.3 基线。期望:去程票签给 G_b;`scene_manager_gate_redirect_excluded_total{zone_id="2",reason="draining"}` +1;`TRAVEL_SMOKE_OK`。测完 `DEL 'gate:{gm:2}:<G_a>:draining'`。
- **D4b 整区都标了排空**:G_a、G_b 都打标记再跑基线。期望:照常传送到其中一台;`scene_manager_gate_redirect_fallback_total{zone_id="2",reason="draining"}` +1;scene_manager ERROR `eligibleTargets: no gate of zone 2 is fully eligible (stale=0 draining=2 full=0 of 2); picking among the reachable ones …`;`TRAVEL_SMOKE_OK`。测完删两条标记。
- **D4c 卡住的 gate 不被选**:要能挂起进程的环境(Linux / K8s 上 `kill -STOP <G_a 的 pid>`;Windows 本机没有现成手法,记 SKIP)。挂起 G_a,**等 45s 以上**(zone 2 的 login 镜像判停写要 30s,再等一个 10s 的发布周期),之后只跑**一次**基线。期望(2026-11-10 起):
  - 这一次就把票签给 G_b,不需要 scene_manager 先攒历史;落在哪个 scene_manager 副本上都一样。
  - `redis-cli -c GET 'gate:{gm:2}:<G_a>:stale'` 为 `"1"`,`TTL` 在 30 以内;zone 2 的 login 指标 `login_gate_pick_stale_marks_total{outcome="written"}` 在涨。
  - `excluded_total{zone_id="2",reason="stale"}` +1;ERROR `eligibleTargets: gates of zone 2 left out of the redirect because their etcd record has not been rewritten for 30s … node_ids=[<G_a>]`。
  - 变体 D4c′(可选):先停掉 zone 2 的全部 login 再挂起 G_a,确认没有标记时退回只靠本进程历史:第一次传送可能签给 G_a,隔 35s 以上的第二次起在同一个 scene_manager 副本上避开它。
  - `kill -CONT` 恢复后:G_a 的标记至多 30s 后自然过期,`GET` 返回 nil;之后 G_a 重新参与跨区重定向。
- **D4d 排空中的健康 gate 胜过卡住的 gate**:D4c 的挂起(G_a)加上 D4a 的标记打在 G_b 上。期望:票签给排空中的 G_b,`fallback_total{reason="draining"}` +1、`excluded_total{reason="stale"}` +1。2026-11-06 之前排空与停写分两层各自回落,这一步会签给卡住的 G_a、robot 在跟随 124 时失败。
- **通过标准**:✅ 每一步的落点与上面一致;✅ 指标增量与期望一致,`excluded_total` 不计被回落用上的 gate(D4b 里 `reason="draining"` 的 excluded 不增长);✅ §5 全局不变量照核;✅ 恢复后 §3.3 基线仍是 `TRAVEL_SMOKE_OK`。

### 场景 E:单 scene 节点硬崩后的属主接管(§11.5)

- **前置**:生产口径;zone 1 单 scene 节点 `z1_scene`,有 ≥1 名玩家在线且**不在交接中**。现成的常驻在线驱动是 `.\robot.exe -c etc/robot_smoke.yaml`(3 个 stress 机器人登 zone 1)——它在双 zone + 生产口径下能否登上、密码口径(该 yaml 写的是 `dev-local-secret-2026`,travel_smoke 是 `123456`)**未核对**,以能登上为准。
- **注入**(2026-12-22 改了顺序,原来是先杀再补,理由见时间线下面的注):先 `cpp-node-start -CppNodes scene -SceneCount 2 -Zone 1` 补备用节点;再记 T0,K-SCENE 杀 `z1_scene`;停掉 robot 再重启它(= 玩家重登),每 30s 左右试一次。*(v2.5 注)备用节点必须在死节点租约到期**之前**起:C++ 节点启动时取全局最小空号,租约到期后才起的进程可能复用死节点的 node_id,撞上 GO-3(见 §6),接管永不触发。v3.1 注:GO-3 已落码,复用原号时改走场景 RS 的接管(判据换成"持有实例已不在册",时间线与指标都不同);本场景要测的是"节点号消失"这条路,所以仍按这里的时机补备用节点,拿到原号就改记到场景 RS。*
- **期望时间线**:

  | 阶段 | scene_manager 现象 |
  |---|---|
  | T0 → 租约到期(≤60s)| 节点仍在 etcd 注册表 → `playerLocationOwnerDead` 为假。请求被 18 暂拒(`handoff_pending_no_marker`),**或**被解析回死节点、回 0 → gate(z1)`[SceneEntry] forward deferred … failure=not_connected` → 约 20s 后 `[SceneEntry] giving up`,客户端收 3023 + 踢线 34 回选服(缺口 G7,拿不准是哪一种;v2.5 CPP-2 起不再是静默超时,见场景 SE)|
  | 租约到期 | leader:`[ReentryBarrier] Recording node death time: zone=1 node=<n> barrier=20s` |
  | 屏障内(20s)| `[ReentryBarrier] dead_owner_takeover: previous owner just declared dead, reentry barrier needs …`;`reentry_barrier_blocked_total{site="dead_owner_takeover"}` 上涨;请求仍回 18 |
  | 屏障过后 | `Location owner node confirmed dead and reentry barrier elapsed; treating as unowned: player=<P> … dead_node=<n>` → `Player <P> entered scene … on node <新节点> (… owner_epoch E+1)` |

  db:每名被接管的玩家一条 `owner-epoch advance`。

  *2026-12-22 起:死节点的登记 3～9 秒就由同机还活着的 C++ 节点撤掉([cross-zone-scene-travel.md](../design/cross-zone-scene-travel.md) §11.9),谁撤谁打 WARN `Revoking lease … left behind by a process that is gone`,在 gate、battle、备用 scene 的日志里找。「T0 → 租约到期」这一段缩短为几秒,之后的屏障与接管不变。备用节点因此要在杀之前就起好:杀了之后再补起,死节点的号多半已经空出来,它拿到原号就成了场景 RS。要验「等满租约」这条老路径,用 HOLD-PORT(§3.2)。*

  *2026-12-22 晚些时候起,玩家不用自己重登:登记消失 3 秒后,gate(z1)对还绑在死节点上的会话打 WARN `[SceneEntry] scene node is gone and no new route arrived, …`,推 1003、关连接;Unity 客户端随即自动重连,进场请求在 login 里等屏障。robot 没有自动重连,本场景仍按上面的办法重启它。要验自动回来,用 Unity 客户端,期望与时间线见 [scene-node-loss-player-recovery.md](../design/scene-node-loss-player-recovery.md) §2。*
- **通过标准**:
  - ✅ 总锁定时长 ≈ 租约 TTL + 20s + 重试间隔(2026-12-22 起 ≈ 3～9 秒 + 20s + 重试间隔,见上),**无需运维清 location**;
  - ✅ `enter_scene_owner_dead_takeover_total{zone_id="1"}` 的增量 == 死节点上回来的玩家数(不是它的若干倍);没有节点死亡的其它时段它恒 0;
  - ✅ `db_stale_owner_write_rejected_total == 0`、无 `[OwnerEpoch]` 行(死节点写不了任何东西);
  - ✅ 数据 = 死节点最后一次成功存盘(周期存盘默认 300s,`redis.cpp:84-86`;这段进度丢失是崩溃固有代价,**不算失败**)。
- **判定要的是正面证据**:scene_manager 在屏障窗口内重启过的话,新进程没有"亲眼看到节点消失"的本地记录(`load_reporter.go:125-170` `nodeGoneObservedAt`),会多等;这属于 fail-closed,记现象不算失败。
- **未设计注入手法的反面**:节点没死、只是丢了 etcd 租约(僵尸)。预期是老进程 `[EmergencyRelocate] node identity lost; …` 自己存盘 + 写标记 + 请求改派;若它没来得及、又被接管铸了新 epoch,它之后的存盘会被 `HandlePlayerSaveRejected … (metric=stale_owner_write_rejected)` 拒绝并自毁——**这是全文唯一一处 `stale_owner_write_rejected` 非 0 属于预期的情形**。(限本 runbook 的故障注入场景;一般运行中的另一种预期来源 —— 旧节点退出存盘迟到被守卫拒 —— 见 §9。)

### 场景 E2:判死时 death_at 写不进(v2.5 新增,GO-6 推迟摘除;设计文档「P3 收尾:GO-6 / GO-4 残余 / 告警盲区」一节,代码未编译、本场景未实跑)

验证:scene_manager 判死一个节点时若 `node:{ctl:<z>}:{n}:death_at` 写不进,**不把它摘出负载集**(节点按存活处理、谁都不能接管),补写成功后才摘(`recovered`),补不上则满一个再入屏障后不带标记摘(`expired`,告警)。

- **前置**:生产口径;zone 1 单 scene 节点 `z1_scene`,有 ≥1 名玩家在线且不在交接中(同场景 E 的常驻在线驱动)。先记下 Redis 原配置,结束时要原样恢复:

  ```powershell
  docker exec redis redis-cli CONFIG GET maxmemory          # 本地 compose 默认 8gb(= 8589934592)
  docker exec redis redis-cli CONFIG GET maxmemory-policy   # 本地 compose 默认 allkeys-lfu
  ```

- **注入**:
  1. 记 T0,K-SCENE 杀 `z1_scene`,**随即**补备用节点(`cpp-node-start -CppNodes scene -SceneCount 2 -Zone 1`,同场景 E;理由见下面"恢复")。死节点要等 etcd 租约(`NodeTTLSeconds: 60`)到期才会被 scene_manager 判死。*2026-12-22 起杀掉后要接着用 HOLD-PORT(§3.2)占住它的端口才是这样,否则 3～9 秒就判死,来不及做第 2 步。*
  2. **租约到期前**(约 T0+40s;三条命令事先备好)压住 Redis 的写。**顺序不能反**:本地策略是 `allkeys-lfu`,先压上限会立刻按 LFU 淘汰键(含玩家数据)。

     ```powershell
     docker exec redis redis-cli CONFIG SET maxmemory-policy noeviction
     docker exec redis redis-cli INFO memory                       # 读 used_memory
     docker exec redis redis-cli CONFIG SET maxmemory <used_memory 的当前值>
     ```

     noeviction 下内存超过上限时,会增内存的写(SET / SETEX 等)一律被拒(OOM),不淘汰任何键;ZREM / DEL 照常。上限取**当前值(或略低)**:取得略高时,死节点的 `SETEX death_at` 可能正好落在余量里写成,注入不中。**全局副作用**:期间所有进程的写(存盘、会话、scene_manager 的落点 Lua)都会失败,属预期噪声;窗口尽量短,期间不做别的场景。
  3. 等租约到期(约 T0+60s),之后二选一:
     - **E2a(recovered)**:看到下面第一条 DeferDetach 日志后 **20s 内**解除限制 —— 先放开上限、再恢复策略:`CONFIG SET maxmemory <原值>`,然后 `CONFIG SET maxmemory-policy <原值>`。
     - **E2b(expired)**:保持限制 ≥25s(屏障 20s + 一拍 5s),看到 `expired` 那行后再按上面的顺序解除。
- **期望**(zone 1 的 scene_manager;本地每个 zone 一个 SM,即领导者):
  - 租约到期:`[ReentryBarrier][DeferDetach] Node declared dead but death_at not persisted or load-set removal failed; retaining in load set (treated as alive), retrying each tick: zone=1 node=<n> … err=write death_at: zone=1 node=<n>: …`(`err=` 里包着的 `write death_at: …` 是 `markNodeDeath` 返回的 error 文本,不是日志文案;2026-10-13 的日志英文化没有改它,2026-12-07 按"Go 错误值文案用英文"由中文 `写 death_at 失败` 改为英文,之前的二进制仍打中文);**没有** `[ReentryBarrier] Recording node death time`;指标 `scene_manager_node_detach_deferred_total{zone_id="1",outcome="deferred"}` +1(同时出现值为 0 的 `expired` / `abandoned` 序列)。
  - 之后每 5s 一条 `[ReentryBarrier][DeferDetach] Still unable to write death_at, waited <d> / barrier 20s; retrying next tick: …`。
  - 推迟期间 `docker exec redis redis-cli ZRANGE scene_nodes:{ctl:1}:load 0 -1 WITHSCORES` **仍含**该节点,`GET node:{ctl:1}:<n>:death_at` 为 nil;`enter_scene_owner_dead_takeover_total{zone_id="1"}` **不涨**,没有 `Location owner node confirmed dead … treating as unowned`。这段时间让玩家重登可以作旁证,但 scene_manager 自己的写也被 OOM 拒着,重登失败的形态(回 8、18,或 G7 的第二种 —— v2.5 CPP-2 起是 gate `[SceneEntry] giving up` + 3023 + 踢线 34,不是超时;死节点此时租约已到期、已从 etcd 注销,gate 报 `node_not_found`,约 3s 就放弃)不能单独当证据,以"没有接管"为准。
  - **E2a**:解除后的下一拍 `[ReentryBarrier] Recording node death time: zone=1 node=<n> barrier=20s` → `[ReentryBarrier][DeferDetach] death_at backfill succeeded; removed from load set (waited <d>): zone=1 node=<n>`;`outcome="recovered"` +1。之后按场景 E 的时间线走屏障(death_at 从补写时刻起算)与接管。
  - **E2b**:`[ReentryBarrier][DeferDetach] Still unable to write death_at after <d> since first attempt >= barrier 20s; removing without marker (…): zone=1 node=<n> err=…`;`outcome="expired"` +1;节点离开负载集、death_at 仍为 nil。若这一拍看到的是 `Failed to remove from load set; retrying next tick` —— go-zero 的 Redis 熔断可能因连续 OOM 错误对 ZREM 也快速失败(**拿不准**),记录现象,不算失败,解除限制后下一拍应补写成功并记 `recovered`。告警 `SceneManagerNodeDetachWithoutDeathMark` 的表达式在之后 10 分钟内成立(本地没有 Prometheus / Alertmanager,手工拿注入前后两次 `curl -s http://127.0.0.1:9150/metrics` 快照做差即可)。屏障已由推迟态兜满,解除限制后接管不必再额外等 20s。
- **恢复**:`CONFIG GET` 确认两项都回到原值;重登探针同场景 E。备用 scene 节点之所以要在第 1 步杀节点之后**立即**补:让它在死节点租约还在时取号;租约到期后才起的新进程会取全局最小空号、可能复用死节点的 node_id,那就成了场景 RS 的形态(v3.1 起 GO-3 已落码,会在多等一个屏障后接管,但测的已不是本场景的推迟摘除)。
- **通过标准**:✅ 推迟期间节点一直在负载集里,**零接管**(`takeover_total` 增量 0);✅ E2a 记 `recovered`、E2b 记 `expired`,各 +1,`abandoned` 为 0;✅ 恢复后玩家能重新进入,数据 = 死节点最后一次成功存盘(同场景 E);✅ 无 `stale_owner_write_rejected`。
- **失败时保留**:scene_manager 日志里所有 `[ReentryBarrier]` 行;注入前后 `:9150/metrics` 快照;`ZRANGE` / `GET death_at` 的输出;`CONFIG GET` 的恢复记录。

### 场景 RS:scene 进程崩溃后以原节点号重启,接管名下玩家(v3.0 新增,GO-3;设计文档 §13.10,代码未编译、本场景未实跑)

*v3.1:本场景 v3.0 时叫 G3,与 §6 的观测缺口 G3 重名,改叫 RS(Restart, Same node id)。*

C++ 节点号从 1 往上取最小空号,崩溃后租约到期再起的进程几乎总会拿回原号。修复前:location 指向的节点号仍在册,scene_manager 按同落点重连、不铸造;新进程按原 owner_epoch 登记交接资格,被「同 E 不同实例」拒绝,玩家永远进不了场景,LeaveScene 也拿不到释放证据。

- **前提**:zone 1 至少两个 scene 节点,玩家 P 在节点 N 上;`AllowUnsafeCrossNodeHandoff=false`。记下:
  - `GET player:{<P>}:owner_epoch` = E;
  - `HGET player:{<P>}:handoff_fence handoff_fence` 的第二段(`|` 分隔)= 节点 N 当前进程的实例号;
  - etcd `SceneNodeService.rpc/` 下节点 N 那条 JSON 的 `nodeUuid` 与上一项相同。
- **注入**:
  1. 保持 P 在线,`taskkill /F` 杀掉节点 N 的 scene 进程(硬崩,不走优雅停机)。
  2. 等它的 etcd 键消失(租约到期;2026-12-22 起同机还有别的 C++ 节点活着时只要 3～9 秒)。
  3. 用同一配置重启这个 scene 进程,确认它拿回原号 N(启动日志的 node_id;etcd 键回来、`nodeUuid` 已换)。重启早于租约到期时它会拿到别的号,那就是场景 E 的形态,本场景记 SKIP。
  4. 让 P 重登(robot 重连,或客户端回选服后登录)。
- **期望**:
  - **屏障从哪一刻起算**(v3.1 订正,v3.0 写的"重启后"不对):从本副本**记下旧实例离开注册表**的那一刻起算,而不是从新进程重启起算。记下的时机取最早的一个:watch 收到旧键的 DELETE(租约到期那一刻);watch 收到同号键的 PUT、`nodeUuid` 已换且旧实例不在册;全量重同步后发现它不在册;以上都没赶上时,第一次 EnterScene / LeaveScene 去 etcd 复核判它不在册(此时打下面那条 INFO)。所以租约到期 20s 之后才重启的,重启后第一次重登可能**直接接管**、看不到 17;要看到屏障内的 17,在租约到期后尽快重启并立即重登。
  - 屏障内的重登:scene_manager 回 17;本副本 watch 没看到旧实例消失时先打 INFO `[OwnerReplaced] holder instance is gone from etcd while node N is now registered by instance <新uuid>; reentry barrier … starts now …`,`owner_replaced_recheck_total{result="absent"}` +1;`reentry_barrier_blocked_total{site="replaced_owner_takeover"}` 每次 +1;location 与 owner_epoch 一个字节不变,不发路由。已有记录的屏障内重试不再去 etcd 复核(`owner_replaced_recheck_total` 不涨)。
  - 屏障之后的重登:INFO `[OwnerReplaced] Location owner process was replaced by a new process reusing its node id and the reentry barrier elapsed; treating as unowned: player=<P> …`,紧跟 `Player <P> entered scene … (… owner_epoch <E+1>)`;`enter_scene_owner_replaced_takeover_total{zone_id="1"}` +1;`enter_scene_owner_dead_takeover_total` 不动。
  - 之后 `HGET … handoff_fence` 第一段 = E+1、第二段 = 新实例号;P 进场,金币等于崩溃前最后一次落盘的值。
  - 变体(不重登、等断线租约):player_locator 清理调 LeaveScene,屏障内 `reentry_barrier_blocked_total{site="replaced_owner_leave_release"}` +1、location 保留;屏障过后 `leave_holder_release_total{verdict="owner_dead"}` +1、location 被删;下一次登录按首次落点铸造。
  - 变体 RS-e(可选,有全局副作用,单独做):屏障过后、重登之前停 etcd(`docker stop etcd`),重登应回 17,`owner_replaced_recheck_total{result="error"}` +1,ERROR `[OwnerReplaced] etcd re-check failed; rejecting retryably without any write …`,location 与 owner_epoch 不变;恢复 etcd 后再重登应正常接管。停 etcd 期间所有服务的注册续租都会失败,窗口要短于 `NodeTTLSeconds`(60s),否则会把活节点判死,串到场景 E;能在 30s 内做完更好,超过半个租约场景服会进入「身份不确认」。
- **通过标准**:✅ 屏障内全是 17 且状态不变;✅ 屏障后恰好一次接管,epoch 只前进 1;✅ 新进程登记资格成功、玩家进场;✅ 没有 `stale_owner_write_rejected`(旧进程已死,不该有人带旧 E 写)。
- **修复前的现象(对照)**:重登一直进不了场景,scene 侧角色入场登记反复失败、客户端收 3023;scene_manager 每次都走同落点重连、不铸造。

### 场景 UQ:持有节点在当前代从未登记成功,scene_manager 带围栏撤销(v3.2 新增;`location-release-binding.md` §17,代码未编译、本场景未实跑)

location 记着 (节点 N, E),节点 N 活着,却从未在 E 下登记成功(入场登记在写资格之前被拒)。N 拿不出 E 下的资格,会话结束凭证判 `no_qualification`、不写标记;§15 起等待超时不再授权删 location。修复前这条 location 永久卡住:LeaveScene 一直回 FailedPrecondition,跨节点重登一直 18。修复后:请过 N 释放、过了宽限(`UnqualifiedHolderRevokeGraceSeconds`,缺省 120s,按 Redis TIME 从等待计时起点算),scene_manager 原子复核「资格原件缺失或属于更早的代次、没有 E 代标记、location / owner_epoch / §16 修订都没变」,然后 `INCR owner_epoch` 并删 location。

- **前提**:zone 1 只起一个 scene 节点 N(变体 UQ-b 需要第二个节点 M);`AllowUnsafeCrossNodeHandoff` 取值不影响 UQ-a(LeaveScene 的释放门不受旁路影响),UQ-b 必须为 `false`(旁路下跨节点落点不回 18,释放门不触发)。记下 `$P`。
- **注入(示意,未执行过)**:让 N 的入场登记必然失败、进程照常在册 —— 用**错误的** `MMORPG_ACCOUNT_DIRECTORY_SECRET_SCENE` 启动 N(data_service 验签失败,`RegisterRoleAdmission` 被拒,15s 截止后 `RejectRoleAdmission`,资格不写)。不要直接删 / 改 `handoff_fence` 来造:那会在 N 实际持有玩家时伪造「没有资格」,撤销会把正在玩的实体围栏掉(这正是撤销的前提 I-1 所排除的情形)。
- **UQ-a(LeaveScene 一侧)**:
  1. `$P` 登录,被派到 N:scene_manager 铸 E、location 指向 N;N 侧入场登记被拒(三次失败或 15s 截止,先到为准),客户端收 3023。记 `GET player:{${P}}:owner_epoch` = E,`HGET player:{${P}}:handoff_fence handoff_fence` 为 nil(新角色)或第一段 ≠ E。
  2. 让 `$P` 退出(robot 结束 / LeaveGame)。player_locator 清理调 LeaveScene:`leave_holder_release_total{verdict="pending"}` 涨、N 收到 `session_ended` 释放,scene 侧 `[ReleaseFence] session-ended credential: … qualification=no_qualification` WARN。
  3. 宽限内(从第 2 步第一次 pending 起 < 120s)每次重试都是 pending,location 与 owner_epoch 不变。
  4. 宽限后的下一次重试(清理通道按 claim 超时约 30s 一拍,所以实际在 120–150s 之间):scene_manager ERROR `[UnqualifiedRevoke] holder never qualified … site=leave … fence_epoch=<none|e≠E> … outcome=revoked`,`leave_holder_release_total{verdict="revoked_unqualified"}` +1;`GET …:owner_epoch` = E+1;location 键消失;`player:{${P}}:leave_release_wait` 消失;旧场景 `SCARD instance:{ctl:<z>}:<scene>:members` 减 1;`HGET … handoff_fence` 与第 1 步相同(撤销不写资格)。存档库里这名玩家 `player_store` 的 kind 0 行 `owner_epoch` = E(第 1 步之前它停在上一任的代次;撤销前按 E−1 围到 E)、`holder_instance` 为空、`released` = 1(11-05 起)。清理任务就此 ACK(不再看到 pending)。
  - 「围写权行失败就不撤销」这一支只有单测(`TestLeaveScene_UnqualifiedRevokeWaitsWhenPlayerStoreFenceFails`):LeaveScene 开头的角色目录强读与围写权行走同一个 data_service,本地停掉它时清理在强读那一步就失败,走不到这里。
  5. 用正确的密钥重启 N,`$P` 重登:按无持有者落点铸造(≥ E+2),登记成功、进场。
- **UQ-b(登录撞门一侧)**:第 1 步之后不退出,而是在宽限内补起第二个节点 M(正确密钥),让 `$P` 的重登被派到 M(N 的频道满员或指定 M 上的场景):每次重登 18、`enter_holder_release_total{verdict="delivered"}` 涨,第一次撞门开始计时;宽限后的那一次撞门在回 18 之前撤销 —— ERROR `[UnqualifiedRevoke] … site=enter … outcome=revoked`,`enter_holder_release_total{verdict="revoked_unqualified"}` +1,owner_epoch = E+1、location 消失;下一次重登在 M 上落点铸造、进场。派不到 M(又回到 N,同物理节点不铸造)时 N 照旧登记失败,记 SKIP 重做。
- **反面检查**:
  - N 用**正确**密钥、`$P` 正常在 N 上玩,另一个客户端以同账号从别的节点顶号(撞门 18 → 释放门请 N 释放):N 的资格原件属于 E,宽限过后只有 INFO `[UnqualifiedRevoke] not revoking: … verdict=qualified`,不撤销;N 按会话结束释放退出存盘、写 A1′,下一次重登凭标记放行。
  - 宽限内(或第一次撞门就)不撤销;`revoked_unqualified` 只在 location 真被删掉时涨。
- **通过标准**:✅ 宽限前 location / owner_epoch 一个字节不变;✅ 宽限后恰好一次撤销,owner_epoch 只前进 1,人数只扣 1;✅ 撤销后 scene 侧不再出现这名玩家的 `no_qualification`;✅ 全程没有 `stale_owner_rejected_exiting`(N 上没有这名玩家的实体,不该有人带 E 写)。
- **修复前的现象(对照)**:第 4 步一直 pending、location 永不删除,玩家跨节点重登一直 18;只能等玩家恰好落回 N 且 N 能登记,或 N 死亡。

### 场景 F:zone Redis 在交接窗口内断开

**F1 —— 交接存盘落地之前 Redis 就断了**(可稳定注入)

- **注入**:`'at home' = { docker stop redis }`。观察到 abort 之后 `docker start redis`。
- **期望**(scene z1):`handoff started` →(约 30s)→ `[ZoneTravel] handoff aborted for player <P>: handoff save did not land in time; …`;`[TravelHandoff]`:`save_watchdog_fired+1 aborted+1`。若那次存盘恰好走了快路径(盘上已是同一份),则是**立即** `handoff aborted … zone redis not connected`(`:1769-1773`)。*v2.5:快路径若发现同 key 还有更早的存盘没落地(例如 Redis 停着时该玩家有一笔存盘在退避重试),会先打 `… forcing a real save before writing the handoff mark (metric=handoff_fastpath_forced)` 改走真实存盘,现象随之变回 30s 存盘看门狗那一支。*期间可能出现 `HandlePlayerAsyncSaveFailed: DATA-DURABILITY RISK` ERROR —— Redis 停着时的预期噪声。robot:`TRAVEL_SMOKE_FAIL step=travel-out … tip=3027`。
- **通过标准**:✅ 冻结 ≤ 30s;✅ Redis 恢复后无 `player:{<P>}:handoff`、`owner_epoch` 未变;✅ 排队的存盘在 Redis 恢复后落地(`Saving complete for player: <P>`),下一轮基线的登录余额 = 本轮出发值(+11 没丢)。

**F2 —— 标记已写之后 Redis 短暂断开,在应答看门狗到期前恢复**

- **注入**:`'at home' = { K-SM }`;`'travel out' = { Start-Sleep 3; docker stop redis; Start-Sleep 12; docker start redis }`。
- **期望**:T3+30s 看门狗到期时 Redis 已连上 → `handoff aborted … EnterScene reply timed out`,标记被 `DEL`。若到期时 hiredis **还没重连上**(重连节奏拿不准),会先看到 F3 的 `cannot verify travel outcome …`,连上之后最迟 1s 由冻结扫描重做,同样以 `handoff aborted …` 收尾(*2026-12-22 起;此前要再等 30s,robot 的 60s 预算会先到、断线退出,场景滑进 F3*)。
- **通过标准**:同 B1,外加 ✅ 无 `SET handoff mark result unknown`(出现它说明 Redis 是在 `SET` 回包前断的——也合法,走的是 `ResolveTravelOutcome`,记下来)。

**F3 —— 标记已写、Redis 持续断开(含玩家退出)—— 🟡 标记撤回(D-1)修复已落码待验证 / 🟡 冻结上限(D-2)修复已落码待验证(2026-09-28,未编译;打到上限的验证在场景 H)**

- **注入**:`'at home' = { K-SM }`;`'travel out' = { Start-Sleep 3; docker exec redis redis-cli GET "player:{<P>}:handoff"; docker stop redis }`。**不要**手工杀 robot:它 60s 超时后自己会断线,正好构成"退出"。约 90s 后 `docker start redis` 并立刻查键。
- **当前代码下的预期现象**(第 2、3 步按 2026-09-20 落码的 D-1 修复改写;该修复**未编译、未实跑**,首次执行即是对它的验证):
  1. (v2.5)`requested EnterScene` 之后数秒内先有一行 `[ZoneTravel] handoff EnterScene transport failure for player <P> corr=<N> (…); outcome unknown, …`(K-SM 下的 gRPC 失败回调,只记日志)。T3+30s:`[ZoneTravel] cannot verify travel outcome for player <P> (EnterScene reply timed out): zone redis unavailable; keeping the player frozen, the freeze sweep retries`;`[TravelHandoff]`:`reply_watchdog_fired+1 verify_deferred+1`。*v2.5 改期望:此前写的是"每 30s 重复一次,没有次数上限、没有时长上限"(D-2)。现在冻结有 70s 硬上限:**客户端不断线时**,冻结起 70–71s 出现 ERROR `[ZoneTravel][MarkSentDestroy] player=<P> site=travel_freeze_cap … kick=1` + 踢线 34(场景 H1a 就是这条路径)。但 **robot 的一跳预算是 60s**(`robot/travel_smoke_scenario.go` `travelSmokeRedirectTimeout`),会先于上限断线,所以 robot 下本场景仍走第 2 步的"退出优先"。*
  2. T3+60s:robot 超时断线 → `[SavePlayer] skip: …` → `FinishExitAfterPersist: … (exit wins) handoff_mark_written=1` → `[ExitRelease] not writing release mark … reason=skip_handoff_inflight`(v2.4,M11)→ 实体销毁。撤回当场发不出去:`[ZoneTravel][WithdrawMark] deferred player=<P> mark=<E>:<ms> site=exit wins reason=redis_unavailable pending=1; scene change stays refused …`(ERROR,仅首发一条),此后每 5s 重试一次、每轮一条 WARN `retried 1 unconfirmed withdrawal(s) site=retry pending=1`;`[TravelHandoff]`:`withdraw_deferred` 持续上涨。*2026-11-11 起待撤回表不设上限:积压多少条都照样登记、照样重试,`pending=` 就是积压条数,不会再有「表满」一类的日志。*
  3. Redis 恢复后,条目在自己的下一次重试时刻重发(最多晚 5s,`site=retry`;*2026-11-11 起不再由重连回调立即强制重发,`site=reconnect` 不会出现,见 [断线重连总纲](../design/infra-reconnect-overview.md) R14*):出现 `[ZoneTravel][WithdrawMark] withdrawn player=<P> mark=<E>:<ms>`;Redis 恢复后 10s 内 `EXISTS player:{<P>}:handoff` = **0**;`GET player:{P}:owner_epoch` = E;`withdraw_expired` 增量为 0。**若仍读到 `"E:<ms>"` 且 TTL > 0 = D-1 的修复没生效**,按 §8 保留证据。Redis 停机多久,期望都一样:条目没有截止,不会被放弃(2026-10-23 起;此前这里写的「停机超过约 305s 改为看到 `gave up on 1 mark(s): deadline (mark TTL) passed` 与 `withdraw_expired+1`」已作废,那行日志也已删掉)。停机超过 300s 时 Redis 侧的标记已自然过期,`EXISTS` 照样是 0,但 `withdrawn` 仍须出现:同一段脚本还要把交接资格写成 R(玩家没重登时,`HGET player:{<P>}:handoff_fence handoff_fence` 的第 5 段是 `R`),确认之前该玩家在本节点照样被拦。`withdraw_expired` 恒为 0(2026-11-11 起只为保住汇总行的 key 位置)。
- **D-1 为什么是缺陷(背景)**:残留期内玩家重连回本节点(同落点不铸造,epoch 仍是 E)继续产生新状态,之后任意一次跨节点 / 跨 zone EnterScene 都会凭这份旧标记**免存盘过换手门** → 目标节点读到旧档(回档),且 `owner_epoch` CAS 不会响(epoch 没变过),零报错。与 09-18 复审修掉的 P1 是同一个洞,只是入口换成了"Redis 不通"。`AbortTravelHandoff` 里的同款 `DEL`(`:2171-2175`)有同样的守卫;`BeginTravelHandoff` 的空 reply 分支已经为此改走 `ResolveTravelOutcome`;退出路径与 Abort 路径由 2026-09-20 的 `WithdrawHandoffMark` 补上。
  - *现状(2026-10-23 起,11-12 补记)*:上面这条主路径已被入场登记堵住。任何入场 —— 重新载入,或接回还没销毁的原实体 —— 都先过 `kRegisterFenceLua`,它原子删掉继承下来的标记并换掉资格原件,玩家回到本节点时旧标记已经不在。待撤回表 + `IsSceneChangeBusy` 是登记之上的第二道。撤回没确认时剩下的口子在本节点之外:scene_manager 可能凭这份标记放行一次不经本节点的跨节点落点(例如重登时原场景回落到别的节点),早于本节点的退出存盘收敛;标记还没写出时,还在路上的发布命令(H→F + 写标记)也不会被 CAS 拒掉。
  - *待撤回表的上限(2026-11-11 去掉)*:表原有 4096 条上限,满表时新撤回既不登记也不发送,没有日志也没有计数。后果不是 D-1 整条重开(玩家回到本节点有入场登记兜着),而是上面两个本节点之外的口子一直留到标记 TTL 到期或下一次入场登记,第二道闸也不拦。能撤销的只有撤回这段脚本(资格写成 R 与删标记同在其中);scene_manager 的换手门只比标记、不看资格;go/db 只按归属代次拒旧写,而凭旧标记放行之前 owner_epoch 一直没变。已改为不设上限、不拒收、不淘汰(`handoff_mark_withdraw.h` 文件头),回归单测 `HandoffMarkWithdrawQueue.KeepsEveryUnconfirmedRevocationBeyondFormerCap`。
- **通过标准(只针对 D-1)**:✅ 第 3 步出现 `withdrawn`、标记已不在(停机超过 300s 时标记已自然过期,`withdrawn` 照样要出现),`withdraw_expired` 增量为 0;✅(可选,很难稳定命中,错过记 SKIP、不算 FAIL)撤回未确认期间该玩家在本节点发起换图会被拒:scene 日志 `[ZoneTravel][WithdrawMark] scene change refused for player <P>`、客户端收到"切换中"类 tip,而不是免存盘过门。Redis 停着的时候人回不来 —— 登录链路依赖 Redis,入场登记(`kRegisterFenceLua`)也要先写 Redis —— 能看到这一行的窗口只有 Redis 恢复之后、条目下一次重试之前的 ≤5s(*2026-11-12 订正:原先写成必过项,照做是做不出来的*);✅ 撤回确认后换图恢复正常。**冻结上限(D-2)部分**:✅ 冻结 ≤ 71s(robot 下由退出优先在约 60s 收尾;`[TravelHandoff]` 的 `freeze_cap_reached` / `mark_sent_destroyed` 在 robot 下应不动);如实记录冻结持续了多久、`verify_deferred` 涨到几(Redis 一直断着时应为 1)。
- **残余(设计文档 §12.3「标记残留」)**:这道闸只管本节点替在线玩家发的请求;断线重登被 scene_manager 挑到**别的节点**时不经过它,撤回确认前仍只有 TTL 兜底。源实体已销毁、盘上即最终态,不回档,但值得在记录里注明落到了哪个节点。
- **D-2 已修(2026-09-28 落码,未编译未验证)**:冻结硬上限 70s(单调时钟)+ 35s 晚发闸 +「标记已发出」统一收口,设计见设计文档「交接冻结硬上限 + 晚发闸 +『标记已发出』统一收口」一节。本节的 🔴 已去掉,§6 已同步;打到上限的现象在场景 H 验证。"当前冻结中玩家数"的观测仍然没有(缺口 G2)。

### 场景 Z:Z1 复现与修复验证(v2.4 新增;设计文档 §12.6 / §12.6.10,代码未重新编译、本场景未实跑)

Z1 = 真写盘的正常断线退出不销毁实体(僵尸)。**必须先用修复前的二进制跑 Z-pre**(没有它就无法证明修复改变了现象),再用本批二进制跑 Z-post。单 zone、单 scene 节点即可,生产口径与否不影响本场景。

**Z-pre(修复前二进制:本批之前编出的 `bin/`,或检出 `62a65d02c` 编一份)**

- **注入**:robot(`login-test` 或 travel-smoke 的登录段)登录 → 做一次会改存盘数据的操作(例如 travel-smoke 的 GM 加金币)→ K-ROBOT。**必须改数据**:不改数据会走 dirty-save 快路径(`already persisted (dirty-save fast path); finishing exit inline`),那条路径修复前也会销毁,测不到 Z1。
- **期望(复现成功)**:`HandlePlayerAsyncSaved: Saving complete for player: <P>` 之后出现 `ignoring stale UnregisterPlayer … live session <S> indicates reconnect superseded the logout intent`,`<S>` 就是退出那条会话;**没有** `Destroying player: <P>`;此后该玩家还会被周期存盘(`Saving complete` 再出现)。保留这段日志前后 20 行。
- 复现不出来(直接出现 `Destroying player`)时,先确认走的不是快路径,再如实记录,不要往下判修复。

**Z-post(本批二进制)**

- **注入**:同 Z-pre。
- **期望**(scene 日志按序):`HandleExitGameNode: Player <P> is exiting the scene node (cause=client_disconnect)` → `HandlePlayerAsyncSaved: Saving complete for player: <P>` → `Player marked for unregistration: <P> (cause=client_disconnect, resave_rounds=0)` → `Player session removed` → `Destroying player: <P>` →(Redis 异步应答,**晚于**销毁)`[ExitRelease] mark written player=<P> mark=<E>:<ms> site=exit_release`。偶尔在 `Saving complete` 与 `marked` 之间多一轮 `… re-saving before destroying, round 1/5 (metric=exit_resave)`,属正常。
- **Redis**:`GET player:{<P>}:handoff` = `"E:<ms>"`,E == `GET player:{P}:owner_epoch`,`TTL` ≤ 300。
- **汇总行**(30s 内):`[ExitRelease]` 的 `attempted` 与 `written` 各 +1;`[ExitPersist]` 行若出现,`exit_superseded=0 exit_intent_missing=0 exit_resave_capped=0`。
- **重登**:30s 内同一节点重登 → `[ExitRelease][FenceConfirm] player=<P> epoch=<E> result=inherit_deleted_exact`(*2026-12-07 起读作 `fence_confirmed`*)→ `HandlePlayerAsyncLoaded: Loading player <P>`(从 Redis 重载,不再复用旧实体)→ handoff 键为 nil;金币 = 退出前的值。
- **通过标准**:✅ Z-pre 出现 `ignoring stale UnregisterPlayer` 且无 `Destroying`;✅ Z-post 出现 `Destroying player` 与 `[ExitRelease] mark written`;✅ Z-post 全程**不出现** `ignoring stale UnregisterPlayer`(出现 = 跑的是旧二进制)与 `superseded by a newer session`;✅ 重登后数据不回档。
- **v2.9 补充观测点(2026-10-20,静态核对 HEAD `c35e1133d`)**:混版本持久字段保护落地后,退出存盘多了一个出口。persist schema 在 enforce 模式下拒存时,不再走 Z1 的"收敛才销毁",而是直接不存盘销毁(`HandlePlayerSaveSchemaRejected`)。日志依次为 ERROR `[PersistSchema] save refused: the loaded data is older than the recorded schema generation … exiting=1 …` 和 WARN `[exit_save_refused_persist_schema] local entity for player <P> destroyed without persisting (local state abandoned)`。
  - Z-post 里出现这两行,说明这名玩家本次会话的进度没有落盘。这不算 Z1 修复失败,要单独记录,并核对屏障世代的来源。*(2026-10-22 补)* 这条出口不写 A1′:没有 `[ExitRelease] mark written`,handoff 键为 nil,重登读到的是上次落盘的数据,也就是回到本次会话之前。对这名玩家,Z-post 的这两条通过标准不适用。这条出口只在 `PersistSchemaRegressionMode=enforce` 时可达;`bin/etc/base_deploy_config.yaml` 默认是 `warn`,warn 下看到的是 ERROR `[PersistSchema] save committed although the loaded data is older than the recorded schema generation …`,照写、不销毁,不影响 Z1 判据。
  - 若交接还没写标记,同一拒存会走 `AbortTravelHandoff`,原因串是 `handoff save refused by persist schema regression check`。这是交接的新中止来源,B 类场景里看到它也要记下。
- **附加(可选)**:`SCENE_EXIT_RELEASE_MARK=0` 启动 scene 重做 Z-post → 开关日志 `[ExitRelease] SCENE_EXIT_RELEASE_MARK=0 -> off`,仍有 `Destroying player`,汇总行 `skip_disabled` +1,**没有** handoff 键(Z1 修复与 A1′ 相互独立)。M1 注入:R-PAUSE 撑住退出存盘时让另一个仍在线的会话 / GM 对该玩家发背包操作 → `exit_client_msg_rejected` +1;战斗结算期间退出 → 结算走离线暂存、不销账。

### 场景 R:GO-5 重连落点(v2.4 新增;设计文档 §12.7,代码未编译、本场景未实跑)

决定:**重连窗口(= login 的 30s 断线租约,挂机月卡顺延到 300s)内回到原处;超出窗口或主动登出回家。** login 在 ShortReconnect / ReplaceLogin 时发 `ZoneId=0`,scene_manager 只跟随落在具体节点上的 location。依赖场景 Z 的 A1′:回原处时若被挑到另一个节点,要靠 A1′ 标记过换手门。

- **前置**:生产口径(§3.1 第 2 步);login 与 scene_manager **都是本批二进制**(只上一边,R2 / R5 的现象会错);R1 需要 zone 1 起 2 个 scene 节点(`cpp-node-start -CppNodes scene -SceneCount 2 -Zone 1`),R2–R5 用双 zone。
- **通用观测**:login 日志 `[travel] EnterGame player=<P> decision=<d> does not specify destination (ZoneId=0)…`(`<d>` 为 ShortReconnect / ReplaceLogin);FirstLogin 不打这一行。

| # | 情形 | 注入 | 期望 |
|---|---|---|---|
| R1 | 同 zone 多节点快速重登 | 玩家在节点 X 上改一点数据后 K-ROBOT,**Z-post 的 `Destroying player` 出现之后** 30s 内重登 | login `decision=ShortReconnect … ZoneId=0`;无 18。挑到另一节点 Y:owner_epoch = E+1,Y 上 `inherit_deleted_older`,handoff 键 nil;挑回 X:epoch = E,`inherit_deleted_exact`(*2026-12-07 起两者都读作 `fence_confirmed`*),X 从 Redis 重载(无 `EnterScene: cancelled pending unregistration`)。退出存盘还在途时重登可能先回一次 18(`[Handoff] scene handoff temporarily rejected`),重试即过,属正确拒绝 |
| R2 | 访客在 B 区断线,30s 内从 A 区入口重登 → **回 B** | travel-smoke 走到 `arrived at visit zone` 后 K-ROBOT,等 zone 2 的 `Destroying player` 出现,30s 内用 zone 1 的入口重登 | login(z1) `decision=ShortReconnect … ZoneId=0` → scene_manager(z1) `Cross-zone redirect only (ownership unchanged): player=<P> target_zone=2` → 客户端跟随 124 → login(z2) `arrived in zone=2 with redirect ticket` → scene_manager(z2) `Player <P> entered scene … (zone 2, home_zone 1, owner_epoch …)`;之后 scene(z2) 存盘 topic 仍是 `db_task_zone_1`。z2 落到另一节点时凭 A1′ 标记放行(epoch +1),同一节点时 epoch 不变 |
| R3 | 断线超过 30s → **回 A** | 同 R2,K-ROBOT 后等 >30s(确认 player_locator 已 LeaveScene;挂机月卡号要等 300s)再从 zone 1 入口登录 | login 不打 `ZoneId=0` 那行(FirstLogin);scene_manager(z1) 无 `Cross-zone redirect only`,`Player <P> entered scene … (zone 1, home_zone 1, owner_epoch E+1)`;z1 上 `inherit_deleted_older` 清掉 z2 写的 A1′ 标记 |
| R4 | 主动登出 → **回 A** | 在 zone 2 用 LeaveGame 正常登出(不是杀进程),立即从 zone 1 入口登录 | 同 R3,不需要等 30s |
| R5 | 跨 zone 传送途中断线后重登 → **回 A** | `'travel out' = { Start-Sleep 2; K-ROBOT }`(第一条腿已放行、location 为等待落点),30s 内从 zone 1 入口重登 | login `decision=ShortReconnect … ZoneId=0`;scene_manager(z1) **不**出现 `Cross-zone redirect only`(等待落点不牵引),直接 `Player <P> entered scene … (zone 1, …, owner_epoch E+2)`;金币 = 出发值。第一条腿还没放行时 location 仍在 z1 的节点上,同样落 z1 |

- **顶号**:另一台设备在 R2 的窗口内登录同一角色 → login `decision=ReplaceLogin … ZoneId=0`,落点规则同 R2(去角色当前所在 zone)。
- **通过标准**:✅ R1–R5 与上表一致;✅ 全程无 `stale_owner_write_rejected`、无双持有(§5 第 1、2 条);✅ 不出现"来回重定向"(同一次重登里 124 最多 1 跳)。
- **R2 的前提(2026-09-21 已静态核实)**:login(z1) 能看到玩家在 zone 2 留下的 DISCONNECTING 会话。会话键 `player:session:{id}` 不带 zone(`go/player_locator/internal/logic/keys.go:7`),存在全服单一的 SharedRedis(`docs/design/cross-zone-matchmaking.md` D12);`sessionmanager.CanReconnect` 只比状态与账号、不比 zone(`go/login/internal/logic/pkg/sessionmanager/session_manager.go:180-185`)。**部署前提**:各 zone 的 player_locator 必须连同一个 Redis(D12);若某环境按 zone 拆了 Redis,login(z1) 会判 FirstLogin(没有 `ZoneId=0` 那行)、带 `ZoneId=1`,玩家凭 A1′ 标记回 A —— 那是环境违反 D12,记下 login 日志里的 decision 回报,不要改代码凑现象。
- **客户端**:登录期重定向若先于 EnterGame 应答到达(此时 `PlayerId` 仍为 0),第二条腿沿用本次 EnterGame 请求的角色,不回选角(`mmorpg-client` `GameClient.ResolveRedirectPlayerId`,2026-09-21)。用 Unity 跑 R2 时,第二条腿不应弹出选角界面。

### 场景 H:冻结硬上限(v2.5 新增,D-2 的修复验证;设计文档「交接冻结硬上限 + 晚发闸 +『标记已发出』统一收口」一节,代码未编译、本场景未实跑)

**要验证的规则**:冻结按单调时钟从 `handoff started` 那一刻起算,最迟约 71s(70s 上限 + 1s 扫描)必有结论。分界线是 handoff 标记的 SET **发没发出去**:

- **没发出**(Redis 在写标记之前就不可用)→ 解冻 + 失败 tip,由 30s 存盘看门狗(F1)或 35s 晚发闸 `set_mark` 阶段先收敛;上限的 `[ZoneTravel][FreezeCap] … action=unfreeze` 一支只是兜底,**应恒不出现**,不单独设场景(单测 `TravelFreezeCapEcs.MarkNeverSentUnfreezesWithoutWithdrawal` / `BeginTravelHandoffPastDispatchWindowAbortsWithoutMark` 覆盖)。*2026-12-05 更正:解冻之前先撤销交接资格(`kRevokeFenceLua` 回 1 才解冻),Redis 一直不可用时撤销确认不了、玩家保持冻结;到 70s 上限这一支改为不存盘销毁(日志表 `[handoff_revocation_unconfirmed_at_freeze_cap]` 行),不再解冻。单测现名 `TravelFreezeCapEcs.UnconfirmedRevocationAtCapDestroysWithoutPersisting` / `PastDispatchWindowRequiresRevocationBeforeUnfreeze`。*
- **已发出**(本场景)→ 永不解冻:tip + 踢线 34 + 不存盘销毁(`[ZoneTravel][MarkSentDestroy]`)。跨 zone 的 tip 与 34 `reason.id` 都是 `kZoneTravelTargetBusy`(3027),同 zone 都是 `kEnterSceneFailed`(3023)。

**必须用 Unity 客户端**:robot travel-smoke 的一跳预算 60s < 70s,robot 会先断线走"退出优先",看不到上限分支(要 robot 自动验收需另案给 robot 加 ≥75s 的可配置预算,归 robot 属主)。Unity 客户端"已受理的交接"等结论的预算是 75s(`CityTravelRequest.AcceptedHandoffBudgetSeconds`;服务端 `travel_freeze_cap.h` 的 `kClientAcceptedHandoffBudget` 镜像它并用 `static_assert` 守着 71 < 75)。用 DevAutoPilot `-travelZone 2` 或手动从地图窗发起跨 zone 传送。客户端侧的日志 / 文案本文**未核对客户端仓**,以下按规格摘录,首跑以实际为准。

**H1a —— 标记已写、Redis 持续断开超过 70s(U1:核实时 Redis 不可用)**

- **前置**:生产口径;双 zone;Unity 客户端在 zone 1 游戏内、不在战斗 / 队伍中。
- **注入**:
  1. K-SM(`go_services.ps1 -Command stop -Services scene_manager -ForceStop`;2026-12-18 改,原写的 `go-svc-stop` 已是正常停服,见 §2 K-SM 行),然后在 SM 的 60s etcd 租约内发起跨 zone 传送,让 EnterScene 拿不到应答。
  2. scene(z1) 日志出现 `[ZoneTravel] requested EnterScene for player <P> … corr=<N>` 之后、**25s 以内**执行 `docker stop redis`(晚于 30s 应答看门狗时,核实会在 Redis 还通时做完,结局变成 B1 的"解冻 + tip")。stdout 日志有缓冲(§3.1 第 5 步),看不到就看 `bin\logs\cpp_nodes\` 的 muduo 文件。
  3. Redis 保持停止到 `[ZoneTravel][MarkSentDestroy]` 出现之后。
- **期望**(scene z1,按序;T0 = `handoff started`):
  - `[ZoneTravel] handoff started for player <P> target_zone=2 (cross-zone) …` → `requested EnterScene … corr=<N>` → `[ZoneTravel] handoff EnterScene transport failure for player <P> corr=<N> (…); outcome unknown, leaving the verdict to the reply watchdog / freeze cap`(只记日志)。
  - 约 T0+30s 一行 `[ZoneTravel] cannot verify travel outcome for player <P> (EnterScene reply timed out): zone redis unavailable; keeping the player frozen, the freeze sweep retries`,之后不再重复(Redis 断着时冻结扫描不重做;*2026-12-22 之前是 T0+30s、T0+60s 各一行*)。
  - **T0+70–71s**:ERROR `[ZoneTravel][MarkSentDestroy] player=<P> site=travel_freeze_cap target_zone=2(cross-zone) mark=<E>:<ms> enter_scene_sent=1 corr=<N> evidence=none frozen_ms=<70000~71000> exiting=0 kick=1: handoff mark already sent and ownership cannot be verified here; destroying without persisting (ownership UNKNOWN, not confirmed moved)` → `Destroying player: <P>` → WARN `[travel_freeze_cap] local entity for player <P> destroyed without persisting (local state abandoned)`(**沿用的原文,这里表示归属未知**;`DestroyDeposedPlayer` 先销毁、后打这行)。
  - 随后客户端断线,gate 的 ExitGame 到达时实体与会话都已不在,scene 可能打一行 `ProcessClientPlayerMessage: session id not found …`(预期噪声,从代码推的)。
  - `[TravelHandoff]` 增量:`started+1 started_cross_zone+1 reply_watchdog_fired+1 verify_deferred+1 freeze_cap_reached+1 mark_sent_destroyed+1 mark_sent_client_reset+1`;`granted` / `aborted` / `exit_wins` / `destroy_deferred_unsettled_save` / `freeze_unstamped` 不变;`frozen_ms_max` ≈ 70000–71000。(*2026-12-22 更正:两项原写各 +2、±1 都算对;不再重挂看门狗之后各恰好 +1。*)
  - 客户端:日志 `[gate] kicked by server reason=3027`(tip 3027 可能先到),显示"目标区繁忙"一类的原因后回到选服。
- **恢复**:`docker start redis`;`go-svc-start-exe -GoServices scene_manager -Zone 1`,再 `-Zone 2`。
- **恢复后核对**:重登成功;金币 = 出发时的值;`GET player:{P}:owner_epoch` = E(SM 全程是死的,不可能铸造);全程无 `stale_owner_write_rejected`;`handoff started` 与 `MarkSentDestroy` 两行时间戳差 ≤ 71s。`player:{<P>}:handoff` 可能仍是 `"E:<ms>"`(上限收口**不撤回标记**,它起断线释放标记的作用,下一次载入由 A2′ 清掉)—— 正常。
- **SKIP 条件**:出现 `[ZoneTravel] handoff not started … no SceneManager node reachable`(没有 `handoff started`)或 `site=travel_no_scene_manager` = SM 已先被摘掉,记 SKIP,调整 K-SM 的时机后重做(§3.2 K-SM)。出现 B1 形态(`handoff aborted … EnterScene reply timed out`)= `docker stop redis` 晚了,重做。

**H1b —— 标记已写、Redis 半开(U3:核实命令发出后没有应答)**

- **注入**:同 H1a 第 1 步;第 2 步改为在 `requested EnterScene` 之后约 25s 执行 `docker exec redis redis-cli CLIENT PAUSE 60000 ALL`(TCP 不断,hiredis `connected()` 仍为真,30s 看门狗的取证 EVAL 发出去之后一直没有应答)。
- **期望**:与 H1a 相同,区别是**没有** `cannot verify travel outcome` 行(Redis 看上去是连着的),`verify_deferred` 不涨、`reply_watchdog_fired+1`;T0+70–71s 同样是 `[ZoneTravel][MarkSentDestroy] … site=travel_freeze_cap … enter_scene_sent=1 … evidence=none … kick=1`。PAUSE 到期后那条取证脚本才被执行,在同一原子步骤里删掉本族标记、读出 epoch 与 location;应答回调发现实体已不在就直接返回,不打任何裁决行 —— 所以恢复后 `player:{<P>}:handoff` 不存在也是正常的(只影响"重登被挑到别的节点时要等断线租约"的活性)。*(GO-2 之前的二进制是先 `DEL` 后 `MGET` 两条命令,结论相同。)*
- **恢复 / 核对 / SKIP**:同 H1a(恢复时等 PAUSE 自然到期,不用 `docker start`)。

**H1c —— 标记已写、取证脚本被 Redis 整体拒绝(v2.6 新增;GO-2 判定表 B2,= 设计文档 §13.7 验证清单第 8 步的"取证被拒";代码未编译、本场景未实跑)**

要验证:GO-2 起源端取证是**一条** EVAL(现为 `handoff_sql_barrier::kJudgeOutcomeLua`)。Redis 拒绝它时(ACL 不许 EVAL;只读副本 / MISCONF / OOM 下撤资格那一处无条件的 `HSET` 被拒、脚本中止),**撤资格、删除与读取都没生效**:源端不得解冻,保持冻结、由 1s 冻结扫描重做(*2026-12-22 之前是重挂 30s 看门狗*),终局交给 70s 上限。GO-2 之前是"先 `DEL` 后 `MGET`"两条命令,`DEL` 被拒而 `MGET` 成功时会带着活标记解冻 —— 这正是换成原子脚本要堵的口子。*2026-12-08 更正:本节原写"带 `#!lua`、整体被拒";脚本早已随共享前导 `kFenceLuaHelpers` 去掉了 shebang,同样的性质改由"写在读数之前且无条件执行"保证(`player_lifecycle.h` 的 `travel_outcome` 段)。*Go 单测覆盖不到这一条(miniredis 模拟不了只读副本 / MISCONF / OOM)。

- **注入(ACL,首选)**:K-SM(同 H1a 第 1 步,让 EnterScene 拿不到应答)→ scene(z1) 出现 `requested EnterScene … corr=<N>` 之后、25s 以内执行 `docker exec redis redis-cli ACL SETUSER default -eval -evalsha`,保持到下面的终态出现,再 `ACL SETUSER default +eval +evalsha`。副作用同 B3b(期间全服 EVAL 失败)。
- **期望**(scene z1;T0 = `handoff started`):约 T0+30s 起每秒一行 ERROR `[ZoneTravel] travel outcome judge script failed or returned a malformed reply for player <P> (EnterScene reply timed out, evidence=no_reply, err=NOPERM …); keeping the player frozen, the freeze sweep retries`,每次 `verify_deferred`+1。**全程没有** `handoff aborted` / `handoff resolved in place` / `[ZoneTravel][RollbackAdopt]`(没有解冻)。ACL 生效期间 `GET player:{${P}}:handoff` 一直是 `"E:<ms>"`、`HGET player:{${P}}:handoff_fence handoff_fence` 仍是本次的 F —— 脚本被拒,撤资格与删除都没执行。*(2026-12-08 更正:原写 `GET …:handoff_fence`;标记键是 `…:handoff`,`…:handoff_fence` 是存资格原件的 hash,对它 `GET` 只会回 WRONGTYPE。)*
  - **Unity 客户端(不断线)**:T0+70–71s ERROR `[ZoneTravel][MarkSentDestroy] player=<P> site=travel_freeze_cap … enter_scene_sent=1 corr=<N> evidence=none … kick=1 …`,客户端被踢(reason 3027)。`[TravelHandoff]` 增量:`reply_watchdog_fired+1`、`verify_deferred` 约 +40(T0+30s 到 T0+70s 每秒一次)、`freeze_cap_reached+1 mark_sent_destroyed+1 mark_sent_client_reset+1`。恢复 ACL 后标记仍是 `"E:<ms>"`(上限收口不撤回,它起断线释放标记的作用)。
  - **robot(60s 预算先到)**:约 T0+60s 断线走"退出优先":`FinishExitAfterPersist: … (exit wins) handoff_mark_written=1`;撤回标记的条件删也是 EVAL、同样被拒 → `[ZoneTravel][WithdrawMark] deferred … reason=reply_error …`,ACL 恢复后出现 `[ZoneTravel][WithdrawMark] withdrawn player=<P> mark=<E>:<ms>`。`freeze_cap_reached` / `mark_sent_destroyed` 不动。
- **OOM 变体(可选,验证"写失败就什么也没生效"那一条性质;手法从 E2 借,拿不准)**:第 2 步改成按场景 E2 的顺序压内存上限(先 `CONFIG SET maxmemory-policy noeviction`,再把 `maxmemory` 设成当前 `used_memory`)。期望同上,只是 `err=` 变成 `OOM …`:脚本不带 shebang,OOM 时前面的读照常执行,撤资格那一处 `HSET` 被拒、`redis.call` 抛错中止整段,之前没有任何写。*(2026-12-08 更正:原写"Redis ≥ 7 对带 shebang、没声明 `allow-oom` 的脚本直接拒绝执行",脚本早已不带 shebang。)*必须在 `requested EnterScene` 之后才压(写标记的 `SET` 自己也会被 OOM 拒掉,那就成了"SET 被回 ERROR → `SET handoff mark failed` → 解冻",测的是另一条出口)。结束后按 E2 的顺序恢复两项配置并 `CONFIG GET` 确认。
- **通过标准**:✅ ACL / OOM 生效期间零解冻;✅ 取证失败的每一行都带 `err=`(Redis 的错误原文),不是空应答;✅ 冻结 ≤ 71s(Unity)或由退出优先在约 60s 收尾(robot);✅ 恢复后重登成功,金币 = 出发值,`owner_epoch` = E(SM 全程是死的)。
- **SKIP 条件**:同 H1a(SM 已先被摘掉);ACL 执行晚于 30s 看门狗(结局是 B1 的"解冻 + tip")= 重做。

**H2 —— 晚发闸 `enter_scene` 阶段(能造就做,造不出记 SKIP)**

- **前置**:Unity 客户端站着不动,等最近一次存盘落地后再操作,让交接走**快路径**(判据:`handoff started` 之后没有这名玩家的 `[SavePlayer] Player <P> saved to Redis …`,也没有 `forcing a real save before writing the handoff mark`,标记直接写出)。
- **注入**:发起传送前一刻执行 `docker exec redis redis-cli CLIENT PAUSE 40000 WRITE`,SET 约 40s 后才回应答(不需要 K-SM)。
- **期望**:`handoff started` → 约 40s 后 WARN `[ZoneTravel][DispatchWindow] player=<P> stage=enter_scene frozen_ms=<≈40000>: handoff mark reply arrived too late to verify ownership before the freeze cap; not sending EnterScene` → WARN `[ZoneTravel][MarkSentDestroy] player=<P> site=travel_dispatch_window … enter_scene_sent=0 corr=0 evidence=none … kick=1 …` → `Destroying player: <P>` → `[travel_dispatch_window] local entity for player <P> destroyed without persisting (local state abandoned)`;客户端被踢,原因同 H1a;**没有** `requested EnterScene`、**没有** `[ZoneTravel][WithdrawMark]`。`[TravelHandoff]`:`dispatch_window_closed+1 mark_sent_destroyed+1 mark_sent_client_reset+1`,`freeze_cap_reached` 不变。
- **判 SKIP**:看到 `handoff save did not land in time`(= 没走快路径,存盘被 PAUSE 卡住、30s 存盘看门狗解冻),或 `forcing a real save before writing the handoff mark`(快路径被补写拦下,同样会被 PAUSE 卡住)。实际走到了哪一步如实记录。

**不做**:墙钟跳变(改系统时间属于修改系统设置,AGENTS §10.2 应停手),只靠单测 `TravelFreezeCap.EarlyFireWithinToleranceRunsInsteadOfRearming` / `RemainingUntilNeverNegative` 覆盖。

**回归(每次跑 H 之前 / 之后)**:§3.3 基线 `TRAVEL_SMOKE_OK`,且基线里 v2.5 的冻结类计数全为 0、不出现 `KickPlayer` / `kicked by server`;B1 仍是"解冻 + tip,不踢线"。

**失败时保留**:scene 日志里所有 `[ZoneTravel]`、`[TravelHandoff]`、`[FreezeCap]`、`[DispatchWindow]`、`[MarkSentDestroy]` 行;客户端断线前后各 20 行。

### 场景 SE:gate 侧进场转发补发(v2.5 新增,CPP-2;设计文档「CPP-2 gate 侧进场转发补发」一节,代码未编译、本场景未实跑)

用 SE 而不用 G,避免和 §6 的缺口 G1–G10 混淆。gate 相关日志见 §2.4「C++ gate」表。

**SE —— 路由指向一个连不上的 scene,20s 后放弃并踢回选服**

- **前置**:zone 1 只起一个 scene 节点 `z1_scene`;测试号已在游戏内(Unity 客户端,或 robot 常驻在线驱动)。
- **注入**:
  1. K-SCENE 硬杀 `z1_scene`(`Stop-Process -Id <pid> -Force`)。本地 `NodeTTLSeconds: 60`,节点在这 60s 内不会被摘除,location 仍指向它;下面的重登与 20s 放弃都要落在这 60s 之内。*2026-12-22 起要接着用 HOLD-PORT(§3.2)占住它的端口才是这样,否则几秒后登记就被撤,看到的是再入屏障,不是本场景。*
  2. 30s 内让客户端断线重登(ShortReconnect,scene_manager 按 location 把玩家派回原节点)。
- **期望**(gate z1,按序):
  - `[SceneEntry] forward deferred session_id=<S> … failure=not_connected …`(采样,但每线程第一条必打);
  - 约 20s 后 ERROR `[SceneEntry] giving up session_id=<S> … attempts=<12~16> first_failure=not_connected last_failure=not_connected elapsed_ms=<20000~20300>,push kEnterSceneFailed and disconnect;close session`;
  - 随后 `Client disconnected, session_id=<S>`(约 1s 内 gate 强关连接)。
  - 客户端:收到 tip 3023 + 踢线 34(reason 3023),提示"进入场景失败"一类原因并回到选服,而**不是**等满 60s 后的通用"等待进入场景超时"(文案以客户端实际为准)。
- **未命中判据**:login 直接推 3023(scene_manager 回了 18 之类的拒绝),gate 没有任何 `[SceneEntry]` 行 —— 记为"未命中",如实记录,**不算失败**。顺带这就是缺口 G7 的答案:命中 SE = scene_manager 在租约窗口内把请求解析回了死节点(G7 的第二种),未命中 = 走了 18。
- **恢复后**:按启动器重新拉起 scene(`cpp-node-start -CppNodes scene -Zone 1`),gate 出现新实例的 `Node link ready: … uuid=<u'> node_id=<n'> …`(基线检查点:新链路握手就绪)。新进程复用了死节点的地址时,死节点租约到期前 gate 指向旧实例的链路会周期打 `Node handshake failed: …`、scene 打 `Reject node handshake addressed to another instance`,间隔拉长到 8s,属预期;本地按区间扫端口时通常换了端口,看不到这两行。再登录能否立刻进场取决于 location:死节点的租约(60s)到期之前,location 仍指向死节点,重登会重复 SE 的现象或回 18;到期 + 再入屏障 20s 之后按场景 E 被接管进新节点(**从代码推的,首跑记录**)。若新进程是在死节点租约到期**之后**才起、复用了同一个 node_id,会撞上 GO-3(本轮不落,见 §6),记下 `node_id`,不算本场景失败。

**SE2 —— 新节点刚起来时的握手竞态(尽力而为)**

- **注入**:zone 1 第二个 scene 节点刚注册时(`cpp-node-start -CppNodes scene -SceneCount 2 -Zone 1` 之后立即)让一批 robot 登录。
- **期望**:若出现 `[SceneEntry] forward recovered … last_failure=not_connected …`,同一 `session_id` 必须真的进场(robot 收到 NotifyEnterScene),且新节点日志里**没有** `RpcSession not found for gate`(= 进场通知在握手前被发出、被 scene 丢掉;链路 Ready 之前通信层拒发业务,防的正是这个竞态)。
- 没命中不算失败,如实记录。

**失败时保留**:gate 日志里所有 `[SceneEntry]` 行,以及同一 `session_id` 前后 50 行;同一时段 scene 日志里的 `RpcSession not found` 行。

---

### 场景 V:疏散 / 排空改派的确认与收口(v2.7 新增,CPP-3;设计文档「CPP-3 疏散 / 排空改派的待确认表」一节,代码未编译、本场景未实跑)

排空(scene_manager 调 `DestroyScene`)或整节点疏散时,scene 在玩家退出存盘收敛后替他发一条 EnterScene,让他带着原来的 gate 会话落到别的频道 / 节点。CPP-3 之前这条请求发完即忘:被拒、没发出去、落回本节点后载入被放弃时,玩家挂在一个没有实体的会话上。本场景验证"登记 → 确认 → 收口":改派没生效的玩家会被 tip 3023 + 踢线 34 送回选服,生效的不受打扰。日志原文见 §2.4「疏散 / 排空改派的待确认表」表,计数见 §2.3 的 `[RelocateConfirm]` 行。

**共用前置**:
- 单 zone(zone 1),起 2 个 scene 节点、至少 2 个世界频道;测试号(robot 常驻在线,或 Unity 客户端)在其中一个频道里。
- 按 §3.1 把 `AllowUnsafeCrossNodeHandoff` 临时改成 `false`(生产口径),测完还原,不提交。本地默认栈里 scene_manager 的旁路是开着的,而 C++ 侧的 `SCENE_DEV_UNSAFE_CROSS_NODE_HANDOFF` 默认关,两端不同步(缺口 RC-12),按生产口径测才与线上一致。(旁路开着时 V2 / V3 的读数其实不变:换手门先看标记、后看旁路,改派自己写了标记就照样凭标记铸造。)
- **V0**:记下四个实际取值 —— `go/scene_manager/etc/scene_manager_service.yaml` 的 `Timeout`(应为 11500,2026-11-12 起;原 8000)与 `KafkaWriteTimeoutSeconds`(应为 5);`bin/etc/base_deploy_config.yaml` 的 `GrpcClient.CallDeadlineMs.SceneManagerNodeService`(应为 13500;原 10000);`AllowUnsafeCrossNodeHandoff`。settle 窗口 = max(deadline + 5s, 下限 19s),当前配置下 18.5s 取下限 19s,下面的时间都按它写。
- 排空的触发方式:`grpcurl -plaintext -d '{"scene_id":<该频道的 scene_id>,"zone_id":1}' 127.0.0.1:<scene_manager gRPC 端口> scene_manager.SceneManager/DestroyScene`(端口不确定先 `grpcurl -plaintext 127.0.0.1:<端口> list`)。
  - **`zone_id` 不能省**(填该频道所在的 zone,本场景是 1)。scene_manager 按 `zone_id` 查节点是否存活再通知它;省掉 = 按 zone 0 查,查不到,节点根本收不到 `DestroyScene`,而 scene_manager 不报错、还把这个场景的登记删了 —— 在 rebalance 把映射补回来之前(见下面"每一步占用一个频道"),带上 `zone_id` 重发也不会通知节点;换一个频道做,或重启本地栈。
  - **生效判据**:源 scene 日志先出现 `[SceneDrain] draining scene entity <e>: relocating <n> player(s) to the main world`,随后出现 `[gRPC] DestroyScene: scene_id=<id> still has residents; relocating <m> player(s) to the main world, entity kept until drained`(两行都是 WARN,同一次调用里打出,但不相邻:中间夹着该场景各玩家的 `HandleExitGameNode: Player … is exiting the scene node` 行,存盘走快路径时还会夹着 `[RelocateConfirm] tracking`;`<m>` 只数有 gate 会话的玩家,可能小于 `<n>`)。两条都没有 = 节点没被通知,先查 `zone_id`,不要往下判 V1–V4。若只有 `[gRPC] DestroyScene: destroyed scene_id=<id>` 或 `… not found, idempotent OK`,说明节点收到了,但该场景里没有玩家 / 场景不在这个节点,多半是选错了频道。
  - **每一步占用一个频道(会自愈,不是永久)**:手工 `DestroyScene` 只删 `scene:{ctl:<z>}:<id>:node` 等键,频道仍在 `world_channels:{ctl:1}:<conf>` 集合里,节点上的场景实体也留着(没有第二次调用去销毁它)。映射缺失期间这个频道不参与选线;scene_manager 领导者的下一次 rebalance(周期 `RebalanceCheckIntervalSeconds`,本地 300s;scene 节点上下线;scene_manager 重启并当选后的全量同步)会把它重新指到哈希目标节点并补发 CreateScene。届时出现的 `[World] Missing node for scene <id>, skipping RPC`(ERROR)与 `[Rebalance] zone=1 conf=<c> scene=<id> migrated  -> <node> (node_gone) …` 是预期日志;哈希目标不是原节点时,原节点会留一个同 scene_id 的空实体,照录即可。每步之前用 `docker exec redis redis-cli GET "scene:{ctl:<z>}:<scene_id>:node"` 确认要排空的频道有映射、且同图至少还有另一个频道有映射;不想等就重启本地栈。(从代码推的,未实跑,首跑核对。)

**V1 —— 基线:改派生效,不打扰玩家**

- **注入**:对测试号所在频道执行一次 `DestroyScene`。
- **期望**(源 scene,按序):
  - `[SceneDrain] draining …`;
  - `[RelocateConfirm] tracking player=<P> seq=<n> session=<s> gate=<g> owner_epoch=<E> source_scene=<id> mark=<E>:<ms> earlier_reply_possible=0`;
  - `[RelocateConfirm] sent player=<P> seq=<n> corr=<c> mark_write=written settle_ms=15000 reply_wait_ms=30000`;
  - `[RelocateConfirm] reply player=<P> … error_code=0 … evidence=reply_succeeded` → `[RelocateConfirm] verify … evidence=reply_succeeded expectation=at_source`;
  - 落到另一个节点:`[RelocateConfirm] resolved player=<P> … outcome=granted … verdict=moved_elsewhere …`;落在本节点的另一个频道:`[RelocateConfirm] landing player=<P> … reentered=0`(核实先读到;进场路由随后到达时还会再打一行 `reentered=1`)→ 1–2s 内(取决于异步载入)`resolved … outcome=landed_here … verdict=unread`。
  - **另一种次序(同样算通过)**:落在本节点、且进场路由先于应答到达时,没有上面 `reply … evidence=reply_succeeded` 与 `verify` 两行,而是先 `landing … reentered=1`,应答到达时若实体还没建出来打一行 `[RelocateConfirm] reply ignored … phase=landing error_code=0`(实体已建出时连这一行也没有),然后 `resolved … outcome=landed_here evidence=none …`。
- 客户端 / robot:**不断线**,不出现踢线 34;30s 内 `[RelocateConfirm]` 汇总行的 `granted` 或 `landed_here` 加 1,`kick_verified` / `kick_unverified` 不动。
- **通过标准**:玩家留在线上并出现在新频道;汇总行没有任何 `kick_*` 增量;scene_manager 没有 `[Handoff] … temporarily rejected` 日志。

**V2 —— 改派被拒:核实后踢回选服,重登能过换手门**

- **注入**:先 `docker pause kafka`,再做一次 V1 的排空。约 5s 后 scene_manager 推路由失败、回 7 并回滚。测完 `docker unpause kafka`。
- **期望**(源 scene):
  - `[RelocateConfirm] reply player=<P> … error_code=7 epoch_after_rollback=<0 或 E+2> evidence=reply_rejected` → `verify … evidence=reply_rejected expectation=at_source`;
  - 紧跟其后 `SceneManager.EnterScene error: player=<P> corr=<c> code=7 msg=…`(ERROR,**预期日志**,不是本场景的失败;每次调用完成回调先分发应答、后打这一行（2026-10-17 契约勘误）);
  - 1s 内 `[RelocateConfirm] kick player=<P> seq=<n> outcome=kick_verified push=sent credential=keep_existing credential_epoch=<X> session=<s> evidence=reply_rejected verdict=unchanged reply_code=7 age_ms=…`(WARN);
  - 随后一条预期的 `ProcessClientPlayerMessage: session id not found`(踢线后 gate 回发 ExitGame)。
- Redis 读数(踢线之后):
  - 改派目标在**另一个节点**(凭标记铸造,回滚再前进一格):`GET player:{P}:owner_epoch` = `E+2`;`GET player:{<P>}:handoff` = `"E+2:<派发时的 ms>"`(scene_manager 转写的,不是补写时刻);location 指回源节点源场景并带 `rollback_receipt`。
  - 改派目标在**同一节点的另一个频道**(不铸造,按原字节回滚):`owner_epoch` = `E`;`handoff` = `"E:<ms>"`。
  - 两种情况凭证判定都是 `keep_existing`(已有同代标记,不重复写),**没有** `site=relocate_refresh` 的写标记日志。
- 客户端 / robot:收到 tip 3023 + 踢线 34(robot 日志里是一条 `kicked by server`,`robot/logic/handler/handlers.go`;Unity 客户端按 3023 显示原因),回选服。`docker unpause kafka` 后重登成功,**不出现 18**,scene_manager 没有 `[Handoff] … temporarily rejected` 日志。
- **未命中判据**:应答是 `code=7` 但 scene 结清为 `resolved … outcome=moved_elsewhere`(不踢)—— 这是 Kafka"报错但其实已投递":目标节点已消费标记(它的日志里有 `[ExitRelease][FenceConfirm] … result=inherit_deleted_older`;*2026-12-07 起读作 `fence_confirmed`,标记由它的入场登记删掉*),scene_manager 的回滚回 `marker_gone`,玩家其实已被放行。结局自洽,记"未命中",不算失败(与场景 B3c 同源)。
- **通过标准**:被拒的玩家在收到应答后 1–2s 内被踢回选服;重登不被 18 挡;`kick_verified` +1、`push_sent` +1、`credential_keep_existing` +1。

**V2b —— dev 旁路下跳过凭证补写(可选;基于 V3,不是 V2)**

- **前置**:scene 进程**启动前**设环境变量 `SCENE_DEV_UNSAFE_CROSS_NODE_HANDOFF=1`(进程内只读一次;第一次用到开关时打一行 `[ExitRelease] SCENE_DEV_UNSAFE_CROSS_NODE_HANDOFF=1 -> on`)。scene_manager 的 yaml 不用动。
- **注入**:照 V3 做;scene 日志出现 `[RelocateConfirm] waiting for settle player=<P>` 之后、到点之前(约 19s 的窗口)执行 `docker exec redis redis-cli DEL "player:{${P}}:handoff_fence"`(写法同 §2.1;文中的 `{P}` 是占位符,真实的键没有花括号,照抄带花括号的键删不到东西,结果会变成 `keep_existing`)。
- **期望**:settle 到点后 `kick … outcome=kick_verified … credential=skip_dev_bypass`;**没有** `site=relocate_refresh` 的写标记日志;`GET player:{<P>}:handoff` 为空。
- 为什么不能照 V2 做(事先 DEL 再被拒):票据被消费时会重新条件写 `"E:ms"`,scene_manager 的回滚还会把它转写成 `"E+2:ms"`;核实读到同代标记,而"已有同代标记"的判定排在"dev 旁路"之前,结果必是 `keep_existing`。
- 窗口里来不及删、或 scene_manager 杀得太晚(改派已被处理)时记 SKIP,不要改断言。

**V3 —— 传输失败(结果未知):等到 settle 才核实**

- **注入**:执行 V1 的排空之后**立刻** K-SM 硬杀 scene_manager(§3.2),让改派的 EnterScene 以传输失败收场。能造出来就做,造不出来记 SKIP。
- **期望**(源 scene):
  - `[RelocateConfirm] transport failure player=<P> seq=<n> corr=<c> (<reason>); outcome unknown, verifying after settle`(WARN);
  - `[RelocateConfirm] waiting for settle player=<P> seq=<n> evidence=transport_failed verdict=unread settle_in_ms=<≤15000>`;
  - 发送后约 15s:`verify … evidence=transport_failed` → `kick … outcome=kick_verified push=sent credential=keep_existing …`(scene_manager 没来得及处理时 location 没变、标记还是改派写的那一份)。
- **另一种命中**:scene 已把 scene_manager 从注册表摘空,改派根本没发出去 —— `[EmergencyRelocate] no SceneManager node reachable; player <P> was not re-homed, will verify and kick` → `verify … evidence=not_sent` → 立即 `kick … outcome=kick_verified`。两种都算命中,记下是哪一种。按本步的做法它基本造不出来:排空要靠活着的 scene_manager 触发,改派在毫秒级就发出去了,而注册表要等 etcd 租约到期(本地 `LeaseTTL: 60`)才摘。它只在整节点疏散、或 K-SM 60s 之后直连节点 gRPC(`scene_node.SceneNodeGrpc/DestroyScene`)触发排空时出现。
- **不再期望** 30s 的 `evidence=no_reply`:每次调用都有 10s deadline,完成通知正常一定在 deadline 内到;`no_reply` 只兜"完成通知永远不来"。
- **通过标准**:玩家在约 15s(或立即)被踢回选服;scene_manager 拉起后重登成功。

**V4 —— 停机 drain 等待确认表**

- **注入**(基于 V3,**Kafka 保持可用**;刚做过 V2 的话先 `docker unpause kafka`):做一次 V1 的排空后立刻 K-SM;源 scene 日志出现 `[RelocateConfirm] waiting for settle player=<P>` 之后,对源 scene 节点发 SIGTERM(在它自己的控制台里按真 Ctrl+C;`taskkill` 不带 `/F` 走的是关闭事件,Windows 对它有约 5s 的强制结束上限,而本步要观察最长 15s 的 drain,未验证,不建议用)。
- **期望**:存盘与 Kafka 都收敛、表里还有条目时,先打一次 `[RelocateConfirm] backlog site=shutdown_drain total=<n> mark_writing=… awaiting_reply=… verifying=… landing=…`(WARN)+ 每条一行 `[RelocateConfirm] backlog entry player=<P> …`(INFO)。清单是在 drain **第一次只剩待确认表**的那一刻打的,不是看门狗到期时才打,所以下面两种结局之前都会先看到它。之后二选一,都如实记录:
  - settle 到点 → `verify` → `kick`,`Shutdown drain progress: … relocate_confirms=0` → `Shutdown persistence barrier complete`。**按本步的注入正常落在这一种**:先看到 `waiting for settle` 再发 SIGTERM,settle(发送后 15s)必然早于停机看门狗的截止(SIGTERM 后至少 15s:看门狗在 Kafka 消费端 stop 与停机钩子返回之后才起算),1s 扫描在停机 drain 期间仍在跑;
  - 条目没等到 → `Lifecycle HOLD: shutdown budget expired with unresolved work; teardown is not a closure receipt. timeout_s=15`(ERROR;预算到期且 gRPC 已排空、Kafka 消费回调已 join 才打,见 `Node::MaybeFinalizeShutdownInLoop`,所以距 SIGTERM 15s 只是下限;2026-11-06 按 `node.cpp` 现行日志文本与收尾条件更正),条目被放弃、**不踢**。停机**当刻**才登记、证据是传输失败或还有请求结局未定的条目,至少要活到 settle(15s),而 drain 看门狗也是 15s,才落在这一种(§6 的 RC-5);要造出它得把 SIGTERM 提前到 `sent` 行出现的同一秒内,造不出不算未通过。
- **不要在 Kafka 暂停时做本步**(即不要照 V2 的注入):退出存盘的 DBTask 经 scene 的 Kafka 生产端发送,broker 暂停期间留在本地队列(默认最长 5 分钟),`Shutdown drain progress` 里的 `kafka_messages` 一直非 0,谓词永不成立 —— 既没有 `Shutdown persistence barrier complete`,也没有 backlog 清单,只有 `Lifecycle HOLD: shutdown budget expired with unresolved work`。那测的是 Kafka,不是待确认表。同理,看门狗到期的那一刻若还有别的未收敛项(例如 Redis 故障下未落地的存盘,`redis_player_saves` 非 0),清单一次都不会打;被放弃的条目只能靠此前逐条的 `tracking` / `sent` 行反推(有 `tracking` 而没有 `resolved` / `kick` 的 `seq`)—— 30s 汇总行没有"放弃"这一项计数,进程退出前也不补打最后一行。
- 身份冲突疏散走两道看门狗:冲突 drain 到期时打一条 `Conflict drain budget exceeded; shutting down with work still in flight`,随后 Node 走 Shutdown,被放下的条目在停机谓词下再等一道 15s(settle 落在这个窗口里的会被读到并踢线,也可能出现 `backlog site=shutdown_drain`)。所以 scene_manager 不可达时,失去身份的节点最长约 30s 才退出。本文没有身份冲突的注入手法,这一条只供判读。
- **通过标准**:节点在看门狗时限内退出;没有崩溃、没有 assert;drain 只剩待确认表时,被放弃的条目都能在 backlog 清单里查到。

**V5 —— 回归**

- robot `login-test` 23/23;双 zone `travel_smoke` 仍输出 `TRAVEL_SMOKE_OK`,期间 `[RelocateConfirm]` 汇总行不出现任何 `kick_*` 增量;场景 Z、R 的期望不变。
- 合服窗口(若环境里开着合服围栏):排空的玩家会被 21(`ErrHomeZoneMerging`)拒、随后核实并踢线,重登仍被拒到围栏撤掉。行为正确,记录即可。

**失败时保留**:scene 与 scene_manager 日志中 `[SceneDrain]` / `[EmergencyRelocate]` / `[RelocateConfirm]` / `[ExitRelease]` 相关行及前后 20 行;同一时段的 `SceneManager.EnterScene error` 行;robot 输出;V2 / V3 的 `redis-cli` 读数(`owner_epoch` / `location` / `handoff` 三个键)。不要连续重试,不要改断言;没跑完的步骤如实写"未验证"。

---

## 5. 全局不变量(每个场景都要核)

1. **无双主**:所有 scene 进程日志里**没有** `HandlePlayerSaveRejected: owner_epoch CAS rejected save`,**没有** `[OwnerEpoch]` 行;两个 zone 的 db `db_stale_owner_write_rejected_total` 增量为 0,无 `STALE-OWNER-WRITE rejected`。唯一例外见场景 E 末尾的僵尸情形。*(v2.6,GO-2 的已登记残余,本文的注入不应触发:**不凭标记**的铸造 —— 首次落点、第二条腿、死节点接管 —— 遇到 Kafka"报错但其实已投递"时没有令牌可互斥,幽灵目标节点可能在回滚之前建出实体并存一次盘,回滚之后它的存盘被 CAS 拒、实体自毁,此时这两项非 0 属预期;B3 系列注入的是凭标记的第一条腿 / 同 zone 交接,走不到这一支。见 §6 GR-6;同类的还有 GR-9 —— 不凭标记的铸造被回滚时 epoch 同样前进一格,手里缓存着旧值的被保留实体 / 活僵尸随后会被 CAS 拒。)*
2. **任一时刻只有一个持有者**:按时间排 `HandlePlayerAsyncLoaded: Loading player <P>` 与 `Destroying player: <P>` / 进程死亡时刻,新持有者的载入必须晚于旧持有者的销毁(或死亡 + 屏障)。
3. **不落错库**:访客区 scene 的 `[SavePlayer] … (topic=…)` 永远是 `db_task_zone_<home_zone>`;`scene_manager_home_zone_lookup_total{outcome="error"}` 与 `{outcome="unconfigured"}` 增量为 0。
4. **不回档、不串档**:金币永远 ∈ 本轮已知的合法值集合,**绝不为 0**(0 = 目标区读不到档、把人当新号建了空实体,它一存盘就覆盖原档——travel-smoke 专门为抓这个设计了出发值,`travel_smoke_scenario.go:97-105`)。
5. **没有永久冻结**:静置后,存活进程的 `[TravelHandoff]` 满足 `started == granted + resolved_in_place + aborted + exit_wins + mark_sent_destroyed + sql_owner_rejected`(v3.0 起加上 `sql_owner_rejected` 这一独立终态;出处:`player_lifecycle.h` `travel_handoff_stats` 注释末尾,按注释原文 grep,不记行号;差值 = 仍在途的 + 交接期间被存盘 CAS 拒而销毁的,后者计入 `stale_owner_write_rejected`,按第 1 条应为 0);无 `orphan PlayerFrozenComp`。v2.5 起**冻结有界**:每一行 `[ZoneTravel] handoff started` 在 71s 内都跟着一个终态(`handoff granted` / `same-zone handoff granted` / `handoff resolved in place` / `handoff aborted` / 退出优先 / `[ZoneTravel][MarkSentDestroy]`),唯一允许的例外是 `destroy_deferred_unsettled_save` 非 0(有未落地存盘而推迟销毁,出现即保留证据)。*v2.4 写的"F3(D-2)是已知例外"已删:D-2 的修复已落码(未编译)。GO-2 的 C++ 部分已全部进 main(a812187e8 / e43074ae4,审查修正 b307403dd / 1d831acb5;未编译):它给 `[TravelHandoff]` 追加的 3 个 key 都是既有终态的子计数(`rolled_back_adopted` ⊂ `aborted` / `resolved_in_place`,`returned_after_grant` ⊂ `granted`,`rollback_receipt_anomaly` ⊂ `mark_sent_destroyed`),没有新增终态,本式不变(HEAD 头文件注释里的等式也没变)。被回滚采纳的终态行是 `handoff aborted` / `handoff resolved in place`(前一行 `[ZoneTravel][RollbackAdopt]`),B6 的终态行是 `[ZoneTravel][MarkSentDestroy] … site=travel_receipt_anomaly`,都已在上面的终态列表里。*
6. **拒绝不改状态**:凡 scene_manager 回 1 / 8 / 18 / 19 / 20 / 21 的请求,`owner_epoch` 与 location 前后一致(21 = 合服围栏,2026-10-08 合并带入,本文各场景不应出现;已知缺口:不带 GateId 的请求不过这道围栏,见 `enterscenelogic.go` 第 3b 步注释,当前生产调用方都带 GateId);回 7 的请求先看本请求写没写过落点 —— **写过落点的**,要么已回滚(`rolling back location/epoch` 之后 `rollback_total{outcome="rolled_back"|"already_rolled_back"}` +1),要么有 `[RouteRollback] outcome=marker_gone|superseded|redis_error|plan_error` 可查(`marker_gone` / `plan_error` 是 GO-2 新增);**没写过落点的**(v2.6 补;"要么已回滚、要么有 `[RouteRollback]` 可查"的二分法是 GO-2 之前的版本沿用下来的,一直漏了这一种),既不回滚、也没有任何 `[RouteRollback]` 行,`rollback_total` 不动,应答的 `owner_epoch_after_rollback` 为 0,判据就是 **owner_epoch 与 location 前后一致**(与回 1 / 8 / 18 那一类相同;唯一的例外是同落点重连遇到 owner_epoch 键缺失时按 location 记录值做的 `SETNX` 补种,那不是落点)。没写过落点的 7 有三条路径,按日志原文区分(`enterscenelogic.go`):① 带 GateId 的请求进来时 Kafka 写入端未配置 —— scene_manager 不打日志,只在应答 msg 里写 `Kafka route writer is unavailable`;② `EnterScene` 第 4 步同落点重连推路由失败 —— `Failed to route reconnecting player <P> to gate: …`(Kafka 暂停期间让玩家同落点重登就会撞到);③ `handleCrossZoneRedirect` 只送连接的重定向(`Cross-zone detected … place=false`)推送失败 —— `Failed to push redirect to gate (placed=false), rolling back location/epoch: …`,这一行虽然照写着 "rolling back",回滚调用在 `if placement.place` 里、**实际不执行**,以 `placed=false` 为准。B3 系列注入的都是写过落点的第一条腿 / 同 zone 交接,走不到这三条。下面"只升不降"各句说的都是写过落点的那些。GO-2 起**回 7 时 owner_epoch 只升不降**:已回滚的 7 号请求,铸造过的(bump)`owner_epoch` 比请求前多 2(铸造 +1、回滚再 +1),location 退回请求前的节点(记录里的 epoch 同步写成新值,凭标记铸造时另带回滚回执 `rollback_receipt`、handoff 标记被转写成新 epoch;请求前没有 location 则删掉);没铸造过的(keep)按原字节退回、epoch 不变(`owner_epoch.go` `planRouteRollback`);没回滚成的(`marker_gone` / `superseded` / `plan_error`,以及 `redis_error` 且没执行)`owner_epoch` 停在本次铸出的值、location 留在本次落点。**铸造过的请求回 7 之后,owner_epoch 一定大于请求前的值(+1 或 +2),任何情况下都不会变小**;铸造过却读到等于请求前的值 = scene_manager 是 GO-2 之前的二进制(回滚把 epoch `SET` 回了旧值)。源端的对应关系:回滚执行了且凭标记 → `[ZoneTravel][RollbackAdopt] … adopting and unfreezing`;`redis_error` 且没执行、跨 zone → 必须有对应的 `[ZoneTravel][ClientReset]`(或写明为何不踢的 `not resetting client`)。
7. **不是 dev 旁路**:scene_manager 日志无 `[Handoff] Dev bypass`;无 14 号错误码。
8. **(v2.4)退出不留僵尸**:每一条 `HandleExitGameNode: Player <P> is exiting …`(原因不是交接 / 改派的)最终都跟着 `Destroying player: <P>`;全程无 `ignoring stale UnregisterPlayer`、无 `superseded by a newer session`、无 `exit_resave_capped`;`[ExitRelease]` 行的 `failed` / `fence_confirm_refused` / `inherit_epoch_mismatch` 增量为 0(场景 Z / R 的故障注入步骤除外;v2.6:场景 B3c 的"回滚先执行、迟到的路由后到"也除外 —— 那里目标节点的 `inherit_epoch_mismatch` + `fence_confirm_refused` 正是 GO-2 令牌互斥在起作用(*2026-12-07 更正:现在是目标节点的入场登记回 -1、到 15s 截止拒绝,这两个计数都不动;`inherit_epoch_mismatch` 已改名 `fence_confirm_stale`*);B3b / H1c 的 ACL 窗口内若恰有 A1′ / A2′ 的 EVAL 被拒,会计入 `failed` / `fence_confirm_reply_error`,同样除外)。
9. **(v2.5)新计数的恒 0 项**:全栈都是本批二进制时,`[TravelHandoff]` 的 `reply_uncorrelated`、`freeze_unstamped`、`destroy_deferred_unsettled_save`、`watchdog_early_fire` 增量为 0;`freeze_cap_reached` / `dispatch_window_closed` / `mark_sent_destroyed` / `mark_sent_client_reset` 只在场景 H 里非 0(`mark_sent_destroyed` / `mark_sent_client_reset` 另可能因 K-SM 时序不巧的 `site=travel_no_scene_manager` 各 +1,见 FC-3);`reply_unmatched` 在本文的单玩家场景里应为 0;(GO-2)`rollback_receipt_anomaly` 增量**恒为 0**(任何场景);`returned_after_grant` 在本文的单玩家场景里增量为 0;`rolled_back_adopted` 只在 Kafka 推送失败且回滚实际执行时非 0(场景 B3a,以及 B3b 的"ACL 翻晚"形态),且每 +1 都对应一行 scene_manager 的 `[RouteRollback] outcome=rolled_back mode=bump … receipt="…"`(或 `redis_error` 但其实已执行)。scene_manager 的 `enter_scene_rollback_total{outcome="redis_error"}` 只在 B3b 里非 0,`{outcome="plan_error"}` 恒 0;`{outcome="marker_gone"}` 只在 B3d 里非 0(以及 B3a / B3b / B3c 写明的"未命中"形态),且每 +1 都满足 GO-2 专属验收点第 7 条的三样核对;`{outcome="rolled_back"}` 只在 B3a(以及以它为基础的 B3c、B3b 的"ACL 翻晚"形态)里非 0。gate 无 `[SceneEntry] giving up`(场景 SE 除外);scene_manager 的 `node_detach_deferred_total` 各 outcome 增量为 0(场景 E2 除外)。

---

## 6. 已知缺口与「当前预期失败」汇总

**待修缺陷(不计入通过,但必须记录现象)**

| # | 缺陷 | 位置 | 对应场景 |
|---|---|---|---|
| D-1(**修复已落码 2026-09-20,未编译未验证**;F3 首次执行即是验证) | 退出路径撤回 handoff 标记的 `DEL` 被 `redis->connected()` 守着,Redis 断开时静默跳过,标记对当前 epoch 有效地残活 ≤300s → 后续跨节点落点可免存盘过门(回档,零报错)。`AbortTravelHandoff` 的 `DEL` 同款 | `player_lifecycle.cpp:868-875`、`:2171-2175` | C2 × F → **F3** |
| D-2(**修复已落码 2026-09-28,未编译未验证**;场景 **H** 即验证)| 冻结没有服务端上限:Redis 不可用时 `ResolveTravelOutcome` 无限重挂 30s 看门狗,玩家只能靠断线("退出优先")脱身。修法:70s 单调时钟硬上限(`EnforceTravelFreezeCaps`,1s 扫描)+ 35s 晚发闸 +「SET 已发出」统一收口为 tip + 踢线 34 + 不存盘销毁(`ConcludeHandoffAfterMarkSent`)+ 两道看门狗按单调时钟复核 + 快路径补查未落地存盘;设计文档「交接冻结硬上限 + 晚发闸 +『标记已发出』统一收口」一节 | `ResolveTravelOutcome` / `JudgeTravelOutcomeReply` 的三处重挂(Redis 未连接 / 取证脚本失败或应答形状不对 / 命令发不出去)与取证 EVAL 发出后不挂定时器(GO-2 之前是 `DEL`+`MGET` 两条命令,同样不挂),现由 `player_lifecycle.cpp` `EnforceTravelFreezeCaps` 封顶 | **H**(F3 在 robot 下由退出优先先收尾,不打到上限)|
| GO-3(**v3.0 已落码,v3.1 按复核订正;未编译未验证**;场景 **RS** 即验证;设计文档 §13.10 第 2 条)| *修法:判据从"节点号是否在册"换成"交接资格里盖章的持有进程实例是否还在册"(资格原件 `E\|实例号\|…` 的 E 等于 location 的 E、实例号不是该节点号的现任实例、本副本镜像与 etcd 复核都没有它),满一个屏障才接管并铸 E+1;etcd 读不到回 17。原资格 E 小于当前 owner_epoch 的被顶替情形不在其内(设计文档 §13.10 残余 5,收口设计见 `location-release-binding.md` §17;v3.2 起 §17 已落码、未编译,由无资格持有者撤销收口,见场景 UQ)。下面是修复前的描述,保留作对照:* 死节点的 node_id 被新进程复用后,属主接管永不触发:C++ 节点启动时取全局最小空号(`node_allocator.cpp` `AcquireNode`),死节点租约一到期它的号就能被新进程拿走;scene_manager 的注册表镜像只按 (zone, node_id) 记,同号新进程一注册,`playerLocationOwnerDead` 就恒为假 → 请求回 18(解析到别的节点时),或被派给同号的新进程(解析回原节点时,不铸造)。性质是活性问题(回可重试的 18,不引入数据风险;玩家断线约 31s 不重登时,player_locator 的断线租约到期会 `LeaveScene` 删掉遗留 location,真正卡住的是间隔 <30s 持续重试的客户端,见设计文档 §12.3 GO-3 行)。推迟原因:根治方案的设计残余 R1 —— 滞留在 Kafka / gate 里的路由事件可能在同号新进程注册之后才投递,让一个健康的活进程在没发 handoff SET 的情况下被判"已替换"而丢掉归属,违反交接不变量;根治要改 C++ 与路由协议 | `enterscenelogic.go` `playerLocationOwnerDead`、`load_reporter.go` 注册表镜像;修复在 `owner_replaced.go` `playerLocationOwnerReplaced` | 场景 A / E / E2 / SE 的"补节点":备用节点仍在死节点租约到期**之前**起(这些场景测的是节点号消失那条路);拿回原号的情形归场景 **RS** |

**覆盖缺口(v2.9,2026-10-22 补记)**:没有任何场景专门制造交接快路径的强制存盘分支,即 `[ZoneTravel] handoff of player <P> matches its last persisted snapshot but still has an unsettled save; forcing a real save before writing the handoff mark`(计数 `handoff_fastpath_forced`)。H2 遇到它判 SKIP,F1 只附注它可能出现;C++ 单测宿主里 `HasUnsettledPlayerSave` 恒为 false,也覆盖不到。帮会资产通道 C6 的正确性依赖这一支(`docs/design/guild-phase2/04-asset-channel.md` C6 行)。可以补的场景形态是:让一名有存盘在 Redis 退避重试中的玩家发起交接,期望 `handoff_fastpath_forced` +1,且 handoff 标记写在这次强制存盘落地之后。

**已接受的残余(v2.5,冻结上限带来的;不计入通过,遇到如实记录)**

| # | 残余 | 现象 / 对应场景 |
|---|---|---|
| FC-1 | ~~**墙钟回拨会推迟上限**。所有判定按单调时钟,但唤醒靠 muduo 定时器,而 muduo 按墙钟(Windows 上 `system_clock`)到期:墙钟回拨 X 秒,1s 上限扫描与两道看门狗最多被推迟约 X 秒。~~ **2026-10-16 已消除(未编译,待验证)**:muduo `TimerQueue` 改按单调时钟到期,墙钟前跳 / 回拨都不再推迟或提前定时器(见 `docs/design/muduo-timer-cancellation-hazards.md`「定时器时钟」);看门狗的单调复核保留为纵深防御 | 冻结超过 71s 且没有 `destroy_deferred_unsettled_save` 时,先查 scene 的 loop 是否长时间阻塞;只有链进来的 muduo 没带单调时钟改动(如 Linux 未重跑 `setup_dependencies.sh`)时才需要再查主机时间是否被回拨;本文不做改系统时间的注入 |
| FC-2 | **同 zone 上限踢线可能多踢一次已改绑的会话**。到上限时 epoch 状态未知(可能已放行且会话已被 RoutePlayerEvent 改绑到新节点,也可能没放行 / 路由丢了 / 铸造后又回滚);不踢就会留哑连接,所以同 zone 也踢。gate 不核对 34 来自哪个节点,若其实已放行,这次 34 会断掉一条合法会话。跨 zone 同理:踢线可能先于一次迟到但成功的 124 到达。数据都安全,代价是多重登一次;精确修法("gate 只认会话当前绑定节点发来的 34")是设计文档 §12.5.6 残余 1 的另案。*v3.0 起已落码(未编译未验证,设计文档 §13.10 第 3 条):gate 收到 34 时,本次 RPC 所在连接(已核验对端身份、仍是当前就绪链路)的 scene 实例号与会话当前绑定的 scene 实例号都已知且不同,就丢掉这次 34(WARN,§2.4「C++ gate —— v3.0 新增」);任一方未知仍照踢。所以同 zone"已放行且会话已改绑"的那一支不再多踢;跨 zone(旧会话从没被改绑、34 先于迟到的 124)那一支仍在。"改绑后目标随即拒绝入场、源端的 34 被丢"那一支 2026-11-05 定为接受:目标拒绝时推的 3023 会让当前客户端拆连接回选服,3023 没送到时有客户端 60s 进场超时兜底,见设计文档 §13.10 第 3 条残余* | 同 zone 的 `[MarkSentDestroy] … target_zone=<本 zone>(same-zone) … kick=1` 之后,玩家其实已在另一节点上 —— v3.0 起应看到 gate 丢弃这次 34 的 WARN、玩家不被踢;仍被踢则记录(属上面仍在的两支之一时不算失败) |
| FC-3 | **SET 之后 SM 消失时会踢线**。`StartTravelHandoff` 的 SM 预检把"请求时 SM 就不在"挡在冻结之前(同步回失败 tip);剩下"SM 恰好在 SET 往返那几毫秒里消失"的窄窗口,v2.4 是解冻 + tip,v2.5 改为 `[MarkSentDestroy] … site=travel_no_scene_manager` + 踢线回选服(按骨架,SET 已发出就不许解冻)| K-SM 时序不巧时出现;B1 / H 里遇到按 SKIP 处理 |

**已接受的残余与已登记的偏离(v2.6,GO-2 根治带来的;设计文档 §13.7;不计入通过,遇到如实记录)**

| # | 残余 / 偏离 | 现象 / 对应场景 |
|---|---|---|
| GR-1 | **回执异常(判定表 B6)收口后,Redis 里没有可当断线释放标记(A1′)用的 handoff 标记**。取证脚本已在同一原子步骤里删掉本族标记(原标记 `E:t` 与转写出来的 `E+2:t`),而 `ConcludeHandoffAfterMarkSent` 既不撤回也不补写 | 被踢的玩家重登时若被挑到别的节点,一直回 18(`ErrHandoffPending`),直到 location 被 LeaveScene 清掉或被挑回本节点。只伤活性;B6 按设计恒为 0(`rollback_receipt_anomaly`)|
| GR-2 | **`ResolveTravelOutcome` 在 `requestedAtMs == 0` 时只打 ERROR 就返回**,不按判定表 A1 调 `AbortTravelHandoff`。按构造不可达(调用方都在 SET 发出之后才进来)| 出现 `[ZoneTravel] ResolveTravelOutcome called … before the handoff mark was sent (requested_at_ms=0) …` 时,玩家要等 30s 存盘看门狗撤销交接资格、Redis 确认之后才解冻;撤销一直确认不了的,到 70s 冻结上限的"标记未发出"一支不解冻,等存盘落定之后不存盘销毁并踢线 34(2026-12-05 起)。安全方向,代价是晚解冻,或被踢线后重登 |
| GR-3 | **采纳之后会话可能变哑**,两个来源:① gate 没有 epoch 栅栏,迟到投递的 RoutePlayerEvent 会把会话改绑到(已拒建实体的)目标节点;② scene_manager 在落点之前异步发 ReleasePlayer、失败按 1s / 3s 退避重试,可能在源端采纳并解冻之后才到,此时按 `released_by_transfer` 让实体退出,而 location 仍指向本节点 | 玩家"能看不能动",要重登;数据无损。B3c 结局 1、B3a "判读"第 4 条。根治要 gate 认 epoch / `ReleasePlayerRequest` 携带预期 owner_epoch(proto 变更),另案 |
| GR-4 | **`marker_gone` 之后 location 可能停在从未载入的目标上**(回滚晚于源端取证 / 退出优先 / 疏散撤回)| 同 zone:重登被挑到别的节点时回 18,直到断线租约到期、LeaveScene 清掉 location,或被挑回那个目标;跨 zone:location 是等待落点,重登直接落地。§2.3 告警判读;跨 zone 退出优先那一支即场景 B3d |
| GR-5 | **新旧二进制混跑时 GO-2 的保证不成立**:GO-2 之前的 scene_manager 副本回滚时把 epoch `SET` 回旧值、不查令牌(scene-manager 是 2 副本滚动升级,混跑窗口必然出现);目标 scene 没有 A2′ 或路由不带 owner_epoch 时令牌互斥不成立;GO-2 之前的源 scene 遇到新 scene_manager 的回滚会销毁实体而不是解冻(活性回归)| 跑 B3 之前全栈换齐;线上升级顺序先全部 scene、后 scene_manager,建议那一次把 scene-manager 临时缩到 1 副本或改用 Recreate(设计文档 §13.7 兼容与升级顺序)|
| GR-6 | **不凭标记的铸造没有令牌可互斥**(首次落点 / 第二条腿 / 死节点接管遇到 Kafka"报错但其实已投递")| 幽灵目标节点可能在回滚之前建实体并存一次盘、DBTask 先落库;回滚之后它的存盘被 CAS 拒、实体自毁(此时 `stale_owner_write_rejected` 非 0 属预期),幽灵上的进度丢失。本文没有对应注入 |
| GR-7 | **比 GO-2 之前差的三处(都只伤活性或计数)**:疏散 / 排空在回滚**之前**撤回了原标记、路由又失败(三重巧合)→ 回滚回 `marker_gone`,改派回 18;目标节点先消费了令牌、随后又放弃载入 → 源端被销毁而不是解冻;location 被删型(请求前没有 location)回滚的重放识别理论上可能因 LeaveScene 误报,场景人数多还一次 | 遇到照录 scene_manager 的 `[RouteRollback]` 行与两侧 scene 日志 |
| GR-8 | **回滚告警对"序列第一次出现"有盲区**:`enter_scene_rollback_total` 没有预建 0 值序列,进程启动后的第一次 `redis_error` / `plan_error` 可能不触发 `SceneManagerEnterSceneRollbackRedisError`(v2.6 核对时发现,未修,待确认)| §2.3 告警判读末条;本地验收拿快照做差,不受影响 |
| GR-9 | **不凭标记的铸造被回滚时 epoch 同样前进一格,新增一处损失面**:手里还缓存着旧值的两类实体("退出重存超限而被保留"的实体、活僵尸)在 GO-2 之前遇到这种回滚仍然合法;现在下一次存盘被 CAS 拒,或再入时因"跳 ≥2"被丢弃重载,丢掉尚未收敛的那段差额。安全方向,没有复制(设计文档 §13.7 设计残余)| `stale_owner_write_rejected` / `[ExitPersist] exit_deposed_on_reentry` 的"恒 0"要读成"没有发生过路由失败回滚时恒 0";非 0 时先对照 scene_manager 的 `[RouteRollback]` 行。B3 系列注入的是凭标记的铸造,不应触发 |
| GR-10 | **`HandleTravelMarkWriteRejected` 是 public(代码层面的偏离,没有运行期现象)**:定稿规格里没有这个函数;为了让单测直接验证代际判断(`cross_zone_test` 里对它的三处直接调用)放在 public 区,头文件写明业务代码不要调 | 只由 `BeginTravelHandoff` 的 SET 回调调用;它的两行日志见 §2.4 GO-2 表 `SET handoff mark failed` 一行 |
| GR-11 | **落码时没跑 gofmt;Go 单测依赖的 miniredis 三个行为没有实跑确认**(Lua 表里的 `false` 在应答里转成 nil、`SET … EX "300"` 的秒数以字符串参数传入、负数整数应答);取证脚本的 `#!lua` 首行 miniredis 不认,单测副本去掉了它 | B3"共同前置"里的单测顺序(先 `gofmt -l`,再 `go test`);`#!lua` 那一条性质只能靠场景 H1c 实跑。用例失败时先分清是代码缺陷还是测试替身与真 Redis 不一致 |

设计文档 §13.7「与定稿规格的偏离与残余」登记的六条,在本文的位置:第 1 条(`requestedAtMs == 0` 时只打 ERROR)= GR-2;第 2 条(`HandleTravelMarkWriteRejected` public)= GR-10;第 3 条(B6 收口后没有可当 A1′ 用的标记)= GR-1;第 4 条(`plan_error` 并入 `redis_error` 的告警)= §2.3 告警判读与 B3"GO-2 专属验收点"第 4 条;第 5 条(代码注释写 §12.8、正文在 §13.7)= §1 事实 1;第 6 条(gofmt / miniredis)= GR-11。

**观测 / 注入缺口(想写进通过标准,但代码里没有对应观测点)**

| # | 缺口 |
|---|---|
| G1 | *v3.1 已补(未编译未验证):scene 的 `[TravelHandoff]` / `[OwnerEpoch]` 计数经 `/metrics` 导出(§2.3「C++ 节点的 Prometheus 出口」),进程被硬杀时只丢最后一个抓取周期;`stress_summarize.ps1` 仍不解析这两行日志,压测复盘要看就直接抓 scene 的 `/metrics`。`[ExitPersist]` / `[ExitRelease]` / `[RelocateConfirm]` / `[ReleaseFence]` / gate `[SceneEntry]` 仍只有日志。以下为原描述:* C++ 的交接 / 归属计数没进 Prometheus,只有 `[TravelHandoff]`(有变化才打)与 `[OwnerEpoch]`(非 0 才打)两行 30s 日志;`stress_summarize.ps1` 也不解析(`player_lifecycle.cpp:176-178` 自述"目前还没有解析方",设计文档 §10.3)。进程被硬杀时最后 <30s 的计数直接丢失,场景 A / E 里看不到被杀节点的最终计数 |
| G2 | 没有"当前冻结中玩家数 / 单个玩家已冻结多久"的观测;`frozen_ms_*` 只在走到终态时累计,一直冻着的玩家只体现为 `verify_deferred`(2026-12-22 前叫 `verify_rearmed`)上涨。*v2.5:单个玩家的冻结已被 70s 上限封顶(例外只有 `destroy_deferred_unsettled_save`),到上限会留下 `freeze_cap_reached` 与 `[ZoneTravel][MarkSentDestroy] … frozen_ms=…`;"当前冻结中"的实时观测仍然没有*。*v3.1 已补(未编译未验证):`scene_travel_handoff_frozen_players`(此刻冻结中人数)与 `scene_travel_handoff_oldest_frozen_ms`(冻结最久者已冻结多久),§2.3* |
| G3 | ~~撤回标记的 `DEL` 是空回调,无日志无计数~~ **已随 D-1 的修复补上**(`[ZoneTravel][WithdrawMark]` 日志 + `withdraw_deferred` / `withdraw_expired`);v3.1 起这两项随 `scene_travel_handoff_events_total{event=…}` 进 Prometheus(同 G1),本条关闭 |
| G4 | 没有故障注入钩子:"存盘落地 → 写标记"同栈连续执行;"铸造 Lua 之后、应答之前"只有毫秒;`handoff_pending_withdrawn`(预检与铸造之间标记被撤回)、`epoch_conflict`(19)同样无法手工触发。场景 A 只能测等价类,B2 靠碰运气,19 / withdrawn 只有单测覆盖(`owner_epoch_test.go`,**均未运行**)|
| G5 | `player:{P}:location` 是 proto 二进制,scene_manager 没有查询位置的 debug 端点(`/debug` 下只有 `rebalance-plan`,`world_rebalance_debug.go:43`)。location 的 zone / node / epoch / `pending_scene_conf_id` 只能靠日志反推。*v2.6:GO-2 的 `rollback_receipt` 是 ASCII,`redis-cli --no-raw GET` 的输出里能直接看到(B3a 验收点 4),其余字段仍只能靠日志* |
| G6 | ~~scene_manager 只对**拒绝**计数,「凭标记放行」没有指标,只能数日志 `Cross-zone handoff released` 或 db 的 `owner_epoch_guard_total{outcome="advance"}`~~ **v3.0 已补(未编译未验证)**:`scene_manager_enter_scene_handoff_admitted_total{zone_id}`(§2.3),本条关闭 |
| G7 | 节点已死但 etcd 租约未到期的窗口(≤60s,2026-12-22 前 ≤180s;2026-12-22 起同机还有别的 C++ 节点活着时只有 3～9 秒):设计文档 §11.5 写的是"请求照旧被 18 暂拒",但从代码看,若解析出的场景仍映射在死节点上,会命中 `samePlacement`(`enterscenelogic.go` `EnterScene`:换手门之前的 `samePlacement` 判定与第 4 步"同落点重连")→ 回 0 并把路由发给已死进程,客户端只是超时,**没有任何拒绝指标**。两种都可能,拿不准,首跑记录。*v2.5:gate 侧有了 CPP-2 的补发与放弃,第二种的现象变成 gate `[SceneEntry] forward deferred … failure=not_connected` → 约 20s 后 `[SceneEntry] giving up`、客户端收 3023 + 34 回选服,不再是静默超时;场景 SE 命中与否就是 G7 的答案。scene_manager 侧仍没有拒绝指标* *2026-12-18:同一台机器上重新拉起的同类节点会提前撤销死节点的登记,这个窗口缩到几秒([cross-zone-scene-travel.md](../design/cross-zone-scene-travel.md) §11.9);没有人重新拉起时(Agones 部署换了新 IP、或本机没重启那个节点)仍要等满一个租约* |
| G8 | travel-smoke 是一次跑到底的冒烟,没有"停在交接窗口 / 在窗口内退出"的开关;场景 B / C / F 的时序全靠外部撑窗口 + 杀进程 |
| G9 | scene 选 scene_manager 不按 zone 过滤(`node_utils.cpp:15-35`),双 zone 下第一条腿落在哪个 SM 上不确定,日志与指标要两边找;K-SM 因此只能"全杀" |
| G10 | 客户端侧(Unity `DevAutoPilot -travelZone / -travelScene / -quitOnTravelEnd`,设计文档 §11.1)本文**未核对**(服务端任务不读客户端仓)。*v2.5:Unity 的"已受理交接"预算是 75s(服务端 `travel_freeze_cap.h` `kClientAcceptedHandoffBudget` 镜像它),长于 robot 的 60s,场景 H 因此只能用 Unity 做;robot 要覆盖上限分支需另案加 ≥75s 的可配置预算* |

**CPP-3(疏散 / 排空改派的待确认表)的已知缺口**(设计残余,都只伤活性:不丢数据、不出双主;不计入通过,出现时如实记录):

| # | 缺口 | 现象 | 对应场景 |
|---|---|---|---|
| RC-1 | scene_manager 比 settle 窗口(19s)还慢:回滚 EVAL 在 go-redis 重试下变慢,或请求在客户端通道里排队到 deadline 前一刻才被收到 | 误踢一次,location 停在目标上;重登即恢复 | V2 / V3 |
| RC-2 | 放行到别处、但路由丢了 | 不踢(本项只管"没放行"的会话);玩家挂着,靠 gate 侧 CPP-2 或自己重登 | — |
| RC-3 | 放行后又被一次新落点放回源场景、进场路由还在路上,恰好在 settle 那一刻核实 | 核实只看 zone / node / scene,分不出"没变",误踢一次 | — |
| RC-4 | 被拒码是 7 / 19 / 3 或未知码(可能已写过落点),随后本节点又连续 10s 读不到 Redis | `resolved … outcome=gave_up_unverified`(ERROR),**不踢**,会话可能继续挂着直到玩家自己重登。典型:Kafka 故障叠加 scene 到 Redis 的分区 | V2 × F |
| RC-5 | 停机**当刻**才登记、证据是传输失败或还有请求结局未定的条目 | settle 下限 19s 长于 drain 看门狗 15s(2026-11-12 以前两者都是 15s),等不到第一次读,被看门狗放弃、不踢。身份冲突疏散串联了两道看门狗,**第一轮**改派的条目多数能等到;被同会话进场留下票据、到停机阶段才改派的玩家,条目是在第二道窗口开头才登记的,同样等不到。停机时若看门狗到期那一刻还有别的未收敛项(Kafka 队列 / 未落地存盘),逐条积压清单不会打,只能靠逐条的 `tracking` / `sent` 行反推 | V4 |
| RC-6 | 带票据的退出实体在退出收敛前被按"废黜"销毁(整节点疏散中,同会话进场留下的票据随后撞上"废黜实体后重载"也算)| 不改派、不踢,只有 `ticket_dropped_deposed` 与一条 WARN | — |
| RC-7 | `PlayerEnterGameNode` 没有 owner_epoch 栅栏 | 陈旧路由带着别的会话到达,会把条目误结成 `superseded`,玩家不被踢 | — |
| RC-8 | `landed_here` 不保证进了场景 | 目标场景在路由到达前被销毁时,玩家只收到 3023、不被踢、不在任何场景里,而条目记成 `landed_here`(进场链的既有缺口)| V1 |
| RC-9 | 普通换图传输失败后一个 settle 窗口内被排空 | "更早请求可能被放行"漏报(在途组件已被摘掉):改派被瞬时拒绝就立即踢,那条换图随后才被放行,location 停在目标上而没有实体;重登即恢复 | — |
| RC-10 | 踢线只推一次:整节点疏散时 gate 多半已摘掉本节点;单场景排空时 scene 与 gate 的连接恰好在重连;票据没有 gate 实例号时改派必被 5 拒 | 踢线推不出去,`kick … push=gate_gone` / `gate_replaced`(ERROR),条目已结清、不再重推,客户端仍卡着 | V2 / V4 |
| RC-11 | 合服窗口里被排空的玩家 | 被 21(`ErrHomeZoneMerging`)拒后踢线,重登仍被拒到围栏撤掉。行为正确,体验差 | V5 |
| RC-12 | dev 旁路的"跳过凭证补写"在默认本地栈里不生效(scene_manager 旁路开着、C++ 侧开关默认关)| 仅开发环境:核实读完到补写落地之间若发生一次不铸造的跨节点落点,目标节点上的活持有者会拿到一份有效标记。生产口径(旁路关)不受影响 | V2b |
| RC-13 | 落回本节点后,实体建出又在下一个 1s 节拍之前被销毁 | 被当成"载入被放弃"去核实,读到仍指向本节点就踢。销毁原因是客户端断线时无害(踢的是死会话);dev 旁路下 scene_manager 先发 ReleasePlayer、后写落点时,可能踢到一条正在合法换图的活会话。只影响 dev 旁路 | — |
| RC-14 | 上一次改派的条目已按 `landed_here` 结清(实体建出后 1s 之内)之后又被排空,而它自己的请求其实还在 scene_manager 排队(漏报窗口 = 结清之后直到那条请求的 settle,最长约 15s)| 与 RC-9 同性质:新的改派被瞬时拒绝就立即踢,那条旧请求随后才被放行。条目尚未结清时已由代码兜住(登记时带上"更早请求可能被放行")| — |
| RC-15 | 核实脚本的三个键已带 `{<id>}` 哈希标签,同槽(2026-10-31,[玩家态 Redis 集群化](../design/redis-player-store-cluster.md) §5.2)| 已解决 | — |
| RC-16 | 整节点疏散中,三类落在将死节点上的玩家手里没有票据:进场被废黜销毁后重载的;票据已派发、scene_manager 又把他放回本节点、条目按 `landed_here` 结清的;疏散开始后才被路由到本节点的新进场 | 节点最后退出时既不改派也不踢,客户端挂着直到自己重登(CPP-3 之前就有,不是本项引入;疏散只发一轮票)。同会话进场取消退出的那一类已由"疏散中保留票据"兜住(保留的票据在他下一次退出收敛时被消费 —— 通常是节点最后的退出收尾,疏散期间别的原因发起的退出同样会消费它)| — |

---

## 7. 结果记录

记录到 `docs/ops/cross-zone-test-results-<date>.md`:

```markdown
# Cross-Zone Handoff Failure Test Results — YYYY-MM-DD

Operator: <name>      Build: <commit-sha>      Env: local dual-zone / k8s
AllowUnsafeCrossNodeHandoff: false(已核对日志无 "[Handoff] Dev bypass")
Runbook 版本: v2.8(首跑 = 校准轮;与实际不符处已回改 runbook:是 / 否,改了哪些)
全栈同一批二进制(GO-2 之后):是 / 否(scene 的 [TravelHandoff] 行末尾有 rolled_back_adopted=;scene_manager 两个 zone 都已换新)

| 场景 | 结果 | 备注(实际现象、耗时、与 runbook 不符处) |
|---|---|---|
| 基线 travel-smoke | OK / FAIL | 第二条腿 epoch 实际 = E+?;(v2.5)`corr` 是否前后一致、`[TravelHandoff]` 新计数是否全 0、每个 gate 的 `Node link ready` 行数 vs scene 节点数、login-test 通过数与 `giving up` 条数;(v2.6)GO-2 三个计数是否全 0、两个 zone 的 scene_manager 有无 `[RouteRollback]` 行(应无)|
| A 存盘后写标记前崩溃(等价类) | PASS / FAIL | 租约窗口内是 18 还是路由到死节点(G7);锁定总时长 |
| B1 应答丢失-未放行 | PASS / FAIL / K-SM 无效 | 冻结时长 |
| B2 应答丢失-已放行 | PASS / FAIL / SKIP(注入不出来) | 走的是踢线还是退出优先 |
| B3 前置:单测 | gofmt / go vet / go test / cross_zone_test 各 PASS / FAIL | `gofmt -l` 有无输出(有 = 先格式化,记 diff 规模);`TestHandoffFenceScriptCopiesMatchCpp` 是 PASS 还是 SKIP(SKIP = 没找到 C++ 头文件,跨语言守卫没生效);`TravelOwnership.*` 7 个 |
| B3a 回滚执行了 → 凭回执采纳解冻(跨 zone)| PASS / FAIL / 未命中(回滚晚于取证,scene_manager 记 `marker_gone`)| 七条验收点逐条;7 号应答到了还是丢了(`evidence=failed` / `no_reply`);采纳行的 `receipt=` 与 scene_manager 行是否一致;owner_epoch 请求前后的值(应差 2);`frozen_ms_max` |
| B3a 同 zone 变体 | PASS / FAIL / 未验证(没有能发起同 zone 跨节点换图的客户端)| 同上;tip 是否 3023;采纳后玩家能否移动;有无迟到的 `released_by_transfer` |
| B3b 回滚没执行 → 已放行销毁 + 踢线 | PASS / FAIL / 未命中(ACL 翻晚 = 记到 B3a;ACL 恢复太晚 = 滑成退出优先)/ SKIP | 证据是 failed 还是 no_reply;有无 `judge script failed … err=NOPERM`;robot 两种 FAIL 文案中的哪一种;`redis_error` 序列增量;重登后 epoch |
| B3c unpause 后的迟到投递 | 命中结局 1 / 2 / 3 / 4 / 未命中;"不可接受"项:无 / 有 | 命中的是哪一种;目标节点的 `inherit_*` 结果;客户端要不要重登;两侧有无同 epoch 的存盘 |
| B3d 迟到的回滚 → `marker_gone` | PASS / FAIL / 未命中(退出早于铸造 = 回 18;退出晚于回滚 = B3a 的现象)| K-ROBOT 相对 `Cross-zone detected` 的时刻;`marker_gone` 序列增量;owner_epoch 是否停在 E+1;handoff 键与 location 回执(应都没有);重登后 epoch 与金币 |
| GO-2 专属验收点 1–7 | 逐条:成立 / 不成立 / 未验证 | `rollback_receipt_anomaly`、`returned_after_grant` 的增量(应为 0);告警规则文件里的表达式是否含 `plan_error`;第 6 条(疏散)做没做 —— 做了的话记 zone 1 的 scene 节点数、改派落到哪个节点、之后的 owner_epoch(落到另一个节点才期望 E+3,落回源节点是 E+2)|
| C1 退出优先-标记未写 | PASS / FAIL | 走的是哪一种日志形态 |
| C2 退出优先-标记已写 | PASS / FAIL | DEL 前后键状态 |
| D1 目标 zone 不存在(地图只读预检拒绝)| PASS / FAIL | scene_manager 是 `[Travel] Cross-zone travel rejected…` + `travel_map_unavailable`(应是),还是出现了 `Cross-zone detected` / `no gate nodes available`(不应出现,出现照录);"没有可用 gate"那一支做没做 |
| D2 放行后目标不可达 | PASS / FAIL | 多久后能回家 |
| D3 目标地图不可用 | 第一条腿预检:按 D1 的结果填;第二条腿回落:PASS / FAIL / SKIP(无现成注入手段)| |
| E 单节点硬崩接管 | PASS / FAIL | takeover_total 增量 vs 玩家数;锁定总时长;备用节点的 node_id 是否与死节点不同(GO-3)|
| E2 判死时 death_at 写不进(GO-6)| E2a PASS / FAIL;E2b PASS / FAIL / 熔断未命中 | `node_detach_deferred_total` 各 outcome 增量;推迟期间 takeover_total 增量(应 0);E2b 是 expired 还是"Failed to remove from load set; retrying next tick";maxmemory / policy 已恢复原值 |
| RS 同号重启接管(v3.0,GO-3;v3.0 时叫 G3)| PASS / FAIL / SKIP(重启没拿回原号)| 屏障内 17 的次数;屏障起点(旧键 DELETE 时刻)与时长实测;`owner_replaced_takeover_total` 增量 vs 玩家数;`owner_replaced_recheck_total` 各 result 增量;新资格的 E 与实例号 |
| UQ 无资格持有者撤销(v3.2,§17)| UQ-a PASS / FAIL;UQ-b PASS / FAIL / SKIP(重登派回 N)| 第一次 pending / 撞门到撤销的实测时长 vs 宽限;`revoked_unqualified` 增量(应恰为 1);撤销前后 owner_epoch、location、人数;撤销后有无同一玩家的 `no_qualification`;反面检查有无误撤 |
| F1 存盘前 Redis 断 | PASS / FAIL | |
| F2 窗口内 Redis 闪断 | PASS / FAIL / 滑进 F3 | hiredis 重连耗时 |
| F3 Redis 持续断 + 退出 | 标记撤回(D-1):PASS / FAIL;冻结上限:PASS / FAIL(冻结 ≤71s)| 冻结时长、verify_deferred、withdraw_deferred / withdraw_expired、恢复后标记是否还在及剩余 TTL;robot 下应是退出优先先收尾(`freeze_cap_reached` 不动)|
| Z 修复前复现(Z-pre) | 复现 / 未复现 | 是否确认没走快路径;`ignoring stale UnregisterPlayer` 那行的会话号 |
| Z 修复后验证(Z-post) | PASS / FAIL | `Destroying` 与 `[ExitRelease] mark written` 的先后;handoff 键原文与 TTL;重登的 `inherit_*` 结果 |
| R1 同 zone 多节点快速重登 | PASS / FAIL | 落到哪个节点;epoch;是否先回过一次 18 |
| R2 访客窗口内从 A 重登 → 回 B | PASS / FAIL / 拿不准(decision 不是 ShortReconnect) | login 的 decision;是否出现 `Cross-zone redirect only` |
| R3 断线 >30s → 回 A | PASS / FAIL | 实际等了多久 |
| R4 主动登出 → 回 A | PASS / FAIL | |
| R5 传送途中断线 → 回 A | PASS / FAIL | 断线时第一条腿是否已放行 |
| H1a 上限销毁(Redis 断 >70s)| PASS / FAIL / SKIP(SM 已先被摘掉,或 docker stop 晚了)| `handoff started` → `[MarkSentDestroy] site=travel_freeze_cap` 的实际间隔;客户端 `kicked by server reason=`;`[TravelHandoff]` 增量;重登后金币与 owner_epoch |
| H1b 上限销毁(Redis 半开)| PASS / FAIL / SKIP | 同 H1a;PAUSE 到期后 handoff 键是否已被迟到执行的取证脚本删掉 |
| H1c 取证脚本被 Redis 拒绝(GO-2 判定表 B2)| PASS / FAIL / SKIP(SM 已先被摘掉,或 ACL 晚于 30s 看门狗)| 用的是 ACL 还是 OOM;`judge script failed` 的行数与 `err=` 原文;期间有无解冻(应无);ACL 生效期间 handoff 键是否一直在;Unity 下 `site=travel_freeze_cap` 的时刻 / robot 下是否由退出优先收尾;ACL(或 maxmemory)已恢复 |
| H2 晚发闸 enter_scene 阶段 | PASS / FAIL / SKIP(没走快路径)| `frozen_ms`;是否出现 `requested EnterScene`(应无);`dispatch_window_closed` / `mark_sent_destroyed` 增量 |
| SE gate 转发补发放弃 | PASS / FAIL / 未命中(login 直接推 3023)| `attempts` / `elapsed_ms` / `last_failure`;客户端回选服的时刻(约 20s 还是 60s);顺带记 G7 走的是哪一种 |
| SE2 握手竞态补发 | 命中 / 未命中 | `forward recovered` 的 `last_failure`;新节点有无 `RpcSession not found for gate` |
| V1 改派生效(基线) | PASS / FAIL | 结局是 `granted` 还是 `landed_here`;玩家是否断线(不应断) |
| V2 改派被拒后踢线 | PASS / FAIL / 未命中(`marker_gone`,实际已放行) | 收到应答到踢线的间隔;`credential=` 取值;踢线后三个键的读数;重登有无 18 |
| V2b dev 旁路跳过补写(可选) | PASS / FAIL / SKIP | `credential=skip_dev_bypass`;`handoff` 是否为空 |
| V3 传输失败后等 settle | PASS / FAIL / SKIP;命中的是 `transport_failed` 还是 `not_sent` | 发送到踢线的间隔(约 19s 或立即) |
| V4 停机 drain | backlog 后归零退出 / backlog 后看门狗到期 | `relocate_confirms` 的变化;backlog 清单条数;`kafka_messages` / `redis_player_saves` 是否收敛(不收敛时没有清单,记 SKIP 并说明) |
| V5 回归 | PASS / FAIL | login-test 与 travel_smoke 结果;汇总行有无 `kick_*` 增量 |
| 全局不变量 1–9 | 全部成立 / 第 N 条不成立 | |
```

F3 的冻结上限一栏:v2.5 起 D-2 的修复已落码(未编译),按"冻结 ≤71s"判 PASS / FAIL;robot 的 60s 预算会先断线、由退出优先收尾,所以 F3 打不到上限本身,**真正打到上限的验证在场景 H**(Unity 客户端)。H 没做或 SKIP 时,不能只凭 F3 宣称 D-2 已验证。标记撤回一栏填 PASS 之前先确认真的测到了点上:日志里必须出现过 `[ZoneTravel][WithdrawMark] deferred`(没出现多半是 Redis 停得太晚,或 K-SM 没撑开窗口,撤回在 Redis 还通的时候就成功了——那只是重复了 C2)。

B3 各栏(v2.6):v2.5 那条"SKIP(HEAD 含 GO-2,原步骤前提不成立)"的口径已作废,B3 现在是 B3a / B3b / B3c / B3d 四个可执行的子场景。"未命中"既不是 PASS 也不是 FAIL:它表示注入的时序落到了另一个子场景里(结局本身自洽),把现象记到实际命中的那一栏,原子场景按各自写明的次数重做。B3a 填 PASS 之前确认七条验收点都核过,尤其是"epoch 多 2"与"转写标记已删"这两条靠 Redis 直查的 —— 只看到 `[RollbackAdopt]` 一行不够。GO-2 的整体验收还要求 B3a 的同 zone 变体(设计文档 §13.7 验证清单第 9 步),那一栏是"未验证"时不能宣称 GO-2 已验证。

---

## 8. 失败时的 fallback

1. **不要 ship**,先定位 root cause。尤其是全局不变量 1 / 3 / 4 任一条不成立 = 数据一致性问题,优先级最高。
2. **先怀疑本文,再怀疑代码**:这条链从未实跑,本文的时序与期望是推出来的。现象与本文不符时,对着 §2.4 的行号回到源码确认"代码本来就是这么写的"还是"代码写错了"。是前者就改本文。
3. 抓现场(压测期间不上传任何日志,`AGENTS.md` §6.2):robot 全量输出;`run\logs\` 与 `bin\logs\cpp_nodes\` 整个目录;§2.1 的 redis 查询输出;四个指标端口的注入前后快照;`run\etc\go_services\z*_scene_manager.yaml`(证明口径)。
4. 确认是代码缺陷后:在 `docs/design/cross-zone-scene-travel.md` 的已知限制(§10.3 / §11.4)补一条,`docs/PROGRESS.md` 追加一条(2026-10-07 目录整理后的新路径;跨 zone 的交接说明在 `docs/handoff/handoff-crosszone-20260920.md`),再开修复任务。
5. **不要用"把 reaper 补回来""把 `AllowUnsafeCrossNodeHandoff` 改回 true""手工 DEL location"来让场景变绿**——三者都是绕过被测机制。

---

## 9. 与帮会资产通道相关的归属信号(帮会二期 B4c)

来源:`docs/design/guild-phase2/08-save-owner-fence.md` §8.2.4、§8.3。本节只补充,不改上文各场景的判定。

**`stale_owner_write_rejected` 的第二种预期来源。** 上文(§2.3 / §2.4 表格、§5 第 1 条)把 `HandlePlayerSaveRejected … (metric=stale_owner_write_rejected)` 与
`db_stale_owner_write_rejected_total` 非 0 视为"曾经双主"。在**本 runbook 的故障注入场景里**这个判定不变;但在一般运行中还有一种合法来源:
**旧节点的退出存盘超过重连租约才落地,此时玩家已在别的节点铸出更高的 epoch,旧存盘被守卫拒掉** —— 这是帮会资产通道要防的 K1 被正确拦下,不是事故。
区分方法:看被拒的那个 scene 节点上,该玩家在被拒之前是否已进入退出链 —— 同一 player_id 的 `HandleExitGameNode: Player <P> is exiting the scene node` 早于被拒那一行 `HandlePlayerSaveRejected: owner_epoch CAS rejected save for player <P>`(退出链上没有含 `UnregisterPlayer` 字样的日志,别按它搜)。Z1 僵尸被拒后自清也归入这一类,判定相同。
是 → K1 被拦下,记录即可;否 → 按"曾经双主"处理。

**scene 侧的三条信号**(2026-11-27 订正:原来写着「scene 的计数不进 Prometheus」,这三条是 LogQL 值班固定查询;Loki ruler 一直没挂规则目录、
也没有 `alertmanager_url`,它们从没自动告警过。现在逐条处理如下):

- 资产操作因 owner_epoch = 0 被挡(资产通道在无围栏的实体上一律回 RETRY):导出为 `scene_asset_op_owner_epoch_unknown_total`
  (`asset_op_system.cpp`),PromQL 告警 `SceneAssetOpOwnerEpochUnknown`(`deploy/k8s/owner-epoch-alerts.yaml` 的 `owner-epoch.scene` 组,
  warning,10 分钟里出现就报)。按玩家排查仍看日志 `[AssetOp] blocked: owner_epoch unknown`。
- 有 owner_epoch = 0 的存盘:这条查询读的 `[OwnerEpoch] owner_epoch_unknown` 计数已随 Redis 存档路径删除(玩家数据只存 TiDB),
  查询恒为空,删掉;go/db 侧对应的是 `DbOwnerEpochLegacyZero`。
- 退出存盘超过重连租约才落地(epoch 非 0 时不再意味着覆盖,保留作辅助信号):导出为
  `scene_exit_persist_events_total{event="exit_save_outran_lease"}`(`[ExitPersist]` 行的最后一个 key),不做告警,看板查询:

```promql
sum by (namespace) (increase(scene_exit_persist_events_total{event="exit_save_outran_lease"}[10m]))
```

Go 侧的两条(`DbStaleOwnerWriteRejected`、`DbOwnerEpochLegacyZero`)是可部署的 PrometheusRule,见 `deploy/k8s/owner-epoch-alerts.yaml`。

## Changelog

- **2026-12-22(交接核实没有结果改由冻结扫描重做、已在中止的交接不再发布标记,不单独升版本;静态编写,没有实跑任何场景;代码未编译)**:取证或恢复没有结果时不再重挂 30s 应答看门狗,由 1s 冻结扫描按同一候选重做([cross-zone-scene-travel.md](../design/cross-zone-scene-travel.md)「2026-12-22 核实没有结果改由冻结扫描重做」)。
  - 计数 `verify_rearmed` 改名 `verify_deferred`(汇总行里的位置不变);三条 ERROR 的结尾由 `and re-arming the watchdog` 改为 `, the freeze sweep retries`。
  - 期望跟着变的:B3b(ACL 恢复后 1s 内就判出来,不等 30s 看门狗)、F2(Redis 连上后 1s 内解冻,不再滑进 F3)、F3 与 H1a(各只 +1)、H1c(每秒一行、每秒 +1)。
  - §1 流程图与日志表里早已不存在的函数名 `RequestTravelEnterScene` 改为 `PublishAndEnterTravel`。

- **2026-12-22(死节点的登记几秒就被同机节点撤掉,不单独升版本;静态编写,没有实跑任何场景;代码未编译)**:C++ 节点每 5 秒查一遍本机的登记,停止续约、端口又没有人监听的就撤([cross-zone-scene-travel.md](../design/cross-zone-scene-travel.md) §11.9),「节点死了、登记还在册」的窗口从 180 秒降到 3～9 秒。§3.2 新增 HOLD-PORT;D2、E2、SE 改为杀掉后占住端口;E 改为先补备用节点再杀;RS 第 2 步、缺口 G7、「目标 zone 没有可用 gate」那一支的等待时长跟着订正。
  - 同日晚些时候:节点租约从 180 秒改回 60 秒(§11.9「租约改回 60 秒」),HOLD-PORT、D2、E、E2、RS-e、SE、G7 里凡是「等满租约」的时长都改成 60 秒,E2 压住 Redis 的时刻从 T0+150s 提前到 T0+40s;场景 E 补一条:玩家的连接由 gate 主动关掉、客户端自动重连。

- **2026-12-07 晚(A2′ 改名、交接撤销结果未知重放,不单独升版本;静态编写,没有实跑任何场景;代码未编译、未测试)**:partition-core 合并复核(Opus 5.5 Max)。① A2′ 按只读确认的实际契约改名:日志 `[ExitRelease][InheritClear]` → `[ExitRelease][FenceConfirm]`,结果名 `inherit_confirmed` / `inherit_stale` / `inherit_reply_error` / `inherit_reply_lost` → `fence_confirmed` / `fence_confirm_stale` / `fence_confirm_reply_error` / `fence_confirm_reply_lost`,计数 `inherit_failed` / `inherit_refused` → `fence_confirm_failed` / `fence_confirm_refused`;`… clear failed …` → `… confirm failed …`;载入等待行改为 `waiting for the fence confirm (A2') of owner_epoch …`。② 拒建实体的 ERROR 行改为通用的 `[PendingEnter] refusing entry …`,`fence_confirm_refused` 只计 A2′ 闸门那四种 reason,建实体阶段的预检拒绝不再混进来。③ Go 单测改名 `TestHandoffFenceScriptCopiesMatchCpp` / `TestMarkedRollbackAndRegistrationAreMutuallyExclusive`,C++ 套件 `ExitReleaseInheritClear.*` → `ExitReleaseFenceConfirm.*`。④ 日志表新增 `[ZoneTravel] handoff revocation outcome unknown …`(交接放弃的撤销结果未知,由 1s 冻结扫描按同一候选重放),`[handoff_revocation_unconfirmed_at_freeze_cap]` 行补来源说明。本节之前各场景里的旧结果名(`inherit_deleted_older` 等)照原注映射,再按 ① 换成新名;旧二进制仍打旧名。设计文档「2026-12-07 A2′ 改名」「2026-12-07 撤销结果未知重放」。

- **2026-12-07(A2′ 结果码收口、M7 放弃补写退役、B4/B5 恢复结果未知重发,不单独升版本;静态编写,没有实跑任何场景;代码未编译、未测试)**:r2 第五轮审计 partition-core 尾段(Opus 5.5 Max)。① A2′ 结果名表改为 `inherit_confirmed` / `inherit_stale` / `inherit_reply_error` / `inherit_reply_lost`(确认脚本只回 0 / -1,契约之外的整数按未确认重发),`inherit_rewrite*` 六项与 `site=inherit_rewrite` 删除;§2.1 handoff 键的删除方改为入场登记;§2.3 `[ExitRelease]` 行、§2.4 InheritClear 三行(含 owner_epoch 为 0 的那行改成现行 ERROR 文案)按现行代码重写;B3「目标节点已消费令牌 / 源端已先取证」的判读、B3c 结局 1、各场景里旧结果名的期望逐处批注。② §2.4 新增恢复脚本结果未知 / 被拒的两行,`verify_rearmed` 也计恢复重挂。设计文档「2026-12-07 A2′ 结果码收口与 M7 退役」「2026-12-07 B4/B5 恢复结果未知重发」两节。

- **2026-11-12(持有者存活租约,不单独升版本;静态编写,没有实跑任何场景;代码与告警规则未编译、未跑 promtool)**:scene 节点身份不确认期间给内存里的每名玩家续 `player:{id}:holder_lease`(PX 15 秒,每 3 秒一次);scene_manager 的三个判死接管点与 LeaveScene 的判死释放在判定成立之后读它,租约在就不按判死处理。§2.3 新增 `scene_manager_holder_lease_blocked_total` 一行,§2.4 新增 `[HolderLease]` 两行与 scene 侧续租失败一行;告警 `SceneManagerHolderAliveButUnregistered`、`SceneManagerHolderLeaseUnreadable`。演练口径:只切断一个 scene 节点到 etcd 的链路(gate、go/db、玩家域 Redis 保持连通),等租约到期再过一个再入屏障,用另一条连接登录该节点上的玩家,期望被 18 暂拒、`held` 计数加一、该节点上的玩家继续正常游戏;恢复链路后节点重注册,同落点重连正常。设计见 `docs/design/scene-owner-reentry-barrier.md` §3.4。
- **2026-11-12(退出优先撤回的三处说法按 10-23 之后的行为订正,不单独升版本;静态编写,没有实跑任何场景;代码未编译、未测试)**:① B3「未命中的判读」:退出优先的撤回先核资格、再按毫秒戳删标记,会把转写标记 `"<E+2>:<t>"` 一并删掉(INFO `withdrawn`),不是原先写的「按原文撤回、删不到、只有 DEBUG `nothing to withdraw`」。② F3 背景:按 10-23 的入场登记补记现状 —— 任何入场(重新载入或接回原实体)都先原子清掉继承标记,D-1 的主路径已走不通,待撤回表与 `IsSceneChangeBusy` 是它上面的第二道;撤回没确认时剩下的口子在本节点之外(不经本节点的跨节点放行、还在路上的发布命令)。昨天写的「满表会让 D-1 静默重开」说重了,同步改准。③ F3 通过标准:「撤回未确认期间重登并换图被拒」改为可选项 —— Redis 停着时人回不来,能看到 `scene change refused` 的窗口只有恢复后的 ≤5s。代码侧同批:撤回登记处一次校验资格原件(写坏的按构造不可达,报 ERROR、不登记),发送函数里原件解析不过就静默返回的那一处去掉。
- **2026-11-11(F3 按待撤回表的现行语义订正,不单独升版本;静态编写,没有实跑任何场景;代码未编译、未测试)**:撤回条目 2026-10-23 起没有截止、不会放弃,F3 第 3 步原写的「停机超过约 305s 改为看到 `gave up on 1 mark(s)` 与 `withdraw_expired+1`」和通过标准里的「或已随 TTL 过期并计入 `withdraw_expired`」作废,改为停机多久都要看到 `withdrawn`。2026-11-11 起待撤回表也不再有 4096 条上限(满表时新撤回会被静默丢掉,后果见 F3「D-1 为什么是缺陷」末尾)。`withdraw_expired` 从此恒为 0,只为保住 `[TravelHandoff]` 汇总行的 key 位置。
- **2026-11-10 v3.6**(静态编写,没有实跑任何场景;代码未编译):跨 zone 重定向加读目标 zone 的 login 发布的停写标记 `gate:<id>:stale`(过期 30s,与排空标记同一次 MGET),第一次重定向到某个 zone 也能避开卡住的 gate。场景 D4c 改为挂起 45s 后只传一次、哪个 scene_manager 副本都应避开,新增变体 D4c′(停掉目标 zone 的 login 后退回只靠本进程历史);观测补 `login_gate_pick_stale_marks_total` 与 `GET gate:<id>:stale`。
- **2026-11-10 v3.5**(静态编写,没有实跑任何场景;代码与告警规则未编译、未跑 promtool):按 11-05 的两处代码改动订正 v3.3 写的死节点收尾观测点。
  - 任务表从全服一张的 `scene_manager:dead_node_reconcile` 改成每个 zone 一张的 `scene_manager:dead_node_reconcile:{ctl:<z>}`,选主也按 zone(`control-plane-zone-scoping-20261105.md` §4.2)。§2.3 两个指标行、两条告警的背景与排查命令、§2.4 坏成员那一行跟着改;坏成员多了「zone 段不是本 zone」一种。
  - 判死那一代回来就撤任务(R1-I5,缺口清单第 32 条)。§2.3 的 `instance_back` 与 §2.4 的撤销、暂停两行已由那条线补上;本次在 Abandoned 的背景里补上第三个键 `reconcile_instance` 与撤销这一步,在 Stuck 的原因表里补「`paused this tick` 每拍都有」一行。
  - 删掉「空闲回收会把 `scene_count` 重建成 -1」:11-05 起认领脚本只在计数 > 0 时才减。
- **2026-11-06(不凭标记的回滚看交接资格原件,不单独升版本;静态编写,代码与告警规则未编译、未跑 promtool)**:不凭标记铸造(首次落点 / 第二条腿 / 死节点接管)的路由失败回滚,在同一段 Lua 里先读 `player:{id}:handoff_fence`:原件已属于铸出的代次就不回滚、保留落点(新 outcome `target_registered`,不告警),比铸出值新或写坏就不回滚并告警(新 outcome `fence_not_proof`,并入 `SceneManagerEnterSceneRollbackRedisError`)。§2.3 指标行与判读、§2.4 日志表各补两项。收口的是设计文档 §13.7「设计残余」第一条(目标节点抢在回滚之前登记、认领,成了没有 location 的现任)。
- **2026-11-06 v3.4**(静态编写,没有实跑任何场景;代码与告警规则未编译、未跑 promtool):跨 zone 重定向挑 gate 改为 `gatepick` 的一次分档,排空并入(此前先剔排空、再剔停写与满载,两层各自回落,「没排空的全部停写、只剩排空中健康」时会签给卡住的 gate)。场景 D 新增 **D4**(D4a 排空不选、D4b 整区排空照常传送、D4c 停写不选、D4d 排空中健康胜过卡住)。指标 `scene_manager_gate_redirect_excluded_total` / `fallback_total` 的 reason 增加 `draining`,`mixed` 改指「排空与满载都有」,excluded 不再计被回落用上的 gate;告警 `SceneManagerGateRedirectFallback` 文案随之改,login 侧对应告警 `LoginGatePickFallbackFull` 改名 `LoginGatePickFallbackDegraded`。
- **2026-11-05 v3.3**(静态编写,没有实跑任何场景;代码与告警规则未编译、未跑 promtool):2026-10-30 死节点收尾任务从领导者进程内存搬进 Redis(`reentry_barrier.go`「被屏障推迟的死节点收尾」,设计见 `docs/design/scene-creation-architecture.md`「Node-death reconciliation」),补它的观测点。
  - §2.3 新增 `scene_manager_dead_node_reconcile_total{zone_id,outcome}` 与 `scene_manager_dead_node_reconcile_pending{zone_id}` 两行,及告警 `SceneManagerDeadNodeReconcileAbandoned` / `SceneManagerDeadNodeReconcileStuck` 的判读与处置(两条的 `runbook_url` 都指向本文)。
  - §2.4 scene_manager 表新增 `[ReentryBarrier] Dead node cleanup …` 七行(入队 / 重试 / 放弃 / 放弃失败 / 收完 / 范围变大 / 读表失败与坏成员)。
  - `SceneManagerDeadNodeReconcileAbandoned` 是 11-02 首次加的,当时放在 `scene-manager.scene-member-reconcile` 组、窗口 15m、description 里的日志前缀写成了不存在的 `[DeadNodeReconcile]`;本次挪到 `scene-manager.node-role-split` 组 GO-6 那条旁边,窗口改 10m(与 `SceneManagerNodeDetachWithoutDeathMark` 一致),补 `runbook_url`,日志前缀改成代码实际的 `[ReentryBarrier] Dead node cleanup`。
- **2026-11-05(§17 撤销先围存档写权行,不单独升版本;静态编写,代码未编译、未测试)**:撤销之前先按 E−1 调 `ReleaseDeadPlayerStoreHolder`(与判死释放同一个 RPC):写权行代次 ≤ E−1 时抬到 E、清持有者、`released` = 1,已 ≥ E 时不动;这一步失败就不撤销、location 原样保留,下一次清理重试。同日按评审收紧:原件代次比 E 新不撤销(`verdict=fence_ahead`,ERROR);owner_epoch 缺键时预判 `epoch_unproven`、不碰写权行;等待计时键 TTL 盖住宽限。§2.3 `revoked_unqualified` 一行补写权行;§2.4「不撤销」一行补 `fence_ahead`、「检查失败」一行改为 `check failed; treating as not revoked` 并补围写权行失败、新增「location 已删但摘成员失败」一行(残留成员由成员集合对账摘);场景 UQ-a 第 4 步补写权行的期望。同日先写过一版「撤销之后补释放、失败记发件箱」,已整版换掉,本条取代它。设计依据 `location-release-binding.md` §17.9。
- **2026-10-30 v3.2**(静态编写,没有实跑任何场景;代码未编译、未测试):`location-release-binding.md` §17「无资格持有者由 scene_manager 带围栏撤销」落码。§2.3 新增 `revoked_unqualified`(LeaveScene / EnterScene 两族指标各一)一行,`[ReleaseFence]` 的 `no_qualification` 健康期望改为指向它;§2.4 新增 `[UnqualifiedRevoke]` 三类日志;新增场景 **UQ**(UQ-a LeaveScene 一侧、UQ-b 登录撞门一侧,注入手法为示意、未执行过);§6 GO-3 行的 §13.10 残余 5 指向场景 UQ。
- **2026-10-24 v3.1**(静态编写,没有实跑任何场景;代码全部未编译、未测试):
  - GO-3 复核订正(设计文档 §13.10 第 2 条「2026-10-24 复核订正」):etcd 复核改读 C++ 节点号占位键(值就是实例号原文),复核失败从"按未被顶替处理"改为回 17 不写;§2.3 新增 `scene_manager_owner_replaced_recheck_total{zone_id,result}`,`reentry_barrier_blocked_total` 的 site 多了 `replaced_owner_leave_release`;§2.4 `[OwnerReplaced]` 两行按新文案改写(30s 限频与 `suppressed=`)。
  - 场景 G3 改名 **RS**(与 §6 观测缺口 G3 重名);屏障起点订正为"本副本记下旧实例离开注册表的时刻",不是"重启后";补 LeaveScene 屏障内的 site 与可选变体 RS-e(停 etcd)。场景 E / E2 的 GO-3 注随之改写。
  - §2.3 新增「C++ 节点的 Prometheus 出口」:`MMORPG_METRICS_PORT` / `k8s_deploy.ps1 -CppMetricsPort`,`cpp_node_info`、`cpp_node_start_time_seconds`、`scene_travel_handoff_*`(含 G2 的 `frozen_players` / `oldest_frozen_ms`)、`scene_owner_epoch_events_total`;30s 汇总日志保持原样。
  - §6:GO-3 行改为已落码并指向 RS;FC-2 补 34 来源栅栏后仍在的两支;G1 / G2 / G3 / G6 标记关闭(G1 只覆盖 `[TravelHandoff]` / `[OwnerEpoch]`)。
  - `[ReleaseFence]` 与 §6 GO-3 行订正:`no_qualification`(资格原件 E 不等于 location E)不在 GO-3 范围,收口设计见 `location-release-binding.md` §17。
- **2026-10-23 v3.0**(静态编写,没有实跑任何场景;代码全部未编译、未测试):
  - §2.3 指标:新增 `enter_scene_owner_replaced_takeover_total`、`enter_scene_handoff_admitted_total`(`handoff_pending_no_marker` 比值告警的分母,阈值仍等压测基线);`reentry_barrier_blocked_total` 的 site 多了 `replaced_owner_takeover`。
  - `[TravelHandoff]` 末尾新增 `sql_barrier_waited` / `sql_barrier_expired` / `sql_owner_rejected` 三个 key;§5 第 5 条守恒式加上独立终态 `sql_owner_rejected`。
  - §2.4 日志:`[ZoneTravel][SqlBarrier]` 两行、CL-C1 三处 `target scene check refused entry`(客户端一律收 3023)、`[OwnerReplaced]` 四行、gate `dropping KickPlayer from a scene process the session is no longer bound to`。
  - 新增场景 G3(scene 崩溃后以原节点号重启的接管)与 §7 结果表一行。
  - 34 来源栅栏只覆盖"同 zone 已放行、会话已改绑、源端收口推 34"这一类;要造它得让同 zone 交接放行而源端应答丢失并冻结满 70s(场景 H1 的同 zone 变体),造不出就如实记未验证。
  - 设计依据:`docs/design/cross-zone-scene-travel.md` §13.10。
- **2026-10-23(r2-lc#1 / r2-lc#2 交接资格围栏的评审修一轮,不单独升版本;静态编写,代码未编译、未测试)**:`kReleaseMarkLua` 资格被取代时改回 -2(与 owner 已推进的 0 分开),`[ExitRelease]` 行尾追加 `superseded` / `inherit_rewrite_superseded`,`[RelocateConfirm]` 行尾追加 `credential_superseded` 并改守恒式,改派补写日志多一种 `mark not written … holder qualification superseded`;新增 `[ReleaseFence]` 会话结束凭证几项的说明(`credential_superseded`、`credential_qualification_*`,凭证改为先读本进程实例在该 E 下的资格原件再 CAS)。设计依据:`docs/design/cross-zone-scene-travel.md` 文末「r2-lc#1 / r2-lc#2」节、`docs/design/location-release-binding.md` §3.3。
- **2026-10-20(存盘日志降级,不单独升版本,与同日 v2.9 是两条独立改动)**:`player_lifecycle.cpp` 的 `DB write tasks enqueued` 与 `Saving complete` 从 INFO 降为 DEBUG,`NOT all queued` 那行 INFO 删掉、字段并进汇总 ERROR(已落码,未编译、未测试)。新增 §3.1 第 7 条(调级方法与不调级时的替代证据),§2.4 两行与场景 B3a 加了指向注;其余场景的 `Saving complete` 引用统一按 §3.1 第 7 条处理,正文不逐处改。
- **2026-10-20 v2.9**(只读核对 + 文档订正;没有实跑任何场景):
  - **补登 10-18 两次未登记的正文改动**。两次都没升版本、没记 Changelog,这里补上:
    - `e7bb46070` 改了四处:
      - `watchdog_early_fire` 的含义:muduo 定时器 10-16 起按单调时钟到期,这个计数应恒为 0;
      - `[SavePlayer] … saved to Redis …` 的原文多了 `home_zone=` 和 `save_seq=`,并补了 R7 发送失败的判读:这一行只在两条 DBTask 都同步入队时才打,发送失败时改为依次出现 ERROR `[SavePlayer] Kafka send failed…`、汇总 ERROR、INFO `… NOT all queued …`;出处列改为按函数名(*2026-10-22 补*);
      - 晚发闸 / 看门狗两行的说明随之改写;
      - FC-1(墙钟回拨推迟上限)划掉。
    - `8b9592de3` 改了三类(*2026-10-22 补全*):
      - 不存盘销毁的日志尾巴从 `(ownership moved away)` 改为 `(local state abandoned)`,共 6 处;
      - §2.4 transport failure 行与 §3.2 K-SM 行按 2026-10-17 契约改为"每次调用回调";
      - `SceneManager.EnterScene error` 一行的说明改为"每次调用完成回调先分发应答、后打这一行"(同一次契约勘误)。
  - **验证状态**:
    - 单测已绿,但跑的是合并前的源码:`cross_zone_test` 313/313、`routing_identity_test` 113/113、`go/scene_manager` 与 `go/login` 全量单测。出处与"HEAD 本身未构建"的限定见设计文档 §13 开头的 2026-10-20 回填。
    - 本文所有故障场景(A–F、B3a–d、H、SE / SE2、V、Z、R、E2)仍**没有任何实跑记录**,§7 的结果模板没填过。
    - 唯一的实跑是 PROGRESS「2026-10-17 附件/交易到账与 SQL 围栏双区闭环补验」里的严格交接往返 1/1(robot,1 区 → 2 区 → 回家,`AllowUnsafeCrossNodeHandoff` 未开)。它只相当于 §3.3 基线里 robot 那一半,§3.3 要求核对的日志序列(z2 存盘 topic、每腿 epoch +1、各 `[TravelHandoff]` 计数为 0 等)没有记录,**不能记成基线 PASS**。
    - *2026-10-22 补*:之后又有回执——10-20 在 `206647611` 上 `game.sln` 全量构建退出 0(只跑定向用例);10-22 的 29 个 C++ 测试 EXE 共 2624 PASS(`cross_zone_test` 339/339、`routing_identity_test` 140/140)、`go/scene_manager` 742/0/0、`go/login` 1000 过,Unity `CityTravelRequestTests` 27/27、`GateTcpClientLifecycleTests` 10/10。出处见设计文档 §13 开头的回填。本文的故障场景仍零实跑。
    - *2026-10-22 补*:scene_manager 同日新落两处代码(未编译):同一 etcd 键换 zone 时旧 zone 身份按 DELETE 收尾,这时会写旧 zone 的 death_at、记本地消失时刻,换 zone 那条 ERROR 的尾巴改为 `the old zone identity is retired like a DELETE …`;推迟摘除放弃后主动请求 fullSync,随后出现 INFO `[LoadReporter] resync requested (leadership change or abandoned deferred detach)`。
  - **场景 Z**:补了混版本持久字段保护带来的新出口的观测点,见场景 Z 通过标准之后的"v2.9 补充观测点"。
  - **§0**:两处已漂移的行号,改为按注释原文 grep。
  - **场景 H**:还是只能用 Unity 客户端跑。robot travel-smoke 的单跳预算仍写死为 60s;改成可配置且 ≥75s 归 robot 属主,该文件目前有别的会话在途改动。
- **2026-10-13 v2.8**(日志英文化同步;静态编写、未实跑):提交 `946ffd216d`「日志文案统一为英文,保留业务逻辑」把 scene_manager / gate / login / robot 等处的中文日志文案改成了英文(只改日志字符串,不改逻辑),本文按日志原文逐字 grep 判读的引用随之对不上代码。本版把这些引用同步成当前代码里的英文原文,**只改引用,不改场景、时序与判据**,占位写法与截取范围照旧;每一条都在基于 `946ffd216d` 的工作树上对着 `go/scene_manager/internal/logic/` 的 `enterscenelogic.go` / `owner_epoch.go` / `reentry_barrier.go` / `home_zone.go`、`go/login/internal/logic/clientplayerlogin/entergamelogic.go`、`cpp/nodes/gate/handler/event/scene_entry_dispatch.cpp`、`cpp/libs/services/scene/player/system/player_lifecycle.cpp`、`robot/travel_smoke_scenario.go` grep 核对过。
  - **§2.2**:21 号码(`ErrHomeZoneMerging`)一行引的 `[home-zone] Home zone inside merge fence; rejecting EnterScene…`。
  - **§2.4 scene_manager 表**:`[Handoff]` 四条(`<site> temporarily rejected: …` / 两条 `Source scene withdrew handoff marker …` / `Dev bypass …`);`[RouteRollback]` 各 outcome 的说明文字(`already_rolled_back` / `superseded` / `marker_gone` / `redis_error` 三种 / `plan_error` / 没有 `outcome=` 的那一条)与"grep 口径"一行;`[Travel]` 两条;属主接管与陈旧位置两条;`[ReentryBarrier]` 两条与 `[ReentryBarrier][DeferDetach]` 全部各行。`[RouteRollback] outcome=rolled_back mode=bump …`、各条 `Cross-zone …` / `Failed to … to gate …` / `Player <P> entered scene …` 本来就是英文,未动。
  - **§2.4 其它表**:C++ gate 表 `[SceneEntry] giving up …` 的结尾(`,push kEnterSceneFailed and disconnect;close session`);login 的两条 `[travel] EnterGame …`。**C++ scene 侧日志本来就是英文,只有 `[EnterSceneReply] scene_manager did not echo correlation_id…` 一条随之改动**(v2.5 关联号表)。
  - **场景与判据里的同款引用**:§3.1 第 2 步与 §5 第 7 条(`[Handoff] Dev bypass`)、§3.3 基线、场景 A、B3a 同 zone 变体、B3b、B3d(含"未命中的判读")、D1、D3、E 时间线、E2、R(通用观测 / R1 / R2)、SE、V1 / V2;§7 结果模板三处(dev 旁路核对、D1、E2b),Runbook 版本改 v2.8。
  - **仍是中文、没有改的**(代码里现在就是中文,不是漏改):`[Handoff] <site> …` 的 `<site>` 取值 `场景交接` / `跨区重定向`、`[Travel] … map=` 的取值 `指定地图` / `默认大世界`、`[ReentryBarrier][DeferDetach] … err=写 death_at 失败: …` 里包着的 error 文本 —— 它们是调用参数 / error 文本,不是日志文案,该提交没有动;其中 `写 death_at 失败` 这条 error 文本 2026-12-07 按"Go 错误值文案用英文"改为 `write death_at: …`,本文引用已同步;`<site>` 与 `map=` 两组取值之后也已改成英文(`scene handoff` / `cross-zone redirect`、`requested map` / `default world`),2026-12-08 对着代码核对后本文引用已同步。robot 的两条失败原因(`fmt.Errorf` / `errors.New`,`travel_smoke_scenario.go:931 / :936`)该提交也没改,原文是中文 `受理后失败 SendTipToClient tip=<N>…` / `传送途中收到 KickPlayer…`;2026-12-07 按"Go 错误值文案用英文"改为 `failed after acceptance: SendTipToClient tip=<N>…` / `received KickPlayer during travel…`,本文引用已同步。robot 侧被该提交改掉的是 `fail(...)` 的各条 reason(如 `login-redirected` 那一条),本文没有逐字引用它们,所以 robot 一栏核对后无改动。
  - **历史条目不改写**:下方 v2.6「10-08 核实后的更正」第 2 条引的旧原文只在其后加了一句批注。§9 的三条 LogQL 引的是 C++ scene 的英文原文(`[AssetOp] blocked: owner_epoch unknown` / `[OwnerEpoch]` … `owner_epoch_unknown=` / `save outran reconnect lease`),核对仍在,未改。
- **2026-10-09 v2.7**(CPP-3 疏散 / 排空改派的待确认表;**静态编写、未实跑**,代码未编译):
  - **新增场景 V**(V0 前置 / V1 基线 / V2 被拒后踢线 / V2b dev 旁路跳过补写 / V3 传输失败后等 settle / V4 停机 drain / V5 回归)。期望按 GO-2 之后的回滚语义写:凭标记铸造的改派被回滚后 owner_epoch 是 E+2、标记被 scene_manager 转写成 `"E+2:<ms>"`,所以踢线前的凭证判定是 `keep_existing`,不是补写。
  - **观测点**:§2.3 新增 `[RelocateConfirm]` 30s 汇总行与读法;§2.4 新增「疏散 / 排空改派的待确认表」日志表(含取值名表、语义有变的既有日志);`Shutdown drain progress` 行末尾多了 `relocate_confirms`。
  - **§6** 新增缺口 RC-1 – RC-16;**§7** 结果表新增 V1 – V5 六行。
  - **提交后的收尾核查又改了几处**(同日第二个提交):排空的生效判据两行日志的先后(`[SceneDrain] draining` 在前);手工排空过的频道会被 rebalance 补回映射,不是永久消耗;"GO-2 专属验收点"第 6 条按落点分两种写;V4 按本步注入正常落在第一种结局、被放弃的条目靠 `tracking` / `sent` 行反推;新增日志 `ticket kept on reentry`。
  - **同步旧条目**:§2.1 `handoff` 键的写入方补 A2′ 放弃补写与改派凭证兜底补写;§2.4 GO-2 表"疏散条件写"一行与"GO-2 专属验收点"第 6 条的 CPP-3 状态句(v2.6 记的"落地后要再修订"至此销账)。
  - 日志原文与计数名逐条对过 `player_lifecycle.{h,cpp}` / `relocate_confirm.h` / `cpp/nodes/scene/main.cpp`。
- **2026-10-08 v2.6**(GO-2 落码完成后的复核与 B3 重写;**静态编写、未实跑**。2026-10-01 起稿 —— 随 `1d831acb5` / `7957005b3f` / `9a41113631` / `160e7bf4f2` / `2261ee7f82` 进库(按时间序;改动量最大的是 `160e7bf4f2`,B3a / B3b 的正文与 §3.3 的 GO-2 基线一条是它带进来的)—— 当次撰写中途中断:状态栏、§1–§2 的观测点、B3a / B3b / B3c、H1c、§5、§6 的 GR-1–GR-8 已经写了,§7 结果表与本条变更记录没写,场景 H2 的标题行被截坏。10-08 按当前 HEAD(本地 main 当日已与远端合并:`4433668d52` / `b0f0760ac0`)逐条复核后补完。所依据的 GO-2 代码全部在 main:`c6ba557e4`(两份 proto 源 + Go)、`a812187e8` / `e43074ae4`(C++)、`11973ad27`(两个 proto 字段的窄面 regen)、`b307403dd` / `1d831acb5`(三视角审查后的修正)—— **均未编译、未测试,待 Gemini 验证**。本版引用的每条日志原文、计数名、outcome 标签、site 名,都在 10-08 的工作树上对着 `player_lifecycle.{h,cpp}` / `travel_freeze_cap.h` / `owner_epoch.go` / `enterscenelogic.go` / `metrics.go` / `scene-manager-alerts.yaml` grep 核对过;注入时序与期望现象仍是从代码推出来的)。
  - **B3 重写**(原"Kafka pause + 回滚注入 Redis 错误";v2.5 修订里"HEAD 上记 SKIP"的口径作废):开头用一张表按"回滚实际执行了 / 回滚没执行 / 回滚迟到、所凭标记已不在"三种结局对齐 scene_manager、Redis、源 scene、客户端四处的现象;拆成 **B3a**(回滚执行了 → 源端凭回执采纳解冻,判定表 B5;同 zone 变体写成完整步骤,并注明设计文档 §13.7 的验收口径要求同 zone 与跨 zone 两种都过)、**B3b**(Redis 拒掉回滚 EVAL → 已放行销毁 + 踢线;写明源端取证也是 EVAL,ACL 必须在回滚失败后尽快恢复,旧步骤"ACL 留到 `[ClientReset]` 出现"在 HEAD 二进制上等不到)、**B3c**(unpause 之后的迟到投递,四种可接受结局与"不可接受"清单;补注"目标先载入"那一支手工几乎撞不到、由 Go 单测覆盖)、**B3d**(10-08 新增:Kafka 暂停时让玩家在写超时之前断线,退出优先先撤回标记 → 回滚 `marker_gone`、一个字节不动;可稳定注入)。"共同前置"写明全栈同一批二进制、单测先于场景(gofmt → go vet / go test → cross_zone_test)、Redis 旁路采样。与设计文档 §13.7 验证清单第 8 步各项的对应关系写在 B3 开头(定稿规格里的 B4a / B4b / B5 编号不沿用)。
  - **GO-2 专属验收点**(B3 末尾,7 条):B5 采纳(`[ZoneTravel][RollbackAdopt] … adopting and unfreezing`、`rolled_back_adopted` +1、采纳后 owner_epoch 比请求前多 2、location 带 `rollback_receipt`、转写标记已被取证脚本删掉、强制存盘、db 记 `advance`);B6 `rollback_receipt_anomaly` 恒 0 及其"收口后没有可当 A1′ 用的标记"的例外;B7 `returned_after_grant` 三种来源的判读;告警表达式已并入 `plan_error`;取证被拒不解冻(指向 H1c);疏散改派不覆盖转写标记(尽力而为);`marker_gone` 时回滚一个字节不动(10-08 新增,指向 B3d)。末尾补验收口径。
  - **场景 H**:新增 **H1c**(ACL 拒 EVAL / OOM 下取证脚本整体被拒 → 保持冻结到上限,标记不被删;`#!lua` 那一条性质 Go 单测覆盖不到,只能靠它);H1b 的迟到应答说明改为取证脚本;修复 H2 的标题行。
  - **观测点**:§1 机制图与三条事实补单调回滚、回执、转写标记,并说明代码注释里的"§12.8"指设计文档 §13.7、"判定表 Bn"与本文场景编号无关;§2.1 三把键的写入 / 删除方与 `rollback_receipt` 字段;§2.2 的 7 号码;§2.3 `scene_manager_enter_scene_rollback_total` 六个 outcome、告警 `SceneManagerEnterSceneRollbackRedisError` 的判读(表达式 `outcome=~"redis_error|plan_error"`,`marker_gone` 两种来源的分辨方法,"序列第一次出现可能漏报"的盲区)、`[TravelHandoff]` 末尾三个 GO-2 计数的含义与期望(`rollback_receipt_anomaly` 只在真正收口时计);§2.4 新增 GO-2 一张表(采纳 / 回执异常 / 两条防御分支 / B7 / `SET handoff mark failed` 的代际判断 / `requested_at_ms=0` 的偏离 / 疏散条件写),`EnterScene rejected` 行补 `owner_epoch_after_rollback=`,`same-zone handoff granted` 与 `was granted although` 补 `(<ownership>)`,scene_manager 的 `[RouteRollback]` 各行(bump 成功那行是新增的 INFO;`marker_gone` / `plan_error` / 返回值与计划对不上);10-08 补"取证 EVAL 发不出去"那一行。
  - **§5 / §6 / §7**:§5 第 1 条注明不凭标记的铸造的残余,第 5 条写明三个新计数都是既有终态的子计数,第 6 条改为"回 7 时 owner_epoch 只升不降"并列出各 outcome 的终态,第 8、9 条补 B3 / H1c 的例外与各 outcome 的恒 0 口径;§6 新增 GO-2 的已接受残余与已登记偏离 GR-1–GR-11(10-08 补 GR-9 不凭标记的铸造回滚带来的损失面、GR-10 `HandleTravelMarkWriteRejected` public、GR-11 gofmt / miniredis),并给出设计文档 §13.7 登记的六条偏离在本文的位置;§7 结果表把 B3 一行换成"B3 前置:单测"/ B3a / B3a 同 zone 变体 / B3b / B3c / B3d / GO-2 专属验收点,新增 H1c 行,Runbook 版本改 v2.6,表后补 B3 各栏的填法。
  - **按 10-08 合并后的代码核对**:`enterscenelogic.go` 把换手门与归属查询挪到了同节点补种之前,并新增合服围栏拒绝 `ErrHomeZoneMerging`(21,`reason="home_zone_merging"`)—— 不改变本文任何场景的期望,§2.2 / §2.3 / §5 第 6 条各补一处;`no gate nodes available for zone` 的出处改为 `gate_redirect.go` `signRedirectToGate`。`d970a050f`:普通换图的传输失败提示码由 `kServiceUnavailable` 改为 `kEnterSceneServerBusy`(3028),§2.4 两处同步(交接路径不受影响)。
  - **路径**:`PROGRESS.md` 的两处引用改为 `docs/PROGRESS.md`(2026-10-07 目录整理),§8 顺带写明交接说明的新位置 `docs/handoff/handoff-crosszone-20260920.md`。
  - **没动的**:`[ZoneTravel] handoff not started … no SceneManager node reachable` 的日志原文决定不改,本文各处引用照旧。CPP-3(疏散 / 排空改派的待确认表,设计文档 §13.8)仍在落码,本版不含它的场景;它落地后 `[EmergencyRelocate]` 各行与"GO-2 专属验收点"第 6 条要再修订。GO-3 仍不落。§9(帮会 B4c)未改。
  - **10-08 核实后的更正**(同日第二遍,逐条对着当前代码与 `git log` 复核后改;同样是静态核对、未实跑):
    1. 上面的起稿提交清单补上 `160e7bf4f2`。
    2. **D1 的期望改写**:目标 zone 不存在时,请求停在第一条腿的地图只读预检上(scene_manager `[Travel] 跨 zone 传送被拒…`(2026-10-13 起日志已英文化,现为 `[Travel] Cross-zone travel rejected…`)+ `travel_map_unavailable`,scene 侧 `msg=no world channel for conf … in target zone 9; player state untouched`);此前写的 `Cross-zone detected` → `no gate nodes available for zone 9` → `msg=no gate available in target zone` 出不来(挑 gate 排在预检、归属查询、换手门之后)。"没有可用 gate"那一支另列,注明本地没有现成手法。**D3** 的第一条腿预检改为指向 D1(原写"造不出这个条件",与 D1 的实际走向矛盾)。§2.4 scene_manager 表里对应的三行、§7 的 D1 / D3 两行同步。
    3. **B2 通过标准**里重登的 `result=inherit_deleted_older` 改为 `inherit_absent`(两种形态下重登时 handoff 键都已不在;与 B3d 对同一种 Redis 终态的写法对齐)。
    4. **回 7 不等于回滚过**:§2.2 的 7 号码、§2.3 回滚指标的分母、§5 第 6 条补上"本请求没写过落点的三种 7"(Kafka 写入端未配置 / 同落点重连推路由失败 / `placed=false` 的只送连接重定向推送失败)—— 不回滚、没有 `[RouteRollback]` 行、不计 `rollback_total`,判据是 owner_epoch 与 location 前后一致;§2.4 scene_manager 表新增一行(含"`placed=false` 那行日志写着 rolling back、实际不回滚")。
    5. **GO-2 专属验收点第 6 条(疏散)补前提**:zone 1 至少两个 scene 节点、且改派落到另一个节点时才期望"凭转写标记过换手门 + owner_epoch 变为 E+3";落回源节点(§3.1 的单节点环境只能如此)时不过门、不铸造,仍是 E+2。§7 对应一栏同步。设计文档 §13.7 验证清单第 8 步"疏散"是同一句,**尚未同步**(本次只改本文);这条路径仍待 CPP-3 改写。
    6. **行号改按名字引用**:§2.1 / §2.3 / §2.4 / §3.4 / 场景 A / §6 G7 里落在 `enterscenelogic.go`、scene_manager 的 `metrics.go`、`key_ordered_consumer.go`、`scene_node_service.cpp` 上的旧行号,以及 §2.4 第一张 C++ 表里 `was granted although …` 与两条 `[ZoneTravel][ClientReset]` 的出处(都在 `JudgeTravelOutcomeReply`),统一改成函数 / 变量名 —— 这些文件此后(GO-2、10-08 合并远端等)行号都已后移,逐处对过当前位置。日志原文本身核对一致,没有改。§2.4 第一张 C++ 表其余各行、§2.4 v2.4 表仍是当时的行号(§2 开头已声明会漂),没有逐行改。
  - **拿不准、首跑最该记录的**:docker pause 下 kafka-go 实际卡多久(决定 B3a 走"7 号应答"还是"应答丢失"形态,以及 B3b / B3d 的窗口够不够);`redis-cli --no-raw GET` 能否直接看到 location 里的回执字符串;B3b 里 go-redis 对 `NOPERM` 是否确实不重试、go-zero 的 Redis 熔断在 ACL 恢复后多久闭合;B3d 里 K-ROBOT 的 2s 是否落在"铸造之后、写超时之前";采纳后 db 的 `advance` 记几次;H1c 的 OOM 变体。
- **2026-09-29 v2.5 修订**(**静态核对、未实跑**;对照 HEAD `a812187e8` —— GO-2 的 Go / proto 侧在 c6ba557e4、C++ 侧在 a812187e8,**均未编译、未测试**)。
  - **GO-2 已进 main,相关描述改写**:§1 机制图与事实 1 改为"一条原子取证 EVAL(先删本族标记,再 MGET owner_epoch + location)",补 B5 采纳回滚 / B6 回执异常两支;§2.3 `[TravelHandoff]` 字段清单末尾补 `rolled_back_adopted` / `returned_after_grant` / `rollback_receipt_anomaly` 并在表里逐个写含义,`mark_sent_destroyed` 的收口点由四个改为五个(新增 `travel_receipt_anomaly`);`scene_manager_enter_scene_rollback_total` 补 `marker_gone` / `plan_error`;§2.4 `MGET owner_epoch/location failed or malformed …` 改为 HEAD 原文 `travel outcome judge script failed or returned a malformed reply …`,`was granted although …` 补 `(<ownership>)`(B2 期望同步),`[MarkSentDestroy]` 的 site 列表补 `travel_receipt_anomaly`;B1 / H1b / §6 D-2 的 `DEL` + `MGET` 说法改为取证 EVAL;B3 的 v2.5 注改为"GO-2 已进 main、原步骤前提不成立、HEAD 上记 SKIP",附一个未核对的尽力而为改法,§7 B3 行加 SKIP;§5 第 5 条注明 3 个新计数都是既有终态的子计数、等式不变,第 6 条补 GO-2 回滚后的 epoch / location 形态,第 9 条补 GO-2 三个计数的期望。
  - **行号**:v2.5 两张 C++ scene 新增表与 abort reason 列表里抄的"2026-09-29 工作树"行号只对得上 d8111115c,a812187e8 之后整体漂移,一律改为只写函数名;abort 列表写明 `handoff mark write failed` 在 `HandleTravelMarkWriteRejected`、透传 reason 的是 `JudgeTravelOutcomeReply` 两处(B4 归属未变 / B5 采纳回滚);§5 第 5 条的出处去掉行号。
  - **`[travel_freeze_cap] … (ownership moved away)` 的前后行**:原写"中间隔一行 `Destroying player`"不对。`DestroyDeposedPlayer` 的顺序是摘场景 → `RemovePlayerSession`(必打 `Removing player session: sessionId = …`,没有会话快照时是 ERROR `RemovePlayerSession: PlayerSessionSnapshotComp not found …`)→ `DestroyPlayer`(`Destroying player: <P>`)→ 这一行,至少隔两行。H1a 按先后列出的序列不变。
  - **CPP-2 之后的 G7**:场景 A 期望、场景 E 时间线"T0 → 租约到期"一行、场景 E2 的旁证说明里"路由到死节点 → 客户端只是超时"改为 gate `[SceneEntry] giving up`(约 20s,`not_connected`;节点已从 etcd 注销时 `node_not_found` 约 3s)+ 3023 + 踢线 34 + 关连接,与 §6 G7 行一致。
- **2026-09-29 v2.5**(**静态编写、未实跑**;所依据的代码 2026-09-28 已进 main —— 关联号 736686360 / c6d386bb4 / 5f714aa46,冻结上限 / CPP-2 / GO-6 等 P3 在 ccd4ba7f8,infra 在 736686360 / 9c3727f90 / 68ae6333d,gRPC 失败回调第二批 d5bbda03a —— **全部未编译、未测试**,待 Gemini 验证。本版新增 / 改写的每条日志原文、计数名、常量值都在 2026-09-29 的工作树上逐条 grep 核对过,时序与期望现象仍是从代码推出来的)。
  - **冻结硬上限(D-2 的修复)**:§0 / §1 补上限与晚发闸;§2.3 `[TravelHandoff]` 字段清单补齐到当前实际输出(新增 `reply_uncorrelated` / `reply_unmatched` 与冻结上限的 8 个 key,逐个写含义与期望),出处改为"以 `player_lifecycle.cpp` 实际输出为准";§2.4 abort reason 列表删去 `no live gate session` / `no SceneManager node reachable`、加上 `handoff dispatch window closed before the mark was sent` / `handoff freeze cap reached before the handoff mark was sent`(另列 `handoff mark write result unknown` 与两条不该出现的防御分支);新增 v2.5 C++ 日志表(`[ZoneTravel][FreezeCap]`、`[ZoneTravel][DispatchWindow] stage=set_mark|enter_scene`、`[ZoneTravel][MarkSentDestroy] site=… kick=0|1`、`handoff watchdog fired … before its monotonic deadline`、`handoff not started … no SceneManager node reachable`、`forcing a real save before writing the handoff mark`),并注明 `[travel_freeze_cap] … (ownership moved away)` 是沿用的原文、这里实际表示"归属未知";§3.2 K-SM 的"立即解冻"改为"发起前被摘 → 同步拒绝不冻结 / SET 之后被摘 → `site=travel_no_scene_manager` 踢回选服",H 遇到记 SKIP;B1 补传输失败行与新的无效判据;F1 补快路径补写;F3 标题去掉 🔴、第 1 步改为"客户端不断线时 70–71s 出现 `site=travel_freeze_cap` + 踢线,robot 60s 预算先到仍是退出优先"、原"D-2 修复后应改成的通过标准"改为已修;新增**场景 H**(H1a Redis 断开超过 70s / H1b Redis 半开 / H2 晚发闸 enter_scene 阶段,用 Unity 客户端);§5 第 5 条终态等式加 `mark_sent_destroyed`、删去"F3(D-2)是已知例外"、出处更正为 `player_lifecycle.h` `travel_handoff_stats` 注释末尾,并加"冻结有界"判据;§6 D-2 标为修复已落码待验证,新增已接受残余 FC-1(墙钟回拨推迟上限)/ FC-2(同 zone 上限踢线可能多踢一次已改绑的会话)/ FC-3(SET 之后 SM 消失时会踢线),G2 / G10 同步;§7 F3 一栏改为 `PASS / FAIL(冻结 ≤71s)`,新增 H1a / H1b / H2 行,表后说明改写。
  - **EnterScene 应答关联号 + gRPC 失败回调**:§2.3 写明 `reply_uncorrelated`(升级完成后恒 0)/ `reply_unmatched`(基线接近 0、只看突增)的含义与期望;§2.4 新增关联号与传输失败日志表,说明交接相关行多出的 `corr=` / `correlated=`;§3.2 K-SM 里"生成的 gRPC 客户端对非 OK 状态只打日志、不回调"这一论据按 2026-09-28 的失败回调改写(见 `docs/design/grpc-muduo-transport.md`;交接路径上传输失败仍不作为证据),历史推理保留;注明换图在途 TTL 已改为 SceneManager deadline + 1000ms,旧的 5s < 服务端 8s 的并行窗口已消除;§3.3 基线补 corr 一致性与新计数全 0。
  - **CPP-2(gate 侧进场转发补发)**:§2.3 新增 gate `[SceneEntry]` 30s 汇总行;§2.4 新增 C++ gate 日志表(`scene link ready` / `forward deferred` / `forward recovered` / `giving up` / 汇总);§3.3 基线补"每个 scene 节点一行 `scene link ready`、login-test 期间零 `giving up`(尤其不得有 `last_failure=handshake_pending`)";新增**场景 SE / SE2**(不用 G 命名,避免和缺口 G1–G10 混淆);G7 补"SE 命中与否即 G7 的答案"。
  - **GO-6 推迟摘除**:§2.3 新增 `scene_manager_node_detach_deferred_total{zone_id,outcome}` 与告警 `SceneManagerNodeDetachWithoutDeathMark` 的判读(该告警的 `runbook_url` 指向本文);§2.4 scene_manager 表里 `markNodeDeath` / `reentryBarrierBlocks` 改按函数名引用,新增 `[ReentryBarrier][DeferDetach]` 各行;新增**场景 E2**(`CONFIG SET` 压内存上限让 death_at 写不进,先改策略再压上限)。
  - **infra**:B3 第 3 步的 zrpc 超时说明改为 8s(归属查询 1.5s + Kafka 写 5s + 1.5s 余量),通过口径不变。
  - **本轮未落 / 落码中**:GO-2 根治(owner_epoch 严格单调 + 回滚回执 + 源端原子取证)与 CPP-3(疏散改派待确认表)**设计已定稿,落码中**,本版不含它们的场景,B3 加了"GO-2 落地后会改写"的提示*(v2.6 注:这是当时的状态。GO-2 此后已全部进 main —— 见上方「v2.5 修订」与「v2.6」两条,B3 已按它重写;CPP-3 至 2026-10-08 仍在落码)*,§5 第 5 条注明合并时保留 `mark_sent_destroyed`;GO-3 本轮不落(需用户拍板),§6 新增一行并在场景 E / E2 / SE 注明"备用节点在死节点租约到期前起";`handoff_pending_no_marker` 比值告警推迟到有压测基线。§3.1 第 2 步 `AllowUnsafeCrossNodeHandoff` 的行号改为按键名找。§9(帮会 B4c)及其引用的日志原文未改。
- **2026-09-21 v2.4**:Z1 修复、断线释放标记 A1′ / A2′、GO-5 重连落点、epoch==0 同节点铸造已落码(设计文档 §12.6.10 / §12.7 / §12.6.9;C++ 未重新编译、Go 未编译,均未测试)。§1 事实 2、§2.1 handoff 键的写入 / 删除方补 A1′ / A2′;§2.3 新增 `[ExitPersist]` / `[ExitRelease]` 两行汇总与 M12 的 `stale_marker` 口径;§2.4 新增 v2.4 的 C++ 日志表(`[ExitRelease]`、`[ExitRelease][InheritClear]`、`Player marked for unregistration` 改到收敛时才打等)与 login `ZoneId=0` 日志;新增**场景 Z**(Z1 复现与修复验证)与**场景 R**(GO-5 重连落点五种情形);§5 新增不变量 8;§7 表同步。因 A′ / GO-5 改期望:§3.3(第二条腿载入后 A2′ 清掉旧标记;robot 退出后出现 A1′ 标记)、§3.4(前置接受 A1′ 标记;残留等待改为 30s)、B2 与 D2(重登落在 home zone,不再按等待落点送往目标 zone —— R8 已被取代)、C1(常见形态退出后键 = A1′ 标记)、C2 / F3(补 `skip_handoff_inflight`,键仍不应出现)。§9 未改。同日追加:场景 R2 的前提改为已静态核实(会话在 SharedRedis,D12;各 zone 的 player_locator 必须连同一个 Redis),并注明客户端第二条腿不应再弹选角(`GameClient.ResolveRedirectPlayerId`);`skip_identity_conflict` 的触发条件随 M3 探针收紧而变严(lease 未授予 / 重注册中 / ACK 超过 TTL/2 都算),验证见设计文档 §12.6.10 清单 11b。
- **2026-09-21 v2.3**:新增 §9(帮会二期 B4c):`stale_owner_write_rejected` 的第二种预期来源(K1 被正确拦下)与区分方法;scene 侧三条值班 LogQL;指向 `deploy/k8s/owner-epoch-alerts.yaml`。上文各场景的判定不变。
- **2026-09-21 v2.2**:S3L1-1 第二层出口 + 铸造重放识别落码(设计文档 §12.5.6,未编译未验证)。§2.3 `[TravelHandoff]` 行按 `player_lifecycle.cpp:238-252` 实际输出重写(补 `withdraw_deferred` / `withdraw_expired` / `granted_client_reset`),新增指标 `scene_manager_enter_scene_rollback_total{outcome}`;§2.4 新增 `[ZoneTravel][ClientReset]` 两条、`GET owner_epoch failed` 改为 `MGET owner_epoch/location failed or malformed`、`was granted although …` 带 `evidence=`;scene_manager 回滚日志改为 `[RouteRollback] outcome=` 前缀,**旧原文 grep 口径作废**;robot 补 `kicked by server` 口径;§1 机制补踢线分支;B2 期望改成"踢线 / 退出优先"二选一;新增 **B3**(Kafka pause + 回滚注入 Redis 错误);§5 不变量 6 与 §7 结果表同步。
- **2026-09-20 v2.1**:缺陷 D-1(Redis 断开时 handoff 标记撤不回)的修复已落码(未编译未验证):C2 / F3 / §6 / §7 按 `WithdrawHandoffMark` 的日志与计数改写,F3 拆成「标记撤回:可判 PASS/FAIL」与「冻结上限:仍 KNOWN-FAIL(D-2)」;原缺口 G3 关闭;`enter_scene_rejected_total` 的 reason 补 `home_zone_unmapped_travel` / `scene_gone`。前置新增:测试号必须有 `player:zone` 映射(新建角色自带;存量号先跑 `merge_zone -backfill-home-zone`),否则 TravelToZone 第一条腿直接回 20。
- **2026-09-20 v2**:整篇重写。v1 的 A–D 四个场景(Kafka 暂不可达 / 目的节点持续不可达 / 源节点重启 / Kafka 重复投递)全部针对已下线的 `player_migrate` + ACK + `CrossZoneReaper` 链,作废。新场景 A–F 面向 handoff 标记 + `owner_epoch` 两道门、两道 30s 看门狗、"退出优先"与属主接管。依据 `main`@`21474af9b` 静态编写,**链路未编译、未实跑,本文未经执行验证**。F3 标注为当前预期失败(D-1 退出路径 `DEL` 被 `connected()` 守卫;D-2 冻结无服务端上限)。移除对已不存在的 `robot/clients/cmd/multi_zone_seeder`、`single_player` 的引用。
- **2026-05-19 v1**:初版,覆盖跨 zone 三件套的 4 个失败场景。被测对象已于 2026-09-18 阶段 3 删除。
