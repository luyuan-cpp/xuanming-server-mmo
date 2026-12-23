# 上线后改不了的参数总表

> 状态:2026-12-11 第三版(Claude 整理;1.11 行由主键聚簇定案那一轮加)。2026-12-13 加 1.12 行(匹配库热表分区数,第四版,见 §8)。2026-12-19 加 1.13 行(邮件、帮会、交易库按玩家哈希分区的六张表,第五版,见 §8;代码未编译,待 Gemini)。2026-12-21 在 1.13 行补登两处存成列的片号(第六版,见 §8;代码未编译,待 Gemini)。2026-12-22 再补七处、同日又补三处(第七、八版,见 §8;代码未编译,待 Gemini)。静态守卫和它的单测已在本机跑过;三条 Go 金样单测**未编译、未运行,待 Gemini**。谁跑、什么时候跑、红了怎么办见 §9。
> 读法:需求分析 §0,漏洞分析 §7,执行步骤 §9;设计分析、思想分析、步骤分析与没有采纳的做法在 §11~§14。
> 项目尚未上线:表里的值现在都还能改,改完清库即可;从上线那一刻起按本表执行。
> 来源:[玩家数据总体方案](./player-data-tidb-scaling-plan.md) §7.2 节末「同日复核出的问题与后续想法」第 5 条。
> 范围:分片常量与分片函数、发号、账号与名字的键、每次部署必须照传的参数。proto 字段号、tip 码、配表 ID 已有规则,只在 §5 引用。
> 位置只写文件和符号名,不写行号:第一版写了行号,当天就漂了两次。文件和值由静态守卫核对(§0)。

## 0. 需求分析与判定口径

**为什么要这张表。** 这些值散在一百多个文件里,各自的注释写着「上线后不能改」,但没有一处能回答三个问题:一共有哪些、各自有没有东西守着、真要改得付什么代价。2026-12-08 查出的发件箱片号问题(§7)就出在两个各自正确的常量叠在一起。

**什么算单向门。** 一个值满足下面任意一条,上线后就不能随手改:

1. 它算出的结果写进了持久数据的主键、索引或行内容,读的时候又要按同一个公式再算一遍才找得到;
2. 它决定了已经发出去的 id 的取值,改了之后新 id 可能撞上老 id;
3. 它在别人手里:已发布的客户端、第三方平台、别的地域。

只在进程之间约定、不落盘的值(分工片数、Redis 短暂态、Kafka 分区数)不算,理由逐条写在 §6。

**「真要改得做什么」分四档。**

| 档 | 含义 |
|---|---|
| 永不 | 没有迁移路径,或者迁移等于重建整套数据 |
| 只加 | 只能加不能减;或只能加新值,已有的值不能动 |
| 重建 | 能改,但要停写重建表、排空队列,或丢一段可丢的数据 |
| 可改 | 不是单向门(§6) |

**这张表自己由谁守着。** 静态守卫 `tools/scripts/check_launch_irreversible_parameters.py`,不编译、只读文本,CI 每次提交都跑。它核四件事:

- 表里每一行的值,在代码里还是这个值(Go、C++、PowerShell、SQL 都核)。改值、改公式、挪文件、删掉都会红。
- 表里每一行都登记在守卫里,守卫登记的每一行表里都有。新加一个单向门而不登记,会红。
- 表里写的文件都存在。
- 表里点名的 Go 单测都存在。守卫被删、被改名,会红。

**各行「谁守着」一栏里的守卫种类。**

- 金样单测:期望值写死字面量,不引用被测常量。用被测常量拼期望值的单测不算守卫,常量改了它照样通过。
- 部署闸:`tools/scripts/k8s_deploy.ps1` 的 `Resolve-*` / `Assert-*`,在写任何东西之前拒绝。
- CHECK 约束:写在建表 DDL 里,由数据库执行。
- 建池探针:开连接池时核对表的形状,不符拒绝启动。
- 落库记录:库里记着建库时的值,启动时比对。

第一版查出三处没有金样,已补(§8)。

## 1. 分片常量与分片函数

| 参数 | 值与位置 | 为什么定死 | 谁守着 | 真要改得做什么 |
|---|---|---|---|---|
| **1.1 存档库数 K 与新号落库** | 生产 TiDB 档 K = 64(MySQL 档 staging、prod 显式给 1..1000,dev 缺省 1)。新号落第 `player_id % K` 个库。<br>配置:`go/login/internal/config/config.go` 的 `PlacementConf.StorageShards`<br>公式:`go/shared/placement/placement.go` 的 `RegionStorageIDForPlayer`<br>部署:`tools/scripts/k8s_deploy.ps1` 的 `Resolve-PlayerStoreShards` | K 是新号取模的分母。落点在建号时写进目录 `player_route.storage_id`,之后读写只认目录,不再按公式推。减 K 会让后面那些库掉出库名清单,里面的老号存不了盘。 | 部署闸 `Resolve-PlayerStoreShards`(prod 的 TiDB 档只能 64)、`Assert-PlayerStoreAllowlist`(清单要恰好是这 K 个库)。<br>login 的 `PlacementConf.Validate`(不配拒绝启动)。<br>部署合同测试 `tools/scripts/tests/logical_db_deploy_contract.tests.ps1`。<br>`TestRegionStorageIDForPlayer` 只是公式单测,不是字面金样:公式不参与寻址,换了只影响新号的分布。<br>库里没有记 K(不像目录有 `directory_shard`)。prod 的 TiDB 档靠部署闸钉死;别的档把 K 减小,被减掉的库不在清单里,里面的老号读写被 go/db 拒绝,把 K 和清单改回去即恢复,不丢数据。 | **只加**。加库:预建新库、改清单与名册、放开部署闸里的 64;新库只收新号,各库人数从此不均。减库不行。运维口径按「上线后不能改」执行(开服手册)。 |
| **1.2 存档库编号与库名** | `storage_id = 1000000 + 地域码 × 1000 + 片号`,库名 `player_store_<storage_id>_db`。<br>`go/shared/placement/placement.go` 的 `FirstStorageID`、`RegionStorageStride`、`MaxRegionCode`、`RegionStorageID`、`StoreDBName`<br>脚本同公式:`tools/scripts/lib/release_common.ps1` 的 `Get-RegionPlayerStoreDbNames` | 编号写在每名玩家的目录行里,库名由编号唯一派生。公式或格式一改,老行指向的库名就不存在了。区号的值域 1..999999 与存档库编号段靠 `FirstStorageID` 分开。 | `TestStoreDBNameRoundTrip`、`TestStorageIDFromDBNameRejectsOutsideFamilies`、`TestRegionStorageIDLayout`(字面值 1001007、1063999)、`TestRegionStorageDBNames`。<br>CHECK `chk_route_home`(`go/data_service/internal/store/schema.go` 的 `playerRouteBootstrapDDL`)。 | **永不**。步长 1000 同时是 K 的上限。 |
| **1.3 目录片数与片号** | 生产 K = 64(只能取 64 的约数)。<br>玩家:`(player_id % 64) % K`<br>账号、名字:`crc32.ChecksumIEEE(原字节) % 64 % K`<br>库名 `<全局库名>_00..63`,流水库 `<全局库名>_ledger`。<br>配置:`go/data_service/internal/config/config.go` 的 `DirectoryConfig.LogicalShards`<br>`go/shared/dirshard/dirshard.go` 的 `Slots`、`SlotOfPlayer`、`SlotOfAccount`、`SlotOfName`、`DirectoryDBName`、`LedgerDBName` | 目录片号是按键算出来的寻址,后面没有别的目录兜底。K 或哈希一改,老账号、老名字、老路由行就在别的库里,找不到。 | 落库记录:每个片库的 `directory_shard` 行记着 K 和本库片号,开池时核对(`go/data_service/internal/store/directory_shards.go`)。<br>部署闸 `tools/scripts/k8s_deploy.ps1` 的 `Resolve-DirectoryLogicalShards`(prod 只能 64)。<br>金样 `TestSlotGoldenValues`、`TestSlotOfPlayerGoldenValues`、`TestSlotOfAccountIsByteExact`、`TestDirectoryDBName`、`TestValidateAcceptsOnlyDivisorsOf64`。<br>`TestOpenShardPoolsVerifiesDirectoryShard`、`TestTiDBWrongLogicalShardsRefusesToStart`。 | **永不**。64 已是上限(等于行分片数),没有更大的合法值。 |
| **1.4 路由行分片** | `route_shard = player_id % 64`,`player_route` 聚簇主键 `(route_shard, player_id)`。<br>`go/shared/placement/route.go` 的 `RouteRowShards`、`RouteRowShard`<br>建表语句:`go/data_service/internal/store/schema.go` 的 `playerRouteBootstrapDDL` | 分片号是聚簇主键的第一列,改模数等于整表换主键重写。 | CHECK `chk_route_shard`(同一条建表语句)。<br>建池探针 `probeRouteShardCheck`(`go/data_service/internal/store/route_store.go`,用别的模数建的表拒绝)。<br>`TestRouteRowShard`、`TestRouteBootstrapDDLContract`、`TestRouteShardModulusProbeDiscriminates`。 | **永不**。列是 tinyint unsigned,上限 256;取 64 的理由见[容量模型](./capacity-model-hok-scale.md) §4.1。 |
| **1.5 收件箱行分片** | 64 片,`shard = Mix64(player_id) % 64`,`Mix64` 是 splitmix64 的终结函数。<br>`go/shared/inboxshard/shard.go` 的 `ShardCount`、`RowShard`、`Mix64` | shard 列是按玩家读写的定位条件。片数或 `Mix64` 一改,老行对按玩家的读写静默不可见,幂等判重跟着失效(同一条指令可能入账两次)。 | ~~启动布局核对 `inbox.CheckRowShards`(`go/player_inbox/player_inbox.go` 的 `checkRowShardLayout`,有不符的行就拒绝接请求)。~~ 2026-12-11 删除:每次启动扫全表,代价随行数线性增长;理由见 `player-inbox-service.md` §4.2 的 2026-12-11 修订。现在按分片扫描读到不符的行就整片报错(回归用例 `store_integration_test.go` 的 `TestIntegrationShardScanFailsOnWrongShardRows`)。<br>金样 `TestRowShard`、`TestMix64MatchesSplitMix64`、`TestCheckRowShard`(`go/player_inbox/internal/inbox/shard_test.go`)。 | **永不**。理论上能停服按新公式重写每一行的 shard 列;收件箱里有没入账的资产指令,不能清表。 |
| **1.6 审计发件箱片号** | 每个存档库 16 片,`shard = Mix64(player_id) % 16`。<br>`go/db/internal/playerstore/audit_outbox.go` 的 `AuditOutboxShards`、`AuditShardOf` | 片号是主键第一列。但它是队列表:行按写入时的片号存,转发每轮扫全部片、按行键删,不回头按玩家重算。所以定死的只有「不能随手减片」。 | `TestAuditShardOf`(金样)、`TestAuditShardOfSpreadsPlayersOfOneStoreDatabase`(同一个库的玩家摊满 16 片)。 | **重建**里最轻的:换算法(片数不变)随时可以,不用清表;加片重跑一次 `migrate -command up` 补切点;减片之前先把发件箱排空。 |
| **1.7 流水与快照分桶** | 16 桶,`shard = id % 16`(流水传 `tx_id`,快照传行号,都是打散过的发号值)。<br>`go/data_service/internal/store/audit_shard.go` 的 `AuditShardCount`、`AuditShard` | 桶号写在 `transaction_log`、`player_snapshot` 的每一行里(流水留 180 天)。按时间的查询和按段清理都用 `shard IN (0..15)` 枚举,减桶之后高桶号的老行查不到、清不掉。 | `TestAuditShard`(钉 16 与取值)、`TestTxLogInsertColumnsEndWithShard`、`TestAuditTimeIndexesAreSharded`。 | **永不**(代码注释的口径)。加桶按代码读不丢行:桶号不在主键里(两张表的主键是 `tx_id`、`id`),查询和清理按 `shard IN (0..N-1)` 枚举;但没有测试,不作为可用的改法。减桶只能等最后一批老行过了保留期,或重建流水库。 |
| **1.8 写者闸门槽** | 每个库 64 个槽(`CHECK(slot<64)`),TiDB 上按槽号哈希分 64 个分区,一个槽一个分区(2026-12-10 由 16 改成 64)。<br>`go/shared/authoritysql/writer.go` 的 `WriterSlotCount`、`WriterSlotPartitions`<br>建表语句:`go/shared/authoritysql/catalog.go` 的 `catalogWriterSlotBootstrapDDL`,以及 `deploy/mysql-init/gateway_tables.sql` 里的同一张表 | CHECK 和分区子句在建表 DDL 里,`CREATE TABLE IF NOT EXISTS` 改不了已经建好的表。槽号轮转着取,不按玩家算,不牵涉玩家数据。 | 建池探针 `verifyWriterSlotPartitions`(同在 `catalog.go`,旧 DDL 建的表拒绝启动)。<br>`TestVerifyCatalogSchemaRequiresWriterSlotPartitionsOnTiDB`、`TestWriterSlotPartitionClause`(分区子句与常量同数)。 | **重建**:停写,重建这张几千行的表。分区数已经取到上限 64:总体方案 §7.2 第 2 条的「把 `WriterSlotPartitions` 调到 64」上线后就得走这个操作,所以 2026-12-10 在上线前做掉了,以后不用再调。 |
| **1.9 match 投榜来源片** | 64 片,`shard = battle_id % 64`。<br>`go/match/internal/authority/rating.go` 的 `rankSourceShards`、`rankSourceShard`<br>榜侧上限 1024:`go/rank/internal/data/shards.go` 的 `maxSourceShards` | 片号在 `match_rank_source`、`match_rank_outbox` 的主键里,榜侧 `rank_board_shard` 按(榜、代、片)记连续游标,封榜时比对各片游标之和。两个方向都会让封榜对不上账:<br>减片:停写(`StopRankSource`)只走 `0..片数-1`,高片号的来源行漏标、漏计。<br>加片:封榜期间(来源已停写)新出现的片号由 `ApplyRating` 建成没停写的来源行,停写之后的对局照样进榜。 | `TestRankSourceShardGolden`(`go/match/internal/authority/rank_source_shard_golden_test.go`,2026-12-10 补)。<br>之前无:`rating_test.go` 全用 `rankSourceShards`、`rankSourceShard` 这两个符号凑期望值。 | **永不**。(2026-12-11 更正:原文写「按代码读,加片不丢数据」,漏了封榜期间的情形;`rating.go` 的注释同步改准。) |
| **1.10 聊天世界频道段** | 8 段,流键 `world-v3:<player_id % 8>`。<br>`go/chat/internal/constants/constants.go` 的 `WorldStreamShards`<br>`go/chat/internal/authority/store.go` 的 `worldStreamKeys`、`worldStreamKey` | 流键写在每条世界消息行里,读最新一窗时按全部流键各取 N 行再合并。减段或换键之后,旧键下的历史读不到。 | `TestWorldStreamKeyShardsBySender`(字面键 `world-v3:3`)。<br>配置校验(同在 `store.go`)。 | **重建**:只在清聊天库时改(代码注释的口径)。丢的是世界频道历史。 |
| **1.11 主键聚簇属性** | 所有表的主键在 TiDB 上都是聚簇的(2026-12-11 定,原来 72 张是非聚簇加 `SHARD_ROW_ID_BITS`)。<br>proto 声明的表不写关键字,靠建表连接在会话上钉住的 `tidb_enable_clustered_index=ON`,不看集群的全局默认(12-11 同日补:共享连接池 `go/shared/authoritysql/pool.go` 的 `tidbSettings`;go/db 的迁移连接不经它,在 `go/db/cmd/migrate/main.go` 的 `migrationMysqlConfig` 自己带上),`proto/` 下哪个文件都不许声明 `OptionTiDBNonclusteredPK`(12-11 去掉它的是 `proto/common/database/mysql_database_table.proto`、`proto/common/database/rollback_database_table.proto`、`proto/friend/friend_table.proto`、`proto/guild/guild_db.proto`、`proto/mail/mail_table.proto`、`proto/match/match_authority.proto`、`proto/player_inbox/player_inbox_table.proto`、`proto/trade/trade_table.proto`)<br>手写建表语句显式写 `/*T![clustered_index] CLUSTERED */`:`go/shared/rolefence/rolefence.go`、`go/shared/ownerauthority/ownerauthority.go`、`go/data_service/internal/store/schema.go`、`go/data_service/internal/store/account_directory_store.go`、`go/data_service/internal/store/account_role_ref.go`、`go/data_service/internal/store/account_role_removal.go`、`go/data_service/internal/store/account_role_rename.go`、`go/data_service/internal/store/account_role_trade_store.go` | TiDB 不支持聚簇与非聚簇互转(官方页 `clustered-indexes.md`:「Nor does it support the mutual conversion between clustered indexes and non-clustered indexes」),`CREATE TABLE IF NOT EXISTS` 也不会动已经建好的表。MySQL 档不受影响(InnoDB 本来就按主键聚簇,这些都是 TiDB 注释)。 | 静态守卫:扫整棵 `proto/`,非聚簇选项一次都不许出现,新加的表也管得到(12-11 同日补;原来只钉上面 8 个 proto,新表声明非聚簇不会红);上面 8 个手写建表文件里 `NONCLUSTERED` 登记为 0 次;两处会话设置各登记 1 次,被删就红;owner 权威三张表的建表语句由运维重放、不经这两处连接,`go/shared/ownerauthority/ownerauthority.go` 里三处显式聚簇和 `VerifySchema` 的布局核对也各有登记(scene_manager 启动时核)。<br>迁移时:`go/schemamigrate/plan.go` 的漂移检查读 `TIDB_PK_TYPE`,和 proto 声明的不符就阻断(`FindingPrimaryKeyLayoutMismatch`);`go/shared/authoritysql/catalog.go` 的 `PresplitResidentTable` 对不是聚簇的表拒绝预切。<br>迁移建完表之后整库核一遍(12-18 补,同文件的 `RequireEveryTableClustered`):这个逻辑库里有一张表不是聚簇,迁移就失败。三处调用:共享入口 `EnsureCatalogSchema` 的最后一步(8 个参与服务、聊天、go/db 的存档库);`go/data_service/internal/store/schema.go` 的 `MigrateSchema`(目录库、流水库不走共享入口);`go/data_service/cmd/writer_authority/main.go` 的 `prepare-schema`(业务表建在共享入口之后,建完再核一次)。<br>`TestDriftReportsPrimaryKeyLayoutMismatchOnTiDB`、`TestStaleNonclusteredTableIsManualOnTiDB`、`TestPresplitByScatteredIDActsOnTiDBOnly`、`TestRequireEveryTableClustered`、`TestGlobalTableDDLContract`、`TestRegisteredTableSchemaContract`;建表会话钉聚簇:`TestTiDBPinKeepsSettingsAndSkipsMySQLProbe`、`TestMigrationConfigSkipsClusteredIndexPinOnMySQL`。 | **重建**:建新表、搬数据、切换,等于一次停写迁移。上线前清库重建即可。主键第一列确实单调递增的新表可以例外(非聚簇加 `SHARD_ROW_ID_BITS`),要在[逻辑库水平扩展](./horizontal-scale-logical-db.md) §8.6 写明原因,并把它加进静态守卫的登记次数。 |
| **1.12 match 热表分区数** | 64,等于后台分工片数。九张表(票、成局、终局、结算源、入队意图、直入意图、整队单、整队收据、队伍)在 TiDB 上各按一列 ID 哈希分 64 区,MySQL 上不分区。<br>`go/match/internal/authority/work_owner.go` 的 `WorkShards`<br>`go/match/internal/authority/table_placement.go` 的 `hashPartitionColumns`、`hashPartitions`<br>建表子句:`go/schemamigrate/plan.go` 的 `setHashPartitions`<br>迁移账号白名单:`go/shared/authoritysql/statement.go` 的 `schemaTiDBAnnotation` | 分区子句在建表 DDL 里,`CREATE TABLE IF NOT EXISTS` 改不了已经建好的表。分区号还要等于分工片号,各副本的后台扫描才只读自己的分区;所以 `WorkShards` 不再是随时能改的分工参数(原先列在 §6)。分区列同样定死:它必须在主键里。 | 迁移漂移检查 `FindingPartitionLayoutMismatch`(同在 `plan.go`):分区方式、列、数与声明不符,迁移以退出码 4 停下,常驻进程拒绝启动。<br>`TestHashPartitionsAreCreatedAndCheckedOnTiDB`、`TestHashPartitionsAreValidatedBeforeTouchingTheDatabase`、`TestSchemaAcceptsMatchHashPartitions`、`TestHotTablePlacementMatchesTableProtos`(分区列在主键里;2026-12-19 起不再要求表没有唯一键,有的话唯一键也要含分区列,这九张表仍然都没有)、`TestWorkShardScanReadsOnlyOwnedShards`。 | **重建**:上线前清库重建。上线后只能对九张表逐张 `ALTER TABLE … PARTITION BY` 在线整表重拷,并在同一次发布里改分工片数;不牵涉玩家存档,出错时丢的是在途的匹配、组队和没发完的终局。理由与否决的做法见[逻辑库水平扩展](./horizontal-scale-logical-db.md) §8.7。 |
| **1.13 邮件、帮会、交易库按玩家分区的表** | 64,等于共享的后台分工片数。六张表在 TiDB 上按 `player_id` 哈希分 64 区,MySQL 上不分区:邮件 `mail_asset_op`、`mail_state`;帮会 `guild_asset_op`、`guild_client_request`、`guild_daily_counter`;交易 `trade_asset_op`。<br>`go/shared/workshard/workshard.go` 的 `Shards`<br>分区声明:`go/mail/internal/data/table_placement.go`、`go/guild/internal/data/table_placement.go`、`go/trade/internal/data/table_placement.go` 的 `hashPartitionedTables`、`hashPartitionColumn`、`HashPartitions`<br>三张资产指令表的主键 `(op_id, player_id)`:`proto/mail/mail_table.proto`、`proto/guild/guild_db.proto`、`proto/trade/trade_table.proto`<br>迁移账号白名单:`go/shared/authoritysql/statement.go` 的 `schemaTiDBAnnotation`(与 1.12 共用按 `PLAYER_ID` 的那一条)<br>存成列的片号(2026-12-21):`friend_request.work_shard` 由 `go/friend/internal/data/friend_repo.go` 发申请的 upsert 写,`trade_commerce.work_shard` 由 `go/trade/internal/data/commerce_repo.go` 的 `Insert` 写,都是 `workshard.ShardOf(实体 id)`<br>2026-12-22 再补:`guild_trial_battle`(`go/guild/internal/data/activity_repo.go`)、`guild_trial_launch`(`go/guild/internal/data/trial_launch_repo.go`)、`guild_war_bounty`(`go/guild/internal/data/war_repo.go`)、`mail_message`(`go/mail/internal/data/repo.go`、`go/mail/internal/data/campaign.go` 两处发件)、`payment_intent` 与 `payment_txn`(`go/payment/internal/data/repo.go`)的 `work_shard`,取主键 % 64(支付两张取主键低位那一列)<br>2026-12-22 同日又补:`guild_trial_lobby`(`go/guild/internal/data/trial_lobby_sql.go`)、`guild_war_battle`(`go/guild/internal/data/war_repo.go`)、`guild_jianghu_grudge_applied`(`go/guild/internal/data/jianghu_grudge_repo.go`),给到期清理用 | 与 1.12 同理:分区子句在建表 DDL 里;分区号要等于分工片号,各副本的重投、清理扫描才只读自己的分区。所以 `workshard.Shards` 不再是随时能改的分工参数(原先列在 §6)。分区列必须在主键和每条唯一键里,三张资产指令表的主键因此从 `op_id` 改成 `(op_id, player_id)`;聚簇主键建表后改不了(1.11)。库从此只保证 `(op_id, player_id)` 这一对不重复,「一个 `op_id` 只有一行」靠发号器发的 id 全局唯一(`AGENTS.md` §7 不变量 1)。<br>2026-12-21、12-22:好友申请、交易合同、帮会历练三张、追杀令、帮战对局行、生死状入账闸门、邮件、支付两张分不了区,把片号存成一列放在后台索引最前面,后台只读 `work_shard IN (自己负责的片号)`(不按片分工的循环列出全部片号)。片数改小,存量行里超出范围的片号没有副本认领(终态申请清不掉、合同停在半路);改大不丢,但回填之前不均。 | 迁移漂移检查 `FindingPartitionLayoutMismatch`(与 1.12 同一处):布局与声明不符,迁移以退出码 4 停下,常驻进程拒绝启动。建表前 `setHashPartitions` 核分区列在主键和每条唯一键里。<br>三个库各自的 `TestHashPartitionsMatchTableProtos`(分区声明对着 proto:分区列在主键与唯一键里,分区数等于 `workshard.Shards`)、`TestPartitionedTableStatementsReadOnePartition`(每条语句只读一个分区,读多个的逐条登记);`TestHashPartitionAllowsUniqueKeyContainingTheColumn`、`TestSQLFilter`(片数的字面值)、`TestFilterFromReadsOnlyOwnedPartitions`、`TestOwnedScansReadOnlyOwnedPartitions`。存成列的片号:`TestSQLShardColumnFilter`、`TestCommerceWritesShardAndFillSettledMs`、`TestSweep_ProductionWritePathStoresTheSweepShard`(真库);12-22 补的:`TestActivityStatementsShape`、`TestInsertsWriteTheWorkShard`、`TestShardSpansCoverEveryShardOnce`、`TestSweepQueriesPutShardFilterBeforeLimit`,真库的 `TestTiDBInboxCandidatesCoverEveryVisibleMail`、`TestPostBountyEscrowFinalizeSettlesTheBounty`、`TestTiDBTrialLaunchClaimWaitsForLaunchWindowAndClaimsOnce`;同日又补的三张也是真库:`TestAssetTablesShape`(索引首列)、`TestTiDBDueLobbyIsHandledByOneReplica`、`TestPurgeSettledRows_DeletesOnlyRowsPastRetention`。 | **重建**:上线前清库重建。上线后改分区数:六张表逐张 `ALTER TABLE … PARTITION BY` 在线整表重拷,同一次发布里改 `workshard.Shards`,资产唤醒频道的片数(§6)和 scene 侧跟着一起换;榜单等不分区的库只是跟着换分工片数。存着片号的十一张表(好友申请、交易合同、帮会历练三张、追杀令、帮战对局行、生死状入账闸门、邮件、支付两张)要先把 `work_shard` 回填成新片数下的值(在线的 `UPDATE`,不是整表重拷),而且片数只能加不能减。资产指令表的主键改不回 `op_id`,要改等于重建。理由、逐表结论与否决的做法见[逻辑库水平扩展](./horizontal-scale-logical-db.md) §8.7。 |

读这张表要记住的三件事:

- **存档库和目录不一样。** 存档库的落点记在目录里,K 只是新号的分母,所以「只加」;目录片号是算出来的寻址,所以「永不」。
- **1.6、1.7 的「加」只是按代码读出来的**,没有测试证明:1.6 是队列,加片是写明的改法;1.7 仍按「永不」对待。1.9 加片、减片都会让封榜对不上账。改这几个数时静态守卫会先红,把改的人带到这一行。
- **队列表和账本表不一样。** 发件箱会排空,片号算法可以换;流水、收件箱、投榜来源的行要长期按片号读,不能换。

## 2. 发号

| 参数 | 值与位置 | 为什么定死 | 谁守着 | 真要改得做什么 |
|---|---|---|---|---|
| **2.1 计数器位布局** | 63 位:`[地域 6][时间 33,秒][序号 24]`,地域位移 57,地域码上限 63。<br>`go/data_service/internal/idissuer/issuer.go` 的 `regionBits`、`timeBits`、`seqBits`、`regionShift`,时间下限 `floorAt` | 各地域靠最高 6 位互不相交;时间下限按「秒 << 24」抬高每一块的起点。发过的 id 永久有效,布局一变,新号可能落进别的地域或本地域已经发过的区间。 | `TestCounterLayoutGolden`(`go/data_service/internal/idissuer/layout_golden_test.go`,2026-12-10 补):六个常量的字面值,再走一遍真实发号路径核第一个号是 `144551395691855872`。<br>之前无字面金样:`issuer_test.go` 全用 `regionShift`、`seqBits`、`epochUnix` 拼期望值。 | **永不**。余量:33 位秒约 272 年;每个地域每秒 2^24 ≈ 1677 万个号。 |
| **2.2 时间纪元** | `epochUnix = 1767225600`(2026-01-01 00:00:00 UTC)。<br>`go/data_service/internal/idissuer/issuer.go` 的 `epochUnix` | 纪元调晚,同一时刻算出的时间下限变小。登记处丢码时要凭时间重算上界(`reRegisterHighWater`),它的前提是「发过的号都不超过当时的时间下限加一段余量」,纪元一晚就可能盖不住已发的号。调早只浪费值域。 | `TestCounterLayoutGolden`,同上一行。 | **永不**。 |
| **2.3 打散函数 MixID** | 63 位上的 splitmix64 变体:右移 30、27、31,乘数 `0xbf58476d1ce4e5b9`、`0x94d049bb133111eb`,每步截到 63 位。<br>Go:`go/shared/idsegment/mix.go` 的 `MixID`<br>C++:`cpp/libs/modules/id_segment/guid_mix.h` 的 `MixGuid` | 对外的 id = MixID(计数器值),是 63 位上的一一映射。换了常量,新的计数器值会映射到老 id 已经占用的值上。Go 与 C++ 两端也必须逐位相同。 | `TestMixID_Golden`(14 个固定样本)、`TestMixID_InverseConstants`、`TestMixID_RoundTrip`。<br>C++ `MixGuidMatchesGoGolden`(`cpp/tests/bag_test/bag_test.cpp`,同一组样本)。 | **永不**。 |
| **2.4 发号地域码** | 1..63(0 只给 dev、test)。部署参数 `-IdIssuerRegion`,缺省等于 `-Region`。<br>`go/data_service/internal/idissuer/issuer.go` 的 `MaxRegion`<br>`tools/scripts/k8s_deploy.ps1` 的 `Resolve-IdIssuerRegion` | 一个码一生只认领一次,只绑一个部署环境里的一对本地 etcd;只能按顺序认领;退役留墓碑,永不再用。两个地域用了同一个码,就会发出相同的 id。 | 全局号源登记处(认领、绑定核对、墓碑)。<br>data_service 启动时比对 `MMORPG_ID_ISSUER_EXPECTED_REGION`。<br>部署闸 `Resolve-RegionCode`、`Resolve-IdIssuerRegion`。 | **只加**:可以换码([发号器运维手册](../ops/id-issuer-runbook.md) §4.5:旧码退役、认领下一个新码、只改 `-IdIssuerRegion`)。码一共 63 个,用掉一个少一个。 |
| **2.5 发号记录** | 预留记录三份:本地两套 etcd 各一份,全局登记处一份。<br>登记处键根 `/id_registry/v1/`:`go/data_service/internal/idissuer/etcd_store.go` 的 `registryRoot` | 记录只增不减是唯一性的前提。清掉它,或者从备份恢复,旧号可能再发一次。 | 三份都 CAS 成功才发号;活着的发号进程作证(`checkRecords`)。<br>压测清场保留 `/id_issuer/`、`/id_registry/` 两组键([压测纪律](../rules/stress-testing.md))。 | 没有「改」,只有按运维手册 §4 恢复。§4.7 列了不要做的事。 |

## 3. 账号与名字的键

| 参数 | 值与位置 | 为什么定死 | 谁守着 | 真要改得做什么 |
|---|---|---|---|---|
| **3.1 账号键** | 前缀 + 平台给的用户标识,按原字节存。<br>`apple_`、`google_`:`go/login/internal/logic/pkg/auth/idtoken_providers.go`<br>`passport_`:`go/login/internal/logic/pkg/auth/passport_provider.go` 的 `passportAccountPrefix`<br>`wx_`、`qq_`:`go/login/internal/logic/pkg/auth/providers.go`<br>小游戏的 `wx_`、`dy_`:`go/login/internal/logic/pkg/auth/minigame_providers.go` | 账号键是账号目录的主键,也是目录片号的哈希输入(crc32 按原字节)。前缀或大小写处理一改,老玩家登录进来就是另一个空账号。 | 各 provider 单测断言字面账号(`wx_UNION1`、`qq_QQOPEN`、`dy_UNION1`、`passport_<uuid>` 等)。<br>`TestSlotOfAccountIsByteExact`。 | **只加**:只能加新前缀,已有的永不改。 |
| **3.2 缺 unionid 时不回落 openid** | 微信、QQ、小游戏三处配置 `RequireUnionId` 的缺省都是 true(`go/login/internal/config/config.go`),对应 provider 的 `AllowOpenIdFallback` 缺省关。 | openid 每个 App 各不相同。开了回落,同一个人在不同 App 下建出几个账号,合不回来。 | 缺省 fail-closed:拿不到 unionid 直接拒绝登录。配成 false 时启动打警告。 | 开过回落之后建的账号永久按 openid。上线前把各 App 绑到同一个开放平台主体,保持缺省。 |
| **3.3 登录方式名 `auth_type`** | `apple`、`google`:`go/login/internal/logic/pkg/auth/idtoken_providers.go`<br>`wechat_minigame`、`douyin_minigame`:`go/login/internal/logic/pkg/auth/minigame_providers.go`<br>`passport`:`go/login/internal/logic/pkg/auth/passport_provider.go`<br>`wechat`、`qq`、`satoken`、`access_token`:注册处 `go/login/internal/svc/auth_init.go` | 客户端用这个字符串选登录方式,已发布的包里写死;它同时是指标的 label。 | `TestAuthTypeNamesGolden`(`go/login/internal/logic/pkg/auth/auth_type_golden_test.go`,2026-12-10 补)。之前无:别处的单测都引用这几个常量,`passport` 在单测里没有一处字面量。<br>[官方通行证](./official-passport-registration.md)写明 `passport` 上线后不改名。 | **只加**。 |
| **3.4 名字归一化** | `NFKC → 去首尾空白 → 小写`,结果落 `name_norm`。<br>玩家名:`go/shared/playername/playername.go` 的 `Normalize`<br>帮名:`go/guild/internal/data/guild_repo.go` 的 `GuildNameNorm`<br>名字表主键与排序规则 `utf8mb4_bin`:`go/data_service/internal/store/schema.go` 的 `player_name` 建表语句 | `name_norm` 是名字表的主键、帮名的唯一键,玩家名的 norm 还是目录片号的哈希输入。公式一改,同一个名字算出另一个 norm:重名漏判,老名字按新片号找不到。 | `TestNormalize`、`TestNormalize_CaseOnlyDifferenceSharesNorm`、`TestNormalize_NFKCFoldedCharSharesNormWithCanonical`、`TestGuildNameNorm`、`TestCreateGuildNameNormCollision`。 | **永不**。升级 Go 大版本或 `golang.org/x/text` 之前先跑这些向量:Unicode 表更新也算改公式。 |

## 4. 每次部署必须照传的参数

这些参数不粘滞:一个地域以后每次部署都要照传同样的值,回滚也一样([开新地域手册](../ops/open-new-region-runbook.md))。部署闸都在 `tools/scripts/k8s_deploy.ps1`。

| 参数 | 值 | 为什么定死 | 谁守着 | 真要改得做什么 |
|---|---|---|---|---|
| **4.1 `-Region`** | 地域码 1..63 | 决定存档库编号和库名(§1.2)。它和发号码是两回事:换发号码时它不动,动了老玩家所在的库就不在清单里。 | `tools/scripts/k8s_deploy.ps1` 的 `Resolve-RegionCode`、`Assert-PlayerStoreAllowlist`(清单对不上在写之前拒绝)。<br>`tools/scripts/lib/release_common.ps1` 的 `Assert-RegionPlayerStoreShape`。 | **永不** |
| **4.2 `-IdIssuerRegion`** | 缺省等于 `-Region` | 见 §2.4。 | `tools/scripts/k8s_deploy.ps1` 的 `Resolve-IdIssuerRegion`、登记处。 | **只加**(换码) |
| **4.3 `-DirectoryLogicalShards`** | prod 64 | 见 §1.3。 | `tools/scripts/k8s_deploy.ps1` 的 `Resolve-DirectoryLogicalShards`、`directory_shard` 行。 | **永不** |
| **4.4 `-PlayerStoreShards`** | prod 的 TiDB 档 64 | 见 §1.1。 | `tools/scripts/k8s_deploy.ps1` 的 `Resolve-PlayerStoreShards`、`Assert-PlayerStoreAllowlist`。 | **只加** |
| **4.5 `-IdRegistryEtcd` / `-HostIdRegistry`** | 全世界共用的一套登记处 | 地域码的唯一性只能靠共用的仲裁者。换成另一套,等于丢掉全部认领记录。 | `tools/scripts/k8s_deploy.ps1` 的 `Resolve-IdRegistryEtcd`;登记处只走双向 TLS(世界 CA 签的证书)。 | 不换。丢了按发号器运维手册 §4.3。 |
| **4.6 全局库名** | `mmorpg_global` | 目录库 `<基名>_00..63` 和流水库 `<基名>_ledger` 的名字由它派生。 | `tools/scripts/k8s_deploy.ps1` 的 `$GlobalDbName`;`TestDirectoryDBName`。 | **重建**(停服改库名) |
| **4.7 TiDB `tidb_enable_check_constraint`** | ON,建库之前打开 | `player_route` 的分片约束靠 CHECK,TiDB 默认不执行;建完表才打开不一定补上。 | `data_service -migrate` 建表前查这个开关,建池探针 `probeRouteShardCheck`(都在 `go/data_service/internal/store/route_store.go`)。 | 开了不要再关([开服手册](../ops/k8s-open-server-runbook.md)) |
| **4.8 TiDB `new_collations_enabled_on_first_bootstrap`** | true | 只在集群首次初始化时生效。 | 排序规则行为探针 `AssertColumnCollationSemantics`(`go/shared/authoritysql/collation.go`)。 | 重建集群 |

## 5. 已有规则,这里只引用

- **proto 字段号、枚举值、配置表 schema 字段号**:上线后不复用,删了写 `reserved`。`AGENTS.md` §3、§4,[proto-and-tables.md](../rules/proto-and-tables.md)。存档行的种类号(`PlayerStoreKind`)也是 proto 枚举,同一条规则。
- **tip 码**:只由 `Tip.xlsx` 导表发号。`AGENTS.md` §4、§7 第 4 条。
- **配表 ID 与位图 bit**:删表留空位,旧 ID 永不复用。`AGENTS.md` §13,[bit-storage-and-table-ids.md](../rules/bit-storage-and-table-ids.md)。
- **消息号、事件号**:删掉的号留墓碑,由协议生成器守着。
- **客户端契约**(帧格式、客户端可见 proto):两版服务器共用。`AGENTS.md` §12。
- **Kafka 定向命令与顺序键**:`AGENTS.md` §7 第 2 条,[invariants.md](../rules/invariants.md) §2。

## 6. 判过、不算单向门的

| 项 | 位置 | 为什么不算 |
|---|---|---|
| ~~分工片数 `workshard.Shards = 64`~~ | `go/shared/workshard/workshard.go` | **2026-12-19 起不在这一节,移到 1.13**:它现在同时是邮件、帮会、交易库六张表的哈希分区数,是单向门。原判断(2026-12-11)是「只决定副本之间谁干哪一片,不进主键,不进持久数据」,分区之前成立。(2026-12-13 更正:match 的 `WorkShards = 64` 原来也列在这一行,它先一步成了匹配库九张热表的分区数,移到 1.12。) |
| 资产唤醒频道 `assetop:wake:<player_id % 64>` | `go/shared/assetopwake/wake.go`<br>C++ `cpp/libs/services/scene/player/system/player_landing.h` | Redis 发布订阅,不落盘;唤醒只是提示,丢了行照常按退避重投,只慢不错。改它要 scene 和订阅方在同一次发布里一起换,片数还要和 `workshard.Shards` 一起改(`TestChannelMatchesCpp` 守两端一致)。(2026-12-11 更正:`wake.go` 的注释原来写「上线后不能改」,已改准。) |
| Kafka 分区数 | `cpp/libs/engine/core/node/system/node/node_command_topic.h` | 分区数是寻址的一部分(`partition = node_id % P`),不能原地改,但有换代机制(新建 `_g<N>` topic),见[控制面 topic 分区](./control-plane-topic-partitioning-20260908.md)。 |
| Redis 短暂态分桶:防沉迷账本 16、观战索引 16 | `go/shared/redisslot/login_keys.go`<br>`go/match/internal/logic/spectate_index.go` | 不进持久数据,但改桶数要挑时候:防沉迷账本按连接身份落片,要在登录会话全部排空时改(停服维护),否则跨越改动的会话续期、下线落到别的片上;观战索引的旧成员 ZREM 找不到,要等按分数的定期清理摘掉,期间 L2 配额少算(代码注释写的是停写迁移)。 |
| TiDB 预切的切点与 `merge_option=deny` 属性(`player_store`、`player_audit_outbox`、`role_fence`、收件箱、`player_route`、`writer_slot` 等,做法见[逻辑库水平扩展](./horizontal-scale-logical-db.md) §8.6) | `go/db/cmd/migrate/presplit.go`<br>`go/shared/authoritysql/catalog.go` 的 `PresplitResidentTable`、`DenyRegionMerge`<br>`go/player_inbox/internal/inbox/presplit.go`<br>`go/data_service/internal/store/route_tidb.go` | 只影响写入分散,不参与寻址,随时可以在线再切、再设。(2026-12-11 更正:原文把 `SHARD_ROW_ID_BITS`、`PRE_SPLIT_REGIONS` 也列在这里;这两个选项随非聚簇主键一起去掉了,而主键聚簇与否是单向门,见 1.11。同日补全表名清单。) |
| 发号块大小与缺省步长 | `go/data_service/internal/idissuer/issuer.go` 的 `DefaultBlockSize`、`DefaultStep` | 记录里存的是绝对计数器值,块多大随时可调。 |
| C++ 定时存盘槽 `playerId % 600` | `cpp/libs/services/scene/core/system/redis.cpp` | 运行期的时间槽,进程重启就重排。 |
| 组队节点选择 `playerId % 就绪节点数` | `cpp/libs/services/scene/player/system/player_team.cpp` | 运行期选节点。 |
| SnowFlake `scene_id` 的位布局(17 位 worker、15 位步进、秒级纪元 1773446400) | [invariants.md](../rules/invariants.md) §1 | 场景实例号只在运行期有效。存档里的场景上下文(`PlayerSceneInfoComp`)存的是场景配置号,没有 64 位的实例号。布局仍受不变量 1 约束(不和永久 id 混用)。 |
| 聊天原文保留天数 30 | `go/chat/internal/constants/constants.go` 的 `OriginalRetentionDays` | 可改,要带显式的 TTL 迁移。 |
| 按关键词 grep 命中的业务「不可逆」(墓碑、退款、放弃、换主、封榜等) | 约 90 个文件 | 是操作不可逆,不是参数。 |

## 7. 漏洞分析:两级分片相不相关

**规则(2026-12-08 定)。** 同一个 id 上叠两级分片时,第二级不能直接对 id 取模,要先打散,或者换一个与第一级无关的哈希。「叠」指第二级在第一级的每个桶内部再分:库里再分片、分区里再分工。两个互不嵌套的系统用了相关的函数,不算。

**为什么会出事。** 取模只看 id 的低位。第一级 `id % 64` 把低 6 位相同的 id 放进同一个桶;桶里再 `id % 16`,看的是低 4 位,已经被第一级定死了。于是每个桶只用到第二级的 1 片。

**这次怎么核的。** 用独立的 Python 脚本(不引用仓库代码,自己实现 MixID 与 Mix64),按发号公式造 24 万个 id(地域 1、连续 400 秒、每秒 600 个,再过 MixID),逐对统计联合分布。另外 grep 了全仓的 `PARTITION BY`、按 id 取模的分工、Kafka 分区公式。

嵌套的几对:

| 第一级 | 嵌在里面的第二级 | 结果 |
|---|---|---|
| 存档库 `id % 64` | 发件箱片 `Mix64(id) % 16` | 每个库 16 片全用到,每格 184~287 个(期望 234)。<br>对照:12-08 之前的 `id % 16`,每个库只用到 1 片。 |
| 存档库 `id % 64` | `player_store` 的预切段 `id >> 59` | 每个库 16 段全用到,每格 195~287 个。看的是高位,与落库无关。 |
| 存档库 `id % 64` | 写者闸门槽 | 槽号轮转着取,不按 id。 |
| 目录库 `id % 64` | 路由行分片 `id % 64` | 故意对齐:K = 64 时一个库正好一个行分片,行按打散过的 `player_id` 排,没有追加热点。 |
| 目录库 `id % 64` | 库内其余表 | 都是聚簇主键(2026-12-11 起,1.11),行按主键的值排。同一个目录片里的 id 只是低 6 位取模相同,值仍然均匀散在 [0, 2^63) 上,和取模用的低位不相关。 |
| 任意按 id 分的库 | TiDB 哈希分区 | 全仓只有 `writer_slot` 按槽号一处 `PARTITION BY HASH`。没有按 `player_id` 哈希分区的表(TiDB 对整数列的哈希分区就是取模,那样会和落库相关)。(2026-12-13 更正:匹配库九张热表按 ID 哈希分了 64 区,1.12。`mmorpg_match` 是单库,不按 id 分库,这些表上面没有第一级,不属于这一行说的情形。2026-12-19 再更正:邮件、帮会、交易库有六张表按 `player_id` 哈希分了 64 区,1.13;这三个库同样是全区全服的单库,不按 id 分库,见下面新加的一行。按 id 分库的目录库、存档库里仍然没有按 `player_id` 哈希分区的表,原来的顾虑只对它们成立。) |
| match 热表分区 `id % 64`(2026-12-13) | 后台分工片 `id % 64`、到期恢复车道 `battle_id % 16`、撮合子池 `player_id % K` | 故意对齐:片号就是分区号;车道、子池的模数整除 64 时,一条车道、一个子池正好落在 64/N 个分区里,只读它们。这几项是「选哪几个分区来读」,不是在一个分区里面再分片,不用打散。分区里面只有 TiKV 按主键值的 Region 分裂,看的是整个值,和低 6 位不相关。 |
| 邮件、帮会、交易库六张表的分区 `player_id % 64`(2026-12-19,1.13) | 这些表的后台扫描按 `player_id % 64` 分工(资产指令的重投与终态清理、帮会请求收据与每日计数清理、交易收据确认) | 故意对齐,和上一行同理:片号就是分区号,是「选哪几个分区来读」,不是在一个分区里面再分片,不用打散。三个库都是单库,分区上面没有第一级。 |

不嵌套、判为无害的相关:

- **目录库号和存档库号是同一个函数**(都是 `id % 64`)。两族库互不嵌套。一名玩家依赖的目录片和存档库落在同一个 1/64 上,出故障时受影响的玩家是同一批,不是两批。
- **收件箱片 `Mix64 % 64` 和发件箱片 `Mix64 % 16` 完全相关**(发件箱片号 = 收件箱片号 % 16)。两张表在不同的库,谁也不在谁里面。
- **聊天段 `id % 8`、资产唤醒 `id % 64`、各业务库按 `id % 64` 分工**:都在不按 id 分的单个库或 Redis 里。
- **match 的投榜来源片和结果分工片都是 `battle_id % 64`**:同一个键,不存在一级桶里再分二级。
- **C++ 存盘槽 `id % 600` 和落库 `id % 64` 有公因子 8。** 单个 scene 每个 0.1 秒的槽只碰 8 个库;按秒看,48 个库各少 20%、16 个库各多 60%,每 0.8 秒持平。各 scene 的槽从自己进程启动时数起,相位无关,64 个 scene 叠加后每库每秒在均值的 0.88~1.15 倍之间。不改。总体方案 §7.2 第 1 条原来写的「差不到 ±25%」不准,已更正。

**结论:没有新的同类问题。**

## 8. 各版做了什么

**第一版(2026-12-10)。**

1. **新增金样 `TestCounterLayoutGolden`**(`go/data_service/internal/idissuer/layout_golden_test.go`)。钉住发号计数器的六个常量,并走真实发号路径核第一个号。数字由独立脚本算出:`1<<57 | 26000000<<24 = 144551395691855872`。
2. **新增金样 `TestRankSourceShardGolden`**(`go/match/internal/authority/rank_source_shard_golden_test.go`)。钉住片数 64 和八个 `battle_id` 的片号。
3. **新增金样 `TestAuthTypeNamesGolden`**(`go/login/internal/logic/pkg/auth/auth_type_golden_test.go`)。钉住五个登录方式名的字面值。
4. **更正发件箱片数的改动规则。** `AuditOutboxShards` 的注释(`go/db/internal/playerstore/audit_outbox.go`)和[审计发件箱](./player-audit-outbox.md) §3「16 片」一条原来写「改片数或片号算法要清表」,和同一节「已有的行不用清」对不上。按转发的实际行为改成 §1.6 的三条。`TestAuditShardOf` 的注释同步改了。
5. **更正总体方案 §7.2 第 1 条里 C++ 存盘槽的数字**(§7 最后一条)。结论不变。

**同日,主会话复核。** 把闸门表分区数由 16 改成 64,并同步了 1.8 行(记在进度流水 12-10「换 Fable 5.2 Max 独立复核」一条)。

**第二版(2026-12-11)。** 负责人要求按最标准的做法做完。

1. **复核 16 → 64,保留。** 每笔写事务的第一把锁落在自己那一行槽上,按槽号定位,只进一个分区,分区多了热路径不多花。不带槽号的语句只有登记、退休、换代这些维护操作。64 个槽分 64 区是上限,上线后再调要停写重建,所以上线前取到上限是对的。
2. **新增静态守卫** `tools/scripts/check_launch_irreversible_parameters.py`,单测 `tools/scripts/tests/test_launch_irreversible_parameters.py`,CI 工作流「上线单向门参数守卫」。为什么要它:
   - 16 → 64 那次,总表靠改的人记得来同步。守卫让「改了值没改表」直接红。
   - Go 金样要编译才能跑,而 Go 全模块门禁已经红了两周([自动门禁定案](./smoke-only-defect-gates.md) §2),新的红会淹在旧的红里。守卫是单独一个工作流,不受它影响。
   - 部署脚本和 SQL 里的值(prod 只能 64、闸门表分区数)没有 Go 单测能钉,守卫直接读文本。
3. **去掉行号。** 第一版按「文件:行」写位置,当天 1.8 行的行号就漂了两次。改成文件加符号名,由守卫核文件存在、值没变。
4. **第 4 节各行加了行号**(4.1~4.8),和前三节一样登记进守卫。
5. **§9 写明谁跑、什么时候跑、红了怎么办。**

没有改任何运行时逻辑:新增的是单测、守卫脚本和工作流,其余是注释和文档。

**同日,主键聚簇定案那一轮。** 加了 1.11 行;守卫支持登记次数 0(「不许出现」),用来钉已经去掉的非聚簇写法;§6、§7 各改了一行(记在进度流水 12-11「主键一律改成聚簇」一条)。

**同日补:1.11 的 proto 部分改成扫整棵 `proto/`(守卫的判定 6)。** 第一版只给改过的 8 个 proto 文件各登记 0 次,新加一个 proto 表声明 `OptionTiDBNonclusteredPK` 时守卫不红;迁移时的漂移检查拿 proto 声明去比真实布局,两边都是非聚簇也不报。上线后这张表就再也改不回聚簇。现在 `proto/` 下每个 `.proto` 都核,审过的例外照旧在 REGISTRY 给那个文件登记次数。8 条逐文件登记随之删掉(扫整棵已经包含它们)。

**第三版(2026-12-11)。** 负责人又一次要求按最标准的做法查完、修完。

1. **两处代码注释改准。**
   - `go/shared/assetopwake/wake.go` 原来写「上线后不能改」。实际是改时两端要在同一次发布里一起换,混跑期间只慢不错(§6)。
   - `go/match/internal/authority/rating.go` 原来写「改它等于重写来源表和 outbox」。实际是加片、减片都会让封榜对不上账(1.9)。
2. **1.9 行更正。** 第一版写「按代码读,加片不丢数据」,漏了封榜期间新片号会建出没停写的来源行。
3. **1.7 行写清加桶为什么按代码读不丢行**(桶号不在主键里、查询按 IN 枚举),仍按「永不」对待。
4. **§6 两行改准。** Redis 短暂态分桶改桶数要挑时候;预切与禁止合并的表名清单补全。
5. **补全设计文档要求的分析章节**(`AGENTS.md` §10.4):§11 设计分析、§12 思想分析、§13 步骤分析、§14 没有采纳的做法。§9 的档 1 清单补上 1.11 点名的单测。

**第四版(2026-12-13 落码,12-18 成文)。** 匹配库每场战斗都写的九张表在 TiDB 上改成按 ID 哈希分 64 区,分区数等于后台分工片数。

1. **加了 1.12 行**,守卫登记六条(分工片数、分区声明、九张表的分区列、建表子句、漂移检查、迁移账号白名单)。
2. **§6 的「分工片数」一行去掉 match 的 `WorkShards`**:它原来只管分工,现在进了建表语句。共享包的 `workshard.Shards` 不变。
3. **§7 更正一行、加一行**:原文说全仓没有按 ID 哈希分区的表;分区与分工片、车道、子池的模数是故意对齐的。
4. **§9 的档 1 清单补上 1.12 点名的单测。**

**第五版(2026-12-19)。** 邮件、帮会、交易库同样形状的热表照 1.12 的做法按 `player_id` 哈希分 64 区,分区数用共享的 `workshard.Shards`。

1. **加了 1.13 行**,守卫登记十一条(分工片数、三份分区清单、三处分区声明、三张资产指令表的主键、迁移账号白名单)。
2. **§6 的「分工片数」一行划掉,移到 1.13**:`workshard.Shards` 进了建表语句,不再是随时能改的分工参数。
3. **1.12 行的一处说明改准**:建表前的核对从「表不能有唯一键」放宽成「每条唯一键都含分区列」(`setHashPartitions`),资产指令表带着唯一键 `(player_id, stream, stream_epoch, seq)` 才能分区。
4. **§7 更正一行、加一行**:这三个库是单库,分区与分工片故意对齐。
5. **§9 的档 1 清单补上 1.13 点名的单测。**
6. **同日复核后守卫登记从十一条变成十四条**:三个库的分区列各提成常量 `hashPartitionColumn`,分区声明和 `workshard.Filter.From` 都用它(分工用的列不是分区列时不列分区,见 `docs/design/horizontal-scale-logical-db.md` §8.7 的漏洞分析),守卫各钉一条。

**第六版(2026-12-21)。** 好友申请表、交易合同表分不了区,改成把片号存成一列(`work_shard`)放在后台索引最前面(`docs/design/horizontal-scale-logical-db.md` §8.7「分不了区的表:片号列打头的索引」)。没有新增一行:存下来的片号用的还是 `workshard.Shards`,只是这个常量多了两处落进持久数据的地方。

1. **1.13 行补登这两处**,守卫登记从十四条变成十六条(两处写片号的语句各钉一条)。
2. **1.13 行的改法栏改准**:好友库原来写的是「只是跟着换分工片数」,现在好友申请表存着片号,改片数要先回填;片数只能加不能减。
3. **§9 的档 1 清单补上这两处点名的单测。**

**第七版(2026-12-22)。** 同一个做法用到帮会历练两张、追杀令、邮件、支付两张(`docs/design/horizontal-scale-logical-db.md` §8.7「其余几张照此办理(2026-12-22)」)。还是同一个常量,只是落进持久数据的地方更多。

1. **1.13 行补登六张表的七处写入**,守卫登记从十六条变成二十二条(支付两张在同一个文件里,合成一条、要求恰好两处)。
2. **1.13 行的改法栏改准**:要先回填的表从两张变成八张。
3. **§9 的档 1 清单补上点名的单测。**

**第八版(2026-12-22 同日)。** 历练大厅、帮战对局行、生死状入账闸门原来只增不减,现在到期清理(`docs/design/horizontal-scale-logical-db.md` §8.7「只增不减的表要有保留期」)。清理按时刻找行,索引要有片号打头,所以这三张表也存一列片号。

1. **1.13 行补登三处写入**,守卫登记从二十二条变成二十五条。
2. **1.13 行的改法栏改准**:要先回填的表从八张变成十一张。
3. **§9 的档 1 清单补上点名的单测。**

## 9. 执行步骤:谁跑、什么时候跑、红了怎么办

分档按[自动门禁定案](./smoke-only-defect-gates.md) §5。

| 档 | 检查 | 谁跑 | 什么时候 | 红了怎么办 |
|---|---|---|---|---|
| 0 | 静态守卫:`python3 tools/scripts/check_launch_irreversible_parameters.py` | CI 工作流「上线单向门参数守卫」自动跑。Claude Code 改了表里任何一行涉及的文件之后,在本机也跑一次。 | 每次推 `main`、每个 PR;本机是改完当场。 | 输出会点名是哪一行、哪个文件。上线前:代码、总表那一行、金样、守卫的登记表四处一起改。上线后:先看那一行的「真要改得做什么」,写「永不」的把改动撤回。 |
| 0 | 守卫自己的单测:`python3 -m unittest discover -s tools/scripts/tests -p 'test_launch_irreversible_parameters*' -v` | 同上(工作流第一步)。 | 同上。 | 说明守卫脚本或用例写错了,交回 Claude Code 改。 |
| 1 | 下面清单里的 Go 金样与各行点名的单测、C++ `MixGuidMatchesGoGolden`、部署合同测试 | Gemini(带低核参数) | 提交前跑改过的模块;上线前全套跑一遍。 | 保留首错原文交回 Claude Code。不许只改金样里的字面值让它变绿:字面值要和总表那一行一起改,而且只在上线前。 |
| 1 | 推送之后看这次提交的 CI | 推送的那一方 | 每次推送之后 | 红了先修,再做别的。 |

档 1 的清单:

- `go/shared`:`go test ./placement/ ./dirshard/ ./idsegment/ ./playername/ -count=1`;`go test ./authoritysql/ -run 'WriterSlot|TestPresplitByScatteredIDActsOnTiDBOnly|TestSchemaAcceptsMatchHashPartitions|TestKeepPartitionRegionsApartSetsMergeAllow' -count=1`
- `go/data_service`:`go test ./internal/idissuer/ -run 'TestCounterLayoutGolden|TestClock_FloorAppliesHoweverFarAhead' -count=1`;`go test ./internal/store/ -run 'TestAuditShard|TestRouteBootstrapDDLContract|TestRouteShardModulusProbeDiscriminates|TestOpenShardPoolsVerifiesDirectoryShard|TestGlobalTableDDLContract' -count=1`
- `go/db`:`go test ./internal/playerstore/ -run 'TestAuditShardOf' -count=1`;`go test ./internal/logic/pkg/proto_sql/ -run 'TestRegisteredTableSchemaContract' -count=1`
- `go/schemamigrate`:`go test ./ -run 'TestDriftReportsPrimaryKeyLayoutMismatchOnTiDB|TestStaleNonclusteredTableIsManualOnTiDB|TestHashPartition|TestUpThenStopsAtManualItems' -count=1`(2026-12-19 把其中一段从 TestHashPartitions 缩成前缀 TestHashPartition,连 1.13 的 `TestHashPartitionAllowsUniqueKeyContainingTheColumn` 一起跑)
- `go/match`:`go test ./internal/authority/ -run 'TestRankSourceShardGolden|TestHotTablePlacementMatchesTableProtos|TestWorkShardScanReadsOnlyOwnedShards|TestModuloSourceReadsOnlyMatchingPartitions' -count=1`
- `go/player_inbox`:`go test ./internal/inbox/ -run 'TestRowShard|TestMix64MatchesSplitMix64|TestCheckRowShard' -count=1`
- `go/chat`:`go test ./internal/authority/ -run 'TestWorldStreamKeyShardsBySender' -count=1`
- `go/guild`:`go test ./internal/data/ -run 'TestGuildNameNorm' -count=1`
- `go/login`:`go test ./internal/logic/pkg/auth/ -count=1`(含 `TestAuthTypeNamesGolden`)
- C++:`bag_test.exe --gtest_filter=GuidSegmentClientTest.MixGuidMatchesGoGolden`
- 部署闸:`pwsh -NoProfile -File tools/scripts/tests/logical_db_deploy_contract.tests.ps1`
- 1.13(2026-12-19 加;要先跑协议生成,生成之前 `TestHashPartitionsMatchTableProtos` 会红,见 `docs/PROGRESS.md` 同日条目):`go/shared` 下 `go test ./workshard/... -count=1`;`go/mail`、`go/guild`、`go/trade` 各自目录下 `go test ./internal/data/ -run 'TestHashPartitionsMatchTableProtos|TestPartitionedTableStatementsReadOnePartition|TestOwnedScansReadOnlyOwnedPartitions' -count=1`
- 1.13 存成列的片号(2026-12-21 加;同样要先跑协议生成):`go/shared` 下 `go test ./workshard/ -run 'TestSQLShardColumnFilter' -count=1`;`go/trade` 下 `go test ./internal/data/ -run 'TestCommerceWritesShardAndFillSettledMs|TestCommerceShardedReadsCarryTheShardColumn' -count=1`;好友那一条要真库,`go/friend` 下带一次性 MySQL 的 `go test ./internal/data/ -run 'TestSweep_' -count=1`(门控变量见该包测试文件头)
- 1.13 存成列的片号(2026-12-22 补):`go/guild` 下 `go test ./internal/data/ -run 'TestActivityStatementsShape' -count=1`;`go/mail` 下 `go test ./internal/data/ -run 'TestSweepQueriesPutShardFilterBeforeLimit|TestInboxCandidatesEnterEachIndexByEquality' -count=1`;`go/payment` 下 `go test ./internal/data/ -run 'TestInsertsWriteTheWorkShard|TestDueScansFollowTheIndexOrder|TestShardSpansCoverEveryShardOnce' -count=1`。这几条不连库、不依赖重新生成协议
- 1.13 存成列的片号(2026-12-22 同日又补;要真库,而且要先跑协议生成):`go/guild` 下 `go test ./internal/data/ -run 'TestAssetTablesShape|TestPurgeSettledRows_DeletesOnlyRowsPastRetention|TestTiDBDueLobbyIsHandledByOneReplica|TestTiDBEndedTrialIsPurgedAsAWholeAfterRetention' -count=1`(门控变量 `GUILD_TEST_MYSQL_DSN`)

**以后新增一个分片常量或哈希函数时**,只要它的结果写进主键、索引或对外的 id:

1. 在本表加一行,五栏写全。
2. 在守卫的登记表里加它的条目(值写死在正则里)。不加,守卫会红。
3. 配一条字面金样:期望值用独立脚本算,不引用被测常量。
4. 按 §7 的规则核它有没有嵌在另一级 id 分片里面。嵌了,就先过 `Mix64`。

**守卫挡不住的。**

- 它只看文本。值没变但含义变了(例如换了一个同名函数的实现),要靠金样单测。
- 它不知道库里实际存的是什么。部署时填错参数由部署闸和建池探针挡。
- 登记表里没有的单向门它不知道。新增时靠上面第 1、2 步;漏了的话两处都没有,守卫不会红。
- 两级分片相不相关要按语义判断,它不核。新增时靠上面第 4 步。

## 10. Java 版

Java 版的库表布局自己定(`AGENTS.md` §12),常量不必和本仓相同。但它同样有自己的单向门:收件箱片、发件箱片、流水分桶、写者槽、发号布局、账号前缀、名字归一化。Java 仓 `PARITY.md` 已登记待做:整理同样一张表,没有字面金样的补上,按 §7 的规则核两级分片,配同样的静态守卫。

两版必须相同的只有客户端契约里的几项:`auth_type` 名(§3.3)、proto 字段号、tip 码。

## 11. 设计分析

**三样东西,各管一件事。**

| 东西 | 管什么 | 为什么只能由它管 |
|---|---|---|
| 总表(本文) | 为什么定死、真要改得做什么 | 这两栏只能写成文字,代码里放不下 |
| 金样单测 | 值和算法在运行时没变 | 要编译,能核函数的实际输出,例如 `MixID` 的 14 个样本、发号的第一个号 |
| 静态守卫 | 表和代码对得上,守卫本身还在 | 不编译、秒级;Go 以外的文件(C++、PowerShell、SQL)也能核 |

**守卫怎么钉值。**

- 登记表每条是(行号、文件、正则、次数)。值写进正则本身,例如 `const RouteRowShards uint32 = 64\b`。
- 不先按常量名取值再比较:那样要给 Go、C++、PowerShell、SQL 各写一个解析器,正则只要文本。
- 数次数,不只看「出现过」:
  - 同一个值在两个文件各有一份时,两份都要钉。例如闸门表的 `CHECK(slot<64)` 和分区子句,`catalog.go`、`gateway_tables.sql` 里各一份。
  - 次数 0 表示「不许出现」,钉已经去掉、不许回来的写法(1.11 手写建表语句里的 `NONCLUSTERED`)。
- 有一处不按文件登记:proto 里的非聚簇选项由判定 6 扫整棵 `proto/`。只钉改过的几个文件时,新加的表声明非聚簇不会红。
- 写法变了导致误报时放宽正则,但不能把值从正则里拿掉(脚本头注释写了)。

**表和登记表怎么互相覆盖。** 用行号做连接键:表的每一行都要有登记,每条登记的行号表里都要有,登记的文件表里那一行要写着。新加一个单向门,只改表或只改登记表都会红。

**为什么核「表里点名的单测还在」。** 把红的金样删掉是最省事的「修绿」。守卫把表里写在反引号里、以 Test 开头的名字都在 `go/` 下找一遍,删了或改了名就红。

**为什么不写行号。** 行号几小时就漂;值由守卫核,位置写文件加符号名就够找。

**为什么单独一个工作流。** Go 全模块门禁当时红了两周,新的红会淹在旧的红里。每个守卫一个工作流是仓里的现成做法(`docs-repo-paths.yml`),失败原因不混。

**两级分片的规则怎么落地。** 规则(§7)要按语义判断,守卫核不了。它落在新增步骤的第 4 步(§9)和 `docs/rules/invariants.md` §6 的指引里,新增分片函数时逐条过一遍。

## 12. 思想分析

1. **判单向门看后果,不看注释怎么写。** 注释写着「上线后不能改」的(资产唤醒频道)可能只是要两端一起发布;没写的(登录方式名、名字归一化公式)可能才是真的改不了。所以盘点按 §0 的三条后果判,逐条读代码,不按关键词收录。
2. **单向门要有字面值的守卫。** 用被测常量拼期望值的单测,常量一改它跟着改,等于没守。所以金样的期望值用独立脚本算,守卫的正则写死值。
3. **改一个单向门要四处一起动。** 代码、总表那一行、金样、守卫登记表。任何一处单独改都应该红,「忘了同步」在提交时就暴露,不靠人记。
4. **上线后要停写才能改的值,上线前就取到够用的上限。** 闸门表分区 16 → 64 就是这样定的:「到时候再调」在上线后等于一次停写重建。
5. **能静态核的不留给编译期,能编译期核的不留给运行期。** 和[自动门禁定案](./smoke-only-defect-gates.md)的分档一致:守卫是 0 档,金样是 1 档。
6. **同一个 id 上叠两级分片,第二级先打散。** 这是 12-08 发件箱片号问题的一般化,写进 §7,新增时要核。

## 13. 步骤分析

顺序有依赖,不能倒过来:

1. **先盘点。** 按任务给的范围加关键词 grep(约一百个文件)找候选,逐条判断是不是单向门。不知道全集,就没法判断守卫覆盖全了没有。
2. **再分档。** 按后果分永不、只加、重建、可改(§0)。分档决定「真要改得做什么」那一栏,也决定守卫要钉多死。
3. **再核守卫。** 逐条看有没有字面金样、部署闸、CHECK、建池探针、落库记录。这一步查出三处没有字面金样:发号布局、投榜来源片、登录方式名。
4. **补金样。** 金样不依赖总表,先补。期望值用独立脚本算。
5. **核两级分片。** 用独立脚本造 id 统计联合分布(§7)。要在写表之前做:查出问题的话,表里的值会变。
6. **写表。**
7. **加静态守卫。** 它以表为输入,所以放在表之后;它的单测在临时目录里搭小树,不依赖真仓库。
8. **接 CI,写明谁跑、何时跑、红了怎么办(§9)。** 负责人是纯 AI 开发,没人顺手看结果,没人读的检查等于没有。

## 14. 没有采纳的做法

| 做法 | 为什么不采纳 |
|---|---|
| 只靠 Go 金样单测,不加静态守卫 | 要编译;Go 全模块门禁当时红了两周,新的红会淹在旧的红里。部署脚本和 SQL 里的值(prod 只能 64、闸门表分区数)没有 Go 单测能钉。 |
| 守卫写成 Go 的 `_test.go` | 一样要编译整个模块,一样进那个红着的门禁。Python 守卫和仓里其它静态守卫是同一套做法。 |
| 把单向门常量收拢进一个共享包,各处引用 | 值散在多个 Go 模块和 C++、PowerShell、SQL 里,跨语言收不拢。Go 模块之间收拢要动 `go.mod` 依赖和大量调用点,换来的只是 Go 一侧的集中;守卫已经能核文本一致。 |
| 从代码里的标注生成总表 | 表里最有用的是「为什么定死」「真要改得做什么」两栏,只能人写。把文字搬进代码注释,改的时候更难看全。 |
| 在每个常量旁边加机器可读的标记,守卫收集标记 | 标记被连同值一起删掉时,守卫只看到少了一个,不知道该有几个;要有中心登记表才知道全集。还要为每种语言的注释写法写解析。 |
| 表里写 `文件:行` | 第一版这么写,当天就漂了两次。 |
| 守卫按常量名取值再比较 | 要为每种语言写解析器;值写死在正则里更简单,写法变了放宽正则即可。 |
| 守卫只看「出现过」,不数次数 | 钉不住「两个文件各一份都要改」(闸门表)和「不许再出现」(1.11)。 |
| 并进已有的日志文案守卫工作流 | 失败原因混在一起不好定位。 |
| 闸门表分区数保持 16,压测说不够再调到 64 | 上线后再调要停写重建这张表。64 个槽分 64 区已是上限;热路径按槽号只进一个分区,分区多了不多花。 |
