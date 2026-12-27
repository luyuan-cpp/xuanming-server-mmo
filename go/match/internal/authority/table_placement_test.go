package authority

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	dbopts "proto/db"
	"shared/authoritysql"
	"shared/rolefence"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// 两张落位清单照今天的 proto 核对。给清单里的表加减索引、改主键时这里会红:
//   - 分区列要在主键里,表有唯一键的话唯一键也要含它,TiDB 才收这条建表语句;
//   - 预切的表,主键和每条索引都要以打散 ID 打头。新加的索引以状态、时间或类型打头时不是补一行的事,要改成哈希分区。
func TestHotTablePlacementMatchesTableProtos(t *testing.T) {
	type tableKeys struct {
		primary, unique string
		indexes         []string
	}
	tables := map[string]tableKeys{}
	for _, message := range Tables() {
		options := message.ProtoReflect().Descriptor().Options()
		option := func(extension protoreflect.ExtensionType) string {
			value, _ := proto.GetExtension(options, extension).(string)
			return value
		}
		keys := tableKeys{primary: option(dbopts.E_OptionPrimaryKey), unique: option(dbopts.E_OptionUniqueKey)}
		if index := option(dbopts.E_OptionIndex); index != "" {
			keys.indexes = strings.Split(index, ";")
		}
		tables[option(dbopts.E_OptionTableName)] = keys
	}

	for table, column := range hashPartitionColumns {
		keys, found := tables[table]
		require.True(t, found, "%s 不在本库的表清单里", table)
		require.Contains(t, strings.Split(keys.primary, ","), column, "%s 的分区列不在主键里", table)
		if keys.unique != "" {
			require.Contains(t, strings.Split(keys.unique, ","), column, "%s 的唯一键不含分区列", table)
		}
	}

	scatteredIDs := []string{"player_id", "battle_id", "actor_id", "invitee_id", "applicant_id"}
	for _, placed := range presplitTables {
		keys, found := tables[placed.table]
		require.True(t, found, "%s 不在本库的表清单里", placed.table)
		require.NotContains(t, hashPartitionColumns, placed.table, "一张表只用一种落位")
		require.Empty(t, keys.unique, "%s 的唯一键也要切", placed.table)
		require.Len(t, strings.Split(keys.primary, ","), placed.primaryKeyColumns, "%s 的主键列数", placed.table)
		var indexes []authoritysql.SplitIndex
		for i, columns := range keys.indexes {
			indexes = append(indexes, authoritysql.SplitIndex{Name: fmt.Sprintf("idx_%s_%d", placed.table, i), Columns: len(strings.Split(columns, ","))})
		}
		require.Equal(t, indexes, placed.indexes, "%s 的二级索引", placed.table)
		leading := scatteredIDs
		if placed.shards > 0 {
			leading = []string{"shard_id", "stripe_id"}
			require.Zero(t, placed.shards%16, "%s 的片数要能切成 16 段", placed.table)
			require.Len(t, shardCuts(placed.shards), 15)
		}
		for _, columns := range append([]string{keys.primary}, keys.indexes...) {
			require.Contains(t, leading, strings.Split(columns, ",")[0], "%s 的键 (%s) 打头的列不对", placed.table, columns)
		}
	}
	require.Equal(t, []uint64{4, 8, 12, 16, 20, 24, 28, 32, 36, 40, 44, 48, 52, 56, 60}, shardCuts(64))
}

// 生产布局在真 TiDB 上走一遍:设表属性与预切可以重复执行;九张分区表的分区号都等于片号,本副本只读到自己那一片的行。
func TestTiDBHotTablePlacement(t *testing.T) {
	s := testPartitionedStore(t)
	install := testInstall(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var schema string
	require.NoError(t, s.DB.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&schema))
	for range 2 { // -migrate 每次都调
		require.NoError(t, placeHotTables(ctx, install, schema))
	}
	// 同库还有两张共用库自己建、自己设 deny 的表:写者登记的 writer_slot 与角色归属副本。
	want := map[string][]string{"allow": nil, "deny": {"writer_slot", rolefence.TableName}}
	for table := range hashPartitionColumns {
		want["allow"] = append(want["allow"], table)
	}
	for _, placed := range presplitTables {
		want["deny"] = append(want["deny"], placed.table)
	}
	for option, tables := range want {
		rows, err := install.QueryContext(ctx, "SELECT id FROM information_schema.attributes WHERE id LIKE ? AND attributes LIKE ?",
			"schema/"+schema+"/%", "%merge_option="+option+"%")
		require.NoError(t, err)
		var got []string
		for rows.Next() {
			var id string
			require.NoError(t, rows.Scan(&id))
			got = append(got, strings.TrimPrefix(id, "schema/"+schema+"/"))
		}
		require.NoError(t, rows.Err())
		require.NoError(t, rows.Close())
		require.ElementsMatch(t, tables, got, "merge_option=%s 的表", option)
	}

	const mine, theirs = uint64(64*9 + 2), uint64(64*9 + 3) // 片 2 与片 3
	s.BindWorkOwner(func(key string) bool { return key == workShardKey("placement", 2) })
	for table, column := range hashPartitionColumns {
		_, err := s.DB.ExecContext(ctx, "INSERT INTO "+table+"("+column+") VALUES(?),(?)", mine, theirs)
		require.NoError(t, err, table)
		source, owned, args := s.WorkShardScan("placement", table)
		require.Equal(t, table+" PARTITION (p2)", source)
		require.Equal(t, 1, countRows(t, s, "SELECT COUNT(*) FROM "+source), "%s 的 p2 里只有片 2 的行", table)
		require.Equal(t, 1, countRows(t, s, "SELECT COUNT(*) FROM "+source+" WHERE "+owned+" AND "+column+"=?", append(args, mine)...), table)
	}
}

// 帮战备战按 (kind, battle_id) 取意图原件:exit_prepared 的两种取值都找得到,别的类型、已作废的、别的局都不算。
func TestDirectTiDBPayloadByBattle(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	for _, row := range []struct {
		kind                uint32
		owner, battle       uint64
		payload             string
		cancelled, prepared bool
	}{
		{kind: DirectKindGuildWar, owner: 1, battle: 900, payload: "prepared", prepared: true},
		{kind: DirectKindGuildWar, owner: 2, battle: 901, payload: "unprepared"},
		{kind: DirectKindGuildWar, owner: 3, battle: 902, payload: "cancelled", cancelled: true},
		{kind: DirectKindGuildActivity, owner: 4, battle: 903, payload: "other kind", prepared: true},
	} {
		_, err := s.DB.ExecContext(ctx, "INSERT INTO match_direct_intent(kind,owner_id,battle_id,payload,cancelled,exit_prepared) VALUES(?,?,?,?,?,?)",
			row.kind, row.owner, row.battle, []byte(row.payload), row.cancelled, row.prepared)
		require.NoError(t, err)
	}
	for battle, want := range map[uint64]string{900: "prepared", 901: "unprepared", 902: "", 903: "", 904: ""} {
		payload, err := s.DirectPayloadByBattle(ctx, DirectKindGuildWar, battle)
		require.NoError(t, err)
		require.Equal(t, want, string(payload), "battle %d", battle)
	}
}
