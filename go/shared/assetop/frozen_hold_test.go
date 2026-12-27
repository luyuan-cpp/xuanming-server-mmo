package assetop

import (
	"context"
	"errors"
	"fmt"
	"testing"

	assetpb "proto/common/asset"
	"shared/authoritysql"
	"shared/drainproof"
)

// 排空只认 HOLD:Wait 回 ErrHold 就是打过 HOLD。
func relayHeld(t *testing.T, relay *drainproof.Session) bool {
	t.Helper()
	relay.CloseAdmission()
	err := relay.Wait(context.Background())
	if err != nil && !errors.Is(err, drainproof.ErrHold) {
		t.Fatalf("Wait: %v", err)
	}
	return errors.Is(err, drainproof.ErrHold)
}

func TestFrozenGateDoesNotHoldRelay(t *testing.T) {
	loopWith := func(t *testing.T, finalize error) (*Loop, *drainproof.Session) {
		t.Helper()
		store := newFakeStore(testOp(1))
		if finalize != nil {
			store.finErr = map[uint64]error{1: finalize}
		}
		applier := &fakeApplier{fn: func(RPC, *assetpb.AssetOpRequest) (Result, error) {
			return resultApplied(true), nil
		}}
		loop, _ := newTestLoop(t, store, applier, nil)
		loop.Ledger = sqlLedgerFixture(true, testOp(1))
		relay := drainproof.New()
		loop.Relay = relay
		return loop, relay
	}

	t.Run("终结撞上冻结的闸门:确定没写,行还是 PENDING,不算结局未知", func(t *testing.T) {
		loop, relay := loopWith(t, fmt.Errorf("finalize: %w", authoritysql.ErrWriterFrozen))
		if _, err := loop.ProcessOne(context.Background(), testOp(1)); !authoritysql.IsWriterFrozen(err) {
			t.Fatalf("错误链要认得出冻结: %v", err)
		}
		if relayHeld(t, relay) {
			t.Fatal("冻结不打 HOLD")
		}
	})

	t.Run("结局未知照样 HOLD", func(t *testing.T) {
		loop, relay := loopWith(t, errors.Join(authoritysql.ErrOutcomeUnknown, errors.New("commit")))
		if _, err := loop.ProcessOne(context.Background(), testOp(1)); err == nil {
			t.Fatal("要报错")
		}
		if !relayHeld(t, relay) {
			t.Fatal("结局未知要 HOLD")
		}
	})

	t.Run("冻结和别的失败混在一起照样 HOLD", func(t *testing.T) {
		loop, relay := loopWith(t, errors.Join(authoritysql.ErrWriterFrozen, errors.New("disk full")))
		if _, err := loop.ProcessOne(context.Background(), testOp(1)); err == nil {
			t.Fatal("要报错")
		}
		if !relayHeld(t, relay) {
			t.Fatal("混了别的失败不能算确定没写")
		}
	})
}

// 日对账和自动放弃的 HOLD 口径:只读的失败不打(没有结局不明的写,打了要重启进程才清得掉);写失败照打,确定没写的冻结除外。
func TestMaintenanceHoldsOnlyOnUnknownWrites(t *testing.T) {
	broken := errors.New("连接断了")

	t.Run("日对账读失败", func(t *testing.T) {
		loop, _ := newAuditLoop(t, &auditStore{fakeStore: newFakeStore(), err: broken})
		relay := drainproof.New()
		loop.Relay = relay
		if got := loop.auditRound(context.Background()); got != auditRetryInterval {
			t.Fatalf("夹具前提:这一轮没做成,实际下一轮隔 %v", got)
		}
		if relayHeld(t, relay) {
			t.Fatal("只读失败不打 HOLD")
		}
	})

	for _, tc := range []struct {
		name  string
		setup func(*abandonRig)
		held  bool
	}{
		{"列放弃候选失败:只读", func(r *abandonRig) { r.store.candidatesErr = broken }, false},
		{"放弃的提交结局不明", func(r *abandonRig) { r.store.abandonErr = authoritysql.ErrOutcomeUnknown }, true},
		{"放弃撞上冻结的闸门:确定没写", func(r *abandonRig) { r.store.abandonErr = authoritysql.ErrWriterFrozen }, false},
		{"还租约失败", func(r *abandonRig) { r.holder.released, r.store.releaseErr = false, broken }, true},
		{"按已见结局终结失败", func(r *abandonRig) {
			r.ledger.ledger = sqlLedgerFixture(true, abandonableOp()).ledger
			r.store.finErr[1] = broken
		}, true},
		{"正常放弃一行", func(*abandonRig) {}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newAbandonRig(t, abandonableOp())
			tc.setup(rig)
			relay := drainproof.New()
			rig.loop.Relay = relay
			rig.loop.abandonRound(context.Background())
			if len(rig.store.listCalls) != 1 {
				t.Fatalf("夹具前提:这一轮跑了,实际列候选 %d 次", len(rig.store.listCalls))
			}
			if held := relayHeld(t, relay); held != tc.held {
				t.Fatalf("HOLD 应为 %t,实际 %t", tc.held, held)
			}
		})
	}
}
