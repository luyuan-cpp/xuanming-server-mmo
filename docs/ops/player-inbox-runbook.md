# 玩家持久收件箱(player_inbox)运维手册

> **状态**:v1.1 — 2026-10-17 按评审修复的实际代码订正:第 A 批(Go 服务)、第 B 批(C++ scene)、第 C 批的部署(C1)、告警(C2)与 scene 周期 WARN(C3),
> 条目编号见交接 `docs/handoff/player-inbox-handoff-20261015.md` §6。v1 首版 2026-10-15 随设计第 4 批「运维、部署与对账」落码。
> 2026-10-18 第 C 批复核修复:写前门禁加线上交叉核对与来源核对(§2.1),回滚只回退镜像、不检出旧 commit 重跑(§2、§11),
> scene 日志的 LogQL 选择器改为 sidecar 真有的标签(§2.1、§5),账本校验口径写明收件箱多查 request_id 为 0(§5.2、§10.4)。
> 2026-11-05 第二轮审计 r2-inbox#1:§2.1 写明关消费会停掉全球结算,§11 第 2、3 步把不能作废的 Battle 结算域单独处理。只改手册。
> 2026-11-27 scene 侧收件箱信号导出成指标,告警文件头的 9 条 LogQL 值班查询全部改成 PromQL 规则(`scene.player-inbox` 组,§5、§2.1);日志行不变。
> 2026-12-24 定时对账删除,存档回退改成玩家拉取时当场核对(告警 `PlayerInboxCursorBehind`):§5 处置表、§9 的圈人 SQL、§10、§12 的索引重建步骤跟着改。
> **全部未编译、未测试、未在任何环境演练**,待 Gemini 验证(§15)。本手册以代码为准:代码行为变了,要回来同步这里。
> **依据**:`docs/design/player-inbox-service.md`(下称「设计」)v1.0,尤其 §1.4、§1.6、§7.8、§8、§9、§11.7;
> 计数器倒退的通用处置见 `docs/design/db-write-fencing-mysql.md`(下称「围栏设计」)v0.4 §9.1。
> **部署接线**:`deploy/k8s/README.md`「玩家收件箱 player-inbox」;告警 `deploy/k8s/player-inbox-alerts.yaml`;合服审计见 `docs/ops/merge-zone-runbook.md`。

---

## 1. 一览

| 项 | 值 | 出处 |
|---|---|---|
| 进程 | `go/player_inbox`,全服一份、多副本(K8s 在 `mmorpg-infra`,`Global = $true`) | 设计 §1.4(D3) |
| 端口 | gRPC 50950、metrics 9270(本地 `-Zone 2` 位移为 51950 / 10270) | D14 |
| 服务 | `player_inbox.PlayerInbox`(scene 调 `FetchItems` / `AckItems`,2026-12-21 起另调 `EnqueueCosmeticGiftCredit` 投好友赠礼入账,同一把 scene 密钥)、`player_inbox.PlayerInboxAdmin`(运维) | `proto/player_inbox/` |
| 发现 | etcd 前缀 `PlayerInboxNodeService.rpc`(节点类型 30);自己的 go-zero `Etcd.Key` 为空(D-13) | `bin/etc/base_deploy_config.yaml` |
| C++ deadline | `GrpcClient.CallDeadlineMs.PlayerInboxNodeService = 6000`,部署门禁核对 ≥ 服务 `Timeout` + 2000 | 同上 |
| 库 | 独占库 `mmorpg_player_inbox`:`player_inbox_stream` / `player_inbox_item` / `player_inbox_audit` / `player_inbox_gift_refund`（好友赠礼退款发件表，2026-12-07） / `player_inbox_gift_ledger`（好友赠礼台账，按送礼方查礼单与撤回状态，2026-12-21） | `deploy/mysql-init/00_init_zone_dbs.sql` |
| 消费端账本 | `player_store` 资产行里的 `inbox_ledger`(字段 20),与 currency 同一次提交 | 设计 §4.4 |
| 运维口令 | Secret `player-inbox-admin-token` → 容器 `PLAYER_INBOX_ADMIN_TOKEN`;ConfigMap 只写 `PlayerInbox.AdminTokenEnv`(变量名) | `k8s_deploy.ps1` |
| Battle 结算入箱签名 | Secret `domain-service-secrets` 的 key `player-inbox-match` → 容器 `MMORPG_PLAYER_INBOX_SECRET_MATCH`,**只在全球匹配启用时注入**(`Add-PlayerInboxMatchSecretEnv`)。缺失或不足 32 字节时照常启动,但打一条 ERROR `MMORPG_PLAYER_INBOX_SECRET_MATCH is missing`,gauge `player_inbox_battle_producer_ready` 为 0,`EnqueueBattleSettlement` / `LookupBattleSettlement` 一律回 Unavailable(2026-10-30) | `player_inbox.go` `resolveMatchProducer` |
| 入箱开关 | 服务 yaml `PlayerInbox.EnqueueTypes`(空 = 停用入箱)。**GM 域只放封锁 / 解封**(货币与物品获取各两种),列了 `GM_ATTACH_CURRENCY_DEBT` 启动即拒(见下) | 设计 §3.3;`config.ParseEnqueueTypes` |
| 消费开关 | git 跟踪的 `bin/etc/game_config.yaml` 的 `player_inbox.consumer_enabled`(只认小写 `true` / `false`)。K8s 的 node-config 整段复制这一段;`-PlayerInboxConsumer on|off` 只核对、不改值(§2.1) | 设计 §11.5、§11.7;`k8s_deploy.ps1` |
| 分片 | `RowShard = mix64(player_id) % 64`(2026-10-16 起)。旧公式写过数据的库按 §2.2 处置;2026-12-11 起启动与 `-migrate` 不再整表核对行布局 | `internal/inbox/shard.go` |
| 对账读口 | data_service `GetPlayerInboxLedger`(读 `player_store` 资产行,不校验、原样返回) | 设计 §5.1、§9.3 |

**部署侧与服务配置的键名契约**(K8s ConfigMap 由 `k8s_deploy.ps1` 生成,键名必须与 `go/player_inbox/internal/config` 逐字一致):
`Name` / `ListenOn` / `Timeout` / `Mode` / `Middlewares.StatConf.IgnoreContentMethods` / `Etcd{Hosts, Key:""}` / `ZoneId` / `LeaseTTL` / `MetricsListenAddr` / `KillSwitchPrefix` /
`MySQL{Host, User, Password, DBName, MaxOpenConn, MaxIdleConn}` / `Schema.AutoMigrate` / `ControlRedis{Addrs, Password, PoolSizePerNode}`(2026-11-12 取代 `CoreRedis`,集群部署另写 `Cluster`) /
`Kafka{Brokers, WriteTimeoutMs}` / `DataServiceRpc` / `PlayerInbox{AdminTokenEnv, EnqueueTypes,
NotifyResendIntervalSeconds, GaugeIntervalSeconds, TerminalPayloadRetentionDays}`。原来的 `TerminalRetentionDays`、`SweepIntervalSeconds` 2026-11-12 随空转的清理循环删除(终态行是永久收据,设计 §9.1),
`ReconcileIntervalMinutes`、`ReconcileWindowHours` 2026-12-24 随定时对账删除(设计 §9.3);旧配置里还留着也能启动,go-zero 忽略未知键。
- `PlayerInbox.AdminTokenEnv` 是口令所在的环境变量名,非空时从该变量取口令;与字面 `AdminToken` 二选一,两者都非空拒启。仓库里的 `etc/player_inbox.yaml` 永远不带口令值。
- `Middlewares` 段从服务 yaml 整段复制,只屏蔽 `FetchItems` / `AckItems` 的请求体日志(评审 L12)。go-zero 的 Stat 缺省开着,这时没列这两个方法,
  `config.Validate` 就拒启,`player-inbox-migrate` Job 也一样。**所以部署脚本不能晚于这一版 Go 上线**(§2 前置)。
- `ControlRedis.PoolSizePerNode` 必须是正整数(当前 20),Redis 连接总账读同一个键;读写超时不写即各 1s(`config.EffectiveControlRedis`),ctx 截止约束由 `shared/clusterredis` 缺省开启。

**它不是什么**:不是邮件、不是资产通道。收件箱不可用不阻断进场(IB-7):scene 只退避。GM 处置只有一个域 `SCENE_GM_SANCTION`,注册了五种类型:
`GM_BLOCK_CURRENCY_GAIN` / `GM_UNBLOCK_CURRENCY_GAIN` / `GM_ATTACH_CURRENCY_DEBT`,以及 2026-11-05 起的单玩家物品获取封禁 `GM_BLOCK_ITEM_GAIN` / `GM_UNBLOCK_ITEM_GAIN`(设计 §2.2)。
**开放的只有封锁 / 解封四种**,挂欠款不开(用户拍板 2026-10-16,交接 §6 M2 / M3):
- `GM_ATTACH_CURRENCY_DEBT` 列进 `EnqueueTypes`,`config.Validate` 与装配层都拒启。GM 工具对它的请求回 `kPlayerInboxDisabled`。
- 原因一:合并语义有缺陷。scene 挂欠款会把同币种的新单合并进旧欠款,并用后来那单覆盖到期时间、原因与操作人。
  一张小单就能让大额欠款提前失效,过期欠款的剩余部分也会被复活。
- 原因二:没有撤销路径。挂错之后,v1 没有任何类型能把它撤掉。
- 合并语义、撤销类型(按金额减少)与单笔上限一起做完之前不开。

**Battle 结算域**(2026-10-30 补记):后来又加了第二个域 `SCENE_BATTLE_SETTLEMENT`(`domain=2`),只有一种类型 `PLAYER_INBOX_MSG_BATTLE_SETTLEMENT`,
生产方是 Match(`PLAYER_INBOX_PRODUCER_MATCH`,`request_id` = battle_id),走独立签名的 `EnqueueBattleSettlement` / `LookupBattleSettlement`。
这个域**禁止作废**(`VoidItem` 一律回 `kPlayerInboxItemStateConflict`),Ack 也**只认 `APPLIED`**;卡住时按 §6.1 处理,不要套用 GM 域的作废步骤。
仓库默认 `EnqueueTypes` 已列入它;未启用全球匹配的部署没有 Match 签名密钥,这时这两个方法回 Unavailable(见上表「Battle 结算入箱签名」)。

**好友赠礼域**(2026-12-21 起生产接线,[fair-monetization-v2-asset-seams.md](../design/fair-monetization-v2-asset-seams.md) §6):入账由送礼方所在的 scene 经 `EnqueueCosmeticGiftCredit` 投入(生产方 SCENE,请求号 = 礼单号),
退款由收件箱自己的退款循环产出。仓库默认 `EnqueueTypes` 同时列了 `PLAYER_INBOX_MSG_COSMETIC_GIFT_CREDIT` 与 `PLAYER_INBOX_MSG_COSMETIC_GIFT_REFUND`,两者要一起开:只开入账,被拒的到账退不了款。
**要停赠礼,用 RPC 热关停关 `SceneAppearanceClientPlayer/SendCosmeticGift`,不要从 `EnqueueTypes` 撤掉入账**:撤掉之后收件箱回 `kPlayerInboxDisabled`,scene 日志 `metric=cosmetic_gift_credit_reply_alarm reason=credit_type_disabled`,
已扣灵石的礼单留在送礼方存档里一直重投,既到不了对方也退不回来。这个域同样不许运维作废(设计 §6.2)。

---

## 2. 上线顺序与回滚下限(设计 §11.7)

**未上线阶段的起点(2026-11-01)**:全球成局的结算只经收件箱到玩家,所以仓库默认已是 `consumer_enabled: true` 加 `EnqueueTypes: [PLAYER_INBOX_MSG_BATTLE_SETTLEMENT]`。首次上线整批起步:新集群的 `infra-up` / `all-up` 直接过写前门禁(线上还没有 zone,门禁行是 `zones_consumer_enabled=0/0`),不走第 3–6 步。下面的分步顺序给上线之后的灰度和回退用,这时第 3 步的「为空」、第 4 步的 `false` 都要先改 yaml 并提交。

**严格按顺序**,每一步验收通过再进下一步。任一步失败就停在那一步,不要跳。

**前置**:
- 部署脚本要先于或同批于这一版 Go 上线。这里的部署脚本指带 `Middlewares` 整段复制与消费开关门禁的 `k8s_deploy.ps1`。
  旧脚本渲染的 ConfigMap 没有 `Middlewares` 段,新版 Go 与 `player-inbox-migrate` Job 都过不了 `config.Validate`(§1)。
- 用 2026-10-16 之前的版本写过数据的收件箱库,先按 §2.2 处理。

| 步 | 动作 | 验收 |
|---|---|---|
| 1 | 收件箱库与表就位(K8s:`infra-up` 的 `player-inbox-migrate` Job;本地:`player_inbox -f etc/player_inbox.yaml -migrate`。常驻进程只核对表结构、不建表,`Schema.AutoMigrate: true` 会拒启(`player_inbox.go` 的 `ensureSchema`);2026-12-11 更正,原文写本地可以靠启动期 AutoMigrate);TiDB 上的索引预切由 `-migrate` 自动做(§12) | `plan` 只出现 `inbox_ledger`(以及已放行的 `fence_*`)的 ADD COLUMN;`SHOW COLUMNS FROM zone_<N>_db.player_database` 末列是 `inbox_ledger`;`kubectl -n mmorpg-infra get job player-inbox-migrate` 为 1/1;`-migrate` 输出里有 `schema migration OK`(2026-12-11 起不再打印 `row shard layout check OK`:整表核对已删,见 §2.2) |
| 2 | 全部 zone 的 go/db 升到认识新字段的版本 | `kubectl get statefulset db -o jsonpath='{..image}'` 各 zone 一致 |
| 3 | 部署收件箱服务,`EnqueueTypes` **为空** | `player-inbox` 两副本 Ready;etcd 有 `PlayerInboxNodeService.rpc/...` 键;`GmSanctionPlayer` 返回 `kPlayerInboxDisabled`;写路径打印 `player-inbox consumer gate: consumer_enabled=false ... enqueue_types=0 ... OK` |
| 4 | 全部 scene 升级,`consumer_enabled=false`(`bin/etc/game_config.yaml` 仓库默认是 `true`,要走这一步先改成 `false` 并提交;K8s:逐 zone `zone-up`) | **这就是回滚下限**。存档能原样往返 `inbox_ledger`,scene 不发 Fetch(收件箱 `player_inbox_fetch_total` 不涨)。每个 scene 启动时打一行 WARN `[PlayerInbox] metric=inbox_consumer_disabled`,之后每 5 分钟补打一行:这一步出现它是预期的 |
| 5 | 打开消费:把 `bin/etc/game_config.yaml` 的 `player_inbox.consumer_enabled` 改成 `true` 并提交,再逐 zone `zone-up` 并滚动 scene(ConfigMap 变了不会自己重启 C++ 进程)。可以加 `-PlayerInboxConsumer on`,把预期写进命令(§2.1) | 门禁行变为 `consumer_enabled=true`;scene 启动行变为 INFO `[PlayerInbox] consumer_enabled=1 ...`,`metric=inbox_consumer_disabled` 不再出现;`player_inbox_fetch_total{path="fast"}` 随登录上涨,`fence` 以 `NO_STREAM` 为主 |
| 6 | 打开入箱:改服务 yaml 的 `PlayerInbox.EnqueueTypes` 并提交,重跑 `infra-up`。**GM 域只能填** `PLAYER_INBOX_MSG_GM_BLOCK_CURRENCY_GAIN`、`PLAYER_INBOX_MSG_GM_UNBLOCK_CURRENCY_GAIN`、`PLAYER_INBOX_MSG_GM_BLOCK_ITEM_GAIN`、`PLAYER_INBOX_MSG_GM_UNBLOCK_ITEM_GAIN`(按需填其中几种)。第 5 步没做完(有 zone 线上 node-config 还是 `false`),门禁会拒绝(§2.1)。<br>交易资产通道开着时,还要知道:被封禁获取的玩家参与的托管交易,交付先发买家那条。买家那条被拒时整单自动退回(货回卖家、钱回买家,寄售因此撤下,不转人工);卖家那条被拒时合同转人工,卖家解封后要 `commercefix reissue` 补发。退回本人托管的资产不受封禁影响(2026-11-10~12,数据覆写审计 r2-trade#1,见聚宝斋设计 §6.2 末) | 门禁行为 `enqueue_types=2 ... live=zones_consumer_enabled=N/N OK`(N = 线上 zone 数,两个数相等);生成期打印的 ConfigMap 里 `EnqueueTypes` 有值;一次测试处置能入箱并在测试账号上生效 |

**v1 不开 `GM_ATTACH_CURRENCY_DEBT`**(原因见 §1):
- 白名单里出现它,`config.Validate` 与装配层都拒启(`config.ParseEnqueueTypes`)。
- K8s 上先失败的是 `player-inbox-migrate` Job(同一份 ConfigMap,同样跑 Validate)。staging / prod,或 dev 带 `-WaitReady` 时,
  发布停在 Deployment 之前;dev 不带 `-WaitReady` 时脚本不等 Job,Deployment 照常滚动,新 Pod 表现为 CrashLoopBackOff。
- 部署脚本渲染期不拦它:脚本里不复制第二份禁用清单。

**回滚**:回退到下限(第 4 步的版本)以上的**镜像**都安全。只回退镜像,不回退开关:
- 用 `kubectl rollout undo`,或用**当前检出**的 `k8s_deploy.ps1` 配旧 `-NodeImage` / `-GoSvcTag` 重跑。开关值仍取当前检出的 yaml。
- **不要检出旧 commit 再跑它的部署**。消费开关的权威值就是 git 里的 `bin/etc/game_config.yaml`,检出旧 commit 会把 `consumer_enabled` 一起回退:
  - 下限那一版(第 4 步)本身就是 `false`;
  - 旧 commit 的门禁只比那个 commit 里的两份 yaml(第 6 步之前白名单是 `[]`),所以照样放行;早于 H1 修复的脚本按 `-PlayerInboxConsumer` 缺省 `off` 渲染,根本没有门禁。
  - 结果是 scene 全部停止消费,而线上白名单仍开着:GM 处置回 `created=true`,一条都不执行。
- 确实要重跑旧 commit:先核对它的 `consumer_enabled` 与当前一致;不一致就先按 §2.1「正常关消费的顺序」关掉入箱。
  旧 commit 本身已带线上核对(§2.1 第 2 层,本次修复之后的提交)时,它的门禁读到 infra 线上白名单非空会拒绝;更早的提交没有这一层,不会拒。
- **低于下限**(scene 或 go/db 回到不认识 `inbox_ledger` 的版本)是破坏性变更,按 §11 的前置步骤执行。

**为什么第 4、5 步要分开**:scene 旧版本按组件重建存档会丢掉新字段;go/db 旧版本按主键只更新已知列,账本列会停在旧值(违反 IB-3)。先让全部 scene / go/db 都「认识并原样回写」,再开消费,任何时刻回退都不会丢账本。

### 2.1 消费开关与写前门禁(评审 H1)

以前 `-PlayerInboxConsumer` 默认 off、不粘滞,包装入口也不透传。开了消费之后,任何一次 `k8s-release-zone` / `zone-up`
都会把它写回 `false`;GM 处置照样回 `created=true`,却一条都不执行,也进不了任何告警。现在的规则:

- **权威值只有一份**:git 跟踪的 `bin/etc/game_config.yaml` 的 `player_inbox.consumer_enabled`,与 `EnqueueTypes` 取服务 yaml 同口径。
  `k8s_deploy.ps1` 把 `player_inbox` 段整段复制进 node-config(`periodic_fetch_minutes` 一起带过去)。渲染值不从集群取;
  集群现状只用于下面写前门禁的交叉核对。
- 脚本读的是**工作区文件**,不是 HEAD。staging / prod 的真部署要求这两份 yaml 相对 HEAD 没有未提交改动,否则拒绝;dev 与 DryRun 只告警。
- 值只认小写 `true` / `false`。缺键,或写成 `yes` / `True` 等,生成期直接 throw。
- 这份 yaml 本机 scene 也读,改了它本机同时生效。本机副本 scene 读 `bin/etc/game_config_instance.yaml`,那里没有这一段,所以永远不消费。
  K8s 的副本池与主 scene 共用同一份 node-config,不受影响。
- **开 / 关消费 = 改 yaml 并提交**,再逐 zone `zone-up` 并滚动 scene。
- `-PlayerInboxConsumer on|off` **只核对、不改值**:留空就不核对;给了值而与 yaml 不一致,在任何写操作之前拒绝,并提示去改 yaml。
  所以旧命令 `zone-up -PlayerInboxConsumer on` 不再能打开消费。
- **写前门禁**(`Assert-PlayerInboxConsumerGate`):`zone-up` / `all-up` / `infra-up` 都判,先于任何集群写操作,拦「消费端关、入箱开」。分三层:
  1. **当前检出里的两份 yaml**:`consumer_enabled=false` 而服务 yaml 的 `EnqueueTypes` 非空。
     这一层只拦同一个检出里的矛盾。zone 与 infra 分开部署、可以来自不同 commit,它拦不住「检出旧 commit 重跑 zone-up」,也拦不住「先跑 infra-up」。
  2. **另一侧线上的值**(非 DryRun,只读,`Read-PlayerInboxGateLiveFacts`):
     - 本次把 `false` 渲染进 node-config(`zone-up`、`all-up -SkipInfra`):读 infra 线上 `go-svc-player-inbox-config` 的白名单,非空即拒。
       不带 `-SkipInfra` 的 `all-up` 不读:它先把 yaml 的白名单写进 infra,zone 才滚动,第 1 层核过的就是这一份。
     - 本次把非空白名单渲染进 ConfigMap(`infra-up`、`all-up`):读线上全部 `<-NamespacePrefix>-*` namespace 的 node-config,有 zone 不是 `true` 即拒。
       `all-up` 先部署白名单、后部署 zone,所以「同一提交里开消费又填白名单」不能用一次 `all-up` 完成:先 `all-up -SkipInfra` 或逐 zone `zone-up`。
     - 读不到(kubectl 失败、没有跨 namespace 的读权限、ConfigMap 形状不对)就拒绝。DryRun 不读集群,门禁行写 `live=skipped(dry-run)`。
     - **局限**:读的是 ConfigMap,不是进程。C++ 与 go-zero 只在启动时读配置,ConfigMap 改了而 Pod 没滚动,门禁看到的就不是生效值。
       所以每一步仍要按验收确认生效(scene 启动行、`GmSanctionPlayer` 的回包),再进下一步。
  3. **来源**:staging / prod 的真部署要求两份 yaml 已提交(见上)。
  - 明知如此仍要部署(例如紧急关消费,来不及先清白名单):直接调 `tools/scripts/k8s_deploy.ps1`,显式传 `-AllowPlayerInboxConsumerOff`。
    它只豁免第 1、2 层,打一条警告放行,不改渲染值。staging / prod 仍要先提交改过的 yaml(第 3 层不豁免)。
  - **包装入口没有这个开关**:`dev_tools.ps1`、`k8s_image.ps1` 都不认它(加上只会报「找不到参数」)。
    紧急关消费之后 git 停在「`false` + 白名单非空」,此后包装入口的部署都会被拒。
    出路是先把 `EnqueueTypes` 改回 `[]` 并提交、重跑 `infra-up`,也就是下面的正常顺序,门禁随之放行。
  - **灾难恢复**走 [PITR 手册](./mysql-backup-pitr-runbook.md) §4.0,起服时的 `zone-up` 同样过这道门禁。`zone-up -DryRun` 只判第 1 层;第 2 层不读集群,第 3 层只告警。
    这两层要到真 `zone-up` 才判,那时 zone 已经停服。所以停服之前先核对两件事,否则 `zone-up` 被拒、zone 停在停服状态:
    - 当前检出 yaml 里 `consumer_enabled=false` 时,infra 线上的 `EnqueueTypes` 必须已经是空的
      (`kubectl -n mmorpg-infra get cm go-svc-player-inbox-config -o yaml` 里找 `EnqueueTypes`);
    - staging / prod:两份 yaml 没有未提交改动(`zone-up -DryRun` 的输出里不能有 `player-inbox consumer gate: uncommitted changes against HEAD ...` 这条警告)。
  - 放行时打一行 `player-inbox consumer gate: consumer_enabled=<值> (...) enqueue_types=<N> (...) head=<sha> worktree=<clean|dirty> live=<线上核对> OK`,
    发布记录里会留着它。
- **关消费就是停掉全球结算**(2026-11-05 补,第二轮审计 r2-inbox#1):Battle 结算域(§1)和 GM 处置域共用这两个开关,没有按域的开关。
  写前门禁把 `PLAYER_INBOX_MSG_BATTLE_SETTLEMENT` 也算进 `EnqueueTypes`,消费关着时白名单必须为空,所以 Battle 结算一定跟着停:
  - 关入箱(下面第 1 步)之后,Match 首投回 `kPlayerInboxDisabled`,个人结算原件留在 Match TiDB 的 `match_battle_settlement_source`。
    `match_outcome_outbox_backlog_rows{kind="first"}` 只涨不降、`match_outcome_outbox_delivery_total{kind="first",outcome="failed"}` 一直在涨,关着期间这是预期的。
  - 关消费(第 2 步,或用 `-AllowPlayerInboxConsumerOff` 紧急关)之后,scene 不再拉取,已入箱的结算停在 PENDING,奖励不发。
  - 两种情况下,这段时间打完全球局的玩家 ready 票都一直占着(state 3,Match 只凭 APPLIED 收据放票,§6.1),重开之前进不了全球匹配;
    `max_pending=1` 也挡住他们之后的结算。
  - 原件不会丢:按 §2 第 5、6 步重开之后,Match 的发件箱按原件重投、scene 照常执行,ready 票自行释放,不需要人工补发或放票。
    关消费之前把这段停摆写进工单,窗口越短越好。
- **正常关消费的顺序**:
  1. 先把 `EnqueueTypes` 改回 `[]` 并提交,重跑 `infra-up`;确认 `GmSanctionPlayer` 回 `kPlayerInboxDisabled`,这一步才算生效。
  2. 再把 `consumer_enabled` 改回 `false` 并提交,逐 zone `zone-up` 并滚动 scene。
  - 顺序反了:第 2 层读到 infra 线上白名单仍非空,`zone-up` 被拒。前提是非 DryRun,且 infra 的 ConfigMap 确实还是旧值;
    改了 ConfigMap 而 player-inbox 的 Pod 没滚动这种情况它看不出来,所以第 1 步要以 `GmSanctionPlayer` 的回包为准。
- **开消费的顺序**(上线第 5、6 步):全部 zone `zone-up` 并滚动 scene、scene 打出 `consumer_enabled=1` 之后,才提交 `EnqueueTypes` 并跑 `infra-up`。
  顺序反了:`infra-up` 读到有 zone 线上还是 `false`,被拒。

**怀疑开关被关了**:直接的信号是 scene 侧的 `ScenePlayerInboxConsumerDisabled`(warning,按 zone 报,2026-11-27 起);
间接的是收件箱侧的 `PlayerInboxConsumerMaybeDisabled`(warning,6 小时有入箱却没有一次放行的拉取,不分 zone)。
1. 看是哪个 zone、哪几台。`ScenePlayerInboxConsumerDisabled` 按 namespace 报(一个 zone 一个 namespace),值是开关关着的 scene 台数;
   直接查 scene 指标:
   ```promql
   count by (namespace) (scene_player_inbox_consumer_enabled == 0)
   ```
   去掉 `count by` 就看到是哪几个 instance。收件箱全服一份、它的指标不分 zone,定位到 zone 只能靠 scene 的指标。
   要看何时开始,再查这些 scene 的日志 `metric=inbox_consumer_disabled`(启动时一条 WARN,之后每 5 分钟补打)。流选择器必须是
   sidecar 真会打的标签 `{job="cpp_nodes", service="scene"}`(C++ 日志没有 `app` 标签,写 `{app=...}` 的查询恒为空)。
2. 核对 git 里的 `bin/etc/game_config.yaml`,以及该 zone node-config 里 `game_config.yaml` 的 `player_inbox` 段。
   常见原因:yaml 被改回 `false`、检出开消费之前的旧 commit 重跑了 `zone-up`(§2「回滚」),或部署时用了 `-AllowPlayerInboxConsumerOff`。
3. 按第 5 步重开并滚动 scene。
- `PlayerInboxConsumerMaybeDisabled` 的误报:6 小时内新入箱的目标玩家全部离线时也会亮。这时 `player_inbox_fetch_total{fence="no_stream"}`
  仍随登录上涨,`ScenePlayerInboxConsumerDisabled` 也不亮,说明 scene 在拉。
- 它的局限:别的 zone 有条目被投递,就会盖住关了开关的那个 zone。逐 zone 看第 1 步的 scene 指标;写前门禁才是主防线。

### 2.2 分片公式改为 mix64 之前写过的库(评审 L5)

2026-10-16 起 `RowShard = mix64(player_id) % 64`,之前是 `player_id % 64`。旧公式写出的行,对所有按玩家的读写**静默不可见**:
- 锁内判重读不到旧行,同一 `request_id` 重试会再入箱一次(IB-2 失效);
- 旧的 PENDING 行再也拉不到;
- 旧流行若挂着 `notify_due_ms`,所在分片的提醒补发每一轮都整片报错。

原先启动与 `-migrate` 在表结构对齐之后逐表扫 `(shard, player_id)`(`inbox.CheckRowShards`),不一致就拒启、以退出码 4 退出。**2026-12-11 起这道整表核对已删除**:每场战斗结算都会入箱,表只增不减,每次启动扫全表的代价随行数线性增长。理由与没采用的做法见设计 §4.2 的 2026-12-11 修订。

现在怎么发现旧公式的库:
- **TiDB**:收件箱的表 2026-12-11 起是聚簇主键,之前建的都是非聚簇。旧库的表过不了 `schemamigrate` 的主键布局守卫:`-migrate` 以退出码 4 退出,常驻启动拒启,报 `primary key layout mismatch: table player_inbox_... is NONCLUSTERED on TiDB, proto declares CLUSTERED`。
- **MySQL 开发库**:没有这道守卫,启动不会拦。只有旧流行挂着 `notify_due_ms` 时才有症状:所在分片的提醒补发每一轮都报 `inbox: corrupt stream row shard=… player_id=…`;其余旧行静默不可见,不报任何错。所以用 10-16 之前的版本写过数据的库,不要等症状,直接按下面清表。

处置:
- **只在一次性的开发 / 测试库上**清表重来;其他库停下来上报,不要删行。项目尚未上线,负责人已定玩家数据可以完全清空。
- 清表(或整库重建)之后,再跑 `player_inbox -f etc/player_inbox.yaml -migrate`,输出里应有 `schema migration OK`;直接启动时不拒启即通过:
  ```sql
  -- 只在一次性的开发 / 测试库上执行
  DROP TABLE IF EXISTS mmorpg_player_inbox.player_inbox_stream, mmorpg_player_inbox.player_inbox_item,
    mmorpg_player_inbox.player_inbox_audit, mmorpg_player_inbox.player_inbox_gift_refund,
    mmorpg_player_inbox.player_inbox_gift_ledger, mmorpg_player_inbox.schema_migrations;
  ```
- 被删掉的未决处置不会再执行,还要的话用新的 `request_id` 重下。
- zone 库的 `inbox_ledger` 不用动:新流行的 seq 带时间下界(§8),一定大于旧号。

---

## 3. 运维接口的调用方式

所有 `PlayerInboxAdmin` 方法都要 metadata `x-admin-token`。口令为空 = 整个运维面停用(返回 `PermissionDenied` 或停用错误,以服务实现为准),**这不是故障**。

```powershell
# K8s:从运维机转发(不要把服务暴露到集群外)
kubectl -n mmorpg-infra port-forward svc/player-inbox 50950:50950

# 口令只放进当前进程环境,不要写进命令历史文件或工单
$env:PLAYER_INBOX_ADMIN_TOKEN = '<从密钥库取>'

# 查询某玩家各域概况(含 max_fence_epoch)
grpcurl -plaintext -import-path . -proto proto/player_inbox/player_inbox_admin.proto `
  -H "x-admin-token: $env:PLAYER_INBOX_ADMIN_TOKEN" `
  -d '{"player_id": 123456}' 127.0.0.1:50950 player_inbox.PlayerInboxAdmin/GetSummary
```

- 在仓库根目录执行(proto 的 import 路径以仓库根为准)。
- 其它方法同法:`ListItems`(`player_id` + `domain` + 可选 `state`,`after_seq` 翻页,`limit ≤ 200`)、`LookupByRequest`、`VoidItem`、`ReconcilePlayer`、`GmSanctionPlayer`、
  `GetItemGainBlocks`(查单玩家物品获取封禁,§4.1)。
- 枚举在 JSON 里可写名字,例如 `"domain": "PLAYER_INBOX_DOMAIN_SCENE_GM_SANCTION"`、`"state": "PLAYER_INBOX_ITEM_PENDING"`。
- `LookupByRequest` 按 GM 工单查条目:`-d '{"player_id": 123456, "producer_kind": "PLAYER_INBOX_PRODUCER_GM", "request_id": <工单里的 request_id>}'`。
  作废之后确认终态都用它(§5.2、§6)。
- 所有响应的业务错误在 `error_message`(tip 段 29000,`kPlayerInbox*`;参数不合法是通用的 `kInvalidParameter`);只有 `kPlayerInboxStoreUnavailable` 是服务端故障。
  例外:`ReconcilePlayer` 读到结构不合法的账本时也回它,重试不会好(§10.3)。

**审计能不能对到人**(评审 L8):写操作的审计行记 `operator`(调用方自报)和 `peer_addr`(对端地址)。
- 按上面的方法经 `kubectl port-forward` 调用时,`peer_addr` 恒为回环地址;口令又是共享的,所以审计行本身对不到人。
- 要对到人,只能看 kube-apiserver 审计日志里 `pods/portforward` 子资源的记录:谁、什么时候、转发到哪个 Pod。
  前提是集群开了 apiserver 审计,且审计策略记录这个子资源;没开就对不到人。
- 所以每次写操作都要在工单里记下操作人与时间,请求里的 `reason`(处置)或 `note`(作废)写工单号。由凭据推出 operator 是中期项,还没做。

**口令轮换**:换环境变量 `MMORPG_PLAYER_INBOX_ADMIN_TOKEN` 后重跑 `infra-up`。Pod 模板上的口令指纹会变,Deployment 自动滚动,旧口令随旧 Pod 退场。
不注入口令(任何档位)= 运维接口停用;注入了则 staging / prod 的占位口令、短于 32 位,任何档位短于 16 字节或与其它口令相同,部署在写操作之前被拒。
**停用运维面**:不带 `MMORPG_PLAYER_INBOX_ADMIN_TOKEN` 重跑 `infra-up`,残留 Secret 会在新 Deployment 之后删除。

---

## 4. GM 处置与批量处置脚本规范

### 4.1 单条处置的生产方契约(设计 §6.2)

- `request_id` 与 `issued_at_ms` **按工单只生成一次**,先记进工单再发第一次请求;**重试原样带回两者**。
- 刷新 `issued_at_ms` 重试会得到 `kPlayerInboxIdempotencyConflict`:这是保护,不要「换个时间再试」。
- `issued_at_ms` 只接受 `[now−7d, now+5min]`;超过 7 天的工单不能重放,只能用新的 `request_id` 重新下一条。
- 响应 `created=false` = 同键同内容已存在(DUPLICATE),返回原 `seq` 与当前状态,**算成功**。
- `operator` 必填(≤ 64B),`reason` 必填(≤ 256B);`attach_debt.gm_operator` 由服务端用 `operator` 覆盖。
- 处置是按 seq 严格顺序执行的。**要改主意,下一条新的处置**(新 `request_id`):例如封锁之后要解封,就下一条解封;
  v1 没有「人工补发」,把旧条目挪到队尾会颠倒封锁与解封的先后(设计 §7.9)。
- **单玩家物品获取封禁**(设计 §2.2):`block_item_gain` / `unblock_item_gain`,载荷只有 `item_config_id`(Item 表 id,不是实例 guid)。
  它只挡这名玩家今后对这个配置的新增获得,不扣已有库存;已经到手的用 BatchRecallItems 回收。入箱只校验配置号非 0、**不核对物品表**,
  写错的号只会封住一个发不出来的号,所以下单前先按当前物品表核对配置号。scene 在玩家出战斗后执行;生效之后,战斗结算只跳过被封的掉落
  (这一局不发、解封后不补发,其余照常应用,见 §6.1 表「产出封禁」),其它获得入口整批拒绝。示例:
  ```powershell
  grpcurl -plaintext -import-path . -proto proto/player_inbox/player_inbox_admin.proto `
    -H "x-admin-token: $env:PLAYER_INBOX_ADMIN_TOKEN" `
    -d '{"player_id": 123456, "request_id": <工单里的 request_id>, "issued_at_ms": <工单里的签发时刻>, "block_item_gain": {"item_config_id": 30045}, "reason": "工单 #123 复制道具", "operator": "ops_alice"}' `
    127.0.0.1:50950 player_inbox.PlayerInboxAdmin/GmSanctionPlayer
  ```
  玩家侧拒绝码是 `kAssetBlocked`(27005「该资产当前被禁止获取」;商店购买回 `kMysteryMerchantItemBlocked`)。
- **查询某玩家的物品获取封禁**(2026-11-06 起,设计 §2.2):`GetItemGainBlocks`,只读、不写审计。
  ```powershell
  grpcurl -plaintext -import-path . -proto proto/player_inbox/player_inbox_admin.proto `
    -H "x-admin-token: $env:PLAYER_INBOX_ADMIN_TOKEN" `
    -d '{"player_id": 123456}' 127.0.0.1:50950 player_inbox.PlayerInboxAdmin/GetItemGainBlocks
  ```
  回包两部分要一起看:
  - `blocked_item_config_ids`:玩家**已落盘**存档里的本人封禁表(经 data_service `GetPlayerItemGainBlock` 读存档库),玩家下次登录就按它判。
    `found=false` = 读不到存档(从未建角或角色没建完),这时列表为空**不代表没封**。
  - `pending`:还没生效的物品封禁 / 解封单(GM 域里仍 PENDING 的条目,按 `seq` 升序,scene 照这个顺序执行),载荷已解出 `item_config_id`。
    刚下的封禁在玩家上线并出战斗之前只出现在这里;`delivery_count > 0` 的已投递过,可能已在 scene 内存里执行、正等存盘后确认,
    这时它也可能同时出现在 `blocked_item_config_ids` 里(封禁与解封天然幂等,不矛盾);`directive = VOID` 是已挂作废、等消费方裁决。
    `item_config_id = 0` 是载荷损坏(scene 会判 REJECTED,不会生效),服务端同时打 ERROR `GetItemGainBlocks undecodable payload`。
  - 不含**全服**封禁:那是 scene 节点上的线程级集合,不在玩家存档里。
  - 读存档或收件箱库失败回 `kPlayerInboxStoreUnavailable`,重试即可;回包不带任何列表,不要把它当成「没封」。

### 4.2 批量处置脚本(限速与重试)

批量脚本(按名单对很多玩家下同一类处置)必须满足下面全部规则,评审时逐条核对:

1. **先落盘名单与键**:为每个玩家生成 `(player_id, request_id, issued_at_ms)` 写进本地 CSV / 工单附件,**写完才开始发请求**;
   脚本中断后从这份文件续跑,不重新生成任何键。`request_id` 用 64 位随机数或工单号派生,不能用自增计数器(两次跑会撞)。
2. **限速**:单个脚本并发 ≤ 4、总速率 ≤ 20 次/秒(GM 域按小量设计,入箱持流行锁;值待压测确认)。多个运维同时跑脚本时总速率合计不超过这个数。
3. **只重试可重试的失败**:gRPC `Unavailable` / `DeadlineExceeded`,以及 `kPlayerInboxStoreUnavailable`。
   指数退避(起 200ms、封顶 5s、±20% 抖动),**单条最多 5 次、单条总预算 30s**;超出就把这一条标为「未完成」写回 CSV,继续下一条,不无限重试。
4. **不重试、直接记录并跳过**:`kPlayerInboxPlayerNotFound`、`kPlayerInboxPayloadInvalid`、`kPlayerInboxPayloadTooLarge`、
   `kPlayerInboxTextTooLong`、`kPlayerInboxIssuedOutOfWindow`、`kPlayerInboxUnknownType`、`kPlayerInboxIdempotencyConflict`、`kPlayerInboxFull`。
   `Conflict` 说明名单或脚本有缺陷,**停下整批**查清再继续;`Full` 说明该玩家未决条目已满(`max_pending` 64),先查这名玩家为什么不消费。
5. **`kPlayerInboxDisabled` 立刻停整批**:白名单没开或被关了,不是这条的问题。v1 的 `attach_debt` 一律回它(§1),脚本不要发这类处置。
6. **结束时出对账表**:成功(`created` / DUPLICATE)、跳过(按错误码分组)、未完成三类计数,附在工单上;未完成的按第 1 条续跑。
7. 脚本只打印 `player_id` 与错误码,**不打印口令**,不把口令写进 CSV。

---

## 5. 告警处置(`deploy/k8s/player-inbox-alerts.yaml`)

**收件箱服务的 Prometheus 规则**(五组:correctness / stuck / payload-clear / loop-liveness / info,另加公共规则一条):

| 告警 | 级别 | 含义 | 处置 |
|---|---|---|---|
| `PlayerInboxFenceRegressed` | critical | 判 STALE,且 Redis 当前值不大于请求 epoch:核心 Redis 的 `owner_epoch` 倒退了 | §7 |
| `PlayerInboxCursorAhead` | critical | 消费方账本水位 ≥ 收件箱 `next_seq`:收件箱库被恢复过或流行被删 | §8 |
| `PlayerInboxAckAnomaly` | critical | Ack 出现 MISMATCH / CONFLICT / NOT_DELIVERED / SKIP_NOT_REQUESTED / UNKNOWN_SEQ | §5.1 |
| `PlayerInboxCursorBehind` | critical | 玩家加载的存档里,没有他自己确认过、收件箱已经终结的条目:存档回到了更早的时刻。那几条不会再投,要人工补 | §10.1 |
| `PlayerInboxGiftRefundConflict`、`PlayerInboxGiftRevokeManual`、`PlayerInboxGiftItemRejectedByScene` | critical | 好友赠礼的退款或撤回停在半路,不会自己好 | §5.4、§5.5 |
| `PlayerInboxGiftRefundRejected`、`PlayerInboxGiftRevokeRejected` | warning | 退款或撤回一直进不了对方的收件箱,行留着重试 | §5.4、§5.5 |
| `PlayerInboxConsumerMaybeDisabled` | warning | 6 小时内有新入箱,却没有一次放行的 Fetch:scene 消费开关可能被关了 | §2.1 |
| `PlayerInboxDeliveredUnackedTooOld` | warning | 最近 24 小时内投递过的行里,已投递未确认最老的超过 1 小时 | §6 |
| `PlayerInboxPoisonSuspect` | warning | 最近 24 小时内投递过的行里,有条目投递 ≥ 5 次仍未终结 | §6;先看 ERROR `Item delivered N times without ack` 的 `domain`,Battle 域(`domain=2`)按 §6.1、好友赠礼域(`domain=3`)按 §5.4 与 §5.5,这两个域**禁止作废** |
| `PlayerInboxNotifyBacklog` | warning | 在线提醒从流行最后一次写入起悬了 5 分钟以上没落定(退避中的也算) | §5.3 |
| `PlayerInboxSqlPoolSaturated` | warning | 某副本独占库连接池在用 > 90% 持续 15 分钟(`go_sql_*{db_name="player_inbox"}`) | 看 `go_sql_wait_duration_seconds_total` 与 `player_inbox_fetch_total`、`player_inbox_ack_total` 的增速;调大池要同步 MySQL 连接总账与 `max_connections` |
| `PlayerInboxSettledUnknown` | warning | UNKNOWN 报告以 SETTLED_UNKNOWN 收尾 | 对照 scene 的 `[PlayerInbox] applied` 日志与玩家存档人工核实,必要时用新 `request_id` 重下 |
| `PlayerInboxPayloadClearShardsUnowned` | warning | 各副本负责置空载荷的分片加起来不到 64,没人负责的那几片过期载荷一直留着。不影响玩家数据,只是库一直涨 | 看收件箱 ERROR 日志 `Shard owners:`,再按实例比对 `player_inbox_payload_clear_owned_shards` 与 etcd 里 player_inbox 的注册;归属恢复后自己补清,不用手工处理 |
| `PlayerInboxLoopStalled` | warning | 某个副本的某个后台循环 4 小时没跑完一轮:卡在某一轮里,或每一轮都 panic。欠玩家的赠礼退款、撤回会晚到,不丢 | 先留下这个副本的 goroutine 栈,再重启它;各个 `point` 停住的后果写在告警正文里 |
| `GaugeReadingStale{reading="player_inbox.scan_gauges"}`(公共规则,在 `go-background-alerts.yaml`) | warning | 没有一个副本扫得出积压:`PlayerInboxDeliveredUnackedTooOld`、`PlayerInboxPoisonSuspect`、`PlayerInboxNotifyBacklog` 此刻不响,不代表没事 | §5.6 |
| `PlayerInboxDeliveredUnackedStale` | info | 有最后一次投递早于 24 小时、仍未确认的行 | §6;一般不用处置 |
| `PlayerInboxForceVoided` | info | 有已投递的行被强制终结(`VoidItem mode=FORCE_MISMATCH`) | 对照审计 `action=FORCE_VOID` 与工单(§5.2) |
| `PlayerInboxOpenItemsTrend` | info | 最老未决条目超过 30 天(多为流失玩家) | 只看趋势 |

**scene 侧的 Prometheus 规则**(`scene.player-inbox` 组,2026-11-27 起,设计 §9.4.1)。原来这里是告警文件头的 9 条 LogQL 值班固定查询:
scene 的收件箱信号只打日志,而 Loki ruler 一直没接线,查询不会自己响。scene 节点有 Prometheus 出口(`MMORPG_METRICS_PORT`),
信号由 `PlayerInboxSystem::WriteMetrics` 导出后全部改成 PromQL,级别与阈值沿用原查询。规则按 namespace 报(一个 zone 一个 namespace);
具体是哪名玩家,在 Loki 里按「按人排查的日志」一列查同名 scene 日志(行内带 `player_id`,日志一律保留,键名不变):

| 告警 | 级别 | 读的指标 | 含义 | 按人排查的日志 | 处置 |
|---|---|---|---|---|---|
| `ScenePlayerInboxReplayMismatch` | critical | `scene_player_inbox_events_total{event="replay_mismatch"}` | 回放核对失败(IB-9):账本环里同 seq 记的是另一个 request_id。该玩家该域停用,每次落地都会再停 | `metric=inbox_replay_mismatch`(带 `ledger_request_id=`) | §5.2 B |
| `ScenePlayerInboxDomainHalted` | warning | `scene_player_inbox_halted_player_domains{reason}` | 此刻有停用的(玩家, 域),告警带 `reason`(`unknown_type` / `replay_mismatch` / `ack_anomaly` / `version_skew` 等)。停用对当前实体一直有效,实体重建(重新登录,或换到别的节点)后才重拉。规则套 10 分钟 `max_over_time`,玩家离开后还亮 10 分钟 | `metric=inbox_halted`(停用那一刻一条 ERROR,之后每 5 分钟一条带 `relog=1` 的 WARN) | 按 `reason`:§5.2 / §5.1;`version_skew` 按 §5.2 A′,不要作废 |
| `ScenePlayerInboxUnknownType` | warning | `scene_player_inbox_events_total{event="unknown_type"}` | scene 不认识这个类型或指令(新类型先于 scene 支持被加进白名单),停在这一条,不记 REJECTED | `metric=inbox_unknown_type` | §5.2 A |
| `ScenePlayerInboxAckAnomaly` | warning | `scene_player_inbox_events_total{event="ack_anomaly"}` | scene 收到异常 Ack 回包(结果异常,或服务端回 InvalidParameter),停用该域 | `metric=inbox_ack_anomaly` | §5.1 |
| `ScenePlayerInboxLedgerInvalid` | warning | `scene_player_inbox_ledger_invalid_players` | 此刻有玩家的已落盘账本结构校验不过(或已落地却缺账本组件),收件箱全部域停用。规则套 10 分钟 `max_over_time` | `metric=inbox_ledger_invalid`(`source=loader` / `source=apply_gate`,带 `reason=`) | §10.4 |
| `ScenePlayerInboxRegistryBroken` | warning | `scene_player_inbox_registry_broken` | 有 scene 的处置注册表自检失败,整个节点停用消费;值是台数 | `metric=inbox_registry_broken`(`detail=` 写明哪一项不过) | §10.4 |
| `ScenePlayerInboxConsumerDisabled` | warning | `scene_player_inbox_consumer_enabled` 为 0 的台数 | 有 scene 的 `consumer_enabled` 关着;上线第 4–5 步之间出现是预期的 | `metric=inbox_consumer_disabled` | §2.1 |

只看趋势、不告警(info 看板查询,写在告警文件头):
- 延后原因分布:`sum by (namespace, reason) (increase(scene_player_inbox_deferral_starts_total[10m]))`。原因变化才计一次,与 `metric=inbox_deferred` 的行数一致;判断见 §6 第 2 步。
- 离开本节点时没能补发 Ack 的行:`sum by (namespace, result) (increase(scene_player_inbox_leave_ack_total{result=~"delivered_undecided|not_durable|fetch_inflight|ack_inflight|not_sent"}[1h]))`。不是故障,见 §6。
- `scene_player_inbox_events_total` 另两个取值 `stale_owner`(Fetch 被围栏判 STALE)、`battle_duplicate_request`(同一局换新 seq 重投,只记 APPLIED)只导出、不告警。

按人查 scene 日志:流选择器一律写 `{job="cpp_nodes", service="scene"}`,逐 zone 再加 `zone="<zone 名>"`,再按行过滤 `[PlayerInbox]` 与 `metric=inbox_<名字>`。
C++ 业务日志只落文件、由 Alloy sidecar 送 Loki,sidecar 不打 `app` 标签:写成 `{app=~"scene.*"}` 的查询恒为空,会被误判成「没有问题」。

告警不再数日志:停用、账本损坏、节点级停用都是抓取时现算的 gauge,问题还在就一直亮。问题还在时 scene 仍按节拍补打同一行
(两行间隔钉在 10 分钟之内,scene 规则头文件里 `kSceneLogAlertWindowMs` 的 `static_assert`),所以告警亮着时的任何 10 分钟窗口里都能按 `player_id` 搜到。
例外:停用或判坏之后实体活不到下一次抓取就销毁的,停用 / 账本两条规则看不到;条目留在收件箱 PENDING,下次落地会再停。
停用的,收件箱侧的 `PlayerInboxDeliveredUnackedTooOld` / `PlayerInboxPoisonSuspect` 也会兜住;账本损坏的从不拉取,收件箱侧没有记录,等他下一次在线满一个抓取间隔才报。

### 5.1 Ack 异常结果

- **CONFLICT**:终态行与 scene 报告的结局不同。**永不翻转**(IB-4)。保留现场:`ListItems` 导出该行、对照 scene 日志里同 seq 的 `[PlayerInbox]` 行与玩家存档,
  判断哪边是真;需要补偿就下一条新处置。不要改库。
- **MISMATCH**:同 seq 的 `request_id` 不一致(IB-9)。最常见于收件箱库恢复之后(§8):恢复回来的旧行与消费方账本记的不是同一条。
  scene 收到它会停用该域,之后每次落地都会再停;按 §5.2 B 解卡。
- **NOT_DELIVERED / SKIP_NOT_REQUESTED / UNKNOWN_SEQ**:scene 报告了从未投递给它的行、或在没有作废指令时报 SKIPPED、或报告了不存在的 seq。
  只会来自 scene 缺陷或内网伪造(设计 §1.6)。按 ERROR 日志里的 `peer` / `scene_node_id` 定位 scene 节点与版本;状态没改,不需要回滚任何东西。
- **整次 Ack 回 InvalidParameter**:scene 发出的确认列表不合法(seq 不升序、超过上限等),只会来自 scene 缺陷。
  只有 scene 日志 `metric=inbox_ack_anomaly` 看得到,收件箱侧没有对应告警。scene 停用该域,不再重发;按 scene 版本查缺陷。

### 5.2 停用的解卡:未知类型与 MISMATCH(评审 M1)

scene 对一条投递的判定顺序是:先按账本分类,只有新条目才看作废指令,最后才查执行器。
- 账本里已执行过(回放):照报原结局,不看指令。
- 水位已过、原结局已挤出最近结局环:报 UNKNOWN,收件箱以 SETTLED_UNKNOWN 收尾。
- 账本环里同 seq 是另一个 request_id(MISMATCH):停用该域,什么都不确认,**不看指令**。
- 新条目挂着 VOID 指令:**不查执行器、不解码载荷**,直接记 SKIPPED。不认识的类型也一样(第 B 批起)。
- 新条目没有指令:查执行器,不认识的类型就停用(不记 REJECTED)。

所以两种停用的解法不同。停用对当前实体一直有效:解卡之后,要等实体重建(退出完成后再登录,或换到别的节点),scene 才重拉。退出保留期内重登会复用同一个实体(同节点、owner_epoch +1),停用仍有效、不重拉;下面各处说的"下次登录"都指实体重建之后的那次。

**A. 未知类型**(`metric=inbox_unknown_type` + `metric=inbox_halted reason=unknown_type`)
1. 先止血:把该类型移出 `EnqueueTypes` 并重跑 `infra-up`(只拦新入箱),或先把 scene 升到支持它的版本。
2. 已入箱的那条有两种办法:
   - scene 升级之后,它会照常执行;
   - 不要它了:普通模式 `VoidItem`(`reason=PLAYER_INBOX_VOID_CANCELLED`,`note` 写工单号)。已投递的行只挂 VOID 指令;
     玩家下次登录时 scene 按「新条目 + VOID」记 SKIPPED,停用解除,后面的条目照常执行。
3. 用 `LookupByRequest` 确认终态:`state=VOIDED`、`finalized_by=CONSUMER`。还是 PENDING 就是玩家还没再登录。
- 日志里是 `directive=` 而不是 `msg_type=`:scene 不认识这个指令值,只会来自版本错位,升级 scene。

**A′. 版本错位**(`metric=inbox_halted reason=version_skew`,前一行 ERROR `Executor reported version skew` 带 `seq` / `type` / `request_id`;2026-10-19 起)

scene 认识这个类型,但本版本不能安全执行这一条。先按日志分开来源(前两个只出现在 GM 处置域):
- **欠款带新字段**:挂欠款时,玩家同币种的既有欠款带着更新版本的字段(更新版本的 scene 写下的,见 `mixed-version-persist-field-protection.md` §4.4)。日志 `AttachCurrencyDebt version skew: existing debt carries fields unknown to this version`。
- **新币种**(2026-10-23 起):载荷里的币种不在本版本 scene 的取值表内,日志 `metric=persist_version_skew where=inbox_currency`,带 `executor` / `currency_type`。收件箱入箱已按 `proto/common/base/currency_type.proto` 拒绝写错的值,所以这只可能是更新版本加的币种:GM 在 scene 全量升级之前就对新币种下了处置(发布纪律不允许)。处置同下面第 1、2 条;第 3 条不适用,升级到认识这个币种的版本即解除。
- **载荷带新字段**(2026-11-11 起,所有域都适用,包括战斗结算):载荷里有本版本 scene 不认识、也不是已退役(reserved)的字段,日志 `metric=persist_version_skew where=inbox_payload`,带 `type` / `field=<消息全名#字段号>`。这一条不调执行器。来源是更新版本的生产者(Go 各服务、battle 节点)在 scene 全量之前就写了新字段,违反了发布次序(`mixed-version-persist-field-protection.md` §13 第 7 条)。处置同下面第 1、2 条,升级到认识这个字段的版本即解除。
- **不属于本节**:`metric=persist_version_skew where=battle_item` / `where=battle_pet`(2026-11-11 起)。战斗结算里的物品或宝宝种类在本节点配置表里查不到,这不停用本域,是**整笔延后**、本地退避重试,配置热更到本节点即自愈。处置见 §6.1 表里「物品 / 宝宝配置在本节点表里查不到」一行。

**先排除版本错位再处理毒消息**:同一名玩家在几台旧版本节点之间换图或重建实体,每次重拉都会让这一行的 `delivery_count` +1,可能触发 `PlayerInboxPoisonSuspect`。告警指引的 `VoidItem(reason=QUARANTINED)` 会把一条合法处置作废:先查该玩家 scene 日志里有没有 `reason=version_skew` 或上面两种日志,有就按本节处理。
出现在新旧 scene 混跑(滚动发布、金丝雀)期间;整体回滚到不认识这些字段的版本之后不会自行消失(见第 3 条)。这一条不记账、不确认,已定的前缀照常确认,行留在收件箱 PENDING。同域排在它后面的处置(例如 `GM_BLOCK_CURRENCY_GAIN`)也一起停住。
1. 不要作废它,它是合法处置。让全网 scene 跑认识这些字段的版本,也就是把滚动发布走完;玩家下次落到这种节点时(实体重建之后)照常执行。
2. 确实不要它了,或必须先让同域后面的处置执行:同 A 第 2 条,普通模式 `VoidItem`。玩家下次登录时按「新条目 + VOID」记 SKIPPED。要重下这笔欠款,等认识这些字段的版本全量上线后再用新的 `request_id` 重下;仍跑旧版本时重下会再次 `version_skew`。
3. 已经整体回滚到不认识这些字段的版本:数据里的欠款仍带着新字段(旧版原样携带),玩家每次重新落地都会再停用一次。只有三种情况会解除:重新升级到认识这些字段的版本;按第 2 条 `VoidItem`;那笔同币种欠款被 `AddCurrency` 扣到还清而删除(冻结或已过期的欠款不会被扣,`WaiveDebt` 目前没有生产入口,不能指望)。全网都是认识这些字段的版本却还在出现,按 scene 版本与发布单查缺陷,不要手改存档。

**B. MISMATCH**(`metric=inbox_replay_mismatch` + `metric=inbox_halted reason=replay_mismatch`,或 Ack MISMATCH 之后的 `reason=ack_anomaly`)

普通 `VoidItem` 解不开:已投递的行只能挂指令,而 MISMATCH 不看指令。要用**强制模式**:服务端先读这名玩家**已落盘**的账本,
证明它在这个 seq 上裁决的是另一条、本行从未执行,才把本行终结为 VOIDED(`finalized_by=ADMIN`),同事务写审计 `action=FORCE_VOID`。

1. 记下 scene 日志里的 `player_id` / `domain` / `seq`、`delivered_request_id` 与 `ledger_request_id`(账本环里同 seq 那一条的 request_id)。
2. `ReconcilePlayer(player_id, domain)`:这一行应出现在 `diffs` 里,`kind=PENDING_BUT_DECIDED`、`state=PENDING`、`request_id` 等于 `delivered_request_id`。
   不在就不是这种情况,停下。
3. 调强制模式。`reason` 必须非 UNSPECIFIED,建议 `CANCELLED`(写进行的 `void_reason`);`note` **必填**,写工单号与依据,空着回 `kInvalidParameter`:
   ```powershell
   grpcurl -plaintext -import-path . -proto proto/player_inbox/player_inbox_admin.proto `
     -H "x-admin-token: $env:PLAYER_INBOX_ADMIN_TOKEN" `
     -d '{"player_id": 123456, "domain": "PLAYER_INBOX_DOMAIN_SCENE_GM_SANCTION", "seq": 789, "reason": "PLAYER_INBOX_VOID_CANCELLED", "operator": "<自己>", "note": "<工单号> MISMATCH ledger_request_id=<值>", "mode": "PLAYER_INBOX_VOID_MODE_FORCE_MISMATCH"}' `
     127.0.0.1:50950 player_inbox.PlayerInboxAdmin/VoidItem
   ```
4. **判成功**:`error_message` 为空,`force_verdict == PLAYER_INBOX_FORCE_VOID_PROVEN`,且 `state == PLAYER_INBOX_ITEM_VOIDED`。三条缺一不算。
   不认识 `mode` 的旧版服务端会按普通模式只挂指令(`void_requested=true`、`force_verdict` 为空),这**不是**成功。
5. `LookupByRequest` 复核:`state=VOIDED`、`finalized_by=ADMIN`、`delivery_count > 0`。普通模式直接作废的行 `delivery_count` 恒为 0,以此区分。
6. 让玩家重新登录。这一行已终结、不再投递;之前停住的前缀按账本回放并确认,后面的条目照常执行。再用 `ReconcilePlayer` 复核,应无差异。
7. 被终结的这条处置在玩家身上**从未生效**;仍要执行,就用新的 `request_id` 重下(§4.1)。

重试规则:
- 回 `kPlayerInboxStoreUnavailable`(读账本或库故障):按 §4.2 第 3 条退避重试。
- 同一条再调一次:行已是终态,回 `kPlayerInboxItemStateConflict`(带当前 `state`)。是否已强制终结,看第 5 步。

`force_verdict` 的拒绝值(都回 `kPlayerInboxItemStateConflict`,行不变、不写审计):

| `force_verdict` | 含义 | 处置 |
|---|---|---|
| `NOT_DELIVERED` | 本行从未投递 | 不是 MISMATCH 行;确要作废就用普通模式,直接 VOIDED |
| `LEDGER_ABSENT` | data_service 读不到该玩家已落盘的存档 | 无从证明,不要强制。存档在 TiDB `player_store`,查不到就是他从没进过场,或存档库回过档:先按 `docs/ops/mysql-backup-pitr-runbook.md` §4.1a 查清;玩家落地并存盘之后再试 |
| `NOT_DECIDED` | 账本里该域水位没到这个 seq:消费方还没裁决它 | 停用原因不是 MISMATCH。按 scene 日志 `inbox_halted` 的 `reason` 处理(未知类型见 A) |
| `SEQ_NOT_IN_RING` | 水位已过,环里却没有这个 seq:原结局已挤出环,可能已执行 | 不要强制。scene 对它报 UNKNOWN,收件箱以 SETTLED_UNKNOWN 收尾,按 `PlayerInboxSettledUnknown` 人工核实 |
| `REQUEST_IN_LEDGER` | 环里出现过本行的 request_id:可能已执行 | 不要强制。同 seq、同 request_id 是正常回放(确认丢了),玩家下次登录会补确认。同 seq、同 request_id、只有 msg_type 不同,只可能来自数据损坏,v1 没有工具,停下上报负责人;出现在别的 seq 上也上报 |
| `LEDGER_INVALID` | 账本结构不合法。条件与 scene 判账本损坏相同,另多查一条 request_id 为 0;只有这一项不合法时 scene 不判损坏,表现为 `inbox_replay_mismatch` | §10.4 |
| `UNSPECIFIED` | 行不存在(`kPlayerInboxItemNotFound`)或已是终态 | `LookupByRequest` 看当前状态 |

### 5.3 在线提醒积压(`PlayerInboxNotifyBacklog`)

提醒只是加速:落地拉取与 scene 在线兜底(默认 30 分钟)照常生效,条目不丢。
- 积压从流行最后一次写入(`updated_ms`)起算,悬 5 分钟以上算一条;补发没落定、正在退避的流也计入。
- 落定(清掉 `notify_due_ms`)的结局:`sent` / `offline` / `awaiting_placement` / `no_node`。`no_node` 只剩「位置记录既无节点也无 epoch」,交给落地拉取。
- 其余按退避重试:`error` / `empty_uuid` / `nodes_unsynced` / `node_ambiguous` / `node_missing`(评审 L6)。
  - 退避取「已悬时长」,钳到 30 秒到 30 分钟之间,所以间隔大致按 2 倍增长,封顶 30 分钟。重试用 next_seq 做 CAS,不会丢新入箱的提醒。
  - Fetch / Ack / 作废推进了流行的 `updated_ms`,退避就回到 30 秒起。
- `node_missing`:节点镜像已同步,却查不到位置记录里的节点,多为 etcd 租约抖动或 watch 重连。
  它悬满 1 小时才落定,并打 ERROR `Notify resend settled after the scene node stayed missing`。节点真没了时,告警约亮 50 分钟后自行消失。
- 其余重试类问题不解决,告警就一直亮。

按 `player_inbox_notify_total{result}` 各取值的增速判断是哪一类:
- `error`:查 Kafka 写入与核心 Redis;
- `empty_uuid` / `node_ambiguous`:查 scene 节点在 etcd 里的注册(uuid 缺失、同一身份多条注册);`node_ambiguous` 在旧租约过期后自愈;
- `nodes_unsynced`:收件箱刚启动时正常,持续出现就查 etcd 连接;
- `node_missing`:查位置记录指向的节点还在不在;
- 计数都不涨:补发循环没在跑,按 §5.6 看有没有领导者。没有领导者时积压也没人数,往往是 `GaugeReadingStale` 先响。

---

### 5.4 好友赠礼退款（`PlayerInboxGiftRefundConflict`、`PlayerInboxGiftRefundRejected`、`PlayerInboxGiftItemRejectedByScene`，2026-12-07）

退款发件表 `player_inbox_gift_refund` 一行 = 欠一名送礼方的一笔退款，由维护领导者上的 `player_inbox.gift_refund_relay` 入送礼方的收件箱（设计 §6.2「好友赠礼退款发件表」、[fair-monetization-v2-asset-seams.md](../design/fair-monetization-v2-asset-seams.md) §2.3 第 4 条）。行只在拿到终局之后才删，查欠款就查这张表：

```sql
-- shard 与条目表同一公式:RowShard(送礼方)
SELECT sender_player_id, gift_id, recipient_player_id, refund_diamond, reason, issued_at_ms, attempts, next_attempt_ms
FROM mmorpg_player_inbox.player_inbox_gift_refund
WHERE shard = ? AND sender_player_id = ?;
```

| 告警 / 结果 | 含义 | 处置 |
|---|---|---|
| `PlayerInboxGiftRefundConflict`（`result="conflict"`，critical） | 送礼方收件箱在同一礼单号下已有另一份退款内容，发件行已删 | 缺陷。按 ERROR 日志 `Gift refund not delivered ... result=conflict` 的 sender / gift，用 `ListItems` 查送礼方赠礼域那条退款，与受赠方那条到账的载荷对照；确认少退或多退之后按资产补偿流程人工处理，同时查礼单号来源 |
| `PlayerInboxGiftRefundRejected`（`result="rejected"` 持续 15 分钟，warning） | 送礼方收件箱以意外业务码拒收，行留着按退避重试，钱不丢 | 先查 `PlayerInbox.EnqueueTypes` 是否含 `COSMETIC_GIFT_REFUND`；再查 scene 与收件箱的时钟（签发时刻在未来）。修好之后行会自己投出，不用改表 |
| `PlayerInboxGiftItemRejectedByScene`（`type="cosmetic_gift_refund"`，critical，2026-12-22） | 退款已进送礼方收件箱，scene 执行时拒收（货币组件缺失、余额溢出、载荷不合法），灵石没回到他手里，**不会重投** | 按 ERROR 日志 `Gift item rejected by the scene` 的 player / seq / gift，用 `ListItems` 看条目的 `outcome_reason`，对照 scene 日志 `metric=cosmetic_gift_refund_rejected` 与存档；先修根因，再按资产补偿流程补发这笔灵石 |
| `result="role_unverified"` / `full` / `error`（不告警） | 送礼方冻结（过户、删角准备在途）、赠礼域满、库或网络故障 | 都会自己好；长期不动就查送礼方的冻结原因和赠礼域积压 |
| `result="sender_removed"` | 送礼方已删角，行已删，无人可退 | 不用处理 |

- **不要手工删行或改金额**：删行就是放弃欠款；改 `issued_at_ms` 会让已经收下的退款被当成新单再入一次。换签发时刻只由循环在「过了时间窗、而且没有收据」时自己做。
- **不能运维作废赠礼域条目**（`VoidItem` 对该域回冲突）：退款条目作废了，送礼方的灵石就回不来。毒消息要修代码。
- 灵石退回时，送礼方会收到一封「赠礼退款通知」邮件，写着退了多少、礼单号，对方已经拥有时也写明（2026-12-22）。玩家来问灵石为什么变了，先让他看这封信；没收到信看 §5.5「赠礼的三封通知信」。
- 欠已删角玩家的退款：循环投过去得「已删除」，自己删行；他收件箱里还没执行的退款条目，删角收尾时随账号作废。

### 5.5 好友赠礼撤回（`PlayerInboxGiftRevokeManual`、`PlayerInboxGiftRevokeRejected`、`PlayerInboxGiftItemRejectedByScene`，2026-12-21）

渠道拒付之后，风控或客服确认是黑卡、恶意退款，再按送礼方撤回他送出去的外观（[fair-monetization-v2-asset-seams.md](../design/fair-monetization-v2-asset-seams.md) §7）。付款撤销不会自动触发撤回；误判的拒付不撤。

**发起**（gm-admin 运营处置，目标 `inbox`，命令 `RevokeCosmeticGifts`）：

1. 备齐拒付工单、送礼方 player_id、要撤的签发时间范围。**先封住送礼方，再发起**：台账只有已经进了收件箱的礼单，他刚送出、还在投递途中的不在里面，不封他还能接着送。发起之后隔几分钟再预览一次，多出来的礼单另走一次申请。以后要给他解封，解封之后也再预览一次：他存档里没投完的礼单，上线后会接着投。
2. 先预览（演练，只要 `gm:inbox:read`，不写任何东西）：填 `senderPlayerId`、`issuedSinceMs`、`issuedUntilMs`（毫秒，两端都含；`issuedUntilMs` 为 0 表示不设上限），要只撤其中几张就再填 `giftIds`。回包列出范围内这名送礼方送出的每张礼单（受赠方、标的、灵石、签发时刻、到账状态、撤回状态），以及 `plannedGiftIds` 与 `planDigest`。一次最多选 200 张，超了回参数错误，缩小时间范围分批做。
3. 发起：把预览回的 `planDigest` 填进 `expectedPlanDigest`，原因写工单号，交第二个人批准；批准号就是请求号。
4. 放行之后看回包：
   - `newlyRequested` 是这次新发起的张数；同一申请重试回 0，不再改行。一个批准号只管它第一次发起的那几张：之后又送出的礼单不会被顺带撤掉，要撤就重新申请。
   - 参数错误（`kInvalidParameter`）：范围里没有可撤的礼单，或者超过 200 张。
   - `kPlayerInboxItemStateConflict`：预览之后范围里进了新礼单，或者有张礼单被别的申请先发起了，或者这个批准号已经发起过别的礼单。回包带着新计划，重新预览、再走一遍批准。
   - `kPlayerInboxDisabled`：`PlayerInbox.EnqueueTypes` 没开 `COSMETIC_GIFT_REVOKE`，一行没写。
5. 撤回循环（维护领导者上的 `player_inbox.gift_revoke_relay`，与提醒补发同一间隔 `PlayerInbox.NotifyResendIntervalSeconds`，缺省 30 秒一轮）按下表推进。用同样的条件再预览一次，就能看到每张的撤回状态和撤回条目的状态。
6. 撤回不扣送礼方的灵石、也不封号：扣回走 trade 的拒付扣回合同，封号按渠道拒付流程手工做。`not_needed` 的礼单灵石已经退回送礼方，也就是被拒付的那个账号，扣回时一起算。
7. 撤的是手记典藏时，只关掉那一期的典藏解锁；受赠方已经领走的典藏奖励不追回（设计 §7.12「手记典藏的口径」）。

受赠方执行撤回时，正穿着被撤的角色形象会换成别的已拥有形象（没有就换成初始形象），并收到一封「赠礼收回通知」邮件，写着礼物名和礼单号。

**赠礼的三封通知信**（2026-12-22，设计 §7.13）：「收到好友赠礼」寄给受赠方，「赠礼退款通知」寄给送礼方，「赠礼收回通知」寄给受赠方。正文都带礼单号，玩家来问时拿它就能查到同一笔。信只是通知，寄不了也不挡到账、退款和撤回；跳过的信不补寄。scene 日志里 `source=` 是 `cosmetic_gift_received`、`cosmetic_gift_refunded` 或 `cosmetic_gift_revoked`：

| scene 日志 | 含义 | 处置 |
|---|---|---|
| WARN `Notice skipped: mail sender is not configured` | 没配发件密钥，这一封不寄 | 照 §6.1「待寄邮件」里 `reason=no_secret` 那一条配 |
| WARN `metric=mail_outbox_full source=cosmetic_gift_…` | 这名玩家待寄的信已有 16 封，这一封不寄 | 多半是他的邮箱满了（个人邮件上限 200 封），让他删信 |
| ERROR `Notice skipped: persisted PlayerMailOutboxComp missing` | 缺持久组件，这一封不寄 | 按事故上报，走存档修复流程 |
| WARN `metric=mail_outbox_request_id_shortage source=cosmetic_gift_…` | 号段暂缺，这一笔到账、退款或撤回整个暂缓 | 号段续上之后自己重试；一直不好就查 txlog 号段和发号器 |

查台账：

```sql
-- shard 与条目表同一公式:RowShard(送礼方)
SELECT gift_id, recipient_player_id, target_kind, target_id_u32, target_id_str, paid_diamond, credit_issued_at_ms,
       revoke_state, revoke_request_id, revoke_attempts, revoke_due_ms, revoke_settled_ms
FROM mmorpg_player_inbox.player_inbox_gift_ledger
WHERE shard = ? AND sender_player_id = ?
ORDER BY credit_issued_at_ms;
```

`revoke_state`：0 没发起；1 已发起（等到账终结，或在重试）；2 已投出；3 不用撤；4 转人工。

| 告警 / 结果 | 含义 | 处置 |
|---|---|---|
| `PlayerInboxGiftRevokeManual`（`result="credit_missing"`，critical） | 台账有这张礼单，受赠方收件箱里却没有对应的到账收据（或类型不对）。台账与到账同一事务写，正常不会出现 | 缺陷或有人手工改过库。按 ERROR 日志 `Gift revoke needs attention ... result=credit_missing` 的 sender / gift / recipient，用 `ListItems` 查受赠方赠礼域，核对外观在不在受赠方身上；在的话按资产补偿流程人工收回 |
| `PlayerInboxGiftRevokeManual`（`result="credit_unknown"`，critical） | 到账以 SETTLED_UNKNOWN 收尾，无法从账本确认受赠方收没收到 | 对照 scene 的 `[PlayerInbox] applied` 日志与受赠方存档人工核实；收到了就人工收回 |
| `PlayerInboxGiftRevokeManual`（`result="conflict"`，critical） | 受赠方收件箱在同一礼单号下已有内容不同的撤回 | 缺陷。用 `ListItems` 查那条撤回的载荷，与台账对照，查生产方和礼单号的来源 |
| `PlayerInboxGiftRevokeRejected`（`result="rejected"` 持续 15 分钟，warning） | 受赠方收件箱以意外业务码拒收，行按退避重试 | 先查 `EnqueueTypes` 是否含 `COSMETIC_GIFT_REVOKE`，再查收件箱各副本的时钟。修好之后行会自己投出 |
| `PlayerInboxGiftItemRejectedByScene`（`type="cosmetic_gift_revoke"`，critical，2026-12-22） | 撤回已进受赠方收件箱，scene 执行时拒收，外观还在他身上。台账仍是状态 2，**不会重投** | 按 ERROR 日志 `Gift item rejected by the scene` 的 player / seq / gift，用 `ListItems` 看条目的 `outcome_reason`：`kCosmeticGiftInvalidTarget` 是当前配置里找不到这个标的（表里的行被删了，违反「ID 只增不删」），先把行补回来；`kPlayerInboxPayloadInvalid` 是载荷坏了，查生产方。同一礼单号投不进第二份，修好之后按资产补偿流程人工收回 |
| `waiting_credit` / `role_unverified` / `full` / `error`（不告警） | 到账还没终结（多半受赠方离线）、受赠方冻结（过户或删角准备在途）、赠礼域满、库或网络故障 | 都会自己好。`waiting_credit` 长期不动就查受赠方是不是一直没上线 |
| `delivered` / `duplicate` | 撤回已入受赠方收件箱（状态 2），他下次上线时执行 | 撤回条目的状态看预览回包的 `revokeItemState`；是 REJECTED 就按上面那条告警处理 |
| `not_needed` / `recipient_removed` | 到账被拒收或作废（礼已退款），或受赠方已删角（状态 3） | 不用处理 |
| `reissued` | 签发超过 7 天还没投进去、也没有收据，循环换了新的签发时刻 | 不用处理 |

- **不要手工改台账**：把状态改回 0，下一次发起会重新撤它；改 `revoke_issued_at_ms`，已投出的撤回会被当成新单再投一次，收件箱判内容冲突。
- 状态 4（转人工）的行循环不再处理。人工处置完不用改行，状态 4 和工单一起就是处置记录。
- 撤回条目在赠礼域，不能运维作废，毒消息要修代码。撤回不挡受赠方注销，删角收尾作废它，不退任何钱。

### 5.6 扫描读数停更（`GaugeReadingStale{reading="player_inbox.scan_gauges"}`，2026-12-25）

「卡住」类告警读的数由维护领导者每分钟扫一次库算出来。这条响了，说明一段时间里没有一个副本算成功，那几条告警的安静不能信。

1. 有没有领导者：各副本日志找 `Maintenance leader acquired`。没有就查控制 Redis 连不连得上，再查选主锁 `player_inbox:maintenance:leader` 是不是被写成了不过期的值（`TTL` 回 -1）。
2. 有领导者：看它日志里 `Gauge scan failed` 后面的错误，多半是库不可达或扫描超时（索引被删）。
3. 既没报错也没有新日志：看 `safego_panic_total{point="player_inbox.gauges"}` 有没有值。循环在 panic 或卡住，先留下 goroutine 栈，再重启那个副本。

没有领导者期间，提醒补发、赠礼的退款与撤回也停着，但不会丢：条目与欠款行都在库里，新领导者接着做。玩家落地拉取不受影响。

## 6. 卡住与毒消息(设计 §7.9、D11)

v1 **不做自动隔离**。

**告警口径**(评审 M4):
- `PlayerInboxDeliveredUnackedTooOld` 与 `PlayerInboxPoisonSuspect` 只统计**最后一次投递在最近 24 小时内**的行(代码常量,不是配置项)。
- 更早投递、仍未确认的行计入 `player_inbox_delivered_unacked_stale`,只出 info 级的 `PlayerInboxDeliveredUnackedStale`。
  典型原因是 GM 处置之后紧接着封号踢下线,玩家不再上线;玩家下次落地会重拉并补确认,一般不用处置。
  数量持续上涨,或目标玩家其实一直在线,才按下面的步骤查。
- 未决数、最老未决时长、陈旧的已投递未确认数,每个分片只在搁得最久的 1000 行里数(2026-12-22),数值大时是下界。
  告警口径的三项另读,只看近 24 小时,不受积压影响。

**玩家离开时的补发**(第 B 批):玩家离开本节点时,退出存盘收敛之后、实体销毁之前,scene 尽力补发一次 Ack,不等回包。
- 只覆盖「结局已定、且已落盘」的行。
- 覆盖不到的,停在「已投递未确认」,等玩家下次落地重拉或补确认,scene 日志 `metric=inbox_leave_ack` 留一行线索
  (按结局的分布看 `scene_player_inbox_leave_ack_total{result}`,§5 的看板查询):

| `result=` | 含义 |
|---|---|
| `sent` | 补发了(不等回包)。收件箱那边应已终结;没终结,看收件箱的 Ack ERROR 日志 |
| `not_sent` | 补发没发出去(例如没有可用的收件箱节点) |
| `not_durable` | 结局还没落盘,不能确认(IB-3) |
| `fetch_inflight` | 离开时 Fetch 在途,回包到达时实体已销毁,被丢弃 |
| `ack_inflight` | 离开时这批的 Ack 已在途:服务端照样处理;它若在实体销毁后失败(失败回调只打 DEBUG),这批停在已投递未确认,按 `corr=` 对上 scene 日志 |
| `decided_prefix_queued` | 不是残留:退出期回包被前置闸丢掉时,批首账本里已有结局的条目(回放 / UNKNOWN)先入确认队列、照常确认,只丢需要执行的剩余部分 |
| `delivered_undecided` | 已投递、还没定结局就丢掉了:退出期回包被前置闸丢掉(`source=apply_gate_exiting`;冻结 / 交接与退出同时存在时也算退出期),或执行器延后剩下的条目(`source=leaving`) |

这些都不是故障,不用处置。玩家一直不上线的,24 小时后转入 stale 口径。

**判断与处置**:

1. `ListItems`(`state=PENDING`)找出 `delivery_count` 高、`last_delivered_ms` 老的行;记下 `domain` / `seq` / `request_id` / `msg_type`。
2. 对照 scene 日志(`[PlayerInbox]`,按 player_id 搜)看是哪种:
   - **反复投递、每次都没确认,同时 scene 有崩溃 / 重启**:疑似毒消息(载荷让 scene 崩溃)。
   - **scene 一直判 `inbox_deferred`**(冻结 / 交接 / 战斗中 / epoch 为 0):不是毒消息,等条件解除;战斗中的处置在解冻时立即重查。
     `reason=ledger_invalid` 是账本损坏,按 §10.4 处理。
   - **该域停用**(`metric=inbox_halted`):按 §5.2 / §5.1 处理,作废指令解不开 MISMATCH。
   - **存盘失败导致一直不 Ack**:看 scene / go/db 的存盘告警,先修存盘。
   - **玩家已离开**:看上表的 `metric=inbox_leave_ack`。
3. 确认是毒消息后,`VoidItem`(`reason=PLAYER_INBOX_VOID_QUARANTINED`,`operator` 写自己,`note` 写工单号)。
   **只适用于 GM 处置域**;Battle 结算域(`domain=2`)与好友赠礼域(`domain=3`)禁止作废,`VoidItem` 对它们一律回 `kPlayerInboxItemStateConflict`,
   分别改走 §6.1 与 §5.4、§5.5。GM 域作废的结局:
   - 从未投递过(`delivery_count=0`):直接 VOIDED(`finalized_by=ADMIN`)。
   - 已投递:**只挂 VOID 指令**。回包 `void_requested=true`、`state` 仍是 PENDING,**这不等于已取消**。结局要等 scene 下次拉到这一行时裁决:
     - 账本里还没有这一条(新条目):不查执行器、不解码载荷,记 SKIPPED,不会再触发崩溃。收件箱终结为 VOIDED(`finalized_by=CONSUMER`)。
     - 账本里已执行过(回放):照报原结局,收件箱终结为 APPLIED / REJECTED,**作废没有生效**。
     - 水位已过、原结局已挤出环:报 UNKNOWN,收件箱以 SETTLED_UNKNOWN 收尾。
     - 该域已因 MISMATCH 停用:指令不起作用,按 §5.2 B 处理。
4. **必须用 `LookupByRequest` 确认终态**(§3),不要只看 `void_requested`:

| 终态 | 说明 |
|---|---|
| `VOIDED`,`finalized_by=ADMIN`,`delivery_count=0` | 从未投递,直接作废 |
| `VOIDED`,`finalized_by=CONSUMER` | scene 记了 SKIPPED:已取消,没有执行 |
| `APPLIED` / `REJECTED` | scene 在指令之前已裁决:作废没生效。要撤回效果,下一条新的处置(例如解封) |
| `SETTLED_UNKNOWN` | 是否生效无法从账本确认:按 `PlayerInboxSettledUnknown` 人工核实 |
| `PENDING`(`directive=VOID`) | 还没裁决:玩家还没再落地。长期离线的玩家会一直停在这里 |
| `VOIDED`,`finalized_by=ADMIN`,`delivery_count > 0` | 强制终结(§5.2 B) |

5. 隔离之后要不要重下一条修正过的处置,由负责人定;重下一律用新 `request_id`。
6. 作废限速与批量脚本同(§4.2 第 2、3 条)。

### 6.1 Battle 域条目卡住(`domain=2`,`PLAYER_INBOX_DOMAIN_SCENE_BATTLE_SETTLEMENT`)

2026-10-30 起收件箱对这个域的 ERROR 写的是 `Item delivered N times without ack ... domain=2 ...: battle settlement stuck; VoidItem is refused for this domain ...`,
不再建议 `VoidItem(QUARANTINED)`。这一域是 Match 签名入箱的战斗结算原件(每名玩家同时最多 1 条未终结,`max_pending=1`),规则与 GM 域不同:

- **禁止 VOID**:`VoidItem`(普通模式与 `FORCE_MISMATCH` 都一样)对该域一律回 `kPlayerInboxItemStateConflict`,行不变;scene 见到 Battle 条目挂着指令也只会停用该域。
- **只认 APPLIED**:Ack 对该域只接受 `APPLIED`;报 REJECTED / SKIPPED / UNKNOWN 回 CONFLICT、行不变。Match 只凭签名的 APPLIED 收据释放这名玩家的全球匹配 ready 票(state 3),
  条目卡着期间玩家的 ready 票一直占用、不能重新进全球匹配,后面的战斗结算也被 `max_pending=1` 挡在门外。
- **禁止手改 SQL**:不得改 `mmorpg_player_inbox` 的条目 / 流行 / 审计,也不得改 Match TiDB 的 `match_battle_settlement_source` / `match_battle_completion` /
  `match_authority_ticket` 来伪造到账或放票。签名收据、scene 账本与收件箱三方一旦对不上,奖励会丢或重复,事后也对不了账。
- 所以这一域只有一个出口:让 scene 真正把这份原件执行成功。下面每一种处置都是在「让它能执行」,不是在「让它消失」。
- **角色删除是唯一的例外,而且不是运维出口(2026-12-07,`docs/design/account-deletion.md` §6.2「已完赛、只等结算的一局」)**:注销冷静期与执行期
  他进不了游戏,这条结算永远执行不了,所以它和他已完赛的票、整队都不再挡注销。墓碑之后删角收尾把这一域还在 PENDING 的条目改 VOIDED
  (`finalized_by=ROLE_REMOVAL`,审计可查),Match 的删角收尾释放他的票;Match 发件箱查到 VOIDED 或「角色已删除」(`kPlayerInboxRoleRemoved`)
  就把那一行销成 `dispatch_state=3`,计数 `match_outcome_outbox_delivery_total{outcome="role_removed"}`。这些都是收尾自动做的,不用处理;
  Battle 域照旧不许运维作废。条目状态是未指定或未知值的(只可能是缺陷或手改),删角照旧被它挡住(blocker `player_inbox_item`),按事故上报。

**定位**:
1. 从告警(`PlayerInboxPoisonSuspect` / `PlayerInboxDeliveredUnackedTooOld`)或上面那行 ERROR 拿到 `player_id` / `seq`,
   `ListItems(player_id, domain=PLAYER_INBOX_DOMAIN_SCENE_BATTLE_SETTLEMENT, state=PLAYER_INBOX_ITEM_PENDING)` 记下 `request_id`(就是 battle_id)与 `delivery_count`。
2. 按 `player_id` 搜 scene 日志的 `[PlayerInbox]` 与 `[PlayerBattle]`,先分清两种表现:
   - **整笔延后**:`Executor deferred ... type=PLAYER_INBOX_MSG_BATTLE_SETTLEMENT` 与 `metric=inbox_deferred reason=executor_defer`
     (2026-11-06 起 `Executor deferred` 的 WARN 在一段连续延后里只打首次、换了一条时与每连续 8 次重试一条,封顶后约 8 分钟一条,其余是 DEBUG,
     行尾 `streak=` 是连续失败次数;两包都满时另有同一节拍的 `metric=bag_grant_overflow_rejected consecutive_rejections=`)。scene 本地按 1s→60s 退避重试、不重新拉取,
     所以 `delivery_count` 不涨;条件一解除,玩家在线时下一次重试就应用。两包都满造成的延后,这一行的 `reason=` 是 `kBagInsufficientBagSpace`
     的号(以导表产物为准;2026-12-11 之前的日志里是已退役的 `kBagItemNotStacked` = 6006);玩家从临时格取回之后不等退避,下一个 tick 就重试。
   - **停用该域**:`Executor reported version skew` 与 `metric=inbox_halted reason=version_skew`。实体重建(退出完成后再登录,或换节点)才重拉,每次重拉都会再停,
     `delivery_count` 随登录次数上涨,`PlayerInboxPoisonSuspect` 多半是这一类。
3. 按下表对原因。处置完成后用 `LookupByRequest`(`producer_kind=PLAYER_INBOX_PRODUCER_MATCH`,`request_id`=battle_id)确认 `state=PLAYER_INBOX_ITEM_APPLIED`;
   Match 的终局发件箱下一轮 Lookup 拿到 APPLIED 后自行释放 ready 票,不需要任何人工放票。

| 原因 | scene 表现 | 恢复 |
|---|---|---|
| 宝宝已不可用(宝宝已不在玩家身上、宝宝属性池缺配) | **跳过这只宝宝的子效果**,其余照常应用,逐项 ERROR `metric=battle_inbox_pet_effect_skipped reason=pet_no_longer_owned / pet_pool_missing`。条目正常 APPLIED,不会卡住 | 不需要解卡。按日志里的 `battle_id` 与数量由负责人评估是否补偿;属性池缺配是配表问题,补上配置 |
| 物品 / 宝宝配置在本节点表里查不到(掉落或消耗项的 `config_id` 不在本节点 Item 表里,或玩家带进这一局的宝宝种类不在本节点 Pet 表里;2026-11-11 起) | **整笔延后、零副作用**,不剔除这一项、不跳过这只宝宝。WARN `metric=persist_version_skew where=battle_item`(带 `side=consumed/gained`、`config_id`)或 `where=battle_pet`(带 `pet_id`、`pet_table_id`),每次重试一条;scene 本地按 1s→60s 退避重试,不停用本域。Item / Pet 表行 id 只增不删(导表器 `(cfg_ids_permanent)` 门禁,`data/AGENTS.md`),所以查不到只可能是这一行还没热更到本节点,或结算 / 宝宝来自更新版本的节点 | 把配置表热更到含这一行的版本(或把 scene 滚动到含这一行的版本),下一次重试即应用;玩家换到已有这一行的节点时重拉也会应用。日志里的配置号在最新导表产物里也没有:查 battle / 发放方为什么写出不存在的配置号,按事故上报。**不要**作废、改原件,也**不要**为了解卡删改玩家的物品或宝宝。2026-10-30 ~ 11-11 的口径是只剔除查不到的物品项、跳过查不到种类的宝宝(日志 `battle_inbox_item_effect_skipped`、`pet_effect_skipped reason=pet_table_missing`),已作废:表行不会再被删,剔除就是丢掉玩家这一局的掉落 |
| 产出封禁(全服 GainBlock 封了某物品 / 币种,或玩家被 GM 封锁了该币种的获取) | 与资产通道、旧路径同一口径(2026-11-05):**只跳过被封的币种 / 掉落,其余效果照常应用,结局 APPLIED**;被封部分这一局永久不入账、不抵欠款,解封后不补发。日志 `metric=battle_settlement_currency_blocked` / `battle_settlement_item_blocked`(source=inbox)。不会因封禁卡住条目,无需处置 |
| 持久数据损坏或含未知字段(玩家背包实例 / 宠物 / 欠款带本版本不认识的字段,数量实例不可计数,或持久组件缺失) | 未知字段与不可计数实例判**版本错位、停用该域**;组件缺失则整笔延后 | 未知字段来自更新版本的 scene 写下的数据:把全网 scene 滚动到认识这些字段的版本(同 §5.2 A′),玩家重新落地即应用。确属损坏(没有任何版本认识):按事故上报负责人,走存档修复 / 回档流程(§9、`docs/ops/online-debug-data-fetch.md`),不要手改存档 |
| 载荷坏值(结算原件解不开、带未知字段、终局值非法;或币种越界、同币种重复、金额超过 INT64_MAX) | 前三种判**版本错位、停用该域**,后三种**整笔延后**。原件不可变,重试永远是同一个结果 | 先查是不是更新版本的 battle 写出的字段(升级 scene 即可)。否则是 battle / match 的缺陷:按事故上报,修复只能靠能安全处理这份原件的新版本 scene;**不能**改载荷、作废或另发一份结算 |
| 主包与临时格都满、而掉落又没能改投邮件(2026-11-12 起两包都放不下时掉落改投邮件、这一局照常应用,见下「待寄邮件」;走到这一行说明邮件接不住:scene 没配 `MAIL_PRODUCER_SECRET_BATTLE`(启动日志有一行 `Battle overflow mail is disabled`)、待寄队列满(`metric=mail_outbox_full`;带 `source=cosmetic_gift_…` 的只是少寄一封赠礼通知,不挡结算,见 §5.5)、或请求号暂时取不到(`metric=mail_outbox_request_id_shortage`)。临时格 2026-11-05 起满了**不再挤掉旧物**,新到的整批一律拒绝,scene 打 WARN `metric=bag_grant_overflow_rejected`,首次与每连续 8 次一条、不带调用栈),或物品号段余量不足(`metric=battle_settlement_item_guid_shortage`) | **整笔延后**,玩家在线时本地退避重试;同一玩家收件箱后面的局按序也停在这里 | 让玩家把临时格的东西取回人物背包(客户端「临时格」页签的取回 / 全部取回,协议 `RetrieveTemporaryItems`,`docs/design/bag-rule-policy-layering.md` §6.6;这一局的战斗冻结还挂着时照样能取回)或整理背包腾出空间(整理要等冻结解开)。取回、整理合堆以及其它让人物背包或临时格腾出位置的成功操作,都经 `BagService` 的腾位通知调 `PlayerInboxSystem::OnBagSpaceFreed`,把这一条的下一次尝试提到现在,下一个 tick(约 1 秒)就重试,放得下即应用(2026-11-12 起;之前只有取回唤醒,别的照常等退避、最长约 60 秒);号段不足时 scene 已自动请号段客户端续一段(日志带 `top_up=fetching`,2026-11-06 起),续上即自愈;`top_up=exceeds_max_step` / `unavailable` 打 ERROR,说明这一批要的新实例比一段最多能给的号(`IdSegments` 的 `MaxStep`)还多,或 item 号段未启用 / 已停机,查 `IdSegments` 的 `MaxStep` / `Enabled` 与发号器;结算照样只延后、不拒收,改好配置后下一次重试自愈。不需要服务端操作,**不要**作废或改原件 |

**战斗冻结续冻(2026-11-06,`docs/design/turn-battle-gap-closure.md` §11)**:FIGHTING 冻结到期时 scene 先向 match 查这一局的 SQL 终局,
COMPLETE 而结算还没到本地、有可裁决原件而终局还没落定(NONE)、或者查不到,就续冻(每 30 秒一行 WARN
`metric=battle_freeze_held terminal=COMPLETE|PENDING|UNKNOWN`),最多续 15 分钟;没有可裁决原件的局(`terminal=NO_ORIGINAL`)与 ABORT 到期照常解冻;
这一局的结算已在本玩家身上 APPLIED(`terminal=applied_here`)也照常解冻、不查 match。scene 账本里这一局若是 REJECTED / SKIPPED
(只可能是旧版本或缺陷留下的异常,这一域本来只收 APPLIED),不算收尾,照旧续冻到上限再告警,按本节处置让原件真正执行成功。
FIGHTING 的 `battle:lock` 从开局起就活到续冻上限之后,结算一直不来的局,这名玩家最多约 15 分钟内排不了队。
续到上限打 ERROR `metric=battle_freeze_hold_cap_reached terminal=not_queried_past_cap` 后照常解冻(越过上限的那一拍不再查询):按日志里的 `battle_id` 走上面的步骤查这一局的收件箱条目与 Match 侧
`match_battle_settlement_source`。解冻只放开人,这一局带进战斗的道具仍被预留押着(下一段),结算之后再到照样从预留里扣。`terminal=UNKNOWN` 持续出现(`metric=battle_terminal_query_unknown`)
先查 scene 的 `MMORPG_ACCOUNT_DIRECTORY_SECRET_SCENE`、match 节点发现与 match 是否可达。

**战斗道具预留(2026-11-10,`docs/design/battle-item-reservation.md`)**:备战时把快照里的道具按配置号与数量押住
(存档 `player_database.item_holds`),结算只从这份预留里扣,扣完释放;备战取消、SQL 终局 ABORT、或没有可裁决原件时整份释放
(INFO `metric=battle_item_hold_released reason=`)。冻结解开之后,押着的道具交易、帮会捐献、强化、镶嵌、GM 回收都暂不可用
(资产通道回 RETRY + `kAssetInBattle`,日志 `metric=asset_debit_items_held` / `asset_recall_items_held`),玩家其余照常。

- **冻结已不在的预留**由 scene 的 reaper 每 30 秒复核:到了冻结到期时刻、玩家此刻可改,就向 match 查 SQL 终局,ABORT / NO_ORIGINAL 释放,
  COMPLETE / PENDING / UNKNOWN 留着,**没有上限**。越过「冻结到期 + 15 分钟」仍没收尾,每 10 分钟一行 ERROR `metric=battle_item_hold_overdue`,
  同一处计数 `scene_battle_freeze_events_total{event="item_hold_overdue"}`,告警 `SceneBattleItemHoldOverdue`(`deploy/k8s/battle-settlement-alerts.yaml`;
  续冻到上限是同文件的 `SceneBattleFreezeHoldCapReached`,普通生死状待退银两超期是 `SceneJianghuDuelFeeOverdue`,
  待退银两按已消耗清掉不退(缺陷兜底,要人核对)是 `SceneJianghuDuelFeeConsumedAfterAppliedSettlement`)。
- **处置**:按日志里的 `battle_id` 查结算为什么没到,走本节上面的步骤 —— 发件箱积压看下面「Match 个人结算首投积压」;
  条目已在收件箱而整笔延后看上面的原因表(两包都满而没能改投邮件时,让玩家腾位、取回临时格);match 查不到看 `battle_terminal_query_unknown` 的处置。
  结算一应用,预留随之释放,不需要人工放。
- **禁止**手改 `player_database.item_holds` 或用 GM 放掉预留来「解卡」:押着的就是结算要扣的东西,放掉等于让玩家把药白喝;
  结算若确实永远到不了(原件损坏),按事故上报负责人,走存档修复流程。
- 玩家离线时被取消的备战只删锁,预留留在存档里,下次加载后按 SQL 终局收尾;这段时间这些道具押着,属预期。

**待寄邮件(2026-11-12,`docs/design/battle-overflow-mail.md`)**:人物背包与临时格都放不下这一局的掉落时,结算照常应用,
掉落整批记进玩家存档的待寄队列(`player_database.mail_outbox`),存档提交之后由 scene 以 `battle` 身份寄成个人邮件(标题「战斗奖励」),
邮件回了 `mail_id` 才从队列里删。玩家腾出背包空位后在邮箱里领取。这类局不会卡在收件箱里,条目正常 APPLIED。

- **正常的日志**:INFO `metric=battle_items_mailed`(每封一行,带 `battle_id`、`request_id`),之后 INFO `metric=mail_outbox_delivered`(带 `mail_id`)。
  按 `request_id` 可以在邮件库里对到同一封(`sender_kind=5`)。
- **会自己好的失败**:WARN `metric=mail_outbox_send_failed`(连续失败的第 1 次和之后每 8 次一行)、`metric=mail_outbox_send_lost`(在途超过调用期限没回)。
  原因是邮件不可达、结果未知,或玩家邮箱满(`kMailRecipientBoxFull`,个人邮件上限 200 封)。条目留着按退避重试:
  结果未知 1 秒起、封顶 60 秒;邮箱满 30 秒起、封顶 5 分钟。邮箱满的让玩家删信;其余查 mail 是否可用、scene 能否发现
  `MailNodeService.rpc` 下的节点。只寄此刻登记在本节点、可改的玩家:离线、交接中的玩家等下次落地再寄,属预期。
- **不会自己好的失败**:ERROR `metric=mail_outbox_stuck`(告警 `SceneMailOutboxStuck`,`deploy/k8s/battle-settlement-alerts.yaml`;计数 `scene_mail_outbox_stuck_total{reason}`),行里带 `reason=`:
  - 没配密钥或本地签名失败（`reason=no_secret` / `reason=sign_failed`）→ `mail-producer-battle` 由部署维护（[K8s 开服手册](k8s-open-server-runbook.md) §1）：重跑一次这个 zone 的部署，缺的会补上；值过短或与 infra 不同时部署拒绝并点名，确认后带 `-ResyncDomainServiceSecrets` 统一，并重启 scene 与 mail;
  - 验签被拒（`reason=signature_rejected`）→ 两边 `MAIL_PRODUCER_SECRET_BATTLE` 不同（有人手工改过 Secret，或 Pod 还带着改之前的值），或两边时钟相差超过 5 分钟。值不同按上一条处理，时钟按 NTP 修；改好后按退避自动寄出。被拒的请求邮件没有写，不会重复。
  - 条目形状不合法(加载时另有 `metric=mail_outbox_invalid`)→ 按事故上报,走存档修复流程;
  - `reason=mail_rejected` 时看 `tip=`(号以导表产物为准):
    - `kMailAttachmentInvalid`:条目里的配置号在邮件服务的 Item 表里查不到。把配置表发到 mail(表行只增不删),补上之后下一次重试寄出;
    - `kMailRequestConflict`:同一请求号在邮件库里已有内容不同的邮件。按事故上报,不要换请求号重发;
    - `kInvalidParameter`:请求没过邮件的校验(标题正文长度、发件角色不符等),多半是两边版本不一致,按事故上报。
  - 这些失败的条目仍留在队列里按退避重试(邮件拒收的 30 秒起、封顶 5 分钟,每次重试一行;没发出去的 1 秒起、封顶 60 秒,
    第 1 次和之后每 8 次一行)。原因修好之后自己寄出,不用人工重投。
- **禁止**手改 `player_database.mail_outbox`,也不要为了「补发」另外用 `mailadmin` 发一封同样的附件:条目还在,寄到之后玩家会拿到两份。
  确认条目已经不在(日志有对应 `request_id` 的 `mail_outbox_delivered`)再谈补偿。
- 待寄队列至多 32 条。满了之后新的掉落回到上表「主包与临时格都满」的整笔延后,不会丢。赠礼通知信只在不到 16 条时才收(2026-12-22),占不满队列。

**条目根本没进收件箱**:如果 `ListItems` 查不到这局,而 Match 侧该玩家的 `match_battle_settlement_source` 一直停在 `inbox_seq=0`
(Match 指标 `match_outcome_outbox_backlog_rows{kind="first"}` 不降、`match_outcome_outbox_delivery_total{kind="first",outcome="failed"}` 在涨),先看收件箱的
`player_inbox_battle_producer_ready` 是否为 0、启动日志里有没有 `MMORPG_PLAYER_INBOX_SECRET_MATCH is missing`:缺 Match 签名密钥时这两个方法一律回 Unavailable,
补上 Secret(`domain-service-secrets` 的 `player-inbox-match`,与 Match 侧同值)后滚动收件箱即可,Match 的发件箱会按原件重投。

**Match 个人结算首投积压(2026-11-06,`deploy/k8s/match-outcome-outbox-alerts.yaml`)**:两条规则都看
`max(match_outcome_outbox_oldest_pending_age_seconds{kind="first"})`,即最老一条还没进收件箱的个人结算从 COMPLETE 提交起等了多久
(每个 match 副本每分钟读一次 SQL,读失败的副本保留上一次读数,max 偏保守)。阈值按 scene 的冻结时刻定,推导见告警文件头与
`docs/design/turn-battle-gap-closure.md` §11.2:

| 告警 | 条件 | 含义 |
|---|---|---|
| `MatchSettlementInboxLagging`(warning) | 超过 60 秒,持续 2 分钟 | 打满时限的局到期时结算还没到,scene 正在续冻这些玩家(上面一段的 `battle_freeze_held terminal=COMPLETE`),结算一到自动解冻,不需要人工放 |
| `MatchSettlementInboxStalled`(critical) | 超过 300 秒,持续 1 分钟 | 离 scene 的续冻上限(冻结到期后 15 分钟,约 COMPLETE 之后 16 分钟)还剩约 10 分钟;到上限照常解冻,之后这一局带进战斗的道具仍被预留押着(交易、捐献、强化暂不可用),积压一直不消玩家就一直拿不走它们 |

处置顺序:

1. **分清卡住还是跟不上**。`match_outcome_outbox_backlog_rows{kind="first"}`(最多数到 1 万)只有个位数而年龄一直涨,是个别行卡住:按 `outcome` 分组看
   `match_outcome_outbox_delivery_total{kind="first"}`,`corrupt`(存量原件与摘要不符,不投递)按事故上报、不要改行;`failed` 在涨按上一段查收件箱;
   `role_removed` 是删角之后的正常销账(本节开头),不用处理。
   条数在涨时,`failed` / `store_error` 在涨是下游出问题(收件箱不可用或缺 Match 签名密钥、match 的 TiDB 抖动),先修下游,
   发件箱每 30 秒认领租约到期后自动按原件重投;没有失败、只是条数涨,是吞吐不够,走第 2 步。
2. **提吞吐**。缺省每个副本每轮(`GlobalMatch.OutcomeOutbox.IntervalMs`,2000)最多首投 `FirstBatch`(4)行、逐行串行(`Concurrency` 1),
   约每副本每秒 2 行;一局 N 名成员产生 N 行。先调大 `FirstBatch`(上界 256)与 `Concurrency`(上界 32,受 match 的 SQL 连接池与收件箱压力约束);
   `deferred` 在涨说明一轮内投不完(单行调用慢,一轮从读 SQL 起超过约 26 秒就不再认领),优先加 `Concurrency`。
   改 `go/match/etc/match_service.yaml` 的 `GlobalMatch.OutcomeOutbox`(K8s ConfigMap 按 `GlobalMatch` 整块镜像这份 yaml),按常规部署滚动 match;
   这组参数不进策略指纹,滚动期间新旧值并存无碍,越界拒启。加 match 副本同样能分摊(多副本按行 CAS 认领,同一行只有一方投递),
   但 match 是 SQL 写者,先按 `deploy/k8s/README.md`「写者 Pod 回收」一节确认写者名册够用。缺省值是 2026-10-30 之前写死的行为,
   还没有压测数据支撑调整;调过的值与当时的积压读数记进压测或事故复盘文档。
3. **玩家侧**。积压期间不用逐个处理续冻的玩家;到了上限的(`battle_freeze_hold_cap_reached`)按上一段逐局核对。
   不得为了清积压手改 Match TiDB 的个人结算源表或收件箱条目(见本节开头「禁止手改 SQL」)。

---

## 7. owner_epoch 计数器倒退(设计 §7.8、§8 #14;围栏设计 v0.4 §9.1)

**症状**:`PlayerInboxFenceRegressed` critical;某玩家进场后收件箱一直判 STALE,GM 处置不生效。通常同时有 go/db 的 `DbOwnerEpochRegressed` / 存盘被拒告警。

**原则**:**定真源、抬计数器、不归零**。收件箱**没有**归零围栏的接口,也不要直接改库把 `fence_epoch` 调小:僵尸 scene 会把围栏重新推回旧的高值。

**步骤**(按围栏设计 §9.1 a–f,本节只补收件箱这一项):

1. **定真源**、**踢下线**并确认 `player:{id}:location` 不存在(§9.1 a、b)。
2. **取收件箱的高水位**:`GetSummary(player_id)` 的 `max_fence_epoch`(各域流 `fence_epoch` 的最大值),写进工单。
3. **抬计数器**(§9.1 c):`C' = max(当前计数器, 各落点库两张玩家表的 fence_owner_epoch, 各 topic 世代的 applied_epoch,
   收件箱的 max_fence_epoch, 资产证据 player:{id}:asset_sql_commit 里的 epoch) + 余量 K`。入口已定(围栏设计 §14 第 5、20 条),**工具还没落码**:
   - 入口是独立工具 `go/db/cmd/epoch_raise`。按玩家执行,默认只演练,带 `-confirm` 才写;输出每个来源的取值与抬升前后的值。
   - 收件箱这一来源由工具**自己**经 `PlayerInboxAdmin.GetSummary` 读 `max_fence_epoch`,不直连收件箱的库(即收件箱遗留项 C4)。
   - 任一来源读不到,工具默认拒绝执行。所以要用它时,收件箱和它的运维面(§3)都必须可用。
   - `-floor` 只是给未知来源的补充入口,不要拿它代替工具自己读收件箱。
   - 余量 K 是常数(建议 10^6 量级),**不要求先排空** Kafka 积压与重试队列。
   - 工具落码之前:**不要**手写 Lua 或 SQL 改计数器。按围栏设计的人工流程由负责人执行,第 2 步的 `max_fence_epoch` 作为取最大值的一个输入。
4. 缓存与死信按 §9.1 d、e。
5. **验证**:玩家下一次进场拿到 `C'+1`,大于收件箱围栏,判 ADVANCE;`GetSummary` 的 `fence_epoch` 变为新值,积压的处置开始生效。

---

## 8. 收件箱库恢复(设计 §8 #18)

`mmorpg_player_inbox` 在开发 MySQL 上由 `mysql-backup-cronjob.yaml` 的 `mysqldump --all-databases` 覆盖;迁到 TiDB 后要另纳入 BR / PITR(未做)。

**恢复后系统自己会做的**:
- 新 seq 取 `max(next_seq, now_ms << 12)`,带时间下界,一定大于恢复前已分配的号,不会复用;
- 消费方水位领先 `next_seq` 时,Fetch 记 CursorAhead 并在同一事务里把 `next_seq` 抬到水位之上(告警 `PlayerInboxCursorAhead`);
- 恢复回来、已被消费方处理过的旧行,scene 按 IB-9 核对 `(seq, request_id, msg_type)`:一致就回放原结局确认,在环外就以 UNKNOWN 收尾,不一致就 MISMATCH 并停用该玩家该域。

**要人工做的**:
1. 记下恢复点时刻 T0 与恢复完成时刻 T1。
2. **恢复窗口内丢失的条目**(T0 之后入箱、恢复后不存在):对照运维侧工单记录(§4.2 第 1 条的 CSV)与 scene 的 `[PlayerInbox] applied` 日志,逐条判断「是否已经在玩家身上生效」。
   - 已生效:不用补;
   - 未生效、仍要执行:**用新的 `request_id` 重下**。**不能按原 `request_id` 重放**:原条目若已在某个 scene 上应用过,账本按 seq 去重,用原键重放会得到新 seq、被再执行一次。
3. **MISMATCH 停用的玩家**:按 §5.2 B 逐个处理。普通模式的 `VoidItem` 解不开这种停用:已投递的行只能挂指令,而 MISMATCH 不看指令。
   - `ReconcilePlayer` 先看到该行是 `PENDING_BUT_DECIDED`;
   - 再调 `VoidItem(mode=FORCE_MISMATCH)`,`note` 必填;
   - 以 `force_verdict=PROVEN` 且 `state=VOIDED` 判成功,再用 `LookupByRequest` 复核;
   - 玩家重新登录后,该域恢复。
   被终结的那条处置在玩家身上从未生效,仍要执行就用新的 `request_id` 重下(同第 2 条)。
4. 恢复期间收件箱不可用不影响进场(IB-7),不需要停服。

---

## 9. 回档预检(设计 §8 #16、D7)

玩家回档会把账本(`inbox_ledger`)连同货币一起退回快照时刻,而收件箱里那段时间已终结的 APPLIED 行不会再投递 —— 回档之后,那些处置在玩家身上「消失」了。

- **现状**:回档 RPC 已删除(2026-10-30),恢复玩家数据只走 PITR(`docs/ops/mysql-backup-pitr-runbook.md` §4.2)。
  预检的自动化与回档接线同批做;在那之前,任何回档(含整区回档)都按下面的人工步骤预检。
- **人工预检**:
  1. 从 PITR 影子库取该玩家 `player_store` 资产行,解析出 `inbox_ledger` 各域的 `decided_through_seq`。
  2. `ListItems(state=PLAYER_INBOX_ITEM_APPLIED)`,列出 seq **大于**快照水位的行 —— 这些就是回档后会「消失」的处置。
  3. 差异清单写进回档工单,负责人**显式接受并写明原因**才继续回档。
  4. 回档完成后,对清单里仍要执行的处置**用新 `request_id` 重下**(§4.1)。
- **整库回档时**逐个查全部玩家不现实。回到哪个时刻是知道的,在收件箱库上逐片(`shard` 从 0 到 63)执行下面这条,圈出那之后确认过条目的玩家,只对他们做:

  ```sql
  SELECT player_id, domain, COUNT(*) FROM player_inbox_item
   WHERE shard = ? AND state IN (2, 3, 4, 5) AND finalized_by = 1 AND updated_ms >= ?
   GROUP BY player_id, domain;
  ```

  - `state` 是四个终态,`finalized_by = 1` 是消费方确认,`updated_ms` 填回档到的时刻往前几分钟(Unix 毫秒),盖住各机器的时钟差。
  - 名单只会多、不会少:回档时刻之前落盘、之后才确认的也会圈进来。准确的条目用 `ReconcilePlayer`(§10.3)逐个看。
  - 只回了存档库才需要。收件箱库一起回到同一个时刻的(PITR 手册 §4.0)两边对得上,不用圈。

---

## 10. 存档回退、单人对账与账本损坏(设计 §9.3)

### 10.1 存档落后于收件箱(`PlayerInboxCursorBehind`)

2026-12-24 起。原来每小时一轮的定时对账已删除,理由见设计 §9.3。

**怎么发现的**:玩家换归属后头一次拉取时,收件箱拿他加载的存档水位和自己的记录比。水位之上还有他确认过、已经终结的条目,就是他的存档回到了更早的时刻。
- 收件箱打一行 ERROR `CursorBehind`,带 `player`、`domain`、`consumer_decided_through`(存档水位)、`owner_epoch`、`scene_node_id` 和 `acked_seqs`(最多 32 个条目号)。
- 玩家照常进游戏,新条目照常投递。丢掉的那几条不会再投:终结不翻转(IB-4)。
- 处理完下一条新条目之前,他每换一次归属都会再报一行;处理完就不再报。所以**告警停了不等于补过了**,名单以 ERROR 日志为准。
- 没上线的玩家看不到。存档库回过档的话,用 §9 的 SQL 把人圈全。

**处置**:
1. 从 ERROR `CursorBehind` 取出玩家清单。短时间内很多人一起报,多半是存档库回过档:先查清回到了哪个时刻(`docs/ops/mysql-backup-pitr-runbook.md` §4.1a),再用 §9 的 SQL 圈全,不要等人一个个上线。
2. 对每名玩家跑 `ReconcilePlayer(player_id)`(§10.3)。`FINAL_NOT_IN_LEDGER` 的行就是丢掉的条目。
3. 逐条核实要不要补:对照 scene 的 `[PlayerInbox] applied` 日志与玩家存档,再看别的库是不是一起回了档、运维是不是已经统一补偿过。
4. 要补的,按域处理:
   - GM 处置(`domain=1`):用新的 `request_id` 重下(§4.1)。
   - 战斗结算(`domain=2`)、好友赠礼(`domain=3`):没有重投入口。能做成邮件附件的(物品、货币)从 GM 后台发补偿信(一人发起、另一人批准);经验、外观这类没有补发入口,逐条上报负责人定。
   - 条目的内容:`ListItems` 带载荷;终结满 14 天的载荷已置空,物品和货币改查流水 `transaction_log`(保留 180 天)。

### 10.2 三种缺口(`gap=`)

`ReconcilePlayer` 只比由消费方终结的终态行;管理员终结的行(直接作废、强制终结)不比。缺口有三种,只写进收件箱 ERROR 日志 `Reconcile mismatch` 的 `gap=`:

| `gap=` | 含义 | 来源与处置 |
|---|---|---|
| `beyond_watermark` | 账本水位没到这个 seq(四种终态都比,含 SETTLED_UNKNOWN) | 存档回退,按 §10.1 |
| `missing_in_ring` | 水位已过,seq 落在最近结局环该覆盖的范围内,环里却查无此 seq:丢掉的结局被之后的条目掩盖了 | 存档回退之后他又处理过新条目,同样按 §10.1。查不到回档记录的,按数据损坏上报 |
| `ring_mismatch` | 环里同 seq 记的是另一条(request_id / msg_type 不同),或另一个结局 | 数据损坏,或有人冒充 scene 确认(设计 §1.6)。保留现场上报,不要补发 |

- 「环该覆盖的范围」:环不满 32 条(从没裁剪过)时是全部 seq;环满 32 条时是不早于环头的 seq。更早的已被挤出环,无从核对,不报。
- SETTLED_UNKNOWN 只比水位,不比环。

### 10.3 单人复核 `ReconcilePlayer`

`ReconcilePlayer(player_id[, domain])` 只读。返回各域的账本水位与收件箱 `next_seq`,以及有差异的行:
- `FINAL_NOT_IN_LEDGER`:收件箱已由消费方终结,账本里没有它的结局。§10.2 的三种缺口都报这一个值,具体是哪种看收件箱同一时刻 ERROR 日志 `Reconcile mismatch` 的 `gap=`。
- `PENDING_BUT_DECIDED`:收件箱仍 PENDING,账本水位已过这个 seq。有两种:
  - 确认丢了、玩家一直离线:环里同 seq 就是这一条。玩家下次登录会补确认;长期离线的不用处理。
  - MISMATCH:环里同 seq 是另一个 request_id,scene 每次落地都停用该域。按 §5.2 B 强制终结。
  - 分不清时,先看 scene 日志 `metric=inbox_replay_mismatch`。强制模式对第一种会以 `REQUEST_IN_LEDGER` 拒绝,不会误伤。
- `ledger_found=false`:该玩家在存档库里没有写权行(从未进场),结论为 unknown,不比对。
- 回 `kPlayerInboxStoreUnavailable`:除了库或 data_service 故障(可重试),还可能是**账本结构不合法**。
  - 后者收件箱同时打 ERROR `ReconcilePlayer failed`,错误里带 `persisted inbox ledger of player=<id> is structurally invalid`;
  - 重试不会好,按 §10.4 处理。回包里没有专门的字段区分两者,看日志。
- data_service 侧:`data_service_player_inbox_ledger_read_total{result="error"}` 在涨,看它同一时刻的 `[player-inbox-ledger]` ERROR 日志
  (读存档库失败或解析失败回 Unavailable,player_id 为 0 回 InvalidArgument,**绝不**伪装成 `found=false`)。
- 按 (domain, seq) 翻页读完这名玩家的全部条目行(每页 1000 行),结果是完整的;读不完(超时、库或 data_service 故障)回错误,不回部分结果(2026-11-12 起;原先一次最多读 5000 行,超出时只打 ERROR、结果不完整)。条目行永久保留,老玩家的战斗结算行多,耗时随行数增长;只核 GM 处置时带上 `domain`。

### 10.4 账本损坏(`metric=inbox_ledger_invalid` / `metric=inbox_registry_broken`)

两种停用的来源不同,处置完全不同。

**`inbox_registry_broken`:节点级,构建缺陷。**
- scene 启动时自检处置注册表,不过就本节点整体停用消费,`detail=` 写明哪一项不过。启动时一条 ERROR,之后每 5 分钟补打。
- 节点上所有在线玩家的处置都不执行;条目留在收件箱 PENDING、不投递,数据没有问题。
- 处置:回滚到上一版 scene,或修好再发。**不要动任何玩家的账本**。玩家落到正常的节点后,照常拉取。

**`inbox_ledger_invalid`:玩家级,数据问题。**
- 信号:
  - scene `source=loader` ERROR:每次加载一条,带 `reason=`;
  - scene `source=apply_gate` WARN:在线期间首次延后一条,之后每 8 次退避一条;
  - 告警 `ScenePlayerInboxLedgerInvalid`(scene 侧,§5);收件箱侧没有对应的告警,他从不拉取;
  - `ReconcilePlayer` 回 `kPlayerInboxStoreUnavailable`;强制作废回 `LEDGER_INVALID`。
- 不合法的条件(scene 的 `ValidateLedger` 与收件箱同口径):domain 为 0 或重复;单域环超过 32 条;环里 seq 为 0、不严格升序或越过水位;
  结局不是 APPLIED / REJECTED / SKIPPED。
- 收件箱另查 request_id 为 0,scene 不查。只有这一项不合法时,两侧表现不同:
  - 收件箱侧照样当坏账本:`ReconcilePlayer` 回 `kPlayerInboxStoreUnavailable`,强制作废回 `LEDGER_INVALID`;
  - scene 侧不打 `metric=inbox_ledger_invalid`,照常拉取。同 seq 的行再投递时,环里记的 request_id(0)对不上,打 `metric=inbox_replay_mismatch` 并停用该域。
  - 所以 `ReconcilePlayer` 说账本不合法、scene 侧却找不到 `inbox_ledger_invalid` 时,去找该玩家的 `inbox_replay_mismatch`。
- 影响:这名玩家的收件箱**全部域**停用,不拉取、不执行,表面上与离线无异;登录不受影响。scene 不改写这份账本,存盘时原样写回。
- **不要清空账本重建**,也不要把水位改小。账本是「哪些处置已经在这名玩家身上执行过」的唯一记录;
  清空之后,已执行、还没确认的 PENDING 行会被当成新条目,再执行一次。
- 也不要用作废绕开:普通 `VoidItem` 只挂指令,scene 不拉取就没人裁决;强制模式会以 `LEDGER_INVALID` 拒绝。

步骤:
1. 从 scene 日志取 `player_id` 与 `reason=`。
2. 原样留存账本,写进工单。data_service `GetPlayerInboxLedger` 不做校验,原样返回存档里的账本。
3. 收件箱一侧导出这名玩家:`GetSummary`(各域 `next_seq` / `open_count` / `fence_epoch`)与 `ListItems`(各域、全部状态)。
   `ReconcilePlayer` 在账本修好之前一律回 `kPlayerInboxStoreUnavailable`,不要重试它。
4. 对照 scene 的 `[PlayerInbox] applied` 日志,逐个 seq 判断哪些已在玩家身上生效。
5. v1 没有修复工具,修复与写回的方式由负责人定。修正后的账本至少要过上面的结构校验(含收件箱多查的 request_id 非 0),各域水位不低于原值。
   水位两个方向的代价不对称:偏高,个别没执行过的条目会以 SETTLED_UNKNOWN 收尾(有告警,可以人工重下);偏低,已执行过的会再执行一次。
6. 写回之后让玩家重新登录。确认 `metric=inbox_ledger_invalid` 不再出现(只是 request_id 为 0 的那种,看该玩家的 `metric=inbox_replay_mismatch`
   不再出现),再用 `ReconcilePlayer` 复核:不再回 `kPlayerInboxStoreUnavailable`,且无差异。

---

## 11. 回滚下限与破坏性降级(设计 §8 #21、§11.7)

- **回滚下限** = 认识 `inbox_ledger` 的 scene 与 go/db 版本(上线第 4 步那一版)。回退到下限以上任意**镜像**都安全:`kubectl rollout undo`,
  或用当前检出的脚本配旧 `-NodeImage` / `-GoSvcTag` 重跑。**开消费之后不要检出旧 commit 重跑它的部署**:开关会跟着回退成那个 commit 的值
  (下限那一版就是 `false`),消费被关掉而线上白名单仍开着(§2「回滚」)。确实要跨过「开消费」那个提交、或回到 H1 修复之前的 commit,先按下面第 1 步关入箱。
- **低于下限的降级**(scene 或 go/db 回到不认识新字段的版本)会丢账本或让账本停在旧值,再升回来时已应用、未确认的处置和战斗结算会被**重复执行**
  (`ATTACH_DEBT` 解禁之后尤其危险:同一笔欠款会挂两次)。必须先做:
  1. **关入箱**:把服务 yaml 的 `EnqueueTypes` 改回 `[]` 并提交,重跑 `infra-up`(确认 `GmSanctionPlayer` 返回 `kPlayerInboxDisabled`)。
  2. **关消费**:把 `bin/etc/game_config.yaml` 的 `player_inbox.consumer_enabled` 改回 `false` 并提交,全部 zone `zone-up` 并滚动 scene;
     确认 `player_inbox_fetch_total` 不再增长、scene 打出 `metric=inbox_consumer_disabled`。顺序不能反:第 1 步要以 `GmSanctionPlayer` 回
     `kPlayerInboxDisabled` 为准再做第 2 步。反了时,非 DryRun 的写前门禁读到 infra 线上白名单仍非空会拒绝 `zone-up`(§2.1 第 2 层);
     但它看的是 ConfigMap,player-inbox 的 Pod 没滚动时看不出来,所以不能只靠它。这一步同时停掉全球结算(§2.1「关消费就是停掉全球结算」)。
     **关消费之前先清 Battle 结算域**(`domain=2`):这一域不能作废(见第 3 步),只能趁消费还开着让它确认。逐个玩家
     `ListItems(domain=PLAYER_INBOX_DOMAIN_SCENE_BATTLE_SETTLEMENT, state=PENDING)`,对 `delivery_count > 0` 的行用 `ReconcilePlayer(player_id, domain)` 核对:
     报 `PENDING_BUT_DECIDED` 的是已执行、未确认的,等玩家上线、scene 回放原结局并确认(`LookupByRequest` 为 APPLIED)之后再关消费;
     等不到的,由负责人在工单里显式接受「降级之后这几局会再发一次奖」并写明原因,才能往下做。
  3. **隔离已投递未确认的行(只限 GM 处置域)**:逐个玩家 `ListItems(domain=PLAYER_INBOX_DOMAIN_SCENE_GM_SANCTION, state=PENDING)`,把 `delivery_count > 0` 的行逐条
     `VoidItem(reason=QUARANTINED, note=<降级工单号>)`,按 §4.2 的限速执行,结果清单附进工单。消费关着,这些行这时只挂上指令、仍是 PENDING。
     重开消费后,账本已丢失的玩家,scene 把这些行当新条目记 SKIPPED,不会再执行;账本还在的,照报原结局。
     **Battle 结算域不能这样隔离**:`VoidItem` 对它一律回 `kPlayerInboxItemStateConflict`(§6.1)。scene 对这一域的去重同样只靠 `inbox_ledger`
     (按 seq,外加最近结局环里的 battle_id),账本丢了之后,已执行、未确认的结算重投时会被当成新条目再发一次奖,所以要在第 2 步之前让它们确认。
     账本里没有结局的行从未生效,升级回来之后执行的是它的第一次,不用处理。
  4. 执行降级。
  5. **升级回来之后**:先回到第 4 步的版本(`consumer_enabled=false`),逐条按第 3 步清单对照玩家存档核实,确认无误后再按 §2 的第 5、6 步重新打开。
     重开之后用 `LookupByRequest` 抽查第 3 步清单的终态(§6 第 4 步的表)。
- 降级窗口里收件箱服务本身可以照常运行(只是没有生产也没有消费)。

---

## 12. TiDB 索引预切(设计 §4.2,D8)

**2026-12-11 起不用手工做**:`player_inbox -migrate` 在 TiDB 上自动完成(代码 `go/player_inbox/internal/inbox/presplit.go`;为什么是这三张表、为什么能设禁止合并,见 [全层水平扩展](../design/horizontal-scale-logical-db.md) §8.5)。MySQL 上什么都不做。

它做的事,三张表(`player_inbox_stream`、`player_inbox_item`、`player_inbox_audit`)各一遍:

0. 先核表的主键是聚簇的(`TIDB_PK_TYPE`)。不是就报错,后面两步都不做:那张表是 2026-12-11 之前按非聚簇建的,要重建(见下面「不对的时候」)。
1. 设 `merge_option=deny`(已经设过就不再发)。不设的话,切出的空段过一小时就被 PD 合回去。
2. 行数据按主键值切:主键是聚簇的、以 `shard`(0..63)开头,按片号每 4 片切一刀,切成 16 段。
3. 唯一键、每条普通索引同样按片号每 4 片切一刀,切成 16 段。聚簇表没有单独的主键索引。切点只给片号,其余列补 0。

何时要重跑 `-migrate`(K8s 上是 `player-inbox-migrate` Job;重跑幂等,对已有的切点再切不产生新 Region):

- BR / PITR 恢复之后、整库搬到另一套集群之后:表属性和切点都不跟着过去。
- `TRUNCATE` 之后:换了表 ID,属性和切点都没了。

怎么核对(谁跑:做部署的那一方,在迁移 Job 成功之后跑一次;开服前再看一眼):

```sql
-- 四张表的主键都应是 CLUSTERED
SELECT TABLE_NAME, TIDB_PK_TYPE FROM information_schema.tables WHERE TABLE_SCHEMA = 'mmorpg_player_inbox';
-- 三张表都应有 merge_option=deny
SELECT id, attributes FROM information_schema.attributes WHERE id LIKE 'schema/mmorpg_player_inbox/%';
-- 行数据约 16 个 Region(按主键值切);每条索引约 16 个 Region
SHOW TABLE mmorpg_player_inbox.player_inbox_item REGIONS;
SHOW TABLE mmorpg_player_inbox.player_inbox_stream REGIONS;
SHOW TABLE mmorpg_player_inbox.player_inbox_audit REGIONS;
SHOW TABLE mmorpg_player_inbox.player_inbox_item INDEX `uk_player_inbox_item` REGIONS;
SHOW TABLE mmorpg_player_inbox.player_inbox_item INDEX `idx_player_inbox_item_0` REGIONS;
SHOW TABLE mmorpg_player_inbox.player_inbox_item INDEX `idx_player_inbox_item_1` REGIONS;
SHOW TABLE mmorpg_player_inbox.player_inbox_stream INDEX `idx_player_inbox_stream_0` REGIONS;
```

不对的时候:

- 迁移 Job 失败,日志里有 `pre-split mmorpg_player_inbox.<表>`:预切按迁移失败算。常见原因是索引名对不上(`SHOW INDEX FROM <表>` 看实际的名字)或迁移账号没有表的 `ALTER` 权限。修好之后重跑 Job。
- 属性在、Region 数却只有 1:表属性是在切点被合掉之后才补上的,重跑一次 `-migrate` 重发 `SPLIT` 即可。
- 迁移 Job 以退出码 4 结束,或常驻启动拒启,日志里有 `is missing N plain indexes declared in proto`(2026-12-18 起,MySQL 与 TiDB 都核):表是在这条索引写进 proto 之前建的,迁移只补列、不补建普通索引。按报错里的表名和索引名手工 `ALTER TABLE <表> ADD INDEX <索引名> (<列>)`(列见 `proto/player_inbox/player_inbox_table.proto` 的 `OptionIndex`,索引名里的序号从 0 起),开发库也可以删库重建,然后重跑 Job。不处理的后果是提醒补发、载荷置空、赠礼退款与撤回按分片取行时整片扫描,拉取与挂起核验翻完一名玩家的全部历史,不报任何错。理由见 [port-decisions](../design/xuanming-port-decisions-20260910.md)「D-14 补充(2026-12-18)」。
- 迁移 Job 以退出码 4 结束,或常驻启动拒启,日志里有 `index columns mismatch: table player_inbox_item index idx_player_inbox_item_1`:表是 2026-12-24 之前建的。那天这条索引从 `(shard, player_id, state)` 加宽成 `(shard, player_id, state, domain, seq)`(设计 §4.2「量级假设」):名字没变、列变了,迁移只报不改。
  - 项目未上线,最省事的是删掉这张表(或整个库)重跑 Job。
  - 要留数据,就停掉 player-inbox,手工重建这一条,再重跑 Job(TiDB 上它会把新索引重新切开)。两条语句分开发,TiDB 不许一条 `ALTER` 里对同一条索引又删又建:

    ```sql
    ALTER TABLE mmorpg_player_inbox.player_inbox_item DROP INDEX idx_player_inbox_item_1;
    ALTER TABLE mmorpg_player_inbox.player_inbox_item ADD INDEX idx_player_inbox_item_1 (shard, player_id, state, domain, seq);
    ```

  - 程序和索引要一起换:新旧程序都按自己 proto 里的列核对,新程序配旧索引、旧程序配新索引都拒启。
- 迁移 Job 失败,日志里有 `has TIDB_PK_TYPE="NONCLUSTERED", want CLUSTERED`(或 `primary key layout mismatch`,或 `has tables whose TIDB_PK_TYPE is not CLUSTERED`,最后这条是 2026-12-18 加的整库核对,连手工建的表也算):表是 2026-12-11 之前按非聚簇主键建的。三种报错的区别(2026-12-18 起):proto 声明的业务表布局不符,迁移建完表就停,日志是 `primary key layout mismatch`,退出码 4,不再往下跑闸门表、护栏表和预切(原先接着跑,最后以后面步骤的报错和退出码 1 结束,把这一条盖住);另两种来自后面的步骤,只在闸门表、护栏表或手工建的表布局不符时出现,退出码 1。处理办法相同:聚簇属性建表后改不了;项目未上线,把这个库的表删掉重跑 Job。上线后不会新出现,真出现说明有人手工重建过表。
- 条目表、流表各有一条按时间往后移的索引(`idx_player_inbox_item_0`、`idx_player_inbox_stream_0`)。长期看这两张表的空 Region 明显变多时,执行 `ALTER TABLE mmorpg_player_inbox.<表> ATTRIBUTES DEFAULT;` 撤掉属性,PD 会把空段合掉;这不动数据。撤掉之后下次 `-migrate` 会重新设上,要长期撤掉得同时改 `presplit.go` 的表清单。

- 切点密度(每 4 片一段)未压测;指标显示热点时再加密切点(改 `presplit.go` 的 `presplitShardStep`)。
- 行片模数 64 与 `placement.RouteRowShards` 同值但**常量独立**(设计 §4.2)。改模数 = 新建表。
- 修订记录:本节原来是一段手工 SQL。它的索引名写错了(`idx_player_inbox_stream_1`、`idx_player_inbox_item_1`,实际从 0 起编号),也漏了后加的 `(shard, player_id, state)` 索引(2026-12-24 又加宽成五列),2026-12-11 整段换成上面的自动步骤;原文在 git 历史里。同日这几张表的主键改成聚簇,第 0、2、3 步和核对 SQL 跟着改了([全层水平扩展](../design/horizontal-scale-logical-db.md) §8.6)。

---

## 13. 合服

收件箱三张表按全局唯一的 player_id 存,**没有 zone 列,合服不搬不改**;别名合服也不动玩家行,账本不受影响。

---

## 14. 已知未完成 / 待确认

- **`go/db/cmd/epoch_raise`** 已定、未落码,由围栏那条线做;收件箱这一来源由工具自己经 `GetSummary` 读(围栏设计 v0.4 §9.1、§14 第 5、20 条;§7)。
- **`GM_ATTACH_CURRENCY_DEBT` v1 不开**:合并语义、撤销类型(按金额减少)、单笔上限与只读欠款查询要一起做完(交接 §6 M2 / M3)。
- **账本损坏没有修复工具**(§10.4);`ReconcilePlayer` 遇到不合法账本只回 `kPlayerInboxStoreUnavailable`,回包没有 `ledger_invalid` 字段。
- **同 seq、同 request_id、只有 msg_type 不同的 MISMATCH**:强制模式按 fail-closed 拒绝(`REQUEST_IN_LEDGER`),只可能来自数据损坏,没有工具,人工上报。
- **确认依据是 TiDB 提交**(2026-11-06 改写,原写「Redis 已落盘」):收件箱「已落盘」读的 `PlayerLastPersistedSnapshotComp`,只在 go/db `Save` 回 COMMITTED / EQUAL 之后才换上;
  强制终结取证读的 `GetPlayerInboxLedger` 也是存档库里已提交的账本。剩下的残余只有整库 PITR 到更早时刻(交接 §6 M7,设计 §7.10;处置按 PITR 手册 §4.1a 核账)。
- **审计对不到人**(§3):要靠 kube-apiserver 的 `pods/portforward` 审计日志;由凭据推出 operator 未做。
- **回档预检自动化**随单人回档栅栏接线同批做(§9)。
- **TiDB 索引预切**已由 `-migrate` 自动做(§12,2026-12-11;原来只有手工 SQL);收件箱库迁到 TiDB 后的 BR / PITR 未纳入备份。
- **robot 的 GM 处置冒烟场景**(设计 §11.6)未做。
- ~~**scene 日志告警**只是值班固定查询:Loki ruler 还没挂规则目录(§5)。~~ 2026-11-27 起 scene 侧信号导出成指标、改成 PromQL 规则(§5),
  指标名、标签取值与规则由 `tools/scripts/tests/player_inbox_alerts_contract.tests.ps1` 对照 C++ 源码钉住;日志行保留供按人排查。
- 告警文件里收件箱服务的指标名、选择器用到的标签名由 metrics 包的 `TestAlertRulesReferenceRegisteredMetrics` 核对(标签名是 2026-12-24 加的);**label 取值没有守卫**,
  `enqueue_total` / `fetch_total` / `void_total` 的取值改名不会红,改的时候对照告警文件头的「label 取值契约」。
- 批量处置脚本的限速值(§4.2)待压测确认。
- K8s 上的抓取前提(指向 9270 的 ServiceMonitor / PodMonitor)仓库里没有,与其它 go-svc 同一缺口。
- **写前门禁的线上核对**(§2.1 第 2 层)看的是 ConfigMap 不是进程。
- **还没同步的文档与配置**(本手册之外,不在收件箱这批的改动范围):
  - `docs/ops/release-checklist.md` 回滚一节的 gateway 例外仍写「改用旧 commit 重跑 `k8s_deploy.ps1 zone-up`」,开消费之后照做会连消费一起关掉(§2「回滚」);
    同一节「部署上一版本」用当前脚本换旧镜像参数,不受影响;
  - ~~`deploy/k8s/asset-channel-alerts.yaml`、`deploy/k8s/data-service-audit-alerts.yaml` 的 LogQL 也写 `{app="scene"}` / `{app="battle"}`,同样恒为空~~
    2026-11-05 已改为 `{job="cpp_nodes", service="scene"}` / `{job="cpp_nodes", service="battle"}`,`audit-topic-generation-bump-runbook.md` 的两条值班查询同批改;
    契约测试 `k8s_deploy_contract.tests.ps1`「LogQL 契约」同批扩到这三份告警文件;
  - `cpp/libs/engine/config/config.cpp` `readGameConfig` 的注释仍说 K8s node-config 不带 `player_inbox` 段,与现在的整段复制相反。

---

## 15. 验证(交 Gemini,未运行)

在仓库根目录:

```powershell
# 部署脚本契约(含连接总账、deadline 门禁、ConfigMap 形状、口令注入、迁移门禁、本地启动契约)
pwsh -NoProfile -File tools/scripts/tests/k8s_deploy_contract.tests.ps1
pwsh -NoProfile -File tools/scripts/tests/k8s_migrate_gate.tests.ps1
pwsh -NoProfile -File tools/scripts/tests/start_game_command_contract.tests.ps1

# data_service 的 GetPlayerInboxLedger、资产账本与 GetPlayerItemGainBlock(共用读路径;后者读资料行,store 包有对应用例)
cd go/data_service; go vet ./... ; go test ./internal/logic/... ./internal/server/... ./internal/store/... -count=1

# 合服审计
cd tools/merge_zone; go vet ./... ; go test -run 'PlayerInbox|ZoneDBName|RunAuditMode' -count=1 .

# 收件箱服务(含 TestAlertRulesReferenceRegisteredMetrics:读 deploy/k8s/player-inbox-alerts.yaml 核对指标名;
# TestLedgerRecentCapacityMatchesConsumer:读 C++ 头文件核对环容量 32。两者都要在完整仓库检出下跑)
cd go/player_inbox; gofmt -l . ; go vet ./... ; go test ./... -count=1

# scene 侧收件箱告警契约(2026-11-27):指标名 / 标签取值由 C++ 导出、每处 metric=inbox_* 日志都有去处且计数紧跟同名日志、
# scene.player-inbox 组的规则名单与式子、文件头不留已转换的 LogQL、本节 §5 的处置表列着每条规则。
# 它的文件名不能写进告警文件(以收件箱服务的指标前缀开头,Go 侧守卫会当成指标名),只登记在这里。
pwsh -NoProfile -File tools/scripts/tests/player_inbox_alerts_contract.tests.ps1

# 后台循环停摆与扫描读数停更(2026-12-25)
pwsh -NoProfile -File tools/scripts/tests/loop_liveness_alerts_contract.tests.ps1
python -X utf8 -B -m unittest discover -s tools/scripts/tests -p alert_reading_freshness_test.py

# 规则语法(有 promtool 的机器):PrometheusRule 先取出 spec 再验
python -c "import yaml; d=[x for x in yaml.safe_load_all(open('deploy/k8s/player-inbox-alerts.yaml',encoding='utf-8')) if x][0]; yaml.safe_dump(d['spec'], open('build/player-inbox-rules.yaml','w',encoding='utf-8'), allow_unicode=True)"
promtool check rules build/player-inbox-rules.yaml
```

C++ 侧(MSBuild 串行 `/m:1`):`currency_test.exe --gtest_filter=PlayerInboxRules.*:PlayerInboxSystemTest.*:PlayerInboxReplyTest.*`,覆盖 M1 / L1 / L2 / M4 / H1 的状态机回归,
以及 2026-11-27 的三条指标用例(`PlayerInboxSystemTest.Metrics*`:每个标签取值都以当前值导出、gauge 跟着状态变、计数增量等于同名日志行数)。
冒烟:scene 设了 `MMORPG_METRICS_PORT` 时,`curl -s http://<scene>:<端口>/metrics | grep scene_player_inbox_` 应看到 7 个族
(`consumer_enabled`、`registry_broken`、`halted_player_domains`、`ledger_invalid_players`、`events_total`、`deferral_starts_total`、`leave_ack_total`),
开着消费的正常节点上 `scene_player_inbox_consumer_enabled 1`、`scene_player_inbox_registry_broken 0`。

通过标准:各 `.tests.ps1` 的汇总 fail=0;Go 测试全绿;C++ 用例全绿;promtool 回 SUCCESS(没有 promtool 就报告「规则语法未验证」)。部署脚本的用例按 git 里的 `go/player_inbox/etc/player_inbox.yaml`
与 `bin/etc/game_config.yaml` 核对 §1 列出的键、`Middlewares` 段与消费开关。`k8s_deploy_contract.tests.ps1` 里与本手册直接相关的几条:
写前门禁的三层(两份 yaml、线上交叉核对用假 kubectl、来源用注入的 git 状态)、DryRun 不读集群、告警文件 LogQL 选择器只用 sidecar 的流标签。
线上交叉核对在真集群上的行为(跨 namespace 列 ConfigMap 的权限、kubectl 输出形状)没有自动化验证,首次在 staging 跑 `infra-up` / `zone-up` 时看门禁行的 `live=`。各批的完整验证步骤见交接 §4 与 §6.4。

## 6. 处罚与作废要双人复核(2026-11-26)

- `GmSanctionPlayer` 与 `VoidItem`(含 `FORCE_MISMATCH`)现在要带后台的双人复核批准记录(`docs/design/admin-identity-and-dual-control.md` §11.2):人在后台(`java/gm_admin`)的「运营处置」页发起,另一名管理员核对冻结的参数后批准才发出。处罚的 `request_id` 就是批准号,`issued_at_ms` 随申请冻结。
- 直接带口令调这两个方法(批量脚本、grpcurl)在缺省配置下回 `PermissionDenied`。§4.2 的批量处置脚本改为逐条在后台发起;只有本机开发打开 `PlayerInbox.AdminAllowUnapproved` 才收不带记录的请求,每次打 ERROR 并计入 `player_inbox_admin_unapproved_command_total`(告警 `PlayerInboxAdminCommandUnapproved`)。
- 审计表 `player_inbox_audit` 多了 `approval_id`、`approver` 两列(player_inbox `-migrate` 补列;不补列常驻进程拒启)。核对一次处置是谁提、谁批的:按 `(player_id, domain, seq, action)` 查这两列,再到后台流水按批准号看全程。
- 作废的结果未知时不能沿用原申请重试(重放会被当成已是终态):先在这里核对条目状态,再决定是否在后台重新发起。
