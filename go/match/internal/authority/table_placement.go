package authority

import (
	"context"
	"database/sql"

	"schemamigrate"
	"shared/authoritysql"
)

// 匹配库热表在 TiDB 上的落位(docs/design/horizontal-scale-logical-db.md §8.7)。一张新表只有一个 Region,不处理的话
// 开服流量全压在它所在的那个 TiKV 上。按键的样子分两种做法,两种都不在的表不用处理,逐表的理由在上面那份文档里:
//
//   - 哈希分区(hashPartitionColumns):每场战斗都写、又有「状态 + 时间」打头的索引的表。这种索引的写入总落在时间的末尾,
//     预切没有用:切得再细,末尾也只有一段。按 ID 分成 WorkShards 个分区之后,每条索引就有 WorkShards 个末尾。
//   - 预切(presplitTables):主键和每条索引都以打散 ID 打头的表。写入本来就均匀,开服前切开、不让 PD 合回去就够了。
//     锦标赛的分片计数与闸、排位成局闸也在这里:表小、键少,写与锁全落在一个 Region 上,按大小永远分裂不开;主键以片号(条号)打头,按片号切。
//
// MySQL 上两种都不做。

// hashPartitionColumns 是哈希分区的表和它的分区列。分区列就是后台按片分工的那一列(work_owner.go),分区号等于片号,
// 所以每个副本的扫描只读自己那几片的分区。列必须在主键里,表有唯一键的话唯一键也得含它(TiDB 的限制,schemamigrate 建表前会核)。
// 加表或换列时,shared/authoritysql/statement.go 的建表语句白名单要一起改。
var hashPartitionColumns = map[string]string{
	"match_authority_ticket":         "player_id",
	"match_battle_completion":        "battle_id",
	"match_battle_settlement_source": "player_id",
	"match_direct_intent":            "owner_id",
	"match_formation":                "battle_id",
	"match_join_intent":              "player_id",
	"team_action_receipt":            "actor_id",
	"team_authority":                 "team_id",
	"team_launch":                    "actor_id",
}

// presplitTables 是要预切的表:主键列数和要切的二级索引。切点是打散 ID 的等分点;shards 不为 0 的表主键以片号打头,
// 切点是片号 0..shards-1 的 16 等分点。加减索引、改主键时 TestHotTablePlacementMatchesTableProtos 会红,照 proto 改这里。
var presplitTables = []struct {
	table             string
	primaryKeyColumns int
	indexes           []authoritysql.SplitIndex
	shards            uint64
}{
	{table: "match_network_profile", primaryKeyColumns: 1},
	{table: "match_battle_report", primaryKeyColumns: 1},
	{table: "match_player_battle_report", primaryKeyColumns: 3},
	{table: "team_membership", primaryKeyColumns: 1},
	{table: "team_invite_index", primaryKeyColumns: 2, indexes: []authoritysql.SplitIndex{{Name: "idx_team_invite_index_0", Columns: 3}}},
	{table: "team_application_index", primaryKeyColumns: 2, indexes: []authoritysql.SplitIndex{{Name: "idx_team_application_index_0", Columns: 3}}},
	{table: "team_launch_role", primaryKeyColumns: 4, indexes: []authoritysql.SplitIndex{{Name: "idx_team_launch_role_0", Columns: 5}}},
	{table: "match_ranked_unsettled", primaryKeyColumns: 1},
	{table: "match_ranked_admission_gate", primaryKeyColumns: 1, shards: rankedAdmissionGateStripes},
	{table: "match_tournament_tally", primaryKeyColumns: 4, shards: tournamentTallyShards},
	{table: "match_tournament_gate", primaryKeyColumns: 3, shards: tournamentGateStripes},
}

// shardCuts 是片号 0..shards-1 的切点,切成 16 段(与打散 ID 的预切段数相同);shards 要能被 16 整除。
func shardCuts(shards uint64) []uint64 {
	const segments = 16
	cuts := make([]uint64, 0, segments-1)
	for shard := shards / segments; shard < shards; shard += shards / segments {
		cuts = append(cuts, shard)
	}
	return cuts
}

// hashPartitions 是建表与核对用的分区声明(schemaOptions)。
func hashPartitions() map[string]schemamigrate.HashPartition {
	partitions := make(map[string]schemamigrate.HashPartition, len(hashPartitionColumns))
	for table, column := range hashPartitionColumns {
		partitions[table] = schemamigrate.HashPartition{Column: column, Count: WorkShards}
	}
	return partitions
}

// placeHotTables 给分区表设表属性、给另一组表预切;分区本身在建表时就带上了。
// 可重复执行,-migrate 每次都调:BR 恢复和搬库都不带表属性与切点,重跑一次补回。
func placeHotTables(ctx context.Context, db *sql.DB, schema string) error {
	for table := range hashPartitionColumns {
		if err := authoritysql.KeepPartitionRegionsApart(ctx, db, schema, table); err != nil {
			return err
		}
	}
	for _, t := range presplitTables {
		cuts := authoritysql.ScatteredIDCuts()
		if t.shards > 0 {
			cuts = shardCuts(t.shards)
		}
		if err := authoritysql.PresplitResidentTable(ctx, db, schema, t.table, t.primaryKeyColumns, cuts, t.indexes); err != nil {
			return err
		}
	}
	return nil
}
