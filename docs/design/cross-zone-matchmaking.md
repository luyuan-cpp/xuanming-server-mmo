# 全服跨 Zone 匹配(Cross-Zone Matchmaking)

> **状态**: v1 历史基线；2026-10-16 全球 SQL 权威实现、客户端同步与验收边界见 §13
> **后续（2026-10-24）**: 按模板分池、zone → 大区 → 全服逐级扩大范围、每池单写者与一轮多局见 [global-match-hierarchical-pools.md](global-match-hierarchical-pools.md)；冲突处以该文为准（含：PVE 组队不再按 home zone 硬切池、单人档首选机房无节点立即改投）
> **需求**: zone1 / zone2 …… 所有大区的玩家互相匹配(排队 / 切磋 / 观战),match 服务**标准水平扩展**(多实例、无单点),排队状态放 **Redis Cluster**,**容错不降级**(不设"退回单 zone"开关,故障由冗余与自愈吸收)。
> **审计深度**: 直接读 go/match、cpp 节点发现 / etcd 分配 / Kafka 路由、scene_manager 位置契约、部署脚本;所有结论带 file:line。
> **核心结论**: 快照战斗模型让跨 zone 匹配**在链路上已经通了**(玩家不搬家,只有快照进全局 battle 池;node_id 全局唯一所以 Kafka topic 不撞)。真正的缺口在 **Redis Cluster 就绪度**(SCAN / 多 key DEL / C++ hiredis 不支持集群)与 **实例崩溃后的票据自愈**。本文把这两块补成生产形态。

---

## 0. TL;DR

| 维度 | 现状(代码事实) | 本轮动作 |
|---|---|---|
| 排队池是否分 zone | ❌ 不分:`match:queue:{mode}:{config}` 全局 list,任意 zone 的 match 实例共享 | 保持全局;key 加 hash tag 以适配集群原子性 |
| match 多实例安全 | ✅ 每队列 SETNX 锁 + Lua 按持有者释放 + snowflake worker 由 etcd 分配 | 保持;补"匹配中票据"TTL 自愈 |
| 跨 zone 定位 scene 节点 | ✅ `player:{id}:location` 带 `zone_id`,watcher 看全 zone 前缀 | 不改 |
| battle 池 | ✅ 全局池不分 zone(`IsZoneScopedNodeType` 不含) | 不改 |
| Kafka 回流 topic(`gate-{id}` / `scene-{id}`) | ✅ node_id 按 `(node_type,node_id)` **全局 CAS 分配**,跨 zone 不撞 | 不改;文档纠正"node_id 仅 zone 内唯一"的过期注释 |
| gate 发现 match | ✅ MatchNodeService 非 zone-scoped,gate 连全 zone 的 match(随机路由) | 不改;纠正 yaml 注释 |
| Redis Cluster 就绪 | ❌ `SCAN match:queue:*` 在集群只扫一个分片;`DEL k1 k2` 跨 slot CROSSSLOT;C++ hiredis 无集群 | **双存储**:match 私有 key 进集群,跨运行时契约 key 留共享库;SCAN → 注册集;多 key → 同 slot 或拆分 |
| 实例崩溃中的票据 | ❌ `matched` 态票据 TTL 6h,实例挂了玩家 6h 不能再排 | `matched` 态 TTL 按组大小取最坏 gather 耗时(~~2 人 30s / 5 人 48s / 10 人 78s~~ **(2026-09-29 更正)1 / 2 / 5 / 10 人 = 42 / 48 / 66 / 96s**,公式见 D5 更正),票据写入全部带 ticket id 的 Lua CAS;**已冻结成员**另受 scene 侧 `battle:lock` 窗口(`BattleMaxDurationSeconds`+60s)约束,见 §5 |
| 多实例本机启动 | ❌ `MetricsListenAddr` 固定 :9170,第二实例绑定失败 | go_services.ps1 按实例/zone 派生 metrics 端口 |
| K8s | ❌ 无 match 部署清单;Redis 单副本 | 加 match Deployment(全局池,replicas≥2)+ Redis Cluster(3 主 3 从) |

---

## 1. 事实审计(为什么"链路已通")

### 1.1 玩家不搬家:快照模型绕开跨 zone 迁移的致命项

`docs/design/cross-zone-readiness-audit.md` 判定"玩家跨 zone 当前不可生产"(实体只 marshal 7 组件、bag/quest/mail 丢失、Kafka migrate 无 ACK)。**那是玩家实体跨 zone 搬家的问题**。回合制战斗的模型是:

> *(2026-09-20 标注)* 上面引用的是 2026-05 的判定:那份审计已被 [cross-zone-scene-travel.md](cross-zone-scene-travel.md) 取代,Kafka migrate 搬数据链已在阶段 3 整条删除,bag / mission 也已进普通存盘链。论据过期,但本节论点(快照战斗不经过玩家换 zone 的链路)不受影响。

- 玩家留在原 zone 的 scene 节点,`PrepareBattle` 只冻结 + 抽快照(`cpp/libs/services/scene/battle/system/player_battle.cpp`);
- 快照进全局 battle 节点(`cpp/nodes/battle/`),战斗零持久化;
- 结算以事件回流原 scene(`battle_room_manager.cpp:135` → `scene-{scene_node_id}`),由原 scene 的 `ApplySettlement` 应用。

跨 zone 匹配全程**没有任何玩家数据离开原 zone**,审计文档的所有致命项都不在这条链路上。

### 1.2 node_id 全局唯一 → Kafka topic 无 zone 也不撞

- Go:`go/match/internal/noderegistry/registry.go:60-63` —— `allocationKey` "是跨 zone 的全局占位 key —— 路径里不带 zone,因为两个 zone 的实例不可能同时拿到同一个 (node_type, node_id)";per-zone 的 `rpcPath` 只是发现路径。
- C++:`cpp/libs/engine/core/node/system/etcd/etcd_service.cpp:253` —— "Lost the race for this (node_type, node_id) globally — another zone …"。
- 压测实证:3 zone 6 个 gate 落成 `gate-group-{0..5}` 六个独立 group(`docs/stress/stress-3zone-2026-05-23-postmortem.md:542`)。
- 因此 `node_kafka_command_handler.h:146` 的 `topicPrefix + "-" + node_id` 与 battle 出站的 `"gate-"+gate_node_id` / `"scene-"+scene_node_id` 全局无歧义。`node_connector.cpp:43` "node_id is only unique within a zone" 是防御性注释,与分配器实际行为不符,本轮在设计文档层面纠正,不改代码。

### 1.3 定位与发现已 zone-aware

- `proto/scene_manager/storage.proto:17-24` `PlayerLocation{scene_id,node_id,update_time,zone_id}`,写者 `go/scene_manager/internal/logic/changesceneutil.go:53-70`;
- match `preparePlayer`(`gather.go:190-236`)读位置后 `SceneNodes.EndpointOf(loc.ZoneId, loc.NodeId)`(`node_watcher.go:229`),watcher 订阅 `SceneNodeService.rpc/` 前缀覆盖 `/zone/N/...` 全部 zone;
- battle 池 `BattleNodes.PickRandom()` 全局;`BattleRouting.zone_id`(`battle_data.proto:18`)已随快照携带。
- gate 的 `CanConnectNodeTypeList` 含 MatchNodeService 且它**不在** `IsZoneScopedNodeType`(`node_util.cpp:108-122`),所以 gate 连的是**全 zone** 的 match 实例(uuid 去重,`node_connector.cpp:40-55`),按 NODE_MATCH 随机路由。`go/match/etc/match_service.yaml` 里"gate 按 MatchNodeService.rpc/zone/{zone} 发现本服务"的注释是错的,本轮纠正。

### 1.4 Redis 现状与集群障碍(逐条)

单实例 Redis 被所有 zone 共享(`deploy/docker-compose.yml:107`;K8s `manifests/infra/redis.yaml` replicas=1,`deploy/k8s/AGENTS.md:60` "All zones share one set of infra")。match 的 22 种 Redis 调用里:

| 调用 | 位置 | 集群下 |
|---|---|---|
| `Scan(match:queue:*)` | `matcher.go:52` | ❌ go-redis ClusterClient 对无 key 命令按随机 slot 路由(`osscluster.go:1839`),只扫到一个 master |
| `Del(challengeKey, challengeTargetKey)` | `challengelogic.go:136,229` | ❌ 两 key 不同 slot → CROSSSLOT |
| `Eval(releaseLockScript, [lockKey])` | `matcher.go:105` | ✅ 单 key |
| 其余(Get/Hmset/Hgetall/Lpush/Lpop/Lrem/Rpush/Llen/SetnxEx/Setex/Expire/Exists/Zadd/Zrem/Zcard/Zrange*/Zremrangebyscore) | 各处 | ✅ 全部单 key |

C++ 侧 `cpp/libs/engine/infra/storage/redis_client/redis_client.h` 基于 hiredis `redisContext`,无 MOVED/ASK 处理 —— scene 写的 `battle:lock:{player_id}`、玩家缓存都走这条,**C++ 不能直连集群**。

### 1.5 gate 的随机路由是唯一一道硬编码 zone 门(独立复核 2026-09-02,修正 §1.3 的措辞)

§1.3 说"gate 连全 zone 的 match 实例"只对了一半:gate **连接**了全 zone 的 match(registry 按 uuid 收全),
但**路由**客户端消息时两处随机选节点都硬过滤 `node.zone_id() == 本 zone`:

- `cpp/nodes/gate/handler/rpc/client_message_processor.cpp:50-74` `PickRandomNode`;
- `cpp/libs/engine/core/network/player_message_utils.cpp:267-287` `PickRandomNodeEntity`。(2026-09-29 已删:它只被零调用方的 `SendMessageToPlayerOnGrpcNode` 使用,二者一起删除;C++ 侧只剩 gate 的 `PickRandomNode`。)

后果:只部署一个 zone_id=1 的 match 时,zone 2 的 gate 把候选全部剔除,JoinQueue/WatchBattle 直接
`kServiceUnavailable`("Node not found ... message id: 157")。这与 D2(battle 全局池)/ §5.4(match 全局池)矛盾,
是本轮唯一需要动 C++ 的点(D11)。

### 1.6 实例崩溃窗口

`popGroup` 弹出即把票据推进 `matched`(`matcher.go:122-126`),票据 TTL 沿用 `TicketTTLSeconds=21600`。若该实例在 gather 期间崩溃,票据留在 `matched` 6 小时,玩家 `JoinQueue` 一直被 `ErrAlreadyQueued` 拒绝,`CancelQueue` 也"太迟" —— 这是"容错不降级"要求下必须补的洞。

---

## 2. 决策

| # | 决策 | 理由 |
|---|---|---|
| D1 | **匹配池全局、不分 zone、不设 zone 优先级、不设降级开关** | 用户明确;现状 key 已全局;开关是"降级",与"容错不降级"相悖 |
| D2 | **双存储**:match 私有 key(`match:*` / `challenge:*` / `spectate:*`)→ `MatchRedis`(可指向 Redis Cluster;2026-11-26 起是 `shared/clusterredis` 的配置段:`Addrs` 写种子、`Cluster: true`,不再是 go-zero 的 `Host` / `Type: cluster`);跨运行时契约 key(`player:{id}:location` / `player:session:{id}` / `battle:lock:{id}`)→ `SharedRedis`(既有共享库,match 只读)。**例外(2026-09-15,[team-system.md](team-system.md) DV-2 / J-2)**:match 进程内的 team 模块(`go/match/internal/team`)写 SharedRedis 的 `team:rec:*` / `team:<id>` / `team:player:*` / `team:invite:*` 四类 key;match 原有代码(队列 / 票据 / 切磋 / 观战)对 SharedRedis 仍只读。**2026-10-12 更正**:唯一的写是 matcher 启动时与周期 sweep 的 `migrateLegacyQueues`(`go/match/internal/logic/matcher.go`),在 SharedRedis 上 SCAN + RPOP 改造前实例写下的旧格式队列并搬进 MatchRedis;写的是 match 自己的旧 key,不碰任何跨运行时契约 key。**2026-10-20 更正**:项目未上线、没有改造前实例留下的旧格式队列,`migrateLegacyQueues` / `migrateLegacyQueue` / `legacyQueueSweepInterval`、`keys.go` 的 `legacyMatchQueueScanPattern` / `legacyMatchQueueKey`、CancelQueue 与 `dequeueMemberCtx` 对旧格式键的单 key LREM 已整体删除,`ticketQueueKey` 只返回新格式键;match 原有代码(队列 / 票据 / 切磋 / 观战)对 SharedRedis 恢复为只读,上面的 team 例外仍是唯一的写 | 契约 key 的写者是 scene_manager / player_locator / **C++ scene**,C++ 无集群客户端;按有界上下文拆存储是标准做法,且不动任何其他服务。`MatchRedis` 缺省时回落到 `Redis`(向后兼容,本地单库照跑)。team 例外的理由:C++ scene 用 hiredis `GetZoneRedis()` 读 `team:<id>` 投影(无集群客户端),所以投影只能放 SharedRedis;权威记录、投影、玩家索引、邀请反查必须在同一条 Lua 里原子提交,四类 key 只能同库。写入范围限定这四类前缀,不扩大到其他契约 key |
| D3 | **队列相关 key 共用 hash tag `{mq}` 同 slot**:`match:{mq}:index`(注册集)、`match:{mq}:queue:<mode>:<config>`、`match:{mq}:lock:<mode>:<config>`;入队用 Lua 原子 `SADD index + RPUSH queue` | 用注册集取代 SCAN;同 slot 让"注册集 ⊆ 队列集合"成为不变量(主从异步复制的故障切换不会让队列脱离注册集);队列操作 QPS 极低,单 slot 不是瓶颈(§6) |
| D4 | 票据 `match:ticket:{pid}` 按玩家分布;新增 `zone_id`、`queue_key` 字段 | zone 用于可观测性与对局日志;`queue_key` 让取消 / 回队首不再重算 key(格式演进安全) |
| D5 | **`matched` 态票据短 TTL**:弹组时按组大小计算 `max(MatchedTicketTTLSeconds, n×(removeObserverTimeout+prepareTimeout) + createTimeout + rollbackTimeout + 10s)`(2 人 30s / 5 人 48s / 10 人 78s;超时常量取自 gather.go,不另写数字)。**(2026-09-29 更正,原公式与数值保留作历史)现行公式** `max(MatchedTicketTTLSeconds, ⌈n×(removeObserverTimeout+prepareBattleTimeout) + gatherCreateStageWorst + rollbackTimeout⌉ + 10s)`:原来的 `createTimeout` 项换成 `gatherCreateStageWorst = 2×(spectateRecordWriteWorst + createBattleTimeout) = 2×(6.1s+5s) = 22.2s`,覆盖「建房前先写观战记录(fail-closed)+ 首选节点被准入拒绝(`battle_not_allocatable`)后改写记录、换节点再建一次」的最坏链路(k8s-client-entry D82);常量 3s / 3s / 5s / 3s / 6.1s 取自 `gather.go:27-29`、`spectate.go:35`、`:81`。**1 / 2 / 5 / 10 人 = 42 / 48 / 66 / 96s**(`go/match/internal/logic/queue.go:342`、`:367-380`)。同一值也是 `prepare_deadline_ms` 的窗口(D13),下游:scene 备战锁 EX = 该期限 + 60s(十人组最长到 gather 起点 +156s),battle 确认事件补发窗口 `kConfirmResendWindowMs` = 180s ≥ 156s(`battle_room_manager.cpp:267`)。未编译、未测试,待 Gemini 验证。**(2026-10-31 更正)**观战记录键已删,`gatherCreateStageWorst = 2×createBattleTimeout = 10s`,**1 / 2 / 5 / 10 人 = 30(配置下限,公式值 29)/ 35 / 53 / 83s**,十人组锁最长到 gather 起点 +143s,仍 ≤ 180s;未运行,待 Gemini 验证;gather 失败进补偿前对幸存者按 `prepared×3+10` 续期;**票据所有写入带 ticket id 的 Lua CAS**(matched / ready / 回队首 / 失败删票 / 取消删票五处):票据过期被玩家重排后的新票据不会被迟到的旧 gather 写脏;CAS 失败的成员不进 gather(视为已取消出局);回队首**先 CAS 后 LPUSH**,LPUSH 失败则 CAS 删票不留反向孤儿;JoinQueue 遇 queued 票据先 `LPOS` 探测队列,不在则原地补入队(票据/队列分属两个 master 的故障切换组合丢失可自愈);JoinQueue 遇 **ready** 票据且 `battle:lock` 已不存在(战斗已结束)→ CAS 删票放行(2026-09-02 冒烟复跑:上一局 16s 前结束,ready 票据 TTL 60s 未到把"打完立刻再排"拒了一分钟) | 三视角复审(2026-09-02)逐条推翻了"固定 30s"与"先 LPUSH 后 CAS":gather 链路是 清退×n → Prepare×n → Create → (失败)Destroy+解冻×n,固定 30s 在 5 人组正常路径就会过期;scene 侧冻结由既有 deadline reaper 兜底(见 §5) |
| D5b | **`shared/snowflakealloc` 接管原 worker id 的条件 = (旧 lease 已死)或(前任留下 `released` 标记)**:`Close()` 不撤销 lease(既有契约:≤TTL 的隔离窗吸收跨机时钟偏斜)但会在同一 lease 下写 `<nodeKey>/released` 标记 → 同主机优雅重启仍在 TTL 内复用原 id;lease 活着且无标记(仍在运行 / 刚崩溃)则**不抢**,改用派生键 `hostname#<leaseID>` 继续分配新 id(不能停在原键上:双 key CAS 要求 nodeKey 不存在,会一直失败到 ctx 超时 —— kill 后 60s 内重启也会撞上,本地实测 scene_manager 就这样 `claim txn: context deadline exceeded` 起不来);KeepAlive 句柄按 idKey 里实际写入的亲和键做所有权 watch;match 另把亲和键改为 `hostname#ListenOn` | 原实现按 hostname 亲和"复用"且不校验旧持有者存活(`allocator.go:144-167`)。**本地实证(2026-09-02 11:43)**:按 `-Zone 2` 起第二个 login,它抢走 worker 0 并把 nodeKey 挂到自己的 lease,zone1 login 在 keepalive 里检测到 ownership lost → fence + 退出 → 网关 assign-gate 全线 UNAVAILABLE。这是共享库缺陷,login / scene_manager / player_locator / guild / friend / match 全部受影响,所以修在库里而不是各服务绕开;K8s 每 Pod 独立 hostname 不触发,但不能把正确性押在部署形态上 |
| D5c | `queue_depth` 只由持锁实例上报;队列从注册集剔除时显式归零 | 多实例各自上报同一队列 → 看板 sum 放大 N 倍;队列弹空后 gauge 永不归零 → 积压告警误报 |
| D6 | JoinQueue 读位置取 zone;位置缺失直接拒(新错误码 `ErrNotInScene=8`) | 无位置的玩家 gather 必败(`no_location`),提前拒绝比进队再失败更省 |
| D7 | 挑战记录的双 key `DEL` 拆成两条单 key `DEL` | 两 key 身份不同不能同 tag;非原子可接受(target 锁有 TTL,残留只影响 60s 内重复挑战) |
| D8 | metrics:`queue_depth` 不加 zone 标签(队列本就不分 zone);新增 `gather_zone_mix_total{mode,mix=single|cross}` | 低基数,直接回答"跨 zone 对局占比" |
| D9 | 客户端零改动 | 协议未变;对手 zone 展示留二期(要动 `BattleActorState` + C# regen) |
| D10 | 部署:match 作为**全局池**部署一次(K8s 放 `mmorpg-infra`,replicas≥2);本地 `dev-start-zones` 继续每 zone 起一份(等价于多实例) | 与 battle 同形态;zone 标签只影响 etcd 注册路径 |
| D11 | **gate 随机路由对全局池类型豁免 zone 过滤**:新增 `NodeUtils::IsGlobalPoolNodeType`(仅 BattleNodeService / MatchNodeService),`PickRandomNode` 与 `PickRandomNodeEntity`(后者 2026-09-29 已随死代码删除)对这两类不比对 zone;其余类型(friend/guild/chat/login…)路由语义不变 | §1.5 的硬门与全局池设计矛盾;只豁免明确的全局池类型,不扩大爆炸半径。任一 zone 的 match 实例挂了,该 zone 的 gate 自动落到其他 zone 的实例 —— 这是"容错不降级"在入口层的体现 |
| D12 | **SharedRedis 必须是全服单一实例**(不是 per-zone/per-region 分片):`player:{id}:location`(scene_manager)、`player:session:{id}`(player_locator)、`battle:lock:{id}`(C++ scene)三类契约 key 的写者都以它为准 | 当前本地/K8s 都是一个共享 Redis,满足;data_service 有 Regions→Redis 分片设计草案,若将来采纳,match 需要按 region 路由 SharedRedis 读取(二期,§10)。本轮在 match 启动日志打印 SharedRedis 地址并在文档钉死这条不变量 |
| D13 | **`PrepareBattleRequest.prepare_deadline_ms` = now + 本组 matched TTL**(`matchedTicketTTLFor(组人数)`,2 人 30s / 5 人 48s / 10 人 78s;**(2026-09-29 更正)现为 1 / 2 / 5 / 10 人 = 42 / 48 / 66 / 96s**,公式见 D5 更正);`deadline_ms` 语义不变(战斗作废期限) | §5 "已冻结成员受 `battle:lock` 窗口约束"的二期项落地(match 侧):备战期限与票据 matched TTL 同一窗口,弹组实例在 gather 中崩溃时,未冻结者靠票据过期、已冻结者靠 scene 在 PREPARING 态按该期限解冻并收窄锁 EX,两边同一时刻放行。scene 侧读取该字段的实现见 turn-based-battle-server.md 对应条目;旧版 scene 忽略该字段(0/未知 = 沿用 `deadline_ms`),向后兼容 |
| D14 | **配表指纹比对**:scene 在 `PrepareBattleResponse.table_fingerprint` 回报本节点六张战斗表内容指纹(解析后确定性序列化的 sha256 前 16 字节 hex),match 收齐全员后比对;**全员非空且两两一致**才写进 `CreateBattleRequest.table_fingerprint`(battle 再与自身核对)。不一致或部分为空按 `TableFingerprintMode`(`off`/`warn`/`enforce`,默认 `warn`):`off` 不比对不透传;`warn` 只记 Error 日志 + `match_table_fingerprint_mismatch_total{mode}`,照常开局、不透传;`enforce` 视为 prepare 失败走既有补偿(已冻结者逐个解冻,肇事者出局删票,幸存者回队首),肇事者 = 与多数派不一致者(多数派只在非空指纹里选,平票取弹出序靠前者;全员皆空记第一位) | §10 "配表版本一致性"落地:灰度/回滚会让同一场战斗按不同数值表入场,快照与判定各按各的表算。灰度期用 `warn` 看指标确认各 zone 表版本对齐后再切 `enforce`;`enforce` 下不回报指纹的旧版 scene 会被一律拒绝,所以它不是默认值 |

> **(2026-10-19 指向注,D12 原文保留)** 负责人 2026-10-17 拍板核心走「单元化 + 单元内 Redis Cluster 按 `{player_id}` 分片」,D12 的「SharedRedis 必须是全服单一实例」改写为「逻辑单一、物理按 `{player_id}` 分片」:同一玩家的契约键(含 `player:{id}:location`、`player:session:{id}`、`battle:lock:{id}`)只有一个权威存储,即所在单元核心 Cluster 里该玩家的 slot;跨玩家的多键操作要拆开。改写内容与待拍板项见 [shared-redis-split-by-purpose.md](shared-redis-split-by-purpose.md) §20.1、§20.5、§25.2 第 20 条(纯设计,第 4 批未落码)。**第 4 批落码之前,D12 照旧有效。**

---

## 3. 架构与数据流(2 zone 示例)

```
zone1 客户端 ──TCP──▶ z1 gate ─┐                        ┌─▶ z1 scene ──PrepareBattle──▶ 快照
                               │ NODE_MATCH 随机路由     │
zone2 客户端 ──TCP──▶ z2 gate ─┼──gRPC──▶ match×N ──────┤
                               │      (无状态,任意实例)  └─▶ z2 scene ──PrepareBattle──▶ 快照
                               │             │
                               │             ├─ MatchRedis(Cluster):{mq} 队列/注册集/锁,票据,挑战,观战索引
                               │             └─ SharedRedis:player:{id}:location / player:session:{id} / battle:lock:{id}(只读)
                               │             │
                               │             ▼ CreateBattle(全局 battle 池随机)
                               │        battle 节点 ──Kafka gate-{id}──▶ 任意 zone 的 gate(BindBattle / S2C)
                               │             ▲      ──Kafka scene-{id}─▶ 原 zone 的 scene(结算回流)
                               │             │
   各 zone 客户端 ──TCP 票据直连(每局第二条连接)──┘   ← 2026-09-29 补:战斗唯一通路;gate 那条 Kafka 边
                                                       只剩大厅公告 Assigned / Start(无直连时回落),BindBattle 已删
```

JoinQueue(任一 zone 玩家)→ 票据(含 zone)→ Lua 原子入队 → matcher(持锁实例)LPOP 凑组(**不看 zone**)→ gather 逐人按 `location.zone_id` 找对应 zone 的 scene 冻结抽快照 → CreateBattle → BindBattle 经各自 gate 的 topic → 战斗 → 结算回各自 scene。

> **(2026-09-29 更正)上图 battle → gate 一行与上段「BindBattle 经各自 gate 的 topic」已被 turn-based §22 D66–D68 取代**,原文保留作历史:
> - Kafka `BindBattleEvent` / `UnbindBattleEvent` 契约已删(D67),gate 两种路由模式都不中继战斗、不维护战斗会话绑定(D66)。
> - battle → gate 命令 topic 只剩**大厅公告** `NotifyBattleAssigned`(带票据与 battle 客户端可达地址)/ `NotifyBattleStart`,两者都经 `PushLobbyAnnouncement` 出口(`battle_room_manager.cpp:1505`、`:621`),且只在该玩家没有活直连时回落(D68);其余 S2C(回合结果、终局、观战帧)只走直连,无直连即丢弃。
> - topic 记法:本节图与原文的 `gate-{id}` / `scene-{id}` 是一节点一 topic 的旧名,只在迁移窗口里仍被消费;现行 battle 经 `node::kafka::ResolveCommandRoute` 发往共享分区 topic `gate-cmd_g<N>` / `scene-cmd_g<N>`,分区 = 目标 node_id % P(`node_command_route.h:49-68`,`battle_room_manager.cpp:91-94`、`:169-171`,[control-plane-topic-partitioning-20260908.md](./control-plane-topic-partitioning-20260908.md))。
> - 入口路由:上图「zN gate ──gRPC──▶ match×N(NODE_MATCH 随机路由)」是 gate 直连模式的画法。本地(`start_game.ps1`)与 K8s(`k8s_deploy.ps1`)部署默认路由模式,gate 经 `client_rpc_router` 转到 match(gate 白名单收成 `{Scene, ClientRpcRouter}`,`gate/main.cpp:216-219`;[client-rpc-router.md](./client-rpc-router.md),[xuanming-port-decisions-20260910.md](./xuanming-port-decisions-20260910.md) D-12 修订);C++ 进程默认仍是直连。
> - 各 zone 的客户端收到 Assigned 后,凭票据**直连**全局池里的 battle 节点(每局第二条连接,与所在 zone 无关;跨 zone 对局双方连同一台 battle);上行战斗消息只走这条直连。
> - 更正后的流程:… → CreateBattle(battle 预签全员票据,任一失败不建房,D70)→ battle 经各自 gate 的命令 topic 推 Assigned / Start(无活直连时回落;有活直连则直发)→ 客户端直连 battle → 战斗 → 结算回各自 scene(Kafka scene 命令 topic,路径不变)。
> - 以上已落码、**未编译、未测试**,待 Gemini 验证;集群外客户端能否连到 battle 取决于入口形态(D76–D93,k8s-client-entry.md)。

---

## 4. Redis 存储契约(修订 turn-based-battle-server.md §6 / §10.4)

### 4.1 MatchRedis(match 独占,可集群)

| key | 类型 | 语义 | slot |
|---|---|---|---|
| `match:{mq}:index` | set | 活跃队列 key 注册集(SCAN 的替代) | `{mq}` |
| `match:{mq}:queue:<mode>:<config>` | list | 排队玩家 id,等待序(队首最久) | `{mq}` |
| `match:{mq}:rank:<mode>:<config>` | zset | 同一队列的评分镜像:member=player_id,score=入队时评分(§11) | `{mq}` |
| `match:{mq}:lock:<mode>:<config>` | string | matcher 凑单临界区(SETNX,值=实例 uuid) | `{mq}` |
| `match:{mq}:size<N>:{queue,rank,lock}:<mode>:<config>` | list / zset / string | (2026-10-09 补)PVE 人数档,N = 2..副本上限,每档各一套队列 / 评分镜像 / 凑单锁;`PVE_TEAM` 新入队一律写带人数段的 key,见 [pve-team-size-matching.md](pve-team-size-matching.md) §3.2。排查某一档用 `SMEMBERS match:{mq}:index`,`match:{mq}:queue:*` 的通配匹配不到它 | `{mq}` |
| `match:ticket:<player_id>` | hash | 票据:`ticket/mode/config/state/enqueued_at_ms/battle_id/zone_id/queue_key/rating` | 按玩家 |
| `match:rating:<player_id>` | hash | 玩家评分 `rating/games/updated_at_ms`,无 TTL,默认 1500(§11) | 按玩家 |
| `match:rating:applied:<battle_id>` | string | 对局结果已入账标记,TTL 7d(§11 幂等) | 按对局 |
| `challenge:<id>` / `challenge:target:<pid>` | hash / string | 切磋记录 / 目标互斥 | 各自 |
| `spectate:battles:active:{sba:<battle_id % 16>}`(16 桶) / `spectate:battle:<bid>` / `spectate:watching:<pid>` | zset / string / string | 观战索引(分桶见 [redis-cluster-all-domains-20261110.md](redis-cluster-all-domains-20261110.md) §4.9) | 各自 |

入队 Lua(KEYS=[index, queue, rank],ARGV=[queueKey, playerId, rating]):`SADD KEYS[1] ARGV[1]; ZADD KEYS[3] ARGV[3] ARGV[2]; RPUSH KEYS[2] ARGV[2]`。
注册集剔除:matcher 发现 `LLEN==0 && !EXISTS queue` 时先 `DEL rank`(镜像孤儿)再 `SREM`(懒清理,幂等)。
list 与 rank 的全部 Lua 见 §11.3。

**评分 key 无 TTL 的前提**:`match:rating:*` 不设 TTL,按玩家分布(不带 `{mq}`)。`MatchRedis` 缺省回落到共享库
(§4.2)时,共享库若配了 `allkeys-lfu` 之类的淘汰策略,评分可能被淘汰回落 1500 —— **生产必须配独立 MatchRedis**
(`noeviction` 或足够内存)。

### 4.2 SharedRedis(既有共享库,match 只读)

| key | 写者 | match 用途 |
|---|---|---|
| `player:{<id>}:location` | scene_manager | JoinQueue 取 zone;gather 定位 scene 节点;观战定位 |
| `player:session:{<id>}` | player_locator | 挑战推送 / 观战路由取 gate |
| `battle:lock:{<id>}` | C++ scene | 咨询性"是否在战斗中" |

"match 只读"有唯一例外:team 模块写 `team:rec:*` / `team:<id>` / `team:player:*` / `team:invite:*`(D2 例外,key 全表与 Lua 见 [team-system.md](team-system.md) §C.1 / §C.5)。
**2026-10-12 更正**:"唯一例外"不准确,还有第二处写 —— matcher 启动时与周期 sweep 的 `migrateLegacyQueues`(`go/match/internal/logic/matcher.go`)在 SharedRedis 上 SCAN + RPOP 改造前实例写下的旧格式队列 `match:queue:*`,搬进 MatchRedis(见 D2 更正)。它只碰 match 自己的旧 key;本节标题的"只读"应理解为"对跨运行时契约 key 只读"。
**2026-10-20 更正**:`migrateLegacyQueues` 已随旧格式队列兼容整体删除(项目未上线,不存在旧格式 key;见 D2 的 2026-10-20 更正)。第二处写不复存在,team 模块重新是唯一例外;GlobalMatch 关闭时每个副本每分钟一次的 `SCAN match:queue:*` 也随之消失。

`MatchRedis` 未配置时两者同一实例(本地开发形态)。**这只适合本地**:评分 `match:rating:*` 无 TTL,共享库
配了 `allkeys-*` 淘汰策略(本地 `deploy/docker-compose.yml:121` 就是 `allkeys-lfu`),评分会被当普通缓存淘汰、
玩家回落 1500;生产必须配独立 MatchRedis(§11.2)。

**SharedRedis 的其他读者(决定它能否集群化的完整约束)**:C++ scene 组队跟随读 `player:{id}:location`
(`player_scene.cpp:86-96`,hiredis 裸连接);player_locator / scene_manager / login 等在同一库上的跨 slot Lua、
MULTI、MGET(§10.0)。所以 SharedRedis **必须保持单实例(或主从哨兵)形态**,直到 §10.0 清单修完。

---

## 5. 容错矩阵(不降级的含义)

| 故障 | 行为 | 保证 |
|---|---|---|
| 一个 match 实例崩溃(空闲) | gate 随机路由到其余实例;matcher 锁 TTL(10s)到期后其他实例接管 | 无感 |
| match 实例在 gather 中崩溃 | **未冻结成员**:票据 `matched` 按组大小 TTL(~~30/48/78s~~ **(2026-09-29 更正)1/2/5/10 人 42/48/66/96s**,D5 更正)过期 → 可重排;**已冻结成员**:scene 侧 `battle:lock` EX = `BattleMaxDurationSeconds`+60s(`player_battle.cpp:359-376`),JoinQueue 对锁 fail-closed,要等 reaper 按 `InBattleComp.deadline_ms` 解冻(默认 ≈5-6 分钟) | 未冻结者 ~~≤78s~~ **≤96s(2026-09-29 更正,十人组最坏值)** 自愈;已冻结者受 C++ 锁窗口约束 —— 这是既有 scene 契约,不是 match 能单方面缩短的(match 侧"遇锁就调 CancelBattlePrepare"被复审判定不安全:scene 只比对 battle_id 不看状态,会把正在打的玩家解冻)。**D13 已落地 match 侧**:PrepareBattle 带 `prepare_deadline_ms`(= now + 本组 matched TTL),scene 在 PREPARING 态按它解冻并缩短锁 EX 后,已冻结者与未冻结者同一窗口自愈 |
| 某 zone 的 scene 配表版本漂移(灰度/回滚) | `PrepareBattleResponse.table_fingerprint` 不一致:`warn`(默认)记日志 + `match_table_fingerprint_mismatch_total` 照常开局;`enforce` 拒开局走 prepare_failed 同款补偿,与多数派不一致者出局,幸存者回队首(D14) | 指标可告警;`enforce` 下不产生"两套数值表"的对局 |
| Redis Cluster 故障切换丢票据/队列组合 | 票据(按玩家 slot)与队列(`{mq}` slot)分属两个 master,异步复制可各自丢最近写:队列丢票据在 → JoinQueue 用 `LPOS` 探测后补入队;票据丢队列在 → popGroup 校验票据缺失静默丢弃,玩家可重排 | 无 6h 卡死 |
| 滚动升级(旧 key 格式在途) | 旧 `match:queue:{mode}:{config}`(无 hash tag)不在注册集:matcher 启动及每 60s 在 SharedRedis `SCAN` 一次把旧队列成员搬进新队列;旧票据无 `queue_key`,CancelQueue 对新旧两个 key 各 `LREM` 一次 | 在途排队者不丢;升级窗口过后可删除迁移逻辑(§10) |
| Redis Cluster 某 master 故障切换 | go-redis 跟随 MOVED/ASK 重刷 slot 表;异步复制可能丢最近写:①队列与注册集同 slot 同 Lua,要丢一起丢;②matcher 锁丢失 → 两实例同时凑单,但 `LPOP` 在单 master 上原子,同一玩家不会被弹两次,最坏是一轮凑不满回队首 | 数据不脱契约;无双开战 |
| SharedRedis 故障 | JoinQueue 读锁失败按"有锁"处理(fail-closed,既有);gather `no_location` 失败走补偿 | 拒绝新排队,不产生错误对局 |
| etcd 失租(snowflake) | 既有:fence 发号器 → flush → 退出重启 | 不撞 id |
| 某 zone 的 scene 全挂 | 该 zone 玩家 gather `prepare_failed` → 肇事者出局删票、幸存者回队首(既有补偿矩阵) | 其他 zone 玩家继续匹配 |
| battle 池空 | `no_battle_node` → 补偿;告警指标 | 排队不丢 |
| 节点 gRPC 端口被占(如杀 battle 后立刻重拉,旧进程 50100 未释放) | **2026-09-04 前 fail-open**:带空 `grpc_endpoint` 注册,gate 循环 `grpc_endpoint is empty`、match 报 battle 池空、JoinQueue 超时;**现 fail-closed**(`node_allocator.cpp`):gRPC 端口不可用不发布、退回 TCP 端口、`AcquirePortWithRetry` 退避重试(预设端口等释放,扫描路径换下一对) | 不产生"活着但连不上"的节点;重拉前给旧进程 ≥5s 释放端口 |

---

## 6. 水平扩展模型与瓶颈

- **入口**:gate 在全 zone 的 match 实例间随机路由,实例无状态 → 加实例即扩容。
- **凑单**:每个 `(mode,config)` 队列一把锁,同一队列同时只有一个实例弹组,但弹组只是 `LPOP` 级操作(微秒级),gather(3–5 跳 RPC)在弹组实例的 goroutine 里并行,不占锁 → 凑单串行不是瓶颈。
- **单 slot**:`{mq}` 把所有队列压到一个 master。每次 JoinQueue 一条 Lua、matcher 每 500ms 每队列一次 `LLEN` + 若干 `LPOP`。按 1 万玩家/分钟入队算,单 master 负载 < 200 QPS,余量三个数量级;票据 / 挑战 / 观战按玩家分布,吃满集群分片。
- **snowflake**:worker id 17-bit 布局,由 etcd `/match` 前缀独立分配,实例数上限远高于实际需要。(2026-10-30 更正:battle_id 已迁到号段,match 不再申领 snowflake 槽位,上面故障表里「etcd 失租」一行也不再适用。见 [总体方案 §6.4](player-data-tidb-scaling-plan.md)。)

---

## 7. 部署形态

- **本地**:`deploy/docker-compose.yml` 新增 profile `redis-cluster`(6 节点 `redis:7.2`,`--cluster-announce-ip 127.0.0.1` 让宿主机进程能跟随 MOVED;init 容器 `redis-cli --cluster create --cluster-replicas 1`)。
  实现细节(2026-09-02 实测):六节点用 `network_mode: service:redis-cluster-0` 共享网络命名空间,端口 7000-7005/17000-17005 全挂在 redis-cluster-0 上 —— Docker Desktop for Windows 无 host 网络,独立网络下 announce 127.0.0.1 建群必败;共享命名空间让容器内与宿主机看到的 `127.0.0.1:700N` 一致。**只对宿主机进程有效**,容器内进程(未来容器化的 match)不能用这套 profile 直连。`go/match/etc/match_service.yaml` 提供注释掉的 `MatchRedis` 集群样例;`dev-start-zones` 每 zone 起一份 match(等价多实例),`go_services.ps1` 派生 `MetricsListenAddr` 端口。
- **K8s**:`manifests/infra/redis-match-cluster.yaml`(StatefulSet 6 副本 + headless Service + 建群 Job);`manifests/go-svc/match.yaml`(Deployment replicas 2,部署到 `mmorpg-infra`,全局池;ConfigMap 由 `k8s_deploy.ps1` 的 `$GoSvcCatalogue` 新条目生成,`MatchRedis.Host` 指向 `redis-match-cluster-{0..5}.redis-match-cluster.mmorpg-infra:6379`)。

---

## 8. 变更清单

**go/match**
- `internal/config/config.go`:`MatchRedis redis.RedisConf`(optional)、`MatchedTicketTTLSeconds`(default 30);删 ZoneId 错误注释。
- `internal/svc/servicecontext.go`:`MatchRedis` / `SharedRedis` 两句柄(缺省同源);保留 `Redis` 字段作为 `SharedRedis` 别名一版,避免外部引用断裂。
- `internal/logic/keys.go`:`{mq}` 三类 key、注册集 key、契约 key 分组注释。
- `internal/logic/queue.go`:票据加 `ZoneId`/`QueueKey`;`enqueueAtomic`(Lua);`matched` 短 TTL;`requeueFront` 恢复长 TTL。
- `internal/logic/joinqueuelogic.go`:读位置取 zone,缺失拒(`ErrNotInScene`);Lua 入队。
- `internal/logic/matcher.go`:注册集遍历替代 SCAN;空队列剔除;锁 key 同 slot;**battle 池为空则暂停凑单**
  (否则 gather 以 no_battle_node 秒败 → 回队首 → 500ms 后再弹的热循环,本地实测 battle 端口撞车未注册时同一对
  玩家被反复"凑单成功";告警限频 10s,`nobattle_guard_test.go`)。
- `internal/logic/cancelqueuelogic.go`:用票据 `QueueKey` 出队。
- `internal/logic/gather.go`:记录组内 zone 组成(日志 + `gather_zone_mix_total`);`PrepareBattleRequest.prepare_deadline_ms`(D13);收集 `PrepareBattleResponse.table_fingerprint`、`checkTableFingerprints` 按 `TableFingerprintMode` 比对并透传 `CreateBattleRequest.table_fingerprint`(D14,新 gather outcome `fingerprint_mismatch`);scene / battle 四个 gRPC 抽成包级函数变量 `prepareBattleFn` / `cancelBattlePrepareFn` / `createBattleFn` / `destroyBattleFn`,单测可 fake。
- `internal/config/config.go`:`TableFingerprintMode`(`off|warn|enforce`,默认 `warn`)。
- `internal/metrics/metrics.go`:`table_fingerprint_mismatch_total{mode}`。
- `internal/discovery/node_watcher.go`:`NodeWatcher.Upsert`(etcd PUT 落库路径抽出,测试直接灌节点)。
- `internal/logic/challengelogic.go`:双 key DEL 拆分。
- 所有契约 key 读取切到 `SharedRedis`;match 私有 key 切到 `MatchRedis`。
- `internal/metrics/metrics.go`:`gather_zone_mix_total`。
- `internal/constants`:`ErrNotInScene = 8`。
- 测试(miniredis):注册集 / Lua 入队 / 跨 zone 混编 / matched TTL 公式与 5v5 最坏耗时 / 票据 CAS(过期重排后旧 gather 写不脏)/ 回队首先 CAS 后入队(hook 注入交错)/ 弹出后取消者不进 gather / queue_depth 只由持锁者上报并归零 / 取消用 QueueKey 与旧 key 双 LREM / 旧队列迁移 / 挑战 DEL 拆分 / **hash slot 单测**(自实现 CRC16-XMODEM,断言 `{mq}` 三类 key 同 slot、票据/挑战/观战 key 不带 tag)/ **gather 真跑到 CreateBattle**(`gather_fingerprint_test.go`,fake 四个 gRPC):一致指纹透传 + `prepare_deadline_ms` = now + matched TTL 且短于 `deadline_ms`;warn 不一致 / 部分为空照常开局不透传并计数;enforce 不一致 → 不建局、已冻结者全解冻、肇事者删票、幸存者回队首;off 不比对不透传;多数派 / 肇事者选择。
- **升级说明**:先在同源存储上完成二进制升级并排空队列,再切 `MatchRedis` 到独立集群 —— 混跑窗口内旧票据留在 SharedRedis、新实例只读 MatchRedis,同一玩家两边状态不一致。
- **评分匹配(§11,2026-09-03)**:`internal/logic/rating.go`(评分存取 / 容差曲线 / Elo 入账 / 5v5 蛇形分队)、
  `internal/kafka/result_consumer.go`(`match-results` 消费者)、`keys.go`(`rank` / `rating` / `applied` key)、
  `queue.go`(入队 / 回队首 / 摘出 / 快照 Lua 同时维护 list 与 ZSET;票据 `rating` 字段)、`matcher.go`(锚点 + 容差
  弹组重写;剔除空队列顺手清镜像孤儿;旧队列迁移写镜像)、`joinqueuelogic.go`(读评分)、`cancelqueuelogic.go`
  (list+ZSET 原子出队)、`gather.go`(`teamAssignment`)、`config.go` / yaml(`RatingEnabled` / `ResultTopic*` /
  `RatingTolerance*`)、`metrics.go`(三个新指标)、`match_service.go`(消费者装配);测试 `rating_match_test.go`。

**部署与脚本**
- `deploy/docker-compose.yml`:`redis-cluster` profile。
- `deploy/k8s/manifests/infra/redis-match-cluster.yaml`、`deploy/k8s/manifests/go-svc/match.yaml`、`tools/scripts/k8s_deploy.ps1` 目录条目。
- `tools/scripts/go_services.ps1`:`MetricsListenAddr` 派生。
- `bin/etc/base_deploy_config.yaml` / `go/match/etc/match_service.yaml`:注释纠正 + 新配置项。

**robot**
- `battle-smoke` 增加 `cross_zone` 子模式:A 登 zone_a、B 登 zone_b,双双 `JoinQueue(1V1)`,断言同 `battle_id`,自动战斗到终局,输出 `CROSS_ZONE_MATCH_OK`。

**文档**
- 本文;`turn-based-battle-server.md` 新增 §16 指向本文并修订 §5.4/§6/§8;`PROGRESS.md` 追加条目。

---

## 9. 验证清单

1. `go/match`:`go build ./... && go vet ./... && go test ./...` 全绿;
2. 本地单库形态(不配 `MatchRedis`)行为与改前一致:`battle-smoke` 原模式 `BATTLE_SMOKE_OK`;
3. 本地集群形态:`docker compose --profile redis-cluster up` + `MatchRedis` 写种子并 `Cluster: true`(仓内 `go/match/etc/match_service.yaml` 就是这个形态),`dev-start-zones -Zones 1,2` 起两 zone(match 各一份 = 双实例),robot `battle-smoke` `cross_zone: true` 输出 `CROSS_ZONE_MATCH_OK`,match 日志可见 `zone_mix=cross`;
4. 容错:杀掉持锁的 match 实例,另一实例 10s 内接管凑单;杀掉 gather 中的实例,**未冻结**成员在组大小对应的 TTL 内可重新 JoinQueue,**已冻结**成员按 §5 受 `battle:lock` 窗口约束(默认 ≈5-6 分钟,既有 scene 契约);
5. 集群:`redis-cli --cluster check` 无 CROSSSLOT 错误日志;`match_queue_depth` 指标随入队变化(证明注册集生效)。

---

### 9.1 执行结果(2026-09-02,本机双 zone)

| 项 | 结果 |
|---|---|
| go/match 单测 | 35 个全绿(miniredis;`-race` 因 CGO_ENABLED=0 未跑);`shared/snowflakealloc` 集成测试 21/21(本地 etcd) |
| 单库形态跨区冒烟 | ✅ 11:49 `CROSS_ZONE_MATCH_OK`:A@zone1(gate 10000)+ B@zone2(gate 10010)→ zone1 唯一 match → 0.25s 凑单 → `zone_mix=cross` → 建局 71ms → 24 回合打完,同 battle_id 同结局 |
| Redis Cluster 形态 | ✅ 11:52 `CROSS_ZONE_MATCH_OK`;`MatchRedis` 六节点集群配置生效,票据落在集群(7000 主 / 7005 从),共享库零新键,`--cluster check` 全覆盖;`gather_zone_mix_total{cross}=1` |
| 故障切换(入口层) | ✅ 11:56 起 zone2 match(node 2)、杀 zone1 match:**两个 zone 的 gate 都把 JoinQueue 路由到 zone2 注册的 match**,凑单/建局 52ms(D11)。旧实例 etcd 键随 lease(60s)消失是切换检测时间 |
| 复跑暴露的既有缺陷 | ①上一局阵亡玩家(0 血)在离线结算登录补应用后未复活,带 0 血再入队 → 引擎开局即判负。修:结算阵亡即基础复活 + `PrepareBattle` 拒绝 0 血(`turn-based-battle-server.md` §15.4);②上一局 ready 票据(TTL 60s)拒绝"打完立刻再排" → 无 battle:lock 时 CAS 删票放行;③robot 把登录补推的上一局 `BattleEndS2C` 当新局结束 → 按 battle_id 过滤 |
| 连续复跑 ×2(修后) | ✅ 12:17 两次 `CROSS_ZONE_MATCH_OK`(18 / 8 回合,间隔 30s),双 match 实例(zone1 node 3 / zone2 node 4)均在线 |
| K8s 契约测试 | 26/26(`service_discovery_prefixes` 补齐后) |
| 二期(D13/D14/§11)运行时复验(2026-09-03 11:27,新版 scene/battle/gate + 双 match) | ✅ `CROSS_ZONE_MATCH_OK battle_id=64436612657872896 zone_a=1 zone_b=2` 21 回合(49s)。scene 两侧"备战冻结完成(deadline_ms/prepare_deadline_ms)"→ 开局 <1s "战斗确认 PREPARING->FIGHTING",battle 每 10s `BattleConfirmedEvent 周期补发` 被 scene 幂等忽略;z1/z2 四 scene + battle 指纹同为 `1fd045595a6c22488723ad7bea957a3c`,battle `mode=warn`;match 建 `match-results`(3 分区/7d)并消费,终局 `评分更新 1500→1484/1516`、`对局入账 rounds=21`,集群键 `match:rating:{pid}`(hash:rating/updated_at_ms/recent_battles/games)+ `match:rating:applied:{battle}` 幂等标记落在 MatchRedis(7000-7005),共享库零 match 键;败方结算复活满血。引擎单测 50/50(含演出数据 3 个) |
| K8s kind A 档实跑(2026-09-04) | ✅ kind mmorpg 上 infra-up 全 Ready:etcd/kafka/mysql/redis + redis-match-cluster 0..5(cluster create OK)+ match ×2(MatchRedis 集群 + 契约 key 单机 Redis 双存储配置生效、snowflake worker 0/1、自建 match-results、etcd 注册 zone/101);修 mysql.yaml binlog 目录进 datadir 的初始化拒启。B 档阻塞:go/db 的仓库外 replace(proto2mysql)进不了 build context;C++ 节点无 Linux 镜像(C 档) |

## 10. 非目标 / 后续

### 10.0 明确不在本轮:共享 Redis(SharedRedis)不切集群

七 agent 审计(2026-09-02)列出的下列 Cluster 阻塞项全部属于**其他服务在共享库上的用法**,双存储设计正是为了
绕开它们。在这些项修完之前,**共享库禁止切 Redis Cluster**(只有 MatchRedis 可以):

| 服务 | 阻塞项 |
|---|---|
| C++ scene | hiredis 裸连接无 MOVED/ASK;存盘 Lua 访问未声明的全局 key `dirty_keys_set`(`redis_client.h:18-22,461-475`)。(2026-10-20 更正:B0-2 已随 `e76f6f747` 删掉这项写入,两段存盘脚本 `kSaveLuaScript` / `kSaveIfGuardLuaScript` 现在只访问 KEYS[] 声明的键,未编译、待 Gemini 验证。本行剩下的阻塞是:无 MOVED/ASK,以及守卫脚本的两个键没有共同 hash tag)|
| player_locator | 8 个 Lua 把 per-player key 与全局租约容器原子绑定(CROSSSLOT);`claimExpiredLeasesScript` 脚本内拼 key |
| login | 排队/token 4 处跨 slot MULTI/EXEC;gate 排空查询跨 slot MGET |
| scene_manager | 场景生命周期 Lua 7 key/3N key 跨 slot |
| guild / friend | 非 0 号 DB(Cluster 只有 DB0);榜单重建跨 slot TxPipelined + RENAME;cache generation-CAS 2 key |
| db | Kafka 重试三队列 RPOPLPUSH 跨 slot |
| match(team 模块,2026-09-15 登记,[team-system.md](team-system.md) §C.5 / J-25) | **S_COMMIT**(唯一写脚本)一条 Lua 同时写 `team:rec:<tid>`、`team:<tid>`、全部增删成员的 `team:player:<pid>`、全部增删邀请的 `team:invite:<pid>`(跨 slot,CROSSSLOT);S_TOUCH(记录 + 投影 + 成员索引)、S_HEAL_ORPHAN(`team:player:<pid>` + `team:rec:<tid>`)、S_READ_MEMBERS 同样多 key。`team:<tid>` 是 C++ scene 既有契约 key 格式(不带花括号),集群化时要么全部改 hash tag 并同步改 scene,要么拆脚本并重新论证原子性 |
| 运维 | `FLUSHALL` 在 Cluster 只清一个节点(CLAUDE.md §6.2 压测口径要改)|

与跨 zone **匹配**无关但被审计顺带指出的既有问题(不在本轮):玩家实体跨 zone 迁移的 `ErrUnsafeCrossNodeHandoff`
门、`player:zone:{id}` home zone 无生产写入方、存盘按进程 zone 而非 home zone 路由、同 zone 多 scene 的
player_migrate 目标判据(`scene_info.guid` uint32)、SceneManager 部署粒度 zone/职责全局的错位。这些都在
"玩家搬家"链路上,快照战斗不经过它们。

> **状态说明(2026-09-20)**:上面这段列的是审计当时的既有问题,其中多项已被 [cross-zone-scene-travel.md](cross-zone-scene-travel.md) 阶段 1–3 改变(代码已进 main,尚未编译 / 测试),原文保留为历史:
> - `ErrUnsafeCrossNodeHandoff` 门 → 已被**换手门**取代:源 scene 为当前 `owner_epoch` 写出 `player:{id}:handoff` 落盘标记即放行,否则回可重试的 18(`ErrHandoffPending`);14 是历史码,不再发出(CZ-4)。
> - 存盘按进程 zone 路由 → 已改为 `GetDbTaskTopic(home_zone)`(CZ-2 / CZ-3);2026-10-30 起存盘直接提交 `player_store`,不再有这个 topic。
> - `player_migrate` 目标判据 → 随搬数据链在阶段 3 整条删除而消失(§11.3)。
> - `player:zone:{id}` 无生产写入方 → login 建角现在会调 `RegisterPlayerZone` 写入(`go/login/internal/logic/pkg/homezone`);该处归 login 会话维护,细节以其代码为准。
> - 「SceneManager 部署粒度错位」一项本次未重新核实。
> 本段的论点不变:这些都在"玩家换 zone"链路上,快照战斗不经过它们。

- 同 zone 优先 / 延迟加权匹配(用户明确不要);
- 客户端展示对手大区(需 `BattleActorState` 加 zone + C# regen);
- C++ 侧接 hiredis-cluster(本轮用双存储绕开;若未来 SharedRedis 也要集群化再做);
- gather 中实例崩溃时已冻结成员的 `battle:lock` 窗口 = `BattleMaxDurationSeconds`+60s(既有 scene 契约):**match 侧已落地 D13**(`PrepareBattleRequest.prepare_deadline_ms` = now + 本组 matched TTL);scene 在 PREPARING 态按它解冻并缩短锁 EX、CreateBattle 成功后由 battle 经 Kafka 通知 scene 升级为正式 deadline 属 scene / battle 侧工作;
- 旧队列迁移逻辑(`migrateLegacyQueues`,每 60s 对 SharedRedis `SCAN match:queue:*`)只服务升级窗口,下一版本删除;
  **2026-10-20 已删除**:项目未上线、没有存量旧格式队列,迁移代码、旧格式键的拼法与 CancelQueue 的旧键回落连同相关用例一并删掉,不再支持回滚到加 hash tag 之前的版本;
- battle 节点的 K8s 清单(本轮只补 match;battle 缺清单是既有状态);
- **配表版本一致性**:各 zone 的 scene 用本节点的表算快照、battle 用自己的六张表判定;灰度/回滚会让同一场
  战斗按不同数值表入场。**match 侧已落地 D14**(收集 `PrepareBattleResponse.table_fingerprint`,全员一致才透传
  `CreateBattleRequest.table_fingerprint`,`TableFingerprintMode` 决定不一致时告警还是拒开局);scene 侧算指纹、
  battle 侧与自身指纹核对属各自服务的工作;
- **多实例配置漂移**:`PveTeamSizeByConfigId` / `BattleMaxDurationSeconds` 各实例取本地 yaml,漂移会让同一队列
  按不同人数弹人(二期:凑满人数改查 DungeonTable,已在 §5.4 记为权威来源);
  (2026-10-09 更正:PVE 人数档队列的凑满人数来自队列 key,`PveTeamSizeByConfigId` 现在是人数**上限**。漂移的表现改为
  「上限较低的实例对超出的人数档不弹组、只告警」与「不填 `team_size` 的请求在不同实例落进不同人数档」;
  只有存量的不带人数段的 `PVE_TEAM` 队列仍是「按不同人数弹人」。见 pve-team-size-matching.md §3.2)
- **对局质量维度**:~~纯 FIFO 无 MMR/等级/战力~~ → **已落地评分匹配(§11,2026-09-03)**:Elo 评分 + 等待时间放宽的
  容差匹配 + 5v5 蛇形分队;等级 / 战力维度与跨 zone 新老区合流的平衡度仍不在本轮(产品决策;用户明确不设 zone 优先级)。

---

## 11. 评分匹配(MMR)+ 等待时间放宽(2026-09-03)

> 任务 B。§10 末条"对局质量维度:纯 FIFO 无 MMR"的落地。只改 `go/match/`;proto 侧
> `contracts/kafka.BattleResultEvent` 与 C++ battle 的 `match-results` 生产者已先行落地。

### 11.1 决策

| # | 决策 | 理由 |
|---|---|---|
| D16 | **评分存 MatchRedis 私有 key `match:rating:{player_id}`**(hash `rating/games/updated_at_ms`,无 TTL,默认 1500,按玩家 slot,不带 `{mq}`) | 评分是 match 的有界上下文数据,不是跨运行时契约;按玩家分布吃满集群分片。无 TTL 意味着**生产必须配独立 MatchRedis**(`allkeys-*` 淘汰会把评分当缓存淘汰,§4.2) |
| D17 | **结果回流走 Kafka `match-results`**(消费组 `match-rating`,key=battle_id,payload 直接是 `BattleResultEvent`),只对 PVP 队列模式(1V1 / 5V5)做 Elo:K=32,队伍用平均分算期望,平局 0.5,同队每人同一增量;PVE / 切磋忽略 | battle 零持久化,结果只在结算时刻存在一次;Kafka 是仓库既有的节点间回流通道。切磋是点名局、PVE 对手是怪物,计分没有意义 |
| D18 | **幂等 = 每局 `match:rating:applied:{battle_id}` SETNX(TTL 7d),标记先于写分** | Kafka at-least-once(rebalance / 提交前崩溃)会重投;标记后崩溃丢一局的分(at-most-once)比同一局算两次可接受 —— 评分是软数据 |
| D19 | **队列在 list 之外增加同 slot 的评分镜像 ZSET `match:{mq}:rank:{mode}:{config}`**,每条改 list 的 Lua 同时改 ZSET(§11.3);评分在 JoinQueue 时读出记进票据并作为 ARGV 传入 | list 表达等待序、ZSET 表达评分,两者同 slot 才能一条 Lua 原子维护;评分 key 不同 slot,Lua 里不能 GET |
| D20 | **锚点 + 容差**:锚点按等待序逐个尝试(队首优先),容差 `tol = min(Max, Base + floor(wait/StepSeconds) × StepDelta)`(默认 100 / 5s / 100 / 1000),候选按与锚点分差就近、同分按等待先后取 `required-1` 个;候选不足锚点继续等,**队列不动**;PVE_TEAM 不看评分(tol=∞,纯等待序) | `Base=100` 而不是 0:两个零历史新号(都 1500)第一轮就互配;上限 1000 保证 45s 后几乎一定能配,不做无限等待。队首凑不到时**不阻塞后面的锚点**(见 §11.4 偏离说明) |
| D21 | **5v5 按评分蛇形分队**:降序排后 0/1/1/0/0/1/1/0/0/1,同分按弹出序稳定 | 等差评分下两队总分只差一个步长(7800/7700),"前 5 后 5"是 8500/7000;`teamIndexFor` 的 5v5 分支保留为无评分语义,生产路径走 `teamAssignment` |
| D22 | `RatingEnabled` 只控制 Kafka 消费(评分更新);评分镜像与容差匹配常开 | 关闭后全员 1500,容差匹配自然退化为等待序;随时可开,不需要迁移 |

### 11.2 Redis 键(补 §4.1)

| key | 类型 | slot | 写者 / 读者 |
|---|---|---|---|
| `match:{mq}:rank:<mode>:<config>` | zset(member=player_id,score=rating) | `{mq}` | 入队 / 回队首 / 取消 / 剔除 / 弹组 Lua;matcher 快照 Lua 读 |
| `match:rating:<player_id>` | hash `rating/games/updated_at_ms`,无 TTL | 按玩家 | Kafka 消费者写(`ratingApplyScript`);JoinQueue / 5v5 分队 / 旧队列迁移读 |
| `match:rating:applied:<battle_id>` | string(值=实例 uuid),TTL 7d | 按对局 | Kafka 消费者 SETNX |
| `match:ticket:<player_id>` | 新增字段 `rating`(入队时评分) | 按玩家 | 回队首按它 ZADD;日志 |

`rankKeyForQueue(queueKey)` 只把队列 key 倒数第三段 `queue` 换成 `rank`,前缀(含 hash tag)原样保留,票据里任何形态的
`queue_key` 都能推出同 slot 的镜像 key(`keys_test.go` 用自实现 CRC16 钉死)。旧格式 key(无 tag)推出的镜像 key 与之
**不同 slot**,所以取消旧 key 只做单 key `LREM`,不进 Lua(旧 list 从未有过镜像)。

### 11.3 Lua(全部 KEYS 同 `{mq}` slot)

| 脚本 | KEYS / ARGV | 语义 |
|---|---|---|
| `enqueueScript` | `[index, queue, rank]` / `[queueKey, pid, rating]` | `SADD` + `ZADD rank rating pid` + `RPUSH` |
| `requeueScript` | `[index, queue, rank]` / `[queueKey, pid, rating]` | `SADD` + `ZADD`(原评分)+ `LPUSH`(回队首 / 旧队列迁移) |
| `removeQueueMembersScript` | `[queue, rank]` / `[pid...]` | 逐个 `LREM 0`(同一玩家重复项一并清)+ `ZREM`,返回**实际从 list 摘出**的成员(取消出队 / 无效成员剔除 / 弹组摘出共用) |
| `queueSnapshotScript` | `[queue, rank]` / `[limit]` | `LRANGE 0 limit-1` + 每人 `ZSCORE`,返回 `[pid, score, ...]`(镜像缺失 score 为空串) |
| `pruneQueueScript` | `[index, queue, rank]` / `[queueKey]` | `LLEN==0 && !EXISTS queue` 时:`ZCARD>0` 先 `DEL rank`(镜像孤儿,list 是权威)再 `SREM` |

不变量:**list 成员集 == ZSET 成员集**(重复项除外:list 允许同一玩家两份,ZSET 天然一份;弹组 `LREM 0` 一次清完)。
每个用例末尾 `assertQueueMirrorConsistent` 断言 `ZCARD==LLEN` 且成员集合相同。

### 11.4 弹组算法(`popGroup`,持锁实例)

```
snapshot = queueSnapshotScript(queue, rank, 256)           // 等待序前缀 + 评分
for anchor in snapshot(按等待序, 最多 32 个):
    校验 anchor(票据 queued / 无 battle:lock;无效者当场 removeQueueMembers,继续)
    镜像缺失 → 按票据 rating ZADD 补写(滚动升级窗口内旧实例只写 list)
    tol = PVP ? ratingToleranceFor(anchor 已等秒数) : ∞
    cands = snapshot 里 anchor 之后、去重、|rating-anchor| <= tol 的成员
            PVP 按 |分差| 升序、同分按等待先后;PVE 纯等待序
    逐个校验 cands 取 required-1 个(无效者摘掉继续)
    不足 → 该锚点继续等(队列不动),换下一个锚点
    removed = removeQueueMembersScript(anchor + cands)      // 一条 Lua 原子摘出
    len(removed) < required(校验与摘出之间被 CancelQueue 摘走)→ 已摘出者 LPUSH 回队首,本轮不弹
    观测 wait_seconds / group_rating_spread;返回 members + 各自 ticket id
```

校验失败 / 摘出前的任何失败都**不需要回滚**(队列没动);Redis 抖动直接结束本轮。票据 CAS(`setTicketMatched`)、
弹出后取消者出局、凑不满回队首等 D5 逻辑不变。

**与任务描述的偏离(有意)**:任务写"锚点 = 队首",本实现是"锚点按等待序逐个尝试、队首优先":队首 A(1500)与
后面的 B/C(1800/1820)超容差时,B 作为锚点与 C 成组,A 继续等自己的容差放宽。纯队首锚点会让一个高分/低分孤点把
整条队列卡到他的容差放到 1000(45s),对后面本可互配的人是无谓等待。先到者仍然先挑(`TestHeadAnchorDoesNotBlockLaterAnchors`)。

容差曲线(默认;`RatingTolerance*` 可配,0 按默认):

| 已等 | 0-4s | 5-9s | 10-14s | 20-24s | 30-34s | >=45s |
|---|---|---|---|---|---|---|
| tol | ±100 | ±200 | ±300 | ±500 | ±700 | ±1000 |

### 11.5 结果回流(`internal/kafka/result_consumer.go` + `logic.ApplyBattleResult`)

- 启动:`RatingEnabled` 时 `kafkautil.EnsureTopics(match-results, partitions=ResultTopicPartitions, retention 7d)`
  (分区数是不可变契约,与 broker 不一致启动即失败),kafka-go `Reader{GroupID: match-rating, StartOffset: First,
  CommitInterval: 0}`;消费者不 import `internal/logic`(`svc → kafka → logic → svc` 会成环),入账逻辑由 `match_service.go` 以回调注入。
- 每条(2026-11-05 按现行代码改写,r2-kc#1):生产路径由共享的消费组 owner `kafkautil.BoundConsumerGroup` 驱动,
  先归档完整结算来源、再入账,两步都有 SQL 收据、幂等;一次回调内最多 3 次(1s 退避,写闸冻结不占次数),
  仍失败或解码失败都**不提交、不跳过**:owner 按 1s 起翻倍、封顶 30s 的退避原地重试同一条,再均衡时交还 Kafka 由新属主重投;
  成功后逐条同步提交。owner 只在不变量破坏、提交点越过保留期、保留期删掉了没处理的记录,或维护排空收尾核不到交还记录的结局时才 HOLD
  停止取新(日志「[rating] result consumer HOLD」),见 [kafka-bound-consumer-group.md](kafka-bound-consumer-group.md)。
  本组**不开死信**(§13.4 负责人 2026-11-06 决定):毒丸(解码失败、原字节冲突)会让所在分区停在那一条,
  靠 lag 告警(`deploy/k8s/match-result-consumer-alerts.yaml`)发现、人工处置。2026-11-12 起只有 owner 这一条消费路径:
  缺 RelayAdmission / BindOwner 拒启,原来那条不进关停 join 的自建 reader 循环已删除。
- `ApplyBattleResult`:非 PVP 队列模式 / outcome 非 A 胜、B 胜、平局 / 队伍不是恰好两支非空 → `ignored`(不写标记);
  `SETNX applied` 失败 → `duplicate`;否则读全员评分、按队伍平均分算 `E_A`,`Δ_A = 32 × (S_A − E_A)`,`Δ_B = −Δ_A`,
  逐人 `ratingApplyScript`(rating / games+1 / updated_at_ms)。评分下限 0。
- C++ 侧契约:`battle_room_manager.cpp` 只在真实打完的局发,`winner_team_index` 0/1 与 `CreateBattle` 的 `TeamIndex` 同口径;
  DestroyBattle / AbortAllRooms 作废路径不发。

### 11.6 可观测

| 指标 | 类型 | 说明 |
|---|---|---|
| `match_rating_update_total{mode,outcome}` | counter | `applied` / `duplicate` / `ignored` / `error` / `decode_error` |
| `match_result_consumer_lag_messages` / `_lag_max_partition_messages` / `_retention_gap_messages` | gauge | 结果消费组在 broker 上的合计积压 / 单分区最大积压 / 保留期已删掉的未消费条数(进程内探针每 30s,各副本报同一个数,取 max;2026-11-05) |
| `match_result_consumer_lag_probe_total{result}` | counter | 探针结局 `ok` / `error`(按实例看失明) |
| `match_group_rating_spread{mode}` | histogram | 凑组时组内最高分−最低分(PVP 队列模式);分布右移 = 容差放宽太快或某段位人太少 |
| `match_wait_seconds{mode}` | histogram | 凑组时锚点已等秒数;回答"评分匹配让人多等了多久" |

日志:入队带 `rating=`;成组带 `anchor / wait / tol / spread / ratings`;5v5 分队带每人 `rating@team`;
入账带 `avgA / avgB / deltaA`。

### 11.7 配置(`etc/match_service.yaml`)

`RatingEnabled`(true)/ `ResultTopic`(match-results)/ `ResultTopicPartitions`(3)/ `ResultConsumerGroup`(match-rating)/
`RatingToleranceBase`(100)/ `RatingToleranceStepSeconds`(5)/ `RatingToleranceStepDelta`(100)/ `RatingToleranceMax`(1000)。
Kafka 地址复用既有 `Kafka.Brokers`(任务描述里的 `KafkaBrokers`)。

### 11.8 单测(miniredis,`rating_match_test.go`,12 个;全部 53 个绿)

容差曲线 / 两个新号立即互配(票据与镜像都记 1500)/ 分差 300 起始不配、锚点等 9s 仍不配、10s 配上(队列全程不动)/
容差内候选按分差就近(1500 vs 1520、1700 取 1520)/ 队首凑不到不阻塞后面的锚点 / PVE 组队分差 2000 按等待序立即成组 /
list 与 ZSET 在入队、取消、弹出、回队首(写回原评分)、剔除无效成员、重复项、孤儿镜像剔除后始终一致 / 旧队列迁移写镜像
(有记录 1700、无记录 1500)+ 镜像缺失成员由 matcher 补写后成组 / Elo:胜 +16 / 负 −16、重复投递不入账、平局按期望、
B 胜、PVE / 未结束 / 空队伍忽略不写标记不计局数、`applied` TTL 7d、计数器按 outcome / 5v5 队伍平均分 / 蛇形分队纯函数
(等差、乱序、同分)/ gather 真跑到 CreateBattle 快照 `TeamIndex` 按蛇形且每队 5 人。

现有 4 处"FIFO 弹出序"断言改为"同评分(全员默认 1500)仍按等待时间先后弹出"(`ticket_cas_test.go` 5v5 十人、
`review_fix_test.go` 去重 / 取消后成组 / 迁移后成组、`gather_fingerprint_test.go` popMatchedPair);`keys_test.go` 把
`rank` key、五条 Lua 的 KEYS 列表钉进同 slot 断言,评分 key 钉进"无 hash tag、按玩家分布"断言。

### 11.9 升级说明

1. **存储**:评分 key 无 TTL,切独立 MatchRedis(`noeviction`)后再开 `RatingEnabled`;单库形态下 `allkeys-lfu` 可能把评分淘汰回 1500(不致错,只是分丢)。
2. **滚动升级**:旧实例只写 list 不写 ZSET,新 matcher 对镜像缺失的成员按票据评分(旧票据无该字段 → 1500)补写 ZADD,
   两边混跑期间凑组照常;`migrateLegacyQueues` 搬旧格式队列时也写镜像。**不需要排空队列**。
   **2026-10-20 更正**:`migrateLegacyQueues` 已删除,"搬旧格式队列时也写镜像"一句作废;matcher 对镜像缺失成员的补写仍在,原先挂在迁移用例后半段的断言改为单列的 `TestMatcherBackfillsMissingRankMirror`。§11.8 列的 `review_fix_test.go`「迁移后成组」用例同批删除。
3. **Kafka**:`match-results` 分区数一旦创建不可改(`EnsureTopics` 契约);改分区要换 topic 名,并同步 match 的 `ResultTopic` 与 guild 的 `TrialResult.Topic`(生产者是 match 的终局发件箱,battle 不再直接发,C++ 已没有 `kMatchResultsTopic`)。
4. **回滚**:回退到无评分版本后 ZSET 成为无人维护的孤儿 —— 旧 `pruneQueueScript` 不删它,需手工 `DEL match:{mq}:rank:*`(2026-10-09 起还有人数档的 `match:{mq}:size*:rank:*`);
   评分 hash 与 applied 标记留着无害。

### 11.10 非目标 / 后续

- 评分不进客户端协议(`GetQueueStatus` 不回评分,`EstimatedWaitSeconds` 仍为 0);段位 / 赛季 / 衰减不在本轮;
- 预组队(`party_member_ids`)仍一期忽略,队伍评分聚合等预组队接入时再定;
- 3v3 未开放;开放时 `isRatedMode` 加一项、`assignBalancedTeams` 直接复用;
- 队列快照上限 256 / 锚点尝试上限 32 是常量,深度超过时后段成员等前段弹走后自然进入前缀;若某队列真的积压到这个量级,先看 `match_queue_depth` 再调常量。

## 12. 全球同服与区域优先策略（2026-10-15，用户确认的待实现契约）

全球同服表示全球玩家可以共享身份与组队关系并参与同一玩法的匹配规则；按延迟分池是一种调度策略。用户确认选择区域内优先、等待后跨区域兜底，完整决定与范围见 xuanming-port-decisions-20260910.md D-16。此节覆盖旧文档中可能被理解为始终只用一个无地域限制全局队列的口径；不提前宣称下述能力已接线。

| 阶段 | 必须保持的契约 | 验收场景 |
|---|---|---|
| 探测与组队 | 按每位玩家到候选机房的实测延迟判断；校验探测时效/可信性，不能只按队长或玩家ID路由；预组队作为整体 | 队长低延迟而队员超限、跨区队伍、缺失/过期探测 |
| 本区候选 | 同玩法与人数档内优先选择共同低延迟机房；保留现有公平性、取消、人数和版本规则 | 本区人数足够不无故扩区；本区后续有效票据不被队首永久阻塞 |
| 等待扩展 | 从最初入队时间按配置逐步扩大地域/评分窗口；跨区仍逐成员守延迟上限；候选扫描有界 | 冷门/高段位等待后可成局；重试不重置等待时长；超延迟组合仍拒绝 |
| 原子成局 | 校验票据代次、队伍版本及全成员状态；同一玩家最多拥有一场有效成局；失租写者失败关闭 | 取消与成局并发、双实例争抢、旧leader继续运行、重复提交 |
| 实际放置 | 选择的候选机房进入分配请求与执行端验证；分配失败/结果未知有稳定幂等键和恢复入口 | 机房无容量、响应丢失、迟到成功、重试/切换不重复开局 |
| 客户端与两版 | 探测、状态、取消、重接和错误语义贯通独立客户端及两版服务 | 多地域预组队端到端、重接补拉、跨版本接缝验证 |

原仓静态对比：services/matchmaking/matchmaker/internal/biz/match.go 的 formMatchesInPool 已有同区优先和超时溢出；ticketRegion 依队长逻辑归属，不能当成物理 RTT。battlePlacement 结果当前仅记录日志（:2689），分配协议闭环未完成。其单写者/租约/全局队列布局也需结合真实分片键审查，算法存在不能证明多地域接线或故障安全。

本仓现有跨 zone 快照战斗、票据 CAS、Redis hash tag、双存储和会话/资产防护继续保留；本次不迁移被排除的 scene_manager。机房放置所需最小接口适配须与已有 battle 池责任边界一致，不能借匹配重写场景管理。等待、成局、逐成员延迟、扩区比例与依赖故障须留低基数指标和同口径压测证据，player_id 不作指标 label。当前尚无该策略的地域端到端或 2000 万 CCU 验收证据。

## 13. 全球权威成局与未知结果恢复（2026-10-16）

本节为第 12 节的实现补充，覆盖第 1～11 节 Redis 票据/成局作为生产权威的旧口径。2026-10-30 起 `GlobalMatch.Enabled` 与 Redis 队列、票据已删除（未编译，待 Gemini 验证），开发与生产同一份代码，都连接同一逻辑 SQL 库（TiDB，或 `Backend: mysql` 的 MySQL 主库，见 `player-data-tidb-scaling-plan.md` §5.4）。故障时拒绝新提交并查询原意图，不回落 Redis 建票/随机机房。队伍名单、邀请展示、在线位置继续使用既有服务；成局票据、全员占用、原业务意图、执行目标和创建请求以 SQL 为权威。

### 13.1 逐成员延迟与调度

客户端取得绑定玩家、连接代次、机房与过期时间的签名探测计划，直连 battle 探测端执行三次随机挑战/回显。battle 按服务端单调时钟测 RTT，签名完整回执；客户端提交原回执，不提供自报延迟。match 校验签名域、连接绑定、机房唯一性、样本数和有效期。逻辑 zone 不能代替物理机房。

排队先选择全体成员共同合格的本区候选；只有全体成员从最初入队时刻达到 `CrossRegionWaitSeconds` 后才允许跨区候选，每个成员仍受 `HardLatencyMs` 硬上限约束。默认分别为 30 秒、180 毫秒，配置值是策略而非容量证明。预组队不拆开；候选采用有界分页游标。重试保留原票号、入队时间和等待窗口。指定整队、活动和点名切磋已有完整名单，直接选择全员可达的共同机房；这些入口不会假造一个排队成功的 Redis 票据。

2026-10-20 提交点补修：候选扫描之后可能等待玩家行锁，两版必须在持锁成局事务中以数据库时间重新检查整张票据的 `expires_ms`，不能只检查所选机房的回执。一份 profile 的到期时间取全部回执的最早到期值，所选机房回执仍有效不代表整张票仍有效。Go `claimTx` 补齐此项，Java 原有等价校验；两版新增确定性真 TiDB 回归，在扫描原票后把其中一票置为已到期，断言全组均未占用且未创建 formation。本次未执行构建或真库回归，不能把用例存在当作通过证据；当前宿主资源与串行门禁不满足。

### 13.2 原请求与提交点

- 排队与一人档：客户端发包前将完整 Join 请求原子写入本机单槽，再使用完整规范 UUID 的两段 uint64 作为 SQL 意图主键。重复请求回原票，不能因为旧票已结束而生成新票。未知 Join 的 `NOT_QUEUED` 不能证明没有迟到写入；Cancel 携带原 UUID，在与 Join 相同玩家行锁事务内写永久撤销墓碑。客户端必须查询到 `request_cancelled=true` 且不在队列后才放弃原请求。
- 整队：`StartTeamMatch.request_id` 为发起端落盘的稳定 UUID。源队伍开战 CAS 后，在成功回包前，将原始请求与全员 SQL 占用作为持久原件 `team_launch` 一次事务提交（补位与 PVP 在同一事务进队列，满员 PVE 随后沿原件成局）；GetMyTeam 携原 UUID 补拉 `TeamMatchIntent`，StartTeamMatch 回包也带它。空/非法 UUID 明确拒绝，不能按旧客户端空请求号假成功。后台布尔 gather 结果不构成未知成局失败的证据。
  - 回执口径（`proto/team/team.proto` 的 `TeamMatchIntent.state`）：带 battle_id 时取原 formation 的状态，4/5 才清源开战锁并推送最终结果，1～3 保留原意图；不带 battle_id 时取整队原件的状态，2 已入队、5 未成局即关闭（含 CancelQueue 在首次提交前立下的原 UUID 墓碑）都是确定结论，1 待提交保留原意图。
  - 6 表示原件属于角色此前的归属：会话已按护栏核对为角色现主人，原件却记着过户前的主人。现主人不能恢复它，StartTeamMatch 沿它重发按业务拒绝（`kInvalidParameter`）并带同一回执，客户端据此释放本机原意图。会话本身已不归角色现主人时不给这个结论，仍按原会话失效处理。
  - 查不到原件时不带回执，查询失败回故障，两种情况客户端都保留原意图。客户端只在恢复查询或重发原请求时显示「原……」确认用语，首发请求的回包沿用开战提示。2026-11-19 起按此口径（未编译、未测试，待 Gemini 验证；Java 待做）。
- 活动：原持久 guild lobby_id 作为 `StartActivityBattle.request_id`，同 guild/同 lobby 重试返回原 formation；不能在后台才发号建票。
- 切磋：原 challenge_id 与应战者组成稳定业务键，同一 SQL 决策锁中争抢接受/拒绝。接受包含全员占用和成局，拒绝写永久决策墓碑；迟到另一决定不能反转。邀请 Redis 投影在 SQL 决定之后清理，投影故障不能改写 SQL 结局。
- 角色换主人之后的本机原请求（2026-11-19，未生成、未编译、未测试，待 Gemini 验证；Java 待做）：过户、删角之前护栏要求这名角色在各参与域的在途操作全部了结（`authority.RoleFencePending` 是 match 的那一份），所以换主人之前留在设备上的待确认记录都已作废，新主人既不该恢复也不该重发。分两层保证：
  - 客户端：受理的 `EnterGameResponse.owner_revision` 把角色的归属修订号交给客户端（与角色编号同时记下）。本机待确认记录（单人排队、整队开局、组队操作、活动领奖、装备打造、材料选择、帮会经济、商城）在首行记写入时的修订号；记录与当前修订号都已知且不同，就按不存在处理：不恢复、不重发、不占槽位。任一方未知（旧服务端、沿用上一发在途进场而没拿到应答、旧格式文件）时照旧保留，宁可退回原行为，也不把本人的记录藏起来。
  - 服务端：客户端判断不了时（修订号未知、旧客户端），match 的恢复入口对「原件属于前主人」给确定结论，不当故障回：整队开局回 `TeamMatchIntent.state=6`；排队查询回 `request_cancelled=true`（`authority.QueueRequestClosed`），撤销回成功且原件不动（`authority.CancelIntent`、CancelQueue）。会话本身已不归角色现主人时不给这些结论，仍按原会话失效处理。组队操作的回执本来就按业务拒绝回（`errTeamIntentConflict` → `kInvalidParameter`），客户端收到即作废记录。

上述直接入口的规范原始请求保留在 `match_direct_intent.payload`（Java 为 native 同义表），重复键但不同参数拒绝。SQL 多行锁按玩家 ID 排序；任何成员已被占用时整组回滚。成功回包先于后台执行只表示同一 formation 已提交，不表示 battle 已完成创建。

### 13.3 多副本恢复、租约与执行端围栏

`match_formation.retry_at_ms`（Java `retry_ms`）同时承载工作租约的代次与到期时间。各副本通过 SQL 行锁领取 120 秒工作代次；Prepared、SaveIntent、Unknown、Finish 均复核同代次且尚未到期。Unknown 不提前释放原租约；到期接管的原 state=1 只恢复/中止原操作，不再次备战。不是仅靠进程内 running 集合或随机 operation 去重。

冻结 RPC 前先持久精确 scene 端点。PrepareBattle 与 CreateBattle 准入期限不晚于原工作租约截止减 1 秒；scene 在入口和冻结提交点拒过期备战，Java 异步写锁回来后也复核。battle 在插房之前完成确定性原请求序列化并复核准入期限。跨进程绝对期限依赖数据库和节点时钟偏差小于这 1 秒保护间隔，部署必须监控校时与偏差；它不等于已完成跨洲时钟/分区故障演练。

创建意图持久完整 seed、快照、物理机房、battle_id、operation UUID、node instance 和端点。恢复只查询/重发这份原请求。执行端实例不符、内容不同、原准入已过期或已撤销墓碑均拒绝。恢复撤销使用 `DestroyBattle.reason=global_match_abort_if_absent`：在 battle 逻辑线程内仅对尚无房间的精确原操作立墓碑；已经存在的同操作房间保持原成功结局。match 随后查询到 ABORTED 才取消已记录冻结、回队或结束票据；PRESENT 按成功恢复，UNKNOWN 保留。这个条件避免旧 worker 在暂停后误杀另一副本已经建成的同一房间。

**2026-10-22 修复（第一轮审计 §2.5 social-match-battle#0：Battle 实例重启或被替换后票据永久卡住）。** 上一段"查询到 ABORTED 才释放"只适用于已持久 Create 原件的成局。原件持久之前（领租约、备战、探测目标能力阶段）目标实例一旦消失、拨号或查询失败、或同端点换成新 UUID（目标 UUID 不符时 Battle 空回包），就永远拿不到 ABORTED，state 2 票据无出口；已持久原件的成局虽有同日 `RecoverExpiredOutcomes` 的到期 SQL ABORT，但每轮恢复或重放开局都会重新领租约、把 `retry_at_ms` 推后 120 秒，到期 ABORT 要求租约已过期，于是被一直推迟。修法分两条，都只认 SQL 正面证据：

- **无原件**：Create 只在同一租约下 `SaveSupportedIntent` 提交成功、发送前 `CheckWork` 仍有效之后才发出；租约被接管后旧 worker 的写入与发送都会被拒。所以本代租约下没有原件（`Store.CreateIntentPersisted` 返回 false）就证明原 operation 从未、也不会再建房，`globalDestroy` 不再等目标 Battle 应答，直接走 `globalAbortPrepared → Finish(false)` 解冻并回队或结束原票；`Finish` 在行锁内复核同一租约且仍无原件，多副本只有持租者能提交。
- **有原件**：一次查询超时、拨号失败或实例消失只记 UNKNOWN，截止前绝不释放（Create 可能在途，提前释放会让同一玩家进两局）。唯一的例外是正面证明：原件准入期限加时钟余量已过、原实例对原操作立了拒收墓碑并回 ABORTED，2026-11-05 起据此提前 ABORT（见下文「2026-11-05 修复」第 7 条）。截止后 `AcquireWork` 回 `ErrAwaitingExpiredOutcome`，`Pending` 也不再列出（2026-11-06 起不分终局协议），原租约最多 120 秒后到期，由 `RecoverExpiredOutcomes` 在原 P→formation 锁内争唯一 SQL ABORT（`match_battle_completion` 主键保证只有一份）；2026-11-06 起作废之前先向原执行实例取证，原实例仍持有房间就等它提交，最多等到硬上限（见下文「2026-11-06 修复：截止作废先取证」）；迟到的 COMPLETE 只能读到 ABORT。

不采用"注册中心里目标 UUID 消失超过宽限期"作证据：etcd 租约到期不等于进程已死（分区时旧进程可能仍在跑这局），同端点出现新 UUID 也只说明端点被复用；两者都不能排除旧进程迟到提交。释放后玩家冻结与 `battle:lock` 仍按原路径解除：发房前收尾逐人 `CancelBattlePrepare`，失败时 scene 按备战期限兜底；到期 ABORT 不调用解冻，scene reaper 按备战期限（未确认开局）或同一权威截止（已确认开局）自行解除。Battle 侧不需要改：`QueryBattleCreation` 对不符的目标 UUID 空回包，match 按 UNKNOWN 处理即是 fail-closed。第一轮 §4 第 11 条（已打完的战斗被恢复误判为未建成、票据回队）已由同日「已开局后丢失终局的恢复接缝」覆盖：v1 房间先取得 COMPLETE 再删房，`Finish(false)` 拒绝有原件的失败收尾，本修复没有改那条路径。回归在 `go/match/internal/authority/formation_recovery_exit_test.go`（真 TiDB）；未编译、未测试，待 Gemini 验证。Java 版同类入口（`GlobalMatchService.abort` 无原件时同样要求固定执行端回 ABORTED）待做。

**2026-10-22 修复（评审补，social-match-battle#0 评审意见；Go，未编译、未测试，待 Gemini 验证）。**

- **回归测试补到 logic 层**：上段的 Store 层用例只证明了 `CreateIntentPersisted` 与 `Finish(false)` 的既有前提（`Finish(false)` 无原件时修复前就能成功，`AcquireWork` 本来就互斥），把 `globalDestroy` 改回旧代码它们照样全绿。`globalDestroy` 的依赖收窄成接口 `formationDestroyAuthority`（`CreateIntentPersisted` / `RecordBattleAdopted` / `Finish`，生产实现仍是 `*authority.Store`），`go/match/internal/logic/global_destroy_test.go` 用替身直接调生产函数，目标端点指向不监听的 `127.0.0.1:1`，不起 TiDB、不起 Battle：
  - 无原件必须返回 true，且不调用任何提交。改回旧代码会去拨号，`DestroyBattle` 失败返回 false，用例转红；
  - 有原件、目标不可达返回 false（fail-closed）；租约失效或读取失败返回 false。
- **计数挪到提交之后**：`global_flow_total{stage="abort",outcome="no_create_intent"}` 原在 `globalDestroy` 判定时就计，之后租约变化、`CheckWork` 或 `Finish(false)` 失败都没有释放，值班会把「尝试」读成「已释放」。改为在 `globalAbortPrepared` 的 `Finish(false)` 返回后计：成功 `no_create_intent_released`（同时打 Info 日志），失败 `no_create_intent_unconfirmed`。`no_create_intent` 这个取值不再出现。
- **被门禁挡住、进不了到期恢复的成局要有信号**：`AcquireWork` 的门禁只看「v1 + 有原件 + 已过截止」，`RecoverExpiredOutcomes` 还要求完整的 `recoverableOutcomeShapeSQL`（能力证据齐全、`preflight_instance_id = target_instance_id`、operation / target 非空、`(adopted_outcome_observed, adopted_outcome_protocol_version)` 为 (0,0) 或 (1,1)）。形状不合格的成局过截止后领不到租约、不进 Pending、也不会被到期恢复选中，票据静默停在 state 2/3。修复前同样没有出口，但每 120 秒的租约轮回至少会出 `recover/unknown` 计数。现在每个 match 副本每分钟跑一次只读巡检（`logic/global_expired_audit.go` → `Store.CountStrandedExpiredFormations`），不为 0 就计 `global_flow_total{stage="recover",outcome="expired_unrecoverable"}` 并打 ERROR，只带数量，不带 battle_id。Battle 明确采用旧协议（adopted 为 (1,0)）的成局按设计保持 UNKNOWN，同样落在这一类。2026-12-25 起有告警 `MatchFormationsStranded`（`deploy/k8s/match-alerts.yaml`，存量不为 0 持续 10 分钟就报）。
  - 值班查询：`sum(increase(match_global_flow_total{stage="recover",outcome="expired_unrecoverable"}[10m])) > 0`（各副本各自计数，用 sum）。
  - 处置（2026-11-05 起）：用人工处置工具 `go/match/cmd/formationfix`，步骤见 [运维手册](../ops/match-formation-manual-abort-runbook.md)。`formationfix list` 列出已过截止加宽限、仍停在 state 2/3/4 的成局，逐局给出分类与第一项不通过的原件核对（原因码），state 4 与 original_mismatch 也在内，补上这个巡检的盲区；`show` 核对单局；`abort` 在锁内复核后经截止裁决同一个事务入口写 `source_kind=MANUAL_ABORT` 的 ABORT（见下文「2026-11-05 修复：永久 UNKNOWN 成局的人工处置工具」）。形状不合格说明原件或能力证据有问题，不会自动作废：这一局可能已经打完。处置前先到目标 Battle 实例确认房间与结果；仍不得手改 `match_formation` / `match_authority_ticket` / `match_battle_completion` 伪造终局，工具是唯一合规出口。
  - 回归：`authority/formation_recovery_exit_test.go` 的 `TestFormationExitTiDBStrandedExpiredFormationsAreCounted`（真 TiDB）。
- **残余**：
  - 形状合格、但 Create 正文与成局字段对不上（`supportedOutcomeOriginal` 失败）的成局：2026-10-30 起 `RecoverExpiredOutcome` 每次访问计 `global_flow_total{stage="recover",outcome="original_mismatch"}` 并打 ERROR；2026-11-05 起 `SaveSupportedIntent` 落库前在锁内跑同一判据，这类原件不再能落库（见下文「2026-11-05 修复」第 1 条）。剩下的只有数据损坏、手改或修复前落库的行，没有自动出口，由人工处置工具 `formationfix` 处置（见下文「2026-11-05 修复：永久 UNKNOWN 成局的人工处置工具」）。
  - `runGlobalFormation` 遇 `ErrAwaitingExpiredOutcome` 静默返回，仍没有 logic 层自动化覆盖（要真库编排）；门禁本身由 Store 层 `TestFormationExitTiDBExpiredIntentLeavesOnlyThroughSQLAbort` 覆盖。
  - **截止竞态**：权威截止与 Battle 房间 deadline 是同一个值，打满时限的强制平局、截止前几秒打完但 `CommitBattleOutcome` 晚到的正常结果，都会与到期 ABORT 抢 `match_battle_completion` 同一主键。2026-10-24 已加 60 秒终局提交宽限（`terminalOutcomeGraceMs`，`abortTerminalTx` 与候选 SQL 共用，帮会取消入口同样经 `abortTerminalTx`），见下文「2026-10-24：终局提交宽限」一节。match 或 TiDB 不可用超过 60 秒宽限时合法终局会被作废的那段残余，2026-11-06 起由「截止作废先取证」收窄：原实例仍持有房间（终局已冻结、正在重放）就不作废，等它提交；剩下的只有原实例连不上又证明不了已不在、且超过硬上限（截止 + 宽限 + 10 分钟），或越过硬上限之后 battle 在 2 分钟持有宽限内仍没提交（见下文「2026-11-06 修复：截止作废先取证」）。「截止后宽限内 COMPLETE 优先」由 `TestDeadlineAbortTiDBWaitsWhileBattleHoldsAndLateCompleteWins` 覆盖。
- **Java 版**：同类入口仍待做（见上段），实现时一并满足上面三条。

**2026-11-05 修复（全球局终局协议：原件一定可裁决、回放先于冲突、到期 ABORT 随副本扩展、可观测、提前 ABORT；Go match + proto，未编译、未测试，待 Gemini 验证）。** 评审依据是 2026-11-05 一轮只读评审（battle / guild 的正确性与扩展性四路，加人工释放工具设计一路）。同日对本批落码又做了一轮评审，修正四处，已直接改进下文对应各条：参战名单判据并入落库前检查（第 1 条）、退休扫描与全量页每圈只跑一次（第 4 条）、原件落库前被拒单独计 `original_unterminable`（第 1、5 条）、提前 ABORT 不再借 `globalDestroy`「无原件」那个不问 battle 的 true（第 7 条）。

1. **凡持久的 v1 Create 原件，终局一定裁决得了（三路评审一致的必修）。** 成局 `created_ms` 取 TiDB 时刻（`claimTx`），Create 原件的 `CreatedAtMs` 原来取 match 本机墙钟（`gather.go`），终局两条路径共用的 `supportedOutcomeOriginal` 要求 `CreatedAtMs >= created_ms`，而 `SaveSupportedIntent` 落库前不跑这条。match 主机比 TiDB 慢过「成局提交 → 组 Create」这几十毫秒，原件就照常落库、照常发 Create、battle 照常开打，之后 COMPLETE（`validateTerminalResult`）与 ABORT（`abortTerminalTx`）都永久失败：全员票停在 2/3 再也排不了全球匹配，帮会 launch 与参与者 ACTIVE 占用永不释放，这一局结算丢失。修法如下：
   - `gather.go` 的原件创建时刻改取 `createOriginalCreatedAtMs(nowMs(), f.CreatedMs)`，即本机时刻与成局时刻取大。不改用 TiDB 当前时刻：多个 tidb-server 的时钟也不完全一致，下限只能由成局时刻自己给。这个值只作展示与观战排序，battle 不据它做判定。
   - `saveIntent` 在 formation `FOR UPDATE` 锁内，用锁内原行加上即将写入的四个字段（`create_request`、`outcome_protocol_version`、`preflight_supported_version`、`preflight_instance_id`）拼出落库后的成局行，跑 COMPLETE 只看原件的全部判据 `completableOriginal`（`validateSupportedIntent`）。它由两部分组成，判据各只写一处：`supportedOutcomeOriginal`（身份、版本、时刻；截止 ABORT 也只读这部分）与 `originalMemberTeams`（参战名单无空号、无重复，与成局成员是同一集合；只有 COMPLETE 读，ABORT 按 `f.Members` 释放、不依赖原件名单）。`validateTerminalResult` 也改为调 `completableOriginal`，落库前与提交时读的是同一个函数，落库之后 COMPLETE 再失败只可能是 battle 回的结果本身有问题。不合格回 `ErrUnterminableOriginal`、不落库、不发 Create，并打一行 ERROR（`global formation create original rejected before persist … battle_id=…`）提示查 match 与 TiDB 的时钟偏差或备战快照；gather 计 `match_gather_total{outcome="original_unterminable"}`（`intentFailureOutcome`，落库事务本身的失败仍计 `intent_failed`），再走 `globalDestroy`（本代租约下无原件）→ `FinishFailed`，按发房前失败干净回队。本机时钟快过整个截止窗口（`CreatedAtMs >= deadline_ms`）同样在这里拒收。
   - 名单不符的来源是 scene 回了玩家号错或为 0 的快照：修复前原件照常落库开打，每次 COMPLETE 都被判 `terminal outcome is missing an original formation member`（终局缺原成局成员），全员白打一局、截止后作废。`preparePlayerFenced` 现在要求快照的 `player_id` 就是备战玩家，不符与空快照同样按 scene 协议异常处理、不定罪（不终止该玩家的单排票，与 `errPrepareRejected` 的口径一致：不是玩家自身状态导致的失败），落库前 `originalMemberTeams` 再拦一次。
2. **`CommitBattleOutcome` 先复读既有终局，再判原件冲突。** 原来纯校验排在读终局之前，锁外读之后、进锁之前另一副本刚提交截止 ABORT（票已置 4）时，`terminalFormation` 回 `ErrOriginalPlayer`，被包成永久冲突；原件永久不合格（个人结算超 Inbox 16KiB、版本错位带未知字段）的局即使 match 已 ABORT，battle 也只收到 `FailedPrecondition`，房间占到 30 小时本地清理。现在：身份不全不碰 SQL 直接拒；其余纯校验的结果先放着，读到已有决定就按它回放（ABORT 只核身份，COMPLETE 照旧逐字节比对），没有决定才返回原件冲突；读库失败时永久不合格的原件仍按原件冲突分类。锁内提交点拆成 `commitBattleOutcomeLocked`：`terminalFormation` 出任何错都先复读终局，有决定就回放；锁内也先复读终局，再判 state 5 与原件。logic 层 `match_terminal_outcome_rejected` / `unconfirmed` 两行日志补上 `battle_id` 与原因（只进正文）。
3. **COMPLETE 不再比较跨主机时钟。** `validateTerminalResult` 原来要求 `FinishedAtMs >= CreatedAtMs`：左边是 battle 主机时钟，右边是 match 侧时刻，battle 时钟稍慢时几秒就分出胜负的局（逃跑、秒杀）会被永久拒收、截止后整局作废。`FinishedAtMs` 只给 scene 的近期战绩、帮会补登记作展示时刻、帮会结算延迟作指标，不参与任何裁决；终局属于哪一局由 `placement_operation_id`、`target_instance_id` 与持久原件逐项核对。改为只要求非 0（与帮会 `trial_terminal_original.go` 同口径）。
4. **到期 ABORT 的吞吐随副本数增长。** 原来每个副本每秒都从头扫同一页 8 局、在同一把行锁上排队，后到的副本只读到既有 ABORT，吞吐固定约 8 局/秒，与副本数无关；battle 整批崩溃、上万局待作废时要二十多分钟才放完票。现在候选按 `battle_id % 16` 分 16 条车道（`authority.ExpiredOutcomeLanes`，发号器打散的 battle_id 取模均匀），`RecoverExpiredOutcomeLane` 只扫一条车道的一页；logic 循环每拍扫一条，每 16 拍为一圈、每圈随机重排车道顺序。多个副本的排列相互独立，同一拍大多落在不同车道，吞吐约为 副本数 × 8 局/秒（16 副本以内近似线性；同拍撞车道的概率每对副本 1/16，撞上也只是重复读到既有 ABORT）；单个副本每圈把每条车道都访问一遍，任一车道的访问间隔不超过 31 拍。每圈第一拍再跑一次全量页 `RecoverExpiredOutcomes`：先退休旧版本 COMPLETE 留下的调度字段（`retireTerminalOutcomeSchedules`），再用不分车道的游标扫一页，所以积压稀少时任一到期的局在一圈（16 拍）内至少被一个副本访问一次。车道页不做退休扫描，与全量页互不依赖，车道页出错全量页照跑。分车道只决定谁先访问哪一局：裁决仍在原 P→formation 锁内，终局主键保证每局一份。不需要成员关系或副本编号，副本增减不影响正确性。
   - **常态扫描成本（评审修正）**：候选 SQL 沿 `(state,retry_at_ms)` 索引走，而开打中的 state 4 行 `retry_at_ms` 是早已到期的工作租约（`Finish(true)` 不改它），所以每次查询都要扫过全部在途 state 4 行，再回表判截止与形状；退休扫描同样如此。车道条件 `battle_id%16` 只读主键，可在索引侧过滤，车道页的回表约为全量页的 1/16（由索引结构推算，未压测）。这一批最初把退休放在车道页里、车道页不满就补一页全量页，积压为空时每副本每拍要全量扫四遍，比分车道之前（每拍两遍）还贵一倍、且随副本数线性增长。修正后每副本每 16 拍的成本是 16 页车道页（约合 1 遍全量）加 1 遍退休、1 遍全量页，约 3 遍全量；分车道之前同样 16 拍是 32 遍。总成本仍随副本数线性增长（每个副本独立轮询，这是无主轮询的固有代价），在途局数很大时再考虑加 `(state,deadline_ms)` 索引，需要压测数据支撑。（**2026-12-18 修订，原文保留**：不等压测，已从根上改掉。开打成功时把 `retry_at_ms` 排到「截止 + 宽限」，候选、退休和车道页都只读排期已到的行，成本只跟此刻到期未决的局数有关，不再随在途局数涨。`(state,deadline_ms)` 索引不加：排期本身就是「下次该看这一局的时刻」，把它排对就够了，多一条索引每场战斗多写一个索引末尾。上面「每次查询都要扫过全部在途 state 4 行」「约 3 遍全量」说的是改之前。原因、四处改动和各处含义的变化见 [逻辑库水平扩展](horizontal-scale-logical-db.md) §8.7「到期终局恢复按截止排期」。）
5. **可观测性。** 每次 ABORT 提交成功后计 `match_global_flow_total{stage="terminal",outcome=...}` 并打一行 INFO（`global formation aborted: battle_id=… outcome=…`，battle_id 只进正文）：`abort_deadline`（到期恢复，截止加宽限）、`abort_cancel`（帮会取消入口按同一截止判据提交）、`abort_no_room`（下面第 7 条的提前裁决）；2026-11-06 起另有 `abort_deadline_cap`（越过硬上限、没有证据的截止作废，另打 ERROR）与 `abort_wait_battle_still_holds` / `abort_wait_undetermined`（到期恢复因证据不足改了排期，每局每个取证间隔至多一次），见下文「2026-11-06 修复：截止作废先取证」。回放既有 ABORT、提交结果未知都不计。值班查询（各副本各自计数，用 sum）：
   - 作废速率：`sum by (outcome) (increase(match_global_flow_total{stage="terminal",outcome=~"abort_.*"}[10m]))`；
   - 截止作废突增（battle 整批崩溃或 match / TiDB 不可用超过宽限）：`sum(increase(match_global_flow_total{stage="terminal",outcome="abort_deadline"}[5m])) > 50`，阈值按常态基线调；
   - 原件落库前被拒（时钟偏差或备战快照异常的信号）：`sum(increase(match_gather_total{outcome="original_unterminable"}[10m])) > 0`，再按 ERROR `global formation create original rejected before persist … battle_id=…` 看是哪条判据。`original_unterminable` 只由 `ErrUnterminableOriginal` 计，落库事务本身的失败（TiDB 抖动、租约丢失）计 `intent_failed`，不会触发这条告警（评审修正：最初两者共用 `intent_failed`，TiDB 一抖就误报）。
6. **所有 ABORT 只走一个事务入口 `commitAbortTx(ctx, tx, f, stamp, source)`**（`authority/terminal_abort.go`）：终局行（无 Battle 原字节，`format_version=0`，`source_kind` 标出裁决规则）、formation→5、原票 2/3→4 同一事务。截止裁决（`abortTerminalTx`，到期恢复与帮会取消共用）、提前裁决（`AbortWithoutRoom`）都调它，之后的人工处置也只调它，不另写释放 SQL。调用方必须已持原 P 与 formation 锁并在锁内确认没有终局行，提交由调用方做、提交成功后计数。`abortTerminalTx` 返回 `(决定, 裁决结论, 错误)`，裁决结论里的 `abort` 表示本事务写了 ABORT；2026-11-06 起它还要调用方在事务之前取到的截止作废证据，时间判据在 `judgeDeadlineAbort`（见下文「2026-11-06 修复：截止作废先取证」）。
7. **已持久 Create、但能证明不会建房的成局提前判 ABORT，不等截止。** 截止缺省约成局后 1920 秒（2026-12-25 前是 300 秒）、长模板约 3720 秒，这期间全员被占住。逐条核实 battle 侧之后，下面这份证据足以证明「这份 Create 现在没建、以后也不会再建」，不需要改 C++：
   - battle 按本机时钟拒收过了准入期限的 Create：`HandleCreateBattle` 在逻辑线程里，入口与插房（`EmplaceRoom`）之前各复核一次 `admit_before_ms > now`，后一次与插房在同一个 loop 任务里；排队中、等分配许可（`CreateBattleWithPermit` 许可回来才 `Proceed`）、网络迟到的 Create 都按处理那一刻的本机时钟判；
   - `DestroyBattle(global_match_abort_if_absent)` 对尚无房间的原操作立拒收墓碑（`aborted=true`，至少保留 360 秒），之后同一 battle_id 的任何 Create 都因墓碑被拒；有房间时忽略；
   - `QueryBattleCreation` 对墓碑回 ABORTED；实例 UUID 不符回空包（UNKNOWN）。进程重启换 UUID，旧 Create 一律拒收；
   - 房间只在拿到 match 的签名决定之后（此时终局行已在）或 30 小时本地清理之后才离开，停机时 `BeginRoomShutdown` 保留房间直到 manager 销毁，所以 ABSENT / ABORTED 不会出现在「房间打完、COMPLETE 还在路上」的局上。
   
   做法（`logic/global_no_room_abort.go` 的 `abortProvablyNoRoom`，接在 `globalAbortPrepared` 有原件的分支里，先于既有截止恢复）：持当前工作租约者先读 SQL 时刻，确认已过原件 `AdmitBeforeMs` 加 30 秒时钟余量（`authority.CreateAdmissionClosed`；部署要求偏差小于 1 秒，余量取 30 倍，更大的时钟回拨还有 360 秒墓碑兜着）；再确认本代租约下原件确已持久（`CreateIntentPersisted` 为 true，租约被接手或读不到就不碰 battle）；然后 `tombstoneAndConfirmAborted`（向原 `TargetInstanceId` 发 DestroyBattle、再查询到同一实例回 ABORTED）；最后 `Store.AbortWithoutRoom` 在原 P→formation 锁内复核：没有终局行、原件可裁决、state 2/3（state 4 是确认建过房，不在此列）、本代租约有效、证据时刻与锁内时刻都过了准入期限加余量，经 `commitAbortTx` 写 ABORT，`source_kind=MATCH_NO_ROOM_ABORT`（proto 新增枚举值 4），计 `abort_no_room`。实例连不上、回 UNKNOWN 或 PRESENT 照旧等截止；PRESENT 时按既有规则记采用版本并提交 state 4。`tombstoneAndConfirmAborted` 是从 `globalDestroy` 拆出的「只问原实例」那一段（评审修正）：`globalDestroy` 在本代租约下无原件时不问 battle 也回 true，那个 true 不是墓碑证据，提前 ABORT 不经它取证，`globalDestroy` 自己有原件时也调这同一个函数。提前 ABORT 与迟到的 COMPLETE、截止裁决、帮会取消抢同一主键，由锁与主键只落一份；只有持租者能提前 ABORT，多副本只判一次。触发时机：发房后 Create 被拒或结果未知的局，租约到期后由 Pending 接手（state 2/3、截止前），一般在成局后约 2 分钟（一个工作租约）放出全员，而不是截止加宽限之后。帮会历练局之后由恢复器重放取消读到同一份 ABORT（`abortTerminalTx` 回既有决定），按 formation=5 / ABORT 释放。
- **测试**（未运行）：
  - Go match 纯函数：`authority/terminal_abort_test.go` 的 `TestCreateAdmissionClosedNeedsClockMarginAfterAdmitBefore`、`TestValidateSupportedIntentRejectsOriginalNoTerminalCouldAdjudicate`（`CreatedAtMs = created_ms - 1` 拒收、恰为成局时刻放行；人数相同但成员号不符、为 0、重复也拒收；同一份名单不符的原件 `supportedOutcomeOriginal` 仍放行，截止 ABORT 不受影响）、`TestTerminalResultDoesNotCompareCrossHostFinishTime`；`completion_test.go` 的 `TestTerminalPureOriginalErrorsStayTypedWhenStoreUnreachable`（原 `…BeforeAnySQL`：原件不合格时会复读终局，库不可读时仍按原件冲突分类）；`logic/global_outcome_recover_test.go` 的车道游标跨圈接续、全量页每圈一次（积压为空时也不多跑）、车道页出错全量页照跑、「每圈走遍全部车道」四条；`logic/global_no_room_abort_test.go`（回环 gRPC 桩 battle：准入未关不碰 battle、先读时刻再立墓碑与查询最后提交、PRESENT 绝不提前 ABORT、实例被替换拿不到证据、时钟读失败与租约被接手、本代租约下无原件或租约被接手或读库失败都不碰 battle 不提交，以及 `globalAbortPrepared` 有原件分支先调 `abortProvablyNoRoom` 再走截止恢复的 AST 守卫）；`logic/gather_original_test.go`（`createOriginalCreatedAtMs` 取大、`intentFailureOutcome` 分流，以及 `runFormationGather` 确实用这两个函数的 AST 守卫）；`logic/gather_fingerprint_test.go` 的 `TestPreparePlayerFencedClassifiesFailures` 补「快照玩家号不符或为 0：不定罪、不交出快照」；`logic/global_match_test.go` 的 `TestBattleOutcomeRPCRejectsWrongMethodCallerAndChangedOriginal` 改用不可达库。
  - Go match 真 TiDB（`MATCH_IT_TIDB`，`MATCH_IT_REQUIRE_TIDB=1` 时零 SKIP）：`TestSaveSupportedIntentTiDBRejectsOriginalOlderThanFormation`（拒收、不落库、`FinishFailed` 回原队）、`TestSaveSupportedIntentTiDBGatherShapedOriginalReachesDeadlineAbort`（gather 取法的原件过截止由到期恢复 ABORT，`abort_deadline` 只计一次）、`TestCommitBattleOutcomeTiDBReplaysAbortForPermanentlyInvalidOriginal`、`TestCommitBattleOutcomeTiDBLockedPathReplaysAbortCommittedByAnotherReplica`（跳过锁外复读直接进锁内提交点，确定性复现竞态）、`TestCommitBattleOutcomeTiDBLockedPathReplaysCommittedComplete`（COMPLETE 之后同一原件直接进锁内提交点回放 COMPLETE、不撞主键；换了原字节仍是原件冲突）、`TestCommitBattleOutcomeTiDBShortBattleOnSlowBattleClockCompletes`、`TestAbortWithoutRoomTiDB*` 四条（证据须在准入关闭后取得、一次释放与迟到 COMPLETE 读到 ABORT、失租与已建成拒绝、与 COMPLETE 并发只落一份）、`TestRecoverExpiredOutcomeLaneTiDBOnlyTouchesItsLane`、`TestRecoverExpiredOutcomeLaneTiDBPagesThroughBacklogAcrossRounds`（同一车道 9 局跨三页翻完，每局一份 ABORT，别的车道不动）；`started_formation_exit_test.go` 的 `TestStartedActivityFormationTiDBCancelSignsAbortOnlyAfterDeadline` 补 `abort_cancel` 计数（截止前不计、两副本并发只计一次、回放不计）。
- **残余**：
  - 已建成（state 4）后 battle 崩溃或停机作废的局仍等截止加宽限：新进程换了 UUID，旧实例的查询回 UNKNOWN，拿不到「不会再提交」的证明；要 battle 停机时签放弃证明（§13.6 残余同条），另批。
  - 每局「原件不可裁决」的 ERROR 仍按访问次数打、不按局限速；分车道后单副本对同一局约每 16 拍一次。
  - 大批量到期恢复（上千局）的吞吐与副本数关系、车道页约 1/16 回表的估计都没有压测数据，来自调度与索引结构推算，不是实测。常态轮询成本仍随副本数线性增长（见第 4 条「常态扫描成本」）。（2026-12-18：每个副本每拍仍各读一页，但一页只读排期已到的行，见第 4 条的修订。）
  - 积压稀少、只有一个副本时，到期的局最长约一圈（16 拍）才被全量页访问，比最初「车道页不满就补位」慢；截止本身已有 60 秒宽限，这十几秒不影响正确性。
  - 提前 ABORT 依赖 battle 侧四条既有不变量（准入期限按本机时钟在入口与插房前各判一次、DestroyBattle 对无房间的原操作立墓碑且墓碑期间拒收、Query 对墓碑回 ABORTED 且实例不符回空包、房间只在签名决定或 30 小时清理后离开）。2026-11-06 已在 `cpp/nodes/battle/tests/battle_observer_contract_test.cpp` 补回归，用例清单见 §13.6「2026-10-23 修复」的测试段（C++ `rpc_controller_test`），battle 生产行为不变，只加了一个建房时钟接缝供单测注入。仍没有用例的是分配许可回调本身的接线（`handler/grpc/battle_node.cpp` 的 `CreateBattleWithPermit` → `Proceed`，不在 `rpc_controller_test` 的编译范围）；用例从 `HandleCreateBattle` 入口起钉住「等许可期间立的墓碑，许可回来后仍拒收」。
  - `commitBattleOutcomeLocked` 锁内复读排在 state 5 与原件判定之前这一点没有可达输入能单独区分（置 5 的提交都同事务关掉原票），只有「锁内复读存在」有回归。
  - 人工 ABORT 处置工具已在同日另一批做完（`commitAbortTx` 的第三个调用方，`source_kind=MANUAL_ABORT`，枚举值 5），见下一段。
- **Java 版**：待做，范围同上 7 条：原件落库前跑 COMPLETE 只看原件的全部判据（含参战名单与成局成员同一集合，备战快照的玩家号必须是备战玩家）、终局回放先于冲突、去掉跨主机结束时刻比较、到期恢复分车道（退休扫描与全量页每圈一次，车道页不做全量扫描）、ABORT 计数与日志（落库前被拒单独计数，不与存储故障共用）、共用 ABORT 入口、提前 ABORT（证据只认原实例立墓碑并回 ABORTED，不借「无原件」判定；Java 版需按自身 battle 节点的准入与墓碑语义逐条核实）。

**2026-11-05 修复：永久 UNKNOWN 成局的人工处置工具（数据覆写审计 R2 r2-guild#1；Go match + proto，未编译、未测试，待 Gemini 验证）。** 终局两条路径共读 `supportedOutcomeOriginal`，原件过不了这道核对的成局按设计 fail-closed，永远停在 UNKNOWN：形状不合格（`expired_unrecoverable`）、形状合格但原件正文与成局字段不符（`original_mismatch`）。上面第 1 条修复后这类原件不再能新产生，剩下的来自数据损坏、手改或修复前落库的行。它们没有任何自动出口，全员票停在 2/3、帮会 launch 与参与者占用永不释放，而本节原文又禁止手改三张表，出事时没有合规的处置手段。本批补上唯一的合规出口，运维步骤见 [手册](../ops/match-formation-manual-abort-runbook.md)。

1. **只经 match 服务写 match 库。** 新增 `MatchInternal.ListStrandedFormations`（只读列表）与 `ResolveStrandedFormation`（`SHOW` 锁外核对 / `DRY_RUN` 锁内演练后回滚 / `ABORT`），由运行中的副本执行（`logic/stranded_formation_ops.go`）。工具 `go/match/cmd/formationfix` 不连数据库。不让工具直连的原因：匹配库只归 match 服务（AGENTS.md §7.6）；写者 boot grant 一个进程只能消费一次；提交点还要角色护栏与目录装配，在工具里复制这套装配就是第二份平行装配。交给运行中的副本，自然沿用本库写者闸门、冻结与护栏，与自动恢复器同一进程模型。
2. **鉴权。** 先拒带会话的调用，再验 serviceauth：调用方只认 `ops-formation`（`config.ManualResolutionCaller`），签名绑定方法与整个请求。密钥来自 `GlobalMatch.ManualResolutionSecretEnv` 指名的环境变量，不与观战运营的 `ops` 共用。缺省为空，入口关闭；配了却读不到 32 字节以上的密钥时打 ERROR，入口同样关闭，不拒启。工具只从环境变量读密钥，不进命令行，也不进输出。`DRY_RUN` / `ABORT` 还要求 `expect_target` 与本部署的环境名 `GlobalMatch.ManualResolutionEnvironment`（1~64 个 ASCII 字母、数字或 `.` `_` `-`，开启入口时必填，缺了或不合规入口同样关闭）逐字相等，不符回 `REFUSED/target_mismatch`、不碰库。目标标识不用库地址：库名固定是 `mmorpg_match`，集群内各环境的 Host 又常是同一个 Service DNS（按映射拨号时 Host 还不是实际集群），拼出来的串在不同环境里一模一样，拦不住连错环境（2026-11-05 评审修正，原先取 `Host/Database`）。这项核对是辅助：运维按工单上写明的环境名填才有用，照抄 `show` 的输出就核不出来；真正防误操作的是按环境分开的密钥（别的环境的密钥验签不过）与成局摘要。
3. **放行判据只写一处**（`authority.assessManualAbort`，锁外 `SHOW` 与锁内 `DRY_RUN` / `ABORT` 读同一个函数，时刻都取 TiDB），五条同时满足才放行：`match_battle_completion` 没有这一局的任何行（只有归档、或身份冲突的行同样拒绝，工具不覆盖已有行）；state 2/3/4 且有持久 Create；不归自动路径——原件过不了 `supportedOutcomeOriginal`，或 operation_id 为空（`operation_missing`，到期恢复的候选 SQL 不选它）；原件合格且在到期恢复候选里的局归到期恢复 / 帮会取消，回 `auto_recoverable`；工作租约已到期（与到期恢复同一条）；TiDB 时刻已过 max(成局截止, 原件截止, 原件准入期限) 加同一个 60 秒终局宽限。为什么这足以证明「不会再有合法终局」：COMPLETE 的 `validateTerminalResult` 读同一份原件判据，battle 的任何结果都会被永久拒收；自动路径对这类局只回 UNKNOWN、不写库，所以不会与合法终局抢；battle 房间按原件截止强制结束，准入期限之后不会再接这份 Create。唯一的例外是 `operation_missing`（2026-11-05 评审更正，原文说「可处置的局按定义过不了原件核对」不准）：判据不核 operation 是否为空，它过得了；COMPLETE 在入口就因 operation 为空被拒，到期恢复也不选它。2026-11-06 起帮会历练局的取消（`abortTerminalTx`）与到期恢复改用同一判据 `autoTerminalOriginal`（在途、原件可裁决且在到期恢复候选形状里），不再对它写截止 ABORT，本工具是它唯一的出口（原先帮会取消会写，与人工同一把锁、同一个终局主键，只落一份，结果无害）。成局行协议不是 1（`failed_check=outcome_protocol`）、停在 state 2/3 的局，原先 `awaitsExpiredOutcome` 只拦 v1 原件，仍在 `Pending` 里被 `AcquireWork` 每次到期续 120 秒租约，`retry_at_ms` 一变摘要就变，工具处置不了；2026-11-06 起过截止、有原件的成局不分终局协议都不再续租、不进 `Pending`（`awaitsExpiredOutcome` 与 `expiredOutcomeSQL` 一起改），摘要稳定，工具可以处置，巡检也数得到（见下文「2026-11-06 修复」第 4、5 条）。分类与报告用的原因码来自同一份规则：`supportedOutcomeOriginal` 拆成 `originalCapabilityCheck`（成局行上的能力证据）与 `decodeOutcomeOriginal`（原件正文），逐项返回 ASCII 原因码（如 `created_before_formation`、`deadline_mismatch`、`adopted_legacy`），放行与拒绝、两类错误的分界与拆分前逐字相同，错误文本末尾带上原因码，到期恢复的 ERROR 随之能看出是哪一项。
4. **锁内复核与写入**（`Store.ManualAbortFormation`）：锁序与 COMPLETE、截止 ABORT、帮会取消同一入口 `terminalFormation`（全员原 P 升序 → formation `FOR UPDATE` → 原票 `FOR UPDATE`，原票须仍指向本局、state 2/3、原身份不变）。锁内先复读终局，再取 TiDB 时刻跑放行判据，再把成局行确定性序列化的 SHA-256 与操作员 `SHOW` 时看到的 `expect_digest` 逐字节比对。迟到的采用回执、租约变化都会让摘要不符，回 `CHANGED`。`DRY_RUN` 到此回滚。`ABORT` 调 `commitAbortTx(…, MANUAL_ABORT)`，不另写释放 SQL；同一事务写审计行 `match_manual_resolution`（主键 battle_id：操作人 ≤64 字节、依据 ≤191 字节且都不含控制字符、TiDB 时刻、处置前成局行与全员原票的确定性序列化、摘要、分类与原因码、有效截止、执行副本主机名）。提交成功后计 `match_global_flow_total{stage="terminal",outcome="abort_manual"}`，服务端打一行 ERROR `[FormationManual] … executed=true`，同一行回给工具贴进工单。提交结果未知回 gRPC `Unavailable`，让发布准入 Hold 本副本的排空证明，绝不报成功；运维 `SHOW` 重查，看到 `source_kind=MANUAL_ABORT` 即已完成。确定的拒绝与提交之前的失败一律走带内 verdict（`REFUSED` / `CHANGED` / `RESOLVED` / `NOT_FOUND` / `RETRY`），不拖住排空证明。`terminalFormation` 拿不到锁内原行时一律先锁外复读再回答（2026-11-05 评审修正）：有终局回 `RESOLVED`；没有成局才回 `NOT_FOUND`；原票已关闭、换轮或换主回 `tickets_not_original`；成局还在而某名成员的票行不存在回 `ticket_missing`（`terminalFormationOnce` 在成局行和票行缺失时都回 `sql.ErrNoRows`，原先先判它就报成「没有这一局」，与 `show` 对不上）。成局行本身解不开（成员、备战端点等 protobuf 列损坏，以 `errors.Is(err, proto.Error)` 判）在 `list` 里只标这一局 `formation_unreadable`、`show` / `abort` 回同名拒绝码；连接断开、超时、ctx 取消这类读库失败让整页或整次调用回 `RETRY`，不再报成数据损坏。审计日志行里操作人与依据都是调用方填的自由文本，一律 `%q` 引起来，伪造不出 `executed=true` 之类的字段。
5. **多副本、多操作员只释放一次。** 终局表与审计表的主键都是 battle_id，所有写入口锁内先复读终局。两位操作员同时执行时，后提交的一方锁内读到已变的成局，或锁外读到已关闭的原票，再锁外复读到既有 ABORT，回 `RESOLVED`（退出码 3），不改任何行。
6. **帮会侧不改。** match 落 ABORT 后，guild 恢复器每 10 秒一轮重放取消，`abortTerminalTx` 读到既有 ABORT，签 `formation=5 / ABORT` 回执，`TrialCancelReceiptIsTerminal` 为真，`FinishCancelledTrialLaunch` 在同一事务里释放 launch、全员角色占用与大厅，`guild_trial_battle` 按 LOSS 收尾，与截止 ABORT 完全同一路径。battle 侧要分开说（2026-11-05 评审更正，原先笼统写「迟到 COMPLETE 读到 ABORT，battle 据此收尾删房」）：ABORT 行记的是成局行的 `operation_id` / `target_instance_id`，battle 提交带的是原件里的身份。两者一致的类别（时钟偏差、截止不符、配置 / 模式 / 人数不符等），battle 的迟到提交按 `replayTerminal` 读到 ABORT 并据此收尾；`operation_mismatch`、`target_instance_mismatch`、`target_instance_missing`、`operation_missing` 四类不一致（或为空，入口即拒），battle 的提交仍回 `FailedPrecondition`（`ErrBattleOutcomeOriginal`），房间不会因这份 ABORT 收尾，按 battle 自己的重放上限（快速 6 小时、再慢速 24 小时，`result_commit.h`）本地删房。玩家的票与帮会占用不受影响，照常在 match / guild 侧释放；手册在「另查」里提示这一点。
7. **巡检提示改指向工具**：到期恢复的 `original_mismatch` ERROR 与 `expired_unrecoverable` 巡检 ERROR 都改为指向 `formationfix` 与手册。
- **proto**（只追加）：`MatchBattleCompletionSourceKind.MATCH_BATTLE_COMPLETION_SOURCE_MANUAL_ABORT = 5`；新表 `MatchManualResolutionRecord`（`match_manual_resolution`，PK battle_id，进 `authority.Tables()`，由 `match -f … -migrate` 建出）；`match_internal.proto` 新增 `StrandedFormationClass` / `StrandedFormationMode` / `StrandedFormationVerdict` 三个枚举（首值均为 0）、展示投影 `StrandedFormation` 与两个 RPC。`StrandedFormation` 不能复用成局表消息：`match_authority.proto` 引用 `match_internal.proto`，反向引用会成环。
- **测试**（未运行）：
  - Go match 纯函数（`authority/manual_abort_test.go`）：`TestSupportedOutcomeOriginalReasonCodes`（每项不符各一个原因码；放行与否与拆分前的合取式逐例对照）、`TestManualAbortEligibilityTable`（原件合格回 `auto_recoverable`；时钟偏差、采用旧协议、预检实例不符、operation 为空、原件不可解码可放行；宽限差 1 毫秒、原件截止或准入期限更晚取最大、租约未到期、state 1 / 5 / 越界、没有原件、没有截止都拒绝）、`TestManualAbortRefusesAnyTerminalRow`、`TestFormationDigestDeterministic`、`TestValidateManualAudit`；
  - Go match 真 TiDB（`MATCH_IT_TIDB`，`MATCH_IT_REQUIRE_TIDB=1` 时零 SKIP）：`TestManualAbortTiDBOriginalMismatchReleasesOnce`（到期恢复两轮、COMPLETE 都不改行；演练不改行；执行恰好一份 MANUAL_ABORT、formation 5、全员票 4、一行审计且留档与处置前一致；重放回已处理；迟到 COMPLETE 读到 ABORT；`abort_manual` 只计一次）、`TestManualAbortTiDBRefusesRecoverableFormation`（随后到期恢复写出 MATCH_DEADLINE_ABORT）、`TestManualAbortTiDBRefusesBeforeDeadlineGraceOrWithActiveLease`、`TestManualAbortTiDBRefusesExistingTerminalRow`、`TestManualAbortTiDBDigestChangedRefuses`（迟到采用回执改了成局行）、`TestManualAbortTiDBActivityConcurrentWithRecoveryAndCancel`（两位操作员与到期恢复、帮会取消并发，只落一份终局与一行审计；之后帮会取消签 formation=5 / ABORT）、`TestStrandedFormationsTiDBListsAllClasses`（四类都列出、翻页不漏不重）；评审补（同日）：`TestManualAbortTiDBAuditInsertFailureRollsBackAbort`（先插同 battle_id 的审计行制造主键冲突：ABORT 一起回滚，终局行、成局、全员原票不变，不计数，错误不是任何哨兵，即入口回 `RETRY`；把审计挪到提交之后会红）、`TestManualAbortTiDBUnlockableReportsTicketProblems`（原票已关闭回 `tickets_not_original`、票行缺失回 `ticket_missing`，都不是 `NOT_FOUND`）、`TestManualAbortTiDBLegacyProtocolFormationStopsRenewingAndIsResolvable`（2026-11-06 改写：原 `…KeepsRenewingLease` 固定的是「非 v1 成局在 `Pending` 里被续租、工具处置不了」，修复后改为固定「不进 `Pending`、不续租、巡检数得到、工具可以处置」）、`TestManualAbortTiDBOperationMismatchLateCompleteStillConflicts`（处置后带原件身份的迟到 COMPLETE 仍回 `ErrBattleOutcomeOriginal`，带成局身份的才读到 ABORT）、`TestManualAbortTiDBUnreadableFormationReported`（成员列写坏：list 只标这一局、同页照常，show / abort 回 `formation_unreadable`）；并发用例只接受 `RESOLVED`（不再放宽到 `CHANGED`，避免掩盖回归）；纯函数 `TestFormationUnreadableOnlyForProtobufErrors`；
  - Go match logic（`logic/stranded_formation_ops_test.go`，不起 TiDB）：带会话、入口关闭、观战运营调用方、签名绑定了别的方法、没有签名都 PermissionDenied 且不碰库；参数不合规 InvalidArgument、目标不符 REFUSED/target_mismatch，都不碰库；Store 结论到 verdict 的映射，DRY_RUN 传 Execute=false、只有 ABORT 放行才 `executed=true`；提交结果未知回 Unavailable；入口缺省关闭，开了却缺有效环境名同样关闭、target 等于环境名；审计行里操作人与依据带空格、引号也伪造不出字段（`TestStrandedFormationOpsAuditLineQuotesFreeText`）；入口准入层 `match_service_internal_guard_test.go` 把两个新方法列为非客户端方法、带会话一律 PermissionDenied；
  - 工具（`cmd/formationfix/main_test.go`）：参数写错一律退出码 2 且不签名、不拨号；密钥只从环境变量读、签名能被服务端校验放行且绑定方法与正文、密钥不进输出；abort 缺省发 DRY_RUN；退出码 0/1/2/3 的映射；list / show 的输出与翻页提示；show 拒绝却没有核对清单（`formation_unreadable`）回 2、不打印全 0 的清单。
- **残余**：
  - 已有冲突终局行、只有 Kafka 归档行（decision=0）的成局工具只报告不处置，需要另行设计（要么重放原字节补 COMPLETE，要么在保全原行的前提下改写决定），当前不可达；
  - 常驻巡检计数的口径（2026-11-06 已修）：`CountStrandedExpiredFormations` 原先只数 state 2/3 的形状不合格局，现在与 `list` 共用圈定范围 `expiredInFlightSQL`，数其中 shape_invalid 一类，含 state 4 与非 v1；original_mismatch 要解原件才判得出，仍只由到期恢复按访问计数、`list` 单列；
  - 工具回包不签名，伪造端点能伪造结论，靠网络策略只放运维 Pod 访问 match gRPC；工具还没打进镜像、没有运维 Pod 模板；
  - 摘要按 protobuf 确定性序列化计算，滚动升级期间两个副本的序列化万一不同只会回 CHANGED，不会误放行；
  - `Store.ReleaseReady`（不持 P 锁、不要求 APPLIED 证明的另一份释放 SQL，没有调用方）2026-11-06 已删，全仓 grep 确认无调用方；
  - 成局行协议不是 1、停在 state 2/3 的局被恢复循环反复续租、工具处置不了的问题 2026-11-06 已修，见下文「2026-11-06 修复」第 4 条；
  - 原件身份与成局行不一致的四类处置后，battle 房间要等 battle 本地的重放上限才删（最长约 30 小时），期间计入滞留房间；要提前收尾，得让 battle 认 match 按 battle_id 签发的 ABORT 回执，另行设计。
- **Java 版**：待做。同一放行判据（五条）、同一锁序与 ABORT 事务入口、审计表与 MANUAL_ABORT 来源、独立调用方密钥且缺省关闭、带会话拒绝、目标环境核对（按部署配置的环境名，不用库地址）、工具退出码口径；拿不到锁时先复读再回答（缺票行与没有这一局分开）、成局行损坏与读库失败分开报、审计日志自由文本加引号。

**2026-11-06 修复：截止作废先取证、「哪些局会有终局」收成一个判据、过截止的非 v1 成局停止续租、已建房票巡检按片分工（批 B5；Go match，未编译、未测试，待 Gemini 验证）。**

1. **截止作废先要证据（审计会话报，按标准做）。** 截止加宽限只说明 COMPLETE 本该到了，不说明不会再来。match 或 TiDB 不可用的时间跨过截止加宽限时，截止前已经打完、battle 正在重放 `CommitBattleOutcome` 的局，恢复后通常是到期恢复的截止 ABORT 先写，整局作废、奖励丢失（帮会取消同理）。做法（`authority/terminal_abort.go`、`logic/global_deadline_evidence.go`）：
   - 证据取值 `authority.DeadlineAbortEvidence`：`NoRoom`（原实例对原 operation 立了拒收墓碑并回 ABORTED）；`InstanceGone`（原地址上应答的是另一个实例；或原地址的 TCP 端口当场拒连（RST：主机在、端口上已没有进程在听）、且已同步的注册中心镜像里也没有原实例）；`BattleStillHolds`（原实例回 PRESENT：battle 在截止时刻强制结束房间，截止之后房间还在，说明终局已冻结、正在重放）；`Undetermined`（其余，含没装配取证）。不算证据的：只凭「注册中心查不到」（与上文 2026-10-22 段同口径）；gRPC 调用失败，哪怕在期限之内当场失败；超时、主机或网络不可达；「原 node_id 已登记成另一个实例」。
   - 为什么「连不上」只认 TCP 拒连（评审修正，2026-11-06）：最初取证走按 endpoint 缓存的 `grpc.ClientConn`，一次建连失败之后它停在 TRANSIENT_FAILURE，不带 WaitForReady 的 RPC 当场回 Unavailable。最初的实现拿「这次交互的期限没到就失败了」当「当场连不上」，黑洞端点（battle 主机与 match、etcd 一起分区，battle 还活着、终局冻结着在重放）只有第一次取证会等满期限，之后每次都像当场失败；etcd 租约一到期、镜像摘掉它，就被判原进程已不在，约在截止 + 宽限 + 1 分钟作废。分区恢复后 battle 拿新租约、用同一个实例 UUID 重注册，房间还在，重放的 COMPLETE 只收到 ABORT。现在查询没成、且镜像已同步而原实例已不在册时，另起一次 TCP 拨号（`logic.originalAddressRefuses`，不走 gRPC，与查询共用取证期限）：只有对端当场回 RST（`ECONNREFUSED`；Windows 本机是 `WSAECONNREFUSED`）才算，超时、不可达、连得上（不论对端是谁）一律判不了，交给硬上限。「原 node_id 已登记成另一个实例」也不再单独算：node_id 取最小空闲号，租约一过期就会被新进程占掉，而分区中的原进程恢复后要在重注册失败时才停机，停机前还会排空、补提交一轮（battle `main.cpp` 的排空门，至多 15 秒），提前作废就丢了这一轮。battle 正常停机时先停听、排空并补提交，最后才撤销租约（`node.cpp` `CloseTransportOwnersInLoop` 的 `ReleaseNodeId`），停听后的排空窗口里它仍在册，拒连不会在这时被当成原进程已不在。
   - 取证复用提前作废的那一次交互 `logic.askOriginalInstance`（DestroyBattle `global_match_abort_if_absent` → QueryBattleCreation），`tombstoneAndConfirmAborted` 改为调它，不另写探测。DestroyBattle 只对尚无房间的原操作立墓碑、有房间时忽略，截止之后问一次不伤还在等提交的房间；DestroyBattle 被拒（实例 UUID 不符）时照样查询，据空回包认出「原地址上已是另一个实例」。归类是纯函数 `classifyDeadlineEvidence`；生产接线 `logic.BindDeadlineAbortEvidence`，match_service 在起后台循环、注册 RPC 之前调用，stable 与 canary 都接（帮会取消是 RPC）；没接时一律判不了，截止 ABORT 只在硬上限之后写（fail-closed）。`discovery.NodeWatcher` 新增 `Synced()`（从 etcd 全量同步过至少一次），没同步过的空镜像不当「不在册」。
   - 这次交互单独建连、用完即关（评审补，2026-11-10；`logic.dialOriginalInstance`），不再经 `discovery.DialEndpoint` 进进程级连接缓存。取证与提前作废问的常常是已经摘册的原实例，缓存只在镜像删除那一刻经 `onRemove` 清一次，之前取证重建的连接之后没人清：每个问过的死端点留下一条在死地址上反复重连、退避一路涨到 gRPC 上限（约 120 秒）的连接；同一 ip:port 上来新 battle 时（预设 `RPC_PORT`，或自动扫描落回同一个号）镜像里是新条目、不清旧连接，撮合（gather 的发房前能力查询）与观战拿到的是这条停在 TRANSIENT_FAILURE 的旧连接，当场回 Unavailable，新节点最长约两分钟不可用（不熔断，但落到它上面的成局都是先冻结玩家、再失败回队）。取证每局每 30 秒问一次，会把这变成常态。语义不变：`grpc.NewClient` 不连网、第一次 RPC 才建连，端口关闭时当场失败、黑洞时等满期限；判据仍只认 TCP 拒连（一次性连接上的 RPC 照样可能在期限之内失败）。取证频率低，多一次握手可以接受。老路径（玩家申请战斗票据、观战、恢复路径对已摘册端点的 `DialEndpoint`）同样会重建死连接；新节点在同一地址上线时由 `NodeWatcher` 丢掉停在 TRANSIENT_FAILURE 的旧连接（2026-11-11），见残余。
   - 取证只在事务与行锁之外：到期恢复一页先读整行，再并行取证（`probeDeadlinePage`，每局期限 `DeadlineProbeTimeout` 2 秒），最后逐局进锁裁决；帮会取消在事务之前取证（`deadlineEvidenceOf`），一次 `CancelActivity` 调用只取一次，两次尝试与 `Fenced` 自愈后的重跑共用（`cancelEvidence`；每次尝试都取的话 battle 连不上时最多要等四个取证期限，顶到 match 的 zrpc 服务端超时 4 秒）。到期恢复一拍的预算加两个取证期限（3 秒 → 7 秒；循环串行，只让下一拍晚到）。
   - 要不要取证只看 `deadlineAbortPending`（自动路径会裁决这一局、且已过截止 + 宽限），不看排期：取证用的时刻总早于锁内裁决的时刻，最初的实现拿较早读到的页时刻比 `retry_at_ms`，落在两者之间的局不取证就进锁、锁内照样裁决，最后一次截止前的排期正好截在硬上限上，硬上限那一拍就会跳过持有宽限、无证据作废（评审修正，2026-11-06）。排期只在锁内按锁内时刻复核；车道页的候选 SQL 已按 SQL 时刻筛过 `retry_at_ms`，进页的局都已到期，不会多问；单局入口（发房失败后的 `globalAbortPrepared`）可能在排期没到时多问一次，锁内照旧不裁决，无害。已有任何终局行（只有归档、身份与成局不符）的候选照旧进页（锁外回放、冲突照报），但不取证：候选 SQL 多读一列 `EXISTS(终局行)`，锁内只回放既有行、从不排期，不排除的话每圈都要白问一次 battle；单局入口与帮会取消同样先读终局行再决定问不问（`deadlineEvidence`）。
   - 时间判据只在 `judgeDeadlineAbort`（锁内经 `abortTerminalTx` 调用）：没过截止 + 宽限不作废；有证据就作废（计 `abort_deadline` / `abort_cancel`）；没到硬上限（截止 + 宽限 + 10 分钟）就等，到期恢复把下次取证的时刻写进 `retry_at_ms`（30 秒后，截在硬上限上；与判定同一把锁、同一事务写，全集群共用，排期到之前不进候选，与副本数无关）；过了硬上限第一次看到原实例仍持有房间，给 2 分钟持有宽限（起点写进 `retry_at_ms`，「`retry_at_ms` 越过硬上限」就是持久记号，多副本、重启都认得；宽限内到期恢复不访问它，帮会取消不论这次证据如何都不作废）；其余（过了硬上限判不了，或持有宽限已过）作废，计 `abort_deadline_cap` 并打 ERROR（`global formation aborted at the deadline hard cap … battle_id=…`）。因证据不足改排期时计 `abort_wait_battle_still_holds` / `abort_wait_undetermined`。值班查询（各副本各自计数，用 sum）：没有证据就作废的局 `sum(increase(match_global_flow_total{stage="terminal",outcome="abort_deadline_cap"}[10m])) > 0`，按 ERROR 里的 battle_id 去 battle 侧查结果是否被作废；在等证据的局 `sum by (outcome) (increase(match_global_flow_total{stage="terminal",outcome=~"abort_wait_.*"}[10m]))`，`undetermined` 持续上涨说明 battle 节点成批连不上；match 可用时 `battle_still_holds` 还在涨，多半是 battle 的 COMPLETE 被永久拒收（例如个人结算超过 Inbox 上限），同一 battle_id 在 match 日志里有 `metric=match_terminal_outcome_rejected reason=original_conflict`，这类局要等到硬上限加持有宽限再加两次访问延迟（截止约 + 14 分钟，修复前是截止 + 60 秒）才作废，全员这段时间留在战斗冻结里，是已知代价（见残余），把 battle_id 交研发查原件为什么被拒。工作租约只在截止前发、最晚到截止 + 120 秒，不越过硬上限，所以 `retry_at_ms` 的记号不会被租约冒充；截止之后 `retry_at_ms` 只剩到期恢复排期这一个用途。
   - 多副本同一拍撞上同一局时，落败方锁内读到排期已被对方改过，就按「这一轮已有人处理」跳过（`rescheduledConcurrently`，与车道页跳过 `retry_at_ms` 已变的候选同一口径），不报未确认、不拖住排空证明。
   - 车道页只要有局在锁内改了排期，就回零值游标（评审补，2026-11-10；`RecoverExpiredOutcomeLane`，全量页同一函数）。原先游标照常停在页尾候选的旧 `retry_at_ms` 上：改了排期的局仍是候选、排期往后推，再到期时又排在游标之后，只要同一车道两次访问隔得比取证间隔 30 秒久（车道顺序每圈重新洗牌，两次访问相隔一拍到近两圈；多副本各自排期时更容易），每页都不空、扫不到末尾，游标一直追着等证据的局走；同车道里之后才到期的局 `retry_at_ms` 还是开局时最后一次工作租约的值（早于游标），进不了任何一页，凭证据（没有房间、原进程已不在）本可立即作废，也要等追着的局全部在硬上限加持有宽限上作废、页变空之后才轮到，全员多冻十分钟上下，也破坏了下面「车道页最长两圈访问一次」的上界。回零值后下一页从最早到期的局重扫：改了排期的局在排期到之前不进页；卡住不动的局（原件不符、已有终局行、读失败）不改排期，游标照常越过它们，所以仍会推进。排期提交结果未知时按改了处理。不会双写或误写终局，只影响调度。
   - 帮会取消不改排期（原租约还在时照旧可以凭证据作废，与之前同口径；截止之后持租者能做的只剩同样经锁与主键串行的提前作废），代价是等证据期间每次重放取消问一次 battle（帮会恢复器每 10 秒一轮；一次调用只问一次）。
   - 硬上限与 scene 续冻一起定，二选一取「上限不超过 scene 的续冻上限」：scene FIGHTING 冻结到期 = 截止 + 60 秒宽限 + 60 秒投递余量，续冻上限 15 分钟，合计截止 + 17 分钟（`player_battle.h`）。match 可用时截止 ABORT 最晚要经过两次访问才落定（评审补，2026-11-10，原先只算了一次）：截止前最后一次排期截在硬上限上，越过硬上限的第一次访问最晚在硬上限 + d1 才到、看到房间还在，持有宽限从这次的锁内时刻起算（不是从硬上限起算），宽限过后还要再等一次访问 d2 才作废，即 截止 + 宽限 + 硬上限 + d1 + 持有宽限 + d2。每次访问的延迟 = 车道页最长两圈（每圈 16 拍）+ 锁前的取证（车道页与全量页各至多一个取证期限，共 4 秒）：每拍 1 秒时各 36 秒，约截止 + 14.2 分钟；原 battle 被黑洞、一页要等满取证期限时一拍拖到约 3 秒（ticker 丢掉跑不完的拍、不补发），各约 100 秒，约截止 + 16.3 分钟。两档都早于 scene 按上限解冻，scene 按 SQL 终局解冻；不等式由 `TestDeadlineAbortBoundsFitSceneFreezeHold` 两档都钉住。每拍两页都等满取证期限、SQL 也慢到用满一拍预算（7 秒）的更坏情形不保证，与积压同归残余。不取「上限更长、靠解冻之后晚到的结果照样应用」：那样 scene 就要在结果还未知时按上限强制解冻，把 match 的决定压在 scene 上限之内，正常情况下 scene 都按 SQL 终局解冻，不走强制解冻。match 自己不可用超过 scene 上限、一条车道积压超过一页、或恢复循环每拍都慢过上面的第二档时，scene 按上限解冻只放开人：2026-11-10 起带进战斗的道具仍由战斗道具预留押着（`docs/design/battle-item-reservation.md`），之后到的 COMPLETE 从这份预留里扣，不再按当时持有量夹紧；之后到的 ABORT（或查到没有可裁决原件）不产生结算，只释放预留。所以这里的上限决定的是「人被冻多久」，不再决定结算扣不扣得出。上式里 scene / battle 的四个常量与 C++ 源码的一致性由 `TestDeadlineAbortSceneConstantsMatchCpp` 逐个比对（读 `player_battle.h`、`result_commit.h`，只拷了 go/ 的构建环境里跳过）。
   - battle 侧补提交的跨度（`result_commit.h`）：冻结后 6 小时内每 5 秒、之后 24 小时内每 60 秒，共 30 小时才放弃并本地删房；match 的等待（约 13 分钟加两次访问延迟）远在其内，持有宽限 2 分钟长于慢速间隔 60 秒。battle 放弃之后查询回无房间，按证据作废，不会永远等。
   - 不变的：截止之后作废本身不破坏一致性（准入早已关闭，房间不会再建，ABORT 对全员对称），证据只决定作废的时机；锁序、终局主键、`commitAbortTx` 单一入口都不变。
2. **「哪些局最终会有终局」只有一个判据 `autoTerminalOriginal`**（`ready_recovery.go`）：成局在途（state 2/3/4）且原件可裁决（`outcomeAdjudicable` = 到期恢复候选形状 `recoverableOutcomeShape` 加 `supportedOutcomeOriginal`）。截止 ABORT（`abortTerminalTx`，到期恢复与帮会取消共用）、取证排期与 scene 冻结到期查询（`TerminalOutcomeExpected`，terminal_read.go 改为调它）都只调它。修复前 `TerminalOutcomeExpected` 只核 `supportedOutcomeOriginal`：operation 为空（原件也为空）与缺终局的 state 5 两类回包说会有终局、恢复循环却永远不写，scene 白续冻到上限。`BattleTerminalState` 另把「只有归档、没有决定的终局行」判为不会落定（COMPLETE 与 ABORT 都插不进同一主键，人工也拒绝）。随之帮会取消不再给 operation 为空的局与缺终局的旧 state 5 补 ABORT（项目未上线，不兼容旧状态；前者只能人工处置）。人工处置工具的 AUTO 类与它同一口径。
3. **已建房票巡检按片分工**（全服匹配会话请求，`global-match-hierarchical-pools.md` §5.2）：`ReadyAfter` 在 `ORDER BY enqueued_ms,player_id` 之前加 `WorkShardFilter(workReadyTicket, "player_id")`（2026-12-13 起是 `WorkShardScan(workReadyTicket, "match_authority_ticket")`，同时给出只读本副本分区的 `FROM` 来源，见 [逻辑库水平扩展](horizontal-scale-logical-db.md) §8.7），片号 = player_id % 64，条件在 LIMIT 之前；每个副本只扫自己负责的片，加副本就分摊，扫一圈的时间随副本数缩短。归属只管分工，释放的互斥仍在 `ReleaseCompletedReady` 的原 P→票锁与条件更新。按 `work_owner.go` 的归属规则核对接手：归属每次读都按当前成员表现算（HRW，`svc.OwnsWork`）；优雅下线先放弃归属再注销，其余副本 watch 到注销即接手；崩溃时等 etcd 租约到期；成员表为空（etcd 起不来）时全部副本都扫；游标扫到末尾回零值，接手的片在一圈之内被扫到。没绑归属（单测）时条件是 `1=1`。
4. **过截止的非 v1 成局不再空转**（上一批 B4 的残余）：`awaitsExpiredOutcome` 与 `expiredOutcomeSQL` 一起去掉 `outcome_protocol_version=1`，过截止、已持久 Create 的成局不分终局协议都不再发工作租约、不进 `Pending`。非 v1 成局任何自动路径都不裁决（`autoTerminalOriginal` 为假，scene 查询回不会落定、照常解冻），出口只有 `formationfix`；摘要不再随续租变化，工具可以处置，巡检计数数得到。现网 gather 只经 `SaveSupportedIntent` 落 v1 原件，这类只剩上线前的旧数据。
5. **清理**：删掉无调用方的 `Store.ReleaseReady`；`CountStrandedExpiredFormations` 与 `formationfix list` 共用圈定范围 `expiredInFlightSQL`（state 2/3/4、截止加宽限已过、有原件、COMPLETE 未退休），数其中不满足候选形状的一类（即 list 的 shape_invalid），补上 state 4 与非 v1；巡检 ERROR 文案改为 `tickets stay occupied`。
- **测试**（未运行）：
  - Go match 纯函数（`authority/deadline_evidence_test.go`）：`TestJudgeDeadlineAbortTable`（逐条判据、排期截在硬上限上、持有宽限内不论证据都等、上溢饱和）、`TestDeadlineAbortBoundsFitSceneFreezeHold`（两次访问各算一段延迟，每拍 1 秒与每拍多等一个取证期限两档；前提是车道没有积压）、`TestDeadlineAbortSceneConstantsMatchCpp`（上式的 scene / battle 常量逐个比对 C++ 源码）、`TestDeadlineAbortPendingIgnoresSchedule`、`TestProbeDeadlinePageAsksPendingFormations`（只问截止 ABORT 只差证据的局、已有终局行的位置不问、panic 不吞、没装配取证不读 SQL；评审修正的回归：`retry_at_ms` 正好截在硬上限上、晚于页时刻的局照样问，拿到「房间还在」给持有宽限而不是无证据作废）、`TestTerminalOutcomeExpectedIsTheAutomaticTerminalPredicate`（scene 查询、截止 ABORT、人工 AUTO 类逐类同一结论）；
  - Go match 真 TiDB（`MATCH_IT_TIDB`，`MATCH_IT_REQUIRE_TIDB=1` 时零 SKIP）：`TestDeadlineAbortTiDBWaitsWhileBattleHoldsAndLateCompleteWins`（审计场景的回归，修复前转红；另核过期观察进锁时跳过、不报未确认）、`TestDeadlineAbortTiDBUndeterminedWaitsUntilHardCap`（没装配取证也只在硬上限之后作废，计 `abort_deadline_cap`）、`TestDeadlineAbortTiDBEvidenceAbortsBeforeHardCap`、`TestDeadlineAbortTiDBPastCapGivesHeldBattleOnePatienceWindow`、`TestDeadlineAbortTiDBCancelNeedsEvidenceBeforeHardCap`（含一次取消调用里各次尝试共用一份证据）、`TestDeadlineAbortTiDBTerminalRowFormationsAreNotProbed`（只有归档、身份冲突的终局行：车道页与单局入口都不问 battle，成局行不变）、`TestTerminalTiDBExpectationMatchesRecoveryForEveryFormationClass`（11 类成局，scene 查询结论与恢复循环实际行为逐类一致；其中满足候选 SQL 的只有 5 局、不足一页，不覆盖跨页翻页）、`TestRecoverExpiredOutcomeLaneTiDBRestartsAfterRescheduling`（评审补 2026-11-10 的回归：一页里有局改了排期就回零值游标，同车道里旧 `retry_at_ms` 的新到期局下一页就被访问、凭证据作废；修复前游标停在等证据那一局的旧排期上，这一局进不了页）、`TestReadyTiDBReadyAfterReadsOnlyOwnedShards`、`TestManualAbortTiDBLegacyProtocolFormationStopsRenewingAndIsResolvable`（取代原 `…KeepsRenewingLease`）；`TestStrandedFormationsTiDBListsAllClasses` 补「巡检计数等于 list 的 shape_invalid 数、含 state 4」。改动的既有用例：`testStore` 的缺省取证为「没有房间」（保持之前「过截止加宽限即作废」各用例的原意）、`TestTerminalTiDBCancelledFormationDistinguishesUnissuedAndPersistedCreate` 的「新协议原件」改为拒绝补签、`TestTerminalTiDBObservedZeroCannotBePromotedByLaterReply` 带证据仍不作废；`recoverExpiredOutcome` 多回一个「改了排期」（2026-11-10），`outcome_outbox_test.go` 的两处调用随之改写，断言不变；
  - Go match logic（`logic/global_deadline_evidence_test.go`，不起 TiDB）：`TestClassifyDeadlineEvidenceTable`（含评审修正的回归：查询当场失败而原地址没拒连、原 node_id 已被占用，都判不了）、`TestOriginalAddressRefusesOnlyOnTcpReset`（回环上关掉的端口算拒连；连得上、期限已到、只像错误文案的都不算）、`TestDeadlineEvidenceProbeFastGrpcFailureIsNotRefusal`（只建连就关的监听：连续三次取证的 gRPC 查询都在期限之内回错，原实例不在册也判不了 —— 修复前判原进程已不在）、`TestAskOriginalInstanceLeavesNoCachedConnection`（评审补 2026-11-10 的回归：原地址拒连与原实例还在两种情形下取证之后，`DialEndpoint` 拿到的都是刚新建的 IDLE 连接 —— 修复前分别是停在 TRANSIENT_FAILURE 与 READY 的缓存连接）、`TestDeadlineEvidenceProbeCountsRefusalOnlyForAForgottenInstance`、`TestDeadlineEvidenceProbeAsksTheOriginalInstanceOnce`（回环桩 battle：先立墓碑再查询；房间在时不立墓碑；换了实例时 DestroyBattle 被拒也照样查询）、`TestDeadlineEvidenceProbeWhenTheEndpointIsNotABattle`（连得上就不算拒连）、`TestBattleRegistryOfReadsBothMirrors`；涉及真实拨号的用例只断言结果、期限给 30 秒，不断言多久报错；根包 `deadline_evidence_wiring_test.go`（AST：取证接线早于撮合循环、备战槽与 RPC 注册）。
- **残余**：
  - 原实例连不上、又证明不了已不在（网络分区、黑洞、主机整台掉电而地址无人应答、node_id 已被新进程占用）时全员最多多占约 11 分钟（到硬上限），之后作废；分区超过这段时间的 battle 之后才提交的结果被作废（计 `abort_deadline_cap`，ERROR 带 battle_id）。主机掉电这一类原本可以凭「node_id 已被占用」提前放人，为了不误伤分区中还活着的原进程，统一交给硬上限。match 自己不可用超过 scene 续冻上限时，scene 按上限解冻，之后到的 COMPLETE 从战斗道具预留里扣（2026-11-10 起，不再按持有量夹紧）。
  - 「原地址 TCP 当场拒连 + 已同步镜像里不在册」按原进程已不在。窄窗口例外：分区中的原进程恢复后重注册失败（node_id 已被占用）、进入冲突停机，停听之后排空、补提交一轮（至多 15 秒）；这时它已不在册、原地址拒连，取证会判原进程已不在，ABORT 与它的最后一轮 COMPLETE 经同一把锁与终局主键竞争，先到者为准，结果对称。它恢复后 5 秒内的常规重放通常已先提交，只剩重放恰好全失败的情形。另：容器里 battle 进程已退、Pod 网络还在（端口回 RST）属于真的原进程已不在，按证据作废正确；分区若由防火墙以 RST 拒绝（而不是丢弃）造成、又同时挡住了 etcd，会被当成原进程已不在，常见的网络策略与故障注入都是丢弃，未单独处理。
  - 积压（2026-11-11 改：见下面「收尾补充」第 2 条）：一拍在预算之内把一条车道连续扫空，一条车道同时到期超过一页不再要隔几圈；上限不等式成立的前提从「车道没有积压」变成「恢复一拍预算清得完到期局」。清不完（单副本吞吐不够，或每拍两页都等满取证期限、SQL 也慢到用满一拍预算）、或 match / 它的库长期不可用时不保证，由每分钟巡检报「超期未作废」，加副本线性扩容；scene 按上限解冻，结算由战斗道具预留兜住。
  - 原件内容不合格的局（2026-11-11 改：见下面「收尾补充」第 1 条）：过了截止加宽限之后，battle 的下一次重放就在锁内写 ABORT，不再等到截止约 + 14 分钟。仍要等到硬上限的只剩版本错位类拒收（带本版本不认识的字段、结算格式版本不是 1、本版本读不到 Inbox 上限）：滚动升级时新版 match 可能接受它，给升级留窗口；可观测信号是 `abort_wait_battle_still_holds` 加 match 日志里同一 battle_id 的 `match_terminal_outcome_rejected`。
  - 别的副本给一局改取证排期的那一瞬恰好进锁的 COMPLETE（2026-11-11 已修，未编译）：`terminalFormationOnce` 锁外读成局只为找原票，原先整行比对，撞上排期改动就回 `original outcome commit not yet confirmed`（终局原提交尚未确认）、battle 5 秒后重放；现在比对忽略调度字段 `retry_at_ms`（`sameFormationIgnoringSchedule`），成员、身份、状态变了仍算并发变化。要比排期或租约的调用方各自在锁内比（到期恢复比观察值、提前作废 `checkWork`、人工处置比摘要）。回归 `TestSameFormationIgnoringScheduleOnlyIgnoresRetryAt`。
  - 「原进程已不在」不再凭一次观察作数（2026-11-12 已改，未编译；[battle-instance-loss-early-abort.md](./battle-instance-loss-early-abort.md) §4.3、§4.5）：同一个实例要有两次相隔不少于 30 秒的观察、期间没有亲口应答，才给出 `InstanceGone`；第一次观察回新取值 `InstanceGonePending`，下一次取证排在 32 秒之后。上一条的窄窗口由此关上。复核按实例记、各局共用，实例确认之后同实例的其余各局不再取证。观察另多一种旁证：K8s 里战斗服所在命名空间已没有存活的 Pod 持有原 IP。同一套旁证与复核也用于截止之前的提前作废（来源 `MATCH_INSTANCE_GONE_ABORT`），那条路径对原实例只做只读查询。
  - 所有 ABORT 现在都在同一事务里给每名成员写一份作废结算（同一文档 §5，2026-11-12）：「作废的局没有任何个人结算来源」不再成立，个人发件箱的积压读数包含这些行。
  - 帮会取消等证据期间每次重放都问一次 battle（帮会恢复器每 10 秒一轮；一次调用只问一次），不按到期恢复的 30 秒排期。
  - 发房失败后的单局入口（`globalAbortPrepared` → `RecoverExpiredOutcome`）取证不看排期，排期没到时可能多问一次 battle；频率由发房失败决定。
  - 老路径会把到已摘册端点的连接放回进程级缓存（2026-11-11 已修其中「新节点在同一地址上线却拿到旧连接」这一半，未编译）：玩家申请战斗票据（`globalRequestBattleTicket`）、观战、恢复路径对已摘册的 `TargetEndpoint` 调 `DialEndpoint` 时，连接仍会回到缓存，这一点没变。修的是新节点在同一 ip:port 上线时拿到旧连接：`NodeWatcher.Upsert` 与 `fullSync` 遇到新上线的条目（新 key，或同 key 换了 endpoint），丢掉这个 endpoint 上停在 TRANSIENT_FAILURE 的缓存连接（`discovery.dropStaleEndpointConn`），下次 `DialEndpoint` 新建连接，首个调用在 CONNECTING 里等建连。只丢 TRANSIENT_FAILURE 的：READY / CONNECTING / IDLE 的连接可能正被同一进程的在途调用使用（同一进程换 key 重新登记时旧 key 还在镜像里）；停在 TRANSIENT_FAILURE 的连接上调用本来就当场失败，丢掉不会更糟。同 key 同 endpoint 的重复登记（例如准入状态变化的 PUT）不算上线、不换连接。查状态与摘除在同一把锁里。回归 `internal/discovery/node_watcher_conn_test.go`（`TestNodeOnlineDropsTransientFailureConnToSameEndpoint`、`TestNodeOnlineKeepsHealthyConnToSameEndpoint`、`TestNodeReputSameEndpointLeavesCachedConnAlone`）。死端点的连接对象（K8s 里 Pod 重启换 IP 之后的旧地址多半不会再有节点上线）2026-11-11 起由巡检清掉（未编译）：每个 watcher 周期性全量同步之后调 `pruneUnlistedConns`，关掉「不在任何一份镜像里、超过 10 分钟没人拨、且不是 READY」的缓存连接；还在册的、最近拨过的（`DialEndpoint` 先刷新时刻再读缓存，刚交出去的连接一定不算久未使用）、READY 的（活着的长连接）都不动。回归 `TestPruneUnlistedConnsOnlyDropsIdleDeadEndpoints`。
  - `formationfix list` 翻页（2026-11-11 已修，未编译）：原先按会变的 `retry_at_ms` 翻页，翻页期间等证据的局被改了排期会在后面的页再列一次；现在 `ListStrandedFormations` 只按不变的 `battle_id` 翻页，不重不漏，`after_retry_at_ms` / `next_retry_at_ms` 保留不用（恒为 0）。圈定范围只有在途成局，按主键排序代价可以忽略。
  - （2026-11-10 核对）上一版这里登记的「`turn-battle-gap-closure.md` §11.2、`battle_freeze_hold_rules.h`、`work_owner.go` 的 `workReadyTicket` 注释、`global-match-hierarchical-pools.md` §5.2 仍是旧口径、待同步」已过时：四处都已改成取证、硬上限与 `ReadyAfter` 已接的口径，本轮只把其中「截止 + 13.6 分钟」改成两次访问延迟后的「截止 + 14.2 分钟」，并把 `turn-battle-gap-closure.md` 里 `TerminalOutcomeExpected` 的判据改写为 `autoTerminalOriginal`。
- **收尾补充（2026-11-11，未编译、未测试，待 Gemini）**，把上面残余里的两条做完：
  1. **原件内容不合格的局截止之后立即作废**（`authority/rejected_original_abort.go`）。battle 打完一局把终局冻结成一份原字节，之后只原样重放（`result_commit.h`），不会再算出另一份；原件被内容规则拒收（个人结算超过 Inbox 上限、成员或队伍与创建原件不符、逃跑 / 阵亡索引对不上、原字节解不开），这一局就永远提交不了 COMPLETE。修复前 match 只回 FailedPrecondition，battle 照旧重放、房间一直在，截止作废取证看到 PRESENT，只能等到硬上限，全员多冻约 13 分钟。现在过了权威截止加终局宽限之后，原执行实例的下一次重放（5 秒内）就在 COMPLETE 同一把原 P→formation→原票锁里经 `commitAbortTx` 写 ABORT（`source_kind = MATCH_REJECTED_ORIGINAL_ABORT = 6`，proto 追加），把 ABORT 回给 battle，battle 收尾删房；计 `global_flow_total{stage="terminal",outcome="abort_rejected_original"}` 并打带 battle_id 与拒收原因的 ERROR。条件全部在锁内复核：身份与成局一致（`placement_operation_id`、`target_instance_id`；别的实例或过期操作的原件说明不了原实例冻结了什么）、不是版本错位类拒收（`outcomeVersionSkew`：请求或结算正文带未知字段、结算格式版本不是 1、本版本读不到 Inbox 上限 —— 滚动升级时新版 match 可能接受，照旧等硬上限）、成局自动路径可裁决（`autoTerminalOriginal`）、已过截止加宽限（`terminalAbortDue`，与截止 ABORT 同一分界）。截止之前照旧回原件冲突。锁外校验就拒的原件走 `settleRejectedOriginal`（加锁、复读终局再判），锁内对照创建原件才拒的在 `commitBattleOutcomeLocked` 原地判。不新增持久列：battle 的重放本身就是持久的触发。
  2. **积压在一拍预算内清掉，清不完就报警**。车道页多回一个 `more`（`Store.RecoverExpiredOutcomeLanePage`：满页，或改了排期、游标回零值），恢复循环（`logic/global_outcome_recover.go`）只要本拍预算还够一页（`drainLanePageReserve` = 取证期限 + 1 秒）就接着扫同一条车道，直到没有到期局、车道页出错或预算不够；每圈第一拍的全量页仍紧跟第一页车道页，不被饿死。修复前一拍只扫一页（8 局），一条车道同时到期超过一页时后面的局要隔一两圈才轮到。一拍预算也清不完的积压由每分钟巡检报出来：`CountOverdueDeadlineAborts` 数「截止之后超过最晚落定时刻（`deadlineAbortOverdueMs`，即上式黑洞那一档，约 16.3 分钟）仍没有终局的可裁决在途成局」，写 gauge `match_global_deadline_abort_overdue_formations` 与 `match_global_deadline_abort_overdue_oldest_seconds`，大于 0 打 ERROR，2026-12-25 起由告警 `MatchDeadlineAbortOverdue` 报；形状合格却过不了原件核对的局（original_mismatch）也计在里面（永远不会自动落定，用 formationfix）。恢复循环节拍 `ExpiredOutcomeRecoverTick` 移到 authority，logic 直接引用，阈值与上限测试共用一份。
  - 测试（未运行）：`authority/rejected_original_abort_test.go`（纯函数 `TestOutcomeVersionSkewOnlyFlagsUnreadableVersions`；真 TiDB `TestRejectedOriginalTiDBBeforeDeadlineStaysRejected`、`TestRejectedOriginalTiDBAbortsOnReplayAfterDeadline`（锁外拒收与锁内拒收两类：过截止加宽限后重放回 ABORT、来源 6、formation 5、原票 4、没有个人来源、计数只加一次、再重放只回放）、`TestRejectedOriginalTiDBVersionSkewAndForeignIdentityWait`）；`authority/overdue_deadline_abort_test.go`（`TestOverdueDeadlineAbortsTiDBCountOnlyPastTheLatestSettleTime`）；`TestDeadlineAbortBoundsFitSceneFreezeHold` 追加「巡检阈值就是黑洞那一档」；logic `TestGlobalOutcomeRecoveryDrainsLaneWithinOneRound`、`TestGlobalOutcomeRecoveryStopsDrainingOnErrorOrLowBudget`、`TestGlobalOutcomeAuditReportsOverdueDeadlineAborts`。
- **Java 版**：待做。截止作废先取证（同一套证据取值与时间判据：硬上限 10 分钟、持有宽限 2 分钟、取证间隔 30 秒，排期写进 `retry_ms`；只凭注册中心查不到不算，gRPC 失败与超时不算「连不上」，只认另起 TCP 拨号被拒、且镜像已同步而原实例不在册；node_id 已被占用不单独算；取证不看排期、已有终局行不取证、帮会取消一次调用只取一次；取证单独建连、不进连接缓存；到期恢复一页里改了排期就从头重扫，2026-11-10 补）、「哪些局会有终局」一个判据（终局查询、截止 ABORT、帮会取消共用）、过截止的非 v1 成局停止续租、已建房票巡检按片分工、巡检计数与人工处置列表同口径；2026-11-11 补：原件内容不合格（非版本错位）的局过截止加宽限后收到重放即在锁内作废、恢复循环一拍在预算内扫空车道、「超期未作废」巡检报数。

### 13.4 评级与连续投榜

评级、对局摘要去重和连续来源 outbox 游标同一 SQL 事务；同对局不同内容拒绝。来源停止与新评级争同一 source 行锁，返回真实最终游标；停写后不再产生该代新 outbox。发送只从已确认游标的下一项顺发，重启沿原 request_id 重投。封榜前同时要求来源已停止且 committed_cursor=produced_cursor，再交通用排行榜验证预期游标。Java 使用原生 RankAdminService / Triple 20917、group rank 和按 full method 绑定的服务签名；不借用 Go gRPC 地址。

全球模式的 Kafka 结果位点只在 SQL 入账确认之后推进。Go 一次回调内最多重试原消息三次，仍未确认则不提交，由消费组 owner 保留原位点、退避后原地重调同一条（2026-11-12 起不再有关闭 reader 重建的旧循环，见 [kafka-bound-consumer-group.md](kafka-bound-consumer-group.md)）；损坏协议同样保留位点。Java 数据错误（含 SQLState 22/23）暂停分区并重试原记录，损坏协议关闭该轮，由既有监督器恢复。提交前崩溃由同一 SQL 入账摘要收据去重。显式旧兼容测试保留原“软评分跳过”语义，生产默认不可选择该策略；不能因一条未入账记录失败而提交后面的位点。

2026-11-06 负责人再次确认：解码失败和同局原字节冲突都保留位点、告警，等待人工处置，不能仅记日志后跳过。Go 单轮 `processResultRecord` 对这两类永久错误立即返回，不做三次业务重试；外层 consumer owner 仍按既有退避保留原消息，未处置前分区不能前进。保留 `decode_error` / `original_conflict` 指标及包含 topic、partition、offset 的 ERROR 日志；既有 `MatchResultConsumerLagging` 告警监视有积压分区的提交停滞。处置须在 topic 七天保留窗口内保全 Kafka 原字节和位置，核对同局 SQL 原件及摘要，再修复生产者或数据；没有确认入账收据前不得手工推进位点。此决定取代 `infra-reconnect-overview.md` R11 的“跳过并提交”方案；没有新增自动 ABORT、丢弃或毒丸表路径。

执行端创建收据在房间存活期间不能清理，包括超过原 deadline 仍等待结果确认的房间；离房后至少保留到 `max(deadline_ms, admit_before_ms) + 60秒`，两版同口径。原准入窗口结束不表示房间已结束，下一次准入清理不能遗忘仍活房间的 operation 和实例身份。

### 13.5 已有运行证据与明确边界

Go 全包真实 TiDB 运行见 `build/match-client-global-20261015/go-match-lease-5.log`（authority 57.481 秒、logic 54.996 秒、team 38.369 秒均通过）；包括原请求墓碑、Join/Cancel 并发、全组占用、原直接意图重放、失租后所有提交拒绝、评级事务与停写屏障。后续接受/拒绝并发和 Team 未知结果收尾的增量证据另附最终日志。

Java 隔离快照 `D:/luyuan/xuanming-server-mmo/build/match-global-20261015/tests-lease-focused-6.log`〔2026-12-08 更正：`D:/luyuan/xuanming-server-mmo` 指 Java 仓 `luyuan-java/xuanming-server-mmo`（AGENTS §9 按 GitHub 地址定位，不写死盘符）〕：16 模块构建通过，真 TiDB 9/9、PrepareBattle 45/45、CreationLedger 3/3，无跳过这些指定用例；完整模块回归单独登记，不把指定测试替代整包。客户端 `unity-team-file-3-results.xml`：59/59、0 跳过，包含 RegionProbe 7、真实 loopback GateTcp 生命周期 10、原子 Join 恢复文件 3、TeamClient 35、Commerce 恢复文件 4。恢复文件使用同目录原子提交、WriteThrough/Flush(true)、按原字符串 CAS 转换/删除；坏记录保留保护态。

这些是本机隔离依赖与确定性故障用例。尚未执行跨洲多进程完整匹配/发奖链、实机逐成员 RTT/断网恢复、持久数据升级灰度、机房容量/分区故障或两千万 CCU 压测；不据单元测试宣称全球上线容量或完整端到端强一致性已验收。首次切换须升级两版服务和客户端契约、明确停旧写者/排空旧 Redis 队列与评级迁移方案，旧权威与新 SQL 权威不能混写。

结果源的旧缺陷是 `BattleRoomManager::DispatchActivityResultDurably` 在 Redis 不可用或持久化失败时只尝试投递一次，Java 普通结果失败也只有兜底日志。第 13.6 节为全球模式增加独立于 Redis 投影的 broker 确认屏障；显式本地旧兼容模式不作为全球生产端口。Kafka 保留期仍为 7 天，须在保留窗口内消除消费积压；消费侧不跳位点和单元测试不能替代完整多进程发奖恢复验收。


2026-10-16 后续验证补充：Java最终指定真TiDB `tests-match-sql-final-9.log` 共12/12、0跳过，其中SQL10/10（含接受/拒绝并发互斥与失租写拒绝）、规范UUID128校验2/2；Go `go-authority-team-final-7.log` authority124.395秒、team50.382秒均通过，`go-global-entry-validation-8.log` 在入口SQL读取前拒绝空/非法/nil UUID，`go-vet-entry-final-8.log` 无诊断。两版源码默认生产端口保持SQL权威；原Redis故障模型的既有测试显式选择兼容端口，保留原断言，另增默认durable分支终态/UNKNOWN回归。

直接活动的客户端探测接线：GuildClient.StartTrial 与 RespondTrialInvite(accept=true) 都先经 GuildUiRoot 注入的 RegionProbe.Prepare 提交本人实测回执；发起者与每位同意者均不依赖曾打开排队页或加入普通队伍。换连接/Reset后的旧探测完成不会发业务RPC。普通队伍成员已有 TeamClient 后台探测，挑战发起/同意两侧均显式探测；GameClient每帧驱动测量。两版match均在全员profile有效前拒绝直接成局；过期或缺失不能用队长延迟顶替。Java帮会五活动原占位接缝由独立续批补齐，match入口本身的SQL验收不能替代该源端链路。


客户端直接活动补验：`unity-guild-final-5-results.xml` 实际201/201、0跳过（GuildClient142含新增2条，及前述匹配/Team/文件59）。相同轮次编译当前隔离runtime无错误；前一轮复制过程中遇到共享工作区SyncDigest构造接缝的中间快照，保留`unity-guild-final-4.log`，仅刷新外部最新原源后绿，没有覆盖/回退外部工作。

### 13.6 战斗结果提交点（2026-10-16，结果源修复实施中）

全球对局的结果日志提交点是 Kafka `acks=all` 的逐消息成功回执，不是客户端收到了胜负、producer 本地入队成功或 Redis SET 返回。结果 topic 部署必须三副本、`min.insync.replicas=2`，producer 幂等及 all ACK 不得静默降级；Kafka 提交只确认耐久结果日志，评级与帮会账本仍分别由 TiDB 事务和原 battle_id 摘要收据负责。

最终回合一次计算并固定原事件（包括 finished_at_ms）及原终局帧。成功回执之前保留原房间、拒绝新行动、按有限退避重试同一份字节；139/150、观战终态、个人结算的派发命令、房间删除均延后。个人结算的 pending 在结果第一次发送之前已落库，见本节末「2026-10-19 更正」。GetState/新观众首帧只能读取上一个非终态快照。回合终局和 deadline DRAW 共用此提交接缝，不能只修活动分支。未确认的旧发送可能实际已落 broker，重投允许重复但不能改结果；丢失响应不是输赢失败证明。

明确销毁不能在结果未知时先推 ABORTED 后再让原结果生效；停机断开待提交房间的连接，保留客户端 UNKNOWN 语义。进程在结果提交前崩溃仍可按未完成战斗处置；broker 已确认的原事件，其评分与帮会账本由 SQL 消费者幂等恢复，个人结算不由 SQL 恢复，靠发送前已落的 pending（2026-10-19 更正，原句「broker 已确认的原事件由 SQL 消费者幂等恢复」对个人结算不成立）。Redis 活动副本作为补拉投影保留，但单次无耐久投递不能构成生产成功。跨洲完整进程链和超过 Kafka 保留窗口的运营恢复仍须另验。

Go 全球启动在 matcher 和 RPC 准入之前同步核对结果 topic，独立于 RatingEnabled，失败拒启。Java match 在装配阶段做相同强核验，关闭评分消费也不绕过；battle 生产者只有核验后才发送。既有 RF1 topic 拒绝启用并要求人工迁副本，不自动降低要求；owner 显式固定 topic 级 minISR 至少 2（保留更高值）和 unclean election=false。Guild 消费者只验证既有 topic，不抢先建 RF1。

本机结果源回归：`tests-global-result-red-16.log` 在真实 Java RoomService+引擎上稳定复现“未确认已删房”（1条失败），`tests-global-result-focused-17.log` 46/46通过；扩展 `tests-global-result-policy-18.log` 85/85、0跳过，包括真实房间4条、Kafka传输29条、活动投影19条、topic策略15条、消费运行时18条。Go `go-match-topic-final-12.log` 全包及对应 build/vet 通过，覆盖生产入口预检；完整 Java 模块和 C++ 构建另附最终证据。个人 BattleSettlementData 的完整资产载荷不在 BattleResultEvent 中，这个结果确认屏障不等于普通掉落与玩家存盘整链的原子提交证明。

2026-10-16 Java最终模块补验：隔离副本 `tests-global-result-all-final-26.log` 的12模块test reactor成功，5313总项中4862实际通过、0失败/错误，451项既有门控集成未运行；match为1468通过/303未运行，battle为525通过/19未运行。结果屏障4、活房创建收据5、topic策略15、消费运行时19、Kafka发送29、活动投影19共91项实际通过，952源文件与当前Java主仓SHA对账一致。`java-match-result-final-proof-20261016.json`记录逐模块数字与源码摘要。前序完整回归保留RF1旧fixture、API fork异常和EVALSHA旧mock的红日志；API最小5/5、四个mock夹具37/37绿后才恢复完整回归，没有放宽生产RF3/ISR或请求截止断言。本轮没有执行真实3broker战斗结果完整进程链，默认门控未运行不算通过；普通R07个人结算与多区域故障、容量边界维持本节上述限制。

**2026-10-19 更正：个人结算的耐久提交点前移到结果发送之前**（审计 social-match-battle#2，见 [data-overwrite-rollback-audit-20261018.md](data-overwrite-rollback-audit-20261018.md) §2.4）

- **原结论与代码不符。** 上文说「broker 已确认的原事件由 SQL 消费者幂等恢复」，这只对评分与帮会账本成立。`match_battle_settlement_source` 只归档个人结算来源，没有任何读者，不会补发个人结算。
- **旧代码的走向：**
  - 个人 pending 只在 all ACK 之后由 `FinishBattle` → `DispatchSettlementDurably` 写入。
  - 停机时 `AbortAllRooms` 先 `StopResultCommits` 再清房，框架随后 flush producer。结果到了 broker，评分与帮会历练照常入账，个人结算却永不派发。
  - 回执处理前崩溃，同理。
- **修复（C++，2026-10-19，未编译、未测试，待 Gemini 验证）：**
  - 结果第一次发往 broker 的前置条件，改为全部成员的个人结算已写进 R07 pending。由 `ResultCommit::BeginStaging` / `FinishStaging` 把关，`BattleRoomManager::StagePersonalSettlements` 按成员 EVAL 原 `kSetPendingSettlementScript`。
  - 字节统一取 `BuildPersonalSettlementPayloads(冻结原件)`。
  - 回执之后，`FinishBattle` 走 `DispatchStagedSettlement`：只投 SceneCommand、登记发件箱，不再改写 pending。原因是回执前 scene 可能已应用并销账，改写会让 pending 复活，玩家重复领奖。
  - 停机与崩溃都不删已落的 pending，由 scene 登录钩子或冻结到期补读应用，账本与锁照常判重。
- **语义变化（有意接受的代价）：**
  - 结果最终没有进入 broker 时，个人奖励照常应用，评分与帮会历练不计，即「奖励有、评分无」。这包括发送前崩溃，以及一直未确认之后的停机或崩溃。
  - 反方向的「评分有、奖励无」，原先每次带在途结果的停机都会发生，现在不再出现。
  - scene 可能先于回执应用个人结算（玩家重登、冻结到期补读）。回执后的派发命令按账本与 `battle:lock` 判重，不会重复发奖。
- **可用性变化：** 确认模式在 zone Redis 不可用时，不再降级为「不落库直接发」，结果发送等 Redis 恢复后再进行。这期间房间保留、拒绝新行动，与等 broker 回执同一形态。
- **未变的残余：**
  - pending 每玩家单槽，下一局覆盖上一局（turn-battle-gap-closure.md §9.3 残余）。
  - battle 节点的 Redis / Kafka 编排没有单测接缝。停机与崩溃场景只有纯状态机单测，以及 PROGRESS 同日条目里的可选冒烟步骤。
- **Java 版**（0.1.0-SNAPSHOT）：只读核实，`BattleRoomServiceImpl` 同样在回执后才落 pending，`abortAll` 不派发，**待做**。

**2026-10-19 修复：落库重试只写没落定的成员，轮次设上限**（第二轮审计 r2-battle#1、r2-battle#4，见 [data-overwrite-rollback-audit-r2-20261019.md](data-overwrite-rollback-audit-r2-20261019.md) §3.3、§3.4；C++，未编译、未测试，待 Gemini 验证）

- **r2-battle#1（上一段修复的缺陷）**：落库重试轮原来对全部成员无条件 SET。第 1 轮已写进去、随后被 scene 应用并销账的成员，pending 复活，下次登录重复领奖。
  - `ResultCommit` 按成员记结论。`UnstagedMembers` 只剩没拿到确定结论的成员，`FinishStaging` 只移出本轮落定的成员，后续轮次只写其余成员。
  - 结论未知（空应答、ERROR、命令没发出）的成员下一轮照写。命令其实执行过的情形，由新脚本 `kStagePendingSettlementOnceScript` 判出：同一条 Lua 先查本局落库标记 `battle:settlement:staged:{battle_id}`（SET，成员为 player_id），标记在就返回 2、不重写。标记与 pending 两键在同一条脚本里写下，销账不碰它。全部落定后 battle 立即删除标记；停机、崩溃、轮次用尽留下的 24 小时后过期。
  - 没有采用「`battle:lock == battle_id` 才写、锁不在按已收尾」。全球模式下锁在落库前就可能合法缺席：续期没落地时战斗中途自然过期；整场期限到时 scene reaper 先条件删锁；重试轮拖过期限 + 60s。按已收尾处理会静默丢掉合法结算。所以锁不在时照写，与改造前一致。只有锁属于别的局时不写（返回 3）：scene 的派发路径（在线时 InBattleComp 不符、或无组件时锁值不符 → 销账；离线暂存锁不符 → 销账）本来都会丢弃这一局的结算；不看锁的登录钩子（`CheckPendingSettlementOnEnter` → `ApplyPendingSettlement`）与冻结到期补读，改造前在旧局写下、新局覆盖之前原本可能应用它，现在为了不让旧局覆盖新局的单槽 pending 而有意放弃（2026-10-22 措辞更正：原句「scene 每条路径本来都会丢弃」不准确）。
- **r2-battle#4**：落库轮次上限 `kMaxStagingRounds = 24`，只数 Redis 连得上时开出的轮，配合 1→30s 退避约 9.5 分钟。（2026-10-22 起改为快慢两段重试 + 6 小时总跨度，见下段「2026-10-22 修复」；本条以下三点里「到上限」均读作「到总跨度上限」。）
  - 到上限后不放弃落库直接发结果（那会退回上一段的原缺陷），终局保持未知。打一次 `metric=battle_personal_settlement_staging_exhausted`，并逐个列出没落定的成员。
  - 房间移出提交 pump，但留在房间表里：结果不发、DestroyBattle 不作废、新行动照旧拒绝。
  - 节点因此不会自然排空。值班排除 zone Redis 故障后按下段「2026-10-22 修复」的三步收尾（先排空、等其余房间打完、再删 GameServer；原写的「直接删除该 Pod」会误伤同节点正在打的房间），最终由 `AbortAllRooms` 清房：已落定成员照常应用，没落定的按作废处理，与 r2-battle#2 是同一个残余。值班查询登记在 `deploy/k8s/asset-channel-alerts.yaml` 文件头。
- **残余**：battle 节点单边连不上 Redis 超过 24 小时，标记会过期（2026-10-22 已由 6 小时总跨度堵上，见下段）；按命令粒度的 ACL 误配置（放行 SET、拒绝 SADD）；Redis 主从异步复制丢掉已确认的写，与销账丢失同属既有一类。
- **Java 版**：确认模式落库尚未实现（见上一段「待做」），实现时要同时满足这两条。

**2026-10-22 修复：落库重试先快后慢、6 小时总跨度兜底，滞留房间周期提醒**（上段 r2-battle#1/#4 修复的评审改进项；C++，未编译、未测试，待 Gemini 验证）

- **墙钟跨度上限（堵住真实缺口）**：上段的上限只数 Redis 连得上时开出的轮，没有墙钟上限，标记 TTL 能否兜住取决于连通性。时序：某成员上一轮已执行但应答丢了，标记里有他；随后 battle 单边断连或 Redis 反复闪断，凑满 24 轮的跨度超过 24 小时；期间 scene 应用并销账；重连后标记已过期、锁也已随销账删掉，下一轮照写，pending 复活，登录时重复发奖。
  - `ResultCommit` 在第一次问起落库时（`ExhaustStagingIfOverdue` / `BeginStaging` 的第一次调用，用调用方传入的 steady_clock 时间点，不读墙钟）记下跨度起点；满 `kMaxStagingSpan = 6h` 即不再开轮。
  - `StagePersonalSettlements` 先判跨度、再查 Redis 连通性：Redis 一直断着也会到点判用尽、出告警。有轮次在途时不判，等它的回复到齐（可能恰好落定）。
  - 推导：标记 TTL（`kStagedSettlementMembersTtlSec` = 24h）从最后一次写入算起，写入不早于跨度起点，所以跨度只要小于 TTL，任何一轮开出时标记必然还在。取 6h，留 4 倍余量（Redis 主机墙钟跳变、命令在输入缓冲里滞留）。`battle_room_manager.cpp` 的 `static_assert(kMaxStagingSpan * 4 <= TTL)` 与单测 `StagingSpanLeavesStagedMarkerTtlMargin` 守住这个关系。
- **有界自动恢复**：上段 24 轮快速重试用尽即永久停住，Redis 恢复后也只能人工删 Pod 收尾（没落定的成员作废、结果不发）。有了本局落库标记，重写不会复活 pending，停住保证的只是有界，不是正确性。
  - 现在前 `kFastStagingRounds = 24` 轮按 1→30s 退避（第 24 轮在第 1 轮之后约 571s 开出），之后每 `kSlowStagingRetryInterval = 5min` 一轮，到 6h 总跨度才最终判用尽。6 小时里共 94 轮（快速 24 + 低频 70），每轮只写没落定的成员，对 Redis 的压力可以忽略；次数、退避、总时长都有界，仍满足 AGENTS §11.3。
  - zone Redis 故障排除后结果自动发出，不需要人工处置。
- **周期提醒**：上段的 `staging_exhausted` 每房间只打一行，值班查询窗口一过就再无信号。积压报数定时器（60s，只绑 `weak_ptr<自己>`）每轮先调 `ReportExhaustedStagingRooms`：从房间表现数总跨度用尽的房间，不为 0 就打 `metric=battle_personal_settlement_staging_exhausted_rooms count=N node_rooms=M`，battle_id 列表只放正文、不作 label。它不依赖 Redis；判用尽时会补装定时器，Redis 从没连上、没开过轮的节点也照报。值班查询改为按这一条判，房间清掉之前一直会响。
- **处置改为三步**（原写的「排除 Redis 故障后删除该 Pod」会把同节点上正在打的房间一起作废）：先排除 zone Redis 故障，然后
  1. `kubectl -n mmorpg-infra label gs <name> mmorpg.io/drain=true`（`cpp/nodes/battle/main.cpp` 的 `kAgonesDrainLabelKey`；进程 5s 内读到后拒绝新房间）；
  2. 等提醒行的 `node_rooms` 降到与 `count` 相等，即其余房间都已打完（单局上限 = match `BattleMaxDurationSeconds`，默认 300s）；
  3. `kubectl -n mmorpg-infra delete gs <name>`，优雅停机由 `AbortAllRooms` 清房。
  - 非 Agones 的 Deployment 形态（只用于验证 / 回退）没有排空标签，新房间会继续进来，第 2 步等不到，只能择低峰删 Pod。
  - 同一说明写在 `deploy/k8s/asset-channel-alerts.yaml` 文件头与 `battle_room_manager.h` 的 `AbortAllRooms` 注释。
- **措辞更正**：上段与 `settlement_outbox.h` 里「锁属于别的局时 scene 每条路径都会丢弃这一局的结算」已改准。派发路径会丢弃（在线时 InBattleComp 不符、或无组件时锁值不符 → 销账；离线暂存锁不符 → 销账）；登录钩子（`CheckPendingSettlementOnEnter` → `ApplyPendingSettlement`）与冻结到期补读不看锁，改造前旧局写下、新局覆盖之前原本可能应用，现在为了不覆盖新局的单槽 pending 而有意放弃。battle 的 `battle_personal_settlement_superseded` 日志同步改写。
- **测试**（注入时间点，不依赖墙钟）：
  - `turn_battle_engine_test`：`BattleResultCommit.StagingContinuesWithSlowRetriesAfterFastRounds`、`StagingStopsAtTotalSpanWithoutReleasingResult`、`StagingSpanExpiresWithoutOpeningRedisRounds`、`StagingRoundsStayBoundedAcrossTheWholeSpan`、`StagingSpanLeavesStagedMarkerTtlMargin`；编排接缝 `StagingRoundTally`（每轮成员在开轮时定下、每名成员只记第一次回复、恰好收口一次）由 `BattleStagingRoundTally.*` 覆盖，其中一条把它与 `ResultCommit` 按生产编排组合：只对没落定的成员开下一轮、全部落定才放行。
  - `bag_test` 真 Redis：`PendingSettlementContract.ConfirmedStagingPartialWriteOnBrokenIndexSettlesNextRound`。积压索引被写成字符串时 ZADD 报 WRONGTYPE，脚本回 ERROR，但 pending 两键与标记已写；下一轮返回 2，pending 不变。这是脚本「ZADD 放最后」的运行证据。
- **残余**：
  - 全球局落库晚于冻结到期时，在线成员的结算会在派发时被删除：在线且无 InBattleComp、锁不在 → `AckSettlementPending` 规则 2 → `ClearPendingSettlementIfMatch`（`player_battle.cpp` 约 :2094-2100）。上段「锁不在照写以免丢合法结算」只对离线玩家成立。与 [data-consistency-guarantee-map-20261020.md](data-consistency-guarantee-map-20261020.md) 的 cross-service-assets#1 同一分支、同一根因；另有会话在修，截至本段写入时 `player_battle.cpp` 这段未改。后续可评估该分支在 `pending:id` 等于本局时改走补应用、不再直接销账。
  - 在途轮次一直不回复（连接挂死而没断开）时既不开新轮也不判用尽、不出提醒，靠 hiredis 连接的存活探测摘连接、回调拿到空应答后收口。
  - 落库编排本身（按成员 EVAL 与 KEYS/ARGV 顺序、落定后 DEL 标记、用尽时移出 pump、周期提醒）仍在两个单例里，没有端到端单测；替代验证是上面的状态机与接缝单测、真 Redis 脚本契约，以及 PROGRESS 同日条目里的可选冒烟。
  - 序列化失败 / 成员对不上的「终局未知」占位房间同样会滞留在节点上，只有一次性日志，不在周期提醒里（程序缺陷类，非本条范围）。
- **Java 版**：确认模式落库仍待做（Java `PARITY.md` 已把 §2.4 登记为待做，不另起一行），实现时一并满足跨度上限、低频重试与周期提醒。

**2026-10-22 修复（评审补）：锁不在时看 pending 槽归属；滞留提醒覆盖所有排不空的房间；低频阶段落定额外报数**（上段 r2-battle#1/#4 改进项的评审意见；C++，未编译、未测试，待 Gemini 验证）

- **锁不在照写会旧盖新（评审 must_fix）**：「锁不在照写」不看 pending 槽当前属于哪一局。时序：B1 落库时成员 X 一直没写进去（battle 单边连不上 zone Redis，或该节点命令持续报错）；X 的冻结在 B1 截止时解除，接着打完 B2 并下线；B2 的 pending 两键已写、还没消费，锁 B2 在期限 + 60s 后自然过期；B1 恢复后再开一轮，锁为 nil，照写，B2 的 pending 被 B1 覆盖；B2 的发件箱探测到 `pending:id ≠ B2`，按已销账停投，B2 奖励永久丢失。上段的低频阶段正是为长时间故障后自动恢复设计的，它把这个窗口从约 9.5 分钟拉长到 6 小时，恢复后最常见的情形就是覆盖。
  - 修法：`kStagePendingSettlementOnceScript` 在锁判定之后、第一条 SET 之前加一条守卫，锁不在且 `pending:id` 属于别的局时返回 3、不写。锁 == 本局时照旧覆盖：锁证明本局是当前局，槽里如果是别的局只会更旧。锁不在而槽空、或槽已属于本局（scene 离线暂存写过同一份）时照写。
  - 返回 3 之后本局对 X 的派发都碰不到 B2：在线派发的条件销账只删 `pending:id ==` 本局的记录，离线暂存锁不在时什么都不写，发件箱按 `pending:id ≠` 本局停投。
  - 代价：锁不在而槽里恰好是更旧一局（已应用、等落盘销账；或被冻结 / 封禁暂缓应用）时，本局对该成员的奖励放弃。单槽 pending 下两局只能留一份（turn-battle-gap-closure.md §9.3 残余），这里选不覆盖，资产路径 fail-closed。battle 日志 `battle_personal_settlement_superseded` 的说明同步改写。
  - 上两段里「锁不在时照写」都读作「锁不在且槽空或属于本局时照写」。这条路径在 HEAD 已提交代码里是全球主路径；并行 v1 终局接缝落地后，只剩 `outcome_protocol` 0 的房间可达。
  - 测试：`bag_test` 真 Redis 新增 `PendingSettlementContract.ConfirmedStagingWithoutLockNeverOverwritesAnotherBattlesPending`：锁不在、`pending:id = 999`、blob 已在时返回 3，blob、id、索引成员都不变，标记里没有该成员；锁 == 本局时覆盖；锁不在而槽属于本局时照写。修复前第一步返回 1、三条值断言全红。静态用例 `ConfirmedStagingDecidesBeforeAnyWriteAndMarksAfterPending` 增加「槽位守卫早于两条 SET」与「只有锁判定、槽位守卫两处 return 3」的断言。
- **滞留提醒覆盖所有排不空的房间（评审 should_fix）**：上段的周期提醒只数落库用尽的旧协议房间。另两类同样滞留，节点同样排不空，却只有一次性日志：
  - 并行 v1 轨道的房间：SQL 终局重试到 6 小时上限（或终局原件生成失败）后 `outcomeExhausted = true`、移出 `sqlOutcomeRooms_`，`HandleDestroyBattle` 对 v1 直接返回；
  - 序列化失败 / 成员对不上的占位房间。

  同节点只要有这两类房间，处置第 2 步「等 node_rooms 降到与 count 相等」永远等不到。并行 v1 改动落地后新全球局一律走 v1，原提醒只剩旧协议房间。现在 `ReportExhaustedStagingRooms` 按 `turnbattle::ClassifyStuckTerminal`（`result_commit.h`）一起数：同一行 `metric=battle_personal_settlement_staging_exhausted_rooms`（名字不改，值班查询不变）增加 `sql_unconfirmed=`、`placeholder=`、`stuck_total=`（三者之和）；`count=` 仍是落库用尽的房间数；正文每个 battle_id 后带类别。处置第 2 步改为等 `node_rooms` 降到与 `stuck_total` 相等。v1 判用尽、原件无效与占位创建时都补装报数定时器：v1 房间不走 R07 落库，只跑 v1 的节点此前从不装填。`deploy/k8s/asset-channel-alerts.yaml` 文件头与 `battle_room_manager.h` 的 `AbortAllRooms` 注释同步改。上段残余最后一条（占位房间不在周期提醒里）随之关闭。
  - 测试：`turn_battle_engine_test` 新增 `BattleStuckTerminal.ClassifiesEveryRoomThatCannotDrain`；改回只看 `StagingExhausted` 时，v1 与占位两条断言转红。房间表循环与日志拼接仍在单例里，没有端到端单测。
- **低频阶段落定（评审 should_fix）：cross-service-assets#1 是低频阶段生效的前置条件**。低频阶段从第 1 轮之后约 571s 起，而整场期限不晚于成局后 300s，所以低频阶段才落定的局，结果派发时各成员的冻结必然已解除。派发时仍在线、没有重登的成员（无 InBattleComp、锁已不在），已落库的 pending 会被 `AckSettlementPending` 规则 2 直接删掉、不应用（上段残余第 1 条）。改造前这种房间会停住，已落定成员的 pending 留到下次登录再应用。所以 cross-service-assets#1 的修复（`pending:id ==` 本局时改走补应用、不再直接销账）落地之前，低频阶段对在线成员是净损失。
  - 那条修复落地之前，`OnPersonalSettlementsStaged` 在低频阶段落定（`StagingFailures() >= kFastStagingRounds`）的那一刻打一行 `metric=battle_personal_settlement_staged_late battle_id=… failed_rounds=…`，正文列出整局成员的 player_id（派发对所有成员同时发生，风险不只在最后落定的几人），供事后按 scene 账本对账补偿。值班查询登记在 `deploy/k8s/asset-channel-alerts.yaml` 文件头。
- **本批未做**：评审 test_gaps 里「battle 编排没有端到端单测」（`StagePersonalSettlements` 改为遍历 `personalSettlementPayloads`、删掉 `RetireExhaustedStaging` 里的 `EnsureSettlementBacklogReporter` 都不会红）仍是残余：两处编排都在单例里，要先把 Redis / Kafka 接缝抽出来，超出本批范围。真 Redis 用例在没设 `MMORPG_TEST_REDIS_ADDR` 时 SKIP，Redis 7.2 与 8.x 两轮验收里 SKIPPED 算未通过。
- **Java 版**：确认模式落库仍待做，实现时一并满足槽位守卫、三类滞留提醒与低频落定报数。
- **滞留房间改为 PromQL 告警（2026-11-27）**：现行代码只剩 v1 轨道，提醒由 `BattleRoomManager::ReportStuckOutcomeRooms` 按 `OutcomeStuck`（`outcomePending && outcomeExhausted`）现数，行名 `metric=battle_personal_settlement_staging_exhausted_rooms` 不变。同一判据在抓取时导出为 gauge `battle_sql_outcome_stuck_rooms`，房间总数导出为 `battle_rooms`（即提醒行的 `node_rooms`）。告警改成 PromQL `BattleSqlOutcomeRoomsStuck`（`deploy/k8s/battle-settlement-alerts.yaml`，critical，`max by (namespace, instance) > 0` 持续 1 分钟），原来 `asset-channel-alerts.yaml` 头注释里的 LogQL 值班查询删掉。改的原因：Loki ruler 一直没接线，那条查询不会自己响。处置第 2 步改为看同一 instance 的 `battle_rooms` 降到与 `battle_sql_outcome_stuck_rooms` 相等。提醒行仍在，滞留的 battle_id 只在它的正文里。


帮会历练先在全员原账号／归属修订的角色首锁与帮会锁下持久launch原件，之后才能调用全球Match。全球`StartActivityBattle`要求非零`request_id`与服务端`activity_context.launch_request_id`相等；规范完整Start正文继续作为kind=2、owner=原guild、request_low=原request的永久`match_direct_intent.payload`，不得在超时后换请求、名单或周期。

`CancelActivityBattle`覆盖完整原Start，独立`MMORPG_MATCH_INTERNAL_SECRET_GUILD`配置在main显式注入。请求以caller=guild、方法`/match.MatchInternal/CancelActivityBattle`签名；回复以caller=match、同方法加`/reply`签名，且`request_digest`绑定清空外层auth后的原Cancel摘要。缺密钥、权威SQL或有效证明拒绝；客户端会话入口也拒绝。Start的未签名formation_state仅供信息，不能授权帮会清角色锁。

Cancel与ReserveDirect在同一direct主键事务锁上二选一提交：Cancel先赢在零battle行写永久cancelled墓碑，迟到Start无论预检是否完成都不得越过；Reserve先赢后Cancel只返回原固定battle_id和真实formation状态，不调用运行时、不把取消请求冒充战斗已经中止。相同请求重放只认原完整正文，不同正文拒绝。Commit未知不签成功回执，重放同一原件消歧。帮会只有验证后的零battle取消墓碑，或formation=5的安全中止收据，才同本地原件事务持久回执并终结ACTIVE参与索引；formation=1..4继续保留或等待真实结果。既有EXPIRED允许迟到结果，因此不能当安全中止。新回归源码区分纯鉴权、真实TiDB墓碑／并发与完整运行链；本批尚未运行编译和这些回归。

**2026-10-23 修复：停机 / 崩溃后同局成员结算对称、帮会历练占用有出口**（第二轮审计 r2-battle#2、r2-guild#1，见 [data-overwrite-rollback-audit-r2-20261019.md](data-overwrite-rollback-audit-r2-20261019.md) §3.4、§3.7；负责人 2026-10-23 拍板首发开全球匹配后两条均为上线阻塞；C++ / Go，未编译、未测试，待 Gemini 验证）

- **复核（按当前工作区）**：两条同根，battle 实例在「终局已定、还没可靠发出」之间消失，下游没有出口。审计依据的是 HEAD 已提交代码：全球局走旧协议确认模式（R07 pending 逐成员落库后才发 Kafka），落库做到一半停机或崩溃即同局不对称；match 编队到 formation=4 之后没有任何迁移。当前工作区里，下文「2026-10-23：已开局后丢失终局的恢复接缝」一节（并行轨道，未提交、未验收）已把全球局改为终局协议 v1，结构上闭合了两条的主路径：
  - **提交点**：battle 在任何个人副作用之前，把冻结的完整原件（含全员个人结算）交给 match `CommitBattleOutcome`。match 在原 P→formation 锁内用一个 SQL 事务写下 COMPLETE、全员个人结算来源、结果与个人两个发件箱，formation 置 4（`completion.go`）。发件箱逐行按 `next_retry_ms` CAS 认领，多副本对同一行同一时刻只有一方投递；个人结算经 PlayerInbox 永久收据去重，只有 APPLIED 才销账（2026-12-07 起另有一种终局：角色已删除，销成 `dispatch_state=3`，见本文末同日一节）；评分与帮会按 battle_id 幂等消费。v1 房间不写 R07 pending，也不发个人直投（`FinishBattle` 对 v1 只推公共终局帧）。所以没有「A 已领奖、B 永不结算」：要么全员都有持久来源、由存活的 match 副本补完，要么全员作废。
  - **作废**：没有 COMPLETE 的局，权威截止之后由 `RecoverExpiredOutcomes`（state 2/3/4，各副本都跑）或帮会重放原 Start 的 `CancelActivityBattle`（`direct_cancel.go` → `abortTerminalTx`），在同一主键上原子提交 ABORT：formation 4→5、全员原票置 4，同一事务。迟到的 COMPLETE 只能读到 ABORT。正面证据是「数据库时间已过权威截止，且该主键下没有 COMPLETE」，不依赖 battle 进程，也不看注册中心（与 social-match-battle#0 同一判据，不把实例 UUID 消失当证据）。截止前的任何一次超时、失联都只记 UNKNOWN。
  - **match 只发 v1**：`gather.go` 发 Create 前固定 `OutcomeProtocolVersion=1`，只经 `SaveSupportedIntent` 持久 v1 原件（`SaveIntent` 已没有生产调用方）；`global_match.go` 的恢复也只重放 v1 原件。审计所指的旧协议确认模式房间，match 侧不再产生。
- **本批补的缺口**：
  1. **battle 优雅停机补一轮有界提交**（`battle_room_manager.cpp` 的 `BeginRoomShutdown` / `CanFinishShutdownOutcomeFlush` / `StopSqlOutcomes`，`main.cpp`）。原来 `AbortAllRooms` 一进来就装 v1 停止闸、清空待提交集合，停机前一刻打完、又恰好没有在途提交的局再没有机会提交，只能等 match 截止后判 ABORT，全员白打一局（结果对称，但丢了一局合法终局）。现在：
     - 终局已冻结、还没拿到 SQL 决定、也没判用尽的房间（`turnbattle::NeedsShutdownOutcomeFlush`）立即续发一次，不打断在途的那次（它的下次尝试时刻也清零，见下文「2026-11-05 修复」）；
     - Node 排空谓词（`SetShutdownDrainComplete`）等它们拿到 COMPLETE / ABORT，有界于 Node 排空预算 15s（`node.cpp` `kShutdownDrainBudget`），battle 的 `terminationGracePeriodSeconds`（`tools/scripts/lib/k8s_client_entry.ps1` 的 `New-BattleFleetYaml` 默认 30s）覆盖这段等待；没有待提交终局的停机不多等；
     - 停止闸移到拆除前钩子（`SetBeforeTeardown`，维护流程是 `SetMaintenanceRelayStop`），并对仍没落定的局逐局打 `metric=battle_sql_outcome_unflushed_at_shutdown battle_id=…`（battle_id 只进正文）。值班按 battle_id 查 `match_battle_completion`：有 COMPLETE 由发件箱补完，没有则截止后 ABORT。停止闸之后仍可能有在途调用的失败回调到达：`node.cpp` 的 `FinalizeTeardownInLoop` 第一次进入就调拆除前钩子，之后才等 `GrpcClientLocalCompletionsDrained()`；这些回调由 `outcomeStopping_` 吞掉、只打 `event=battle_outcome_reply_after_stop`，不产生副作用。停止闸之后不要再加有副作用的终局逻辑（2026-11-05 更正：原文写「此刻在途调用的失败回调已跑完」，不成立）；
     - 排空窗口内到达的 COMPLETE 按原回复处理收尾删房（lifecycle 已 Stop，删房只记账、不回 Ready）。还在打的 v1 房间没有终局可交，照旧作废，由 match 截止后判 ABORT。
     - 崩溃路径不依赖本进程：COMPLETE 已落库的由 match 发件箱补完，没落库的截止后 ABORT。
     - **2026-11-05 修复（r2-battle#2 评审）：只有真正发出才推后下次尝试。** `PumpSqlOutcomes` 原来一进来就把 `nextOutcomeAttempt` 推后 5s，之后才查密钥与 READY 的 match 通道。停机补提交时 match 刚滚动重启、battle 的通道还在 CONNECTING（`GetState(true)` 才刚触发连接），通道几百毫秒后就绪也要白等 5s；在 15s 排空预算、match 调用截止 7s 的组合下，能发的次数被压到 1~2 次，补提交更容易落空、变成截止后整局作废。现在缺密钥、没有 READY 通道、签不出都不算一次尝试，下一拍（`sqlOutcomeTimer_` 每秒一拍）再试；真正发出时才在发送之前记下在途状态与下次尝试时刻（`SendSqlOutcome`）。挑通道抽成 `PickSqlOutcomeSend`（返回发送函数，每次调用随机发往一个 READY 副本；没有 READY 副本就返回空），单测经 `BattleRoomManagerTestAccess` 换成替身。
       同日对这一条做了第二轮评审，按评审又改了三处：
       - **每拍只挑一次通道。** `PumpSqlOutcomes` 拆成两遍。第一遍按冻结时长推进全部房间的越界 / 放弃，并收集这一拍到期的局。这一遍与能不能发无关，每拍都走完：要是没有 READY 通道就整轮跳过，match 长期不可达时房间永远走不到放弃那一步。第二遍才查密钥，并且只调一次 `PickSqlOutcomeSend`。原来每局各扫一遍 match 注册表，而泵除了每秒一拍，每次 `BeginResultCommit` 也会调一次，所以 match 断开期间的扫描量是「待提交数 ×（1 + 每秒打完的局数）」。现在每拍至多扫一遍，没有到期的局时不扫。
       - **恢复时的积压按每拍上限摊开**（`kSqlOutcomeSendsPerPump` = 64，停机排空窗口外）。旧代码每查一次就推后 5s，待提交房间按冻结时刻碰巧散在 5 个相位上（慢速重放散在 60 个相位上）。只推后真正发出的局之后，match 全部不可达期间积下的终局会在恢复后第一拍一起发出（慢速重放的也在内），多个 battle 副本同时打向刚恢复的 match，突发比原来大 5～60 倍。现在每拍至多发 64 局，最早到期的先发：从没发过的局到期时刻是初值，排在最前，所以每一局都轮得到。发出的局各按自己的发送时刻推后，之后的重放也就错开在不同的拍上。代价是恢复后积压要多拍才能发完（积压 2000 局约 30 拍），这期间排在后面的局，结算晚到几十秒。64 是估算值，没有压测数据，match 提交吞吐实测之后再调。上限按拍算，`BeginResultCommit` 也会立即泵一拍，所以恢复期每个 battle 副本每秒至多发 64 ×（1 + 每秒新打完的局数）局。
       - **停机排空窗口内不推后、不设上限**（`outcomeShutdownFlush_`，`BeginRoomShutdown` 置位，只升不降）。原来 `AbortAllRooms` 只清零不在途房间的下次尝试时刻。在途那次是窗口之前按 5s 推后发出的，match 副本滚动重启时它很快回 GOAWAY / UNAVAILABLE，回调只清在途，于是在 15s 预算里白等最多 5s，浪费的还是本条要消除的那段时间。现在在途那次的下次尝试时刻也清零。窗口内要补提交的局（同一判据 `NeedsShutdownOutcomeFlush`）发出时不推后：在途闸挡住重复发送，这次没拿到决定（失败或 UNKNOWN）就在下一拍换一个 READY 副本重发，每局每秒至多一次，有界于排空预算。窗口内也不受每拍上限约束，因为预算内拿不到决定的局会在截止后整局作废；这时的突发只来自正在停机的副本。窗口外的失败照旧按 5s / 60s 推后，不会每拍重发。
       - **2026-12-11 修订：「READY 的 match 通道」改为「能发的 match 通道」。** `PickSqlOutcomeSend` 改经 `SendableGrpcNodes`：有 READY 只挑 READY，没有再挑 IDLE / CONNECTING（调用排在通道上，连上即发），TRANSIENT_FAILURE 不挑，全不能发时返回空。match 约 15 分钟换一次连接（GOAWAY `max_age`），换后通道回 IDLE、不自己重连；只认 READY 时那一拍白白跳过，上文「通道还在 CONNECTING、几百毫秒后就绪」的情形现在当拍就发出。上文与下文冒烟步骤里「没有 READY 通道」一律读作「没有能发的通道」：match 停着时通道拒连、进 TRANSIENT_FAILURE，仍是每拍再挑、不推后，冒烟步骤不变。代价：对端拒连之前那一下（通道刚被踢起、还在 CONNECTING）若被挑中，那次调用很快以 UNAVAILABLE 失败、按已发出处理，窗口外推后 5s，窗口内下一拍重发；对端整机消失（没有 RST）时那次调用等到 7s 截止。单测名 `OutcomeRetryIsNotDeferredWhileNoMatchChannelIsReady` 未改，它经替身模拟「没有能发的通道」。逐处结论见 [grpc-muduo-transport.md](grpc-muduo-transport.md) §19。
     - 2026-11-05 同批核对，本节原有两条说法已过时、已从下文删去：「battle 仍接受 outcome_protocol 0 的 Create」——`HandleCreateBattle` 开头对 `outcome_protocol_version≠1`、缺 `placement_operation_id` 或缺 `target_instance_id` 一律回 `kInvalidParameter`（回归 `BattleObserverContract.CreateRejectsAnythingOtherThanOutcomeProtocolV1`），旧确认模式落库代码已删；「停机编排没有单测接缝」——`BattleRoomManager` 这一层可经 `BattleRoomManagerTestAccess` 与 `AssertInFreshOutcomeProcess`（停止闸只升不降，放独立子进程）驱动，行为用例见下文「测试」。
     - 与下文并行轨道「停机后的迟到回包」一段的接缝：那段的验收探针是「排空窗口内先装停止闸，再放行真实 COMPLETE 回复，核对进入停止分支且无副作用」。停止闸改到拆除前钩子之后，排空窗口内的 COMPLETE 走正常收尾（v1 收尾只推公共终局帧、关直连、删房，没有业务副作用）；停机路径上停止闸装上时出站通道已关，不会再有成功回复，但在途调用的失败回调仍可能晚于停止闸到达，停止分支负责把它们吞掉（单测 `BattleObserverContract.StoppedOutcomesSendNothingAndLateRepliesHaveNoEffect` 直接回放一份签名 COMPLETE 核对无副作用）。该探针要改为核对「排空窗口内 COMPLETE 正常收尾、拆除前钩子之后无回调副作用」，由该轨道与主会话裁决；同时本修复在有待提交终局时会把排空拉长到最多 15s 预算，与该段「不延长生产排空时间」的表述不同。按上下文那句读作「不为验收而改排空」，本修复是为业务补提交；如该轨道另有约束，以主会话裁决为准。
  2. **帮会释放规则收成一处**（`go/guild/internal/data/trial_launch_repo.go` 的 `TrialCancelReceiptIsTerminal`，`recoverOne` 与 `FinishCancelledTrialLaunch` 共用）：只认零 battle 取消墓碑，或 formation=5 且不是 COMPLETE（发房前中止，或截止后的 SQL ABORT）。formation=5 却带 COMPLETE 的自相矛盾回执，原来会被当作废按 LOSS 收尾，现在 fail-closed 拒绝、等结果事件，恢复器对它报错、不登记。
- **按设计不改的三处**（审计行 r2-guild#1 把它们列为缺口）：
  - `releaseGuildTrialLaunches`（解散）保持空函数：解散不是 match 的终局证明，立即释放会让这批角色在这一局仍可能 COMPLETE 时进入下一局。解散后恢复器照常重放取消，`FinishCancelledTrialLaunch` 容忍帮会已解散；COMPLETE 的局由结算 / 标毒的「帮会已解散」分支终结。
  - `ExpireTrialBattle`（巡检 3600s 判 EXPIRED）不碰 launch：它是 guild 本地超时，不是权威终态，EXPIRED 仍允许迟到结果。常态下权威截止（缺省模板成局后 1920s，2026-12-25 前是 300s）之后的下一轮恢复（10s 一轮）就拿到 ABORT，远早于 3600s；到 3600s 仍占用，说明 match 不可达或成局停在 UNKNOWN（形状不合格，见 §13.3 `expired_unrecoverable`），这时保持占用才是 fail-closed。
  - `checkWork` 仍要求 state<4：4→5 只走 `abortTerminalTx`（截止后、原 P→formation 锁内、与 COMPLETE 争主键），不复用工作租约。
- **测试**（未运行）：
  - C++ `turn_battle_engine_test`：`BattleShutdownOutcomeFlush.OnlyFrozenUnconfirmedOutcomesAreFlushed`（三处共用判据的真值表）。
  - C++ `rpc_controller_test`（2026-11-05 补，`cpp/nodes/battle/tests/battle_observer_contract_test.cpp`，经 `BattleRoomManagerTestAccess` 换终局发送口、以同一密钥签 match 回复）：`BattleObserverContract.OutcomeRetryIsNotDeferredWhileNoMatchChannelIsReady`（没有 READY 通道时不推后、下一拍再挑，发出之后才推后，在途时不重发也不挑通道，窗口外失败之后不每拍重发）；`ShutdownFlushHoldsDrainUntilFrozenOutcomeIsDecided`（停机那一刻通道还没就绪，就绪后下一拍立即补发、不等 5s，`CanFinishShutdownOutcomeFlush()` 为假且房间仍在，COMPLETE 回复后为真、房间已删、移除回调恰好一次，同节点还在打的房间不删）；`ShutdownWithOnlyOngoingRoomsIsDrainedImmediately`（守排空谓词只看已冻结的终局，不按房间表判）；`StoppedOutcomesSendNothingAndLateRepliesHaveNoEffect`（`StopSqlOutcomes` 后泵不挑通道、不发请求，迟到的签名 COMPLETE 不删房、不发帧；停止闸之后再冻结一局，待提交集合不空也不发，把停止闸与集合已清空分开）。第二轮评审补两条：`OutcomeBacklogAfterRecoveryIsSpreadAcrossPumps`（上限改成 1，恢复后每拍只发一局、每局都轮得到）；`ShutdownFlushIsUncappedAndResendsAFailedAttemptOnTheNextPump`（排空窗口内一拍发完、不受上限约束；窗口之前发出的在途那次很快失败后下一拍就重发，窗口内每次失败都是下一拍重发，在途时不重发）。同批把 §13.3「2026-11-05 修复」第 7 条（match 提前 ABORT）依赖的 battle 行为钉住：`DestroyNeverEndsALiveRoomAndTombstonesAnAbsentOne` 补断言（墓碑查询回 ABORTED、准入期限远未到的同 op Create 也被拒、实例 UUID 不符回 UNKNOWN），新增 `CreateProcessedAfterAdmissionDeadlineIsRefusedWithoutRoom`；停机后仍在打的房间查询回 PRESENT 由 `ShutdownTellsEveryChannelTheSourceIsLostForRoomsStillInProgress` 与上面两条停机用例覆盖。2026-11-06 把这四条不变量逐条钉成专门用例。`BattleRoomManager` 加了建房时钟接缝 `CreationNowMs`：入口判定、插房前复核、立墓碑三处共读，生产恒为 `TimeSystem`，单测经 `BattleRoomManagerTestAccess::SetCreationClock` 按读取次序回放，不看真实时钟走动。用例如下：
    - `CreateProcessedAfterAdmissionDeadlineIsRefusedWithoutRoom` 改为钉入口判定：入口读到恰好等于期限，插房前读到期限前 1 毫秒，只有入口能拒；
    - `CreateRefusedBeforeInsertWhenAdmissionDeadlinePassesDuringBuild` 钉插房前复核：入口在期限前 1 毫秒，插房前到期限；
    - `CreateOneMillisecondBeforeAdmissionDeadlineIsAdmitted` 是对照：同一请求在期限前 1 毫秒正常建房，所以前两条的拒收只来自期限。入口判定与插房前复核这两条都断言不建房、不回采用值、不留创建记录；对照这一条断言的是建房成功（采用值为 1、房间数加 1、查询回 PRESENT）；
    - `TombstoneRefusesEveryLaterCreateOfTheOperationForItsWholeRetention`：同一请求原样重放、同 op 改了正文、恰在墓碑时刻加 360000 毫秒才到的 Create 都被拒，别的放置操作过不了 DestroyBattle 守卫；
    - `TombstoneLaidWhileCreateAwaitsPermitStillRefusesItAfterPermit`：等许可期间 manager 里没有记录，查询回 ABSENT、守卫放行原操作；墓碑立起后许可回来，此时仍在准入期限内，Create 与补偿重试都被拒；
    - `ShutdownKeepsEveryRoomPresentUntilManagerTeardown`（独立子进程）：`BeginRoomShutdown` 之后经过排空窗口重放、DestroyBattle、`StopSqlOutcomes`，还在打的房间和终局在等决定的房间都不删、不触发移除回调，查询始终回 PRESENT。

    分配许可回来之后才进入 `HandleCreateBattle` 的接线在 `handler/grpc/battle_node.cpp`，不在本工程的编译范围，仍没有用例。Node 本身的接线（`SetShutdownDrainComplete` / `SetBeforeTeardown` / 维护路径只调一次 `StopSqlOutcomes`）仍只靠下面的冒烟。
  - Go match 真 TiDB（`MATCH_IT_TIDB`）：`authority/started_formation_exit_test.go`。`TestStartedFormationTiDBNoResultLeavesOnlyThroughSQLAbortAfterDeadline`：formation=4 截止前巡检两轮不释放；截止后两个副本并发恢复只写一份 ABORT，4→5、票 3→4；迟到 COMPLETE 读到 ABORT，不产生个人来源；再巡检不变。`TestStartedActivityFormationTiDBCancelSignsAbortOnlyAfterDeadline`：帮会取消截止前回 formation=4 / UNKNOWN、不动票；截止后两个副本并发取消只写一份 ABORT，两份回执都证明 ABORT；重放不变。`TestTerminalTiDBCommittedOutcomeIsDeliveredByOneReplicaPerLease`：COMPLETE 落库后 battle 崩溃，两个 match 副本并发投递，同一认领租约内结果只发一次、每名成员只入箱一次；认领者投递后没来得及标记即崩溃时，租约到期由另一副本重投同一份原字节（至少一次，消费方按 battle_id 去重）。
  - Go guild：`logic/trial_launch_recovery_test.go` 的 `TestTrialLaunchRecoveryReleasesStartedBattleOnlyOnSQLAbort`（超时、formation=4、COMPLETE、矛盾回执四轮都不释放，ABORT 一轮恰好释放一次，之后不再重放）；`data/trial_launch_abort_tidb_test.go` 的纯表 `TestTrialCancelReceiptIsTerminalOnlyForAuthoritativeEnds`，以及真 TiDB（`GUILD_ROLE_TEST_DSN`）`TestTiDBTrialStartedBattleReleasesOnlyOnSignedSQLAbort`（帮会在 / 已解散两种：非终态回执不改任何行；ABORT 回执同事务释放 launch、两名参与者与大厅占位，并存下证明；重放不变）。
- **冒烟（停机补提交，可选，本机全球栈）**：
  1. 起 match（全球）、battle、scene、player_inbox，开一局 1v1；打完之前停掉 match，让 battle 的 `CommitBattleOutcome` 进入重试；
  2. match 仍停着时给 battle 发 SIGTERM（或删 GameServer），10 秒内重启 match。2026-11-05 起 battle 没有 READY 的 match 通道时每秒再挑一次、不推后，所以要在停机之后才让 match 回来，否则停机前那一秒就已重发成功，测不到补提交。期望日志依次有 `event=battle_outcome_shutdown_flush pending=1`、match 通道就绪后一两秒内 COMPLETE 回复后的 `Battle ended: battle_id=…`、`node.cpp` 的 `Before-shutdown work and queued Kafka callbacks joined.`、`event=battle_outcome_stop_installed pending=0`；TiDB `match_battle_completion` 该局 decision=1，两名成员的个人来源都在、随后 dispatch_state=2；
  3. 重来一局，第 2 步不重启 match：期望 `node.cpp` 的 ERROR `Lifecycle HOLD: shutdown budget expired with unresolved work; teardown is not a closure receipt. timeout_s=15`。这行要等排空预算 15s 到期，而且 gRPC 已排空、Kafka 消费回调已 join 才打（`Node::MaybeFinalizeShutdownInLoop`）；预算从停机钩子与 Kafka 消费端 stop 返回之后才起算，所以从 SIGTERM 算起 15s 只是下限（2026-11-06 按 `node.cpp` 现行收尾条件更正）。随后 `event=battle_outcome_stop_installed pending=1` 与一行 `metric=battle_sql_outcome_unflushed_at_shutdown battle_id=… attempts=…`；重启 match、过权威截止后，该局 decision=2、formation=5、两人原票 state=4，个人来源为 0。
- **残余**：
  - Node 级停机接线没有自动化用例：有待提交终局时排空等满 15s 预算、且 gRPC 排空与 Kafka 消费回调 join 之后才收尾并留下 unflushed 日志，维护 P1/P3 路径下 `StopSqlOutcomes` 只调一次，仍只靠上面的冒烟。`BattleRoomManager` 这一层的停机行为已有上面测试段的用例：`ShutdownFlushHoldsDrainUntilFrozenOutcomeIsDecided`、`ShutdownWithOnlyOngoingRoomsIsDrainedImmediately`、`StoppedOutcomesSendNothingAndLateRepliesHaveNoEffect`、`ShutdownFlushIsUncappedAndResendsAFailedAttemptOnTheNextPump`、`ShutdownKeepsEveryRoomPresentUntilManagerTeardown`（2026-11-06 改为写出用例名：原文「上面六条行为用例」指 11-05 那六条，同一测试段 11-06 又加了六条，指代不清）。
  - 重放节奏（2026-11-05 第二轮评审后）：每拍上限 64 是估算值，没有 match 提交吞吐的压测数据；重放间隔是固定的 5s / 60s，没有逐局抖动，错开靠的是每拍上限与各局各自的发送时刻；停机排空窗口内每局每秒至多重发一次、不设上限，突发只来自正在停机的副本。`HandleCreateBattle` 入口与插房前的两次准入期限判定 2026-11-06 起各有一条用例（见上面测试段），靠的是建房时钟接缝 `BattleRoomManager::CreationNowMs`：生产恒为 `TimeSystem::NowMillisecondsUTC()`，单测按读取次序回放；用例因此依赖「入口读一次、插房前读一次、立墓碑读一次」这个读取次序，以后在这几处之间多读一次建房时钟，要同步改用例。
  - 截止竞态（§13.3 已登记，归并行 v1 轨道）：打满时限的强制平局、截止前后才到的 COMPLETE，会与到期 ABORT 抢同一主键；帮会恢复器到期的取消检查（2026-11-05 起开局窗口过后才开始、按退避至多每 2 分钟一次，见 guild-phase2/06-activities.md §6.21「2026-11-05 修复」）同样能提交 ABORT。不会重复发放、不会不对称。2026-11-06 起到期恢复与帮会取消作废之前都先向原执行实例取证，原实例仍持有房间（终局已冻结、正在重放）就不作废（§13.3「2026-11-06 修复：截止作废先取证」），合法终局被作废只剩原实例连不上、证明不了已不在且超过硬上限这一类。
  - 停机时还在打的局整局作废：玩家冻结到截止才解（scene reaper），原票与历练占用到截止后的下一轮恢复才释放。battle 若能在停机时签一份「本实例不会再提交这一局」的放弃证明，match 可以提前 ABORT；那要新 RPC 与签名，超出本批。
  - 15s 排空预算内 match 不可达时，补提交的局仍按上条作废，逐局有 `battle_sql_outcome_unflushed_at_shutdown` 留痕。
  - 关闭全球匹配的 dev / 本地形态下，guild 取消要求 match SQL 权威，缺则拒绝，停机作废的历练局占用没有出口；上线配置强制开全球匹配（审计 §3.7 r2-match#1），dev 数据可清空。
- **Java 版**：待做。Java 全球结果仍是确认模式（`BattleRoomServiceImpl` 回执后落 pending、`abortAll` 不派发，见上文 2026-10-19 段），v1 终局、停机补提交与帮会释放规则都要对齐，范围见下文并行轨道一节。

### 2026-10-21：常驻账号与显式迁移分离（源码候选，待运行）

旧`authority.Open`每次启动都调用`schemamigrate.Up`；即使所有业务表已迁移，迁移器仍执行`CREATE TABLE IF NOT EXISTS schema_migrations`，因此无DDL权限的合法常驻账号会在接流前失败。正常启动现在仅用同一正式proto清单调用`Plan`：待执行语句、人工项、dirty或读取失败一律拒启，候选索引检查仍保留；不会用启动实例补表、改列或修台账。

建库仍是现有部署前置。之后单独执行`match -f <同库全球配置> -migrate`，只连接配置中的`mmorpg_match`及原TiDB强读池，不构造ServiceContext，不访问etcd、Redis、Kafka，不申请号源、不监听RPC。该CLI必须从`MATCH_MIGRATION_USER`与`MATCH_MIGRATION_PASSWORD`取得非空独立凭据，不回落到常驻账号；`-allow-modify`仅与`-migrate`同时有效，沿迁移器人工审阅语义，不自动授权历史类型漂移。退出码沿用0成功、1失败、3锁忙、4人工项。

K8s沿既有迁移门禁接`match-migrate`：ConfigMap先于Job，全球模式所有档位都等Job成功才部署常驻实例；失败、未知或超时保留Job证据并阻断，重跑不删除在途Job。Job只引用`domain-service-secrets`中的`match-migration-user/password`，不注入探测、榜单或登录密钥，常驻Deployment不引用迁移凭据。显式旧dev兼容关闭SQL时不运行此Job。本机启动器不后台迁移；先以同一配置显式运行上述CLI，再清掉仅用于该子命令的迁移环境变量，最后运行`start-exe`。

接口回归覆盖缺表／人工项／dirty拒启与CLI隔离及退出码；新增真实TiDB有限DML账号用例核对Plan、索引可读，CREATE/ALTER真实权限拒绝，管理员删除表后常驻检查拒启且不补建。该真库用例及当前Match重新构建、单测、vet与Runtime EXE均待 Gemini实际执行，原598项普通回归仅保留原输入范围，不能作为本次新增启动接缝证据。

### 2026-10-23：已开局后丢失终局的恢复接缝（已授权实施，尚未验收）

当前缺陷不是取消 RPC 没有被调用：两版 Guild 都会重放原 Start 的取消，但 formation=4 只表示开房成功，不表示结果已持久化。Battle 崩溃后原内存创建账本也消失，不能据旧实例不可达、Redis 空键或 EXPIRED 推断无奖励。此前原请求墓碑只解决开局前的取消，未解决这一阶段。

目标模块由 Match 持久化层拥有唯一终局决定，调用者为固定原 operation/instance 的 Battle 与重放原 Start 的 Guild。接口不变量是：同一局 COMPLETE 与 ABORT 至多一个提交；COMPLETE 包括全体不可变个人结算来源及其重投资格；ABORT 之后旧写者不能再产生合法奖励；个人效果与永久消费水位同一玩家存盘提交，不以消息投递成功代替到账。

用户先授权本项最多 70 个手写文件，逐路径补齐必要入口后授权调整至 75，随后授权第 76 个旧 Java 测试文件，仅将非法 protobuf 夹具更新为合法且不同的旧版建房请求、保留原断言，继续完成两版实现与验证；正规生成产物不计入该上限。沿现有模块接线，不实现第二套资产账本：

1. 新全球成局显式固定终局协议版本、原 operation、目标 instance 与权威截止。发出任何新版 Create 前先 Query 同一目标 UUID 的能力，并将该能力证据和版本 1 的完整 Create 正文持久化；旧节点、缺少回显或能力未知时不发 Create。Create／PRESENT 回显的实际采用版本另存，不能用“支持版本”伪造“已采用版本”。因此 Create 回包丢失且 Battle 随后崩溃时，仍有发起前的持久围栏证据；历史无证据的旧局不得追认。Battle 在任何个人 Redis staging、派发或终局公开之前，提交已经冻结的完整原事件。Match 在原角色首锁与原 formation 锁下核名单、配置、活动原件、目标身份和摘要，逐人成员载荷均不超过 Inbox 的 16 KiB 上限后，原子保存 COMPLETE、全员原结算及待投工作。待投工作同时包括原全局结果的 Kafka 重投和个人 Inbox 重投，防止 COMPLETE 后、首次 Kafka 发送前崩溃而漏掉评级／帮会账本。未知提交重放同一字节，不能重算结果，也不能将 RPC 来源冒成 Kafka offset。原 Kafka 来源归档保留其真实来源语义。
2. Guild 的原请求取消可在新协议的权威截止后，与 COMPLETE 竞争同一持久行；只有确定没有 COMPLETE 且旧协议写者已排空的原件才可提交 ABORT/formation=5。截止只是请求持久围栏决定的条件，不是“超时就当没奖励”。已 COMPLETE 返回原结果并恢复结果投递；旧协议或缺原件继续 UNKNOWN，不能用新规则追认旧局已安全中止。
3. 个人来源复用现 PlayerInbox：新增 Match 生产方、专用 Battle 域与类型，载荷复用 `BattleSettlementData`，附原账号／归属修订。固定 `(player, producer, battle_id)`、原 issuedAt、完整载荷与摘要；Inbox 在同 P 锁内复核原身份，永久唯一收据的重放不得分配新 seq。Match 持久待入箱行不能因离线或队首页失败而停止游标；未确认的跨服务入箱只重放同一原件。可信持久来源不能因超过 GM 的七天签发窗而改 issuedAt 或丢弃。
4. Scene 新执行器复用结算效果入口，受 Inbox 永久域高水位去重。专用域固定 `requires_out_of_battle=false`、`max_pending=1`，允许原 battle 的结算在其战斗冻结下执行；跨区交接、退出和归属围栏仍保留。只有 APPLIED 可以终结该类型及扣减待处理数，通用 REJECTED／VOID／UNKNOWN 不能清掉奖励。缺持久组件、无法铸号或背包条件暂不满足保持待执行；不能按 Redis 锁消失直接丢弃，也不能让旧 HP/消耗落到下一局。Match 的 ready 票在本人的 Inbox 实际持久 APPLIED 收据前保持占用（删角例外：由删角收尾释放，2026-12-07，见本文末同日一节）；仅归档来源、入箱成功、Kafka ACK 或 SETTLED_UNKNOWN 都不能作为已到账证明。Scene 收到该次 APPLIED 的确认前不能推进挤出本次回执，避免最近回执环的出环与未知状态形成永久等待。新协议关闭 Battle 原个人直投，避免两条入口分别记账造成重复。终局通知与摘战斗冻结也须跟随同一次可恢复流程。
5. 复用 Inbox 前必须补主 C++ 的 SQL 确认：当前 `AllDecisionsDurable` 看 `PlayerLastPersistedSnapshotComp`，而该快照仅证明 Redis 写成功；紧跟 PING 不能证明两张玩家 SQL 行提交。业务快照为 dirty 比较清掉 `last_save_seq`，子表 fence 字段也不是 C++ 的保存版本来源，不能从当前 owner 或可变下限拼原版本。新确认须由原次不可变存盘成功 hook 绑定精确 owner/seq、原实体和同一快照，再核两张 SQL ACK；旧回调不得给新实体或替换快照补证明。owner 变更但业务字节相同时也须能触发真实新版本保存，不能因 dirty 快路径永久停在旧证明。Java 的 `StoragePlayerRepository → PlayerStore.saveStateHeld → SceneWorld.SAVED → Inbox.onPersisted` 已以 SQL 事务成功为前提，保留该实现。
6. 不另造永久 battle-id 集合：现 BattleLedger 在销账后可裁剪，任意 Redis 丢失后不能仅凭它启用 SQL 重投；Inbox 已有不会裁剪的域水位和永久 SQL 原收据。新 Battle 类型应保护已投递奖励不被通用运维 VOID 或超时清理绕过；未知／损坏状态保留原件并告警。

当前已实现的金币、消耗、掉落与累计经验等效果必须在副作用前整笔规划；主包和临时格都不能接收时保留待执行，不能沿旧路径记一条丢失日志就登记 APPLIED。2026-11-15 起，`exp_gain` 计入 `LevelComp.total_exp` 并与账本同次存盘，近期结果同时记录实得经验；缺组件或累计溢出时整笔延后。自动升级仍等待策划曲线，累计经验不自动改写等级。

涉及的接线范围为主仓 proto、Go Match/Inbox、C++ Battle/Scene、独立 Java Match/Battle/Inbox/Scene 及对应配置、迁移、两版回归，按用户已授权的 76 个手写路径上限统一核对。Go 负责唯一正规协议源和生成；各实现保留修改前原件，基于当前最新代码接线，不修改客户端 CurrentMaps。C++ 已补单次存盘的 SQL 确认，其余新链路继续收口；已有普通构建证据单独保留，不能覆盖本项新源。

逐路径实施复核补出必要装配与接口后，当前计划为 Go 26、C++ 18、独立 Java 29、共享既有文档 3，共 76 个唯一手写路径。必要入口包括实际开房编排、背包候选访问边界、Match 请求日志脱敏的部署模板、Battle 节点订阅全局 Match，以及 Java 重投任务的装配／关闭和带原 Create 身份的结果提交端口。第 76 路径是 `GlobalMatchStoreIntegrationTest.java` 的旧夹具合同适配。用户已明确授权，额外入口继续实施；不得为凑文件数删除回归、隐藏依赖或复制第二份业务规则。

通过标准必须包含：COMPLETE/ABORT 并发仅一终局、提交回包丢失按原字节消歧、COMPLETE 后尚未入箱即崩溃、部分入箱后崩溃、离线或故障成员不挡后续成员、Redis 全丢、玩家效果存盘前后崩溃、最近回执环出环后的旧来源重投、旧账号／旧 Scene／旧 Battle 拒绝、到账后才释放 ready 票，以及两版真实双区链。两版源码现已接线，既有普通构建结果不覆盖这些新源，也没有据此声明已恢复或恰好一次。

停机后的迟到回包须核实际回调，不仅是代理尝试释放回复。主 C++ 保留 weak 生命周期及停止闸，在原排空窗口内用专用探针持有尚未上传完整的合法入站请求，等待停止闸安装后再释放已验证的真实 COMPLETE 回复；只有实际成功回复进入停止分支且没有业务副作用，才覆盖该时序。传输取消、对象已销毁分别记录其真实结果，不冒认成功回调；不延长生产排空时间，也不为验收改传输语义。

实际采用版本还须带独立的“已经观察到回执”标记：没有收到原 Create／PRESENT 回执，与明确收到同原 UUID 的 adopted=0，不能都用零值表示。前者仍可依赖发 Create 前持久的原 UUID、能力证据和固定版本请求，在截止后竞争安全 ABORT；后者是冲突证据，必须先保存真实观察，再拒绝新协议的 COMPLETE／ABORT。首个实际观察不能被后续不同版本回显覆盖，更不能以支持版本 1 替换实际采用版本。该区分复用已计入范围的两版原持久协议文件；本项主仓 no-unity 正规生成和 Java 官方合同同步／检查已实际执行，运行回归仍待完成，不能用生成结果替代。

取消回包同样区分开房前与开房后：当前全球路径均先持久完整 Create 意图再发请求；从未产生该意图且已持久中止的 formation=5，可保留旧开房前安全取消合同。已经有 Create 原件时，状态 5 自身不能证明无奖励，必须有唯一 SQL ABORT；缺证据不签安全成功，不修改 Guild 调用方的原安全断言。具备完整 v1 原件、但原运行时销毁流程已将 formation 置为 5 的局，仍可在权威截止后与 COMPLETE 竞争同一 SQL 终局，防止恢复永久卡在 UNKNOWN。

部署前置沿既有用户预置 `domain-service-secrets` 合同：Match 与 Battle 各自部署命名空间提供 `match-outcome-battle`，Match 与 Inbox 所在命名空间提供 `player-inbox-match`。同一调用两端须同值，两种密钥互相独立；引用保持 mandatory，缺键拒启。不另造密钥管理器，本任务不写远端 Secret，也尚未验证实际部署。


### 2026-10-24：旧 Scene 维护后的显式解除（设计候选，未实现／未验收）

> **2026-10-30:本节作废。** `save_barrier_restore` 的 guard / plan / apply 和旧 `admission_recover` 都已删除,崩溃实例由 `player_store` 写权行判定([player-save-direct-commit.md](./player-save-direct-commit.md) §9 第 11 条),不需要维护解除流程。

> 下述初版严格验收方案作为历史保留。它把本地调试 marker、Codex 构建和 Windows 进程原件直接接进了维护入口；这些限制不构成生产运维授权。2026-10-24 负责人已批准本节后面的正式维护合同取代这部分生产依赖。历史实测与原失败原件不重写；新合同尚未完成实现和运行验收。

旧 Scene 恢复分为两个独立结果：A 只证明原写者已停止、真实队列排空、永久撤资格与 SQL 恢复／退休收据成立，维护仍关闭；B 才是受控解除后由新 SM 铸造 owner、新 Scene 以新入场世代重新接流。Ctmp 的连接边界、队列观察和故障编排是验收工具，不是生产业务入口，源码或工具编译成功不等于 A／B 已通过。

`save_barrier_restore` 原 `guard / plan / apply` 继续均不自动放流。拟在同一维护工具增加独立的 `release-plan / release-apply`：前者只读生成新计划；后者必须显式提供完整原文件 SHA、原维护 nonce、本地 SQL／Redis 永久实例 marker 和当次排他维护窗。新能力不改 DataService Cancel 的领域真相，不新增 RPC、迁移或另一份 proto 模型。计划直接引用原生成的 promotion／admission 原件；每个成员和物理目标自行携带身份，不用数组下标表达业务对应关系。

解除前的事实分别由真实接口核验：promotion 必须是原 SQL 永久 `BARRIER_CONFIRMED`；旧 holder 退休查原 admission 恢复收据的完整正文／摘要及当前全列 SQL；交易退出由正式 `TradeClient.CancelAccountRoleTrade` 产生原 listing、角色、卖方及归属修订的 `CANCELLED` 回包，保留当前编译来源、原进程／端点身份、原生命令和完整回包原件，随后只读复核数据库仍等于该领域动作后的原件。DB 解除模块不替代 Cancel、不直接更新 P 或交易状态。停写查原句柄退出、全部实际 SM 创建目录与代理覆盖的等集、代理 join 和精确 Redis CLIENT ID 关闭原件；队列查实际 Kafka topics／groups 的完整已审世代集合、committed 与 end，以及 Redis retry／processing／dead／64 桶 pending 和 outbox 的真实只读观察。只有 `passed`、`writersStopped` 或 `queuesDrained` 布尔值而没有这些严格引用和可机核原件，一律不算证明。缺生产者、未知成员或未知待办继续拒绝。

不可变解除计划与每次现场证明分开：原 intent、维护 nonce、成员全集、原永久收据、SQL／Redis 实例 nonce、原 guard 全集与正文 SHA 固定；每次新显式调用另取得绑定该计划的短时排他窗和运行观察。窗口过期、未知连接／写者、原件变化就停止，不能自动续窗或换 nonce。SQL 事务只做原永久收据、全列业务摘要和冻结路由的复核，结束并释放锁后才访问 Redis；不持 SQL 锁调用 Redis、Kafka 或 Scene。

提交点按物理 Redis 实例划分。固定 core 先、mapping 后；同 addr／DB 去重走同一路径。每实例的一条 Lua 在首写前同时核全部键的 TYPE、无 TTL 的原 marker／实例 nonce、guard 精确永久值以及本次永久解除收据；随后在同一命令内保存该实例的解除收据并解除它的全部固定 guard。收据键以 zone 和原维护 nonce 的摘要命名，不覆盖旧维护收据。当前 core／mapping 同 `26379 DB0`，因此两物理 guard 和一份解除收据是同一个原子提交，不能拆成两次 DEL。owner、永久 R、玩家缓存、pending、outbox、业务列和原 SQL 恢复收据都不在解除写集合内。

原计划重入允许两种且仅两种目标状态：尚未提交时，解除收据不存在且该实例全部原 guard 精确存在；已经提交时，永久解除收据完整等于原 intent／正文／实例 nonce，且该实例全部原 guard 已缺失。无收据但 guard 缺失、收据与部分 guard 并存、不同正文／新维护 nonce、错误类型或 TTL 都拒绝。split 部署若只完成前缀，后续同原件显式重入可识别已完成目标，不再要求它的旧 guard 仍在；未完成目标仍要求全部旧 guard。批次完成前 SQL 必须始终 `writable=0`，新入口保持关闭且旧写者不可复活；失败或回包未知保留已有前缀，不自动回滚或继续。全部解除完成后仍只报告解除结果，不据此宣布已接流。后续须另按既有 `route_tool audit -frozen-recovery` 与 `unfreeze -confirm-audited` 合同取得真实结果，再由新 SM／Scene 重登入场。已经进入后续正常运行后，旧解除计划不能再修改数据或授予新的放流资格；原永久收据仍可只读追溯。

必要回归包括：只读计划零写；缺领域成功原件、遗漏／重复／未知成员拒绝；坏类型／TTL／错实例／改 nonce 在首写前零副作用；同物理目标全 guard 原子解除；split 前缀故障仍闭门；实际 Redis 提交后客户端丢回复，以同原件和永久收据消歧；超时无后续副作用；默认旧模式不新增自动解除。B 还必须真实验证新 owner／新入场世代可重登、业务可用、旧 Scene／旧世代迟到写仍拒绝，未执行的场景不能由设计或验收工具代计通过。

#### 正式维护目标和操作审核合同（2026-10-24，已授权，待实现与验收）

`save_barrier_restore` 与 `admission_recover` 的权限来自有权运维者显式执行维护命令，以及只覆盖审定 SQL／Redis 范围的受限凭据。plan 默认只读；apply 必须提供原 plan、审核原件的完整 SHA 和显式维护确认。SHA 只约束文件完整性，不认证操作人，也不证明停写或排空。工具不登录远端控制面、不创建目标标记、不替运维停进程或撤凭据，不提供 `allow-any-remote` 或调试导入开关。

目标身份使用独立的 `maintenance-recovery` 命名空间。SQL 的每个实际全局库和行库由运维显式预置 `maintenance_recovery_target` 表：`purpose VARBINARY(16)`、`zone_id INT UNSIGNED`、`schema_name VARBINARY(64)`、`target_nonce VARBINARY(32)`、`physical_addr VARBINARY(255)`，主键为 `(purpose, zone_id, schema_name)`。`purpose` 仅允许 `promotion`、`admission`、`release`；nonce 为非全零的 32 位小写 hex，地址等于该次明确配置的规范 host:port。行没有 TTL，工具凭据不拥有此表的建表、插入、更新或删除权限。promotion／release 在涉及的全局库和全部行库内复核同一 SQL nonce；admission 在全局库及显式 storage 白名单对应的行库复核。每次 SQL 提交都用原事务的 `FOR UPDATE` 锁住这些标记行，直到业务提交或只读回滚结束。标记表示受控目标资格，不冒充数据库服务器 UUID；不能从名称、端口或调试标记推导资格。

Redis 在每个实际 addr／DB 上由运维预置 `maintenance_recovery:target:<purpose>:<zone>:<schema>:<role>` 及其 `:nonce` 两个永久 string。role 是 `core` 或 `mapping`；scope 原值为 `maintenance-recovery-v1|<purpose>|<role>|<zone>|<route_schema>|<schema>|<addr>|<db>`，各字段不含分隔符，nonce 固定为该物理目标的非全零 32 位小写 hex。promotion 的 schema 为原行库；release 的 schema 为原 route schema，所有成员行库仍逐一由 SQL 标记和领域快照核验。Lua 在首写前复核每个标记的 TYPE、PTTL=-1、scope 原值和 nonce。core／mapping 同物理目标时仍核两种角色的标记，并在一个 Lua 内同时提交全部原 guard 和一份永久解除收据；split 目标保持 core 先、mapping 后和未知前缀显式重入。nonce 不因 Redis 重启而换；丢失、TTL、错 role／zone／schema／addr／DB、换 nonce 或只存在 `debug_import` 标记都拒绝。`debugutil`、`debug_import_local_target` 和 `debug_import:*` 的源码、loopback 规则及授权值完全不变；专用维护标记不能让调试导入取得写权。运维预置表属于操作前置，不纳入自动服务迁移，本轮不新增 proto 或生成物。历史 `LocalTarget` 字段／`-local-target-id` 参数现只表示这个受审维护 nonce，不再含 loopback 语义；`-sql-target-address` 必须逐字匹配实际 DSN 与 SQL 标记，原计划一并固定该无凭据地址，不改任何领域 proto 字段。

解除审核改为与操作系统和构建工具无关的 `maintenance-release-operator-review-v1`。它固定原成员输入、逻辑发行方全集、每个发行方的原 instance／撤销范围、Kafka 全部历史 topic／group／partition 清单、Redis addr／DB／zone／nonce 清单，以及原领域 Cancel 和资产基线。发行方停止事实按稳定逻辑身份逐项记录停止时刻、停止／撤销原件和禁止再次发行的维护范围；每次短窗必须覆盖该原全集，不能只报数量、`writersStopped` 或 `passed`。本次队列事实必须落在不超过 60 秒的新窗内：逐分区满足 `earliest <= committed == end`，实际 topic、group、订阅和分区集合等于审核全集；Redis 必须覆盖每个原 zone 的 64 个 pending 桶、各历史 topic 的 retry／processing／dead／instance 元数据及所有实际 barrier／outbox，按原键和实际条目逐项核空或核正式已收敛版本，未知世代、键、成员和待投均拒绝。原始行、计数、类型、版本及内容摘要保留，COUNT 不替代等集。

便携原件字段固定为以下关系，生产不接受旧私有 schema：review 的 `operation_id/target_nonce/physical_sql_addr/route_schema` 连到 `issuer_inventory` 和原成员输入；目录每项是 `issuer_id/role/instance_id`。每个退休原件含 `publication_closed_ms <= stopped_ms <= window.issued_ms`、同一 `revival_fence_id` 和非空原始 `source_evidence`。window 必须逐项引用原退休文件，实际观察时刻处于本窗，`revival_blocked_until_ms >= expires_ms`；漏项、重复或同数量换身份拒绝。`maintenance-release-attempt-v1` 只关联原 review／plan、新窗与 Redis／Kafka 两类事实；不会给原计划延期。Redis 事实使用 `maintenance-release-redis-queues-v1`，显式保留 `key_names` 和每键原 `key/type/pttl_ms/count/members/values`，并核 key 摘要与观察摘要；缺键须是 `none/-2/0`，存在的维护队列及屏障须永久，barrier 原 pending 与双 ACK 必须是同一规范版本且无任意 outbox 字段。Kafka 事实使用 `maintenance-release-kafka-queues-v1`，保全逐订阅分区的原 earliest／committed／end／lag。两类事实都固定本窗内的采样开始／结束时刻和实际采集源原件。生产仅机械验证这些受限事实；采集者的授权、完整发现范围及禁发／不可复活的真实外部执行仍由受审运维流程承担。
停写与不可复活是运维控制面的显式责任，凭据受限的维护进程不具备跨主机进程真相的自动证明能力。生产读取器机器核验上述稳定事实的身份、全集、时序、数值、原件完整性及其与原计划的关系；不会把文件里的布尔或摘要解释成权限。采集者须用实际编排／凭据撤销／进程与连接证据建立这些事实，并在整个维护窗禁止新发行。私有本地验收先按原 source／PE／原句柄／完整创建目录／实际队列原件作严格校验，再转换为这些稳定操作事实；原 Windows FILETIME、Codex proof schema、PE 和 native argv 解析留在验收侧，不由生产工具依赖。缺真实源证据时验收转换器不得产出可执行审核原件，不能以便携格式掩盖尚未验收。

领域裁决保持原实现：只能在正式同身份 Cancel 得到 `CANCEL_PENDING` 后恢复旧 holder，常规 `AckTradeSeal` 的 FREEZING 规则不变；恢复后 Confirm 必须明确拒绝，再重放同一 unsigned Cancel 正文得到 SQL／回包 `CANCELLED`。解除仍核完整生成的 promotion／admission 永久 PB、原域摘要、原 holder／Seal、双 SQL 全列与 NULL、原 owner/save_seq、路由冻结 generation／rev／watermark／placement，以及整个 zone 的原成员等集（上限 1000）。SQL 事务内不访问 Redis、Kafka 或 Scene。原 intent 与原 plan 固定，每次新窗独立，单调截止不自动续期；两存储前缀、提交回复丢失与同原件重放规则均保持。解除成功仍不自动 unfreeze 或重启，必须再执行正式 route audit／unfreeze，并实际证明新世代重登及保存可用、旧世代真实迟到写仍拒绝。

新回归须包含非 loopback 的精确专用目标、仅调试 marker 拒绝、错物理 scope／nonce／TTL 在首副作用前拒绝、Linux 无 Codex／PE／FILETIME 输入、缺发行方／重复或同 COUNT 换成员、完整队列漏世代、所有 SQL／Lua 并发与未知提交前缀。现有本地旧 marker 和私有审核原件仅保留历史证据，不能称为新合同已通过；本条目前没有新的编译、单测、真库或 A／B 验收结果。

### 2026-10-24：终局提交宽限与永久不适用子效果的恢复边界

本条为本轮已授权既有路径内的评审修复合同。Battle房间的原deadline不变，Match在deadline到达后继续禁止续领开房工作租约；SQL ABORT候选与持锁提交点统一改为经过60秒终局提交宽限后才能竞争终局。宽限内接受符合原Create、成员、身份与正文的COMPLETE，COMPLETE／ABORT仍由原主键和锁序决定唯一永久结果，不因临时RPC失败另造结果。两版目前使用单一具名60秒常量，未新增配置文件路径；这是有限恢复窗口，不保证任意长网络分区后仍能采用迟到结果。边界比较须避免deadline加法溢出，直接取消入口同样不能绕过该宽限。

个人结算仍以原永久来源及整笔候选为提交单位。已转出、不再归本角色的宠物，以及按既有PetService语义永久不存在的宠物配置，只跳过不再适用的该宠物子效果；其余金币、掉落和任务效果继续按原整笔校验与存盘。缺必要持久组件、损坏或unknown字段、重复实体和未知schema不能当作正常缺宠物；背包容量、货币上限、暂缺ID号段及存盘在途仍应保留整笔待执行。

BattleItemEntry原载荷只有config/count，不得在恢复时杜撰原GUID。权威已记录的合法消耗不能因当前battleUsable热更再次判为永久等待；复用既有完整实际实例候选与GUID／原字节核验，按原消耗不足夹紧合同执行并明确记录不足。相关未知版本或损坏实例不能按普通数量消耗，不能为了放票默默丢失正常资产效果。两版按同一边界补回归，源码修改与实际运行证据分别记录。

Scene退出时的异步SQL确认必须继续核原实体和原入场身份。原实体已经销毁时迟到回调不得补发Ack；永久Inbox水位保留已应用事实，新世代落地后按原来源重放并取得本次真实SQL确认，再Ack且不重复做资产效果。同步测试必须说明同步条件，不能把它当作生产退出前必定补发成功的证明。

上述只是当前实现与验收合同，尚未据此声明新增源码已编译或真实故障通过。CurrentMaps、客户端与其他既有工作不在写集合内。

### 2026-12-07：删角不等已完赛、只等结算的一局

（[account-deletion.md](account-deletion.md) §6.2「已完赛、只等结算的一局」；Go，未生成、未编译、未运行；Java 待做，已登记 Java 仓 `PARITY.md`）

> **2026-12-13 修订**：本节里和整队有关的做法已经改掉——建房成功就把整队单关成 5，不再有「整队停在 4、等全员结算才关单」。下面「问题」、改动第 1、4 条、「时序」与「用例」已就地改成现在的做法，旧做法各留一句说明；删角放行票、收尾放票、发件箱销账与过户挡点都没变。原因与完整分析见文末「2026-12-13：建房成功就关整队单，上一局的票当场释放」。

- **问题**：参与者的票在建房成功时就置 3（`store.go` 的 `finish`；COMPLETE 抢先到达时由它补 2 → 3），要等本人的 Battle 结算条目 APPLIED、发件箱确认（`dispatch_state=2`）后才由 `ReleaseCompletedReady` 释放成 4。注销冷静期与执行期这名玩家进不了游戏，结算永远执行不了：票（3）一直算删角挂起，发件箱对他那一行按 PENDING 退避重查到永远。（12-07 原文还有整队一半：当时整队开战停在 4，要全队的票都到 4 才由 `CloseCompletedTeamLaunch` 关成 5，所以同样挡删角，队友的入队与历练也一直被挡；12-13 起建房成功就关单，这一半不存在了。原文说「COMPLETE 之后票停在 3」也不准，票在建房时就是 3。）
- **改动**（各自看墓碑收尾，不互相等）：
  1. `RoleFencePending`（`role_fence_pending.go`）：删角令牌（含申请时的试探）下，票 `state=3` 且 `formation_id` 有 `match_battle_completion.decision=1`，不算挂起（`removalPendingTicketSQL`）。两个条件缺一不可：票在建房成功时就是 3，只看状态分不出还在打还是已经打完，加上 COMPLETE 终局才正好是「已完赛、只等结算」。其余状态、NULL 与未知照旧挡；过户令牌全部照旧挡。（12-13 修订：原来还有一条整队例外 `removalPendingLaunchSQL`——launch 与成员行都是 4 且 launch 的 `battle_id` 有 COMPLETE 也放行——已随「建房成功就关单」删掉；没关的整队都还没建好房，删角照样等它落定。原文的理由「只有 COMPLETE 提交把票置 3、只有成局 COMPLETE 之后的收尾把 launch 置 4」写错了，判据本身一直带着 COMPLETE 条件，结论不受影响。）
  2. `RoleFencePurge`（`role_fence_purge.go`）：墓碑之后把他的票 3 → 4（行保留）。冻结之后没有入口能改他的票，走到这里的 state=3 只会是放行的那一种；同局别人的票、结算发件行与整局原件不动。
  3. 个人结算发件箱（`outcome_outbox.go` 的 `deliverSettlementSource`；判定在 `completion.go` 的 `deliverBattleOriginal` 与 `settlementVoidedWithRole`）：收件箱答 VOIDED（收据被删角收尾作废），或答 `kPlayerInboxRoleRemoved`（角色已删除、从没入箱：seq 0、状态 UNSPECIFIED），都销成 `dispatch_state=3`、`next_retry_ms=0`，不再投；计数 `match_outcome_outbox_delivery_total{outcome="role_removed"}`。「角色已删除」只在 `inbox_seq=0` 的行上合法：收件箱的收据永久保留，已入箱的一局不可能得到这种答复，得到了、或答复带着 seq / 状态，都按收据不符算 `failed`、留着重投。`dispatch_state` 现有取值：0 旧归档、1 待入箱 / 核原收据、2 已确认 APPLIED、3 角色已删除；读它的地方（ready 票释放只认 2，巡检、按需确认与积压读数只看 1）都不用改。
  4. （12-13 已删）整队关单认删角成员的墓碑：当时的关单循环 `closeCompletedTeamLaunchOnce` 要等全员的票到 4，所以给它开了认墓碑的口子（`team_identity.go` 的 `lockClosingTeamOriginals`、`rolefence.Expect.AllowRemoved`、`lockFencesOf(..., true)`）。建房成功就关单之后，这个循环、这个口子和这几个名字都不在代码里了；护栏锁不再有「认墓碑」的选项，业务写入一律拒绝已删除的角色。
- **时序**：申请时试探放行（什么都不改）→ 冷静期里副本不冻结，票仍是 3，发件箱对已入箱的行按 PENDING 退避 → 执行：准备删角（冻结，放行）→ 提交墓碑 → 收件箱收尾作废条目、match 收尾释放票（先后不限）→ 发件箱查到 VOIDED 或「角色已删除」，销成 3。撤销注销时什么都没改过，他再上线照常执行结算、释放票。（12-13 修订：原文中间有「关单等着」、末尾有「关单认墓碑、核到他的票是 4，关成 5」两步；整队单现在建房成功时就已经关了，不在这条时序里。）
- **用例**：`role_removal_settlement_test.go`（删角放行与过户照挡：票 5 种、整队 4 种组合；NULL 票状态照挡；在途结算只挡过户、NULL 发件状态两边都挡；收尾释放票且不碰别人；发件箱两种答复销成 3 之后不再投；已入箱的行答「角色已删除」算失败）。（12-13 修订：原来的「关单认墓碑而冻结照拒」用例换成 `TestTeamCloseTiDBAtRoomCreationLeavesOnlyEachMembersOwnTicket`；整队的组合从「launch 4 且有 COMPLETE 才放行」改成「关单才放行」；`shared/rolefence` 的 `TestCheck` 当时补的三条 `AllowRemoved` 用例已删。）
- **告警**：`MatchSettlementInboxLagging` / `Stalled` 只看首投积压的年龄，删角的行在首投时就销账，不进积压；`role_removed` 是投递计数的新取值，看板按取值列举时补上。
- **复核时补上的过户挡点**（同日）：`RoleFencePending` 新增 blocker `match_battle_settlement_source`。过户（非删角令牌）时，他名下 `dispatch_state` 为 1（还没入箱，或已入箱、发件箱还没确认 APPLIED）的个人结算发件行算挂起；删角令牌下 1 放行，墓碑之后发件箱会把它销成 3。0 旧归档、2、3 都不挡，NULL 与未知状态两边都挡（`transferPendingSettlementSQL` / `removalPendingSettlementSQL`）。
  - 起因：COMPLETE 的票停在 3 等 APPLIED，本来就挡过户；ABORT 的作废结算却在 ABORT 里直接把票放回 4（`void_settlement.go`），票挡不住这一段。过户之后，原件带着的原主人在收件箱的 Enqueue / Lookup 里永远核不过（`ErrBattleSettlementOriginal`），这一行就永远重投、销不了账，作废也送不到场景服。
  - 作废条目已 APPLIED 而发件箱还没查到，最多差 5 分钟退避，期间过户也是同样结果。这一行的 `dispatch_state` 仍是 1，由同一个挡点挡住。
  - 索引：`MatchBattleSettlementSourceRecord` 第二条索引 `player_id,dispatch_state,battle_id`，冻结事务里按玩家查，不全表扫；同时列入 `CheckCandidateIndexes` 的必需索引，缺了拒绝接流。（2026-12-19 更正：原写「先跑 `match -f <配置> -migrate`」不对。`schemamigrate` 对已存在的表不补建普通索引，在这条索引写进 proto 之前建的库，`-migrate` 以 4 退出并点名它。按报错手工 `ALTER TABLE match_battle_settlement_source ADD INDEX ...` 补上，或删库重建，未上线时按后者；全新的库由 `-migrate` 建表时一并建出。口径见 PROGRESS 12-18「缺索引即拒启」一条。）
  - 用例：`TestPendingTiDBInFlightSettlementBlocksTransferOnly`（在途挡过户、不挡删角；0/2/3 不挡；未知状态两边挡；同局别人的在途行不影响他）、`TestPendingTiDBNullSettlementDispatchBlocksBoth`。

### 2026-12-10：点名成局意图的类型号与「由谁发起」收到一处定义

（Go，未编译、未运行，待 Gemini；Java 待核，已登记 Java 仓 `PARITY.md`。做玩家数据瘦身、核对 `match_direct_intent` 各类型的主人时查出）

- **问题**：`match_direct_intent.kind` 的号由各玩法文件各自写数字，而「这种意图要不要核调用者」在准入链路上分三处各写一份名单，三份对不上：

  | 位置 | 之前的写法 | 后果 |
  |---|---|---|
  | `findDirectOnce`（查原件，`store.go`） | 只有 2、6 不锁调用者 | 4、5、7 被当成「调用者就是 `owner_id` 这名玩家」去锁护栏，真实护栏下回 `ErrOriginalPlayer` |
  | `validateDirectActor`（准入时定主人，`direct_admission.go`） | 2、4、5、6 不核调用者 | 7 被当成玩家本人发起 |
  | `prepareDirectAdmissionOnce`（准入） | 只收 1–6 | 7 一律 `ErrDirectConflict` |

  - 群仙问道赛（4）：`owner_id` 是对局号，不是玩家，查原件必败。
  - 瑞兽迎春（5）：由 scene 签名的内部调用发起，内部调用没有玩家会话（`roleidentity.EntryInterceptor` 只给客户端方法放会话），查原件必败。
  - 天墉生死状（7）：`owner_id` 是挑战方队长，开局却由最后一个确认的队员触发；查原件只有队长本人最后确认才过，准入又因类型号大于 6 被拒。
  - 万象残局坊：类型号也写成了 7，与生死状撞号，准入同样被拒。
- **为什么一直没红**：authority 的普通夹具用放行的护栏替身（`roleGuard` 恒放行）；生死状的逻辑用例把开局换成桩（`launchJianghuBattleFn`）；残局坊只测了 authority 为空的分支。没有一条用例让这几类意图在真实护栏下走完「查原件 → 准入」。
- **改动**：
  1. 类型号全集定在 `go/match/internal/authority/direct_admission.go`（`DirectKindPlayerLaunch` … `DirectKindTacticalPuzzle`，1–8）。残局坊改用 8；生死状与残局坊的逻辑文件不再各写数字，引用这里的常量。
  2. 「由谁发起」只有一个判定 `directIntentOwnedBySession`，上面三处都用它；准入的取值范围用 `validDirectIntentKind`。
- **规则**（加新入口时照这个定）：
  - **玩家本人发起**（1 整队与单人试炼、3 切磋应战、8 残局坊）：`owner_id` 就是调用者。查原件与准入都锁调用者的护栏、核他仍是角色现主人，原件的主人列记他这一次归属；过户之后查到前主人留下的原件回 `ErrForeignOriginal`。
  - **服务端代全员发起**（2 帮会活动、4 赛事、5 瑞兽迎春、6 帮战、7 生死状）：调用里没有 `owner_id` 这名玩家的会话，有的 `owner_id` 根本不是玩家。不核调用者，主人列留空。
  - 两类都不放松全员归属：准入事务按票据上的原件逐人锁护栏（`lockOriginalPlayers`），票据的归属取自各人的网络档案，对不上整笔拒绝。「不核调用者」只是不要求调用者是某一名玩家，不是不核参与者。
- **用例**（`direct_admission_native_test.go`，真实护栏）：`TestDirectIntentKindsInUseAndWhoStartsThem`（号与规则的表）、`TestDirectTiDBServerStartedIntentsNeedNoCallerSession`（4 / 5 / 6 / 7 无会话可查原件，4 / 6 / 7 可准入且主人列为空）、`TestDirectTiDBPlayerStartedIntentStillRequiresTheOwnerSession`（残局坊：无会话、别人的会话都被拒，本人会话准入后原件记他的归属）。
- **没覆盖的**：瑞兽迎春的准入还要成局原件里的活动开放时间窗，用例只核到查原件；四个玩法的整条开局链路（建房、进场）要靠 Gemini 的冒烟确认。

### 2026-12-10：请求收据的保留期（客户端与服务端各守一半）

（Go 与客户端 C#，未编译、未运行，待 Gemini；Java 待做，已登记 Java 仓 `PARITY.md`。完整设计、逐表的可删条件与不清的原因见 [player-data-capacity-and-slimming-audit.md](./player-data-capacity-and-slimming-audit.md) §9.1）

- **做了什么**：`match_join_intent`、`team_action_receipt`、玩家本人发起的 `match_direct_intent`（kind 1、8）、已关单的 `team_launch`（连同 `team_launch_role`）终态满 30 天整行删。循环 `match.request_receipt.purge`，代码在 `go/match/internal/authority/request_receipt_purge.go`。
- **依赖的约定**：客户端的原件从第一次落盘起只留 7 天，过期不再重放（`mmorpg-client` 的 `DurableRequestFileStore.MatchRequestMaxAge`）。过了保留期的 `request_id` 再来，服务端按新请求办，照常过准入。
- **以后改这一块要守的**：
  - 给这几张表加新的读者之前，先确认它在行被删之后的表现。现有读者都是「同一请求按主键重放」，查不到就按新请求或「结果未知」处理。
  - 新加一种由客户端持久保存原件、靠服务端收据判重的请求时，客户端的保留期必须远短于服务端收据的保留期，两个数写在同一次改动里。
  - 由服务端业务持有原件的意图类型（kind 2、4、5、6、7）不在清理范围：那些业务的重放没有期限。要清它们，先给各自的发起方定期限。
  - 只删终态行；`created_ms` / `enqueued_ms` 为 0 的行不删。新加写入点必须填时间列，漏填只会让那一行永远留着。
  - 客户端里凡是在等服务端给某个旧请求下结论的状态（排队中、开局待确认），都要跟着本机原件一起过期：服务端清掉收据之后，不会再给出那个结论（2026-12-11 补：`BattleClient.JoinIntentExpired`、`TeamClient.ObserveStartIntent`）。

### 2026-12-13：建房成功就关整队单，上一局的票当场释放

（Go。12-13 落码，12-15 随 `7a42bd5f6` 入库；CI 的编译与不连库单测通过，真库用例与联机冒烟没有跑过的记录，待 Gemini。12-18 复核时把入口放票改成限时的抢先一步，入队、查排队状态、活动与帮战预检四处旧入口同日收成同一写法，过户遇到在途的个人结算也改成当场确认（见「改法 2」与「代价与边界」）；这部分在工作区，未编译。两处问题都是读代码查出来的，没有线上现象。Java 版第一条本来就是这样做的，第二条待做，已登记 Java 仓 `PARITY.md`。）

- **问题 1：一名不再上线的队友挡住整支队伍。**
  - 整队开战的原件 `team_launch` 建房成功后停在 4，要等全员的票都从 3 放成 4，才由后台循环关成 5。
  - 没关之前，占用护栏把每名成员都算「还在整队开战里」（`requireEntryOriginalsTx`、`playerHasBattleEntryTx`、`RoleFencePending` 都看 `team_launch_role`；2026-12-22 起只看成员行自己的状态，不再连着整队行核）。
  - 票要本人的结算在场景服执行了才放。一名队友打到一半退出游戏、之后不再上线，他的结算一直执行不了，整队单就永远关不了。
  - 结果：已经结清的队友也排不了队、开不了新的整队、进不了帮会历练、看不了观战、过不了户。12-07 只给「队友注销」开了口子（关单认墓碑），不注销、只是不上线的队友照样挡。
- **问题 2：票只在少数几处放。**
  - 结算执行之后把票从 3 放成 4，要有人去收件箱核一次 APPLIED（`RefreshBattleSettlementReceipt` → `ReleaseCompletedReady`）。原来只有入队、查排队状态、活动开局与帮战的预检，以及后台巡检 `match.global.ready.scan` 会做。
  - 其余要空票的入口见到 3 就按「战斗中」拒绝：整队开战预检、切磋应战、生死状、残局、赛事开局、单人试炼、整队直接开战、帮会历练占用、观战、过户。玩家只能等巡检。
  - 巡检每个副本每 500 毫秒翻一页 8 张，一圈多长 = 本副本名下已建房的票数 ÷ 16 秒，随在打的局数涨；等待行另有 5 秒到 5 分钟的退避。
  - 打完马上接下一局是最常见的操作，正好撞在这段空窗上。生死状还会出现「先认领、再因为票没放而作废」。
- **改法 1：建房成功就关整队单。**
  - `FinishTeamLaunchTx`（`team_maintenance.go`）：成局到 4（建房成功）与不再重排的 5，都把 `team_launch` 与全部 `team_launch_role` 直接关成 5。可重排的中止照旧整单回队列，或按 [team-backfill-matching.md](team-backfill-matching.md) §2 第 6 条撤单。
  - 删掉：等终局的关单循环 `match.team.sql.completed`、`CloseCompletedTeamLaunch` / `closeCompletedTeamLaunchOnce`、`lockClosingTeamOriginals`、`rolefence.Expect.AllowRemoved`、`removalPendingLaunchSQL`。
  - `team_launch.state` 的 4（已建房）不再写入，取值只剩 1、2、3、5；`team_launch_role.state` 只有 5 算关单。
- **改法 1 为什么安全**（逐条对着代码核过）：
  1. 建房成功的同一事务（`store.go` 的 `finish`）把成局置 4、把全员的票置 3；COMPLETE 抢在它前面到达时，由 COMPLETE 补 2 → 3（`commitBattleOutcomeLocked`）。关单要先锁着成局行核到它已经是 4 或 5（`LockTeamLaunchForCompletion`），所以关单那一刻每名成员的票都已经是 3。
  2. 票离开 3 只有三条路：这一局确证 ABORT（`commitAbortTx`）、本人结算 APPLIED 之后的 `ReleaseCompletedReady`、本人删角收尾 `RoleFencePurge`。入队、整队入队、点名成局、观战对已占用的票只拒绝或原样返回，不改写。
  3. 看整队单的每个入口同时也看本人的票：
     - 入队与预占：`joinOnce`、`prepareJoinOnce`；
     - 整队新开战：`RequireNewTeamLaunchTx` → `requireIdleMatchTicketsTx`；整队入队：`EnqueueTeamLaunchTx`；
     - 点名成局的准入与预占：`prepareDirectAdmissionTx`、`reserveGroupTx`；
     - 观战三处：`spectatorIntentOnce`、`requireLobbyReplayOnce`、`beginSpectatorOnce`；
     - 帮会历练占用：`playerHasBattleEntryTx`（整队与票两条都查）；
     - 过户与删角：`RoleFencePending`，第一项就是票。
     所以关单之后，还在打或没结清的人照样被自己的票挡住；挡的范围从「整队」缩到「本人」。
  4. 没有代码再读 4 这个值：恢复循环只扫 1、2、3。同一请求号重放时，原件是 5 且带 `battle_id` 的按成局状态回结论（`teamMatchIntent` 本来就按「5 也表示正常完成」处理），只有 5 且没有 `battle_id` 才回「已取消」。
- **改法 2：谁要空票，谁当场放。**
  - `logic/global_match.go` 里一组小函数，全部入口共用：按名单读票的入口用 `releaseFinishedTickets`，手里已经读到票的入口用 `releaseFinishedTicket`。票是 3 就向收件箱核一次本人的结算（APPLIED 就把发件行销成 2），再走 `ReleaseCompletedReady`。放不了的原样是 3，由调用方或提交点照旧按占用拒绝。
  - 它是抢先做的一步，不是判定（12-18 复核时定成这样）：
    - 一次入口调用里整份名单共用半秒（`finishedTicketReleaseBudget`）；调用方有截止时间时最多用掉剩下的一半，后面真正的占用判定总有时间跑。
    - 有一张没放成（收件箱慢或没答上来、角色正冻结、超时）就记一行日志、不再试后面的人。
    - 放不成不算入口失败：入口照旧按没放的票回「战斗中 / 成员未就绪 / 已占用」，结论和提示与没有这一步时完全相同。只有读票本身失败才回错误。
    - 12-13 的第一版把放票失败当成入口失败。收件箱一慢，整队开战预检会把「某某成员未就绪」变成笼统的内部错误；帮会历练占用会超过 guild 给的 1 秒，被当成 match 不可用。
  - 接入点：
    - `buildGlobalDirect` 开头对整份名单调一次。切磋应战、生死状、残局、群仙问道赛（含 BO3 下一局）、单人试炼、活动、帮战、整队直接开战都走它。
    - 整队开战预检 `TeamBattleStarter.TicketBlocked`（替掉只读的 `TeamMemberHasTicket`）。
    - 帮会历练占用 `AcquireTrialOccupancy`，对整份名单。
    - 观战 `globalWatch`。
    - 过户冻结：match 注册的护栏参与者换成 `logic.RoleFreezeParticipant`。`PrepareRoleFreeze` 被票（`authority.TicketBlocker`）挡住时放一次票、再判一遍；被在途的个人结算（`authority.SettlementBlocker`）挡住时，按玩家向收件箱确认一次（`RefreshPlayerSettlementReceipts`），已执行的销账、再判一遍。挂起判定先看票、再看在途结算，所以最多重判两遍。
  - 入队、查排队状态、活动与帮战的预检原来就会放；12-18 收成同一写法（`releaseFinishedTicket`），放票出错不再回给调用方。逐处核过，没有哪一处必须在放票出错时报错：
    - 入队（`globalJoin`）的普通排队：没放掉的票由提交点 `prepareJoinOnce` 在本人护栏锁内重读，回「已有票」（`ErrAlreadyQueued`，带原票号）；这次请求不落意图，请求号不作废。这与结算还没执行时的回答相同，客户端本来就按它改去查状态。
    - 入队里的单人试炼（五行幻境、试炼誓约）和残局开局走的是点名成局，没放掉的票在提交点 `prepareDirectAdmissionTx` 被拒。上一条「回已有票」只对普通排队成立，写的时候没有核这条分支：这两处当时回的是「内部错误」，还打一行错误日志，因为提交点只说「冲突」，入口分不出是票被占着。12-18 第四轮改对：
      - 提交点的冲突带上占用原因（`directTicketConflict`）。它仍是 `ErrDirectConflict`，各入口既有的判断不变。
      - `joinRejection` 据此回「战斗中」（票已建房）或「已在排队」（排队、成局中，或被整队、历练占着），不打错误日志。
      - 普通排队被整队或历练占着时（`requireMatchEntryTx`）原来同样落到内部错误，同一处一并改对。
      - 客户端在全球排队模式下对入队的拒绝不看提示，直接改去查状态，所以玩家看得到的变化主要在残局开局；服务端不再把业务拒绝记成错误。
    - 查排队状态（`GetQueueStatus`）：照实回这张票的状态（READY），客户端按 `retry_after_ms` 再问。
    - 活动、帮战的预检（`precheckMember`、`precheckGuildWarMember`）：照旧按在途票拒绝——成员未就绪，或成员在战斗中并带上那一局的号。
    - 改之前，放票出错时入队和查排队状态回 gRPC 错误，两处预检回 INTERNAL。没有用例钉着这个行为：12-18 第一轮的记录说「各有用例钉着」，是只看了搜索结果没读用例，那些断言钉的是签名校验与会话读取。
  - 后台巡检留着兜底：没有人再去碰的票（打完就下线的玩家）由它从 3 收成 4。它是后台循环，放票出错照旧记日志并退避（`HoldRelay`），不属于入口，没有动。
  - 判据一个字没动，只是把「核一次、放票」提前到用到的时候：放票仍然只认本人原归属下签名的 APPLIED 收据加 COMPLETE 终局，仍然在本人护栏锁内对票做 CAS。还在打的、结算没执行的、收件箱答不上来的，都放不了。
- **时序（两人整队，一人打到一半退出、不再上线）**：
  1. 整队成局 → 建房成功：成局 4、两人的票 3（同一事务）。
  2. 队伍收尾（`match.team.sql.forming`）：解名册锁，整队单与成员行关成 5。
  3. 打完，COMPLETE：给每人写一行个人结算发件行，发件箱投进收件箱。
  4. 在线的那位：场景服执行结算，收件箱 APPLIED。他点下一局，入口当场核到 APPLIED，票 3 → 4，放行。
  5. 没上线的那位：结算没执行，票停在 3，只挡他自己。哪天他上线，结算执行，他走到任何一个入口时当场放票。
- **没选的做法**：
  - 关单循环留着，只是改成等终局（COMPLETE / ABORT）而不等票：仍然要一个循环翻遍在打的整队，关单拖到对局结束；而这段时间真正挡人的本来就是票，多留一道整队锁换不来任何东西。
  - 个人结算发件箱确认 APPLIED 时顺手放票：发件箱现在只写自己的发件行，放票要另拿本人的护栏锁、另开事务，等于每行结算多一笔写；发件箱自己也有批量上限和退避，玩家还是可能等。入口当场放已经让在线玩家不依赖任何后台。
  - 调大巡检的页和并发：成本随在打的局数涨，仍然是「等一圈」，只是圈短一点。
  - 结算一执行就由场景服通知 match 放票：多一条跨服务通知要保证送达，丢了还得靠巡检。入口当场核是拉取，没有送达问题。
- **代价与边界**：
  - 这些入口对名单上每个人多一次按主键读票（`player_id` 是票表的分区列，只读一个分区）。票是 3 的人再多一次读发件行、一次带护栏锁的短事务。
  - 只有结算已入箱、还没确认（发件行 `dispatch_state=1` 且 `inbox_seq>0`）时才向收件箱发一次查询。还在打的人没有发件行，不发查询。整份名单的放票合计不超过半秒，也不超过调用方剩余时间的一半。
  - 收件箱慢或答不上来时，放票做不成，入口照旧按占用回答，与改动之前一模一样。
  - 过户：被票挡住时多一次放票尝试，在冻结事务之外做，试探（dry-run）也会放——放掉的是巡检迟早要放的同一张票，不是替过户改状态。放票最多用掉协调者剩余时间的一半（准备 1.5 秒、试探 0.8 秒），收件箱慢的时候照旧在截止时间内回「有挂起」。
  - 过户不再等后台（12-18 补）。原来还剩一种要等：ABORT 那一局的作废结算在途——票在 ABORT 里就放回 4，挡过户的是发件行 `match_battle_settlement_source`，要等发件箱查到 APPLIED 才销账。
    - 12-18 第一轮的记录写「最长等 5 分钟、会自己解开，不加当场确认」，不对。发件箱的等待页按到期先后取，每个副本每 2 秒 4 行，也就是 5 分钟 600 行。不再上线的玩家留下的行每 5 分钟到期一次、永远销不了账；一个副本名下这类行超过约 600 行之后，等待页就一直排着队，新行排在它们后面。
    - 要等的时间 ≈ 这类行数 ÷ 2 秒：1 万行约 83 分钟，10 万行约 14 小时，而且随运营时间只增不减。把批量和并发调到上限（256 行、32 并发）只是把拐点推到约 3.8 万行。
    - 现在过户冻结当场按玩家确认：已入箱、还没销账的行（`dispatch_state=1` 且 `inbox_seq>0`）逐行向收件箱查，已执行的销账，一次最多 8 行，与放票共用同一段时间预算。判据与发件箱、与按票的当场确认是同一段代码：只认签名的 APPLIED 收据，按原归属、条目号、摘要做条件更新。
    - 还没入箱的行（`inbox_seq=0`）不在这里投。首投页与等待页分开取，不受那份积压影响，几秒内就投出；这几秒里过户照旧回「有挂起」。
  - 不再上线的玩家，票永远停在 3、发件行停在 1。巡检与发件箱的等待页会一直带着这些行，数量随时间涨。这份积压不用处理：没有任何玩家操作在等它（入口当场放票，过户当场确认），它只让巡检一圈、等待页一轮变长；后台每秒做的事有上限，不随积压涨。总量也有上限：票一人一张，占着就开不了新局，所以每名不再上线的玩家最多留下一局的发件行。
  - 旧库：停在 4 的整队单不会再有人关。项目未上线，清 match 库重建；或一次性把 `team_launch` 与 `team_launch_role` 的 4 改成 5。
- **水平扩展**：
  - 少了一个每副本每 500 毫秒翻一遍的循环。
  - 放票的次数跟着「玩家开下一局」走，不跟在打的局数走。
  - 任何副本都能放，没有归属要求：互斥靠本人护栏副本的行锁和票行的 CAS，两个副本同时放同一张票只有一个改到行。过户的当场确认同样不挑副本：销账是发件行上的条件更新，与发件箱同时确认同一行也只有一方改到。
  - 后台巡检和发件箱仍按片分工，只做兜底。
- **用例**（真库，要 `MATCH_IT_TIDB`，CI 不跑）：
  - `authority/role_removal_settlement_test.go` 的 `TestTeamCloseTiDBAtRoomCreationLeavesOnlyEachMembersOwnTicket`：建房成功关单后两名成员都被自己的票挡住；一人结清后马上能开新整队、能过户，另一人照旧被挡。
  - 同文件 `TestPendingTiDBRemovalReleasesOnlyCompletedBattle` 的整队四行：已关单两边都放；没关单、成员行没跟上、整队原件缺失，两边都挡。
  - `logic/release_finished_ticket_native_test.go` 的 `TestFinishedTicketTiDBIsReleasedAtEveryEntry`：整队开战预检、点名成局、帮会历练占用、观战、入队、查排队状态、活动开局预检、帮战开局预检、过户冻结九个入口，各核三段：结算没执行 → 照旧占用、票仍是 3；收件箱答不上来 → 同样按占用回答、不报错；结算已执行 → 放行、票变 4。
  - `authority/role_removal_settlement_test.go` 的 `TestPendingTiDBTransferConfirmsAppliedSettlementsOnDemand`：按玩家确认只查已入箱的行；还没执行的不销账、照旧挡过户；已执行的销账；没入箱的和别人的行不碰。
  - `logic/release_finished_ticket_native_test.go` 的 `TestRoleFreezeTiDBConfirmsInFlightSettlementOnDemand`：过户冻结被在途结算挡住时当场确认，没执行照旧挡，已执行放行。
  - 不连库的（入库后 CI 会跑）：`logic/join_rejection_test.go` 的 `TestJoinRejectionAnswersHeldEntryAsBusyNotInternal`、`authority/direct_ticket_conflict_test.go` 的 `TestDirectTicketConflictKeepsConflictAndSaysWhy`。
  - 不连库的：`shared/rolefence` 的 `TestCheck` 去掉三条 `AllowRemoved` 用例；`tools/scripts/tests/loop_liveness_alerts_contract.tests.ps1` 的循环点位从 17 个改成 16 个。
- **交 Gemini**（协议不用再生成：`proto/team/team_authority.proto` 只改了 `state` 的两处注释，生成物 12-15 已带着新注释入库）：
  1. 先编并跑不连库的单测：在 `go/match` 下 `go build ./... && go vet ./... && go test ./... -count=1`（12-18 改的 18 个 Go 文件只过了排版检查）。
  2. 清掉本机旧的 match 库（或按上面「旧库」改数据）。
  3. 带 `MATCH_IT_TIDB`、`MATCH_IT_REQUIRE_TIDB=1`，在 `go/match` 跑 `go test ./internal/authority/... ./internal/team/... ./internal/logic/... -run "TeamClose|FinishedTicket|RoleFreeze|Pending|Removal|Purge|Terminal|TeamTiDB|GlobalWatchTiDB|EntryTiDB" -count=1`，要求 0 SKIP。
  4. 冒烟两条：两人整队开战，一人打到一半退出游戏，另一人打完后能立刻再排队、再开整队；整队打完后队长立刻再开一局，不被「成员在战斗中」拒绝。
  5. 红了保留首错原文，交回 Claude Code。
