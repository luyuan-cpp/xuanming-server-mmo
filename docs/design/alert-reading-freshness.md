# 告警读的数停更了，怎么发现

> **状态**：2026-12-25 在 main 上改完，**没有编译、没有跑测试**（交 Gemini，步骤见 §7）。守卫 `tools/scripts/tests/alert_reading_freshness_test.py` 只读文本，本机已跑绿。
> **改到的地方**：新包 `go/shared/gaugefresh`；`go/shared/safego`、`go/shared/assetop`；服务 guild、trade、payment、chat、match、player_inbox、scene_manager、data_service；`deploy/k8s/go-background-alerts.yaml` 等告警文件。
> **Java 版**：待做，登记在 Java 仓 `PARITY.md` 文末与本仓 `docs/notes/todo_zh.md`。

## 1. 需求分析

告警要是**直接读一个 gauge**（积压了多少行、最老一笔等了多久），就默认了这个数一直有人在算。可是这类数大多由后台循环每隔一阵查一次库算出来，常常只有当选的那个副本在算。下面任何一种情况出现，它都停在旧值上（进程刚起来时是 0），读它的告警从此不响，看上去一切正常：

- 循环卡在某一轮里；
- 没有副本当选；
- 每次查库都失败。

库出问题的时候积压正在涨，偏偏也是这个数最容易算不出来的时候。

2026-12-25 复审收件箱时撞见这一类，随后把 `deploy/k8s` 下全部告警直接读的指标（140 个：121 个拿值去比，19 个是时刻、由 `time()` 去减）逐个对了一遍「它停更了谁会知道」，查出来的都在同一天改掉：

| 查出的问题 | 后果 | 怎么改的 |
|---|---|---|
| 收件箱、资产日对账、支付、帮会、聊天、匹配、场景管理共 18 个 gauge 停更没人知道 | 读它们的告警静音 | 接进 `gaugefresh`，一条通用规则看着（§3） |
| 资产日对账一天一次，失败一次就等到明天 | 两条告警瞎一整天 | 没做成的 10 分钟后再试 |
| data_service 审计清理报的是「最老一行多大年纪」，清理停了年纪也跟着停 | 逾期告警静音 | 改报「最老一行的时刻」，由规则用 `time()` 去减 |
| match 的「进不了自动恢复的局」「超时未作废的局」只有指标，没有告警 | 玩家的票一直占着，只有看日志才知道 | 加 `MatchFormationsStranded`、`MatchDeadlineAbortOverdue` |
| 审计发件箱读库、删行一直失败时没有告警 | 积压时间读不出来，积压告警静音 | 加 `AuditOutboxRelayStoreFailing`（[审计发件箱](player-audit-outbox.md) §9） |
| `safego.Loop` 早就在报「最近一次跑完一轮的时刻」，却没有一条规则读它 | 循环卡死没人知道 | 加通用规则 `GoBackgroundLoopStalled` |
| 场景管理销毁空闲副本的整个循环包在一个 `safego.Go` 里 | 一轮 panic 之后再也不销毁空闲副本，直到重启 | 改用 `safego.Loop`，panic 只丢那一轮 |

## 2. 设计分析

先看这个数是怎么来的，再决定停更怎么发现，三选一：

| 数是怎么来的 | 做法 | 例子 |
|---|---|---|
| 值能写成一个**时刻** | gauge 报时刻，规则写 `time() - gauge > 秒`。停更之后它自己会变老，不用另配东西 | 「现存最老一行的时刻」（审计清理、match 保留期清理）、「最近一次跑完一轮的时刻」（`looplive`、`safego.Loop`） |
| **抓取时现算**，或状态一变就写 | 什么都不用做：进程抓得到，它就是新的 | 连接数、连接池用量、是不是领导者 |
| 后台循环**定期算**出来的个数或时长 | 用 `go/shared/gaugefresh` 登记期限、算成功记时刻，由通用规则 `GaugeReadingStale` 报 | §3 的表 |

`gaugefresh` 只有两步：

```go
const owedRowsReading gaugefresh.Reading = "guild.trial_owed_rows"

owedRowsReading.Expect(10 * time.Minute) // 起循环时：每个可能算它的副本都登记，没当选的也登记
owedRowsReading.Refreshed()              // 每次算成功、gauge 写好之后；算失败、没当选的那一轮不调用
```

通用规则在 `deploy/k8s/go-background-alerts.yaml`：

```promql
time() - max by (namespace, reading) (gauge_refresh_last_success_unixtime)
  > on (namespace, reading)
max by (namespace, reading) (gauge_refresh_max_age_seconds)
```

几处为什么这样定：

- **进程起来时报 0，不报当前时刻。** 报当前时刻的话，每次发版都把计时清零，一天才算一次的读数永远报不出来。
- **起来之后的第一次刷新要在 15 分钟之内**（规则的 `for`），否则每次发版都误报。隔得更久才算一次的循环，起来时先算一次（资产日对账）；或者限制间隔上限（收件箱的 `GaugeIntervalSeconds` 上限从 3600 降到 600：一小时才刷新一次的数，本来也撑不起「持续 10 分钟就报」的规则）。
- **取各副本的最大值。** 有一个副本算得出来，这个数就是新鲜的；没当选的副本一直报 0，不影响。没人当选时所有副本都是 0，照样会响。
- **卸任、停机都不清零。** 换主那一会儿按上一任最后一次刷新算；没人接手，它自己会变老。清零会让每次换主都从头计时。
- **功能关着的进程不登记**，否则一直响。登记写在「判完要不要起这个循环」之后。
- **期限**：一分钟以内一轮的取 5 到 10 分钟，更慢的取几个间隔再加一轮最长耗时。偶尔失败一两次不报。

没有采用的做法：

| 做法 | 为什么不用 |
|---|---|
| 每个服务各写一个指标、一条规则（收件箱起初就是这样写的 `PlayerInboxScanGaugesStale`） | 十几条规则长得一样，新加的读数照样会漏；已并进通用规则 |
| 抓取时现查库 | 每抓一次就查一次库，副本越多查得越多 |
| `changes(gauge[1h]) == 0` 或 `absent()` | 健康时本来就恒为 0，分不出「没有积压」和「没人在算」 |
| 算失败时把 gauge 删掉或置 NaN | 循环卡住、没人当选时根本走不到这一步；抖动一次还会让别的告警重新计时 |
| 对查库失败计数、报增速 | 循环没跑、没人当选时没有失败可计 |

## 3. 读数一览

| 读数 | 谁在算 | 多久没算出来就报 | 读它的告警 |
|---|---|---|---|
| `guild.asset_op_audit`、`trade.asset_op_audit` | 当选副本的资产日对账（`go/shared/assetop` 的 `AuditOnce`），当选后先算一次，之后按 `AssetOp.AuditIntervalMs`（缺省一天） | 一个间隔 + 1 小时 | `AssetOpOnlineRetryStuck`、`AssetOpAlertClassRows` |
| `payment.mall_oldest_pending` | 每个 stable 副本，30 秒一次 | 5 分钟 | `PaymentMallSyncStalled` |
| `payment.finalize_oldest_pending` | 同上 | 5 分钟 | `PaymentFinalizeStalled` |
| `chat.platform_recheck_lag` | 每个副本，每秒认领一批补审时顺带读 | 5 分钟 | `ChatPlatformRecheckLagging` |
| `guild.trial_owed_rows` | 每个 stable 副本的欠账补发循环 | 10 分钟 | `GuildTrialOwedBacklog` |
| `guild.war_credit_owed_rows` | 同上 | 10 分钟 | `GuildWarCreditOwedBacklog` |
| `guild.asset_emblem_refund_owed_rows` | 同上 | 10 分钟 | `GuildEmblemRefundOwedStuck` |
| `guild.trial_result_overdue` | 抢到巡检租约的副本 | 三个巡检间隔 + 5 分钟 | `GuildTrialResultOverdue` |
| `match.outcome_outbox_backlog` | 每个 stable 副本，一分钟一次（`logic/global_expired_audit.go`） | 10 分钟 | `MatchSettlementInboxLagging`、`MatchSettlementInboxStalled` |
| `match.global_expired_stranded_formations` | 同上 | 10 分钟 | `MatchFormationsStranded` |
| `match.global_deadline_abort_overdue` | 同上 | 10 分钟 | `MatchDeadlineAbortOverdue` |
| `match.ranked_season_overdue` | 每个 stable 副本的赛季后台，5 秒一次 | 10 分钟 | `MatchRankedSeasonNotOpened`、`MatchRankedSeasonNotFinished` |
| `player_inbox.scan_gauges` | 维护领导者，每 `GaugeIntervalSeconds`（缺省 60 秒）扫一次库 | 5 ×（间隔 + 一轮预算），缺省 10 分钟 | `PlayerInboxDeliveredUnackedTooOld`、`PlayerInboxDeliveredUnackedStale`、`PlayerInboxPoisonSuspect`、`PlayerInboxNotifyBacklog`、`PlayerInboxOpenItemsTrend` |
| `scene_manager.agones_counter_drift` | 本区领导者，每 `Agones.ReconcileIntervalSeconds`（缺省 60 秒），只在高密度模式 | 五个间隔 + 5 分钟 | `SceneManagerAgonesRoomsNotConverging` |
| `scene_manager.scene_teardown_oldest_pending` | 本区领导者，15 秒一次 | 20 分钟（一拍最多接手 100 条、每条 10 秒封顶） | `SceneManagerSceneTeardownStuck` |

新加读数时把它补进这张表：守卫会核对。

## 4. 告警响了怎么处置

**`GaugeReadingStale`**：上表里那一行的告警此刻看不见真实情况，先手工查一下积压，再查为什么没人算。

1. 那个服务的副本在不在；整服停机维护期间响是预期的，静默它。
2. 只由当选副本算的（表里写了「当选」「领导者」）：日志里有没有副本当选；没有就查选主用的 Redis 或 etcd，以及锁是不是被写了一个不过期的值。
3. 有副本在算：它的日志里那个循环报的是什么错，多半是查库超时或失败。
4. 没报错、也没有新日志：循环卡住了，对应的停摆规则（`…LoopStalled`）会一起响。先留下 goroutine 栈，再重启那个副本。

算出一次就自己恢复。收件箱的专用步骤见[收件箱运维手册](../ops/player-inbox-runbook.md) §5.6。

**`GoBackgroundLoopStalled`**：`safego.Loop` 起的某个循环超过「三个节拍 + 半小时」没跑完一轮。`point` 是代码里写死的点位名，按它搜到循环。scene_manager 的几个循环只有本区领导者真正干活，停住的若是它，领导权还在它手里，别的副本不会接手，要重启它。

## 5. 思想分析

- **没有消息不等于好消息。** 一条告警能不能响，取决于它读的数还有没有人在算；这件事本身要有人看着。
- **三样东西各答一个问题**，缺一个就有盲区：

  | 问题 | 谁来答 | 单靠它会漏什么 |
  |---|---|---|
  | 哪个副本的循环停了 | `go/shared/looplive`、`safego.Loop` 的时刻，按副本逐条判 | 没有副本当选时，每个副本的循环都在空转，个个「活着」 |
  | 这个数还有没有人算得出来 | `go/shared/gaugefresh`，取各副本最大值 | 按片分工时停住一个副本，别的照常在算 |
  | 后台有没有 panic 过 | `go/shared/safego` 的计数 | 不 panic、只是卡住 |

- **水平扩展**：每个副本只写自己进程里的两个数，不查库、不加锁、不多一次网络往返；加减副本不用改任何配置。label 只有读数名，序列数 = 读数个数 × 副本数，不随玩家数增长。
- **一致性**：监控只读，不参与任何业务判定。读数停更期间业务照常，积压都在库里，不会丢。

## 6. 漏洞分析：这套东西挡不住什么

- **整个服务没被抓到**：两个数都没有序列，`GaugeReadingStale` 不响。那是抓取前提，靠抓取目标的 `up` 类告警。
- **算出来了、但算错了**：它只看有没有人在算，对不对靠各自的单测。
- **`Agones.ReconcileIntervalSeconds` 没有上限**：配得比 15 分钟还长时，每次发版后第一轮之前会误报一次。缺省 60 秒，没有理由配那么长。
- **守卫只查「登记了没有」，不查「归类对不对」**：把一个后台循环算的数误归成「抓取时现算」，它看不出来。守卫的文件头写了怎么判断，归类时照着写它的代码核一遍。

## 7. 步骤分析与执行步骤

1. （已完成）建 `go/shared/gaugefresh`，两个指标加一条通用规则。
2. （已完成）逐个接进上表的循环；收件箱原来的专用指标 `player_inbox_gauge_scan_last_success_unixtime` 与规则 `PlayerInboxScanGaugesStale` 删掉，并进来。
3. （已完成）`safego.Loop` 加报节拍 `safego_loop_interval_seconds`，规则 `GoBackgroundLoopStalled` 拿它换算阈值；scene_manager 的空闲副本销毁循环改用 `safego.Loop`。
4. （已完成）守卫 `tools/scripts/tests/alert_reading_freshness_test.py`：
   - 每条告警直接读的 gauge 都要登记停更了谁会知道，没登记就红；登记了却没有告警在读也红；
   - 每个读数都要既登记期限、又在算成功之后记时刻，并且写进 §3 的表；
   - 两条通用规则的式子与指标名对得上代码。
5. （Gemini）编译与单测：`go/shared`、`go/guild`、`go/trade`、`go/payment`、`go/chat`、`go/match`、`go/player_inbox`、`go/scene_manager`、`go/data_service`、`go/mail`、`go/client_rpc_router` 的 `go build ./...`、`go vet ./...`、`go test ./... -count=1`；契约测试 `loop_liveness_alerts_contract`、`k8s_deploy_contract`、`player_inbox_alerts_contract`、`audit_outbox_alerts_contract`（`tools/scripts/tests/` 下的 `.tests.ps1`）。完整清单见 `docs/PROGRESS.md` 2026-12-25「把本窗口交付过的代码再审一遍」。

**谁跑、何时跑、红了怎么办**：守卫由 `.github/workflows/python-script-tests.yml` 在每次推送 main 时跑（按文件名 `*_test.py` 自动收进去）。红了按它报的 gauge 名找到写它的代码，按 §2 的表选一种做法补上，不要只往名单里加一行。

## 8. 核对过、不用改的

| 读数 | 停更了谁会知道 |
|---|---|
| 三个 Kafka 消费组的积压与停滞（data_service、match 结果、帮会历练结果） | 探针连着 15 分钟只有失败：`DataServiceAuditLagProbeBlind`、`MatchResultLagProbeBlind`、`GuildTrialResultLagProbeBlind` |
| 账号注销逾期数、待人工处理的角色引用数 | `DataServiceAccountDirectoryBacklogCountStale`（报的是「上次数的时刻」） |
| 资产通道的片归属、最老未决行 | `AssetOpRedeliveryLoopStalled`：由同一个重投循环写 |
| match 的池归属 | `MatchBackgroundLoopStalled` |
| player_locator 的死 gate、索引、段覆盖 | `PlayerLocatorReconcilerNoLeader`、`PlayerLocatorReconcilerStalled`、`PlayerLocatorReconcileRoundsFailing` |
| scene_manager 的节点数、负载分、人数、待收尾的死节点、待均衡 | `SceneManagerLoadRefreshStalled`、`SceneManagerLoadRefreshFailing`：都由领导者 5 秒一拍的负载刷新写 |
| 登录排队的名额 | `LoginQueueDispatcherNotExactlyOne` |
| 榜单奖励的到期延迟 | `RankRewardScanFailing` |
| 网关的区健康 | `GatewayZoneHealthStale` |
| 配置表版本、内容安全词库版本、逻辑库落点版本 | `TableSyncStale`、`ContentGuardLexiconLoadFailing`、`DbPlacementSyncFailing` |
