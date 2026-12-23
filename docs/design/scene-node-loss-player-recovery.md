# 场景进程没了，上面的玩家怎么自动回来

> 状态：2026-12-22 写完，C++ 网关、客户端与演练脚本都已改，**未编译、未运行，待 Gemini 验证**（第 8 节）。Java 版网关早就会关掉这类连接，见第 7 节。
> 关联：旧登记多久消失见 [cross-zone-scene-travel.md](cross-zone-scene-travel.md) §11.9（同机撤销、60 秒租约）与 §11.10（Agones）；为什么要等 20 秒见 [scene-owner-reentry-barrier.md](scene-owner-reentry-barrier.md)；login 替玩家等 25 秒见 [location-release-binding.md](location-release-binding.md) §19.9；换 etcd 连接见 [grpc-muduo-transport.md](grpc-muduo-transport.md) §13.10；起因见[事故报告](../ops/incident-local-restart-enter-scene-reentry-barrier-2026-12-09.md)。

## 1. 需求分析

场景进程崩溃、被杀、整机断电，或者它在注册中心的登记没了，当时在它上面的玩家要能自己回到游戏里，不用退出重进，并且知道正在发生什么。

改之前做不到。前几轮修的都是「重新登录的人多久能进去」，漏了「没有重新登录的人」：

| 环节 | 改之前 |
|---|---|
| gate | 注册中心删掉这个节点时，只把会话的 scene 指向置空（`OnNodeRemoveEventHandler`）。连接还在，心跳还通 |
| 别处 | 改派只由进场请求触发。scene_manager 判死之后只改自己的记录，不主动给玩家补路由 |
| 玩家 | 画面停住，每个操作都回 1003「服务不可用」，直到自己退出重进 |

验收标准：同机崩溃后约 25～32 秒自动回到场景；整机没了约 80～90 秒；期间屏幕上一直有「正在重连」；不丢已提交的存档，不出现两个节点同时持有一个玩家。

## 2. 设计分析

三段，每段只做自己本来就负责的事：

1. **gate 关掉没有去处的连接。** 节点被删时把绑在它上面的会话登记下来，3 秒后还没有新去处就推 1003、关连接（`cpp/nodes/gate/handler/event/scene_node_loss.h`）。
2. **客户端走现成的断线重连。** 重新分配 gate、用已有令牌登录、沿用原角色进场（`GameClient.Reconnect.cs`）。
3. **login 与 scene_manager 走现成的进场链路。** 再入屏障没过时 login 在服务端替玩家等（最多 25 秒），过了就接管、进场。

同一台机器上还有别的 C++ 节点时，一次场景进程崩溃的时间线：

| 时刻 | 发生什么 |
|---|---|
| T0 | 场景进程没了 |
| T0+3～9 秒 | 同机的 C++ 节点认出它停止续约、端口没人监听，撤掉登记（§11.9）。gate 收到删除，登记会话；scene_manager 写 `death_at`，20 秒屏障从这里起算 |
| 再过 3 秒 | gate 关连接，客户端开始重连，提示条显示「正在重连」 |
| 再过 1～2 秒 | 客户端连上新 gate、登录，进场请求在 login 里等屏障 |
| T0+23～29 秒 | 屏障过了，接管、加载存档 |
| T0+25～32 秒 | 玩家回到场景 |

整台机器没了时没有别人替它撤登记，要等租约过期：最多 60 秒，再加 20 秒屏障，约 80～90 秒。这段时间玩家同样不用动手：连接在第 60 秒左右关掉，login 的 25 秒盖得住剩下的屏障。

### 2.1 gate：哪些会话算没有去处

`IsStranded` 四条同时成立：`sceneId` 不为 0（人还算在场景里）、没有绑场景节点、没有进场欠账（没有新路由在转发）、没有让客户端换 gate。后两种各有自己的收尾，不归这里关。

- **为什么等 3 秒。** 场景服计划停机时先把人搬走再注销，改派路由走 Kafka，可能比注册中心的删除晚到一点。取值与 `kSceneEntryNodeDiscoveryBudget` 相同，等的是同样两条通道对齐。
- **队列里不放连接。** 只记会话号与会话代次。期间断开、会话号被复用，到期核对不上就丢掉。
- **推 1003，不踢线。** 客户端收到踢线（34）不自动重连，那是顶号用的。1003 正是这几秒里每个操作收到的那个码。
- **每 250 毫秒扫一次。** 搭在进场补发原有的定时器上，不加新定时器，也不加线程。
- 计数 `scene_lost_closed`，每个会话一条 WARN（`[SceneEntry] scene node is gone and no new route arrived, …`）：这是玩家被断开的唯一服务端证据。

### 2.2 同一轮里又注册回来的节点

场景节点丢了注册又马上补上时，删除与写入可能分在两次应答里、落在同一轮事件循环。原来的次序是：删除排进下一步，写入时看到节点实体还在、没有另建，下一步再把它拆掉，结果清单里有它、连接却没有，要等最长约 60 秒的兜底全量读取。`Node::ExecuteNodeRemoval` 现在真正拆之前再看一眼清单，同一个进程已经回来就保留连接。

### 2.3 客户端

- **20 秒期限只管「连上一个新 gate」。** 原来管到进场结束，而场景崩溃后要等的屏障就有 20 秒，每次都会在快要进去的时候放弃。连上 gate 之后改由登录、进场各自原有的超时管（进场推送最多等 60 秒，login 自己 25 秒必有答复）。
- **提示条每 2 秒续一次。** 游戏内没有界面接 `Status()`，只有选服界面在听；原来重连期间屏幕上什么都没有。
- 顺带改：防沉迷「还能玩 N 分钟」的提醒走的也是 `Status()`，游戏里的玩家看不到，改成同一个提示条。

## 3. 思想分析：为什么是「断开重连」

**让最少的地方知道「场景没了」。** 归属、屏障、存档写权只由 scene_manager 与 TiDB 裁决，gate 不参与。gate 只知道一件事：这个会话没有去处。它能做的最简单、也最不会错的事就是断开，让玩家走那条每天都在跑、每个环节都有人兜底的登录链路。为这种少见的情形另造一条「不断线换场景」的路，平时没人走，出错时没人知道。

**可水平扩展。** 每个 gate 只处理自己手里的会话，不读写共享状态，不用选主。开销等于那台场景服上、又恰好在这个 gate 上的人数。重连的人散到各个 gate 与 login 副本，由现有的选网关与登录排队承接。

**一致性不靠这里。** gate 关错了（例如节点其实还活着，只是丢了注册），后果是玩家重连一次：旧进程还在续持有者租约时 scene_manager 不接管；它已经重新注册时，玩家按「同一落点重连」回到原节点，复用内存里的实体。没有一条路会丢已提交的存档。

## 4. 没有采用的做法

| 做法 | 原因 |
|---|---|
| gate 或 scene_manager 替玩家发起进场，不断连接 | 进场要带登录会话、资格与版本，都在 login 手里；gate 重放旧请求等于绕过 login 的核对。还要给客户端新增「服务端换了你的场景」的处理 |
| 节点重新注册时把会话绑回去、重发上一次的路由 | 只对「丢了注册又回来」有用，进程真没了时没用；重发旧路由的代次可能已经过期 |
| 场景的 TCP 连接一断就关玩家 | 网络抖一下、gate 与场景之间重连一次就会断开所有人。注册中心的删除才是全集群一致的判据 |
| 推踢线（34）或进场失败（3023） | 客户端都不自动重连：前者当成顶号，后者回选角 |
| 不等，当场就关 | 计划停机时改派路由可能晚到，会把正在平滑搬走的人断掉 |
| 把客户端 20 秒总期限整体加长 | 没有 gate 可连时要让玩家早点回到选服，不该跟着变长 |
| 把关连接错开几十秒 | 晚关的人白等。客户端重试已有退避与抖动，登录有排队 |
| login 对「没有可用节点」也重试 | 这个码也表示整个 zone 没有场景服，等多久没有依据 |
| 全部 `Status()` 都改成提示条 | 里面有选服界面专用的流程文字，在游戏里弹出来是干扰 |
| 登记没了但连接还通，就继续转发（Envoy 对上游的做法） | 见 5.2 |

## 5. 漏洞分析

### 5.1 逐种情形

| 情形 | 结果 |
|---|---|
| 3 秒内连着丢两台场景服（刚改派过去那台又没了） | 队列里有两条，按第一条的期限关；早关几秒，结果一样 |
| 首次登录、进场路由刚到，场景进程就没了 | 有欠账的走 3023；没有欠账的由这里关，客户端的首登流程立刻得到「连接断开」，不用等满 60 秒 |
| 玩家正在回合制战斗里 | 战斗在战斗服上照常进行，直连不经过场景服。回到场景后按「有进行中的战斗」续上（`BattleLink.HandleReconnectHint`） |
| 玩家在选角界面（`sceneId` 为 0） | 不关 |
| 只有一个场景节点（本机开发） | 场景服没重启完之前没有可用节点，自动重连以 3023 结束，等场景起来后手动再进一次 |
| scene_manager 也没了 | 进场失败，回选服界面 |
| gate 和场景在同一台机器上，整机没了 | 连接直接断，客户端换别的 gate 重登。这时旧登记最多还要挂 60 秒，login 等 25 秒后回 3023，过一会儿手动再进。它发生在租约过期之前，没有更早的可靠证据 |
| 大批场景节点同时与 etcd 失联超过一个租约 | 它们的玩家全部重连一次。etcd 整个不可用不会走到这里：没有服务端就没有过期，也没有删除 |
| 连着的那个 etcd 成员坏了 | 节点 10 秒没有续约应答就换一条连接，两次之内回到健康成员，不丢登记（§13.10） |

### 5.2 只与 etcd 失联的节点：旧文档里有一句不对

[scene-owner-reentry-barrier.md](scene-owner-reentry-barrier.md) §3.4 写过「玩家留在原节点接着玩」。前半句对：持有者租约在，scene_manager 不接管，进度不丢。后半句不对：登记一过期，所有 gate 都会收到删除、断开与那台节点的连接，玩家的操作到不了它。实际是玩家被断开、重连，被 17 / 18 暂拒，直到那个进程重新注册或退出。两处文字已改。

要让它成真，得让 gate 在登记消失之后继续用还通着的连接，像 Envoy 那样「发现里没了、但还健康就留着」。没有做：

- 会话按节点号绑定。登记过期后，节点号会发给新进程，同号两个进程时 gate 分不清该转给谁，要把整条转发改成按实例号寻址。
- 只有「单边与 etcd 断开超过 60 秒、其余网络都正常」才用得上。换连接补上之后，etcd 自己的故障已经不会造成这种情形。
- 真发生时有告警 `SceneManagerHolderAliveButUnregistered`，进度不丢。

### 5.3 不变的约束

不加 proto 字段、tip 码、配置项和线程。C++ 异步回调只捕获值与 `weak_ptr`。日志带 `player_id`，指标不带。

## 6. 步骤分析与改动清单

| 步骤 | 文件 |
|---|---|
| 判定与排队（纯逻辑，可单测） | `cpp/nodes/gate/handler/event/scene_node_loss.h` |
| 关连接、计数、日志 | `cpp/nodes/gate/handler/event/scene_entry_dispatch.{h,cpp}` |
| 节点被删时登记 | `cpp/nodes/gate/handler/rpc/client_session_handler.cpp` |
| 同一轮里又注册回来的保留连接 | `cpp/libs/engine/core/node/system/node/node.cpp` |
| 单测 `SceneNodeLoss*` 三条 | `cpp/tests/routing_identity_test/routing_identity_test.cpp` |
| 客户端期限与提示条、单测 | `mmorpg-client` 的 `GameClient.Reconnect.cs`、`GameClient.AntiAddiction.cs`、`GameClientReconnectTests.cs`、`AntiAddictionTests.cs` |
| 演练判定认得「gate 主动关掉」这条路 | `tools/scripts/fault_drill_scene_restart.ps1`、`tools/scripts/lib/fault_drill_common.ps1`、`tools/scripts/tests/fault_drill_judgement.tests.ps1` |

## 7. Java 版

- 网关已经有：场景链路断开时直接关掉绑在上面的会话（`ClientDispatcher`），没有 3 秒宽限，计划停机时改派路由晚到就会多断一次。补宽限登记在 Java 仓 `PARITY.md`。
- 客户端两版共用，这次的改动对 Java 服同样有效。

## 8. 执行步骤（交 Gemini）

1. 编译 gate、scene、battle 与 `routing_identity_test`、`cross_zone_test`，跑 `SceneNodeLoss*` 与 `EtcdTransportRedial*`。
2. `pwsh tools/scripts/tests/fault_drill_judgement.tests.ps1`、`pwsh tools/scripts/tests/k8s_deploy_contract.tests.ps1`。
3. 客户端 `tools/client_compile_check.ps1`，EditMode 跑 `GameClientReconnectTests`、`AntiAddictionTests`。
4. 冒烟：本机起两个场景节点，真客户端进场，按进程号结束玩家所在的那个场景进程，不重新拉起。期望：
   - 10 秒左右 gate 日志出现 `scene node is gone and no new route arrived`，客户端出现「正在重连」；
   - 崩溃后 25～32 秒玩家自动回到场景，位置与背包是崩溃前最后一次存盘的样子；
   - `scene_lost_closed` 增加 1，没有 34 踢线。
5. 计划停机回归：按正常流程下线一个场景节点，上面的玩家应被平滑改派，`scene_lost_closed` 不增加。

红了先看第几步：第 4 步没有自动重连，看 gate 有没有那条 WARN；有 WARN、没回到场景，看 login 的 `EnterScene` 最后一次返回码。
