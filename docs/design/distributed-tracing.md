# 分布式日志关联与链路追踪（todo.md #152）

> **状态：** 2026-11-06 按代码现状重写，取代 2026-05-14 版的分片计划（那一版只落了 W3C 原语和线程局部上下文）。**阶段一第 1 批（§5.7、§4.1、§5.1）2026-11-06 已落码，11-08 Codex 全量运行 rpc_controller_test 时本批 20 条用例全部通过（证据 `build/verification/naming-audit-20261108/cpp-tests/rpc_controller_test/`）；第 2 批（§5.2）2026-11-10 已落码，未编译、未测试，待 Gemini 验证；第 3 批（§5.5、§5.6，外加 `ScopedRoot` 与 `Bind`）2026-11-10 已落码，未编译、未测试，待 Gemini 验证；第 4 批（§5.3、§5.5 路由 lane、§6.2 第 1 项）2026-11-10 已落码，未编译、未测试，待 Gemini 验证；第 5 批（§5.4、§6.2 的 Kafka 载体与第 2 项）2026-11-11 已落码，未编译、未测试，待 Gemini 验证；第 4、5 批留下的补尾（client_rpc_router 拨号、scene_manager 玩家拦截器、login 发 gate 的命令、mail / match / guild / chat 的生产消费点、几处不继承请求 ctx 的发送）2026-11-11 全部接完，未编译（§6.2）；第 6 批（§7，gateway_node）2026-11-11 已落码，未编译、未测试，待 Gemini 验证（config_node 与商城 2026-11-12 补上）；第 7 批（§9.1 本地 Alloy、§9.3 看板与文档）2026-11-11 已改完配置，没有试跑，待 Gemini 校验与冒烟。同日又清掉了原先留到以后的几项：C++ 控制面命令与 gRPC 服务端两个统一入口装玩家上下文（§5.5）、高频消息不设关闭名单定案（§5.5）、行尾后缀兼容核对（§8.2），未编译。阶段一到此全部落码；阶段二（§10.2，K8s 采集）2026-11-12 已落码，没有运行，待 Gemini 配置校验、契约测试与 kind 端到端核对。2026-11-12 又按标准做法清掉剩下的暂缓项与待定项（负责人要求不等以后、不等压测）：不经协程的 Redis 回包接上 trace（§4.3）；Go 调商城的 HTTP 出站、网关调商城后台都带 `traceparent`，商城与 config_node 接上 Micrometer Tracing，公网过滤器的名单改读配置（§6.2、§7）；`error_reporter` 事件带上下文、Go 对 C++ 的 gRPC 互通用例补上 trace 一项（§11、§13）；§13 四条全部定案。这些都未编译、未测试，待 Gemini 验证。阶段三（§10.3，span 导出到 Tempo）2026-11-12 起落码、11-19 写完：C++ 在 muduo 上自己写 OTLP/HTTP 导出器，挂在节点的主 EventLoop 上（11-14 Codex 编 gate / scene / battle 时编过的是早期的专用线程版，11-19 改挂主 EventLoop，与 AGENTS.md §9「C++ 节点不新起线程」及线程清单守卫一致，见 §13 第 2 条），接缝产生 server / consumer / client / producer span，异步恢复改为原样装回捕获的上下文（§4.2）；11-19 又按 OTel 约定补齐：server span 量到回复发出为止（RPC0 的 `Adopt` 延后回复、gRPC 守护段异步之后的 `Proceed`），本地确定没发出的调用也记标错的 client span；Go 各服务配 `Telemetry`、本仓三个 Java 服务接 OTLP/HTTP、本机 Alloy + Tempo + Grafana 与 K8s 两级 Alloy（节点级按 trace_id 分给网关级尾部采样）也都写完。单测、契约测试与配置都没运行，待 Gemini 验证（步骤在 `docs/PROGRESS.md` 2026-11-19「分布式日志阶段三」「分布式日志阶段三收尾」与紧随其后的更正条目，收尾那条的 C++ 步骤取代第一条的第 2、3 步，更正条目改了其中两处）。**
> **范围：** 本仓的 C++ 节点、Go 微服务、`java/gateway_node`。Java 版服务器守同一份约定、自己实现，见 §12。
> **相关：** 现有采集链路见 [grafana-loki-local-logs.md](../ops/grafana-loki-local-logs.md)；RPC0 信封见 [muduo-rpc-channel.md](muduo-rpc-channel.md) §4.1；muduo_grpc 见 [grpc-muduo-transport.md](grpc-muduo-transport.md)。

---

## 0. 一句话

一个请求从进入系统到落库，沿途每个进程的日志都带同一个 `trace_id`。传递格式用 W3C Trace Context（`traceparent`），三种语言通用；只在框架接缝处接一次，业务代码不改。日志照旧写本地文件或 stdout，由 Alloy 送进 Loki，不自建日志服务器。

## 1. 现状（2026-11-05 核对）

| | 已有 | 断点 |
|---|---|---|
| 采集与查询 | 本地 Alloy → Loki → Grafana，三种语言都采；K8s 上 C++ 由 sidecar 读 muduo 文件 | K8s 上 Go / Java 的 stdout 没有采集器，只在 `kubectl logs` 里，Pod 重建即丢；三种语言的 trace 字段都没提成结构化元数据 |
| Go | go-zero v1.9.2 在 `core/trace` 的 init 里设了 W3C TraceContext + Baggage 传播器；zrpc 服务端和客户端默认挂 tracing 拦截器（各服务 etc 都没关 `Middlewares.Trace`）；`ServiceConf.SetUp` 起 TracerProvider，Sampler 默认 1.0，没配 `Telemetry.Endpoint` 就不导出；带 ctx 的 logx 行已有 `"trace"` / `"span"`（本机 `run/logs/go_services/data_service.stdout.log` 可见） | 5 处裸 `grpc.NewClient`（Go 调 C++ scene 等）没挂拦截器；Kafka 不带 header；C++ 调进来不带 `traceparent`，于是每次都是新根 |
| C++ | `core/tracing/trace_context.h`：W3C 的 TraceId / SpanId、`traceparent` 解析与序列化、`NewRoot` / `ChildSpan`。`thread_context/trace_context_tls.{h,cpp}`：每线程一份 `tlsTrace`、`ScopedSpan`、`TLOG_*` 宏。RpcChannel 发起调用时捕获 `call.trace`，回包和超时回调在 `Deliver` 里用 `ScopedSpan` 恢复 | RPC0 每次派发都开新根（`ScopedDispatchTrace`，`rpc_channel.cpp:121`），信封不带 trace；muduo_grpc、Kafka 都不带；gate 收客户端消息不开根；协程经 `queueInLoop` 恢复后上下文丢失；只有 `TLOG_*` 会给日志加 8 位前缀，而 `TLOG_*` 全仓零调用，所以现在的 C++ 日志里一个 trace 都没有 |
| Java（gateway_node） | Spring Boot 3.4.3，`logging.structured.format.console: logstash`；grpc-java 客户端 | 没接 Micrometer Tracing：日志没有 traceId，出站 gRPC 不带 |

结论：Go 服务之间已经串得起来。断点在三处：C++ 不传、Go 调 C++ 的裸客户端不传、Kafka 不传。另外 K8s 上 Go / Java 的日志还没进 Loki。

## 2. 目标与非目标

**目标**

1. 同一请求跨进程的日志，用一个 `trace_id` 就能查全。覆盖 C++ / Go / Java，以及 RPC0、gRPC、Kafka 三种通道。
2. 三种语言的日志里，`trace_id` / `span_id` / `player_id` 在 Loki 里同名、同口径。
3. 只改框架接缝，业务代码零改动；新服务只要走现有框架，就自动带上。
4. 热路径成本有上限，并且能测出来（§8）。
5. K8s 上三种语言的日志都进 Loki。

**非目标**

- 阶段一、二不导出 span；span 导出与 Tempo 是阶段三（§10.3，2026-11-19 写完）。不用 span 代替日志：日志不采样，`trace_id` 照样在每行日志里。
- 不自建日志服务器，不把日志经游戏 RPC 发出去。日志写本地文件或 stdout，再由采集器送走；Loki 挂了，游戏不受影响。
- 不改客户端契约：客户端帧、`TipInfoMessage` 都不动。
- 运营、BI、审计流水不在本文范围，见 §2.1。

### 2.1 运营和审计流水为什么不走这套

诊断日志允许丢、允许采样：muduo 后端写不过来时会主动丢日志，并留一条 `Dropped log messages`（grafana-loki-local-logs.md §6.9）；Loki 也只留 7 天。登录、充值、道具与货币流水不行：不能丢、不能采样，要按玩家长期可查，还要能对账。它们走 Kafka → TiDB / ClickHouse 这类有主的存储；经济类已有 `asset_op` 台账和 `transaction_log`。两条管道可以共用 `trace_id` 做交叉索引，但不能互相替代。

## 3. 约定（三种语言共同遵守）

### 3.1 线上传递格式

- 用 W3C Trace Context level 1：`traceparent: 00-<32 位十六进制 trace-id>-<16 位十六进制 parent-id>-<2 位 flags>`。
- 只认小写十六进制。全零 id、版本 `ff`、长度或分隔符不对，一律当作没有。
- 不传 `tracestate`。go-zero 的传播器会顺带处理 `baggage`，但不靠它传任何业务值。

| 通道 | 载体 | 键或字段 |
|---|---|---|
| gRPC（C++ ↔ Go、Go ↔ Go、Java → Go） | metadata（HTTP/2 头） | `traceparent` |
| Kafka（三种语言） | record header | `traceparent`，值同上（ASCII） |
| RPC0（C++ 节点之间） | `GameRpcMessage` 字段 7–10，二进制（§5.2） | — |
| Java 网关的公网 HTTP 入口 | 请求头 | 不接受外部值（§3.3） |
| 客户端 ↔ gate | 无 | gate 开根（§3.3） |

### 3.2 日志字段

| Loki 结构化元数据 | 含义 | C++（行尾后缀） | Go（logx JSON） | Java（logstash JSON） |
|---|---|---|---|---|
| `trace_id` | 32 位小写十六进制 | `trace_id=` | `trace`（go-zero 固定键名） | `traceId`（Micrometer 的 MDC 键） |
| `span_id` | 16 位小写十六进制 | `span_id=` | `span` | `spanId` |
| `player_id` | 十进制 | `player_id=` | `player_id`（写成十进制字符串，见 §9.1） | 不涉及 |

- 三种语言的原始键名不同，由 Alloy 统一改名（§9.1），不在各语言里硬改：go-zero 的键名改不了。
- 三个字段只进**结构化元数据**，不做 Loki 标签，也不做 Prometheus label（AGENTS §9）。

### 3.3 根从哪里开（信任边界）

- **gate**：每条客户端消息、每次建连和断线事件，各开一条根。客户端帧里没有、也不加 trace 字段，客户端指定不了 `trace_id`。
- **Java 网关的公网 HTTP 入口**：不接受外部 `traceparent`，一律开根。Micrometer 默认会接，要显式关掉（§7）。
- **内部入口**（RPC0 / gRPC / Kafka）：收到合法上下文就接着用（在它下面建子 span）；没有或不合法就开根。**绝不因为 trace 不合法而拒绝或丢弃请求**：追踪不能影响业务结果。
- **后台任务**（周期定时器、tick、巡检）：不挂 trace。

### 3.4 采样

- 三端头部采样一律「采」：C++ 新根的 flags 为 `01`；go-zero 的 Sampler 保持默认 1.0；Java 设 `management.tracing.sampling.probability: 1.0`（Spring Boot 默认是 0.1，要改）。
- 量的取舍放在采集器的尾部采样（§10.3）：所有 span 都送到 Alloy，由它决定整条 trace 留不留。C++ 按 ParentBased 处理收到的 flags：上游显式不采（`00`）的上下文照样接续、往下传，但不记录 span。

## 4. C++ 线程局部上下文（正确性的核心）

C++ 的业务逻辑跑在 muduo 的 EventLoop 线程上，一个线程交替处理成百上千个请求，所以上下文必须跟着「当前在处理谁」切换。这一节的规则决定了日志上的 trace 是对还是错。

### 4.1 内容

每线程一份**日志上下文**：`TraceContext` 加 `player_id`（0 表示无）。沿用 `thread_context/trace_context_tls.{h,cpp}`：

- 读：`Current()`、`CurrentPlayerId()`、`CurrentTraceHex()`（48 个十六进制字符，给日志后缀用，§5.1）。
- 装：`ScopedRoot`（不看当前、总是开新根，给入口用）、`ScopedIncoming(incoming)`（接续收到的上下文）、`ScopedSpan(captured)`（原样装回捕获值）、`ScopedPlayerId`；`Set()` 只给作用域类的实现用。`ScopedSpan()`（有 trace 建子 span，没有就开根）只记日志、不导出，只给单测与无名的内部作用域用，请求路径上不要用。
- 包：`Bind(fn)`，记下包装时的 trace，执行时用 `ScopedSpan(captured)` 原样装回；只给一次性续跑用（§4.3）。
- 记 span（阶段三，§10.3）：`ScopedRoot` / `ScopedIncoming` 的带名字构造在作用域结束时交出 server / consumer span；回复晚于派发结束的，完成句柄用 `PendingSpan::TakeCurrentServerSpan` 把 server span 接过去，回复发出时结束（§5.2、§5.3）；出站用 `PendingSpan`（发起时 `StartChildOf(Current(), …)`、完成时 `End()`，不装进线程上下文）；`MarkCurrentSpanError` 标最内层的在录 span。没装导出去处（`InstallSpanSink`）时这些都只多一次原子读，不读时钟。带名字的作用域对象不要声明成 `const`：标错与接过 span 都经线程上下文改它的记录器。
- 线程局部变量放在 `detail` 里，不对外暴露。

### 4.2 安装规则

1. **只用 RAII 作用域安装，离开作用域就恢复进入前的值。** 禁止在入口裸调 `Set()` 而不恢复。2026-05 的 RpcChannel 就是这样，把上一个请求的 trace 留给了之后同一线程上的回调；`rpc_channel.cpp:119` 的注释记着这个坑。
2. 入口只有三种动作：
   - **开根**：§3.3 列出的入口。
   - **接续**：带上下文的入站（RPC0 / gRPC / Kafka），在收到的上下文下面建子 span；不合法就开根。
   - **恢复**：异步回调执行时，原样装回投递时捕获的上下文（`ScopedSpan(captured)`，同一个 span_id）。阶段三起改成这样（原来是在捕获值下面再建一个只记日志的子 span）：这是 OTel 的 Context 语义，回调里打的日志与发起的出站调用都挂在捕获的那个 span 上，而它是导出过的；要是另建子 span，回调里发起的 client span 会以一个 Tempo 里不存在的 span 为父，成了孤儿。
3. **宁可丢，不可错。** 丢了上下文，只是这几行日志查不到；挂错上下文，会把人引到另一个请求上。所以只有一次性续跑才捕获，周期任务永不捕获。

### 4.3 异步原语逐个对齐

| 异步原语 | 现状 | 做法 |
|---|---|---|
| RPC0 回包、超时回调 | 已做：发起时捕获 `call.trace`，`Deliver` 里恢复 | 不变 |
| gRPC 客户端完成回调 | 无 | 出站钩子包一层完成回调（§5.3） |
| Kafka 消费（poll 线程 → loop 线程） | 无 | `Work` 带上解析出的上下文，`Run` 时接续（§5.4） |
| 协程（`LoopTaskScope` + `boost::asio::awaitable`） | 第 3 批已做（2026-12-23 由 Cobalt 迁至纯 Boost.Asio `awaitable`）：`AwaitCallback` 挂起时记下、完成时装回；执行器的投递分支用 `Bind` | 见 §5.6。协程里经 `AwaitCallback` 等的 Redis、etcd 回包因此也接得上 |
| 业务直接调用的一次性 `queueInLoop` / `runAfter` | `Bind` 已有（第 3 批） | 要续上就用 `tracing::Bind(fn)` 包一层；不包就是无上下文（安全，只是查不到） |
| 周期定时器 `runEvery` | — | **永不捕获**：不然发起它的那个请求的 trace，会挂在之后每一次 tick 上 |
| 不经协程的 Redis 回包（muduo contrib `Hiredis`） | 2026-11-12 已做：`RedisClusterClient` 在提交处用 `tracing::Bind` 包回调，玩家域与控制集群句柄的全部命令（约 25 处调用点）不用改；它的回调出口有应答派发、同 slot 后一条的上线、Shutdown 与预算耗尽的本地收尾，都经同一个对象，所以只包一处。控制域随「Redis 全上 Cluster」也改走 `RedisClusterClient`（`tlsControlRedis`），原先直接调 Hiredis 的分线目录读（`player_scene.cpp`）与资产唤醒（`player_landing.cpp`）一并覆盖，调用点那层 `Bind` 随之去掉；2026-11-19 核对，业务代码里已没有直接调 Hiredis 的调用点。周期任务（如神秘商人的刷新）提交时本来没有 trace，回调里也就没有 | 新代码一律经 `tlsPlayerRedis` / `tlsControlRedis` 发命令，不直接调 Hiredis。用例见 §11 |

## 5. C++ 接缝

### 5.1 日志出口：`Node::AsyncOutput` 统一追加后缀

- **位置**：`cpp/libs/engine/core/node/system/node/node.cpp:2165`。节点初始化之后，所有 `LOG_*`（包括 muduo 库自己打的日志）都从这里出去。muduo 的 `Logger` 析构时在**调用线程**上同步调用 `g_output`（`third_party/muduo/muduo/base/Logging.cc:197`），所以这里读得到线程局部上下文。不改 muduo，也不改任何 `LOG_*` 调用点。
- **格式**：在 muduo 的 ` - 文件:行` 之后、换行之前追加：
  ` [ctx trace_id=<32 位> span_id=<16 位> player_id=<十进制>]`
  没有 trace 就省掉前两项，没有玩家就省掉 `player_id`；两样都没有就原样输出，不拷贝。
- **放行尾，不放行首**：行首的时间、线程号、级别是 Alloy 解析和人工排查的锚点，一个字节都不动（`config.alloy` 的 C++ 规则只锚行首）。后缀带固定的 `[ctx ` 前缀，并且只在行尾匹配，不会跟正文里随手写的 `player_id=` 混淆。
- **必须拼好整行再一次 `append`**：`AsyncLogging::append` 每次调用单独加锁（`third_party/muduo/muduo/base/AsyncLogging.cc:34`），分两次写会和别的线程的行交错。拼接用线程局部缓冲，大小取 muduo 单行上限 `kSmallBuffer`（4000）加上后缀上限，不在堆上分配。
- **超长行**：muduo 的 `LogStream` 放不下就整段丢弃，连 `finish()` 追加的 ` - 文件:行\n` 也可能被丢，所以行尾可能没有换行。这种行照样追加后缀，并补一个换行。
- **十六进制按需生成**：第一次真打日志时才转换，结果缓存在线程局部；缓存记着生成它的 trace_id 与 span_id，每次打日志时比对，变了才重算。多数派发一行日志都不打，就省掉了转换；也不靠各修改路径置脏，所以 trace 无论经哪条路径改动，都读不到过期的缓存。原来的 `RefreshLogPrefix` 每次上下文变化都立即转换；`ToHex` 也改成查半字节表，不再每字节调一次 `snprintf`。
- **退役**：删掉 `TLOG_*` 宏和 8 位前缀缓存 `tlsTraceLogPrefix`（全仓零调用，只在注释里出现），`[trace=xxxxxxxx]` 格式作废。
- Windows 控制台那一路（`LogToConsole`）写同一份拼好的行。

### 5.2 RPC0：信封带二进制 trace

在 `proto/common/base/rpc_message.proto` 的 `GameRpcMessage` 里加 4 个字段：

```proto
  // 链路追踪(docs/design/distributed-tracing.md §5.2):W3C trace-context 的二进制形态。
  // 全 0 = 没有 trace(proto3 不编码,零开销),收方开新根。只在 REQUEST 上填。
  fixed64 trace_id_hi = 7;     // TraceId.bytes[0..7] 按大端拼成的整数
  fixed64 trace_id_lo = 8;     // TraceId.bytes[8..15]
  fixed64 parent_span_id = 9;  // 发送方当前 span;收方在它下面建子 span
  uint32 trace_flags = 10;     // W3C flags,只用最低位 sampled
```

- **为什么用 fixed64，不用 bytes 或 string**：16 字节超过 MSVC 和 libstdc++ 的短串优化上限（15），用 `bytes` 时每帧解析、序列化都要堆分配。随机 64 位值用 varint 编码要 9～10 字节，fixed64 恒为 8 字节。字符串形态的 `traceparent` 要 55 字节。
- **字节序**：按大端拼。这样 `%016llx%016llx` 打出来就和 `TraceId::ToHex()` 一致，抓包能直接对上日志。
- **合法性**：trace_id 全 0 或 parent_span_id 为 0，都当作没有。flags 只取低 8 位。
- **读写只有一处**：`cpp/libs/engine/core/network/rpc_trace_envelope.h` 的 `WriteTraceToRpcEnvelope` / `ReadTraceFromRpcEnvelope`。全仓只有 RpcChannel 构造 REQUEST 帧（2026-11-10 核对）。
- **发送**：`RpcChannel::CallMethodWithResponseType` 和 `RpcChannel::SendRequest` 建信封时写入这次调用的 client span 的上下文（阶段三起：当前 span 的子 span，`parent_span_id` 是 client span 的 id，§10.3）；当前没有 trace 就什么都不写。RESPONSE、RPC_ERROR、HEARTBEAT 不写：回包由调用方自己恢复捕获的上下文。本地确定没发出的调用（`FailNotSent`：没有 channel、超时不合法、类型与注册表不符等；单向请求被拒）另记一个标错的 client span，说明是原因。
- **接收**：`CallServiceMethod` 开头读出信封上的 trace，交给 `tracing::ScopedIncoming`：合法就 `ChildSpan`，否则 `NewRoot`，退出时恢复；这个子 span 就是本次派发的 server span，量到回复发出为止。原来的 `ScopedDispatchTrace` 第 4 批并进了这个通用作用域类，gRPC 入站用的也是它。派发前的拒绝（未知方法、解析失败等）也在这个作用域里，拒绝日志同样带 trace，server span 标成错误（说明是错误码名）。handler `RpcDoneCallback::Adopt` 时，完成句柄把 server span 接过去（`PendingSpan::TakeCurrentServerSpan`），延后回复发出时结束；失败回复标错误码名，连接已不在标 `REPLY_CHANNEL_GONE`，句柄没 Run / Fail 就被丢掉标 `REPLY_DROPPED`。
- **兼容**：旧收方忽略新字段；旧发方不填，新收方开根。项目未上线，混跑不阻塞。
- 改 proto 后按 AGENTS §4 重新生成（未获客户端任务授权，用 `proto_gen.no-unity.yaml`），并完整编译受影响的 C++ / Go。muduo-rpc-channel.md §4.1 的线格式已同步。
- **测试**：信封读写的纯函数在 `rpc_trace_envelope_test.cpp`；端到端在 `rpc_channel_loopback_test.cpp` 第五节，覆盖客户端帧、对端 handler、回包回调、不合法信封。

### 5.3 gRPC（muduo_grpc）：传输层开两个通用钩子，由 engine 注册

第 4 批已做。`muduo_grpc` 是独立工程（`muduo_grpc.vcxproj`，只依赖 muduo、boost、nghttp2），不认识线程局部上下文。所以不在里面读 TLS，而是加两个可选钩子，契约写在 [grpc-muduo-transport.md](grpc-muduo-transport.md) §18：

- **出站钩子** `ChannelOptions::unaryInterceptor`：在 `Channel::StartUnaryCall` 入口执行，紧接在判空 `done` 之后，运行在调用线程上。它早于停机、在途上限、消息大小、metadata 和截止这几项检查，所以本地拒绝也拿到包装后的回调。参数是本次调用的 `:path`（阶段三加的，给 client span 命名）、metadata 和完成回调；它可以往 metadata 追加键，返回值替换完成回调；返回空回调按编程错误 `LOG_FATAL`。为空表示不拦截。
- **派发钩子** `ServerOptions::dispatchInterceptor`：派发泵调用 handler 时包一层，参数是本次调用的 `:path`（方法表里的串，服务端存活期间有效，阶段三加的）、metadata 和一个 `invoke`。钩子多调 `invoke` 的被忽略；一次都没调的，服务端补调一次并打 ERROR。所以 handler 恰好执行一次。为空表示直接调用。

engine 侧的追踪实现在 `cpp/libs/engine/core/network/grpc_trace_hooks.{h,cpp}`：

- **出站** `grpc_tracing::InjectTraceIntoUnaryCall`：当前上下文有效、且调用方没写过 `traceparent` 时，开一个 client span（名字 `pkg.Svc/Method`），把它的上下文写成 `traceparent`；调用方已经写了（转发）就原样留着，不另开 client span。完成回调包一层：先结束 client span（记 `rpc.grpc.status_code`，非 OK 标成错误），再在发起时的 trace 下执行原回调，做法与 RpcChannel 的 `Deliver` 一致。完成契约不变：恰好一次、在 loop 线程上、不在 Send 栈内同步回调。
- **入站** `grpc_tracing::DispatchUnderIncomingTrace`：从 metadata 取 `traceparent`，用 `tracing::ScopedIncoming` 接续或开根（与 RPC0 派发同一条规则，同一个作用域类），这个子 span 就是 server span；作用域覆盖整个同步 handler，包括守护段。生成的 `RegisterMethods` 在作用域里构造的 `GrpcUnaryCall` 把 server span 接过去（`PendingSpan::TakeCurrentServerSpan`），量到 `FinishOk` / `FinishError` 为止：守护段发起异步步骤、之后再 `Proceed()` 的，server span 一直量到回复发出；日志上下文由那个异步原语自己的恢复传下去（§4.3）。按 OTel gRPC 约定，server span 只把服务端的故障码（UNKNOWN、DEADLINE_EXCEEDED、UNIMPLEMENTED、INTERNAL、UNAVAILABLE、DATA_LOSS）标成错误，INVALID_ARGUMENT、NOT_FOUND 这类调用方的问题只记码；截止、对端取消等由传输层收口的，`Proceed` 发现调用已不在时标错、不记码。
- **不经通道的本地完成**：生成客户端缺通道、序列化失败、请求类型不符时走 `QueueGrpcLocalCompletion`（`grpc_client_runtime.h`），不经过出站钩子，那里另用 `tracing::Bind` 包一层；排队之前先调 `RecordGrpcLocalFailureSpan` 记一个标错的 client span（名字同真实调用、记 `rpc.grpc.status_code`、说明是本地原因）。这一行由生成器模板 `grpc_async_client.cpp.tmpl` 写进生成的客户端，要重新生成。
- **注册点**：业务通道在 `node_connector.cpp`，节点服务端在 `node.cpp` 建 `ServerOptions` 处。etcd 通道（`muduo_etcd_transport.cpp`）不装。
- 生成的客户端桩（`cpp/generated/grpc_client/`）和各 `*Impl::RegisterMethods` 都不用改。双向流不经过钩子，目前没有业务流需要追踪。
- **验签不受影响**：callerauth 只签 caller、方法和 subject（`go/shared/callerauth/sign.go`），多一个 `traceparent` 头不改变签名内容。

### 5.4 Kafka（librdkafka）

第 5 批已做。键名和读写只在 `cpp/libs/engine/infra/messaging/kafka/kafka_trace_header.h` 一处：`kTraceparentHeader`、`TraceparentOf`、`TraceFromHeaders`。这个头和仓里别的包含 `rdkafkacpp.h` 的头一样，先定义 `LIBRDKAFKA_STATICLIB`（原因见 `kafka_consumer.h` 顶部注释），它可能先于 `kafka_producer.h` / `kafka_consumer.h` 被包含。

- **生产**：`KafkaProducer::send` 在调用线程上取一次 `tracing::Current()`，转成 traceparent 串传给 `produceOnce`；队列满后的重试、重建后的重试都带同一个值。`produceOnce` 只在串非空时 `RdKafka::Headers::create()` 并加 `traceparent`，交给 `produce`（原来就用这个重载，headers 传的是空指针）。没有 trace 时不建 headers，消息与改动前逐字节相同。所有权按 librdkafka 的约定：`produce` 成功后 headers 归库（C++ 包装层在成功时自己释放包装对象），所以只 `release()`；失败时仍归调用方，由 `unique_ptr` 释放。
- **消费**：`KafkaConsumer::consumeOnce` 在 poll 线程上用 `TraceFromHeaders(msg->headers())` 取 trace（没有、不合法 → 无效值；同名键取最后一个），按值交给 `dispatch`。`Work` 带 `trace` 字段，`Work::Run` 在 `ScopedIncoming(trace)` 里执行回调：合法就建子 span，否则开新根。就地执行与投递到 loop 线程两条路径一样，都不接执行线程上碰巧在场的上下文。`MessageCallback` 签名不变，各业务回调不用改。
- **测试**：`cpp/tests/kafka_command_test/kafka_trace_header_test.cpp` 6 条，只用 `RdKafka::Headers` 这个纯内存对象，不连 broker。生产、消费两处接点本身没有单测：`KafkaProducer`、`KafkaConsumer` 都要连 broker，靠冒烟核对。

### 5.5 入口：开根与玩家上下文

- **gate 开根**（第 3 批已做）：`GateClientSessionHandler` 的 `DispatchClientRpcMessage`、`DispatchTokenVerify`、`HandleConnectionEstablished`、`HandleConnectionDisconnection` 开头各放一个 `tracing::ScopedRoot`。这四个入口按定义不属于别的请求，所以用 `ScopedRoot` 而不是 `ScopedSpan()`：线程上万一残留了上下文，也不会接上它。
- **gate 装玩家**：取到会话之后装 `ScopedPlayerId`。会话的「没绑角色」有 `0` 和 `kInvalidGuid`（`UINT64_MAX`）两种写法，统一经 `PlayerForLogContext` 归成 0；直接传 `kInvalidGuid` 会在日志里打出一个假的 player_id。
- **scene 装玩家**：`SceneHandler::ProcessClientPlayerMessage`（写在守护段内）在 `CheckRoutedPlayerIdentity` 通过之后装上会话绑定的玩家（`kInvalidGuid` 同样归 0）。trace 已经由 RPC0 接续，这里不开根。
- **其他带玩家的入口**（2026-11-11 补齐，不再逐个入口按需补）：取值口径收在 `core/tracing/player_field.h` 的 `TopLevelPlayerId`——消息顶层有能转成 uint64 的 `player_id()` 就取，否则 0；字符串、repeated、子消息形态的同名字段不取。与 Go 的 `PlayerFieldInterceptor`（顶层 `GetPlayerId`）同一口径。两个统一入口各装一处 `ScopedPlayerId`：
  - 控制面命令：`node_kafka_command_handler.h` 在派发每条命令前按信封的 `player_id` 装（gate-cmd、scene-cmd 的信封都有这个字段）；0 也显式装，不沿用线程上残留的玩家。
  - gRPC 服务端：`core/network/grpc_unary_call.h` 的 `GrpcUnaryCall::Proceed` 在调业务方法体时按请求的 `player_id` 装，覆盖 scene、battle 所有生成的 gRPC 方法（scene_manager 发来的 EnterScene 等）。只覆盖方法体的同步部分；守护段在 `Proceed` 之前执行，那里的日志不带玩家。
  - 用例：`rpc_controller_test/player_field_test.cpp` 3 条（取值口径）、`grpc_client_loopback_test.cpp` 的 `BusinessRunsUnderTheRequestPlayerId`（方法体里看得到请求的玩家，结束后恢复）。
- **gate 路由 lane**（第 4 批已做）：路由模式下同一会话的 gRPC 类请求单飞排队，下一条请求从上一条的完成回调（或过期扫描）里发出。gRPC 完成回调恢复上下文之后，不处理的话下一条请求会挂到上一条的 trace 上。现在 `RouterLaneItem` 带 `trace` 字段，`gate_lane::Admit` 入队时存当前 trace（与会话快照同样取入队时刻）；`Pump` 发出每一条前用 `ScopedSpan(item->trace)` 装回，回给客户端的拒绝信封也落在这条请求的 trace 上。没有单测：lane 的装配代码不在任何测试工程里，靠冒烟核对。
- **高频消息不设关闭名单**（2026-11-11 定案，负责人要求不等压测、按标准做法先定）：每条客户端消息都开根并往下游传。依据是 W3C Trace Context 与 OpenTelemetry 的标准做法——每个请求都传播上下文，量的取舍放在采样与导出上（§3.4、§10.3）；按消息类型不传上下文属于非标准的自定义优化。代价是 gate 转给 scene 的每帧多 29 字节、gate 开根三次 `mt19937_64`，见 §8.1。以后真做成实时 MMO、移动同步频率上来之后（那时整套同步协议都要重做），再按当时的压测数据单独评估，不在本设计里预留开关。

### 5.6 协程执行器

第 3 批已做，两处接点：

- **`loop_async::AwaitCallback`（`core/async/coroutine_callback.h`），主要的一处**：全仓协程只经它等回调式异步操作（RPC、Redis、etcd、延时），没有协程之间互相唤醒的通道（2026-11-10 核对）。`initiate` 时记下协程当前的 trace，`Finish` 里用 `ScopedSpan(captured)` 装回，再完成 awaitable。默认执行器允许就地执行，协程大多直接在 `Finish` 里继续，所以落在协程自己的 trace 上。完成回调本身是什么上下文都不影响协程：可能是别的请求的，也可能像 Redis、etcd 回包那样没有。停止（`nullopt`）也走 `Finish`，取消路径上协程的收尾日志同样挂回原请求，不挂到发起停止的那一方。
- **`SceneExecutor` 的投递分支（`core/async/loop_task_scope.cpp`），兜底**：要求「不阻塞」的执行会经 `queueInLoop` 投递，离开当前作用域。投递的函数用 `tracing::Bind` 包一层，记下投递时的 trace，执行时装回；就地执行的分支本来就在当前上下文里，不用管。
- 协程本来不在 trace 里时，恢复后也不在，不会接上唤醒方的 trace（宁可丢，不可错）。
- 协程的每次恢复都是一次性的，符合 §4.2 第 3 条。`LoopTaskScope::Start` 时的上下文就是任务的初始上下文：请求里起的协程挂请求的 trace，启动流程里起的后台协程不挂。现有任务都是一次性短操作（写或续期战斗锁、写会话结束凭据、发布迁移、创建场景或战斗的许可等待），没有从请求里起的常驻循环。规则：在请求作用域里起常驻循环的协程，`Start` 外面先套一层 `const tracing::ScopedSpan noTrace{tracing::TraceContext{}};`（父上下文无效，作用域内就没有 trace，`ScopedSpan` 的注释写明了这一点），否则这个请求的 trace 会挂在它之后的每一轮上。不需要另加原语。
- **测试**：`cpp/tests/cross_zone_test/loop_task_scope_test.cpp` 末尾 3 条：恢复时回到挂起时的 trace、本来没有 trace 的协程不接唤醒方的、停止路径上收尾日志挂回原请求。投递分支靠 `Bind` 的单测覆盖（`trace_context_test.cpp`）。

### 5.7 修正 `trace_context.h`

- `ParseTraceparent` 只收小写十六进制（W3C 规定含大写的值必须忽略）。版本只认 `00`，原实现就是这样，`ff` 本来就被拒；解析失败时不改写输出参数（原实现会写坏一半）。
- `ToHex` 改成查表。
- 补单测：这个文件现在一条测试都没有。

## 6. Go

### 6.1 已经有的，不用动

- go-zero v1.9.2 在 init 里设了 W3C TraceContext + Baggage 传播器（`core/trace/propagation.go`）。
- `ServiceConf.SetUp` 起 TracerProvider；没配 `Telemetry.Endpoint` 时只建 span、不导出。
- zrpc 服务端和客户端的 tracing 拦截器默认开着。
- 用 `logx.WithContext(ctx)` 打的行，以及 goctl 生成的 logic 里用 `l.Logger` 打的行，都自带 `trace` / `span`。

### 6.2 要补的（2026-11-11 接完，11-12 补上 HTTP 出站）

1. **新包 `go/shared/tracing`**（第 4 批已建，`grpc.go` 与 `grpc_test.go`），把传播相关的代码收在一处：
   - （2026-12-24：全仓的 gRPC 客户端已统一经 `shared/grpcclient` 建，下面几处的拦截器改由 `grpcclient.NewConn` 统一带，不用各自挂。直接用 `grpc.NewClient` 会被 `usage_guard_test.go` 拦下，`cmd/` 下的运维工具除外。）
   - `UnaryClientInterceptor()`：给裸 `grpc.NewClient` 用。它开一个 client span，按全局传播器写 metadata，做法照 go-zero zrpc 客户端的 tracing 拦截器（那份在 go-zero 的 internal 包里，引用不了）：先用 `metadata.FromOutgoingContext` 取出已有的出站 metadata 再追加，所以 callerauth 已经写好的签名头原样保留。拦截器在调用方建好 ctx 之后才执行，不会被签名那一步的整体替换冲掉。要接的 5 处都已接：
     - `go/scene_manager/internal/logic/scene_node_client.go`（第 4 批）
     - `go/shared/scenenode/conn.go`（第 4 批）
     - `go/match/internal/discovery/node_watcher.go`（第 4 批）
     - `go/match/internal/authority/rank_publisher.go`（第 4 批）
     - `go/client_rpc_router/internal/discovery/node_watcher.go`（2026-11-11 补尾）：这个文件已改成按 endpoint 缓存连接的 `connPool`，拦截器挂在生产用的 `defaultConnPool` 拨号函数上，`DialEndpoint` 取到的连接都带。路由服是 zrpc 服务端，入站已由 go-zero 接上 gate 传来的 trace；转发只抄应用层前缀的 metadata、不抄 `traceparent`，所以由拦截器在路由服的 span 下开 client span 再写头，不会覆盖什么。

     `go/mail/cmd/mailadmin` 和 `go/match/cmd/spectatefeatured` 是运维命令行，可以不接。
   - **Kafka 载体**（第 5 批已写）：按客户端库拆成两个子包，注入和提取都走 `otel.GetTextMapPropagator()`，同名键取最后一个（与 C++ 的 `get_last` 同口径）：
     - `go/shared/tracing/kafkagotrace`：`Headers(ctx)` 生成 kafka-go 消息头，`ContextFrom(ctx, headers)` 取回远端父 span，之后 `logx.WithContext` 打的行带同一个 `trace`；
     - `go/shared/tracing/saramatrace`：`Headers(ctx)` 生成 sarama 生产消息头。本仓只有 login 用 sarama，而且只生产，所以只有注入。

     不放进 `shared/tracing` 根包：根包被只做 gRPC 的模块引用（scene_manager 直接引，mail、player_inbox、trade 经 `shared/scenenode` 引），这几个模块的 go.mod 里没有 sarama，trade 连 kafka-go 都没有，放进根包会让它们编不过。拆开后每个模块只依赖自己本来就用的 Kafka 客户端。
   - `PlayerFieldInterceptor()`：服务端拦截器。请求实现了 `GetPlayerId() uint64` 且值非零时，用 `logx.ContextWithFields` 加上 `player_id`。第 4 批接了 login（排在会话拦截器之后、serverbase 之前）和 data_service（排在关停开关之后）。scene_manager 2026-11-11 补尾接上，放在 `buildUnaryInterceptors` 链尾、紧贴 handler：serverbase 不按 ctx 打日志，放哪一层都一样，放链尾不用给现有的 ①②③ 重新编号。
     日志字段的值写成十进制字符串（第 7 批改，原因见 §9.1）。
   - `DoHTTP(client, request)`（2026-11-12，`http.go`）：给调用我们自己服务的裸 `http.Client` 用。开一个 client span（按 URL 路径命名），按全局传播器把它写进请求头，再 `client.Do`；传输错误与 5xx 把 span 标成 Error，返回值与 `client.Do` 完全相同。做法同 go-zero `rest/httpc` 的出站请求，但不用 httpc 本身：它还带熔断与逐请求日志，会改掉调用方原有的超时、重定向与失败语义。
     - 接在 trade 调商城（`go/trade/internal/commerce/mall.go` 的 `call`）：玩家下单、查单、退单与发货轮询都经它，商城那一侧接住（§7）。商城的 HMAC 签名只覆盖角色、主体、时间戳、nonce、方法、路径与正文，多一个传播头不影响验签。
     - 全仓 grep `http.NewRequest` 核对过（2026-11-12），另外三处是调 K8s API 的（match 的 `battlepods`，data_service 的 `writer_authority`、`clusteridentity`），那是外部基础设施，不在链路里，不接。
2. **Kafka 接点**（第 5 批按 `WriteMessages`、`ProducerMessage`、`FetchMessage`、`ReadMessage` 全量 grep 核对过，2026-11-11）：
   - **已接**：
     - `shared/kafkautil/gate_push.go`：`PushToPlayer`、`BroadcastToPlayers`、`BroadcastToScene`、`BroadcastToGateClients` 写的消息都带头，经这几个函数推 gate 的服务不用改就带上。
     - `player_inbox/internal/inbox/notify.go`：发给 scene 的在线提醒。入箱请求里发的带请求的 trace，补发循环里发的不带。
     - `login/internal/kafka/command_producer.go`：新增 `SendToTopicPartitionContext(ctx, …)`，原 `SendToTopicPartition` 委托它并传 `context.Background()`。ctx 只用来取 trace，不控制超时（超时仍由 sarama 的 `Net.*Timeout` 决定）。
     - data_service 消费：`snapshot_consumer.go` 的 `decode`（3 条）和 `txlog_consumer.go` 的 `decodeTxLog`（2 条）逐条日志，经 `message_log.go` 的 `messageLogger(msg)` 挂上这条消息自己的 trace。解码在剥掉消息头之前，取得到头。批里为省内存剥掉了 `Value`、`Key`、`Headers`，所以落库阶段的 STOPPED 日志不挂 trace，它们点名了 guid、玩家和 offset。
     - C++ 两端是通用接点（§5.4），gate、scene 消费的命令都在消息头的 trace 下处理。
   - **2026-11-11 补尾接上的**（当时这些文件里都有别的会话没提交的改动，只在不重叠的位置加了几行）：
     - login 发 gate 的命令：`svc/gate_command.go` 的 `PushTipToUnboundSession`，`svc/servicecontext.go` 的 `SendBindSessionToGate`、`KickSessionOnGate`、`PushTipToSession` 都加了 ctx 参数，改调 `SendToTopicPartitionContext`；`entergamelogic.go` 的三个接口与调用点跟着带 ctx。`svc/gate_migration.go` 的 `SendGateDrainMigration` 是排空监视器发的整台 gate 命令，本来没有请求 trace，不改。
     - 生产：`mail/internal/notify/notify.go`（新邮件提醒，发 gate）、`match/internal/svc/servicecontext.go` 的对局结果发布、`chat/internal/svc/world_push.go` 的世界频道推送（chat 的 go.mod 已由别的会话补上 kafka-go）。`mail/mail.go` 与 `player_inbox/internal/svc/servicecontext.go` 的转发 writer 只是原样转发，消息头由组消息的地方写，不用改。
     - 消费：`guild/internal/kafka/trial_result_consumer.go`（两条入口 `processRecord`、`processRecordOnce`）、`match/internal/kafka/result_consumer.go`（`processResultRecord`）在开头用 `kafkagotrace.ContextFrom` 把消息自己的 trace 挂到 ctx 上，往下的结算、推送和逐条日志都接上；取消仍由消费者的 ctx 决定。
   - **不继承请求 ctx 的发送**（2026-11-11 补尾改完）：这几处为了不被请求的取消带走，原来用 `context.Background()` 另起预算，trace 和 logx 字段（player_id）也一起丢了，只在写消息处加头没有用。现在一律从 `context.WithoutCancel(请求 ctx)` 派生（Go 1.21 起标准库给「请求返回后继续跑的工作」的做法：去掉取消和截止时间，保留值），预算和不可取消的性质都不变：
     - **login 的 EnterGame 后台链**（补尾时新发现，影响最大）：`chainCtx` 原来是 `context.WithTimeout(context.Background(), …)`，整条异步入场链——Bind、Kick、失败 tip 三种 gate 命令，链上调 scene_manager 的 gRPC，以及链上的日志——都丢了 trace 和 player_id。现在从 `detachedCtx := context.WithoutCancel(ctx)` 派生；失败通知在 `chainCancel` 之后执行，所以直接用 `detachedCtx`。带过去的其余值（会话元数据、验签原件）链上没有代码读，login 的出站拦截器也不读（核对过 go-zero 自带的客户端拦截器与 `scenenode`）。用例 `entergame_trace_test.go`：带 trace 的 EnterGame 走完后台链，Bind 命令拿到同一个 trace_id。
     - `guild/internal/logic/push.go`：`GuildNotifier.Notify` 加 ctx 参数，`notify` / `notifyTrialRoster` 跟着带；恢复任务的推送传 `context.Background()`（§3.3）。
     - `match/internal/team/notify.go` 的 `publish`、`publishOnline`、`publishRegroup` 加 ctx 参数（`mutateEffects` 跟着带），`writeSceneCommand` 写头；SQL 维护任务里的两处传维护循环自己的 ctx，没有 trace。
     - `match/internal/logic/push.go` 的 `pushToPlayer` 加 ctx 参数，挑战邀请与挑战结果两处调用传请求 ctx。
     - `scene_manager/internal/logic/enterscenelogic.go` 的 RedirectToGate、RoutePlayer 两处与 `enter_hosted_placement.go` 一处：原注释要的是「不可取消的 context」，`WithoutCancel(l.ctx)` 同样不可取消，再写头。
   - **本来就没有 trace**：`player_locator/internal/logic/leasemonitor.go` 是周期扫描，不接。
   - 批量消费时按条取上下文；整批级别的日志不挂 trace。
3. **日志调用不做全量迁移**：不带 ctx 的 `logx.Xxx` 直接调用约 1600 处（含测试）。请求路径上的新代码用 `logx.WithContext(ctx)` 或 logic 的 `l.Logger`。

## 7. Java（本仓 `java/gateway_node`、`java/mall_game`、`java/config_node`）

第 6 批已做（gateway_node）：

- **依赖**：`pom.xml` 加 `micrometer-tracing-bridge-otel`，版本由 Spring Boot 3.4.3 的 BOM 管理；不加导出器，span 不出进程。
- **采样**：`application.yaml` 设 `management.tracing.sampling.probability: 1.0`。K8s 的 ConfigMap 挂在 `/app/config`，按属性覆盖 jar 里的配置，没写这一项就沿用 jar 里的值，部署脚本不用改。
- **日志**：Spring Boot 3.4 的 logstash 结构化日志把 MDC 原样写成顶层字段，Micrometer 往 MDC 放 `traceId` / `spanId`，日志代码不用改。
- **出站 gRPC**：`LoginRpcClient` 构造时注入 `ObservationRegistry`，建一个 Micrometer 的 `ObservationGrpcClientInterceptor`（micrometer-core 自带）。静态通道和 etcd 动态通道两处建通道的地方都挂上，调用时在当前观测下开 client span，往 metadata 写 `traceparent`。注册表是 NOOP 时拦截器原样放行。顺带多一组低基数的 `grpc.client` 计时指标（按服务、方法、状态码）。
- **公网入口不接受外部 trace**：选了过滤器那条路。`UntrustedTraceHeaderFilter`（`config` 包）排在 Spring Boot 的 `ServerHttpObservationFilter`（`HIGHEST_PRECEDENCE + 1`）之前，把请求包一层，读不到 Spring Boot 能消费的传播头：W3C 的 `traceparent`、`tracestate`、`baggage`，B3 单头 `b3`，B3 多头 `X-B3-*`。每个请求都开新根。
  - 没选「只产出、不消费」的配置：`management.tracing.propagation.consume` 默认消费 W3C、B3、B3 多头三种，配成空列表是否真能清空要看配置绑定的细节，配错了是静默放行；过滤器的行为由单测直接钉住。
  - 远程 baggage 字段（`management.tracing.baggage.remote-fields`）按字段名原样作为请求头传播，观测层同样会接收。过滤器在构造时从这个配置项读出字段名（逗号分隔与 YAML 列表两种写法都认），与上面几种传播头一起藏，配了新字段不用改代码（2026-11-12）。
- **定时任务**：Spring Boot 3.2 起会给每次 `@Scheduled` 执行开一个观测，所以区域探测、login 节点发现每跑一次各有一条新 trace。这和 §3.3「后台任务不挂 trace」的本意不冲突：那条防的是挂上别的请求的 trace，每次新开的根不会挂错。
- **商城管理调用**:2026-11-12 网关的 `MallAdminClient` 曾按 Micrometer 发送端约定开 `mall.admin.client` 观测并写 `traceparent`。2026-11-26 双人复核批 4 把商城管理入口迁进后台(`java/gm_admin` 的 `GameMallAdmin`),网关的代理连同这个观测一起删了。后台没有接分布式追踪,所以后台到商城这一跳不带 `traceparent`,商城侧从收到请求开始一条新 trace;对账靠批准号(就是商城的请求号)与两边的结构化日志。商城入站的追踪(`MallTracingHttpTest`)不变。

第 6 批之后补上的（2026-11-12）：

- **商城（`java/mall_game`，Spring Boot 3.5）**：trade 与网关都调它，按 §3.3 它是链路上的内网服务，照常接收 `traceparent`（调用方都经 HMAC 认证；公网入口的网关才藏传播头）。
  - `pom.xml` 加 `spring-boot-starter-actuator` 与 `micrometer-tracing-bridge-otel`，版本由 Spring Boot BOM 管理。actuator 只为启用追踪自动配置，`management.endpoints.web.exposure.exclude: "*"` 把 web 端点全部关掉，对外 HTTP 面不变。
  - `application.yaml` 设采样 1.0，控制台改成 logstash 结构化日志：MDC 里的 `traceId` / `spanId` 成为顶层字段，与网关同一格式。
  - HMAC 过滤器是默认顺序（最低优先级），排在观测过滤器之后，认证失败的请求也落在这条 trace 上。
  - 商城目前不在 K8s 清单里，本机 `start_game.ps1` 也不起它（只由 R 双区四副本夹具起），所以没有日志采集路径。它的日志行已是 logstash JSON，进了哪条 Java 采集段都按 `traceId` 取字段（§9.1），不需要另写规则。
- **`config_node`**：加 `micrometer-tracing-bridge-otel` 与采样 1.0。它本来就输出 logstash 日志，本机 Alloy 也已按文件名认出 config_node，日志直接带 `trace_id` 进 Loki。只在内网，照常接收传播头。

## 8. 成本与兼容

### 8.1 成本预算

| 项 | 成本 |
|---|---|
| RPC0 每帧 | 有 trace 时多 29 字节（3 个 fixed64 各 9 字节，flags 2 字节）；没有时为 0 |
| 每条 C++ 日志 | 无上下文：一次线程局部读取加一个分支。有上下文：一次不超过约 4.1KB 的拷贝；每个上下文第一次打日志时做一次查表转换（48 个字符） |
| gate 开根 | 3 次 `mt19937_64` |
| gRPC 每次调用 | 多一个约 60 字节的头，外加一次字符串拼接 |
| Kafka 每条 | 多约 70 字节 header |
| Go | go-zero 现在就在付这份开销，不新增 |
| Java | 多一层 Observation |

**性能用压测对比表核对**（AGENTS §6）：阶段一落码后跑一轮登录压测，对照 `prev-summary.txt` 看 gate、scene 的 CPU 和 RPC0 带宽，结论写进压测复盘。高频消息是否单独处理已按标准做法定案（§5.5），不以这轮数据为前提。

### 8.2 兼容

- RPC0 新字段、gRPC 头、Kafka header 都是可选的，旧版本会忽略。项目未上线，混跑不阻塞。
- C++ 日志行尾多了后缀，行首不变。2026-11-11 核对过读 C++ 日志的脚本与规则，没有按行尾匹配的，都不受影响：
  - 本机 Alloy（`deploy/observability/alloy/config.alloy`）与 K8s sidecar（`k8s_deploy.ps1` 生成）按行首解析时间、线程、级别，路径正则里的 `$` 匹配的是文件名；
  - `stress_summarize.ps1`、`currency_crash_window.ps1`、`cpp_nodes.ps1`、`start_game.ps1` 只做子串匹配（如 `STARTED SUCCESSFULLY`）；
  - `deploy/k8s/player-inbox-alerts.yaml` 的 LogQL 是子串过滤加 `reason=(\w+)` 一类取值，`\w+` 停在后缀之前（2026-11-27 起这些 LogQL 都已改成读 scene 指标的 PromQL，文件头不再有 LogQL）；
  - C++ 单测用自己的日志输出函数，后缀只由 `Node::AsyncOutput` 加，测试碰不到。
- 不改客户端契约，Java 版不需要同批改（§12）。

## 9. 采集与查询

### 9.1 Alloy 规则（本地 `deploy/observability/alloy/config.alloy`）

第 7 批已做。三种语言统一成 `trace_id` / `span_id` / `player_id` 三个结构化元数据键，**只在那一行真带了值时才写**，不给其余的行写空值。所以每种取值都放在只命中「真带了这个键」的规则里：

- **Go**：在 go-zero 的规则之后加两段 `stage.match`。
  - 选择器 `|= "\"trace\":\""` 命中的行，用 `stage.json` 取 `trace` / `span`。
  - 选择器 `|= "\"player_id\":\""` 命中的行，取 `player_id`。
  - 带引号的 `"键":"` 不会命中 content 里转义过的 `\"键\":`。
  - `player_id` 只认字符串形态：`stage.json` 把 JSON 数字按 float64 解析，超过 2^53 的 id 会被悄悄改掉末几位。所以第 4 批的 `PlayerFieldInterceptor` 改成写十进制字符串（第 7 批一起改，见 §3.2），写成数字的 `player_id`（别处代码打的）宁可不取。
- **C++**：在 muduo 行的规则里加两条锚定在整条末尾的正则，trace 与玩家分开取。正则整条匹配才写取值，这样只带玩家、没有 trace 的行不会写出空的 `trace_id`，反过来也一样：
  - `\[ctx trace_id=(?P<trace_id>[0-9a-f]{32}) span_id=(?P<span_id>[0-9a-f]{16})(?: player_id=\d+)?\]\s*$`
  - `\[ctx(?: trace_id=[0-9a-f]{32} span_id=[0-9a-f]{16})? player_id=(?P<player_id>\d+)\]\s*$`

  多行消息的后缀跟在最后一行之后，多行合并之后仍在整条末尾。
- **Java**：JSON 规则之后加一段 `stage.match`，选择器 `|= "\"traceId\":\""`，`traceId` / `spanId` 改名成 `trace_id` / `span_id`。
- 改完先按 grafana-loki-local-logs.md §5.1、§5.2 校验配置、不入库试跑。Loki 本机配置早已是 tsdb v13 加 `allow_structured_metadata: true`，不用改。

### 9.2 K8s

2026-11-12 已落码，没有运行（配置校验、契约测试、kind 端到端核对都待 Gemini，步骤在 `docs/PROGRESS.md` 同日「分布式日志阶段二」条目）。运维口径见 grafana-loki-local-logs.md §6.4、§6.11。

- **C++ 业务日志（sidecar）**：`tools/scripts/k8s_deploy.ps1` 的 `Get-CppLogSidecarConfigAlloy` 在 muduo 行那段加上 §9.1 的两条行尾正则，`trace_id` / `span_id` / `player_id` 与 `tid` 一起进结构化元数据。**改它会滚动重启 C++ 节点**（grafana-loki-local-logs.md §6.5）：部署这一版之后的第一次 `zone-up` 与带 battle 的 `infra-up` 都会滚。项目未上线，可以接受。
- **容器 stdout / stderr（DaemonSet）**：新清单 `deploy/k8s/manifests/infra/pod-log-collector.yaml`，每个节点一个 Alloy，读 kubelet 落在 `/var/log/pods` 的文件。`Apply-Infra` 部署，与 sidecar 同开同关（`-NoCppLogSidecar`）、推同一个地址：集群内 Loki 单副本与 3 副本的 Service 都是 `loki.<infra>:3100`，给了 `-LokiPushUrl` 就推那个地址。
  - 采哪些：infra 与各 zone 命名空间里，清单标了 `tier: go-svc` / `java-svc` 的 Go / Java Pod；没有 `tier`、`app` 是 C++ 节点名（gate / scene 三种池 / battle，金丝雀加 `-canary`）的 Pod 的容器输出（gRPC / abseil、librdkafka、未捕获异常、gate 的启动行），这一部分 sidecar 读不到，原先只在 `kubectl logs` 里（grafana-loki-local-logs.md §6.10 记着的缺口，这次一并接上）。init 容器不采。
  - 解析：先过 `stage.cri`，再走本机 `config.alloy` 的同名段，逐段相同；Go 的 trace / 玩家两段原样照搬，`player_id` 仍只认字符串形态。不搬三段：只取时间的 go-redis 段、Linux 下不进 stdout 的 muduo 行、Windows 才有的断言行；另加一段，C++ 的 `terminate called ...` 记 `fatal`。
  - **时间用 CRI 时间戳，不从行内取**：本机从行内取，是因为读文件没有别的时间来源；集群里每行都带运行时收下它的时刻，与行内时间差在毫秒内。照搬 go-redis 那段反而出错：它按开发机时区解析，容器多半是 UTC，算出未来时间，Loki 以 400 拒收，`loki.write` 对 4xx 不重试，整批丢掉。
  - 标签：`job` / `lang` 按语言；`service` 取 `app` 标签、连字符换成下划线（与本机 §3 同值），C++ 取节点角色；`zone` 取自命名空间，infra 记 `global`（与 battle 池的 sidecar 同值）；另有 `namespace` / `pod` / `container` / `stream`。三个链路字段只进结构化元数据。
  - 权限：以 root 只读挂载 hostPath（`/var/log/pods` 的文件属主是 root），丢掉全部 capabilities、根文件系统只读；ClusterRole 只给 pods 的 list / watch。Pod Security Admission 的 baseline / restricted 档不允许 hostPath，infra 命名空间要放行 privileged 档。
- **两边规则一致由契约测试守住**：`tools/scripts/tests/k8s_log_collection_contract.tests.ps1` 逐段比较本机与集群的规则（集群只许去掉取时间的几步），核对三个字段不做标签，以及 DaemonSet 认 C++ 节点用的名字与部署脚本里的工作负载名对得上。改本机 `config.alloy` 会触发它（CI 触发路径已加）。
- `-LokiPushUrl` 原样写进两份采集器的 ConfigMap，带凭据、引号或空白的地址在写路径入口拒绝（`Assert-LokiPushUrlSafe`，密钥只走 Secret）。

### 9.3 查询

- 一条请求的全链路：`{job=~".+"} | trace_id="<32 位>"`
- 一个玩家的足迹：`{job=~".+"} | player_id="<id>"`
- Grafana 看板「游戏服务日志总览」（`deploy/observability/grafana/dashboards/game-logs-overview.json`）第 7 批已加 `trace_id`、`player_id` 两个文本框变量，留空不过滤。带关键字过滤的 6 个面板都接上了这两个过滤。
  - 写法是 `| trace_id=~"${trace_id}|${trace_id}^.*"`。Loki 的标签正则整串锚定：留空时后一支 `^.*` 匹配一切；填了值时后一支的 `^` 落在值后面，永远不成立，只剩前一支精确匹配。
  - 不用 `.*` 作默认值的文本框，是因为那样清空输入就变成只看不带 trace 的行。
  - 统计面板在聚合前 `| drop trace_id, span_id, player_id`：这三个值几乎每行都不同，不丢掉的话每条日志在聚合前各成一条序列。
- 文档已同步：grafana-loki-local-logs.md 的 §2.1 ~ §2.3、§3、§4、§6.4，以及 log-management.md 的本地一节和「This Project」一节。K8s 上的这三个字段 2026-11-12 随阶段二加上（§9.2），两份文档同步改了；查询写法相同，选集群的数据源、加上 `env="k8s"` 即可。

## 10. 分批落地

### 10.1 阶段一：串起全链路（本期）

按顺序做，每批都能单独验收：

| 批 | 内容 | 验收 |
|---|---|---|
| 1 | §5.7 原语修正，§4.1 上下文改造，§5.1 日志后缀 | 单测通过；本进程内一次 RPC0 派发的日志带完整 `trace_id` |
| 2 | §5.2 RPC0 信封（含 proto 生成） | 回环用例通过；scene 处理一条玩家消息时推给 gate 的消息，两边日志 `trace_id` 相同、`span_id` 不同（gate 收客户端消息时开根在第 3 批，此前 gate → scene 这一跳 scene 仍开新根） |
| 3 | §5.5 入口开根与玩家上下文，§5.6 协程（`AwaitCallback` 与执行器），`ScopedRoot`、`Bind` | 单测通过；客户端一条消息从 gate 到 scene 是同一个 trace，两边日志都带 `player_id`；co_await 之后 trace 不变；周期任务不带 trace |
| 4 | §5.3 gRPC 钩子，§6.2 第 1 项的客户端拦截器与玩家拦截器，§5.5 路由 lane 排队项带 trace | C++ → Go、Go → C++ 都接得上；login 的日志带 `player_id`；路由模式下排队发出的请求挂自己的 trace，不挂前一条的。补尾（client_rpc_router 拨号、scene_manager 玩家拦截器）2026-11-11 已接（§6.2） |
| 5 | §5.4 与 §6.2 的 Kafka 载体和第 2 项 | scene → Kafka → data_service 接得上；login → Kafka → gate 接得上。补尾（login 调用方切换与 EnterGame 后台链、mail / match / guild / chat 的生产消费点、几处不继承请求 ctx 的发送）2026-11-11 已接（§6.2） |
| 6 | §7 Java gateway_node | 外部带 `traceparent` 的 HTTP 请求被开新根；出站 gRPC 接得上。补尾：config_node（§7） |
| 7 | §9.1 本地 Alloy 规则，§9.3 看板变量与文档同步 | 本机登录并进游戏一次。网关 `/api/login` 的一条 `trace_id` 查得到 Java 网关、login 以及 login 经 zrpc 调到的服务的行；进游戏后客户端一条消息的 `trace_id` 查得到 gate、scene 的行；按 `player_id` 串得起这个玩家在 gate、scene、login 的行。两段不是同一条 trace：gate 对每条客户端消息开根（§3.3），原先写的「一条 trace_id 看到 Java、gate、login、data_service、scene」按设计做不到，2026-11-11 改正 |

### 10.2 阶段二：补齐 K8s 采集

做 §9.2 的两项。sidecar 规则一改就会滚动重启 C++ 节点，要和其他需要滚动的变更放在同一个窗口。

2026-11-12 已落码，没有运行。比原计划多接了 C++ 容器的 stdout / stderr（§9.2）。验收在 kind 上做（步骤在 `docs/PROGRESS.md` 同日条目，夹具 `deploy/k8s/e2e/log-collection-check.yaml`）：

- `{env="k8s"} | trace_id="<32 位>"` 查得到 Go、Java、C++（sidecar）三种行；`| player_id="<id>"` 查得到 Go 与 C++ 的行；写成 JSON 数字的 Go `player_id` 不取。
- 不带上下文的行，结构化元数据里没有这三个键（不是空值）；只带玩家的 C++ 行没有 `trace_id`。
- 流标签里没有 `trace_id` / `span_id` / `player_id` / `filename`；`service` 是下划线写法。
- init 容器与 infra 组件的输出不进 Loki；C++ 容器 stderr 的 gRPC / librdkafka 行带 `level`，未捕获异常记 `fatal`。
- 3 副本 Loki（`-LokiReplicas 3`）下同样查得到。

### 10.3 阶段三：span 与 Tempo

方案 2026-11-12 定案（负责人要求不等压测、按标准做法先定）；2026-11-12 起落码、11-19 写完，未编译、未测试，验证步骤在 `docs/PROGRESS.md` 2026-11-19「分布式日志阶段三」「分布式日志阶段三收尾」与其后的更正条目。

**导出：三种语言一律走 OTLP，送本机（K8s 上是本节点）的 Alloy**

| | 协议与端口 | 本机配置 | K8s |
|---|---|---|---|
| Go | OTLP/gRPC 4317，go-zero 自带，不写代码 | 15 个服务的 etc 加 `Telemetry`：`Name`、`Endpoint: 127.0.0.1:4317`、`Sampler: 1.0`、`Batcher: otlpgrpc` | `k8s_deploy.ps1` 的 `Set-GoSvcTelemetryBlock` 把这一段换成集群地址 |
| Java | OTLP/HTTP 4318，Spring Boot 自带导出器 | `gateway_node`、`mall_game`、`config_node` 的 `pom.xml` 加 `io.opentelemetry:opentelemetry-exporter-otlp`（BOM 管版本），`application.yaml` 设 `management.otlp.tracing.endpoint: http://127.0.0.1:4318/v1/traces` | 集群里只有 gateway，ConfigMap 写集群地址 |
| C++ | OTLP/HTTP 4318，protobuf 编码，在 muduo 上自写导出器 | `base_deploy_config.yaml` 的 `Tracing.OtlpTracesEndpoint`（缺省 `http://127.0.0.1:4318/v1/traces`） | 节点 ConfigMap 写集群地址 |

- 集群地址只由 `Get-TraceAgentEndpoints` 一处给出：`pod-log-collector-otlp.<infra>:4317`（gRPC）与 `http://pod-log-collector-otlp.<infra>:4318/v1/traces`（HTTP）。与日志采集同开同关：`-NoCppLogSidecar` 时集群里没有采集器，Go 写 `Telemetry.Disabled: true`，gateway 写 `management.otlp.tracing.export.enabled: false`，C++ 不写地址，三种都不导出，也不会对着不存在的地址反复连。
- Java 的集成测试不导出：`GatewayTracingIntegrationTest`、`MallTracingHttpTest` 起完整上下文时设 `management.otlp.tracing.export.enabled=false`，不依赖本机有没有 Alloy。

**C++ 导出器**（`cpp/libs/engine/core/tracing/`）

- 不引入 OpenTelemetry C++ SDK：它的 OTLP/gRPC 导出器会拉起 gRPC 运行时线程，和「运行期不起 gRPC 线程」的目标冲突。OTLP/HTTP 是 OTLP 规范里与 gRPC 并列的标准传输，Alloy 原生接收。也不写本地文件再由采集器读：多一跳磁盘 I/O 和文件轮转，丢数据的环节也多一处。
- 消息用官方 opentelemetry-proto v1.3.1 的 `ExportTraceServiceRequest`，原样收进 `proto/opentelemetry/`（只改 import 路径、删掉不用的 `TraceService`），按 AGENTS §4 生成 C++。统一 Go 生成跳过这个目录（`unified.go` 的 `unifiedGoExcludedDirs`）：go-zero 依赖的 `go.opentelemetry.io/proto/otlp` 已经注册了同名消息，再生成一份会在 protobuf 注册表里冲突，进程启动即 panic。
- 文件分工：
  - `span_record.h`：一个结束的 span（定长、可平凡拷贝；名字最多 96 字节，错误说明最多 64 字节，超长截断）与去处接口 `SpanSink`。
  - `span_export_queue.{h,cpp}`：有界队列。线程安全：Kafka 消费的就地执行会在 poll 线程上结束 consumer span。
  - `otlp_trace_encoder.{h,cpp}`：一批 span 编成请求。
  - `otlp_http.{h,cpp}`：地址解析、取值规则、请求拼装、响应解析，都是纯函数。
  - `otlp_span_exporter.{h,cpp}`：攒批、连接、超时、退避、停机冲刷与 `/metrics` 指标。
- **线程**：挂在节点的主 EventLoop 上，不另起线程（AGENTS.md §9：C++ 节点自己的代码不新起线程；原方案是专用的 `EventLoopThread`，取舍见 §13 第 2 条）。网络都是 muduo 的非阻塞 I/O；唯一会阻塞的主机名解析在启动时做一次，运行期只用解析好的地址：本机是 127.0.0.1，K8s 上是 Service 的 ClusterIP，Service 存在期间不变。主线程上多出来的只有每批的 protobuf 编码。
- **攒批**照 OTel SDK 规范的 BatchSpanProcessor，参数取规范默认值：队列上限 2048，每批最多 512，5 秒发一批（攒够一批提前发），导出超时 30 秒，同一时刻最多一个在途请求。HTTP/1.1 长连接，对端关了下一批重连；响应按 `Content-Length`、chunked、读到关闭三种取正文。
- **失败一律丢，不重试堆积**：
  - 队列满：丢新来的 span（`spans_dropped_total{reason="queue_full"}`），绝不阻塞业务。
  - 连不上、超时、连接中断、非 2xx、响应不合法：这一批丢掉（`reason="export_failed"`）。
  - 连不上、超时与连接中断按 1 秒起、翻倍、封顶 60 秒退避；退避期间每到该发的时候丢一批最旧的，队列不会一直顶满，也不会每 5 秒刷一遍 muduo 的连接日志。对端回 4xx / 5xx 说明是通的，不退避。
  - 日志只在状态变化时打：转为失败打一行 WARN（带原因），恢复时打一行 INFO（带期间失败的批数）。
- **配置**（`otlp_http.h` 的 `ResolveOtlpExportSettings`，用 OTel 规范的环境变量名）：`OTEL_SDK_DISABLED=true` 或 `OTEL_TRACES_EXPORTER=none` 关掉；地址按 `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` > `OTEL_EXPORTER_OTLP_ENDPOINT`（补 `/v1/traces`）> `Tracing.OtlpTracesEndpoint` 取，都没有就不导出；协议变量只认 `http/protobuf`。地址只认 `http://`，不带凭据、查询与片段，主机是 IPv4 或主机名。写错按启动配置错误拒启（报错只点名变量、不回显地址）；主机名解析不了只打 ERROR、不导出，不拒启：链路追踪不在业务链路上。
- **资源属性**：`service.name`（gate / scene / battle，与 Loki 的 `service` 标签同值）、`service.namespace=mmorpg`、`service.instance.id`（节点 UUID）、`service.version`（构建号）、`mmorpg.zone_id`、`telemetry.sdk.name=mmorpg-cpp`、`telemetry.sdk.language=cpp`；作用域名 `mmorpg.cpp.tracing`。
- **停机**：`Node::FinalizeTeardownInLoop` 在 RPC 通道、Kafka、Redis 都收尾之后，先摘去处，再在 2 秒内把剩下的发出去；没冲完就让一轮（50 毫秒）再进来，与前面等本机工作的写法相同；冲不完的丢掉（`reason="shutdown"`）。这一步在 `logSystem.stop()` 之前，收尾日志写得出去。
- **指标**（采集器 `span_export`）：`spans_exported_total`、`spans_dropped_total{reason}`、`span_export_batches_total{result="ok"|"failed"}`、`span_export_queue_size`，都不带高基数 label。

**span 由现有接缝产生，业务代码不改**

| 接缝 | 类型 | 名字 | 量的是 | 标成错误 |
|---|---|---|---|---|
| gate 客户端消息 | SERVER（根） | 客户端消息表里的 `服务/方法`；不认识的消息号记 `gate.client/<unknown_method>` | 派发的同步部分 | — |
| gate 建连、断线、验 token | SERVER（根） | `gate.connect` / `gate.disconnect` / `gate.token_verify` | 同上 | — |
| RPC0 调用 | CLIENT | `服务/方法`（消息注册表；不认识的消息号记 `<unknown_method>`） | 发出到 `Deliver`，不含回调本身；本地确定没发出的发起即结束 | 回包状态不是 OK（超时、断线等），说明是状态名；没发出的说明是原因 |
| RPC0 单向请求 | CLIENT | 同上 | 发出即结束 | 被拒（说明是原因） |
| RPC0 派发 | SERVER | 同上 | 到回复发出为止（`Adopt` 的到延后回复发出） | 派发前拒绝与失败回复（说明是错误码名）、连接已不在、句柄被丢弃 |
| gRPC 客户端 | CLIENT | `pkg.Svc/Method` | 发起到完成回调，不含回调本身；本地就失败的发起即结束 | 状态不是 OK；都记 `rpc.grpc.status_code` |
| gRPC 派发 | SERVER | 同上 | 到 `FinishOk` / `FinishError` 为止（守护段异步的也一样） | 只有服务端故障码（§5.3）；都记 `rpc.grpc.status_code` |
| Kafka 生产 | PRODUCER | topic | 交给 librdkafka 的那次 `produce` | `produce` 失败，说明是 librdkafka 的错误串 |
| Kafka 消费 | CONSUMER | topic | 业务回调 | — |

- 属性只有几个低基数的：`rpc.system`（`mmorpg_rpc0` / `grpc` / `mmorpg_client`）、`messaging.system=kafka`、`rpc.grpc.status_code`。名字和属性都不带玩家 id 这类高基数值；按玩家查从 Tempo 跳到 Loki，看日志里的 `player_id`。
- 入站 span 的父 span 来自对端时标成远端（OTLP `Span.flags` 的 `HAS_IS_REMOTE` / `IS_REMOTE` 位）。
- 只记采样位为 1 的上下文（ParentBased，§3.4）；没装去处时接缝只多一次原子读，不读时钟。
- 异步回调原样装回捕获的上下文（§4.2），回调里打的日志与发起的调用都挂在发起时的 span 上，不产生孤儿。

**两处定下的口径**（2026-11-19；原先列作「已知局限」的另两条——server span 不随延后回复延长、本地没发出的调用不记 client span——同日已按 OTel 约定改掉，见上表）：

- **Kafka producer span 只到交给 librdkafka 为止**，是 OTel 消息约定里的 send span，不等 broker 确认。本生产者的投递回执只在本线程下一次 `send` / `flush` 的 poll 里派发，等它会把两次发送之间的空闲算进 span，量出来的不是 broker 的确认耗时。投递失败照旧逐条记 ERROR 日志（带 topic / key）并计入 `DeliveryFailed`。
- **K8s 上网关级 Alloy 的 Pod 被替换时，它正在等 `decision_wait` 的 trace 会丢**：这是尾部采样本身的性质（决策前的 span 只在内存里），只影响追踪，不影响日志。

**采样**

- 头部：三种语言保持全采（§3.4），所有 span 都送到采集器，由尾部采样决定留哪些。日志不采样，`trace_id` 照样在每行日志里，Loki 的查询不受影响。
- 尾部：用 Alloy 的 `otelcol.processor.tail_sampling`，按 OTel 推荐的组合策略，命中任一条就保留整条 trace：
  1. 有 span 的状态是 ERROR：全留。
  2. trace 总耗时 ≥ 1 秒：全留。游戏里一次请求要在玩家察觉不到的时间里完成，超过 1 秒的都值得看。不按接口分别设阈值，免得维护一张阈值表。
  3. 其余按 trace_id 概率留 10%（`probabilistic`）。
- `decision_wait` 30 秒，`num_traces` 50000，都取组件默认值：EnterGame 这类异步链，span 可能在根 span 结束十几秒后才到。
- 尾部采样要求同一条 trace 的 span 落到同一个采样实例。本机只有一个 Alloy，直接采样；K8s 上见下面的拓扑。
- 三条策略写在两处（本机 `config.alloy`、集群的 `trace-gateway` 配置），由契约测试逐项比对（§11）。

**拓扑**

- 本机（`deploy/docker-compose.observability.yml`）：Alloy 在 `127.0.0.1:4317` / `4318` 收 OTLP，尾部采样后送 Tempo。Tempo 是 `grafana/tempo:2.6.1` 单体模式（配置 `deploy/observability/tempo/tempo.yaml`），单租户，保留 7 天，与 Loki 一致，查询端口 3200。
- K8s（`deploy/k8s/manifests/infra/`）：
  1. 应用 → Service `pod-log-collector-otlp`（`internalTrafficPolicy: Local`，只落到同节点的采集器；DaemonSet 容忍所有污点，每个节点都有一个）→ 节点级 Alloy，即阶段二的 DaemonSet（`pod-log-collector.yaml`）。节点级不采样，只用 `otelcol.exporter.loadbalancing` 按 trace_id 分发，经 headless Service `trace-gateway-headless` 的 DNS 找到网关级的各个 Pod。
  2. → 网关级 Alloy（同一份清单里的 Deployment `trace-gateway`，2 副本）尾部采样 → `tempo.<infra>:4317`。
  3. Tempo（`tempo.yaml`）：单体模式，单租户，PVC 10Gi，保留 168 小时。`Apply-Infra` 与日志采集器一起部署，`-NoCppLogSidecar` 时都不部署。
- **Grafana 两个方向都能跳**（`deploy/observability/grafana/provisioning/datasources/`）：Loki 数据源的派生字段按结构化元数据 `trace_id` 跳到 Tempo；Tempo 数据源的 `tracesToLogsV2` 按 trace_id 查回 Loki（`{job=~".+"} | trace_id="…"`，span 起止各放宽 5 分钟，盖住异步链里晚到的日志），另开服务关系图。没被尾部采样留下的 trace 在 Tempo 里查不到，日志照样在。

## 11. 测试与验收（Gemini 执行，AGENTS §10.1）

**C++**（MSBuild 串行 `/m:1`；改了引擎库要先编库再跑测试，`run_cpp_tests.ps1 -Build` 不会重编库）：

- `trace_context`：合法值往返；大写、版本 `ff`、全零 trace 或 span、长度和分隔符错误都要拒绝；查表版 `ToHex` 与逐字节 `snprintf` 在 0–255 上全部一致。
- 日志后缀拼接（写成纯函数，脱离 Node 单测）：有无 trace、有无玩家的各种组合；行尾有换行和没有换行；接近 4000 字节的长行；无上下文时输出与输入逐字节相同。
- RPC0（`cpp/tests/rpc_controller_test/rpc_channel_loopback_test.cpp`）：
  - 带 trace 的调用：对端 handler 看到同一个 `trace_id`，`span_id` 不同；
  - 不带 trace 的调用：对端开根；
  - 回包回调在调用方原来的 trace 下执行；
  - trace 非零、span 为零的信封：开根，且请求照常派发；
  - RESPONSE、HEARTBEAT 帧不带这几个字段。
- gRPC（第 4 批已写）：
  - `grpc_client_loopback_test.cpp` 的 `GrpcTraceLoopbackTest` 4 条：出站带 `traceparent`，服务端接续、完成回调恢复；不在 trace 里的调用不写头、服务端开根；调用方已写的 `traceparent` 不重复；缺通道的本地完成同样恢复。
  - `muduo_grpc_test/server_test.cpp` 末尾 4 条：钩子本身的契约（追加 metadata 与包装顺序、通道本地拒绝也包装、多调 `invoke` 只执行一次、不调由服务端补调）。
  - `trace_context_test.cpp` 加 1 条 `ScopedIncoming`。
  - 路由 lane 排队项带 trace 没有单测，靠冒烟。
- 协程（第 3 批已写，`loop_task_scope_test.cpp` 3 条）：回包在别的 trace 里或没有 trace 时，协程恢复后仍是挂起时的 trace；本来没有 trace 的协程不接唤醒方的；停止路径同样挂回原请求。
- `ScopedRoot` 与 `Bind`（第 3 批已写，`trace_context_test.cpp` 4 条）：`ScopedRoot` 不接当前 trace；`Bind` 在包装时的 trace 下执行，包装时没有就不带，执行完恢复，参数和返回值原样透传。
- Kafka（第 5 批已写，`kafka_command_test/kafka_trace_header_test.cpp` 6 条）：生产写的值经 `RdKafka::Headers` 读回后逐位相同；读得出 Go 侧写的值（与 Go 用例同一个字面值）；无效 trace 不写值；没有 headers、没有这个键、值不合法（含空串、大写、全零 trace、未知版本）都得到无效值；同名键取最后一个。`KafkaProducer` / `KafkaConsumer` 里的两处接点要连 broker，靠冒烟。
- 玩家上下文的统一入口（2026-11-11）：`player_field_test.cpp` 3 条钉住取值口径（命令信封取到 64 位原值、窄整数放宽、没有可用字段返回 0 且能编过）；`grpc_client_loopback_test.cpp` 的 `BusinessRunsUnderTheRequestPlayerId` 核对 gRPC 方法体里看得到请求的玩家、结束后恢复。命令派发处那一行要连 broker，靠冒烟。
- gate 客户端消息入口的开根与装玩家（第 3 批）没有单测，靠冒烟核对日志。`runEvery` 不用 `Bind` 是使用约定，没有机械检查。
- Redis 回包（2026-11-12，`redis_cluster_client_test.cpp` 末尾 2 条）。这个文件 Windows 上在 rpc_controller_test 里，Linux 上在 `redis_lifecycle_test` 里；后者的 `CMakeLists.txt` 是手写的，已补编 `trace_context_tls.cpp`。
  - 同 slot 停等：每条回调挂自己提交时的 trace；提交时没有 trace 的，回调里也没有。
  - Shutdown 在调用方栈上同步收尾排队命令时，回调挂提交时的 trace，不挂调用 Shutdown 的那一条。
  - 控制域也走同一个客户端，这两条用例同时覆盖它；业务里没有直接调 Hiredis 的调用点要另测。
- span 导出（阶段三，2026-11-19 写完，都在 rpc_controller_test）：
  - `span_recording_test.cpp` 12 条：没装去处什么都不记；`ScopedRoot` 记根 server span；`ScopedIncoming` 接续远端父、对不合法的开根；采样位为 0 的照样接续但不记；无名作用域不记；`PendingSpan` 是调用方的子 span 且只结束一次，没有父就是空的；恢复装回的是捕获的那个 span，其下的子 span 父 id 对得上（§4.2）；`MarkCurrentSpanError` 只标最内层在录的；名字拼接与截断；`TakeCurrentServerSpan` 接走后派发作用域退出不结束它、由接手方结束（同一 span_id 与父，接走后的标错不落到它身上），来源、类型对不上或最内层不在录时返回空 span（2026-11-19 加 2 条）。
  - `span_export_queue_test.cpp` 6 条：满了丢新的并计数；按先进先出、按批取、环形回绕；队列长度到一批时只通知一次；`DiscardAll` 计停机丢弃；退化的容量与批大小被夹住；多线程提交不超容量。
  - `otlp_trace_encoder_test.cpp` 2 条：编出的请求用生成的消息解析回来，资源、作用域与每个 span 字段逐项对上（含 flags 的远端位与 gRPC 状态码）；可选的资源属性不写，空批照样能解析。
  - `otlp_http_test.cpp` 13 条：地址的合法写法与各种拒绝；基地址补 `/v1/traces`；环境变量的优先级、关闭开关、不支持的选择报错且不回显值；请求按 HTTP/1.1 拼装；响应的 Content-Length、chunked（带 trailer 与扩展）、连接复用判定、1xx 与无正文、畸形响应。
  - `otlp_span_exporter_test.cpp` 10 条，进程内起假采集器走真 TCP：按周期发且符合 OTLP/HTTP 契约；攒够一批提前发；多批复用一条连接；chunked 加关闭的响应算成功、下一批重连；对端拒收丢批且不重试不退避；连不上丢批并退避；导出超时丢批并关连接；停机把剩下的发完；对端不回时停机按时限结束；没冲刷就析构按停机丢弃计数。
  - 改了原有用例：`trace_context_test.cpp` 的 `ScopedSpanWithCapturedContextRestoresItExactly`（恢复后 span_id 与捕获值相同，`Bind` 同样）；`rpc_channel_loopback_test.cpp` 的 `RequestFramesCarryTheCallerTrace` 改为信封带 client span（与调用方 span 不同），并核对单向请求的 client span；新加 `ClientAndServerSpansFormOneTreeAcrossTheConnection`、`RejectedDispatchMarksTheServerSpanAsAnError`；`grpc_client_loopback_test.cpp` 新加 `ClientAndServerSpansAreRecordedAndLinked`、`FailedCallMarksTheClientSpanWithTheGrpcStatus`；`muduo_grpc_test/server_test.cpp` 的 4 条钩子用例跟着新签名改，并核对钩子拿到的 `:path`。
  - server span 量到回复与本地失败的 client span（2026-11-19）：`rpc_channel_loopback_test.cpp` 加 `AdoptedReplyEndsTheServerSpanWhenTheReplyIsSent`（Adopt 后等 50ms 再 Run，server span 那时才结束、时长不少于 50ms、父是这次调用的 client span；丢掉的句柄标 `REPLY_DROPPED`）与 `LocalFailuresRecordAnErrorClientSpan`（没有 channel、超时为 0、单向类型不符各记一个标错的 client span，说明分别是原因）；`grpc_client_loopback_test.cpp` 加 `DeferredProceedEndsTheServerSpanWhenTheReplyIsSent`（守护段式延后 50ms 再 Proceed，server span 记 OK 码、时长不少于 50ms）、`ServerSpanMarksOnlyServerFaultCodesAsErrors`（Reject 成 INVALID_ARGUMENT 只记码，UNAVAILABLE 标错，两次的 client span 都标错）、`LocalFailureSpanCarriesTheMethodCodeAndReason`（`RecordGrpcLocalFailureSpan` 的名字、码、说明与父，不在 trace 里不记），`FailedCallMarksTheClientSpanWithTheGrpcStatus` 另核对截止收口之后的 server span 标错、不记码。生成器的 `grpc_process_test.go` 核对生成的客户端在三处本地失败上都先记 client span 再排本地完成。
  - 带名字的作用域对象不再声明成 `const`（rpc_channel、grpc_trace_hooks、kafka_consumer 三处）：标错与接过 span 都经线程上下文改它的记录器，改 const 对象是未定义行为。
  - Kafka 生产、消费与 gate 入口的 span 要连 broker 或起整个 gate，靠冒烟：本机起服后在 Tempo 里查得到 gate → scene 的 RPC0 链、scene → Kafka → data_service 的链。
- `error_reporter`（2026-11-12，`error_reporter_test.cpp` 6 条；2026-11-19 同文件又加 2 条 `ErrorReporterMetrics.*`，属 error-reporting.md 的切片 B）：
  - JSONL：没有上下文时三个键都不写；有 trace 与玩家时写 `trace_id`、`span_id`，`player_id` 写成字符串（含 uint64 最大值）；只有玩家时只写 `player_id`。
  - `Buffer::Record` 原样保留传入的上下文。
  - `error_reporter::Record` 取调用线程的 trace（span 是录入那一刻的当前 span）和玩家；作用域外录入时不带上下文。

**Go**（`go test`）：

- `go/shared/tracing`（第 4 批已写 4 条）：拦截器写入 `traceparent` 并保留已有的签名 metadata；调用方没有 span 时开根；`PlayerFieldInterceptor` 只在 `GetPlayerId` 非零时加字段。第 7 批把它改成写十进制字符串，加 1 条 2^62+1 的大 id 用例。2026-11-12 加 `http_test.go` 3 条：`DoHTTP` 写入的是 client span 的 `traceparent` 且保留已有的头；调用方没有 span 时开根；5xx 与传输错误原样返回。根包共 8 条。
- Kafka 载体（第 5 批已写）：
  - `go/shared/tracing/kafkagotrace` 6 条：对固定 id 写出的值与 C++ 用例的字面值逐字相同；往返后消费端拿到同一个 trace、且标为远端；ctx 里没有 trace 时不写头；没有、坏值、全零、别的键都不产生 trace；同名键取最后一个；`logx.WithContext(ContextFrom(…))` 打的行带生产端的 trace_id。
  - `go/shared/tracing/saramatrace` 2 条：写出同一个字面值；没有 trace 时不写头。
  - 子包的用例自己设 W3C 传播器、结束时恢复，不依赖 go-zero 的 init。
- login（补尾，`internal/logic/clientplayerlogin/entergame_trace_test.go` 1 条）：带 trace 的 EnterGame 走完后台链，Bind 命令拿到同一个 trace_id；链 ctx 退回 `context.Background()` 就变红。其余补尾是参数透传，现有用例跟着改了签名（login、match、guild 的假实现与直接调用），没有另加用例。
- Go 客户端带 `traceparent` 调 muduo_grpc 服务端的跨语言互通（2026-11-12 补）：`go/shared/grpcinterop` 的 `TestMuduoServerInterop` 加子用例 `TraceparentFromTheGoInterceptorReachesServerMetadata`。它经 `tracing.UnaryClientInterceptor` 调 C++ 互通服务的 Metadata 方法，核对服务端收到的 `traceparent` 带调用方的 trace_id，parent 是拦截器的 client span。用例默认跳过，跑法见该文件头注释：先后台起 `muduo_grpc_test.exe --gtest_filter=ServerInterop.*`，再设 `MUDUO_GRPC_SERVER_INTEROP_ADDR` 跑 `go test`。C++ 侧把 metadata 解析成 trace 由 `grpc_client_loopback_test` 覆盖，两段合起来是整条传播。

**Java**（`mvn test`；gateway_node 第 6 批已写，2026-11-12 又补了几条；mall_game、config_node 见本节末尾）：

- `config/UntrustedTraceHeaderFilterTest` 4 条：
  - 过滤器交给下游的请求读不到任何一种传播头（换大小写、`getHeaders`、`getIntHeader`、`getDateHeader`、`getHeaderNames` 都读不到）；其余的头原样传下去。
  - 2026-11-12 加 2 条：配置里的远程 baggage 字段同样被藏（去首尾空白、忽略空项、不区分大小写），其余头照旧；字段名从 `management.tracing.baggage.remote-fields` 读（逗号分隔），没配时只藏标准传播头。
- `integration/GatewayTracingIntegrationTest` 4 条，起完整上下文并用 `@AutoConfigureObservability` 打开追踪（测试默认关）。login 换成进程内的假 gRPC 服务，服务端拦截器记下收到的 `traceparent`：
  - 带伪造 `traceparent` 和 B3 头的公网请求，调 login 时带的不是伪造的 trace；
  - 两次不带头的请求，各是一条新根；
  - 在调用方的 span 里经静态通道调 RefreshToken、经动态通道调 Login，两次都带调用方的 trace，parent-id 是 client span 而不是调用方的 span；
  - span 里打的一行 JSON 日志带同一个 `traceId` 和 `spanId`。
- `grpc/LoginRpcClientRetryTest` 改为传 `ObservationRegistry.NOOP`，重试语义不变。
- `service/MallAdminClientTest` 与 `controller/MallAdminControllerTest`(2026-11-12 加的观测用例)随网关商城代理在 2026-11-26 删除,见上面「商城管理调用」。
- mall_game 的 `MallTracingHttpTest` 1 条（2026-11-12）：起完整上下文（H2），带 HMAC 签名和 `traceparent` 调一个只在用例里注册的探针接口；探针回的当前 traceId，以及它打的那行 logstash 日志里的 `traceId`，都等于调用方的。mall_game 新加的两个依赖（Spring Boot 3.5.16 的 actuator、对应版本的 `micrometer-tracing-bridge-otel`）要从 Maven 仓库拉取。R 双区夹具会改写商城 `application.yaml` 里的数据源等键，新加的是两个顶层块、原有键路径没变；`tools/scripts/tests/sql_boot_catalog_java.tests.ps1` 拿真实配置走这条改写，跑一遍确认照常。
- config_node 没有测试工程，靠冒烟：带 `traceparent` 调 `POST /api/reload`，它打的那行 `Tables reloaded` 日志带同一个 `traceId`。
- 阶段三（2026-11-19）：`GatewayTracingIntegrationTest`、`MallTracingHttpTest` 加 `management.otlp.tracing.export.enabled=false`，起完整上下文时不往本机 4318 发；原有断言不变。三个服务新加的 `opentelemetry-exporter-otlp` 要从 Maven 仓库拉取。

**采集**（第 7 批）：按 grafana-loki-local-logs.md §5.1、§5.2 校验 Alloy 配置并不入库试跑。拿一个只有几行的样本目录挂成 `/host/run/logs`，三种语言的新旧行型都放进去，逐行核对结构化元数据：

- 带 trace 的行有 `trace_id`、`span_id`；带玩家的行有 `player_id`。
- 两样都没有的行，三个键都没有，不是空值。
- 只带玩家的 C++ 行没有 `trace_id`。
- 写成 JSON 数字的 Go `player_id` 不取。
- 旧格式的行解析不受影响：级别、时间、caller / tid / logger / thread 照旧。

看板的两个过滤框靠冒烟核对，没有自动化用例。

**K8s 采集**（阶段二，2026-11-12 写好，未运行）：

- 契约测试 `tools/scripts/tests/k8s_log_collection_contract.tests.ps1`（`pwsh -NoProfile -File` 直接跑，不连集群）：C++ sidecar 的两条正则、DaemonSet 的 Go / Java 每段与 Java 多行合并、C++ 容器 stderr 的两段，都与本机 `config.alloy` 逐段相同（只许去掉取时间的几步）；三份配置里三个字段都不做标签；DaemonSet 清单的渲染（占位、指纹确定且与行尾无关、非法命名空间与缺指纹占位拒绝）；`-LokiPushUrl` 的校验与报错不回显；部署判定；DryRun 单副本 / 3 副本 / 外部 Loki / 关 sidecar / 带凭据 / `infra-down` 六种。设了 `MMORPG_DUMP_ALLOY_CONFIG_DIR` 时另把渲染出的两份 Alloy 配置写出来，给 `alloy fmt` 用。
- kind 端到端：夹具 `deploy/k8s/e2e/log-collection-check.yaml` 起三个假 Pod（Go、Java 各打几种行型，假 gate 往共享卷写带后缀的 muduo 行、往 stderr 写 gRPC / librdkafka / 未捕获异常），按 §10.2 的验收逐条查 Loki；结构化元数据用 `X-Loki-Response-Encoding-Flags: categorize-labels` 请求头取回来核对。

**span 采集与生成器**（阶段三，2026-11-19 写好，未运行）：

- 契约测试 `k8s_log_collection_contract.tests.ps1` 加 5 条：尾部采样三条策略与两个参数在本机和网关级逐字相同；本机与网关级采样后写 Tempo，节点级只收 OTLP、不采样、按 trace_id 分给 headless Service；业务 Pod 的入口 Service 只落本节点，名字与部署脚本写进三种语言配置的一致，网关级两副本、随指纹滚动；三种语言的地址与日志采集同开同关，Go 配置里本机那段 `Telemetry` 整段换成集群那一段；DryRun 下 `infra-up` 部署 Tempo、battle 的节点 ConfigMap 写本节点采集器，`-NoCppLogSidecar` 时都不写。设了 `MMORPG_DUMP_ALLOY_CONFIG_DIR` 时另写出 `trace-gateway.alloy`。
- 四份 Alloy 配置（本机 `config.alloy`、渲染出的 `pod-log-collector.alloy`、`trace-gateway.alloy`、`cpp-log-sidecar.alloy`）都过一遍 `alloy fmt`。
- 生成器：`unified_output_test.go` 加 `TestPruneUnifiedGoExcludedDirsDropsOnlyTheListedTopLevelDirectories`，只删名单里的顶层目录，同名的子目录不动。

**端到端**：本机起服，机器人登录一次，用 `trace_id` 查询，核对 §10.1 第 7 批的验收；再按 AGENTS §6 跑一轮登录压测，出对比表。阶段三另核对：`dev.bat obs` 之后登录一次，在 Tempo 里按日志上的 trace_id 查得到三种语言的 span，父子关系连成一棵树（gate 的客户端消息根下面是 scene 的 server span）；Loki 与 Tempo 两个方向的跳转可用；关掉观测台，各进程照常服务，C++ 的 `spans_dropped_total{reason="export_failed"}` 上涨、只打一行 WARN。

## 12. 双版本（AGENTS §12）

- 本文不改客户端契约，两版不需要同批改。
- Java 版服务器（`xuanming-server-mmo`）守同一份约定（§3：`traceparent`、三个日志字段、开根规则与信任边界），在它自己的内部 RPC、Kafka 和日志上实现。状态：**待做**。本仓落码完成后，按 AGENTS §12 在 Java 仓的 `PARITY.md` 登记。
- 阶段三的 span 导出同样只登记待做（2026-11-19 记进 Java 仓 `PARITY.md`）：Java 版用 OTLP 送采集器，span 名、类型与尾部采样口径照 §10.3。

## 13. 定案（原待定项，2026-11-12 按标准做法定）

1. **trace_id 不回给客户端。**
   - 客服查问题按 `player_id` 加时间窗：C++ 的每行日志、Go 带 ctx 的 handler 日志都带 player_id，看板有 player_id 过滤框（§9.3）。
   - gate 对每条客户端消息开根（§3.3），一个玩家的一次会话本来就是许多条 trace，稳定的检索键是玩家 id，不是某一条 trace_id。
   - W3C Trace Context 规定的是上下文怎么往下游传，回传给调用方不是必需项。
   - 回 trace_id 要改 `TipInfoMessage` 这个客户端契约，两版服务器和 Unity 客户端都得同批改，换来的只是省掉一次按玩家查。客户端契约保持不变（§2）。
2. **阶段三 C++ 用 OTLP/HTTP（protobuf 编码）直送本机 Alloy。** 导出器写在 muduo 上，攒批参数取 OTel 规范默认值（§10.3），挂在节点的主 EventLoop 上。原定跑在单独的导出线程里。2026-11-19 负责人提出 C++ 节点除主线程不再开线程，盘点时曾同意追踪导出线程保留，理由是主机名解析会阻塞、编码会占主线程 CPU；同日导出器改挂主 EventLoop，主机名改在启动时解析一次，负责人被告知后没有异议。之后 AGENTS.md §9 定下「C++ 节点自己的代码不新起线程」，线程清单守卫 `tools/scripts/tests/test_cpp_thread_sources.py` 不列它。主线程上多的只有每批的编码。
3. **尾部采样：有错误的 trace 全留，总耗时 ≥ 1 秒的全留，其余按 trace_id 留 10%；头部一律全采**（§10.3）。
4. **`error_reporter`（#250）的事件带 `trace_id` / `span_id` / `player_id`**（2026-11-12 已落码，未编译）。录入时取当前线程的上下文；SIGUSR2 转储的 JSONL 按「有值才写」输出，`player_id` 写成十进制字符串（`error_reporter.h`，用例见 §11）。拿转储里的 trace_id 就能在 Loki 查到这次请求在各服务的日志。

## 14. 参考

- W3C Trace Context：https://www.w3.org/TR/trace-context/
- OpenTelemetry：https://opentelemetry.io
- todo.md #152（本题）、#27（线上快速定位）、#250（错误聚合）
- 代码：`cpp/libs/engine/core/tracing/trace_context.h`、`cpp/libs/engine/thread_context/trace_context_tls.{h,cpp}`、`cpp/libs/engine/core/network/rpc_channel.cpp`、`cpp/libs/engine/muduo_grpc/{channel,server}.cpp`、`cpp/libs/engine/infra/messaging/kafka/`、`deploy/observability/alloy/config.alloy`
- 阶段三：`cpp/libs/engine/core/tracing/{span_record.h,span_export_queue,otlp_trace_encoder,otlp_http,otlp_span_exporter}`、`proto/opentelemetry/`、`deploy/observability/tempo/`、`deploy/k8s/manifests/infra/{pod-log-collector,tempo}.yaml`
- OTLP 规范（OTLP/HTTP 与 BatchSpanProcessor 默认值）：https://opentelemetry.io/docs/specs/otlp/ 、https://opentelemetry.io/docs/specs/otel/trace/sdk/#batching-processor
