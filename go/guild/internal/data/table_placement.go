package data

import (
	"context"
	"database/sql"
	"fmt"

	"schemamigrate"
	"shared/authoritysql"
	"shared/workshard"
)

// 帮会库的热表在 TiDB 上怎么铺开(docs/design/horizontal-scale-logical-db.md §8.7「其余库同样形状的索引」)。MySQL 上不分区。
//
// hashPartitionedTables 里的表按 player_id 哈希分成 workshard.Shards 个区,分区号 = player_id % 64 = 重投与清理按玩家分工的片号:
//   - guild_asset_op:到期扫描的索引 (status, next_attempt_ms, …) 每次入行、重排、终结都写在时间的末尾,不分区就只有一个末尾 Region,
//     预切、加节点都分不开;分区之后每条索引有 64 个末尾,重投和终态清理各副本只读自己负责的分区。
//   - guild_client_request:(created_ms) 是纯时间的索引,每笔带幂等键的捐献、兑换、买断都往末尾写一条。
//   - guild_daily_counter:(period_key) 在每个新周期开头,全体玩家的第一笔计数都落在同一小段里。
//
// 分区列必须在主键和唯一键里(schemamigrate 建表前核),所以 guild_asset_op 的主键是 (op_id, player_id);另两张的主键本来就以 player_id 打头。
// 碰这三张表的语句要么带 player_id 等值(只读一个分区),要么在语句旁写明为什么读多个分区(清单由 table_placement_test.go 钉住)。
// 上线后改不了:分区子句在建表语句里,登记在 docs/design/launch-irreversible-parameters.md 第 1 节。
// 本库其余的表为什么不分区,见设计文档同一节的逐表结论;其中分不了区、又有同样形状索引的,用下面的片号列。
var hashPartitionedTables = []string{"guild_asset_op", "guild_client_request", "guild_daily_counter"}

// hashPartitionColumn 是 hashPartitionedTables 里每张表的分区列。只读自己分区的后台扫描把它交给 workshard.Filter.From 核对:
// 分工用的列不是它,片号就对不上分区号,那时读整张表。
const hashPartitionColumn = "player_id"

// workShardColumn 是存片号的列:片号 = 主键 % 64(workshard.ShardOf),插入时写,之后不变,只写不读。guild_trial_battle、
// guild_trial_launch、guild_trial_lobby、guild_war_bounty、guild_war_battle、guild_jianghu_grudge_applied 六张表给后台循环用的索引
// 都以它打头((work_shard, 状态, 时间) 或 (work_shard, 时间)):不带片号,每个状态只有一个写入末尾,全服的写入都挤在这几个末尾上;
// 加了片号,末尾变成 64 × 状态数个(docs/design/horizontal-scale-logical-db.md §8.7「片号列打头的索引」)。
// 它们前台按帮、按玩家或按主键读,没有能分区的列。
const workShardColumn = "work_shard"

// everyWorkShard 是按片号列读全部片的条件。上面这些表的后台循环不按片分工(认领靠逐行的条件更新或行锁),所以每次把 64 个片号
// 都列出来:少了这一段,索引首列没有等值,整条索引用不上,循环退成读整张表。实参接在语句其余实参之前。
var everyWorkShard = workshard.AllShardsColumnFilter(workShardColumn)

// HashPartitions 是给 schemamigrate 的分区声明:建表时带分区子句,之后每次启动核对布局,不符就是需人工(-migrate 以退出码 4 停下)。
func HashPartitions() map[string]schemamigrate.HashPartition {
	partitions := make(map[string]schemamigrate.HashPartition, len(hashPartitionedTables))
	for _, table := range hashPartitionedTables {
		partitions[table] = schemamigrate.HashPartition{Column: hashPartitionColumn, Count: workshard.Shards}
	}
	return partitions
}

// KeepPartitionsApart 给每张分区表设表属性,PD 不再把空分区合成一个 Region(理由见 authoritysql.KeepPartitionRegionsApart)。
// 在 -migrate 里、建表之后调用;可重复执行,MySQL 上什么都不做。
func KeepPartitionsApart(ctx context.Context, db *sql.DB) error {
	for _, table := range hashPartitionedTables {
		if err := authoritysql.KeepPartitionRegionsApart(ctx, db, DatabaseName, table); err != nil {
			return fmt.Errorf("keep partition regions of %s apart: %w", table, err)
		}
	}
	return nil
}
