# 事故报告:整机宕机后重启服务器,进场景要连上三次才进去(GO-3 再入屏障从第一次进场才起算)

- **日期**:2026-12-09。现象发生在上午 11:13–11:14,当晚 19:3x 起查日志、落码修复。
  - 本文时间一律按本机时区 UTC−5 写。
  - C++ 日志行的时间戳是 UTC+8(比本机快 13 小时),C++ 日志文件名里的时间是 UTC;Go 日志带 `-05:00` 偏移。
- **级别**:P3(可用性缺陷,无数据风险)。负责人可按项目事故制度调整。
- **环境**:负责人本机 Windows,`start_game.ps1 -Zones 1` 起的单 zone 本地服务器(C++ gate / scene / battle、Go 服务、Docker 基础设施),Unity 客户端,账号 `dev_01`、角色 `8545318271738224235`。项目未上线,没有线上影响。
  - 运行中的 scene_manager 二进制:`commit=921f7e89ce37-dirty build_time=2026-12-07T05:13:31Z`(日志首行),已含 GO-3(设计 §13.10)。
- **发现方式**:负责人反映「启动服务器后,进场景要进几次才进去」。
- **状态**(2026-12-11 更新):根因已查清,修复在 `go/scene_manager`。
  - 12-09 的修复已随提交 `17b25fe83` 进 main。12-10 三次整服重启后都是第一次就进场,scene_manager 三次都走了按证据 b 放行的分支(§6.1)。
  - 12-10 晚重审时查出证据 b 少一道 etcd 证实,当场补上(§5.7)。这一部分**未编译、未跑单测、未冒烟、未提交**,交 Gemini(§6.3)。
  - 本包单测至今没有成功跑过一次(§6.2),12-09 与这次新增的单测都还没有执行过。
- **设计**:[cross-zone-scene-travel.md](../design/cross-zone-scene-travel.md) §13.11(方案、安全论证、逐条反例、残余);GO-3 原设计见同文 §13.10。
- **一句话**:
  - 10:56 整机蓝屏。scene 进程连同在线的角色一起消失,没走退出流程,Redis 里留着它「持有这名玩家」的交接资格。
  - 11:12 整服重启。新 scene 进程拿回同一个节点号;scene_manager 也是新起的,没见过旧进程消失。
  - 玩家进场时,GO-3 判出「持有者已被同号新进程顶替」,按设计要先等 20 秒再入屏障(防旧进程万一还活着写回旧数据),但屏障只能从玩家第一次进场算起。
  - 前 8 次 EnterGame 都被可重试的 17 挡下,login 推成 3023,客户端回选角、断线重连;第 9 次才进去。
  - 数据没有问题。缺陷是屏障起点取得太保守,修法是改取同号新进程在本副本镜像里连续在册的起点。

---

## 0. 先用大白话讲一遍

只想知道「怎么回事」,读这一节就够了。代码怎么一步步走到这里,见 §3。

### 0.1 先认识几个名词

| 名词 | 是什么 | 本次的值 |
|---|---|---|
| 节点号(node_id) | scene 进程启动时在 etcd 里认领的编号,从 1 往上取最小的空号。进程没了,号会空出来,下一个进程又会拿到它 | 1 |
| 实例(instance,UUID) | 每个 scene 进程启动时随机生成的身份。同一个节点号换了进程,实例就不一样 | 旧 `7a700b89…`,新 `6017ade5…` |
| location | Redis 里记的「这名玩家在哪个 zone、哪个节点号、哪个场景」。**只记节点号,不记实例** | zone 1 / node 1 |
| owner_epoch(归属代次) | scene_manager 把玩家交给一个新的持有进程时铸的递增号。存档写入要带它,比当前小的写会被拒 | 旧 `1796825793888`(09:16 铸) |
| 交接资格(handoff_fence) | scene 进程接手玩家时在 Redis 里盖的章:「代次 E 归实例 S 持有」 | `…3888` 归 `7a700b89…`,状态 H(持有中) |
| 再入屏障 | 确认旧持有进程不在了之后,还要再等 20 秒才把玩家交给别人。防的是旧进程其实没死(只是卡住),过会儿又写回旧数据 | 20 秒 = 排空预算 15 秒 + 时钟余量 5 秒 |
| 17 与 3023 | scene_manager 回 17 表示「屏障没过,稍后再试」。login 把 scene_manager 的任何拒绝都翻成 3023「进场失败」推给客户端 | — |

### 0.2 发生了什么(按顺序)

1. **09:16**:角色进场,旧 scene 进程(节点号 1,实例 `7a700b89…`)接手。Redis 记下两样东西:location = node 1;交接资格 = 「代次 `…3888` 归 `7a700b89…`」。
2. **10:56**:电脑蓝屏。旧 scene 进程当场没了,什么收尾都没做,这两样东西原样留在 Redis 里。Redis 的数据重启后还在,11:13:55 scene_manager 读到了这份资格。
3. **11:12**:重启全部服务。新 scene 进程(实例 `6017ade5…`)拿回节点号 1。scene_manager 也是新进程,从没见过旧实例 `7a700b89…`。
4. **11:13:55**:你点进入游戏。scene_manager 查到三件事:location 说玩家在 node 1;node 1 现在是新实例;交接资格上盖的却是旧实例的章。结论是「玩家的持有进程已经被同号新进程顶替」(代码里叫 GO-3)。
5. 这时不能马上把玩家交给新进程,要先确保旧进程不会再写数据。规则是「旧进程消失后等满 20 秒」。可 scene_manager 不知道旧进程是什么时候消失的(那时它还没起来),代码的做法是「不知道就从现在算」,也就是从你第一次点进入的 11:13:55 开始等 20 秒。
6. 这 20 秒里,每次点进入都是同一条路:scene_manager 回 17,login 翻成 3023,客户端收到 3023 就回到选角界面。一条连接上最多回选角 3 次,第 4 次失败就断开连接。前 8 次 EnterGame 都落在这 20 秒里,全被挡下。
7. **11:14:18**:第 9 次,距第一次已过 20 秒。scene_manager 再向 etcd 确认一次旧实例确实不在,然后**接管**:铸新代次 `1796832858258`,把玩家派给新进程,进场成功。

### 0.3 错在哪

旧进程 10:56 就没了,到 11:13 已经过了 17 分钟,这 20 秒根本不用等。错在第 5 步:scene_manager 手里其实有一条证据能证明「旧进程早就不在了」,只是没用上。

新进程 11:12:25 就占住了节点号 1,而节点号只有在没人占着时才认领得到。新进程能占到它,说明旧进程在那之前就已经失去了它。scene_manager 11:12:32 一起来就看到了新进程,所以屏障到 11:12:52 就该满了。

### 0.4 怎么修的

scene_manager 记下「新进程从什么时候起一直占着这个节点号」,也就是本进程第一次在 etcd 镜像里看到它的时刻。屏障从这个时刻和原来那个时刻里取早的开始算。

放行之前再向 etcd 问一句:「我记下的这条注册,现在还原样在吗?」(2026-12-10 晚补,§5.7)。本进程记的东西可能过时;过时的时候,这个节点号也许已经换过一轮进程,拿旧记录算屏障会放早。问不到或者对不上,就退回原来的算法。

修好之后,同样的情况下只要 scene_manager 起来满 20 秒再进游戏,一次就能进。

### 0.5 数据有没有问题

没有。这次的「等」是保护机制在起作用,只是等得太久,数据没有出错。

蓝屏本身可能丢掉最后一次成功存盘之后的进度(最多约 65 秒)。那是宕机造成的,与这个缺陷无关。

---

## 1. 现象

**玩家视角**。客户端 2026-11-12 起的行为见 `mmorpg-client` `GameClient.cs` 的 `EnterGameAndWaitScene` / `onReselect`(代码走法见 §3.8):
- 收到 3023(进场失败)且连接还在:回到选角,显示失败原因。
- 一次登录里最多回选角 3 次(`GameClient.RoleSwitch.cs` `MaxEnterReselects = 3`);第 4 次失败后断开连接,回选服。

本次实际发生的:
- **第一条连接**(会话 131073):4 次 EnterGame,间隔 0.6–1.0 秒,全部失败;第 4 次失败后客户端断开。
- **第二条连接**(会话 131074):5 秒后重连,又是 4 次,全部失败,断开。
- **第三条连接**(会话 131075):第一次 EnterGame 就进去了。
- 从第一次 EnterGame 到进场景,约 24 秒。
- 每条连接上 4 次的间隔都很短,像是自动选角器(`DevAutoPilot`)或连点,日志分不出是哪一种。

**服务端痕迹**(按出现顺序,原文见附录 A):
- scene_manager INFO,只在第一次打:`[OwnerReplaced] holder instance is gone from etcd while node 1 is now registered by instance 6017ade5-…; reentry barrier 20s starts now: … holder_instance=7a700b89-… owner_epoch=1796825793888`。
- login ERROR,每次都打:`EnterGame apply session failed …: scene_manager rejected EnterScene …: code=17 msg=location owner process was replaced by a new process reusing its node id; reentry barrier not elapsed, retry`。
- login INFO,每次都打:`EnterGame failure tip sent [… stage=apply gate=1 tip=3023]`。
- 放行时 scene_manager INFO:`[OwnerReplaced] Location owner process was replaced by a new process reusing its node id and the reentry barrier elapsed; treating as unowned: … node=1 scene=96988212743929885 owner_epoch=1796825793888`。
- 指标 `scene_manager_reentry_barrier_blocked_total{site="replaced_owner_takeover"}`、`scene_manager_owner_replaced_recheck_total{result="absent"}` 按设计会涨。本次没有查指标读数。

## 2. 时间线

| 本机时间(UTC−5) | 事件 | 证据 |
|---|---|---|
| 08:30:39 | 角色在当时那一轮服务器上进场,铸出 owner_epoch `1796823038926` | 推算。owner_epoch 取墙钟毫秒(铸造取「观察值 + 1、存档观察值 + 1、墙钟」三者最大),换算即此刻;下文两个 epoch 同理 |
| 09:01 前后 | 整机意外重启 | System 日志:Kernel-Power 41(09:03:47,BugcheckCode `0xEF`);EventLog 6008 记「上一次 09:01:07 的关闭是意外的」 |
| 09:12:08–09:13:41 | `start_game.ps1` 起上午这一轮服务器 | `run/logs/game-launcher/20261209-091208-116/launcher.log` |
| 09:13:04 | scene 进程启动,实例 `7a700b89-1708-4daf-9c4e-ec2a522ce219`,节点号 1 | `bin/logs/cpp_nodes/scene.20261209-141304.luyuan.32412.log` |
| 09:15:54 | 该角色上一代会话结束的释放请求,送到了这个新 scene 进程。它不是持有者,资格是上一代实例盖的 H(`fence_this_instance=0`),不写释放凭证。也就是说,「持有者被同号新进程顶替」上午就已出现过一次 | 同上,第 484–485 行 |
| 09:16:34 | 角色以 `LOGIN_FIRST` 进场,owner_epoch `1796825793888`(铸于 09:16:33.888),持有实例 `7a700b89…`,在 Redis 盖下交接资格 H。那一轮 Go 服务的日志已被之后的启动覆盖,那次进场前有没有被 17 挡过,查不到 | 同上,第 492–497 行 |
| 10:56:31.529 | 旧 scene 最后一次周期存盘尝试,`online=1`(每约 65 秒一次;结果没有日志) | 同上,第 3451 行 |
| 10:56:44.583 / 10:56:46.980 | 旧 scene / 旧 gate 的最后一行日志,之后没有任何关机流程的日志 | 两份日志末行 |
| 10:56:47 之后、10:58:15 之前 | 整机蓝屏重启。6008 记的 10:55:55 只是存活戳,不是宕机时刻:两份日志都写到了 10:56:46 | System 日志:Kernel-Power 41(10:58:15,BugcheckCode `0xEF`);6008 记「上一次 10:55:55 的关闭是意外的」 |
| 11:11:23 | 负责人运行 `start_game.ps1 -Zones 1`:11:11:23 检查环境,11:11:31 起存档服务,11:12:11 起 zone 1 | `run/logs/game-launcher/20261209-111123-133/launcher.log` |
| 11:12:13 | gate 启动,实例 `4a645330-d49e-4972-a83e-9aa0eb664adb` | `bin/logs/cpp_nodes/gate.20261209-161213.luyuan.39588.log` |
| 11:12:25.178–.222 | 新 scene 进程(11:12:16 启动,实例 `6017ade5-b3c2-41d6-967b-e822128d3279`)申请并拿到节点号 1:`SceneNodeService.rpc/allocated/node_type/3/node_id/1` | `scene.20261209-161216.luyuan.39396.log` 第 220–221 行 |
| 11:12:32.193 | scene_manager 启动 | `run/logs/go_services/scene_manager.stdout.log` 首行 |
| 11:12:32.618 | scene_manager 首次全量同步 `full sync: 1 nodes, 1 zones, rev=164884`,镜像里 node 1 是 `6017ade5…`;同时竞选 zone 1 领导者。它从没见过 `7a700b89…`,没有它的消失记录 | 同上,第 13–14 行 |
| 11:12:52.6 | (修复后的代码在这一刻屏障就满了:11:12:32.618 + 20s,见 §5.2) | 推算 |
| 11:13:53.780 | `Login start: account=dev_01 sessionId=131073` | `login.stdout.log` |
| 11:13:55.463 | 第 1 次 EnterGame。login 先替换宕机前留下的旧会话(`old_session=131074 old_instance=9e6e32c0…`);踢线命令投给旧 gate 实例,被新 gate 按防僵尸规则丢弃(`Kafka command stale instance ignored`,符合预期) | login / gate |
| 11:13:55.523 | GO-3 判顶替,`reentry barrier 20s starts now`,回 17;11:13:55.527 推 3023 | scene_manager / login |
| 11:13:56.469、57.218、57.909 | 第 2–4 次 EnterGame(同一会话),都是 17 → 3023;11:13:57.935 客户端断开 | login / gate |
| 11:14:03.289 | 新连接,`sessionId=131074`;player_locator 按重连处理 | login / player_locator |
| 11:14:04.726、05.750、06.520、07.162 | 第 5–8 次 EnterGame,都是 17 → 3023;11:14:07.187 客户端断开 | login / gate |
| 11:14:15.5 | 屏障到期(11:13:55.523 + 20s) | 推算 |
| 11:14:16.827 | 新连接,`sessionId=131075` | login |
| 11:14:18.225 | 第 9 次 EnterGame;player_locator `Reconnect … version=12` | login / player_locator |
| 11:14:18.242 | GO-3 放行:`… reentry barrier elapsed; treating as unowned` | scene_manager |
| 11:14:19.253–.255 | 铸新 owner_epoch `1796832858258`(铸于 11:14:18.258),推 RoutePlayer,`entered scene 96988212743929856 on node 1`。这次 EnterScene 用时 1019.6ms,见 §7.6 | scene_manager |
| 11:14:19.313–.603 | scene 侧:登记入场资格 → 资格确认(`FenceConfirm … result=fence_confirmed`)→ `LoadAndClaim`(231ms)→ `HandleEnterScene` → `Player logged in … LOGIN_RECONNECT` | scene / data_service / db |
| 11:31:23 前后 | 整机再次蓝屏,本轮服务器日志止于 11:31–11:32 | System 日志:Kernel-Power 41(19:30:47 开机后记录,BugcheckCode `0xEF`);6008 记 11:31:23 |
| 19:3x | 查日志、定位根因、落码修复(本文与设计 §13.11) | — |

本机 System 日志当天 00:00–19:31 一共记了 28 次 Kernel-Power 41(BugcheckCode 多为 `0xEF`,另有 `0x1E`、`0x3B`、`0x7A`、`0`),见 §7.5。

## 3. 代码流程与根因(按发生顺序逐步走一遍)

下面把这次事件在代码里走过的每一步按顺序列出来。
- 行号以 2026-12-09 工作区为准(含本次修复)。修复前的代码另行标注,取自 `git show HEAD:…`。
  - 2026-12-10 晚的补丁(§5.7)之后,`owner_replaced.go` 的行号整体后移(文件头多 4 行,其后各函数再往后),`load_reporter.go` 自第 90 行起后移 1 行。§5.2 的代码块、§5.7 与 §6 里的行号按补丁后的工作区写。
- 服务端路径相对 `xuanming-server-mmo-cpp/`,客户端路径相对 `mmorpg-client/`。

### 3.0 全程一张图

```mermaid
sequenceDiagram
    participant C as 客户端
    participant G as gate
    participant L as login
    participant SM as scene_manager
    participant E as etcd
    participant R as Redis
    participant S as 新 scene(node 1)
    Note over R: 宕机前留下 location = zone1/node1, epoch …3888<br/>交接资格 = 代次 …3888 归 7a700b89(H)
    Note over E,S: 11:12:25 新 scene(6017ade5)认领 node_id/1<br/>11:12:32 scene_manager 全量同步, 镜像里只有 6017ade5
    C->>G: EnterGame(11:13:55)
    G->>L: EnterGame
    L-->>C: 已受理(不等于已进场)
    L->>SM: EnterScene(ZoneId=0)
    SM->>R: 读 location、owner_epoch、交接资格
    SM->>SM: GO-3 判定: 章上的 7a700b89 不是现任 6017ade5
    SM->>E: 线性一致复核占位键: 7a700b89 不在
    SM->>SM: 修复前: 没有消失记录, 屏障从现在起算
    SM-->>L: 17(屏障未过, 可重试)
    L->>G: 推 tip 3023
    G->>C: 3023, 回选角(一条连接最多回 3 次, 第 4 次断开)
    Note over C,SM: 11:13:56–11:14:07 又 7 次, 都在 20 秒内, 都是 17 → 3023
    C->>G: EnterGame(11:14:18, 第 3 条连接)
    G->>L: EnterGame
    L->>SM: EnterScene
    SM->>E: 复核: 仍不在
    SM->>R: 接管: 铸新 epoch …8258, CAS 写 location
    SM->>G: RoutePlayer(Kafka)
    G->>S: 把连接交给 node 1
    S->>R: 用新 epoch 登记交接资格(通过)
    S-->>C: 进入场景(11:14:19)
```

### 3.1 玩家在线时,Redis 里留下了 location 与交接资格

**location** 由 scene_manager 落点时写入(`go/scene_manager/internal/logic/changesceneutil.go:194` `placePlayerLocation`),内容是 zone、node_id、scene_id、owner_epoch。**只记节点号,不记实例。**

**owner_epoch** 由 `owner_epoch.go:208` `mintTargetEpoch` 铸,取「观察值 + 1、存档观察值 + 1、墙钟毫秒」中最大的那个。所以 `1796825793888` 换算回来就是铸造时刻 09:16:33.888。

**交接资格**由 scene 进程写入。玩家进到 scene 后,C++ `cpp/libs/services/scene/player/system/role_admission_system.cpp:230` `RegisterFenceAttempt` 在第 315 行用 Lua 脚本 `kRegisterFenceLua`(`handoff_sql_barrier.h:192`)写进 Redis:
- 位置:hash `player:{<pid>}:handoff_fence` 的 `handoff_fence` 字段。
- 原文是 6 段,用 `|` 分隔:`E|S|N|A|K|T`。
  - E = owner_epoch;
  - S = 本进程实例 UUID;
  - K = 状态:H 持有中,F 已冻结并写出交接标记,R 已撤销;
  - N = generation,A = 入场令牌,T = 本条资格的令牌。本次只用到 E、S、K。
- 本次:E = `1796825793888`,S = `7a700b89…`,K = H。

这个章管什么?`kRegisterFenceLua` 第 203 行规定:同一个 E 下换一个实例来登记,一律拒绝(返回 -2)。

```lua
if order<0 or (order==0 and (old.n=='0' or candidate.i~=old.i or cmp(candidate.n,old.n)<=0)) then return -2 end
--               ↑ 同一个 E           ↑ 实例(i 即 S)不同 → 拒绝
```

它防止两个进程同时持有同一代。§3.10 会用到这一条。

### 3.2 10:56 蓝屏:旧进程什么都没收尾

- 进程没走退出流程:不存盘、不释放、不改交接资格。§3.1 那两条 Redis 记录原样留着。
- 旧进程在 etcd 里的注册键都挂在它的租约上,与本次有关的是两条:
  - 节点号占位键 `SceneNodeService.rpc/allocated/node_type/3/node_id/1`;
  - zone 1 下的服务注册键。
- 进程没了就没人续租。租约到期后,etcd 自动删掉这些键,节点号 1 空出来。
- 本地用 `tools/scripts/cpp_nodes.ps1 -Command stop` 停服也是这个效果:它用 `Stop-Process -Force` 强杀。

### 3.3 11:12:25 新 scene 进程拿回节点号 1

1. `cpp/libs/engine/core/node/system/node/node_allocator.cpp:60` `NodeAllocator::SelectNodeId`:从 1 往上取最小空闲号。1 空着,选 1。
2. `etcd_manager.cpp:65` `EtcdManager::RegisterNodeService` 认领占位键。首次注册走第 104 行 `PutIfAbsentListingOnConflict`:**键不存在才写入**,值是本实例 UUID,挂本进程的租约。
   - 旧键已随旧租约删掉,写入成功。
   - 日志:`Global node-id allocation acquired: …/node_id/1`。
3. 之后发布 zone 1 下的服务注册键,带实例 UUID `6017ade5…`。

另一条规则,修复的安全论证(§5.4)要用到:进程失租后会重注册,但不重新选号。
- `etcd_service.cpp:552` 的 `reRegistering` 为真时,第 590 行跳过 `selectNodeId`。
- `etcd_manager.cpp:89` 用 `PutIfAbsentOrOwned` 只认领原号(键不存在,或值是自己的 UUID)。
- 号已经被别的进程占了就认领失败,走 `OnNodeIdConflictShutdown` 关停(`etcd_service.cpp:48`、`:512`)。

### 3.4 11:12:32 scene_manager 启动,建立注册表镜像

1. `go/scene_manager/internal/logic/load_reporter.go:703` `StartLoadReporter` 启动后:
   - `:733` `fullSync` 读 etcd 里 zone 1 的全部注册;
   - `:747` `applyNodeSnapshot` 把结果换进内存镜像 `knownNodes`。
   - 日志:`full sync: 1 nodes, 1 zones, rev=164884`。
2. 镜像里只有新实例 `6017ade5…`。旧实例 `7a700b89…` 在 scene_manager 启动前就没了。
3. 所以「实例消失记录」`instanceGoneObservedAt`(`owner_replaced.go:71`)里**没有它**。只有本进程亲眼看到某个实例从镜像里消失,才会记下时刻:
   - watch 收到 DELETE(`load_reporter.go:1187` `noteInstanceRetiredIfGone`);
   - 同一个键换了实例(`:1134`);
   - 重同步时旧镜像有、新镜像没有(`:826-833`)。
4. 这就是后面屏障只能从第一次进场才起算的原因。

修复后,这里多做一件事(`:766-767`):给每条注册记下 `createRevision` 和 `registeredSince`(由 `owner_replaced.go:172` `registrationSeenSince` 算出)。本次 `6017ade5…` 的 `registeredSince` 是 11:12:32.618(§5.2)。

### 3.5 11:13:55 玩家点进入游戏:客户端 → gate → login

1. 客户端 `Assets/Scripts/Game/GameClient.cs:1553` `EnterGameAndWaitScene` 发出 EnterGame,同时开始监听进场失败的 tip。
2. gate 把请求转给 login。login `go/login/internal/logic/clientplayerlogin/entergamelogic.go:89` `EnterGame`:
   - 校验会话、加玩家锁之后,把真正的进场链 `runEnterChain` 交给后台协程池(`:355` `SubmitEnterChain`);
   - gRPC 应答立即返回「已受理」。**应答成功不等于进场成功**,之后的失败只能靠推 tip 告诉客户端。
3. 后台链在 `:329` 调 `applyLoadedPlayerSession`(定义在 `:613`):
   1. `commitEnterGameSession`:读会话、定登录决策。本次第一次是 replace(替换宕机前留下的旧会话);踢线命令投给旧 gate 实例,被新 gate 丢弃,符合预期(§7.8);
   2. `SendBindSessionToGate`:让 gate 把这条连接绑定到角色;
   3. `:681` 调 `SceneManagerClient.EnterScene`,ZoneId = 0,让 scene_manager 按 location 决定去哪。

### 3.6 scene_manager `EnterScene`:三道「旧持有者还在不在」的判定

`go/scene_manager/internal/logic/enterscenelogic.go:152` `EnterScene`:

1. `:349` 读 location:zone 1 / node 1 / scene `96988212743929885` / owner_epoch `1796825793888`。`:356` 读当前 owner_epoch,同一个值。
2. `:404` `playerLocationOwnerGone`:整个 zone 在 etcd 里已经没有任何 scene 节点了吗?zone 1 有新进程,**不成立**。
3. `:422` `playerLocationOwnerDead`:node 1 从 etcd 消失了吗?node 1 在册(新进程用着这个号),**不成立**。
4. `:440` `playerLocationOwnerReplaced`(GO-3,定义在 `owner_replaced.go:387`):节点号在册,但持有这名玩家的进程是不是已经换人了?逐条检查:

| 检查 | 代码 | 本次 |
|---|---|---|
| location 指向具体节点,zone 已知,owner_epoch 非 0;本进程已完成首次全量同步 | 函数开头;`knownNodesSynced` | 都成立 |
| 镜像里 (zone 1, node 1) 恰有一条带 UUID 的注册 | `knownNodeRegisteredInstance`(`:154`) | `6017ade5…` |
| 交接资格存在,且 E 等于当前 owner_epoch | `readHandoffFence`(`:313`) | E = `1796825793888`,相等;S = `7a700b89…`;K = H |
| 章上的实例不是现任实例,也不在镜像的任何键下 | `knownInstanceRegistered`(`:141`) | `7a700b89…` ≠ `6017ade5…`,镜像里也没有 |

全部成立,结论是「持有进程已被同号新进程顶替」。接下来是屏障。

### 3.7 屏障从哪一刻起算(修复前,缺陷就在这里)

修复前的代码(`git show HEAD:go/scene_manager/internal/logic/owner_replaced.go`,第 386–434 行,删去了 etcd 复核失败、F 状态与指标的分支):

```go
barrier := sceneReentryBarrier(l.svcCtx)                     // 20s
observedAt, observed := instanceGoneObservedSince(holder)    // 查「本进程观察到 7a700b89 消失」的记录
if observed {
    if elapsed := time.Since(observedAt); elapsed < 0 || elapsed < barrier {
        return ownerReplacedBarrierPending                   // 屏障没过 → 17,不再打扰 etcd
    }
}
instances, err := freshRegistryInstances(l.ctx, l.svcCtx)   // 向 etcd 线性一致读全部占位键,复核它确实不在
...
if _, present := instances[holder]; present {               // 其实还在册(镜像滞后):不判顶替
    return ownerNotReplaced
}
if !observed {
    noteInstanceGoneFromRegistry(holder)                     // 第一次确认它不在:把「现在」记成它消失的时刻
    l.Logger.Infof("… reentry barrier %v starts now …")
    return ownerReplacedBarrierPending                       // → 17
}
return ownerReplacedTakeover                                 // 屏障已过 → 接管
```

本次每一次 EnterScene 在这段代码里的走法:

| 第几次 | 时间 | `observed` | 走到哪 | 结果 |
|---|---|---|---|---|
| 1 | 11:13:55.523 | false(没有记录) | 复核 etcd:不在 → `noteInstanceGoneFromRegistry` 记下 11:13:55.523 → 打 `starts now` | 17 |
| 2–8 | 11:13:56 – 11:14:07 | true | 距 11:13:55.523 不满 20 秒,在第一个 `if` 里返回,不复核 etcd | 17 |
| 9 | 11:14:18.242 | true | 已过 22.7 秒 → 复核 etcd:仍不在 | 接管 |

另外,`reconcileInstanceGoneObservationsAfterResync`(`owner_replaced.go:111`)会在每次 fullSync 重同步后,把仍不在册的已记录实例改记为「此刻」。所以只有这一种证据时,重同步还会给没回来的玩家重新压一个屏障。

### 3.8 17 怎么变成客户端的「进场失败,回选角」

1. **scene_manager**:`enterscenelogic.go:452-454`,`ownerReplacedBarrierPending` → `errResp(constants.ErrSceneReentryBarrier, …)`,ErrorCode 是 17(`internal/constants/errors.go:45`)。返回前没写任何东西。
2. **login**:
   - `entergamelogic.go:701`:EnterScene 的 ErrorCode 不为 0,一律当失败返回 error `scene_manager rejected EnterScene … code=17 …`;
   - `:337` 打 `EnterGame apply session failed`;`runEnterChain` 记下失败阶段,释放玩家锁之后调 `notifyEnterGameFailed`(`:454`)。
3. **`notifyEnterGameFailed`**:经 gate 推 `SendTipToClient`,tip 固定是 `kEnterSceneFailed`(3023,`:466`)。
   - scene_manager 的具体拒绝码(17)只进服务端日志,不发给客户端。
   - 登录会话保留,不踢线,方便客户端在同一条连接上重试。
4. **客户端**:`GameClient.cs:1601` 判成 `RejectedByServer`。
   - 有回选角回调、连接还在(`:1611`):不拆连接,回到选角界面,提示进场失败。
   - 回选角回调只在 `reselects < MaxEnterReselects` 时给(选角循环 `:1403`;`GameClient.RoleSwitch.cs:35`,值是 3)。第 4 次失败没有回调,走 `:1622` `FailPipeline`,拆连接回选服。
   - 所以每条连接上恰好 4 次 EnterGame:会话 131073 4 次、131074 4 次,然后断开。

### 3.9 11:14:18 屏障过了之后:接管与进场

1. `playerLocationOwnerReplaced` 返回 `ownerReplacedTakeover`。
2. `enterscenelogic.go:444` 再查一次持有者存活租约(`liveHolderBlocks`)。旧进程早已不续,不挡。
3. `:448` 打 `treating as unowned`,把这条 location 当成没有持有者。
4. 之后走普通落点:
   - `mintTargetEpoch` 铸新代次 `1796832858258`;
   - `placePlayerLocation` 用 CAS 写 location,期望值是刚才观察到的旧原文;
   - 往 gate 的 Kafka 主题推 RoutePlayer(`:2092`);
   - `:1128` 打 `entered scene … owner_epoch 1796832858258`。
5. gate 把连接交给 node 1 的新进程。
6. 新 scene 的 `RegisterFenceAttempt` 用新代次登记交接资格。新代次 `1796832858258` 比旧的 `1796825793888` 大,`kRegisterFenceLua` 接受,日志 `FenceConfirm … result=fence_confirmed`。
7. db 的 `LoadAndClaim`(231ms)用新代次认领存档 → scene `HandlePlayerAsyncLoaded` → `HandleEnterScene` → `Player logged in … LOGIN_RECONNECT`。

### 3.10 为什么必须「接管」,又为什么必须「等」

**不接管不行。** 如果 scene_manager 不铸新代次、直接把玩家派到 node 1:
- 新进程会拿旧代次 `1796825793888` 去登记交接资格;
- Redis 里这个代次已经盖着旧实例的章,`kRegisterFenceLua` 第 203 行拒绝(同 E 不同实例);
- 玩家永远进不来。这正是 2026-10-23 加 GO-3 之前的老毛病(设计 §13.10)。

**不等也不行。** 「旧实例不在 etcd 里」只说明它的租约没了,不说明进程一定死了:
- 进程可能只是卡住(暂停、单边断网),恢复后还会按旧代次写存档;
- C++ 进程失租后最多 15 秒内排空、停止写入(`go/scene_manager/internal/constants/reentry_barrier.go:66` `CppNodeDrainBudget`),再加 5 秒时钟余量(`:78` `ReentryBarrierClockSkewMargin`);
- 所以旧实例消失之后等满 20 秒,旧进程就不可能再写了。
- 接管时铸了新代次,旧进程就算再写,也会被 owner CAS 和 TiDB 写权行拒绝。屏障是在这之上又加的一层保险。

**错的只是起点。** 等 20 秒本身没错。错在从「scene_manager 第一次确认它不在」算起,而不是从「最早能证明它已不在的时刻」算起。

### 3.11 为什么当初会写成这样

§13.10(2026-10-23)设计 GO-3 时,把「副本重启后屏障从复核时刻重新起算,最多多等一个屏障」列为可接受的残余(§13.10 残余 2)。设想的是 scene_manager 单独重启这种少见情形,没有按本地的实际运行形态评估:
- 本地每次重启,都是 scene 和 scene_manager 一起起;
- 旧 scene 进程总是没走退出流程就消失(整机宕机,或者停服脚本强杀)。

于是这个「残余」成了每次重启都必现。

## 4. 影响面

- **本次**:角色 `…4235` 一名。9 次 EnterGame 里 8 次被拒,从第一次 EnterGame 到进场约 24 秒(11:13:55.46 → 11:14:19.26)。
- **触发条件**(同时满足):
  1. 停机时角色在线;
  2. 持有它的 scene 进程没走退出流程就消失(整机宕机、断电、强杀;本地停服脚本就是强杀);
  3. 新 scene 进程拿回同一个节点号;
  4. scene_manager 也重启了,或者是之后才起的副本。
- **数据**:没有数据问题。屏障、etcd 复核、接管时铸新 epoch,都按设计工作;接管后 `LoadAndClaim` 正常,入场资格确认 `fence_confirmed`。
  - 宕机本身可能丢掉最后一次成功存盘之后的进度:旧 scene 最后一次周期存盘尝试在 10:56:31,结果没有记录,未核。这一点归宕机,与本缺陷无关。
- **上线后会怎样**:整区重启(scene 和 scene_manager 一起起),或 scene_manager 所有副本都重启之后,被同号新进程顶替的每一名玩家,第一次进场都会被挡一次。

## 5. 修复

### 5.1 设计(详见设计 §13.11)

屏障起点取下面两种证据里早的一个:
- **a.** 本进程观察到持有实例消失的时刻(原有,`instanceGoneObservedAt`)。
- **b.** location 那个节点号的现任实例,在本进程镜像里连续在册的起点(新增,`nodeEntry.registeredSince`)。
  - 镜像每写入一条注册时定起点:同一个键、同一个 etcd `CreateRevision`、同一个实例 UUID,就沿用旧起点;否则记为此刻。
  - `CreateRevision` 是这个键这一次存在时的创建修订号,键删了再建就会换,所以能认出中间断过。

两种都没有时,照旧以本次复核为首次观察。放行前照旧向 etcd 线性一致复核一次。

凭证据 b 放行之前,还要向 etcd 再证实一件事:镜像里那一条注册此刻仍在册,而且是同一次存在(同一个节点号、同一个实例、同一个 `CreateRevision`)。证实不了就当没有 b,只按 a 判。这一条是 2026-12-10 晚重审时补的,原因与做法见 §5.7。

### 5.2 修好后,本次同样的情况在代码里怎么走

1. **11:12:32.618** `applyNodeSnapshot`(`load_reporter.go:766-767`)→ `registrationSeenSince`(`owner_replaced.go:172`):
   - 旧镜像里没有这个键,`6017ade5…` 的 `registeredSince` 记为 11:12:32.618;
   - 之后每次重同步、每次 watch PUT(`:1082-1083`),只要键的 `CreateRevision` 和实例 UUID 不变,就沿用这个起点。
2. **11:13:55** EnterScene → `playerLocationOwnerReplaced`。§3.6 的四条检查照旧全部成立,然后:

```go
observedAt, observed := instanceGoneObservedSince(holder)       // observed = false(没有消失记录)
goneBy := observedAt
countedFromRegistration := !incumbent.registeredSince.IsZero() &&
    (!observed || incumbent.registeredSince.Before(observedAt)) // true:有证据 b
if countedFromRegistration {
    goneBy = incumbent.registeredSince                          // goneBy = 11:12:32.618
}
if (observed || countedFromRegistration) && withinBarrier(goneBy) {
    return barrierPending()                                     // 本次已过去约 83 秒 ≥ 20 秒,不进这里
}
instances, err := freshRegistryInstances(recheckCtx, l.svcCtx)  // etcd 复核一:7a700b89 不在
...
if countedFromRegistration {
    // etcd 复核二(2026-12-10 晚补,§5.7):镜像里 6017ade5 这条注册仍在册,CreateRevision 没变
    if unchanged, err := incumbentRegistrationUnchanged(recheckCtx, l.svcCtx, incumbent); !unchanged {
        ...                                                     // 证实不了:当作没有 b,只按 a 判。本次不进这里
    }
}
...
if countedFromRegistration {
    l.Logger.Infof("… node %s has been registered by instance %s since %s … the reentry barrier %v has elapsed …")
}
return ownerReplacedTakeover                                    // 第一次就接管
```

3. 之后与 §3.9 完全相同:铸新代次、写 location、推 RoutePlayer、新进程登记资格、进场。玩家看不到 17,也看不到 3023。

### 5.3 改动清单(都在 `go/scene_manager/internal/logic/`,另有一处 login 注释)

- `load_reporter.go`:`nodeEntry` 加 `createRevision`、`registeredSince`;`applyNodeSnapshot` 与 `handleWatchEvent` 的 PUT 分支,在写镜像前定起点。
- `owner_replaced.go`:
  - 新增 `registrationSeenSince`;
  - `knownNodeRegisteredInstance` 多返回在册起点;
  - `playerLocationOwnerReplaced` 的屏障起点取 a、b 早的一个;
  - 按 b 放行时打 INFO `holder instance is gone from etcd; node … has been registered by instance … since … in this replica's mirror, so the holder was gone before then and the reentry barrier … has elapsed`,同一持有实例 30 秒最多一条;
  - 文件头注释同步。
- `enter_hosted_placement.go`:跟着改调用签名。
- `owner_replaced_test.go`:新增 4 个单测,改名 1 个子用例(§6)。
- `go/login/internal/logic/clientplayerlogin/entergamelogic.go`:只改注释。`notifyEnterGameFailed` 原注释写「客户端收到 3023 直接拆连接回选服」,已按客户端 11-12 起的实情改正;设计 §13.10 第 3 条同一句加了订正批注。
- 2026-12-10 晚补(§5.7,未提交):
  - `owner_replaced.go`:
    - 新增 `incumbentRegistrationUnchanged`;
    - 镜像查询拆出 `knownNodeRegistration`,返回整条注册;`knownNodeRegisteredInstance` 改为包它一层,调用方不动;
    - `playerLocationOwnerReplaced` 凭 b 放行前多一次证实,两次复核共用一个 500ms 等待期限;
    - 证实不了时打 ERROR `etcd does not confirm that node … is still held by the registration in this replica's mirror …`;
    - 文件头与函数注释同步。
  - `foreign_zone_registry.go`:`fetchZoneRegistry` 读出的条目带上 `createRevision`。
  - `load_reporter.go`:只改 `nodeEntry` 的字段注释。
  - `owner_replaced_test.go`:新增 1 个单测(8 个子用例)和两个夹具;原有两个凭 b 接管的用例给镜像条目补上修订号(§6.5)。

### 5.4 为什么安全

屏障要从持有实例 H 在 etcd 里失去租约的时刻 t_gone 起算。证据 a 不早于 t_gone;证据 b 也不早于 t_gone:
1. 现任实例 R 占着节点号 N。C++ 首次注册用「键不存在才写」认领占位键(§3.3),H 的占位键还在时 R 认领不了。所以 R 注册之前,H 的占位键已经删了;占位键与服务注册键挂同一个租约,删了就是租约已失。
2. H 失租后重注册只认领原号(§3.3 末段)。号已被 R 占住时认领失败,走 `OnNodeIdConflictShutdown` 排空后退出。所以 R 在册期间,H 不会以任何号回来。
3. 本进程第一次看到 R 的注册,一定晚于 R 注册,也就晚于 t_gone。

两种证据都不早于 t_gone,取早的仍不早于 t_gone。逐条反例见设计 §13.11。

**订正(2026-12-10 晚)**:上面三条默认了一件没说出口的事:镜像里的 R 此刻仍是 N 的现任。镜像停住时这不成立。R 可能早已不在,H 是在 R 之后才拿到 N 的,这时 R 的在册起点早于 t_gone。所以凭 b 放行之前,要由 etcd 证实 R 的那条注册没换过,见 §5.7。

### 5.5 讨论过但没采用的方案

1. **缩短或去掉屏障**。不行:屏障是旧进程万一还活着时的排空加时钟余量,是安全条件,不是性能参数。
2. **用「本进程首次全量同步完成的时刻」当所有未观察到消失的实例的起点**。看着更简单,但它依赖「首次同步之后的每一次消失都被记下」,而现有代码明确允许漏记(漏记时以复核为首次观察,方向安全)。用它会把一个安全的缺口变成不安全的缺口。证据 b 只依赖 etcd 的先后顺序,不依赖镜像完整。
3. **在 location 或交接资格里记宿主进程的启动时刻 / 注册修订号**。要改 proto 和 C++ 资格契约;镜像里已有的 `CreateRevision` 就够了。
4. **客户端对 17 自动重试**。要改客户端契约,两版同批改,而且治标不治本。

### 5.6 不变的东西

- 屏障时长 20 秒;放行前照样做 etcd 线性一致复核,复核不成照样回 17。凭证据 b 放行时多一次证实(§5.7),证实不了就退回只按证据 a 判。
- 接管照样铸新 epoch,旧进程迟到的写照样被 owner CAS 与 TiDB 写权行拒绝。
- 屏障内资格为 F(已原子写出交接标记)时,照样交给换手门。
- 别的 zone 的判定不变(没有证据 b,§7.2)。
- 客户端契约不变。

### 5.7 2026-12-10 晚重审补的一处:凭证据 b 放行之前要 etcd 证实

**查出的问题**。证据 b 用的是本进程镜像里的一句话:「节点号 N 的现任实例 R 从某时刻起一直在册」。§5.4 的论证默认这句话此刻仍然成立,但镜像会停住:
- 本进程够不着 etcd 时不换镜像;
- 全量同步被存活集闸门压住时不换镜像,最长 60 秒,空快照时一直压(`own_zone_gone_recheck.go` 文件头);
- watch 静默停住时,要等 5 分钟一次的定期对账才发现。

镜像停住期间,这个节点号可以已经换过一轮:
1. 镜像停在「N 由 R 占着,已经在册很久」;
2. 实际上 R 没了,新进程 H 拿到 N,玩家进了 H,交接资格由 H 盖章;
3. H 失去租约(进程可能还活着,正在排空);
4. 玩家回来,落到镜像停住的这个副本。镜像里 H 不在册,R 不是 H,R 的在册起点很早,按 b 屏障早就满了;etcd 复核只查「H 不在册」,成立。于是立刻接管,而 H 才消失几秒。

这时镜像里的「现任」R 其实是 H 的**前任**。它的在册起点早于 H 的消失,拿来当屏障起点,20 秒屏障就被跳过去了。后果与屏障的用途对应:H 若还活着、正在排空,它没落盘的进度会被新代次拒掉(只丢不盖,不会旧数据盖新数据)。H 已经崩溃时没有后果。

原有的证据 a 没有这个问题:本进程没见过 H 就没有它的消失记录,以复核为首次观察,从此刻起算。这个缺口是 12-09 加证据 b 时带进来的。它要同时满足「镜像停住超过一轮换号」和「H 是失租后还活着的进程」才有后果,本机日志里没有出现过;是重审代码时查出来的,不是实机撞出来的。

**为什么 12-09 没发现**。当时的安全论证只证了「R 注册晚于 H 消失」,把「镜像里的 R 就是 H 的后任」当成了已知。仓库在 12-04 已经定过口径(`load_reporter.go` `knownNodesSynced` 的注释、`own_zone_gone_recheck.go`):镜像只能预筛,凡是据此放行接管的判定,放行前都要向 etcd 线性一致读复核。12-09 只按这条口径复核了「H 不在册」,没有复核 b 自己用到的那句话。

**修法**。凭 b 放行之前,再做一次 etcd 线性一致读(`incumbentRegistrationUnchanged`,`owner_replaced.go:201`;调用处 `:514-530`):读本 zone 的注册表,要求节点号 N 恰有一条注册,实例和 `CreateRevision` 都与镜像里那一条相同。
- 证实了:照 b 放行。
- 读到了但对不上(键没了、换了实例、删了再建、同号两条):镜像滞后。打一条 ERROR,请 load reporter 重同步,当作没有 b,只按 a 判。日志与重同步请求一起限频,同一持有实例 30 秒一次。
- 读不到:打同一条 ERROR(带 `err`),当作没有 b,只按 a 判。
- 「只按 a 判」就是 12-09 修复前的行为:有消失记录且已满屏障就接管;还在屏障内就回 17;没有记录就以这次复核为首次观察,回 17。最坏是多等一个屏障,不会放早。

**为什么这样就够**。
1. `CreateRevision` 没变,说明这条注册键从镜像第一次看到它起没删过,它挂的租约一直活着。
2. 占位键与注册键挂同一个租约,而且先写占位键、成功后才写注册键(`etcd_manager.cpp` `RegisterNodeService` 的两段式)。所以从镜像记下的起点到这次读为止,N 一直被 R 占着。
3. H 占 N 只可能在那之前;H 让出 N 之后回不来(§5.4 第 2 条)。

**代价**。只有凭 b 放行的那一次多一次 etcd 读,屏障未过的重试照旧不读 etcd。这次读与本 zone 判死接管共用一份合并读(`freshOwnZoneRegistry`,`own_zone_gone_recheck.go:81`),读次数与人数无关。两次复核共用一个 500ms 的等待期限,EnterScene 的超时预算不变。

**没采用的做法**。
1. 只在占位键那一次读里多看一眼「R 还占着 N」。不多一次读,但挡不住「R 失租、H 来过又走、R 按原号重注册回来」:占位键认不出中间断过。
2. 把占位键的 `CreateRevision` 带出来与镜像比先后。要改 GO-3 与判死释放共用的返回类型,牵动另一处判定。
3. 镜像停住时整体不信证据 b。没有可靠的「镜像此刻是新的」的判据,watch 静默停住正是判不出来的那种。

**正常重启路径不受影响**。整服重启后镜像里的注册就是 etcd 里那一条,证实一次就过,仍然第一次进场就接管。这一点只有冒烟能确认(§6.3)。

## 6. 验证状态(2026-12-11 更新)

**结论**:12-09 的修复在实机上生效;12-10 晚补的 etcd 证实(§5.7)和本包全部单测,都还没有运行证据。

### 6.1 已有运行证据:12-09 的修复(提交 `17b25fe83`)

- 运行的二进制:scene_manager 日志首行 `commit=2209dc302fd6-dirty`,含 `17b25fe83`。
- 2026-12-10 三次整服重启后进场,都是第一次就进。scene_manager 三次都打出按证据 b 放行的 INFO(`owner_replaced.go:479`,补丁前的行号):

  | 时刻 | 日志 |
  |---|---|
  | 08:30:49.172 | `run/logs/go_services/archive/20261210-084545-536/scene_manager.stdout.log` |
  | 08:47:42.544 | `run/logs/go_services/archive/20261210-090644-158/scene_manager.stdout.log` |
  | 09:09:37.997 | `run/logs/go_services/archive/20261210-091823-480/scene_manager.stdout.log` |

- 对照:事故那一轮(旧二进制 `commit=921f7e89ce37-dirty`,日志现归档在 `archive/20261210-081605-702/`)里,`reentry barrier 20s starts now` 1 条,login 记到 `code=17` 共 8 次、推 3023 共 8 次,与 §1 一致。新二进制的各轮里 `code=17` 为 0 次。
- 新二进制那几轮里还有 1 次 3023(08:30:48),是另一件事:player_locator 上一条会话的清理窗口。见 [12-10 事故报告](incident-battle-create-crash-and-unknown-recovery-hang-2026-12-10.md) §6.2、§8.6,已另行处理。
- 来源:Gemini 记在 12-10 事故报告 §6.1。本文作者 12-11 在归档日志里逐项复核过:各轮命中的分支、17 与 3023 的次数、各轮二进制的 commit。
- 这些证据对应的是补丁前的代码,**不覆盖 §5.7**。

### 6.2 没有运行证据的

1. **12-10 晚补的 etcd 证实(§5.7)**:未编译、未跑单测、未冒烟。只做了两项只读检查:
   - 改动的 4 个 Go 文件跑 `gofmt -l`,无输出(语法与格式);
   - `tools/scripts/check_log_text_english.py` 通过。
2. **本包单测一次都没有成功跑过**:
   - 2026-12-10 20:31 Gemini 按下面的命令跑,测试包编译失败。原因是别的改动换了 `stubDeadHolderRegistryForTest` 的签名,漏改 `holder_lease_test.go` 两处调用,与本修复无关(12-10 事故报告 §6.1、§8.8,已由另一个窗口改掉)。
   - 之后 `docs/PROGRESS.md` 里没有重跑的记录。
   - 所以 12-09 新增的 4 个单测与这次新增的 1 个,都还没有执行过。

### 6.3 交 Gemini

只跑,不改代码;红了保留首错原文交回 Claude Code。与 12-10 事故报告 §8.10 第 4 条是同一组命令,一起跑即可。低核参数同那一节(`GOMAXPROCS=2`、`GOFLAGS=-p=2`、独立 `GOCACHE`)。

1. 在 `go/scene_manager` 下:
   - `gofmt -l ./internal/logic`,应无输出;
   - `go vet ./internal/logic/...`;
   - `go test ./internal/logic/ -run 'OwnerReplaced|ReplacedOwner|RegistryMirror|ApplyNodeSnapshot' -count=1 -v`;
   - 再全量 `go test ./internal/... -count=1`。
2. 冒烟(**必须做**:§5.7 改的是放行路径,单测替不了):
   - 用含本次改动的 scene_manager 二进制起全套服务,登录进场景;
   - 不走关机流程强杀 scene 进程,再整服重启;
   - 等 scene_manager 起来满 20 秒后进场景,应一次进去。
3. 冒烟时看日志:
   - scene_manager 应有 `has been registered by instance … since …` 的 INFO;
   - scene_manager 不应有 `reentry barrier … starts now`,也不应有 `etcd does not confirm that node …` 的 ERROR;
   - login 不应有 `code=17`。
4. 红了怎么办:
   - 编译失败或断言失败:首错原文交回;
   - 冒烟出现 `etcd does not confirm that node …`:etcd 里的注册与镜像对不上,或者读失败(看行尾的 `err`)。把这一行连同前后 20 行交回。这种情况下玩家会像修复前一样被 17 挡一个屏障:安全,但等于修复没生效。
5. 主分支 CI 的「Go 全模块门禁」每次推送也会跑这些单测。12-10 事故报告 §8.7 记了它此前连红两周没人看,推送后要看这一项的结果。

### 6.4 本文证据的完整性

本文引用的 9 份日志逐个数过 NUL 字节,都是 0。当天多次蓝屏,宕机前写的文件可能被清零,所以先核过证据完整。12-10 23:37、23:40 与 12-11 00:31 又宕了三次,§5.7 的代码写在 22:11,事后数过改动的 4 个 Go 文件,NUL 都是 0,`gofmt -l` 无输出。

### 6.5 单测清单(`owner_replaced_test.go`)

- `TestEnterScene_ReplacedOwnerBarrierCountsFromSuccessorRegistration`:本次的形态。没有消失记录,现任实例在册满一个屏障,etcd 证实这条注册没换过,第一次进场就接管,铸新 epoch。
- `TestEnterScene_ReplacedOwnerRecentSuccessorRegistrationHoldsBarrier`:在册不满一个屏障,回 17,一个字节不改,不打 etcd。
- `TestPlayerLocationOwnerReplacedBarrierStartsAtTheEarlierEvidence`:a、b 三种先后组合。
- `TestRegistryMirrorRegisteredSinceOnlySurvivesTheSameKeyIncarnation`:watch PUT 与 fullSync 两条路径,同键、同修订号、同实例沿用起点;换修订号、换实例、修订号为 0 时重记。
- `TestPlayerLocationOwnerReplacedRegistrationEvidenceNeedsEtcdConfirmation`(2026-12-10 晚加,§5.7):镜像都说「现任实例已在册三个屏障」,只变 etcd 给出的注册表与证据 a,共 8 个子用例:
  - etcd 里还是同一条:接管;
  - 键删了又建、换了实例、这个号已不在册、同号两条:不接管,屏障从这次复核起算,并请求重同步;
  - 读不到 etcd:不接管,不请求重同步;
  - 对不上而消失记录还在屏障内:不接管;
  - 对不上而消失记录已满一个屏障:照证据 a 接管。
- 子用例「旧实例仍挂在别的键下(失租后以新号重注册,进程还活着)」改名为「…(镜像里任何键登记着它都算在册)」。C++ 失租重注册不换号,原名写的是协议里不存在的情形。

## 7. 遗留与后续

### 7.1 【待验证】12-10 晚的补丁与本包单测

见 §6.2、§6.3。12-09 的修复已有实机证据(§6.1);12-10 晚补的 etcd 证实和本包全部单测,要等 Gemini 跑完才算验证过。

用旧二进制(`17b25fe83` 之前)时的绕法:第一次被拒之后等 20 秒再进。重启后先等再进没有用,因为旧代码从第一次进场才开始计时。

### 7.2 【残余,不修】别的 zone 的位置没有证据 b

本进程没有那个 zone 的镜像,走注册表直读,只拿得到此刻的注册,拿不到「从什么时候起连续在册」。要有 b,得让注册带上启动时刻,属于 C++ 注册契约变更。跨 zone 的被顶替持有者只在跨 zone 交接中途崩溃时出现,不值得为此改契约。

### 7.3 【残余,不修】scene_manager 起来不满 20 秒时进场仍会被挡

最多挡到它起来满 20 秒。b 的起点不早于本进程第一次看到注册,这是安全性要求的下限。

### 7.4 【不改】17 在客户端表现为 3023

改它要改客户端契约(两版同批)。本次只修根因,修好后正常重启路径不再出现 17。

### 7.5 【环境,不属本仓代码】本机频繁蓝屏

System 日志当天 00:00–19:31 记了 28 次 Kernel-Power 41。上午 10:56 那次就是本次旧进程消失的直接原因,11:31 又宕了一次。机器稳定性不属本仓代码问题,这里只登记。

### 7.6 【顺带看到,已查:不是 Kafka,是铸造后等落盘确认,按设计】接管那次 EnterScene 用了 1019.6ms

现象:11:14:18.257(`GetPlayerHomeZone` 返回)到 11:14:19.209(scene_manager 本次启动后第一次打出 `kafkacmd: control-plane command topic contract`)之间约 950ms 没有任何日志,随后 11:14:19.253 推出第一条 RoutePlayer。复盘时猜是启动后第一次发 Kafka 命令的懒加载,没查。与本缺陷无关。

2026-12-10 另开窗口查过,结论如下。

- **约 950ms 花在铸造 owner_epoch 之后等 Redis 确认落盘(`WAITAOF`),不在 Kafka**。
  - 这次进场是接管,要铸一个新代次。铸出的值取当时的墙钟毫秒:`owner_epoch=1796832858258` 换算过来是 11:14:18.258,紧跟在 `GetPlayerHomeZone` 返回之后。
  - 铸造脚本和 `WAITAOF 1 0 2000` 在同一条连接上发,确认落盘之后才许推路由([zone Redis 回退防护](../design/zone-redis-regression-guard-20261022.md) §4.3.2 G3b)。本机 Redis 每秒刷一次盘(`appendfsync everysec`),所以要等 0～1 秒,这次等了约 950ms。本轮启动日志里有 `[OwnerEpochMint] WAITAOF enabled: numlocal=1 numreplicas=0 timeout=2s pool=130`。
  - `kafkacmd: control-plane command topic contract` 是组第一条命令消息时才打的日志(读两个环境变量,整个进程只打一次),等待结束之后才轮到它。它前面 950ms 没有日志,是因为等落盘这一段本来就不打日志。
  - 第一次 Kafka 写入本身只用了 44ms(19.209 → 19.253)。
- **「启动后第一次才慢」是巧合**。本机每轮启动后只有第一次进场要铸造(旧进程被顶替,走接管)。之后的换图和重连都落在同一个节点上,不铸造,也就不等。
- **四轮启动都对得上**。本轮日志已归档在 `run/logs/go_services/archive/20261210-081605-702/`,另三轮在同级归档目录与当前日志里:

  | 启动轮次(本机时间) | EnterScene 总耗时 | 铸造之前 | 铸造 → 组出第一条命令(等落盘) | 第一次 Kafka 写入 |
  |---|---|---|---|---|
  | 12-09 11:14(本次) | 1019.6ms | 约 22ms | 951ms | 44ms |
  | 12-10 08:30 | 171.0ms | 约 26ms | 97ms | 47ms |
  | 12-10 08:47 | 666.7ms | 约 28ms | 592ms | 43ms |
  | 12-10 11:54 | 465.9ms | 约 23ms | 403ms | 39ms |

  等待在 0～1 秒之间散开,与设计 §4.3.3 的推断(单实例平均约 0.5s、最坏约 1s)一致。同期 72 次不铸造的进场都在 21～45ms。只有 4 个样本,不是压测结论。
- **不做 Kafka 启动预热**(12-10 原写「代码不改」;12-11 另有与预热无关的改动,见本节末条):
  - 省不了多少:第一次写入用了 39～47ms;连接是热的时候,整次进场(含这次写入)才 21～31ms。所以第一次最多多付二三十毫秒,一个进程只付一次。
  - 预热也留不住:kafka-go 的连接空闲 30 秒就回收(v0.4.50 `Transport.IdleTimeout` 默认值)。不铸造的 72 次进场里,距上一次推路由不到 30 秒的 50 次是 21～31ms,超过 30 秒的 22 次是 36～45ms,两组不重叠。也就是没有流量时每隔 30 秒就要重新建一次连接,多约 16ms;有持续流量时连接一直是热的。这一条按 30 秒这个分界推断,没有抓包。
  - 等落盘这一段是设计要的:新代次确认落盘之后才能交给节点。代价的估算和否决掉的方案(组提交等)在设计 §4.3.3,这里不重开。
- **下次怎么认**:`rpc_slow` 的 EnterScene 多出 0～1 秒(高可用 0～2 秒),而这次进场换了持有者(首次登录、跨节点、跨 zone、接管)时,先看 `scene_manager_enter_scene_stage_seconds{stage="update_loc"}` 与 `scene_manager_owner_epoch_mint_durable_seconds`(本机 `:9150/metrics`),不要按紧跟其后的第一行日志归因。
- **没做到的**:这次没有取到上面两个指标的读数(进程已退出,指标不落盘)。归因靠的是代次里带的铸造时刻、日志时间戳和代码顺序:`placePlayerLocationCtx` 读完墙钟(`NowMs`)紧接着就发铸造管线(`EvalAndConfirm`,即 EVAL + WAITAOF),管线返回之后到组出第一条命令之间只有毫秒级的 Redis 调用。所以「代次里的时刻 → 那行契约日志」这一段就是管线的往返。
- **2026-12-11 补**(均未编译、未测试,交 Gemini):
  - 每次铸造确认落盘成功记一行 INFO `[OwnerEpochMint] player=… epoch=… zone=… durable confirm round trip …ms (mint EVAL + WAITAOF)`。
    下次直接从日志读这段等待,不用再靠代次里的时刻倒推,上一条「没做到的」由此补上。
  - 通读 Kafka 写入路径时另查出几处问题:命令 topic 分区对不上时把命令写进没人读的分区、却回成功;scene_manager 与 match 的生产者、
    C++ 客户端和 broker 都会自动建 topic,一建就是 1 分区;C++ 的 `anomaly_alert_topic` 没有任何建立方。与这次的慢无关,已当场修,
    见[命令 topic 设计 §10](../design/control-plane-topic-partitioning-20260908.md)。
  - 要不要改 `appendfsync always` 已定:不改。高可用下它省不掉等副本上报的那段,还把刷盘放进 Redis 主线程。
    理由见[回退防护设计 §4.3.3](../design/zone-redis-regression-guard-20261022.md)「不改 `appendfsync always`」。

### 7.7 【顺带看到,已查:没碰红线】`[PlayerPet] Species row missing … pet_table_id=1`

这名角色有一只 `pet_table_id=1` 的宠物(`pet_id=6028340356147206913`),当前宠物表里找不到这一行:上午那轮 scene 日志出现 6 次,本轮 1 次。代码按设计保留实例、拒绝召唤、只告警。与本缺陷无关。

同日另开窗口按 AGENTS §13「策划删表 ID 红线」查过,结论如下。

- **1 号是灵狐,原来的起步首宠,按开发期删法删掉的**:
  - 12-01 `acd6436fb` 删了 12 只弃用旧宠(1、4、5、7、9、11、13、14、15、19、21、22 号),同一次提交从台账 `tools/data_table_exporter/state/permanent_ids/pet_ids.txt` 删掉这些 id,提交说明写了理由,起步首宠改成 6 号绛铃。
  - 这正是 data/AGENTS.md「行 id 只增不删」给开发期留的删法。项目未上线,「上线后绝不复用旧 ID」还不适用。Pet 表也没有位序映射(`*_mapping.json` 里只有 PetCosmetic),不存在位图串味。
- **告警从哪来**:这名本地角色是 12-01 之前建的,领到的起步首宠就是灵狐。
  - 「领过起步首宠」的标记已经置上,不会再补发绛铃。
  - 这只灵狐出战时被排除出战斗快照(`BuildSinglePetBattleSnapshot`),战斗里没有宝宝,其余照常。
  - 本地全量清档后自然消失。清档已排给 Gemini,见 PROGRESS 2026-12-09「玩家数据瘦身第一批」。
- **没有残留引用**:
  - 现行导出表(怪物捕捉、论剑预设、节庆活动、宝宝外观)、C++ / Go / Java 生产代码、客户端代码都不再引用已删的宠物 id。Java 起步首宠也是 6 号。
  - 只有 C++ `turn_battle_engine_test.cpp` 与 Java `SkillCloneBattleEngineTest` 各有一处「技能克隆模式带宝宝要拒绝」用了 1 号。引擎在查表之前就按「带了宝宝」拒绝,用例仍测到本意,不改。
  - 两处 proto 注释还写着已删的宠名,已改成不写死宠名。
- **顺带查到的三处流程问题**(上线前都不违规;提交都已在 origin/main 上,记在这里。导表器拦不住复用的漏洞已补,见下一条):
  - 12-02 `b7932cd60` 又删了 2 号石灵、3 号金猊。台账在同一次提交里删了,但提交说明讲的是节庆地图导航,没写删宠理由,不合「提交说明写明理由」。从同一提交的改动看,是先把论剑预设 201、203 和 4 个可捕捉怪从这两只改到 18 号绯耳灵、12 号苍嶂麟,再删这两只。提交已在 origin/main 上,补不了说明,记在这里。
  - 12-04 `81a89a2b2` 把 12-01 刚删的 21、22 号(葫团团、符小虎)复用给小赤兔、小的卢。上线前允许,但持有旧 21 / 22 号的开发存档会静默变成新种类,正是上线后红线要防的情形。当时台账删掉 id 就忘了它,导表器拦不住复用。
  - 按台账全部历史再查,同样的复用还有一处:CharacterAppearance 11 号。11-23 `b84a5efe7` 删了 1 号炼丹童子、6 号山岳守卫、11 号灵篆书生(写了理由);11-24 `5d96a4f79` 把 11 号给了星阵宗师。外观拥有是位图,位序映射里 11 号还绑在原来那一位上,开发存档里拥有灵篆书生的角色会直接算成拥有星阵宗师。login 按外观字符串挡已删外观,不受影响。
- **已补门禁(2026-12-10)**:
  - 台账多一种行 `retired=<id>`:删行时在同一次提交里把这一行改成它,不再从台账删掉。退役的 id 回到表里,整批不产出(`tools/data_table_exporter/core/permanent_ids.py`)。
  - 回填:`pet_ids.txt` 退役 1–5、7、9、11、13–15、19;`characterappearance_ids.txt` 退役 1、6。21、22 号与外观 11 号现在是在用的新内容,不退役:改回去反而又换一次含义。
  - 带位序的表必须同时声明 `(cfg_ids_permanent)`,没写就拒绝导表(`core/schema_proto.py`)。原来只有 Mission、Reward 两张没写,已补上,并按现行表建了台账 `mission_ids.txt`、`reward_ids.txt`。
  - 规则见 data/AGENTS.md「行 id 只增不删」与 `docs/rules/bit-storage-and-table-ids.md` §3.2;用例在 `test_permanent_ids.py`、`test_schema_proto.py`。

### 7.8 【顺带看到,符合预期】gate 丢弃投给旧 gate 实例的踢线命令

11:13:55.515,login 替换宕机前的旧会话时,踢线命令带的是旧 gate 实例 `9e6e32c0…`,新 gate `4a645330…` 按 `target_instance_id` 防僵尸规则丢弃(AGENTS §7 第 2 条)。符合预期。

### 7.9 【未评估】本地停服脚本是强杀

`cpp_nodes.ps1 -Command stop` 用 `Stop-Process -Force`,scene 不做退出存盘、不释放资格:会丢最后一次存盘之后的进度,也会留下资格。是否改成先排空再停,不在本次范围,未评估。本次修复之后,它不再导致重启后进场被挡。

## 8. 教训

1. **残余要按真实运行形态估频率**。「副本重启后最多多等一个屏障」在设计时像是少见情形,但本地每次都是整组重启,旧进程又总是非正常消失,于是成了必现。
2. **保护性等待的起点,取手里最早而又仍然安全的证据**。不要只认「本进程亲眼所见」。能用别的事实证明「那之前就已经不在了」(这里是 etcd 占位键的先后顺序),就该用。
3. **服务端区分了「可重试」与「失败」,到客户端却合成同一个码**。排查要从 login 的 `EnterGame failure tip sent` 倒查 scene_manager 的拒绝码,再查 `[OwnerReplaced]` 日志。
4. **查日志先对齐时区和取证范围**:
   - C++ 日志行是 UTC+8,文件名是 UTC,Go 日志是 −05:00;
   - 6008 记的关机时间不是宕机时刻;
   - 宕机那轮的 C++ 日志文件修改时间停在进程启动时(进程没关文件),不能用修改时间判断它何时停;
   - Go 服务日志每次启动都重写,上一轮的看不到(本次上午那轮就查不到了)。要留证据,得在重启前拷走,或者像本文这样把原文摘进附录。
     已修(2026-12-09):`go_services.ps1` 与 `cpp_nodes.ps1` 起实例前先把上一轮的 stdout / stderr 挪进 `run/logs/<go_services|cpp_nodes>/archive/<启动时刻>/`,见 [log-management.md](log-management.md)「上一轮的启动器日志」。
5. **凭镜像里的事实放行,放行前要向 etcd 证实这件事本身**。12-09 加证据 b 时只复核了「旧实例不在册」,没有复核 b 自己依赖的「现任实例这条注册没换过」,12-10 晚重审才补上(§5.7)。安全论证里每一条默认成立的前提,都要问一句它的来源会不会过时。

## 9. 证据索引

| 来源 | 内容 | 说明 |
|---|---|---|
| `bin/logs/cpp_nodes/scene.20261209-141304.luyuan.32412.log` | 旧 scene(`7a700b89…`),09:13:04–10:56:44 | 时间戳 UTC+8;文件修改时间停在 09:13 |
| `bin/logs/cpp_nodes/gate.20261209-141301.luyuan.38304.log` | 旧 gate,止于 10:56:46.980 | 同上 |
| `bin/logs/cpp_nodes/scene.20261209-161216.luyuan.39396.log` | 新 scene(`6017ade5…`),节点号认领、玩家入场 | 时间戳 UTC+8 |
| `bin/logs/cpp_nodes/gate.20261209-161213.luyuan.39588.log` | 新 gate(`4a645330…`),断线、丢弃旧实例命令 | 时间戳 UTC+8 |
| `run/logs/go_services/{scene_manager,login,player_locator,data_service,db}.{stdout,stderr}.log` | 本轮 Go 服务,11:12 起 | 当时每次启动重写;2026-12-09 起下次启动会挪进 `run/logs/go_services/archive/<启动时刻>/`。关键原文已摘入附录 A |
| `run/logs/go_services/archive/20261210-081605-702/` | 事故那一轮(12-09 11:12 起)的 Go 服务日志,12-10 08:16 启动时归档 | 旧二进制;`code=17` 8 次、3023 8 次(§6.1) |
| `run/logs/go_services/archive/20261210-084545-536/`、`20261210-090644-158/`、`20261210-091823-480/` | 12-10 三次整服重启后的进场 | 新二进制;scene_manager 按证据 b 放行的 INFO 各 1 条(§6.1) |
| `run/logs/game-launcher/20261209-091208-116/`、`20261209-111123-133/` | 上午、11:11 两轮 `start_game.ps1` 的启动记录 | `launcher.log` |
| Windows System 日志 | Kernel-Power 41(带 BugcheckCode)、EventLog 6008 | `Get-WinEvent -FilterHashtable @{LogName='System'; Id=41,6008}` |
| `mmorpg-client` `GameClient.cs`、`GameClient.RoleSwitch.cs` | 3023 回选角与 `MaxEnterReselects = 3` | 客户端 2026-11-12(`2978c8071`)起的行为 |

## 附录 A:关键日志原文

时间已换成本机时间(UTC−5)。去掉了 trace / span、请求签名与无关的周期统计,长行截断。

上午那一轮(旧 scene / 旧 gate,原始时间戳是 UTC+8 的 22:15–23:56):

```
09:15:54.233 [old scene] INFO  [ReleaseFence] session-ended release: player 8545318271738224235 is not held by this node; reading the holder qualification for a credential mark (expected_owner_epoch=1796823038926)
09:15:54.235 [old scene] WARN  [ReleaseFence] session-ended credential: player=8545318271738224235 owner_epoch=1796823038926 fence_epoch=1796823038926 fence_state=H fence_this_instance=0 qualification=no_qualification; no qualification of this instance for this owner_epoch, not writing
09:16:34.161 [old scene] INFO  [ExitRelease][FenceConfirm] player=8545318271738224235 epoch=1796825793888 result=fence_confirmed
09:16:34.441 [old scene] INFO  HandleEnterScene: player 8545318271738224235 entered scene_id=96988212743929856
09:16:34.448 [old scene] INFO  Player logged in entity=4294967296 enter_gs_type=LOGIN_FIRST
10:56:31.529 [old scene] INFO  [RedisSystem] Periodic save cycle attempted 1 saves (online=1)
10:56:44.583 [old scene] INFO  [RpcChannel] summary started=0 ok=0 ...   (本文件最后一行)
10:56:46.980 [old gate]  INFO  metric=gate_spectate subscribers=0 ...      (本文件最后一行)
```

重启后(新 scene 原始时间戳是 UTC+8 的 12-10 00:12):

```
11:12:25.178 [new scene] INFO  Claiming global node-id allocation: SceneNodeService.rpc/allocated/node_type/3/node_id/1
11:12:25.222 [new scene] INFO  Global node-id allocation acquired: SceneNodeService.rpc/allocated/node_type/3/node_id/1
11:12:32     [scene_manager] service starting service=scene_manager version=dev commit=921f7e89ce37-dirty build_time=2026-12-07T05:13:31Z go_version=go1.27.2
11:12:32.618 [scene_manager] info  [LeaderCandidacy] Zone registry is readable from etcd; campaigning for leadership: zone=1
11:12:32.618 [scene_manager] info  [LoadReporter] full sync: 1 nodes, 1 zones, rev=164884
```

进场过程(Go 日志按 `@timestamp`,C++ 日志已换算):

```
11:13:53.780 [login.stdout.log] info  Login start: account=dev_01 sessionId=131073
11:13:55.507 [login.stdout.log] info  [login-kick] kicked replaced session after commit: player=8545318271738224235 old_session=131074 old_gate=1 old_instance=9e6e32c0-f509-4c9e-ae31-8af6bc2f67c4 new_session=131073 new_instance=4a645330-d49e-4972-a83e-9aa0eb664adb generation=1796832835467
11:13:55.513 [login.stdout.log] info  [travel] EnterGame player=8545318271738224235 decision=replace does not specify destination (ZoneId=0); scene_manager decides from location gate_zone=1
11:13:55.515 [gate] WARN  Kafka command stale instance ignored. field=target_instance_id, target=9e6e32c0-f509-4c9e-ae31-8af6bc2f67c4, current=4a645330-d49e-4972-a83e-9aa0eb664adb, node_id=1, topic=gate-cmd_g2, sampled_total=0
11:13:55.523 [scene_manager.stdout.log] info  [OwnerReplaced] holder instance is gone from etcd while node 1 is now registered by instance 6017ade5-b3c2-41d6-967b-e822128d3279; reentry barrier 20s starts now: player=8545318271738224235 zone=1 holder_instance=7a700b89-1708-4daf-9c4e-ec2a522ce219 owner_epoch=1796825793888 suppressed=0
11:13:55.524 [login.stderr.log] error EnterGame apply session failed [PlayerId=8545318271738224235]: scene_manager rejected EnterScene for player 8545318271738224235: code=17 msg=location owner process was replaced by a new process reusing its node id; reentry barrier not elapsed, retry
11:13:55.527 [login.stdout.log] info  EnterGame failure tip sent [PlayerId=8545318271738224235 session=131073 stage=apply gate=1 tip=3023]
11:13:56.485 [login.stderr.log] error EnterGame apply session failed ... code=17 ...   (第 2 次,同上,session=131073)
11:13:57.235 [login.stderr.log] error EnterGame apply session failed ... code=17 ...   (第 3 次)
11:13:57.924 [login.stderr.log] error EnterGame apply session failed ... code=17 ...   (第 4 次)
11:13:57.935 [gate] INFO  Client disconnected, session_id=131073, player_id=8545318271738224235, peer=127.0.0.1:39509, session_found=1, scene_node_id=0, scene_notified=0, exit_reason=EXIT_GAME_REASON_DISCONNECTED, remaining_sessions=0
11:13:57.939 [player_locator.stdout.log] info  SetDisconnecting: player=8545318271738224235 session=131073 version=6 ttl=30s
11:14:03.289 [login.stdout.log] info  Login start: account=dev_01 sessionId=131074
11:14:04.732 [player_locator.stdout.log] info  Reconnect: player=8545318271738224235 new_session=131074 gate=1 version=7 login_generation=1796832844730
11:14:04.744 [login.stderr.log] error EnterGame apply session failed ... code=17 ...   (第 5 次,session=131074)
11:14:05.767 [login.stderr.log] error EnterGame apply session failed ... code=17 ...   (第 6 次)
11:14:06.536 [login.stderr.log] error EnterGame apply session failed ... code=17 ...   (第 7 次)
11:14:07.179 [login.stderr.log] error EnterGame apply session failed ... code=17 ...   (第 8 次)
11:14:07.187 [gate] INFO  Client disconnected, session_id=131074, player_id=8545318271738224235, peer=127.0.0.1:39735, session_found=1, scene_node_id=0, scene_notified=0, exit_reason=EXIT_GAME_REASON_DISCONNECTED, remaining_sessions=0
11:14:16.827 [login.stdout.log] info  Login start: account=dev_01 sessionId=131075
11:14:18.230 [player_locator.stdout.log] info  Reconnect: player=8545318271738224235 new_session=131075 gate=1 version=12 login_generation=1796832858229
11:14:18.233 [login.stdout.log] info  [travel] EnterGame player=8545318271738224235 decision=reconnect does not specify destination (ZoneId=0); scene_manager decides from location gate_zone=1
11:14:18.242 [scene_manager.stdout.log] info  [OwnerReplaced] Location owner process was replaced by a new process reusing its node id and the reentry barrier elapsed; treating as unowned: player=8545318271738224235 zone=1 node=1 scene=96988212743929885 owner_epoch=1796825793888 gate_zone=1 target_zone=0
11:14:19.253 [scene_manager.stdout.log] info  Pushed RoutePlayer to Kafka gate-cmd_g2/1 for player 8545318271738224235 (gate 1) -> node 1 home_zone=1 owner_epoch=1796832858258 login_generation=1796832858229
11:14:19.255 [scene_manager.stdout.log] info  Player 8545318271738224235 entered scene 96988212743929856 on node 1 (zone 1, home_zone 1, owner_epoch 1796832858258)
11:14:19.256 [scene_manager.stderr.log] slow  rpc_slow latency_ms=1019 method=/scene_manager.SceneManager/EnterScene slow_threshold_ms=500
11:14:19.257 [login.stdout.log] info  EnterGame complete (decision=1) playerId=8545318271738224235
11:14:19.323 [new scene] INFO  [ExitRelease][FenceConfirm] player=8545318271738224235 epoch=1796832858258 result=fence_confirmed
11:14:19.553 [db.stdout.log] info  /playerstore.PlayerStore/LoadAndClaim - player_id=8545318271738224235 owner_epoch=1796832858258 binary_schema_gen=1 duration=231.4ms
11:14:19.586 [new scene] WARN  [PlayerPet] Species row missing;recalculation skipped: player_id=8545318271738224235 pet_id=6028340356147206913 pet_table_id=1
11:14:19.595 [new scene] INFO  HandleEnterScene: player 8545318271738224235 entered scene_id=96988212743929856
11:14:19.603 [new scene] INFO  Player logged in entity=4294967296 enter_gs_type=LOGIN_RECONNECT
```

System 日志(`Get-WinEvent`,本机时间):

```
09:03:47 Kernel-Power 41  BugcheckCode=0xEF    09:03:54 EventLog 6008 上一次 9:01:07 AM 的关闭是意外的
10:58:15 Kernel-Power 41  BugcheckCode=0xEF    10:58:23 EventLog 6008 上一次 10:55:55 AM 的关闭是意外的
19:30:47 Kernel-Power 41  BugcheckCode=0xEF    19:30:54 EventLog 6008 上一次 11:31:23 AM 的关闭是意外的
```
