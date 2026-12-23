package data

// table_placement_test.go —— 热表按玩家哈希分区(docs/design/horizontal-scale-logical-db.md §8.7)的结构回归,不连库:
// 分区声明对着今天的 proto 核;碰分区表的每一条语句要么只读一个分区,要么登记了为什么读多个。
// 「后台扫描只读本副本负责的分区」由 economy_repo_test.go 的 TestListDueQueryPutsShardFilterBeforeLimit、
// TestCleanupCandidateQueriesPutShardFilterBeforeLimit 钉住。

import (
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	dbopts "proto/db"
	"shared/workshard"
	"shared/workshard/workshardtest"
)

// 分区声明照今天的 proto 核对:分区列在主键里,表有唯一键的话唯一键也含它(TiDB 才收这条建表语句,schemamigrate 建表前也核);
// 分区数等于后台分工片数,分区号才等于片号。改主键、加唯一键、把表挪出 Tables() 时这里会红。
func TestHashPartitionsMatchTableProtos(t *testing.T) {
	type tableKeys struct{ primary, unique string }
	tables := map[string]tableKeys{}
	for _, message := range Tables() {
		options := message.ProtoReflect().Descriptor().Options()
		option := func(extension protoreflect.ExtensionType) string {
			value, _ := proto.GetExtension(options, extension).(string)
			return value
		}
		tables[option(dbopts.E_OptionTableName)] = tableKeys{primary: option(dbopts.E_OptionPrimaryKey), unique: option(dbopts.E_OptionUniqueKey)}
	}

	partitions := HashPartitions()
	if len(partitions) != len(hashPartitionedTables) {
		t.Fatalf("hashPartitionedTables 里有重复的表: %v", hashPartitionedTables)
	}
	for table, partition := range partitions {
		keys, found := tables[table]
		if !found {
			t.Fatalf("%s 不在本库的表清单里", table)
		}
		if partition.Count != workshard.Shards {
			t.Fatalf("%s 的分区数 %d 不等于后台分工片数 %d,分区号就不是片号了", table, partition.Count, workshard.Shards)
		}
		if !containsColumn(keys.primary, partition.Column) {
			t.Fatalf("%s 的分区列 %s 不在主键 (%s) 里", table, partition.Column, keys.primary)
		}
		if keys.unique != "" && !containsColumn(keys.unique, partition.Column) {
			t.Fatalf("%s 的唯一键 (%s) 不含分区列 %s", table, keys.unique, partition.Column)
		}
	}
}

func containsColumn(columns, column string) bool {
	for _, name := range strings.Split(columns, ",") {
		if name == column {
			return true
		}
	}
	return false
}

// multiPartitionStatements 是有意读多个分区的语句(按语句文本里的一段认),值是原因。
// 新加一条之前先想清楚能不能带上 player_id;登记了却不再出现的条目,下面的用例会报出来。
var multiPartitionStatements = map[string]string{
	"FROM guild_asset_op WHERE `op_id` = ? LIMIT 2":                                                              "只带 op_id 的入口(人工终结、assetopfix 读行)先查这行属于哪个玩家:op_id 是主键前缀,每个分区各探一次",
	"FROM guild_asset_op WHERE `status` = ? AND `created_ms` < ? ORDER BY `created_ms` ASC, `op_id` ASC LIMIT ?": "assetopfix 列卡住的未决行,要看全部玩家",
	"FROM guild_asset_op WHERE `status` = ? ORDER BY `next_attempt_ms` ASC, `op_id` ASC LIMIT ?) AS head":        "最老未决行的 gauge,要看全部分区;行数封顶",
	"FROM guild_asset_op WHERE `status` = ? AND `op_id` > ? ORDER BY `op_id` ASC LIMIT ?":                        "日对账翻全部未决行,只在当选的那一个副本上跑",
	"FROM guild_asset_op WHERE `status` = ? AND `created_ms` < ? AND `op_id` > ? ORDER BY `op_id` ASC LIMIT ?":   "自动放弃的候选读,只在当选的那一个副本上跑",
	"WHERE `guild_id` = ? AND `kind` = ? AND `ref_id` = ? AND `status` = ? LIMIT 1":                              "按帮查在途的徽记买断:单绑定的是帮会,下单的帮主可能已交接退帮",
	"WHERE `guild_id` = ? AND `kind` = ? AND `status` = ? AND `deadline_ms` > ? ORDER BY `op_id`":                "解散时按帮找还能中止的在途买断,一次解散跑一次",
	"o.`updated_ms` FROM guild_asset_op o":                                                                       "回档对账按玩家列表查:player_id IN (…) 在 appliedOpsSQL 拼的下一段里,TiDB 按列表里的玩家裁剪分区",
}

// 碰分区表的每一条语句,要么每处都带 player_id 等值(只读一个分区),要么登记在 multiPartitionStatements 里。
// 这里红了,说明新加或改动的语句在 TiDB 上要把 64 个分区各读一遍 —— 带上 player_id,或者确认它该读多个分区并登记原因。
func TestPartitionedTableStatementsReadOnePartition(t *testing.T) {
	workshardtest.CheckStatementsReadOnePartition(t, ".", workshardtest.PartitionedTables{
		Column:         "player_id",
		Tables:         hashPartitionedTables,
		MultiPartition: multiPartitionStatements,
		MinStatements:  30,
	})
}
