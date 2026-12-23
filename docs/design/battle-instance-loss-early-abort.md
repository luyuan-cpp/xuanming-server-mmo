# 战斗进程失效的提前作废与作废通知

> 状态：2026-11-11 起草并定案，11-12 服务端与客户端代码写完，**未编译、未测试，待 Gemini 验证**（第 12 节）。Java 版待做。
> 2026-12-10 补「建房结果未知」的触发与启动顺序（事故 A2，见 4.1、第 7 节、第 9 节末尾与第 12 节第 9 条）：**未编译、未测试，待 Gemini 验证**。
> 2026-12-11 补：故障演练查出「战斗服崩溃后立刻重启，死实例的注册过期之前开不出新局」，建房前的能力查询失败也熔断该实例，同日第二轮改为递增熔断、认定换了实例的不再选（第 9 节末尾）；第 7 节末尾补按新实例就绪起算的作废时长口径；演练做成脚本（第 12 节第 10 条）。**未编译、未运行，待 Gemini 验证。**
> 关联：场景服冻结到期与续冻见 [turn-battle-gap-closure.md](./turn-battle-gap-closure.md) §11；截止作废先取证（B5）见 [cross-zone-matchmaking.md](./cross-zone-matchmaking.md) §13.3；缺口 e2e-3 见 [turn-based-battle-server.md](./turn-based-battle-server.md) §22.6；作废时释放道具见 [battle-item-reservation.md](./battle-item-reservation.md)；近期战斗结果见 [battle-result-recovery.md](./battle-result-recovery.md)。

## 1. 改之前的问题

战斗服进程在打的过程中崩溃，玩家不会被永远卡住，但要等很久，而且全程没有任何提示。

| 环节 | 改之前的规则 |
|---|---|
| 截止时刻 | 成局时刻 + 120 秒备战预算 + 模板战斗时长（缺省 180 秒，上限 3600 秒） |
| 场景服冻结 | 截止 + 2 分钟后到期；之后每 30 秒向匹配服查终局，作废才解冻，最晚截止 + 17 分钟强制解冻 |
| 匹配票 | 截止 + 60 秒后才向原实例取证，有证据写作废；没证据等到截止 + 11 分钟 |
| 玩家看到的 | 只有直连断开；补签一直失败；场景服解冻时什么也不推 |

缺省模板在开打第 1 分钟崩溃，玩家要到成局后约 7~20 分钟才能再排；长模板最长一个多小时。

提前不了的原因：

1. 取证只在截止 + 宽限之后才做。
2. 注册中心摘除很慢：节点 etcd 租约当时是 180 秒（2026-12-22 改回 60 秒）。
3. 生产推荐的 Agones 形态下，GameServer Pod 是 `restartPolicy: Never`。进程崩溃后 Pod 很快被删，原 IP 连上去只会超时，原有的两种证据都拿不到。
4. 作废不给场景服投递任何东西，场景服只能等冻结到期后自己来问。
5. 参战者没有「本局作废」的客户端契约：`eBattleOutcome` 没有作废值。

## 2. 目标与边界

- **G1**：原执行进程确认已不在时，约 1 分钟内写下这一局唯一的作废决定（ABORT）。
- **G2**：任何来源的 ABORT 落库后，参战者几秒内解冻、删锁、放回道具预留。
- **G3**：客户端收到明确的「本局作废」。

不做的：

- 不改截止作废的硬上限和场景服的续冻上限，它们继续兜底。
- 不做「租约过期就判死」：etcd 或 TiDB 抖一次，全服在打的局会一起作废。
- 整机失联、Pod 卡在 Terminating 时拿不到确定证据，仍走截止兜底（第 8 节）。
- 观战侧不变。

## 3. 总览

- **A 匹配服提前作废**（第 4 节）：补签问不到原实例时把这一局记为可疑 → 向原实例取证 → 同一个实例两次「已不在」的观察相隔不少于 30 秒 → 逐局在锁内写 ABORT。
- **B 作废送到场景服**（第 5 节）：写 ABORT 的同一事务里给每名成员写一份「作废结算」 → 走现有个人发件箱和收件箱 → 场景服短路应用 → 存档确认后解冻、删锁、推 `BattleEndS2C`。
- **C 客户端契约**（第 6 节）：`eBattleOutcome` 追加 `BATTLE_OUTCOME_VOID = 4`。

## 4. A：匹配服提前作废

代码：`go/match/internal/logic/global_instance_loss.go`（可疑表、取证循环、按实例的复核记录器）、`global_deadline_evidence.go`（一次观察）、`go/match/internal/authority/instance_gone.go`（锁内提交）、`go/match/internal/battlepods/`（查 Pod）。

### 4.1 什么时候开始怀疑

- **补签**：`globalRequestBattleTicket` 向原实例的查询失败，或回了空包，就把这一局记进本副本的可疑表。直连一断，参战者的客户端会立刻补签，在线玩家几秒内触发。
- **发房收尾**：`globalAbortPrepared` 没能证明原实例不会建房时同样记入。
- **建房结果未知**（2026-12-10 补，事故 A2）：建房途中战斗服崩溃的局停在 state 2/3，参战者没拿到过战斗服地址，不会来补签，上面两条都触发不到，改之前只能冻到权威截止（事故那一局 32 分钟）。补两处：
  - `runFormationGather` 的建房请求没成时记入。不补这一处，第一次怀疑要等工作租约到期后的恢复，最长多等 120 秒。准入拒绝、业务拒绝也走这里，第一次取证原实例应答就撤出，多一次只读查询。
  - `runGlobalFormation` 恢复时向原实例查询失败，或回了空包（原地址上应答的不是原实例）时记入。匹配服重启后可疑表是空的，没建成的局靠它重新触发。回了 UNKNOWN 但回显了原实例号（同一 battle_id 记着别的操作）说明原实例还活着，不记。记可疑放在这一轮的 `Unknown` 之后，本轮对成局行的写做完了再让取证循环看到它。

启动顺序（2026-12-10 补）：可疑表在取证循环跑过第一轮之前不收（没起循环的进程里表只进不出）。恢复循环 500 毫秒一拍，取证循环 1 秒一拍，匹配服重启后恢复第一拍记下的可疑局会被丢掉，要等下一次工作租约到期（120 秒）才再记。所以 `StartBattleInstanceLossWatcher` 先同步跑一轮空表把可疑表开好再起循环，`main` 里它排在 `StartMatcherLoop` 之前；两处各有一条按源码结构核对的测试。

可疑表在内存里，按 battle_id 去重，上限 16384。副本重启会丢：没建成的局由工作租约到期后的恢复再触发，已开打的局由下一次补签或重登再触发，最差回到截止兜底。两条发布轨道的副本都跑取证循环：可疑表只由本副本自己记下的局驱动，而全员金丝雀的对局只会向金丝雀副本补签。

不拿注册中心摘除当触发（租约过期才摘，太慢），也不做全量巡检（截止作废已经兜底）。上面两处只在本来就要推进这一局的路径上顺带记一笔，不新增扫描。

评审时否决的做法（2026-12-10）：

- **排队状态轮询（`GetQueueStatus`）时触发**：客户端每 3 秒轮询一次，是最热的读路径；这类局已有恢复循环按工作租约逐局推进，再加轮询触发等于按玩家数放大的全量巡检。
- **拨号失败（`discovery.DialEndpoint` 出错）时触发**：它底下是 `grpc.NewClient`，不建连，只在地址写坏时出错；地址写坏的局取证循环同样拨不出去，永远拿不到证据，只会在可疑表里空转到截止。原实例不可达表现为查询失败，已在上面覆盖。

### 4.2 一次观察认什么

一次观察的结论是**实例级**的：战斗服的实例号每个进程生成一次，同一个实例上的各局看到的是同一个事实。

「这一次观察说原进程已不在」只认三种：

- **E1**：原地址上应答的是另一个实例（查询成功，但回了空包）。
- **E2**：原地址的 TCP 端口当场拒连，**并且**注册中心已同步、原实例已不在册。
- **E3**：K8s 里战斗服所在命名空间已经没有**存活**的 Pod 持有原 IP：按 IP 列出的 Pod 为空，或都处于 `Succeeded` / `Failed`（kubelet 已确认容器全部终止）。`Running`、`Pending`、`Unknown`、正在 Terminating 的都算存活。

原实例亲口应答（查询回显了它自己的实例号），不论这一局是什么状态，都说明它还活着，这时另外三样说什么都不作数。超时、黑洞、gRPC 报错、只是注册中心查不到，都算判不了。

和最初方案的两处不同，都是落码时为了「确定」收紧的：

- **E2 保留「已不在册」的要求**。只凭拒连不够：Windows 监听队列满、防火墙按 REJECT 配置时，活着的进程所在地址也会回 RST，而它还持有租约，玩家还连着它在打。代价是进程崩溃后不重启、Pod 又还在的情形（本机开发最常见）要等租约过期，约 1.5 分钟（2026-12-22 前租约 180 秒，约 3.5 分钟）。重启过的进程走 E1，Agones 走 E3，都不受影响。（2026-12-22 补：同一台机器上还有别的 C++ 节点时，它们几秒内就撤掉死进程的登记，这种情形降到约 1 分钟，见 [cross-zone-scene-travel.md](cross-zone-scene-travel.md) §11.9。）
- **截止之前只做只读查询**（`queryOriginalInstance`）。截止作废用的那一次交互会先发 `DestroyBattle`，它给还没有房间的原操作立拒收墓碑；截止之前建房可能还在途，补签又是客户端随时能触发的，照搬会把本来建得成的战斗作废掉。

### 4.3 复核规则（唯一的时间判据）

- 同一个实例要有两次相隔不少于 **30 秒**的「已不在」观察（不必同种），期间它没有亲口应答，才算确认。期间只是没问到不清零。
- 复核按实例记（`instanceLossTracker`），同实例的各局共用：一台战斗服崩溃，它上面的几千局只需要两次取证。实例号不会复用，确认之后不再取证，其余各局直接作废。
- 30 秒要盖住原进程停止应答之后还可能提交终局的最长时间：战斗服停机先停听、再排空并补提交（`kShutdownDrainBudget`，15 秒），排空结束前发出的最后一次提交还有 10 秒调用期限（`kDefaultGrpcCallDeadlineMs`），余量 5 秒。常量是 `authority.InstanceGoneSettleMs`，`TestInstanceGoneSettleCoversBattleShutdownDrain` 读 C++ 源码核对。
- 取证节拍：复核排在第一次观察之后满 30 秒；到点没问到按 5 秒重试；一直判不了从 5 秒翻倍退避到 30 秒。

### 4.4 提交

- 取证在事务外，事务里只复核。`AbortInstanceGone` 沿用截止裁决的锁序（全员原 P → formation → 原票），锁内先复读终局，再核对原操作与原实例和证据一致、原件归自动路径裁决。
- 写入只走 `commitAbortTx`，终局来源是 `MATCH_BATTLE_COMPLETION_SOURCE_MATCH_INSTANCE_GONE_ABORT = 7`，计 `match_global_flow_total{stage="terminal",outcome="abort_instance_gone"}`。
- 截止之前之后都可以写。不要求工作租约：建房目标在提交点写定，战斗服只接发给自己实例号的建房请求，原进程不在就不可能再建成。

### 4.5 截止作废共用同一条复核

截止作废（到期恢复、帮会取消）的取证经同一个复核记录器：

- 实例已确认不在：不再取证，直接给出证据。
- 第一次观察到不在：回新的证据取值 `DeadlineEvidenceInstanceGonePending`。裁决上和判不了一样，只是下一次取证排在 32 秒之后（复核间隔 + 2 秒钟差余量），保证那一次一定过得了复核。
- 原实例亲口应答：清掉这个实例之前的观察。

改之前「拒连 + 已摘除」会立即作废，在战斗服重注册失败、排空补提交的 15 秒里可能抢先。

### 4.6 E3 的部署

- 清单 `deploy/k8s/manifests/go-svc/match-battle-pod-reader-rbac.yaml`：专用 ServiceAccount `match`，只限本命名空间的 pods `list`。`match.yaml` 的 Pod 模板写死 `serviceAccountName: match`，`k8s_deploy.ps1` 在 StatefulSet 之前 apply，所有档位都 apply。
- 配置 `GlobalMatch.BattlePodNamespace`：部署脚本按它部署战斗服的命名空间写进 ConfigMap 模板，服务自己的 yaml 不许写。留空就不查 Pod（本机开发）。写错成别的命名空间会让 E3 恒成立，所以只由脚本生成，有契约测试。
- **运维要把这个键抄进 match 的 `runtimeConfigSecret`**（常驻进程读的是它，ConfigMap 只是模板）。漏抄不会拒绝启动，进程会打一行 ERROR `battle pod lookup disabled`，E3 失效。
- 运维约束：不要强删战斗服 Pod，不要手工删 Node 对象。见 [人工 ABORT 手册](../ops/match-formation-manual-abort-runbook.md) §9。

### 4.7 各种情形的结论

| 情形 | 证据 | 结果 |
|---|---|---|
| 容器原地重启、或开发时重启了进程 | E1 | 首次观察后约 30 秒作废（2026-12-22 补：E1 要等新进程监听上。原来它的端口占位还挂在死进程的租约上，最多再等 180 秒；现在启动时就撤销，见 [cross-zone-scene-travel.md](cross-zone-scene-travel.md) §11.9） |
| Agones 下崩溃 | E3（Pod 进 Failed 或被删） | 同上 |
| 崩溃后不重启、Pod 或主机还在 | E2，要等登记消失 | 同机还有别的 C++ 节点时约 1 分钟：它们几秒内就撤掉死进程的登记（2026-12-22，同上 §11.9）；没有时等租约过期，约 1.5 分钟（租约 60 秒 + 30 秒复核）|
| 正常停机（排空不超过 15 秒） | 排空中判不了，之后 E2 或 E3 | 复核时终局已落库或补提交已失败；有终局就不动 |
| 匹配服与战斗服网络分区，战斗服还活着 | 判不了 | 不作废，等截止兜底 |
| 整机失联，Pod 卡在 Terminating | 判不了 | 不作废，等截止兜底 |
| 有人强删 Pod，而进程还活着 | E3 | 作废（手册禁止强删） |
| 客户端自己网络差，误触发了怀疑 | 原实例应答 | 撤出可疑表，不作废 |

## 5. B：作废送到场景服

### 5.1 匹配服：所有 ABORT 都给成员写作废结算

- `commitAbortTx` 在同一事务里按成员写 `match_battle_settlement_source`（`void_settlement.go`），所以六个 ABORT 入口都生效：截止、帮会取消、没建成房、原件不合格、实例失效、人工处置。
- 载荷是作废结算：`BattleSettlementData` 只带 `battle_id`、`player_id`、`outcome = BATTLE_OUTCOME_VOID`、`player_team_index`、`finished_at_ms`、`match_mode`、`battle_config_id`。所在方优先取建房原件里的分边。
- 归属取同一事务里的原票。原票缺失（坏数据）的成员不写，打 ERROR，他的冻结由场景服到期查询兜底。
- 原票仍在 ABORT 事务里直接放回，不等作废入账。
- 票放回之后，作废结算还在发件箱里（`dispatch_state=1`：没入箱，或已入箱、还没确认 APPLIED）的这段时间挡过户（2026-12-07 补上，`role_fence_pending.go`，见 [account-deletion.md](account-deletion.md) §6.2）：原件带着原主人的账号与修订号，过户之后收件箱核原主永远核不过，这一行就永远投不出去。删角不挡，墓碑之后发件箱销成 3。
- 现有个人发件箱只按行状态取件，作废行原样投递，没有另写投递逻辑。

### 5.2 收件箱服务与场景服

- **收件箱服务**（`go/player_inbox/internal/inbox/registry.go`）原先只收胜、负、平三种结局，作废结算会被永久拒收。现在收 VOID，条件是正文只出现上面七个字段。
- **场景服**（`PlayerBattleSystem::ApplyInboxSettlement`）在任何效果路径之前认出 VOID，走 `ApplyVoidSettlement`：
  - 正文出现七个字段之外的任何字段，或身份不符：整笔延后并打 ERROR `battle_void_settlement_malformed`，不当作废也不当结算。
  - 否则释放这一局的道具预留，写一条 VOID 近期战斗结果，返回已应用。
  - **绝不进 `ApplySettlementToEntity`**：那里把 `health` 当战后终值回写，作废正文里的 0 会把血量写成 0。
- 「不带任何效果」三处都按「只许出现哪些字段」判，不逐个列效果字段：以后给结算加新效果时，带着它的作废正文默认被拒。
- `CompleteInboxSettlement` 不改：存档确认后删锁、解冻、推 `BattleEndS2C`（outcome = VOID）、公开结果。
- 场景服冻结到期后的查询保留作兜底。

### 5.3 为什么复用结算链

- 至少一次投递、按（玩家, 战斗）去重、离线补投、与存档同一次提交，都是现成的。
- 战斗结算域每人最多一单在途，作废和结算排在同一条有序邮箱里。
- 另开一种消息要多一套生产、去重和告警。作废在业务上就是「这一局的个人结果 = 没有任何效果」。

## 6. C：客户端契约

- `proto/battle/battle_data.proto`：`BATTLE_OUTCOME_VOID = 4`。只由匹配服的 ABORT 产生，战斗引擎不产出；战斗服冻结终局、匹配服收终局时都拒收它。
- 客户端（`../mmorpg-client`，已改）：
  - 结算面板认出 VOID：标题「本局作废」，说明行代替奖励行。改之前会落进「失败」分支，还列出「HP 0 / MP 0」。
  - 没有战斗上下文时收到作废（重登后才送达）：不弹面板，提示一句。
  - 「无法连接战斗服务器」的三处文案改成中性，不再断言「本局由系统自动出手」。
- 客户端还没有近期战斗结果的界面，所以「列表里显示作废」没有可改的地方。
- robot：两个战斗冒烟把 VOID 判为失败（步骤 `a-battle-voided`）。改之前作废会被当成「收到了终局」而通过。

## 7. 改后的时间线

| 情形 | 改之前 | 改后 |
|---|---|---|
| 崩溃，参战者在线，E1 或 E3 | 崩溃后约 6~20 分钟（缺省模板） | 约 40~50 秒 |
| 崩溃后不重启、Pod 还在（E2） | 同上 | 同机还有别的 C++ 节点时约 1 分钟（2026-12-22 起）；没有时约 3.5~4 分钟 |
| 崩溃，参战者都离线 | 同上 | 有人重登补签时触发；没人回来就和以前一样 |
| 建房途中崩溃（没人拿到战斗服地址），匹配服没重启 | 冻到权威截止 | 建房失败当场记可疑；战斗服重启后（E1）或 Pod 消失后（E3）约 30~40 秒 |
| 建房途中崩溃，匹配服也重启了 | 冻到权威截止 | 恢复循环第一次推进时记可疑（工作租约早已到期，启动后即推进），之后同上 |
| 截止作废、帮会取消、人工处置 | 作废落库后还要等冻结到期再来查 | 落库后几秒 |
| 整机失联 | 截止 + 11~17 分钟 | 不变 |

40~50 秒 = 补签触发几秒 + 复核 30 秒 + 取证与作废事务几秒 + 发件箱节拍不超过 2 秒 + 收件箱与存档确认几秒。

2026-12-11 补（演练口径）：上表 E1 的时长都从「原地址上已经有新实例应答」算起。战斗服崩溃后补起要几十秒（本机用 `start_game.ps1`），这段时间原地址拒连、旧注册还在册，每次观察都判不了（E2 要求已不在册），取证节拍已按 4.3 从 5 秒翻倍退避到 30 秒；新实例就绪后的第一次观察最多再晚 30 秒，加复核 30 秒、到点没问到的重试 5 秒和事务，**按新实例就绪起算的上界约 70 秒**。「建房途中崩溃，匹配服也重启了」一行写的「工作租约早已到期」，指的是匹配服很久以后才重启的情形；两者同时被杀时，新进程要等旧进程持着的工作租约（120 秒）到期才恢复这一局，再加 120 秒。这是口径，不是缺陷，代码不改；演练脚本按这个上界判，并打印实测值（[smoke-only-defect-gates.md](smoke-only-defect-gates.md) 第 7 节 C）。

2026-12-22 补：「补起要几十秒」里原来还藏着一段：新战斗服要先在 etcd 占到原端口才能监听，而占位还挂在死进程的租约上，最多再等 180 秒（本机日志：12-10 两次重启等了 87 秒和 54 秒）。现在同机的 C++ 节点会撤销死进程留下的登记（[cross-zone-scene-travel.md](cross-zone-scene-travel.md) §11.9），新战斗服几秒内就能监听。还在停机排空、补提交终局的战斗服不会被撤：要停止续约、而且它登记的 TCP 端口没有人监听才撤，那个端口到收尾才关，关之前它已经撤掉了自己的租约；两次观察相隔 30 秒的复核也不变。

登记早早消失以后，作废常常发生在新战斗服就绪之前（拒连加已不在册，就是 E2）。演练脚本因此改了一处：「60 秒内开出新局」从作废与就绪里晚的那个算起。原来只从作废算，会把等新战斗服启动的时间也算进去、误报失败。

## 8. 剩余风险

- 整机失联、Pod 卡在 Terminating：仍等截止兜底。
- 强删 Pod 或手工删 Node：靠手册约束。
- 原 IP 被另一个存活的 Pod 占用时 E3 判不了，交给 E1、E2。
- 战斗结算域每人一单在途：上一局的结算还在延后时，本局作废要排在它后面入箱。
- 可疑表与复核记录在内存里：副本重启就丢，只会晚，不会早。
- 误判时（两次观察都错）：原实例之后提交的结果会被拒收，这一局白打，数据仍然一致；复核记录器会打 ERROR `answered after it was confirmed gone`。

## 9. 改动清单

- **proto**：`battle/battle_data.proto`、`match/match_authority.proto`。
- **go/match**：
  - 新增 `authority/void_settlement.go`、`authority/instance_gone.go`、`logic/global_instance_loss.go`、`battlepods/`、`svc/battle_instance_loss.go`；
  - 修改 `authority/terminal_abort.go`、`logic/global_deadline_evidence.go`、`logic/global_match.go`、`config/config.go`、`svc/servicecontext.go`、`match_service.go`；
  - 测试新增四个文件，修改九个。
- **go/player_inbox**：`inbox/registry.go` 与测试。
- **C++**：`scene/battle/system/player_battle.{h,cpp}`、`battle/system/result_commit.h`、`tests/bag_test/player_battle_settlement_test.cpp`。
- **robot**：两个战斗冒烟。
- **部署**：新增 RBAC 清单，修改 `match.yaml`、`k8s_deploy.ps1`、两个契约测试。
- **客户端**：`BattleClient.cs`、`BattleResultPanel.cs`、`BattleScreen.cs`、`BattleUiRoot.cs`、`BattleClientStateMachineTests.cs`。
- **2026-12-10 补（事故 A2，只动 go/match）**：
  - `logic/gather.go`：建房请求没成时记可疑；
  - `logic/global_match.go`：恢复时查询失败或回空包记可疑，放在本轮 `Unknown` 之后；拨号失败不记（Gemini 当天加在拨号分支的那一处已撤掉，理由见 4.1 末尾）；
  - `logic/global_instance_loss.go`：`StartBattleInstanceLossWatcher` 先同步跑一轮再起循环；
  - `match_service.go`：`StartBattleInstanceLossWatcher` 提到 `StartMatcherLoop` 之前；
  - 测试：新增 `logic/instance_loss_suspect_wiring_test.go`（两处记可疑的接线），`deadline_evidence_wiring_test.go` 补启动顺序。
- **2026-12-11 补（故障演练查出，只动 go/match）**：
  - 问题：战斗服崩溃后立刻重启，死实例的注册要等租约过期才消失（本机最长 180 秒）。这期间选点在同机房负载相同时取节点号小的，重启出来的新进程拿到的是更大的号，死实例会一再被选中；建房前的能力查询（`queryOutcomeCapability`）打到原地址，拒连或者应答的是新实例，本局干净失败回队，但不熔断，下一拍又选中它，一局都开不出来，作废的局放出来的人也排不进新局。
  - `logic/gather.go`：能力查询失败时也 `Placement.MarkUnavailable` 这个实例，与「节点不接新房」同一处理。当时留下的代价：熔断 30 秒到期后死实例会再被选中、再失败一次，直到注册过期（同日第二轮已处理，见下）。
  - 测试：新增 `logic/capability_failure_cooldown_wiring_test.go`（按源码结构核对这处接线；行为要连库、场景服和战斗服才跑得起来，靠演练脚本 `tools/scripts/fault_drill_battle_crash.ps1` 的「作废后 60 秒内开出新局」）。
- **2026-12-11 第二轮（按 Envoy 离群摘除的做法定，只动 go/match）**：
  - `internal/battleplace/battleplace.go`：熔断改为递增，时长 = 30 秒 × 连续失败次数，封顶 300 秒（`MaxCooldown`）。熔断期内再报的失败算同一次；建房成功清零；上次熔断结束满 300 秒再出事从 1 计。新增 `MarkGone`：认定登记地址上已是另一个实例时，本副本不再选它；状态 `gone` 进选点指标。
  - `logic/gather.go`：能力查询带了建房操作号却回空包，就是登记地址上应答的已经是另一个实例（`errBattleInstanceReplaced`），这时调 `MarkGone`，别的失败照旧 `MarkUnavailable`。一次观察即作数，与本文 4.3「作废要两次观察复核」不同：认错的代价只是本副本少一台可选的节点。
  - 测试：`battleplace_test.go` 新增递增、同一熔断期只算一次、清零与重来、不再选四条；`capability_failure_cooldown_wiring_test.go` 改为 `TestCapabilityQueryFailureTakesTheInstanceOutOfPlacement`（接线）与 `TestQueryOutcomeCapabilityTellsAReplacedInstanceApart`（桩战斗服四种回包）。
  - 理由与考虑过没做的（取证循环确认实例已不在时也通知选点）见 [smoke-only-defect-gates.md](smoke-only-defect-gates.md) 第 7 节 C「问题 A」。

## 10. 定案（负责人 2026-11-11）

1. 给匹配服加战斗服所在命名空间的只读 Pod 权限，启用 E3。
2. `eBattleOutcome` 追加 `BATTLE_OUTCOME_VOID = 4`，客户端同批改。
3. 截止作废同步改用 4.3 的复核规则。
4. 复核间隔 30 秒，取证节拍 5 秒。

## 11. Java 版

待做，已登记在 Java 仓 `PARITY.md`：客户端契约（VOID）必须同批；作废结算、收件箱校验、场景侧短路、按实例复核的提前作废按 Java 惯用方式实现。

## 12. 验证（全部未执行，交 Gemini）

先生成协议，再按顺序跑。任何一步失败保留完整输出，不要跳过后面的步骤之外的无关项。

1. **协议生成**（仓库根）：`pwsh -File tools/scripts/dev_tools.ps1 -Command proto-gen-run`。客户端要一起生成（`eBattleOutcome.BattleOutcomeVoid`），用默认配置；只验服务端时可加 `-ConfigPath tools/proto_generator/protogen/etc/proto_gen.no-unity.yaml`。
2. **go/match**（工作目录 `go/match`）：
   - `gofmt -l ./internal/authority ./internal/logic ./internal/battlepods ./internal/svc .`（本批文件不得列出）；`go vet ./...`；`go build ./...`。
   - 纯单测：`go test ./internal/battlepods/ ./internal/logic/ . -count=1 -v -run "TestGone|TestApiFailures|TestLookupWithout|TestInstanceLoss|TestCachedPodGone|TestClassify|TestInstanceSightingProbe|TestDeadlineEvidenceProbe|TestOriginalAddressRefuses|TestAskOriginalInstance|TestBattleRegistryOf|TestMain"`。
   - `go test ./internal/authority/ -count=1 -v -run "TestJudgeDeadlineAbortTable|TestInstanceGoneSettleCoversBattleShutdownDrain|TestDeadlineAbort|TestVoidSettlementFor|TestMemberSides"`。
   - 真 TiDB（设 `MATCH_IT_TIDB`、`MATCH_IT_REQUIRE_TIDB=1`）：`go test ./internal/authority/ -count=1 -v -run "TestInstanceGoneTiDB|TestAbortTiDB|TestTerminalTiDBAbortAndCompleteHaveOneWinner|TestAbortWithoutRoomTiDB|TestCommitBattleOutcomeTiDB|TestManualAbort|TestRejectedOriginal|TestReadyTiDB"`，要求 0 跳过。
   - 最后 `go test ./... -count=1`，并加一轮 `-race` 跑 `./internal/logic/`。
3. **go/player_inbox**（工作目录 `go/player_inbox`）：`go vet ./...`；`go test ./internal/inbox/ -count=1 -v -run "TestVoidBattleSettlement|TestBattleOriginal|TestBattleSettlementRegistry"`；再 `go test ./... -count=1`。
4. **robot**（工作目录 `robot`）：`go build ./...`；`go test ./... -count=1`。
5. **C++**（Debug x64，串行 `/m:1`）：先 `msbuild game.sln /m:1 /p:Configuration=Debug /p:Platform=x64`（改了库，必须先重编库），再 `pwsh -File tools/scripts/run_cpp_tests.ps1 -Build`；重点看 `bag_test.exe --gtest_filter=PlayerBattleSettlement*:BattleFreezeHold*`，其中新用例名含 `VoidSettlement`。
6. **部署契约**：`pwsh -File tools/scripts/tests/k8s_migrate_gate.tests.ps1`、`pwsh -File tools/scripts/tests/lobby_authority_render.tests.ps1`、`pwsh -File tools/scripts/tests/k8s_deploy_contract.tests.ps1`。
7. **客户端**：Unity EditMode 跑 `BattleClientStateMachineTests`（新用例名含 `Void`）与战斗相关用例；作废态的结算面板没有效果图，沿用现有面板布局，视觉验收另算。
8. **演练**（本机）：
   - 起一局战斗后 `kill -9` 战斗服并立即重启：约 1 分钟内两个参战者都收到 `BattleEndS2C{VOID}`，之后能再排队；匹配服日志有 `confirmed gone` 与 `aborted early`。
   - 杀掉后不重启：约 3.5~4 分钟（等租约过期）。
   - 正常停机（Ctrl+C）时在打的局：不得在排空的 15 秒内被作废。
   - K8s：Agones 下删一个在打的 GameServer，核对 E3 生效；另核对 match 日志没有 `battle pod lookup disabled`。
9. **2026-12-10 补的部分**（工作目录 `go/match`，本机低核：`GOMAXPROCS=2`、`GOFLAGS=-p=2`、独立 `GOCACHE`）：
   - `go test ./internal/logic/ . -count=1 -v -run "TestCreateOutcomeUnknownSuspectsBattleInstanceLoss|TestMainStartsBattleInstanceLossWatcherOnEveryTrack|TestMainBindsDeadlineAbortEvidenceBeforeLoopsAndRPC|TestInstanceLoss"`，再 `go test ./... -count=1`。
   - 演练：建房途中（客户端停在「连接战斗中」时）杀掉战斗服并重启，匹配服不重启，约 30~40 秒内作废；再做一次同时重启匹配服，结论相同。匹配服日志有 `confirmed gone` 与 `aborted early`，不得再出现冻到权威截止（事故那一局 32 分钟）。（12-11 修订：时长按新实例就绪起算的上界约 70 秒，见第 7 节末尾；演练已做成脚本，见第 10 条。）
10. **2026-12-11 补的部分**（工作目录 `go/match`，同上低核）：
   - `go vet ./...`；`go test ./internal/battleplace/ -count=1 -v`；`go test ./internal/logic/ -count=1 -v -run "TestCapabilityQueryFailureTakesTheInstanceOutOfPlacement|TestQueryOutcomeCapabilityTellsAReplacedInstanceApart|TestCreateOutcomeUnknownSuspectsBattleInstanceLoss|TestInstanceLoss"`，再 `go test ./... -count=1`。
   - 演练（仓库根，服已用 `start_game.ps1` 起好，`battle.exe` 已编进第二轮的故障点）：`pwsh -NoProfile -File tools/scripts/fault_drill_battle_crash.ps1`。覆盖第 8 条第一项与第 9 条的演练：建房前、中、后各让战斗服崩溃一次（建房中由战斗服故障点确定地卡住），再各做一次同时重启匹配服，共六格，约 26~43 分钟，期望最后一行 `FAULT_DRILL_PASS scenario=battle-crash cells=6 … passed=6`。做法、故障点与判定见 [smoke-only-defect-gates.md](smoke-only-defect-gates.md) 第 7 节 C。
