package data

// work_shard_test.go —— 后台扫描的索引以片号列打头(docs/design/horizontal-scale-logical-db.md §8.7「其余几张照此办理」)。
// 不连库的钉语句与扫描的片序;真库的(门控同 spend_tidb_test.go)核扫描不漏片、从哪一片开头都取得全。

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	paymentpb "proto/payment"
	"shared/workshard"
)

// 漏写片号的行全落在第 0 片,扫描照样找得到,只是写入又挤回一个末尾,所以在这里钉住。
func TestInsertsWriteTheWorkShard(t *testing.T) {
	for name, c := range map[string]struct {
		query string
		args  []any
		shard int
	}{
		"payment_intent": {insertIntentSQL, intentArgs(&paymentpb.PaymentIntentRecord{OrderHi: 1, OrderLo: 64*5 + 9}), 9},
		"payment_txn":    {insertTxnSQL, txnArgs(&paymentpb.PaymentTxnRecord{TxnHi: 1, TxnLo: 64*7 + 33}), 33},
	} {
		head, values, found := strings.Cut(c.query, ") VALUES (")
		if !found || !strings.HasSuffix(head, ","+workShardColumn) {
			t.Fatalf("%s:片号应是插入的最后一列: %s", name, c.query)
		}
		columns := strings.Count(head, ",") + 1
		if placeholders := strings.Count(values, "?"); placeholders != columns || len(c.args) != columns {
			t.Fatalf("%s:%d 列、%d 个占位符、%d 个实参", name, columns, placeholders, len(c.args))
		}
		if got := c.args[len(c.args)-1]; got != c.shard {
			t.Fatalf("%s:片号 = %v,应为主键低位那一列 %% 64 = %d", name, got, c.shard)
		}
	}
}

// 到点扫描按索引的列序排(读够 limit 行就停):片号等值打头,排序逐列就是索引。改成只按到点时刻排,积压时要把到点的行全读出来。
// 「最老未完成」的采样带全部片号和行数上限。
func TestDueScansFollowTheIndexOrder(t *testing.T) {
	for query, index := range map[string]string{
		dueIntentsSQL:  "work_shard,state,next_check_ms",
		dueMallTxnsSQL: "work_shard,mall_due,next_attempt_ms",
		dueFinalizeSQL: "work_shard,finalize_state,finalize_next_ms",
	} {
		if !strings.Contains(query, " WHERE work_shard IN (%s) AND ") || !strings.HasSuffix(query, " ORDER BY "+index+" LIMIT ?") {
			t.Fatalf("到点扫描应从片号列进、按索引 (%s) 的列序取: %s", index, query)
		}
	}
	for _, query := range []string{oldestMallPendingSQL, oldestFinalizePendingSQL} {
		if !strings.Contains(query, " WHERE "+everyWorkShard.SQL()+" AND ") || !strings.HasSuffix(query, " LIMIT ?) AS pending") {
			t.Fatalf("最老未完成的采样应带全部片号和行数上限: %s", query)
		}
	}
}

// 不管从哪一片开头,64 片各扫一次、不重不漏,而且先扫的是开头那一片。
func TestShardSpansCoverEveryShardOnce(t *testing.T) {
	for first := 0; first < workshard.Shards; first++ {
		var order []int
		for _, span := range shardSpans(first) {
			for _, shard := range span {
				order = append(order, shard.(int))
			}
		}
		if len(order) != workshard.Shards || order[0] != first {
			t.Fatalf("从第 %d 片开头,应先扫它、共 %d 片: %v", first, workshard.Shards, order)
		}
		slices.Sort(order)
		if unique := slices.Compact(order); len(unique) != workshard.Shards || unique[0] != 0 || unique[len(unique)-1] != workshard.Shards-1 {
			t.Fatalf("从第 %d 片开头,有片重了或漏了: %v", first, unique)
		}
	}
}

// 各片到点的行都取得到,片内按到点先后,没到点的不出现;取满就停,下一次换一片开头就轮到别的片。
func TestTiDBDueScansReadEveryWorkShard(t *testing.T) {
	repo := spendTestRepo(t)
	ctx := context.Background()
	orderHi := randomKey(t)
	for lo, due := range map[uint64]uint64{1: 300, 2: 100, 65: 200, 66: 900} { // 1、65 在第 1 片,2、66 在第 2 片;66 没到点
		intent := &paymentpb.PaymentIntentRecord{OrderHi: orderHi, OrderLo: lo, OrderId: "test", PlayerId: 1, Channel: 1, AmountMinor: 100, Currency: "CNY",
			State: IntentCreated, ExpireMs: 9_000, NextCheckMs: due, CreatedMs: 10, UpdatedMs: 10}
		if _, inserted, err := repo.InsertIntent(ctx, intent); err != nil || !inserted {
			t.Fatalf("insert intent %d: %v %v", lo, inserted, err)
		}
		txn := &paymentpb.PaymentTxnRecord{Channel: 1, TxnHi: orderHi, TxnLo: lo, TransactionId: fmt.Sprintf("due-%d", lo), PlayerId: 1,
			PaidAmountMinor: 100, PaidCurrency: "CNY", PaidMs: 10, MallState: MallPending, MallDue: 1, NextAttemptMs: due,
			FinalizeState: FinalizePending, FinalizeNextMs: due, CreatedMs: 1_000 + lo, UpdatedMs: 10}
		if _, inserted, err := repo.InsertTxn(ctx, txn); err != nil || !inserted {
			t.Fatalf("insert txn %d: %v %v", lo, inserted, err)
		}
	}
	for _, c := range []struct {
		first, limit int
		want         []uint64
	}{
		{0, 10, []uint64{65, 1, 2}},
		{2, 10, []uint64{2, 65, 1}},
		{2, 2, []uint64{2, 65}},
		{2, 1, []uint64{2}},
		{63, 10, []uint64{65, 1, 2}},
	} {
		intents, err := dueRows(ctx, repo.db, dueIntentsSQL, scanIntent, c.first, c.limit, IntentCreated, 300)
		if err != nil {
			t.Fatal(err)
		}
		var got []uint64
		for _, intent := range intents {
			got = append(got, intent.OrderLo)
		}
		if !slices.Equal(got, c.want) {
			t.Fatalf("从第 %d 片起取 %d 个:%v,应为 %v", c.first, c.limit, got, c.want)
		}
	}
	// 生产入口从随机一片起,先后不定,但不漏、没到点的不出现。
	for name, scan := range map[string]func(context.Context, uint64, int) ([]*paymentpb.PaymentTxnRecord, error){
		"推进商城": repo.DueMallTxns, "渠道收尾": repo.DueFinalize,
	} {
		txns, err := scan(ctx, 300, 10)
		if err != nil {
			t.Fatal(err)
		}
		var got []uint64
		for _, txn := range txns {
			got = append(got, txn.TxnLo)
		}
		slices.Sort(got)
		if !slices.Equal(got, []uint64{1, 2, 65}) {
			t.Fatalf("%s:到点的付款 %v,应为 1、2、65", name, got)
		}
	}
	for name, oldest := range map[string]func(context.Context) (uint64, error){
		"待同步商城": repo.OldestMallPendingMs, "待渠道收尾": repo.OldestFinalizePendingMs,
	} {
		if ms, err := oldest(ctx); err != nil || ms != 1_001 {
			t.Fatalf("%s最早的 created_ms = %d %v,应为 1001", name, ms, err)
		}
	}
}
