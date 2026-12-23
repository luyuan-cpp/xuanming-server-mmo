# gate 连接准入控制：muduo 无条件 accept 的业界解法与本仓落地 (2026-09-03)

> **状态（2026-11-19 更新）：** 本文起初是调研 / 设计文档；§6 的清单已陆续落码，各节自带状态：
> P0-1（fd 上限）、P0-2（握手死线；**未验签独立预算 / LRU 淘汰 / 按概率早拒，2026-11-19 落码，未编译；同日补了 loop 卡顿时不淘汰、
> 运维覆盖变量、battle 直连同一套**）、P0-3（LogLevel）、P0-4（accept 资源耗尽降级）、
> **P1-1 ~ P1-4（准入前移到 Acceptor、拒绝发 RST、新建连接速率闸、连接类指标，2026-11-12 落码，未编译）**、
> **P2-2（gate 按来源前缀限速，缺省关闭、开了只在承压时生效，2026-11-19 落码，未编译）**。
> **2026-11-26 落码（未编译）：G10 验签前只收 4KB 以内的帧、§5 第 5 条已验签连接重发验签改为不回包并计非法包、
> G12 会话号序号位宽改用自己的常量、P2-1 `TCP_DEFER_ACCEPT`（gate 与 battle 直连）、P1-5 的 safe sysctl（gate / battle Pod 上的 keepalive 与收发缓冲上限，部署模板，未运行）。**
> **2026-11-26 P2-4 票据先行改为做掉（负责人要求，未编译）：** 建连到验签成功之前 gate 只留一条未验签记录（连接 weak、建连时刻、代次），
> 不发 session_id、不建 `SessionInfo`；验签成功才发号建会话。battle 直连同一做法（握手或探测授权验过之前不建 `DirectSession`）。
> 同日早些时候写的「定为不做」与它的三条理由已改写进该节（为什么不再成立）。**P1-5 的 NetworkPolicy 已由端口白名单那批做完；
> P2-3 第 4 条（排队）已由 login 登录排队承担。**
> P2-3 第 3 条（断线重连优先）核对后已由 login 做了（见该条）。P1-5 的 `resources.requests` 2026-11-26 由会话「gate 未验签连接预算、LRU 淘汰与按概率早拒」落码，状态以 P1-5 那张表为准。
> **2026-11-26 全线复核（最高档模型，未编译）：** 修了 battle 两处（契约测试跟着成员改名对齐；找最老一条未认证直连不再另取时钟），
> 补记了 §8.1「一次洪水里各道闸怎么接力」、§8.2「水平扩展：准入状态全在本进程」与 P0-2 的半关闭规则、已知局限。至此本文要写的代码都已写完，剩编译、测试与 §9.7 的压测校准。
> 文中引用的 `client_message_processor.cpp` 已更名为 `client_session_handler.cpp`，§4、§5 里的行号是 2026-09-03 的，以当前文件为准。
>
> 回答的是
> [`client_message_processor.cpp`](../../cpp/nodes/gate/handler/rpc/client_message_processor.cpp) 第 443-451 行
> 那段注释自己提出的问题——「muduo 的 `TcpServer` 无条件 accept，有没有更好的办法？业界标准做法是什么？」
> 以及 [`cpp/nodes/gate/SECURITY.md`](../../cpp/nodes/gate/SECURITY.md) 第 4 节末段自认的那个洞：
> 「该上限只约束资源总量，不替代握手超时、每来源限速或 L4 防护；**未认证连接仍可长期占满全部槽位**。」
>
> **本文推翻了两条流传中的前提：**
> 1. ~~gate 是服务端先说话（accept 后下发 session_id）~~ → **错**。`HandleConnectionEstablished`
>    全程零 `send`，session_id 只经 gRPC 发给 login/scene，从不写回客户端 socket。
>    gate 是**客户端先说话**，因此 `TCP_DEFER_ACCEPT` 在协议上是可用的（§6.3）。
> 2. ~~容量闸「在限流本身付出代价之前拒掉」~~ → **只对一半成立**。它拒在 `TcpConnection`、
>    两个 1KB Buffer、连接表插入、`epoll_ctl ADD` **全部做完之后**（§4.2）。
>
> 调研方法与证据分级见 §10。

---

## 0. 一句话结论

**muduo 无条件 accept 不是缺陷，是分层的正确位置；业界不存在「更聪明的 accept」，只有四道叠加的闸。**
libuv、Netty、asio、Go `net.Listener` 全都无条件 accept——「多少连接算多」只有业务知道。
真正的问题不是「muduo 该不该帮我挡」，而是**这道闸放在哪一层、用什么判据、拒绝路径有多贵**。

而本仓真正的缺口不在 accept 那一层：**一个纯数量上限没有时间维度，就等于把上限本身交给攻击者当武器。**
所有成熟系统无一例外都给未认证连接配了死线（sshd `LoginGraceTime` 120s、nginx `client_header_timeout` 60s、
Envoy `listener_filters_timeout` 15s、HAProxy `timeout http-request`），gate 一个定时器都没有。

---

## 1. 分层模型：四道闸，各挡各的，谁也替不了谁

| 层 | 手段 | 挡得住 | **挡不住** |
| --- | --- | --- | --- |
| **L3/L4（网络与云）** | Anycast、云清洗、L4 LB、XDP/eBPF | 带宽型（volumetric）洪水 | 完成握手后挂机；且清洗设备常把攻击**转化成**完成握手的形态 |
| **内核 socket 层** | `somaxconn`/backlog、`tcp_syncookies`、`TCP_DEFER_ACCEPT`、nftables `connlimit`/`hashlimit` | 伪造源 IP 的 SYN flood；零字节挂机连接（DEFER_ACCEPT） | 真实 IP 完成握手并发一个字节的连接 |
| **accept 层（进程内，未建应用对象）** | 停止 accept / 准入回调后直接 close | 稳态总量；每次尝试的用户态成本 | 公平性——内核队列是不可区分的 FIFO |
| **握手 / 会话层** | 未认证独立预算 + 死线 + 票据先行 + 每账号并发 | 「占着茅坑不认证」——**本仓唯一真正的洞** | 带宽耗尽 |

**读法**：`tcp_syncookies` 完全挡不住 gate 面对的主要威胁（攻击者用真实 IP 完成三次握手然后什么都不发，
cookie 一点忙不帮）；反过来，应用层再怎么改也吸收不了带宽型攻击。**没有单点银弹**——
凡是把某一层说成「配了就安全了」的建议，都是错的。

---

## 2. 路线之争：「停止 accept」vs「accept 后立刻关」

这是本题最容易站错队的地方。网上（和我最初的判断）常把「停止 accept」说成业界主流，
**这个说法需要限定**。

### 2.1 业界其实不是二选一，而是按「判据需不需要知道对端是谁」分工

- **不需要知道对端是谁**（总量、全局速率）→ 放在 accept **之前**，停止 accept：
  HAProxy 到 `maxconn` 时直接 `l->rx.proto->disable(l)` 摘掉监听 fd；
  Envoy 的 `envoy.overload_actions.stop_accepting_connections`；
  memcached 的 `accept_new_conns(false)`；Go `netutil.LimitListener` 先拿信号量再 `Accept`；
  Apache 靠 worker 忙完自然不 accept。
- **需要知道对端是谁**（per-IP、未认证预算、协议内容）→ **物理上只能**在 accept 之后：
  nginx `limit_conn`/`limit_req`、sshd `drop_connection`、Redis `maxclients`、
  Envoy 的 `connection_limit` network filter。

**分界线是信息可得性，不是偏好。**

### 2.2 对比表

| | 停止 accept（内核队列当拒绝引擎） | accept 后立刻 close（gate 现状） |
| --- | --- | --- |
| 服务端用户态成本 | **零**：零 fd、零对象、零 epoll 项、零 TIME_WAIT | 每条约 3.2KB 用户态 + 3 次 `epoll_ctl` + 6~7 次系统调用 |
| 客户端观感 | 三次握手已完成、`connect()` 已成功返回，但**收不到任何响应** → 表现为「卡在连接中」，客户端分不清「排队中」和「服务端挂了」 | 立即失败，客户端可快速重连别的 gate |
| 内核尾账 | 无 | 服务端是主动关闭方 → **60s TIME_WAIT**；稳态数量 = 60 × 拒绝速率 |
| 公平性 | **无**：内核队列是不可区分 FIFO，合法玩家排在 4000 条攻击连接后面就是等 4000 条 | 无（但至少快速失败） |
| 队列满之后 | 由 `tcp_abort_on_overflow` 决定：默认 0 = 丢掉第三次握手的 ACK、服务端重传 SYN-ACK，客户端指数退避 | N/A |
| muduo 实现难度 | `acceptChannel_` 是 private、`TcpServer` 零暴露 → **必须改 third_party** | 现成 |

### 2.3 对**这个 gate** 的取舍

**推荐：维持 accept-then-close 为主路线，不做「停止 accept」。** 理由三条：

1. **形态不同**。HAProxy 能排队是因为它是代理、后端会恢复；游戏网关面对的是玩家 TCP 连接，
   排队 = 玩家挂着等，体验比明确拒绝更差。memcached 后来专门加了 `maxconns_fast`
   （立即回错误再关）就是为了这个——**同一个软件里两条路线都实现了，快速失败是后加的那条**。
2. **本仓客户端有自动重连**。假连接会把「快速失败 + 换节点」退化成「长时间伪连接 + 雪崩」。
3. **停止 accept 不解决公平性**，而 gate 的真实痛点恰恰是公平性（攻击者占满槽位把真玩家挤出去），
   那要靠**分池**解决，不是靠换拒绝方式。

**但要补两件事**，把 accept-then-close 的成本压下来（§6.2 / §6.5）：把闸门前移到 `Acceptor`，
以及拒绝时用 `SO_LINGER(1,0)` 发 RST 消掉 60s TIME_WAIT。
**（2026-11-12：两件都已落码，见 §6 的 P1-1、P1-2。上表「accept 后立刻 close」一列的成本因此变成：
被拒连接零用户态对象、3 次系统调用（accept、setsockopt、close）、无 TIME_WAIT。）**

> **反对意见（保留在案）**：若将来 gate 前面上了 L4 且真的遇到 volumetric 场景，
> 「极端过载时停止 accept」仍是有价值的最后一档降级（Envoy 的编排就是
> `shrink_heap → reduce_timeouts → disable_http_keepalive → stop_accepting_connections`，
> 停 accept 排在最后）。若要做，**必须双水位滞回**（如 0.95 停 / 0.85 开），否则每断一条连接就 flap 一次 `epoll_ctl`。

---

## 3. 业界做法速查表

| 系统 | 总量闸 | 时间维度（**关键列**） | 每来源 | 备注 |
| --- | --- | --- | --- | --- |
| **nginx** | `worker_connections`（容量，非闸门） | `client_header_timeout` 60s、`reset_timedout_connection`（`SO_LINGER` 0 发 RST） | `limit_conn` / `limit_req`（leaky bucket + burst + nodelay） | `ngx_accept_disabled` 的 1/8 退让**自 1.11.3 起是死代码**（`accept_mutex` 默认 off），别拿它论证「暂停 accept」 |
| **HAProxy** | 全局 `maxconn` → 停止 poll 监听 socket | `timeout client` / `timeout http-request` | stick-table + `track-sc` 的 `conn_cur`/`conn_rate`；`tcp-request connection reject` | `maxconnrate`/`maxsessrate` 的限速也是用「暂停 accept」实现的，不是丢包 |
| **Envoy** | Overload Manager：`global_downstream_max_connections`，文档明确要求 **≤ 系统 fd 上限的一半** | `listener_filters_timeout` 15s | `connection_limit` filter、`local_ratelimit` | 「资源压力」与「降级动作」解耦成两张表，是这一类里最完整的框架 |
| **sshd** | `MaxStartups start:rate:full`（默认 10:30:100） | `LoginGraceTime` 120s | — | **未认证连接预算的教科书实现**：random early drop，`p = rate + (100-rate)*(n-begin)/(max-begin)`，在 n=full 时才到 100%。网上「到 60 就全拒」的说法是错的 |
| **Redis** | `maxclients`，启动时把 rlimit 抬到 `maxclients+32`，抬不上去就**下调 maxclients** 并打日志 | — | — | 「上限永远不能吃满资源」+「预留内部 fd」 |
| **PostgreSQL / MySQL** | `max_connections` | — | — | 保留管理通道是硬规矩：PG `superuser_reserved_connections`；上游 MySQL 是 `admin_address`/`admin_port`（33062）——`extra_port` 是 MariaDB/Percona 的，别混 |
| **memcached** | `accept_new_conns(false)` **与** `maxconns_fast` 两条路线都实现了 | — | — | 最直接的路线对比证据 |
| **Go** | `netutil.LimitListener`（先拿信号量再 Accept） | **无** → 不配 `ReadHeaderTimeout` 就是完整的 Slowloris 洞 | — | 归还信号量依赖调用方真的 `Close`，漏一次永久泄漏一个槽位 |
| **Netty** | 无内建上限 | — | — | idiom 是关掉 server channel 的 `AUTO_READ` |

**提炼出的三条共识**：
1. **分层**——两条路线都要，按判据分工。
2. **分池**——未认证连接必须有独立的、远小于总量的预算。
3. **必须有时间维度**——**无一例外**。这一列是 gate 唯一全空的一列。

---

## 4. 本仓现状：做对了什么，漏了什么

### 4.1 已经做对的（不要在后续审计里重复报，也不要「优化」掉）

- **拒在分配 `SessionInfo` 之前**，且拒绝路径不回任何应答（`client_message_processor.cpp:468-490`）——
  给被拒连接回一条 tip 是净放大，攻击者花一个 SYN、你花一次 protobuf 序列化 + 一次 write。
  （2026-11-26 起更进一步：放行的连接在验签成功之前也不分配 `SessionInfo`、不发 session_id，只有一条未验签记录，见 P2-4。）
- **验签之前的拒绝一律不通知 login / scene**：没验签的连接断开时断开回调第一步摘掉未验签记录就返回（P2-4），
  不会把建连洪峰放大成对 login 的 gRPC 洪峰。
- **日志采样纪律**：容量拒绝 1/1024（`:472-483`）、未认证流量拒绝（`:176-186`）、
  未绑定断开（`:571-584`）、accept 采样（`:571`附近）、codec 解析错误（`codec.cpp:118-131`）、
  未知 proto（`main.cpp:139-151`）。每一条都对应一次踩过的坑。
- **拒连路径统一 `setContext(kInvalidSessionId)`** 让断开回调早退（`:321`），
  避免把 TCP 洪峰放大成对 login 的 gRPC 洪峰。
- **fail-closed 三连**：prod 空 `gate_token_secret` 启动即 `LOG_FATAL`（`main.cpp:71-76`）、
  `gate_max_connections` 越界拒启动（`main.cpp:107-121`）、连接层纵深防御（`:495`/`:522`）。
- `codec` 的 `maxMessageLen` 已从 64MB 收到 64KB（`codec.h:64`），token 比较用常数时间（`:842`）。
- **muduo 官方示例反而是错的**：`examples/maxconnection/echo.cc` 在判上限前无条件 `LOG_INFO`，
  且用 `shutdown()` + `forceCloseWithDelay(3.0)` 让每条被拒连接多占 3 秒 fd。
  **本仓现在的直接 `forceClose` 是对的，不要「向官方示例看齐」改回去。**

### 4.2 漏了什么（逐条带文件:行）

| # | 缺口 | 证据 |
| --- | --- | --- |
| G1 | **未认证连接零死线、零收割器**(2026-11-06 死线已落码;2026-11-19 独立预算 / LRU 淘汰 / 按概率早拒落码;都未编译,见 P0-2。2026-11-26 P2-4 之后,未验签连接不再有 `SessionInfo`,判据数据是未验签记录里的建连时刻,死线与淘汰都按这张按建连先后有序的表做) | 全 gate 只有一个定时器：`main.cpp:134` 声明、`main.cpp:315` 每 10s 上报 player_count。`SessionInfo`（`session_info_comp.h`）**整个结构体没有任何时间戳字段**——今天就算想写 sweeper 也没有判据数据。`setKeepAlive` 在 `cpp/` 下零命中 |
| G2 | **闸门位置比注释声称的晚**：拒绝发生时 `TcpConnection`、两个 1KB Buffer、`connections_` map 节点、`epoll_ctl ADD` 已全部完成。**（2026-11-12 状态：已改，未编译，见 P1-1。）** | `TcpServer.cc newConnection` 先于我们的回调执行；`Buffer.h:45-46`（`kCheapPrepend=8`+`kInitialSize=1024`） |
| G3 | **只有总量、没有速率**。每秒建 5000 条又立刻关的攻击者永远碰不到 `:468` 那条闸。**（2026-11-12 状态：已改，未编译，见 P1-3。）** | `client_message_processor.cpp:468` 是唯一判据 |
| G4 | **`RLIMIT_NOFILE` 全链路无人设**：镜像没设、k8s 没有该 API 字段、进程从不 `setrlimit`。containerd 依赖 systemd v240+ 隐式默认 **soft=1024**——真正生效的上限很可能是 ~1000 而不是 20000，**`GateMaxConnections` 那条分支是够不着的死代码** | `Dockerfile.runtime`/`Dockerfile.cpp` 无 ulimit；`cpp/` 下 `setrlimit` 仅命中 Windows shim |
| G5 | **muduo 两行 per-connection `LOG_INFO` 抵消了全部采样纪律** | `TcpServer.cc:80`（newConnection）+ `:109`（removeConnectionInLoop）**无条件**；`Logging.h:20-29` 里 `INFO==2`；`node.cpp:1092-1098` 把 `log_level` **直接 `static_cast`** 进 `muduo::Logger::LogLevel`；而 `bin/etc/base_deploy_config.yaml:25` 是 `LogLevel: 2`，注释却写「2=WARN」——**注释错了，实际是 INFO，这两行现在就在打**。更糟：proto3 缺键得 0 = **TRACE**。**（2026-11-10 状态：已修，见 P0-3。注释已按 muduo 枚举改正，键现位于 `bin/etc/base_deploy_config.yaml:31`，生产值定为 2 = INFO；缺键 / 越界拒启。两行 per-connection 日志两个平台都已是 `LOG_TRACE`：Windows 的 `muduo_windows` 与 `third_party/muduo` 自 `52ebf9e5d`（2026-04-13），Linux 的 `third_party/muduo-linux` 经 `tools/archived/muduo_linux_overlay/muduo/net/TcpServer.cc`（2026-11-10 落码，未编译）。上面「这两行现在就在打」是修复前的状态）** |
| G6 | **`sockets::accept` 对 `ENFILE`/`ENOBUFS`/`ENOMEM` 直接 `LOG_FATAL` → abort** | `SocketsOps.cc:125-156`。即便把连接上限调到 1，只要内核在 accept 时返回 `ENOBUFS`（连接洪水的典型产物）gate 照样崩。这条与 gate 自己的上限**完全正交**。**（2026-11-12 状态：已改，未编译，见 P0-4。）** |
| G7 | **`Acceptor` 的 EMFILE 分支自带日志洪水**：`LOG_SYSERR` 在 `errno==EMFILE` 判断**之外**，LT epoll + EMFILE = 忙循环，每转一圈一行同步日志 | `Acceptor.cc` handleRead 的 else 分支第一行。应用层采样在这一层完全帮不上忙。**（2026-11-12 状态：已改，未编译，见 P0-4。）** |
| G8 | **`idleFd_` 不是可靠兜底**：`close(idleFd_)` 与 `::accept` 之间被别的线程抢走名额时 `idleFd_` 会变成 -1 且**没有任何重新装填路径**（重开 `/dev/null` 的返回值根本不检查），对进程剩余生命周期彻底失效 | `Acceptor.cc` EMFILE 分支。gate 进程里 grpc/redis/kafka 客户端都在别的线程开 fd，窗口是存在的。**（2026-11-12 状态：已改，未编译，见 P0-4。）** |
| G9 | **零 per-source 限制**，且**做之前有前置条件未满足**：`peerAddress()` 全仓只出现在 5 行日志里；而 `gate-entry` Service 未设 `externalTrafficPolicy` → 默认 `Cluster` → kube-proxy SNAT → `peerAddress()` 拿到的是 **node IP**。**(2026-09-29 更正:前置条件在 external 形态下已由部署层满足,podip 形态仍不满足,见下方 §4.2.1;per-source 限制本身仍为零)** | `k8s_deploy.ps1:928-947`（Service spec 只有 type/selector/ports）——**行号已漂移**,2026-09-29 现为 `tools/scripts/k8s_deploy.ps1:2405-2424` `New-GateServiceYaml` |
| G10 | **pre-auth 路径的按包防护为零**：`DispatchClientRpcMessage` 在 `:736` 的 `verified` 判定**排在** `ValidateClientMessage`（`:707`）之前；`DispatchTokenVerify`（`:780`）从头到尾不调限流器、也不调 `CheckMessageSize` | 未认证连接可反复让 gate 缓冲 64KB（`codec.h:64`）+ adler32 + 反射建 message + parse。**（2026-11-26 状态：前半句「`verified` 判定排在 `ValidateClientMessage` 之后」核对时已不成立，现在先判 `verified`；后半句已改，未编译：codec 加了验签前的单帧上限 `setPreAuthMessageLimit`，未验签的连接声明超过 4KB 的帧当场断开，TCP 与 WebSocket 都收紧，gate 与 battle 直连都接上。`DispatchTokenVerify` 不需要 `CheckMessageSize`：验签前的帧已被这道上限挡住，验签失败当场断开。问题分析、取值与取舍见 P1-6。）** |
| G11 | **gate 容器 BestEffort**：无 `resources`、无探针、无 `securityContext`、无 PDB。`oom_score_adj=1000`，节点内存压力时最先被驱逐，且连接洪峰打的是整个 node。**(2026-11-26 现状)** 探针、宽限期与 PDB 已有；主容器的 `resources.requests` 已落码、未运行，见 P1-5 表 | `k8s_deploy.ps1:560-632`（`New-NodeDeploymentYaml` 全文）。对照 go-svc 的 login/gateway 都配了 limits |
| G12 | **131071 硬上限是借来的**：`network_utils.h:12` 借 `snow_flake.h:26` 的 `kNodeBits=17` 当 seq 位宽。编译期打开 `ENABLE_SNOWFLAKE_TESTING` 会让它**静默变成 511**，并让默认的 `GateMaxConnections: 20000` 在 `main.cpp:116` 直接 `LOG_FATAL` | 两个语义完全无关的常量共用一个名字。**（2026-11-26 状态：已改，未编译。`network_utils.h` 改用会话号自己的 `kSessionSequenceBits = 17`，`static_assert` 钉住 131071；值没变，跨服务按位拆会话号的地方不受影响。）** |
| G13 | **应用侧零 Prometheus 埋点** | `cpp/nodes/gate` 全仓 grep 不到 prometheus。现在只能靠内核计数器 + 采样日志间接推断。**（2026-11-12 状态：C++ 节点已有 Prometheus 出口，`MMORPG_METRICS_PORT`；fd 用量与 accept 降级的指标已加，见 P0-4。P1-4 列的连接类 SLI 同日另一批落码，未编译，见 P1-4。）** |

> **2026-10-18 G4 落码说明(未编译、未验证,待 Gemini 跑容器级对照与 kind 实测)**:进程启动时自抬软限并做门槛检查,
> 位置在引擎的 `Node::Initialize`(`LoadConfigs` / `InitLogSystem` 之后、`InitRpcServer` 连 Redis 之前),gate / scene / battle 都经过这里;
> 纯判定在 `cpp/libs/engine/core/node/system/node/open_file_limit.h`。软限抬到 min(硬限, 1048576),只抬不降、不动硬限;
> 需求 = 客户端面准入上限 + 4096(gate 取 `GateMaxConnections`,battle 取 `BattleMaxConnections`,scene 取 0);
> 抬完仍不够时缺省经 `FatalStartupConfig` 先写 stderr 再拒启,与运行模式无关;运维豁免只认 `NODE_OPEN_FILE_LIMIT_MODE=warn`。
> 镜像与 K8s 模板仍然不设 ulimit(这一点 G4 的描述照旧成立),硬限要在节点运行时层面保证,
> 上线前置与回退见 [gate-kernel-tuning-runbook.md](../ops/gate-kernel-tuning-runbook.md) §3.1。

#### 4.2.1 G9 前置条件现状(2026-09-29 更正,集群外入口 D76–D93;未上集群,待 kind 验证)

G9 的前置条件是"gate 的 `peerAddress()` 看到的是玩家真实源 IP"。集群外入口落码后,它按部署形态分成两种情况:

| 形态 | 客户端入口 | 源 IP 是否保留 | 证据 |
| --- | --- | --- | --- |
| `-ClientEntryMode external`(集群外玩家唯一可用形态) | 每序号 Service `gate-<i>`,`externalTrafficPolicy` 默认 **`Local`**(D89) | **NodePort + `Local`:保留**(不做 SNAT,流量只进本节点上的同序号 Pod)。**LoadBalancer:取决于云 LB 是否直通** —— 直通型 L4 LB 配 `Local` 保留;代理型 LB 会把源 IP 换成 LB 自己的地址,要靠 PROXY protocol 传真实 IP,而 gate **不解析** PROXY protocol(`cpp/` 下无相关实现),此时 G9 前置仍不满足 | 生成器 `tools/scripts/lib/k8s_client_entry.ps1:864-909`(`:897` 写 `externalTrafficPolicy`);参数 `tools/scripts/k8s_deploy.ps1:202-204` `-GateExternalTrafficPolicy Local\|Cluster`;选 `Cluster` 时 preflight 警告"G9 按源 IP 限流不可用"(`lib/k8s_client_entry.ps1:1438`) |
| `-ClientEntryMode podip`(默认,只给集群内 robot / 压测) | 单副本时的 `gate-entry`(D90),spec 仍不写 `externalTrafficPolicy` | **不保留**(默认 Cluster,SNAT);且 podip 下 login 下发 PodIP,集群外客户端本来就连不上 | `tools/scripts/k8s_deploy.ps1:2405-2424` `New-GateServiceYaml` |

- battle 直连(同样面向客户端)走 hostPort:Agones Fleet `portPolicy: Dynamic`(`lib/k8s_client_entry.ps1:1056`)或验证用 hostPort Deployment(`:1173`)。
  hostPort 是节点上的 DNAT,本身保源 IP(D89)。battle 目前没有按源限流,这里只记录前置条件已具备。
- `Local` 的代价与本文 P1-5 写的一致:没有对应 Pod 的节点不接这个 nodePort 的流量。gate 自报地址的主机优先级是「模板 > `-ClientPublicHost` > `HOST_IP`」
  (`tools/scripts/lib/k8s_client_entry.ps1:401`、`:434` `Resolve-GateClientEndpointPlan`,D88),所以:
  - 主机取 `HOST_IP`,或取按 `{ordinal}` 渲染、解析到 Pod 所在节点的 DNS 模板时,客户端才只连 Pod 所在节点,`Local` 不丢包。
  - 给了 `-ClientPublicHost`(单一主机)时,所有序号都自报**同一个主机**、只是端口不同。多节点 NodePort + `Local` 下,只有该主机所在节点上的 gate、
    或该主机背后按 nodePort 把每个序号正确转发到 Pod 所在节点的那些 gate 可达,其余序号的流量在到达节点上直接被丢弃,gate 不可达。
    preflight 对这种组合**没有任何警告**(`lib/k8s_client_entry.ps1:1356-1366` 只校验形状、`:1437-1439` 只对 `Cluster` 告警);
    `tools/scripts/k8s_zone_rollback.ps1:93` 的 `.EXAMPLE` 正是 NodePort + `-ClientPublicHost 203.0.113.10` + 默认 `Local`,单节点集群(如 kind)才安全。
  - 多节点下应改用按序号的 DNS 模板或 LoadBalancer + DNS 模板(D89,`docs/design/k8s-client-entry.md` D89;`k8s_gate_exposure_guidance.md` §2)。
  (2026-09-29 更正:本条原写"gate 自报的地址恰好是 Pod 所在节点的 `HOST_IP`(或按序号渲染的 DNS 模板),所以 NodePort 形态下客户端本来就只连 Pod 所在节点",漏了 `-ClientPublicHost`。)
- kind 验收项:gate 与 battle 日志里的 peer IP 应等于 `docker network inspect kind` 的 Gateway,而不是节点 IP。这只能证明"没被 SNAT 成节点 IP",证明不了真实公网 IP
  (Docker Desktop 限制)。前置条件满足**不等于** per-source 限制已实现:P2-2 仍是零,开启前仍按 §7 评估。
- §10 第 3 条("kube-proxy 在 `Cluster` 下 SNAT")仍是 model-knowledge 级论断;external 默认 `Local` 使 G9 不再依赖它,但 kind 验收时仍应顺带核对。

### 4.3 一条要专门澄清的：`sessions().size()` 是**会话配额**，不是连接配额、更不是 fd 配额

被拒连接在 `:486-487`/`:499`/`:528` 只是 `forceClose`（**异步**，`queueInLoop`），
关闭完成前仍占着 fd。任一时刻 `真实 fd 数 = sessions.size() + 在途被拒数`。
另外 **18000 端口同时是节点 RPC 口**（`node.cpp:807-832` 只 bind 一个端口，
`main.cpp:303/307` 整体替换了回调），任何拨到该端口的 TCP 对端——端口扫描、探活、拨错的节点——
都会占一个会话槽。

> **2026-11-12 更正（P1-1 落码之后）**：因满员、超速或关源被拒的连接现在在 `Acceptor` 里同步关闭，
> 不建 `TcpConnection`，也不再有「异步 forceClose、关闭完成前仍占 fd」这一段；`在途被拒数` 恒为 0。
> 「sessions 是会话配额」「18000 端口上任何 TCP 对端都占一个会话槽」两点不变。
>
> **2026-11-26 更正（P2-4 票据先行之后）**：`sessions()` 里只剩验签过的连接（dev 免验签在建连时建会话）。还没验签的连接在
> 未验签表（`SessionManager::preAuthConnections()`）里，总量上限按 `会话数 + 未验签连接数`（`ClientConnectionCount()`）判，
> 准入回调与连接回调的第二道都是这个口径，`gate_connections_current` 导出的也是这个和。18000 端口上拨进来的任意 TCP 对端
> 占的是一条未验签记录，10 秒内验不了签就被握手期限关掉，不再占会话槽。etcd 上报的 `player_count` 仍是 `sessions().size()`，
> 也就是只数验签过的连接：没有票据的洪水压不低 login 看到的余量（login 按它排队放人、挑 gate）。

---

## 5. 攻击者今天仍能做到的事（零凭证）

1. **占满全部槽位并永久持有**：建连后一个字节都不发。`SessionInfo` 在 `:568` 落地后
   **没有任何路径会回收它**。高峰期只需数千条空连接就能锁死所有新登录，
   而真玩家全部撞 `:468` 被静默 forceClose——**拒绝逻辑本身成了 DoS 的执行者**。
2. **connect/close 洪峰，永不触发上限**：总量闸对 churn 完全无效。每循环让 gate 付出
   1 个 fd、`TcpConnection` + 两个 Buffer、一次 `Generate()`、一次 map 插入/删除、
   `:325` 那次**无条件**的 `peerAddress().toIpPort()` 字符串构造，以及一个 60s TIME_WAIT。
3. **pre-auth 就能让 gate 缓冲并解析 64KB**（`codec.h:64`），1KB 的业务上限（`:202`）只对已验证生效。
4. **把 fd 推到 `RLIMIT_NOFILE`**，随后触发 G6/G7/G8 那一串。
5. **已验证会话可无限重发 `ClientTokenVerifyRequest`**（`:813` 直接 `sendReply(true,"")` 返回），
   每次都让 gate 序列化一条响应，既不过限流器也不计非法包。

> **2026-11-19 现状（握手死线、P1-1 ~ P1-4 与 P0-2 的未验签预算落码之后，都未编译；上面五条是 2026-09-03 的状态）**
>
> - 第 1 条：不再能「永久持有」，也不再能占满全部槽位。未验签连接最多活 10 秒（握手死线），新建速率闸把「不停补位」压到每秒上限的 1%，
>   未验签预算（P0-2）又把未验签连接封在上限的 10% 以内，突发也一样。池承压（过了上限的 5%）时，建连满 3 秒还没验签的连接
>   先让位给新连接；池里全是刚建的连接时，新连接按概率被拒、到预算全拒。持续超限期间合法新连接仍与攻击连接抢同一个速率桶；
>   gate 看得到真实源地址的部署形态里可以开按来源前缀限速（P2-2，缺省关闭），开了之后承压期间单个前缀最多拿到全局速率的一成。
> - 第 2 条：每条被拒连接的开销降到 3 次系统调用、零分配、无 TIME_WAIT；被接纳的速率有上界（桶深 + 速率 × 时间）。
>   建连又立刻关、但没超过速率的那部分仍然付全价，`:325` 那次 `toIpPort()` 也还在。
> - 第 3、5 条：没有变化，见 G10。**（2026-11-26 更正：两条都已改，未编译。第 3 条：未验签的连接声明超过 4KB 的帧当场断开，
>   最坏情况从「预算内每条未验签连接各占 64KB 输入缓冲」降到 4KB；第 5 条：已验签的连接再发验签请求不回包、计一次非法包，到阈值断开，
>   客户端每条连接只发一次验签，dev 免验签照旧每条都答。）**
> - 第 4 条：fd 耗尽不再崩溃（P0-4）；满员时被拒的连接不再占 fd 到下一轮。
> - **2026-11-26 P2-4 之后（未编译）**：第 1、2 条里被占住的、被周转的都不再是 `SessionInfo`。放行进来、还没验签的连接只有一条
>   未验签记录（weak 连接、建连时刻，键是代次），不发 session_id、不调 `Generate()`、不进会话表；验签前断开、被淘汰、握手超时
>   都只摘这条记录，不通知 login / scene。验签之前 gate 为一条连接付出的业务状态就是这一条记录，见 P2-4。

> **2026-11-26 补第 6 条（拿到一张合法票据之后，已落码，未编译）**
>
> 6. **一张票开出任意多条已验签连接，验签之后不登录、只靠心跳一直挂着。** 票据在有效期（10 分钟）里不是一次性的，验签之后也没有任何「必须登录」的期限：
>    未验签预算、握手死线都只管验签之前，验签过的连接只受空闲超时约束，发心跳就不会到。这些连接都算进 gate 人数（`player_count` 数的是全部会话），
>    排队按人数放人，一个账号领一张票就能挤掉别人的排队名额，直到 gate 满载。现在两道：
>    - **一张票同一时刻只开一条连接**：验签通过时按票据签名占位（`SessionManager::ClaimTicket`），这张票已有一条活着的连接就拒绝这一条（`token_in_use`），
>      会话删除时摘掉占位。合法客户端每次连接都现领新票，碰不到它。拒绝新的、不踢旧的：明文 TCP 上被人截到票也顶不掉本人的连接。
>    - **验签之后 60 秒内必须登录成功一次**：登录检查点与空闲检查点共用一个堆（[心跳设计](./gate-client-heartbeat.md) §4、§5.1；
>      握手期限 2026-11-26 起不在堆里，扫的是未验签表，见 P2-4），到点没登录成功就关，计 `login_timeouts`。按「距验签的时长」判，发心跳不续命。
>    两道合起来，一个账号占着的连接受 login 的设备数上限（`MaxDevicesPerAccount`）约束；领票本身受排队（一个账号一个在途名额）与网关冷却约束。
>    做法与取舍见[登录排队](./login-queue-2026-05.md) §5「一张票只开一条连接、验签后限时登录」。

---

## 6. 落地建议清单

> 排序原则：**先让闸门能生效，再加新闸门**。G4/G5 不修，后面所有工作都是死代码或被自己的日志抵消。

### P0-1 · 先量 fd 上限，并加启动断言（对应 G4）

- `main.cpp` 现有 `ValidateGateConnectionLimitOrDie()` 旁边加一条：`getrlimit(RLIMIT_NOFILE)`，
  若 `soft < GateMaxConnections + 余量`（节点间连接 + 日志 + gRPC）就 `LOG_FATAL` 拒绝启动。
- 顺手 `setrlimit` 把 soft 抬到 hard（通常 524288）——**这是进程自己就能做的，不需要动 k8s**。
  抬不上去时上一条的 FATAL 就是正确行为。参照 Redis 的做法（抬不上去就下调 `maxclients` 并打日志）。
- **不要**走 initContainer + privileged：那是为一个进程自己能改的值给节点提权。
  KEP-5758（per-container ulimits）至今只是提案。
- 验收：`cat /proc/1/limits`。**「我在 yaml 里设了 nofile」这句话通常是错的**。

> **2026-10-18 P0-1 落码说明(未编译、未验证)**:按本节落码,有三处与上文不同,理由记在这里(AGENTS §11 偏离须记录)。
> 1. **位置**:不在 gate `main.cpp` 的 `ValidateGateConnectionLimitOrDie()` 旁边,而在引擎 `Node::Initialize`(读完配置、开任何网络 fd 之前)。
>    gate 的门禁在 `configure` 里,那时 Redis / Kafka / etcd 都已初始化;放在引擎里 scene / battle 也一并覆盖。
>    代价:误配 `GateMaxConnections` > 131071 又碰上硬限不够时,先看到的是 fd 拒启而不是 gate 的上限报错(拒启文案里带配置键和取值,仍可诊断)。
> 2. **不学 Redis 下调 `maxclients`**,抬不够就拒启:下调会让准入上限悄悄失真(login 仍按配置上限往这台 gate 派人),scene 也没有上限可以下调。
>    余量取固定 4096(推算:gate 直连模式约 2Z 条到全服 scene_manager,scene 约 4Z 条到全服 SM / DS,Z ≈ 200~445),只是拒启门槛。
>    (2026-11-12 定案:维持 4096,不再等实测。scene_manager 11-05 起按 zone 收窄、gate 到路由服只连按 zone 取的 k 台,
>    上面随 Z 增长的那几项已经不存在;运行期够不够改由 `process_open_fds / process_max_fds` 超过 80% 的告警看。理由写在 `open_file_limit.h`。)
> 3. **加了运维豁免开关** `NODE_OPEN_FILE_LIMIT_MODE`(缺省 enforce,`warn` 时只打 WARN 继续启动;负责人 2026-10-17 拍板)。
>    理由:硬限在节点运行时层面,各集群尚未实测,工作区又会被整区快照带进镜像,scene 的门槛没有配置可调,不能只剩回滚镜像一种应急手段。
>    C++ 节点没有指标出口(G13),豁免只进 stdout 与日志。
>    (2026-11-12 更正:C++ 节点现在有指标出口,豁免是否生效以 `cpp_node_open_file_limit_exempted` 导出,
>    带豁免运行超过 1 小时由 `CppNodeOpenFileLimitExempted` 告警。)
> 验收订正见 §9.2 的 2026-10-18 注:gate / scene 的 PID 1 可能是 `sh`,不要读 `/proc/1/limits`。
>
> **2026-10-18 评审补充**:① warn 的代价比「超出的连接 EMFILE」大:本节准入闸门在 accept 拿到 fd 之后才判,上限没调时客户端连接先占满 fd 表,
> 之后节点间 / Redis / Kafka / etcd 重连与 muduo 日志滚动(`FileUtil::AppendFile` fopen 失败只有 assert)都会失败,gate 可能被 etcd 摘除或崩溃。
> gate / battle 的应急首选是把准入上限调到 ≤ 实际软限 − 4096(检查直接通过),warn 只作短时手段。② 拒启不等于「滚动停住」:C++ Deployment 没写
> strategy(缺省 25% / 25%),scene 缺省 4 副本滚动时先少一台,battle hostPort 形态(maxUnavailable 1)单副本会整体停服;
> 所以发布前先读各节点池硬限是硬前置。按形态的影响面与回退步骤见 `docs/ops/gate-kernel-tuning-runbook.md` §3.1 的 2026-10-18 更正。

### P0-2 · 未认证连接：独立预算 + 死线 + LRU 淘汰（对应 G1，堵 SECURITY.md 自认的洞）

分两半:死线已落码(2026-11-06,未编译,待 Gemini 验证);独立预算、LRU 淘汰、按概率早拒 2026-11-19 落码(未编译、未运行,待 Gemini 验证)。

**死线(已落码)。** 随客户端心跳一起做,设计见 [gate-client-heartbeat.md](gate-client-heartbeat.md) §5.1、§5.4:

- 建连时 `HandleConnectionEstablished` 只登记一条未验签记录(P2-4 票据先行),这条连接从此在未验签表里;
  存活扫描每秒从表头起关掉建连满 10s 还在表里的:先摘记录再 `forceClose`,之后照常走断开回调(找不到记录,什么都不做:
  没验签的连接没有会话、没有角色)。dev 免验签的连接建连即建会话,不在表里。
- 判据是「距建连的时长 + 尚未验签」,不是「距上次活动的时长」。按最后活动时间算,攻击者每隔几秒发一个字节
  就永久续命,这是这道防线被静默绕过的头号方式。
- 与原方案的两处不同,理由记在这里(AGENTS §11 偏离须记录):
  1. **不用每连接一个 `runAfter` 定时器。** 2026-11-06 的第一版是 gate 全局一个小根堆(`client_liveness.h` 的 `LivenessSweeper`)里
     每条连接一个握手检查点;2026-11-26 票据先行之后连这个检查点也不要了:未验签表的键是建连时单调分配的代次,建连时刻在同一个
     loop 线程上按同一顺序取,表按键有序就是按建连先后有序,到期的一定是表头那一段。1 秒一次的扫描从表头摘到第一条没到期的就停,
     每轮只碰到期的那几条,未验签连接在堆里不占任何条目(`client_heartbeat.cpp` 的 `CloseExpiredHandshakes`)。
     扫描回调不绑任何连接,也就不存在「强持有连接续命」「`forceCloseWithDelay` 取消不掉」这两个坑;验签成功、断开都只是摘记录,
     不用取消什么。验签之后的空闲超时、登录期限仍在那个堆里。
     本端 loop 卡过 2 秒以上时这一轮不关(验签请求可能还在接收缓冲里没读),下一轮再判。
  2. **期限取 10 秒,不是 1–3 秒。** 验签确实是同步的,但移动网络上首个数据段丢一两次(初始重传 1 秒、再 2 秒)
     就会超过 3 秒;10 秒与 battle 直连的握手期限(`battle_client_edge.h` `kHandshakeTimeoutSec`)同值。
     Java gate 现为 30 秒,已登记对齐到 10 秒。
- 计数与日志:`[ClientHeartbeat] summary` 的 `handshake_timeouts`;拒绝日志按 1024 采样。

**独立预算 + LRU 淘汰 + 按概率早拒(2026-11-19 落码,未编译、未运行;取值按下面的推导先定,没有等压测)。**

有了死线,占位的未验签连接每条最多活 10 秒;P1-3 的速率闸又把稳态压在上限的 10%(速率 × 10 秒)。剩下两个洞:
速率闸的突发额度(桶深 = 上限)花完之前,只建连不验签的流量能在 10 秒内占满全部槽位;它占着位置期间,
合法新连接即使抢到了速率名额也进不来。这一半给未验签连接单独一个池,把这两件事关上。

**判定**(`connection_admission.h` 的 `DecidePreAuth`,准入回调里的一道,排在总量之后、速率之前)。
池的大小 n 就是未验签表的大小(P2-4,`UnauthenticatedConnections()`),池上有早拒起点 S 与预算 B 两个点。新连接来时:

1. n < S:放行。
2. n ≥ S,而最老的一条未验签连接已建连满 3 秒(`kMinEvictableAge`):淘汰它,放行新连接。
   攻击者占着不验签的老连接先死,新玩家不再被挡在外面。
3. 没有够老的可以让位、n ≥ B:拒绝(`preauth_budget`)。
4. 没有够老的可以让位、S ≤ n < B:按概率拒绝(`preauth_early_drop`),概率 p = (n − S) / (B − S),S 处 0、B 处 100%。

先淘汰、后早拒:能腾出位置就不拒新连接。只有池里全是刚建的连接(一次只建连不验签的突发)时才拒,拒绝率随占用平滑上升,
不在 B 处从 0 跳到 100%。

**取值**(上限 20000 时 B = 2000、S = 1000、可淘汰年龄 3 秒;推导同样写在 `connection_admission.h`):

| 参数 | 取值 | 依据 |
| --- | --- | --- |
| 预算 B | 缺省持续速率 × 握手期限,即上限的 10%;上限不到 1 万时跟着速率下限,为 1000 | 本节原定区间是上限的 5% ~ 10%,取上沿。这是速率闸放得进来的稳态流量在一个握手期限里能攒下的最多未验签连接,所以稳态下池到不了 B,预算只在突发额度被花掉的那几秒里起作用。login 在会话数到 90% 时就不再往这台派人,B 正好是剩下的 10%,未验签连接再多也挤不掉已验签会话的那 90%。用缺省速率而不是覆盖后的速率:压测调高速率闸不会顺带放大预算 |
| 早拒起点 S | B 的一半,即上限的 5% | 合法洪峰的未验签池很小:客户端建连后立刻发验签,accept 时验签请求多半已在接收缓冲里。最坏的冷启动全量重连按 2 万条 5 秒内连进来、95% 的连接 50ms 验签、5% 首个数据段重传要 1.5 秒估,池约 490 条,是上限的 2.5%,起点留一倍余量。sshd 缺省 `MaxStartups 10:30:100` 的起点只有满点的 10%,那是给很少有人同时登录的 sshd 定的;gate 要扛重连风暴,起点必须高于合法洪峰 |
| 早拒曲线 | sshd 公式 `p = rate + (100 − rate) × (n − S) / (B − S)` 取 rate = 0 | 即 Envoy overload manager scaled trigger 的形状。不取 sshd 缺省的 30% 起跳:起点已高于合法洪峰的估计,一次刚越过起点的合法洪峰不该被拒掉三成 |
| 可淘汰年龄 | 3 秒 | 与 `GateHandshakeSlow`(握手 P99 > 3 秒)同值,建连 3 秒还没验签的落在最慢的 1% 里。三次握手已给出 RTT 样本,首个数据段连丢两次在 RTT ≤ 300ms 时仍落在 3 秒内。远小于 10 秒握手期限:承压时未验签连接活 3 秒左右就让位,对应 Envoy 的 `reduce_timeouts`(承压时把空闲超时缩到下限 `min_timeout`),只是按「谁最老」逐条执行。速率闸放进来的稳态流量下池停在 S,每条连接要活 S / 速率 = 5 秒才轮到它让位,比 3 秒长 |

上限调得很小(本机、§9.6 把上限调到 50)时 S = 500 高于上限,这一道不起作用,由总量闸管,与速率闸设下限同一个用意。

**淘汰**(`connection_admission.cpp` 的 `OldestEvictableUnauthenticated` 与 `EvictUnauthenticated`):

- 选谁:从未验签表的表头起第一条连接还连着的。表的键是代次(建连时 `gate_lane::NextIncarnation()` 单调分配),建连时刻也在同一个 loop 线程上
  按同一顺序取,所以 `begin()` 就是最老的一条,通常它就是答案;年龄是记录里的建连时刻到判定时刻。表里只有还没验签的连接:验签成功、断开、
  被淘汰、握手超时都当场摘记录,不用再核对「是否已验签」「session_id 是否被新连接复用」。
  (2026-11-26 P2-4 之前,未验签的连接也有会话,池是会话上的 RAII 占位,另有一个按 `(session_id, 会话代次)` 惰性丢弃的队列给淘汰找最老一条;
  票据先行之后这两样都删了。)
- 跳过已经在关的(2026-11-26 补,与 battle 直连同一口径):验签失败后回了失败包、等 100ms 延迟强关的,验签前发业务包 / 心跳被关的,
  高水位被关的,这一轮或 100ms 内自己就会离开池子。淘汰它们白用掉一次淘汰、不多腾出一个位置,还会把验签失败的应答截掉;跳过它们,
  淘汰真正占着位置不走的那条,这样一次淘汰加上它们自己的关闭,池子实打实少两条。
  卡住没关掉的还有 10 秒握手期限兜底(握手期限的扫描不跳过它们,到点照样摘记录,只是不算作握手超时)。连接对象已经不在的记录不跳过:
  摘掉就是清理(正常不会出现,断开回调同步摘记录)。
- 找到第一条建连不满可淘汰年龄的就停(2026-12-22 补,两个客户端面一样):表按建连先后有序,后面的更年轻,都不能让位,判定结果不变。
  - 原来写「被跳过的条数有界:只有本轮与最近 100ms 里决定关的连接」,这个界其实是整个池:一建连就发坏票据的洪水,在突发额度花完之前
    能让表头积起上千条正在关的记录(每条留 100ms),而找最老一条排在速率闸之前,随后被拒的连接也要把它们逐条走一遍。
    这正是下面 battle 一段里 2026-11-20 改掉的那种开销,11-26 加「跳过正在关的」时又带了回来。
  - 停下来之后,要逐条跳过的只剩「先占满 3 秒、又在最近 100ms 里决定关」的。想凑出一长串,得先占满 3 秒再同时发坏票据,
    每 3 秒只换来 100ms;一建连就发坏票据的,第一条就停。
  - battle 多一条「半关闭满 200ms 算逾期、可以让位」的规则,更年轻的里面也可能有逾期的。不为它们往后走:逾期说明 100ms 的延迟强关
    已经到期,这一轮 loop 它自己就离池。
  - 没采用的两种做法:① 决定关的那一刻就把记录摘掉——这条连接还占着 fd 与连接对象,预算会少算(同「已知局限」里正在关的仍占名额);
    ② 正在关的另放一个容器——多一份状态要和表同步,换来的只是省掉一个判断。
- 执行:先摘记录(这一刻起它不再算在池里),再经记录里的 weak 连接 `forceClose`。forceClose 只把连接置成 kDisconnecting,
  真正的关闭排到之后的 loop 轮次,随后的断开回调找不到记录,什么都不做。准入回调(muduo 的回调栈)上只摘这一条记录,不动别的状态。
  连接一进 kDisconnecting,`ProtobufCodec::onMessage` 就不再分发它的帧,所以被选中之后它不会再验签成功,不会「刚验签就被关」。
- 只在放行时执行:判定排在速率闸之前,淘汰要等速率闸也放行之后才做,速率闸拒了就不淘汰。
  被预算或早拒拒掉的连接不消耗速率名额,与「总量排在速率前面」同一个理由。
- 早拒的随机数是注入的:`UniformBelow` 函数指针,生产用线程局部的 `std::minstd_rand`,单测经 `SetEarlyDropRandomForTesting` 注入定值。
  只在早拒带里越过起点时取一次。
- 本端 loop 刚卡过时不淘汰(2026-11-19 补):`client_liveness.h` 的 `LoopStallWatch` 记 1 秒节拍。gate 的节拍就是握手死线那台
  存活扫描(`gate_client_heartbeat::LoopRecentlyStalled`)。以下三种情况都算刚卡过,这时不给最老一条的年龄,判定落到早拒 / 预算:
  还没打过拍;上一拍本身迟到;距上一拍已超过两个节拍。
  理由与握手死线「迟到只推迟」相同:loop 卡过之后,验签请求可能还在接收缓冲里没读,「建连 3 秒还没验签」不可信。
- ⚠️ 池的大小不靠手写 `++` / `--`,就是未验签表的 `size()`(Go `netutil.LimitListener` 漏减一次就永久泄漏一个名额的经典坑)。
  记录只在一处插入(连接回调的 capacity 拒、`node_id=0` 拒、prod 空密钥拒几条早退分支都在插入之前),在验签成功、断开、被淘汰、
  握手超时四处摘,都在 loop 线程上同步完成;断开回调的第一步就是摘记录(`ForgetPreAuthConnection`),哪条路径关的连接都漏不掉。

**覆盖变量**(2026-11-19 补):`GATE_PREAUTH_BUDGET`、`GATE_PREAUTH_EARLY_DROP_START`、`GATE_PREAUTH_EVICTABLE_AGE_MS`,
规范十进制,写错拒启,没有「0 = 关闭」:
- 只设预算时,起点按新预算取一半;
- 起点不能大于预算;
- 年龄 1 ~ 9999 毫秒,必须短于握手期限。
解析在 core `accept_admission.h` 的 `ResolvePreAuthBudget`,gate 与 battle 各带自己的变量名。
正常洪峰碰到早拒时(`GatePreauthBudgetRejecting` 响、握手 P99 也在变慢),先用 `kubectl set env` 调大前两个,不用改代码发版。

**battle 直连同一套**(2026-11-19 补):规则、缺省推导、判定函数都在 core 的 `accept_admission.h`。
- 池:battle 的池是「没完成票据握手、也没出示探测授权」的直连,存成按 connId 有序的记录表 `BattleClientEdge::unauthenticated`
  (connId 单调递增、从不复用,有序即建连先后,`begin()` 就是最老的)。2026-11-26 起这张表就是这些直连的全部状态(票据先行,P2-4):
  记录只有 weak 连接、建连时刻与半关闭时刻,没有 `DirectSession`。
  - 进池只在建连那一刻;出池在握手成功、探测授权验过(这两处随即建 `DirectSession`)、淘汰、握手超时与断开五处,`erase` 幂等,计数不会漂。
  - 每次 accept 的代价不随直连数增长:池大小取 `size()`;最老一条只在池承压时才找(`OldestConnectedUnauthenticated`),从 `begin()` 起找第一条可淘汰的,
    碰到一条宽限期内、建连又不满可淘汰年龄的就停(理由见上面 gate 一段,2026-12-22 补)。
    `battle_unauthenticated_connections` 读的是同一张表。
  - **半关闭的连接怎么算**:握手被拒、发来不认识的消息时,battle 先回应答再 `shutdown`,100ms 后延迟强关,这期间它仍在池里。
    - 宽限期内(半关闭不到 200ms,`kHalfCloseEvictGrace`)的跳过,找下一条:它马上会被延迟强关收走,不该让它挡住真正最老的那条。
    - 超过 200ms 还没关掉的算逾期,可以直接淘汰。它的年龄按「不小于可淘汰年龄」算(`EffectivePreAuthEvictAge`),不用等满 3 秒:
      这条连接本端已经决定关,多留只是占名额。没有记下半关闭时刻的(对端触发的半关闭),按 max(可淘汰年龄, 200ms) 判逾期。
    - 「找最老一条」与随后「算它的年龄」用同一个时刻(准入回调传进来的 `now`),函数里不另取时钟。2026-11-26 复核前这里各取一次,
      临界点上会出现一处判逾期、另一处算出的年龄不够,新连接被误判成到预算而拒掉。
  - 2026-11-20 前的第一版是每次 accept 扫一遍会话表,已改掉。准入回调排在速率闸前面,被拒的洪水连接也要走它:按每秒几千次 accept、
    每次扫 4096 条算,单 loop 的 battle 会被它拖住,攻击者用很便宜的建连换走 battle 大量 CPU。
- 淘汰:先摘记录(这一刻起它不再算在池里,与 gate 同一做法),再经记录里的 weak 连接 `forceClose`;随后的 `HandleClosed` 找不到记录,什么都不做。
- loop 卡顿:节拍由 `Install` 起的 1 秒定时器打(只绑 weak 自己,挂主 EventLoop,不起线程)。同一拍扫握手期限(`CloseExpiredHandshakes`,
  从池头摘掉建连满 10 秒的再关;这一拍迟到就不关),2026-11-26 前是每条直连一个 `runAfter` 定时器。
- 缺省:上限 4096 时跟着速率下限,起点 500、预算 1000。覆盖变量 `BATTLE_PREAUTH_*`。
- 指标与告警:`battle_preauth_*`,告警 `BattlePreauthBudgetRejecting`;`BattleUnauthenticatedConnectionsHigh` 改按早拒起点算占比。
  处置见运维手册 §3.3。

**与原方案的不同**(AGENTS §11 偏离须记录):

1. **不在 `HandleConnectionEstablished` 里判,在准入回调里判。** P1-1 已把闸门前移到 Acceptor,被拒的连接不建任何对象。
   连接回调里留的第二道只有总量:预算这一道要淘汰别的连接,只做一处。
2. **淘汰从起点 S 开始,不只在满池时做。** 原方案「满池按概率拒,再叠一层 LRU」两样都放在满池处;早拒爬到 100% 时池到不了满点,
   淘汰就永远轮不到。改成先淘汰、后早拒,两样才都生效。代价:池承压时,建连 3 秒还没验签的合法慢客户端会让位,客户端按断线退避重连。
3. **没有等重连风暴实测再定预算**(原方案的「新增前置」)。负责人 2026-11-11 的口径是等压测的先按标准做法定。
   原方案担心的「预算定小了会淘汰正在握手的合法客户端」由两处兜住:起点高于合法洪峰估计的两倍;只淘汰建连满 3 秒的连接,
   毫秒级握手的合法客户端不会被选中。断线保留(`player-connection-lost-hold.md`)依赖的「客户端能马上重连回来」因此不受影响。
4. **加了覆盖变量**(见上)。11-19 第一版没有加,理由是登录压测的连接毫秒级验签、池到不了起点;
   当天负责人要求补上:正常洪峰碰到早拒时,运维要能不发版就调。

**复核方法**(压测或上线之后):正常洪峰(冷启动重连、维护后重登)里 `gate_unauthenticated_connections` 的峰值离
`gate_preauth_early_drop_start` 多远,`gate_preauth_evicted_total` 与 `gate_rejected_total{reason=~"preauth_.*"}` 是否为 0;
`gate_handshake_duration_ms` 的 P99.9 是否远低于 3 秒。

**已知局限**:

- 会话总数满员时,不淘汰未验签连接给新连接让位:未验签最多占预算(上限的 10%),login 在 90% 时就不再往这台派人。
- 预算本身是全局的:CGNAT 后面的合法玩家与同出口的攻击者同池。按来源前缀限速见 P2-2(缺省关闭)。
- 反复的短突发能反复制造「池里全是刚建的连接」的几秒(§8.1 第 3 阶段):每次至多 3 秒,两次之间要等速率桶攒回一两千个名额。
  赶上的新玩家被 RST,退避后重连进得来;要压住它靠按来源限速或上游处置,预算这一道做不到。
- 因别的原因正在关(验签失败的延迟强关、验签前发业务包、高水位)、断开回调还没跑的连接,在关完之前(至多 100ms)仍占着一个未验签名额;
  承压淘汰跳过它们(见上),握手期限扫到它们只摘记录、不计握手超时。握手超时与淘汰本身在关连接之前就当场摘记录,同一条连接只会被计一次
  (gate 与 battle 一样)。2026-11-26 P2-4 之前,握手期限关掉的连接要等断开回调才删会话、交回占位,同一轮里可能再被淘汰一次,
  `*_preauth_reaped_total` 与 `*_preauth_evicted_total` 各计一次;票据先行之后这一条没有了。
- battle 出示过探测授权的直连不在池里(否则探测量会让每台的未认证数一直偏高),它最多活到 10 秒握手期限。同一份有效授权反复建连
  不受预算约束,只受全局速率闸约束(缺省 100 条/秒,即最多约 1000 条同时在);授权带玩家号,滥用可以追到账号。

**测试**:
- gate 的 `connection_admission_test.cpp`:
  - `ConnectionAdmissionPolicy.*`:预算推导、承压先淘汰后早拒、早拒概率恰好线性、退化配置、判定顺序、只在放行时淘汰、覆盖变量;
  - `ConnectionAdmission.*`:总量按 会话 + 未验签 判、淘汰未验签表的表头(验签过的已离开这张表)、满池全是刚建的连接时不消耗速率名额、
    注入的随机源、loop 刚卡过时不淘汰;
  - `PreAuthConnectionLifecycle.*`(2026-11-26,P2-4):真实回环连接上的建连 / 验签 / 断开三步,被淘汰的那条关掉、晚建连的不受影响,
    指标页的样本行;见 P2-4 的测试一段。
- `client_liveness_test.cpp` 的 `ClientLivenessLoopStall.*` 与 `ClientLivenessSweeper.ReportsALoopStallFromItsOwnSweepCadence`;
  握手期限扫未验签表的用例在 `client_heartbeat_test.cpp`(`GateClientHeartbeat.*Handshake*`)。
- battle 的 `battle_connection_admission_test.cpp`(判定顺序、按原因计数、BATTLE_* 变量;未认证池是 `BattleClientEdge` 按 connId 有序的集合,
  2026-11-20 起不再扫会话表,池的进出与找最老一条由 `battle_connection_alerts_contract.tests.ps1` 核对)。
- `accept_admission_test.cpp` 的 `AcceptAdmissionPolicy.PreAuthBudgetResolvesFromTheCallersEnvNames`。

### P0-3 · 修 LogLevel（对应 G5）

**状态（2026-11-10）**：下面第 1、2 条已落码。2026-11-04 Gemini 在 Windows Debug 上验证通过：五个工程串行编译退出 0，`client_endpoint_test` 70/70，K8s 契约 283/283，14 种非法值都按预期拒启并以 1 退出。第 3 条 2026-11-10 落码，未编译，待 Gemini 在 Linux 上验证。

**定案：生产保持 2（INFO），不改 3（WARN）；G5 靠去掉那两行连接日志解决。** 原计划把生产值定到 3（WARN）来压住 G5，没有采用，原因有两点：
- INFO 是业界和本仓其余服务（go-zero、Spring Boot）的默认生产级别。运维手册与演练取证大量依赖 INFO 行，如 `Player marked for unregistration`、`[DirtySave]`、启动横幅。改 WARN 要先逐条换掉这些判据，代价大于收益。
- G5 的根因只是 muduo 的两行连接生命周期日志。Windows 的两份副本在 `52ebf9e5d`（2026-04-13）已降为 `LOG_TRACE`，只有 Linux 子模块漏了。把它补上，INFO 与 G5 就不冲突。

1. **数值口径**：`bin/etc/base_deploy_config.yaml` 的 `LogLevel` 直接按 muduo 枚举解释（`0=TRACE 1=DEBUG 2=INFO 3=WARN 4=ERROR 5=FATAL`），没有映射表。原注释写成「0=DEBUG…2=WARN」，已改正。
   - K8s 的 `node-config` / `battle-node-config` 由 `k8s_deploy.ps1` 从这里镜像，生成期由 `ConvertTo-CppNodeLogLevel` 校验是 0..5 的整数。2026-10-22 前这里写死 1，K8s 上实际一直是 DEBUG。
   - `release_preflight.ps1` 的 `debug.cpp.loglevel` 下界为 2，所有档位都判 FAIL。原来按「0=DEBUG」写成 1，恰好放过 DEBUG。
2. **缺键 / 越界拒启（fail-closed，不回落 INFO）**：
   - 一律拒启的情形：缺键、YAML 空值（`LogLevel:` / `~`）、序列或映射、非十进制整数（`INFO`、`-1`、`+2`、`2.5`、`0x2`、带空白）、越界（> 5）。
   - 拒启方式：先同步写入并刷新一行 stderr `FATAL LogLevel config: ...`（`kubectl logs --previous` 可见，文本带枚举对照），再直接以 `EXIT_FAILURE` 退出。这是网络和外部服务初始化前的配置拒绝，2026-11-04 起不经过 `LOG_FATAL` / `abort()`，避免 Windows Debug 的运行库弹窗阻塞无人值守启动。
   - 为什么拒启而不回落 INFO：
     1. 项目未上线，没有缺这一键的存量部署。仓库里实际的配置来源都写了这一键：`bin/etc`、`k8s_deploy.ps1` 生成的两份 node ConfigMap、`prepare_docker_debug.py` 从 `bin/etc` 复制的 debug 配置；`tools/archived/debug_gate.sh` 写的是 1，也合法。
     2. 落 INFO 再打 ERROR，会把「配置生成器漏键」这类错误再藏一次。K8s 写死 `LogLevel: 1` 跑了很久没人发现，就是同一类静默。
     3. 与同一启动段的 fd 上限门槛一样，配置不满足就拒启；LogLevel 的直接退出不改变其他启动门槛的诊断行为。
   - 代价：手写的本机 yaml 漏了这一键会起不来，按报错补一行即可。滚动发布时配置错的新 Pod 起不来，旧 Pod 不受影响；K8s 生成期已先拦下非法值。
   - C++ 侧只核结构（0..5 的整数），不核下界。0 / 1（TRACE / DEBUG）仍合法，本机临时调级是正常用法；生产下界 2 是发布策略，由预检判。
   - 位置：
     - 纯判定：`cpp/libs/engine/config/node_log_level.h` 的 `Parse` / `IsValidValue`，不依赖 muduo，单测在 `cpp/tests/client_endpoint_test/node_log_level_test.cpp`。
     - 拒启：`config.cpp::readBaseDeployConfig`，经 `node_log_level::RejectStartup`。只有那里分得清「缺键」与「写了 0」，因为 proto3 的 uint32 没有 presence。测试工程经 `test_config_helper.h` 读同一份 `bin/etc`，同样受这条约束。
     - `Node::InitLogSystem`：`static_cast` 前再核一次数值（越界值转枚举是未定义行为），并用 `static_assert` 把上界钉在 `muduo::Logger::FATAL` 上。
3. **两行连接日志降为 TRACE（G5）**：
   - Linux 构建经 `tools/archived/muduo_linux_overlay/muduo/net/TcpServer.cc` 覆盖上游，把 `newConnection` / `removeConnectionInLoop` 两行 `LOG_INFO` 改为 `LOG_TRACE`，与 Windows 的 `52ebf9e5d` 一致。之后在 INFO 级别下，客户端连接的建立与断开不再逐条打日志；gate 处理函数里每 1024 次一条的采样 WARN 不受影响。
   - 覆盖层是整文件替换，而 gitlink 在 `b55b0ac`（v2.0.2）与 `f1fc77e`（v2.0.3-1）之间翻转过。两版 `TcpServer.cc` 只差 `start()` 里 `assert(!acceptor_->listenning())` / `listening()` 的拼写，所以覆盖版去掉了这条 assert，两版都能编。去掉它不损失保护：`started_.getAndSet(1)` 已保证 `listen` 只排一次，`acceptor_` 是私有成员。
   - 没有脚本、告警或运维手册依赖这两行（2026-11-10 全仓检索）。

### P0-4 · 降级 muduo 的三条必崩路径（对应 G6，3 行改动）

`SocketsOps.cc` 的 errno switch 里，把 `ENFILE`/`ENOBUFS`/`ENOMEM` 从 `LOG_FATAL`
降级成 `LOG_ERROR` + 返回 -1（和 `EMFILE` 同路）。风险极低，收益是把一类**必崩**变成可观测的降级。

> **关于「不改 third_party」**：这在本仓不是真约束——`cpp/libs/engine/muduo_windows/`
> 已经是一份被本地魔改过的 muduo（整套 WIN32 分支）。但注意 `third_party/muduo`（Windows）
> 与 `third_party/muduo-linux` 是**两份独立副本，必须同改**，否则 Windows 编过、Linux 的 clang `-Werror` 红。

> **2026-11-12 落码说明（未编译、未运行，待 Gemini 验证；G7、G8 一并处理）**
>
> 只把三个 errno 挪进「预期错误」不够：`Acceptor` 只对 `EMFILE` 让位，`ENFILE` / `ENOBUFS` / `ENOMEM` 不 abort 之后，监听 fd 一直可读，循环会原地空转，每圈还打两行 ERROR。所以改成下面这样：
>
> - **分类**：`Acceptor::classifyAcceptFailure(errno)` 是纯函数，把 accept 失败分成四类：
>   - 等下一次：`EAGAIN`、`EINTR`；
>   - 这一条连接没了，接着接下一条：`ECONNABORTED`、`EPROTO`、`EPERM`，以及 accept(2) 列出的已排队连接上的网络错误（`ENETDOWN`、`EHOSTUNREACH` 等。上游把其中的 `EOPNOTSUPP` 也当致命错误）；
>   - fd 用尽：`EMFILE`、`ENFILE`；
>   - 内核缓冲或内存不足：`ENOBUFS`、`ENOMEM`。
> - **fd 用尽**：用空闲 fd 让位，接进排在最前的连接再立刻关掉，对端马上看到断开、可以换一台重试。空闲 fd 重新占位失败时记成 -1，下次进来先补占（G8）。让位做不成就暂停监听。
> - **内存不足，或让位做不成**：暂停监听 100ms 再恢复。期间新连接留在内核的全连接队列里，循环不空转。恢复用的定时器只持存活令牌的 weak（AGENTS §11.7）。
> - **日志**：失败日志最多每秒一行，带这一秒里攒下的次数（G7）。连接自己没了打 WARN，资源耗尽打 ERROR。
> - **仍然 `LOG_FATAL` 的**：编程错误（`EBADF`、`EFAULT`、`EINVAL`、`ENOTSOCK`）与不认识的 errno。
> - **指标**：`cpp_node_accept_exhausted_total{reason}`、`cpp_node_accept_paused_total`，以及进程 fd 用量 `process_open_fds` / `process_max_fds`、启动门槛 `cpp_node_open_file_limit_required` / `_exempted`（`process_fd_metrics.h`）。告警在 `deploy/k8s/cpp-node-resource-alerts.yaml`。
> - **改了哪几份**：muduo 现在是三份副本，都要改，由 `tools/scripts/tests/muduo_acceptor_copies_contract.tests.ps1` 守住。
>   - `tools/archived/muduo_linux_overlay/muduo/net/{Acceptor.h,Acceptor.cc,SocketsOps.cc}`：Linux 构建时覆盖进 muduo-linux，生产用的是这份；
>   - `cpp/libs/engine/muduo_windows/src/muduo/net/` 下同名三个文件：Windows 编进 muduo.lib；
>   - `third_party/muduo/muduo/net/` 下同名三个文件：业务代码 include 实际命中的头文件镜像。`Acceptor` 加了成员，镜像不同步会导致类布局对不上。
> - **顺带**：任何一处 `LOG_FATAL` 在 abort 之前都会把最后一行同步写进 stderr（`node.cpp` 的 `EchoFatalLineToStderr`，经 `muduo::Logger::setFlush` 挂上）。gate / battle 的启动门禁原来直接 `LOG_FATAL`，Linux 上日志只进异步文件，`kubectl logs --previous` 里看不到原因；现在不用逐个调用点改。
> - **这次没有碰**：把容量闸前移到 `Acceptor`（P1-1）、拒绝时发 RST（P1-2）、新建连接速率闸（P1-3）、连接类 SLI（P1-4），现状以各节为准。
>   （同日另一批已把这四项落码，在本批的 `Acceptor` 改动之上；fd 用尽时让位排掉的那一条连接也随 P1-2 改成以 RST 关闭。）
> - **设计取舍**：fd 耗尽这条链（启动门槛、用量告警、accept 降级、崩溃原因可见）为什么这样做、没选哪些做法、还剩什么风险，收拢在 [cpp-node-fd-exhaustion-handling.md](cpp-node-fd-exhaustion-handling.md)。

### P1-1 · 把容量闸前移到 `Acceptor`（对应 G2）

**状态（2026-11-12）：已落码，未编译、未运行，待 Gemini 验证。**

**落码前的核对结论**：G2 原样成立。`Acceptor` 没有任何准入口子；`TcpServer::newConnection` 对每条 accept 成功的连接无条件建
`TcpConnection`；容量判定在 `GateClientSessionHandler::HandleConnectionEstablished`（`client_session_handler.cpp`），拒绝靠 `forceClose`。

`TcpServer` 把 `acceptor_` 放在 private 且注释写着 "avoid revealing Acceptor"，`newConnection` 是 private 且非 virtual——
**继承路线不通**。落下来的是两层各加一个口子：

- **muduo（三份副本同改）**
  - `Acceptor::setAdmissionCallback(std::function<bool (const InetAddress& peerAddr)>)`：`handleRead` 在 accept 成功之后、
    交给 `newConnectionCallback_` 之前问它一次；返回 false 就当场关掉这条连接（方式见 P1-2）并返回，不建 `TcpConnection`。
    没设回调时全部放行，与上游行为一致（metrics 出口、节点间 RPC、测试里的 `TcpServer` 都不受影响）。
  - `TcpServer::setAdmissionCallback`：只做转发（`loop_->assertInLoopThread()` 后调 `acceptor_->setAdmissionCallback`）。
    只多一个成员函数，`TcpServer` 的数据成员不变；`Acceptor` 多了一个 `std::function` 成员，所以头文件镜像必须同步。
  - 三份：`cpp/libs/engine/muduo_windows/src/muduo/net/`（Windows 编译件）、`third_party/muduo/muduo/net/`（头文件镜像，逐字节相同）、
    `tools/archived/muduo_linux_overlay/muduo/net/`（Linux 覆盖件；`TcpServer.h` 是新增的覆盖文件，上游两个 gitlink 版本的这个文件只差一处注释拼写）。
    `tools/scripts/tests/muduo_acceptor_copies_contract.tests.ps1` 的 A1、A6、A7 守住三份一致与调用顺序。
- **gate**
  - 判定在 `cpp/nodes/gate/handler/rpc/connection_admission.{h,cpp}`，顺序是「关源 → 总量 → 新建速率」（速率见 P1-3）。
    总量排在速率前面：满员时被拒的连接不消耗速率名额。2026-11-19 起总量与速率之间多了 P0-2 的未验签预算，理由相同。
  - `main.cpp` 在 `SetAfterStart` 里、种好 session_id 的 node 段之后、装连接回调之前调 `n.GetTcpServer().setAdmissionCallback(...)`。
    回调不捕获任何对象，状态在该模块的线程局部变量里（AGENTS §11.7）；关源时 `disconnectAllClients` 同步调 `CloseSource()`。
  - 启动时 `ConfigureConnectionAdmissionOrDie()` 定下上限与速率闸参数，并打一行
    `Client connection admission ENFORCED at accept, max_connections=... accept_rate_per_second=... accept_burst=...`。

**与原方案的三处不同（AGENTS §11 偏离须记录）**

1. **回调签名不带 fd。** 原稿是 `bool(int, const InetAddress&)`。现有判据都不需要 fd；把裸 fd 交给回调只多出一种用法——
   回调自己把它关了，随后 `Acceptor` 再关一次。以后真有判据要读 socket 选项时再加。
2. **`HandleConnectionEstablished` 里原来那道总量判定没有删，留作第二道。** 第一道装上之后它走不到（accept、准入、建连、
   登记在同一个 loop 回调里同步完成，两处读到的连接数相同）。留着是为了准入回调没装上时（有人改了装配顺序，
   或单测直接调连接回调）上限仍然成立。两处用同一个 `EffectiveMaxConnections()`，2026-11-26 起两处都按
   `会话数 + 未验签连接数`（`SessionManager::ClientConnectionCount()`）判（P2-4：验签之前的连接不在会话表里）。
3. **三条 fail-closed 拒绝里只前移了总量。** 「session_id 的 node 段还没种好」「prod 下令牌密钥为空」两条留在连接回调里：
   它们是启动配置错误的兜底，正常运行走不到；为它们让准入层去读发号器与密钥配置不值得。两条都计进
   `gate_rejected_total{reason}`（`not_ready` / `no_token_secret`）。

**效果**：被拒连接省掉 `TcpConnection` 构造、两个 1KB 缓冲、连接表 insert / erase、3 次 `epoll_ctl` 与两次连接回调；
剩下 accept、setsockopt、close 三次系统调用，零分配。被拒连接在 `handleRead` 返回前已经关闭，不再占 fd 到下一轮（§4.3）。

- ⚠️ **不要顺手改掉 `Acceptor.cc` 里那句 `//FIXME loop until no more`**。
  每次可读事件只 accept 一条，在这个场景下等价于 Envoy 的
  `max_connections_to_accept_per_socket_event=1`，是**免费的保护**：
  accept 风暴不会在单次事件里饿死同一 event loop 上已有连接的读写。改成 while 循环会直接放大伤害。
  （三份 `Acceptor.cc` 里这句 FIXME 下面都加了说明，契约测试 A7 断言 `handleRead` 里只有一次 accept、没有循环。）

**测试**

- `cpp/tests/rpc_controller_test/acceptor_admission_test.cpp`：真实回环连接。被拒的连接连接回调一次都不来、对端读到 RST；
  放行的连接先问准入后到连接回调；没设回调全部放行；同一监听上先拒后放互不影响。
- `cpp/nodes/gate/tests/connection_admission_test.cpp`（`routing_identity_test` 工程）：判定顺序、按原因计数、
  满员拒绝不消耗速率名额、关源之后一律拒绝。
- 把回调装到 `TcpServer` 上的那几行在 `main.cpp`，靠 `tools/scripts/tests/gate_connection_alerts_contract.tests.ps1` 静态核对与冒烟。

### P1-2 · 拒绝时发 RST 而不是 FIN（消掉 60s TIME_WAIT）

**状态（2026-11-12）：已落码，未编译、未运行，待 Gemini 验证。**

**落码前的核对结论**：muduo 三份副本与 `cpp/` 下 `SO_LINGER` 零命中，所有关闭都走 FIN。

**落码**：`Acceptor.cc` 里的文件内函数 `abortiveClose(connfd)`：先 `setsockopt(SO_LINGER, {l_onoff = 1, l_linger = 0})` 再 `sockets::close`。
内核直接发 RST 并立刻释放这个 socket，不进 TIME_WAIT。用在两处：

1. 准入回调说不要的连接（P1-1）；
2. fd 用尽时让位排掉的那一条（P0-4 的 `makeRoomForAccept`，原来是 `::close`）——同样是拒绝，同样不该留 TIME_WAIT。

`SO_LINGER` 设不上时照样关，退回 FIN。契约测试 A8 钉住「先设后关、逗留时间为 0、让位路径也走它」。

**没有做原稿里的另一条路**（`Socket::setLinger` + `TcpConnection::setLingerAbort`）：走了 P1-1 之后被拒的连接根本没有
`TcpConnection`。已经建出来的连接——第二道总量闸、握手超时、非法包、高水位、关机——关闭时仍然走 FIN，这是有意的：
**只在准入拒绝路径用 RST，正常关闭走 FIN。**

- 参照 nginx 的 `reset_timedout_connection`——**这就是它存在的理由**。
- ⚠️ 副作用：客户端拿到「连接被重置」而不是干净的 EOF。**2026-11-12 已核对客户端**（`mmorpg-client` `8f317d4d`，只读）：
  - `Assets/Scripts/Net/GateTcpClient.cs` 的读循环对「读到 0 字节」与「读抛异常」走同一条关闭路径，不区分 FIN 与 RST；
  - `Assets/Scripts/Game/GameClient.Reconnect.cs` 的重连是指数退避（0.5 秒起、4 秒封顶、±20% 抖动）加总时间预算，
    而且每次重试都重新走 AssignGate 领新票据，不会盯着同一台 gate 连。
  - 所以 RST 不会引出更激进的立即重连，客户端不用改。`robot/` 同理（Go 的读错误与 EOF 都按断线处理）。
- ⚠️ RST 会丢弃未读数据，与任何「服务器已满」提示互斥（本来就不回提示，见 §7）；中间设备也可能过滤 RST，
  那时客户端要等到自己的读超时才发现，与被吊住的效果相同，这一点没有变得更差。
- 「服务端主动 FIN 关闭留 60 秒 TIME_WAIT」仍是 §10 标注的未联网核实论断；验收时用 `ss -s` 的 TIME_WAIT 计数直接看（§9.6）。

### P1-3 · 全局新建连接速率闸（对应 G3）

**状态（2026-11-12）：已落码，未编译、未运行，待 Gemini 验证。阈值按下面的推导先定，没有等压测。**

**落码前的核对结论**：G3 原样成立，唯一的判据是会话总数。

**落码**：`AcceptRateGate`，全局一个，不按 IP（per-IP 的前置条件见 §7）。
（2026-11-19 起它与缺省速率推导、环境变量解析、握手耗时直方图一起挪到 core 的 `cpp/libs/engine/core/network/accept_admission.h`，
gate 与 battle 直连共用一份，gate 的 `connection_admission.h` 用 using 引回，行为不变，见本节末「battle 直连面」。）
算法是 GCRA（与令牌桶等价，和 `world_chat_push_budget.h` 同一算法）：只记一个「理论到达时刻」，全用整数时长，
拒绝不改状态。位置是准入回调的第三道，排在关源与总量之后。单 IO 线程，不加锁。

**超限时拒绝（RST），不是暂停 accept。** 原稿写的是「参照 HAProxy `maxconnrate`」，而 HAProxy 的实现是到速率就暂停 accept、
让连接在内核队列里排队。这里没有照搬，理由：

1. §2.3 给这台 gate 定的主路线是快速失败。暂停 accept 时客户端的 `connect()` 已经成功，却收不到任何响应，
   就是 §7 明确不推荐的「吊住」；持续超限时内核队列满了还会丢握手包，客户端等的是秒级的 SYN 重传。
2. 「拒绝会误伤正常洪峰」（§8）的前提是阈值低于洪峰。桶深取连接上限之后这个前提不成立（见下面的取值）。
3. P1-1、P1-2 之后拒绝一条只要 3 次系统调用，不留 TIME_WAIT，拒绝本身不再是负担。

代价（保留在案）：持续超限期间，合法的新连接与攻击连接抢同一个桶，谁先到谁进。这是「全局、不按来源」的闸固有的，
公平性要靠 P0-2 的未验签独立预算与 P2-2。已经连上的玩家不受影响。

**取值（`DefaultRateLimit`）**

| 参数 | 缺省 | `GateMaxConnections` = 20000 时 |
| --- | --- | --- |
| 桶深（一次最多放行） | 连接上限 | 20000 |
| 持续速率 | 连接上限 / 100 每秒，下限 100 | 200 条 / 秒 |

- **桶深 = 连接上限。** 一台 gate 合法的最坏洪峰是「重启后从零接回一整台的人」（§8 的冷启动 + 全量重连），量级就是连接上限。
  桶深取上限，总量闸会放行的合法洪峰就不会被速率闸拒绝；速率闸只限制「上限之外的周转」。
- **持续速率 = 每秒 1% 的容量。** 三条依据：
  1. 握手死线是 10 秒：一个从不验签的来源稳态下最多占住 速率 × 10 秒 = 上限的 10%，正好是 P0-2 给未验签连接定的预算上沿（5% ~ 10%）。
  2. 合法的稳态周转远低于它：2 万人、人均在线半小时，进出约 11 条 / 秒，加上移动网络的断线重连也只有几十条 / 秒，200 条 / 秒留了一个数量级。
  3. 任意时间窗 T 内接纳的连接数 ≤ 上限 + 速率 × T，「不停建连又立刻关」的开销因此有界。
- **下限 100 条 / 秒**：给把上限配得很小的环境（本机、把上限调到个位数验证总量闸的用例）留的，那时该起作用的是总量闸。
- 会被这组值拒绝的合法情形只有一种：桶还没攒回来时又来一次整台规模的重连（例如 30 秒内连续两次全量掉线）。
  第二次里超出的部分被 RST，客户端退避后经 AssignGate 重来，约 100 秒内接完。可以接受；实测不够就调高持续速率。

**覆盖**：环境变量 `GATE_ACCEPT_RATE_PER_SECOND`、`GATE_ACCEPT_BURST`（规范十进制 1..1000000）。不设就是上面的推导；
写错拒绝启动（与本文件其它启动门禁一致）；没有「0 = 关闭」，不留一个拼错就整个失效的开关。
**压测要打超过缺省速率的建连时必须先设它**（运维手册 `gate-kernel-tuning-runbook.md` §3.2），否则桶用完之后压测机看到的是连接被重置。
缺省值随 `GateMaxConnections` 走，平时不需要部署侧配合。压测或应急要改时，部署带 `k8s_deploy.ps1 -ConnectionAdmissionEnv GATE_ACCEPT_RATE_PER_SECOND=<n>,...`
（2026-11-20 接线，本文件所有 `GATE_*` / `BATTLE_*` 覆盖变量都走它，见 P2-2 末尾「部署接线」）。参数不粘滞，长期要改的是推导：
改 `DefaultRateLimit` 的两个常数（在 `accept_admission.h`，battle 直连同一份推导，改了两边一起变；只想调一边就用各自的环境变量）。

**复核方法**（上线或压测之后）：看 `rate(gate_accepted_total[1m])` 的峰值离 `gate_accept_rate_limit_per_second` 多远，
以及 `gate_rejected_total{reason="accept_rate"}` 在正常洪峰里是否为 0。

**测试**：`cpp/tests/rpc_controller_test/accept_admission_test.cpp` 的 `AcceptRateGate.*` 与 `AcceptAdmissionPolicy.*`
（2026-11-19 从 gate 的 `connection_admission_test.cpp` 挪来，断言没改；gate 那边留下拒绝原因、session id 硬上限、`GATE_*` 变量名与判定顺序）——起步是满桶、之后按间隔放行、
空闲再久不超过桶深、任意窗口不超过「桶深 + 速率 × 时间」、拒绝不消耗也不推迟名额、时钟倒退只会多拒、缺省值的推导、环境变量解析。

### P1-4 · 埋点（对应 G13）

**状态（2026-11-12）：已落码，未编译、未运行，待 Gemini 验证。**

**落码前的核对结论**：gate 导出的只有排空迁移那一组（`gate_drain_migration_*`，11-12 另一个会话加的）与节点通用的 fd / accept 指标，
本节列的六项连接类 SLI 一项都没有。握手超时只有 `[ClientHeartbeat] summary` 日志里的 `handshake_timeouts`。

**指标**（`connection_admission.cpp` 的 `CollectMetrics`，经 `GlobalMetricsRegistry().Register` 登记，在 gate 主 loop 上采集）

| 原稿里的名字 | 实际导出 | 类型 | 说明 |
| --- | --- | --- | --- |
| `gate_connections_current` | `gate_connections_current`、`gate_connections_max` | gauge | 连接数与生效上限；占比不用在规则里写死上限。2026-11-26 起连接数是 `会话数 + 未验签连接数`（P2-4：验签之前没有会话），正是总量闸比较的那个数 |
| `gate_unauthenticated_connections` | 同名 | gauge | 还没验签的连接数，即未验签表的大小（P2-4） |
| `gate_accept_rate` | `gate_accepted_total` | counter | 导出计数器，速率在查询侧用 `rate()` 算（Prometheus 惯例；算好的速率换个窗口就没法再用） |
| `gate_rejected_total{reason}` | 同名 | counter | reason ∈ `capacity` / `accept_rate` / `shutting_down` / `not_ready` / `no_token_secret` / `preauth_budget` / `preauth_early_drop`(后两个是 P0-2 的未验签预算,2026-11-19 加) |
| `gate_handshake_duration` | `gate_handshake_duration_ms` | histogram | 建连到验签成功，毫秒。`prometheus_text::Writer` 只写整数，所以单位取毫秒并写进名字；桶 10 ~ 10000，1 秒以上分得细 |
| `gate_preauth_reaped_total` | 同名 | counter | 建连满握手期限仍未验签、被关掉的连接；与 `[ClientHeartbeat] summary` 的 `handshake_timeouts` 读同一份计数 |
| — | `gate_accept_rate_limit_per_second`、`gate_accept_burst` | gauge | 生效的速率闸参数，给「离阈值多远」的图用 |
| — | `gate_preauth_evicted_total` | counter | 未验签池承压时，建连满 3 秒还没验签、被淘汰给新连接让位的连接（P0-2，2026-11-19 加） |
| — | `gate_preauth_budget`、`gate_preauth_early_drop_start`、`gate_preauth_evictable_age_ms` | gauge | 生效的未验签预算、早拒起点与可淘汰年龄（P0-2，可被 `GATE_PREAUTH_*` 覆盖）；告警按它们算占比，不在规则里写死 |
| — | `gate_source_rate_limit_per_second`、`gate_source_burst`、`gate_source_rate_active`、`gate_source_tracked` | gauge | 按来源前缀限速的参数（关闭时为 0）、最近一次判定时是否生效、登记着的前缀数（P2-2，2026-11-19 加） |
| — | `gate_source_untracked_total` | counter | 前缀表满、没登记就放行的连接（P2-2 的 fail-open） |

- **未验签连接数不靠手写加减。** 2026-11-26 起（P2-4 票据先行）它就是未验签表（`SessionManager::preAuthConnections()`，
  记录在 `cpp/libs/services/gate/session/comp/pre_auth_connection.h`）的大小：建连时插入一条，验签成功、断开、被淘汰、握手超时时摘掉，
  都在 loop 线程上同步完成。记录里有建连时刻，握手耗时就是从它算的。
  此前未验签的连接也有会话，计数靠会话上的 RAII 占位（`pre_auth_slot.h`，已删）：会话表有多处 erase，靠各个出口手写减一迟早漏一处。
- **握手耗时只统计验签成功的连接**；没验签就断开或被死线关掉的不进直方图，它们在 `gate_preauth_reaped_total` 与未验签连接数里。
- dev / test 的免验签连接建连即建会话：计接纳，不进未验签表，不进握手直方图。

🚩 **高基数红线**：`peer_ip` / `session_id` / `account` **绝不能进 metrics label**——
标签基数由攻击者控制，会把连接层 DoS 转成监控系统 DoS，而且监控挂了你就瞎了。
排障维度进日志/trace，不进 label。本批唯一的标签是 `reason`（封闭枚举）；对端地址只出现在采样日志里。
`gate_connection_alerts_contract.tests.ps1` 断言采集函数里只有封闭集合的标签名（2026-11-19 起是 `reason`，
与小游戏 WebSocket 握手计数的 `result`）。

**告警**：`deploy/k8s/gate-connection-alerts.yaml`，9 条（2026-11-19 补 P0-2 时加了 `GatePreauthBudgetRejecting`，补 P2-2 时加了 `GateSourceRateLimited`、`GateSourceTableFull`），都是 warning；处置在运维手册 §3.2。

| 告警 | 条件 | 阈值依据 |
| --- | --- | --- |
| `GateConnectionsNearCapacity` | 连接数（会话 + 未验签，2026-11-26 起）/ 上限 > 0.9，持续 5 分钟 | login 在会话数到 90% 就不再往这台派人；连接数高而会话数不高，就是未验签连接占着 |
| `GateRejectingAtCapacity` | 5 分钟内有 `capacity` 拒绝 | 发生一次就该知道 |
| `GateAcceptRateLimited` | 5 分钟内有 `accept_rate` 拒绝 | 同上；用未验签连接数与握手耗时区分洪峰与攻击（§8） |
| `GateUnauthenticatedConnectionsHigh` | 未验签连接 / 早拒起点 > 0.8，持续 2 分钟（2026-11-19 前是「/ 上限 > 0.05」） | 正常接近 0，合法洪峰估计只到起点的一半；到了起点 gate 开始淘汰，池停在起点附近，所以取 0.8 而不是 1 |
| `GatePreauthBudgetRejecting` | 5 分钟内有 `preauth_budget` / `preauth_early_drop` 拒绝（2026-11-19 加） | 池里全是刚建的连接、没有可以让位的，新连接被拒；赶上的合法玩家会被 RST，发生一次就该知道 |
| `GatePreauthConnectionsReaped` | 每秒收割超过 1 条，持续 5 分钟 | 偶发收割是常态（建连后网络断了），持续的不是；池承压时这类连接多半 3 秒左右就被淘汰，记在 `gate_preauth_evicted_total` |
| `GateHandshakeSlow` | 握手 P99 > 3 秒，持续 10 分钟 | 握手期限 10 秒，P99 到 3 秒说明正常客户端离被误关不远；也是 P0-2 可淘汰年龄的取值依据 |
| `GateSourceRateLimited` | 5 分钟内有 `source_rate` 拒绝（P2-2） | 开着按来源限速且承压，有前缀超过它那一份；发生一次就该知道 |
| `GateSourceTableFull` | 5 分钟内 `gate_source_untracked_total` 上涨（P2-2） | 前缀表满、按来源限速 fail-open 了；分布式洪水的形状 |

**「先埋点，再定阈值」这条顺序**：本批把指标与按推导定的阈值一起上了，没有等指标先跑一段。理由是负责人 2026-11-11 定的口径
（等压测的先按标准做法定）；握手期限、速率闸、告警阈值都写了推导，指标上线后按 §8 的判据复核，要调的只是常数。

**测试**：`connection_admission_test.cpp` 的 `ConnectionAdmission.*`（占位随验签 / 会话销毁归还、共享占位只还一次、
指标页的样本行、不出现高基数字样）；`gate_connection_alerts_contract.tests.ps1`（规则引用的指标名与 reason 取值都由 C++ 导出、
装配都接上了、告警名不重名）。

### P1-1 ~ P1-4 · battle 直连面（2026-11-19）

**状态：已落码，未编译、未运行，待 Gemini 验证。** battle 节点的客户端直连（`cpp/nodes/battle/client/battle_client_edge.cpp`，
设计见 [turn-based-battle-server.md](turn-based-battle-server.md) D27）同样对公网开放。原来它在连接回调里判 `BattleMaxConnections`，
超限 `forceClose`（建完 `TcpConnection` 再关、走 FIN、留 TIME_WAIT），没有新建速率闸，也没有连接类指标。现在与 gate 同一套：

- **共享一份纯逻辑**：`cpp/libs/engine/core/network/accept_admission.h`（速率闸、缺省推导、环境变量解析、握手耗时直方图）。
  拒绝原因、判定函数、计数与指标名各节点自己写：两边的原因集合不同（battle 没有 `not_ready`，gate 的 P0-2 还会加自己的判据）；
  同义的原因用同一个标签取值（`capacity` / `accept_rate` / `shutting_down` / `no_token_secret`），由契约测试核对。
- **判定**：`cpp/nodes/battle/client/battle_connection_admission.{h,cpp}`，顺序同样是「关源 → 总量 → 新建速率」。
  `BattleClientEdge::Install` 经 `TcpServer::setAdmissionCallback` 装上，回调只绑 `weak_ptr<BattleClientEdge>`（AGENTS §11.7）。
  被拒的连接以 RST 关闭，不建对象；连接回调里的总量判定留作第二道。battle 的 `closeSource`（停机、维护关源）同步关准入闸；
  计划排空不关，打着的房间还要接重连。
- **缺省值**：与 gate 同一推导。`BattleMaxConnections` 4096 时，持续速率取下限 100 条/秒，桶深 4096。
  覆盖用 `BATTLE_ACCEPT_RATE_PER_SECOND` / `BATTLE_ACCEPT_BURST`，写错拒启。
- **指标与告警**：9 个 `battle_*` 指标，与 gate 同构；告警 `deploy/k8s/battle-connection-alerts.yaml` 6 条，处置见运维手册 §3.3。
  （2026-11-19 补 P0-2 的未验签预算之后多了 4 个 `battle_preauth_*` 指标、两个拒绝原因与告警 `BattlePreauthBudgetRejecting`，共 7 条；
  2026-11-20 补 P2-2 的按来源前缀限速之后又多了 5 个 `battle_source_*` 指标、原因 `source_rate` 与告警
  `BattleSourceRateLimited` / `BattleSourceTableFull`，共 9 条。判定顺序与 gate 相同:「关源 → 总量 → 按来源 → 未验签预算 → 新建速率」，
  做法见 P0-2 的「battle 直连同一套」与 P2-2。）
  `battle_unauthenticated_connections` 不计出示过探测授权的连接（见下一条）。
- ⚠️ **这套推导没有覆盖全服匹配的网络探测**。探测也连这个端口，有效期 120 秒，排队中的玩家到期前重探，所以每台的探测建连速率约等于
  「全服有探测计划的玩家数 ÷（这个机房的可探测 battle 数 × 重探周期）」，与它自己的连接上限无关。2026-11-19 之前探测计划每个机房只给
  NodeId 最小的那一台，全服的探测都落在它上面：1 万人排队、按 robot 的口径约 80 秒重探一次（有效期 120 秒减去提前量 40 秒），就是 125 条/秒，
  超过缺省的 100 条/秒，超出的探测连接被 RST，客户端在这个机房的探测失败。现在 match 在机房内按玩家把探测分散到各台可探测的 battle
  （`go/match/internal/logic/network_probe.go` 的 `probeTargets`，最高随机权重哈希，自报 CLOSED 的不探，未编译；推导见
  [global-match-hierarchical-pools.md](global-match-hierarchical-pools.md) §5.1「探测目标」），机房里有 k 台时每台约为原来的 1/k。
  只有一台 battle 的机房与原来一样：上线或跑 `match-stress` 压测前按运维手册 §3.3 估算，接近缺省时给 battle 设 `BATTLE_ACCEPT_RATE_PER_SECOND`。

### P1-5 · 部署清单补齐（对应 G9/G11）

⚠️ **改法与直觉不同**：C++ gate **没有静态 YAML**，它的 Deployment/Service 由
`tools/scripts/k8s_deploy.ps1` 的 `New-NodeDeploymentYaml`（:560）/ `New-GateServiceYaml`（:928）
在 apply 时 here-string 现拼。`deploy/k8s/manifests/java-svc/gateway.yaml` **不是它**
（那是 Java 的 HTTP 网关，ClusterIP:8081；同名的 `go-svc/gateway.yaml` 是从不部署的旧清单，2026-11-12 已删）。
改动必须落在那两个 PowerShell 函数里，并同步补一条
`tools/scripts/tests/k8s_deploy_contract.tests.ps1` 的契约断言（那里已经有对 `GateMaxConnections` 的断言先例）。

- `resources.requests/limits`——主容器要有自己的 memory request。开着日志 sidecar 时 Pod 已经是 Burstable（sidecar 带 requests），
  但 kubelet 按容器算 `oom_score_adj`：主容器没有 request 就按 0 算，得到 999，节点内存紧张时仍是最先被杀、最先被驱逐的那个。
  ⚠️ limit 一旦配上，`GateMaxConnections` 必须和它对齐，否则又是「真正生效的闸门不是你写的那个」。所以本项只配 requests（下表）。
- `readinessProbe` / `terminationGracePeriodSeconds` / PDB。
- `externalTrafficPolicy: Local`（或 LB 开 PROXY protocol）——**这是 per-source 限制从「不可能正确」
  变成「可能正确」的前提**，应排在写限速代码之前。代价：没有 gate pod 的 node 会拒绝该 NodePort 流量，
  外部 L4 LB 的健康检查必须能正确摘掉空 node。
  **(2026-09-29 更正)** 这一条已按集群外入口 D89 落在 external 形态的每序号 Service 上(默认 `Local`,见 §4.2.1);
  生成位置也不再只是 `New-GateServiceYaml`:external 的 gate StatefulSet / 每序号 Service / PDB 在 `tools/scripts/lib/k8s_client_entry.ps1`,
  `New-GateServiceYaml`(现 `k8s_deploy.ps1:2405`)只剩 podip 单副本的 `gate-entry`。本节其余条目(resources、sysctl、NetworkPolicy)的现状见本节末尾「2026-11-26 逐条状态」表。
  注意:gate 票据绑 `gate_node_id`,"外部 L4 LB"只能按实例透传,不能把多台 gate 放进一个后端池(`k8s_gate_exposure_guidance.md`)。
  括号里的"或 LB 开 PROXY protocol"目前不可用:gate 不解析 PROXY protocol(`cpp/` 下无实现),LB 单方面开启会在每条连接前多出 PROXY 头、gate 按业务包解析(静态推断,未实测);代理型 LB 下 G9 前置仍不满足(§4.2.1 表)。
- **safe sysctl**（Pod 的 `securityContext.sysctls` 直接写，只作用于本 Pod 的网络命名空间，含 sidecar；不动节点、不改 kubelet 参数）。
  **2026-11-26 定值并落码（部署模板，未运行）**：gate、battle 的四套 Pod 模板都写同一份，scene 不写；取值只在
  `tools/scripts/lib/k8s_client_entry.ps1` 的 `Get-ClientFacingPodSysctlsYaml` 一处，契约测试独立钉一份。

  | sysctl | 取值 | 内核缺省 |
  | --- | --- | --- |
  | `net.ipv4.tcp_keepalive_time` / `_intvl` / `_probes` | `120` / `10` / `6` | `7200` / `75` / `9` |
  | `net.ipv4.tcp_rmem`（最小 / 初始 / 上限） | `4096 131072 524288` | `4096 131072 6291456` |
  | `net.ipv4.tcp_wmem`（最小 / 初始 / 上限） | `4096 16384 524288` | `4096 16384 4194304` |

  1. **keepalive 兜的是应用层不跟踪的连接。** muduo 每条 `TcpConnection` 构造时都开 `SO_KEEPALIVE`（`TcpConnection.cc:63`，Windows 副本与
     Linux 两个 gitlink b55b0ac / f1fc77e 相同），所以这三项对 Pod 里所有 TCP 连接生效。客户端连接应用层已有更快的两道（验签前 10 秒握手期限、
     验签后 30 秒心跳判死，`gate-client-heartbeat.md`；battle 直连同一套），keepalive 对它们只是兜底。真正受益的是节点间长连接与 sidecar 的出站连接：
     对端整机掉电或网络分区时收不到 FIN / RST，连接空闲时按内核缺省要 7200 + 75 × 9 秒（约 2 小时 11 分）才发现；改后 120 + 10 × 6 = 约 3 分钟。
     - 起探 120 秒：低于常见云 L4 负载均衡 / NAT 的空闲回收（Azure LB 缺省 4 分钟、AWS NLB 350 秒），空闲长连接不会先被中间设备静默丢掉；
       再往下压没有收益，客户端连接本来就有 10 秒一次的应用层心跳，压低只是给每台 gate 上数万条连接多加探测包。
     - 10 秒 × 6 次：容忍约一分钟的丢包才判死，移动网络短暂掉线不误杀。
     - ⚠️ keepalive 只杀**真死**的对端，活着不说话的攻击者杀不掉——那靠 P0-2（握手期限、未验签预算）。
     - 这三项只对开了 `SO_KEEPALIVE` 的 socket 生效。Java 版 Netty 的子 channel 缺省不开（`ChannelOption.SO_KEEPALIVE` 缺省 false），
       Java 版将来上集群照抄这组 sysctl 时要同时打开，否则不起作用（Java 仓现在没有 K8s 清单）。
  2. **收发缓冲只压上限。** 原文「调小能直接抬高同一内存预算下的连接天花板」不准确：内核按排队的数据分配 socket 缓冲，空闲连接不占缓冲，
     压初始值省不了空闲连接的内存，只会让突发时的自动调整从更小的窗口起步，所以最小值与初始值照内核缺省。上限决定的是**最坏情况**：
     对端不读（慢读客户端、故意不读的攻击者）时发送缓冲涨到 `tcp_wmem` 上限，本端 loop 卡住时接收缓冲涨到 `tcp_rmem` 上限。
     cgroup v2 下 socket 缓冲算进 Pod 的内存（`memory.stat` 的 `sock`），缺省上限下单连接最坏 6MB + 4MB，乘上连接上限是没法预算的数；
     压到 512KB 后单连接内核侧最坏 1MB，§9.5「连接上限 × 每连接高水位」能算出确定的上界。
     - 吞吐够不够：单连接吞吐上限约为「有效窗口 ÷ 往返时延」，有效窗口约为缓冲上限的一半。客户端 200ms 往返时仍有约 1.3MB/s，游戏下行是 KB/s 量级；
       集群内往返 ≤ 1ms 时单连接百 MB/s 以上，gate ↔ scene 的汇聚流量不受影响。同一 Pod 里 sidecar 跨公网下载大包会比缺省慢，它们是后台任务，可接受。
     - 为什么不更小：256KB 时客户端 200ms 往返只剩约 650KB/s，进场景的大快照可能多卡几百毫秒。512KB 是两头都够的最小整档。
  3. **集群要求。** keepalive 三项 Kubernetes 1.29 起、收发缓冲两项 1.32 起才进 safe sysctl 名单，节点内核还要 ≥ 4.15
     （kubelet 按内核版本判断这几项是否随网络命名空间隔离）。本仓钉的 Agones 1.58 只支持 1.33~1.35（`deploy/k8s/kind-config.yaml` 注释），kind 钉 1.35.8，
     所以装得上 Agones 的集群都满足。不满足时 kubelet 以 `SysctlForbidden` 拒收 Pod，失败是显式的；namespace 若开了 Pod Security `baseline`
     且把 `enforce-version` 钉在 1.32 以前也会拒收。部署要求与核对命令写在 `deploy/k8s/README.md`（C++ 节点 requests 那条之后）。
     版本与内核门槛 2026-11-26 按源码核过：Kubernetes v1.28 / v1.29 / v1.31 / v1.32 的 `pkg/kubelet/sysctl/safe_sysctls.go`、
     v1.32 的 `pkg/util/kernel/constants.go`（keepalive 4.5、收发缓冲 4.15）与 Pod Security 的 `policy/check_sysctls.go`（baseline 1.29 / 1.32）。
     **只能在 Pod 上写，节点上配不到 Pod 里**（Linux v6.12 `tcp_sk_init` 核过）：新网络命名空间的 keepalive 三项取编译期缺省 7200 / 75 / 9，
     不继承节点；`tcp_rmem` / `tcp_wmem` 只在建命名空间时从节点复制一次。所以 `docs/ops/gate-kernel-tuning-runbook.md` §二的主机 sysctl
     只管直接在主机网络里跑的 gate（裸机 / VM），K8s 上靠本条的 Pod 模板。
  4. **不给 scene。** scene 没有客户端连接；节点间连接的实例消失靠 etcd 摘除感知；收发缓冲上限对 scene 与存盘服务之间的大流量没有实测依据，不动。
  5. **生效方式。** `-ClientEntryMode external` 下 gate 是 OnDelete 的 StatefulSet，已在跑的 Pod 要按 `k8s_gate_drain.ps1` 逐台排空删 Pod 才换上新值；
     Deployment 形态的 gate、battle 与 battle Fleet 随下次发布滚动。
- NetworkPolicy default-deny：现在全仓**零 NetworkPolicy**，集群里任意 pod 都能直连
  gate:18000 / scene:20000 / etcd:2379 / mysql:3306 / redis:6379 / kafka:9092。

**2026-11-26 逐条状态：**

| 条目 | 状态 |
| --- | --- |
| `resources.requests` | **已落码（2026-11-26，未运行）**。gate / scene / battle 主容器都带 requests，五套模板（`k8s_deploy.ps1` 的 `New-NodeDeploymentYaml`、`New-SceneFleetYaml`，lib 的 gate StatefulSet、battle Fleet、battle hostPort）取同一张表 `Get-CppNodeResourceRequests`：staging / prod 档 gate、battle 为 cpu `1`、memory `512Mi`，scene 为 cpu `1`、memory `1Gi`；dev 档 cpu `100m`，memory `128Mi`（scene `256Mi`）。只配 requests：cpu 不配 limit，免得 CFS 限流把单线程 loop 的 tick 打出毛刺；memory 不配 limit，limit 要和「连接上限 × 每连接高水位」对齐，那个乘积要先按 §9.5 实测。取值都是估计，压测后按 `process_resident_memory` 调这张表 |
| `readinessProbe` / `terminationGracePeriodSeconds` / PDB | 已有：集群外入口的 gate StatefulSet 模板（`tools/scripts/lib/k8s_client_entry.ps1`）带这三项 |
| `externalTrafficPolicy: Local` | 已有（2026-09-29 那条更正） |
| safe sysctl（`tcp_keepalive_*`、`tcp_rmem` / `tcp_wmem`） | **已落码（2026-11-26，未运行）**。gate、battle 的四套模板（`k8s_deploy.ps1` `New-NodeDeploymentYaml` 的 gate / battle 两个角色，lib 的 gate StatefulSet、battle Fleet、battle hostPort）在 Pod spec 上紧跟 `terminationGracePeriodSeconds` 写同一份五项（取值与理由见上面「safe sysctl」条）；scene 的两套模板不写。契约测试 `k8s_deploy_contract.tests.ps1`「P1-5:gate / battle 的 Pod spec 紧跟 terminationGracePeriodSeconds 带五项 safe sysctl」按 DryRun 核五套模板。同日早些时候「定为不做」的两条理由复核后都不成立：应用层的握手期限与心跳只管客户端连接，节点间长连接与 sidecar 连接空闲时没人回收；版本要求被 Agones 1.58 的 1.33+ 覆盖。收发缓冲只压上限、不动初始值，吞吐推算见上 |
| NetworkPolicy | 已有：`k8s_deploy.ps1` 生成的入站端口白名单（「在线服务端口白名单」那批）。被选中的 Pod 只放行白名单端口，其余入站默认拒绝 |

### P1-6 · 验签前的按包防护（对应 G10、§5 第 3 / 5 条）

**状态（2026-11-26）：已落码，未编译、未运行，待 Gemini 验证。**

**问题**：验签之前合法的只有一条握手请求，codec 却对所有连接都按 64KB 收帧。未验签的连接声明一个 64KB 的帧再慢慢补字节，
gate 就替它缓冲 64KB，到齐后还要算一遍校验和、按类型名反射建消息。按未验签预算（上限的 10%）算，上限 2 万时最坏是
2000 × 64KB = 128MB 输入缓冲，全由攻击者控制。另外，已验签的连接可以反复发验签请求，每条都让 gate 序列化一条应答，既不过限流也不计非法包。

**做法**：
1. codec 加按连接的「验签前单帧上限」（`ProtobufCodec::setPreAuthMessageLimit`）：每批读开头问一次这条连接验签了没有，没有就把单帧上限收紧到 4KB。
   声明更大的帧，看到长度头就按 `kInvalidLength` 断开（采样日志），不等整帧到齐；WebSocket 的单帧载荷上限同样收紧。
   gate 与 battle 直连共用 `accept_admission::kPreAuthMaxMessageBytes`。最坏情况降到 2000 × 4KB = 8MB。
2. 已验签的连接再发验签请求：不回包，计一次非法包，到阈值断开。dev 免验签（建连即已验证）的判断排在它前面，dev 下照旧每条都答。

**取值与取舍**：
- **4KB**：验签请求编码后不到 300 字节（票据约 100 字节、签名 32 字节，加类型名与帧头），十倍以上的余量留给票据以后加字段。
  单测 `PreAuthMessageLimit.HandshakeRequestFitsWellUnderTheLimit` 钉住这个余量。
- **每批读问一次，不逐帧问**：同一批里紧跟验签请求的帧仍按 4KB 收。合法客户端拿到验签应答之后才发别的，而且验签之后的业务帧本身不超过 1KB（`CheckMessageSize`），
  所以不会误拒；逐帧问要在热路径上每帧多一次会话表查找，换不来任何保护。
- **验签请求不再加 `CheckMessageSize`**：大帧已经在解析之前被这道上限挡掉，验签失败又当场断开，再加一层没有新增保护。
- **battle 的重复握手保持幂等回包**：只有持有效战斗票据的直连能触发，应答很小，客户端每条连接也只发一次握手（`BattleDirectLink.BeginHandshake`）。
- 测试：`cpp/nodes/gate/tests/pre_auth_message_limit_test.cpp`（5 条）；行为验收见 §9.6 的「验签前只收小帧」「已验签连接重发验签」两行。

### P2-1 · `TCP_DEFER_ACCEPT`（**前提已核实可用**）

**这条是 §0 那个更正的直接收益**：gate 是客户端先说话，所以内核可以在收到第一个数据包之前
不把连接交给应用——精准命中「握手完成但零字节挂机」这类连接，而且**零应用层成本**。

**状态（2026-11-26）：已落码，未编译、未运行，待 Gemini 验证。** muduo 的 `Acceptor` / `TcpServer` 加了 `setDeferAccept(seconds)`（三份副本同改，
Windows 上什么也不做），gate 在 `main.cpp`、battle 直连在 `BattleClientEdge::Install` 里设 `accept_admission::kDeferAcceptSeconds = 1`。

- **客户端行为已核对**：Unity 客户端连上 gate 之后第一件事就是发验签请求（`GameClient.ConnectAndEnter`），战斗直连同样先发握手（`BattleDirectLink.BeginHandshake`），
  小游戏走 WebSocket 时第一段数据是升级请求。三种都是建连后立刻说话，不会被推迟。
- **取 1 秒**：与 HAProxy `defer-accept` 同一语义（有数据就接，最迟等第一次 SYN-ACK 重传）。连上就断的扫描、K8s 的 TCP 探活这类不说话的连接在内核里就结束，
  不建连接对象、不占会话；一直不说话但不断开的连接约 1 秒后照样交上来，由握手期限与未验签预算处置。取大了没有更多保护：
  洪峰时半连接队列一满，内核改发 syncookies，这些连接就不再被推迟。
- **推迟期满时连接被接受，不是丢弃**（模型知识，未联网核实，按 §9.6 在 Linux 上实测）：原稿写的「超时后重传 SYN-ACK 到用完然后丢弃」
  是 2.6.32 之前的行为。现在推迟期满时内核重发一次 SYN-ACK，对端回 ACK 后连接即被接受；只有对端已经不在、不回 ACK 时才在重传次数用完后丢弃。
  所以「先显示界面、等玩家输入才发包」的客户端只是晚约 1 秒被应用看到，不会被无声丢掉。
- 观测：内核计数器 `TcpExtTCPDeferAcceptDrop`（`nstat -az TcpExtTCPDeferAcceptDrop`）是推迟期间丢掉的裸 ACK 数，涨说明有连接在建连后不说话。

### P2-2 · per-source 限制（默认关闭，告警后开启）

前置条件（G9）解决后才有意义。而且**在游戏里这是高危操作**，见 §7。
(2026-09-29 更正:前置条件在 external 形态下已具备、podip 下不具备,见 §4.2.1。)

**状态:gate 2026-11-19 落码;2026-11-20 纯逻辑挪进 core 的 `accept_admission.h`,battle 直连接上同一份,并加了「只限公网来源」。
都未编译、未运行,待 Gemini 验证。**

前面几道都是全局的:持续超限时,合法新连接与攻击连接抢同一个速率桶,谁来得多谁占得多。这一道按来源前缀给每个来源一个小令牌桶,
单个来源最多拿到全局速率的一成。做法照 §7 的约束:

- **限速率不限总量**:不做每来源并发上限。CGNAT / 网吧 / 校园网 / 基站出口后面可能有几百上千个真玩家。
- **按 /24、/64 聚合**:IPv4 取高 24 位,IPv6 取高 64 位。IPv6 按 /128 等于没做。IPv4 映射地址(`::ffff:a.b.c.d`)按 IPv4 算。
- **缺省关闭**:只有看得到玩家真实源地址时才有意义。gate 要 external 入口加 `externalTrafficPolicy: Local`(§4.2.1);
  battle 的 hostPort / Agones 端口映射本来就保源地址(D89)。
  开关是环境变量 `GATE_SOURCE_RATE_PER_SECOND` / `BATTLE_SOURCE_RATE_PER_SECOND`,设了就开;`*_SOURCE_BURST` 可选,只设它不设速率拒启。
- **只限公网来源**(2026-11-20 补,`IsPublicSourcePrefix` / `RateLimitedSourceOf`):accept 时看到下面这些源地址,就不按来源限速。
  - 地址段:私网(10/8、172.16/12、192.168/16)、回环、链路本地、运营商级 NAT 共享段 100.64/10、0/8,以及 IPv6 的 ::/64、
    唯一本地 fc00::/7、链路本地 fe80::/10。
  - 理由:这样的地址说明前面是代理、负载均衡或集群内的调用方。小游戏 WebSocket 经边缘 nginx 进来,看到的就是边缘 Pod 的内网地址。
    accept 这一层还没读到任何字节,`X-Forwarded-For` 拿不到;按那个地址限速等于把它后面所有玩家当成一个来源一起限。
  - 后果:podip 形态与代理型 LB 后面这一道自然不起作用,不再有「开错了就误伤所有人」的配置。
  - 经边缘进来的连接,按客户端限速归边缘自己做:infra-up 的 `-WsEdgeSourceRatePerSecond`,nginx 按 /24 `limit_req`,
    见 [minigame-websocket-gate.md](minigame-websocket-gate.md) W6。
- **开了也只在承压时生效**,对应 §7 的「告警后自动开启」。承压的判据二选一:
  - 未验签池过了早拒起点(与 `GateUnauthenticatedConnectionsHigh` 同一信号);
  - 全局速率闸在最近一个握手期限(10 秒)内拒过连接(与 `GateAcceptRateLimited` 同一信号)。
  平时一条都不拦。
- **不封来源、不落持久状态**:每个前缀只是一个会自己回满的桶。§7 说过,「拒绝 N 次就封 IP」是状态炸弹。

**判定**(core `accept_admission.h` 的 `SourceRateGate` 与 `SourceRateUnderPressure`,gate 与 battle 各自的判定函数里排在总量之后、
未验签预算之前):
- 判定阶段只问前缀的桶(`WouldAdmit`,不改状态);所有闸都放行之后才记一笔(`Take`)。被别的闸拒掉的连接不消耗这个前缀的名额。
- 超速的前缀在速率闸之前就被拒(`source_rate`),也就不消耗全局名额。
- 排在预算之前,超速前缀的连接也不会让别人的老连接被淘汰。

**推荐参数**(`DefaultSourceRateLimit`,启动日志会打出来;没有压测数据,按推导先定):

| 参数 | 上限 2 万时 | 依据 |
| --- | --- | --- |
| 单前缀持续速率 | 20 条/秒(全局缺省持续速率的 1/10;全局取下限 100 时为 10) | 至少要十个前缀一起来才吃得满全局速率闸 |
| 单前缀桶深 | 200(持续速率 × 握手期限) | 单个前缀稳态下最多占住未验签预算(2000)的一成 |

承压期间,一个 /24 后面几百个真玩家同时重连:先放行一个桶深,之后按持续速率进,几十秒内接完。
这是攻击期间的降级,平时不生效。被拒的前缀是已知的运营商出口、握手耗时又正常时,调高这两个变量(运维手册 §3.2)。

**前缀表有上限**(`kMaxTrackedSources` = 65536):
- 满了先清掉桶已回满的前缀(与没登记过等价),每秒最多清一次。
- 清不出位置时,新前缀不登记、直接放行。这是 fail-open,§11.3 要求的配套:计 `gate_source_untracked_total`、采样日志、告警 `GateSourceTableFull`。
- 理由:只有极分散的来源(上万个前缀同时建连)才撑得满它。那时这一道帮不上忙,全局速率闸与未验签预算照常生效;
  拒掉新来源反而会把真玩家一起挡掉。
- 内存上限约几 MB。

**指标**(battle 同构,前缀换成 `battle_`):
- `gate_rejected_total{reason="source_rate"}`;
- `gate_source_rate_limit_per_second` / `gate_source_burst`(关闭时为 0);
- `gate_source_rate_active`:最近一次判定时是否生效;
- `gate_source_tracked`、`gate_source_untracked_total`。

前缀只进采样日志,不进标签,基数由攻击者控制。告警 `GateSourceRateLimited` / `GateSourceTableFull`,battle 是
`BattleSourceRateLimited` / `BattleSourceTableFull`。

**battle 直连**(2026-11-20):battle 的推荐值按同一推导,`BattleMaxConnections` 4096 时全局取下限 100,每个前缀 10 条/秒、桶深 100。
承压判据与 gate 相同,池指 battle 的未认证直连池。

**部署接线**(2026-11-20,未运行):两个节点的 14 个覆盖变量(gate 的 `GATE_ACCEPT_*` / `GATE_PREAUTH_*` / `GATE_SOURCE_*` 七个,battle 同名七个)
经 `k8s_deploy.ps1 -ConnectionAdmissionEnv` 写进工作负载,逗号分隔的「名字=值」,`dev_tools.ps1` / `k8s_image.ps1` 同名透传:
- 名单在 `lib/k8s_client_entry.ps1` 契约的 `GateConnectionAdmissionEnvNames` / `BattleConnectionAdmissionEnvNames`,与 C++ 的 `k*Env` 逐个对照
  (`k8s_client_entry_contract.tests.ps1`)。值只收规范十进制正整数,拼错、重名在部署入口就拒;范围与相互关系仍只由进程启动时校验,不在脚本里复制第二份规则。
- 按角色分组:`GATE_*` 只进 zone-up 的 gate(Deployment / external StatefulSet),`BATTLE_*` 只进 infra-up 的 battle(Deployment / hostPort / Agones Fleet);
  渲染顺序按名单,与命令行先后无关,同一组值不会无故触发滚动。
- 不粘滞(同 `-GateRouterMode`):脚本不从集群读回旧值,下一次部署不带就回到推导缺省;每次部署打一行 `[connection-admission] ... overrides` 写明这次带了什么。
  选不粘滞是因为这些覆盖只给压测与应急用,长期要改的是推导(§9.7 校准之后改常数),不是让部署参数常驻。
- Agones Fleet 是 CRD,手改 env 会在下一次部署时被生成物覆盖,所以 battle 一律走这个参数;`kubectl set env` 只剩 Deployment 形态等不及部署时的应急用法(运维手册 §3.2 / §3.3)。

### P2-3 · 「上限满了正常玩家进不来」的二阶问题

这是纯数量上限的**根本病**，不能靠调大数值解决（**线性抬高攻击者成本的同时线性抬高你的爆炸半径，比值永远不变**）。
可用的手段，按性价比：

1. 未认证池独立 + LRU 淘汰（P0-2）——**主力**。（2026-11-19 落码，未编译；只淘汰建连满 3 秒的，见 P0-2。）
2. Random early drop（sshd 公式）——避免悬崖。（同上；只在池里没有可以让位的连接时才按概率拒。）
3. **为重连预留配额**：分级降级的原则是「保住已在局内的玩家 > 接纳新玩家」，
   而断线重连比全新登录优先。参照 Redis/PG「保留管理通道」的同一条硬规矩。
   **（2026-11-26 核对：login 已经做了，不在 gate。gate 在 accept 与验签时认不出谁是重连，这条只能在 login 做，现状是：
   新登录要过区级准入 `FreeSlots`，区容量按本区 gate「到水位（自报上限的 90%）」的承载封顶（`go/login/internal/logic/pkg/loginqueue/capacity.go`）；
   重连 / 顶号（账号已有角色在本区持有在线会话）在 `AssignGate` 第 5 步免排队、不过 `FreeSlots`（`loginpregate/assigngatelogic.go` 的 `reconnectingPlayer`），
   挑 gate 时全部到水位也会退到「连得上的」一档（`gate_eligibility.go` 的 `eligibleGates`）。
   所以每台 gate 90% 到 100% 这一段只有重连用得到，就是给重连留的配额；gate 自己按 `GateMaxConnections` 兜底。
   这里之前写的「login 对新登录与重连一视同仁」是错的。）**
4. 排队服——⚠️ 只是把「连接耗尽」换成「队列耗尽」，队列本身需要独立上限、超时和防刷
   （排队资格绑账号不绑连接）。不是容量问题的答案。
   **（2026-11-26：已由 login 的登录排队承担，`go/login/internal/logic/pkg/loginqueue/`，排队资格绑账号。）**

### P2-4 · 票据先行（会话表与发号器挡在票据之后）

**状态（2026-11-26）：已落码，未编译、未运行，待 Gemini 验证。** 负责人要求做掉，收益是验签之前零业务状态。
同日早些时候本节写的是「定为不做」，那三条理由为什么不再成立写在本节末尾。

**问题**

gate 的票据零件**全都有**（HMAC-SHA256 + expire + gate_node_id 绑定 + 常数时间比较 + 一张票同一时刻只开一条连接），
问题纯粹在**时序**：建连回调里就发 session_id、建 `SessionInfo`，验签在那之后。
⚠️ **换更强的算法不会带来任何改善**——票据的价值 100% 在「服务器分配任何 per-client 状态之前完成校验」。
这是 Valve SDR 的 `SteamDatagramRelayAuthTicket`、netcode.io 的 ConnectToken + challenge token
（slot 只在 challenge 成功后才分配）的共同形状。改之前的具体后果：

1. 每条还没验签的连接都有一个完整的 `SessionInfo`（路由 lane、场景 lane、节点表、几个字符串与可选项），占一个 session_id；
   发号器的回绕与碰撞检查、会话表的插入删除按建连速率发生，攻击者不需要票据就能驱动它们。
2. 会话表里混着没验签的连接。所有按会话遍历、按会话计数的地方（etcd 上报的 `player_count`、连接类指标、关机等待、排空迁移、观战、心跳、
   断开回调）都要记得靠 `verified` 排除它们，漏一处就是一个口子：`player_count` 当时就把它们算成了人数，没有票据的洪水能压低 login 看到的余量。
3. 握手期限与未验签预算各维护一份索引（检查点堆里每条连接一个握手检查点；会话上的 RAII 占位加一个惰性丢弃的淘汰队列），
   都要按 `(session_id, 会话代次)` 核对，防 session_id 被新连接复用后误关。
4. battle 直连同一个形状：握手之前就建 `DirectSession`（每消息号限速器、每条一个 `runAfter` 握手定时器、探测状态等），票据握手在那之后。

**做法**（gate）

1. **未验签表**：`SessionManager::preAuthConnections()`，`std::map<代次, PreAuthConnection>`；记录只有 weak 连接与建连时刻
   （`cpp/libs/services/gate/session/comp/pre_auth_connection.h`）。代次是建连时 `gate_lane::NextIncarnation()` 分配的进程内单调值，
   建连时刻在同一个 loop 线程上按同一顺序取，所以表按键有序就是按建连先后有序。连接上下文放 `PreAuthConnectionKey{代次}`，验签成功时换成 session_id。
2. **建连**（`HandleConnectionEstablished` → `gate_connection_admission::OpenPreAuthConnection`）：过了总量、node 段、prod 空密钥三道纵深防御之后，
   只插一条记录、计一次接纳。不发号、不建会话、不起定时器、不进检查点堆。
   dev 免验签（空密钥 + dev / test）仍然建连即建会话：`OpenVerifiedSession(conn, "", now)`，与验签成功同一个入口。
3. **验签成功**（`DispatchTokenVerify` → `OpenVerifiedSession`）：签名、载荷、gate_node_id、区、期限全部通过之后，依次——
   1. 发 session_id：发号器的回绕、保留哨兵 `kInvalidSessionId` 与碰撞检查照旧，只是从建连挪到这里（`IssueSessionId`）。总量闸保证
      `会话数 + 未验签连接数 ≤ 上限 ≤ 号空间`，这条连接自己的记录还占着一个名额，所以会话数至多是上限减一，空号一定有；
   2. 按票据签名占位（`SessionManager::ClaimTicket`，一张票同一时刻只开一条连接）。被另一条活着的连接占着就到此为止、返回空：
      号只是跳过一个，不建会话，未验签记录原样留着；调用方回 `token_in_use` 并关连接，断开回调再摘记录；
   3. 摘掉未验签记录、握手耗时进直方图；建 `SessionInfo`（`verified`、weak 连接、`ticketKey`、代次沿用记录的键），上下文换成 session_id。
   之后才写票据带来的字段、回成功包（通告心跳参数、开始空闲超时与登录期限）。验签失败的连接回失败包后半关闭，记录留给断开回调摘。
4. **收包入口**：还没验签的连接只收验签请求。`DispatchClientRpcMessage` 与心跳入口先看上下文是不是未验签记录的键，是就不回包、直接关，
   原来「验签前发包」的采样原因与计数不变（`client_request_before_token_verify`、汇总行的 `before_verify`）。
   验签前单帧上限的判据 `IsVerifiedConnection` 只认「上下文是 session_id 且会话在」，未验签记录的键自然判为未验签。
5. **断开**（`HandleConnectionDisconnection` 第一步 `ForgetPreAuthConnection`）：上下文是未验签记录的键就摘记录并返回：
   不开 trace 根，不通知 login / scene，不碰会话表。被淘汰、握手超时的连接记录在关之前已经摘过，这里找不到也一样返回。
6. **握手期限**（`gate_client_heartbeat::SweepLiveness` → `CloseExpiredHandshakes`）：每秒从表头起关掉建连满 10 秒的，先摘记录再 `forceClose`，
   碰到第一条没满的就停，每轮只碰到期的几条。本轮扫描迟到（loop 卡过）只计推迟、不关。已经因为别的原因在关的只摘记录，不计握手超时。
   `LivenessSweeper` 删掉了握手检查点这一种，只剩空闲、登录两种，未验签连接在堆里不占条目。
7. **未验签预算与淘汰**：池大小就是表大小；最老一条是表头起第一条还连着的（已经在关的跳过，通常就是表头）；淘汰是摘记录加经记录里的 weak 连接
   `forceClose`（P0-2 的淘汰一段已按此改写）。
8. **总量与指标**：准入回调与连接回调里的第二道都按 `会话数 + 未验签连接数`（`ClientConnectionCount()`）判；`gate_connections_current` 导出同一个和，
   `gate_unauthenticated_connections` 是表大小。etcd 上报的 `player_count` 仍是会话数，只数验签过的连接。
9. **关源与关机**：`disconnectAllClients` 同时 `forceClose` 未验签表里的连接。它们没向 login 发过登录，不进关机时 `closingSessions` 的等待。

**一条连接的生命周期**（gate；battle 直连把「验签」换成「票据握手或探测授权」，其余相同）

```
accept ──准入回调(关源 → 总量:会话 + 未验签 → 按来源 → 未验签预算 / 承压淘汰 → 速率)──拒:RST,不建任何对象
  │
  ▼ 连接回调(第二道总量、node 段、prod 空密钥)
未验签记录 {weak 连接, 建连时刻} 键 = 代次;上下文 = PreAuthConnectionKey      ← dev 免验签:这一步直接建会话
  │   只收验签请求;别的包 → 关
  │   满 10 秒还在表里 → 扫描摘记录、关(handshake_timeouts)
  │   承压时最老、满 3 秒、还连着 → 被淘汰:摘记录、关(preauth_evicted)
  │   断开 → 断开回调第一步摘记录就返回(不碰 login / scene)
  ▼ 验签:签名、载荷、节点、区、期限全部通过
发号 → 占票(被占:回 token_in_use,关,记录留给断开回调)→ 摘记录、握手耗时 → 建 SessionInfo(代次沿用);上下文 = session_id
  │
  ▼ 回成功包:通告心跳参数,开始空闲超时(30 秒)与登录期限(60 秒)
会话(验签过的连接):player_count 只数这里;断开走既有的 login / scene 收尾
```

**battle 直连**（同一个问题，同一做法）

- 未认证池从「connId 集合 + 会话表里的 `DirectSession`」改成 `std::map<connId, UnauthenticatedConnection>`：weak 连接、建连时刻、半关闭时刻
  （半关闭时刻是承压淘汰的宽限判据要用的，P0-2 的 battle 一段）。
- 票据握手成功、或出示了 match 签发且验过签的网络探测授权，才建 `DirectSession`，同时出池。
- 握手期限由 `Install` 起的 1 秒节拍从池头扫（`CloseExpiredHandshakes`，这一拍迟到就不关），删掉了每条直连一个的 `runAfter` 握手定时器。
  探测连接从不握手：授权验过、建会话时按「建连 + 10 秒」武装一个探测期限定时器（`DirectSession::probeDeadlineTimer`，同样计进 `battle_preauth_reaped_total`）。
- 总量闸、停机排空的「连接数归零」（`ConnectionCount()`）按 `会话数 + 未认证直连数`；停机时未认证直连一起关。
- 行为变化一处：已在探测的连接再发票据握手包，原来能「升级」成战斗直连，现在按协议违例关（`verify_on_probe_connection`）。
  客户端的探测连接与战斗直连是两条连接，探测连接探完就关，不发握手包。

**取舍**

- **键用代次，不另开计数**：代次本来就在建连时分配、进程内单调、随会话走（路由 lane 认领回包、login 会话栅栏都用它）。沿用它，
  会话的代次与它的未验签记录天然是同一个；有序表直接给出最老一条，不再需要淘汰队列。
- **`std::map` 而不是队列加惰性丢弃**：每条记录一个树节点（几十字节），表大小以预算为界（上限 2 万时至多 2000 条），插入删除 O(log n)；
  换来的是表里只有活着的未验签连接，任何时候都不用核对条目是否失效。
- **握手期限扫表头，不再每条连接一个检查点**：验签成功、断开都只是摘记录，不用取消或惰性丢弃什么。
- **握手超时、淘汰都先摘记录再关连接**：这一刻起不占名额，也不会被下一条 accept 再选中淘汰（P0-2 原来「两个计数各计一次」的已知局限随之消失）。
- **`player_count` 不数未验签连接**：它们最多活 10 秒、最多占预算（上限的 10%）。login 的水位按会话数算就够，算进去反而让没有票据的洪水压低 login
  看到的余量。代价与改之前相同：login 在会话数到 90% 时停止派人，未验签连接仍可能占着剩下的那一成，重连玩家要与它们抢（P0-2 已知局限第一条）。
- **会话保留 `verified` 字段**：会话只在验签成功之后建，它恒为真；各入口仍判它，留作纵深防御，其它模块与大量单测也按它构造会话。
- **占票失败时号已经发出、只是不用**：发号器跳过一个序号，不留任何状态。为了不发这一个号把占票挪到发号之前，要改 `ClaimTicket` 的持有者表示，不值得。
- **验签之前不做每账号并发**：验签之前不知道账号。验签之后由「一张票只开一条连接」与「验签后 60 秒内必须登录成功」管（§5 第 6 条），
  一个账号占着的连接受 login 的设备数上限约束。
- **承压淘汰跳过已经在关的连接**：它们自己马上就走，淘汰它们不多腾位置，还会截掉验签失败的应答（P0-2 淘汰一段）。与 battle 直连同一口径。
- **水平扩展：两张表都只在本进程，不跨实例协调**（与 §8.2 同一个结论，这里补上票据先行带来的两点）：
  - 未验签表与会话表一样是每台 gate 自己的内存，加台数就是加容量，进程重启表是空的，没有要恢复或对账的东西。
  - 「一张票同一时刻只开一条连接」的占位表也只在本进程，却对全区成立：票据里绑定了 `gate_node_id` 与 zone，验签时不是这一台、不是这个区的票直接拒，
    同一张票只可能落到签它的那一台，所以本台的占位表就是这张票全部可能的使用者，不需要放进 Redis 做全区去重
    （node_id 在区内唯一,两个进程抢同一个 node_id 会触发冲突关停）。
  - 代价同 §8.2：没有票据的连接可以直连任意一台 gate，全区能被占住的未验签名额是「每台预算 × 台数」，每台自己的上限不变。

**原来「定为不做」的三条理由，为什么不再成立**

1. 「两个参照都是 UDP，TCP 上票据先行省不掉内核 socket 与 muduo 连接对象」——省不掉的那部分本来就不是这一条要省的。票据先行要的是验签之前
   不分配业务状态：session_id、`SessionInfo`、各模块按会话挂的状态，以及断开时对 login / scene 的联动判断。这些与传输是 TCP 还是 UDP 无关，
   TCP 上一样做得到、也一样有价值。传输层那部分已经由准入层封在预算与速率之内（P0-2、P1-1 ~ P1-3）。
2. 「验票之前的应用层状态已有硬上界，预算 × 每个几 KB 只有几 MB」——上界只说明内存不是瓶颈，说不了正确性。会话表里混着没验签的连接，
   每个按会话遍历、计数的地方都得记得排除它们（`player_count` 就漏了）；发号器与会话表按攻击者的建连速率被驱动；握手期限与淘汰各要一份按
   `(session_id, 代次)` 核对的索引。把状态挡在票据之后，这几类判断整类消失，验签之前每条连接只剩一条几十字节的记录。
3. 「改动面大、回归风险高」——实际要改的只有建连、验签、断开、两个收包入口、准入与心跳的计数（gate），以及直连面的同几处（battle）。
   排空迁移、观战、路由 / 场景 lane、login 联动都只认会话，一行没改。风险由单测与契约测试兜住（见下面的测试）。

原来写的「重新考虑的条件」（§9.5 实测每条未验签会话超过 16KB，或 gate 改走 UDP / QUIC）不再需要：验签之前已经没有会话。

**已知局限**

- TCP 连接对象、两个 1KB 缓冲与内核 socket 仍在验签之前分配，由准入层封在预算与速率之内。
- 验签失败的连接回失败包之后有 100ms 的延迟强关，这期间记录还在表里、占着一个名额。承压淘汰跳过它（不截掉失败包），握手期限扫到它只摘记录。
- battle 的探测连接在授权验过之后就有 `DirectSession`，不在未认证池里，最多活 10 秒（探测期限）；同一份授权反复建连受全局速率闸约束（P0-2 已知局限）。

**执行步骤**（落码顺序，各步都在 main 上；命令与通过标准在 `docs/PROGRESS.md` 2026-11-26「gate 准入 P2-4 票据先行」及其后的补充条目）

1. 数据结构：`pre_auth_connection.h`（记录、上下文键、`PreAuthIncarnationOf`），`SessionManager` 加未验签表与 `ClientConnectionCount()`，
   `SessionInfo` 删 RAII 占位；core `client_liveness.h` 删握手检查点。
2. 准入模块：`OpenPreAuthConnection` / `OpenVerifiedSession` / `ForgetPreAuthConnection`，预算、淘汰、指标改读未验签表，发号挪进 `OpenVerifiedSession`。
3. 接线：建连、验签、断开、两个收包入口（`client_session_handler.cpp`、`client_heartbeat.cpp`），握手期限扫表，`main.cpp` 关源时一起关。
4. battle 直连面同样的四处：建连、握手 / 探测授权、断开、1 秒节拍扫握手期限；总量与停机排空按会话 + 未认证。
5. 单测与契约测试按新口径改写、补新用例（见下）；只读预检 `test_cpp_no_raw_pointer_member.py`。
6. 交 Gemini：契约测试 → 整解编译 → `routing_identity_test` / `rpc_controller_test` → Linux 容器里 §9.6 末尾三行 → robot 冒烟。

**测试**（未运行）

- `cpp/nodes/gate/tests/connection_admission_test.cpp` 的 `PreAuthConnectionLifecycle.*`（真实回环连接）：
  - `OpeningAConnectionCreatesNoSessionAndIssuesNoSessionId`：验签前不建会话、不发号，记录与上下文对得上；
  - `VerifyingIssuesTheSessionIdAndOpensTheSession`：验签成功才发号，会话沿用代次，记录摘掉，握手耗时进直方图；
  - `DisconnectingBeforeVerifyLeavesNoSession`：未验签断开只摘记录，不留会话；
  - `TicketInUseOpensNoSessionAndKeepsTheRecord`、`DevBypassOpensTheSessionAtConnect`、`IssuedIdsSkipIdsInUseAndTheReservedSentinel`
    （碰撞跳号与 `kInvalidSessionId` 回绕）、`CountersAreExportedAsPrometheusMetrics`、`EvictionClosesTheOldestUnverifiedConnection`、
    `EvictionPassesOverAConnectionThatIsAlreadyClosing`（已经在关的不占用淘汰）；
  - 同文件的 `ConnectionAdmission.*` 改按未验签表：总量按会话 + 未验签判，淘汰表头。
- `client_heartbeat_test.cpp`：握手期限按未验签表重写四条（到点关且摘记录、只关到期的表头、期限内验签才建会话、loop 卡过只推迟），
  `HeartbeatBeforeTokenVerifyClosesTheConnection` 改用未验签连接。
- `client_liveness_test.cpp`：检查点堆删掉握手检查点，对应三条用例移到上一条。
- `pre_auth_message_limit_test.cpp` 的 `GateVerdictFollowsThePreAuthTableAndTheSessionTable`。
- 契约：`gate_connection_alerts_contract.tests.ps1` 新增「票据先行」一条（建连不发号不建会话、校验全部通过之后才发号、未验签断开第一步就返回、
  握手期限扫表）；`battle_connection_alerts_contract.tests.ps1` 的未认证池一条按记录表改写。battle 直连面没有 C++ 单测（`BattleClientEdge` 要装到节点的
  TcpServer 上），行为验收见 §9.6 末尾两行。

---

## 7. 明确不推荐做的事

| 不要做 | 为什么 |
| --- | --- |
| **per-IP 硬并发上限** | CGNAT / 网吧 / 校园网 / 手游基站出口后面可能有几百上千真玩家（Cloudflare 数据：CGNAT IP 被限速的频率是非 CGNAT 的三倍）。要限就**限速率不限总量**，按 `/24`（IPv4）与 `/64`（IPv6，按 `/128` 等于没做——单主机在自己的 /64 里能生成 2^64 个源地址）聚合，默认关闭、告警后自动开启。有了票据先行之后，**per-账号并发才是正确的维度**。（2026-11-19：gate 按这一条做了按来源前缀限速，见 P2-2。） |
| **自适应 / 动态限流**（Vegas、Gradient2、AIMD、CoDel） | 三条前提 gate 一条都不满足：长连接寿命小时级（调低上限对已有连接零作用）、延迟信号被玩家行为噪声淹没、误判 → 拒真实玩家 → 重连风暴 → 看起来更过载 → 继续调低，**是正反馈自杀环**。硬上限 + 压测标定在工程上严格更优 |
| **`setThreadNum` 来「扛更多连接」** | accept 永远在 base loop 单线程（`TcpServer::newConnection` 第一行就是 `assertInLoopThread`），线程池只分摊已建立连接的读写。而 `tlsSessionManager` 是 `thread_local`——一开线程池，20000 上限**静默变成 20000×N**，`rejectedCount` 变成数据竞争，`SessionIdGenerator` 劈开会让两个玩家拿到同一个 session_id（**会话劫持形状的 bug**，不只是资源 bug）。`:455-460` 那段警告注释必须保留，并应升级成启动断言 |
| **`SO_REUSEPORT`** | 同上会劈开会话表；且滚动升级时监听 socket 一关，它队列里的半连接与未 accept 的子 socket **全被内核丢弃**；分流是纯哈希静态的，不看队列深度 |
| **`net.ipv4.tcp_tw_recycle = 1`** | **Linux 4.12 已删除**，且删除前会打死所有 NAT 后面的客户端。这条建议至今遍布调优博客，**错了两次** |
| **`net.ipv4.tcp_tw_reuse = 1`** 治 TIME_WAIT | 只影响**出方向** `connect()`，对服务端 accept-then-close 产生的入方向 TIME_WAIT **完全是 no-op** |
| **`tcp_abort_on_overflow = 1`** | 把突发变成 RST → 一个 RST 直接变成登录失败弹窗，而默认的丢包重传能让开服洪峰自愈。`man tcp(7)` 明确警告「can harm the clients of your server」。且开了之后攻击者立刻知道什么时候把你打满了 |
| **为「安全/省带宽」关掉 `net.ipv4.tcp_timestamps`** | Linux 把窗口缩放/SACK/ECN 编码进时间戳选项低位，关掉后 syncookie 路径建立的连接**彻底丢失窗口缩放和 SACK**（窗口钉死 64KB、丢包只能 Go-Back-N）。两条各自「标准」的加固项互相抵消 |
| **调大 `somaxconn` 来「扛过载」** | 更大的 accept 队列只是让更多客户端在黑洞里多卡一会儿再失败，backlog 越大过载时 connect 的 p99 越差。backlog 应按吸收**微突发**定。另外 ⚠️ `::listen(fd, SOMAXCONN)` 里的 `SOMAXCONN` 是 **glibc 头文件宏**（老版本=128），不是 sysctl 值，实际队列 = `min(编译期宏, net.core.somaxconn)`——必须在**构建镜像上**实测 |
| **为设 `net.core.somaxconn` 给 kubelet 加 `--allowed-unsafe-sysctls`** | 它在 k8s 的 unsafe 列表，要每个节点改 kubelet 启动参数——为一个不紧的约束换一个节点级的口子 |
| **tarpit / silent-drop** | 游戏客户端有自动重连，被吊住会表现为「连上了但没反应」直到 TCP 超时，把一次明确失败变成一次长时间伪连接。HAProxy 官方也警告不要对合法用户用 |
| **给被拒连接回一条 tip / 写一行日志** | 净放大。客户端侧的指数退避才是解决「玩家不知道为什么连不上」的地方 |
| **`connlimit`/`hashlimit` 而不管 conntrack** | 这两个 match 强制启用 conntrack，`nf_conntrack: table full` 时丢的是**所有人的包**，包括同节点其他 Pod 已建立的连接。在 iptables 模式 kube-proxy 的节点上，每条被拒连接的 TIME_WAIT 占 conntrack 条目 **120 秒**（是内核 TIME_WAIT 的两倍）。**你被打，顺手把邻居一起打掉** |
| **「前面挂个 L4 清洗就行了」** | 对 TCP 游戏流量，清洗设备做 SYN-proxy，会把每一次攻击都转换成**完成握手**的攻击——正是你的上限唯一挡不住的那一种；同时毁掉源 IP。**必要但绝不充分，而且它改变了威胁的形态** |
| **上了 L4 却仍把源站真实地址下发给客户端** | 前置的全部价值建立在「真实 IP 从不泄露」上。需要检查 AssignGate 链路下发的到底是什么地址 |
| **「改用 UDP/QUIC 就没有握手成本了」** | 没有 cookie/Retry 的 UDP 监听器是**反射放大器**；QUIC 的 Retry token 就是同一道准入控制题搬进用户态，实现还归你维护 |
| **「拒绝 N 次就封 IP」** | 把攻击者可控的 IP 写进持久封禁表 = 状态炸弹；CGNAT / 代理后面会封掉真玩家，甚至封掉 LB 自己 |

---

## 8. 正常洪峰 ≠ 攻击：两者需要的处置不同

这是最容易混为一谈、也最容易在生产上误伤的一处。

| | **开服 / 维护后重连风暴 / 跨天重登** | **攻击** |
| --- | --- | --- |
| 形状 | 高 λ（新建速率），**每条都会很快完成认证**，握手耗时分布正常 | 高 L（存量占用）**或** 高 λ 但**永不认证** |
| 关键观测量 | 未认证池**占用率低但周转极快** | 未认证池**占用率高且不周转** |
| 正确处置 | 排队 / 削峰 / 提高 accept 吞吐；**不能**靠拒绝 | 收割 + 淘汰 + 拒绝 |
| 会误伤的手段 | 速率闸阈值订低、per-IP、random early drop | — |

**推论**：`gate_unauthenticated_connections` 与 `gate_handshake_duration` 这两个指标不只是用来定阈值，
它们是**区分洪峰与攻击的唯一判据**。没有它们，任何自动处置都在赌。

**P0-2 的未验签预算怎么不误伤洪峰（2026-11-19）**：它的判据正是上表的「未认证池占用」，不是新建速率。
- 正常洪峰里池占用低：验签请求在建连后立刻到，最坏的冷启动全量重连估计也只到上限的 2.5%，早拒起点定在 5%，碰不到。
- 起点之上先淘汰、后早拒，而淘汰只换掉建连满 3 秒还没验签的连接：毫秒级握手的合法客户端不会被选中。
- 上表把 random early drop 列为会误伤的手段，指的是起点订在合法洪峰之下。这里只在「池过了起点、而且里面全是刚建的连接」时才按概率拒，
  那是只建连不验签的突发的形状。洪峰与攻击叠在一起时，赶上那几秒的合法客户端会被 RST，退避后重连。
- 复核看 P0-2 的「复核方法」：正常洪峰里 `gate_preauth_evicted_total` 与 `gate_rejected_total{reason=~"preauth_.*"}` 应为 0。

⚠️ **最坏 case 是冷启动 + 全量重连**：gate 重启后 0 连接，全服客户端同时重连，几秒内打满上限，
而这批连接**全部**需要做 HMAC token 校验，CPU 峰值远高于稳态。
**只测稳态满载会给出一个在真实故障恢复时必然失效的容量数。**

### 8.1 一次「只建连不验签」的洪水,各道闸按时间怎么接力(2026-11-26 复核时的推演)

各节分别讲了每道闸,这里把它们串起来,看攻击者最多能换到什么。按 gate 上限 2 万的缺省值:桶深 2 万、持续 200 条/秒,
早拒起点 1000、预算 2000,可淘汰年龄 3 秒,握手期限 10 秒。攻击者以远高于 200 条/秒的速度建连,一个字节都不发。

| 阶段 | 发生了什么 | 哪道闸在起作用 | 真玩家受什么影响 |
| --- | --- | --- | --- |
| 0. 进内核 | 一字不发的连接先在内核里等约 1 秒才交给 gate;连上就断的根本到不了 gate | `TCP_DEFER_ACCEPT`(P2-1) | 无 |
| 1. 池到起点之前 | 前 1000 条全部接纳,各占一个未验签名额、消耗一个速率名额 | 无(不承压) | 无 |
| 2. 起点到预算 | 池里全是刚建的连接,没有满 3 秒可以让位的:新连接按概率被 RST,概率随池占用线性升到 100% | 未验签预算的早拒(P0-2) | 这几秒里新来的玩家有一部分被 RST |
| 3. 到预算 | 池停在 2000 以下,新连接几乎全被 RST。被拒的不建任何对象,也不消耗速率名额 | 未验签预算(P0-2) | 新来的玩家进不来,**至多持续到最早那批连接满 3 秒** |
| 4. 满 3 秒之后 | 每来一条新连接(攻击的或真玩家的)就淘汰最老的一条。真玩家毫秒级验签,进池即出池 | LRU 淘汰(P0-2) | 新玩家恢复能进;攻击连接从活 10 秒变成活 3 秒左右 |
| 5. 桶深花完之后 | 攻击连接每进一条也要一个速率名额。2 万名额花完后只剩 200 条/秒,攻击者与真玩家抢同一个桶,谁来得多谁占得多 | 全局速率闸(P1-3) | 新玩家按到达占比被 RST,退避重连;`GateAcceptRateLimited` 报警 |
| 6. 按来源限速生效 | 开着按来源限速时,承压期间每个公网 /24 先放 200 条、之后 20 条/秒;攻击者要凑够十个以上的前缀才抢得动全局的桶 | 按来源限速(P2-2,缺省关闭) | 没开时停在第 5 阶段,要运维带 `GATE_SOURCE_RATE_PER_SECOND` 重新部署,或去上游处置 |

结论:
- **已登录的玩家全程不受影响**:未验签连接最多占预算(上限的 10%),挤不掉已验签的会话;被拒的连接不建对象,gate 的内存与 fd 不随洪水涨
  (在场的未验签连接至多 2000 条,按 §9.5 每条约 6KB,约 12MB)。
- **新登录的玩家最多被挡 3 秒**(第 2、3 阶段),之后靠淘汰进得来;再往后比的是速率名额,那是按来源限速要解决的。
- **攻击者换不到的**:占满全部槽位(预算封顶)、让 gate 为被拒的连接花内存(accept 处 RST)、把占位时间拖到 10 秒(承压时 3 秒让位)。
- **还剩下的口子**:第 5 阶段在按来源限速缺省关闭时要人工介入;反复的短突发能反复制造第 2、3 阶段(见 P0-2 已知局限)。

battle 直连同一个时序,数字换成上限 4096 的缺省:桶深 4096、100 条/秒,起点 500、预算 1000,按来源每个前缀 10 条/秒、桶深 100。

### 8.2 水平扩展:准入状态全在本进程,每台各管各的(2026-11-26 补记)

- **没有共享状态**:会话数、未验签池、速率桶、按来源的前缀表都是 gate / battle 进程里的内存,不读写 Redis,不跨实例协调。
  进程重启后桶是满的、池是空的,没有要恢复或要对账的东西。
- **加台数就是加容量**:每多一台 gate,全区可接纳的会话数、新建连接速率、未验签预算各多一份,不用重新分片、不用迁移。
  把玩家摊到各台上的是 login 的 `AssignGate`(只挑低于水位的 gate,票据绑定 `gate_node_id`),不是准入这一层。
- **为什么不把计数放到 Redis 里做全区统一**:
  - accept 处的判定必须是本进程 O(1)、不做网络往返。每条连接问一次 Redis,洪水就原样变成 Redis 的负载,
    等于替攻击者把流量放大到共享组件上。
  - 多了一个依赖就多一个故障面:Redis 慢或不可达时只能放行(fail-open),恰好在最需要它的时候失效。
  - 各台保护的是自己的资源(fd、内存、单线程 loop),本来就该按本台的量来判,不需要全区一致的计数。
- **由此带来的限制**:按来源限速是每台各算各的。一个来源前缀把连接打散到 N 台 gate,拿到的是 N 份额度。
  要跨实例限制同一个来源,做在上游:L4 负载均衡、云清洗,小游戏 WebSocket 走的边缘 nginx(`-WsEdgeSourceRatePerSecond`,按 /24 `limit_req`)。
  未认证连接没有票据,可以直连任意一台 gate 的地址,所以全区能被占住的未验签名额是「每台预算 × 台数」;每台自己的上限不变。
- **调参不靠改代码**:14 个阈值由部署参数 `-ConnectionAdmissionEnv` 按角色下发(P2-2「部署接线」),同一角色的所有副本拿到同一组值。

---

## 9. 验收与压测

### 9.1 先分清证据在哪一层（整份验收的核心）

内核计数器（`TcpExtListenOverflows` / `ListenDrops` / `SyncookiesSent` / `TCPReqQFullDoCookies`）
反映的是 **L4 洪水打没打进来、accept 有没有跟上**，
**不反映** `GateMaxConnections` 在不在起作用——后者放行了握手、`accept()` 照样返回，
只是随后 forceClose。**盯错指标会得出「限连没用」的假结论。**

### 9.2 命令

```bash
# 内核:accept/SYN 队列
nstat -az | grep -Ei 'ListenOverflows|ListenDrops|SyncookiesSent|TCPReqQFullDoCookies'
ss -lnti 'sport = :18000'   # LISTEN 行:Recv-Q=当前 accept 队列长度, Send-Q=生效的 backlog
grep -r SOMAXCONN /usr/include/   # 在构建镜像上实测编译期宏

# 进程
cat /proc/1/limits                 # 唯一可信的 nofile 验证
ls /proc/1/fd | wc -l
cat /sys/fs/cgroup/memory.current
ss -s                              # TIME_WAIT 计数
conntrack -C; cat /proc/sys/net/netfilter/nf_conntrack_max
```

> **2026-10-18 订正**:K8s 上 gate / scene 的启动命令是 `/bin/sh -lc "... && ./gate"`,不是 `exec`,PID 1 可能是 `sh`,
> 读 `/proc/1/limits` 会读到 sh 的限值、误判。一律按进程名找 pid 再读:
> `for p in /proc/[0-9]*; do n=$(cat $p/comm 2>/dev/null); case "$n" in gate|scene|battle) echo $n; grep "Max open files" $p/limits;; esac; done`。
> 进程启动行 `[open_file_limit] ... soft=... hard=...`(stdout,`kubectl logs` 可见)是主证据,/proc 读数作辅证。`ls /proc/1/fd` 同理要换成对应 pid。

### 9.3 复现

- **空连接洪水（最贴合本威胁）**：python asyncio 裸 `open_connection` 循环，建完就挂着不发包。
  ⚠️ **不要**直接用 `robot/` + `robot_stress.ps1`：它们过完整登录 + token 校验，
  连接是**已认证**的，测不到真正的威胁，且 50ms stagger 的速率远不够洪水量级。要旁路写裸 dial 循环。
- **SYN flood**：`hping3`，需 root/`CAP_NET_RAW`，⚠️ **必须在 network namespace(veth 对) 里做**——
  `--rand-source` 的伪造洪水会溢出到真实网络和上游设备。
- ⚠️ **不要在 Windows 本机跑真规模**：asyncio 无 `SO_REUSEADDR`、源端口 ~64K 上限，
  单机打不满 2 万还会误报端口耗尽。真规模实验放 Linux。

### 9.4 判据

攻击进行中：**已登录玩家 p99 延迟不变**、**新玩家登录成功率 > 阈值**、**进程 RSS 不涨**。
（注意第二条——这正是纯数量上限今天做不到的那一条。）

### 9.5 一条未认证连接的真实内存必须**实测**

⚠️ 不要用 muduo 的 2MB 高水位常量或 Buffer 的 1KB 初始值去估：前者是「越过就断」的**触发器**
不是分配上限（往 `outputBuffer_` 追加是无界的），后者漏算了 socket/对象/内核结构。
**建 N 条空连接，量 RSS 差。** 估算量级供对照：用户态约 3.2KB（其中两个各 1KB 的 Buffer 占 65%，
而一条从不发数据的连接永远用不到它们）+ 内核态约 3KB ≈ **每条 6KB**。
2026-11-26 票据先行（P2-4）之后，未验签连接在应用层只多一条未验签记录（一个树节点，几十字节），这个估算本来也没算会话。
实测时分两组：建 N 条空连接、建 N 条并验签，两组 RSS 之差就是 N 个会话的开销。

⚠️ 定容时 `GateMaxConnections` 与每连接高水位是**相乘的**：20000 × 2MB = 40GB 理论最坏
output buffer。单独看每个都合理，乘起来超过任何合理预算。
内核侧排队数据的最坏值（对端不读 / 本端卡住）由 P1-5 的 safe sysctl 封到每连接收、发各 512KB（2026-11-26），cgroup v2 下算进 Pod 内存；
定 memory limit 时在用户态高水位之外每连接再加这 1MB。

### 9.6 P1-1 ~ P1-4 与 P0-2 未验签预算的验收（2026-11-12 补，2026-11-19 补 P0-2）

单测与契约测试的命令在 `docs/PROGRESS.md` 2026-11-12「gate 连接准入 P1-1 ~ P1-4」、2026-11-19「gate 未验签连接预算」与
2026-11-19「未验签预算收尾」三个条目里。下面是要在 Linux 容器里看的行为
（本机 Windows 只能验单测；`ss`、TIME_WAIT 计数都是 Linux 上的）。

准备：一台 gate，`GateMaxConnections` 调小（例如 50），`MMORPG_METRICS_PORT=9400`，按 §9.3 写一个只建连不发包的裸 dial 循环。

| 要证明的事 | 做法 | 通过标准 |
| --- | --- | --- |
| 满员的连接在 accept 处被拒 | 建 50 条不发包的连接占满，再建 20 条 | 后 20 条的客户端读到 `ECONNRESET`；`gate_rejected_total{reason="capacity"}` 增加 20；`gate_connections_current` 停在 50 |
| 拒绝不留 TIME_WAIT | 满员期间每秒建 100 条、持续 30 秒，前后各取一次 `ss -s` | TIME_WAIT 计数没有随被拒数上涨（改动前应上涨约「60 × 拒绝速率」，可用旧镜像对照） |
| 被拒连接不建对象 | 同上期间看 gate 的 RSS 与 `process_open_fds` | 两者都不随被拒数上涨 |
| 握手死线收割 + 未验签连接数 | 建 50 条不发包的连接，等 12 秒 | `gate_unauthenticated_connections` 先到 50、约 10 秒后回到 0；`gate_preauth_reaped_total` 增加 50 |
| 速率闸 | `GATE_ACCEPT_RATE_PER_SECOND=10`、`GATE_ACCEPT_BURST=20` 启动，上限调回 20000，一次建 100 条 | 立刻接纳约 20 条（建连本身花的时间里会多放行一两条），其余 RST；`gate_rejected_total{reason="accept_rate"}` 增加约 80；之后每秒能再进约 10 条 |
| 速率闸参数写错拒启 | `GATE_ACCEPT_RATE_PER_SECOND=0` 启动 | 进程退出，stderr 最后一行含 `Refusing to start: GATE_ACCEPT_RATE_PER_SECOND must be an integer` |
| 正常登录不受影响 | 缺省参数下跑一轮 robot 登录冒烟 | 全部登录成功；`gate_rejected_total` 各 reason 都是 0；`gate_handshake_duration_ms_count` 等于登录的 robot 数 |
| 关源 | 给 gate 发 SIGTERM，期间继续建连 | 新连接读到 `ECONNRESET`；`gate_rejected_total{reason="shutting_down"}` 增加（进程退出前抓得到的话） |

上面各行的上限是 50：P0-2 的早拒起点 500 高于它，未验签预算不起作用，结果与 P0-2 落码前相同，`gate_preauth_*` 都不动。

**P0-2 的未验签预算（2026-11-19 补）**：`GateMaxConnections` 用缺省 20000（早拒起点 1000、预算 2000，启动日志
`Client connection admission ENFORCED at accept, ...` 那一行带 `preauth_early_drop_start=1000 preauth_budget=2000`），速率闸用缺省（桶深 20000，不会先拦）。

| 要证明的事 | 做法 | 通过标准 |
| --- | --- | --- |
| 不承压时不起作用 | 建 900 条不发包的连接 | 全部接纳；`gate_unauthenticated_connections` 到 900；`gate_preauth_evicted_total` 与 `gate_rejected_total{reason=~"preauth_.*"}` 都不动；约 10 秒后被握手期限收割 |
| 承压时最老的先让位 | 1 秒内建 1000 条不发包的连接，等 4 秒，再 1 秒内建 200 条 | 后 200 条全部接纳；`gate_preauth_evicted_total` 增加约 200；最早建的约 200 条在第 4~5 秒被关（客户端读到 EOF，这是建出来的连接被关，走 FIN 不是 RST）；`gate_unauthenticated_connections` 停在 1000 上下；`preauth_*` 拒绝不动 |
| 全是刚建的连接时按概率拒 | 1 秒内建 3000 条不发包的连接 | 前 1000 条全部接纳，之后被拒的读到 `ECONNRESET`；`gate_unauthenticated_connections` 停在 2000 以下（按公式约 1860）；被拒的几乎都记在 `preauth_early_drop`；`gate_rejected_total{reason="accept_rate"}` 不动（被预算拒掉的不消耗速率名额） |
| 已验签的会话不受影响 | 上面两种流量期间跑 robot 登录冒烟 | 已登录的 robot 不掉线；「承压时最老的先让位」期间新登录全部成功；「全是刚建的连接」那几秒里新登录可能被 RST，退避重连后成功 |
| 覆盖变量生效、写错拒启 | `GATE_PREAUTH_BUDGET=4000` 启动；再用 `GATE_PREAUTH_EARLY_DROP_START=5000` 启动 | 第一次启动日志带 `preauth_early_drop_start=2000 preauth_budget=4000`；第二次进程退出，stderr 最后一行含 `Refusing to start: GATE_PREAUTH_EARLY_DROP_START=5000 must not exceed the budget` |
| loop 卡顿时不淘汰 | 池到起点之后给 gate 发 `SIGSTOP`，5 秒后 `SIGCONT`，紧接着建 50 条 | 恢复后的头一两秒 `gate_preauth_evicted_total` 不涨、新连接按早拒 / 预算处置；之后恢复淘汰 |
| 按来源限速缺省关闭 | 不设 `GATE_SOURCE_RATE_PER_SECOND`，从同一个 IP 在 1 秒内建 1500 条不发包的连接 | `gate_source_rate_limit_per_second` 为 0；`gate_rejected_total{reason="source_rate"}` 不动（拒绝都记在 `preauth_*`） |
| 按来源限速只在承压时生效 | `GATE_SOURCE_RATE_PER_SECOND=20` 启动。先从 A 网段（一个 /24）建 300 条不发包的连接（不承压）；再从 B 网段建 1000 条把池推到起点之后；接着从 A 再建 300 条、从 C 网段建 50 条 | 不承压时 A 的 300 条全部接纳；承压后 A 先进约 200 条（桶深）、之后约 20 条/秒，其余读到 `ECONNRESET`、记在 `source_rate`；C 的 50 条全部接纳；`gate_source_rate_active` 为 1 |
| 验签前只收小帧（G10，2026-11-26 补） | 建一条连接，不验签，先发一个长度头声明 8192 字节的帧，再慢慢补字节 | 发出长度头后连接立刻被关（读到 EOF 或 `ECONNRESET`），gate 不等后面的字节；`codec` 的采样 ERROR 行 `reason=kInvalidLength`。同样的帧在验签之后发，连接不被关（之后按业务上限处理） |
| 已验签连接重发验签（§5 第 5 条，2026-11-26 补） | 正常验签成功后，在同一条连接上再连发验签请求 | 不再收到应答；连发到 `GATE_ILLEGAL_PACKET_THRESHOLD` 条时连接被关，日志有 `repeated token verify` |
| `TCP_DEFER_ACCEPT`（P2-1，2026-11-26 补） | 前后各取一次 `nstat -az TcpExtTCPDeferAcceptDrop`；裸 dial 循环建 100 条连上就断的连接，再建 20 条连上后一直不发包的连接，最后跑一轮 robot 登录 | 连上就断的 100 条不出现在 `gate_accepted_total` 里（内核里就结束了）；不发包的 20 条约 1 秒后才计入 `gate_accepted_total`，10 秒后被握手期限关掉；计数器 `TcpExtTCPDeferAcceptDrop` 增加；robot 全部登录成功，握手耗时分布与开启前一致 |
| Pod 级 safe sysctl（P1-5，2026-11-26 补；要在集群里看） | kind 上 `zone-up` / `infra-up` 之后，对 gate、battle、scene 各一个 Pod 执行 `kubectl exec <pod> -c <容器> -- cat /proc/sys/net/ipv4/tcp_keepalive_time /proc/sys/net/ipv4/tcp_keepalive_intvl /proc/sys/net/ipv4/tcp_keepalive_probes /proc/sys/net/ipv4/tcp_rmem /proc/sys/net/ipv4/tcp_wmem`；再在 gate Pod 里对一条已登录连接看 `ss -tno`（运行时镜像没有 iproute2，用 `kubectl debug <pod> -it --target=gate --image=<带 ss 的镜像>` 挂临时容器，它与 gate 共用网络命名空间） | gate、battle 读到 `120`、`10`、`6`、`4096 131072 524288`、`4096 16384 524288`；scene 读到内核缺省；`kubectl get events` 里没有 `SysctlForbidden`；`ss -tno` 那条连接带 `timer:(keepalive,…)`，剩余时间不超过 2 分钟（内核缺省时约 2 小时） |
| 票据先行：验签前不建会话（P2-4，2026-11-26 补） | 缺省参数，建 500 条不发包的连接，10 秒内看指标与 etcd 里这台 gate 的 NodeInfo | `gate_unauthenticated_connections` 与 `gate_connections_current` 都到 500；etcd 上报的 `player_count` 不涨（只数会话）；login 日志里没有这些连接的 `Disconnect`；约 10 秒后被握手期限收割，两个 gauge 回到原值，`gate_preauth_reaped_total` 增加 500 |
| 票据先行：验签成功才发号（P2-4，2026-11-26 补） | 同时跑一轮 robot 登录冒烟 | 全部登录成功；`gate_handshake_duration_ms_count` 等于登录的 robot 数；`player_count` 涨的正好是登录成功的 robot 数；拿同一张票再开第二条连接验签，读到 `token already in use` 后被关，`gate_connections_current` 只多一条 |
| battle 直连票据先行（P2-4，2026-11-26 补） | 对一台 battle 建 200 条不发包的直连，再跑一轮带战斗的 robot 冒烟 | `battle_unauthenticated_connections` 到 200、约 10 秒后被 1 秒节拍收割回 0，`battle_preauth_reaped_total` 增加 200；战斗直连握手、打完一局都正常；有探测计划时 match 的网络探测照常拿到 RTT |

判据仍是 §9.4 那三条：攻击进行中已登录玩家的延迟不变、新玩家登录成功率高于阈值、进程 RSS 不涨。

### 9.7 准入阈值的校准(2026-11-20 补;一轮都还没跑)

现在 gate 与 battle 准入的缺省值全是推导出来的(P0-2、P1-3、P2-2 各节),没有压测数据。下面这组跑完之前,复盘里不要写「准入阈值合适」。
跑完按结论改 `accept_admission.h` 里的推导常数并改写对应各节;`-ConnectionAdmissionEnv` 只给压测与应急用,不靠它常驻。

**工具**:
- 合法洪峰:`robot/` + `robot_stress.ps1`(走完整登录,每条连接都会验签)。
- 未验签连接:`tools/scripts/preauth_flood.py`(2026-11-20 起)。它只建连不发包,报告每条连接是被 RST 拒(`reset`)、被 FIN 关(`closed`,收割或淘汰)
  还是一直挂着(`held`),以及关掉时距建连多少毫秒。真规模只在 Linux 上跑(先调高 `ulimit -n`),本机只跑 `--self-test`(§9.3)。
- 采集与复盘:`stress_snap.ps1 -CppMetricsBasePort`(本机)或 `-CppEndpoints`(K8s 上 port-forward gate / battle 的 9400 之后手传),
  复盘只读 `stress_summarize.ps1` 的 N2 表(AGENTS.md §6.1),每一轮按 AGENTS.md §6.2 的前后流程来。
- 阈值怎么改:部署带 `k8s_deploy.ps1 -ConnectionAdmissionEnv <名字>=<值>,...`(P2-2 末尾「部署接线」)。

**要回答的问题**(列名是 N2 的;计数看相邻两个快照之差。「改动判据」一列是建议,没有先例,第一轮跑完可以改):

| 阈值(上限 2 万时的缺省) | 推导依据 | 怎么量 | 改动判据 |
| --- | --- | --- | --- |
| 可淘汰年龄 3000 ms | 远大于正常握手耗时 | 合法洪峰:让上限八成的 robot 以最快速度一起重连(模拟 gate 重启后全体重连),看 `hs_p99`;login / data_service 加压时再测一次 | `hs_p99` 超过 1000 ms:承压时淘汰会关掉正在验签的真玩家,把年龄调到 `hs_p99` 的 3 倍以上(仍须小于 10 秒握手期限) |
| 早拒起点 1000、预算 2000 | 预算 = 缺省持续速率 × 握手期限,起点取一半 | 同一次合法洪峰里 `unauth` 的峰值 | 峰值超过起点的一半:正常重连就会进承压,`pre_ed` 会拒真玩家;按「峰值 × 2」抬起点,预算跟着抬 |
| 新建速率 200 条/秒、桶深 2 万 | 桶深 = 上限,一次整台重连全放行;之后按上限 1%/秒 | 合法洪峰结束 30 秒内再来一次(连续两次全量掉线),看 `rate` 列与 robot 全部登上的用时 | 第二次超过 100 秒才全部登上:调高持续速率 |
| 未验签预算的防护效果 | 攻击连接占不满会话 | 合法洪峰进行中,另一台机器用 `preauth_flood.py --rate 2000` 打 60 秒 | 下面的「每一轮的判据」任一条不满足:看 N2 的拒绝原因与 `evict` / `reap`,找出哪一道闸没起作用 |
| 按来源限速 20 条/秒、桶深 200(缺省关闭) | 全局缺省速率的 1/10;一个 /24 稳态最多占预算一成 | 设 `GATE_SOURCE_RATE_PER_SECOND=20`;同一台集群外压测机(同一个 /24,模拟网吧 / CGNAT 出口)起 300 个 robot 一起登录,另一段地址打洪水把池推过起点 | 那 300 个 robot 超过 60 秒才全部登上:推荐值偏小。集群内或私网来源不按来源限速(P2-2),这一行只能在 external 入口 + `externalTrafficPolicy: Local` 上量 |
| battle 直连(上限 4096:起点 500、预算 1000、速率 100 条/秒) | 同一份推导 | `match-stress` 时看 battle 行的 `rate`(网络探测也建直连);再对一台 battle 打 `preauth_flood.py` | 探测打出 `rate` 拒绝:按运维手册 §3.3 的式子调 `BATTLE_ACCEPT_RATE_PER_SECOND`;洪水期间对局握手失败:同上面预算一行 |

**每一轮的判据**(§9.4):洪水进行中已登录玩家的 p99 延迟不变;新玩家登录成功率与同一轮不打洪水的基线相比不明显下降
(第一轮先记下两者的差,阈值请负责人按它定);gate / battle 的 RSS 不随洪水上涨。

**结论写哪里**:复盘按 AGENTS.md §6 写进 `docs/stress/stress-<轮次>-*.md`,N2 表原样贴,与上一轮对比。改了常数的,同步改本文件对应各节的推导、
运维手册 §3.2 / §3.3 的缺省值表,以及 `accept_admission_test.cpp` 里钉缺省值的用例。

---

## 10. 调研方法与证据分级

本文由 9 个并行调研 agent 的产出合成（3 个一手代码测绘：muduo 源码 / gate 会话链路 / 部署暴露面；
6 个业界调研：内核 L4 / 主流服务端 / 游戏网关 / 过载理论 / 反面挑刺 / 验收方法），
原始结构化产出保留在会话 scratchpad 的 `research/*.json`。

**agent 之间出现过两处直接冲突，均已由我逐条读码裁决**：

| 冲突 | 裁决 | 依据 |
| --- | --- | --- |
| gate 是服务端先说话 vs 客户端先说话 | **客户端先说话** | `HandleConnectionEstablished`（`:439-579`）全程零 `send`；我自己读了 `:544-580` 确认 |
| 「停止 accept」是不是业界主流 | **按判据分工，且本仓不该做**（§2） | memcached 同时实现两条路线且后加 `maxconns_fast`；nginx 的 `ngx_accept_disabled` 自 1.11.3 起是死代码 |

**我亲自核实过的**（可直接引用）：`Logging.h:20-29` 的 `INFO==2`；
`node.cpp:1092-1098` 的直接 `static_cast`；`base_deploy_config.yaml:25` 注释错误；
`TcpServer.cc:80/:109` 的无条件 `LOG_INFO`；`Acceptor.cc` handleRead 全文与 EMFILE 分支；
`k8s_deploy.ps1` 的 gate 清单生成器与 `:363-369` 的暴露警告；
`HandleConnectionEstablished` 零 `send`。

**⚠️ 仍标注为「model-knowledge（未联网核实）」、落码前需复核的关键论断**：

1. `TCP_TIMEWAIT_LEN = 60s` 不可 sysctl 调。
2. 内核侧 per-socket 内存开销约 3KB（§9.5 要求实测，不要引用这个数）。
3. kube-proxy 在 `externalTrafficPolicy: Cluster` 下 SNAT 源 IP（G9 的整条推论依赖它）。
4. glibc 现代版本 `SOMAXCONN = 4096`（§7 已要求在构建镜像上实测）。
5. nginx `client_header_timeout` / HAProxy `timeout http-request` / gRPC `MAX_CONNECTION_AGE` 的确切语义。
6. `nf_conntrack_max` 默认值算法在 5.15 前后不同（照抄老文档可能差 4 倍）。
7. Cloudflare 关于 CGNAT IP 被限速频率的具体倍数。

**未做的事**：没有跑过任何真实压测；本文所有容量与开销数字都是静态推算，
按 §9 的口径实测之前不能写进部署配置。
