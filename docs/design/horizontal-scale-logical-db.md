# 全层水平扩展:逻辑库自治、角色护栏、目录分片、不停服迁移、多地域

> 状态:**2026-10-31 全部写完,三路独立评审的问题已修,全部未编译,待 Gemini 验证。** 验证清单在 `docs/handoff/player-save-direct-commit-20261030/progress.md` §13。
> 来源:负责人 2026-10-31「全部按最标准的修复,我不怕改动,而且我确实会有不停服迁移物理库的」「角色护栏、过户逐服务冻结、目录按哈希分集群,这个开始先做,优先写代码」。
> 前提:项目未上线,数据可清空,不写存量迁移和新旧混跑。Java 版只在 `PARITY.md` 记待做。
> 取代:[总体方案](./player-data-tidb-scaling-plan.md) §8.2、§13 阶段 C 的做法。基线快照 `refs/snapshots/before-stage-c`(tree)。

## 0. 结论

三条规则,其余都是推论:

1. **一个逻辑库只归一个服务所有。** 服务之间不写跨库 SQL,只走 RPC。
2. **每个逻辑库自带一份写者闸门。** 逻辑库是搬迁的最小单位,整库搬到别的物理集群时闸门跟着走。
3. **逻辑库到物理集群的映射有版本。** 进程按映射连库,映射翻转时不用重启。

做完之后:

- 任何服务的库都能放到独立集群,加集群、搬库都不停服。
- 目录按账号、玩家、名字哈希分片,开服建角不再压一个集群。
- 每个地域一整套,不让集群跨洋。

## 1. 逻辑库清单

| 逻辑库 | 所有者 | 分片 | 内容 |
|---|---|---|---|
| `mmorpg_global`(K=1)或 `mmorpg_global_00..K-1` | data_service | 按玩家、账号、名字哈希,见 §5 | 角色目录、路由、入场登记、过户收据、名字、账号目录 |
| `mmorpg_global_ledger` | data_service | 不分片 | `transaction_log`、`player_snapshot`、`rollback_audit_log`。写入量大,不和目录抢闸门和连接。GM 回收的 `gm_recall_*` 和护栏副本 `role_fence` 也在这里 |
| `player_store_<id>_db`(`zone_<n>_db` 已于 A17c 退役) | go/db(写)、data_service(建角初始行、证明与判死、展示资料只读 —— 含选角目录外观投影取已提交的 appearance_id,各自连接池) | `storage_id`。2026-11-05 定改为每地域固定 K 个(初值 64),`storage_id = 1000000 + 地域码 × 1000 + 片号`,和区脱钩、`zone_<n>_db` 退役([总体方案 §7.2](./player-data-tidb-scaling-plan.md),A17a~A17c 已落码)。生产 TiDB 档由部署脚本强制 K=64(2026-12-07,§8.4) | `player_store` |
| `mmorpg_guild`、`mmorpg_match`、`mmorpg_trade`、`mmorpg_mail`、`mmorpg_friend`、`mmorpg_player_inbox`、`mmorpg_chat`、`mmorpg_rank` | 同名服务 | 不分片,以后按业务键拆(12-07 更正:TiDB 上不做应用层分库,见 §8.4) | 业务表、`role_fence`、闸门表 |
| R的Mall逻辑库（本机计划显式命名） | `java/mall_game` | 全区共用，不按zone拆 | 商城订单、支付/退款/寄售原件与本库写者闸门；只经RPC/HTTP访问其他服务 |
| R的Gateway逻辑库（缺省`mmorpg`，隔离联验可显式命名） | `java/gateway_node` | 全区共用，不按zone拆 | 区目录、公告、白名单与本库写者闸门 |

### R双区的四个Java进程（2026-11-02补齐，待 Gemini实测）

四角色为`mall`、`mall-replica`、`gateway`、`gateway-replica`：两个Mall写同一个商城逻辑库，两个Gateway写同一个网关逻辑库。每个进程各有独立NORMAL账号、writer/instance/deployment身份、单次grant与消费目录；不是每个zone新建一套商城。Gateway的HTTP入口仍通过gRPC调用R的Go login，公开实例计划必须按两个zone分别固定本轮login地址。独立Java仓的Dubbo网关不参与此运行栈。

本地`sql_boot_catalog_local.ps1`在一次调用中合并两区Go计划和上述四角色，先检查键、账号名及全部端口，再迁移和注册，最后只发布一份目录。每个Java服务的两个副本必须指定同一个逻辑库，Mall与Gateway两库不同；不允许接管Go或玩家库。Mall无Go业务迁移入口，其闸门由独立Schema进程执行`writer_authority -command prepare-schema -schema <库>`，仅调用共享`authoritysql.EnsureCatalogSchema`，不复制第三份闸门DDL，不给NORMAL主体DDL能力。

四Java联验要求显式绑定独立物理authority与真实I3原件及SHA，不把普通local声明当成I3证明。公开计划固定R的运行包和Java程序SHA、本机监听端口及Go login/协调地址，不含凭据；每boot完整私有配置由正规producer写出，启动仍经`Get-SqlWriterBootEnvironment`。已存在的账号、旧boot与UNKNOWN原件在此模式保留，不按进程消失删除。启动端口就绪只是启动观察，不是双区业务或故障恢复通过。

`zone_merged_into` 留在目录第 0 片,只有 data_service 和 `tools/merge_zone` 读写,其余服务经 `GetMergedZones`。

**机械约束**:新增契约测试 `go/shared/crossdb_contract_test.go`(或同等位置),扫描非测试 Go 源码,出现 `` `"+<schema 变量>+"`. `` 形式的跨库 SQL 就失败。白名单只有数据迁移工具。

## 2. 写者闸门:每个逻辑库一份

> 开销(2026-11-05 按代码数过):一笔事务约 20 次非业务往返,连接复用时的会话重设占一半,收敛方向与顺序见[存盘规格 §9 第 1 条](./player-save-direct-commit.md)。本节的语义(锁 slot 先于读 meta、冻结拿全部 slot 锁)是收敛时不能动的部分。

现在的闸门把 `writer_slot`、`route_meta`、`writer_registry`、`writer_lifecycle_receipt` 放在全局库,每笔事务都要锁全局库一行,所以所有服务绑死在一个集群上。

改成:

- `AuthoritySchema` 等于这个逻辑库自己。`CatalogBootstrapStatements` 在每个逻辑库建这几张表:各服务的 `-migrate` 调 `authoritysql.EnsureCatalogSchema`(可重复执行,已有的行不动);data_service 走自己的 `bootstrapTables`;go/db 由 `cmd/migrate` 建;`mmorpg` 没有 Go 迁移入口,写在 `deploy/mysql-init/gateway_tables.sql`,`TestGatewayTablesCarryWriterGate` 钉住 DDL 相同。
- 一个进程可以持有多份 `WriterConfig`:`LoadWriterConfigs(getenv) (map[逻辑库]WriterConfig, error)`。只写一个库的进程用 `LoadWriterConfig`,多给或少给一份都拒绝。写者启动目录(`sql_boot_catalog_local.ps1`、K8s `<服务>-sql-boot`、`cmd/writer_authority`)按进程要写的每个逻辑库各注册一份。
- `authoritysql.Open(...)` 传对应逻辑库的 `Writer(config)`。建连时核 `DATABASE() == AuthoritySchema`:slot 和业务行必须在同一个库,才在同一个事务里。
- `ProtectedSchemas` 只有这个逻辑库自己。`NewCatalog`、`LoadWriterConfigs`、`writer_authority`、排空计划校验都拒绝别的形状。
- 维护排空(`maintenance_drain.ps1`、`go/db/internal/maintenancephase`)逐逻辑库做:一个 run 只管一个库。进程持多份写资格时,run 绑 Plan 指的那一份;进程退出后,其余库各按非 run 的 RETIRE 退休(`Catalog.Retire` 在那些库没有 run 时允许)。
- 闸门被冻结时返回可区分的错误 `authoritysql.ErrWriterFrozen`(包住 `ErrWriterDenied`),RPC 层映射成可重试的 `Unavailable`。资格不符仍是 `ErrWriterDenied`。

**启动形状**:`MMORPG_SQL_WRITER_GRANT_FILE` 指向的文件是一个 boot 的写资格集合(`sql_writer_boot_grant_set`,每个逻辑库一份),环境变量和挂载路径不变。名册(`SQL_WRITER_BOOT_ROSTER_V2`,2026-11-10 起)的一条 entry 是一个槽位,下标就是 StatefulSet 序号:`requests` 里每个逻辑库一份 REGISTER 模板,账号固定、身份留空。每次启动是这个槽位的一代,`writer_authority` 现场生成 writer 身份,在每个库各注册一份,新一代在注册事务里原子退休上一代([写者名册换代](writer-roster-exhaustion-20261106.md) §5)。注册、维护账号的连接串按 Request / Plan 的逻辑库改库名(`DSNForSchema`),同集群的库共用一条;库放到别的集群时地址按映射给(环境变量 `MMORPG_DB_PLACEMENT`,§8.1),连接串里的账号在目标集群提前建好。物理身份摘要 `MMORPG_SQL_PHYSICAL_AUTHORITY_SHA256` 按部署一份,不按集群,搬库不换。注册时连不上的库这一代跳过(2026-11-27,[启动期故障隔离](./data-service-startup-isolation.md) §7):grant 集合只覆盖注册成功的库,写多个库的 data_service、go/db 接受这样的子集(多出来的照旧拒启),缺的库这一代关着、Pod 不就绪,集群恢复之后重建 Pod 补齐。

**冻结映射**:

- 连接层在闸门上看到 `writable=0` 或 epoch 变了就回 `ErrWriterFrozen`,并置上请求 ctx 的观察位(`ObserveWriterFrozen`)。主体、世代不符或写者已退休仍回 `ErrWriterDenied`。
- `serverbase.UnaryInterceptor` 看观察位(match 原先单挂 `WriterFrozenInterceptor`,2026-12-18 改挂 `UnaryInterceptor` 后删除,见 [tip-code-axis.md](tip-code-axis.md) §2.12):handler 报告失败时(返回错误或带内错误码非 0)回 `Unavailable`。handler 常把存储错误翻成带内错误码,哨兵到不了拦截器,所以不靠错误链。handler 吞掉冻结错误、照常回成功时不改。
- go/db 存盘冻结时回 `Unavailable`,不记未知结局。scene 的 `PlayerStoreClient` 对 `Unavailable` 本来就按原序号退避重试,不用改。
- **读写都暂停**。窗口里写者池上的读也回 `ErrWriterFrozen`:窗口是秒级,回可重试错误最简单;放开读就要回答读到的是不是冻结点之后的数据(搬库切换之后还连着源库的读,读到的是已被目标库超过的旧数据)。不经闸门的只读连接池(`Reader` 权限)照常读,读到冻结时的数据。
- **事务外的纯读只过读闸门**(2026-11-06,缺口清单第 21 条;`writerGate.admitRead`):写者池上不在事务里的读语句(`SELECT` / `SHOW` / `DESCRIBE`)先在同一条物理连接上读一次 `route_meta`:世代相符、`writable=1` 就直接读,不开事务、不锁不改 `writer_slot`、不读注册表;冻结回 `ErrWriterFrozen`(启动阶段照下面「启动路径扛冻结」放行),世代不符或写资格已关闭回 `ErrWriterDenied`。
  - 这里的「启动阶段」不按时间算,指本 boot 还没有写事务过过闸门(`admitted` 只由写事务置位)。以读为主的池可能一直处在这个阶段,事务外的纯读遇冻结一直放行,比如 data_service 的存档库池。
  - 搬库翻转之后、映射监听滞后时,这类读可能读到旧集群冻结时刻的已提交数据。依赖它们下结论的地方都另有保护:自动放弃、人工终结要求安静间隔并带见证 CAS,回收与强制作废用的证据只增不减,读旧只会更保守。判死释放的写步骤仍过闸门。
  - 新增依赖事务外读下结论的地方,要按这个口径自查(2026-11-10,数据覆写审计第 2 轮 Go 入口一路的核对)。
  - 为什么可以:读不需要写资格(主体、注册、slot 是写的前提),数据都在主库上,谁读都是同一份已提交数据。以前每条读都开一个自动事务:读 `route_meta` 两次、锁或改写一个 `writer_slot`(LOCK_TOUCH 档下是一次真正的写)、读注册表、提交,所有实例的读都在改写这张小表(第 20 条的热点之一)。
  - 为什么不丢一致性:先核后读是两条自动提交语句。核的那一刻库可写、之后才冻结时,读到的不晚于冻结那一刻的数据(冻结之后源库不再有写),线性化到核的那一刻;核到冻结就挡回去,所以读不到切换之后的旧库。
  - 显式事务里的读、走 `Query` 的写照旧走事务闸门,提交点语义不变。读到可写时清掉 `writer_frozen_seconds` 的计时,但不算「过过闸门」,启动阶段的放行规则不受只读流量影响。
- **结局分类**:`authoritysql.IsWriterFrozen(err)` 判「冻结,这次确定没写」,要求错误树的每个叶子都是冻结,混进别的失败(尤其 `ErrOutcomeUnknown`)就不算。`ClassifyOutcome(err)` 分成 `OutcomeOK`、`OutcomeFrozen`、`OutcomeUnknown`、`OutcomeFailed`,结局未知优先。后台循环对冻结不打排空 HOLD:trade 恢复循环和清理、`shared/assetop` 重投、player_inbox 提醒、rank 发奖、mail、friend、guild 的清理和历练巡检、match 的 relay 工作。match 结果消费者撞冻结不占重试次数,否则窗口稍长消费者就停了。RPC 路径的判定在 serverbase。
- **trade 恢复循环的判定更宽**:`commerce.OutcomeKnown(err)` 在冻结之外还放过事务回滚之后的拒绝(`errRolePreparing`、`errRoleConflict`、`Rejection`、`rolefence.ErrUnavailable`、`ErrRoleNotFound`)和只读步骤的失败(拉商城待办、读合同、读目录)。这些在产生错误的地方标记(`rolledBack`、`noWrite`),判定走错误树,每个分支都要确定才算。没标的都算未知:回报商城失败、提交失败。只读步骤的语句被连接层报成 `ErrOutcomeUnknown` 也标成确定:连接层不分读写,这条语句本来没写。合同推进的单行失败照旧由 `deferCommerce` 推迟,不回给调用方,所以单行提交结局未知在这里也不 Hold:连接层把事务里被取消的语句也报成结局未知,按它 Hold 的话,行锁等待超过子预算就会打 Hold。
- **观测**:`writer_frozen_seconds{logical_db}`,这个进程观察到闸门连续冻结了多久,解冻后第一笔过闸、或第一条事务外的读读到可写就归零,15 秒没再撞到也归零(没有流量的进程不受影响,也不上报)。第一次撞到才注册序列。告警 `WriterGateFrozenTooLong`:超过 2 分钟,多半是工具被杀或翻转结局未知,处置见手册 §6。

**写资格什么时候消费**:一次性的是**一代**,不是一个账号。进程写过之后崩了,重启时内存里的 boot 状态没了,排空证明也接不上,所以这一代的写资格不能再用。进程还没写过就退出没有东西丢,所以 `LoadWriterConfigs` 只核消费标记不存在,**第一条写语句之前才写标记**(`grantMarker`,纯读不写)。启动时依赖没就绪(合服映射、Redis、Kafka)、读到一半退出,同一个 Pod 重启接着用这一代。Go 服务都是这样;Java 的 `WriterAuthority` 还是读的时候就消费,比这严。

写过之后崩溃的进程,容器重启读到标记以退出码 78 拒启,只有删 Pod 重建。这件事由 `sql-writer-pod-reaper` 自动做(`deploy/k8s/README.md`):StatefulSet 按同一序号建新 Pod,新 Pod 在同一个槽位上换代,名册不消耗。

**启动路径扛冻结**:启动撞上窗口也不能退出,不然 Pod 反复重启,窗口过去才恢复:

- `authoritysql.Open` 自己的核对(`SELECT DATABASE()`、强读会话、闸门表形状)不过闸门。这几条不碰业务数据。
- 这个 boot 在这个库上还没有事务过过闸门时,写者池上不带事务的读语句放行(`guardedConn.readPassesFrozenGateLocked`)。各服务开池之后的只读核对(表形状、片号、`rolefence.VerifySchema`、go/db 的 schema 闸)都走这条,不用逐个服务改。第一笔事务过闸之后回到常规语义。放行的只有读,拿到的是冻结时的数据,和只读连接池一样;显式事务和写任何时候都不放。
- 启动期的写改成先读:chat `ensurePolicy`、match `EnsureGlobalPolicy`。策略行写过一次就不再变,重启只读。只有第一次部署(行还不存在)撞上窗口才失败,而第一次部署不可能在搬这个库。
- data_service、go/db 按需开池撞上冻结不进 10 秒冷却,错误照样包着 `ErrWriterFrozen`。2026-11-27 起 data_service 的目录各片和流水库也按需核对(启动时连不上就先关着,见[启动期故障隔离](./data-service-startup-isolation.md)),冷却与冻结规则相同,两处共用同一份实现(`store.openOnce`)。

**REGISTER 不绑 epoch**:名册是预先渲染的,每次 cutover 或回滚 epoch 加 2,绑了整份名册就废了,Pod 永久起不来,多库 entry 还留下半套注册。所以 REGISTER 的 `expected_epoch` 必须是 0,只核 generation、`writable`、`freeze_run_id`,收据记落地时的实际 epoch,新写者的 slot 按当前 epoch 建。RETIRE 继续绑,它要和同 epoch 的维护 run 对账。

安全性论证:

- **闸门靠 slot,不靠请求**:写者事务持自己的 slot 行锁,核 slot epoch 等于 meta epoch、`writable=1`。新写者的 slot 在持 meta 行锁的事务里按读到的 epoch 建,和现有 ACTIVE slot 同 epoch,所以它和别的写者走同一道判定。请求里的 epoch 从来不参与这个判定。
- **和冻结串行**:`changeGate` 锁全部 slot → meta,再读 ACTIVE 全集,和预读不一致就拒绝,工具在预算内重试。REGISTER 持 meta 行锁插入。所以 REGISTER 要么排在冻结前,它的 slot 被冻结一起推进,写者全集不漏;要么排在冻结后,读到 `writable=0` 回 `ErrWriterFrozen`,什么都没写。不存在 slot 留在旧 epoch 又被放行的状态。
- **和排空串行**:run 开着时 `freeze_run_id` 非空,只有同 run、`SQL_RELEASED` 的请求能注册,这一支继续核 release 收据的 `AfterEpoch`。排空的证明不靠请求里的 epoch。
- **放宽的是什么**:排空彻底结束之后,排空之前渲染的名册模板还能用来注册新一代(槽位模板本来就反复用)。原来 epoch 挡着,现在靠部署:旧工作负载的名册随它下线。要强制作废一批名册就换 generation。

**多库的一代怎么收尾**(一代在每个逻辑库各注册一份,不在一个事务里;2026-11-10 起按槽位换代,见[写者名册换代](writer-roster-exhaustion-20261106.md) §5.6):

| 情形 | 结局 |
|---|---|
| 注册第一份之前的预检 | 逐库核 `RegistrationReady`。有一个库不行就一份都不写,也不写启动记录,init 退出原地重试 |
| 提交时撞上冻结 | 事务已回滚,确定没写。启动记录留着,重试时重发同一请求,回可重试 |
| 部分库已注册,进程还活着 | init 重启,读启动记录,还是同一代。已注册的查到收据,没注册的接着注册 |
| 部分库已注册,Pod 没了 | 同序号的新 Pod 是下一代,在每个库的注册事务里把上一代退休,不用人工 |
| 结局未知 | 重发同一请求:注册事务在锁内先查收据,`boot_seq` CAS 挡住陈旧请求,同一请求最多落地一次 |

**`route_meta` 的两层意思**:这张表的 `writable` 同时是闸门开关和路由写者开关,是同一列,不是两个开关。

- 闸门:`writer_slot` + `route_meta.writer_epoch` + `writable`,每个逻辑库一份,事务进入时核。`Catalog.Freeze` / `FreezeWriters` 改它。
- `requireRouteWritable`(data_service 的 `RegisterHome`、建角初始提交)只是把同一列翻译成 `ErrRouteNotWritable`:经闸门的池在 BEGIN 就回 `ErrWriterFrozen` 了,走不到这条读;它只在不经闸门的池(测试)上起作用。server 层两种都回 `Unavailable`。
- `route_tool freeze` / `unfreeze` 是 `Catalog.Freeze` / `Release`,走带票据的排空流程。目录库的路由写者就是目录库的全部写者,所以冻结路由等于冻结目录库的闸门,没有更细的开关。
- 别的逻辑库的 `route_meta` 只有闸门的意思,表名不改(`RouteMeta` proto 和 Java 都按这个名字)。

**搬库用的冻结接口**(批 M1):`Catalog.FreezeWriters(ctx, runID)`、`Catalog.ReleaseWriters(ctx, runID)`。和排空的 `Catalog.Freeze` 不同,这里写者不退休,身份和 boot 授权都不变,解冻之后接着写。锁序同排空:全部 ACTIVE 写者的全部 slot → meta。同 `runID` 重放幂等,排空 run 开着时拒绝。

单集群部署行为不变,只是闸门表换了位置。

## 3. 角色护栏

### 3.1 要保留的语义

今天靠所有服务同事务锁 `account_role`(P 锁)得到两条保证,必须原样保留:

- **互斥**:过户、删角和服务的资产写入互斥。「票先赢则冻结拒绝,冻结先赢则新参与者拒绝」。
- **原身份**:会话的 `(account, owner_revision)` 必须等于当前归属,修订号只增不减,旧主不能写。

### 3.2 版本化的护栏状态

目录是唯一权威。`account_role` 加两列:

- `fence_version BIGINT UNSIGNED NOT NULL DEFAULT 1`:每次改 `account`、`owner_revision`、`trade_listing_id`、`prepare_token` 的事务都加 1。
- `prepare_token BIGINT UNSIGNED NOT NULL DEFAULT 0`:**准备令牌**,全部参与者投票期间写。过户是 listing id,删角是 `RemovalToken(player) = 1<<63 | player_id`(发号器只发 63 位,不会撞)。

`trade_listing_id` 是**最终冻结令牌**,全部参与者通过之后才写,值是 listing id。两列不会同时非零,墓碑不带令牌,读到别的组合按原件损坏拒绝。删角不写最终令牌,全通过之后直接进墓碑事务。

护栏状态 `RoleFenceState{player_id, account, owner_revision, freeze_token, freeze_final, version, home_zone}`。`freeze_token` 在 `trade_listing_id` 非 0 时取它,否则取 `prepare_token`;`freeze_final = trade_listing_id != 0`。

投票可能被撤销,所以两种令牌的读者不一样:

| 判定 | 看什么 | 理由 |
|---|---|---|
| `RegisterRoleAdmission`、`Lookup`、EnterGame、scene_manager | 只看 `trade_listing_id`,`Lookup` 不回准备令牌 | 投票期间玩家照常进场,论证见 §3.5 |
| 建角重放、`Repair`、`Remove`、新的 `Begin`、还没有收据的 `Cancel` | 两个都看,有令牌就拒绝 | 投票期间不能改身份,也不能开第二轮 |
| 参与者的业务写入 | `freeze_token != 0` 就拒绝,不分是否 final | 投票期间也要拦,否则 Prepare 读完挂起之后还能新增 |
| chat | 只看 `freeze_final` | 不写资产,不是参与者,不替投票拦写入 |
| 不可逆的判定(退款) | 只认 final,`freeze_token != 0 && !freeze_final` 回可重试 | 撤销了角色就回来了,不能按冻结下结论,清单见 §3.5 |

每个参与者的逻辑库有一张副本表:

```sql
CREATE TABLE role_fence (
  player_id      BIGINT UNSIGNED NOT NULL,
  account        VARBINARY(191)  NOT NULL,  -- '' = 已删除
  owner_revision BIGINT UNSIGNED NOT NULL,
  freeze_token   BIGINT UNSIGNED NOT NULL,  -- 0 = 未冻结
  freeze_final   TINYINT(1)      NOT NULL,  -- 1 = 最终冻结,0 且令牌非 0 = 还在投票
  version        BIGINT UNSIGNED NOT NULL,
  home_zone      INT UNSIGNED    NOT NULL,  -- 原始区,不解析
  updated_ms     BIGINT UNSIGNED NOT NULL,
  PRIMARY KEY (player_id) /*T![clustered_index] NONCLUSTERED */
) ENGINE=InnoDB /*T! SHARD_ROW_ID_BITS=4 PRE_SPLIT_REGIONS=4 */
```

TiDB 上建表之后,`rolefence.EnsureSchema` 还会给这张表设 `merge_option=deny`,并把行数据和主键索引各切成 16 段(2026-12-10 起;原因和切法见 §8.4 第 3 条的「再更正」)。MySQL 上不做。

**唯一的合并规则:版本大的赢。** 所有写入(冻结、解冻、过户推送、自愈)都是「`version` 更大才覆盖」。这样推送乱序、重复、丢失都没有影响,不需要 ABA 判断。

### 3.3 `shared/rolefence`

```go
type Fence struct { PlayerID uint64; Account string; OwnerRevision, FreezeToken uint64; FreezeFinal bool; Version uint64; HomeZone uint32 }

var ErrMissing = errors.New(...)                  // 副本行不存在
func Lock(ctx, tx, player uint64) (Fence, error)  // SELECT ... FOR UPDATE,取代所有 account_role FOR UPDATE
func Read(ctx, db, player uint64) (Fence, error)  // 不加锁,只给事务外的预检用,提交点仍然要 Lock
func Apply(ctx, execer, state *pb.RoleFenceState) (applied bool, err error) // 版本大才写
type Expect struct { PlayerID uint64; Account string; OwnerRevision, AllowToken uint64; Reject error }
func Check(fence Fence, lockErr error, expect Expect) error // nil 放行;*StaleError 该自愈;其余是拒绝或 SQL 错误
func LockAll(ctx, tx, expects ...Expect) (map[uint64]Fence, error) // 按 player_id 升序 Lock + Check,要自愈的一次收齐
type StateReader interface { GetRoleFenceState(ctx, player) (*pb.RoleFenceState, error) } // data_service RPC
func NewDirectoryReader(rpc, caller, secret string) (StateReader, error) // 签名见 §3.6
type AdmissionVerifier interface { VerifyRoleAdmission(ctx, admission) (bool, error) } // §3.7
func NewAdmissionVerifier(rpc, caller, secret string) (AdmissionVerifier, error) // 调用方和密钥同 NewDirectoryReader
type Guard struct { ... }                         // 持 *sql.DB、StateReader
func NewGuard(db, reader) *Guard
func (g *Guard) Heal(ctx, players ...uint64) error // 读权威状态并 Apply
func (g *Guard) RunTx(ctx, action func() error) error
func RemovalToken(player uint64) uint64
const DDL; func EnsureSchema(ctx, db) error; func VerifySchema(ctx, db) error // 迁移入口建表并校验;启动只读校验
```

- `RunTx`:`action` 返回 `*StaleError{Players}`(副本缺行、冻结、或会话修订号大于副本修订号)时,事务已回滚,调 `Heal` 后重试一次。第二次还不过就是真实拒绝,回各服务原来的拒绝错误(`Expect.Reject`)。
- **事务里不调 RPC。** 所有 RPC 都在 `RunTx` 的重试间隙。
- 一个事务锁多名角色时用 `LockAll`:要自愈的角色一次收齐,否则第二名角色的自愈会被 `RunTx` 当成真实拒绝。`Expect.OwnerRevision` 为 0 表示没有原身份(对端、目标),只判冻结和删除。`Expect.AllowToken` 是这笔业务自己持有的令牌(trade 的人民币寄售)。
- 目录说角色不存在(`found=false`)时不写副本,原样交给调用方:`Heal` 回 `*RoleNotFoundError{Players}`(`errors.Is(err, ErrRoleNotFound)`),其余角色照常写好。好友的对端不存在按原逻辑跳过,其余拒绝。
- **自愈读不到目录不是故障**。`RunTx` 回 `ErrUnavailable` 时事务已回滚,这一笔确定没写。回故障 tip 或 `Unavailable` 的话排空证明被打成 Hold(§3.6),所以各服务映射成非故障的「稍后重试」:guild `ErrWriteConflict`,player_inbox `kPlayerInboxStaleOwner`,trade `kTradeOrderStateConflict`(`ErrRoleNotFound` 回 `kTradeCounterpartyUnknown`),mail 和 friend `kFeatureUnavailable`,match 发起切磋 `kMatchChallengeExpired`。其余调用方没映射、照旧报故障的,`RunTx` 置的观察位由拦截器兜底,改回可重试的 `Unavailable`,不 Hold:match 有 51 处 `Fenced`,逐处映射兜不全。这种情况客户端经路由服看到的是 `kServiceUnavailable`。
- 过户之后旧主的会话:副本修订号大于会话修订号,直接拒绝,不自愈。新主的会话:修订号小于会话的,自愈后通过。

**服务里的替换规则**:每处 `SELECT account,owner_revision,trade_listing_id FROM <schema>.account_role WHERE player_id=? FOR UPDATE` 改成 `rolefence.Lock`,判据不变。`LockRoleRoutes` 删除:路由只有 `home_zone`、`storage_id`,前者不变、后者不再由这些服务关心;`frozen_run_id` 删除(§7 说明)。要读 `home_zone` 的(组队)读 `Fence.HomeZone`。事务外的读(JoinQueue、组队查询)走 `GetRoleFenceState`,多一跳 data_service。

### 3.4 参与者接口

新 proto `proto/role_fence/role_fence.proto`,每个参与者的 gRPC 服务器注册同一个 service:

```proto
service RoleFenceParticipant {
  rpc PrepareRoleFreeze(PrepareRoleFreezeRequest) returns (PrepareRoleFreezeResponse);
  rpc ApplyRoleFence(ApplyRoleFenceRequest) returns (ApplyRoleFenceResponse);
  rpc PurgeRemovedRole(PurgeRemovedRoleRequest) returns (PurgeRemovedRoleResponse); // 2026-11-19 加,见下面「删角收尾清数据」
}
message PrepareRoleFreezeRequest  { RoleFenceState state = 1; common.base.ServiceCallAuth auth = 2; bool dry_run = 3; }
message PrepareRoleFreezeResponse { bool clean = 1; string blocker = 2; bool stale = 3; bool retry = 4; }
message ApplyRoleFenceRequest     { RoleFenceState state = 1; common.base.ServiceCallAuth auth = 2; }
message ApplyRoleFenceResponse    { bool retry = 1; }
```

- 鉴权:`ServiceCallAuth`,协调者密钥 `MMORPG_ROLE_FENCE_SECRET_COORDINATOR`,caller 是 `coordinator`。方法名由 `rolefence.Methods()` 给出。trade、mail、friend、player_inbox 的方法清单都是客户端白名单,不加这两个方法:协调者的调用不带会话,按内部调用放行,带会话的调用被白名单挡住。proto 包名是 `rolefence`,方法路径 `/rolefence.RoleFenceParticipant/...`。
- 这个 service 没有自己的节点类型(`ENodeType` 里没有对应值):六个参与者各自注册,协调者按 `RoleFence.Participants` 拨号。所以 protogen 不把它收进客户端路由表,也不收进 C++ 按节点类型的方法注册和 deadline 分发(`RPCServiceInfo.HasNodeType`)。客户端协议对不上节点类型时生成直接失败。
- `shared/rolefence.NewParticipantServer(db, pending, purge, secret)` 提供实现,服务只注入 `pending func(ctx, tx, state) (blocker string, err error)`、删角收尾的 `purge func(ctx, tx, player) (more bool, err error)`(2026-11-19 加,见 §3.5「删角收尾清数据」;2026-12-22 多回一个「还有没有剩」)和协调者密钥。friend 注入 `rolefence.NoPending`;本库没有要清的数据的注入 `rolefence.NoPurge`;两者没注入都算装配失败,不算没有挂起 / 没有要清的。
- `PrepareRoleFreeze` 在一个事务里:`Apply`;副本版本更大回 `stale=true`;再 `FOR UPDATE` 读本库的挂起全集。有挂起就**回滚**(本库不冻结)回 `clean=false`。没有就提交。这和今天 `verify` 的判据逐条相同,只是拆到各服务。
- `dry_run=true` 不 `Apply`,不锁副本,只跑 `pending`,事务回滚。结论只用来挡住注定被拒的 Begin,提交点仍是真正的 Prepare。带最终令牌的状态不接受:最终令牌是全通过之后才写的。
- `blocker` 是低基数枚举字符串,进指标 label,不含玩家信息。
- 查询失败或未知状态一律不通过,和今天相同。确定性的结论用 `blocker` 回,不能回失败,否则协调者按不可达处理、令牌留着等重放,而重放还是同样的结果:trade 名下未终局合同超过 256 条回 `too_many_contracts`。
- **内部失败带内回**。SQL 失败、超时、取消回 `retry=true`,协调者按不可达处理。两个方法幂等、有版本保护,没有结局未知,而回 `Unavailable` 的话 `PublicationAdmission` 按结局未知算,要 Hold(§3.6)。gRPC 错误只留给鉴权失败和非法参数。

各服务的挂起全集(从 `account_role_asset_guard.go`、`account_role_guild_guard.go` 原样搬):

| 参与者 | 挂起条件 |
|---|---|
| guild | 只对过户:`guild_player_state`、`guild_member` 还在帮(`requireGuildExit`,旧的删角就不要求离帮)。过户和删角都判:`guild_asset_op` 未终态;`guild_trial_reward_owed`;`guild_trial_launch_role`;`guild_trial_lobby_slot`;`guild_war_credit_owed`(帮战待入账行,2026-11-26 加,[帮战入账分流](../planning/guild-play-v2-implementation-plan.md)) |
| trade | `trade_commerce` 未终态(两条例外:本 listing 的 `rmb_freezing`、绑定在前任主人身份上的官方合同,后一条 2026-12-04 加,见 [jubaozhai-market.md](jubaozhai-market.md) §15.7.2;等退款的官方合同 `official_refund` 2026-12-07 起记 Cancelled 终局,本来就不在未终态里,见 [jubaozhai-market.md](jubaozhai-market.md) §15.7.4);`trade_asset_op` 未终态 |
| mail | `mail_asset_op` 未终态 |
| match | `match_authority_ticket` 占用;`match_battle_settlement_source` 在途的个人结算(`dispatch_state=1`,只挡过户,删角放行,2026-12-07,[account-deletion.md](account-deletion.md) §6.2);`team_membership`;`team_invite_index`、`team_application_index` 未过期;`team_launch_role`;`match_spectator`;`match_challenge_invitation`;`match_role_occupancy` 未到期(§4) |
| player_inbox | `player_inbox_item` 未终态 |
| data_service(流水库,进程内) | `gm_recall_op` 的 `PLANNED`、`PENDING`。不在 `rolefence.Participants` 里:那张表是要配地址的远端服务,这个参与者由 `Coordinator.AddLocalParticipant` 接上,接不上就不装配协调者(2026-11-01,[回收方案](./exploit_loss_prevention_zh.md)) |
| friend | 无,只冻结 |

chat 不是参与者:它不写资产,沿用 TTL 校验,校验改成调 `GetRoleFenceState`,只拒绝最终冻结。配置 `DataServiceRpc` 必填,运行角色没有全局库权限。

两处判据随拆库变了,不是原样搬:

- **player_inbox 的入场登记**:`FetchItems`、`AckItems` 在事务外调 `VerifyRoleAdmission`,事务内只比修订号。不再和 `CloseRoleAdmissions` 串行,校验之后世代可能刚好关闭。不影响资产:归属变更先要冻结副本,事务在副本行锁上被拒;scene 关闭世代前已结束自己的实体和回调,迟到的 Fetch 只多记一次投递,迟到的 Ack 报的是它已落盘的结局。这两个方法要写库,所以校验放在事务之前,读路径可以放在读之后。身份核不过(冻结、归属或登记变了)和目录读不到都回非故障 tip `kPlayerInboxStaleOwner`,`fence` 留空,scene 走退避重试。这两种情况要么没开事务,要么事务已回滚,没有结局未知,回故障 tip 会把排空证明打成 Hold。真正的存储故障还是 `kPlayerInboxStoreUnavailable`。没有加新 tip:scene 对非 0 tip 都是退避重试,不看具体的码,而加码要跑导表器、动客户端仓。
- **trade 的官方退款**:`official_refund` 不可逆,副本冻结或修订落后时先自愈,第二遍才按它判。副本可能是旧的,不能凭旧副本退款;自愈之后还是准备令牌也不判,回可重试,见 §3.5。

**player_inbox 的提醒簿记不过护栏**:`ClearNotifyDue`、`DeferNotifyDue` 是一条按 `next_seq` 比较的 `UPDATE`,不锁副本。`notify_due_ms` 只决定补发循环什么时候再提醒一次,不碰条目和资产,条目的消费都在持护栏的事务里。过护栏的话,条目终结之后角色被冻结(挂寄售),这一行就永远清不掉:每轮补发回 `ErrOriginalRole` 打成 Hold,还占着扫描名额。一条语句只锁流行,和入箱的锁序(副本 → 流行)成不了环。写失败(非冻结)照旧 Hold,提醒本身发 Kafka 失败也照旧。

**player_inbox 的运维写入**:GM 处罚(`GmSanctionPlayer`)、作废(`VoidItem`)撞上角色冻结或目录读不到,和消费面一样回非故障的 `kPlayerInboxStaleOwner`,同一 `request_id` 重试幂等。

**mail 读帮会**:帮会文本邮件的可见性原来跨库读 `mmorpg_guild.guild_member`,这里漏列了。改成事务外调 guild 的 `GetPlayerGuild`(配置 `GuildRpc`,单次 300ms)。读失败按没有帮算:这类邮件不带资产,只是这一次看不到,不能让帮会服务抖动拖垮邮箱。失败记错误日志和 `mail_guild_lookup_failures_total`。

### 3.5 协调者(data_service)

新增状态 `ACCOUNT_ROLE_TRADE_STATE_PREPARING`,排在现有枚举之后。目录事务不再跨库读,也不再锁账号 guard(§5 之后 guard 在别的分片)。

**Begin**:

0. 试探,新建时才做,无事务:读不到收据、读到角色归属相符且没有令牌,才并行调所有参与者 `PrepareRoleFreeze(dry_run=true)`,上限 0.8 秒。有挂起回 `ErrConflict`,问不齐回 `ErrRetryLater`,目录一个字都不写。注定被拒的 Begin 写了令牌就要让全部参与者拦这名玩家的业务写入,而 trade 的对账循环会一直重放它,玩家每 10 秒被打断一次。
1. 目录事务(玩家所在分片):插入或读收据。已有且摘要相同:`PREPARING` 走第 2 步,其余按今天重放。新建:P 锁,核归属、两个令牌都空,写 `prepare_token=L`、`fence_version+1`、收据 `PREPARING`。`trade_listing_id` 不动。
2. 无事务:并行调所有参与者 `PrepareRoleFreeze(state)`,有限时。
3. 结果:
   - **有不通过**:目录事务清令牌、`fence_version+1`、删收据(与今天被拒的 Begin 一样不留痕),尽力推 `ApplyRoleFence`,回 `ErrConflict`。
   - **有不可达或 stale**:不改状态,回 `ErrRetryLater`。令牌留着,调用方用同一 listing 重试;trade 的对账循环本来就重放 Begin。第 1 步已提交,结局已知,不回 `ErrUnavailable`:那是结局未知,会打成 Hold(§3.6)。收据超过 `rolePrepareDeadline`(30 秒)还是这样就撤销,和「有不通过」一样清令牌、删收据、推送,回 `ErrRetryLater`:原因是问不齐,下一次从试探重来,不再写令牌。
   - **全通过**:目录事务写 `trade_listing_id=L`、`prepare_token=0`、`fence_version+1`、收据 `FREEZING`,按 P 锁 `snapshotRoleTradeHolders`,提交后推 `ApplyRoleFence`,再 `fenceDeadTradeHolders`,回收据。holder 全集不合规(登记属于旧修订、超上限)要到这一步才判,回 `ErrConflict` 时按「有不通过」撤销,否则令牌清不掉。

第 3 步的两个目录事务都核版本等于第 1 步的版本:版本变了说明又开始了一轮,这一轮的结论不算数,事务回滚,回 `ErrRetryLater`。离开 `PREPARING` 的(别的重放做完了,或取消赢了)只重放收据。

**没人重放的 `PREPARING`**:调用方挂了或合同走了别的路,令牌会一直拦业务写入。沿用删角收尾的后台循环(每分钟一轮,每轮 64 行,走 RELAY 门禁,排空前停),`AbortStalePreparing` 撤销超过 `rolePrepareDeadline` 的收据。收据表只增不减,`account_role_trade` 加索引 `(state, created_ms)`。撤销总是安全的:只放开限制,不需要协调者;版本加 1,在途的 Prepare 作废;多副本同时跑靠收据行锁串行。

**trade 的处理**:`rmb_freezing` 收到 `ErrConflict` 标成 `role_conflict`,复用 `tickRoleConflictBackoff`(5 分钟)。合同的 `ExpiresMs`(创建后 15 分钟)到期就走取消,这时还没进商城,不牵涉任何人的钱;取消回 `ErrConflict` 同样分钟级复查。`ErrRetryLater`、`ErrUnavailable` 还是 10 秒。

**Cancel**:`PREPARING` 与 `FREEZING` 同路径,区别只是令牌在哪一列,终态提交后推 `ApplyRoleFence`。判死之前先普通读 holder,没有未排空的就跳过判死,所以 Cancel 不依赖存档库:`PREPARING` 没有 holder,一定不碰存档库。这一读过期了也没事,漏判一次只是持有者接着等 ACK。**Confirm**:不变,证明读见 §6;还在 `PREPARING` 回 `ErrRetryLater`。**Transfer**:见 §5.4,提交后推 `ApplyRoleFence`。

**锁序**:Begin、Cancel、Confirm 都是 listing 行 → 角色行 → 入场登记 → holder。Cancel 的墓碑候选先插入 listing 行,和 Begin 走同一个顺序;先锁角色行再插入的话,不再有账号 guard 串行,两边会成环。后面任何拒绝都回滚,不留墓碑。

**Remove**(`RemoveAccountRoles`):同样两阶段,准备令牌是 `RemovalToken`。第 1 步写 `prepare_token` 和小表 `account_role_removal(player_id, account, owner_revision, started_ms)`;全通过后才进墓碑事务:持角色行锁再核一次登记全部关闭,墓碑、清令牌、删小表、推送。投票期间有实例进场就放弃,和有不通过一样清令牌,回 `ErrConflict`。问不齐回 `ErrRetryLater`,令牌留着。data_service 后台把超过 5 分钟的 `account_role_removal` 行按同一流程继续或放弃(每分钟一轮,每轮 64 行,走 RELAY 门禁,排空前停)。多名角色逐个走,不再是一个事务:中途失败时前面的已经删了,原请求重放幂等。全程只在玩家分片上开事务,不碰账号 guard;墓碑提交之后删账号分片的 ref,失败无害,见 §5.2。删角不试探:没有重放循环,不会反复打断玩家。

**删角收尾清数据**(2026-11-19,[账号注销](account-deletion.md) §6,未编译):墓碑之后的收尾(`settleRemovedRole`)在释放名字与删小表之间加一步:删这名玩家在落点存档库的全部 `player_store` 行,再并行调六个参与者的 `PurgeRemovedRole`(`shared/rolefence`:请求必须是墓碑;一个事务里按版本合并进副本、锁副本复核是墓碑,再调服务注入的 `PurgeFunc`)。墓碑之后各副本拒绝一切业务写入,入场登记也进不来,所以清数据不用两阶段;任何一步没清完小表留着,后台 `ResumeRemovals` 整组重来,每一步都可重复。`NewParticipantServer` 多一个 purge 参数,没有要清的数据的注入 `rolefence.NoPurge`(流水库的回收审计)。收尾预算由 1 秒放到 4 秒。

2026-12-22 修订(未编译):`PurgeRemovedRole` 改成一批一个事务。原来一轮清理是一个事务,2 秒清不完就整个回滚,数据多的角色永远清不完。现在 `PurgeFunc` 每次只清有限的几行、回还有没有剩,框架提交之后接着下一批,清过的不重来。一批多大、哪些改动必须在同一个事务里、为什么不加长超时,见 [账号注销](account-deletion.md) §6.1。

2026-11-20 补(未编译):`PurgeFunc` 要在提交之后做的非数据库副作用(缓存失效、摘榜、推送)用 `rolefence.OnCommit(ctx, fn)` 登记,`PurgeRemovedRole` 在清理事务提交成功之后按登记顺序跑(回滚不跑,ctx 与调用方取消脱钩,3 秒预算),失败只记日志;在别处调回错误。`PendingFunc` 能用 `rolefence.Probing(ctx)` 分清试探(dry_run)与真正的冻结,只给「要玩家自己先处理、执行时由收尾代为处理」的挂起用,目前只有 guild 的帮主([账号注销](account-deletion.md) §6.3)。参与者晚于节点注册才装配的服务用 `rolefence.ValidateCoordinatorSecret` 在注册前先核密钥。

**装配**:协调者在 `go/data_service/internal/rolefencecoord`,配置 `RoleFence.Participants`(`{Name, Endpoints 或 Etcd}`),必须逐个对上 `rolefence.Participants` 这六个。缺配置或缺密钥时不装配,`Begin`、`Transfer`、`Remove` 回 `ErrRetryLater`,不能跳过参与者;`Cancel` 不拒绝,它只放开限制,推送丢了也会自愈。Prepare 一轮上限 1.5 秒,试探 0.8 秒。Push 异步发,不等结果,上限 2 秒。`home_zone` 取自 `account_role.role_proto`,建角时已核等于路由的 `home_zone`。

**解冻丢推送不要紧**:副本还是冻结态,下一次访问 `RunTx` 自愈。**冻结丢推送也不要紧**:Prepare 没成功,Begin 就过不去。**转最终令牌的推送丢了也不要紧**:令牌不变,业务写入照样拒绝;认 final 的判定都先自愈。

**安全性论证**(评审时逐条核):

- 过户提交前,所有参与者的副本都已是冻结态,且冻结事务读到了之前提交的全部挂起。冻结之后的业务事务在 `Lock` 上被拒。这和同事务 P 锁等价,串行点从一行目录行变成每个服务各一行副本。
- 副本只会被版本更大的状态解冻。版本更大的解冻状态只有目录在终态事务或撤销事务里才产生。
- 延迟到达的旧 Prepare 版本小,`Apply` 不生效,回 `stale`。撤销之后才到、副本还没收到解冻的旧 Prepare 会把副本冻住,结论不算数(版本已变),下一次访问自愈。
- **准备期间放行入场不丢 holder**。`RegisterRoleAdmission` 持 P 锁看 `trade_listing_id`。转 `FREEZING` 的事务持同一把 P 锁,在写最终令牌的同一个事务里快照全部登记。所以每个 Register 要么排在它前面,进快照;要么排在它后面,读到最终令牌被拒。和「令牌写下之后才快照」相比,holder 全集一样完整,只是挡入场的时刻从投票开始挪到投票结束。投票期间进场的实例对参与者的业务写入同样被副本拦住,投票撤销之后才放开。
- **准备期间放行入场不会删掉在线角色**。删角没有 `FREEZING`,墓碑事务持同一把 P 锁核登记全部关闭,投票期间进场的实例让这笔删角放弃。墓碑之后修订号变了,旧世代登记不进来。
- `Lookup` 不回准备令牌只影响入场判定。改归属的操作都在自己的事务里锁角色行,看得到两个令牌。

**把冻结当最终结论的判定**(全仓核过,改这里要同步):

| 位置 | 结论 | 准备令牌时 |
|---|---|---|
| trade `Mall.accept` | 持久退款 | 回 `errRolePreparing`,不留合同,商城的待办下一轮再判。换主是最终结论,不等投票 |
| trade `RmbConsignments.deliver` | 持久退款 | 预检用 `Lookup`,只回最终令牌,走不到退款;事务里 `lockRoles` 拒绝,下一轮再判 |

核过不算的:trade `acceptBid`、`counterpartyDefect` 的退款和移出盘口只看换主,不看令牌;match `CommitBattleOutcome` 把 `ErrOriginalPlayer` 记成永久冲突,但 battle 只认回包里的决定,一直重放,不丢结果;match `repairCandidateRegions` 拒绝时什么都不做;player_inbox `EnqueueBattleSettlement` 冻结回 `Unavailable`;guild、mail、friend 的拒绝都不改状态。

### 3.6 目录 RPC

```proto
rpc GetRoleFenceState(GetRoleFenceStateRequest) returns (GetRoleFenceStateResponse) {}
message GetRoleFenceStateResponse { bool found = 1; RoleFenceState state = 2; bool retry = 3; }
```

强读玩家所在分片。鉴权:调用方密钥 `MMORPG_ROLE_FENCE_SECRET_<GUILD|TRADE|MAIL|MATCH|PLAYER_INBOX|FRIEND|CHAT>`。已删除的角色回 `found=true`、`account` 为空的状态,这样副本能自愈成墓碑;目录里没有回 `found=false`;读不到回 `retry=true`。

都带内回,不走 gRPC 错误:只读,没有结局未知,而读失败回 `Unavailable` 的话 `PublicationAdmission` 按结局未知算,要 Hold,Hold 不会自己清零。gRPC 错误只留给没装配、鉴权失败和调用方缺陷。`VerifyRoleAdmission`、`GetPlayerRoute` 同样。

没配密钥的调用方验不过,其余照常,不拒启。配了就必须互异,也不能和目录的其它调用方共用,否则只读调用方能冒充 login。

**排空证明按状态码判**(`serverbase.PublicationAdmission`,判定在 `publicationOutcomeUnknown`、`definiteRejection`)。这是安全边界:判成「确定」的请求不再挡排空,所以拿不准的都算未知。

| 结果 | 算 | 依据 |
|---|---|---|
| 带内业务拒绝 | 确定 | tip 表、服务私有码表 |
| 带内故障码、码表之外的码 | 未知,Hold | 同上 |
| `NotFound`、`InvalidArgument`、`FailedPrecondition`、`AlreadyExists`、`PermissionDenied`、`Unauthenticated`、`OutOfRange` | 确定 | 服务端明确没有写入,下面逐个核过 |
| `Aborted` | 确定 | 这次请求没有结局未知的写。目录的 `ErrNotCommitted`(§5.3)、`ErrRetryLater`(下面)、入口归属预检(`roleidentity.OwnershipInterceptor`,guild / match / trade 在用,只读)这一次判不了时回它。player_inbox 的好友赠礼入账(`EnqueueCosmeticGiftCredit`)在受赠方角色这一次核不过时也回它(2026-12-22)。handler 回它之前要能证明这一点 |
| `ResourceExhausted` | 确定 | 全仓只有目录的「账号角色数已满」回它,建角和过户都在提交点之前拒绝。账号在注销中(冷静期或执行中)名额按 0 算,同样回它(2026-11-19,[账号注销](account-deletion.md) §4.3)。别的 handler 不要拿它表示过载 |
| 闸门冻结(`errWriterFrozen`,内层拦截器确认这次请求没有结局未知的 SQL 才回它) | 确定 | 冻结的闸门上没有写入;之前提交成功的写结局已知 |
| 自愈读不到目录(`errNoWriteRetry`,同样由内层拦截器确认) | 确定 | 事务已回滚,见 §3.3。映射成非故障 tip 的不改写 |
| 其余 `Unavailable`、`DeadlineExceeded`、`Canceled`、`Internal`、`Unknown` | 未知,Hold | 提交可能已经成了 |
| `Unimplemented`、`DataLoss` | 未知,Hold | 没有逐个证明,拿不准 |
| 非 gRPC 错误(SQL、context) | 未知,Hold | handler 没下结论 |
| 包了一层的 gRPC 错误(`fmt.Errorf("...: %w", rpcErr)`、`errors.Join`) | 未知,Hold | 转发的是下游的结论,说不准这边写没写。只认错误本身就是 status |

**`ErrRetryLater`**(目录的结局已知、同参数重放,RPC 回 `Aborted`):投票问不齐、试探问不齐、这一轮结论作废、前面的角色已删后面的被拒、过户已提交但第 3 步没做完、只读步骤失败、协调者没装配。这次调用可能什么都没写,也可能已经提交过东西,所以它不等于「没提交」。两个码共用 `Aborted`,客户端按方法解读:只有 `CreateAccountRole` 的 `Aborted` 转成 `ErrNotCommitted`,login 凭它释放名字;别的方法都转成 `ErrRetryLater`,调用方只能重放,不可逆的判定要走自己的串行点(退款走 `Cancel`,§5.4)。错误链上有 `ErrUnavailable`,只认识后者的调用方照旧重试。写的步骤失败不用它:提交可能已经成了,照旧回 `Unavailable`、Hold。

**全仓核对结论**(2026-10-31,data_service、trade、guild、friend、chat、match、player_inbox、mail、rank,这些是挂发布准入的全部服务)。问题是有没有 handler 在事务已提交或结局未知时回上面判成确定的码:

- **拦截器和入口校验**:会话、鉴权、身份(在线域共用的入口准入 `roleidentity.EntryInterceptor`,guild、match、trade 的入口归属预检 `roleidentity.OwnershipInterceptor`,`domainhost.Guard`,`RoleFenceParticipant.admit`,mail、rank 的 `caller`)都在 handler 写之前,一个字都没写。入口准入只回 `PermissionDenied` / `Unauthenticated`。归属预检(2026-11-12 起三个服务共用一份,[gate 在线身份](gate-online-identity.md) §9.3)只有角色确实不归这份原身份才回 `PermissionDenied`,闸门冻结、目录读不到、库故障回 `Aborted` 让客户端重试:serverbase 不改写 `Aborted`,回 `Unavailable` 又会被外层打成 Hold。预检只读本库的护栏副本;副本缺行、落后或冻结时读一次目录并把权威状态写回副本,这次写按版本合并、可重复,结局未知也不影响排空。friend 入口 2026-11-06 起不再预检([gate 在线身份](gate-online-identity.md) §9.3):角色变了、目录读不到由业务事务带内回 `ErrRoleNotVerified`,闸门冻结由业务链里的 serverbase 改写成确定没写的可重试状态。
- **friend、chat、trade、mail、rank**:业务结论全部带内回,gRPC 错误只有上一条那些,加 trade `SeedListing` 在入口拒绝。
- **guild**:`PermissionDenied` 都在写之前(`clientWrite`、`activityPrelude`、`economyCaller`)。`ListAppliedAssetOpsSince` 只读。转发的下游错误是包了一层的,算未知。调 match 的结果全部映射成带内结论。
- **player_inbox**:`FailedPrecondition`(`ErrBattleSettlementOriginal`)出在 `validateBattleOriginal` 或玩家事务里,事务回滚;同局内容冲突时读到已有条目,没有写。`Aborted` 只有好友赠礼入账在用(2026-12-22):受赠方冻结(`ErrOriginalRole`)出在事务之前或已回滚的事务里,目录读不到(`rolefence.ErrUnavailable`)时事务也已回滚。受赠方挂着寄售、在过户、在删角时平时就会走到,回 `Unavailable` 会让这个副本一直 Hold([资产接缝](fair-monetization-v2-asset-seams.md) §7.12)。
- **match**:`CommitBattleOutcome` 的 `FailedPrecondition`(`ErrBattleOutcomeOriginal`)都在 `tx.Commit` 之前,提交失败回的是 `Unavailable`。`CancelActivityBattle` 的 `FailedPrecondition`(`ErrDirectConflict`)同样在提交之前。原样转发下游错误的只有 `RequestBattleTicket`(`authorizeBattleTicketOnce` 只读)和结算回执查询(`LookupBattleSettlement` 只读,本地的 `UPDATE` 排在它成功之后),转发时本地都没有写。观战和整队开局的下游错误都映射成带内结论。
- **data_service**:`RegisterPlayerZone` 的 `AlreadyExists` 在事务里读到别的 home_zone,回滚。`GetPlayerHomeZone`、`LookupAccountRole` 的 `NotFound` 只读。`RegisterRoleAdmission`、`CloseRoleAdmissions`、`AckRoleTradeDrain`、`RepairAccountRole`、`CancelAccountRoleTrade`、`TransferAccountRole` 的 `ErrConflict`、`ErrMissing` 都在单个事务里,回滚。`Begin` 撤销之后回 `ErrConflict`:写过令牌又清了,结局已知。判死抬代次、记排空是只增的事实,不是这笔请求要的结局,`Confirm`、`Cancel` 判死之后才回拒绝时,收据没动,调用方看到的结论还是对的。

**核对时改的 handler**(都是写了东西还回确定性的码,不改的话是假证据):

| 位置 | 原来 | 现在 |
|---|---|---|
| `RemoveAccountRoles` | 前面的角色已经写了墓碑,后面的被拒回 `ErrConflict` | 不是第一名角色时回 `ErrRetryLater`,调用方重放。第一名就被拒照旧 |
| `BeginAccountRoleTrade` | FREEZING 提交之后判死回哨兵,原样变成确定性的码 | 这次调用提交过 FREEZING 时回 `ErrRetryLater`,重放拿收据 |
| `fenceDeadTradeHolders` | 抬过代次之后记 holder 回哨兵 | `ErrRetryLater` |
| `ReservePlayerName` | 撤销名字行失败还回 `ReserveConflict`(`FailedPrecondition`),login 当成确定没写 | 回错误,走结局未知,日志照记,由运维释放 |

**还会 Hold 的确定性拒绝**(保守方向,不影响安全,要放开先按上面的办法核):

- 只读 RPC 失败回 `Unavailable`、`Canceled`,比如 `GetPlayerHomeZone`、`BatchGetPlayerHomeZone`;好友、邮箱这类读路径库故障回故障 tip。
- handler 用裸错误回的确定性拒绝,比如 match 的地域探测(`errors.New("player session is stale")`);`RegisterPlayerZone` 的非法参数刻意回 `Unavailable`。
- 目录写事务的语句失败、`BEGIN` 失败:事务其实没提交,这里不区分,回 `Unavailable`。
- trade 回报商城失败(幂等,新 boot 会重报);收据 ACK 依赖失败;trade 读登录态、读目录身份失败回故障 tip。
- player_inbox `EnqueueBattleSettlement` 撞上角色冻结回 `Unavailable`(目录读不到由 §3.3 的拦截器兜底)。
- chat 的身份校验读不到目录回故障 tip(`readActor`,只读)。
- match 后台(`HoldRelay`、outbox)撞 `rolefence.ErrUnavailable`:这里只放过闸门冻结,§3.3 的观察位只管 RPC 路径。

新 handler 回判成确定的码之前,要保证调用方不会把它当成「没写」做不可逆的判定;提交之后的失败用 `notRejection` 改成 `ErrRetryLater`,结局未知的不改。

### 3.7 入场登记校验

`account_role_admission` 在目录里,只有 data_service 连。match 的 `ReadTeamAdmission`(scene 读队伍)原来同事务读它,现在走目录 RPC,鉴权同 §3.6:

```proto
rpc VerifyRoleAdmission(VerifyRoleAdmissionRequest) returns (VerifyRoleAdmissionResponse) {}
message VerifyRoleAdmissionRequest  { common.base.RoleAdmissionIdentity admission = 1; common.base.ServiceCallAuth auth = 2; }
message VerifyRoleAdmissionResponse { bool valid = 1; bool retry = 2; }
```

- **防什么**:过期的入场原件读到这名角色的队伍。旧主的会话由同事务锁副本拒绝;这里挡的是同一修订下已关闭、或被新世代顶掉的世代。
- **窗口多大**:世代和关闭水位只增不减,而 scene 登记成功之后才会来读。所以校验放在读事务**之后**:读之后还有效,就说明读的那一刻也有效。读事务提交到 scene 收到回复之间登记照样能关,这一段原来也有(原来的行锁在提交时也放了),靠 scene 回调再比 `RoleAdmissionSystem::ConfirmedIdentity` 兜住。窗口和原同事务校验相同。
- **为什么不在副本里记最大已关闭世代**:这条路径只读,放在读之后已经和同事务一样严。关闭世代也不是护栏状态,不带 `fence_version`,推送丢了没法自愈,加了只多一份会落后的数据。
- **写路径不同**:player_inbox 的 `FetchItems`、`AckItems` 要写库,校验只能放在事务之前,见 §3.4。
- 目录读不到回 `retry=true`,不放行。match 的 `ReadMembership` 同样带内:登记失效、角色冻结、目录读不到都回 `ReadTeamMembershipResponse.retry=true`,回包照样签名,队伍字段是空的。scene 验过签之后这一轮不更新队伍,和调用失败一样;不能把空字段当成没有队伍。投票期间也回它:投票能通过说明这名角色没有队伍(`team_membership` 是挂起),不缺什么。

## 4. 公会历练与匹配互斥

今天 guild 跨库读 match 的票和 launch,match 跨库读 guild 的 launch 和大厅,靠同一把 P 锁串行。护栏分开之后 P 不再串行它们,要换成单一仲裁:**match 是战斗入口占用的唯一权威**(历练本来就要经 match 开局)。

match 库新表 `match_role_occupancy(player_id PK, owner_kind, owner_id, account, owner_revision, expires_ms)`,索引 `owner_kind,owner_id,player_id`。

新 RPC(guild 调 match,`ServiceCallAuth`,caller 是 `guild`,密钥 `MMORPG_MATCH_INTERNAL_SECRET_GUILD`,和取消共用这一把):

- `AcquireTrialOccupancy(owner_id, roster, ttl_ms)`:一个事务里按 player_id 升序 `rolefence.LockAll`,核票空闲、无 team launch、占用空闲或同一 owner,写占用。全成或全不成。同 owner 重放幂等,只延长不缩短。roster 里修订号为 0 的角色从本库副本捕获身份:没有冻结的副本行不会落后于目录,过户、删角之前全部参与者都先冻结了。
- `ReleaseTrialOccupancy(owner_id, player_ids)`:只删 owner 相同的行。幂等。
- `GetBattleCompletion(battle_id)`:取代 guild 对 `match_battle_completion` 的跨库读。
- `StartActivityBattle` 加 `auth`,guild 签名。验签在参数校验之后、任何 SQL 之前,失败回 `INTERNAL`。持久化的意图正文不含 `auth`:每次重试的时间戳不同,正文要逐字节相等。

三个新 RPC 的结论都在响应的 `reject` 里(`OCCUPIED`、`ROLE`、`DENIED`、`RETRY`),不回 gRPC 错误:写入失败回 `Unavailable` 的话 `PublicationAdmission` 按结局未知算,要 Hold(§3.6)。Release、GetBattleCompletion 进 relay 方法清单,写者排空之后还能放开、能结算;Acquire 只在源写者上走。

规则:

- guild 在建房、同意、首次 Prepare 的事务之前 Acquire,房间没建成就 Release。Release 的 `defer` 挂在 Acquire 之前:Acquire 超时时 match 可能已经写了占用,不放的话这批人要等到租约到期;确定拒绝时放开是空操作。`requireTrialEntryFree` 里读 match 的两条删除,读 guild 自己的留着。本库能答的(冷却、别的大厅占着)先答,不走到 match。match 拒绝回 `ErrWriteConflict`;没问到结论回 `ErrTrialMatchUnavailable`,logic 回「服务繁忙」。已有 launch 原件的 Prepare 重放不再 Acquire:Start 可能已经写了票,这时 match 一定拒绝。
- **占用有租约**,过期视为空闲。不单独起续租循环:建房租到邀请截止 + 30 秒,同意时按邀请时长再续,Prepare 续 30 秒盖住开战窗口,开局提交时 match 延到战斗期限 + `WorkLeaseMs`。guild 停摆时续不了租,也发不了 Start,到期不会造成重复占用。
- **match 的 `StartActivityBattle` 是提交点**:按 `LaunchRequestId` 核占用未到期、由这个 owner 持有、roster 身份逐项相等,名单两个方向都相等,然后写 match 自己的票。租约丢了就拒绝,guild 按开局失败收尾。提交点之后接着成局时(`matchEntryOriginal.admitted`)不再要求占用还在:全员票已写,Acquire 见到票就拒绝。
- **占用行开局之后不删,也不转成票**。票终局到 guild 结算之间,原判据靠 launch 未终结拒绝新入场,这一段由这一行接着拒。行留到 guild 释放(结算、毒消息、取消终局、大厅结束)或到期。Release 丢了不要紧,有租约。经 `withSQLLobby` 的事务只要看到大厅已结束就补一次 Release,不只是这一次结束的:同意之前的续租可能排在别人结束大厅之后,又把占用写回去。Release 幂等,只删这个 owner 的行。
- match 自己入场(`requireEntryOriginalsTx`)读 `match_role_occupancy` 代替跨库读 guild。`requireOriginalActivityTx` 对 guild 原件的逐项核对换成:请求由 guild 密钥签名,加上占用行的 roster 核对。
- 没配 `MatchRpc` 时历练本来就不开放:建房、开局回 `ErrTrialMatchUnavailable`,巡检器没有 SQL 终局兜底,只靠 Kafka。

### 4.1 判据对照

原来能拒的情况,现在要么在 match 的占用行上拒,要么在 guild 自己的事务里拒。

| 原判据 | 原来在哪 | 现在在哪 |
|---|---|---|
| 角色有未释放的票 | guild `requireTrialEntryFree` 跨库读 `match_authority_ticket` | match `AcquireTrialOccupancy`,语句原样。调用点仍是建房、同意、首次 Prepare |
| 角色有未终结的整队开战 | guild `requireTrialEntryFree` 跨库读 `team_launch_role` | 同上(2026-12-22:只看成员行自己的状态,见 §8.7「按人读历史表,只读没终结的」) |
| 角色有未终结的历练 launch,或别的大厅占着 | guild `requireTrialEntryFree` | 不变,留在 guild 事务 |
| 大厅之外的入场(排队、整队、切磋):历练 launch 未终结 | match `requireEntryOriginalsTx` 跨库读 `guild_trial_launch_role` | match 读未到期的占用行 |
| 大厅之外的入场:大厅未结束 | match `requireTrialLobbyEntryTx` 跨库读 `guild_trial_lobby_slot` | 同上 |
| 活动开局:launch 原件身份等于票 | match 跨库读 `guild_trial_launch_role` | 占用行 owner 等于请求,`account`、`owner_revision` 相等 |
| 活动开局:缺大厅占位 | match 跨库读 `guild_trial_lobby_slot` | 占用行缺失即拒 |
| 活动开局:大厅 state=2、battle=0、全员同意、视图一致 | match `requireTrialLobbyEntryTx` | guild 的 Prepare 事务把关(`lockTrialLobbyForLaunch`、`lobby.State==2`、同意齐全),Start 只有 Prepare 成功才发,由签名担保 |
| 大厅行缺失 | 同上 | guild 的挂起判定和 `lobbyView` 拒,match 不再看 guild 的行 |
| 活动开局:launch state=1、battle=0 | match `requireOriginalActivityTx` | 取消墓碑(`current.Cancelled`)和 `FindDirect` 重放 |
| 活动开局:摘要、原件推导的请求等于收到的请求 | 同上 | guild 签名 |
| 活动开局:名单等于原件 | 同上 | 占用行名单双向相等(`requireActivityRosterTx`) |

语义确实变了的地方:

- 篡改活动上下文的拒绝从 store 层移到 logic 验签:store 没有 guild 的原件可比了。
- guild 卡过战斗期限 + `WorkLeaseMs` 之后,这批角色不再被占用行挡新入场。原来 launch 未终结没有 TTL,会一直挡。票未终局时票本身还挡;guild 的挂起判定不受影响,这批角色照样不能过户、删除。
- 两个大厅同时建、名单重叠时,输家可能回 `ErrWriteConflict`(match 先判)而不是 `MemberBusy`,重试一次就是 `MemberBusy`。
- Release 丢了,这批人到期之前入场被拒。

## 5. 目录分片

### 5.1 槽

`Directory.LogicalShards = K`,K 是 64 的约数。生产首次上线定 64,开发定 1。**上线后 K 不能改**,扩容靠把逻辑库搬到新集群(§8)。

```go
func SlotOfPlayer(id uint64, k int) int   // placement.RouteRowShard(id) % k
func SlotOfAccount(a string, k int) int   // crc32(a) % 64 % k,账号按原字节算
func SlotOfName(norm string, k int) int   // crc32(norm) % 64 % k
func DirectoryDBName(base string, slot, k int) string // K=1 是 base,否则 <base>_00
```

在 `shared/dirshard`,金样钉在 `dirshard_test.go`,上线后这些值不能变。

| 按玩家 | 按账号 | 按名字 | 只在第 0 片 | 每片一份 |
|---|---|---|---|---|
| `account_role`、`account_role_admission`、`account_role_trade`、`account_role_trade_holder`、`account_role_transfer_receipt`、`account_role_removal`、`account_role_rename`、`player_route`、`player_name_owner` | `account_directory`、`account_role_ref`、`account_deletion_receipt` | `player_name` | `zone_merged_into` | `route_meta`、写者闸门表、`db_move_sentinel`、`directory_shard` |

过户收据跟玩家走,请求里都有 `player_id`。listing、tx_id 的主键只在一片内唯一:两个玩家用同一个 listing 不再互相挡,它们都由发号器发,本来就不会撞。

**`directory_shard`**:每片一行 `(id=1, logical_shards, slot)`,`-migrate` 种下,每个 store 开池时核对。配错 K 会把玩家路由到别的片,读到「角色不存在」而且没有报错,所以对不上拒绝启动。常驻进程里启动时连不上的片,这道核对挪到它第一条连接之前做,对不上永远不放行;启动时连得上而对不上照旧拒启(2026-11-27,[启动期故障隔离](./data-service-startup-isolation.md) §3)。

**连接池**:每片一个池、一份写资格。`AccountDirectory.MaxOpenConn`、`PlayerName.MaxOpenConn`、`RouteStore.MaxOpenConn` 都是每片的上限,连接总账按片算。写者启动目录给的写资格必须恰好是片库 + 流水库 + 全部存档库(`Config.WriterSchemas`),多一份少一份都拒绝启动。常驻进程里某一片启动时连不上不算失败:句柄照常在,那一片的池关着,用到时核对通过才给连接。合服映射所在的第 0 片也一样:它连不上时按 etcd 里的映射副本起([合服映射的 etcd 副本](./merged-zone-etcd-copy.md))。

**`-migrate`**:逐库开池、拿迁移锁,先核完全部库都是空的再动手,只要有一个库已有表就一张都不建。中途失败时已经建好的库不回退,人工清掉那批库再跑(未上线,没有存量)。库要提前建好,`-migrate` 不建库。

目录只有 data_service 连。go/db 选库改调 `GetPlayerRoute`(强读,可重试),match 的 `home_zone` 读护栏副本或 RPC。

### 5.2 账号到角色

新表 `account_role_ref(account, player_id, state, tx_id, listing_id, home_zone, nonce, created_ms)`,主键 `(account, player_id)`,索引 `(state, created_ms)`,放账号所在分片。`tx_id`、`listing_id` 只有过户的 PENDING 才有,`home_zone` 只有建角的 PENDING 才有,都是判陈旧要用的。

**不变量:ref 集合 ⊇ 归属真相。** 真相永远是 `account_role.account`,ref 只是索引。写 ref 先于提交点,删 ref 要能证明这个账号不会再因为在途的写拥有这名角色。读角色列表:读 ref,按玩家分片批量读 `account_role`,只留 `account == 这个账号` 的。

- 陈旧 ref(卖家没删掉、建角失败)读的时候被过滤,交给后台。
- 角色上限按 ref 计,所以真实角色数 ≤ ref 数 ≤ 上限。到上限时先剔除被证明陈旧的 ref,再判。证明读失败时回错误,不说是满了。

**陈旧的证明**,都在读完 ref 之后读真相。真相就是这个账号时 PENDING 补成 ACTIVE,不删:

| ref | 真相不是这个账号时 |
|---|---|
| ACTIVE | ACTIVE 只在提交点之后写,所以已易主或删除,删。没有角色行不删,只记错误日志:角色行从不删除,库被人动过 |
| PENDING、`tx_id≠0`(过户) | 提交要求 listing 是 FROZEN,而 FROZEN 只会走到 TRANSFERRED 或 CANCELLED。到了这两个终态才删;还在 FROZEN 不算陈旧。listing 缺失不删,只记日志:第 1 步之前核过它是 FROZEN,FROZEN 的收据不会删 |
| PENDING、`tx_id=0`(建角) | 角色行已存在且不是这个账号:严格插入不会再成功,删。没有角色行:未超过 5 分钟不动(可能在途);超过之后先找这名角色提交过的证据(名字行已绑定、存档库进过场或存过盘、这名角色在某个账号上有 ACTIVE 的 ref(按 `idx_account_role_ref_player` 查各账号片,2026-11-12 起);路由行、存档库名单、名字登记表缺了算核不全),有证据或核不全就不写墓碑、不删,把 ref 标成保留(`held_ms` / `held_reason`),第一次标时记 ERROR 加 `account_role_ref_tombstone_held_total`,留给核账或人工(多集群恢复点错开时角色行可能丢了,墓碑不可逆,2026-11-06 评审补);证据读失败这一轮不写,下一轮再试。没有证据才在玩家分片的事务里写一条墓碑挡住迟到的建角,然后才删。写墓碑时发现建角先提交了,补 ACTIVE |

**标了保留的建角 ref**(2026-11-12):后台扫描(`scanPendingRefs`)只扫 `held_ms = 0` 的,标了保留的不再每轮重算、不再按 `created_ms` 排在队首挤占名额;它们在每轮单独的复核名额(8 条,按 `held_ms` 从旧到新,复核还留着就刷新 `held_ms` 排到队尾)里轮着重判:角色行补回来了就补 ACTIVE 并清掉标记,证据没了就照常写墓碑删。读路径(`rolesOfRefs`)不把已保留的排进后台队列,队列里遇到已保留的也跳过,不占名额。改写这条 ref 的写(建角重放、过户第 1 步、补 ACTIVE)一律清掉标记。索引 `idx_account_role_ref_state` 改为 `(state, held_ms, created_ms)`,扫描、复核、计数各走一段。各账号片还标着保留的条数由每轮的计数报成 gauge `data_service_account_role_ref_held`,告警 `DataServiceRoleRefHeldForReview`。
这个 gauge 一注册就是 0、这一轮没数成时停在旧值,单看它分不清「没有保留的 ref」和「没数成」:每次数成(以及后台循环起来时)把时刻写进
`data_service_account_directory_backlog_counted_timestamp_seconds{count="role_ref_held"}`,超过 5 分钟没数成并持续 15 分钟由
`DataServiceAccountDirectoryBacklogCountStale` 报(2026-11-26;注销逾期的 gauge 同样处理,count 取 `deletion_overdue`)。
标保留的那条 UPDATE 改到 0 行(读完之后 ref 被迟到的建角改写)不算留下,不记日志、不计数,下一轮按新状态重判。

设计记录(2026-11-26):

- **积压数为什么另报「数成的时刻」**。问题:这类「还有多少条」的 gauge 一注册就是 0,这一轮没数成时停在旧值;告警按 `> 0` 判,
  从启动起一直数不成、或者数成过又一直失败,都看着像没有积压。方案:每次数成写一次时刻,后台循环起来时也写一次,告警按「多久没数成」判。
  被否决的做法:首次数成才注册 gauge,没数成时序列不存在,`> 0` 的规则照样不响,还得另配一条「序列不存在」的规则,而数成过又失败的那种仍停在旧值;
  给数失败单独计数,循环整个停住时计数不涨,报不出来。一个时刻盖住「从没数成、数成过又失败、循环停了」三种。
  代价:后台清理走 RELAY 门禁,维护排空期间不跑,排空超过 20 分钟时保留 ref 那一支会响,告警文案写明属预期。
- **判陈旧写墓碑之前的证据够不够(2026-11-26 复核两条早期残余)**:
  - 「同一角色挂在别的账号上的 ref 只扫本账号片查不到」已由 2026-11-12 收掉:找证据时按 `idx_account_role_ref_player` 逐片点查这名角色在各账号片上的 ref,
    任一片读失败整次报错,有 ACTIVE 就保留(`committedEvidenceRefActive`)。
  - 「分不出建成了、从没进过场、绑定也没做完的角色」复核后不改代码。整体回档到 T(手册 §4.0 的缺省做法)时,玩家片里没有提交点就是
    「在 T 之后才提交」,按回档到 T 的语义它本来就该丢,写墓碑、放名字是对的;多集群各自恢复时,时钟偏差只让贴着 T 的几毫秒内哪边算
    「之前」不确定,任何一种都是一致的切面,而提交之后的激活一旦落在另一边,就成了 ACTIVE ref 证据、照样保留交人。
    剩下的只有单库回档(手册 §4.1a,本来就要人工核账):回档点正好落在一次建角的路由行与提交点之间,提交之后的激活与绑定又都失败,
    而且从没进过场,三件同时发生。为它要记一个回档窗口(新表、回档步骤、两条自动路径都读)不值:影响是一名刚建、没玩过的角色,
    玩家可以重建;单库回档的手册步骤已要求起服之前人工核账。被否决的做法:按玩家片「最近一次写入的时刻」猜它有没有被回档,
    安静的分片(测试环境、开服初期)会把正常放弃的建角都标成保留,告警成了噪音。
- **标保留为什么看受影响行数**。连接不带 `clientFoundRows`(名字登记靠它判 no-op,有用例钉住),受影响行数就是实际改动的行数;
  `held_ms` 取毫秒时钟,标上了必然改动这一行。所以 0 行只可能是读完之后 ref 被改写,它已不是残留。

**过户的 PENDING 先读 listing、后读真相**。反过来的话:读到真相是卖家,这时过户提交,再读到 listing 已是 TRANSFERRED,就把买家的 ref 当陈旧删了;第 3 步补 ACTIVE 又失败的话,买家拥有角色却没有 ref,没有任何路径能再发现。先读 listing 时,读到终态说明这笔过户的提交已经在这之前,接着读到的真相一定盖住了它;读到 FROZEN 就不删。

**重新占用的竞态**:证明之后过户第 1 步可能又占了这条 ref。ref 的每次写都换 `nonce`,删除和补 ACTIVE 都按读到的 nonce 比较,对不上什么都不做。

**写 ref 的两个窗口**:

- 过户第 1 步用 `INSERT ... ON DUPLICATE KEY UPDATE`。后台的 `dropRef` 不持目录行锁,可能抢在读完 ref 之后删掉它;`UPDATE` 这时影响 0 行还回成功,过户就在没有 ref 的情况下提交了。
- 第 3 步写 ACTIVE 带 `tx_id` 比较,只在 ref 属于本笔过户或者没有在途过户时才改。覆盖别的过户的话,那条 ref 变成 ACTIVE,后台按「ACTIVE 且真相不是这个账号」把它删掉,那笔过户提交之后买家就没有 ref 了。

**退还名额**:建角在提交点之前失败时,这次尝试不会再提交,它写的 ref 不用证明,按 nonce 直接删(`releaseOwnRef`)。nonce 由调用方在写之前生成,所以第 1 步结局未知时也删得掉;ref 是上一次尝试留下的话 nonce 对不上,留给后台。删除失败无害。login 对一个 `player_id` 只发一次建角,没有并发的同 id 重放。

**后台清理**:`SweepStaleRefs` 和删角收尾同一个循环,每分钟一轮,每轮 64 条,走 RELAY 门禁,结果未知时 Hold。清两类:读路径发现的(内存队列,满了丢,下次读还会发现),超过 5 分钟还是 PENDING 的(逐片扫,逐轮换起点)。多副本同时跑靠 nonce 互斥。没有协调者时也跑。

### 5.3 建角(分步,都幂等)

先预读玩家分片。已有角色行:同账号同内容是重放,补第 4 步,回列表,不再碰存档(玩家可能已经存过盘);归属不同、已挂寄售、已删除(墓碑)一律 `ErrConflict`,删除后的角色不能复活。然后读路由选存档库:没有路由 `ErrUnavailable`,`home_zone` 不符或没有落点 `ErrConflict`,落点不在白名单 `ErrUnavailable`。

1. 账号分片事务:锁 `account_directory` 行;核上限;写 ref(PENDING)。已有这条 ref 不占新名额。
2. 存档库事务:写初始行(`player_store`),`ON DUPLICATE KEY` 不改已有行,事务内读回比较:已有行不是建角写的那几行回 `ErrConflict`,事务回滚,不覆盖。目录没提交时没人读得到,失败只留下孤儿行,重放时读回相同就过。
3. 玩家分片事务:核路由行(含 `storage_id` 等于第 2 步写的库);严格插入 `account_role`。**这是提交点。** 提交之后在名字片把名字行从预留置为已绑定(先重读角色行复核,见 §5.5),失败不改结局。
4. 账号分片:ref 改 ACTIVE。失败无害,列表按真相过滤,后台会补。

| 失败在 | 留下什么 | 结局 |
|---|---|---|
| 第 1 步之前(预读、读路由) | 无 | `ErrNotCommitted` |
| 第 1 步 | 无,或者结局未知时的目录行 | `ErrNotCommitted`,按这次的 nonce 删 ref。满位回 `ErrFull` |
| 第 2 步 | 目录行、可能有孤儿初始行 | `ErrNotCommitted`,删 ref。已有行不是建角写的回 `ErrConflict` |
| 第 3 步 BEGIN 失败(闸门拒绝、连不上) | 目录行、初始行 | `ErrNotCommitted`,删 ref。一条业务语句都没发 |
| 第 3 步其余失败 | 目录行、PENDING ref、初始行 | 结局未知,回错误,login 按 player_id 强读消歧;已提交的话预读走重放。事务内语句失败其实也没提交,这里不区分,按未知算 |
| 第 3 步被拒 | 同上 | `ErrConflict`。别人先建了或已删除时当场删 ref;路由不符证明不了,留给后台 |
| 第 4 步 | PENDING ref | 回成功 |
| 读回列表 | 已提交 | 回错误,重放回列表 |

**`ErrNotCommitted`**:这次调用确定没有写角色行。存档库独立成故障域、搬库又是计划内操作,这条路径是常态,不能和结局未知混。

- RPC 回 `Aborted`,客户端转回 `ErrNotCommitted`。闸门冻结的拦截器不改写它(`writerFrozenFailure`),否则 login 只能按未知处理。排空证明按确定算(§3.6)。
- login 收到它释放名字,回「稍后重试」的 tip,不强读,不记孤儿。玩家重试时铸新 id,不会撞上自己占住的名字。
- login 对一个 `player_id` 只发一次,所以收到它就能确定角色没建成。同 id 重放方不能这样认为:上一次尝试可能已经提交。

和同事务相比变了的:建角失败之后 `account_directory` 行已经提交,不回退,目录行本来就只增不删。结局未知时 PENDING ref 也留着,在清掉之前占一个名额。

名字在建角之前已由 `ReservePlayerName` 占住(预留态),提交之后绑定;login 收到 `ErrNotCommitted` 释放名字时,data_service 先在玩家片证明这名角色永远不会提交(必要时写墓碑),再删预留态的名字行(§5.5)。

**多集群时间点恢复之后的半截建角(2026-11-05,未编译)。** 这几步分在不同的库,库又可能分在不同集群;各集群各自恢复到同一个 T 时实际恢复点错开,提交点(第 3 步)在 T 之前、前面某一步所在的库却恢复到了那一步之前,就留下三种半截:ref 缺失(角色从列表消失)、名字缺失(名字能被别人再登记)、初始行缺失(进不了场)。data_service 的 `cmd/create_residual` 以角色行为准按玩家片分页核账,默认只报告,显式选种类才修:补 ACTIVE ref、按原名重新登记、重写初始行;名字已归别人时只报告不覆盖。判据、修复的原子范围和操作步骤见 [PITR 手册](../ops/mysql-backup-pitr-runbook.md) §4.1a,实现在 `go/data_service/internal/store/create_residual.go`。

### 5.4 过户

先读 `tx_id` 收据。有:摘要相同就补第 3 步,回原收据;摘要不同 `ErrConflict`。再核 listing 是 FROZEN、原件相符,不是就再读一次收据(同一笔过户可能就在两次读之间提交了),还没有就 `ErrConflict`:注定被拒的请求不该占买家的名额,带 listing 的 PENDING ref 的陈旧证明也靠这一条。

1. 买家账号分片事务:锁 guard;核上限;写 ref(PENDING,带 tx_id、listing_id)。已有这条 ref 不占新名额,改写成这笔过户并换 nonce,挡住在途的清理。满位回 `ErrFull`,不写收据,trade 走下面的退款出口。
2. 玩家分片事务:写收据、改 `account`、`owner_revision+1`、清令牌、`fence_version+1`、收据 `TRANSFERRED`。**这是提交点。** 上限在第 1 步按 ref 判过了,这里不再判;事务内再核 listing 是 FROZEN、归属和令牌没变。
3. 读护栏状态。真相还是买家才把 ref 改 ACTIVE(这笔过户之后角色可能又卖了,重放不能把陈旧的 ref 写回去);删卖家 ref;推 `ApplyRoleFence`。读护栏状态或写 ACTIVE 失败回 `ErrRetryLater`,trade 用同一 `tx_id` 重放补上:买家的列表靠这条 ref,这一步要么确认写成,要么让调用方再来一次。过户已提交,结局已知,不打 Hold(§3.6);只有写 ACTIVE 这条语句本身结局未知时才回 `ErrUnavailable`。写 ACTIVE 失败时删卖家 ref 和推送照做。删卖家 ref、推送失败无害,只记日志。

第 2 步被拒(`ErrConflict`、`ErrMissing`)时走一遍判陈旧:listing 已到终态就删第 1 步的 ref,还开着留给后台。第 2 步结局未知时什么都不删,同 `tx_id` 重放。

**买家满位的退款出口**(trade `RmbConsignments.refundRole`)。买家已付款、合同在 `rmb_delivery`,`Transfer` 回 `ErrFull`,或者回 `ErrConflict`(listing 已经不是 FROZEN)。重试不会自己好,没有出口的话钱和角色都卡住。退款不可逆,不能退了款过户又成了:超时的上一次调用可能还在途。所以先和提交点串行,`Cancel` 和第 2 步抢同一个 listing 行锁,提交点要求 listing 是 FROZEN。

| `Cancel` 的结局 | 说明 | 接下来 |
|---|---|---|
| `CANCELLED` | 过户再也提交不了 | 落 `rmb_refund`,合同状态 8。`deliver` 下一轮回报 `REFUND_PENDING`,商城退款,再发回退意图,`cancelRole` 重放原收据,合同到 `rmb_returned` |
| `ErrConflict` | 可能过户已经提交了 | 同一 `tx_id` 重放 `Transfer`。拿到收据就落 `rmb_delivered`。还被拒就是别的冲突,不退款,按 `role_conflict` 分钟级复查 |
| 别的失败 | 没有结论 | 不退款,下一轮再来 |

崩溃在 `Cancel` 提交之后、落退款之前也没关系:下一轮 `Transfer` 因为 listing 已取消回 `ErrConflict`,走同一条路,`Cancel` 重放原收据。`Transfer` 回 `ErrUnavailable`、`ErrRetryLater` 不算被拒,只重放,不取消。不等买家腾位子:没有通知通道,等不到。`Cancel` 之后角色就回到卖家手里,合同未终结期间它还是挂起,挡着新的 Begin 和 Remove。`rmb_refund` 期间卖家不能取消合同:状态改走的话 `deliver` 不再回报,钱退不出去。

**提前挡一下**(`CheckAccountRoleSlot`,只读,带内回,§3.6 的办法;只算真相是这个账号的角色,在途和陈旧的 ref 不算,所以不算数)。两处:买家下单之前,满了回 `kLoginAccountPlayerFull`,读不到放行;`deliver` 进 `rmb_delivery` 之前,满了直接落 `rmb_refund`,没有过户原件,不用先取消,读不到这条意图下一轮再判。

### 5.5 名字

`player_name` 按 `name_norm` 分片,主键 `name_norm`,这张表是名字归属的真相,唯一性由主键保证。表上不再有 `uk_player_name_owner`:它和名字不在一个库就保不住「一个角色只登记一个名字」。

`player_name_owner(player_id, name_norm, name)` 放玩家分片,主键 `player_id`。`BatchGetPlayerName(ids)` 不做全分片扫描,按玩家分片拆组读它;任一片失败整批报错。

**`ReservePlayerName`**(每步一条自动提交语句):

0. 读 owner 行。指着别的名字时去名字分片核:确实是自己的回 `ReserveConflict`(ID 复用事故),什么都不写;已经没了或归了别人,这条 owner 行是上次释放没清掉的,按名字删掉。
1. 写名字行(ODKU)。**这是提交点。** 撞键时读这一行:是自己 `AlreadyOwned`;是别人 `Taken`,不写 owner 行,第 0 步读到 owner 行指着这个名字的话顺手删(失败只记日志);读不到(并发释放)重插。
2. 写 owner 行(ODKU)。撞键时读出来比名字。

| 情形 | 结局 |
|---|---|
| 第 2 步失败 | 回错误,名字行留着。login 按结局未知处理:同参数重试走 `AlreadyOwned` 把 owner 行补上,或者 Release 把两边都清掉 |
| 第 2 步发现 owner 行已是别的名字 | 第 0 步之后又登记了别的名字,只有 ID 复用事故到得了。名字行是这一次插的就撤销,回 `ReserveConflict`;撤销失败回错误(名字行留下了,不能回确定性的拒绝,§3.6),日志照记,由运维释放。不是这一次插的不撤:它可能属于在役角色 |
| 第 2 步发现 owner 行没了 | 并发释放删的,回错误 |
| 同参数重放 | 每步幂等,`AlreadyOwned` |

**名字行「预留 → 绑定」**(2026-11-06,未编译;状态机全文见 [名字设计](guild-phase2/03-names.md) §3.4a):`player_name.bound_ms` 0 = 预留,非 0 = 已绑定。名字片和玩家片没有跨片事务,按下面的先后串起来,每步只写一个逻辑库、各自幂等:

- **绑定**:建角第 3 步提交之后,目录先在玩家片重读角色行(在役、名字就是这个),再在名字片 `UPDATE … SET bound_ms=? WHERE name_norm=? AND player_id=? AND bound_ms=0`。名字行不在就按原名重新登记再绑。失败不改建角结局,名字停在预留态,同一建角重放或 `cmd/create_residual`(`name_unbound`)补上。
- **删角释放**:墓碑提交之后先核角色行确是墓碑,再按墓碑里的原名删名字行(不看状态),最后删 `account_role_removal` 那一行。那一行在墓碑事务里留着,收尾没做完后台 `ResumeRemovals` 接着做。

**`ReleasePlayerName`**(只释放预留态):不带 token 时先核 login 的调用证明;再在名字片读一次名字行,没有这一行、已绑定、登记早于窗口都在证明之前就回,两边零变更(证明可能写墓碑,不可逆);有窗口内的预留态才在玩家片的一个事务里证明角色永远不会提交:先锁路由行、再锁角色行(和提交点同一个锁序),在役拒绝,墓碑放行,没有角色行而有路由行就写墓碑挡住迟到的建角,没有路由行不写;然后条件删名字行(`Deleted`、`Absent`、`OutsideWindow` 的判定不变,另加 `bound_ms = 0`,已绑定回 `Bound`),`OutsideWindow`、`Bound` 两边都不动,其余接着按名字删 owner 行。删 owner 行失败回错误,重放时名字行已不在,走 `Absent` 接着删。

**两边不一致时以 `player_name` 为准**,判定归属的路径(`Reserve`)都读它。`BatchGet` 不回名字分片核对:不一致只发生在建角失败的角色上(释放没清完 owner 行),没有人读它们的名字。

名字抢注的死锁结论(聚簇主键 + ODKU,真库 0/15)是在表上还有 `UNIQUE(player_id)` 时测的,去掉之后没有重测;少一个索引只少一条取锁路径,原来那两形同一 player_id 上的并发写随之消失。真库用例照旧断言零重试。

### 5.6 路由

`RouteStore` 按玩家分片,每片一个池;批量读按分片拆组,任一片失败整批报错。`route_meta` 每片一份。`frozen_run_id` 列和 `chk_route_frozen` 删除,proto 里 `reserved 5`。`zone_merged_into` 只在第 0 片,`GetMergedZones`、`tools/merge_zone`(`-route-db-dsn` 指第 0 片)都读写那里。

`route_tool tidb-prepare` 逐片做,每片只切落在自己身上的行分片,前缀切点数不变(K=64 时每片一个行分片,行数据不用切,每个前缀一个切点)。K=1 时语句和分片之前逐字相同。输出带片库名。`route_tool freeze`、`unfreeze` 一次一个库,库名由维护原件给,只认目录片和流水库。

## 6. 存档与目录分开

`player_store` 在存档逻辑库,和目录可能不在一个集群。三处同事务改分步:

| 流程 | 现在 | 改成 |
|---|---|---|
| 建角初始行 | 目录事务里写 | §5.3 第 2 步 |
| 过户证明 `VerifyFrozen` | 目录事务里读两行 | `ReadFrozenEvidence`:目录事务外用存档库连接读出证据,再在目录事务里核收据与下限并落证据 |
| 判死 `fenceDeadTradeHolders`、`ReleaseDeadPlayerStoreHolder` | 目录事务里抬代次 | 先在存档库事务抬代次(只增,幂等),再回目录事务记 holder。中途崩溃重跑 |

data_service 按 `storage_id` 持有存档库连接池(`Directory.StoragePools`,按需打开,打开失败冷却 10 秒,与 go/db 同口径)。白名单是 `AllowedStorageIDs`,不在白名单的落点回 `ErrUnavailable`。每个池用这个库自己的写资格,闸门跟着库走。账本读、展示读同样走它。展示读按落点分组,一个落点打不开、查询失败或读到一半断了都只记日志,跳过这个落点的全部玩家,不留半份资料:好友列表这类调用方只缺这些人。账本读不跳过,读不到回错误:调用方拿它判账本有没有见过一笔资产。

**判死的顺序**(`fenceDeadTradeHolders`):

1. 存档库普通读写权行,记下 `(E, H, claim_seq)`。
2. 目录事务:trade 还开着、角色还锁在这个 listing 上,取待判持有者和它们登记的最大代次。令牌挡住了新的 Register,待判集合不会再变。
3. 判定(纯函数):有待判持有者还是现任就停,等真实 ACK。写权行已经挡住了全部待判持有者(没有现任且代次大于登记的最大代次)就不再抬。否则代次抬到 `max(E, 最大登记代次)+1`。
4. 存档库事务:写权行还是第 1 步看到的 `(E, H, claim_seq)` 才抬。先抬代次,持有者才真的写不了存档。
5. 目录事务:角色还锁在这个 listing 上、护栏版本没变才记 holder 排空、关登记。

第 1 步排在第 2 步前面是第 4 步比较并写的依据:第 2 步看到角色还锁着,说明第 1 步读到的写权行还在锁定期内,不是解锁之后新持有者的。之后取消赢了、新的持有者认领了,写权行就变了,第 4 步什么都不做,所以一条挂住的判死不会踢掉解锁之后的新持有者。第 4 步之后崩溃重跑:第 3 步看到已经挡住,不再抬,接着走第 5 步。第 5 步之前崩溃不留下「记了排空但没抬代次」的状态。判死都在目录事务外做,Begin、Confirm、Cancel 都先判死,再开目录事务。

**`claim_seq`**:写权行 `claim_seq BIGINT UNSIGNED NOT NULL DEFAULT 0`,`LoadAndClaim` 每次加 1,同实例同代次也加。只比 `(E, H)` 比不出同实例重新认领:判死读到 `(E0, X)` 后挂住,令牌清除,玩家同节点重登,`LoadAndClaim(E0, X)` 把写权行写回同样的值,比较成立,判死把在线玩家踢掉,进度丢失。存盘和判死都不动这一列:它回答的是「有没有人重新认领过」。不进 scene 协议,也不进冻结证据的摘要:冻结期间没有人能认领。

**Confirm 的证据**:

1. 判死。判死抬代次只发生在读证据之前。
2. 目录事务核这一轮的持有者全部排空,取持有者数。holder 集合在进 FREEZING 时已固定。
3. 目录事务外读证据:一条语句读这名玩家的全部存档行,比较下限、世代、初始形态,算摘要。排空之后存档不再变,所以这份证据到提交时仍然成立。
4. 目录事务:收据还是 FREEZING、归属和令牌没变、持有者还是这一批且全部排空、证据不低于下限;初始提交的证据还要 `initial_player_commit=1`、修订号还是 1、没有持有者。都对才落 FROZEN。

判据逐条和同事务时相同,只是读的位置变了。证明读不到或读到不一致一律不落证据,收据停在 FREEZING。

## 7. go/db 选库

- 认领前调 `GetPlayerRoute` 读落点,存盘带认领时返回的 `storage_id`。go/db 不连目录,配置 `DataServiceRpc` 必填,`Placement.RouteSchema` 删除。
- `GetPlayerRoute` 强读玩家所在分片,回 `found`、`storage_id`、原始 `home_zone`。没有行或没有落点回 `found=false`,go/db 拒绝认领;目录读不到回 `retry=true`,go/db 回暂不可用,scene 退避重试,不能把读失败当成没有落点。都带内回,不打成 Hold,见 §3.6。走 RELAY 门禁。
- 鉴权:`ServiceCallAuth`,caller 是 `db`,密钥 `MMORPG_ROLE_FENCE_SECRET_DB`,和角色护栏的调用方同一命名。data_service 没配密钥时这个 RPC 回 `Unavailable`,其余照常;配了就不能和别的调用方共用。go/db 缺配置或缺密钥拒绝启动。go/db 不在启动时读一次:data_service 可能还没起来。
- `storage_id` 建角后不变,所以不在写事务里核路由。物理位置由 §8 的映射决定,闸门在同一事务里拦住旧位置的写。
- **不做按玩家搬库**。负责人要的是搬物理库,§8 覆盖。要做按玩家搬库时,必须在写权行加「已搬走」墓碑并在 `decideSave`、`decideClaim` 里判,这条记在这里。`player_route.frozen_run_id` 没有用处,删除。
- **go/db 不缓存落点**(2026-11-06,缺口清单第 21 条)。每次认领都调一次 `GetPlayerRoute`,只是一跳 RPC 加目录分片上一条主键点读;这条读走 §2 的读闸门(一条 `route_meta` 加一条点读,不开事务、不碰 `writer_slot`),随 data_service 副本数与目录分片数水平扩展。storage_id 写一次不变,现在加缓存不会错,但省下的只有这一跳,将来做按玩家搬库时还要为它补失效协议(上一条的墓碑)。压测证明这一跳是瓶颈再做,做时按上一条的墓碑让存储侧复核。

一个进程要写多个存档库时,各库一份闸门(§2),库可以在不同集群。

## 8. 不停服迁移物理库

### 8.1 映射

不换 `*sql.DB`,在连接层按映射拨号。业务代码、repo 都不用改。

`shared/dbplacement`:

- etcd 键 `/mmorpg/db_placement/<逻辑库>`,值 `{cluster, version, state}`,外加工具的搬迁记录 `move`(进程不读)。没有键时是配置里的默认集群、版本 0。版本只在翻转时加 1,`prepare`、`rollback` 不动它,连接池不用换连接。
- 配置 `DbPlacement: {DefaultCluster, SqlClusters: {<名字>: {Hosts}}, EtcdHosts}`。账号口令沿用写者启动目录给的连接串,不进配置文件,账号在目标集群提前建好。整段不写就不按映射拨号,行为和原来完全一样。段的位置:guild、trade、friend、player_inbox 在 `MySQL` 下,match 在 `GlobalMatch` 下,data_service 在 `SnapshotMySQL` 下,chat、mail、rank、go/db 在顶层。一次性工具(`writer_authority`、`maintenance_phase`)读环境变量 `MMORPG_DB_PLACEMENT`,值是同形状的 JSON。
- **默认集群持久化**:etcd 键 `/mmorpg/db_placement_default`(不在映射前缀下),首次部署写入,之后配置不一致拒启(`Start`、`ResolveOnce`、`dbmove plan|prepare`)。没有映射键的库都在这个集群上,配置里换一个默认集群等于让它们的连接全指向别处,而且没有人冻结过它们。
- `Watcher`:启动时读一次全量,读不到就拒绝启动(分不清「没有映射」和「读不到」的进程可能连到已搬走的库)。之后跟 Watch,断了全量重读,另外每 30 秒全量读一次兜底。`Current(逻辑库)` 回答当前映射。etcd 故障时继续用最后读到的映射。坏值、版本回退、搬过的库的键被删都不接受:留在原映射上最坏是写不进去,跟着走可能回到一个没人冻结的旧集群。
- **etcd 回档**:`applyPut` 先比 ModRevision,不比已有的大就跳过,不计数(全量读和 Watch 的事件会重叠)。所以 etcd 从备份恢复又没有 `--bump-revision` 时,之后写的每个键都比进程记下的小,全部被跳过,进程跟不上翻转(写不进去,不会写错地方)。全量读读到更小的 ModRevision 只可能是这种情况,计 `db_placement_rejected_total{reason="revision_regress"}`。用了 `--bump-revision`,revision 更大,回退的值走到版本判定,计 `version_regress`。
- 指标 `db_placement_version{logical_db}`:只要进程配了映射就上报 etcd 里每个有键的库,不等它连过(按需开池的进程没连过时 audit 不能报它落后);没有键的库连过才报 0。映射指向本进程不认识的集群时停在旧版本,`audit` 才看得出。
- 指标 `db_placement_known_cluster{cluster}`:进程 `SqlClusters` 里的每个集群,恒为 1。`cutover` 冻结之前抓,任何列出的进程缺目标集群就拒绝:配置改了但 Pod 用的还是旧 Secret 时,翻转之后这个库读写全停,还回不去。

`authoritysql`:

- `Open`、`OpenForMigration` 加选项 `WithPlacement(解析器)`;go/db 自己管连接池,用 `PinPlacedSession`。解析器接口 `PlacementResolver` 定义在这个包,这个包不碰 etcd。没有全局变量:解析器由各服务启动时显式传进打开连接池的地方。
- `Connect` 时按当前映射选集群、建连接,连接记下映射版本(版本在拨号之前读,拨号途中翻转时这条连接已算过期)。
- 版本落后时 `IsValid` 回 false(归还时不进连接池),`ResetSession` 回 `driver.ErrBadConn`(空闲连接取出时丢弃,database/sql 换一条重试)。这时一条语句都没发,不存在结局未知。
- 在途事务:连接还在旧集群,旧集群已冻结,闸门拒绝,RPC 回可重试,重试时拿到新集群的连接。
- 不经闸门的只读连接池在映射生效之前可能读到冻结时的数据,窗口是 etcd Watch 的延迟。

`-migrate` 和启动期的短连接池用 `dbplacement.ForMigration`、`ForOneShot`:读一次映射,不起 Watch;前者看到 `state=MOVING` 拒绝。schema Job 的配置来自运维预置的 Secret,漏了 `DbPlacement` 段就看不到 `MOVING`:staging、prod 的 schema Job 由 `k8s_deploy.ps1` 注入 `MMORPG_DB_PLACEMENT_REQUIRED=1`,这时没有这一段直接拒绝。go/db 的 `cmd/migrate` 不是 Job,手工跑时自己设。

### 8.2 迁移步骤(`tools/dbmove`)

子命令 `plan`、`prepare`、`verify`、`cutover`、`rollback`、`audit`、`cleanup`。每步幂等,可重跑,带 `-run-id`,状态写进映射值和本地日志。操作和每种故障的结局见[手册](../ops/db-move-runbook.md)。

1. `plan`:只读。核源、目标后端相同,目标上没有这个库,维护账号能控制源库闸门,写者账号(ACTIVE 加 `-roster` 名册里的)和维护账号在目标集群已存在,没有别的逻辑库在搬,默认集群和 etcd 记的一致,**源库每张表都有主键**(2026-11-12)。没有主键的表点名拒绝:逐行摘要按 `BIT_XOR` 合并,完全相同的两行互相抵消,这种表数据不同也比不出来;判据是 `information_schema.statistics` 里有没有 `PRIMARY`,只有非空唯一键不算。`prepare` 开始新搬迁时同样核,`verify` 读表时再拦一次。
2. `prepare`:写 `state=MOVING`,**在目标上把全部写者账号 `ACCOUNT LOCK`**,再建空库。全量加增量复制由运维按手册起(TiDB:BR 加 TiCDC;MySQL:GTID 复制)。
   - 为什么锁账号:闸门表是复制过去的,目标上 `writable=1`,翻转之前连到目标的写者能直接过闸,两边分叉。账号不随复制走,TiDB 和 MySQL 都成立。要写进映射(`Move.LockedAccounts`),cutover 按它解锁,rollback 按它再锁一遍。
   - `ACCOUNT LOCK` 按账号生效,不按库。账号还在写目标集群上别的库时(go/db、data_service 一个 boot 写全部存档库),锁了就把那些库一起断了。这种账号默认拒绝,`-allow-shared-writer-accounts` 确认之后不锁,记进 `Move.SharedAccounts`。没锁的账号只靠翻转之前查连接挡,Go 进程按映射拨号,翻转之前不会连过来。判据是 `SHOW GRANTS` 里有没有别的业务库。
3. `verify`:复制运行中用一致快照比校验和。TiDB 用 TiCDC syncpoint 给的一对 TSO 设 `tidb_snapshot`;MySQL 用 `CHECKSUM TABLE`,要读锁,所以在停在同一 GTID 的副本上做。成功时把位置的时刻和复制流的身份记进映射值:
   - **复制连续性**:流断过之后用较新的位置重建,中间一段写没复制,延迟回到 0,光看时间和延迟 cutover 全绿,目标缺数据就开放写入。所以记身份(`Move.VerifiedFeed`):TiDB 档是 changefeed id、`start_ts`、`create_time`,加 `primary_ts`;MySQL 档是通道、`source_uuid`、来源地址,且要求 `SOURCE_AUTO_POSITION=1`(按文件位置复制能跳事务);两档都带目标库 `route_meta` 的建表时间,删库重建之后身份就变了。cutover 在预检和冻结之后各比一次,预检时变了拒绝,窗口里变了或看到复制断开就回滚并清掉记录。
   - **复制的配置**(2026-11-12):流没换、过滤被改,上面那些字段一个都不变,改完却有一段写不再复制。所以身份里再带一个配置摘要(`FeedIdentity.ConfigDigest`),和身份一起比。TiDB 档取 TiCDC 报告的整份 `config`(过滤规则、`ignore_txn_start_ts`、事件过滤都在里面),规范化(键排序,数字按原文不经浮点)之后取 SHA-256;不挑字段,因为各版本的字段在变,漏掉一个会影响内容的这道核对就空了,代价是改任何一项都要重跑 verify。MySQL 档取通道生效的复制过滤(`performance_schema.replication_applier_filters`),并要求目标 `replica_skip_errors=OFF`、`replica_exec_mode=STRICT`:这两个开关让应用出错的事件被直接跳过,开着就拒绝。
   - **etcd 回档**:映射只在 etcd 里,回档之后它说没翻转不算数。cutover、重跑 prepare、rollback 都先读目标上的翻转标记。标记没来得及写的情况,靠解冻之前核「目标闸门被这个 run 打开过且写者连着」,成立就不解冻,退出码 3。
   - TiDB 档要求 `primary_ts >= start_ts`(否则是同名旧 changefeed 留下的行),且物理时间不早于源库当前 TSO 往前 4 个 sync point 间隔。`VerifiedMs` 取 `primary_ts` 的物理时间,不取工具开始的时刻。
   - 身份和配置都看不出的:`resume --overwrite-checkpoint-ts`、往目标注入空事务占掉 GTID 这类跳过。verify 之后做了这种事,位置、延迟、哨兵全都对得上。手册 §3 明确禁止;工具不靠自觉,在 cutover 的冻结窗口里把两边全量再比一次(第 4 步的「静止比对」),比不过不翻转。
   - **TiDB 不比 `ADMIN CHECKSUM TABLE` 的校验和本身**:它把 `table_id` 算进去,官方文档明说同样的数据、不同的 `table_id` 校验和不同,而 BR 和 TiCDC 建的表 `table_id` 都和源不同。比 `Total_kvs`(和 `table_id` 无关,能发现索引和行对不上)、行数,再加逐行摘要。
   - **逐行摘要的拼法**(2026-11-12 改):每列各取一次 `MD5`,`NULL` 用一个不是十六进制的字符顶替,拼起来再取 `MD5`,取高 64 位按 `BIT_XOR` 合并。每列占的长度固定,一行只有一种拼法。原来照 sync-diff-inspector 用 `CONCAT_WS(',', ...)` 把各列的值直接连起来,值里有逗号时有歧义:`('a,b','c')` 和 `('a','b,c')` 连出来是同一串。`BIT_XOR` 和行序无关,但两行完全相同会互相抵消,所以要求每张表都有主键(第 1 步)。
   - **表的定义也比**(2026-11-12):只比数据时,目标少一个唯一约束、列类型或排序规则不同,摘要照样相同,翻转之后行为却不一样。每张表读 `information_schema.columns`(类型、排序规则、可空性、缺省值、生成方式)和 `information_schema.statistics`(主键和每个索引的列序、前缀长度、升降序、唯一性、索引类型),写成逐行文本,两边一字不差才算相同;不同时报出只在一边出现的行。源和目标是同一种后端(plan 核),所以不做归一化:同一份定义在两个版本上展示不同(比如整数的显示宽度)也判不一致,要求两个集群同版本。表选项、注释、`CHECK`、外键、分区不比:表选项两边本来就可以不同(自增游标、TTL 开关);其余几样没有纳入,靠全量导入把定义原样带过去。
4. `cutover`。要求有一次足够新的 `verify` 成功记录(默认 6 小时内),否则拒绝。切换窗口里除了一次全量比对,只做快操作:
   - 冻结之前:核复制流的身份和配置摘要没变、延迟低于阈值,在回滚掉的事务里试一遍两侧闸门的权限;目标上重查全部账号(ACTIVE、`-roster` 名册、维护、注册、schema)存在,两侧 `SHOW GRANTS` 比这个库和全局的授权,缺一个就拒绝;抓 `-metrics-targets`,任何进程不认识目标集群就拒绝;verify 记下的比对耗时(`Move.VerifyTookMs`)不小于 `-compare-budget` 也拒绝,窗口里的那次比对明知装不下就不去冻结。不过就拒绝,什么都没变。
   - 源库 `FreezeWriters`。它拿到所有写者的 slot 行锁才推进 epoch,所以在途事务都已提交,之后的事务在闸门上被拒,业务收到可重试错误。
   - 在源库写哨兵行(`db_move_sentinel`,和闸门表一起预建,切换时不做 DDL)。
   - 等复制追上:TiCDC 的 checkpoint 不小于哨兵之后取的 TSO,MySQL 用 `WAIT_FOR_EXECUTED_GTID_SET`,而且目标能读到哨兵行。超过预算(默认 30 秒)自动回滚。
   - **静止比对**(2026-11-12):这时源库冻结、复制追平、目标闸门还没开,两边都不动,把全量再比一次(和 verify 同一套比法)。读当前数据就行,不用 syncpoint;MySQL 档直接比两侧主库,源库冻结着,`CHECKSUM TABLE` 的读锁挡不到写入。不一致就不翻转,按下面的顺序回滚,并清掉 verify 记录(`errTargetDiverged`,退出码 2)。它拦的是 verify 之后复制被跳过一段:位置和哨兵只证明复制「到了」,证明不了中间没少。排在记目标位置前面,比不过时还没碰过目标。
     - 代价是冻结窗口变长,约等于 verify 的比对耗时,这段时间这个库读写暂停。它的时限单独给(`-compare-budget`,默认 30 秒),不占 `-budget`:`-budget` 原来挡的是「复制追不上时源库冻着干等」,库大了比对要很久,不能因此把这一条也放宽。愿意停多久由运维用参数明说,工具不按 verify 的耗时自动放宽。
     - 库大到不能接受时用 `-skip-final-compare` 显式跳过:标准错误输出告警、写进本地日志,`Move.FinalCompareSkipped` 和翻转同一次 CAS 写进映射。跳过之后只剩 audit 能发现漏写,那时已经翻转。缺省不跳过。
     - 源库上不过闸门的后台删除(TiDB 的 TTL 任务)冻结之后照样跑,撞上这次比对会判不一致并回滚,没有数据损失,重跑 verify 即可。
     - **冻结之前核两侧的表都关着 TTL**(2026-11-19,`requireTTLOff`)。上一条只是代价最小的一面:翻转之后 audit 读的是冻结的源库的**当前数据**,源库的 TTL 任务每过一个 `TTL_JOB_INTERVAL` 接着删过期行,audit 必然对不上,冻结的源库也不再是翻转那一刻的原样。所以 cutover 预检逐表看 `SHOW CREATE TABLE`(TTL 属性不在 `information_schema` 里),任何一侧有表是 `TTL_ENABLE='ON'` 就拒绝并点名,由运维在源集群逐表关掉。关表属性而不是全局开关 `tidb_ttl_job_enable`:全局开关连别的库一起停,而且总要再打开,那时源库这几张表又接着删;表属性关掉之后一直留到 cleanup 删库。目标的从 BR 恢复起就是 `OFF`(TiCDC 的下游也被强制成 `OFF`),audit 通过之后由运维打开。属性关掉之后已经开始的任务不会立刻停,所以预检再读 `mysql.tidb_ttl_table_status`(2026-11-26):这个库的表还有任务在跑也拒绝。判据是 `current_job_id` 非空而且属主心跳 `current_job_owner_hb_time` 在 10 分钟之内。不只看 `current_job_id`,是因为关掉 TTL 之后属主节点死掉的任务没有人接手,那一行会一直留着,搬库会被它永远卡住;把还在跑的误判成没在跑时,静止比对仍会拦下,只是多回滚一次。
   - 把目标位置 CAS 写进映射(`Move.TargetPoint`)。窗口崩在打开目标闸门之后时,重跑复用它,不重读:重读的位置已经包含那次打开,audit 会报不一致。
   - 查目标 processlist(TiDB `cluster_processlist`,MySQL `performance_schema.threads`):锁定的账号连着就回滚,`ACCOUNT LOCK` 不踢已有连接。没锁的账号只看连到这个库的。
   - `ACCOUNT UNLOCK`,再打开目标库闸门(`ReleaseWriters`,闸门表是复制过去的冻结点)。解锁排在前面:解锁之后、闸门打开之前连上来的写者还是过不了闸。两步都幂等,重跑接着做。
   - etcd CAS 翻转映射。**这是提交点。** 同一次写里记下 `-sync` 的 TiCDC 地址(`Move.FeedEndpoint`,cleanup 用)和有没有跳过静止比对。
   - 在目标库写翻转标记(`db_move_sentinel` 里按 run id 算的一行)。映射只在 etcd 里,etcd 回档之后 `rollback` 读到的是翻转之前的状态,解冻源库就分叉了。标记和目标的数据在一起,`rollback` 先读它。写不成回退出码 2,重跑 cutover 补上,翻转不受影响。
   - 各进程 Watch 到后丢弃旧连接,重试的请求落到新位置。源库保持冻结,旧进程写不进去。
   - 回滚的顺序不能反:**先写一次映射让还在路上的翻转失效,再把目标账号锁回去,再解冻源库**。解冻之后源库的闸门表复制过去,目标又是 `writable=1`。没记过目标位置就没解锁过,不碰目标:回滚常常就是因为目标连不上。翻转结局未知、etcd 又不通时绝不解冻,退出码 3,等 etcd 恢复后重跑。
5. `rollback`:翻转之前可用,先读目标上的翻转标记(读到就拒绝),把账号再锁一遍,作废映射,解冻源库。翻转之后拒绝,只能反向再搬一次。目标连不上时什么都核不了,默认拒绝,确认它没收过写入之后加 `-target-lost`。
6. `audit`:翻转后对冻结的源库和目标库跑全量校验和(目标站在翻转之前记下的位置上),核各进程上报的映射版本。不一致退出码非 0。比对之前先核源库没有 TTL 删除(2026-11-26,`requireFrozenSourceUntouched`,和 cutover 预检同一个判据):源库读的是当前数据,cutover 之后 TTL 又被打开的话,它删掉的过期行会被算成不一致,所以这时拒绝并说明原因,不去比。目标读的是记下的位置,目标上的 TTL 不影响。`route_meta`、`writer_slot` 单独比,允许目标正好多一次 release;`db_move_sentinel` 不比,窗口重跑时源库多一行新哨兵,和业务数据无关。
7. `cleanup`:保留期(默认 7 天)过后才允许删源库,必须显式 `-confirm-drop`,要求 `audit` 成功过,删之前核闸门确实是这个 run 冻结的。
   - **删之前核复制流已经撤掉**(2026-11-12)。`DROP DATABASE` 也会被复制:翻转之后 changefeed 没 remove(或只 pause)、通道只 `STOP REPLICA` 没 `RESET REPLICA ALL` 时,源库的 DROP 顺着它到达目标,正在收写入的整个库被删。反向搬时 `-retention 0s` 翻转完立刻 cleanup,最容易撞上。
   - 核的是 `Move.VerifiedFeed` 记下的那一条,所以 `cleanup` 要带 `-sync`(必填,不给就拒绝)。TiDB 档问 TiCDC:查得到就拒绝,不管状态;只有 TiCDC 明确回「没有这个 changefeed」(HTTP 400 加 `ErrChangeFeedNotExists`)才算撤掉,光秃秃的 404 不算(地址写错碰到别的 HTTP 服务也是它)。MySQL 档连目标读 `performance_schema.replication_connection_configuration`,这个通道还有配置就拒绝。查不成一律拒绝。
   - **TiCDC 说「没有」之前先核它健康**(2026-11-19,`requireHealthy`)。查 changefeed 答的是 owner 内存里的那一份:owner 刚接任、还没把 changefeed 装进去,或者集群里各节点版本不一致(滚动升级到一半)时,还在的 changefeed 它也答 `ErrChangeFeedNotExists`。这两种情况 `GET /api/v2/health` 都报不健康,所以先问健康、再问 changefeed,不健康按查不成拒绝。2026-11-26 对着 tiflow `release-8.5` 的源码核过这两条:owner 的 `Tick` 先答查询(`handleJobs`),再判版本一致(不一致直接返回),最后才把 changefeed 装进内存并置 `changefeedTicked`;查不到时 `GetChangeFeedInfo` 回 `ErrChangeFeedNotExists`,中间件按 400 回 `{error_msg, error_code}`;`isHealthy` 在没 tick 过、版本不一致时回 false,健康接口这时回 500,健康时回 200。健康检查和查询是两次请求,中间正好换 owner 时新 owner 还没装好 changefeed,仍会答「没有」;所以「没有」要隔 3 秒确认两轮都这样答才算数(`StillExists` → `askOwner` 两次):隔开之后新 owner 要么已经装好(答「还在」),要么还不健康(拒绝)。真实 TiCDC 上仍没跑过,手册 §10 有核法;新架构的 TiCDC(`pingcap/ticdc`)是另一份代码,没核。
   - TiDB 档只认 cutover 读这条流用的 TiCDC 地址(`Move.FeedEndpoint`):换一个 TiCDC 去问,答「没有」不说明它撤掉了。反向搬时两个方向的 changefeed 常常同名,分别在两个集群的 TiCDC 上,照抄上一次的 `-sync` 就会问错。同一个 TiCDC 集群换了地址时用 `-allow-addr-mismatch`。MySQL 档查的是目标,靠连接串地址和 `SqlClusters` 的核对绑定。
   - 核完紧接着 DROP。只认记下的那一条流;翻转之后另起的同方向复制工具不知道,手册写明要自己撤。

玩家感知:存盘在 scene 内存里按原序号退避重试,不丢;RPC 回可重试错误。窗口的长度是等复制追平的几秒加一次全量比对:小库秒级,大库约等于 verify 的比对耗时(或者显式跳过比对换回秒级),压测确认。

### 8.3 约束

- 写者账号要在目标集群提前建好,闸门表随复制过去,boot 授权继续有效。
- 迁移中 DDL 禁止,`-migrate` 看到 `state=MOVING` 拒绝。
- 不过闸门的工具在迁移期间禁用,手册 §2 有清单。`admission_recover` 同事务锁 `route_meta` 判 `writable`,冻结就拒绝,而且必须配 `MMORPG_DB_PLACEMENT`。
- **修复身份**(负责人 2026-11-19 定):直接改业务行的数据修复工具(`create_residual`、`admission_recover`)用第五种主体 `MMORPG_SQL_REPAIR_PRINCIPAL`,与 runtime / registrar / maintenance / schema 都不同;维护身份不授业务表。
  - 为什么:维护身份能冻结、解冻、改闸门行,再给它业务写,就是一把钥匙既能关闸又能改数据,泄露或误用时影响面最大,审计里也分不出排空操作和数据修复。修复身份反过来动不了闸门和名册。
  - 授权由 `maintenance_drain.ps1 render-repair-role` 按两个工具实际执行的语句逐表生成,闸门行只读、墓碑只能插入;内容与操作步骤见 PITR 手册 §4.1a。
  - plan 与 apply 用同一个修复身份,不再单设只读身份:plan 本来就在修复窗口里跑,修复账号平时锁着,多一套口令换不来多少。
  - 列级授权(只许改某几列)没用:TiDB 上列级权限的行为没在真库核过,先按表级授,真库核过之后再收紧。
- 一次只搬一个逻辑库。`plan`、`prepare` 看到别的库在搬就拒绝。
- Java 进程(网关的 `mmorpg` 库)不做动态拨号,翻转后滚动重启,手册 §9。`java/authority_jdbc` 把闸门冻结映射成可重试的 `WriterFrozenException`(`SQLTransientException`,SQLSTATE 40001)。

### 8.4 单个库压力大时按层处理(2026-12-07)

负责人 12-07 问「某个库压力大了怎么拆」。结论:按压力所在的层处理,不做单个逻辑库的在线拆分。

| 压力在哪 | 怎么处理 | 现状 |
|---|---|---|
| 整套 TiDB 集群(CPU、IO、容量) | 原地加 TiKV / TiDB 节点,Region 自动拆开、重新均衡 | TiDB 自带,不用改代码 |
| 一套集群太大,要分成两套 | 开新集群,按 §8.2 整库搬,一次一个库 | 代码在,[搬库手册](../ops/db-move-runbook.md)头部写着未编译、未测试、未演练 |
| 64 个存档库或 64 个目录片里的某一个 | ID 打散后再取模,正常不会只有一个库热。真热了先用 KeyViz 查表内热点,再把它单独搬到一套集群 | 同上 |
| 一个逻辑库的写者闸门(每笔写事务的主锁都在 `writer_slot`,原来只有 1 个 Region) | 加节点、搬集群都提不高,要改表的物理布局:按槽号哈希分 64 区并禁止合并,一个槽一个 Region(12-07 取 16 区,12-10 复核改成 64) | 12-07 已落码、12-10 改分区数,未编译([闸门设计](./db-write-fencing-mysql.md)「2026-12-07 闸门表按槽号哈希分区」) |
| 预切过的表(`player_store`、目录、收件箱) | 预切的同时设 `merge_option=deny`,否则 PD 一小时后把空段合回去;BR 恢复、TiCDC 都不带表属性,搬库或恢复之后重放 | 12-07 补上 go/db 的 `player_store`;队列表(审计发件箱)故意不设,见 `go/db/cmd/migrate/presplit.go` 文件头;12-11 收件箱三张改由 `player_inbox -migrate` 自动做,其余带 `PRE_SPLIT_REGIONS=4` 的表逐张定了不补(§8.5);同日这批表连同 `role_fence` 全部改成聚簇主键,建表语句不再带这个选项(§8.6);12-13 匹配库每场战斗都写的九张表改成哈希分区、另七张补了预切(§8.7) |
| 单行热点(同一行被高频改,比如一个帮会的金库) | 改业务键设计(拆行、攒批);分库、加节点都解决不了 | 按功能各自设计 |
| 单个业务库超过一整套专用集群 | 不做应用层分库(12-07 定):TiDB 上单个库加节点就能摊开,闸门已分区;这一档在 TiDB 上撞不到 | 不做(§1「以后按业务键拆」作废) |
| 把一个库里的部分玩家搬到新库,或上线后加库只接新号 | 写权行加「已搬走」墓碑、改目录、在途存盘改道(§7) | 不做(10-31 定) |

为什么不做单库在线拆分:

- 在 TiDB 上,逻辑库只是命名空间,数据压力加节点就能摊开。真正按库计算的只有写者闸门,而存档和目录都已预切成 64 份。
- 在线拆分要写权行墓碑、在途存盘改道、加权选库,是存档链路上风险最高的一类代码。预切 64 份之后用不着它。
- 前提是 K 在上线前定够。所以 prod 的 TiDB 档存档库数由部署脚本强制 64([总体方案](./player-data-tidb-scaling-plan.md) §7.2 决定 1),目录片数早已如此(§5.1)。
- MySQL 档没有「加节点」这一层:一个逻辑库就是一台主库,K 就是存档最多能摊开的主库数。部署脚本不钉 MySQL 档的 K(连接总账按小 K 规划),选 K 时按将来要用的主库数定。

还缺数据的一项:单个逻辑库闸门的写上限。这得靠压测,代码里给不出来。闸门设计稿里排好的压测(单存档库,副本 1→2→4)跑完后,再判断流水库 `mmorpg_global_ledger` 这类只有一个闸门的高写业务库要不要提前拆。撞上上限时,先按那里写好的路线预切 `writer_slot`,不够再按业务键分库。

(12-07 更正,上一段原文保留)负责人要求先按最标准的定、不等压测。闸门的单 Region 热点从结构上就推得出来,已直接改成按槽号哈希分区。压测照跑,用来确认改后的形状,不再决定拆不拆库。业务库在 TiDB 上不做应用层分库。

**拍板的标准做法**(12-07,一句话一层):

1. **预分片**:逻辑库数一次定够(存档 64、目录 64),远多于物理集群数,玩家到库的映射永不重算。扩容只搬整库,不重哈希。业界做法同此:Vitess 的 keyspace 分片,以及「先开大量逻辑分片、按需映射到物理库」的预分片。
2. **容量**:同一 TiDB 集群原地加 TiKV / TiDB 节点。TiDB 的设计本意就是让应用不分库。
3. **热点**:从键设计上消掉。
   - 键本身打散的用聚簇主键(`player_store`、`player_route`);
   - 单调键用 `AUTO_RANDOM`(`owner_transition_log`),或者 `NONCLUSTERED` 加 `SHARD_ROW_ID_BITS`;
   - 每笔事务都碰的小表用哈希分区并禁止合并(`writer_slot`);
   - 「状态 + 时间」打头、给后台循环用的索引,写入永远落在末尾,预切治不了:整张表按后台分工用的那个 ID 哈希分区,分区号等于片号,表属性用 `merge_option=allow`(2026-12-13 补;匹配库九张热表,§8.7);
   - 预切过的常驻表设 `merge_option=deny`。代码里做了三张:`player_store`(go/db 的 `presplit.go`)、`writer_slot`(`DenyWriterSlotRegionMerge`)、`player_route`(`route_tool tidb-prepare`)。
     - **2026-12-10 复核更正**:原文写「一律」,和代码对不上。建表语句只带 `PRE_SPLIT_REGIONS=4` 的那批表(`account_role*`、`player_name`、`player_name_owner`、公会资产 7 张、`owner_record`、`role_fence`)代码里没有设,它们归[开服就绪](./tidb-phase1-and-launch-readiness.md) §5.2 第 2、3 条的预切脚本(P1-3,还没写)。
     - 写那个脚本要知道的两件事(12-10 核实,出处见[闸门设计](./db-write-fencing-mysql.md)「2026-12-10 复核」第二部分):
       - 属性要在预切后一小时内设。空表的切点过了 `split-merge-interval` 就被合掉。分区表补设属性后 PD 会按分区边界重新切开;不分区的表补设属性切不回来,要重发 `SPLIT`。
       - `PRE_SPLIT_REGIONS` 只切行数据。这批表都是非聚簇主键,每次插入还要写一条主键索引,那条索引建表时只有一个 Region,要另发 `SPLIT TABLE … INDEX`。只防合并、不切索引,开服时的热点还在索引上。
     - 这批表开服时接不接得住,按量看(推算):目录的几张分在 64 个库里,王者量级建角峰值 1 万~5 万/s 时每库每表 156~781 笔/s,单个索引 Region 接得住。`role_fence` 每个参与的逻辑库一张,不分片的业务库里没有 64 个库替它分摊,玩家第一次用到这个库时各插一行,开服头几分钟是它最热的时候,脚本先处理它。
     - **2026-12-10 再更正(同日)**:上面那份清单不全;`role_fence` 已经在代码里补上,不再等脚本。
       - 清单:带 `SHARD_ROW_ID_BITS=4 PRE_SPLIT_REGIONS=4` 的表,proto 声明的有 60 张(目录 `account_role*` 6 张、好友 4、帮会 29、邮件 2、匹配 8、收件箱 2、交易 9),手写建表语句的还有 `player_name`、`player_name_owner`、`role_fence`。「公会资产 7 张」是错的。`owner_record` 的建表语句目前没有代码执行(`OwnerAuthority.Mode=enforce` 还被配置拒绝),等它启用时再算进来。
       - `role_fence` 已做:`rolefence.EnsureSchema` 在 TiDB 上调 `authoritysql.PresplitByScatteredID`,先设 `merge_option=deny`,再把行数据和主键索引各按 i×2^59(i=1..15)切成 16 段。七个参与库走的是同一个入口,一处改全。
         - (2026-12-11 更正)`role_fence` 已改成聚簇主键(§8.6):没有单独的主键索引了,只发一条按主键值切的 `SPLIT`。下面「行数据和主键索引用同一组切点」那一条说的是改之前的布局。
         - 能直接做,是因为它三条都满足:主键是单列的打散 ID,在 [0, 2^63) 上均匀,切点可以等分;行从不删除(删角只留墓碑),禁止合并不会攒下空 Region;每笔受护栏的事务都要锁它的行,开服时确实热。
         - 行数据和主键索引用同一组切点:`SHARD_ROW_ID_BITS=4` 把分片号放在 `_tidb_rowid` 符号位之下的 4 位,分片边界正好也是 i×2^59,就是建表时 `PRE_SPLIT_REGIONS=4` 切的那 15 个点。行数据重发一遍,是为了补救「表建得早、切点已经被合掉」的库。
         - 两条 `SPLIT` 用数字边界的 `BY (…)` 写法,迁移账号的语句白名单(`statement.go` 的 `schemaSplitStatement`)本来就放行,白名单没有放宽。
         - 16 段不是上线后改不了的参数:数据多了 TiKV 按大小继续分裂,也可以随时在线加切点。
         - 失败按迁移失败算,和闸门表的禁止合并同一处理:迁移在开服前跑,重跑幂等。
       - (2026-12-11:下面三条是按非聚簇主键写的。表改成聚簇之后判据换了,见 §8.6「预切规则跟着怎么变」;原文保留)其余的表不能照搬,每张要先定三件事,归 P1-3:
         1. 行会不会删。非聚簇表的行按 `_tidb_rowid` 往后追加(每个分片一条尾巴),行会删的表(邮件、申请、挂起操作、欠发记录这类)设了禁止合并,删空的旧 Region 永远合不掉。只有行常驻的表能设。
         2. 索引的第一列是不是打散 ID。是,就按 i×2^59 等分(多列索引后几列补 0);名字、账号开头的要按真实分布定切点;时间、状态开头的不该切(写入只落在尾部,切了没用)。
         3. 开服时够不够热。每张表多占 32 个永久 Region,不热的不必做。

         三条都过、而且主键是单列打散 ID 的表,可以直接调 `PresplitByScatteredID`。
       - **2026-12-11 逐表定案**:这批表已经逐张定完,结论和依据见 §8.5。收件箱三张改由 `player_inbox -migrate` 自动做;其余都不补(行会删、不在开服的写入热路径上,或已被 64 个目录库分摊),没有一张用到 `PresplitByScatteredID`。上面写的「proto 声明的有 60 张」实际是 70 张。这一项不再归 P1-3:没有待写的预切脚本了。
       - (**2026-12-11 已定:改,并已落码,见 §8.6**;以下是当时的原文)没采用、记下备查的做法:把这批以打散 ID 为主键的表改成聚簇主键。按本条第一小条(键本身打散的用聚簇主键)它们本该聚簇,「非聚簇加 `SHARD_ROW_ID_BITS`」是 ID 还单调时留下的。改了以后没有单独的主键索引:按主键加锁和插入各少写一个键,点查少一次回表,预切只用按主键值切一条。这次没做:锁到的键会变,各服务按「行键和主键索引键分在两个 Region」做过的死锁分析(例如 `go/guild/internal/data/asset_store.go` 文件头)要逐表重做并在真库上跑,而这次只读代码、不跑测试。改不改由负责人定。
     - 先插后删的队列表(审计发件箱)不设,设了空 Region 只增不减,见[审计发件箱](./player-audit-outbox.md) §3「TiDB 预切」。
4. **隔离**:集群到了运维上限(故障半径、升级窗口),或者某个库要单独隔离时,把整库搬到别的集群(§8.2 dbmove)。
5. **不做**:单库在线拆人、上线后加库只接新号、业务库按业务键分库。K=64 预分片之后都用不着,而且是存档链路上一致性风险最高的代码。
6. **MySQL 档**(只用于开发和小规模部署)没有「加节点」这一层:K 就是最多能摊开的主库数,按将来要用的主库数定。

**复核负责人转来的一份外部分析**(12-07;负责人说明「复制给你的不一定对」,以下按源码逐条核对):

- **对的**:K 上线前定够、加节点、整库搬集群、不做单库在线拆分。这就是上面的预分片做法。
- **错一**:说 `player_store` 配了 `NONCLUSTERED + SHARD_ROW_ID_BITS`。实际是聚簇主键 `(player_id, kind)`(`proto/common/database/mysql_database_table.proto` 的 `player_store`;`presplit.go` 的 `requireClustered` 也核它)。这才是 TiDB 的标准:键已打散就用聚簇,点查不回表;`SHARD_ROW_ID_BITS` 是给单调键用的。
- **错二**:说加 TiKV 之后「TiDB 自动拆散,业务完全无感」。漏了加机器也解决不了的一类,即单 Region、单行热点。本仓就有一例:每笔写事务的主锁都在 `writer_slot`,原来只有一个 Region。已改。
- **错三**:说搬库的冻结窗口「几秒」。`cutover` 默认在冻结窗口里把两边再全量比对一次,窗口约等于上一次 `verify` 的耗时,上限由 `-compare-budget` 兜住。要缩短只能加 `-skip-final-compare`,代价是差异要到翻转之后的 `audit` 才能发现([搬库手册](../ops/db-move-runbook.md) §4 第 5 步)。
- **偏的**:把「PD 的 TSO 授时上限」当成分集群的主要理由。TSO 是批量授时,上限很高,实际先撞上的是故障半径、升级窗口这类运维上限。对 1/64 的玩家来说,单集群远没到顶。
- **漏的**:预切不设 `merge_option=deny`,PD 一小时后就把空段合回去;BR 恢复、TiCDC 都不带表属性,搬库后要重放。这两条已补进 go/db 的预切、`dbmove cutover` 和搬库手册第 8 步。

### 8.5 带 `PRE_SPLIT_REGIONS=4` 的表逐张定案(2026-12-11)

§8.4 第 3 条留下的那批表,这里逐张给结论。只读了代码,没有编译、没有连过 TiDB;交给 Gemini 的验证命令和真库核对项在 `docs/PROGRESS.md` 2026-12-11 的条目里。

**2026-12-11 同日更正(§8.6)**:本节是按非聚簇主键判的,写完当天这批表全部改成了聚簇主键。读本节时注意三点:

- 各表「行会不会删」「主键与索引的首列」「开服当天的写入」是读代码得到的事实,仍然有效,§8.6 的逐表判断用的就是它们。
- 结论列里「会删」这个理由不再成立:聚簇之后行数据不会成片删空,判据换成「行和每条索引都不会有一段键范围被成片删空」。补预切的表没有变,仍然只有收件箱三张和 `role_fence`:其余的表要么不在开服的写入热路径上,要么有按时间排、配保留期清理的索引,要么已经被 64 个目录库分摊。
- 凡写「行数据按 i×2^59 切」「主键按片号切」「调 `PresplitByScatteredID` 切主键索引」的地方,切法都改成了按聚簇主键的值切,没有单独的主键索引。文末留给负责人的两处判断也在 §8.6 定了。

**结论**

- **补了三张,都是收件箱的**:`player_inbox_stream`、`player_inbox_item`、`player_inbox_audit`。`player_inbox -migrate` 在 TiDB 上给它们设 `merge_option=deny`,行数据按 i×2^59 切 16 段,每条索引按片号每 4 片切一刀(16 段)。代码在 `go/player_inbox/internal/inbox/presplit.go`,原来手册里的手工 SQL 作废。
- **其余的都不补**,原因分三类,见下面各表的最后一列:行会删;不在开服的写入热路径上;已经被 64 个目录库分摊。没有一张表落到「直接调 `PresplitByScatteredID`」那一类。
- **顺带修了一处**:`data_service -migrate` 对表齐全的库整库跳过,流水库 `role_fence` 的禁止合并和预切、各库 `writer_slot` 的禁止合并在恢复之后重跑也补不回来,和[搬库手册](../ops/db-move-runbook.md)写的不符。现在跳过建表之后仍然重放这两样(`go/data_service/internal/store/schema.go` 的 `replayTiDBPlacement`)。

**清单更正**:§8.4 写「proto 声明的有 60 张」,实际是 70 张。其中 60 张是 §8.4 列的;2 张是 `player_name`、`player_name_owner`,proto 里也声明了,§8.4 把它们算在手写建表那边;多出来的 8 张是流水库的 `transaction_log`、`player_snapshot`、`rollback_audit_log`、`gm_recall_batch`、`gm_recall_op`、`gm_recall_seq`、`gm_recall_source`,和每个存档库里的 `player_centre_database`,下面一并定了。收件箱带这个选项的只有流表和条目表,审计表只有 `SHARD_ROW_ID_BITS=4`,但手册的手工 SQL 一直包括它,这次一起做了。`owner_record` 的建表语句仍然没有代码执行,不在内。

**三条判据怎么用的**

1. 行会不会删。读的是各服务全部非测试代码里的 `DELETE`,包括删角清除(`role_fence_purge.go`)和保留期清理。
   - 这条判的是「禁止合并之后会不会留下删空的 Region」。按保留期删、处理完就删的表,行按 `_tidb_rowid` 的顺序成片消失,旧 Region 整个删空,这类不能设。
   - 只在删角清除时删行的表不一样:删的是零散的几行,不按键序,一个 Region 里要所有角色都删光才会空。下面仍然如实标「删角时删」;这类表里只有收件箱流表因为确实热而设了,其余本来就不热。
   - 索引也要看。表属性管整张表的键范围,索引项跟着列值变:首列之后是时间的索引(`(shard, state, updated_ms)` 这种)会在片内按时间往后移,旧位置的索引项被删掉。收件箱条目表和流表各有一条这样的索引,见下面「收件箱」的说明。
2. 主键和索引的首列。发号器的 ID 是 `MixID` 打散过的 63 位值(`go/shared/idsegment`,C++ 侧 `guid_segment_client.cpp`),在 [0, 2^63) 上均匀。各服务的号段标签:`player`(login 的 `player_id_minter.go`)、`guild`、`guild_asset_op`、`friend_request`、`trade_listing`、`trade_asset_op`、`mail`、`mail_asset_op`、`battle`(match 的对局号、战书号也用它)、`txlog`。下面「打散」指首列是这类 ID;没追到发号处的写明「未追到」。
3. 开服当天在不在写入热路径上。必经的链是登录、建角、进场、战斗结算、存盘。每场战斗的个人结算原件由 match 整份写进收件箱(`go/match/internal/authority/completion.go` 的入箱请求;`go/player_inbox/etc/player_inbox.yaml` 的 `EnqueueTypes: [PLAYER_INBOX_MSG_BATTLE_SETTLEMENT]`;[战斗结算恢复](./battle-result-recovery.md)头部)。好友、帮会、邮件、交易、切磋与残局都要玩家主动去做,不在这条链上。

**收件箱(`mmorpg_player_inbox`,单库)——已补**

文件都在 `go/player_inbox/internal/inbox/`。

| 表 | 行会不会删 | 主键与索引的首列 | 开服当天的写入 | 结论 |
|---|---|---|---|---|
| `player_inbox_item` | 不删。删角只抹掉内容(`role_fence_purge.go:35` 是 `UPDATE`);终态行到期只清空载荷(`store_maintenance.go:149`) | 主键、唯一键、两条索引全以 `shard` 开头(0..63,`mix64(player_id) % 64`,均匀) | 每场结算每人插一行(`store_enqueue.go:173`),之后投递、终结各改一次 | 已补:禁止合并,行 16 段,四条索引各按片号切 16 段 |
| `player_inbox_audit` | 不删,只有 `INSERT IGNORE`(`store.go:453`) | 主键以 `shard` 开头,没有别的索引 | 每次入箱、终结各插一行 | 已补:禁止合并,行 16 段,主键按片号切 16 段 |
| `player_inbox_stream` | 删角时删(`role_fence_purge.go:32`),别处不删 | 主键、一条索引都以 `shard` 开头 | 每场结算每人改两次(`store_enqueue.go:189`、`store.go:497`),角色第一次入箱时插一行(`store.go:485`) | 已补:禁止合并,行 16 段,两条索引各按片号切 16 段 |
| `player_inbox_gift_refund` | 先插后删的队列(`gift_refund.go:263`) | 以 `shard` 开头 | 赠礼退款才写 | 不补(会删、不热;建表也没带预切) |
| `player_inbox_gift_ledger`(2026-12-21) | 不删(付费记录) | 主键、索引都以 `shard` 开头 | 付费赠礼到账才写一行,每名送礼方每周至多 5 行 | 不补(不热;写入量真上来再加进 `presplit.go` 的表清单) |

- 切点为什么按片号:这几张表的键不以打散 ID 开头,i×2^59 用不上。片号是 `mix64(player_id) % 64`,64 个值均匀,每 4 片一段正好 16 段;切点只给片号,后几列补 0。
- 流表按字面是「行会删」的表,这里仍然设了禁止合并,是按上面第 1 条的理由判的:它每个角色每个域一行,只在删角清除时删,删不空一个 Region;而它每场结算都要写,不设的话切点过一小时就没了。要改回不设,只动 `presplit.go` 里的表清单。
- 已知代价:条目表的 `idx_player_inbox_item_0 (shard, state, updated_ms)` 和流表的 `idx_player_inbox_stream_0 (shard, notify_due_ms)` 在片内按时间往后移,未终结的条目、待提醒的流各占一小段会被删掉的键。这一段只有在两次清理之间攒到一个 Region 的分裂大小才会多留下一个空 Region,按键的大小粗算要每秒几千场结算持续写才到这个量(推算,没压测)。真攒多了,`ALTER TABLE … ATTRIBUTES DEFAULT` 撤掉属性,PD 会把空段合掉,随时可做、不动数据。
- 索引名从表的 proto 选项读,不手抄:手册原来写的 `idx_player_inbox_stream_1`、`idx_player_inbox_item_1` 序号错了(proto2mysql 从 0 起编号,`proto2mysql.go` 的 `indexNameFor`),后加的 `(shard, player_id, state)` 也漏了。(2026-12-24 这一条加宽成 `(shard, player_id, state, domain, seq)`,见 §8.7「按人读历史表」第 5 处。)

**目录(`<目录库>_<片号>`,生产 64 个库)——不补**

这 8 张每个目录片一份,角色行、名字副本按玩家分片,名字行按名字分片,账号引用按账号分片。建角峰值 1 万~5 万/s 时每库每表 156~781 笔/s(§8.4 的推算),一个索引 Region 接得住;要补就是 64 个库各多 32 个永久 Region。文件都在 `go/data_service/internal/store/`。

| 表 | 行会不会删 | 主键与索引的首列 | 开服当天的写入 | 结论 |
|---|---|---|---|---|
| `account_role` | 不删,删角只留墓碑(`account_role_removal.go:206` 是 `UPDATE`) | 主键 `player_id`,打散;没有别的索引 | 建角每个角色插一行(`account_directory_steps.go:227`) | 不补:三条里前两条都满足,第三条被 64 个库分摊掉了。负责人要补的话,在 `migrateDirectoryShard` 里对它调一次 `PresplitByScatteredID` 即可 |
| `account_role_ref` | 会删(`account_role_ref.go:489`) | 主键 `(account, player_id)`,首列是账号串,分布没有依据;另两条索引首列是状态、`player_id` | 建角每个角色一行 | 不补(会删;首列是账号) |
| `account_role_removal` | 会删(`account_role_removal.go:233`、`account_role_name.go:242`) | 主键 `player_id`,打散 | 删角才写 | 不补(会删、不热) |
| `account_role_rename` | 会删(`account_role_name.go:239`) | 主键 `player_id`,打散;索引首列是状态 | 改名才写 | 不补(会删、不热) |
| `account_role_trade` | 会删(`account_role_trade_store.go:479`) | 主键 `listing_id`,打散(`trade_listing`);索引首列是状态 | 角色交易才写 | 不补(会删、不热) |
| `account_role_transfer_receipt` | 没查到删除语句 | 主键 `tx_id`,未追到发号处 | 角色过户才写 | 不补(不热) |
| `player_name` | 会删(`player_name_store.go:131`、`:159`、`:164`:改名、删角放名) | 主键 `name_norm`,是名字,分布没有依据 | 建角每个角色一行 | 不补(会删;首列是名字) |
| `player_name_owner` | 会删(`player_name_store.go:122`) | 主键 `player_id`,打散 | 建角每个角色一行 | 不补(会删) |

**流水库(`<目录库>_ledger`,单库)——不补**

文件都在 `go/data_service/internal/store/`。

| 表 | 行会不会删 | 主键与索引的首列 | 开服当天的写入 | 结论 |
|---|---|---|---|---|
| `transaction_log` | 按保留期删(`transaction_log_store.go:101`,按 `shard, timestamp_sec` 成片删) | 主键 `tx_id` 打散(`txlog`);七条索引里首列是玩家、物品唯一号的打散,其余首列是配置号、类型、片号 | 量最大的一张:每笔货币、物品变动一行。但由 data_service 消费 Kafka 批量写入,不在玩家请求的同步路径上 | 不补(会删):行按时间成片删空,设了禁止合并空 Region 只增不减;不设,切点过一小时就被合掉。主键打散,按大小自动分裂时每裂一次负载减半;裂开之前的热点表现为消费延迟(`internal/kafka/lag_probe.go` 在量) |
| `player_snapshot` | 按保留期删(`snapshot_store.go:1021`) | 主键 `id`,未追到发号处;索引首列是玩家、快照号、区号、片号 | 存盘快照,同样由 Kafka 消费写入 | 不补(会删),理由同上 |
| `rollback_audit_log` | 没查到删除语句 | 主键 `id`,未追到发号处 | GM 回档才写 | 不补(不热) |
| `gm_recall_batch`、`gm_recall_op`、`gm_recall_seq` | 没查到删除语句 | 首列是请求号、操作号、`player_id` | GM 回收才写 | 不补(不热) |
| `gm_recall_source` | 会删(`recall_store.go:748`、`:852`) | 主键 `tx_id` | GM 回收才写 | 不补(会删、不热) |

**存档库(`player_store_<id>_db`,64 个库)——不补**

| 表 | 行会不会删 | 主键与索引的首列 | 开服当天的写入 | 结论 |
|---|---|---|---|---|
| `player_centre_database` | 没有代码写它 | —— | 没有写入;只有 `route_bootstrap.go:48` 读 | 不补(没有写入)。建表清单 `generated/data/mysql_database_table_list.json` 还带着它 |

**好友(`mmorpg_friend`,单库)——不补,四张都会删**

| 表 | 行会不会删 | 主键与索引的首列 | 开服当天的写入 | 结论 |
|---|---|---|---|---|
| `friend` | 会删(`friend_repo.go:1044`,删好友) | 主键、索引首列都是玩家 ID,打散 | 加好友才写 | 不补(会删) |
| `friend_request` | 会删(`sweep_repo.go:364` 过期清理、`role_fence_purge.go:46`) | 主键 `(from_player_id, to_player_id)` 打散;索引首列有 `to_player_id`、状态、`request_id`(`friend_request`)(2026-12-21:状态打头的那条前面加了片号列,§8.7) | 发申请才写 | 不补(会删) |
| `friend_capacity` | 会删(`sweep_repo.go:68`、`:471`,`role_fence_purge.go:54`) | 主键 `player_id` 打散;索引首列是好友数 | 第一次用好友功能时一行 | 不补(会删) |
| `friend_block` | 会删(`block_repo.go:306`,取消拉黑) | 主键、索引首列都是玩家 ID,打散 | 拉黑才写 | 不补(会删) |

**帮会(`mmorpg_guild`,单库)——不补**

都要先有帮会:建帮、入帮、捐献、帮战、试炼,不在开服必经的链上。文件都在 `go/guild/internal/data/`。

| 表 | 行会不会删 | 主键与索引的首列 | 结论 |
|---|---|---|---|
| `guild` | 解散时删(`guild_manage_repo.go:745`) | 主键 `guild_id` 打散(`guild`);唯一键是名字;索引首列是区号、帮主 | 不补(会删、不热) |
| `guild_member` | 会删(`guild_manage_repo.go:779`) | 主键 `(guild_id, player_id)` 打散;唯一键 `player_id` | 不补(会删) |
| `guild_application` | 会删(`guild_manage_repo.go:788`~`792`,删角清除) | 主键 `(guild_id, player_id)` 打散;索引首列有过期时间(2026-12-22:这条没有读者,已删) | 不补(会删) |
| `guild_player_state` | 删角时删(`role_fence_purge.go:135`) | 主键 `player_id` 打散 | 不补(不热) |
| `guild_player_op_seq`、`guild_daily_counter`、`guild_client_request` | 会删(删角清除 `role_fence_purge.go:306`;后两张还按保留期清,`asset_store.go:363`、`:383`) | 主键首列 `player_id` 打散;后两张的索引首列是周期、时间 | 不补(会删) |
| `guild_asset_op` | 会删(`asset_store.go:355`,终态清理) | 主键 `op_id` 打散(`guild_asset_op`);索引首列有状态 | 不补(会删)。2026-12-19:主键改成 `(op_id, player_id)`,按玩家哈希分 64 区(§8.7「其余库同样形状的索引」),不走预切 |
| `guild_activity_progress` | 会删(`activity_repo.go` 的 `sqlDeleteActivityProgress`:开新一期时清旧期,解散时全删) | 主键首列 `guild_id` 打散 | 不补(会删) |
| `guild_trial_battle`、`guild_trial_reward_owed` | 会删(`activity_repo.go:909`、`:926`) | 主键首列是对局号、`player_id`;索引首列有状态、时间 | 不补(会删) |
| `guild_trial_lobby`、`guild_trial_lobby_slot`、`guild_trial_launch`、`guild_trial_launch_role` | 没查到删除语句(2026-12-22 修订:现在结束 101 天后整组删,占位表一人一行不删,见 §8.7「只增不减的表要有保留期」) | 主键首列是房间号、请求号、`player_id`;索引首列有状态 | 不补(不热:帮会试炼开房才写) |
| `guild_name_hold` | 会删(`guild_rename_repo.go:47`) | 主键 `hold_id`;唯一键是名字 | 不补(会删、不热) |
| `guild_emblem_refund_owed`、`guild_war_credit_owed` | 会删(`emblem_refund_owed.go:48`、`war_credit_owed.go:50`,发完就删) | 主键首列 `player_id` 打散;索引首列是时间 | 不补(会删) |
| `guild_war_garrison`、`guild_war_player_state` | 会删(`war_repo.go:276`、`:317`、`:382`;删角清除 `role_fence_purge.go:85`) | 主键首列 `guild_id`、`player_id` 打散 | 不补(会删) |
| `guild_war_bounty` | 会删(`war_repo.go:945`) | 主键 `bounty_id`(帮战的号段发,`go/guild/internal/logic/war_logic.go:1541`) | 不补(会删) |
| `guild_jianghu_grudge_record` | 会删(`jianghu_grudge_repo.go:206`,每帮只留最近 20 条) | 主键首列 `guild_id` 打散 | 不补(会删) |
| `guild_war_leyline` | 没查到删除语句 | 主键 `(zone_id, leyline_id)`,首列是区号 | 不补(不热;首列是小整数) |
| `guild_war_weekly_progress`、`guild_war_battle`、`guild_war_rivalry`、`guild_war_feud`、`guild_jianghu_rival_summary`、`guild_jianghu_grudge_applied` | 没查到删除语句(2026-12-22 修订:对局行和入账闸门 101 天后删,每周战功开新一周时删往周,宿敌一对帮会一行;另两张判过不清。见 §8.7「只增不减的表要有保留期」) | 主键首列是帮会号、对局号、宿怨号 | 不补(不热:帮战、帮派恩怨打完才写) |

**邮件(`mmorpg_mail`,单库)——不补,两张都会删**

| 表 | 行会不会删 | 主键与索引的首列 | 结论 |
|---|---|---|---|
| `mail_message` | 会删(`go/mail/internal/data/sweep.go:130` 过期清理、`role_fence_purge.go:14`) | 主键 `mail_id` 打散(`mail`);索引首列有收件人、类型、帮会号(2026-12-22:改成收件人、片号两条,§8.7) | 不补(会删) |
| `mail_asset_op` | 会删(`sweep.go:192`) | 主键 `op_id` 打散(`mail_asset_op`);索引首列有状态 | 不补(会删)。2026-12-19:主键改成 `(op_id, player_id)`,按玩家哈希分 64 区(§8.7「其余库同样形状的索引」),不走预切 |

**匹配(`mmorpg_match`,单库)——不补**

带这个选项的 8 张都是玩家主动发起的功能(战书、切磋、恩怨、试炼卡、残局),不是每场战斗都写的那几张。文件都在 `go/match/internal/authority/`。

(2026-12-13 补)这 8 张的结论不变。每场战斗都写的那几张本来就不带这个选项,所以不在本节的清单里;它们的热点在「状态 + 时间」打头的索引上,预切治不了,已改成哈希分区,见 §8.7。

| 表 | 行会不会删 | 主键与索引的首列 | 结论 |
|---|---|---|---|
| `match_challenge_invitation`、`match_jianghu_duel_invitation` | 没查到删除语句(`request_receipt_purge.go` 清的表里没有它们) | 主键是战书号,`battle` 号段 | 不补(不热) |
| `match_jianghu_duel_cooldown` | 删角时删(`role_fence_purge.go:27`) | 主键首列 `challenger_player_id` 打散 | 不补(不热) |
| `match_grudge_relation`、`match_grudge_log` | 会删(`jianghu_grudge.go:204`、`:237`、`:242`,只留最近若干条) | 主键首列 `player_id` 打散 | 不补(会删) |
| `match_trial_challenge_card` | 会删(`trial_challenge_card.go:218`、`:365`) | 主键 `card_id`,未追到发号处 | 不补(会删) |
| `match_tactical_puzzle`、`match_tactical_puzzle_clear` | 会删(`tactical_puzzle.go:238`、`:241`、`:818`、`:821`、`:829`) | 主键首列 `puzzle_id`,未追到发号处 | 不补(会删) |

**交易(`mmorpg_trade`,单库)——不补**

开服当天新角色手里没有可上架的东西,挂单、成交、评价都起不了量。

| 表 | 行会不会删 | 主键与索引的首列 | 结论 |
|---|---|---|---|
| `trade_listing`、`trade_commerce` | 没查到删除语句 | 主键是挂单号、成交号,`trade_listing` 号段(`go/trade/internal/svc/servicecontext.go:229`);索引首列有状态、时间、玩家(2026-12-21:`trade_commerce` 状态打头的那条前面加了片号列,§8.7) | 不补(不热) |
| `trade_favorite` | 会删(`go/trade/internal/data/listing_repo.go:316` 取消收藏、`internal/commerce/role_fence_purge.go:17`) | 主键首列 `player_id` 打散 | 不补(会删) |
| `trade_asset_op` | 会删(`go/trade/internal/data/asset_op_repo.go:1238`) | 主键 `op_id` 打散(`trade_asset_op`) | 不补(会删)。2026-12-19:主键改成 `(op_id, player_id)`,按玩家哈希分 64 区(§8.7「其余库同样形状的索引」),不走预切 |
| `trade_player_op_seq`、`trade_seller_credit` | 没查到删除语句(2026-12-22:`trade_seller_credit` 改成一名角色一行,删角时删,见[聚宝斋](./jubaozhai-market.md) §15.12) | 主键首列是玩家 ID,打散 | 不补(不热) |
| `trade_seller_completed_order`、`trade_seller_review`、`trade_seller_violation` | 没查到删除语句 | 主键是记录号,`trade_listing` 号段(2026-12-22 修订:第一张表已删;评价、违约的主键改成合同号,事务里不再取号——评价当时改成订单号,2026-12-25 再改。评价随成交散开,违约由审核写入,量小) | 不补(不热) |

**没做的两件事,记下备查**

- 给量大又会删的表(`transaction_log`、`player_snapshot`)做「开服期间临时禁止合并、过后撤掉」。它要一个到时间必须执行的撤销步骤,忘了撤,空 Region 就一直涨。这两张走 Kafka,延迟有量、不影响玩家请求,没有为它加这一步。
- 把以打散 ID 为主键的表改成聚簇主键,§8.4 已经记过,仍由负责人定。(2026-12-11 同日已定:改,见 §8.6。)

### 8.6 主键一律聚簇(2026-12-11 定案并落码)

负责人 12-11 要求「按最标准的做法定、做完」。§8.4 第 3 条末尾那句「改不改由负责人定」到此作废:**改,非聚簇的表全部改成聚簇主键**。本节写结论、依据、逐表判断、锁分析、预切规则怎么跟着变、守卫、改动清单和没采用的做法。

状态:proto、代码、单测、文档都已改;**没有编译,没有运行,没有连过 TiDB**。协议重新生成与验证命令在 `docs/PROGRESS.md` 同日的条目里,交 Gemini。

#### 结论

1. **规则**:表的主键一律聚簇(TiDB 的默认)。只有主键第一列单调递增、又没法改键的表,才用 `NONCLUSTERED` 加 `SHARD_ROW_ID_BITS`。本仓现在没有这样的表。
   - 范围(同日补):游戏的逻辑库。GM 后台独立的管理库 `gm_admin`(`deploy/k8s/manifests/java-svc/gm-admin.yaml`)不在此列:表由 JeecgBoot 自己建,数据量小,换布局导出重建就行,不是上线后改不了的参数。
2. **范围**:proto 里声明了 `OptionTiDBNonclusteredPK` 的 72 张表(其中 8 张的建表语句是手写的),加上只有手写建表语句的 `role_fence`,共 73 张。
   - proto:去掉 `OptionTiDBNonclusteredPK`、`OptionTiDBShardRowIDBits`、`OptionTiDBPreSplitRegions` 三个选项(214 行)。
   - 手写建表语句 9 条(`account_role*` 6 张、`player_name`、`player_name_owner`、`role_fence`):`NONCLUSTERED` 换成显式的 `/*T![clustered_index] CLUSTERED */`,去掉表尾的 `SHARD_ROW_ID_BITS=4 PRE_SPLIT_REGIONS=4`。
   - `owner_record` 的建表语句没有代码执行,一并改掉,免得启用时又带出一张非聚簇表。
3. **MySQL 档不受影响**:这些都是 `/*T! … */` 注释,MySQL 当普通注释忽略;InnoDB 本来就按主键聚簇。业务 SQL 一行不用改。
4. **已有的 TiDB 环境要清库重建这些表**(项目未上线,允许)。聚簇属性建表后改不了,`CREATE TABLE IF NOT EXISTS` 也不会动旧表,所以加了守卫把没重建的环境拦下来(见「守卫」)。
5. 这是上线后改不了的参数,已登记进[上线后改不了的参数总表](./launch-irreversible-parameters.md) 1.11。

#### 为什么这是标准做法

- **官方页的原话**(`pingcap/docs` master 的 `clustered-indexes.md`,2026-12-11 读):
  - 「TiDB does not support adding or dropping clustered indexes after tables are created. Nor does it support the mutual conversion between clustered indexes and non-clustered indexes.」所以必须上线前定。
  - 不写关键字时由 `@@global.tidb_enable_clustered_index` 决定,「The default value … is `ON`」。聚簇是 TiDB 的默认。(准确说是由会话变量决定,会话从全局继承;本仓的建表连接在会话上钉成 ON,见下面守卫第 6 条。)
  - 「When data is inserted, the clustered index reduces one write of the index data from the network.」「When a query with an equivalent condition only involves the primary key, the clustered index reduces one read of index data from the network.」
  - 代价只有两条:主键值挨得近时写热点;主键比 64 位宽、二级索引又多时更占空间。
- **这批表当初为什么非聚簇**:[TiDB 架构决策](./global-data-layer-tidb-decision.md) D3 定在 ID 还是 snowflake、单调递增的时候。聚簇加单调主键是官方点名的写热点,所以用 `NONCLUSTERED` 加 `SHARD_ROW_ID_BITS` 把行数据打散。
- **前提 10-30 就没了**:发号器的永久 ID 过了一遍 63 位内的双射混合([总体方案](./player-data-tidb-scaling-plan.md) §6.1),在 [0, 2^63) 上均匀。D3 自己的 10-12 更正里写的解法就是「发号时打散,再预切索引」。打散做了,表的布局没跟着改回来。
- **仓库里本来就是两种做法并存**:167 张 proto 表里 95 张不带这个选项,在 TiDB 上按默认就是聚簇,包括最热的 `player_store`、`player_route` 和匹配的票据表。§8.4 第 3 条第一小条写的也是「键本身打散的用聚簇主键」。匹配 2026-11-12 就按同一个理由把 `match_formation` 定成了聚簇([全服匹配](./global-match-hierarchical-pools.md)「`match_formation` 主键不改 NONCLUSTERED」)。这 72 张只是历史遗留。
- **非聚簇加 `SHARD_ROW_ID_BITS=4` 现在只剩代价**:
  - 每次插入多写一个键(主键索引项),按主键点查和加锁多碰一个键、多一个 Region。`role_fence` 每笔受护栏的事务都按主键 `FOR UPDATE`,原来锁两个键,现在锁一个。
  - 行数据按 `_tidb_rowid` 追加,整张表的插入永远只落在 16 条尾巴上,加多少 TiKV 都摊不开。聚簇加打散主键,插入落在全表所有 Region 上。
  - 行会删的表设不了 `merge_option=deny`(删空的旧 Region 合不掉)。聚簇之后行数据这一段没有这个问题(见「预切规则跟着怎么变」)。
- **非聚簇本身造成过死锁**:交易库 2026-10-18 在真 TiDB v8.5.2 上的 1213(受控编排 5/5、自然竞态 246 次里 10 次),原因记在 `go/trade/internal/data/asset_op_repo.go`:一条语句先锁行键、语句末尾才锁主键索引键,另一条先锁主键索引键再锁行键,同一行的两把键被反序加锁。聚簇之后这两把键是同一个键,这一类不再可能。

#### 逐表判断

判据只有一条:**主键第一列是不是单调递增**。单调才需要非聚簇;打散的 ID、离散的小整数、名字和账号这类字符串都不单调。主键和写路径取自 §8.5 的逐表核对,§8.5 标「未追到」的号这次追到了发号处(下表「依据」一列)。

| 库 | 表 | 主键首列 | 依据 |
|---|---|---|---|
| 各参与库 | `role_fence`(手写) | `player_id`,打散 | 发号器 `player` 号段 |
| 收件箱 | `player_inbox_stream`、`player_inbox_item`、`player_inbox_gift_refund`、`player_inbox_gift_ledger`、`player_inbox_audit` | `shard`,第二列 `player_id`(两张赠礼表是 `sender_player_id`) | `shard = mix64(player_id) % 64`,64 个值均匀;和已经聚簇的 `player_route (route_shard, player_id)` 同形 |
| 目录片 | `account_role`、`account_role_removal`、`account_role_rename`、`player_name_owner` | `player_id`,打散 | 同上 |
| 目录片 | `account_role_trade` | `listing_id`,打散 | `trade_listing` 号段 |
| 目录片 | `account_role_transfer_receipt` | `tx_id` | 调用方传入的过户单号,没有追到发号处;角色过户才写,量小,即使单调也形不成热点 |
| 目录片 | `account_role_ref` | `account`(账号串) | 不是单调递增的数;同库同主键形状的 `account_role_tradable_quota (account, player_id)` 本来就是聚簇 |
| 目录片 | `player_name` | `name_norm`(名字) | 同库的 `account_directory (account)` 本来就是字符串聚簇主键 |
| 流水库 | `transaction_log` | `tx_id`,打散 | `txlog` 号段 |
| 流水库 | `player_snapshot`、`rollback_audit_log` | `id`,打散 | `go/data_service/internal/store/snapshot_store.go` 的 `nextRowID`,取自 `idsegment.Source`(`snapshot_row`、`rollback_audit` 号段) |
| 流水库 | `gm_recall_batch`、`gm_recall_op`、`gm_recall_seq`、`gm_recall_source` | 请求号、`op_id`、`player_id`、`tx_id` | `op_id` 是 `gm_recall_op` 号段;请求号由 GM 调用方传入,没有追到发号处;GM 回收才写,量小 |
| 存档库 | `player_centre_database` | `player_id` | 没有代码写它(等着随旧表删除),跟着规则改,不留例外 |
| 好友 | `friend`、`friend_request`、`friend_capacity`、`friend_block` | 玩家 ID,打散 | `player` 号段 |
| 帮会 | 29 张 | `guild_id`、`player_id`、`op_id`、对局号、房间号、悬赏号、宿怨号、保留号 | 帮会与资产指令号段;`guild_trial_launch.request_id` 就是历练大厅号(`go/guild/internal/logic/trial_launch.go`),帮会号段;`bounty_id`、`feud_id` 由 `BountyIDs.Mint` 发(`go/guild/internal/logic/war_logic.go`);`hold_id` 是随机数(`go/guild/internal/data/guild_rename_repo.go` 的 `randomGuildHoldID`);`guild_war_leyline` 首列是 `zone_id`,每区几条灵脉的小表 |
| 邮件 | `mail_message`、`mail_asset_op` | `mail_id`、`op_id`,打散 | `mail`、`mail_asset_op` 号段 |
| 匹配 | 8 张 | 战书号、切磋邀请号、试炼卡号、残局号、玩家 ID,打散 | 都由 `svcCtx.BattleIDGen.Generate` 发(`battle` 号段):`go/match/internal/logic/` 的 `trialchallengecardlogic.go`、`tactical_puzzle_logic.go`、`jianghu_duel_logic.go` |
| 交易 | 9 张 | 挂单号、成交号、记录号、`op_id`、玩家 ID,打散 | `trade_listing`、`trade_asset_op` 号段 |

没有一张表的主键第一列既单调又量大,所以 73 张全部改,没有例外。

顺带修的一处:`go/match/internal/logic/jianghu_duel_logic.go` 的 `nextID` 原来在发号器没装配时退回用当前毫秒当号。毫秒值单调、同一毫秒会撞号,也违背主键打散的前提。生产的 `ServiceContext` 一定装配了发号器(`go/match/internal/svc/servicecontext.go`),这条退路只有单测走得到;现在和同包别的入口一样直接拒绝,调用方回「服务忙」。单测 `TestJianghuNextIDRefusesWithoutGenerator`;发战书的那几条单测原来就装配了假发号器,不受影响。

#### 锁和死锁分析要不要重做

各服务文件头的死锁分析(例如 `go/guild/internal/data/asset_store.go`)是按「行键和主键索引键是两个键、落在两个 Region」推的。改成聚簇之后:

- 主键索引键和行键是**同一个键**。原来「先锁 PRIMARY 键、再锁行键」的两步变成一步;语句末尾并行加锁的那一批从 {行键, PRIMARY 键, 各唯一键} 变成 {行键, 各唯一键}。
- 每条语句锁到的键是原来的**子集**。聚簇下出现的任何一个等待环,把行键换回「PRIMARY 键 + 行键」,就是非聚簇下同样的环;所以不会多出新的死锁,只会少掉「同一行上各拿一半」那几类。
- 「领取只改无索引列,变更集合只有行键一个」这类单键结论不变。
- 所以规则和代码都没改;文件头里按非聚簇写的地方加了现状说明(帮会 `asset_store.go`、`tables.go`、`point_lock_order_test.go`,交易 `asset_op_repo.go`,邮件 `sweep.go`)。
- 查询计划会变:按主键前缀的查询从「索引扫描加回表」变成直接按行范围扫。好友推荐的真库计划用例(`go/friend/internal/data/recommend_repo_tidb_test.go`)原来只认 `index:PRIMARY`,已改成也认 `TableRangeScan`。

以上是读代码推的,**没有在真库上跑**。各服务的 TiDB 死锁用例和好友的计划用例要在重建后的表上由 Gemini 重跑一遍。

#### 预切规则跟着怎么变

- 聚簇表不能用 `SHARD_ROW_ID_BITS`;`PRE_SPLIT_REGIONS` 对不是 `AUTO_RANDOM` 的聚簇表不生效(官方页原话)。所以建表语句里这两个选项一起去掉。它们本来也没留下什么:空表上切出的 16 段过一小时就被合回去。
- 行数据改成按主键值切:`SPLIT TABLE t BY (切点, 0, …)`。**多列聚簇主键每个切点要给全每一列**(官方页:只给首列报 `ERROR 1136 … Column count doesn't match value count`;TiDB 测试 `split_table_test.go` 里有 `split table t between (1, 0) and (2, 3) regions 2`)。单列无符号整数主键直接 `BY (2500), (5000)`(同一份测试)。
- 没有单独的主键索引了,`INDEX PRIMARY` 那条不再发。二级索引照旧 `SPLIT TABLE t INDEX 名 BY (…)`,每个切点仍然给全每一列(只给前缀的写法官方页只在 `BETWEEN` 形式里出现过,`BY` 形式没有依据,不用)。
- 共享函数 `authoritysql.PresplitResidentTable` 现在的步骤:先核 `TIDB_PK_TYPE` 是 `CLUSTERED`(不是就报错,提示重建表,一条 `ALTER`、`SPLIT` 都不发),再设禁止合并,再发这些 `SPLIT`。
- **`merge_option=deny` 的判据换一个说法**。表属性管的是整张表的键范围,行和每条索引都在里面,TiDB 没有按索引设属性的办法。能设的条件是:**行和每条索引,都不会有一段键范围被成片删空**。
  - 行:聚簇加打散主键,删除在全表均匀发生,不会成片删空。原来「行会删就不能设」那条是非聚簇独有的(行按 `_tidb_rowid` 追加,保留期一到整段删空),不再适用。
  - 索引要逐条看:首列打散、条目常驻的,满足;时间在前,或者片内按时间往后移、旧条目会删的,旧位置会被删空,不满足。量小可以接受的要写明(§8.5 收件箱那两条就是这样判的)。
  - 所以 `transaction_log`、`player_snapshot` 仍然不能设:它们有按 `(shard, 时间)` 排的索引,配保留期清理,旧 Region 整个删空。
- **预切哪些表不变**:`role_fence`、收件箱三张、`player_store`、`player_route`、`writer_slot`。预切和禁止合并随时可以在线补(不是上线后改不了的参数)。别的表等压测时看 KeyViz:某张表在开服流量下只有一个 Region 在发亮,就在它所属服务的预切清单里加一行、重跑 `-migrate`。谁看:Gemini 做压测复盘时;看到之后在 PROGRESS 记一条。
  - (2026-12-13 修订,原文保留)匹配库不等压测了:按容量模型推得出量的那几张已经处理,九张哈希分区、七张预切,其余逐类写了不处理的理由(§8.7)。「等压测看 KeyViz」只剩给量推不出来的库用(好友、帮会、邮件、交易,§8.7「其余库同样形状的索引」)。
  - (2026-12-19 再修订)帮会、邮件、交易、好友这几个库也按结构逐表定了,不等压测:六张表按玩家哈希分区,三条没有读者的索引删掉,其余写了不分的理由(§8.7「其余库同样形状的索引」)。
- §8.5 留给负责人的两处判断,按上面的判据定了:
  1. 收件箱流表**保留**禁止合并:它只在删角时零散删行。
  2. `account_role` **不补**预切:64 个目录库已经把建角流量分摊了,每库每表一个 Region 接得住。

#### 守卫(谁跑、什么时候跑、红了怎么办)

1. **迁移时核真实布局**。`go/schemamigrate` 的漂移检查多了一项:连的是 TiDB 时读 `information_schema.TABLES.TIDB_PK_TYPE`,和 proto 声明的对不上就记成要人工处理的一项(`FindingPrimaryKeyLayoutMismatch`,阻断)。MySQL 上不读、不比。
   - 谁跑:八个用它的服务(好友、帮会、邮件、匹配、支付、收件箱、排行、交易)的 `-migrate` 和启动时的结构核对,每次部署都跑。
   - 红了:这张表是按旧布局建的。上线前清库重建;上线后不会新出现(布局改不了),真出现说明有人手工重建过表。
   - 它同时拦住「集群把 `tidb_enable_clustered_index` 关了」:proto 表不写关键字,靠的是默认值。(同日补:建表已经不看集群的默认值,见第 6 条;这一条照旧核真实布局,拦的是按旧布局建的、不经本仓迁移建的表。)
2. **预切函数自己核**(`PresplitResidentTable`):表不是聚簇就报错。手写建表的 `role_fence` 走这里,七个参与库和流水库的迁移都会经过它。
3. **不起服的检查**:`tools/scripts/check_launch_irreversible_parameters.py` 的 1.11 行:扫整棵 `proto/`,`OptionTiDBNonclusteredPK` 的选项语句一次都不许出现;8 个手写建表语句的文件里 `NONCLUSTERED` 关键字登记为 0 次。谁跑:CI(`.github/workflows/launch-irreversible-parameters.yml`,每次推 main、每个 PR;pre-commit 不跑它)。红了:要么去掉这个选项,要么在本节写明这张表的主键为什么是单调的,再在脚本的 REGISTRY 给那个文件登记次数。
   - (同日补)起初只给改过的 8 个 proto 各登记 0 次。那样新加一个 proto 表声明非聚簇不会红,第 1 条的漂移检查也不报(它拿 proto 声明比真实布局,两边都是非聚簇);而上线后这张表改不回聚簇。所以改成扫整棵,这是 proto 表这条路上唯一能在建表前拦住的地方。原文的「谁跑:pre-commit 和 CI」也不对:`.githooks/pre-commit` 只跑两个 C++ 检查,已改。
4. **两条建表语句契约单测**反过来钉了:`TestGlobalTableDDLContract`(流水库)、`TestRegisteredTableSchemaContract`(存档库)原来要求建表语句带非聚簇选项,现在要求不带。谁跑:Gemini 跑 Go 单测时;协议没重新生成之前这两条会红,是预期的(描述符里还带着旧选项)。

5. **data_service 自己的迁移也核**。目录库和流水库不走 `go/schemamigrate`,`data_service -migrate` 在建完表、和跳过一个表齐全的库时,各核一次(`go/data_service/internal/store/schema.go`):这个库的表有一张不是聚簇就失败,什么都不改。谁跑、红了怎么办同第 1 条。
   - (12-18 修订)原来调 `authoritysql.RequireClusteredPrimaryKeys`,按 proto 表清单逐张核;没有 proto 的哨兵表、角色护栏副本不在清单里。现在调第 8 条的 `authoritysql.RequireEveryTableClustered`,整库核。

6. **建表连接在会话上钉住聚簇**(同日补)。
   - 为什么要:proto 生成的建表语句不写关键字,原来靠集群的全局默认 `tidb_enable_clustered_index=ON`。聊天库的表、各库的闸门目录表(`writer_slot` 等)、迁移台账这些手写建表语句也没写。全局默认一旦被关,或者集群是从旧版本升上来的,这些表会悄悄建成非聚簇,上线后改不了。第 1、2、5 条只核得到其中一部分:聊天库、各参与库的闸门目录表、go/db 的存档库没人核。
   - 怎么做:`go/shared/authoritysql/pool.go` 的 `tidbSettings` 加一条 `SET SESSION tidb_enable_clustered_index=ON`。经它建连的迁移都管得到:8 个参与服务、聊天、data_service、`writer_authority`。go/db 的迁移连接不经它,在 `go/db/cmd/migrate/main.go` 的 `migrationMysqlConfig` 里 TiDB 档自己带上。
   - 只影响建表,运行池不建表,设了也不起作用。MySQL 档不设:没有这个变量,InnoDB 本来就按主键聚簇。
   - 谁跑:每条 TiDB 物理连接建立时执行,设不上就建连失败。单测 `TestTiDBPinKeepsSettingsAndSkipsMySQLProbe` 逐条核 `tidbSettings` 都发了;go/db 两条:`TestMigrationConfigCanReadLedgerTimesWithoutChangingSharedSettings`、`TestMigrationConfigSkipsClusteredIndexPinOnMySQL`。第 3 条的静态检查给这两处设置各登记 1 次,被删就红。
   - 红了:不要删这条设置。主键单调的例外表在建表语句里显式写 `NONCLUSTERED`,走第 3 条的例外登记。
7. **owner 权威三张表**(同日补;`go/shared/ownerauthority` 的 `owner_record`、`owner_instance_lease`、`owner_transition_log`)。
   - 为什么单独列:这份 `DDLTiDB` 由运维重放,不经第 6 条那两处连接。原来只有 `owner_record` 显式写了聚簇,另两张靠集群的默认值;scene_manager 启动时的 `VerifySchema` 也只核表和列、不核布局。12-11 之前按旧语句建的 `owner_record` 是非聚簇的,重放新语句也改不过来(`CREATE TABLE IF NOT EXISTS` 跳过已有的表),没有任何检查会发现。
   - 怎么做:三张表的主键都显式写 `/*T![clustered_index] CLUSTERED */`;`VerifySchema` 在 TiDB 上再调 `authoritysql.RequireClusteredPrimaryKeys` 核这三张表,MySQL 上不核。
   - 谁跑:scene_manager 开了 owner 权威时每次启动都核。第 3 条的静态检查登记了三处显式聚簇和这次调用。
   - 红了:scene_manager 起不来,报错点名那张表。上线前清掉这三张表、重放 `DDLTiDB`。
   - (12-18 补)库名不是纯标识符(字母、数字、下划线,最多 64 字节)时,共享函数回的是「写者资格不符」那条通用错误,MySQL 上也一样。`VerifySchema` 把它换成点名库名的报错,免得把排查引到写者闸门上。
8. **整库核一遍:逻辑库里不许有非聚簇的表**(12-18 补;`authoritysql.RequireEveryTableClustered`)。
   - 为什么要:第 6 条保证新建的表是对的,但已经建好的表改不了,前面几条各核各的,凑不齐。
     - 存档库的 `player_store`、`player_audit_outbox` 只在预切之前核,不是聚簇也只报 `NEEDS-REVIEW`、退出码 4,部署脚本记一行告警接着发布。全服最要紧的一张表可以带着非聚簇上线。
     - 聊天库的表、每个库的闸门表、迁移台账、网关与商城的业务表没人核。
     - 第 5 条按 proto 表清单核,没有 proto 的哨兵表、角色护栏副本不在清单里。
     - 每个库的验收靠人工查一次 `TIDB_PK_TYPE`。本项目没有人顺手看结果,不查就等于没有这道检查。
   - 怎么做:TiDB 上读一次 `information_schema.tables`,这个库里只要有一张表的 `TIDB_PK_TYPE` 不是 `CLUSTERED` 就回错误,报出全部表名。视图不算;MySQL 上什么都不做。只读,不改任何东西。
     - 不用表清单:以后新加的表不用登记,闸门表、迁移台账、手工建的表都管得到。
     - 没有主键的表 TiDB 也报成 `NONCLUSTERED`,一并拦下:它的行按自增的 `_tidb_rowid` 排,写入集中在一处。本仓现在每张表都有主键(12-18 扫过 proto 的 77 处表声明和 78 条手写建表语句)。
     - 调用点放在建完表之后:当次迁移建的表当次就核到。新集群第一次部署就是建表的那一次,等不到下一次。三处:
       - 共享入口 `EnsureCatalogSchema` 的最后一步。8 个参与服务、聊天、go/db 的存档库都是先建业务表再调它;它之后只会再建 `role_fence`,那张表由第 2 条在同一次迁移里核。
       - `data_service -migrate`(目录库、流水库不走共享入口):建完表之后、和跳过一个表齐全的库时各一次,即第 5 条。
       - `writer_authority -command prepare-schema`(网关、登录口令、商城的库,`go/data_service/cmd/writer_authority/main.go`):它先调共享入口、后建业务表,所以建完再核一次。
   - 谁跑:每个逻辑库每次迁移,也就是每次部署;库搬到别的集群之后重跑迁移,那边的布局也会核到。单测 `TestRequireEveryTableClustered`;第 3 条的静态检查登记了这三处共 4 次调用,哪一处被删就红。
   - 红了:迁移以非 0 退出(存档库是退出码 1,Job 直接失败),部署在起服务之前停下,报错列出表名。上线前清掉这些表或整个库,重新迁移。
   - 以后真有主键单调的例外表(规则第 1 条):在这个函数里按表名放行,同时走第 3 条的登记。现在没有例外表,不预留参数。

没有守卫的只有一张:存档库里的 `player_centre_database`。go/db 的迁移不核它的布局;它没有代码写入、等着随旧表删除,按旧布局留在已有环境里不影响任何读写。(新建的由第 6 条保证是聚簇。同日更正:原来这句之外,owner 权威三张表也没人核布局,第 7 条已补。12-18 更正:第 8 条之后没有不受守卫的表了;已有环境里按旧布局留下的这张表会让存档库的迁移失败,和别的旧表一样清库重建。)

#### 改动清单

1. proto(协议重新生成交 Gemini):`proto/common/database/mysql_database_table.proto`(1 张)、`rollback_database_table.proto`(15)、`proto/friend/friend_table.proto`(4)、`proto/guild/guild_db.proto`(29)、`proto/mail/mail_table.proto`(2)、`proto/match/match_authority.proto`(8)、`proto/player_inbox/player_inbox_table.proto`(4)、`proto/trade/trade_table.proto`(9)。
2. 手写建表:`go/data_service/internal/store/` 的 `schema.go`、`account_directory_store.go`、`account_role_ref.go`、`account_role_removal.go`、`account_role_rename.go`、`account_role_trade_store.go`;`go/shared/rolefence/rolefence.go`;`go/shared/ownerauthority/ownerauthority.go`。
3. 预切:`go/shared/authoritysql/catalog.go`(`PresplitResidentTable` 多一个主键列数参数,按主键值切,先核聚簇);`go/player_inbox/internal/inbox/presplit.go`;`catalog.go` 另加 `RequireClusteredPrimaryKeys`,`go/data_service/internal/store/schema.go` 的迁移循环调它(12-18 改调 `RequireEveryTableClustered`,见守卫第 8 条)。
4. 守卫:`go/schemamigrate/plan.go`、`schemamigrate.go`;`tools/scripts/check_launch_irreversible_parameters.py`。
5. 单测与夹具:`go/shared/authoritysql/presplit_test.go`、`catalog_verify_test.go`、`statement_inbox_audit_test.go`;`go/player_inbox/internal/inbox/presplit_test.go`;`go/schemamigrate/plan_test.go`、`runner_test.go`、`testtables_test.go`;`go/data_service/internal/store/schema_ddl_test.go`;`go/db/internal/logic/pkg/proto_sql/db_schema_contract_test.go`;`go/friend/internal/data/recommend_repo_tidb_test.go`、`request_generation_tidb_test.go`;`tools/scripts/tests/test_launch_irreversible_parameters.py`。
6. 江湖切磋邀请号:`go/match/internal/logic/jianghu_duel_logic.go` 的 `nextID` 与 `jianghu_duel_logic_test.go`(见上「逐表判断」末尾)。
7. 注释:上面「锁和死锁分析」列的五个文件;`go/data_service/internal/store/audit_shard.go` 与它的单测;proto 里解释非聚簇的注释。
8. (12-18)整库核:`go/shared/authoritysql/catalog.go`(`RequireEveryTableClustered`,`EnsureCatalogSchema` 末尾调它)、`go/data_service/internal/store/schema.go`、`go/data_service/cmd/writer_authority/main.go`;单测 `go/shared/authoritysql/presplit_test.go` 与夹具 `catalog_verify_test.go`;`tools/scripts/check_launch_irreversible_parameters.py` 登记三处调用;`go/db/cmd/migrate/presplit.go` 只补注释。

#### 没采用的做法

- **保持非聚簇不动**。能跑,真库的死锁用例也是在这个布局上过的。但它违背本仓自己写下的规则,每次按主键的写和读都多一个键,插入摊不开,还带着一类同行两键反序的死锁,而且上线之后再也改不了。
- **给 proto2mysql 加一个显式 `CLUSTERED` 选项**。要跨仓发版、所有模块抬依赖;迁移时核真实布局已经把「默认值被改」拦住了。手写建表语句直接写显式关键字。(同日更正:「已经拦住了」不准,第 1、2、5 条只核得到一部分表。现在靠守卫第 6 条在建表连接上钉住会话变量,建表不再看默认值;核真实布局退成第二道。)
- **每条手写建表语句都写显式 `CLUSTERED`**。proto 生成的语句写不进去(要改 proto2mysql),只改手写的覆盖不全,以后新加的手写语句还得每次记着写;钉会话一处一行就全管到。
- **迁移开始前核 `@@global.tidb_enable_clustered_index`**。十几个迁移入口要各加一处,而且只能拦下、不能让建出来的表是对的;钉会话是同一处一行,建出来就对。
- **各迁移入口各报一份表清单去核布局**(守卫第 5 条原来的做法)。十几个入口各维护一份清单,新加的表、闸门表、迁移台账容易漏,第 5 条自己就漏了两张没有 proto 的表;整库读一次不用清单(守卫第 8 条)。只有第 7 条的 owner 权威表还按清单核:它不经迁移入口,只能在启动时核,启动时只管自己要用的三张表,不因为库里别的表拒启。
- **只在共享入口里核一处**。`writer_authority -command prepare-schema` 的业务表建在共享入口之后,data_service 的两类库根本不走它;只核一处,这些表要等下一次部署才核得到,而新集群的第一次部署就是上线前的那一次。
- **只把存档库预切前的核对从告警改成失败**。只管得到 `player_store` 和发件箱两张表,聊天库、闸门表、台账、网关与商城的表仍然没人核。
- **放到常驻进程启动时核**。常驻进程不建表,表只从迁移来,迁移时核就够了;启动时的核对一旦失败还会烧掉这个 Pod 一次性的写资格。owner 权威表例外(第 7 条):它不经迁移入口,只能在启动时核。
- **全部表一律预切**。标准做法是只切开服流量下确实热的表,其余看 KeyViz;每多切一张就多 16 个禁止合并的 Region。
- **按索引分别设禁止合并**。TiDB 的表属性只到表和分区这一级。
- **把迁移账号白名单里的非聚簇写法删掉**。规则留了「主键单调的表可以例外」这条路,白名单里的 `NONCLUSTERED`、`SHARD_ROW_ID_BITS=4` 留着给它用;没有表在发,留着不增加风险面。

#### 没验证的

- 没编译,没跑 Go 单测,没连过 TiDB。跑过的只有:`gofmt -l -e`(语法与格式)、参数守卫脚本和它自己的单测。
- 锁分析是读代码推的。
- 本仓发的 `SPLIT … BY` 语句没在真 TiDB 上发过;多列补 0 的写法,官方页和 TiDB 测试里各有例子。
- 「`FORCE INDEX (PRIMARY)` 在聚簇表上仍然有效」「聚簇表按连接键读主键时 `EXPLAIN` 显示 `TableRangeScan`」是按对 TiDB 的了解写的,没有取证;好友的计划用例在真库上跑一遍就知道。
- `account_role_transfer_receipt.tx_id`、`gm_recall_batch.request_id` 两个号没追到发号处(都是低频表)。

### 8.7 匹配库热表按分工片号哈希分区,到期恢复按截止排期(2026-12-13 落码,12-18 补到期恢复并成文)

**状态**:代码写完。

- 12-13 的部分(九张表分区、七张表预切、后台扫描只读自己的分区、整队语句带队长、子池与车道只读自己的分区)已在 main,CI「Go 全模块门禁」在 `fe2e71d89` 上是绿的。那是各模块的 `go build` 和不连库的单测;连真 TiDB 的用例没给 `MATCH_IT_TIDB`,全部跳过。
- 12-18 的部分(到期恢复的排期与两条巡检、七个服务的迁移入口)在工作区,没编译。
- 12-19 的部分(邮件、帮会、交易库六张表按玩家分区,删三条没有读者的索引,见「其余库同样形状的索引」)在工作区,没编译;它改了 proto 的表选项,要先跑协议生成。
- 12-21、12-22 的部分(片号列打头的索引、读量封顶、换季重做、先查再插的排队)也在工作区,没编译,状态写在各小节开头。
- 整节没在真 TiDB 上跑过。交给 Gemini 的命令和真库核对项在 `docs/PROGRESS.md` 2026-12-18 的条目里。
- 匹配库的表布局变了,旧库要删掉重建(游戏没上线,数据可清);迁移遇到旧布局会停在 `partition layout mismatch`,退出码 4。

#### 问题:预切治不了「状态 + 时间」打头的索引

§8.5 判了匹配库带 `PRE_SPLIT_REGIONS=4` 的 8 张表不补,结论不变。漏的是另一批:每场战斗都要写的表本来就是聚簇加打散主键,不带那个选项,没进 §8.5 的清单。

这批表的行写入是均匀的,热点在索引上。它们各有给后台循环用的索引,首列是状态(只有几个取值)、后面跟时间,或者首列直接就是时间:

| 表 | 这样的索引 | 谁在读 |
|---|---|---|
| `match_authority_ticket` | `(state, enqueued_ms, player_id)`,以及两条 `(state, mode, config_id, team_size, team_id, [pool_region,] enqueued_ms, player_id)` | 已建房票巡检(`ReadyAfter`)、撮合池取队头 |
| `match_formation` | `(state, retry_at_ms)` | 成局恢复(`Pending`)、到期终局恢复 |
| `match_battle_completion` | `(decision, result_published, next_retry_ms, battle_id)` | 终局发件箱:整局结果发 Kafka |
| `match_battle_settlement_source` | `(dispatch_state, next_retry_ms, battle_id, player_id)`(2026-12-22:第二列加了 `inbox_state`,见「读量要有上界」第 2 处) | 终局发件箱:个人结算入收件箱 |
| `match_join_intent` | `(created_ms, player_id, …)` | 请求收据清理 |
| `match_direct_intent` | `(kind, created_ms, owner_id, …)` | 请求收据清理 |
| `team_launch` | `(state, enqueued_ms, actor_id, …)`,以及两条 `(state, mode, config_id, target_size, [pool_region,] enqueued_ms, …)` | 整队维护(`TeamLaunchesAfter`)、撮合池取整队 |
| `team_action_receipt` | `(created_ms, actor_id, …)` | 请求收据清理 |
| `team_authority` | `(state, idle_expires_ms, team_id)` | 闲置队伍到期 |

状态取值少、时间单调,所以每个状态值下面,新索引项永远写在那一段的末尾。一条这样的索引不管多大,同一时刻只有末尾那一个 Region 在收写入。

- 预切没用:切点按键值等分,切得再细,末尾也只有一段。
- 等它自己分裂也没用:按大小分裂之后,写入还是只落在最后一个;按负载分裂(Load Base Split)只看读,不看写([闸门设计](./db-write-fencing-mysql.md)「2026-12-10 复核」)。
- 加 TiKV 节点也没用:热的是一个 Region,不是一台机器。
- `mmorpg_match` 是全区全服一个库。目录和存档有 64 个库替它们分摊,匹配没有。

量有多大(都是按[容量模型](./capacity-model-hok-scale.md)推的,没有实测)。λ 是每秒入队人数 = PCU × 0.5 / 600:S1 833,S2 4,167,S3 8,333,目标口径(DAU 1 亿、PCU 2000 万)16,667。下表是每秒有多少笔事务往这张表的索引末尾写;单个 Region 的写入预算按 1k~3k 笔/s 估:

| 表 | 分区列 | 约合 λ 的倍数 | S1 / S2 / 目标(笔/s) |
|---|---|---|---|
| `match_formation` | `battle_id` | 3.85 | 3.2K / 16K / 64K |
| `match_battle_settlement_source` | `player_id` | 3.5 | 3K / 15K / 59K |
| `match_authority_ticket` | `player_id` | 3.1 | 2.6K / 13K / 52K |
| `match_battle_completion` | `battle_id` | 1.65 | 1.4K / 6.9K / 27K |
| `match_join_intent` | `player_id` | 1 | 0.8K / 4.2K / 17K |
| `team_action_receipt` | `actor_id` | 0.54 | 0.45K / 2.25K / 9K |
| `team_authority` | `team_id` | 0.54 | 0.45K / 2.25K / 9K |
| `match_direct_intent` | `owner_id` | 0.46 | 0.4K / 1.9K / 7.7K |
| `team_launch` | `actor_id` | 0.3 | 0.25K / 1.25K / 5K |

最热的三张在 S1 就压在预算上沿,S2 起全部超出,而这些表每场战斗都必经。所以不等压测,按结构定。

#### 做法

1. **九张表建表时按 ID 哈希分 64 区**(`go/match/internal/authority/table_placement.go` 的 `hashPartitionColumns`,分区列见上表)。二级索引都是分区内的本地索引,每条「状态 + 时间」索引从 1 个末尾变成 64 个。目标口径下最热的 `match_formation` 每个分区约 1K 笔/s,S1 约 50 笔/s。
   - 分区是建表语句带上的:`schemamigrate.Options.HashPartitions` 把 `/*T! PARTITION BY HASH(列) PARTITIONS 64 */` 接在 proto2mysql 生成的建表语句后面。写成 TiDB 的可执行注释,MySQL 当普通注释跳过,所以建表前不用先认库的种类;MySQL 上这些表不分区。
   - 声明写错在碰库之前就报(`setHashPartitions`):表不在清单里、分区列不在主键里、有一条唯一键不含分区列、分区数小于 2。TiDB 要求每个唯一键(含主键)都包含分区列,这九张表都没有唯一键、主键都含分区列。(2026-12-19 修订:原来是「表带唯一键」就拒;放宽成「每条唯一键都含分区列」,邮件、帮会、交易的资产指令表带着唯一键才能分区,见「其余库同样形状的索引」。)
   - 迁移账号的语句白名单(`go/shared/authoritysql/statement.go` 的 `schemaTiDBAnnotation`)只放行「按 `PLAYER_ID`、`BATTLE_ID`、`OWNER_ID`、`ACTOR_ID`、`TEAM_ID` 之一哈希分 64 区」这一种写法。加表、换列要同时改白名单。
2. **分区列就是后台按片分工的那一列,分区数就是 `WorkShards`**(`work_owner.go`),所以分区号等于片号,每个副本的后台循环只读自己负责的分区。理由见下一小节。
3. **表属性设 `merge_option=allow`**(`authoritysql.KeepPartitionRegionsApart`),不是 `deny`。理由见「表属性为什么是 allow」。
4. **另外七张表照 §8.6 预切**(`presplitTables`):`match_network_profile`、`match_battle_report`、`match_player_battle_report`、`team_membership`、`team_invite_index`、`team_application_index`、`team_launch_role`。它们的主键和每条索引都以打散 ID 打头,写入本来就均匀,没有上面那种末尾;开服前按 i×2^59 切成 16 段、设 `merge_option=deny` 就够了(`authoritysql.PresplitResidentTable`)。
   - (2026-12-21 补)群仙问道赛的两张热点拆分表也在这份清单里:分片计数 `match_tournament_tally`(主键以片号 0..63 打头)、闸 `match_tournament_gate`(主键以条号 0..255 打头;2026-12-22 修订:闸行必须真实存在,第一次用到时插上、之后不删,原来写的「表里不存行,只承载锁」在读已提交下锁不住,见「锁不存在的行等于没锁」)。它们的首列不是打散 ID,按 i×2^59 切会全落在第一段,所以按片号等分成 16 段(`shardCuts`,清单里带片数的表用它),同样 `merge_option=deny`。为什么拆出这两张表、片数怎么定,见 [smoke-only-defect-gates.md](smoke-only-defect-gates.md) 第 7 节 B「锦标赛按 DAU 1 亿复审」。
   - (2026-12-22 补)排位换季的两张小表也在:待了结表 `match_ranked_unsettled`(主键是打散的对局号,按 i×2^59 切)、成局闸 `match_ranked_admission_gate`(主键是条号 0..255,按条号等分)。用处见[排位架构](./ranked-play-production-architecture.md) §2.5。
5. **其余的表不处理**,逐类的理由在「不处理的表」。

这几步都在 `match -migrate` 里(`schema.go` 的 `Migrate`):建表(带分区)→ 闸门表 → 护栏表 → `placeHotTables`(设属性、预切)。全部可重复执行。BR 恢复和 TiCDC 都不带表属性和切点,恢复或搬库之后重跑一次 `-migrate` 补回,和 §8.4 说的一样。

**迁移时核真实布局**:`schemamigrate` 的漂移检查在 TiDB 上读 `information_schema.PARTITIONS`,分区方式、分区列、分区数和声明的对不上(该分没分、不该分却分了、列或数不同)记成 `FindingPartitionLayoutMismatch`,归入要人工处理的一类:迁移以退出码 4 结束,常驻进程启动时的 `Plan` 不干净也拒绝启动。`CREATE TABLE IF NOT EXISTS` 不会给已有的表补分区,所以按旧布局建的库只能删表重建(上线前);上线后要改只剩在线整表重拷(`ALTER TABLE … PARTITION BY`),见「否决的做法」第 5 条。

#### 为什么分区号要等于片号

匹配的后台工作本来就按 `ID % 64` 分片、每个副本只做自己负责的片([全局匹配分层池](./global-match-hierarchical-pools.md) §5.2)。TiDB 的哈希分区号是「列值对分区数取模」。两边用同一列、同一个 64,片号就是分区号:

- 后台扫描的语句在 `FROM` 后面写 `PARTITION (p3,p17,…)`,只读自己负责的那几个分区(`Store.WorkShardScan`)。8 个副本时每个副本读 8 个分区,不是 64 个;加副本,每个副本读得更少。
- 归属条件 `MOD(列,64) IN(…)` 照旧留在 `WHERE` 里。归属由条件决定,`PARTITION` 子句只为少读:没按分区建的库(MySQL、多数测试夹具)上来源就是整张表,结果一样。
- 必须手写 `PARTITION` 子句,因为 TiDB 不会从 `MOD(列,64)` 这样的条件推出要读哪几个分区,它只认分区列的等值和 `IN`(`rule_partition_processor.go`)。不写,每个副本每一页都把 64 个分区各读一遍。

两个数不相等(比如分 16 区,或者取一个和 64 互质的数)时,一个片的行散在多个分区里,上面的好处全没有。

代价:`WorkShards = 64` 原来只管分工、随时能改,现在成了上线后改不了的参数——改它等于改分区数,九张表要整表重拷一遍。已登记进[上线后改不了的参数](./launch-irreversible-parameters.md)。

#### 表属性为什么是 allow

三种选择里只有 `allow` 对:

- **不设属性**:表是冷着建出来的,64 个空分区都很小,PD 过了 `split-merge-interval`(默认 1 小时)就把相邻的合成一个,开服流量又全压在一个 Region 上。
- **`merge_option=deny`**:分区之间不合并了,分区里面也不合并。「状态 + 时间」索引的旧端一直在被删空(状态一变,旧位置的索引项就删掉),`deny` 之下删空的 Region 再也合不掉。按目标口径粗估每天多出 10^5 量级的空 Region(推算),PD 的心跳和调度都按 Region 数算。这正是 §8.6 判据「行和每条索引都不会有一段键范围被成片删空」不许设 `deny` 的那种表。
- **`merge_option=allow`**:TiDB 文档 `table-attributes`(release-8.5)写明,分区表在表级设了属性之后,即使值是 `allow`,也按分区拆开、不跨分区合并;PD v8.5.2 的 `merge_checker.go` 与 TiDB v8.5.5 的源码一致。分区里面照常合并,删空的旧端会被收掉。

和 `writer_slot`(§8.4,哈希分区加 `deny`)不矛盾:那张表每个分区只有一行、行不删,没有会删空的键范围。

#### 语句怎么写才只读一个分区

分区之后,一条语句带不带分区列,决定它读 1 个分区还是 64 个。规则:

1. **前台语句(玩家请求路径上的)必须用等值或 `IN` 带上分区列。** 按主键读写的语句本来就带。
2. **后台按片扫描**用 `Store.WorkShardScan(工作种类, 表)` 拿三样东西:`FROM` 来源、归属条件、绑定参数。现有调用点:`Pending`、`ReadyAfter`、`TeamLaunchesAfter`、终局发件箱两页、终局原件保留期清空、请求收据清理、闲置队伍到期(`TeamIdleWorkScan`)、换季关旧季的排队票(`closeEndedSeasonTickets`)。
3. **按余数取行的扫描**(撮合子池、到期恢复车道)用 `Store.moduloSource(表, 除数, 余数)`:除数整除 64 时,只读每隔「除数」个的那几个分区。
4. **表名、列名写死在代码里,片号只走绑定参数。**

这几条靠得住,依据是(TiDB 文档 release-8.5 与 v8.5.5 源码,读过,没在真库上取过计划):

| 事实 | 出处 |
|---|---|
| 哈希分区只对分区列的等值和 `IN` 列表裁剪,`MOD(col,64)` 不裁剪 | `rule_partition_processor.go:165-280` |
| 哈希分区的名字是 `p0…pN-1`,`FROM t PARTITION (p1,p2)` 可用 | `partitioned-table.md` |
| 本地索引上的 `ORDER BY … LIMIT` 跨分区按索引顺序归并,不退化成 TopN | `find_best_task.go:2268-2290`,测试 `TestOrderByAndLimit` |
| 动态裁剪模式默认开 | `logical_plan_builder.go:4468-4474` |
| 索引连接的内表,连接键含分区列时在运行时按键裁剪 | `pkg/executor/builder.go:3899-3956`、`:4607-4735` |
| 分区表不支持改列类型;分区数上限 8192 | `partitioned-table.md`、`tidb-limitations.md` |

第二条和第三条合起来,就是后台扫描能照旧写 `ORDER BY 时间, id LIMIT n` 的原因:每个分区各读队头的一小段,TiDB 按序归并,读够就停。

#### 整队语句带上队长(2026-12-13)

`team_launch` 按发起者 `actor_id` 分区。整队这一侧有几条前台语句原来只按 `team_id` 查(这支队在不在排队、取消整队排队、整队维护读在途的单子),`team_id` 不是分区列,每次都要读 64 个分区。

改法:这些语句同时带上 `actor_id = 队长`,只读一个分区。能这样写靠一条不变量:**没关的整队单(state 1/2/3),发起人一定是这支队现在的队长**。只有队长能开战;换队长、增减成员又都在队伍自己的事务里先把旧单关掉(`authority.CancelTeamQueuedTx`,现在要传变化之前的队长)。调用者不是队长时也查得到,因为查的是「队长名下的单子」,不是「调用者名下的」。

- 改动:`authority/team_queue.go`(`CancelTeamQueuedTx(ctx, tx, leader, teamID)`)、`authority/team_maintenance.go`(`ActiveTeamLaunch`;`cancelTeamQueueForActorOnce` 改成两次都只读一个分区的读)、`team/sql_mutate.go`、`team/sql_launch.go`、`team/sql_recovery.go`(`endMatch` 用读到的那一行)。
- 测试在 `team/sql_store_integration_test.go`,要连库,没运行。

#### 子池和车道只读自己的分区(2026-12-13)

撮合子池(`pool_scan.go`)和到期恢复车道(`ready_recovery.go`)都是「只要 `id % N == r` 的行」。N 整除 64 时,这些行只落在第 r、r+N、r+2N…… 个分区里。两处共用 `moduloSource`,把这些分区写进 `PARTITION` 子句:16 条车道各读 4 个分区,不是各读 64 个。N 不整除 64,或者不取模时,来源是整张表,行为和改之前一样。单测 `TestModuloSourceReadsOnlyMatchingPartitions`(不连库)。

#### 到期终局恢复按截止排期(2026-12-18)

**原来的问题。** 到期终局恢复沿 `match_formation` 的 `(state, retry_at_ms)` 找「排期已到」的局。房间建成、开打成功(`Store.finish(true)`)时原先不动 `retry_at_ms`,它留着最后一次工作租约的值(当时加 120 秒),两分钟后就算「到了」。而一局要打到截止才可能需要恢复(截止 = 建局时刻 + 工作租约 120 秒 + 模板的战斗时长,默认合计约 300 秒)。于是:

- 每条车道的每一页、每圈的兜底整页、每分钟的两条巡检(`CountStrandedExpiredFormations`、`CountOverdueDeadlineAborts`),读到的都是**全部在打的局**,再逐行按截止筛掉。在打的局 S1 约 30 万、目标口径约 550 万(推算)。
- `CountOverdueDeadlineAborts` 对 `retry_at_ms` 没有上界,连已经终局的历史局也读(成局行不删),读量跟着开服天数涨。

分区把这份读量摊到了 64 个分区上,没有消掉它。

**改法,四处。**

1. **开打成功时把排期直接排到「截止 + 宽限」**(`store.go` 的 `finish`):`retry_at_ms = deadline_ms + terminalOutcomeGraceMs`(宽限 60 秒)。在那之前这一局没有终局可恢复,不该出现在任何「到期」的读里。租约到此为止不再有用:state 4 不再发租约(`AcquireWork` 拒绝 `state >= 4`),持租者之后的提交也被 `checkWork` 按 state 拒掉。
2. **退休旧排期的那条语句只读到期的行**(`ready_recovery.go` 的 `retireTerminalOutcomeSchedules`):条件从「还没退休」(`retry_at_ms < 不再重试的哨兵值`)改成「排期已到」(`retry_at_ms <= 库的当前时刻`)。它要找的是已有终局行、排期却没退休的局(旧版本留下的成功局),这种行的排期早已到期,照样读得到;排期还没到的行,在那之前本来也不在任何「到期」读的范围里,晚一点退休没有代价。读的范围从全部在打的局缩到到期的那几行。
3. **两条巡检和运维清单加上排期上界**:
   - `expiredInFlightSQL`(`CountStrandedExpiredFormations`、`formationfix list` 背后的 `ListStrandedFormations` 共用)加 `f.retry_at_ms <= 现在`。
   - `CountOverdueDeadlineAborts` 加同一个上界。已终局的局排在哨兵值上,从此不在范围里。
4. **人工放弃的拒绝理由换了先后**(`manual_abort.go` 的 `assessManualAbort`):先判「截止没到」,再判「工作租约没到期」。开打中的局现在排期在截止之后,先判租约会对一局还没到截止的局答「租约未到期」,误导运维去等一个不存在的租约。

**改完之后各处的含义变化**(运维手册已同步,[人工放弃手册](../ops/match-formation-manual-abort-runbook.md)):

- 没建成的局(state 2/3)租约还有效时,滞留计数晚至多一个租约期(120 秒)才把它算进去。原来租约有效时也算,那其实是误报:有人正拿着租约在处理。
- 一局处在「对方拿着、再等等」的两分钟耐心窗口里时,不算超时未作废,窗口结束才算。
- 自动处理中的局在两次取证之间不出现在 `formationfix list` 里,到了下次取证时刻才列出。`formationfix show -battle <id>` 随时查得到,`abort_wait_*` 指标也照常计数。能人工放弃的局,到期之后一定会列出来。

**核过的读者。** `retry_at_ms` 的每个读者都重看了一遍,下列各处不受影响:`AcquireWork`、`checkWork`、`CheckWork`、`Unknown`、`CreateIntentPersisted`、`Pending`、`judgeDeadlineAbort`(它把「排期晚于 截止 + 宽限 + 硬上限」当作耐心窗口已开始,截止 + 宽限在这之下)、`recoverExpiredOutcome`、`FormationOutcomeDecided`、观战(`spectator.go`)、终局提交(`completion.go`,COMPLETE 照旧把排期写成哨兵值)、终局原件清空、赛季切换、`RecordBattleAdopted`、帮会取消、`formationfix` 的输出。

**一处行为变化,不在排期上。** 作废一局之前要先向原实例问房间在不在(`globalAbortPrepared`)。原实例答「在」时,这一局被记成开打(`Finish(true)`),随后拿着旧读数去做恢复的那一步会发现行变了:

- 原来:`retry_at_ms` 没变,被判成「工作租约冲突」,这一拍按故障挂起(排空 HOLD)。
- 现在:`retry_at_ms` 变了、这一局在打,判成「结局未知」,转去做一次只读的实例探测(`suspectBattleInstanceLoss`),实例答复后撤回。

判断是安全的:那条探测本来就是为开打中的局设计的,只读,不改任何行。测试 `TestStartedFormationTiDBStaleObservationIsNotAFault` 钉住这一条。

**测试**(都要连 TiDB,没运行):`TestStartedFormationTiDBIsScheduledAtDeadlineGrace`、`TestStartedFormationTiDBStaleObservationIsNotAFault`(`started_formation_exit_test.go`);`TestFormationExitTiDBStrandedExpiredFormationsAreCounted` 改成先验租约有效时计数为 0;`overdue_deadline_abort_test.go` 同样先验 0 再让租约过期;`manual_abort_test.go` 的表里加了「开打中的局截止没到时答截止未到」。

#### 不处理的表

| 表 | 为什么不处理 |
|---|---|
| `match_rating`、`match_rating_applied` | 主键打散,没有二级索引,写入均匀。只有计分局写(约 0.09λ:S1 75 笔/s,目标口径 1.5K 笔/s),数据多了按大小分裂,每裂一次负载减半 |
| `match_rank_source`、`match_rank_outbox` | 投榜流水。主键 `(source_epoch, mode, shard, …)` 已经按来源片分开,每片一条尾巴;只有计分局写 |
| `match_ranked_*`(赛季、战绩、宿敌、精选阵容) | 只有计分局写。主键以 `player_id`、`battle_id` 打头的写入均匀;以 `season_id` 打头的后面跟着打散的 `player_id`,一个赛季内均匀。(2026-12-22 补)赛季战绩新加的 `(season_id, standing_key, player_id)`:赛季进行中 `standing_key` 恒为 0,后面跟打散的玩家号,不是末尾热点;流派汇总改由后台成批合并,不再每局改 |
| `match_role_occupancy` | 只有帮会历练建房、开局才写(§4)。索引 `(owner_kind, owner_id, player_id)` 第二列是打散 ID,不是时间 |
| 观战(`match_spectator*`) | 玩家主动去看才写,不是每场战斗必经 |
| 战书、江湖恩怨、试炼卡、残局、战斗脚本(§8.5 那 8 张及同类) | 玩家主动发起的功能,§8.5 已判 |
| 群仙问道赛(`match_tournament_*`,上面预切的两张除外) | 赛季制的功能,不是每场战斗必经。主键以 `season_id` 加打散 ID 打头的,一个赛季内写入均匀;唯一一条时间型索引 `(delivery_state, updated_ms, reward_id)` 只在发奖时写。(2026-12-21 补)新加的竞猜者表 `match_tournament_predictor` 主键 `(season_id, player_id)`,同此理。战队表的名次序索引 `(season_id, state, standings_key, squad_id)` 在报名期是末尾型(新报名的队都是 0 分,键尾是报名时刻),但写入量就是报名速率,估算峰值每秒百笔级,远低于一个 Region 的写预算;预测表的 `(season_id, match_id, result_state)` 一场决赛的写入集中在一个前缀里,前缀内按玩家 ID 打散,靠按负载分裂摊开 |
| `match_global_policy`、`match_manual_resolution`、`match_rank_removal`、`match_grudge_applied` | 运维、删角、恩怨结算才写,量小 |

#### 代价和限制

- **每个不带分区列的读要读 64 个分区。** 撮合池取队头就是这样:它按 `(state, mode, config_id, …, enqueued_ms)` 取,不按玩家。每个池段每秒读 2 次,所以每段每秒 128 次很小的索引读,和负载无关。池拆成子池、子池数整除 64 时,每个子池只读 64/子池数 个分区。
- **留作后台、读 64 个分区的语句**(都不在玩家请求路径上):终局原件清空的补读、直入局收尾两条、入队恢复两条、运维清单、终局发件箱的积压计数、换季看旧季的票关完没有一条(取到一行就停;2026-12-22 之前换季有三条)、`DirectPayloadByBattle`。
- **Region 数**:九张表至少 576 个(每分区一个),七张预切表每张 16 段再乘索引条数。
- **分区表不能改列类型**,要改只能加新列。唯一键必须含分区列,所以这九张表以后也不能加不含分区列的唯一键(TiDB 的全局索引可以绕开,见「否决的做法」第 6 条为什么不用)。
- **改分区数、换分区列都是在线整表重拷**,上线后基本不做。

#### 否决的做法

1. **分区表设 `merge_option=deny`**:索引旧端删空的 Region 永远合不掉,见上。
2. **PD 的 `enable-cross-table-merge=false`**:也能让分区不合并,但它是整个集群的开关,所有库的小表都不再合并;而且是 PD 配置,不随 `-migrate` 重放,搬到新集群要另外记得设。表属性跟着库走。
3. **学 data_service 加一列片号,索引改成 `(shard, state, 时间)`**:九张表各加一个要应用维护的列,每条索引、每条扫描都要改;一个副本负责多片时,`shard IN(…) ORDER BY 时间 LIMIT n` 没法跨片保序,TiDB 会把这些片里到期的行全读出来再取前 n 条,积压时最糟,只能改成每片发一条语句。分区不加列,本地索引的 `ORDER BY … LIMIT` 由 TiDB 跨分区归并。
4. **分区数取别的值**(16,或者和 64 互质的数):片号对不上分区号,每个副本都要读全部分区,见上。
5. **先不分区,等热了再 `ALTER TABLE … PARTITION BY`**:TiDB 支持,做法是在线把整张表拷一遍、重建全部索引。要动它的时候正是这张表最热的时候;现在数据可清,建表时带上没有成本。
6. **给不带分区列的读建全局索引**(TiDB v8.3 引入,v8.5.4 起支持非唯一的):全局索引是跨分区的一整段,「状态 + 时间」打头的建成全局索引,末尾热点原样回来;`team_launch` 按 `team_id` 的那条不是末尾型,但每次写单子都要多维护一条跨分区的索引,而整队语句带上队长就够了(上面那一小节)。
7. **给 `team_launch` 加一条发起者打头的索引**:带上发起者之后只读一个分区,分区里现有的索引和主键够用。
8. **七张打散键的表也分区**:它们没有末尾型索引,预切加 `deny` 已经把写入摊开,不必背「每条语句都要带分区列」这条约束。
9. **到期巡检把窗口放宽到「现在 + 2 分钟」**(为了把租约还有效、取证间隔中的局也数进去):等于把临近截止的健康局又读一遍,回到修之前的读量。
10. **给 `match_formation` 加一条 `(state, deadline_ms)` 索引**(11-05 评审时提过的方向):排期本身已经是「下次该看它的时刻」,把它排对就不用第二条索引;多一条索引,每场战斗多写一个末尾。

#### 其余库同样形状的索引:邮件、帮会、交易六张表按玩家分区(2026-12-19)

**状态**:代码和不连库的单测写完,在工作区,**没编译、没运行**。

- 改了三个 proto 的表选项(三张资产指令表的主键、三条删掉的索引),要先跑协议生成。生成之前会红的用例、交给 Gemini 的命令和真库核对项在 `docs/PROGRESS.md` 2026-12-19 的条目里。
- 邮件、帮会、交易库的表布局变了,旧库删掉重建(游戏没上线,数据可清)。迁移遇到旧布局停在 `primary key mismatch`(三张资产指令表,两种后端都查)或 `partition layout mismatch`(TiDB),退出码 4。
- 下一小节是 12-13 的原结论,留作沿革,已被本小节取代。

**为什么不等了。** 12-13 的结论是「这次不动,另起一项,趁上线前做」。有两件事上线后是单向门:聚簇主键建表后改不了(§8.6);给有数据的表分区是在线整表重拷,而要动它的时候正是它最热的时候。负责人定:不等压测,按结构定;判断不用分的表,把理由写下来就算定了。

**判据。** 一张表分不分,看四条:

1. **形状**:有没有首列取值少、后面跟时间(或首列就是时间)、给后台循环用的索引。这种索引不管多大,每个首列取值只有一个写入末尾。
2. **写入由什么驱动**:每次玩家操作都写、随在线人数涨;还是只在例外路径和运营操作上写,或者按实体个数有上界。
3. **有没有合适的分区列**:它在主键里;前台语句都用等值带着它;后台扫描正好按它的片号分工。缺一样,分区要么建不出来,要么把前台的读变成 64 个分区各读一遍。
4. **现在不做的代价**:要换主键的是单向门,现在做。主键已含分区列、没有唯一键挡着的,以后还能在线 `ALTER TABLE … PARTITION BY`。补救办法本来就不是分区的(另建一张表、换一条索引),上线后照样能加。

排在分区前面的还有一问:**这条索引有没有读者**。没有就删掉,热点跟着它一起没了。

**分区的六张表。** 都按 `player_id` 哈希分 64 区,分区号 = `player_id % 64` = 后台分工片号(`workshard.Shards`):

| 库 | 表 | 主键 | 这种形状的索引、什么时候写 |
|---|---|---|---|
| 邮件 | `mail_asset_op` | `op_id` 改成 `(op_id, player_id)` | `(status, next_attempt_ms, op_id, player_id)`、`(mail_id, status)`。每次领附件一行 |
| 邮件 | `mail_state` | `(player_id, mail_id)`,不变 | `(mail_id, claim_state)`:全服邮件时所有人的状态行挤在同一个 `mail_id` 上。和上一张一起分才有用 |
| 帮会 | `guild_asset_op` | `op_id` 改成 `(op_id, player_id)` | `(status, next_attempt_ms, op_id, player_id)`。每条帮会资产指令一行 |
| 帮会 | `guild_client_request` | `(player_id, client_request_id)`,不变 | `(created_ms)`。每次帮会写请求一行收据 |
| 帮会 | `guild_daily_counter` | `(player_id, counter_kind, ref_id, period_key)`,不变 | `(period_key)`。每人每日计数第一次落行 |
| 交易 | `trade_asset_op` | `op_id` 改成 `(op_id, player_id)` | `(status, next_attempt_ms, op_id, player_id)`。每条交易资产指令一行 |

量:帮会库按[容量模型](./capacity-model-hok-scale.md) §2.8 是 S1/S2/S3 每秒 833 / 4,167 / 8,333 次写,S2 起 `guild_client_request` 和 `guild_asset_op` 的末尾超出单 Region 预算。邮件和交易没有可用的数;邮件的最坏形状不用参数也看得出:全服邮件、全体在线同时领附件,一次领取往四段热点各写一笔。分区后每段各除以 64。

**删掉的三条索引(没有读者)。**

| 表 | 删掉的索引 | 现有语句怎么读这张表 |
|---|---|---|
| `mail_state` | `(claim_state, updated_ms)` | 带 `claim_state` 的语句都走主键或 `(mail_id, claim_state)`。每次读信、领取、删信都改 `updated_ms`,等于每次白写一条索引项 |
| `guild_trial_lobby` | `(state, updated_ms, lobby_id)` | 大厅巡检按 `(state, lobby_id)` 翻页,其余都按主键。大厅每次变动(进出、准备、同意)都把 `updated_ms` 写成当前时刻 |
| `guild_trial_launch` | `(state, updated_ms)` | 到期巡检走 `(state, next_check_ms)`,按战斗找走 `(battle_id)`,其余按主键 |

核法:邮件库、帮会库非测试代码里出现这三张表名的语句逐条看过;又搜了按 `updated_ms` 取范围或排序的语句、按名字引用这几条索引的地方(代码、测试、脚本、文档),都没有。同表其余索引的序号往前挪一位(索引名按位置编号),没有地方按名字用它们。以后真要这样读,加一条普通索引是在线操作。

**不分区的表。**

| 库 | 表与索引 | 为什么不分 |
|---|---|---|
| 好友 | `friend_request` 的 `(status, updated_ms)` | 没有合适的分区列,这张表有两头。清理按发起方 `from_player_id % 64` 分工;可每次发申请都要数对方的待处理数(`to_player_id = ? AND status = ?`),收到的申请列表、按 `request_id` 同意或拒绝也都不带发起方。按发起方分区,这三条前台语句每次读 64 个分区;按接收方分区,清理的片对不上,发起方那一头的计数读 64 个分区。好友推荐的两条查询按方言逐条调过执行计划(`recommend_sql.go`),分区之后要重调。主键 `(from_player_id, to_player_id)` 已含两个候选列、没有唯一键,以后仍可在线分区,不是单向门。(2026-12-21 修订:分不了区的结论不变,这条索引已经改成片号列打头,见「分不了区的表:片号列打头的索引」小节) |
| 好友 | `friend_capacity` 的 `(friend_count, created_ms)` | 新行落在 `friend_count = 0` 那一段的末尾,但一个玩家只建一次(闲置回收之后再被申请才重建),按玩家数有界,不是每次操作都写。12-13 写的理由「后面跟的是建号时间,散在段内」只对改计数成立,这里改准 |
| 好友 | `friend`、`friend_block` | 主键和索引都以打散的玩家号打头,没有这种形状。`friend_request` 的 `(request_id)` 也不是:申请号由号段发,打散过 |
| 交易 | `trade_commerce` 的 `(status, updated_ms)`、`(kind, status, expires_ms)` | 没有合适的分区列。到期扫描按 `commerce_id % 64` 分工;可前台最热的读是挂单簿(按市场、物品、方向、价格取最优),还有按卖家、买家、父单、对手单的读和按 `request_key` 的幂等读,都不带 `commerce_id`,分区后每次读 64 个分区。唯一键 `request_key` 不含 `commerce_id`,分区之前还得先拆幂等键。主键不用换,不是单向门。(2026-12-21 修订:分不了区的结论不变;`(status, updated_ms)` 已经改成片号列打头,`(kind, status, expires_ms)` 换成了 `(kind, status, commerce_id)`,见同一小节) |
| 交易 | `trade_listing`、`trade_favorite`、卖家信用几张 | 12-13 已判:`trade_listing` 取值少的列后面跟的是类目和价格,写入散在段内;其余以打散 ID 打头 |
| 邮件 | `mail_message` 的 `(kind, expire_ms)` | 一封信一行,只在发信时写一次,领取不改它(领取写的是上面两张分区表),所以「全服邮件全体领取」这个最坏形状已经不碰它。收件箱按收件人、帮会、全服三种可见性读,分区后每次开信箱读 64 个分区;幂等唯一键 `(sender_kind, request_id)` 不含 `mail_id`。(2026-12-22 修订:分不了区的结论不变,这条索引已经改成片号列打头的 `(work_shard, expire_ms)`,见「其余几张照此办理」小节) |
| 帮会 | 三张欠发表 `guild_trial_reward_owed`、`guild_war_credit_owed`、`guild_emblem_refund_owed` 的 `(created_ms)` | 只在例外路径写(正常发放没成才欠),转成正式指令后就删,常态近空。转换循环每个副本自己带游标全表轮转,不按片分工。主键已含 `player_id`、没有唯一键,不是单向门 |
| 帮会 | `guild_trial_battle` 的 `(state, created_ms)`、`guild_trial_launch` 的 `(state, next_check_ms)` | 按局写,不按人:一场帮会历练一行。后台靠租约或逐行条件更新认领,没有按片分工,没有能对齐的分区列。主键是打散的局号、申请号,没有唯一键,以后可在线分区。(2026-12-22 修订:两条都改成片号列打头,见「其余几张照此办理」小节) |
| 帮会 | `guild_trial_lobby`、`guild_trial_lobby_slot`、`guild_trial_launch_role` | 删掉上面那条之后,剩下的索引要么以打散 ID 打头,要么是 `(state, lobby_id)`(后面跟的是打散的大厅号,不是时间)。(2026-12-22 修订:后一条换成了片号列打头的 `(work_shard, state, due_ms)`,见「只增不减的表要有保留期」小节) |
| 帮会 | `guild_application` 的 `(expire_ms)`;`guild_war_bounty` 的 `(status, expires_at_ms)`、`(zone_id, status, expires_at_ms)`;`guild_war_feud` 的 `(zone_id, status, ends_at_ms)` | 申请入帮、发悬赏(要托管资产)、宣战才写,是玩家或帮会主动发起的低频操作,不是每次帮会请求必经。`guild_application` 的主键 `(guild_id, player_id)` 含 `player_id`、没有唯一键,以后可在线分区。(2026-12-22 修订:`(expire_ms)` 没有读者,删了;`(status, expires_at_ms)` 改成片号列打头;`zone_id` 打头的两条每个区的人数有上界,不动。见「其余几张照此办理」小节。同日又改:`guild_war_feud` 的 `(zone_id, status, ends_at_ms)` 没有语句读它,删了) |
| 流水 | `gm_recall_op` 的 `(status, next_attempt_ms, op_id, player_id)` | 由 GM 回档批次驱动,不随在线人数涨,没有回档时不写。它实现同一个 `assetop.Store` 接口,只跟着改了签名(`ListDue` 回带玩家号的键,`Claim` 只用其中的 `op_id`),表和语句没变 |
| 支付 | `payment_intent` 的 `(state, next_check_ms)`、`payment_txn` 的两条 | 充值下单和渠道回调才写。支付链路正确性在前,不为推不出来的量改它的键。(2026-12-22 修订:片号列打头的索引不动主键和唯一键,这条理由不再成立,三条都改了,见「其余几张照此办理」小节) |
| 榜单 | `rank_mail_reward` 的 `(status, next_attempt_ms)` | 榜单结算时在结算事务里成批插入,发奖循环靠租约逐行认领,节奏由榜单服务自己定。慢了只是奖励邮件晚到 |

`friend_request` 和 `trade_commerce` 是形状对、写入也随玩家操作涨的两张,不分是因为分区这个办法不合用,不是因为量小。它们的量推不出来(容量模型写明未知),这里给一个不用假设的参照:这种索引一个末尾每秒 1,000 笔,相当于 S1(在线 100 万)每个在线玩家平均每 17 分钟写一次,比排一次匹配(每 20 分钟)还勤;目标口径(在线 2000 万)是每人每 5.6 小时一次。真压到上沿时的补救都是加东西、不是整表重拷:`friend_request` 可以在线按发起方分区,同时把接收方那三条读改掉;`trade_commerce` 把到期排期搬到一张按 `commerce_id` 分区的小表上。(2026-12-21 修订:负责人定查出的问题不留到以后,这两条索引当天改了,不等压到上沿;用的不是这里写的两种补救,见「分不了区的表:片号列打头的索引」小节。)

**做法。**

1. **建表前的核对放宽**(`go/schemamigrate/plan.go` 的 `setHashPartitions`):从「表带唯一键就拒」改成「每条唯一键都含分区列」。资产指令表的唯一键 `(player_id, stream, stream_epoch, seq)` 以分区列打头,过得去。单测 `TestHashPartitionAllowsUniqueKeyContainingTheColumn`。
2. **分区声明各库一份**:`go/mail/internal/data/table_placement.go`、`go/guild/internal/data/table_placement.go`、`go/trade/internal/data/table_placement.go` 的 `hashPartitionedTables`、`HashPartitions`。`-migrate` 建表时带分区子句,建完设表属性 `merge_option=allow`(`KeepPartitionsApart`,理由同「表属性为什么是 allow」)。常驻进程启动时的 `Plan` 核真实布局,不符就拒绝启动。迁移账号白名单不用动:按 `PLAYER_ID` 分 64 区那一条 12-13 已经放行。
3. **资产指令表的主键是 `(op_id, player_id)`**。按主键的语句都写 `op_id = ? AND player_id = ?`,只读一个分区。共享接口跟着带上玩家号(`go/shared/assetop/types.go` 的 `OpKey`):`ListDue`、`ListDueOwned`、自动放弃的候选读回 `[]OpKey`,`Claim` 收 `OpKey`。四个实现(邮件、帮会、交易、流水库的回收)和测试替身一起改。
4. **后台扫描只读自己的分区**:`workshard.Filter.From(表, 分区列, partitioned)` 在表名后面接 `PARTITION (p3,p17,…)`,分区名和归属条件里的片号是同一组。(2026-12-19 复核时加了「分区列」这个参数:归属条件取模的那一列不是表的分区列时,片号对不上分区号,列分区会漏掉本副本该处理的行,而且只在 TiDB 上漏,MySQL 档不带子句,用例看不出来。这时 `From` 读整张表,结果不变,只是多读。分区列由各库 `table_placement.go` 的 `hashPartitionColumn` 给,和分区声明用的是同一个常量。匹配库的 `WorkShardScan` 本来就按表查分区列来拼条件,没有这个口子。)归属条件 `MOD(player_id,64) IN(…)` 照留在 `WHERE` 里,MySQL 档靠它分工。三个库的重投到期读和终态指令清理、帮会的请求收据清理与每日计数清理、交易的收据确认都这样读。邮件的过期清理不在其中:它的来源是没分区的 `mail_message`,去探两张分区表时,个人邮件带上收件人只读一个分区,广播邮件读全部分区(第 7 条登记了)。
5. **`partitioned` 由装配方按后端给**:TiDB 为真,MySQL 为假(没分区的表带 `PARTITION` 子句会报错)。给错成假只是多读分区,给错成真在 MySQL 上第一条扫描就报错,不会悄悄读错。
6. **只带 `op_id` 的入口先查这行是谁的**:人工终结、运维工具读行这两类入口手里只有 `op_id`。帮会库、交易库各有一个 `ownerOfOp`:`… WHERE op_id = ? LIMIT 2`,`op_id` 是主键前缀,每个分区各探一次;读到两行就报错停下。这是运维路径,64 次点查可以接受。
7. **有意读多个分区的语句逐条登记**:每个库的 `table_placement_test.go` 里一张表,写明原因。共用的检查在 `go/shared/workshard/workshardtest/statements.go`:用 Go 的语法树求出包里每个字符串,凡是 `FROM`、`JOIN`、`UPDATE` 分区表的语句必须带 `player_id = ?` 或 `player_id IN (`,否则要登记;登记了却不再出现的条目、认出的语句数低于下限也算红。现在登记的:
   - 邮件 5 条:最老未决行的指标;广播邮件的过期清理(候选读、复核、删状态行、删前确认)。广播邮件的状态行和领取指令本来就散在全部玩家的分区里。
   - 帮会 8 条:`ownerOfOp`;运维列卡住的行;最老未决行的指标;日对账翻页和自动放弃候选(只在当选的那一个副本上跑);按帮查在途的徽记买断两条(单子绑的是帮会,下单的帮主可能已经交接退帮);回档对账按玩家列表查(`player_id IN (…)` 在拼接的下一段里,TiDB 按列表裁剪)。
   - 交易 6 条:`ownerOfOp`;运维列卡住的行;最老未决行的指标;日对账翻页;自动放弃候选;按合同找它的指令行。

**交易库的三处判断。**

- **按合同找指令行保留为读全部分区。** 合同结案、取消时要按 `(ref_kind, ref_id)` 找出这张合同名下的全部指令。照腿上记的玩家号逐个去读更省,但合同转人工隔离时流程数据可能解不开,参与者也可能已被人工改绑,这时仍要能截止托管扣款。代价是每张合同结案、取消各一次 64 个分区的索引探查。
- **收据确认改成按玩家分工。** 原来按 `op_id % 64` 分工,分区之后片号要等于分区号,改成 `player_id % 64`;翻页游标仍然是 `op_id`(`op_id > ? ORDER BY op_id LIMIT ?`)。它沿聚簇主键读,要 TiDB 在所列分区之间按序归并、读够就停;这一条是假设,列在「没验证的」里。
- **读一条腿的结果直接传腿。** 腿上的 `(op_id, player_id)` 就是指令行的主键:`op_id` 只在引擎建指令的同一个事务里写上,`player_id` 只在还没建指令时才会被人工改绑。

**帮会库的锁序重新论证了一遍**,写在 `go/guild/internal/data/asset_store.go` 的文件头:主键换成两列之后,点锁仍是完整主键等值,锁的还是同一行,各条路径取锁的先后没变。

**`op_id` 全库唯一从此靠发号器。** 主键是 `(op_id, player_id)` 之后,库只保证这一对不重复,不再保证「一个 `op_id` 只有一行」。这一条靠发号器发的永久 ID 全局唯一(`AGENTS.md` §7 不变量 1)。幂等和序号不受影响,仍由唯一键 `(player_id, stream, stream_epoch, seq)` 保证。发号器真出了重号的话:同一个玩家名下撞号,主键照样拦住;两个玩家各有一行同号的指令,按主键的语句各读各的,不会串;只带 `op_id` 的入口读到两行,报错停下。

**漏洞分析。**

| 可能出的错 | 会怎样 | 靠什么挡 |
|---|---|---|
| 分区号不等于 `player_id % 64` | 只读自己分区的扫描漏读,指令到期没人重投 | 「没验证的」里那条假设;真库核对项专门核它。漏读不丢数据,行还在,改回读整张表就恢复 |
| 新写的语句没带 `player_id` | TiDB 上读 64 个分区,结果不错,只是慢 | 各库的 `TestPartitionedTableStatementsReadOnePartition` |
| 后台扫描分工用的列不是表的分区列(比如交易收据确认改回按 `op_id` 分工) | 不挡的话:TiDB 上只读到片号碰巧对上的行,其余的没有副本处理;MySQL 档不带 `PARTITION` 子句,用例全绿 | `workshard.Filter.From` 核对条件的列就是传进来的分区列,不是就读整张表(2026-12-19 复核时加);`TestFilterFromReadsOnlyOwnedPartitions` 钉住这一条,各库核语句文本的用例也会因为少了 `PARTITION` 子句变红 |
| `partitioned` 给错 | 见做法第 5 条 | MySQL 上直接报错;TiDB 上只是多读 |
| 成员表变化的几秒里两个副本读同一个分区 | 和分区之前一样:重复读,后到的一方领取落空 | 逐行的条件更新和租约,正确性一直在那里,分工只省重复劳动 |
| 旧库没重建 | 迁移以退出码 4 停下,常驻进程拒绝启动 | 主键列与声明不符 `FindingPrimaryKeyMismatch`(两种后端都查);分区布局不符 `FindingPartitionLayoutMismatch`(TiDB) |
| 协议没重新生成就编译、跑测试 | 表定义还是旧主键,建表前的核对报主键不含分区列 | 交接第一步写明先跑协议生成;会红的用例清单在 `docs/PROGRESS.md` |
| 以后给这六张表加不含 `player_id` 的唯一键 | 建表前就报错 | `setHashPartitions`;三个 proto 的表注释里写了 |

**代价。**

- Region 数:六张表至少 384 个(每分区一个),再乘各表的索引条数。
- 每条登记过的多分区读要读 64 个分区,都不在玩家请求路径上(上面第 7 条)。
- 分区表不能改列类型,要改只能加新列。
- `workshard.Shards = 64` 成了上线后改不了的参数,登记在[上线后改不了的参数](./launch-irreversible-parameters.md) 1.13。

**否决的做法。**

1. **资产指令表按 `op_id` 分区,唯一键和按玩家查的索引声明成全局索引。** 主键不用换。但重投扫描按玩家分工,片号对不上分区号,每拍读 64 个分区;按玩家查的普通索引要么也读 64 个分区,要么用 v8.5.4 才有的非唯一全局索引,还得先教 `schemamigrate` 和迁移账号白名单认全局索引。不把一个新机制放在资产链路上。
2. **主键换了,只带 `op_id` 的语句不改。** `op_id` 是主键前缀,结果是对的,但每次领取、终结都读 64 个分区,前台路径上白白多出 63 次探查;点锁也不再是完整主键等值,锁序的论证得重做。
3. **不分区,给到期索引前面加一列片号。** 不用换主键。但索引小的时候各片仍在同一个 Region 里,预切出来的段在表属性 `allow` 下会被合回去、`deny` 下终态那一段删空后合不掉(「表属性为什么是 allow」);一个副本负责多片时,`片号 IN(…) ORDER BY 时间 LIMIT n` 没法跨片保序。(2026-12-21 补:这条否决只对能分区的资产指令表成立。分不了区的 `friend_request`、`trade_commerce` 用的正是这个办法,两种做法各自适用什么表,见「分不了区的表:片号列打头的索引」小节。)
4. **只分 `mail_state`,不动 `mail_asset_op`。** 领附件时两张表都写,只分一张,另一张的末尾还在。
5. **给 `friend_request`、`trade_commerce` 也分区。** 没有合适的分区列,前台的读要读 64 个分区,见上表。
6. **`gm_recall_op` 跟着换主键、分区。** 写入由运营控制,没有回档时不写;换主键要动 GM 工具和导出的一批语句,没有对应的好处。
7. **没有读者的索引先留着。** 留着就是每次写多维护一条没人用的索引,形状还正好是末尾热点。

**这次没动、单列出来的。**

- `guild_trial_lobby` 的 `(guild_id, state, lobby_id)` 也没有读者,但它以打散的帮会号打头,不是末尾热点,不在这次的范围里,没有删。(2026-12-21:已删。)
- 交易的收据确认是沿主键翻已完成的指令行、再滤出待确认的,读量跟着指令表的总行数走,和分区无关。(2026-12-21:已给待确认标记加了本地索引。两条都见「分不了区的表:片号列打头的索引」小节。)

#### 其余库同样形状的索引:2026-12-13 的结论(已被上一小节取代,原文保留)

> 2026-12-19 修订:下面是 12-13 的原文。结论「这次不动它们」已经改成上一小节的逐表结论;第 3 条说的换主键、改接口已经做了,第 4 条说的「之后做不会被锁死」对没有换主键的那几张仍然成立。

「取值少的列 + 时间」打头、给后台循环用的索引,别的库也有:

| 库 | 表与索引 | 什么时候写 |
|---|---|---|
| 帮会、交易、邮件、流水 | 四张资产指令表 `guild_asset_op`、`trade_asset_op`、`mail_asset_op`、`gm_recall_op` 的 `(status, next_attempt_ms, op_id, player_id)` | 每条资产指令:插入时写待投那一段的末尾,到终态时移到终态那一段的末尾 |
| 邮件 | `mail_state` 的 `(claim_state, updated_ms)` 与 `(mail_id, claim_state)`;`mail_asset_op` 的 `(mail_id, status)`;`mail_message` 的 `(kind, expire_ms)` | 领附件、发信。全服邮件时,所有人的状态行和指令行带同一个 `mail_id`,落在同一小段里 |
| 帮会 | `guild_client_request`、三张欠发表的 `(created_ms)`;`guild_daily_counter` 的 `(period_key)`;历练几张的 `(state, updated_ms)` | 每次帮会写请求、每日计数第一次落行、历练开房 |
| 好友 | `friend_request` 的 `(status, updated_ms)` | 发申请、处理申请 |
| 交易 | `trade_commerce` 的 `(status, updated_ms)`、`(kind, status, expires_ms)` | 下单、成交 |
| 支付、榜单 | `payment_intent` 的 `(state, next_check_ms)`、`payment_txn` 的两条、`rank_mail_reward` 的 `(status, next_attempt_ms)` | 充值下单;榜单结算发奖(服务自己控制节奏) |

`friend_capacity` 的 `(friend_count, created_ms)`、`rank_score`、`trade_listing` 的几条不算:取值少的列后面跟的是建号时间、分数、价格,写入散在段内,不落末尾。

**结论:这次不动它们。** 理由和边界:

1. **开服档(S1)没有超出单 Region 预算的。** 容量模型里这些库只有帮会有数:S1/S2/S3 每秒 833 / 4,167 / 8,333 次写([容量模型](./capacity-model-hok-scale.md) §2.8)。S1 整个帮会库加起来不到一个 Region 的预算。按同一个数,**S2 起 `guild_client_request` 和 `guild_asset_op` 的索引末尾会超**。
2. **好友、邮件、交易、榜单没有可用的数。** 容量模型 2026-10-15 的目标修订写明这几类的峰值「不能仅由 PCU 推出……未知参数保持未知」,这里不拿编的数定布局。邮件有一个不用参数也看得出的最坏形状:全服邮件,全体在线同时领附件,每领一次往上表邮件那几段末尾各写一笔。S1 在线 100 万人、领取摊在 5 分钟时每段约 3.3K 笔/s,已经在预算上沿;摊得更短或在线更多就超。超了的表现是领取变慢、排队,不丢数据(领取是幂等的)。
3. **资产指令表要分区,得先换主键,这是一项单独的改动。** 四张表的主键是 `op_id`,重投循环按 `player_id % 64` 分片([资产指令重投分片](./assetop-redelivery-sharding-20261110.md) §2.2)。照匹配的做法「分区号 = 片号」就要按 `player_id` 分区,主键得改成含 `player_id`;共享的 `assetop.Store` 接口(`Claim`、`Load`)现在只传 `op_id`,要改成带玩家号,四个服务的实现、约 40 条语句和 Java 版跟着改。这是资产链路上的改动,按 AGENTS §11 的优先级(正确性在前,有数据支撑的性能在后)不该夹在匹配这一批里盲改。邮件的两张表要一起做才有用:只分 `mail_state`,领取时 `mail_asset_op` 的末尾还在。
4. **之后做不会被锁死。** 主键含打散 ID、没有唯一键的表(`mail_state`、`guild_client_request`、`guild_daily_counter`、三张欠发表)随时可以在线 `ALTER TABLE … PARTITION BY HASH(player_id) PARTITIONS 64`,语句本来就都带 `player_id`,代码不用动。资产指令表不换主键也有一条在线的路:按 `op_id` 分区,唯一键和按玩家查的索引在同一条语句里声明成全局索引(`UPDATE INDEXES (… GLOBAL)`),代价是重投扫描每拍读 64 个分区、`schemamigrate` 要先学会声明全局索引。趁数据可清时换主键更干净,所以另起一项去做,不留到上线后。

所以 §8.6「别的表等压测时看 KeyViz」对匹配库不再适用(按结构定了),对这几个库仍然是现状:它们的量推不出来。

#### 分不了区的表:片号列打头的索引(2026-12-21)

**状态**:代码和不连库的单测写完,在工作区,**没编译、没运行**。

- 改了三个 proto 的表选项(好友申请表、交易合同表各换索引、加列;交易指令表加一条索引;帮会历练大厅表删一条索引),要先跑协议生成。生成之前会红的用例、交给 Gemini 的命令和真库核对项在 `docs/PROGRESS.md` 2026-12-21 的条目里。
- 好友库、交易库、帮会库的旧库删掉重建(游戏没上线,数据可清)。没重建的库,迁移现在会停在 `index columns mismatch`,退出码 4(见下面第 7 处)。

**起因。** 12-19 那一小节把 `friend_request` 和 `trade_commerce` 判成「形状对、写入也随玩家操作涨,但分不了区」,只写了压到上沿时的补救;另有两条单列出来没动(一条没有读者的索引、交易收据确认的读法)。负责人 12-21 定:查出来的问题不留到以后,不等压测,按结构定。所以这四件当天做掉。回头把这两张表的全部语句再核一遍时,又查出三处(下表后三行)。

**处理的七处。**

| # | 对象 | 问题 | 做法 |
|---|---|---|---|
| 1 | `friend_request` 的 `(status, updated_ms)` | 每次发申请、同意、拒绝都写在三个状态各自那一段的末尾。读它的只有终态清理,待处理那一段没有任何读者。分片条件 `MOD(from_player_id, 64)` 只是索引项上的过滤,积压时每个副本都要读过别的片的索引项 | 加列 `work_shard`(发起方 `from_player_id % 64`,插入时写),索引改成 `(work_shard, status, updated_ms)`,清理的条件写成 `work_shard IN (…)` |
| 2 | `trade_commerce` 的 `(status, updated_ms)` | `updated_ms` 兼作调度键,合同每推进一步都写成当前时刻 | 加列 `work_shard`(`commerce_id % 64`),索引改成 `(work_shard, status, updated_ms)`;到期扫描和转人工列表都带片号条件 |
| 3 | `trade_commerce` 的 `(kind, status, expires_ms)` | 截止时刻随建单时刻往后排,同样挤在末尾。唯一的读者是寄售与拍卖的浏览,它按 `commerce_id` 翻页,走这条索引每一页都要把在售的全读完再排序 | 换成 `(kind, status, commerce_id)`,语句不用改。读变成顺着索引取一页;写入按打散的合同号散在段内 |
| 4 | 参考价的读(`SQLReferencePriceReader`) | 没有按物品的索引。玩家每查一次参考价、每次当面交易估值,都要读遍 7 天窗口内全服所有结案合同,再滤出这一个物品 | 加列 `fill_settled_ms`(只有结案的撮合成交非 0)和索引 `(item_config_id, currency_type, fill_settled_ms, commerce_id)`,查询改走它,倒着取最近的成交 |
| 5 | 交易收据确认(`AckDue`) | 没有待确认标记的索引。每一轮都从游标沿主键读到表尾再滤出待确认的,读量跟着整张指令表的行数走,而待确认的通常只有几行 | `trade_asset_op` 加本地索引 `(receipt_ack_pending, op_id, player_id)`,语句和循环不变 |
| 6 | `guild_trial_lobby` 的 `(guild_id, state, lobby_id)` | 没有读者(大厅巡检按 `(state, lobby_id)` 翻页,其余都按主键) | 删 |
| 7 | 迁移只按名字比对索引 | 索引名是按位置编的序号(`idx_<表名>_<序号>`)。在 proto 里把一条索引原位换掉、或者删掉排在前面的一条,没重建的库里同名的索引还是旧的那些列,迁移照常通过:读它的语句用不上索引,该删的热索引也还留着,没有任何报错 | 迁移多核一项:库里索引(和唯一键)的列与 proto 声明的不一样,记 `FindingIndexColumnsMismatch`,进需人工项,退出码 4,常驻进程拒绝启动 |

第 1、2 处分不了区的理由在上一小节「不分区的表」里,结论没变:`friend_request` 有两头,前台的读一头带发起方、一头带接收方;`trade_commerce` 的盘口、按卖家、按买家、按幂等键的读都不带 `commerce_id`,唯一键 `request_key` 也不含它。

**做法:把片号存成一列,放在索引最前面。**

1. 表里加一列 `work_shard`,建行时写 `workshard.ShardOf(实体 id)`,之后不改。好友申请只有一处插入(发申请的那条 upsert;撞主键走更新分支时不动这一列,发起方没变,片号也不会变)。合同只有 `CommerceRepo.Insert` 一处。
2. 索引从 `(status, 时间)` 改成 `(work_shard, status, 时间)`。
3. 后台扫描的条件写成 `work_shard IN (本副本负责的片号…)`,由 `workshard.SQLShardColumnFilter` 生成。它是索引的边界,不是取模之后的过滤:别的副本的片根本不读。
4. **全部片都归本副本时,也要把 64 个片号逐个列出来**,不能像分区表那样把条件省掉:省了的话索引首列没有等值,整条索引用不上。不按片分工、但要走这条索引的读同理,用 `workshard.AllShardsColumnFilter`:好友清理里「有没有漏写 `updated_ms` 的终态行」那道保险、交易的转人工列表。
5. (2026-12-22 复核时补)`Filter.Args()` 交出去的实参切片不带多余容量。只负责一部分片时,片号切片的底层数组有空位(按 64 片预留)。调用方要是直接写 `append(owned.Args(), 截止时刻)`、紧接着又写 `append(owned.Args(), 条数)`,两次会写进同一个位置,先接上的实参被后一次盖掉:绑定的参数错了却不报错。全部片都归本副本和用例里的零值都没有空位,所以只在多副本时才出现,和上一小节漏洞分析里「后台扫描分工用的列不是表的分区列」那一行是同一类:单副本和用例都看不出来。当时全仓的调用都是另起一份切片再接,没有踩到;改成在 `Args()` 里统一裁掉容量(`slices.Clip`),直接 `append` 也会另起一份,不再靠每个调用方记得复制。没在两个构造函数里各裁一遍:以后加第三个构造函数又会漏。`TestFilterArgsCannotBeAppendedInPlace` 钉着。

**为什么加了片号就不热了。** TiKV 按大小切 Region(256 MiB),不按写入量切。不加片号时,索引再大、切出再多 Region,写入也只落在每个状态那一段的末尾所在的那几个 Region 上。加了片号,数据量按片号均匀铺在整条索引上,按大小切出来的每个 Region 都带着差不多份额的写入末尾:

- **Region 数少于片数时**(索引还小),每个 Region 盖住若干片,写入大致均分:每个 Region 的写入 ≈ 总写入 ÷ Region 数。Region 数 ≈ 索引大小 ÷ 256 MiB,索引大小 ≈ 写入率 × 条目留在索引里的时间 × 每条的大小,两边一约,**每个 Region 的写入 ≈ 256 MiB ÷(每条的大小 × 留存时间),和总写入率无关**。一条索引项按 50~100 字节估(含多版本,没实测),一个 Region 装 270 万~540 万条:留存 1 天是每秒 30~60 笔,留存 7 天是每秒 4~9 笔。
- **Region 数超过片数之后**,一片占一个到几个 Region,这一片的写入末尾都在其中:每个 Region 至多是总写入的 1/64,正好跨着两片交界的那个到 1/32。单 Region 预算 1,000 笔/s 对应这条索引全服每秒 3.2 万笔以上。

这个办法靠的是**索引里有留得久的大段**,Region 的切点才会落在各片之间:`friend_request` 的终态行留到保留期满(按天计),待处理的留到被处理;`trade_commerce` 的合同只增不删。

**和分区比差在哪,为什么资产指令表不用它。** 上一小节「否决的做法」第 3 条否决的就是这个办法,那条只对能分区的表成立:

| | 哈希分区 + 本地索引(上一小节的六张表) | 片号列打头的索引(这两张) |
|---|---|---|
| 前提 | 分区列在主键和每条唯一键里,前台语句都用等值带着它 | 没有。加一列、换一条索引,别的语句不受影响 |
| 开服第一分钟 | 建表就是 64 个分区,至少 64 个 Region | 整条索引在一个 Region 里,和这张表的行、别的索引一样,靠按大小分裂摊开 |
| 留存短、索引一直很小的表 | 照样分成 64 份 | 摊不开:Region 数由索引大小决定 |
| 后台扫描 | 只读自己的分区;分区之间按索引顺序归并,`ORDER BY 时间 LIMIT n` 读够就停 | 只读自己的片;片与片之间不保序,要排序就得把各片到期的都读出来再取前 n |
| 改片数 | 整表重拷 | 回填一列,是在线的 `UPDATE`;片数只能加不能减,见漏洞分析 |

资产指令表三样都占:能分区(语句本来就都带玩家号);重投要按到期时刻取最早的 n 条;未决那一段又小又翻得快。所以用分区。这两张表分不了区,而它们的扫描本来就不要求跨片保序:

- 好友清理的候选读是 `LIMIT`,不带排序,读够一批就停。
- 合同到期扫描原来就要跨五个状态段取前 n(`status IN (…)` 加 `ORDER BY updated_ms`),读的本来就是「已到期的全部行」再排序。加片号之后读的是「本副本负责的片里已到期的行」,比原来少。

**开服冷启动。** 表刚建时整张表(行和全部索引)只有一个 Region,这条索引的 64 个末尾都在里面。这是每张不分区的新表都有的,片号列不解决它,也不加重它。按上面的估法,开服后 t 秒时这条索引每个 Region 的写入上限约为(270 万~540 万)÷ t 再乘「每行在索引里改写几次」(好友约 2,合同约 3~6),并且不超过实际的总写入:一小时后是每秒一两千到几千笔,一天后降到每秒一两百笔以内。也就是说,只有开服头一小时全服这条索引的写入就超过单 Region 预算时才会超,超了的表现是这两张表写入变慢,不丢数据。这里不为它预切:预切出来的空 Region 在表属性 `allow` 下会被合回去,`deny` 下时间一路往前、删空的 Region 又合不掉(「表属性为什么是 allow」),迁移账号的白名单也不放 `SPLIT TABLE`。

**参考价那一列:用「别的行恒为 0」的列顶替部分索引(第 4 处)。** 要的是「某个物品最近结案的成交」,自然的索引是 `(物品, 币种, 时间)`。但合同表里只有材料集市的单子带物品号,商城单、当面交易、寄售、拍卖的物品号都是 0:直接拿 `updated_ms` 建这条索引,这些合同就全挤在「物品 0」那一段按时间排的末尾,等于新造一个末尾热点。MySQL 和 TiDB 都没有部分索引(只给满足条件的行建索引),所以单开一列 `fill_settled_ms`:只有结案的撮合成交(kind=4、side=0、status=11)写结案时刻,其余行恒为 0。这样:

- 不是成交的行在这条索引里是 `(物品, 币种, 0, 合同号)`,按打散的合同号散开;
- 成交按物品分段,各段各有一个末尾。物品有几百上千种,最热的一种也只占全部成交的一部分,和材料盘口那条索引是同一个量级,不是「取值少」的形状。

这一列是 `(kind, side, status, updated_ms)` 的投影。全仓写 `status` 的语句只有 `CommerceRepo` 的 `Insert`、`Save`、`SaveStatus` 三条,都在同一条语句里按同一个函数 `data.FillSettledMs` 写它:结案时进来,离开结案状态(比如被转人工)时清回 0。查询仍带着 `kind=4 AND side=0 AND status=11`,回表后再核一遍。窗口下界至少取 1,0 表示「不是结案的成交」。原设计「不缓存、直接读成交事实」没变,只是从每次读遍全服改成每次读这一个物品最近的至多 5,000 笔。(2026-12-22 修订:又套了一层每个副本 10 秒的短缓存,见「读量要有上界」第 6 处。)

**收据确认(第 5 处)。** `receipt_ack_pending=1` 只在终结指令的同一个事务里写上(托管扣款成功、带回了快照),确认之后清 0,所以它蕴含 `status=2 AND durable=1`,这两个条件留在语句里只是回表后的复核。新索引首列是布尔,后面跟打散的 `op_id`,写入散在段内,不是末尾热点;表是分区的,所以它是本地索引,各副本只读自己的分区。翻页游标 `op_id > ? ORDER BY op_id LIMIT ?` 和循环都不用改。

**迁移核索引的列(第 7 处)。** `go/schemamigrate` 原来只核「proto 声明的索引名库里有没有」。索引名是位置序号,所以下面两种改法在没重建的库上都发现不了:原位换列(这次的第 1、2、3 处)、删掉排在前面的一条(12-19 删的三条,后面的索引名整体前移)。现在建表语句里每条索引的列也解出来,和 `information_schema.STATISTICS` 按 `SEQ_IN_INDEX` 读到的逐列比(列名不分大小写,次序要一致),唯一键同样比。对不上进需人工项:退出码 4,常驻进程启动时的只读核对同样拒绝。它对所有用这个迁移的服务生效:哪个库以前改过索引清单又没重建,现在会停下来,这是查出了真问题,处置是按报告重建那条索引或者删库重建。

**漏洞分析。**

| 可能出的错 | 会怎样 | 靠什么挡 |
|---|---|---|
| 写路径漏写 `work_shard`(留成 0) | 行都算第 0 片:负责第 0 片的副本照常处理,不丢,只是不均 | 好友:真库用例 `TestSweep_ProductionWritePathStoresTheSweepShard` 走真实入口发申请后核这一列;交易:`TestCommerceWritesShardAndFillSettledMs` |
| 读的语句漏了片号条件,或者全部片时把条件省了 | 结果仍然对,但索引用不上,退成读整张表 | `TestSQLShardColumnFilter`(全部片也逐个列出)、`TestShardFiltersFollowOwns`、`TestCommerceShardedReadsCarryTheShardColumn`;真库核执行计划 |
| 以后把片数改小 | 存量行里超出范围的片号没有副本认领:终态申请永远清不掉,合同停在半路 | 片数就是分区数,已经是上线后改不了的参数([上线后改不了的参数](./launch-irreversible-parameters.md) 1.13,这两列补登在同一行);真要改,先回填这两列 |
| 以后把片数改大 | 存量行的片号都小于旧片数,仍有副本认领,不丢;只是不均,回填后恢复 | 同上 |
| 成员表变化的几秒里两个副本读同一片 | 和加片号之前一样:重复读,后到的一方落空 | 好友清理逐行按主键和条件删;合同推进靠行锁和版本条件。分工只省重复劳动,不承担正确性 |
| 有写 `status` 的语句没带 `fill_settled_ms` | 结案的成交进不了参考价(样本偏少、报样本不足),或者离开结案状态的还留在里面 | 写 `status` 的语句只有那三条,都调同一个函数;`TestCommerceWritesShardAndFillSettledMs` 钉三条语句的实参,`TestFillSettledMsFollowsTheSettledStatus` 钉结案状态的数值两个包一致,真库用例 `TestRealDBReferencePriceReadsSettledFillsOfTheItem` 走一遍进、出 |
| 旧库没重建 | 以前:同名索引还是旧的列,迁移照过,热索引还在。现在:迁移停在退出码 4 | `FindingIndexColumnsMismatch`,`TestDriftReportsIndexesWhoseColumnsDiffer` |
| 协议没重新生成就跑真库用例 | 建出来的表没有新列,插入报未知列 | 交接第一步写明先跑协议生成;会红的用例清单在 `docs/PROGRESS.md` |

**代价。**

- 两张表各多一列 4 字节的片号;合同表多一列 8 字节、多一条索引;指令表多一条本地索引。
- 一个副本负责全部片时,扫描要列 64 个片号乘状态个数那么多段范围(合同到期 320 段,好友清理 128 段)。每段是一次索引定位,个数固定,和行数无关。
- 转人工列表读全部 64 片再排序取一页。转人工是要人逐张处理的例外状态,存量小。
- 片与片之间不保序:合同到期扫描取的是本副本各片到期行排序后的前 n 条。它原来也只在本副本负责的片里取,语义没变。

**否决的做法。**

好友申请表:

1. **按发起方分区。** 数对方的待处理数、收到的申请列表、按 `request_id` 同意或拒绝都不带发起方,每次读 64 个分区。
2. **按接收方分区。** 发起方那一头的出站计数每次发申请都要读 64 个分区;除非在 `friend_capacity` 里另外维护出站计数,那是在锁序最敏感的模块里添一个新的不变量。清理的片也对不上分区。
3. **分区,再给不带分区列的读建全局索引。** 非唯一全局索引要 v8.5.4 起才有,还得先教 `schemamigrate` 和迁移账号白名单认它。不为一条清理索引引入新机制。
4. **另建一张按片分区的清理排期表。** 多一张表;发申请、同意、拒绝、拉黑时取消、过户清理五条写路径都要双写。
5. **删掉这条索引,清理改成沿主键轮转全表。** 读量跟着总行数走,待处理的行也得一行行读过去。
6. **按天分桶 `(日期, status, …)`。** 每天的新桶还是从一个末尾开始,只是把一个末尾换成每天一个。
7. **只把清理的条件换成 `work_shard`,不动索引。** 索引没变,末尾热点还在。

交易合同表:

1. **分区。** 见上一小节:前台的读每次 64 个分区,唯一键还得先拆。
2. **把到期排期搬到另一张按合同号分区的小表。** 能连冷启动一起解决,但合同状态和排期要两处双写,唤醒(`Wake`)要带上状态条件,是对合同引擎的大改;换来的只是开服头一小时那一段。
3. **参考价直接建 `(item_config_id, currency_type, kind, side, status, updated_ms)`。** 不带物品号的合同全挤在「物品 0」那一段的末尾,新造一个热点。
4. **参考价另建成交流水表,或者加缓存。** 流水表多一张表、多一次双写;缓存在没有索引时每次未命中仍是读遍全服,原设计也有意不缓存(不让旧行情冒充新行情)。(2026-12-22 修订:索引有了,未命中的代价固定,所以加了 10 秒短缓存;回源失败直接报错,不用旧值顶替。)
5. **收据确认另建一张待确认小表。** 终结、确认、清理三处的条件都要跟着改,一条本地索引就够了。

**这次用到、以后可以照搬的做法。**

- **分不了区的表上「取值少的列 + 时间」的索引:前面加一列存下来的片号。** 条件写成片号列的 `IN`,全部片时也逐个列出。适用于索引里有留得久的大段、扫描不要求跨片保序的表。
- **没有部分索引时,用「非目标行恒为 0」的列顶替。** 非目标行在索引里按打散的主键散开,只有目标行按时间排。列和它依赖的状态必须在同一条语句里写。
- **索引的时间列没有读者在用时,换成打散的主键。** 读按主键翻页的,反而从排序变成顺着索引读。
- **没有读者的索引直接删**,比任何改造都小。
- **索引名是位置序号时,迁移必须连列一起比。** 否则改索引清单在旧库上是无声的。

**观察项(和这次的热点无关,单列)。** `trade_commerce` 只增不删,全仓没有删它的语句。终态合同留多久、要不要归档是产品和合规上的决定(交易记录的保存期限),不在这次的范围里。对这次的做法它是有利条件(索引里的大段长期存在),但表会一直变大,盘口、按玩家的读都以打散 ID 或物品打头,不受影响。(2026-12-22 修订:最后一句对「按玩家的读」不成立。索引确实以玩家号打头,但给不出时间也给不出状态,每次都要读完这名玩家的全部历史合同,玩得越久越慢。已经改掉,见「读量要有上界」第 7 处。)

#### 其余几张照此办理(2026-12-22)

**状态**:代码和单测写完,在工作区,**没编译、没运行**。

- 改了帮会、邮件、支付三个 proto 的表选项和字段,要先跑协议生成。会红的用例、交给 Gemini 的命令和真库核对项在 `docs/PROGRESS.md` 2026-12-22 的条目里。
- 帮会库、邮件库、支付库的旧库删掉重建;没重建的库,迁移停在 `index columns mismatch`,退出码 4。

**起因。** 12-19 那张「不分区的表」里,有几行的理由是「低频」「量推不出来」「不为推不出来的量改它的键」。这些理由对分区成立:分区要换主键,要前台语句都带分区列。对片号列打头的索引不成立:它不动主键和唯一键,别的语句不受影响。既然有了没有前提的做法,就按结构一次定完,不再靠猜量。

**规则(以后新加索引也照这个判)。** 一条索引只要是「取值少的列(或者干脆没有)+ 时间」的形状:

1. 先问有没有读者,没有就删。
2. 有读者,写入又是由玩家或帮会的操作驱动的:能分区、扫描又要「按时间取最早 n 条」的,分区;其余在前面加片号列。
3. 只有下面五种留着不动,每一种都说得出上界:

| 为什么不用动 | 哪些索引 |
|---|---|
| 一个玩家一生只写一两次 | `friend_capacity` 的 `(friend_count, created_ms)` |
| 只在例外路径写,平时近空 | 帮会三张欠发表的 `(created_ms)`;聊天的 `chat_platform_recheck`(平台超时没答复才写) |
| 由运营或审核操作驱动,不随在线人数涨 | `gm_recall_batch`、`gm_recall_op`、`chat_world_retraction` |
| 服务自己控制节奏的批量 | `rank_mail_reward`:一次封榜至多 1 万行(`RankExactLimit`),发奖由循环按批领取 |
| 首列是区号,或者库本来就分片 | `guild_war_bounty` 以 `zone_id` 打头的那条、`guild_war_player_state` 的两条(每个区的人数有上界;`guild_war_feud` 的那条没有读者,同日删了);`account_directory`、`account_role_ref`、`account_role_rename`、`account_role_trade` 分在 64 个目录片库里,每个库各有各的末尾 |

**规则由守卫守着,不靠人记得。** `tools/scripts/check_hot_tail_indexes.py` 扫 proto 的表选项和手写的建表语句,这种形状的键必须分区、加片号列,或者登记一条说得出上界的理由;没登记就红,登记了却已经不在的也红。CI 每次提交都跑,几秒;红了怎么办写在脚本头注释里。它上线当天就报出三条手工扫描漏掉的:`team_launch` 另外两条(表已经分区),和 12-21 新加的参考价索引(一种物品一个末尾,理由见上一小节第 4 处),都登记了。匹配库和组队的几条在前面「不处理的表」和 1.12 里判过,理由照抄进登记表。

**处理的八处。**

| # | 对象 | 问题 | 做法 |
|---|---|---|---|
| 1 | `guild_trial_battle` 的 `(state, created_ms)` | 每一局的登记、结算、判过期都写在各状态那一段的末尾 | 加列 `work_shard`(`battle_id % 64`),索引 `(work_shard, state, created_ms)` |
| 2 | `guild_trial_launch` 的 `(state, next_check_ms)` | 开局、每次认领、终结各写一次 | 加列 `work_shard`(`request_id % 64`),索引 `(work_shard, state, next_check_ms)` |
| 3 | `guild_war_bounty` 的 `(status, expires_at_ms)` | 发单、生效、结单各写一次。前台按目标、按区、按帮读,分不了区 | 加列 `work_shard`(`bounty_id % 64`),索引 `(work_shard, status, expires_at_ms)` |
| 4 | `payment_intent` 的 `(state, next_check_ms)`;`payment_txn` 的 `(mall_due, next_attempt_ms)`、`(finalize_state, finalize_next_ms)` | 下单、领取查单、付清、推进商城、收尾都写在各状态的末尾。新品上架那种全服同时付款的时刻,全挤在一个 Region 上 | 两张表各加列 `work_shard`(主键低位那一列 % 64),三条索引都以它打头;到点扫描换一种取法,见下 |
| 5 | 支付的「最老未完成」指标 | 每一拍先读指标再扫到点的付款,两条共用一个 2 秒期限;指标要把未完成的行全读一遍 | 挪到单独的循环,各用各的期限,读的行数封顶一万,见下 |
| 6 | `mail_message` 的 `(kind, expire_ms)` | 个人邮件的到期时刻都是「现在 + 固定天数」,全服发信写在 `kind=1` 那一段的末尾。片条件 `MOD(mail_id, 64)` 是回表之后的过滤,候选读还要排序 | 加列 `work_shard`(`mail_id % 64`),索引 `(work_shard, expire_ms)`;去掉排序 |
| 7 | 开信箱(`ListMails`)的读 | 每开一次信箱,都要读遍全服每个帮的邮件和从不清理的历次活动邮件 | 先按四段索引收集候选,再按原来的可见条件核,见下 |
| 8 | 两条没有读者的索引 | `guild_application` 的 `(expire_ms)`:过期申请是按帮、按申请人顺手清的,没有语句单按到期时刻读,代码里反倒有两处在防优化器误选它、锁到别帮的行。`owner_transition_log` 的 `(created_at_ms)`:设计写着供保留期清理,清理没有实现 | 都删。后一张在 TiDB 上改用 TTL 保留 90 天(TTL 按主键分段扫,不需要时间索引) |

**支付的到点扫描:从随机一片开始,按索引顺序取满就停(第 4 处)。** 片号列打头的索引片与片之间不保序(上一小节的对比表)。原来的扫描是 `状态 = ? AND 到点时刻 <= ? ORDER BY 到点时刻 LIMIT 50`,单一等值加排序,读够 50 行就停。直接在前面加上 `work_shard IN (64 个)`,就得把到点的行全读出来再取前 50 行:平时没几行,可商城或渠道一故障就积压,那正是最不该多读的时候。所以换了取法:

- 每一次扫描随机挑一片开头,从它起转一圈,按索引的列序 `ORDER BY work_shard, 状态, 到点时刻` 取,取满 `LIMIT` 就停(`go/payment/internal/data/repo.go` 的 `dueRows`、`shardSpans`、`randomShard`)。读的行数恒为 `LIMIT`,不随积压涨。
- **顺带让后台工作能靠加副本变快。** 原来每个副本每一拍扫到的都是同一批最早到点的行,靠条件更新抢,抢不到的白跑:积压时加副本并不加处理速度。现在各副本从不同的片扫起,天然错开。
- 代价是全局先后没有了,只剩片内先后。支付不需要全局先后,要的是不饿死:起点随机,每一片都会轮到开头。固定从第 0 片起的话,积压时后面的片永远轮不到。

**为什么支付不用分区。** 它的语句几乎都按主键走,形式上能分区。没有用,是因为分区列只能取主键里的某一半:订单号是 UUID,低 64 位的最高位恒为 1,全部大于 2^63;本仓现有的分区表都建立在「ID 小于 2^63」上(12-19 小节「没验证的」),TiDB 给更大的无符号数算分区号的规则没有核实过。片号由服务自己算、存成列,不依赖数据库怎么取模。不拿钱的链路去赌一条没核实的假设。

**指标不许拖住业务(第 5 处)。** `pushMall` 每 2 秒跑一拍,先算「最老一笔等了多久」,再扫到点的付款,共用一个 2 秒期限。指标那条 `SELECT MIN(created_ms) … WHERE mall_due=1` 要逐行回表读全部未完成的付款。商城故障一久,积压到几十万行,光算指标就把 2 秒用完,后面的到点扫描必然超时返回:**一笔都推不动,积压再也消不下去**,商城恢复了也没用。渠道收尾那个循环同样。改法:

- 指标单独一个循环(30 秒一次,每条自己 10 秒期限),读不到就保留上一次的值,不影响推进。
- 至多读一万行。未完成的超过一万时,告警要的是「等了多久」的量级,不值得为精确值把整个积压读一遍。
- 用例 `TestPushingDoesNotWaitForTheOldestPendingGauge`:指标读得再慢,推进和收尾照样扫。

**开信箱:候选只管少读,可见规则仍只有一处(第 7 处)。** 细节在[邮件系统](./mail-system.md) 2026-12-22 一节,要点:

- 设计 §3.1 的前提是「读时合并只在有效系统邮件有界时成立」,实现没守住:可见条件里的 `owner_player_id = 0` 把全服每个帮的邮件和历次活动邮件都读进来再过滤。
- 改成先收集候选邮件号,四段各从一条索引的等值进:我的有效个人邮件;有效的系统邮件和本帮邮件;名单里有我的有效活动;我正在领取的。再按主键取邮件行,用原来那个可见条件核一遍。
- 候选宁可多收不能漏,漏了玩家就看不见那封信。用例 `TestTiDBInboxCandidatesCoverEveryVisibleMail` 把各种邮件都造一份,拿「不带候选、扫整张表」的结果逐人逐帮对答案。

**这几张摊得开吗。** 片号列的办法要索引里有留得久的大段(上一小节)。付清的意图、完结的付款、开局原件都只增不删;历练的对局除了解散帮会时删掉在途的几局,也只增;追杀令的终态留到保留期满;邮件留到到期再加 7 天。都满足。

**两个历练循环为什么不按片分工。** 到期巡检由租约保证同一时刻只有一个副本在跑。开局恢复每个副本都跑、靠条件更新认领,它只管作废的局:正常结束的局由结算收尾,不经这里;查慢了,作废的局晚几分钟释放占用,不影响结果和奖励。

**漏洞分析。**

| 可能出的错 | 会怎样 | 靠什么挡 |
|---|---|---|
| 写路径漏写片号 | 行全落在第 0 片:照样扫得到、清得掉,只是写入又挤回一个末尾 | 不连库:`TestActivityStatementsShape`、`TestInsertsWriteTheWorkShard`;真库:`TestTiDBTrialLaunchClaimWaitsForLaunchWindowAndClaimsOnce`、`TestPostBountyEscrowFinalizeSettlesTheBounty`、`TestTiDBInboxCandidatesCoverEveryVisibleMail` 核落库的值 |
| 扫描漏了片号条件,或者排序不跟索引的列序 | 结果对,但退成读整张表,或者积压时读全部到点的行 | `TestActivityStatementsShape`、`TestDueScansFollowTheIndexOrder`、`TestSweepQueriesPutShardFilterBeforeLimit` |
| 从随机一片起扫,有片重了或漏了 | 漏的片里的付款没人推进 | `TestShardSpansCoverEveryShardOnce`(64 个起点逐个核);真库 `TestTiDBDueScansReadEveryWorkShard` |
| 开信箱的候选漏了一类邮件 | 玩家看不见那封信 | `TestTiDBInboxCandidatesCoverEveryVisibleMail` |
| 名单行上抄的到期时刻和活动行分叉 | 抄得偏早,有效的活动看不见;偏晚只是多收,外层再判 | 活动建好之后到期时刻不再改,全仓没有改它的语句;导入在活动行锁下抄 |
| 过期但正在领取的邮件 | 只按有效期取会从信箱里消失 | 候选第四段专收它们;原有用例 `TestTiDBUnknownClaimStateNeverDeletesEvenAfterExpiry` |
| 带 TTL 的表在搬库期间自己删行 | 两边对不上 | `dbmove` 冻结之前核 TTL 已关,对任何表都一样([搬库手册](../ops/db-move-runbook.md) §4 第 5 步) |
| 旧库没重建 | 迁移停在退出码 4 | `FindingIndexColumnsMismatch` |

**代价。**

- 六张表各多一列 4 字节的片号。活动名单每行多两列、多一条索引(一份活动至多 100 万人)。
- 历练、追杀令的扫描每次列 64 个片号乘状态个数那么多段,到期的先全读出来再排序。到期没收尾的对局、追杀令平时没几行。
- 支付的扫描每一拍至多两条语句(从中间一片起转一圈时)。

**否决的做法。**

1. **继续按量判断,等压测再定。** 负责人定按结构定。而且写法已经有了,不动键,越早做越省。
2. **支付表分区。** 见上。
3. **支付按到点时刻全局排序。** 积压时每一拍读遍整个积压。
4. **支付按副本固定分片(成员表)。** 能错开,但要给支付接一份成员表;随机起点一行代码就有同样的效果,副本增减时也没有「某一片暂时没人做」的窗口。
5. **给「最老未完成」再建一条按 `created_ms` 的索引。** 每笔付款多写一条索引项,换一个精确到秒的指标,不值。
6. **系统邮件在每个副本的内存里各存一份。** 能省掉每次开信箱对同一小段的读,但列表、计数、翻页都要挪到 Go 里合并。有效系统邮件封顶 100 封、平时个位数,读同一段受限的是那台 TiKV 的读能力,不像写入那样卡在一个 Region 的串行提交上;真要分担,打开从副本读即可,不用改代码。
7. **发信时给每个收件人写一行(写时扇出)。** 设计 §3.1 已经否决:全服一封就是上亿行。

**这次用到、以后可以照搬的做法。**

- **不需要全局先后的后台扫描:从随机一片开始,按索引顺序取满就停。** 读的行数与积压无关,副本之间天然错开。
- **指标和业务扫描不共用期限,指标读的行数要封顶。** 否则积压越大,指标越慢,业务越推不动。
- **可见规则复杂的读:先用索引收集候选,再用同一个条件核。** 候选只管少读,规则不分叉;用「不带候选」的结果对答案。
- **只增不减的审计表用 TTL,不要为清理建时间索引。**

#### 读量要有上界(2026-12-22)

**状态**:代码和单测写完,在工作区,**没编译、没运行**。

- 改了匹配、交易两个 proto 的表选项和字段,要先跑协议生成。会红的用例、交给 Gemini 的命令和真库核对项在 `docs/PROGRESS.md` 2026-12-22「读量要有上界」的条目里。
- 匹配库、交易库的旧库删掉重建;没重建的库,迁移停在 `index columns mismatch` 或者报主键、列不符,退出码 4。

**起因。** 前面几小节治的是写:写入挤在一个 Region 上。上一小节支付那一处(第 5 处)顺带露出另一类问题,方向相反:**读的行数跟着积压、历史或者在线人数涨,而这个读又在玩家请求里,或者和正事共用一个循环、一个期限。** 平时几毫秒,单机测试和冒烟都看不出来。等积压起来,它先超时,把同一个循环里的正事一起拖停,积压从此消不下去。按这个形状把全仓的读过了一遍,查出来的当场修。

**规则(以后新加读也照这个判)。**

1. 周期性的读(指标、巡检、清理)行数要封顶。告警要的是「有没有积压、等了多久」的量级,只看最该先处理的前 N 行就够。
2. 指标和正事不共用 goroutine,也不共用期限。
3. 筛选条件要在索引里。取出索引项再回表过滤的,过滤掉的行越多越慢,`LIMIT` 管不到它们。
4. 按玩家的读不能随他的历史增长。历史按时间翻页,在办的按状态取。
5. 只想知道「有没有」的,找到一行就停,不要数。
6. 所有玩家读到的都一样的热门读(盘口、参考价、热门流派),每个副本留一小会儿,同时到的请求共用一次回源。库上的读量只看副本数,不看人数。
7. 全服共享的汇总行,不在每一局、每一单的事务里直接改。事务里只留下这一局的增量,由负责的那个副本成批合并。
8. 状态机、扫尾的每一步都分批,断点和那一批的改动同事务落库,换副本接着做。这一轮的时间用完不是失败,回 nil 等下一轮;回错误会让进程一直排空不了(`HoldRelay`)。
9. 收尾里不影响玩家继续玩的部分,放到「重新开放」之后在后台做。
10. 告警用的读数和看板用的读数分两条语句读,后者再慢也拖不慢前者。
11. `DISTINCT`、`GROUP BY` 回的行再少,也要先把范围里的索引项都读一遍:TiDB 稳定版的文档里没有「沿索引跳着读」这种做法。只想知道有哪几个值的,自己沿索引一个值一个值往后跳。
12. 每个副本每一轮都要问的那一句,读量不能随排队、积压的量涨。总代价是副本数乘读的行数,不封顶的话,加副本反而更重。

**处理的十处。**

| # | 读的是什么 | 会怎样 | 做法 |
|---|---|---|---|
| 1 | 资产指令「最老未决」指标,邮件、帮会、交易、GM 回档四处 | 每 30 秒把全部未决行读一遍再回表。离线玩家的未决行停放到 180 天才放弃,只涨不落。它和重投在同一个 goroutine 里:读得慢,重投就停,积压更多,读得更慢 | 单独一个 goroutine,每条流自己 10 秒期限;只看最该先重投的一万行(`assetop.PendingAgeScanRows`)。该投没人投的行到期时刻最早,一定排在最前,告警要抓的正是它们 |
| 2 | 匹配个人结算的首投页(`match_battle_settlement_source`) | 还没入箱的和已入箱、等玩家上线的混在一段索引里,靠回表看 `inbox_seq` 才分得开。默认参数(2 秒一轮、每轮 4 行、退避最长 5 分钟)下,一个副本只照看得过来约 600 行等待的;再多,到期没查的就一直占着队头,首投要逐行翻过它们。首投慢了,打完仗的玩家在 scene 里解不了冻 | 索引第二列加 `inbox_state`,两类各成一段。它和「`inbox_seq` 是否为 0」由同一条语句写,总是一致 |
| 3 | 匹配的三类积压读数、滞留局和超期未作废两个计数 | 三类积压的聚合共用 3 秒期限。积压一多整组超时,读数停在旧值,告警在最该响的时候不响;另两个计数同样随积压变慢 | 三类积压各看最该先投的一万行(`outcomeOutboxBacklogRows`);两个计数每个状态只看最早到期的 1,000 局(`dueFormationAuditRows`) |
| 4 | 排位换季 | 停招要在一个事务里关掉全服的票和整队单;收尾每一拍把整季读一遍、全季读进内存排名次、一个事务放掉全季的战报引用。参赛的人一多必然超时,换季永远卡在那一步,排位一直关着,还和投榜共用一个循环 | 整段重做:每一步分批、断点落库;排位只在「停招 → 在途的局打完 → 开新季」这一段里关着,排名次、发荣誉放到新赛季开了以后在后台做。见[排位架构](./ranked-play-production-architecture.md) §2.5 |
| 5 | 名局流派汇总(`match_ranked_featured_build`) | 每局排位结算都锁住最热门的那几行流派,锁到事务提交。一行每秒只过得去 30~50 局,而对局结果的消费是所有模式共用的一条流:排位一热,别的模式的结算一起慢 | 结算事务只把本局的流派增量留在待了结行上,后台每 5 秒成批并进汇总。见同一份文档 §2.1 |
| 6 | 材料盘口深度、参考价 | 看盘的人都去读同一段索引,热门物品的读全压在一个 Region 上;深度还要把整本盘口读完再汇总 | 每侧只读最优的 2,000 张挂单、给 50 个价位;每个副本各留 2 秒(深度)、10 秒(参考价)。见[聚宝斋](./jubaozhai-market.md) §15.11 |
| 7 | 「我的交易」、我的求购单、挂单数上限、当天流出额、角色过户前的在途检查 | 都按玩家取,但读遍他的全部历史合同。合同只增不删,玩得越久越慢 | 合同表给两侧当事人各加一列历史时刻,换两条、加两条按玩家的索引:翻历史按时刻,查在途按状态。见同上 §15.11 |
| 8 | 聚宝斋浏览页的总条数;撮合母单每收尾一笔子单时的「还有没有没收尾的」 | 前者每翻一页都数一遍全服在售;后者一张挂单最多 4,096 笔成交,每笔都把子单数一遍,一生的读量是成交笔数的平方 | 前者数到「页码上限 × 页长」为止,翻不到的部分客户端用不上;后者找到一张没收尾的就停 |
| 9 | 收件箱巡检(`player_inbox`) | 离线玩家没领的条目没人消费、也不删,只涨不降。每轮全读,任何一片超时整轮作废,告警用的读数停在旧值 | 每片每条语句至多数 1,000 行(`gaugeRowsPerShard`)。告警用的「近期已投递」只看近 24 小时写过的行,看板用的「搁得最久」另一条语句读 |
| 10 | 账号目录的两个积压计数(到期没删完的注销账号、没放掉的角色引用) | 积压时每次读完整个积压 | 每个账号片至多数一万行(`backlogCountRowsPerShard`) |

**复核又补的两处(同日)。** 两处都是去重:回的行只有几条,看着便宜,读的却是整段索引。第一遍清点只看了 `COUNT` 这一类,漏了它们。

| # | 读的是什么 | 会怎样 | 做法 |
|---|---|---|---|
| 11 | 撮合每轮先问的「哪些池有人排队」(`OccupiedPools`) | 每个副本每半秒问一次,原来把全服排队的票都读一遍。开服时排队的人估成同时在线的一成([容量模型](./capacity-model-hok-scale.md)的 Q,没有实测):在线 100 万就是 10 万行,再乘副本数 | 每张表至多看一万行。看满就当名单不全,不拿它筛,自己负责的段全读:排队的人到了这个数,各段多半都有人,不筛也没有白读多少。见[全服匹配](./global-match-hierarchical-pools.md) §5.3.1 |
| 12 | 解散帮会、帮主删角时要的「有帮会的区有哪些」(`guildZones`) | `SELECT DISTINCT zone_id FROM guild` 把全服每个帮的索引项读一遍,而解散是玩家请求 | 沿索引 `(zone_id)` 每次跳到下一个区:`WHERE zone_id > ? ORDER BY zone_id LIMIT 1`,一个区读一行。区最多几百个,跳完约半秒(推的),所以先摘它自己那一组的榜、立好墓碑,再逐区读清单摘其余的:请求的时间不够时,断的是玩家看不见的那一段 |

**看过、不用改的。** 每一处都说得出上界,或者不在要紧的路径上:

| 哪里 | 为什么不改 |
|---|---|
| GM 查流水的总数(`transaction_log_store.go`) | 人工触发,读单独的审计库。要的就是真实总数,封顶会把截断的结果当成全部 |
| 投榜读来源片(`rank_publisher.go` 的 `readRankShards`) | 一季一个模式固定 64 片 |
| 玩家的赛季对手前几名、往季战绩(`ranked.go`) | 按主键前缀读一名玩家一季的行;一季 56 天,往季一季一行 |
| 网关的角色上限检查(`CountZoneRoles`) | 只问设了上限、还开着创角的区,每区 10 秒一次;行数就是那道上限管着的角色数,只读索引 |
| 有效全服邮件的条数 | 有效的至多 100 封,满了就拒发 |

**漏洞分析。**

| 可能出的错 | 会怎样 | 靠什么挡 |
|---|---|---|
| 封顶之后读数不准 | 到顶时条数停在上限,年龄是下界 | 告警问的是「有没有、等了多久」,门槛都远小于上限,照样响;指标说明和运维手册都写了到顶的含义 |
| 封顶取错了一头 | 真正卡住的行看不见 | 都沿「该处理的先后」取。没人处理的行到期最早,一定在最前 |
| 拿缓存里的旧行情成交 | 按过时的价成交 | 成交只认 SQL 事务里的盘口,缓存只给人看 |
| 一个请求取消,拖着同一次回源的其他人一起失败 | 热门物品偶发报错 | 回源不跟着发起者取消,自己 3 秒期限;失败不缓存。`TestQuoteCacheSharesOneFetchAndOutlivesItsLeader`、`TestQuoteCacheDoesNotKeepFailures` |
| 增量还没并进汇总就丢了,或者并了两遍 | 流派出场数不准 | 增量和评分入账同一个事务提交;并进汇总和删增量也同一个事务。`TestRankedTiDBFeaturedBuildsMergeAcrossBatches` |
| 换季做到一半换了副本、重启 | 名次断档、荣誉多发 | 断点和那一批的改动同事务;发荣誉按主键只插一次。`TestRankedTiDBSeasonRollover` |
| 停招和正在提交的成局交错 | 停招之后又冒出旧季的局,换季数到「没有了」却还有 | 排位成局闸,见下一小节。`TestRankedTiDBStopAdmissionWaitsForBattlesBeingFormed` |
| 首投索引换了,语句还按 `inbox_seq` 筛 | 结果对,但又回到逐行翻 | 首投、等待两页都按 `inbox_state` 取;真库核执行计划 |
| 撮合的名单看满了上限,却当成全的用 | 名单外的池没人撮合,那里的人一直等 | 看满就回「名单不全」,不筛。`TestPoolSliceTiDBJoinRecordsPreferredRegion` |
| 解散帮会时请求的时间用完,区没扫完 | 别的区的旧榜上留一个查不到名字的条目,下次重建榜单才摘掉 | 自己那一组最先摘。`TestRemoveDisbandedGuild_OwnZoneDoesNotWaitForTheZoneList` |

**代价。**

- 合同表多两列 8 字节、多两条索引;建单多写两个索引项,状态每变一次多改两条索引。这些索引都以打散的玩家号打头,写入摊得开。
- 排位多两张小表。待了结表只随在途对局数,成局闸固定 256 行。
- 深度最多旧 2 秒,参考价最多旧 10 秒,各副本之间不同步。
- 积压超过上限时,指标不再给精确总数。要精确的数,人工到库里查。

**否决的做法。**

1. **给每个指标各建一条它想要的索引**(比如资产指令的「流 + 状态 + 建行时刻」)。每次写多一个索引项,换一个精确到秒的读数,不值;时间打头的段还会新造一个写入末尾。
2. **把指标的筛选条件塞进里层带 `LIMIT` 的查询。** 行少的那条流要翻过别的流的全部行才凑得满,又回到没有上界。
3. **另存一行计数,增减时改它。** 全服一行,就是第 5 处那种热点行。
4. **行情放共享的 Redis。** 多一份要对一致性负责的副本。每个副本各读一次已经够少:库上每秒的读 = 副本数 × 正在被看的物品数 ÷ 2。
5. **热门流派那一行拆成多片计数。** 加是摊开了,但代表战报要跨片比高低,第一次出现、战报正文的引用数更难做对,读前五名还得先合并。
6. **流派计数挪到事务外面做,或者攒在副本内存里定时刷。** 崩一次丢一批,重放又会重算。
7. **换季超时就把期限调大。** 人数翻一倍又超时,而且调大的这段时间排位都关着。
8. **在途合同加一列「是否在途」的布尔标记。** 状态本身就在表里,再存一份要多一条「两处一致」的约束;按 `(当事人, 状态)` 建索引就够。
9. **帮会的区清单缓存起来。** 过期一次还是要读一遍全表;没过期时新开的区又不在里面。
10. **用一条递归查询把区跳完。** 省掉几百次往返,但没有核实过它在 TiDB 上的执行计划。
11. **只摘它自己那一组的榜。** 撤销合服以后,条目可能留在原先合进去的那个区的榜上,没有人再摘它。
12. **等数据库自己会跳着读。** TiDB 主干 2026 年 11 月才合入一个开关(pingcap/tidb#73436),现用版本有没有没有核实,不指望它。

**这次用到、以后可以照搬的做法。**

- **全服共享的汇总行:事务里只留增量,后台成批合并。** 增量放在本来就要写的那一行上(这里是待了结行),不另加热点;合并由负责的那个副本做,先锁一行真实存在的行,防止归属换手时两个副本同时合并。
- **所有人读到的都一样的热门读:每个副本一份短缓存,合并同时到的回源。** 回源不跟着发起者取消,失败不缓存,键数封顶(物品号来自客户端请求,不封顶会被刷爆内存)。
- **停止进入,再等在途的了结:一组真实的闸行,加一张「还没了结」的小表。** 进入的一方锁自己那一条闸、登记一行;停止的一方改全部闸条,等得到所有还没提交的进入;之后只要看小表空不空,读量只随在途数,不随历史。
- **人很多的排名:先成批算出一个能直接排序的键写进索引,再顺着索引发。** 不用把整季读进内存。赛季进行中这个键恒为 0,打一局不碰这条索引。
- **长收尾挪到重新开放之后。** 先开新季,再给旧季排名次、发荣誉。玩家看到的停机只剩「等在途的局打完」。
- **没有部分索引时,用「非目标行恒为 0」的列顶替**(前面参考价那一列)在这里又用了一次:挂单、寄售建单时没有买家,拿建单时刻直接建索引,全服的新单都写在「买家 0」那一段的末尾;历史时刻在没有当事人时写 0,它们就按打散的合同号散开。

#### 锁不存在的行等于没锁(2026-12-22)

**状态**:代码和单测写完,在工作区,**没编译、没运行**;锁的行为是按 TiDB 源码和官方文档写的,没有在真 TiDB 上测过,真库用例见下。

**问题。** 本仓的权威库连接都是读已提交(`authoritysql` 建池时设定并核对,各服务的写事务也都显式写着;只有组队、邮箱列表、榜单读几处显式要可重复读)。TiDB 在读已提交下,`SELECT … FOR UPDATE` 按主键点查一行,**行不存在时不锁这个键**。源码在 `pkg/executor/point_get.go` 的 `getAndLock`,注释写的是 "Only Lock the existing keys in RC isolation.",批量点查(`batch_point_get.go`)一样;可重复读下才锁。TiDB 也没有 MySQL 那种间隙锁([官方文档](https://docs.pingcap.com/tidb/stable/pessimistic-transaction))。

所以下面这种写法看着严密,其实两笔事务谁也没挡住谁:

```
BEGIN
SELECT … WHERE 主键 = ? FOR UPDATE   -- 查不到,什么都没锁
(按「没有」往下判断)
INSERT …                             -- 两边都走到这里
COMMIT
```

- 后面的插入带 `ON DUPLICATE KEY UPDATE`:后提交的把先提交的整行盖掉,两边都以为自己成功了。
- 后面的插入不在同一个主键上(比如各自插一张新的战书):两张都进去了,「同时只能有一张」就破了。
- 拿一行根本不存在的行当闸:谁都拿得到这把锁,闸等于没有。

它编译能过,单机测试也能过,要两笔事务恰好同时到才写坏数据,而且写坏了没有报错。

**三种可靠的写法。**

1. **先让行真的在,再锁。** `lockRowTx`(`go/match/internal/authority/row_lock.go`):先 `FOR UPDATE` 查,查不到就 `INSERT … ON DUPLICATE KEY UPDATE 主键列=主键列` 插一行空的,再 `FOR UPDATE` 查一遍。适合拿一行当闸、当计数器。
2. **先锁一行一定存在的、粒度正好的行。** 一个玩家的写入锁他的角色护栏行,一个帮的锁帮会行,一个信箱的锁邮箱行。能用现成的行就不要另建锁表。读已提交下每条语句取新的快照,拿到锁之后再普通读,看得到上一个持锁的人提交的内容。
3. **只插不改,撞了主键整笔重来。** 缺行时只写普通 `INSERT`,后到的撞 1062,回滚后从头再走一遍,这次就查得到先到的那一行,按它来判。适合「第一次写入决定归属」这种不能覆盖的。

**处理的十一处。**

| # | 哪里 | 原来会出什么事 | 现在靠什么排队 |
|---|---|---|---|
| 1 | 玩家第一次定归属(`owner_record`,`BeginTransition`) | 两个副本同时给同一个玩家定归属,都成功,后写的盖掉先写的:同一个代次两个主人。先写的已经放行进场,后写的又当成第一次、不带屏障直接放行,就是两个节点同时写一份存档 | 写法 3。`TestStore_FirstTransitionRaceHasOneWinner` |
| 2 | 场景实例第一次登记租约(`owner_instance_lease`) | 旧实例晚到的一次登记,把新实例的代次盖回去 | 写法 3。`TestStore_FirstLeaseRaceKeepsTheNewerInstance` |
| 3 | 帮会宣战(`IssueFeud`) | 查「有没有在打的约战」只是普通读,同一个帮能同时挂两场 | 写法 2:先按帮会号升序锁两帮的帮会行。`TestIssueFeud_TwoChallengesAtOnceLeaveOne` |
| 4 | 生死状:下战书、转交队长 | 同一个目标同时挂着两张待应答的战书;连点几下绕过冷却和每日次数 | 写法 2:先按玩家号升序锁双方队长的角色护栏行,缺行先从目录补上。`TestJianghuTiDBTargetCaptainHoldsOnePendingInvite`。(2026-12-25 改。原来是写法 1,锁当日计数行,要给对方插一行空的;他注销清完以后还会又插出来,所以换掉,见[账号注销](./account-deletion.md) §6.2「迟到的战果(续)」) |
| 5 | 江湖恩怨录的对手聚合行 | 同一对新宿敌的头两局同时结算,少记一场 | 写法 1 |
| 6 | 锦标赛的配对闸、观赛闸 | 闸行原来有意不落库、「只承载锁」。切淘汰赛、结算开工和正在提交的配对、助威、预测之间没有互斥;同一个人同时来两次首次预测,场数多记一次 | 写法 1:闸行第一次用到时插上,之后不删。`TestTournamentTiDBGatesReallyExclude` |
| 7 | 锦标赛应邀入队 | 同一个人同时应两队的邀请,查「我在不在队里」没锁住,两边各持一队、再互等对方手里那张邀请,死锁 | 写法 2:先锁本人的角色护栏行。`TestTournamentTiDBAcceptingTwoInvitesAtOnceJoinsOneSquad` |
| 8 | 排位停招与正在提交的成局 | 停招先翻赛季状态,再数还有没有在打的局;正在提交的成局这时还看不见,停招之后又冒出旧季的局 | 新的排位成局闸:256 条真实的行,成局锁自己那一条,停招改全部。`TestRankedTiDBStopAdmissionWaitsForBattlesBeingFormed` |
| 9 | 名局里第一次出现的流派 | 汇总行还不存在,两个副本都当成第一次,后写的盖掉先写的 | 写法 2:合并之前先锁最新的赛季行 |
| 10 | 卖家信用 | 「普通读 → 内存里改 → 整行写回」,没有事务。同时来的成交、评价、违约互相覆盖,连查看信用都会写库 | 写法 2:一次改动一笔事务,先锁卖家(评价还锁买家)的角色护栏行。见[聚宝斋](./jubaozhai-market.md) §15.12。`TestTiDBSellerCreditConcurrentChangesAllCount` |
| 11 | 登录写第三方登录标识,与账号删除收尾 | 账号行删完之后,慢一步的登录又把 open_id 写回来,再没有人清它 | 写法 2:要写时先锁账号行,行不在就不写。见[账号注销](./account-deletion.md) §6.2 |

**清点。** 全仓「同一个函数里先读一张表、又往里插」的写法逐处看过。上面十一处以外的 56 处各有排队的依据(锁着哪一行、撞哪个键),逐条登记在 `tools/scripts/check_sql_read_bounds_and_row_locks.py` 的 `JUDGED_INSERTS`。脚本看不到的(读和插分在两个函数里)另外看过这些,都成立:撮合选单和角色过户在护栏行之下;灵脉行由 `EnsureZoneLeylines` 预先建好;榜单的片行还没有时先锁榜行再查一遍;收件箱的流、充值的消费人、建账号都是先插再锁;玩家存档没有写权行时直接回「不是主人」,不往下插。

聊天的每秒条数、重复发言、私聊对象数三个计数有意不排队,是近似限流:至多多放过同时在途的几条,第一道闸是 gate 的限频。写在 `go/chat/internal/authority/actor_verify.go` 文件头。

**文档里写错过的,已经就地改正**:[锦标赛复审](./smoke-only-defect-gates.md)的闸、[帮会存储](./guild-phase2/01-storage.md)的加锁规则、[收件箱](./player-inbox-service.md),都曾写「点查不存在的行也会锁住这个键」。那只在可重复读下成立。

**否决的做法。**

1. **把连接改成可重复读。** 行不存在时能锁住键了,但拿到锁之后的普通读看的还是事务开头那份快照,现有「先锁一行、再普通读」的代码全都要改成锁定读;而且只有按完整主键点查才锁得住,按条件查一批的照样没有。
2. **给每条规则加唯一键。** 说得清的才加(同一单一条评价)。「同一个目标同时只有一张待应答的」需要只对部分行生效的唯一索引,TiDB 没有。
3. **用 Redis 锁或者数据库的命名锁。** 锁和数据不在同一个事务里:连接断了锁就没了,或者锁过期时事务还没提交。
4. **另建一张锁表。** 多一张表、多一份清理。角色护栏行、帮会行都是现成的,粒度也正好。
5. **让一个副本串行处理。** 违背水平扩展,归属换手那几秒照样会有两个副本。

**代价。** 每处多一次点锁,都落在按玩家、帮会或对局打散的行上。闸行第一次用到时多一次插入。

**怎么守住。** 这几小节的规则都由 `tools/scripts/check_sql_read_bounds_and_row_locks.py` 查。它不编译、不连库,只读 `go/` 下非测试代码的文本,一共五条:

1. 没有上界的聚合读,`SELECT DISTINCT` 也算(「读量要有上界」)。
2. 同一个函数里先查再插(本小节)。
3. 一条语句锁许多行:带 `LIMIT` 或按一串键改的 `UPDATE` / `DELETE`,一次写多行的 `INSERT … ON DUPLICATE KEY UPDATE`,带 `LIMIT` 或按一串键取的 `SELECT … FOR UPDATE`(「一条语句改一批行」)。
4. 「在 A 列或在 B 列」写成一条 `OR`(「两个列的 OR 要拆开查」)。
5. 读写存储、调别的服务时把错误丢掉(「失败的读不当成没有」)。

每一处要么改,要么登记一条说得出依据的理由;「量小」「不会同时」不算理由。登记了、代码里却已经没有的也红。CI 每次提交都跑(`.github/workflows/sql-read-bounds-and-row-locks.yml`),几秒;红了怎么办写在脚本头注释里。

它查不到下面这些,靠规则和复核:按玩家等值、但这个玩家名下行数没有上界的读;要排序取前几条、却没有索引直接给出这个顺序的读;读和插分在两个函数里的;没写 `LIMIT` 也没有一串键、按二级索引改多行或锁多行的;SQL 由变量拼出来的。

**这次用到、以后可以照搬的做法。**

- **要排队,先问「锁的是哪一行,它这时一定存在吗」。** 答不上来就是没锁。
- **锁行优先用业务里本来就有的。** 玩家的护栏行、帮会行,行数随业务走,不用另外清理。能锁护栏行,就不要给那个人插一行空的来当锁:那一行也是他的个人数据,注销时要清,清完还可能又被插回来(2026-12-25 从生死状下战书改掉的)。
- **锁别人的护栏行之前,先不加锁看一眼能不能当场拒绝。** 那一行也管着他自己的全部写入,一群人为同一件事去排,他自己就动不了。拿到锁以后同样的条件要再查一次,以那次为准。普通切磋(`createChallengeOnce`)、生死状下战书(`createJianghuDuelInviteOnce`)都是这样(2026-12-25 补)。
- **两边都要锁多行时,按同一个次序。** 玩家号、帮会号升序。
- **「第一次写入」和「之后的更新」分开写。** 第一次只插不改,撞键重来;不要用 `ON DUPLICATE KEY UPDATE` 一条语句包打天下,它会把「别人已经先写了」悄悄变成覆盖。
- **走备用路径要有动静。** 换季时向 rank 核对榜首的那一步从上线起就没成功过(后台调用不带玩家会话,一律被拒),代码把错误吞掉、退回本地排序,没人知道。现在榜首直接由本库排出的名次决定,不留这条备用路径。

#### 一条语句改一批行(2026-12-22)

**状态**:代码写完,在工作区,**没编译、没运行**。加锁的先后是读 TiDB v8.5.2 源码得到的,没在真库上看过执行计划。同日复核又补了三件:关票分给全部副本,锦标赛热身不再锁战队,匹配的事务遇到死锁整笔重做一次。

**问题。** 排位换季,停招以后要把还在排队的票关掉,原来是一条 `UPDATE match_authority_ticket SET state=4 WHERE state=1 AND mode=? LIMIT 500`。停招挡不住撮合去试:它照样拿这些票组局,按玩家号升序把一局的票逐张锁住,锁完才读到赛季已经停招,整笔退掉。而那一条语句一次锁 500 张,票散在 64 个分区,锁请求按 Region 并行发出,先锁到哪一张不由我们定。两边各锁着一张等对方,数据库报死锁(1213),回滚一方:回滚的是关票,500 张白关;回滚的是成局,撮合下一轮又来撞。数据不会错,但排位要多关一阵。

**改法。** 先普通读一批玩家号,不加锁;再一张票一笔事务,按主键改:`WHERE player_id=? AND state=1 AND mode=? AND enqueued_ms<?`(`closeEndedSeasonTickets`)。一笔事务只锁一行,等不成环;别人先关掉的那张影响 0 行,不算错。每关一张看一眼这一轮还剩多少时间,不够就停,下一轮接着关。

**改成一行一笔以后,要回头算一遍一共多少行。** 一行约四次往返、5~7 毫秒(推算,没有实测),比一条语句改一批慢得多。2,000 万在线换季时约有 9 万张票,一个副本挨个关要 9 分钟左右。行数随在线人数涨的,就按片分给全部副本,加副本就更快;关票就是这样做的,数字、漏洞和否决的做法见[排位赛设计](./ranked-play-production-architecture.md) §2.5。

**一般规则:别人也会锁的行,一条语句只改(只锁)一行。** 要处理一批,三选一:

1. **普通读出一批主键,一行一笔事务地改。** 各行互不相干时用:关票、清理。行数随在线人数涨的,再按片分给全部副本。
2. **一个事务里按主键升序,逐行点锁再改。** 几行必须一起成功时用:离帮时提前截止他未决的捐献。
3. **只是要看一眼的,不加锁。** 自己不改这些行、手里锁着的别的行已经足够裁决时用:热身配对读两支战队(见下)。

下面四种,一条语句处理一批没有问题,还省往返:

- 没有别人逐行锁这批行:只插不改的流水、已经终结的单据。
- 别人要动这批行,得先拿到自己已经握着的那一行:赛季行、帮会行、邮箱行、角色护栏行。
- 这批行在同一笔事务里前面已经锁住了。
- 撞得上但很少,输的一方由代码整笔重做。

**按主键改一行,不用先点锁。** 仓库里的注释写错过这一点,这次查清楚了:

- TiDB 的悲观事务里,单表 `UPDATE` / `DELETE` 分两次加锁:读到行时锁行键,语句末尾再锁这一行的唯一键(没改到的也锁,`tidb_lock_unchanged_keys` 默认打开)。源码:`buildUpdate` 和 `buildDelete` 都先加一个 `SelectLock`([`logical_plan_builder.go`](https://github.com/pingcap/tidb/blob/v8.5.2/pkg/planner/core/logical_plan_builder.go) 5500、5908 行),按完整主键等值查时它并进点查(`optimizer.go` 的 `eliminateUnionScanAndLock`);剩下的键在 `handlePessimisticDML` 最后锁([`adapter.go`](https://github.com/pingcap/tidb/blob/v8.5.2/pkg/executor/adapter.go) 1091~1109 行)。「先点锁再改」也是先行键、后唯一键。**两种写法同一个顺序,不会各持一半。**
- 写连接池从 2026-10-27 起把事务外的单条写也包成悲观事务(`go/shared/authoritysql/driver.go` 的 `execLocked`),所以事务外的单条 `UPDATE` 同样如此。[死锁事故文档](../ops/incident-friend-lock-order-deadlock-2026-09-21.md) §9.7 实测到的那种「乐观的自动提交和点锁互等约 3 秒、数据库检测不到」,走这个连接池的服务里不会再有。
- 所以资产指令的领取和归还租约、收件箱的提醒簿记、邮件与排行榜奖励与 GM 回收的领取,都保持一条语句。已经写成「先点锁再改」的也不改回去:顺序写在自己的语句里,不依赖 TiDB 怎么安排计划,还分得清「行没了」和「条件没对上」。

**走过的弯路。** 复核时看到「没改到的唯一键也会锁」,一度以为带条件的单行 `UPDATE` 在语句末尾才把行键和唯一键一起锁,给五个库的 11 处领取定了「先点锁再改」的修法。动手之前回头核对事故文档里实测过的执行计划(`Update → SelectLock → …`)和源码,才发现行键在读的时候就锁了。那 11 处没有问题,代码没动,只改正了写错前提的注释(帮会、交易两个库)。**锁的先后要看执行计划和源码,不能只看最后锁了哪些键。**

**锁定读一批也一样:锦标赛的热身(同日复核)。** `SELECT … FOR UPDATE` 带 `LIMIT` 或按一串键取的,锁同样是一次发出去的。第一遍清点只看了 `UPDATE` / `DELETE`,漏了它们;补查出一处:

- 切淘汰赛、超时裁决和两个分批扫尾,都用一条语句锁一批战队,扫尾一批 500 支。
- 热身的配对和热身的结果逐支锁两支战队,又没有先拿赛季行。两边各锁着一支等对方就是死锁,退回去的可能是那 500 支。
- 别的要锁两支战队的事务都和成批的排开了:淘汰赛结果、局间开局先锁赛季行;海选配对先锁一条配对闸,切淘汰赛要拿到全部闸;海选结果两样都不锁,但它那一场还在打,阶段就切不走,而海选期间成批锁的只有草稿队。

改法:热身不锁战队,只读(`tournamentMatchSquadsTx`)。热身从不改战队行;退队、解散会在同一个事务里关掉本队的热身等待单,所以锁住两张等待单、复核状态和版本就够裁决了。用例 `TestTournamentWarmupDoesNotWaitForSquadLocks`:两支战队的行一直被别的事务锁着,热身照样配得成、结得了。

**漏网的死锁:整笔重做一次,而且看得见。** 加锁的先后靠约定,约定总会有漏。全仓的口径是:数据库明确说这一笔没写进去的,整笔再做一次([断线重连](./infra-reconnect-overview.md) §1.3)。匹配服务一直没有接上:撞一次死锁,玩家就收到一次失败;这个错误一路抛出去,副本还会当成「有一笔不知道写没写进去」,从此排空不了。现在:

- 匹配的写事务都从 `Store.Fenced`(`go/match/internal/authority/role_identity.go`)走。死锁(1213)、等锁超时(1205)、写冲突(9007)、提交之前断线这四种,退避约 10 毫秒整笔再做,连第一次至多两次。提交结果不明的不重做。
- 判定和循环都用共享的(`authoritysql.IsRetryableTxError`、`assetop.RetryTx`),不自己列错误号。
- 能重做的前提是从头再做一遍结果一样:外层变量只赋值、不累加;提交成功之前不把结果交出去。90 处事务体逐个核过。
- 重做会把死锁盖住,玩家和返回值都看不出来,所以按原因计数:`match_tx_rolled_back_total{cause}`。死锁正常是 0,一小时里有一次就报 `MatchTransactionDeadlock`。

**报了 `MatchTransactionDeadlock` 怎么查。**

1. 在 match 的日志里搜 `transaction was rolled back by a conflict`,`caller` 字段就是被回滚的那一笔在代码里的位置。
2. 看它依次锁哪几行,对照写在文件头的锁序(锦标赛在 `tournament_launch.go`)。
3. 找反着锁的另一笔。先看守卫登记表 `JUDGED_BATCH_LOCKS` 里动同一张表的几条:理由已经不成立的那一条,多半就是。
4. 把两边改成同一个先后,或者让一边只读不锁。不要靠加重做次数扛着:次数越多,撞上的请求越慢。

**否决的做法。**

1. **一个事务里按玩家号升序锁满 500 张再改。** 不会死锁,但几百把锁要攥半秒到一秒;会话等锁的上限是 1 秒,玩家这时取消排队会失败。
2. **保留一条语句,死锁了重试。** 撮合每一轮都在试同一批票,撞一次白做 500 张。
3. **停招以后让撮合跳过排位票。** 每一轮撮合要多读一次赛季状态,而且只挡得住下一轮,挡不住正在做的。
4. **关掉 `tidb_lock_unchanged_keys`。** 它不是原因,官方也不建议改。
5. **分批扫尾改成按战队号升序逐支锁。** 500 支要攥住半秒以上,会话等锁的上限是 1 秒,玩家这时改阵容会失败。
6. **每一批扫尾都先拿全部 256 条配对闸。** 每做一批,海选配对就要停一下。
7. **热身也先锁赛季行。** 全服的热身都排到这一行上。

**清点与守卫。** 一条语句锁许多行的写法,全仓逐处看过,真会和别人互等的只有关票、热身两处。其余各处的理由登记在 `tools/scripts/check_sql_read_bounds_and_row_locks.py` 的 `JUDGED_BATCH_LOCKS`,新写一处没登记就红。守卫认不出没写 `LIMIT`、也没有一串键的,这些另外看过,都排得上队:

| 哪里 | 靠什么 |
|---|---|
| 未成年充值核对他占着额度的意图(`go/payment/internal/data/spend.go`) | 先锁他的额度行 |
| 约战帖淘汰最旧的几张、残局数上限(匹配 `trial_challenge_card.go`、`tactical_puzzle.go`) | 先锁本人的护栏行 |
| 队伍一变,关掉排队中的整单(匹配 `team_queue.go`);数被邀请人手里的组队邀请(组队 `sql_mutate.go`) | 先锁队伍行;先锁被邀请人的护栏行 |
| 封榜前锁全部片行(`go/rank/internal/data/shards.go`) | 先锁榜行;别的事务一笔只锁一片 |
| 角色过户取全部持有者;修复工具补初始存档 | 先锁角色行;先锁闸门行 |
| 锦标赛锁全部闸条;应邀入队时关掉他手里别的邀请 | 先锁赛季行,别人一笔只锁一条;和草稿队扫尾撞得上,输的一方整笔重做 |
| 帮会活动进度清理旧一期 | 先锁帮会行 |
| 赠礼撤回锁送礼人的全部台账(`go/player_inbox/internal/inbox/gift_ledger.go`) | 撞上时整笔重做(`assetop.WithTxRetryConfig`) |

#### 事务开着的时候不再要第二条连接(2026-12-22)

**状态**:代码和单测写完,在工作区,**没编译、没运行**。

**问题。** 应答、转交一张生死状的战书,要在事务里核对:队伍里还是不是下战书时那几个人。原来这一读走的是连接池,不是手里这笔事务:事务已经占着一条连接,又去要第二条。平时没事;一大批人同时应战时,池里的连接全被「开了事务、还在等第二条」的请求占着,谁都等不到,谁也不提交,一直挂到超时。这不是数据库里的死锁,数据库看不见,也不会挑一方回滚。

同一处还有两个错:读失败当成「没有队伍」,于是库抖一下,战书就按「队伍变了」作废;队伍的载荷解不开也不报错。

**规则。**

1. 事务里要读的,从这笔事务读。把事务交给回调时,只给它走本事务的读函数。
2. 要调别的服务、读别的库的,放在开事务之前;拿到锁以后,会变的部分再核一遍。
3. 「读不到」和「没有」分开回。读不到就整笔回滚、回「服务忙」,什么都不改。

**改法。** `MutateJianghuDuelInvite` 交给回调的是 `JianghuInviteTx`(`go/match/internal/authority/jianghu_duel.go`),里面只有两个读:目标手上有没有别的战书,一名队长现在的队伍。两个都走本事务;队伍一条语句读完,解不开就报错。

**清点。** 全仓扫过「事务开着又直接用连接池」的写法,只有这一处。`go/data_service/internal/store/create_residual_sql.go` 的 `withGatesHeld` 是有意的:在一笔事务里锁住闸门行,再用别的连接写。它只在人工执行的修复工具里,一次修一个角色,每片的池也按至少两条连接配好了。

绕了一层的写法也查过:事务里调一个函数,那个函数自己又去用连接池;或者把回调交给已经开了事务的函数。`go/` 下全部服务和共享包,按函数调用关系列出候选,再逐条读源码,没有新的。这一遍用的是一次性脚本,只认函数名,同名就误报,所以没有留作守卫。

**怎么守住。** 没有做成静态检查:直接写出来的一处也没有;真出过事的写法是「把回调交给一个已经开了事务的函数」,只看文本认不出来。守着它的是真库用例 `TestJianghuTiDBTargetCaptainHoldsOnePendingInvite`:连接池只给两条,一条握着锁,一条跑被测的事务,再要第三条就一直等到用例超时。以后新写「事务里回调业务代码」的函数,照它加一条。读失败的两条用例是 `TestJianghuDuel_TeamReadFailureKeepsTheInvite`(不连库)和 `TestTeamTiDBDuelReadsTheWholeTeamOrFails`(真库)。

**否决的做法。**

1. **把连接池调大。** 同时来的请求再多一倍,照样占满。
2. **开事务之前先把队伍读好,事务里不再读。** 拿到锁的时候队伍可能已经变了,这一步要查的正是它。
3. **给第二次读一个短超时。** 高峰时大批请求白等一个超时再失败,问题还在。

#### 按人读历史表,只读没终结的(2026-12-22)

**状态**:代码和单测写完,在工作区,**没编译、没运行**。帮会、匹配、流水三个 proto 的索引和字段改了,要先跑协议生成;这三个库的旧库删掉重建。

**起因。** 「读量要有上界」第 4 条说按玩家的读不能随他的历史涨。守卫查不到这一类:条件里有玩家号,只看文本就像有上界。所以又把匹配、帮会、交易、邮件、好友、流水库里「按一个人、一个帮、一支队取行」的读过了一遍。

**规则。**

1. 问「他现在有没有在办的事」,只读没终结的行。索引是(人, 状态),条件把终结的状态排除掉。
2. 判终结只看投影行自己的状态,不再连着原件核一遍。前提是投影和原件每次都在同一个事务里改。
3. 没见过的状态、空值一律当没终结。宁可多拦一次,也不放两件互斥的事同时进行。
4. 要「最近几条」「最高几名」,索引要直接给出这个次序。排序用的数是算出来的,就存成一列,写行的时候一起算好。
5. 只关心一段时间的(冷却、递减),条件里带上这段时间的起点。
6. 按周累计、往周没有人看的计数,一个对象只留一行,换周时重置。
7. 主键也以这个人打头、也给得出要的次序的,语句里用 `FORCE INDEX` 钉住带状态的那条索引(2026-12-24 补)。主键不用回表,带 `LIMIT` 时优化器按「翻几行就能凑够」估,可能选它(按代价模型推的,没有实测);平时一条没终结的都没有,选了主键就要把历史翻到底。全仓按表的主键和索引对过一遍,有这个形状、又没被索引完全覆盖的只有收件箱条目表。

**处理的几处。**

| # | 读的是什么 | 原来 | 现在 |
|---|---|---|---|
| 1 | 「这名玩家还有没有没结束的整队开战、历练开局」,五处:匹配的入场护栏和历练占用,帮会的建房和同意邀请,两个服务删角前的在途检查 | 成员行连着整队行(历练是开局原件)一起核。索引只用得上玩家号,每次都把他保留期里打过的逐条读出来 | 只看成员行自己的状态:`openTeamLaunchRoleSQL`(5 才算关单)、`openTrialLaunchRoleSQL`(2 才算终结)。平时一行都读不到 |
| 2 | 帮战战况总览,打开一次有六条读:宿敌帮、近期战报、没结束的战书、上一场约战、发战书冷却、连胜榜 | 前四条按「本帮在 A 列或 B 列」写成一条 `OR`,战报还要连同正文一起排序;宿敌一对帮会一周一行;冷却翻本帮历来发过的全部战书;连胜榜把本区有过帮战状态的人全读一遍再排 | `OR` 拆成两边各查一次(见下一小节);宿敌一对帮会一行,换周重置;冷却只看冷却窗里发出的;连胜榜加索引 `(zone_id, streak_count, updated_ms)` |
| 3 | 论剑大厅的宿敌榜 | 按「胜 + 负」现算现排,把他这一季碰到过的对手全读一遍 | 存一列 `decided_battles`,索引 `(season_id, player_id, decided_battles, updated_ms)` 直接给出次序 |
| 4 | 回档、客服查一名玩家最近几份存档快照(`player_snapshot`) | 索引只有 `player_id`:把他保留期里的快照全读出来再排,每行带一份整档。满养成的角色一次约 20 MiB(估的) | 索引改成 `(player_id, source, created_at)`,只读要的那几行 |
| 5 | 收件箱拉取(`player_inbox`,2026-12-24 补) | 每次落地、每次提醒都按主键从头扫,再过滤「未终结」。终态行是永久收据、不删,每局结算又都记一条,打得越多进场越慢 | 索引加宽成 `(shard, player_id, state, domain, seq)` 并在语句里钉住,只读没终结的,次序由索引直接给出。见[收件箱](./player-inbox-service.md) §4.2 |

**为什么成员行自己的状态就够。** 全仓写 `team_launch_role`、`guild_trial_launch_role` 状态的语句逐条看过,每一条都和整队行、开局原件在同一个事务里。所以不会有「成员行已经关了、整队还没关」的中间样子。原来连着核,是为了防「成员行在、整队行不在」;清理时两张表同一个事务删,留不下孤行。就算留下一行,它自己的状态还是没终结,照样拦住。

**漏洞分析。**

| 可能出的错 | 会怎样 | 靠什么挡 |
|---|---|---|
| 以后有人改了整队行、忘了改成员行 | 这名玩家一直被当成占用,进不了场。只会多拦,不会错放 | 用例 `TestEntryTiDBOnlyAClosedLaunchRoleOrAnEndedLeaseFreesThePlayer`、`TestPendingTiDBOnlyTheMembersOwnLaunchRoleBlocks` |
| 跨周那一刻,上一周的结算提交得晚 | 把新一周的宿敌计数盖回去 | 更新语句先比周:更旧的一周整笔不算。`week_key` 最后赋值,前面几列按它的旧值判。`TestRivalry_OneRowPerPairStartsOverEachWeek` |
| `decided_battles` 和胜、负对不上 | 宿敌榜次序错 | 三列由同一条语句写,数由同一处算。`TestRankedTiDBTopRivalsByDecidedBattles` |

**看过、不用改的。** 每一处都说得出上界:

| 哪里 | 为什么不改 |
|---|---|
| 交易:在售挂单数、在途合同数、在办求购单 | 按(人, 状态)取在办的,在办的有上限 |
| 帮会:追杀榜(`ListActiveBounties`)、解散时删对局行 | 前者只读没到期的,后者只删还在打的 |
| 匹配:在途结算判定 | 索引是 `(player_id, dispatch_state, battle_id)`,只读还没投出去的 |
| 残局通关列表、战队邀请、组队邀请、收藏 | 各有条数上限(200、20、10、100) |
| 好友关系判定、开信箱 | 点查;开信箱见「其余几张照此办理」 |
| 聚宝斋后台挂单翻页 | 只有后台写得进去,页码有上限 |

**否决的做法。**

1. **删角检查保留连表核对,只有入场用成员行。** 两套口径,迟早不一致。
2. **只加清理,靠保留期兜住上界。** 保留期里照样随他打的局数涨。
3. **宿敌榜用表达式索引。** 建表语句由 proto 生成,表达不了;也多一种要维护的写法。
4. **宿敌保留一周一行,再加索引和后台清理。** 往周没有人看,只是多一个循环。
5. **把「取前 N 却没有索引」做成守卫规则。** 能不能用上索引,要看列的次序和等值条件,只看文本误报太多。靠规则和复核。

#### 两个列的 OR 要拆开查(2026-12-22)

**状态**:同上一小节。

**规则。** 同一个对象可能在 A 列、也可能在 B 列(攻方或守方,发起方或接收方),两列各有各的索引。写成一条 `WHERE a = ? OR b = ?`,一条索引覆盖不了:数据库要么把两条索引各查一遍再合并,要么整段扫过去。选哪个由优化器定,表小的时候看不出来。所以不等它选,两边各查一次,自己合。

| 要什么 | 怎么写 | 例子 |
|---|---|---|
| 列出来、取最近几条 | 两条 `SELECT` 各带排序和 `LIMIT`,各用一对括号包住,用 `UNION ALL` 接起来,外面再排一次、再取前 n。每边最多读 n 行 | 近期战报 `ListRecentBattles`、上一场约战 `GetLastFinishedFeud`、生死状战书列表 |
| 查到之后要锁住 | 逐边查,各自 `FOR UPDATE` | 问道赛按队找对局 `lockSquadTournamentMatchTx` |
| 两个对象互为 A、B | 两边都写成完整的一对:`a=x AND b=y` 一条,`a=y AND b=x` 一条 | 约战是否进行中 `GetActiveFeudBetween`、两队交过几次手 `tournamentSquadsMayPairTx` |

- **两边都要有索引。** 这次补的:问道赛对局 `(season_id, squad_a_id, squad_b_id)`、`(season_id, squad_b_id, squad_a_id)`,宿敌 `(guild_id_low, week_key)`、`(guild_id_high, week_key)`,战书 `(issuer_guild_id, status, created_at_ms)`、`(target_guild_id, status, created_at_ms)`。
- **用 `UNION ALL`,不去重。** 一行不会两边都出现:自己不能和自己打,入口都拦了。
- **2026-12-24 改正:这种写法当时根本发不出去。** 语句以左括号开头,业务连接池的校验不认,整句拒掉,按这一小节写的十条全都没有成功过。现在校验认得它,并且有守卫把全仓写死的语句逐条过一遍校验([冒烟门禁](./smoke-only-defect-gates.md)第七轮第 2 条)。
- **问道赛最要紧。** 一季可能上百万支队,五处按队找对局的语句只要有一次没合上索引,就是把整季的对局扫一遍,还带着锁。

**怎么守住。** 守卫 `tools/scripts/check_sql_read_bounds_and_row_locks.py` 的规则四。两列比的是同一种东西又写成一条 `OR` 的,没登记就红。现在登记着的理由看脚本里的 `JUDGED_EITHER_COLUMN`。

用例:`TestListRecentBattles_NewestOfBothSides`、`TestFeudReadsCoverBothSides`、`TestJianghuTiDBListsActiveInvitesFromBothSides`、`TestTournamentSquadLookupsCoverBothSides`(都是真库)。

**否决的做法。**

1. **靠优化器合并两条索引。** TiDB 从 v5.4 起默认开着索引合并([官方文档](https://docs.pingcap.com/tidb/dev/explain-index-merge/)),但「前面一段相同的等值条件,后面接 `OR`」能不能用上复合索引,文档没写。没合上的代价太大,不赌。
2. **在语句里写提示,强制合并。** MySQL 和 TiDB 的提示写法不一样。
3. **一对关系存两行,A→B、B→A 各一行。** 写多一倍,还要保证两行一致。
4. **在 `UNION` 的每一支里写 `FOR UPDATE`。** TiDB 上是不是每一支都真的锁住,没有查到说明。逐边查最多多一次往返。

#### 一笔事务里的往返次数要有上界(2026-12-22)

**状态**:代码和单测写完,在工作区,**没编译、没运行**。

**规则。** 一笔事务里「每行一次往返」的循环,行数要有上界。没有上界的,拆成一批一笔事务,或者合成一条语句。一次往返一两毫秒,几百行就过了请求的时限。整笔回滚以后,下一次还是一样多,于是永远做不完。这种问题测试里看不见,只有用得久的玩家碰得到。

| 哪里 | 原来 | 现在 |
|---|---|---|
| 聚宝斋角色过户:抹掉前任用这名角色写过的评价里的账号、地址、设备、评语 | 和结案在同一笔事务。评价条数跟着他买过多少东西走;多到一次推进的时间不够,每一轮都整笔回滚。合同结不了案,卖家拿不到钱 | 结案之前先抹,一批至多 500 行、一批一笔事务,抹完再结案。抹过的行账号是空的,下一轮自然跳过。新主人已经写的按账号认出来,不动。用例 `TestTiDBRmbRoleTransferForgetsTheFormerOwnersReviews` |
| 邮件「一键清空已读」 | 逐封读、锁、改,一封三次往返。几百封就超过请求时限:读过的越多,越清不掉 | 两条语句:一次读出至多 1,000 封,一次按主键成批改。用例 `TestTiDBClearReadMailsKeepsUnclaimedAndUnread` |

- 邮件为什么可以不逐封锁:改这个人邮件状态的都先锁他的信箱行,锁住以后普通读到的就是最新的。过期清扫不锁信箱,但它只碰过期满保留期的邮件,和这里改的不重叠,所以也不会互等。
- 帮会解散时逐条删活动进度是同一种问题,同日由另一处改掉,见[账号注销](./account-deletion.md)里活动进度旧期清理那一段。
- 其余循环都看过,按队伍人数、帮会人数、一局人数有界。

**否决的做法。** 只把时限调大:再多一倍又超时,而且时限越长,锁拿得越久。

#### 只增不减的表要有保留期(2026-12-22)

**状态**:代码和单测写完,在工作区,**没编译、没运行**。帮会 proto 的索引和字段改了,要先跑协议生成;帮会库的旧库删掉重建。

**起因。** §8.3 清点预切的时候,帮会库有十一张表记的是「没查到删除语句」。当时只用它判断要不要预切,没有往下问「那它一直涨怎么办」。历练最重:一次开局写一行大厅、一行开局原件、一行对局,每名成员一行名单,前两张一共七个整块存的载荷列。

**规则。**

1. 每张表都要答得上:一行什么时候删、谁来删。答「不删」的,写明一个对象最多几行、读会不会跟着涨。
2. 去重行的保留期要长过同一条消息能重放的时间。入口先拒收更旧的,清理比入口再晚,两头用同一个常量。
3. 一次活动留下的几张表当成一组清:一个事务,先锁总是最先锁的那一行。
4. 到期要有结果的(收尾)按到期先后做;只是删掉的(清理)不排序,读满一批就停。
5. 后台「一轮固定看几条、按主键轮着看」的扫尾,改成一列「下次该处理的时刻」,只读到期的。
6. 新的一期由谁开,往期就由谁删,不用另起后台循环。按人攒的记录同理:写新行的那笔事务,顺手删本人过期的,一次有上限。

**处理的几处。**

| 表 | 原来 | 现在 |
|---|---|---|
| 历练 `guild_trial_lobby`、`guild_trial_launch`、`guild_trial_launch_role`、`guild_trial_battle` | 不删 | 结束 101 天后,以大厅为单位整组删(`PurgeEndedTrials`,每 10 秒一轮,一轮至多 50 次) |
| 帮战对局 `guild_war_battle`、生死状入账闸门 `guild_jianghu_grudge_applied` | 不删 | 101 天后删(`PurgeSettledRows`,每分钟一轮,每张至多 200 行) |
| 每周战功 `guild_war_weekly_progress` | 一帮一周一行,不删 | 写出新一周那一行的事务,顺手删本帮往周的。首胜史记(`week_key=0`)留着 |
| 宿敌 `guild_war_rivalry` | 一对帮会一周一行,不删 | 一对帮会一行,换周重置 |
| 排位单局结算摘要 `match_ranked_battle` | 每局每人一行,只有注销才删 | 评分入账写新行时,顺手删本人 30 天前的,一次至多 20 行(`trimRankedBattlesTx`)。客户端只查刚打完的那一局,理由和体量见[容量盘点](./player-data-capacity-and-slimming-audit.md) §9.2 |

**101 天怎么来的。** 历练、帮战、生死状的结果都从 `match-results` 消费,每局一行去重。一条结果在主题里最多放 7 天,处理不了的进死信再放 90 天,这期间随时可能重放。所以 100 天以内的都还收;更旧的,消费的第一步就拒收并记一条错误日志(`ResultPastReplayWindow`,`go/guild/guild.go`)。去重行再多留一天,盖住各机器的时钟差和还没提交的事务。清理总比入口晚,就不会有一条结果过得了入口、却查不到自己的去重行。

改死信主题的保留期时,`go/guild/internal/data/settled_retention.go` 的 `ResultReplayWindow` 要一起看。各表的总量封在「每天的局数 × 101 天」。

**历练为什么整组清。** 大厅和开局原件总在同一个事务里终结,重放也先锁大厅。清理锁住大厅,再核一遍开局原件也终结了,才删名单、对局行、开局原件、大厅。大厅结束了而原件没终结,说明有人违反了这一条:报错留着给人看,不删。

**超时大厅的收尾也一起改了。** 「等人确认」「开局中」超时的大厅占着每名成员的位置,收掉之前,别人邀请他都答「正忙」。原来按大厅号轮着看,每轮两种状态各四个,没过期的也要一个个看过去:开着的房间越多,过期的那间等得越久。现在大厅带一列 `due_ms`:

- 等人确认时是确认截止,开局中是开局截止,结束后是结束时刻加 101 天。写下开局原件的那笔事务把它置 0:从此这个大厅只由开局原件的终局来关。
- 后台只读到期的,先到期的先收,一轮至多 32 个。多个副本都在跑,靠认领分工:一条按主键的条件更新,`due_ms` 还是读到的那个值才往后推 30 秒,只有一个副本改得动。处理失败的也是 30 秒以后再试,不占着队头。
- 收尾和清理共用一条索引 `(work_shard, state, due_ms)`。

**漏洞分析。**

| 可能出的错 | 会怎样 | 靠什么挡 |
|---|---|---|
| 去重行删了,更旧的结果又来一次 | 重复入账 | 入口先拒收。`TestSettlementRecordOutlivesTheReplayWindow` |
| 结果拖过 100 天才轮到 | 这一局不入账、不发奖 | 正常消费到不了这么久,主题只留 7 天。人工重放更旧的死信会看到错误日志,按人工补发处理 |
| 已经写了开局原件的大厅,被当成超时收掉 | 对局还在打,成员的位置先放了 | 写原件的事务把 `due_ms` 置 0;收之前还要在锁里核一遍没有原件 |
| 两个副本收同一间 | 重复处理 | 认领是条件更新。`TestTiDBDueLobbyIsHandledByOneReplica` |
| 清理的同时来了一次重放 | 重放读到一半,原件没了 | 两边都先锁大厅。清掉以后重放读不到原件,什么都不写。`TestTiDBEndedTrialIsPurgedAsAWholeAfterRetention` |
| 清理和正事抢时间 | 收尾变慢 | 清理排在一轮的最后,自己 5 秒期限;失败只记日志,不挡停机排空 |

**判过、不清的。**

| 表 | 为什么 |
|---|---|
| `guild_war_feud` | 一帮一天至多发一封,一行几百字节。读只碰没结束的、上一场、冷却窗里的 |
| `guild_jianghu_rival_summary` | 两帮历来的胜负,恩怨墙要显示。一对一行,打多少场都不加行 |
| `guild_trial_lobby_slot`、`guild_war_player_state`、`guild_war_leyline` | 一人一行、一座灵脉一行 |
| `guild_jianghu_grudge_record` | 每帮只留最近 20 场,写的时候就裁 |
| `trade_commerce`、`trade_listing` | 成交记录,留多久是保存期限的决定(见前面的观察项) |
| 匹配、邮件、支付、榜单、收件箱里没有删除语句的 | 逐张的理由在[容量盘点](./player-data-capacity-and-slimming-audit.md) §9.1、§9.2 |

**否决的做法。**

1. **历练只删对局行,大厅和开局原件留着。** 占地方的正是后两张。
2. **历练单独用 30 天。** 迟到的结果找不到原件,会一直报错重试,堵住整个分区。
3. **帮战对局在结算时按攻方帮会顺手删旧的。** 结算是热路径;一个帮不再打了,它的旧行就没有人删。
4. **还按大厅号轮着看,只把每轮的个数调大。** 等多久仍然跟着房间数涨。
5. **用 TiDB 的 TTL 自动删。** 历练要整组删、删之前要核原件;帮战和生死状记的是毫秒整数,TTL 要日期类型的列,MySQL 上也没有这个功能。

**这几小节用到、以后可以照搬的做法。**

- **投影行自己的终态就是证据。** 投影和原件每次同事务改,读的时候就不用连表。
- **「下次该处理的时刻」一列,加片号打头的索引,加单行条件更新认领。** 到期收尾和到期清理用同一套;已经归别的原件管的行写 0,移出队列。加副本就能分担,不用选主。
- **保留期从「消息最晚什么时候还会来」倒推。** 入口拒旧、清理更晚,一个常量管两头。
- **谁开新一期,谁删往期。**
- **一个人的数据对不对,在用到它的那一刻查,不定时扫全服。** 收件箱原来每小时抽一批玩家,核对他们的存档有没有回退;为了不压垮库,每轮的人数有上限,玩家一多就永远查不完,加副本也没用。改成玩家换归属后头一次拉取时顺手核对:一个不漏,读量跟着请求走,加副本就一起扩(2026-12-24,[收件箱](./player-inbox-service.md) §9.3)。
- **不能删的队列(只追加的表)怎么找下一批。** 每个副本在内存里记着「没有结局的最早一条」,从那里往后翻页;归谁做仍由认领的主键裁决。见[世界频道的平台补审](./rename-and-content-safety.md) §7.3。

#### 失败的读不当成没有(2026-12-24)

**状态**:代码和单测写完,在工作区,**没编译、没运行**。

**规则。** 读库、读 Redis、调别的服务,答案有三种:有、没有、没读到。没读到的时候不能按「没有」往下走。要么把错误交上去,让整个请求失败、让消息重投、让循环下一轮再来;要么在回包里明说「这一项没读到」。

**为什么要紧。** 当成「没有」,坏的是数据,而且没有报错:

- 「没有冷却」「没有保护」「不是宿敌」:该拦的放过去了,该发的少发了。
- 「没有赛季」「没有帮会」「在 0 区」:错的结论写进库里,以后不会再改。
- 面板上空着一块:玩家以为本来就没有,运维也看不到。2026-12-24 有四条语句被连接池整句拒掉,就是这样藏住的([冒烟门禁](./smoke-only-defect-gates.md)第七轮)。

**代码里的三个样子。**

| 样子 | 改法 |
|---|---|
| `x, _ := 读(ctx, …)`、`_ = 写(ctx, …)` | 接住错误,往上交 |
| `if x, err := 读(ctx, …); err == nil { … }`,出错就跳过 | 补上出错的那一支 |
| 函数没有错误返回值,在里面把错误吞掉 | 给它加上错误返回值。写成「读不到返回 0」的函数,调用它的人看不出 0 是哪一种 |

**哪些可以接着走。** 只影响好不好看、下一次自己会补上的:名字没查到显示成编号,对手人数没查到显示「?」,推送没发出去。这时也要记一条日志,并且不能把「没读到」存下来。等级是另一种写法:单独留一个「没读到」的取值(`warLevelUnread`),开战时按服务繁忙拒绝,面板上只把按钮置灰。

**先写散的,后写总的。** 一件事分几步写、又靠其中一个字段判断「做过没有」,那个字段最后写。赛季榜原来先写赛季行上的榜号,再写各来源片;后一步没写成,榜号已经有了,就再也没有人回来补。

**怎么守住。** 守卫 `tools/scripts/check_sql_read_bounds_and_row_locks.py` 的规则五,认前两个样子:第一个参数是 `ctx`、又从名字看得出是读写存储或调客户端的,错误丢掉了就红,确实不要紧的登记理由(现在 15 条)。第三个样子它认不出来,靠复核。处理过的地方逐条列在[冒烟门禁](./smoke-only-defect-gates.md)第七轮第 3 条。

**否决的做法。**

1. **接上通用的 errcheck / golangci-lint。** 它把每一处没接的返回值都报出来(关连接、写日志、`fmt` 输出),全仓上千处,红一次就没人看了。这里要抓的只是「存储和别的服务没答上来」。
2. **读失败当场再读一次。** 数据库正忙的时候,重试只会让它更忙。请求失败由玩家再点一次,消息失败由队列退避重投,都有现成的节奏。
3. **面板读不到的那一块留空,在旁边写一行「加载失败」。** 协议里每一块都要多一个标志,客户端每一块都要多一种样子,换来的是一个半真半假的面板。

#### 人人轮询的读:不按人头查,不在读里写(2026-12-24)

**状态**:同上一小节。下面的条数是数代码数出来的,没有压测。

**问题。** 有两个帮战接口是人人反复在问的:站在野外的人每 3 秒问一次「附近这些人能不能打」,开着帮战面板的人反复读总览。

| 接口 | 原来 | 现在 |
|---|---|---|
| 附近的人 `InspectFieldWarTargets`,一次 30 人 | 约 62 条语句(每条两次往返)、125 次 Redis 读 | 4 条语句、1 次 Redis 批量读、1 次问名字;有没见过的生面孔时再问一次等级 |
| 帮战总览 `GetGuildWarOverview` | 约 67 条语句,其中 3 条是写 | 约 22 条语句、6 次 Redis 批量读、各 1 次问队伍人数和等级,没有写 |

照最坏的样子算:100 万人站在野外、每人 3 秒问一次,就是每秒 33 万次请求;原来每次 124 次往返,一秒 4,100 万次数据库往返。加多少台数据库都不够,因为多出来的全是重复的问题。

**规则。**

1. **每样东西一批读齐,语句数不随名单长短变。** 先把要用到的人凑成一份名单,再一样一样读:帮会、姿态、追杀令、战斗锁、位置、等级。一样一条 `IN`,Redis 用 `clusterredis.MGetBySlot` 按槽分组批量读。
2. **读的路径上不写。** 总览原来每次都 `INSERT` 三座灵脉(已有就忽略)。插入已有的行照样要锁那一行,而那一行正是结算要锁的:看的人越多,结算越慢。现在先读,缺了才补。
3. **多一次读,只为省一次锁。** 踢馆警报多数时候这一分钟已经报过:先普通读一次,到点了才去抢着更新(`ClaimSiegeAlert`)。
4. **客户端先看自己手里有没有变。** 附近还是那些人,就不问;来了生面孔、刚点选了人,或隔满 15 秒,才问。走开的人客户端自己去掉。服务端省得再多,不如少问一次。
5. **单调的事实可以记在进程里。** 等级只升不降,「到过门槛」的人记一小时、最多 10 万个,不再去问;没到门槛的、没读到的都不记。门槛会随配表热更,所以键里带着门槛。各副本各记各的,丢了就再问一次,不用同步。

这样改完,没有新面孔时一个人 15 秒问一次,一直有新面孔时最多 3 秒一次。加 guild 副本就能分担,没有新的共享状态。

**否决的做法。**

1. **每个副本把整个答案缓存几秒。** 答案跟着提问的人走(他的帮、他能接的追杀令),命中率低;「能不能打」差几秒就是点了没反应。
2. **把帮会、免战标记放进场景的视野同步里,客户端不用问。** 最省请求,但场景服要跟着帮会服的状态变,跨服务多一条要保序的链路。现在的量用不着。
3. **客户端固定改成 15 秒问一次。** 新来的人要等十几秒才点得动。
4. **给这几批 Redis 读套一个带回调的公共函数。** 每批解析的内容不一样,省下的只是几行循环,读的人要多跳一层。

#### 没验证的

- 12-18 的改动没编译;整节没连过真 TiDB。分区建表、表属性、带 `PARTITION` 子句的各条扫描的执行计划(用到索引、`keep order:true`、Limit 下推、没有 TopN、只读自己的分区)都要在真库上看一遍,清单在 `docs/PROGRESS.md` 2026-12-18 的条目里。
- 负载数字全部是按容量模型推的,没有实测;单 Region 1k~3k 笔/s 的预算也是估的。
- 凭记忆、没查证的两条:TiKV 的 Region 按 256 MiB 分裂、PD 合并小于 54 MiB 的 Region(v8.4 起的默认值);TiDB 的哈希分区号对非负值等于 `MOD(列, 分区数)`(发号器的 ID 都小于 2^63)。后一条错了的话,只读自己分区的扫描会漏读,真库核对项里有一条专门核它。
- `deny` 之下每天 10^5 量级空 Region 是粗估。
- 12-19 的改动没编译、没运行,协议也没重新生成。另有三条读过文档和源码推出来、没在真库上看过的假设,真库核对项逐条核:
  - 分区表上「完整聚簇主键等值 + `FOR UPDATE`」仍是点查(`Point_Get`),并且只落在一个分区上。资产指令的点锁、领取、终结都靠它。
  - 交易收据确认的 `op_id > ? ORDER BY op_id LIMIT ?` 是沿聚簇主键读,不是沿二级索引;假设它在所列分区之间同样按序归并、读够就停。上表「本地索引上的 `ORDER BY … LIMIT` 跨分区按索引顺序归并」核的是二级索引。
  - 交易库等待图用例(`asset_op_point_lock_tidb_test.go`)从 `information_schema.data_lock_waits` 读锁等待,假设分区之后等待的键仍然记在主键上。
- 12-21 的改动没编译、没运行,协议也没重新生成。下面几条是推出来的,真库核对项逐条核:
  - `work_shard IN (…64 个值) AND status IN (…) AND updated_ms < ?` 被规划成这条索引上的多段范围扫描,不是全索引扫描或全表扫描;合同到期扫描的排序是在这些段的结果上取前 n。
  - 参考价的读走 `(item_config_id, currency_type, fill_settled_ms, commerce_id)`,倒序、读够就停。
  - 寄售与拍卖的浏览走 `(kind, status, commerce_id)`,不再排序。
  - 交易收据确认走新的本地索引,在所列分区之间按 `op_id` 归并、读够就停(12-19 那条假设的同一机制,换了一条索引)。
  - 一条索引项 50~100 字节、Region 256 MiB 都是估的;「每个 Region 的写入与总写入率无关」是按这两个数推的,没有实测。
  - 迁移新加的列比对只在不连库的假库上有单测;真 TiDB、真 MySQL 上 `information_schema.STATISTICS` 给出的列名与建表语句一致这一点没有实测(对不上的话是新建的库也报列不符,第一次 `-migrate` 就会看到)。
- 12-22 的改动没编译、没运行,协议也没重新生成。真库核对项逐条核:
  - 支付的到点扫描 `work_shard IN (…) AND 状态 = ? AND 到点时刻 <= ? ORDER BY work_shard, 状态, 到点时刻 LIMIT ?` 沿索引顺序读、读够就停,执行计划里没有排序(TopN)。
  - 开信箱的四段候选各走自己的索引,取邮件行是按主键逐个取(`INL_JOIN(m)` 生效),没有扫整张 `mail_message` 或名单表。
  - `INL_JOIN` 是 TiDB 的提示,MySQL 不认,只报一条警告后忽略;这一点是按文档说的,没在 MySQL 上跑过。
  - `owner_transition_log` 的 TTL 属性写法照聊天表(列名没有反引号,`dbmove` 的真库用例里有同样的写法),没单独建过这张表。
- 12-22「读量要有上界」「锁不存在的行等于没锁」两小节的改动没编译、没运行。匹配的协议已经生成过;交易的当天又改过([聚宝斋](./jubaozhai-market.md) §15.13),连同 `common/base` 下的 `message.proto`、`session.proto` 要再生成一次。真库核对项逐条核:
  - 读已提交下 `FOR UPDATE` 点查不存在的行不锁这个键。这是按源码和文档写的;`TestTournamentTiDBGatesReallyExclude`、`TestJianghuTiDBTargetCaptainHoldsOnePendingInvite`、`TestIssueFeud_TwoChallengesAtOnceLeaveOne` 在真库上跑绿,只说明新写法挡得住,不单独证明旧写法挡不住。
  - 封顶的聚合读,里层 `ORDER BY … LIMIT n` 沿索引顺序读、读够就停,执行计划里没有排序(TopN):资产指令的最老未决、匹配三类积压、盘口深度两侧。前两张是分区表,还要看各分区之间按序归并。
  - 换季收尾按 `(season_id, standing_key, player_id)`、流派按主键两列翻页,条件里的 `OR` 不会让它退成从头扫。
  - 「我的交易」两侧各走 `(当事人, 历史时刻, commerce_id)`,过户前的在途检查两侧各走 `(当事人, 状态)`。
- 12-22「一条语句改一批行」的改动没编译、没运行。真库核对项:开悲观事务后 `EXPLAIN` 资产指令的领取语句(完整主键等值,另带状态和租约条件),计划应是 `Selection` 下面一个带 `lock` 的 `Point_Get`,只落在一个分区上。看到的不是这样,「按主键改一行,不用先点锁」这一条就要重判。
- 12-22 同日复核又改的几处没编译、没运行。真库核对项:
  - `OccupiedPools` 里层的 `LIMIT` 下推到每个分区、读够就停。票表是分区表,存储那一侧可能多读几个分区,但读的行数不能随排队人数涨:排 10 万张票,看 `EXPLAIN ANALYZE`。
  - `guildZones` 的每一跳走 `idx_guild_0`,只读一行。
  - 战队行被别的事务锁着时,热身的配对和结果不等它(`TestTournamentWarmupDoesNotWaitForSquadLocks`)。
  - 两局相反的认领、锦标赛分批扫尾跑完,`match_tx_rolled_back_total{cause="1213"}` 一次都没涨(`role_identity_native_test.go`、`tournament_scale_test.go` 里断言了)。
  - 连接池只有两条时,应答战书不挂住(`TestJianghuTiDBTargetCaptainHoldsOnePendingInvite`)。
- 12-22 「按人读历史表」「两个列的 OR」「往返次数」「保留期」四小节的改动没编译、没运行。真库核对项:
  - 下面每一条的执行计划里都没有全表扫描、全索引扫描:占用判定五处、战况总览六条、生死状战书列表、论剑宿敌榜、问道赛按队找对局、快照按人读。
  - `UNION ALL` 的每一支沿自己的索引倒序读、读够 `LIMIT` 就停;只有外面那一层在至多 2n 行上排序。
  - 历练超时大厅的扫描走 `(work_shard, state, due_ms)`,只读到期的行,排序也只在这些行上。历练清理、帮战对局行、生死状入账闸门的清理都不排序,读满一批就停。
  - 聊天补审翻页走 `(accepted_ms, sender_player_id)`,后面两条按一串主键取的是批量点查。
  - `ON DUPLICATE KEY UPDATE` 从左到右赋值,后面的表达式读到前面改过的值。宿敌换周靠它:`week_key` 写在最后。
- 12-22 几小节里的吞吐数字(流派一行每秒 30~50 局、合并一批 200 局约 50 毫秒、收尾一批 500 人约 0.1~0.15 秒)都是按每次往返约 1~2 毫秒推的,没有实测。

## 9. 多地域

每个地域一整套:目录、业务库、存档库、Redis、Kafka、两套 etcd。集群不跨洋,30 毫秒限制不适用。

- **ID**:每个地域配不同的 `IdSegment.Issuer.Region`(部署参数 `-Region`,生产和 staging 用 1~63,0 只给 dev、test,上线后不能改)。2026-11-05 起地域码由全局号源登记处把关(部署参数 `-IdRegistryEtcd`,[总体方案](./player-data-tidb-scaling-plan.md) §6.3):一个码只绑一对本地 etcd、一生只认领一次,重复部署、克隆快照、复用退役码在发号前被拒绝。登记处是全世界共用的一套小 etcd,这是「每个地域一整套」唯一的例外:跨环境的唯一性只能靠共用的仲裁者。它只在预留新块时访问,不可达时各地域手里的块照常发完。
- **账号**:每个地域一份角色列表,和现在一个账号多区多角色同一个模型。**不做全局账号目录**:它要跨地域强一致写,只为了「提示你在别的地域有角色」,不值。客户端的地域列表由网关配置给出。
- **名字**:按地域唯一。公会、好友、聊天不跨地域。
- **同地域**所有 zone 互打不变。
- **跨地域对战**:没有确定玩法之前不写。要做时走独立战场单元:带战斗快照进去,结果经各自地域的收件箱幂等落地,不跨地域写存档。

## 10. 四项决定(2026-10-31 定)

| 项 | 决定 |
|---|---|
| 第二套 etcd | **强规定**,写进 AGENTS §7。配置比地址,运行期比 etcd 集群号,`AllowAutoSeed` 只在 `Mode=dev/test` 生效 |
| ID 低 63 位 | 保持。类型仍是 64 位 |
| mysql 档 3 个 Kafka broker | 保持,不放开 RF3 门禁 |
| go/db 选库 | 见 §7。物理位置由闸门在同一事务里拦住 |

## 11. 落码批次

每批由 Gemini 验证,没有运行证据前都写「未编译」。

| 批 | 内容 | 状态 |
|---|---|---|
| F1 | `shared/rolefence`、proto、data_service 协调者、`fence_version`、删跨库守卫 | 已写完,未编译,待 Gemini 验证。过渡状态见下 |
| F2 | guild、match 接护栏,§4 占用仲裁 | 已写完,未编译,待 Gemini 验证。过渡状态见下 |
| F3 | trade、mail、friend、player_inbox 接护栏,chat 改 RPC | 已写完,未编译,待 Gemini 验证。过渡状态见下 |
| D1 | 目录分片 §5,存档分步 §6,go/db 选库 §7,流水库 §1 | 已写完,未编译,待 Gemini 验证。部署渲染归 K1,见下 |
| G1 | 闸门每库一份 §2,工具链 | 已写完,未编译,待 Gemini 验证。过渡状态见下 |
| M1 | `shared/dbplacement`、连接层按映射拨号、`tools/dbmove`、手册 §8 | 已写完,未编译,待 Gemini 验证。部署渲染(`DbPlacement` 段、`MMORPG_DB_PLACEMENT`)归 K1 |
| K1 | 部署:配置渲染、密钥、`-Region`、契约测试、跨库契约测试 §1 | 已写完,未编译,待 Gemini 验证。闸门冻结时长的指标和告警由 FX3 补上 |
| FX1 | 一轮独立评审的修复:准备令牌和最终冻结分开、试探、准备时限、确定性结局不打成 HOLD、Cancel 不依赖存档库、占用多占、单库回档手册 | 已写完,未编译,待 Gemini 验证 |
| FX2 | 一轮独立评审的修复:判陈旧先读 listing 后读真相,过户第 3 步失败回 `Unavailable`,写 ref 的两个窗口,建角确定失败 `ErrNotCommitted`,`claim_seq`,展示读跳过坏落点,排空证明按状态码判 | 已写完,未编译,待 Gemini 验证 |
| FX3 | 一轮独立评审的修复:复制流身份、目标账号锁定、REGISTER 不绑 epoch、`IsWriterFrozen` 和后台循环不打 HOLD、账号授权和目标集群预检、`admission_recover` 守闸门、启动路径扛冻结、`writer_frozen_seconds`、audit 复用目标位置、翻转标记、默认集群持久化、admin 连接串核对 | 已写完,未编译,待 Gemini 验证。serverbase 的排空判定不在这批 |
| R1 | 评审,文档,验证清单 | 已完成。三路评审 26 条全部修复,排空判定的最后一处(闸门冻结确定没写不 Hold、`ResourceExhausted`)在主会话改完。修复本身没有再评审 |
| B1 | `data_service` 按逻辑库建连熔断(`shared/authoritysql.WithConnectGate`)、关服务端与 14 个调用方 zrpc 按方法熔断(`shared/dsclient.Conf`),防止单分片失联连坐健康库([设计稿](./data-service-breaker-per-logical-db.md)) | 已写完,未编译,待 Gemini 验证 |
| S1 | `data_service` 启动期故障隔离:目录各片与流水库按需核对,一个集群连不上时照样启动、服务健康库;批 2 写者注册跳过连不上的库,data_service、go/db 接受写资格子集,缺的库关着、Pod 不就绪;第二轮:关着的池后台每 15 秒重核并计入就绪,缺目录片写资格时以 78 退出、由 reaper 重建([设计稿](./data-service-startup-isolation.md)) | 三部分都已写完,未编译,待 Gemini 验证;目录第 0 片的启动硬依赖由 [合服映射的 etcd 副本](./merged-zone-etcd-copy.md) 去掉(2026-11-27,未编译) |

G1 落地后、F1~D1 落地前的过渡状态(D1 已写完,这段结束):闸门已按库拆开,但跨库 SQL 还在。data_service 的建角初始行和判死还在目录事务里写存档库,这些写只受目录库闸门保护,不受落点库闸门保护;go/db 选库还跨库读 `player_route`,库名来自配置 `Placement.RouteSchema`。这些都要求全部库还在一个集群,所以 F1~D1 落地之前不能真的搬库。

F1 落地后、F2、F3 落地前的过渡状态:协调者已经两阶段,挂起判据已从目录删掉,参与者还没注册 `RoleFenceParticipant`。调它们回 `Unimplemented`,算不可达,所以 `Begin`、`Remove` 回 `ErrUnavailable`,fail-closed。各服务的提交点还锁 `account_role`,不看副本。这个中间状态不能部署。部署配置(`RoleFence.Participants`、`MMORPG_ROLE_FENCE_SECRET_*`)和 `k8s_deploy.ps1` 里还提 `ConfigureAssetContracts` 的注释归 K1。

F3 落地后的过渡状态:trade、mail、friend、player_inbox 的提交点已锁本库 `role_fence`,也注册了 `RoleFenceParticipant`;chat 读 `GetRoleFenceState`。`placement.CheckRoleRoute`、`CheckRoleRouteContract` 已删。`LockRoleRoutes` 已随 D1 删除。go 代码已不再读 `AccountRoleSchema`。

F2 落地后的过渡状态:guild、match 的提交点已锁本库 `role_fence`,注册了 `RoleFenceParticipant`,服务之间不再有跨库 SQL。`AccountRoleSchema`、`MatchAuthoritySchema`、`GuildTrialSchema` 已从两边配置删除。

K1 落地前这些服务起不来,这是有意的,缺依赖不能跑。K1 要补:

- 密钥:`MMORPG_ROLE_FENCE_SECRET_{TRADE,MAIL,FRIEND,PLAYER_INBOX,CHAT,GUILD,MATCH}`,缺了拒启。除 chat 都是参与者,还要 `MMORPG_ROLE_FENCE_SECRET_COORDINATOR`。
- `MMORPG_MATCH_INTERNAL_SECRET_GUILD` 不再只给取消用:开局、占用、读终局都验它,guild 和 match 两边都要配,配了 `MatchRpc` 没配它 guild 拒启。
- 脚本还认 F2 删掉的键:`k8s_deploy.ps1` 按键读 `MatchAuthoritySchema`,读不到会抛错;`go_services.ps1`、`lib/sql_boot_catalog_local.ps1`、`prepare_docker_debug.py` 及其用例同类。`sql_boot_catalog_local.ps1` 给 guild 的 `mmorpg_match` 跨库授权要删。
- 配置渲染:mail 的 `GuildRpc`,chat 的 `DataServiceRpc`。mail 把 `GuildRpc` 配成 `NonBlock`,guild 没起时邮件照常启动。
- 脚本和用例还认 `AccountRoleSchema`。多渲染一个键 go-zero 会忽略,但 `tools/scripts/go_services.ps1` 的 `Get-LocalChatAuthoritySettings` 按键读 `go/chat/etc/chat.yaml`,读不到会抛错,本地起 chat 要等它改。同类的还有 `k8s_deploy.ps1`、`prepare_docker_debug.py`、`lib/sql_boot_catalog_local.ps1`,以及 `tools/scripts/tests` 下七个用例。`chat_authority_deploy.tests.ps1` 里的授权断言已随 `chat_runtime_role.sql` 改好,渲染断言还没改。

D1 落地后 K1 还要补:

- 建库:片库 `<base>_NN`(K=1 时是 `<base>`)、`<base>_ledger`,`-migrate` 之前建好,要是空库。
- 写者启动目录:data_service 的 boot 名册 = 片库 + 流水库 + 全部 `AllowedStorageIDs`,多一份少一份都拒启。授权:新表 `account_role_ref`、`player_name_owner`、`directory_shard`;存档库写 `player_store`,读 `player_centre_database`、`user_accounts`(空路由启动判据)。
- 配置:`Directory.LogicalShards`(生产 64,开发 1)、`Directory.StoragePools`。连接总账按片算:`AccountDirectory`、`PlayerName`、`RouteStore` 的池都是每片一个,`K=64` 时要按新总账调小每片上限;`Get-MysqlConnectionLedger` 要改。
- go/db:`DataServiceRpc`,data_service 和 go/db 两边的 `MMORPG_ROLE_FENCE_SECRET_DB`。删 `k8s_deploy.ps1`、`lib/sql_boot_catalog_local.ps1` 里的 `Placement.RouteSchema` 及其 `player_route` 授权,以及 `tools/scripts/tests` 里的断言。
- 排空和 reset 脚本逐库:`maintenance_drain.ps1 render-roles` 目录有 K+1 份计划;本地 reset 清单加 `<base>_ledger` 和各片。
- 工具参数:`debug_fetch`、`debug_import`、`admission_recover` 的 `-logical-shards`,`data_consistency_check` 的 `-route-logical-shards`,`merge_zone` 的 `-route-db-dsn` 指第 0 片,`dev_tools.ps1` 的包装跟着改。
