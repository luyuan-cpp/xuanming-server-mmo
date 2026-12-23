# Kafka 消费组 owner(BoundConsumerGroup):再均衡、暂时失败、死信与排空收据

> **状态**:现行机制。2026-11-05 r2-kc#1 首版(owner 跨代次存活),2026-11-12 收口当时记下的残余(终止时交还给新属主、
> 收尾核组内位点、有界重试后转死信、保留期丢失不静默跳过、reader 模式交还后结束代次、guild-trial 的 lag 告警)。
> 2026-11-12 的改动**未编译、未测试**,待 Gemini 验证(命令见 `docs/PROGRESS.md` 同日条目)。
> **代码**:`go/shared/kafkautil/group_lag.go`(`BoundConsumerGroup`)、`bound_consumer_dead_letter.go`、`bound_consumer_tickets.go`、
> `bound_consumer_retention.go`、`bound_consumer_metrics.go`、`group_lag_probe.go`;死信工具 `go/shared/cmd/kafka_dlq`。
> **处置手册**:[kafka-bound-consumer-runbook.md](../ops/kafka-bound-consumer-runbook.md)。
> 本文取代 [db-write-fencing-mysql.md](db-write-fencing-mysql.md) 末尾「Kafka 消费组 owner 的再均衡与暂时失败」一节(那份文档已整体标为历史)。

## 1. 用途与调用方

`BoundConsumerGroup` 把一个 Kafka 消费组在本进程里的全部所有权收在一个 owner:组代次、分区 reader、已接纳记录、提交,
以及维护排空要的收据(经 `go/shared/drainproof` 汇入 RELAY)。两种用法:

| 模式 | 构造 | 调用方 | 回调 / 批处理 |
|---|---|---|---|
| handler | `NewBoundConsumerGroup` | guild 历练结果(组 `guild-trial`)、match 评分与结算来源归档(组 `match-rating`) | owner 逐条调回调,成功后逐条同步提交 |
| reader | `NewBoundMessageReader` | data_service 审计落库(流水、快照两个组) | 调用方 `FetchMessage` 取、自己攒批落库,`CommitMessages` 交「已持久前缀」 |

不变的前提:回调与批处理落库都**幂等**。所以「没提交」是确定结局(组内已提交位点停在它前面,之后一定重投),不是未知结局。

## 2. 所有权与代次

- 一个 owner 跨越本进程的全部代次。kafka-go 是 eager 再均衡:任一副本入组、离组、重启都结束全组代次;
  一个 `Generation.Start` 回调返回,该代次就结束(本副本随即重新入组,触发再均衡)。
- `Run` 等下一代次失败(协调者不可达、join / sync / 读位点失败)只计数、记日志、有界退避后继续等;分区打开失败(leader 不可读)
  与拉取失败退避后重试。都不结束 owner。
- 打开分区时核组内已提交位点在保留范围内:早于日志起点或晚于日志末端(保留期删掉了没消费的记录、topic 重建)→ HOLD(§7)。
  早于日志起点的那种同样计 `kafka_bound_consumer_retention_loss_total`、打 `RECORDS DELETED BY RETENTION ...`(2026-11-26),
  与代次中途发现的缺口走同一条 critical 告警;晚于日志末端不是保留期丢失,只 HOLD。
- 退避:1s 起翻倍、封顶 30s,生产等待带抖动(`sleepWithJitter`,[d/2, d])。

## 3. 一条已接纳记录的结局

handler 模式下 `FetchMessage` 返回、且代次还在,记录就被接纳(拿一张 relay 票据)。结局只有这几种:

| 结局 | 条件 | 提交 | 票据 | 收据计数 |
|---|---|---|---|---|
| 结清 Settled | 回调成功(或已写成死信)且以本代次提交成功 | 是 | 立即结束 | Settled(死信另计 DeadLettered) |
| 交还 Released | 没结清,owner 仍在运行而本代次已不再消费 | 否 | 立即结束 | Released |
| 交给新属主 HandedOff | 没结清而 owner 已终止(StopFetching 或 Run 的 ctx 结束) | 否 | 留到收尾核结局(§6) | Released 且 HandedOff |
| HOLD | 不变量破坏、保留期丢失、结清过程 panic、收尾核不到 | 否 | 先记 HOLD 再结束 | 收据 HOLD |

- 代次的 ctx 已结束也照常用旧代次提交一次:eager 再均衡准备期 broker 仍接受旧代次的提交,本代次的协调者连接要等全部 Start 回调返回才关。
  真被拒(IllegalGeneration、UnknownMemberId、RebalanceInProgress)才按交还处理。
- 代次已结束时刚拉到的记录不接纳;只是 StopFetching 而代次仍在时照常接纳(Fetch 已返回即归本 owner)。
- 收据逐代核 `Accepted == Settled + Replayed + Released`,滚出窗口的旧代次折叠进 `Compacted` 时同样核平衡。

### 3.1 从没提交过的分区:接纳第一条之前先提交起点(2026-11-19)

打开分区时 assignment 不带位点(组在这个分区从没提交过,`FirstOffset`),reader 从日志起点读。**接纳第一条记录之前,先用本代次把这条记录的 offset
提交成组内已提交位点**(`commitStartOffset`;handler 模式与 reader 模式都在把记录交出去之前做),提交成功才接纳。负责人 2026-11-19 定。

- 为什么:不提交的话,这条接纳之后没结清就换代或换属主,新属主又从日志起点读起;起点若已被保留期推过它,就静默越过、谁都没处理过,
  恢复票据(§8)和收尾核对(§6.2)也核不出来。提交之后它再被删掉,下一位属主打开时按「提交点越过保留范围」HOLD(§2、§7),丢失变成看得见的 HOLD。
- 起点取这条记录自己的 offset,不取打开时的 initial:代次还没读到任何记录就结束时不钉住起点(不会因为自己提交过、起点又被推过去而误 HOLD);
  读到之前起点被推过去(§7 第三条照常接纳)也不会把已删的那段算成本组欠下的。
- 提交失败按 §2 的退避重试,直到成功、代次结束或 owner 终止;后两种不接纳这条(没有票据),之后由组内位点(或日志起点)重投。
- 代价:每个新组(或新一代 topic)在每个分区上多一次提交。

## 4. 原地重试

代次还在、owner 没终止时,失败(回调返回错误、超过 HandlerTimeout、panic,或提交失败)按 §2 的退避原地重试同一条:

- 回调成功过(或死信写成功过)就只重试提交,不再调回调;
- 退避被代次结束或 owner 终止打断时,不再调回调、不再写死信(新属主可能已在处理同一条),按 §3 判交还 / 交给新属主;
- 回调 panic 由 safego 记栈与计数,折成这一次失败,不记 HOLD(guild 2026-11-12 起同样,见 §10);
- **没打开死信时不设次数上限**(match 结果消费的取舍,§5.5);打开了死信时按 §5 有界。

## 5. 有界重试后转死信

### 5.1 触发

`BoundConsumerGroupConfig.DeadLetter` 打开(只支持 handler 模式)。同一条在本 owner 的这次交付里:

- 回调失败累计到 `MaxAttempts` 次(缺省 20,上限 1000;guild-trial 取 20,退避带抖动,约 4–7.5 分钟);或
- 回调用 `%w` 返回 `kafkautil.ErrUnprocessable`(记录本身处理不了:解不出、违反契约),第一次就转。

预算只在本 owner 的这次交付里累计:代次结束交还重投后,新属主从 0 重计(不做跨副本的持久计数)。

### 5.2 写成功才越过

- 先写死信,写成功才以本代次提交越过它(收据 Settled,另记 DeadLettered);
- 写失败(死信 topic 不可用、ISR 不足、panic)就留在原处,按 §2 退避重写,不再调回调;代次结束 / owner 终止照 §3 交还;
- 死信写成功但随后提交失败、交还重投时,新属主可能再写一份:死信里会有同一原位置的两条,重放工具按原位置去重。

### 5.3 存储:新增死信 topic `<消费组>-dlq`

选新增死信 topic,不用各服务自己的库表,理由:

- 死信原件本来就是一条 Kafka 记录:key、value、headers 原样保存,重放就是原样写回原 topic 的原分区,不用给每个服务各设计一张表、
  各写一份迁移与写者闸门(逻辑库自治,AGENTS §7 第 6 条);
- 与原 topic 同一套耐久契约(`DeadLetterTopicSpec`:原 topic 要求严格耐久时三副本、minISR 2;1 个分区),
  不依赖消费者自己那个多半正在出故障的库;
- 单条上限 2MiB(topic 的 `max.message.bytes` 与写入端的单批上限,2026-11-26):死信比原件多 `dlq.*` 头(约 1.5KB),
  原 topic 沿用 broker 缺省上限(约 1MiB)时,贴着上限的原件加头之后写不进同样上限的死信 topic,分区会停在这一条;
- 保留 90 天,远长于原 topic 的 7 天:人工处置按周算;
- 按消费组隔离:一个 topic 可以被几个组读(`match-results` 有 `match-rating` 与 `guild-trial`),某条可能只对其中一个组是毒丸。

代价:依赖长时间不可用时,在途记录各自用完预算后也会转死信(guild-trial 约 4–7.5 分钟一条),恢复后要按手册重放。
告警 `KafkaBoundConsumerDeadLettered` 对第一条就响。

### 5.4 死信消息格式

key、value 与原 headers 原样(原件里旧的 `dlq.*` 头先去掉),再追加:

| 头 | 内容 |
|---|---|
| `dlq.original.topic` / `dlq.original.partition` / `dlq.original.offset` | 原位置 |
| `dlq.original.timestamp.ms` | 原件时间戳(原件没有时不写) |
| `dlq.group` | 原消费组 |
| `dlq.cause` | `unprocessable` / `exhausted` |
| `dlq.attempts` | 回调失败次数 |
| `dlq.reason` | 最后一次失败的原因(截到 1024 字节,不切开 UTF-8 字符) |
| `dlq.dead.lettered.at.ms` | 写死信的时刻(也是死信消息的时间戳) |

编解码:`kafkautil.DeadLetterMessage` / `kafkautil.ParseDeadLetter`。写入端 `KafkaDeadLetterSink`:同步、`RequiredAcks=all`、
不自动建 topic(调用方启动时与原 topic 一起 `EnsureTopics`)、单次只试一次(重试由 owner 做)。

### 5.5 各消费组的取舍

| 消费组 | 死信 | 理由 |
|---|---|---|
| `guild-trial` | 打开,20 次 | 毒丸以前会卡住本副本名下的分区;已登记的历练由巡检器在 ResultOverdue(420s)后从 match 的 SQL 终局兜底结算;20 次约 4–7.5 分钟(退避带抖动),与巡检器谁先谁后无关,重放走幂等闸门 |
| `match-rating` | **不开** | 负责人 2026-11-06 定([cross-zone-matchmaking.md](cross-zone-matchmaking.md) §13.4):解码失败与同局原字节冲突保留位点、告警、人工处置,未处置前分区不前进,不新增丢弃或毒丸表路径 |
| data_service 两个审计组 | 由批处理自己写(reader 模式的 owner 不支持死信,2026-11-26 起) | 坏消息(解不出、主键为 0、超列宽)不落库,原件先写进本组死信「消费组名-dlq」再提交,格式与重放工具同上,见 §15.6;记 ERROR 与 `decode_error / invalid / oversize` 计数,告警 `DataServiceAuditMessagesSkipped` |

### 5.6 人工重放

`go/shared/cmd/kafka_dlq`:`list` 只读列出;`replay` 默认演练,`-execute` 才把原件写回原 topic 原分区(acks=all),同一原位置只写一次。
`cause=unprocessable` 默认拒绝(写回只会再撞一次,而且同 topic 上不开死信的组会被卡住),修好原因后带 `-allow-unprocessable`。
步骤见手册。

## 6. 终止与排空收据

### 6.1 逐个离组

维护排空时各副本相继调 `CloseAndReport`(内部 StopFetching),相继离组;每次离组都结束其余副本的代次。owner 终止之后:

- 不再取新,也不再调回调;正在进行的那次回调 / 提交照常做完;
- 回调已成功、只差提交的记录,代次还在时先短重试几次提交(同 reader 模式:3 次、200ms 起翻倍),仍失败才交还(2026-11-26)。
  最后离组的副本没有新属主接手,瞬时提交失败直接交还会让收据 HOLD;代次已结束的提交被拒不会因重试变好,不试;
- 没结清的记录(在途、退避中,或回调成功后旧代次提交被拒)**交给新属主**:不提交、不记 HOLD,票据留着(§3 表);
- reader 模式同理:终止时 `CommitMessages` 照常有界重试(代次还在时),仍失败这批交给新属主,返回 `*UncommittedError`(调用方照旧摘掉在途集合)。

### 6.2 收尾核对

`CloseAndReport` 等 `Run` 返回(owner 已离组)之后,对两类票据读组内已提交位点(只读 coordinator 的 OffsetFetch):

- 交给新属主的记录(§6.1);
- 确定性恢复票据(reader 模式 `ProcessingNotCommitted`)所在分区漂到别的副本、不再回来的。

位点越过了它、**且组在该分区确实提交过**(位点 >= 0;-1 说明组从没提交过,越过它的只可能是保留期,同 R5 的 groupCommitted 判据),
**且票据产生时组在该分区已有真实的已提交位点**(打开时 assignment 就带着,或本 owner 在该代次提交过;`boundPartition.hasCommitFrontier`)
→ 别的属主处理并提交了它:结清,计入同一次排空的收据(交还的记作 `ResolvedHandoffs`,恢复票据记作 `GROUP_COMMITTED_PAST_AT_CLOSE`)。
最多读 30 轮、每轮间隔 1s(调用方 ctx 先到期以它为准);仍核不到的才 HOLD(先记 HOLD 再结束票据)。

第三个条件是 2026-11-19 评审补的:票据产生时组在该分区没有已提交位点,新属主就从日志起点读起;起点若已被保留期推过票据,
它提交的位点照样 >= 0 且越过票据,却从没处理过它。这种票据核不出结局,只能 HOLD。同日起接纳第一条之前先提交起点(§3.1),
已接纳记录的票据恒有位点,这一条留作兜底,正常走不到。

所以正常的逐个离组不让收据变 HOLD:被拒的那条由还在跑的副本重投、结清,结清经组内位点计入同一次排空。
所有副本同时终止、交还的记录没有新属主时,收据照旧 HOLD(fail-closed),按 ABORTED_CLOSED 重试同一 run;
建议逐个关闭 RELAY(手册 §3)。P4 仍以 broker 上 committed == end 核全组排空,本机收据不替代它。

### 6.3 仍然 HOLD 的情形

reader 返回的分区或 offset 与代次不符、reader 回退;assignment 为负或重复;分区 reader 在 worker 退出前被关闭;组被提前关闭;
组内已提交位点越过保留范围(打开时)或保留期删掉了本组还没处理的记录(代次中途,§7);确定性恢复票据没被提交就被保留期删掉;
relay 已关闭仍拉到新记录;结清过程本身 panic;收尾核不到交还 / 恢复票据的结局。

P8 / P9 的活代次复核不变:P8 之后发生再均衡,`ValidatePrepared` / `WithConsumerReadiness` 仍回 HOLD、拒绝开放,但消费继续。

## 7. 保留期删掉了本组还没处理的记录

kafka-go 的分区 reader 遇 OffsetOutOfRange(读的位点早于日志起点)会自己跳到日志起点,(重新)初始化时位点早于起点也会静默改到起点。
owner 每取到一条都核它是否紧接着上一条(应到位点从 initial 起逐条推进);有缺口就读一次日志起点:

- 起点 <= 应到位点:缺口不是保留期删的(事务控制记录、压缩),照常接纳;
- 起点 > 应到位点,且这段位点归本组(组在该分区提交过,或本 owner 已从这里取到过记录):中间那段没被本组处理就删了 ——
  HOLD、停止取新、计 `kafka_bound_consumer_retention_loss_total`、打 ERROR(`RECORDS DELETED BY RETENTION ...`),不接纳、不提交;
- 组在该分区从没提交过、本 owner 也还没取到过一条(新组从日志起点读,打开之后起点才被推过去):没有越过本组的已提交位点,只打 ERROR、照常接纳。
  接纳这一条之前照 §3.1 先把它的 offset 提交成起点。

之后每次打开该分区都会因「提交点越过保留范围」再次 HOLD,直到人工按手册记录丢失范围、重置位点。
§3.1 的起点提交之后,接纳过的记录在结清之前被删掉,下一位属主同样在打开时 HOLD(2026-11-19 之前这种情形会被下一代次从新起点读起静默越过)。

## 8. reader 模式(data_service)

- `CommitMessages` 只推进本代次实际交付、调用方确认已持久的前缀;代次的 ctx 已结束也照常用交付它们的代次提交(`waitDelivered` 让该代次等这些记录结清才关)。
- 代次还在时提交失败先有界重试 3 次(200ms 起翻倍,持 commitMu 所以要短;owner 已终止也照样重试)。仍失败:
  - owner 仍在运行 → 这批交还(`*UncommittedError`),**并结束本代次**(2026-11-12):本代次不会再投它们,不结束的话安静分区上
    已落库却没提交的几条会一直挂着积压,直到同分区来了新消息;结束本代次让下一代次立即从组内已提交位点重投(落库幂等);
    连续几个代次都因此被自己结束时(提交一直失败而入组正常),第二次起下一代次先退避再消费(1s 翻倍、封顶 30s,批提交成功清零,
    2026-11-26):不退避就会每轮重做同一批落库,本成员是 leader 时每轮还触发一次全组再均衡。代次已被再均衡结束时提交被拒不计;
  - owner 已终止 → 交给新属主(§6)。
- `ProcessingNotCommitted` 的确定性恢复票据:分区回到本 owner 时组内已提交位点已越过它(且组提交过)→ `GROUP_COMMITTED_PAST`;
  分区不回来 → 收尾核对(§6.2);组从没提交过而日志起点越过它 → HOLD(没被处理就被保留期删了)。`ProcessingOutcomeUnknown` 永久 HOLD。
- data_service 的 owner HOLD 经 `ConsumerOwner.Errors()` 让进程退出、由编排重启(fail-closed)。

## 9. 可观测

| 指标 | 类型 | 说明 |
|---|---|---|
| `kafka_bound_consumer_retry_total{group,stage}` | counter | 原地重试;stage:join / open / fetch / handle / dead_letter / commit |
| `kafka_bound_consumer_released_total{group}` | counter | 交还重投(含交给新属主) |
| `kafka_bound_consumer_dead_lettered_total{group,cause}` | counter | 写进死信的记录;cause:unprocessable / exhausted;只给开了死信的组预置 |
| `kafka_bound_consumer_retention_loss_total{group}` | counter | 发现保留期删掉了本组还没处理的记录(已 HOLD);代次中途发现缺口与打开分区时发现提交点落在日志起点之前都计 |
| `kafka_bound_consumer_hold_total{group}` | counter | owner 记 HOLD |

label 只有组名(配置常量)与固定的 stage / cause,不含分区、offset、玩家或对局号;构造 owner 时预置为 0。日志前缀 `[kafka-bound]`。
告警:`deploy/k8s/kafka-bound-consumer-alerts.yaml`(死信、死信写不进、保留期丢失、HOLD)。

消费组积压由各服务进程内的 lag 探针每 30s 从 broker 读出(`kafkautil.RunGroupLagProbe` / data_service 的 `runLagProbe`),与消费本身无关。
提交停滞 `CommitStall` 的判据是「有积压的分区上(组内已提交位点低于日志末端)已提交位点多久没动」,按分区算、不依赖新消息到达
(2026-11-12 去掉了 data_service 用过的 `RequireArrivals`:它只认位点停下之后新到的消息,收不到新消息的分区卡住看不见;
根因是 reader 模式交还后挂着的积压,§8 已修)。

| 消费组 | 告警文件 | 规则 |
|---|---|---|
| `match-rating` | `match-result-consumer-alerts.yaml` | `MatchResultConsumerLagging`(停滞 >= 15 分钟)、`...RetentionGap`、`...LagProbeBlind` |
| `guild-trial` | `guild-trial-result-consumer-alerts.yaml`(2026-11-12 新增) | `GuildTrialResultConsumerLagging`、`...RetentionGap`、`GuildTrialResultLagProbeBlind` |
| data_service 两个组 | `data-service-audit-alerts.yaml` | `DataServiceAuditConsumerStalled`(停滞 >= 15 分钟且 up)等 |

## 10. 调用方要点

- **guild**(`go/guild/internal/kafka/trial_result_consumer.go`):生产路径每次回调只试一次,重试交给 owner;解不出回 `ErrUnprocessable`;
  handler panic 不记 HOLD;死信 `guild-trial-dlq`、20 次;启动时与结果 topic 一起确保死信 topic(`TopicSpecs`,启动门禁 `ensureTrialResultTopic` 同样);
  lag 探针在 `runBound` 里起、返回前 join。
- **match**(`go/match/internal/kafka/result_consumer.go`):只有 owner 一条路径,缺 RelayAdmission / BindOwner 拒启(2026-11-12 删掉了不进关停 join 的自建 reader 循环);
  不开死信;一次回调内 `processResultRecord` 最多 3 次(写闸冻结不占次数),解码失败与原字节冲突立即返回、不做业务重试。
- **data_service**(`go/data_service/internal/kafka`):reader 模式;`ownedReader` 收到 `*UncommittedError` 只摘掉在途集合与 `ConsumerOwner` 票据,不 hold。

## 11. 回归用例

`go/shared/kafkautil/bound_consumer_test.go`、`bound_consumer_residual_test.go`(全部用替身:不连 Kafka,退避与收尾轮询经 sleep 替身,不等墙钟):
在途再均衡后继续消费、暂时失败原地恢复、入组与拉取失败不停、打开失败与越过保留期、历史窗口有界;排空时交给新属主并按组内位点核到 / 核不到;
逐个离组时旧代次提交被拒;reader 模式交还后结束代次、下一代次重投;漂走的恢复票据收尾核对(越过 / 没越过 / 组没提交过);
有界重试后转死信、无法处理直接转、死信写失败留在原处、panic 转死信不 HOLD、不开死信时原地重试;死信消息编解码;
保留期删掉没处理的记录 HOLD、非保留期缺口照常接纳、新组起点被推过去照常接纳、reader 回退 HOLD;提交停滞不依赖新消息;
从没提交过的分区接纳第一条之前先提交起点、起点提交不成功不接纳(handler 与 reader 两种模式);没有位点的票据不按组内位点结清;收尾核对有时间上限;
reader 模式连续自己结束代次时退避;owner 终止而代次还在时只差提交的记录先短重试提交(handler 与 reader 两种模式);死信单条上限。
另有 `go/shared/cmd/kafka_dlq/main_test.go`、guild `trial_result_bound_test.go`、match `result_consumer_test.go`,
以及 `tools/scripts/tests/k8s_deploy_contract.tests.ps1` 的三份告警契约。
go 模块要求的 kafka-go 版本有下限检查 `go/shared/kafkautil/kafka_go_version_test.go`(§16.5)。
入组失败的日志分级有 `bound_consumer_join_log_test.go`(前 7 次 info、第 8 次起 error、入组成功后从 1 数,§16.8);
冒烟规则 `go-kafka-group-not-joined` 与这句文案的对应由 `tools/scripts/tests/smoke_gate.tests.ps1`「日志原文」一条守住。
本机 compose 与调试栈的 kafka、mysql、redis 镜像与 K8s 清单逐字相同、K8s 一侧钉补丁版本与摘要、所有 Redis 同一个镜像,由 `tools/scripts/tests/infra_image_pin_contract.tests.ps1` 守住(§16.10、§16.11)。
启动脚本认在跑的游戏进程、认不出时拒绝启动,由 `tools/scripts/tests/start_game_command_contract.tests.ps1`「在跑的游戏进程」一条守住(§16.11)。

## 12. 残余与取舍

- 死信预算只在本 owner 的一次交付里累计;每次再均衡重计。毒丸在频繁再均衡的组上转死信会更晚,不会更早。
- 依赖长时间不可用时会陆续转死信(§5.3 代价),恢复后人工重放;没有自动重放。
- 所有副本同时终止且交还的记录没有新属主时收据 HOLD,按 ABORTED_CLOSED 重试同一 run(§6.2)。
- match 的毒丸仍停在原位(负责人已定,§5.5),靠 `MatchResultConsumerLagging` 发现、人工处置。
- (2026-11-26 已收)data_service 的坏消息原来只跳过并提交,原字节只在原 topic 保留期内可取;现在先写死信再提交(§15.6)。原记:要保全原件需在两个 worker 的解码分支接死信写入端,未做。

## 13. Java 版

Java 版(`luyuan-java/xuanming-server-mmo`)的 match、guild、data 消费者用 KafkaConsumer:提交失败只记日志,消费循环出异常时由监督逻辑重建消费者。
本文的机制两版各自实现,不共享代码。待做(登记在本仓 `docs/PROGRESS.md` 2026-11-12 条目,Java 仓 `PARITY.md` 按其口径登记):
历练结果消费组的 lag 告警、历练结果的有界重试后转死信(含 handler 异常)、保留期越过已提交位点时停取并告警、维护排空收尾按组内位点核交还记录。
§16 的 JoinGroup 版本问题与 Java 版无关:Java 版用 kafka-clients 3.9.2,入组前先按 ApiVersions 协商版本。

## 14. 修订历史

- 2026-11-05:r2-kc#1 首版(写在 db-write-fencing-mysql.md 末尾):owner 跨代次存活、暂时失败原地重试、代次结束交还、HOLD 只剩终止与不变量破坏。
- 2026-11-06:评审修正,恢复票据按组内位点结清必须组确实提交过(R5 groupCommitted)。
- 2026-11-12:迁到本文;终止时交给新属主并收尾核组内位点(取代「终止时没结清即 HOLD」);恢复票据收尾核对;有界重试后转死信;
  保留期丢失检测;reader 模式交还后结束代次、提交停滞判据去掉 RequireArrivals;guild-trial 的 lag 探针与告警;match 删掉无 join 的旧循环。
- 2026-11-19:独立评审修正,交还与恢复票据只有在组于该分区已有已提交位点时才按组内位点结清(§6.2),收尾核对加 45 秒整体上限;
  负责人定从没提交过的分区接纳第一条之前先提交起点(§3.1)。
- 2026-11-26:收掉 11-19 评审的建议项。reader 模式连续因提交失败自己结束代次时退避(§8);owner 终止而代次还在时先短重试提交再交还(§6.1);
  死信 topic 与写入端的单条上限放到 2MiB(§5.3);死信写不进的告警改成连续失败才响;滚出窗口的代次结局不平计入 HOLD 指标;
  死信重放工具写到一半失败时报出死信 offset;打开分区时发现提交点落在日志起点之前也计入保留期丢失指标(§2、§9)。
  各项的问题、取舍与边界见 §15。
- 2026-12-11:查明本机三个组从没入过组(kafka-go v0.4.47 只发 JoinGroup v1,本机 broker 是 Kafka 4.0.0);13 个模块升到 kafka-go v0.4.50,
  go/shared 加 kafka-go 版本下限检查(§16)。
- 2026-12-11 当晚:入组失败日志按连续次数分级(连续第 8 次起 error,冒烟规则 `go-kafka-group-not-joined` 判红,§16.8);
  `start_game.ps1` 在游戏没在跑时让 compose 按定义重建不一致的基础设施容器,本机 kafka 跟上钉版(§16.7);§16.4、§16.6 相应就地修订。
- 2026-12-11 同日再补:调试栈 mysql、kafka 的缺省镜像与本机 compose 的 match 私有集群跟上 K8s,新增以 K8s 清单为准的镜像一致性测试(§16.10);
  §16.9 第二条就地订正。
- 2026-12-11 同日三补:mysql、redis 改钉补丁版本与摘要,单实例 redis 从 dev 的 7.2 改成线上集群的 8.10.2,测试要求摘要并把三套 Redis 并成一组;
  启动脚本遇到认不出的(以管理员身份起的)游戏进程拒绝启动(§16.11);§16.10 三处就地订正。

## 15. 设计记录:2026-11-26 收掉的评审建议项

每条写明问题、方案、为什么这样选、被否决的做法、代价与边界。

### 15.1 reader 模式连续因提交失败自己结束代次时退避

- **问题**:reader 模式批提交重试用尽后把这批交还并结束本代次,让下一代次立即重投(§8)。提交一直失败而入组正常时,
  每一轮都是「重投 → 重做同一批落库 → 提交失败 → 结束代次」,间隔只有提交自己的 0.6 秒;本成员是 leader 时每轮还触发一次全组再均衡。
  不丢数据,但持续打库、全组抖动。
- **方案**:owner 记「连续几个代次是自己因批提交失败结束的」。第一次不等;第二次起,下一代次打开分区之后、开始消费之前先等
  1s、2s…封顶 30s(带抖动);任何一次批提交成功清零。只有交还时代次还在(是本 owner 自己结束它)才计数。
- **为什么**:第一次不等,保住 11-12 那次改动的目的(安静分区上的积压立即重投),瞬时失败是常态,不该为它付等待。
  退避放在下一代次开头:调用方立即拿到 `*UncommittedError`、照旧摘在途集合;等待期间本成员仍在组里心跳,不消费也不占提交锁;
  排空或再均衡会打断等待。
- **被否决的做法**:
  - 在交还时先睡、再结束代次:持着提交锁睡,调用方被堵在提交里,排空要等它醒。
  - 把被再均衡结束的代次也计进去:滚动重启时每个成员都会连着几代被别人结束,平白多等。
  - 不结束代次、原地无限重试提交:回到 11-12 之前安静分区挂着积压的问题。
- **代价与边界**:提交持续失败期间同一批最多每 30 秒重做一次;提交停滞告警照常按分区计时。handler 模式不受影响
  (它的提交失败本来就原地退避)。

### 15.2 owner 终止而代次还在:只差提交的记录先短重试

- **问题**:排空时 owner 一终止就不再重试。回调已成功、只差提交的记录遇到一次瞬时提交失败就交还给新属主;最后一个离组的副本
  没有新属主,收尾核对读到的组内位点永远越不过它,45 秒后收据 HOLD,整次排空要重来。
- **方案**:终止之后提交仍按短重试(含第一次共 3 次,200ms 起翻倍),前提是代次还在;仍失败才交还。handler 模式在第一次提交失败、
  发现 owner 已终止且代次还在时进这段重试;reader 模式去掉「终止即停」。
- **为什么**:标准客户端关闭时也在关闭时限内重试同步提交。记录已经处理完,多试几次提交没有副作用。只在代次还在时试:
  逐个离组时旧代次的提交被拒是因为成员已被踢出,重试不会变好,照旧立即交还。
- **被否决的做法**:沿用运行期的长退避(1s 到 30s),终止之后不能无界地拖着排空;为它另设一个时间预算常量,已有的批提交短重试正是这个量级。
- **代价与边界**:协调者不可达时,终止最多多等三次提交各自的请求时限(组请求预算不超过 10 秒)加 0.6 秒,之后照旧交还、收尾核对。
  回调没成功的记录不重试回调(新属主可能已在处理同一条)。

### 15.3 死信的单条上限

- **问题**:死信 = 原件 + `dlq.*` 头(约 1.5KB)。死信 topic 沿用 broker 缺省上限(约 1MiB),写入端的单批上限缺省也是 1MiB:
  贴着上限的原件写死信必败,记录留在原处、分区停住,只剩「死信写不进」的告警。
- **方案**:死信 topic 的 `max.message.bytes` 与写入端的单批上限都取 2MiB;已有的死信 topic 在服务启动确保 topic 时被增量设置。
- **为什么是 2MiB**:本组消费者单次拉取上限是 1MiB,读得到的原件都装得下。不按原 topic 的上限推算:目前没有原 topic 设过上限,
  多一个参数没有调用方。
- **被否决的做法**:截断或拆开原件,重放要原样写回原分区,不能改原件;调 broker 级上限,会波及所有 topic。
- **边界**:生产者压缩过的批解开后超过 2MiB 仍写不进,告警照响,处置见手册 §1.6。

### 15.4 打开分区时发现的保留期丢失

- **问题**:保留期丢失有两个发现点。代次中途取到的记录前面有缺口,计丢失指标、critical;打开分区时提交点已落在日志起点之前,
  原来只记 HOLD、warning。§3.1 之后,接纳过没结清的记录被删正是在第二个点发现的,同样是数据已丢,却只有 warning。
- **方案**:打开时提交点早于日志起点,错误同时带「保留期丢失」的标记,owner 据此计同一个指标、打同一行日志。提交点晚于日志末端
  (topic 重建、截断)不带。
- **为什么**:一个事实一条告警、一个处置入口(手册 §2)。用错误上的标记区分,判据只在读水位的那一处,不在上层重算。
- **边界**:位点重置之前每次打开都再计一次,告警一直响。这是对的:消费者确实停着。

### 15.5 「死信写不进」告警的窗口

- **问题**:`increase[10m] > 0` 配 `for: 5m`。一次失败在 10 分钟窗口里一直算数,撑得过 5 分钟的 for,单次瞬时失败也响,
  与「持续失败」不符。
- **方案**:窗口改成 2 分钟,for 不变。重写死信的退避封顶 30 秒,持续失败时每个 2 分钟窗口里至少有几次。
- **可复用的规则**:用 increase 表达「持续」时,统计窗口必须短于 for。契约用例钉住这条规则的窗口与 for。

### 15.6 data_service 审计消费者的坏消息进死信

- **问题**:两个审计消费者(流水、快照)遇到解不出、主键为 0 或超过列宽的消息,只记日志与计数就提交越过。原件只在原 topic 的保留期内
  取得到,保留期一过,排查和补录都没有原件可用。
- **方案**:批处理自己写死信(`go/data_service/internal/kafka/dead_letter.go`)。进批时给坏消息留一份原件的深拷贝(reader 会复用缓冲),
  flush 的第一步把这一批的坏消息按顺序写进本组的死信「消费组名-dlq」(kafkautil 的死信格式,cause 记 unprocessable),写成功才落库、提交。
  写不进有界重试(5 次、1 秒),仍不行就整批不提交、消费者停下(`ErrConsumerStoppedOnDeadLetter`),与落库失败同样按「确定未提交」交还、
  冷却后续消费。
- **为什么死信写在最前面**:快照的批量模式失败时只提交失败行之前的前缀。死信先写完,不管之后提交的是整批还是哪一段前缀,
  前缀里的坏消息都已经在死信里,判据只有一条,不用逐段核对。
- **为什么由批处理写、不给 reader 模式的 owner 加死信**:reader 模式下 owner 只交付消息、由调用方按批提交,
  只有调用方知道哪条是坏消息、是哪种坏;让 owner 去判就得把业务解码搬进框架。
- **死信放得下快照**:快照 topic 的单条上限是 16MiB。`DeadLetterTopicSpecFor` 按原 topic 的上限加 64KiB 头部余量定死信的上限,
  写入端按同一份契约建(`NewKafkaDeadLetterSink(brokers, spec)`),两边不会对不上;重放工具读死信、写回原 topic 的单条上限一起放到 32MiB。
- **被否决的做法**:坏消息写进 data_service 自己的库表,要多一张表、一套迁移与写者闸门,而且坏消息常常出现在库正出故障的时候;
  只延长原 topic 的保留期,所有消息都多占盘,而要留的只是极少数坏消息。
- **代价与边界**:死信写不进时这一批的好消息也暂停落库,直到 Kafka 恢复(与库故障时一样宁可积压)。重放走 `cmd/kafka_dlq` 并要带
  `-allow-unprocessable`:原件本身处理不了,先修生产端或解码。停机重放时同一条坏消息可能写进死信两次,重放工具按原位置去重。

## 16. 2026-12-11 查明:本机三个组从没入过组(kafka-go v0.4.47 只发 JoinGroup v1,本机 broker 是 Kafka 4.0.0)

**现象**:冒烟门禁窗口在一次没注入故障的本机启动里,看到 data_service 两个审计组(`data_service-transaction-log`、`data_service-player-snapshot`)
与 guild 的 `guild-trial` 各打一百多行 error 级别的 `[kafka-bound] group=<组>: waiting for the next generation failed; consumer keeps running, retry in about <d>: EOF`
(§2 等下一代次失败的分支;这是当时的文案,当晚改成按连续次数分级,见 §16.8)。

**结论:是缺陷,不是启动期的正常重试**。这三个组在本机从没入过组,一条也没消费。

### 16.1 证据

读 `run/logs/go_services/` 的当前一轮与 `archive/` 下 2026-12-09 至 12-10 的各轮(共 11 轮;`archive/` 共 20 个目录、加当前一轮的全部日志里,这一行 982 次,原因全是 `EOF`):

- **贯穿整轮**:每一轮、三个组都从进程第 1 秒打到退出前约 20 秒。当前一轮 transaction-log 107 行、player-snapshot 108 行(11:44:32–12:23:42)、guild-trial 106 行。
  前几行间隔约 5 秒(kafka-go 组循环自己的 `JoinGroupBackoff`,缺省 5s),之后 15–30 秒(§2 的退避封顶 30s、带抖动)。
- **一次都没成功**:退避只在拿到代次后清零,所以 `retry in about 1s` 只在每次入组成功之后才会再出现;11 轮里每组都恰好一行。
- **没消费**:data_service 每轮都没有 `[kafka-go] ... starting at offset` 行,一个分区都没打开。lag 探针每轮都报
  `6 of 6 partition(s) of topic transaction_log_topic_g1 have no committed offset for group data_service-transaction-log yet`,快照组是 `3 of 3`:
  组内位点从没动过,流水与快照审计没有落进 data_service。guild-trial 也没消费 `match-results`,历练结算只剩 sweeper 兜底
  (登记过的对局 7 分钟后按 match 库里的结果结算)。
- **对照**:同一轮、同一个 broker 上,match 的 `match-rating`(kafka-go v0.4.50)在所有日志里 0 行,正常消费。
- 本机日志里没有别的客户端(C++ 的 librdkafka、Java 的 kafka-clients)报协议版本不支持。Go 里用消费组的只有这四个组;sarama 只用于管理请求与生产。

### 16.2 原因

1. **客户端只会发 v1**:kafka-go v0.4.47 的 `(*Conn).joinGroup` 把 JoinGroup 写死成 v1(`conn.go` 第 376 行 `c.writeRequest(joinGroup, v1, id, request)`)。
   v0.4.50 先协商,在 v1、v2 里取 broker 支持的较高版本(第 372 行 `c.negotiateVersion(joinGroup, v1, v2)`)。
   消费组路径上两版只差这一处:SyncGroup v0、Heartbeat v0、LeaveGroup v0、FindCoordinator v0、OffsetFetch v1、OffsetCommit v2 都没变。
2. **broker 4.0.0 不收 v1**:Apache Kafka 4.0.0 按 KIP-896 删掉了 JoinGroup v0–v1(tag 4.0.0 的 `JoinGroupRequest.json` 是 `"validVersions": "2-9"`),
   4.0.1 与 4.1.0 因 KAFKA-19444 又加了回来(之后各分支是 `0-9`)。broker 收到不支持的版本就关掉连接,客户端读到 EOF。
   kafka-go issue #1360 记的是同一现象(v0.4.47 连 Kafka 4.0:`Failed to join group ...: EOF`),v0.4.48 的「Kafka 4.0 support」(#1384)修了它。
3. **本机 broker 为什么是 4.0.0,不是 compose 钉的 4.3.1**:launcher 日志里的 `docker inspect kafka`
   (`run/logs/game-launcher/20261210-114229-771/e15e376f43ba4a05b1cae11e7bb54560.stdout.log`)显示容器的 `Image` 是 `apache/kafka:latest`,
   镜像构建于 2025-03-14、`JAVA_VERSION=jdk-21.0.6+7`,即 4.0.0。容器的 compose 标签 `config_files` 里有一份仓库外的
   `%LOCALAPPDATA%\Temp\kafka-local-image-override.yml`:有人在 compose 文件上手工叠了这份覆盖,用本地缓存的 `latest` 建了容器。
   这份文件已经不在了,仓库里没有脚本写它,`docs/PROGRESS.md` 里也没有记录。此前 2026-11-30 的启动日志(`run/logs/game-launcher/20261130-054222-030/docker.log`)
   有 `No such image: apache/kafka:4.3.1@sha256:77e3…`;2026-12-03 起的 36 轮启动用的都是这个容器。
   `start_game.ps1` 起基础设施用 `up -d --no-recreate --pull never`,对已存在的容器也不查镜像(`Ensure-LocalComposeImages -SkipExistingContainers`),
   所以已存在的容器会一直被沿用,compose 里的钉版和其它配置改动都到不了它(当晚已改:游戏没在跑时由 compose 按定义重建,见 §16.7)。这段时间各窗口在本机做的「Kafka 4.3.1」核对,实际跑在 4.0.0 上。
4. **线上没遇到,但隐患在客户端**:K8s 清单同样钉 4.3.1,4.3.1 接受 v1。可只要 broker 是 4.0.0 这一版,v0.4.47 的消费组就整组不消费;
   问题在于客户端只会发一个版本,能不能工作取决于 broker 恰好是哪一版。

### 16.3 为什么持续 8 天没人发现

本机不跑告警。线上同样的情形会被停滞告警兜住:lag 探针把从没提交过的分区按日志起点算积压(`PartitionOffsets.Backlog`),
`CommitStall` 见已提交位点不动就计时,有流量时 `DataServiceAuditConsumerStalled`、`GuildTrialResultConsumerLagging`(§9)会响。
本机这一层当时什么都没挡住:冒烟门禁([smoke-only-defect-gates.md](smoke-only-defect-gates.md) 第 7 节 B)没有「出现 error 就判红」的规则
(健康启动里 error 行太多,否决了),也没有针对这一行的规则。2026-12-11 当晚补了 `go-kafka-group-not-joined`(§16.8)。

### 16.4 修法

- **13 个模块升到 kafka-go v0.4.50**:原来要求 v0.4.47 的 chat、client_rpc_router、data_service、db、friend、guild、login、mail、payment、
  player_locator、rank、shared、trade,与 match、scene_manager、player_inbox 一致。仓库没有 go.work,每个服务按自己的 go.mod 定版,所以逐个改;
  go.sum 换成 v0.4.50 的两行(与 match 的相同,按本机模块缓存重算过)。kafka-go v0.4.50 自己要求的版本(compress v1.15.9、lz4 v4.1.15、
  x/net v0.38.0、x/text v0.23.0、scram v1.1.2 等)都不高于这些模块已列的版本,不会连带别的依赖变化。
- **升级面按模块缓存里两版的源码核过**:
  - 导出标识符没有删的。
  - `(*reader).run`、`initialize`、`CommitMessages` 逐字相同。data_service 日志白名单认的三行措辞不变,只是行号后移 2 行。
  - `QueueCapacity` 缺省 100、消费组 `RetentionTime` 缺省 -1ms 不变。
  - 生产路径(`produce.go`、`transport.go`、`protocol/produce`)相同,`kafkacmd` 的 `TestKafkaGoRejectsProduceToPartitionMissingFromMetadata` 钉住的行为不变。
  - 其余差别是:CreateTopics、DeleteTopics 改为协商版本;ListGroups 多了 ProtocolType,并修了错误检查;OffsetFetch 修了错误检查;
    OffsetCommit 的 `CommittedLeaderEpoch` 最低版本从 v5 改成 v6。都不影响本仓的用法。
  - 代码、告警规则与运维手册里「按 v0.4.47 源码核对」的注释改成 v0.4.50。
- **日志级别**(2026-12-11 当晚修订。原写「保持 error,以后健康启动里见到非 EOF 的暂时原因再按存盘重试的做法分级」;负责人定「不等证据,
  先按最标准的定」,当晚就分了级):按连续失败次数分级,连续第 1–7 次记 info,第 8 次起每次记 error 并写明还没入组,见 §16.8。
  `kafka_bound_consumer_retry_total{stage="join"}` 每次失败照旧计数。

### 16.5 不用起服的检查

`go/shared/kafkautil/kafka_go_version_test.go` 的 `TestGoModulesRequireKafkaGoThatSendsJoinGroupV2` 扫 go/ 下的每个 go.mod,三种情况判红:

- 要求的 kafka-go 低于 v0.4.50(v0.4.50 的预发布与伪版本也算低于);
- replace 了 kafka-go(看不出实际编进哪一版);
- 一个都没扫到(扫描根写错时不能空过)。

下限取 v0.4.50 而不是 v0.4.48:v0.4.48 的发布说明写了支持 Kafka 4.0,但它的源码没有在本机核过。

| 谁跑 | 何时 | 红了怎么办 |
|---|---|---|
| CI `go-modules-ci.yml` 中 go/shared 那一格 | 每次推 main,以及改到 `go/**` 的 PR | 把报出的模块的 kafka-go 升到 v0.4.50 或更高(或去掉 replace),go.sum 换成对应的两行 |
| Gemini | 本次交付验收(命令见 `docs/PROGRESS.md` 2026-12-11 同主题条目) | 同上 |

版本检查只管「客户端只会发 v1」这一个原因。不管什么原因,组一直入不了组都由 §16.8 的分级日志与冒烟规则兜住;本机 broker 与 compose 定义不一致
由 §16.7 的启动脚本改动消掉。

### 16.6 被否决的做法

- **把这一行整行降成 info**:11 轮里只有它说明这三个组整轮没消费,降级等于把缺陷藏起来。(仍否决。§16.8 是按连续次数分级:
  暂时的几次记 info,一直入不了组照样是 error,冒烟判红。)
- **只升 shared**:其余 12 个模块的 go.mod 仍列着 v0.4.47,与 shared 的新要求对不上,`-mod=readonly` 构建会报 go.mod 需要更新。
- **把本机 broker 换回 4.3.1 就算修好**:4.3.1 接受 v1,但客户端只会发一个版本这件事还在,碰上 4.0.0 或以后再删 v0–v1 的版本,又会整组不消费。
- **入组失败太久就让 owner 退出**:进程重启解决不了协议不兼容,线上已经有停滞告警。

### 16.7 本机容器与 compose 定义不一致:启动脚本改为让 compose 按定义重建(2026-12-11 当晚修)

原标题「本机 kafka 容器与 compose 定义不一致(要负责人定,本窗口没改)」,当时提议在启动脚本里比对哈希、不一致就停下。负责人当晚定:
找出的问题当场修;游戏未上线,玩家数据可以清空。下面是改后的做法,原提议为什么没采用见本节末。

- **根因不止 kafka 一个容器**:`start_game.ps1` 起基础设施一律 `up -d --no-recreate --pull never`,镜像预检也跳过已存在的容器
  (`Ensure-LocalComposeImages -SkipExistingContainers`)。compose 定义改了什么(钉版、环境变量、命令、挂载),已存在的容器都不变。
  - kafka 停在 4.0.0 八天是一例。
  - compose 里 redis 的 `--maxclients` / `--enable-debug-command`、etcd 的换镜像与压缩参数,早就各写了一段「只对新建的容器生效,要手工 `--force-recreate`」。
  - 同日「Kafka 写入收口」改的 `auto.create.topics.enable=false` 也到不了本机 broker。
- **改法:判据交给 compose,脚本只决定这次让不让它重建**:
  - 本仓的 Go 服务、C++ 节点与网关都没在跑时,`up -d --pull never` 不再带 `--no-recreate`。compose 按自己的判据重建与定义不一致的既有容器:
    服务定义的哈希(镜像引用、环境变量、命令、挂载)、本机镜像 ID 变了、网络或命名卷对不上。共用网络命名空间(`network_mode: service:X`)的容器
    随 X 一起重建(Redis 集群 1–5 号节点挂在 0 号上)。命名卷保留,数据不丢。
  - 有在跑的,照旧带 `--no-recreate` 原样复用,并告警一行 `Game processes are running (...); existing Docker containers are reused as they are...`,
    改动等下次停服后启动时生效。原因:重建容器的那段时间谁都续不上租约,超过 30 秒场景服就进入
    「身份不确认」。(2026-12-22 订正:原来写「C++ etcd 流重建还没有运行证据,可能进入约 181s 一轮的失租重注册循环」;流会自己重建,已有运行证据。)网关的认法与第 5 步复用网关时相同(`java.exe` 的命令行里有本仓的网关 jar)。
  - 镜像预检不再跳过已存在的容器(删掉 `-SkipExistingContainers`):重建要用的镜像必须在本机,`--pull never` 不会替我们拉。
    本地已有的不联网;缺的按钉版拉一次,拉不到就停(fail-closed)。
  - 代码:`tools/scripts/start_game.ps1` 的 `Get-LocalInfraRecreateArguments` 与第 2 步的 compose up。契约测试
    `tools/scripts/tests/start_game_command_contract.tests.ps1` 的「Docker 镜像预检」「基础设施容器重建开关」两条,CI `deploy-config-tests.yml` 的 pwsh 契约测试跑。
  - compose 文件里 redis、etcd 那几段「只对新建的容器生效」与 `docs/ops/etcd-maintenance-runbook.md` 的对应段,同步改成新的生效方式。
- **本机下一次停服后启动会发生什么**(交给 Gemini 时要知道):
  - kafka 按钉版 `apache/kafka:4.3.1@sha256:77e3…` 重建,本机没有这个镜像就先拉。命名卷 `deploy_kafka-data` 照用:4.0.0 写的 KRaft 日志
    4.3.1 能读(升级方向),cluster id 两边都来自 compose 的 `KAFKA_CLUSTER_ID`。
  - 起不来时(`Kafka 在 120 秒内未就绪`)看 `docker --context desktop-linux logs kafka`。要删卷重来,本机 Kafka 数据随之清空(游戏未上线,可以清):
    停服,`docker --context desktop-linux rm -f kafka`、`docker --context desktop-linux volume rm deploy_kafka-data`,再起。
  - 别的窗口对 compose 的改动这时才第一次在本机生效,其中有 `auto.create.topics.enable=false`(漏建的 topic,写入直接报错)和 redis、etcd 的参数。
    这次启动若有新的报错,先对照这几项。
  - 其它与定义不一致的容器(redis、etcd、mysql 等)也各重建一次,数据都在命名卷里。
- **原提议为什么没采用**(在脚本里比对容器标签 `com.docker.compose.config-hash` 与 `docker compose config --hash`,不一致就停下):
  - 比对不准。按 docker/compose main 的源码核过(`cmd/compose/config.go`、`internal/confighash/hash.go`、`pkg/compose/create.go`、`pkg/compose/reconcile.go`):
    建容器时写进标签的哈希,是把 `network_mode: service:X` 换成 `container:<X 的容器 ID>` 之后算的,`config --hash` 算的是没换的。
    Redis 集群 1–5 号节点两边永远对不上,每次启动都会误报。compose 判断要不要重建还看镜像 ID、网络与命名卷,脚本里另写一份必然与 compose 不一致。
  - 停下要人手工删容器。纯 AI 开发没人顺手做,本机就会一直停在那里;compose 自己重建、保留命名卷就是标准做法。
- **另外两个没采用的做法**:
  - 每次启动对基础设施一律 `--force-recreate`:没改动也重启 MySQL、Redis、Kafka、etcd,每次启动多等一轮就绪;游戏在跑时同样撞上 etcd 单独重启的问题。
  - 先跑 `compose up --dry-run`,解析输出看哪些会重建再决定:输出是给人看的文字,不是接口,compose 换个版本措辞就变;判据仍是 compose 的,
    多这一步只换来一个更脆的解析。
- **与同日 mysql、redis 改钉版叠加**:同日别的窗口把 compose 的 mysql 从 `mysql:latest` 改成 `mysql:8.0`、单实例 redis 从 `redis:latest`
  改成 `redis:7.2`,与 K8s 相同(写本节时还在工作区、没提交)。以前的 `latest` 让本机跑在 MySQL 9.x、Redis 8.x 上。两处改动叠在一起,下一次停服后
  启动时 compose 会自动按新钉版重建这两个容器,而旧卷是更高版本写的:MySQL 8.0 拒绝降级启动(`Downgrade is not supported`),Redis 7.2 读不了新版本的
  RDB(`Can't handle RDB format version`)。容器起不来,启动停在等它就绪那一步,不会带着旧数据半启动(fail-closed)。
  - 处置归那个窗口:compose 里 mysql、redis 两段注释写了「停服后删掉卷再起」,步骤指向[冒烟门禁](smoke-only-defect-gates.md)第 7 节 A。
  - 清的时候要守的两条:MySQL、Redis 一起清,只清一个两边的数据对不上;etcd 不动,里面发号器的 `/id_issuer/`、`/id_registry/` 两组键必须保留
    ([压测清场](../rules/stress-testing.md)第 6 条)。上线前数据可以清空。

### 16.8 入组失败的日志分级与冒烟判红(2026-12-11 当晚补)

- **为什么改**:§16.4 原定「日志级别不变,以后见到暂时原因再分级」;负责人当晚定「不等证据,先按最标准的定」。
  - 暂时的失败按 info 记:Kafka 官方 Java 客户端(`AbstractCoordinator`)把再均衡、协调者在加载或切换这类入组失败都按 info 记,自己重试。
  - 持续失败升成 error:本仓 scene 存盘重试已是这个做法,没发出去的第一次记 WARN,连续第 13 次记 ERROR
    ([smoke-only-defect-gates.md](smoke-only-defect-gates.md) 第 7 节 B「顺带发现」第三条)。Java 客户端没有这一档,一直入不了组也只有 info,
    靠消费延迟告警发现;本仓本机不跑告警,所以要这一档给冒烟判红。
- **规则**(`go/shared/kafkautil/group_lag.go` 的 `logBoundJoinFailure`):按连续失败次数分级,入组成功一次就从头数。
  - 连续第 1–7 次:info,`[kafka-bound] group=<组>: waiting for the next generation failed (<n> in a row); consumer keeps running, retry in about <d>: <原因>`。
  - 连续第 8 次起:每次 error,文案多一句 `STILL NOT IN THE GROUP, nothing is consumed until it joins`。
  - 每次失败照旧退避,照旧计 `kafka_bound_consumer_retry_total{stage="join"}`。线上的停滞告警不变。
- **为什么是 7 次**:
  - 时间怎么算:失败交到 Run 之后两边同时计时,下一次入组在较晚的那个之后。kafka-go 自己等 `JoinGroupBackoff`(缺省 5s;RebalanceInProgress 例外,
    它不离组也不等,由 broker 的再均衡超时节流);Run 按 §2 的退避等(1s 起翻倍、封顶 30s,生产抖动取 [d/2, d])。
    第 8 次失败离第 1 次,RebalanceInProgress 时至少约 45s(0.5+1+2+4+8+15+15),EOF 这类至少约 58s(每段至少 5s),不抖动时 91–99s。
  - 暂时的原因都在这之内恢复:几个实例同时起停的再均衡、broker 刚起时协调者还在加载位点。
  - 过了还没入组,这个组就一条也没消费。§16.1 的缺陷换成这套规则,每轮从一分钟左右起每 15–30 秒一行 error,照样判红。
- **冒烟判红**:`tools/scripts/lib/smoke_gate.ps1` 加规则 `go-kafka-group-not-joined`,只认 error 档那句;info 档不判红。
- **检查**:

| 谁跑 | 何时 | 查什么 | 红了怎么办 |
|---|---|---|---|
| CI `go-modules-ci.yml` 中 go/shared 那一格 | 每次推 main,以及改到 `go/**` 的 PR | `TestBoundConsumerGroupJoinFailureLogsErrorOnlyWhenItPersists`:前 7 次 info、第 8 次 error、成功后从 1 数;文案整句钉住 | 改文案要同时改冒烟规则与 `smoke_gate.tests.ps1` 的样例 |
| CI `deploy-config-tests.yml` 的 pwsh 契约测试 | 改到 `tools/scripts/**` 或 `go/shared/kafkautil/group_lag.go` 的推送与 PR | `smoke_gate.tests.ps1`:error 档样例判红、info 档样例不判红;「日志原文」一条从 group_lag.go 取 error 格式串拼一行,必须命中这条规则 | 同上 |
| Gemini 跑的一键冒烟门禁 | 每次交付验收 | 本轮日志里出现 error 档 | 一直入不了组是真异常:按 [runbook §6](../ops/kafka-bound-consumer-runbook.md) 查原因,交回 Claude |

### 16.9 漏洞分析:这些改动挡不住什么

- **游戏一直有进程在跑**:compose 的改动一直到不了已有容器,每次启动只告警。要停服再启动一次。
- **调试栈的 mysql 仍是浮动 tag**(当天已修,见 §16.10):原写「`deploy/debug/compose.game.yml` 的缺省镜像还是 `${MYSQL_IMAGE:-mysql:latest}`,
  与本机 compose、K8s 的 8.0 不一致;属于 mysql 改钉版那个窗口的范围,本窗口没改」。负责人随后选在本窗口改;动手时查出调试栈的 kafka
  与本机 compose 的 match 私有集群也没跟上 K8s,三处一起改,并加了测试。调试栈已建好的基础设施不会被脚本替换,换镜像要整栈重来(§16.10)。
- **版本下限只管 kafka-go**:C++ 的 librdkafka、Java 的 kafka-clients 入组前自己协商版本,不受这条检查管;它们入不了组时不会打本节的日志,
  要看各自的日志与线上的停滞告警。
- **冒烟跑得太短**:一直入不了组要一分钟上下才出现 error 档。冒烟门禁一轮远长于此,按现有场景不受影响;以后若有不到一分钟的冒烟,
  这条规则抓不到,要另看 lag 探针的 `have no committed offset` 行。

### 16.10 本机与调试栈的基础设施镜像跟上 K8s,改由测试守住(2026-12-11 同日补)

- **起因**:负责人选「在这里改」,把调试栈的 MySQL 缺省镜像钉到 8.0。动手前按同一类问题把三份部署定义逐个对了一遍,不止这一处没跟上:

| 位置 | 改前 | K8s 清单 | 怎么漏的 |
|---|---|---|---|
| 调试栈 `deploy/debug/compose.game.yml` 的 mysql | `${MYSQL_IMAGE:-mysql:latest}` | `mysql:8.0` | 12-11 本机 compose 改钉版时没带上调试栈 |
| 调试栈的 kafka、kafka-init | `${KAFKA_IMAGE:-apache/kafka:latest}` | `apache/kafka:4.3.1@sha256:77e3…` | 10-15「四处统一钉」只数了 K8s 两处与本机 compose 两处 |
| 本机 compose 的 match 私有 Redis Cluster(六个节点与建群) | `redis:7.2` | `redis-match-cluster.yaml`:`redis:8.10.2@sha256:6f81…` | 11-12 K8s 升 8.10.2 时只改了 K8s;12-11 本机钉版的记录写成「六个节点原来就是 7.2」,当成已对齐 |

  三处是同一个形态:改了 K8s 或其中一份 compose,漏了别的副本。部署手册里写着「四处同改」,也没挡住。调试栈的 kafka 还是本节缺陷的近亲:
  调试栈不许自动拉取,用的是本机缓存的 `latest`,而本机主栈那份 `latest` 缓存就停在 4.0.0。
- **改法**:
  - 调试栈:mysql 缺省 `mysql:8.0`,kafka 与 kafka-init 缺省 `apache/kafka:4.3.1@sha256:77e3…`,与 K8s 逐字相同,仍可用 `MYSQL_IMAGE`、`KAFKA_IMAGE` 覆盖。
  - 本机 compose 的 match 集群七处改成 `redis:8.10.2@sha256:6f81…`。从 7.2 升上来,nodes.conf 与 AOF 新版本照读,不用清卷。
    `start_game.ps1` 的基础设施清单含这七个服务:下一次停服后启动,镜像预检先拉缺的镜像,§16.7 的改动让 compose 按新镜像重建它们,
    `redis-cluster-init` 再跑一次,集群已建好就跳过。
  - 新测试 `tools/scripts/tests/infra_image_pin_contract.tests.ps1`:kafka、mysql、单实例 redis、match 私有集群四组,每组以 K8s 清单为基准,
    本机 compose 与调试栈的服务逐个与它比;K8s 一侧必须写明标签,不许是 `latest`(当天 §16.11 收紧:redis 并成一组,K8s 一侧必须是补丁版本加摘要)。etcd(`etcd_maintenance_contract`)、玩家域与控制集群及
    `deploy/compose.redis-cluster.yml`(`redis_player_cluster_contract`)早有测试守,不重复。CI 的 `deploy-config-tests.yml` 自动扫到它,
    触发路径已含三份部署定义。
  - 部署手册 `deploy/k8s/README.md` 的 kafka 钉版一节就地订正为六处;`tools/scripts/README.md` 加「基础设施镜像」一段:先拉镜像的命令,
    以及已建过的调试栈怎样重来。
- **设计要点**:
  - 事实源是 K8s 清单,compose 只跟随。测试只比「是否逐字相同」,不写死版本号:换版本时 K8s 与 compose 同批改,测试不用动;只改一边就红。
    写死版本号的测试每次升级都要跟着改,久了大家习惯「顺手改测试」,就等于没守。
  - 按仓库名挑镜像(`mysql:`、`redis:`、`apache/kafka:`),同一份清单里的 busybox、redis_exporter 不会误入;同一份清单里同一个仓库只许一个取值,
    节点、等待、建群几处也就顺带对上了。
  - 调试栈写成 `${变量:-缺省}`,核对缺省值;写成没有缺省值的变量,测试直接判红,不让它悄悄绕过。
  - 用 Python 按测试的同一套规则对 HEAD(`81189e208`)重放:12 处不一致全部判红(调试栈 kafka 2 处;mysql 2 处,本机 compose 与调试栈各一;
    本机单实例 redis 1 处;match 集群 7 处);对改后的工作区重放,0 处。这条测试早在的话,同一天另一个窗口改的本机 mysql、redis 也会被它要求。
- **调试栈换镜像的后果**:调试栈的启动与重编脚本把建好的基础设施容器当成不可替换。`start_docker_debug.py` 要求容器的镜像 ID 等于 compose
  解析出的镜像,`rebuild_all_docker_debug.py` 同样核对,不符就拒绝,不替人换镜像。这是对的:换镜像等于换数据的主人,MySQL 不许从新版本
  降回 8.0,Kafka 的 KRaft 元数据只升不降。所以已建过的调试栈要 `down -v` 整栈重来,步骤在 `tools/scripts/README.md`「基础设施镜像」。
  整栈一起清时发号器的水位不用保留,因为没有哪个库还留着旧号;主栈只清数据库时必须保留 etcd 的 `/id_issuer/`、`/id_registry/`,两者不矛盾。
- **没采用的做法**:
  - 调试栈另钉一套版本:两个本机栈版本不同,冒烟结果互相印证不了。
  - 测试里写死期望的版本号:理由见上。
  - mysql、单实例 redis 也钉摘要:K8s 只钉标签,compose 跟随 K8s。要钉摘要就 K8s 与 compose 一起钉,那是供应链加固,不是这一路要解决的
    「本机与线上版本不同」(与 `docs/design/smoke-only-defect-gates.md` 第 7 节 A 第 6 条的定案相同)。**当天订正:改为采用,K8s 与 compose
    一起钉(§16.11)。** 只钉标签时,补丁版本本身就会在机器之间、本机与线上之间不同,这正是这一路要解决的问题,不只是供应链加固。
  - 让调试栈脚本自动换基础设施镜像:与「基础设施建好不替换」的设计冲突,MySQL 降级本来也无法原地完成。
- **还挡不住的**:
  - K8s 清单本身选的版本对不对,测试不管,它就是基准。
  - 只钉标签的 `mysql:8.0`、`redis:7.2`,不同机器上缓存的可能是不同补丁版本;钉了摘要的 kafka、etcd、Redis 集群没有这个问题。(当天已修,见 §16.11。)
  - 本机 compose 的 `nacos` 仍是 `latest`:只给 Java 的 nacos profile 用,`start_game.ps1` 不起它,归 Java 待办(`docs/notes/todo_zh.md` 第 297 条)。
  - 通行证(`deploy/passport/docker-compose.yml`)等别的 compose 各有用途与钉法,不在这四组之内。
- **检查**:

| 谁跑 | 何时 | 查什么 | 红了怎么办 |
|---|---|---|---|
| CI `deploy-config-tests.yml` 的 pwsh 契约测试 | 改到 `deploy/k8s/manifests/**`、`deploy/docker-compose.yml`、`deploy/debug/**`、`tools/scripts/**` 的推送与 PR | `infra_image_pin_contract.tests.ps1`:四组镜像与 K8s 清单逐字相同 | 照报错把漏改的那处改成 K8s 的引用;要换版本就 K8s 与 compose 同批改 |
| Gemini | 这次交付验收 | 本机跑这个测试;停服后启动一次,match 集群换成 8.10.2、`redis-cluster-init` 退出 0;建过调试栈的,按 README 整栈重来后起得来 | 首错日志交回 Claude |

### 16.11 mysql、redis 改钉摘要,单实例 redis 跟上线上集群;启动脚本认不出管理员身份起的进程时拒绝启动(2026-12-11 同日三补)

- **起因**:负责人重申「查出的问题当场修,文档里登记成残余也算留」。§16.10「还挡不住的」记的「只钉标签会漂补丁版本」,以及上一轮交付时
  说的「以管理员身份起的进程,启动脚本认不出」,都按这条当场修。动手时又查出单实例 redis 的版本跟错了对象。
- **mysql、redis 改钉补丁版本与摘要**:
  - 只钉标签时,`mysql:8.0`、`redis:7.2` 会被上游重推:每台机器、K8s 每次拉镜像拿到的是当时的补丁版本,各自缓存的可能不同。
    仓库里 kafka、etcd、Redis 集群、通行证早已写成「补丁版本@摘要」,这两个是例外。
  - 摘要的来源:12-11 向 registry-1.docker.io 查 manifest index 的 `docker-content-digest`(查法同 `deploy/passport/docker-compose.yml` 文件头)。
    `mysql:8.0` 当天指向 8.0.46 的 `sha256:7dcddc01…`,与通行证库已钉的是同一个,查 `8.0.47` 没有这个标签;所以 mysql 这一步只是把当天的
    内容钉住,版本没变。`redis:7.2` 当天指向 7.2.17(Docker Hub 标签列表比对摘要),但单实例 redis 没有停在 7.2,见下一条。
  - 写补丁版本而不写 `mysql:8.0@sha256:…`:带摘要时标签只给人看,写浮动标签会让人以为是「8.0 的最新版」;仓库里其余钉法都写补丁版本。
  - 改了:K8s `mysql.yaml`、`mysql-backup-cronjob.yaml`(备份要与服务端同一个 mysqldump),本机 compose 与调试栈的 mysql。
- **单实例 redis 从 7.2 改成线上集群的 8.10.2(版本跟错了对象)**:
  - 生产只剩三套 Redis Cluster,都钉 `redis:8.10.2@sha256:6f81…`,同一版本、同一份运维口径(`redis-cluster-all-domains-20261110.md` §0 第 1 条)。
    K8s 的单实例 `redis.yaml` 只在 dev 没开控制集群时部署;本机与调试栈的单实例同样是在顶替线上那几套集群。
  - 12-11 别的窗口把本机 redis 从 `latest` 钉到 `redis:7.2`,依据是 dev 的 `redis.yaml`,并写下「线上是 7.2」。线上其实是 8.10.2,
    `latest` 在 2026-10 拉到的也正是 8.10.2(`redis-cluster.yaml` 文件头)。钉成 7.2 等于把本机从线上版本往回退,还多出「旧卷 RDB 读不了」的一次性处置。
  - 改了:K8s `redis.yaml`(dev 单实例,7.2 → 8.10.2,升级方向,PVC 里旧版本写的 AOF 新版本照读)、本机 compose 与调试栈的 redis。
  - 别处文档写的版本要求都还满足:`#!lua` 要 Redis ≥ 7(`cross-zone-scene-travel.md`)、WAITAOF 要 ≥ 7.2(`db-retry-owner-routing.md`)、
    guild 启动核 MySQL ≥ 8.0.29(`guild-phase2/92-handoff.md`)。那些文档里「K8s 是 redis:7.2」「mysql:8.0」的字样是写时的事实,不逐篇改;
    现在的版本以清单为准,由测试守住。
- **测试收紧**(`infra_image_pin_contract.tests.ps1`):
  - K8s 一侧必须是「仓库:补丁版本@sha256:64 位摘要」,`latest`、`8.0`、`7.2` 这类都判红。以后谁把哪处改回只钉标签,测试就红。
  - Redis 并成一组:基准是 `redis-cluster.yaml`(玩家域与控制集群),`redis-match-cluster.yaml`、`redis.yaml`、本机 compose 的单实例与
    match 集群七处、调试栈的 redis 都必须与它逐字相同。「所有 Redis 同一个版本」从一句设计原则变成了测试。
  - 用 Python 按同一套规则重放:HEAD(`81189e208`)15 处判红(kafka 2、mysql 基准只钉标签 1 外加 2 处不一致、redis 10),工作区 0 处。
- **启动脚本认不出以管理员身份起的进程:拒绝启动**:
  - 问题:§16.7「游戏在跑就不重建基础设施」按 WMI 的 `ExecutablePath`(网关按 `CommandLine`)认本仓的进程。以管理员身份起的进程,
    非管理员的 PowerShell 读到的这两个字段是空的,原来的判断当它们没在跑。
  - 查下去不止这一处:第 3 步 `Repair-PidRecords` 用 `Get-Process` 的路径核对 PID 记录,读不到同样当失效删掉;`go_services.ps1` 认已在跑的
    实例(`Test-InstanceProcessIdentity`)也要路径对得上,对不上就再起一份。也就是游戏在跑时重建 etcd 等容器之后,还会再起第二份实例。
  - 改法:`start_game.ps1` 抽出 `Get-RunningGameProcessLabels`。读得到路径的照旧按本仓路径、网关 jar 认;名字是本仓的 Go 服务或
    gate、scene、battle,路径读不到,又在本登录会话里的,直接报错停下(在任何 compose 与 PID 记录操作之前),点名这些进程,告诉人两条路:
    在管理员 PowerShell 里把它们停掉,或在管理员 PowerShell 里跑启动脚本(那里读得到路径,认得清)。
  - 为什么只认本会话:系统服务在会话 0,别的登录用户在各自的会话,它们的路径同样读不到;不按会话过滤,一个叫 `db.exe` 的系统服务
    就能让本机永远起不来。
  - 读不到命令行的 `java.exe` 不算:本机常有别的 JVM(IDE、构建守护进程),一律拒绝误伤太大;网关第 5 步另按 8081 的归属核对
    (`Save-GatewayPid`),认不出时告警、不写 PID。
  - 先试过「认不出的按在跑算、跳过重建、只告警」:只挡住了重建,PID 记录照样被删、实例照样再起一份,所以改成停下。
  - 写的时候踩到一个 PowerShell 的坑:变量名可以带 `?`,`"$name? (PID …)"` 展开的是变量 `$name?`(空串),要写 `"${name}? …"`。
    最终版本不再用这种标签,但用解析器把全仓 181 个 PowerShell 脚本的可展开字符串扫了一遍,没有别处这样写。
- **顺带订正**:`deploy/compose.redis-cluster.yml` 文件头「那一套是 match 私有的 redis:7.2」随 §16.10 过时,改成两套同一个摘要。
- **换镜像之后会发生什么**(交给 Gemini 时要知道):
  - 本机主栈下一次停服后启动:mysql 若本机缓存的 `mysql:8.0` 就是 8.0.46 这一份,镜像 ID 相同,不重建;是更早的 8.0.x 就按新镜像重建,
    8.0 内的补丁升级原地完成。redis 换成 8.10.2 重建:卷里是 7.2 写的数据照读;是以前 `latest` 拉到的比 8.10.2 更新的版本写的,
    RDB 读不了(`Can't handle RDB format version`),按冒烟门禁文档第 7 节 A 删卷再起。
  - 调试栈:mysql、redis 换了镜像,已建好的会被启动与重编脚本拒绝,与 §16.10 一样整栈重来。
  - dev 的 K8s:下一次 `infra-up` / `all-up` 会改 `sts/redis` 的 Pod 模板,`k8s_deploy.ps1` 在任何写操作之前拒绝,要显式加
    `-ConfirmRedisCoreRestart`(重启 redis-0,dev 才部署这个单实例)。`mysql.yaml` 的镜像字符串变了,Pod 模板跟着变,下一次 apply
    会重建集群内 MySQL 这一个 Pod:集群里缓存的若是更早的 8.0.x,这是一次 8.0 内的补丁升级,原地完成;数据在 PVC 上。
    集群内 MySQL 只给 dev、kind 用。
- **没采用的做法**:
  - 单实例 redis 留在 7.2、只钉摘要:测试能过,但本机与 dev 仍跑在线上没有的版本上,§16.10 要解决的「本机与线上版本不同」原样留着。
  - mysql 升到 8.4(Java 版用 8.4.11):线上数据层是 TiDB,本机 8.0 是在模拟它;8.4 还改了认证插件的缺省,牵动各语言驱动。不在这一路。
  - 启动脚本一律要求在管理员 PowerShell 里跑:改变所有人的用法,只为一个少见的情形;认不出时停下并说明,已经挡住了。
- **还挡不住的**:
  - 摘要钉住的是当天的内容;上游出了安全补丁,要有人按 `deploy/passport/docker-compose.yml` 文件头的查法取新摘要,K8s 与 compose 同批改。
    没有自动提醒。
  - 启动脚本在管理员 PowerShell 里跑、游戏进程却是普通权限起的:读得到路径,照常认,不受影响。
- **检查**:

| 谁跑 | 何时 | 查什么 | 红了怎么办 |
|---|---|---|---|
| CI `deploy-config-tests.yml` 的 pwsh 契约测试 | 改到 `deploy/k8s/manifests/**`、两份 compose、`tools/scripts/**` 的推送与 PR | `infra_image_pin_contract.tests.ps1`:三组镜像与 K8s 清单逐字相同,K8s 一侧是补丁版本加摘要;`start_game_command_contract.tests.ps1`「在跑的游戏进程」:认得出的、不算的、认不出时停下并点名 | 照报错改;换版本就 K8s 与 compose 同批改 |
| Gemini | 这次交付验收 | 本机跑这两个测试;停服后启动一次,`docker --context desktop-linux exec redis redis-server --version` 是 8.10.2,mysql 的 `SELECT VERSION()` 是 8.0.46;建过调试栈的整栈重来后起得来 | 首错日志交回 Claude |
