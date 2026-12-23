package authoritysql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"
	databasepb "proto/common/database"
	dbopts "proto/db"
)

type catalogFakeRows struct {
	cols []string
	rows [][]driver.Value
	idx  int
}

func (r *catalogFakeRows) Columns() []string { return r.cols }
func (r *catalogFakeRows) Close() error      { return nil }
func (r *catalogFakeRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.idx])
	r.idx++
	return nil
}

type catalogFakeConn struct {
	colRows [][]driver.Value
	idxRows [][]driver.Value
	// version 是 SELECT VERSION(),@@version_comment 回的一行,nil 时回 MySQL;partitionRows 是 writer_slot 的分区行。
	version       []driver.Value
	partitionRows [][]driver.Value
	// mergeDenied 是 information_schema.attributes 回的 COUNT(*);attributeIDs、execs 记下查过的属性 ID 和执行过的语句。
	mergeDenied  int64
	attributeIDs []string
	execs        []string
	queries      []string
	argLens      []int
	// splitRows 是 SPLIT TABLE 回的结果行;nil 时回一行,空切片表示没有结果行。
	splitRows [][]driver.Value
	// pkType 是 information_schema.tables 回的 TIDB_PK_TYPE;空串时回 CLUSTERED。
	pkType string
	// tableLayouts 是整库读布局(RequireEveryTableClustered)回的行:表名、表类型、TIDB_PK_TYPE。
	tableLayouts [][]driver.Value
}

func (c *catalogFakeConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	c.execs = append(c.execs, query)
	return driver.RowsAffected(0), nil
}

func (*catalogFakeConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unexpected prepare")
}
func (*catalogFakeConn) Begin() (driver.Tx, error) { return nil, errors.New("unexpected begin") }
func (*catalogFakeConn) Close() error              { return nil }
func (c *catalogFakeConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.queries = append(c.queries, query)
	c.argLens = append(c.argLens, len(args))
	if strings.Contains(query, "information_schema.columns") {
		return &catalogFakeRows{cols: []string{"table_name", "column_name"}, rows: c.colRows}, nil
	}
	if strings.Contains(query, "information_schema.statistics") {
		return &catalogFakeRows{cols: []string{"table_name", "index_name", "column_name", "non_unique", "sub_part"}, rows: c.idxRows}, nil
	}
	if query == "SELECT VERSION(),@@version_comment" {
		version := c.version
		if version == nil {
			version = []driver.Value{"8.0.36", "MySQL Community Server - GPL"}
		}
		return &catalogFakeRows{cols: []string{"VERSION()", "@@version_comment"}, rows: [][]driver.Value{version}}, nil
	}
	if strings.Contains(query, "information_schema.partitions") {
		return &catalogFakeRows{cols: []string{"partition_method", "partition_expression"}, rows: c.partitionRows}, nil
	}
	if strings.Contains(query, "information_schema.attributes") {
		for _, arg := range args {
			c.attributeIDs = append(c.attributeIDs, stringValue(arg.Value))
		}
		return &catalogFakeRows{cols: []string{"COUNT(*)"}, rows: [][]driver.Value{{c.mergeDenied}}}, nil
	}
	if strings.Contains(query, "table_type") {
		return &catalogFakeRows{cols: []string{"table_name", "table_type", "TIDB_PK_TYPE"}, rows: c.tableLayouts}, nil
	}
	if strings.Contains(query, "TIDB_PK_TYPE") {
		pkType := c.pkType
		if pkType == "" {
			pkType = "CLUSTERED"
		}
		return &catalogFakeRows{cols: []string{"TIDB_PK_TYPE"}, rows: [][]driver.Value{{pkType}}}, nil
	}
	if strings.HasPrefix(query, "SPLIT TABLE ") {
		rows := c.splitRows
		if rows == nil {
			rows = [][]driver.Value{{int64(0), "1.0"}}
		}
		return &catalogFakeRows{cols: []string{"TOTAL_SPLIT_REGION", "SCATTER_FINISH_RATIO"}, rows: rows}, nil
	}
	return nil, errors.New("unexpected query: " + query)
}

type catalogFakeConnector struct {
	conn     *catalogFakeConn
	connects int
}

func (c *catalogFakeConnector) Connect(context.Context) (driver.Conn, error) {
	c.connects++
	return c.conn, nil
}
func (*catalogFakeConnector) Driver() driver.Driver { return opaqueDriver{} }

func healthyCatalogRows(t *testing.T) ([][]driver.Value, [][]driver.Value) {
	t.Helper()
	var colRows, idxRows [][]driver.Value
	for _, model := range []proto.Message{
		&databasepb.RouteMeta{}, &databasepb.SqlWriterRegistry{}, &databasepb.SqlWriterSlot{},
		&databasepb.SqlWriterLifecycleReceipt{}, &databasepb.SqlWriterDrainRun{},
		&databasepb.SqlWriterFreezeTicket{}, &databasepb.SqlWriterMaintenanceReceipt{},
	} {
		desc := model.ProtoReflect().Descriptor()
		table := proto.GetExtension(desc.Options(), dbopts.E_OptionTableName).(string)
		for i := 0; i < desc.Fields().Len(); i++ {
			colRows = append(colRows, []driver.Value{table, string(desc.Fields().Get(i).Name())})
		}
		pk := proto.GetExtension(desc.Options(), dbopts.E_OptionPrimaryKey).(string)
		for _, col := range strings.Split(pk, ",") {
			idxRows = append(idxRows, []driver.Value{table, "PRIMARY", strings.TrimSpace(col), int64(0), nil})
		}
	}
	for _, idx := range []struct {
		table, name string
		cols        []string
		nonUnique   int64
	}{
		{"writer_registry", "uk_principal_seq", []string{"sql_principal", "boot_seq"}, 0},
		{"writer_registry", "uk_instance", []string{"instance_id"}, 0},
		{"sql_writer_freeze_ticket", "uk_op_rev", []string{"operation_id", "attempt_revision"}, 0},
		{"sql_writer_freeze_ticket", "uk_freeze_req", []string{"freeze_request_id"}, 0},
		{"writer_lifecycle_receipt", "idx_kind_digest", []string{"kind", "request_digest"}, 1},
		{"writer_lifecycle_receipt", "idx_rev_req", []string{"catalog_revision", "request_id"}, 1},
	} {
		for _, col := range idx.cols {
			idxRows = append(idxRows, []driver.Value{idx.table, idx.name, col, idx.nonUnique, nil})
		}
	}
	return colRows, idxRows
}

func TestVerifyCatalogSchemaBatchesOnSingleConnectionAndEnforcesShape(t *testing.T) {
	colRows, idxRows := healthyCatalogRows(t)
	conn := &catalogFakeConn{colRows: colRows, idxRows: idxRows}
	connector := &catalogFakeConnector{conn: conn}
	db := sql.OpenDB(connector)
	defer db.Close()

	if err := VerifyCatalogSchema(context.Background(), db, "game"); err != nil {
		t.Fatalf("healthy catalog rejected: %v", err)
	}
	if connector.connects != 1 {
		t.Fatalf("expected 1 physical connection, got %d", connector.connects)
	}
	// 两条批读元数据,加一条读对端版本;MySQL 上不查分区。
	if len(conn.queries) != 3 {
		t.Fatalf("expected 2 batched metadata queries plus the server version, got %d: %v", len(conn.queries), conn.queries)
	}

	// 1. 缺正式 proto 列必须拒绝。
	missingCol := sql.OpenDB(&catalogFakeConnector{conn: &catalogFakeConn{colRows: colRows[1:], idxRows: idxRows}})
	defer missingCol.Close()
	if err := VerifyCatalogSchema(context.Background(), missingCol, "game"); err == nil {
		t.Fatal("missing proto column must be rejected")
	}

	// 2. 主键列缺失必须拒绝。
	missingPK := sql.OpenDB(&catalogFakeConnector{conn: &catalogFakeConn{colRows: colRows, idxRows: idxRows[1:]}})
	defer missingPK.Close()
	if err := VerifyCatalogSchema(context.Background(), missingPK, "game"); err == nil {
		t.Fatal("mismatched primary key must be rejected")
	}

	// 3. 唯一防复用索引退化为非唯一必须拒绝。
	nonUnique := make([][]driver.Value, len(idxRows))
	for i, r := range idxRows {
		cp := append([]driver.Value(nil), r...)
		if cp[0] == "writer_registry" && cp[1] == "uk_instance" {
			cp[3] = int64(1)
		}
		nonUnique[i] = cp
	}
	badUniqueDB := sql.OpenDB(&catalogFakeConnector{conn: &catalogFakeConn{colRows: colRows, idxRows: nonUnique}})
	defer badUniqueDB.Close()
	if err := VerifyCatalogSchema(context.Background(), badUniqueDB, "game"); err == nil {
		t.Fatal("non-unique index for unique check must be rejected")
	}

	// 4. 前缀索引(sub_part 非空)必须拒绝。
	prefixIdx := make([][]driver.Value, len(idxRows))
	for i, r := range idxRows {
		cp := append([]driver.Value(nil), r...)
		if cp[0] == "writer_registry" && cp[1] == "uk_principal_seq" && cp[2] == "sql_principal" {
			cp[4] = int64(32)
		}
		prefixIdx[i] = cp
	}
	badPrefixDB := sql.OpenDB(&catalogFakeConnector{conn: &catalogFakeConn{colRows: colRows, idxRows: prefixIdx}})
	defer badPrefixDB.Close()
	if err := VerifyCatalogSchema(context.Background(), badPrefixDB, "game"); err == nil {
		t.Fatal("prefix index must be rejected")
	}
}

// DenyRegionMerge:MySQL 上一条都不发;TiDB 上没设才发 ALTER … ATTRIBUTES,设过就不再发 DDL;查属性用小写的 schema/<库>/<表>。
func TestDenyRegionMergeAltersOnlyWhenMissing(t *testing.T) {
	tidb := []driver.Value{"8.0.11-TiDB-v8.5.2", "TiDB Server"}
	const id = "schema/game_1/writer_slot"
	for _, tc := range []struct {
		name      string
		version   []driver.Value
		denied    int64
		wantExecs []string
		wantIDs   []string
	}{
		{"MySQL", nil, 0, nil, nil},
		{"TiDB 没设", tidb, 0, []string{"ALTER TABLE `Game_1`.`writer_slot` ATTRIBUTES 'merge_option=deny'"}, []string{id}},
		{"TiDB 已设", tidb, 1, nil, []string{id}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := &catalogFakeConn{version: tc.version, mergeDenied: tc.denied}
			db := sql.OpenDB(&catalogFakeConnector{conn: conn})
			defer db.Close()
			if err := DenyWriterSlotRegionMerge(context.Background(), db, "Game_1"); err != nil {
				t.Fatalf("DenyWriterSlotRegionMerge: %v", err)
			}
			if !slices.Equal(conn.execs, tc.wantExecs) || !slices.Equal(conn.attributeIDs, tc.wantIDs) {
				t.Fatalf("execs = %q, attribute ids = %q; want %q, %q", conn.execs, conn.attributeIDs, tc.wantExecs, tc.wantIDs)
			}
		})
	}
}

// KeepPartitionRegionsApart 设的是 allow:deny 会让分区里删空的 Region 再也合不掉。查属性与防重发和 DenyRegionMerge 是同一份代码。
func TestKeepPartitionRegionsApartSetsMergeAllow(t *testing.T) {
	conn := &catalogFakeConn{version: []driver.Value{"8.0.11-TiDB-v8.5.2", "TiDB Server"}}
	db := sql.OpenDB(&catalogFakeConnector{conn: conn})
	defer db.Close()
	if err := KeepPartitionRegionsApart(context.Background(), db, "Game_1", "hot_table"); err != nil {
		t.Fatalf("KeepPartitionRegionsApart: %v", err)
	}
	want := []string{"ALTER TABLE `Game_1`.`hot_table` ATTRIBUTES 'merge_option=allow'"}
	if !slices.Equal(conn.execs, want) || !strings.Contains(conn.queries[len(conn.queries)-1], "'%merge_option=allow%'") {
		t.Fatalf("execs = %q, queries = %q; want execs %q after looking for merge_option=allow", conn.execs, conn.queries, want)
	}
}

// TiDB 上 writer_slot 必须按 slot 哈希分成 WriterSlotPartitions 个分区,不是就拒绝(旧 DDL 建的表,全库写事务压在一个 Region 上)。
func TestVerifyCatalogSchemaRequiresWriterSlotPartitionsOnTiDB(t *testing.T) {
	colRows, idxRows := healthyCatalogRows(t)
	tidb := []driver.Value{"8.0.11-TiDB-v8.5.2", "TiDB Server (Apache License 2.0) Community Edition, MySQL 8.0 compatible"}
	partitions := func(n int, method, expression driver.Value) [][]driver.Value {
		rows := make([][]driver.Value, n)
		for i := range rows {
			rows[i] = []driver.Value{method, expression}
		}
		return rows
	}
	for _, tc := range []struct {
		name string
		rows [][]driver.Value
		ok   bool
	}{
		{"按 slot 哈希分区,分区数对", partitions(WriterSlotPartitions, "HASH", "`slot`"), true},
		{"表达式不带反引号也认", partitions(WriterSlotPartitions, "HASH", "slot"), true},
		{"没分区:一行、方法为 NULL", partitions(1, nil, nil), false},
		{"分区数不对", partitions(WriterSlotPartitions-1, "HASH", "`slot`"), false},
		{"2026-12-10 之前的 DDL 建的 16 区", partitions(16, "HASH", "`slot`"), false},
		{"KEY 分区", partitions(WriterSlotPartitions, "KEY", "`slot`"), false},
		{"按别的列分区", partitions(WriterSlotPartitions, "HASH", "`writer_epoch`"), false},
		{"读不到这张表", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := &catalogFakeConn{colRows: colRows, idxRows: idxRows, version: tidb, partitionRows: tc.rows}
			db := sql.OpenDB(&catalogFakeConnector{conn: conn})
			defer db.Close()
			err := VerifyCatalogSchema(context.Background(), db, "game")
			if tc.ok {
				if err != nil {
					t.Fatalf("合格的分区被拒绝: %v", err)
				}
				if len(conn.queries) != 4 {
					t.Fatalf("TiDB 上应多查一次分区,共 4 条: %v", conn.queries)
				}
				return
			}
			if !errors.Is(err, errWriterSlotNotPartitioned) {
				t.Fatalf("应报分区不符,实际: %v", err)
			}
		})
	}
}

// 建表 DDL 的分区子句与 WriterSlotPartitions 是同一个数,64 个槽能均分到各分区;迁移池只放行审过的这一种写法。
func TestWriterSlotPartitionClause(t *testing.T) {
	ddl := CatalogBootstrapStatements()["writer_slot"]
	reviewed := "/*T! PARTITION BY HASH(slot) PARTITIONS " + strconv.Itoa(WriterSlotPartitions) + " */"
	if !strings.Contains(ddl, reviewed) {
		t.Fatalf("writer_slot 的建表语句缺分区子句 %q", reviewed)
	}
	if WriterSlotCount%WriterSlotPartitions != 0 {
		t.Fatalf("%d 个槽不能均分到 %d 个分区", WriterSlotCount, WriterSlotPartitions)
	}
	if err := validatePermissionStatement(ddl, permissionSchema); err != nil {
		t.Fatalf("迁移池拒绝了 writer_slot 的建表语句: %v", err)
	}
	for _, kind := range []permissionKind{permissionReader, permissionWriter, permissionOperator} {
		if validatePermissionStatement(ddl, kind) == nil {
			t.Fatal("非 Schema 能力越界接受了建表语句")
		}
	}
	for _, clause := range []string{
		"/*T! PARTITION BY HASH(slot) PARTITIONS 16 */", // 2026-12-10 之前的分区数
		"/*T! PARTITION BY HASH(slot) PARTITIONS 63 */",
		"/*T! PARTITION BY HASH(writer_key) PARTITIONS 64 */",
		"/*T! PARTITION BY KEY(slot) PARTITIONS 64 */",
		"/*T! PARTITION BY HASH(slot) PARTITIONS 64; DROP TABLE route_meta */",
	} {
		if validatePermissionStatement(strings.Replace(ddl, reviewed, clause, 1), permissionSchema) == nil {
			t.Fatalf("迁移池接受了未审的分区子句 %q", clause)
		}
	}
}
