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
- `serverbase.UnaryInterceptor`(match 用 `WriterFrozenInterceptor`)看观察位:handler 报告失败时(返回错误或带内错误码非 0)回 `Unavailable`。handler 常把存储错误翻成带内错误码,哨兵到不了拦截器,所以不靠错误链。handler 吞掉冻结错误、照常回成功时不改。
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
- `shared/rolefence.NewParticipantServer(db, pending, purge, secret)` 提供实现,服务只注入 `pending func(ctx, tx, state) (blocker string, err error)`、删角收尾的 `purge func(ctx, tx, player) error`(2026-11-19 加,见 §3.5「删角收尾清数据」)和协调者密钥。friend 注入 `rolefence.NoPending`;本库没有要清的数据的注入 `rolefence.NoPurge`;两者没注入都算装配失败,不算没有挂起 / 没有要清的。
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
| `Aborted` | 确定 | 这次请求没有结局未知的写。目录的 `ErrNotCommitted`(§5.3)、`ErrRetryLater`(下面)、入口归属预检(`roleidentity.OwnershipInterceptor`,guild / match / trade 在用,只读)这一次判不了时回它。handler 回它之前要能证明这一点 |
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
- **player_inbox**:`FailedPrecondition`(`ErrBattleSettlementOriginal`)出在 `validateBattleOriginal` 或玩家事务里,事务回滚;同局内容冲突时读到已有条目,没有写。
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
| 角色有未终结的整队开战 | guild `requireTrialEntryFree` 跨库读 `team_launch_role` | 同上 |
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
| 预切过的表(`player_store`、目录、收件箱) | 预切的同时设 `merge_option=deny`,否则 PD 一小时后把空段合回去;BR 恢复、TiCDC 都不带表属性,搬库或恢复之后重放 | 12-07 补上 go/db 的 `player_store`;队列表(审计发件箱)故意不设,见 `go/db/cmd/migrate/presplit.go` 文件头;12-11 收件箱三张改由 `player_inbox -migrate` 自动做,其余带 `PRE_SPLIT_REGIONS=4` 的表逐张定了不补(§8.5);同日这批表连同 `role_fence` 全部改成聚簇主键,建表语句不再带这个选项(§8.6) |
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

- 切点为什么按片号:这几张表的键不以打散 ID 开头,i×2^59 用不上。片号是 `mix64(player_id) % 64`,64 个值均匀,每 4 片一段正好 16 段;切点只给片号,后几列补 0。
- 流表按字面是「行会删」的表,这里仍然设了禁止合并,是按上面第 1 条的理由判的:它每个角色每个域一行,只在删角清除时删,删不空一个 Region;而它每场结算都要写,不设的话切点过一小时就没了。要改回不设,只动 `presplit.go` 里的表清单。
- 已知代价:条目表的 `idx_player_inbox_item_0 (shard, state, updated_ms)` 和流表的 `idx_player_inbox_stream_0 (shard, notify_due_ms)` 在片内按时间往后移,未终结的条目、待提醒的流各占一小段会被删掉的键。这一段只有在两次清理之间攒到一个 Region 的分裂大小才会多留下一个空 Region,按键的大小粗算要每秒几千场结算持续写才到这个量(推算,没压测)。真攒多了,`ALTER TABLE … ATTRIBUTES DEFAULT` 撤掉属性,PD 会把空段合掉,随时可做、不动数据。
- 索引名从表的 proto 选项读,不手抄:手册原来写的 `idx_player_inbox_stream_1`、`idx_player_inbox_item_1` 序号错了(proto2mysql 从 0 起编号,`proto2mysql.go` 的 `indexNameFor`),后加的 `(shard, player_id, state)` 也漏了。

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
| `friend_request` | 会删(`sweep_repo.go:364` 过期清理、`role_fence_purge.go:46`) | 主键 `(from_player_id, to_player_id)` 打散;索引首列有 `to_player_id`、状态、`request_id`(`friend_request`) | 发申请才写 | 不补(会删) |
| `friend_capacity` | 会删(`sweep_repo.go:68`、`:471`,`role_fence_purge.go:54`) | 主键 `player_id` 打散;索引首列是好友数 | 第一次用好友功能时一行 | 不补(会删) |
| `friend_block` | 会删(`block_repo.go:306`,取消拉黑) | 主键、索引首列都是玩家 ID,打散 | 拉黑才写 | 不补(会删) |

**帮会(`mmorpg_guild`,单库)——不补**

都要先有帮会:建帮、入帮、捐献、帮战、试炼,不在开服必经的链上。文件都在 `go/guild/internal/data/`。

| 表 | 行会不会删 | 主键与索引的首列 | 结论 |
|---|---|---|---|
| `guild` | 解散时删(`guild_manage_repo.go:745`) | 主键 `guild_id` 打散(`guild`);唯一键是名字;索引首列是区号、帮主 | 不补(会删、不热) |
| `guild_member` | 会删(`guild_manage_repo.go:779`) | 主键 `(guild_id, player_id)` 打散;唯一键 `player_id` | 不补(会删) |
| `guild_application` | 会删(`guild_manage_repo.go:788`~`792`,删角清除) | 主键 `(guild_id, player_id)` 打散;索引首列有过期时间 | 不补(会删) |
| `guild_player_state` | 删角时删(`role_fence_purge.go:135`) | 主键 `player_id` 打散 | 不补(不热) |
| `guild_player_op_seq`、`guild_daily_counter`、`guild_client_request` | 会删(删角清除 `role_fence_purge.go:306`;后两张还按保留期清,`asset_store.go:363`、`:383`) | 主键首列 `player_id` 打散;后两张的索引首列是周期、时间 | 不补(会删) |
| `guild_asset_op` | 会删(`asset_store.go:355`,终态清理) | 主键 `op_id` 打散(`guild_asset_op`);索引首列有状态 | 不补(会删) |
| `guild_activity_progress` | 会删(`activity_repo.go:206`) | 主键首列 `guild_id` 打散 | 不补(会删) |
| `guild_trial_battle`、`guild_trial_reward_owed` | 会删(`activity_repo.go:909`、`:926`) | 主键首列是对局号、`player_id`;索引首列有状态、时间 | 不补(会删) |
| `guild_trial_lobby`、`guild_trial_lobby_slot`、`guild_trial_launch`、`guild_trial_launch_role` | 没查到删除语句 | 主键首列是房间号、请求号、`player_id`;索引首列有状态 | 不补(不热:帮会试炼开房才写) |
| `guild_name_hold` | 会删(`guild_rename_repo.go:47`) | 主键 `hold_id`;唯一键是名字 | 不补(会删、不热) |
| `guild_emblem_refund_owed`、`guild_war_credit_owed` | 会删(`emblem_refund_owed.go:48`、`war_credit_owed.go:50`,发完就删) | 主键首列 `player_id` 打散;索引首列是时间 | 不补(会删) |
| `guild_war_garrison`、`guild_war_player_state` | 会删(`war_repo.go:276`、`:317`、`:382`;删角清除 `role_fence_purge.go:85`) | 主键首列 `guild_id`、`player_id` 打散 | 不补(会删) |
| `guild_war_bounty` | 会删(`war_repo.go:945`) | 主键 `bounty_id`(帮战的号段发,`go/guild/internal/logic/war_logic.go:1541`) | 不补(会删) |
| `guild_jianghu_grudge_record` | 会删(`jianghu_grudge_repo.go:206`,每帮只留最近 20 条) | 主键首列 `guild_id` 打散 | 不补(会删) |
| `guild_war_leyline` | 没查到删除语句 | 主键 `(zone_id, leyline_id)`,首列是区号 | 不补(不热;首列是小整数) |
| `guild_war_weekly_progress`、`guild_war_battle`、`guild_war_rivalry`、`guild_war_feud`、`guild_jianghu_rival_summary`、`guild_jianghu_grudge_applied` | 没查到删除语句 | 主键首列是帮会号、对局号、宿怨号 | 不补(不热:帮战、帮派恩怨打完才写) |

**邮件(`mmorpg_mail`,单库)——不补,两张都会删**

| 表 | 行会不会删 | 主键与索引的首列 | 结论 |
|---|---|---|---|
| `mail_message` | 会删(`go/mail/internal/data/sweep.go:130` 过期清理、`role_fence_purge.go:14`) | 主键 `mail_id` 打散(`mail`);索引首列有收件人、类型、帮会号 | 不补(会删) |
| `mail_asset_op` | 会删(`sweep.go:192`) | 主键 `op_id` 打散(`mail_asset_op`);索引首列有状态 | 不补(会删) |

**匹配(`mmorpg_match`,单库)——不补**

带这个选项的 8 张都是玩家主动发起的功能(战书、切磋、恩怨、试炼卡、残局),不是每场战斗都写的那几张。文件都在 `go/match/internal/authority/`。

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
| `trade_listing`、`trade_commerce` | 没查到删除语句 | 主键是挂单号、成交号,`trade_listing` 号段(`go/trade/internal/svc/servicecontext.go:229`);索引首列有状态、时间、玩家 | 不补(不热) |
| `trade_favorite` | 会删(`go/trade/internal/data/listing_repo.go:316` 取消收藏、`internal/commerce/role_fence_purge.go:17`) | 主键首列 `player_id` 打散 | 不补(会删) |
| `trade_asset_op` | 会删(`go/trade/internal/data/asset_op_repo.go:1238`) | 主键 `op_id` 打散(`trade_asset_op`) | 不补(会删) |
| `trade_player_op_seq`、`trade_seller_credit` | 没查到删除语句 | 主键首列是玩家 ID,打散 | 不补(不热) |
| `trade_seller_completed_order`、`trade_seller_review`、`trade_seller_violation` | 没查到删除语句 | 主键是记录号,`trade_listing` 号段(`go/trade/internal/commerce/seller_credit_sql.go:137`、`:207`、`:239`) | 不补(不热) |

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
| 收件箱 | `player_inbox_stream`、`player_inbox_item`、`player_inbox_gift_refund`、`player_inbox_audit` | `shard`,第二列 `player_id` | `shard = mix64(player_id) % 64`,64 个值均匀;和已经聚簇的 `player_route (route_shard, player_id)` 同形 |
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

5. **data_service 自己的迁移也核**。目录库和流水库不走 `go/schemamigrate`,`data_service -migrate` 在建完表、和跳过一个表齐全的库时,各调一次 `authoritysql.RequireClusteredPrimaryKeys`(`go/data_service/internal/store/schema.go`):这个库的表有一张不是聚簇就失败,什么都不改。谁跑、红了怎么办同第 1 条。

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

没有守卫的只有一张:存档库里的 `player_centre_database`。go/db 的迁移不核它的布局;它没有代码写入、等着随旧表删除,按旧布局留在已有环境里不影响任何读写。(新建的由第 6 条保证是聚簇。同日更正:原来这句之外,owner 权威三张表也没人核布局,第 7 条已补。)

#### 改动清单

1. proto(协议重新生成交 Gemini):`proto/common/database/mysql_database_table.proto`(1 张)、`rollback_database_table.proto`(15)、`proto/friend/friend_table.proto`(4)、`proto/guild/guild_db.proto`(29)、`proto/mail/mail_table.proto`(2)、`proto/match/match_authority.proto`(8)、`proto/player_inbox/player_inbox_table.proto`(4)、`proto/trade/trade_table.proto`(9)。
2. 手写建表:`go/data_service/internal/store/` 的 `schema.go`、`account_directory_store.go`、`account_role_ref.go`、`account_role_removal.go`、`account_role_rename.go`、`account_role_trade_store.go`;`go/shared/rolefence/rolefence.go`;`go/shared/ownerauthority/ownerauthority.go`。
3. 预切:`go/shared/authoritysql/catalog.go`(`PresplitResidentTable` 多一个主键列数参数,按主键值切,先核聚簇);`go/player_inbox/internal/inbox/presplit.go`;`catalog.go` 另加 `RequireClusteredPrimaryKeys`,`go/data_service/internal/store/schema.go` 的迁移循环调它。
4. 守卫:`go/schemamigrate/plan.go`、`schemamigrate.go`;`tools/scripts/check_launch_irreversible_parameters.py`。
5. 单测与夹具:`go/shared/authoritysql/presplit_test.go`、`catalog_verify_test.go`、`statement_inbox_audit_test.go`;`go/player_inbox/internal/inbox/presplit_test.go`;`go/schemamigrate/plan_test.go`、`runner_test.go`、`testtables_test.go`;`go/data_service/internal/store/schema_ddl_test.go`;`go/db/internal/logic/pkg/proto_sql/db_schema_contract_test.go`;`go/friend/internal/data/recommend_repo_tidb_test.go`、`request_generation_tidb_test.go`;`tools/scripts/tests/test_launch_irreversible_parameters.py`。
6. 江湖切磋邀请号:`go/match/internal/logic/jianghu_duel_logic.go` 的 `nextID` 与 `jianghu_duel_logic_test.go`(见上「逐表判断」末尾)。
7. 注释:上面「锁和死锁分析」列的五个文件;`go/data_service/internal/store/audit_shard.go` 与它的单测;proto 里解释非聚簇的注释。

#### 没采用的做法

- **保持非聚簇不动**。能跑,真库的死锁用例也是在这个布局上过的。但它违背本仓自己写下的规则,每次按主键的写和读都多一个键,插入摊不开,还带着一类同行两键反序的死锁,而且上线之后再也改不了。
- **给 proto2mysql 加一个显式 `CLUSTERED` 选项**。要跨仓发版、所有模块抬依赖;迁移时核真实布局已经把「默认值被改」拦住了。手写建表语句直接写显式关键字。(同日更正:「已经拦住了」不准,第 1、2、5 条只核得到一部分表。现在靠守卫第 6 条在建表连接上钉住会话变量,建表不再看默认值;核真实布局退成第二道。)
- **每条手写建表语句都写显式 `CLUSTERED`**。proto 生成的语句写不进去(要改 proto2mysql),只改手写的覆盖不全,以后新加的手写语句还得每次记着写;钉会话一处一行就全管到。
- **迁移开始前核 `@@global.tidb_enable_clustered_index`**。十几个迁移入口要各加一处,而且只能拦下、不能让建出来的表是对的;钉会话是同一处一行,建出来就对。
- **全部表一律预切**。标准做法是只切开服流量下确实热的表,其余看 KeyViz;每多切一张就多 16 个禁止合并的 Region。
- **按索引分别设禁止合并**。TiDB 的表属性只到表和分区这一级。
- **把迁移账号白名单里的非聚簇写法删掉**。规则留了「主键单调的表可以例外」这条路,白名单里的 `NONCLUSTERED`、`SHARD_ROW_ID_BITS=4` 留着给它用;没有表在发,留着不增加风险面。

#### 没验证的

- 没编译,没跑 Go 单测,没连过 TiDB。跑过的只有:`gofmt -l -e`(语法与格式)、参数守卫脚本和它自己的单测。
- 锁分析是读代码推的。
- 本仓发的 `SPLIT … BY` 语句没在真 TiDB 上发过;多列补 0 的写法,官方页和 TiDB 测试里各有例子。
- 「`FORCE INDEX (PRIMARY)` 在聚簇表上仍然有效」「聚簇表按连接键读主键时 `EXPLAIN` 显示 `TableRangeScan`」是按对 TiDB 的了解写的,没有取证;好友的计划用例在真库上跑一遍就知道。
- `account_role_transfer_receipt.tx_id`、`gm_recall_batch.request_id` 两个号没追到发号处(都是低频表)。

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
