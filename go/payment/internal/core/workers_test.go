package core

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"payment/internal/channel"
	"payment/internal/data"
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

// mallReadBrokenStore 查「最老一笔未同步商城」一直失败,查「最老一笔未收尾」正常。
type mallReadBrokenStore struct{ Store }

func (mallReadBrokenStore) OldestMallPendingMs(context.Context) (uint64, error) {
	return 0, errors.New("connection refused")
}

func (mallReadBrokenStore) OldestFinalizePendingMs(context.Context) (uint64, error) { return 0, nil }

// 两个读数各记各的刷新时刻:读失败的那个指标停在旧值上、告警不会响,只有它的时刻不前进才有人知道。
func TestObserveOldestPendingMarksOnlyWhatItRead(t *testing.T) {
	svc, err := New(mallReadBrokenStore{}, gateMall{}, nil, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	svc.observeOldestPending(context.Background())
	if at := mallPendingReading.LastSuccessUnix(); at != 0 {
		t.Fatalf("读失败的读数不该记刷新时刻,实际 %v", at)
	}
	if finalizePendingReading.LastSuccessUnix() == 0 {
		t.Fatal("读成功的读数应记下刷新时刻")
	}
}

// finalizeStore 记下一次渠道收尾存成了什么。
type finalizeStore struct {
	Store
	state  uint32
	nextMs uint64
}

func (*finalizeStore) ClaimFinalize(context.Context, *paymentpb.PaymentTxnRecord, uint64, uint64) (bool, error) {
	return true, nil
}

func (s *finalizeStore) SaveFinalize(_ context.Context, _ *paymentpb.PaymentTxnRecord, _ uint64, state uint32, nextMs, _ uint64) error {
	s.state, s.nextMs = state, nextMs
	return nil
}

// brokenConsume 是消耗一直失败的 Google。
type brokenConsume struct {
	*channel.DevPay
	err error
}

func (brokenConsume) ID() paymentpb.PayChannel                         { return paymentpb.PayChannel_PAY_CHANNEL_GOOGLE }
func (c brokenConsume) Finalize(context.Context, string, string) error { return c.err }

// 渠道不认这笔购买就不再试;换访问令牌被拒(服务账号密钥配错、被轮换)是我们自己的问题,照常重试:
// 判成不再试的话,修好密钥之后这批购买也不会被消耗,三天后 Google 自动退款,货已经发了。
func TestFinalizeGivesUpOnlyWhenThePurchaseIsRejected(t *testing.T) {
	devpay, err := channel.NewDevPay("0123456789abcdef0123456789abcdef", nil)
	if err != nil {
		t.Fatal(err)
	}
	for op, want := range map[string]uint32{"consume": data.FinalizeFailed, "token": data.FinalizePending} {
		store := &finalizeStore{}
		google := brokenConsume{DevPay: devpay, err: &channel.CallError{Channel: channel.NameGoogle, Op: op, Status: 400}}
		svc, err := New(store, gateMall{}, []channel.Channel{google}, nil, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if err := svc.finalizeOne(context.Background(), &paymentpb.PaymentTxnRecord{Channel: uint32(google.ID()), TransactionId: "txn-finalize-1"}); err != nil {
			t.Fatal(err)
		}
		if store.state != want || (store.nextMs != 0) != (want == data.FinalizePending) {
			t.Errorf("%s 被拒 400:收尾状态 %d、下次 %d,应为 %d", op, store.state, store.nextMs, want)
		}
	}
}
