package core

import (
	"context"
	"fmt"
	"testing"
	"time"

	paymentpb "proto/payment"
)

// stuckGaugeStore 的「最老未完成」要等期限用完才回,积压几十万笔时就是这个样子;到点扫描只有期限还在才算数。
type stuckGaugeStore struct {
	Store
	scans []string
}

func (s *stuckGaugeStore) OldestMallPendingMs(ctx context.Context) (uint64, error) {
	<-ctx.Done()
	return 0, ctx.Err()
}

func (s *stuckGaugeStore) OldestFinalizePendingMs(ctx context.Context) (uint64, error) {
	return s.OldestMallPendingMs(ctx)
}

func (s *stuckGaugeStore) scan(ctx context.Context, name string) ([]*paymentpb.PaymentTxnRecord, error) {
	if ctx.Err() == nil {
		s.scans = append(s.scans, name)
	}
	return nil, ctx.Err()
}

func (s *stuckGaugeStore) DueMallTxns(ctx context.Context, _ uint64, _ int) ([]*paymentpb.PaymentTxnRecord, error) {
	return s.scan(ctx, "mall")
}

func (s *stuckGaugeStore) DueFinalize(ctx context.Context, _ uint64, _ int) ([]*paymentpb.PaymentTxnRecord, error) {
	return s.scan(ctx, "finalize")
}

// 推进商城和渠道收尾的一拍不读「最老未完成」指标。以前两者共用一个 2 秒期限、指标在前:积压一大,指标就把期限用完,
// 到点扫描跟着超时返回,一笔都推不动,积压再也消不下去。
func TestPushingDoesNotWaitForTheOldestPendingGauge(t *testing.T) {
	store := &stuckGaugeStore{}
	svc, err := New(store, gateMall{}, nil, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	svc.pushMall(context.Background(), nil)
	svc.finalize(context.Background(), nil)
	if got := fmt.Sprint(store.scans); got != "[mall finalize]" {
		t.Fatalf("期限还在时扫到的循环 = %s,应为 [mall finalize]", got)
	}
	if waited := time.Since(started); waited > time.Second {
		t.Fatalf("两拍用了 %v:又在等指标了", waited)
	}
}
