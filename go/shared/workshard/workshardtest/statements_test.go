package workshardtest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// sampleSource 是一个仓库包的缩影:表名常量拼进多行语句、IN 列表在调用点拼、后台扫描的来源由函数给、还有一条插入。
// 反引号在样例里写成 \x60(样例本身放在反引号字符串里)。
const sampleSource = `package sample

const opTable = "t_op"

const (
	lockOp = "SELECT op_id FROM " + opTable + " WHERE \x60op_id\x60 = ? AND \x60player_id\x60 = ? FOR UPDATE"
	oldest = "SELECT MIN(created_ms) FROM " + opTable +
		" WHERE status = ?"
	listHead = "SELECT op_id FROM " + opTable + " WHERE player_id IN ("
)

var byGuild = "SELECT op_id FROM \x60t_op\x60 WHERE guild_id = ? AND MOD(player_id,64) IN(?)"

func list(n int) string { return listHead + marks(n) + ")" }

func scan(owned filter) string {
	return "SELECT op_id FROM " + owned.From(opTable) + " WHERE status = ?"
}

func insert() string { return "INSERT INTO t_op (op_id, player_id) VALUES (?, ?)" }

func other() string { return "SELECT 1 FROM t_op_archive WHERE status = ?" }
`

// sampleTestSource 里的语句没带分区列,但它在 _test.go 里,不归这项检查管。
const sampleTestSource = `package sample

const fixture = "DELETE FROM t_op WHERE status = ?"
`

func writeSamplePackage(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for name, source := range map[string]string{"sample.go": sampleSource, "sample_test.go": sampleTestSource} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(source), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func sampleTables(multiPartition map[string]string, minStatements int) PartitionedTables {
	return PartitionedTables{Column: "player_id", Tables: []string{"t_op"}, MultiPartition: multiPartition, MinStatements: minStatements}
}

// 认得出的语句:常量声明各一条(lockOp、oldest、listHead、byGuild),加上 list 里调用点的那次拼接,共 5 条。
// 没带分区列等值的只有 oldest 和 byGuild(MOD 条件不算);来源由函数给的扫描、插入、别的表、_test.go 都不算。
func TestStatementProblemsFindsStatementsWithoutPartitionColumn(t *testing.T) {
	dir := writeSamplePackage(t)

	problems, err := statementProblems(dir, sampleTables(nil, 5))
	if err != nil {
		t.Fatal(err)
	}
	if len(problems) != 2 {
		t.Fatalf("want the two statements without the partition column, got %d: %q", len(problems), problems)
	}
	for i, fragment := range []string{"SELECT MIN(created_ms) FROM t_op WHERE status = ?", "FROM `t_op` WHERE guild_id = ?"} {
		if !strings.Contains(problems[i], fragment) || !strings.Contains(problems[i], "sample.go:") {
			t.Fatalf("problem %d should name sample.go and quote %q, got %q", i, fragment, problems[i])
		}
	}
}

func TestStatementProblemsAcceptsRegisteredMultiPartitionReads(t *testing.T) {
	dir := writeSamplePackage(t)
	registered := map[string]string{
		"SELECT MIN(created_ms) FROM t_op": "gauge over every partition",
		"WHERE guild_id = ?":               "read by guild",
	}

	problems, err := statementProblems(dir, sampleTables(registered, 5))
	if err != nil {
		t.Fatal(err)
	}
	if len(problems) != 0 {
		t.Fatalf("every unpruned statement is registered, got %q", problems)
	}
}

func TestStatementProblemsReportsStaleRegistration(t *testing.T) {
	dir := writeSamplePackage(t)
	registered := map[string]string{
		"SELECT MIN(created_ms) FROM t_op": "gauge over every partition",
		"WHERE guild_id = ?":               "read by guild",
		"SELECT gone FROM t_op":            "statement that was deleted",
	}

	problems, err := statementProblems(dir, sampleTables(registered, 5))
	if err != nil {
		t.Fatal(err)
	}
	if len(problems) != 1 || !strings.Contains(problems[0], "SELECT gone FROM t_op") {
		t.Fatalf("want only the stale registration reported, got %q", problems)
	}
}

func TestStatementProblemsReportsTooFewStatements(t *testing.T) {
	dir := writeSamplePackage(t)
	registered := map[string]string{
		"SELECT MIN(created_ms) FROM t_op": "gauge over every partition",
		"WHERE guild_id = ?":               "read by guild",
	}

	problems, err := statementProblems(dir, sampleTables(registered, 6))
	if err != nil {
		t.Fatal(err)
	}
	if len(problems) != 1 || !strings.Contains(problems[0], "recognized only 5 statement(s)") {
		t.Fatalf("want only the statement-count floor reported, got %q", problems)
	}
}
