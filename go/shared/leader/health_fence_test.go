package leader

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func TestElector_DualClockSelfFenceAcrossVMSuspendAndNTPRollback(t *testing.T) {
	var mono atomic.Int64
	var wall atomic.Int64
	mono.Store(int64(100 * time.Second))
	wall.Store(time.Unix(1_700_000_000, 0).UnixNano())

	e := New(&fakeStore{}, "test:leader", Options{TTL: 30 * time.Second, ID: "node-1"})
	e.monoNow = mono.Load
	e.wallNow = wall.Load

	// Window for 30s TTL is 28s (margin=2s).
	term := &termState{token: "node-1:tok1"}
	if !e.advanceTermDeadline(term, mono.Load(), wall.Load(), e.localHoldWindow()) {
		t.Fatal("initial term deadline setup must succeed")
	}
	e.active.Store(term)
	if !e.IsLeader() || e.Token() != "node-1:tok1" {
		t.Fatalf("expected active leader before suspend, got leader=%v token=%q", e.IsLeader(), e.Token())
	}

	// Simulate VM suspend: monotonic clock freezes while wall clock jumps +35s (>28s window).
	wall.Add(int64(35 * time.Second))
	if e.IsLeader() || e.Token() != "" {
		t.Fatalf("VM suspend must immediately self-fence IsLeader/Token without waiting for heartbeat, got leader=%v token=%q", e.IsLeader(), e.Token())
	}
	if e.advanceTermDeadline(term, mono.Load(), wall.Load(), e.localHoldWindow()) {
		t.Fatal("self-fenced term must never be resurrected by a late heartbeat")
	}

	// Simulate NTP backward step: wall clock steps -120s, monotonic advances +29s (>28s window).
	term2 := &termState{token: "node-1:tok2"}
	if !e.advanceTermDeadline(term2, mono.Load(), wall.Load(), e.localHoldWindow()) {
		t.Fatal("second term deadline setup must succeed")
	}
	e.active.Store(term2)
	wall.Add(-int64(120 * time.Second))
	mono.Add(int64(29 * time.Second))
	if e.IsLeader() || e.Token() != "" {
		t.Fatalf("NTP backward step must not extend leadership past monotonic deadline, got leader=%v token=%q", e.IsLeader(), e.Token())
	}
}

func TestElector_HealthAndDegradedTracking(t *testing.T) {
	store := &fakeStore{failEval: true}
	e := New(store, "test:leader:health", Options{
		TTL:         120 * time.Millisecond,
		RetryPeriod: 10 * time.Millisecond,
		ID:          "node-h",
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.Run(ctx, nil)
	}()

	eventually(t, "campaign failures reach degraded threshold", func() bool {
		h := e.Health()
		return h.Degraded() && h.ConsecutiveCampaignErrs >= DefaultEscalateAfter && h.LastCampaignErr != ""
	})

	// Restore Redis: elector wins leadership and clears campaign errors.
	store.setFailEval(false)
	eventually(t, "recovers leadership and clears degraded", func() bool {
		h := e.Health()
		return h.IsLeader && !h.Degraded() && h.ConsecutiveCampaignErrs == 0 && h.LastCampaignErr == ""
	})

	cancel()
	<-done
}

func TestHealthSnapshotDegradedPredicate(t *testing.T) {
	cases := []struct {
		name string
		snap HealthSnapshot
		want bool
	}{
		{"leader never degraded", HealthSnapshot{IsLeader: true, ConsecutiveCampaignErrs: 99, ConsecutiveRenewErrs: 99, EscalateAfter: 15}, false},
		{"healthy standby not degraded", HealthSnapshot{EscalateAfter: 15}, false},
		{"below threshold not degraded", HealthSnapshot{ConsecutiveCampaignErrs: 14, EscalateAfter: 15}, false},
		{"campaign at threshold degraded", HealthSnapshot{ConsecutiveCampaignErrs: 15, EscalateAfter: 15}, true},
		{"renew at threshold degraded", HealthSnapshot{ConsecutiveRenewErrs: 15, EscalateAfter: 15}, true},
	}
	for _, tc := range cases {
		if got := tc.snap.Degraded(); got != tc.want {
			t.Fatalf("%s: Degraded()=%v, want %v (%+v)", tc.name, got, tc.want, tc.snap)
		}
	}
}
