package authoritysql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"slices"
	"strings"
	"testing"
)

// PresplitByScatteredID 发的 SPLIT:聚簇表只有行数据一条(没有单独的主键索引),切点是 i×2^59(i=1..15),并且过迁移账号的语句白名单。
// 切点写成字面量,不用被测代码的算法再算一遍。
func TestPresplitByScatteredIDStatements(t *testing.T) {
	const bounds = "(576460752303423488), (1152921504606846976), (1729382256910270464), (2305843009213693952), " +
		"(2882303761517117440), (3458764513820540928), (4035225266123964416), (4611686018427387904), " +
		"(5188146770730811392), (5764607523034234880), (6341068275337658368), (6917529027641081856), " +
		"(7493989779944505344), (8070450532247928832), (8646911284551352320)"
	want := []string{"SPLIT TABLE `mmorpg_mail`.`role_fence` BY " + bounds}
	got := presplitStatements("mmorpg_mail", "role_fence", 1, ScatteredIDCuts(), nil)
	if !slices.Equal(got, want) {
		t.Fatalf("pre-split statements\n got: %q\nwant: %q", got, want)
	}
	requireSchemaOnlyStatements(t, got)
}

// PresplitResidentTable 的多列形式:行数据按主键值切,每个切点给全主键的每一列;每条索引按同一组首列切点切,后几列补 0。
// 索引名和列数用收件箱条目表的唯一键和一条索引,切点只取两个,免得字面量太长。
func TestPresplitResidentTableStatements(t *testing.T) {
	indexes := []SplitIndex{{Name: "uk_player_inbox_item", Columns: 4}, {Name: "idx_player_inbox_item_0", Columns: 3}}
	got := presplitStatements("mmorpg_player_inbox", "player_inbox_item", 4, []uint64{4, 8}, indexes)
	want := []string{
		"SPLIT TABLE `mmorpg_player_inbox`.`player_inbox_item` BY (4,0,0,0), (8,0,0,0)",
		"SPLIT TABLE `mmorpg_player_inbox`.`player_inbox_item` INDEX `uk_player_inbox_item` BY (4,0,0,0), (8,0,0,0)",
		"SPLIT TABLE `mmorpg_player_inbox`.`player_inbox_item` INDEX `idx_player_inbox_item_0` BY (4,0,0), (8,0,0)",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("pre-split statements\n got: %q\nwant: %q", got, want)
	}
	requireSchemaOnlyStatements(t, got)

	// 入参不成形时一条语句都不发:没有切点、主键列数小于 1、索引名不是标识符、把主键当二级索引传、索引列数小于 1。
	conn := &catalogFakeConn{version: []driver.Value{"8.0.11-TiDB-v8.5.2", "TiDB Server"}}
	db := sql.OpenDB(&catalogFakeConnector{conn: conn})
	defer db.Close()
	for name, call := range map[string]func() error{
		"no cuts": func() error {
			return PresplitResidentTable(context.Background(), db, "game_1", "t", 4, nil, indexes)
		},
		"zero primary key columns": func() error {
			return PresplitResidentTable(context.Background(), db, "game_1", "t", 0, []uint64{4}, nil)
		},
		"bad index name": func() error {
			return PresplitResidentTable(context.Background(), db, "game_1", "t", 1, []uint64{4}, []SplitIndex{{Name: "a`b", Columns: 1}})
		},
		"primary key passed as an index": func() error {
			return PresplitResidentTable(context.Background(), db, "game_1", "t", 1, []uint64{4}, []SplitIndex{{Name: "PRIMARY", Columns: 1}})
		},
		"zero index columns": func() error {
			return PresplitResidentTable(context.Background(), db, "game_1", "t", 1, []uint64{4}, []SplitIndex{{Name: "idx_t_0"}})
		},
	} {
		if err := call(); err == nil || len(conn.queries) != 0 || len(conn.execs) != 0 {
			t.Fatalf("%s must be refused before any statement: err=%v queries=%q execs=%q", name, err, conn.queries, conn.execs)
		}
	}
}

// PresplitByScatteredID:MySQL 上只读一次版本,别的都不发;TiDB 上先核主键是聚簇、再设禁止合并、再发 SPLIT;
// 表不是聚簇时 ALTER 和 SPLIT 一条都不发;SPLIT 没有结果行算失败。
func TestPresplitByScatteredIDActsOnTiDBOnly(t *testing.T) {
	tidb := []driver.Value{"8.0.11-TiDB-v8.5.2", "TiDB Server"}
	run := func(conn *catalogFakeConn) error {
		db := sql.OpenDB(&catalogFakeConnector{conn: conn})
		defer db.Close()
		return PresplitByScatteredID(context.Background(), db, "game_1", "role_fence")
	}

	onMySQL := &catalogFakeConn{}
	if err := run(onMySQL); err != nil || len(onMySQL.execs) != 0 || len(onMySQL.queries) != 1 {
		t.Fatalf("MySQL must only be asked for its version: err=%v execs=%q queries=%q", err, onMySQL.execs, onMySQL.queries)
	}

	onTiDB := &catalogFakeConn{version: tidb}
	if err := run(onTiDB); err != nil {
		t.Fatalf("PresplitByScatteredID on TiDB: %v", err)
	}
	wantExecs := []string{"ALTER TABLE `game_1`.`role_fence` ATTRIBUTES 'merge_option=deny'"}
	wantSplits := presplitStatements("game_1", "role_fence", 1, ScatteredIDCuts(), nil)
	// 查询依次是:读版本、读 TIDB_PK_TYPE、读版本(DenyRegionMerge 自己再读一次)、读表属性、一条 SPLIT。
	if !slices.Equal(onTiDB.execs, wantExecs) || len(onTiDB.queries) != 5 ||
		!strings.Contains(onTiDB.queries[1], "TIDB_PK_TYPE") || !slices.Equal(onTiDB.queries[4:], wantSplits) {
		t.Fatalf("execs = %q, queries = %q; want execs %q, the second query to read TIDB_PK_TYPE and the last query %q", onTiDB.execs, onTiDB.queries, wantExecs, wantSplits)
	}

	nonclustered := &catalogFakeConn{version: tidb, pkType: "NONCLUSTERED"}
	if err := run(nonclustered); err == nil || len(nonclustered.execs) != 0 || len(nonclustered.queries) != 2 {
		t.Fatalf("a non-clustered table must be refused before ALTER and SPLIT: err=%v execs=%q queries=%q", err, nonclustered.execs, nonclustered.queries)
	}

	noResultRow := &catalogFakeConn{version: tidb, mergeDenied: 1, splitRows: [][]driver.Value{}}
	if err := run(noResultRow); err == nil {
		t.Fatal("a SPLIT that returns no result row must be reported as a failure")
	}
}

// RequireClusteredPrimaryKeys:MySQL 上只读一次版本;TiDB 上逐表读 TIDB_PK_TYPE,碰到一张不是聚簇的就报错并点出表名。
func TestRequireClusteredPrimaryKeys(t *testing.T) {
	tidb := []driver.Value{"8.0.11-TiDB-v8.5.2", "TiDB Server"}
	run := func(conn *catalogFakeConn) error {
		db := sql.OpenDB(&catalogFakeConnector{conn: conn})
		defer db.Close()
		return RequireClusteredPrimaryKeys(context.Background(), db, "game_1", []string{"account_role", "player_name"})
	}

	onMySQL := &catalogFakeConn{}
	if err := run(onMySQL); err != nil || len(onMySQL.queries) != 1 {
		t.Fatalf("MySQL must only be asked for its version: err=%v queries=%q", err, onMySQL.queries)
	}

	clustered := &catalogFakeConn{version: tidb}
	if err := run(clustered); err != nil || len(clustered.queries) != 3 || len(clustered.execs) != 0 {
		t.Fatalf("clustered tables on TiDB must pass with one read per table: err=%v queries=%q execs=%q", err, clustered.queries, clustered.execs)
	}

	nonclustered := &catalogFakeConn{version: tidb, pkType: "NONCLUSTERED"}
	if err := run(nonclustered); err == nil || !strings.Contains(err.Error(), "game_1.account_role") || len(nonclustered.queries) != 2 {
		t.Fatalf("the first non-clustered table must be reported by name: err=%v queries=%q", err, nonclustered.queries)
	}
}

// RequireEveryTableClustered(各逻辑库迁移的最后一步):MySQL 上只读一次版本;TiDB 上整库读一次布局,
// 视图不算,非聚簇的表(TiDB 把没有主键的表也报成 NONCLUSTERED)全部按名字报出来,一条语句都不执行。
func TestRequireEveryTableClustered(t *testing.T) {
	tidb := []driver.Value{"8.0.11-TiDB-v8.5.2", "TiDB Server"}
	run := func(conn *catalogFakeConn) error {
		db := sql.OpenDB(&catalogFakeConnector{conn: conn})
		defer db.Close()
		return RequireEveryTableClustered(context.Background(), db, "game_1")
	}
	legacyRows := [][]driver.Value{
		{"player_store", "BASE TABLE", "CLUSTERED"},
		{"legacy_b", "BASE TABLE", "NONCLUSTERED"},
		{"some_view", "VIEW", "NONCLUSTERED"},
		{"legacy_a", "BASE TABLE", "NONCLUSTERED"},
	}

	onMySQL := &catalogFakeConn{tableLayouts: legacyRows}
	if err := run(onMySQL); err != nil || len(onMySQL.queries) != 1 {
		t.Fatalf("MySQL must only be asked for its version: err=%v queries=%q", err, onMySQL.queries)
	}

	clustered := &catalogFakeConn{version: tidb, tableLayouts: [][]driver.Value{
		{"player_store", "BASE TABLE", "CLUSTERED"}, {"some_view", "VIEW", "NONCLUSTERED"},
	}}
	if err := run(clustered); err != nil || len(clustered.queries) != 2 || clustered.argLens[1] != 1 || len(clustered.execs) != 0 {
		t.Fatalf("a database whose tables are all clustered must pass with one read of the whole database: err=%v queries=%q execs=%q", err, clustered.queries, clustered.execs)
	}

	legacy := &catalogFakeConn{version: tidb, tableLayouts: legacyRows}
	err := run(legacy)
	if err == nil || !strings.Contains(err.Error(), "legacy_a, legacy_b") || strings.Contains(err.Error(), "player_store") ||
		strings.Contains(err.Error(), "some_view") || len(legacy.execs) != 0 {
		t.Fatalf("every non-clustered table must be reported by name, clustered tables and views must not: err=%v execs=%q", err, legacy.execs)
	}
}

// requireSchemaOnlyStatements 核这些 SPLIT 过迁移账号的语句白名单,而写者账号发不了。
func requireSchemaOnlyStatements(t *testing.T, statements []string) {
	t.Helper()
	for _, statement := range statements {
		if err := validatePermissionStatement(statement, permissionSchema); err != nil {
			t.Fatalf("the schema account must be allowed to send %q: %v", statement, err)
		}
		if err := validatePermissionStatement(statement, permissionWriter); err == nil {
			t.Fatalf("a writer account must not be allowed to send %q", statement)
		}
	}
}
