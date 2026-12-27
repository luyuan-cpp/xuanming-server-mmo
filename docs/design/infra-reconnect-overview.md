# 断线重连：处理原则与各服务现状

> 更新：2026-11-06。证据：当前工作区静态核对（HEAD `f6fddb466` 加当时其他会话的未提交改动）。审计结论由三路只读代理给出，第 4 节标「已复核」的条目已回源码逐条核对。没有编译，没有跑断网、切主或故障转移演练，不能当运行验收。行号按当天工作区，漂移时以函数名为准。
>
> 本文替换 2026-04-05 的英文旧版。旧版里的 centre 已退役；`MessageAsyncClient`（10-30 `fc504300b` 删除）、`ScheduleWatchReconnect`、go/db 的 Kafka 重试队列都已不存在；「etcd 续约失败即 `LOG_FATAL`」也早已改成重新注册。
>
> 范围：服务端进程对外部依赖的断线与重连，包括 Redis、MySQL / TiDB、etcd、Kafka、服务间 gRPC、节点间 muduo 链路、Agones。玩家客户端的断线重连见 [断线重连恢复审计](disconnect-reconnect-audit-20261020.md) 与 [断线保留](player-connection-lost-hold.md)。Java 版服务器（独立仓库）的核对见 §7，本文原则同样适用。
>
> 2026-11-06 第二轮（负责人：「全部按优先级修」）：R1、R2、R3、R5、R8、R9、R10、R11、R12、R14、R16 和新发现的 R20 已落码，R4 复核后降为低危，未编译、未测试，待 Gemini 验证；R6、R7、R13 等要先定设计的留到下一批。逐条状态见 §4.1。下面 §0~§4 的现状描述保留第一轮核对时的原文。
>
> 2026-11-06 Codex 续验仅更新 R11：负责人确认全球 Match 坏结果应保留位点并告警，取代历史“跳过并提交”建议，见 §4.1 和 `cross-zone-matchmaking.md` §13.4。位点保护定向 4 条由红转绿；Match build、vet、完整普通测试通过（438 条顶层通过、178 条外部环境用例跳过）。不代表本文其余重连修复、真实故障演练或真 TiDB 专项已经通过。
>
> 2026-12-24 第三轮：当天本机的 etcd、Redis、Kafka、MySQL 一起停了 2 小时 15 分，拿这次的日志倒查 Go 侧的重连、服务登记、服务发现和停机顺序，查出 R21～R26 六条，都已改（未编译，待 Gemini 验证）。分析、设计、没采用的方案在 §4.2；规则已并进 §1.4、§1.5、§1.6、§1.11 和 §2。第一轮的现状描述里与此不符的，就地标了「2026-12-24」。

## 0. 结论

**连接都会自己恢复。** 所有服务、所有依赖断开后都能重新连上，不需要重启进程：

| 依赖 | 谁负责重连 | 状态 |
|---|---|---|
| Redis | C++：自写 `RedisManager`（单实例）与 `RedisClusterClient`（玩家域）；Go：go-redis / go-zero；Java：Lettuce | 都能重连。C++ 有一处例外：主机名在启动时解析失败，之后就一直连不对（§4 R9） |
| MySQL / TiDB | Go：database/sql 连接池 + `authoritysql` 守卫；Java：Hikari；C++ 不直连 | 能重连，但守卫让连接池没法悄悄换掉失效的空闲连接（§4 R2） |
| etcd | C++：自写 muduo_h2 传输；Go：clientv3 + 9 份注册实现；Java：jetcd 轮询 | 都能重连，失租后都会重新注册。Go 的 watch 有静默停住的窗口（R1），注册实现之间行为不一致（R3、R4） |
| Kafka | librdkafka / kafka-go / sarama | 都由库重连；Go 消费处理完才提交 |
| 服务间 gRPC | C++ muduo_grpc；Go zrpc；Java grpc-java | 都按需重连；每次调用带截止 |
| 节点链路（gate↔scene RPC0） | `RpcClient` / `RpcChannel` | 握手核对实例身份，心跳 5s、判死 15s（11-05 落码；11-08 Gemini 编译通过、17 个心跳单测全过；冒烟未跑，见 [muduo-rpc-channel.md](muduo-rpc-channel.md) §21.11） |

**没做好的是另外两件事**：一是断线那一刻在途的调用怎么收场（结局未知怎么判、由哪一层重试）；二是「持有类状态」（选主锁、注册身份、watch 视图）在失联期间还可不可信。§4 列出 19 个缺口：高 2 个、中 11 个、低 6 个。已核实的条目里，没有会写坏权威数据（资产、存档、ID）的，这些都有权威库一侧的围栏兜底；但 R7 的下游是否全部兜住待确认，R13 会丢审计流水。两个高危影响的都是成片的可用性：一个是看不到节点上下线，一个是数据库重启后业务成批失败、排空被卡住。

**服务逻辑该怎么处理**，一句话：连接坏了由连接层修，业务只回答「这一次调用没成功怎么办」；重连成功本身不是业务事件（负责人 2026-11-05 定）。展开见 §1。

## 1. 处理原则（所有服务、所有依赖通用）

### 1.1 分层：连接层修连接，业务层处理这一次调用

| 层 | 负责 | 不做 |
|---|---|---|
| 连接层：驱动与客户端库，以及本仓的 `RedisManager`、`RedisClusterClient`、`RpcClient` / `RpcChannel`、muduo_grpc 通道、各注册与发现组件、`kafkautil` | 建连；判死（心跳、keepalive、读写超时）；退避重连（指数、封顶、带抖动）；握手（AUTH、核对实例身份、会话初始化）；维护就绪状态；在新连接上重建连接级状态（订阅、watch 续看、脚本缓存、会话变量）；连接状态的指标与日志 | 补发业务消息、业务全量同步、遍历玩家、改业务待办 |
| 业务层 | 每次调用带截止时间；按调用结局分别处理（§1.2）；只对能重放的操作做有界重试（§1.3）；结局未知交给幂等键、账本、有主协议收口；资产与身份路径 fail-closed | 关心「什么时候重连好了」；在 OnConnected、握手成功、重连回调里做事 |

为什么这样分：

- 服务一多，「连上某类服务就做 X」会随链路数成倍增长，还会带出启动和恢复的先后依赖。负责人以前在这上面踩过坑。
- 两端进程都活着时，各自的内存状态仍然有效，断线只会丢掉在路上的消息。在路上的消息本来就该由业务协议兜底：进场待办、断线租约、owner_epoch、outbox、对账循环。
- 实例是否消失只看权威发现（etcd 租约摘除）。进程重启一定换 uuid，按新实例处理。

允许的「重连后动作」只有连接层自己的事：重新 AUTH、重放会话变量、重新订阅、watch 续看或全量重拉以重建视图、刷新集群拓扑、发出排队中的调用。

### 1.2 一次调用只有三种结局

1. **成功**。
2. **确定没执行**：可以在预算内重试。包括：
   - 连接未就绪、本地拒发（`kNotSent`）、建连失败；
   - 对端在执行前拒绝，例如 gRPC `REFUSED_STREAM`，或驱动返回 `ErrBadConn`（database/sql 的约定：只在服务端不可能执行过时才返回它）；
   - 显式事务里 COMMIT 发出之前的任何失败（库会在会话结束时回滚未提交的事务）。
3. **结局未知**：请求已写出后断线或超时、COMMIT 已发出后断线、Kafka 投递超时。非幂等操作不能原样重发，三选一：带幂等键重发；回读核对；把「结局未知」交给业务对账（客户端看到 tip 1003）。

**等连上再发，不等于重发**（2026-12-24，R26）：对方正在重启、此刻一条可用的连接都没有时，调用当场失败，属于第 2 类。调用方已经在替玩家等、又不想自己写重试的，用 gRPC 自带的 `grpc.WaitForReady(true)`：等到连上，或者等到这次调用的截止时间。它只在请求发出之前等，发出之后断线照样当场失败，所以不会执行两遍。不要当成全局缺省：它把「确定没执行」的 `Unavailable` 变成「等到超时」的 `DeadlineExceeded`，靠前者决定要不要补偿的调用方会判错。

断线瞬间在途的调用，一律按第 3 类处理。连接层只保证每个调用**恰好收到一次结局**，不替业务猜它执行没有。对应的实现：C++ `RpcChannel` 的 `kDisconnected` / `kChannelClosed`、hiredis 的空应答、muduo_grpc 的 `UNAVAILABLE`。

反过来，也不要把第 2 类误判成第 3 类。确定没执行的失败如果被标成未知，本来可以自动重试的操作就会被挂起，等人工处理（§4 R2、R6）。

**挂起、排空 HOLD、补偿只按结局判，不按「哪些拒绝算正常」列白名单**（2026-11-19 由 match 的误报得出）：只有结局未知的失败才可能已经写入，才需要 HOLD 或对账；其余失败结局已知，直接走「没成」的路径。白名单式的写法（列出「正常拒绝」、其余一律 HOLD）漏一个码就多一次要人工处理的永久 HOLD，而新加的业务拒绝几乎一定会漏。match 原来就是这样漏掉 `ErrMatchEntryOccupied` 的；现在改按 SQL 守卫的 `ErrOutcomeUnknown` 判（`logic.claimOutcomeUnknown`），trade 后台循环一直是这个口径。

**丢不起的通知做成「至少送达一次」**，不靠重连补发（2026-11-19，gate 断线通知）：
- 发送方持有这条通知，按退避重发，直到接收方确认；
- 接收方只在自己和下游都处理完之后才确认，自己不再重试，重试只留发送方一层（§1.3）；
- 各接收方对重放幂等；
- 通知带上「它属于哪一代」（会话代次），接收方按代次认，迟到任意久的旧通知碰不到同号的新对象。

发送方进程死掉时，由对它的「实例消失」清扫兜住。参考实现：gate `login_session_renewal` 持有 Disconnect，login 只在 player_locator 挂上断线租约后才回成功（[gate 在线身份](gate-online-identity.md) §10.4）。

### 1.3 重试：只有一层负责，按截止时间算

- **只有一层重试**。驱动自带的重试和业务重试叠起来会成倍放大，还会重发结局未知的命令。各驱动的缺省值：
  - go-redis、go-zero：`MaxRetries` 缺省 3；
  - sarama：`Retry.Max` 缺省 3；
  - kafka-go：缺省 10 次。

  go-redis v9 在读超时或 EOF 后，会把**已经写出的命令**原样重发（见模块缓存 `go-redis/v9@v9.17.3/redis.go` 的 `_process` 和 `error.go` 的 `shouldRetry`）。所以非幂等命令所在的句柄有两种做法：设 `MaxRetries: -1`（`shared/playerredis` 已这样做）；或者让脚本自己识别重放（`scene_manager/internal/logic/owner_epoch.go` 的「重放识别」）。
- **预算按截止时间算**，不按「次数 × sleep」。退避要指数增长、封顶、带抖动，避免依赖恢复的那一刻所有实例同时打过去。
- **只重试可重试的错误**：一是确定没执行的失败；二是服务端明确表示可以整笔重试的码，例如 MySQL 1213（死锁）、1205（锁等待超时），TiDB 9007（写冲突）。
- **整笔重跑的判定全仓只有一份**：`authoritysql.IsRetryableTxError`（`go/shared/authoritysql/tx_outcome.go`）。它认四类：守卫判定的提交前中止、1213、1205、9007。错误树里只要有结局未知就回假，COMMIT 自身的错误一律不重跑。
  - 重试循环只用 `assetop.WithTxRetry` / `WithTxRetryConfig`：READ COMMITTED、次数有界、10ms 起指数退避带 ±20% 抖动、退避可被 ctx 打断、最后一次失败后不再睡。自己开事务、自己提交的调用方用同一副骨架的 `assetop.RetryTx`（2026-12-22 加，match 的 `Store.Fenced` 用它）。
  - 服务只在判定外面并上自己独有的可重跑错误（rank 的 `errScoreInsertRace`、guild 后台的 `errRetryTx`），不再自己列错误号。
  - 原因：判定原来在 trade、player_inbox、data_service 召回、guild 后台各抄一份，mail、rank 各有自写的循环。口径一漂移，就会漏判 9007（迁 TiDB 后最常见的一类），或者不认守卫的提交前中止（R6 残余，2026-11-19 收成一处）。
- **不阻塞事件循环**：
  - C++ loop 线程上不等重连：未就绪就当场失败，或用定时器排下一次；
  - Go 用 ctx 截止；
  - Java 每一层都要有超时：建连、取连接、socket 读、命令。
- **节拍发出的异步请求要有自己的在途上限和代次**：超时按失败计、允许另起一次，迟到的应答按代次丢弃。否则一次没回的请求可能让节拍一直停在「在途」上、不再刷新。例：C++ 集群客户端的 `CLUSTER SLOTS` 刷新（`RedisClusterOptions::topologyRefreshTimeout`，缺省 5s，R19）。

### 1.4 持有类状态：租约、锁、选主、注册身份

分两种情况：

- **正确性靠持有的**（选主锁、写者身份、发号预留）：
  - 续不上约时，按**本地单调时钟**在租约到期之前（TTL 减安全余量）停止以持有者身份行事。不能等重连成功才发现「租约早过期了，身份已被别人拿走」。
  - 重新获得持有就是新的一代：新租约、新 epoch。
  - 权威存储一侧必须有围栏，例如 `owner_epoch`、`role_fence` 写者闸门、发号器的三份 CAS 记录。这样即使短暂双持有，也写不坏数据。
- **只用于路由与可见性的**（节点注册）：续不上约时可以继续服务，前提是下面三条都成立：
  - 数据写入有权威围栏（存档会被判 `STALE_OWNER`）；
  - ID 唯一性不靠租约（永久 ID 走号段与发号器）；
  - 重新注册用 CAS 判定身份归属，发现被别人占了就排空退出。

  为什么不自停：etcd 整体不可用时，所有节点一起自停就是全服停机，而那时根本没有人能接管。代价是被接管时丢一小段进度，用「身份不确认就加密存盘」来缩短（C++ 已做，见 §3.1 etcd）。

注册身份的实现全仓只有 `go/shared/noderegistry` 一份（R3、R4，2026-11-19 收口）。各服务只写薄适配，只选一件事：原号被别人占了以后，是换新号继续服务（`ReallocateNewID`，缺省），还是退出、交给编排重启（`ExitProcess`，login 用它）。停机撤注册也要按身份条件删：键的值仍是本实例的 uuid 才删。否则失租后原号已被别的实例接管时，停机会删掉接管者的发现键；接管者不 watch 自己的键，会一直不可见。

**服务地址跟着注册身份走**（2026-12-24，R22）：Go 服务之间按服务名找地址，读的是「服务名/实例 → ip:port」这批键（服务名就是 yaml 的 `Etcd.Key`，如 `dataservice.rpc`）。它们也由 `noderegistry` 写（`Spec.ServiceKey`），和 NodeInfo 在同一笔事务里、挂同一个 60 秒租约，不再用 go-zero 自带的登记。一个进程只有一份身份、一个租约、一个续约循环，「在 A 处看得到、在 B 处看不到」的中间状态没有了。

Redis 里的锁和占位只能当协调提示：异步复制的主从切换会丢掉已确认的写。凭 Redis 锁做的变更，要么本身幂等，要么带 fencing token 到权威库做条件写。被保护的数据就在这把锁所在的 Redis 槽里时，还有一种更直接的围栏：写脚本在同一段里核对锁键的值仍是本任期写进去的那个（`leader.Elector.Token`），不等就一个键都不写。由存锁的那台 Redis 在写的那一刻判属主，不靠任何一方的时钟，也没有会倒退的计数；主从切换留下的是同一条复制流的前缀，新属主的写留下来了，它的加锁也一定留下来了。scene_manager 负载分刷新里会加成员的写走这一条（2026-11-12，`load_refresh.go` 的 `luaFencedLeaderZadd`）。

### 1.5 订阅与 watch 是提示，不是真相

- Redis Pub/Sub、etcd watch 事件、Kafka 提醒类消息，断线期间都会丢。依赖它们的业务必须同时具备可回源的权威数据和周期对账，例如资产待办的后台重投、收件箱的在线周期拉取。
- **watch 要防静默停住**，下面三件一起做（login 的 gate 目录 `pkg/node/watcher.go` 是现成写法）：
  - 用 `clientv3.WithRequireLeader`：所连成员失去 leader 时流会报错，而不是一直不给事件；
  - etcd 客户端的配置经 `etcdwatch.WithFailover`：开 gRPC keepalive（`DialKeepAliveTime`），用来发现半开连接；再每 30 秒同步一次成员列表，重建时才会落到别的成员上（2026-12-22 补，理由见 §1.6）；
  - 周期全量对账，或者「静默太久就重新同步」。
- 断流后从 revision 续看、遇到 compaction 就全量重拉，这是发现层维持自身视图的职责，不算业务的重连钩子。
- **读不到名单、或者读到一份空名单时，已有的连接照用**（2026-12-24，R21）：发现只回答「有哪些实例」，回答不了「现在连着的那个还活不活」，后者由连接自己判（keepalive、断线）。原来用的 go-zero 发现在名单变空时断开全部连接，etcd 一出事，还活着的服务之间也互相调不通。
- **实例从名单里消失，不等于它手上的请求作废**（2026-12-24，R24）：对端停机是先注销、再把手上的请求做完，所以发现方只停止选它，不断开正在用的连接：
  - Go 的服务间客户端：grpc-go 本来就这样，从名单里拿掉的连接等在途调用做完才关；
  - 路由服、match 自己缓存的连接：摘下之后隔一段宽限再关（路由服是转发期限的两倍，match 是 30 秒）；
  - C++ 节点：通道挪到一个不带 NodeInfo 的实体上，在途调用都有了结果再关（`NodeConnector::ReleaseGrpcChannel`）。
- 视图重建只更新视图。由视图变化引出的业务动作（摘除、收尾、rebalance）由各自的定时节拍驱动并保持幂等，不挂在「watch 刚重建」上。
- 消费方要不怕重复和乱序：处理幂等、按实体 key 有序、比较版本号或 epoch。

### 1.6 启动时依赖不可用

- **身份与发号类硬依赖**（etcd 注册、node_id 分配、发号器）：拿不到就不对外服务。要么进程不就绪，要么退出，交给编排带退避重启。不带着未确认的身份启动。
- **数据与消息类依赖**（TiDB、Redis、Kafka、对端 gRPC）：每个服务只选一种写法，并在配置注释里写明。要么有界等待后退出；要么照常启动，让依赖它的请求按截止失败。下面两种中间状态都不允许：
  - Ping 失败只打一行日志就照常接单，到第一笔业务才出错；
  - 对端服务没起就退出：服务之间互相等，就成了冷启动时的连锁 CrashLoop（§4 R5）。
- **地址要能重新解析**：重连时重新解析主机名或重新查发现，不要只在启动时解析一次（§4 R9）。
- **先监听、后注册**：发现键一出现，别的服务就会按它连过来。Go 的 gRPC 服务先起 `Serve`，用 `noderegistry.WaitForListening` 确认端口能连上再注册；等不到就启动失败，不带着连不上的地址注册（scene_manager、client_rpc_router，R19）。**2026-12-24 补齐**：guild、login、player_locator 当时漏了，go-zero 自带的那份登记也一直是先登记后监听。现在 16 个常驻 Go 服务的两类键都在端口接受连接之后才写（R22）。
- **先注销、后停止接客**（2026-12-24，R23）：和上一条是同一条规矩的另一头——登记着的时候，端口必须接得了客。停机的顺序固定是：注销 → 留 1 秒让调用方看到 → 关准入、停 gRPC（在途的做完）→ 关后台任务和连接池。
  - 由 go-zero 停 gRPC 的服务，在 `proc.AddWrapUpListener` 里注销：它收到信号先跑这一步，固定再过 1 秒才停 gRPC；
  - 自己掌握停机顺序的服务调 `CloseAndSettle`，它返回之后才能关准入；
  - 关准入和停 gRPC 是一回事：还登记着就拒绝请求，调用方会一直挑中这个实例，每次都当场失败。
- **写进登记的地址必须是别人连得到的**（2026-12-24，R25）：容器里监听的是 `0.0.0.0`，登记的要换成 Pod 的 IP。换算规则只有 `noderegistry.AdvertisedHost` 一份：`POD_IP` → 监听地址里写死的 host → 本机第一个内网 IP。登记时遇到 `0.0.0.0` 直接拒绝，进程起不来，不会带着一个谁也连不上的地址对外服务。
- **配置契约在加载时校验，多填、漏填都拒启**：C++ 的 `Etcd.Hosts` 必须恰好一个地址，填负载均衡入口（K8s 上是 etcd 的 Service）。原来多填的静默不用，不填会解引用空列表（R19）。
  - 配置里只填这一个入口，成员健康由 Service 判断和摘除。**2026-12-22 订正**：原来写「客户端不自己轮换，否则与 Service 重复」，漏了一件事——Service 只管新连接，已经建立的连接它不会断。所连成员的磁盘卡住，或者它和另外两个断开、失去 leader，TCP 与 keepalive 都还通，客户端会一直留在坏成员上。补法分两种：
    - **C++ 节点**：10 秒没有一次成功的续约应答，或者普通请求连续失败 10 秒，就另拨一条连接。这时坏成员多半已被 Service 摘掉，新连接落到好的成员上（[grpc-muduo-transport.md](grpc-muduo-transport.md) §13.10）。
    - **Go 服务**：每 30 秒向集群取一次成员列表，之后请求在全部成员之间轮流；watch 和续约流断开后在下一台重开（`etcdwatch.WithFailover`，间隔与 login 相同）。
    - Go 这边换来的代价：原来一个进程要么全好、要么全坏（连着的那台坏了，每个请求都失败，直到它恢复）；现在坏成员还连得上、但没有 leader 的那段时间，每个进程约三分之一的请求会碰到它，等到调用方自己的期限才失败；调用方原有的重试多半落到别的成员上。没有给普通请求带 `hasleader` 让它立刻报错：正常换 leader 的一两秒里，写请求本来会等到新 leader 产生再成功，带了就变成立刻失败，而换 leader 比成员被隔开常见得多。
    - Go 这边的空档：进程启动后的头 30 秒还没取到成员列表，只有 Service 给的那一条连接。
    - 例外：发号器的**全局登记处**客户端只开 keepalive，不同步成员。登记处的证书只签了 Service 名和内网地址，别的集群也解析不了 Pod 域名（[发号器手册](../ops/id-issuer-runbook.md) §6），同步来的地址连不上。它连着的成员失去 leader 时，登记新号段会失败到成员恢复，或者连接断开为止；各副本手里至少还有半个号段（2^31 个号），期间每 10 秒打一行错误日志。
    - 例外：**在集群外面跑的命令行工具**也只开 keepalive（`etcdwatch.WithKeepAlive`）：搬库 `tools/dbmove`、合服 `tools/merge_zone`，运维在自己的机器上经隧道或 `kubectl port-forward` 连 etcd。成员通告的是集群内部域名，同步之后客户端整个换成这些地址，运维的机器上解析不了，30 秒后就连不上：合服提交了映射却发布不出去；搬库翻转那一步收不到回音，源库一直冻结。`TestEtcdClientsUseWithFailover` 两个方向都查：常驻服务漏了同步会红，`tools/` 下的工具用了同步也会红。（这条是当天复读时发现的：第一版把两个工具也一起换成了 `WithFailover`。）
    - 没有采用「C++ 也同步成员列表」：要自己选成员、判健康、跟成员变更，还要拿到每个成员的证书与地址；重新拨一次 Service 就能换到好的。没有采用「Go 也改成失败 10 秒就重拨」：clientv3 自带轮询与成员同步，用它的，不另写一层。
  - 读配置的函数开头先 `Clear()` 目标对象，同一进程重复加载（单测里常见）时 repeated 字段才不会累加。这条校验落地后，正是靠累加出来的「2 个地址」发现了 `readBaseDeployConfig`、`readGameConfig` 的这个问题。
- **启动期核对给总预算，不给「次数 × 超时」**：C++ Kafka 消费者在 loop 线程上核对分区数，阻塞期间 etcd 续约、Redis 存活探测、节点链路心跳都停着。现在每个消费者 3s 预算、单次查询 1s，前一个消费者没查到时后面的只查一次。原来每个最多 30s，gate 四个消费者就是两分钟，远超节点链路 15s 的判死时长（R19）。

### 1.7 探针

- **liveness 不含任何外部依赖**：依赖坏了，重启自己修不好，只会制造重启风暴。
- **readiness 只反映本实例能不能接新流量**：所有副本共用的依赖挂了，把副本全摘掉不会让任何请求成功。上游反而拿不到明确的错误，依赖恢复后还要等探针。所以共用依赖不进 readiness。Java 网关已按此配置（见 `java/gateway_node/src/main/resources/application.yaml` 的 management 段注释）。

### 1.8 可观测性

- 每种依赖至少有三项：连接状态、重连次数、按原因分的失败次数。
- 日志按状态变化打（断开、重连成功、握手失败附连续失败次数），不按每次失败的调用打；高频失败要采样。
- 指标 label 不含 `player_id` 等高基数值（AGENTS §9）。
- **C++ 依赖链路指标**（R17，2026-11-19）：`core/metrics/dependency_link_metrics.h`，仅头文件，进程级计数用 relaxed 原子、不加锁。每类依赖（redis_player / redis_control / redis_other / etcd / grpc / node_link）三项：此刻可用的连接数、意外断开次数、按原因（connect / auth / handshake）分的建连失败次数。label 只有依赖类别与原因。
  - **上下线成对、各计一次**：可用数只在「握手完成、交给业务」那一处加一，第一次断线或存活探测摘下时减一。每条连接有一个「已计入」标记防重复减（RedisManager 的 `connectionCounted`，RpcClient 的唯一写入点 `SetReady`）。本端主动拆（停机、换连接、销毁）和对端优雅退役（gRPC GOAWAY）算预期断开，不计入意外断开。
  - **传输层不认指标**：muduo_grpc 只经 `ChannelOptions::linkObserver` 报链路事件（READY、断开、GOAWAY 退役、建连失败、本端关闭），由 core 的 `network/grpc_link_metrics.h` 接到计数上。传输库保持通用，换指标实现不用碰网络代码。
  - **告警看计数增长，不看可用数**：可用数为 0 在冷启动、对端缩容和排空时都正常。两条告警在 `deploy/k8s/cpp-node-dependency-alerts.yaml`：
    - 建连失败连续 5 分钟、每个窗口都在涨；
    - 意外断开 15 分钟内 ≥ 3 次，节点链路除外（缩容、排空时它本来就会断）。

    Go 注册层的 `noderegistry_registered` 不同：它是本进程自己的注册状态，可以直接看，< 1 持续 3 分钟就告警（`deploy/k8s/noderegistry-alerts.yaml`）。
- **节点间 RPC 与 Kafka 生产**（2026-11-27）：原来只有 30s 汇总日志的 `RpcChannelStats`、`kafka_producer_stats` 也经节点出口导出（`cpp_node_rpc_*`、`cpp_node_kafka_producer_*`）。两个出口读同一份计数，汇总行仍是压测复盘的契约，不删。告警组 `cpp-node.calls` 三条：
  - 节点间 RPC 10 分钟里超过 5% 没正常完成。分子不算 remote_rejected（含热关停的拒绝，是人为关掉的）和 channel_closed（本端关机拆通道）；每秒不到 1 次调用的节点不算，免得一两次失败就是 100%。5% 是起步值，有压测数据再调；
  - 往 Kafka 发消息连续 5 分钟都有失败（投递回执失败或 produce 拒收）；
  - 幂等生产者 fatal 重建（正常恒为 0）。
- **业务计数同样导出**（2026-11-27）：注释里还写着「C++ 节点没有 Prometheus 出口」「不接 Prometheus」、只进日志的业务计数，全部接进同一个出口，日志行保留：
  - scene：战斗冻结 reaper（`scene_battle_freeze_events_total{event}`）、退出收尾三行与断线保留、托管落点看护（`scene_exit_persist_events_total` 等五族）、两道归属栅栏与存盘发号异常（`scene_enter_fence_events_total` / `scene_release_fence_events_total` / `scene_save_seq_events_total`）、持久 schema 拒写（`scene_persist_schema_regression_rejected_total`）、离线托管与月卡投影（`scene_afk_hosting_events_total{event}`、`scene_afk_pass_projection_failures_total`）；
  - battle：房间数与 SQL 终局滞留房间（`battle_rooms`、`battle_sql_outcome_stuck_rooms`，抓取时按房间表现数）、战斗帧无直连丢弃、配表指纹不一致、观众席回收、观战帧没交给 Kafka（`BattleRoomManager::CollectMetrics`）；
  - gate：路由 lane、场景 lane、进场转发补发（`gate_router_lane_*`、`gate_scene_lane_*`、`gate_scene_entry_*`）。
  - 同日第三批：scene 的收件箱（`scene_player_inbox_*`，状态四个 gauge、事件三族计数，文件头 9 条 LogQL 全部改成 `scene.player-inbox` 组的 PromQL）、组队跟随（`scene_team_follow_events_total{event,reason}`、`scene_team_follow_attached_total{placement}`）、两个 Redis 集群句柄的路由层计数（`scene_redis_cluster_events_total{client,event}`）；scene 与 battle 的 gRPC 服务端统计（`cpp_node_grpc_server_*`，由 core 的 `network/grpc_server_metrics.h` 读 `Server::Stats()` 快照写，muduo_grpc 仍不认指标）。gRPC 这一族挂在 Node 自己的出口回调里，不登记进进程级注册表：注册表里的回调活得比 Node 长，捕获 Node 就会在 Node 析构后悬空；排空销毁服务端之前留下最终快照，停机余下的抓取计数不回落。
  - 写法：汇总行有固定 key 的，把 key 序列抽成一个 `Visit…(snapshot, emit)`，日志行与 `event` 标签都从它取，两个出口不各写一份名单；只在逐条日志里带累计值的（thread_local 计数），key 取日志里 `*_total` 去掉后缀。scene / gate 的 thread_local 计数可以直接读，因为采集回调跑在节点主 loop 上，与写计数的是同一个线程。
  - 第二轮（同日）补上告警只写成 LogQL 的那批信号：scene 的近期战斗结果（`scene_battle_result_events_total{event}`）、物品号段不够（`scene_battle_settlement_item_guid_shortage_total{top_up}`）、终局查询未知（`scene_battle_terminal_query_unknown_total`）、战斗掉落邮件寄不出去（`scene_mail_outbox_stuck_total{reason}`）、资产通道版本错位与归属未铸造被挡（`scene_asset_op_version_skew_total{where}`、`scene_asset_op_owner_epoch_unknown_total`）、退出存盘超过重连租约（`[ExitPersist]` 行尾新 key `exit_save_outran_lease`）；battle 的终局提交密钥是否就绪（gauge `battle_sql_outcome_signing_key_ready`）与个人结算原件出错（`battle_settlement_source_failures_total{kind}`）。
  - **已有 LogQL 改不改 PromQL，逐条判断**：信号导出成指标、口径与原查询相同（或更全）的就改（Loki ruler 一直没接线，LogQL 固定查询不会自己响），并从原文件头删掉那条查询，免得 ruler 接线后同一件事报两遍。判断时三条原则：
    - **状态用 gauge，不用日志次数**：「一直缺密钥」这类状态原来只在第一次打一行日志，10 分钟窗口一过 LogQL 就灭了；抓取时现判的 gauge 才反映「一直缺」。
    - **计数比日志更全时按计数**：日志限频（第 1 次与每 8 次）会让按行数的查询时亮时灭，计数在每一次失败的尝试都加（例：`scene_mail_outbox_stuck_total`）。
    - **改不成的保留并写明原因**：只在进程退出前那一刻才打的信号（`battle_sql_outcome_unflushed_at_shutdown`）抓取等不到计数，留在 LogQL；另一侧已有告警覆盖同一事件的不再加一条（持久 schema 倒退拒写由 go/db 的 `DbPlayerStoreSchemaMismatch` 报，scene 计数只用于定位）。
  - 本轮改了 13 条：`asset-channel-alerts.yaml` 头注释 11 条里的 10 条（9 条进新文件 `deploy/k8s/battle-settlement-alerts.yaml`，资产通道版本错位进 `persist-version-skew-alerts.yaml`），`cross-zone-failure-test-runbook.md` §9 的 3 条（被挡告警进 `owner-epoch-alerts.yaml` 的 `owner-epoch.scene`，存档 epoch 为 0 那条读的计数已随 Redis 存档路径删除，租约那条只作看板）；契约测试 `battle_settlement_alerts_contract.tests.ps1`、`persist_version_skew_alerts_contract.tests.ps1`，`k8s_deploy_contract` 的 LogQL 条数下限同步下调。新导出的其余计数本轮不加告警：没有既定阈值，加了只会乱响，先看趋势。
- **定案不导出的，写明原因**：
  - Kafka 的连接状态：librdkafka 自管到各 broker 的连接，要拿状态只能挂 event_cb 或解析统计 JSON，而挂 event_cb 会一并把日志回调接到它的内部线程上（`kafka_producer.h`）。要紧的是消息发没发出去、收没收到：前者有上面的生产者计数；后者节点命令有 `node_command_consume` 计数（`node_command_consume_stats.h`），Go 的消费组 owner 有 `kafka-bound-consumer-alerts.yaml`。
  - 节点链路的 TCP 建连失败：muduo 的 Connector 自己重试、不回调；Linux 用的 `third_party/muduo-linux` 是子模块，加回调要改上游。链路连不上时，`cpp_node_dependency_connections{dependency="node_link"}` 起不来，调它的 RPC 按 not_sent 计进上面的失败比例，症状看得到。

### 1.9 断线不等于数据回退

重连到一个刚完成故障转移的 Redis 副本，或者一个从备份恢复的库，看到的可能是旧数据。连接层分辨不出这一点，正确性靠权威存储的围栏与回档规则（[存盘围栏](db-write-fencing-mysql.md)、[整 zone 回档清理](zone_data_rollback_discard_tool.md)），不靠重连逻辑。

### 1.10 评审清单

新写或评审任何连接外部依赖的代码，逐条问：

1. 断线时，在途调用会不会**恰好一次**收到结局？结局分清了「确定没执行」和「未知」吗？
2. 谁负责重试？是不是只有一层？非幂等操作的句柄关掉驱动的自动重发了吗？
3. 每次调用都有截止时间吗？截止从哪里来？
4. 租约、锁、身份续不上时，什么时候停止以持有者身份行事？权威库一侧有围栏吗？
5. 订阅或 watch 断流期间丢的事件，靠什么补？会不会静默停住？
6. 有没有 OnConnected、握手成功、重连后补发 / 全量同步一类的业务钩子？有就删掉，改成各自的定时节拍或有主协议。
7. 依赖在启动时不可用，进程是退出、不就绪，还是带病接单？和 §1.6 的规则一致吗？
8. 重连时会重新解析地址吗？退避带抖动吗？连接状态有指标吗？

### 1.11 以后扩展照着做（2026-11-27）

每一项都已经有一份共享实现：往里加，不另抄一份。这几样都不需要跨实例协调，加减副本不用改代码：
- 计数是每个进程一份，Prometheus 按实例抓取后再按需聚合；
- 注册身份按实例一份，租约到期自动摘除；
- 重试判定是无状态的纯函数。

- **新加一类依赖，要接连接指标**：
  - 在 `dependency_link_metrics.h` 的 `Dependency` 枚举和 `kDependencyNames` 里各加一项，`static_assert` 管两者等长。
  - 连接层在「握手完成、交给业务」处调 `OnUp`，第一次断线处调 `OnDown(expected)`，建连失败调 `OnConnectFailed(reason)`。每条连接一个「已计入」标记，防重复减。
  - 新原因加进 `kFailureReasonNames`。label 只许依赖类别和原因。
  - 改完同步 `cpp_node_dependency_alerts_contract.tests.ps1` 里钉的取值表。
- **新加只打日志的进程级计数**：别再写「C++ 节点没有 Prometheus 出口」，节点有出口（`MMORPG_METRICS_PORT`）。
  - 写一个 `Write…(prometheus_text::Writer&)`，用 `GlobalMetricsRegistry().Register(名字, 回调)` 登记一次：进程级的放在 `Node::StartMetricsExporter`，模块级的放在模块自己的初始化里。
  - 计数在 infra 层的，由 core 读出来写，因为 core 依赖 infra，反过来不行（例：`WriteKafkaProducerMetrics`）。
  - 结局类计数按结局给一个 label，取值跟着已有的名字表走（例：`outcome` 取 `kRpcStatusCodeNames`），新增取值时 `static_assert` 会提醒。
  - 日志汇总行是压测复盘的契约，保留不删。
- **新服务要注册到 etcd**：
  - 写 `go/shared/noderegistry` 的薄适配：`Spec` 填前缀、节点类型、zone、租约、`BuildValue`。策略只选一件：`OnReclaimFailed` 取 `ReallocateNewID` 还是 `ExitProcess`。
  - 随租约走的标记键用 `Spec.LeaseBoundMarkers`。
  - 注册用的 etcd 客户端经 `etcdwatch.WithFailover`（别的 etcd 客户端也一样；`TestEtcdClientsUseWithFailover` 扫全仓，漏了就红）。gRPC 服务先 `Serve`，`WaitForListening` 之后再注册。
  - 有别的 Go 服务按服务名找它的（yaml 里有 `Etcd.Key`），建 zrpc server 之前把服务名取出来交给 `Spec.ServiceKey`，再清空 `Etcd.Key`（2026-12-24）。忘了清空，go-zero 会再登记一份 10 秒租约的，`usage_guard_test.go` 会红。
  - 地址用 `noderegistry.AdvertisedHost` 算；K8s 清单注入 `POD_IP`，漏了部署契约测试会红（「每个常驻 Go 服务的清单都注入 POD_IP」）。
  - 停机先注销：`proc.AddWrapUpListener(reg.Close)`，或者自己管停机顺序的调 `CloseAndSettle`。
- **新写一个 gRPC 客户端**（2026-12-24）：
  - 用 `shared/grpcclient`：按配置连服务用 `MustNewClient` / `NewClient`（用法与 zrpc 的同名函数一样），连一个已知节点用 `NewConn`。直接用 zrpc 或 grpc 建连，`usage_guard_test.go` 会红；`cmd/` 下的一次性工具除外。
  - 自己缓存连接的，实例摘除时停止取用，过了在途调用的期限再关，不要当场关。
- **新写会整笔重跑的事务**：
  - 判定用 `authoritysql.IsRetryableTxError`，循环用 `assetop.WithTxRetry`（自己提交的用 `assetop.RetryTx`）。业务独有的可重跑错误在判定外面并上（例：rank 的 `retryableTxError`）。
  - `fn` 每轮拿到全新事务，必须可整笔重跑，内存里的副作用自己复位。
  - 要往外给的结果（回执、推送、内存状态）等 COMMIT 成功了才给。在事务里就备好、出错时也照样带回去，玩家看到的就是一次没有发生的成功（match 的组队操作 2026-12-22 修过一处，见[组队设计](team-system.md)）。
  - COMMIT 自身的错误不重跑。
- **新加启动期核对**：给整段总预算和单次超时。在 loop 线程上阻塞的总时长要远小于节点链路 15s 的判死时长；核对不过就拒启，不带病接单。
- **新加配置列表项**：读配置的函数开头先 `Clear()`。条数有约束的（如 `Etcd.Hosts` 恰好一个）在加载时校验，多填、漏填都拒启。
- **新加告警**：
  - 看计数的增长或失败比例，不看「可用数为 0」；比例类排除调用量太小的实例。
  - 告警名在 `deploy/k8s` 下唯一。
  - 规则引用的指标名和取值由契约测试对照源码钉住，改名两边一起改。

## 2. 各依赖的统一做法

| 依赖 | 连接层负责 | 业务层负责 |
|---|---|---|
| Redis | 重连；AUTH；EVALSHA 遇 NOSCRIPT 时回退 EVAL；Pub/Sub 重新订阅；集群的 MOVED/ASK 处理与拓扑刷新 | 非幂等命令要么关掉驱动重试，要么让脚本识别重放；锁和占位只当提示，正确性落在权威库；不可用时，资产、登录、身份路径 fail-closed，限流、配额这类保护手段可以 fail-open，但要计数 |
| MySQL / TiDB | 连接池换掉坏连接；配建连、读、写三个超时；`ConnMaxLifetime` / `ConnMaxIdleTime` 短于链路上断开空闲连接的时间；新物理连接上重放会话初始化 | 只对可重试的错误整笔重试事务，且事务要幂等；COMMIT 结局未知时按幂等键或回读核对；提交点锁本库的 `role_fence` |
| etcd | 续约；续不上约按 §1.4 处理，作为新的一代重新注册；watch 带 RequireLeader、keepalive 和周期对账；compaction 后全量重拉 | 只凭 etcd 摘除判定实例消失；不把「还连着 etcd」当成仍持有 |
| Kafka | 消费组重新入组、rebalance、断线续读；生产者库内重试 | 处理幂等，处理完再提交 offset；坏消息记录后跳过，不卡住分区；关键消息不 fire-and-forget，失败要么返回给调用方，要么落 outbox |
| 服务间 gRPC | 通道重连；按发现结果换实例；keepalive 参数与对端的强制策略一致。Go 调 Go 走 K8s Service 地址（不走 etcd 发现）的，一律带 `shared/grpckeepalive`：Time 5 分钟（不小于 grpc-go 服务端缺省的 MinTime，否则被 too_many_pings 踢断，R16 的教训），Timeout 10 秒（2026-12-24 前是 20 秒）。起作用的是 Timeout 换来的 TCP_USER_TIMEOUT：对端整机消失时，一次调用后 10 秒断开重连，不必等内核重传约 15 分钟。**2026-12-24 起走不走 etcd 发现都一样**：全部客户端经 `shared/grpcclient`，带同一组 keepalive；断开之后的重连间隔封顶 5 秒（C++ 同值），不用 gRPC 缺省的 120 秒（R21） | 每次调用带截止；只对幂等方法重试，非幂等方法带幂等键 |
| 节点链路 RPC0 | 建连、握手双向核对实例、置就绪、心跳判死 | 用链路前先查就绪；在途调用的结局按 §1.2 处理；丢掉的消息由进场待办、断线租约等业务协议兜底（[muduo-rpc-channel.md](muduo-rpc-channel.md) §8.3、§21） |

## 3. 现状（2026-11-06 工作区）

### 3.1 C++ 节点（scene / gate / battle）

**Redis**

C++ 有三个 Redis 句柄：
- `tlsRedis`：核心实例。gate、scene、battle 都会连，但业务上只有 scene 在用。
- `tlsSceneControlRedis`：只有 scene 连。
- `tlsPlayerRedis`：玩家域的集群客户端。

- **单实例**（`engine/thread_context/redis_manager.cpp` 的 `StartHandshake`、`ScheduleReconnect` 和存活探测）：
  - 先装好回调再建连；
  - 断线后每个重连周期重建一次，在 pending 阶段执行并按代次复核。周期 = 3s 加一个 [0, 1s) 的抖动（`RedisConnectOptions::reconnectJitterSec`），每次 `Connect` 抽一次，同一周期也是 AUTH 握手的截止；
  - 配了口令时，AUTH 回 `+OK` 才把连接交给业务；
  - 每 5s 发一次 PING，15s 没有应答就摘掉这条连接。
- **集群**（`engine/infra/storage/redis_cluster/redis_cluster_client.cpp`）：
  - 每个主节点一条连接，各由一个单实例管理器负责，重连周期同上（每条连接各抽一次抖动）；
  - MOVED/ASK 立即重发，最多 5 次；
  - 确定未执行的错误按 50ms→1s 退避，单条命令预算 10s；
  - 拓扑在遇到重定向、空应答或节点就绪时刷新，另有 30s 一次的周期刷新；
  - 全部节点断开 5s 后，回到种子节点重新开始。
- **断线时的命令**：
  - 新命令当场返回 `REDIS_ERR`，不调回调；
  - 在途命令以空应答结束，表示结局未知，不重放。这些命令可能晚于新连接上的命令执行，靠 Lua 里的围栏兜底；
  - 生产代码一律用 EVAL 带脚本原文，所以不会出现 NOSCRIPT；
  - C++ 没有 SUBSCRIBE，只 PUBLISH `assetop:wake`。
- **Redis 不可用时各业务的选择**：

  | 业务 | 选择 |
  |---|---|
  | 进场归属登记 | 有界重试，之后拒绝进场 |
  | handoff 标记撤回 | 确认撤回之前，拒绝该玩家换图 |
  | 同步摘要 | 返回 `UNAVAILABLE`，让客户端全量拉 |
  | 资产唤醒 | 直接丢弃，回落到资产通道自己的重投 |
  | 分线目录、神秘商人 | 降级 |
  | 玩家存盘 | 走 gRPC，不依赖 Redis |
- 缺口：R17（连接状态只有日志）、R18（重连没有抖动）未补；R9（主机名只解析一次）、R14（重连回调里做业务）已修，状态见 §4.1。

**etcd**（muduo_h2 传输，官方 gRPC 实现已删除）

- **watch**（`engine/core/node/system/etcd/etcd_service.cpp`、`muduo_etcd_transport.cpp`；验收条件见 [grpc-muduo-transport.md](grpc-muduo-transport.md) §10.2，没有运行证据）：
  - 断开后按 0.2s→5s 无限重建；
  - 重建后逐个前缀重新 Range 对账，再从快照 revision+1 建 watch；
  - 遇到 compaction 立即重拉；
  - 有 HTTP/2 PING（30s / 10s）和每 60s 一次的兜底全量 Range，所以 watch 静默停住最多持续约 60s。
- **续约**（`etcd_service.cpp` 的 `OnKeepAliveResponse`，`node.cpp` 的冲突关停）：
  - 已不再 `LOG_FATAL`；
  - 应答 TTL≤0，或本地超过 TTL 收不到应答，就拿新租约重新注册，node_id 不变；
  - 重新注册时发现分配键已属于别的 uuid，排空至多 15s 后正常关停。
- **失联超过 TTL**：继续服务，按 §1.4 的第二种情况处理（`services/scene/player/system/player_lifecycle.cpp` 的 `RunIdentityAtRiskSaves`，取舍见 [数据一致性等级核对](data-consistency-guarantee-map-20261020.md) §6）：
  - 超过半个租约没收到应答，就视为身份不确认；
  - 这时停写 A1′ 凭证，并每 5s 给所有可改的玩家补存一次，被接管时最多丢这一段进度。
- **启动**：etcd 不通就一直等。node_id 取最小的空闲号并走 CAS，没有可用的号时 FATAL。
- 缺口：R19（只用 Hosts 第一项）。

**Kafka**（librdkafka）

- **消费**：
  - 全部 assign 固定分区，不加入消费组，所以没有 rebalance；
  - 不提交 offset，每次启动从分区末尾读。理由：节点命令按实例投递（`target_instance_id`），进程重启后就是新实例，旧命令本来就不该再执行；
  - 断线由库重连，按内存里的位点续读。
- **生产**：
  - 幂等生产者，库内重试到 `message.timeout.ms`（缺省 300s）；
  - 队列满时 poll 一次，再试一次；
  - 遇到 fatal 错误重建实例；
  - 最终失败只打 ERROR，没有死信，也没有 outbox；
  - battle→scene 的开局确认有业务层补发（每 10s 一次，窗口 180s）。
- 缺口：R13（审计流水与玩家快照会永久丢；2026-11-12 已改成随存盘同事务写发件箱、由 go/db 转发，C++ 不再发审计 topic，见 §4.1）、R19（启动时拿不到元数据会阻塞 loop）。

**gRPC 客户端**（muduo_grpc，用来调 Go 服务；`engine/muduo_grpc/channel.cpp`、`http2_transport.cpp`）

- 地址只来自 etcd。对端从 etcd 摘除时就删掉通道，在途调用以 `UNAVAILABLE` 结束。〔2026-12-24 改：摘除之后不再选它，在途调用等到各自的结果再关通道，R24〕
- 断开后按需重连。`TRANSIENT_FAILURE` 期间新调用当场返回 `UNAVAILABLE`，退避 1s×1.6，封顶 120s〔2026-12-24 改为 5s，R21〕。
- 每次调用必带截止（缺省 10s）。只在能证明对端没处理时，透明重试一次。
- 截止到期而连接没有动静时发 PING，20s 收不到 ACK 就判连接已死。
- 主要调用方：
  - 存盘只挑就绪节点；结局未知时用同一个序号重试（0.5→5s），靠 save_seq 幂等；
  - 领号段按 500ms→5s 重试；
  - 战斗终局重放同一份原件。

**节点链路 RPC0**：代码与 [muduo-rpc-channel.md](muduo-rpc-channel.md) §8.3、§21 一致：握手 3s，失败后关闭连接、退避 0.5→8s，入站核对 `expected_peer_uuid`，心跳 5s、判死 15s。旧的 `SetHandshakeSucceededHook` 全仓已无命中。

**Agones**：`/health` 每 2s 发一次，失败只打 WARN；事件循环卡死时停发 `/health`，让 Agones 判为不健康。缺口：R10（`/ready` 放弃后不再重试）。

### 3.2 Go 服务

**Redis**

| 句柄 | 客户端与重试 | 启动 | 用在哪 |
|---|---|---|---|
| `shared/playerredis`（玩家域；login、guild、trade、match、friend、mail、scene_manager、player_locator 等都有一份） | 单机或 Cluster；拨号、读、写、取连接各 1s，认 ctx；`MaxRetries: -1`；集群节点挂钩子，管道里拒绝会被重发的命令 | 各服务自定 | 会话、位置、在线态等 |
| login 的核心、排队、SaToken 句柄 | go-redis 单机，用配置的超时，不认 ctx，`MaxRetries` 缺省 3 | Ping 失败就 panic | 排队脚本能识别重发 |
| guild、trade、player_locator、data_service（召回）的共享句柄 | go-redis 单机，用库的缺省值（拨号 5s、读写 3s、重发 3 次） | Ping 失败就 panic 或拒绝启动 | `assetopwake` 订阅、`shared/leader` 选主 |
| player_inbox 的核心句柄 | go-redis 单机，认 ctx，重发 3 次 | 带超时 Ping，失败拒绝启动 | 维护任务选主 |
| scene_manager | go-zero（重发 3 次、带熔断）；铸造 owner_epoch 用专用的 pinned 客户端，自管重发并带 WAITAOF | go-zero 不探活，带病启动 | 场景认领脚本用 token 识别重发 |
| match、friend、chat、data_service（NameCache） | go-zero，没配集群时回落到共享单机 | 不探活，带病启动 | 配额 Lua、旧缓存 |

- **Pub/Sub**：只有 `shared/assetopwake` 一处用。go-redis 的订阅每 3s 做一次健康检查，断线后自动重新订阅；断线期间丢的唤醒消息不补，由资产重投循环的退避兜底。只重新订阅、不补发，符合规则。
- **Lua**：全仓没有裸 `EvalSha`，只用 EVAL 原文或 `Script.Run`（自带 NOSCRIPT 回退）。
- **Redis 不可用时**：登录与会话、口令失败配额 fail-closed；资产投递按 outbox 退避重投；帮会申请配额、好友申请配额 fail-open 并计数。
- 缺口：R7、R8、R19（超时口径不一、部分句柄带病启动）。

**MySQL / TiDB**

- **建池**：所有连接池都经过 `shared/authoritysql`（login 的口令库原来是裸 `sql.Open`，现在也走它的只读池，2026-11-19 核对）：
  - 强制 `parseTime`，拨号 1s，读写 5s；
  - `MaxOpen = MaxIdle`，`ConnMaxLifetime` 15min，不设 `ConnMaxIdleTime`；
  - 每次建连、每次从池里复用连接，都重放会话变量（RC、pessimistic、`tidb_replica_read=leader`、`innodb_lock_wait_timeout=1`），并核验主体、库、世代与 boot 登记，所以重连后会话状态不会悄悄丢掉；
  - go/db 另配 5/30/30s 的超时和 5min 的 `ConnMaxLifetime`，外层套同一个守卫。
- **COMMIT 出错**：守卫对 COMMIT 的任何错误都标「结局未知」并隔离这条连接（`driver.go` 的 `endLocked`）。业务靠这些收口：
  - 存档按 `save_seq` 幂等；
  - 资产按 `op_id` 加 outbox；
  - 帮会用请求去重表；
  - rank 用 `RequestId`。

  凡是不能证明「确定拒绝」的错误，`serverbase.PublicationAdmission` 都会调 `Hold()`。之后这个实例的排空证明一直过不去，要人工处理（`shared/serverbase/interceptor.go`、`shared/drainproof/report.go`）。
- **可重试错误没有统一封装**：
  - `assetop.WithTxRetry`（trade、guild、player_inbox）认 1213、1205、9007，有次数上限、指数退避加抖动、受截止约束；
  - guild、rank、data_service 各有一份口径不同的判定；
  - 8022、8028、9001、9005 全仓都没有处理。
- **连接级状态**：业务路径不用 `GET_LOCK`、临时表、服务端预编译。`GET_LOCK` 只在迁移路径上用，固定在一条连接上；断线后后续 DDL 直接报错，不会在没有锁的情况下继续。
- **写者闸门与角色护栏**：都是事务内的行锁，断线时随回滚释放。闸门冻结时返回 `ErrWriterFrozen`，表示确定没写。
- 缺口：R2、R6。

**etcd**

注册有 9 份实现，行为不一致：

| 实现 | 使用方 | 续约通道关闭后 | 停机删键 |
|---|---|---|---|
| `shared/noderegistry` | chat、friend、trade、player_inbox、db（PlayerStore）、match（TeamNode）、domainhost（rank、mail） | 一个循环处理：申请新租约，用一笔 Txn 重新夺回原号，被占就换号；1s→30s 退避，可打断 | 按 uuid 条件删 ✔ |
| `internal/noderegistry` ×4 | client_rpc_router、data_service、scene_manager、match（MatchNode） | 首次或重启续约时报错就 return，之后不再续约（R4）；只比较 `Version==0` | 无条件删（R3） |
| `guild/internal/node`、`player_locator/internal/node` | guild、player_locator | 同上 | 无条件删，且没有超时（R3） |
| login 的 `pkg/etcd` + `pkg/node` | login | 拿到新租约后逐个 key 重新挂上；原号被占就退出进程 | 无条件删（R3） |
| go-zero Publisher（`*.rpc` 键） | 所有 zrpc 服务 | 每 1s 重新注册一次 | — |

〔2026-12-24：上表是第一轮的现状。前三行 2026-11-10、11-19 已收成 `shared/noderegistry` 一份；最后一行「每 1s 重新注册一次」只在它的 etcd 连接好着的时候成立，连接断开之后要等 gRPC 退避（最长 144 秒）才连得上，见 R22。现在四类键都由 `shared/noderegistry` 写。〕

- **失租期间**：各实现都继续服务，按 §1.4 的第二种情况处理。永久 ID 的唯一性不靠租约：
  - `idissuer` 每次预留都按主、副、登记处的顺序对三份记录做 CAS，任何一步失败，整块作废；只发已经预留到手的块。fail-closed ✔
  - `snowflakealloc`（现在只有 scene_manager 的 scene_id 用它；login、guild 的槽位申领 2026-11-12 已删）失租时不停发，先用水位 revision 证明这段时间没人用过，再收回；确认被别人占用时才围栏并退出。
- **watch**：
  - clientv3 遇到 `Unavailable` 会在内部从上次的 revision 续看，断流期间的事件不会丢；遇到 compaction 时，各处都会全量重新同步。
  - 防静默停住的三件措施（§1.5）：
    - 只有 login 的 gate 目录和 `shared/dbplacement` 开了 `WithRequireLeader`；
    - 只有 login 的 etcd 客户端开了 keepalive；
    - 只有这两处有周期全量或静默重同步。
  - 其余几处都可能静默停住（R1、R12）：scene_manager 的 LoadReporter、match 与 client_rpc_router 的发现、`shared/scenenode`、`shared/killswitch`。
- 缺口：R1、R3、R4、R12、R15、R18。

**Kafka**

- **消费**：全部走 `shared/kafkautil` 的 `BoundConsumerGroup`：
  - 入组、拉取、提交失败时，1s→30s 退避加抖动，原地重试；
  - 处理成功才提交；
  - 一代结束时，没提交的记录交还 Kafka 重投；
  - 已提交的位点越过保留期时 HOLD。

  各消费者：data_service（流水、快照）和 guild（历练结果）幂等，坏消息跳过并提交；match 的对局结果遇到坏消息会原地无限重试（R11）。
- **生产**：

  | 服务 | 发送方式 | 失败时 |
  |---|---|---|
  | login 控制命令 | 同步，`WaitForAll` | 返回错误 |
  | scene_manager 路由命令 | 同步 | 回滚 EnterScene，返回可重试的错误 |
  | player_locator 租约清理 | — | 不 ack claim |
  | match 对局结果 | 走 SQL outbox | 由 outbox 重投 |
  | 在线提醒类 | 至多一次 | 由 SQL 补发 |

  另外：没有服务开幂等生产者；定向命令在目标实例 uuid 为空时拒发。
- **broker 全部不可用时**：login、match、guild（开启历练时）拒绝启动；其余服务照常启动，运行中按上面各自的方式失败。

**服务间 gRPC**

- **发现**：多数走 etcd 发现（go-zero resolver：遇到 compaction 重新 load，连接恢复就 reload）。mail、rank 的本地配置是直连地址。〔2026-12-24：resolver 换成 `shared/grpcclient` 自己的，读同一批键，R21〕
- **NonBlock**：go-zero v1.10.0 的 `NonBlock` 缺省为 true，v1.9.2 缺省为 false。login 和 player_locator 用的是 v1.9.2。login 的 `DataServiceRpc` 已显式写了 `NonBlock: true`，`PlayerLocatorRpc`、`SceneManagerRpc` 没写（R5）。
- **重试**：全仓没有 gRPC 层的重试，熔断器缺省打开。业务重试带幂等键：
  - EnterScene 按 request_id 去重；
  - ReleasePlayer 带 expected_owner_epoch；
  - 资产走 outbox 加 seq。
- **keepalive**：全仓没有配 zrpc 客户端 keepalive。遇到半开连接时，每次调用都要耗满 Timeout 才失败。〔2026-12-24：全部客户端都带了，R21〕

### 3.3 Java 网关（`java/gateway_node`）

- **MySQL**（`config/AuthorityDatabaseConfiguration.java`）：
  - Hikari 池最大 5 条、最小空闲 2 条，取连接 3s；
  - JDBC URL 带 `connectTimeout=3000&socketTimeout=10000`；
  - 每条物理连接都经 `AuthorityDataSource` 核验 TiDB 强会话。
- **Redis**：只给限流用，`gate.rate-limit.enabled` 缺省关（`ratelimit/RateLimitConfig.java`、`RedisRateLimitStore.java`、`AssignGateRateLimiter.java`）。用一个专用的 Lettuce 客户端：
  - 命令超时 300ms；
  - 断线期间命令立即失败（`REJECT_COMMANDS`）；
  - 未完成命令上限 1024；
  - EVALSHA 遇到 NOSCRIPT 就带全文重试一次；
  - 出错时 fail-open 并计数。
- **etcd**（`etcd/GateWatcher.java`、`grpc/LoginNodeDiscovery.java`、`service/ZoneHealthProbeService.java`）：
  - 不 watch，也不持租约，每 5s 带超时轮询一次；〔2026-11-05 起改成「整段读一次 + watch」（`etcd/EtcdPrefixMirror.java`），11-11 起健康汇总按租约发布（`etcd/LeasedEtcdWriter.java`）；读的节拍仍是 5s〕
  - 查询失败时不清表，保留最近一次成功的路由；
  - 健康快照超过 15s 就返回 UNKNOWN，而不是「全区维护」；
  - 没有需要重建的连接级状态，天然合规。
- **gRPC 调 login**：每次尝试单独计算截止（3s）。Login、AssignGate、QueryQueueStatus、RefreshToken 都有副作用，都不自动重试，失败直接上抛。〔2026-12-25：断线的通道每 5s 重连一次，原来跟着 grpc-java 的缺省值翻到 120s，R21〕
- **探针**：liveness 和 readiness 都不含外部依赖；K8s 上探针走独立的管理端口。
- 缺口：R16（动态通道的空闲 ping）、R19（`etcd.dial-timeout-ms` 没有生效）。

## 4. 缺口与修法

- 「已复核」表示已回源码核对过；其余是审计结论，修之前先复核。
- 严重度按 AGENTS §11 的取舍顺序定：会写坏数据的才算高。本表的两个高，都是成片的可用性问题。

| 编号 | 严重度 | 位置 | 场景 → 后果 | 修法 |
|---|---|---|---|---|
| R1 | 高 · 已复核 | Go 的 etcd watch：[scene_manager LoadReporter](../../go/scene_manager/internal/logic/load_reporter.go#L890)（etcd 客户端 [servicecontext.go](../../go/scene_manager/internal/svc/servicecontext.go#L103) 也没开 keepalive）、[match 发现](../../go/match/internal/discovery/node_watcher.go#L138)、[client_rpc_router 发现](../../go/client_rpc_router/internal/discovery/node_watcher.go#L182)、[shared/scenenode](../../go/shared/scenenode/watcher.go#L175) | 所连的 etcd 成员和 leader 分区，或者那台成员掉电、留下半开连接 → watch 流既不报错也不来事件 → scene_manager 看不到 scene 节点上下线：死节点继续被选为落点、不做收尾，新节点不被使用；match 死实例名下的匹配池没人撮合。一直持续到分区恢复或 TCP 超时 | 三件一起加：`clientv3.WithRequireLeader`；etcd 客户端 `DialKeepAliveTime: 10s`、`DialKeepAliveTimeout: 5s`（与 login 同值）；周期全量 Range 对账，或静默太久就重新同步。现成写法见 [login watcher.go](../../go/login/internal/logic/pkg/node/watcher.go#L179) 和同文件 L219。最好收成一个公共 watcher 给各处复用 |
| R2 | 高 · 已复核 | [authoritysql ResetSession](../../go/shared/authoritysql/driver.go#L416) | TiDB / MySQL 重启或切主，或者链路上的 LB 断掉空闲连接之后：<br>① 驱动在复用连接前的存活检查里报 `ErrBadConn`，守卫把它改写成「结局未知」；<br>② database/sql 只有收到 `ErrBadConn` 才换连接（Go `database/sql/sql.go` 的 `conn()`），于是把这条坏连接照常交给业务；<br>③ 每条失效的空闲连接让一次业务调用失败，每池最多 `MaxIdle` 条，最长闲置 15min；<br>④ 这些失败又被 `PublicationAdmission` 记成结局未知并调 `Hold()`，排空证明永久计数，要人工处理。<br>每次例行的 TiDB 滚动升级都会触发 | `ResetSession` 里，底层返回 `ErrBadConn` 时原样返回 `ErrBadConn`：这时一条语句都还没发。这与同一函数 stale 分支的注释、[逻辑库自治](horizontal-scale-logical-db.md) 里版本落后时的口径一致。`session.pin` 失败同理。另外配 `ConnMaxIdleTime`，让它短于链路断开空闲连接的时间。现有用例 `TestWriterDriverResetFailurePoisonsWithoutBadConnReplay` 钉住的正是现行行为，说明守卫是有意这样写的，改之前要守卫作者确认 |
| R3 | 中 · 已复核（scene_manager 一份） | 7 份旧注册实现的 Close 无条件删键：[scene_manager](../../go/scene_manager/internal/noderegistry/registry.go#L382)（client_rpc_router、data_service、match 的同名副本同此）、[guild](../../go/guild/internal/node/node.go)、[player_locator](../../go/player_locator/internal/node/node.go)、[login](../../go/login/internal/logic/pkg/node/node.go) | 失租后原号已被实例 B 接管，本进程还没换号就停机 → 删掉 B 的发现键；而这些实现不 watch 自己的键，B 会一直不可见 | 统一到 [shared/noderegistry](../../go/shared/noderegistry/registry.go#L329)（按 uuid 条件删、一个循环重新夺回原号、退避可打断），把 9 份实现收成 1 份 |
| R4 | 中 | 同上：4 份 `internal/noderegistry` 及 guild、player_locator 的续约循环 | 首次或重启续约时报错就 return，此后再也不续约 → 进程活着，却从发现里消失，而且没有告警 | 同 R3 |
| R5 | 中 · 已复核 | login、player_locator 的 zrpc 客户端（go-zero v1.9.2，`NonBlock` 缺省 false） | 启动时拨号阻塞 3s：player_locator 或 scene_manager 3s 内连不上，login 就退出；scene_manager 没起，player_locator 就退出 → 冷启动和恢复时连锁 CrashLoop | 在 [login.yaml](../../go/login/etc/login.yaml#L175) 的 `PlayerLocatorRpc`、`SceneManagerRpc` 和 player_locator 的 `SceneManagerRpc` 上显式写 `NonBlock: true`（同文件的 `DataServiceRpc` 已这样写），或升级到 v1.10.0；调用时按截止失败 |
| R6 | 中 | [authoritysql 错误分类](../../go/shared/authoritysql/driver.go#L91) | 显式事务里 COMMIT 发出前的传输错误，以及 COMMIT 返回「已回滚」的码，都被标成结局未知 → 本来可以整笔重试的事务被 Hold；guild 在 COMMIT 处的 9007 重试分支，在守卫下根本走不到；8022、8028、9001、9005 全仓没有处理 | 显式事务里 COMMIT 发出之前的任何错误，判「事务已中止」；COMMIT 的错误，只对 TiDB 文档注明「已回滚」的码判确定，其余仍判未知。需要守卫作者评审 |
| R7 | 中 | [shared/leader](../../go/shared/leader/leader.go)（用于 scene_manager 编排、guild / trade 资产维护、player_inbox 维护、player_locator 对账） | 选主锁放在 Redis，没有 fencing token：异步复制的主从切换丢了锁 → 另一个副本当选，旧领导要到下一次续期才降级。双领导窗口约为一个心跳间隔（TTL/3，缺省 10s）加一次调用的耗时。下游是否都有 CAS 还没逐个核实（guild 的自动放弃有） | 当选时铸一个单调递增的 epoch（对 Redis 计数键 INCR，或改用 etcd 选主、取 revision），变更带着 epoch 到权威库做条件写 |
| R8 | 中 · 已复核 | 不走 `playerredis` 的 go-redis / go-zero 句柄（`MaxRetries` 缺省 3）；[leader 竞选](../../go/shared/leader/leader.go#L157) | 读超时或 EOF 之后，会重发已经写出的命令：<br>• 没逐个证明「重放安全」的非幂等脚本会多执行一次，例如 friend 的申请配额计数；<br>• 竞选用的 SETNX 首发已经写入、但回包丢了时，重发会返回「已存在」，本实例误判自己落选；这把锁空占到 TTL（缺省 30s）过期，期间没有领导者 | 协调用途的句柄统一设 `MaxRetries: -1`，由业务按 §1.2 决定怎么处理；竞选返回 `!ok` 时，先 GET 一下，看锁里的值是不是自己的 |
| R9 | 中 · 已复核 | C++ 的 [ResolveRedisAddress](../../cpp/libs/engine/thread_context/redis_manager.cpp#L107)（核心与场景控制域 Redis） | 启动时 DNS 解析失败，就把主机名当成 IP 字面量，之后重连也不再解析。K8s 配的是主机名 `redis.<namespace>` → 一次启动时的 DNS 抖动，就让资产唤醒、分线目录、神秘商人一直降级，直到进程重启 | 启动时解析失败，和玩家域一样 FATAL；重连时重新解析 |
| R10 | 中 · 已复核 | C++ 的 [Agones /ready](../../cpp/libs/engine/infra/agones/agones_gameserver_lifecycle.cpp#L717) | sidecar 晚于约 1 分钟才就绪 → 进程不再发 `/ready`，这个实例永远不可分配 | 封顶退避、无限重试；或者放弃时退出进程，交给编排重启 |
| R11 | 中 · 已复核 | [match 对局结果消费](../../go/match/internal/kafka/result_consumer.go#L246) | 一条解码失败或原字节冲突的消息 → 原地无限重试 → 这个分区后续的评分与结算归档全部停住 | 与 data_service、guild 一致：记死信或指标后提交 |
| R12 | 中 · 已复核 | [shared/killswitch](../../go/shared/killswitch/watch.go#L85) | 设计是「与 etcd 失联超过 StaleAfter 后规则作废、退回全放行」。但断线期间 watch 通道不会关闭，代码又每 3s 续一次 syncedAt，所以作废永远不会触发。再叠加 R1，运维撤掉的 deny 规则也可能一直传不过来 | 按 R1 修好 watch；只在真正收到 etcd 回包（事件或 progress notify）时才续 syncedAt |
| R13 | 中 · 已复核 | C++ 的 [审计流水](../../cpp/libs/modules/transaction_log/transaction_log_system.cpp#L169)、[玩家快照](../../cpp/libs/modules/snapshot/snapshot_system.cpp#L115) | Kafka 不可用超过 `message.timeout.ms`（300s），或者发送当场被拒 → 消息永久丢失，只剩一行 ERROR 日志 | 先确定审计流水是否要求不丢；要求不丢，就加本地落盘队列，Kafka 恢复后补发 |
| R14 | 低 · 已复核 | C++ 的 [玩家域 Redis 重连回调](../../cpp/libs/services/scene/core/system/redis.cpp#L133) | 任一主节点握手完成，就补发 handoff 撤回、A2′、改派核实，并且忽略重试间隔。这正是 11-05 规则禁止的写法；注释自己也写明，正确性靠的是 1s 定时器 | 删掉这个回调和 `reconnected` 参数，只留 1s 定时器 |
| R15 | 低 | scene_manager LoadReporter 的 fullSync | 每次 watch 中断后，领导者会顺带跑一整轮变更（清理陈旧成员、推迟摘除、死节点收尾、补频道、rebalance）；scene 节点重新注册时的 PUT，会按 (zone,node) 清掉死亡标记，不看 uuid | 视图重建只更新视图，变更由已有的 5s / rebalance 节拍驱动。按 uuid 清死亡标记有什么影响，待核实 |
| R16 | 低 · 已复核 | Java 的 [LoginRpcClient 动态通道](../../java/gateway_node/src/main/java/com/game/gateway/grpc/LoginRpcClient.java#L283) | 8-10 已把静态通道改成 `keepAliveWithoutCalls(false)`。原因见同文件 L174 的注释：grpc-go 缺省的强制策略会以 `too_many_pings` 踢断发空闲 ping 的连接。8-17 新增的动态通道又写回了 `true`，而 etcd 发现开着时，走的正是动态通道 → 空闲连接被反复踢断、探活间隔被翻倍，偶尔调用失败 | 改成 `false` |
| R17 | 低 | C++ 的全部依赖；Go 的注册层 | 连接状态只有日志、没有指标，掉线和重连风暴没法告警 | 按 §1.8 补指标 |
| R18 | 低 | C++ 单实例 Redis；Go 的旧注册实现与 login 的重新注册 | 重连间隔固定，不带抖动；`time.Sleep` 不可打断；调用没有超时 | 退避加抖动，改用可取消的等待 |
| R19 | 低 | 杂项 | • C++ etcd 只用 Hosts 的第一项；<br>• CLUSTER SLOTS 在途时没有自己的超时；<br>• C++ Kafka 启动拿不到元数据时，每个消费者要在 loop 线程上阻塞约 30s；<br>• Go 控制命令大多 acks=1；<br>• scene_manager、client_rpc_router 在开始监听之前就注册；<br>• Go 各句柄超时口径不一，部分带病启动；<br>• login 口令库不强制超时；<br>• Java 的 `etcd.dial-timeout-ms` 没传给客户端；<br>• 有过时注释：`node.cpp` 冲突关停处、`authoritysql/driver.go:14`、go/db `store_health.go` 指向已删的消费者 | 顺手修 |

R20 见 §4.1 的表；R21～R26 是 2026-12-24 第三轮查出来的，见 §4.2。

**已知残余（有意取舍，不算缺口）**

- C++ 节点与 etcd 单边失联超过租约 TTL 时继续服务，被接管时最多丢掉最后一次补存（≤5s）之后的进度。要做到零丢失，只能冻结全部玩家，代价是一次 etcd 抖动就让整个节点停摆。
- Go 注册实现失租期间继续服务：ID 唯一性不靠租约，数据有写权行兜底。
- Pub/Sub 唤醒、Kafka 在线提醒丢了不补，都由 SQL 侧的后台循环兜底。
- 节点链路从对端最后一帧到判死有 15–16s，这期间的单向消息照样会丢，由业务协议兜底（[muduo-rpc-channel.md](muduo-rpc-channel.md) §21.9）。

**原待确认的五条（2026-11-19 核实完；修了的都未编译，验证命令见 `docs/PROGRESS.md` 2026-11-19「断线重连待确认五条」「断线通知至少送达一次」两条）**

- **gate→login 的断线通知只发一次：是缺陷，已修（未编译）。** gate 整台死掉的情形有死 gate 清扫兜住，最坏约 4 分钟收口（etcd 租约 60s + 两拍清扫 + 30s 断线租约；2026-12-22 前租约 180s，约 6 分钟）。gate 还活着、只是这条通知丢了的情形没有任何自动兜底：会话在 player_locator 永远停在 ONLINE（会话键没有 TTL），在线状态、location 与场景成员都不清，副本实例回收不了；收口只能靠玩家重登、这台 gate 死掉或人工补救（`release-checklist.md` F.B-1）。丢的来源有三处：
  - gate 路由模式不看发送结果；
  - 直连模式挑不到 login 节点时整条丢掉，不打日志；
  - login 调 player_locator 4 次失败后照样回 OK。

  修法是「至少送达一次」：gate 的续租模块（`login_session_renewal`）持有这条通知，按退避重发（1s 起翻倍、封顶 30s、带抖动），直到 login 确认；login 只在栅栏关上、player_locator 的 `SetDisconnecting` 都成功后才回成功，自己不再重试（重试只留 gate 一层，§1.3）；各接收方对重放幂等。gate 进程退出时没送达的，由死 gate 清扫兜住。player_locator 原来只认会话号、不认会话代次，会话号回绕时迟到的旧通知可能转错同一玩家的新会话；已照 `gate_instance_id` 的做法补上 `session_incarnation`（两边都非 0 且不等时忽略，要先协议生成，见 PROGRESS 2026-11-19「player_locator 按会话代次认断线」）。
- **同一个 node_id 有两个进程同时在线：有残余，已有兜底。** 窗口不止 15s：新进程要等老进程的租约过期（60s，2026-12-22 前 180s）才拿到号，老进程一直和 etcd 隔离时，从它那边看窗口没有上界。由 node_id 派生、会撞的值有 gate 会话号（node_id<<17 | 序号）、`gate-cmd` / `scene-cmd` 分区、location 里的节点号、进程内的 buff / 技能 / 网络 id。下游都另有区分：
  - scene 按玩家核对路由身份；
  - Kafka 命令先比 node_id、再比 `target_instance_id`；
  - 交接资格带持有进程的实例号，并铸新 owner_epoch；
  - 节点号持有者记录让老 scene 排空。

  永久 ID 与 save_seq 不由 node_id 派生。原有一条早已登记的残余：同一名玩家在两个进程上恰好拿到同一个会话号时，老进程迟到的 ExitGame 会让新会话进入断线保留，25s 后退出、存盘、要重新登录，不丢数据。2026-11-20 已按 [scene 进场链残余](scene-enter-chain-residuals.md) §10 第 1 条的「e 方案 C」落码（未编译）：scene 按（gate 实例，会话号）认会话，gate 实例取自 RPC0 入站连接的握手身份，老进程迟到的入场、ExitGame 与旧客户端消息都不再当成新会话的；login 的跨实例同号随之改回踢线。不变量措辞的定论与验证见该文 §14 和 `docs/PROGRESS.md` 2026-11-20「scene 按 gate 实例认会话」。scene_manager 的 location 仍不记实例号（该文 §14.6）。
- **`shared/leader` 降级的瞬间：已兜住。** 见 R7 的核对：动资产与归属的提交点都有按对象的条件写，负载分刷新改成了锁值围栏。
- **match 失联实例与接管实例同时撮合同一个池：不会重复开局。** 提交点先按 player_id 升序锁 `role_fence`，再锁票行复核状态，成局行与票状态在同一笔悲观事务里写；后到的一方读到提交后的值，整笔回滚（单排回 `ErrClaimStale`，整队回 `ErrMatchEntryOccupied`）。派 battle 要持工作租约，battle 按 battle_id 去重。
  - 顺带修了一个缺陷：撮合侧原来按白名单判「正常撞车」，`ErrMatchEntryOccupied` 不在白名单里，组队池每撞一次整队就记一次要人工处理的永久排空 HOLD。现在改成只在守卫判结局未知时才 HOLD（`logic.claimOutcomeUnknown`），这一类误报整类消失（[全服匹配分层](global-match-hierarchical-pools.md) §5.2.1 第 7 条）。
- **mail、rank 的地址：没有写死单个实例。** client_rpc_router 与 C++ scene 走 etcd 发现。match→rank、rank→mail、data_service→mail、mail→guild 走 K8s Service 地址：普通重建没问题（虚拟 IP 不变），但这几条原来都没开 keepalive，对端整机掉电或网络分区后，半开连接要等内核重传超时（约 15 分钟）。
  - 已修：新包 `shared/grpckeepalive`（Time 5 分钟、Timeout 20 秒〔2026-12-24 改为 10 秒〕，不触发对端缺省的 too_many_pings）接到这四处；rank 的 `MailRpc` 补 `NonBlock: true`（与 R5 同类，原来 mail 没起来时 rank 起不来）。
  - 每个调用方进程只有一条连接、固定落在一个副本上，这几条调用量小，不影响正确性，没改。

### 4.1 第二轮修复状态（2026-11-06，已落码，未编译、未测试，待 Gemini 验证）

| 编号 | 状态 | 改了什么 |
|---|---|---|
| R1 | 已修 | 新增公共包 `go/shared/etcdwatch`：`Open` 打开的 watch 带 RequireLeader，返回时取消子 ctx（顺带修掉三份发现镜像每轮泄漏一条 watch 子流），每 5 分钟（`ResyncInterval`）强制回外层全量对账；`WithKeepAlive` 给 etcd 客户端补 gRPC keepalive（10s / 5s，与 login 同值）。用到它的 watch：scene_manager LoadReporter、match 与 client_rpc_router 的发现、`shared/scenenode`、`shared/killswitch`。补 keepalive 的客户端：scene_manager、match、client_rpc_router、trade、player_inbox、data_service（召回、killswitch、注册）、guild、db（killswitch）、`shared/dbplacement`。周期对账只打 Debug 日志。<br>**2026-12-22 补**：常驻服务改用 `WithFailover`，在 keepalive 之外多做一件事：每 30 秒同步一次成员列表，连着的成员坏了能换一台（§1.6）；`WithKeepAlive` 留给在集群外面跑的工具。当时漏掉、一直没用它的六处一起接上：chat、friend、mail、`shared/domainhost`、go/db 的玩家存储接线、data_service 发号器的本地 etcd。静态测试 `TestEtcdClientsUseWithFailover` 守住以后新写的。未编译、未测试 |
| R2 | 已修 | `authoritysql` 的 `ResetSession`：底层存活检查报 `ErrBadConn`、或重放会话 / 核验身份失败时，回 `ErrBadConn`（这时还没发任何业务语句），database/sql 随之换连接；新增 `ConnMaxIdleTime` 3 分钟。旧用例 `TestWriterDriverResetFailurePoisonsWithoutBadConnReplay` 改名为 `...DiscardsConnectionWithBadConn` 并改期望，`TestMySQLResetSessionRecheckAfterDemotion` 同步改期望，新增连接池级回归 `TestPooledConnectionFailingLivenessCheckIsReplacedTransparently`。这改了守卫原先有意钉住的行为，**负责人 2026-11-10 确认保留**。验证：Codex 11-08 跑过 `shared/authoritysql` 整包，上面三条用例都 PASS（`build/verification/naming-audit-20261108/go-shared.test-r4.log`），之后 `driver.go` 没再改；TiDB 滚动重启的演练（§5）还没做。<br>**2026-11-12 续（未编译）**：同日连接复用不再重放 `pin`（存盘规格 §9 第 1 条），「重放会话失败」这一支在 tidb 档的运行池上不再存在；对端没发 FIN 就消失的连接改由空闲探测兜住：归还后空闲超过 500ms 的连接复用时发一条会话读，失败回 `ErrBadConn`，行为与本条修复一致。做法与用例见 [存盘围栏设计](db-write-fencing-mysql.md)「2026-11-12 连接复用时不再重放会话固定」末尾的「评审后的补强」 |
| R3 | 已修（11-06 就地修；2026-11-10、11-19 两批迁成 `shared/noderegistry` 薄适配，Go 侧只剩一份；后两批未编译） | 7 份旧注册实现的 `Close` 改为「分配键的值仍是本实例 uuid 才删」，guild、player_locator、login 三处顺带给删键加 5s 超时。收成 `shared/noderegistry` 一份仍是正解（共享包注释写明「迁移时以本包语义为准」），这轮没迁：client_rpc_router 那份的签名已与其他副本不同，data_service 本地 ZoneId 可为 0 而共享包拒绝 0，迁移要逐个改装配，留作后续。<br>**2026-11-10 续（未编译）**：scene_manager、client_rpc_router、data_service、match 四份逐字相同的 `internal/noderegistry` 改成 `shared/noderegistry` 上的薄包装。对外的 `Register` / `KeepAlive` / `Close` / `Info` 不变，调用方一行没改；共享包与包装加起来净减约 800 行。`Info` 只是注册时的快照，换号后不再被续约 goroutine 改写（顺带去掉了一处数据竞争）。<br>与原副本的行为差异：<br>• ZoneId 为 0、端口为 0、client_rpc_router 传入的轨道与环境变量不符时拒绝注册；<br>• 分配时 CAS 出传输错误直接失败；<br>• etcd 不通时 Close 最长约 10s（原 5s），可能让 data_service 的停机返回 HOLD；<br>• 日志前缀变为 `[NodeRegistry <Prefix>]`。<br>guild、player_locator、login 三份形状不同（租约绑定标记、冲突即退出进程），仍是 11-06 的就地修。<br>**2026-11-12（未编译）**：共享包新增 `Spec.LeaseBoundMarkers`，标记键与双 key 同一笔注册 Txn、同一个租约，三条注册路径都带上，补了纯单测。它是给 player_locator 迁移准备的，现在还没有调用方。三份旧实现的迁移与注册层告警没做（这一轮的子代理因额度中断），见 `docs/PROGRESS.md` 同日「断线重连清单收尾」条目。<br>**2026-11-19（未编译）**：三份也迁成薄适配层，Go 侧不再有注册副本（「接着做完服务器剩下的代码（缺口清单续）」会话，与做 §4 待确认的断线重连会话对过分工）：<br>• guild、player_locator 的 `internal/node`：调用面不变（`KeepAlive` 不再返回错误，两处调用点同改），注册用的 etcd 客户端补 keepalive（R1 漏了这两个）；player_locator 的能力键走 `Spec.LeaseBoundMarkers`，NodeInfo 补 `grpcEndpoint`（共享包拒绝端口为 0）；<br>• login 的 `pkg/node`：策略 `ExitProcess`（原号被占即退出，语义不变），删 `node_allocator.go` 与 `pkg/etcd/registry.go`。原分配器从 0 起分号，0 在 C++ 与 Kafka 命令过滤里是「未分配」哨兵，随迁移改从 1 起；<br>• 删掉只测旧副本内部函数的两份集成测试（分配不变量由共享包自己的集成测试覆盖），guild 的发布值集成用例保留、改用共享包的 `RpcPath`；<br>• 注册层告警 `deploy/k8s/noderegistry-alerts.yaml` 两条，契约测试 `noderegistry_alerts_contract.tests.ps1`。<br>验证命令见 `docs/PROGRESS.md` 2026-11-19「断线重连 R3 收尾」 |
| R4 | 降为低；四份迁移副本已随 R3 收口（2026-11-10），其余三份 2026-11-19 随 R3 收口（未编译），失租后回不来有告警 `NodeRegistryInstanceUnregistered` | 共享包里续约启动失败按失租处理，不再静默停止续约。复核 clientv3 v3.5：租约续约器只在客户端被关闭时才停，「续约报错就 return」实际只在停机时走到。随 R3 的迁移一并收口 |
| R5 | 已修 | `go/login/etc/login.yaml` 的 `PlayerLocatorRpc`、`SceneManagerRpc`，`go/player_locator/etc/player_locator.yaml` 的 `SceneManagerRpc` 显式写 `NonBlock: true`；K8s login ConfigMap 同步 |
| R6 | 已修（负责人 2026-11-10 拍板；2026-11-11 落码，未编译） | 守卫：事务里只执行过纯 DML（`tx_outcome.go` 的 `plainDMLStatement`，可执行注释、SHOW、EXPLAIN 都按非纯 DML 算），COMMIT 发出前的任何失败判「确定中止」：<br>• 连接层失败回 `ErrTxAbortedBeforeCommit` 并隔离连接；<br>• 服务端回包原样返回，连接不隔离；<br>• 回滚失败也判确定中止。<br>COMMIT 自身的错误仍是结局未知。请求级不调 `NoteNoWriteRetry`：一个请求里可能先提交过别的事务。<br>测试与调用方：旧断言按新口径改了 9 处（其中 3 个改名，没删用例），新增 `tx_outcome_test.go`。trade、player_inbox、guild 后台、data_service 召回的事务重试判定加了 `IsAbortedBeforeCommit`。已核对：player_store 对冻结以外的错误一律回 `Unavailable`，scene 照旧按同一序号重试，存档路径不受影响。<br>未改：guild 的 `isRetryableTxError`（它同时供死锁计数和 COMMIT 分类）、各服务自写的重试循环。2026-11-12 这两项仍未做：要把「COMMIT 之前失败可整笔重试」收成一个共享判定、各服务改为调用它，并逐个核对重试循环的上限、抖动与取消。这一轮的子代理因额度中断，没有落码。<br>**2026-11-19（未编译）**：两项都做了（「接着做完服务器剩下的代码（缺口清单续）」会话；match 成局提交的 HOLD 判定归断线重连会话，不在本行）：<br>• 共享判定 `authoritysql.IsRetryableTxError`（`tx_outcome.go`）：提交前中止与 1213 / 1205 / 9007，错误树里有结局未知一律回假。trade（4 个文件 10 处调用）、player_inbox、data_service 召回、guild 后台各自那份删掉，改调它；<br>• guild 请求路径的 `retryOnDeadlock` 接上提交前中止：换连接整笔重跑，不计死锁指标；`classifyCommitErr` 把它当结论明确（没提交），不再归成「结果不明」；<br>• 自写循环逐个核对：mail、rank 的事务循环原来退避不带抖动、只认 1213 / 1205，改用共享骨架 `assetop.WithTxRetry`（有界、指数退避带抖动、可取消）。其余核对后不改：guild `retryOnDeadlock`（有界、10–50ms 随机退避、可取消）；data_service 名字表与快照表的单条语句重试（有界、带抖动、可取消，判定刻意更窄）；friend 只在没装角色护栏的夹具路径上有不退避的 1213 重试，生产都装护栏（`friend_logic.go` 的 `ConfigureRoleFence`）；match 名册的乐观 CAS 循环与 data_service 角色封存的竞态循环是重读状态，不是锁冲突，不需要退避。<br>验证命令见 `docs/PROGRESS.md` 2026-11-19「断线重连 R6 残余」。<br>**2026-12-22（未编译）**：当时漏了 match。它的事务都经 `authority.Store.Fenced`，那里只等护栏、不重跑：撞上 1213 / 1205 / 9007 直接回给上层，明明知道没写进去，却按「结局未知」把这个副本的排空挂住。现在 `Fenced` 整笔重做一次（`fencedTxAttempts`），每次回滚按原因记进 `match_tx_rolled_back_total`，出现死锁报 `MatchTransactionDeadlock`。约 90 处闭包逐个核过，都能整笔重跑。设计与排查步骤见[横向扩展设计](horizontal-scale-logical-db.md) §8.7「一条语句改一批行」。<br>**2026-12-25（未编译）**：事务外的纯读也漏了。它从 11-06 起不开事务，失败时落进「没有事务」那一支：读超时、关停时取消、库回一个 1142，统统报「结局未知」，连接也作废。data_service 的四条后台循环和 payment 的后台循环按它打排空 HOLD，读超时一次就要人工处理一次。读什么都不写，没有结局可未知，现在在守卫里分开（`driver.go` 的 `failQueryLocked`）：<br>• 服务端直接回的错原样返回，连接不隔离；<br>• 断线、取消回 `ErrTxAbortedBeforeCommit`（确定没写，可以重来），连接隔离，错误文字写明是超时还是取消；<br>• 业务语句发出之前（过闸门、BEGIN）断线，也改成确定没写；<br>• 事务外的 DDL 和写，只有权限拒绝（1044 / 1142 / 1143 / 1227）算确定没执行，因为权限在执行之前判；其余仍是结局未知。<br>改之前核过：没有代码在提交结局未知之后再读库、并拿读库的错误当结论，所以不会漏记 HOLD。以后新写这类回读，要把原来的提交错误一起带回去。这个问题是聊天的最小权限用例第一次在 CI 真库上跑时红出来的（[只有冒烟才看得到的缺陷](smoke-only-defect-gates.md) §7 D） |
| R7 | 已收口（2026-11-10 核对后降为低；2026-11-11～12 四处全部落码，未编译） | 只读核对了全部由 `shared/leader` 和 login `pkg/locker` 选主门控的动作。凡是动资产、场景归属、拆建的，提交点都已有按对象的条件写，双领导写不坏数据，**不需要 fencing token**：<br>• 场景认领比对期望属主和 token，改派按期望属主 CAS 带回执和代次；<br>• 资产自动放弃按租约 `UPDATE … WHERE lease_token=?`；<br>• 收件箱按 next_seq，会话对账按代次。<br>剩下 4 处是在脚本外先读、再判、再写，最坏多建一条频道、多缩一条、多放一批人：自动扩缩容（判冷却与写期望数分三步，`world_autoscale.go`）、登记世界频道（只 SADD，不比期望数，`scene_registration.go`）、排队出队放行（名额在脚本外按快照算，`login/.../loginqueue/dispatcher.go`）、负载分刷新（无条件 ZADD，`load_refresh.go`）。修法是把判断收进写入的同一段 Lua，四处都已改，见下。<br>**定案（2026-11-12）：不引入任期号，也不把选主换成 etcd。** 正确性由资源一侧的条件写保证，选主只负责不重复干活。任期号在这里也立不住：用 Redis INCR 铸的话，计数键和锁在同一条复制流里，主从切换时会一起丢；换成 etcd 选主，旧领导者卡顿之后照样可能带着旧任期去写，资源一侧仍要逐个比对，和现在的条件写是同一件事。`shared/leader` 的竞选、续期、自我降级都不改。<br>**2026-11-11（已落码，未编译）**：先改两处。<br>• 排队出队放行：名额（容量 − 在线，与快速通道同一口径）传进放行脚本，写放行之前在同一段里数未到期的占位，到额就不放、条目留在队列（`loginqueue/queue.go` 的 `PopAdmit`、`admitEntryScript`，`dispatcher.go`），重叠 leader 时在途上界从 2 倍收紧到 1 倍；<br>• 自动扩缩容：判冷却、比对期望数旧值、写新值、起冷却收进同一段脚本（`world_autoscale.go` 的 `luaCommitWorldScaleOut`、`luaBeginDrainWorldChannel`），冷却标记的值是这次决策的令牌，go-zero 重发同一条命令时认得出。<br>**2026-11-12（已落码，未编译）**：剩下两处。<br>• 登记世界频道：登记脚本在写任何键之前数这张图在役的频道数，已不小于期望数就回 `over_desired`，一个键不写、在途占用也不消费；补建循环放弃名额，并停止本轮对这张图的补建（`scene_registration.go` 的 `luaWorldChannelWithinDesired`，`world_init.go`）。期望数以哈希里的权威值为准，字段缺失或非法时用调用方读到的值。只数在役集合，与 `initWorldScenesForZone` 算「缺几个」同一口径：判据若写成「在役 + 排空 < 期望」，排空没走完时到来的扩容要等排空结束才建得出新频道。补建锁 `world_init:lock` 保留，只负责不白占名额、不白发 RPC；<br>• 负载分刷新（由「分布式锁安全性与一致性」会话落码）：两种会加成员的 ZADD 改成一段脚本，先核对选主锁键的值仍是本任期写进去的那个（`leader.Elector.Token()`），不等就一个键都不写，记 `lost_leadership`。锁键和负载集在同一个槽，由存锁的那台 Redis 在写的那一刻判属主：旧领导者丢锁之后加不进成员，被新领导者摘掉的死节点不会再被复活。原来考虑过在 ZADD 前判 death_at，会把同号重新注册的活节点挡在负载集外，没有采用。<br>验证命令：登记世界频道见 `docs/PROGRESS.md` 2026-11-12「断线重连清单收尾」条目，负载分刷新见同日「选主锁围栏」条目 |
| R8 | 已修（调用方 2026-11-06、11-11、11-12；换句柄随「全部 Redis 上 Cluster」，2026-11-26 第 8 批收完，Go 侧不再有 go-zero 的 Redis 句柄；11-11 起各批未编译） | `shared/leader` 与 login 的 `pkg/locker`：SETNX 回「已存在」时核对锁里是不是自己这次的值，是就当选或拿锁；各加两个单测。剩余：没逐个证明重放安全的非幂等脚本（如 friend 申请配额计数）仍在 `MaxRetries` 缺省 3 的句柄上。2026-11-10 与「Redis 分布式水平扩展」会话分工：这些非玩家域句柄由它整批换成 `shared/playerredis` 同一套构造器（挂键守卫和「结局未知不重放」钩子），换句柄和键改名同一批做，剩余部分随那批收掉，本清单不再单独改。<br>11-10 只读核对出两处中危，**光换句柄不够**，调用方自己的重试也会触发同样的问题，要在调用方修：<br>• 帮会榜维护锁 SETNX（`guild/internal/data/guild_repo.go` 的 `acquireRankLock`）：拿锁的那条命令结局未知时，锁可能已经写进去，却没人持有，空占 5 分钟，期间重建榜与合服并榜都等到超时。**2026-11-12 已修（未编译）**：全服榜已删，这把锁现在每区一把，句柄也已换成不自动重发的那一套，剩下的口子是「报错返回时锁其实写进去了」。现在报错之前按同一个令牌做一次条件删除（`releaseRankLock`，自带 2s 时限），写进去了就删掉，别人的锁令牌不同、删不到；新增 `rank_lock_test.go` 两条用例；<br>• login 排队轮询取放行槽的 GETDEL（`loginqueue/queue.go`）：首次已取走、回包丢了时，重试回 admit_window_passed，排到号的玩家拿不到票。修法是取走后在 meta 里记下这个槽，同一排队令牌在短宽限期内重查时返回同一个槽。<br>低危的另有（都只在驱动自动重发时才出现，换成不重发的句柄后消失）：<br>• 世界频道补建锁 `world_init:lock`：**2026-11-12 已修（未编译）**。SETNX 回「已存在」时核对锁里是不是自己这次的令牌，是就按拿到锁继续；报错时按令牌放一次（`world_init.go` 的 `acquireWorldInitLock`，用例在 `world_init_lock_test.go`）；<br>• 开始排空脚本：已随 R7 的扩缩容改动变成重发安全；<br>• 进场预占 `ReserveBestWorldChannel`：重发时可能给同一个玩家在另一条频道再占一个成员位，多出来的那个只让该频道人数多算 1，随 scene_manager 换句柄（Cluster 第 2b 批）消失，不单独改脚本；<br>• 观战升档租约（match）：它本来就是 3 秒的节流，不是锁。重发最多让这一次尝试被节流，3 秒后下一名观众再试，不改；<br>• 申请推送冷却、唤醒去重的 SETNX，friend 的配额 INCR，locator 的 `endPassScript`：最坏是一次提醒或一个配额名额晚一轮，各有后台循环或下一次请求兜住，随这几个服务换句柄（Cluster 第 5 批的「R8 收口」）消失。<br>**2026-11-11 续（已落码，未编译，待 Gemini 验证）**：login 排队取放行槽的 GETDEL 已按上面的修法改。`lookupScript` 取走时在同一段里把槽与重取截止（取走时刻 + `handoffGrace` 20s）写进 meta；截止之前同一令牌重查（客户端重试、go-redis 重发）返回同一个槽并现签一张票，过了截止才回 `admit_window_passed`。宽限取 `handoffGrace`：截止之前取走时写下的在途占位一定还在。细节见 [login-queue-2026-05.md](login-queue-2026-05.md) §5 决策树后的 11-11 更正。上面「开始排空脚本」一项随 R7 的扩缩容改动也变成重发安全（冷却标记里是本次的令牌）<br>**2026-11-12 第 5 批换句柄（未编译，「全部 Redis 上 Cluster」第 5a~5c 批，见[设计稿](redis-cluster-all-domains-20261110.md) §4.8 末条）**：guild、friend、player_locator、data_service 的唤醒订阅、trade 换成 `shared/clusterredis` 的控制集群句柄，节点客户端不自动重发结果未知的命令；friend 的申请配额与目录配额 INCR、locator 的 `endPassScript`、guild 的申请推送冷却与唤醒去重从此不会被驱动重发，这几个服务不再有 go-zero 句柄。本批范围里还剩：data_service 名字缓存（go-zero，没有 Lua，R8 不成立；另一会话在改同一批文件，未换）、player_inbox 的 `CoreRedis`（go-redis 缺省 MaxRetries，只有选主锁，已按锁值核对；同样因另一会话在改未换）。scene_manager 归第 2b 批，login 归第 4 批<br>**2026-11-26 match 私有集群句柄也换了（未编译，「全部 Redis 上 Cluster」第 8 批，见[设计稿](redis-cluster-all-domains-20261110.md) §4.9、§10.9）**：`MatchRedis` 由 go-zero 的集群句柄换成 `shared/clusterredis`（键策略 `MatchPrivateKeys`），上面「观战升档租约」一项与抢 L2 配额的 Lua 从此不会被驱动重发。go/match 不再导入 go-zero 的 Redis 包（用例 `TestMatchModuleDoesNotImportGoZeroRedis`）；至此 Go 侧没有 go-zero 的 Redis 句柄，R8 的换句柄部分收完。login 的 SA-Token 接入另有一个直建的 go-redis 客户端（`go/login/internal/svc/auth_init.go`），连的是外部账号系统的 Redis、只读令牌，不在这条里<br>**2026-12-07 补（独立复核 `review-own-zone.json` 提示 3 顺带查出，未编译）**：上面「SETNX 回『已存在』时核对」只管住了重发的情形。SETNX 本身报错（取消或超时恰落在在途、回包丢了而重试用完），或者核对这一步报错时，结局同样不明，值可能已经写进去，旧代码按没拿到处理，锁空占到 TTL。`shared/leader` 的竞选与 login `pkg/locker` 的 `TryLock` 改为这两种情形先按属主校验放掉这次的值，释放用独立的短期限（选主 2s、login 1s），不跟已取消的 ctx 走，与 11-12 帮会榜维护锁（`releaseRankLock`）、世界频道补建锁（`acquireWorldInitLock`）的做法相同；`shared/leader` 另修了 `Stop` 落在竞选途中仍上任的竞态。设计与取舍见 [cross-zone-scene-travel.md](cross-zone-scene-travel.md) §11.8「竞选途中被叫停时放锁」。顺带：login 账号登录锁的释放原来拿请求 ctx，请求超时或取消后释放发不出去，改成与建角锁相同的 `WithoutCancel`，预算常量改名 `accountLockReleaseTimeout`。新增单测：`shared/leader` 三条、`pkg/locker` 两条（`player_locker_replay_test.go`）、登录一条（`TestLoginReleasesTheAccountLockAfterTheRequestIsCanceled`）。残余（修不了）：释放可能扑空（Redis 不通，或释放赶在另一条连接上还没执行的 SETNX 之前），锁空占到 TTL，只影响可用性，不会两人同时持锁 |
| R9 | 已修 | C++ `ResolveRedisAddress`：DNS 失败按 1s 间隔重试 10 次（与 etcd 端点同口径），仍失败就致命退出，不再把主机名当 IP 字面量 |
| R10 | 已修 | C++ Agones `RunInitialReady`：快速重试用完之后不放弃，按 `readyMaxBackoff` 一直重试到成功或 Stop()，期间照旧 fail-closed；日志在第 `readyMaxAttempts` 次和此后每 30 次打一行 ERROR。旧用例 `ReadyGivesUpAfterMaxAttemptsAndKeepsFailingClosed` 改为 `ReadyKeepsRetryingPastMaxAttemptsAndStaysFailClosedUntilSidecarRecovers` |
| R11 | 按负责人 2026-11-06 决定修正 | match 对局结果消费：解码失败、同局原字节冲突（`authority.ErrCompletionOriginalConflict`）保留位点并告警，等待人工处置。单轮处理立即返回错误，不做三次业务重试；consumer owner 仍按既有退避恢复原消息。日志、`decode_error` / `original_conflict` 指标及提交停滞告警保留。两个永久错误单测改为拒绝，新增冲突不提交位点的消费者用例，原损坏消息不提交断言不变。取代上方历史 R11 的跳过方案，契约与处置边界以 `cross-zone-matchmaking.md` §13.4 为准 |
| R12 | 已修 | killswitch 不再在 watch 开着时每 3s 无条件续期：watch 按 StaleAfter 的三分之一定期返回，只在全量读成功或收到改变规则的事件时续 `syncedAt`；新增 `recheckInterval` 单测 |
| R13 | 已修（方案 2026-11-10 定；2026-11-11～12 落码，11-13～18 生产代码已编过、单测未跑；11-19 改为一笔带完，未编译） | 按「不丢数据」的标准，审计流水与玩家快照要求不丢，做法定为**事务性发件箱**，设计与改动清单见 [player-audit-outbox.md](player-audit-outbox.md)：<br>• scene 把流水与快照请求按玩家排队，随这名玩家的下一笔存盘交给 go/db，到期的一笔全部带上（存盘通道单消息上限 16 MiB，装得下一名玩家排满的 8 MiB，改动和描述它的记录总在同一个事务里）；<br>• go/db 在提交存档的同一个 TiDB 事务里写进这名玩家存档库的 `player_audit_outbox`（快照由 go/db 按提交后的行拼），「发件箱里有」等于「改动已提交」；<br>• 转发循环按 (存档库, 片) 在本地域全部 stable go/db 之间分工、每片命名锁互斥，投 Kafka（acks=all）确认之后按主键删，data_service 按 `tx_id` / `snapshot_guid` 去重。<br>C++ 不再直接发审计 topic：没开发件箱或没有单一玩家的流水一律拒收并计数，`LogItemTransfer`、`audit_topic.h` 与 C++ 的 `AuditTopicGeneration` 删掉，世代号只在 go/db 与 data_service 两处、同源渲染。Kafka 停多久都不丢，行留在发件箱；积压、跳过、转发全停、单位没人负责、循环卡住、scene 侧丢弃都有告警（`deploy/k8s/audit-outbox-alerts.yaml`）。审计 topic 换代改为暂停转发、不停服。<br>不选另外两种：<br>• 本地落盘队列：K8s 上 Pod 一重建就丢；<br>• 把 `message.timeout.ms` 调成无限：只撑得住进程活着时的 Kafka 中断。<br>发件箱放在每个存档逻辑库里，不跨库写（AGENTS §7 第 6 条）。验证命令见 `docs/PROGRESS.md` 2026-11-11、2026-11-12 标题带「审计发件箱」的各条；下面 §5 的 Kafka 全停演练是这一条的运行证据，还没做 |
| R14 | 已修；2026-11-11 收尾（未编译） | 2026-11-06：删掉 `redis.cpp` 里玩家域 Redis 的重连回调，改为注释说明为什么不挂。<br>2026-11-11 收尾：删掉 `RetryPendingHandoffWithdrawals`、`RetryInheritedMarkClears`、`SweepRelocateConfirms` 的 `reconnected` 参数，连同往下传的「重连时忽略重试间隔」开关一起删：`FlushDueHandoffWithdrawals` 与 `handoff_mark_withdraw::Queue::CollectDue` 的 `force`，`relocate_confirm::Table::CollectDue` 的 `reconnected`。到期只看各条目自己的重试时刻。`RetryInheritedMarkClears` 改为由调用方传入 `now`（单调时钟，同 `SweepRelocateConfirms`），1s 定时器传 `Clock::now()`。<br>`cross_zone_test.cpp`：两条 A2′ 重发耗尽用例原来靠重连忽略退避来连发，改为注入合成时刻（现在 + 第 i 次失败后的退避），推进到条目的重试时刻之后再调；两张表的单测把「重连时提前」的断言改为「到了重试时刻才发」。没删断言。<br>原因同上：负责人 2026-11-05 定「重连成功不做业务逻辑」。待 Gemini 编译并跑 `cross_zone_test` |
| R15 | 已修（2026-11-10，未编译） | ① R1 让 fullSync 每 5 分钟固定跑一次，领导者的那轮变更变成按时对账。<br>② 清死亡标记改为按实例：scene_manager 会话核实过「按 (zone,node) 清、不看 uuid」确实削弱屏障——新进程按最小空闲号接走同一个 node_id，它的 PUT 会删掉老实例的 `death_at`，老实例 20 秒的再入屏障对收尾、改派、rebalance 全部失效。现在由 `clearNodeDeathForInstance`（`reentry_barrier.go`）用一段 Lua 比对 `reconcile_instance` 里判死那一代的 uuid：相同才删；不同或没有记录就留着，让屏障走完。新增单测 `TestClearNodeDeathForInstance`、`TestClearNodeDeathForInstanceWithoutDeathIsNoop`。<br>③ 判死的那一代回来时的竞态（2026-11-11 读代码核实，2026-11-11～12 已修，未编译，验证见 `docs/PROGRESS.md` 2026-11-12「死节点收尾：判死的那一代回来时只由领导者撤销」）。原来清 `death_at` 在领导者闸门之前、每个副本都会跑，死节点收尾判断「判死的那一代回来没有」看的却是领导者自己的镜像，`CanReclaimDeadNode` 见不到 `death_at` 就放行，逐个销毁又只比对属主仍是这个 node_id。别的副本先清掉标记、领导者的镜像还没收到 PUT 时，收尾就拆掉刚回来的活实例，还向它发 DestroyScene。现在：<br>(a) 清 `death_at` 与撤收尾任务合成一段脚本（`luaWithdrawDeadNodeForReturningInstance`），只由领导者跑，watch PUT 分支与收尾前按镜像的判断共用它；跟随者什么都不写。写 `death_at`、建任务、清标记、撤任务都是领导者，跟着领导者自己的事件顺序走。<br>(b) 屏障过了、真要拆之前，按 etcd 线性一致现读的注册表再判一次（`cancelDeadNodeReconcileIfRegisteredInEtcd`）：处理 watch 事件与收尾在 LoadReporter 的同一个循环里先后执行，这一拍之后还没处理的 PUT 镜像里没有。读不到注册表就这一拍不拆。<br>(c) 每轮收尾有 500ms 时间预算（`deadNodeReconcilePassBudget`），到点让出循环，剩下的场景下一拍重新判过再拆；一轮之内本进程处理不到任何 watch 事件。<br>(d) 逐个销毁的认领（`luaAtomicDestroyOrphanOfDeadNode`）与结束任务在同一步核对任务身份（成员与入队时刻），挡住换主重叠时旧领导者还在跑的那一轮，以及撤销之后同一 node_id 又判死一次时按旧快照拆。<br>边界（设计如此，不是待修项）：每个场景的认领一提交就不可撤回。etcd 复核之后、这一轮让出之前才回来的那一代，最多丢掉这一轮预算之内已认领的场景，里面的玩家要重新进场景。这与它在整轮收尾做完之后才回来的结局相同：屏障（20 秒）就是「判死之后多久开始拆」的约定，过了屏障还没回来，它的场景按死节点收尾。要把这个窗口压到零，就得让销毁与 etcd 注册在同一个原子范围里，两套存储之间做不到；上面四道已经把窗口限制在一轮预算之内。数据一致性不受这个窗口影响：迟到写的正确性由写权行兜底（`load_reporter.go` removeNodeFromRedis 的说明），屏障只管进度少丢。 |
| R16 | 已修 | Java 网关动态 login 通道改为 `keepAliveWithoutCalls(false)` |
| R17 | 已修（Go 注册层 2026-11-10；C++ 各依赖与两组告警 2026-11-19；节点间 RPC 与 Kafka 生产的计数导出 2026-11-27；都未编译） | `shared/noderegistry/metrics.go` 新增 5 个指标，label 只有 prefix，失败另带固定的 reason：<br>• `noderegistry_lease_lost_total`<br>• `noderegistry_reregister_success_total`<br>• `noderegistry_reregister_failure_total{reason=grant\|reclaim\|allocate\|taken_over}`<br>• `noderegistry_node_id_reallocated_total`<br>• gauge `noderegistry_registered`<br>告警规则还没接。C++ 节点的连接状态仍然只有日志。2026-11-12 两项都还没做（这一轮的子代理因额度中断，没有落码）：Go 注册层的告警规则；C++ 各依赖（单实例 Redis、玩家域集群、etcd、Kafka、gRPC 客户端、节点链路）的连接状态、重连次数、按原因分的失败次数及告警。做法照 `process_fd_metrics.h` 与 `deploy/k8s/cpp-node-resource-alerts.yaml`。<br>**2026-11-19（未编译）**：两项都做了（「接着做完服务器剩下的代码（缺口清单续）」会话）：<br>• Go 注册层告警 `deploy/k8s/noderegistry-alerts.yaml`（随 R3）；<br>• C++ 新增仅头文件的计数 `core/metrics/dependency_link_metrics.h`：每类依赖（redis_player / redis_control / redis_other / etcd / grpc / node_link）导出此刻可用的连接数、意外断开次数、按原因（connect / auth / handshake）的建连失败次数，Node 启动指标出口时登记。钩子：RedisManager 的握手移交、断线、存活摘下、建连与 AUTH 失败（集群客户端按句柄的域填依赖）；muduo_grpc 通道新增 `ChannelOptions::linkObserver`（只报 READY / 断开 / GOAWAY 退役 / 建连失败 / 本端关闭事件，由 core 的 `network/grpc_link_metrics.h` 接到计数上，etcd 传输与调 Go 的业务通道各自挂上）；RpcClient 的 `ready_` 收成唯一写入点 `SetReady`，节点握手失败计 handshake。告警 `deploy/k8s/cpp-node-dependency-alerts.yaml` 两条（建连一直失败、反复断开且不含 node_link）。<br>• 没有指标的：Kafka（librdkafka 自管连接，生产者刻意不挂 event_cb，见 `kafka_producer.h`）；节点链路的 TCP 建连失败（muduo 的 Connector 自己重试、不回调）。<br>验证命令见 `docs/PROGRESS.md` 2026-11-19「断线重连 R17」。<br>**2026-11-27（未编译）**：原来只打 30s 汇总日志的两组计数也经节点出口导出——节点间 RPC 的 `RpcChannelStats`（`cpp_node_rpc_*`，`rpc_channel_stats.cpp` 的 `WriteRpcChannelMetrics`）与 Kafka 生产者的 `kafka_producer_stats`（`cpp_node_kafka_producer_*`，`node.cpp` 的 `WriteKafkaProducerMetrics`）。告警组 `cpp-node.calls` 三条，契约测试同文件扩成五条；口径与「定案不导出的」两项见 §1.8。验证命令见 `docs/PROGRESS.md` 2026-11-27「断线重连 R17 续」 |
| R18 | 已修（Go 部分 2026-11-10 随 R3 迁移；C++ 部分 2026-11-12，未编译） | C++ 单实例 Redis 的重连定时器（`RedisManager::ScheduleReconnect` 的 `runEvery`）同时兼作 AUTH 握手截止，时序用例都按 `reconnectIntervalSec` 写，所以抖动不动定时器结构，只改周期：<br>• `RedisConnectOptions` 新增 `reconnectJitterSec`（默认 1s）。每次 `Connect` 抽一次，重连周期 = 基础间隔 + [0, 抖动上限)，同一个 Connect 周期内不变；握手截止跟着用同一个周期。各进程周期各不相同，Redis 重启或网络恢复时不再同一刻回连；<br>• 抖动只留一份实现：`RedisManager::JitteredReconnectIntervalSec`（纯函数，从集群拓扑代码挪来）。集群客户端不再自己算，把 `options.connect` 原样传给各节点连接，`RedisClusterOptions::reconnectJitterSec` 随之删除；<br>• 生产调用点不用改（默认就带抖动）。回归用例显式传 0：`redis_manager_auth_test` 的 `StartManager`、`redis_manager_event_batch_test` 三处；集群用例与 `cross_zone_test` 一处改写成 `options.connect.reconnectJitterSec`。新增 `RedisManagerReconnectJitter.StaysWithinTheConfiguredWindow`（挪来的纯函数用例）与 `RedisManagerAuth.ReconnectPeriodIsBaseIntervalPlusJitterDrawnAtConnect`。<br>验证命令见 `docs/PROGRESS.md` 2026-11-12「断线重连清单收尾」条目 |
| R19 | 已修（2026-11-11、11-19 两批逐项收口，未编译；其余子项核过不用改，理由在本行） | 已修：Java `etcd.dial-timeout-ms` 现在传给 jetcd 的 `connectTimeout`；`authoritysql/driver.go` 第 14 行的过时注释已改。2026-11-11（未编译）：拿 broker ACK 当提交点的两个 Go 写入器改 acks=all —— scene_manager 的路由 / 重定向命令、player_locator 的清理命令（集群按副本 3、min.insync.replicas 2 部署，acks=1 在 broker 滚动重启切 leader 时会截掉已 ACK 未复制的消息）；guild / friend / mail / match / player_inbox / chat 的写入器发的是提示（丢了靠拉取或 SQL 后台循环兜底），保持 acks=1，见 [scene 计划排空](scene-node-planned-drain.md) §9。其余照旧。<br>2026-11-12 剩下的还没做（这一轮的子代理因额度中断，没有落码）：<br>• C++：etcd 只用 Hosts 第一项；`CLUSTER SLOTS` 在途没有自己的超时；Kafka 启动拿不到元数据时每个消费者在 loop 线程上阻塞约 30s；`node.cpp` 冲突关停处的过时注释；<br>• Go：scene_manager、client_rpc_router 先注册后监听；各句柄超时口径不一、部分带病启动；login 口令库不强制超时；go/db `store_health.go` 指向已删的消费者；其余 Kafka 写入器的 acks 复核。<br>**2026-11-19（未编译）**：剩下的逐项收口（「接着做完服务器剩下的代码（缺口清单续）」会话；rank 的 `MailRpc` 加 `NonBlock`、mail→guild 拨号加 keepalive 由断线重连会话改）：<br>• C++ etcd 只用第一项：改成配置契约——`Etcd.Hosts` 必须恰好一个负载均衡地址（K8s 上本来就只渲染 etcd 的 Service），多填或不填在加载配置时拒启（原来多填的静默不用，不填会解引用空列表）；<br>• `CLUSTER SLOTS` 在途没有超时：刷新节拍加在途上限（缺省 5s，`RedisClusterOptions::topologyRefreshTimeout`）与代次，超时按失败计数并另起一次，迟到的应答按代次丢弃；<br>• Kafka 启动核对分区数阻塞主循环：原来每个消费者最多 5 ×（5s + 1s）= 30s（gate 4 个就是两分钟，超过节点链路 15s 判死），改成每个消费者 3s 预算、单次查询 1s，上一个消费者没查到时后面的只查一次；<br>• 过时注释：`node.cpp` 冲突关停的触发点、`OnTxnFailed`、重试定时器，`node.h` 的「fence 发号」；go/db `store_health.go` / `store_registry.go` / `db.go` 里指向已删的 Kafka 任务消费者的说法。**新发现**：存档库的运行期冷却（`ReportConnLost` / `CoolingDown`）随那条消费者一起没了调用方，`db_store_cooldown_stores` 恒为 0；同日定为整套删除（连同 `storeerr` 与这个指标，打开失败的冷却保留，依据见 [存储不可用设计稿](db-task-store-unavailable-deferral.md) 文首，未编译，验证见 PROGRESS 2026-11-19「go/db 删除存档库运行期冷却」）；<br>• Go：scene_manager、client_rpc_router 改成先起 gRPC、端口可连后再注册（新导出 `noderegistry.WaitForListening`）；login 口令库已走 `authoritysql` 的只读池（拨号 1s、读写有界），无需再改；各句柄超时口径不一、带病启动随「全部 Redis 上 Cluster」换句柄收掉，剩 match 的 `Redis` 段在第 6b-2 批；Kafka 写入器逐个核过：提交点的（scene_manager、player_locator、login、go/db 审计转发、match 结果、死信）都是 acks=all，其余发提示的保持 acks=1，无需再改。<br>验证命令见 `docs/PROGRESS.md` 2026-11-19「断线重连 R19」 |
| R20 | 新发现，已修 | **中**。K8s 的 player-locator ConfigMap 没有 `SceneManagerRpc`，`SceneManagerClient` 为空，`notifySceneManagerLeave` 每次都回「SceneManager client is not configured」，清理任务永远重试不成。于是 muduo-rpc-channel.md §8.3 写的兜底（断线时没送到 scene 的 ExitGame，由断线租约 → LeaseMonitor → `SceneManager.LeaveScene` 收口）在 K8s 上不成立。已在 `tools/scripts/k8s_deploy.ps1` 的 player-locator 模板补上（键按 zone 加后缀，`NonBlock: true`，Timeout 3000 镜像仓库 yaml） |

### 4.2 第三轮（2026-12-24）：按一次真实停机倒查，已改，未编译、未测试

#### 需求与证据

负责人的要求是「数据强一致、代码易懂、可水平扩展，查出的问题现在就改」。这一轮的起点是当天本机的一次真实停机：

- 18:10:56 etcd、Redis、Kafka、MySQL 四个容器同时停了，到 20:26 整台机器重启为止没有再起来，前后 2 小时 15 分。
- 全部 C++ 节点和 Go 服务都活着，没有一个退出。C++ 节点固定每 10 秒重试一次登记（gate 的日志里共 802 次），间隔不增长。
- Go 服务重新登记的间隔越来越长：10、11、12、14、17、25、40 秒，之后一直在 34～46 秒之间（guild、login、scene_manager、match 四份日志一致）。C++ 那边不增长、Go 这边增长，差别就在重连间隔（R21）。
- **没有恢复的证据**：依赖没有回来过。下面关于「恢复之后还要等多久」的数字来自读 grpc-go、etcd clientv3 和 go-zero 的源码，不是实测，§5 有对应的演练。

顺着「etcd 回来之后，多久能重新登录」往下读，又读到停机顺序和登记地址的问题。

#### 问题与修法

| 编号 | 严重度 | 场景 → 后果 | 修法 |
|---|---|---|---|
| R21 | 高 | grpc-go 断线后的重连间隔从 1 秒涨到 120 秒（加抖动 144 秒），go-zero 自带的 etcd 客户端也用这个缺省值、而且没有 keepalive。依赖停几分钟再回来，Go 这边最长还要两分多钟才去连，期间登录、存盘、组队全部当场失败。go-zero 的发现在名单变空时还会断开全部连接，把活着的服务之间的调用一起打断。本仓的 Java 网关调 login 也是这样：grpc-java 的缺省值同样是 1 秒翻到 120 秒 | 重连间隔封顶 5 秒，单次建连 5 秒：Go 的 `grpckeepalive.ReconnectOption`、etcd 客户端的 `etcdwatch`、C++ 的 `BackoffOptions.max` 三处同值。新包 `shared/grpcclient` 是 Go 建 gRPC 客户端的唯一入口，自己从 etcd 读名单；读不到或读到空名单时，已有的连接照用。Java 网关每 5 秒让断线的通道马上重连一次（`LoginRpcClient.reconnectBrokenChannels`，grpc-java 只给了这个口子，没有「间隔封顶」的开关） |
| R22 | 高 | Go 服务的地址键由 go-zero 登记：租约写死 10 秒，而它的 etcd 客户端断线之后最长要 144 秒才重新连上。etcd 停几分钟再起来，10 秒后全部服务的地址过期，最长空两分多钟才重新登记，期间按服务名找谁都找不到。它还在端口监听之前就写键。guild、login、player_locator 自己的 NodeInfo 登记也是先登记后监听 | 地址键改由 `shared/noderegistry` 写：与 NodeInfo 同一笔事务、同一个 60 秒租约，端口接受连接之后才写。重新登记的退避封顶从 30 秒降到 5 秒 |
| R23 | 高 | 停机顺序反了，每次滚动更新都会丢请求。guild、login、player_locator、scene_manager、client_rpc_router、content_guard 等 gRPC 停完才注销；chat、friend、trade、player_inbox、mail、rank、payment、data_service、db 还登记着就先关了准入。16 个服务里只有 match 原来就是对的。这段时间调用方一直选得中它，请求当场被拒 | 统一成「注销 → 1 秒 → 关准入、停 gRPC → 后台任务 → 连接池」（§1.6）。db 另外补上「等在途的存盘做完」，原来是关了准入就退出；它的优雅退出时限从 45 秒改成 60 秒 |
| R24 | 中 | 调用方一看到实例从 etcd 消失就断开连接（C++ 节点、路由服、match 的连接缓存）。R23 改对之后，对端恰恰是在注销之后才把手上的请求做完，这些应答全会丢 | 摘除之后只停止选它，在途调用等到结果再关（§1.5） |
| R25 | 高 | scene_manager、player_locator 在 K8s 上把 `0.0.0.0` 当成自己的地址写进 NodeInfo，scene 照着去找 scene_manager，连到的是自己。根因：「登记哪个 IP」的规则在十个服务里各抄了一份，这两个没抄到，而且没有任何报错 | 规则收成 `noderegistry.AdvertisedHost` 一份；登记时拒绝不可达的地址；两份清单补 `POD_IP`；部署契约测试扫描全部 Go 清单，漏了就红 |
| R26 | 中 | 单独重启 scene_manager 或 player_locator 时，login 的进场链一条可用连接都没有，当场失败；客户端的自动重连到这一步就结束，玩家回到选区界面，要再点一次 | 进场链的 `GetSession` 和 `EnterScene` 带 `grpc.WaitForReady(true)`：等到连上，或者到这次调用的截止时间（§1.2） |

R25 只影响 K8s：本机监听的是 127.0.0.1，调试 compose 原来给这两个服务单独写死了容器 IP，都不受影响，所以一直没有暴露。

同一轮还改了两处跟着发现方式走的东西：

- 冒烟门禁有两条「允许出现」的规则匹配的是 go-zero 发现的报错原文。换掉发现之后原文变了，不改规则冒烟会红（`tools/scripts/lib/smoke_gate.ps1`，对应的必红样例一起补）。
- GM 桥要求每个服务恰好登记一个地址。实例崩溃后原地重启时，旧登记还在、新登记已写，同一个地址会有两条，桥就起不来。改成「登记的地址只有这一个」（`deploy/gm-admin/rpc-bridge.py`）。

#### 设计分析

**分工**：

| 谁 | 只管什么 | 实现 |
|---|---|---|
| 登记方 | 「我在哪、我还在」。一个进程一份身份、一个租约；端口能接客才登记，停止接客之前先注销 | `shared/noderegistry` |
| 发现方 | 「有哪些实例」。只增减候选，不断开正在用的连接 | `shared/grpcclient`（Go 按服务名）、各 watcher（按 NodeInfo）、C++ `ServiceDiscoveryManager` |
| 连接 | 「这条连接还活不活」。半开 10 秒内断，断开最多隔 5 秒重连 | `shared/grpckeepalive`、C++ `muduo_grpc` |
| 调用方 | 「这一次调用怎么办」（§1.2） | 各服务 |

原来 go-zero 把前三件混在一起：名单空了就断连接，登记的租约比连接的探活还短。

**几个时间取值**：

| 值 | 理由 |
|---|---|
| 重连间隔封顶 5 秒 | 120 秒是给公网上大量客户端防打爆用的。集群内一个服务最多几百条连接，5 秒一次对端承受得起；玩家能感觉到的恢复时间主要就是它 |
| 单次建连 5 秒（缺省 20 秒） | 对端丢掉 SYN 时，一次建连要占满这个时间才轮到下一次，和重连间隔取同一个值才封得住 |
| 地址键跟 60 秒租约（原来 10 秒） | etcd 重启或换主的十几秒里地址不过期。代价：实例崩溃后，它的地址最多多留 60 秒；grpc 只往连得上的连接上发，多留一条死地址不影响调用 |
| 注销之后等 1 秒 | etcd 把「实例没了」推到各调用方通常几十毫秒。go-zero 自己的停机流程也固定是 1 秒，两种写法行为一致 |
| 一个客户端最多连 32 个实例 | 与 go-zero 相同。连接总数不随「客户端数 × 实例数」涨。每个进程按自己的随机种子取固定的一批，名单变动时已取中的基本不变，不用整批换连接 |
| match 的摘除宽限 30 秒、路由服两倍转发期限 | 都比这条连接上一次调用的最长期限长 |

**水平扩展**：登记、发现、连接都是每个进程各管各的，不需要跨实例协调，加减副本不用改代码。需要分工的后台任务（扫描分片）照旧由 `shared/workshard` 按成员表算，成员表里没有自己就一片也不领。

#### 思想分析

- **两头对称的规矩只记一句**：登记着的时候，端口必须接得了客。启动时先监听后登记、停机时先注销后停，都从这一句推出来，以后遇到新的中间步骤（比如关准入）也能判断该放在哪一边。
- **消失是「别再来了」，不是「都作废」**。注销和崩溃在 etcd 里看起来一样，发现方分不清，所以按较轻的那种处理：不再选它；至于在途的调用，对端真死了，连接断开或者截止时间会给出结局。
- **同一条规则抄十份，一定有几份是错的，而且不会报错**（R25、R22 的「先监听后登记」都是这样漏的）。能收成一个函数就收；收不成的，用扫全仓的测试守：`usage_guard_test.go`、`TestEtcdClientsUseWithFailover`、「每个常驻 Go 服务的清单都注入 POD_IP」。
- **库的缺省值是给别人的场景定的**。接一个库的时候，把「断开之后多久重连、多久发现对端死了、租约多长、停机时先停什么」四件事都查一遍，写进注释。

#### 漏洞分析（改完之后还剩什么）

| 情形 | 会怎样 | 为什么接受 |
|---|---|---|
| 实例崩溃（不是停机） | 它的地址最多多留 60 秒，跨机整机消失时一次调用最多等 10 秒才发现连接已死 | 连接断开之后不再选它。再缩短要么让正常的 etcd 抖动误摘实例，要么要额外的主动探活 |
| 注销之后 1 秒内调用方还没看到（watch 恰好断开、正在重连） | 这个调用方会再选中它，请求当场失败一次 | watch 断开后 2 秒重读。要做到零失败只能等全部调用方确认，得维护一份「谁在看我」的名单，不值得 |
| etcd 完全停着、同时有实例崩溃 | 名单不更新，但连接断了就不会再选它 | 这正是「发现」和「连接」分开的好处 |
| etcd 停着时启动一个新进程 | 等待后退出，由编排重启 | 身份类硬依赖（§1.6） |
| 请求已经发给 scene_manager，它这时崩溃 | 玩家收到一次进场失败，要再点一次 | 结局未知。当成临时错误重发也没用：60 秒内同一个请求号会被去重挡住 |
| etcd 停了几分钟再回来，本仓的 Java 网关 | jetcd 用的也是 grpc-java 的缺省间隔，网关最多晚两分多钟才重新读到 etcd。期间照用上一次的 login 路由，玩家照常登录；区服列表不显示负载，新扩出来的 login 晚两分钟接到流量 | jetcd 0.8.5 没有开放重连间隔，也不把通道给出来。要改只能在连续失败之后重建客户端，所有用它的类都得跟着改，换来的只是列表上早两分钟显示负载 |
| 旧镜像配新生成的调试配置 | scene_manager、player_locator 会登记 `0.0.0.0` | 只在调试 compose 里出现；配置和镜像要一起更新（重建脚本 `tools/scripts/rebuild_all_docker_debug.py` 本来就是一起做的） |

#### 没采用的方案

| 方案 | 不用的原因 |
|---|---|
| 改大 go-zero 的 `discov.TimeToLive` | 只解决租约短，解决不了它的 etcd 客户端没有 keepalive、重连间隔 120 秒、监听之前就登记 |
| 启动时改写 grpc 的 `backoff.DefaultConfig`，或用 `go:linkname` 改 go-zero 的内部变量 | 靠包初始化顺序或者未导出的符号，升级一次库就悄悄失效 |
| fork 一份 go-zero | 要一直跟上游合并，而要改的只有登记和发现这两小块 |
| 另写一个登记器，自己一个租约 | 一个进程两份身份、两个租约，就会有「NodeInfo 在、地址不在」的中间状态 |
| 换成 K8s Service 域名 | 按连接均衡，长连接会一直落在同一个副本上；本机和调试 compose 没有它，要维护两套 |
| 把 Go 客户端改成读 NodeInfo 那批键 | 键的格式变了，配置、运维脚本、GM 工具都要改，新旧版本不能混跑 |
| 发现方自己探活（拨一下端口再放进名单） | grpc 的均衡器已经只用连得上的连接，再探一遍是重复 |
| 注销放进 `KeepAlive()` 里统一挂钩 | 看不出停机顺序，而顺序正是最容易错的地方；每个 main 写一行 `proc.AddWrapUpListener(...)` 更清楚 |
| 先停 gRPC、停完再注销，靠调用方重试 | 非幂等的调用不能重试（§1.2），而且每次滚动更新都会有一批失败 |
| 注销后的 1 秒靠 K8s 的 preStop | preStop 在收到停机信号之前跑，那时进程还登记着，等多久都没用 |
| 给登录服的全部客户端开 `WaitForReady` | 创建角色靠 `Unavailable` 判断「确定没执行」来做补偿；分配网关那次尽力而为的查询会白等 4 秒 |
| 登录服把 `Unavailable` 当临时错误重发 | 对端处理到一半崩溃时，重发会撞上 60 秒的去重占位，玩家等满 25 秒还是失败 |
| 登录服等依赖都起来再登记 | 只管得了冷启动，管不了运行中单独重启一个依赖 |
| 票据已被接受之后客户端再自动重试 | 登录的等待只放在服务端一处，两边都重试会成倍放大（§1.3） |
| 给 Java 网关调 login 也开 `WaitForReady` | 网关一个请求占一条 Tomcat 线程。login 停着时大家一起等满 3 秒，每秒六七十个登录就占满缺省的 200 条线程，连区服列表都打不开；当场失败、让玩家重试反而稳 |
| 降低 muduo `Connector` 的 30 秒重连上限、C++ 单次建连 20 秒 | 前者是第三方库的常量，节点链路自己有 0.5～8 秒的退避，走不到它；后者只影响对端丢 SYN 的情形，C++ 对端的地址来自 etcd、Pod 没了就摘除 |

#### 步骤分析与执行步骤

代码的改动顺序：重连间隔 → `grpcclient` 与 30 处调用点 → `noderegistry` 写地址键 → 16 个服务的登记与停机 → C++ 和路由服、match 的摘除语义 → 清单、契约测试、冒烟规则、GM 桥 → login 等待 → Java 网关的重连。

交 Gemini 执行，每一步失败就停下来保留首个错误：

1. `go/` 下全部模块 `go build ./...`、`go vet ./...`、`go test ./... -count=1`。重点看 `shared/grpcclient`、`shared/noderegistry`、`shared/etcdwatch`、`shared/grpckeepalive`、`client_rpc_router/internal/discovery`、`match/internal/discovery`、`db`、`login/internal/logic/clientplayerlogin`、`player_locator/internal/logic`。
2. 起一个 etcd，跑带集成标签的用例：`shared/noderegistry`、`guild/internal/node`。
3. 编译 C++ 三个节点和全部单测，跑 `rpc_controller_test`（新增 `ReleasedChannelDeliversInFlightRepliesThenCloses`、`ReleasedIdleChannelClosesImmediately`）、`muduo_grpc_test`。
4. `pwsh -NoProfile -File tools/scripts/tests/k8s_deploy_contract.tests.ps1`、`smoke_gate.tests.ps1`；`python tools/scripts/tests/rebuild_all_docker_debug_test.py`、`gm_rpc_startup_test.py`。
5. `java/` 下 `mvn -B -pl gateway_node -am test`，新增 `LoginRpcClientRetryTest.reconnectBrokenChannelsSkipsTheRemainingBackoff`。
6. 调试镜像与配置一起重建，再冒烟；有 GM 桥部署凭据的机器重新部署一次桥。
7. §5 里标 R21～R26 的演练。

## 5. 演练清单（尚未执行）

按 [AGENTS.md](../../AGENTS.md) §10.1 交给 Gemini 在隔离环境执行；每条都要记录 Redis、TiDB、etcd 的版本与拓扑。

| 场景 | 应观察的结果 | 对应 |
|---|---|---|
| 三成员 etcd，把 scene_manager 当前所连的成员与 leader 隔离 60s（iptables），期间杀掉一个 scene | 修复前：LoadReporter 看不到 DELETE；修复后：数秒内流报错、重新同步、判死 | R1 |
| TiDB 滚动重启（或 `KILL` 掉所有空闲连接）后，立即发一批 guild / trade 写 | 修复前：每个池的首批调用失败，Hold 计数上涨；修复后：零失败、零 Hold | R2 |
| 先起 login，30s 后再起 player_locator 和 scene_manager | login 不退出，依赖起来后正常服务 | R5 |
| 持续竞选和续期的同时，让 Redis 主从切换（Sentinel 或手动 failover） | 记录双领导窗口和无领导窗口 | R7、R8 |
| scene 启动时让 `redis.<namespace>` 解析失败 10s，再恢复 | 修复后：进程退出、由编排重启，或者恢复后连上 | R9 |
| Agones sidecar 推迟 2 分钟就绪 | 实例最终变成 Ready | R10 |
| 往对局结果 topic 投一条坏消息 | 保留原位点，不评分、不提交后续消息；单轮处理不重试，日志和指标记录错误，提交停滞告警触发，人工在保留期内保全并核对原件 | R11 |
| 断开 etcd，持续时间超过 StaleAfter | killswitch 规则按设计作废 | R12 |
| Kafka 全停 6 分钟，期间产生交易流水 | 修复前记录丢失条数；修复后确认恢复后补齐 | R13 |
| gate↔scene 网络断开 20s 后恢复 | 15–16s 内判死，然后重连、握手、Ready；不触发任何业务补发 | 节点链路 |
| 单实例 Redis 重启 | C++ 在 3s 内重连，AUTH 成功后才放行业务；在途命令只收到一次空应答 | §3.1 |
| 停掉 etcd 至少 10 分钟再启动，从启动那一刻计时 | 服务之间的调用一直正常（已有连接照用）；etcd 回来后 20 秒内全部服务重新登记，登录成功。修复前最长两分多钟 | R21、R22 |
| 停掉 etcd 30 秒再启动 | 全程能登录，没有一个服务的地址键消失 | R22 |
| 持续登录、进出场景的同时，逐个滚动重启 guild、client_rpc_router、db、data_service、friend | 没有一个请求因为重启失败；日志里先出现注销，再出现停止接客 | R23、R24 |
| 杀掉一个 Go 服务进程，5 秒内在同一地址重新起来 | 地址键短时间内有两条，值相同；调用方 5 秒内恢复，不需要重启 | R21、R22 |
| K8s（kind 即可）起全套，`etcdctl get --prefix scenemanagerservice.rpc/`、`playerlocator.rpc/` | 值是 Pod 的 IP，没有 `0.0.0.0` | R25 |
| 玩家点进入游戏的同时，单独重启 scene_manager；再单独重启 player_locator | 玩家多等几秒后进场，不出现「进场失败」 | R26 |

## 6. 相关文档

- [muduo-rpc-channel.md](muduo-rpc-channel.md) §6、§8.3、§21：节点链路的断连、握手与心跳
- [grpc-muduo-transport.md](grpc-muduo-transport.md)：C++ 的 gRPC 与 etcd 传输
- [redis-async-client-retry-fix.md](redis-async-client-retry-fix.md)：C++ Redis 的连接生命周期。其中 `MessageAsyncClient` 各节描述的代码已在 10-30 随 `fc504300b` 删除，只作历史参考
- [horizontal-scale-logical-db.md](horizontal-scale-logical-db.md)：`authoritysql` 守卫、写者闸门、排空证明
- [data-consistency-guarantee-map-20261020.md](data-consistency-guarantee-map-20261020.md) §6：etcd 失联期间的补存取舍
- [disconnect-reconnect-audit-20261020.md](disconnect-reconnect-audit-20261020.md)、[player-connection-lost-hold.md](player-connection-lost-hold.md)：玩家客户端的断线重连

## 7. Java 版现状（独立仓库 `xuanming-server-mmo`）

> 核对范围：2026-11-06，Java 仓 `D:\luyuan\xuanming-server-mmo`〔2026-12-08 更正：即 `luyuan-java/xuanming-server-mmo`（AGENTS §9 按 GitHub 地址定位，不写死盘符）〕，HEAD `173dec41`，工作区里只有他人未提交的 `PARITY.md` 改动。只读静态核对。Redisson 3.50.0、Druid 1.2.28 的库缺省值，是按本机 Maven 缓存里的 jar 反汇编核对的。没有编译，也没有跑断网、重启或切主演练。
>
> 路径写法：路径相对 Java 仓根目录，`src/main/java/com/game/` 一段写成 `…/`；行号按当天工作区。
>
> 注意：§0、§3.3 里的「Java」指本仓的 `java/gateway_node`（Lettuce、Hikari、jetcd、grpc-java），与本节的 Java 版服务器不是同一套代码。

### 7.1 结论

- **依赖面和 C++ / Go 版不同**：
  - Java 版不连 etcd。注册发现、节点号租约、选主锁、热关停规则都放在 Redis 上；
  - 服务间 RPC 是 Dubbo 3.3.6 的 Triple 协议，不用 gRPC；
  - Nacos 只在 `nacos` profile 下做 Dubbo 注册中心（`docs/design/architecture.md:1284-1307`）。
- **大部分条目合规**：
  - 节点号与选主租约按单调时钟，在 TTL 的 2/3 处自停；
  - 没有 watch，也就没有 watch 静默停住的问题；
  - 共用依赖不进 readiness；
  - 没有「重连成功后做业务」的钩子；
  - 改状态的 RPC 不让 Dubbo 重发；Redis 的客户端写路径按次关掉驱动重发。
- **缺口 5 个**：中 3 个（J1、J2、J5），低 2 个（J3、J4）。都不会写坏权威数据，影响的是依赖重启后的可用性：
  - J1：后端重启后约 60s 不可用；
  - J2：数据库重启后，每个连接池成批报「结局未知」；
  - J5：链路一断，就踢掉其上全部玩家。

  登记情况（都在 Java 仓 `PARITY.md`）：
  - J1～J3 登记为「Java 待做」（2026-11-06「依赖断线与重连核对」）；
  - J4 的口径负责人 11-06 已定为「保留位点并告警」，Java 现有行为与之一致，剩下的核对并入同日「Match 损坏结果与原件冲突保留位点（Java 待核对）」；
  - J5 在 11-05「节点链路恢复与业务状态解耦（Java 范围核对）」里登记过。

### 7.2 各依赖

| 依赖 | 库与建连位置 | 重连与退避 | 启动时不可用 |
|---|---|---|---|
| Redis | Redisson 3.50.0 单机。各进程共用一个懒建的客户端（`game-discovery/…/discovery/RedisAutoConfiguration.java:29-58`）；login 另为 Sa-Token 建一个，超时与业务 Redis 同口径（`game-login/…/login/LoginConfiguration.java:217-230`） | 都是库缺省，项目没有覆盖：<br>• 库内看门狗重连，100ms→10s 等抖动退避；<br>• 每 30s PING 一次，命令连接和订阅连接都装；<br>• 每 5s 重新解析一次主机名 | 常驻依赖 Redis 的进程在启动装配时就连，连不上就拒启；game-data 经 `ObjectProvider` 取用，不挡启动（`RedisAutoConfiguration.java:17-21`） |
| MySQL / TiDB | Druid 1.2.28 + mysql-connector-j。所有 DataSource 都在初始化之前装上 `DruidAuthorityDriver`（`game-discovery/…/discovery/sql/AuthorityDataSourcePolicy.java:38-52`） | • 由池换掉坏连接；借出时只校验闲置满 60s 的连接（Druid 缺省 `testWhileIdle`）；<br>• 每条新物理连接都重放 TiDB 强会话变量并核验（`DruidAuthorityDriver.java:18-29`、`StrongTiDbConnectionPolicy.java:17-20`）；<br>• 各服务的 JDBC URL 都带超时：建连 2～3s，读写 4～30s（例如 `game-login/src/main/resources/application.yaml:23`；game-chat 写在 Druid 属性里） | 启动期取一条连接核对库名，连不上就拒启（`game-discovery/…/discovery/namespace/NamespaceDatabaseVerifier.java:25-26`） |
| 节点目录、节点号、选主、热关停 | 全在 Redis：<br>• 节点目录 `NodeDirectory`：RMapCache，每 5s 发布、TTL 15s；<br>• 节点号租约 `NodeIdLease`；<br>• 选主锁：`WorldLeaderLock`、收件箱 `LeaderLease`、gateway 排队放行的 `RLock`；<br>• 热关停：`RedisKillSwitchSync` | 读方按需拉取，续期按 TTL/3 周期执行，没有长连接维护的视图 | 拿不到节点号就启动失败（`NodeIdLease.java:142`） |
| Kafka | kafka-clients 3.9.2。<br>• 生产：scene 的审计流水与快照（`game-scene/…/scene/audit/AuditPipeline.java:107-115`）、battle 的对局结果（`game-battle/…/battle/port/kafka/KafkaBattleResultSink.java:195-202`）；<br>• 消费：game-data 审计、match 评分、guild 历练 | • 由库重连；<br>• 消费循环遇可恢复故障时暂停分区，1s→30s 退避；<br>• 循环异常退出时，监督线程隔 5s 换一个新消费者（`game-match/…/match/rating/BattleResultIngest.java:55-61`） | 不拦启动：生产者在 topic 核对通过之前，把记录写进兜底日志；消费者后台每 30s 再核一次（`AuditPipeline.java:133-135`、`BattleResultIngest.java:214-227`、`docs/design/architecture.md:1364`） |
| 服务间 RPC | Dubbo 3.3.6 Triple，两类客户端：<br>• Spring 注入的 `@DubboReference`，例如 gate 的 9 个后端引用；<br>• 按节点直连的 `NodeRpcClients` 与 `SceneAssetOpClients` | • 直连客户端把重连间隔和空闲心跳都压到 1s（`game-api/…/api/rpc/NodeRpcClients.java:46-47`、`:203-227`）；<br>• 其余引用用库缺省：断线 1s 后重连一次，落空就要再等 60s；心跳 60s，判死 180s（J1） | 引用都是 `check = false`：对端不在也照常启动，不会出现冷启动连锁退出（`game-gate/src/main/resources/application.yaml:102-105`） |
| 节点链路 gate→scene | Netty。gate 侧：`game-gate/…/gate/link/SceneLinkManager.java`、`NettyLinkConnector.java`；scene 侧：`game-scene/…/scene/link/` | • 按需建链：有帧要发、又没有链路时才建；每个 scene 节点同时只有一条在建；<br>• 握手 5s；心跳 5s，读空闲 15s 判死（`SceneLink.java:191-216`、`:318-333`）；<br>• 建链失败后没有退避（J3） | 不涉及 |

### 7.3 逐条核对（§1.10）

**1. 在途调用的结局**

- **Redis**：
  - 命令响应超时（2s）后，库会隔 200ms 把已写出的命令原样重发一次；
  - INCR、SETNX、LPUSH 这类命令在库的不重发名单里，EVAL 不在（Redisson 的 `RedisExecutor.isResendAllowed` 与 `RedisCommands.NO_RETRY_COMMANDS`）；
  - 项目据此约定：可变的 Lua 必须能被重放（`docs/design/architecture.md:1329-1333`）。
- **MySQL / TiDB**：
  - `AuthorityConnection` 遇到连接类错误（SQLState 08xxx 等）或 COMMIT 出错时，一律中止这条物理连接，抛「结局未知」08007，要求调用方按原业务键复查（`game-common/…/common/sql/AuthorityConnection.java:119`、`:121-131`、`:145-157`）；
  - 这样一来，显式事务里 COMMIT 之前的失败也被算成了未知（J2）。
- **Kafka 生产**：
  - 幂等生产者，acks=all，库内重试到 `delivery.timeout.ms`（120s）；
  - 没被确认的记录逐条写进兜底日志，之后用 `AuditFallbackReplay` 工具补发（`AuditPipeline.java:47-49`）；
  - 不会静默丢失，但补发要人工执行。
- **Dubbo**：调用失败或超时直接以异常结束，gate 回带请求 id 的信封 1003。
- **节点链路**：两类结局分得清：
  - 只进了待发队列、没写出去的进场帧，判「确定没送到」，由会话在预算内补发；
  - 一旦调用过 `write`，这一帧就失去补发资格（`game-gate/…/gate/link/SceneLinkListener.java:42-43`、`SceneLink.java:136-169`）。

**2. 重试只有一层**

- **Redis**：
  - 全局句柄 `retryAttempts = 1`，靠脚本自己识别重放：选主与租约脚本都是「已是本令牌就续期」（`game-discovery/…/discovery/world/RedissonWorldChannelStore.java:103-113`）；匹配票据脚本逐段写明了重放语义（`game-match/…/match/ticket/TicketScripts.java:18-21`）；
  - 客户端请求路径上的计数写按次关掉重发：好友申请配额、聊天限速与写历史都用 `retryAttempts(0)`（`game-friend/…/friend/quota/FriendRequestQuota.java:84-120`、`game-chat/…/chat/store/RedissonChatStore.java:32-41`）；
  - 例外是帮会申请配额：它仍走带重发的句柄，注释写明重放可能多计一次（`game-guild/…/guild/quota/GuildApplyQuota.java:26`）。这是防刷用的 fail-open 背压，影响可以接受。
- **Dubbo**：
  - 改状态的方法都设了 `retries = 0`；
  - gate 的后端引用只对 `handle` 关了重试。`sessionClosed`、`abandonEnter` 保留 Dubbo 缺省的 2 次重试，这两个方法在接口上注明了幂等（`game-gate/…/gate/GateConfiguration.java:100-106`、`game-api/…/api/ClientMessageService.java:38-46`）。
- **SQL**：
  - `AuthorityJdbc`（mail、rank 用）只在 COMMIT 之前对 1213、1205、9007 整笔重试，最多 3 次，受截止约束；COMMIT 结局未知时抛给调用方（`game-discovery/…/discovery/sql/AuthorityJdbc.java:29-53`）；
  - 其余服务各有一份错误分类（如 `GuildSqlErrors`、`RatingSqlErrors`），没有统一封装。这一点与 Go 版现状相同。
- **节点链路**：进场补发是会话级重试，250ms→2s，最多 16 次，预算 20s，没有抖动（`game-gate/…/gate/session/PendingSceneEntry.java:10-40`）。

**3. 截止时间**

- Redis：单条命令最坏阻塞约 4.2s，低于客户端的 5s（`game-discovery/…/discovery/RedisProperties.java:13-16`）。
- SQL：每次借连接，都按剩余预算收紧网络超时和语句超时（`AuthorityJdbc.java:34`、`:62`）。
- Dubbo：gate 调后端 5s；其他引用逐个配置，多为 2～3s。

**4. 持有类状态**

- **节点号租约**（`game-discovery/…/discovery/NodeIdLease.java`）：
  - 有效的条件：未丢失，且距最近一次成功续期不足 TTL 的 2/3。时刻按单调时钟，取命令发出之前的读数（`:28-34`、`:183-186`）；
  - 续不上约时自动挂起。原号空出来就复占，而且必须先领到新代次才恢复；发现被别人占了就永久失效（`:190-255`）；
  - 发号方每次发号前都检查租约是否有效（`LeaseGatedSnowflake`，覆盖 login、team、trade、match、scene-manager 与 scene 的 GUID）。
- **失租后的动作**：
  - gate：停止接客，不再新建链路，关闭全部会话（`game-gate/…/gate/GateNode.java:337-341`）；
  - scene：身份挂起时，暂停发布目录、停止接收进场（`game-scene/…/scene/SceneNode.java:1192-1198`）；
  - battle：关准入闸，进程不退出；
  - match：健康检查报 DOWN，由编排重启（`docs/design/architecture.md:1293`、`:1362`）。
- **选主锁**：
  - 频道计划领导锁、收件箱维护锁的有效期判法同上；写入脚本还会再核一次令牌（`game-discovery/…/discovery/world/WorldLeaderLock.java:13-21`、`game-inbox/…/inbox/maintenance/InboxMaintenance.java:156`）；
  - gateway 排队放行用 Redisson 的 `RLock` 加看门狗，每拍先远程确认仍持有，再干活（`game-gateway/…/gateway/queue/QueueDispatcherRunner.java:44-49`）。
- **玩家归属**：租约在 SQL 里。库不可达时，这个节点继续服务内存里的玩家；写回带 `owner_epoch` 围栏；被接管的实例要等续约恢复后才移除（`game-scene/…/scene/ownership/OwnerLeaseRenewer.java:18-27`）。这与 §1.4 的第二种情况一致。
- **残余**：
  - 租约和选主锁都放在单机 Redis 上（AOF everysec）。Redis 崩溃丢掉最后约 1s 的写时，可能出现两个持有者；
  - 永久 ID 的唯一性不靠这个租约保证，见 Java 仓 `PARITY.md` 2026-11-05「永久 ID 发号」；
  - 上主从之前要做的事，列在 `docs/design/architecture.md:1343-1347`。

**5. 订阅与 watch**

- **没有 watch**：节点目录、gate 目录都是每次现读，视图最多滞后一个 TTL（15s）；读方把连接失败当成不可用。
- **Redis Pub/Sub 共四类**：gate 推送、归属夺权通知、产出封禁变更、观战帧。Redisson 断线后会自动重新订阅。断线期间丢掉的消息，各有兜底：
  - gate 推送明确是至多一次，由客户端拉取兜底（`game-discovery/…/discovery/presence/PlayerPushes.java:29-30`）；
  - 夺权通知丢了，由周期续约发现归属已失（`OwnerLeaseRenewer.java:104-118`）；
  - 产出封禁变更丢了，由周期全量刷新补上（`game-scene/…/scene/gainblock/GainBlockSync.java:63-72`）。
- **热关停**：每秒全量读一次 Redis 哈希。只有读成功才刷新快照时间，失联超过 60s 快照作废、整体放行（`game-common/…/common/killswitch/KillSwitch.java:20`、`:111-115`）。本仓 R12 的问题在这里不存在。
- Nacos 客户端的断线重连与重新订阅，这次没有核（见 §7.5 待确认）。

**6. 重连后的业务钩子：没有**

- 没有 Redisson 连接监听器，也没有 Dubbo 状态监听器。
- 节点链路握手成功后，只发出排队中的帧、启动心跳（`SceneLink.java:290-316`），与 11-05 那次 Java 范围核对的结论相同。
- scene 节点号身份恢复时，会触发一次频道计划重拉，拉完才恢复接客（`SceneNode.java:1200-1205`）。这属于身份层的置就绪：频道计划本来就按周期拉取。
- 要注意的是断开那一侧：链路一断，gate 就关掉其上的全部会话，scene 把这些玩家移出并写回（`game-gate/…/gate/session/ClientDispatcher.java:1432`、`game-scene/…/scene/link/SceneLinkService.java:57-63`）。这等于把「链路断了」当成「对端实例没了」，与 §1.1「实例是否消失只看权威发现」不一致（J5）。

**7. 启动时依赖不可用**

- Redis、MySQL、节点号：拿不到就拒启；
- Kafka、Dubbo 对端：不在也照常启动。

每种依赖只有一种写法，与 §1.6 一致。Nacos 不可用时 Dubbo 注册的启动行为，这次没有核。

**8. 地址与探针**

- **地址能重新解析**：Redisson 每 5s 重新解析主机名；节点链路每次建链都重查目录；JDBC 每条新连接各自解析。本仓 R9 的问题在这里不存在。
- **探针**：
  - 编排的健康检查走 `/actuator/health/readiness`，里面只有 `readinessState`，scene 另加本实例的 `sceneIdentity`；共用依赖不进 readiness（`game-scene/src/main/resources/application.yaml:59-63`、`deploy/compose/stack.yaml:72`）；
  - Java 仓目前没有 K8s 清单。

### 7.4 缺口与修法

| 编号 | 严重度 | 位置 | 场景 → 后果 | 修法 |
|---|---|---|---|---|
| J1 | 中 · 已复核 | 除 `NodeRpcClients`、`SceneAssetOpClients` 外的全部 Dubbo 引用：<br>• gate 的 9 个后端；<br>• gateway→login、login→scene-manager、team→match、battle→match、guild→match、rank→mail、trade→login、match→inbox、scene→scene-manager、game-data→guild。<br>例如 `game-gate/…/gate/GateConfiguration.java:105-106`、`game-battle/…/battle/BattleConfiguration.java:283` | ① 后端重启：Triple 客户端断线 1s 后重连一次，那一次落空就要等 60s（`dubbo.application.least-reconnect-duration` 的缺省值）。后端回来之后约一分钟内，gate 对它的号仍回信封 1003，211 回 4030。<br>② 后端主机掉电、留下半开连接：心跳 60s、判死 180s，最长约 4 分钟里，每次调用都要耗满超时才失败。<br>机制见 `game-api/…/api/asset/SceneAssetOpClients.java:52-66`。Java 设计文档把它记为遗留，调参待定（`docs/design/architecture.md:1357-1361`） | • 统一给消费端配与 `NodeRpcClients.reconnectParameters()` 相同的一组参数（重连间隔与空闲心跳）；<br>• 取值要权衡：1s 的代价是空闲连接每秒一次 PING，也可以取与节点链路同档的 5s（判死约 15s）；<br>• 改完后，把钉住现状的 `BackendReconnectTest` 改成钉新值 |
| J2 | 中 · 已复核 | `game-common/…/common/sql/AuthorityConnection.java:119`、`:130`、`:152-157`；Druid 的借出校验（各服务 `application.yaml` 里的 `test-while-idle`，阈值用缺省的 60s） | TiDB 滚动重启或切主之后：<br>① 60s 内用过的空闲连接，借出时不校验，首次往返就报连接错误（08S01）；<br>② 守卫把它判成「结局未知」08007。可这时事务还没有 COMMIT，库会回滚，实际是「确定没执行」；<br>③ 业务因此不能透明重试，调用方只能按结局未知处理，客户端多半收到 1003，要带原键重发。<br>每个池最多 `max-active` 条连接，各失败一次。COMMIT 返回「已回滚」的码，同样被判成未知。<br>这与本仓 R6 是同一处设计，但 Java 没有 Hold，不会卡住排空 | • 显式事务里 COMMIT 之前的连接错误，改判「事务已中止」，用一个区别于 08007 的状态码，让调用方能在预算内整笔重试；<br>• COMMIT 的错误，只对文档注明「已回滚」的码判确定，其余仍判未知；<br>• 把 Druid 的 `time-between-eviction-runs-millis` 调到秒级（借出时闲置超过它就校验），或者开 `test-on-borrow`。<br>需要守卫作者评审，与 R6 两版一起定 |
| J3 | 低 · 已复核 | `game-gate/…/gate/link/SceneLinkManager.java:184-203`、`SceneLink.java:335-380` | 链路建立失败（连接被拒、握手被拒或超时）时，只把这条链路摘掉；下一帧一到，就立刻建新的一代。<br>链路层没有冷却，重连节奏全看业务发帧：scene 刚死、目录条目还在的 15s 里，或者握手一直被拒时，每个进场帧都会触发一次建连。<br>会话级补发也没有抖动 | • 每个 scene 节点建链失败后进入冷却：0.5s 起翻倍，8s 封顶，加抖动（同 C++ `muduo-rpc-channel.md` §8.3）；<br>• 冷却期间 `send` 直接回 0，进场按「暂时不可用」走会话补发；<br>• `PendingSceneEntry` 的退避也加上抖动 |
| J4 | 低 · 已复核，口径已定 | `game-match/…/match/rating/BattleResultConsumer.java:30-34`、`:266-270`；开关 `game.match.global.enabled` 缺省关闭（`RatingConfiguration.java:148`） | 开启 global 模式后，遇到解不出的结果，或者被库按数据错误拒绝的结果（SQLState 22 / 23），都会保留原位点原地重试，这个分区后续的评分全部停住。<br>负责人 2026-11-06 已确认这就是要的口径：保留位点并告警，等人工处置，不跳过，也不写毒丸表（§4.1 R11，契约见 `cross-zone-matchmaking.md` §13.4）。所以 §2「坏消息记录后跳过」不适用于全球对局结果。<br>global 关闭（当前缺省）时走旧兼容模式，跳过并提交 | 停住的行为不用改。剩下的事并入 Java 仓 `PARITY.md` 2026-11-06「Match 损坏结果与原件冲突保留位点（Java 待核对）」：<br>• 永久错误在单轮处理里不做无效重试；<br>• 核对错误日志、指标和提交停滞告警；<br>• 补用例：解码失败、同局原件冲突都不评分、不推进位点，重放成功后只入账一次；<br>• 旧兼容模式不能成为全球生产语义 |
| J5 | 中 · 已复核、已登记 | gate：`ClientDispatcher.java:1432`；scene：`SceneLinkService.java:57-63`、`NodeLinkHandler.java:194-201` | 链路一断（对端读不动、15s 收不到帧、TCP 被重置），gate 就关掉其上全部会话，scene 把这些玩家移出并写回。<br>结果是一次网络抖动，就让这个 gate 在这个 scene 上的玩家全部掉线 | 按 C++ 版的做法：短暂断链时保留内存状态，恢复后只换通信绑定；实例是否消失，只看节点目录或租约。<br>Java 仓 `PARITY.md` 2026-11-05「节点链路恢复与业务状态解耦（Java 范围核对）」已登记，本次不重复登记 |

11-05 登记的「节点握手双向身份核对与失败退避（Java 待做）」第 2 项，这次一并核过：

- **旧连接顶替回推通道：不适用**。
  - gate 每个 scene 节点只有一条当前链路；握手回包要与目录里的实例和代次一致，不一致就断开（`SceneLink.java:262-289`）；
  - scene 按 gate 节点号租约的代次拒绝旧 gate（`game-scene/…/scene/link/GateLinks.java:79-90`）；
  - scene 原地重启后，指向旧实例的链路随旧进程一起断开，不会连到新进程上去顶替。
- **握手失败后的退避：确有缺口**，就是 J3。

### 7.5 已知残余与待确认

**已知残余**（有意取舍，不算缺口）

- Redisson 全局句柄会重发已写出的 EVAL。可变脚本能不能被重放，靠每个脚本自己证明。本次抽查的 6 处都处理了，但没有机械守卫保证新脚本也这样写。
- gate 推送是至多一次；审计兜底日志要人工跑工具补发。
- 玩家归属租约过期之后，节点仍服务内存里的玩家，靠 `owner_epoch` 围栏保证只丢进度、不覆盖。

**待确认**

- Nacos 2.x 客户端断线后的重连与重新订阅；Nacos 不可用时 Dubbo 注册的启动行为（`dubbo.registry.check`）。
- Redis、Dubbo 的连接状态有没有指标（§1.8）。节点链路已有建链与断链的事件指标（`GateMetrics.linkEvent`）。

### 7.6 演练清单（尚未执行，按 Java 仓 AGENTS.md 执行）

| 场景 | 应观察的结果 | 对应 |
|---|---|---|
| 运行中重启 game-friend，等它重新监听后，立刻发好友请求 | 修复前：约 60s 内回 1003；修复后：按新的重连间隔恢复 | J1 |
| TiDB 滚动重启后，立即发一批帮会与邮件写 | 修复前：每个池的首批调用报结局未知；修复后：零失败 | J2 |
| scene 端口拒绝连接，或握手一直被拒时，持续登录进这个 scene | 记录建连频率；修复后受冷却限制 | J3 |
| 开启 global 模式后，往对局结果 topic 投一条坏消息 | 按负责人 2026-11-06 确认口径：保留位点并告警，等待人工处置；单轮处理不做永久错误的无效重试。Java 对齐情况仍待验证，见主仓 §4.1 R11 与 Java PARITY 待做 | J4 |
| gate↔scene 断网 20s 后恢复 | 修复前：其上玩家全部掉线；修复后：会话保留 | J5 |
