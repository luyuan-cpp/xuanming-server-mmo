# 控制面命令 topic:从"一节点一 topic"改为"固定分区 + 按 node_id 取模寻址"

> **2026-10-30**:迁移窗口已结束。`Kafka.DisableLegacyPerNodeTopic` 和 C++ 的旧订阅分支都已删除,下文关于切换步骤的内容只作历史保留。

> 状态:已落码(2026-09-08)。迁移开关 `Kafka.DisableLegacyPerNodeTopic` 默认 `false`,
> 全部生产者切完后置 `true` 才算完成。

## 0. 一句话

控制面命令(`GateCommand` / `SceneCommand`)不再一个进程一个 Kafka topic,改成
**一个节点类型一个 topic + 固定不可变分区数 P**,`partition = node_id % P`;
生产端显式指定分区,消费端 `assign` 自己那一个分区(不进 consumer group)。

---

## 1. 两个问题

### P1(正确性,HIGH):僵尸前任把继任者饿死

老寻址是 `gate-<node_id>` / `scene-<node_id>`,consumer group 是 `<type>-group-<node_id>`
(`node_kafka_command_handler.h`)。而路由 `node_id` 由 `node_allocator.cpp` 用**最小空闲扫描**
立刻回收 —— 没有隔离期,而且最小空闲的那个槽恰好就是"前任最可能还活着"的槽。

```
T0    gate A 拿到 node_id=5,加入 gate-group-5
T1    A 被冻结(GC 停顿 / cgroup freeze / 宿主机 live-migration / 网络分区),
      但 librdkafka 的后台心跳线程仍可能维持成员资格,或它只是"看起来死了"
T1+   etcd lease 过期,node_id=5 被回收
T2    gate B 启动,拿到 node_id=5,也加入 gate-group-5
T3    Kafka 把 gate-5 的分区判给 group 里的**一个**成员
```

判给 B 时一切正常。**判给 A 时**,A 消费掉本该给 B 的命令,再按 `target_instance_id`
(进程 uuid,`node.cpp:506` 每次启动重新生成)发现不是自己的、丢弃;B 永远收不到 ——
登录绑定(BindSession)、进世界(RoutePlayer)、踢人(KickPlayer)、租约过期清理、
战斗绑定(BindBattle)与结算(BattleSettlement)全部**静默消失**。

关键区分:`target_instance_id` 这道过滤是对的、也是必要的,它防的是**错执行**
(A 拿 B 的会话去做事)。但它防不住**饿死**:消息被别人吃掉这件事,过滤器看不见。
问题出在"谁能拿到这个分区"这一层,不在"拿到之后做什么"这一层。

顺带确认:`target_node_id` / `target_gate_id` 这道更便宜的数字过滤,在多数 Go 生产者
(friend / guild / match)里根本没填(留 0),`ValidateCommandTarget` 遇到 0 直接放行 ——
也就是说当时真正生效的只有那一次字符串比较。本轮把它们补齐了(见 §5)。

### P2(规模,HIGH):10 万个 topic 撑不住

目标规模是 **~10 万个 scene 进程、每天重启**。一个进程一个 topic 意味着单集群 10 万个 topic:

- controller 的元数据是全量广播的,topic/partition 数直接决定 metadata 大小与传播成本;
- 每个分区在 broker 上都有独立的日志段、索引、内存与文件句柄;
- 每天重启 = 每天 10 万次 group 加入/退出,rebalance 时间随成员与分区数增长。

这三条里任何一条先塌方,表现都是"控制面整体变慢或停摆",而不是某一个玩家进不去。

---

## 2. 为什么不是"每个分片一个 Kafka 集群"

拆集群是把 topic 数摊薄的常规手段,这里**明确否决**,原因是产品形态:

> **全国同服:任意分片的玩家必须能和任意分片的玩家一起玩。**

全局池的 `match` 撮合出来的一局,参战者可能来自任意分片;`battle` 节点结算后要把
`BattleSettlement` 发回**任意** scene,把 S2C 推给**任意** gate。如果控制面按分片切成
互不相通的 Kafka 集群,`battle` 就必须先知道"目标 gate 在哪个集群"、再持有到每个集群的
producer 连接 —— 等于把分片边界重新引入到一条本来无关分片的链路上,而且每加一个分片
就要改一次全局服务的连接拓扑。这跟"全局池"的前提直接冲突。

结论:**控制面 Kafka 必须是一个可达的集群**,规模问题只能在这个集群内部解决 ——
也就是把"多 topic"换成"多分区"。分区是 Kafka 真正为规模设计的维度:P 个分区的元数据
是常数级的,和有多少个消费者进程无关。

---

## 3. 设计

### 3.1 topic 与分区

| 项 | 值 |
|---|---|
| topic 基名 | `<节点类型短名>-cmd`,即 `gate-cmd` / `scene-cmd`(沿用 `BuildDefaultKafkaOptions` 的按类型短名派生,新节点类型不用另配) |
| 有效名 | `<基名>_g<代号>`,当前 `gate-cmd_g1` / `scene-cmd_g1` |
| 分区数 P | 256(默认),**不可变契约** |
| 寻址 | `partition = node_id % P` |
| 保留期 | 1 小时(见 §3.3) |

代号(generation)带在第一代上就出现,与 `data_service` 的
`transaction_log_topic_g1` / `player_snapshot_topic_g1` 同形。这不是洁癖:当时 broker 开着
`auto.create.topics.enable` 且 `num.partitions=1`,任何抢先发消息的生产者都会把裸名字的
topic 自动建成 1 分区;带代号的名字与那个裸名 topic 互不相干,第一次就能按契约建对。
(2026-12-11 起 broker 已关自动建,见 §10;代号的写法照旧。)

用**取模**而不是哈希:两端实现必须逐位一致,取模是唯一不会因语言/库版本漂移的映射;
`node_id` 由分配器顺序发放,分布本来就均匀,哈希没有额外收益。

真源两份、由一份共享向量对拍:

- C++:`cpp/libs/engine/core/node/system/node/node_command_topic.h`(纯函数,零依赖)
- Go:`go/shared/kafkacmd/command_topic.go`
- 向量:`go/shared/kafkacmd/testdata/command_partition_vectors.json`,
  被 `go/shared/kafkacmd/command_topic_test.go` 与 `cpp/tests/kafka_command_test` 同时读取。

### 3.2 消费端:assign,不 subscribe

每个进程 `assign(topic, node_id % P)`,**不加入 consumer group**。

这一条就是 P1 的修复本身:librdkafka 在只 `assign()` 不 `subscribe()` 时走 simple consumer
模式,不发 JoinGroup、不参与任何协调。谁 assign 谁读,前任是死是活与本进程无关 ——
"分区被判给别人"这个状态不再存在。同时也把 10 万消费者规模下的 rebalance 成本一并去掉。

group id 仍然拼一个(`<基名>-<node_id>`)只为日志可读:不 subscribe 就不会 JoinGroup,
又关掉了 auto-commit,broker 上根本不会出现这个 group。

**分区契约门禁**(`KafkaConsumer::init`):assign 之前先向 broker 查该 topic 的分区数,
broker **答了一个不同的数字**就**拒绝启动**。理由是 assign 一个不存在的分区不会报任何错,
只会安静地永远收不到消息 —— 那正是"登录卡在分配场景"这类最难查的故障。宁可起不来。
(broker 冷启动期会先重试 5 次 × 1s,不把选举竞态当成契约违反。)

刻意留的一个口子:**查不到**分区数(broker 不可达、元数据还没广播开)时只记 ERROR 继续,
不拒绝启动。改造前的 `subscribe()` 在 broker 不可达时同样成功、由后台重连兜底;
把它变成启动致命等于让"Kafka 晚起一会儿"直接打死整个 gate/scene,那是本次改造引入的
新脆弱性,不是修复。真正危险的那一种(broker 答 1 分区)仍然 fail-closed。

### 3.3 offset 策略:每次启动从分区末尾开始,不提交 offset

`KafkaPartitionAssignPolicy{ startAtEnd = true, ownOffsets = true }`:
assign 时显式定位 `OFFSET_END`,并把 `enable.auto.commit` 关掉
(`auto.offset.reset` 同时设为 `latest` 作为第二道保险)。

两个理由,都不是偏好问题:

1. **offset 没有主人**。共享分区意味着同一个 `(group, topic, partition)` 会被几百个进程
   写同一个 offset。谁提交都不能代表别人的进度;提交上去只会互相覆盖,并让重启的进程
   按别人的位置起跳,**漏掉发给自己的命令**。这比不提交严重得多。
2. **回放没有收益**。发给某个进程的命令不可能早于这个进程的启动时刻 ——
   `target_instance_id` 是启动时新生成的 uuid,历史里带的都是别人的(或前世的)uuid,
   读回来只会被 `ValidateCommandTarget` 全部丢弃。从头读一遍等于白读几十万条。

代价是诚实的:**进程重启期间发给它的命令会丢**。这在旧方案里也一样成立(旧方案的
`auto.offset.reset=earliest` 看似能补,但补回来的命令带的是前世的 instance uuid,
同样会被丢弃),所以不是本次改造引入的退化。控制面命令本身也都有上层兜底:
登录/进场景由客户端重试,租约过期由 `player_locator` 的 claim 重投,
战斗结算由 scene 侧 reaper 按 `InBattleComp.deadline_ms` 兜底。

topic 保留期因此设成 1 小时:没有任何人会回放历史,长保留期只是白占磁盘。

### 3.4 生产端:显式分区

- C++:`KafkaProducer::send()` 本来就接受显式 partition 参数,加一个
  `node::kafka::ResolveCommandRoute(nodeType, targetNodeId)` 一次性给出 `{topic, partition}`。
  **不允许再自己拼 `"gate-" + id`**:topic 名与分区号是一对不可分的东西,分开写必然漂移,
  而漂移的表现是消息落到没人 assign 的分区上、Kafka 一个错都不报。
- Go:`kafka-go` 的 `Writer` 在写入路径上**忽略** `Message.Partition`,只问 `Balancer`
  (`writer.go`: `balancer.Balance(msg, partitions...)`)。所以新增
  `kafkacmd.CommandPartitionBalancer`:命令 topic 原样返回 `Message.Partition`,
  其它 topic 交给原来的 `&kafka.Hash{}`,行为不变。
  broker 分区集合里没有目标分区时(契约不符),记一行能直接定位的 ERROR,并让这次写入失败。
  **2026-12-11 修订**:原稿是「记 ERROR 再走 fallback —— 这条消息注定送不到,但沉默是最坏的结果」。
  走 fallback 等于把命令写进没人读的分区,还向调用方回成功;现在改为不降级,同批关掉生产者的自动建 topic,见 §10。

---

## 4. 读放大预算

同一个分区上坐着多个节点,每个节点读**整个分区**再按
`target_node_id` → `target_instance_id` 两级过滤。这是刻意接受的成本,算一下:

| 项 | 数值 |
|---|---|
| 目标 scene 进程数 | ~100,000 |
| P | 256 |
| 每分区的节点数 | ~390 |
| 控制面总量(全系统) | 数百条/秒,取 500/s |
| 每分区消息速率 | 500 / 256 ≈ **2 条/秒** |
| 单节点读取速率 | ≈ 2 条/秒(其中约 1/390 是给自己的) |
| 单节点浪费的解码 | ≈ 2 次 protobuf 解码/秒 |

即:**每个进程每秒多解码约两条几百字节的消息,并对其中绝大多数只做一次整数比较**。
按每条 200B 算,单节点入向带宽约 400 B/s;10 万节点对 broker 的总出向是
100,000 × 400 B/s ≈ **40 MB/s**,分摊到 256 个分区、由多个 broker 承载。
这是 fan-out 的真实代价(每条消息被投递约 390 次),但绝对量在控制面这个数量级上可以接受。

两个刻意的设计跟这条预算绑在一起:

1. **两级过滤的顺序**:先 `target_gate_id` / `target_scene_id`(整数),再
   `target_instance_id`(字符串)。整数那级挡掉约 389/390 的消息。为此本轮把留 0 的
   Go 生产者全部补齐(§5)—— 留 0 会让第一级直接放行,每条消息都退化成一次字符串比较。
2. **日志级别**:不是给自己的消息走 `LOG_DEBUG`。一个分区几百个节点、每人对每条别人的
   命令打一行 WARN,日志量会是控制面消息量的几百倍。真正该报警的是
   "node_id 是我的、但 instance 对不上"(僵尸残留),那一条仍然是 WARN。

**P 的选取**:P 太小 → 读放大随节点数线性上升;P 太大 → 回到 P2 的元数据问题,而且
每个分区都要有独立的日志段。256 在 10 万进程下给出 ~390 的放大比,而 256 个分区对单个
Kafka 集群是完全常规的规模。P 必须能覆盖节点数的**分布**而不是数量:`node_id ∈ [1, 2^17)`,
`% 256` 把它们均匀铺开。

---

## 5. 被"补齐"的生产者(target_node_id / target_gate_id)

| 生产者 | 改动前 | 改动后 |
|---|---|---|
| `go/friend/internal/kafka/gate_command_builder.go` | `TargetGateId` 留 0 | 由 `gate_push` 传入 gate node id 并填上 |
| `go/guild/internal/kafka/gate_command_builder.go` | 同上 | 同上 |
| `go/match/internal/kafka/gate_command_builder.go` | 同上 | 同上 |
| `cpp/nodes/battle/logic/battle_room_manager.cpp` `SendGateCommand` | `target_gate_id` 未设 | 设为 `routing.gate_node_id()` |
| `cpp/libs/services/scene/battle/system/player_battle.cpp` BindBattle | 同上 | 设为 `gateRoute.gateNodeId` |
| `go/scene_manager` / `go/player_locator` | 本来就填了 | 不变 |

共享收口 `kafkautil.GateCommandBuilder` 的四个方法因此各多一个 `gateNodeID uint32` 参数。

另外,`gate_id` 解析不出数字时一律 **fail-closed**(返回错误),不再有"发到 0 号分区"这种
默认行为 —— 0 号分区上坐着 `node_id` 是 256 倍数的那些节点,命令会被它们读到再丢弃,
等于静默丢消息。

---

## 6. 分区数契约:怎么改

分区数是**寻址协议**的一部分,不是容量参数。与 `db_task`
(`docs/design/db-task-kafka-partition-contract.md`)同一条纪律:

> **绝不在同名 topic 上 `--alter --partitions`。** 扩分区会把 `node_id % P` 重映射,
> 一部分节点算出的分区号变了,而在场的消费者仍 assign 着老分区 —— 命令落到没人读的
> 分区上,静默全丢,Kafka 一个错都不报。

改分区数 = **代号 +1 换一批新 topic**。四处必须同拍(缺一处就是全丢):

1. `bin/etc/base_deploy_config.yaml` → `Kafka.CommandTopicPartitions` / `Kafka.CommandTopicGeneration`
2. `go/shared/kafkacmd/command_topic.go` 的 `DefaultCommandTopic*`,或注入环境变量
   `KAFKA_COMMAND_TOPIC_PARTITIONS` / `KAFKA_COMMAND_TOPIC_GENERATION`
3. `deploy/docker-compose.yml` 的 `KAFKA_INIT_COMMAND_PARTITIONS` / `KAFKA_INIT_COMMAND_TOPIC_GENERATION`
4. `deploy/k8s/manifests/infra/kafka-topic-init.yaml`(值由 `Apply-KafkaTopicInitJob` 从第 1 项读,
   所以改完 1 就够,但要重跑 `k8s_deploy.ps1 -Command infra-kafka-topics`)

同步向量文件 `command_partition_vectors.json` 里的 `default_partitions`,
两侧单测会因为"向量默认值与代码常量不一致"直接红。

换代号的顺序(与 db_task 的离线扩容流程同形):建新 `*_g<N+1>` → 先滚消费者(gate/scene)
到新代号 → 再滚生产者 → 老 topic 停写后按保留期过期或手工删。因为新旧 topic 名字不同,
两代可以并存,不存在"扩分区那一瞬间寻址错乱"的窗口。

---

## 7. 迁移与灰度顺序

**顺序不能换**,原因是:消费者先切、生产者后切 = 有一段时间两边都在跑;
如果反过来(生产者先切),命令会写进一个还没人 assign 的 topic,直接全丢。

1. **建 topic**:`infra-up`(或止血用的 `infra-kafka-topics`)/ compose 的 `kafka-topic-init`
   建出 `gate-cmd_g1` / `scene-cmd_g1`,各 256 分区。**必须早于任何 gate/scene 启动** ——
   否则 broker 的 auto-create 会把它建成 1 分区,消费端的契约门禁随即让节点起不来
   (这是有意的 fail-closed,不是退化)。
2. **切消费者**:发布新版 gate / scene。此时 `Kafka.DisableLegacyPerNodeTopic` 保持 `false`,
   两条路径同时消费:新 topic 走 assign,老的 `gate-{id}` / `scene-{id}` 仍走 group 订阅。
3. **切生产者**:发布 battle、scene(BindBattle)、scene_manager、player_locator、
   friend / guild / match。**`go/login` 由另一路发布切换**(见 §9),这一步没完成之前不能进 4。
4. **关老路径**:确认老 topic 的 lag 与写入速率归零后,把
   `Kafka.DisableLegacyPerNodeTopic` 置 `true` 并滚一次 gate/scene。
   **P1 到这一步才算彻底关闭** —— 老路径仍是 group 订阅,窗口期内它上面的僵尸争夺照旧存在。
5. **回收**:老 topic 停写后按 retention 自然过期;想早点回收磁盘再手工 `--delete`。

### 混版窗口里会发生什么

| 场景 | 结果 |
|---|---|
| 新消费者 + 老生产者 | 命令走老 topic,被步骤 2 保留的 legacy 路径消费,正常。**P1 在这条路径上仍存在。** |
| 新消费者 + 新生产者 | 走新 topic 的指定分区,正常,P1 不存在 |
| 老消费者 + 新生产者 | **命令丢失**。所以顺序不能倒过来:先滚完全部 gate/scene 再动生产者。 |
| 同一条命令被两条路径重复投递 | 不会:每个生产者只写一个 topic,切换是进程级的,不双写。 |
| 一个 gate 的两代实例同时在场(滚动重启) | 两代各自 assign 同一个分区(assign 允许重复消费),各自按 `target_instance_id` 过滤,只有正主执行。这正是新方案相对 group 模式的关键差别。 |

### 回滚

把 gate/scene 回滚到旧版本之前,**必须先把生产者回滚**(顺序与上线相反),
否则新生产者写的 `*-cmd_g1` 没人读。老 topic 在 retention 内仍然存在,回滚窗口就是它的保留期。

---

## 8. 落码清单

**C++**

- 新增 `node_command_topic.h`(纯寻址契约)、`node_command_route.h`(接配置的落地层)、
  `node_kafka_command_filter.h`(从 handler 拆出的目标过滤,便于单测)
- `node_kafka_command_handler.h`:注册新 topic 的 assign 消费者 + 迁移窗口的 legacy 消费者
- `kafka_partition_assign_policy.h` / `kafka_consumer.{h,cpp}`:分区契约核对、`OFFSET_END`、关 auto-commit
- `kafka_manager.{h,cpp}` / `node.{h,cpp}`:透传策略
- `config.cpp` + `proto/common/base/config.proto`:三个新配置键
- 生产者:`battle_room_manager.cpp`、`player_battle.cpp`

**Go**

- 新增 `shared/kafkacmd`(寻址 + Balancer + 向量对拍)。**没有放进 `shared/kafkautil`**:
  后者装着依赖 sarama ClusterAdmin 的 topic 预建,而 `scene_manager` / `player_locator`
  只需要"往哪个分区发",不该因此被拖进一个 admin 依赖。
- `shared/kafkautil/gate_push.go`、`scene_manager`、`player_locator`、`friend`、`guild`、`match`

**部署**

- `deploy/docker-compose.yml`(建命令 topic;删掉 per-node topic 的预建循环)
- `deploy/k8s/manifests/infra/kafka-topic-init.yaml` + `tools/scripts/k8s_deploy.ps1`
- `deploy/k8s/README.md`(per-node topic 停建的说明)

---

## 9. 已知边界 / 待办

### 2026-10-15 事件入口边界（第 4 批源码方案）

节点命令的事件入口由消息上的 `option (OptionKafkaIngress) = true` 显式开放，未标注默认拒绝。标注位只回答是否允许进入，入口由文件位置决定：`common/event` 进入 scene，`contracts/kafka/gate_event.proto` 进入 gate。生成器拒绝标注在其它目录或含 `entity` / `*_entity` 字段的消息。

生成的节点本地 `DispatchSceneKafkaCommand` / `DispatchGateKafkaCommand` 先检查对应的 constexpr 白名单，再解码并直接调用生成的静态 handler；未允许的事件记 ERROR，解码失败记 WARN，不依赖 dispatcher 订阅。gate 的空载荷信封映射也经过该白名单；节点 hook 必须显式指定派发函数。`target_instance_id` 检查仍在派发前，legacy topic 与共享 topic 走同一入口。

当前开放 scene 的结算、结算确认、队伍刷新、收件箱提醒 4 个事件（42/45/48/49），以及 gate 的路由、重定向、绑定、踢线、租约到期、单人推送、玩家集合广播、场景广播、全体广播 9 个事件。进程内事件使用所属模块的 C++ 结构体，携带所属 registry 的句柄，只能由本进程发送。后续新增跨进程事件时在 proto 标注，不另维护手写白名单。

白名单生成产物已随 `526780b4e` / `de4960bee` 落盘；本轮改为节点本地直接调用 handler，统一重生成、编译与运行验收待执行。

- **`go/login` 未切**:本轮由另一路会话在编辑,`login` 仍然写 `gate-{id}`
  (`go/login/internal/svc/servicecontext.go` 的 BindSession / KickPlayer 两处)。
  legacy 消费路径就是为它留着的;它切完之前不能置 `DisableLegacyPerNodeTopic=true`。
- **`node_allocator` 的最小空闲扫描不变**(本轮刻意不动)。P1 的修复不依赖它改 ——
  即使 `node_id` 立刻被复用,assign 模式下也不会出现"分区被判给前任"。
  `docs/design/node-id-overhaul-plan-20260908.md` 的隔离期方案是另一条线,
  解决的是**发号器 worker id** 的撞号,与本文的路由 `node_id` 不是同一件事(该文 §改造 B
  正是要把两者解耦)。
- **进程重启窗口内的命令仍会丢**(§3.3),依赖各链路已有的上层重试兜底。
  真要做到不丢,需要的是"命令有确认与重投"的语义,那是另一张票。
- **`centre-{id}` 等其它节点类型**:`BuildDefaultKafkaOptions` 是按类型短名派生的,
  这些类型一旦启用 Kafka 命令通道就会自动落到 `<类型>-cmd_g<N>`,
  但对应的 topic 需要在 `kafka-topic-init` 里补一行预建。当前只有 gate/scene 在用。

---

## 10. Kafka 写入收口:不自动建 topic、命令契约不符时写入失败(2026-12-11)

> 状态:已落码,**未编译、未测试**,待 Gemini 验证(命令见 §10.6)。Claude Code(Go 部分 Fable 5.2 Max;broker、C++ 与部署部分 Opus 5.5)。
> 同日续改(Opus 5.5):把 §10.4 初稿里还能在代码里收的遗留当场收掉,见 §10.2 末尾「契约环境变量写错时不猜」起的三段。
> 起因:排查 scene_manager「启动后第一次进场慢 1 秒」时通读了 Kafka 写入路径。慢的不是 Kafka
> (结论见[进场事故复盘 §7.6](../ops/incident-local-restart-enter-scene-reentry-barrier-2026-12-09.md)),
> 但读出了下面几处「消息注定送不到,调用方却拿到成功」,以及整套集群靠 broker 自动建 topic 兜底。
> 负责人 2026-12-11 要求查出的问题当场按最标准的做法修,不留到以后。

### 10.1 需求分析

命令 topic 的分区数是寻址协议的一部分(§6),目标节点只 assign `node_id % P` 那一个分区(§3.2)。
生产端因此只有两种合法结局:**命令进了目标分区,或者调用方拿到错误**。改之前有两处做不到:

1. **分区对不上时回成功**。kafka-go 的 `Balancer` 接口回不了错误,`CommandPartitionBalancer` 在
   「broker 分区集合里没有目标分区」时记一行 ERROR,然后把消息交给 fallback 的 key 哈希:
   命令被写进一个没人读的分区,`WriteMessages` 回 nil。
   同一条规则在 `go/login` 的 sarama 分区器(`command_partitioner.go`)里从一开始就是「不降级、直接报错」,
   它的注释还写着两边的规则必须逐字相同。
2. **生产者自己把 topic 建坏**。`scene_manager` 与 `match` 的命令 Writer 开着 `AllowAutoTopicCreation`。
   broker 开着 `auto.create.topics.enable` 且 `num.partitions=1`,命令 topic 缺失时,第一条命令就把它建成 1 分区。
   同名 topic 不能改分区数(§6),这一下只能人工删掉重建或换代号。其余 Go 生产者(login、player_inbox、go/db
   审计发件箱、死信、lag 探针)早就是 false;friend、guild、mail、player_locator、chat 没写这个字段,零值就是 false。
3. **整套集群靠 broker 自动建兜底**。三份 broker 定义(compose、调试 compose、K8s `kafka.yaml`)都开着
   `auto.create.topics.enable`,客户端这边又有三处会请求自动建:C++ 消费者显式设了 `allow.auto.create.topics=true`;
   librdkafka 对生产者的缺省就是 true;kafka-go 消费组读分区时发的元数据请求把 `AllowAutoTopicCreation` 写死成 true
   (`conn.go` 的 `ReadPartitions`,调用方改不了)。只关 Go 的两个 Writer 堵不住:任何一处抢先,契约 topic 就被建成
   1 分区、保留期取 broker 缺省值。从全部读写点往回盘点 topic(§10.2 的表)之后,还发现 C++ 资产获取异常告警的
   `anomaly_alert_topic` **没有任何建立方**,一直是被第一条告警自动建出来的:1 分区,保留期取 broker 缺省值
   (本机与 dev 30 分钟,prod-like 1 小时)。

前两处叠在一起的后果:`EnterScene` 回成功并进了去重缓存,gate 永远收不到 `RoutePlayer`,玩家卡在进场,
服务端只有一行 ERROR。会走到这一步的场景不是假想的:

- topic 预建没跑或失败就起了服务;
- 运维删 topic 重建的间隙有生产者在发(`tools/scripts/kafka_offset_reset.ps1` 的报错文本专门提醒过这件事);
- broker 的元数据丢失后 topic 被重新自动建出来(旧 emptyDir 时代发生过,见 `deploy/k8s/manifests/infra/kafka.yaml` 文件头)。

### 10.2 设计分析

**契约不符时不降级**(`go/shared/kafkacmd/command_topic.go` 的 `CommandPartitionBalancer.Balance`):
命令 topic 一律返回 `Message.Partition`,目标分区不在 broker 分区集合里时也一样,并保留那行 ERROR。
写入之所以会失败,靠的是 kafka-go 自己的路由:

- `Writer.WriteMessages` 把 Balancer 的返回值原样当作分区号(`writer.go`,不做校验);
- produce 请求发出前要按集群元数据找这个分区的 leader(`transport.go` 的 `sendRequest` 调
  `produce.Request.Broker`),元数据里没有这个分区就在本地回 `protocol.ErrNoPartition`,不发往 broker;
- 这个错误不带 `Temporary()`,`MaxAttempts` 再大也不重试,`WriteMessages` 立刻回错。

调用方各自已有的发送失败路径接住它:scene_manager 是推路由失败 → 单调回滚 → 应答 7;其它服务按各自的重试或上层兜底(§3.3)。
topic 被按契约重建之后,kafka-go 的元数据缓存(`MetadataTTL`,缺省 6 秒)刷新,写入自行恢复,不用重启。

**生产者不自动建**(`go/scene_manager/internal/svc/servicecontext.go`、`go/match/internal/svc/servicecontext.go`):
`AllowAutoTopicCreation: false`。两个 Writer 的全部调用点逐个核过,只发 `gate-cmd_g<N>` / `scene-cmd_g<N>`
(scene_manager 3 处;match 的队伍刷新与 `kafkautil.PushToPlayer`;match 的战斗结果另有一个本来就是 false 的 Writer),
两个 topic 都由部署侧预建(compose 的 `kafka-topic-init`、K8s 的同名 Job),所以关掉不影响任何别的 topic。
关掉之后 topic 缺失的表现是:元数据答 `Unknown Topic Or Partition`,`WriteMessages` 回错,topic 不会被建出来;
预建补上后同样在一个元数据周期内自行恢复。

**broker 关掉自动建**(`deploy/docker-compose.yml`、`deploy/debug/compose.game.yml`、`deploy/k8s/manifests/infra/kafka.yaml`):
`auto.create.topics.enable=false`。这是 Kafka 生产环境的通行配置,也是唯一不依赖每个客户端都配对的办法:
客户端的开关只管它自己发的元数据请求,broker 关掉之后谁也建不出契约之外的 topic。消费位点、事务状态这些内部 topic
由 broker 自己建,不受这一项影响。Java 版的 broker 早就是关的(Java 仓 `deploy/compose/infra.yaml`)。

**C++ 客户端也关**(`kafka_consumer.cpp`、`kafka_producer.cpp`:`allow.auto.create.topics=false`)。broker 已经关了,
这一项是第二道:有人拿一个开着自动建的 broker 跑节点时,C++ 这边也不去建。关掉之后:

- gate / scene 启动时契约门禁查分区数,topic 不存在时 broker 回 `Unknown topic or partition`,门禁走「查不到」分支:
  记 ERROR、照契约 assign、不拒启(§3.2 的既有边界)。librdkafka 每秒扫一次 topic,分区数为 0 的会重查元数据
  (`rdkafka_topic.c` 的 `rd_kafka_topic_scan_all`),预建补上后一秒左右开始消费。之前这次查询会顺手把 topic 建成 1 分区,
  门禁随即拒启,只能人工删 topic。
- 生产者发往不存在的 topic 得到 `Local: Unknown topic`(当场或在投递回调里),走各调用点已有的发送失败路径。

**补上没有建立方的 topic**:`anomaly_alert_topic` 加进全部四份预建清单(compose 的 `kafka-topic-init`、K8s 同名 Job、
`tools/scripts/prepare_docker_debug.py` 生成的调试环境预建脚本、`tools/scripts/start_game.ps1` 的本机契约清单),
3 分区、保留 7 天,与 `match-results` 同档。仓里还没有它的消费者,分区数只决定将来消费者最多几个副本并行;
7 天给人工排查留余量。为什么不像 Java 版那样干脆不发,见 §10.5。

全部 topic 与建立方。盘点从读写点往回找,不从预建清单出发:Go 的全部 Writer / Reader / 消费组与 `EnsureTopics`、
C++ 的全部 `KafkaProducer::send` 调用点与消费者 topic 基名、`tools/` 与 `robot/` 里的 Kafka 客户端、碰真 broker 的 Go 测试。

| topic | 谁建 | 说明 |
|---|---|---|
| `gate-cmd_g<N>`、`scene-cmd_g<N>` | 预建(compose `kafka-topic-init`、K8s 同名 Job、调试环境预建脚本) | 控制面命令,P 分区按节点号寻址 |
| `gate-spectate_g<N>`、`spectate-bcast_g<N>` | 同上 | 观战帧 |
| `chat-world-bcast_g<N>` | 同上 | 世界频道推送 |
| `transaction_log_topic_g<M>`、`player_snapshot_topic_g<M>` | 预建;data_service 启动时 `EnsureTopics` 再核一次 | 审计,只许加分区 |
| data_service 两个消费组的死信 topic | data_service 启动时 `EnsureTopics` | 只有 data_service 自己写 |
| `match-results` | match 与 guild 启动时 `EnsureTopics`(同一契约:3 分区、7 天) | 战斗结果,生产方是 match 自己 |
| guild 试炼结果消费组的死信 topic | guild 启动时 `EnsureTopics` | 只有 guild 自己写 |
| `anomaly_alert_topic` | 预建(本次新增) | C++ 资产获取异常告警,暂无消费者 |
| `__consumer_offsets` 等内部 topic | broker 自己 | 不受 `auto.create.topics.enable` 影响 |

C++ 节点里只有 gate(命令、观战两条、世界频道)与 scene(命令)有消费者,battle 只发不收。

**这几条检查挡住这一类**(没注明的都在 `go/shared/kafkacmd/command_topic_test.go`):

| 检查 | 挡什么 | 谁跑、何时跑 | 红了怎么办 |
|---|---|---|---|
| `TestNoGoKafkaClientAllowsAutoTopicCreation` | `go/` 下任何非测试代码把 `AllowAutoTopicCreation` 写成 true(kafka-go 与 sarama 两种写法都认);同日续:用了 `sarama.NewConfig()` 却没有对应的 `.Metadata.AllowAutoTopicCreation = false`(sarama 不写就是 true) | CI「Go 全模块门禁」(`.github/workflows/go-modules-ci.yml`)每次 push 到 main(不看改了哪些路径)、每个动到 `go/**` 的 PR;本机 `cd go/shared` 后 `go test -count=1 ./kafkacmd/...` | 把报出来的那一行改成 false,或给那份 sarama 配置补上 false;topic 改由 `kafka-topic-init` 或 `kafkautil.EnsureTopics` 按契约建。确有理由时在测试里加带理由的例外,不删测试 |
| `TestBrokersAndCppClientsDisableAutoTopicCreation` | 三份 broker 定义里的 `KAFKA_AUTO_CREATE_TOPICS_ENABLE=false`、C++ 消费者与生产者里的 `allow.auto.create.topics=false` 被删掉或改回 | 同上 | 把那一行改回来。确需某个环境开自动建时,先在本节写清理由和它对契约 topic 的影响,再改测试 |
| `TestKafkaGoRejectsProduceToPartitionMissingFromMetadata` | kafka-go 升级后不再拒发「元数据里没有的分区」 | 同上 | 说明 `Balance` 的契约不符分支不再 fail-closed。先确认新版 kafka-go 对越界分区的行为,再决定改 `Balance` 还是换发送方式;不能只改这条测试让它绿 |
| `TestParseCommandContract`(同日续) | 命令契约的两个环境变量写错时又回落到默认值,或报错不点名变量 | 同上 | 回落就是本节要去掉的行为,改回报错;不要为了让某个部署起得来而放宽解析 |
| `go/shared/kafkautil` 的 `TestParseReplicationFactor`(同日续) | 副本数环境变量写错时又回落到 1 | 同上(CI 跑 `go/shared` 全部包;本机 `go test -count=1 ./kafkautil/...`) | 同上 |
| `tools/scripts/tests/start_game_command_contract.tests.ps1` 的「Kafka 主题快照」一例(同日续) | 起服前核对的分区数报错丢掉实际值或本机删除命令 | CI「部署配置契约测试」(`deploy-config-tests.yml`)每次动到 `tools/scripts/**` 的 push 与 PR;本机 `pwsh -NoProfile -File` 跑这个文件 | 把报错文本补回实际分区数与删除命令 |

此外还有既有的三道运行期核对,管的是早先已经建坏的 topic:`start_game.ps1` 起服前逐个核分区数、副本数与保留期;
预建脚本建完回读;gate / scene 的契约门禁。

`TestCommandPartitionBalancer` 的契约不符用例同批改成断言「返回契约分区、不问 fallback」。

**契约环境变量写错时不猜**(同日续改,原来都是记一行 ERROR 后回落默认值):

- 命令契约 `KAFKA_COMMAND_TOPIC_PARTITIONS` / `KAFKA_COMMAND_TOPIC_GENERATION`(`go/shared/kafkacmd`):包初始化时读一次,
  不写取默认值,写了却不是正整数就 `logx.Must` 退出进程。回落的危害:这个进程与按正确值部署的节点各用一套寻址;换代号期间
  旧一代 topic 还在时,命令进旧 topic、没人读,而 `Balance` 核不出来(旧 topic 的分区集合里有目标分区)。
  校验放在包初始化里,不放各服务的启动代码:9 个服务和 `kafkautil` 的推送函数都引入这个包,包初始化是唯一不会漏的位置,
  而且失败发生在进程启动时,不在第一条命令时(Effective Go 推荐用 `init` 在正式执行前校验程序状态)。
  代价是任何引入它的进程(包括测试进程)在这两个变量非法时都起不来,这正是要的。第一次取契约时仍记那行 INFO。
- topic 副本数 `KAFKA_TOPIC_REPLICATION_FACTOR`(`go/shared/kafkautil`):不写取 1;写了却不合法时 `DefaultReplicationFactor`
  回错,`EnsureTopics` 不连 broker 直接回错,调用方(data_service、match、guild)走既有的「EnsureTopics 失败」路径:
  依赖它的消费者不启动、定时重试并打 ERROR。原来回落到 1:多 broker 集群上新建的 topic 被建成单副本,集群看起来有冗余、
  实际是单点,而副本数核对只拦「少于契约」,拦不住契约本身被猜小。这一项不放包初始化:只有建 topic 的服务用它,
  让每个引入 `kafkautil` 的服务都为它拒启,范围大于需要。
- 正常流程碰不到拒启:注入这三个变量的地方(`start_game.ps1`、`k8s_deploy.ps1`、调试环境的 `prepare_docker_debug.py` 与
  `compose.game.yml`、`deploy/gm-admin/mail-prepare.ps1`)都从同一份契约取正整数,`compose.game.yml` 没给值时直接拒绝渲染。

**sarama 的缺省值与 kafka-go 相反**:kafka-go 的 `Writer.AllowAutoTopicCreation` 不写就是 false,`sarama.NewConfig()` 不写却是 true。
`kafkautil.EnsureTopics` 的管理客户端没写,补上 `Metadata.AllowAutoTopicCreation = false`(另外两处 sarama 配置,login 命令生产者与
消费组积压探针,早就写了)。上表第一条守卫同时改为按 sarama 配置计数:只拦「显式写 true」会漏掉这一类。

**报错文本改成现在的成因与处置**:
- kafkacmd `Balance`、login 的 sarama 分区器、C++ 消费者契约门禁三处的分区不符报错,原来写「先跑预建」或「生产者 auto-create 成了
  1 分区」。topic 不存在时 kafka-go 与 sarama 在取元数据那一步就回错、走不到分区器,能走到这里的只剩「topic 在、分区数不对」,
  这时先跑预建会被预建的回读核对拦下。三处都改为:topic 已存在且分区数不同,删掉后重跑预建;有意改分区数就换代号。
- `start_game.ps1` 起服前核对的报错改成英文(AGENTS §2),写明实际分区数与副本数,并给出本机删掉重建的命令。原文「保留现有主题,
  必须协调换代,禁止原地扩分区」是命令 topic 在线上的处置:本机数据可清,对 `anomaly_alert_topic` 这类没有消费者的 topic 也不适用。
  启动脚本自己不删 topic,理由见 §10.5。

### 10.3 思想分析

- **注定送不到的消息不能报成功**。日志不是错误通道:调用方照着返回值走提交流程(回成功、进去重缓存),
  一行 ERROR 改变不了这个流程。fail-closed 的判据是调用方拿到了什么,不是日志里写了什么。
- **接口回不了错误时,让下游必然失败,并把所依赖的库行为钉成测试**。`Balancer` 只能返回一个分区号,
  那就返回一个会被库拒绝的号,而不是为了回一个 error 给 8 个服务的全部调用点换发送接口。
  代价是依赖了库的一个没写进文档的行为,所以单独用一条测试钉住它。
- **契约 topic 只有一个创建者**。分区数、保留期、副本数都在预建时声明,客户端顺手建出来的 topic 三样全是 broker 缺省值。
  生产者遇到 topic 缺失应当失败,而不是替部署侧做一个错的决定。
- **同一条规则在两种客户端库里必须同语义**。sarama 一侧早就是报错,kafka-go 一侧因为接口限制退成了记日志,
  注释却声称两边相同。规则写在一处、实现分两处时,要有东西盯住它们不走样。
- **默认值要在根上收**。客户端开关只管自己发的请求,库的缺省值(librdkafka 生产者是 true)和写死的调用
  (kafka-go 消费组读分区)会从别处把它重新打开;broker 一处关掉,所有语言、所有库、所有工具一起关。
  客户端的开关保留作第二道,不当唯一一道。
- **盘点要从读写点出发,不从预建清单出发**。对着预建清单看,永远看不出「谁也没建、靠自动建活着」的 topic;
  从每一个发送点、每一个消费者往回找建立方,`anomaly_alert_topic` 才露出来。
- **配置「不写」与「写错」是两回事**(同日续)。不写取默认值是约定;写错说明部署脚本或人出了错,猜一个默认值只会把错误推到更难查的地方
  (命令进旧 topic、topic 被建成单副本)。在能确定失败的最早一刻失败:整个进程都依赖的不可变契约在包初始化时校验,
  只有某一步用到的契约在那一步回错。
- **同一个开关在不同库里缺省值可能相反**(同日续)。kafka-go 不写是 false,sarama 不写是 true。守卫只查「显式写 true」
  会漏掉缺省为 true 的库;对这种库,要求每份配置显式写 false。
- **报错写当下的成因和能直接照做的处置**(同日续)。成因随修复变了(自动建关了),报错里的旧成因会把人引向错误的处置;
  本机与线上处置不同时,报错按它所在的环境写。

### 10.4 漏洞分析:改完之后还剩什么

> 修订说明:本节初稿把「C++ 客户端仍会自动建」与「broker 关自动建」列为遗留、另起任务。同日改为当场做完(§10.2),
> 这两条从遗留里拿掉;不采用「另起任务」的理由见 §10.5。
> 同日续:初稿还留着「`CommandContract()` 对非法环境变量回落默认值」「`start_game.ps1` 的报错对告警 topic 不适用」
> 「负向冒烟只是可选」三条,都已收掉(前两条见 §10.2 末尾三段,第三条改成 §10.6 的必做一步),从这里拿掉;
> 回落那一条初稿的保留理由与改判理由见 §10.5。下面剩的都是逐条核过、按设计就该如此的行为,不是待修的缺陷。

- **已经存在的 Kafka 数据里可能留着早先被自动建坏的 topic**(本机卷 `kafka-data`、K8s 的 PVC)。关自动建管不到它们,
  靠 §10.2 末尾那三道运行期核对发现,发现了就停,不带着坏 topic 起服。最可能撞上的是 `anomaly_alert_topic`:
  它一直是被自动建出来的(1 分区、保留期是 broker 缺省值),`start_game.ps1` 会停在
  `Kafka topic anomaly_alert_topic does not match its contract …`,报错里带着删除命令。
  它没有消费者,里面只有告警,删掉再起即可(游戏未上线,Kafka 数据可以清):
  `docker exec kafka /opt/kafka/bin/kafka-topics.sh --bootstrap-server localhost:9092 --delete --topic anomaly_alert_topic`。
- **topic 缺失时由「悄悄建坏」变成「发送失败」**。这正是要的结果,但启动顺序因此更硬:由服务自己在启动时
  `EnsureTopics` 的 topic,在它起来之前别人发不进去。逐个核过:`match-results` 的生产方是 match 自己,
  两类死信 topic 只有建它的服务自己写,其余 topic 都在任何节点起来之前预建,没有「生产方比建立方先起」的组合。
- **gate / scene 比 topic 先起时,建出来之前的那段命令收不到**:门禁记 ERROR 后照契约 assign,topic 出现后一秒左右
  开始消费,从分区末尾读(startAtEnd),topic 出现到消费者定位之间写进来的命令会被跳过。这在 §3.3 的至多一次投递语义之内,
  与进程重启窗口同性质,业务侧靠全量拉取 RPC 与上层重试兜底(微服务 zone 契约「投递语义是 at-most-once」)。
  开着维护控制(`MMORPG_MAINTENANCE_CONTROL_DIR`)的节点要先查分区水位,topic 不存在时直接拒启。正常流程里预建总是先于节点:
  本机 `start_game.ps1` 先核 topic 再起服,K8s 由 `k8s_deploy.ps1` 等预建 Job 完成再部署。普通模式下为什么不改成拒启,见 §10.5。
- **有人违反 §6 把分区数调大时,生产端不报错**:目标分区仍然存在,在场的消费者照常收到;
  之后启动的节点被消费端的契约门禁拦下。生产端只核「目标分区在不在」,不核「分区数等不等于 P」,
  因为 P 两端都取自配置而不是 broker,多出来的分区没人用,不影响寻址。
- **「契约不符 → 写入失败」只在库行为层面验证**:kafka-go 在本地拒发越界分区,由单测钉子按协议包的真实结构验证;
  真 broker 上要造一个分区数不对的命令 topic 才能走到这条分支,冒烟不专门造。§10.6 的负向一步验证的是相邻的那条
  「topic 缺失时发送失败、不会被建出来」。

### 10.5 考虑过而不采用

| 方案 | 不采用的理由 |
|---|---|
| 给全部调用点包一层带 error 返回的发送函数,在里面核分区 | 8 个服务的调用点加 `kafkautil` 的推送函数签名都要改;`Balance` 返回契约分区已经能让 `WriteMessages` 回错,改动只有一行 |
| 启动时用 admin 客户端核对分区数,不符拒启 | 只在启动那一刻有效,运行中 topic 被删掉重建拦不住。`Balance` 每条消息都拿到 broker 当前的分区集合,持续有效而且不花额外请求。另外 `kafkacmd` 刻意不带 admin 依赖(包头注释) |
| 仍走 fallback,在 `Writer.Completion` 回调里报错 | 回调在写入之后才调,消息已经进了错的分区,而且它改不了 `WriteMessages` 的返回值 |
| `Balance` 里 panic | 把一次部署错误变成进程崩溃,同一个 Writer 上别的命令也跟着丢 |
| 只关客户端的开关,broker 照开 | kafka-go 消费组读分区写死了请求自动建,librdkafka 生产者缺省也请求,总有一处关不到;见 §10.3「默认值要在根上收」 |
| broker 关自动建另起任务,先冒烟再做 | 本节初稿这么定过,怕漏掉某个靠自动建活着的 topic。改为当场做:先从全部读写点盘清 topic(§10.2 的表),漏掉的那一个(`anomaly_alert_topic`)同批补上预建;冒烟交 Gemini |
| `anomaly_alert_topic` 不预建,C++ 改成不发 Kafka(Java 版的做法) | 删掉的是 C++ 侧已设计的告警出口(`docs/design/exploit_loss_prevention_zh.md`),属于功能取舍,不该夹在这次收口里定;预建一个小 topic 的成本可以忽略 |
| `anomaly_alert_topic` 按审计 topic 那样「只许加分区」 | 它没有消费者,没有「原地加分区」的需求;早先被自动建坏的那一份直接删掉即可(§10.4) |
| ~~把 `CommandContract()` 改成非法值拒启~~(同日改为采用,见 §10.2「契约环境变量写错时不猜」) | 初稿的理由:要么在包的 `init()` 里 panic,要么给 9 个服务的启动各加一处调用;收益只覆盖剩下的那一种情形,而它已有流程与日志兜着。改判:包初始化一处就覆盖全部引入方,不需要 9 处调用;剩下的那种情形是静默丢命令,不该靠流程与日志兜 |
| 副本数环境变量也放包初始化、非法就拒启 | 只有建 topic 的服务用它。放包初始化会让每个引入 `kafkautil` 的服务(大多数 Go 服务)都为一个用不到的变量拒启;在唯一用它的 `EnsureTopics` 回错,范围正好 |
| `start_game.ps1` 发现 topic 契约不符时自己删掉重建 | 启动脚本不做破坏性动作:删 topic 会丢里面的消息,不同 topic 的删除代价不同(审计 topic 不能删)。报错给出确切的删除命令,由人或 Gemini 决定执行 |
| 普通模式下 gate / scene 发现 topic 不存在就拒启 | 刚起的 broker 在元数据追上之前,对已存在的 topic 也会答「查不到」,3 秒预算内分不清是真缺还是 broker 还没就绪;拒启会把「Kafka 晚起一会儿」变成节点起不来(§3.2 的既有取舍)。topic 真缺时节点照契约 assign、预建补上后一秒左右开始消费,缺口在至多一次语义之内(§10.4) |

### 10.6 步骤分析与执行步骤

改动(无 proto、配表、客户端改动):

| 文件 | 改了什么 |
|---|---|
| `go/shared/kafkacmd/command_topic.go` | `Balance` 契约不符时返回契约分区,不走 fallback;日志文案改为说明这条命令被拒发。同日续:命令契约改在包初始化时解析,环境变量写错即拒启;报错的成因与处置改成现在的说法 |
| `go/shared/kafkacmd/command_topic_test.go` | 契约不符用例改断言;新增库行为钉子、Go 全仓守卫、broker 与 C++ 开关守卫三条测试。同日续:新增 `TestParseCommandContract`;Go 全仓守卫加上 sarama 配置计数;`gofmt` 顺手对齐了 `TestIsCommandTopic` 的字面量 |
| `go/shared/kafkautil/topic_init.go`、`topic_init_test.go`(同日续) | 副本数环境变量写错时 `EnsureTopics` 回错、不回落到 1;`EnsureTopics` 的 sarama 管理客户端显式不请求自动建;`TestParseReplicationFactor` 改断言 |
| `go/login/internal/kafka/command_partitioner.go`(同日续) | 分区不符报错的成因与处置改成现在的说法,与 `kafkacmd` 一致 |
| `tools/scripts/tests/start_game_command_contract.tests.ps1`(同日续) | 起服前核对的分区数报错改断言:要有实际分区数与本机删除命令 |
| `cpp/libs/engine/core/node/system/node/node_command_topic.h`(同日续) | 代号后缀的理由注释加注「broker 已关自动建」 |
| `go/scene_manager/internal/svc/servicecontext.go`、`go/match/internal/svc/servicecontext.go` | 命令 Writer `AllowAutoTopicCreation: false` |
| `deploy/docker-compose.yml`、`deploy/debug/compose.game.yml`、`deploy/k8s/manifests/infra/kafka.yaml` | broker `KAFKA_AUTO_CREATE_TOPICS_ENABLE=false`;compose 的 `kafka-topic-init` 补建 `anomaly_alert_topic` |
| `deploy/k8s/manifests/infra/kafka-topic-init.yaml`、`tools/scripts/prepare_docker_debug.py`、`tools/scripts/start_game.ps1` | 补建 / 补核 `anomaly_alert_topic`(3 分区、7 天)。同日续:`start_game.ps1` 的分区数不符报错改成英文,带实际值与本机删除命令 |
| `cpp/libs/engine/infra/messaging/kafka/kafka_consumer.cpp`、`kafka_producer.cpp` | `allow.auto.create.topics=false`(消费者原来显式是 true,生产者原来取库缺省 true)。同日续:消费者的分区不符报错与 unknown topic 限频注释改成现在的成因 |
| `cpp/libs/engine/infra/messaging/kafka/kafka_partition_assign_policy.h`、`deploy/k8s/README.md`、`tools/scripts/k8s_deploy.ps1`、`docs/design/leaderboard-system.md`、`docs/design/microservice-zone-contract-20260914.md` | 注释、文档与一条报错文本:「broker 会自动建」「writer 开着自动建」的现在时说法就地标成 2026-12-11 之前;「Writer 必配」补一条不自动建 |
| `go/scene_manager/internal/logic/changesceneutil.go`、`go/scene_manager/internal/svc/owner_epoch_mint.go` | 与本节无关的同批改动:铸造确认落盘成功时记一行耗时日志,见[回退防线设计 §4.3.3](zone-redis-regression-guard-20261022.md) |

交 Gemini(本批合入前跑一次;Go 测试在 CI「Go 全模块门禁」里每次 push 到 main 还会再跑)。Go:

```powershell
cd go/shared; go build ./...; go test -count=1 ./kafkacmd/... ./kafkautil/...
```

```powershell
cd go/scene_manager; go build ./...; go test -count=1 ./internal/...
```

```powershell
cd go/match; go build ./...; go test -count=1 ./internal/svc/... ./internal/team/...
```

```powershell
cd go/login; go build ./...; go test -count=1 ./internal/kafka/...
```

命令契约写错即拒启的负向核对(与上面几条一样从仓库根目录执行;这一行**应当失败**,输出里应有
`kafkacmd: invalid KAFKA_COMMAND_TOPIC_PARTITIONS="abc"` 与 `exit status 1`;末尾会清掉这个变量,不影响后面的命令):

```powershell
cd go/shared; $env:KAFKA_COMMAND_TOPIC_PARTITIONS='abc'; go test -count=1 ./kafkacmd/...; Remove-Item Env:KAFKA_COMMAND_TOPIC_PARTITIONS
```

C++(Kafka 库被 gate / scene / battle 链接,仓库根目录执行):

```powershell
msbuild game.sln /m:1 /p:Configuration=Debug /p:Platform=x64
```

部署与脚本的契约测试:

```powershell
pwsh -NoProfile -File tools/scripts/tests/k8s_deploy_contract.tests.ps1
```

```powershell
pwsh -NoProfile -File tools/scripts/tests/start_game_command_contract.tests.ps1
```

```powershell
python -X utf8 -B -m unittest discover -s tools/scripts/tests -p prepare_docker_debug_refresh_test.py -v
```

```powershell
python -X utf8 -B -m unittest discover -s tools/scripts/tests -p rebuild_all_docker_debug_test.py -v
```

- 红在 `TestNoGoKafkaClientAllowsAutoTopicCreation` 或 `TestBrokersAndCppClientsDisableAutoTopicCreation`:有别的窗口改回了自动建,
  按 §10.2 的检查表处理。
- 红在 `TestKafkaGoRejectsProduceToPartitionMissingFromMetadata`:kafka-go 的协议包结构与预期不符(本仓钉的是 v0.4.50),
  把首错原样贴回,不要改断言。
- 红在 `TestParseCommandContract`、`TestParseReplicationFactor`,或上面那条负向核对**通过了**:环境变量写错又被悄悄回落,
  按 §10.2 的检查表处理。
- 冒烟(本机):`pwsh -File tools/scripts/start_game.ps1` 起全套。broker 的环境变量改了,compose 会重建 kafka 容器,数据卷保留。
  1. 若停在 `Kafka topic anomaly_alert_topic does not match its contract`:照报错里的命令删掉它再起(§10.4 第一条)。
     停在别的 topic 上,先看是哪个 topic、实际几个分区,再对照 §10.2 的表决定;审计 topic 走的是另一条「只许加」的报错。
  2. broker 开关生效:`docker exec kafka /opt/kafka/bin/kafka-configs.sh --bootstrap-server localhost:9092 --entity-type brokers --entity-name 1 --describe --all`
     里应有 `auto.create.topics.enable=false`。
  3. `run/logs/game-launcher/<时间戳>/kafka-topic-init.log` 里应有 `verified: anomaly_alert_topic partitions=3` 与
     `retention: anomaly_alert_topic retention.ms=604800000`(只在有缺失 topic、预建真跑了的那次出现)。
  4. 登录进场一次。scene_manager 日志应有 `Pushed RoutePlayer to Kafka`,不应有 `kafkacmd: command topic ... not in broker partition set`、
     `Unknown Topic Or Partition`;gate / scene 日志应有 `partition contract verified`,不应有 `cannot verify partition contract`。
     出现这些说明某个 topic 没按契约建好,先查 `kafka-topic-init` 的日志,不是代码回退的理由。
  5. 跑完列一次 topic:`docker exec kafka /opt/kafka/bin/kafka-topics.sh --bootstrap-server localhost:9092 --list`。
     应当只有 §10.2 表里的那些(加上内部 topic);多出来的是关自动建之前留下的,或开关没生效,对照第 2 步查。
  6. 负向冒烟(必做,同日续由可选改为必做;验证「topic 缺失时发送失败、不会被建出来」):全套在跑时删掉 `chat-world-bcast_g<N>`,
     在世界频道发一句话。chat 推送世界频道应报错,第 5 步的 `--list` 里该 topic 不应重新出现。之后停服再跑一次 `start_game.ps1`,
     它发现 topic 缺失会补跑预建。运行中删掉再重建的恢复过程不在本节的结论范围内,不据此判断。

### 10.7 Java 版(AGENTS §12)

- broker:Java 仓的 broker 早就关了自动建(`deploy/compose/infra.yaml`),审计 topic 由服务启动时自建并核对分区数。已对齐。
- 命令 topic 的两处 Go 改动:Java 版没有按分区寻址的命令 topic(服务端到 gate 的推送不走这条链),没有对应代码。
- `anomaly_alert_topic`:Java 版的检测器(`GainAnomalyDetector`)不发 Kafka,没有对应 topic。
- 没有核的:Java 版有没有发往「谁也没建」的 topic 的生产者(C++ 版靠从读写点盘点才找出一个)。broker 已关,
  这类生产者在 Java 版的表现是发送失败,不会建坏 topic。已在 Java 仓 `PARITY.md` 登记为 TODO。
