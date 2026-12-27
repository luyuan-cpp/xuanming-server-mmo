package authoritysql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/go-sql-driver/mysql"
)

// R6(2026-11-10)的契约用例,夹具复用 driver_test.go 的 writerFakeWire / writerFixture。未运行,待 Codex 验证。

// transportFailure 是连接层的失败:混着 ErrBadConn,不是直接的服务端回包。
func transportFailure() error {
	return errors.Join(errors.New("fixture transport"), driver.ErrBadConn)
}

func TestPlainDMLStatement(t *testing.T) {
	tests := []struct {
		name    string
		query   string
		keyword string
		plain   bool
	}{
		{"大写 SELECT", "SELECT n FROM t", "SELECT", true},
		{"小写 update", "update t set n=n+1", "UPDATE", true},
		{"大小写混写 Insert", "Insert INTO t VALUES (1)", "INSERT", true},
		{"DELETE", "DELETE FROM t WHERE id=1", "DELETE", true},
		{"REPLACE", "REPLACE INTO t VALUES (1)", "REPLACE", true},
		{"WITH", "WITH c AS (SELECT 1 AS n) SELECT n FROM c", "WITH", true},
		{"前导空白", " \t\r\n\fSELECT 1", "SELECT", true},
		{"井号注释", "# note\nSELECT 1", "SELECT", true},
		{"双横线注释", "-- note\r\nUPDATE t SET n=1", "UPDATE", true},
		{"块注释", "/* note */ DELETE FROM t", "DELETE", true},
		{"空块注释", "/**/SELECT 1", "SELECT", true},
		{"关键字前的优化器提示", "/*+ MAX_EXECUTION_TIME(100) */ SELECT 1", "SELECT", true},
		{"关键字后的优化器提示", "SELECT /*+ MAX_EXECUTION_TIME(100) */ n FROM t", "SELECT", true},
		{"连续注释", "/* a */ # b\n-- c\n/* d */SELECT 1", "SELECT", true},
		{"ALTER", "ALTER TABLE t ADD COLUMN m INT", "ALTER", false},
		{"注释里写着 SELECT 的 ALTER", "/* SELECT */ ALTER TABLE t ADD COLUMN m INT", "ALTER", false},
		{"BEGIN", "BEGIN", "BEGIN", false},
		{"START TRANSACTION", "start transaction", "START", false},
		{"LOCK TABLES", "LOCK TABLES t WRITE", "LOCK", false},
		{"SET", "SET SESSION lock_wait_timeout=1, innodb_lock_wait_timeout=1", "SET", false},
		{"SHOW 不算纯 DML", "SHOW TABLES", "SHOW", false},
		{"更长的单词", "SELECTX FROM t", "SELECTX", false},
		{"关键字后紧跟下划线", "SELECT_n FROM t", "", false},
		{"关键字后紧跟数字", "SELECT1", "", false},
		{"空串", "", "", false},
		{"只有空白", " \n\t", "", false},
		{"只有注释", "/* SELECT 1 */", "", false},
		{"注释没闭合", "/* SELECT 1", "", false},
		{"行注释之后注释没闭合", "-- x\n/* unclosed SELECT 1", "", false},
		{"MySQL 可执行注释", "/*!50000 ALTER TABLE t ENGINE=InnoDB */ SELECT 1", "", false},
		{"TiDB 可执行注释", "/*T![clustered_index] */ SELECT 1", "", false},
		{"双横线后没有空白不是注释", "--SELECT 1", "", false},
		{"括号里的查询", "(SELECT n FROM t LIMIT 1) UNION ALL (SELECT n FROM u LIMIT 1)", "SELECT", true},
		{"括号里不是语句", "(1)", "", false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := leadingKeyword(test.query); got != test.keyword {
				t.Fatalf("leadingKeyword(%q) = %q, want %q", test.query, got, test.keyword)
			}
			if got := plainDMLStatement(test.query); got != test.plain {
				t.Fatalf("plainDMLStatement(%q) = %t, want %t", test.query, got, test.plain)
			}
		})
	}
}

// ErrTxAbortedBeforeCommit 与 ErrOutcomeUnknown 互斥,也不是 ErrBadConn;错误树里混进结局未知时整体不能按确定没写处理。
func TestTxAbortedBeforeCommitExcludesOutcomeUnknown(t *testing.T) {
	if errors.Is(ErrTxAbortedBeforeCommit, ErrOutcomeUnknown) || errors.Is(ErrOutcomeUnknown, ErrTxAbortedBeforeCommit) {
		t.Fatal("the two sentinels must not match each other")
	}
	if errors.Is(ErrTxAbortedBeforeCommit, driver.ErrBadConn) {
		t.Fatal("database/sql must not replay an aborted-before-commit error as a bad connection")
	}
	unknownErr := unknown("after business send", driver.ErrBadConn)
	if errors.Is(unknownErr, ErrTxAbortedBeforeCommit) || IsAbortedBeforeCommit(unknownErr) {
		t.Fatal("an unknown outcome must not read as aborted-before-commit")
	}
	// assetop.runTx 把业务错误与回滚错误 Join 起来,两边都是这个哨兵时仍要认得。
	joined := errors.Join(fmt.Errorf("exec: %w", ErrTxAbortedBeforeCommit), fmt.Errorf("assetop: rollback: %w", ErrTxAbortedBeforeCommit))
	if !IsAbortedBeforeCommit(ErrTxAbortedBeforeCommit) || !IsAbortedBeforeCommit(joined) {
		t.Fatal("wrapped or joined aborted-before-commit must still be recognized")
	}
	if IsAbortedBeforeCommit(errors.Join(ErrTxAbortedBeforeCommit, unknownErr)) {
		t.Fatal("an unknown outcome anywhere in the tree must win")
	}
	if IsAbortedBeforeCommit(nil) || IsAbortedBeforeCommit(errors.New("other")) || IsAbortedBeforeCommit(&mysql.MySQLError{Number: mysqlErrDeadlock}) {
		t.Fatal("other errors are not aborted-before-commit")
	}
}

// 显式事务里只发过纯 DML,COMMIT 之前遇到传输错误:确定中止,结果是 ErrTxAbortedBeforeCommit,不是结局未知、不置观察位。
// 连接状态不明,照旧隔离:同一个事务后面的语句发不出去,COMMIT 也不会再发。
func TestExplicitTxTransportAbortBeforeCommitIsDeterminate(t *testing.T) {
	w := &writerFakeWire{}
	c := writerFixture(w)
	ctx, _ := ObserveWriterFrozen(context.Background())
	tx, err := c.BeginTx(ctx, driver.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.ExecContext(ctx, "UPDATE t SET n=n+1", nil); err != nil {
		t.Fatal(err)
	}
	w.execErr = transportFailure()
	_, err = c.ExecContext(ctx, "INSERT INTO t VALUES (1)", nil)
	if !errors.Is(err, ErrTxAbortedBeforeCommit) || !IsAbortedBeforeCommit(err) || errors.Is(err, ErrOutcomeUnknown) || errors.Is(err, driver.ErrBadConn) {
		t.Fatalf("transport failure before COMMIT = %v, want ErrTxAbortedBeforeCommit", err)
	}
	if WriterOutcomeUnknownSeen(ctx) {
		t.Fatal("aborted-before-commit must not set the unknown-outcome observation")
	}
	if c.IsValid() || w.rollbacks != 1 || w.commits != 0 {
		t.Fatalf("connection must be rolled back and quarantined: valid=%t rollbacks=%d commits=%d", c.IsValid(), w.rollbacks, w.commits)
	}
	w.execErr = nil
	if _, err = c.ExecContext(ctx, "UPDATE t SET n=n+1", nil); err != errGuardClosed {
		t.Fatalf("statement on the quarantined connection = %v, want errGuardClosed", err)
	}
	if err = tx.Commit(); !IsAbortedBeforeCommit(err) || w.commits != 0 {
		t.Fatalf("commit after the abort = %v (commits=%d), want the abort and no COMMIT", err, w.commits)
	}
	if w.execs != 2 {
		t.Fatalf("execs=%d, want 2: nothing may be sent after the abort", w.execs)
	}
}

// 事务里先执行过可能隐式提交的语句(ALTER),之后的传输错误仍是结局未知:那条语句可能已经把前面的写提交了。
// 预编译语句的执行同样要记下(guardedStmt 把 s.query 传给 execLocked)。
func TestTxAfterNonDMLTransportFailureStaysUnknown(t *testing.T) {
	const alter = "ALTER TABLE t ADD COLUMN m INT"
	for _, prepared := range []bool{false, true} {
		name := "direct"
		if prepared {
			name = "prepared"
		}
		t.Run(name, func(t *testing.T) {
			w := &writerFakeWire{}
			c := writerFixtureWith(w, Schema("schema_test@%"))
			ctx, _ := ObserveWriterFrozen(context.Background())
			tx, err := c.BeginTx(ctx, driver.TxOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if prepared {
				var stmt driver.Stmt
				if stmt, err = c.PrepareContext(ctx, alter); err != nil {
					t.Fatal(err)
				}
				if _, err = stmt.(driver.StmtExecContext).ExecContext(ctx, nil); err != nil {
					t.Fatal(err)
				}
				if err = stmt.Close(); err != nil {
					t.Fatal(err)
				}
			} else if _, err = c.ExecContext(ctx, alter, nil); err != nil {
				t.Fatal(err)
			}
			w.execErr = transportFailure()
			_, err = c.ExecContext(ctx, "UPDATE t SET n=n+1", nil)
			if !errors.Is(err, ErrOutcomeUnknown) || errors.Is(err, ErrTxAbortedBeforeCommit) || IsAbortedBeforeCommit(err) || errors.Is(err, driver.ErrBadConn) {
				t.Fatalf("transport failure after a non-DML statement = %v, want ErrOutcomeUnknown", err)
			}
			if !WriterOutcomeUnknownSeen(ctx) || c.IsValid() || w.rollbacks != 1 || w.commits != 0 {
				t.Fatalf("unknown=%t valid=%t rollbacks=%d commits=%d", WriterOutcomeUnknownSeen(ctx), c.IsValid(), w.rollbacks, w.commits)
			}
			_ = tx.Rollback()
		})
	}
}

// 纯 DML 事务里服务端回包(没有列在分类里的 1146):连接是好的,原样返回原错误,不是结局未知、不置观察位。
// 与 1205/1213/9007 同一支,显式事务置 abortedTx:调用方吞掉错误接着用同一个事务,后面的语句回原错误,
// 不会落进新的自动事务单独提交;事务结束之后连接回池可用。
func TestExplicitTxServerErrorReturnsOriginal(t *testing.T) {
	server := &mysql.MySQLError{Number: 1146, Message: "fixture table missing"}
	w := &writerFakeWire{}
	c := writerFixture(w)
	ctx, _ := ObserveWriterFrozen(context.Background())
	tx, err := c.BeginTx(ctx, driver.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	w.execErr = server
	_, err = c.ExecContext(ctx, "UPDATE t SET n=n+1", nil)
	if err != server || errors.Is(err, ErrOutcomeUnknown) || IsAbortedBeforeCommit(err) {
		t.Fatalf("server error in a plain-DML transaction = %v, want the original error", err)
	}
	if WriterOutcomeUnknownSeen(ctx) || w.rollbacks != 1 || w.commits != 0 {
		t.Fatalf("unknown=%t rollbacks=%d commits=%d", WriterOutcomeUnknownSeen(ctx), w.rollbacks, w.commits)
	}
	w.execErr = nil
	if _, err = c.ExecContext(ctx, "UPDATE t SET m=1", nil); err != server {
		t.Fatalf("statement after the abort = %v, want the original error", err)
	}
	if err = tx.Commit(); err != server || w.commits != 0 {
		t.Fatalf("commit after the abort = %v (commits=%d), want the original error and no COMMIT", err, w.commits)
	}
	if !c.IsValid() {
		t.Fatal("connection must be reusable once the transaction ends")
	}
	if _, err = c.ExecContext(context.Background(), "UPDATE t SET n=n+1", nil); err != nil || w.commits != 1 {
		t.Fatalf("reuse after the abort: err=%v commits=%d", err, w.commits)
	}
}

// 回滚没确认:COMMIT 没发出去,事务里只发过纯 DML 时确定没写,不让它被改写成结局未知;连接照旧隔离。
// 执行过可能隐式提交的语句之后,回滚没确认仍是结局未知。
func TestTxRollbackFailureBeforeCommit(t *testing.T) {
	rollbackErr := errors.New("fixture connection reset")
	t.Run("explicit rollback after plain DML", func(t *testing.T) {
		w := &writerFakeWire{rollbackErr: rollbackErr}
		c := writerFixture(w)
		ctx, _ := ObserveWriterFrozen(context.Background())
		tx, err := c.BeginTx(ctx, driver.TxOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = c.ExecContext(ctx, "UPDATE t SET n=n+1", nil); err != nil {
			t.Fatal(err)
		}
		err = tx.Rollback()
		if !IsAbortedBeforeCommit(err) || errors.Is(err, ErrOutcomeUnknown) {
			t.Fatalf("unconfirmed rollback after plain DML = %v, want ErrTxAbortedBeforeCommit", err)
		}
		if WriterOutcomeUnknownSeen(ctx) || c.IsValid() || w.commits != 0 {
			t.Fatalf("unknown=%t valid=%t commits=%d", WriterOutcomeUnknownSeen(ctx), c.IsValid(), w.commits)
		}
	})
	t.Run("server abort then unconfirmed rollback", func(t *testing.T) {
		w := &writerFakeWire{execErr: &mysql.MySQLError{Number: mysqlErrDeadlock}, rollbackErr: rollbackErr}
		c := writerFixture(w)
		ctx, _ := ObserveWriterFrozen(context.Background())
		_, err := c.ExecContext(ctx, "UPDATE t SET n=n+1", nil)
		if !IsAbortedBeforeCommit(err) || errors.Is(err, ErrOutcomeUnknown) {
			t.Fatalf("deadlock followed by an unconfirmed rollback = %v, want ErrTxAbortedBeforeCommit", err)
		}
		if WriterOutcomeUnknownSeen(ctx) || c.IsValid() || w.rollbacks != 1 || w.commits != 0 {
			t.Fatalf("unknown=%t valid=%t rollbacks=%d commits=%d", WriterOutcomeUnknownSeen(ctx), c.IsValid(), w.rollbacks, w.commits)
		}
	})
	t.Run("unconfirmed rollback after a non-DML statement", func(t *testing.T) {
		w := &writerFakeWire{rollbackErr: rollbackErr}
		c := writerFixtureWith(w, Schema("schema_test@%"))
		ctx, _ := ObserveWriterFrozen(context.Background())
		tx, err := c.BeginTx(ctx, driver.TxOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = c.ExecContext(ctx, "ALTER TABLE t ADD COLUMN m INT", nil); err != nil {
			t.Fatal(err)
		}
		err = tx.Rollback()
		if !errors.Is(err, ErrOutcomeUnknown) || IsAbortedBeforeCommit(err) || IsCommitOutcomeUnknown(err) {
			t.Fatalf("unconfirmed rollback after a non-DML statement = %v, want a non-commit unknown outcome", err)
		}
		if !WriterOutcomeUnknownSeen(ctx) || c.IsValid() {
			t.Fatalf("unknown=%t valid=%t", WriterOutcomeUnknownSeen(ctx), c.IsValid())
		}
	})
}

// 自动事务(写者权限、不开显式事务,直接执行一条 UPDATE)遇到传输错误:COMMIT 没发,确定中止;语句只发一次,连接隔离。
func TestAutoTxTransportAbortIsDeterminate(t *testing.T) {
	w := &writerFakeWire{execErr: transportFailure()}
	c := writerFixture(w)
	ctx, _ := ObserveWriterFrozen(context.Background())
	_, err := c.ExecContext(ctx, "UPDATE t SET n=n+1", nil)
	if !errors.Is(err, ErrTxAbortedBeforeCommit) || errors.Is(err, ErrOutcomeUnknown) || errors.Is(err, driver.ErrBadConn) {
		t.Fatalf("automatic transaction transport failure = %v, want ErrTxAbortedBeforeCommit", err)
	}
	if w.execs != 1 || w.commits != 0 || w.rollbacks != 1 || c.IsValid() || WriterOutcomeUnknownSeen(ctx) {
		t.Fatalf("execs=%d commits=%d rollbacks=%d valid=%t unknown=%t", w.execs, w.commits, w.rollbacks, c.IsValid(), WriterOutcomeUnknownSeen(ctx))
	}
}

// 事务外的纯读什么都不写,失败了没有结局可未知(2026-12-25):服务端直接回的错原样交出、连接可复用;
// 连接上的失败隔离连接、回「确定没写」,不露出 ErrBadConn(露出来 database/sql 会自己重放)。各种池的读都一样。
func TestPlainReadFailureIsNeverUnknown(t *testing.T) {
	server := &mysql.MySQLError{Number: 1105, Message: "fixture server error"}
	for name, test := range map[string]struct {
		wire        writerFakeWire
		serverReply bool
	}{
		"server error on the query":         {writerFakeWire{queryErr: server}, true},
		"server error while reading rows":   {writerFakeWire{rowsNextErr: server}, true},
		"connection lost on the query":      {writerFakeWire{queryErr: transportFailure()}, false},
		"connection lost while reading":     {writerFakeWire{rowsNextErr: transportFailure()}, false},
		"server error, rows fail to close":  {writerFakeWire{rowsNextErr: server, rowsCloseErr: driver.ErrBadConn}, false},
		"all rows read, rows fail to close": {writerFakeWire{rowsCloseErr: driver.ErrBadConn}, false},
	} {
		for _, permission := range []Permission{writerUnitPermission(), Reader(), Schema("schema_test@%"), Operator("operator_test@%")} {
			t.Run(name+"/"+permission.Kind(), func(t *testing.T) {
				w := test.wire
				c := writerFixtureWith(&w, permission)
				ctx, _ := ObserveWriterFrozen(context.Background())
				rows, err := c.QueryContext(ctx, "SELECT n FROM t", nil)
				for err == nil {
					err = rows.Next(make([]driver.Value, 1))
				}
				if errors.Is(err, ErrOutcomeUnknown) || errors.Is(err, driver.ErrBadConn) || WriterOutcomeUnknownSeen(ctx) {
					t.Fatalf("plain read failure = %v, want a determinate error", err)
				}
				if test.serverReply && (err != server || !c.IsValid()) {
					t.Fatalf("server reply = %v (valid=%t), want the original error on a reusable connection", err, c.IsValid())
				}
				if !test.serverReply && (!IsAbortedBeforeCommit(err) || c.IsValid()) {
					t.Fatalf("connection failure = %v (valid=%t), want nothing-written on a quarantined connection", err, c.IsValid())
				}
				if w.queries != 1 || w.begins != 0 {
					t.Fatalf("queries=%d begins=%d, want one query outside a transaction", w.queries, w.begins)
				}
			})
		}
	}
}

// 读到一半被取消(超时、关停):确定没写,错误文字里看得出是取消,错误链上不露出 context.Canceled。
func TestCanceledPlainReadSaysWhy(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := writerFixture(&writerFakeWire{})
	rows, err := c.QueryContext(ctx, "SELECT n FROM t", nil)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	err = rows.Close()
	if !IsAbortedBeforeCommit(err) || errors.Is(err, ErrOutcomeUnknown) || errors.Is(err, context.Canceled) || c.IsValid() {
		t.Fatalf("canceled plain read = %v (valid=%t), want nothing-written on a quarantined connection", err, c.IsValid())
	}
	if !strings.Contains(err.Error(), "canceled during Rows") {
		t.Fatalf("the message must tell a cancellation from a lost connection: %v", err)
	}
}

// 过闸门时连接就断了,业务语句一条没发:确定没写,不是结局未知。闸门自己的读没关干净(rawOne 回 unknown)也一样。
func TestConnectionLostAtTheGateIsDeterminate(t *testing.T) {
	for name, lost := range map[string]error{"connection lost": transportFailure(), "gate rows not closed": unknown("authority close internal Rows", driver.ErrBadConn)} {
		for stage, call := range map[string]func(*guardedConn, *writerFakeGate) error{
			"read gate": func(c *guardedConn, g *writerFakeGate) error {
				g.readErr = lost
				_, err := c.QueryContext(context.Background(), "SELECT n FROM t", nil)
				return err
			},
			"before BEGIN": func(c *guardedConn, g *writerFakeGate) error {
				g.beforeErr = lost
				_, err := c.ExecContext(context.Background(), "UPDATE t SET n=n+1", nil)
				return err
			},
			"holding the slot": func(c *guardedConn, g *writerFakeGate) error {
				g.enterErr = lost
				_, err := c.ExecContext(context.Background(), "UPDATE t SET n=n+1", nil)
				return err
			},
		} {
			t.Run(name+"/"+stage, func(t *testing.T) {
				w := &writerFakeWire{}
				c := writerFixture(w)
				err := call(c, c.gate.(*writerFakeGate))
				if !IsAbortedBeforeCommit(err) || errors.Is(err, ErrOutcomeUnknown) || errors.Is(err, driver.ErrBadConn) || c.IsValid() {
					t.Fatalf("%v (valid=%t), want nothing-written on a quarantined connection", err, c.IsValid())
				}
				if w.queries != 0 || w.execs != 0 || w.commits != 0 {
					t.Fatalf("queries=%d execs=%d commits=%d, want no business statement", w.queries, w.execs, w.commits)
				}
			})
		}
	}
}

// 迁移账号的语句不开事务。缺授权在执行之前就被拒,语句没执行:库说的那句话原样交出,连接可复用。别的服务端错误说不准,仍是结局未知。
func TestAutocommitPermissionDenialIsDeterminate(t *testing.T) {
	alter := func(server error) (valid bool, err error) {
		c := writerFixtureWith(&writerFakeWire{execErr: server}, Schema("schema_test@%"))
		_, err = c.ExecContext(context.Background(), "ALTER TABLE t ADD COLUMN m INT", nil)
		return c.IsValid(), err
	}
	for _, number := range []uint16{mysqlErrDBAccessDenied, mysqlErrTableAccessDenied, mysqlErrColumnAccessDenied, mysqlErrSpecificAccessDenied} {
		denied := &mysql.MySQLError{Number: number, Message: "fixture denied"}
		if valid, err := alter(denied); err != denied || !valid {
			t.Fatalf("%d = %v (valid=%t), want the original error on a reusable connection", number, err, valid)
		}
	}
	if valid, err := alter(&mysql.MySQLError{Number: 1105}); !errors.Is(err, ErrOutcomeUnknown) || valid {
		t.Fatalf("other server error on an autocommit DDL = %v (valid=%t), want an unknown outcome", err, valid)
	}
}

// CHECK 约束拒绝的只是这一条语句。显式事务照旧开着、后面的语句接着执行:data_service 起服时在一笔事务里逐条试路由表的约束,
// 每一条都要拿到自己的结果(2026-12-25 之前整笔被判中止,后面几条回的都是第一条的错)。事务外同样是确定的拒绝,连接可复用。
func TestCheckViolationRejectsOnlyTheStatement(t *testing.T) {
	ctx := context.Background()
	violated := &mysql.MySQLError{Number: mysqlErrCheckViolated, Message: "fixture check violated"}
	w := &writerFakeWire{execErr: violated}
	c := writerFixture(w)
	tx, err := c.BeginTx(ctx, driver.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.ExecContext(ctx, "INSERT INTO t VALUES (1)", nil); err != violated || w.rollbacks != 0 {
		t.Fatalf("violation inside a transaction = %v (rollbacks=%d), want the original error on an open transaction", err, w.rollbacks)
	}
	w.execErr = nil
	if _, err = c.ExecContext(ctx, "INSERT INTO t VALUES (2)", nil); err != nil {
		t.Fatalf("statement after the violation = %v, want its own result", err)
	}
	if err = tx.Commit(); err != nil || w.commits != 1 || !c.IsValid() {
		t.Fatalf("commit after the violation = %v (commits=%d valid=%t)", err, w.commits, c.IsValid())
	}

	c = writerFixtureWith(&writerFakeWire{execErr: violated}, Schema("schema_test@%"))
	if _, err = c.ExecContext(ctx, "INSERT INTO t VALUES (1)", nil); err != violated || !c.IsValid() {
		t.Fatalf("violation outside a transaction = %v (valid=%t), want the original error on a reusable connection", err, c.IsValid())
	}
}

// COMMIT 自身的错误不在 R6 之列:COMMIT 已经发出去,可能已经提交,仍是提交结局未知。
func TestTxCommitFailureStaysUnknown(t *testing.T) {
	w := &writerFakeWire{commitErr: transportFailure()}
	c := writerFixture(w)
	ctx, _ := ObserveWriterFrozen(context.Background())
	tx, err := c.BeginTx(ctx, driver.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.ExecContext(ctx, "UPDATE t SET n=n+1", nil); err != nil {
		t.Fatal(err)
	}
	err = tx.Commit()
	if !errors.Is(err, ErrOutcomeUnknown) || !IsCommitOutcomeUnknown(err) || IsAbortedBeforeCommit(err) || errors.Is(err, driver.ErrBadConn) {
		t.Fatalf("COMMIT failure = %v, want a commit unknown outcome", err)
	}
	if !WriterOutcomeUnknownSeen(ctx) || c.IsValid() || w.commits != 1 {
		t.Fatalf("unknown=%t valid=%t commits=%d", WriterOutcomeUnknownSeen(ctx), c.IsValid(), w.commits)
	}
}

// 各服务事务重试的唯一判定(R6 残余):提交前中止与三种「已回滚」的错误号可重跑,穿透 %w 与 Join;
// 树里混有结局未知时一律不可重跑;唯一键冲突、普通错误、nil 不可重跑。
func TestIsRetryableTxError(t *testing.T) {
	unknownErr := unknown(phaseCommit, nil)
	deadlock := &mysql.MySQLError{Number: mysqlErrDeadlock}
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"plain", errors.New("other"), false},
		{"deadlock", deadlock, true},
		{"lock wait timeout", &mysql.MySQLError{Number: mysqlErrLockWaitTimeout}, true},
		{"tidb write conflict wrapped", fmt.Errorf("insert: %w", &mysql.MySQLError{Number: tidbErrWriteConflict}), true},
		{"duplicate entry", &mysql.MySQLError{Number: mysqlErrDuplicateEntry}, false},
		{"aborted before commit wrapped", fmt.Errorf("exec: %w", ErrTxAbortedBeforeCommit), true},
		{"aborted joined with rollback error", errors.Join(ErrTxAbortedBeforeCommit, errors.New("rollback")), true},
		{"commit outcome unknown", unknownErr, false},
		{"deadlock joined with unknown", errors.Join(deadlock, unknownErr), false},
		{"aborted joined with unknown", errors.Join(ErrTxAbortedBeforeCommit, unknownErr), false},
	}
	for _, tc := range cases {
		if got := IsRetryableTxError(tc.err); got != tc.want {
			t.Errorf("%s: IsRetryableTxError(%v) = %v, want %v", tc.name, tc.err, got, tc.want)
		}
	}
}

// Catalog.transaction 在 guardedConn 已经就地回滚(1205/1213/9007 或提交前传输中止)后再次调用 tx.Rollback() 时，
// 不得把 tx.failure 误升成 ErrOutcomeUnknown，以便冷启动并发注册可安全整事务重试；执行过非 DML 后仍须保留 ErrOutcomeUnknown。
func TestCatalogTransactionPreservesRollbackDeterminacy(t *testing.T) {
	openCatalog := func(w *writerFakeWire) (*Catalog, func()) {
		t.Helper()
		inner := &writerFakeConnector{wire: w}
		connector, err := newGuardedConnector(inner, &writerFakeGate{wire: w}, writerFakeSession{wire: w}, mysqlStatementPolicy{}, Schema("schema_test@%"))
		if err != nil {
			t.Fatal(err)
		}
		db := sql.OpenDB(connector)
		// writerFakeRows 對 SELECT CURRENT_USER() 回 "1"
		return &Catalog{db: db, config: CatalogConfig{Principal: "1"}}, func() { _ = db.Close() }
	}

	for _, tc := range []struct {
		name      string
		execErr   error
		wantRetry bool
	}{
		{"lock wait timeout 1205", &mysql.MySQLError{Number: mysqlErrLockWaitTimeout, Message: "Lock wait timeout exceeded"}, true},
		{"deadlock 1213", &mysql.MySQLError{Number: mysqlErrDeadlock, Message: "Deadlock found"}, true},
		{"tidb write conflict 9007", &mysql.MySQLError{Number: tidbErrWriteConflict, Message: "Write conflict"}, true},
		{"transport abort before commit", transportFailure(), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &writerFakeWire{}
			cat, cleanup := openCatalog(w)
			defer cleanup()
			err := cat.transaction(context.Background(), func(tx *sql.Tx) error {
				w.execErr = tc.execErr
				_, execErr := tx.ExecContext(context.Background(), "UPDATE t SET n=n+1")
				return execErr
			})
			if errors.Is(err, ErrOutcomeUnknown) {
				t.Fatalf("deterministic rollback failure converted to ErrOutcomeUnknown: %v", err)
			}
			if got := IsRetryableTxError(err); got != tc.wantRetry {
				t.Fatalf("IsRetryableTxError(%v) = %v, want %v", err, got, tc.wantRetry)
			}
		})
	}

	t.Run("non-DML followed by transport abort stays ErrOutcomeUnknown", func(t *testing.T) {
		w := &writerFakeWire{}
		cat, cleanup := openCatalog(w)
		defer cleanup()
		err := cat.transaction(context.Background(), func(tx *sql.Tx) error {
			if _, alterErr := tx.ExecContext(context.Background(), "ALTER TABLE t ADD COLUMN m INT"); alterErr != nil {
				return alterErr
			}
			w.execErr = transportFailure()
			_, execErr := tx.ExecContext(context.Background(), "UPDATE t SET n=n+1")
			return execErr
		})
		if !errors.Is(err, ErrOutcomeUnknown) || IsRetryableTxError(err) {
			t.Fatalf("transport failure after non-DML = %v, want ErrOutcomeUnknown and non-retryable", err)
		}
	})
}
