# 节点间 muduo RPC:每次调用的回调、延后回包与完整的完成语义(RpcChannel 改造)

> 状态:**批 1–5 已实施,未编译,待 Gemini 验证**(2026-10-15,Claude)。用户授权实施到第 5 批,升级口径选「同 zone 停服一次切换」;
> 实施与本文的偏离、未做项与验证步骤见 §18。批 6(玩家回包死链)与 gRPC 每次调用回调见 §19(2026-10-15 续,未编译)。**批 7 与剩余调用点迁移已实施,见 §20**(2026-10-16;两步都已 regen,`message_id.txt` 共 8 条墓碑;生成器测试随 Codex 后续验证通过;C++ 第一步随 Codex 整组串行构建编过,第二步之后的整解构建被无关的 `world.cpp` 缺 include 阻断;C++ 专项测试都未跑,见 §20.7);任务来源是交接 `docs/handoff/rpc-channel-batch7-handoff-20261015.md`（已清理，见 `ccf2840b2`）。
> 本文不引用此前任何会话的方案为既定结论;`build/rpc-lambda-tools/`(被 .gitignore 忽略的早先尝试)不是本设计的一部分。
> 事实核对基线:`54c9d775d`(2026-10-15 03:08)。行号以该提交为准,并发会话仍在改 gate 相关文件,动手前须重新核对。

## 0. 一句话

把本仓自写的 `GameChannel` 按 muduo 原版 `RpcChannel` 的结构补完:信封加调用号 `id`,每次调用登记一个 `OutstandingCall`
(带调用方自己的 lambda),服务端拿到一个真正能用的 `done`;再补上原版缺的四样——超时、断连/销毁/关机时让在途调用以失败完成、
把对端错误交给调用方、全部生命周期只用 weak。按 message_id 的全局回包表(`gRpcResponseDispatcher` / rpc_replies)随之退场;
`GateHandler::RoutePlayerMessage` 一族不改造,改为显式拒绝。

## 1. 现状(为什么要改)

节点间 RPC0(`GameChannel` + `GameRpcMessage`,帧格式 `长度 | "RPC0" | payload | adler32`)今天只承载一条边:
gate 出站 `RpcClient` ↔ scene 入站 `RpcServer`,**双向**(gate 把 `GateHandler` 注册在出站 RpcClient 上,scene 经 `RpcSession` 反向调用,
`node_connector.cpp:129-144`)。battle 不说 RPC0(端口给了 `BattleClientEdge`),scene 没有出站 TcpClient(`scene/main.cpp:85-87`)。
所有 channel 操作都已在节点唯一的 EventLoop 上(无 `setThreadNum`;gRPC / Kafka 经 runInLoop / queueInLoop 回 loop),只是从未断言。

缺陷(逐条有代码证据,见附录 A):

1. **没有调用号**:`GameRpcMessage` 只有 `type/request/response/error/message_id`(`proto/common/base/rpc_message.proto:24-31`)。
   回包按 message_id 投给进程级 `gRpcResponseDispatcher`(`game_channel.cpp:97,408`),同一方法并发调用无法区分,调用方上下文只能靠对端回显业务字段找回
   (`scene_response_handler.cpp:60-87` 靠 `session_id`,且不防 session 号回绕串号)。
2. **是否回包由服务端响应内容决定**:Empty 或 0 字节不回(`game_channel.cpp:488-495`)。
3. **服务端只能同步完成**:`done` 恒为 nullptr,CallMethod 一返回就发(`:486`)。A→B→C 只能写成"先回受理、后推送",
   `RoutePlayerMessage` 更是"B 在转发给 C 的同一刻就把镜像应答回给 A"(`gate_service_handler.cpp:149-215`)。
4. **失败全部静默**:RPC_ERROR 只记日志(`:342-379`);未连接 / 锁不住连接 / 序列化失败只打日志(`rpc_client.h:93-115`、`game_channel.cpp:121-131`)。
5. **没有超时**;断连、节点摘除、关机都不完成任何在途调用。
6. **空槽消息号可打崩节点**:message_id 3(`dbTest`)在 `gRpcMethodRegistry` 里 `serviceName == nullptr`(DB 域被跳过,
   `rpc_event_registry.h:12`),`IsValidMessageId` 只查越界(`game_channel.cpp:135-144`),随后用 nullptr 构造 `std::string`
   (`:455-456,:511-513,:356-358`)——任何能连上节点间端口的进程发一帧就能触发 UB。`scene_handler.cpp` 的 `gPlayerService.find(serviceName)` 同类。

真正带业务的回包只有 3 个:gate 的 `OnSceneProcessClientPlayerMessageReply`(回推客户端)、gate 的 `OnSceneNodeHandshakeReply`、
scene 的 `OnGateNodeHandshakeReply`(不可达:scene 从不发 GateNodeHandshake)。其余 rpc_replies 全是空壳。

## 2. 目标与非目标

目标(用户约束):只改 C++,继续用现有生成器(`tools/proto_generator/protogen`,改其模板/谓词属于"使用");channel 操作同一线程;
每次调用独立 lambda 并保留该次上下文;A→B→C 不阻塞 EventLoop;超时 / 错误 / 断连 / 生命周期完整,不重复完成、不误处理迟到回包;
muduo 原版概念沿用原名。

非目标(本轮不做,§14 登记为后续):

- 玩家级 handler 的延后完成:`PlayerService::CallMethod(method, player, req, resp)` 没有 controller / done
  (`player_service_interface.h:15-18`),需改 `player_service_gen.go`,另起设计。本轮 A→B→C 只覆盖**节点级** handler。
- 生成的 gRPC 异步客户端的每次调用回调(今天是按方法的全局 handler + 文件级 deadline)。B 的下游若是 gRPC,本轮只能自建
  "关联号 → RpcDoneCallback"表(§8.4)。
- 跨节点 trace 传播、跨跳传递剩余预算(线上字段)。

## 3. 命名对照(沿用 muduo / muduo-protorpc 原名)

| muduo 原名 | 本仓 | 备注 |
|---|---|---|
| `RpcChannel` | `::RpcChannel`(`GameChannel` 改名;`network/rpc_channel.{h,cpp}`) | 全局命名空间,同 `::RpcController` 先例;**不继承** `google::protobuf::RpcChannel`(§4.6)。`rpc_server.cc` 在 `namespace muduo::net` 里,一律写 `::RpcChannel`;禁止 include `muduo/net/protorpc/RpcChannel.h`(未编译但同名) |
| `CallMethod` | `RpcChannel::CallMethod` | 需要应答的调用 |
| `id` / `id_` | 信封 `id`;`RpcChannel::id_` | 每 channel 单调、从 1 开始、恒非 0 |
| `outstandings_` / `OutstandingCall` | 同名 | 表的实现复用 `InflightIndex`(§4.3) |
| `done`(客户端)/ `ClientDoneCallback` | `ClientDoneCallback` | muduo-protorpc cpp11 名;签名多一个 `RpcStatus`(原版无法表达失败) |
| `done`(服务端)/ `doneCallback` / `RpcDoneCallback` | 生成签名里的 `Closure* done` 改为**真正可用**;`RpcChannel::DoneCallback(...)`(私有,按原 id 回包);`RpcDoneCallback`(延后完成句柄) | 形状偏离:cpp11 的 `RpcDoneCallback` 是 `std::function<void(const Message*)>`,本仓是带 `Run()` 的可拷贝句柄 |
| `onMessage` → `onRpcMessage` | `OnMessage` → `OnRpcMessage`(原 `HandleIncomingMessage` / `HandleRpcMessage`) | |
| `callServiceMethod` | `CallServiceMethod`(原 `ProcessMessage`) | |
| `onDisconnect` | `OnDisconnect` | 原版只有 `//FIXME:`,这里实现 |
| `setConnection` / `setServices` / `services_` | 由构造参数给定(每连接一个 channel,§6.1) | |
| `noreturn`(muduo-protorpc rpc2 方法选项) | `SendRequest`(信封 id=0) | 按**次**决定,不按方法 |
| `Stub` | 生成器产出的方法 tag(§10),不另生成 Stub 类 | 不叫 `<Svc>Stub`:与 protobuf 的 `<Svc>_Stub` 只差一个下划线 |
| `ErrorCode` / `TIMEOUT` … | 线上仍是 `GameErrorCode`;本地完成状态是 `RpcStatus` | 避开 Windows `ERROR` / `NO_ERROR` 宏 |

## 4. 契约

### 4.1 线格式(`proto/common/base/rpc_message.proto`)

```proto
enum GameMessageType {
  REQUEST = 0;
  RESPONSE = 1;
  reserved 2, 3;
  reserved "RPC_CLIENT_REQUEST", "NODE_ROUTE";   // 2026-10 删除:前者从未发送,后者接收端是空函数;不得复用
  RPC_ERROR = 4;                                 // 框架或 handler 拒绝本次调用;回显请求的 id 与 message_id
}
enum GameErrorCode {
  RPC_NO_ERROR = 0; WRONG_PROTO = 1; NO_SERVICE = 2; NO_METHOD = 3; INVALID_REQUEST = 4;
  INVALID_RESPONSE = 5;   // 线上不发;本地状态见 RpcStatusCode
  TIMEOUT = 6;            // 线上不发;本地状态见 RpcStatusCode
  HANDLER_FAILED = 7;     // handler 显式失败(controller->SetFailed / RpcDoneCallback::Fail):handler 已运行
  REPLY_DROPPED = 8;      // handler 接管 done 后未完成即释放:结果未知
  KILL_SWITCH_DENIED = 9; // 2026-11-12:被热关停规则拒绝,派发前拒绝、确定未执行(rpc-kill-switch.md)
}
message GameRpcMessage {
  GameMessageType type = 1; bytes request = 2; bytes response = 3; GameErrorCode error = 4; uint32 message_id = 5;
  uint64 id = 6;          // 调用号(= muduo RpcMessage.id):发起方 channel 内单调递增、从 1 开始;0 = 单向
  // 链路追踪(distributed-tracing.md §5.2):只在 REQUEST 上填,全 0 = 没有 trace
  fixed64 trace_id_hi = 7; fixed64 trace_id_lo = 8; fixed64 parent_span_id = 9; uint32 trace_flags = 10;
}
```

- 字段号:1–5 已占,原版的 `fixed64 id = 2` 不能照搬,取 6(AGENTS §4.3 不复用)。类型 uint64 varint:uint32 按 5 万次/s 约 24h 回绕;
  不用 fixed64 是因为本仓不做 balancer_raw 式原地改写 id,varint 小号只占 1–3 字节;id=0 时 proto3 不序列化,单向推送(AOI 广播是最大流量路径)零开销。
- 字段 7–10(2026-11-10 起,未编译验证):W3C trace-context 的二进制形态,读写只经 `network/rpc_trace_envelope.h`。
  - 发送方(`CallMethodWithResponseType`、`SendRequest`)在 REQUEST 上写发起时的当前 trace;RESPONSE / RPC_ERROR / HEARTBEAT 不写,回包由调用方恢复自己捕获的上下文。
  - 服务端派发(`CallServiceMethod` 开头的 `tracing::ScopedIncoming`)时,合法就在它下面建子 span;不合法(trace_id 全 0 或 parent_span_id 为 0)就开新根,照常派发,绝不据此拒绝。
  - 开销:全 0 时 proto3 不编码,没有 trace 的帧不多一个字节;有 trace 时多 29 字节。这里用 fixed64,与上一条 id 用 varint 的理由相反:trace 是随机值,varint 要 9–10 字节,fixed64 恒为 8 字节。
  - 细节见 [distributed-tracing.md](distributed-tracing.md) §5.2。
- **REQUEST `id != 0`:服务端必须恰好回一帧**——成功回 RESPONSE(同 id、同 message_id;Empty / 0 字节响应也回),失败回 RPC_ERROR(同 id、同 message_id + error)。
- **REQUEST `id == 0`:单向**(调用方声明不要应答,按次决定)。终态:服务端永不回 RESPONSE / RPC_ERROR,只计数。
  过渡期(§11):服务端对 id==0 保持旧规则(响应非 Empty 且非 0 字节才回、回包不带 id),只为服务尚未迁移的调用方;收口批删除。
- RESPONSE / RPC_ERROR:`id != 0` → 查本端 `outstandings_`;查不到 = 迟到 / 未知,丢弃并计数。`message_id` 与登记的不一致 → 以 `kInvalidResponse` 完成(纵深防御),
  解析一律按**登记的** messageId 取响应原型。`id == 0` → 旧对端或旧调用方的回包,过渡期交给旧的按 message_id 分发,收口后丢弃并计数。
- 未知 `type`(含 2、3):计数、限频告警、丢弃,不断连。
- 这是 C++ 节点内部信封,不是客户端契约(client↔gate 用 `ProtobufCodec`;robot 用 TcpCodec;Go 只有生成物;Java `NodeLinkCodec` 注明与 RPC0 不兼容)。
  改 proto 会连带重生成 C++ pb、`go/proto` 与 `robot/vendor` 的 `.pb.go`、`generated/` 下 4 份镜像——生成连带,不是 Go 业务改动。
  同批删除无人引用的陈旧副本 `cpp/libs/engine/core/network/game_rpc.proto`。

### 4.2 线程

`RpcChannel` 的公开入口(`CallMethod` / `SendRequest` / `OnMessage` / `OnDisconnect` / `Close` / `RpcDoneCallback::Run/Fail` / 超时 tick)
一律 `loop_.assertInLoopThread()`(muduo 的实现不受 NDEBUG 影响,Release 下同样 LOG_FATAL)。去掉原版 `MutexLock` / `AtomicInt64`。
**析构函数里不断言、不 LOG_FATAL**(§6.4)。`loop_` 是构造时注入的 `muduo::net::EventLoop&`(引用成员,裸指针门禁不拦;出站取 `*client_.getLoop()`,入站取 `*conn->getLoop()`)。
channel 必须由 shared_ptr 持有(私有构造 + `static Create(...)`,照 `muduo_grpc::Channel`)。

### 4.3 客户端:CallMethod / SendRequest

```cpp
enum class RpcStatusCode : uint8_t {
    kOk,
    kNotSent,          // 本地确定未发出:未连接 / 通道已关闭 / 在途已满 / 消息号不可派发 / 类型与注册表不符 / 序列化失败 —— 确定未执行
    kRemoteRejected,   // 对端 RPC_ERROR:NO_SERVICE / NO_METHOD / INVALID_REQUEST / WRONG_PROTO —— 派发前拒绝,确定未执行
    kRemoteFailed,     // 对端 RPC_ERROR:HANDLER_FAILED —— handler 已运行并显式失败
    kReplyDropped,     // 对端 RPC_ERROR:REPLY_DROPPED —— 结果未知
    kTimeout,          // 结果未知
    kDisconnected,     // 在途期间连接断开 —— 结果未知
    kChannelClosed,    // 通道销毁 / 节点关机 —— 结果未知
    kInvalidResponse,  // 回包解析失败或 message_id 不符 —— 结果未知
    kCount
};
// 平铺名字表 + static_assert(std::size(kRpcStatusCodeNames) == kCount)(AGENTS §11.2,不用 X-macro)

class RpcStatus {
public:
    bool ok() const;
    RpcStatusCode code() const;
    GameErrorCode remoteError() const;     // 仅 kRemote* / kReplyDropped 有意义
    bool DefinitelyNotExecuted() const;    // kNotSent / kRemoteRejected:可安全重试
    bool OutcomeUnknown() const;           // kTimeout / kDisconnected / kChannelClosed / kInvalidResponse / kReplyDropped
};

using ClientDoneCallback = std::function<void(const RpcStatus&, const MessagePtr& response)>;

struct RpcCallOptions { std::chrono::milliseconds timeout{kDefaultRpcCallTimeout}; };   // 必须 > 0;没有"不限时"

// 发起需要应答的调用。done 恰好被调用一次,并且**永不**在 CallMethod 返回之前被调用(本地失败也经 queueInLoop 投递)。
void CallMethod(uint32_t messageId, const ProtobufMessage& request, ClientDoneCallback done, const RpcCallOptions& = {});
template <typename Method, typename Done>   // Method = 生成的方法 tag(§10);Done: void(const RpcStatus&, const std::shared_ptr<typename Method::Response>&)
void CallMethod(const typename Method::Request& request, Done&& done, const RpcCallOptions& = {});

// 单向(id = 0):调用方声明不要应答。返回是否已交给连接(之后不保证送达)。不加 [[nodiscard]]:推送方拿到 false 也无事可做,失败内部计数 + 限频日志。
bool SendRequest(uint32_t messageId, const ProtobufMessage& request);
template <typename Method> bool SendRequest(const typename Method::Request& request);
```

调用方契约(写进头文件注释):

- (a) `response != nullptr` ⇔ `status.ok()`;失败路径不得解引用 response。
- (b) done 只在 loop 线程执行;捕获**值与 weak**(session_id、incarnation、实体 id + 版本、`weak_ptr<RpcClient>`),执行时重新查找、`try_get` 校验。
  不捕获 `RpcChannelPtr`、`TcpConnectionPtr`、controller、request/response 裸指针,不捕获可能先于它析构的对象的 `this`。
- (c) RESPONSE / RPC_ERROR 的 done 在该连接的 I/O 回调栈上**同步**执行(保持同一连接内"回包与后续请求"的处理顺序,今天的 rpc_replies 也是同步);
  在其中**不得同步销毁**本 channel 所属的 RpcClient 或摘节点(与 handler 侧既有规则一致,`rpc_controller.h:36-38`),需要时 queueInLoop。
- (d) 失败语义沿用 gRPC 口径"传输失败 = 结果未知"(`grpc-muduo-transport.md` §16.2):`OutcomeUnknown()` 时只释放本地在途状态、提示客户端、重试幂等操作,
  不得当作"对端拒绝"去改权威状态;`DefinitelyNotExecuted()` 可安全重试。RPC 层不自动重试。
- (e) "恰好一次"的唯一例外:EventLoop 已退出后才析构的 channel,在途 done 随容器销毁而不调用(§6.4)。所以不得把资源释放只挂在 done 上;
  也因此 **gRPC sync handler 不得用 future 阻塞等待一次 RPC0 调用的结果**(事故 §7.13 的同形)。
- (f) typed 版本在调用时校验 `Method::Response::descriptor()` 与注册表 `responseProto` 一致,完成时 `static_pointer_cast`;`Done` 必须可拷贝构造(`std::function`)。

**与 `muduo_grpc::Channel` 对齐**:同为"恰好一次 + 永不在调用栈内同步回调 + 本地失败也经 queueInLoop"(`muduo_grpc/channel.h:5-12`),
调用方只需写一条失败路径、没有重入。代价是本地失败多一次闭包分配(重连窗口内每条客户端消息一次),可接受。

`RpcClient` / `RpcSession` 只是薄壳:转发同名 `CallMethod` / `SendRequest`;当前没有 channel(未连接)时 `CallMethod` 经 `client_.getLoop()` 投递 `kNotSent`。
删除 `CallRemoteMethod`(名字暗示有应答,线上却与 `SendRequest` 完全相同,`game_channel.cpp:280-305`)、`RouteMessageToNode`、`SendRouteResponse`。

### 4.4 恰好一次

`outstandings_` 用 `InflightIndex<OutstandingCall>`——把 `gate_lane::InflightIndex`(`router_lane.h:126-214`:unordered_map + 惰性删除的最小堆,
`Extract` 恰好一次、`ExtractExpired(now)` 按截止先后)原样上移到 engine/core(只依赖 STL),gate_lane 以别名沿用,新增 `ExtractAll()`。
不另写第三套在途表(AGENTS §11.5.2;`muduo_grpc::Channel` 的 `calls_ + deadlines_` 可在其作者同意后迁过来,§14)。

```cpp
struct OutstandingCall {
    SteadyTime expiresAt;            // InflightIndex 要求的成员
    uint32_t messageId;
    ClientDoneCallback done;
    tracing::TraceContext trace;     // 发起时的 trace,回调前恢复
};
```

唯一完成出口 `CompleteCall(id, status, response)`:`outstandings_.Extract(id)` 成功 → **之后**才在 `tracing::ScopedSpan(call.trace)` 内调用 `done`。
取不到就什么都不做。不依赖定时器 cancel(Linux 上游 muduo 同批取消不拦截,`third_party/muduo/muduo/net/TimerQueue.cc:191-194`),
不依赖"I/O 先于定时器"的顺序(Windows 是 I/O → timer → pending,Linux 不定)。done 中可重入 `CallMethod`(新 id 不在正在处理的批次里)。

| 完成路径 | 状态 | 在哪执行 |
|---|---|---|
| RESPONSE 命中 | `kOk`;解析失败 / message_id 不符 → `kInvalidResponse` | 同步,`OnRpcMessage` 栈 |
| RPC_ERROR 命中 | 按 error 映射 `kRemoteRejected` / `kRemoteFailed` / `kReplyDropped` | 同步,`OnRpcMessage` 栈 |
| 超时 tick | `kTimeout` | 同步,定时器栈(先把过期前缀整批摘出,再逐个回调) |
| 本地失败(CallMethod 内) | `kNotSent` | `queueInLoop` |
| `OnDisconnect` | `kDisconnected` | 同步 `ExtractAll`,回调整批 `queueInLoop`(避开 DOWN 栈与 `RemoveRpcSessionsBoundTo` 遍历 registry 的栈) |
| `Close()` / `~RpcChannel` | `kChannelClosed` | 同上;析构见 §6.4 |

### 4.5 超时

- 截止时刻 `steady_clock`(AGENTS §11.3),muduo 定时器只负责唤醒。
- 每 channel 一个**惰性 tick**:有在途调用时 `runAfter(0.1s)`,触发后 `SweepTimeouts(now)`,仍有在途且未关闭才续挂;**从不 cancel**。
  tick 只捕获 `weak_ptr<RpcChannel>`,channel 没了 lock 失败即结束。不用"每调用一个 muduo Timer"(每次 new Timer + 两次 std::set 操作,
  且 gate 每条请求类客户端消息都是一次调用)。精度 ±100ms,RPC 超时是秒级;短于 100ms 的超时精度不保证。
- ~~墙钟回拨会推迟 tick 唤醒(muduo Timestamp 是 gettimeofday)——引擎级残余,与 `RunAtMonotonic` 已登记的同一残余(`player_lifecycle.cpp:371-382`),本轮不解决;~~
  *(2026-10-16:muduo `TimerQueue` 已改按单调时钟到期,此残余消除,见 [muduo-timer-cancellation-hazards.md](muduo-timer-cancellation-hazards.md)「定时器时钟」。)*
  计 `max_sweep_lateness_ms`(发现过期时刻 − 截止时刻)用以区分 loop 积压与时钟问题。
- 测试接缝:`SweepTimeouts(SteadyTime now)` 公开(loop 线程调用),单测不依赖墙钟:CallMethod 前后取 t0/t1,真实截止必在 `[t0+T, t1+T]`;
  `SweepTimeouts(t0+T-1ns)` 必不过期、`SweepTimeouts(t1+T)` 必过期;用例超时一律设 1h,真实 tick 永不误触发。
- 数值(命名常量,注释写推导):`kDefaultRpcCallTimeout = 10s`(与 gRPC `kDefaultGrpcCallDeadlineMs` 同值);
  `kGateToSceneClientCallTimeout = 12s`,不变式 **I5**:scene 客户端消息 handler 在回包前会等待的下游的最大 deadline + 1000 ≤ T ≤ 客户端请求超时(15000)− 1000
  (2026-11-11 订正:原写「scene 侧下游最大 deadline(10000)」,scene 已直连 PlayerStore(14000)等下游,按字面不再成立;PlayerStore 不得在客户端 handler 里等待,
  适用范围与约束见 `client-request-ordering.md` §5.2 I5)
  (对齐 `client-request-ordering.md` §5 的 I4;登记 I5 由该文档 owner 同意后补);`kNodeHandshakeCallTimeout = 3s`(今天握手按 0.5s 节奏重试)。
  A→B→C:`T(B→C) + B 自身处理 < T(A→B)`,否则 B 的回复到 A 时已过期,只会被计数丢弃(结果未知,与 gRPC 口径一致)。
- 每 channel 在途上限 `kMaxOutstandingCalls = 65536`(与 `muduo_grpc::ChannelOptions::maxOutstandingCalls` 同值),超限 `kNotSent` 并计数。

### 4.6 为什么不继承 `google::protobuf::RpcChannel`、不用生成的 `<Svc>_Stub`

protobuf 的 `CallMethod(method, controller, request, response*, Closure*)` 是"调用方拥有 response 裸指针 + 自删除 Closure",失败只能经 controller;
Stub 按 `MethodDescriptor` 调用,本仓线上用的是 message_id,还得另建反查表;muduo-protorpc 的 cpp11 分支自己也改成了 `std::function`。
同时支持两套会让"恰好一次"的证明翻倍,而生成的 Stub 全仓无人使用(YAGNI)。

## 5. 服务端:默认同步,显式接管 `done`(A→B→C)

### 5.1 派发

`CallServiceMethod` 在栈上构造 `RpcController`(仍是本次派发的 ctx,仍不可存储)和一个栈上的 `DoneClosure`(继承 `::google::protobuf::Closure`),
把 `done` 作为**非空**参数传给 `service->CallMethod`。CallMethod 返回后:若 handler 既没有同步 `done->Run()`、也没有接管(Adopt),框架立即完成。
既有 24 个节点间 handler 不碰 done,"返回即回包"零改动;`GmGracefulShutdown` 依赖的"回包先于 queueInLoop(Shutdown)"时序不变。
同步路径零额外分配(DoneClosure 在栈上,只有 Adopt 才分配共享状态)。

完成规则(`id != 0`):`controller.Failed()` → RPC_ERROR(HANDLER_FAILED);否则 RESPONSE(必回,Empty / 0 字节也回)。修掉"必回之后 `SetFailed` 被忽略 → fail-open"
(`battle_handler.cpp:33-41` 是先例)。`id == 0`:过渡期按旧规则,收口后不回。

派发前的拒绝(`IsDispatchableMessageId`:越界或注册表空槽 → INVALID_REQUEST;无服务 → NO_SERVICE;无方法 → NO_METHOD;解析失败 → INVALID_REQUEST)
都回显 id。修掉 §1 第 6 条的空槽崩溃。

### 5.2 `RpcDoneCallback`

```cpp
class RpcDoneCallback {                      // 可拷贝:内部 shared_ptr<State>,所有副本共享一个完成标记
public:
    static RpcDoneCallback Adopt(::google::protobuf::Closure* done);   // 只能在 handler 同步栈内对本次派发的 done 调用;异类 / nullptr → LOG_FATAL
    template <typename Response> Response& response() const;            // 完成前有效;descriptor 不符 → LOG_FATAL
    void Run() const;                                                    // 回 RESPONSE(muduo doneCallback 语义);第二次起吞掉并计数
    void Fail() const;                                                   // 回 RPC_ERROR(HANDLER_FAILED)
    bool IsCallerConnected() const;                                      // A 已断开时 B 可提前止损
};
```

- State 持 `weak_ptr<RpcChannel>`、id、messageId、request / response 的 `MessagePtr`(保活 handler 拿到的裸指针)、trace、完成标记。
  **绝不持有**强 `TcpConnectionPtr` / 强 `RpcChannelPtr`(§11.7)。每连接一个 channel(§6.1),所以 channel 的 weak 就等价于"请求进来的那条连接":
  重连之后旧 channel 已死,`Run()` lock 失败即丢弃——迟到回复不可能落到新连接上、被对端新 channel 里同号的调用误认领。
- `Run()` / `Fail()` 发包条件:channel.lock() 成功且其连接仍 connected;否则丢弃并计数。`Close()`(关机)之后仍允许发,让 B 能把结果回给 A。
- 最后一个副本析构仍未完成:`id != 0` 时回 RPC_ERROR(REPLY_DROPPED)(A 立即失败而不是等超时);`id == 0` 时什么都不发。
  只在 `EventLoop::getEventLoopOfCurrentThread() == &loop`(只比地址)时发包,否则静默计数——析构可能发生在 `~EventLoop` 丢弃闭包、thread_local 析构等任意栈上。`noexcept`,不 LOG_FATAL。
- Adopt 多次返回同一状态的副本。handler 在 Adopt 之后**同步**失败:先写 `response<T>()` 业务码再 `Run()`,不要直接 return(否则只剩 REPLY_DROPPED,业务码丢失)。
- `CallMethod` 的 done 若按值捕获了 reply,而 CallMethod 本地失败——done 仍会(经 queueInLoop)被调用一次,reply 照常在 lambda 里完成;不存在"done 被就地析构"的路径。
- 延后完成路径直接写本次 `response<T>().mutable_error_message()`，同步路径直接写本次 response。请求级全局 tip 已移除，`Run()` 不再读取或清理其它请求的拒绝状态；生成层对每个非 `Empty` 应答静态约束其 `error_message` 字段类型。
- Defer 不提供次序保证:某条消息一旦接管,同会话后续同步消息会先回包。需要串行时用业务在途闸(`IsSceneChangeBusy` 写法)。
- 第一个生产调用方(2026-12-18):scene 入口把按队伍名单放行或定价的客户端请求扣住,先读组队权威再派发
  (`scene_handler.cpp` 的 `HoldForReadsBeforeDispatch`,2026-12-21 前叫 `HoldForTeamRosterRead`;[team-system.md](./team-system.md) §F.2 末)。它不靠本句柄保序:
  客户端请求的先后由 gate 的场景 lane 单飞保证,扣着的那条没回包之前同一会话后面的请求不会发过来。
- `RpcController` 契约不变(栈上、不可存储);它的路由 / 会话字段(零读写者)删除。

### 5.3 A→B→C 写法(B = 节点级 handler,守护段内)

```cpp
void SomeHandler::Foo(::google::protobuf::RpcController* controller, const ::FooRequest* request,
                      ::FooResponse* response, ::google::protobuf::Closure* done)
{
    ///<<< BEGIN WRITING YOUR CODE
    if (!Validate(*request)) { response->mutable_error_message()->set_id(kParamError); return; }   // 未接管:框架立即回

    const auto reply = RpcDoneCallback::Adopt(done);                       // 返回后框架不再自动回包
    gateSession->CallMethod<GateBarRpc>(MakeBarRequest(*request),
        [reply, playerId = request->player_id()](const RpcStatus& status, const std::shared_ptr<::BarResponse>& bar)
        {
            auto& out = reply.response<::FooResponse>();
            if (!status.ok()) { out.mutable_error_message()->set_id(kServiceUnavailable); reply.Run(); return; }   // C 失败也必须完成
            if (tlsEcs.GetPlayer(playerId) == entt::null) { out.mutable_error_message()->set_id(kPlayerOffline); reply.Run(); return; }
            /* B 继续自己的业务 */
            reply.Run();                                                    // 回 A;A 的 lambda 随后继续
        },
        RpcCallOptions{.timeout = kFooDownstreamTimeout});                 // 小于 A→B 的超时
    ///<<< END WRITING YOUR CODE
}
```

等待 C 期间 handler 早已返回,EventLoop 照常处理其他消息。今天的拓扑里 RPC0 的 A→B→C 实例是 gate₁ → scene → gate₂(scene 经 gate₂ 的 `RpcSession` 调用);
下游是 gRPC / Redis / 定时器时同样持有 `reply` 完成(gRPC 见 §8.4)。

## 6. 断连、销毁、关机

### 6.1 出站也改成每连接一个 channel

今天出站 RpcClient 终身复用一个 channel、每次 UP 只换连接(`rpc_client.h:26,165`),带来两个问题:旧连接的在途调用要在 DOWN 时手动清;
gate 作为服务端延后回包时会用新连接回旧 id(对端新 channel 的 id 从 1 重来,可能静默错投)。改成与入站 RpcServer 对称:

- UP:`channel_ = RpcChannel::Create(*client_.getLoop(), conn, services_ 的拷贝)`,并 `conn->setMessageCallback(...)` 绑 `weak_ptr<RpcChannel>`,lock 后派发。
  消息回调只在取 channel 时持有 RpcClient,派发期间不强持它 —— 这只是为了不延长 RpcClient 的寿命;在连接 / 消息回调栈上同步销毁 RpcClient
  仍然禁止(muduo 回调期间自己就持着连接的强引用:handleRead 的 shared_from_this 临时量 + Channel 的 tie guard,`~TcpClient` 必然看到 use_count>1、
  跳过 forceClose,重现 `TcpConnection.cc:71` 事故),摘节点一律 queueInLoop(§4.3 契约 (c))。
- DOWN:`channel_->OnDisconnect(); channel_.reset();`。`connected()` = `channel_ != nullptr`。
- 服务表改为 channel 自持拷贝(1–3 项的 `std::map<std::string, Service*>`;Service 对象本身由节点长期持有),消除 `reference_wrapper` 借用
  ——那份借用在"channel 比 RpcClient 多活一会儿"(消息回调 lock 着)时会悬空(评审 R1)。

### 6.2 入站

`RpcServer::onConnection`:UP 时 messageCallback 从裸 `get_pointer(channel)`(`rpc_server.cc:66-67`)改为捕获 `weak_ptr<RpcChannel>`;
DOWN 时先 `OnDisconnect()` 再 `setContext(空)` 与 `RemoveRpcSessionsBoundTo`。DOWN 分支不得访问声明在 `tcpServer` 之后的 RpcServer 成员
(`~TcpServer` 会同步对每条连接执行 `connectDestroyed` 并以裸 this 回调 onConnection)。
`RpcSession` 改为持 `weak_ptr<RpcChannel>`(channel 归连接所有),`IsConnected()` = lock 成功且已连接。

### 6.3 销毁

节点摘除、同 uuid 重注册(`node_connector.cpp:122`)、Finalize 的 `clear<RpcClientPtr>` 都不经过 DOWN 回调(weak lock 失败进不了 onConnection),
由 `~RpcChannel` 兜底:表非空则整批以 `kChannelClosed` 失败(§6.4 的守卫)。

### 6.4 析构与 loop 存活

`~RpcChannel`:表空 → 什么都不做,不碰 loop。表非空 → 仅当 `EventLoop::getEventLoopOfCurrentThread() == &loop_` 时 `ExtractAll` 并 `queueInLoop` 批量失败;
否则(loop 已析构或不在 loop 线程)只计数 + 一行 ERROR,done 随容器销毁——这条路径只在关机收尾遗漏时出现,视为缺陷信号。

### 6.5 节点关机:两段式 Finalize

现状 `FinalizeShutdownInLoop` 同步执行 `tlsEcs.Clear()` 与 `logSystem.stop()` 之后才排两跳 quit(`node.cpp:1167-1236`),
所以任何在它之前或之中 `queueInLoop` 的失败回调(OnDisconnect / ~RpcChannel / muduo_grpc 的 UNAVAILABLE)都会跑在已清空的 ECS 与已停的日志之上;
Finalize 还可能从 drain 定时器进入,同一轮 I/O 阶段排进来的 DOWN 闭包同样落在拆除之后(评审 R1 blocker)。改为:

1. **阶段 0**(`FinalizeShutdownInLoop` 开头):取消各定时器 → `NodeUtils::CloseAllRpcChannels()`(遍历各 node registry 的 `RpcClientPtr` 与 `RpcSession`,
   对 channel `Close()`:置 closed、`ExtractAll`、queueInLoop 批量 `kChannelClosed`)→ `queueInLoop(FinalizeTeardownInLoop)` 后返回。
2. **阶段 1**(`FinalizeTeardownInLoop`):原有的 ReleaseNodeId → etcd → kafka → redis → clear<RpcClientPtr / MuduoGrpcChannelPtr> → tlsEcs.Clear → logSystem.stop → 两跳 quit。

FIFO 保证:阶段 0 之前已入队的 DOWN / 析构闭包、阶段 0 新入队的 Close 闭包,都在 ECS、Kafka、Redis、日志拆除之前执行;失败回调产生的 Kafka / Redis 工作还能被 flush,
B 回 A 的包也还能发出。契约写明:关机期间 done 里再 queueInLoop 的后续工作会落到拆除之后(两跳 quit 仍再排空一层),不要依赖。
建议(需 muduo_grpc 作者同意):把 `clear<MuduoGrpcChannelPtr>` 也挪进阶段 0,它的 UNAVAILABLE 回调有同一问题。
可选:把"在途调用数 + 未完成的 RpcDoneCallback 数为 0"接进 `SetShutdownDrainComplete` 谓词,让 B 在拆除前把 A 的回复发完。

已核实关机入口都在 loop 的安全栈上(admin RPC 经 queueInLoop、Linux 信号走 runEvery、Windows Ctrl 走跨线程 queueInLoop),两段式可行。
阶段 0 到拆除之间 loop 仍在转(另一会话加的 gRPC CQ 排空 `DrainGrpcClientsInLoop` 会把这段拉长):出站 `RpcClient` 在阶段 0 被关闭后,
enableRetry 重连建出的 channel 一出生就是关闭态(`RpcClient::CloseChannel` 置位),新连接上不会再登记在途调用。残余:这段窗口里对已关闭 channel
发起的 `CallMethod` 以 kNotSent 经 queueInLoop 投递,若排在拆除之后执行,回调里只能做 weak / try_get 查找(契约 (b) 本来就要求),不得依赖 ECS 与日志;
Finalize 之后 acceptor 仍在监听,新连入的入站连接会建出未关闭的 channel(今天 scene 侧只经它单向推送)——这是既有问题,只登记。

**2026-10-17 补:拆除前钩子(R7;已落码,未编译、未测试,待 Gemini 验证)**。阶段 1 多了一个业务钩子 `Node::SetBeforeTeardown(BeforeTeardownFn)`(`node.h`,`using BeforeTeardownFn = std::function<void(Node &)>`)。
`FinalizeTeardownInLoop` 在 `kafkaManager.Shutdown()`(producer 最后一次有界 flush)之后、`tlsRedis.Shutdown()` 之前调它,用成员 `beforeTeardownRan_` 保证每个 Node **只调一次**:
gRPC 本地延后完成未排空(`GrpcClientLocalCompletionsDrained()` 为假)时本函数会 `queueInLoop` 重入自身让一轮,重入时不再调钩子(`kafkaManager.Shutdown()` 重入只返回缓存结果,不再 flush)。
普通停机、身份冲突停机(冲突 drain 结束后走 `Shutdown()`)与 `~Node` 的兜底排空都经过 `FinalizeTeardownInLoop`,三条路都会调到它。调用时刻 Redis、ECS、节点注册表都还没拆,异步日志还在写文件;
钩子只用来停掉还会推进业务的定时器、把仍未落定的事打进日志,不得再发起需要等待的异步工作,也不得同步阻塞(`node.h` 的 `SetBeforeTeardown` 注释)。
目前只有 scene 设置了它(`cpp/nodes/scene/main.cpp`:`tlsRedisSystem.StopDbTaskDispatch()`,停 DBTask 回执 Pump 并打未落定玩家清单,见 [db-task-delivery-and-retention.md](db-task-delivery-and-retention.md) §A.5「停机」);gate / battle 没设,行为不变。
以现行代码为准,阶段 1 的实际顺序是 `kafkaManager.Shutdown()` → 拆除前钩子(只一次)→ `tlsRedis.Shutdown()` →(需要时让轮)→ `tlsNodeContextManager.Clear()` → `tlsEcs.Clear()` → `logSystem.stop()` → 两跳 quit。
上面第 2 条列的 ReleaseNodeId、etcd(`serviceDiscoveryManager.Shutdown()`)与 `clear<MuduoGrpcChannelPtr>`,现行代码里都已在阶段 0(`FinalizeShutdownInLoop`)执行。

## 7. 迟到回包与身份

- 迟到回包靠 §4.4 自然落空;id 每连接单调,旧连接的回包落不到新连接上。
- gate 回推客户端时按 `SessionInfo.incarnation`(`session_info_comp.h:85-87`,专为挡"session_id 被复用后的迟到旧回包")复核,而不是 playerId
  (绑定前 playerId 是 kInvalidGuid 会误杀)。复用 `client_request_lane.cpp` 的 `FindLiveSession(sessionId, incarnation)` / `SendEnvelope`(导出到公共头)。
- 目标绑定到具体 `RpcClient` / `RpcSession` 实例,不按 node_id 解析后长期挂起(node_id 可被新实例复用,`FindNodeEntityByNodeId` 线性扫描取第一个)。

## 8. 调用点迁移

### 8.1 gate → scene 客户端消息(`HandleTcpNodeMessage`)

> 2026-11-12 补:这条路径现在经过 gate 的会话场景 lane([client-scene-request-handoff-hold.md](./client-scene-request-handoff-hold.md))。`HandleTcpNodeMessage` 改成了 lane 的发送出口 `SendClientMessageToScene`,完成回调改交 `gate_scene_lane::OnSceneCallDone`(原 `ForwardSceneClientCallResult` 并入其中),lambda 只捕获 `{sessionId, incarnation, callSeq}`。请求-响应消息按会话单飞;「`ok` 但无内容」多了一种处置:scene 答复 `dispatch_verdict = RETRY_LATER` 时放回队头重投,其余照旧回 1003。下文其余内容不变。

按**内层**方法分流:`gRpcMethodRegistry[innerId].responseProto` 是 Empty(MoveStart / MoveStop / MoveSync 等,`player_movement.proto:106-108`)→ `SendRequest`(id=0):
不登记、不回包,线上与今天逐字节相同(`client-request-ordering.md` O2 的前提不变)。否则 `CallMethod<SceneProcessClientPlayerMessageRpc>`,
lambda 捕获 `{sessionId, incarnation, clientRequestId, innerMessageId}`:

- `ok` 且有 `message_content` → `FindLiveSession` 后原样下发;`ok` 但无内容(scene 早返回)→ 保持今天行为(不下发);
- 失败 → 回带请求 id 的信封 `MessageContent{id, message_id, error_message.id = kServiceUnavailable(1003)}`(与路由 lane、Java 后端失败同形),不再用不带 id 的 `SendTipToClient`;
  同一会话断连批量失败时限频合并。只用已有 tip 1003(fault=1);需要区分"结果未知"时在 `Tip.xlsx` 加行由导表器发号,禁止把 `RpcStatusCode` / `GameErrorCode` 写进 `TipInfoMessage.id`。
- 显式映射函数 `RpcStatus → tip` 一处定义;"调用结果 → 客户端"的落点与 gRPC 的 `gate_rpc_reply_bridge` 放在一起,保持 gate 唯一一份事实源。
- scene 侧仍回填 `session_id` 与 `message_content.id`(后者是客户端协议;前者在过渡期服务尚未迁移的旧 gate,收口后可删)。

量级(推断,须 Gemini 微基准确认):请求类消息每次 CallMethod 约 0.4–0.7µs(InflightIndex 节点 + 堆项 + std::function;libstdc++ SBO 仅 16B 会多一次分配),
2–4 万次/s/gate 约占单核 1–3%,小于今天一次往返的开销一个数量级;移动类走单向,零新增。

### 8.2 断线代发 ExitGame、PlayerEnterGameNode

都走 `SendRequest`,线上不变。PlayerEnterGameNode 改用 `CallMethod` 拿"送达确认"可以把 `pending_scene_entry_comp.h:15-17` 登记的 I1 残余变成可观测——
这是进场欠账状态机 owner 的决策,本设计不擅改,列为后续。

### 8.3 握手(`registration_manager.cpp`)

2026-11-05 调整：握手只负责确认当前通信链路，不承担玩家注册、业务恢复或跨服务启动顺序。连上某一类节点、重连成功都不触发任何业务逻辑：每条链路每次建连只做一次握手，工作量与节点数、玩家数和其他链路无关，也没有先后依赖。

- `RpcClient` 拥有当前连接的 Ready。普通客户端默认 TCP UP 即 Ready；节点装配显式选择 `Readiness::kAfterHandshake`。业务 `CallMethod` / `SendRequest` 统一要求 Ready，未就绪分别异步返回 `kNotSent` / 返回 false，不缓存、不重放。
- `NodeHandshakeManager::BeginHandshake(client, selfNode, expectedPeer, conn)` 直接接受依赖，每条连接立即发一次现有 typed `NodeHandshake`，超时 3s。请求经当前 channel 发出，不经过业务 Ready 门禁。**身份双向核对**：
  - 请求带 `expected_peer_uuid`(要连的对端实例,取自发现记录)。入站侧 `OnNodeHandshake` 在类型白名单之后、碰任何注册表之前用 `IsAddressedTo` 核对它等于本进程 uuid；为空或不等一律以 `kFailedToRegisterTheNode` 拒绝，不登记、不换 `RpcSession`。
  - 回包带入站侧自己的 `NodeInfo`，出站侧逐项比对 type / uuid / node_id / zone 与发现记录一致，且回包所走的仍是该 client 的当前连接，才 `MarkReady`；关机后和旧连接回包不能改变 Ready。
  - 入站侧登记成功后、回成功之前，把对端的 node_uuid 记在这条连接的 `RpcChannel` 上（`RpcChannel::RecordHandshakePeer`）；之后本连接上派发的每次调用经 `RpcController::HandshakePeerUuid()` 读到它，出站 channel 上恒为空。它与节点实体分开记：对端从 etcd 摘除时节点实体与 `RpcSession` 随之销毁，TCP 连接却可能还开着（老进程还没关停），按连接认来源进程的 handler 仍有据可查。scene 据此按 (gate 实例, session_id) 认会话，不信消息体自报的实例号（2026-11-20，[scene-enter-chain-residuals.md](scene-enter-chain-residuals.md) §14）。
- 失败(超时、被拒、身份不符)时不留在同一连接无限握手，也不挂 ECS `TimerTaskComp`：按连续失败次数退避后关闭失败的当前连接，后续建连由既有 muduo `enableRetry` 负责。
  - 退避：首次 0.5s，每多失败一次翻倍，8s 封顶(`FailedHandshakeCloseDelaySeconds`)；计数在 `RpcClient`(`RecordHandshakeFailure`)，跨重连累计，握手成功即清零。
  - 退避只能放在关闭之前：已建立的连接关闭后，muduo `TcpClient::removeConnection → Connector::restart` 会当场重连并把它自己的建连退避重置为 500ms。
  - 重试持续多久由权威发现决定：对端实例从 etcd 摘除时 `RpcClient` 随节点实体销毁，延迟闭包 lock 失败即止。不加抖动：每轮只有一次轻量握手，打到同一 scene 的链路数就是 gate 数。
  - 延迟闭包只持 weak client / weak connection，晚到的关闭不影响替代连接。每条连接最多一次握手 RPC，不重放结果未知的业务请求。
- 删除 `SetHandshakeSucceededHook`、Gate 的 `SceneLinkHandshakeComp` 和 `OnSceneLinkHandshaken`。进场待办仍按自身 250ms 扫描、期限与次数预算推进；握手成功不遍历玩家，不调整业务待办。
- 同 UUID 的出站 client / 节点实体稳定复用。入站握手只把同 UUID 的 `RpcSession` 绑定到当前通信连接；旧连接 DOWN 只摘匹配连接的会话。同一对端进程此前还开着的入站连接，在新握手登记成功时一并关掉(会话接管，2026-12-07，§22)，旧连接上的积压不会排到新连接的请求之后执行。TCP DOWN 不发布节点删除，不清理玩家内存；权威发现删除仍走既有节点移除流程。UUID 变化是新进程，不能冒充同实例重连。
- Gate 的 Kick 来源继续按本次 RPC 的连接查已确认实例，使用 `IsReadyOn(conn)`；不以端点或另一条当前连接代替来源确认，既有会话代次栅栏保持不变。

**为什么入站侧必须核对目标实例(2026-11-05 第二轮审阅)**。只靠出站侧比对回包时，入站侧在出站侧验完之前就已经登记了。scene 崩溃后在同一地址原地重启(K8s 容器重启保留 Pod IP 与预设端口)，旧实例的 etcd 键要等租约过期(`NodeTTLSeconds` 60s；写这段时是 180s，2026-12-22 起重启的新进程几秒内就撤掉它)才消失，这段时间里：

1. gate 指向旧实例的 `RpcClient` 不断重连到新进程；新进程照常登记，把这个 gate 实体的 `RpcSession` 换成这条注定被关的连接；
2. gate 发现新实例后另建 `RpcClient`，握手成功、Ready；
3. 旧 `RpcClient` 下一轮重连再次顶替 `RpcSession`，随后因身份不符被 gate 关闭，入站 DOWN 经 `RemoveRpcSessionsBoundTo` 把会话一起摘掉；
4. 真正的链路已 Ready、不会再握手，scene 对这个 gate 的回推(进场通知、AOI、踢线)全部丢失，直到它因别的原因重连。

失败关闭改成每轮重连之后，这个窗口从"一次竞态"变成"每轮必现"。点名目标实例后，第 1、3 步在入站侧就被拒，不改任何状态。

**重连为什么不需要业务逻辑**。数据在两端内存里，TCP 断开不等于实例消失：两端进程都活着时内存状态都还有效，断线只会丢在路上的消息。实例是否消失只看权威发现(etcd 租约)，进程重启一定换 uuid，按新节点处理，旧实例的状态随节点移除收口。丢掉的在途消息由各自业务协议兜底，不靠重连补发：

- 未交出去的进场由 gate 的进场待办在预算内补发(§8.2，`cross-zone-scene-travel.md` CPP-2 节)；
- 断线时没送达 scene 的 ExitGame，由 Login 断线租约 → player_locator `LeaseMonitor` → `SceneManager.LeaveScene` → scene_manager 经 Kafka 定向命令请持有节点释放(`location-release-binding.md` §3.3)收口，与 gate↔scene 链路无关；持有关系由 owner_epoch 与存盘围栏保护。
- 推送类消息丢了不补，由客户端或业务按快照恢复。

本次保留现有节点目录实体、入站绑定与发现准入规则，不引入全协议 `NodeLinks` 框架，也不把握手身份确认宣称为鉴权。`expected_peer_uuid` 是新增的服务端内部字段，入站侧对空值 fail-closed：项目未上线(负责人 2026-10-18 确认)，gate 与 scene 同批升级，不保留旧版混跑兼容。Java 版不走 RPC0 握手(`NodeHandshakeRequest` 只在其 proto 副本里)，握手成功本来就没有业务恢复钩子；Java 目前断链清退玩家的策略与 C++ 不同，属于另一个业务语义改造，本批不声称已统一，待办见 Java 仓 `PARITY.md`。

可观测性(本节日志，联调按这些核对)：

| 日志 | 级别 | 含义 |
|---|---|---|
| `Node link ready: type=<t> uuid=<u> node_id=<n> zone=<z>, peer=<ip:port>` | INFO | 出站链路在当前连接上握手成功、已 Ready。每条链路每次建连一行，gate 启动后每个 scene 各一行 |
| `Node handshake failed: <原因>, peer=<ip:port>, consecutive_failures=<k>, close_in_seconds=<s>` | WARN | 握手失败，`s` 秒后关闭这条连接重连。原因是 `status=<RpcStatus>` / `rejected by peer error_id=<id>` / `identity mismatch expected … got …` / `invalid expected peer …` 之一 |
| `Reject node handshake addressed to another instance: … expected_peer_uuid=<旧> self_uuid=<新> …` | WARN | 入站侧拒绝发给别的实例的握手。scene 原地重启后到旧实例租约过期前会周期出现，间隔按退避拉长到 8s |
| `Node handshake on a new connection while the same peer's older inbound connection is still open; closing the older connection (session takeover): …` | WARN | 入站侧会话接管：同一对端进程换了新连接握手成功，旧入站连接还开着，当场关掉(§22) |

### 8.4 B 的下游是 gRPC(本轮的过渡写法)

生成的 gRPC 客户端只有按方法的全局 handler。B 要挂起 `RpcDoneCallback`,只能自建 `关联号 → RpcDoneCallback` 表:成功按响应回显的关联号认领,
失败按 `GrpcCallFailure` 的请求副本认领;下游不回显关联号就不能挂起。后续批次给 `grpc_async_client` 模板加每次调用的 done 与 deadline(§14)。

> **2026-10-17 契约勘误**：§8.4 过渡写法已过时：生成客户端只保留必填 done 的每次调用入口，B 可直接把 `RpcDoneCallback` 按值捕获进 `GrpcDone`，不再靠响应回显或全局失败处理器认领；见 `grpc-muduo-transport.md` §16.1。

## 9. 三个指定对象的去向

### 9.1 `handler/rpc`:保留

生成的 `*Handler` 类与守护段就是 muduo 的 Service 实现,保留。签名已带 `Closure* done`(`handler_gen.go:50,96-99`),无需改签名。
改动只有:框架必回、`done` 变得可用(§5)、更正两处守护段里"done 恒为 nullptr / GameChannel::CallMethod / game_channel.cpp:451"的过时注释
(`gate_service_handler.cpp` 与 `scene_admin_handler.cpp` 的 GmGracefulShutdown)以及守护段外的 `gate_security.h:121-122`、`SECURITY.md:47-48`。
handler 头文件模板(整文件生成)加一行类级注释说明"延后应答用 `RpcDoneCallback::Adopt(done)`";cpp 模板不加注释(会干扰守护段定位)。
不把 2f897bd07 的命名守护段套到 muduo handler 上(三个 cpp 的全部守护段都得改写,属于顺手重构)。

### 9.2 `rpc_replies`:muduo 回包整体退场

"按 message_id 的全局回包表"违反每次调用上下文的目标,且同号并发不可区分、注册重复会覆盖。退场清单:

- 迁走:`OnSceneProcessClientPlayerMessageReply` → §8.1 lambda;`OnSceneNodeHandshakeReply` → §8.3 lambda + 钩子。
- 删除:其余空壳(gate 的 `scene_response_handler.*` 余下 10 个、`scene_admin_response_handler.*`;scene 的 `gate_service_response_handler.*` 全部 10 个),
  `gRpcResponseDispatcher` / `MessageResponseDispatcher`,孤儿 `gate/rpc_replies/route_message_response_handler.cpp`(未注册,且以错误类型 `ProtobufDispatcher` extern 声明),
  过期生成物 `scene/rpc_replies/player/player_currency_response_handler.*`,`InitReply` 链接义务(`node.cpp` RegisterHandlers、battle 手写桩、测试桩)。
- **必须同时改生成器**:yaml 的 `enable_rpc_response` 没有读者(`config.go:247-248`),只能改 Go:`handlers.go`(删两项回包配置)、`gen.go`(删两处 `WriteRepliedRegisterFile`)、
  `register_gen.go`、`replied_handler_gen.go`(整删)、`handler.go` / `model.go` 的回包字段、两个 node util 谓词、`generator_filters_test.go`。否则下次生成会补默认守护段并重新注册(`code_parser.go:32-36`)。
- 保留:`scene_manager_response_handler.*` 等 gRPC 应答适配(手写、不走 RPC0);gate 的 `rpc_replies/register_handler.cpp`(生成的空 `InitServiceHandler`)。
  rpc_replies 目录此后只放 gRPC 应答适配。

  > **2026-10-17 契约勘误**：这条保留项随后退场：scene 的 gRPC 应答适配也已删除，回包由调用处闭包委托具名 System 函数；gate 仍保留生成的空 `InitServiceHandler`，battle 为手写空壳。

- 玩家回包死链(`gPlayerServiceReplied` 全仓无读者、`scene/rpc_replies/player/` 5 个类 28 个方法、`InitPlayerServiceReplied` 义务、与 `rpc_event_registry.cpp` 同名不同义的 `XxxImpl` ODR 隐患)单独成批删除。
- 规范:AGENTS §8 与 copilot-instructions.md:213 的 `On<Domain><Method>Reply` 规则改为"节点间 RPC0 的回包在调用点 per-call lambda;rpc_replies 只放 gRPC 应答适配"(改 AGENTS 需用户同意)。

### 9.3 `GateHandler::RoutePlayerMessage` 一族:不改造,显式拒绝;批 7 已从 proto 删除(墓碑见 §20)

范围:`Gate.RoutePlayerMessage`(74)、`Scene.RoutePlayerStringMsg`(81)、`Gate.RouteNodeMessage`(41)、`Scene.RouteNodeStringMsg`(78)。理由:

- 全仓无发起端(C++ 只有两个 handler 互相转发;Go / robot 只有生成物;Java 只有 proto 副本与文档);74 / 81 不在 `IsClientMessageId` 里,客户端不可达。
- 它是"源路由(node_list 前向弹栈)+ 逐跳同步镜像应答",应答在下游完成前就回给上游,且无错误字段,正是 A→B→C 的反例;outstanding 模型下每跳只记自己发出的那次调用,回程自然形成,node_list / route_nodes 失去意义。
- gate→gate / scene→scene 分支拓扑不可达;scene 本地命中只打 TRACE 不派发;gate 终点 O(N) 扫会话、无栅栏、把 body 里的 ClientRequest.id 当作 MessageContent.id 下发(可能被客户端当成某次请求的回包)。
- 权威设计已把跨节点玩家消息交给 Kafka 与持久收件箱(`cross_scene_player_messaging.md`、`reliable-player-inbox-20261014.md`)。

做法:四个 handler 守护段改为拒绝(`controller->SetFailed` + 限频 WARN;必回之后调用方得到 `kRemoteFailed`),不再转发、不再往客户端 socket 写 payload;
删除只服务它们的 `ResolveRoutedMessagePriority` / `GetMethodPriority` / `IsImportantPriority`(`scene_handler.cpp` 全局守护段),`RouteMessageToNode` / `SendRouteResponse` /
`HandleNodeRouteMessage` / `HandleClientRequestMessage` / `dispatcher_` / `GetDispatcher`,`RpcController` 的路由与会话字段,`node_message_utils.*` 与 `player_message_utils` 中零调用的封装;
afk.cpp 注释更正。proto 方法上加注释"deprecated:无发起端;删除前须先给 message_id 加墓碑"。

**为什么不现在删 proto 方法**:`InitMessageId` 把空号按 Go map 随机顺序回收给新方法(`service_register_info.go:170-213`),`message_id.txt` 不认墓碑
(event_id 有 `N=reserved:`,message_id 没有;单测还把"复用 ID 1"钉成期望,`service_register_info_test.go:58`)。message_id 是全仓一条线上数轴
(Java ContractSync 原样复制,robot / Unity / 9 个 Go 服务的 message_id.go 都从它生成,Kafka 留存的 MessageContent 也带号)。删方法要等
`client-access-band-routing.md` D52 / D54 的停服重新发号与墓碑发号器,或先给 message_id 补墓碑——须用户拍板项目是否已上线并授权客户端仓重生成。

> 2026-10-16 更新:批 7 已给 message_id 加 `N=reserved:<KeyName>` 墓碑并删除这四个方法(41 / 74 / 78 / 81 留墓碑,号永不复用),见 §20。
> 另更正上段一处说法:Unity 客户端处理器不读 message_id.txt,用的是生成器内存里的 `method.Id`(`unity_client_handler.go:99`)。

## 10. 生成器:方法 tag(类型安全的调用面)

`service_id_gen.go` 只为 `CcGenericServices() && !IsPlayerService && !IsClientProtocolService` 的服务(即 Gate、Scene、SceneScene)在各自
`*_service_metadata.h` 追加平铺 tag:

```cpp
struct SceneProcessClientPlayerMessageRpc {
    static constexpr uint32_t kMessageId = SceneProcessClientPlayerMessageMessageId;
    using Request = ::ProcessClientPlayerMessageRequest;
    using Response = ::ProcessClientPlayerMessageResponse;
};
```

- 与 `<KeyName>MessageId` 同一命名族;不按数字特化 `Traits<Id>`(要公共主模板、报错只见数字、号被回收时特化悄悄指向别的方法)。
- 不占用 `<KeyName>Method` 名(那是现有宏,`bag_test/player_feature_handler_test.cpp:117-164` 在用);现有 Method 宏与 Index 常量不动。
- 生成头不 include core,保持纯类型信息;core 的模板入口按 tag 取类型。
- 模板写成 `internal/template/*.tmpl` + `go:embed`(2f897bd07 先例),配 golden 测试:scene.proto 产出 tag,gRPC 文件与玩家服务文件不产出。只新增头文件内容,不改构建清单。
- `registration_manager` 的运行期 `kNodeTypeToMessageId` 表已删(批 7,未编译),改为匿名命名空间的 `VisitHandshakeRpc(nodeType, fn)`(Scene → `SceneNodeHandshakeRpc`、Gate → `GateNodeHandshakeRpc`)
  + `CallMethod<Method>` 的 typed 调用;无类型 `CallMethod(uint32_t, ...)` 保留为底层入口。出站发送只用到 Scene 项(当前没有节点向 gate 拨 TCP);
  **Gate 项不能删**:它同时是入站 `OnNodeHandshake` / `IsHandshakeNodeType` 的类型白名单,scene 靠它放行 gate 的握手,删掉后 scene 对每次 gate 握手回
  `kFailedToRegisterTheNode`,gate 按 0.5s 重试永不成功、scene 不给 gate 挂 `RpcSession`。由 `rpc_client_lifecycle_test.cpp` 的 `HandshakeTypeWhitelistAdmitsSceneAndGate` 守住。

## 11. 兼容与升级(扩 / 缩两版)

gate 与 scene 按 zone 划分(`NodeUtils::IsZoneScopedNodeType`),RPC0 混跑只发生在 zone 内。k8s podip 形态 gate 与 scene 同批滚动、Agones 不等 Fleet,部署工具不保证顺序,
所以不用"先升 scene 再升 gate"的单版本口径,而用两版扩 / 缩:

| 版本 | 内容 | 与上一版混跑 |
|---|---|---|
| R1(扩) | 服务端:回显 id、id≠0 必回、HANDLER_FAILED / REPLY_DROPPED、`done` 可用;核心客户端机制就位但调用方仍发 id=0、旧回包表仍在 | 与 R0 双向兼容(调用方没变;新服务端对 id=0 保持旧规则) |
| R2(切) | 调用方改用 `CallMethod`(id≠0);rpc_replies 与全局回包表退场 | 要求同 zone 对端 ≥ R1。R2×R1 双向可用(R1 已回显 id)。R2×R0 **fail-closed**:握手回包无 id 被丢弃 → 握手超时重试、链路不就绪、gate 不把玩家交给该 scene;日志与 `legacy_id0_reply` 计数可见 |
| R3(缩,下一版本) | 删除服务端 id=0 旧回包分支(id=0 永不回);删 `RpcMethodMeta.handler` 与空 `XxxImpl` | 要求 ≥ R2 |

回滚按相反顺序。若用户选择"同 zone 停服一次切换"(项目未上线,D52 有先例),R1–R3 可合并发布,旧规则分支从不需要。

> R3 已决(批 7,§20):用户选了停服一次切换(§18.1 第 1 条),id=0 旧回包分支从未实现,没有可删的分支,只剩 `legacy_id0_reply` 计数(保留作诊断);
> `RpcMethodMeta.handler` 与 `rpc_event_registry.cpp` 的 17 个空 `XxxImpl` 已删。
外部 GM 停机工具(`SceneScene.GmGracefulShutdown`,`SECURITY.md:37-48`,仓库内无发送方)在 R3 之后必须带非 0 id 才能收到应答;`affected_count == 0` 时 R1 起也会回包(改进)。

**双版本(AGENTS §12)**:节点间 RPC0 信封、调用关联、超时、断连语义是服务端内部实现,Java 版 gate↔scene 用 NodeLinkFrame、内部 RPC 用 Dubbo,**不适用**;
"scene 调用失败回带请求 id 的信封 1003"是客户端可见行为,Java 的 scene 路径今天推裸 tip,登记为"待做 / 有意差异"。两行 PARITY 登记需用户同意跨仓写入。

## 12. 可观测性

计数沿用"relaxed 计数 + 30s 汇总行 + stress_summarize 解析"口径,汇总行是压测复盘的契约。2026-11-27 起同一份计数也经节点的
Prometheus 出口导出(`cpp_node_rpc_*`,`rpc_channel_stats.cpp` 的 `WriteRpcChannelMetrics`;告警组 `cpp-node.calls` 在
`deploy/k8s/cpp-node-dependency-alerts.yaml`,口径见 [断线重连](infra-reconnect-overview.md) §1.8):

- `RpcChannelStats`(进程级 relaxed atomic + `Snapshot`,写法照 `exit_persist_stats`):started、ok、remote_rejected、remote_failed、reply_dropped、timeout、disconnected、
  channel_closed、invalid_response、late_reply、legacy_id0_reply、not_sent_{not_connected,closed,overload,invalid}、oneway_sent、oneway_rejected、adopted、reply_run_twice、
  reply_channel_gone、in_flight、max_in_flight、max_sweep_lateness_ms;gate 另有 reply_session_gone。只用低基数维度(可附超时最多的 3 个 message_id),**绝不**用 player_id / session_id。
- 30s 定时器只在计数变化时打一行 `[RpcChannel] summary k=v ...`(注册在 `RegisterTrafficStatsReporter` 旁);格式化函数配单测锁定字段名,作为与 ps1 正则的契约;
  `stress_summarize.ps1` 增加一段(同时 glob `bin\logs\cpp_nodes` 与 `run\logs\cpp_nodes`)。
- 日志:迟到 / 未知 id、本地拒绝、REPLY_DROPPED、重复 Run 走限频器(复用 `FailureLogThrottle`,`infra/messaging/kafka/kafka_producer_policy.h:83-150`,core 已依赖 infra);
  断连每次一行(失败数 + 最老在途时长 + 最多的 message_id);每轮超时扫描一行(限频);id=0 旧回包每进程一次(照 `LogFenceUnfencedOnce`)。
  `rpc_client.h` / `rpc_session.h` / `LockConnection` 的逐条日志改为计数 + 限频;发送前先查 `conn->connected()`,避开 muduo 在已断连接上逐条 WARN。
  `error_reporter::Record` 只在真正打出日志的那一条上调用(它每次加锁 + 两份字符串分配)。

## 13. 分批(每批独立授权;动手前重新核对并发会话改动)

| 批 | 内容 | 行为变化 | 手改文件(估) |
|---|---|---|---|
| 1 清理 | §9.3 的拒绝与死代码删除;`IsDispatchableMessageId` 修空槽崩溃(+ `scene_handler` 的 `gPlayerService.find` 判空);删 `game_rpc.proto` 与 core.vcxproj 三个失效 None 项;过期 `player_currency_response_handler.*`;孤儿 `route_message_response_handler.cpp`;回归测试 | Route 一族不再转发;空槽消息号回 RPC_ERROR 不再崩 | ~20 |
| 2 改名 | `GameChannel` → `RpcChannel`、文件改名、方法改名;core 构建三件套;两个测试;注释(gate_security.h、SECURITY.md、两处守护段);AGENTS §11.7 / copilot-instructions 的引用名(需同意) | 无 | ~14 |
| 3 核心(R1) | rpc_message.proto(+ 8 份生成物由 Gemini 生成);`RpcChannel`(CallMethod / SendRequest / 超时 / OnDisconnect / Close / DoneClosure / 必回 / RPC_ERROR 回显);新增 `rpc_status.h`、`rpc_done_callback.h`、`rpc_channel_stats.{h,cpp}`;`InflightIndex` 上移 + gate 别名;`RpcClient` 每连接 channel;`RpcServer` weak 绑定;`RpcSession` weak channel;`node.{h,cpp}` 两段式 Finalize + `CloseAllRpcChannels`;构建三件套;三个新测试 TU + 夹具裸指针修正;文档更正注 | 服务端必回、回显 id;调用方不变 | ~30 |
| 4 生成器 tag | `service_id_gen.go` + tmpl + golden 测试;3 份 metadata 头由 Gemini 生成 | 无 | ~5 |
| 5 切换(R2) | §8 全部调用点;gate 回包桥与 `SendEnvelope` / `FindLiveSession` 导出;握手钩子;删 `CallRemoteMethod` 与全局回包表;生成器停产 muduo 回包(§9.2);删生成回包文件;`InitReply` 义务;三节点 vcxproj / filters / CMakeLists;AGENTS §8 / copilot-instructions(需同意);stress_summarize 汇总段 | 调用方切到 id≠0 | ~45(多为删除) |
| 6 玩家回包死链 | §9.2 末条 | 无 | ~30(多为删除) |
| 7 收口(R3) | 删 id=0 旧规则分支;`RpcMethodMeta.handler` / `XxxImpl`;proto 方法删除(待墓碑与用户拍板)。**已实施,见 §20**(id=0 分支无可删;另含墓碑生成器、四个无发起端方法退役与剩余调用点迁移) | id=0 永不回 | ~40 |

批 1、2、4 互不依赖可先行;3 依赖 2;5 依赖 3、4;6 可在 5 之后任意时间;7 在 R2 全量上线之后。

## 14. 后续(本轮不做,需各自 owner 同意)

- 玩家级 handler 延后完成(`player_service_gen.go` / `PlayerService::CallMethod` 加调用上下文)。2026-10-15 设计已定、建议暂不实施(无合理首个调用方),
  见 [`player-handler-deferred-reply.md`](player-handler-deferred-reply.md)。2026-10-16 用户决定暂不实施;出现第一个需要延后回包的玩家 handler 时再按该文档 §3、§6 做。
- ~~`grpc_async_client` 模板加每次调用的 done 与 deadline,让 B 的 gRPC 下游也能直接挂 `RpcDoneCallback`。~~ 2026-10-17：已由必填每次调用回调取代，全局处理器删除；现行契约见 `grpc-muduo-transport.md` §16.1。
- `muduo_grpc::Channel` 的在途表迁到同一份 `InflightIndex`;其 `clear<MuduoGrpcChannelPtr>` 挪进关机阶段 0。
- PlayerEnterGameNode 改 `CallMethod` 拿送达确认(I1 残余),由进场欠账 owner 决定。
- `client-request-ordering.md` 登记不变式 I5。
- 跨节点 trace(traceparent)与跨跳剩余预算(届时加 7 号字段:发送时刻剩余预算,接收方从收包单调时刻起算)。
- Finalize 之后 acceptor 仍接新连接的既有问题。

## 15. 测试(批 3 起;放进 `cpp/tests/rpc_controller_test`,新增 TU 登记进其 vcxproj,不写 main、不重复定义 InitReply 等桩)

- **A `inflight_index_test.cpp`(纯逻辑,合成时间)**:Insert 拒 0 与重复;Extract 恰好一次;ExtractExpired 按截止先后、跳过已完成;不同超时混排;ExtractAll 后 Size 为 0。
- **B `rpc_channel_loopback_test.cpp`(真实回环)**:全局 Environment 只调一次 `InitMessageInfo()`;对端装 PeerRecorder(用 RpcCodec 解码记录 type / id / message_id);计数断言比较前后差值。
  正常往返恰好一次且 done 运行时 CallMethod 已返回;同 message_id 并发两次倒序回包各得其所;超时(`SweepTimeouts(t1+T)`)后同 id 回包被丢弃且 late_reply +1;未知 id 与 id=0 回包丢弃计数;
  RPC_ERROR 映射;服务端拒绝回显 id;回包无法解析 → kInvalidResponse;id=0 兼容(用"屏障请求"证明没有回包:同连接 FIFO,下一帧必是屏障的回包,不用时间窗);
  id≠0 打到 Empty handler / handler 早返回也必回;SetFailed → kRemoteFailed;断连时 N 个在途在 OnDisconnect 栈内回调数为 0、PumpLoop 后各 kDisconnected 一次,重连后新 channel 的 id 从 1 重新开始(每连接一个 channel,§6.1;旧连接的回包落不到新连接上);
  销毁最后一个 RpcClientPtr 后 channel 的 weak 立即 expired(定时器无强引用)、各 kChannelClosed 一次、对端再回包不进回调;done 内重入 CallMethod 与销毁 owner(三条完成路径各测);
  本地失败经队列投递、CallMethod 返回前计数为 0;非 loop 线程调用 EXPECT_DEATH;Adopt 后连接引用数不变;RpcDoneCallback:只 Adopt 不 Run → 线上 REPLY_DROPPED 同 id、Run 两次只一帧、
  同步 Run 后框架不再回、channel 销毁后 Run 不崩不出帧、拷贝共享状态兜底只触发一次;loop 析构时被丢弃闭包里的 done / State 析构不碰 loop;Close 的失败回调先于随后排入的标记 functor(对应关机阶段 0)。
- **C `rpc_chain_test.cpp`(A→B→C)**:一个 EventLoopThread、两个 RpcServer(B、C)、两个 RpcClient(A→B、B→C)。C 的 handler Adopt 后把 reply 存进测试存储;
  A.CallMethod → 等 C 被调用 → `RunInLoopAndWait(marker)` 能返回(证明 loop 未阻塞)且 A / B 回调计数为 0 → 在 loop 上 `cReply.Run()` → 等 A 完成;断言事件序列
  `[C.handler, B.cont(kOk), A.done(kOk)]`、A 的响应同时带 C 的载荷与 B 写的字段、A 捕获的上下文不变。变体:B→C 超时 / C 断连时 B 仍 Run 并填业务码;B 忘了 Run 时 A 立即 kReplyDropped。
  拆除顺序:先 reset 两个 RpcClient、PumpLoop、等两端 DOWN,再在 loop 线程销毁两个 RpcServer。所有等待只用 `wait_for(5s)` 作活性上限,不拿时间窗当判据(AGENTS §11.4)。
- 夹具裸成员 `EventLoop* loop_` 同批改为 `std::optional<std::reference_wrapper<EventLoop>>`(裸指针门禁覆盖测试工程,`Directory.Build.targets:50-53`)。
- 微基准 `DISABLED_RpcChannelBench.*`(回环往返 1e5 次 ns/op、表开销),由 Gemini 用 `--gtest_also_run_disabled_tests` 在改动前后各跑一次出对比表,Linux 镜像另跑一份。
  按 AGENTS §6,没有对比表不声称"无性能回退";现有压测机器人不移动,测不到逐条消息开销。

## 16. 给 Gemini 的验证步骤(每批交付时按批裁剪)

工作目录为本仓根目录,PowerShell,证据放仓库外 `$ev = "$env:TEMP\codex-rpc-channel-<ts>"`。

0. 前置与基线:`git status --short > $ev\status-before.txt`;`Test-Path` 检查 `third_party\boost\boost\any.hpp`、
   独立 `third_party\protobuf\install_vs2026_dbg\bin\protoc.exe` 与同目录 SDK 的 `lib\libprotobufd.lib`、
   `third_party\googletest\install_vs2026_dbg\include\gtest\gtest.h`、`third_party\boringssl\install_vs2026_dbg\lib\crypto.lib`。
   2026-10-26 起按独立依赖检查，Abseil 与 utf8 库由 Protobuf 安装前缀提供；不再要求官方 gRPC SDK 或 C++ 桩生成插件。
   任一缺失就停下报告(不装工具、不跑 b2,§10.2);确认共享构建时段已交还，`Get-Process MSBuild,cl` 必须为空;`dev_tools.ps1 -Command dev-stop` 释放 bin。
1. 只在改了 proto 的批次:`pwsh -File tools\scripts\dev_tools.ps1 -Command proto-gen-build`，再执行
   `pwsh -File tools\scripts\dev_tools.ps1 -Command proto-gen-run -UseBinary -ConfigPath tools/proto_generator/protogen/etc/proto_gen.no-unity.yaml`。
   需要手工调用 protoc 时，仅在本次子进程 PATH 前置独立 Protobuf 的 `bin`，版本应为 `libprotoc 35.1`。
   通过标准:`rpc_message.pb.h` 有 `kIdFieldNumber = 6`;消息号及总数与本次输入基线一致，不用早期固定总数替代当前基线；
   新增 diff 只有本批预期的服务端生成物，未获客户端授权时不读取或修改独立客户端。随后 robot 下 `go mod vendor`;
   `$env:GOTOOLCHAIN='local'`,`go\proto` 下 `go build ./...`,robot 下 `go build -mod=vendor ./...`。不要跑 `go\build.bat`(只做 goctl,末尾还有 pause)。
2. 库:严格串行 `/m:1 /p:Configuration=Debug /p:Platform=x64`,按 proto → rpc → proto_helpers → config → infra → session → thread_context → grpc_client → core → table → modules →
   services\battle → services\scene → services\gate,任一失败即停,日志逐个落到 `$ev`。`RpcClient` 全在头文件内联,core、服务库、节点、测试必须在同一份头文件状态下重编。
3. 节点:gate、scene 必编;battle 的 `boost/any.hpp` C1083 是既有阻塞,单列,不算到本改动头上。
4. 只有 vcxproj 的 ClCompile 变了才跑 `py -3 tools\archived\vcxproj2cmake.py`;与基线比对只保留本批相关的 CMakeLists diff,其余如实报告、不回退。
5. 测试:`rpc_controller_test.vcxproj` `/t:Rebuild`;`.\build\cpp\tests\rpc_controller_test.exe --gtest_color=no > $ev\gtest.txt 2>&1`(重定向到文件);
   `--gtest_filter=InflightIndex*:RpcChannel*:RpcChain* --gtest_shuffle --gtest_repeat=50 > $ev\gtest-repeat.txt 2>&1`;再 `run_cpp_tests.ps1 -Filter rpc_controller`。
   通过标准:退出码 0、无 `[  FAILED  ]`、重复 50 次 0 失败。批 4 / 5 另跑 protogen 的 `go test -mod=readonly ./internal/... ./cmd` 与 `go vet`(Go 1.27.2,`GOTOOLCHAIN=local`)。
6. 裸指针检查若打印 SKIP,如实记 SKIP,不当作通过。
7. 冒烟(批 3 起):起服跑 `robot -c etc/travel_smoke.yaml`(会发 MoveStart)与 robot_smoke;gate / scene 日志的 `[RpcChannel] summary` 应 timeout=0、late_reply=0、legacy_id0_reply=0,
   `[RpcChannel]` 总行数 ≤ 运行分钟数 × 2 + 限频突发上限。
8. RED 证明用 `git worktree add` 隔离目录,**不要** `git stash`(共享工作区会收走别的会话的未提交改动)。

## 17. 待用户拍板

1. 授权按 §13 分批实施(多批各自接近或超过 30 个文件)。
2. 升级口径:§11 的扩 / 缩两版,还是同 zone 停服一次切换。
3. 改 `rpc_message.proto`(加 id、两个错误码、枚举 reserved)连带重生成 Go / robot 的 `.pb.go`,是否接受为"只改 C++"的必要代价。
4. 改 AGENTS.md §8 / §11.7 的规则与引用名。
5. RoutePlayerMessage 一族 proto 方法何时删、message_id 是否先做墓碑。(已决:批 7 先加墓碑再删,§20)
6. 在 Java 仓 `PARITY.md` 登记两行(跨仓写入)。

## 18. 实施记录(2026-10-15,批 1–5,未编译)

### 18.1 与上文设计的偏离

1. **升级口径**:用户选「同 zone 停服一次切换」,所以 §4.1 / §11 的过渡期垫片没有实现:id == 0 的请求服务端永不回包;
   收到 id == 0 的 RESPONSE / RPC_ERROR 计 `legacy_id0_reply` 后丢弃;R1–R3 合并为一次发布。新旧二进制混跑时握手应答无 id 被丢弃 →
   握手 3s 超时重试、链路不就绪、gate 不把玩家交给该 scene(fail-closed),日志可见。
2. **日志限频**:没有复用 `FailureLogThrottle`(它所在头文件 include `rdkafkacpp.h`,不宜拖进 RPC 层),改用 `ShouldLogRpcEvent`
   采样(前 8 条逐条,之后每 1024 条一条),与 `codec.cpp` 的 1/1024 先例同口径;准确数量看 `[RpcChannel] summary`。
3. **全局 tip**:并行的 ECS 整理已移除进程级全局 TipInfoMessage,§5.2 原先「Run() 检查并清理全局 tip」的兜底随之删除(现文以 §5.2 为准)。
4. **关机**:`clear<MuduoGrpcChannelPtr>` 经 muduo_grpc 作者同意挪进阶段 0;另一会话随后在阶段 0 加入官方 gRPC CQ 的关闭与排空
   (`DrainGrpcClientsInLoop`),拆除 `FinalizeTeardownInLoop` 仍经 `queueInLoop` 排在全部失败回调之后,§6.5 的 FIFO 论证不变。
5. **计数**:服务端 handler 显式失败单独计 `handler_failed`,与派发前拒绝 `requests_rejected` 分开。
6. **`SendRequest` 不看 closed**:关机阶段 0 之后单向推送仍可发出(拆除期间给客户端的推送不受影响);关闭只拒新的 `CallMethod`。
7. **PlayerEnterGameNode**:仍是单向;`SendRequest` 返回 false(本地没发出)时按 `kNotConnected` 处理,修掉以前被当成 `kSent` 清掉欠账的假成功。
8. **可观测性收尾**:`stress_summarize.ps1` 新增「RPC0 call outcomes」段,扫 `binogsp_nodes` 与 `runogsp_nodes` 下 gate / scene 日志的最后一行
   `[RpcChannel] summary`;微基准只写了用例,数据待 Gemini。

### 18.2 已知行为变化(上线前需知)

- gate 对**内层 Empty** 的客户端消息(移动类)单向发送:scene 对这类消息用 `SendErrorToClient` 填的错误应答(如玩家未载入)不再回到客户端,只在 scene 日志可见。
  (2026-10-16 更正:这类消息在 `ProcessClientPlayerMessage` 里早返回、只记日志,从未经过 `SendErrorToClient`;后者唯一的调用方是已退役的 `Scene.InvokePlayerService`,
  已随 §20.3 删除。行为结论「错误应答不回客户端,只在 scene 日志可见」不变。)
- 内层非 Empty 的消息,scene 调用失败(12s 超时 / 断连 / 未发出 / 对端拒绝)时客户端收到带请求 id 的 1003;以前没有回执,只能等客户端自己的 15s 超时。
- 握手应答丢失 3s 后重试(以前要等重连);对端自报身份与本端实体不一致时拒绝这次握手。
- 外部 GM 工具调用 `GmGracefulShutdown` 必须带非 0 的调用 id 才能收到应答(`SECURITY.md`)。
- Route 一族四个方法对调用方返回 `kRemoteFailed`(全仓无调用方)。

### 18.3 改动清单

- core network:`rpc_channel.{h,cpp}`(由 `game_channel.*` 改名)、新增 `rpc_status.h`、`rpc_done_callback.h`、`rpc_channel_stats.{h,cpp}`;
  改 `rpc_client.h`、`rpc_session.h`、`rpc_server.{h,cc}`、`rpc_controller.h`、`player_message_utils.{h,cpp}`;
  删 `node_message_utils.{h,cpp}`、`codec/message_response_dispatcher.h`、`game_rpc.proto`。
- core 其它:新增 `utils/data_structures/inflight_index.h`;改 `node/system/registration/registration_manager.{h,cpp}`、`node/system/node/node.{h,cpp}`、
  `node_util.{h,cpp}`、`core.vcxproj` / `.filters` / `CMakeLists.txt`。proto:`proto/common/base/rpc_message.proto`。
- gate:`main.cpp`(握手成功钩子)、`handler/rpc/client_message_processor.cpp`、`client_request_lane.{h,cpp}`(导出 `SendEnvelope` / `FindLiveSession`)、
  `handler/rpc/gate_service_handler.cpp`、`handler/event/scene_entry_dispatch.{h,cpp}`、`gate_security.h`、`SECURITY.md`、删 `rpc_replies/` 6 个文件、
  `gate.vcxproj` / `.filters` / `CMakeLists.txt`;`libs/services/gate/session/comp/router_lane.h`、`pending_scene_entry_comp.h`;`nodes/gate/tests/router_lane_test.cpp`(注释与编译命令)。
- scene:`handler/rpc/scene_handler.cpp`、`scene_admin_handler.cpp`、`main.cpp`、`id_segment_bootstrap.{h,cpp}`(注释)、删 `rpc_replies/` 5 个文件、
  `scene.vcxproj` / `.filters` / `CMakeLists.txt`;`libs/services/scene/player/system/player_scene.cpp`、`afk.cpp`(注释)。
- battle:删 `rpc_replies/register_response_handler.cpp`,`battle.vcxproj` / `.filters` / `CMakeLists.txt`。
- 生成器 `tools/proto_generator/protogen/internal/`:`service_id_gen.go`、`service_id_gen_test.go`(新)、`template/service_metadata.h.tmpl`(新)、`handler_gen.go`、
  `register_gen.go`、`replied_handler_gen.go`;`generator/cpp/` 下 `handlers.go`、`gen.go`、`generator_scene_node_util.go`、`generator_gate_node_util.go`、
  `generator_filters_test.go`、`node_rpc_replies_test.go`(新)。
- 测试 `cpp/tests/rpc_controller_test/`:新增 `inflight_index_test.cpp`、`rpc_channel_loopback_test.cpp`、`rpc_chain_test.cpp`(含 `DISABLED_` 微基准);
  改 `rpc_controller_test.cpp`、`rpc_client_lifecycle_test.cpp`(删 InitReply 桩、按每连接 channel 改写断言)、`hiredis_command_lifecycle_test.cpp`、
  `redis_manager_auth_test.cpp`(夹具裸指针成员改 `optional<reference_wrapper>`)、`rpc_controller_test.vcxproj`(登记三个新 TU)。
- 规范与文档:`AGENTS.md` §8 / §11.7、`.github/copilot-instructions.md`、`docs/design/battle-transport-decision.md` §3.2 更正注、`docs/README.md`、
  `tools/scripts/gen_docs_index.py`;Java 仓 `PARITY.md` 两行。

### 18.4 交给 Gemini 的验证顺序(在 §16 的基础上)

1. 生成器源码已改:先 `proto-gen-build`,再 `proto-gen-run -UseBinary -ConfigPath tools/proto_generator/protogen/etc/proto_gen.no-unity.yaml`(AGENTS §4.1)。
   通过标准:`rpc_message.pb.h` 有 `kIdFieldNumber = 6` 与 `HANDLER_FAILED` / `REPLY_DROPPED`;`scene` / `gate_service` / `scene_admin` 三个 metadata 头末尾共多 24 个
   `<KeyName>Rpc` tag;三个节点级 handler 头各多一行类注释;已删除的节点级回包文件没有被重新生成;`message_id.txt` 不变;再跑一次无新 diff。
2. protogen:`$env:GOTOOLCHAIN='local'`,`gofmt -l ./internal ./cmd` 无输出、`go vet ./internal/... ./cmd`、`go test -mod=readonly ./internal/... ./cmd`。
3. robot 下 `go mod vendor`(刷新 vendor 里的 `rpc_message.pb.go`)。
4. C++ 按 §16 第 2–3 步串行 `/m:1`;battle 的 `boost/any.hpp` C1083 是既有阻塞,单列。
5. `py -3 tools\archived\vcxproj2cmake.py` 核对 core / gate / scene / battle 的 CMakeLists 只有本批的增删。
6. 测试:`rpc_controller_test` Rebuild 后全量与 `--gtest_filter=InflightIndex*:RpcChannel*:RpcChain* --gtest_shuffle --gtest_repeat=50`;
   `routing_identity`、`gate_security`;router_lane 独立 g++ 编译(命令已加 `-I cpp/libs/engine/core`)。
7. 冒烟:`travel_smoke` 与 robot_smoke,gate / scene 日志里握手成功、`[RpcChannel] summary` 的 timeout / late_reply / legacy_id0_reply 为 0、
   `Rejected deprecated RPC` 为 0、客户端请求类消息有回包。(批 7 已删掉产生这条日志的拒绝函数,关键字不再存在;现行冒烟判据见 §20.7 第 4 步。)
8. 微基准 `DISABLED_RpcChannelBench.*` 改动前后各跑一次出对比表;没有对比表不声称「无性能回退」(AGENTS §6)。

### 18.5 遗留

- 已处理:`docs/design/ecs-entt-misuse-audit-20261015.md` 的 C007 / F093 状态与 `routing_identity_test.cpp` 的注释已更正(entt 审计会话已结束,由本会话代改)。
- ~~GM 停机鉴权被拒时回的是正常 RESPONSE(`affected_count = 0`),是否改为 `SetFailed` 待定。~~ 已改,见 §19.3。
- §14 的后续项:gRPC 每次调用回调已做(§19.2),其余不变。

## 19. 实施记录(续,2026-10-15,用户授权「全部做完」,未编译)

### 19.1 批 6:玩家回包死链

`PlayerServiceReplied` / `gPlayerServiceReplied` 从无读者(`ProcessClientPlayerMessage` 只查 `gPlayerService`),整条删除:

- 删 `cpp/libs/services/player/rpc/player_rpc_response_handler.h`;scene `rpc_replies/player/` 9 个文件;gate、battle 的
  `rpc_replies/player/player_rpc_response_handler.cpp`。四个工程的 vcxproj / filters / CMakeLists 同步去掉。
- `Node::RegisterHandlers` 不再调 `InitPlayerServiceReplied`,节点二进制的链接义务从三个降为两个(`InitPlayerService` / `InitServiceHandler`);
  `rpc_controller_test` 的桩同步删除。
- 生成器:删 `replied_handler_gen.go`、`template/player_service_replied_instance.cpp.tmpl`、`IsSceneNodeReceivedPlayerResponseHandler`、
  `HandlerConfig.IsRepliedHandler`、`MethodInfo.CppRepliedHandler*`、`generateRepliedInstanceData`;`config.go` 去掉只服务于回包链的 10 个字段,
  两份 `etc/proto_gen*.yaml` 去掉对应键(yaml 未知键本就被忽略,`gate_node_replied` 保留:gate 的空 `InitServiceHandler` 仍生成在 `rpc_replies/`)。
- 生成器测试:`TestPlayerReplyChainStillGenerated` 改为 `TestPlayerServiceGeneratesNoReplyChain`(整棵输出树不得出现 `*_response_handler.*` 或
  `PlayerServiceReplied`);删 `TestSceneNodeReceivedPlayerResponseFilter`。
- 生成器从不删除过期文件,所以本批的删除必须随源码一起提交;regen 后不应重新出现上述文件。

### 19.2 gRPC 生成客户端的每次调用回调(§14 第 2 项)

现行接口见 [gRPC 客户端契约](grpc-muduo-transport.md#grpc-client-callback)：每个 unary 方法显式接收
`GrpcDone<Resp>`，通用 sender 使用 Erased 入口，done 必填、恰好一次、从不同步，不再安装全局处理器。
公共类型由 `core/network/grpc_client_call.h` 定义，本地拒绝回归在 `grpc_client_local_reject_test.cpp`；
验证范围见 [§16.6](grpc-muduo-transport.md#grpc-client-validation)，旧 CQ 用例和兼容重载不作为当前接口。
§8.4「关联号 → RpcDoneCallback」过渡写法从此不再必要:B 的 gRPC 下游直接把 `RpcDoneCallback` 捕获进 `GrpcDone`。

> **2026-10-17 契约勘误**：增量阶段的“既有 API 全部保留”已失效；旧三参 / metadata 数组 / Message 重载和全局处理器均已删除。

### 19.3 GM 停机鉴权被拒返回失败

`GateHandler::GmGracefulShutdown` 与 `SceneSceneHandler::GmGracefulShutdown` 的拒绝分支调 `controller->SetFailed`,调用方得到
`RPC_ERROR(HANDLER_FAILED)`(`kRemoteFailed`),与「鉴权通过但没有可关的对象」(`RESPONSE`,`affected_count == 0`)可直接区分;
线上只带错误码,拒绝原因只在本地日志。`cpp/nodes/gate/SECURITY.md` 已同步。

## 20. 实施记录(批 7 与剩余调用点迁移,2026-10-15 ~ 16,Claude)

任务来源:交接（原 `docs/handoff/rpc-channel-batch7-handoff-20261015.md`，已清理，见 `ccf2840b2`）。用户拍板:批 7「一次落完」(生成器、proto 删除、守护段处理同批);交接 §1.2 九条默认照用;
§3(e) 退役范围在 Gate 42 / 56 之外**加上 Scene 1 / 40**;`BroadcastMessageToScene` / `BroadcastMessageToAll` 保留;玩家级延后完成暂不实施(§14)。

### 20.1 message_id 墓碑(生成器)

- 格式沿用 event_id 的 `N=reserved:<KeyName>`。行解析与重号校验从 `event_id.go` 抽到 `generator/cpp/id_file.go`,两份 id 文件共用(event 侧逻辑不变)。
- 发号(`assignMessageIds`,纯函数):已登记的活号沿用;文件里有、本轮 proto 没有的活号转墓碑;新方法按 `GlobalRPCServiceList` 顺序,先**升序**填
  `0..最大号` 里既非活号也非墓碑的空洞,再从最大号 +1 往后发——不再按 Go map 随机顺序回收空号。同名方法重新出现发新号、墓碑保留;
  复活旧号只能人工改行并评审。本轮两个活方法 KeyName 相同时报错(`Ab.C` 与 `A.bC` 拼出同一个名)。
- 自检(失败即 Fatal,此时 message_id.txt 还没写):畸形行、非数字号、空名、重号;号 ≥ `MaxUint32`;空洞超过 64 个;本轮活方法为 0 而文件有活号;
  **本轮新增**墓碑超过 4 条且未设 `PROTOGEN_ALLOW_MASS_MESSAGE_TOMBSTONE=1`(已有墓碑不计)。每条新墓碑、每次同名复活各打一条 WARN。
- 写回改为纯函数 `renderMessageIdFile` + `WriteFileIfChanged`,按号升序输出活行与墓碑行。`kMaxRpcMethodCount` = 最大号(含墓碑)+ 1。
- 读者兼容:Go / robot 的 `message_id.go` 常量生成本来就跳过 `reserved:` 行;三个 Python 补丁脚本按 `partition('=')` 解析,能容忍;
  Java `MessageIdRegistry` 已在 Java 仓 `15058ad` 支持。客户端仓(2026-10-16 客户端任务授权后核实,未改客户端):
  `message_id.txt` 的唯一直接读者是 `tools/gen_messageids.ps1`,按 `^\s*(\d+)\s*=\s*([A-Za-z0-9_]+)\s*$` 解析(客户端 HEAD `24ff81a` 第 218 行,
  工作区第 248 行),名字段不允许 `:`,墓碑行整行不匹配、被跳过,与 Go `GenerateWithSuffix` 同口径,**兼容、无需改**。白名单方法若被转成墓碑,
  效果等同未发号:出一条 `missing in message_id.txt` Warning、常量不生成、引用处 CS0117,不会映射到错号。只读复刻该循环核对现行文件:
  活号 303、跳过的正好是 41 / 74 / 78 / 81 四行,现有 `MessageIds.cs` 157 个常量与之零漂移。Unity 桩(`Assets/Scripts/Net/Generated/Handlers`)
  的号由服务端 `unity_client_handler.go` 取内存 `method.Id`,只遍历活方法,不读文本行,四个墓碑号无一出现。
- 去掉 `RpcMethodMeta.handler`(全仓无读者)与 `rpc_event_registry.cpp` 的 17 个空 `XxxImpl`,顺带消掉它们与 `player_service_interface.cpp` 同名类的 ODR 隐患。
  玩家服务的 `XxxImpl`(`player_service_instance.cpp.tmpl`)保留:`PlayerService::service()` 靠它取 descriptor / prototype。

**小域整域漏读(2026-10-16 已修)**:原先域的 source 目录不存在或走下来 0 个 .proto 时只打 WARN,该域的号会被永久转成墓碑,
上限 4 拦不住方法数 ≤ 4 的域(chat 2 个、db 1 个、client_rpc_router 1 个)。用户拍板删掉 `proto_gen.yaml` / `proto_gen.no-unity.yaml`
里目录已不存在的 `slg` 块(`proto/slg` 在 `7f1ff7b8b` 已删,全仓无读者;不加「可选域」标记)。之后 `prototools/descriptor.go` 的
`collectDomainProtoFiles` 按域设防:source 为空、不存在、不是目录、遍历中任一路径访问失败、走下来 0 个 .proto,都返回写明域名与路径的错误,
`generateAllInOneDesc` 据此 Fatal——这一步在 `WriteMessageIdFile` / `WriteEventIdFile` 之前,中止时两份 id 文件都还没写。
退役一个域要连同 `domain_meta` 块一起删,不能留空目录。单测见 `internal/prototools/descriptor_test.go`(临时目录,不依赖真实 proto 树)。

**剩余风险**:① `domain_meta` 块本身被删或漏配(如合并冲突吃掉一块),该域的活号与正常删除无从区分,方法数 ≤ 4 时毫无拦截;
② 域目录在但个别 .proto 被删或改名,同样与正常删方法无从区分。两者都只能靠评审:每次 regen 都要核对「RPC method no longer in proto」
WARN 的条数和 message_id.txt 的 diff(只改行、只追加、不删行)。

### 20.2 删 Route 一族

- proto:`Gate.RouteNodeMessage`(41)、`Gate.RoutePlayerMessage`(74)、`Scene.RouteNodeStringMsg`(78)、`Scene.RoutePlayerStringMsg`(81),以及只被它们使用的
  `RoutingNodeInfo`、`RouteMessageRequest` / `Response`、`RoutePlayerMessageRequest` / `Response`。`PlayerInfoExternal`、`OptionMessagePriority` 定义保留。
- regen 已由并发会话完成(用的是新生成器源码),结果:`message_id.txt` 只有 41 / 74 / 78 / 81 四行改成墓碑,其余为他人新增方法的追加行,**没有删行**;
  两个 handler 的 Route 方法连同方法守护段已被生成器去掉。`generated/robot/proto` 目前也已纳入生成器的孤儿产物清退范围,不再是流水线之外的旧快照。
- `proto_field_checker_test` 的两条用例改用 `ProtoFieldCheckerTestSubPB` / `items`(阈值语义不变)。

2026-11-05 残留清理:正式 proto、handler 和 C++/Go 绑定已无这一族方法,剩下的旧活编号仅在
`generated/proto/{db,login}/proto/service_id.txt` 与 `generated/robot/proto/service_id.txt` 三份无人读取的快照。
由生成器定向清退这三份整文件,现行编号仍只取 `proto/message_id.txt`。清退只匹配暂存根部的固定文件名;
源目录仍有 `service_id.txt` 时保留,源检查报错则停止。其他文本、子目录同名文件、正式绑定目录和消息号墓碑均保留。
`NodeRouteMessageRequest` 仍承载 `Gate.SendMessageToPlayer` 的玩家推送,与本次退役接口不同,契约及调用链保持原样。

### 20.3 退役无发起端的四个方法(已从 proto 删除,1 / 40 / 42 / 56 留墓碑)

| 方法 | 号 | 核实依据(全仓含 Go / robot / Java 无发起端) | 权威路径 |
|---|---|---|---|
| `Gate.PlayerEnterGameNode` | 42 | 与 `Scene.PlayerEnterGameNode`(gate 调用,不退役)不是一个方法 | Kafka RoutePlayer → `scene_route_helper.h` |
| `Gate.BindSessionToGate` | 56 | login 的 `SendBindSessionToGate` 走 Kafka,不是这条 RPC;该 RPC 不带登录代次 | Kafka BindSession → `BindSessionEventHandler` |
| `Scene.SendMessageToPlayer` | 1 | 玩家推送走 `Gate.SendMessageToPlayer`(`player_message_utils.cpp`) | gate 推送 / Kafka / 持久收件箱 |
| `Scene.InvokePlayerService` | 40 | 无调用方;退役同时关掉「节点路由直达 Gm* / 回档 handler」的旁路 | `ProcessClientPlayerMessage`(唯一按 `gPlayerService` 派发的入口) |

- 分两步落地。第一步:四个方法改为显式拒绝(gate / scene 各一份 `RejectRetiredCall`,WARN 关键字 `Rejected retired RPC`)。
  第二步(2026-10-16 同日):Route 一族的墓碑已落盘、不再计入「本轮新增」,于是把这四个方法也从 proto 删掉——下一次 regen 恰好新增 4 条墓碑,
  卡在上限内;同批删掉只被它们使用的 `RegisterGameNodeSessionRequest` / `Response`(message.proto)、`BindSessionToGateRequest` / `Response`
  (gate_service.proto)、`NodeRouteMessageResponse`(message.proto)。`NodeRouteMessageRequest` 仍被 `Gate.SendMessageToPlayer` 使用,保留。
  全仓(C++ 非生成、Go、robot、Java 代码)没有这些消息的手写使用者。
- regen 之前生成头仍声明这四个方法,所以守护段里先就地 `controller->SetFailed(...)` 作过渡(调用方得到 `RPC_ERROR(HANDLER_FAILED)` / `kRemoteFailed`);
  当晚 regen 后方法连同守护段已被生成器去掉,不留死代码。`RejectRetiredCall` 与它用的
  `rpc_channel_stats.h` include 已从两个 handler 删除。regen 之后墓碑号是注册表空槽:新二进制本地发不出(`kNotSent`「message id not dispatchable」);
  旧二进制的对端发来时,服务端在派发前回 `RPC_ERROR(INVALID_REQUEST)`(`rpc_channel.cpp` 的 `IsDispatchableMessageId` 判据),调用方得到 `kRemoteRejected`、确定未执行。
- `SendErrorToClient` 唯一的调用方是 `Scene.InvokePlayerService`(七处全在它的方法体里;`Scene.SendMessageToPlayer` 与 `ProcessClientPlayerMessage` 从未调用),
  `cpp/libs/engine/core/network/error_handling_system.h` 连同 `core.vcxproj` / `.filters` 条目一并删除。
- 没有为退役写专门的自动化回归:regen 后方法不存在,墓碑号由 `IsDispatchableMessageId` 的既有测试覆盖;替代验证见 §20.7 第 4 步。

### 20.4 剩余调用点迁移(交接 §3 (a)–(d))

- (a) `RpcSession` 构造时连接为空直接 `LOG_FATAL`(私有 `LoopOf`);`loop_` 改 `std::reference_wrapper<EventLoop>`;`FailNotConnected` 只剩一行 `RpcChannel::FailNotSent`。
  以前连接为空时 `loop_` 留空、channel 不在时 `CallMethod` 的 done 被就地丢弃,违反「恰好一次、永不同步」。测试:`SessionWithoutChannelFailsCallsExactlyOnceThroughTheLoop`、
  `RpcSessionDeathTest.NullConnectionIsFatal`。
- (b) 握手:运行期表 `kNodeTypeToMessageId` 删掉,改为 `VisitHandshakeRpc` + typed `CallMethod<Method>`(§10 末条已更正);`OnHandshakeCallDone` 收
  `std::shared_ptr<NodeHandshakeResponse>`,不再手写 descriptor 校验与 `static_cast`。Gate 项保留为入站白名单,由 `HandshakeTypeWhitelistAdmitsSceneAndGate` 守住。
  行为差异只在生成物不同步时出现:注册表的响应类型与 tag 不符时,以前收到应答后校验失败每 0.5s 重试,现在发送时就 `kNotSent`、等下次重连再握手。
- (c) `scene_entry_dispatch.cpp`:`SendRequest<ScenePlayerEnterGameNodeRpc>(req)`,线上字节与返回值语义不变。
- (d) `ProcessClientPlayerMessage` 不再回显 `session_id`(gate 已在调用点 lambda 捕获会话);proto 字段不 reserved,两个测试夹具仍拿它当关联标记。

### 20.5 dev_tools 旧生成器防护(交接之外,为「一次落完」加的保险)

- `proto-gen-run` 先比较选中的 exe 与生成器源码(非 `*_test.go` 的 `*.go`、全部 `*.tmpl`、根目录 `go.mod` / `go.sum`;排除 `cpp/`、`etc/`、`bin/`)的写入时间:
  默认路径 exe 旧时告警并改走 `go run ./cmd`;`-UseBinary` 时直接拒绝,提示先 `proto-gen-build` 或改用 `-UseGoRun`。
- `proto-gen-build` 成功后把两个 exe 的写入时间打成「构建开始时刻」,构建期间别的会话保存的源码仍判旧。
- 只比时间不比内容:只 touch 源码会多判;删除、改名、保留写入时间的复制判不出来。绕过 dev_tools 直接跑 exe 不受保护。
- 测试:`tools/scripts/tests/dev_tools_proto_gen_exit.tests.ps1` 由 24 例增到 35 例。

### 20.6 文档与注释同步

`proto/README.md`、`proto/friend/friend.proto`(旧发号注释改为历史说明)、`robot/travel_smoke_wire.go`、`client_gm_gate_test.cpp`、`player_service_interface.h`、
`player_currency_handler.cpp` / `player_rollback_handler.cpp` 守护段注释;`guild-phase2/04-asset-channel.md`、`player-handler-deferred-reply.md`、
`async-load-disconnect-reconnect-race.md`、`cross-zone-scene-travel.md`、`client-access-band-routing.md`、`reliable-player-inbox-20261014.md`
各追加一句补注(不改旧结论);`cpp/nodes/gate/gate_gm_client_messages.h` 里「proto 一改就漂移」的注释按墓碑规则改写。第一步曾把日志关键字由 `Rejected deprecated RPC`
改为 `Rejected retired RPC`;第二步删掉 `RejectRetiredCall` 后两个关键字都已不存在,现行判据见 §20.7 第 4 步(§18.4 第 7 步已加指针)。
`player_lifecycle.cpp` 约 167 行(RpcSession 断连时的行为)与约 2690 行(会话绑定的用途)两处过时注释也已更正(只改注释行,未碰 `IsSceneChangeBusy`);
`docs/design/error-reporting.md` 对 `SendErrorToClient` 的引用加了删除说明。

### 20.7 验证

已有证据(都不是针对本批的专项验证):

- 第一步:Codex 2026-10-16 05:41–05:52 在共享工作区串行构建 rpc、scene、gate 等工程全部退出 0,时间晚于第一步 C++ 文件的最后改动(05:21)
  (`docs/PROGRESS.md` 当日「全球大厅续批 C++ 最终构建」条)。
- 第二步:当晚 23:31 有会话用新生成器 regen,结果核对过——`message_id.txt` 0–313 连续、8 条墓碑(1 / 40 / 41 / 42 / 56 / 74 / 78 / 81)、
  `kMaxRpcMethodCount = 314`,两个 handler 头不再声明这四个方法,守护段随方法一起消失。Codex 随后的验证(PROGRESS「C++ gRPC muduo 第 3–5 批:Codex 验证续跑」条)
  记录 `proto-gen-build` 与生成器 `go test ./internal/... ./cmd` 全部通过,proto / core / rpc 等库编过;整解构建被 `cpp/libs/services/scene/world/world.cpp`
  缺 `tlsEcs` 声明阻断(与本批无关,工作区已有人补 include),gate / scene 节点在第二步之后尚无编译证据。
- 未跑:`rpc_controller_test`、`proto_field_checker_test`、`routing_identity_test`、dev_tools 的 Pester 测试、冒烟。

1. protogen:`cd tools/proto_generator/protogen; $env:GOTOOLCHAIN='local'`;`gofmt -l ./internal ./cmd` 无输出;`go vet ./internal/... ./cmd`;
   `go test -mod=readonly ./internal/... ./cmd`(重点 `TestAssignMessageIds*`、`TestCheckMessageIdInputComplete*`、`TestParseMessageIdFile*`、`TestRender*`、
   `TestRpcMethodMetaInitLinesHaveNoHandler`、`TestGenerateWithSuffixSkipsReservedMessageIds`)。
2. 不动点(两步的 regen 都已由并发会话完成,这里是复核):`proto-gen-build` 后连跑两次
   `proto-gen-run -UseBinary -ConfigPath tools/proto_generator/protogen/etc/proto_gen.no-unity.yaml`,两次都不应出现「RPC method no longer in proto」WARN,
   `proto/message_id.txt` 零 diff(仍是 8 条墓碑、无删行),第二次整体零 diff;`git -C ..\mmorpg-client status` 不变。批 7 不走 dev.bat(它用默认 yaml,会写客户端仓)。
3. C++:`rpc_controller_test`(Rebuild)、`proto_field_checker_test`、`routing_identity_test` 串行 `/m:1` 编译并运行;`rpc_controller_test.exe` 另跑
   `--gtest_filter=RpcClientLoopback.*:RpcSessionDeathTest.*:RpcChannel*:RpcChain* --gtest_shuffle --gtest_repeat=50`。
4. 冒烟:`robot -c etc/travel_smoke.yaml` 与 robot_smoke;握手成功;`[RpcChannel] summary` 的 timeout / late_reply / legacy_id0_reply 为 0;
   gate / scene 日志里 `[RpcChannel] rejecting request: message_id=(1|40|41|42|56|74|78|81) ` 为 0(有就说明还有旧二进制在发已删方法,
   `rpc_channel.cpp` 的 `RejectRequest` 日志);`Rejected retired RPC` / `Rejected deprecated RPC` 这两个旧关键字代码里已不存在,不用再查。
   退役方法的替代验证(可选,需要能发原始帧的工具):向 scene 发 1 / 40、向 gate 发 42 / 56,应得 `RPC_ERROR(INVALID_REQUEST)`(`kRemoteRejected`)。
5. `pwsh -NoProfile -File tools/scripts/tests/dev_tools_proto_gen_exit.tests.ps1`:`total=35 pass=35 fail=0`。
6. robot:regen 之后 `cd robot; go mod vendor; go build -mod=vendor ./...`(vendor 会带上 go/proto 下别人未提交的改动,逐 hunk 审)。
7. Java:主仓提交本批后在 Java 仓重跑 ContractSync(当前 Java 工作区已同步了带墓碑的副本,但 `SOURCE.properties` 记的提交与内容对不上),
   再 `./mvnw -B -pl game-proto -am test`。

**并发提醒**:其他 worktree(`.claude/worktrees/*`、Gemini 工作树)里的生成器早于墓碑。从这些树合入时只带 proto 源码与手写代码,
不带 message_id.txt 与生成物,统一在主工作区用新生成器 regen;合入后确认 message_id.txt 没有删行、`reserved:` 行没有变回活行。

**双版本(AGENTS §12)**:墓碑格式与 Route 一族删除涉及客户端契约文件(message_id.txt 与 proto),Java 侧读墓碑已在 `15058ad` 完成,ContractSync 待主仓提交后重跑;
四个方法的退役、RpcSession / 握手 / dev_tools 都是 C++ 服务端内部,Java 不适用。Java 仓 `PARITY.md` 已登记。

## 21. 链路心跳:检测半开连接(2026-11-05 落码;11-08 Gemini 编译通过、17 个单测全过;冒烟未跑,见 §21.11)

§8.3 的握手只在建连时确认一次对端身份,之后链路是否还活着没有人检测。本节补上传输层的存活检测。它纯属传输层,不触发任何业务逻辑(§8.3「重连为什么不需要业务逻辑」)。

### 21.1 现状与缺口

- 节点链路只靠系统 TCP keepalive:muduo `TcpConnection` 构造时 `setKeepAlive(true)`(`muduo_windows/src/muduo/net/TcpConnection.cc:63`),探测参数用系统默认,Linux 与 Windows 都是空闲 2 小时后才开始探测。
- 对端主机断电或网络分区时,FIN / RST 不会到达。这时有三处同时失效:
  - 出站侧 `RpcClient::IsReady()` 一直为真;
  - 单向 `SendRequest` 写进内核发送缓冲就算成功,实际静默丢失,包括移动类客户端消息、断线代发 ExitGame、`PlayerEnterGameNode`;
  - 入站侧 scene 经 `RpcSession` 的推送同样静默丢失,包括 AOI、进场通知、踢线。
- 只有两件事会结束这种状态:
  - 某次需要应答的调用自己超时(10–12s,§4.5),但超时不会断开连接;
  - etcd 租约到期摘节点(`NodeTTLSeconds` 60s)。
  在那之前,路由方看到的链路一直「可用」。

### 21.2 做法:两端对称的写空闲心跳 + 读空闲判死

信封新增 `GameMessageType.HEARTBEAT = 5`(`proto/common/base/rpc_message.proto`)。心跳帧只有 `type`,没有调用号、message_id 和载荷,线上 14 字节(长度 4 + `RPC0` 4 + 载荷 2 + 校验 4)。

开了心跳的一端只做两件事。节点链路两端都开。

1. **写空闲**满 `interval`,即这段时间本端一帧都没发出:发一帧 HEARTBEAT。
2. **读空闲**满 `idleTimeout`,即这段时间没有从对端收到一个字节:`forceClose()` 这条连接。

收到的任何字节(业务请求、回包、心跳)都说明对端活着;发出的任何帧都说明本端不空闲。所以忙的链路一帧心跳都不发。收到 HEARTBEAT 时不派发、不回包、不计流量统计,读到即丢。

判死之后只走既有路径,不新增任何收尾:

- 出站侧(gate 的 `RpcClient`):DOWN → 在途调用以 `kDisconnected` 失败(§6.1)→ muduo `enableRetry` 重连 → §8.3 握手 → Ready。
- 入站侧(scene 的 `RpcServer`):DOWN → `OnDisconnect` → `RemoveRpcSessionsBoundTo`(§6.2)。
- `forceClose()` 当场把连接置为 kDisconnecting,`RpcClient::IsReady()`、`RpcSession::IsConnected()` 立刻变假。之后的业务发送当场以 `kNotSent` 或 `false` 失败,不会再写进死连接。
- 不重放、不补发、不遍历玩家。实例是否消失仍只看 etcd(§8.3)。

### 21.3 为什么两端对称,而不是「出站 ping、入站回 pong」

两端各自检测,就要求每一端在每个 `interval` 里至少收到对端一帧。如果只有一方发 ping,它必须在「写空闲**或**读空闲」时都发,只看一种都会误判:

- 只按写空闲发:gate 持续向 scene 发单向的 MoveSync(单向调用没有回包),而场景里只有这一个玩家在动、scene 没有东西要推回来。gate 永远不写空闲,不发 ping,也收不到 pong,15s 后把健康链路判死。
- 只按读空闲发:scene 持续推 AOI,而 gate 没有客户端消息要转。gate 永远不读空闲,不发 ping,scene 收不到任何帧,把健康链路判死。

对称心跳里,每一端只承诺一件事:每个 `interval` 至少给对端一帧。两端规则相同,全部实现在 `RpcChannel` 里,不需要应答类型,也不用区分入站和出站。AMQP 0-9-1、STOMP 的心跳就是这样做的。空闲链路上的流量与 ping/pong 相同,每个 `interval` 每个方向一帧。任务要求的「出站侧空闲就发 ping」照样满足:出站侧写空闲时发,入站侧也一样。

### 21.4 取值(`network/rpc_link_liveness.h` 的 `kNodeLinkHeartbeat`)

| 常量 | 值 | 理由 |
|---|---|---|
| `interval` | 5s | 空闲链路每 5s 每个方向 14 字节。gate 的链路数等于本 zone 的 scene 数,开销可以忽略。一个判死窗口内能收到 3 帧 |
| `idleTimeout` | 15s(= 3 × interval) | 健康的空闲链路上,相邻两次「收到」最长相隔 interval + 2 × checkPeriod ≈ 7s:发送方在节拍上才判出写空闲,接收方在节拍上才记下收到,各晚一个节拍。余下约 8s 留给两端 loop 卡顿与网络抖动。从对端最后一帧算起,15–16s 后判死 |
| `checkPeriod` | 1s | 精度 ±1s。每个 channel 每秒一个定时器,gate 有几条 scene 链路就有几个,开销可以忽略 |

- 15s 与客户端请求超时(15s)、gate→scene 调用超时(12s)在同一量级。对端死掉时,在途调用以 `kTimeout` 或 `kDisconnected` 结束,两者同属「结果未知」(§4.3 (d)),调用方处理相同。它是 etcd 租约(60s)的四分之一,比系统 keepalive(2h)短两个量级以上。
- 不再缩短:scene loop 卡住 15s 已经是节点级故障。阈值再短,几秒的卡顿就会变成重连,而带着未读数据关闭连接会回 RST,对端接收缓冲里还没读的帧会一起丢掉。
- 不再拉长:单向消息静默丢失的窗口会随之线性变长。
- 写成编译期常量,两端用同一份,不走 yaml:只改一端就等于混跑(§21.6)。头文件用 `static_assert` 锁住两条:`interval + 2 × checkPeriod < idleTimeout`,以及 `idleTimeout = 3 × interval`。
- 与 Java 版 NodeLink 同值(`link-ping-interval: 5s`、`link-idle-timeout: 15s`),两版判死节点链路前容忍的静默时长一致。

### 21.5 实现

- **判定是纯逻辑**。`RpcLinkLiveness`(`network/rpc_link_liveness.h`,只依赖 `<chrono>`)不做 I/O、不读时钟,时刻全由调用方传入,所以能用合成时刻单测(同 `InflightIndex` 的测法)。
  - 收发路径只置位(`OnReceived` / `OnSent`),热路径不读时钟。每次检查把置位折算成「本次检查时刻有过收 / 发」。折算最多晚一个节拍,方向保守:心跳最多晚发一个节拍,判死最多晚判一个节拍,都不会提前。
  - `Check(now)` 返回 `Verdict{checkGap, inboundSeen, idleDeferred, closeIdle, sendHeartbeat}`。返回 `sendHeartbeat` 时调用方随即发帧,函数已把它记为本次检查的发送。
  - **本端卡顿不怪对端**。如果本次检查距上次超过 2 × checkPeriod,说明本端 loop 卡过,对端的帧可能还在接收缓冲里没读。Linux muduo 的 timerfd 与连接 fd 在同一次 `epoll_wait` 里返回、处理先后不定,而且一次最多返回 `events_.size()` 个 fd。所以这一次不下「对端已死」的结论(`idleDeferred`,计入 `link_idle_deferred`),留到下一次检查再判;心跳照发。
- **`RpcChannel` 接线**。`RpcChannel::Create(..., std::optional<RpcLinkHeartbeat> heartbeat)` 传了值才启用,默认关;参数不合法时 `LOG_FATAL`。
  - `OnMessage`(收到字节,解码之前)调用 `OnReceived`。按字节而不是按完整帧算,大帧慢慢到也算对端活着。
  - `SendFrame` 调用 `OnSent`。请求、回包、单向、拒绝都经过它。心跳帧由 `SendHeartbeat` 直接写,不经过 `SendFrame`,所以不会按 message_id 0 记流量,也不置位。
  - `OnRpcMessage` 开头遇到 HEARTBEAT 直接返回,排在大小告警、流量统计、派发之前。
  - 检查节拍:每个 channel 一个 `runAfter(checkPeriod)`,触发后重挂。它只捕获 `weak_ptr<RpcChannel>`,从不 cancel(同 §4.5 的超时 tick)。channel 没了,lock 失败即止;连接不再是已连接状态(判死 `forceClose` 之后、DOWN 之后),就不再重挂。
  - 与超时 tick 互不相干。`Close()`(关机阶段 0)之后心跳照常:关闭只拒新调用,不能让对端在本端排空期间把链路判死。
  - `CheckLinkLiveness(now)` 公开,在 loop 线程调用。它既是节拍的本体,也是单测接缝,同 `SweepTimeouts`。
- **只在节点装配处开启**,同 `Readiness::kAfterHandshake` 的做法(§8.3):
  - 出站:`NodeConnector::ConnectToTcpNode` 在 `connect()` 之前调 `client->setLinkHeartbeat(kNodeLinkHeartbeat)`。
  - 入站:`Node::StartRpcServer` 建出 `RpcServer` 后调 `rpcServer->setLinkHeartbeat(kNodeLinkHeartbeat)`。gate、battle 的 `RpcServer` 端口给客户端和战斗边缘用,`SetAfterStart` 里换掉了 `RpcServer` 的回调,所以实际只有 scene 的入站节点链路用到它。
  - 默认关:测试夹具与直接 `Create` 的 channel 行为不变。
  - **两端必须都开**:只检测、不发心跳的一端,会在对端写空闲时把健康链路判死。
- 生命周期(AGENTS §11.7):只存 `weak_ptr<TcpConnection>`,节拍只绑 `weak_ptr<RpcChannel>`,不新增任何强引用。全部在 loop 线程上执行。
- `RpcServer` 新增 `setConnectionObserver`,与 `RpcClient` 的同名接口同义:在本类自己的 UP / DOWN 处理之后同步调用。生产代码不调用它,它是测试隔离接缝(AGENTS §11.5):测试靠它拿到入站连接上的 channel,喂合成时刻。

### 21.6 兼容

- 同 zone 的 gate 与 scene 必须同批升级(项目未上线,负责人 2026-10-18 确认;与 §18.1 同口径)。混跑会这样:
  - 旧二进制收到 HEARTBEAT,计入 `unknown_type` 后丢弃,不断连;
  - 旧二进制不发心跳,新的一端在对端写空闲满 15s 时关掉链路,于是重连、握手、再关,反复抖动。`link idle timeout` 日志与 `link_idle_closed` 计数可见,不会写坏数据。
- 直连 scene RPC0 端口的外部工具(`GmGracefulShutdown`,仓库内没有发送方)必须在 15s 内发出任意一帧,否则连接会被关掉;15s 内完成的一问一答不受影响。

### 21.7 可观测性

- 每次判死打一行 WARN,不采样。每次死亡、每条链路只有一行,与「断连每次一行」(§12)同口径:
  `[RpcChannel] link idle timeout, forcing close: peer=<ip:port>, silent_ms=<n>, idle_timeout_ms=15000, outstanding=<k>, occurrences=<n>`
- 推迟判死按 `ShouldLogRpcEvent` 采样打 WARN:
  `[RpcChannel] link idle verdict deferred, local loop stalled: check_gap_ms=<n>, silent_ms=<n>, peer=<ip:port>, occurrences=<n>`
- `[RpcChannel] summary` 末尾追加 `link_idle_closed=` 与 `link_idle_deferred=`,`stress_summarize.ps1` 的 RPC0 段同步打出这两项。正常运行时两项都应为 0。
- 心跳的收发次数不进汇总行。空闲链路上它每 5s 都在变,这行就会每 30s 打一次,失去「计数变化才打」的意义。心跳不正常时会体现为 `link_idle_closed` 增长。

### 21.8 测试(`cpp/tests/rpc_controller_test/rpc_link_heartbeat_test.cpp`)

- **A 纯逻辑 `RpcLinkLiveness.*`**:合成时刻,按 1s 步进模拟节拍。覆盖:
  - 写空闲满 interval 恰好发一次,早一纳秒不发;任何发送都推迟心跳;
  - 读空闲满 idleTimeout 才判死,早一纳秒不判;任何收到都重新计时;
  - 迟到的检查推迟判死,下一次准时的检查才判;迟到那次检查之前收到过字节,就不算空闲;
  - 参数校验。
- **B 真实回环 `RpcLinkHeartbeatLoopback.*`**:测试取 `checkPeriod = 1h`,真实节拍在用例寿命内不会触发,一律由 `CheckLinkLiveness` 的合成时刻驱动。建连前后各取一次时刻 t0 / t1,真实建连时刻必在其间,同 §4.5 的测法。覆盖:
  - 出站写空闲时,线上恰好出现一帧 HEARTBEAT(type=5、id=0、message_id=0、无载荷),用屏障帧证明没有多发;
  - 出站读空闲判死:判死的同一栈上 `IsReady()` 已为假;在途调用以 `kDisconnected` 失败恰好一次;对端看到 DOWN;`enableRetry` 重连出新 channel;`link_idle_closed` +1;
  - 对端发来一帧 HEARTBEAT,判死时刻整体后移;
  - 收到 HEARTBEAT 不派发、不回包、不计 `unknown_type`,用屏障请求证明;
  - 入站:真身 `RpcServer` 的每条连接都带心跳,写空闲时发帧,读空闲时判死,DOWN 清掉连接的 context;
  - 默认关:没开心跳的 channel 什么都不做;
  - `Close()` 之后心跳照发;
  - 汇总行含 `link_idle_closed=` 与 `link_idle_deferred=`,这是与 `stress_summarize.ps1` 的契约。

### 21.9 残余

- 从对端最后一帧到判死有 15–16s,其间发出的单向消息照样会丢,由各业务协议兜底(§8.3)。
- 本端 loop 持续迟到(每次检查都相隔 2s 以上)时,判死会一直推迟。这时本端已经无法服务,对端会从它那一侧判死并关闭连接,etcd 租约兜底。另外,卡顿恢复后 1s 内如果还没读完积压(例如积压的连接极多),仍可能误判一次。
- 心跳只证明对端的 loop 与网络还在转,不证明业务健康。业务卡死而 loop 照转的情况不归链路管。
- 系统 TCP keepalive 保持开启,作为最后一道兜底。

### 21.10 双版本(AGENTS §12)

Java 版节点链路已有等价机制,具体是:

- gate 在链路就绪后每 5s 发一次 `LinkPing`(`game-gate/src/main/java/com/game/gate/link/SceneLink.java` 的 `startHeartbeat`);
- scene 回 `LinkPong`(`game-scene/src/main/java/com/game/scene/link/NodeLinkHandler.java`);
- 两端都用 Netty `IdleStateHandler` 按读空闲 15s 判死:gate 取 `link-idle-timeout: 15s`,scene 取 3 × ping 间隔。

Java 侧不需要改代码,只剩一项待做:同步 `game-proto` 里 `rpc_message.proto` 的副本(新增一个枚举值;Java 不解析 RPC0 信封)。已在 Java 仓 `PARITY.md` 末尾登记。

### 21.11 验证状态

验证步骤见 `docs/PROGRESS.md` 2026-11-05「节点链路应用层心跳」条目:proto 生成 → 串行编译 → 单测 → 冒烟,另有可选的进程挂起演练。截至 2026-11-10:

- **编译**:已通过。2026-11-08 Codex 主仓整解 `msbuild game.sln /m:1` exit 0,所在 HEAD `c17837c9c` 含本节全部代码;gate、scene、battle 的 Linux Debug 镜像 11-06 已构建通过。
- **单测**:已通过。2026-11-08 Gemini 在快照 `f6fddb466` 上全量运行 `rpc_controller_test`,328 PASS、0 FAIL,另有 2 个既有的 DISABLED 基准;本节 17 个用例全部 OK。原始日志在 `build/verification/muduo-minimal-linux-interop-20261022/resume-20261106T025137191Z/windows-tests-current/rpc_controller_test.stdout.log`。该快照与 main `e0790ad40` 的心跳相关源码逐文件零差异。
- **未做**:冒烟(`[RpcChannel] summary` 的 `link_idle_closed` / `link_idle_deferred` 为 0)与可选的进程挂起演练,即上述条目的第 4、5 步。

## 22. 入站会话接管:同一对端进程重连时关掉它的旧入站连接(2026-12-07 落码)

> 来源:数据问题 / 覆盖回档 r2 审计第 5 轮,partition-core 尾巴「连接与会话层」(结果文件 `docs/handoff/data-overwrite-audit-r2-round5-20261204/partition-core-tail-conn-session.json`)。本节由 Claude Code **Opus 5.5 Max** 编写:本周 Fable 额度用尽(12-10 重置),负责人改用 Opus 5.5 Max(AGENTS §10.3)。

### 22.1 问题

入站侧(scene)握手成功时只把同 UUID 的 `RpcSession` 换绑到新连接(§8.3),同一 gate 进程此前的入站连接不关,上面没读完的数据照样逐批读出、派发。于是 gate 上同一客户端会话的消息分在新旧两条连接上交错执行:旧连接上更早发出的请求排到新连接上更晚发出的请求之后执行。这推翻了 [client-request-ordering.md](client-request-ordering.md) O2 / §7.1 与 `scene_lane.h` 文件头「单连接 FIFO,scene 按连接顺序执行」的前提:单连接内确实有序,换连接时没有。

时间线(默认配置可达,但要先有特定故障:scene 的 loop 卡顿 ≥ 15s,或 gate 出站缓冲积到 64MB 高水位):

1. scene 的 loop 卡顿(长循环、慢存盘之类)。gate 照常往 scene 写客户端消息:请求按会话单飞,单向消息(移动)直接发。数据堆在 gate 的内核发送缓冲和 scene 的内核接收缓冲里,Linux 默认自动调优下两边加起来可达十 MB 级。
2. gate 侧链路心跳读空闲 15s 判死(§21),或出站缓冲超过 64MB 高水位,forceClose 旧连接 C1。C1 上的在途调用以 `kDisconnected` 失败,gate 给客户端回 1003(结果未知),场景 lane 放行这个会话的下一条消息。已写进内核的数据仍按序送达,最后跟一个 FIN;只有 gate 这一端还有没读的数据时才发 RST(§21.4)。scene 卡着、不往 gate 推东西,所以通常是 FIN。
3. gate 的 `TcpClient` 当场重连出 C2(`removeConnection → Connector::restart`)。scene 的内核在监听队列里完成三次握手,不需要应用层参与。
4. scene 恢复。C1 的积压每轮 loop 只读一段(`Buffer::readFd` 一次约「缓冲可写空间 + 64KB」),要很多轮才读完。scene 自己对 C1 的读空闲判死:检查迟到时只推迟(§21.9),之后 C1 一直有数据进来,判不死;C1 的 FIN 排在积压之后。与此同时,C2 上的握手被处理、成功,gate 收到成功应答就 Ready,把这个会话更新的请求和移动发到 C2。
5. 之后每一轮 loop,C1 的旧积压与 C2 的新消息交替派发。

影响(定为 low,见结果文件):

- **资产不会复制**。乱序不制造第二次执行:旧请求本来就只执行一次。带幂等键的请求(强化、神秘商人购买、创建属性方案、锻造、材料领取、挂机通行证)按存档里的 32 条账本去重;其余写请求靠前置条件挡第二次([client-request-idempotency.md](client-request-idempotency.md))。
- **会被旧值覆盖的是「目标值 / 设置」类请求与位置**。加点与宠物加点传的是目标值,方案切换、各类设置也是设置值:较早发出的旧值后执行,盖掉玩家后来设的新值。C1 上的旧移动在 C2 的新移动之后执行,位置被拉回。这就是「旧 payload 覆盖新」。
- **跨会话、跨进程的迟到不受影响**。`ProcessClientPlayerMessage` 的会话快照(`gate_session_id`)、`login_generation`、`IsStaleGateInstance`(按握手认出的 gate 进程)已经挡住;只有同一会话、同一 gate 进程的消息会被打乱。

还有一个更少见的变体:gate 被 etcd 摘除,节点实体和 `RpcSession` 随之销毁,C1 却还开着(§8.3 第 4 条已说明这种情形);之后同一进程重新握手时建的是新实体,按实体找不到旧连接。所以接管用的表必须与节点实体分开记。

### 22.2 做法:按对端进程接管

`NodeHandshakeManager` 持有一张表:对端进程 `node_uuid` → 它当前握手成功的那条入站连接,只存 `weak_ptr`(AGENTS §11.7)。`OnNodeHandshake` 登记成功之后、回成功之前,调 `TakeOverInboundConnection(peerUuid, conn)`:

- 表里同一 uuid 记着另一条还没断开的连接(`!disconnected()`;只关了写端、还在读的也算),就 `forceClose` 它并记一行 WARN,再把新连接记上;
- 同一连接上的重复握手不关任何连接;不同 uuid 互不影响;
- 每次先摘掉已释放的旧登记(`std::erase_if` + `expired()`),表的大小不超过活着的入站节点连接数;对端每次重启都换新 uuid(`node.cpp` 随机生成),也不会越攒越多;
- 只在登记成功后接管:类型不在白名单、点名的不是本实例(`IsAddressedTo`)、跨 zone 被拒的握手都不碰旧连接。

这就是 MQTT 3.1.1 §3.1.4 的会话接管规则([MQTT-3.1.4-2]:同一 ClientId 的新连接到来时,服务端断开已有的那条)。本仓 battle 直连边对客户端重连也是同一做法(`BattleRoomManager::AttachDirectConnection` 关旧连接)。uuid 每个进程随机生成,不存在两个进程共用 uuid、互相踢的乒乓。

**为什么这样就保证了顺序**。forceClose 把关闭排在本轮 loop 末尾(`queueInLoop(forceCloseInLoop)`),之后旧连接不再读。gate 只在收到握手成功之后才 Ready、才在新连接上发业务(§8.3),成功应答就在本轮写出,所以新连接上的业务请求最早下一轮才会被读到,那时旧连接已经关了。本轮里旧连接如果还读出一段,也全是 gate 更早发出、而且 gate 已经按「结果未知」回过 1003 的消息,执行它们不违反 RPC0 契约,也排不到新连接的业务之后。因此派发处不必再核对「这条连接是否已被取代」。battle 直连那道 `OwnsDirectConnection` 核对另有用途:防被替换的旧连接借玩家身份操作新槽位。

### 22.3 丢掉旧积压的后果

接管关闭旧连接时,它还没读完的数据随连接丢弃(本端还有未读数据,close 发 RST)。这些消息 gate 都已经按「结果未知」处理过:

- 请求-响应消息:gate 在 C1 断开时已回 1003,客户端按幂等键重发,或由前置条件兜底;丢掉它与「在路上丢了」等价。
- 单向消息(移动):后来的移动覆盖,丢了不补(§8.3「推送类消息丢了不补」同一口径)。
- 断线代发的 ExitGame(单向,§8.2):丢了由 Login 断线租约 → player_locator → scene_manager 定向释放收口(§8.3「重连为什么不需要业务逻辑」)。现有两种情形本来就是同一个兜底:gate 在 C1 上还没写进内核的 ExitGame 随 forceClose 丢弃;链路未就绪时 `SendRequest` 返回 false、根本没发出。玩家若随后重连,新会话按 `login_generation` 接回实体;迟到的旧会话 ExitGame 本来也会被会话快照栅栏丢掉。

所以接管不引入新的丢失类别,只是把「旧积压排在新连接之后执行」变成「旧积压在新连接握手成功时丢弃」。

### 22.4 良性竞态

旧握手可能晚于新握手被处理:gate 在 C_old 上握手超时、关掉它、重连出 C_new,scene 却先处理 C_new 的握手。这要求 accept 顺序与建连顺序相反;muduo 每次可读事件只 accept 一条,监听队列先进先出,实际走不到。即便发生:后到的旧握手会关掉活着的 C_new,把 `RpcSession` 绑到 gate 早已关掉的 C_old。gate 看到 C_new 断开就重连、重新握手,接管再关 C_old,多一轮重连后恢复。

不接管时,这个竞态反而更糟:C_old 读到 FIN 后 DOWN,把会话一起摘掉;C_new 仍 Ready,不会再握手。于是 scene 对这个 gate 的推送一直找不到 `RpcSession`,直到 C_new 因别的原因断开。接管让它自愈。

### 22.5 否决的方案

- **等旧连接排空再回新握手**:旧连接半开时(对端的 FIN 丢了)要等 15s 读空闲判死,链路恢复被拖长。排空期间客户端一直收 1003,而积压的请求 gate 早已按结果未知处理过,保住它们换不来正确性。
- **每条消息带链路代次**(握手时发号,scene 丢弃旧代次的消息):效果与关连接相同,都是丢旧积压。但要改 `rpc_message.proto` 信封、跑协议生成、两端派发都要改;关连接还能一并释放旧连接的 fd 与缓冲。
- **只按节点实体上的旧 `RpcSession` 找旧连接**:实体可能先于连接销毁(22.1 的变体),漏掉。
- **在派发处核对连接是否已被取代**:22.2 已说明,节点链路上同一轮里旧连接读出的都是更早的消息,不需要。
- **对端从 etcd 摘除时关它的入站连接**:与 §8.3 / [scene-enter-chain-residuals.md](scene-enter-chain-residuals.md) §14 的设计相反(那时连接上的消息仍要按连接认来源),也解决不了「同一进程重连」这个主情形。

### 22.6 可观测性

| 日志 | 级别 | 含义 |
|---|---|---|
| `Node handshake on a new connection while the same peer's older inbound connection is still open; closing the older connection (session takeover): peer_uuid=<u>, old_conn=<ip:port>, new_conn=<ip:port>` | WARN | 入站侧接管。正常重连时旧连接早已 DOWN,不会出现;出现说明本端 loop 卡顿过,或对端因高水位断开过链路。与 `[RpcChannel] summary` 的 `link_idle_*` 对照着看 |

### 22.7 测试

`cpp/tests/rpc_controller_test/rpc_client_lifecycle_test.cpp` 的 `RpcClientLoopback.InboundTakeoverClosesOnlyTheSamePeersOlderConnection`。用三条真实入站连接:c1、c3 记在同一对端名下,c2 在另一个对端名下。判据:

- 首次登记、同一连接重复登记都不关任何连接;
- c3 登记时,c1 当场置为关闭中;loop 转空后 c1 已断开;
- c2、c3 始终保持连接。

### 22.8 双版本(AGENTS §12)

Java 版节点链路走 Netty:gate 的 `SceneLink` 出站,scene 的 `NodeLinkHandler` 入站。是否同样「同一 gate 重连后旧入站 channel 不关」待核对;有就按同一规则补上(新链路就绪时关同一 gate 的旧入站 channel)。已在 Java 仓 `PARITY.md` 末尾登记。

### 22.9 验证状态

- **编译已过**(2026-12-22 补):含本节代码的 `fe2e71d89`、`0235a026e` 两次提交,C++ 构建门禁(Linux,`cpp-build-ci.yml`)都把 scene / gate / battle 三个节点真编译过,绿。
- **单测还没跑过**:那几次 CI 只跑 `turn_battle_engine_test`。清单 `cpp/tests/linux_ci_tests.txt`(2026-12-22 另一窗口新加,未提交)已收进 `rpc_controller_test`,提交之后每次推送都会跑;在那之前由 Gemini 跑 `rpc_controller_test --gtest_filter=RpcClientLoopback.*:RpcClientHandshakeLoopback.*`。红了把第一条失败用例的原文交回 Claude。
- **第二人复核**(2026-12-22,Opus 5.6 Max,分区推演窗口,不是本节的作者):逐行重读,没有必修。核过三处:`forceClose` 只排队、不在 `TakeOverInboundConnection` 里重入;接管先于回成功,所以新连接上的业务不会早于旧连接关闭;表里只存 `weak_ptr`,每次先摘已释放的。
- **两个只读预检**(`test_cpp_no_raw_pointer_member.py`、`test_cpp_async_callback_capture.py`)通过,12-22 又跑过一次。

## 附录 A:主要事实证据

- 信封与派发:`proto/common/base/rpc_message.proto:4-31`;`game_channel.cpp:97,280-305,342-379,386-409,440,454-495,531-552`。
- 拓扑:`gate/main.cpp:217-219,353-391`;`scene/main.cpp:85-87`;`battle/main.cpp:283-290`;`node_connector.cpp:122,129-144`;`rpc_server.cc:64-81`;`rpc_session.h:16,65`。
- 生命周期:`rpc_client.h:23-30,73-89,159-198`;`node.cpp:1137-1236`;`node_entry.h:157-178`;`muduo_windows/src/muduo/net/EventLoop.cc:100-113,143-153`;
  `TcpServer.cc:39-51`;`TcpConnection.cc:92-110,239-247,334-345`;`TcpClient.cc:73-102`;`ProtobufCodecLite.cc:104-139`。
- 定时器:`third_party/muduo/muduo/net/TimerQueue.cc:180-198`;`muduo_windows/src/muduo/net/TimerQueue.cc:200-221`;`Timestamp.cc:55-61`;`docs/design/muduo-timer-cancellation-hazards.md`。
- 在途表先例:`cpp/libs/services/gate/session/comp/router_lane.h:126-214`;`cpp/libs/engine/muduo_grpc/channel.h:5-12`。
- 生成器:`handler_gen.go:50,96-99,143-145`;`replied_handler_gen.go:145,151-159`;`code_parser.go:32-36`;`service_register_info.go:102-213`;`config.go:247-248`;`service_id_gen.go:23-25`。
- 路由一族:`gate_service_handler.cpp:140-221`;`scene_handler.cpp` RoutePlayerStringMsg 与全局守护段 `:46-94`;`proto/message_id.txt:42,75,79,82`。
- muduo 原版:`third_party/muduo/muduo/net/protorpc/{RpcChannel.h,RpcChannel.cc,RpcServer.cc,rpc.proto,README}`;
  github.com/chenshuo/muduo `examples/protobuf/{rpc,rpcbalancer,resolver}`;github.com/chenshuo/muduo-protorpc(cpp11 分支)。
