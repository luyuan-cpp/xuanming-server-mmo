package authoritysql

import (
	"context"
	"database/sql/driver"
	"errors"
	"testing"
)

// 写者池上的只读事务在 BEGIN 之前就被拒绝,一条语句都不发(driver.go 的 ErrReadOnlyTxOnWriterPool)。
//
// 来由是 2026-12-10 事故 B3:论剑面板的读开了 sql.TxOptions{ReadOnly: true},围栏在这笔事务里占写者槽位,MySQL 回 1792。
// 原先这个结果要起服、点到那个面板才看得到;现在不连库就能撞到。全仓源码里不许出现这种写法由
// readonly_tx_guard_test.go 另行扫描,那一条挡在更前面,但只认字面写法。
func TestWriterPoolRefusesReadOnlyTransactionBeforeAnyStatement(t *testing.T) {
	w := &writerFakeWire{}
	c := writerFixture(w)

	_, err := c.BeginTx(context.Background(), driver.TxOptions{ReadOnly: true})

	if !errors.Is(err, ErrReadOnlyTxOnWriterPool) {
		t.Fatalf("BeginTx(ReadOnly) on a writer pool = %v, want ErrReadOnlyTxOnWriterPool", err)
	}
	if len(w.events) != 0 {
		t.Fatalf("wire events = %v, want none: the refusal must come before the gate check and BEGIN", w.events)
	}
	// 拒绝不弄坏连接:同一条连接接着开普通事务,照常过闸门、发 BEGIN。
	tx, err := c.BeginTx(context.Background(), driver.TxOptions{})
	if err != nil {
		t.Fatalf("BeginTx after the refusal = %v, want the connection to stay usable", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("Rollback after the refusal = %v", err)
	}
	if w.begins != 1 || w.rollbacks != 1 {
		t.Fatalf("begins = %d, rollbacks = %d, want 1 and 1", w.begins, w.rollbacks)
	}
}

// 没有写者槽位的池(这里用建表池)不受影响:只读事务原样交给底层驱动。
func TestPoolWithoutWriterSlotStillOpensReadOnlyTransaction(t *testing.T) {
	w := &writerFakeWire{}
	c := writerFixtureWith(w, Schema("schema_test@%"))

	tx, err := c.BeginTx(context.Background(), driver.TxOptions{ReadOnly: true})

	if err != nil {
		t.Fatalf("BeginTx(ReadOnly) on a schema pool = %v, want it to pass through to the driver", err)
	}
	if w.begins != 1 {
		t.Fatalf("begins = %d, want 1", w.begins)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("Rollback = %v", err)
	}
}
