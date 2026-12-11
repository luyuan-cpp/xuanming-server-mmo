package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"regexp"
	"shared/authoritysql"
	"shared/dirshard"
	"shared/rolefence"
	"sort"
	"strings"
	"time"
	"unicode"

	dbpb "proto/common/database"
	dbopts "proto/db"

	"github.com/luyuancpp/proto2mysql"
	"github.com/zeromicro/go-zero/core/logx"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// data_service 的表结构只有一个真源:
// proto/common/database/rollback_database_table.proto。建表 / 补列走
// proto2mysql.CreateOrUpdateTable,与 go/db 的 zone 库同一套机制。
//
// 表放在哪个逻辑库(docs/design/horizontal-scale-logical-db.md §1、§5.1):
//   - 目录 K 片(directoryTableMessages):账号、玩家、名字目录和路由。K=1 时库名就是基名,否则 <base>_00..。
//   - 流水库 <base>_ledger(ledgerTableMessages):transaction_log、player_snapshot、rollback_audit_log,写入量大,不和目录抢闸门和写入;
//     GM 回收的 gm_recall_batch、gm_recall_op、gm_recall_seq、gm_recall_source 和护栏副本 role_fence 也在这里。
//
// 每个逻辑库自带一份写者闸门表。
//
// 本包**不再**手写任何 CREATE TABLE。历史上 snapshot_store / transaction_log_store
// 各自手写 DDL,已经与 proto 漂移过三次(rollback_audit_log 多一列、transaction_log
// 列名不同、player_snapshot 在 zone 库与全局库各有一份)。手写 DDL 的例外有两类,
// 各自的理由写在对应的常量注释里:
//   - bootstrapTables 清单里的表:整表预建,之后不再交给 proto2mysql 同步,只做形状守卫,守卫的事实源都是 proto。
//     写者闸门表、账号与目录分片表的理由见 bootstrapTables 和各自建表常量的注释;
//     player_name、player_name_owner:proto 字段都有同名列 + 单列唯一键;
//     路由表 player_route / zone_merged_into / zone_merge_history / route_meta
//     (docs/design/player-route-mapping-durability-proposal.md §3.2、§15、§16;2026-10-19 补 proto,取代原手写的 routeTableShapes):
//     proto 字段都有同名列 + 主键列序等于 proto 的 OptionPrimaryKey(assertRouteTableShapes)。
//   - nullableUniqueKeys 清单里的可空唯一列(player_snapshot.snapshot_guid_nz +
//     uk_snapshot_guid_nz):表仍全程由 proto 驱动,只在同步之后**追加**一列 + 一个键。

// PlayerNameTableName 玩家名字注册表名(与 proto OptionTableName 一致)。
//
// 这张表是"名字全服唯一"的唯一真源(设计 docs/design/guild-phase2/03-names.md §3.0):
// zone 库 player_database.profile_component 与账号里的 AccountSimplePlayer.name 都只是
// 只读副本,可能缺失,读侧一律回源 BatchGetPlayerName。所以它只能放目录 —— 按 name_norm 分片,
// 同一个名字只落在一片上,主键照样兜住全服唯一;每个 zone 一份就退化成"区内唯一",跨区必然重名。
const PlayerNameTableName = "player_name"

// PlayerNameOwnerTableName 是玩家名下名字的索引表名,放玩家分片。BatchGetPlayerName 按玩家读它,不做全分片扫描;
// 两边不一致时以 player_name 为准(docs/design/horizontal-scale-logical-db.md §5.5)。
const PlayerNameOwnerTableName = "player_name_owner"

// playerNameBootstrapDDL 必须手写,而且后果是硬约束。
//
// proto2mysql 把 proto string 一律渲染成 MEDIUMTEXT,而 player_name 的主键恰好建在
// string 列 name_norm 上 —— TEXT 列上建无前缀主键 / UNIQUE KEY 会被 MySQL 以 1170 拒掉。
// "名字全服唯一"这条不变量**只能**由库上的唯一约束兜住:应用层"先查后插"在并发下必漏
// (两个建角请求同时查到"没人占",然后各插一行),所以这张表必须预建成 VARCHAR + 唯一约束,
// 不能交给 CreateOrUpdateTable。
//
// # 为什么主键是 name_norm 而不是 player_id(2026-09-29 用户拍板的根治,审计 #12)
//
// 被争抢的键是"名字"。名字如果只是**二级**唯一索引,Reserve 的重复检查就发生在二级索引上,
// 而二级索引上的插入要申请插入意向锁、要检查后继记录 —— 于是"新记录的主键小于删除标记项原主人"
// 时必然成环(当时号段发的 player_id 都小于存量的 snowflake id,新号抢老角色释放的名字
// 正是这一路,是生产常态而不是罕见交错)。
//
// 2026-09-29 在本机真 MySQL 26.7.0 上跑的探针给出的是实测数据,不是推演
// (全局 REPEATABLE-READ、binlog ROW、innodb_deadlock_detect=ON,每格重复 5 次):
//
//	表结构                                    写法          竞争者都小于原主人  都大于  一大一小
//	PRIMARY KEY(player_id) + UNIQUE(name_norm)  普通 INSERT   5/5 死锁          2/5    5/5
//	PRIMARY KEY(player_id) + UNIQUE(name_norm)  ODKU          5/5 死锁          0/5    2/5
//	PRIMARY KEY(name_norm) + UNIQUE(player_id)  普通 INSERT   5/5 死锁          5/5    5/5
//	PRIMARY KEY(name_norm) + UNIQUE(player_id)  **ODKU**      **0/5**           0/5    0/5
//
// 也就是说:**"名字当聚簇主键" + "ODKU" 两个条件缺一不可**,合起来才是 0/15 全清;
// 只改写法(旧结构 + ODKU)在生产常态那一路仍然 5/5 成环。
//
// 原理:聚簇索引上撞同键的删除标记记录走的是 row_ins_must_modify_rec → 原地改写
// (row_ins_clust_index_entry_by_modify),取的是 LOCK_X + LOCK_REC_NOT_GAP(**不带间隙**),
// **根本不申请插入意向锁** —— 没有插入意向锁,就没有"插入意向锁被对方排队中的请求挡住"这条边。
//
// 表上现在只有这一个键:player_id 的唯一性搬到了玩家分片的 player_name_owner(目录分片之后两者不在一个库,
// 二级键保不住"一个角色只登记一个名字")。上面最后一行实测时表上还有 UNIQUE(player_id),去掉之后没有重测;
// 少一个索引只少一条取锁路径,原先那两形"同一个 player_id 上并发写不同名字"的环随之消失。
//
// TiDB 上主键同样聚簇:2026-12-11 起显式写 `/*T![clustered_index] CLUSTERED */`(此前是 NONCLUSTERED 加 SHARD_ROW_ID_BITS,
// 改的理由见 docs/design/horizontal-scale-logical-db.md §8.6),"名字是聚簇键"在两种库上都成立。TiDB 没有间隙锁与插入意向锁,
// 上面那三类形状按官方文档本来就不存在(**未在 TiDB 上实测**)。聚簇属性建表后改不了,旧布局的库清库重建。
//
// COLLATE=utf8mb4_bin 见下;主键建在 name_norm 上之后,它同时决定"库认为哪两个名字是同一个主键"。
//
// COLLATE=utf8mb4_bin 是刻意的:NFKC 归一与大小写折叠全部在 Go 侧完成(go/shared/playername
// 的 Normalize),结果落进 name_norm 列,库只做逐字节比较。若改成 utf8mb4_unicode_ci,库会把
// 一批 Go 认为不同的字符判等,于是出现"库说撞名、Go 说不撞"的死结:玩家换成一个在规则包看来
// 毫不相干的名字仍被 1062 拒绝,而服务端给不出任何能解释给玩家听的理由。
//
// 列宽:name VARCHAR(64)、name_norm VARCHAR(191)。MySQL 的 VARCHAR(N) 按**字符**计而非字节,
// 两者都远超规则包的结构上限 playername.StructuralMaxRunes(32 个码点)。191 是 utf8mb4 时代
// 767 字节索引上限留下的安全长度,唯一键直接覆盖整列,不需要写前缀索引。
//
// 预建之后**不能**再对本表跑 CreateOrUpdateTable(proto2mysql 会把
// VARCHAR 判成与 MEDIUMTEXT 不兼容而 MODIFY COLUMN,重新撞 1170),所以迁移
// 对它只做"proto 每个字段都有同名列"的漂移检查。列注释 pb:N 与 proto2mysql 生成列同格式,
// 日后的迁移工具仍能按字段号识别列。
//
// 改了 rollback_database_table.proto 里的 message player_name,就必须同步改这里,
// 否则启动期的 assertColumnsPresent 会直接拒绝迁移(这正是它存在的意义)。
//
// bound_ms 是「预留 → 绑定」状态机(PlayerNameStore.Bind,docs/design/guild-phase2/03-names.md §3.4a):
// 0 = 预留态,Reserve 不写这一列,靠 DEFAULT 0 落成预留。2026-11-06 加列;项目未上线,不给旧库补列,
// 旧库重建(CREATE TABLE IF NOT EXISTS 不改已有表,NewPlayerNameStore 核到缺列拒绝建 store)。
const playerNameBootstrapDDL = "CREATE TABLE IF NOT EXISTS `player_name` (\n" +
	"  `player_id` bigint unsigned NOT NULL DEFAULT 0 COMMENT 'pb:1',\n" +
	"  `name` VARCHAR(64) NOT NULL DEFAULT '' COMMENT 'pb:2',\n" +
	"  `name_norm` VARCHAR(191) NOT NULL COMMENT 'pb:3',\n" +
	"  `created_ms` bigint unsigned NOT NULL DEFAULT 0 COMMENT 'pb:4',\n" +
	"  `bound_ms` bigint unsigned NOT NULL DEFAULT 0 COMMENT 'pb:5',\n" +
	"  `held_until_ms` bigint unsigned NOT NULL DEFAULT 0 COMMENT 'pb:6',\n" +
	"  PRIMARY KEY (`name_norm`) /*T![clustered_index] CLUSTERED */\n" +
	") ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin" +
	" COMMENT='player_name';"

// playerNameOwnerBootstrapDDL 手写的理由同 player_name:name_norm 要和 player_name 同列型、同排序规则。
// 主键 player_id 是"一个角色只登记一个名字"的全部实现,写入顺序见 PlayerNameStore.Reserve。
const playerNameOwnerBootstrapDDL = "CREATE TABLE IF NOT EXISTS `player_name_owner` (\n" +
	"  `player_id` bigint unsigned NOT NULL COMMENT 'pb:1',\n" +
	"  `name_norm` VARCHAR(191) NOT NULL COMMENT 'pb:2',\n" +
	"  `name` VARCHAR(64) NOT NULL DEFAULT '' COMMENT 'pb:3',\n" +
	"  PRIMARY KEY (`player_id`) /*T![clustered_index] CLUSTERED */\n" +
	") ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin" +
	" COMMENT='player_name_owner';"

// ── 映射持久化的路由表(第 1a 批,docs/design/player-route-mapping-durability-proposal.md §3.2)──────
//
// 为什么也走手写 DDL:要可空列、二级索引与 CHECK,而 proto2mysql 把 string 渲染成
// MEDIUMTEXT、标量一律 NOT NULL DEFAULT 0(TEXT 列不能做无前缀主键,MySQL 错误 1170)。列漂移守卫的事实源是
// proto/common/database/rollback_database_table.proto 的同名 message(routeTableMessages):它们进 TableMessages
// 只为表名守卫,同步循环跳过它们,形状由 ensureRouteTables 守。改了 DDL 就要同步改 proto,反之亦然。
// 四张表每列的注释 pb:N 都等于 proto 字段号(route_store_test 的 TestRouteBootstrapDDLContract 钉住):player_route 的
// pb:1..10 是第 1a 批预留的(route_shard 是 10,player_id 仍是 1;pb:5 原是 frozen_run_id,已删,proto 里 reserved);zone_merged_into、
// route_meta 是 2026-10-20 补 proto 时按列序新定、同时补进 DDL 的;zone_merge_history 是 2026-11-11 新建,DDL 与 proto 同批写。
// CREATE TABLE IF NOT EXISTS 不改已存在的表,所以补注释前建过表的库列上仍没有这些注释:形状守卫只按列名比对,
// 不受影响;项目尚未上线,只是这类库的 SHOW CREATE TABLE 与新建库差在列注释上。
//
// 读写只在 route_store.go(RouteStore);表名常量也在那里。TiDB 上的预切与防合并在 route_tidb.go(PrepareTiDB)。
//
// TiDB 热点(登记在 docs/design/global-data-layer-tidb-decision.md §4 / §6,MySQL 上不存在),2026-10-12 G1a
// (提案 §11.2「第 1a 批热点修复」)在建表前改形:
//   - player_route 主键改为聚簇 (route_shard, player_id),route_shard = player_id % 64;二级索引都带片前缀。
//     号段发的 player_id 在每个 login 段内严格递增,只按 player_id 排序的主键 / 索引在开服首日始终只写同一个尾部
//     Region(首日数据量到不了按大小分裂的阈值);带片前缀之后每条索引是 64 条尾部(idx_route_home 每 zone 64 条)。
//     模数 2026-10-13 按容量模型(docs/design/capacity-model-hok-scale.md §4.1)由 16 改为 64,见 placement.RouteRowShards。
//   - 只有片前缀、不预切,在 TiDB 上等于没做(空表只有 1 个 Region):预切由 `route_tool tidb-prepare` 显式执行,
//     因为按 zone 预切需要真实 zone 清单,迁移拿不到;TRUNCATE / BR 恢复后也要重跑。
// 聚簇属性建表后不能再改(TiDB),所以这些都只能在任何环境建表之前定;MySQL 上 InnoDB 主键本来就聚簇,
// /*T![clustered_index] CLUSTERED */ 只是注释,行为与容量都不变。
//
// 排序规则显式写出(COLLATE=utf8mb4_bin、ascii 列 COLLATE ascii_bin):只写 CHARSET 时 MySQL 默认
// utf8mb4_0900_ai_ci / ascii_general_ci,TiDB 默认 utf8mb4_bin / ascii_bin,两种引擎的比较语义会不同;
// 这些列都是标识符或排障 JSON,逐字节比较才是正确语义。

// playerRouteBootstrapDDL 每个玩家一行:home 与落点同行,单行原子。
// 两列都是 NULL = 「真的没有记录」(提案 §3.2 末)。rev 本行任何列变化 +1,是行版本。
// 时间戳一律取库时钟(route_store.go 的 dbNowMsSQL)。
//
// route_shard 由应用按 placement.RouteRowShard 算出并绑定(不用生成列:TiDB 不支持 ALTER 加 STORED 生成列,
// 生成列进聚簇主键与 Dumpling / Lightning 的行为都未核实)。chk_route_shard 把它钉成 player_id % 64:
// **player_id 的唯一性现在靠这条 CHECK**(主键 (route_shard, player_id) 只在 route_shard 由 player_id 唯一决定时
// 才等价于「player_id 唯一」),所以 RouteStore 建池时实测它生效(probeRouteShardCheck),不生效就拒绝建 store。
// 其中的 64 与 placement.RouteRowShards 必须一致(route_store_test.go 钉住);任何环境建过表之后都不可改。
// HEAD(d5cbb8a8e)按 % 16 提交过:CREATE TABLE IF NOT EXISTS 不会改已有的表,按 16 建过表的库要先人工 DROP
// 全部路由表再迁移(同 playerRouteG1aShapeHint 的做法;形状守卫只查列名与主键,认不出旧模数)。
//
// 两条二级索引显式写出尾部 player_id:InnoDB 本来就会追加主键列、TiDB 非唯一索引也带 handle,写出来是为了让
// 键集翻页的游标 (route_shard, player_id) 在两种引擎上语义一致,不增加存储。
// 聚簇表不能再用 SHARD_ROW_ID_BITS / PRE_SPLIT_REGIONS(那是 NONCLUSTERED 表打散 _tidb_rowid 用的)。
const playerRouteBootstrapDDL = "CREATE TABLE IF NOT EXISTS `player_route` (\n" +
	"  `route_shard` tinyint unsigned NOT NULL COMMENT 'pb:10',\n" +
	"  `player_id` bigint unsigned NOT NULL COMMENT 'pb:1',\n" +
	"  `home_zone` int unsigned NULL COMMENT 'pb:2',\n" +
	"  `storage_id` int unsigned NULL COMMENT 'pb:3',\n" +
	"  `placement_version` bigint unsigned NULL COMMENT 'pb:4',\n" +
	"  `rev` bigint unsigned NOT NULL COMMENT 'pb:6',\n" +
	"  `updated_by` varchar(96) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '' COMMENT 'pb:7',\n" +
	"  `created_at_ms` bigint unsigned NOT NULL COMMENT 'pb:8',\n" +
	"  `updated_at_ms` bigint unsigned NOT NULL COMMENT 'pb:9',\n" +
	"  PRIMARY KEY (`route_shard`, `player_id`) /*T![clustered_index] CLUSTERED */,\n" +
	"  KEY `idx_route_home` (`home_zone`, `route_shard`, `player_id`),\n" +
	"  KEY `idx_route_storage` (`storage_id`, `route_shard`, `player_id`),\n" +
	"  CONSTRAINT `chk_route_shard` CHECK (`route_shard` = `player_id` % 64),\n" +
	"  CONSTRAINT `chk_route_home` CHECK (`home_zone` IS NULL OR `home_zone` BETWEEN 1 AND 999999),\n" +
	"  CONSTRAINT `chk_route_place` CHECK ((`storage_id` IS NULL) = (`placement_version` IS NULL)),\n" +
	"  CONSTRAINT `chk_route_ver` CHECK (`placement_version` IS NULL OR `placement_version` >= 1),\n" +
	"  CONSTRAINT `chk_route_rev` CHECK (`rev` >= 1)\n" +
	") ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin COMMENT='player_route';"

// zoneMergedIntoBootstrapDDL 是合服映射(源区 → 目标区)的永久记录,契约同 tools/merge_zone/merged_into.go。
// 别名合服之后它是归属解析的真源(placement.MergedZones,docs/design/player-data-tidb-scaling-plan.md §7.1)。
const zoneMergedIntoBootstrapDDL = "CREATE TABLE IF NOT EXISTS `zone_merged_into` (\n" +
	"  `src_zone` int unsigned NOT NULL COMMENT 'pb:1',\n" +
	"  `dst_zone` int unsigned NOT NULL COMMENT 'pb:2',\n" +
	"  `run_id` varchar(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'pb:3',\n" +
	"  `merged_at_ms` bigint unsigned NOT NULL COMMENT 'pb:4',\n" +
	"  PRIMARY KEY (`src_zone`)\n" +
	") ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin COMMENT='zone_merged_into';"

// zoneMergeHistoryBootstrapDDL 是合服 / 撤销合服的历史(提案 §16),只增不改,和 zone_merged_into 一样只在第 0 片。
// 撤销合服会把 zone_merged_into 那一行整行删掉,事后要回答「这个区什么时候、被谁合进过哪个区,又是什么时候撤的」
// 只能靠这张表。写者只有 tools/merge_zone/route_store.go:与映射行的插入 / 删除在同一个事务里追加一行,
// 历史写不进去映射也不变。操作员账号对它只有 SELECT、INSERT(maintenance_drain.ps1 的 MERGE_ZONE_GRANT),
// 改不了也删不了已有的历史。
//
// 主键 (src_zone, event_seq):event_seq 是这个源区的第几次变更,写者持 route_meta(id=1) 的行锁取最大值 +1,
// 所有写者都串行在那把锁上。不用自增列:TiDB 的自增值跨 tidb-server 不单调,两种引擎上「按号排先后」的口径会不同,
// 按源区编号则两边一样。绕开锁的写者会撞主键而失败,不会静默插成两条同号历史。
// sql_principal 取库侧 CURRENT_USER()(MySQL 账号 32 + 1 + 主机 255 = 288),
// 不取工具自报的身份;at_ms 取库时钟(route_store.go 的 dbNowMsSQL 同口径)。
const zoneMergeHistoryBootstrapDDL = "CREATE TABLE IF NOT EXISTS `zone_merge_history` (\n" +
	"  `src_zone` int unsigned NOT NULL COMMENT 'pb:1',\n" +
	"  `event_seq` bigint unsigned NOT NULL COMMENT 'pb:2',\n" +
	"  `action` varchar(8) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'pb:3',\n" +
	"  `dst_zone` int unsigned NOT NULL COMMENT 'pb:4',\n" +
	"  `run_id` varchar(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL COMMENT 'pb:5',\n" +
	"  `sql_principal` varchar(288) NOT NULL COMMENT 'pb:6',\n" +
	"  `at_ms` bigint unsigned NOT NULL COMMENT 'pb:7',\n" +
	"  PRIMARY KEY (`src_zone`, `event_seq`) /*T![clustered_index] CLUSTERED */,\n" +
	"  CONSTRAINT `chk_merge_history_action` CHECK (`action` IN ('merge', 'unmerge')),\n" +
	"  CONSTRAINT `chk_merge_history_seq` CHECK (`event_seq` >= 1)\n" +
	") ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin COMMENT='zone_merge_history';"

// routeMetaBootstrapDDL 是开关表,单行(id=1):库世代与可写开关。行由迁移种(bootstrapRouteMetaRow,ODKU no-op,
// 已存在不改);writable=0 = 全体映射写者拒写。很少写(只有维护流程经 Catalog 写它),而每次 W1 都普通读 writable(R1)。
var routeMetaBootstrapDDL = authoritysql.CatalogBootstrapStatements()["route_meta"]

// authority 表与路由表同属一个物理事务目标。字段真源为本仓正式 proto，
// 短二进制键、复合唯一键与 CHECK 沿现有预建例外，不交给 MEDIUMTEXT 映射器改形。
// 仅支持 fresh-prestart：已有旧结构缺列时形状守卫拒绝，不自动 ALTER 或清库。
var writerRegistryBootstrapDDL = authoritysql.CatalogBootstrapStatements()["writer_registry"]

var writerSlotBootstrapDDL = authoritysql.CatalogBootstrapStatements()["writer_slot"]

var writerLifecycleReceiptBootstrapDDL = authoritysql.CatalogBootstrapStatements()["writer_lifecycle_receipt"]

var writerDrainRunBootstrapDDL = authoritysql.CatalogBootstrapStatements()["sql_writer_drain_run"]

var writerFreezeTicketBootstrapDDL = authoritysql.CatalogBootstrapStatements()["sql_writer_freeze_ticket"]

var writerMaintenanceReceiptBootstrapDDL = authoritysql.CatalogBootstrapStatements()["sql_writer_maintenance_receipt"]

// moveSentinelBootstrapDDL 是搬库的哨兵表,和闸门表一起预建(tools/dbmove,docs/design/horizontal-scale-logical-db.md §8)。
var moveSentinelBootstrapDDL = authoritysql.CatalogBootstrapStatements()[authoritysql.MoveSentinelTable]

// bootstrapTables 是走手写 DDL 预建、**不**交给 proto2mysql 同步的表:表名 → 建表语句。
//
// 迁移时先逐条执行(全部 CREATE TABLE IF NOT EXISTS,幂等),之后只做形状守卫,事实源都是 TableMessages 里的 proto:
// player_name、player_name_owner 由同步循环查列漂移与唯一键;
// 路由表由 ensureRouteTables → assertRouteTableShapes 按所在逻辑库的路由表清单查列名与主键(同步循环跳过它们)。
// 再加一张这类表 = 在这里加一行 + 在 proto 里加 message + 进 directoryTableMessages / ledgerTableMessages,
// 不要回到 migrateLogicalDB 里加 if 分支;清单化是为了让"哪些表不由 proto 驱动建"这件事只有一处答案。
var bootstrapTables = map[string]string{
	"writer_registry":                 writerRegistryBootstrapDDL,
	"writer_slot":                     writerSlotBootstrapDDL,
	"writer_lifecycle_receipt":        writerLifecycleReceiptBootstrapDDL,
	"sql_writer_drain_run":            writerDrainRunBootstrapDDL,
	"sql_writer_freeze_ticket":        writerFreezeTicketBootstrapDDL,
	"sql_writer_maintenance_receipt":  writerMaintenanceReceiptBootstrapDDL,
	authoritysql.MoveSentinelTable:    moveSentinelBootstrapDDL,
	AccountDirectoryTableName:         accountDirectoryDDL,
	AccountRoleTableName:              accountRoleDDL,
	AccountRoleTradeTableName:         accountRoleTradeDDL,
	AccountRoleTransferTableName:      accountRoleTransferDDL,
	AccountRoleAdmissionTableName:     accountRoleAdmissionDDL,
	AccountRoleTradeHolderTableName:   accountRoleTradeHolderDDL,
	AccountRoleRemovalTableName:       accountRoleRemovalDDL,
	AccountRoleRenameTableName:        accountRoleRenameDDL,
	AccountChannelIdentityTableName:   accountChannelIdentityDDL,
	AccountRoleRefTableName:           accountRoleRefDDL,
	AccountRoleTradableQuotaTableName: accountRoleTradableQuotaDDL,
	AccountDeletionReceiptTableName:   accountDeletionReceiptDDL,
	DirectoryShardTableName:           directoryShardDDL,
	PlayerNameTableName:               playerNameBootstrapDDL,
	PlayerNameOwnerTableName:          playerNameOwnerBootstrapDDL,
	PlayerRouteTableName:              playerRouteBootstrapDDL,
	ZoneMergedIntoTableName:           zoneMergedIntoBootstrapDDL,
	ZoneMergeHistoryTableName:         zoneMergeHistoryBootstrapDDL,
	RouteMetaTableName:                routeMetaBootstrapDDL,
}

// playerRouteG1aShapeHint 是 player_route 形状守卫失败时的处理提示(G1a 改主键之后,本机跑过旧版第 1a 批迁移的库会撞上)。
//
// 挂在表级而不是只挂在主键分支:真实的旧表**没有 route_shard 列**,守卫先查列,会在列检查就返回,只挂主键分支的
// 提示永远走不到。要求 DROP 全部路由表而不是只 DROP player_route:守卫只查列名是否存在、不查多余列与排序规则,
// 旧形状的 route_meta(多出水位与租约四列)、未带 COLLATE 的旧 zone_merged_into 都能静默通过,
// 只 DROP 一张会留下一个「守卫全绿、形状却是混合态」的库。**代码绝不自动 DROP**:表里可能有人要保留的数据。
// (文案里不能出现「改写 player_route」形状的 SQL 动词短语:TestNoPlayerRouteWritesOutsideRouteStore 按字面量匹配。)
const playerRouteG1aShapeHint = "if this is the pre-G1a shape of the 1a batch (no route_shard column / primary key = player_id) " +
	"and the route tables hold no data worth keeping, DROP TABLE player_route, zone_merged_into, route_meta " +
	"by hand, then rerun `data_service -f <yaml> -migrate`; " +
	"the migration never drops them itself (docs/design/player-route-mapping-durability-proposal.md §11.2 G1a)"

// routeTableMessages 是路由表的形状事实源(proto/common/database/rollback_database_table.proto),
// 按表名排序(日志与失败顺序稳定)。它们也在 TableMessages 里(表名守卫),但不由 proto2mysql 建表或同步。
//
// 为什么只守列名与主键、不守类型:CREATE TABLE IF NOT EXISTS 在表已存在时整条跳过,一张被手工改过的
// 存量表(丢了列、换了主键)会一路静默通过启动;而 RouteStore 的写法全部建在「主键 = (route_shard, player_id) /
// src_zone / id」与这些列上,形状不对时 ODKU 撞不到键、判定就会安静地错。
// proto2mysql 的类型映射(string → MEDIUMTEXT、标量 NOT NULL)与这几张表的 DDL 本来就不同,按类型比只会误报;
// 类型、可空与 CHECK 由 DDL 常量和 route_store_test 的 DDL 契约钉住。
func routeTableMessages() []proto.Message {
	return append(shardRouteTableMessages(), &dbpb.ZoneMergeHistory{}, &dbpb.ZoneMergedInto{})
}

// shardRouteTableMessages 是目录每片都有的路由表。zone_merged_into 与 zone_merge_history 只在第 0 片。
func shardRouteTableMessages() []proto.Message {
	return []proto.Message{&dbpb.PlayerRoute{}, &dbpb.RouteMeta{}}
}

func writerAuthorityTableMessages() []proto.Message {
	return []proto.Message{
		&dbpb.SqlWriterRegistry{}, &dbpb.SqlWriterSlot{}, &dbpb.SqlWriterLifecycleReceipt{},
		&dbpb.SqlWriterDrainRun{}, &dbpb.SqlWriterFreezeTicket{}, &dbpb.SqlWriterMaintenanceReceipt{},
	}
}

// assertWriterAuthoritySchema 不补列、不修索引；只确认当前正式契约能够被数据库强制执行。
func assertWriterAuthoritySchema(ctx context.Context, db *sql.DB, dbName string) error {
	return authoritysql.VerifyCatalogSchema(ctx, db, dbName)
}

// routeTableShapeHints 是路由表形状守卫失败时追加在错误后面的处理办法(给人看的);没有登记的表不追加。
var routeTableShapeHints = map[string]string{
	PlayerRouteTableName: playerRouteG1aShapeHint,
}

// isRouteTable 判断一张表是不是路由表(形状由 ensureRouteTables 守,同步循环跳过)。只在迁移期调用。
func isRouteTable(tableName string) bool {
	for _, m := range routeTableMessages() {
		if name, _ := proto2mysql.TableNameFromDescriptor(m.ProtoReflect().Descriptor()); name == tableName {
			return true
		}
	}
	return false
}

// routeTablePrimaryKey 读路由表 message 的 OptionPrimaryKey(逗号分隔 = 联合主键,分量去首尾空白)。
// 没声明、或有空分量,都是 proto 写错了:拒绝迁移,不猜。
func routeTablePrimaryKey(m proto.Message) ([]string, error) {
	md := m.ProtoReflect().Descriptor()
	return primaryKeyFromOption(md.FullName(), md.Options())
}

// primaryKeyFromOption 是 routeTablePrimaryKey 的纯解析部分(单测直接喂构造的 MessageOptions)。
func primaryKeyFromOption(message protoreflect.FullName, opts proto.Message) ([]string, error) {
	raw, _ := proto.GetExtension(opts, dbopts.E_OptionPrimaryKey).(string)
	parts := strings.Split(raw, ",")
	cols := make([]string, 0, len(parts))
	for _, part := range parts {
		col := strings.TrimSpace(part)
		if col == "" {
			return nil, fmt.Errorf("route table message %s declares OptionPrimaryKey %q with an empty component", message, raw)
		}
		cols = append(cols, col)
	}
	return cols, nil
}

// assertRouteTableShapes 对 tables 里的每张路由表查列名(proto 字段都有同名列)与主键列序(= OptionPrimaryKey)。
// 任一不符即 fail-closed:迁移失败,拒绝带着坏形状启动(与 assertColumnsPresent / assertUniqueColumns 同口径)。
func assertRouteTableShapes(ctx context.Context, db *sql.DB, dbName string, tables []proto.Message) error {
	for _, m := range tables {
		name, ok := proto2mysql.TableNameFromDescriptor(m.ProtoReflect().Descriptor())
		if !ok || name == "" {
			return fmt.Errorf("route table message %s declares no OptionTableName", m.ProtoReflect().Descriptor().FullName())
		}
		hint := routeTableShapeHints[name]
		withHint := func(err error) error {
			if hint == "" {
				return err
			}
			return fmt.Errorf("%w; %s", err, hint)
		}
		if err := assertColumnsPresent(ctx, db, dbName, m, name); err != nil {
			return withHint(err)
		}
		want, err := routeTablePrimaryKey(m)
		if err != nil {
			return err
		}
		pk, err := primaryKeyColumns(ctx, db, dbName, name)
		if err != nil {
			return err
		}
		if !sameColumnSequence(pk, want) {
			return withHint(fmt.Errorf("table %s primary key is %v, want %v; it is pre-created by bootstrap DDL "+
				"(schema.go bootstrapTables) and RouteStore's ON DUPLICATE KEY / FOR UPDATE logic is built on that key, "+
				"refusing to start on a table whose key cannot enforce it", name, pk, want))
		}
		logx.Infof("[schema] table %s pre-created by bootstrap DDL; columns and primary key verified against its proto", name)
	}
	return nil
}

// ensureRouteTables 在这个逻辑库的预建表全部执行之后调用(migrateLogicalDB 与 TiDB 用例的测试钩子共用):
// 形状守卫 → 种 route_meta(id=1)。任一步失败整次迁移失败
// (表形状不对时 RouteStore 的判定会安静地错,不能带着它启动)。
// 种行放在形状守卫之后:列不齐时 INSERT 会以列错误失败,文案不如守卫清楚。
func ensureRouteTables(ctx context.Context, db *sql.DB, dbName string, tables []proto.Message) error {
	if err := assertRouteTableShapes(ctx, db, dbName, tables); err != nil {
		return err
	}
	return bootstrapRouteMetaRow(ctx, db)
}

// sameColumnSequence 判断两组列序逐个相等(大小写不敏感:MySQL 列名如此)。
func sameColumnSequence(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range want {
		if !strings.EqualFold(got[i], want[i]) {
			return false
		}
	}
	return true
}

// isBootstrapTable 判断一张表是否由 bootstrapTables 预建。
// 迁移路径与 DDL 契约测试共用这一个判据,免得两处各抄一份表名清单再各自漂移。
func isBootstrapTable(tableName string) bool {
	_, ok := bootstrapTables[tableName]
	return ok
}

// bootstrapUniqueColumns 是 bootstrap 表上"必须存在单列唯一键"的列:表名 → 列名清单。
//
// 为什么需要这张表:bootstrap 路径是 `CREATE TABLE IF NOT EXISTS`,表已存在就整条语句跳过;
// 迁移对 bootstrap 表又只跑 assertColumnsPresent(只比**列名**)。两者叠加的结果是,一张
// 形状不对的既有 player_name(手工建的、从别处导入的、被 `ALTER TABLE ... DROP INDEX` 改过的)
// 能一路静默通过启动检查 —— 而 player_name 的唯一键**就是**"名字全服唯一"这条不变量的全部
// 实现(store 层刻意不做"先查后插",见 player_name_store.go 文件头)。索引没了 = 不变量整条
// 失效,且并发建角重名时零报错,只有玩家互相看到同名才会被发现。
//
// 判据是"**恰好只有这一列、且不带前缀长度**的唯一索引",不是"这一列排在某条唯一索引的第一位":
// UNIQUE KEY (name_norm, player_id) 的 name_norm 也在 SEQ_IN_INDEX=1,但它只保证
// **组合**唯一 —— 每个 player_id 都能再占一次同一个名字,不变量照样是破的。
// PRIMARY KEY 同样满足(NON_UNIQUE=0),单列主键建在 name_norm 上一样能兜住唯一性,故一并接受。
//
// player_name_owner.player_id 是"一个角色只登记一个名字"的全部实现:没有它,Reserve 的 ID 复用检测会静默失效。
var bootstrapUniqueColumns = map[string][]string{
	PlayerNameTableName:      {"name_norm"},
	PlayerNameOwnerTableName: {"player_id"},
}

// schemaReader 允许形状核对使用连接池或在同一物理连接上完成一批只读查询。
type schemaReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// primaryKeyColumns 读一张表主键的列序(按 SEQ_IN_INDEX)。表没有主键时返回空切片、不报错 ——
// "没有主键"是一种要由调用方定性的形状,不是查询失败。
func primaryKeyColumns(ctx context.Context, db schemaReader, dbName, tableName string) ([]string, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT COLUMN_NAME FROM INFORMATION_SCHEMA.STATISTICS
		  WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? AND INDEX_NAME = 'PRIMARY'
		  ORDER BY SEQ_IN_INDEX`, dbName, tableName)
	if err != nil {
		return nil, fmt.Errorf("list primary key columns of %s: %w", tableName, err)
	}
	defer rows.Close()

	var cols []string
	for rows.Next() {
		var col string
		if err := rows.Scan(&col); err != nil {
			return nil, fmt.Errorf("scan primary key columns of %s: %w", tableName, err)
		}
		cols = append(cols, col)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate primary key columns of %s: %w", tableName, err)
	}
	return cols, nil
}

// PlayerSnapshotTableName player_snapshot 表名(与 proto OptionTableName 一致)。
// 唯一列 / 唯一键名要在 store 与真库用例两处引用,集中在这里,不各写一份字面量。
const PlayerSnapshotTableName = "player_snapshot"

const (
	// SnapshotGuidNzColumn 是 player_snapshot 上“去掉 0 之后的 snapshot_guid”可空生成列。
	// nz = non-zero:guid=0 的 GM 行在这一列上是 NULL。
	SnapshotGuidNzColumn = "snapshot_guid_nz"
	// SnapshotGuidUniqueKey 是建在 SnapshotGuidNzColumn 上的唯一键名。
	SnapshotGuidUniqueKey = "uk_snapshot_guid_nz"
)

// ── 可空唯一列:本包第三条手写 DDL 例外(审计 #11 第二步根治)────────────────────────────
//
// 为什么 proto2mysql 表达不了这一条,所以必须手写:
//
//  1. 它要的是**可空**唯一列。proto2mysql 把 proto3 标量渲染成 `NOT NULL DEFAULT 0`,
//     nullable 选项也只去掉 NOT NULL、仍留 DEFAULT 0,而写入路径对未设置的标量一律绑 0 ——
//     直接把 UNIQUE 建在 snapshot_guid 上,第二条 GM 行(guid 恒为 0)就撞键。
//  2. 它要的是**生成列**。proto2mysql 的列只从 proto 字段来,没有"由表达式算出的列"这个概念;
//     而 snapshot_guid_nz 也刻意**不该**进 proto:它不是快照的一个字段,是同一个事实的
//     一种索引形态,进 proto 就会被 C++ / Go 两侧的 message 当成要填的业务字段。
//
// 于是这一条与 playerNameBootstrapDDL 同类(手写 DDL),但形态不同:
// player_name 是**整表**预建、之后不再交给 proto2mysql 同步;player_snapshot 仍然全程由 proto 驱动,
// 这里只在同步之后**追加**一列 + 一个键(纯加法),所以放在 ensureIndexes 之后作为独立一步,
// 而不是把 player_snapshot 塞进 bootstrapTables —— 塞进去会连带停掉它的列同步,proto 以后加字段
// 就再也补不上列了。
//
// 为什么 proto2mysql 的列 / 索引同步不会碰这一列与这个键(2026-09-28 对 v0.2.0 源码逐条核对,
// 单测 TestSnapshotGuidNzSurvivesProtoSync 钉住判据):
//   - 它"永不 DROP COLUMN":buildColumnClauses 只按 proto 字段名 / 列注释里的 `pb:N` 找列,
//     剩下的列收在局部变量 remaining 里、**之后再没有被读过**,既不删也不改。
//   - 所以 snapshotGuidNzColumnDDL 的列注释**绝不能**写成 `pb:N` 开头:那会让它被当成某个 proto
//     字段的列,进而被 CHANGE COLUMN 改名改类型(甚至与真正那一列抢同一个字段号而 ErrSchemaDrift)。
//   - 表已存在时 proto2mysql 一条索引都不建、也不删(schema.go 的 ensureIndexes 头注释就是为此而写)。
//   - ensureIndexes 只 CREATE 缺失的索引:判据 indexCovered 比的是**列名前缀**,
//     "snapshot_guid_nz" 与 proto 声明的 "snapshot_guid" 不相等,既不会把本键误判成
//     idx(snapshot_guid) 的替身(那会让真正需要的索引不被建出来),也不会被它顶掉。
//   - assertColumnsPresent / assertUniqueColumns 只作用于 bootstrapTables 里的表,
//     player_snapshot 不在其中,不会因为"proto 里没有 snapshot_guid_nz"而报错。
//
// # 反向耦合:这条生成列**钉死了** snapshot_guid
//
// 上面论证的是"proto2mysql 不会碰这一列";反过来的一条同样成立,而且更容易踩:
// snapshot_guid_nz 依赖 snapshot_guid,MySQL 从此会拒绝对 snapshot_guid 的 DROP / RENAME
// (ER_DEPENDENT_BY_GENERATED_COLUMN),对它的 MODIFY 也不再能走 INPLACE(退化成拷表)。
// 也就是说本步骤给 proto 侧的 snapshot_guid 字段加了一条新的不可改约束,不处理的症状是某一次 `-migrate` 硬失败。
// 真要改 snapshot_guid 的名字 / 类型时,顺序是:先 DROP INDEX uk_snapshot_guid_nz、
// 再 DROP COLUMN snapshot_guid_nz(即下面的回滚方案两条),改完再跑一次 -migrate 重建。
// 改那个字段的人从 proto 那边也能看到这条约束:proto/common/database/rollback_database_table.proto 的
// player_snapshot 注释(2026-12-07 数据覆写审计 r2 第 5 轮补上)写明了去重靠 uk_snapshot_guid_nz、改列前先删键删列。
//
// # 回滚方案
//
// 生成列与唯一键都是**加法**,回滚只需两条 DROP,一行数据都不丢:
//
//	ALTER TABLE `player_snapshot` DROP INDEX `uk_snapshot_guid_nz`;
//	ALTER TABLE `player_snapshot` DROP COLUMN `snapshot_guid_nz`;
//
// 新旧版本二进制并存(滚动升级窗口)时的行为:
//   - **旧二进制 + 新表结构**:旧版按 `INSERT ... SELECT ... WHERE NOT EXISTS` 去重,插之前
//     先确认这个 guid 不在表里,所以它**不会**违反新加的唯一键;真撞上(与新版写者赛跑)时收到的是
//     1062,旧版把它当普通错误交给消费者重试,重试时 NOT EXISTS 判假、0 行受影响,走"查已存在 id"
//     的分支收敛。既不丢也不重。
//   - **新二进制 + 旧表结构**(DDL 还没跑、或刚刚回滚):新版在建 store 时探测唯一键是否存在,
//     探不到就继续走 NOT EXISTS 那条语句(见 snapshot_store.go 的 InsertSnapshotIfGuidAbsent),
//     去重照旧有效,只是又回到了靠 RR 间隙锁、并因此需要有界 1213 重试的形态。
//
// (2026-10-30 起 id 由应用发号,更早的旧二进制不写 id,不能对着去掉自增的新表跑;这里说的是唯一键这一步本身。)
// 两个方向都安全,所以 DDL 与二进制的上线顺序不需要编排;推荐仍是先 `-migrate` 再滚动发版,
// 好让窗口里尽早只剩一条写路径。
const (
	// snapshotGuidNzColumnDDL 追加可空唯一列。
	//
	// NULLIF(snapshot_guid, 0) 把 GM 行的 0 映射成 NULL;SQL 的唯一键不约束 NULL,
	// 所以 GM 行可以有任意多条,而 source=1 的 C++ 快照按 guid 严格唯一 —— 这正是
	// proto 注释里"UNIQUE 会让第二条 GM 行就撞键"那个障碍的解法。
	//
	// MySQL 保留 STORED：值实打实落盘，沿用既有 DDL；TiDB 的 VIRTUAL 形态在下方单独定义。
	// 代价是 MySQL 手册明确说的 "ADD COLUMN is not an in-place operation for stored columns"
	// —— 这条 ALTER 会**重建整张表**。所以它必须由部署阶段的 `data_service -f <yaml> -migrate`
	// 执行(不设时限),不要指望启动期 AutoMigrate 的 5 分钟(svc.autoMigrateTimeout)够用;
	// 表大时启动路径会超时、三个 store 全置 nil,而 MySQL 侧那条 ALTER 还在继续跑
	// (与 warnIfLegacyTable 描述的是同一种事故形态)。
	//
	// 列注释刻意不是 `pb:N` 开头:见上面那段"为什么同步不会碰它"。
	// snapshotGuidNzExpr 是生成列的表达式,**只写一次**:DDL 由它拼出,建完之后的复核
	// (hasGeneratedColumn)也拿它跟 INFORMATION_SCHEMA.GENERATION_EXPRESSION 比。
	// 各写一份的话,改了 DDL 而忘了改复核,症状是"复核永远通过"。
	snapshotGuidNzExpr = "NULLIF(`snapshot_guid`, 0)"

	snapshotGuidNzColumnDDL = "ALTER TABLE `player_snapshot` ADD COLUMN `snapshot_guid_nz` bigint unsigned" +
		" GENERATED ALWAYS AS (" + snapshotGuidNzExpr + ") STORED" +
		" COMMENT '非 proto 列:NULLIF(snapshot_guid,0),GM 行(guid=0)在此为 NULL,供 uk_snapshot_guid_nz 做可空唯一约束'"

	// TiDB 不支持 ALTER 添加 STORED 列，也不支持生成表达式中的 NULLIF。
	// VIRTUAL 列上的唯一索引仍由数据库约束；CASE 保持零为 NULL、非零 GUID 原值。
	snapshotGuidNzTiDBExpr      = "CASE WHEN `snapshot_guid` = 0 THEN NULL ELSE `snapshot_guid` END"
	snapshotGuidNzTiDBColumnDDL = "ALTER TABLE `player_snapshot` ADD COLUMN `snapshot_guid_nz` bigint unsigned" +
		" GENERATED ALWAYS AS (" + snapshotGuidNzTiDBExpr + ") VIRTUAL" +
		" COMMENT '非 proto 列:零 GUID 映射为 NULL，非零 GUID 由唯一索引约束'"

	// snapshotGuidNzUniqueDDL 建唯一键。必须与列分成两条语句下发:MySQL 对 STORED 生成列的
	// ADD COLUMN 是拷表操作,把建索引并进同一条 ALTER 只会让那次重建更长、失败时更难判断进度。
	snapshotGuidNzUniqueDDL = "ALTER TABLE `player_snapshot` ADD UNIQUE KEY `uk_snapshot_guid_nz` (`snapshot_guid_nz`)"
)

// nullableUniqueKey 描述一条"可空唯一列":一个由表达式算出的生成列 + 建在它上面的唯一键,
// 外加建键之前必须先做的历史去重(唯一键建不上去,ALTER 会以 1062 失败)。
//
// 做成清单而不是在迁移引擎里写 if 分支,理由与 bootstrapTables 相同:
// "哪些表有非 proto 驱动的列与键"这件事只该有一处答案。再加一条 = 在 nullableUniqueKeys 里加一项。
type nullableUniqueKey struct {
	table         string // 表名
	column        string // 生成列名
	columnExpr    string // 生成列的表达式(回读复核时与 GENERATION_EXPRESSION 比,见 hasGeneratedColumn)
	columnStorage string // INFORMATION_SCHEMA.EXTRA 中必须具有的生成列形态
	columnDDL     string // 追加生成列的 ALTER(表已有**形状相符**的此列时跳过)
	indexName     string // 唯一键名
	indexDDL      string // 建唯一键的 ALTER(键已存在时整步跳过)

	// sourceColumn 是生成列的源列;去重按它分组。
	// zeroValue 是"不参与唯一约束"的那个值(映射成 NULL 的值),去重时排除它。
	sourceColumn string
	zeroValue    uint64
}

// nullableUniqueKeys 当前只有一条:player_snapshot 按 snapshot_guid 去重(审计 #11)。
var snapshotGuidNullableKey = nullableUniqueKey{
	table:         PlayerSnapshotTableName,
	column:        SnapshotGuidNzColumn,
	columnExpr:    snapshotGuidNzExpr,
	columnStorage: "STORED GENERATED",
	columnDDL:     snapshotGuidNzColumnDDL,
	indexName:     SnapshotGuidUniqueKey,
	indexDDL:      snapshotGuidNzUniqueDDL,
	sourceColumn:  "snapshot_guid",
	zeroValue:     0,
}

var nullableUniqueKeys = []nullableUniqueKey{snapshotGuidNullableKey}

// 迁移与运行期探测使用同一方言契约，避免列已建成但 store 仍按另一种表达式退回不安全路径。
func nullableUniqueKeyForServer(ctx context.Context, db *sql.DB, k nullableUniqueKey) (nullableUniqueKey, bool, error) {
	isTiDB, _, err := serverIsTiDB(ctx, db)
	if err != nil {
		return k, false, err
	}
	if isTiDB {
		if k.table != PlayerSnapshotTableName || k.column != SnapshotGuidNzColumn {
			return k, true, fmt.Errorf("table %s: no TiDB nullable unique column contract is defined", k.table)
		}
		k.columnExpr = snapshotGuidNzTiDBExpr
		k.columnDDL = snapshotGuidNzTiDBColumnDDL
		k.columnStorage = "VIRTUAL GENERATED"
	}
	return k, isTiDB, nil
}

const (
	// snapshotGuidDedupeGuidsPerBatch 一批处理多少个重复 guid。
	// 每个 guid 先查出要删的 id,再逐条主键点删(见 dedupePointDeleteSQL);
	// 批是游标推进的粒度,免得重复行很多时把整张表的分组结果一次性拉进内存。
	snapshotGuidDedupeGuidsPerBatch = 200

	// snapshotGuidDedupeMaxRows 是"一次迁移最多删多少行"的**默认值**,
	// 可由 MigrateOptions.SnapshotGuidDedupeMaxRows 覆盖(运维不必重新编译)。
	//
	// 为什么要上限:这是**删数据**的一步,而"重复行"只该在唯一键建出来之前、消费组 rebalance 重叠的
	// 那一瞬间零星出现(唯一键 uk_snapshot_guid_nz 在了之后库会直接拒绝)。真删出成千上万行时,更可能是
	// 有人把两套环境指到了同一个库、或 snapshot_guid 发号出了问题 —— 那种情况下应该停下来让人看,
	// 而不是让迁移安静地删到天亮。
	snapshotGuidDedupeMaxRows = 100_000
)

// ensureNullableUniqueKeys 给 tableName 补齐 nullableUniqueKeys 里登记的可空唯一列,幂等。
//
// 顺序(每一条都必须在前一条之后,理由见各自处):
//  1. 唯一键已存在**且确实是唯一索引**、**且它约束的那一列确实是形状相符的生成列** → 整步跳过
//     (幂等的快路径)。两个条件缺一不可,理由见快路径里那段注释。
//     同名的非唯一索引 / 同名的普通列在这里直接判错,不当成"已存在"(见 hasUniqueIndex / hasGeneratedColumn)。
//  2. 按服务端选择生成列：MySQL 保留 NULLIF + STORED，TiDB 使用 CASE + VIRTUAL；两者都必须建出唯一键。
//  3. 去重历史重复行 —— 必须在建键**之前**:有重复行时 ADD UNIQUE KEY 会以 1062 失败。
//  4. 追加生成列(已存在**且形状相符**则跳过;同名的普通列在这里判错,见 hasGeneratedColumn)。
//  5. 建唯一键。
//  6. 复核列与键都在、且形状正确 —— fail-closed:这个键是"同一 guid 只落一行"的唯一实现,
//     没建上却当成建上了,后果是消费者重放时静默写重复行(§11.3 数据完整性路径默认 fail-closed)。
func ensureNullableUniqueKeys(ctx context.Context, db *sql.DB, dbName, tableName string, opts MigrateOptions) error {
	for _, k := range nullableUniqueKeys {
		if k.table != tableName {
			continue
		}
		if err := ensureNullableUniqueKey(ctx, db, dbName, k, opts); err != nil {
			return err
		}
	}
	return nil
}

func ensureNullableUniqueKey(ctx context.Context, db *sql.DB, dbName string, k nullableUniqueKey, opts MigrateOptions) error {
	var err error
	k, _, err = nullableUniqueKeyForServer(ctx, db, k)
	if err != nil {
		return err
	}
	hasKey, err := hasNullableUniqueIndex(ctx, db, dbName, k)
	if err != nil {
		return err
	}
	if hasKey {
		// 键在**还不够**:下面建键的那一步(indexDDL)排在复核(assertNullableUniqueKey)**之前**,
		// 所以库里可能留下一个"键已建出、列却是坏的"的中间态 —— 一个把 `GENERATED ALWAYS AS (...) STORED`
		// 解析后降级成普通列的兼容层会让 ADD COLUMN 与 ADD UNIQUE KEY 都不报错,只有随后的复核判红。
		// 那一次运行是 fail-closed 的,但**下一次**运行如果只看键名就会从这条快路径直接 return nil,
		// 迁移变成"成功",写路径切到 ODKU,而唯一键挂在一个恒为 NULL 的普通列上 ——
		// 同一个 guid 静默落成多行、全程零报错,正是本步骤要消灭的形态。
		// 所以快路径必须把列的形状也校验一遍,把那次 fail-closed 钉住,不让它在重跑时翻成放行。
		hasCol, err := hasGeneratedColumn(ctx, db, dbName, k.table, k.column, k.columnExpr, k.columnStorage)
		if err != nil {
			return err
		}
		if !hasCol {
			return fmt.Errorf("table %s: unique key %s exists but the column %s it constrains does not; this is a key-present, column-broken intermediate state"+
				" (left behind when the previous migration failed its recheck after creating the key), the unique key constrains no row, refusing to continue; "+
				"fix: `ALTER TABLE %s DROP INDEX %s`, handle that column as hasGeneratedColumn reports, then re-run -migrate",
				k.table, k.indexName, k.column, k.table, k.indexName)
		}
		logx.Infof("[schema] table %s: nullable unique key %s(%s) already present (column shape verified)",
			k.table, k.indexName, k.column)
		return nil
	}

	hasCol, err := hasGeneratedColumn(ctx, db, dbName, k.table, k.column, k.columnExpr, k.columnStorage)
	if err != nil {
		return err
	}
	// 存量列形状错误时，在历史清重的第一个 DELETE 之前拒绝，不能边删数据边发现配置错误。
	if err := dedupeBySourceColumn(ctx, db, k, opts); err != nil {
		return err
	}
	if !hasCol {
		logx.Infof("[schema] table %s: adding %s column %s (use offline data_service -migrate)",
			k.table, k.columnStorage, k.column)
		if _, err := db.ExecContext(ctx, k.columnDDL); err != nil {
			return fmt.Errorf("add generated column %s.%s: %w", k.table, k.column, err)
		}
	}

	// 注意顺序风险:建键在复核**之前**,所以复核判红时库里会留下"键在、列坏"的中间态。
	// 上面那条快路径必须能认出它(否则下一次运行会把这次 fail-closed 翻成静默放行)。
	if _, err := db.ExecContext(ctx, k.indexDDL); err != nil {
		return fmt.Errorf("add unique key %s on %s(%s): %w", k.indexName, k.table, k.column, err)
	}
	logx.Infof("[schema] table %s: created nullable unique key %s(%s)", k.table, k.indexName, k.column)

	return assertNullableUniqueKey(ctx, db, dbName, k)
}

// assertNullableUniqueKey 复核生成列与唯一键都已就位**且形状正确**。
// 建出来之后立刻回读,而不是相信 ExecContext 没报错:ALTER 在个别兼容层(代理 / 旧版本)上
// 会被解析后忽略,那种"成功"正是这条键最不能出现的失败形态 —— 键不在而写入路径以为它在。
// 形状(对应方言的可空 uint64 生成列 + 表达式、单列完整唯一键)由同一组探针判，
// 它们在形状不符时直接返回错误:把 UNIQUE 降级成普通索引、把生成列建成普通列的兼容层,
// 与"解析后忽略"落在同一个威胁模型里,只按名字回读认不出来。
func assertNullableUniqueKey(ctx context.Context, db *sql.DB, dbName string, k nullableUniqueKey) error {
	hasCol, err := hasGeneratedColumn(ctx, db, dbName, k.table, k.column, k.columnExpr, k.columnStorage)
	if err != nil {
		return err
	}
	if !hasCol {
		return fmt.Errorf("table %s: generated column %s absent right after the ALTER reported success; "+
			"refusing to continue (the unique key on it is the only enforcement of one-row-per-%s)",
			k.table, k.column, k.sourceColumn)
	}
	hasKey, err := hasNullableUniqueIndex(ctx, db, dbName, k)
	if err != nil {
		return err
	}
	if !hasKey {
		return fmt.Errorf("table %s: unique key %s absent right after the ALTER reported success; "+
			"refusing to continue (it is the only enforcement of one-row-per-%s)", k.table, k.indexName, k.sourceColumn)
	}
	return nil
}

// dedupeBySourceColumn 清掉历史重复行:按 sourceColumn 分组(排除 zeroValue),每组只留最小 id。
//
// # 前置条件:写者必须已经停下
//
// 本步骤**要求 player_snapshot 上没有在线写者**(生产的做法是停掉 data_service 再跑
// `data_service -f <yaml> -migrate`)。两条理由,都不是洁癖:
//   - 判据会漂:每一批的"哪些值还重复"都从当前库重算,在线写者插进来的新行会让循环看不到终点;
//   - 会误删:一个 guid 的"要删的 id"是在取批那一刻算出来的,若此时在线写者为同一个 guid 又插了一行
//     (正是退路形态下会发生的重复),它会落进"待删"集合被顺手删掉,而消费者可能已经提交了
//     那条消息的 offset —— 迁移期悄悄丢一条快照。
//
// 为什么留**最小** id:自增 id 单调递增,最小 id 就是先到的那一行;而 rollback_audit_log.snapshot_id_used
// 引用的是这个自增 id,留先到的一行能让既有审计记录继续指得到东西(后到的重复行还没被任何审计引用过 ——
// 它是"同一 guid 落了两次"的产物,消费者用的是第一次的 id)。
// 行号改成应用发号之后 id 不再代表先后,但这里处理的是唯一键建起来之前留下的历史重复行,那些 id 仍是当年的自增值。
//
// 幂等 / 可重跑:每一步都从当前库状态重新算,删到"没有重复值"为止。中途失败(网络断、上限用尽)
// 再跑一次就从断点继续,不会重复删、也不会漏。
//
// 先报数再删:第一条查询把"多少个值重复、合计多余多少行"打进日志。删数据这一步必须留下
// 执行前的数字 —— 出了问题时,这是唯一能回答"本来有多少"的证据。
//
// # 代价量级(运维据此定维护窗口)
//
// 分组查询按 sourceColumn 游标推进(每批带上一批的最大值),整趟去重合计是**一次**有序索引扫描,
// 而不是每批都重扫一遍全表。player_snapshot 在设计上就是张大表(go/db 的配置里把它列为"天然就该大的表"),
// 早先那种每批重跑一次全表分组的写法,在重复组数 G 时要扫 ceil(G/批大小) 遍,上限 10 万行时最坏 500 遍。
func dedupeBySourceColumn(ctx context.Context, db *sql.DB, k nullableUniqueKey, opts MigrateOptions) error {
	maxRows := opts.dedupeMaxRows()
	dupGroups, extraRows, err := countDuplicateGroups(ctx, db, k)
	if err != nil {
		return err
	}
	if dupGroups == 0 {
		logx.Infof("[schema] table %s: no duplicate %s to clean up before creating %s", k.table, k.sourceColumn, k.indexName)
		return nil
	}
	logx.Errorf("[schema] table %s: %d %s values have duplicate rows, %d extra rows total; keeping the smallest id per group before creating %s. "+
		"Duplicate rows should not exist by design (deployment invariant: single data-service instance); they indicate multiple writers previously wrote this table concurrently -- "+
		"after cleanup, also check whether two environments point to the same database",
		k.table, dupGroups, k.sourceColumn, extraRows, k.indexName)

	// 每组多余行数 >= 1,所以 extraRows 就是本次要删的总数;超上限直接停手,不删一行。
	//
	// 文案只给**真正可执行**的出路。特别是不能写"分多次跑 -migrate,迁移会从断点继续":
	// 这个分支在删任何一行**之前**返回,而 extraRows 每次都从当前库重算 —— 重跑只会拿到同一个错误、
	// 删 0 行,永远没有"断点"。(循环里那条同类提示在那里成立,因为那时确实已经删掉了一部分。)
	if extraRows > maxRows {
		return fmt.Errorf("table %s: %d duplicate rows of %s exceed the limit %d of this migration, refusing to delete them automatically (no row was deleted); "+
			"stop all writers first and confirm by hand where these duplicates came from (most likely several data_service instances or two environments writing the same database); "+
			"once confirmed, either (1) raise MigrateOptions.SnapshotGuidDedupeMaxRows to >= %d and run -migrate again, or "+
			"(2) with writes stopped, run by hand in batches: "+
			"DELETE t FROM %s t JOIN (SELECT %s AS v, MIN(id) AS keep FROM %s WHERE %s <> %d GROUP BY %s"+
			" HAVING COUNT(*) > 1) d ON t.%s = d.v AND t.id > d.keep",
			k.table, extraRows, k.sourceColumn, maxRows, extraRows,
			k.table, k.sourceColumn, k.table, k.sourceColumn, k.zeroValue, k.sourceColumn, k.sourceColumn)
	}

	var deleted int64
	var cursor uint64 // 已处理到的 sourceColumn 值;下一批只看比它大的,总代价 = 一次有序扫描
	for {
		batch, err := loadDuplicateBatch(ctx, db, k, cursor)
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			break
		}
		for _, d := range batch {
			n, err := deleteDuplicateRowsOf(ctx, db, k, d, maxRows-deleted)
			deleted += n
			if err != nil {
				return fmt.Errorf("table %s: delete duplicate rows of %s=%d (kept id %d, %d rows deleted so far): %w",
					k.table, k.sourceColumn, d.value, d.keepID, deleted, err)
			}
			if deleted >= maxRows {
				return fmt.Errorf("table %s: deleted %d rows and duplicates remain, reaching the limit %d of this migration (is someone writing during the run?); "+
					"the migration is idempotent: stop the writers and run `data_service -f <yaml> -migrate` again to continue from where it stopped; "+
					"if these are genuine existing rows, raise MigrateOptions.SnapshotGuidDedupeMaxRows",
					k.table, deleted, maxRows)
			}
			cursor = d.value
		}
	}
	logx.Infof("[schema] table %s: deduped %s, deleted %d duplicate rows (kept the smallest id per value)",
		k.table, k.sourceColumn, deleted)
	return nil
}

// duplicateGroup 一个重复值,以及这一组里要保留的那一行。
type duplicateGroup struct {
	value  uint64
	keepID uint64
}

// dedupePointDeleteSQL 按主键删一行。
//
// 为什么是主键**点删**,而不是一条 `WHERE sourceColumn = ? AND id > ?` 的范围删:
//   - 仓库统一口径是"守卫之后的锁定读 / 写一律完整主键等值点查 / 点更新,配 EXPLAIN 回归"
//     (回归 TestSnapshotMigration_DedupePointDeleteUsesPrimaryKey);
//   - 范围删的取锁顺序与在线写者**相反**:INSERT 先写聚簇记录再写二级索引项,而范围删先在
//     idx(sourceColumn) 上取 next-key X 再回表取聚簇行 X —— 正是残余环的构成条件。
//     点删先锁聚簇记录,与写者同向。
//   - 一次 1213 会让整条 MigrateSchema 失败(AutoMigrate 下三个 store 全置 nil),所以这条点删
//     也配有界 1213 重试,与 InsertSnapshotIfGuidAbsent 同款(次数上限 + 抖动退避 + ctx 可取消)。
func dedupePointDeleteSQL(table string) string {
	return fmt.Sprintf("DELETE FROM `%s` WHERE `id` = ?", table)
}

// dedupeVictimIDsSQL 列出一组里要删的行(留最小 id,删其余)。limit 由调用方按剩余预算给。
func dedupeVictimIDsSQL(table, sourceColumn string, limit int64) string {
	return fmt.Sprintf("SELECT `id` FROM `%s` WHERE `%s` = ? AND `id` > ? ORDER BY `id` LIMIT %d",
		table, sourceColumn, limit)
}

// deleteDuplicateRowsOf 删掉这一组里除 keepID 之外的行,逐条主键点删。budget <= 0 时不删。
// 返回实际删掉的行数(出错时也返回已删数,调用方据此报告进度)。
func deleteDuplicateRowsOf(ctx context.Context, db *sql.DB, k nullableUniqueKey, d duplicateGroup, budget int64) (int64, error) {
	if budget <= 0 {
		return 0, nil
	}
	// 先取 id 列表再逐条删:取的时候是一致性读(不加锁),删的时候每条只锁一行主键记录。
	// 多取一条(budget+1)是为了让上层的上限分支能看出"这一组还没删完"。
	ids, err := loadDuplicateVictimIDs(ctx, db, k, d, budget+1)
	if err != nil {
		return 0, err
	}

	var deleted int64
	for _, id := range ids {
		if deleted >= budget {
			break
		}
		var res sql.Result
		_, err := retryOnDeadlock(ctx, snapshotGuidInsertAttempts, snapshotGuidDeadlockBackoff, func() error {
			var execErr error
			res, execErr = db.ExecContext(ctx, dedupePointDeleteSQL(k.table), id)
			return execErr
		})
		if err != nil {
			return deleted, fmt.Errorf("point-delete id %d: %w", id, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return deleted, fmt.Errorf("rows affected of point-delete id %d: %w", id, err)
		}
		deleted += n
	}
	return deleted, nil
}

// loadDuplicateVictimIDs 取这一组里 id > keepID 的行(升序,最多 limit 条)。
func loadDuplicateVictimIDs(ctx context.Context, db *sql.DB, k nullableUniqueKey, d duplicateGroup, limit int64) ([]uint64, error) {
	rows, err := db.QueryContext(ctx, dedupeVictimIDsSQL(k.table, k.sourceColumn, limit), d.value, d.keepID)
	if err != nil {
		return nil, fmt.Errorf("list duplicate rows of %s=%d: %w", k.sourceColumn, d.value, err)
	}
	defer rows.Close()

	var ids []uint64
	for rows.Next() {
		var id uint64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan duplicate row id of %s=%d: %w", k.sourceColumn, d.value, err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate duplicate rows of %s=%d: %w", k.sourceColumn, d.value, err)
	}
	return ids, nil
}

// countDuplicateGroups 报数:多少个值有重复行、合计多余多少行。
func countDuplicateGroups(ctx context.Context, db *sql.DB, k nullableUniqueKey) (groups, extraRows int64, err error) {
	q := fmt.Sprintf(
		"SELECT COUNT(*), COALESCE(SUM(`n` - 1), 0) FROM ("+
			"SELECT COUNT(*) AS `n` FROM `%s` WHERE `%s` <> ? GROUP BY `%s` HAVING COUNT(*) > 1) AS d",
		k.table, k.sourceColumn, k.sourceColumn)
	if err := db.QueryRowContext(ctx, q, k.zeroValue).Scan(&groups, &extraRows); err != nil {
		return 0, 0, fmt.Errorf("table %s: count duplicate %s: %w", k.table, k.sourceColumn, err)
	}
	return groups, extraRows, nil
}

// loadDuplicateBatch 取下一批待去重的值(每批最多 snapshotGuidDedupeGuidsPerBatch 个)。
//
// after 是上一批处理到的 sourceColumn 值,按它做游标:分组随之推进,整趟去重合计只扫一次有序索引。
// (早先没有游标,每批都重跑一次覆盖全表的分组 —— 批只是循环粒度,代价是 ceil(重复组数/批大小) 次全扫。)
// 前置条件是写者已停(见 dedupeBySourceColumn 头注),所以游标不会漏掉"删完之后又冒出来"的组。
func loadDuplicateBatch(ctx context.Context, db *sql.DB, k nullableUniqueKey, after uint64) ([]duplicateGroup, error) {
	q := fmt.Sprintf(
		"SELECT `%s`, MIN(`id`) FROM `%s` WHERE `%s` <> ? AND `%s` > ? GROUP BY `%s` HAVING COUNT(*) > 1 ORDER BY `%s` LIMIT %d",
		k.sourceColumn, k.table, k.sourceColumn, k.sourceColumn, k.sourceColumn, k.sourceColumn, snapshotGuidDedupeGuidsPerBatch)
	rows, err := db.QueryContext(ctx, q, k.zeroValue, after)
	if err != nil {
		return nil, fmt.Errorf("table %s: list duplicate %s: %w", k.table, k.sourceColumn, err)
	}
	defer rows.Close()

	var out []duplicateGroup
	for rows.Next() {
		var d duplicateGroup
		if err := rows.Scan(&d.value, &d.keepID); err != nil {
			return nil, fmt.Errorf("table %s: scan duplicate %s: %w", k.table, k.sourceColumn, err)
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("table %s: iterate duplicate %s: %w", k.table, k.sourceColumn, err)
	}
	return out, nil
}

// hasGeneratedColumn / hasUniqueIndex 是可空唯一列这一步的两个**存在性 + 形状**判据。
// 刻意不复用 loadIndexColumns / assertColumnsPresent:那两个函数各自服务于别的判据(前缀覆盖、proto 列齐),
// 把"这一个名字在不在"塞进去会让签名变浑;这几条 INFORMATION_SCHEMA 查询只在迁移 / 建 store 时各跑一次。
//
// 两个函数都**只按名字放行是不够的**,原因是同一条:它们同时是三处判据的唯一依据 ——
// 迁移快路径(整步跳过)、建键后的复核、以及 SnapshotStore 建池时决定写路径形态的那次探测。
// 名字对而形状不对时放行,后果都是最坏的那一种:写路径以为唯一约束在,实际一行都约束不到,
// 同一个 guid 静默落成多行且零报错(§11.3 数据完整性路径默认 fail-closed)。
// 威胁模型不是假想:assertNullableUniqueKey 存在的理由就是"ALTER 在个别兼容层(代理 / 旧版本)上
// 会被解析后忽略",而把 UNIQUE 悄悄降级成普通 INDEX、把生成列悄悄建成普通列,正落在同一个模型里;
// 人工加过同名列 / 同名索引的存量库也一样。

// hasGeneratedColumn 判定这一列在，且是要求的表达式与生成列形态。
// 只看列名会放过"有人手工加了一个同名普通列"的库:那时迁移跳过 ADD COLUMN,
// 唯一键就建到了一个恒为 NULL(约束不到任何行)或恒为 0(第二条 GM 行就撞键)的普通列上。
// 判不出形状时返回错误而不是 false —— false 会让调用方去 ADD COLUMN,撞上"列已存在"的 1060,
// 错误文案指不到真正的原因。
func hasGeneratedColumn(ctx context.Context, db *sql.DB, dbName, tableName, column, wantExpr, wantStorage string) (bool, error) {
	var extra, genExpr sql.NullString
	var columnType, nullable string
	err := db.QueryRowContext(ctx,
		`SELECT EXTRA, GENERATION_EXPRESSION, COLUMN_TYPE, IS_NULLABLE FROM INFORMATION_SCHEMA.COLUMNS
		  WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? AND COLUMN_NAME = ?`, dbName, tableName, column).Scan(&extra, &genExpr, &columnType, &nullable)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("look up column %s.%s: %w", tableName, column, err)
	}
	// uint64 GUID 不能经有符号或更窄的列折叠；零值必须可映射为 NULL，供多个 GM 快照共存。
	typ := strings.ToLower(strings.Join(strings.Fields(columnType), " "))
	if (typ != "bigint unsigned" && typ != "bigint(20) unsigned") || nullable != "YES" {
		return false, fmt.Errorf("table %s: generated column %s must be a nullable BIGINT UNSIGNED, got COLUMN_TYPE=%q IS_NULLABLE=%q, refusing to continue",
			tableName, column, columnType, nullable)
	}
	if !strings.Contains(strings.ToUpper(extra.String), wantStorage) {
		return false, fmt.Errorf("table %s: column %s exists but is not the required %s generated column (EXTRA=%q): "+
			"a unique key on it constrains nothing, refusing to continue; confirm by hand who added this column, "+
			"and once it is confirmed disposable run `ALTER TABLE %s DROP COLUMN %s` and re-run the migration",
			tableName, column, wantStorage, extra.String, tableName, column)
	}
	if got, want := normalizeSQLExpr(genExpr.String), normalizeSQLExpr(wantExpr); got != want {
		return false, fmt.Errorf("table %s: the expression of generated column %s is %q, not the %q this migration requires: "+
			"a different expression means the unique key constrains a different fact altogether (for example IFNULL instead of NULLIF piles the GM rows onto one value), refusing to continue",
			tableName, column, genExpr.String, wantExpr)
	}
	return true, nil
}

// hasNullableUniqueIndex 还核实索引恰好覆盖生成列全长。
// UNIQUE(guid_nz,id) 只约束二元组，UNIQUE(id) 也不会去重 GUID；同名不足以证明每个非零 GUID 只有一行。
// 复用既有唯一索引元数据读取；其他域的 hasUniqueIndex 判据保持原契约。
func hasNullableUniqueIndex(ctx context.Context, db *sql.DB, dbName string, k nullableUniqueKey) (bool, error) {
	hasKey, err := hasUniqueIndex(ctx, db, dbName, k.table, k.indexName)
	if err != nil || !hasKey {
		return hasKey, err
	}
	indexes, err := loadUniqueIndexColumns(ctx, db, dbName, k.table)
	if err != nil {
		return false, err
	}
	for name, index := range indexes {
		if !strings.EqualFold(name, k.indexName) {
			continue
		}
		if !index.prefixed && len(index.cols) == 1 && strings.EqualFold(index.cols[0], k.column) {
			return true, nil
		}
		return false, fmt.Errorf("table %s: unique index %s must cover exactly the full column %s, got columns=%v prefixed=%t, refusing to continue",
			k.table, k.indexName, k.column, index.cols, index.prefixed)
	}
	return false, fmt.Errorf("table %s: the metadata of unique index %s changed during the probe, refusing to continue", k.table, k.indexName)
}

// normalizeSQLExpr 把 MySQL 回读的表达式与我们写下的 DDL 片段拉到同一形态再比:
// 服务端会重写大小写、反引号与空白(`NULLIF(`snapshot_guid`, 0)` 存成 `nullif(`snapshot_guid`,0)`),
// 逐字符比会在不同版本上乱红。只做这三项归一,不做 SQL 解析 —— 语义等价但写法不同的表达式
// (例如改成 CASE WHEN)**应该**判红:那是一次有意的 DDL 变更,必须走迁移而不是被字符串归一悄悄接受。
func normalizeSQLExpr(expr string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(expr) {
		if r == '`' || unicode.IsSpace(r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// hasUniqueIndex 判定这个名字的索引在、且 **NON_UNIQUE = 0**(唯一键或主键)。
// 少了 NON_UNIQUE 这一条,一个**同名的非唯一索引**会一路放行:迁移在快路径直接 return nil
// (既不去重也不建唯一键),SnapshotStore 探测置 uniqueGuidKey=true、写路径切到 ODKU ——
// 而 ODKU 在没有唯一约束的表上永远撞不到重复键,同一 guid 静默落成多行。
// 同名但非唯一时返回错误而不是 false:false 会让调用方去 ADD UNIQUE KEY,撞上"索引名已存在"的 1061,
// 错误文案同样指不到真正的原因。
func hasUniqueIndex(ctx context.Context, db *sql.DB, dbName, tableName, indexName string) (bool, error) {
	var total, nonUnique int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*), COALESCE(SUM(NON_UNIQUE), 0) FROM INFORMATION_SCHEMA.STATISTICS
		  WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? AND INDEX_NAME = ?`,
		dbName, tableName, indexName).Scan(&total, &nonUnique); err != nil {
		return false, fmt.Errorf("look up index %s on %s: %w", indexName, tableName, err)
	}
	if total == 0 {
		return false, nil
	}
	if nonUnique > 0 {
		return false, fmt.Errorf("table %s: index %s exists but is **not unique** (NON_UNIQUE=1): "+
			"it constrains no duplicate, yet the write path would see the name, assume the unique constraint is in place and silently store one guid as several rows; "+
			"refusing to continue: confirm by hand who created this index, and once it is confirmed disposable run `ALTER TABLE %s DROP INDEX %s` and re-run the migration",
			tableName, indexName, tableName, indexName)
	}
	return true, nil
}

// serverIsTiDB 判断对端是不是 TiDB。TiDB 的 VERSION() 形如 "8.0.11-TiDB-v7.5.0",
// 即它同时声称自己是 MySQL 8 —— 只看主版本号区分不出来,必须看这个后缀。
// TiDB 配了 server-version 时 VERSION() 里没有这个字样,@@version_comment 不受影响,所以两个都看(同 authoritysql 的后端核对)。
// 读不到版本号说明连接已经不可用,原样报错:这一步之后要下发 ALTER,不是猜的时候。
func serverIsTiDB(ctx context.Context, db *sql.DB) (bool, string, error) {
	var version string
	var comment sql.NullString // 正常不会是 NULL;真是 NULL 时只是少一个判据
	if err := db.QueryRowContext(ctx, `SELECT VERSION(),@@version_comment`).Scan(&version, &comment); err != nil {
		return false, "", fmt.Errorf("read server version: %w", err)
	}
	return strings.Contains(strings.ToUpper(version+" "+comment.String), "TIDB"), version, nil
}

// directoryTableMessages 是目录第 slot 片的表,顺序即迁移顺序。全部是预建表:名字表由同步循环做列漂移与唯一键检查,
// 路由表由 ensureRouteTables 守列名与主键,同步循环跳过。zone_merged_into 只在第 0 片。
func directoryTableMessages(slot int) []proto.Message {
	tables := []proto.Message{
		&dbpb.PlayerName{},
		&dbpb.PlayerNameOwner{},
		&dbpb.DirectoryShard{},
		&dbpb.AccountDirectory{},
		&dbpb.AccountRole{},
		&dbpb.AccountRoleRef{},
		&dbpb.AccountRoleTrade{},
		&dbpb.AccountRoleTransferReceipt{},
		&dbpb.AccountRoleAdmission{},
		&dbpb.AccountRoleTradeHolder{},
		&dbpb.AccountRoleRemoval{},
		&dbpb.AccountRoleRename{},
		&dbpb.AccountChannelIdentity{},
		&dbpb.AccountRoleTradableQuota{},
		&dbpb.AccountDeletionReceipt{},
	}
	if slot == 0 {
		tables = append(tables, routeTableMessages()...)
	} else {
		tables = append(tables, shardRouteTableMessages()...)
	}
	return append(tables, writerAuthorityTableMessages()...)
}

// ledgerTableMessages 是流水库的表。三张业务表由 proto2mysql 建表与同步。route_meta 和写者表是这个库自己的闸门。
func ledgerTableMessages() []proto.Message {
	return append([]proto.Message{
		&dbpb.TransactionLog{},
		&dbpb.PlayerSnapshot{},
		&dbpb.RollbackAuditLog{},
		&dbpb.GmRecallBatch{},
		&dbpb.GmRecallOp{},
		&dbpb.GmRecallSeq{},
		&dbpb.GmRecallSource{},
		&dbpb.RouteMeta{},
	}, writerAuthorityTableMessages()...)
}

// TableMessages 是全部表,合在一个库里只有夹具这么建(migrateSchemaOn);表名和列的契约测试也按它遍历。
func TableMessages() []proto.Message {
	return append([]proto.Message{
		&dbpb.TransactionLog{},
		&dbpb.PlayerSnapshot{},
		&dbpb.RollbackAuditLog{},
		&dbpb.GmRecallBatch{},
		&dbpb.GmRecallOp{},
		&dbpb.GmRecallSeq{},
		&dbpb.GmRecallSource{},
	}, directoryTableMessages(0)...)
}

// ddlTableNameRegex 从生成的建表语句里解出表名,用于启动期表名守卫。
var ddlTableNameRegex = regexp.MustCompile("CREATE TABLE IF NOT EXISTS `([^`]+)`")

// assertTableNameLocked 表名守卫,复制自
// go/db/internal/logic/pkg/proto_sql/db.go:371-391(go/db 的 build 在本机是红的,
// 且 data_service 不该依赖 go/db 的 internal 包)。
//
// proto2mysql 新版默认表名 = proto full name(含点号),一旦 OptionTableName 因任何
// 原因未被读到,schema sync 会静默建出新表,存量数据对业务"消失"。这里强校验每张表
// 生成 DDL 的表名与 proto 里声明的 OptionTableName 完全一致,不一致直接拒绝迁移。
func assertTableNameLocked(model *proto2mysql.DB, table proto.Message) error {
	md := table.ProtoReflect().Descriptor()
	declared, ok := proto2mysql.TableNameFromDescriptor(md)
	if !ok || declared == "" {
		return fmt.Errorf("table name guard: message %s declares no OptionTableName, refusing to create a table under the default name", md.FullName())
	}
	ddl := model.GetCreateTableSQL(table)
	m := ddlTableNameRegex.FindStringSubmatch(ddl)
	if m == nil {
		return fmt.Errorf("table name guard: cannot parse the table name from the CREATE TABLE statement of %s: %s", md.FullName(), ddl)
	}
	if m[1] != declared {
		return fmt.Errorf("table name guard: message %s generates table name %q, which differs from its proto declaration %q, refusing to migrate", md.FullName(), m[1], declared)
	}
	return nil
}

// MigrateOptions 迁移路径除 DDL 之外还要做的事。
type MigrateOptions struct {
	// AllowMissingGuidUniqueKey 仅保留旧调用方源码兼容，已不再允许绕过唯一约束。
	// TiDB 采用 CASE + VIRTUAL 后，所有方言都必须通过相同唯一性验收。
	AllowMissingGuidUniqueKey bool

	// LockWait 是等迁移锁(见 acquireMigrateLock)的上限。0 = defaultMigrateLockWait;
	// ctx 带截止时间时不会超过剩余时间。启动路径给得长(等先起的那个实例迁完,自己再跑一遍幂等的空迁移),
	// `-migrate` 用默认值(锁忙就以退出码 3 让部署侧重试,不在 Job 里无限等)。
	LockWait time.Duration

	// SnapshotGuidDedupeMaxRows 一次迁移最多删多少行重复快照;<=0 取 snapshotGuidDedupeMaxRows(10 万)。
	//
	// 做成选项而不是只留编译期常量:超上限的分支是**运维要处理的局面**,而常量只能靠重新编译发版来调,
	// 等于没有出路(见 dedupeBySourceColumn 里那条错误的文案)。
	SnapshotGuidDedupeMaxRows int64
}

// dedupeMaxRows 解出本次迁移的去重上限。
func (o MigrateOptions) dedupeMaxRows() int64 {
	if o.SnapshotGuidDedupeMaxRows > 0 {
		return o.SnapshotGuidDedupeMaxRows
	}
	return snapshotGuidDedupeMaxRows
}

// MigrateSchema 给目录全部片和流水库建表。启动路径不走这里,`data_service -migrate` 是唯一入口。每个 zone、每次部署都会跑,所以可以重复跑。
//
// 逐库开短连接、拿迁移锁,**先判定完全部库再动手**:
//   - 空库:建表。
//   - 表齐全、片号和 K 对得上、闸门行在:跳过,一个字节都不动(尤其不换 generation:写者名册按它渲染)。
//     只在 TiDB 上重放表属性与预切(replayTiDBPlacement):它们不随 BR 恢复和 TiCDC 复制过来,重放不碰任何行和表结构。
//   - 半成品(有表但不齐,或者表齐了片号、闸门行不对):一张表都不建,保留现场。已有表不自动升级或修补。
//
// 中途崩过时,已经建好的库跳过,没动过的库接着建。崩在建表当中的那一个库是半成品,人工删掉再跑。
func MigrateSchema(ctx context.Context, cfg MySQLConfig, opts MigrateOptions) error {
	// -migrate 是唯一 schema 装配入口；normal 启动既不调用本函数，也不持此主体。
	if cfg.Permission.Kind() != "schema" {
		permission, err := authoritysql.LoadSchemaPermission(os.Getenv)
		if err != nil {
			return err
		}
		cfg.Permission = permission
	}
	// 每个库都用同一个 schema 主体,不按库换写者。
	cfg.PermissionFor = nil
	k := dirshard.Normalize(cfg.LogicalShards)
	if err := dirshard.Validate(k); err != nil {
		return err
	}
	type target struct {
		schema string
		tables []proto.Message
		// verify 核一个表齐全的库确实是这一片。流水库没有片号。
		verify  func(*sql.DB) error
		migrate func(*sql.DB, string) error
		db      *sql.DB
		// complete 是表齐全而跳过建表的库的连接,第二轮只用它重放表属性与预切。
		complete *sql.DB
		// roleFence 标出带角色护栏副本表的库(只有流水库)。
		roleFence bool
	}
	targets := make([]*target, 0, k+1)
	for slot, schema := range dirshard.DirectoryDBNames(cfg.DBName, k) {
		targets = append(targets, &target{schema: schema, tables: directoryTableMessages(slot),
			verify: func(db *sql.DB) error { return verifyDirectoryShard(ctx, db, slot, k) },
			migrate: func(db *sql.DB, name string) error {
				return migrateDirectoryShard(ctx, db, name, slot, k, opts)
			}})
	}
	targets = append(targets, &target{schema: dirshard.LedgerDBName(cfg.DBName), tables: ledgerTableMessages(), roleFence: true,
		verify: func(*sql.DB) error { return nil },
		migrate: func(db *sql.DB, name string) error {
			return migrateLedger(ctx, db, name, opts)
		}})
	for _, t := range targets {
		one, err := cfg.ForSchema(t.schema)
		if err != nil {
			return err
		}
		db, err := openMySQL(one)
		if err != nil {
			return fmt.Errorf("migrate %s: %w", t.schema, err)
		}
		defer db.Close()
		// 迁移锁会占住池里一条连接直到迁移结束;池上限是 1 时,迁移语句会永远等不到连接。
		if one.MaxOpenConn == 1 {
			db.SetMaxOpenConns(2)
		}
		release, err := acquireMigrateLock(ctx, db, t.schema, opts.LockWait)
		if err != nil {
			return err
		}
		defer release()
		present, missing, err := schemaTablePresence(ctx, db, t.schema, t.tables)
		if err != nil {
			return err
		}
		switch {
		case len(present) == 0:
			// player_route 的唯一性靠 CHECK,TiDB 默认不执行。建表之前开关要开着,建完才发现的话常驻进程拒启,事后打开也不一定补上约束。
			if err := requireTiDBCheckSwitch(ctx, db); err != nil {
				return err
			}
			t.db = db
		case len(missing) != 0:
			return fmt.Errorf("%s is half built (has %s, missing %s). Nothing was changed: existing tables are never upgraded or repaired here. Drop this database by hand and re-run -migrate", t.schema, strings.Join(present, ","), strings.Join(missing, ","))
		default:
			if err := verifyMigratedSchema(ctx, db, t.verify); err != nil {
				return fmt.Errorf("%s has every table but is not usable. Nothing was changed: %w", t.schema, err)
			}
			// 主键聚簇与否建表后改不了(docs/design/horizontal-scale-logical-db.md §8.6):按旧布局建的库在这里拦下,清库重建。
			if err := authoritysql.RequireClusteredPrimaryKeys(ctx, db, t.schema, present); err != nil {
				return fmt.Errorf("%s has every table but is not usable. Nothing was changed: %w", t.schema, err)
			}
			logx.Infof("[schema] %s is complete, skipped", t.schema)
			t.complete = db
		}
	}
	for _, t := range targets {
		if t.complete != nil {
			if err := replayTiDBPlacement(ctx, t.complete, t.schema, t.roleFence); err != nil {
				return fmt.Errorf("replay table attributes and pre-split on %s: %w", t.schema, err)
			}
			continue
		}
		if t.db == nil {
			continue
		}
		if err := t.migrate(t.db, t.schema); err != nil {
			return fmt.Errorf("migrate %s: %w", t.schema, err)
		}
		// 新建的表也核一遍主键布局:流水库的表不写聚簇关键字,靠的是集群的默认值(tidb_enable_clustered_index)。
		created, _, err := schemaTablePresence(ctx, t.db, t.schema, t.tables)
		if err != nil {
			return fmt.Errorf("migrate %s: %w", t.schema, err)
		}
		if err := authoritysql.RequireClusteredPrimaryKeys(ctx, t.db, t.schema, created); err != nil {
			return fmt.Errorf("migrate %s: %w", t.schema, err)
		}
	}
	return nil
}

// replayTiDBPlacement 在一个表齐全的库上重放建库时设过的表属性与预切,MySQL 上什么都不做。
//
// 表齐全的库整个跳过建表,而 BR 恢复与 TiCDC 复制都不带表属性和切点:恢复或搬库之后这里不重放的话,
// writer_slot 的各分区和 role_fence 的 16 段过一小时就被 PD 合回去,重跑 -migrate 也补不回来。
// 两步都只读属性、缺了才设,切点已在时不产生新 Region;不碰任何行和表结构。
// role_fence 是按旧布局(非聚簇主键)建的库,这里会报错:聚簇属性改不了,清库重建。
func replayTiDBPlacement(ctx context.Context, db *sql.DB, schema string, roleFence bool) error {
	if err := authoritysql.DenyWriterSlotRegionMerge(ctx, db, schema); err != nil {
		return err
	}
	if !roleFence {
		return nil
	}
	return authoritysql.PresplitByScatteredID(ctx, db, schema, rolefence.TableName)
}

// schemaTablePresence 按表清单分成已有的和缺的。
func schemaTablePresence(ctx context.Context, db *sql.DB, schema string, tables []proto.Message) (present, missing []string, err error) {
	for _, message := range tables {
		name, ok := proto2mysql.TableNameFromDescriptor(message.ProtoReflect().Descriptor())
		if !ok || name == "" {
			return nil, nil, errors.New("schema table contract has no table name")
		}
		var count uint64
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=? AND table_name=?", schema, name).Scan(&count); err != nil {
			return nil, nil, err
		}
		if count != 0 {
			present = append(present, name)
		} else {
			missing = append(missing, name)
		}
	}
	return present, missing, nil
}

// verifyMigratedSchema 核一个表齐全的库迁移做完了:片号对得上,闸门行在。崩在建完表、种行之前的库走这里拒绝。
func verifyMigratedSchema(ctx context.Context, db *sql.DB, verify func(*sql.DB) error) error {
	if err := verify(db); err != nil {
		return err
	}
	var rows int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM route_meta WHERE id=?", routeMetaRowID).Scan(&rows); err != nil {
		return fmt.Errorf("read route_meta: %w", err)
	}
	if rows == 0 {
		return errors.New("route_meta has no row id=1: the previous migration stopped before seeding it, drop this database by hand and re-run -migrate")
	}
	return nil
}

// ── 迁移互斥 ─────────────────────────────────────────────────────────────
//
// 为什么要:migrateSchemaOn 里的补列 / 补索引 / 换主键都是「先查 information_schema、再 ALTER」,
// 稳态下重复跑是幂等的,但**首次建库或有结构变更时**两个实例同时启动会各自查到"缺",然后撞在同一条
// ALTER 上;输的一方迁移失败,四个 store 全部不装配,而且进程生命周期内不重试。
// data_service 要能开多副本(docs/design/no-single-node-horizontal-scaling-20261001.md §4),这一段必须串行。
//
// 用 MySQL 的会话级命名锁 GET_LOCK:与 go/schemamigrate、go/db 的迁移器同一做法。锁跟着连接走 ——
// 进程崩溃或连接断开时服务端自动释放,不会留下死锁;代价是迁移中途那条连接断了,锁也就没了(另一实例可能进来),
// 那时两边的语句仍各自幂等,只是回到了加锁前的行为,不会更糟。
// 锁名带库名:不同库互不阻塞,同一个库的多个副本 / 多次部署串行。
// TiDB 上 GET_LOCK 的行为没有实测过(迁移在 TiDB 上本来就会停在 player_snapshot 的可空唯一键那一步)。

// ErrMigrateLockBusy 表示迁移锁在等待上限内一直被另一个实例持有。
// `-migrate` 入口把它映射成退出码 3(与 go/schemamigrate 的 ExitLockBusy 同值:锁忙、可重试);
// 启动路径当成普通迁移失败处理。
var ErrMigrateLockBusy = errors.New("data_service: schema migrate lock is held by another instance")

const (
	migrateLockPrefix = "data_service.schema_migrate."
	// MySQL 的 GET_LOCK 锁名上限是 64 个字符。
	maxMigrateLockNameLen = 64
	// defaultMigrateLockWait 是 MigrateOptions.LockWait 为 0 时等锁的上限。
	defaultMigrateLockWait = 60 * time.Second
	// migrateLockReleaseTimeout 是释放锁那条语句的上限;超时也无妨,连接关闭时服务端会释放。
	migrateLockReleaseTimeout = 5 * time.Second
)

func migrateLockName(dbName string) string {
	name := migrateLockPrefix + dbName
	if len(name) > maxMigrateLockNameLen {
		name = name[:maxMigrateLockNameLen]
	}
	return name
}

// migrateLockWaitSeconds 把「愿意等多久」折算成 GET_LOCK 的秒数:wait<=0 取默认值;有截止时间时不超过
// 剩余时间;向上取整到秒且至少为 1(GET_LOCK 的 0 是"不等"、负数是"无限等",都不是这里要的语义)。
func migrateLockWaitSeconds(wait time.Duration, deadline time.Time, hasDeadline bool, now time.Time) int64 {
	if wait <= 0 {
		wait = defaultMigrateLockWait
	}
	if hasDeadline {
		if remaining := deadline.Sub(now); remaining < wait {
			wait = remaining
		}
	}
	secs := int64((wait + time.Second - 1) / time.Second)
	if secs < 1 {
		secs = 1
	}
	return secs
}

// acquireMigrateLock 钉住一条连接并在它上面取迁移锁,返回释放函数(释放并归还连接)。
func acquireMigrateLock(ctx context.Context, db *sql.DB, dbName string, wait time.Duration) (func(), error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("pin a connection for the schema migrate lock: %w", err)
	}
	name := migrateLockName(dbName)
	deadline, hasDeadline := ctx.Deadline()
	waitSecs := migrateLockWaitSeconds(wait, deadline, hasDeadline, time.Now())

	var got sql.NullInt64
	if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK(?, ?)", name, waitSecs).Scan(&got); err != nil {
		conn.Close()
		return nil, fmt.Errorf("acquire schema migrate lock %q: %w", name, err)
	}
	if !got.Valid {
		// NULL = 服务端出错(例如会话被 KILL),不是"别人持有",不按可重试的锁忙处理。
		conn.Close()
		return nil, fmt.Errorf("acquire schema migrate lock %q: GET_LOCK returned NULL (server error or session killed)", name)
	}
	if got.Int64 != 1 {
		conn.Close()
		return nil, fmt.Errorf("%w: lock %q still held after %ds", ErrMigrateLockBusy, name, waitSecs)
	}
	logx.Infof("[schema] holding migrate lock %s", name)

	return func() {
		releaseCtx, cancel := context.WithTimeout(context.Background(), migrateLockReleaseTimeout)
		defer cancel()
		var released sql.NullInt64
		if err := conn.QueryRowContext(releaseCtx, "SELECT RELEASE_LOCK(?)", name).Scan(&released); err != nil {
			logx.Errorf("[schema] release migrate lock %s failed (the server frees it when the connection closes): %v", name, err)
		}
		conn.Close()
	}, nil
}

// migrateSchemaOn 把全部表建在一个库里,当 K=1 的第 0 片。只有夹具这么建,生产的流水库总是单独一个库。
func migrateSchemaOn(ctx context.Context, db *sql.DB, dbName string, opts MigrateOptions) error {
	if err := migrateLogicalDB(ctx, db, dbName, TableMessages(), opts); err != nil {
		return err
	}
	return seedDirectoryShard(ctx, db, 0, 1)
}

// migrateDirectoryShard 建目录第 slot 片的表,记下这个库是 K 片里的第几片。
func migrateDirectoryShard(ctx context.Context, db *sql.DB, dbName string, slot, k int, opts MigrateOptions) error {
	if err := migrateLogicalDB(ctx, db, dbName, directoryTableMessages(slot), opts); err != nil {
		return err
	}
	return seedDirectoryShard(ctx, db, slot, k)
}

// migrateLedger 建流水库的表。
func migrateLedger(ctx context.Context, db *sql.DB, dbName string, opts MigrateOptions) error {
	if err := migrateLogicalDB(ctx, db, dbName, ledgerTableMessages(), opts); err != nil {
		return err
	}
	// GM 回收的护栏副本。流水库是第七个参与者,见 docs/design/exploit_loss_prevention_zh.md。
	return rolefence.EnsureSchema(ctx, db)
}

// migrateLogicalDB 在一个逻辑库上:注册 tables → 表名守卫 → 预建其中的手写 DDL 表和闸门哨兵表 → 路由表查列名与主键,
// 并种 route_meta(id=1)(ensureRouteTables)→ 目录表核形状 → 其余预建表只做形状守卫(列齐 + 单列唯一键还在)、
// 非预建表 CreateOrUpdateTable → 补缺失索引 → 补 nullableUniqueKeys 的可空唯一列(player_snapshot.snapshot_guid_nz)。
// (2026-10-30 起发号不再用 id_segment 表,迁移也不再预建号段行,见 internal/idissuer。)
//
// 路由表那一步失败同样让整次迁移失败。这是刻意的:表形状不对时 RouteStore 的判定会安静地错,不能带着它启动。
func migrateLogicalDB(ctx context.Context, db *sql.DB, dbName string, tables []proto.Message, opts MigrateOptions) error {
	model := proto2mysql.NewDB().WithContext(ctx)
	if err := model.OpenDB(db, dbName); err != nil {
		return fmt.Errorf("proto2mysql open %s: %w", dbName, err)
	}

	// 哨兵表没有 proto,每个逻辑库都建。
	bootstrapNames := []string{authoritysql.MoveSentinelTable}
	var routeTables []proto.Message
	directory := false
	for _, t := range tables {
		model.RegisterTable(t)
		if err := assertTableNameLocked(model, t); err != nil {
			return err
		}
		name, _ := proto2mysql.TableNameFromDescriptor(t.ProtoReflect().Descriptor())
		if isBootstrapTable(name) {
			bootstrapNames = append(bootstrapNames, name)
		}
		if isRouteTable(name) {
			routeTables = append(routeTables, t)
		}
		directory = directory || name == AccountRoleTableName
	}

	// 手写 DDL 的例外,必须在 CreateOrUpdateTable 之前(见各自常量注释)。
	// 按表名排序只为让日志与失败顺序稳定;这几条建表语句互不依赖(路由表之间没有外键)。
	sort.Strings(bootstrapNames)
	for _, name := range bootstrapNames {
		if _, err := db.ExecContext(ctx, bootstrapTables[name]); err != nil {
			return fmt.Errorf("bootstrap table %s: %w", name, err)
		}
	}
	// TiDB 上 writer_slot 按槽号分区,这里不让 PD 把分区的 Region 合回一个;与 EnsureCatalogSchema 同一步。MySQL 上不发语句。
	if err := authoritysql.DenyWriterSlotRegionMerge(ctx, db, dbName); err != nil {
		return err
	}

	// 路由表在这里单独守形状(列名 + 主键,事实源是各自的 proto),再种单行表的行;下面的循环跳过它们。
	if err := ensureRouteTables(ctx, db, dbName, routeTables); err != nil {
		return err
	}
	if err := assertWriterAuthoritySchema(ctx, db, dbName); err != nil {
		return err
	}
	if directory {
		if err := ensureInitialPlayerCommitSchema(ctx, db, dbName); err != nil {
			return err
		}
		if err := ensureAccountRoleTradeSchema(ctx, db, dbName); err != nil {
			return err
		}
		if err := assertAccountDirectoryShape(ctx, db, dbName); err != nil {
			return err
		}
	}

	for _, t := range tables {
		name, _ := proto2mysql.TableNameFromDescriptor(t.ProtoReflect().Descriptor())
		if isRouteTable(name) {
			continue
		}
		if isBootstrapTable(name) {
			if err := assertColumnsPresent(ctx, db, dbName, t, name); err != nil {
				return err
			}
			// 与 assertColumnsPresent 同级的第二道形状守卫:列名对不代表键还在(见
			// bootstrapUniqueColumns 的注释)。两条都 fail-closed,拒绝带着坏形状启动。
			if err := assertUniqueColumns(ctx, db, dbName, name); err != nil {
				return err
			}
			logx.Infof("[schema] table %s pre-created by bootstrap DDL; columns and unique keys verified", name)
			continue
		}
		if err := warnIfLegacyTable(ctx, db, dbName, t, name); err != nil {
			return err
		}
		if err := model.CreateOrUpdateTable(t); err != nil {
			return fmt.Errorf("create or update table %s: %w", name, err)
		}
		// 索引必须在列同步之后补:snapshot_guid 这类新列正是上一步 ADD 出来的。
		if err := ensureIndexes(ctx, db, dbName, name, model.GetCreateTableSQL(t)); err != nil {
			return err
		}
		// 可空唯一列再排在索引之后:去重那一步要按源列分组删行,得先有 idx(snapshot_guid) 才不是全表扫。
		if err := ensureNullableUniqueKeys(ctx, db, dbName, name, opts); err != nil {
			return err
		}
		logx.Infof("[schema] table %s synced from proto", name)
	}

	return nil
}

// ddlIndexRegex 从生成的建表语句里解出 `INDEX `名字` (`列`,`列`)` 子句。
var ddlIndexRegex = regexp.MustCompile("(?m)^\\s*INDEX `([^`]+)` \\(([^)]*)\\)")

// ddlIndexColRegex 解一条索引里的列名。
var ddlIndexColRegex = regexp.MustCompile("`([^`]+)`")

// wantedIndex 是一条"这张表上必须存在"的索引。
type wantedIndex struct {
	name string
	cols []string
}

// 索引的真源只有 proto 的 OptionIndex。以前这里有一张 extraIndexes 兜底表,补 proto 漏掉的
// player_snapshot(zone_id, created_at);proto 补上之后它只剩副作用,2026-11-06 改成 (zone_id, shard, created_at)
// (时间索引按桶打散,docs/design/audit-pipeline-horizontal-scale-20261106.md §2.C)时随之删掉 ——
// 留着它会在每个库上把不分桶的单调索引再补回来。

// ensureIndexes 给**存量表**补索引,幂等。
//
// 为什么必须有这一步:proto2mysql 的 syncTableSchema 只在表**不存在**时执行完整的
// CREATE TABLE(索引在那条语句里);表已存在时它只 ADD/MODIFY/CHANGE COLUMN,
// 一条索引都不会建。于是任何一个"表已经由老版手写 DDL 建好"的库(以及所有从旧版本
// 升上来的环境),迁移之后列是齐的、索引是缺的 —— player_snapshot 少了 snapshot_guid
// 索引,消费者每落一条快照就全表扫一次,越跑越慢且没有任何报错。
//
// 覆盖判据是"前缀"而不是"同名":存量表的索引名是手写 DDL 起的(idx_zone_created),
// 与 proto2mysql 的 idx_<表名>_<序号> 对不上,但只要某条现有索引的**前若干列**正好是
// 想要的列序,优化器就能用,再建一条只是白占写入代价和空间。
func ensureIndexes(ctx context.Context, db *sql.DB, dbName, tableName, createDDL string) error {
	wanted := parseWantedIndexes(createDDL)
	if len(wanted) == 0 {
		return nil
	}

	existing, err := loadIndexColumns(ctx, db, dbName, tableName)
	if err != nil {
		return err
	}

	for _, w := range wanted {
		if indexCovered(existing, w.cols) {
			continue
		}
		quoted := make([]string, len(w.cols))
		for i, c := range w.cols {
			quoted[i] = "`" + c + "`"
		}
		stmt := fmt.Sprintf("CREATE INDEX `%s` ON `%s` (%s)", w.name, tableName, strings.Join(quoted, ","))
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("create index %s on %s: %w", w.name, tableName, err)
		}
		logx.Infof("[schema] table %s: created missing index %s (%s)", tableName, w.name, strings.Join(w.cols, ","))
		// 现建的这条也要进"已有"集合:同一次迁移里两条 wanted 可能互相覆盖。
		existing[w.name] = w.cols
	}
	return nil
}

// parseWantedIndexes 从 proto2mysql 生成的建表语句里取索引清单,这样索引的真源仍然只有
// proto 一处,名字也与"新库直接建出来"的完全一致。
func parseWantedIndexes(createDDL string) []wantedIndex {
	var out []wantedIndex
	for _, m := range ddlIndexRegex.FindAllStringSubmatch(createDDL, -1) {
		var cols []string
		for _, c := range ddlIndexColRegex.FindAllStringSubmatch(m[2], -1) {
			cols = append(cols, c[1])
		}
		if len(cols) > 0 {
			out = append(out, wantedIndex{name: m[1], cols: cols})
		}
	}
	return out
}

// loadIndexColumns 读线上表的全部索引(含 PRIMARY),值是按 SEQ_IN_INDEX 排好的列序。
func loadIndexColumns(ctx context.Context, db *sql.DB, dbName, tableName string) (map[string][]string, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT INDEX_NAME, COLUMN_NAME FROM INFORMATION_SCHEMA.STATISTICS
		  WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?
		  ORDER BY INDEX_NAME, SEQ_IN_INDEX`, dbName, tableName)
	if err != nil {
		return nil, fmt.Errorf("list indexes of %s: %w", tableName, err)
	}
	defer rows.Close()

	out := map[string][]string{}
	for rows.Next() {
		var idx, col string
		if err := rows.Scan(&idx, &col); err != nil {
			return nil, fmt.Errorf("scan indexes of %s: %w", tableName, err)
		}
		out[idx] = append(out[idx], col)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate indexes of %s: %w", tableName, err)
	}
	return out, nil
}

// indexCovered 判断 want 是否是某条现有索引的前缀列序(大小写不敏感:MySQL 列名如此)。
func indexCovered(existing map[string][]string, want []string) bool {
	for _, cols := range existing {
		if len(cols) < len(want) {
			continue
		}
		match := true
		for i, w := range want {
			if !strings.EqualFold(cols[i], w) {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

// warnIfLegacyTable 在同步一张**老手写 DDL 建出来的**表之前打一条显眼的日志。
//
// proto2mysql 按列注释里的 `pb:N` 认字段号;老表的列一个注释都没有,于是
// buildAlterClauses 会对**每一列**发 MODIFY COLUMN 来回填注释(顺带 longblob→mediumblob、
// varchar→mediumtext),等于一次整表重写。启动路径(Schema.AutoMigrate=true)只给这件事
// 5 分钟(svc.autoMigrateTimeout),表一大就会超时:进程侧三个 store 全置 nil、服务降级,
// MySQL 侧那条 ALTER 还在继续跑。
//
// 刻意**不**在这里改成"启动路径拒绝重写、只允许 -migrate":那会把所有存量 dev 库上的
// data_service 一次性锁死在 fail-closed 状态(store 全 nil = 回滚/流水/发号全不可用),
// 代价比它防的问题大。给的是一条能提前看见的信号 + 明确处方。
func warnIfLegacyTable(ctx context.Context, db *sql.DB, dbName string, table proto.Message, tableName string) error {
	rows, err := db.QueryContext(ctx,
		`SELECT COLUMN_NAME, COLUMN_COMMENT FROM INFORMATION_SCHEMA.COLUMNS
		  WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?`, dbName, tableName)
	if err != nil {
		return fmt.Errorf("list column comments of %s: %w", tableName, err)
	}
	defer rows.Close()

	unlabelled := 0
	total := 0
	for rows.Next() {
		var col, comment string
		if err := rows.Scan(&col, &comment); err != nil {
			return fmt.Errorf("scan column comments of %s: %w", tableName, err)
		}
		total++
		if !strings.HasPrefix(comment, "pb:") {
			unlabelled++
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate column comments of %s: %w", tableName, err)
	}
	if total > 0 && unlabelled > 0 {
		logx.Errorf("[schema] table %s has %d/%d columns without a pb:N comment (legacy hand-written DDL): "+
			"the next sync will MODIFY every one of them, i.e. rewrite the whole table. "+
			"Prefer running it once as `data_service -f <yaml> -migrate` (no time limit) instead of on the startup path (5 min cap).",
			tableName, unlabelled, total)
	}
	return nil
}

// assertColumnsPresent 漂移检查:proto 的每个字段在线上表都得有同名列。
// 只用于不走 CreateOrUpdateTable 的预建表,免得 proto 加了字段而 bootstrap DDL 忘了跟。
func assertColumnsPresent(ctx context.Context, db schemaReader, dbName string, table proto.Message, tableName string) error {
	fields := table.ProtoReflect().Descriptor().Fields()
	want := make([]string, 0, fields.Len())
	for i := 0; i < fields.Len(); i++ {
		want = append(want, string(fields.Get(i).Name()))
	}
	return assertColumnNamesPresent(ctx, db, dbName, tableName, want)
}

// assertColumnNamesPresent 按列名比对:want 里每一列在线上表都得有同名列(只比名字,不比类型)。
// 调用方是 assertColumnsPresent(列名由 proto 字段推出;路由表的 assertRouteTableShapes 也经由它)。
// "怎么查一张预建表的列齐不齐"是同一条知识,只写这一份。
func assertColumnNamesPresent(ctx context.Context, db schemaReader, dbName, tableName string, want []string) error {
	rows, err := db.QueryContext(ctx,
		`SELECT COLUMN_NAME FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?`,
		dbName, tableName)
	if err != nil {
		return fmt.Errorf("list columns of %s: %w", tableName, err)
	}
	defer rows.Close()

	have := make(map[string]bool)
	for rows.Next() {
		var col string
		if err := rows.Scan(&col); err != nil {
			return fmt.Errorf("scan columns of %s: %w", tableName, err)
		}
		have[col] = true
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate columns of %s: %w", tableName, err)
	}
	if len(have) == 0 {
		return fmt.Errorf("table %s is absent after bootstrap DDL", tableName)
	}

	var missing []string
	for _, name := range want {
		if !have[name] {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("table %s lacks required columns %v (declared by its proto message); "+
			"it is pre-created by bootstrap DDL (schema.go bootstrapTables), update that DDL", tableName, missing)
	}
	return nil
}

// assertUniqueColumns 形状检查:bootstrapUniqueColumns 里登记的每一列,在线上表都得有一条
// **恰好只含这一列**的唯一索引(UNIQUE KEY 或单列 PRIMARY KEY)。
// 与 assertColumnsPresent 一样只用于不走 CreateOrUpdateTable 的预建表,且同样 fail-closed:
// 这条键是业务不变量的唯一实现,缺了必须拒绝启动,而不是打一条警告接着跑(见 AGENTS.md §11.3
// "玩家资产和数据完整性路径默认 fail-closed")。
//
// 这里刻意不复用 loadIndexColumns:那个函数服务于 ensureIndexes 的"前缀覆盖"判据,不关心
// 唯一性;把 NON_UNIQUE 塞进它的返回值会让两个用途不同的判据挤在一个签名里。多一条
// INFORMATION_SCHEMA 查询只在迁移期跑一次,不值得为它把接口搅浑。
func assertUniqueColumns(ctx context.Context, db *sql.DB, dbName, tableName string) error {
	cols := bootstrapUniqueColumns[tableName]
	if len(cols) == 0 {
		return nil
	}

	uniqueIndexes, err := loadUniqueIndexColumns(ctx, db, dbName, tableName)
	if err != nil {
		return err
	}

	for _, want := range cols {
		if singleColumnUniqueIndex(uniqueIndexes, want) {
			continue
		}
		return fmt.Errorf("table %s has no single-column full-length UNIQUE index on %q "+
			"(a composite unique key does not count: it only makes the tuple unique; "+
			"a prefix index `%s(N)` does not count either: it would reject names that merely share a prefix); "+
			"the table is pre-created by bootstrap DDL (schema.go bootstrapTables) and this key is the only "+
			"enforcement of the invariant it guards, refusing to start on a table that cannot enforce it",
			tableName, want, want)
	}
	return nil
}

// uniqueIndexColumns 一条唯一索引的列清单。
// prefixed 记录其中**任何**一列带了前缀长度(SUB_PART);带前缀的索引不能当"整列唯一"用。
type uniqueIndexColumns struct {
	cols     []string
	prefixed bool
}

// loadUniqueIndexColumns 读一张表上全部 NON_UNIQUE=0 的索引(**含 PRIMARY**),
// 值是按 SEQ_IN_INDEX 排好的列序 + 是否带前缀长度。
//
// 两个调用方共用:assertUniqueColumns(判"这一列上有没有单列唯一约束")与
// hasNullableUniqueIndex(核唯一键恰好覆盖生成列全长)。
// "怎么读一张表的唯一索引"是同一条知识,抄第二份迟早在 SUB_PART 这类细节上漂移。
func loadUniqueIndexColumns(ctx context.Context, db *sql.DB, dbName, tableName string) (map[string]uniqueIndexColumns, error) {
	// SUB_PART 非 NULL = 这一列用了前缀长度,必须连列数一起读回来判(见 uniqueIndexColumns)。
	rows, err := db.QueryContext(ctx,
		`SELECT INDEX_NAME, COLUMN_NAME, SUB_PART FROM INFORMATION_SCHEMA.STATISTICS
		  WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? AND NON_UNIQUE = 0
		  ORDER BY INDEX_NAME, SEQ_IN_INDEX`, dbName, tableName)
	if err != nil {
		return nil, fmt.Errorf("list unique indexes of %s: %w", tableName, err)
	}
	defer rows.Close()

	uniqueIndexes := map[string]uniqueIndexColumns{}
	for rows.Next() {
		var idx, col string
		var subPart sql.NullInt64
		if err := rows.Scan(&idx, &col, &subPart); err != nil {
			return nil, fmt.Errorf("scan unique indexes of %s: %w", tableName, err)
		}
		e := uniqueIndexes[idx]
		e.cols = append(e.cols, col)
		e.prefixed = e.prefixed || subPart.Valid
		uniqueIndexes[idx] = e
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate unique indexes of %s: %w", tableName, err)
	}
	return uniqueIndexes, nil
}

// singleColumnUniqueIndexNames 返回 uniqueIndexes 里**只含 col 这一列、且不带前缀长度**的索引名
// (含 PRIMARY;列名大小写不敏感:MySQL 列名如此)。结果按名字排序,好让调用方的选择是确定的。
//
// prefixed 必须连着整条索引一起判,不能在查询里 `AND SUB_PART IS NULL` 过滤掉带前缀的行 ——
// 那会把 UNIQUE KEY (name_norm, other(10)) 削成只剩一列,反而把一条**组合**唯一键误判成
// 单列唯一键,正好放过这个守卫要拦的形状。
func singleColumnUniqueIndexNames(uniqueIndexes map[string]uniqueIndexColumns, col string) []string {
	var names []string
	for name, idx := range uniqueIndexes {
		if !idx.prefixed && len(idx.cols) == 1 && strings.EqualFold(idx.cols[0], col) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// singleColumnUniqueIndex 判断 col 上有没有这样一条索引。
func singleColumnUniqueIndex(uniqueIndexes map[string]uniqueIndexColumns, col string) bool {
	return len(singleColumnUniqueIndexNames(uniqueIndexes, col)) > 0
}
