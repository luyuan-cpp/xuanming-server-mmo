package data

import (
	"context"
	"database/sql"
	"fmt"

	"schemamigrate"
	"shared/authoritysql"
	"shared/workshard"
)

// 交易库的热表在 TiDB 上怎么铺开(docs/design/horizontal-scale-logical-db.md §8.7「其余库同样形状的索引」)。MySQL 上不分区。
//
// hashPartitionedTables 里的表按 player_id 哈希分成 workshard.Shards 个区,分区号 = player_id % 64 = 后台按玩家分工的片号:
//   - trade_asset_op:到期扫描的索引 (status, next_attempt_ms, …) 每次入行、重排、终结都写在时间的末尾,不分区就只有一个末尾 Region,
//     预切、加节点都分不开;分区之后每条索引有 64 个末尾,重投、终态清理、收据 ACK 各副本只读自己负责的分区。
//
// 分区列必须在主键和唯一键里(schemamigrate 建表前核),所以 trade_asset_op 的主键是 (op_id, player_id)。
// 碰这张表的语句要么带 player_id 等值(只读一个分区),要么在语句旁写明为什么读多个分区(清单由 table_placement_test.go 钉住)。
// 上线后改不了:分区子句在建表语句里,登记在 docs/design/launch-irreversible-parameters.md 第 1 节。
// trade_commerce 等其余的表为什么不分区,见设计文档同一节的逐表结论。
var hashPartitionedTables = []string{AssetOpTableName}

// hashPartitionColumn 是 hashPartitionedTables 里每张表的分区列。只读自己分区的后台扫描把它交给 workshard.Filter.From 核对:
// 分工用的列不是它,片号就对不上分区号,那时读整张表。
const hashPartitionColumn = "player_id"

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

// ConfigureHashPartitions 告诉仓库这台库上的热表是不是按 HashPartitions 建的:TiDB 是,MySQL 不是。
// 为真时后台扫描的来源带 PARTITION 子句,只读本副本负责的分区;没分区的表带这个子句会报错,所以要由装配方按档位给。
// 启动时调一次,在仓库交给任何后台循环之前。
func (r *AssetOpRepo) ConfigureHashPartitions(partitioned bool) { r.partitioned = partitioned }
